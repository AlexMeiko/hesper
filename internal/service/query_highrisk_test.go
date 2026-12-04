package service_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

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

func newQueryServiceFixture(t *testing.T) (*service.QueryService, *repository.LocalDB) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	for _, c := range []entity.ConnectionEntity{
		{ID: "prod-1", Name: "生产库", Driver: string(dto.EngineFake), EnvColor: "red", ConfigJSON: "{}"},
		{ID: "dev-1", Name: "开发库", Driver: string(dto.EngineFake), EnvColor: "green", ConfigJSON: "{}"},
		{ID: "ro-1", Name: "只读库", Driver: string(dto.EngineFake), EnvColor: "green", ReadOnly: true, ConfigJSON: "{}"},
	} {
		if err := repo.UpsertConnection(ctx, c); err != nil {
			t.Fatalf("save connection %s: %v", c.ID, err)
		}
	}

	reg := driver.NewRegistry()
	reg.Register(fake.NewOpener(fake.FaultBehavior{}))
	sessMgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineFake,
			Database:     db,
			ReadOnly:     connID == "ro-1",
		}, nil
	})
	t.Cleanup(sessMgr.CloseAll)

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
	t.Cleanup(resMgr.CloseAll)

	return service.NewQueryService(sessMgr, resMgr, repo), repo
}

