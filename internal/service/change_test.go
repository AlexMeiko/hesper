package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hesper/internal/changeset"
	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	"hesper/internal/dto"
	"hesper/internal/entity"
	"hesper/internal/repository"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
)

type fakeTimeoutNetErr struct{}

func (fakeTimeoutNetErr) Error() string   { return "dial tcp 127.0.0.1:3306: i/o timeout" }
func (fakeTimeoutNetErr) Timeout() bool   { return true }
func (fakeTimeoutNetErr) Temporary() bool { return true }

type fakeResolveControl struct {
	mu           sync.Mutex
	resolveError error
}

func (c *fakeResolveControl) setErr(err error) {
	c.mu.Lock()
	c.resolveError = err
	c.mu.Unlock()
}

func (c *fakeResolveControl) getErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resolveError
}

func setupFakeChangeHarness(t *testing.T, behavior fake.FaultBehavior, envColor string) (
	*service.ChangeService,
	*fake.Opener,
	*session.Manager,
	*changeset.PlanStore,
	*atomic.Uint64,
	*fakeResolveControl,
) {
	t.Helper()
	dir := t.TempDir()
	repo, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local db: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	if err := repo.UpsertConnection(context.Background(), entity.ConnectionEntity{
		ID:         "fake-conn",
		Name:       "Fake Test",
		Driver:     string(dto.EngineFake),
		EnvColor:   envColor,
		ConfigJSON: `{"host":"127.0.0.1","port":3306,"defaultDatabase":"demo"}`,
	}); err != nil {
		t.Fatalf("save conn: %v", err)
	}

	reg := driver.NewRegistry()
	opener := fake.NewOpener(behavior)
	reg.Register(opener)

	cfgVer := &atomic.Uint64{}
	cfgVer.Store(1)
	ctrl := &fakeResolveControl{}

	sessMgr := session.NewManager(reg, func(ctx context.Context, connID, db string) (driver.ResolvedConfig, error) {
		if rerr := ctrl.getErr(); rerr != nil {
			return driver.ResolvedConfig{}, rerr
		}
		return driver.ResolvedConfig{
			ConnectionID:  connID,
			Engine:        dto.EngineFake,
			Host:          "127.0.0.1",
			Port:          3306,
			Database:      db,
			ConfigVersion: cfgVer.Load(),
		}, nil
	})

	store := changeset.NewPlanStore(changeset.PlanStoreOptions{})
	svc := service.NewChangeService(sessMgr, repo, store)
	return svc, opener, sessMgr, store, cfgVer, ctrl
}

