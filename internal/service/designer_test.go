package service_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"hesper/internal/binding"
	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type designerTestStack struct {
	connSvc         *service.ConnectionService
	designerSvc     *service.DesignerService
	designerBinding *binding.DesignerBinding
	sessMgr         *session.Manager
	fakeOpener      *fake.Opener
	tmpDir          string
}

func newDesignerTestStack(t *testing.T, fb fake.FaultBehavior) *designerTestStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	fakeOp := fake.NewOpener(fb)
	reg := driver.NewRegistry()
	reg.Register(fakeOp)
	reg.Register(sqlitedrv.NewOpener())

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(resMgr.CloseAll)

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	designerSvc := service.NewDesignerService(sessMgr)
	designerSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	designerSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &designerTestStack{
		connSvc:         connSvc,
		designerSvc:     designerSvc,
		designerBinding: binding.NewDesignerBinding(designerSvc),
		sessMgr:         sessMgr,
		fakeOpener:      fakeOp,
		tmpDir:          dir,
	}
}

func TestDesignerService_CreatePreviewOffline_NoSecretNoDial(t *testing.T) {
	ctx := context.Background()
	st := newDesignerTestStack(t, fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
	})

	connDTO, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "offline-pg",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{
			Host:            "127.0.0.1",
			Port:            5432,
			Username:        "postgres",
			DefaultDatabase: "appdb",
		},
		Password:       "secret-never-read",
		UpdatePassword: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}

	// Preview in create mode MUST NOT dial or open any physical connection!
	plan, err := st.designerBinding.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID,
		Database:     "appdb",
		Schema:       "public",
		Mode:         dto.TableDesignModeCreate,
		Draft: dto.TableDesignSpec{
			Table: "offline_tbl",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "title", DataType: "TEXT", Nullable: false},
			},
		},
	})
	if err != nil {
		t.Fatalf("PreviewTableDesign create offline: %v", err)
	}
	if !plan.CanApply || len(plan.Steps) != 1 {
		t.Fatalf("expected valid 1-step preview plan: %+v", plan)
	}
	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("create preview must NOT open any DB connection, opened=%d", st.fakeOpener.Opened.Load())
	}
}

