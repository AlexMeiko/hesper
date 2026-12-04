package oracle_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"hesper/internal/changeset"
	"hesper/internal/driver"
	"hesper/internal/driver/oracle"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
)

func TestOracleRealServiceAndSessionE2E(t *testing.T) {
	if os.Getenv("HESPER_REQUIRE_ORACLE") != "1" && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_USER/ORACLE_PASSWORD to run Oracle real E2E")
	}
	owner := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	owner2 := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER2")
	if owner == "" || owner2 == "" {
		if os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
			t.Fatal("HESPER_REQUIRE_ORACLE=1 requires HESPER_ORACLE_FIXTURE_OWNER and HESPER_ORACLE_FIXTURE_OWNER2")
		}
		t.Skip("set HESPER_ORACLE_FIXTURE_OWNER and HESPER_ORACLE_FIXTURE_OWNER2 to run Oracle Service E2E")
	}
	port, err := strconv.Atoi(os.Getenv("ORACLE_PORT"))
	if err != nil {
		t.Fatalf("invalid ORACLE_PORT: %v", err)
	}

	ctx := t.Context()
	tmp := t.TempDir()
	repo, err := repository.OpenLocalDB(filepath.Join(tmp, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	reg := driver.NewRegistry()
	reg.Register(oracle.NewOpener())

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmp, "spool")})
	t.Cleanup(resMgr.CloseAll)

	connSvc := service.NewConnectionService(repo, secret.NewFileOnlyStore(tmp), nil, resMgr)
	mgr := session.NewManager(reg, connSvc.ResolveConfig)
	t.Cleanup(mgr.CloseAll)
	connSvc.SetSessionManager(mgr)

	querySvc := service.NewQueryService(mgr, resMgr, repo)
	schemaSvc := service.NewSchemaService(mgr)
	schemaSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	changeSvc := service.NewChangeService(mgr, repo, changeset.NewPlanStore(changeset.PlanStoreOptions{}))

	saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "Oracle Real E2E",
		Driver:   dto.EngineOracle,
		EnvColor: "red",
		ReadOnly: false, // Forced true by Oracle policy
		Params: dto.ConnectionParams{
			Host:            os.Getenv("ORACLE_HOST"),
			Port:            port,
			Username:        os.Getenv("ORACLE_USER"),
			DefaultDatabase: os.Getenv("ORACLE_SERVICE"),
		},
		Password:       os.Getenv("ORACLE_PASSWORD"),
		UpdatePassword: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}

	// Open two independent query tabs.
	t1, err := querySvc.OpenTabSession(ctx, "oracle-tab-1", saved.ID, saved.Params.DefaultDatabase, owner)
	if err != nil || !t1.ReadOnly || t1.CurrentSchema != owner {
		t.Fatalf("OpenTabSession tab-1: info=%+v err=%v", t1, err)
	}
	t2, err := querySvc.OpenTabSession(ctx, "oracle-tab-2", saved.ID, saved.Params.DefaultDatabase, owner2)
	if err != nil || t2.CurrentSchema != owner2 || t2.ServerConnID == t1.ServerConnID {
		t.Fatalf("OpenTabSession tab-2 must be independent session: t1=%+v t2=%+v err=%v", t1, t2, err)
	}

	// Execute-Once snapshot pagination on tab-1 (pageSize=2 across 5 ORDERS rows).
	resp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "oracle-tab-1",
		ConnectionID: saved.ID,
		Database:     saved.Params.DefaultDatabase,
		Schema:       owner,
		SQL:          `SELECT "ORDER_ID", "TOTAL" FROM "ORDERS" ORDER BY "ORDER_ID" ASC`,
		RunMode:      "all",
		PageSize:     2,
	})
	if err != nil || resp.Error != nil || len(resp.Statements) != 1 || !resp.Statements[0].IsResultSet {
		t.Fatalf("ExecuteSQL page 1: resp=%+v err=%v", resp, err)
	}
	st := resp.Statements[0]
	if len(st.Rows) != 2 || !st.HasMorePages || st.TotalBuffered != 5 {
		t.Fatalf("unexpected Execute-Once snapshot page 1: rows=%d hasMore=%v total=%d", len(st.Rows), st.HasMorePages, st.TotalBuffered)
	}
	page2, err := querySvc.FetchResultPage(dto.FetchResultPageRequest{ResultID: st.ResultID, Page: 2, PageSize: 2})
	if err != nil || len(page2.Rows) != 2 || page2.Rows[0][0].Text != "3" {
		t.Fatalf("FetchResultPage page 2: page=%+v err=%v", page2, err)
	}

	// SwitchTabSchema on tab-1 to owner2 and query CROSS_ITEMS unqualified!
	sw, err := querySvc.SwitchTabSchema(ctx, "oracle-tab-1", owner2)
	if err != nil || sw.CurrentSchema != owner2 {
		t.Fatalf("SwitchTabSchema: info=%+v err=%v", sw, err)
	}
	crossResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "oracle-tab-1",
		ConnectionID: saved.ID,
		Database:     saved.Params.DefaultDatabase,
		Schema:       owner2,
		SQL:          `SELECT "ITEM_ID", "NAME" FROM "CROSS_ITEMS" ORDER BY "ITEM_ID"`,
		RunMode:      "all",
	})
	if err != nil || crossResp.Error != nil || len(crossResp.Statements) != 1 || len(crossResp.Statements[0].Rows) == 0 {
		t.Fatalf("cross-owner query after SwitchTabSchema failed: resp=%+v err=%v", crossResp, err)
	}

	// ForceAbortSession tears down tab-1 cleanly without disturbing sibling tab-2 or Track A metadata!
	aborted := querySvc.ForceAbortSession("oracle-tab-1")
	if aborted.SessionState != dto.SessionLost || aborted.SessionEpoch <= sw.SessionEpoch {
		t.Fatalf("ForceAbortSession state: %+v", aborted)
	}
	sibResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "oracle-tab-2",
		ConnectionID: saved.ID,
		Database:     saved.Params.DefaultDatabase,
		Schema:       owner2,
		SQL:          `SELECT 1 FROM DUAL`,
		RunMode:      "all",
	})
	if err != nil || sibResp.Error != nil || len(sibResp.Statements) != 1 || sibResp.Statements[0].Rows[0][0].Text != "1" {
		t.Fatalf("sibling tab-2 failed after tab-1 ForceAbort: resp=%+v err=%v", sibResp, err)
	}
	if tbls, err := schemaSvc.ListTables(ctx, saved.ID, saved.Params.DefaultDatabase, owner); err != nil || len(tbls) == 0 {
		t.Fatalf("Track A metadata pool failed after tab-1 ForceAbort: tbls=%d err=%v", len(tbls), err)
	}

	// Verify ChangeService & SchemaService cleanup reject Oracle even against live PDB.
	var ae *dto.AppError
	if _, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: saved.ID, Database: saved.Params.DefaultDatabase, Schema: owner, Table: "ORDERS",
	}); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
		t.Fatalf("PreviewGridChanges must fail with ErrUnsupported, got %v", err)
	}
	if _, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: saved.ID, Database: saved.Params.DefaultDatabase, Schema: owner,
		Tables: []string{"ORDERS"},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("PreviewCleanup must fail with ErrReadOnlyDenied, got %v", err)
	}
}