func TestChangeServiceSSHChallengeRetryExecutesInsertExactlyOnce(t *testing.T) {
	svc, opener, _, store, cfgVer, ctrl := setupFakeChangeHarness(t, fake.FaultBehavior{}, "red")

	// Preview succeeds (and reports IsProduction=true for red EnvColor).
	prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
		ConnectionID: "fake-conn",
		Database:     "demo",
		Table:        "users",
		Inserts: []dto.GridRowInsert{
			{RowKey: "ins-1", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "Alice"}}},
		},
	})
	if err != nil {
		t.Fatalf("PreviewGridChanges failed: %v", err)
	}
	if !prev.IsProduction || prev.InsertCount != 1 || prev.PlanID == "" {
		t.Fatalf("unexpected preview response: %+v", prev)
	}

	// Simulate SSH auth challenge on first Apply -> returns err (for runWithSSHChallenges) and releases Preparing -> Ready!
	ctrl.setErr(&dto.AppError{
		Code:    dto.ErrAuthFailed,
		Message: "需要输入 SSH 密码",
		SSHAuthPrompt: &dto.SSHAuthPrompt{
			ConnectionID: "fake-conn",
			AuthMethod:   "password",
			HostPort:     "bastion.internal:22",
			Username:     "ops",
		},
	})
	_, err = svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrAuthFailed || ae.SSHAuthPrompt == nil {
		t.Fatalf("expected ErrAuthFailed + SSHAuthPrompt via error channel, got %v", err)
	}
	st, hasPayload, ok := store.StateOf(prev.PlanID)
	if !ok || st != changeset.PlanReady || !hasPayload {
		t.Fatalf("expected plan released back to Ready with payload intact, got st=%s payload=%v ok=%v", st, hasPayload, ok)
	}
	if len(opener.ExecutedStatements()) != 0 {
		t.Fatalf("expected 0 executed statements on SSH challenge, got %d", len(opener.ExecutedStatements()))
	}

	// Second Apply with SSH secret reuses SAME planID (configVer NOT bumped) and executes INSERT once!
	ctrl.setErr(nil)
	applyResp, err := svc.ApplyGridChangesWithSSHSecret(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	}, "ssh-pw", true)
	if err != nil {
		t.Fatalf("second Apply with SSH secret failed: %v", err)
	}
	if applyResp.Outcome != dto.GridApplyCommitted || applyResp.AppliedCount != 1 {
		t.Fatalf("expected Committed AppliedCount=1, got %+v", applyResp)
	}
	if cfgVer.Load() != 1 {
		t.Fatalf("expected configVer unchanged, got %d", cfgVer.Load())
	}
	if len(opener.ExecutedStatements()) != 1 {
		t.Fatalf("expected INSERT executed exactly once, got %d", len(opener.ExecutedStatements()))
	}

	// Third repeat Apply with SAME planID returns cached Committed without executing INSERT again!
	repeatResp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	if err != nil || repeatResp.Outcome != dto.GridApplyCommitted || repeatResp.AppliedCount != 1 {
		t.Fatalf("expected cached Committed on repeat Apply, got resp=%+v err=%v", repeatResp, err)
	}
	if len(opener.ExecutedStatements()) != 1 {
		t.Fatalf("repeat Apply MUST NOT re-execute INSERT, got %d statements", len(opener.ExecutedStatements()))
	}
}

func TestChangeServiceRetryWhitelistOnlyAllowsChallengesAndExplicitTimeouts(t *testing.T) {
	svc, opener, _, store, _, ctrl := setupFakeChangeHarness(t, fake.FaultBehavior{}, "green")

	t.Run("explicit dial timeout wrapped in AppError releases Preparing -> Ready for retry", func(t *testing.T) {
		prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
			ConnectionID: "fake-conn", Database: "demo", Table: "users",
			Inserts: []dto.GridRowInsert{{RowKey: "ins-to", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "RetryOK"}}}},
		})
		if err != nil {
			t.Fatalf("Preview failed: %v", err)
		}

		// Simulate driver returning ErrConnectionFailed wrapping a net.Error timeout.
		ctrl.setErr(dto.NewAppError(dto.ErrConnectionFailed, "拨号超时", "i/o timeout").WithCause(fakeTimeoutNetErr{}))
		_, err = svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
			ConnectionID: "fake-conn", PlanID: prev.PlanID,
		})
		if err == nil {
			t.Fatalf("expected timeout error via error channel for retry")
		}
		var aeTimeout *dto.AppError
		if !errors.As(err, &aeTimeout) || !aeTimeout.RetrySafe {
			t.Fatalf("expected recoverable dial timeout error to carry RetrySafe=true, got %+v", aeTimeout)
		}
		st, hasPayload, ok := store.StateOf(prev.PlanID)
		if !ok || st != changeset.PlanReady || !hasPayload {
			t.Fatalf("expected dial timeout to release plan back to Ready, got st=%s payload=%v ok=%v", st, hasPayload, ok)
		}

		// Subsequent retry with SAME planID succeeds!
		ctrl.setErr(nil)
		resp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
			ConnectionID: "fake-conn", PlanID: prev.PlanID,
		})
		if err != nil || resp.Outcome != dto.GridApplyCommitted || resp.AppliedCount != 1 {
			t.Fatalf("expected retry after dial timeout to commit, got resp=%+v err=%v", resp, err)
		}
	})

	t.Run("non-timeout ErrConnectionFailed (e.g. missing SQLite file) finalizes NotCommitted instead of Ready", func(t *testing.T) {
		prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
			ConnectionID: "fake-conn", Database: "demo", Table: "users",
			Inserts: []dto.GridRowInsert{{RowKey: "ins-perm", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "NoRetry"}}}},
		})
		if err != nil {
			t.Fatalf("Preview failed: %v", err)
		}

		ctrl.setErr(dto.NewAppError(dto.ErrConnectionFailed, "SQLite 数据库文件不存在", "/tmp/deleted.db"))
		resp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
			ConnectionID: "fake-conn", PlanID: prev.PlanID,
		})
		ctrl.setErr(nil)
		if err != nil {
			t.Fatalf("definitive non-recoverable NotCommitted must return (resp, nil) for Wails frontend, got err=%v", err)
		}
		if resp.Outcome != dto.GridApplyNotCommitted || resp.Error == nil || resp.Error.Code != dto.ErrConnectionFailed || resp.Error.RetrySafe {
			t.Fatalf("expected NotCommitted + ErrConnectionFailed (RetrySafe=false) in resp, got %+v", resp)
		}
		st, hasPayload, ok := store.StateOf(prev.PlanID)
		if !ok || st != changeset.PlanFinished || hasPayload {
			t.Fatalf("non-timeout ErrConnectionFailed MUST finalize to Finished (NOT Ready), got st=%s payload=%v ok=%v", st, hasPayload, ok)
		}
		if opener.Opened.Load() != opener.Closed.Load() {
			t.Fatalf("expected no leaked connections")
		}
	})
}

