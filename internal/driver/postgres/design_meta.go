package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var _ driver.TableDesignInspector = (*Conn)(nil)

// InspectTableDesign implements driver.TableDesignInspector for PostgreSQL.
// Runs inside a short read-only transaction (or savepoint if already in a transaction) with
// search_path pinned to '' so format_type, pg_get_expr, pg_get_constraintdef, pg_get_indexdef,
// pg_get_triggerdef, and pg_get_viewdef return deterministic, schema-qualified definitions.
// Computes a deterministic SHA-256 fingerprint incorporating physical (DatabaseOID, SchemaOID,
// RelationOID, relfilenode) identity plus all structural metadata.
func (c *Conn) InspectTableDesign(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
	if schema == "" {
		schema = "public"
	}
	if db == "" {
		c.mu.Lock()
		db = c.currentDB
		c.mu.Unlock()
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL 表设计器缺少目标表名", "")
	}

	txStatus := c.conn.PgConn().TxStatus()
	switch txStatus {
	case 'E':
		return nil, dto.NewAppError(dto.ErrTxAborted, "PostgreSQL 当前事务已中止，无法读取表设计元数据", "")
	case 'T':
		// Inside a caller-managed transaction, we cannot change isolation level; the savepoint
		// preserves the caller's existing transaction/snapshot isolation (callers requiring
		// cross-query snapshot isolation in an open tx should lock the target table first).
		if _, err := c.conn.Exec(ctx, "SAVEPOINT hesper_design_meta"); err != nil {
			return nil, c.classifyError(err)
		}
		defer func() {
			if c.conn.IsClosed() {
				return
			}
			cleanCtx, cancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
			defer cancel()
			_, _ = c.conn.Exec(cleanCtx, "ROLLBACK TO SAVEPOINT hesper_design_meta")
			_, _ = c.conn.Exec(cleanCtx, "RELEASE SAVEPOINT hesper_design_meta")
		}()
	default:
		if _, err := c.conn.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
			return nil, c.classifyError(err)
		}
		defer func() {
			_ = c.rollbackTx()
		}()
	}

	if _, err := c.conn.Exec(ctx, "SET LOCAL search_path = ''"); err != nil {
		return nil, c.classifyError(err)
	}

	return c.inspectTableDesignInScope(ctx, db, schema, table)
}

