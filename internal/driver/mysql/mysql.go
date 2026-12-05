package mysql

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	mysqldriver "github.com/go-sql-driver/mysql"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	trackedNetName = "sqlm-mysql-tracked"
	textTruncLimit = 64 * 1024
	binPreviewLen  = 64
)

type dialSlot struct {
	realAddr      string
	customDial    func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsCfg        *tls.Config
	allowFallback bool
	password      string
	trackedConn   *driver.TrackedConn
	sessionTrack  *sessionTrackConn
}

var (
	registerDialOnce sync.Once
	dialSeq          atomic.Uint64
	dialSlots        sync.Map // token -> *dialSlot
)

func ensureTrackedDialerRegistered() {
	registerDialOnce.Do(func() {
		mysqldriver.RegisterDialContext(trackedNetName, func(ctx context.Context, token string) (net.Conn, error) {
			raw, ok := dialSlots.Load(token)
			if !ok {
				return nil, fmt.Errorf("mysql tracked dial slot missing for %s", token)
			}
			slot := raw.(*dialSlot)
			dialFn := slot.customDial
			if dialFn == nil {
				d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
				dialFn = d.DialContext
			}
			c, err := dialFn(ctx, "tcp", slot.realAddr)
			if err != nil {
				return nil, err
			}
			tc := driver.NewTrackedConn(c)
			slot.trackedConn = tc
			st := newSessionTrackConn(tc, slot.tlsCfg, slot.allowFallback, slot.password)
			slot.sessionTrack = st
			return st, nil
		})
	})
}

// Opener opens physical MySQL / MariaDB connections using go-sql-driver/mysql.
type Opener struct {
	engine dto.EngineType
}

// NewOpener creates an Opener for EngineMySQL (or EngineMariaDB reusing MySQL protocol).
func NewOpener(engine dto.EngineType) *Opener {
	if engine == "" {
		engine = dto.EngineMySQL
	}
	return &Opener{engine: engine}
}

func (o *Opener) Type() dto.EngineType { return o.engine }

func (o *Opener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	ensureTrackedDialerRegistered()

	port := cfg.Port
	if port <= 0 {
		port = 3306
	}
	host := cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	mc := mysqldriver.NewConfig()
	mc.User = cfg.Username
	mc.Passwd = cfg.Password
	mc.Net = trackedNetName
	mc.DBName = cfg.Database
	mc.Timeout = timeout
	mc.ParseTime = false
	mc.ClientFoundRows = true
	mc.MultiStatements = false
	mc.AllowNativePasswords = true
	mc.CheckConnLiveness = true

	sessionNonce := generateMySQLSessionNonce()
	if sessionNonce != "" {
		mc.ConnectionAttributes = "hesper_sid:" + sessionNonce
	}

	if err := configureTLS(mc, cfg.TLS, host); err != nil {
		return nil, err
	}
	tlsCfg := mc.TLS
	allowFallback := mc.AllowFallbackToPlaintext
	// Hand TLS upgrade to sessionTrackConn so CLIENT_SESSION_TRACK OK/EOF packets remain
	// observable on both plaintext and TLS/mTLS connections.
	mc.TLS = nil
	mc.AllowFallbackToPlaintext = false

	token := fmt.Sprintf("m-%d", dialSeq.Add(1))
	mc.Addr = token
	slot := &dialSlot{
		realAddr:      net.JoinHostPort(host, strconv.Itoa(port)),
		customDial:    cfg.DialContext,
		tlsCfg:        tlsCfg,
		allowFallback: allowFallback,
		password:      cfg.Password,
	}
	dialSlots.Store(token, slot)
	defer dialSlots.Delete(token)

	connector, err := mysqldriver.NewConnector(mc)
	if err != nil {
		return nil, fmt.Errorf("build mysql connector: %w", err)
	}

	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	// Acquire the single dedicated physical connection immediately.
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, classifyMySQLError(err, false)
	}

	// Capture server identity and CONNECTION_ID() for bypass KILL QUERY.
	var versionStr, versionComment string
	var serverConnID uint64
	var currentDB sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT VERSION(), @@version_comment, CONNECTION_ID(), DATABASE()").
		Scan(&versionStr, &versionComment, &serverConnID, &currentDB); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, classifyMySQLError(err, false)
	}

	detected := dto.EngineMySQL
	if strings.Contains(strings.ToLower(versionStr), "mariadb") ||
		strings.Contains(strings.ToLower(versionComment), "mariadb") {
		detected = dto.EngineMariaDB
	}
	if slot.sessionTrack != nil {
		slot.sessionTrack.SetServerVersion(versionStr, detected == dto.EngineMariaDB)
	}

	// Capture physical server instance UUID and monotonic Performance Schema thread ID on MySQL
	// so bypass control verification is cryptographically bound to this exact instance and session
	// (@@server_uuid + PROCESSLIST_ID + THREAD_ID + hesper_sid connect attribute).
	var serverUUID string
	var serverThreadID uint64
	if detected == dto.EngineMySQL {
		var rawUUID sql.NullString
		var rawThreadID sql.NullInt64
		if idErr := conn.QueryRowContext(ctx, "SELECT @@server_uuid, PS_CURRENT_THREAD_ID()").
			Scan(&rawUUID, &rawThreadID); idErr != nil {
			if errors.Is(idErr, context.Canceled) || errors.Is(idErr, context.DeadlineExceeded) || ctx.Err() != nil {
				_ = conn.Close()
				_ = db.Close()
				return nil, classifyMySQLError(idErr, false)
			}
		} else if rawUUID.Valid && strings.TrimSpace(rawUUID.String) != "" && rawThreadID.Valid && rawThreadID.Int64 > 0 {
			serverUUID = strings.TrimSpace(rawUUID.String)
			serverThreadID = uint64(rawThreadID.Int64)
		}
	}

	// Capture server-wide @@lower_case_table_names once during connect handshake under bounded ctx
	// so callers (e.g. ER graph) know whether database & table identifiers are case-insensitive (1/2)
	// or case-sensitive (0 / unavailable) without issuing an uncancelable per-request query.
	var tableNamesCaseInsensitive bool
	var rawLCTN sql.NullInt64
	if lctnErr := conn.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&rawLCTN); lctnErr != nil {
		if errors.Is(lctnErr, context.Canceled) || errors.Is(lctnErr, context.DeadlineExceeded) || ctx.Err() != nil {
			_ = conn.Close()
			_ = db.Close()
			return nil, classifyMySQLError(lctnErr, false)
		}
	} else if rawLCTN.Valid && (rawLCTN.Int64 == 1 || rawLCTN.Int64 == 2) {
		tableNamesCaseInsensitive = true
	}

	// Enable protocol-level session schema tracking, state-change tracking, and guard sysvars BEFORE any user SQL runs
	// so USE, DROP DATABASE, CALL, and EXECUTE report authoritative state changes in OK/EOF packets with zero extra queries.
	// If enabling fails due to context cancellation/timeout, abort Open; otherwise keep tracking
	// explicitly untrusted/unknown so Track B TabSession blocks SQL dispatch until tracking recovers.
	trackErr := enableSessionTrackOnConn(ctx, conn, slot.sessionTrack, currentDB.String)
	if trackErr != nil && (errors.Is(trackErr, context.Canceled) || errors.Is(trackErr, context.DeadlineExceeded) || ctx.Err() != nil) {
		_ = conn.Close()
		_ = db.Close()
		return nil, classifyMySQLError(trackErr, false)
	}

	if cfg.ReadOnly {
		// Client read-only session guardrail (database privileges remain authoritative for strong read-only).
		if _, err := conn.ExecContext(ctx, "SET SESSION transaction_read_only = 1"); err != nil {
			// Fallback for older MySQL 5.7 builds using tx_read_only.
			_, _ = conn.ExecContext(ctx, "SET SESSION tx_read_only = 1")
		}
	}

	connCtx, connCancel := context.WithCancel(context.Background())

	return &Conn{
		db:                        db,
		conn:                      conn,
		tracked:                   slot.trackedConn,
		sessionTrack:              slot.sessionTrack,
		connCtx:                   connCtx,
		connCancel:                connCancel,
		detectedType:              detected,
		version:                   versionStr,
		serverConnID:              serverConnID,
		serverUUID:                serverUUID,
		serverThreadID:            serverThreadID,
		sessionNonce:              sessionNonce,
		currentDB:                 currentDB.String,
		tableNamesCaseInsensitive: tableNamesCaseInsensitive,
		readOnly:                  cfg.ReadOnly,
	}, nil
}

func generateMySQLSessionNonce() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

func configureTLS(mc *mysqldriver.Config, tlsCfg dto.TLSConfig, host string) error {
	tc, err := driver.BuildTLSConfig(tlsCfg, host)
	if err != nil {
		return err
	}
	mode := driver.NormalizeTLSMode(tlsCfg.Mode)
	mc.TLSConfig = ""
	mc.TLS = tc
	mc.AllowFallbackToPlaintext = (mode == "prefer")
	return nil
}

// Conn represents one dedicated physical MySQL / MariaDB connection.
// Implements driver.Conn, QueryExecutor, ExecutionCanceler, DatabaseSwitcher, ProtocolDatabaseTracker, MetaInspector, TableBrowser.
type Conn struct {
	mu                        sync.Mutex
	db                        *sql.DB
	conn                      *sql.Conn
	tracked                   *driver.TrackedConn
	sessionTrack              *sessionTrackConn
	connCtx                   context.Context
	connCancel                context.CancelFunc
	detectedType              dto.EngineType
	version                   string
	serverConnID              uint64
	serverUUID                string
	serverThreadID            uint64
	sessionNonce              string
	currentDB                 string
	tableNamesCaseInsensitive bool
	readOnly                  bool
	closed                    bool
	controlVerifyQuery        func(ctx context.Context, ctrl *Conn, id mysqlControlIdentity) ([]controlVerifyRow, error)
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
	c.connCancel()
	conn := c.conn
	db := c.db
	c.mu.Unlock()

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
	c.mu.Lock()
	defer c.mu.Unlock()
	return driver.ServerFact{
		DetectedType:              c.detectedType,
		ServerVersion:             c.version,
		CurrentDB:                 c.currentDB,
		ServerConnID:              strconv.FormatUint(c.serverConnID, 10),
		TableNamesCaseInsensitive: c.tableNamesCaseInsensitive,
	}, nil
}

func (c *Conn) Dialect() dto.EngineType { return c.detectedType }

func (c *Conn) Capabilities(serverVersion string) dto.Capabilities {
	isMaria := c.detectedType == dto.EngineMariaDB
	majorVer := parseMajorVersion(serverVersion)
	isMySQL8Plus := !isMaria && majorVer >= 8
	return dto.Capabilities{
		FixedDatabase:              false,
		ViewsDefinitionOnly:        false,
		RestrictedReadOnlyQuery:    false,
		HasDatabases:               true,
		HasSchemas:                 false,
		SwitchDBReconnects:         false,
		SupportsCancel:             true,
		SupportsViews:              true,
		SupportsMatViews:           false,
		SupportsRoutines:           true,
		SupportsTriggers:           true,
		SupportsSequences:          isMaria,
		SupportsSavepoint:          true,
		SupportsExplain:            true,
		DDLTransactional:           false,
		SupportsSingleStmtAlterAll: isMySQL8Plus,
	}
}

func parseMajorVersion(ver string) int {
	dot := strings.IndexByte(ver, '.')
	if dot <= 0 {
		return 0
	}
	n, err := strconv.Atoi(ver[:dot])
	if err != nil {
		return 0
	}
	return n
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

func (c *Conn) ClassifyError(err error, inTx bool) *dto.AppError {
	return classifyMySQLError(err, inTx)
}

// Query executes a row-returning statement using the connection-lifetime context so that
// graceful cancel goes via bypass KILL QUERY without closing the TCP socket (preserving tx & temp tables).
func (c *Conn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.ResetWireTracker()
	rows, err := c.conn.QueryContext(c.connCtx, stmt.SQL, stmt.Args...)
	if err != nil {
		return nil, err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		_ = rows.Close()
		return nil, err
	}
	cols := make([]dto.ColumnMeta, len(colTypes))
	for i, ct := range colTypes {
		nullable, _ := ct.Nullable()
		dbType := strings.ToUpper(ct.DatabaseTypeName())
		cols[i] = dto.ColumnMeta{
			Name:         ct.Name(),
			DatabaseType: dbType,
			Kind:         classifyMySQLColumnKind(dbType),
			Nullable:     nullable,
		}
	}
	return &mysqlRowStream{
		owner:    c,
		rows:     rows,
		columns:  cols,
		colTypes: colTypes,
	}, nil
}

// Exec executes a non-row-returning statement using the connection-lifetime context.
func (c *Conn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.ResetWireTracker()
	res, err := c.conn.ExecContext(c.connCtx, stmt.SQL, stmt.Args...)
	if err != nil {
		return driver.ExecFact{}, err
	}
	aff, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	c.probeStateChangeWatchIfNeeded()
	return driver.ExecFact{AffectedRows: aff, LastInsertID: lastID}, nil
}

// ExecWithContext executes a statement bound directly to ctx so dedicated OperationLease operations
// abort promptly when the connection disconnects, without altering Track B SQL editor cancel behavior.
func (c *Conn) ExecWithContext(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if err := ctx.Err(); err != nil {
		return driver.ExecFact{}, err
	}
	c.ResetWireTracker()
	res, err := c.conn.ExecContext(ctx, stmt.SQL, stmt.Args...)
	if err != nil {
		return driver.ExecFact{}, err
	}
	aff, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	if ctx.Err() == nil {
		c.probeStateChangeWatchIfNeeded()
	}
	return driver.ExecFact{AffectedRows: aff, LastInsertID: lastID}, nil
}

// probeStateChangeWatchIfNeeded echoes @@session_track_state_change into a protocol SYSVAR packet
// only right after a SET/EXECUTE re-adds session_track_state_change to session_track_system_variables
// following an observability gap. It does not mutate any variable and preserves ROW_COUNT() (=0),
// LAST_INSERT_ID(), FOUND_ROWS(), and MariaDB warnings relative to the preceding SET statement.
func (c *Conn) probeStateChangeWatchIfNeeded() {
	if c.sessionTrack == nil || !c.sessionTrack.ConsumeNeedsStateChangeEcho() {
		return
	}
	if c.conn == nil || c.connCtx == nil {
		return
	}
	echoCtx, cancel := context.WithTimeout(c.connCtx, 3*time.Second)
	defer cancel()
	_, _ = c.conn.ExecContext(echoCtx, "SET SESSION session_track_state_change = @@session_track_state_change")
}

// CheckTableRows implements optional driver.TableRowChecker in a READ ONLY transaction at READ COMMITTED, so each
// statement sees what other sessions committed. It reads the name's kind from information_schema and stops at a
// view or any other object that is not a table. Otherwise it binds the name with SELECT 1 FROM db.t LIMIT 0, which
// opens the object and returns no row, and whose metadata lock lasts until the transaction ends, so nobody can
// drop, rename or replace what the name refers to meanwhile. Under that lock it reads the kind again, and only when
// the catalog lists the name as a table does it read SELECT 1 FROM db.t LIMIT 1 from that same object.
// information_schema lists only what the account may access: a name it does not list, which the server then
// refuses to open for lack of privilege, cannot be confirmed to be a table, and nothing under it is read. Every
// statement is bound to ctx.
func (c *Conn) CheckTableRows(ctx context.Context, db, _, table string) (driver.TableRowCheck, error) {
	if err := ctx.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	if db == "" {
		c.mu.Lock()
		db = c.currentDB
		c.mu.Unlock()
	}
	if db == "" {
		return driver.TableRowCheck{}, errors.New("no database to check the table in")
	}
	exec := func(sql string) error {
		c.ResetWireTracker()
		_, err := c.conn.ExecContext(ctx, sql)
		return err
	}
	var check driver.TableRowCheck
	err := exec("SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	if err == nil {
		err = exec("START TRANSACTION READ ONLY")
	}
	if err == nil {
		check, err = c.checkTableRowsInTx(ctx, db, table)
	}
	if rbErr := c.rollbackCheck(); rbErr != nil {
		return driver.TableRowCheck{}, &driver.TableRowCheckError{Err: err, RollbackErr: rbErr}
	}
	return check, err
}

func (c *Conn) checkTableRowsInTx(ctx context.Context, db, table string) (driver.TableRowCheck, error) {
	target := QuoteIdent(db) + "." + QuoteIdent(table)
	kind, listed, err := c.readTableType(ctx, db, table)
	if err != nil {
		return driver.TableRowCheck{}, err
	}
	if listed && !isMySQLTableType(kind) {
		return driver.TableRowCheck{Finding: driver.TableOtherKind, Kind: mysqlTableTypeKind(kind)}, nil
	}
	// Bind the name. A name the catalog does not list is bound too: the server then tells a missing table (1146)
	// from one the account may not access (1142), and a name created meanwhile is checked like any other.
	if _, err := c.readFirstRow(ctx, "SELECT 1 FROM "+target+" LIMIT 0"); err != nil {
		var me *mysqldriver.MySQLError
		if errors.As(err, &me) {
			switch {
			case me.Number == 1146:
				return driver.TableRowCheck{Finding: driver.TableMissing, Err: err}, nil
			case (me.Number == 1142 || me.Number == 1143) && !listed:
				return driver.TableRowCheck{Finding: driver.TableKindUnconfirmed}, nil
			case me.Number == 1142 || me.Number == 1143:
				return driver.TableRowCheck{Finding: driver.TableNoPrivilege, Err: err}, nil
			}
		}
		return driver.TableRowCheck{}, err
	}
	// Under the metadata lock the name keeps referring to the object just opened.
	kind, listed, err = c.readTableType(ctx, db, table)
	switch {
	case err != nil:
		return driver.TableRowCheck{}, err
	case !listed:
		return driver.TableRowCheck{Finding: driver.TableKindUnconfirmed}, nil
	case !isMySQLTableType(kind):
		return driver.TableRowCheck{Finding: driver.TableOtherKind, Kind: mysqlTableTypeKind(kind)}, nil
	}
	hasRow, err := c.readFirstRow(ctx, "SELECT 1 FROM "+target+" LIMIT 1")
	if err != nil {
		var me *mysqldriver.MySQLError
		if errors.As(err, &me) && (me.Number == 1142 || me.Number == 1143) {
			return driver.TableRowCheck{Finding: driver.TableNoPrivilege, Err: err}, nil
		}
		return driver.TableRowCheck{}, err
	}
	if hasRow {
		return driver.TableRowCheck{Finding: driver.TableHasRows}, nil
	}
	return driver.TableRowCheck{Finding: driver.TableNoRows}, nil
}

// isMySQLTableType reports whether information_schema.TABLES.TABLE_TYPE is a table: a base table, or a MariaDB
// system-versioned table, which reads like one.
func isMySQLTableType(tableType string) bool {
	return tableType == "BASE TABLE" || tableType == "SYSTEM VERSIONED"
}

// readTableType reads information_schema.TABLES.TABLE_TYPE of db.table.
func (c *Conn) readTableType(ctx context.Context, db, table string) (string, bool, error) {
	c.ResetWireTracker()
	var kind string
	err := c.conn.QueryRowContext(ctx,
		"SELECT TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", db, table).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return kind, err == nil, err
}

// readFirstRow runs a statement that returns at most one constant row and reports whether it returned one.
func (c *Conn) readFirstRow(ctx context.Context, query string) (bool, error) {
	c.ResetWireTracker()
	rows, err := c.conn.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	hasRow := rows.Next()
	if err := rows.Close(); err != nil {
		return false, err
	}
	return hasRow, rows.Err()
}

// mysqlTableTypeKind maps information_schema.TABLES.TABLE_TYPE to the object kinds cleanup handles.
func mysqlTableTypeKind(tableType string) dto.ObjectKind {
	switch tableType {
	case "BASE TABLE", "SYSTEM VERSIONED":
		return dto.ObjectTable
	case "VIEW":
		return dto.ObjectView
	case "SEQUENCE":
		return dto.ObjectSequence
	default:
		return ""
	}
}

// CheckCatalogObjects implements optional driver.CatalogObjectChecker by looking up each requested name in
// information_schema.TABLES on the current connection, honoring MySQL / MariaDB visibility and native collation.
// On a mid-batch error, completed results remain in Checked and FailedIndex points to the stopped target.
func (c *Conn) CheckCatalogObjects(ctx context.Context, db, _ string, names []string) driver.CatalogObjectBatchResult {
	if err := ctx.Err(); err != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
	}
	if db == "" {
		return driver.CatalogObjectBatchResult{
			FailedIndex: -1,
			Err:         dto.NewAppError(dto.ErrInvalidArgument, "缺少目标数据库名", ""),
		}
	}
	out := make(map[string]driver.CatalogObjectCheck, len(names))
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: i, Err: err}
		}
		kind, listed, err := c.readTableType(ctx, db, name)
		if err != nil {
			return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: i, Err: err}
		}
		if !listed {
			out[name] = driver.CatalogObjectCheck{Finding: driver.CatalogObjectNotFound}
			continue
		}
		out[name] = driver.CatalogObjectCheck{
			Finding: driver.CatalogObjectVisible,
			Kind:    mysqlTableTypeKind(kind),
		}
	}
	return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: -1}
}