func TestChangeServiceBeginTableWriteFailureFinalizesNotCommitted(t *testing.T) {
	svc, opener, _, store, _, _ := setupFakeChangeHarness(t, fake.FaultBehavior{
		BeginWriteErr: dto.NewAppError(dto.ErrTxAborted, "lock wait timeout exceeded", "SQLITE_BUSY"),
	}, "green")

	prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
		ConnectionID: "fake-conn",
		Database:     "demo",
		Table:        "users",
		Inserts: []dto.GridRowInsert{
			{RowKey: "ins-1", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "Bob"}}},
		},
	})
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}

	resp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	if err != nil {
		t.Fatalf("expected (resp, nil) on terminal BeginTableWrite failure so Wails frontend receives outcome, got err=%v", err)
	}
	if resp.Outcome != dto.GridApplyNotCommitted || resp.Error == nil || resp.Error.Code != dto.ErrTxAborted {
		t.Fatalf("expected NotCommitted + ErrTxAborted, got %+v", resp)
	}

	// Plan MUST be finalized (NOT stuck in Preparing) with payload dropped and lease released.
	st, hasPayload, ok := store.StateOf(prev.PlanID)
	if !ok || st != changeset.PlanFinished || hasPayload {
		t.Fatalf("expected Finished without payload after BeginTableWrite err, got st=%s payload=%v ok=%v", st, hasPayload, ok)
	}
	if opener.Opened.Load() != opener.Closed.Load() {
		t.Fatalf("expected lease closed after BeginTableWrite failure: opened=%d closed=%d", opener.Opened.Load(), opener.Closed.Load())
	}

	// Re-applying a Finished(NotCommitted) plan returns structured NotCommitted + ErrPlanInvalidated.
	resp2, err2 := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	if err2 != nil || resp2.Outcome != dto.GridApplyNotCommitted || resp2.Error == nil || resp2.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected (NotCommitted + ErrPlanInvalidated, nil) on repeat Apply, got resp=%+v err=%v", resp2, err2)
	}
}