// Pure unit test (mock driver/fake + local SQLite app.db — NOT real DB acceptance):
// Verifies QueryService.ExecuteSQL enforces backend single-source-of-truth confirmation
// on production (envColor == "red") connections for the exact parsed statement(s),
// enforces tab connection ownership, tracks ExecutedAll accurately, and fails closed.
func TestQueryService_ProductionHighRiskConfirmationGate(t *testing.T) {
	ctx := context.Background()
	sqlScript := "-- 中文备注\nSELECT 1;DELETE FROM orders"
	cursorAfterSemi := len("-- 中文备注\nSELECT 1;")

	issueTokenForDelete := func(t *testing.T, svc *service.QueryService) *dto.ExecuteSQLResponse {
		t.Helper()
		resp, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-1",
			ConnectionID: "prod-1",
			SQL:          sqlScript,
			CursorOffset: cursorAfterSemi,
			RunMode:      "current",
			PageSize:     50,
		})
		if err != nil {
			t.Fatalf("ExecuteSQL returned unexpected error: %v", err)
		}
		if !resp.RequiresConfirm || len(resp.HighRiskStatements) != 1 || resp.ConfirmToken == "" {
			t.Fatalf("expected RequiresConfirm with 1 statement and non-empty ConfirmToken, got: %+v", resp)
		}
		return resp
	}

	t.Run("cursor_highrisk_requires_token", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)
		resp := issueTokenForDelete(t, svc)
		if resp.HighRiskStatements[0].Kind != "delete_no_where" || resp.HighRiskStatements[0].SQL != "DELETE FROM orders" {
			t.Fatalf("unexpected high-risk payload: %+v", resp.HighRiskStatements[0])
		}
		if len(resp.Statements) != 0 {
			t.Fatalf("statement must NOT execute prior to confirmation, got %d statements", len(resp.Statements))
		}
	})

	t.Run("mismatched_token_rejected", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)
		issued := issueTokenForDelete(t, svc)

		respMismatch, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-mismatch",
			ConnectionID: "prod-1",
			SQL:          "DROP TABLE orders",
			RunMode:      "all",
			PageSize:     50,
			ConfirmToken: issued.ConfirmToken,
		})
		if err != nil {
			t.Fatalf("ExecuteSQL mismatch check returned unexpected error: %v", err)
		}
		if respMismatch.Error == nil || respMismatch.Error.Code != dto.ErrPlanInvalidated || respMismatch.RequiresConfirm || respMismatch.ConfirmToken != "" || len(respMismatch.Statements) != 0 {
			t.Fatalf("mismatched ConfirmToken MUST return ErrPlanInvalidated without issuing a new token or executing, got: %+v", respMismatch)
		}
	})

	t.Run("valid_token_executes_partial_buffer", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)
		issued := issueTokenForDelete(t, svc)

		respConfirmed, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-2",
			ConnectionID: "prod-1",
			SQL:          sqlScript,
			CursorOffset: cursorAfterSemi,
			RunMode:      "current",
			PageSize:     50,
			ConfirmToken: issued.ConfirmToken,
		})
		if err != nil {
			t.Fatalf("confirmed ExecuteSQL failed: %v", err)
		}
		if respConfirmed.RequiresConfirm {
			t.Fatalf("confirmed request must not re-prompt confirmation")
		}
		if respConfirmed.Error != nil {
			t.Fatalf("confirmed ExecuteSQL returned structured error: %+v", respConfirmed.Error)
		}
		if len(respConfirmed.Statements) != 1 || respConfirmed.Statements[0].SQL != "DELETE FROM orders" || respConfirmed.Statements[0].Error != nil {
			t.Fatalf("expected DELETE FROM orders executed without error, got %+v", respConfirmed.Statements)
		}
		if respConfirmed.ExecutedAll {
			t.Fatalf("ExecutedAll must be false when runMode=current executed only 1 of 2 statements")
		}
	})

	t.Run("safe_statement_no_confirm_and_single_statement_executed_all", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)

		respSafe, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-3",
			ConnectionID: "prod-1",
			SQL:          sqlScript,
			CursorOffset: len("-- 中文备注\nSEL"),
			RunMode:      "current",
			PageSize:     50,
		})
		if err != nil {
			t.Fatalf("safe ExecuteSQL failed: %v", err)
		}
		if respSafe.RequiresConfirm || respSafe.Error != nil || respSafe.ExecutedAll ||
			len(respSafe.Statements) != 1 || respSafe.Statements[0].Error != nil {
			t.Fatalf("expected safe single-of-two execution without error and ExecutedAll=false, got %+v", respSafe)
		}

		respSingle, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-4",
			ConnectionID: "prod-1",
			SQL:          "-- 仅一条查询\nSELECT 1;",
			CursorOffset: 0,
			RunMode:      "current",
			PageSize:     50,
		})
		if err != nil || respSingle.Error != nil || !respSingle.ExecutedAll ||
			len(respSingle.Statements) != 1 || respSingle.Statements[0].Error != nil {
			t.Fatalf("expected single-statement runMode=current without error and ExecutedAll=true, err=%v resp=%+v", err, respSingle)
		}
	})

	t.Run("wrapped_highrisk_sql_requires_confirm", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)

		respWrapped, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-wrapped",
			ConnectionID: "prod-1",
			SQL:          "/*! DROP */ TABLE orders",
			RunMode:      "all",
			PageSize:     50,
		})
		if err != nil || !respWrapped.RequiresConfirm || respWrapped.ConfirmToken == "" || len(respWrapped.Statements) != 0 {
			t.Fatalf("expected wrapped high-risk SQL to trigger production confirmation, err=%v resp=%+v", err, respWrapped)
		}
		if len(respWrapped.HighRiskStatements) != 1 || respWrapped.HighRiskStatements[0].Kind != "drop" {
			t.Fatalf("expected drop high-risk match, got %+v", respWrapped.HighRiskStatements)
		}
	})

	t.Run("connection_ownership_mismatch_rejected", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)

		// Bind tab-1 to prod-1 first so this subtest does not rely on any prior subtest's session state
		respBind, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-bind",
			ConnectionID: "prod-1",
			SQL:          "SELECT 1",
			RunMode:      "all",
			PageSize:     50,
		})
		if err != nil || respBind.Error != nil {
			t.Fatalf("failed to bind tab-1 to prod-1: err=%v resp=%+v", err, respBind)
		}

		respSpoofed, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-spoof",
			ConnectionID: "dev-1",
			SQL:          "DROP TABLE orders",
			RunMode:      "all",
			PageSize:     50,
		})
		if err != nil {
			t.Fatalf("expected structured AppError response on connection mismatch, got: %v", err)
		}
		if respSpoofed.Error == nil || respSpoofed.Error.Code != dto.ErrInvalidArgument || len(respSpoofed.Statements) != 0 {
			t.Fatalf("mismatched tab ConnectionID MUST be rejected with ErrInvalidArgument, got: %+v", respSpoofed)
		}
	})

	t.Run("read_only_denied_not_executed_all", func(t *testing.T) {
		svc, _ := newQueryServiceFixture(t)

		respDenied, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-ro",
			ExecID:       "exec-ro-deny",
			ConnectionID: "ro-1",
			SQL:          "INSERT INTO orders VALUES (1)",
			RunMode:      "all",
			PageSize:     50,
		})
		if err != nil {
			t.Fatalf("unexpected raw error on read-only rejection: %v", err)
		}
		if respDenied.Error == nil || respDenied.Error.Code != dto.ErrReadOnlyDenied {
			t.Fatalf("expected ErrReadOnlyDenied, got: %+v", respDenied)
		}
		if respDenied.ExecutedAll {
			t.Fatalf("ExecutedAll MUST be false when statement execution fails/is denied")
		}
	})

	t.Run("fail_closed_on_repo_error", func(t *testing.T) {
		svc, repo := newQueryServiceFixture(t)
		_ = repo.Close()

		respFailClosed, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        "tab-1",
			ExecID:       "exec-closed",
			ConnectionID: "prod-1",
			SQL:          "DROP TABLE orders",
			RunMode:      "all",
			PageSize:     50,
		})
		if err != nil {
			t.Fatalf("expected structured AppError response instead of raw Go error, got: %v", err)
		}
		if respFailClosed.Error == nil || len(respFailClosed.Statements) != 0 {
			t.Fatalf("expected fail-closed refusal when GetConnection errors, got: %+v", respFailClosed)
		}
	})
}

