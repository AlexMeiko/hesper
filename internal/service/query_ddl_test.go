package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	"hesper/internal/dto"
	"hesper/internal/entity"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/sqlsplit"
)

// pgSimOpener simulates PostgreSQL session-per-database semantics in pure unit tests:
//   - Tracks live open connections per database.
//   - Rejects plain DROP DATABASE with SQLSTATE 55006 if any other connection is open on that DB,
//     or if the executing connection itself is connected to that DB.
//   - Allows injecting custom Exec errors (e.g. mid-tx error or 55006).
//   - Allows native PG DROP DATABASE ... WITH (FORCE).
//   - Rejects connections to dropped databases with SQLSTATE 3D000.
type pgSimOpener struct {
	mu            sync.Mutex
	serverVersion string
	dbs           map[string]bool
	openPerDB     map[string]int
	execLog       []string
	customExecErr func(sql string) *dto.AppError
}

func newPGSimOpener(serverVersion string, dbs ...string) *pgSimOpener {
	m := make(map[string]bool, len(dbs))
	for _, db := range dbs {
		m[db] = true
	}
	return &pgSimOpener{
		serverVersion: serverVersion,
		dbs:           m,
		openPerDB:     make(map[string]int),
	}
}

func (o *pgSimOpener) Type() dto.EngineType { return dto.EnginePostgres }

func (o *pgSimOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	db := cfg.Database
	if db == "" {
		db = "postgres"
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.dbs[db] {
		return nil, &dto.AppError{
			Code:     dto.ErrInternal,
			Message:  `PostgreSQL 错误 (3D000): database "` + db + `" does not exist`,
			SQLState: "3D000",
		}
	}
	o.openPerDB[db]++
	return &pgSimConn{
		opener:   o,
		dbName:   db,
		schema:   "public",
		readOnly: cfg.ReadOnly,
	}, nil
}

func (o *pgSimOpener) openCount(db string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.openPerDB[db]
}

type pgSimConn struct {
	mu       sync.Mutex
	opener   *pgSimOpener
	dbName   string
	schema   string
	readOnly bool
	closed   bool
}

func (c *pgSimConn) Ping(_ context.Context) error { return nil }

func (c *pgSimConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	db := c.dbName
	c.mu.Unlock()

	c.opener.mu.Lock()
	if c.opener.openPerDB[db] > 0 {
		c.opener.openPerDB[db]--
	}
	c.opener.mu.Unlock()
	return nil
}

func (c *pgSimConn) ServerFact(_ context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{
		DetectedType:  dto.EnginePostgres,
		ServerVersion: c.opener.serverVersion,
		CurrentDB:     c.dbName,
		CurrentSchema: c.schema,
		ServerConnID:  "1001",
	}, nil
}

func (c *pgSimConn) Dialect() dto.EngineType { return dto.EnginePostgres }

func (c *pgSimConn) Capabilities(_ string) dto.Capabilities {
	return dto.Capabilities{
		HasDatabases:       true,
		HasSchemas:         true,
		SwitchDBReconnects: true,
		DDLTransactional:   true,
		SupportsViews:      true,
		SupportsSequences:  true,
	}
}

func (c *pgSimConn) ResetWireTracker()              {}
func (c *pgSimConn) WriteSent() bool                { return false }
func (c *pgSimConn) WriteSentWithoutResponse() bool { return false }

func (c *pgSimConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	if ae, ok := err.(*dto.AppError); ok {
		return ae
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}

func (c *pgSimConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.opener.mu.Lock()
	c.opener.execLog = append(c.opener.execLog, stmt.SQL)
	fn := c.opener.customExecErr
	c.opener.mu.Unlock()
	if fn != nil {
		if err := fn(stmt.SQL); err != nil {
			return nil, err
		}
	}
	return &pgSimStream{}, nil
}

func (c *pgSimConn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.opener.mu.Lock()
	defer c.opener.mu.Unlock()
	c.opener.execLog = append(c.opener.execLog, stmt.SQL)

	if c.opener.customExecErr != nil {
		if err := c.opener.customExecErr(stmt.SQL); err != nil {
			return driver.ExecFact{}, err
		}
	}

	ddl := sqlsplit.InspectDDL(stmt.SQL, sqlsplit.DialectPostgres)
	if ddl.IsDropDB && ddl.TargetName != "" {
		if c.dbName == ddl.TargetName {
			return driver.ExecFact{}, &dto.AppError{
				Code:     dto.ErrInternal,
				Message:  "PostgreSQL 错误 (55006): cannot drop the currently open database",
				SQLState: "55006",
			}
		}
		if !ddl.HasForce && c.opener.openPerDB[ddl.TargetName] > 0 {
			return driver.ExecFact{}, &dto.AppError{
				Code:     dto.ErrInternal,
				Message:  `PostgreSQL 错误 (55006): database "` + ddl.TargetName + `" is being accessed by other users`,
				Detail:   "There are 2 other sessions using the database.",
				SQLState: "55006",
			}
		}
		delete(c.opener.dbs, ddl.TargetName)
	}
	return driver.ExecFact{AffectedRows: 0}, nil
}

// MetaInspector methods for ListDatabases fallback test
func (c *pgSimConn) ListDatabases(_ context.Context) ([]dto.DatabaseInfo, error) {
	c.opener.mu.Lock()
	defer c.opener.mu.Unlock()
	out := make([]dto.DatabaseInfo, 0, len(c.opener.dbs))
	for name := range c.opener.dbs {
		out = append(out, dto.DatabaseInfo{Name: name})
	}
	return out, nil
}
func (c *pgSimConn) ListSchemas(_ context.Context, _ string) ([]string, error) {
	return []string{"public"}, nil
}
func (c *pgSimConn) ListTables(_ context.Context, _, _ string) ([]dto.TableSummary, error) {
	return nil, nil
}
func (c *pgSimConn) ListViews(_ context.Context, _, _ string) ([]dto.ObjectSummary, error) {
	return nil, nil
}
func (c *pgSimConn) GetTableDetail(_ context.Context, _, _, _ string) (*dto.TableDetail, error) {
	return nil, nil
}
func (c *pgSimConn) GetTableDDL(_ context.Context, _, _, _ string) (string, error) { return "", nil }
func (c *pgSimConn) InspectTableEditability(_ context.Context, _, _, _ string, _ bool) (dto.TableEditability, error) {
	return dto.TableEditability{}, nil
}
func (c *pgSimConn) FetchCompletionCatalog(_ context.Context, _, _ string) (*dto.CompletionCatalog, error) {
	return nil, nil
}
func (c *pgSimConn) CurrentSchemaLive(_ context.Context) (string, error) {
	return "public", nil
}

type pgSimStream struct{}

func (s *pgSimStream) Columns() []dto.ColumnMeta {
	return []dto.ColumnMeta{{Name: "ok", Kind: dto.KindBool}}
}
func (s *pgSimStream) Next(_ driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	return nil, false, nil
}
func (s *pgSimStream) Close() error { return nil }

// mysqlSimOpener simulates MySQL unknown-database (1049) & RENAME TABLE behavior in pure unit tests.
type mysqlSimOpener struct {
	mu  sync.Mutex
	dbs map[string]bool
}

func newMySQLSimOpener(dbs ...string) *mysqlSimOpener {
	m := map[string]bool{"information_schema": true}
	for _, db := range dbs {
		m[db] = true
	}
	return &mysqlSimOpener{dbs: m}
}

func (o *mysqlSimOpener) Type() dto.EngineType { return dto.EngineMySQL }

func (o *mysqlSimOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if cfg.Database != "" && !o.dbs[cfg.Database] {
		return nil, &dto.AppError{
			Code:     dto.ErrInternal,
			Message:  "数据库错误 (1049): Unknown database '" + cfg.Database + "'",
			Detail:   "Unknown database '" + cfg.Database + "'",
			SQLState: "42000",
		}
	}
	return &mysqlSimConn{opener: o, dbName: cfg.Database}, nil
}

type mysqlSimConn struct {
	opener *mysqlSimOpener
	dbName string
}

func (c *mysqlSimConn) Ping(_ context.Context) error { return nil }
func (c *mysqlSimConn) Close() error                 { return nil }
func (c *mysqlSimConn) Dialect() dto.EngineType      { return dto.EngineMySQL }
func (c *mysqlSimConn) ResetWireTracker()            {}
func (c *mysqlSimConn) WriteSent() bool              { return false }
func (c *mysqlSimConn) WriteSentWithoutResponse() bool {
	return false
}
func (c *mysqlSimConn) ServerFact(_ context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{
		DetectedType:  dto.EngineMySQL,
		ServerVersion: "8.4.0",
		CurrentDB:     c.dbName,
		ServerConnID:  "42",
	}, nil
}
func (c *mysqlSimConn) Capabilities(_ string) dto.Capabilities {
	return dto.Capabilities{HasDatabases: true, SupportsViews: true}
}
func (c *mysqlSimConn) ClassifyError(err error, _ bool) *dto.AppError {
	if ae, ok := err.(*dto.AppError); ok {
		return ae
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mysqlSimConn) Query(_ context.Context, _ driver.BoundStatement) (driver.RowStream, error) {
	return &pgSimStream{}, nil
}
func (c *mysqlSimConn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	ddl := sqlsplit.InspectDDL(stmt.SQL, sqlsplit.DialectMySQL)
	if ddl.IsDropDB && ddl.TargetName != "" {
		c.opener.mu.Lock()
		delete(c.opener.dbs, ddl.TargetName)
		c.opener.mu.Unlock()
	}
	return driver.ExecFact{}, nil
}
func (c *mysqlSimConn) ListDatabases(_ context.Context) ([]dto.DatabaseInfo, error) {
	c.opener.mu.Lock()
	defer c.opener.mu.Unlock()
	out := make([]dto.DatabaseInfo, 0, len(c.opener.dbs))
	for name := range c.opener.dbs {
		out = append(out, dto.DatabaseInfo{Name: name})
	}
	return out, nil
}
func (c *mysqlSimConn) ListSchemas(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (c *mysqlSimConn) ListTables(_ context.Context, _, _ string) ([]dto.TableSummary, error) {
	return nil, nil
}
func (c *mysqlSimConn) ListViews(_ context.Context, _, _ string) ([]dto.ObjectSummary, error) {
	return nil, nil
}
func (c *mysqlSimConn) GetTableDetail(_ context.Context, _, _, _ string) (*dto.TableDetail, error) {
	return nil, nil
}
func (c *mysqlSimConn) GetTableDDL(_ context.Context, _, _, _ string) (string, error) {
	return "", nil
}
func (c *mysqlSimConn) InspectTableEditability(_ context.Context, _, _, _ string, _ bool) (dto.TableEditability, error) {
	return dto.TableEditability{}, nil
}
func (c *mysqlSimConn) FetchCompletionCatalog(_ context.Context, _, _ string) (*dto.CompletionCatalog, error) {
	return nil, nil
}

func newPGSimFixture(t *testing.T, serverVersion, defaultDB string, dbs ...string) (*service.QueryService, *service.SchemaService, *session.Manager, *pgSimOpener) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	for _, c := range []entity.ConnectionEntity{
		{ID: "pg-dev", Name: "PG Dev", Driver: string(dto.EnginePostgres), EnvColor: "green", ConfigJSON: "{}"},
		{ID: "pg-ro", Name: "PG RO", Driver: string(dto.EnginePostgres), EnvColor: "green", ReadOnly: true, ConfigJSON: "{}"},
	} {
		if err := repo.UpsertConnection(ctx, c); err != nil {
			t.Fatalf("save conn %s: %v", c.ID, err)
		}
	}

	opener := newPGSimOpener(serverVersion, dbs...)
	reg := driver.NewRegistry()
	reg.Register(opener)

	sessMgr := session.NewManager(reg, func(_ context.Context, connID, overrideDB string) (driver.ResolvedConfig, error) {
		db := overrideDB
		if db == "" {
			db = defaultDB
		}
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EnginePostgres,
			Database:     db,
			ReadOnly:     connID == "pg-ro",
		}, nil
	})
	t.Cleanup(sessMgr.CloseAll)

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
	t.Cleanup(resMgr.CloseAll)

	return service.NewQueryService(sessMgr, resMgr, repo), service.NewSchemaService(sessMgr), sessMgr, opener
}

func TestPGDropDatabase_AutoReleasesTrackAMetaPoolAndFallsBackListDatabases(t *testing.T) {
	ctx := context.Background()
	// Even when defaultDB itself is the DB being dropped, Track A pool must be evicted and ListDatabases must fall back to postgres!
	qSvc, sSvc, _, _ := newPGSimFixture(t, "16.4", "blue_m2", "postgres", "blue_m2")

	// Simulate user clicking & expanding blue_m2 in Explorer (warms both default "" and explicit "blue_m2" metaPools).
	if _, err := sSvc.ListDatabases(ctx, "pg-dev"); err != nil {
		t.Fatalf("initial ListDatabases failed: %v", err)
	}
	if _, err := sSvc.ListSchemas(ctx, "pg-dev", "blue_m2"); err != nil {
		t.Fatalf("ListSchemas blue_m2 failed: %v", err)
	}

	// Execute DROP DATABASE from a query tab connected to postgres: must succeed on the FIRST attempt!
	resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-1",
		ExecID:       "e1",
		ConnectionID: "pg-dev",
		Database:     "postgres",
		SQL:          `DROP DATABASE "blue_m2";`,
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("ExecuteSQL error: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("expected DROP DATABASE to succeed after auto-evicting Track A metaPools, got error: %+v", resp.Error)
	}
	if resp.SchemaChanges == nil || !resp.SchemaChanges.DatabasesChanged || len(resp.SchemaChanges.DroppedDatabases) != 1 || resp.SchemaChanges.DroppedDatabases[0] != "blue_m2" {
		t.Fatalf("unexpected SchemaChanges: %+v", resp.SchemaChanges)
	}

	// Subsequent ListDatabases must recover from 3D000 on dropped defaultDB by falling back to "postgres".
	dbs, err := sSvc.ListDatabases(ctx, "pg-dev")
	if err != nil {
		t.Fatalf("ListDatabases after dropping defaultDB failed: %v", err)
	}
	if len(dbs) != 1 || dbs[0].Name != "postgres" {
		t.Fatalf("expected only postgres remaining, got %+v", dbs)
	}
}

func TestPGDropDatabase_AmbiguousTargetNeverEvictsWrongDB(t *testing.T) {
	ctx := context.Background()
	// Innocent DB "u" exists alongside Unicode-escaped target!
	qSvc, sSvc, _, opener := newPGSimFixture(t, "16.4", "postgres", "postgres", "u", "foo")

	// Warm Track A metaPool on innocent DB "u".
	if _, err := sSvc.ListSchemas(ctx, "pg-dev", "u"); err != nil {
		t.Fatalf("warm u metaPool: %v", err)
	}
	if opener.openCount("u") != 1 {
		t.Fatalf("expected 1 open Track A conn on u, got %d", opener.openCount("u"))
	}

	// Simulate PG returning 55006 for DROP DATABASE U&"foo"
	opener.customExecErr = func(sql string) *dto.AppError {
		return &dto.AppError{
			Code:     dto.ErrInternal,
			Message:  `PostgreSQL 错误 (55006): database "foo" is being accessed by other users`,
			Detail:   "There are 1 other session using the database.",
			SQLState: "55006",
		}
	}

	resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-u", ExecID: "e1", ConnectionID: "pg-dev", Database: "postgres",
		SQL: `DROP DATABASE U&"foo";`, RunMode: "all",
	})
	if err != nil {
		t.Fatalf("ExecuteSQL error: %v", err)
	}
	// MUST NOT have evicted innocent DB "u"'s metaPool!
	if opener.openCount("u") != 1 {
		t.Fatalf("ambiguous U&\"foo\" must NOT close innocent DB 'u' metaPool, openCount(u)=%d", opener.openCount("u"))
	}
	// Original PG error must be returned verbatim.
	if resp.Error == nil || resp.Error.SQLState != "55006" {
		t.Fatalf("expected original SQLSTATE 55006 error, got %+v", resp.Error)
	}
}

