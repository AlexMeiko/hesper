package postgres

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	textTruncLimit = 64 * 1024
	binPreviewLen  = 64
)

// Opener opens physical PostgreSQL connections via pgx/v5.
type Opener struct{}

func NewOpener() *Opener { return &Opener{} }

func (o *Opener) Type() dto.EngineType { return dto.EnginePostgres }

func (o *Opener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	port := cfg.Port
	if port <= 0 {
		port = 5432
	}
	host := cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	dbName := cfg.Database
	if dbName == "" {
		dbName = "postgres"
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	pgCfg, err := pgx.ParseConfig("host=127.0.0.1 port=5432 sslmode=disable")
	if err != nil {
		return nil, err
	}
	pgCfg.Host = host
	pgCfg.Port = uint16(port)
	pgCfg.User = cfg.Username
	pgCfg.Password = cfg.Password
	pgCfg.Database = dbName
	pgCfg.ConnectTimeout = timeout
	pgCfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	if pgCfg.RuntimeParams == nil {
		pgCfg.RuntimeParams = map[string]string{}
	}
	pgCfg.RuntimeParams["application_name"] = "hesper"
	if cfg.ReadOnly {
		pgCfg.RuntimeParams["default_transaction_read_only"] = "on"
	}

	if err := configureTLS(pgCfg, cfg.TLS, host, port); err != nil {
		return nil, err
	}

	if cfg.DialContext != nil {
		// Delegate hostname resolution to the remote SSH bastion / custom transport.
		pgCfg.LookupFunc = func(_ context.Context, h string) ([]string, error) {
			return []string{h}, nil
		}
	}

	var tracked atomic.Pointer[driver.TrackedConn]
	var connecting atomic.Bool
	connecting.Store(true)
	pgCfg.DialFunc = func(dctx context.Context, network, addr string) (net.Conn, error) {
		var raw net.Conn
		var derr error
		if cfg.DialContext != nil {
			raw, derr = cfg.DialContext(dctx, network, addr)
		} else {
			d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
			raw, derr = d.DialContext(dctx, network, addr)
		}
		if derr != nil {
			return nil, derr
		}
		tc := driver.NewTrackedConn(raw)
		if connecting.Load() {
			tracked.Store(tc)
		}
		return tc, nil
	}

	conn, err := pgx.ConnectConfig(ctx, pgCfg)
	connecting.Store(false)
	if err != nil {
		// Authentication failures can arrive before PostgreSQL reports client_encoding.
		return nil, classifyPGError(err, "", cfg.ErrorCharset)
	}

	var serverVer, currentDB, currentSchema string
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT current_setting('server_version'), current_database(), pg_backend_pid(), COALESCE(current_schema(), '')").
		Scan(&serverVer, &currentDB, &pid, &currentSchema); err != nil {
		reported, fallback := pgErrorCharsets(conn, cfg.ErrorCharset)
		appErr := classifyPGError(err, reported, fallback)
		_ = conn.Close(ctx)
		return nil, appErr
	}

	connCtx, connCancel := context.WithCancel(context.Background())

	return &Conn{
		conn:          conn,
		tracked:       tracked.Load(),
		connCtx:       connCtx,
		connCancel:    connCancel,
		version:       serverVer,
		currentDB:     currentDB,
		currentSchema: currentSchema,
		backendPID:    pid,
		readOnly:      cfg.ReadOnly,
		errorCharset:  cfg.ErrorCharset,
	}, nil
}

func configureTLS(pgCfg *pgx.ConnConfig, tlsCfg dto.TLSConfig, host string, port int) error {
	// Always clear any environment- or default-derived fallback candidates.
	pgCfg.Fallbacks = nil
	tc, err := driver.BuildTLSConfig(tlsCfg, host)
	if err != nil {
		return err
	}
	mode := driver.NormalizeTLSMode(tlsCfg.Mode)
	pgCfg.TLSConfig = tc
	if mode == "prefer" {
		// Allow plaintext fallback ONLY to the exact same target host and port.
		pgCfg.Fallbacks = []*pgconn.FallbackConfig{
			{
				Host:      host,
				Port:      uint16(port),
				TLSConfig: nil,
			},
		}
	}
	return nil
}

// Conn represents one dedicated physical PostgreSQL connection.
// Notably:
//   - Does NOT implement driver.DatabaseSwitcher (PG switches DB by reconnecting to target database).
//   - Implements optional driver.SchemaSwitcher (SET search_path), driver.SequenceInspector,
//     driver.DropEvidenceInspector, driver.GuardedDropExecutor, driver.LockCappedExecutor,
//     driver.ViewDependencyInspector and driver.TableRowChecker.
type Conn struct {
	mu            sync.Mutex
	conn          *pgx.Conn
	tracked       *driver.TrackedConn
	connCtx       context.Context
	connCancel    context.CancelFunc
	version       string
	currentDB     string
	currentSchema string
	backendPID    int32
	readOnly      bool
	errorCharset  string
	closed        bool
}

func (c *Conn) Ping(ctx context.Context) error {
	return c.conn.Ping(ctx)
}

func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.connCancel()
	conn := c.conn
	c.mu.Unlock()

	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return conn.Close(ctx)
	}
	return nil
}

func (c *Conn) ServerFact(_ context.Context) (driver.ServerFact, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return driver.ServerFact{
		DetectedType:  dto.EnginePostgres,
		ServerVersion: c.version,
		CurrentDB:     c.currentDB,
		CurrentSchema: c.currentSchema,
		ServerConnID:  strconv.Itoa(int(c.backendPID)),
	}, nil
}

func (c *Conn) Dialect() dto.EngineType { return dto.EnginePostgres }

func (c *Conn) Capabilities(_ string) dto.Capabilities {
	return dto.Capabilities{
		HasDatabases:               true,
		HasSchemas:                 true,
		SwitchDBReconnects:         true,
		SupportsCancel:             true,
		SupportsViews:              true,
		SupportsMatViews:           true,
		SupportsRoutines:           true,
		SupportsTriggers:           true,
		SupportsSequences:          true,
		SupportsSavepoint:          true,
		SupportsExplain:            true,
		DDLTransactional:           true,
		SupportsSingleStmtAlterAll: true,
	}
}

func (c *Conn) ResetWireTracker() {
	if c.tracked != nil {
		c.tracked.Reset()
	}
}

func (c *Conn) WriteSent() bool {
	if c.tracked == nil {
		return false
	}
	return c.tracked.WriteSent()
}

func (c *Conn) WriteSentWithoutResponse() bool {
	if c.tracked == nil {
		return false
	}
	return c.tracked.WriteSentWithoutResponse()
}

func (c *Conn) ClassifyError(err error, _ bool) *dto.AppError {
	return c.classifyError(err)
}

// SwitchSchema implements optional driver.SchemaSwitcher for PG search_path.
func (c *Conn) SwitchSchema(ctx context.Context, schema string) error {
	if schema == "" {
		return nil
	}
	q := fmt.Sprintf("SET search_path TO %s, public", QuoteIdent(schema))
	_, err := c.conn.Exec(ctx, q)
	if err != nil {
		return c.classifyError(err)
	}
	c.mu.Lock()
	c.currentSchema = schema
	c.mu.Unlock()
	return nil
}

// Query executes a row-returning statement using pgx SimpleProtocol so RawValues() yields exact PG text format.
func (c *Conn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.ResetWireTracker()
	rows, err := c.conn.Query(c.connCtx, stmt.SQL, stmt.Args...)
	if err != nil {
		return nil, err
	}
	fds := rows.FieldDescriptions()
	cols := make([]dto.ColumnMeta, len(fds))
	for i, fd := range fds {
		typeName, kind := pgOIDTypeInfo(fd.DataTypeOID)
		cols[i] = dto.ColumnMeta{
			Name:         fd.Name,
			DatabaseType: typeName,
			Kind:         kind,
			Nullable:     true,
		}
	}
	return &pgRowStream{rows: rows, columns: cols, fds: fds}, nil
}