// rollbackCheck ends the transaction of a table check. A connection that is already gone needs no ROLLBACK: the
// server ends the transaction together with the session.
func (c *Conn) rollbackCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.ResetWireTracker()
	_, err := c.conn.ExecContext(ctx, "ROLLBACK")
	if err == nil || errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, mysqldriver.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) {
		return nil
	}
	return err
}

// CancelInFlight sends KILL QUERY <serverConnID> on the separate bypass control connection.
// Because KILL QUERY is synchronous on the control connection, once MySQL returns OK,
// the server has already processed the kill signal — so it cannot arrive late to kill a subsequent queued query.
func (c *Conn) CancelInFlight(ctx context.Context, controlConn driver.Conn) (bool, error) {
	c.mu.Lock()
	id := c.serverConnID
	c.mu.Unlock()
	if id == 0 {
		return false, errors.New("mysql server connection id unavailable")
	}
	ctrl, ok := controlConn.(*Conn)
	if !ok || ctrl == nil {
		return false, errors.New("mysql bypass control connection unavailable")
	}
	killSQL := fmt.Sprintf("KILL QUERY %d", id)
	_, err := ctrl.conn.ExecContext(ctx, killSQL)
	if err != nil {
		var me *mysqldriver.MySQLError
		if errors.As(err, &me) && me.Number == 1094 {
			// Error 1094: Unknown thread id — original connection already closed on server.
			return false, err
		}
		return false, err
	}
	return true, nil
}

// AbortInFlight implements driver.InFlightAborter, providing a thread-safe fallback to unblock
// an in-flight network read/write when bypass KILL QUERY fails or times out.
// Never closes the connection across goroutines; the owning task goroutine remains solely
// responsible for calling Close() / OperationLease.Release().
func (c *Conn) AbortInFlight() {
	c.mu.Lock()
	cancel := c.connCancel
	tracked := c.tracked
	st := c.sessionTrack
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if tracked != nil {
		_ = tracked.SetDeadline(time.Unix(1, 0))
	} else if st != nil {
		_ = st.SetDeadline(time.Unix(1, 0))
	}
}