func TestDesignerService_SnapshotInvalidation_ReadOnly_ProdConfirm_SchemaChanged(t *testing.T) {
	ctx := context.Background()
	st := newDesignerTestStack(t, fake.FaultBehavior{})

	dbA := filepath.Join(st.tmpDir, "a.db")
	dbB := filepath.Join(st.tmpDir, "b.db")
	for _, p := range []string{dbA, dbB} {
		db, err := sql.Open("sqlite", p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
	}

	t.Run("ErrPlanInvalidated_WhenConnectionTargetEditedAfterPreview", func(t *testing.T) {
		connDTO, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-snap",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: dbA},
		})
		if err != nil {
			t.Fatal(err)
		}

		plan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: connDTO.ID,
			Database:     "main",
			Mode:         dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "created_in_a",
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
			},
		})
		if err != nil || !plan.CanApply {
			t.Fatalf("preview failed: plan=%+v err=%v", plan, err)
		}

		// User edits the connection profile from a.db -> b.db after preview!
		if _, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			ID:     connDTO.ID,
			Name:   "sq-snap",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: dbB},
		}); err != nil {
			t.Fatal(err)
		}

		_, err = st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:   connDTO.ID,
			Database:       "main",
			Mode:           dto.TableDesignModeCreate,
			Draft:          dto.TableDesignSpec{Table: "created_in_a", Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}}},
			TargetSnapshot: plan.TargetSnapshot,
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ErrPlanInvalidated when target file edited after preview, got %v", err)
		}
	})

	t.Run("ReadOnlyAllowsLoadAndPreviewButBlocksApply", func(t *testing.T) {
		roConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:     "sq-ro",
			Driver:   dto.EngineSQLite,
			ReadOnly: true,
			Params:   dto.ConnectionParams{FilePath: dbA},
		})
		if err != nil {
			t.Fatal(err)
		}

		spec, err := st.designerBinding.LoadTableDesign(ctx, roConn.ID, "main", "", "notes")
		if err != nil || !spec.ReadOnly || len(spec.Columns) != 2 {
			t.Fatalf("LoadTableDesign on RO failed: spec=%+v err=%v", spec, err)
		}

		draft := *spec
		draft.Columns = append(draft.Columns, dto.DesignerColumn{Name: "tag", DataType: "TEXT", Nullable: true})
		plan, err := st.designerBinding.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID:        roConn.ID,
			Database:            "main",
			Mode:                dto.TableDesignModeAlter,
			OriginalTable:       "notes",
			Draft:               draft,
			OriginalFingerprint: spec.Fingerprint,
		})
		if err != nil || plan.CanApply || len(plan.Steps) == 0 {
			t.Fatalf("RO preview should return SQL steps with CanApply=false: plan=%+v err=%v", plan, err)
		}

		_, err = st.designerBinding.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:        roConn.ID,
			Database:            "main",
			Mode:                dto.TableDesignModeAlter,
			OriginalTable:       "notes",
			Draft:               draft,
			OriginalFingerprint: spec.Fingerprint,
			TargetSnapshot:      plan.TargetSnapshot,
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
			t.Fatalf("expected ErrReadOnlyDenied on RO apply, got %v", err)
		}
	})

	t.Run("RedProductionEnforcesConfirmTextBeforeApply", func(t *testing.T) {
		prodConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:     "prod-sqlite",
			Driver:   dto.EngineSQLite,
			EnvColor: "red",
			Params:   dto.ConnectionParams{FilePath: dbA},
		})
		if err != nil {
			t.Fatal(err)
		}

		draft := dto.TableDesignSpec{
			Table:   "prod_ledger",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
		}
		plan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: prodConn.ID,
			Database:     "main",
			Mode:         dto.TableDesignModeCreate,
			Draft:        draft,
		})
		if err != nil || !plan.CanApply || plan.ConfirmTarget != "prod_ledger" {
			t.Fatalf("unexpected prod preview: plan=%+v err=%v", plan, err)
		}

		// Wrong confirm text must fail closed!
		_, err = st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:   prodConn.ID,
			Database:       "main",
			Mode:           dto.TableDesignModeCreate,
			Draft:          draft,
			TargetSnapshot: plan.TargetSnapshot,
			ConfirmText:    "wrong",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument for wrong prod ConfirmText, got %v", err)
		}

		// Exact confirm text succeeds!
		rep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:   prodConn.ID,
			Database:       "main",
			Mode:           dto.TableDesignModeCreate,
			Draft:          draft,
			TargetSnapshot: plan.TargetSnapshot,
			ConfirmText:    plan.ConfirmTarget,
		})
		if err != nil || rep.OverallStatus != "succeeded" {
			t.Fatalf("expected prod create to succeed with exact ConfirmText: rep=%+v err=%v", rep, err)
		}
	})

	t.Run("ErrSchemaChanged_WhenConcurrentDDLRunsBetweenPreviewAndApply", func(t *testing.T) {
		rwConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-drift",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: dbA},
		})
		if err != nil {
			t.Fatal(err)
		}

		spec, err := st.designerSvc.LoadTableDesign(ctx, rwConn.ID, "main", "", "notes")
		if err != nil {
			t.Fatal(err)
		}
		draft := *spec
		draft.Columns = append(draft.Columns, dto.DesignerColumn{Name: "from_designer", DataType: "TEXT", Nullable: true})

		plan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID:        rwConn.ID,
			Database:            "main",
			Mode:                dto.TableDesignModeAlter,
			OriginalTable:       "notes",
			Draft:               draft,
			OriginalFingerprint: spec.Fingerprint,
		})
		if err != nil || !plan.CanApply {
			t.Fatalf("preview alter failed: plan=%+v err=%v", plan, err)
		}

		// Simulate concurrent external DDL modifying the table before Apply!
		extDB, err := sql.Open("sqlite", dbA)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := extDB.Exec(`ALTER TABLE notes ADD COLUMN external_col INTEGER`); err != nil {
			_ = extDB.Close()
			t.Fatal(err)
		}
		_ = extDB.Close()

		_, err = st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:        rwConn.ID,
			Database:            "main",
			Mode:                dto.TableDesignModeAlter,
			OriginalTable:       "notes",
			Draft:               draft,
			OriginalFingerprint: plan.OriginalFingerprint,
			TargetSnapshot:      plan.TargetSnapshot,
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
			t.Fatalf("expected ErrSchemaChanged after concurrent DDL, got %v", err)
		}
	})

	t.Run("FaultInjection_DropAfterPartialResponseViaFakeDriver", func(t *testing.T) {
		fakeSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
		})
		fc, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-drop",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}
		draft := dto.TableDesignSpec{
			Table:   "t_drop",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		plan, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID,
			Database:     "app",
			Mode:         dto.TableDesignModeCreate,
			Draft:        draft,
		})
		if err != nil || !plan.CanApply {
			t.Fatalf("fake preview failed: plan=%+v err=%v", plan, err)
		}
		rep, err := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:   fc.ID,
			Database:       "app",
			Mode:           dto.TableDesignModeCreate,
			Draft:          draft,
			TargetSnapshot: plan.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("ApplyTableDesign should return outcome_unknown report, got err=%v", err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL || rep.UnknownCount != 1 {
			t.Fatalf("expected outcome_unknown report on DropAfterPartialResponse: %+v", rep)
		}

		// Blind retry on the same target MUST be blocked with ErrCommitOutcomeUnknown until LoadTableDesign verifies state!
		_, retryErr := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:   fc.ID,
			Database:       "app",
			Mode:           dto.TableDesignModeCreate,
			Draft:          draft,
			TargetSnapshot: plan.TargetSnapshot,
		})
		var ae *dto.AppError
		if !errors.As(retryErr, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("expected ErrCommitOutcomeUnknown blocking blind retry after outcome_unknown, got %v", retryErr)
		}

		// Verifying live state via LoadTableDesign (e.g. confirming table does not exist -> ErrNotFound)
		// clears the reconciliation lock cleanly!
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:     dto.EngineMySQL,
			DesignInspectErr: dto.NewAppError(dto.ErrNotFound, "table not found", "t_drop"),
		})
		_, loadErr := fakeSt.designerSvc.LoadTableDesign(ctx, fc.ID, "app", "", "t_drop")
		if !errors.As(loadErr, &ae) || ae.Code != dto.ErrNotFound {
			t.Fatalf("expected ErrNotFound from LoadTableDesign verification, got %v", loadErr)
		}

		// After verified reconciliation, ApplyTableDesign is permitted again!
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
		})
		rep2, err2 := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID:   fc.ID,
			Database:       "app",
			Mode:           dto.TableDesignModeCreate,
			Draft:          draft,
			TargetSnapshot: plan.TargetSnapshot,
		})
		if err2 != nil || rep2.OverallStatus != "succeeded" {
			t.Fatalf("expected ApplyTableDesign to succeed after LoadTableDesign reconciliation: rep=%+v err=%v", rep2, err2)
		}
	})

	t.Run("ConcurrentApplySameScopeReturnsConcurrencyConflict", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseWorker := func() {
			releaseOnce.Do(func() { close(release) })
		}
		t.Cleanup(releaseWorker)

		fakeSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			OnExecStart: func(_ int, _ driver.BoundStatement) {
				close(started)
				<-release
			},
		})
		fc, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-busy",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}
		draft := dto.TableDesignSpec{
			Table:   "t_busy",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		plan, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: plan.TargetSnapshot,
		}
		done1 := make(chan error, 1)
		go func() {
			_, e := fakeSt.designerSvc.ApplyTableDesign(ctx, req)
			done1 <- e
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first ApplyTableDesign to enter execution")
		}

		ctx2, cancel2 := context.WithTimeout(ctx, 3*time.Second)
		defer cancel2()
		_, err2 := fakeSt.designerSvc.ApplyTableDesign(ctx2, req)
		releaseWorker()
		select {
		case err1 := <-done1:
			if err1 != nil {
				t.Fatalf("first ApplyTableDesign failed: %v", err1)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first ApplyTableDesign worker to finish")
		}
		var ae *dto.AppError
		if !errors.As(err2, &ae) || ae.Code != dto.ErrConcurrencyConflict {
			t.Fatalf("expected ErrConcurrencyConflict for overlapping ApplyTableDesign, got %v", err2)
		}
	})

	t.Run("OutcomeUnknownLock_GenerationAndTargetIdentityIsolation", func(t *testing.T) {
		inspectEntered := make(chan struct{})
		releaseInspect := make(chan struct{})
		var releaseInspectOnce sync.Once
		unblockInspect := func() {
			releaseInspectOnce.Do(func() { close(releaseInspect) })
		}
		t.Cleanup(unblockInspect)

		fakeSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
			OnInspectDesign: func(_ context.Context, _, _, table string) (*dto.TableDesignSpec, error) {
				close(inspectEntered)
				<-releaseInspect
				return nil, dto.NewAppError(dto.ErrNotFound, "table not found", table)
			},
		})
		fc, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-host-a",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "host-a.local", Port: 3306, DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}
		draft := dto.TableDesignSpec{
			Table:   "t_gen",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		planA, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate, Draft: draft,
		})
		if err != nil || !planA.CanApply {
			t.Fatalf("preview Host A failed: plan=%+v err=%v", planA, err)
		}

		// 1. Start a concurrent LoadTableDesign BEFORE ApplyTableDesign hits outcome_unknown,
		//    and hold it inside OnInspectDesign until AFTER outcome_unknown is recorded!
		staleLoadDone := make(chan error, 1)
		go func() {
			_, lerr := fakeSt.designerSvc.LoadTableDesign(ctx, fc.ID, "app", "", "t_gen")
			staleLoadDone <- lerr
		}()
		select {
		case <-inspectEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stale LoadTableDesign to enter InspectTableDesign")
		}

		rep, err := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: planA.TargetSnapshot,
		})
		if err != nil || rep.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected outcome_unknown on Host A, got rep=%+v err=%v", rep, err)
		}

		// Release the stale LoadTableDesign (started before gen=1); its ErrNotFound MUST NOT clear the lock!
		unblockInspect()
		select {
		case lerr := <-staleLoadDone:
			var lae *dto.AppError
			if !errors.As(lerr, &lae) || lae.Code != dto.ErrNotFound {
				t.Fatalf("expected ErrNotFound from stale LoadTableDesign, got %v", lerr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stale LoadTableDesign to complete")
		}

		_, retryErr := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: planA.TargetSnapshot,
		})
		var ae *dto.AppError
		if !errors.As(retryErr, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("stale concurrent LoadTableDesign must NOT clear newer outcome_unknown lock; got %v", retryErr)
		}

		// 2. Edit the connection profile to Host B, run LoadTableDesign on Host B, then edit back to Host A.
		//    Loading Host B MUST NOT clear Host A's outcome_unknown lock!
		if _, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			ID:     fc.ID,
			Name:   "fake-host-b",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "host-b.local", Port: 3306, DefaultDatabase: "app"},
		}); err != nil {
			t.Fatal(err)
		}
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"t_gen": {Table: "t_gen", Fingerprint: "fp-b", Columns: draft.Columns},
			},
		})
		if specB, err := fakeSt.designerSvc.LoadTableDesign(ctx, fc.ID, "app", "", "t_gen"); err != nil || specB.Fingerprint != "fp-b" {
			t.Fatalf("LoadTableDesign on Host B failed: spec=%+v err=%v", specB, err)
		}

		// Switch connection back to Host A and preview cleanly -> Apply MUST STILL be blocked by Host A's lock!
		if _, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			ID:     fc.ID,
			Name:   "fake-host-a",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "host-a.local", Port: 3306, DefaultDatabase: "app"},
		}); err != nil {
			t.Fatal(err)
		}
		planA2, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate, Draft: draft,
		})
		if err != nil || !planA2.CanApply {
			t.Fatalf("re-preview on Host A failed: plan=%+v err=%v", planA2, err)
		}
		_, errBackA := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: planA2.TargetSnapshot,
		})
		if !errors.As(errBackA, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("Host B LoadTableDesign must NOT clear Host A lock; got %v", errBackA)
		}

		// 3. Reconciling Host A directly clears Host A's lock and allows Apply to succeed!
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:     dto.EngineMySQL,
			DesignInspectErr: dto.NewAppError(dto.ErrNotFound, "table not found", "t_gen"),
		})
		_, _ = fakeSt.designerSvc.LoadTableDesign(ctx, fc.ID, "app", "", "t_gen")
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{DetectedType: dto.EngineMySQL})
		repOK, errOK := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: planA2.TargetSnapshot,
		})
		if errOK != nil || repOK.OverallStatus != "succeeded" {
			t.Fatalf("expected Apply on Host A to succeed after Host A LoadTableDesign reconciliation: rep=%+v err=%v", repOK, errOK)
		}
	})

	t.Run("ConcurrentDualApply_OutcomeUnknownBlocksPenetrationUnderScope", func(t *testing.T) {
		fakeSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
		})
		fc, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-dual-apply",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}
		draft := dto.TableDesignSpec{
			Table:   "t_dual",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		plan, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: plan.TargetSnapshot,
		}

		// Launch 6 concurrent Apply goroutines simultaneously on the same target:
		// EXACTLY 1 executes (and hits outcome_unknown); EVERY other goroutine MUST fail closed with
		// ErrConcurrencyConflict or ErrCommitOutcomeUnknown without ever executing a second statement!
		const workers = 6
		startGate := make(chan struct{})
		type applyRes struct {
			rep *dto.MigrationReport
			err error
		}
		results := make(chan applyRes, workers)
		for i := 0; i < workers; i++ {
			go func() {
				<-startGate
				r, e := fakeSt.designerSvc.ApplyTableDesign(ctx, req)
				results <- applyRes{rep: r, err: e}
			}()
		}
		close(startGate)

		unknownReports := 0
		blockedCount := 0
		for i := 0; i < workers; i++ {
			res := <-results
			if res.err == nil && res.rep != nil && res.rep.OverallStatus == "outcome_unknown" {
				unknownReports++
				continue
			}
			var ae *dto.AppError
			if errors.As(res.err, &ae) && (ae.Code == dto.ErrConcurrencyConflict || ae.Code == dto.ErrCommitOutcomeUnknown) {
				blockedCount++
				continue
			}
			t.Fatalf("unexpected concurrent apply result: rep=%+v err=%v", res.rep, res.err)
		}
		if unknownReports != 1 || blockedCount != workers-1 {
			t.Fatalf("expected 1 outcome_unknown + %d blocked, got unknown=%d blocked=%d", workers-1, unknownReports, blockedCount)
		}
		if execCount := len(fakeSt.fakeOpener.ExecutedStatements()); execCount != 1 {
			t.Fatalf("second concurrent Apply penetrated to execution: executed %d statements, want 1", execCount)
		}
	})

	t.Run("SQLiteCaseInsensitiveNormalization_And_AllowNotFoundClearPolicy", func(t *testing.T) {
		// 1. SQLite db ("", "MAIN", "main") and ASCII table case ("Items", "ITEMS", "items")
		//    must map to the exact same concurrency scope & unresolvedUnknown lock key!
		fakeSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType:             dto.EngineSQLite,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
		})
		fc, err := fakeSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-sqlite-norm",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{FilePath: filepath.Join(fakeSt.tmpDir, "norm.db")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fakeSt.connSvc.Connect(ctx, fc.ID); err != nil {
			t.Fatalf("connect fake SQLite conn so InspectTargetSnapshot detects SQLite dialect: %v", err)
		}
		origSpec := &dto.TableDesignSpec{
			Table:       "Items",
			Fingerprint: "fp-items-1",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
			},
		}
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:             dto.EngineSQLite,
			DropAfterPartialResponse: true,
			DropAtStep:               3, // 1=BEGIN IMMEDIATE, 2=CREATE TABLE, 3=COMMIT -> drop on COMMIT!
			ExecErrAtStep:            map[int]error{4: errors.New("session lost during rollback")},
			DesignSpecs:              map[string]*dto.TableDesignSpec{"Items": origSpec},
		})
		draftCreate := dto.TableDesignSpec{
			Table:   "Items",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
		}
		planC, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID, Database: "", Mode: dto.TableDesignModeCreate, Draft: draftCreate,
		})
		if err != nil || !planC.CanApply {
			t.Fatalf("SQLite create preview failed: plan=%+v err=%v", planC, err)
		}
		repC, err := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "", Mode: dto.TableDesignModeCreate,
			Draft: draftCreate, TargetSnapshot: planC.TargetSnapshot,
		})
		if err != nil || repC.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected outcome_unknown, got rep=%+v err=%v", repC, err)
		}

		// Retrying with Database="MAIN" and Table="ITEMS" MUST hit the exact same lock!
		draftUpper := dto.TableDesignSpec{
			Table:   "ITEMS",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
		}
		planUpper, err := fakeSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: fc.ID, Database: "MAIN", Mode: dto.TableDesignModeCreate, Draft: draftUpper,
		})
		if err != nil || !planUpper.CanApply {
			t.Fatalf("SQLite MAIN preview failed: plan=%+v err=%v", planUpper, err)
		}
		_, errUpper := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "MAIN", Mode: dto.TableDesignModeCreate,
			Draft: draftUpper, TargetSnapshot: planUpper.TargetSnapshot,
		})
		var ae *dto.AppError
		if !errors.As(errUpper, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("SQLite MAIN/ITEMS must not bypass empty-db/Items outcome_unknown lock; got %v", errUpper)
		}

		// Reconciling via LoadTableDesign(db="main", table="items") with ErrNotFound clears CREATE lock!
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:     dto.EngineSQLite,
			DesignInspectErr: dto.NewAppError(dto.ErrNotFound, "not found", "items"),
		})
		_, _ = fakeSt.designerSvc.LoadTableDesign(ctx, fc.ID, "main", "", "items")
		fakeSt.fakeOpener.SetBehavior(fake.FaultBehavior{DetectedType: dto.EngineSQLite})
		repOK, errOK := fakeSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: fc.ID, Database: "", Mode: dto.TableDesignModeCreate,
			Draft: draftCreate, TargetSnapshot: planC.TargetSnapshot,
		})
		if errOK != nil || repOK.OverallStatus != "succeeded" {
			t.Fatalf("expected CREATE lock cleared after main/items LoadTableDesign ErrNotFound: rep=%+v err=%v", repOK, errOK)
		}

		// 2. In-place ALTER outcome_unknown: allowNotFoundClear=false -> ErrNotFound MUST NOT unlock!
		alterSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table:       "orders",
					Fingerprint: "fp-ord-1",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
					},
				},
			},
		})
		mc, err := alterSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-my-alter",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}
		alterDraft := dto.TableDesignSpec{
			Table: "orders",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "note", DataType: "VARCHAR(64)", Nullable: true},
			},
		}
		planA, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: alterDraft, OriginalFingerprint: "fp-ord-1",
		})
		if err != nil || !planA.CanApply {
			t.Fatalf("alter preview failed: plan=%+v err=%v", planA, err)
		}
		repA, err := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: alterDraft,
			OriginalFingerprint: "fp-ord-1", TargetSnapshot: planA.TargetSnapshot,
		})
		if err != nil || repA.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected alter outcome_unknown: rep=%+v err=%v", repA, err)
		}

		// ErrNotFound during LoadTableDesign on an in-place ALTER target MUST NOT clear the lock!
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:     dto.EngineMySQL,
			DesignInspectErr: dto.NewAppError(dto.ErrNotFound, "not visible", "orders"),
		})
		_, notFoundErr := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders")
		if !errors.As(notFoundErr, &ae) || ae.Code != dto.ErrNotFound {
			t.Fatalf("expected ErrNotFound from LoadTableDesign(orders), got %v", notFoundErr)
		}
		_, errStillLocked := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: alterDraft,
			OriginalFingerprint: "fp-ord-1", TargetSnapshot: planA.TargetSnapshot,
		})
		if !errors.As(errStillLocked, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("ErrNotFound must NOT clear in-place ALTER outcome_unknown lock; got %v", errStillLocked)
		}

		// Live LoadTableDesign SUCCESS DOES clear the in-place ALTER lock!
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table:       "orders",
					Fingerprint: "fp-ord-1",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
					},
				},
			},
		})
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders"); err != nil {
			t.Fatalf("live LoadTableDesign reconciliation failed: %v", err)
		}
		repAfter, errAfter := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: alterDraft,
			OriginalFingerprint: "fp-ord-1", TargetSnapshot: planA.TargetSnapshot,
		})
		if errAfter != nil || repAfter.OverallStatus != "succeeded" {
			t.Fatalf("expected in-place ALTER to succeed after live LoadTableDesign reconciliation: rep=%+v err=%v", repAfter, errAfter)
		}

		// 3. ALTER rename (`orders` -> `orders_v2`) outcome_unknown:
		//    - `orders_v2` has allowNotFoundClear=true (ErrNotFound clears new table's lock)
		//    - `orders` has allowNotFoundClear=false (ErrNotFound must NOT clear original table's lock!)
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table:       "orders",
					Fingerprint: "fp-ord-2",
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
					},
				},
			},
		})
		renameDraft := dto.TableDesignSpec{
			Table: "orders_v2",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
			},
		}
		planRen, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft, OriginalFingerprint: "fp-ord-2",
		})
		if err != nil || !planRen.CanApply {
			t.Fatalf("rename preview failed: plan=%+v err=%v", planRen, err)
		}
		repRen, err := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft,
			OriginalFingerprint: "fp-ord-2", TargetSnapshot: planRen.TargetSnapshot,
		})
		if err != nil || repRen.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected rename outcome_unknown: rep=%+v err=%v", repRen, err)
		}
		// ErrNotFound clears `orders_v2` (rename destination) but MUST NOT clear `orders`!
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:     dto.EngineMySQL,
			DesignInspectErr: dto.NewAppError(dto.ErrNotFound, "not found", ""),
		})
		_, _ = alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders_v2")
		_, _ = alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders")

		// Creating a new table named `orders_v2` is now allowed (orders_v2 lock cleared by ErrNotFound),
		// while altering `orders` is STILL blocked until live LoadTableDesign("orders") succeeds!
		planNewV2, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeCreate, Draft: renameDraft,
		})
		if err != nil || !planNewV2.CanApply {
			t.Fatalf("create orders_v2 preview failed: %+v err=%v", planNewV2, err)
		}
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{DetectedType: dto.EngineMySQL})
		if repV2, errV2 := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: renameDraft, TargetSnapshot: planNewV2.TargetSnapshot,
		}); errV2 != nil || repV2.OverallStatus != "succeeded" {
			t.Fatalf("expected orders_v2 lock cleared by ErrNotFound on rename destination: rep=%+v err=%v", repV2, errV2)
		}
		_, errOrigStillLocked := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: alterDraft,
			OriginalFingerprint: "fp-ord-2", TargetSnapshot: planRen.TargetSnapshot,
		})
		if !errors.As(errOrigStillLocked, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("original table orders must remain locked on ErrNotFound after rename outcome_unknown; got %v", errOrigStillLocked)
		}

		// 4. Linked rename reconciliation:
		//    4a. Unrelated concurrent CREATE TABLE orders_v3 while `orders` STILL EXISTS must NOT unlock `orders`!
		//    4b. Different TableIdentity (RelationOID mismatch) even if `orders` is gone must NOT unlock `orders`!
		//    4c. Matching TableIdentity + same-conn probe confirming `orders` is ErrNotFound DOES unlock `orders`!
		origIdent := &dto.TableIdentity{DatabaseOID: 10, SchemaOID: 20, RelationOID: 1001}
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table:         "orders",
					Fingerprint:   "fp-ord-3",
					TableIdentity: origIdent,
					Columns: []dto.DesignerColumn{
						{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true},
					},
				},
			},
		})
		// Clear prior `orders` lock via live inspect so we start a clean linked rename test.
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders"); err != nil {
			t.Fatal(err)
		}
		renameDraft3 := dto.TableDesignSpec{
			Table:         "orders_v3",
			TableIdentity: origIdent,
			Columns:       []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		planRen3, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft3, OriginalFingerprint: "fp-ord-3",
		})
		if err != nil || !planRen3.CanApply {
			t.Fatalf("rename3 preview failed: %+v err=%v", planRen3, err)
		}
		repRen3, err := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft3,
			OriginalFingerprint: "fp-ord-3", TargetSnapshot: planRen3.TargetSnapshot,
		})
		if err != nil || repRen3.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected rename3 outcome_unknown: rep=%+v err=%v", repRen3, err)
		}

		// 4a. Unrelated concurrent session created `orders_v3` while `orders` STILL EXISTS ->
		//     LoadTableDesign("orders_v3") succeeds, clearing `orders_v3`, while `orders` MUST STAY LOCKED!
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table:         "orders",
					Fingerprint:   "fp-ord-3",
					TableIdentity: origIdent,
					Columns:       []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
				"orders_v3": {
					Table:         "orders_v3",
					Fingerprint:   "fp-ord-v3-unrelated",
					TableIdentity: origIdent,
					Columns:       []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders_v3"); err != nil {
			t.Fatalf("LoadTableDesign(orders_v3) failed: %v", err)
		}
		planRecreateOrig, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{Table: "orders", Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}}},
		})
		if err != nil || !planRecreateOrig.CanApply {
			t.Fatalf("recreate orders preview failed: %+v err=%v", planRecreateOrig, err)
		}
		_, errStillBlockedBecauseOrigExists := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft:          dto.TableDesignSpec{Table: "orders", Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}}},
			TargetSnapshot: planRecreateOrig.TargetSnapshot,
		})
		if !errors.As(errStillBlockedBecauseOrigExists, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("LoadTableDesign(orders_v3) must NOT unlock `orders` when `orders` still exists; got %v", errStillBlockedBecauseOrigExists)
		}

		// 4b. Re-lock rename (`orders` -> `orders_v4`) and return mismatched TableIdentity (RelationOID 9999 != 1001)
		//     even when `orders` is ErrNotFound -> `orders` MUST STAY LOCKED!
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders"); err != nil {
			t.Fatal(err)
		}
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table: "orders", Fingerprint: "fp-ord-4", TableIdentity: origIdent,
					Columns: []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		renameDraft4 := dto.TableDesignSpec{
			Table: "orders_v4", TableIdentity: origIdent,
			Columns: []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		planRen4, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft4, OriginalFingerprint: "fp-ord-4",
		})
		if err != nil || !planRen4.CanApply {
			t.Fatal(err)
		}
		if rep4, err := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft4,
			OriginalFingerprint: "fp-ord-4", TargetSnapshot: planRen4.TargetSnapshot,
		}); err != nil || rep4.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected rename4 outcome_unknown: rep=%+v err=%v", rep4, err)
		}
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders_v4": {
					Table: "orders_v4", Fingerprint: "fp-ord-v4",
					TableIdentity: &dto.TableIdentity{DatabaseOID: 10, SchemaOID: 20, RelationOID: 9999}, // mismatch!
					Columns:       []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders_v4"); err != nil {
			t.Fatal(err)
		}
		_, errOIDMismatch := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft:          dto.TableDesignSpec{Table: "orders", Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}}},
			TargetSnapshot: planRecreateOrig.TargetSnapshot,
		})
		if !errors.As(errOIDMismatch, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("TableIdentity mismatch on orders_v4 must NOT unlock `orders`; got %v", errOIDMismatch)
		}

		// 4c. Matching TableIdentity + same-connection probe confirming `orders` is ErrNotFound DOES unlock `orders`!
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table: "orders", Fingerprint: "fp-ord-5", TableIdentity: origIdent,
					Columns: []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders"); err != nil {
			t.Fatal(err)
		}
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:             dto.EngineMySQL,
			DropAfterPartialResponse: true,
			DropAtStep:               1,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders": {
					Table: "orders", Fingerprint: "fp-ord-5", TableIdentity: origIdent,
					Columns: []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		renameDraft5 := dto.TableDesignSpec{
			Table: "orders_v5", TableIdentity: origIdent,
			Columns: []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		planRen5, err := alterSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft5, OriginalFingerprint: "fp-ord-5",
		})
		if err != nil || !planRen5.CanApply {
			t.Fatal(err)
		}
		if rep5, err := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Draft: renameDraft5,
			OriginalFingerprint: "fp-ord-5", TargetSnapshot: planRen5.TargetSnapshot,
		}); err != nil || rep5.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected rename5 outcome_unknown: rep=%+v err=%v", rep5, err)
		}
		// Only `orders_v5` exists (same TableIdentity) -> same-conn probe for `orders` returns ErrNotFound!
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineMySQL,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"orders_v5": {
					Table: "orders_v5", Fingerprint: "fp-ord-v5", TableIdentity: origIdent,
					Columns: []dto.DesignerColumn{{OriginalName: "id", Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		if _, err := alterSt.designerSvc.LoadTableDesign(ctx, mc.ID, "app", "", "orders_v5"); err != nil {
			t.Fatalf("LoadTableDesign(orders_v5) failed: %v", err)
		}
		alterSt.fakeOpener.SetBehavior(fake.FaultBehavior{DetectedType: dto.EngineMySQL})
		if repRec, errRec := alterSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: mc.ID, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft:          dto.TableDesignSpec{Table: "orders", Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}}},
			TargetSnapshot: planRecreateOrig.TargetSnapshot,
		}); errRec != nil || repRec.OverallStatus != "succeeded" {
			t.Fatalf("expected linked source table `orders` lock released after verified rename to orders_v5: rep=%+v err=%v", repRec, errRec)
		}
	})

	t.Run("SQLiteSharedFilePathAndSchemaNormalizationAcrossProfiles", func(t *testing.T) {
		execEntered := make(chan struct{})
		releaseExec := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseExec) }) }
		t.Cleanup(unblock)

		sharedSt := newDesignerTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EngineSQLite,
		})
		rawPathA := filepath.Join(sharedSt.tmpDir, "shared.db")
		// Build a literal uncleaned "." segment without filepath.Join collapsing it, and assert distinct strings!
		sep := string(filepath.Separator)
		rawPathB := sharedSt.tmpDir + sep + "." + sep + "shared.db"
		if rawPathA == rawPathB {
			t.Fatalf("expected rawPathA != rawPathB to exercise path normalization, both=%q", rawPathA)
		}

		connA, err := sharedSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-profile-a",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{FilePath: rawPathA},
		})
		if err != nil {
			t.Fatal(err)
		}
		connB, err := sharedSt.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-profile-b",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{FilePath: rawPathB},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sharedSt.connSvc.Connect(ctx, connA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := sharedSt.connSvc.Connect(ctx, connB.ID); err != nil {
			t.Fatal(err)
		}

		draft := dto.TableDesignSpec{
			Table:   "SharedItems",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
		}
		planA, err := sharedSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: connA.ID, Database: "", Schema: "", Mode: dto.TableDesignModeCreate, Draft: draft,
		})
		if err != nil || !planA.CanApply {
			t.Fatalf("planA failed: %+v err=%v", planA, err)
		}
		planB, err := sharedSt.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: connB.ID, Database: "MAIN", Schema: "main", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{Table: "SHAREDITEMS", Columns: draft.Columns},
		})
		if err != nil || !planB.CanApply {
			t.Fatalf("planB failed: %+v err=%v", planB, err)
		}

		// 1. Concurrent Apply across two DIFFERENT saved profiles pointing to the SAME SQLite file
		//    must collide with ErrConcurrencyConflict!
		sharedSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EngineSQLite,
			OnExecStart: func(step int, _ driver.BoundStatement) {
				if step == 2 { // CREATE TABLE
					close(execEntered)
					<-releaseExec
				}
			},
		})
		doneA := make(chan error, 1)
		go func() {
			_, e := sharedSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
				ConnectionID: connA.ID, Database: "", Schema: "", Mode: dto.TableDesignModeCreate,
				Draft: draft, TargetSnapshot: planA.TargetSnapshot,
			})
			doneA <- e
		}()
		select {
		case <-execEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for profile A Apply to enter exec")
		}
		_, errB := sharedSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: connB.ID, Database: "MAIN", Schema: "main", Mode: dto.TableDesignModeCreate,
			Draft:          dto.TableDesignSpec{Table: "SHAREDITEMS", Columns: draft.Columns},
			TargetSnapshot: planB.TargetSnapshot,
		})
		unblock()
		if errA := <-doneA; errA != nil {
			t.Fatalf("profile A Apply failed: %v", errA)
		}
		var ae *dto.AppError
		if !errors.As(errB, &ae) || ae.Code != dto.ErrConcurrencyConflict {
			t.Fatalf("two profiles sharing the same SQLite file must share concurrency scope; got %v", errB)
		}

		// 2. outcome_unknown recorded via profile A (db="", schema="", table="SharedItems")
		//    MUST block profile B (db="MAIN", schema="main", table="SHAREDITEMS") with ErrCommitOutcomeUnknown!
		sharedSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:             dto.EngineSQLite,
			DropAfterPartialResponse: true,
			DropAtStep:               3, // COMMIT
			ExecErrAtStep:            map[int]error{4: errors.New("rollback lost")},
		})
		repUnk, err := sharedSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: connA.ID, Database: "", Schema: "", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: planA.TargetSnapshot,
		})
		if err != nil || repUnk.OverallStatus != "outcome_unknown" {
			t.Fatalf("expected outcome_unknown via profile A: rep=%+v err=%v", repUnk, err)
		}
		_, errBBlocked := sharedSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: connB.ID, Database: "MAIN", Schema: "main", Mode: dto.TableDesignModeCreate,
			Draft:          dto.TableDesignSpec{Table: "SHAREDITEMS", Columns: draft.Columns},
			TargetSnapshot: planB.TargetSnapshot,
		})
		if !errors.As(errBBlocked, &ae) || ae.Code != dto.ErrCommitOutcomeUnknown {
			t.Fatalf("profile B (schema=main, db=MAIN, table=SHAREDITEMS) must be blocked by profile A outcome_unknown on same SQLite file; got %v", errBBlocked)
		}

		// 3. Reconciling via LoadTableDesign on profile B (schema="MAIN", db="main", table="shareditems")
		//    clears the shared lock for profile A too!
		sharedSt.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType:     dto.EngineSQLite,
			DesignInspectErr: dto.NewAppError(dto.ErrNotFound, "not found", "shareditems"),
		})
		_, nfErr := sharedSt.designerSvc.LoadTableDesign(ctx, connB.ID, "main", "MAIN", "shareditems")
		if !errors.As(nfErr, &ae) || ae.Code != dto.ErrNotFound {
			t.Fatalf("expected ErrNotFound from profile B LoadTableDesign, got %v", nfErr)
		}
		sharedSt.fakeOpener.SetBehavior(fake.FaultBehavior{DetectedType: dto.EngineSQLite})
		if repAOK, errAOK := sharedSt.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: connA.ID, Database: "", Schema: "", Mode: dto.TableDesignModeCreate,
			Draft: draft, TargetSnapshot: planA.TargetSnapshot,
		}); errAOK != nil || repAOK.OverallStatus != "succeeded" {
			t.Fatalf("expected profile A unlocked after profile B reconciled shared SQLite file: rep=%+v err=%v", repAOK, errAOK)
		}
	})
}