func TestChangeServiceCommitPartialBytesUnknownSurvivesDisconnectAndNeverReexecutes(t *testing.T) {
	svc, opener, sessMgr, store, _, _ := setupFakeChangeHarness(t, fake.FaultBehavior{
		DropOnCommitPartialBytes: true,
	}, "green")

	prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
		ConnectionID: "fake-conn",
		Database:     "demo",
		Table:        "users",
		Inserts: []dto.GridRowInsert{
			{RowKey: "ins-unk", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "Mystery"}}},
		},
	})
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}

	resp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	if err != nil {
		t.Fatalf("expected (resp, nil) for terminal GridApplyUnknown so Wails frontend receives outcome, got err=%v", err)
	}
	if resp.Outcome != dto.GridApplyUnknown || resp.Error == nil || resp.Error.Code != dto.ErrCommitOutcomeUnknown || resp.Error.RetrySafe {
		t.Fatalf("expected GridApplyUnknown + ERR_COMMIT_OUTCOME_UNKNOWN (RetrySafe=false), got %+v", resp)
	}
	st, hasPayload, ok := store.StateOf(prev.PlanID)
	if !ok || st != changeset.PlanFinished || hasPayload {
		t.Fatalf("expected Finished with dropped payload, got st=%s payload=%v ok=%v", st, hasPayload, ok)
	}

	// Disconnect (CloseConnection) MUST NOT erase Finished(Unknown) records from PlanStore!
	sessMgr.CloseConnection("fake-conn")

	// Calling Apply again with the same planID MUST return cached Unknown and NEVER re-execute!
	resp2, err2 := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	if err2 != nil || resp2.Outcome != dto.GridApplyUnknown || resp2.Error == nil || resp2.Error.Code != dto.ErrCommitOutcomeUnknown || resp2.Error.RetrySafe {
		t.Fatalf("expected cached (Unknown, nil) after disconnect, got resp=%+v err=%v", resp2, err2)
	}
	if len(opener.ExecutedStatements()) != 1 {
		t.Fatalf("Unknown plan MUST NEVER re-execute, got %d statements", len(opener.ExecutedStatements()))
	}
}

func TestChangeServiceDisconnectInvalidatesReadyPlan(t *testing.T) {
	svc, opener, sessMgr, _, _, _ := setupFakeChangeHarness(t, fake.FaultBehavior{}, "green")

	prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
		ConnectionID: "fake-conn",
		Database:     "demo",
		Table:        "users",
		Inserts: []dto.GridRowInsert{
			{RowKey: "ins-disc", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "Late"}}},
		},
	})
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}

	// Disconnect bumps LifecycleEpoch.
	sessMgr.CloseConnection("fake-conn")

	resp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn",
		PlanID:       prev.PlanID,
	})
	if err != nil {
		t.Fatalf("expected (resp, nil) for terminal invalidated plan, got err=%v", err)
	}
	if resp.Outcome != dto.GridApplyNotCommitted || resp.Error == nil || resp.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected NotCommitted + ErrPlanInvalidated after CloseConnection, got %+v", resp)
	}
	if len(opener.ExecutedStatements()) != 0 {
		t.Fatalf("expected 0 executed statements, got %d", len(opener.ExecutedStatements()))
	}
}

func TestChangeServiceUnknownReplayClearsStaleSaveMetadata(t *testing.T) {
	svc, _, _, _, _, _ := setupFakeChangeHarness(t, fake.FaultBehavior{
		CommitResultOverride: &driver.CommitResult{
			Outcome: driver.CommitOutcomeUnknown,
			Err: &dto.AppError{
				Code:            dto.ErrCommitOutcomeUnknown,
				Message:         "提交结果未知",
				Detail:          "partial response EOF",
				RetrySafe:       false,
				CredentialSaved: true,
				SaveWarning:     "old warning from first request",
			},
		},
	}, "green")

	prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
		ConnectionID: "fake-conn", Database: "demo", Table: "users",
		Inserts: []dto.GridRowInsert{{RowKey: "ins-u", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "U"}}}},
	})
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}

	// First Apply finishes as Unknown with stale credential metadata on stored error.
	resp1, err1 := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn", PlanID: prev.PlanID,
	})
	if err1 != nil || resp1.Outcome != dto.GridApplyUnknown {
		t.Fatalf("expected first Apply Unknown, got resp=%+v err=%v", resp1, err1)
	}

	// Plain replay (no SSH secret carrier) MUST clear stale CredentialSaved & SaveWarning while preserving Unknown!
	resp2, err2 := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn", PlanID: prev.PlanID,
	})
	if err2 != nil || resp2.Outcome != dto.GridApplyUnknown {
		t.Fatalf("expected replayed Unknown, got resp=%+v err=%v", resp2, err2)
	}
	if resp2.Error == nil || resp2.Error.Code != dto.ErrCommitOutcomeUnknown || resp2.Error.RetrySafe {
		t.Fatalf("expected preserved Unknown error with RetrySafe=false, got %+v", resp2.Error)
	}
	if resp2.CredentialSaved || resp2.SaveWarning != "" || resp2.Error.CredentialSaved || resp2.Error.SaveWarning != "" {
		t.Fatalf("replayed Unknown MUST NOT leak prior request's CredentialSaved/SaveWarning: resp=%+v err=%+v", resp2, resp2.Error)
	}
}