// InspectTxState implements driver.TxStateInspector, returning the authoritative live transaction
// state on this physical MySQL / MariaDB connection.
// On the hot path (after any OK/EOF packet), it reads SERVER_STATUS_IN_TRANS directly from
// sessionTrackConn with zero SQL queries. After an ERR packet (which carries no status_flags),
// it probes live server state via SELECT @@in_transaction (MariaDB) or DO 0 + protocol status_flags
// (MySQL, since @@in_transaction does not exist on MySQL 8.4).
func (c *Conn) InspectTxState(ctx context.Context) (driver.ConnTxState, error) {
	c.mu.Lock()
	closed := c.closed
	conn := c.conn
	st := c.sessionTrack
	isMaria := c.detectedType == dto.EngineMariaDB
	c.mu.Unlock()

	if closed || conn == nil {
		return driver.ConnTxUnknown, dto.NewAppError(dto.ErrSessionLost, "MySQL 连接已关闭", "")
	}
	if st != nil {
		if inTrans, known := st.ProtocolTxState(); known {
			if inTrans {
				return driver.ConnTxInTx, nil
			}
			return driver.ConnTxIdle, nil
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if isMaria {
		var inTx int
		if err := conn.QueryRowContext(ctx, "SELECT @@in_transaction").Scan(&inTx); err != nil {
			return driver.ConnTxUnknown, classifyMySQLError(err, false)
		}
		if inTx != 0 {
			return driver.ConnTxInTx, nil
		}
		return driver.ConnTxIdle, nil
	}
	if st != nil && !st.IsDesynced() {
		if _, err := conn.ExecContext(ctx, "DO 0"); err != nil {
			return driver.ConnTxUnknown, classifyMySQLError(err, false)
		}
		if inTrans, known := st.ProtocolTxState(); known {
			if inTrans {
				return driver.ConnTxInTx, nil
			}
			return driver.ConnTxIdle, nil
		}
	}
	// Fallback when protocol tracking is unavailable or desynced on MySQL.
	var activeCount int
	err := conn.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM performance_schema.events_transactions_current
		WHERE THREAD_ID = PS_CURRENT_THREAD_ID() AND STATE = 'ACTIVE'`).Scan(&activeCount)
	if err != nil {
		appErr := classifyMySQLError(err, false)
		if appErr != nil && (appErr.Code == dto.ErrSessionLost || appErr.Code == dto.ErrConnectionFailed || appErr.Code == dto.ErrStatementCanceled) {
			return driver.ConnTxUnknown, appErr
		}
		return driver.ConnTxUnknown, nil
	}
	if activeCount > 0 {
		return driver.ConnTxInTx, nil
	}
	// activeCount == 0 in performance_schema does not prove ConnTxIdle if transaction
	// instrumentation or consumers are disabled; fail safe with ConnTxUnknown.
	return driver.ConnTxUnknown, nil
}

// ProtocolDatabaseState implements optional driver.ProtocolDatabaseTracker by returning the
// active database observed from MySQL/MariaDB CLIENT_SESSION_TRACK OK/EOF packets (zero SQL queries).
func (c *Conn) ProtocolDatabaseState() driver.ProtocolDatabaseState {
	if c.sessionTrack == nil {
		return driver.ProtocolDatabaseState{}
	}
	st := c.sessionTrack.State()
	if st.Trusted && st.Known {
		c.mu.Lock()
		c.currentDB = st.Database
		c.mu.Unlock()
	}
	return st
}

// NeedsControlTrackingVerify implements optional driver.ProtocolTrackingVerifier.
// Returns true only when a CALL / EXECUTE emitted a session state change without an explicit
// disabling SYSVAR so a separate bypass control connection can verify live tracking variables
// without touching ROW_COUNT(), LAST_INSERT_ID(), or warnings on the user's connection.
func (c *Conn) NeedsControlTrackingVerify() bool {
	if c.sessionTrack == nil {
		return false
	}
	return c.sessionTrack.NeedsControlVerify()
}

type mysqlControlIdentity struct {
	serverUUID   string
	connID       uint64
	threadID     uint64
	sessionNonce string
}

type controlVerifyRow struct {
	ServerUUID    string
	ProcesslistID uint64
	ThreadID      uint64
	ProcesslistDB sql.NullString
	SessionNonce  string
	VarName       string
	VarValue      string
}

type controlVerifyObservation struct {
	liveDB             string
	stateChangeVarOn   bool
	stateChangeWatched bool
	sqlMode            string
	sqlModeTracked     bool
}

func queryControlVerifyRows(ctx context.Context, ctrl *Conn, id mysqlControlIdentity) ([]controlVerifyRow, error) {
	if ctrl == nil || ctrl.conn == nil {
		return nil, errors.New("mysql bypass control connection unavailable")
	}
	rows, err := ctrl.conn.QueryContext(ctx, `
		SELECT
			@@server_uuid,
			t.PROCESSLIST_ID,
			t.THREAD_ID,
			t.PROCESSLIST_DB,
			a.ATTR_VALUE,
			v.VARIABLE_NAME,
			v.VARIABLE_VALUE
		FROM performance_schema.threads t
		JOIN performance_schema.session_account_connect_attrs a
		  ON a.PROCESSLIST_ID = t.PROCESSLIST_ID
		 AND a.ATTR_NAME = 'hesper_sid'
		JOIN performance_schema.variables_by_thread v
		  ON v.THREAD_ID = t.THREAD_ID
		WHERE t.PROCESSLIST_ID = ?
		  AND t.THREAD_ID = ?
		  AND a.ATTR_VALUE = ?
		  AND v.VARIABLE_NAME IN ('session_track_schema', 'session_track_system_variables', 'session_track_state_change', 'sql_mode')`,
		id.connID, id.threadID, id.sessionNonce,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]controlVerifyRow, 0, 4)
	for rows.Next() {
		var r controlVerifyRow
		var srvUUID sql.NullString
		var nonce sql.NullString
		if serr := rows.Scan(&srvUUID, &r.ProcesslistID, &r.ThreadID, &r.ProcesslistDB, &nonce, &r.VarName, &r.VarValue); serr != nil {
			return nil, serr
		}
		if srvUUID.Valid {
			r.ServerUUID = srvUUID.String
		}
		if nonce.Valid {
			r.SessionNonce = nonce.String
		}
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}
	return out, nil
}

// verifyControlObservation validates a single-query control-connection snapshot against the user
// connection's immutable physical instance and session identity. It explicitly distinguishes a
// missing thread (0 rows -> fail closed) from an existing thread with PROCESSLIST_DB IS NULL
// (valid observation with liveDB == ""), rejects mismatched server UUIDs / thread IDs / session
// nonces or contradictory rows, and returns the verified live DB plus guarded variable flags.
func verifyControlObservation(expected mysqlControlIdentity, rows []controlVerifyRow) (controlVerifyObservation, bool) {
	if expected.serverUUID == "" || expected.connID == 0 || expected.threadID == 0 || expected.sessionNonce == "" {
		return controlVerifyObservation{}, false
	}
	if len(rows) == 0 {
		return controlVerifyObservation{}, false
	}

	var (
		hasDB   bool
		dbValid bool
		dbVal   string
	)
	vars := make(map[string]string, 4)
	for _, r := range rows {
		gotUUID := strings.TrimSpace(r.ServerUUID)
		if gotUUID == "" || !strings.EqualFold(gotUUID, expected.serverUUID) {
			return controlVerifyObservation{}, false
		}
		if r.ProcesslistID != expected.connID || r.ThreadID == 0 || r.ThreadID != expected.threadID {
			return controlVerifyObservation{}, false
		}
		if r.SessionNonce == "" || r.SessionNonce != expected.sessionNonce {
			return controlVerifyObservation{}, false
		}
		if !hasDB {
			hasDB = true
			dbValid = r.ProcesslistDB.Valid
			dbVal = r.ProcesslistDB.String
		} else if r.ProcesslistDB.Valid != dbValid || (dbValid && r.ProcesslistDB.String != dbVal) {
			// Contradictory PROCESSLIST_DB values within one observation snapshot.
			return controlVerifyObservation{}, false
		}
		k := strings.ToLower(strings.TrimSpace(r.VarName))
		if k == "" {
			return controlVerifyObservation{}, false
		}
		if prev, exists := vars[k]; exists && prev != r.VarValue {
			// Contradictory variable values within one observation snapshot.
			return controlVerifyObservation{}, false
		}
		vars[k] = r.VarValue
	}

	trackSchema, hasSchema := vars["session_track_schema"]
	trackSysVars, hasSysVars := vars["session_track_system_variables"]
	if !hasSchema || !hasSysVars || !isMySQLBoolOn(trackSchema) || !sysVarListTracksSchemaGuard(trackSysVars) {
		return controlVerifyObservation{}, false
	}
	stateChangeVal, hasStateChange := vars["session_track_state_change"]
	stateChangeVarOn := hasStateChange && isMySQLBoolOn(stateChangeVal)
	stateChangeWatched := sysVarListContains(trackSysVars, "session_track_state_change")
	sqlMode, hasSQLMode := vars["sql_mode"]
	sqlModeTracked := hasSQLMode && sysVarListContains(trackSysVars, "sql_mode")

	liveDB := ""
	if dbValid {
		liveDB = dbVal
	}
	return controlVerifyObservation{
		liveDB:             liveDB,
		stateChangeVarOn:   stateChangeVarOn,
		stateChangeWatched: stateChangeWatched,
		sqlMode:            sqlMode,
		sqlModeTracked:     sqlModeTracked,
	}, true
}

// VerifyTrackingViaControl implements optional driver.ProtocolTrackingVerifier by querying
// performance_schema.threads, session_account_connect_attrs, and variables_by_thread on an
// independent bypass control connection, binding the observation to this connection's @@server_uuid,
// PROCESSLIST_ID, PS_CURRENT_THREAD_ID(), and cryptographic hesper_sid connect attribute, while
// reading the target thread's live PROCESSLIST_DB in the same snapshot. If instance/session identity
// cannot be confirmed, the thread is missing, evidence is contradictory, or privileges/engine cannot
// supply independent proof, fails closed with Trusted=false.
func (c *Conn) VerifyTrackingViaControl(ctx context.Context, controlConn driver.Conn) (bool, error) {
	if c.sessionTrack == nil {
		return false, errors.New("mysql session tracker unavailable")
	}
	c.mu.Lock()
	id := mysqlControlIdentity{
		serverUUID:   c.serverUUID,
		connID:       c.serverConnID,
		threadID:     c.serverThreadID,
		sessionNonce: c.sessionNonce,
	}
	queryFn := c.controlVerifyQuery
	c.mu.Unlock()
	if id.serverUUID == "" || id.connID == 0 || id.threadID == 0 || id.sessionNonce == "" {
		c.sessionTrack.ClearNeedsControlVerify()
		return false, errors.New("mysql physical session identity unavailable")
	}
	ctrl, ok := controlConn.(*Conn)
	if !ok || ctrl == nil {
		c.sessionTrack.ClearNeedsControlVerify()
		return false, errors.New("mysql bypass control connection unavailable")
	}
	if queryFn == nil {
		queryFn = queryControlVerifyRows
	}
	rows, err := queryFn(ctx, ctrl, id)
	if err != nil {
		c.sessionTrack.ClearNeedsControlVerify()
		return false, err
	}
	obs, valid := verifyControlObservation(id, rows)
	if !valid {
		c.sessionTrack.ClearNeedsControlVerify()
		return false, nil
	}
	if !c.sessionTrack.ConfirmControlVerifiedTracking(obs.liveDB, obs.stateChangeVarOn, obs.stateChangeWatched, obs.sqlMode, obs.sqlModeTracked) {
		return false, nil
	}
	c.mu.Lock()
	c.currentDB = obs.liveDB
	c.mu.Unlock()
	return true, nil
}

// SwitchDatabase switches the active database in-place via USE `db` and confirms the resulting DB
// from the USE OK packet's SESSION_TRACK_SCHEMA payload (falling back to DATABASE() + explicit
// protocol-tracking re-enable only when protocol session tracking did not confirm the switch,
// wrapping verification or re-enable errors with ErrDatabaseSwitchUnverified).
func (c *Conn) SwitchDatabase(ctx context.Context, db string) error {
	if db == "" {
		return nil
	}
	var beforeSeq uint64
	if c.sessionTrack != nil {
		beforeSeq = c.sessionTrack.State().Seq
	}
	c.ResetWireTracker()
	if _, err := c.conn.ExecContext(ctx, "USE "+QuoteIdent(db)); err != nil {
		return classifyMySQLError(err, false)
	}
	if c.sessionTrack != nil {
		st := c.sessionTrack.State()
		if st.Trusted && st.Known && st.Seq != beforeSeq {
			c.mu.Lock()
			c.currentDB = st.Database
			c.mu.Unlock()
			return nil
		}
	}
	liveDB, err := c.CurrentDatabaseLive(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", driver.ErrDatabaseSwitchUnverified, err)
	}
	c.mu.Lock()
	c.currentDB = liveDB
	c.mu.Unlock()
	if err := enableSessionTrackOnConn(ctx, c.conn, c.sessionTrack, liveDB); err != nil {
		return fmt.Errorf("%w: %w", driver.ErrDatabaseSwitchUnverified, err)
	}
	return nil
}

func enableSessionTrackOnConn(ctx context.Context, conn *sql.Conn, st *sessionTrackConn, knownDB string) error {
	if st == nil || !st.SessionTrackNegotiated() {
		return errors.New("protocol CLIENT_SESSION_TRACK not negotiated")
	}
	if _, err := conn.ExecContext(ctx,
		"SET SESSION session_track_schema = ON, "+
			"SESSION session_track_state_change = ON, "+
			"SESSION session_track_system_variables = 'session_track_schema,session_track_state_change,session_track_system_variables,sql_mode'",
	); err != nil {
		return fmt.Errorf("enable session_track variables: %w", err)
	}
	var trackSchema, trackStateChange, trackSysVars, sqlMode string
	if qerr := conn.QueryRowContext(ctx,
		"SELECT @@session_track_schema, @@session_track_state_change, @@session_track_system_variables, @@sql_mode",
	).Scan(&trackSchema, &trackStateChange, &trackSysVars, &sqlMode); qerr != nil {
		return fmt.Errorf("verify session_track variables: %w", qerr)
	}
	if !isMySQLBoolOn(trackSchema) || !sysVarListTracksSchemaGuard(trackSysVars) {
		return fmt.Errorf("session_track variables inactive after enable (schema=%q sysvars=%q)", trackSchema, trackSysVars)
	}
	stateChangeVarOn := isMySQLBoolOn(trackStateChange)
	stateChangeWatched := sysVarListContains(trackSysVars, "session_track_state_change")
	sqlModeTracked := sysVarListContains(trackSysVars, "sql_mode")
	if !st.markTrackingActiveDetail(knownDB, stateChangeVarOn, stateChangeWatched, sqlMode, sqlModeTracked) {
		return errors.New("protocol session_track stream desynced or unavailable")
	}
	return nil
}

// CurrentDatabaseLive implements optional driver.LiveDatabaseInspector by querying
// SELECT DATABASE() directly on this physical connection and syncing c.currentDB.
func (c *Conn) CurrentDatabaseLive(ctx context.Context) (string, error) {
	var curDB sql.NullString
	if err := c.conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&curDB); err != nil {
		return "", classifyMySQLError(err, false)
	}
	c.mu.Lock()
	c.currentDB = curDB.String
	c.mu.Unlock()
	return curDB.String, nil
}

// --- MetaInspector implementation ---

func (c *Conn) ListDatabases(ctx context.Context) ([]dto.DatabaseInfo, error) {
	rows, err := c.conn.QueryContext(ctx, `
		SELECT SCHEMA_NAME, DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME
		FROM information_schema.SCHEMATA
		ORDER BY SCHEMA_NAME`)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer rows.Close()

	sysDBs := map[string]bool{
		"information_schema": true,
		"mysql":              true,
		"performance_schema": true,
		"sys":                true,
	}
	var out []dto.DatabaseInfo
	for rows.Next() {
		var name, charset, collation string
		if err := rows.Scan(&name, &charset, &collation); err != nil {
			return nil, err
		}
		out = append(out, dto.DatabaseInfo{
			Name:      name,
			Charset:   charset,
			Collation: collation,
			IsSystem:  sysDBs[strings.ToLower(name)],
		})
	}
	return out, rows.Err()
}

func (c *Conn) ListSchemas(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (c *Conn) ListTables(ctx context.Context, db, _ string) ([]dto.TableSummary, error) {
	rows, err := c.conn.QueryContext(ctx, `
		SELECT TABLE_NAME, COALESCE(ENGINE, ''), COALESCE(TABLE_ROWS, 0), COALESCE(TABLE_COMMENT, '')
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY TABLE_NAME`, db)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer rows.Close()

	var out []dto.TableSummary
	for rows.Next() {
		var t dto.TableSummary
		t.Database = db
		if err := rows.Scan(&t.Name, &t.Engine, &t.EstimatedRows, &t.Comment); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (c *Conn) ListViews(ctx context.Context, db, _ string) ([]dto.ObjectSummary, error) {
	rows, err := c.conn.QueryContext(ctx, `
		SELECT TABLE_NAME
		FROM information_schema.VIEWS
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME`, db)
	if err != nil {
		return nil, classifyMySQLError(err, false)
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

// ListSequences implements driver.SequenceInspector for MariaDB (where sequences are TABLE_TYPE = 'SEQUENCE').
// MySQL does not support native sequences and returns nil cleanly.
func (c *Conn) ListSequences(ctx context.Context, db, _ string) ([]dto.ObjectSummary, error) {
	if c.detectedType != dto.EngineMariaDB {
		return nil, nil
	}
	rows, err := c.conn.QueryContext(ctx, `
		SELECT TABLE_NAME, COALESCE(TABLE_COMMENT, '')
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'SEQUENCE'
		ORDER BY TABLE_NAME`, db)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer rows.Close()

	var out []dto.ObjectSummary
	for rows.Next() {
		var name, comment string
		if err := rows.Scan(&name, &comment); err != nil {
			return nil, err
		}
		out = append(out, dto.ObjectSummary{
			Database: db,
			Name:     name,
			Kind:     "sequence",
			Comment:  comment,
		})
	}
	return out, rows.Err()
}

func (c *Conn) GetTableDetail(ctx context.Context, db, _, table string) (*dto.TableDetail, error) {
	ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{
		Database: db,
		Table:    table,
	}, c.readOnly)
	if err != nil {
		return nil, err
	}

	var comment string
	if err := c.conn.QueryRowContext(ctx, `
		SELECT COALESCE(TABLE_COMMENT, '')
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, ws.Database, table).Scan(&comment); err != nil {
		return nil, classifyMySQLError(err, false)
	}

	cols := make([]dto.ColumnDetail, len(ws.Columns))
	for i, wc := range ws.Columns {
		cols[i] = wc.Detail
	}
	detail := &dto.TableDetail{
		Database:    ws.Database,
		Name:        table,
		Engine:      ws.StorageEngine,
		Comment:     comment,
		Columns:     cols,
		Editability: ws.Editability,
	}

	// Indexes (use sql.NullString for COLUMN_NAME to avoid scan failure on MySQL 8.0+ functional indexes)
	idxRows, err := c.conn.QueryContext(ctx, `
		SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE, COALESCE(INDEX_TYPE, '')
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY INDEX_NAME, SEQ_IN_INDEX`, ws.Database, table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer idxRows.Close()

	idxMap := map[string]*dto.IndexDetail{}
	var idxOrder []string
	for idxRows.Next() {
		var name, idxType string
		var colName sql.NullString
		var nonUnique int
		if err := idxRows.Scan(&name, &colName, &nonUnique, &idxType); err != nil {
			return nil, err
		}
		idx, exists := idxMap[name]
		if !exists {
			idx = &dto.IndexDetail{
				Name:      name,
				Unique:    nonUnique == 0,
				Primary:   strings.EqualFold(name, "PRIMARY"),
				IndexType: idxType,
			}
			idxMap[name] = idx
			idxOrder = append(idxOrder, name)
		}
		if colName.Valid && colName.String != "" {
			idx.Columns = append(idx.Columns, colName.String)
		} else {
			idx.Columns = append(idx.Columns, "(expression)")
		}
	}
	if err := idxRows.Err(); err != nil {
		return nil, classifyMySQLError(err, false)
	}
	for _, name := range idxOrder {
		detail.Indexes = append(detail.Indexes, *idxMap[name])
	}
	return detail, nil
}

func (c *Conn) GetTableDDL(ctx context.Context, db, _, table string) (string, error) {
	q := fmt.Sprintf("SHOW CREATE TABLE %s.%s", QuoteIdent(db), QuoteIdent(table))
	rows, err := c.conn.QueryContext(ctx, q)
	if err != nil {
		return "", classifyMySQLError(err, false)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return "", classifyMySQLError(err, false)
	}
	if len(cols) < 2 {
		return "", dto.NewAppError(dto.ErrInternal, "SHOW CREATE TABLE 返回列数不足", "")
	}
	if !rows.Next() {
		if rerr := rows.Err(); rerr != nil {
			return "", classifyMySQLError(rerr, false)
		}
		return "", dto.NewAppError(dto.ErrNotFound, "对象不存在或无法获取 DDL", table)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", classifyMySQLError(err, false)
	}
	if err := rows.Close(); err != nil {
		return "", classifyMySQLError(err, false)
	}
	return vals[1].String, nil
}

// InspectTableEditability computes 3-dimension editability (CanWrite, RowIdentity, BatchTransactional)
// using fail-closed InspectWriteSchema.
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
	rows, err := c.conn.QueryContext(ctx, `
		SELECT TABLE_NAME, COLUMN_NAME
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, db)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer rows.Close()

	cat := &dto.CompletionCatalog{
		Database: db,
		Tables:   make(map[string][]string),
	}
	for rows.Next() {
		var t, col string
		if err := rows.Scan(&t, &col); err != nil {
			return nil, err
		}
		cat.Tables[t] = append(cat.Tables[t], col)
	}
	return cat, rows.Err()
}

// --- TableBrowser (live table pagination, completely separate from Execute-Once SQL snapshots) ---

func (c *Conn) BrowseTable(ctx context.Context, req dto.BrowseTableRequest, edit dto.TableEditability) (*dto.BrowseTableResponse, error) {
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

	// Validate columns for safe ORDER BY and primary key marking.
	validCols := map[string]bool{}
	pkSet := map[string]bool{}
	for _, k := range edit.KeyColumns {
		pkSet[k] = true
	}
	colRows, err := c.conn.QueryContext(ctx, `
		SELECT COLUMN_NAME FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, req.Database, req.Table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	for colRows.Next() {
		var cn string
		if colRows.Scan(&cn) == nil {
			validCols[cn] = true
		}
	}
	_ = colRows.Close()

	var orderParts []string
	var orderCols []string
	seenOrder := map[string]bool{}
	if req.SortColumn != "" && validCols[req.SortColumn] {
		dir := "ASC"
		if strings.EqualFold(req.SortDir, "desc") {
			dir = "DESC"
		}
		orderParts = append(orderParts, QuoteIdent(req.SortColumn)+" "+dir)
		orderCols = append(orderCols, req.SortColumn)
		seenOrder[req.SortColumn] = true
	}
	for _, k := range edit.KeyColumns {
		if validCols[k] && !seenOrder[k] {
			orderParts = append(orderParts, QuoteIdent(k)+" ASC")
			orderCols = append(orderCols, k)
			seenOrder[k] = true
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "SELECT * FROM %s.%s", QuoteIdent(req.Database), QuoteIdent(req.Table))
	if filter := strings.TrimSpace(req.FilterWhere); filter != "" {
		fmt.Fprintf(&b, " WHERE (%s)", filter)
	}
	if len(orderParts) > 0 {
		fmt.Fprintf(&b, " ORDER BY %s", strings.Join(orderParts, ", "))
	}
	offset := int64(page-1) * int64(pageSize)
	fmt.Fprintf(&b, " LIMIT %d OFFSET %d", pageSize+1, offset)
	querySQL := b.String()

	start := time.Now()
	rows, err := c.conn.QueryContext(ctx, querySQL)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer rows.Close()

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	cols := make([]dto.ColumnMeta, len(colTypes))
	for i, ct := range colTypes {
		nullable, _ := ct.Nullable()
		dbType := strings.ToUpper(ct.DatabaseTypeName())
		cols[i] = dto.ColumnMeta{
			Name:         ct.Name(),
			DatabaseType: dbType,
			Kind:         classifyMySQLColumnKind(dbType),
			Nullable:     nullable,
			IsPrimaryKey: pkSet[ct.Name()],
		}
	}

	stream := &mysqlRowStream{rows: rows, columns: cols, colTypes: colTypes}
	resultRows := make([][]dto.CellValue, 0, pageSize)
	hasMore := false
	for {
		row, ok, err := stream.Next(nil)
		if err != nil {
			_ = rows.Close()
			return nil, classifyMySQLError(err, false)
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
	// MUST close rows before issuing COUNT(*) on the same single physical *sql.Conn!
	_ = rows.Close()

	// Best-effort fast total count (exact when small or filtered).
	var totalRows int64
	totalKnown := false
	var countSQL strings.Builder
	fmt.Fprintf(&countSQL, "SELECT COUNT(*) FROM %s.%s", QuoteIdent(req.Database), QuoteIdent(req.Table))
	if filter := strings.TrimSpace(req.FilterWhere); filter != "" {
		fmt.Fprintf(&countSQL, " WHERE (%s)", filter)
	}
	if err := c.conn.QueryRowContext(ctx, countSQL.String()).Scan(&totalRows); err == nil {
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

// --- RowStream & Exact Type Fidelity Decoding ---

type mysqlRowStream struct {
	owner    *Conn
	rows     *sql.Rows
	columns  []dto.ColumnMeta
	colTypes []*sql.ColumnType
}

func (s *mysqlRowStream) Columns() []dto.ColumnMeta { return s.columns }

func (s *mysqlRowStream) Close() error {
	if s.rows == nil {
		return nil
	}
	err := s.rows.Close()
	if err == nil && s.owner != nil {
		s.owner.probeStateChangeWatchIfNeeded()
	}
	return err
}

func (s *mysqlRowStream) Next(registerBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	n := len(s.columns)
	rawVals := make([]sql.RawBytes, n)
	scanArgs := make([]any, n)
	for i := range rawVals {
		scanArgs[i] = &rawVals[i]
	}
	if err := s.rows.Scan(scanArgs...); err != nil {
		return nil, false, err
	}

	cells := make([]dto.CellValue, n)
	for i, raw := range rawVals {
		cells[i] = decodeMySQLCell(s.columns[i], raw, registerBlob)
	}
	return cells, true, nil
}

func decodeMySQLCell(col dto.ColumnMeta, raw sql.RawBytes, registerBlob driver.BlobRegistrar) dto.CellValue {
	// Strict NULL vs empty string ("") distinction:
	// In database/sql, scanning SQL NULL into sql.RawBytes sets raw == nil,
	// whereas scanning SQL '' sets raw != nil with len(raw) == 0.
	if raw == nil {
		return dto.CellValue{Kind: dto.KindNull}
	}

	switch col.Kind {
	case dto.KindBinary:
		previewN := len(raw)
		truncated := false
		if previewN > binPreviewLen {
			previewN = binPreviewLen
			truncated = true
		}
		var streamRef string
		if registerBlob != nil && len(raw) > 0 {
			streamRef = registerBlob("application/octet-stream", col.Name+".bin", raw)
		}
		return dto.CellValue{
			Kind:       dto.KindBinary,
			Text:       "0x" + strings.ToUpper(hex.EncodeToString(raw[:previewN])),
			Truncated:  truncated,
			ByteLength: int64(len(raw)),
			StreamRef:  streamRef,
		}
	case dto.KindBigInt, dto.KindDecimal, dto.KindInt, dto.KindFloat, dto.KindDateTime, dto.KindBool:
		// Always exact text representation straight from MySQL wire bytes (zero float64 / JS Number precision loss).
		return dto.CellValue{
			Kind: col.Kind,
			Text: string(raw),
		}
	case dto.KindJSON:
		if len(raw) > textTruncLimit {
			var streamRef string
			if registerBlob != nil {
				streamRef = registerBlob("application/json", col.Name+".json", raw)
			}
			return dto.CellValue{
				Kind:       dto.KindJSON,
				Text:       truncateUTF8(raw, textTruncLimit),
				Truncated:  true,
				ByteLength: int64(len(raw)),
				StreamRef:  streamRef,
			}
		}
		return dto.CellValue{
			Kind: dto.KindJSON,
			Text: string(raw),
		}
	default:
		if len(raw) > textTruncLimit {
			var streamRef string
			if registerBlob != nil {
				streamRef = registerBlob("text/plain; charset=utf-8", col.Name+".txt", raw)
			}
			return dto.CellValue{
				Kind:       dto.KindString,
				Text:       truncateUTF8(raw, textTruncLimit),
				Truncated:  true,
				ByteLength: int64(len(raw)),
				StreamRef:  streamRef,
			}
		}
		return dto.CellValue{
			Kind: dto.KindString,
			Text: string(raw),
		}
	}
}

func classifyMySQLColumnKind(dbType string) dto.ValueKind {
	t := strings.ToUpper(strings.TrimSpace(dbType))
	switch {
	case strings.Contains(t, "BIGINT"):
		return dto.KindBigInt
	case strings.Contains(t, "DECIMAL") || strings.Contains(t, "NUMERIC"):
		return dto.KindDecimal
	case strings.Contains(t, "FLOAT") || strings.Contains(t, "DOUBLE"):
		return dto.KindFloat
	case strings.Contains(t, "INT"):
		return dto.KindInt
	case strings.Contains(t, "JSON"):
		return dto.KindJSON
	case strings.Contains(t, "BLOB") || strings.Contains(t, "BINARY") || t == "BIT" || t == "GEOMETRY":
		return dto.KindBinary
	case strings.Contains(t, "DATE") || strings.Contains(t, "TIME") || t == "YEAR":
		return dto.KindDateTime
	default:
		return dto.KindString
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
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func classifyMySQLError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var appErr *dto.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1317, 1028, 1969, 3024:
			return &dto.AppError{
				Code:     dto.ErrStatementCanceled,
				Message:  "当前语句已取消，原会话保持存活",
				Detail:   me.Message,
				SQLState: string(me.SQLState[:]),
			}
		case 1045, 1044:
			return &dto.AppError{
				Code:     dto.ErrAuthFailed,
				Message:  "数据库认证或访问权限失败",
				Detail:   me.Message,
				SQLState: string(me.SQLState[:]),
			}
		case 1142, 1143, 1227, 1290, 1792:
			return &dto.AppError{
				Code:     dto.ErrReadOnlyDenied,
				Message:  "数据库拒绝写入操作 (只读权限或只读事务限制)",
				Detail:   me.Message,
				SQLState: string(me.SQLState[:]),
			}
		case 1053, 2006, 2013:
			return (&dto.AppError{
				Code:     dto.ErrSessionLost,
				Message:  fmt.Sprintf("数据库连接已断开 (%d): %s", me.Number, me.Message),
				Detail:   me.Message,
				SQLState: string(me.SQLState[:]),
			}).WithCause(err)
		case 1064:
			return (&dto.AppError{
				Code:     dto.ErrSQLSyntax,
				Message:  "SQL 语法错误",
				Detail:   me.Message,
				SQLState: string(me.SQLState[:]),
			}).WithCause(err)
		default:
			return (&dto.AppError{
				Code:     dto.ErrInternal,
				Message:  fmt.Sprintf("数据库错误 (%d): %s", me.Number, me.Message),
				Detail:   me.Message,
				SQLState: string(me.SQLState[:]),
			}).WithCause(err)
		}
	}
	lower := strings.ToLower(err.Error())
	if errors.Is(err, mysqldriver.ErrInvalidConn) || strings.Contains(lower, "bad connection") || strings.Contains(lower, "eof") || strings.Contains(lower, "connection reset") || strings.Contains(lower, "broken pipe") {
		return (&dto.AppError{
			Code:    dto.ErrSessionLost,
			Message: "数据库连接已断开，原会话已结束 (临时表与未提交事务已失效)",
			Detail:  err.Error(),
		}).WithCause(err)
	}
	return (&dto.AppError{
		Code:    dto.ErrConnectionFailed,
		Message: "数据库操作失败",
		Detail:  err.Error(),
	}).WithCause(err)
}

// --- Protocol-level CLIENT_SESSION_TRACK observer (zero synthetic SQL queries) ---

const (
	capLongPassword     uint32 = 1 << 0
	capProtocol41       uint32 = 1 << 9
	capSSL              uint32 = 1 << 11
	capTransactions     uint32 = 1 << 13
	capSecureConn       uint32 = 1 << 15
	capMultiResults     uint32 = 1 << 17
	capPluginAuth       uint32 = 1 << 19
	capConnectAttrs     uint32 = 1 << 20
	capPluginAuthLenEnc uint32 = 1 << 21
	capSessionTrack     uint32 = 1 << 23
	capDeprecateEOF     uint32 = 1 << 24

	// MariaDB extended capability flag (sent in bytes 32..35 when capLongPassword/MySQL flag bit 0 is clear).
	extCapCacheMetadata uint32 = 1 << 4

	statusInTrans             uint16 = 0x0001
	statusMoreResultsExists   uint16 = 0x0008
	statusDBDropped           uint16 = 0x0100
	statusInTransReadOnly     uint16 = 0x2000
	statusSessionStateChanged uint16 = 0x4000

	sessionTrackSysVars     byte = 0x00
	sessionTrackSchema      byte = 0x01
	sessionTrackStateChange byte = 0x02

	pktHeaderLen  = 4
	maxPacketSize = 0xffffff

	maxSQLPreparedEntries = 32768

	comQuit            byte = 0x01
	comInitDB          byte = 0x02
	comQuery           byte = 0x03
	comPing            byte = 0x0e
	comStmtPrepare     byte = 0x16
	comStmtExecute     byte = 0x17
	comStmtSendLong    byte = 0x18
	comStmtClose       byte = 0x19
	comStmtReset       byte = 0x1a
	comResetConnection byte = 0x1f
)

type preparedCmdFlags struct {
	isCallOrExec            bool
	touchesTrackSysVars     bool
	touchesTrackSchema      bool
	touchesTrackStateChange bool
}

type sqlPreparedEntry struct {
	flags             preparedCmdFlags
	staticBenignState bool
	order             uint64
}

type stPhase uint8

const (
	stPhaseHandshake stPhase = iota
	stPhaseAuth
	stPhaseCommands
)

type respParseState uint8

const (
	respIdle respParseState = iota
	respSingleOK
	respQueryHeader
	respSkipCols
	respColsEOF
	respSkipRows
	respPrepareHeader
	respPrepareParams
	respPrepareParamsEOF
	respPrepareCols
	respPrepareColsEOF
	respDesynced
)

// sessionTrackConn wraps the MySQL / MariaDB TCP connection beneath go-sql-driver/mysql to:
//  1. Negotiate CLIENT_SESSION_TRACK during HandshakeResponse41 (handling optional TLS upgrade itself
//     so session-state packets remain observable over both plaintext and TLS/mTLS connections).
//  2. Observe every server OK and EOF-OK packet in O(1) memory during the command phase, recording
//     authoritative SESSION_TRACK_SCHEMA updates and session_track_* sysvar changes without ever
//     injecting synthetic SQL queries that would disturb ROW_COUNT(), LAST_INSERT_ID(), or warnings.
type sessionTrackConn struct {
	rawConn       net.Conn
	wireConn      net.Conn
	tlsCfg        *tls.Config
	allowFallback bool
	password      string

	// Handshake / auth phase state (only touched sequentially before Open returns).
	phase                  stPhase
	serverCaps             uint32
	serverExtCaps          uint32
	serverIsMariaDB        bool
	serverVersionNum       int
	tlsActive              bool
	authSeqDelta           byte
	sessionTrackNegotiated bool
	deprecateEOF           bool
	mariaCacheMetadata     bool
	authPlugin             string
	readBuf                bytes.Buffer
	writeBuf               bytes.Buffer

	// Command-phase streaming observers (protected by mu).
	mu                            sync.Mutex
	reqHdr                        [pktHeaderLen]byte
	reqHdrPos                     int
	reqPayloadRem                 uint32
	reqIsContinued                bool
	reqExpectCmdByte              bool
	reqCmdByte                    byte
	reqStreamingSQL               bool
	reqStream                     mysqlStreamClassifier
	reqCapturingStmtID            bool
	reqStmtIDBuf                  [4]byte
	reqStmtIDPos                  int
	cmdIsCallOrExec               bool
	cmdIsSQLExecute               bool
	cmdExecBenignStatic           bool
	cmdTouchesTrackSysVars        bool
	cmdTouchesTrackSchema         bool
	cmdTouchesTrackStateChange    bool
	cmdSawMoreResults             bool
	cmdHasPendingSchema           bool
	cmdPendingSchema              string
	cmdSawGuardSysVarsOK          bool
	cmdSawStateChangeWatchOK      bool
	cmdSawStateChangeWatchDropped bool
	cmdSawTrackSchemaOK           bool
	cmdSawTrackStateChangeOK      bool
	cmdSawStateChange             bool
	cmdSawExplicitTrackDisable    bool
	cmdSawExplicitStateChangeOff  bool
	cmdInitialStateChangeWatched  bool
	pendingPrepareFlags           preparedCmdFlags
	preparedFlags                 map[uint32]preparedCmdFlags
	sqlPreparedFlags              map[string]sqlPreparedEntry
	sqlPreparedOrder              uint64
	pendingSQLPrepName            string
	pendingSQLPrepFlags           preparedCmdFlags
	pendingSQLPrepStaticBenign    bool
	pendingSQLDeallocName         string
	respHdr                       [pktHeaderLen]byte
	respHdrPos                    int
	respPayloadLen                uint32
	respPayloadRem                uint32
	respIsContinued               bool
	respNextContinued             bool
	respCaptureBuf                []byte
	respCapturing                 bool
	respState                     respParseState
	colsRemaining                 uint64
	paramsRemaining               uint64
	prepareColsPending            uint64

	// Observed session database and tracking state.
	trackTrusted         bool
	stateChangeVarOn     bool
	stateChangeWatched   bool
	stateChangeTrusted   bool
	needsStateChangeEcho bool
	sqlMode              string
	sqlModeTracked       bool
	needsControlVerify   bool
	dbKnown              bool
	currentDB            string
	schemaSeq            uint64
	inTrans              bool
	txStateKnown         bool
	desynced             bool
}

func newSessionTrackConn(raw net.Conn, tlsCfg *tls.Config, allowFallback bool, password string) *sessionTrackConn {
	return &sessionTrackConn{
		rawConn:       raw,
		wireConn:      raw,
		tlsCfg:        tlsCfg,
		allowFallback: allowFallback,
		password:      password,
		phase:         stPhaseHandshake,
		respState:     respIdle,
	}
}

func (s *sessionTrackConn) SetServerVersion(versionStr string, isMariaDB bool) {
	s.mu.Lock()
	s.serverIsMariaDB = isMariaDB
	if v := parseMySQLServerVersion(versionStr, isMariaDB); v > 0 {
		s.serverVersionNum = v
	}
	s.mu.Unlock()
}

func (s *sessionTrackConn) SessionTrackNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionTrackNegotiated
}

// ProtocolTxState returns the last authoritative SERVER_STATUS_IN_TRANS flag observed
// from a completed server OK or EOF packet while the connection is idle (respIdle).
// Returns known=false whenever a command is in flight, an ERR packet or I/O error occurred, or desynced.
func (s *sessionTrackConn) ProtocolTxState() (inTrans bool, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.desynced || !s.txStateKnown || s.respState != respIdle {
		return false, false
	}
	return s.inTrans, true
}

func (s *sessionTrackConn) invalidateTxState() {
	s.mu.Lock()
	s.txStateKnown = false
	s.mu.Unlock()
}

func (s *sessionTrackConn) IsDesynced() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.desynced
}

// MarkTrackingActive initializes trusted protocol DB tracking without session_track_state_change
// proof (used by low-level unit tests; production Open/SwitchDatabase call MarkTrackingActiveWithMeta).
func (s *sessionTrackConn) MarkTrackingActive(initialDB string) bool {
	return s.MarkTrackingActiveWithMeta(initialDB, false, "", false)
}

// MarkTrackingActiveWithMeta initializes trusted protocol DB tracking right after Open() or
// SwitchDatabase() verifies session_track_schema, session_track_state_change,
// session_track_system_variables, and sql_mode before any user SQL runs.
func (s *sessionTrackConn) MarkTrackingActiveWithMeta(initialDB string, stateChangeOK bool, sqlMode string, sqlModeTracked bool) bool {
	return s.markTrackingActiveDetail(initialDB, stateChangeOK, stateChangeOK, sqlMode, sqlModeTracked)
}

func (s *sessionTrackConn) markTrackingActiveDetail(initialDB string, stateChangeVarOn, stateChangeWatched bool, sqlMode string, sqlModeTracked bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sessionTrackNegotiated || s.desynced {
		return false
	}
	s.trackTrusted = true
	s.stateChangeVarOn = stateChangeVarOn
	s.stateChangeWatched = stateChangeWatched
	s.syncStateChangeTrustedLocked()
	s.needsStateChangeEcho = false
	s.sqlMode = sqlMode
	s.sqlModeTracked = sqlModeTracked
	s.needsControlVerify = false
	s.dbKnown = true
	s.currentDB = initialDB
	s.schemaSeq++
	return true
}

func (s *sessionTrackConn) syncStateChangeTrustedLocked() {
	s.stateChangeTrusted = s.trackTrusted && s.stateChangeVarOn && s.stateChangeWatched
}

func (s *sessionTrackConn) revokeStateChangeLocked() {
	s.stateChangeVarOn = false
	s.stateChangeWatched = false
	s.stateChangeTrusted = false
	s.needsStateChangeEcho = false
}

func (s *sessionTrackConn) ConsumeNeedsStateChangeEcho() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.needsStateChangeEcho || s.desynced || !s.trackTrusted {
		s.needsStateChangeEcho = false
		return false
	}
	s.needsStateChangeEcho = false
	return true
}

func (s *sessionTrackConn) NeedsControlVerify() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsControlVerify && !s.desynced
}

func (s *sessionTrackConn) ClearNeedsControlVerify() {
	s.mu.Lock()
	s.needsControlVerify = false
	s.mu.Unlock()
}

func (s *sessionTrackConn) ConfirmControlVerifiedTracking(liveDB string, stateChangeVarOn, stateChangeWatched bool, sqlMode string, sqlModeTracked bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.needsControlVerify = false
	if !s.sessionTrackNegotiated || s.desynced {
		return false
	}
	s.trackTrusted = true
	s.stateChangeVarOn = stateChangeVarOn
	s.stateChangeWatched = stateChangeWatched
	s.syncStateChangeTrustedLocked()
	s.needsStateChangeEcho = false
	if sqlMode != "" || sqlModeTracked {
		s.sqlMode = sqlMode
	}
	s.sqlModeTracked = sqlModeTracked
	if !s.dbKnown || s.currentDB != liveDB {
		s.currentDB = liveDB
		s.dbKnown = true
		s.schemaSeq++
	}
	return true
}

// State returns the current protocol-observed database state without issuing any SQL.
func (s *sessionTrackConn) State() driver.ProtocolDatabaseState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return driver.ProtocolDatabaseState{
		Database: s.currentDB,
		Known:    s.dbKnown && !s.desynced,
		Trusted:  s.trackTrusted && !s.desynced,
		Seq:      s.schemaSeq,
	}
}

// DisableTracking allows unit tests to simulate servers or sessions without active tracking.
func (s *sessionTrackConn) DisableTracking() {
	s.mu.Lock()
	s.trackTrusted = false
	s.revokeStateChangeLocked()
	s.mu.Unlock()
}

func (s *sessionTrackConn) getWireConn() net.Conn {
	s.mu.Lock()
	wc := s.wireConn
	s.mu.Unlock()
	return wc
}

func (s *sessionTrackConn) setWireConn(wc net.Conn) {
	s.mu.Lock()
	s.wireConn = wc
	s.mu.Unlock()
}

func (s *sessionTrackConn) Read(p []byte) (int, error) {
	if s.phase == stPhaseCommands {
		if s.readBuf.Len() > 0 {
			return s.readBuf.Read(p)
		}
		n, err := s.getWireConn().Read(p)
		if n > 0 {
			s.feedServerBytes(p[:n])
		}
		if err != nil {
			s.invalidateTxState()
		}
		return n, err
	}

	if s.readBuf.Len() > 0 {
		return s.readBuf.Read(p)
	}

	if s.phase == stPhaseHandshake {
		pkt, err := readRawMySQLPacket(s.getWireConn())
		if err != nil {
			return 0, err
		}
		if err := s.handleServerHandshake(pkt); err != nil {
			return 0, err
		}
		s.phase = stPhaseAuth
		s.readBuf.Write(pkt)
		return s.readBuf.Read(p)
	}

	// stPhaseAuth
	wc := s.getWireConn()
	pkt, err := readRawMySQLPacket(wc)
	if err != nil {
		return 0, err
	}
	if len(pkt) < pktHeaderLen {
		return 0, io.ErrUnexpectedEOF
	}
	serverSeq := pkt[3]
	if s.authSeqDelta > 0 {
		pkt[3] -= s.authSeqDelta
	}
	payload := pkt[pktHeaderLen:]
	if len(payload) > 0 {
		switch payload[0] {
		case 0x00:
			// Final authentication OK packet.
			s.phase = stPhaseCommands
			s.authSeqDelta = 0
		case 0xfe:
			// AuthSwitchRequest: record switched plugin name.
			if len(payload) > 1 {
				if idx := bytes.IndexByte(payload[1:], 0x00); idx >= 0 {
					s.authPlugin = string(payload[1 : 1+idx])
				}
			}
		case 0x01:
			// AuthMoreData: caching_sha2_password PerformFullAuthentication (0x04) over TLS.
			// Because our wrapper upgraded the transport to TLS, complete TLS cleartext full-auth
			// directly with the real server (no RSA key-size limit on password length!) and deliver
			// AuthMoreData(0x03 FastAuthSuccess) + the real server OK/ERR packet verbatim so
			// go-sql-driver/mysql reads the exact server result via readResultOK().
			if s.tlsActive && len(payload) == 2 && payload[1] == 0x04 {
				clearPayload := append([]byte(s.password), 0x00)
				clearPkt := encodeMySQLPacket(serverSeq+1, clearPayload)
				if err := writeAll(wc, clearPkt); err != nil {
					return 0, err
				}
				realResp, err := readRawMySQLPacket(wc)
				if err != nil {
					return 0, err
				}
				if len(realResp) < pktHeaderLen {
					return 0, io.ErrUnexpectedEOF
				}
				if len(realResp) > pktHeaderLen && realResp[pktHeaderLen] == 0x00 {
					s.phase = stPhaseCommands
					s.authSeqDelta = 0
				}
				pkt[pktHeaderLen+1] = 0x03 // cachingSha2PasswordFastAuthSuccess
				realResp[3] = pkt[3] + 1
				s.readBuf.Write(pkt)
				s.readBuf.Write(realResp)
				return s.readBuf.Read(p)
			}
		}
	}
	s.readBuf.Write(pkt)
	return s.readBuf.Read(p)
}

func (s *sessionTrackConn) Write(p []byte) (int, error) {
	if s.phase == stPhaseCommands {
		n, err := s.getWireConn().Write(p)
		if n > 0 {
			s.feedClientBytes(p[:n])
		}
		if err != nil {
			s.invalidateTxState()
		}
		return n, err
	}

	// Handshake / Auth phase: buffer until complete MySQL packet(s) are formed.
	s.writeBuf.Write(p)
	for s.writeBuf.Len() >= pktHeaderLen {
		b := s.writeBuf.Bytes()
		plen := int(b[0]) | int(b[1])<<8 | int(b[2])<<16
		if s.writeBuf.Len() < pktHeaderLen+plen {
			break
		}
		pkt := make([]byte, pktHeaderLen+plen)
		_, _ = s.writeBuf.Read(pkt)
		if err := s.handleClientAuthPacket(pkt); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *sessionTrackConn) handleServerHandshake(pkt []byte) error {
	if len(pkt) < pktHeaderLen+1 {
		return errors.New("short mysql server handshake packet")
	}
	payload := pkt[pktHeaderLen:]
	if payload[0] == 0xff {
		// Server rejected connection immediately with ERR packet.
		return nil
	}
	// Parse Initial Handshake v10 capabilities and server version.
	pos := 1 // protocol_version
	endVer := bytes.IndexByte(payload[pos:], 0x00)
	if endVer < 0 {
		return nil
	}
	verStr := string(payload[pos : pos+endVer])
	isMaria := strings.Contains(strings.ToLower(verStr), "mariadb")
	s.mu.Lock()
	s.serverIsMariaDB = isMaria
	s.serverVersionNum = parseMySQLServerVersion(verStr, isMaria)
	s.mu.Unlock()
	pos += endVer + 1 + 4 + 8 + 1 // version\0 + conn_id(4) + auth1(8) + filler(1)
	if pos+2 > len(payload) {
		return nil
	}
	caps := uint32(binary.LittleEndian.Uint16(payload[pos : pos+2]))
	pos += 2
	if pos+3+2 <= len(payload) {
		pos += 3 // charset(1) + status(2)
		caps |= uint32(binary.LittleEndian.Uint16(payload[pos:pos+2])) << 16
		pos += 2
		if pos+1+6+4 <= len(payload) {
			pos += 1 + 6 // auth_len(1) + reserved(6)
			if caps&capLongPassword == 0 {
				s.serverExtCaps = binary.LittleEndian.Uint32(payload[pos : pos+4])
			}
		}
		// Extract initial auth plugin name if present.
		if pos+4+13 <= len(payload) {
			p2 := pos + 4 + 13
			if p2 < len(payload) {
				if end := bytes.IndexByte(payload[p2:], 0x00); end >= 0 {
					s.authPlugin = string(payload[p2 : p2+end])
				} else {
					s.authPlugin = string(payload[p2:])
				}
			}
		}
	}
	s.serverCaps = caps

	if s.tlsCfg != nil && caps&capSSL == 0 && !s.allowFallback {
		return mysqldriver.ErrNoTLS
	}
	return nil
}

func (s *sessionTrackConn) handleClientAuthPacket(pkt []byte) error {
	seq := pkt[3]
	payload := pkt[pktHeaderLen:]

	// For sha256_password after AuthSwitchRequest over TLS, go-sql-driver/mysql sends [0x01]
	// (RSA pubkey request) because it doesn't hold the outer TLS conn; replace it directly with
	// cleartext password\0 over TLS so the server replies directly with OK or exact ERR (no RSA limit).
	if s.tlsActive && s.authPlugin == "sha256_password" && len(payload) == 1 && payload[0] == 0x01 {
		clearPayload := append([]byte(s.password), 0x00)
		clearPkt := encodeMySQLPacket(seq+s.authSeqDelta, clearPayload)
		return writeAll(s.getWireConn(), clearPkt)
	}

	// First client auth packet (HandshakeResponse41, seq == 1 from driver's view).
	if seq == 1 && len(payload) >= 32 {
		clientCaps := binary.LittleEndian.Uint32(payload[0:4])
		s.deprecateEOF = (clientCaps & capDeprecateEOF) != 0
		if clientCaps&capLongPassword == 0 {
			clientExt := binary.LittleEndian.Uint32(payload[28:32])
			s.mariaCacheMetadata = (clientExt & extCapCacheMetadata) != 0
		}
		if s.serverCaps&capSessionTrack != 0 {
			clientCaps |= capSessionTrack
			s.mu.Lock()
			s.sessionTrackNegotiated = true
			s.mu.Unlock()
		}
		wantTLS := s.tlsCfg != nil && s.serverCaps&capSSL != 0
		if wantTLS {
			clientCaps |= capSSL
		}
		binary.LittleEndian.PutUint32(payload[0:4], clientCaps)
		if wantTLS {
			// Send MySQL/MariaDB SSLRequest using the exact 32-byte HandshakeResponse41 header
			// (capabilities, maxPacketSize, collation, filler / MariaDB extCapabilities).
			sslPkt := encodeMySQLPacket(1, payload[:32])
			if err := writeAll(s.rawConn, sslPkt); err != nil {
				return err
			}
			tlsConn := tls.Client(s.rawConn, s.tlsCfg)
			if err := tlsConn.Handshake(); err != nil {
				return err
			}
			s.setWireConn(tlsConn)
			s.tlsActive = true
			s.authSeqDelta = 1
		}
		// If TLS is active and initial plugin is sha256_password with authResp=[0x01],
		// replace authResp with cleartext password\0 for TLS auth.
		if s.tlsActive && s.authPlugin == "sha256_password" {
			pkt = s.rewriteSHA256HandshakeIfNeeded(pkt, clientCaps)
		}
	}

	pkt[3] += s.authSeqDelta
	return writeAll(s.getWireConn(), pkt)
}

func (s *sessionTrackConn) rewriteSHA256HandshakeIfNeeded(pkt []byte, clientCaps uint32) []byte {
	payload := pkt[pktHeaderLen:]
	if len(payload) <= 32 {
		return pkt
	}
	userEnd := bytes.IndexByte(payload[32:], 0x00)
	if userEnd < 0 {
		return pkt
	}
	authPos := 32 + userEnd + 1
	if authPos+2 > len(payload) {
		return pkt
	}
	if payload[authPos] != 1 || payload[authPos+1] != 0x01 {
		return pkt
	}
	_ = clientCaps
	clearAuth := append([]byte(s.password), 0x00)
	var rebuilt bytes.Buffer
	rebuilt.Write(payload[:authPos])
	rebuilt.Write(encodeLenEncInt(uint64(len(clearAuth))))
	rebuilt.Write(clearAuth)
	rebuilt.Write(payload[authPos+2:])
	return encodeMySQLPacket(pkt[3], rebuilt.Bytes())
}

// feedClientBytes observes client->server packets in O(1) fixed memory during phaseCommands
// to record the MySQL command byte (seq == 0), per-statement_id prepared metadata, and stream-classify
// SET / CALL / PREPARE / EXECUTE statements of arbitrary length without any capture buffer cap.
func (s *sessionTrackConn) feedClientBytes(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for len(data) > 0 {
		if s.reqHdrPos < pktHeaderLen {
			take := pktHeaderLen - s.reqHdrPos
			if take > len(data) {
				take = len(data)
			}
			copy(s.reqHdr[s.reqHdrPos:], data[:take])
			s.reqHdrPos += take
			data = data[take:]
			if s.reqHdrPos < pktHeaderLen {
				return
			}
			plen := uint32(s.reqHdr[0]) | uint32(s.reqHdr[1])<<8 | uint32(s.reqHdr[2])<<16
			seq := s.reqHdr[3]
			s.reqPayloadRem = plen
			s.reqExpectCmdByte = (!s.reqIsContinued && seq == 0 && plen > 0)
			s.reqIsContinued = (plen == maxPacketSize)
			if plen == 0 {
				if !s.reqIsContinued {
					if s.reqStreamingSQL {
						s.reqStreamingSQL = false
						s.finishStreamClassifyLocked(s.reqCmdByte)
					}
					s.reqCapturingStmtID = false
				}
				s.reqHdrPos = 0
			}
			continue
		}
		if s.reqExpectCmdByte {
			cmd := data[0]
			s.reqExpectCmdByte = false
			s.reqCmdByte = cmd
			s.onClientCommandLocked(cmd)
			data = data[1:]
			s.reqPayloadRem--
			if s.reqPayloadRem == 0 {
				if !s.reqIsContinued {
					if s.reqStreamingSQL {
						s.reqStreamingSQL = false
						s.finishStreamClassifyLocked(s.reqCmdByte)
					}
					s.reqCapturingStmtID = false
				}
				s.reqHdrPos = 0
			}
			continue
		}
		skip := uint32(len(data))
		if skip > s.reqPayloadRem {
			skip = s.reqPayloadRem
		}
		if s.reqCapturingStmtID && skip > 0 {
			need := len(s.reqStmtIDBuf) - s.reqStmtIDPos
			take := int(skip)
			if take > need {
				take = need
			}
			copy(s.reqStmtIDBuf[s.reqStmtIDPos:], data[:take])
			s.reqStmtIDPos += take
			if s.reqStmtIDPos == len(s.reqStmtIDBuf) {
				s.reqCapturingStmtID = false
				stmtID := binary.LittleEndian.Uint32(s.reqStmtIDBuf[:])
				s.onClientStmtIDLocked(s.reqCmdByte, stmtID)
			}
		}
		if s.reqStreamingSQL && skip > 0 {
			s.reqStream.Feed(data[:skip])
		}
		data = data[skip:]
		s.reqPayloadRem -= skip
		if s.reqPayloadRem == 0 {
			if !s.reqIsContinued {
				if s.reqStreamingSQL {
					s.reqStreamingSQL = false
					s.finishStreamClassifyLocked(s.reqCmdByte)
				}
				s.reqCapturingStmtID = false
			}
			s.reqHdrPos = 0
		}
	}
}

func (s *sessionTrackConn) resetCmdFlagsLocked() {
	s.cmdIsCallOrExec = false
	s.cmdIsSQLExecute = false
	s.cmdExecBenignStatic = false
	s.cmdTouchesTrackSysVars = false
	s.cmdTouchesTrackSchema = false
	s.cmdTouchesTrackStateChange = false
	s.cmdSawMoreResults = false
	s.cmdHasPendingSchema = false
	s.cmdPendingSchema = ""
	s.cmdSawGuardSysVarsOK = false
	s.cmdSawStateChangeWatchOK = false
	s.cmdSawStateChangeWatchDropped = false
	s.cmdSawTrackSchemaOK = false
	s.cmdSawTrackStateChangeOK = false
	s.cmdSawStateChange = false
	s.cmdSawExplicitTrackDisable = false
	s.cmdSawExplicitStateChangeOff = false
	s.cmdInitialStateChangeWatched = false
	s.pendingSQLPrepName = ""
	s.pendingSQLPrepFlags = preparedCmdFlags{}
	s.pendingSQLPrepStaticBenign = false
	s.pendingSQLDeallocName = ""
}

func (s *sessionTrackConn) onClientStmtIDLocked(cmd byte, stmtID uint32) {
	switch cmd {
	case comStmtExecute:
		if flags, ok := s.preparedFlags[stmtID]; ok {
			s.cmdIsCallOrExec = flags.isCallOrExec
			s.cmdTouchesTrackSysVars = flags.touchesTrackSysVars
			s.cmdTouchesTrackSchema = flags.touchesTrackSchema
			s.cmdTouchesTrackStateChange = flags.touchesTrackStateChange
		}
	case comStmtClose:
		delete(s.preparedFlags, stmtID)
	}
}

func (s *sessionTrackConn) currentLexConfigLocked() mysqlLexConfig {
	return mysqlLexConfig{
		isMariaDB:          s.serverIsMariaDB,
		serverVersionNum:   s.serverVersionNum,
		ansiQuotes:         hasSQLMode(s.sqlMode, "ANSI_QUOTES") || hasSQLMode(s.sqlMode, "ANSI"),
		noBackslashEscapes: hasSQLMode(s.sqlMode, "NO_BACKSLASH_ESCAPES"),
	}
}

func (s *sessionTrackConn) onClientCommandLocked(cmd byte) {
	if s.desynced {
		return
	}
	s.resetCmdFlagsLocked()
	s.cmdInitialStateChangeWatched = s.stateChangeWatched
	s.reqStreamingSQL = false
	s.reqCapturingStmtID = false
	s.reqStmtIDPos = 0
	switch cmd {
	case comQuit:
		s.txStateKnown = false
		s.respState = respIdle
	case comStmtSendLong:
		s.respState = respIdle
	case comStmtClose:
		s.reqCapturingStmtID = true
		s.respState = respIdle
	case comResetConnection:
		s.txStateKnown = false
		s.trackTrusted = false
		s.revokeStateChangeLocked()
		s.sqlModeTracked = false
		s.needsControlVerify = false
		s.dbKnown = false
		s.currentDB = ""
		clear(s.preparedFlags)
		clear(s.sqlPreparedFlags)
		s.sqlPreparedOrder = 0
		s.pendingPrepareFlags = preparedCmdFlags{}
		s.respState = respSingleOK
	case comPing, comInitDB, comStmtReset:
		s.txStateKnown = false
		s.respState = respSingleOK
	case comQuery:
		s.txStateKnown = false
		s.reqStream.Reset(s.currentLexConfigLocked(), true)
		s.reqStreamingSQL = true
		s.respState = respQueryHeader
	case comStmtExecute:
		s.txStateKnown = false
		s.reqCapturingStmtID = true
		s.respState = respQueryHeader
	case comStmtPrepare:
		s.txStateKnown = false
		s.pendingPrepareFlags = preparedCmdFlags{}
		s.reqStream.Reset(s.currentLexConfigLocked(), false)
		s.reqStreamingSQL = true
		s.respState = respPrepareHeader
	default:
		s.markDesyncedLocked()
	}
}

func (s *sessionTrackConn) finishStreamClassifyLocked(cmd byte) {
	res := s.reqStream.Finish()
	if cmd == comStmtPrepare {
		s.pendingPrepareFlags = res.flags
		return
	}
	if cmd != comQuery {
		return
	}

	if res.prepName != "" {
		s.pendingSQLPrepName = res.prepName
		if res.prepStaticKnown {
			s.pendingSQLPrepFlags = res.prepStaticFlags
			s.pendingSQLPrepStaticBenign = !res.prepStaticFlags.isCallOrExec &&
				!res.prepStaticFlags.touchesTrackSysVars &&
				!res.prepStaticFlags.touchesTrackSchema &&
				!res.prepStaticFlags.touchesTrackStateChange
		} else {
			// Dynamic SQL PREPARE (e.g. FROM @var or expression): safe if EXECUTE emits no STATE_CHANGE,
			// fail closed if EXECUTE emits STATE_CHANGE without confirming guard SYSVARs.
			s.pendingSQLPrepFlags = preparedCmdFlags{isCallOrExec: true}
			s.pendingSQLPrepStaticBenign = false
		}
		return
	}
	if res.deallocName != "" {
		s.pendingSQLDeallocName = res.deallocName
		return
	}
	if res.isSQLExecute {
		s.cmdIsCallOrExec = true
		s.cmdIsSQLExecute = true
		if res.execStaticKnown {
			s.cmdTouchesTrackSysVars = res.execStaticFlags.touchesTrackSysVars
			s.cmdTouchesTrackSchema = res.execStaticFlags.touchesTrackSchema
			s.cmdTouchesTrackStateChange = res.execStaticFlags.touchesTrackStateChange
			s.cmdExecBenignStatic = !res.execStaticFlags.isCallOrExec &&
				!res.execStaticFlags.touchesTrackSysVars &&
				!res.execStaticFlags.touchesTrackSchema &&
				!res.execStaticFlags.touchesTrackStateChange
			return
		}
		if res.execName != "" {
			if entry, ok := s.sqlPreparedFlags[res.execName]; ok {
				s.cmdTouchesTrackSysVars = entry.flags.touchesTrackSysVars
				s.cmdTouchesTrackSchema = entry.flags.touchesTrackSchema
				s.cmdTouchesTrackStateChange = entry.flags.touchesTrackStateChange
				s.cmdExecBenignStatic = entry.staticBenignState
			}
			// If not found (e.g. dynamic or evicted), cmdExecBenignStatic remains false:
			// read-only statements still stay trusted via session_track_state_change == 0,
			// while state-changing executions fail closed unless guard SYSVARs confirm.
		}
		return
	}

	s.cmdIsCallOrExec = res.flags.isCallOrExec
	s.cmdTouchesTrackSysVars = res.flags.touchesTrackSysVars
	s.cmdTouchesTrackSchema = res.flags.touchesTrackSchema
	s.cmdTouchesTrackStateChange = res.flags.touchesTrackStateChange
}

// --- O(1)-memory streaming MySQL / MariaDB SQL classifier ---

type mysqlLexConfig struct {
	isMariaDB          bool
	serverVersionNum   int
	ansiQuotes         bool
	noBackslashEscapes bool
}

// classifyMySQLCommand classifies sqlBytes using default (unknown-version, default sql_mode) config.
func classifyMySQLCommand(sqlBytes []byte, overflow bool) preparedCmdFlags {
	return classifyMySQLCommandWithConfig(sqlBytes, mysqlLexConfig{})
}

func classifyMySQLCommandWithConfig(sqlBytes []byte, cfg mysqlLexConfig) preparedCmdFlags {
	var sc mysqlStreamClassifier
	sc.Reset(cfg, false)
	sc.Feed(sqlBytes)
	return sc.Finish().flags
}

func parseMySQLServerVersion(ver string, isMariaDB bool) int {
	v := strings.TrimSpace(ver)
	if isMariaDB && strings.HasPrefix(v, "5.5.5-") {
		v = strings.TrimPrefix(v, "5.5.5-")
	}
	var nums [3]int
	idx := 0
	cur := 0
	hasDigit := false
	for i := 0; i < len(v) && idx < 3; i++ {
		c := v[i]
		if c >= '0' && c <= '9' {
			cur = cur*10 + int(c-'0')
			hasDigit = true
			continue
		}
		if c == '.' {
			if !hasDigit {
				return 0
			}
			nums[idx] = cur
			idx++
			cur = 0
			hasDigit = false
			continue
		}
		break
	}
	if hasDigit && idx < 3 {
		nums[idx] = cur
		idx++
	}
	if idx < 2 {
		return 0
	}
	return nums[0]*10000 + nums[1]*100 + nums[2]
}

// shouldExecuteConditionalComment evaluates MySQL /*!NNNNN ... */ and MariaDB /*M!NNNNN ... */
// conditional comments according to the connected server engine and numeric version.
func shouldExecuteConditionalComment(isMariaDB bool, serverVerNum int, isMariaExec bool, verDigits int, verVal int) bool {
	if isMariaExec {
		if !isMariaDB {
			if serverVerNum > 0 {
				return false
			}
			// Unknown server engine/version (e.g. unit tests without handshake): unwrap conservatively.
			return true
		}
		if verDigits < 5 || serverVerNum == 0 {
			return true
		}
		return serverVerNum >= verVal
	}
	if verDigits < 5 || serverVerNum == 0 {
		return true
	}
	if isMariaDB {
		// MariaDB skips MySQL-only version range [50700, 99999] in /*!NNNNN ... */ comments.
		if verVal >= 50700 && verVal < 100000 {
			return false
		}
		return serverVerNum >= verVal
	}
	return serverVerNum >= verVal
}

type mysqlTokKind uint8

const (
	tokEOF mysqlTokKind = iota
	tokIdent
	tokString
	tokAt
	tokAtAt
	tokDot
	tokComma
	tokEq
	tokLParen
	tokRParen
	tokSemi
	tokOther
)

type mysqlSQLToken struct {
	kind      mysqlTokKind
	val       string
	quoteChar byte
	truncated bool
	streamed  bool
}

func (t mysqlSQLToken) isIdentLike() bool {
	return t.kind == tokIdent || (t.kind == tokString && t.quoteChar == '"')
}

func (t mysqlSQLToken) isUnquotedWord(upper string) bool {
	return t.kind == tokIdent && t.quoteChar == 0 && !t.truncated && strings.EqualFold(t.val, upper)
}

type mysqlLexState uint8

const (
	lexNormal mysqlLexState = iota
	lexIdent
	lexLineComment
	lexDash1
	lexDash2
	lexSlash
	lexCommentBang
	lexCommentMariaBang
	lexExecVer
	lexBlockComment
	lexBlockCommentStar
	lexStar
	lexAt
	lexColon
	lexBacktick
	lexBacktickEnd
	lexString
	lexStringEscape
	lexStringEnd
)

type mysqlByteLexer struct {
	cfg              mysqlLexConfig
	state            mysqlLexState
	execCommentDepth int
	isMariaExec      bool
	verDigits        int
	verVal           int
	quoteChar        byte
	streamingString  bool
	tokBuf           [128]byte
	tokLen           int
	tokTrunc         bool
}

func (l *mysqlByteLexer) reset(cfg mysqlLexConfig) {
	*l = mysqlByteLexer{cfg: cfg, state: lexNormal}
}

func (l *mysqlByteLexer) appendTok(b byte) {
	if l.tokLen < len(l.tokBuf) {
		l.tokBuf[l.tokLen] = b
		l.tokLen++
	} else {
		l.tokTrunc = true
	}
}

func (l *mysqlByteLexer) takeTokString() (string, bool) {
	s := string(l.tokBuf[:l.tokLen])
	tr := l.tokTrunc
	l.tokLen = 0
	l.tokTrunc = false
	return s, tr
}

func isMySQLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isMySQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' || c >= 0x80
}

func (l *mysqlByteLexer) feedByte(b byte, wantStaticString func(quote byte) bool, onStringByte func(byte), onTok func(mysqlSQLToken)) {
	for {
		switch l.state {
		case lexNormal:
			if isMySQLSpace(b) {
				return
			}
			switch b {
			case '#':
				l.state = lexLineComment
				return
			case '-':
				l.state = lexDash1
				return
			case '/':
				l.state = lexSlash
				return
			case '*':
				if l.execCommentDepth > 0 {
					l.state = lexStar
					return
				}
				onTok(mysqlSQLToken{kind: tokOther, val: "*"})
				return
			case '`':
				l.tokLen = 0
				l.tokTrunc = false
				l.state = lexBacktick
				return
			case '\'', '"':
				l.quoteChar = b
				l.tokLen = 0
				l.tokTrunc = false
				l.streamingString = (wantStaticString != nil && wantStaticString(b))
				l.state = lexString
				return
			case '@':
				l.state = lexAt
				return
			case ':':
				l.state = lexColon
				return
			case '.':
				onTok(mysqlSQLToken{kind: tokDot, val: "."})
				return
			case ',':
				onTok(mysqlSQLToken{kind: tokComma, val: ","})
				return
			case '=':
				onTok(mysqlSQLToken{kind: tokEq, val: "="})
				return
			case '(':
				onTok(mysqlSQLToken{kind: tokLParen, val: "("})
				return
			case ')':
				onTok(mysqlSQLToken{kind: tokRParen, val: ")"})
				return
			case ';':
				onTok(mysqlSQLToken{kind: tokSemi, val: ";"})
				return
			}
			if isMySQLIdentChar(b) {
				l.tokLen = 0
				l.tokTrunc = false
				l.appendTok(b)
				l.state = lexIdent
				return
			}
			onTok(mysqlSQLToken{kind: tokOther, val: string(b)})
			return

		case lexIdent:
			if isMySQLIdentChar(b) {
				l.appendTok(b)
				return
			}
			val, tr := l.takeTokString()
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokIdent, val: val, truncated: tr})
			continue

		case lexLineComment:
			if b == '\n' {
				l.state = lexNormal
			}
			return

		case lexDash1:
			if b == '-' {
				l.state = lexDash2
				return
			}
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokOther, val: "-"})
			continue

		case lexDash2:
			if isMySQLSpace(b) {
				if b == '\n' {
					l.state = lexNormal
				} else {
					l.state = lexLineComment
				}
				return
			}
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokOther, val: "-"})
			onTok(mysqlSQLToken{kind: tokOther, val: "-"})
			continue

		case lexSlash:
			if b == '*' {
				l.state = lexCommentBang
				return
			}
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokOther, val: "/"})
			continue

		case lexCommentBang:
			if b == '!' {
				l.isMariaExec = false
				l.verDigits = 0
				l.verVal = 0
				l.state = lexExecVer
				return
			}
			if b == 'M' || b == 'm' {
				l.state = lexCommentMariaBang
				return
			}
			if b == '*' {
				l.state = lexBlockCommentStar
				return
			}
			l.state = lexBlockComment
			return

		case lexCommentMariaBang:
			if b == '!' {
				l.isMariaExec = true
				l.verDigits = 0
				l.verVal = 0
				l.state = lexExecVer
				return
			}
			if b == '*' {
				l.state = lexBlockCommentStar
				return
			}
			l.state = lexBlockComment
			return

		case lexExecVer:
			if b >= '0' && b <= '9' && l.verDigits < 6 {
				l.verVal = l.verVal*10 + int(b-'0')
				l.verDigits++
				return
			}
			if shouldExecuteConditionalComment(l.cfg.isMariaDB, l.cfg.serverVersionNum, l.isMariaExec, l.verDigits, l.verVal) {
				l.execCommentDepth++
				l.state = lexNormal
				continue
			}
			if b == '*' {
				l.state = lexBlockCommentStar
			} else {
				l.state = lexBlockComment
			}
			return

		case lexBlockComment:
			if b == '*' {
				l.state = lexBlockCommentStar
			}
			return

		case lexBlockCommentStar:
			if b == '/' {
				l.state = lexNormal
			} else if b != '*' {
				l.state = lexBlockComment
			}
			return

		case lexStar:
			if b == '/' {
				if l.execCommentDepth > 0 {
					l.execCommentDepth--
				}
				l.state = lexNormal
				return
			}
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokOther, val: "*"})
			continue

		case lexAt:
			if b == '@' {
				l.state = lexNormal
				onTok(mysqlSQLToken{kind: tokAtAt, val: "@@"})
				return
			}
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokAt, val: "@"})
			continue

		case lexColon:
			if b == '=' {
				l.state = lexNormal
				onTok(mysqlSQLToken{kind: tokEq, val: ":="})
				return
			}
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokOther, val: ":"})
			continue

		case lexBacktick:
			if b == '`' {
				l.state = lexBacktickEnd
				return
			}
			l.appendTok(b)
			return

		case lexBacktickEnd:
			if b == '`' {
				l.appendTok('`')
				l.state = lexBacktick
				return
			}
			val, tr := l.takeTokString()
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokIdent, val: val, quoteChar: '`', truncated: tr})
			continue

		case lexString:
			if b == '\\' && !l.cfg.noBackslashEscapes {
				l.state = lexStringEscape
				return
			}
			if b == l.quoteChar {
				l.state = lexStringEnd
				return
			}
			if l.streamingString && onStringByte != nil {
				onStringByte(b)
			} else if l.quoteChar == '"' {
				l.appendTok(b)
			}
			return

		case lexStringEscape:
			var out byte
			switch b {
			case 'n':
				out = '\n'
			case 'r':
				out = '\r'
			case 't':
				out = '\t'
			case '0':
				out = 0
			default:
				out = b
			}
			if l.streamingString && onStringByte != nil {
				onStringByte(out)
			} else if l.quoteChar == '"' {
				l.appendTok(out)
			}
			l.state = lexString
			return

		case lexStringEnd:
			if b == l.quoteChar {
				if l.streamingString && onStringByte != nil {
					onStringByte(l.quoteChar)
				} else if l.quoteChar == '"' {
					l.appendTok(l.quoteChar)
				}
				l.state = lexString
				return
			}
			val, tr := l.takeTokString()
			q := l.quoteChar
			streamed := l.streamingString
			l.streamingString = false
			l.state = lexNormal
			onTok(mysqlSQLToken{kind: tokString, val: val, quoteChar: q, truncated: tr, streamed: streamed})
			continue
		}
	}
}

