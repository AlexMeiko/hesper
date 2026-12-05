package sqlite_test

import (
	"context"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/resultbuf"
)

func TestParseExplainQueryPlan_SQLiteHierarchyAndWarnings(t *testing.T) {
	rows := []sqlite.EQPRow{
		{ID: 1, Parent: 0, Detail: "COMPOUND QUERY"},
		{ID: 2, Parent: 1, Detail: "LEFT-MOST SUBQUERY"},
		{ID: 4, Parent: 2, Detail: "SCAN events AS e"},
		{ID: 8, Parent: 2, Detail: "SEARCH users USING COVERING INDEX idx_users_id (id=?)"},
		{ID: 12, Parent: 2, Detail: "CORRELATED SCALAR SUBQUERY 1"},
		{ID: 15, Parent: 12, Detail: "SEARCH profiles USING INDEX idx_profiles_uid (user_id=?)"},
		{ID: 20, Parent: 2, Detail: "USE TEMP B-TREE FOR ORDER BY"},
		{ID: 25, Parent: 1, Detail: "UNION USING TEMP B-TREE"},
		{ID: 28, Parent: 25, Detail: "SCAN archive_events"},
	}

	res, err := sqlite.ParseExplainQueryPlan("SELECT ... UNION SELECT ...", rows)
	if err != nil {
		t.Fatalf("ParseExplainQueryPlan failed: %v", err)
	}
	if res.Engine != dto.EngineSQLite {
		t.Fatalf("expected EngineSQLite, got %s", res.Engine)
	}
	if res.Root.NodeType != "Compound Query" || len(res.Root.Children) != 2 {
		t.Fatalf("expected Compound Query with 2 branches, got %+v", res.Root)
	}

	left := res.Root.Children[0]
	if left.NodeType != "Left-Most Subquery" || len(left.Children) != 4 {
		t.Fatalf("expected Left-Most Subquery with 4 children, got %+v", left)
	}
	scanNode := left.Children[0]
	if scanNode.NodeType != "Table Scan" || scanNode.Relation != "events" || scanNode.Alias != "e" {
		t.Fatalf("unexpected SCAN node: %+v", scanNode)
	}
	if len(scanNode.Warnings) == 0 || !strings.Contains(scanNode.Warnings[0], "SCAN") {
		t.Fatalf("expected SCAN full table scan warning, got %v", scanNode.Warnings)
	}

	covNode := left.Children[1]
	if covNode.NodeType != "Covering Index Search" || covNode.Relation != "users" || covNode.IndexName != "idx_users_id" || covNode.Filter != "id=?" {
		t.Fatalf("unexpected COVERING INDEX SEARCH node: %+v", covNode)
	}
	if len(covNode.Warnings) != 0 {
		t.Fatalf("expected 0 warnings on covering index search, got %v", covNode.Warnings)
	}

	subNode := left.Children[2]
	if subNode.NodeType != "Correlated Scalar Subquery" || len(subNode.Children) != 1 {
		t.Fatalf("unexpected Correlated Scalar Subquery node: %+v", subNode)
	}
	if subNode.Children[0].IndexName != "idx_profiles_uid" || subNode.Children[0].Relation != "profiles" {
		t.Fatalf("unexpected subquery child node: %+v", subNode.Children[0])
	}

	tempNode := left.Children[3]
	if tempNode.NodeType != "Temp B-Tree" || len(tempNode.Warnings) == 0 || !strings.Contains(tempNode.Warnings[0], "TEMP B-TREE") {
		t.Fatalf("expected Temp B-Tree warning, got %+v", tempNode)
	}

	if !strings.Contains(res.RawPlan, "COMPOUND QUERY") || !strings.Contains(res.RawPlan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("unexpected RawPlan: %s", res.RawPlan)
	}
	if len(res.Warnings) < 3 {
		t.Fatalf("expected >=3 aggregated warnings (events SCAN, archive_events SCAN, TEMP B-TREE), got %v", res.Warnings)
	}
}

func TestParseExplainQueryPlan_CyclicParentGuard(t *testing.T) {
	// 1. Pure cycle where no row has Parent == 0.
	pureCycle := []sqlite.EQPRow{
		{ID: 1, Parent: 2, Detail: "SCAN alpha"},
		{ID: 2, Parent: 1, Detail: "SCAN beta"},
	}
	res, err := sqlite.ParseExplainQueryPlan("SELECT * FROM alpha, beta", pureCycle)
	if err != nil {
		t.Fatalf("ParseExplainQueryPlan pure cycle failed: %v", err)
	}
	if res.Root.Relation != "alpha" || len(res.Root.Children) != 1 || res.Root.Children[0].Relation != "beta" {
		t.Fatalf("expected cycle promoted cleanly with alpha -> beta, got %+v", res.Root)
	}
	if !strings.Contains(res.RawPlan, "SCAN alpha") || !strings.Contains(res.RawPlan, "SCAN beta") {
		t.Fatalf("expected both rows in RawPlan, got %s", res.RawPlan)
	}

	// 2. Normal root plus disconnected 2-node cycle.
	mixed := []sqlite.EQPRow{
		{ID: 1, Parent: 0, Detail: "SCAN root_tbl"},
		{ID: 2, Parent: 3, Detail: "SCAN cyc_a"},
		{ID: 3, Parent: 2, Detail: "SCAN cyc_b"},
	}
	res2, err := sqlite.ParseExplainQueryPlan("SELECT * FROM root_tbl", mixed)
	if err != nil {
		t.Fatalf("ParseExplainQueryPlan mixed cycle failed: %v", err)
	}
	if res2.Root.NodeType != "Query Plan" || len(res2.Root.Children) != 2 {
		t.Fatalf("expected synthetic Query Plan root with 2 roots (normal + promoted cycle), got %+v", res2.Root)
	}
	if res2.Root.Children[0].Relation != "root_tbl" || res2.Root.Children[1].Relation != "cyc_a" || len(res2.Root.Children[1].Children) != 1 || res2.Root.Children[1].Children[0].Relation != "cyc_b" {
		t.Fatalf("unexpected mixed cycle tree: %+v", res2.Root)
	}
	if !strings.Contains(res2.RawPlan, "SCAN root_tbl") || !strings.Contains(res2.RawPlan, "SCAN cyc_a") || !strings.Contains(res2.RawPlan, "SCAN cyc_b") {
		t.Fatalf("expected all 3 rows in RawPlan, got %s", res2.RawPlan)
	}
}

