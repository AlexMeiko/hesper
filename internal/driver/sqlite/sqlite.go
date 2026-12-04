package sqlite

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	moderncsqlite "modernc.org/sqlite"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	textTruncLimit          = 64 * 1024
	binPreviewLen           = 64
	sqlitePrimaryInterrupt  = 9  // SQLITE_INTERRUPT
	sqlitePrimaryConstraint = 19 // SQLITE_CONSTRAINT
	maxPairedTypeofCols     = 1000
)

var connIDSeq atomic.Uint64

// Opener opens physical SQLite target database connections via pure-Go modernc.org/sqlite (no CGO).
type Opener struct{}

func NewOpener() *Opener { return &Opener{} }

func (o *Opener) Type() dto.EngineType { return dto.EngineSQLite }

// IsPrivateMemoryPath reports whether filePath is opened by this SQLite driver as a private,
// per-connection in-memory database whose contents cannot be observed from a separate connection.
func IsPrivateMemoryPath(filePath string) bool {
	p := strings.TrimSpace(filePath)
	return p == ":memory:" || strings.HasPrefix(p, "file::memory:")
}

func (o *Opener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	filePath := strings.TrimSpace(cfg.FilePath)
	if filePath == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "SQLite 数据库文件路径不能为空", "")
	}

	isMemory := IsPrivateMemoryPath(filePath)
	if !isMemory {
		info, err := os.Stat(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, dto.NewAppError(dto.ErrConnectionFailed, "SQLite 数据库文件不存在", filePath)
			}
			return nil, dto.NewAppError(dto.ErrConnectionFailed, "无法访问 SQLite 数据库文件", err.Error())
		}
		if info.IsDir() {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "目标路径是目录而非 SQLite 数据库文件", filePath)
		}
	}

	dsn := buildDSN(filePath, isMemory, cfg.ReadOnly)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, classifySQLiteError(err)
	}

	var versionStr string
	if err := conn.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&versionStr); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, classifySQLiteError(err)
	}

	if cfg.ReadOnly {
		// Double-lock read-only at engine level (in addition to URI mode=ro for files).
		_, _ = conn.ExecContext(ctx, "PRAGMA query_only = ON")
	}

	id := connIDSeq.Add(1)
	c := &Conn{
		db:           db,
		conn:         conn,
		filePath:     filePath,
		version:      versionStr,
		serverConnID: fmt.Sprintf("sqlite-%d", id),
		readOnly:     cfg.ReadOnly,
	}
	// Register SQLite's native rollback hook so session management can authoritatively detect
	// implicit full-transaction rollbacks (e.g. INSERT OR ROLLBACK, ON CONFLICT ROLLBACK, RAISE(ROLLBACK))
	// without confusing them with statement-level ABORT constraint errors that keep the tx open.
	_ = conn.Raw(func(driverConn any) error {
		if h, ok := driverConn.(interface {
			RegisterRollbackHook(moderncsqlite.RollbackHookFn)
		}); ok {
			h.RegisterRollbackHook(func() {
				c.rollbackCount.Add(1)
			})
		}
		return nil
	})
	return c, nil
}

func buildDSN(filePath string, isMemory, readOnly bool) string {
	if isMemory {
		if readOnly {
			return "file::memory:?_pragma=query_only(ON)&_pragma=busy_timeout(5000)"
		}
		return "file::memory:?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	}

	absPath, err := filepath.Abs(filePath)
	if err != nil {
		absPath = filePath
	}
	q := url.Values{}
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(ON)")
		q.Add("_pragma", "busy_timeout(5000)")
	} else {
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "foreign_keys(ON)")
	}
	return buildFileURI(filepath.ToSlash(absPath), q)
}

// buildFileURI constructs a cross-platform SQLite file:/// URI with an empty authority.
// On Windows, filepath.ToSlash(absPath) returns "C:/..." without a leading "/"; passing that
// directly to url.URL{Scheme: "file", Path: "C:/..."} yields "file://C:/...", which SQLite rejects
// with "invalid uri authority: C:". Prepending "/" yields "file:///C:/...", matching SQLite's URI spec.
func buildFileURI(slashPath string, q url.Values) string {
	if strings.HasPrefix(slashPath, "//?/") && isWindowsDrivePath(slashPath[4:]) {
		slashPath = "/" + slashPath[4:]
	} else if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: q.Encode(),
	}
	return u.String()
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// Conn represents one dedicated SQLite connection.
// Implements driver.Conn, QueryExecutor, ExecutionCanceler, MetaInspector, TableBrowser.
type Conn struct {
	mu           sync.Mutex
	db           *sql.DB
	conn         *sql.Conn
	filePath     string
	version      string
	serverConnID string
	readOnly     bool
	closed       bool

	cancelMu        sync.Mutex
	activeCancel    context.CancelFunc
	activeCancelSeq uint64
	rollbackCount   atomic.Uint64
}

// RollbackCount implements driver.RollbackCounter, returning the monotonic count of full-transaction
// rollbacks reported by SQLite's sqlite3_rollback_hook on this connection.
func (c *Conn) RollbackCount() uint64 {
	return c.rollbackCount.Load()
}

func (c *Conn) Ping(ctx context.Context) error {
	return c.conn.PingContext(ctx)
}

func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	conn := c.conn
	db := c.db
	c.mu.Unlock()

	c.cancelMu.Lock()
	if c.activeCancel != nil {
		c.activeCancel()
		c.activeCancel = nil
	}
	c.cancelMu.Unlock()

	var err1, err2 error
	if conn != nil {
		err1 = conn.Close()
	}
	if db != nil {
		err2 = db.Close()
	}
	if err1 != nil {
		return err1
	}
	return err2
}

func (c *Conn) ServerFact(_ context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{
		DetectedType:  dto.EngineSQLite,
		ServerVersion: c.version,
		CurrentDB:     "main",
		ServerConnID:  c.serverConnID,
	}, nil
}