func (c *Conn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.ResetWireTracker()
	tag, err := c.conn.Exec(c.connCtx, stmt.SQL, stmt.Args...)
	if err != nil {
		return driver.ExecFact{}, err
	}
	return driver.ExecFact{AffectedRows: tag.RowsAffected()}, nil
}

// ExecWithContext executes a statement bound directly to ctx so dedicated OperationLease operations
// abort promptly when the connection disconnects, without altering Track B SQL editor cancel behavior.
func (c *Conn) ExecWithContext(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if err := ctx.Err(); err != nil {
		return driver.ExecFact{}, err
	}
	c.ResetWireTracker()
	tag, err := c.conn.Exec(ctx, stmt.SQL, stmt.Args...)
	if err != nil {
		return driver.ExecFact{}, err
	}
	return driver.ExecFact{AffectedRows: tag.RowsAffected()}, nil
}

// CancelInFlight sends PostgreSQL's wire CancelRequest packet.
// Because PG CancelRequest is asynchronous without a server ACK, confirmed returns false:
// if the running query exits with SQLSTATE 57014, TabSession knows PG consumed the cancel and keeps the session alive;
// if the running query finished naturally, TabSession closes the connection and marks SessionLost so late cancel cannot hit B.
func (c *Conn) CancelInFlight(ctx context.Context, _ driver.Conn) (bool, error) {
	if err := c.conn.PgConn().CancelRequest(ctx); err != nil {
		return false, err
	}
	return false, nil
}

// --- MetaInspector & optional SequenceInspector ---

func (c *Conn) ListDatabases(ctx context.Context) ([]dto.DatabaseInfo, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT d.datname, pg_encoding_to_char(d.encoding), d.datcollate
		FROM pg_database d
		WHERE d.datistemplate = false
		ORDER BY d.datname`)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []dto.DatabaseInfo
	for rows.Next() {
		var name, enc, coll string
		if err := rows.Scan(&name, &enc, &coll); err != nil {
			return nil, err
		}
		out = append(out, dto.DatabaseInfo{
			Name:      name,
			Charset:   enc,
			Collation: coll,
			IsSystem:  name == "postgres",
		})
	}
	return out, c.rowsError(rows)
}

func (c *Conn) ListSchemas(ctx context.Context, _ string) ([]string, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT nspname FROM pg_namespace
		WHERE nspname NOT LIKE 'pg_%' AND nspname <> 'information_schema'
		ORDER BY nspname`)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, c.rowsError(rows)
}

func (c *Conn) ListTables(ctx context.Context, db, schema string) ([]dto.TableSummary, error) {
	if schema == "" {
		schema = "public"
	}
	rows, err := c.conn.Query(ctx, `
		SELECT c.relname, COALESCE(c.reltuples::bigint, 0), COALESCE(obj_description(c.oid, 'pg_class'), '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
		ORDER BY c.relname`, pgx.QueryExecModeExec, schema)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []dto.TableSummary
	for rows.Next() {
		var t dto.TableSummary
		t.Database = db
		t.Schema = schema
		t.Engine = "heap"
		if err := rows.Scan(&t.Name, &t.EstimatedRows, &t.Comment); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, c.rowsError(rows)
}

func (c *Conn) ListViews(ctx context.Context, db, schema string) ([]dto.ObjectSummary, error) {
	if schema == "" {
		schema = "public"
	}
	rows, err := c.conn.Query(ctx, `
		SELECT c.relname, CASE WHEN c.relkind = 'm' THEN 'matview' ELSE 'view' END
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind IN ('v', 'm')
		ORDER BY c.relname`, pgx.QueryExecModeExec, schema)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []dto.ObjectSummary
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		out = append(out, dto.ObjectSummary{Database: db, Schema: schema, Name: name, Kind: kind})
	}
	return out, c.rowsError(rows)
}

// ListSequences implements optional driver.SequenceInspector (PostgreSQL supports sequences).
func (c *Conn) ListSequences(ctx context.Context, db, schema string) ([]dto.ObjectSummary, error) {
	if schema == "" {
		schema = "public"
	}
	rows, err := c.conn.Query(ctx, `
		SELECT c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind = 'S'
		ORDER BY c.relname`, pgx.QueryExecModeExec, schema)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []dto.ObjectSummary
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, dto.ObjectSummary{Database: db, Schema: schema, Name: name, Kind: "sequence"})
	}
	return out, c.rowsError(rows)
}

// ReadDropEvidence implements optional driver.DropEvidenceInspector. One statement, so one catalog snapshot,
// returns the identity of every target and the relations each step removes. It follows pg_depend the way DROP
// does: dropping an object also removes everything depending on it automatically or internally (owned
// sequences, partitions, indexes, rules, row types, ...) and, under CASCADE, through normal dependencies as
// well; an object whose internal part is removed (a view whose rewrite rule goes) is removed too. A dependency
// of a single column only removes that column, never the whole relation. Removed relations are matched to
// targets by OID, so a relation that took over a target's name is never counted.
func (c *Conn) ReadDropEvidence(ctx context.Context, schema string, cascade bool, stepTargets [][]string) (driver.DropEvidence, error) {
	if schema == "" {
		schema = "public"
	}
	evidence := driver.DropEvidence{Targets: map[string]driver.RelationIdentity{}, Removes: make([][]string, len(stepTargets))}
	var steps []int32
	var names []string
	stepOf := make(map[string]int)
	for k, targets := range stepTargets {
		for _, name := range targets {
			steps = append(steps, int32(k))
			names = append(names, name)
			if _, seen := stepOf[name]; !seen {
				stepOf[name] = k
			}
		}
	}
	if len(names) == 0 {
		return evidence, nil
	}

	rows, err := c.conn.Query(ctx, `
		WITH RECURSIVE input AS (
			SELECT t.step, t.name, c.oid, c.relkind
			FROM unnest($2::int[], $3::text[]) AS t(step, name)
			LEFT JOIN (pg_catalog.pg_class c
			           JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace AND n.nspname = $1)
			       ON c.relname::text = t.name
		), edges(fromclass, fromobj, fromsub, toclass, toobj, tosub) AS (
			-- Dropping an object removes what depends on it automatically, internally or as a partition,
			-- and under CASCADE through normal dependencies too.
			SELECT d.refclassid, d.refobjid, d.refobjsubid, d.classid, d.objid, d.objsubid
			FROM pg_catalog.pg_depend d
			WHERE d.deptype IN ('a', 'i', 'P', 'S') OR ($4::boolean AND d.deptype = 'n')
			UNION ALL
			-- Removing an internal part of an object removes the object it belongs to.
			SELECT d.classid, d.objid, d.objsubid, d.refclassid, d.refobjid, d.refobjsubid
			FROM pg_catalog.pg_depend d
			WHERE d.deptype = 'i'
		), doomed(step, classid, objid, objsubid) AS (
			SELECT input.step, 'pg_catalog.pg_class'::regclass::oid, input.oid, 0 FROM input WHERE input.oid IS NOT NULL
			UNION
			SELECT x.step, e.toclass, e.toobj, e.tosub
			FROM doomed x
			JOIN edges e ON e.fromclass = x.classid AND e.fromobj = x.objid
			            AND (x.objsubid = 0 OR e.fromsub = x.objsubid)
		)
		SELECT i.step, i.name, i.oid::bigint, i.relkind::text, false
		FROM input i
		WHERE i.oid IS NOT NULL
		UNION ALL
		SELECT DISTINCT x.step, NULL::text, x.objid::bigint, NULL::text, true
		FROM doomed x
		WHERE x.classid = 'pg_catalog.pg_class'::regclass AND x.objsubid = 0
		  AND x.objid IN (SELECT input.oid FROM input)`, pgx.QueryExecModeExec, schema, steps, names, cascade)
	if err != nil {
		return driver.DropEvidence{}, c.classifyError(err)
	}
	defer rows.Close()
	type removal struct {
		step int
		oid  int64
	}
	var removals []removal
	nameOf := make(map[int64]string)
	for rows.Next() {
		var step int32
		var name, relkind *string
		var oid int64
		var removed bool
		if err := rows.Scan(&step, &name, &oid, &relkind, &removed); err != nil {
			return driver.DropEvidence{}, err
		}
		if removed {
			removals = append(removals, removal{step: int(step), oid: oid})
			continue
		}
		if name != nil && relkind != nil {
			evidence.Targets[*name] = driver.RelationIdentity{OID: oid, Kind: pgRelationKind(*relkind)}
			nameOf[oid] = *name
		}
	}
	if err := c.rowsError(rows); err != nil {
		return driver.DropEvidence{}, err
	}
	for _, r := range removals {
		name, ok := nameOf[r.oid]
		// Only later steps can find a target already removed by this one.
		if later, seen := stepOf[name]; ok && seen && later > r.step {
			evidence.Removes[r.step] = append(evidence.Removes[r.step], name)
		}
	}
	for _, removed := range evidence.Removes {
		slices.Sort(removed)
	}
	return evidence, nil
}

