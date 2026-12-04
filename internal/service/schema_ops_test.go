package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"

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

type cleanupTestStack struct {
	connSvc    *service.ConnectionService
	schemaSvc  *service.SchemaService
	sessMgr    *session.Manager
	tunnelMgr  *tunnel.Manager
	fakeOpener *fake.Opener
	repo       *repository.LocalDB
}

func newCleanupTestStack(t *testing.T, behavior fake.FaultBehavior, extraOpeners ...func(*fake.Opener) driver.Opener) *cleanupTestStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	fakeOp := fake.NewOpener(behavior)
	reg.Register(fakeOp)
	reg.Register(sqlitedrv.NewOpener())
	for _, mk := range extraOpeners {
		reg.Register(mk(fakeOp))
	}

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(func() { resMgr.CloseAll() })

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	schemaSvc := service.NewSchemaService(sessMgr)
	schemaSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	schemaSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &cleanupTestStack{
		connSvc:    connSvc,
		schemaSvc:  schemaSvc,
		sessMgr:    sessMgr,
		tunnelMgr:  tunnelMgr,
		fakeOpener: fakeOp,
		repo:       localDB,
	}
}

func saveTestConn(t *testing.T, svc *service.ConnectionService, req dto.SaveConnectionRequest) dto.ConnectionDTO {
	t.Helper()
	saved, err := svc.SaveConnection(context.Background(), req)
	if err != nil {
		t.Fatalf("SaveConnection failed: %v", err)
	}
	return saved
}

func assertAppErrorCode(t *testing.T, err error, want dto.ErrorCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", want)
	}
	var ae *dto.AppError
	if !errors.As(err, &ae) {
		t.Fatalf("expected *dto.AppError(%s), got %T: %v", want, err, err)
	}
	if ae.Code != want {
		t.Fatalf("expected error code %s, got %s (%s)", want, ae.Code, ae.Message)
	}
}

func TestPreviewCleanup_NoSecretsNoDialAndSingleSourceSQL(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	// Save a fake connection with SSH enabled pointing to an unreachable bastion and no saved SSH password.
	// PreviewCleanup MUST succeed without touching secrets, dialing SSH, or opening DB connections.
	sshConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "prod-ssh-fake",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{
			Host:            "127.0.0.1",
			Port:            3306,
			Username:        "root",
			DefaultDatabase: "shop",
			SSH: &dto.SSHConfig{
				Enabled:        true,
				Host:           "192.0.2.1",
				Port:           22,
				Username:       "bastion",
				AuthMethod:     "password",
				SaveCredential: false,
			},
		},
		Password:       "super-secret-password",
		UpdatePassword: true,
	})

	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: sshConn.ID,
		Database:     "shop",
		Tables:       []string{"orders", "items"},
	})
	if err != nil {
		t.Fatalf("PreviewCleanup on SSH connection failed: %v", err)
	}
	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("expected PreviewCleanup to open 0 DB connections, got %d", st.fakeOpener.Opened.Load())
	}
	if prev.ConfirmTarget != "shop" {
		t.Fatalf("expected batch confirmTarget=shop, got %q", prev.ConfirmTarget)
	}
	if len(prev.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(prev.Steps))
	}
	if prev.TargetSnapshot.ConnectionID != sshConn.ID || prev.TargetSnapshot.ConfigVersion == 0 {
		t.Fatalf("unexpected target snapshot: %+v", prev.TargetSnapshot)
	}

	// Now test direct fake connection: verify executed SQL matches PreviewCleanup SQL verbatim.
	directConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "direct-fake",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{
			Host:            "127.0.0.1",
			Port:            3306,
			Username:        "root",
			DefaultDatabase: "appdb",
		},
	})

	truncPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: directConn.ID,
		Database:     "appdb",
		Tables:       []string{"t_one", "t`two"},
	})
	if err != nil {
		t.Fatalf("PreviewCleanup truncate: %v", err)
	}
	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("expected 0 opened connections during preview, got %d", st.fakeOpener.Opened.Load())
	}

	report, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   directConn.ID,
		Database:       "appdb",
		Tables:         []string{"t_one", "t`two"},
		TargetSnapshot: truncPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables: %v", err)
	}
	if report.OverallStatus != "succeeded" || report.SucceededCount != 2 {
		t.Fatalf("unexpected truncate report: %+v", report)
	}
	execLog := st.fakeOpener.ExecutedStatements()
	if len(execLog) != len(truncPrev.Steps) {
		t.Fatalf("executed %d statements, preview had %d", len(execLog), len(truncPrev.Steps))
	}
	for i, step := range truncPrev.Steps {
		if execLog[i].SQL != step.SQL {
			t.Fatalf("step %d SQL mismatch: preview=%q executed=%q", i, step.SQL, execLog[i].SQL)
		}
		if report.StepResults[i].SQL != step.SQL {
			t.Fatalf("step %d report SQL mismatch: preview=%q report=%q", i, step.SQL, report.StepResults[i].SQL)
		}
	}
}

func TestPreviewCleanup_DialectsSemanticsAndQuoting(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "pg-prod",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            "127.0.0.1",
			Port:            5432,
			Username:        "postgres",
			DefaultDatabase: "analytics",
		},
	})

	// PG batch TRUNCATE merges parent + child into ONE step with RESTRICT by default and MayAffectOtherTables=true.
	pgTrunc, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    pgConn.ID,
		Database:        "analytics",
		Schema:          `app"schema`,
		Tables:          []string{"child", `par"ent`, "child"}, // duplicate should be deduped
		RestartIdentity: true,
		Cascade:         false,
	})
	if err != nil {
		t.Fatalf("PG truncate preview failed: %v", err)
	}
	if len(pgTrunc.Steps) != 1 {
		t.Fatalf("PG batch truncate must merge into 1 step, got %d", len(pgTrunc.Steps))
	}
	if pgTrunc.PlanAtomicity != dto.AtomicitySingleStmt {
		t.Fatalf("expected single_stmt atomicity, got %s", pgTrunc.PlanAtomicity)
	}
	if !pgTrunc.MayAffectOtherTables {
		t.Fatalf("PG TRUNCATE must set MayAffectOtherTables=true even under RESTRICT (partitions/inheritance)")
	}
	wantPGSQL := `TRUNCATE TABLE "app""schema"."child", "app""schema"."par""ent" RESTART IDENTITY RESTRICT`
	if pgTrunc.Steps[0].SQL != wantPGSQL {
		t.Fatalf("PG truncate SQL:\n got: %s\nwant: %s", pgTrunc.Steps[0].SQL, wantPGSQL)
	}
	if len(pgTrunc.Steps[0].Targets) != 2 || pgTrunc.Steps[0].Targets[0] != "child" || pgTrunc.Steps[0].Targets[1] != `par"ent` {
		t.Fatalf("unexpected PG targets: %+v", pgTrunc.Steps[0].Targets)
	}
	if pgTrunc.ConfirmTarget != "analytics" {
		t.Fatalf("expected batch confirmTarget=analytics, got %q", pgTrunc.ConfirmTarget)
	}

	// PG DROP with !ContinueOnError groups same kind. A RESTRICT DROP that includes a table sets
	// MayAffectOtherTables=true, because the partitions and column-owned sequences of a table go along with it;
	// one with only views and sequences does not. CASCADE always sets it.
	pgDropViewsOnly, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: pgConn.ID,
		Database:     "analytics",
		Schema:       "public",
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_summary"}, {Kind: dto.ObjectSequence, Name: "seq_order"}},
	})
	if err != nil {
		t.Fatalf("PG drop views-only preview failed: %v", err)
	}
	if pgDropViewsOnly.MayAffectOtherTables {
		t.Fatalf("PG DROP RESTRICT without tables should have MayAffectOtherTables=false")
	}
	if slices.ContainsFunc(pgDropViewsOnly.Warnings, func(w string) bool { return strings.Contains(w, "未选中的分区") }) {
		t.Fatalf("a DROP without tables must not warn about partitions: %q", pgDropViewsOnly.Warnings)
	}
	pgDropRestrict, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: pgConn.ID,
		Database:     "analytics",
		Schema:       "public",
		Objects: []dto.ObjectRef{
			{Kind: dto.ObjectView, Name: "v_summary"},
			{Kind: dto.ObjectTable, Name: "child"},
			{Kind: dto.ObjectTable, Name: "parent"},
			{Kind: dto.ObjectMatView, Name: "mv_daily"},
			{Kind: dto.ObjectSequence, Name: "seq_order"},
		},
	})
	if err != nil {
		t.Fatalf("PG drop restrict preview failed: %v", err)
	}
	if !pgDropRestrict.MayAffectOtherTables {
		t.Fatalf("PG DROP RESTRICT including tables must set MayAffectOtherTables=true (partitions, owned sequences)")
	}
	if !slices.Contains(pgDropRestrict.Warnings, "删除分区父表可能同时删除未选中的分区；列拥有的序列也可能随所属对象删除") {
		t.Fatalf("a DROP including tables must warn about partitions and owned sequences, got %q", pgDropRestrict.Warnings)
	}
	if len(pgDropRestrict.Steps) != 4 {
		t.Fatalf("expected 4 grouped PG drop steps (view, matview, 2 tables, sequence), got %d", len(pgDropRestrict.Steps))
	}
	if pgDropRestrict.Steps[0].SQL != `DROP VIEW "public"."v_summary" RESTRICT` {
		t.Fatalf("unexpected PG DROP VIEW SQL: %s", pgDropRestrict.Steps[0].SQL)
	}
	if pgDropRestrict.Steps[1].SQL != `DROP MATERIALIZED VIEW "public"."mv_daily" RESTRICT` {
		t.Fatalf("unexpected PG DROP MATERIALIZED VIEW SQL: %s", pgDropRestrict.Steps[1].SQL)
	}
	if pgDropRestrict.Steps[2].SQL != `DROP TABLE "public"."child", "public"."parent" RESTRICT` {
		t.Fatalf("unexpected grouped PG DROP TABLE SQL: %s", pgDropRestrict.Steps[2].SQL)
	}
	if pgDropRestrict.Steps[3].SQL != `DROP SEQUENCE "public"."seq_order" RESTRICT` {
		t.Fatalf("unexpected PG DROP SEQUENCE SQL: %s", pgDropRestrict.Steps[3].SQL)
	}

	// View-only PG DROP RESTRICT keeps MayAffectOtherTables=false and warns about owned sequences without mentioning partitions.
	pgDropViewOnly, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: pgConn.ID,
		Database:     "analytics",
		Schema:       "public",
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_summary"}},
	})
	if err != nil {
		t.Fatalf("PG view-only drop preview failed: %v", err)
	}
	if pgDropViewOnly.MayAffectOtherTables {
		t.Fatalf("view-only PG DROP RESTRICT must keep MayAffectOtherTables=false")
	}
	if !slices.Contains(pgDropViewOnly.Warnings, "列拥有的序列也可能随所属视图删除") {
		t.Fatalf("view-only PG DROP RESTRICT must warn about owned sequences, got %q", pgDropViewOnly.Warnings)
	}
	for _, w := range pgDropViewOnly.Warnings {
		if strings.Contains(w, "分区") {
			t.Fatalf("view-only PG DROP RESTRICT must not emit partition warning, got %q", pgDropViewOnly.Warnings)
		}
	}

	pgDropCascade, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    pgConn.ID,
		Database:        "analytics",
		Schema:          "public",
		Objects:         []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "parent"}, {Kind: dto.ObjectTable, Name: "child"}},
		Cascade:         true,
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("PG drop cascade preview failed: %v", err)
	}
	if !pgDropCascade.MayAffectOtherTables {
		t.Fatalf("PG DROP CASCADE must set MayAffectOtherTables=true")
	}
	if len(pgDropCascade.Steps) != 2 {
		t.Fatalf("PG DROP with ContinueOnError=true should emit 1 step per object, got %d", len(pgDropCascade.Steps))
	}
	if !strings.HasSuffix(pgDropCascade.Steps[0].SQL, " CASCADE") {
		t.Fatalf("expected CASCADE suffix, got %s", pgDropCascade.Steps[0].SQL)
	}

	// MySQL rejects sequence & matview, MariaDB accepts sequence and rejects matview.
	mysqlConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "mysql-prod",
		Driver: dto.EngineMySQL,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, Username: "root", DefaultDatabase: "shop"},
	})
	_, err = st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: mysqlConn.ID,
		Database:     "shop",
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectSequence, Name: "s1"}},
	})
	assertAppErrorCode(t, err, dto.ErrUnsupported)

	_, err = st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: mysqlConn.ID,
		Database:     "shop",
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectMatView, Name: "mv1"}},
	})
	assertAppErrorCode(t, err, dto.ErrUnsupported)

	mariaConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "maria-prod",
		Driver: dto.EngineMariaDB,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3307, Username: "root", DefaultDatabase: "shop"},
	})
	mariaDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: mariaConn.ID,
		Database:     "shop",
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectSequence, Name: "seq`1"}},
	})
	if err != nil {
		t.Fatalf("MariaDB drop sequence preview failed: %v", err)
	}
	if mariaDrop.Steps[0].SQL != "DROP SEQUENCE `shop`.`seq``1`" {
		t.Fatalf("unexpected MariaDB DROP SEQUENCE SQL: %s", mariaDrop.Steps[0].SQL)
	}
	if mariaDrop.ConfirmTarget != "seq`1" {
		t.Fatalf("expected single-object confirmTarget=seq`1, got %q", mariaDrop.ConfirmTarget)
	}

	// SQLite: TRUNCATE and DROP TABLE set MayAffectOtherTables=true; DROP VIEW-only sets false.
	sqliteConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "local-sqlite",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "x.db")},
	})
	sqTrunc, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    sqliteConn.ID,
		Tables:          []string{"a", "b"},
		RestartIdentity: true,
	})
	if err != nil {
		t.Fatalf("SQLite truncate preview failed: %v", err)
	}
	if !sqTrunc.MayAffectOtherTables {
		t.Fatalf("SQLite truncate must set MayAffectOtherTables=true")
	}
	if sqTrunc.ConfirmTarget != "local-sqlite" {
		t.Fatalf("SQLite batch confirmTarget must be connection name, got %q", sqTrunc.ConfirmTarget)
	}
	if !strings.Contains(sqTrunc.Steps[0].SQL, "BEGIN IMMEDIATE") || !strings.Contains(sqTrunc.Steps[0].SQL, "sqlite_sequence") {
		t.Fatalf("expected SQLite tx + sqlite_sequence preview SQL, got: %s", sqTrunc.Steps[0].SQL)
	}
	if len(sqTrunc.Steps[0].Params) != 1 || sqTrunc.Steps[0].Params[0] != "a" {
		t.Fatalf("expected bound param [a], got %+v", sqTrunc.Steps[0].Params)
	}

	sqDropTable, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: sqliteConn.ID,
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "a"}},
	})
	if err != nil {
		t.Fatalf("SQLite drop table preview failed: %v", err)
	}
	if !sqDropTable.MayAffectOtherTables {
		t.Fatalf("SQLite DROP TABLE must set MayAffectOtherTables=true")
	}

	sqDropView, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: sqliteConn.ID,
		Objects:      []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_only"}},
	})
	if err != nil {
		t.Fatalf("SQLite drop view preview failed: %v", err)
	}
	if sqDropView.MayAffectOtherTables {
		t.Fatalf("SQLite DROP VIEW-only should set MayAffectOtherTables=false")
	}
}

func TestCleanup_ReadOnlyDenied(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	roConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "ro-fake",
		Driver:   dto.EngineFake,
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "db1"},
	})

	_, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: roConn.ID,
		Database:     "db1",
		Tables:       []string{"users"},
	})
	assertAppErrorCode(t, err, dto.ErrReadOnlyDenied)

	// Even if a caller switches a connection to read-only after previewing, execution must deny before touching DB.
	rwConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "rw-then-ro",
		Driver:   dto.EngineFake,
		ReadOnly: false,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "db1"},
	})
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: rwConn.ID,
		Database:     "db1",
		Tables:       []string{"users"},
	})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	// Persist ReadOnly: true on the SAME connection ID after previewing writable, then execute with original writable snapshot.
	_ = saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		ID:       rwConn.ID,
		Name:     "rw-then-ro",
		Driver:   dto.EngineFake,
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "db1"},
	})
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   rwConn.ID,
		Database:       "db1",
		Tables:         []string{"users"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrReadOnlyDenied)
	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("expected 0 DB opens on read-only deny, got %d", st.fakeOpener.Opened.Load())
	}
}

func TestCleanup_TargetSnapshotMismatchRejectedBeforeExec(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "snap-test",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "10.0.0.1", Port: 3306, DefaultDatabase: "db_a"},
	})
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: conn.ID,
		Database:     "db_a",
		Tables:       []string{"t1"},
	})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}

	// 1. Missing snapshot
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID: conn.ID,
		Database:     "db_a",
		Tables:       []string{"t1"},
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)

	// 2. Database mismatch
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "db_b",
		Tables:         []string{"t1"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)

	// 3. Host edited after preview -> ConfigVersion bumped & Host changed -> rejected before open
	_ = saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		ID:     conn.ID,
		Name:   "snap-test",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "10.0.0.2", Port: 3306, DefaultDatabase: "db_a"},
	})
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "db_a",
		Tables:         []string{"t1"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)

	// 4. Re-preview on updated config, then Disconnect bumps LifecycleEpoch -> stale epoch rejected
	prev2, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: conn.ID,
		Database:     "db_a",
		Tables:       []string{"t1"},
	})
	if err != nil {
		t.Fatalf("re-preview failed: %v", err)
	}
	st.connSvc.Disconnect(conn.ID)
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "db_a",
		Tables:         []string{"t1"},
		TargetSnapshot: prev2.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)

	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("expected 0 DB opens across all snapshot mismatches, got %d", st.fakeOpener.Opened.Load())
	}
}

func TestCleanup_BatchErrorAndContinueOnError(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{
		ExecErrAtStep: map[int]error{
			2: &dto.AppError{Code: dto.ErrSQLSyntax, Message: "foreign key blocks truncate", Detail: "1701", SQLState: "42000"},
		},
	})

	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "batch-fake",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
	})

	// Case A: ContinueOnError=false -> step 1 applied, step 2 failed, step 3 not_run
	prevStop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    conn.ID,
		Database:        "app",
		Objects:         []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t1"}, {Kind: dto.ObjectTable, Name: "t2"}, {Kind: dto.ObjectTable, Name: "t3"}},
		ContinueOnError: false,
	})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	repStop, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:    conn.ID,
		Database:        "app",
		Objects:         []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t1"}, {Kind: dto.ObjectTable, Name: "t2"}, {Kind: dto.ObjectTable, Name: "t3"}},
		ContinueOnError: false,
		TargetSnapshot:  prevStop.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects failed: %v", err)
	}
	if repStop.OverallStatus != "partial_applied" || repStop.SucceededCount != 1 || repStop.FailedCount != 1 || repStop.UnknownCount != 0 {
		t.Fatalf("unexpected stop-on-error report: %+v", repStop)
	}
	if repStop.StepResults[0].Outcome != dto.StepApplied ||
		repStop.StepResults[1].Outcome != dto.StepFailed ||
		repStop.StepResults[2].Outcome != dto.StepNotRun {
		t.Fatalf("unexpected step outcomes: %+v", repStop.StepResults)
	}

	// Case B: ContinueOnError=true -> step 1 applied, step 2 failed, step 3 applied
	repCont, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:    conn.ID,
		Database:        "app",
		Objects:         []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t1"}, {Kind: dto.ObjectTable, Name: "t2"}, {Kind: dto.ObjectTable, Name: "t3"}},
		ContinueOnError: true,
		TargetSnapshot:  prevStop.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects continue failed: %v", err)
	}
	if repCont.OverallStatus != "partial_applied" || repCont.SucceededCount != 2 || repCont.FailedCount != 1 {
		t.Fatalf("unexpected continue-on-error report: %+v", repCont)
	}
	if repCont.StepResults[0].Outcome != dto.StepApplied ||
		repCont.StepResults[1].Outcome != dto.StepFailed ||
		repCont.StepResults[2].Outcome != dto.StepApplied {
		t.Fatalf("unexpected continue step outcomes: %+v", repCont.StepResults)
	}
}