func (c *Conn) Dialect() dto.EngineType { return dto.EngineSQLite }

func (c *Conn) Capabilities(_ string) dto.Capabilities {
	return dto.Capabilities{
		FixedDatabase:              false,
		ViewsDefinitionOnly:        false,
		RestrictedReadOnlyQuery:    false,
		HasDatabases:               false,
		HasSchemas:                 false,
		SwitchDBReconnects:         false,
		SupportsCancel:             true,
		SupportsViews:              true,
		SupportsMatViews:           false,
		SupportsRoutines:           false,
		SupportsTriggers:           true,
		SupportsSequences:          false,
		SupportsSavepoint:          true,
		SupportsExplain:            true,
		DDLTransactional:           true,
		SupportsSingleStmtAlterAll: false,
	}
}

func (c *Conn) ResetWireTracker()              {}
func (c *Conn) WriteSent() bool                { return false }
func (c *Conn) WriteSentWithoutResponse() bool { return false }

func (c *Conn) ClassifyError(err error, _ bool) *dto.AppError {
	return classifySQLiteError(err)
}

// --- QueryExecutor ---

func (c *Conn) Query(ctx context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	qCtx, qCancel := context.WithCancel(ctx)
	seq := c.setActiveCancel(qCancel)

	rows, err := c.conn.QueryContext(qCtx, stmt.SQL, stmt.Args...)
	if err != nil {
		c.clearActiveCancel(seq)
		qCancel()
		return nil, classifySQLiteError(err)
	}

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		_ = rows.Close()
		c.clearActiveCancel(seq)
		qCancel()
		return nil, classifySQLiteError(err)
	}

	cols := make([]dto.ColumnMeta, len(colTypes))
	for i, ct := range colTypes {
		dbType := ct.DatabaseTypeName()
		nullable, ok := ct.Nullable()
		if !ok {
			nullable = true
		}
		cols[i] = dto.ColumnMeta{
			Name:         ct.Name(),
			DatabaseType: dbType,
			Kind:         classifySQLiteColumnKind(dbType),
			Nullable:     nullable,
		}
	}

	return &sqliteRowStream{
		conn:      c,
		rows:      rows,
		cols:      cols,
		qCancel:   qCancel,
		cancelSeq: seq,
	}, nil
}

func (c *Conn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	qCtx, qCancel := context.WithCancel(ctx)
	seq := c.setActiveCancel(qCancel)
	defer func() {
		c.clearActiveCancel(seq)
		qCancel()
	}()

	res, err := c.conn.ExecContext(qCtx, stmt.SQL, stmt.Args...)
	if err != nil {
		return driver.ExecFact{}, classifySQLiteError(err)
	}
	affected, _ := res.RowsAffected()
	return driver.ExecFact{AffectedRows: affected}, nil
}

// ExecWithContext ensures a canceled lease context aborts before dispatching SQLite statements.
func (c *Conn) ExecWithContext(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if err := ctx.Err(); err != nil {
		return driver.ExecFact{}, err
	}
	return c.Exec(ctx, stmt)
}

// validateSQLiteMainDB enforces that SQLite cleanup verification only targets the "main" database: empty defaults
// to "main", case variants of "main" are accepted, and any other name is rejected verbatim without trimming.
func validateSQLiteMainDB(db string) error {
	if db == "" || strings.EqualFold(db, "main") {
		return nil
	}
	return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("SQLite 核对仅支持 main 数据库，不支持 %q", db), db)
}

// CheckTableRows implements optional driver.TableRowChecker in one read transaction: SQLite serves every
// statement of a transaction from the same snapshot of the file, its schema included, so the object the lookup in
// main.sqlite_master finds is the one the read reads, whatever other connections commit meanwhile. Both the
// catalog lookup and row probe are explicitly qualified with "main" so temporary objects cannot shadow them, and
// non-main database names are rejected before opening a transaction. Only a table is read, with SELECT 1 ... LIMIT 1;
// names match without regard to case, as SQLite resolves them. Every statement is bound to ctx, which
// modernc.org/sqlite turns into sqlite3_interrupt.
func (c *Conn) CheckTableRows(ctx context.Context, db, _, table string) (driver.TableRowCheck, error) {
	if err := validateSQLiteMainDB(db); err != nil {
		return driver.TableRowCheck{}, err
	}
	if err := ctx.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	var check driver.TableRowCheck
	_, err := c.conn.ExecContext(ctx, "BEGIN")
	if err == nil {
		check, err = c.checkTableRowsInTx(ctx, table)
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, rbErr := c.conn.ExecContext(rbCtx, "ROLLBACK"); rbErr != nil && !isSQLiteNoTransaction(rbErr) {
		return driver.TableRowCheck{}, &driver.TableRowCheckError{Err: err, RollbackErr: rbErr}
	}
	return check, err
}

func (c *Conn) checkTableRowsInTx(ctx context.Context, table string) (driver.TableRowCheck, error) {
	var kind string
	err := c.conn.QueryRowContext(ctx,
		`SELECT type FROM "main".sqlite_master WHERE name = ? COLLATE NOCASE AND type IN ('table', 'view', 'index')`, table).Scan(&kind)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return driver.TableRowCheck{Finding: driver.TableMissing}, nil
	case err != nil:
		return driver.TableRowCheck{}, err
	case kind == "view":
		return driver.TableRowCheck{Finding: driver.TableOtherKind, Kind: dto.ObjectView}, nil
	case kind != "table":
		return driver.TableRowCheck{Finding: driver.TableOtherKind}, nil
	}
	if afterTableLookup != nil {
		afterTableLookup()
	}
	rows, err := c.conn.QueryContext(ctx, `SELECT 1 FROM "main".`+QuoteIdent(table)+" LIMIT 1")
	if err != nil {
		return driver.TableRowCheck{}, err
	}
	hasRow := rows.Next()
	if err := rows.Close(); err != nil {
		return driver.TableRowCheck{}, err
	}
	if err := rows.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	if hasRow {
		return driver.TableRowCheck{Finding: driver.TableHasRows}, nil
	}
	return driver.TableRowCheck{Finding: driver.TableNoRows}, nil
}

