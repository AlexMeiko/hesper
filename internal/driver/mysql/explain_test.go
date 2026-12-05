package mysql_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/driver/mysql"
	"hesper/internal/dto"
	"hesper/internal/resultbuf"
)

func TestParseExplainJSON_MySQL84_NestedLoopOrderingSubquery(t *testing.T) {
	raw := `{
		"query_block": {
			"select_id": 1,
			"cost_info": {
				"query_cost": "142.85"
			},
			"ordering_operation": {
				"using_temporary_table": true,
				"using_filesort": true,
				"cost_info": {
					"sort_cost": "12.50"
				},
				"nested_loop": [
					{
						"table": {
							"table_name": "events",
							"access_type": "ALL",
							"rows_examined_per_scan": 1250,
							"rows_produced_per_join": 125,
							"filtered": "10.00",
							"cost_info": {
								"read_cost": "100.00",
								"eval_cost": "12.50",
								"prefix_cost": "112.50"
							},
							"attached_condition": "(events.severity >= 3)",
							"attached_subqueries": [
								{
									"dependent": true,
									"cacheable": false,
									"query_block": {
										"select_id": 2,
										"cost_info": { "query_cost": "1.25" },
										"table": {
											"table_name": "customers",
											"access_type": "eq_ref",
											"key": "PRIMARY",
											"key_length": "8",
											"used_key_parts": ["id"],
											"ref": ["sqlm_demo.events.id"],
											"rows_examined_per_scan": 1,
											"using_index": true
										}
									}
								}
							]
						}
					},
					{
						"table": {
							"table_name": "c",
							"access_type": "ref",
							"key": "uk_customers_email",
							"used_key_parts": ["email"],
							"ref": ["sqlm_demo.events.category"],
							"rows_examined_per_scan": 2,
							"cost_info": {
								"read_cost": "10.00",
								"eval_cost": "7.85",
								"prefix_cost": "130.35"
							}
						}
					}
				]
			}
		}
	}`

	res, err := mysql.ParseExplainJSON(dto.EngineMySQL, "SELECT * FROM events JOIN customers c ...", raw)
	if err != nil {
		t.Fatalf("ParseExplainJSON failed: %v", err)
	}
	if res.Engine != dto.EngineMySQL {
		t.Fatalf("expected EngineMySQL, got %s", res.Engine)
	}
	if res.Root.NodeType != "Query Block #1" {
		t.Fatalf("expected Query Block #1, got %q", res.Root.NodeType)
	}
	if res.Root.TotalCost == nil || *res.Root.TotalCost != 142.85 {
		t.Fatalf("expected root totalCost 142.85, got %v", res.Root.TotalCost)
	}
	if len(res.Root.Children) != 1 || res.Root.Children[0].NodeType != "Ordering" {
		t.Fatalf("expected Ordering child, got %+v", res.Root.Children)
	}
	ord := res.Root.Children[0]
	if !containsSubstring(ord.Warnings, "Using temporary") || !containsSubstring(ord.Warnings, "Using filesort") {
		t.Fatalf("expected Using temporary and Using filesort warnings on Ordering, got %v", ord.Warnings)
	}
	if len(ord.Children) != 1 || ord.Children[0].NodeType != "Nested Loop" {
		t.Fatalf("expected Nested Loop child under Ordering, got %+v", ord.Children)
	}
	nl := ord.Children[0]
	if len(nl.Children) != 2 {
		t.Fatalf("expected 2 tables in Nested Loop, got %d", len(nl.Children))
	}
	ev := nl.Children[0]
	if ev.NodeType != "Table Scan" || ev.Relation != "events" || ev.AccessType != "ALL" {
		t.Fatalf("unexpected events node: %+v", ev)
	}
	if ev.PlanRows == nil || *ev.PlanRows != 1250 {
		t.Fatalf("expected PlanRows 1250, got %v", ev.PlanRows)
	}
	if ev.Filter != "(events.severity >= 3)" {
		t.Fatalf("unexpected filter: %q", ev.Filter)
	}
	if !containsSubstring(ev.Warnings, "ALL") {
		t.Fatalf("expected ALL full table scan warning on events, got %v", ev.Warnings)
	}
	if len(ev.Children) != 1 || ev.Children[0].NodeType != "Dependent Subquery" {
		t.Fatalf("expected Dependent Subquery child, got %+v", ev.Children)
	}
	cust := nl.Children[1]
	if cust.IndexName != "uk_customers_email" || cust.JoinCondition != "email = sqlm_demo.events.category" {
		t.Fatalf("unexpected second table node: %+v", cust)
	}
	if !containsSubstring(res.Warnings, "ALL") || !containsSubstring(res.Warnings, "Using filesort") || !containsSubstring(res.Warnings, "Using temporary") {
		t.Fatalf("expected aggregated warnings to include ALL/Using filesort/Using temporary, got %v", res.Warnings)
	}
}

