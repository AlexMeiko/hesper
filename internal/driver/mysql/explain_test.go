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

func TestParseExplainJSON_MariaDBExpressionCacheAndMySQLSetOps(t *testing.T) {
	// 1. MariaDB 11.4 expression_cache wrapping subquery query_block
	mariaRaw := `{
		"query_block": {
			"select_id": 1,
			"table": {
				"table_name": "events",
				"access_type": "ref",
				"key": "idx_events_category",
				"rows": 10,
				"attached_subqueries": [
					{
						"dependent": true,
						"cacheable": false,
						"expression_cache": {
							"state": "uninitialized",
							"query_block": {
								"select_id": 2,
								"table": {
									"table_name": "customers",
									"access_type": "ALL",
									"rows": 5
								}
							}
						}
					}
				]
			}
		}
	}`
	mRes, err := mysql.ParseExplainJSON(dto.EngineMariaDB, "SELECT * FROM events WHERE EXISTS (...)", mariaRaw)
	if err != nil {
		t.Fatalf("ParseExplainJSON MariaDB expression_cache failed: %v", err)
	}
	evNode := mRes.Root.Children[0]
	if len(evNode.Children) != 1 || evNode.Children[0].NodeType != "Dependent Subquery" {
		t.Fatalf("expected Dependent Subquery child, got %+v", evNode.Children)
	}
	depSub := evNode.Children[0]
	if len(depSub.Children) != 1 || depSub.Children[0].NodeType != "Expression Cache" {
		t.Fatalf("expected unwrapped Expression Cache node, got %+v", depSub.Children)
	}
	ec := depSub.Children[0]
	if len(ec.Children) != 1 || ec.Children[0].NodeType != "Query Block #2" || len(ec.Children[0].Children) != 1 || ec.Children[0].Children[0].Relation != "customers" {
		t.Fatalf("expected Query Block #2 -> customers inside Expression Cache, got %+v", ec.Children)
	}
	if !containsSubstring(mRes.Warnings, "customers: 全表扫描 (ALL)") {
		t.Fatalf("expected full table scan warning propagated from expression_cache subquery, got %v", mRes.Warnings)
	}

	// 2. MySQL 8.4 intersect_result and except_result preserving labels & branch order
	setOpsRaw := `{
		"query_block": {
			"except_result": {
				"table_name": "<except1,3>",
				"using_temporary_table": true,
				"query_specifications": [
					{
						"query_block": {
							"intersect_result": {
								"table_name": "<intersect1,2>",
								"using_temporary_table": true,
								"query_specifications": [
									{
										"query_block": {
											"select_id": 1,
											"table": { "table_name": "branch_first", "access_type": "ref", "key": "idx_1", "rows_examined_per_scan": 3 }
										}
									},
									{
										"query_block": {
											"select_id": 2,
											"table": { "table_name": "branch_second", "access_type": "ref", "key": "idx_2", "rows_examined_per_scan": 4 }
										}
									}
								]
							}
						}
					},
					{
						"query_block": {
							"select_id": 3,
							"table": { "table_name": "branch_third", "access_type": "ALL", "rows_examined_per_scan": 9 }
						}
					}
				]
			}
		}
	}`
	sRes, err := mysql.ParseExplainJSON(dto.EngineMySQL, "(SELECT ... INTERSECT SELECT ...) EXCEPT SELECT ...", setOpsRaw)
	if err != nil {
		t.Fatalf("ParseExplainJSON set ops failed: %v", err)
	}
	if len(sRes.Root.Children) != 1 || sRes.Root.Children[0].NodeType != "Except Result" {
		t.Fatalf("expected Except Result child, got %+v", sRes.Root.Children)
	}
	exc := sRes.Root.Children[0]
	if len(exc.Children) != 2 {
		t.Fatalf("expected 2 Except branches in order, got %+v", exc.Children)
	}
	if len(exc.Children[0].Children) != 1 || exc.Children[0].Children[0].NodeType != "Intersect Result" {
		t.Fatalf("expected nested Intersect Result on first branch, got %+v", exc.Children[0])
	}
	inter := exc.Children[0].Children[0]
	if len(inter.Children) != 2 ||
		inter.Children[0].Children[0].Relation != "branch_first" ||
		inter.Children[1].Children[0].Relation != "branch_second" {
		t.Fatalf("expected intersect branch order [branch_first, branch_second], got %+v", inter.Children)
	}
	if exc.Children[1].Children[0].Relation != "branch_third" {
		t.Fatalf("expected second except branch to be branch_third, got %+v", exc.Children[1])
	}
}