// CheckCatalogObjects implements optional driver.CatalogObjectChecker against "main".sqlite_master in one read
// transaction so all requested names are checked on one snapshot without temporary objects shadowing main.
// Tables, views and indexes share the main namespace in SQLite; indexes are reported as visible with empty Kind
// ("其他类型") so a name now occupied by an index is not misreported as absent.
func (c *Conn) CheckCatalogObjects(ctx context.Context, db, _ string, names []string) driver.CatalogObjectBatchResult {
	if err := validateSQLiteMainDB(db); err != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
	}
	if err := ctx.Err(); err != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
	}
	out := make(map[string]driver.CatalogObjectCheck, len(names))
	if len(names) == 0 {
		return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: -1}
	}
	failedIdx := -1
	_, err := c.conn.ExecContext(ctx, "BEGIN")
	if err == nil {
		for i, name := range names {
			if cerr := ctx.Err(); cerr != nil {
				failedIdx = i
				err = cerr
				break
			}
			var kind string
			qerr := c.conn.QueryRowContext(ctx,
				`SELECT type FROM "main".sqlite_master WHERE name = ? COLLATE NOCASE AND type IN ('table', 'view', 'index')`, name).Scan(&kind)
			switch {
			case errors.Is(qerr, sql.ErrNoRows):
				out[name] = driver.CatalogObjectCheck{Finding: driver.CatalogObjectNotFound}
			case qerr != nil:
				failedIdx = i
				err = qerr
			case kind == "table":
				out[name] = driver.CatalogObjectCheck{Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable}
			case kind == "view":
				out[name] = driver.CatalogObjectCheck{Finding: driver.CatalogObjectVisible, Kind: dto.ObjectView}
			default:
				out[name] = driver.CatalogObjectCheck{Finding: driver.CatalogObjectVisible}
			}
			if err != nil {
				break
			}
		}
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, rbErr := c.conn.ExecContext(rbCtx, "ROLLBACK"); rbErr != nil && !isSQLiteNoTransaction(rbErr) && err == nil {
		return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: -1, Err: rbErr}
	}
	if err != nil {
		return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: failedIdx, Err: err}
	}
	return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: -1}
}

// afterTableLookup, when a test of this package sets it, runs in CheckTableRows between the lookup that found a
// table and the read of it, so another connection can try to replace the table right there.
var afterTableLookup func()

// isSQLiteNoTransaction reports the error of a ROLLBACK with no transaction open: an interrupted statement can end
// the transaction itself, so there is nothing left to roll back.
func isSQLiteNoTransaction(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "no transaction is active")
}

// --- ExecutionCanceler ---

// CancelInFlight interrupts the currently executing in-process SQLite statement via context cancel
// (which modernc.org/sqlite hooks to sqlite3_interrupt). Each statement holds its own isolated qCancel,
// so canceling statement A can NEVER disturb a queued statement B.
func (c *Conn) CancelInFlight(_ context.Context, _ driver.Conn) (bool, error) {
	c.cancelMu.Lock()
	cancelFn := c.activeCancel
	c.activeCancel = nil
	c.cancelMu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	return true, nil
}

// AbortInFlight implements driver.InFlightAborter by canceling the currently active
// SQLite statement context (which modernc.org/sqlite hooks to sqlite3_interrupt).
// Thread-safe and never closes the connection across goroutines.
func (c *Conn) AbortInFlight() {
	c.cancelMu.Lock()
	cancelFn := c.activeCancel
	c.activeCancel = nil
	c.cancelMu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
}

// InspectTxState implements driver.TxStateInspector for SQLite.
// Checks autocommit state without mutating data, disturbing active transactions/savepoints,
// or triggering sqlite3_rollback_hook:
//   - Inside any active transaction (BEGIN or outermost SAVEPOINT), BEGIN DEFERRED immediately
//     returns "cannot start a transaction within a transaction" -> ConnTxInTx.
//   - Outside a transaction (autocommit=1), BEGIN DEFERRED + COMMIT acquires no write lock
//     (works under mode=ro and PRAGMA query_only=ON) and returns ConnTxIdle.
func (c *Conn) InspectTxState(ctx context.Context) (driver.ConnTxState, error) {
	c.mu.Lock()
	closed := c.closed
	conn := c.conn
	c.mu.Unlock()
	if closed || conn == nil {
		return driver.ConnTxUnknown, dto.NewAppError(dto.ErrSessionLost, "SQLite 连接已关闭", "")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return driver.ConnTxUnknown, classifySQLiteError(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "within a transaction") {
			return driver.ConnTxInTx, nil
		}
		return driver.ConnTxUnknown, classifySQLiteError(err)
	}
	endCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, cerr := conn.ExecContext(endCtx, "COMMIT"); cerr != nil {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = conn.ExecContext(rbCtx, "ROLLBACK")
		rbCancel()
		return driver.ConnTxUnknown, classifySQLiteError(cerr)
	}
	return driver.ConnTxIdle, nil
}

func (c *Conn) setActiveCancel(fn context.CancelFunc) uint64 {
	c.cancelMu.Lock()
	c.activeCancelSeq++
	seq := c.activeCancelSeq
	c.activeCancel = fn
	c.cancelMu.Unlock()
	return seq
}

func (c *Conn) clearActiveCancel(seq uint64) {
	c.cancelMu.Lock()
	if c.activeCancelSeq == seq {
		c.activeCancel = nil
	}
	c.cancelMu.Unlock()
}

// --- MetaInspector ---

