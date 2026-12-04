package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	pgRollbackCleanupTimeout = 3 * time.Second
	pgGridWriteStmtName      = "hesper_grid_stmt"
	pgGridWritePortalName    = "hesper_grid_portal"
)

// GridWriteTestHooks provides deterministic synchronization points for real-PG integration tests
// exercising concurrent schema/table renames and browse identity verification failures.
// Always zero/nil in production.
type GridWriteTestHooks struct {
	BeforeBind         func(ctx context.Context)
	AfterBind          func(ctx context.Context)
	BeforeFlush        func(ctx context.Context)
	BeforeCommit       func(ctx context.Context)
	BeforeCount        func(ctx context.Context)
	FailBrowseIdentity func(schema, table string) bool
}

var (
	gridWriteHooksMu sync.RWMutex
	gridWriteHooks   GridWriteTestHooks
)

// SetGridWriteTestHooks replaces the test hooks and returns a restore callback for t.Cleanup.
func SetGridWriteTestHooks(h GridWriteTestHooks) func() {
	gridWriteHooksMu.Lock()
	prev := gridWriteHooks
	gridWriteHooks = h
	gridWriteHooksMu.Unlock()
	return func() {
		gridWriteHooksMu.Lock()
		gridWriteHooks = prev
		gridWriteHooksMu.Unlock()
	}
}

func currentGridWriteHooks() GridWriteTestHooks {
	gridWriteHooksMu.RLock()
	h := gridWriteHooks
	gridWriteHooksMu.RUnlock()
	return h
}

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// InspectWriteSchema reads the authoritative WriteSchema for PreviewGridChanges.
func (c *Conn) InspectWriteSchema(ctx context.Context, target driver.WriteTarget, clientReadOnly bool) (driver.WriteSchema, error) {
	return c.inspectWriteSchema(ctx, c.conn, target, clientReadOnly, 0)
}

// lockTableForWrite acquires an ACCESS SHARE lock on schema.table inside an active transaction via
// extended-protocol Parse of SELECT 1 (without executing the query). Parse acquires the relation lock
// without requiring system-column (tableoid) or table-level SELECT privileges; if a view/RLS policy
// triggers infinite recursion (42P17), it rolls back a savepoint and falls back to LOCK TABLE ONLY.
func (c *Conn) lockTableForWrite(ctx context.Context, tx pgx.Tx, schema, table string) error {
	qualified := QuoteIdent(schema) + "." + QuoteIdent(table)
	if _, err := tx.Exec(ctx, "SAVEPOINT hesper_write_lock"); err != nil {
		return err
	}
	c.ResetWireTracker()
	_, err := c.conn.PgConn().Prepare(ctx, "", "SELECT 1 FROM "+qualified, nil)
	if isRecursionError(err) {
		if _, rbErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT hesper_write_lock"); rbErr != nil {
			return rbErr
		}
		c.ResetWireTracker()
		_, err = tx.Exec(ctx, "LOCK TABLE ONLY "+qualified+" IN ACCESS SHARE MODE")
	}
	if err != nil {
		_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT hesper_write_lock")
		_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT hesper_write_lock")
		return err
	}
	_, err = tx.Exec(ctx, "RELEASE SAVEPOINT hesper_write_lock")
	return err
}