func TestCleanup_OutcomeUnknown_DropAfterWriteAndPartialResponse(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		behavior fake.FaultBehavior
		action   dto.CleanupAction
		wantFact string
	}{
		{
			name: "truncate_zero_response_bytes_eof",
			behavior: fake.FaultBehavior{
				DropAfterWrite: true,
				DropAtStep:     2,
			},
			action:   dto.CleanupActionTruncate,
			wantFact: "verify_table_data",
		},
		{
			name: "truncate_partial_response_bytes_eof",
			behavior: fake.FaultBehavior{
				DropAfterPartialResponse: true,
				DropAtStep:               2,
			},
			action:   dto.CleanupActionTruncate,
			wantFact: "verify_table_data",
		},
		{
			name: "drop_partial_response_bytes_eof",
			behavior: fake.FaultBehavior{
				DropAfterPartialResponse: true,
				DropAtStep:               2,
			},
			action:   dto.CleanupActionDrop,
			wantFact: "verify_object_exists",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCleanupTestStack(t, tc.behavior)
			conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "drop-net-fake",
				Driver: dto.EngineFake,
				Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
			})

			var report dto.MigrationReport
			if tc.action == dto.CleanupActionTruncate {
				prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
					Action:          dto.CleanupActionTruncate,
					ConnectionID:    conn.ID,
					Database:        "app",
					Tables:          []string{"t1", "t2", "t3"},
					ContinueOnError: true, // Even with ContinueOnError=true, outcome_unknown MUST stop remaining steps!
				})
				if err != nil {
					t.Fatalf("preview: %v", err)
				}
				report, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
					ConnectionID:    conn.ID,
					Database:        "app",
					Tables:          []string{"t1", "t2", "t3"},
					ContinueOnError: true,
					TargetSnapshot:  prev.TargetSnapshot,
				})
				if err != nil {
					t.Fatalf("TruncateTables: %v", err)
				}
			} else {
				objs := []dto.ObjectRef{
					{Kind: dto.ObjectTable, Name: "t1"},
					{Kind: dto.ObjectTable, Name: "t2"},
					{Kind: dto.ObjectTable, Name: "t3"},
				}
				prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
					Action:          dto.CleanupActionDrop,
					ConnectionID:    conn.ID,
					Database:        "app",
					Objects:         objs,
					ContinueOnError: true,
				})
				if err != nil {
					t.Fatalf("preview: %v", err)
				}
				report, err = st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
					ConnectionID:    conn.ID,
					Database:        "app",
					Objects:         objs,
					ContinueOnError: true,
					TargetSnapshot:  prev.TargetSnapshot,
				})
				if err != nil {
					t.Fatalf("DropObjects: %v", err)
				}
			}

			if report.OverallStatus != "outcome_unknown" || !report.RequireInspectDDL || report.UnknownCount != 1 {
				t.Fatalf("expected outcome_unknown + requireInspectDdl=true, got: %+v", report)
			}
			if report.StepResults[0].Outcome != dto.StepApplied {
				t.Fatalf("step 0 should be applied, got %s", report.StepResults[0].Outcome)
			}
			if report.StepResults[1].Outcome != dto.StepOutcomeUnknown {
				t.Fatalf("step 1 should be outcome_unknown, got %s", report.StepResults[1].Outcome)
			}
			if report.StepResults[1].RecoveryFact != tc.wantFact {
				t.Fatalf("step 1 recoveryFact=%q, want %q", report.StepResults[1].RecoveryFact, tc.wantFact)
			}
			if report.StepResults[2].Outcome != dto.StepNotRun {
				t.Fatalf("step 2 MUST be not_run after outcome_unknown even with ContinueOnError=true, got %s", report.StepResults[2].Outcome)
			}
		})
	}
}

func TestRealSQLite_CleanupTruncateDropTriggerRollbackAndSnapshotGuard(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	dir := t.TempDir()
	dbAPath := filepath.Join(dir, "a.db")
	dbBPath := filepath.Join(dir, "b.db")

	execSQL := func(dbPath string, stmts ...string) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open sqlite %s: %v", dbPath, err)
		}
		defer db.Close()
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("exec %q on %s: %v", s, dbPath, err)
			}
		}
	}

	queryInt := func(dbPath, q string) int {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open sqlite %s: %v", dbPath, err)
		}
		defer db.Close()
		var v int
		if err := db.QueryRow(q).Scan(&v); err != nil {
			t.Fatalf("query %q on %s: %v", q, dbPath, err)
		}
		return v
	}

	// Setup a.db:
	// 1. plain_no_seq (no AUTOINCREMENT so sqlite_sequence does not exist initially)
	// 2. guarded_items with BEFORE DELETE trigger raising RAISE(FAIL, ...) on row 2
	// 3. v_guarded view
	execSQL(dbAPath,
		`CREATE TABLE plain_no_seq (id INTEGER PRIMARY KEY, name TEXT);`,
		`INSERT INTO plain_no_seq VALUES (1, 'one'), (2, 'two');`,
		`CREATE TABLE guarded_items (id INTEGER PRIMARY KEY, label TEXT);`,
		`INSERT INTO guarded_items VALUES (1, 'first'), (2, 'second'), (3, 'third');`,
		`CREATE TRIGGER trg_fail_row2 BEFORE DELETE ON guarded_items WHEN OLD.id = 2 BEGIN SELECT RAISE(FAIL, 'blocked row 2'); END;`,
		`CREATE VIEW v_guarded AS SELECT id, label FROM guarded_items;`,
	)

	// Setup b.db with identically named table to verify target snapshot guard.
	execSQL(dbBPath,
		`CREATE TABLE plain_no_seq (id INTEGER PRIMARY KEY, name TEXT);`,
		`INSERT INTO plain_no_seq VALUES (10, 'from_b');`,
	)

	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-a",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbAPath},
	})

	// 1. Truncate plain_no_seq with RestartIdentity=true even when sqlite_sequence table does NOT exist yet!
	prevPlain, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"plain_no_seq"},
		RestartIdentity: true,
	})
	if err != nil {
		t.Fatalf("preview plain_no_seq: %v", err)
	}
	repPlain, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"plain_no_seq"},
		RestartIdentity: true,
		TargetSnapshot:  prevPlain.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("truncate plain_no_seq: %v", err)
	}
	if repPlain.OverallStatus != "succeeded" || queryInt(dbAPath, `SELECT COUNT(*) FROM plain_no_seq`) != 0 {
		t.Fatalf("expected plain_no_seq emptied, report=%+v count=%d", repPlain, queryInt(dbAPath, `SELECT COUNT(*) FROM plain_no_seq`))
	}

	// 2. Add AUTOINCREMENT table and verify RestartIdentity=true resets sqlite_sequence!
	execSQL(dbAPath,
		`CREATE TABLE auto_items (id INTEGER PRIMARY KEY AUTOINCREMENT, val TEXT);`,
		`INSERT INTO auto_items (val) VALUES ('a'), ('b'), ('c');`,
	)
	if got := queryInt(dbAPath, `SELECT seq FROM sqlite_sequence WHERE name = 'auto_items'`); got != 3 {
		t.Fatalf("expected initial sqlite_sequence=3, got %d", got)
	}
	prevAuto, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"auto_items"},
		RestartIdentity: true,
	})
	if err != nil {
		t.Fatalf("preview auto_items: %v", err)
	}
	repAuto, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"auto_items"},
		RestartIdentity: true,
		TargetSnapshot:  prevAuto.TargetSnapshot,
	})
	if err != nil || repAuto.OverallStatus != "succeeded" {
		t.Fatalf("truncate auto_items failed: err=%v report=%+v", err, repAuto)
	}
	execSQL(dbAPath, `INSERT INTO auto_items (val) VALUES ('after_reset');`)
	if nextID := queryInt(dbAPath, `SELECT id FROM auto_items WHERE val = 'after_reset'`); nextID != 1 {
		t.Fatalf("expected AUTOINCREMENT restarted at 1, got %d", nextID)
	}

	// 3. CRITICAL: RAISE(FAIL, ...) delete trigger MUST roll back the entire single-table tx (even with RestartIdentity=false)!
	prevGuard, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"guarded_items"},
		RestartIdentity: false,
	})
	if err != nil {
		t.Fatalf("preview guarded_items: %v", err)
	}
	repGuard, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"guarded_items"},
		RestartIdentity: false,
		TargetSnapshot:  prevGuard.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables guarded_items returned unexpected transport err: %v", err)
	}
	if repGuard.OverallStatus != "failed" || repGuard.StepResults[0].Outcome != dto.StepFailed {
		t.Fatalf("expected StepFailed from RAISE(FAIL), got %+v", repGuard)
	}
	if !strings.Contains(repGuard.StepResults[0].RawDBError, "blocked row 2") {
		t.Fatalf("expected raw trigger error message, got %q", repGuard.StepResults[0].RawDBError)
	}
	// Verify ZERO partial deletions occurred (row 1 MUST still exist!):
	if cnt := queryInt(dbAPath, `SELECT COUNT(*) FROM guarded_items`); cnt != 3 {
		t.Fatalf("SQLite single-table tx MUST prevent RAISE(FAIL) partial deletions: expected 3 rows remaining, got %d", cnt)
	}

	// 3b. Verify GetTableDDL on SQLite view returns CREATE VIEW (never CREATE TABLE).
	vDDL, err := st.schemaSvc.GetTableDDL(ctx, conn.ID, "main", "", "v_guarded")
	if err != nil {
		t.Fatalf("SQLite GetTableDDL on view: %v", err)
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(vDDL)), "CREATE VIEW") {
		t.Fatalf("expected CREATE VIEW DDL for SQLite view, got:\n%s", vDDL)
	}

	// 4. Drop view then drop table on a.db
	prevDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: conn.ID,
		Database:     "main",
		Objects: []dto.ObjectRef{
			{Kind: dto.ObjectView, Name: "v_guarded"},
			{Kind: dto.ObjectTable, Name: "auto_items"},
		},
	})
	if err != nil {
		t.Fatalf("preview drop: %v", err)
	}
	if !prevDrop.MayAffectOtherTables {
		t.Fatalf("SQLite DROP including a table must set MayAffectOtherTables=true")
	}
	repDrop, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:   conn.ID,
		Database:       "main",
		Objects:        []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_guarded"}, {Kind: dto.ObjectTable, Name: "auto_items"}},
		TargetSnapshot: prevDrop.TargetSnapshot,
	})
	if err != nil || repDrop.OverallStatus != "succeeded" {
		t.Fatalf("drop on SQLite failed: err=%v report=%+v", err, repDrop)
	}
	if cnt := queryInt(dbAPath, `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('v_guarded', 'auto_items')`); cnt != 0 {
		t.Fatalf("expected dropped objects gone from sqlite_master, found %d", cnt)
	}

	// 5. CRITICAL: a.db -> b.db redirect after PreviewCleanup MUST fail closed with ERR_PLAN_INVALIDATED!
	execSQL(dbAPath, `INSERT INTO plain_no_seq VALUES (99, 'keep_in_a');`)
	prevBeforeSwap, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: conn.ID,
		Database:     "main",
		Tables:       []string{"plain_no_seq"},
	})
	if err != nil {
		t.Fatalf("preview before swap: %v", err)
	}
	// Mutate connection ID to point to b.db!
	_ = saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		ID:     conn.ID,
		Name:   "sqlite-a",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbBPath},
	})
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "main",
		Tables:         []string{"plain_no_seq"},
		TargetSnapshot: prevBeforeSwap.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)
	// Neither a.db nor b.db may have been touched!
	if cntA := queryInt(dbAPath, `SELECT COUNT(*) FROM plain_no_seq`); cntA != 1 {
		t.Fatalf("a.db should remain untouched (1 row), got %d", cntA)
	}
	if cntB := queryInt(dbBPath, `SELECT COUNT(*) FROM plain_no_seq`); cntB != 1 {
		t.Fatalf("b.db MUST NOT be cleared by stale a.db preview snapshot (expected 1 row), got %d", cntB)
	}
}

func TestCleanup_PreservesExactLeadingSpaceSchema(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "pg-spaced",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            "127.0.0.1",
			Port:            5432,
			Username:        "postgres",
			DefaultDatabase: "prod_db",
		},
	})

	// Leading-space schema " audit" MUST NOT be trimmed to "audit".
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: pgConn.ID,
		Database:     "prod_db",
		Schema:       " audit",
		Tables:       []string{"orders"},
	})
	if err != nil {
		t.Fatalf("preview leading-space schema failed: %v", err)
	}
	if prev.TargetSnapshot.Schema != " audit" {
		t.Fatalf("expected snapshot schema %q, got %q", " audit", prev.TargetSnapshot.Schema)
	}
	wantSQL := `TRUNCATE TABLE " audit"."orders" RESTRICT`
	if prev.Steps[0].SQL != wantSQL {
		t.Fatalf("expected SQL %q, got %q", wantSQL, prev.Steps[0].SQL)
	}

	// Executing with "audit" against a snapshot pinned to " audit" MUST fail with ERR_PLAN_INVALIDATED.
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   pgConn.ID,
		Database:       "prod_db",
		Schema:         "audit",
		Tables:         []string{"orders"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)
}

func TestCleanup_DisconnectAbortsInFlightStepAndSkipsRemainingSteps(t *testing.T) {
	ctx := context.Background()

	var st *cleanupTestStack
	var connID string
	st = newCleanupTestStack(t, fake.FaultBehavior{
		ExecDelay: 5 * time.Second,
		OnExecStart: func(step int, _ driver.BoundStatement) {
			if step == 1 {
				// Simulate user disconnecting while step 1 is waiting on a DB lock.
				go func() {
					time.Sleep(40 * time.Millisecond)
					st.connSvc.Disconnect(connID)
				}()
			}
		},
	})

	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "disc-mid-batch",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
	})
	connID = conn.ID

	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "app",
		Tables:          []string{"t1", "t2", "t3"},
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}

	start := time.Now()
	report, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "app",
		Tables:          []string{"t1", "t2", "t3"},
		ContinueOnError: true,
		TargetSnapshot:  prev.TargetSnapshot,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("TruncateTables returned unexpected err: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected Disconnect to abort step 1 promptly, took %v", elapsed)
	}
	if report.OverallStatus != "outcome_unknown" || !report.RequireInspectDDL {
		t.Fatalf("expected outcome_unknown + requireInspectDdl=true, got %+v", report)
	}
	if report.StepResults[0].Outcome != dto.StepOutcomeUnknown {
		t.Fatalf("step 0 was sent before disconnect -> expected outcome_unknown, got %s", report.StepResults[0].Outcome)
	}
	if report.StepResults[1].Outcome != dto.StepNotRun || report.StepResults[2].Outcome != dto.StepNotRun {
		t.Fatalf("remaining steps after disconnect MUST be not_run, got %+v", report.StepResults)
	}
	if got := len(st.fakeOpener.ExecutedStatements()); got != 1 {
		t.Fatalf("steps 2 and 3 MUST NOT be sent after disconnect; executed=%d", got)
	}
}

// sqliteSimConn simulates in-process SQLite connections (WriteSent() == false always) so cancel/rollback
// boundary cases can be tested deterministically without relying on OS scheduler timing.
type sqliteSimOpener struct {
	handler func(ctx context.Context, stmt driver.BoundStatement) error
	execLog []string
}

func (o *sqliteSimOpener) Type() dto.EngineType { return dto.EngineSQLite }

func (o *sqliteSimOpener) Open(_ context.Context, _ driver.ResolvedConfig) (driver.Conn, error) {
	return &sqliteSimConn{opener: o}, nil
}

type sqliteSimConn struct {
	opener *sqliteSimOpener
}

func (c *sqliteSimConn) Ping(context.Context) error     { return nil }
func (c *sqliteSimConn) Close() error                   { return nil }
func (c *sqliteSimConn) Dialect() dto.EngineType        { return dto.EngineSQLite }
func (c *sqliteSimConn) ResetWireTracker()              {}
func (c *sqliteSimConn) WriteSent() bool                { return false }
func (c *sqliteSimConn) WriteSentWithoutResponse() bool { return false }
func (c *sqliteSimConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{SupportsViews: true, DDLTransactional: true}
}
func (c *sqliteSimConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{DetectedType: dto.EngineSQLite, ServerVersion: "3.54.1", CurrentDB: "main"}, nil
}
func (c *sqliteSimConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return dto.NewAppError(dto.ErrStatementCanceled, err.Error(), "")
	}
	return dto.NewAppError(dto.ErrSQLSyntax, err.Error(), "")
}

type emptyRowStream struct{}

func (emptyRowStream) Columns() []dto.ColumnMeta { return nil }
func (emptyRowStream) Next(driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	return nil, false, nil
}
func (emptyRowStream) Close() error { return nil }

func (c *sqliteSimConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	if strings.HasPrefix(stmt.SQL, "SELECT 1 FROM ") {
		return emptyRowStream{}, nil
	}
	return nil, errors.New("unexpected query")
}
func (c *sqliteSimConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	return c.ExecWithContext(ctx, stmt)
}
func (c *sqliteSimConn) ExecWithContext(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.opener.execLog = append(c.opener.execLog, stmt.SQL)
	if c.opener.handler != nil {
		if err := c.opener.handler(ctx, stmt); err != nil {
			return driver.ExecFact{}, err
		}
	}
	return driver.ExecFact{AffectedRows: 1}, nil
}

func newSQLiteSimStack(t *testing.T, op *sqliteSimOpener) (*service.ConnectionService, *service.SchemaService) {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	reg.Register(op)

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(func() { resMgr.CloseAll() })

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	schemaSvc := service.NewSchemaService(sessMgr)
	schemaSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	return connSvc, schemaSvc
}

func TestSQLiteCleanup_DropCancelReportsOutcomeUnknownNeverNotRun(t *testing.T) {
	ctx := context.Background()
	var connSvc *service.ConnectionService
	var connID string

	op := &sqliteSimOpener{}
	op.handler = func(_ context.Context, stmt driver.BoundStatement) error {
		if strings.HasPrefix(stmt.SQL, "DROP TABLE") {
			// Cancel occurs AFTER SQLite DROP has entered execution (mirrors modernc/sqlite returning ctx.Err()
			// even if the DROP may already have completed). WriteSent() is always false on SQLite!
			connSvc.Disconnect(connID)
			return context.Canceled
		}
		return nil
	}
	var schemaSvc *service.SchemaService
	connSvc, schemaSvc = newSQLiteSimStack(t, op)

	conn := saveTestConn(t, connSvc, dto.SaveConnectionRequest{
		Name:   "sq-drop-cancel",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "x.db")},
	})
	connID = conn.ID

	objs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "t1"},
		{Kind: dto.ObjectTable, Name: "t2"},
	}
	prev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    conn.ID,
		Database:        "main",
		Objects:         objs,
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	rep, err := schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:    conn.ID,
		Database:        "main",
		Objects:         objs,
		ContinueOnError: true,
		TargetSnapshot:  prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects: %v", err)
	}
	if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL {
		t.Fatalf("SQLite DROP canceled after dispatch MUST be outcome_unknown + requireInspectDdl=true, got %+v", rep)
	}
	if rep.StepResults[0].Outcome != dto.StepOutcomeUnknown || rep.StepResults[0].RecoveryFact != "verify_object_exists" {
		t.Fatalf("step 0 MUST be outcome_unknown with verify_object_exists, got %+v", rep.StepResults[0])
	}
	if rep.StepResults[1].Outcome != dto.StepNotRun {
		t.Fatalf("step 1 MUST be not_run, got %s", rep.StepResults[1].Outcome)
	}
	if len(op.execLog) != 1 {
		t.Fatalf("step 1 MUST NOT be dispatched, execLog=%v", op.execLog)
	}
}

