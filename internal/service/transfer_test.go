package service_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
)

type blockingTransferOpener struct {
	dialect       dto.EngineType
	openCount     atomic.Int32
	cancelCalls   atomic.Int32
	abortCalls    atomic.Int32
	cancelErr     error
	blockOnSubstr string
	blockedCh     chan struct{}
	executedMu    sync.Mutex
	executed      []string
}

func (o *blockingTransferOpener) Type() dto.EngineType { return o.dialect }

func (o *blockingTransferOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.openCount.Add(1)
	return &blockingTransferConn{
		parent:  o,
		route:   cfg.Database,
		abortCh: make(chan struct{}),
		killCh:  make(chan struct{}),
	}, nil
}

type blockingTransferConn struct {
	parent    *blockingTransferOpener
	route     string
	mu        sync.Mutex
	writeSent bool
	abortOnce sync.Once
	abortCh   chan struct{}
	killOnce  sync.Once
	killCh    chan struct{}
}

func (c *blockingTransferConn) Ping(context.Context) error { return nil }
func (c *blockingTransferConn) Close() error {
	// Wake any blocked test goroutine during lease cleanup WITHOUT inflating abortCalls
	// (which strictly counts fallback InFlightAborter.AbortInFlight invocations).
	c.abortOnce.Do(func() { close(c.abortCh) })
	return nil
}
func (c *blockingTransferConn) Dialect() dto.EngineType { return c.parent.dialect }
func (c *blockingTransferConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{DetectedType: c.parent.dialect, CurrentDB: c.route}, nil
}
func (c *blockingTransferConn) Capabilities(string) dto.Capabilities { return dto.Capabilities{SupportsCancel: true} }
func (c *blockingTransferConn) ResetWireTracker() {
	c.mu.Lock()
	c.writeSent = false
	c.mu.Unlock()
}
func (c *blockingTransferConn) WriteSent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeSent
}
func (c *blockingTransferConn) WriteSentWithoutResponse() bool { return c.WriteSent() }
func (c *blockingTransferConn) InspectTxState(context.Context) (driver.ConnTxState, error) {
	return driver.ConnTxIdle, nil
}
func (c *blockingTransferConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "57014" {
		return &dto.AppError{Code: dto.ErrStatementCanceled, Message: "canceling statement due to user request", SQLState: "57014"}
	}
	if errors.Is(err, net.ErrClosed) {
		return &dto.AppError{Code: dto.ErrSessionLost, Message: "connection closed"}
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}

func (c *blockingTransferConn) CancelInFlight(_ context.Context, _ driver.Conn) (bool, error) {
	c.parent.cancelCalls.Add(1)
	if c.parent.cancelErr != nil {
		return false, c.parent.cancelErr
	}
	c.killOnce.Do(func() { close(c.killCh) })
	return false, nil
}

func (c *blockingTransferConn) AbortInFlight() {
	c.parent.abortCalls.Add(1)
	c.abortOnce.Do(func() { close(c.abortCh) })
}

func (c *blockingTransferConn) Query(context.Context, driver.BoundStatement) (driver.RowStream, error) {
	return nil, dto.NewAppError(dto.ErrUnsupported, "unused", "")
}

func (c *blockingTransferConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.parent.executedMu.Lock()
	c.parent.executed = append(c.parent.executed, stmt.SQL)
	c.parent.executedMu.Unlock()

	c.mu.Lock()
	c.writeSent = true
	c.mu.Unlock()

	if c.parent.blockOnSubstr != "" && strings.Contains(stmt.SQL, c.parent.blockOnSubstr) {
		if c.parent.blockedCh != nil {
			select {
			case c.parent.blockedCh <- struct{}{}:
			default:
			}
		}
		select {
		case <-c.killCh:
			return driver.ExecFact{}, &pgconn.PgError{Code: "57014", Message: "canceling statement due to user request"}
		case <-c.abortCh:
			return driver.ExecFact{}, net.ErrClosed
		case <-ctx.Done():
			return driver.ExecFact{}, ctx.Err()
		}
	}
	return driver.ExecFact{AffectedRows: 1}, nil
}

type mockOracleServiceOpener struct {
	openCount     atomic.Int32
	abortCalls    atomic.Int32
	blockOnSubstr string
	blockedCh     chan struct{}
	executedMu    sync.Mutex
	executed      []string
}

func (o *mockOracleServiceOpener) Type() dto.EngineType { return dto.EngineOracle }

func (o *mockOracleServiceOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.openCount.Add(1)
	return &mockOracleServiceConn{
		parent:  o,
		route:   cfg.Database,
		abortCh: make(chan struct{}),
	}, nil
}

type mockOracleServiceConn struct {
	parent    *mockOracleServiceOpener
	route     string
	mu        sync.Mutex
	writeSent bool
	txState   driver.ConnTxState
	abortOnce sync.Once
	abortCh   chan struct{}
}

func (c *mockOracleServiceConn) Ping(context.Context) error { return nil }
func (c *mockOracleServiceConn) Close() error {
	c.abortOnce.Do(func() { close(c.abortCh) })
	return nil
}
func (c *mockOracleServiceConn) Dialect() dto.EngineType { return dto.EngineOracle }
func (c *mockOracleServiceConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{DetectedType: dto.EngineOracle, CurrentDB: c.route}, nil
}
func (c *mockOracleServiceConn) Capabilities(string) dto.Capabilities { return dto.Capabilities{} }
func (c *mockOracleServiceConn) ResetWireTracker() {
	c.mu.Lock()
	c.writeSent = false
	c.mu.Unlock()
}
func (c *mockOracleServiceConn) WriteSent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeSent
}
func (c *mockOracleServiceConn) WriteSentWithoutResponse() bool { return c.WriteSent() }
func (c *mockOracleServiceConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	if errors.Is(err, net.ErrClosed) {
		return &dto.AppError{Code: dto.ErrSessionLost, Message: "connection closed"}
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mockOracleServiceConn) AbortInFlight() {
	c.parent.abortCalls.Add(1)
	c.abortOnce.Do(func() { close(c.abortCh) })
}
func (c *mockOracleServiceConn) SwitchSchema(context.Context, string) error { return nil }
func (c *mockOracleServiceConn) BeginExportSnapshot(context.Context) (func(), error) {
	return func() {}, nil
}
func (c *mockOracleServiceConn) InspectTableForExport(_ context.Context, db, schema, table string) (*driver.ExportTableSpec, error) {
	return &driver.ExportTableSpec{
		Database:        db,
		Schema:          schema,
		Table:           table,
		IsTransactional: true,
		CreateTableSQL:  `CREATE TABLE "` + schema + `"."` + table + `" ("ID" NUMBER PRIMARY KEY)`,
		Columns:         []driver.ExportColumnSpec{{Name: "ID", DatabaseType: "NUMBER", Kind: dto.KindInt}},
	}, nil
}
func (c *mockOracleServiceConn) StreamTableForExport(context.Context, string, string, string, []string) (driver.RowStream, error) {
	return &emptyOracleRowStream{}, nil
}
func (c *mockOracleServiceConn) InspectTxState(context.Context) (driver.ConnTxState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.txState == "" {
		return driver.ConnTxIdle, nil
	}
	return c.txState, nil
}
func (c *mockOracleServiceConn) ExecImportStmt(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.parent.executedMu.Lock()
	c.parent.executed = append(c.parent.executed, stmt.SQL)
	c.parent.executedMu.Unlock()

	c.mu.Lock()
	c.writeSent = true
	c.mu.Unlock()

	if c.parent.blockOnSubstr != "" && strings.Contains(stmt.SQL, c.parent.blockOnSubstr) {
		if c.parent.blockedCh != nil {
			select {
			case c.parent.blockedCh <- struct{}{}:
			default:
			}
		}
		select {
		case <-c.abortCh:
			return driver.ExecFact{}, net.ErrClosed
		case <-ctx.Done():
			return driver.ExecFact{}, ctx.Err()
		}
	}
	upper := strings.ToUpper(strings.TrimSpace(stmt.SQL))
	c.mu.Lock()
	if strings.HasPrefix(upper, "INSERT") || strings.HasPrefix(upper, "UPDATE") || strings.HasPrefix(upper, "DELETE") {
		c.txState = driver.ConnTxInTx
	} else if upper == "COMMIT" || strings.HasPrefix(upper, "ROLLBACK") {
		c.txState = driver.ConnTxIdle
	}
	c.mu.Unlock()
	return driver.ExecFact{AffectedRows: 1}, nil
}
func (c *mockOracleServiceConn) RollbackImportTx(context.Context) error {
	c.mu.Lock()
	c.txState = driver.ConnTxIdle
	c.mu.Unlock()
	return nil
}

type emptyOracleRowStream struct{}

func (s *emptyOracleRowStream) Columns() []dto.ColumnMeta {
	return []dto.ColumnMeta{{Name: "ID", DatabaseType: "NUMBER"}}
}
func (s *emptyOracleRowStream) Next(driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	return nil, false, nil
}
func (s *emptyOracleRowStream) Close() error { return nil }

func newTransferTestEnv(t *testing.T, extraOpeners ...driver.Opener) (*service.ConnectionService, *service.TransferService, *session.Manager, string) {
	t.Helper()
	tmp := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(tmp, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	reg.Register(sqlitedrv.NewOpener())
	for _, op := range extraOpeners {
		reg.Register(op)
	}

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmp, "spool")})
	t.Cleanup(resMgr.CloseAll)

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(tmp), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	t.Cleanup(sessMgr.CloseAll)
	connSvc.SetSessionManager(sessMgr)

	transferSvc := service.NewTransferService(sessMgr)
	transferSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	transferSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)
	return connSvc, transferSvc, sessMgr, tmp
}