func TestChangeServiceExpiredPlanOnReleaseToReadyDoesNotReportRetrySafe(t *testing.T) {
	dir := t.TempDir()
	repo, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local db: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err := repo.UpsertConnection(context.Background(), entity.ConnectionEntity{
		ID:         "fake-conn",
		Name:       "Fake Clock",
		Driver:     string(dto.EngineFake),
		EnvColor:   "green",
		ConfigJSON: `{"host":"127.0.0.1","port":3306,"defaultDatabase":"demo"}`,
	}); err != nil {
		t.Fatalf("save conn: %v", err)
	}

	var nowMu sync.Mutex
	curNow := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	reg := driver.NewRegistry()
	reg.Register(fake.NewOpener(fake.FaultBehavior{}))
	failOnResolve := false
	sessMgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		if failOnResolve {
			// Advance clock past ReadyTTL during the dial attempt before returning dial timeout!
			nowMu.Lock()
			curNow = curNow.Add(20 * time.Second)
			nowMu.Unlock()
			return driver.ResolvedConfig{}, dto.NewAppError(dto.ErrConnectionFailed, "拨号超时", "i/o timeout").WithCause(fakeTimeoutNetErr{})
		}
		return driver.ResolvedConfig{
			ConnectionID: connID, Engine: dto.EngineFake, Host: "127.0.0.1", Port: 3306, Database: db, ConfigVersion: 1,
		}, nil
	})

	store := changeset.NewPlanStore(changeset.PlanStoreOptions{
		ReadyTTL: 10 * time.Second,
		Now:      nowFn,
	})
	svc := service.NewChangeService(sessMgr, repo, store)

	prev, err := svc.PreviewGridChanges(context.Background(), dto.PreviewGridChangesRequest{
		ConnectionID: "fake-conn", Database: "demo", Table: "users",
		Inserts: []dto.GridRowInsert{{RowKey: "ins-exp", Values: map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "Exp"}}}},
	})
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}

	failOnResolve = true
	resp, err := svc.ApplyGridChanges(context.Background(), dto.ApplyGridChangesRequest{
		ConnectionID: "fake-conn", PlanID: prev.PlanID,
	})
	if err != nil {
		t.Fatalf("expected structured NotCommitted + ErrPlanInvalidated when plan expired during Preparing, got err=%v", err)
	}
	if resp.Outcome != dto.GridApplyNotCommitted || resp.Error == nil || resp.Error.Code != dto.ErrPlanInvalidated || resp.Error.RetrySafe {
		t.Fatalf("expected NotCommitted + ErrPlanInvalidated (RetrySafe=false), got %+v", resp)
	}
}

type fakeOracleWriteOpener struct {
	mu           sync.Mutex
	commitResult driver.CommitResult
	execStmts    []driver.BoundStatement
}

func (o *fakeOracleWriteOpener) Type() dto.EngineType { return dto.EngineOracle }

func (o *fakeOracleWriteOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	return &fakeOracleWriteConn{
		opener:   o,
		route:    cfg.Database,
		readOnly: cfg.ReadOnly,
	}, nil
}