type liveDBFakeConn struct {
	*fake.Conn
	getDB func() string
}

func (c *liveDBFakeConn) CurrentDatabaseLive(_ context.Context) (string, error) {
	return c.getDB(), nil
}

type liveDBFakeOpener struct {
	inner *fake.Opener
	getDB func() string
}

func (o *liveDBFakeOpener) Type() dto.EngineType { return dto.EngineMySQL }

func (o *liveDBFakeOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	raw, err := o.inner.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &liveDBFakeConn{Conn: raw.(*fake.Conn), getDB: o.getDB}, nil
}

func TestQueryService_LiveDatabaseInspectorConfirm_DetectsChangeAndInvalidatesStaleToken(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	if err := repo.UpsertConnection(ctx, entity.ConnectionEntity{
		ID: "prod-mysql-live", Name: "生产 MySQL", Driver: string(dto.EngineMySQL), EnvColor: "red", ConfigJSON: "{}",
	}); err != nil {
		t.Fatalf("save connection: %v", err)
	}

	var mu sync.Mutex
	curLiveDB := "ops"
	getDB := func() string {
		mu.Lock()
		defer mu.Unlock()
		return curLiveDB
	}
	setDB := func(db string) {
		mu.Lock()
		curLiveDB = db
		mu.Unlock()
	}

	reg := driver.NewRegistry()
	reg.Register(&liveDBFakeOpener{inner: fake.NewOpener(fake.FaultBehavior{DetectedType: dto.EngineMySQL}), getDB: getDB})
	sessMgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineMySQL,
			Database:     db,
		}, nil
	})
	t.Cleanup(sessMgr.CloseAll)
	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
	t.Cleanup(resMgr.CloseAll)
	svc := service.NewQueryService(sessMgr, resMgr, repo)

	openInfo, err := svc.OpenTabSession(ctx, "tab-live-db", "prod-mysql-live", "ops", "")
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}

	// Simulate physical DB changing to "ops east" without session cache knowing yet.
	setDB("ops east")
	rIssue, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-live-db", ExecID: "e-issue", ConnectionID: "prod-mysql-live",
		Database: "ops", ExpectedContextVersion: openInfo.ContextVersion,
		SQL: "UPDATE items SET v = 1;", RunMode: "all", PageSize: 50,
	})
	if err != nil || !rIssue.RequiresConfirm || rIssue.ConfirmToken == "" {
		t.Fatalf("expected confirm gate on live DB drift, err=%v resp=%+v", err, rIssue)
	}
	if rIssue.CurrentDB != "ops east" || rIssue.PreviousDB != "ops" || !rIssue.ConfirmContextChanged || rIssue.ContextVersion <= openInfo.ContextVersion {
		t.Fatalf("expected live DB='ops east', prev='ops', changed=true, bumped version, got %+v", rIssue)
	}

	// While confirm dialog is open, physical DB changes again to "ops  east" (two spaces).
	setDB("ops  east")
	rStale, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-live-db", ExecID: "e-stale", ConnectionID: "prod-mysql-live",
		Database: "ops east", ExpectedContextVersion: rIssue.ContextVersion,
		ConfirmToken: rIssue.ConfirmToken,
		SQL:          "UPDATE items SET v = 1;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rStale.Error == nil || rStale.Error.Code != dto.ErrPlanInvalidated || rStale.RequiresConfirm || rStale.ConfirmToken != "" || len(rStale.Statements) != 0 {
		t.Fatalf("expected stale token invalidated with ErrPlanInvalidated (no new token), err=%v resp=%+v", err, rStale)
	}
	if rStale.CurrentDB != "ops  east" || rStale.ContextVersion <= rIssue.ContextVersion {
		t.Fatalf("expected refreshed live DB='ops  east' and bumped version on stale rejection, got %+v", rStale)
	}
}