func TestTransferServiceTargetSnapshotMismatchReadOnlyAndOracleUnlock(t *testing.T) {
	ctx := context.Background()
	oraOpener := &mockOracleServiceOpener{}
	connSvc, transferSvc, _, tmp := newTransferTestEnv(t, oraOpener)

	dbA := filepath.Join(tmp, "a.db")
	dbB := filepath.Join(tmp, "b.db")
	sqlPath := filepath.Join(tmp, "import.sql")
	if err := os.WriteFile(sqlPath, []byte("CREATE TABLE t (id INT);\nINSERT INTO t VALUES (1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. SQLite target snapshot guard: preview on a.db, then retarget same connID to b.db -> ERR_PLAN_INVALIDATED.
	saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "sqlite-transfer", Driver: dto.EngineSQLite, ReadOnly: false,
		Params: dto.ConnectionParams{FilePath: dbA},
	})
	if err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}

	impPrev, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: saved.ID, Database: "main", FilePath: sqlPath,
	})
	if err != nil {
		t.Fatalf("PreviewImportSQL: %v", err)
	}
	if impPrev.ConfirmTarget != "sqlite-transfer" || impPrev.FileSizeBytes == 0 || !strings.Contains(impPrev.PreviewText, "CREATE TABLE t") {
		t.Fatalf("unexpected PreviewImportSQL: %+v", impPrev)
	}

	// Retarget same connection ID from a.db -> b.db before execution.
	if _, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID: saved.ID, Name: "sqlite-transfer", Driver: dto.EngineSQLite, ReadOnly: false,
		Params: dto.ConnectionParams{FilePath: dbB},
	}); err != nil {
		t.Fatalf("retarget SaveConnection: %v", err)
	}

	_, err = transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
		TaskID: "stale-imp", ConnectionID: saved.ID, Database: "main", FilePath: sqlPath,
		TargetSnapshot: impPrev.TargetSnapshot,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("stale TargetSnapshot on ImportSQLFile must return ErrPlanInvalidated, got %v", err)
	}

	_, err = transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
		TaskID: "stale-exp", ConnectionID: saved.ID, Database: "main", Tables: []string{"t"},
		FilePath: filepath.Join(tmp, "out.sql"), IncludeDDL: true, IncludeData: true,
		TargetSnapshot: impPrev.TargetSnapshot,
	})
	if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("stale TargetSnapshot on ExportTablesSQL must return ErrPlanInvalidated, got %v", err)
	}

	// 2. Read-only connection blocks PreviewImportSQL and ImportSQLFile with ErrReadOnlyDenied.
	roSaved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "sqlite-ro", Driver: dto.EngineSQLite, ReadOnly: true,
		Params: dto.ConnectionParams{FilePath: dbA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: roSaved.ID, Database: "main", FilePath: sqlPath,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("PreviewImportSQL on RO conn must return ErrReadOnlyDenied, got %v", err)
	}

	// 3. Oracle unlocked: RO allows export but blocks import (ErrReadOnlyDenied); owner required; RW unlocks import.
	oraRO, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "ora-ro", Driver: dto.EngineOracle, ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "APP_RO", DefaultDatabase: "FREEPDB1"},
		Password: "pw", UpdatePassword: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: oraRO.ID, Database: "FREEPDB1", Schema: "", Tables: []string{"ORDERS"}, IncludeDDL: true,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("Oracle PreviewExportSQL with empty owner must return ErrInvalidArgument, got %v", err)
	}
	oraExpPrev, err := transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: oraRO.ID, Database: "FREEPDB1", Schema: "APP", Tables: []string{"ORDERS"}, IncludeDDL: true, IncludeData: true,
	})
	if err != nil || !oraExpPrev.CanExport {
		t.Fatalf("Oracle RO PreviewExportSQL must succeed, got prev=%+v err=%v", oraExpPrev, err)
	}
	oraOutPath := filepath.Join(tmp, "ora_ro_out.sql")
	oraExpRes, err := transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
		TaskID: "ora-ro-exp", ConnectionID: oraRO.ID, Database: "FREEPDB1", Schema: "APP",
		Tables: []string{"ORDERS"}, FilePath: oraOutPath, IncludeDDL: true, IncludeData: true,
		TargetSnapshot: oraExpPrev.TargetSnapshot,
	})
	if err != nil || oraExpRes.Status != dto.TransferStatusSucceeded {
		t.Fatalf("Oracle RO ExportTablesSQL must succeed, got res=%+v err=%v", oraExpRes, err)
	}
	if _, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: oraRO.ID, Database: "FREEPDB1", Schema: "APP", FilePath: sqlPath,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("Oracle RO PreviewImportSQL must return ErrReadOnlyDenied, got %v", err)
	}
	if _, err := transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
		TaskID: "ora-ro-imp", ConnectionID: oraRO.ID, Database: "FREEPDB1", Schema: "APP",
		FilePath: sqlPath, TargetSnapshot: oraExpPrev.TargetSnapshot,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("Oracle RO ImportSQLFile must return ErrReadOnlyDenied, got %v", err)
	}

	oraRW, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "ora-rw", Driver: dto.EngineOracle, ReadOnly: false,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "APP", DefaultDatabase: "FREEPDB1"},
		Password: "pw", UpdatePassword: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	oraSQLPath := filepath.Join(tmp, "ora_import.sql")
	if err := os.WriteFile(oraSQLPath, []byte("CREATE TABLE t (id NUMBER);\nINSERT INTO t VALUES (1);\nCOMMIT;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: oraRW.ID, Database: "FREEPDB1", Schema: "", FilePath: oraSQLPath,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("Oracle PreviewImportSQL with empty owner must return ErrInvalidArgument, got %v", err)
	}
	oraImpPrev, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: oraRW.ID, Database: "FREEPDB1", Schema: "APP", FilePath: oraSQLPath,
	})
	if err != nil || len(oraImpPrev.Warnings) == 0 {
		t.Fatalf("Oracle RW PreviewImportSQL must succeed with warnings, got prev=%+v err=%v", oraImpPrev, err)
	}
	oraImpRes, err := transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
		TaskID: "ora-rw-imp", ConnectionID: oraRW.ID, Database: "FREEPDB1", Schema: "APP",
		FilePath: oraSQLPath, TargetSnapshot: oraImpPrev.TargetSnapshot,
	})
	if err != nil || oraImpRes.Status != dto.TransferStatusSucceeded || oraImpRes.ExecutedSucceededStmts != 3 {
		t.Fatalf("Oracle RW ImportSQLFile must succeed, got res=%+v err=%v", oraImpRes, err)
	}
}