// pgRelationKind maps pg_class.relkind to the object kinds cleanup drops. Every other kind maps to "".
func pgRelationKind(relkind string) dto.ObjectKind {
	switch relkind {
	case "r", "p":
		return dto.ObjectTable
	case "v":
		return dto.ObjectView
	case "m":
		return dto.ObjectMatView
	case "S":
		return dto.ObjectSequence
	default:
		return ""
	}
}

// pgNamespaceIdentity is the pg_namespace row a schema name resolves to. Renaming a schema rewrites its row, so
// the row keeps its xmin only as long as nobody renamed it, even if it was renamed back since.
type pgNamespaceIdentity struct {
	oid  int64
	xmin string
}

// pgGuardedIdentity is a relation found under a guarded name together with the pg_namespace row the name was
// resolved in. Both come from one row of one query, so they belong to the same catalog snapshot.
type pgGuardedIdentity struct {
	relation  driver.RelationIdentity
	namespace pgNamespaceIdentity
}

// guardedIdentities returns, for every relation of schema named in names, its identity and the identity of the
// schema row it was found in, read by one statement.
func (c *Conn) guardedIdentities(ctx context.Context, schema string, names []string) (map[string]pgGuardedIdentity, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT c.relname::text, c.oid::bigint, c.relkind::text, n.oid::bigint, n.xmin::text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname::text = ANY($2::text[])`, pgx.QueryExecModeExec, schema, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]pgGuardedIdentity, len(names))
	for rows.Next() {
		var name, relkind string
		var id pgGuardedIdentity
		if err := rows.Scan(&name, &id.relation.OID, &relkind, &id.namespace.oid, &id.namespace.xmin); err != nil {
			return nil, err
		}
		id.relation.Kind = pgRelationKind(relkind)
		out[name] = id
	}
	return out, rows.Err()
}

// namespaceIdentity returns the identity of the schema named schema; found is false when there is none.
func (c *Conn) namespaceIdentity(ctx context.Context, schema string) (id pgNamespaceIdentity, found bool, err error) {
	err = c.conn.QueryRow(ctx, `SELECT n.oid::bigint, n.xmin::text FROM pg_catalog.pg_namespace n WHERE n.nspname = $1`,
		pgx.QueryExecModeExec, schema).Scan(&id.oid, &id.xmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return pgNamespaceIdentity{}, false, nil
	}
	return id, err == nil, err
}

// lockRelationForDrop takes an ACCESS SHARE lock on the relation schema.name resolves to by only parsing a query
// that reads it (protocol Parse of the unnamed statement): parse analysis locks the relations it reads until
// the transaction ends, but privileges are checked only when a query runs. Like DROP it then needs no more than
// USAGE on the schema, so the schema owner can still drop a relation owned by another role, and nothing in the
// catalog changes, so no DDL event trigger fires. It works for tables, views, materialized views and sequences
// alike; LOCK TABLE refuses the last two. A view also gets its base relations locked in ACCESS SHARE mode.
//
// A view whose definition reaches itself again, or a table with a row security policy that does, cannot be
// parsed (42P17). useLockTable then locks it with LOCK TABLE ONLY instead, which never rewrites the relation and
// stops at views it already locked, but needs a privilege on it (SELECT is enough for ACCESS SHARE).
func (c *Conn) lockRelationForDrop(ctx context.Context, schema, name string, useLockTable bool) error {
	qualified := QuoteIdent(schema) + "." + QuoteIdent(name)
	c.ResetWireTracker()
	if useLockTable {
		_, err := c.conn.Exec(ctx, "LOCK TABLE ONLY "+qualified+" IN ACCESS SHARE MODE")
		return err
	}
	_, err := c.conn.PgConn().Prepare(ctx, "", "SELECT 1 FROM "+qualified, nil)
	return err
}

// isRecursionError reports whether err is PostgreSQL's infinite recursion error (42P17).
func isRecursionError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P17"
}

// errLockTableFallback marks a failed LOCK TABLE fallback: the relation cannot be parsed, so only LOCK TABLE can
// lock it, and that needs a privilege on it.
var errLockTableFallback = errors.New("LOCK TABLE fallback failed")

// lockGuardedRelation locks one guarded relation until the transaction ends (see lockRelationForDrop). Tables
// and views get a savepoint first: when parsing them hits infinite recursion, the savepoint is rolled back,
// which also releases whatever the failed parse locked, and LOCK TABLE takes the lock instead.
func (c *Conn) lockGuardedRelation(ctx context.Context, schema string, g driver.RelationGuard) error {
	if g.Kind != dto.ObjectTable && g.Kind != dto.ObjectView {
		return c.lockRelationForDrop(ctx, schema, g.Name, false)
	}
	exec := func(sql string) error {
		c.ResetWireTracker()
		_, err := c.conn.Exec(ctx, sql)
		return err
	}
	if err := exec("SAVEPOINT hesper_drop_guard"); err != nil {
		return err
	}
	err := c.lockRelationForDrop(ctx, schema, g.Name, false)
	if isRecursionError(err) {
		if err = exec("ROLLBACK TO SAVEPOINT hesper_drop_guard"); err != nil {
			return err
		}
		if err = c.lockRelationForDrop(ctx, schema, g.Name, true); err != nil {
			return fmt.Errorf("%w: %w", errLockTableFallback, err)
		}
	}
	if err != nil {
		return err
	}
	return exec("RELEASE SAVEPOINT hesper_drop_guard")
}

// commitTagRolledBack reports whether the server answered COMMIT with ROLLBACK, i.e. definitively did not commit.
func commitTagRolledBack(tag pgconn.CommandTag) bool {
	return strings.EqualFold(tag.String(), "ROLLBACK")
}

// cleanupLockWaitCap bounds each lock wait of a cleanup transaction. A session that already waits less keeps
// its shorter, non-zero lock_timeout; zero there means no limit, so the cap applies. lock_timeout bounds one
// lock wait at a time, not the whole statement or batch.
const cleanupLockWaitCap = 5 * time.Second

// capLockWait sets lock_timeout for the current transaction only (set_config with is_local, i.e. SET LOCAL, so
// it ends with the transaction) and returns the value now in force.
func (c *Conn) capLockWait(ctx context.Context) (time.Duration, error) {
	c.ResetWireTracker()
	var ms int64
	var applied string
	err := c.conn.QueryRow(ctx, `
		SELECT v.ms, set_config('lock_timeout', v.ms::text, true)
		FROM (SELECT CASE WHEN s.setting::bigint > 0 AND s.setting::bigint < $1 THEN s.setting::bigint ELSE $1 END AS ms
		      FROM pg_catalog.pg_settings s WHERE s.name = 'lock_timeout') v`,
		pgx.QueryExecModeExec, cleanupLockWaitCap.Milliseconds()).Scan(&ms, &applied)
	if err != nil {
		return 0, err
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// isLockTimeout reports whether err is PostgreSQL ending a lock wait at lock_timeout: 55P03 raised from
// ProcessInterrupts, the routine that turns the lock timeout into an error. The same SQLSTATE from anywhere else,
// a NOWAIT refusal say, only means that the lock was not available. The routine name is not translated, unlike
// the message.
func isLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03" && pgErr.Routine == "ProcessInterrupts"
}

// beginCappedTx opens a cleanup transaction at an explicit READ COMMITTED level, so every later statement sees
// what other sessions committed meanwhile whatever isolation level the role or database sets as default, and caps
// every lock wait of the transaction before anything else runs. It returns the cap in force (see capLockWait).
func (c *Conn) beginCappedTx(ctx context.Context) (time.Duration, error) {
	c.ResetWireTracker()
	if _, err := c.conn.Exec(ctx, "BEGIN ISOLATION LEVEL READ COMMITTED"); err != nil {
		return 0, err
	}
	return c.capLockWait(ctx)
}

// commitReceipt is how the server answered the COMMIT of a cleanup transaction. err is nil only when it
// confirmed the commit.
type commitReceipt struct {
	err error
	// sent reports whether COMMIT reached the wire. rolledBack reports a server that answered it by rolling back.
	sent       bool
	rolledBack bool
	// rollbackErr is the failed ROLLBACK of a transaction whose COMMIT never reached the wire.
	rollbackErr error
	// lockTimedOut reports that the server rejected COMMIT because a lock wait of its deferred work (a deferred
	// constraint check, say) reached the transaction's lock wait cap.
	lockTimedOut bool
}

// commitCappedTx sends COMMIT and reads its receipt. A server error is a definite rejection that ended the
// transaction; it keeps its SQLSTATE in err. Only an error without any answer, after COMMIT reached the wire,
// leaves the outcome unknown, which the caller tells from err.
func (c *Conn) commitCappedTx(ctx context.Context) commitReceipt {
	c.ResetWireTracker()
	tag, err := c.conn.Exec(ctx, "COMMIT")
	if err != nil {
		r := commitReceipt{err: err, sent: c.WriteSent(), lockTimedOut: isLockTimeout(err)}
		if !r.sent {
			r.rollbackErr = c.rollbackTx()
		}
		return r
	}
	switch {
	case strings.EqualFold(tag.String(), "COMMIT"):
		return commitReceipt{}
	case commitTagRolledBack(tag):
		return commitReceipt{err: errors.New("COMMIT returned ROLLBACK"), sent: true, rolledBack: true}
	default:
		// No other answer is defined for COMMIT; without a definitive one the outcome stays unknown.
		return commitReceipt{err: fmt.Errorf("COMMIT returned %q", tag.String()), sent: true}
	}
}

// ExecLockCapped implements optional driver.LockCappedExecutor. It runs stmt in a transaction of its own opened by
// beginCappedTx, the same as a guarded DROP, and commits it through commitCappedTx: only a COMMIT sent without a
// definitive answer leaves the outcome unknown.
func (c *Conn) ExecLockCapped(ctx context.Context, stmt driver.BoundStatement) error {
	if err := ctx.Err(); err != nil {
		return &driver.CappedTxError{Phase: driver.CappedTxBeforeStmt, Err: err}
	}
	var lockCap time.Duration
	abort := func(phase driver.CappedTxPhase, err error) *driver.CappedTxError {
		return &driver.CappedTxError{
			Phase: phase, Err: err, RollbackErr: c.rollbackTx(), LockTimedOut: isLockTimeout(err), LockWaitCap: lockCap,
		}
	}
	capped, err := c.beginCappedTx(ctx)
	if err != nil {
		return abort(driver.CappedTxBeforeStmt, err)
	}
	lockCap = capped
	c.ResetWireTracker()
	if _, err := c.conn.Exec(ctx, stmt.SQL, stmt.Args...); err != nil {
		phase := driver.CappedTxInStmt
		if !c.WriteSent() {
			phase = driver.CappedTxBeforeStmt
		}
		return abort(phase, err)
	}
	if r := c.commitCappedTx(ctx); r.err != nil {
		return &driver.CappedTxError{
			Phase: driver.CappedTxInCommit, Err: r.err, CommitSent: r.sent, RolledBack: r.rolledBack, RollbackErr: r.rollbackErr,
			LockTimedOut: r.lockTimedOut, LockWaitCap: lockCap,
		}
	}
	return nil
}

// ExecGuardedDrop implements optional driver.GuardedDropExecutor. lockRelationForDrop takes an ACCESS SHARE lock
// on the relation each guarded name resolves to. Until the transaction ends nobody can rename, move or drop a
// locked relation and no other relation of its schema can take its name, so the identity check that follows
// stays true for the relation names. That check reads each relation's OID and kind together with its schema's
// pg_namespace row (OID and xmin) in one query, i.e. one snapshot, and only once every relation matches is that
// schema row used as the baseline compared before COMMIT: a separate later read could already resolve the name
// to a schema that took over it and make that one the baseline. A lock pins a relation name but not the schema
// name, so the schema row is also read once before the first lock; the step goes on only if that row is the
// same (OID and xmin) as the one the identity read returns, which rejects a schema name moved to another schema
// and back during locking (each move rewrites the row), where a lock could have landed on another schema's
// relation. If that pre-lock read finds no such schema, the step stops there as a missing schema, before any
// lock, so the failure is not misreported as a lock or relation error. Renaming a schema takes no lock, so the
// DROP is also followed, before COMMIT, by a check that every guarded relation is gone and that the schema name
// still belongs to the same, never renamed pg_namespace row; otherwise the whole step rolls back. The
// transaction runs at an explicit READ COMMITTED level so the post-DROP check sees a schema another session
// committed meanwhile; under REPEATABLE READ it would keep the transaction's old snapshot and miss the swap.
//
// Candidates get the same treatment as guards up to the DROP: locked after them (ACCESS SHARE only, so the
// order just has to be fixed: guards first, then candidates in the order given), and checked against their
// original identity in the same identity read. A candidate name that resolves to nothing or to another
// relation stops the step before the DROP: the DROP could otherwise remove a same-named object nobody checked.
// Once the DROP ran, the candidates whose OIDs are gone in this transaction are the ones it removed, and they
// are reported only after the server confirmed COMMIT.
func (c *Conn) ExecGuardedDrop(
	ctx context.Context,
	schema string,
	guards, candidates []driver.RelationGuard,
	stmt driver.BoundStatement,
) (driver.GuardedDropResult, error) {
	if schema == "" {
		schema = "public"
	}
	if len(guards) == 0 {
		// Nothing to guard: the identity check is what makes the DROP safe, so a step without any target must
		// not reach the DROP. Reject before opening a transaction.
		return driver.GuardedDropResult{}, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Err: errors.New("guarded drop: no targets to guard")}
	}
	if err := ctx.Err(); err != nil {
		return driver.GuardedDropResult{}, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Err: err}
	}
	result, err := c.execGuardedDrop(ctx, schema, guards, uniqueCandidates(guards, candidates), stmt)
	if err != nil {
		return driver.GuardedDropResult{}, err
	}
	return result, nil
}

// uniqueCandidates drops candidates that repeat a guard or an earlier candidate.
func uniqueCandidates(guards, candidates []driver.RelationGuard) []driver.RelationGuard {
	seen := make(map[string]bool, len(guards)+len(candidates))
	for _, g := range guards {
		seen[g.Name] = true
	}
	out := make([]driver.RelationGuard, 0, len(candidates))
	for _, cand := range candidates {
		if !seen[cand.Name] {
			seen[cand.Name] = true
			out = append(out, cand)
		}
	}
	return out
}

func (c *Conn) execGuardedDrop(
	ctx context.Context,
	schema string,
	guards, candidates []driver.RelationGuard,
	stmt driver.BoundStatement,
) (driver.GuardedDropResult, *driver.GuardedDropError) {
	none := driver.GuardedDropResult{}
	exec := func(sql string, args ...any) error {
		c.ResetWireTracker()
		_, err := c.conn.Exec(ctx, sql, args...)
		return err
	}
	var lockCap time.Duration
	abort := func(phase driver.GuardedDropPhase, err error) *driver.GuardedDropError {
		return &driver.GuardedDropError{
			Phase: phase, Err: err, RollbackErr: c.rollbackTx(), LockTimedOut: isLockTimeout(err), LockWaitCap: lockCap,
		}
	}

	// Every later statement must see what other sessions committed meanwhile, whatever isolation level the role or
	// database sets as default: under REPEATABLE READ the check after the DROP would read the old schema row. Every
	// lock wait is capped before the first lock is taken, so a lock another session holds ends the step instead of
	// blocking it indefinitely.
	capped, err := c.beginCappedTx(ctx)
	if err != nil {
		return none, abort(driver.GuardedDropBeforeDrop, err)
	}
	lockCap = capped
	// Read the schema row before the first lock. A relation lock pins a relation's name, not the schema name,
	// so between this read and the identity read the schema name could be moved to another schema and back: a
	// lock taken in that window lands on a same-named relation of the other schema, while the identity read,
	// once the name is back, still sees the intended relation. A schema moved away and back has a new xmin, so
	// comparing this row with the one the identity read returns rejects that window.
	nspBeforeLock, nspFound, err := c.namespaceIdentity(ctx, schema)
	if err != nil {
		return none, abort(driver.GuardedDropBeforeDrop, err)
	}
	if !nspFound {
		// The schema is already gone, so there is nothing to lock or drop. Report it as a missing schema
		// now, instead of letting the lock of a relation in it fail with a lock or relation error.
		gdErr := abort(driver.GuardedDropBeforeDrop, nil)
		gdErr.SchemaMissing = true
		return none, gdErr
	}
	names := make([]string, 0, len(guards)+len(candidates))
	oids := make([]int64, 0, len(guards)+len(candidates))
	for _, g := range guards {
		names, oids = append(names, g.Name), append(oids, g.OID)
		if err := c.lockGuardedRelation(ctx, schema, g); err != nil {
			gdErr := abort(driver.GuardedDropBeforeDrop, err)
			gdErr.LockFailed = g.Name
			gdErr.LockNeedsPrivilege = errors.Is(err, errLockTableFallback)
			return none, gdErr
		}
	}
	for _, cand := range candidates {
		names, oids = append(names, cand.Name), append(oids, cand.OID)
		if err := c.lockGuardedRelation(ctx, schema, cand); err != nil {
			gdErr := abort(driver.GuardedDropBeforeDrop, err)
			gdErr.Candidate = true
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
				// Nothing is left under the candidate's name. Its lock error only says so.
				gdErr.Err = nil
				gdErr.Changed = cand.Name
				return none, gdErr
			}
			gdErr.LockFailed = cand.Name
			gdErr.LockNeedsPrivilege = errors.Is(err, errLockTableFallback)
			return none, gdErr
		}
	}
	current, err := c.guardedIdentities(ctx, schema, names)
	if err != nil {
		return none, abort(driver.GuardedDropBeforeDrop, err)
	}
	for _, g := range guards {
		if cur := current[g.Name].relation; cur.OID != g.OID || cur.Kind != g.Kind {
			gdErr := abort(driver.GuardedDropBeforeDrop, nil)
			gdErr.Changed = g.Name
			gdErr.Current = cur
			return none, gdErr
		}
	}
	for _, cand := range candidates {
		if cur := current[cand.Name].relation; cur.OID != cand.OID || cur.Kind != cand.Kind {
			gdErr := abort(driver.GuardedDropBeforeDrop, nil)
			gdErr.Changed = cand.Name
			gdErr.Current = cur
			gdErr.Candidate = true
			return none, gdErr
		}
	}
	// Every guarded relation is the expected one. guardedIdentities resolved them all in one snapshot through
	// the single schema name, so they share one pg_namespace row: the schema the names were checked against.
	// Taking the pre-commit baseline from that row, instead of from a separate later read, stops a schema that
	// took over the name between two reads from becoming the baseline. guards is non-empty here, so the lookup
	// is safe.
	nspBefore := current[guards[0].Name].namespace
	// If that row is not the one seen before the locks (the schema existed then, checked above), the schema
	// name moved during locking and a lock may have landed on another schema's relation, so stop before
	// sending the DROP.
	if nspBefore != nspBeforeLock {
		gdErr := abort(driver.GuardedDropBeforeDrop, nil)
		gdErr.SchemaChanged = true
		return none, gdErr
	}

	if err := exec(stmt.SQL, stmt.Args...); err != nil {
		phase := driver.GuardedDropInDrop
		if !c.WriteSent() {
			phase = driver.GuardedDropBeforeDrop
		}
		return none, abort(phase, err)
	}

	// The DROP resolved its names again. Inside this transaction a relation it removed is gone, so a guarded
	// relation still there, or a schema row that changed meanwhile, means it may have removed something else.
	remaining, err := c.ExistingRelations(ctx, oids)
	if err != nil {
		return none, abort(driver.GuardedDropAfterDrop, err)
	}
	for _, g := range guards {
		if remaining[g.OID] {
			gdErr := abort(driver.GuardedDropAfterDrop, nil)
			gdErr.Changed = g.Name
			gdErr.Current = driver.RelationIdentity{OID: g.OID, Kind: g.Kind}
			return none, gdErr
		}
	}
	nspAfter, found, err := c.namespaceIdentity(ctx, schema)
	if err != nil {
		return none, abort(driver.GuardedDropAfterDrop, err)
	}
	if !found || nspAfter != nspBefore {
		gdErr := abort(driver.GuardedDropAfterDrop, nil)
		gdErr.SchemaChanged = true
		return none, gdErr
	}
	// Each candidate was locked and checked under its original identity before the DROP, so one whose OID is
	// gone now was removed by this DROP. One still there (its owner changed, say) stays for its own step.
	var proven driver.GuardedDropResult
	for _, cand := range candidates {
		if !remaining[cand.OID] {
			proven.Cascaded = append(proven.Cascaded, cand)
		}
	}

	if r := c.commitCappedTx(ctx); r.err != nil {
		return none, &driver.GuardedDropError{
			Phase: driver.GuardedDropInCommit, Err: r.err, CommitSent: r.sent, RolledBack: r.rolledBack, RollbackErr: r.rollbackErr,
			LockTimedOut: r.lockTimedOut, LockWaitCap: lockCap,
		}
	}
	return proven, nil
}

// rollbackTx ends a transaction of this driver's own (a cleanup step or a table check) that is not going to
// commit. A closed connection needs no ROLLBACK: the server aborts the transaction together with the session.
func (c *Conn) rollbackTx() error {
	if c.conn.IsClosed() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.conn.Exec(ctx, "ROLLBACK"); err != nil && !c.conn.IsClosed() {
		return err
	}
	return nil
}

// checkCursor is the cursor CheckTableRows binds its read to. It lives in the check's own transaction only.
const checkCursor = "hesper_table_check"

// CheckTableRows implements optional driver.TableRowChecker in a READ ONLY transaction at READ COMMITTED, so each
// statement sees what other sessions committed. It reads the schema row (OID and xmin) first, then declares a
// cursor for SELECT 1 FROM schema.table LIMIT 1. Declaring parses and plans the query, which binds the name to
// one relation and locks it in ACCESS SHARE mode until the transaction ends, so nobody can drop, rename or
// replace it meanwhile. It fetches no row, although planning may evaluate an immutable function with constant
// arguments, in a view say. One catalog read then returns the kind of the relation the name resolves to and the
// schema row it was found in. That row being the one read before the cursor rules out a schema name moved in
// between, so the relation found is the one the cursor is bound to. Only a table or partitioned table is then
// fetched from, once, through the cursor, which reads its bound relation and resolves no name again. A 42501 at
// any point means the account may not check the target. Every statement is bound to ctx.
func (c *Conn) CheckTableRows(ctx context.Context, _, schema, table string) (driver.TableRowCheck, error) {
	if schema == "" {
		schema = "public"
	}
	if err := ctx.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	var check driver.TableRowCheck
	c.ResetWireTracker()
	_, err := c.conn.Exec(ctx, "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY")
	if err == nil {
		check, err = c.checkTableRowsInTx(ctx, schema, table)
	}
	if rbErr := c.rollbackTx(); rbErr != nil {
		return driver.TableRowCheck{}, &driver.TableRowCheckError{Err: err, RollbackErr: rbErr}
	}
	return check, err
}

func (c *Conn) checkTableRowsInTx(ctx context.Context, schema, table string) (driver.TableRowCheck, error) {
	check, err := c.checkBoundTableRows(ctx, schema, table)
	var pgErr *pgconn.PgError
	if err != nil && errors.As(err, &pgErr) && pgErr.Code == "42501" {
		// Whichever statement it came from: no USAGE on the schema while resolving the name, no SELECT on the
		// relation when the cursor is declared, or no access to a catalog.
		return driver.TableRowCheck{Finding: driver.TableNoPrivilege, Err: err}, nil
	}
	return check, err
}

func (c *Conn) checkBoundTableRows(ctx context.Context, schema, table string) (driver.TableRowCheck, error) {
	nspBefore, found, err := c.namespaceIdentity(ctx, schema)
	if err != nil {
		return driver.TableRowCheck{}, err
	}
	if !found {
		return driver.TableRowCheck{Finding: driver.TableMissing}, nil
	}
	c.ResetWireTracker()
	declare := "DECLARE " + checkCursor + " NO SCROLL CURSOR FOR SELECT 1 FROM " + QuoteIdent(schema) + "." + QuoteIdent(table) + " LIMIT 1"
	if _, err := c.conn.Exec(ctx, declare); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000") {
			return driver.TableRowCheck{Finding: driver.TableMissing, Err: err}, nil
		}
		return driver.TableRowCheck{}, err
	}
	ids, err := c.guardedIdentities(ctx, schema, []string{table})
	if err != nil {
		return driver.TableRowCheck{}, err
	}
	id, ok := ids[table]
	if !ok || id.namespace != nspBefore {
		// The cursor's relation is locked, so within its schema the name still leads to it: finding nothing, or
		// another schema row, means the schema name itself moved, and what the cursor is bound to is unknown.
		return driver.TableRowCheck{Finding: driver.TableSchemaChanged}, nil
	}
	if id.relation.Kind != dto.ObjectTable {
		return driver.TableRowCheck{Finding: driver.TableOtherKind, Kind: id.relation.Kind}, nil
	}
	c.ResetWireTracker()
	rows, err := c.conn.Query(ctx, "FETCH 1 FROM "+checkCursor)
	if err != nil {
		return driver.TableRowCheck{}, err
	}
	hasRow := rows.Next()
	rows.Close()
	if err := rows.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	if hasRow {
		return driver.TableRowCheck{Finding: driver.TableHasRows}, nil
	}
	return driver.TableRowCheck{Finding: driver.TableNoRows}, nil
}

// ExistingRelations implements optional driver.DropEvidenceInspector.
func (c *Conn) ExistingRelations(ctx context.Context, oids []int64) (map[int64]bool, error) {
	out := make(map[int64]bool, len(oids))
	if len(oids) == 0 {
		return out, nil
	}
	rows, err := c.conn.Query(ctx, `
		SELECT c.oid::bigint FROM pg_catalog.pg_class c WHERE c.oid::bigint = ANY($1::bigint[])`,
		pgx.QueryExecModeExec, oids)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var oid int64
		if err := rows.Scan(&oid); err != nil {
			return nil, err
		}
		out[oid] = true
	}
	return out, c.rowsError(rows)
}

// ListViewDependencies implements optional driver.ViewDependencyInspector. DROP ... RESTRICT removes a
// relation together with every object that depends on it automatically or internally (its rewrite rules,
// row type and array type, columns, indexes, column defaults, ...) and refuses while any normal dependency
// from outside that set still points into it. The query expands each named view / materialized view into
// that set and reports the normal dependencies between the sets of two different named relations, which
// covers FROM references as well as references to a row type (including its array type) from a defining
// query, an output column, an index expression or a column default.
func (c *Conn) ListViewDependencies(ctx context.Context, schema string, names []string) ([]driver.ViewDependency, error) {
	if schema == "" {
		schema = "public"
	}
	if len(names) < 2 {
		return nil, nil
	}
	rows, err := c.conn.Query(ctx, `
		WITH RECURSIVE sel AS (
			SELECT c.oid, c.relname
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1
			  AND c.relkind IN ('v', 'm')
			  AND c.relname::text = ANY($2::text[])
		), owned(classid, objid, owner) AS (
			SELECT 'pg_catalog.pg_class'::regclass::oid, sel.oid, sel.oid FROM sel
			UNION
			SELECT d.classid, d.objid, o.owner
			FROM pg_catalog.pg_depend d
			JOIN owned o ON d.refclassid = o.classid AND d.refobjid = o.objid
			WHERE d.deptype IN ('a', 'i')
		)
		SELECT DISTINCT dep.relname, ref.relname
		FROM pg_catalog.pg_depend d
		JOIN owned od ON od.classid = d.classid AND od.objid = d.objid
		JOIN owned orf ON orf.classid = d.refclassid AND orf.objid = d.refobjid
		JOIN sel dep ON dep.oid = od.owner
		JOIN sel ref ON ref.oid = orf.owner
		WHERE d.deptype = 'n'
		  AND od.owner <> orf.owner
		ORDER BY 1, 2`, pgx.QueryExecModeExec, schema, names)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	var out []driver.ViewDependency
	for rows.Next() {
		var dep driver.ViewDependency
		if err := rows.Scan(&dep.Dependent, &dep.Referenced); err != nil {
			return nil, err
		}
		out = append(out, dep)
	}
	return out, c.rowsError(rows)
}

func (c *Conn) GetTableDetail(ctx context.Context, db, schema, table string) (*dto.TableDetail, error) {
	if schema == "" {
		schema = "public"
	}
	ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{
		Database: db,
		Schema:   schema,
		Table:    table,
	}, c.readOnly)
	if err != nil {
		return nil, err
	}

	cols := make([]dto.ColumnDetail, len(ws.Columns))
	for i, wc := range ws.Columns {
		cols[i] = wc.Detail
	}
	return &dto.TableDetail{
		Database:    ws.Database,
		Schema:      ws.Schema,
		Name:        ws.Table,
		Engine:      ws.StorageEngine,
		Columns:     cols,
		Editability: ws.Editability,
	}, nil
}

func (c *Conn) GetTableDDL(ctx context.Context, db, schema, table string) (string, error) {
	effSchema := schema
	if effSchema == "" {
		effSchema = "public"
	}
	var relkind string
	var viewDef *string
	var relOptions []string
	err := c.conn.QueryRow(ctx, `
		SELECT c.relkind::text,
		       CASE WHEN c.relkind IN ('v', 'm') THEN pg_get_viewdef(c.oid, true) ELSE NULL END,
		       COALESCE(c.reloptions, ARRAY[]::text[])
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2
	`, pgx.QueryExecModeExec, effSchema, table).Scan(&relkind, &viewDef, &relOptions)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("对象 %s.%s 不存在", effSchema, table), "")
		}
		return "", c.classifyError(err)
	}
	switch relkind {
	case "v":
		def := ""
		if viewDef != nil {
			def = strings.TrimRight(strings.TrimSpace(*viewDef), ";")
		}
		checkClause := ""
		for _, opt := range relOptions {
			switch strings.ToLower(strings.TrimSpace(opt)) {
			case "check_option=local":
				checkClause = "\nWITH LOCAL CHECK OPTION"
			case "check_option=cascaded":
				checkClause = "\nWITH CASCADED CHECK OPTION"
			}
		}
		return fmt.Sprintf("CREATE VIEW %s.%s AS\n%s%s;", QuoteIdent(effSchema), QuoteIdent(table), def, checkClause), nil
	case "m":
		def := ""
		if viewDef != nil {
			def = strings.TrimRight(strings.TrimSpace(*viewDef), ";")
		}
		return fmt.Sprintf("CREATE MATERIALIZED VIEW %s.%s AS\n%s;", QuoteIdent(effSchema), QuoteIdent(table), def), nil
	case "r", "p":
		// Confirmed ordinary or partitioned table: proceed to CREATE TABLE synthesis below.
	default:
		return "", dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("对象 %s.%s (relkind=%s) 暂不支持生成 DDL", effSchema, table, relkind), relkind)
	}

	detail, err := c.GetTableDetail(ctx, db, effSchema, table)
	if err != nil {
		return "", err
	}
	var lines []string
	var pks []string
	for _, col := range detail.Columns {
		line := fmt.Sprintf("  %s %s", QuoteIdent(col.Name), col.ColumnType)
		if !col.Nullable {
			line += " NOT NULL"
		}
		if col.HasDefault {
			line += " DEFAULT " + col.DefaultValue
		}
		lines = append(lines, line)
		if col.IsPrimaryKey {
			pks = append(pks, QuoteIdent(col.Name))
		}
	}
	if len(pks) > 0 {
		lines = append(lines, fmt.Sprintf("  PRIMARY KEY (%s)", strings.Join(pks, ", ")))
	}
	return fmt.Sprintf("CREATE TABLE %s.%s (\n%s\n);", QuoteIdent(detail.Schema), QuoteIdent(detail.Name), strings.Join(lines, ",\n")), nil
}

func (c *Conn) InspectTableEditability(ctx context.Context, db, schema, table string, clientReadOnly bool) (dto.TableEditability, error) {
	ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{
		Database: db,
		Schema:   schema,
		Table:    table,
	}, clientReadOnly)
	if err != nil {
		return dto.TableEditability{}, err
	}
	return ws.Editability, nil
}

func (c *Conn) FetchCompletionCatalog(ctx context.Context, db, schema string) (*dto.CompletionCatalog, error) {
	if schema == "" {
		schema = "public"
	}
	rows, err := c.conn.Query(ctx, `
		SELECT c.relname, a.attname
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind IN ('r', 'p', 'v', 'm') AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY c.relname, a.attnum`, pgx.QueryExecModeExec, schema)
	if err != nil {
		return nil, c.classifyError(err)
	}
	defer rows.Close()

	cat := &dto.CompletionCatalog{Database: db, Schema: schema, Tables: map[string][]string{}}
	for rows.Next() {
		var t, col string
		if err := rows.Scan(&t, &col); err != nil {
			return nil, err
		}
		cat.Tables[t] = append(cat.Tables[t], col)
	}
	return cat, c.rowsError(rows)
}

func (c *Conn) BrowseTable(ctx context.Context, req dto.BrowseTableRequest, edit dto.TableEditability) (*dto.BrowseTableResponse, error) {
	schema := req.Schema
	if schema == "" {
		schema = "public"
	}
	page := req.Page
	if page < 1 {
		page = 1
	}
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = 200
	}
	if pageSize > 5000 {
		pageSize = 5000
	}

	pkSet := map[string]bool{}
	for _, k := range edit.KeyColumns {
		pkSet[k] = true
	}

	var orderParts []string
	var orderCols []string
	seen := map[string]bool{}
	if req.SortColumn != "" {
		dir := "ASC"
		if strings.EqualFold(req.SortDir, "desc") {
			dir = "DESC"
		}
		orderParts = append(orderParts, QuoteIdent(req.SortColumn)+" "+dir)
		orderCols = append(orderCols, req.SortColumn)
		seen[req.SortColumn] = true
	}
	for _, k := range edit.KeyColumns {
		if !seen[k] {
			orderParts = append(orderParts, QuoteIdent(k)+" ASC")
			orderCols = append(orderCols, k)
			seen[k] = true
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "SELECT * FROM %s.%s", QuoteIdent(schema), QuoteIdent(req.Table))
	if filter := strings.TrimSpace(req.FilterWhere); filter != "" {
		fmt.Fprintf(&b, " WHERE (%s)", filter)
	}
	if len(orderParts) > 0 {
		fmt.Fprintf(&b, " ORDER BY %s", strings.Join(orderParts, ", "))
	}
	fmt.Fprintf(&b, " LIMIT %d OFFSET %d", pageSize+1, int64(page-1)*int64(pageSize))
	querySQL := b.String()

	start := time.Now()
	rows, err := c.conn.Query(ctx, querySQL)
	if err != nil {
		return nil, c.classifyError(err)
	}
	fds := rows.FieldDescriptions()
	cols := make([]dto.ColumnMeta, len(fds))
	for i, fd := range fds {
		typeName, kind := pgOIDTypeInfo(fd.DataTypeOID)
		cols[i] = dto.ColumnMeta{
			Name:         fd.Name,
			DatabaseType: typeName,
			Kind:         kind,
			Nullable:     true,
			IsPrimaryKey: pkSet[fd.Name],
		}
	}

	stream := &pgRowStream{rows: rows, columns: cols, fds: fds}
	resultRows := make([][]dto.CellValue, 0, pageSize)
	hasMore := false
	for {
		row, ok, err := stream.Next(nil)
		if err != nil {
			rows.Close()
			return nil, c.classifyError(err)
		}
		if !ok {
			break
		}
		if len(resultRows) == pageSize {
			hasMore = true
			break
		}
		resultRows = append(resultRows, row)
	}
	rows.Close()

	var totalRows int64
	totalKnown := false
	var cntSQL strings.Builder
	fmt.Fprintf(&cntSQL, "SELECT COUNT(*) FROM %s.%s", QuoteIdent(schema), QuoteIdent(req.Table))
	if filter := strings.TrimSpace(req.FilterWhere); filter != "" {
		fmt.Fprintf(&cntSQL, " WHERE (%s)", filter)
	}
	if err := c.conn.QueryRow(ctx, cntSQL.String()).Scan(&totalRows); err == nil {
		totalKnown = true
	}

	return &dto.BrowseTableResponse{
		Columns:         cols,
		Rows:            resultRows,
		Page:            page,
		PageSize:        pageSize,
		HasMore:         hasMore,
		TotalKnown:      totalKnown,
		TotalRows:       totalRows,
		DurationMs:      time.Since(start).Milliseconds(),
		ExecutedSQL:     querySQL,
		StableOrderUsed: len(edit.KeyColumns) > 0,
		OrderColumns:    orderCols,
		Editability:     edit,
	}, nil
}

func (c *Conn) loadPrimaryKeyColumns(ctx context.Context, schema, table string) ([]string, error) {
	return c.loadPrimaryKeyColumnsWith(ctx, c.conn, schema, table)
}

// --- RowStream & PG OID Decoding ---

type pgRowStream struct {
	rows    pgx.Rows
	columns []dto.ColumnMeta
	fds     []pgconn.FieldDescription
}

func (s *pgRowStream) Columns() []dto.ColumnMeta { return s.columns }
func (s *pgRowStream) Close() error {
	if s.rows != nil {
		s.rows.Close()
	}
	return nil
}

func (s *pgRowStream) Next(registerBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	rawVals := s.rows.RawValues()
	cells := make([]dto.CellValue, len(s.columns))
	for i, raw := range rawVals {
		cells[i] = decodePGCell(s.columns[i], raw, registerBlob)
	}
	return cells, true, nil
}

func decodePGCell(col dto.ColumnMeta, raw []byte, registerBlob driver.BlobRegistrar) dto.CellValue {
	if raw == nil {
		return dto.CellValue{Kind: dto.KindNull}
	}
	if col.Kind == dto.KindBinary {
		// PG SimpleProtocol encodes BYTEA in hex format: \xDEADBEEF
		decoded := raw
		if len(raw) >= 2 && raw[0] == '\\' && raw[1] == 'x' {
			if b, err := hex.DecodeString(string(raw[2:])); err == nil {
				decoded = b
			}
		}
		previewN := len(decoded)
		truncated := false
		if previewN > binPreviewLen {
			previewN = binPreviewLen
			truncated = true
		}
		var streamRef string
		if registerBlob != nil && len(decoded) > 0 {
			streamRef = registerBlob("application/octet-stream", col.Name+".bin", decoded)
		}
		return dto.CellValue{
			Kind:       dto.KindBinary,
			Text:       "0x" + strings.ToUpper(hex.EncodeToString(decoded[:previewN])),
			Truncated:  truncated,
			ByteLength: int64(len(decoded)),
			StreamRef:  streamRef,
		}
	}
	if len(raw) > textTruncLimit {
		var streamRef string
		if registerBlob != nil {
			streamRef = registerBlob("text/plain; charset=utf-8", col.Name+".txt", raw)
		}
		return dto.CellValue{
			Kind:       col.Kind,
			Text:       truncateUTF8(raw, textTruncLimit),
			Truncated:  true,
			ByteLength: int64(len(raw)),
			StreamRef:  streamRef,
		}
	}
	return dto.CellValue{
		Kind: col.Kind,
		Text: string(raw),
	}
}

func pgOIDTypeInfo(oid uint32) (string, dto.ValueKind) {
	switch oid {
	case pgtype.BoolOID:
		return "BOOL", dto.KindBool
	case pgtype.Int2OID, pgtype.Int4OID:
		return "INTEGER", dto.KindInt
	case pgtype.Int8OID:
		return "BIGINT", dto.KindBigInt
	case pgtype.NumericOID:
		return "NUMERIC", dto.KindDecimal
	case pgtype.Float4OID, pgtype.Float8OID:
		return "DOUBLE", dto.KindFloat
	case pgtype.JSONOID:
		return "JSON", dto.KindJSON
	case pgtype.JSONBOID:
		return "JSONB", dto.KindJSON
	case pgtype.ByteaOID:
		return "BYTEA", dto.KindBinary
	case pgtype.DateOID, pgtype.TimeOID, pgtype.TimestampOID, pgtype.TimestamptzOID:
		return "TIMESTAMPTZ", dto.KindDateTime
	case pgtype.UUIDOID:
		return "UUID", dto.KindString
	default:
		return "TEXT", dto.KindString
	}
}

func truncateUTF8(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	b = b[:limit]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func QuoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func pgErrorCharsets(conn *pgx.Conn, fallback string) (reported, fallbackCharset string) {
	if conn != nil {
		cs := conn.PgConn().ParameterStatus("client_encoding")
		if cs != "" && !strings.EqualFold(cs, "SQL_ASCII") {
			return cs, fallback
		}
	}
	return "", fallback
}

func (c *Conn) classifyError(err error) *dto.AppError {
	reported, fallback := pgErrorCharsets(c.conn, c.errorCharset)
	return classifyPGError(err, reported, fallback)
}

func (c *Conn) rowsError(rows pgx.Rows) error {
	err := rows.Err()
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return c.classifyError(err)
	}
	return err
}

func decodePGError(pgErr *pgconn.PgError, reportedCharset, fallbackCharset string) *pgconn.PgError {
	decoded := *pgErr
	decoded.Message = driver.DecodeErrorText(pgErr.Message, reportedCharset, fallbackCharset)
	decoded.Detail = driver.DecodeErrorText(pgErr.Detail, reportedCharset, fallbackCharset)
	decoded.Severity = driver.DecodeErrorText(pgErr.Severity, reportedCharset, fallbackCharset)
	return &decoded
}

func classifyPGError(err error, reportedCharset, fallbackCharset string) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		pgErr = decodePGError(pgErr, reportedCharset, fallbackCharset)
		switch pgErr.Code {
		case "57014": // query_canceled
			return &dto.AppError{
				Code:     dto.ErrStatementCanceled,
				Message:  "当前语句已取消",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}
		case "25P02": // in_failed_sql_transaction
			return &dto.AppError{
				Code:     dto.ErrTxAborted,
				Message:  "当前事务内前序语句出错，事务已中止，请先执行 ROLLBACK",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}
		case "25006", "42501": // read_only_sql_transaction / insufficient_privilege
			return &dto.AppError{
				Code:     dto.ErrReadOnlyDenied,
				Message:  "数据库拒绝写入操作 (只读权限或只读事务限制)",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}
		case "28P01", "28000":
			return &dto.AppError{
				Code:     dto.ErrAuthFailed,
				Message:  "PostgreSQL 认证失败",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}
		case "42601":
			return &dto.AppError{
				Code:     dto.ErrSQLSyntax,
				Message:  "SQL 语法错误",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
				Position: int(pgErr.Position),
			}
		default:
			return &dto.AppError{
				Code:     dto.ErrInternal,
				Message:  fmt.Sprintf("PostgreSQL 错误 (%s): %s", pgErr.Code, pgErr.Message),
				Detail:   pgErr.Detail,
				SQLState: pgErr.Code,
			}
		}
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "eof") || strings.Contains(lower, "closed") || strings.Contains(lower, "reset by peer") || strings.Contains(lower, "broken pipe") {
		return (&dto.AppError{
			Code:    dto.ErrSessionLost,
			Message: "PostgreSQL 连接已断开，原会话已结束",
			Detail:  err.Error(),
		}).WithCause(err)
	}
	return (&dto.AppError{
		Code:    dto.ErrConnectionFailed,
		Message: "PostgreSQL 操作失败",
		Detail:  err.Error(),
	}).WithCause(err)
}