type fakeOracleWriteConn struct {
	opener   *fakeOracleWriteOpener
	route    string
	readOnly bool
}

func (c *fakeOracleWriteConn) Ping(context.Context) error   { return nil }
func (c *fakeOracleWriteConn) Close() error                 { return nil }
func (c *fakeOracleWriteConn) Dialect() dto.EngineType      { return dto.EngineOracle }
func (c *fakeOracleWriteConn) WriteSent() bool              { return false }
func (c *fakeOracleWriteConn) WriteSentWithoutResponse() bool { return false }
func (c *fakeOracleWriteConn) ResetWireTracker()            {}
func (c *fakeOracleWriteConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{
		FixedDatabase:           true,
		ViewsDefinitionOnly:     true,
		RestrictedReadOnlyQuery: true,
		HasDatabases:            true,
		HasSchemas:              true,
	}
}
func (c *fakeOracleWriteConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{
		DetectedType:  dto.EngineOracle,
		ServerVersion: "23.26.4.0.0",
		CurrentDB:     c.route,
		CurrentSchema: "HESPER_OWNER",
		ServerConnID:  "1/77",
		ServerService: "freepdb1",
		ServerPDB:     "FREEPDB1",
		TransportMode: "TCP",
	}, nil
}
func (c *fakeOracleWriteConn) ClassifyError(err error, _ bool) *dto.AppError {
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}

func (c *fakeOracleWriteConn) buildSchema(target driver.WriteTarget, clientReadOnly bool) driver.WriteSchema {
	canWrite := !clientReadOnly && !c.readOnly
	var reasons []string
	if !canWrite {
		reasons = append(reasons, "read_only_connection")
	}
	schema := target.Schema
	if schema == "" {
		schema = "HESPER_OWNER"
	}
	return driver.WriteSchema{
		Dialect:         dto.EngineOracle,
		Database:        c.route,
		Schema:          schema,
		Table:           target.Table,
		Identity:        &dto.TableIdentity{DatabaseOID: 5501, SchemaOID: 108, RelationOID: 77801},
		StorageEngine:   "Heap",
		TableDefinition: "oracle|db=FREE|con=FREEPDB1|obj=77801|data_obj=77801",
		Editability: dto.TableEditability{
			CanWrite:           canWrite,
			RowIdentity:        dto.RowIdentityPrimaryKey,
			KeyColumns:         []string{"ID"},
			BatchTransactional: true,
			StorageEngine:      "Heap",
			Reasons:            reasons,
		},
		Columns: []driver.WriteColumn{
			{
				Detail:          dto.ColumnDetail{Name: "ID", DataType: "NUMBER", ColumnType: "NUMBER(18)", IsPrimaryKey: true, Insertable: canWrite, Updatable: canWrite, OrdinalPos: 1},
				NativeType:      "NUMBER",
				Deterministic:   true,
				CompareStrategy: driver.CompareOracleNumber,
				KeyComparable:   true,
			},
			{
				Detail:          dto.ColumnDetail{Name: "TITLE", DataType: "VARCHAR2", ColumnType: "VARCHAR2(100 CHAR)", Insertable: canWrite, Updatable: canWrite, OrdinalPos: 2},
				NativeType:      "VARCHAR2",
				Deterministic:   true,
				CompareStrategy: driver.CompareOracleString,
				KeyComparable:   true,
			},
		},
	}
}

func (c *fakeOracleWriteConn) InspectWriteSchema(_ context.Context, target driver.WriteTarget, clientReadOnly bool) (driver.WriteSchema, error) {
	return c.buildSchema(target, clientReadOnly), nil
}

func (c *fakeOracleWriteConn) BeginTableWrite(_ context.Context, target driver.WriteTarget, clientReadOnly bool) (driver.TableWriteTx, error) {
	if clientReadOnly || c.readOnly {
		return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "Oracle 只读连接拒绝写入", "read_only_connection")
	}
	return &fakeOracleWriteTx{
		opener: c.opener,
		ws:     c.buildSchema(target, clientReadOnly),
	}, nil
}