// switchVerifyFaultConn simulates a MySQL/MariaDB connection where USE / SwitchDatabase actually
// switches physicalDB on the server, while the post-switch verification step can be injected with
// context.Canceled (either inside SwitchDatabase via ErrDatabaseSwitchUnverified or in CurrentDatabaseLive).
type switchVerifyFaultConn struct {
	*fake.Conn
	mu                      sync.Mutex
	physicalDB              string
	failLiveErr             error
	failSwitchUnverifiedErr error
	dispatchedSQLs          []string
	liveInspectCalls        atomic.Int64
}

func (c *switchVerifyFaultConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.mu.Lock()
	c.dispatchedSQLs = append(c.dispatchedSQLs, stmt.SQL)
	if db := sqlsplit.ExtractUseDatabase(stmt.SQL); db != "" {
		c.physicalDB = db
	}
	c.mu.Unlock()
	return c.Conn.Exec(ctx, stmt)
}

func (c *switchVerifyFaultConn) Query(ctx context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.mu.Lock()
	c.dispatchedSQLs = append(c.dispatchedSQLs, stmt.SQL)
	c.mu.Unlock()
	return c.Conn.Query(ctx, stmt)
}

func (c *switchVerifyFaultConn) SwitchDatabase(_ context.Context, db string) error {
	c.mu.Lock()
	c.physicalDB = db
	err := c.failSwitchUnverifiedErr
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("%w: %w", driver.ErrDatabaseSwitchUnverified, err)
	}
	return nil
}

func (c *switchVerifyFaultConn) CurrentDatabaseLive(_ context.Context) (string, error) {
	c.liveInspectCalls.Add(1)
	c.mu.Lock()
	db := c.physicalDB
	err := c.failLiveErr
	c.mu.Unlock()
	if err != nil {
		return "", err
	}
	return db, nil
}

func (c *switchVerifyFaultConn) ServerFact(ctx context.Context) (driver.ServerFact, error) {
	f, err := c.Conn.ServerFact(ctx)
	if err != nil {
		return f, err
	}
	c.mu.Lock()
	f.CurrentDB = c.physicalDB
	c.mu.Unlock()
	return f, nil
}

func (c *switchVerifyFaultConn) snapshotState() (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.physicalDB, len(c.dispatchedSQLs)
}

type switchVerifyFaultOpener struct {
	inner  *fake.Opener
	mu     sync.Mutex
	latest *switchVerifyFaultConn
}

func (o *switchVerifyFaultOpener) Type() dto.EngineType { return dto.EngineMySQL }

func (o *switchVerifyFaultOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	raw, err := o.inner.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	c := &switchVerifyFaultConn{Conn: raw.(*fake.Conn), physicalDB: cfg.Database}
	o.mu.Lock()
	o.latest = c
	o.mu.Unlock()
	return c, nil
}