func TestParseExplainJSON_MySQL84_FormatVersion2(t *testing.T) {
	rawV2 := `{
		"query": "/* select#1 */ select events.id, customers.name from events join customers on events.id = customers.id where events.message like '%Event%' order by events.created_at desc",
		"operation": "Sort: events.created_at DESC",
		"access_type": "sort",
		"sort_fields": ["events.created_at desc"],
		"using_filesort": true,
		"estimated_rows": 125.0,
		"estimated_total_cost": 152.75,
		"estimated_first_row_cost": 152.75,
		"inputs": [
			{
				"operation": "Nested loop inner join",
				"access_type": "join",
				"join_type": "inner join",
				"estimated_rows": 125.0,
				"estimated_total_cost": 140.25,
				"inputs": [
					{
						"operation": "Filter: (events.message like '%Event%')",
						"access_type": "filter",
						"condition": "(events.message like '%Event%')",
						"estimated_rows": 125.0,
						"estimated_total_cost": 127.0,
						"inputs": [
							{
								"operation": "Table scan on events",
								"access_type": "table",
								"table_name": "events",
								"alias": "e",
								"schema_name": "sqlm_demo",
								"estimated_rows": 1250.0,
								"estimated_total_cost": 127.0
							}
						]
					},
					{
						"operation": "Single-row index lookup on customers using PRIMARY (id = events.id)",
						"access_type": "index",
						"table_name": "customers",
						"alias": "c",
						"index_name": "PRIMARY",
						"lookup_condition": "id = events.id",
						"covering": true,
						"estimated_rows": 1.0,
						"estimated_total_cost": 0.35
					}
				]
			}
		]
	}`

	res, err := mysql.ParseExplainJSON(dto.EngineMySQL, "SELECT ... ORDER BY created_at DESC", rawV2)
	if err != nil {
		t.Fatalf("ParseExplainJSON v2 failed: %v", err)
	}
	if res.Root.NodeType != "Sort" || res.Root.TotalCost == nil || *res.Root.TotalCost != 152.75 || res.Root.StartupCost == nil || *res.Root.StartupCost != 152.75 {
		t.Fatalf("unexpected v2 Sort root: %+v", res.Root)
	}
	if res.Root.PlanRows == nil || *res.Root.PlanRows != 125 {
		t.Fatalf("expected root PlanRows=125, got %v", res.Root.PlanRows)
	}
	if !containsSubstring(res.Root.Warnings, "Using filesort") {
		t.Fatalf("expected Using filesort warning on v2 Sort root, got %v", res.Root.Warnings)
	}
	nl := res.Root.Children[0]
	if nl.NodeType != "Nested Loop" || len(nl.Children) != 2 {
		t.Fatalf("expected Nested Loop with 2 inputs, got %+v", nl)
	}
	flt := nl.Children[0]
	if flt.NodeType != "Filter" || flt.Filter != "(events.message like '%Event%')" || len(flt.Children) != 1 {
		t.Fatalf("unexpected v2 Filter node: %+v", flt)
	}
	scan := flt.Children[0]
	if scan.NodeType != "Table Scan" || scan.Relation != "events" || scan.Alias != "e" || scan.PlanRows == nil || *scan.PlanRows != 1250 {
		t.Fatalf("unexpected v2 Table Scan node: %+v", scan)
	}
	if !containsSubstring(scan.Warnings, "全表扫描") {
		t.Fatalf("expected full table scan warning on v2 Table Scan node, got %v", scan.Warnings)
	}
	idx := nl.Children[1]
	if idx.NodeType != "Unique Index Lookup" || idx.Relation != "customers" || idx.IndexName != "PRIMARY" || idx.Filter != "id = events.id" {
		t.Fatalf("unexpected v2 index lookup node: %+v", idx)
	}
	if len(idx.Warnings) != 0 {
		t.Fatalf("expected 0 warnings on v2 PK lookup, got %v", idx.Warnings)
	}
	if !containsSubstring(res.Warnings, "events: 全表扫描") || !containsSubstring(res.Warnings, "Using filesort") {
		t.Fatalf("expected aggregated v2 warnings, got %v", res.Warnings)
	}
}