func (c *Conn) ListDatabases(ctx context.Context) ([]dto.DatabaseInfo, error) {
	rows, err := c.conn.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return []dto.DatabaseInfo{{Name: "main", IsSystem: false}}, nil
	}
	defer rows.Close()

	var out []dto.DatabaseInfo
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return nil, err
		}
		out = append(out, dto.DatabaseInfo{
			Name:     name,
			IsSystem: strings.EqualFold(name, "temp"),
		})
	}
	if len(out) == 0 {
		return []dto.DatabaseInfo{{Name: "main", IsSystem: false}}, nil
	}
	return out, rows.Err()
}

func (c *Conn) ListSchemas(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (c *Conn) ListTables(ctx context.Context, db, _ string) ([]dto.TableSummary, error) {
	if db == "" {
		db = "main"
	}
	master := QuoteIdent(db) + ".sqlite_master"
	rows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT name FROM %s
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%%'
		ORDER BY name`, master))
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	defer rows.Close()

	var out []dto.TableSummary
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, dto.TableSummary{
			Database: db,
			Name:     name,
			Engine:   "SQLite",
		})
	}
	return out, rows.Err()
}

func (c *Conn) ListViews(ctx context.Context, db, _ string) ([]dto.ObjectSummary, error) {
	if db == "" {
		db = "main"
	}
	master := QuoteIdent(db) + ".sqlite_master"
	rows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT name FROM %s
		WHERE type = 'view'
		ORDER BY name`, master))
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	defer rows.Close()

	var out []dto.ObjectSummary
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, dto.ObjectSummary{
			Database: db,
			Name:     name,
			Kind:     "view",
		})
	}
	return out, rows.Err()
}

func (c *Conn) GetTableDetail(ctx context.Context, db, _, table string) (*dto.TableDetail, error) {
	if db == "" {
		db = "main"
	}
	ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{
		Database: db,
		Table:    table,
	}, c.readOnly)
	if err != nil {
		return nil, err
	}
	idxs, _, err := c.readIndexes(ctx, db, table)
	if err != nil {
		return nil, err
	}
	cols := make([]dto.ColumnDetail, len(ws.Columns))
	for i, wc := range ws.Columns {
		cols[i] = wc.Detail
	}
	return &dto.TableDetail{
		Database:    ws.Database,
		Name:        ws.Table,
		Engine:      ws.StorageEngine,
		Columns:     cols,
		Indexes:     idxs,
		Editability: ws.Editability,
	}, nil
}

func (c *Conn) GetTableDDL(ctx context.Context, db, _, table string) (string, error) {
	if db == "" {
		db = "main"
	}
	master := QuoteIdent(db) + ".sqlite_master"
	var mainDDL sql.NullString
	err := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT sql FROM %s
		WHERE type IN ('table', 'view') AND name = ?`, master), table).Scan(&mainDDL)
	if err != nil {
		return "", classifySQLiteError(err)
	}

	var parts []string
	if mainDDL.Valid && strings.TrimSpace(mainDDL.String) != "" {
		parts = append(parts, strings.TrimRight(strings.TrimSpace(mainDDL.String), ";")+";")
	}

	// Include secondary indexes & triggers defined on this table for faithful DDL inspection.
	rows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT sql FROM %s
		WHERE type IN ('index', 'trigger') AND tbl_name = ? AND sql IS NOT NULL
		ORDER BY type, name`, master), table)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimRight(strings.TrimSpace(s), ";")+";")
			}
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// InspectTableEditability computes 3-dimension editability for SQLite via strict InspectWriteSchema.
func (c *Conn) InspectTableEditability(ctx context.Context, db, _, table string, clientReadOnly bool) (dto.TableEditability, error) {
	ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{
		Database: db,
		Table:    table,
	}, clientReadOnly)
	if err != nil {
		return dto.TableEditability{}, err
	}
	return ws.Editability, nil
}

func (c *Conn) FetchCompletionCatalog(ctx context.Context, db, _ string) (*dto.CompletionCatalog, error) {
	if db == "" {
		db = "main"
	}
	tables, err := c.ListTables(ctx, db, "")
	if err != nil {
		return nil, err
	}
	views, _ := c.ListViews(ctx, db, "")

	cat := &dto.CompletionCatalog{
		Database: db,
		Tables:   make(map[string][]string, len(tables)+len(views)),
	}
	for _, t := range tables {
		cols, _, cerr := c.readColumns(ctx, db, t.Name)
		if cerr != nil {
			continue
		}
		names := make([]string, len(cols))
		for i, col := range cols {
			names[i] = col.Name
		}
		cat.Tables[t.Name] = names
	}
	for _, v := range views {
		cols, _, cerr := c.readColumns(ctx, db, v.Name)
		if cerr != nil {
			continue
		}
		names := make([]string, len(cols))
		for i, col := range cols {
			names[i] = col.Name
		}
		cat.Tables[v.Name] = names
	}
	return cat, nil
}

// --- TableBrowser ---