func TestSQLiteCleanup_TruncateTxFinalizerCases(t *testing.T) {
	ctx := context.Background()

	t.Run("interrupted_delete_auto_rolled_back_reports_rolled_back_overall", func(t *testing.T) {
		var connSvc *service.ConnectionService
		var connID string
		op := &sqliteSimOpener{}
		op.handler = func(_ context.Context, stmt driver.BoundStatement) error {
			switch stmt.SQL {
			case `DELETE FROM "main"."t1"`:
				connSvc.Disconnect(connID)
				return context.Canceled
			case "ROLLBACK":
				// SQLite auto-rolled-back the transaction upon sqlite3_interrupt
				return errors.New("SQL logic error: cannot rollback - no transaction is active (1)")
			}
			return nil
		}
		var schemaSvc *service.SchemaService
		connSvc, schemaSvc = newSQLiteSimStack(t, op)
		conn := saveTestConn(t, connSvc, dto.SaveConnectionRequest{
			Name:   "sq-auto-rb",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "a.db")},
		})
		connID = conn.ID

		prev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:          dto.CleanupActionTruncate,
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		rep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
			TargetSnapshot:  prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("TruncateTables: %v", err)
		}
		if rep.OverallStatus != "rolled_back" || rep.RequireInspectDDL || rep.FailedCount != 0 || rep.UnknownCount != 0 {
			t.Fatalf("expected overallStatus=rolled_back with requireInspectDdl=false, got %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepRolledBack || rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("expected [rolled_back, not_run], got %+v", rep.StepResults)
		}
	})

	t.Run("unconfirmed_rollback_stops_batch_even_with_continue_on_error", func(t *testing.T) {
		op := &sqliteSimOpener{}
		op.handler = func(_ context.Context, stmt driver.BoundStatement) error {
			switch stmt.SQL {
			case `DELETE FROM "main"."t1"`:
				return errors.New("trigger RAISE(FAIL)")
			case "ROLLBACK":
				// Transaction is STILL open/unconfirmed (NOT "no transaction is active")!
				return errors.New("SQL logic error: cannot rollback transaction - SQL statements in progress (1)")
			}
			return nil
		}
		connSvc, schemaSvc := newSQLiteSimStack(t, op)
		conn := saveTestConn(t, connSvc, dto.SaveConnectionRequest{
			Name:   "sq-unconfirmed-rb",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "b.db")},
		})

		prev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:          dto.CleanupActionTruncate,
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		rep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
			TargetSnapshot:  prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("TruncateTables: %v", err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL {
			t.Fatalf("expected outcome_unknown when ROLLBACK fails ambiguously, got %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepOutcomeUnknown || rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("expected [outcome_unknown, not_run] (t2 MUST NOT run on unconfirmed tx), got %+v", rep.StepResults)
		}
		if !strings.Contains(rep.StepResults[0].RawDBError, "trigger RAISE(FAIL)") ||
			!strings.Contains(rep.StepResults[0].RawDBError, "SQL statements in progress") {
			t.Fatalf("expected outcome_unknown to preserve BOTH original error and rollback error, got %q", rep.StepResults[0].RawDBError)
		}
		for _, sqlText := range op.execLog {
			if strings.Contains(sqlText, `"t2"`) {
				t.Fatalf("t2 MUST NOT be executed after unconfirmed rollback, execLog=%v", op.execLog)
			}
		}
	})

	t.Run("commit_error_plus_no_active_tx_reports_outcome_unknown", func(t *testing.T) {
		var connSvc *service.ConnectionService
		var connID string
		op := &sqliteSimOpener{}
		op.handler = func(_ context.Context, stmt driver.BoundStatement) error {
			switch stmt.SQL {
			case "COMMIT":
				connSvc.Disconnect(connID)
				return context.Canceled
			case "ROLLBACK":
				// After COMMIT was attempted, "no transaction is active" means COMMIT may have succeeded!
				return errors.New("SQL logic error: cannot rollback - no transaction is active (1)")
			}
			return nil
		}
		var schemaSvc *service.SchemaService
		connSvc, schemaSvc = newSQLiteSimStack(t, op)
		conn := saveTestConn(t, connSvc, dto.SaveConnectionRequest{
			Name:   "sq-commit-ambiguous",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "c.db")},
		})
		connID = conn.ID

		prev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionTruncate,
			ConnectionID: conn.ID,
			Database:     "main",
			Tables:       []string{"t1", "t2"},
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		rep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID:   conn.ID,
			Database:       "main",
			Tables:         []string{"t1", "t2"},
			TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("TruncateTables: %v", err)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL ||
			rep.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
			rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("expected [outcome_unknown, not_run] when COMMIT attempted + no active tx, got %+v", rep)
		}
		if !strings.Contains(rep.StepResults[0].RawDBError, "context canceled") ||
			!strings.Contains(rep.StepResults[0].RawDBError, "no transaction is active") {
			t.Fatalf("expected commit outcome_unknown to preserve BOTH original error and rollback error, got %q", rep.StepResults[0].RawDBError)
		}
	})

	t.Run("explicit_constraint_error_with_concurrent_disconnect_preserves_failed_and_stops_batch", func(t *testing.T) {
		var connSvc *service.ConnectionService
		var connID string
		op := &sqliteSimOpener{}
		op.handler = func(_ context.Context, stmt driver.BoundStatement) error {
			if stmt.SQL == `DELETE FROM "main"."t1"` {
				connSvc.Disconnect(connID)
				return errors.New("constraint failed: job interrupted")
			}
			return nil
		}
		var schemaSvc *service.SchemaService
		connSvc, schemaSvc = newSQLiteSimStack(t, op)
		conn := saveTestConn(t, connSvc, dto.SaveConnectionRequest{
			Name:   "sq-constraint-disc",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "d.db")},
		})
		connID = conn.ID

		prev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:          dto.CleanupActionTruncate,
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		rep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
			TargetSnapshot:  prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("TruncateTables: %v", err)
		}
		if rep.OverallStatus != "failed" || rep.RequireInspectDDL || rep.FailedCount != 1 {
			t.Fatalf("expected overallStatus=failed without requireInspectDdl, got %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepFailed || rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("expected [failed, not_run] when explicit constraint error coincides with disconnect, got %+v", rep.StepResults)
		}
	})

	t.Run("begin_immediate_cancel_with_rollback_error_stops_without_outcome_unknown", func(t *testing.T) {
		var connSvc *service.ConnectionService
		var connID string
		op := &sqliteSimOpener{}
		op.handler = func(_ context.Context, stmt driver.BoundStatement) error {
			switch stmt.SQL {
			case "BEGIN IMMEDIATE":
				connSvc.Disconnect(connID)
				return context.Canceled
			case "ROLLBACK":
				return errors.New("rollback cleanup failed")
			}
			return nil
		}
		var schemaSvc *service.SchemaService
		connSvc, schemaSvc = newSQLiteSimStack(t, op)
		conn := saveTestConn(t, connSvc, dto.SaveConnectionRequest{
			Name:   "sq-begin-rb-err",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "e.db")},
		})
		connID = conn.ID

		prev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:          dto.CleanupActionTruncate,
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		rep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID:    conn.ID,
			Database:        "main",
			Tables:          []string{"t1", "t2"},
			ContinueOnError: true,
			TargetSnapshot:  prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("TruncateTables: %v", err)
		}
		if rep.OverallStatus != "failed" || rep.RequireInspectDDL || rep.UnknownCount != 0 {
			t.Fatalf("BEGIN IMMEDIATE cancel with rollback error MUST NOT mark outcome_unknown/requireInspectDdl, got %+v", rep)
		}
		if rep.StepResults[0].Outcome != dto.StepFailed || rep.StepResults[1].Outcome != dto.StepNotRun {
			t.Fatalf("expected [failed, not_run], got %+v", rep.StepResults)
		}
		if !strings.Contains(rep.StepResults[0].RawDBError, "rollback cleanup failed") {
			t.Fatalf("expected rollback cleanup error recorded in rawDbError, got %q", rep.StepResults[0].RawDBError)
		}
		for _, sqlText := range op.execLog {
			if strings.HasPrefix(sqlText, "DELETE") {
				t.Fatalf("DELETE must never be dispatched after BEGIN IMMEDIATE failed, execLog=%v", op.execLog)
			}
		}
	})
}

func TestRealSQLite_CleanupTriggerMessageWithInterruptedContinueOnError(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	dbPath := filepath.Join(t.TempDir(), "trigger_interrupted.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	for _, q := range []string{
		`CREATE TABLE t_fail (id INTEGER PRIMARY KEY, val TEXT);`,
		`INSERT INTO t_fail VALUES (1, 'keep1'), (2, 'keep2');`,
		`CREATE TRIGGER trg_job_interrupted BEFORE DELETE ON t_fail WHEN OLD.id = 2 BEGIN SELECT RAISE(FAIL, 'job interrupted'); END;`,
		`CREATE TABLE t_ok (id INTEGER PRIMARY KEY, val TEXT);`,
		`INSERT INTO t_ok VALUES (10, 'clear1'), (20, 'clear2');`,
	} {
		if _, err := rawDB.Exec(q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-trigger-interrupted",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})

	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"t_fail", "t_ok"},
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	rep, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"t_fail", "t_ok"},
		ContinueOnError: true,
		TargetSnapshot:  prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables unexpected transport err: %v", err)
	}
	if rep.OverallStatus != "partial_applied" || rep.FailedCount != 1 || rep.SucceededCount != 1 || rep.UnknownCount != 0 || rep.RequireInspectDDL {
		t.Fatalf("expected partial_applied (1 failed, 1 applied, 0 unknown), got %+v", rep)
	}
	if rep.StepResults[0].Outcome != dto.StepFailed || rep.StepResults[0].ErrorCode == dto.ErrStatementCanceled {
		t.Fatalf("step 0 with RAISE(FAIL, 'job interrupted') MUST be StepFailed (never rolled_back/canceled), got %+v", rep.StepResults[0])
	}
	if !strings.Contains(rep.StepResults[0].RawDBError, "job interrupted") {
		t.Fatalf("expected trigger error text in step 0 rawDbError, got %q", rep.StepResults[0].RawDBError)
	}
	if rep.StepResults[1].Outcome != dto.StepApplied {
		t.Fatalf("step 1 MUST proceed and succeed under ContinueOnError=true, got %+v", rep.StepResults[1])
	}

	var failCnt, okCnt int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM t_fail`).Scan(&failCnt); err != nil {
		t.Fatalf("count t_fail: %v", err)
	}
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM t_ok`).Scan(&okCnt); err != nil {
		t.Fatalf("count t_ok: %v", err)
	}
	if failCnt != 2 || okCnt != 0 {
		t.Fatalf("expected t_fail rolled back (2 rows) and t_ok emptied (0 rows), got t_fail=%d t_ok=%d", failCnt, okCnt)
	}
}

func TestCleanup_ProductionConfirmTextValidation(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	prodConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "prod-main",
		Driver:   dto.EngineFake,
		EnvColor: "red",
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "billing"},
	})
	prevSingle, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: prodConn.ID,
		Database:     "billing",
		Tables:       []string{"orders"},
	})
	if err != nil {
		t.Fatalf("preview prod single: %v", err)
	}
	if prevSingle.ConfirmTarget != "orders" {
		t.Fatalf("expected confirmTarget=orders, got %q", prevSingle.ConfirmTarget)
	}

	// Empty confirmText MUST be rejected BEFORE opening any DB connection!
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   prodConn.ID,
		Database:       "billing",
		Tables:         []string{"orders"},
		TargetSnapshot: prevSingle.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrInvalidArgument)

	// Wrong / padded confirmText MUST be rejected BEFORE opening any DB connection!
	_, err = st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   prodConn.ID,
		Database:       "billing",
		Tables:         []string{"orders"},
		TargetSnapshot: prevSingle.TargetSnapshot,
		ConfirmText:    " orders ",
	})
	assertAppErrorCode(t, err, dto.ErrInvalidArgument)
	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("expected 0 DB opens on missing/mismatched production confirmText, got %d", st.fakeOpener.Opened.Load())
	}

	// Exact confirmText succeeds!
	rep, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   prodConn.ID,
		Database:       "billing",
		Tables:         []string{"orders"},
		TargetSnapshot: prevSingle.TargetSnapshot,
		ConfirmText:    "orders",
	})
	if err != nil || rep.OverallStatus != "succeeded" {
		t.Fatalf("expected production truncate with exact confirmText to succeed, err=%v rep=%+v", err, rep)
	}

	// Multi-object DROP requires database name ("billing") verbatim.
	prevBatchDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: prodConn.ID,
		Database:     "billing",
		Objects: []dto.ObjectRef{
			{Kind: dto.ObjectTable, Name: "orders"},
			{Kind: dto.ObjectTable, Name: "items"},
		},
	})
	if err != nil {
		t.Fatalf("preview prod batch drop: %v", err)
	}
	_, err = st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:   prodConn.ID,
		Database:       "billing",
		Objects:        []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "orders"}, {Kind: dto.ObjectTable, Name: "items"}},
		TargetSnapshot: prevBatchDrop.TargetSnapshot,
		ConfirmText:    "orders",
	})
	assertAppErrorCode(t, err, dto.ErrInvalidArgument)

	repDrop, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:   prodConn.ID,
		Database:       "billing",
		Objects:        []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "orders"}, {Kind: dto.ObjectTable, Name: "items"}},
		TargetSnapshot: prevBatchDrop.TargetSnapshot,
		ConfirmText:    "billing",
	})
	if err != nil || repDrop.OverallStatus != "succeeded" {
		t.Fatalf("expected production batch drop with exact db confirmText to succeed, err=%v rep=%+v", err, repDrop)
	}
}

func TestRealSQLite_CleanupRaiseIgnoreAndCaseInsensitiveSequence(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})

	dbPath := filepath.Join(t.TempDir(), "raise_ignore_and_nocase.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	for _, q := range []string{
		`CREATE TABLE guarded_ignore (id INTEGER PRIMARY KEY, val TEXT);`,
		`INSERT INTO guarded_ignore VALUES (1, 'r1'), (2, 'protected'), (3, 'r3');`,
		`CREATE TRIGGER trg_ignore_row2 BEFORE DELETE ON guarded_ignore WHEN OLD.id = 2 BEGIN SELECT RAISE(IGNORE); END;`,
		`CREATE TABLE MixedCaseSeq (id INTEGER PRIMARY KEY AUTOINCREMENT, val TEXT);`,
		`INSERT INTO MixedCaseSeq (val) VALUES ('a'), ('b'), ('c');`,
	} {
		if _, err := rawDB.Exec(q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-ignore-nocase",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})

	// 1. BEFORE DELETE trigger with RAISE(IGNORE) leaves row 2 -> MUST roll back ALL rows and report StepFailed (never StepApplied)!
	prevIgnore, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: conn.ID,
		Database:     "main",
		Tables:       []string{"guarded_ignore"},
	})
	if err != nil {
		t.Fatalf("preview guarded_ignore: %v", err)
	}
	repIgnore, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "main",
		Tables:         []string{"guarded_ignore"},
		TargetSnapshot: prevIgnore.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables guarded_ignore transport err: %v", err)
	}
	if repIgnore.OverallStatus != "failed" || repIgnore.StepResults[0].Outcome != dto.StepFailed {
		t.Fatalf("RAISE(IGNORE) leaving rows MUST roll back and report StepFailed, got %+v", repIgnore)
	}
	var remaining int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM guarded_ignore`).Scan(&remaining); err != nil {
		t.Fatalf("count guarded_ignore: %v", err)
	}
	if remaining != 3 {
		t.Fatalf("expected all 3 rows preserved after RAISE(IGNORE) rollback, got %d", remaining)
	}

	// 2. Truncating "mixedcaseseq" (different casing from catalog "MixedCaseSeq") with RestartIdentity=true MUST reset sqlite_sequence!
	prevCase, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"mixedcaseseq"},
		RestartIdentity: true,
	})
	if err != nil {
		t.Fatalf("preview mixedcaseseq: %v", err)
	}
	repCase, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "main",
		Tables:          []string{"mixedcaseseq"},
		RestartIdentity: true,
		TargetSnapshot:  prevCase.TargetSnapshot,
	})
	if err != nil || repCase.OverallStatus != "succeeded" {
		t.Fatalf("truncate mixedcaseseq failed: err=%v rep=%+v", err, repCase)
	}
	if _, err := rawDB.Exec(`INSERT INTO MixedCaseSeq (val) VALUES ('after_nocase_reset')`); err != nil {
		t.Fatalf("re-insert MixedCaseSeq: %v", err)
	}
	var nextID int
	if err := rawDB.QueryRow(`SELECT id FROM MixedCaseSeq WHERE val = 'after_nocase_reset'`).Scan(&nextID); err != nil {
		t.Fatalf("query nextID: %v", err)
	}
	if nextID != 1 {
		t.Fatalf("expected sqlite_sequence reset via COLLATE NOCASE to restart id at 1, got %d", nextID)
	}
}

func TestCleanup_MySQLTableNameWith2013NotMisclassifiedUnknown(t *testing.T) {
	ctx := context.Background()
	err1146 := (&dto.AppError{
		Code:     dto.ErrInternal,
		Message:  "数据库错误 (1146): Table 'shop.archive(2013)' doesn't exist",
		Detail:   "Table 'shop.archive(2013)' doesn't exist",
		SQLState: "42S02",
	}).WithCause(&mysqldrv.MySQLError{
		Number:   1146,
		SQLState: [5]byte{'4', '2', 'S', '0', '2'},
		Message:  "Table 'shop.archive(2013)' doesn't exist",
	})

	st := newCleanupTestStack(t, fake.FaultBehavior{
		ExecErrAtStep: map[int]error{
			1: err1146,
		},
	})
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "my-2013-name",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "shop"},
	})
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "shop",
		Tables:          []string{"archive(2013)", "other_tbl"},
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	rep, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn.ID,
		Database:        "shop",
		Tables:          []string{"archive(2013)", "other_tbl"},
		ContinueOnError: true,
		TargetSnapshot:  prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables: %v", err)
	}
	if rep.OverallStatus != "partial_applied" || rep.RequireInspectDDL || rep.UnknownCount != 0 {
		t.Fatalf("1146 on table archive(2013) MUST NOT be misclassified as outcome_unknown, got %+v", rep)
	}
	if rep.StepResults[0].Outcome != dto.StepFailed || rep.StepResults[1].Outcome != dto.StepApplied {
		t.Fatalf("expected [failed, applied] under continueOnError, got %+v", rep.StepResults)
	}

	// Genuine typed MySQL 2013 error MUST still be classified as outcome_unknown.
	err2013 := (&dto.AppError{
		Code:     dto.ErrInternal,
		Message:  "数据库错误 (2013): Lost connection to MySQL server during query",
		Detail:   "Lost connection to MySQL server during query",
		SQLState: "HY000",
	}).WithCause(&mysqldrv.MySQLError{
		Number:   2013,
		SQLState: [5]byte{'H', 'Y', '0', '0', '0'},
		Message:  "Lost connection to MySQL server during query",
	})
	st2 := newCleanupTestStack(t, fake.FaultBehavior{
		ExecErrAtStep: map[int]error{
			1: err2013,
		},
	})
	conn2 := saveTestConn(t, st2.connSvc, dto.SaveConnectionRequest{
		Name:   "my-real-2013",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "shop"},
	})
	prev2, err := st2.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn2.ID,
		Database:        "shop",
		Tables:          []string{"t1", "t2"},
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("preview2: %v", err)
	}
	rep2, err := st2.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    conn2.ID,
		Database:        "shop",
		Tables:          []string{"t1", "t2"},
		ContinueOnError: true,
		TargetSnapshot:  prev2.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables2: %v", err)
	}
	if rep2.OverallStatus != "outcome_unknown" || !rep2.RequireInspectDDL ||
		rep2.StepResults[0].Outcome != dto.StepOutcomeUnknown || rep2.StepResults[1].Outcome != dto.StepNotRun {
		t.Fatalf("typed MySQL 2013 MUST report [outcome_unknown, not_run], got %+v", rep2)
	}
}

// pgTypedFakeOpener serves fake connections for saved PostgreSQL configs so PostgreSQL cleanup plans run
// preview -> execute end to end. Ordering-only fault injection; never counted as real PG acceptance.
type pgTypedFakeOpener struct{ inner *fake.Opener }

func (o pgTypedFakeOpener) Type() dto.EngineType { return dto.EnginePostgres }

func (o pgTypedFakeOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	return o.inner.Open(ctx, cfg)
}

func withPGTypedFake(op *fake.Opener) driver.Opener { return pgTypedFakeOpener{inner: op} }

func savePGFakeConn(t *testing.T, st *cleanupTestStack, name string) dto.ConnectionDTO {
	t.Helper()
	return saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   name,
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "postgres", DefaultDatabase: "app_db"},
	})
}

func hasViewDependencyWarning(warnings []string) bool {
	for _, w := range warnings {
		if strings.Contains(w, "实际依赖") {
			return true
		}
	}
	return false
}

func TestPreviewCleanup_PGViewMatViewAndCascadeStepSplitting(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{})
	pgConn := savePGFakeConn(t, st, "pg-view-split")

	preview := func(objs []dto.ObjectRef, cascade, continueOnError bool) dto.CleanupPreview {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:          dto.CleanupActionDrop,
			ConnectionID:    pgConn.ID,
			Database:        "app_db",
			Schema:          "public",
			Objects:         objs,
			Cascade:         cascade,
			ContinueOnError: continueOnError,
		})
		if err != nil {
			t.Fatalf("preview %+v failed: %v", objs, err)
		}
		return prev
	}
	sqlOf := func(prev dto.CleanupPreview) []string {
		out := make([]string, len(prev.Steps))
		for i, step := range prev.Steps {
			if step.Index != i {
				t.Fatalf("step %d has index %d", i, step.Index)
			}
			out[i] = step.SQL
		}
		return out
	}
	assertSQL := func(label string, got, want []string) {
		t.Helper()
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s SQL:\n got: %q\nwant: %q", label, got, want)
		}
	}

	// RESTRICT + both kinds -> one step per view / matview (views first), tables still merged.
	mixed := preview([]dto.ObjectRef{
		{Kind: dto.ObjectMatView, Name: "mv_a"},
		{Kind: dto.ObjectView, Name: "v_a"},
		{Kind: dto.ObjectTable, Name: "t1"},
		{Kind: dto.ObjectView, Name: "v_b"},
		{Kind: dto.ObjectTable, Name: "t2"},
	}, false, false)
	assertSQL("RESTRICT mixed", sqlOf(mixed), []string{
		`DROP VIEW "public"."v_a" RESTRICT`,
		`DROP VIEW "public"."v_b" RESTRICT`,
		`DROP MATERIALIZED VIEW "public"."mv_a" RESTRICT`,
		`DROP TABLE "public"."t1", "public"."t2" RESTRICT`,
	})
	if !hasViewDependencyWarning(mixed.Warnings) {
		t.Fatalf("expected dependency-order warning for split views, got %q", mixed.Warnings)
	}
	if mixed.PlanAtomicity != dto.AtomicityNonAtomic {
		t.Fatalf("expected non_atomic for split views, got %s", mixed.PlanAtomicity)
	}

	// Views only -> one merged statement handles dependencies among them; no ordering needed.
	viewsOnly := preview([]dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_a"}, {Kind: dto.ObjectView, Name: "v_b"}}, false, false)
	assertSQL("views only", sqlOf(viewsOnly), []string{`DROP VIEW "public"."v_a", "public"."v_b" RESTRICT`})
	if hasViewDependencyWarning(viewsOnly.Warnings) {
		t.Fatalf("views-only merged drop must not warn about dependency ordering: %q", viewsOnly.Warnings)
	}

	// CASCADE needs no dependency ordering and never warns. Groups that an earlier statement may partly
	// remove (matviews after views under CASCADE, sequences after tables or views) get one step per object;
	// the first group and tables stay merged.
	cascade := preview([]dto.ObjectRef{
		{Kind: dto.ObjectMatView, Name: "mv_a"},
		{Kind: dto.ObjectView, Name: "v_a"},
		{Kind: dto.ObjectView, Name: "v_b"},
		{Kind: dto.ObjectMatView, Name: "mv_b"},
	}, true, false)
	assertSQL("CASCADE views + matviews", sqlOf(cascade), []string{
		`DROP VIEW "public"."v_a", "public"."v_b" CASCADE`,
		`DROP MATERIALIZED VIEW "public"."mv_a" CASCADE`,
		`DROP MATERIALIZED VIEW "public"."mv_b" CASCADE`,
	})
	if hasViewDependencyWarning(cascade.Warnings) {
		t.Fatalf("CASCADE drop must not warn about dependency ordering: %q", cascade.Warnings)
	}
	cascadeMatViews := preview([]dto.ObjectRef{{Kind: dto.ObjectMatView, Name: "mv_a"}, {Kind: dto.ObjectMatView, Name: "mv_b"}}, true, false)
	assertSQL("CASCADE matviews only", sqlOf(cascadeMatViews), []string{
		`DROP MATERIALIZED VIEW "public"."mv_a", "public"."mv_b" CASCADE`,
	})
	cascadeTables := preview([]dto.ObjectRef{
		{Kind: dto.ObjectSequence, Name: "s_owned"},
		{Kind: dto.ObjectTable, Name: "t1"},
		{Kind: dto.ObjectSequence, Name: "s_free"},
		{Kind: dto.ObjectTable, Name: "t2"},
	}, true, false)
	assertSQL("CASCADE tables + sequences", sqlOf(cascadeTables), []string{
		`DROP TABLE "public"."t1", "public"."t2" CASCADE`,
		`DROP SEQUENCE "public"."s_owned" CASCADE`,
		`DROP SEQUENCE "public"."s_free" CASCADE`,
	})
	// A table takes the sequences owned by its columns along even under RESTRICT, so sequences after tables
	// are split in both modes; sequences alone still merge.
	restrictTables := preview([]dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "t1"},
		{Kind: dto.ObjectSequence, Name: "s_owned"},
		{Kind: dto.ObjectSequence, Name: "s_free"},
	}, false, false)
	assertSQL("RESTRICT tables + sequences", sqlOf(restrictTables), []string{
		`DROP TABLE "public"."t1" RESTRICT`,
		`DROP SEQUENCE "public"."s_owned" RESTRICT`,
		`DROP SEQUENCE "public"."s_free" RESTRICT`,
	})
	restrictSequences := preview([]dto.ObjectRef{{Kind: dto.ObjectSequence, Name: "s_a"}, {Kind: dto.ObjectSequence, Name: "s_b"}}, false, false)
	assertSQL("RESTRICT sequences only", sqlOf(restrictSequences), []string{
		`DROP SEQUENCE "public"."s_a", "public"."s_b" RESTRICT`,
	})

	// ContinueOnError keeps input order; the warning appears once at least two views / matviews are dropped.
	contMixed := preview([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "v_a"},
		{Kind: dto.ObjectTable, Name: "t1"},
		{Kind: dto.ObjectView, Name: "v_b"},
	}, false, true)
	assertSQL("continue mixed", sqlOf(contMixed), []string{
		`DROP VIEW "public"."v_a" RESTRICT`,
		`DROP TABLE "public"."t1" RESTRICT`,
		`DROP VIEW "public"."v_b" RESTRICT`,
	})
	if !hasViewDependencyWarning(contMixed.Warnings) {
		t.Fatalf("expected dependency-order warning for continue-on-error views, got %q", contMixed.Warnings)
	}
	contSingle := preview([]dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_a"}, {Kind: dto.ObjectTable, Name: "t1"}}, false, true)
	if hasViewDependencyWarning(contSingle.Warnings) {
		t.Fatalf("a single view has nothing to order: %q", contSingle.Warnings)
	}
}

func TestCleanup_PGViewMatViewDropsFollowDependencyOrder(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name            string
		objects         []dto.ObjectRef
		continueOnError bool
		deps            []driver.ViewDependency
		// execErrs fails the DROPs at these 1-based attempt positions, as the server would.
		execErrs       map[int]error
		wantPreviewSQL []string
		wantExecSQL    []string
		// wantOutcomes defaults to every step applied, wantStatus to succeeded.
		wantOutcomes []dto.StepOutcome
		wantStatus   string
	}{
		{
			name:    "materialized view reads view",
			objects: []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_base"}, {Kind: dto.ObjectMatView, Name: "mv_on_v"}},
			deps:    []driver.ViewDependency{{Dependent: "mv_on_v", Referenced: "v_base"}},
			wantPreviewSQL: []string{
				`DROP VIEW "public"."v_base" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_on_v" RESTRICT`,
			},
			wantExecSQL: []string{
				`DROP MATERIALIZED VIEW "public"."mv_on_v" RESTRICT`,
				`DROP VIEW "public"."v_base" RESTRICT`,
			},
		},
		{
			name:    "view reads materialized view",
			objects: []dto.ObjectRef{{Kind: dto.ObjectMatView, Name: "mv_base"}, {Kind: dto.ObjectView, Name: "v_on_mv"}},
			deps:    []driver.ViewDependency{{Dependent: "v_on_mv", Referenced: "mv_base"}},
			wantPreviewSQL: []string{
				`DROP VIEW "public"."v_on_mv" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_base" RESTRICT`,
			},
			wantExecSQL: []string{
				`DROP VIEW "public"."v_on_mv" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_base" RESTRICT`,
			},
		},
		{
			name: "chain crossing both directions before merged table and sequence steps",
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectSequence, Name: "s_seq"},
				{Kind: dto.ObjectMatView, Name: "mv_base"},
				{Kind: dto.ObjectTable, Name: "t_orders"},
				{Kind: dto.ObjectView, Name: "v_mid"},
				{Kind: dto.ObjectMatView, Name: "mv_top"},
			},
			deps: []driver.ViewDependency{
				{Dependent: "mv_top", Referenced: "v_mid"},
				{Dependent: "v_mid", Referenced: "mv_base"},
			},
			wantPreviewSQL: []string{
				`DROP VIEW "public"."v_mid" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_base" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_top" RESTRICT`,
				`DROP TABLE "public"."t_orders" RESTRICT`,
				`DROP SEQUENCE "public"."s_seq" RESTRICT`,
			},
			wantExecSQL: []string{
				`DROP MATERIALIZED VIEW "public"."mv_top" RESTRICT`,
				`DROP VIEW "public"."v_mid" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_base" RESTRICT`,
				`DROP TABLE "public"."t_orders" RESTRICT`,
				`DROP SEQUENCE "public"."s_seq" RESTRICT`,
			},
		},
		{
			name:            "continue on error reorders only the view slots",
			continueOnError: true,
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: "v_base"},
				{Kind: dto.ObjectTable, Name: "t_orders"},
				{Kind: dto.ObjectMatView, Name: "mv_on_v"},
			},
			deps: []driver.ViewDependency{{Dependent: "mv_on_v", Referenced: "v_base"}},
			wantPreviewSQL: []string{
				`DROP VIEW "public"."v_base" RESTRICT`,
				`DROP TABLE "public"."t_orders" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_on_v" RESTRICT`,
			},
			wantExecSQL: []string{
				`DROP MATERIALIZED VIEW "public"."mv_on_v" RESTRICT`,
				`DROP TABLE "public"."t_orders" RESTRICT`,
				`DROP VIEW "public"."v_base" RESTRICT`,
			},
		},
		{
			// Under RESTRICT neither object of the cycle can go while the other depends on it, so PostgreSQL
			// refuses both DROPs with 2BP01 in the order they are tried: the independent matview is dropped
			// and the batch ends partially applied.
			name:            "dependency cycle under continue on error runs unrelated objects first, then the cycle in preview order",
			continueOnError: true,
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: "v_a"},
				{Kind: dto.ObjectMatView, Name: "mv_a"},
				{Kind: dto.ObjectMatView, Name: "mv_free"},
			},
			deps: []driver.ViewDependency{
				{Dependent: "v_a", Referenced: "mv_a"},
				{Dependent: "mv_a", Referenced: "v_a"},
			},
			execErrs: map[int]error{
				2: &dto.AppError{Code: dto.ErrInternal, Message: "cannot drop view v_a because other objects depend on it", SQLState: "2BP01"},
				3: &dto.AppError{Code: dto.ErrInternal, Message: "cannot drop materialized view mv_a because other objects depend on it", SQLState: "2BP01"},
			},
			wantPreviewSQL: []string{
				`DROP VIEW "public"."v_a" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_a" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_free" RESTRICT`,
			},
			wantExecSQL: []string{
				`DROP MATERIALIZED VIEW "public"."mv_free" RESTRICT`,
				`DROP VIEW "public"."v_a" RESTRICT`,
				`DROP MATERIALIZED VIEW "public"."mv_a" RESTRICT`,
			},
			wantOutcomes: []dto.StepOutcome{dto.StepApplied, dto.StepFailed, dto.StepFailed},
			wantStatus:   "partial_applied",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCleanupTestStack(t, fake.FaultBehavior{
				DetectedType:     dto.EnginePostgres,
				ViewDependencies: tc.deps,
				ExecErrAtStep:    tc.execErrs,
			}, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-dep-order")

			prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:          dto.CleanupActionDrop,
				ConnectionID:    pgConn.ID,
				Database:        "app_db",
				Schema:          "public",
				Objects:         tc.objects,
				ContinueOnError: tc.continueOnError,
			})
			if err != nil {
				t.Fatalf("preview failed: %v", err)
			}
			if st.fakeOpener.Opened.Load() != 0 {
				t.Fatalf("preview must not open DB connections, opened %d", st.fakeOpener.Opened.Load())
			}
			if !hasViewDependencyWarning(prev.Warnings) {
				t.Fatalf("expected dependency-order warning, got %q", prev.Warnings)
			}
			if len(prev.Steps) != len(tc.wantPreviewSQL) {
				t.Fatalf("expected %d preview steps, got %+v", len(tc.wantPreviewSQL), prev.Steps)
			}
			for i, want := range tc.wantPreviewSQL {
				if prev.Steps[i].SQL != want {
					t.Fatalf("preview step %d SQL = %q, want %q", i, prev.Steps[i].SQL, want)
				}
			}

			rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:    pgConn.ID,
				Database:        "app_db",
				Schema:          "public",
				Objects:         tc.objects,
				ContinueOnError: tc.continueOnError,
				TargetSnapshot:  prev.TargetSnapshot,
			})
			if err != nil {
				t.Fatalf("DropObjects failed: %v", err)
			}
			wantOutcomes, wantStatus := tc.wantOutcomes, tc.wantStatus
			if wantOutcomes == nil {
				wantOutcomes = make([]dto.StepOutcome, len(tc.wantExecSQL))
				for i := range wantOutcomes {
					wantOutcomes[i] = dto.StepApplied
				}
				wantStatus = "succeeded"
			}
			if rep.OverallStatus != wantStatus || !slices.Equal(reportOutcomes(rep), wantOutcomes) {
				t.Fatalf("got %s %v, want %s %v (report %+v)", rep.OverallStatus, reportOutcomes(rep), wantStatus, wantOutcomes, rep)
			}
			execLog := st.fakeOpener.ExecutedStatements()
			if len(execLog) != len(tc.wantExecSQL) || len(rep.StepResults) != len(tc.wantExecSQL) {
				t.Fatalf("expected %d executed steps, got exec=%+v report=%+v", len(tc.wantExecSQL), execLog, rep.StepResults)
			}
			for i, want := range tc.wantExecSQL {
				if execLog[i].SQL != want {
					t.Fatalf("executed step %d SQL = %q, want %q", i, execLog[i].SQL, want)
				}
				res := rep.StepResults[i]
				if res.Index != i || res.SQL != want || res.Outcome != wantOutcomes[i] || len(res.Targets) != 1 {
					t.Fatalf("report step %d mismatch: %+v (want SQL %q, outcome %s)", i, res, want, wantOutcomes[i])
				}
				// A refused DROP keeps the server's dependency error, so it reads as the RESTRICT refusal it is.
				if injected, ok := tc.execErrs[i+1].(*dto.AppError); ok {
					if res.ErrorCode != dto.ErrInternal || !strings.Contains(res.RawDBError, injected.Message) {
						t.Fatalf("step %d must keep the server's error %q, got code=%q raw=%q", i, injected.Message, res.ErrorCode, res.RawDBError)
					}
				}
			}
		})
	}
}