func TestPGDropDatabase_OtherTabHeldReturnsRaw55006WithoutDisconnecting(t *testing.T) {
	ctx := context.Background()

	t.Run("evicts_track_a_only_and_leaves_other_tabs_intact", func(t *testing.T) {
		qSvc, sSvc, sessMgr, opener := newPGSimFixture(t, "16.4", "postgres", "postgres", "blue_m2")

		// Warm Track A metaPool on blue_m2 AND open two Track B query tabs (idle + in-tx).
		if _, err := sSvc.ListSchemas(ctx, "pg-dev", "blue_m2"); err != nil {
			t.Fatalf("warm blue_m2 metaPool: %v", err)
		}
		if _, err := qSvc.OpenTabSession(ctx, "tab-idle", "pg-dev", "blue_m2", "public"); err != nil {
			t.Fatalf("open tab-idle: %v", err)
		}
		if _, err := qSvc.OpenTabSession(ctx, "tab-tx", "pg-dev", "blue_m2", "public"); err != nil {
			t.Fatalf("open tab-tx: %v", err)
		}
		if _, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "tab-tx", ExecID: "e-tx", ConnectionID: "pg-dev", Database: "blue_m2", SQL: "BEGIN;", RunMode: "all",
		}); err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		if opener.openCount("blue_m2") != 3 {
			t.Fatalf("expected 3 open conns on blue_m2 (1 Track A + 2 Track B), got %d", opener.openCount("blue_m2"))
		}

		// Plain DROP DATABASE evicts Track A metaPool ONLY, never disconnects other Track B tabs,
		// and returns PostgreSQL's original SQLSTATE 55006 error verbatim.
		resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "tab-main", ExecID: "e-drop", ConnectionID: "pg-dev", Database: "postgres", SQL: "DROP DATABASE blue_m2;", RunMode: "all",
		})
		if err != nil {
			t.Fatalf("ExecuteSQL error: %v", err)
		}
		if resp.Error == nil || resp.Error.SQLState != "55006" {
			t.Fatalf("expected raw SQLSTATE 55006 error, got %+v", resp.Error)
		}
		if resp.SchemaChanges != nil {
			t.Fatalf("failed DROP DATABASE must not emit SchemaChanges, got %+v", resp.SchemaChanges)
		}
		if opener.openCount("blue_m2") != 2 {
			t.Fatalf("expected Track A metaPool evicted leaving only 2 Track B tabs, got %d", opener.openCount("blue_m2"))
		}
		if tabIdle, _ := sessMgr.GetTabSession("tab-idle"); tabIdle.State() != dto.SessionAliveIdle {
			t.Fatalf("tab-idle must remain SessionAliveIdle, got %s", tabIdle.State())
		}
		if tabTx, _ := sessMgr.GetTabSession("tab-tx"); tabTx.State() != dto.SessionAliveInTx {
			t.Fatalf("tab-tx must remain SessionAliveInTx, got %s", tabTx.State())
		}
	})

	t.Run("dropping_current_tab_db_returns_raw_55006", func(t *testing.T) {
		qSvc, _, _, _ := newPGSimFixture(t, "16.4", "postgres", "postgres", "self_db")
		resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "tab-self", ExecID: "e1", ConnectionID: "pg-dev", Database: "self_db", SQL: "DROP DATABASE self_db;", RunMode: "all",
		})
		if err != nil {
			t.Fatalf("ExecuteSQL error: %v", err)
		}
		if resp.Error == nil || resp.Error.SQLState != "55006" || !strings.Contains(resp.Error.Message, "cannot drop the currently open database") {
			t.Fatalf("expected raw 55006 cannot drop currently open database error, got %+v", resp.Error)
		}
	})
}