// TestV14_PostSwitchVerifyCanceled_InvalidatesAndBlocksStaleDBRequests verifies P1-2 on BOTH
// editor USE and toolbar SwitchDatabase: when DB switch succeeds on the server and subsequent
// verification is canceled/fails, contextVersion is invalidated immediately, CurrentDBKnown becomes
// false, subsequent old-DB (and fresh-version) SQL requests dispatch 0 statements, and recovery via
// toolbar SwitchTabDatabase aligns tab DB with physical DB.
func TestV14_PostSwitchVerifyCanceled_InvalidatesAndBlocksStaleDBRequests(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, mode string) {
		tmpDir := t.TempDir()
		repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
		if err != nil {
			t.Fatalf("open repo: %v", err)
		}
		t.Cleanup(func() { _ = repo.Close() })

		if err := repo.UpsertConnection(ctx, entity.ConnectionEntity{
			ID: "mysql-v14-p12", Name: "MySQL P1-2", Driver: string(dto.EngineMySQL), EnvColor: "green", ConfigJSON: "{}",
		}); err != nil {
			t.Fatalf("save conn: %v", err)
		}

		opener := &switchVerifyFaultOpener{inner: fake.NewOpener(fake.FaultBehavior{DetectedType: dto.EngineMySQL})}
		reg := driver.NewRegistry()
		reg.Register(opener)
		sessMgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
			return driver.ResolvedConfig{ConnectionID: connID, Engine: dto.EngineMySQL, Database: db}, nil
		})
		t.Cleanup(sessMgr.CloseAll)
		resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
		t.Cleanup(resMgr.CloseAll)
		svc := service.NewQueryService(sessMgr, resMgr, repo)

		tabID := "tab-" + mode
		openInfo, err := svc.OpenTabSession(ctx, tabID, "mysql-v14-p12", "first_db", "")
		if err != nil {
			t.Fatalf("OpenTabSession: %v", err)
		}
		if openInfo.CurrentDB != "first_db" || !openInfo.CurrentDBKnown {
			t.Fatalf("expected initial first_db known=true, got %+v", openInfo)
		}
		conn := opener.latest
		if conn == nil {
			t.Fatalf("expected fault conn opened")
		}

		var postFailVer int64
		switch mode {
		case "editor_use_verify_canceled":
			conn.mu.Lock()
			conn.failLiveErr = context.Canceled
			conn.mu.Unlock()
			respUse, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
				TabID: tabID, ExecID: "exec-use", ConnectionID: "mysql-v14-p12",
				Database: "first_db", ExpectedContextVersion: openInfo.ContextVersion,
				SQL: "USE second_db; UPDATE items SET v = 99 WHERE id = 1;", RunMode: "all", PageSize: 50,
			})
			if err != nil {
				t.Fatalf("ExecuteSQL USE raw err: %v", err)
			}
			if respUse.Error == nil || respUse.Error.Code != dto.ErrPlanInvalidated {
				t.Fatalf("expected ErrPlanInvalidated when post-USE verification canceled, got %+v", respUse)
			}
			if respUse.CurrentDB != "" || respUse.CurrentDBKnown || respUse.ContextVersion <= openInfo.ContextVersion {
				t.Fatalf("expected empty unverified DB + bumped version, got db=%q known=%v ver=%d (old=%d)",
					respUse.CurrentDB, respUse.CurrentDBKnown, respUse.ContextVersion, openInfo.ContextVersion)
			}
			// Crucial: second statement in the SAME batch (UPDATE items) must NOT have been dispatched!
			physDB, dispatched := conn.snapshotState()
			if physDB != "second_db" || dispatched != 1 {
				t.Fatalf("expected only USE dispatched (1) with physicalDB=second_db, got physDB=%q dispatched=%d", physDB, dispatched)
			}
			postFailVer = respUse.ContextVersion

		case "toolbar_switch_unverified_driver":
			conn.mu.Lock()
			conn.failSwitchUnverifiedErr = context.Canceled
			conn.mu.Unlock()
			_, err := svc.SwitchTabDatabase(ctx, tabID, "second_db")
			var appErr *dto.AppError
			if !errors.As(err, &appErr) || appErr.Code != dto.ErrPlanInvalidated {
				t.Fatalf("expected ErrPlanInvalidated on unverified SwitchTabDatabase, got %v", err)
			}
			ts, ok := sessMgr.GetTabSession(tabID)
			if !ok {
				t.Fatalf("tab missing")
			}
			info := ts.Info()
			if info.CurrentDB != "" || info.CurrentDBKnown || info.ContextVersion <= openInfo.ContextVersion {
				t.Fatalf("expected invalidated unverified tab after SwitchTabDatabase failure, got %+v (oldVer=%d)", info, openInfo.ContextVersion)
			}
			postFailVer = info.ContextVersion

		case "toolbar_switch_live_verify_canceled":
			conn.mu.Lock()
			conn.failLiveErr = context.Canceled
			conn.mu.Unlock()
			_, err := svc.SwitchTabDatabase(ctx, tabID, "second_db")
			var appErr *dto.AppError
			if !errors.As(err, &appErr) || appErr.Code != dto.ErrPlanInvalidated {
				t.Fatalf("expected ErrPlanInvalidated on canceled live verify in SwitchTabDatabase, got %v", err)
			}
			ts, ok := sessMgr.GetTabSession(tabID)
			if !ok {
				t.Fatalf("tab missing")
			}
			info := ts.Info()
			if info.CurrentDB != "" || info.CurrentDBKnown || info.ContextVersion <= openInfo.ContextVersion {
				t.Fatalf("expected invalidated unverified tab after live verify cancel, got %+v (oldVer=%d)", info, openInfo.ContextVersion)
			}
			postFailVer = info.ContextVersion
		}

		// Record dispatch count right after the unverified switch.
		_, dispatchedBeforeStale := conn.snapshotState()

		// 1. Stale request carrying OLD DB + OLD contextVersion MUST be rejected with 0 statements dispatched.
		rOld, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ExecID: "exec-stale-old", ConnectionID: "mysql-v14-p12",
			Database: "first_db", ExpectedContextVersion: openInfo.ContextVersion,
			SQL: "DELETE FROM items WHERE id = 1;", RunMode: "all", PageSize: 50,
		})
		if err != nil || rOld.Error == nil || rOld.Error.Code != dto.ErrPlanInvalidated || rOld.CurrentDBKnown || rOld.CurrentDB != "" {
			t.Fatalf("mode=%s: stale old-DB request MUST be refused with ErrPlanInvalidated, err=%v resp=%+v", mode, err, rOld)
		}

		// 2. Even a request carrying the NEW contextVersion and empty DB MUST remain paused while CurrentDBKnown==false!
		rNewVer, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ExecID: "exec-paused-newver", ConnectionID: "mysql-v14-p12",
			Database: "", ExpectedContextVersion: postFailVer,
			SQL: "SELECT 1;", RunMode: "all", PageSize: 50,
		})
		if err != nil || rNewVer.Error == nil || rNewVer.Error.Code != dto.ErrPlanInvalidated || rNewVer.CurrentDBKnown {
			t.Fatalf("mode=%s: unverified session MUST pause all SQL until recovery, err=%v resp=%+v", mode, err, rNewVer)
		}

		_, dispatchedAfterBlocked := conn.snapshotState()
		if dispatchedAfterBlocked != dispatchedBeforeStale {
			t.Fatalf("mode=%s: expected 0 statements dispatched while unverified, got delta=%d", mode, dispatchedAfterBlocked-dispatchedBeforeStale)
		}

		// 3. Recovery via toolbar SwitchTabDatabase aligns tab DB with physical DB and restores execution.
		conn.mu.Lock()
		conn.failLiveErr = nil
		conn.failSwitchUnverifiedErr = nil
		conn.mu.Unlock()
		recInfo, err := svc.SwitchTabDatabase(ctx, tabID, "first_db")
		if err != nil {
			t.Fatalf("mode=%s: recovery SwitchTabDatabase failed: %v", mode, err)
		}
		if recInfo.CurrentDB != "first_db" || !recInfo.CurrentDBKnown || recInfo.ContextVersion <= postFailVer {
			t.Fatalf("mode=%s: expected recovered first_db known=true + bumped version, got %+v", mode, recInfo)
		}
		physAfterRec, _ := conn.snapshotState()
		if physAfterRec != "first_db" || recInfo.CurrentDB != physAfterRec {
			t.Fatalf("mode=%s: tab DB (%q) must equal physical DB (%q)", mode, recInfo.CurrentDB, physAfterRec)
		}
		rOK, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ExecID: "exec-after-recover", ConnectionID: "mysql-v14-p12",
			Database: "first_db", ExpectedContextVersion: recInfo.ContextVersion,
			SQL: "SELECT 1;", RunMode: "all", PageSize: 50,
		})
		if err != nil || rOK.Error != nil || len(rOK.Statements) != 1 || !rOK.CurrentDBKnown || rOK.CurrentDB != "first_db" {
			t.Fatalf("mode=%s: expected normal SQL to succeed after recovery, err=%v resp=%+v", mode, err, rOK)
		}
		if !strings.Contains(rOK.Statements[0].SQL, "SELECT 1") {
			t.Fatalf("mode=%s: unexpected executed SQL: %+v", mode, rOK.Statements[0])
		}
	}

	t.Run("editor_use_verify_canceled", func(t *testing.T) { runCase(t, "editor_use_verify_canceled") })
	t.Run("toolbar_switch_unverified_driver", func(t *testing.T) { runCase(t, "toolbar_switch_unverified_driver") })
	t.Run("toolbar_switch_live_verify_canceled", func(t *testing.T) { runCase(t, "toolbar_switch_live_verify_canceled") })
}