func (c *Conn) inspectTableDesignInScope(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
	var (
		dbOID, schemaOID, relOID, relFileNode uint32
		relKind, amName, tableComment         string
		hasInherits                           bool
	)
	err := c.conn.QueryRow(ctx, `
		SELECT d.oid,
		       n.oid,
		       c.oid,
		       c.relfilenode,
		       c.relkind::text,
		       COALESCE(am.amname, 'heap'),
		       COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), ''),
		       EXISTS (SELECT 1 FROM pg_catalog.pg_inherits inh WHERE inh.inhrelid = c.oid OR inh.inhparent = c.oid)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_database d ON d.datname = pg_catalog.current_database()
		LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
		WHERE n.nspname = $1 AND c.relname = $2`,
		pgx.QueryExecModeExec, schema, table).Scan(
		&dbOID, &schemaOID, &relOID, &relFileNode, &relKind, &amName, &tableComment, &hasInherits,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不存在", schema, table), table)
		}
		return nil, c.classifyError(err)
	}

	spec := &dto.TableDesignSpec{
		Database:    db,
		Schema:      schema,
		Table:       table,
		Dialect:     dto.EnginePostgres,
		Engine:      amName,
		Comment:     tableComment,
		Columns:     make([]dto.DesignerColumn, 0),
		Indexes:     make([]dto.DesignerIndex, 0),
		ForeignKeys: make([]dto.DesignerForeignKey, 0),
		Checks:      make([]dto.DesignerCheck, 0),
		ReadOnly:    c.readOnly,
		TableIdentity: &dto.TableIdentity{
			DatabaseOID: dbOID,
			SchemaOID:   schemaOID,
			RelationOID: relOID,
		},
	}

	switch relKind {
	case "r":
		// Ordinary base table.
	case "p":
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持在表设计器中修改 PostgreSQL 分区表 (%s.%s, relkind=p)", schema, table))
	default:
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 不是普通基表 (relkind=%s)", schema, table, relKind))
		return spec, nil
	}
	if hasInherits {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持在表设计器中修改参与表继承 (INHERITS) 的 PostgreSQL 表 (%s.%s)", schema, table))
	}

	// 1. Owned sequences (to identify SERIAL/BIGSERIAL auto-increment columns alongside IDENTITY).
	ownedSeqs, err := c.loadOwnedSequencesForExport(ctx, relOID)
	if err != nil {
		return nil, err
	}
	ownedAttnums := make(map[int16]bool, len(ownedSeqs))
	for _, seq := range ownedSeqs {
		ownedAttnums[seq.colAttnum] = true
	}

	// 2. Columns from pg_attribute + pg_attrdef + pg_description + pg_collation.
	colRows, err := c.conn.Query(ctx, `
		SELECT a.attnum,
		       a.attname,
		       pg_catalog.format_type(a.atttypid, a.atttypmod),
		       a.attnotnull,
		       COALESCE(pg_catalog.pg_get_expr(ad.adbin, ad.adrelid), ''),
		       ad.adbin IS NOT NULL,
		       COALESCE(a.attgenerated::text, ''),
		       COALESCE(a.attidentity::text, ''),
		       COALESCE(pg_catalog.col_description(a.attrelid, a.attnum), ''),
		       a.attcollation,
		       t.typcollation,
		       COALESCE(cn.nspname, ''),
		       COALESCE(coll.collname, '')
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		LEFT JOIN pg_catalog.pg_collation coll ON coll.oid = a.attcollation
		LEFT JOIN pg_catalog.pg_namespace cn ON cn.oid = coll.collnamespace
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	attNameByNum := make(map[int16]string)
	colIdxByNum := make(map[int16]int)
	var ddlLines []string
	for colRows.Next() {
		var (
			attNum                                   int16
			colName, formatType, defaultExpr         string
			notNull, hasDefault                      bool
			attGenerated, attIdentity, colComment    string
			attCollation, typCollation               uint32
			collSchema, collName                     string
		)
		if scanErr := colRows.Scan(
			&attNum, &colName, &formatType, &notNull, &defaultExpr, &hasDefault,
			&attGenerated, &attIdentity, &colComment,
			&attCollation, &typCollation, &collSchema, &collName,
		); scanErr != nil {
			colRows.Close()
			return nil, c.classifyError(scanErr)
		}

		isGen := attGenerated != ""
		genStored := attGenerated == "s"
		genExpr := ""
		identityKind := ""
		switch attIdentity {
		case "a":
			identityKind = "always"
		case "d":
			identityKind = "by_default"
		}
		var defaultPtr *string
		if isGen {
			genExpr = strings.TrimSpace(defaultExpr)
		} else if identityKind == "" && hasDefault {
			v := strings.TrimSpace(defaultExpr)
			defaultPtr = &v
		}
		colCollSchema := ""
		colColl := ""
		if attCollation != 0 && attCollation != typCollation && collName != "" {
			colCollSchema = collSchema
			colColl = collName
		}

		attNameByNum[attNum] = colName
		colIdxByNum[attNum] = len(spec.Columns)
		spec.Columns = append(spec.Columns, dto.DesignerColumn{
			OriginalName:    colName,
			Name:            colName,
			DataType:        formatType,
			Nullable:        !notNull,
			DefaultExpr:     defaultPtr,
			AutoIncrement:   identityKind != "" || ownedAttnums[attNum],
			IdentityKind:    identityKind,
			IsGenerated:     isGen,
			GeneratedExpr:   genExpr,
			GeneratedStored: genStored,
			Comment:         colComment,
			CollationSchema: colCollSchema,
			Collation:       colColl,
		})

		var colDef strings.Builder
		fmt.Fprintf(&colDef, "  %s %s", QuoteIdent(colName), formatType)
		if colColl != "" {
			if colCollSchema != "" {
				fmt.Fprintf(&colDef, " COLLATE %s.%s", QuoteIdent(colCollSchema), QuoteIdent(colColl))
			} else {
				fmt.Fprintf(&colDef, " COLLATE %s", QuoteIdent(colColl))
			}
		}
		switch {
		case attGenerated == "s":
			fmt.Fprintf(&colDef, " GENERATED ALWAYS AS (%s) STORED", defaultExpr)
		case attGenerated == "v":
			fmt.Fprintf(&colDef, " GENERATED ALWAYS AS (%s) VIRTUAL", defaultExpr)
		case identityKind == "always":
			colDef.WriteString(" GENERATED ALWAYS AS IDENTITY")
		case identityKind == "by_default":
			colDef.WriteString(" GENERATED BY DEFAULT AS IDENTITY")
		case defaultPtr != nil:
			fmt.Fprintf(&colDef, " DEFAULT %s", *defaultPtr)
		}
		if notNull {
			colDef.WriteString(" NOT NULL")
		}
		ddlLines = append(ddlLines, colDef.String())
	}
	if err := c.rowsError(colRows); err != nil {
		colRows.Close()
		return nil, err
	}
	colRows.Close()

	// 3. Table constraints (PRIMARY KEY, UNIQUE, CHECK, FOREIGN KEY, EXCLUDE).
	// Probe pg_constraint.confdelsetcols existence so PostgreSQL <= 14 stays compatible while PG 15+
	// accurately populates DesignerForeignKey.OnDeleteColumns.
	var hasConfDelSetCols bool
	if probeErr := c.conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_attribute
			WHERE attrelid = 'pg_catalog.pg_constraint'::regclass
			  AND attname = 'confdelsetcols'
			  AND NOT attisdropped
		)`, pgx.QueryExecModeExec).Scan(&hasConfDelSetCols); probeErr != nil {
		return nil, c.classifyError(probeErr)
	}
	delSetColsExpr := "ARRAY[]::int2[]"
	if hasConfDelSetCols {
		delSetColsExpr = "COALESCE(con.confdelsetcols, ARRAY[]::int2[])"
	}

	conQuery := fmt.Sprintf(`
		SELECT con.conname,
		       con.contype::text,
		       COALESCE(con.conkey, ARRAY[]::int2[]),
		       pg_catalog.pg_get_constraintdef(con.oid, true),
		       COALESCE(rn.nspname, ''),
		       COALESCE(rc.relname, ''),
		       COALESCE(con.confupdtype::text, ''),
		       COALESCE(con.confdeltype::text, ''),
		       con.condeferrable,
		       con.condeferred,
		       con.convalidated,
		       %s,
		       CASE
		           WHEN con.contype = 'f' AND con.confrelid <> 0 THEN
		               ARRAY(
		                   SELECT a.attname
		                   FROM pg_catalog.unnest(con.confkey) WITH ORDINALITY AS u(attnum, ord)
		                   JOIN pg_catalog.pg_attribute a
		                     ON a.attrelid = con.confrelid AND a.attnum = u.attnum
		                   ORDER BY u.ord
		               )
		           ELSE ARRAY[]::text[]
		       END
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
		         con.conname`, delSetColsExpr)
	conRows, err := c.conn.Query(ctx, conQuery, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	for conRows.Next() {
		var (
			conName, conType, conDef                 string
			conKey, confDelSetCols                   []int16
			refSchema, refTable                      string
			confUpdType, confDelType                 string
			conDeferrable, conDeferred, conValidated bool
			refCols                                  []string
		)
		if scanErr := conRows.Scan(
			&conName, &conType, &conKey, &conDef,
			&refSchema, &refTable, &confUpdType, &confDelType,
			&conDeferrable, &conDeferred, &conValidated, &confDelSetCols, &refCols,
		); scanErr != nil {
			conRows.Close()
			return nil, c.classifyError(scanErr)
		}

		ddlLines = append(ddlLines, fmt.Sprintf("  CONSTRAINT %s %s", QuoteIdent(conName), conDef))

		switch conType {
		case "p":
			for idx, attNum := range conKey {
				if ci, ok := colIdxByNum[attNum]; ok {
					spec.Columns[ci].PrimaryKey = true
					spec.Columns[ci].PrimaryKeyOrdinal = idx + 1
				}
			}
		case "c":
			expr, mod := extractPGCheckDefinition(conDef)
			spec.Checks = append(spec.Checks, dto.DesignerCheck{
				OriginalName: conName,
				Name:         conName,
				Expression:   expr,
				Modifier:     mod,
			})
		case "f":
			localCols := mapPGAttNumsToNames(conKey, attNameByNum)
			onDeleteCols := mapPGAttNumsToNames(confDelSetCols, attNameByNum)
			spec.ForeignKeys = append(spec.ForeignKeys, dto.DesignerForeignKey{
				OriginalName:    conName,
				Name:            conName,
				Columns:         localCols,
				RefSchema:       refSchema,
				RefTable:        refTable,
				RefColumns:      refCols,
				OnUpdate:        decodePGFKAction(confUpdType),
				OnDelete:        decodePGFKAction(confDelType),
				OnDeleteColumns: onDeleteCols,
				Deferrable:      formatPGDeferrable(conDeferrable, conDeferred),
				Modifier:        formatPGFKModifier(conValidated),
			})
		case "x":
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表包含 PostgreSQL 排他约束 (EXCLUDE): %s", conName))
		}
	}
	if err := c.rowsError(conRows); err != nil {
		conRows.Close()
		return nil, err
	}
	conRows.Close()

	spec.CreateTableSQL = fmt.Sprintf(
		"CREATE TABLE %s.%s (\n%s\n);",
		QuoteIdent(schema), QuoteIdent(table), strings.Join(ddlLines, ",\n"),
	)

	// 4. Valid indexes on this table (including PK, UNIQUE, partial, and expression indexes).
	idxRows, err := c.conn.Query(ctx, `
		SELECT ic.relname,
		       i.indisunique,
		       i.indisprimary,
		       COALESCE(am.amname, 'btree'),
		       i.indkey::int2[],
		       i.indnkeyatts,
		       COALESCE(pg_catalog.pg_get_expr(i.indexprs, i.indrelid), ''),
		       COALESCE(pg_catalog.pg_get_expr(i.indpred, i.indrelid), ''),
		       pg_catalog.pg_get_indexdef(i.indexrelid),
		       COALESCE(con.conname, '')
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		LEFT JOIN pg_catalog.pg_am am ON am.oid = ic.relam
		LEFT JOIN pg_catalog.pg_constraint con
		  ON con.conrelid = $1
		 AND con.contype = 'u'
		 AND con.conindid = i.indexrelid
		WHERE i.indrelid = $1
		  AND i.indisvalid
		ORDER BY i.indisprimary DESC, ic.relname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	for idxRows.Next() {
		var (
			idxName, am, idxExprs, idxPred, idxDef, conName string
			isUnique, isPrimary                             bool
			indKey                                          []int16
			indNKeyAtts                                     int16
		)
		if scanErr := idxRows.Scan(
			&idxName, &isUnique, &isPrimary, &am, &indKey, &indNKeyAtts,
			&idxExprs, &idxPred, &idxDef, &conName,
		); scanErr != nil {
			idxRows.Close()
			return nil, c.classifyError(scanErr)
		}
		keyCount := int(indNKeyAtts)
		if keyCount <= 0 || keyCount > len(indKey) {
			keyCount = len(indKey)
		}
		cols := make([]string, 0, keyCount)
		isExpr := strings.TrimSpace(idxExprs) != ""
		for _, attNum := range indKey[:keyCount] {
			if attNum == 0 {
				isExpr = true
				continue
			}
			if name, ok := attNameByNum[attNum]; ok {
				cols = append(cols, name)
			}
		}
		spec.Indexes = append(spec.Indexes, dto.DesignerIndex{
			OriginalName:   idxName,
			Name:           idxName,
			Unique:         isUnique,
			Method:         strings.ToLower(strings.TrimSpace(am)),
			Columns:        cols,
			ConstraintName: conName,
			IsPrimary:      isPrimary,
			IsExpression:   isExpr,
			RawCreateSQL:   strings.TrimRight(strings.TrimSpace(idxDef), ";") + ";",
			WhereClause:    strings.TrimSpace(idxPred),
		})
	}
	if err := c.rowsError(idxRows); err != nil {
		idxRows.Close()
		return nil, err
	}
	idxRows.Close()

	// 5. Non-internal user triggers.
	trigRows, err := c.conn.Query(ctx, `
		SELECT t.tgname,
		       t.tgtype,
		       t.tgenabled::text,
		       pg_catalog.pg_get_triggerdef(t.oid, true)
		FROM pg_catalog.pg_trigger t
		WHERE t.tgrelid = $1 AND NOT t.tgisinternal
		ORDER BY t.tgname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	for trigRows.Next() {
		var tgName, tgEnabled, tgDef string
		var tgType int16
		if scanErr := trigRows.Scan(&tgName, &tgType, &tgEnabled, &tgDef); scanErr != nil {
			trigRows.Close()
			return nil, c.classifyError(scanErr)
		}
		timing, event := decodePGTriggerType(tgType)
		spec.Triggers = append(spec.Triggers, dto.DesignerTrigger{
			Name:       tgName,
			Timing:     timing,
			Event:      event,
			Status:     decodePGTriggerStatus(tgEnabled),
			Definition: strings.TrimRight(strings.TrimSpace(tgDef), ";") + ";",
		})
	}
	if err := c.rowsError(trigRows); err != nil {
		trigRows.Close()
		return nil, err
	}
	trigRows.Close()

	// 6. Direct and transitive dependent views (in creation/dependency order).
	viewRows, err := c.conn.Query(ctx, `
		WITH RECURSIVE dep_views(oid, depth) AS (
			SELECT DISTINCT rw.ev_class, 1
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_rewrite rw ON rw.oid = d.objid
			JOIN pg_catalog.pg_class vc ON vc.oid = rw.ev_class
			WHERE d.classid = 'pg_catalog.pg_rewrite'::regclass
			  AND d.refclassid = 'pg_catalog.pg_class'::regclass
			  AND d.refobjid = $1
			  AND d.deptype = 'n'
			  AND vc.relkind IN ('v', 'm')
			  AND vc.oid <> $1
			UNION
			SELECT rw.ev_class, dv.depth + 1
			FROM dep_views dv
			JOIN pg_catalog.pg_depend d ON d.refobjid = dv.oid
			JOIN pg_catalog.pg_rewrite rw ON rw.oid = d.objid
			JOIN pg_catalog.pg_class vc ON vc.oid = rw.ev_class
			WHERE d.classid = 'pg_catalog.pg_rewrite'::regclass
			  AND d.refclassid = 'pg_catalog.pg_class'::regclass
			  AND d.deptype = 'n'
			  AND vc.relkind IN ('v', 'm')
			  AND vc.oid <> dv.oid
			  AND dv.depth < 32
		)
		SELECT vn.nspname, vc.relname, COALESCE(pg_catalog.pg_get_viewdef(vc.oid, true), ''), MAX(dv.depth) AS max_depth
		FROM dep_views dv
		JOIN pg_catalog.pg_class vc ON vc.oid = dv.oid
		JOIN pg_catalog.pg_namespace vn ON vn.oid = vc.relnamespace
		GROUP BY vn.nspname, vc.relname, vc.oid
		ORDER BY max_depth ASC, vn.nspname, vc.relname`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	for viewRows.Next() {
		var vSchema, vName, vDef string
		var maxDepth int
		if scanErr := viewRows.Scan(&vSchema, &vName, &vDef, &maxDepth); scanErr != nil {
			viewRows.Close()
			return nil, c.classifyError(scanErr)
		}
		displayName := vName
		if vSchema != "" && vSchema != schema {
			displayName = vSchema + "." + vName
		}
		spec.DependentViews = append(spec.DependentViews, dto.DesignerDependentView{
			Name:       displayName,
			Definition: strings.TrimSpace(vDef),
		})
	}
	if err := c.rowsError(viewRows); err != nil {
		viewRows.Close()
		return nil, err
	}
	viewRows.Close()

	// 7. Deterministic SHA-256 fingerprint including physical PG OIDs & relfilenode.
	spec.Fingerprint = computePGDesignFingerprint(spec, relFileNode)

	return spec, nil
}

func decodePGFKAction(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "a":
		return "NO ACTION"
	case "r":
		return "RESTRICT"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	default:
		return "NO ACTION"
	}
}

func formatPGDeferrable(deferrable, deferred bool) string {
	if !deferrable {
		return ""
	}
	if deferred {
		return "DEFERRABLE INITIALLY DEFERRED"
	}
	return "DEFERRABLE INITIALLY IMMEDIATE"
}

func formatPGFKModifier(validated bool) string {
	if !validated {
		return "NOT VALID"
	}
	return ""
}

func mapPGAttNumsToNames(attNums []int16, attNameByNum map[int16]string) []string {
	if len(attNums) == 0 {
		return nil
	}
	cols := make([]string, 0, len(attNums))
	for _, attNum := range attNums {
		if name, ok := attNameByNum[attNum]; ok {
			cols = append(cols, name)
		}
	}
	if len(cols) == 0 {
		return nil
	}
	return cols
}

func decodePGTriggerType(tgType int16) (timing, event string) {
	switch {
	case (tgType & 2) != 0:
		timing = "BEFORE"
	case (tgType & 64) != 0:
		timing = "INSTEAD OF"
	default:
		timing = "AFTER"
	}
	var events []string
	if (tgType & 4) != 0 {
		events = append(events, "INSERT")
	}
	if (tgType & 8) != 0 {
		events = append(events, "DELETE")
	}
	if (tgType & 16) != 0 {
		events = append(events, "UPDATE")
	}
	if (tgType & 32) != 0 {
		events = append(events, "TRUNCATE")
	}
	return timing, strings.Join(events, " OR ")
}

func decodePGTriggerStatus(code string) string {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "O":
		return "ENABLED"
	case "D":
		return "DISABLED"
	case "R":
		return "REPLICA"
	case "A":
		return "ALWAYS"
	default:
		return strings.TrimSpace(code)
	}
}

