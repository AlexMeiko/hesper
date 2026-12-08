package oracle_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	go_ora "github.com/sijms/go-ora/v3"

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

	// Verify ChangeService & SchemaService cleanup reject read-only Oracle connections even against live PDB.
	var ae *dto.AppError
	ordersBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: saved.ID, Database: saved.Params.DefaultDatabase, Schema: owner, Table: "ORDERS",
	})
	if err != nil || ordersBrowse.TableIdentity == nil || ordersBrowse.Editability.CanWrite {
		t.Fatalf("BrowseTable(ORDERS) on read-only connection: resp=%+v err=%v", ordersBrowse, err)
	}
	if _, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: saved.ID, Database: saved.Params.DefaultDatabase, Schema: owner, Table: "ORDERS",
		TableIdentity: ordersBrowse.TableIdentity,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("PreviewGridChanges must fail with ErrReadOnlyDenied, got %v", err)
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
		connRes.Capabilities.ViewsDefinitionOnly || !connRes.Capabilities.RestrictedReadOnlyQuery {
		t.Fatalf("unexpected Oracle capabilities: %+v", connRes.Capabilities)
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

	// 8. Live read-only browsing & restricted SELECT on views and materialized views must succeed
	// while keeping Editability strictly non-writable (CanWrite=false, non_base_table).
	for _, viewTarget := range []string{"V_ORDERS_SHORT", "MV_ORDER_SUMMARY"} {
		viewBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
			ConnectionID: saved.ID, Database: svc, Schema: owner, Table: viewTarget, Page: 1, PageSize: 20,
		})
		if err != nil {
			t.Fatalf("BrowseTable(%s) failed: %v", viewTarget, err)
		}
		if len(viewBrowse.Columns) == 0 || viewBrowse.Editability.CanWrite || !slices.Contains(viewBrowse.Editability.Reasons, "non_base_table") {
			t.Fatalf("BrowseTable(%s) unexpected metadata/editability: cols=%d edit=%+v", viewTarget, len(viewBrowse.Columns), viewBrowse.Editability)
		}
	}
	for _, viewSQL := range []string{
		`SELECT o."ORDER_ID" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."V_ORDERS_SHORT" v ON o."ORDER_ID" = v."ORDER_ID"`,
		`SELECT o."ORDER_ID" FROM "` + owner + `"."ORDERS" o INNER JOIN "` + owner + `"."MV_ORDER_SUMMARY" mv ON o."STATE" = mv."STATE"`,
	} {
		vResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "oracle-ext-tab", ConnectionID: saved.ID, Database: svc, Schema: owner,
			SQL: viewSQL, RunMode: "all",
		})
		if err != nil || vResp.Error != nil || len(vResp.Statements) != 1 || vResp.Statements[0].Error != nil {
			t.Fatalf("ExecuteSQL on view/matview failed for %s: resp=%+v err=%v", viewSQL, vResp, err)
		}
	}

	// 9. Fail-closed verification on real DB: LOB/virtual columns in JOIN & CTE, WITH FUNCTION, and SEQ.NEXTVAL must be rejected.
	for _, badSQL := range []string{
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

func openOracleOwnerAdminDB(t *testing.T, host string, port int, svc, user, pass string) *sql.DB {
	t.Helper()
	u := url.URL{
		Scheme:   "oracle",
		User:     url.UserPassword(user, pass),
		Host:     net.JoinHostPort(host, strconv.Itoa(port)),
		Path:     "/" + svc,
		RawQuery: "FAST+LOGIN=FALSE&SERVER+LOCATION=UTC",
	}
	db := sql.OpenDB(go_ora.NewConnector(u.String()))
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestOracleRealWriteAndCleanupE2E(t *testing.T) {
	if os.Getenv("HESPER_REQUIRE_ORACLE") != "1" && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD to run Oracle write/cleanup E2E")
	}
	ownerUser := os.Getenv("ORACLE_OWNER_USER")
	ownerPass := os.Getenv("ORACLE_OWNER_PASSWORD")
	owner := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner == "" {
		owner = ownerUser
	}
	if ownerUser == "" || ownerPass == "" || owner == "" {
		if os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
			t.Fatal("HESPER_REQUIRE_ORACLE=1 requires ORACLE_OWNER_USER, ORACLE_OWNER_PASSWORD, and HESPER_ORACLE_FIXTURE_OWNER")
		}
		t.Skip("set ORACLE_OWNER_USER and ORACLE_OWNER_PASSWORD to run Oracle write/cleanup E2E")
	}
	host := os.Getenv("ORACLE_HOST")
	svc := os.Getenv("ORACLE_SERVICE")
	port, err := strconv.Atoi(os.Getenv("ORACLE_PORT"))
	if err != nil {
		t.Fatalf("invalid ORACLE_PORT: %v", err)
	}

	ctx := t.Context()
	adminDB := openOracleOwnerAdminDB(t, host, port, svc, ownerUser, ownerPass)

	// Isolated scratch object names so shared read-only fixtures are never modified.
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
	tblPK := "W_PK_" + sfx
	tblKeyless := "W_KL_" + sfx
	tblIdentity := "W_ID_" + sfx
	tblByDef := "W_BD_" + sfx
	tblSpecial := "W_SP_" + sfx
	tblRecreate := "W_RC_" + sfx
	tblParent := "W_PR_" + sfx
	tblChild := "W_CH_" + sfx
	tblTrunc := "W_TR_" + sfx
	viewDep := "W_VW_" + sfx
	viewZeroLen := "W_ZL_" + sfx
	mvScratch := "W_MV_" + sfx
	seqScratch := "W_SQ_" + sfx

	execAdmin := func(stmt string) {
		t.Helper()
		if _, err := adminDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("admin SQL failed (%s): %v", stmt, err)
		}
	}
	dropIgnore := func(stmt string) {
		_, _ = adminDB.ExecContext(context.Background(), stmt)
	}
	t.Cleanup(func() {
		dropIgnore(fmt.Sprintf(`DROP VIEW "%s"."%s"`, owner, viewZeroLen))
		dropIgnore(fmt.Sprintf(`DROP VIEW "%s"."%s"`, owner, viewDep))
		dropIgnore(fmt.Sprintf(`DROP MATERIALIZED VIEW "%s"."%s"`, owner, mvScratch))
		dropIgnore(fmt.Sprintf(`DROP SEQUENCE "%s"."%s"`, owner, seqScratch))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblChild))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblParent))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblTrunc))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblRecreate))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblSpecial))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblByDef))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblIdentity))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblKeyless))
		dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblPK))
	})

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(18) NOT NULL,
		"CODE" CHAR(4 CHAR) NOT NULL,
		"AMOUNT" NUMBER(20, 2) NOT NULL,
		"NOTE" VARCHAR2(100 CHAR),
		"DT" DATE,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblPK, tblPK))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" VALUES (1, 'A1', 100.25, 'initial', DATE '2026-01-10')`, owner, tblPK))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" VALUES (2, 'B2', 200.50, 'delete-me', DATE '2026-01-11')`, owner, tblPK))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"TAG" VARCHAR2(40 CHAR) NOT NULL,
		"VAL" NUMBER(10)
	)`, owner, tblKeyless))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" VALUES ('seed', 1)`, owner, tblKeyless))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(10) GENERATED ALWAYS AS IDENTITY NOT NULL,
		"LABEL" VARCHAR2(50 CHAR) NOT NULL,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblIdentity, tblIdentity))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("LABEL") VALUES ('seed-id')`, owner, tblIdentity))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(10) GENERATED BY DEFAULT AS IDENTITY NOT NULL,
		"LABEL" VARCHAR2(50 CHAR) NOT NULL,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblByDef, tblByDef))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("LABEL") VALUES ('seed-bydef')`, owner, tblByDef))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(10) GENERATED ALWAYS AS IDENTITY NOT NULL,
		"LABEL" VARCHAR2(50 CHAR) NOT NULL,
		"VIRT_LEN" NUMBER GENERATED ALWAYS AS (LENGTH("LABEL")) VIRTUAL,
		"DOC" CLOB,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblSpecial, tblSpecial))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("LABEL", "DOC") VALUES ('hello', 'lob-body')`, owner, tblSpecial))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(10) NOT NULL,
		"NAME" VARCHAR2(40 CHAR),
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblRecreate, tblRecreate))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" VALUES (1, 'orig')`, owner, tblRecreate))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(10) NOT NULL,
		"TITLE" VARCHAR2(40 CHAR) NOT NULL,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblParent, tblParent))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" VALUES (10, 'parent-10')`, owner, tblParent))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"CID" NUMBER(10) NOT NULL,
		"PID" NUMBER(10) NOT NULL,
		CONSTRAINT "PK_%s" PRIMARY KEY ("CID"),
		CONSTRAINT "FK_%s" FOREIGN KEY ("PID") REFERENCES "%s"."%s" ("ID")
	)`, owner, tblChild, tblChild, tblChild, owner, tblParent))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" VALUES (100, 10)`, owner, tblChild))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(10) GENERATED BY DEFAULT AS IDENTITY NOT NULL,
		"MSG" VARCHAR2(40 CHAR),
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblTrunc, tblTrunc))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("MSG") VALUES ('row-a')`, owner, tblTrunc))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("MSG") VALUES ('row-b')`, owner, tblTrunc))

	execAdmin(fmt.Sprintf(`CREATE VIEW "%s"."%s" AS SELECT "ID", "TITLE" FROM "%s"."%s"`, owner, viewDep, owner, tblParent))
	execAdmin(fmt.Sprintf(`CREATE VIEW "%s"."%s" AS SELECT "ID", '' AS "EMPTY_STR", '' AS "EMPTY_KEY", "TITLE" FROM "%s"."%s"`, owner, viewZeroLen, owner, tblParent))
	execAdmin(fmt.Sprintf(`CREATE MATERIALIZED VIEW "%s"."%s" AS SELECT "ID", "TITLE" FROM "%s"."%s"`, owner, mvScratch, owner, tblParent))
	execAdmin(fmt.Sprintf(`CREATE SEQUENCE "%s"."%s" START WITH 1 INCREMENT BY 1`, owner, seqScratch))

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

	rwConn, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "Oracle Owner RW E2E", Driver: dto.EngineOracle, EnvColor: "blue", ReadOnly: false,
		Params:   dto.ConnectionParams{Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc},
		Password: ownerPass, UpdatePassword: true,
	})
	if err != nil || rwConn.ReadOnly {
		t.Fatalf("SaveConnection(rw): conn=%+v err=%v", rwConn, err)
	}
	roConn, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "Oracle Owner RO E2E", Driver: dto.EngineOracle, EnvColor: "blue", ReadOnly: true,
		Params:   dto.ConnectionParams{Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc},
		Password: ownerPass, UpdatePassword: true,
	})
	if err != nil || !roConn.ReadOnly {
		t.Fatalf("SaveConnection(ro): conn=%+v err=%v", roConn, err)
	}

	// 1. ReadOnly=true stays strictly fail-closed even for HESPER_OWNER.
	roDetail, err := schemaSvc.GetTableDetail(ctx, roConn.ID, svc, owner, tblPK)
	if err != nil || roDetail.Editability.CanWrite {
		t.Fatalf("RO GetTableDetail must report CanWrite=false: detail=%+v err=%v", roDetail, err)
	}
	roBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Table: tblPK,
	})
	if err != nil || roBrowse.Editability.CanWrite || roBrowse.TableIdentity == nil {
		t.Fatalf("RO BrowseTable must report CanWrite=false with TableIdentity: resp=%+v err=%v", roBrowse, err)
	}
	var ae *dto.AppError
	if _, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Table: tblPK, TableIdentity: roBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{RowKey: "ro-ins", Values: map[string]dto.NewCellValue{
			"ID": {Mode: dto.CellInputLiteral, Text: "99"}, "CODE": {Mode: dto.CellInputLiteral, Text: "Z9"}, "AMOUNT": {Mode: dto.CellInputLiteral, Text: "1.00"},
		}}},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("RO PreviewGridChanges must fail with ErrReadOnlyDenied, got %v", err)
	}
	if _, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: roConn.ID, Database: svc, Schema: owner, Tables: []string{tblTrunc},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("RO PreviewCleanup must fail with ErrReadOnlyDenied, got %v", err)
	}

	// 2. Free-form SQL Workbench stays strictly restricted read-only even on ReadOnly=false connection.
	if _, err := querySvc.OpenTabSession(ctx, "rw-sql-tab", rwConn.ID, svc, owner); err != nil {
		t.Fatalf("OpenTabSession(rw): %v", err)
	}
	// Regression: Oracle views with CHAR(0) columns (from '' placeholders) must browse and query
	// cleanly without triggering go-ora TTC wire desynchronization.
	zlBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Table: viewZeroLen,
	})
	if err != nil {
		t.Fatalf("BrowseTable(viewZeroLen CHAR(0)) failed: %v", err)
	}
	if len(zlBrowse.Columns) != 4 || len(zlBrowse.Rows) != 1 ||
		zlBrowse.Rows[0][0].Text != "10" || zlBrowse.Rows[0][1].Kind != dto.KindNull || zlBrowse.Rows[0][2].Kind != dto.KindNull || zlBrowse.Rows[0][3].Text != "parent-10" {
		t.Fatalf("BrowseTable(viewZeroLen) unexpected result: cols=%d rows=%+v", len(zlBrowse.Columns), zlBrowse.Rows)
	}
	for _, zlSQL := range []string{
		fmt.Sprintf(`SELECT * FROM "%s"."%s"`, owner, viewZeroLen),
		fmt.Sprintf(`SELECT DISTINCT * FROM "%s"."%s"`, owner, viewZeroLen),
		fmt.Sprintf(`SELECT CASE WHEN "ID" < 0 THEN "EMPTY_STR" ELSE "TITLE" END AS "MIXED", CASE WHEN "ID" > 0 THEN "EMPTY_STR" END AS "ZERO_ONLY" FROM "%s"."%s"`, owner, viewZeroLen),
	} {
		qResp, qErr := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "rw-sql-tab", ConnectionID: rwConn.ID, Database: svc, Schema: owner, SQL: zlSQL, RunMode: "all",
		})
		if qErr != nil || qResp.Error != nil || len(qResp.Statements) != 1 || len(qResp.Statements[0].Rows) != 1 {
			t.Fatalf("ExecuteSQL(%s) failed: resp=%+v err=%v", zlSQL, qResp, qErr)
		}
		if strings.Contains(zlSQL, `"MIXED"`) {
			row := qResp.Statements[0].Rows[0]
			if row[0].Text != "parent-10" || row[1].Kind != dto.KindNull {
				t.Fatalf("ExecuteSQL(CASE mixed CHAR(0)/VARCHAR2) unexpected row: %+v", row)
			}
		}
	}
	for _, dml := range []string{
		fmt.Sprintf(`DELETE FROM "%s"."%s"`, owner, tblPK),
		fmt.Sprintf(`UPDATE "%s"."%s" SET "AMOUNT" = 0`, owner, tblPK),
		fmt.Sprintf(`DROP TABLE "%s"."%s"`, owner, tblPK),
	} {
		resp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "rw-sql-tab", ConnectionID: rwConn.ID, Database: svc, Schema: owner, SQL: dml, RunMode: "all",
		})
		if err != nil || resp.Error == nil || resp.Error.Code != dto.ErrUnsupported {
			t.Fatalf("SQL editor must reject %q even on writable Oracle profile: resp=%+v err=%v", dml, resp, err)
		}
	}

	// 3. Writable BrowseTable & GetTableDetail surface CanWrite=true, BatchTransactional=true, and 3 non-zero TableIdentity OIDs.
	pkBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK,
	})
	if err != nil || !pkBrowse.Editability.CanWrite || !pkBrowse.Editability.BatchTransactional ||
		pkBrowse.Editability.RowIdentity != dto.RowIdentityPrimaryKey ||
		pkBrowse.TableIdentity == nil || pkBrowse.TableIdentity.DatabaseOID == 0 ||
		pkBrowse.TableIdentity.SchemaOID == 0 || pkBrowse.TableIdentity.RelationOID == 0 {
		t.Fatalf("writable BrowseTable(%s) missing editability or TableIdentity: resp=%+v err=%v", tblPK, pkBrowse, err)
	}

	// 4. Transactional Grid INSERT + UPDATE (with CHAR trailing spaces & exact decimal) + DELETE -> Preview & Apply.
	prevBatch, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK, TableIdentity: pkBrowse.TableIdentity,
		Deletes: []dto.GridRowDelete{{
			RowKey:    "del-2",
			KeyValues: map[string]dto.OriginalCellValue{"ID": {Kind: dto.KindBigInt, Text: "2"}},
		}},
		Updates: []dto.GridRowUpdate{{
			RowKey:    "upd-1",
			KeyValues: map[string]dto.OriginalCellValue{"ID": {Kind: dto.KindBigInt, Text: "1"}},
			OriginalValues: map[string]dto.OriginalCellValue{
				"CODE":   {Kind: dto.KindString, Text: "A1  "},
				"AMOUNT": {Kind: dto.KindDecimal, Text: "100.25"},
				"NOTE":   {Kind: dto.KindString, Text: "initial"},
			},
			NewValues: map[string]dto.NewCellValue{
				"CODE":   {Mode: dto.CellInputLiteral, Text: "A2  "},
				"AMOUNT": {Mode: dto.CellInputLiteral, Text: "123456789012.34"},
				"NOTE":   {Mode: dto.CellInputNull},
			},
		}},
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-3",
			Values: map[string]dto.NewCellValue{
				"ID":     {Mode: dto.CellInputLiteral, Text: "3"},
				"CODE":   {Mode: dto.CellInputLiteral, Text: "C3"},
				"AMOUNT": {Mode: dto.CellInputLiteral, Text: "55.75"},
				"NOTE":   {Mode: dto.CellInputLiteral, Text: "inserted"},
				"DT":     {Mode: dto.CellInputLiteral, Text: "2026-02-20 12:30:00"},
			},
		}},
	})
	if err != nil || len(prevBatch.Steps) != 3 || !strings.Contains(prevBatch.Steps[0].SQL, ":1") {
		t.Fatalf("PreviewGridChanges batch failed: resp=%+v err=%v", prevBatch, err)
	}
	applyBatch, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: rwConn.ID, PlanID: prevBatch.PlanID,
	})
	if err != nil || applyBatch.Outcome != dto.GridApplyCommitted || applyBatch.AppliedCount != 3 {
		t.Fatalf("ApplyGridChanges batch failed: resp=%+v err=%v", applyBatch, err)
	}
	afterBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK,
	})
	if err != nil || len(afterBrowse.Rows) != 2 ||
		afterBrowse.Rows[0][0].Text != "1" || afterBrowse.Rows[0][1].Text != "A2  " || afterBrowse.Rows[0][2].Text != "123456789012.34" || afterBrowse.Rows[0][3].Kind != dto.KindNull ||
		afterBrowse.Rows[1][0].Text != "3" || afterBrowse.Rows[1][2].Text != "55.75" || afterBrowse.Rows[1][4].Text != "2026-02-20 12:30:00" {
		t.Fatalf("unexpected rows after grid commit: %+v err=%v", afterBrowse, err)
	}

	// 5. Empty string literal on Oracle VARCHAR2 rejected at Preview (must use explicit NULL mode).
	if _, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK, TableIdentity: afterBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{RowKey: "empty-str", Values: map[string]dto.NewCellValue{
			"ID": {Mode: dto.CellInputLiteral, Text: "4"}, "CODE": {Mode: dto.CellInputLiteral, Text: "D4"},
			"AMOUNT": {Mode: dto.CellInputLiteral, Text: "1.00"}, "NOTE": {Mode: dto.CellInputLiteral, Text: ""},
		}}},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("empty string on Oracle VARCHAR2 must fail Preview with ErrInvalidArgument, got %v", err)
	}

	// 6. Optimistic concurrency conflict + atomic rollback on constraint violation.
	conflictPrev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK, TableIdentity: afterBrowse.TableIdentity,
		Updates: []dto.GridRowUpdate{{
			RowKey:         "conflict-row-1",
			KeyValues:      map[string]dto.OriginalCellValue{"ID": {Kind: dto.KindBigInt, Text: "1"}},
			OriginalValues: map[string]dto.OriginalCellValue{"AMOUNT": {Kind: dto.KindDecimal, Text: "123456789012.34"}},
			NewValues:      map[string]dto.NewCellValue{"AMOUNT": {Mode: dto.CellInputLiteral, Text: "999.00"}},
		}},
	})
	if err != nil {
		t.Fatalf("PreviewGridChanges(conflict): %v", err)
	}
	// Concurrent out-of-band update before Apply.
	execAdmin(fmt.Sprintf(`UPDATE "%s"."%s" SET "AMOUNT" = 777.00 WHERE "ID" = 1`, owner, tblPK))
	conflictApply, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: rwConn.ID, PlanID: conflictPrev.PlanID,
	})
	if err != nil || conflictApply.Outcome != dto.GridApplyNotCommitted || conflictApply.ConflictRowKey != "conflict-row-1" {
		t.Fatalf("expected optimistic conflict on conflict-row-1: resp=%+v err=%v", conflictApply, err)
	}

	// Atomic rollback on duplicate PK in second insert.
	rbPrev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK, TableIdentity: afterBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{
			{RowKey: "ok-ins", Values: map[string]dto.NewCellValue{
				"ID": {Mode: dto.CellInputLiteral, Text: "50"}, "CODE": {Mode: dto.CellInputLiteral, Text: "E5"}, "AMOUNT": {Mode: dto.CellInputLiteral, Text: "10.00"},
			}},
			{RowKey: "dup-ins", Values: map[string]dto.NewCellValue{
				"ID": {Mode: dto.CellInputLiteral, Text: "1"}, "CODE": {Mode: dto.CellInputLiteral, Text: "F6"}, "AMOUNT": {Mode: dto.CellInputLiteral, Text: "20.00"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("PreviewGridChanges(rollback): %v", err)
	}
	rbApply, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: rwConn.ID, PlanID: rbPrev.PlanID,
	})
	if err != nil || rbApply.Outcome != dto.GridApplyNotCommitted {
		t.Fatalf("expected atomic rollback on duplicate PK: resp=%+v err=%v", rbApply, err)
	}
	var cnt50 int
	if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"."%s" WHERE "ID" = 50`, owner, tblPK)).Scan(&cnt50); err != nil || cnt50 != 0 {
		t.Fatalf("rolled-back row ID=50 must not exist: cnt=%d err=%v", cnt50, err)
	}

	// 7. Concurrent DDL lock blocking (ORA-00054 before DML).
	lockTx, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin lockTx: %v", err)
	}
	if _, err := lockTx.ExecContext(ctx, fmt.Sprintf(`LOCK TABLE "%s"."%s" IN EXCLUSIVE MODE`, owner, tblPK)); err != nil {
		_ = lockTx.Rollback()
		t.Fatalf("acquire exclusive lock: %v", err)
	}
	lockPrev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblPK, TableIdentity: afterBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{RowKey: "lock-ins", Values: map[string]dto.NewCellValue{
			"ID": {Mode: dto.CellInputLiteral, Text: "60"}, "CODE": {Mode: dto.CellInputLiteral, Text: "L6"}, "AMOUNT": {Mode: dto.CellInputLiteral, Text: "1.00"},
		}}},
	})
	if err != nil {
		_ = lockTx.Rollback()
		t.Fatalf("PreviewGridChanges(lock): %v", err)
	}
	lockApply, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: rwConn.ID, PlanID: lockPrev.PlanID,
	})
	_ = lockTx.Rollback()
	if err != nil || lockApply.Outcome != dto.GridApplyNotCommitted || lockApply.Error == nil || lockApply.Error.Code != dto.ErrConcurrencyConflict {
		t.Fatalf("expected ErrConcurrencyConflict under exclusive table lock: resp=%+v err=%v", lockApply, err)
	}

	// 8. Keyless table INSERT-only & special column editability (GENERATED ALWAYS, VIRTUAL, CLOB).
	klBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblKeyless,
	})
	if err != nil || !klBrowse.Editability.CanWrite || klBrowse.Editability.RowIdentity != dto.RowIdentityNone {
		t.Fatalf("keyless table should allow INSERT-only: %+v err=%v", klBrowse, err)
	}
	klPrev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblKeyless, TableIdentity: klBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{RowKey: "kl-1", Values: map[string]dto.NewCellValue{
			"TAG": {Mode: dto.CellInputLiteral, Text: "added"}, "VAL": {Mode: dto.CellInputLiteral, Text: "42"},
		}}},
	})
	if err != nil {
		t.Fatalf("keyless INSERT preview failed: %v", err)
	}
	klApply, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: klPrev.PlanID})
	if err != nil || klApply.Outcome != dto.GridApplyCommitted {
		t.Fatalf("keyless INSERT apply failed: resp=%+v err=%v", klApply, err)
	}

	specDetail, err := schemaSvc.GetTableDetail(ctx, rwConn.ID, svc, owner, tblSpecial)
	if err != nil || !specDetail.Editability.CanWrite {
		t.Fatalf("GetTableDetail(%s): detail=%+v err=%v", tblSpecial, specDetail, err)
	}
	specCol := make(map[string]dto.ColumnDetail, len(specDetail.Columns))
	for _, c := range specDetail.Columns {
		specCol[c.Name] = c
	}
	if specCol["ID"].Insertable || specCol["ID"].Updatable || specCol["ID"].IdentityKind != "always" ||
		specCol["VIRT_LEN"].Insertable || specCol["VIRT_LEN"].Updatable ||
		specCol["DOC"].Insertable || specCol["DOC"].Updatable ||
		!specCol["LABEL"].Insertable || !specCol["LABEL"].Updatable {
		t.Fatalf("unexpected special column editability flags: %+v", specCol)
	}

	byDefDetail, err := schemaSvc.GetTableDetail(ctx, rwConn.ID, svc, owner, tblByDef)
	if err != nil || !byDefDetail.Editability.CanWrite {
		t.Fatalf("GetTableDetail(%s): detail=%+v err=%v", tblByDef, byDefDetail, err)
	}
	byDefCol := make(map[string]dto.ColumnDetail, len(byDefDetail.Columns))
	for _, c := range byDefDetail.Columns {
		byDefCol[c.Name] = c
	}
	if !byDefCol["ID"].Insertable || !byDefCol["ID"].Updatable || byDefCol["ID"].IdentityKind != "by_default" ||
		!byDefCol["LABEL"].Insertable || !byDefCol["LABEL"].Updatable {
		t.Fatalf("unexpected BY DEFAULT identity editability flags: %+v", byDefCol)
	}

	// INSERT into GENERATED ALWAYS and GENERATED BY DEFAULT identity tables omitting the identity column.
	for _, idTbl := range []string{tblIdentity, tblByDef} {
		idBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
			ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: idTbl,
		})
		if err != nil || !idBrowse.Editability.CanWrite {
			t.Fatalf("BrowseTable(%s): resp=%+v err=%v", idTbl, idBrowse, err)
		}
		idPrev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
			ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: idTbl, TableIdentity: idBrowse.TableIdentity,
			Inserts: []dto.GridRowInsert{{RowKey: "id-ins-" + idTbl, Values: map[string]dto.NewCellValue{
				"LABEL": {Mode: dto.CellInputLiteral, Text: "from-grid"},
			}}},
		})
		if err != nil {
			t.Fatalf("PreviewGridChanges(%s): %v", idTbl, err)
		}
		idApply, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: idPrev.PlanID})
		if err != nil || idApply.Outcome != dto.GridApplyCommitted {
			t.Fatalf("ApplyGridChanges(%s): resp=%+v err=%v", idTbl, idApply, err)
		}
	}

	// 9. Same-name same-structure table recreation invalidates preview plan (OBJECT_ID mismatch).
	rcBrowse, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblRecreate,
	})
	if err != nil {
		t.Fatalf("BrowseTable(%s): %v", tblRecreate, err)
	}
	rcPrev, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: tblRecreate, TableIdentity: rcBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{RowKey: "rc-2", Values: map[string]dto.NewCellValue{
			"ID": {Mode: dto.CellInputLiteral, Text: "2"}, "NAME": {Mode: dto.CellInputLiteral, Text: "after-recreate"},
		}}},
	})
	if err != nil {
		t.Fatalf("PreviewGridChanges(%s): %v", tblRecreate, err)
	}
	execAdmin(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblRecreate))
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" ("ID" NUMBER(10) NOT NULL, "NAME" VARCHAR2(40 CHAR), CONSTRAINT "PK_%s" PRIMARY KEY ("ID"))`, owner, tblRecreate, tblRecreate))
	rcApply, err := changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rwConn.ID, PlanID: rcPrev.PlanID})
	if err != nil || rcApply.Outcome != dto.GridApplyNotCommitted || rcApply.Error == nil || rcApply.Error.Code != dto.ErrSchemaChanged {
		t.Fatalf("recreated same-name table must fail with ErrSchemaChanged: resp=%+v err=%v", rcApply, err)
	}

	// 10. Oracle Object Cleanup: Preview risks (FK + dependent invalidation), TRUNCATE, partial DROP, full DROP, & Verification!
	parentTruncPrev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: svc, Schema: owner, Tables: []string{tblParent},
	})
	if err != nil || !parentTruncPrev.MayAffectOtherTables || parentTruncPrev.PlanAtomicity != dto.AtomicitySingleStmt ||
		!strings.Contains(strings.Join(parentTruncPrev.Warnings, "\n"), tblChild) {
		t.Fatalf("PreviewCleanup(parent TRUNCATE) must report inbound FK MayAffectOtherTables: prev=%+v err=%v", parentTruncPrev, err)
	}
	parentDropPrev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: svc, Schema: owner,
		Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: tblParent}},
	})
	if err != nil || !parentDropPrev.MayAffectOtherTables ||
		!strings.Contains(strings.Join(parentDropPrev.Warnings, "\n"), viewDep) {
		t.Fatalf("PreviewCleanup(parent DROP) must surface dependent view invalidation & inbound FK: prev=%+v err=%v", parentDropPrev, err)
	}

	// TRUNCATE on FK-referenced parent fails cleanly as StepFailed (ORA-02266, NOT outcome_unknown!).
	parentTruncRep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Tables: []string{tblParent}, TargetSnapshot: parentTruncPrev.TargetSnapshot,
	})
	if err != nil || parentTruncRep.OverallStatus != "failed" || parentTruncRep.UnknownCount != 0 ||
		parentTruncRep.StepResults[0].Outcome != dto.StepFailed || !strings.Contains(parentTruncRep.StepResults[0].RawDBError, "ORA-02266") {
		t.Fatalf("FK-blocked TRUNCATE must fail cleanly as StepFailed(ORA-02266): rep=%+v err=%v", parentTruncRep, err)
	}

	// TRUNCATE on scratch table succeeds (single_stmt) + VerifyCleanupTargets confirms VerifyNoVisibleRows vs VerifyHasVisibleRows vs VerifyKindChanged.
	truncPrev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: svc, Schema: owner, Tables: []string{tblTrunc},
	})
	if err != nil || truncPrev.PlanAtomicity != dto.AtomicitySingleStmt {
		t.Fatalf("PreviewCleanup(%s): prev=%+v err=%v", tblTrunc, truncPrev, err)
	}
	truncRep, err := schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Tables: []string{tblTrunc}, TargetSnapshot: truncPrev.TargetSnapshot,
	})
	if err != nil || truncRep.OverallStatus != "succeeded" || truncRep.SucceededCount != 1 {
		t.Fatalf("TruncateTables(%s) failed: rep=%+v err=%v", tblTrunc, truncRep, err)
	}
	verifyRows, err := schemaSvc.VerifyCleanupTargets(ctx, dto.CleanupVerifyRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner,
		Tables:         []string{tblTrunc, tblParent, viewDep, mvScratch},
		TargetSnapshot: truncPrev.TargetSnapshot,
	})
	if err != nil || len(verifyRows.Targets) != 4 ||
		verifyRows.Targets[0].Status != dto.VerifyNoVisibleRows ||
		verifyRows.Targets[1].Status != dto.VerifyHasVisibleRows ||
		verifyRows.Targets[2].Status != dto.VerifyKindChanged || verifyRows.Targets[2].ActualKind != dto.ObjectView ||
		verifyRows.Targets[3].Status != dto.VerifyKindChanged || verifyRows.Targets[3].ActualKind != dto.ObjectMatView {
		t.Fatalf("unexpected real Oracle VerifyCleanupTargets result: res=%+v err=%v", verifyRows, err)
	}

	// Multi-target DROP stop-on-error (non_atomic): viewDep succeeds, tblParent fails (ORA-02449), seqScratch is not_run.
	partialObjs := []dto.ObjectRef{
		{Kind: dto.ObjectView, Name: viewDep},
		{Kind: dto.ObjectTable, Name: tblParent},
		{Kind: dto.ObjectSequence, Name: seqScratch},
	}
	partialPrev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: svc, Schema: owner, Objects: partialObjs,
	})
	if err != nil || partialPrev.PlanAtomicity != dto.AtomicityNonAtomic {
		t.Fatalf("PreviewCleanup(partial drop): prev=%+v err=%v", partialPrev, err)
	}
	partialRep, err := schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Objects: partialObjs, TargetSnapshot: partialPrev.TargetSnapshot,
	})
	if err != nil || partialRep.OverallStatus != "partial_applied" ||
		partialRep.StepResults[0].Outcome != dto.StepApplied ||
		partialRep.StepResults[1].Outcome != dto.StepFailed ||
		partialRep.StepResults[2].Outcome != dto.StepNotRun {
		t.Fatalf("unexpected multi-target Oracle DROP partial_applied report: rep=%+v err=%v", partialRep, err)
	}

	// Drop remaining scratch objects (child -> parent -> matview -> sequence) and verify with VerifyDropTargets.
	cleanObjs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: tblChild},
		{Kind: dto.ObjectTable, Name: tblParent},
		{Kind: dto.ObjectMatView, Name: mvScratch},
		{Kind: dto.ObjectSequence, Name: seqScratch},
	}
	cleanPrev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: rwConn.ID, Database: svc, Schema: owner, Objects: cleanObjs,
	})
	if err != nil {
		t.Fatalf("PreviewCleanup(clean drop): %v", err)
	}
	cleanRep, err := schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Objects: cleanObjs, TargetSnapshot: cleanPrev.TargetSnapshot,
	})
	if err != nil || cleanRep.OverallStatus != "succeeded" || cleanRep.SucceededCount != 4 {
		t.Fatalf("DropObjects(cleanObjs) failed: rep=%+v err=%v", cleanRep, err)
	}
	verifyDrops, err := schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner,
		Targets:        []string{tblChild, tblParent, mvScratch, seqScratch, "ORDERS", "MV_ORDER_SUMMARY", "SEQ_ORDER_NO"},
		TargetSnapshot: cleanPrev.TargetSnapshot,
	})
	if err != nil || len(verifyDrops.Targets) != 7 ||
		verifyDrops.Targets[0].Status != dto.DropVerifyNotFound ||
		verifyDrops.Targets[1].Status != dto.DropVerifyNotFound ||
		verifyDrops.Targets[2].Status != dto.DropVerifyNotFound ||
		verifyDrops.Targets[3].Status != dto.DropVerifyNotFound ||
		verifyDrops.Targets[4].Status != dto.DropVerifyVisible || verifyDrops.Targets[4].ActualKind != dto.ObjectTable ||
		verifyDrops.Targets[5].Status != dto.DropVerifyVisible || verifyDrops.Targets[5].ActualKind != dto.ObjectMatView ||
		verifyDrops.Targets[6].Status != dto.DropVerifyVisible || verifyDrops.Targets[6].ActualKind != dto.ObjectSequence {
		t.Fatalf("unexpected real Oracle VerifyDropTargets result: res=%+v err=%v", verifyDrops, err)
	}
}