// BeginTableWrite starts an explicit READ COMMITTED PostgreSQL transaction (even when the role or database
// defaults to REPEATABLE READ), records the schema's pg_namespace (oid, xmin) before locking, acquires an
// ACCESS SHARE lock via protocol Parse (compatible with business-column-only grants), verifies the locked
// relation and schema row in one snapshot, and loads all write metadata strictly by the locked relation OID.
func (c *Conn) BeginTableWrite(ctx context.Context, target driver.WriteTarget, clientReadOnly bool) (driver.TableWriteTx, error) {
	schemaName := target.Schema
	if schemaName == "" {
		schemaName = "public"
	}
	if strings.TrimSpace(target.Table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "表名不能为空", "")
	}

	tx, err := c.conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, c.classifyError(err)
	}

	rollbackOnErr := func(cause error) (driver.TableWriteTx, error) {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
		_ = tx.Rollback(rbCtx)
		rbCancel()
		return nil, cause
	}

	nspBeforeLock, found, err := c.namespaceIdentityWith(ctx, tx, schemaName)
	if err != nil {
		return rollbackOnErr(c.classifyError(err))
	}
	if !found {
		return rollbackOnErr(dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("Schema %s 不存在", schemaName), ""))
	}

	if err := c.lockTableForWrite(ctx, tx, schemaName, target.Table); err != nil {
		return rollbackOnErr(c.classifyError(err))
	}

	ids, err := c.guardedIdentitiesWith(ctx, tx, schemaName, []string{target.Table})
	if err != nil {
		return rollbackOnErr(c.classifyError(err))
	}
	id, ok := ids[target.Table]
	if !ok || id.namespace != nspBeforeLock {
		return rollbackOnErr(dto.NewAppError(
			dto.ErrSchemaChanged,
			fmt.Sprintf("目标表所属 Schema「%s」在加锁期间发生变化，已中止并回滚，请重新读取表数据", schemaName),
			fmt.Sprintf("nspBefore=%+v found=%v", nspBeforeLock, ok),
		))
	}

	ws, err := c.inspectWriteSchema(ctx, tx, driver.WriteTarget{
		Database: target.Database,
		Schema:   schemaName,
		Table:    target.Table,
	}, clientReadOnly, uint32(id.relation.OID))
	if err != nil {
		return rollbackOnErr(err)
	}

	return &pgTableWriteTx{
		conn:         c,
		tx:           tx,
		schema:       ws,
		schemaName:   schemaName,
		tableName:    target.Table,
		lockedRelOID: id.relation.OID,
		nspIdentity:  nspBeforeLock,
	}, nil
}

