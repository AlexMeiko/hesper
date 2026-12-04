package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var (
	_ driver.TableExportInspector = (*Conn)(nil)
	_ driver.TxStateInspector     = (*Conn)(nil)
	_ driver.InFlightAborter      = (*Conn)(nil)
)

type pgOwnedSeqRow struct {
	seqSchema    string
	seqName      string
	colName      string
	colAttnum    int16
	depType      string // "a" (SERIAL/OWNED BY) or "i" (IDENTITY)
	seqType      string
	seqStart     int64
	seqIncrement int64
	seqMin       int64
	seqMax       int64
	seqCache     int64
	seqCycle     bool
}

// InspectTableForExport implements driver.TableExportInspector for PostgreSQL.
// It temporarily pins search_path to '' inside a read-only transaction or savepoint so
// pg_get_constraintdef, pg_get_expr, pg_get_indexdef, and format_type emit fully schema-qualified,
// search_path-independent DDL matching pg_dump conventions.
func (c *Conn) InspectTableForExport(ctx context.Context, db, schema, table string) (*driver.ExportTableSpec, error) {
	if schema == "" {
		schema = "public"
	}
	if db == "" {
		c.mu.Lock()
		db = c.currentDB
		c.mu.Unlock()
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL 导出缺少目标表名", "")
	}

	txStatus := c.conn.PgConn().TxStatus()
	switch txStatus {
	case 'E':
		return nil, dto.NewAppError(dto.ErrTxAborted, "PostgreSQL 当前事务已中止，无法读取导出表结构", "")
	case 'T':
		if _, err := c.conn.Exec(ctx, "SAVEPOINT hesper_export_meta"); err != nil {
			return nil, c.classifyError(err)
		}
		defer func() {
			if c.conn.IsClosed() {
				return
			}
			cleanCtx, cancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
			defer cancel()
			_, _ = c.conn.Exec(cleanCtx, "ROLLBACK TO SAVEPOINT hesper_export_meta")
			_, _ = c.conn.Exec(cleanCtx, "RELEASE SAVEPOINT hesper_export_meta")
		}()
	default:
		if _, err := c.conn.Exec(ctx, "BEGIN READ ONLY"); err != nil {
			return nil, c.classifyError(err)
		}
		defer func() {
			_ = c.rollbackTx()
		}()
	}

	if _, err := c.conn.Exec(ctx, "SET LOCAL search_path = ''"); err != nil {
		return nil, c.classifyError(err)
	}

	return c.inspectTableForExportInScope(ctx, db, schema, table)
}