func (l *mysqlByteLexer) finish(onTok func(mysqlSQLToken)) {
	switch l.state {
	case lexIdent:
		val, tr := l.takeTokString()
		onTok(mysqlSQLToken{kind: tokIdent, val: val, truncated: tr})
	case lexDash1:
		onTok(mysqlSQLToken{kind: tokOther, val: "-"})
	case lexSlash:
		onTok(mysqlSQLToken{kind: tokOther, val: "/"})
	case lexStar:
		onTok(mysqlSQLToken{kind: tokOther, val: "*"})
	case lexAt:
		onTok(mysqlSQLToken{kind: tokAt, val: "@"})
	case lexColon:
		onTok(mysqlSQLToken{kind: tokOther, val: ":"})
	case lexBacktick, lexBacktickEnd:
		val, tr := l.takeTokString()
		onTok(mysqlSQLToken{kind: tokIdent, val: val, quoteChar: '`', truncated: tr})
	case lexString, lexStringEscape, lexStringEnd:
		val, tr := l.takeTokString()
		onTok(mysqlSQLToken{kind: tokString, val: val, quoteChar: l.quoteChar, truncated: tr, streamed: l.streamingString})
	}
	l.state = lexNormal
	l.streamingString = false
	onTok(mysqlSQLToken{kind: tokEOF})
}