func (c *Conn) BrowseTable(ctx context.Context, req dto.BrowseTableRequest, edit dto.TableEditability) (*dto.BrowseTableResponse, error) {
	db := req.Database
	if db == "" {
		db = "main"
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

	colsInfo, _, err := c.readColumns(ctx, db, req.Table)
	if err != nil {
		return nil, err
	}
	validCols := make(map[string]bool, len(colsInfo))
	pkSet := make(map[string]bool, len(edit.KeyColumns))
	for _, col := range colsInfo {
		validCols[col.Name] = true
		if col.IsPrimaryKey {
			pkSet[col.Name] = true
		}
	}
	for _, k := range edit.KeyColumns {
		pkSet[k] = true
	}

	var whereAndOrder strings.Builder
	if filter := strings.TrimSpace(req.FilterWhere); filter != "" {
		fmt.Fprintf(&whereAndOrder, " WHERE %s", filter)
	}

	var orderCols []string
	stableOrder := false
	if req.SortColumn != "" && validCols[req.SortColumn] {
		dir := "ASC"
		if strings.EqualFold(req.SortDir, "desc") {
			dir = "DESC"
		}
		fmt.Fprintf(&whereAndOrder, " ORDER BY %s %s", QuoteIdent(req.SortColumn), dir)
		orderCols = append(orderCols, req.SortColumn)
		for _, k := range edit.KeyColumns {
			if k != req.SortColumn {
				fmt.Fprintf(&whereAndOrder, ", %s ASC", QuoteIdent(k))
				orderCols = append(orderCols, k)
			}
		}
		stableOrder = len(edit.KeyColumns) > 0
	} else if len(edit.KeyColumns) > 0 {
		whereAndOrder.WriteString(" ORDER BY ")
		for i, k := range edit.KeyColumns {
			if i > 0 {
				whereAndOrder.WriteString(", ")
			}
			fmt.Fprintf(&whereAndOrder, "%s ASC", QuoteIdent(k))
			orderCols = append(orderCols, k)
		}
		stableOrder = true
	}

	offset := (page - 1) * pageSize
	fmt.Fprintf(&whereAndOrder, " LIMIT %d OFFSET %d", pageSize+1, offset)
	suffix := whereAndOrder.String()

	displaySQL := fmt.Sprintf("SELECT * FROM %s.%s%s", QuoteIdent(db), QuoteIdent(req.Table), suffix)

	// Projection strategy for SQLite BrowseTable:
	//   - Paired typed select (1..1000 cols): projects (CASE..., typeof(col)) per column (<= 2000 result cols).
	//   - Wide typed select (> 1000 cols): projects ONLY (CASE WHEN typeof(col) = 'text' THEN '' || col ELSE col END)
	//     so result columns stay <= SQLite's default 2000-column limit while still preventing modernc.org/sqlite
	//     from reformatting DATETIME text, and derives StorageClass from the scanned Go driver value.
	//   - Fallback (no colsInfo): SELECT *.
	var actualSQL string
	useMetaCols := len(colsInfo) > 0
	usePairedTypeof := useMetaCols && len(colsInfo) <= maxPairedTypeofCols
	if useMetaCols {
		var sb strings.Builder
		sb.WriteString("SELECT ")
		for i, col := range colsInfo {
			if i > 0 {
				sb.WriteString(", ")
			}
			qCol := QuoteIdent(col.Name)
			if usePairedTypeof {
				fmt.Fprintf(&sb, "CASE WHEN typeof(%s) = 'text' THEN '' || %s ELSE %s END, typeof(%s)", qCol, qCol, qCol, qCol)
			} else {
				fmt.Fprintf(&sb, "CASE WHEN typeof(%s) = 'text' THEN '' || %s ELSE %s END", qCol, qCol, qCol)
			}
		}
		fmt.Fprintf(&sb, " FROM %s.%s%s", QuoteIdent(db), QuoteIdent(req.Table), suffix)
		actualSQL = sb.String()
	} else {
		actualSQL = displaySQL
	}

	start := time.Now()
	rows, err := c.conn.QueryContext(ctx, actualSQL)
	if err != nil {
		return nil, classifySQLiteError(err)
	}

	var cols []dto.ColumnMeta
	if useMetaCols {
		cols = make([]dto.ColumnMeta, len(colsInfo))
		for i, ci := range colsInfo {
			cols[i] = dto.ColumnMeta{
				Name:         ci.Name,
				DatabaseType: ci.DataType,
				Kind:         classifySQLiteColumnKind(ci.DataType),
				Nullable:     ci.Nullable,
				IsPrimaryKey: pkSet[ci.Name],
			}
		}
	} else {
		colTypes, err := rows.ColumnTypes()
		if err != nil {
			_ = rows.Close()
			return nil, classifySQLiteError(err)
		}
		cols = make([]dto.ColumnMeta, len(colTypes))
		for i, ct := range colTypes {
			dbType := ct.DatabaseTypeName()
			cols[i] = dto.ColumnMeta{
				Name:         ct.Name(),
				DatabaseType: dbType,
				Kind:         classifySQLiteColumnKind(dbType),
				Nullable:     true,
				IsPrimaryKey: pkSet[ct.Name()],
			}
		}
	}

	var data [][]dto.CellValue
	hasMore := false
	scanCount := len(cols)
	if usePairedTypeof {
		scanCount = len(cols) * 2
	}
	scanVals := make([]any, scanCount)
	scanPtrs := make([]any, scanCount)
	for i := range scanVals {
		scanPtrs[i] = &scanVals[i]
	}

	for rows.Next() {
		if len(data) == pageSize {
			hasMore = true
			break
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			_ = rows.Close()
			return nil, classifySQLiteError(err)
		}
		row := make([]dto.CellValue, len(cols))
		for i := range cols {
			if usePairedTypeof {
				val := scanVals[i*2]
				sc, _ := scanVals[i*2+1].(string)
				cell := convertSQLiteCell(val, cols[i], nil)
				if sc != "" {
					cell.StorageClass = sc
				}
				row[i] = cell
			} else if useMetaCols {
				val := scanVals[i]
				sc := inferSQLiteStorageClass(val)
				cell := convertSQLiteCell(val, cols[i], nil)
				if sc != "" {
					cell.StorageClass = sc
				}
				row[i] = cell
			} else {
				row[i] = convertSQLiteCell(scanVals[i], cols[i], nil)
			}
		}
		data = append(data, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, classifySQLiteError(err)
	}
	// Explicitly close open cursor BEFORE issuing COUNT(*) on the single pinned connection.
	_ = rows.Close()

	var totalRows int64
	totalKnown := false
	var countSQL strings.Builder
	fmt.Fprintf(&countSQL, "SELECT COUNT(*) FROM %s.%s", QuoteIdent(db), QuoteIdent(req.Table))
	if filter := strings.TrimSpace(req.FilterWhere); filter != "" {
		fmt.Fprintf(&countSQL, " WHERE %s", filter)
	}
	if err := c.conn.QueryRowContext(ctx, countSQL.String()).Scan(&totalRows); err == nil {
		totalKnown = true
	}

	return &dto.BrowseTableResponse{
		Columns:         cols,
		Rows:            data,
		Page:            page,
		PageSize:        pageSize,
		HasMore:         hasMore,
		TotalKnown:      totalKnown,
		TotalRows:       totalRows,
		DurationMs:      time.Since(start).Milliseconds(),
		ExecutedSQL:     displaySQL,
		StableOrderUsed: stableOrder,
		OrderColumns:    orderCols,
		Editability:     edit,
	}, nil
}

// --- Internal Metadata Helpers ---

type pkEntry struct {
	name  string
	order int
}

func (c *Conn) readColumns(ctx context.Context, db, table string) ([]dto.ColumnDetail, []string, error) {
	q := fmt.Sprintf("PRAGMA %s.table_xinfo(%s)", QuoteIdent(db), QuoteIdent(table))
	rows, err := c.conn.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, classifySQLiteError(err)
	}
	defer rows.Close()

	var cols []dto.ColumnDetail
	var pks []pkEntry
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk, hidden int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk, &hidden); err != nil {
			return nil, nil, err
		}
		if hidden == 1 {
			continue
		}
		genKind := ""
		if hidden == 2 {
			genKind = "virtual"
		} else if hidden == 3 {
			genKind = "stored"
		}
		col := dto.ColumnDetail{
			Name:          name,
			DataType:      colType,
			ColumnType:    colType,
			Nullable:      notNull == 0,
			IsPrimaryKey:  pk > 0,
			HasDefault:    dflt.Valid,
			DefaultValue:  dflt.String,
			GeneratedKind: genKind,
			Insertable:    genKind == "",
			Updatable:     genKind == "",
			OrdinalPos:    len(cols) + 1,
		}
		if pk > 0 {
			pks = append(pks, pkEntry{name: name, order: pk})
		}
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	sort.Slice(pks, func(i, j int) bool { return pks[i].order < pks[j].order })
	pkNames := make([]string, len(pks))
	for i, p := range pks {
		pkNames[i] = p.name
	}
	return cols, pkNames, nil
}