func TestPGTransactionalDDLAndSavepointRollback(t *testing.T) {
	ctx := context.Background()
	qSvc, _, _, opener := newPGSimFixture(t, "16.4", "postgres", "postgres")

	// 1. BEGIN + CREATE TABLE + SAVEPOINT + ROLLBACK TO SAVEPOINT -> stays InTx & keeps pending DDL until COMMIT!
	r1, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-tx", ExecID: "e1", ConnectionID: "pg-dev", Database: "postgres", Schema: "public",
		SQL: "BEGIN; CREATE TABLE keep_tbl (id int); SAVEPOINT sp1; CREATE TABLE scratch_tbl (id int); ROLLBACK TO SAVEPOINT sp1;", RunMode: "all",
	})
	if err != nil || r1.Error != nil {
		t.Fatalf("savepoint batch failed: err=%v respErr=%+v", err, r1.Error)
	}
	if r1.SessionState != dto.SessionAliveInTx {
		t.Fatalf("ROLLBACK TO SAVEPOINT must keep SessionAliveInTx, got %s", r1.SessionState)
	}
	if r1.SchemaChanges != nil {
		t.Fatalf("expected no SchemaChanges before COMMIT, got %+v", r1.SchemaChanges)
	}

	// 2. COMMIT -> transitions to idle AND flushes pending DDL!
	r2, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-tx", ExecID: "e2", ConnectionID: "pg-dev", Database: "postgres", Schema: r1.CurrentSchema,
		SQL: "COMMIT;", RunMode: "all",
	})
	if err != nil || r2.Error != nil {
		t.Fatalf("COMMIT failed: err=%v respErr=%+v", err, r2.Error)
	}
	if r2.SessionState != dto.SessionAliveIdle {
		t.Fatalf("expected SessionAliveIdle after COMMIT, got %s", r2.SessionState)
	}
	if r2.SchemaChanges == nil || len(r2.SchemaChanges.ChangedObjects) != 1 || r2.SchemaChanges.ChangedObjects[0].Database != "postgres" || r2.SchemaChanges.ChangedObjects[0].Schema != "public" {
		t.Fatalf("expected ChangedObjects=[postgres.public] on COMMIT after ROLLBACK TO SAVEPOINT, got %+v", r2.SchemaChanges)
	}

	// 3. Error inside tx (FailedTx) recovered by ROLLBACK TO sp1 -> restores InTx and COMMIT still flushes pre-savepoint DDL!
	opener.customExecErr = func(sql string) *dto.AppError {
		if strings.Contains(sql, "BOOM") {
			return &dto.AppError{Code: dto.ErrInternal, Message: "division by zero", SQLState: "22012"}
		}
		return nil
	}
	r3, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-tx", ExecID: "e3", ConnectionID: "pg-dev", Database: "postgres", Schema: "public",
		SQL: "BEGIN; CREATE TABLE survived_tbl (id int); SAVEPOINT sp2; SELECT BOOM;", RunMode: "all",
	})
	if err != nil || r3.Error == nil || r3.SessionState != dto.SessionAliveFailedTx {
		t.Fatalf("expected FailedTx after mid-tx error, err=%v state=%s", err, r3.SessionState)
	}
	opener.customExecErr = nil
	r4, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-tx", ExecID: "e4", ConnectionID: "pg-dev", Database: "postgres", Schema: r3.CurrentSchema,
		ExpectedContextVersion: r3.ContextVersion,
		SQL:                    "ROLLBACK TO sp2;", RunMode: "all",
	})
	if err != nil || r4.Error != nil || r4.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected ROLLBACK TO sp2 to recover SessionAliveInTx, err=%v respErr=%+v state=%s", err, r4.Error, r4.SessionState)
	}
	r5, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-tx", ExecID: "e5", ConnectionID: "pg-dev", Database: "postgres", Schema: r4.CurrentSchema,
		ExpectedContextVersion: r4.ContextVersion,
		SQL:                    "COMMIT;", RunMode: "all",
	})
	if err != nil || r5.Error != nil || r5.SchemaChanges == nil || len(r5.SchemaChanges.ChangedObjects) != 1 {
		t.Fatalf("expected COMMIT after savepoint recovery to emit SchemaChanges, err=%v resp=%+v", err, r5)
	}

	// 4. Full ROLLBACK discards pending DDL!
	r6, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-tx", ExecID: "e6", ConnectionID: "pg-dev", Database: "postgres", Schema: "public",
		SQL: "BEGIN; CREATE TABLE rolled_back_tbl (id int); ROLLBACK;", RunMode: "all",
	})
	if err != nil || r6.Error != nil || r6.SessionState != dto.SessionAliveIdle {
		t.Fatalf("full ROLLBACK failed: err=%v respErr=%+v state=%s", err, r6.Error, r6.SessionState)
	}
	if r6.SchemaChanges != nil {
		t.Fatalf("expected no SchemaChanges on full ROLLBACK, got %+v", r6.SchemaChanges)
	}
}

func TestMySQLCrossDBRenameTableAndDroppedDefaultDBListDatabasesFallback(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	defer func() { _ = repo.Close() }()

	if err := repo.UpsertConnection(ctx, entity.ConnectionEntity{
		ID: "mysql-1", Name: "MySQL Dev", Driver: string(dto.EngineMySQL), EnvColor: "green", ConfigJSON: "{}",
	}); err != nil {
		t.Fatalf("save mysql conn: %v", err)
	}

	opener := newMySQLSimOpener("shop", "archive")
	reg := driver.NewRegistry()
	reg.Register(opener)

	sessMgr := session.NewManager(reg, func(_ context.Context, connID, overrideDB string) (driver.ResolvedConfig, error) {
		db := overrideDB
		if db == "" {
			// Connection's configured defaultDatabase is "shop".
			db = "shop"
		}
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineMySQL,
			Database:     db,
		}, nil
	})
	defer sessMgr.CloseAll()

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
	defer resMgr.CloseAll()

	qSvc := service.NewQueryService(sessMgr, resMgr, repo)
	sSvc := service.NewSchemaService(sessMgr)

	// 1. Cross-database RENAME TABLE reports BOTH source (shop) and destination (archive) in ChangedObjects!
	renameResp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-m1", ExecID: "e1", ConnectionID: "mysql-1", Database: "shop",
		SQL: "RENAME TABLE shop.orders TO archive.orders_2025;", RunMode: "all",
	})
	if err != nil || renameResp.Error != nil {
		t.Fatalf("RENAME TABLE failed: err=%v respErr=%+v", err, renameResp.Error)
	}
	if renameResp.SchemaChanges == nil || len(renameResp.SchemaChanges.ChangedObjects) != 2 {
		t.Fatalf("expected 2 ChangedObjects (shop & archive), got %+v", renameResp.SchemaChanges)
	}
	gotDBs := map[string]bool{}
	for _, sc := range renameResp.SchemaChanges.ChangedObjects {
		gotDBs[sc.Database] = true
	}
	if !gotDBs["shop"] || !gotDBs["archive"] {
		t.Fatalf("expected both shop and archive in ChangedObjects, got %+v", renameResp.SchemaChanges.ChangedObjects)
	}

	// 2. Drop the configured defaultDatabase ("shop") and verify ListDatabases falls back to information_schema!
	if _, err := sSvc.ListDatabases(ctx, "mysql-1"); err != nil {
		t.Fatalf("initial ListDatabases failed: %v", err)
	}
	if _, err := qSvc.SwitchTabDatabase(ctx, "tab-m1", "archive"); err != nil {
		t.Fatalf("SwitchTabDatabase(archive) failed: %v", err)
	}
	dropResp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-m1", ExecID: "e2", ConnectionID: "mysql-1", Database: "archive",
		SQL: "DROP DATABASE `shop`;", RunMode: "all",
	})
	if err != nil || dropResp.Error != nil {
		t.Fatalf("DROP DATABASE shop failed: err=%v respErr=%+v", err, dropResp.Error)
	}

	dbs, err := sSvc.ListDatabases(ctx, "mysql-1")
	if err != nil {
		t.Fatalf("MySQL ListDatabases after dropping defaultDatabase failed: %v", err)
	}
	foundArchive := false
	for _, d := range dbs {
		if d.Name == "shop" {
			t.Fatalf("dropped DB shop should not appear in ListDatabases: %+v", dbs)
		}
		if d.Name == "archive" {
			foundArchive = true
		}
	}
	if !foundArchive {
		t.Fatalf("expected archive in remaining DBs, got %+v", dbs)
	}
}

func TestExecuteSQL_PGSchemaDDLReportsChangedSchemaTargets(t *testing.T) {
	ctx := context.Background()
	qSvc, _, _, _ := newPGSimFixture(t, "16.4", "app_db", "postgres", "app_db")

	if _, err := qSvc.OpenTabSession(ctx, "tab-pg-ddl", "pg-dev", "app_db", "public"); err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-pg-ddl",
		ExecID:       "exec-drop-create-sch",
		ConnectionID: "pg-dev",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP SCHEMA IF EXISTS analytics CASCADE; CREATE SCHEMA analytics;",
		RunMode:      "all",
	})
	if err != nil || resp.Error != nil {
		t.Fatalf("ExecuteSQL failed: err=%v respErr=%+v", err, resp.Error)
	}
	if resp.SchemaChanges == nil || len(resp.SchemaChanges.ChangedSchemaTargets) != 1 {
		t.Fatalf("expected 1 ChangedSchemaTarget for analytics, got %+v", resp.SchemaChanges)
	}
	got := resp.SchemaChanges.ChangedSchemaTargets[0]
	if got.Database != "app_db" || got.Schema != "analytics" {
		t.Fatalf("unexpected ChangedSchemaTarget: %+v", got)
	}
}

func TestExecuteSQL_SavepointRollbackDiscardsRolledBackDDL(t *testing.T) {
	ctx := context.Background()
	qSvc, _, _, _ := newPGSimFixture(t, "16.4", "app_db", "postgres", "app_db")

	if _, err := qSvc.OpenTabSession(ctx, "tab-pg-sp", "pg-dev", "app_db", "public"); err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-pg-sp",
		ExecID:       "exec-sp-ddl",
		ConnectionID: "pg-dev",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "BEGIN; CREATE SCHEMA kept_s; SAVEPOINT sp1; DROP SCHEMA rolled_back_s CASCADE; ROLLBACK TO SAVEPOINT sp1; COMMIT;",
		RunMode:      "all",
	})
	if err != nil || resp.Error != nil {
		t.Fatalf("ExecuteSQL savepoint DDL failed: err=%v respErr=%+v", err, resp.Error)
	}
	if resp.SchemaChanges == nil || len(resp.SchemaChanges.ChangedSchemaTargets) != 1 {
		t.Fatalf("expected ONLY kept_s in ChangedSchemaTargets after ROLLBACK TO SAVEPOINT, got %+v", resp.SchemaChanges)
	}
	if resp.SchemaChanges.ChangedSchemaTargets[0].Schema != "kept_s" {
		t.Fatalf("expected kept_s, got %+v", resp.SchemaChanges.ChangedSchemaTargets)
	}
	if len(resp.SchemaChanges.CrossSchemaDatabases) != 0 {
		t.Fatalf("rolled-back DROP SCHEMA CASCADE must not populate CrossSchemaDatabases, got %+v", resp.SchemaChanges)
	}
}