func TestCleanup_PGDependencyCyclesRejectedBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		objects     []dto.ObjectRef
		deps        []driver.ViewDependency
		wantParts   []string
		unwantParts []string
	}{
		{
			name: "views depending on each other next to an unrelated matview",
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: "v_cyc_a"},
				{Kind: dto.ObjectView, Name: "v_cyc_b"},
				{Kind: dto.ObjectView, Name: "v_down"},
				{Kind: dto.ObjectMatView, Name: "mv_free"},
			},
			deps: []driver.ViewDependency{
				{Dependent: "v_cyc_a", Referenced: "v_cyc_b"},
				{Dependent: "v_cyc_b", Referenced: "v_cyc_a"},
				{Dependent: "v_cyc_a", Referenced: "v_down"},
			},
			wantParts: []string{
				"视图 v_cyc_a、v_cyc_b 互相依赖", "同一条 DROP VIEW", "请只勾选这几个视图重新发起删除",
				"若它们仍被未选中的对象依赖",
			},
			unwantParts: []string{"v_down", "mv_free", "CASCADE", "请先删除"},
		},
		{
			name: "views depending on each other with selected dependents outside the cycle",
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: "v_cyc_a"},
				{Kind: dto.ObjectView, Name: "v_cyc_b"},
				{Kind: dto.ObjectView, Name: "v_dep2"},
				{Kind: dto.ObjectMatView, Name: "mv_dep"},
				{Kind: dto.ObjectMatView, Name: "mv_free"},
			},
			deps: []driver.ViewDependency{
				{Dependent: "v_cyc_a", Referenced: "v_cyc_b"},
				{Dependent: "v_cyc_b", Referenced: "v_cyc_a"},
				{Dependent: "mv_dep", Referenced: "v_cyc_a"},
				{Dependent: "v_dep2", Referenced: "mv_dep"},
			},
			wantParts: []string{
				"视图 v_cyc_a、v_cyc_b 互相依赖",
				"请先删除依赖它们的 v_dep2、mv_dep，再只勾选这几个视图重新发起删除",
			},
			unwantParts: []string{"mv_free", "若它们仍被未选中的对象依赖"},
		},
		{
			name: "materialized views depending on each other next to a view",
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: "v_free"},
				{Kind: dto.ObjectMatView, Name: "mv_cyc_a"},
				{Kind: dto.ObjectMatView, Name: "mv_cyc_b"},
			},
			deps: []driver.ViewDependency{
				{Dependent: "mv_cyc_a", Referenced: "mv_cyc_b"},
				{Dependent: "mv_cyc_b", Referenced: "mv_cyc_a"},
			},
			wantParts:   []string{"物化视图 mv_cyc_a、mv_cyc_b 互相依赖", "同一条 DROP MATERIALIZED VIEW", "请只勾选这几个物化视图"},
			unwantParts: []string{"v_free"},
		},
		{
			name: "view and matview depending on each other, plus a second same-kind cycle",
			objects: []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: "v_x"},
				{Kind: dto.ObjectView, Name: "v_cyc_a"},
				{Kind: dto.ObjectView, Name: "v_cyc_b"},
				{Kind: dto.ObjectMatView, Name: "mv_x"},
			},
			deps: []driver.ViewDependency{
				{Dependent: "v_x", Referenced: "mv_x"},
				{Dependent: "mv_x", Referenced: "v_x"},
				{Dependent: "v_cyc_a", Referenced: "v_cyc_b"},
				{Dependent: "v_cyc_b", Referenced: "v_cyc_a"},
			},
			wantParts: []string{
				"视图与物化视图 v_x、mv_x 互相依赖", "勾选 CASCADE",
				"；视图 v_cyc_a、v_cyc_b 互相依赖",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCleanupTestStack(t, fake.FaultBehavior{
				DetectedType:     dto.EnginePostgres,
				ViewDependencies: tc.deps,
			}, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-dep-cycle")

			prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:       dto.CleanupActionDrop,
				ConnectionID: pgConn.ID,
				Database:     "app_db",
				Schema:       "public",
				Objects:      tc.objects,
			})
			if err != nil {
				t.Fatalf("preview failed: %v", err)
			}
			_, err = st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:   pgConn.ID,
				Database:       "app_db",
				Schema:         "public",
				Objects:        tc.objects,
				TargetSnapshot: prev.TargetSnapshot,
			})
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
			msg := err.Error()
			for _, want := range append(tc.wantParts, "尚未执行任何删除语句") {
				if !strings.Contains(msg, want) {
					t.Fatalf("cycle error %q is missing %q", msg, want)
				}
			}
			for _, unwanted := range tc.unwantParts {
				if strings.Contains(msg, unwanted) {
					t.Fatalf("cycle error %q must not mention %q", msg, unwanted)
				}
			}
			if got := len(st.fakeOpener.ExecutedStatements()); got != 0 {
				t.Fatalf("a rejected cycle must dispatch no DROP, executed %d", got)
			}
		})
	}
}