type sqliteIndexMeta struct {
	name          string
	unique        bool
	origin        string
	partial       bool
	columns       []string
	hasExpression bool
}

func (c *Conn) readIndexes(ctx context.Context, db, table string) ([]dto.IndexDetail, []sqliteIndexMeta, error) {
	return c.readIndexesWith(ctx, c.conn, db, table)
}

func (c *Conn) readIndexesWith(ctx context.Context, q sqliteQuerier, db, table string) ([]dto.IndexDetail, []sqliteIndexMeta, error) {
	iqList := fmt.Sprintf("PRAGMA %s.index_list(%s)", QuoteIdent(db), QuoteIdent(table))
	rows, err := q.QueryContext(ctx, iqList)
	if err != nil {
		return nil, nil, classifySQLiteError(err)
	}

	type rawIdx struct {
		name    string
		unique  bool
		origin  string
		partial bool
	}
	var rawList []rawIdx
	for rows.Next() {
		var seq, uniq, part int
		var name, origin string
		if err := rows.Scan(&seq, &name, &uniq, &origin, &part); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		rawList = append(rawList, rawIdx{
			name:    name,
			unique:  uniq != 0,
			origin:  origin,
			partial: part != 0,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()

	details := make([]dto.IndexDetail, 0, len(rawList))
	metas := make([]sqliteIndexMeta, 0, len(rawList))
	for _, r := range rawList {
		iq := fmt.Sprintf("PRAGMA %s.index_info(%s)", QuoteIdent(db), QuoteIdent(r.name))
		irows, ierr := q.QueryContext(ctx, iq)
		if ierr != nil {
			return nil, nil, classifySQLiteError(ierr)
		}
		var colNames []string
		hasExpr := false
		for irows.Next() {
			var seqno, cid int
			var cname sql.NullString
			if err := irows.Scan(&seqno, &cid, &cname); err != nil {
				_ = irows.Close()
				return nil, nil, err
			}
			if cid < 0 || !cname.Valid {
				hasExpr = true
			} else {
				colNames = append(colNames, cname.String)
			}
		}
		if err := irows.Err(); err != nil {
			_ = irows.Close()
			return nil, nil, classifySQLiteError(err)
		}
		_ = irows.Close()

		details = append(details, dto.IndexDetail{
			Name:      r.name,
			Columns:   colNames,
			Unique:    r.unique,
			Primary:   r.origin == "pk",
			IndexType: "BTREE",
		})
		metas = append(metas, sqliteIndexMeta{
			name:          r.name,
			unique:        r.unique,
			origin:        r.origin,
			partial:       r.partial,
			columns:       colNames,
			hasExpression: hasExpr,
		})
	}
	return details, metas, nil
}

// --- Row Stream ---

type sqliteRowStream struct {
	conn      *Conn
	rows      *sql.Rows
	cols      []dto.ColumnMeta
	qCancel   context.CancelFunc
	cancelSeq uint64
	scanVals  []any
	scanPtrs  []any
	closed    bool
}

func (s *sqliteRowStream) Columns() []dto.ColumnMeta {
	return s.cols
}

func (s *sqliteRowStream) Next(regBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return nil, false, classifySQLiteError(err)
		}
		return nil, false, nil
	}
	if s.scanVals == nil {
		s.scanVals = make([]any, len(s.cols))
		s.scanPtrs = make([]any, len(s.cols))
		for i := range s.scanVals {
			s.scanPtrs[i] = &s.scanVals[i]
		}
	}
	if err := s.rows.Scan(s.scanPtrs...); err != nil {
		return nil, false, classifySQLiteError(err)
	}
	out := make([]dto.CellValue, len(s.cols))
	for i := range s.cols {
		out[i] = convertSQLiteCell(s.scanVals[i], s.cols[i], regBlob)
	}
	return out, true, nil
}

func (s *sqliteRowStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.rows.Close()
	s.conn.clearActiveCancel(s.cancelSeq)
	s.qCancel()
	if err != nil {
		return classifySQLiteError(err)
	}
	return nil
}

// StreamTableForExport implements driver.TableExportRowStreamer for lossless streaming SQLite table export.
// Reuses BrowseTable's maxPairedTypeofCols (1000) projection strategy:
//   - <= 1000 columns: projects (CASE WHEN typeof(col)='text' THEN ''||col ELSE col END, typeof(col))
//   - > 1000 columns:  projects single CASE expression per column (staying within SQLite's 2000-column limit)
//     and derives StorageClass from the scanned Go driver value.
func (c *Conn) StreamTableForExport(ctx context.Context, db, _, table string, columns []string) (driver.RowStream, error) {
	if db == "" {
		db = "main"
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "SQLite 导出缺少目标表名", "")
	}
	if len(columns) == 0 {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "SQLite 导出缺少列清单", table)
	}

	colsInfo, _, err := c.readColumns(ctx, db, table)
	if err != nil {
		return nil, err
	}
	infoByName := make(map[string]dto.ColumnDetail, len(colsInfo))
	for _, ci := range colsInfo {
		infoByName[ci.Name] = ci
		infoByName[strings.ToLower(ci.Name)] = ci
	}

	usePairedTypeof := len(columns) <= maxPairedTypeofCols
	var sb strings.Builder
	sb.WriteString("SELECT ")
	metaCols := make([]dto.ColumnMeta, len(columns))
	for i, colName := range columns {
		if i > 0 {
			sb.WriteString(", ")
		}
		qCol := QuoteIdent(colName)
		if usePairedTypeof {
			fmt.Fprintf(&sb, "CASE WHEN typeof(%s) = 'text' THEN '' || %s ELSE %s END, typeof(%s)", qCol, qCol, qCol, qCol)
		} else {
			fmt.Fprintf(&sb, "CASE WHEN typeof(%s) = 'text' THEN '' || %s ELSE %s END", qCol, qCol, qCol)
		}
		ci, ok := infoByName[colName]
		if !ok {
			ci = infoByName[strings.ToLower(colName)]
		}
		metaCols[i] = dto.ColumnMeta{
			Name:         colName,
			DatabaseType: ci.DataType,
			Kind:         classifySQLiteColumnKind(ci.DataType),
			Nullable:     ci.Nullable,
			IsPrimaryKey: ci.IsPrimaryKey,
		}
	}
	fmt.Fprintf(&sb, " FROM %s.%s", QuoteIdent(db), QuoteIdent(table))

	qCtx, qCancel := context.WithCancel(ctx)
	seq := c.setActiveCancel(qCancel)
	rows, err := c.conn.QueryContext(qCtx, sb.String())
	if err != nil {
		c.clearActiveCancel(seq)
		qCancel()
		return nil, classifySQLiteError(err)
	}

	return &sqliteExportRowStream{
		conn:            c,
		rows:            rows,
		cols:            metaCols,
		usePairedTypeof: usePairedTypeof,
		qCancel:         qCancel,
		cancelSeq:       seq,
	}, nil
}