func TestExecuteSQL_DropSchemaCascadeMarksCrossSchemaDatabases(t *testing.T) {
	ctx := context.Background()
	qSvc, _, _, _ := newPGSimFixture(t, "16.4", "app_db", "postgres", "app_db")

	if _, err := qSvc.OpenTabSession(ctx, "tab-pg-cascade", "pg-dev", "app_db", "public"); err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-pg-cascade",
		ExecID:       "exec-drop-sch-cascade",
		ConnectionID: "pg-dev",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP SCHEMA analytics CASCADE;",
		RunMode:      "all",
	})
	if err != nil || resp.Error != nil {
		t.Fatalf("ExecuteSQL DROP SCHEMA CASCADE failed: err=%v respErr=%+v", err, resp.Error)
	}
	if resp.SchemaChanges == nil || len(resp.SchemaChanges.CrossSchemaDatabases) != 1 || resp.SchemaChanges.CrossSchemaDatabases[0] != "app_db" {
		t.Fatalf("expected CrossSchemaDatabases=[app_db], got %+v", resp.SchemaChanges)
	}
}

func TestSaveConnectionEditEmitsPositiveEpochSessionLostAndAllowsManualReconnect(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, withPGTypedFake)
	var events []dto.SessionStateEvent
	var evMu sync.Mutex
	st.sessMgr.SetOnStateChanged(func(evt dto.SessionStateEvent) {
		evMu.Lock()
		events = append(events, evt)
		evMu.Unlock()
	})
	qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)

	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "edit-reconn-conn",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
	})
	if err != nil {
		t.Fatalf("SaveConnection create: %v", err)
	}

	openInfo, err := qSvc.OpenTabSession(ctx, "tab-edit-1", conn.ID, "app_db", "public")
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	if openInfo.SessionEpoch <= 0 {
		t.Fatalf("expected positive initial epoch, got %d", openInfo.SessionEpoch)
	}

	// Edit existing connection config: must NOT delete tab session with epoch=0; must emit positive-epoch SessionLost!
	if _, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID:       conn.ID,
		Name:     "edit-reconn-conn-updated",
		Driver:   dto.EngineFake,
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 5433, DefaultDatabase: "app_db", Username: "u1"},
	}); err != nil {
		t.Fatalf("SaveConnection edit: %v", err)
	}

	evMu.Lock()
	var lostEvt *dto.SessionStateEvent
	for i := range events {
		if events[i].TabID == "tab-edit-1" && events[i].SessionState == dto.SessionLost {
			e := events[i]
			lostEvt = &e
		}
	}
	evMu.Unlock()
	if lostEvt == nil || lostEvt.SessionEpoch <= openInfo.SessionEpoch {
		t.Fatalf("expected SessionLost event with epoch > %d, got %+v", openInfo.SessionEpoch, lostEvt)
	}

	// Subsequent ExecuteSQL MUST be rejected with positive SessionEpoch and execute 0 SQL (never auto-replay).
	beforeExecs := len(st.fakeOpener.ExecutedStatements())
	execResp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:                  "tab-edit-1",
		ExecID:                 "exec-after-edit",
		ConnectionID:           conn.ID,
		Database:               "app_db",
		Schema:                 "public",
		ExpectedContextVersion: openInfo.ContextVersion,
		SQL:                    "DELETE FROM orders;",
		RunMode:                "all",
	})
	if err != nil {
		t.Fatalf("ExecuteSQL unexpected transport err: %v", err)
	}
	if execResp.Error == nil || execResp.Error.Code != dto.ErrSessionLost || execResp.SessionState != dto.SessionLost {
		t.Fatalf("expected ErrSessionLost response, got %+v", execResp)
	}
	if execResp.SessionEpoch != lostEvt.SessionEpoch || execResp.SessionEpoch <= openInfo.SessionEpoch {
		t.Fatalf("expected positive SessionEpoch=%d (> %d), got %d", lostEvt.SessionEpoch, openInfo.SessionEpoch, execResp.SessionEpoch)
	}
	if len(st.fakeOpener.ExecutedStatements()) != beforeExecs {
		t.Fatalf("ExecuteSQL after connection edit must NOT replay SQL")
	}

	// Manual Reconnect MUST succeed with the updated connection settings (ReadOnly=true) and higher epoch.
	recInfo, err := qSvc.ReconnectTabSession(ctx, "tab-edit-1", "app_db", "public")
	if err != nil {
		t.Fatalf("ReconnectTabSession after connection edit failed: %v", err)
	}
	if recInfo.SessionState != dto.SessionAliveIdle || recInfo.SessionEpoch <= lostEvt.SessionEpoch || !recInfo.ReadOnly {
		t.Fatalf("expected recovered ReadOnly=true session with epoch > %d, got %+v", lostEvt.SessionEpoch, recInfo)
	}
}

type closeTrackingConn struct {
	driver.Conn
	closed *atomic.Bool
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type raceFakeOpener struct {
	inner driver.Opener

	mu              sync.Mutex
	openCount       int
	ports           []int
	gateCall        int
	honorCancelCall int

	dialStarted   chan struct{}
	dialCanceled  chan struct{}
	releaseDial   chan struct{}
	gatedClosed   atomic.Bool
	cancelStarted chan struct{}
}

func (o *raceFakeOpener) Type() dto.EngineType { return dto.EngineFake }

func (o *raceFakeOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.mu.Lock()
	o.openCount++
	call := o.openCount
	o.ports = append(o.ports, cfg.Port)
	gateCall := o.gateCall
	honorCall := o.honorCancelCall
	o.mu.Unlock()

	if call == honorCall {
		close(o.cancelStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	if call == gateCall {
		// Simulate a slow dial on the old config that finishes returning a live connection
		// AFTER SaveConnection has already invalidated the connection lifecycle.
		close(o.dialStarted)
		<-ctx.Done()
		close(o.dialCanceled)
		<-o.releaseDial
		innerConn, err := o.inner.Open(context.Background(), cfg)
		if err != nil {
			return nil, err
		}
		return &closeTrackingConn{Conn: innerConn, closed: &o.gatedClosed}, nil
	}

	return o.inner.Open(ctx, cfg)
}

func TestSaveConnectionEditCancelsAndClosesConcurrentReconnectRace(t *testing.T) {
	ctx := context.Background()
	raceOp := &raceFakeOpener{
		gateCall:        2,
		honorCancelCall: 4,
		dialStarted:     make(chan struct{}),
		dialCanceled:    make(chan struct{}),
		releaseDial:     make(chan struct{}),
		cancelStarted:   make(chan struct{}),
	}
	st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, func(base *fake.Opener) driver.Opener {
		raceOp.inner = base
		return raceOp
	})
	qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)

	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "race-reconn-conn",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
	})
	if err != nil {
		t.Fatalf("SaveConnection create: %v", err)
	}

	// Open call #1 succeeds on port 5432, then ForceAbort puts tab into SessionLost.
	if _, err := qSvc.OpenTabSession(ctx, "tab-race-1", conn.ID, "app_db", "public"); err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	if abortInfo := qSvc.ForceAbortSession("tab-race-1"); abortInfo.SessionState != dto.SessionLost {
		t.Fatalf("ForceAbortSession expected SessionLost, got %+v", abortInfo)
	}

	// Case 1: Reconnect starts dialing old config (port 5432); while in flight, user saves updated config
	// (port 5433, ReadOnly=true). Even if the old dial ignores ctx cancel and returns a live connection
	// AFTER SaveConnection completes, connectFresh MUST reject it, immediately close the stale physical
	// connection, and leave the tab in SessionLost.
	recErrCh := make(chan error, 1)
	go func() {
		_, rerr := qSvc.ReconnectTabSession(ctx, "tab-race-1", "app_db", "public")
		recErrCh <- rerr
	}()

	select {
	case <-raceOp.dialStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect dial to start")
	}

	if _, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID:       conn.ID,
		Name:     "race-reconn-conn-v2",
		Driver:   dto.EngineFake,
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 5433, DefaultDatabase: "app_db", Username: "u1"},
	}); err != nil {
		t.Fatalf("SaveConnection edit during reconnect: %v", err)
	}

	select {
	case <-raceOp.dialCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected SaveConnection to cancel in-flight reconnect dial context immediately")
	}

	// Now let the late old-config connection return from Open.
	close(raceOp.releaseDial)

	var recErr error
	select {
	case recErr = <-recErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stale reconnect to finish")
	}
	var appErr *dto.AppError
	if !errors.As(recErr, &appErr) || appErr.Code != dto.ErrSessionLost {
		t.Fatalf("expected ErrSessionLost for stale reconnect after config edit, got %v", recErr)
	}
	if !raceOp.gatedClosed.Load() {
		t.Fatalf("stale old-config physical connection MUST be closed immediately, not leaked")
	}
	ts, ok := st.sessMgr.GetTabSession("tab-race-1")
	if !ok {
		t.Fatalf("expected TabSession to remain registered for manual reconnect")
	}
	if ts.State() != dto.SessionLost {
		t.Fatalf("expected tab to remain SessionLost after stale reconnect, got %s", ts.State())
	}

	// Manual reconnect (call #3) MUST dial the updated port 5433 with ReadOnly=true.
	recInfo, err := qSvc.ReconnectTabSession(ctx, "tab-race-1", "app_db", "public")
	if err != nil {
		t.Fatalf("manual reconnect after config edit failed: %v", err)
	}
	if recInfo.SessionState != dto.SessionAliveIdle || !recInfo.ReadOnly {
		t.Fatalf("expected ReadOnly=true SessionAliveIdle after recovery, got %+v", recInfo)
	}

	// Case 2: When an in-flight dial honors ctx.Done(), SaveConnection immediately aborts it with ErrSessionLost.
	if abortInfo := qSvc.ForceAbortSession("tab-race-1"); abortInfo.SessionState != dto.SessionLost {
		t.Fatalf("ForceAbortSession #2 expected SessionLost, got %+v", abortInfo)
	}
	recErrCh2 := make(chan error, 1)
	go func() {
		_, rerr := qSvc.ReconnectTabSession(ctx, "tab-race-1", "app_db", "public")
		recErrCh2 <- rerr
	}()
	select {
	case <-raceOp.cancelStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second reconnect dial")
	}
	if _, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID:       conn.ID,
		Name:     "race-reconn-conn-v3",
		Driver:   dto.EngineFake,
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 5434, DefaultDatabase: "app_db", Username: "u1"},
	}); err != nil {
		t.Fatalf("SaveConnection #3: %v", err)
	}
	select {
	case recErr2 := <-recErrCh2:
		var appErr2 *dto.AppError
		if !errors.As(recErr2, &appErr2) || appErr2.Code != dto.ErrSessionLost {
			t.Fatalf("expected ErrSessionLost on ctx-canceled reconnect, got %v", recErr2)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight reconnect did not abort promptly when SaveConnection ran")
	}

	raceOp.mu.Lock()
	gotPorts := append([]int(nil), raceOp.ports...)
	raceOp.mu.Unlock()
	if len(gotPorts) != 4 || gotPorts[0] != 5432 || gotPorts[1] != 5432 || gotPorts[2] != 5433 || gotPorts[3] != 5433 {
		t.Fatalf("unexpected dial port sequence: %v", gotPorts)
	}
}