func (c *Conn) inspectTableForExportInScope(ctx context.Context, db, schema, table string) (*driver.ExportTableSpec, error) {
	var (
		relOID      uint32
		relKind     string
		hasInherits bool
		amName      string
	)
	err := c.conn.QueryRow(ctx, `
		SELECT c.oid,
		       c.relkind::text,
		       EXISTS (SELECT 1 FROM pg_catalog.pg_inherits inh WHERE inh.inhrelid = c.oid OR inh.inhparent = c.oid),
		       COALESCE(am.amname, 'heap')
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
		WHERE n.nspname = $1 AND c.relname = $2`,
		pgx.QueryExecModeExec, schema, table).Scan(&relOID, &relKind, &hasInherits, &amName)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不存在", schema, table), table)
		}
		return nil, c.classifyError(err)
	}

	spec := &driver.ExportTableSpec{
		Database:        db,
		Schema:          schema,
		Table:           table,
		StorageEngine:   amName,
		IsTransactional: true,
	}

	switch relKind {
	case "r":
		// Ordinary base table; continue inspection.
	case "p":
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持导出 PostgreSQL 分区表 (%s.%s, relkind=p)", schema, table))
	default:
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 不是普通基表 (relkind=%s)", schema, table, relKind))
		return spec, nil
	}
	if hasInherits {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持导出参与表继承 (INHERITS) 的 PostgreSQL 表 (%s.%s)", schema, table))
	}
	if relKind != "r" {
		return spec, nil
	}

	// 1. Owned sequences (both IDENTITY 'i' and ordinary SERIAL/OWNED BY 'a').
	ownedSeqs, err := c.loadOwnedSequencesForExport(ctx, relOID)
	if err != nil {
		return nil, err
	}
	identitySeqByAttnum := make(map[int16]pgOwnedSeqRow)
	ownedAttnums := make(map[int16]bool)
	for _, seq := range ownedSeqs {
		ownedAttnums[seq.colAttnum] = true
		if seq.depType == "i" {
			identitySeqByAttnum[seq.colAttnum] = seq
		}
		lastVal, isCalled, permReason, probeErr := c.probePGSequenceState(ctx, seq.seqSchema, seq.seqName)
		if probeErr != nil {
			return nil, probeErr
		}
		if permReason != "" {
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, permReason)
			continue
		}
		isIdentity := seq.depType == "i"
		seqSpec := driver.ExportSequenceSpec{
			Schema:        seq.seqSchema,
			Name:          seq.seqName,
			OwnedByColumn: seq.colName,
			IsIdentity:    isIdentity,
			LastValue:     lastVal,
			IsCalled:      isCalled,
		}
		if !isIdentity {
			seqSpec.CreateSQL = buildPGCreateSequenceSQL(seq)
			seqSpec.AlterOwnedSQL = fmt.Sprintf(
				"ALTER SEQUENCE %s.%s OWNED BY %s.%s.%s;",
				QuoteIdent(seq.seqSchema), QuoteIdent(seq.seqName),
				QuoteIdent(schema), QuoteIdent(table), QuoteIdent(seq.colName),
			)
			spec.PreTableSequences = append(spec.PreTableSequences, seqSpec)
			spec.PostTableAlterSeqs = append(spec.PostTableAlterSeqs, seqSpec.AlterOwnedSQL)
		}
		spec.PostDataSequences = append(spec.PostDataSequences, seqSpec)
	}

	// 2. Column definitions & custom/domain/enum/composite type checks.
	colRows, err := c.conn.Query(ctx, `
		SELECT a.attnum,
		       a.attname,
		       pg_catalog.format_type(a.atttypid, a.atttypmod),
		       a.attnotnull,
		       COALESCE(pg_catalog.pg_get_expr(ad.adbin, ad.adrelid), ''),
		       ad.adbin IS NOT NULL,
		       COALESCE(a.attgenerated::text, ''),
		       COALESCE(a.attidentity::text, ''),
		       a.atttypid,
		       t.typtype::text,
		       tn.nspname,
		       t.typname,
		       COALESCE(et.typtype::text, ''),
		       COALESCE(etn.nspname, ''),
		       COALESCE(et.typname, ''),
		       a.attcollation,
		       t.typcollation,
		       COALESCE(cn.nspname, ''),
		       COALESCE(coll.collname, '')
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
		JOIN pg_catalog.pg_namespace tn ON tn.oid = t.typnamespace
		LEFT JOIN pg_catalog.pg_type et ON t.typelem <> 0 AND et.oid = t.typelem AND t.typlen = -1
		LEFT JOIN pg_catalog.pg_namespace etn ON etn.oid = et.typnamespace
		LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		LEFT JOIN pg_catalog.pg_collation coll ON coll.oid = a.attcollation
		LEFT JOIN pg_catalog.pg_namespace cn ON cn.oid = coll.collnamespace
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	var tableLines []string
	for colRows.Next() {
		var (
			attNum                                        int16
			colName, formatType, defaultExpr              string
			notNull, hasDefault                           bool
			attGenerated, attIdentity                     string
			attTypID                                      uint32
			typType, typSchema, typName                   string
			elemTypType, elemTypSchema, elemTypName       string
			attCollation, typCollation                    uint32
			collSchema, collName                          string
		)
		if err := colRows.Scan(
			&attNum, &colName, &formatType, &notNull, &defaultExpr, &hasDefault,
			&attGenerated, &attIdentity, &attTypID,
			&typType, &typSchema, &typName,
			&elemTypType, &elemTypSchema, &elemTypName,
			&attCollation, &typCollation, &collSchema, &collName,
		); err != nil {
			colRows.Close()
			return nil, c.classifyError(err)
		}

		if reason := checkUnsupportedPGColumnType(colName, typType, typSchema, typName, elemTypType, elemTypSchema, elemTypName); reason != "" {
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, reason)
		}

		_, kind := pgOIDTypeInfo(attTypID)
		identityKind := ""
		switch attIdentity {
		case "a":
			identityKind = "always"
		case "d":
			identityKind = "by_default"
		}
		spec.Columns = append(spec.Columns, driver.ExportColumnSpec{
			Name:          colName,
			Kind:          kind,
			IsGenerated:   attGenerated != "",
			IdentityKind:  identityKind,
			AutoIncrement: attIdentity != "" || ownedAttnums[attNum],
		})

		var colDef strings.Builder
		fmt.Fprintf(&colDef, "  %s %s", QuoteIdent(colName), formatType)
		if attCollation != 0 && attCollation != typCollation && collName != "" {
			if collSchema != "" {
				fmt.Fprintf(&colDef, " COLLATE %s.%s", QuoteIdent(collSchema), QuoteIdent(collName))
			} else {
				fmt.Fprintf(&colDef, " COLLATE %s", QuoteIdent(collName))
			}
		}
		switch {
		case attGenerated == "s":
			fmt.Fprintf(&colDef, " GENERATED ALWAYS AS (%s) STORED", defaultExpr)
		case attGenerated == "v":
			fmt.Fprintf(&colDef, " GENERATED ALWAYS AS (%s) VIRTUAL", defaultExpr)
		case attGenerated != "":
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("列 %s 使用了暂不支持导出的生成列类型 (attgenerated=%s)", colName, attGenerated))
		case attIdentity == "a" || attIdentity == "d":
			mode := "BY DEFAULT"
			if attIdentity == "a" {
				mode = "ALWAYS"
			}
			if idSeq, ok := identitySeqByAttnum[attNum]; ok {
				fmt.Fprintf(&colDef, " GENERATED %s AS IDENTITY (%s)", mode, buildPGIdentitySeqOptions(idSeq))
			} else {
				fmt.Fprintf(&colDef, " GENERATED %s AS IDENTITY", mode)
			}
		case hasDefault:
			fmt.Fprintf(&colDef, " DEFAULT %s", defaultExpr)
		}
		if notNull {
			colDef.WriteString(" NOT NULL")
		}
		tableLines = append(tableLines, colDef.String())
	}
	if err := c.rowsError(colRows); err != nil {
		colRows.Close()
		return nil, err
	}
	colRows.Close()

	// 3. Inline table constraints (PRIMARY KEY, UNIQUE, CHECK, FOREIGN KEY) & EXCLUSION check.
	conRows, err := c.conn.Query(ctx, `
		SELECT con.conname,
		       con.contype::text,
		       pg_catalog.pg_get_constraintdef(con.oid, true),
		       COALESCE(rn.nspname, ''),
		       COALESCE(rc.relname, '')
		FROM pg_catalog.pg_constraint con
		LEFT JOIN pg_catalog.pg_class rc ON con.contype = 'f' AND rc.oid = con.confrelid
		LEFT JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.conrelid = $1
		  AND con.contype IN ('p', 'u', 'c', 'f', 'x')
		ORDER BY CASE con.contype
		             WHEN 'p' THEN 1
		             WHEN 'u' THEN 2
		             WHEN 'c' THEN 3
		             WHEN 'f' THEN 4
		             ELSE 5
		         END,
		         con.conname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	sameSchemaFK := make(map[string]bool)
	extSchemaFK := make(map[string]bool)
	for conRows.Next() {
		var conName, conType, conDef, refSchema, refTable string
		if err := conRows.Scan(&conName, &conType, &conDef, &refSchema, &refTable); err != nil {
			conRows.Close()
			return nil, c.classifyError(err)
		}
		if conType == "x" {
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持导出 PostgreSQL 排他约束 (EXCLUDE): %s", conName))
			continue
		}
		tableLines = append(tableLines, fmt.Sprintf("  CONSTRAINT %s %s", QuoteIdent(conName), conDef))
		if conType == "f" && refTable != "" {
			if refSchema == "" || refSchema == schema {
				if !sameSchemaFK[refTable] {
					sameSchemaFK[refTable] = true
					spec.ForeignKeyParents = append(spec.ForeignKeyParents, refTable)
				}
			} else {
				qual := QuoteIdent(refSchema) + "." + QuoteIdent(refTable)
				if !extSchemaFK[qual] {
					extSchemaFK[qual] = true
					spec.ExternalFKParents = append(spec.ExternalFKParents, qual)
				}
			}
		}
	}
	if err := c.rowsError(conRows); err != nil {
		conRows.Close()
		return nil, err
	}
	conRows.Close()
	sort.Strings(spec.ForeignKeyParents)
	sort.Strings(spec.ExternalFKParents)

	spec.CreateTableSQL = fmt.Sprintf(
		"CREATE TABLE %s.%s (\n%s\n);",
		QuoteIdent(schema), QuoteIdent(table), strings.Join(tableLines, ",\n"),
	)

	// 4. Standalone indexes NOT backing any pg_constraint (never duplicates PK or inline UNIQUE,
	// while retaining standalone UNIQUE indexes that child FKs may reference).
	idxRows, err := c.conn.Query(ctx, `
		SELECT pg_catalog.pg_get_indexdef(i.indexrelid)
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1
		  AND i.indisvalid
		  AND NOT EXISTS (
		      SELECT 1
		      FROM pg_catalog.pg_constraint con
		      WHERE con.conrelid = $1
		        AND con.contype IN ('p', 'u', 'x')
		        AND con.conindid = i.indexrelid
		  )
		ORDER BY ic.relname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	for idxRows.Next() {
		var idxDef string
		if err := idxRows.Scan(&idxDef); err != nil {
			idxRows.Close()
			return nil, c.classifyError(err)
		}
		trimmed := strings.TrimSpace(idxDef)
		if trimmed != "" {
			spec.StandaloneIndexes = append(spec.StandaloneIndexes, strings.TrimRight(trimmed, ";")+";")
		}
	}
	if err := c.rowsError(idxRows); err != nil {
		idxRows.Close()
		return nil, err
	}
	idxRows.Close()

	// 5. Detect non-internal user triggers (PG triggers always depend on external EXECUTE FUNCTION/PROCEDURE).
	trigRows, err := c.conn.Query(ctx, `
		SELECT tgname
		FROM pg_catalog.pg_trigger
		WHERE tgrelid = $1 AND NOT tgisinternal
		ORDER BY tgname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	for trigRows.Next() {
		var tgName string
		if err := trigRows.Scan(&tgName); err != nil {
			trigRows.Close()
			return nil, c.classifyError(err)
		}
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持导出依赖外部函数的 PostgreSQL 触发器: %s", tgName))
	}
	if err := c.rowsError(trigRows); err != nil {
		trigRows.Close()
		return nil, err
	}
	trigRows.Close()

	return spec, nil
}

func (c *Conn) loadOwnedSequencesForExport(ctx context.Context, relOID uint32) ([]pgOwnedSeqRow, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT sn.nspname,
		       s.relname,
		       a.attname,
		       a.attnum,
		       d.deptype::text,
		       pg_catalog.format_type(seq.seqtypid, NULL),
		       seq.seqstart,
		       seq.seqincrement,
		       seq.seqmin,
		       seq.seqmax,
		       seq.seqcache,
		       seq.seqcycle
		FROM pg_catalog.pg_depend d
		JOIN pg_catalog.pg_class s ON s.oid = d.objid AND s.relkind = 'S'
		JOIN pg_catalog.pg_namespace sn ON sn.oid = s.relnamespace
		JOIN pg_catalog.pg_sequence seq ON seq.seqrelid = s.oid
		JOIN pg_catalog.pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid AND NOT a.attisdropped
		WHERE d.classid = 'pg_catalog.pg_class'::regclass
		  AND d.refclassid = 'pg_catalog.pg_class'::regclass
		  AND d.refobjid = $1
		  AND d.deptype IN ('a', 'i')
		ORDER BY a.attnum, sn.nspname, s.relname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []pgOwnedSeqRow
	for rows.Next() {
		var r pgOwnedSeqRow
		if err := rows.Scan(
			&r.seqSchema, &r.seqName, &r.colName, &r.colAttnum, &r.depType,
			&r.seqType, &r.seqStart, &r.seqIncrement, &r.seqMin, &r.seqMax, &r.seqCache, &r.seqCycle,
		); err != nil {
			return nil, c.classifyError(err)
		}
		out = append(out, r)
	}
	if err := c.rowsError(rows); err != nil {
		return nil, err
	}
	return out, nil
}

// probePGSequenceState reads the live (last_value, is_called) of an owned sequence inside a
// sub-savepoint so a 42501 insufficient-privilege error never aborts the outer export transaction
// and never silently degrades to MAX(id).
func (c *Conn) probePGSequenceState(ctx context.Context, seqSchema, seqName string) (lastVal int64, isCalled bool, unsupportedReason string, err error) {
	if _, spErr := c.conn.Exec(ctx, "SAVEPOINT hesper_export_seq"); spErr != nil {
		return 0, false, "", c.classifyError(spErr)
	}
	q := fmt.Sprintf("SELECT last_value, is_called FROM %s.%s", QuoteIdent(seqSchema), QuoteIdent(seqName))
	qErr := c.conn.QueryRow(ctx, q).Scan(&lastVal, &isCalled)
	if qErr != nil {
		if !c.conn.IsClosed() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
			_, _ = c.conn.Exec(cleanCtx, "ROLLBACK TO SAVEPOINT hesper_export_seq")
			_, _ = c.conn.Exec(cleanCtx, "RELEASE SAVEPOINT hesper_export_seq")
			cancel()
		}
		var pgErr *pgconn.PgError
		if errors.As(qErr, &pgErr) {
			if pgErr.Code == "42501" {
				return 0, false, fmt.Sprintf("当前账号对所属序列 %s.%s 缺少 SELECT 权限，无法读取序列当前状态", seqSchema, seqName), nil
			}
			return 0, false, fmt.Sprintf("无法读取所属序列 %s.%s 当前状态 (%s): %s", seqSchema, seqName, pgErr.Code, pgErr.Message), nil
		}
		return 0, false, "", c.classifyError(qErr)
	}
	if _, relErr := c.conn.Exec(ctx, "RELEASE SAVEPOINT hesper_export_seq"); relErr != nil {
		return 0, false, "", c.classifyError(relErr)
	}
	return lastVal, isCalled, "", nil
}