func extractPGCheckDefinition(conDef string) (expr string, modifier string) {
	trimmed := strings.TrimSpace(conDef)
	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "CHECK ") {
		trimmed = strings.TrimSpace(trimmed[len("CHECK "):])
	} else if strings.HasPrefix(upper, "CHECK(") {
		trimmed = strings.TrimSpace(trimmed[len("CHECK"):])
	}
	if len(trimmed) < 2 || trimmed[0] != '(' {
		return trimmed, ""
	}
	closeIdx := findPGMatchingRParen(trimmed, 0)
	if closeIdx < 0 {
		return trimmed, ""
	}
	expr = strings.TrimSpace(trimmed[1:closeIdx])
	modifier = strings.TrimSpace(trimmed[closeIdx+1:])
	return expr, modifier
}

func extractPGCheckExpression(conDef string) string {
	expr, _ := extractPGCheckDefinition(conDef)
	return expr
}

func findPGMatchingRParen(s string, openIdx int) int {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '(' {
		return -1
	}
	depth := 0
	inSingle := false
	inDouble := false
	for i := openIdx; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func computePGDesignFingerprint(spec *dto.TableDesignSpec, relFileNode uint32) string {
	payload := struct {
		Dialect        dto.EngineType              `json:"dialect"`
		Database       string                      `json:"database"`
		Schema         string                      `json:"schema"`
		Table          string                      `json:"table"`
		TableIdentity  *dto.TableIdentity          `json:"tableIdentity"`
		RelFileNode    uint32                      `json:"relFileNode"`
		Engine         string                      `json:"engine"`
		Comment        string                      `json:"comment"`
		CreateTableSQL string                      `json:"createTableSql"`
		Columns        []dto.DesignerColumn        `json:"columns"`
		Indexes        []dto.DesignerIndex         `json:"indexes"`
		ForeignKeys    []dto.DesignerForeignKey    `json:"foreignKeys"`
		Checks         []dto.DesignerCheck         `json:"checks"`
		Triggers       []dto.DesignerTrigger       `json:"triggers"`
		DependentViews []dto.DesignerDependentView `json:"dependentViews"`
	}{
		Dialect:        spec.Dialect,
		Database:       spec.Database,
		Schema:         spec.Schema,
		Table:          spec.Table,
		TableIdentity:  spec.TableIdentity,
		RelFileNode:    relFileNode,
		Engine:         spec.Engine,
		Comment:        spec.Comment,
		CreateTableSQL: spec.CreateTableSQL,
		Columns:        spec.Columns,
		Indexes:        spec.Indexes,
		ForeignKeys:    spec.ForeignKeys,
		Checks:         spec.Checks,
		Triggers:       spec.Triggers,
		DependentViews: spec.DependentViews,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