func TestLifecycleFenceRejectsStaleBatchAndPreservesNewConfigReconnect(t *testing.T) {
	ctx := context.Background()

	// Part 1 (Item #1 Major): Once AdvanceConnectionLifecycle runs (as SaveConnection does under cfgMu),
	// AcquireBatch MUST immediately reject SQL on an older writable physical session even BEFORE
	// TeardownConnectionForLifecycle visits the tab, and subsequent teardown MUST NOT emit a duplicate event.
	t.Run("stale_writable_session_rejected_before_teardown", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, withPGTypedFake)
		var evMu sync.Mutex
		var lostEvents int
		st.sessMgr.SetOnStateChanged(func(evt dto.SessionStateEvent) {
			if evt.TabID == "tab-stale-batch" && evt.SessionState == dto.SessionLost {
				evMu.Lock()
				lostEvents++
				evMu.Unlock()
			}
		})
		qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "stale-batch-conn",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
		})
		if err != nil {
			t.Fatalf("SaveConnection create: %v", err)
		}
		openInfo, err := qSvc.OpenTabSession(ctx, "tab-stale-batch", conn.ID, "app_db", "public")
		if err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}

		// Simulate the exact window right after SaveConnection advances lifecycle under cfgMu
		// and before TeardownConnectionForLifecycle runs markLostByConfigChange on this tab.
		newLife := st.sessMgr.AdvanceConnectionLifecycle(conn.ID)
		beforeExecs := len(st.fakeOpener.ExecutedStatements())
		resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:                  "tab-stale-batch",
			ExecID:                 "exec-during-save-window",
			ConnectionID:           conn.ID,
			Database:               "app_db",
			Schema:                 "public",
			ExpectedContextVersion: openInfo.ContextVersion,
			SQL:                    "DELETE FROM orders;",
			RunMode:                "all",
		})
		if err != nil {
			t.Fatalf("ExecuteSQL unexpected transport err: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != dto.ErrSessionLost || resp.SessionState != dto.SessionLost {
			t.Fatalf("expected AcquireBatch to reject stale session with ErrSessionLost, got %+v", resp)
		}
		if len(st.fakeOpener.ExecutedStatements()) != beforeExecs {
			t.Fatalf("stale writable session MUST NOT dispatch SQL after lifecycle advance")
		}

		// Completing TeardownConnectionForLifecycle afterwards must not emit a duplicate SessionLost event.
		st.sessMgr.TeardownConnectionForLifecycle(conn.ID, newLife)
		evMu.Lock()
		gotLost := lostEvents
		evMu.Unlock()
		if gotLost != 1 {
			t.Fatalf("expected exactly 1 SessionLost event (no duplicate on teardown), got %d", gotLost)
		}
	})

	// Part 2 (Item #2 Minor): If a disconnected tab starts a fresh reconnect AFTER lifecycle advances
	// (reading the new config), a lagging TeardownConnectionForLifecycle(connID, newLife) MUST NOT cancel
	// its in-flight dial or close its newly installed connection.
	t.Run("teardown_preserves_new_lifecycle_reconnect_inflight_and_installed", func(t *testing.T) {
		dialStarted := make(chan struct{})
		releaseDial := make(chan struct{})
		var dialCtxCanceled atomic.Bool
		var newConnClosed atomic.Bool

		gated := &newLifeOpener{
			gateCall:        2,
			dialStarted:     dialStarted,
			releaseDial:     releaseDial,
			dialCtxCanceled: &dialCtxCanceled,
			newConnClosed:   &newConnClosed,
		}
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, func(base *fake.Opener) driver.Opener {
			gated.inner = base
			return gated
		})
		qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "preserve-new-reconn",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
		})
		if err != nil {
			t.Fatalf("SaveConnection create: %v", err)
		}
		if _, err := qSvc.OpenTabSession(ctx, "tab-new-life", conn.ID, "app_db", "public"); err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}
		if info := qSvc.ForceAbortSession("tab-new-life"); info.SessionState != dto.SessionLost {
			t.Fatalf("ForceAbortSession expected SessionLost, got %+v", info)
		}

		// Lifecycle advances to newLife (=1), then user starts Reconnect at lifecycle 1 BEFORE teardown runs.
		newLife := st.sessMgr.AdvanceConnectionLifecycle(conn.ID)
		type recOut struct {
			info dto.TabSessionInfo
			err  error
		}
		recCh := make(chan recOut, 1)
		go func() {
			info, rerr := qSvc.ReconnectTabSession(ctx, "tab-new-life", "app_db", "public")
			recCh <- recOut{info: info, err: rerr}
		}()

		select {
		case <-dialStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for new-lifecycle reconnect dial")
		}

		// Teardown for newLife runs while the new-lifecycle dial is IN FLIGHT -> MUST NOT cancel it!
		st.sessMgr.TeardownConnectionForLifecycle(conn.ID, newLife)
		if dialCtxCanceled.Load() {
			t.Fatalf("TeardownConnectionForLifecycle(newLife) MUST NOT cancel a dial started at >= newLife")
		}

		close(releaseDial)
		var out recOut
		select {
		case out = <-recCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for new-lifecycle reconnect completion")
		}
		if out.err != nil || out.info.SessionState != dto.SessionAliveIdle {
			t.Fatalf("expected new-lifecycle reconnect to succeed, got info=%+v err=%v", out.info, out.err)
		}

		// Teardown for newLife running AFTER the new-lifecycle connection is installed -> MUST NOT close it!
		st.sessMgr.TeardownConnectionForLifecycle(conn.ID, newLife)
		if newConnClosed.Load() {
			t.Fatalf("TeardownConnectionForLifecycle(newLife) MUST NOT close a connection opened at >= newLife")
		}
		ts, ok := st.sessMgr.GetTabSession("tab-new-life")
		if !ok || ts.State() != dto.SessionAliveIdle {
			t.Fatalf("expected tab to stay SessionAliveIdle, got ok=%v state=%v", ok, ts.State())
		}
	})
}

type newLifeOpener struct {
	inner           driver.Opener
	mu              sync.Mutex
	openCount       int
	gateCall        int
	dialStarted     chan struct{}
	releaseDial     chan struct{}
	dialCtxCanceled *atomic.Bool
	newConnClosed   *atomic.Bool
}

func (o *newLifeOpener) Type() dto.EngineType { return dto.EngineFake }