func TestSQLite354_RealExplainQueryAndTrackAIsolation(t *testing.T) {
	ctx := context.Background()
	dbPath := seedSQLiteTestFile(t)

	configs := map[string]driver.ResolvedConfig{
		"sq-rw": {
			ConnectionID: "sq-rw",
			Engine:       dto.EngineSQLite,
			FilePath:     dbPath,
			ReadOnly:     false,
		},
		"sq-ro": {
			ConnectionID: "sq-ro",
			Engine:       dto.EngineSQLite,
			FilePath:     dbPath,
			ReadOnly:     true,
		},
	}
	_, _, _, querySvc := newSQLiteHarness(t, configs, resultbuf.Options{})

	// 1. Real SQLite 3.54.1 full table scan + temp B-tree sort on read-only connection
	res, err := querySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "sq-ro",
		SQL:          "SELECT id, category, message FROM events WHERE message LIKE '%SQLite%' ORDER BY category DESC",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real SQLite ExplainSQL (full scan + sort) failed: %v", err)
	}
	if res.Engine != dto.EngineSQLite || res.RawPlan == "" {
		t.Fatalf("unexpected SQLite explain result: %+v", res)
	}
	hasScanWarn := false
	hasTempWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "SCAN") {
			hasScanWarn = true
		}
		if strings.Contains(w, "TEMP B-TREE") {
			hasTempWarn = true
		}
	}
	if !hasScanWarn || !hasTempWarn {
		t.Fatalf("expected both SCAN and TEMP B-TREE warnings, got warnings=%v raw=\n%s", res.Warnings, res.RawPlan)
	}

	// 2. Real SQLite 3.54.1 PRIMARY KEY lookup (zero warnings)
	pkRes, err := querySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "sq-ro",
		SQL:          "SELECT id, snowflake_id FROM explicit_pk_items WHERE id = 1",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real SQLite ExplainSQL (PK search) failed: %v", err)
	}
	if len(pkRes.Warnings) != 0 {
		t.Fatalf("expected 0 warnings for PK search, got %v raw=\n%s", pkRes.Warnings, pkRes.RawPlan)
	}
	if pkRes.Root.Relation != "explicit_pk_items" || pkRes.Root.IndexName != "INTEGER PRIMARY KEY" {
		t.Fatalf("expected PK search node on explicit_pk_items, got %+v", pkRes.Root)
	}

	// 2b. Constant SELECT 1 (SCAN CONSTANT ROW -> 0 warnings)
	constRes, err := querySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "sq-ro",
		SQL:          "SELECT 1",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real SQLite ExplainSQL (SELECT 1) failed: %v", err)
	}
	if len(constRes.Warnings) != 0 {
		t.Fatalf("expected 0 warnings for SELECT 1, got %v raw=\n%s", constRes.Warnings, constRes.RawPlan)
	}

	// 3. Track A isolation: EXPLAIN must NEVER disturb an active Track B open transaction!
	tabID := "tab-sqlite-tx"
	if _, err := querySvc.OpenTabSession(ctx, tabID, "sq-rw", "", ""); err != nil {
		t.Fatalf("OpenTabSession failed: %v", err)
	}
	beginResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "tx-1", ConnectionID: "sq-rw",
		SQL:     "BEGIN; INSERT INTO write_probe(tag) VALUES ('uncommitted-row');",
		RunMode: "all",
	})
	if err != nil || beginResp.Error != nil || beginResp.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected active Track B tx, err=%v resp=%+v", err, beginResp)
	}

	// Run EXPLAIN on Track A while Track B tx is open
	if _, err := querySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "sq-rw",
		SQL:          "SELECT * FROM write_probe WHERE tag = 'x'",
		RunMode:      "all",
	}); err != nil {
		t.Fatalf("Track A ExplainSQL failed while Track B tx open: %v", err)
	}

	// Track B transaction must STILL be AliveInTx and see its own uncommitted row, then ROLLBACK cleanly!
	info, ok := querySvc.GetTabSessionInfo(tabID)
	if !ok || info.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected Track B session still AliveInTx after Track A EXPLAIN, got ok=%v info=%+v", ok, info)
	}
	rbResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "tx-2", ConnectionID: "sq-rw",
		SQL:     "SELECT COUNT(*) FROM write_probe WHERE tag = 'uncommitted-row'; ROLLBACK;",
		RunMode: "all",
	})
	if err != nil || rbResp.Error != nil || rbResp.SessionState != dto.SessionAliveIdle {
		t.Fatalf("expected clean Track B verify + rollback, err=%v resp=%+v", err, rbResp)
	}
	if len(rbResp.Statements) < 1 || len(rbResp.Statements[0].Rows) != 1 || rbResp.Statements[0].Rows[0][0].Text != "1" {
		t.Fatalf("expected uncommitted row still visible in Track B tx, got %+v", rbResp.Statements)
	}
}