func TestParseExplainJSON_MariaDB114_FilesortTempAndUnion(t *testing.T) {
	raw := `{
		"query_block": {
			"select_id": 1,
			"cost": 4.25,
			"filesort": {
				"sort_key": "events.created_at desc",
				"temporary_table": {
					"nested_loop": [
						{
							"table": {
								"table_name": "events",
								"access_type": "ALL",
								"rows": 250,
								"filtered": 50,
								"cost": 2.1,
								"attached_condition": "events.message like '%Maria%'"
							}
						},
						{
							"block-nl-join": {
								"table": {
									"table_name": "derived_t",
									"access_type": "ALL",
									"rows": 10,
									"materialized": {
										"query_block": {
											"select_id": 2,
											"union_result": {
												"table_name": "<union2,3>",
												"access_type": "ALL",
												"using_temporary_table": true,
												"query_specifications": [
													{
														"query_block": {
															"select_id": 2,
															"table": {
																"table_name": "customers",
																"access_type": "const",
																"key": "PRIMARY",
																"rows": 1
															}
														}
													},
													{
														"query_block": {
															"select_id": 3,
															"message": "No tables used"
														}
													}
												]
											}
										}
									}
								},
								"buffer_type": "flat",
								"buffer_size": "256Kb",
								"join_type": "BNL",
								"attached_condition": "derived_t.id = events.id"
							}
						}
					]
				}
			}
		}
	}`

	res, err := mysql.ParseExplainJSON(dto.EngineMariaDB, "SELECT * FROM events JOIN (...) ORDER BY created_at DESC", raw)
	if err != nil {
		t.Fatalf("ParseExplainJSON MariaDB failed: %v", err)
	}
	if res.Engine != dto.EngineMariaDB {
		t.Fatalf("expected EngineMariaDB, got %s", res.Engine)
	}
	if !strings.Contains(res.Summary, "MariaDB") {
		t.Fatalf("expected MariaDB summary, got %q", res.Summary)
	}
	if res.Root.TotalCost == nil || *res.Root.TotalCost != 4.25 {
		t.Fatalf("expected root cost 4.25, got %v", res.Root.TotalCost)
	}
	if len(res.Root.Children) != 1 || res.Root.Children[0].NodeType != "Filesort" {
		t.Fatalf("expected Filesort child, got %+v", res.Root.Children)
	}
	fs := res.Root.Children[0]
	if len(fs.Children) != 1 || fs.Children[0].NodeType != "Temporary Table" {
		t.Fatalf("expected Temporary Table child under Filesort, got %+v", fs.Children)
	}
	nl := fs.Children[0].Children[0]
	if nl.NodeType != "Nested Loop" || len(nl.Children) != 2 {
		t.Fatalf("expected Nested Loop with 2 children, got %+v", nl)
	}
	if nl.Children[0].PlanRows == nil || *nl.Children[0].PlanRows != 250 {
		t.Fatalf("expected MariaDB rows=250 on events, got %+v", nl.Children[0])
	}
	bnl := nl.Children[1]
	if bnl.NodeType != "Join (BNL)" || bnl.JoinCondition != "derived_t.id = events.id" {
		t.Fatalf("unexpected block-nl-join node: %+v", bnl)
	}
	if !containsSubstring(res.Warnings, "Using filesort") || !containsSubstring(res.Warnings, "Using temporary") || !containsSubstring(res.Warnings, "ALL") {
		t.Fatalf("expected MariaDB warnings to include filesort/temporary/ALL, got %v", res.Warnings)
	}
}