func buildPGCreateSequenceSQL(seq pgOwnedSeqRow) string {
	cycleKW := "NO CYCLE"
	if seq.seqCycle {
		cycleKW = "CYCLE"
	}
	return fmt.Sprintf(
		"CREATE SEQUENCE %s.%s AS %s START WITH %d INCREMENT BY %d MINVALUE %d MAXVALUE %d CACHE %d %s;",
		QuoteIdent(seq.seqSchema), QuoteIdent(seq.seqName),
		seq.seqType, seq.seqStart, seq.seqIncrement, seq.seqMin, seq.seqMax, seq.seqCache, cycleKW,
	)
}

func buildPGIdentitySeqOptions(seq pgOwnedSeqRow) string {
	cycleKW := "NO CYCLE"
	if seq.seqCycle {
		cycleKW = "CYCLE"
	}
	return fmt.Sprintf(
		"SEQUENCE NAME %s.%s START WITH %d INCREMENT BY %d MINVALUE %d MAXVALUE %d CACHE %d %s",
		QuoteIdent(seq.seqSchema), QuoteIdent(seq.seqName),
		seq.seqStart, seq.seqIncrement, seq.seqMin, seq.seqMax, seq.seqCache, cycleKW,
	)
}

func checkUnsupportedPGColumnType(colName, typType, typSchema, typName, elemTypType, elemTypSchema, elemTypName string) string {
	if reason := describeUnsupportedPGType(colName, typType, typSchema, typName); reason != "" {
		return reason
	}
	if elemTypName != "" {
		if reason := describeUnsupportedPGType(colName, elemTypType, elemTypSchema, elemTypName); reason != "" {
			return reason
		}
	}
	return ""
}

func describeUnsupportedPGType(colName, typType, typSchema, typName string) string {
	qual := typName
	if typSchema != "" {
		qual = typSchema + "." + typName
	}
	switch typType {
	case "d":
		return fmt.Sprintf("列 %s 依赖用户自定义域类型 (DOMAIN): %s", colName, qual)
	case "e":
		return fmt.Sprintf("列 %s 依赖用户自定义枚举类型 (ENUM): %s", colName, qual)
	case "c":
		return fmt.Sprintf("列 %s 依赖用户自定义复合类型 (COMPOSITE): %s", colName, qual)
	}
	if typSchema != "" && typSchema != "pg_catalog" {
		return fmt.Sprintf("列 %s 依赖非内置自定义/扩展类型: %s", colName, qual)
	}
	return ""
}
