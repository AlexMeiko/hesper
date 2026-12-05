package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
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

func TestPostgres16_RealExplainPreservesInheritedSearchPath(t *testing.T) {
	requireRealPG(t)
	ctx := context.Background()
	host, port := pgHostPort()

	var randBuf [4]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		t.Fatalf("rand suffix: %v", err)
	}
	suf := hex.EncodeToString(randBuf[:])
	expA := "exp_a_" + suf
	expB := "exp_b_" + suf
	expC := "exp_c_" + suf
	idxName := "idx_exp_b_events_code_" + suf

	adminCfg := driver.ResolvedConfig{
		ConnectionID: "pg16-searchpath-explain",
		Engine:       dto.EnginePostgres,
		Host:         host,
		Port:         port,
		Username:     "postgres",
		Password:     "sqlm_pg_pw",
		Database:     "sqlm_demo",
		TLS:          dto.TLSConfig{Mode: "disable"},
	}
	rawConn, err := postgres.NewOpener().Open(ctx, adminCfg)
	if err != nil {
		t.Fatalf("open real PG16 conn: %v", err)
	}
	// Register rawConn.Close() FIRST so LIFO cleanup drops schemas before closing the connection.
	t.Cleanup(func() {
		if err := rawConn.Close(); err != nil {
			t.Errorf("close raw PG16 conn: %v", err)
		}
	})

	execConn := rawConn.(driver.QueryExecutor)
	explainer := rawConn.(driver.QueryExplainer)
	spExplainer := rawConn.(driver.SearchPathQueryExplainer)

	// Register SQL fixture cleanup BEFORE creating any disposable schema/table.
	t.Cleanup(func() {
		cleanCtx := context.Background()
		cleanupSQLs := []string{
			"RESET search_path",
			fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", postgres.QuoteIdent(expA)),
			fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", postgres.QuoteIdent(expB)),
			fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", postgres.QuoteIdent(expC)),
		}
		for _, s := range cleanupSQLs {
			if _, err := execConn.Exec(cleanCtx, driver.BoundStatement{SQL: s}); err != nil {
				t.Errorf("cleanup SQL %q failed: %v", s, err)
			}
		}
	})

	// Provision three isolated disposable schemas: expA (shadows pg_class to test pg_catalog ordering),
	// expB (indexed events), expC (unindexed events).
	setupSQLs := []string{
		fmt.Sprintf("CREATE SCHEMA %s", postgres.QuoteIdent(expA)),
		fmt.Sprintf("CREATE SCHEMA %s", postgres.QuoteIdent(expB)),
		fmt.Sprintf("CREATE SCHEMA %s", postgres.QuoteIdent(expC)),
		fmt.Sprintf("CREATE TABLE %s.pg_class (custom_marker TEXT NOT NULL)", postgres.QuoteIdent(expA)),
		fmt.Sprintf("CREATE TABLE %s.events (id BIGINT PRIMARY KEY, code TEXT NOT NULL)", postgres.QuoteIdent(expB)),
		fmt.Sprintf("CREATE INDEX %s ON %s.events (code)", postgres.QuoteIdent(idxName), postgres.QuoteIdent(expB)),
		fmt.Sprintf("INSERT INTO %s.events (id, code) SELECT g, 'code_' || g FROM generate_series(1, 500) AS g", postgres.QuoteIdent(expB)),
		fmt.Sprintf("ANALYZE %s.events", postgres.QuoteIdent(expB)),
		fmt.Sprintf("CREATE TABLE %s.events (id BIGINT, code TEXT NOT NULL)", postgres.QuoteIdent(expC)),
		fmt.Sprintf("INSERT INTO %s.events (id, code) SELECT g, 'code_' || g FROM generate_series(1, 500) AS g", postgres.QuoteIdent(expC)),
		fmt.Sprintf("ANALYZE %s.events", postgres.QuoteIdent(expC)),
	}
	for _, s := range setupSQLs {
		if _, err := execConn.Exec(ctx, driver.BoundStatement{SQL: s}); err != nil {
			t.Fatalf("setup SQL %q failed: %v", s, err)
		}
	}

	readSearchPath := func(ec driver.QueryExecutor) string {
		t.Helper()
		stream, err := ec.Query(ctx, driver.BoundStatement{SQL: "SHOW search_path"})
		if err != nil {
			t.Fatalf("SHOW search_path failed: %v", err)
		}
		defer stream.Close()
		row, ok, err := stream.Next(nil)
		if err != nil || !ok || len(row) == 0 {
			t.Fatalf("read SHOW search_path row failed: ok=%v err=%v", ok, err)
		}
		return row[0].Text
	}

	wantPath := fmt.Sprintf("%s, %s, %s", expA, expB, expC)
	if _, err := execConn.Exec(ctx, driver.BoundStatement{
		SQL: fmt.Sprintf("SET search_path TO %s, %s, %s", postgres.QuoteIdent(expA), postgres.QuoteIdent(expB), postgres.QuoteIdent(expC)),
	}); err != nil {
		t.Fatalf("SET search_path failed: %v", err)
	}
	beforePath := readSearchPath(execConn)
	if beforePath != wantPath {
		t.Fatalf("expected initial search_path %q, got %q", wantPath, beforePath)
	}

	// 1. schema == "" preserves the full inherited multi-schema search_path and resolves expB.events (indexed).
	inheritedRes, err := explainer.ExplainQuery(ctx, "", "SELECT id, code FROM events WHERE code = 'code_42'")
	if err != nil {
		t.Fatalf("ExplainQuery with inherited search_path failed: %v", err)
	}
	if !strings.Contains(inheritedRes.RawPlan, idxName) {
		t.Fatalf("expected schema=\"\" to preserve inherited search_path and plan %s.events via %s, got raw:\n%s", expB, idxName, inheritedRes.RawPlan)
	}
	if afterPath := readSearchPath(execConn); afterPath != beforePath {
		t.Fatalf("search_path changed after inherited ExplainQuery: before=%q after=%q", beforePath, afterPath)
	}

	// 2. Explicit schema == expC uses SET LOCAL search_path TO expC, public (resolving unindexed expC.events)
	// and MUST NOT leak onto rawConn's search_path after rollback.
	explicitRes, err := explainer.ExplainQuery(ctx, expC, "SELECT id, code FROM events WHERE code = 'code_42'")
	if err != nil {
		t.Fatalf("ExplainQuery with explicit schema=%s failed: %v", expC, err)
	}
	if strings.Contains(explicitRes.RawPlan, idxName) {
		t.Fatalf("expected explicit schema=%s to resolve unindexed %s.events, got raw:\n%s", expC, expC, explicitRes.RawPlan)
	}
	if len(explicitRes.Warnings) == 0 || !strings.Contains(explicitRes.Warnings[0], "Seq Scan") {
		t.Fatalf("expected Seq Scan warning on unindexed %s.events, got warnings=%v raw:\n%s", expC, explicitRes.Warnings, explicitRes.RawPlan)
	}
	if afterExplicitPath := readSearchPath(execConn); afterExplicitPath != beforePath {
		t.Fatalf("explicit schema leaked onto physical connection search_path: before=%q after=%q", beforePath, afterExplicitPath)
	}

	// 3. ExplainQueryWithSearchPath reproduces exact ordered search_path on a separate connection without leaking its search_path.
	spRes, err := spExplainer.ExplainQueryWithSearchPath(ctx, []string{expA, expC}, "SELECT id, code FROM events WHERE code = 'code_42'")
	if err != nil {
		t.Fatalf("ExplainQueryWithSearchPath([%s, %s]) failed: %v", expA, expC, err)
	}
	if strings.Contains(spRes.RawPlan, idxName) {
		t.Fatalf("expected ExplainQueryWithSearchPath([%s, %s]) to plan %s.events, got raw:\n%s", expA, expC, expC, spRes.RawPlan)
	}
	if afterSPPath := readSearchPath(execConn); afterSPPath != beforePath {
		t.Fatalf("ExplainQueryWithSearchPath leaked search_path: before=%q after=%q", beforePath, afterSPPath)
	}

	// Empty search_path reproduces SET LOCAL search_path TO '' cleanly.
	if _, err := spExplainer.ExplainQueryWithSearchPath(ctx, []string{}, "SELECT 1"); err != nil {
		t.Fatalf("ExplainQueryWithSearchPath([]) failed: %v", err)
	}
	if afterEmptyPath := readSearchPath(execConn); afterEmptyPath != beforePath {
		t.Fatalf("ExplainQueryWithSearchPath([]) leaked search_path: before=%q after=%q", beforePath, afterEmptyPath)
	}

	// Preserves exact pg_catalog position: [expA, pg_catalog] resolves expA.pg_class (has custom_marker),
	// whereas [pg_catalog, expA] resolves pg_catalog.pg_class (no custom_marker column).
	if _, err := spExplainer.ExplainQueryWithSearchPath(ctx, []string{expA, "pg_catalog"}, "SELECT custom_marker FROM pg_class"); err != nil {
		t.Fatalf("ExplainQueryWithSearchPath([%s, pg_catalog]) should resolve %s.pg_class before pg_catalog.pg_class: %v", expA, expA, err)
	}
	if _, err := spExplainer.ExplainQueryWithSearchPath(ctx, []string{"pg_catalog", expA}, "SELECT custom_marker FROM pg_class"); err == nil {
		t.Fatalf("ExplainQueryWithSearchPath([pg_catalog, %s]) should resolve pg_catalog.pg_class first and fail on custom_marker", expA)
	}
	if afterCatPath := readSearchPath(execConn); afterCatPath != beforePath {
		t.Fatalf("ExplainQueryWithSearchPath pg_catalog order test leaked search_path: before=%q after=%q", beforePath, afterCatPath)
	}

	// 4. End-to-end QueryService.ExplainSQL with TabID reproduces Track B's SET search_path on Track A!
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

	pgConnDTO, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name: "pg16-tab-sp", Driver: dto.EnginePostgres, Password: "sqlm_pg_pw", UpdatePassword: true,
		Params: dto.ConnectionParams{Host: host, Port: port, Username: "postgres", DefaultDatabase: "sqlm_demo"},
	})
	if err != nil {
		t.Fatalf("save pg conn: %v", err)
	}
	tabID := "tab-pg-sp-" + suf
	if _, err := qrySvc.OpenTabSession(ctx, tabID, pgConnDTO.ID, "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession failed: %v", err)
	}
	setResp, err := qrySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "set-sp-1", ConnectionID: pgConnDTO.ID, Database: "sqlm_demo",
		SQL:     fmt.Sprintf("SET search_path TO %s, %s, %s;", postgres.QuoteIdent(expA), postgres.QuoteIdent(expB), postgres.QuoteIdent(expC)),
		RunMode: "all",
	})
	if err != nil || setResp.Error != nil {
		t.Fatalf("SET search_path on Track B failed: err=%v respErr=%+v", err, setResp.Error)
	}

	tabExplainRes, err := qrySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        tabID,
		ConnectionID: pgConnDTO.ID,
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT id, code FROM events WHERE code = 'code_42'",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("QueryService.ExplainSQL with TabID failed: %v", err)
	}
	if !strings.Contains(tabExplainRes.RawPlan, idxName) {
		t.Fatalf("expected Track A EXPLAIN with TabID to reproduce Track B search_path and plan %s.events via %s, got raw:\n%s", expB, idxName, tabExplainRes.RawPlan)
	}
}