func TestParseExplainJSON_NullPayloadRejected(t *testing.T) {
	for _, raw := range []string{"null", "  null\n"} {
		res, err := mysql.ParseExplainJSON(dto.EngineMySQL, "SELECT 1", raw)
		if res != nil {
			t.Fatalf("expected nil result for JSON %q, got %+v", raw, res)
		}
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInternal {
			t.Fatalf("expected ErrInternal for JSON %q, got %v", raw, err)
		}
	}
}

func TestMySQL84_RealExplainQuery(t *testing.T) {
	requireRealMySQL(t)
	h := newRealMySQLHarness(t, nil)
	ctx := context.Background()

	conn := h.saveMySQLConn(t, "mysql84-explain", "sqlm_ro", "sqlm_ro_pw", "sqlm_demo", true)
	res, err := h.qrySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: conn.ID,
		Database:     "sqlm_demo",
		SQL:          "SELECT * FROM events WHERE message LIKE '%Event%' ORDER BY created_at DESC",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real MySQL 8.4 ExplainSQL failed: %v", err)
	}
	if res.Engine != dto.EngineMySQL || res.Root.ID == "" || res.RawPlan == "" {
		t.Fatalf("unexpected MySQL 8.4 explain result: %+v", res)
	}
	if !containsSubstring(res.Warnings, "ALL") {
		t.Fatalf("expected full table scan warning on real MySQL 8.4 LIKE query, got warnings=%v raw=%s", res.Warnings, res.RawPlan)
	}

	idxRes, err := h.qrySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: conn.ID,
		Database:     "sqlm_demo",
		SQL:          "SELECT id, name FROM customers WHERE id = 1",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real MySQL 8.4 PK ExplainSQL failed: %v", err)
	}
	if len(idxRes.Warnings) != 0 {
		t.Fatalf("expected 0 warnings for PK lookup on MySQL 8.4, got %v", idxRes.Warnings)
	}
}

func TestMariaDB114_RealExplainQuery(t *testing.T) {
	host, port := requireMariaDB114(t)
	ctx := context.Background()

	configs := map[string]driver.ResolvedConfig{
		"maria-ro": {
			ConnectionID: "maria-ro",
			Engine:       dto.EngineMariaDB,
			Host:         host,
			Port:         port,
			Username:     "sqlm_ro",
			Password:     "sqlm_ro_pw",
			Database:     "sqlm_demo",
			ReadOnly:     true,
		},
	}
	_, _, _, querySvc := newMariaDBHarness(t, configs, resultbuf.Options{})

	res, err := querySvc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "maria-ro",
		Database:     "sqlm_demo",
		SQL:          "SELECT * FROM events WHERE message LIKE '%Maria%' ORDER BY created_at DESC",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("real MariaDB 11.4 ExplainSQL failed: %v", err)
	}
	if res.Engine != dto.EngineMariaDB || res.Root.ID == "" || res.RawPlan == "" {
		t.Fatalf("unexpected MariaDB 11.4 explain result: %+v", res)
	}
	if !containsSubstring(res.Warnings, "ALL") {
		t.Fatalf("expected full table scan warning on real MariaDB 11.4 LIKE query, got warnings=%v raw=%s", res.Warnings, res.RawPlan)
	}
}

func containsSubstring(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