type mysqlStmtParseState uint8

const (
	stmtStart mysqlStmtParseState = iota
	stmtSetStart
	stmtSetLHS
	stmtSetRHS
	stmtSkipToSemi
)

type mysqlStmtParser struct {
	state          mysqlStmtParseState
	isSetStatement bool
	parenDepth     int
	lhsBuf         [5]mysqlSQLToken
	lhsLen         int
	lhsOverflow    bool
	flags          preparedCmdFlags
}

func (p *mysqlStmtParser) reset() {
	*p = mysqlStmtParser{state: stmtStart}
}

func checkTrackVarTarget(ident string, flags *preparedCmdFlags) {
	switch strings.ToLower(ident) {
	case "session_track_system_variables":
		flags.touchesTrackSysVars = true
	case "session_track_schema":
		flags.touchesTrackSchema = true
	case "session_track_state_change":
		flags.touchesTrackStateChange = true
	}
}

func (p *mysqlStmtParser) evalLHSLocked() {
	if p.lhsLen == 0 || p.lhsOverflow {
		p.lhsLen = 0
		p.lhsOverflow = false
		return
	}
	lhs := p.lhsBuf[:p.lhsLen]
	p.lhsLen = 0
	if lhs[0].kind == tokAt {
		return
	}
	if lhs[0].kind == tokAtAt {
		rem := lhs[1:]
		if len(rem) == 1 && rem[0].isIdentLike() && !rem[0].truncated {
			checkTrackVarTarget(rem[0].val, &p.flags)
		} else if len(rem) == 3 && rem[0].kind == tokIdent && rem[0].quoteChar == 0 && !rem[0].truncated &&
			rem[1].kind == tokDot && rem[2].isIdentLike() && !rem[2].truncated {
			scope := strings.ToUpper(rem[0].val)
			if scope == "SESSION" || scope == "LOCAL" {
				checkTrackVarTarget(rem[2].val, &p.flags)
			}
		}
		return
	}
	if len(lhs) == 1 && lhs[0].isIdentLike() && !lhs[0].truncated {
		checkTrackVarTarget(lhs[0].val, &p.flags)
	} else if len(lhs) == 2 && lhs[0].kind == tokIdent && lhs[0].quoteChar == 0 && !lhs[0].truncated &&
		lhs[1].isIdentLike() && !lhs[1].truncated {
		scope := strings.ToUpper(lhs[0].val)
		if scope == "SESSION" || scope == "LOCAL" {
			checkTrackVarTarget(lhs[1].val, &p.flags)
		}
	}
}