func (o *newLifeOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.mu.Lock()
	o.openCount++
	call := o.openCount
	o.mu.Unlock()

	if call == o.gateCall {
		close(o.dialStarted)
		select {
		case <-ctx.Done():
			o.dialCtxCanceled.Store(true)
			return nil, ctx.Err()
		case <-o.releaseDial:
		}
		if ctx.Err() != nil {
			o.dialCtxCanceled.Store(true)
			return nil, ctx.Err()
		}
		c, err := o.inner.Open(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return &closeTrackingConn{Conn: c, closed: o.newConnClosed}, nil
	}
	return o.inner.Open(ctx, cfg)
}

type dispatchFenceConn struct {
	driver.Conn
	onResetWire func()
	onExec      func(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error)
	onCancel    func() (bool, error)
	execCalls   atomic.Int32
	closed      atomic.Bool
	writeSent   atomic.Bool
}

func (c *dispatchFenceConn) CancelInFlight(_ context.Context, _ driver.Conn) (bool, error) {
	if c.onCancel != nil {
		return c.onCancel()
	}
	return true, nil
}

func (c *dispatchFenceConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func (c *dispatchFenceConn) ResetWireTracker() {
	c.writeSent.Store(false)
	c.Conn.ResetWireTracker()
	if c.onResetWire != nil {
		c.onResetWire()
	}
}

func (c *dispatchFenceConn) WriteSent() bool {
	return c.writeSent.Load() || c.Conn.WriteSent()
}

func (c *dispatchFenceConn) WriteSentWithoutResponse() bool {
	return c.writeSent.Load() || c.Conn.WriteSentWithoutResponse()
}

func (c *dispatchFenceConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.execCalls.Add(1)
	if c.onExec != nil {
		return c.onExec(ctx, stmt)
	}
	return c.Conn.(driver.QueryExecutor).Exec(ctx, stmt)
}

func (c *dispatchFenceConn) Query(ctx context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	return c.Conn.(driver.QueryExecutor).Query(ctx, stmt)
}

type dispatchFenceOpener struct {
	inner driver.Opener
	mu    sync.Mutex
	last  *dispatchFenceConn
	hook  func(c *dispatchFenceConn)
}

func (o *dispatchFenceOpener) Type() dto.EngineType { return dto.EngineFake }

func (o *dispatchFenceOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	innerConn, err := o.inner.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	wrapped := &dispatchFenceConn{Conn: innerConn}
	o.mu.Lock()
	if o.hook != nil {
		o.hook(wrapped)
	}
	o.last = wrapped
	o.mu.Unlock()
	return wrapped, nil
}

func TestExecuteStatementDispatchBoundaryLifecycleFence(t *testing.T) {
	ctx := context.Background()

	t.Run("lifecycle_advance_before_dispatch_refuses_exec", func(t *testing.T) {
		var op *dispatchFenceOpener
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, func(base *fake.Opener) driver.Opener {
			op = &dispatchFenceOpener{inner: base}
			return op
		})
		var lostEvents atomic.Int32
		st.sessMgr.SetOnStateChanged(func(evt dto.SessionStateEvent) {
			if evt.TabID == "tab-df-1" && evt.SessionState == dto.SessionLost {
				lostEvents.Add(1)
			}
		})
		qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "df-conn-1",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
		})
		if err != nil {
			t.Fatalf("SaveConnection: %v", err)
		}
		openInfo, err := qSvc.OpenTabSession(ctx, "tab-df-1", conn.ID, "app_db", "public")
		if err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}

		// Trigger AdvanceConnectionLifecycle AFTER ExecuteStatement's entry lifecycle check
		// (inside ResetWireTracker) and BEFORE driver Exec dispatch.
		var advancedLife uint64
		var once sync.Once
		op.mu.Lock()
		wrapped := op.last
		op.mu.Unlock()
		wrapped.onResetWire = func() {
			once.Do(func() {
				advancedLife = st.sessMgr.AdvanceConnectionLifecycle(conn.ID)
			})
		}

		resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:                  "tab-df-1",
			ExecID:                 "exec-df-1",
			ConnectionID:           conn.ID,
			Database:               "app_db",
			Schema:                 "public",
			ExpectedContextVersion: openInfo.ContextVersion,
			SQL:                    "DELETE FROM orders;",
			RunMode:                "all",
		})
		if err != nil {
			t.Fatalf("ExecuteSQL transport err: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != dto.ErrSessionLost || resp.SessionState != dto.SessionLost {
			t.Fatalf("expected ErrSessionLost (not CommitUnknown) when lifecycle advances before dispatch, got %+v", resp)
		}
		if wrapped.execCalls.Load() != 0 {
			t.Fatalf("driver Exec MUST NOT be called after lifecycle advanced before dispatch, got %d calls", wrapped.execCalls.Load())
		}
		if !wrapped.closed.Load() {
			t.Fatalf("stale physical connection must be closed when dispatch fence rejects it")
		}
		// Subsequent teardown for the same lifecycle must not emit duplicate SessionLost.
		st.sessMgr.TeardownConnectionForLifecycle(conn.ID, advancedLife)
		if got := lostEvents.Load(); got != 1 {
			t.Fatalf("expected exactly 1 SessionLost event, got %d", got)
		}
	})

	t.Run("teardown_before_dispatch_refuses_exec", func(t *testing.T) {
		var op *dispatchFenceOpener
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, func(base *fake.Opener) driver.Opener {
			op = &dispatchFenceOpener{inner: base}
			return op
		})
		qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "df-conn-2",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
		})
		if err != nil {
			t.Fatalf("SaveConnection: %v", err)
		}
		openInfo, err := qSvc.OpenTabSession(ctx, "tab-df-2", conn.ID, "app_db", "public")
		if err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}

		// Trigger FULL InvalidateConnectionForConfigChange (both advance AND teardown setting ts.conn = nil)
		// between entry check and driver dispatch.
		var once sync.Once
		op.mu.Lock()
		wrapped := op.last
		op.mu.Unlock()
		wrapped.onResetWire = func() {
			once.Do(func() {
				st.sessMgr.InvalidateConnectionForConfigChange(conn.ID)
			})
		}

		resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:                  "tab-df-2",
			ExecID:                 "exec-df-2",
			ConnectionID:           conn.ID,
			Database:               "app_db",
			Schema:                 "public",
			ExpectedContextVersion: openInfo.ContextVersion,
			SQL:                    "DELETE FROM orders;",
			RunMode:                "all",
		})
		if err != nil {
			t.Fatalf("ExecuteSQL transport err: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != dto.ErrSessionLost || resp.SessionState != dto.SessionLost {
			t.Fatalf("expected ErrSessionLost when teardown completed before dispatch, got %+v", resp)
		}
		if wrapped.execCalls.Load() != 0 {
			t.Fatalf("driver Exec MUST NOT be called when ts.conn was already torn down, got %d calls", wrapped.execCalls.Load())
		}
	})

	t.Run("config_change_after_dispatch_preserves_commit_unknown_without_blocking_advance", func(t *testing.T) {
		var op *dispatchFenceOpener
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, func(base *fake.Opener) driver.Opener {
			op = &dispatchFenceOpener{inner: base}
			return op
		})
		qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "df-conn-3",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
		})
		if err != nil {
			t.Fatalf("SaveConnection: %v", err)
		}
		openInfo, err := qSvc.OpenTabSession(ctx, "tab-df-3", conn.ID, "app_db", "public")
		if err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}

		execEntered := make(chan struct{})
		releaseExec := make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(releaseExec)
			})
		}
		defer release()
		op.mu.Lock()
		wrapped := op.last
		op.mu.Unlock()
		wrapped.onExec = func(_ context.Context, _ driver.BoundStatement) (driver.ExecFact, error) {
			wrapped.writeSent.Store(true)
			close(execEntered)
			<-releaseExec
			return driver.ExecFact{}, dto.NewAppError(dto.ErrSessionLost, "connection closed during write", "")
		}

		respCh := make(chan *dto.ExecuteSQLResponse, 1)
		go func() {
			resp, _ := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
				TabID:                  "tab-df-3",
				ExecID:                 "exec-df-3",
				ConnectionID:           conn.ID,
				Database:               "app_db",
				Schema:                 "public",
				ExpectedContextVersion: openInfo.ContextVersion,
				SQL:                    "DELETE FROM orders;",
				RunMode:                "all",
			})
			respCh <- resp
		}()

		select {
		case <-execEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for driver Exec entry")
		}

		// InvalidateConnectionForConfigChange MUST NOT block on execMu while Exec is in flight,
		// and MUST preserve SessionCommitUnknown because inFlightMayCommit was already published.
		invDone := make(chan struct{})
		go func() {
			st.sessMgr.InvalidateConnectionForConfigChange(conn.ID)
			close(invDone)
		}()
		select {
		case <-invDone:
		case <-time.After(3 * time.Second):
			t.Fatal("InvalidateConnectionForConfigChange blocked behind running Exec")
		}

		release()
		var resp *dto.ExecuteSQLResponse
		select {
		case resp = <-respCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ExecuteSQL response")
		}
		if resp == nil || resp.Error == nil || resp.Error.Code != dto.ErrCommitOutcomeUnknown || resp.SessionState != dto.SessionCommitUnknown {
			t.Fatalf("expected SessionCommitUnknown for write already dispatched before config edit, got %+v", resp)
		}
	})

	t.Run("cancel_during_pre_dispatch_stops_exec_and_never_returns_noop", func(t *testing.T) {
		var op *dispatchFenceOpener
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, func(base *fake.Opener) driver.Opener {
			op = &dispatchFenceOpener{inner: base}
			return op
		})
		qSvc := service.NewQueryService(st.sessMgr, resultbuf.NewManager(resultbuf.Options{}), st.repo)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "df-conn-4",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, DefaultDatabase: "app_db", Username: "u1"},
		})
		if err != nil {
			t.Fatalf("SaveConnection: %v", err)
		}
		openInfo, err := qSvc.OpenTabSession(ctx, "tab-df-4", conn.ID, "app_db", "public")
		if err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}

		ts, ok := st.sessMgr.GetTabSession("tab-df-4")
		if !ok {
			t.Fatal("expected TabSession")
		}
		// Start an explicit transaction first so we verify pre-dispatch cancel preserves
		// an active transaction AND never sends an unconfirmed async server CancelRequest.
		beginResp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:                  "tab-df-4",
			ExecID:                 "exec-df-4-begin",
			ConnectionID:           conn.ID,
			Database:               "app_db",
			Schema:                 "public",
			ExpectedContextVersion: openInfo.ContextVersion,
			SQL:                    "BEGIN;",
			RunMode:                "all",
		})
		if err != nil || beginResp.Error != nil || beginResp.SessionState != dto.SessionAliveInTx {
			t.Fatalf("BEGIN failed: err=%v resp=%+v", err, beginResp)
		}

		op.mu.Lock()
		wrapped := op.last
		op.mu.Unlock()
		var serverCancelCalls atomic.Int32
		wrapped.onCancel = func() (bool, error) {
			serverCancelCalls.Add(1)
			// Simulate PostgreSQL async CancelRequest (confirmed=false).
			return false, nil
		}
		var cancelResp dto.CancelExecutionResponse
		var once sync.Once
		wrapped.onResetWire = func() {
			once.Do(func() {
				cancelResp = ts.CancelExecution(ctx, "exec-df-4")
			})
		}
		wrapped.execCalls.Store(0)

		resp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:                  "tab-df-4",
			ExecID:                 "exec-df-4",
			ConnectionID:           conn.ID,
			Database:               "app_db",
			Schema:                 "public",
			ExpectedContextVersion: beginResp.ContextVersion,
			SQL:                    "DELETE FROM orders;",
			RunMode:                "all",
		})
		if err != nil {
			t.Fatalf("ExecuteSQL transport err: %v", err)
		}
		if cancelResp.Status != "canceled" {
			t.Fatalf("CancelExecution before dispatch MUST return canceled (not noop/session_lost), got %+v", cancelResp)
		}
		if serverCancelCalls.Load() != 0 {
			t.Fatalf("pre-dispatch cancel MUST NOT send server-side CancelInFlight, got %d calls", serverCancelCalls.Load())
		}
		if resp.Error == nil || resp.Error.Code != dto.ErrStatementCanceled {
			t.Fatalf("expected ErrStatementCanceled when canceled before dispatch, got %+v", resp)
		}
		if wrapped.execCalls.Load() != 0 {
			t.Fatalf("driver Exec MUST NOT run after pre-dispatch cancel, got %d calls", wrapped.execCalls.Load())
		}
		if resp.SessionState != dto.SessionAliveInTx || ts.State() != dto.SessionAliveInTx || wrapped.closed.Load() {
			t.Fatalf("pre-dispatch cancel MUST keep session and open transaction alive, got respState=%s tsState=%s closed=%v",
				resp.SessionState, ts.State(), wrapped.closed.Load())
		}

		// Follow-up COMMIT on the surviving transaction succeeds cleanly.
		wrapped.onResetWire = nil
		commitResp, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:                  "tab-df-4",
			ExecID:                 "exec-df-4-commit",
			ConnectionID:           conn.ID,
			Database:               "app_db",
			Schema:                 "public",
			ExpectedContextVersion: resp.ContextVersion,
			SQL:                    "COMMIT;",
			RunMode:                "all",
		})
		if err != nil || commitResp.Error != nil || commitResp.SessionState != dto.SessionAliveIdle {
			t.Fatalf("COMMIT on surviving tx failed: err=%v resp=%+v", err, commitResp)
		}
	})
}