func TestParseExplainJSON_MySQL84_V2IndexAccessTypesAndSelectListInputs(t *testing.T) {
	rawV2 := `{
		"operation": "Nested loop inner join",
		"access_type": "join",
		"estimated_total_cost": 50.0,
		"inputs": [
			{
				"operation": "Index lookup on orders using idx_mrr",
				"access_type": "index",
				"index_access_type": "multi_range_read",
				"table_name": "orders",
				"index_name": "idx_mrr"
			},
			{
				"operation": "Index access on customers using PRIMARY",
				"access_type": "index",
				"index_access_type": "single_row",
				"table_name": "customers",
				"index_name": "PRIMARY"
			},
			{
				"operation": "Index access on payments using idx_ref",
				"access_type": "index",
				"index_access_type": "ref",
				"table_name": "payments",
				"index_name": "idx_ref"
			},
			{
				"operation": "Index access on refunds using idx_ref_null",
				"access_type": "index",
				"index_access_type": "ref_or_null",
				"table_name": "refunds",
				"index_name": "idx_ref_null"
			},
			{
				"operation": "Index access on logs using idx_range",
				"access_type": "index",
				"index_access_type": "range",
				"table_name": "logs",
				"index_name": "idx_range"
			},
			{
				"operation": "Index scan on audit using idx_full",
				"access_type": "index",
				"table_name": "audit",
				"index_name": "idx_full"
			}
		],
		"inputs_from_select_list": [
			{
				"operation": "Aggregate: count(0)",
				"access_type": "aggregate",
				"inputs": [
					{
						"operation": "Table scan on projection_items",
						"access_type": "table",
						"table_name": "projection_items",
						"estimated_rows": 400.0
					}
				]
			},
			{
				"operation": "Index lookup on projection_tags using idx_tag",
				"access_type": "index",
				"index_access_type": "ref",
				"table_name": "projection_tags",
				"index_name": "idx_tag"
			}
		]
	}`

	res, err := mysql.ParseExplainJSON(dto.EngineMySQL, "SELECT (SELECT COUNT(*) FROM projection_items), ... FROM orders ...", rawV2)
	if err != nil {
		t.Fatalf("ParseExplainJSON v2 index_access_type & select_list failed: %v", err)
	}
	if len(res.Root.Children) != 8 {
		t.Fatalf("expected 6 inputs + 2 inputs_from_select_list children = 8, got %d (%+v)", len(res.Root.Children), res.Root.Children)
	}
	wantTypes := []string{
		"Multi-Range Index Lookup",
		"Unique Index Lookup",
		"Index Lookup",
		"Index Lookup",
		"Index Range Scan",
		"Full Index Scan",
		"Aggregate",
		"Index Lookup",
	}
	for i, want := range wantTypes {
		if res.Root.Children[i].NodeType != want {
			t.Fatalf("child[%d]: expected NodeType=%q, got %q (full=%+v)", i, want, res.Root.Children[i].NodeType, res.Root.Children[i])
		}
	}
	// Projection subplan warning must propagate to result.Warnings
	if len(res.Root.Children[6].Children) != 1 || res.Root.Children[6].Children[0].Relation != "projection_items" {
		t.Fatalf("expected projection_items scan inside first inputs_from_select_list child, got %+v", res.Root.Children[6])
	}
	if !containsSubstring(res.Warnings, "projection_items: 全表扫描") {
		t.Fatalf("expected projection_items full table scan warning propagated from inputs_from_select_list, got %v", res.Warnings)
	}
	if res.Root.Children[7].Relation != "projection_tags" {
		t.Fatalf("expected second inputs_from_select_list child to preserve order (projection_tags), got %+v", res.Root.Children[7])
	}
}

