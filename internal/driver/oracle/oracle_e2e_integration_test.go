package oracle_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

func TestOracleRealQueryExtensionsAndCatalogE2E(t *testing.T) {
	if os.Getenv("HESPER_REQUIRE_ORACLE") != "1" && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_USER/ORACLE_PASSWORD to run Oracle real E2E")
	}
	owner := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner == "" {
		if os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
			t.Fatal("HESPER_REQUIRE_ORACLE=1 requires HESPER_ORACLE_FIXTURE_OWNER")
		}
		t.Skip("set HESPER_ORACLE_FIXTURE_OWNER to run Oracle query extension & catalog E2E")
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

	saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "Oracle Extensions E2E",
		Driver:   dto.EngineOracle,
		EnvColor: "blue",
		ReadOnly: true,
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

	connRes, err := connSvc.Connect(ctx, saved.ID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if !connRes.Capabilities.SupportsViews || !connRes.Capabilities.SupportsMatViews || !connRes.Capabilities.SupportsSequences ||
		!connRes.Capabilities.ViewsDefinitionOnly || !connRes.Capabilities.RestrictedReadOnlyQuery {
		t.Fatalf("unexpected Oracle PR #13 capabilities: %+v", connRes.Capabilities)
	}

	svc := saved.Params.DefaultDatabase

	// 1. Read-Only Materialized Views & Ordinary Views distinction in ListViews + exclusion from ListTables.
	tables, err := schemaSvc.ListTables(ctx, saved.ID, svc, owner)
	if err != nil {
		t.Fatalf("ListTables: %v", err)
	}
	hasOrderItems := slices.ContainsFunc(tables, func(tbl dto.TableSummary) bool { return tbl.Name == "ORDER_ITEMS" })
	if !hasOrderItems {
		if os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
			t.Fatalf("CI fixture missing HESPER_OWNER.ORDER_ITEMS in ListTables: %+v", tables)
		}
		t.Skip("ORDER_ITEMS fixture not provisioned in this Oracle instance")
	}
	if slices.ContainsFunc(tables, func(tbl dto.TableSummary) bool { return tbl.Name == "MV_ORDER_SUMMARY" || tbl.Name == "MV_ORDERS" }) {
		t.Fatalf("ListTables must exclude materialized view containers: %+v", tables)
	}

	views, err := schemaSvc.ListViews(ctx, saved.ID, svc, owner)
	if err != nil {
		t.Fatalf("ListViews: %v", err)
	}
	var foundOrdView, foundMatView bool
	for _, v := range views {
		if v.Name == "V_ORDERS_SHORT" && v.Kind == string(dto.ObjectView) {
			foundOrdView = true
		}
		if v.Name == "MV_ORDER_SUMMARY" && v.Kind == string(dto.ObjectMatView) {
			foundMatView = true
			if !strings.Contains(v.Comment, "Order totals summary by state") {
				t.Fatalf("expected MV comment on MV_ORDER_SUMMARY, got %+v", v)
			}
		}
		if v.Name == "MV_ORDERS" || v.Name == "SECRET_UNGRANTED_VIEW" {
			t.Fatalf("ListViews exposed ungranted object %+v", v)
		}
	}
	if !foundOrdView || !foundMatView {
		t.Fatalf("ListViews must distinguish ordinary view and matview, got %+v", views)
	}

	// 2. GetViewDefinition for Materialized View (reader fallback query_text vs owner full ddl).
	mvDef, err := schemaSvc.GetViewDefinition(ctx, saved.ID, svc, owner, "MV_ORDER_SUMMARY")
	if err != nil {
		t.Fatalf("GetViewDefinition(MV_ORDER_SUMMARY) as reader: %v", err)
	}
	if mvDef.Kind != "query_text" || !strings.Contains(strings.ToUpper(mvDef.Text), "SELECT") || !strings.Contains(strings.ToUpper(mvDef.Text), "ORDERS") {
		t.Fatalf("unexpected reader MV definition: %+v", mvDef)
	}

	if ownerUser, ownerPass := os.Getenv("ORACLE_OWNER_USER"), os.Getenv("ORACLE_OWNER_PASSWORD"); ownerUser != "" && ownerPass != "" {
		ownerSaved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:     "Oracle Owner Extensions E2E",
			Driver:   dto.EngineOracle,
			EnvColor: "blue",
			ReadOnly: true,
			Params: dto.ConnectionParams{
				Host:            os.Getenv("ORACLE_HOST"),
				Port:            port,
				Username:        ownerUser,
				DefaultDatabase: svc,
			},
			Password:       ownerPass,
			UpdatePassword: true,
		})
		if err != nil {
			t.Fatalf("SaveConnection(owner): %v", err)
		}
		ownerMVDef, err := schemaSvc.GetViewDefinition(ctx, ownerSaved.ID, svc, owner, "MV_ORDER_SUMMARY")
		if err != nil {
			t.Fatalf("GetViewDefinition(MV_ORDER_SUMMARY) as owner: %v", err)
		}
		if ownerMVDef.Kind != "ddl" || !strings.Contains(strings.ToUpper(ownerMVDef.Text), "CREATE MATERIALIZED VIEW") {
			t.Fatalf("expected full MATERIALIZED_VIEW DDL for owner, got %+v", ownerMVDef)
		}
	}

	// 3. Read-Only ListSequences (ALL_SEQUENCES metadata, never NEXTVAL, respects grants).
	seqs1, err := schemaSvc.ListSequences(ctx, saved.ID, svc, owner)
	if err != nil {
		t.Fatalf("ListSequences: %v", err)
	}
	var seqSummary *dto.ObjectSummary
	for i := range seqs1 {
		if seqs1[i].Name == "SEQ_ORDER_NO" {
			seqSummary = &seqs1[i]
		}
		if seqs1[i].Name == "SEQ_TEST" {
			t.Fatalf("ListSequences exposed ungranted sequence SEQ_TEST: %+v", seqs1)
		}
	}
	if seqSummary == nil || seqSummary.Kind != string(dto.ObjectSequence) {
		t.Fatalf("SEQ_ORDER_NO missing or wrong kind in ListSequences: %+v", seqs1)
	}
	for _, wantMeta := range []string{"min=1", "max=999999", "inc=10", "cache=20", "cycle=N", "last=100"} {
		if !strings.Contains(seqSummary.Comment, wantMeta) {
			t.Fatalf("SEQ_ORDER_NO metadata comment %q missing %q", seqSummary.Comment, wantMeta)
		}
	}
	seqs2, err := schemaSvc.ListSequences(ctx, saved.ID, svc, owner)
	if err != nil {
		t.Fatalf("second ListSequences: %v", err)
	}
	foundSeq2 := false
	for _, s := range seqs2 {
		if s.Name == "SEQ_ORDER_NO" {
			foundSeq2 = true
			if s.Comment != seqSummary.Comment {
				t.Fatalf("ListSequences mutated sequence state: before=%q after=%q", seqSummary.Comment, s.Comment)
			}
		}
	}
	if !foundSeq2 {
		t.Fatalf("SEQ_ORDER_NO missing from second ListSequences result: %+v", seqs2)
	}

	// 4. DROP on MatView and Sequence stays blocked on read-only Oracle.
	var ae *dto.AppError
	if _, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: saved.ID, Database: svc, Schema: owner,
		Objects: []dto.ObjectRef{
			{Kind: dto.ObjectMatView, Name: "MV_ORDER_SUMMARY"},
			{Kind: dto.ObjectSequence, Name: "SEQ_ORDER_NO"},
		},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("PreviewCleanup DROP matview/sequence must fail with ErrReadOnlyDenied, got %v", err)
	}

	// 5. Real JOIN + aliases (with & without AS) + arithmetic + CASE WHEN + IN/BETWEEN/LIKE/ESCAPE + OFFSET/FETCH.
	if _, err := querySvc.OpenTabSession(ctx, "oracle-ext-tab", saved.ID, svc, owner); err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	joinSQL := `
SELECT o."ORDER_ID", oi."SKU", oi."QTY" * oi."UNIT_PRICE" AS "LINE_TOTAL",
       CASE WHEN o."TOTAL" >= 200 THEN 'HIGH' ELSE 'STD' END AS "TIER"
FROM "` + owner + `"."ORDERS" AS o
INNER JOIN "` + owner + `"."ORDER_ITEMS" oi ON o."ORDER_ID" = oi."ORDER_ID"
WHERE o."STATE" IN ('OPEN', 'CLOSED')
  AND oi."SKU" LIKE 'SKU-%' ESCAPE '\'
  AND o."TOTAL" BETWEEN 50 AND 1000
ORDER BY "LINE_TOTAL" DESC, o."ORDER_ID" ASC
OFFSET 1 ROWS FETCH NEXT 3 ROWS ONLY
`
	joinResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL: joinSQL, RunMode: "all",
	})
	if err != nil || joinResp.Error != nil || len(joinResp.Statements) != 1 || joinResp.Statements[0].Error != nil {
		t.Fatalf("JOIN query failed: resp=%+v err=%v", joinResp, err)
	}
	jRows := joinResp.Statements[0].Rows
	if len(jRows) != 3 || jRows[0][0].Text != "4" || jRows[0][2].Text != "250.5" || jRows[0][3].Text != "HIGH" {
		t.Fatalf("unexpected JOIN rows: %+v", jRows)
	}

	// 6. Real chained non-recursive CTEs + column list + GROUP BY + HAVING + aggregations + exact decimal NUMBER.
	cteSQL := `
WITH order_lines (oid, state, line_amt) AS (
	SELECT o."ORDER_ID", o."STATE", oi."QTY" * oi."UNIT_PRICE"
	FROM "` + owner + `"."ORDERS" o
	INNER JOIN "` + owner + `"."ORDER_ITEMS" oi ON o."ORDER_ID" = oi."ORDER_ID"
),
state_summary AS (
	SELECT state,
	       COUNT(*) AS cnt,
	       COUNT(DISTINCT oid) AS distinct_orders,
	       SUM(line_amt) AS sum_amt,
	       AVG(line_amt) AS avg_amt,
	       MIN(line_amt) AS min_amt,
	       MAX(line_amt) AS max_amt
	FROM order_lines
	GROUP BY state
	HAVING SUM(line_amt) > 100
)
SELECT state, cnt, distinct_orders, sum_amt, min_amt, max_amt
FROM state_summary
ORDER BY sum_amt DESC
`
	cteResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL: cteSQL, RunMode: "all",
	})
	if err != nil || cteResp.Error != nil || len(cteResp.Statements) != 1 || cteResp.Statements[0].Error != nil {
		t.Fatalf("CTE/aggregation query failed: resp=%+v err=%v", cteResp, err)
	}
	cRows := cteResp.Statements[0].Rows
	if len(cRows) != 2 ||
		cRows[0][0].Text != "OPEN" || cRows[0][1].Text != "4" || cRows[0][2].Text != "4" ||
		cRows[0][3].Text != "1400.49" || cRows[0][4].Text != "50" || cRows[0][5].Text != "999.99" ||
		cRows[1][0].Text != "CLOSED" || cRows[1][3].Text != "150" {
		t.Fatalf("unexpected CTE/aggregation rows: %+v", cRows)
	}

	// 7. SELECT DISTINCT (including unaliased COUNT(*) with ORDER BY COUNT(*) and unaliased empty literal).
	distResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT DISTINCT "SKU" FROM "` + owner + `"."ORDER_ITEMS" ORDER BY "SKU" ASC`,
		RunMode: "all",
	})
	if err != nil || distResp.Error != nil || len(distResp.Statements) != 1 || distResp.Statements[0].Error != nil {
		t.Fatalf("DISTINCT query failed: resp=%+v err=%v", distResp, err)
	}
	if len(distResp.Statements[0].Rows) != 3 || distResp.Statements[0].Rows[0][0].Text != "SKU-A" {
		t.Fatalf("unexpected DISTINCT rows: %+v", distResp.Statements[0].Rows)
	}
	cntOrdResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT DISTINCT COUNT(*) FROM "` + owner + `"."ORDERS" ORDER BY COUNT(*)`,
		RunMode: "all",
	})
	if err != nil || cntOrdResp.Error != nil || len(cntOrdResp.Statements) != 1 || cntOrdResp.Statements[0].Error != nil ||
		len(cntOrdResp.Statements[0].Rows) != 1 || cntOrdResp.Statements[0].Rows[0][0].Text != "5" {
		t.Fatalf("SELECT DISTINCT COUNT(*) ORDER BY COUNT(*) failed: resp=%+v err=%v", cntOrdResp, err)
	}
	emptyLitResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT '' FROM "` + owner + `"."ORDERS" FETCH FIRST 1 ROW ONLY`,
		RunMode: "all",
	})
	if err != nil || emptyLitResp.Error != nil || len(emptyLitResp.Statements) != 1 || emptyLitResp.Statements[0].Error != nil ||
		len(emptyLitResp.Statements[0].Rows) != 1 {
		t.Fatalf("SELECT '' FROM ORDERS failed: resp=%+v err=%v", emptyLitResp, err)
	}

	// 7b. Regression suite on real Oracle DB: DATE literal on DUAL, JOIN + SELECT bind order,
	// literal-bearing GROUP BY lifting, colliding output aliases under FETCH, TIMESTAMP subtraction
	// returning INTERVAL DAY TO SECOND, and CTE named DUAL shadowing SYS.DUAL.
	dateDualResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT DATE '2026-01-15' FROM DUAL`,
		RunMode: "all",
	})
	if err != nil || dateDualResp.Error != nil || len(dateDualResp.Statements) != 1 || dateDualResp.Statements[0].Error != nil ||
		len(dateDualResp.Statements[0].Rows) != 1 || dateDualResp.Statements[0].Rows[0][0].Text != "2026-01-15 00:00:00" {
		t.Fatalf("SELECT DATE literal FROM DUAL failed: resp=%+v err=%v", dateDualResp, err)
	}

	joinBindResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL: `SELECT o."ORDER_ID" + 10 AS "SHIFTED" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."ORDER_ITEMS" i ON o."ORDER_ID" = i."ORDER_ID" + 0 WHERE o."STATE" = 'OPEN' ORDER BY o."ORDER_ID" ASC FETCH FIRST 1 ROW ONLY`,
		RunMode: "all",
	})
	if err != nil || joinBindResp.Error != nil || len(joinBindResp.Statements) != 1 || joinBindResp.Statements[0].Error != nil ||
		len(joinBindResp.Statements[0].Rows) != 1 || joinBindResp.Statements[0].Rows[0][0].Text != "11" {
		t.Fatalf("JOIN + SELECT bind ordering query failed: resp=%+v err=%v", joinBindResp, err)
	}

	groupLiftResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT "TOTAL" + 1 AS "BUCKET", COUNT(*) AS "CNT" FROM "` + owner + `"."ORDERS" GROUP BY "TOTAL" + 1 ORDER BY "BUCKET" ASC FETCH FIRST 1 ROW ONLY`,
		RunMode: "all",
	})
	if err != nil || groupLiftResp.Error != nil || len(groupLiftResp.Statements) != 1 || groupLiftResp.Statements[0].Error != nil ||
		len(groupLiftResp.Statements[0].Rows) != 1 || groupLiftResp.Statements[0].Rows[0][0].Text != "51" || groupLiftResp.Statements[0].Rows[0][1].Text != "1" {
		t.Fatalf("GROUP BY literal expression lifting failed: resp=%+v err=%v", groupLiftResp, err)
	}

	dupAliasFetchResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT o."ORDER_ID", i."ORDER_ID" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."ORDER_ITEMS" i ON o."ORDER_ID" = i."ORDER_ID" ORDER BY o."ORDER_ID" ASC FETCH FIRST 1 ROW ONLY`,
		RunMode: "all",
	})
	if err != nil || dupAliasFetchResp.Error != nil || len(dupAliasFetchResp.Statements) != 1 || dupAliasFetchResp.Statements[0].Error != nil ||
		len(dupAliasFetchResp.Statements[0].Columns) != 2 ||
		dupAliasFetchResp.Statements[0].Columns[0].Name != "ORDER_ID" ||
		dupAliasFetchResp.Statements[0].Columns[1].Name != "ORDER_ID" ||
		len(dupAliasFetchResp.Statements[0].Rows) != 1 ||
		dupAliasFetchResp.Statements[0].Rows[0][0].Text != "1" ||
		dupAliasFetchResp.Statements[0].Rows[0][1].Text != "1" {
		t.Fatalf("duplicate projected alias under FETCH failed: resp=%+v err=%v", dupAliasFetchResp, err)
	}

	tsDiffResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT "TS9_COL" - "TS0_COL" AS "DIFF" FROM "` + owner + `"."TYPE_MATRIX" WHERE "ID" = 1`,
		RunMode: "all",
	})
	if err != nil || tsDiffResp.Error != nil || len(tsDiffResp.Statements) != 1 || tsDiffResp.Statements[0].Error != nil ||
		len(tsDiffResp.Statements[0].Rows) != 1 || !strings.Contains(tsDiffResp.Statements[0].Rows[0][0].Text, "00:00:00.123456789") {
		t.Fatalf("TIMESTAMP subtraction interval projection failed: resp=%+v err=%v", tsDiffResp, err)
	}

	dualCTEResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `WITH "DUAL" (n) AS (SELECT 7 FROM SYS.DUAL) SELECT n FROM dual`,
		RunMode: "all",
	})
	if err != nil || dualCTEResp.Error != nil || len(dualCTEResp.Statements) != 1 || dualCTEResp.Statements[0].Error != nil ||
		len(dualCTEResp.Statements[0].Rows) != 1 || dualCTEResp.Statements[0].Rows[0][0].Text != "7" {
		t.Fatalf("CTE named DUAL failed: resp=%+v err=%v", dualCTEResp, err)
	}

	// SELECT DISTINCT on TIMESTAMP WITH TIME ZONE must sort chronologically (04:30 UTC in +05:30
	// before 14:00 UTC in America/New_York) rather than lexicographically on formatted text (.000000 < .123456).
	// Restrict to ID IN (1, 2) to compare the two July 1 rows without row 3's January timestamp.
	distinctTZResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
		SQL:     `SELECT DISTINCT t."TSTZ_COL" FROM "` + owner + `"."TYPE_MATRIX" t WHERE t."ID" IN (1, 2) ORDER BY t."TSTZ_COL" ASC FETCH FIRST 1 ROW ONLY`,
		RunMode: "all",
	})
	if err != nil || distinctTZResp.Error != nil || len(distinctTZResp.Statements) != 1 || distinctTZResp.Statements[0].Error != nil ||
		len(distinctTZResp.Statements[0].Rows) != 1 || distinctTZResp.Statements[0].Rows[0][0].Text != "2026-07-01 10:00:00.123456 +05:30" {
		t.Fatalf("SELECT DISTINCT chronological TSTZ ordering failed: resp=%+v err=%v", distinctTZResp, err)
	}

	// 8. Fail-closed verification on real DB: views, matviews, LOB/virtual columns in JOIN & CTE must be rejected.
	for _, badSQL := range []string{
		`SELECT o."ORDER_ID" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."V_ORDERS_SHORT" v ON o."ORDER_ID" = v."ORDER_ID"`,
		`SELECT o."ORDER_ID" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."MV_ORDER_SUMMARY" mv ON o."STATE" = mv."STATE"`,
		`WITH bad_cte AS (SELECT "ID", "DOC" FROM "` + owner + `"."WITH_LOB_AND_VIRT") SELECT "ID" FROM bad_cte`,
		`WITH bad_virt AS (SELECT "ID", "VIRT_COL" FROM "` + owner + `"."WITH_LOB_AND_VIRT") SELECT "ID" FROM bad_virt`,
		`SELECT o."ORDER_ID" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."WITH_LOB_AND_VIRT" w ON o."ORDER_ID" = w."VIRT_COL"`,
		`WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM DUAL`,
		`SELECT "` + owner + `"."SEQ_ORDER_NO".NEXTVAL FROM DUAL`,
	} {
		badResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
			SQL: badSQL, RunMode: "all",
		})
		if err != nil {
			t.Fatalf("unexpected transport error for %s: %v", badSQL, err)
		}
		var gotErr *dto.AppError
		if badResp.Error != nil {
			gotErr = badResp.Error
		} else if len(badResp.Statements) > 0 && badResp.Statements[0].Error != nil {
			gotErr = badResp.Statements[0].Error
		}
		if gotErr == nil || gotErr.Code != dto.ErrUnsupported {
			t.Fatalf("expected ErrUnsupported for %s, got resp=%+v", badSQL, badResp)
		}
	}
}