type sqliteExportRowStream struct {
	conn            *Conn
	rows            *sql.Rows
	cols            []dto.ColumnMeta
	usePairedTypeof bool
	qCancel         context.CancelFunc
	cancelSeq       uint64
	scanVals        []any
	scanPtrs        []any
	closed          bool
}

func (s *sqliteExportRowStream) Columns() []dto.ColumnMeta {
	return s.cols
}

func (s *sqliteExportRowStream) Next(regBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return nil, false, classifySQLiteError(err)
		}
		return nil, false, nil
	}
	if s.scanVals == nil {
		n := len(s.cols)
		if s.usePairedTypeof {
			n *= 2
		}
		s.scanVals = make([]any, n)
		s.scanPtrs = make([]any, n)
		for i := range s.scanVals {
			s.scanPtrs[i] = &s.scanVals[i]
		}
	}
	if err := s.rows.Scan(s.scanPtrs...); err != nil {
		return nil, false, classifySQLiteError(err)
	}
	out := make([]dto.CellValue, len(s.cols))
	for i := range s.cols {
		if s.usePairedTypeof {
			val := s.scanVals[i*2]
			sc, _ := s.scanVals[i*2+1].(string)
			cell := convertSQLiteCell(val, s.cols[i], regBlob)
			if sc != "" {
				cell.StorageClass = sc
			}
			out[i] = cell
		} else {
			val := s.scanVals[i]
			sc := inferSQLiteStorageClass(val)
			cell := convertSQLiteCell(val, s.cols[i], regBlob)
			if sc != "" {
				cell.StorageClass = sc
			}
			out[i] = cell
		}
	}
	return out, true, nil
}

func (s *sqliteExportRowStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.rows.Close()
	s.conn.clearActiveCancel(s.cancelSeq)
	s.qCancel()
	if err != nil {
		return classifySQLiteError(err)
	}
	return nil
}

// --- Value Fidelity Conversion ---

// inferSQLiteStorageClass maps the raw Go value scanned from SQLite's CASE text-preserving projection
// back to SQLite's exact typeof() storage class ("null"|"integer"|"real"|"text"|"blob"), used for
// wide tables (> 1000 columns) so BrowseTable stays within SQLITE_MAX_COLUMN without losing edit metadata.
func inferSQLiteStorageClass(raw any) string {
	switch raw.(type) {
	case nil:
		return "null"
	case int64, int, int32, int16, int8, uint64, uint, uint32, uint16, uint8:
		return "integer"
	case float64, float32:
		return "real"
	case string:
		return "text"
	case []byte:
		return "blob"
	default:
		return ""
	}
}