func (p *mysqlStmtParser) onToken(tok mysqlSQLToken) {
	if tok.kind == tokEOF {
		if p.state == stmtSetLHS {
			p.evalLHSLocked()
		}
		return
	}
	switch p.state {
	case stmtStart:
		if tok.kind == tokSemi {
			return
		}
		if tok.isUnquotedWord("CALL") || tok.isUnquotedWord("EXECUTE") {
			p.flags.isCallOrExec = true
			p.state = stmtSkipToSemi
			p.parenDepth = 0
			return
		}
		if tok.isUnquotedWord("SET") {
			p.state = stmtSetStart
			p.isSetStatement = false
			p.lhsLen = 0
			p.lhsOverflow = false
			return
		}
		p.state = stmtSkipToSemi
		p.parenDepth = 0

	case stmtSetStart:
		if tok.kind == tokSemi {
			p.state = stmtStart
			return
		}
		if tok.isUnquotedWord("STATEMENT") {
			p.isSetStatement = true
			p.state = stmtSetLHS
			return
		}
		if tok.isUnquotedWord("NAMES") || tok.isUnquotedWord("CHARACTER") || tok.isUnquotedWord("CHARSET") ||
			tok.isUnquotedWord("PASSWORD") || tok.isUnquotedWord("ROLE") || tok.isUnquotedWord("DEFAULT") ||
			tok.isUnquotedWord("RESOURCE") || tok.isUnquotedWord("TRANSACTION") {
			p.state = stmtSkipToSemi
			p.parenDepth = 0
			return
		}
		p.state = stmtSetLHS
		p.onToken(tok)

	case stmtSetLHS:
		if tok.kind == tokEq {
			p.evalLHSLocked()
			p.state = stmtSetRHS
			p.parenDepth = 0
			return
		}
		if tok.kind == tokComma {
			p.evalLHSLocked()
			return
		}
		if tok.kind == tokSemi {
			p.evalLHSLocked()
			p.state = stmtStart
			return
		}
		if p.isSetStatement && tok.isUnquotedWord("FOR") {
			p.evalLHSLocked()
			p.state = stmtStart
			return
		}
		if p.lhsLen < len(p.lhsBuf) {
			p.lhsBuf[p.lhsLen] = tok
			p.lhsLen++
		} else {
			p.lhsOverflow = true
		}

	case stmtSetRHS:
		if tok.kind == tokLParen {
			p.parenDepth++
			return
		}
		if tok.kind == tokRParen {
			if p.parenDepth > 0 {
				p.parenDepth--
			}
			return
		}
		if p.parenDepth == 0 {
			if tok.kind == tokComma {
				p.state = stmtSetLHS
				p.lhsLen = 0
				p.lhsOverflow = false
				return
			}
			if tok.kind == tokSemi {
				p.state = stmtStart
				return
			}
			if p.isSetStatement && tok.isUnquotedWord("FOR") {
				p.state = stmtStart
				return
			}
		}

	case stmtSkipToSemi:
		if tok.kind == tokLParen {
			p.parenDepth++
		} else if tok.kind == tokRParen && p.parenDepth > 0 {
			p.parenDepth--
		} else if tok.kind == tokSemi && p.parenDepth == 0 {
			p.state = stmtStart
		}
	}
}