type pgSearchPathSimConn struct {
	*pgSimConn
	mu        sync.Mutex
	curSchema string
	pathSig   string
	onExec    func(sql string)
	execLog   []string
}

func (c *pgSearchPathSimConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.mu.Lock()
	fn := c.onExec
	c.execLog = append(c.execLog, strings.TrimSpace(stmt.SQL))
	c.mu.Unlock()
	if fn != nil {
		fn(stmt.SQL)
	}
	return c.pgSimConn.Exec(ctx, stmt)
}

func (c *pgSearchPathSimConn) resetExecLog() {
	c.mu.Lock()
	c.execLog = nil
	c.mu.Unlock()
}

func (c *pgSearchPathSimConn) snapshotExecLog() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.execLog))
	copy(out, c.execLog)
	return out
}

func (c *pgSearchPathSimConn) ServerFact(ctx context.Context) (driver.ServerFact, error) {
	f, err := c.pgSimConn.ServerFact(ctx)
	if err != nil {
		return f, err
	}
	c.mu.Lock()
	f.CurrentSchema = c.curSchema
	f.CurrentSearchPath = c.pathSig
	c.mu.Unlock()
	return f, nil
}

func (c *pgSearchPathSimConn) CurrentSearchPathLive(_ context.Context) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curSchema, c.pathSig, nil
}

func (c *pgSearchPathSimConn) CurrentSchemaLive(_ context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curSchema, nil
}

type pgSearchPathSimOpener struct {
	inner     *pgSimOpener
	mu        sync.Mutex
	curSchema string
	pathSig   string
	lastConn  *pgSearchPathSimConn
}

func (o *pgSearchPathSimOpener) Type() dto.EngineType { return dto.EnginePostgres }

func (o *pgSearchPathSimOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	base, err := o.inner.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	sc := &pgSearchPathSimConn{
		pgSimConn: base.(*pgSimConn),
		curSchema: o.curSchema,
		pathSig:   o.pathSig,
	}
	o.lastConn = sc
	o.mu.Unlock()
	return sc, nil
}

