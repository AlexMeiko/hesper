package postgres_test

import (
	"context"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/driver/postgres"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
)

func TestParseExplainJSON_Postgres16_HashJoinSeqAndIndexScan(t *testing.T) {
	raw := `[
		{
			"Plan": {
				"Node Type": "Sort",
				"Startup Cost": 45.20,
				"Total Cost": 45.58,
				"Plan Rows": 150,
				"Plan Width": 64,
				"Sort Key": ["m.val DESC"],
				"Plans": [
					{
						"Node Type": "Hash Join",
						"Join Type": "Inner",
						"Startup Cost": 12.10,
						"Total Cost": 39.75,
						"Plan Rows": 150,
						"Plan Width": 64,
						"Hash Cond": "(m.id = a.id)",
						"Plans": [
							{
								"Node Type": "Seq Scan",
								"Parent Relationship": "Outer",
								"Relation Name": "metrics",
								"Schema": "analytics",
								"Alias": "m",
								"Startup Cost": 0.00,
								"Total Cost": 16.65,
								"Plan Rows": 150,
								"Plan Width": 40,
								"Filter": "(val > '10'::numeric)"
							},
							{
								"Node Type": "Hash",
								"Parent Relationship": "Inner",
								"Startup Cost": 8.15,
								"Total Cost": 8.15,
								"Plan Rows": 3,
								"Plan Width": 24,
								"Plans": [
									{
										"Node Type": "Index Scan",
										"Scan Direction": "Forward",
										"Index Name": "accounts_pkey",
										"Relation Name": "accounts",
										"Schema": "public",
										"Alias": "a",
										"Startup Cost": 0.15,
										"Total Cost": 8.15,
										"Plan Rows": 3,
										"Plan Width": 24,
										"Index Cond": "(id > 0)"
									}
								]
							}
						]
					}
				]
			}
		}
	]`

	res, err := postgres.ParseExplainJSON("SELECT * FROM analytics.metrics m JOIN public.accounts a ON m.id = a.id ORDER BY m.val DESC", raw)
	if err != nil {
		t.Fatalf("ParseExplainJSON PG16 failed: %v", err)
	}
	if res.Engine != dto.EnginePostgres {
		t.Fatalf("expected EnginePostgres, got %s", res.Engine)
	}
	if res.Root.NodeType != "Sort" || res.Root.StartupCost == nil || *res.Root.StartupCost != 45.20 || res.Root.TotalCost == nil || *res.Root.TotalCost != 45.58 {
		t.Fatalf("unexpected root Sort node: %+v", res.Root)
	}
	if res.Root.PlanRows == nil || *res.Root.PlanRows != 150 || res.Root.PlanWidth == nil || *res.Root.PlanWidth != 64 {
		t.Fatalf("unexpected root rows/width: %+v", res.Root)
	}
	if len(res.Root.Children) != 1 || res.Root.Children[0].NodeType != "Hash Join" {
		t.Fatalf("expected Hash Join child, got %+v", res.Root.Children)
	}
	hj := res.Root.Children[0]
	if hj.JoinCondition != "(m.id = a.id)" {
		t.Fatalf("expected Hash Cond join condition, got %q", hj.JoinCondition)
	}
	if len(hj.Children) != 2 {
		t.Fatalf("expected 2 children under Hash Join, got %d", len(hj.Children))
	}
	seqScan := hj.Children[0]
	if seqScan.NodeType != "Seq Scan" || seqScan.Relation != "metrics" || seqScan.Alias != "m" || seqScan.Filter != "(val > '10'::numeric)" {
		t.Fatalf("unexpected Seq Scan node: %+v", seqScan)
	}
	if len(seqScan.Warnings) == 0 || !strings.Contains(seqScan.Warnings[0], "Seq Scan") {
		t.Fatalf("expected Seq Scan warning, got %v", seqScan.Warnings)
	}
	idxScan := hj.Children[1].Children[0]
	if idxScan.NodeType != "Index Scan" || idxScan.IndexName != "accounts_pkey" || idxScan.Filter != "(id > 0)" {
		t.Fatalf("unexpected Index Scan node: %+v", idxScan)
	}
	if len(idxScan.Warnings) != 0 {
		t.Fatalf("expected no warnings on Index Scan, got %v", idxScan.Warnings)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "metrics") || !strings.Contains(res.Warnings[0], "Seq Scan") {
		t.Fatalf("expected aggregated Seq Scan warning for metrics, got %v", res.Warnings)
	}
}

func TestPostgres16_RealExplainQueryAndSchemaSearchPath(t *testing.T) {
	requireRealPG(t)
	ctx := context.Background()
	dir := t.TempDir()

	repo, err := repository.OpenLocalDB(dir + "/app.db")
	if err != nil {
		t.Fatalf("open app.db: %v", err)
	}
	defer repo.Close()

	sec := secret.NewFileOnlyStore(dir)
	reg := driver.NewRegistry()
	reg.Register(postgres.NewOpener())
	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: dir + "/results"})
	defer resMgr.CloseAll()

	connSvc := service.NewConnectionService(repo, sec, nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	defer sessMgr.CloseAll()
	connSvc.SetSessionManager(sessMgr)
	qrySvc := service.NewQueryService(sessMgr, resMgr, repo)

	host, port := pgHostPort()
	roConn, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "pg16-ro-explain", Driver: dto.EnginePostgres, Password: "sqlm_ro_pw", UpdatePassword: true, ReadOnly: true,
		Params: dto.ConnectionParams{Host: host, Port: port, Username: "sqlm_ro", DefaultDatabase: "sqlm_demo"},
	})
	if err != nil {
		t.Fatalf("save pg ro conn: %v", err)
	}

	// 1. Unqualified table inside non-default "analytics" schema resolved via SET LOCAL search_path.
	res, err := qrySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: roConn.ID,
		Database:     "sqlm_demo",
		Schema:       "analytics",
		SQL:          "SELECT * FROM metrics WHERE val > 10 ORDER BY val DESC",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real PG16 ExplainSQL (analytics schema) failed: %v", err)
	}
	if res.Engine != dto.EnginePostgres || res.Root.ID == "" || res.RawPlan == "" {
		t.Fatalf("unexpected PG16 explain result: %+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "Seq Scan") {
		t.Fatalf("expected Seq Scan warning on metrics table scan, got warnings=%v raw=%s", res.Warnings, res.RawPlan)
	}

	// 2. Subsequent query without schema override must still see default "public" schema (no search_path leak on pooled Track A conn).
	pubRes, err := qrySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: roConn.ID,
		Database:     "sqlm_demo",
		SQL:          "SELECT id, balance FROM accounts WHERE id = 1",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real PG16 ExplainSQL (default public schema) failed: %v", err)
	}
	if pubRes.Root.TotalCost == nil {
		t.Fatalf("expected non-nil TotalCost on PG16 explain root, got %+v", pubRes.Root)
	}
}