func TestCleanup_PGImplicitlyRemovedTargetsNeedEvidence(t *testing.T) {
	ctx := context.Background()
	objs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "orders"},
		{Kind: dto.ObjectSequence, Name: "orders_id_seq"},
		{Kind: dto.ObjectSequence, Name: "free_seq"},
	}
	wantSQL := []string{
		`DROP TABLE "public"."orders" RESTRICT`,
		`DROP SEQUENCE "public"."orders_id_seq" RESTRICT`,
		`DROP SEQUENCE "public"."free_seq" RESTRICT`,
	}
	allTargets := map[string]driver.RelationIdentity{
		"orders":        {OID: 11, Kind: dto.ObjectTable},
		"orders_id_seq": {OID: 12, Kind: dto.ObjectSequence},
		"free_seq":      {OID: 13, Kind: dto.ObjectSequence},
	}
	// ownedBy says that dropping the table of step 0 removes the sequence of step 1, as the evidence read before
	// step 0 found.
	ownedBy := map[string][]string{"orders": {"orders_id_seq"}}
	// seqResolvesTo makes orders_id_seq resolve to id when a step checks it (ok false: to nothing).
	seqResolvesTo := func(id driver.RelationIdentity, ok bool) func(string) (driver.RelationIdentity, bool) {
		return func(name string) (driver.RelationIdentity, bool) {
			if name == "orders_id_seq" {
				return id, ok
			}
			id, found := allTargets[name]
			return id, found
		}
	}
	dropTable, dropOwned, dropFree := wantSQL[0], wantSQL[1], wantSQL[2]
	const candidateGone = "本步预计会连带删除已选的序列 orders_id_seq，但原名下未找到预期对象，本步未发送 DROP"
	applied, failed, notRun, rolledBack, unknown := dto.StepApplied, dto.StepFailed, dto.StepNotRun, dto.StepRolledBack, dto.StepOutcomeUnknown
	explicit, cascaded := dto.CompletionExplicit, dto.CompletionCascaded
	cases := []struct {
		name            string
		behavior        fake.FaultBehavior
		continueOnError bool
		wantStatus      string
		wantOutcomes    []dto.StepOutcome
		wantCompletions []dto.StepCompletion
		wantExec        []string
		// wantCandidates lists, per guarded step that ran, the candidates it checked.
		wantCandidates [][]string
		// wantRaw maps a step to a substring its error must contain.
		wantRaw map[int]string
		// wantChanged maps a step to the targets it must report as changed; every other step reports none.
		wantChanged map[int][]string
		// wantRemoval, when set, is the report's removal summary.
		wantRemoval *dto.RemovalSummary
	}{
		{
			// Step 0 checked the sequence under lock, saw its OID gone after the DROP and committed, so step 1
			// is done without sending anything.
			name:            "owned sequence proven removed by the committed step 0",
			behavior:        fake.FaultBehavior{DropTargets: allTargets, DropRemoves: ownedBy},
			wantStatus:      "succeeded",
			wantOutcomes:    []dto.StepOutcome{applied, applied, applied},
			wantCompletions: []dto.StepCompletion{explicit, cascaded, explicit},
			wantExec:        []string{dropTable, dropFree},
			wantCandidates:  [][]string{{"orders_id_seq"}, nil},
			wantRemoval:     &dto.RemovalSummary{Targets: 3, ExplicitSteps: 2, Cascaded: []dto.CascadeCount{{ByStep: 0, Count: 1}}},
		},
		{
			name: "missing before step 0",
			behavior: fake.FaultBehavior{
				DropTargets: map[string]driver.RelationIdentity{"orders": allTargets["orders"], "free_seq": allTargets["free_seq"]},
				DropRemoves: ownedBy,
			},
			wantStatus:      "partial_applied",
			wantOutcomes:    []dto.StepOutcome{applied, failed, notRun},
			wantCompletions: []dto.StepCompletion{explicit, "", ""},
			wantExec:        []string{dropTable},
			wantCandidates:  [][]string{nil, nil},
			wantRaw:         map[int]string{1: `"orders_id_seq" does not exist`},
			wantRemoval:     &dto.RemovalSummary{Targets: 1, ExplicitSteps: 1},
		},
		{
			// Nothing predicted that step 0 removes it, and its OID is gone: the source cannot be told.
			name:            "gone without any step predicted to remove it",
			behavior:        fake.FaultBehavior{DropTargets: allTargets, GuardIdentity: seqResolvesTo(driver.RelationIdentity{}, false)},
			wantStatus:      "partial_applied",
			wantOutcomes:    []dto.StepOutcome{applied, failed, notRun},
			wantCompletions: []dto.StepCompletion{explicit, "", ""},
			wantExec:        []string{dropTable},
			wantCandidates:  [][]string{nil, nil},
			wantRaw:         map[int]string{1: "原对象 orders_id_seq 已不存在，无法确认删除来源。本步未发送 DROP"},
			wantChanged:     map[int][]string{1: {"orders_id_seq"}},
		},
		{
			name: "gone, and its OID cannot be looked up",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, GuardIdentity: seqResolvesTo(driver.RelationIdentity{}, false),
				ExistingRelationsErr: dto.NewAppError(dto.ErrSessionLost, "fake session lost", "EOF"),
			},
			wantStatus:      "partial_applied",
			wantOutcomes:    []dto.StepOutcome{applied, failed, notRun},
			wantCompletions: []dto.StepCompletion{explicit, "", ""},
			wantExec:        []string{dropTable},
			wantCandidates:  [][]string{nil, nil},
			wantRaw:         map[int]string{1: "原名下已找不到 orders_id_seq。本步未发送 DROP"},
			wantChanged:     map[int][]string{1: {"orders_id_seq"}},
		},
		{
			// The sequence's owner changed before step 0: still there after the table drop, so its own step
			// drops it.
			name:            "predicted, but the sequence survives the table drop",
			behavior:        fake.FaultBehavior{DropTargets: allTargets, DropRemoves: ownedBy, GuardCandidateSurvivors: map[string]bool{"orders_id_seq": true}},
			wantStatus:      "succeeded",
			wantOutcomes:    []dto.StepOutcome{applied, applied, applied},
			wantCompletions: []dto.StepCompletion{explicit, explicit, explicit},
			wantExec:        []string{dropTable, dropOwned, dropFree},
			wantCandidates:  [][]string{{"orders_id_seq"}, nil, nil},
		},
		{
			// Another session dropped the sequence before step 0: step 0 stops before its DROP.
			name:           "predicted, but gone before step 0",
			behavior:       fake.FaultBehavior{DropTargets: allTargets, DropRemoves: ownedBy, GuardIdentity: seqResolvesTo(driver.RelationIdentity{}, false)},
			wantStatus:     "failed",
			wantOutcomes:   []dto.StepOutcome{failed, notRun, notRun},
			wantExec:       nil,
			wantCandidates: [][]string{{"orders_id_seq"}},
			wantRaw:        map[int]string{0: candidateGone},
			// The table of step 0 is as it was: only the sequence it expected to remove changed.
			wantChanged: map[int][]string{0: {"orders_id_seq"}},
			wantRemoval: &dto.RemovalSummary{},
		},
		{
			name:            "predicted, but gone before step 0, continuing on error",
			behavior:        fake.FaultBehavior{DropTargets: allTargets, DropRemoves: ownedBy, GuardIdentity: seqResolvesTo(driver.RelationIdentity{}, false)},
			continueOnError: true,
			wantStatus:      "partial_applied",
			wantOutcomes:    []dto.StepOutcome{failed, failed, applied},
			wantCompletions: []dto.StepCompletion{"", "", explicit},
			wantExec:        []string{dropFree},
			wantCandidates:  [][]string{{"orders_id_seq"}, nil, nil},
			wantRaw:         map[int]string{0: candidateGone, 1: "原对象 orders_id_seq 已不存在，无法确认删除来源"},
			wantChanged:     map[int][]string{0: {"orders_id_seq"}, 1: {"orders_id_seq"}},
		},
		{
			// A new sequence took the name before step 0. Neither step touches it.
			name: "predicted, but a new object took the name before step 0",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, DropRemoves: ownedBy, ExistingOIDs: map[int64]bool{12: true},
				GuardIdentity: seqResolvesTo(driver.RelationIdentity{OID: 99, Kind: dto.ObjectSequence}, true),
			},
			continueOnError: true,
			wantStatus:      "partial_applied",
			wantOutcomes:    []dto.StepOutcome{failed, failed, applied},
			wantCompletions: []dto.StepCompletion{"", "", explicit},
			wantExec:        []string{dropFree},
			wantCandidates:  [][]string{{"orders_id_seq"}, nil, nil},
			wantRaw:         map[int]string{0: candidateGone, 1: "orders_id_seq 已不是本次执行开始时的那个序列，可能被其他会话改名后重建"},
			wantChanged:     map[int][]string{0: {"orders_id_seq"}, 1: {"orders_id_seq"}},
		},
		{
			name: "the predicted sequence disappeared at lock time (42P01)",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, DropRemoves: ownedBy,
				GuardCandidateLockErr: &dto.AppError{Code: dto.ErrInternal, Message: `relation "orders_id_seq" does not exist`, SQLState: "42P01"},
			},
			wantStatus:     "failed",
			wantOutcomes:   []dto.StepOutcome{failed, notRun, notRun},
			wantExec:       nil,
			wantCandidates: [][]string{{"orders_id_seq"}},
			wantRaw:        map[int]string{0: candidateGone},
			wantChanged:    map[int][]string{0: {"orders_id_seq"}},
		},
		{
			name: "the lock of the predicted sequence cannot be taken",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, DropRemoves: ownedBy,
				GuardCandidateLockErr: &dto.AppError{Code: dto.ErrInternal, Message: "canceling statement due to lock timeout", SQLState: "55P03"},
			},
			wantStatus:     "failed",
			wantOutcomes:   []dto.StepOutcome{failed, notRun, notRun},
			wantExec:       nil,
			wantCandidates: [][]string{{"orders_id_seq"}},
			wantRaw:        map[int]string{0: "删除前未能锁定本步预计会连带删除的序列 orders_id_seq，为避免删错对象没有发出 DROP 语句"},
		},
		{
			// The DROP of step 0 failed and rolled back: nothing is recorded, so step 1 drops the sequence.
			name: "step 0 rolled back",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, DropRemoves: ownedBy,
				ExecErrAtStep: map[int]error{1: &dto.AppError{Code: dto.ErrInternal, Message: "cannot drop table orders because other objects depend on it", SQLState: "2BP01"}},
			},
			continueOnError: true,
			wantStatus:      "partial_applied",
			wantOutcomes:    []dto.StepOutcome{failed, applied, applied},
			wantCompletions: []dto.StepCompletion{"", explicit, explicit},
			wantExec:        []string{dropTable, dropOwned, dropFree},
			wantCandidates:  [][]string{{"orders_id_seq"}, nil, nil},
		},
		{
			name: "COMMIT of step 0 rejected by the server",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, DropRemoves: ownedBy,
				GuardCommitErr: &dto.AppError{Code: dto.ErrInternal, Message: "could not serialize access", SQLState: "40001"}, GuardCommitSent: true,
			},
			continueOnError: true,
			wantStatus:      "failed",
			// Every step's COMMIT is rejected, so the sequence step fails the same way: but it did run.
			wantOutcomes:   []dto.StepOutcome{failed, failed, failed},
			wantExec:       []string{dropTable, dropOwned, dropFree},
			wantCandidates: [][]string{{"orders_id_seq"}, nil, nil},
		},
		{
			name: "COMMIT of step 0 sent without an answer",
			behavior: fake.FaultBehavior{
				DropTargets: allTargets, DropRemoves: ownedBy,
				GuardCommitErr: errors.New("unexpected EOF"), GuardCommitSent: true,
			},
			continueOnError: true,
			wantStatus:      "outcome_unknown",
			wantOutcomes:    []dto.StepOutcome{unknown, notRun, notRun},
			wantExec:        []string{dropTable},
			wantCandidates:  [][]string{{"orders_id_seq"}},
		},
		{
			name:            "the server answers COMMIT of step 0 with ROLLBACK",
			behavior:        fake.FaultBehavior{DropTargets: allTargets, DropRemoves: ownedBy, GuardCommitRolledBack: true},
			continueOnError: true,
			wantStatus:      "rolled_back",
			wantOutcomes:    []dto.StepOutcome{rolledBack, notRun, notRun},
			wantExec:        []string{dropTable},
			wantCandidates:  [][]string{{"orders_id_seq"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.behavior
			b.DetectedType = dto.EnginePostgres
			st := newCleanupTestStack(t, b, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-owned-seq")
			prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:          dto.CleanupActionDrop,
				ConnectionID:    pgConn.ID,
				Database:        "app_db",
				Schema:          "public",
				Objects:         objs,
				ContinueOnError: tc.continueOnError,
			})
			if err != nil {
				t.Fatalf("preview failed: %v", err)
			}
			for i, want := range wantSQL {
				if prev.Steps[i].SQL != want {
					t.Fatalf("preview step %d SQL = %q, want %q", i, prev.Steps[i].SQL, want)
				}
			}
			rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:    pgConn.ID,
				Database:        "app_db",
				Schema:          "public",
				Objects:         objs,
				ContinueOnError: tc.continueOnError,
				TargetSnapshot:  prev.TargetSnapshot,
			})
			if err != nil {
				t.Fatalf("DropObjects failed: %v", err)
			}
			if rep.OverallStatus != tc.wantStatus || !slices.Equal(reportOutcomes(rep), tc.wantOutcomes) {
				t.Fatalf("got %s %v, want %s %v (report %+v)", rep.OverallStatus, reportOutcomes(rep), tc.wantStatus, tc.wantOutcomes, rep.StepResults)
			}
			for i, res := range rep.StepResults {
				want := dto.StepCompletion("")
				if i < len(tc.wantCompletions) {
					want = tc.wantCompletions[i]
				}
				if res.Completion != want {
					t.Fatalf("step %d completion = %q, want %q (report %+v)", i, res.Completion, want, rep.StepResults)
				}
				if res.Completion == dto.CompletionCascaded {
					if !slices.Equal(res.Cascaded, []dto.CascadedTarget{{Target: "orders_id_seq", ByStep: 0}}) {
						t.Fatalf("step %d must name step 0 as the one that removed its target, got %+v", i, res.Cascaded)
					}
					if !slices.Equal(rep.StepResults[0].AlsoRemoved, []dto.RemovedTarget{{Target: "orders_id_seq", Step: i}}) {
						t.Fatalf("step 0 must list the target of step %d it removed, got %+v", i, rep.StepResults[0].AlsoRemoved)
					}
				} else if len(res.Cascaded) != 0 {
					t.Fatalf("step %d must not attribute anything to an earlier step, got %+v", i, res.Cascaded)
				}
				if !slices.Equal(res.ChangedTargets, tc.wantChanged[i]) {
					t.Fatalf("step %d changed targets = %q, want %q (report %+v)", i, res.ChangedTargets, tc.wantChanged[i], res)
				}
				if sub, ok := tc.wantRaw[i]; ok && !strings.Contains(res.RawDBError, sub) {
					t.Fatalf("step %d raw error %q must contain %q", i, res.RawDBError, sub)
				}
				if res.Outcome == failed && res.ErrorCode == dto.ErrSchemaChanged && !strings.Contains(res.RawDBError, "没有删除任何对象") {
					t.Fatalf("step %d: a changed target must say nothing was dropped: %q", i, res.RawDBError)
				}
			}
			if got := fakeExecutedSQL(st); !slices.Equal(got, tc.wantExec) {
				t.Fatalf("executed %q, want %q", got, tc.wantExec)
			}
			if rep.Removal == nil {
				t.Fatalf("a PostgreSQL DROP report must carry its removal summary")
			}
			if tc.wantRemoval != nil && !reflect.DeepEqual(*rep.Removal, *tc.wantRemoval) {
				t.Fatalf("removal summary = %+v, want %+v", *rep.Removal, *tc.wantRemoval)
			}
			calls := st.fakeOpener.GuardedDropCalls()
			if len(calls) != len(tc.wantCandidates) {
				t.Fatalf("guarded steps run = %d, want %d (%+v)", len(calls), len(tc.wantCandidates), calls)
			}
			for i, call := range calls {
				var names []string
				for _, cand := range call.Candidates {
					names = append(names, cand.Name)
					if want := allTargets[cand.Name]; cand.OID != want.OID || cand.Kind != want.Kind {
						t.Fatalf("candidate %s must carry its original identity %+v, got %+v", cand.Name, want, cand)
					}
				}
				if !slices.Equal(names, tc.wantCandidates[i]) {
					t.Fatalf("guarded step %d checked candidates %v, want %v", i, names, tc.wantCandidates[i])
				}
			}
		})
	}

	// A merged step whose targets an earlier step removed only in part stops: dropping the rest needs SQL the user
	// never saw. The fake predicts that the view removes one of the merged tables to reach that state.
	t.Run("merged step left with part of its targets", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			DropTargets: map[string]driver.RelationIdentity{
				"mv_v": {OID: 51, Kind: dto.ObjectView},
				"mt_a": {OID: 52, Kind: dto.ObjectTable},
				"mt_b": {OID: 53, Kind: dto.ObjectTable},
			},
			DropRemoves: map[string][]string{"mv_v": {"mt_a"}},
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-merged-partial")
		// Stop on error, so the tables stay merged into one statement.
		rep, err := pgFakeDrop(t, st, pgConn.ID, []dto.ObjectRef{
			{Kind: dto.ObjectView, Name: "mv_v"},
			{Kind: dto.ObjectTable, Name: "mt_a"},
			{Kind: dto.ObjectTable, Name: "mt_b"},
		}, false, false)
		if err != nil {
			t.Fatalf("DropObjects failed: %v", err)
		}
		if got := reportOutcomes(rep); !slices.Equal(got, []dto.StepOutcome{applied, failed}) {
			t.Fatalf("outcomes = %v, want [applied failed] (report %+v)", got, rep.StepResults)
		}
		last := rep.StepResults[1]
		if last.ErrorCode != dto.ErrSchemaChanged || !slices.Equal(last.Cascaded, []dto.CascadedTarget{{Target: "mt_a", ByStep: 0}}) ||
			!strings.Contains(last.RawDBError, "mt_a 随步骤 1 删除") || !strings.Contains(last.RawDBError, "本步未发送 DROP") {
			t.Fatalf("the merged step must stop and attribute only mt_a, got %+v", last)
		}
		// Nothing was read about mt_b, so nothing is claimed about it, and no target changed.
		if !strings.Contains(last.RawDBError, "其余目标 mt_b 本步未执行，现状未核实") || strings.Contains(last.RawDBError, "仍在") ||
			len(last.ChangedTargets) != 0 {
			t.Fatalf("the rest of the merged step must be reported as not run and not checked, got %+v", last)
		}
		if !slices.Equal(rep.StepResults[0].AlsoRemoved, []dto.RemovedTarget{{Target: "mt_a", Step: 1}}) {
			t.Fatalf("the view step must list the table it removed, got %+v", rep.StepResults[0].AlsoRemoved)
		}
		// One explicit step and one target it removed along: two removed targets, mt_a counted once.
		if want := (dto.RemovalSummary{Targets: 2, ExplicitSteps: 1, Cascaded: []dto.CascadeCount{{ByStep: 0, Count: 1}}}); rep.Removal == nil ||
			!reflect.DeepEqual(*rep.Removal, want) {
			t.Fatalf("removal summary = %+v, want %+v", rep.Removal, want)
		}
		if got := fakeExecutedSQL(st); !slices.Equal(got, []string{`DROP VIEW "public"."mv_v" RESTRICT`}) {
			t.Fatalf("only the view may be dropped, executed %q", got)
		}
	})

	// A batch that stops early still names, on its steps that did not run, the targets a committed earlier step
	// removed: the record belongs to the target, whatever the outcome of its own step.
	t.Run("a stopped batch keeps the removal records of the steps that did not run", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType:  dto.EnginePostgres,
			DropTargets:   allTargets,
			DropRemoves:   ownedBy,
			ExecErrAtStep: map[int]error{2: &dto.AppError{Code: dto.ErrInternal, Message: "must be owner of sequence free_seq", SQLState: "42501"}},
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-stopped-records")
		rep, err := pgFakeDrop(t, st, pgConn.ID, []dto.ObjectRef{
			{Kind: dto.ObjectTable, Name: "orders"},
			{Kind: dto.ObjectSequence, Name: "free_seq"},
			{Kind: dto.ObjectSequence, Name: "orders_id_seq"},
		}, false, false)
		if err != nil {
			t.Fatalf("DropObjects failed: %v", err)
		}
		if got := reportOutcomes(rep); !slices.Equal(got, []dto.StepOutcome{applied, failed, notRun}) {
			t.Fatalf("outcomes = %v, want [applied failed not_run] (report %+v)", got, rep.StepResults)
		}
		if notRunStep := rep.StepResults[2]; notRunStep.Completion != "" ||
			!slices.Equal(notRunStep.Cascaded, []dto.CascadedTarget{{Target: "orders_id_seq", ByStep: 0}}) {
			t.Fatalf("the step that did not run must still name step 0 as the one that removed its target, got %+v", notRunStep)
		}
		if !slices.Equal(rep.StepResults[0].AlsoRemoved, []dto.RemovedTarget{{Target: "orders_id_seq", Step: 2}}) {
			t.Fatalf("step 0 must list the target of step 2 it removed, got %+v", rep.StepResults[0].AlsoRemoved)
		}
		if want := (dto.RemovalSummary{Targets: 2, ExplicitSteps: 1, Cascaded: []dto.CascadeCount{{ByStep: 0, Count: 1}}}); rep.Removal == nil ||
			!reflect.DeepEqual(*rep.Removal, want) {
			t.Fatalf("removal summary = %+v, want %+v", rep.Removal, want)
		}
		if got := fakeExecutedSQL(st); !slices.Equal(got, []string{dropTable, dropFree}) {
			t.Fatalf("executed %q, want the table and the failed free_seq only", got)
		}
	})

	t.Run("independent target renamed during a CASCADE batch", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			DropTargets: map[string]driver.RelationIdentity{
				"rr_t":   {OID: 21, Kind: dto.ObjectTable},
				"rr_seq": {OID: 22, Kind: dto.ObjectSequence},
			},
			// rr_seq is still there under its new name, and dropping rr_t would not remove it anyway.
			ExistingOIDs:  map[int64]bool{22: true},
			ExecErrAtStep: map[int]error{2: &dto.AppError{Code: dto.ErrInternal, Message: `sequence "rr_seq" does not exist`, SQLState: "42P01"}},
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-cascade-rename")
		cascadeObjs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "rr_t"}, {Kind: dto.ObjectSequence, Name: "rr_seq"}}
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionDrop,
			ConnectionID: pgConn.ID,
			Database:     "app_db",
			Schema:       "public",
			Objects:      cascadeObjs,
			Cascade:      true,
		})
		if err != nil {
			t.Fatalf("preview failed: %v", err)
		}
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:   pgConn.ID,
			Database:       "app_db",
			Schema:         "public",
			Objects:        cascadeObjs,
			Cascade:        true,
			TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("DropObjects failed: %v", err)
		}
		if rep.OverallStatus != "partial_applied" || rep.StepResults[0].Outcome != dto.StepApplied || rep.StepResults[1].Outcome != dto.StepFailed {
			t.Fatalf("a renamed independent target must not count as removed by CASCADE, got %+v", rep)
		}
	})

	t.Run("evidence read failure dispatches nothing", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType:    dto.EnginePostgres,
			DropEvidenceErr: dto.NewAppError(dto.ErrSessionLost, "fake session lost", "EOF"),
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-evidence-read-fail")
		drop := func(objs []dto.ObjectRef, cascade bool) error {
			t.Helper()
			prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:       dto.CleanupActionDrop,
				ConnectionID: pgConn.ID,
				Database:     "app_db",
				Schema:       "public",
				Objects:      objs,
				Cascade:      cascade,
			})
			if err != nil {
				t.Fatalf("preview failed: %v", err)
			}
			_, err = st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:   pgConn.ID,
				Database:       "app_db",
				Schema:         "public",
				Objects:        objs,
				Cascade:        cascade,
				TargetSnapshot: prev.TargetSnapshot,
			})
			return err
		}
		// Every step checks its targets against the evidence, so even a single merged step depends on the read.
		singleStep := []dto.ObjectRef{{Kind: dto.ObjectSequence, Name: "s_a"}, {Kind: dto.ObjectSequence, Name: "s_b"}}
		for _, tc := range []struct {
			objs    []dto.ObjectRef
			cascade bool
		}{{singleStep, false}, {objs, false}, {objs, true}} {
			err := drop(tc.objs, tc.cascade)
			assertAppErrorCode(t, err, dto.ErrSessionLost)
			if !strings.Contains(err.Error(), "读取删除依据失败") || !strings.Contains(err.Error(), "尚未执行任何删除语句") {
				t.Fatalf("%v cascade=%v: unexpected error: %v", tc.objs, tc.cascade, err)
			}
			if got := len(st.fakeOpener.ExecutedStatements()); got != 0 {
				t.Fatalf("%v cascade=%v: an evidence read failure must dispatch no DROP, exec log grew to %d", tc.objs, tc.cascade, got)
			}
		}
	})
}

func TestCleanup_PGDependencyReadFailureDispatchesNothing(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{
		DetectedType:        dto.EnginePostgres,
		ViewDependenciesErr: dto.NewAppError(dto.ErrSessionLost, "fake session lost", "EOF"),
	}, withPGTypedFake)
	pgConn := savePGFakeConn(t, st, "pg-dep-read-fail")

	drop := func(objs []dto.ObjectRef) (dto.MigrationReport, error) {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionDrop,
			ConnectionID: pgConn.ID,
			Database:     "app_db",
			Schema:       "public",
			Objects:      objs,
		})
		if err != nil {
			t.Fatalf("preview failed: %v", err)
		}
		return st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:   pgConn.ID,
			Database:       "app_db",
			Schema:         "public",
			Objects:        objs,
			TargetSnapshot: prev.TargetSnapshot,
		})
	}

	// Views of a single kind merge into one statement and never read dependencies.
	rep, err := drop([]dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_a"}, {Kind: dto.ObjectView, Name: "v_b"}})
	if err != nil || rep.OverallStatus != "succeeded" {
		t.Fatalf("views-only drop must not depend on the dependency read: err=%v report=%+v", err, rep)
	}
	if got := len(st.fakeOpener.ExecutedStatements()); got != 1 {
		t.Fatalf("expected 1 merged DROP VIEW statement, got %d", got)
	}

	// Mixed kinds need the dependency read; its failure aborts before any DROP is dispatched.
	_, err = drop([]dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_base"}, {Kind: dto.ObjectMatView, Name: "mv_on_v"}})
	assertAppErrorCode(t, err, dto.ErrSessionLost)
	if !strings.Contains(err.Error(), "尚未执行任何删除语句") {
		t.Fatalf("expected error to state nothing was executed, got %v", err)
	}
	if got := len(st.fakeOpener.ExecutedStatements()); got != 1 {
		t.Fatalf("dependency read failure must dispatch no DROP, exec log grew to %d", got)
	}
}

// pgFakeDrop previews and executes a DROP of objs on a fake PostgreSQL connection of st.
func pgFakeDrop(t *testing.T, st *cleanupTestStack, connID string, objs []dto.ObjectRef, cascade, continueOnError bool) (dto.MigrationReport, error) {
	t.Helper()
	ctx := context.Background()
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    connID,
		Database:        "app_db",
		Schema:          "public",
		Objects:         objs,
		Cascade:         cascade,
		ContinueOnError: continueOnError,
	})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	return st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:    connID,
		Database:        "app_db",
		Schema:          "public",
		Objects:         objs,
		Cascade:         cascade,
		ContinueOnError: continueOnError,
		TargetSnapshot:  prev.TargetSnapshot,
	})
}