func (c *Conn) inspectWriteSchema(ctx context.Context, q pgQuerier, target driver.WriteTarget, clientReadOnly bool, lockedRelOID uint32) (driver.WriteSchema, error) {
	schemaName := target.Schema
	if schemaName == "" {
		schemaName = "public"
	}
	dbName := target.Database
	if dbName == "" {
		c.mu.Lock()
		dbName = c.currentDB
		c.mu.Unlock()
	}

	// Verify target relation exists, read its physical (database, schema, relation) OIDs, inspect its relkind,
	// and detect legacy INHERITS parents (fail-closed). When lockedRelOID != 0 (inside BeginTableWrite), resolve
	// strictly by c.oid and verify the locked relation still bears (schemaName, target.Table).
	var (
		dbOID, schemaOID, relOID uint32
		actualSchema, actualRel  string
		relKind                  string
		hasInheritChildren       bool
		err                      error
	)
	if lockedRelOID != 0 {
		err = q.QueryRow(ctx, `
			SELECT d.oid, n.oid, c.oid, n.nspname, c.relname, c.relkind::text,
			       EXISTS (SELECT 1 FROM pg_inherits inh WHERE inh.inhparent = c.oid)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_database d ON d.datname = current_database()
			WHERE c.oid = $1`,
			pgx.QueryExecModeExec, lockedRelOID).Scan(
			&dbOID, &schemaOID, &relOID, &actualSchema, &actualRel, &relKind, &hasInheritChildren,
		)
	} else {
		err = q.QueryRow(ctx, `
			SELECT d.oid, n.oid, c.oid, n.nspname, c.relname, c.relkind::text,
			       EXISTS (SELECT 1 FROM pg_inherits inh WHERE inh.inhparent = c.oid)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_database d ON d.datname = current_database()
			WHERE n.nspname = $1 AND c.relname = $2`,
			pgx.QueryExecModeExec, schemaName, target.Table).Scan(
			&dbOID, &schemaOID, &relOID, &actualSchema, &actualRel, &relKind, &hasInheritChildren,
		)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return driver.WriteSchema{}, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不存在", schemaName, target.Table), "")
		}
		return driver.WriteSchema{}, c.classifyError(err)
	}
	if actualSchema != schemaName || actualRel != target.Table {
		return driver.WriteSchema{}, dto.NewAppError(
			dto.ErrSchemaChanged,
			fmt.Sprintf("目标表在加锁前后名称或所属 Schema 已发生变化 (%s.%s -> %s.%s)", schemaName, target.Table, actualSchema, actualRel),
			fmt.Sprintf("lockedOid=%d", relOID),
		)
	}

	isBaseTable := relKind == "r" || relKind == "p"
	isLegacyInheritParent := relKind == "r" && hasInheritChildren

	pkCols, err := c.loadPrimaryKeyColumnsByOID(ctx, q, relOID)
	if err != nil {
		return driver.WriteSchema{}, err
	}
	pkSet := make(map[string]bool, len(pkCols))
	for _, k := range pkCols {
		pkSet[k] = true
	}

	// Query column definitions strictly by resolved relation OID (never re-resolving by schema.table name).
	rows, err := q.Query(ctx, `
		SELECT a.attname,
		       format_type(a.atttypid, a.atttypmod),
		       NOT a.attnotnull,
		       COALESCE(pg_get_expr(ad.adbin, ad.adrelid), ''),
		       ad.adbin IS NOT NULL,
		       COALESCE(col_description(a.attrelid, a.attnum), ''),
		       a.attnum,
		       COALESCE(a.attgenerated::text, ''),
		       COALESCE(a.attidentity::text, ''),
		       COALESCE(coll.collname, ''),
		       COALESCE(coll.collisdeterministic, true),
		       t.typtype::text,
		       t.typname
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		LEFT JOIN pg_collation coll ON coll.oid = a.attcollation
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return driver.WriteSchema{}, c.classifyError(err)
	}
	defer rows.Close()

	var writeCols []driver.WriteColumn
	colByName := make(map[string]driver.WriteColumn)
	for rows.Next() {
		var (
			name, formatType, defaultVal, comment string
			nullable, hasDefault, deterministic   bool
			attNum                                int
			attGenerated, attIdentity, collName   string
			typType, typName                      string
		)
		if err := rows.Scan(
			&name, &formatType, &nullable, &defaultVal, &hasDefault, &comment, &attNum,
			&attGenerated, &attIdentity, &collName, &deterministic, &typType, &typName,
		); err != nil {
			return driver.WriteSchema{}, err
		}

		wc := buildPGWriteColumn(name, formatType, nullable, pkSet[name], defaultVal, hasDefault, comment, attNum, attGenerated, attIdentity, collName, deterministic, typType, typName)
		writeCols = append(writeCols, wc)
		colByName[name] = wc
	}
	if err := c.rowsError(rows); err != nil {
		return driver.WriteSchema{}, err
	}

	edit := dto.TableEditability{
		CanWrite:           !clientReadOnly && !c.readOnly && isBaseTable,
		RowIdentity:        dto.RowIdentityNone,
		BatchTransactional: isBaseTable,
		StorageEngine:      "heap",
	}
	if clientReadOnly || c.readOnly {
		edit.Reasons = append(edit.Reasons, "read_only_connection")
	}
	if !isBaseTable {
		edit.Reasons = append(edit.Reasons, "non_base_table:"+relKind)
	}

	if isLegacyInheritParent {
		// Legacy INHERITS parent table PK/UNIQUE constraints do not span child tables, so row-targeted
		// UPDATE/DELETE on the parent could match a child row with the same key.
		edit.Reasons = append(edit.Reasons, "legacy_inheritance_parent")
	} else if len(pkCols) > 0 && allPGColsKeyComparable(pkCols, colByName) {
		// 1. Check primary key (excluding INCLUDE columns via indnkeyatts; verify all key columns are comparable).
		edit.RowIdentity = dto.RowIdentityPrimaryKey
		edit.KeyColumns = pkCols
	} else {
		// 2. Check non-partial, non-expression UNIQUE indexes covering only NOT NULL & key-comparable columns.
		uniqueCandidates, uerr := c.loadUniqueNotNullIndexesByOID(ctx, q, relOID)
		if uerr != nil {
			return driver.WriteSchema{}, uerr
		}
		for _, cand := range uniqueCandidates {
			if allPGColsKeyComparable(cand, colByName) {
				edit.RowIdentity = dto.RowIdentityUniqueNotNull
				edit.KeyColumns = cand
				break
			}
		}
	}

	if edit.RowIdentity == dto.RowIdentityNone && !isLegacyInheritParent {
		if len(pkCols) > 0 {
			edit.Reasons = append(edit.Reasons, "primary_key_not_comparable")
		} else {
			edit.Reasons = append(edit.Reasons, "no_stable_unique_key")
		}
	}

	return driver.WriteSchema{
		Dialect:  dto.EnginePostgres,
		Database: dbName,
		Schema:   schemaName,
		Table:    target.Table,
		Identity: &dto.TableIdentity{
			DatabaseOID: dbOID,
			SchemaOID:   schemaOID,
			RelationOID: relOID,
		},
		StorageEngine: "heap",
		Editability:   edit,
		Columns:       writeCols,
	}, nil
}

func allPGColsKeyComparable(cols []string, colMap map[string]driver.WriteColumn) bool {
	if len(cols) == 0 {
		return false
	}
	for _, name := range cols {
		wc, ok := colMap[name]
		if !ok || !wc.KeyComparable || wc.Detail.Nullable {
			return false
		}
	}
	return true
}

func buildPGWriteColumn(
	name, formatType string,
	nullable, isPK bool,
	defaultVal string,
	hasDefault bool,
	comment string,
	attNum int,
	attGenerated, attIdentity, collName string,
	deterministic bool,
	typType, typName string,
) driver.WriteColumn {
	genKind := ""
	if attGenerated == "s" {
		genKind = "stored"
	}
	identKind := ""
	autoInc := strings.Contains(strings.ToLower(defaultVal), "nextval(")
	switch attIdentity {
	case "a":
		identKind = "always"
		autoInc = true
	case "d":
		identKind = "by_default"
		autoInc = true
	}

	strategy, keyComparable, insertable, updatable, roReason := classifyPGType(formatType, typType, typName, deterministic)

	if genKind != "" {
		insertable = false
		updatable = false
		roReason = "生成列由数据库自动计算，不可直接写入"
	} else if identKind == "always" {
		insertable = false
		updatable = false
		roReason = "GENERATED ALWAYS AS IDENTITY 列由数据库自动生成，不可直接写入"
	}

	return driver.WriteColumn{
		Detail: dto.ColumnDetail{
			Name:           name,
			DataType:       formatType,
			ColumnType:     formatType,
			Collation:      collName,
			Nullable:       nullable,
			IsPrimaryKey:   isPK,
			DefaultValue:   defaultVal,
			HasDefault:     hasDefault,
			AutoIncrement:  autoInc,
			GeneratedKind:  genKind,
			IdentityKind:   identKind,
			Insertable:     insertable,
			Updatable:      updatable,
			ReadOnlyReason: roReason,
			Comment:        comment,
			OrdinalPos:     attNum,
		},
		NativeType:      formatType,
		Collation:       collName,
		Deterministic:   deterministic,
		CompareStrategy: strategy,
		KeyComparable:   keyComparable,
	}
}

func classifyPGType(formatType, typType, typName string, deterministic bool) (
	strategy driver.CompareStrategy,
	keyComparable bool,
	insertable bool,
	updatable bool,
	readOnlyReason string,
) {
	lowType := strings.ToLower(strings.TrimSpace(typName))
	lowFmt := strings.ToLower(strings.TrimSpace(formatType))

	// Arrays, composites, ranges, multiranges: unsupported in v1 inline editing.
	if strings.HasPrefix(lowType, "_") || strings.HasSuffix(lowFmt, "[]") ||
		typType == "c" || typType == "r" || typType == "m" {
		return driver.CompareUnsupported, false, true, false, "首版暂不支持复合/数组/范围类型的行内并发校验编辑"
	}

	// Enums support exact equality and stable keys.
	if typType == "e" {
		return driver.CompareExact, true, true, true, ""
	}

	switch lowType {
	case "bytea":
		return driver.CompareUnsupported, false, false, false, "二进制 BYTEA 列暂不支持行内编辑"
	case "float4", "float8":
		return driver.CompareUnsupported, false, true, false, "浮点列首版暂不支持行内并发校验编辑，请通过 SQL 编辑器修改"
	case "xml", "point", "line", "lseg", "box", "path", "polygon", "circle", "tsvector", "tsquery", "pg_lsn", "pg_snapshot", "txid_snapshot":
		return driver.CompareUnsupported, false, true, false, "首版暂不支持该类型的行内并发校验编辑"
	case "json":
		// PostgreSQL json has no '=' operator; compare raw stored text via col::text = $n.
		return driver.ComparePGJSONText, false, true, true, ""
	case "jsonb":
		return driver.ComparePGJSONB, true, true, true, ""
	case "citext":
		// citext is case-insensitive even when collisdeterministic is true; compare with COLLATE "C".
		return driver.ComparePGCCollation, true, true, true, ""
	case "bpchar":
		// Fixed-length CHAR(n) pads values with trailing spaces; casting to ::text strips them and would
		// cause false conflicts against padded original values. Compare as bpchar under COLLATE "C".
		if !deterministic {
			return driver.ComparePGCCollationBPChar, true, true, true, ""
		}
		return driver.CompareExact, true, true, true, ""
	case "text", "varchar", "char", "name":
		if !deterministic {
			return driver.ComparePGCCollation, true, true, true, ""
		}
		return driver.CompareExact, true, true, true, ""
	case "int2", "int4", "int8", "numeric", "bool", "uuid",
		"date", "time", "timetz", "timestamp", "timestamptz", "interval",
		"inet", "cidr", "macaddr", "macaddr8", "bit", "varbit", "money", "oid":
		return driver.CompareExact, true, true, true, ""
	default:
		// Conservative fallback for custom/domain/extension types.
		if typType == "d" {
			return driver.CompareUnsupported, false, true, false, "首版暂不支持自定义 Domain 类型的行内并发校验编辑"
		}
		return driver.CompareUnsupported, false, true, false, "首版暂不支持该扩展类型的行内并发校验编辑"
	}
}

func (c *Conn) loadPrimaryKeyColumnsByOID(ctx context.Context, q pgQuerier, relOID uint32) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT a.attname
		FROM pg_index i
		JOIN unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON k.ord <= i.indnkeyatts
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum AND a.attnum > 0 AND NOT a.attisdropped
		WHERE i.indrelid = $1
		  AND i.indisprimary AND i.indisvalid AND i.indisready
		ORDER BY k.ord`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, err
		}
		cols = append(cols, col)
	}
	return cols, c.rowsError(rows)
}