type fakeOracleWriteTx struct {
	opener *fakeOracleWriteOpener
	ws     driver.WriteSchema
}

func (t *fakeOracleWriteTx) Schema() driver.WriteSchema { return t.ws }
func (t *fakeOracleWriteTx) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	t.opener.mu.Lock()
	t.opener.execStmts = append(t.opener.execStmts, stmt)
	t.opener.mu.Unlock()
	return driver.ExecFact{AffectedRows: 1}, nil
}
func (t *fakeOracleWriteTx) Rollback(context.Context) error { return nil }
func (t *fakeOracleWriteTx) Commit(context.Context) driver.CommitResult {
	t.opener.mu.Lock()
	res := t.opener.commitResult
	t.opener.mu.Unlock()
	if res.Outcome == "" {
		return driver.CommitResult{Outcome: driver.CommitOutcomeCommitted}
	}
	return res
}

func TestChangeServiceOracleWritableAndGuards(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	repo, err := repository.OpenLocalDB(filepath.Join(tmp, "app.db"))
	if err != nil {
		t.Fatalf("open local db: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	opener := &fakeOracleWriteOpener{}
	reg := driver.NewRegistry()
	reg.Register(opener)

	connSvc := service.NewConnectionService(repo, secret.NewFileOnlyStore(tmp), nil, nil)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	t.Cleanup(sessMgr.CloseAll)
	connSvc.SetSessionManager(sessMgr)
	changeSvc := service.NewChangeService(sessMgr, repo, nil)

	oraID := &dto.TableIdentity{DatabaseOID: 5501, SchemaOID: 108, RelationOID: 77801}

	// 1. ReadOnly=true Oracle connection fails closed on PreviewGridChanges with ErrReadOnlyDenied.
	roConn, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:           "Oracle RO",
		Driver:         dto.EngineOracle,
		ReadOnly:       true,
		Params:         dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "hesper_owner", DefaultDatabase: "FREEPDB1"},
		Password:       "pw",
		UpdatePassword: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection RO: %v", err)
	}
	_, err = changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID:  roConn.ID,
		Database:      "FREEPDB1",
		Schema:        "HESPER_OWNER",
		Table:         "ORDERS",
		TableIdentity: oraID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-ro",
			Values: map[string]dto.NewCellValue{"ID": {Mode: dto.CellInputLiteral, Text: "1"}, "TITLE": {Mode: dto.CellInputLiteral, Text: "Blocked"}},
		}},
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("expected ErrReadOnlyDenied for Oracle ReadOnly=true, got %v", err)
	}

	// 2. ReadOnly=false Oracle connection enforces TableIdentity, previews :1/:2 SQL, and commits once.
	rwConn, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:           "Oracle RW",
		Driver:         dto.EngineOracle,
		EnvColor:       "red",
		ReadOnly:       false,
		Params:         dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "hesper_owner", DefaultDatabase: "FREEPDB1"},
		Password:       "pw",
		UpdatePassword: true,
	})
	if err != nil || rwConn.ReadOnly {
		t.Fatalf("SaveConnection RW: conn=%+v err=%v", rwConn, err)
	}

	// Missing TableIdentity must be rejected fail-closed with ErrSchemaChanged.
	ae = nil
	_, err = changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS",
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-noid",
			Values: map[string]dto.NewCellValue{"ID": {Mode: dto.CellInputLiteral, Text: "1"}, "TITLE": {Mode: dto.CellInputLiteral, Text: "NoID"}},
		}},
	})
	if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
		t.Fatalf("expected ErrSchemaChanged when Oracle TableIdentity omitted, got %v", err)
	}

	prev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID:  rwConn.ID,
		Database:      "FREEPDB1",
		Schema:        "HESPER_OWNER",
		Table:         "ORDERS",
		TableIdentity: oraID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-1",
			Values: map[string]dto.NewCellValue{
				"ID":    {Mode: dto.CellInputLiteral, Text: "3"},
				"TITLE": {Mode: dto.CellInputLiteral, Text: "OracleRow"},
			},
		}},
	})
	if err != nil || !prev.IsProduction || prev.InsertCount != 1 || prev.Steps[0].SQL != `INSERT INTO "HESPER_OWNER"."ORDERS" ("ID", "TITLE") VALUES (:1, :2)` {
		t.Fatalf("unexpected Oracle preview response: %+v err=%v", prev, err)
	}

	applyRes, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: prev.PlanID})
	if err != nil || applyRes.Outcome != dto.GridApplyCommitted || applyRes.AppliedCount != 1 {
		t.Fatalf("ApplyGridChanges Oracle: resp=%+v err=%v", applyRes, err)
	}
	// Repeat Apply returns cached Committed without re-executing!
	repeatRes, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: prev.PlanID})
	if err != nil || repeatRes.Outcome != dto.GridApplyCommitted || len(opener.execStmts) != 1 {
		t.Fatalf("repeat Apply must not re-execute: resp=%+v err=%v execs=%d", repeatRes, err, len(opener.execStmts))
	}

	// 3. CommitOutcomeUnknown caches terminal Unknown and blocks repeat execution.
	opener.mu.Lock()
	opener.commitResult = driver.CommitResult{
		Outcome: driver.CommitOutcomeUnknown,
		Err: &dto.AppError{
			Code:      dto.ErrCommitOutcomeUnknown,
			Message:   "Oracle 提交结果未知",
			Detail:    "ORA-03113",
			RetrySafe: false,
			Session:   dto.SessionCommitUnknown,
		},
	}
	opener.mu.Unlock()
	prevUnk, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS", TableIdentity: oraID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-unk",
			Values: map[string]dto.NewCellValue{"ID": {Mode: dto.CellInputLiteral, Text: "4"}, "TITLE": {Mode: dto.CellInputLiteral, Text: "UnknownRow"}},
		}},
	})
	if err != nil {
		t.Fatalf("Preview Unknown: %v", err)
	}
	unkRes, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: prevUnk.PlanID})
	if err != nil || unkRes.Outcome != dto.GridApplyUnknown || unkRes.Error == nil || unkRes.Error.Code != dto.ErrCommitOutcomeUnknown || unkRes.Error.RetrySafe {
		t.Fatalf("expected GridApplyUnknown + RetrySafe=false, got resp=%+v err=%v", unkRes, err)
	}
	unkReplay, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: prevUnk.PlanID})
	if err != nil || unkReplay.Outcome != dto.GridApplyUnknown || len(opener.execStmts) != 2 {
		t.Fatalf("replayed Unknown must not re-execute: resp=%+v err=%v execs=%d", unkReplay, err, len(opener.execStmts))
	}

	// 4. Editing connection ReadOnly=false -> true after Preview invalidates plan BEFORE execution.
	opener.mu.Lock()
	opener.commitResult = driver.CommitResult{}
	opener.mu.Unlock()
	prevInv, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS", TableIdentity: oraID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-inv",
			Values: map[string]dto.NewCellValue{"ID": {Mode: dto.CellInputLiteral, Text: "5"}, "TITLE": {Mode: dto.CellInputLiteral, Text: "Stale"}},
		}},
	})
	if err != nil {
		t.Fatalf("Preview Inv: %v", err)
	}
	if _, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID:       rwConn.ID,
		Name:     "Oracle RW->RO",
		Driver:   dto.EngineOracle,
		EnvColor: "red",
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "hesper_owner", DefaultDatabase: "FREEPDB1"},
	}); err != nil {
		t.Fatalf("SaveConnection toggle RO: %v", err)
	}
	invRes, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: prevInv.PlanID})
	if err != nil || invRes.Outcome != dto.GridApplyNotCommitted || invRes.Error == nil || invRes.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ErrPlanInvalidated after toggling ReadOnly, got resp=%+v err=%v", invRes, err)
	}
	if len(opener.execStmts) != 2 {
		t.Fatalf("invalidated plan must execute 0 statements, total execs=%d", len(opener.execStmts))
	}
}