func fakeExecutedSQL(st *cleanupTestStack) []string {
	stmts := st.fakeOpener.ExecutedStatements()
	out := make([]string, len(stmts))
	for i, s := range stmts {
		out[i] = s.SQL
	}
	return out
}

func reportOutcomes(rep dto.MigrationReport) []dto.StepOutcome {
	out := make([]dto.StepOutcome, len(rep.StepResults))
	for i, res := range rep.StepResults {
		out[i] = res.Outcome
	}
	return out
}

func TestCleanup_PGGuardedDropChecksIdentityBeforeEachStep(t *testing.T) {
	objs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "rp_t"},
		{Kind: dto.ObjectSequence, Name: "rp_seq"},
	}
	baseline := map[string]driver.RelationIdentity{
		"rp_t":   {OID: 31, Kind: dto.ObjectTable},
		"rp_seq": {OID: 32, Kind: dto.ObjectSequence},
	}
	// What each name resolves to when its step runs: rp_seq got renamed away and a new object took the name.
	nameNowIs := func(current driver.RelationIdentity) func(string) (driver.RelationIdentity, bool) {
		return func(name string) (driver.RelationIdentity, bool) {
			if name == "rp_seq" {
				return current, true
			}
			id, ok := baseline[name]
			return id, ok
		}
	}
	tableOnly := []string{`DROP TABLE "public"."rp_t" RESTRICT`}

	for _, tc := range []struct {
		name    string
		current driver.RelationIdentity
		removes map[string][]string
		// afterStep0, when set, makes rp_seq resolve to current only once the DROP of step 0 was sent.
		afterStep0      bool
		wantOutcomes    []dto.StepOutcome
		wantCompletions []dto.StepCompletion
		wantExec        []string
		// wantStep is the step whose error must have wantCode and contain wantRaw.
		wantStep int
		wantCode dto.ErrorCode
		wantRaw  string
	}{
		{
			name:            "a new sequence took the name",
			current:         driver.RelationIdentity{OID: 99, Kind: dto.ObjectSequence},
			wantOutcomes:    []dto.StepOutcome{dto.StepApplied, dto.StepFailed},
			wantCompletions: []dto.StepCompletion{dto.CompletionExplicit, ""},
			wantExec:        tableOnly,
			wantStep:        1,
			wantCode:        dto.ErrSchemaChanged,
			wantRaw:         "目标对象已变化：rp_seq",
		},
		{
			name:            "an object of another kind took the name",
			current:         driver.RelationIdentity{OID: 99, Kind: dto.ObjectTable},
			wantOutcomes:    []dto.StepOutcome{dto.StepApplied, dto.StepFailed},
			wantCompletions: []dto.StepCompletion{dto.CompletionExplicit, ""},
			wantExec:        tableOnly,
			wantStep:        1,
			wantCode:        dto.ErrSchemaChanged,
			wantRaw:         "目标对象已变化：rp_seq",
		},
		{
			// Step 0 is expected to remove the sequence along with its table, but a new sequence holds the name
			// already: the table DROP could take the new one along, so step 0 stops before its DROP.
			name:         "a new sequence took the name of one step 0 is expected to remove",
			current:      driver.RelationIdentity{OID: 99, Kind: dto.ObjectSequence},
			removes:      map[string][]string{"rp_t": {"rp_seq"}},
			wantOutcomes: []dto.StepOutcome{dto.StepFailed, dto.StepNotRun},
			wantStep:     0,
			wantCode:     dto.ErrSchemaChanged,
			wantRaw:      "本步预计会连带删除已选的序列 rp_seq，但原名下未找到预期对象，本步未发送 DROP",
		},
		{
			// Step 0 removed the original and committed; a new sequence took the name afterwards. The record of
			// step 0 covers only the original, so step 1 sends nothing and the new sequence is left alone.
			name:            "the name was reused after step 0 removed the original",
			current:         driver.RelationIdentity{OID: 99, Kind: dto.ObjectSequence},
			removes:         map[string][]string{"rp_t": {"rp_seq"}},
			afterStep0:      true,
			wantOutcomes:    []dto.StepOutcome{dto.StepApplied, dto.StepApplied},
			wantCompletions: []dto.StepCompletion{dto.CompletionExplicit, dto.CompletionCascaded},
			wantExec:        tableOnly,
			wantStep:        -1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var step0Sent atomic.Bool
			resolve := nameNowIs(tc.current)
			b := fake.FaultBehavior{
				DetectedType:  dto.EnginePostgres,
				DropTargets:   baseline,
				DropRemoves:   tc.removes,
				GuardIdentity: resolve,
			}
			if tc.afterStep0 {
				b.OnExecStart = func(int, driver.BoundStatement) { step0Sent.Store(true) }
				b.GuardIdentity = func(name string) (driver.RelationIdentity, bool) {
					if step0Sent.Load() {
						return resolve(name)
					}
					id, ok := baseline[name]
					return id, ok
				}
			}
			st := newCleanupTestStack(t, b, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-guard")
			rep, err := pgFakeDrop(t, st, pgConn.ID, objs, false, false)
			if err != nil {
				t.Fatalf("DropObjects failed: %v", err)
			}
			if got := reportOutcomes(rep); !slices.Equal(got, tc.wantOutcomes) {
				t.Fatalf("outcomes = %v, want %v (report %+v)", got, tc.wantOutcomes, rep)
			}
			for i, res := range rep.StepResults {
				want := dto.StepCompletion("")
				if i < len(tc.wantCompletions) {
					want = tc.wantCompletions[i]
				}
				if res.Completion != want {
					t.Fatalf("step %d completion = %q, want %q", i, res.Completion, want)
				}
			}
			if got := fakeExecutedSQL(st); !slices.Equal(got, tc.wantExec) {
				t.Fatalf("the sequence step must never send its DROP, executed %q, want %q", got, tc.wantExec)
			}
			if tc.wantStep < 0 {
				return
			}
			res := rep.StepResults[tc.wantStep]
			if res.ErrorCode != tc.wantCode || !strings.Contains(res.RawDBError, tc.wantRaw) {
				t.Fatalf("step %d: code=%q raw=%q, want code %q containing %q", tc.wantStep, res.ErrorCode, res.RawDBError, tc.wantCode, tc.wantRaw)
			}
			if !strings.Contains(res.RawDBError, "没有删除任何对象") {
				t.Fatalf("the message must say nothing was dropped: %q", res.RawDBError)
			}
		})
	}

	t.Run("continue on error keeps going after a changed target", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			DropTargets: map[string]driver.RelationIdentity{
				"rp_seq":   {OID: 32, Kind: dto.ObjectSequence},
				"free_seq": {OID: 33, Kind: dto.ObjectSequence},
			},
			GuardIdentity: func(name string) (driver.RelationIdentity, bool) {
				if name == "rp_seq" {
					return driver.RelationIdentity{OID: 99, Kind: dto.ObjectSequence}, true
				}
				return driver.RelationIdentity{OID: 33, Kind: dto.ObjectSequence}, true
			},
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-guard-continue")
		rep, err := pgFakeDrop(t, st, pgConn.ID, []dto.ObjectRef{
			{Kind: dto.ObjectSequence, Name: "rp_seq"},
			{Kind: dto.ObjectSequence, Name: "free_seq"},
		}, false, true)
		if err != nil {
			t.Fatalf("DropObjects failed: %v", err)
		}
		if got := reportOutcomes(rep); !slices.Equal(got, []dto.StepOutcome{dto.StepFailed, dto.StepApplied}) || rep.OverallStatus != "partial_applied" {
			t.Fatalf("expected [failed, applied], got %+v", rep)
		}
		if got := fakeExecutedSQL(st); !slices.Equal(got, []string{`DROP SEQUENCE "public"."free_seq" RESTRICT`}) {
			t.Fatalf("only free_seq may be dropped, executed %q", got)
		}
	})

	t.Run("an unconfirmed rollback stops even a continue-on-error batch", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			DropTargets: map[string]driver.RelationIdentity{
				"rp_seq":   {OID: 32, Kind: dto.ObjectSequence},
				"free_seq": {OID: 33, Kind: dto.ObjectSequence},
			},
			GuardIdentity: func(name string) (driver.RelationIdentity, bool) {
				return driver.RelationIdentity{OID: 99, Kind: dto.ObjectSequence}, true
			},
			GuardRollbackErr: errors.New("rollback timed out"),
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-guard-rollback")
		rep, err := pgFakeDrop(t, st, pgConn.ID, []dto.ObjectRef{
			{Kind: dto.ObjectSequence, Name: "rp_seq"},
			{Kind: dto.ObjectSequence, Name: "free_seq"},
		}, false, true)
		if err != nil {
			t.Fatalf("DropObjects failed: %v", err)
		}
		if got := reportOutcomes(rep); !slices.Equal(got, []dto.StepOutcome{dto.StepFailed, dto.StepNotRun}) {
			t.Fatalf("expected [failed, not_run], got %+v", rep)
		}
		if !strings.Contains(rep.StepResults[0].RawDBError, "ROLLBACK 失败") {
			t.Fatalf("the report must mention the failed ROLLBACK: %q", rep.StepResults[0].RawDBError)
		}
	})
}

func TestCleanup_PGTargetOfAnotherKindRejectedBeforeDispatch(t *testing.T) {
	// The matview m was replaced by a view m reading t after the selection was made.
	targets := map[string]driver.RelationIdentity{
		"t": {OID: 41, Kind: dto.ObjectTable},
		"m": {OID: 42, Kind: dto.ObjectView},
	}
	for _, tc := range []struct {
		name            string
		cascade         bool
		continueOnError bool
	}{
		{name: "stop on error"},
		{name: "continue on error with CASCADE, table first", cascade: true, continueOnError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCleanupTestStack(t, fake.FaultBehavior{
				DetectedType: dto.EnginePostgres,
				DropTargets:  targets,
				DropRemoves:  map[string][]string{"t": {"m"}},
			}, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-kind-changed")
			_, err := pgFakeDrop(t, st, pgConn.ID, []dto.ObjectRef{
				{Kind: dto.ObjectTable, Name: "t"},
				{Kind: dto.ObjectMatView, Name: "m"},
			}, tc.cascade, tc.continueOnError)
			assertAppErrorCode(t, err, dto.ErrSchemaChanged)
			if msg := err.Error(); !strings.Contains(msg, "m 现在是视图，不是所选的物化视图") || !strings.Contains(msg, "尚未执行任何删除语句") {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := fakeExecutedSQL(st); len(got) != 0 {
				t.Fatalf("nothing may be dispatched, executed %q", got)
			}
		})
	}
}

func TestCleanup_PGGuardedDropOutcomes(t *testing.T) {
	seq := []dto.ObjectRef{{Kind: dto.ObjectSequence, Name: "gs"}}
	for _, tc := range []struct {
		name        string
		behavior    fake.FaultBehavior
		wantOutcome dto.StepOutcome
		wantStatus  string
		wantInspect bool
		wantCode    dto.ErrorCode
		wantRaw     string
		// wantDropSent tells whether the DROP statement itself reached the (fake) server.
		wantDropSent bool
		// wantChanged is the step's list of targets that may now show another object.
		wantChanged []string
	}{
		{
			// The DROP ran inside the step's transaction; losing the session before COMMIT rolls it back.
			name:         "session lost after the DROP was sent",
			behavior:     fake.FaultBehavior{DropAfterWrite: true},
			wantOutcome:  dto.StepRolledBack,
			wantStatus:   "rolled_back",
			wantDropSent: true,
		},
		{
			name:         "COMMIT sent without an answer",
			behavior:     fake.FaultBehavior{GuardCommitErr: errors.New("unexpected EOF"), GuardCommitSent: true},
			wantOutcome:  dto.StepOutcomeUnknown,
			wantStatus:   "outcome_unknown",
			wantInspect:  true,
			wantDropSent: true,
		},
		{
			name:         "canceled before COMMIT was sent",
			behavior:     fake.FaultBehavior{GuardCommitErr: dto.NewAppError(dto.ErrStatementCanceled, "fake canceled", "")},
			wantOutcome:  dto.StepRolledBack,
			wantStatus:   "rolled_back",
			wantDropSent: true,
		},
		{
			name: "COMMIT rejected by the server",
			behavior: fake.FaultBehavior{
				GuardCommitErr:  &dto.AppError{Code: dto.ErrInternal, Message: "could not serialize access", SQLState: "40001"},
				GuardCommitSent: true,
			},
			wantOutcome:  dto.StepFailed,
			wantStatus:   "failed",
			wantDropSent: true,
		},
		{
			// Deferred work at COMMIT (a deferred constraint check, say) waited for a lock until the cap, and the
			// server rejected COMMIT: a definite answer, reported as a lock wait timeout with the server's text.
			name: "COMMIT rejected at the lock wait cap",
			behavior: fake.FaultBehavior{
				GuardCommitErr: &dto.AppError{
					Code: dto.ErrInternal, Message: "PostgreSQL 错误 (55P03): canceling statement due to lock timeout", SQLState: "55P03",
				},
				GuardCommitSent:   true,
				GuardLockTimedOut: true,
				GuardLockWaitCap:  time.Second,
			},
			wantOutcome:  dto.StepFailed,
			wantStatus:   "failed",
			wantCode:     dto.ErrLockTimeout,
			wantRaw:      "等待数据库锁超时 (上限 1 秒)：服务端拒绝了 COMMIT，整步已回滚，没有删除任何对象 (PostgreSQL 错误 (55P03): canceling statement due to lock timeout)",
			wantDropSent: true,
		},
		{
			// The same SQLSTATE without the driver confirming the cap ended a wait only says a lock was not had.
			name: "COMMIT rejected with 55P03 that is no confirmed timeout",
			behavior: fake.FaultBehavior{
				GuardCommitErr:  &dto.AppError{Code: dto.ErrInternal, Message: `could not obtain lock on row in relation "parent"`, SQLState: "55P03"},
				GuardCommitSent: true,
			},
			wantOutcome:  dto.StepFailed,
			wantStatus:   "failed",
			wantCode:     dto.ErrInternal,
			wantRaw:      "未能取得锁：服务端拒绝了 COMMIT，整步已回滚，没有删除任何对象",
			wantDropSent: true,
		},
		{
			// A lock wait at COMMIT that ends with the connection, not with an answer: the outcome stays unknown.
			name: "COMMIT lost while it waited",
			behavior: fake.FaultBehavior{
				GuardCommitErr: errors.New("unexpected EOF"), GuardCommitSent: true, GuardLockWaitCap: time.Second,
			},
			wantOutcome:  dto.StepOutcomeUnknown,
			wantStatus:   "outcome_unknown",
			wantInspect:  true,
			wantDropSent: true,
		},
		{
			// A definitive answer, so there is nothing to verify.
			name:         "the server answers COMMIT with ROLLBACK",
			behavior:     fake.FaultBehavior{GuardCommitRolledBack: true},
			wantOutcome:  dto.StepRolledBack,
			wantStatus:   "rolled_back",
			wantCode:     dto.ErrTxAborted,
			wantRaw:      "服务端对 COMMIT 回复了 ROLLBACK",
			wantDropSent: true,
		},
		{
			// The DROP resolved its name in another schema: the guarded sequence is still there afterwards.
			name:         "the guarded relation survives the DROP",
			behavior:     fake.FaultBehavior{GuardSurvivor: "gs"},
			wantOutcome:  dto.StepFailed,
			wantStatus:   "failed",
			wantCode:     dto.ErrSchemaChanged,
			wantRaw:      "DROP 执行后 gs 仍然存在",
			wantDropSent: true,
			wantChanged:  []string{"gs"},
		},
		{
			name:         "the schema name moved to another schema during the DROP",
			behavior:     fake.FaultBehavior{GuardSchemaMoved: true},
			wantOutcome:  dto.StepFailed,
			wantStatus:   "failed",
			wantCode:     dto.ErrSchemaChanged,
			wantRaw:      "执行期间 Schema public 被改名或替换",
			wantDropSent: true,
			wantChanged:  []string{"gs"},
		},
		{
			// The schema name moved during locking, caught before the DROP: nothing is sent.
			name:        "the schema name moved during locking before the DROP",
			behavior:    fake.FaultBehavior{GuardSchemaMovedBeforeDrop: true},
			wantOutcome: dto.StepFailed,
			wantStatus:  "failed",
			wantCode:    dto.ErrSchemaChanged,
			wantRaw:     "加锁期间 Schema public 被改名或替换，未发出 DROP 语句",
			wantChanged: []string{"gs"},
		},
		{
			// The schema was already gone at the pre-lock read: attributed as missing, not a lock error.
			name:        "the target schema no longer exists before the DROP",
			behavior:    fake.FaultBehavior{GuardSchemaMissing: true},
			wantOutcome: dto.StepFailed,
			wantStatus:  "failed",
			wantCode:    dto.ErrSchemaChanged,
			wantRaw:     "目标 Schema public 已不存在，未发出 DROP 语句",
			wantChanged: []string{"gs"},
		},
		{
			// The pre-lock schema read itself failed: no schema verdict, the original error is kept.
			name:        "the pre-lock schema read fails",
			behavior:    fake.FaultBehavior{GuardCheckErr: &dto.AppError{Code: dto.ErrInternal, Message: "permission denied for table pg_namespace", SQLState: "42501"}},
			wantOutcome: dto.StepFailed,
			wantStatus:  "failed",
			wantCode:    dto.ErrInternal,
			wantRaw:     "permission denied for table pg_namespace",
		},
		{
			// Told apart from a failed DROP: the DROP was never sent. 55P03 without the driver confirming a
			// lock timeout (a NOWAIT refusal, say) only says the lock was not available.
			name:        "the lock on the target cannot be taken",
			behavior:    fake.FaultBehavior{GuardLockErr: &dto.AppError{Code: dto.ErrInternal, Message: "could not obtain lock on relation \"gs\"", SQLState: "55P03"}},
			wantOutcome: dto.StepFailed,
			wantStatus:  "failed",
			wantCode:    dto.ErrInternal,
			wantRaw:     "未能取得锁：删除前未能锁定 gs，为避免删错对象没有发出 DROP 语句",
		},
		{
			// The lock wait cap of the step's transaction ended the wait for the target's lock.
			name: "the lock wait on the target ends at the cap",
			behavior: fake.FaultBehavior{
				GuardLockErr:      &dto.AppError{Code: dto.ErrInternal, Message: "canceling statement due to lock timeout", SQLState: "55P03"},
				GuardLockTimedOut: true,
			},
			wantOutcome: dto.StepFailed,
			wantStatus:  "failed",
			wantCode:    dto.ErrLockTimeout,
			wantRaw:     "等待数据库锁超时 (上限 5 秒)：删除前未能锁定 gs，为避免删错对象没有发出 DROP 语句 (canceling statement due to lock timeout)",
		},
		{
			// The DROP itself waited for its lock until the cap: sent, refused, and rolled back.
			name: "the DROP's lock wait ends at a shorter cap",
			behavior: fake.FaultBehavior{
				ExecErrAtStep:     map[int]error{1: &dto.AppError{Code: dto.ErrInternal, Message: "canceling statement due to lock timeout", SQLState: "55P03"}},
				GuardLockTimedOut: true,
				GuardLockWaitCap:  1500 * time.Millisecond,
			},
			wantOutcome:  dto.StepFailed,
			wantStatus:   "failed",
			wantCode:     dto.ErrLockTimeout,
			wantRaw:      "等待数据库锁超时 (上限 1500 毫秒)：DROP 语句没有执行完，整步已回滚，没有删除任何对象",
			wantDropSent: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.behavior
			b.DetectedType = dto.EnginePostgres
			st := newCleanupTestStack(t, b, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-guard-outcome")
			rep, err := pgFakeDrop(t, st, pgConn.ID, seq, false, false)
			if err != nil {
				t.Fatalf("DropObjects failed: %v", err)
			}
			res := rep.StepResults[0]
			if res.Outcome != tc.wantOutcome || rep.OverallStatus != tc.wantStatus || rep.RequireInspectDDL != tc.wantInspect {
				t.Fatalf("got outcome=%s status=%s inspect=%v, want %s %s %v (report %+v)",
					res.Outcome, rep.OverallStatus, rep.RequireInspectDDL, tc.wantOutcome, tc.wantStatus, tc.wantInspect, rep)
			}
			if tc.wantInspect && res.RecoveryFact != "verify_object_exists" {
				t.Fatalf("an unknown DROP outcome must ask to verify the object, got %q", res.RecoveryFact)
			}
			if tc.wantCode != "" && res.ErrorCode != tc.wantCode {
				t.Fatalf("error code = %q, want %q", res.ErrorCode, tc.wantCode)
			}
			if !strings.Contains(res.RawDBError, tc.wantRaw) {
				t.Fatalf("raw error %q must contain %q", res.RawDBError, tc.wantRaw)
			}
			// Only a wait the driver confirmed as ended by the cap is called a timeout.
			if timedOut := strings.Contains(res.RawDBError, "等待数据库锁超时"); timedOut != (tc.wantCode == dto.ErrLockTimeout) {
				t.Fatalf("timeout wording = %v, want %v: %q", timedOut, tc.wantCode == dto.ErrLockTimeout, res.RawDBError)
			}
			if sent := len(fakeExecutedSQL(st)) > 0; sent != tc.wantDropSent {
				t.Fatalf("DROP sent = %v, want %v", sent, tc.wantDropSent)
			}
			if !slices.Equal(res.ChangedTargets, tc.wantChanged) {
				t.Fatalf("changed targets = %q, want %q", res.ChangedTargets, tc.wantChanged)
			}
		})
	}
}

// A PostgreSQL TRUNCATE runs as the previewed single statement in a transaction of its own with a lock wait cap, so
// a failure or a lost connection before COMMIT is a definite rollback, and only a COMMIT without an answer leaves
// the outcome unknown. A wait the cap ended is reported as such, any other 55P03 only as a lock not obtained.
func TestCleanup_PGTruncateRunsInLockCappedTransaction(t *testing.T) {
	const truncateSQL = `TRUNCATE TABLE "public"."t1", "public"."t2" RESTRICT`
	lockTimeout := &dto.AppError{Code: dto.ErrInternal, Message: "canceling statement due to lock timeout", SQLState: "55P03"}
	for _, tc := range []struct {
		name        string
		behavior    fake.FaultBehavior
		wantOutcome dto.StepOutcome
		wantStatus  string
		wantInspect bool
		wantCode    dto.ErrorCode
		wantRaw     string
		wantSent    bool
	}{
		{name: "committed", wantOutcome: dto.StepApplied, wantStatus: "succeeded", wantSent: true},
		{
			name: "the statement is refused by the server",
			behavior: fake.FaultBehavior{ExecErrAtStep: map[int]error{1: &dto.AppError{
				Code: dto.ErrInternal, Message: "cannot truncate a table referenced in a foreign key constraint", SQLState: "0A000",
			}}},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrInternal,
			wantRaw: "cannot truncate a table referenced in a foreign key constraint", wantSent: true,
		},
		{
			// COMMIT was never sent, so the server rolls the TRUNCATE back with the session.
			name:        "the connection is lost after the statement was sent",
			behavior:    fake.FaultBehavior{DropAfterWrite: true},
			wantOutcome: dto.StepRolledBack, wantStatus: "rolled_back", wantSent: true,
		},
		{
			name:        "the lock wait ends at the cap",
			behavior:    fake.FaultBehavior{ExecErrAtStep: map[int]error{1: lockTimeout}, GuardLockTimedOut: true},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrLockTimeout,
			wantRaw:  "等待数据库锁超时 (上限 5 秒)：TRUNCATE 语句没有执行完，整步已回滚，没有清空任何表 (canceling statement due to lock timeout)",
			wantSent: true,
		},
		{
			name:        "the lock wait ends at a shorter session value",
			behavior:    fake.FaultBehavior{ExecErrAtStep: map[int]error{1: lockTimeout}, GuardLockTimedOut: true, GuardLockWaitCap: time.Second},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrLockTimeout,
			wantRaw: "等待数据库锁超时 (上限 1 秒)", wantSent: true,
		},
		{
			name: "the lock is not available without a confirmed timeout",
			behavior: fake.FaultBehavior{ExecErrAtStep: map[int]error{1: &dto.AppError{
				Code: dto.ErrInternal, Message: `could not obtain lock on relation "t1"`, SQLState: "55P03",
			}}},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrInternal,
			wantRaw: "未能取得锁：TRUNCATE 语句没有执行完，整步已回滚，没有清空任何表", wantSent: true,
		},
		{
			name:        "COMMIT sent without an answer",
			behavior:    fake.FaultBehavior{GuardCommitErr: errors.New("unexpected EOF"), GuardCommitSent: true},
			wantOutcome: dto.StepOutcomeUnknown, wantStatus: "outcome_unknown", wantInspect: true, wantSent: true,
		},
		{
			name:        "the server answers COMMIT with ROLLBACK",
			behavior:    fake.FaultBehavior{GuardCommitRolledBack: true},
			wantOutcome: dto.StepRolledBack, wantStatus: "rolled_back", wantCode: dto.ErrTxAborted,
			wantRaw: "服务端对 COMMIT 回复了 ROLLBACK", wantSent: true,
		},
		{
			name: "COMMIT rejected by the server",
			behavior: fake.FaultBehavior{
				GuardCommitErr:  &dto.AppError{Code: dto.ErrInternal, Message: "could not serialize access", SQLState: "40001"},
				GuardCommitSent: true,
			},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrInternal, wantSent: true,
		},
		{
			// A deferred check at COMMIT waited for a lock until the cap and the server rejected COMMIT.
			name: "COMMIT rejected at the lock wait cap",
			behavior: fake.FaultBehavior{
				GuardCommitErr: &dto.AppError{
					Code: dto.ErrInternal, Message: "PostgreSQL 错误 (55P03): canceling statement due to lock timeout", SQLState: "55P03",
				},
				GuardCommitSent: true, GuardLockTimedOut: true, GuardLockWaitCap: time.Second,
			},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrLockTimeout,
			wantRaw:  "等待数据库锁超时 (上限 1 秒)：服务端拒绝了 COMMIT，整步已回滚，没有清空任何表 (PostgreSQL 错误 (55P03)",
			wantSent: true,
		},
		{
			name: "COMMIT rejected with 55P03 that is no confirmed timeout",
			behavior: fake.FaultBehavior{
				GuardCommitErr:  &dto.AppError{Code: dto.ErrInternal, Message: `could not obtain lock on row in relation "parent"`, SQLState: "55P03"},
				GuardCommitSent: true,
			},
			wantOutcome: dto.StepFailed, wantStatus: "failed", wantCode: dto.ErrInternal,
			wantRaw: "未能取得锁：服务端拒绝了 COMMIT，整步已回滚，没有清空任何表", wantSent: true,
		},
		{
			name:        "canceled before COMMIT was sent",
			behavior:    fake.FaultBehavior{GuardCommitErr: dto.NewAppError(dto.ErrStatementCanceled, "fake canceled", "")},
			wantOutcome: dto.StepRolledBack, wantStatus: "rolled_back", wantSent: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b := tc.behavior
			b.DetectedType = dto.EnginePostgres
			st := newCleanupTestStack(t, b, withPGTypedFake)
			pgConn := savePGFakeConn(t, st, "pg-truncate-tx")
			tables := []string{"t1", "t2"}
			prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: tables,
			})
			if err != nil {
				t.Fatalf("preview truncate: %v", err)
			}
			if len(prev.Steps) != 1 || prev.Steps[0].SQL != truncateSQL {
				t.Fatalf("want the single merged TRUNCATE in the preview, got %+v", prev.Steps)
			}
			rep, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
				ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: tables, TargetSnapshot: prev.TargetSnapshot,
			})
			if err != nil {
				t.Fatalf("TruncateTables: %v", err)
			}
			res := rep.StepResults[0]
			if res.Outcome != tc.wantOutcome || rep.OverallStatus != tc.wantStatus || rep.RequireInspectDDL != tc.wantInspect {
				t.Fatalf("got outcome=%s status=%s inspect=%v, want %s %s %v (report %+v)",
					res.Outcome, rep.OverallStatus, rep.RequireInspectDDL, tc.wantOutcome, tc.wantStatus, tc.wantInspect, rep)
			}
			if tc.wantInspect != (res.RecoveryFact == "verify_table_data") {
				t.Fatalf("only an unknown TRUNCATE asks to verify the table data, got %q", res.RecoveryFact)
			}
			if tc.wantCode != "" && res.ErrorCode != tc.wantCode {
				t.Fatalf("error code = %q, want %q", res.ErrorCode, tc.wantCode)
			}
			if !strings.Contains(res.RawDBError, tc.wantRaw) {
				t.Fatalf("raw error %q must contain %q", res.RawDBError, tc.wantRaw)
			}
			if timedOut := strings.Contains(res.RawDBError, "等待数据库锁超时"); timedOut != (tc.wantCode == dto.ErrLockTimeout) {
				t.Fatalf("timeout wording = %v, want %v: %q", timedOut, tc.wantCode == dto.ErrLockTimeout, res.RawDBError)
			}
			// The business SQL is exactly the previewed statement, sent once (or empty when not dispatched).
			var wantLog []string
			if tc.wantSent {
				wantLog = []string{truncateSQL}
			}
			if got := fakeExecutedSQL(st); !slices.Equal(got, wantLog) {
				t.Fatalf("executed %q, want %q", got, wantLog)
			}
		})
	}
}