func (c *Conn) loadPrimaryKeyColumnsWith(ctx context.Context, q pgQuerier, schema, table string) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT a.attname
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON k.ord <= i.indnkeyatts
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum AND a.attnum > 0 AND NOT a.attisdropped
		WHERE n.nspname = $1 AND c.relname = $2
		  AND i.indisprimary AND i.indisvalid AND i.indisready
		ORDER BY k.ord`, pgx.QueryExecModeExec, schema, table)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, err
		}
		cols = append(cols, col)
	}
	return cols, c.rowsError(rows)
}

func (c *Conn) loadUniqueNotNullIndexesByOID(ctx context.Context, q pgQuerier, relOID uint32) ([][]string, error) {
	rows, err := q.Query(ctx, `
		SELECT i.indexrelid,
		       k.attnum,
		       COALESCE(a.attname, ''),
		       COALESCE(a.attnotnull, false)
		FROM pg_index i
		JOIN unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON k.ord <= i.indnkeyatts
		LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum AND a.attnum > 0 AND NOT a.attisdropped
		WHERE i.indrelid = $1
		  AND i.indisunique AND NOT i.indisprimary
		  AND i.indisvalid AND i.indisready
		  AND i.indpred IS NULL
		ORDER BY i.indexrelid, k.ord`, pgx.QueryExecModeExec, relOID)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	type idxAccum struct {
		cols  []string
		valid bool
	}
	var order []uint32
	byID := make(map[uint32]*idxAccum)
	for rows.Next() {
		var idxOID uint32
		var attNum int
		var colName string
		var notNull bool
		if err := rows.Scan(&idxOID, &attNum, &colName, &notNull); err != nil {
			return nil, err
		}
		acc, ok := byID[idxOID]
		if !ok {
			acc = &idxAccum{valid: true}
			byID[idxOID] = acc
			order = append(order, idxOID)
		}
		// attnum == 0 means an expression index column; nullable column disqualifies unique-not-null key.
		if attNum <= 0 || colName == "" || !notNull {
			acc.valid = false
			continue
		}
		acc.cols = append(acc.cols, colName)
	}
	if err := c.rowsError(rows); err != nil {
		return nil, err
	}

	var out [][]string
	for _, oid := range order {
		acc := byID[oid]
		if acc.valid && len(acc.cols) > 0 {
			out = append(out, acc.cols)
		}
	}
	return out, nil
}

// --- pgTableWriteTx ---

type pgTableWriteTx struct {
	conn            *Conn
	tx              pgx.Tx
	schema          driver.WriteSchema
	schemaName      string
	tableName       string
	lockedRelOID    int64
	nspIdentity     pgNamespaceIdentity
	done            bool
	commitAttempted bool
}

func (t *pgTableWriteTx) Schema() driver.WriteSchema { return t.schema }

// verifyGuard confirms under a fresh READ COMMITTED snapshot that schemaName.tableName still resolves
// to the exact locked relation OID and the exact never-renamed pg_namespace (oid, xmin) captured before locking.
func (t *pgTableWriteTx) verifyGuard(ctx context.Context) error {
	ids, err := t.conn.guardedIdentitiesWith(ctx, t.tx, t.schemaName, []string{t.tableName})
	if err != nil {
		return t.conn.classifyError(err)
	}
	cur, ok := ids[t.tableName]
	if !ok || cur.relation.OID != t.lockedRelOID || cur.relation.Kind != dto.ObjectTable || cur.namespace != t.nspIdentity {
		return dto.NewAppError(
			dto.ErrSchemaChanged,
			fmt.Sprintf("目标表或所属 Schema「%s.%s」在写入事务期间发生变化，已中止并回滚事务，请重新读取表数据", t.schemaName, t.tableName),
			fmt.Sprintf("lockedRelOID=%d expectedNsp=%+v found=%v cur=%+v", t.lockedRelOID, t.nspIdentity, ok, cur),
		)
	}
	return nil
}

func watchPGConnDeadline(ctx context.Context, pgConn *pgconn.PgConn, tracked *driver.TrackedConn) func() {
	setDL := func(t time.Time) {
		if tracked != nil {
			_ = tracked.SetDeadline(t)
			return
		}
		if pgConn != nil {
			if nc := pgConn.Conn(); nc != nil {
				_ = nc.SetDeadline(t)
			}
		}
	}
	if ctx == nil {
		return func() {}
	}
	if ctx.Err() != nil {
		setDL(time.Unix(1, 0))
		return func() {}
	}
	if dl, ok := ctx.Deadline(); ok {
		setDL(dl)
	}
	stopAfter := context.AfterFunc(ctx, func() {
		setDL(time.Unix(1, 0))
	})
	return func() {
		if stopAfter() && ctx.Err() == nil {
			setDL(time.Time{})
		}
	}
}

func closePGConnBounded(pgConn *pgconn.PgConn, tracked *driver.TrackedConn) {
	if pgConn == nil {
		return
	}
	dl := time.Now().Add(pgRollbackCleanupTimeout)
	if tracked != nil {
		_ = tracked.SetDeadline(dl)
	} else if nc := pgConn.Conn(); nc != nil {
		_ = nc.SetDeadline(dl)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
	defer cancel()
	if err := pgConn.Close(closeCtx); err != nil {
		if nc := pgConn.Conn(); nc != nil {
			_ = nc.Close()
		}
	}
}

func (t *pgTableWriteTx) execProtocolRoundTrip(
	ctx context.Context,
	send func(fe *pgproto3.Frontend),
) (pgconn.CommandTag, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return pgconn.CommandTag{}, false, err
		}
	} else {
		ctx = context.Background()
	}
	if h := currentGridWriteHooks().BeforeFlush; h != nil {
		h(ctx)
	}
	pgConn := t.conn.conn.PgConn()
	stopWatch := watchPGConnDeadline(ctx, pgConn, t.conn.tracked)
	defer stopWatch()

	fe := pgConn.Frontend()
	send(fe)
	fe.SendSync(&pgproto3.Sync{})
	if err := fe.Flush(); err != nil {
		closePGConnBounded(pgConn, t.conn.tracked)
		if ctx.Err() != nil {
			return pgconn.CommandTag{}, false, ctx.Err()
		}
		return pgconn.CommandTag{}, false, err
	}

	var (
		tag             pgconn.CommandTag
		sawBindComplete bool
		pgErr           *pgconn.PgError
	)
	for {
		msg, err := pgConn.ReceiveMessage(ctx)
		if err != nil {
			closePGConnBounded(pgConn, t.conn.tracked)
			if ctx.Err() != nil {
				return tag, sawBindComplete, ctx.Err()
			}
			return tag, sawBindComplete, err
		}
		switch m := msg.(type) {
		case *pgproto3.BindComplete:
			sawBindComplete = true
		case *pgproto3.CommandComplete:
			tag = pgconn.NewCommandTag(string(m.CommandTag))
		case *pgproto3.ErrorResponse:
			if pgErr == nil {
				pgErr = pgconn.ErrorResponseToPgError(m)
			}
		case *pgproto3.ReadyForQuery:
			if pgErr != nil {
				return tag, sawBindComplete, pgErr
			}
			return tag, sawBindComplete, nil
		}
	}
}

func (t *pgTableWriteTx) closePortalAndStmtBestEffort() {
	pgConn := t.conn.conn.PgConn()
	if pgConn.IsClosed() || pgConn.TxStatus() == 'E' {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
	defer cancel()
	_, _, _ = t.execProtocolRoundTrip(ctx, func(fe *pgproto3.Frontend) {
		fe.SendClose(&pgproto3.Close{ObjectType: 'P', Name: pgGridWritePortalName})
		fe.SendClose(&pgproto3.Close{ObjectType: 'S', Name: pgGridWriteStmtName})
	})
}

// Exec binds each grid DML step to a named portal (Parse + Bind + Sync) WITHOUT executing it,
// re-verifies the locked relation OID and pg_namespace (oid, xmin) under a fresh READ COMMITTED snapshot
// after BindComplete, and ONLY THEN sends Execute. If a concurrent schema rename/swap occurred before or
// during binding, the transaction aborts before any row write, trigger, or sequence nextval can run.
func (t *pgTableWriteTx) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	var eqb pgx.ExtendedQueryBuilder
	if err := eqb.Build(t.conn.conn.TypeMap(), nil, stmt.Args); err != nil {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrInvalidArgument, "参数编码失败", err.Error())
	}

	if h := currentGridWriteHooks().BeforeBind; h != nil {
		h(ctx)
	}

	t.conn.ResetWireTracker()
	_, sawBindComplete, err := t.execProtocolRoundTrip(ctx, func(fe *pgproto3.Frontend) {
		fe.SendClose(&pgproto3.Close{ObjectType: 'P', Name: pgGridWritePortalName})
		fe.SendClose(&pgproto3.Close{ObjectType: 'S', Name: pgGridWriteStmtName})
		fe.SendParse(&pgproto3.Parse{Name: pgGridWriteStmtName, Query: stmt.SQL})
		fe.SendBind(&pgproto3.Bind{
			DestinationPortal:    pgGridWritePortalName,
			PreparedStatement:    pgGridWriteStmtName,
			ParameterFormatCodes: eqb.ParamFormats,
			Parameters:           eqb.ParamValues,
		})
	})
	if err != nil {
		return driver.ExecFact{}, t.conn.classifyError(err)
	}
	if !sawBindComplete {
		t.closePortalAndStmtBestEffort()
		return driver.ExecFact{}, dto.NewAppError(dto.ErrInternal, "未能完成 PostgreSQL 写入语句绑定，已中止执行", "")
	}

	if h := currentGridWriteHooks().AfterBind; h != nil {
		h(ctx)
	}

	// Verify target relation and schema row AFTER BindComplete and BEFORE Execute so a swapped table's
	// rows, triggers, or sequences are never touched.
	if err := t.verifyGuard(ctx); err != nil {
		t.closePortalAndStmtBestEffort()
		return driver.ExecFact{}, err
	}

	t.conn.ResetWireTracker()
	tag, _, err := t.execProtocolRoundTrip(ctx, func(fe *pgproto3.Frontend) {
		fe.SendExecute(&pgproto3.Execute{Portal: pgGridWritePortalName, MaxRows: 0})
		fe.SendClose(&pgproto3.Close{ObjectType: 'P', Name: pgGridWritePortalName})
		fe.SendClose(&pgproto3.Close{ObjectType: 'S', Name: pgGridWriteStmtName})
	})
	if err != nil {
		return driver.ExecFact{}, t.conn.classifyError(err)
	}
	return driver.ExecFact{AffectedRows: tag.RowsAffected()}, nil
}

func (t *pgTableWriteTx) Rollback(ctx context.Context) error {
	if t.done {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		// Rollback did not execute; keep t.done == false so caller can retry with a valid context.
		return err
	}
	err := t.tx.Rollback(ctx)
	if err == nil || errors.Is(err, pgx.ErrTxClosed) {
		t.done = true
		return nil
	}
	return err
}

func (t *pgTableWriteTx) Commit(ctx context.Context) driver.CommitResult {
	if t.done || t.commitAttempted {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrTxAborted, "事务已结束，无法重复提交", ""),
		}
	}
	t.commitAttempted = true
	if ctx != nil && ctx.Err() != nil {
		// Context already canceled BEFORE COMMIT was sent -> roll back with an independent bounded
		// context so the ACCESS SHARE lock is released promptly, then return NotCommitted.
		// Only mark t.done = true via t.Rollback when cleanup succeeds so a failed cleanup stays retryable.
		rbCtx, rbCancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
		rbErr := t.Rollback(rbCtx)
		rbCancel()
		appErr := t.conn.classifyError(ctx.Err())
		if rbErr != nil && appErr != nil {
			appErr.Detail = fmt.Sprintf("%s; cleanup rollback failed: %v", appErr.Detail, rbErr)
		}
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     appErr,
		}
	}

	if h := currentGridWriteHooks().BeforeCommit; h != nil {
		h(ctx)
	}

	// Re-verify schema and relation identity one final time before COMMIT is placed on the wire.
	if err := t.verifyGuard(ctx); err != nil {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
		rbErr := t.Rollback(rbCtx)
		rbCancel()
		appErr := asPGAppError(err, t.conn.classifyError)
		if rbErr != nil && appErr != nil {
			appErr.Detail = fmt.Sprintf("%s; cleanup rollback failed: %v", appErr.Detail, rbErr)
		}
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     appErr,
		}
	}

	t.done = true
	t.conn.ResetWireTracker()
	err := t.tx.Commit(ctx)
	writeSent := t.conn.tracked != nil && t.conn.tracked.WriteSent()
	return ClassifyPGCommitError(err, writeSent, t.conn.classifyError)
}

func asPGAppError(err error, classify func(error) *dto.AppError) *dto.AppError {
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	return classify(err)
}

// ClassifyPGCommitError implements the strict whitelist-based tri-state commit classification for PostgreSQL.
// Exposed for direct unit testing across SQLSTATE classes (including 40003 -> Unknown and pgx.ErrTxCommitRollback -> NotCommitted).
func ClassifyPGCommitError(err error, writeSent bool, classify func(error) *dto.AppError) driver.CommitResult {
	if err == nil {
		return driver.CommitResult{Outcome: driver.CommitOutcomeCommitted}
	}

	appErr := classify(err)

	// 1. pgx explicitly observed a ROLLBACK response from PostgreSQL.
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		if appErr == nil {
			appErr = dto.NewAppError(dto.ErrTxAborted, "事务已被 PostgreSQL 回滚，未提交", err.Error())
		}
		return driver.CommitResult{Outcome: driver.CommitOutcomeNotCommitted, Err: appErr}
	}

	// 2. Zero bytes reached the wire before failure (e.g. context already canceled before send).
	if !writeSent {
		return driver.CommitResult{Outcome: driver.CommitOutcomeNotCommitted, Err: appErr}
	}

	// 3. Explicit PostgreSQL server protocol error: ONLY whitelisted rejection SQLSTATEs are NotCommitted.
	//    Critically, 40003 (statement_completion_unknown), 08* (connection), 57P01-03 (shutdown), XX* (internal)
	//    MUST fall through to CommitOutcomeUnknown!
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && isPGCommitDefinitiveNotCommitted(pgErr.Code) {
		return driver.CommitResult{Outcome: driver.CommitOutcomeNotCommitted, Err: appErr}
	}

	// 4. Conservative fail-safe: COMMIT bytes were sent and server completion is unconfirmed.
	detail := err.Error()
	sqlState := ""
	if pgErr != nil {
		sqlState = pgErr.Code
		detail = fmt.Sprintf("SQLSTATE %s: %s", pgErr.Code, pgErr.Message)
	}
	return driver.CommitResult{
		Outcome: driver.CommitOutcomeUnknown,
		Err: &dto.AppError{
			Code:      dto.ErrCommitOutcomeUnknown,
			Message:   "提交请求已发出但未收到完整确认，请先核对目标表数据状态，切勿盲目重试",
			Detail:    detail,
			SQLState:  sqlState,
			RetrySafe: false,
		},
	}
}

func isPGCommitDefinitiveNotCommitted(code string) bool {
	if len(code) < 2 {
		return false
	}
	// Explicitly exclude 40003 (statement_completion_unknown) by whitelisting concrete Class 40 rollback codes.
	switch code {
	case "40000", "40001", "40002", "40P01":
		return true
	case "40003":
		return false
	}
	switch code[:2] {
	case "22", // data_exception
		"23", // integrity_constraint_violation (incl. deferred constraints on COMMIT)
		"25", // invalid_transaction_state
		"42", // syntax_error_or_access_rule_violation
		"44", // with_check_option_violation
		"53", // insufficient_resources
		"55": // object_not_in_prerequisite_state
		return true
	}
	return false
}