type sqlTopMode uint8

const (
	topInit sqlTopMode = iota
	topStmt
	topPrepName
	topPrepFrom
	topPrepExpr
	topPrepExprCharset
	topPrepExprDone
	topDeallocPrep
	topDeallocName
	topExecArg
	topExecImmExpr
	topExecImmCharset
	topExecImmDone
	topDone
)

type sqlStreamResult struct {
	flags           preparedCmdFlags
	isSQLExecute    bool
	execName        string
	execStaticKnown bool
	execStaticFlags preparedCmdFlags
	prepName        string
	prepStaticKnown bool
	prepStaticFlags preparedCmdFlags
	deallocName     string
}

type mysqlStreamClassifier struct {
	cfg           mysqlLexConfig
	allowSQLPrep  bool
	mode          sqlTopMode
	lexer         mysqlByteLexer
	parser        mysqlStmtParser
	innerLexer    mysqlByteLexer
	innerParser   mysqlStmtParser
	innerActive   bool
	innerStaticOK bool
	res           sqlStreamResult
}

func (c *mysqlStreamClassifier) Reset(cfg mysqlLexConfig, allowSQLPrep bool) {
	c.cfg = cfg
	c.allowSQLPrep = allowSQLPrep
	c.mode = topInit
	c.lexer.reset(cfg)
	c.parser.reset()
	c.innerActive = false
	c.innerStaticOK = false
	c.res = sqlStreamResult{}
}

func isCharsetIntroducerTok(tok mysqlSQLToken) bool {
	if tok.kind != tokIdent || tok.quoteChar != 0 || tok.truncated || len(tok.val) == 0 {
		return false
	}
	return tok.val[0] == '_' || strings.EqualFold(tok.val, "N")
}

func (c *mysqlStreamClassifier) wantStaticString(quote byte) bool {
	if quote == '"' && c.cfg.ansiQuotes {
		return false
	}
	switch c.mode {
	case topPrepExpr, topPrepExprCharset, topPrepExprDone,
		topExecImmExpr, topExecImmCharset, topExecImmDone:
		if !c.innerActive {
			c.innerLexer.reset(c.cfg)
			c.innerParser.reset()
			c.innerActive = true
		}
		return true
	default:
		return false
	}
}

func (c *mysqlStreamClassifier) onInnerStringByte(b byte) {
	c.innerLexer.feedByte(b, nil, nil, c.innerParser.onToken)
}

func (c *mysqlStreamClassifier) Feed(data []byte) {
	for _, b := range data {
		c.lexer.feedByte(b, c.wantStaticString, c.onInnerStringByte, c.onTopToken)
	}
}

func (c *mysqlStreamClassifier) Finish() sqlStreamResult {
	c.lexer.finish(c.onTopToken)
	if c.innerActive && c.innerStaticOK {
		c.innerLexer.finish(c.innerParser.onToken)
		if c.res.prepName != "" {
			c.res.prepStaticKnown = true
			c.res.prepStaticFlags = c.innerParser.flags
		} else if c.res.isSQLExecute {
			c.res.execStaticKnown = true
			c.res.execStaticFlags = c.innerParser.flags
		}
	}
	c.res.flags = c.parser.flags
	return c.res
}

func (c *mysqlStreamClassifier) onTopToken(tok mysqlSQLToken) {
	if !c.allowSQLPrep {
		c.parser.onToken(tok)
		return
	}
	switch c.mode {
	case topInit:
		if tok.kind == tokSemi || tok.kind == tokEOF {
			return
		}
		if tok.isUnquotedWord("PREPARE") {
			c.mode = topPrepName
			return
		}
		if tok.isUnquotedWord("DEALLOCATE") || tok.isUnquotedWord("DROP") {
			c.mode = topDeallocPrep
			return
		}
		if tok.isUnquotedWord("EXECUTE") {
			c.res.isSQLExecute = true
			c.mode = topExecArg
			return
		}
		c.mode = topStmt
		c.parser.onToken(tok)

	case topStmt:
		c.parser.onToken(tok)

	case topPrepName:
		if tok.isIdentLike() && !tok.truncated {
			c.res.prepName = strings.ToLower(tok.val)
			c.mode = topPrepFrom
		} else {
			c.mode = topDone
		}

	case topPrepFrom:
		if tok.isUnquotedWord("FROM") {
			c.mode = topPrepExpr
		} else {
			c.res.prepName = ""
			c.mode = topDone
		}

	case topPrepExpr:
		if tok.kind == tokString && tok.streamed {
			c.innerStaticOK = true
			c.mode = topPrepExprDone
			return
		}
		if isCharsetIntroducerTok(tok) {
			c.mode = topPrepExprCharset
			return
		}
		c.innerStaticOK = false
		c.mode = topDone

	case topPrepExprCharset:
		if tok.kind == tokString && tok.streamed {
			c.innerStaticOK = true
			c.mode = topPrepExprDone
			return
		}
		c.innerStaticOK = false
		c.mode = topDone

	case topPrepExprDone:
		if tok.kind == tokEOF || tok.kind == tokSemi {
			c.mode = topDone
			return
		}
		// Adjacent string literals concatenate in MySQL/MariaDB.
		if tok.kind == tokString && tok.streamed {
			return
		}
		if isCharsetIntroducerTok(tok) {
			c.mode = topPrepExprCharset
			return
		}
		c.innerStaticOK = false
		c.mode = topDone

	case topDeallocPrep:
		if tok.isUnquotedWord("PREPARE") {
			c.mode = topDeallocName
		} else {
			c.mode = topDone
		}

	case topDeallocName:
		if tok.isIdentLike() && !tok.truncated {
			c.res.deallocName = strings.ToLower(tok.val)
		}
		c.mode = topDone

	case topExecArg:
		if tok.isUnquotedWord("IMMEDIATE") {
			c.mode = topExecImmExpr
			return
		}
		if tok.isIdentLike() && !tok.truncated {
			c.res.execName = strings.ToLower(tok.val)
		}
		c.mode = topDone

	case topExecImmExpr:
		if tok.kind == tokString && tok.streamed {
			c.innerStaticOK = true
			c.mode = topExecImmDone
			return
		}
		if isCharsetIntroducerTok(tok) {
			c.mode = topExecImmCharset
			return
		}
		c.innerStaticOK = false
		c.mode = topDone

	case topExecImmCharset:
		if tok.kind == tokString && tok.streamed {
			c.innerStaticOK = true
			c.mode = topExecImmDone
			return
		}
		c.innerStaticOK = false
		c.mode = topDone

	case topExecImmDone:
		if tok.kind == tokEOF || tok.kind == tokSemi || tok.isUnquotedWord("USING") || tok.isUnquotedWord("INTO") {
			c.mode = topDone
			return
		}
		if tok.kind == tokString && tok.streamed {
			return
		}
		if isCharsetIntroducerTok(tok) {
			c.mode = topExecImmCharset
			return
		}
		c.innerStaticOK = false
		c.mode = topDone

	case topDone:
		return
	}
}

// feedServerBytes observes server->client packets in O(1) memory during phaseCommands,
// capturing only small protocol header / OK / EOF packets while skipping row payloads.
func (s *sessionTrackConn) feedServerBytes(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.desynced {
		return
	}

	for len(data) > 0 {
		if s.respHdrPos < pktHeaderLen {
			take := pktHeaderLen - s.respHdrPos
			if take > len(data) {
				take = len(data)
			}
			copy(s.respHdr[s.respHdrPos:], data[:take])
			s.respHdrPos += take
			data = data[take:]
			if s.respHdrPos < pktHeaderLen {
				return
			}
			plen := uint32(s.respHdr[0]) | uint32(s.respHdr[1])<<8 | uint32(s.respHdr[2])<<16
			s.respPayloadLen = plen
			s.respPayloadRem = plen
			isCont := s.respNextContinued
			s.respIsContinued = isCont
			s.respNextContinued = (plen == maxPacketSize)

			// Capture packets only when they can carry OK/EOF/header metadata and fit bounded size.
			s.respCapturing = !isCont && plen > 0 && plen < 64*1024 &&
				s.respState != respSkipCols &&
				s.respState != respPrepareParams &&
				s.respState != respPrepareCols
			if s.respCapturing {
				s.respCaptureBuf = s.respCaptureBuf[:0]
			}
			if plen == 0 {
				s.onServerPacketCompleteLocked(nil, 0, isCont)
				s.respHdrPos = 0
			}
			continue
		}

		take := uint32(len(data))
		if take > s.respPayloadRem {
			take = s.respPayloadRem
		}
		if s.respCapturing {
			// In respSkipRows, only packets starting with 0xfe or 0xff can terminate the resultset.
			if s.respState == respSkipRows && len(s.respCaptureBuf) == 0 && take > 0 && data[0] != 0xfe && data[0] != 0xff {
				s.respCapturing = false
			} else {
				s.respCaptureBuf = append(s.respCaptureBuf, data[:take]...)
			}
		}
		data = data[take:]
		s.respPayloadRem -= take
		if s.respPayloadRem == 0 {
			var captured []byte
			if s.respCapturing {
				captured = s.respCaptureBuf
			}
			s.onServerPacketCompleteLocked(captured, s.respPayloadLen, s.respIsContinued)
			s.respHdrPos = 0
		}
	}
}

func (s *sessionTrackConn) markDesyncedLocked() {
	s.desynced = true
	s.trackTrusted = false
	s.txStateKnown = false
	s.respState = respDesynced
}

func (s *sessionTrackConn) onServerPacketCompleteLocked(pkt []byte, pktLen uint32, isCont bool) {
	if s.desynced || isCont {
		return
	}
	switch s.respState {
	case respIdle:
		// Unexpected unsolicited packet.
		s.markDesyncedLocked()
	case respSingleOK:
		if len(pkt) == 0 {
			s.markDesyncedLocked()
			return
		}
		switch pkt[0] {
		case 0x00:
			_ = s.parseOKPacketLocked(pkt)
			s.respState = respIdle
		case 0xff:
			s.onServerErrorPacketLocked()
			s.respState = respIdle
		default:
			s.markDesyncedLocked()
		}
	case respQueryHeader:
		if len(pkt) == 0 {
			s.markDesyncedLocked()
			return
		}
		switch pkt[0] {
		case 0x00:
			more := s.parseOKPacketLocked(pkt)
			if more {
				s.respState = respQueryHeader
			} else {
				s.respState = respIdle
			}
		case 0xff:
			s.onServerErrorPacketLocked()
			s.respState = respIdle
		case 0xfb:
			// LOCAL INFILE request -> server finishes with one OK/ERR packet after client streams file.
			s.respState = respSingleOK
		default:
			colCount, n, ok := decodeLenEncInt(pkt)
			if !ok || colCount == 0 {
				s.markDesyncedLocked()
				return
			}
			metaFollows := true
			if s.mariaCacheMetadata && n < len(pkt) && pkt[n] == 0x00 {
				metaFollows = false
			}
			if metaFollows {
				s.colsRemaining = colCount
				s.respState = respSkipCols
			} else {
				s.respState = respSkipRows
			}
		}
	case respSkipCols:
		if s.colsRemaining > 0 {
			s.colsRemaining--
		}
		if s.colsRemaining == 0 {
			if s.deprecateEOF {
				s.respState = respSkipRows
			} else {
				s.respState = respColsEOF
			}
		}
	case respColsEOF:
		if len(pkt) > 0 && pkt[0] == 0xfe && pktLen < 9 {
			s.respState = respSkipRows
		} else {
			s.markDesyncedLocked()
		}
	case respSkipRows:
		if len(pkt) == 0 {
			// Normal row (uncaptured) -> continue reading rows.
			return
		}
		if pkt[0] == 0xff {
			s.onServerErrorPacketLocked()
			s.respState = respIdle
			return
		}
		if pkt[0] == 0xfe && pktLen < maxPacketSize {
			var more bool
			if s.deprecateEOF {
				more = s.parseOKPacketLocked(pkt)
			} else if len(pkt) >= 5 {
				status := binary.LittleEndian.Uint16(pkt[3:5])
				if status&statusDBDropped != 0 {
					s.trackTrusted = false
				}
				more = (status & statusMoreResultsExists) != 0
				if !more {
					s.inTrans = (status & (statusInTrans | statusInTransReadOnly)) != 0
					s.txStateKnown = true
				}
			}
			if more {
				s.respState = respQueryHeader
			} else {
				s.respState = respIdle
			}
		}
	case respPrepareHeader:
		if len(pkt) == 0 {
			s.pendingPrepareFlags = preparedCmdFlags{}
			s.markDesyncedLocked()
			return
		}
		if pkt[0] == 0xff {
			s.pendingPrepareFlags = preparedCmdFlags{}
			s.onServerErrorPacketLocked()
			s.respState = respIdle
			return
		}
		if pkt[0] != 0x00 || len(pkt) < 12 {
			s.pendingPrepareFlags = preparedCmdFlags{}
			s.markDesyncedLocked()
			return
		}
		stmtID := binary.LittleEndian.Uint32(pkt[1:5])
		if s.pendingPrepareFlags != (preparedCmdFlags{}) {
			if s.preparedFlags == nil {
				s.preparedFlags = make(map[uint32]preparedCmdFlags)
			}
			s.preparedFlags[stmtID] = s.pendingPrepareFlags
		} else {
			delete(s.preparedFlags, stmtID)
		}
		s.pendingPrepareFlags = preparedCmdFlags{}
		numCols := uint64(binary.LittleEndian.Uint16(pkt[5:7]))
		numParams := uint64(binary.LittleEndian.Uint16(pkt[7:9]))
		s.paramsRemaining = numParams
		s.prepareColsPending = numCols
		if numParams > 0 {
			s.respState = respPrepareParams
		} else if numCols > 0 {
			s.colsRemaining = numCols
			s.respState = respPrepareCols
		} else {
			s.respState = respIdle
		}
	case respPrepareParams:
		if s.paramsRemaining > 0 {
			s.paramsRemaining--
		}
		if s.paramsRemaining == 0 {
			if s.deprecateEOF {
				if s.prepareColsPending > 0 {
					s.colsRemaining = s.prepareColsPending
					s.respState = respPrepareCols
				} else {
					s.respState = respIdle
				}
			} else {
				s.respState = respPrepareParamsEOF
			}
		}
	case respPrepareParamsEOF:
		if len(pkt) > 0 && pkt[0] == 0xfe && pktLen < 9 {
			if s.prepareColsPending > 0 {
				s.colsRemaining = s.prepareColsPending
				s.respState = respPrepareCols
			} else {
				s.respState = respIdle
			}
		} else {
			s.markDesyncedLocked()
		}
	case respPrepareCols:
		if s.colsRemaining > 0 {
			s.colsRemaining--
		}
		if s.colsRemaining == 0 {
			if s.deprecateEOF {
				s.respState = respIdle
			} else {
				s.respState = respPrepareColsEOF
			}
		}
	case respPrepareColsEOF:
		if len(pkt) > 0 && pkt[0] == 0xfe && pktLen < 9 {
			s.respState = respIdle
		} else {
			s.markDesyncedLocked()
		}
	}
}