// SQLite cleanup preview, execution (TRUNCATE / DROP) and post-checks accept only empty or case-insensitive "main",
// reject any other database name verbatim without issuing cleanup SQL (leaving main intact), and explicitly qualify
// main in cleanup SQL, remaining-row checks and sqlite_sequence resets so temp objects never shadow main.
func TestSQLiteCleanup_MainOnlyAndTempShadowing(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sqlite_main_only.db")
	setup, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, s := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`,
		`INSERT INTO items (name) VALUES ('keep-1'), ('keep-2')`,
		`CREATE VIEW v_items AS SELECT id, name FROM items`,
	} {
		if _, err := setup.Exec(s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	_ = setup.Close()

	st := newCleanupTestStack(t, fake.FaultBehavior{})
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-main-only",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})
	rowCount := func(table string) int {
		t.Helper()
		d, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open check db: %v", err)
		}
		defer d.Close()
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM "main".` + `"` + table + `"`).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}

	// 1. Preview, Truncate, Drop, VerifyCleanupTargets and VerifyDropTargets reject "aux" and " main " verbatim,
	// without dispatching any SQL and leaving main.items and its rows intact.
	validPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    conn.ID,
		Database:        "MAIN",
		Tables:          []string{"items"},
		RestartIdentity: true,
	})
	if err != nil {
		t.Fatalf("MAIN preview must succeed: %v", err)
	}
	wantTruncSQL := "BEGIN IMMEDIATE;\nDELETE FROM \"main\".\"items\";\nDELETE FROM \"main\".\"sqlite_sequence\" WHERE name = ? COLLATE NOCASE;\nCOMMIT;"
	if len(validPrev.Steps) != 1 || validPrev.Steps[0].SQL != wantTruncSQL {
		t.Fatalf("SQLite truncate preview must qualify main, got %+v", validPrev.Steps)
	}

	for _, badDB := range []string{"aux", " main "} {
		if _, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: conn.ID, Database: badDB, Tables: []string{"items"},
		}); err == nil {
			t.Fatalf("PreviewCleanup TRUNCATE(%q) must fail", badDB)
		} else {
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
		}
		if _, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: badDB, Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "items"}},
		}); err == nil {
			t.Fatalf("PreviewCleanup DROP(%q) must fail", badDB)
		} else {
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
		}
		forgedSnap := validPrev.TargetSnapshot
		forgedSnap.Database = badDB
		if _, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID: conn.ID, Database: badDB, Tables: []string{"items"}, TargetSnapshot: forgedSnap,
		}); err == nil {
			t.Fatalf("TruncateTables(%q) must fail", badDB)
		} else {
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
		}
		if _, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID: conn.ID, Database: badDB, Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "items"}}, TargetSnapshot: forgedSnap,
		}); err == nil {
			t.Fatalf("DropObjects(%q) must fail", badDB)
		} else {
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
		}
		if _, err := st.schemaSvc.VerifyCleanupTargets(ctx, dto.CleanupVerifyRequest{
			ConnectionID: conn.ID, Database: badDB, Tables: []string{"items"}, TargetSnapshot: forgedSnap,
		}); err == nil {
			t.Fatalf("VerifyCleanupTargets(%q) must fail", badDB)
		} else {
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
		}
		if _, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: badDB, Targets: []string{"items"}, TargetSnapshot: forgedSnap,
		}); err == nil {
			t.Fatalf("VerifyDropTargets(%q) must fail", badDB)
		} else {
			assertAppErrorCode(t, err, dto.ErrInvalidArgument)
		}
	}
	// Also verify via simulated opener that zero cleanup SQL is sent when Database="aux".
	simOp := &sqliteSimOpener{}
	simConnSvc, simSchemaSvc := newSQLiteSimStack(t, simOp)
	simConn := saveTestConn(t, simConnSvc, dto.SaveConnectionRequest{
		Name:   "sq-sim-aux",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: filepath.Join(t.TempDir(), "sim.db")},
	})
	if _, err := simSchemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: simConn.ID, Database: "aux", Tables: []string{"items"},
	}); err == nil {
		t.Fatalf("PreviewCleanup with Database=aux must fail")
	} else {
		assertAppErrorCode(t, err, dto.ErrInvalidArgument)
	}
	if _, err := simSchemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID: simConn.ID, Database: "aux", Tables: []string{"items"},
		TargetSnapshot: dto.OperationTargetSnapshot{
			ConnectionID: simConn.ID, ConfigVersion: 1, Engine: dto.EngineSQLite,
			FilePath: simConn.Params.FilePath, Database: "aux",
		},
	}); err == nil {
		t.Fatalf("TruncateTables with aux must fail")
	} else {
		assertAppErrorCode(t, err, dto.ErrInvalidArgument)
	}
	if _, err := simSchemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: simConn.ID, Database: "aux",
		Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "items"}},
		TargetSnapshot: dto.OperationTargetSnapshot{
			ConnectionID: simConn.ID, ConfigVersion: 1, Engine: dto.EngineSQLite,
			FilePath: simConn.Params.FilePath, Database: "aux",
		},
	}); err == nil {
		t.Fatalf("DropObjects with aux must fail")
	} else {
		assertAppErrorCode(t, err, dto.ErrInvalidArgument)
	}
	if len(simOp.execLog) != 0 {
		t.Fatalf("aux request must dispatch zero SQL, got %v", simOp.execLog)
	}
	if got := rowCount("items"); got != 2 {
		t.Fatalf("main.items and its 2 rows must remain untouched after rejected aux requests, got %d", got)
	}

	// 2. Legal "MAIN" truncate + drop qualify "main" and succeed, and a shadowing TEMP object on the same
	// connection cannot hijack cleanup SQL, remaining-row checks, or sqlite_sequence resets.
	// Use a dedicated SQLite connection that pre-creates TEMP TABLE items (with a row) and TEMP VIEW v_items.
	tempShadowOp := &sqliteTempShadowOpener{base: sqlitedrv.NewOpener()}
	shadowStack := newCleanupTestStack(t, fake.FaultBehavior{}, func(*fake.Opener) driver.Opener { return tempShadowOp })
	shadowConnSvc := shadowStack.connSvc
	shadowSchemaSvc := shadowStack.schemaSvc

	shadowConn := saveTestConn(t, shadowConnSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-shadow",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})
	truncPrev, err := shadowSchemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: shadowConn.ID, Database: "MAIN", Tables: []string{"items"}, RestartIdentity: true,
	})
	if err != nil {
		t.Fatalf("shadow preview truncate: %v", err)
	}
	truncRep, err := shadowSchemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID: shadowConn.ID, Database: "MAIN", Tables: []string{"items"}, RestartIdentity: true, TargetSnapshot: truncPrev.TargetSnapshot,
	})
	if err != nil || truncRep.OverallStatus != "succeeded" {
		t.Fatalf("MAIN truncate with temp shadow must succeed, err=%v rep=%+v", err, truncRep)
	}
	if got := rowCount("items"); got != 0 {
		t.Fatalf("main.items must be cleared despite TEMP TABLE items, got %d rows", got)
	}
	// On the exact connection that held the AUTOINCREMENT TEMP TABLE items, temp.items and temp.sqlite_sequence
	// must remain untouched while main.sqlite_sequence was reset.
	if tempShadowOp.lastInspectErr != nil {
		t.Fatalf("failed to inspect temp/main sqlite_sequence on shared connection: %v", tempShadowOp.lastInspectErr)
	}
	if tempShadowOp.lastTempRows != 1 || tempShadowOp.lastTempSeq != 1 || tempShadowOp.lastMainSeqRows != 0 {
		t.Fatalf("only main.sqlite_sequence may be reset on the shared connection: tempRows=%d tempSeq=%d mainSeqRows=%d",
			tempShadowOp.lastTempRows, tempShadowOp.lastTempSeq, tempShadowOp.lastMainSeqRows)
	}

	dropPrev, err := shadowSchemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: shadowConn.ID, Database: "",
		Objects: []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_items"}, {Kind: dto.ObjectTable, Name: "items"}},
	})
	if err != nil {
		t.Fatalf("shadow preview drop: %v", err)
	}
	if dropPrev.Steps[0].SQL != `DROP VIEW "main"."v_items"` || dropPrev.Steps[1].SQL != `DROP TABLE "main"."items"` {
		t.Fatalf("SQLite drop preview must qualify main, got %+v", dropPrev.Steps)
	}
	dropRep, err := shadowSchemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: shadowConn.ID, Database: "",
		Objects:        []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v_items"}, {Kind: dto.ObjectTable, Name: "items"}},
		TargetSnapshot: dropPrev.TargetSnapshot,
	})
	if err != nil || dropRep.OverallStatus != "succeeded" {
		t.Fatalf("empty-db drop with temp shadow must succeed, err=%v rep=%+v", err, dropRep)
	}
	// Verify both main objects are gone via VerifyDropTargets.
	dvRes, err := shadowSchemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: shadowConn.ID, Database: "main", Targets: []string{"v_items", "items"}, TargetSnapshot: dropPrev.TargetSnapshot,
	})
	if err != nil || len(dvRes.Targets) != 2 ||
		dvRes.Targets[0].Status != dto.DropVerifyNotFound || dvRes.Targets[1].Status != dto.DropVerifyNotFound {
		t.Fatalf("main objects must be gone despite TEMP shadows, err=%v res=%+v", err, dvRes)
	}
}

// sqliteTempShadowOpener wraps the real SQLite opener and creates shadowing AUTOINCREMENT TEMP TABLE items
// (populating temp.sqlite_sequence) and TEMP VIEW v_items on every opened connection. On Close(), before closing
// the underlying SQLite connection, it records temp.items rows, temp.sqlite_sequence seq, and main.sqlite_sequence
// rows so tests prove only main and main.sqlite_sequence were touched on that connection.
type sqliteTempShadowOpener struct {
	base            driver.Opener
	lastTempRows    int
	lastTempSeq     int64
	lastMainSeqRows int
	lastInspectErr  error
}

func (o *sqliteTempShadowOpener) Type() dto.EngineType { return dto.EngineSQLite }