func TestTransferServiceCancelDualOutcomeAndRaceClean(t *testing.T) {
	ctx := context.Background()

	// Scenario A: Normal bypass CancelInFlight succeeds -> server returns 57014 -> Status == "canceled",
	// next statement NOT dispatched, AbortInFlight NOT called!
	t.Run("scenario_a_bypass_cancel_returns_canceled", func(t *testing.T) {
		op := &blockingTransferOpener{
			dialect:       dto.EnginePostgres,
			blockOnSubstr: "WAIT_LOCK",
			blockedCh:     make(chan struct{}, 1),
		}
		connSvc, transferSvc, _, tmp := newTransferTestEnv(t, op)
		saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name: "pg-cancel-a", Driver: dto.EnginePostgres, ReadOnly: false,
			Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "postgres", DefaultDatabase: "app"},
			Password: "pw", UpdatePassword: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sqlPath := filepath.Join(tmp, "lock.sql")
		if err := os.WriteFile(sqlPath, []byte("UPDATE t SET v = 1 WHERE tag = 'WAIT_LOCK';\nINSERT INTO marker VALUES ('must_not_run');\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: saved.ID, Database: "app", Schema: "public", FilePath: sqlPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		if op.openCount.Load() != 0 {
			t.Fatalf("PreviewImportSQL must not open any DB connection, opens=%d", op.openCount.Load())
		}

		resCh := make(chan dto.TransferResult, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
				TaskID: "cancel-a", ConnectionID: saved.ID, Database: "app", Schema: "public",
				FilePath: sqlPath, TargetSnapshot: prev.TargetSnapshot,
			})
			resCh <- r
			errCh <- e
		}()

		select {
		case <-op.blockedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for UPDATE WAIT_LOCK to block")
		}
		if !transferSvc.CancelTransfer(ctx, "cancel-a") {
			t.Fatal("CancelTransfer must return true for active task")
		}

		var res dto.TransferResult
		select {
		case res = <-resCh:
		case <-time.After(5 * time.Second):
			t.Fatal("Scenario A timed out waiting for ImportSQLFile to exit after CancelTransfer")
		}
		if runErr := <-errCh; runErr != nil {
			t.Fatalf("ImportSQLFile unexpected transport error: %v", runErr)
		}
		if res.Status != dto.TransferStatusCanceled || res.RequireInspectDDL {
			t.Fatalf("Scenario A must return Status=canceled & RequireInspectDDL=false, got %+v", res)
		}
		if op.cancelCalls.Load() != 1 {
			t.Fatalf("expected 1 CancelInFlight call, got %d", op.cancelCalls.Load())
		}
		if op.abortCalls.Load() != 0 {
			t.Fatalf("Scenario A must NOT invoke AbortInFlight fallback, got %d", op.abortCalls.Load())
		}
		op.executedMu.Lock()
		for _, s := range op.executed {
			if strings.Contains(s, "must_not_run") {
				t.Fatalf("next statement must NOT be dispatched after cancel: %v", op.executed)
			}
		}
		op.executedMu.Unlock()
	})

	// Scenario B: Bypass CancelInFlight fails -> falls back to AbortInFlight() -> wakes blocked I/O ->
	// Status == "outcome_unknown", RequireInspectDDL == true, UnknownStmtIndex == 1, UnknownStmtLine == 1,
	// next statement NOT dispatched, single-owner lease cleanup (-race clean).
	t.Run("scenario_b_bypass_fail_abort_in_flight_returns_outcome_unknown", func(t *testing.T) {
		op := &blockingTransferOpener{
			dialect:       dto.EnginePostgres,
			blockOnSubstr: "WAIT_LOCK",
			blockedCh:     make(chan struct{}, 1),
			cancelErr:     errors.New("bypass control channel unreachable"),
		}
		connSvc, transferSvc, _, tmp := newTransferTestEnv(t, op)
		saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name: "pg-cancel-b", Driver: dto.EnginePostgres, ReadOnly: false,
			Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "postgres", DefaultDatabase: "app"},
			Password: "pw", UpdatePassword: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sqlPath := filepath.Join(tmp, "lock_b.sql")
		if err := os.WriteFile(sqlPath, []byte("UPDATE t SET v = 1 WHERE tag = 'WAIT_LOCK';\nINSERT INTO marker VALUES ('must_not_run');\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: saved.ID, Database: "app", Schema: "public", FilePath: sqlPath,
		})
		if err != nil {
			t.Fatal(err)
		}

		resCh := make(chan dto.TransferResult, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
				TaskID: "cancel-b", ConnectionID: saved.ID, Database: "app", Schema: "public",
				FilePath: sqlPath, TargetSnapshot: prev.TargetSnapshot,
			})
			resCh <- r
			errCh <- e
		}()

		select {
		case <-op.blockedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for UPDATE WAIT_LOCK to block")
		}
		if !transferSvc.CancelTransfer(ctx, "cancel-b") {
			t.Fatal("CancelTransfer must return true for active task")
		}

		var res dto.TransferResult
		select {
		case res = <-resCh:
		case <-time.After(5 * time.Second):
			t.Fatal("Scenario B timed out waiting for ImportSQLFile to exit after CancelTransfer")
		}
		if runErr := <-errCh; runErr != nil {
			t.Fatalf("ImportSQLFile unexpected transport error: %v", runErr)
		}
		if res.Status != dto.TransferStatusOutcomeUnknown || !res.RequireInspectDDL ||
			res.UnknownStmtIndex != 1 || res.UnknownStmtLine != 1 {
			t.Fatalf("Scenario B must return outcome_unknown pointing to idx=1 line=1, got %+v", res)
		}
		if op.abortCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 AbortInFlight fallback call, got %d", op.abortCalls.Load())
		}
		op.executedMu.Lock()
		for _, s := range op.executed {
			if strings.Contains(s, "must_not_run") {
				t.Fatalf("next statement must NOT be dispatched after abort: %v", op.executed)
			}
		}
		op.executedMu.Unlock()
	})

	// Scenario C: Early CancelTransfer(taskID) arriving BEFORE ImportSQLFile/ExportTablesSQL registers task
	// records a tombstone and immediately cancels on admission with 0 DB opens!
	t.Run("scenario_c_early_cancel_tombstone_and_file_identity", func(t *testing.T) {
		op := &blockingTransferOpener{dialect: dto.EnginePostgres}
		connSvc, transferSvc, _, tmp := newTransferTestEnv(t, op)
		saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name: "pg-early-cancel", Driver: dto.EnginePostgres, ReadOnly: false,
			Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "postgres", DefaultDatabase: "app"},
			Password: "pw", UpdatePassword: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sqlPath := filepath.Join(tmp, "early.sql")
		if err := os.WriteFile(sqlPath, []byte("INSERT INTO t VALUES (1);\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: saved.ID, Database: "app", Schema: "public", FilePath: sqlPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		if prev.FileModTimeNs == "" || len(prev.FileHeadSHA256) != 64 {
			t.Fatalf("expected FileModTimeNs and FileHeadSHA256 populated on ImportSQLPreview, got %+v", prev)
		}

		if transferSvc.CancelTransfer(ctx, "") {
			t.Fatal("CancelTransfer with empty taskID must return false")
		}
		if !transferSvc.CancelTransfer(ctx, "early-task-1") {
			t.Fatal("early CancelTransfer must return true and store tombstone")
		}
		res, err := transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID:                 "early-task-1",
			ConnectionID:           saved.ID,
			Database:               "app",
			Schema:                 "public",
			FilePath:               sqlPath,
			ExpectedFileSizeBytes:  prev.FileSizeBytes,
			ExpectedFileModTimeNs:  prev.FileModTimeNs,
			ExpectedFileHeadSHA256: prev.FileHeadSHA256,
			TargetSnapshot:         prev.TargetSnapshot,
		})
		if err != nil || res.Status != dto.TransferStatusCanceled {
			t.Fatalf("expected early-canceled task to return Status=canceled, got res=%+v err=%v", res, err)
		}
		if op.openCount.Load() != 0 {
			t.Fatalf("early-canceled task must not open any DB connection, opens=%d", op.openCount.Load())
		}
	})

	// Scenario D: Oracle connection (no bypass CancelInFlight, only InFlightAborter) canceled mid-DML ->
	// AbortInFlight() wakes blocked ExecImportStmt -> Status == "outcome_unknown", RequireInspectDDL == true,
	// next statement NOT dispatched, single-owner lease cleanup (-race clean).
	t.Run("scenario_d_oracle_cancel_abort_in_flight_returns_outcome_unknown", func(t *testing.T) {
		oraOp := &mockOracleServiceOpener{
			blockOnSubstr: "WAIT_ORA_LOCK",
			blockedCh:     make(chan struct{}, 1),
		}
		connSvc, transferSvc, _, tmp := newTransferTestEnv(t, oraOp)
		saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name: "ora-cancel-d", Driver: dto.EngineOracle, ReadOnly: false,
			Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "APP", DefaultDatabase: "FREEPDB1"},
			Password: "pw", UpdatePassword: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sqlPath := filepath.Join(tmp, "ora_lock.sql")
		if err := os.WriteFile(sqlPath, []byte("UPDATE t SET v = 1 WHERE tag = 'WAIT_ORA_LOCK';\nINSERT INTO marker VALUES ('must_not_run');\nCOMMIT;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "APP", FilePath: sqlPath,
		})
		if err != nil {
			t.Fatal(err)
		}

		resCh := make(chan dto.TransferResult, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
				TaskID: "cancel-ora-d", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "APP",
				FilePath: sqlPath, TargetSnapshot: prev.TargetSnapshot,
			})
			resCh <- r
			errCh <- e
		}()

		select {
		case <-oraOp.blockedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Oracle UPDATE WAIT_ORA_LOCK to block")
		}
		if !transferSvc.CancelTransfer(ctx, "cancel-ora-d") {
			t.Fatal("CancelTransfer must return true for active Oracle task")
		}

		var res dto.TransferResult
		select {
		case res = <-resCh:
		case <-time.After(5 * time.Second):
			t.Fatal("Scenario D timed out waiting for Oracle ImportSQLFile to exit after CancelTransfer")
		}
		if runErr := <-errCh; runErr != nil {
			t.Fatalf("Oracle ImportSQLFile unexpected transport error: %v", runErr)
		}
		if res.Status != dto.TransferStatusOutcomeUnknown || !res.RequireInspectDDL ||
			res.UnknownStmtIndex != 1 || res.UnknownStmtLine != 1 {
			t.Fatalf("Scenario D must return outcome_unknown pointing to idx=1 line=1, got %+v", res)
		}
		if oraOp.abortCalls.Load() != 1 {
			t.Fatalf("expected 1 AbortInFlight call on Oracle cancel, got %d", oraOp.abortCalls.Load())
		}
		oraOp.executedMu.Lock()
		for _, s := range oraOp.executed {
			if strings.Contains(s, "must_not_run") {
				t.Fatalf("next statement must NOT be dispatched after Oracle abort: %v", oraOp.executed)
			}
		}
		oraOp.executedMu.Unlock()
	})
}