func TestExecuteSQL_PGMultiSchemaSearchPathMarksUnqualifiedObjectDDLUnknown(t *testing.T) {
	ctx := context.Background()
	baseOpener := newPGSimOpener("16.4", "app_db")
	pathOpener := &pgSearchPathSimOpener{
		inner:     baseOpener,
		curSchema: "public",
		pathSig:   `schemas=["pg_catalog","public","archive"]|raw=15:public, archive`,
	}
	reg := driver.NewRegistry()
	reg.Register(pathOpener)
	dbPath := filepath.Join(t.TempDir(), "pg_searchpath_ddl.db")
	repo, err := repository.OpenLocalDB(dbPath)
	if err != nil {
		t.Fatalf("OpenLocalDB: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	_ = repo.UpsertConnection(ctx, entity.ConnectionEntity{
		ID:         "pg-sp",
		Name:       "PG Multi SearchPath",
		Driver:     string(dto.EnginePostgres),
		ConfigJSON: `{"host":"127.0.0.1","port":5432,"defaultDatabase":"app_db","username":"postgres"}`,
		CreatedAt:  time.Now().Unix(),
		UpdatedAt:  time.Now().Unix(),
	})
	mgr := session.NewManager(reg, func(_ context.Context, connID string, overrideDB string) (driver.ResolvedConfig, error) {
		db := overrideDB
		if db == "" {
			db = "app_db"
		}
		return driver.ResolvedConfig{ConnectionID: connID, Engine: dto.EnginePostgres, Host: "127.0.0.1", Port: 5432, Database: db, Username: "postgres"}, nil
	})
	t.Cleanup(mgr.CloseAll)
	qSvc := service.NewQueryService(mgr, resultbuf.NewManager(resultbuf.Options{}), repo)

	if _, err := qSvc.OpenTabSession(ctx, "tab-sp", "pg-sp", "app_db", ""); err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}

	// 1. Multi-schema search_path (public, archive): unqualified DROP TABLE orders may hit archive.orders,
	// so ChangedObjects MUST report Schema: "" (refresh all loaded schemas) instead of only "public".
	rMulti, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-multi",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP TABLE orders;",
		RunMode:      "all",
	})
	if err != nil || rMulti.Error != nil {
		t.Fatalf("multi-schema DROP failed: err=%v respErr=%+v", err, rMulti.Error)
	}
	if rMulti.SchemaChanges == nil || len(rMulti.SchemaChanges.ChangedObjects) != 1 ||
		rMulti.SchemaChanges.ChangedObjects[0].Database != "app_db" || rMulti.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("expected ChangedObjects=[{app_db, \"\"}] under multi-schema search_path, got %+v", rMulti.SchemaChanges)
	}

	// 2. Mixed qualified + unqualified targets under multi-schema search_path keep explicit schema
	// AND add empty Schema for the unqualified target.
	rMixed, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-mixed",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP TABLE public.t1, orders;",
		RunMode:      "all",
	})
	if err != nil || rMixed.Error != nil {
		t.Fatalf("mixed DROP failed: err=%v respErr=%+v", err, rMixed.Error)
	}
	var sawPublic, sawAll bool
	if rMixed.SchemaChanges != nil {
		for _, sc := range rMixed.SchemaChanges.ChangedObjects {
			if sc.Database == "app_db" && sc.Schema == "public" {
				sawPublic = true
			}
			if sc.Database == "app_db" && sc.Schema == "" {
				sawAll = true
			}
		}
	}
	if !sawPublic || !sawAll {
		t.Fatalf("expected both explicit public and wildcard \"\" scopes, got %+v", rMixed.SchemaChanges)
	}

	// 3. Qualified target under multi-schema search_path preserves its exact explicit schema.
	rQual, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-qual",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP TABLE archive.orders;",
		RunMode:      "all",
	})
	if err != nil || rQual.Error != nil {
		t.Fatalf("qualified DROP failed: err=%v respErr=%+v", err, rQual.Error)
	}
	if rQual.SchemaChanges == nil || len(rQual.SchemaChanges.ChangedObjects) != 1 ||
		rQual.SchemaChanges.ChangedObjects[0].Schema != "archive" {
		t.Fatalf("expected exact archive scope for qualified DROP, got %+v", rQual.SchemaChanges)
	}

	// 4. Transactional unqualified DDL under multi-schema search_path keeps Schema: "" across COMMIT.
	rTx, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-tx",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "BEGIN; DROP TABLE orders; COMMIT;",
		RunMode:      "all",
	})
	if err != nil || rTx.Error != nil {
		t.Fatalf("tx DROP failed: err=%v respErr=%+v", err, rTx.Error)
	}
	if rTx.SchemaChanges == nil || len(rTx.SchemaChanges.ChangedObjects) != 1 ||
		rTx.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("expected Schema: \"\" on COMMIT for multi-schema tx DDL, got %+v", rTx.SchemaChanges)
	}

	// 5. Single user schema in search_path (pg_catalog + public only) still narrows attribution to "public"
	// once the session's pre-DDL search_path is already synced to that single schema.
	pathOpener.mu.Lock()
	sc := pathOpener.lastConn
	pathOpener.mu.Unlock()
	sc.mu.Lock()
	sc.curSchema = "public"
	sc.pathSig = `schemas=["pg_catalog","public"]|raw=6:public`
	sc.mu.Unlock()
	if rSet, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-set-single",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "SET search_path TO public;",
		RunMode:      "all",
	}); err != nil || rSet.Error != nil {
		t.Fatalf("SET search_path failed: err=%v respErr=%+v", err, rSet.Error)
	}

	rSingle, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-single",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP TABLE orders;",
		RunMode:      "all",
	})
	if err != nil || rSingle.Error != nil {
		t.Fatalf("single-schema DROP failed: err=%v respErr=%+v", err, rSingle.Error)
	}
	if rSingle.SchemaChanges == nil || len(rSingle.SchemaChanges.ChangedObjects) != 1 ||
		rSingle.SchemaChanges.ChangedObjects[0].Schema != "public" {
		t.Fatalf("expected exact public scope when search_path has only public, got %+v", rSingle.SchemaChanges)
	}

	// 6. DDL that mutates search_path during execution (e.g. CREATE TABLE report AS SELECT
	// set_config('search_path', 'public', false) starting from archive) MUST NOT attribute the
	// created table solely to the post-DDL schema ("public"): emit Schema: "" while updating
	// CurrentSchema to "public" for subsequent SQL.
	sc.mu.Lock()
	sc.curSchema = "archive"
	sc.pathSig = `schemas=["pg_catalog","archive"]|raw=7:archive`
	sc.mu.Unlock()
	if rSetArch, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-set-archive",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "SET search_path TO archive;",
		RunMode:      "all",
	}); err != nil || rSetArch.Error != nil {
		t.Fatalf("SET search_path archive failed: err=%v respErr=%+v", err, rSetArch.Error)
	}
	sc.mu.Lock()
	sc.onExec = func(sql string) {
		if strings.Contains(sql, "set_config") {
			sc.mu.Lock()
			sc.curSchema = "public"
			sc.pathSig = `schemas=["pg_catalog","public"]|raw=6:public`
			sc.mu.Unlock()
		}
	}
	sc.mu.Unlock()
	rMutPath, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-ctas-set-config",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "archive",
		SQL:          "CREATE TABLE report AS SELECT set_config('search_path', 'public', false);",
		RunMode:      "all",
	})
	sc.mu.Lock()
	sc.onExec = nil
	sc.mu.Unlock()
	if err != nil || rMutPath.Error != nil {
		t.Fatalf("CTAS set_config failed: err=%v respErr=%+v", err, rMutPath.Error)
	}
	if rMutPath.CurrentSchema != "public" {
		t.Fatalf("post-DDL CurrentSchema must still advance to public, got %q", rMutPath.CurrentSchema)
	}
	if rMutPath.SchemaChanges == nil || len(rMutPath.SchemaChanges.ChangedObjects) != 1 ||
		rMutPath.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("DDL mutating search_path must emit Schema: \"\" rather than post-DDL public, got %+v", rMutPath.SchemaChanges)
	}

	// 6b. Explicitly unknown schema from ddl.go (e.g. PG U&"..." schema qualifier) MUST NOT be
	// overwritten with preSchema even under a verified single-schema search_path ("public").
	rOpaqueUni, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-opaque-uni",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          `DROP TABLE U&"arch\0069ve".backlog, public.t1 RESTRICT;`,
		RunMode:      "all",
	})
	if err != nil || rOpaqueUni.Error != nil {
		t.Fatalf("unicode schema DROP failed: err=%v respErr=%+v", err, rOpaqueUni.Error)
	}
	var sawOpaqueWildcard, sawExplicitPublic bool
	if rOpaqueUni.SchemaChanges != nil {
		for _, ch := range rOpaqueUni.SchemaChanges.ChangedObjects {
			if ch.Database == "app_db" && ch.Schema == "" {
				sawOpaqueWildcard = true
			}
			if ch.Database == "app_db" && ch.Schema == "public" {
				sawExplicitPublic = true
			}
		}
	}
	if !sawOpaqueWildcard || !sawExplicitPublic {
		t.Fatalf("explicitly unknown U& schema MUST keep wildcard \"\" alongside public, got %+v", rOpaqueUni.SchemaChanges)
	}

	// 6c. Inside BEGIN (txBeforeFirstQuery == true), CTAS calling set_config('search_path', ...)
	// MUST invalidate cached search_path so neither CTAS nor a follow-up CREATE TABLE in the same
	// transaction is misattributed to the pre-BEGIN schema ("archive").
	sc.mu.Lock()
	sc.curSchema = "archive"
	sc.pathSig = `schemas=["pg_catalog","archive"]|raw=7:archive`
	sc.mu.Unlock()
	if rSetArch2, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-set-archive-2",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "SET search_path TO archive;",
		RunMode:      "all",
	}); err != nil || rSetArch2.Error != nil {
		t.Fatalf("SET search_path archive #2 failed: err=%v respErr=%+v", err, rSetArch2.Error)
	}
	sc.mu.Lock()
	sc.onExec = func(sql string) {
		if strings.Contains(sql, "set_config") {
			sc.mu.Lock()
			sc.curSchema = "public"
			sc.pathSig = `schemas=["pg_catalog","public"]|raw=6:public`
			sc.mu.Unlock()
		}
	}
	sc.mu.Unlock()
	rTxCTAS, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-tx-ctas-set-config",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "archive",
		SQL:          "BEGIN; CREATE TABLE report AS SELECT set_config('search_path', 'public', false); CREATE TABLE next_report (id int); COMMIT;",
		RunMode:      "all",
	})
	sc.mu.Lock()
	sc.onExec = nil
	sc.mu.Unlock()
	if err != nil || rTxCTAS.Error != nil {
		t.Fatalf("tx CTAS set_config failed: err=%v respErr=%+v", err, rTxCTAS.Error)
	}
	if rTxCTAS.SchemaChanges == nil || len(rTxCTAS.SchemaChanges.ChangedObjects) != 1 ||
		rTxCTAS.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("unprobed tx CTAS + next_report MUST emit wildcard Schema: \"\" (never stale archive), got %+v", rTxCTAS.SchemaChanges)
	}

	// 6d. CodeRabbit r8 #4: CTAS with '$' inside an unquoted PostgreSQL identifier (report$tag$)
	// must NOT be misparsed as a dollar-quoted string; AS is still detected and cached search_path invalidated.
	sc.mu.Lock()
	sc.curSchema = "archive"
	sc.pathSig = `schemas=["pg_catalog","archive"]|raw=7:archive`
	sc.mu.Unlock()
	if rSetArch3, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-set-archive-3",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "SET search_path TO archive;",
		RunMode:      "all",
	}); err != nil || rSetArch3.Error != nil {
		t.Fatalf("SET search_path archive #3 failed: err=%v respErr=%+v", err, rSetArch3.Error)
	}
	sc.mu.Lock()
	sc.onExec = func(sql string) {
		if strings.Contains(sql, "set_config") {
			sc.mu.Lock()
			sc.curSchema = "public"
			sc.pathSig = `schemas=["pg_catalog","public"]|raw=6:public`
			sc.mu.Unlock()
		}
	}
	sc.mu.Unlock()
	sc.resetExecLog()
	rTxDollarCTAS, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-tx-ctas-dollar-ident",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "archive",
		SQL:          "BEGIN; CREATE TABLE report$tag$ AS SELECT set_config('search_path', 'public', false); CREATE TABLE next_report (id int); COMMIT;",
		RunMode:      "all",
	})
	sc.mu.Lock()
	sc.onExec = nil
	sc.mu.Unlock()
	if err != nil || rTxDollarCTAS.Error != nil {
		t.Fatalf("tx CTAS report$tag$ failed: err=%v respErr=%+v", err, rTxDollarCTAS.Error)
	}
	wantDollarLog := []string{
		"BEGIN",
		"CREATE TABLE report$tag$ AS SELECT set_config('search_path', 'public', false)",
		"CREATE TABLE next_report (id int)",
		"COMMIT",
	}
	if gotLog := sc.snapshotExecLog(); len(gotLog) != len(wantDollarLog) ||
		gotLog[0] != wantDollarLog[0] || gotLog[1] != wantDollarLog[1] ||
		gotLog[2] != wantDollarLog[2] || gotLog[3] != wantDollarLog[3] {
		t.Fatalf("expected simulator exec log %q, got %q", wantDollarLog, gotLog)
	}
	if rTxDollarCTAS.SchemaChanges == nil || len(rTxDollarCTAS.SchemaChanges.ChangedObjects) != 1 ||
		rTxDollarCTAS.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("unprobed tx CTAS report$tag$ + next_report MUST emit wildcard Schema: \"\" (never stale archive), got %+v", rTxDollarCTAS.SchemaChanges)
	}

	// 6e. CodeRabbit r9 #3: PostgreSQL '--' line comments end at bare CR (\r) as well as LF (\n),
	// so CTAS with -- comment\rAS SELECT set_config(...) invalidates cached archive search_path.
	sc.mu.Lock()
	sc.curSchema = "archive"
	sc.pathSig = `schemas=["pg_catalog","archive"]|raw=7:archive`
	sc.mu.Unlock()
	if rSetArch4, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-set-archive-4",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "SET search_path TO archive;",
		RunMode:      "all",
	}); err != nil || rSetArch4.Error != nil {
		t.Fatalf("SET search_path archive #4 failed: err=%v respErr=%+v", err, rSetArch4.Error)
	}
	sc.mu.Lock()
	sc.onExec = func(sql string) {
		if strings.Contains(sql, "set_config") {
			sc.mu.Lock()
			sc.curSchema = "public"
			sc.pathSig = `schemas=["pg_catalog","public"]|raw=6:public`
			sc.mu.Unlock()
		}
	}
	sc.mu.Unlock()
	sc.resetExecLog()
	rTxCRCTAS, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-tx-ctas-cr-comment",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "archive",
		SQL:          "BEGIN; CREATE TABLE report -- comment\rAS SELECT set_config('search_path', 'public', false); CREATE TABLE next_report (id int); COMMIT;",
		RunMode:      "all",
	})
	sc.mu.Lock()
	sc.onExec = nil
	sc.mu.Unlock()
	if err != nil || rTxCRCTAS.Error != nil {
		t.Fatalf("tx CTAS bare-CR comment failed: err=%v respErr=%+v", err, rTxCRCTAS.Error)
	}
	wantCRLog := []string{
		"BEGIN",
		"CREATE TABLE report -- comment\rAS SELECT set_config('search_path', 'public', false)",
		"CREATE TABLE next_report (id int)",
		"COMMIT",
	}
	if gotLog := sc.snapshotExecLog(); len(gotLog) != len(wantCRLog) ||
		gotLog[0] != wantCRLog[0] || gotLog[1] != wantCRLog[1] ||
		gotLog[2] != wantCRLog[2] || gotLog[3] != wantCRLog[3] {
		t.Fatalf("expected CR simulator exec log %q, got %q", wantCRLog, gotLog)
	}
	if rTxCRCTAS.SchemaChanges == nil || len(rTxCRCTAS.SchemaChanges.ChangedObjects) != 1 ||
		rTxCRCTAS.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("unprobed tx CTAS with bare-CR comment MUST emit wildcard Schema: \"\" (covering public), got %+v", rTxCRCTAS.SchemaChanges)
	}

	// 7. Missing search_path signature on a LiveSearchPathInspector connection fails closed to Schema: "".
	sc.mu.Lock()
	sc.pathSig = ""
	sc.mu.Unlock()

	rEmptyPath, err := qSvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-sp",
		ExecID:       "e-empty-path",
		ConnectionID: "pg-sp",
		Database:     "app_db",
		Schema:       "public",
		SQL:          "DROP TABLE orders;",
		RunMode:      "all",
	})
	if err != nil || rEmptyPath.Error != nil {
		t.Fatalf("empty-path DROP failed: err=%v respErr=%+v", err, rEmptyPath.Error)
	}
	if rEmptyPath.SchemaChanges == nil || len(rEmptyPath.SchemaChanges.ChangedObjects) != 1 ||
		rEmptyPath.SchemaChanges.ChangedObjects[0].Schema != "" {
		t.Fatalf("expected fail-closed Schema: \"\" when LiveSearchPathInspector reports empty path, got %+v", rEmptyPath.SchemaChanges)
	}
}