func TestMySQL84_RealExplainQueryFormatV2(t *testing.T) {
	host, port := requireRealMySQL(t)
	ctx := context.Background()

	conn, err := mysql.NewOpener(dto.EngineMySQL).Open(ctx, driver.ResolvedConfig{
		ConnectionID: "mysql84-v2",
		Engine:       dto.EngineMySQL,
		Host:         host,
		Port:         port,
		Username:     "sqlm_ro",
		Password:     "sqlm_ro_pw",
		Database:     "sqlm_demo",
		ReadOnly:     true,
		TLS:          dto.TLSConfig{Mode: "disable"},
	})
	if err != nil {
		t.Fatalf("open real MySQL 8.4 conn: %v", err)
	}
	defer conn.Close()

	execConn := conn.(driver.QueryExecutor)
	if _, err := execConn.Exec(ctx, driver.BoundStatement{SQL: "SET SESSION explain_json_format_version = 2"}); err != nil {
		t.Fatalf("SET SESSION explain_json_format_version = 2 failed: %v", err)
	}
	if _, err := execConn.Exec(ctx, driver.BoundStatement{SQL: "SET SESSION completion_type = 'CHAIN'"}); err != nil {
		t.Fatalf("SET SESSION completion_type = 'CHAIN' failed: %v", err)
	}
	defer func() {
		_, _ = execConn.Exec(context.Background(), driver.BoundStatement{SQL: "SET SESSION completion_type = 'NO_CHAIN'"})
	}()

	readInTx := func() string {
		t.Helper()
		stream, err := execConn.Query(ctx, driver.BoundStatement{SQL: "SELECT @@in_transaction"})
		if err != nil {
			t.Fatalf("SELECT @@in_transaction failed: %v", err)
		}
		defer stream.Close()
		row, ok, err := stream.Next(nil)
		if err != nil || !ok || len(row) == 0 {
			t.Fatalf("read @@in_transaction failed: ok=%v err=%v", ok, err)
		}
		return row[0].Text
	}

	explainer := conn.(driver.QueryExplainer)
	res, err := explainer.ExplainQuery(ctx, "", "SELECT * FROM events WHERE message LIKE '%Event%' ORDER BY created_at DESC")
	if err != nil {
		t.Fatalf("real MySQL 8.4 v2 ExplainQuery failed: %v", err)
	}
	// Verify ROLLBACK AND NO CHAIN NO RELEASE left the connection idle even with completion_type='CHAIN'.
	if inTx := readInTx(); inTx != "0" {
		t.Fatalf("expected @@in_transaction == 0 after ExplainQuery under completion_type=CHAIN, got %q", inTx)
	}
	if !strings.Contains(res.RawPlan, `"operation"`) || !strings.Contains(res.RawPlan, `"inputs"`) {
		t.Fatalf("expected MySQL 8.4 v2 JSON payload with operation/inputs, got:\n%s", res.RawPlan)
	}
	if res.Root.ID == "" || res.Root.TotalCost == nil {
		t.Fatalf("expected non-empty v2 root with TotalCost, got %+v", res.Root)
	}
	if !containsSubstring(res.Warnings, "全表扫描") || !containsSubstring(res.Warnings, "Using filesort") {
		t.Fatalf("expected full table scan + Using filesort warnings in real MySQL 8.4 v2 plan, got warnings=%v raw=\n%s", res.Warnings, res.RawPlan)
	}

	// Second ExplainQuery on the SAME connection verifies START TRANSACTION READ ONLY + ROLLBACK leaves conn clean.
	pkRes, err := explainer.ExplainQuery(ctx, "", "SELECT id, name FROM customers WHERE id = 1")
	if err != nil {
		t.Fatalf("second real MySQL 8.4 v2 ExplainQuery failed: %v", err)
	}
	if inTx := readInTx(); inTx != "0" {
		t.Fatalf("expected @@in_transaction == 0 after second ExplainQuery, got %q", inTx)
	}
	if len(pkRes.Warnings) != 0 {
		t.Fatalf("expected 0 warnings for PK lookup under v2, got %v raw=\n%s", pkRes.Warnings, pkRes.RawPlan)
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