func (o *sqliteTempShadowOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	c, err := o.base.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	exec := c.(driver.QueryExecutor)
	for _, s := range []string{
		`CREATE TEMP TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`,
		`INSERT INTO temp.items (name) VALUES ('temp-shadow-row')`,
		`CREATE TEMP VIEW v_items AS SELECT 1 AS id`,
	} {
		if _, err := exec.Exec(ctx, driver.BoundStatement{SQL: s}); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return &sqliteTempShadowConn{Conn: c.(*sqlitedrv.Conn), owner: o}, nil
}

type sqliteTempShadowConn struct {
	*sqlitedrv.Conn
	owner *sqliteTempShadowOpener
}

func (c *sqliteTempShadowConn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	readSingleInt := func(q string) (int64, error) {
		rs, err := c.Conn.Query(ctx, driver.BoundStatement{SQL: q})
		if err != nil {
			return 0, fmt.Errorf("query %q: %w", q, err)
		}
		defer rs.Close()
		row, ok, err := rs.Next(nil)
		if err != nil {
			return 0, fmt.Errorf("next %q: %w", q, err)
		}
		if !ok || len(row) == 0 {
			return 0, fmt.Errorf("query %q returned no rows", q)
		}
		v, err := strconv.ParseInt(strings.TrimSpace(row[0].Text), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse %q value %q: %w", q, row[0].Text, err)
		}
		return v, nil
	}
	c.owner.lastInspectErr = nil
	if tempRows, err := readSingleInt(`SELECT COUNT(*) FROM temp.items`); err != nil {
		c.owner.lastInspectErr = err
	} else if tempSeq, err := readSingleInt(`SELECT seq FROM temp.sqlite_sequence WHERE name = 'items'`); err != nil {
		c.owner.lastInspectErr = err
	} else if mainSeqRows, err := readSingleInt(`SELECT COUNT(*) FROM "main".sqlite_sequence WHERE name = 'items'`); err != nil {
		c.owner.lastInspectErr = err
	} else {
		c.owner.lastTempRows = int(tempRows)
		c.owner.lastTempSeq = tempSeq
		c.owner.lastMainSeqRows = int(mainSeqRows)
	}
	return c.Conn.Close()
}

func TestCleanup_RejectsConcurrentCleanupOnSameDatabaseWithConflict(t *testing.T) {
	ctx := context.Background()
	stepStarted := make(chan struct{})
	releaseStep := make(chan struct{})

	st := newCleanupTestStack(t, fake.FaultBehavior{
		OnExecStart: func(step int, _ driver.BoundStatement) {
			if step == 1 {
				select {
				case <-stepStarted:
				default:
					close(stepStarted)
				}
				<-releaseStep
			}
		},
	})
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "concurrent-cleanup-gate",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "app"},
	})
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: conn.ID,
		Database:     "app",
		Tables:       []string{"t1"},
	})
	if err != nil {
		t.Fatalf("PreviewCleanup: %v", err)
	}

	type truncRes struct {
		rep dto.MigrationReport
		err error
	}
	firstDone := make(chan truncRes, 1)
	go func() {
		r, e := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID:   conn.ID,
			Database:       "app",
			Tables:         []string{"t1"},
			TargetSnapshot: prev.TargetSnapshot,
		})
		firstDone <- truncRes{rep: r, err: e}
	}()

	select {
	case <-stepStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first cleanup step to start")
	}

	// Second concurrent cleanup targeting the same (connID, database) MUST be rejected pre-dispatch!
	_, conflictErr := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "app",
		Tables:         []string{"t1"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	assertAppErrorCode(t, conflictErr, dto.ErrConcurrencyConflict)

	close(releaseStep)
	res1 := <-firstDone
	if res1.err != nil || res1.rep.OverallStatus != "succeeded" {
		t.Fatalf("expected first cleanup to succeed, got rep=%+v err=%v", res1.rep, res1.err)
	}

	// Once the first cleanup finishes and releases the scope gate, a subsequent cleanup succeeds cleanly.
	res2, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   conn.ID,
		Database:       "app",
		Tables:         []string{"t1"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil || res2.OverallStatus != "succeeded" {
		t.Fatalf("expected sequential cleanup after completion to succeed, got rep=%+v err=%v", res2, err)
	}
}

type mockOracleCleanupStepOutcome struct {
	writeSent bool
	err       error
}

type mockOracleCleanupOpener struct {
	riskMayAffect bool
	riskWarnings  []string
	riskErr       error
	stepFn        func(stepIdx int, action dto.CleanupAction, kind dto.ObjectKind, owner, name string) mockOracleCleanupStepOutcome
	rowChecks     map[string]driver.TableRowCheck
	rowCheckErrs  map[string]error
	catBatch      driver.CatalogObjectBatchResult
	pingFn        func(ctx context.Context, closeCh <-chan struct{}) error

	openCount atomic.Int64
	stepCount atomic.Int64
	execCalls atomic.Int64
}

func (o *mockOracleCleanupOpener) Type() dto.EngineType { return dto.EngineOracle }

func (o *mockOracleCleanupOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.openCount.Add(1)
	return &mockOracleCleanupConn{
		parent:   o,
		route:    cfg.Database,
		readOnly: cfg.ReadOnly,
		closeCh:  make(chan struct{}),
	}, nil
}

type mockOracleCleanupConn struct {
	parent    *mockOracleCleanupOpener
	route     string
	readOnly  bool
	closeOnce sync.Once
	closeCh   chan struct{}
}

func (c *mockOracleCleanupConn) Ping(ctx context.Context) error {
	if c.parent.pingFn != nil {
		return c.parent.pingFn(ctx, c.closeCh)
	}
	return nil
}
func (c *mockOracleCleanupConn) Close() error {
	c.closeOnce.Do(func() {
		if c.closeCh != nil {
			close(c.closeCh)
		}
	})
	return nil
}
func (c *mockOracleCleanupConn) Dialect() dto.EngineType    { return dto.EngineOracle }
func (c *mockOracleCleanupConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{
		DetectedType:  dto.EngineOracle,
		ServerVersion: "23.26.4.0.0",
		CurrentDB:     c.route,
		CurrentSchema: "SALES",
		ServerService: "freepdb1",
		ServerPDB:     "FREEPDB1",
		TransportMode: "TCP",
	}, nil
}
func (c *mockOracleCleanupConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{
		FixedDatabase:           true,
		ViewsDefinitionOnly:     true,
		RestrictedReadOnlyQuery: true,
		HasDatabases:            true,
		HasSchemas:              true,
		SupportsViews:           true,
		SupportsMatViews:        true,
		SupportsSequences:       true,
	}
}
func (c *mockOracleCleanupConn) WriteSent() bool                { return false }
func (c *mockOracleCleanupConn) WriteSentWithoutResponse() bool { return false }
func (c *mockOracleCleanupConn) ResetWireTracker()              {}
func (c *mockOracleCleanupConn) ClassifyError(err error, _ bool) *dto.AppError {
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mockOracleCleanupConn) Query(context.Context, driver.BoundStatement) (driver.RowStream, error) {
	return nil, dto.NewAppError(dto.ErrUnsupported, "mock query unused", "")
}
func (c *mockOracleCleanupConn) Exec(context.Context, driver.BoundStatement) (driver.ExecFact, error) {
	c.parent.execCalls.Add(1)
	return driver.ExecFact{}, dto.NewAppError(dto.ErrReadOnlyDenied, "Conn.Exec must remain blocked for Oracle", "")
}

func (c *mockOracleCleanupConn) InspectOracleCleanupRisks(
	_ context.Context, _, _ string, _ dto.CleanupAction, _ []dto.ObjectRef,
) (bool, []string, error) {
	return c.parent.riskMayAffect, append([]string(nil), c.parent.riskWarnings...), c.parent.riskErr
}

func (c *mockOracleCleanupConn) ExecOracleCleanupStep(
	_ context.Context, _, owner string, action dto.CleanupAction, kind dto.ObjectKind, name string,
) (bool, error) {
	if c.readOnly {
		return false, dto.NewAppError(dto.ErrReadOnlyDenied, "oracle cleanup blocked on read-only conn", "")
	}
	idx := int(c.parent.stepCount.Add(1) - 1)
	if c.parent.stepFn != nil {
		out := c.parent.stepFn(idx, action, kind, owner, name)
		return out.writeSent, out.err
	}
	return true, nil
}

func (c *mockOracleCleanupConn) CheckTableRows(_ context.Context, _, _, table string) (driver.TableRowCheck, error) {
	if err, ok := c.parent.rowCheckErrs[table]; ok {
		return driver.TableRowCheck{}, err
	}
	if chk, ok := c.parent.rowChecks[table]; ok {
		return chk, nil
	}
	return driver.TableRowCheck{Finding: driver.TableNoRows}, nil
}

func (c *mockOracleCleanupConn) CheckCatalogObjects(_ context.Context, _, _ string, _ []string) driver.CatalogObjectBatchResult {
	return c.parent.catBatch
}

func TestOracleCleanupPreviewExecutionRisksAndUnknownOutcome(t *testing.T) {
	ctx := context.Background()
	oraOp := &mockOracleCleanupOpener{
		riskMayAffect: true,
		riskWarnings: []string{
			"表 PARENT 存在启用的入向外键引用 (SALES.CHILD (FK_CHILD_PARENT))：不带 CASCADE 的 TRUNCATE TABLE 将被数据库拒绝 (ORA-02266)",
		},
	}
	st := newCleanupTestStack(t, fake.FaultBehavior{}, func(*fake.Opener) driver.Opener { return oraOp })

	roConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-ro-cleanup",
		Driver:   dto.EngineOracle,
		ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "HESPER_OWNER", DefaultDatabase: "FREEPDB1"},
		Password: "secret", UpdatePassword: true,
	})
	rwConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-rw-cleanup",
		Driver:   dto.EngineOracle,
		EnvColor: "red",
		ReadOnly: false,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "HESPER_OWNER", DefaultDatabase: "FREEPDB1"},
		Password: "secret", UpdatePassword: true,
	})

	// 1. ReadOnly=true fails closed on PreviewCleanup without opening any DB connection.
	_, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: roConn.ID, Database: "FREEPDB1", Schema: "SALES", Tables: []string{"PARENT"},
	})
	assertAppErrorCode(t, err, dto.ErrReadOnlyDenied)

	// 1b. Offline Oracle SSH connection with SaveCredential=false: PreviewCleanup MUST succeed
	// without reading secrets, dialing SSH, or opening any DB connection.
	sshOraConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-ssh-no-dial-preview",
		Driver:   dto.EngineOracle,
		ReadOnly: false,
		Params: dto.ConnectionParams{
			Host:            "127.0.0.1",
			Port:            1521,
			Username:        "HESPER_OWNER",
			DefaultDatabase: "FREEPDB1",
			SSH: &dto.SSHConfig{
				Enabled:        true,
				Host:           "192.0.2.1",
				Port:           22,
				Username:       "bastion",
				AuthMethod:     "password",
				SaveCredential: false,
			},
		},
		Password: "secret", UpdatePassword: true,
	})
	sshPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: sshOraConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Tables: []string{"PARENT"},
	})
	if err != nil {
		t.Fatalf("Oracle SSH PreviewCleanup must succeed offline without dialing SSH: %v", err)
	}
	if oraOp.openCount.Load() != 0 {
		t.Fatalf("offline Oracle PreviewCleanup must open 0 DB connections, got %d", oraOp.openCount.Load())
	}
	if len(sshPrev.Steps) != 1 || sshPrev.Steps[0].SQL != `TRUNCATE TABLE "SALES"."PARENT"` || sshPrev.MayAffectOtherTables {
		t.Fatalf("unexpected offline Oracle SSH preview: %+v", sshPrev)
	}

	// 2. Reject missing owner, CASCADE, and RESTART IDENTITY on Oracle.
	_, err = st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Tables: []string{"PARENT"},
	})
	assertAppErrorCode(t, err, dto.ErrInvalidArgument)
	_, err = st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES", Tables: []string{"PARENT"}, Cascade: true,
	})
	assertAppErrorCode(t, err, dto.ErrUnsupported)
	_, err = st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES", Tables: []string{"PARENT"}, RestartIdentity: true,
	})
	assertAppErrorCode(t, err, dto.ErrUnsupported)
	_, err = st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "PARENT"}}, Cascade: true,
	})
	assertAppErrorCode(t, err, dto.ErrUnsupported)

	// 3. Warm Track A idle meta connection (like live UI/Overview), then PreviewCleanup TRUNCATE
	// reuses that idle connection with 0 new opens and surfaces live FK risk + MayAffectOtherTables=true.
	if err := st.sessMgr.WithMetaConn(ctx, rwConn.ID, "FREEPDB1", func(driver.Conn) error { return nil }); err != nil {
		t.Fatalf("warm Track A meta pool: %v", err)
	}
	opensAfterWarm := oraOp.openCount.Load()
	truncPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Tables: []string{"PARENT"},
	})
	if err != nil {
		t.Fatalf("Oracle PreviewCleanup TRUNCATE: %v", err)
	}
	if oraOp.openCount.Load() != opensAfterWarm {
		t.Fatalf("PreviewCleanup must reuse idle meta conn without dialing: before=%d after=%d", opensAfterWarm, oraOp.openCount.Load())
	}
	if truncPrev.PlanAtomicity != dto.AtomicitySingleStmt || !truncPrev.MayAffectOtherTables || truncPrev.ConfirmTarget != "PARENT" {
		t.Fatalf("unexpected Oracle TRUNCATE preview: %+v", truncPrev)
	}
	if len(truncPrev.Steps) != 1 || truncPrev.Steps[0].SQL != `TRUNCATE TABLE "SALES"."PARENT"` {
		t.Fatalf("unexpected Oracle TRUNCATE SQL: %+v", truncPrev.Steps)
	}
	if !strings.Contains(strings.Join(truncPrev.Warnings, "\n"), "FK_CHILD_PARENT") {
		t.Fatalf("expected inbound FK warning, got %v", truncPrev.Warnings)
	}
	truncWarnText := strings.Join(truncPrev.Warnings, "\n")
	if !strings.Contains(truncWarnText, `"OWNER"."NAME"`) || !strings.Contains(truncWarnText, "其他表指向目标表的启用外键") {
		t.Fatalf("Oracle TRUNCATE warnings missing name-based DDL or cross-table FK caveats: %v", truncPrev.Warnings)
	}

	// 4. PreviewCleanup DROP across all 4 Oracle kinds -> non_atomic, exact double-quoted SQL, production confirm target.
	dropObjs := []dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "V_A"},
		{Kind: dto.ObjectMatView, Name: "MV_B"},
		{Kind: dto.ObjectTable, Name: "Mixed Name"},
		{Kind: dto.ObjectSequence, Name: "SEQ_D"},
	}
	dropPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: dropObjs,
	})
	if err != nil {
		t.Fatalf("Oracle PreviewCleanup DROP: %v", err)
	}
	if dropPrev.PlanAtomicity != dto.AtomicityNonAtomic || dropPrev.ConfirmTarget != "FREEPDB1" || len(dropPrev.Steps) != 4 {
		t.Fatalf("unexpected Oracle DROP preview: %+v", dropPrev)
	}
	wantSQL := []string{
		`DROP VIEW "SALES"."V_A"`,
		`DROP MATERIALIZED VIEW "SALES"."MV_B"`,
		`DROP TABLE "SALES"."Mixed Name"`,
		`DROP SEQUENCE "SALES"."SEQ_D"`,
	}
	for i, want := range wantSQL {
		if dropPrev.Steps[i].SQL != want {
			t.Fatalf("step %d SQL = %q, want %q", i, dropPrev.Steps[i].SQL, want)
		}
	}
	dropWarnText := strings.Join(dropPrev.Warnings, "\n")
	if !strings.Contains(dropWarnText, `"OWNER"."NAME"`) || !strings.Contains(dropWarnText, "包括已禁用的外键") {
		t.Fatalf("Oracle DROP warnings missing name-based DDL or disabled-FK caveats: %v", dropPrev.Warnings)
	}

	// 4b. Oracle identifier validation rejects embedded double-quotes and >128-byte identifiers at Preview.
	for _, badReq := range []dto.CleanupPreviewRequest{
		{Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES", Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: `T"C`}}},
		{Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: `BAD"OWNER`, Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "OK_TBL"}}},
		{Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES", Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: strings.Repeat("X", 129)}}},
		{Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES", Tables: []string{`T"C`}},
		{Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: strings.Repeat("O", 129), Tables: []string{"OK_TBL"}},
	} {
		if _, badErr := st.schemaSvc.PreviewCleanup(ctx, badReq); badErr == nil {
			t.Fatalf("PreviewCleanup should reject invalid Oracle identifier request %+v", badReq)
		} else {
			assertAppErrorCode(t, badErr, dto.ErrInvalidArgument)
		}
	}

	// 5. Production red connection requires exact confirmText.
	_, err = st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: dropObjs, TargetSnapshot: dropPrev.TargetSnapshot, ConfirmText: "WRONG",
	})
	assertAppErrorCode(t, err, dto.ErrInvalidArgument)

	// 6. Definitive Oracle ORA-02449 server rejection on step 1 -> StepFailed (NOT outcome_unknown!),
	// stops batch with ContinueOnError=false -> OverallStatus="partial_applied" and Conn.Exec never touched.
	oraOp.stepCount.Store(0)
	oraOp.stepFn = func(stepIdx int, _ dto.CleanupAction, _ dto.ObjectKind, _, _ string) mockOracleCleanupStepOutcome {
		if stepIdx == 1 {
			return mockOracleCleanupStepOutcome{
				writeSent: true,
				err:       dto.NewAppError(dto.ErrInternal, "unique/primary keys in table referenced by foreign keys", "ORA-02449"),
			}
		}
		return mockOracleCleanupStepOutcome{writeSent: true, err: nil}
	}
	repFail, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: dropObjs, TargetSnapshot: dropPrev.TargetSnapshot, ConfirmText: "FREEPDB1",
	})
	if err != nil {
		t.Fatalf("DropObjects returned transport err: %v", err)
	}
	if repFail.OverallStatus != "partial_applied" || repFail.SucceededCount != 1 || repFail.FailedCount != 1 || repFail.UnknownCount != 0 ||
		repFail.StepResults[0].Outcome != dto.StepApplied ||
		repFail.StepResults[1].Outcome != dto.StepFailed ||
		repFail.StepResults[2].Outcome != dto.StepNotRun ||
		repFail.StepResults[3].Outcome != dto.StepNotRun ||
		!repFail.MayAffectOtherTables {
		t.Fatalf("unexpected partial_applied report on definitive ORA-02449: %+v", repFail)
	}
	if oraOp.execCalls.Load() != 0 {
		t.Fatalf("Oracle cleanup must bypass Conn.Exec and use ExecOracleCleanupStep; execCalls=%d", oraOp.execCalls.Load())
	}

	// 7. Wire-write + session-lost disconnect on step 1 -> StepOutcomeUnknown + stops batch even with ContinueOnError=true!
	oraOp.stepCount.Store(0)
	oraOp.stepFn = func(stepIdx int, _ dto.CleanupAction, _ dto.ObjectKind, _, _ string) mockOracleCleanupStepOutcome {
		if stepIdx == 1 {
			return mockOracleCleanupStepOutcome{
				writeSent: true,
				err:       dto.NewAppError(dto.ErrSessionLost, "Oracle 物理会话已断开", "ORA-03113"),
			}
		}
		return mockOracleCleanupStepOutcome{writeSent: true, err: nil}
	}
	repUnk, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: dropObjs, ContinueOnError: true, TargetSnapshot: dropPrev.TargetSnapshot, ConfirmText: "FREEPDB1",
	})
	if err != nil {
		t.Fatalf("DropObjects unknown returned transport err: %v", err)
	}
	if repUnk.OverallStatus != "outcome_unknown" || !repUnk.RequireInspectDDL || repUnk.UnknownCount != 1 ||
		repUnk.StepResults[0].Outcome != dto.StepApplied ||
		repUnk.StepResults[1].Outcome != dto.StepOutcomeUnknown ||
		repUnk.StepResults[1].RecoveryFact != "verify_object_exists" ||
		repUnk.StepResults[2].Outcome != dto.StepNotRun ||
		repUnk.StepResults[3].Outcome != dto.StepNotRun {
		t.Fatalf("unexpected outcome_unknown report: %+v", repUnk)
	}

	// 7b. ORA-01013 (ErrStatementCanceled) after writeSent=true on a dispatched Oracle cleanup DDL
	// must also be treated conservatively as StepOutcomeUnknown and halt the batch even with ContinueOnError=true.
	oraOp.stepCount.Store(0)
	oraOp.stepFn = func(stepIdx int, _ dto.CleanupAction, _ dto.ObjectKind, _, _ string) mockOracleCleanupStepOutcome {
		if stepIdx == 1 {
			return mockOracleCleanupStepOutcome{
				writeSent: true,
				err:       dto.NewAppError(dto.ErrStatementCanceled, "Oracle 已确认中断当前操作", "ORA-01013"),
			}
		}
		return mockOracleCleanupStepOutcome{writeSent: true, err: nil}
	}
	repCancel, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: dropObjs, ContinueOnError: true, TargetSnapshot: dropPrev.TargetSnapshot, ConfirmText: "FREEPDB1",
	})
	if err != nil {
		t.Fatalf("DropObjects ORA-01013 returned transport err: %v", err)
	}
	if repCancel.OverallStatus != "outcome_unknown" || !repCancel.RequireInspectDDL || repCancel.UnknownCount != 1 ||
		repCancel.StepResults[0].Outcome != dto.StepApplied ||
		repCancel.StepResults[1].Outcome != dto.StepOutcomeUnknown ||
		repCancel.StepResults[2].Outcome != dto.StepNotRun ||
		repCancel.StepResults[3].Outcome != dto.StepNotRun {
		t.Fatalf("ORA-01013 after writeSent=true must classify as StepOutcomeUnknown and halt batch: %+v", repCancel)
	}

	// 7c. Unexpected Oracle internal error (ORA-00600) after writeSent=true is NOT in the definitive
	// rejection whitelist and must conservatively classify as StepOutcomeUnknown and halt the batch.
	oraOp.stepCount.Store(0)
	oraOp.stepFn = func(stepIdx int, _ dto.CleanupAction, _ dto.ObjectKind, _, _ string) mockOracleCleanupStepOutcome {
		if stepIdx == 1 {
			return mockOracleCleanupStepOutcome{
				writeSent: true,
				err:       dto.NewAppError(dto.ErrInternal, "Oracle 读取元数据失败", "ORA-00600"),
			}
		}
		return mockOracleCleanupStepOutcome{writeSent: true, err: nil}
	}
	repInternal, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: dropObjs, ContinueOnError: true, TargetSnapshot: dropPrev.TargetSnapshot, ConfirmText: "FREEPDB1",
	})
	if err != nil {
		t.Fatalf("DropObjects ORA-00600 returned transport err: %v", err)
	}
	if repInternal.OverallStatus != "outcome_unknown" || !repInternal.RequireInspectDDL || repInternal.UnknownCount != 1 ||
		repInternal.StepResults[0].Outcome != dto.StepApplied ||
		repInternal.StepResults[1].Outcome != dto.StepOutcomeUnknown ||
		repInternal.StepResults[2].Outcome != dto.StepNotRun ||
		repInternal.StepResults[3].Outcome != dto.StepNotRun {
		t.Fatalf("ORA-00600 after writeSent=true must classify as StepOutcomeUnknown and halt batch: %+v", repInternal)
	}

	// 8. TryWithIdleMetaConn skips stale expectedLifecycle AND tracks inUse before Ping so
	// DisconnectConnection immediately interrupts a stalled Ping socket.
	curEpoch := st.sessMgr.CurrentLifecycleEpoch(rwConn.ID)
	staleUsed, staleErr := st.sessMgr.TryWithIdleMetaConn(ctx, rwConn.ID, "FREEPDB1", curEpoch+99, func(driver.Conn) error {
		t.Fatal("callback must not execute on mismatched lifecycle epoch")
		return nil
	})
	if staleUsed || staleErr != nil {
		t.Fatalf("stale expectedLifecycle must skip immediately: used=%v err=%v", staleUsed, staleErr)
	}

	pingStarted := make(chan struct{})
	oraOp.pingFn = func(pCtx context.Context, closeCh <-chan struct{}) error {
		select {
		case <-pingStarted:
		default:
			close(pingStarted)
		}
		select {
		case <-closeCh:
			return net.ErrClosed
		case <-pCtx.Done():
			return pCtx.Err()
		}
	}
	tryDone := make(chan bool, 1)
	go func() {
		used, _ := st.sessMgr.TryWithIdleMetaConn(ctx, rwConn.ID, "FREEPDB1", curEpoch, func(driver.Conn) error {
			return nil
		})
		tryDone <- used
	}()
	select {
	case <-pingStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TryWithIdleMetaConn Ping to start")
	}
	st.sessMgr.CloseConnection(rwConn.ID)
	select {
	case used := <-tryDone:
		if used {
			t.Fatal("TryWithIdleMetaConn must not report borrowed when Ping was closed by CloseConnection")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CloseConnection failed to close stalled Ping socket tracked in p.inUse")
	}
}