func convertSQLiteCell(raw any, col dto.ColumnMeta, regBlob driver.BlobRegistrar) dto.CellValue {
	if raw == nil {
		return dto.CellValue{Kind: dto.KindNull}
	}

	switch v := raw.(type) {
	case int64:
		kind := dto.KindInt
		if col.Kind == dto.KindBigInt || v > 9007199254740991 || v < -9007199254740991 {
			kind = dto.KindBigInt
		}
		return dto.CellValue{
			Kind: kind,
			Text: strconv.FormatInt(v, 10),
		}
	case float64:
		return dto.CellValue{
			Kind: dto.KindFloat,
			Text: strconv.FormatFloat(v, 'g', -1, 64),
		}
	case bool:
		if v {
			return dto.CellValue{Kind: dto.KindBool, Text: "true"}
		}
		return dto.CellValue{Kind: dto.KindBool, Text: "false"}
	case []byte:
		cell := dto.CellValue{
			Kind:       dto.KindBinary,
			ByteLength: int64(len(v)),
		}
		if len(v) > binPreviewLen {
			cell.Text = "0x" + hex.EncodeToString(v[:binPreviewLen]) + "..."
			cell.Truncated = true
		} else {
			cell.Text = "0x" + hex.EncodeToString(v)
		}
		if regBlob != nil && len(v) > 0 {
			cp := make([]byte, len(v))
			copy(cp, v)
			cell.StreamRef = regBlob("application/octet-stream", col.Name+".bin", cp)
		}
		return cell
	case time.Time:
		return dto.CellValue{
			Kind: dto.KindDateTime,
			Text: v.Format("2006-01-02 15:04:05.999999999"),
		}
	case string:
		kind := dto.KindString
		switch col.Kind {
		case dto.KindDecimal, dto.KindJSON, dto.KindDateTime, dto.KindBigInt:
			kind = col.Kind
		}
		if len(v) > textTruncLimit {
			cell := dto.CellValue{
				Kind:       kind,
				Text:       truncateUTF8String(v, textTruncLimit),
				Truncated:  true,
				ByteLength: int64(len(v)),
			}
			if regBlob != nil {
				cell.StreamRef = regBlob("text/plain; charset=utf-8", col.Name+".txt", []byte(v))
			}
			return cell
		}
		return dto.CellValue{
			Kind: kind,
			Text: v,
		}
	default:
		return dto.CellValue{
			Kind: dto.KindString,
			Text: fmt.Sprint(v),
		}
	}
}

func classifySQLiteColumnKind(dbType string) dto.ValueKind {
	t := strings.ToUpper(strings.TrimSpace(dbType))
	switch {
	case strings.Contains(t, "BIGINT"):
		return dto.KindBigInt
	case strings.Contains(t, "DECIMAL") || strings.Contains(t, "NUMERIC"):
		return dto.KindDecimal
	case strings.Contains(t, "INT"):
		return dto.KindInt
	case strings.Contains(t, "REAL") || strings.Contains(t, "FLOA") || strings.Contains(t, "DOUB"):
		return dto.KindFloat
	case strings.Contains(t, "BLOB"):
		return dto.KindBinary
	case strings.Contains(t, "JSON"):
		return dto.KindJSON
	case strings.Contains(t, "DATE") || strings.Contains(t, "TIME"):
		return dto.KindDateTime
	case strings.Contains(t, "BOOL"):
		return dto.KindBool
	default:
		return dto.KindString
	}
}

func truncateUTF8String(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	b := []byte(s[:limit])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func QuoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func classifySQLiteError(err error) *dto.AppError {
	if err == nil {
		return nil
	}
	var appErr *dto.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	msg := err.Error()
	var sqlErr *moderncsqlite.Error
	primaryCode := 0
	if errors.As(err, &sqlErr) {
		primaryCode = sqlErr.Code() & 0xff
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || primaryCode == sqlitePrimaryInterrupt {
		return &dto.AppError{
			Code:    dto.ErrStatementCanceled,
			Message: "当前语句已取消，原会话保持存活",
			Detail:  msg,
		}
	}
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, sqldriver.ErrBadConn) {
		return &dto.AppError{
			Code:    dto.ErrSessionLost,
			Message: "SQLite 连接已关闭或失效",
			Detail:  msg,
		}
	}
	// Definite SQLite constraint errors (including trigger RAISE(FAIL/ABORT/ROLLBACK, ...))
	// must never be misclassified by user-defined error message substrings.
	// Preserve SQLState "23000" and wrapped *moderncsqlite.Error cause so streaming SQL import
	// can recognize definite SQLite constraint rejections under ContinueOnError while keeping Code=ErrInternal.
	if primaryCode == sqlitePrimaryConstraint {
		return (&dto.AppError{
			Code:     dto.ErrInternal,
			Message:  "SQLite 约束或触发器拒绝执行",
			Detail:   msg,
			SQLState: "23000",
		}).WithCause(err)
	}
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "readonly") || strings.Contains(lower, "read-only") {
		return &dto.AppError{
			Code:    dto.ErrReadOnlyDenied,
			Message: "SQLite 数据库处于只读模式，拒绝写入操作",
			Detail:  msg,
		}
	}
	if strings.Contains(lower, "syntax error") || strings.Contains(lower, "near ") {
		return &dto.AppError{
			Code:    dto.ErrSQLSyntax,
			Message: "SQL 语法错误",
			Detail:  msg,
		}
	}
	return &dto.AppError{
		Code:    dto.ErrInternal,
		Message: "SQLite 执行失败",
		Detail:  msg,
	}
}