func (s *sessionTrackConn) onServerErrorPacketLocked() {
	s.txStateKnown = false
	// An ERR packet cannot carry post-exit SESSION_TRACK_SCHEMA or SYSVAR changes.
	// If a multi-result command / CALL / EXECUTE failed (including after an intermediate in-routine
	// SESSION_TRACK_SCHEMA("") from a cross-DB procedure or a tracking-var change before SIGNAL),
	// discard any tentative schema update and mark the current DB unknown (and tracking untrusted
	// for CALL/EXECUTE) rather than publishing transient in-routine state as final.
	if s.cmdHasPendingSchema || s.cmdSawMoreResults || s.cmdIsCallOrExec {
		s.currentDB = ""
		s.dbKnown = false
	}
	if s.cmdIsCallOrExec {
		s.trackTrusted = false
		s.revokeStateChangeLocked()
		s.sqlModeTracked = false
		s.needsControlVerify = false
	}
	s.resetCmdFlagsLocked()
}

// parseOKPacketLocked parses a MySQL/MariaDB OK (0x00) or EOF-OK (0xfe with CLIENT_DEPRECATE_EOF) packet,
// updating tracked schema, sql_mode, and session-track guard trust state. Returns true if SERVER_STATUS_MORE_RESULTS_EXISTS.
func (s *sessionTrackConn) parseOKPacketLocked(pkt []byte) bool {
	if len(pkt) < 7 {
		return false
	}
	pos := 1
	_, n1, ok := decodeLenEncInt(pkt[pos:])
	if !ok {
		return false
	}
	pos += n1
	_, n2, ok := decodeLenEncInt(pkt[pos:])
	if !ok {
		return false
	}
	pos += n2
	if pos+4 > len(pkt) {
		return false
	}
	status := binary.LittleEndian.Uint16(pkt[pos : pos+2])
	pos += 4 // status_flags(2) + warnings(2)
	more := (status & statusMoreResultsExists) != 0
	if more {
		s.cmdSawMoreResults = true
	}

	if s.sessionTrackNegotiated && pos < len(pkt) {
		// info [lenenc string]
		_, infoN, ok := decodeLenEncString(pkt[pos:])
		if !ok {
			if status&statusSessionStateChanged != 0 {
				s.trackTrusted = false
				s.revokeStateChangeLocked()
			}
		} else {
			pos += infoN
			if status&statusSessionStateChanged != 0 {
				if pos >= len(pkt) {
					s.trackTrusted = false
					s.revokeStateChangeLocked()
				} else if rawChanges, _, ok := decodeLenEncString(pkt[pos:]); !ok {
					s.trackTrusted = false
					s.revokeStateChangeLocked()
				} else {
					if len(rawChanges) == 0 {
						// Both MySQL 8.4 and MariaDB 11.4 emit statusSessionStateChanged with empty changes
						// when a routine disables session_track_state_change and resets session_track_system_variables.
						s.cmdSawStateChange = true
					}
					cp := 0
					for cp < len(rawChanges) {
						changeType := rawChanges[cp]
						cp++
						changeData, cn, ok := decodeLenEncString(rawChanges[cp:])
						if !ok {
							s.trackTrusted = false
							s.revokeStateChangeLocked()
							break
						}
						cp += cn
						switch changeType {
						case sessionTrackSchema:
							schemaName, _, ok := decodeLenEncString(changeData)
							if ok {
								// Buffer until the command's final OK (!more) so intermediate in-routine
								// schema transitions from cross-DB procedures are never committed as final.
								s.cmdPendingSchema = string(schemaName)
								s.cmdHasPendingSchema = true
							} else {
								s.trackTrusted = false
								s.revokeStateChangeLocked()
							}
						case sessionTrackStateChange:
							s.cmdSawStateChange = true
						case sessionTrackSysVars:
							kBytes, kn, ok1 := decodeLenEncString(changeData)
							if ok1 {
								vBytes, _, ok2 := decodeLenEncString(changeData[kn:])
								if ok2 {
									k := strings.ToLower(strings.TrimSpace(string(kBytes)))
									v := strings.TrimSpace(string(vBytes))
									switch k {
									case "session_track_schema":
										if isMySQLBoolOn(v) {
											s.cmdSawTrackSchemaOK = true
										} else {
											s.trackTrusted = false
											s.revokeStateChangeLocked()
											s.cmdSawExplicitTrackDisable = true
										}
									case "session_track_state_change":
										if isMySQLBoolOn(v) {
											s.cmdSawTrackStateChangeOK = true
										} else {
											s.stateChangeVarOn = false
											s.syncStateChangeTrustedLocked()
											s.cmdSawExplicitStateChangeOff = true
										}
									case "session_track_system_variables":
										if sysVarListTracksSchemaGuard(v) {
											s.cmdSawGuardSysVarsOK = true
										} else {
											s.trackTrusted = false
											s.revokeStateChangeLocked()
											s.sqlModeTracked = false
											s.cmdSawExplicitTrackDisable = true
										}
										if sysVarListContains(v, "session_track_state_change") {
											s.cmdSawStateChangeWatchOK = true
										} else {
											s.cmdSawStateChangeWatchDropped = true
											s.stateChangeWatched = false
											s.stateChangeVarOn = false
											s.syncStateChangeTrustedLocked()
										}
										if !sysVarListContains(v, "sql_mode") {
											s.sqlModeTracked = false
										}
									case "sql_mode":
										s.sqlMode = v
									}
								}
							}
						}
					}
				}
			}
		}
	} else if s.sessionTrackNegotiated && status&statusSessionStateChanged != 0 {
		s.trackTrusted = false
		s.revokeStateChangeLocked()
	}

	if !more {
		s.inTrans = (status & (statusInTrans | statusInTransReadOnly)) != 0
		s.txStateKnown = true
		// MySQL/MariaDB omits the SYSVAR notification whenever SET session_track_system_variables
		// removes session_track_system_variables from the new watch list (e.g. = DEFAULT / '' / 'autocommit').
		// Revoke trust whenever a SET touched session_track_system_variables or session_track_schema
		// without an accompanying OK-packet SYSVAR confirming the guard remains active.
		if s.cmdTouchesTrackSysVars && !s.cmdSawGuardSysVarsOK {
			s.trackTrusted = false
			s.revokeStateChangeLocked()
			s.sqlModeTracked = false
		}
		if s.cmdTouchesTrackSysVars && s.cmdSawGuardSysVarsOK && !s.cmdSawStateChangeWatchOK {
			s.stateChangeWatched = false
			s.stateChangeVarOn = false
			s.syncStateChangeTrustedLocked()
		}
		if s.cmdTouchesTrackSchema && !s.cmdSawTrackSchemaOK {
			s.trackTrusted = false
			s.revokeStateChangeLocked()
		}
		if s.cmdTouchesTrackStateChange && !s.cmdSawTrackStateChangeOK {
			s.stateChangeVarOn = false
			s.syncStateChangeTrustedLocked()
		}
		if s.cmdIsCallOrExec {
			if s.cmdExecBenignStatic {
				// Statically proven benign SQL-level EXECUTE (e.g. EXECUTE of 'SET @x = 1' or read-only SELECT):
				// no tracking sysvars were assigned on the LHS.
			} else if s.cmdSawExplicitTrackDisable {
				s.trackTrusted = false
				s.revokeStateChangeLocked()
				s.sqlModeTracked = false
			} else if s.cmdIsSQLExecute && s.cmdSawGuardSysVarsOK &&
				(!s.cmdTouchesTrackSchema || s.cmdSawTrackSchemaOK) {
				// Single-statement SQL EXECUTE confirmed guard sysvars remain active via SYSVAR.
			} else if s.cmdIsSQLExecute && s.cmdTouchesTrackStateChange &&
				!s.cmdTouchesTrackSysVars && !s.cmdTouchesTrackSchema &&
				s.cmdSawTrackStateChangeOK && !s.cmdSawExplicitStateChangeOff {
				// Single-statement SQL EXECUTE confirmed session_track_state_change = ON via SYSVAR.
			} else if !s.stateChangeTrusted || s.cmdSawExplicitStateChangeOff || s.cmdSawStateChange {
				// CALL or non-benign EXECUTE either lacked active session_track_state_change proof or
				// reported a session state change without confirming guard SYSVARs. Fail closed on
				// continuous tracking trust (allowing optional zero-impact control-conn verification
				// when no explicit disabling SYSVAR was seen).
				s.trackTrusted = false
				s.revokeStateChangeLocked()
				s.sqlModeTracked = false
				if !(s.cmdTouchesTrackSysVars && !s.cmdSawGuardSysVarsOK) &&
					!(s.cmdTouchesTrackSchema && !s.cmdSawTrackSchemaOK) {
					s.needsControlVerify = true
				}
			}
		}
		if s.trackTrusted {
			if s.cmdSawStateChangeWatchOK && !s.cmdSawStateChangeWatchDropped {
				s.stateChangeWatched = true
			}
			if s.cmdSawTrackStateChangeOK && !s.cmdSawExplicitStateChangeOff {
				s.stateChangeVarOn = true
			}
			if s.cmdSawExplicitStateChangeOff {
				s.stateChangeVarOn = false
			}
			s.syncStateChangeTrustedLocked()
			// If session_track_state_change just re-entered the watch list after an observability gap
			// without a direct SYSVAR proving it is ON (and it was not explicitly turned OFF), schedule
			// a zero-side-effect self-echo SET to obtain the authoritative live SYSVAR from the server.
			if !s.cmdInitialStateChangeWatched && s.stateChangeWatched &&
				!s.stateChangeVarOn && !s.cmdSawExplicitStateChangeOff &&
				(!s.cmdIsCallOrExec || s.cmdIsSQLExecute) {
				s.needsStateChangeEcho = true
			} else {
				s.needsStateChangeEcho = false
			}
		} else {
			s.revokeStateChangeLocked()
		}
		if s.cmdHasPendingSchema {
			s.currentDB = s.cmdPendingSchema
			s.dbKnown = true
			s.schemaSeq++
		}
		if s.pendingSQLPrepName != "" {
			if s.sqlPreparedFlags == nil {
				s.sqlPreparedFlags = make(map[string]sqlPreparedEntry)
			}
			if _, exists := s.sqlPreparedFlags[s.pendingSQLPrepName]; !exists && len(s.sqlPreparedFlags) >= maxSQLPreparedEntries {
				var oldestKey string
				var oldestOrder uint64
				first := true
				for k, v := range s.sqlPreparedFlags {
					if first || v.order < oldestOrder {
						oldestKey = k
						oldestOrder = v.order
						first = false
					}
				}
				if !first {
					delete(s.sqlPreparedFlags, oldestKey)
				}
			}
			s.sqlPreparedOrder++
			s.sqlPreparedFlags[s.pendingSQLPrepName] = sqlPreparedEntry{
				flags:             s.pendingSQLPrepFlags,
				staticBenignState: s.pendingSQLPrepStaticBenign,
				order:             s.sqlPreparedOrder,
			}
		}
		if s.pendingSQLDeallocName != "" {
			delete(s.sqlPreparedFlags, s.pendingSQLDeallocName)
		}
		s.resetCmdFlagsLocked()
	}

	return more
}

func isMySQLBoolOn(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "1" || v == "on" || v == "true"
}

func sysVarListContains(raw, lowerVar string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "*" {
		return true
	}
	for _, part := range strings.Split(trimmed, ",") {
		if strings.ToLower(strings.TrimSpace(part)) == lowerVar {
			return true
		}
	}
	return false
}

func sysVarListTracksSchemaGuard(raw string) bool {
	return sysVarListContains(raw, "session_track_schema") &&
		sysVarListContains(raw, "session_track_system_variables")
}

func hasSQLMode(sqlMode, upperMode string) bool {
	for _, part := range strings.Split(sqlMode, ",") {
		if strings.EqualFold(strings.TrimSpace(part), upperMode) {
			return true
		}
	}
	return false
}

func (s *sessionTrackConn) Close() error                  { return s.getWireConn().Close() }
func (s *sessionTrackConn) LocalAddr() net.Addr           { return s.getWireConn().LocalAddr() }
func (s *sessionTrackConn) RemoteAddr() net.Addr          { return s.getWireConn().RemoteAddr() }
func (s *sessionTrackConn) SetDeadline(t time.Time) error { return s.getWireConn().SetDeadline(t) }
func (s *sessionTrackConn) SetReadDeadline(t time.Time) error {
	return s.getWireConn().SetReadDeadline(t)
}
func (s *sessionTrackConn) SetWriteDeadline(t time.Time) error {
	return s.getWireConn().SetWriteDeadline(t)
}

func readRawMySQLPacket(r io.Reader) ([]byte, error) {
	var hdr [pktHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	plen := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	pkt := make([]byte, pktHeaderLen+plen)
	copy(pkt[:pktHeaderLen], hdr[:])
	if plen > 0 {
		if _, err := io.ReadFull(r, pkt[pktHeaderLen:]); err != nil {
			return nil, err
		}
	}
	return pkt, nil
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func encodeMySQLPacket(seq byte, payload []byte) []byte {
	n := len(payload)
	pkt := make([]byte, pktHeaderLen+n)
	pkt[0] = byte(n)
	pkt[1] = byte(n >> 8)
	pkt[2] = byte(n >> 16)
	pkt[3] = seq
	copy(pkt[pktHeaderLen:], payload)
	return pkt
}

func encodeLenEncInt(v uint64) []byte {
	switch {
	case v < 251:
		return []byte{byte(v)}
	case v < 1<<16:
		return []byte{0xfc, byte(v), byte(v >> 8)}
	case v < 1<<24:
		return []byte{0xfd, byte(v), byte(v >> 8), byte(v >> 16)}
	default:
		var b [9]byte
		b[0] = 0xfe
		binary.LittleEndian.PutUint64(b[1:], v)
		return b[:]
	}
}

func decodeLenEncInt(b []byte) (uint64, int, bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	switch b[0] {
	case 0xfb:
		return 0, 1, false
	case 0xfc:
		if len(b) < 3 {
			return 0, 0, false
		}
		return uint64(binary.LittleEndian.Uint16(b[1:3])), 3, true
	case 0xfd:
		if len(b) < 4 {
			return 0, 0, false
		}
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16, 4, true
	case 0xfe:
		if len(b) < 9 {
			return 0, 0, false
		}
		return binary.LittleEndian.Uint64(b[1:9]), 9, true
	default:
		return uint64(b[0]), 1, true
	}
}

func decodeLenEncString(b []byte) ([]byte, int, bool) {
	n, hdrLen, ok := decodeLenEncInt(b)
	if !ok {
		return nil, 0, false
	}
	end := hdrLen + int(n)
	if int(n) < 0 || end > len(b) || end < hdrLen {
		return nil, 0, false
	}
	return b[hdrLen:end], end, true
}
