package sqlsplit

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestOracleSplitLexicalRules(t *testing.T) {
	t.Run("backslash is literal in single quotes and double quotes", func(t *testing.T) {
		sql := `SELECT 'c\' FROM "T"; SELECT "a\" FROM "T2"`
		stmts := Split(sql, DialectOracle)
		if len(stmts) != 2 {
			t.Fatalf("want 2 statements, got %d: %#v", len(stmts), stmts)
		}
		if stmts[0].Kind != KindQuery || stmts[1].Kind != KindQuery {
			t.Fatalf("unexpected kinds: %v, %v", stmts[0].Kind, stmts[1].Kind)
		}
	})

	t.Run("alternative quoting q and NQ preserve semicolons", func(t *testing.T) {
		sql := `SELECT * FROM "T" WHERE "A" = q'[a;b'c]' AND "B" = Q'(x;y)' AND "C" = nq'{m;n}' AND "D" = NQ'!p;q!' AND "E" = q'<u;v>'; SELECT 1 FROM DUAL`
		stmts := Split(sql, DialectOracle)
		if len(stmts) != 2 {
			t.Fatalf("want 2 statements, got %d", len(stmts))
		}
		if !strings.Contains(stmts[0].Text, "q'<u;v>'") {
			t.Fatalf("first statement truncated early: %s", stmts[0].Text)
		}
	})

	t.Run("hash is not a comment and MySQL exec comment is ordinary comment", func(t *testing.T) {
		sql := `SELECT /* !50000 DROP TABLE t */ 1 FROM DUAL`
		stmts := Split(sql, DialectOracle)
		if len(stmts) != 1 || stmts[0].MutatesData {
			t.Fatalf("unexpected split/classification: %#v", stmts)
		}
		sql2 := `SELECT /*!50000 DROP TABLE t */ 1 FROM DUAL`
		stmts2 := Split(sql2, DialectOracle)
		if len(stmts2) != 1 || stmts2[0].MutatesData {
			t.Fatalf("Oracle must not expand MySQL executable comments: %#v", stmts2)
		}
	})

	t.Run("read-only CTE classifies as non-mutating query while FOR UPDATE in CTE mutates", func(t *testing.T) {
		cteSQL := `WITH recent AS (SELECT order_id, total FROM orders WHERE state = 'OPEN') SELECT order_id, total FROM recent`
		stmts := Split(cteSQL, DialectOracle)
		if len(stmts) != 1 || stmts[0].SplitError != "" || stmts[0].Kind != KindQuery || stmts[0].MutatesData || !stmts[0].ReturnsRows {
			t.Fatalf("unexpected read-only CTE split/classification: %#v", stmts)
		}
		lockCTE := `WITH recent AS (SELECT order_id FROM orders) SELECT order_id FROM recent FOR UPDATE`
		_, _, mutates := Classify(lockCTE, DialectOracle)
		if !mutates {
			t.Fatalf("expected mutates=true for CTE with FOR UPDATE")
		}
	})

	t.Run("PLSQL blocks and WITH FUNCTION fail closed without splitting inner semicolons", func(t *testing.T) {
		cases := []string{
			`BEGIN DELETE FROM orders; COMMIT; END;`,
			`DECLARE v_cnt NUMBER; BEGIN SELECT COUNT(*) INTO v_cnt FROM orders; DELETE FROM orders; END;`,
			`<<outer_blk>> BEGIN DELETE FROM orders; END;`,
			`CREATE OR REPLACE PROCEDURE p_clean IS BEGIN DELETE FROM orders; COMMIT; END;`,
			`CREATE EDITIONABLE FUNCTION f_side RETURN NUMBER IS BEGIN RETURN 1; END;`,
			`CREATE TRIGGER trg_t BEFORE INSERT ON t FOR EACH ROW BEGIN NULL; END;`,
			`CREATE PACKAGE pkg_a AS PROCEDURE p; END;`,
			`WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM DUAL;`,
			`WITH PROCEDURE p IS BEGIN NULL; END; SELECT 1 FROM DUAL;`,
		}
		for _, tc := range cases {
			stmts := Split(tc, DialectOracle)
			if len(stmts) != 1 {
				t.Errorf("PL/SQL input split into %d statements instead of failing closed: %s", len(stmts), tc)
				continue
			}
			if stmts[0].SplitError == "" {
				t.Errorf("expected SplitError for PL/SQL input: %s", tc)
			}
			if !stmts[0].MutatesData || stmts[0].ReturnsRows {
				t.Errorf("expected MutatesData=true, ReturnsRows=false for %s; got mutates=%v rows=%v", tc, stmts[0].MutatesData, stmts[0].ReturnsRows)
			}
		}
	})

	t.Run("Oracle classification blocks FOR UPDATE, EXPLAIN PLAN, SET, ALTER", func(t *testing.T) {
		for _, sql := range []string{
			`SELECT * FROM orders FOR UPDATE`,
			`EXPLAIN PLAN FOR SELECT * FROM orders`,
			`BEGIN NULL; END`,
			`DECLARE x NUMBER;`,
			`EXEC pkg.proc`,
			`EXECUTE pkg.proc`,
			`PURGE RECYCLEBIN`,
		} {
			_, _, mutates := Classify(sql, DialectOracle)
			if !mutates {
				t.Errorf("expected mutates=true for %q", sql)
			}
		}
		for _, sql := range []string{
			`SET TRANSACTION READ WRITE`,
			`SET ROLE ALL`,
			`ALTER SESSION SET CURRENT_SCHEMA = OTHER`,
		} {
			if !IsReadOnlyEscapeSet(sql, DialectOracle) {
				t.Errorf("expected IsReadOnlyEscapeSet=true for %q", sql)
			}
		}
	})
}

func TestParseOracleRestrictedSelectValid(t *testing.T) {
	t.Run("roadmap section 5.4 reference query", func(t *testing.T) {
		sql := `
SELECT "ORDER_ID", "TOTAL"
FROM "SALES"."ORDERS"
WHERE "STATE" = 'OPEN' AND "TOTAL" >= 100
ORDER BY "TOTAL" DESC, "ORDER_ID"
FETCH FIRST 50 ROWS ONLY
`
		ast, err := ParseOracleRestrictedSelect(sql)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		if ast.IsDual || ast.Table == nil {
			t.Fatal("expected ordinary table AST")
		}
		if ast.Table.Owner.Name != "SALES" || ast.Table.Table.Name != "ORDERS" {
			t.Fatalf("unexpected target: %+v", ast.Table)
		}
		if len(ast.Items) != 2 || ast.Items[0].Column.Name != "ORDER_ID" || ast.Items[1].Column.Name != "TOTAL" {
			t.Fatalf("unexpected select items: %+v", ast.Items)
		}
		if len(ast.OrderBy) != 2 || !ast.OrderBy[0].Desc || ast.OrderBy[1].Desc {
			t.Fatalf("unexpected order by: %+v", ast.OrderBy)
		}
		if !ast.Limit.HasFetch || ast.Limit.Fetch != 50 || ast.Limit.HasOffset {
			t.Fatalf("unexpected limit: %+v", ast.Limit)
		}
	})

	t.Run("dual constant probes and scalar expressions", func(t *testing.T) {
		for _, sql := range []string{
			`SELECT 1 FROM DUAL`,
			`SELECT 1 FROM SYS.DUAL;`,
			`SELECT 1 AS ok, 'hello' msg, -42.5 num, NULL n FROM dual FETCH FIRST 1 ROW ONLY`,
			`SELECT (1 + 2) * 3 - 4 / 2 AS calc, CASE WHEN 1 < 2 THEN 'Y' ELSE 'N' END AS flag FROM DUAL`,
		} {
			ast, err := ParseOracleRestrictedSelect(sql)
			if err != nil {
				t.Fatalf("dual query %q failed: %v", sql, err)
			}
			if !ast.IsDual || ast.Table != nil {
				t.Fatalf("expected IsDual=true for %q", sql)
			}
		}
	})

	t.Run("quoted identifiers with dots, spaces, mixed case, alternative quotes, exact decimals, dates", func(t *testing.T) {
		sql := `
-- leading comment
SELECT DISTINCT o."Order.Id" AS "id col", o."Mixed Name", o."Price"
FROM "Owner.1"."Sales Orders" o
WHERE (o."State" IN (q'[OPEN]', NQ'(WAIT'ING)')
   OR o."Note" NOT LIKE 'test\_%' ESCAPE '\')
  AND o."Total" BETWEEN -123456789012345678901234567890123456.78 AND 99999999999999999999999999999999999999
  AND o."Created" >= DATE '2026-01-15'
  AND o."Updated" < TIMESTAMP '2026-12-04 19:30:45.123456789'
  AND o."Deleted" IS NULL
  AND NOT (o."Flag" = FALSE)
  AND 10 <= o."Qty"
ORDER BY o."Price" DESC NULLS LAST, o."Order.Id" ASC NULLS FIRST
OFFSET 20 ROWS FETCH NEXT 100 ROWS ONLY;
`
		ast, err := ParseOracleRestrictedSelect(sql)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		if !ast.Distinct {
			t.Fatal("expected Distinct=true")
		}
		if ast.Table.Owner.Name != "Owner.1" || ast.Table.Table.Name != "Sales Orders" || ast.Table.Alias.Name != "O" {
			t.Fatalf("unexpected table ref: %+v", ast.Table)
		}
		if !ast.Limit.HasOffset || ast.Limit.Offset != 20 || !ast.Limit.HasFetch || ast.Limit.Fetch != 100 {
			t.Fatalf("unexpected row limit: %+v", ast.Limit)
		}
	})

	t.Run("COUNT(*) and wildcard", func(t *testing.T) {
		ast, err := ParseOracleRestrictedSelect(`SELECT COUNT(*) AS total FROM orders WHERE status = 'PAID'`)
		if err != nil {
			t.Fatalf("COUNT(*) failed: %v", err)
		}
		if len(ast.Items) != 1 || ast.Items[0].Kind != OracleSelectCountStar || ast.Items[0].Alias.Name != "TOTAL" {
			t.Fatalf("unexpected COUNT(*) AST: %+v", ast.Items)
		}
		ast2, err := ParseOracleRestrictedSelect(`SELECT t.* FROM "APP"."ITEMS" t FETCH FIRST 10 ROWS ONLY`)
		if err != nil {
			t.Fatalf("qualified star failed: %v", err)
		}
		if len(ast2.Items) != 1 || ast2.Items[0].Kind != OracleSelectStar || ast2.Items[0].Qualifier.Name != "T" {
			t.Fatalf("unexpected star AST: %+v", ast2.Items)
		}
	})

	t.Run("table aliases with optional AS and all supported JOIN kinds", func(t *testing.T) {
		cases := []struct {
			name      string
			sql       string
			wantJoins []OracleJoinType
		}{
			{
				name:      "INNER JOIN with AS aliases",
				sql:       `SELECT o.order_id, oi.sku FROM "SALES"."ORDERS" AS o INNER JOIN "SALES"."ORDER_ITEMS" AS oi ON o.order_id = oi.order_id AND oi.qty > 0`,
				wantJoins: []OracleJoinType{OracleJoinInner},
			},
			{
				name:      "bare JOIN",
				sql:       `SELECT a.id, b.name FROM a JOIN b ON a.id = b.id`,
				wantJoins: []OracleJoinType{OracleJoinInner},
			},
			{
				name:      "LEFT OUTER and RIGHT OUTER and FULL OUTER and CROSS JOIN",
				sql:       `SELECT o.*, oi.sku FROM orders o LEFT OUTER JOIN order_items oi ON o.order_id = oi.order_id RIGHT JOIN regions r ON o.region_id = r.id FULL OUTER JOIN notes n ON n.order_id = o.order_id CROSS JOIN flags f`,
				wantJoins: []OracleJoinType{OracleJoinLeft, OracleJoinRight, OracleJoinFull, OracleJoinCross},
			},
			{
				name:      "self join with distinct aliases",
				sql:       `SELECT a.order_id, b.order_id AS prev_id FROM orders a LEFT JOIN orders b ON a.order_id = b.order_id + 1`,
				wantJoins: []OracleJoinType{OracleJoinLeft},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ast, err := ParseOracleRestrictedSelect(tc.sql)
				if err != nil {
					t.Fatalf("unexpected parse error: %v", err)
				}
				if len(ast.Joins) != len(tc.wantJoins) {
					t.Fatalf("got %d joins, want %d", len(ast.Joins), len(tc.wantJoins))
				}
				for i, want := range tc.wantJoins {
					if ast.Joins[i].Type != want {
						t.Fatalf("join[%d].Type = %s, want %s", i, ast.Joins[i].Type, want)
					}
				}
			})
		}
	})

	t.Run("non-recursive CTEs including explicit column lists and chained CTEs", func(t *testing.T) {
		sql := `
WITH order_lines (oid, state, amt) AS (
	SELECT o."ORDER_ID", o."STATE", oi."QTY" * oi."UNIT_PRICE"
	FROM "SALES"."ORDERS" AS o
	INNER JOIN "SALES"."ORDER_ITEMS" oi ON o."ORDER_ID" = oi."ORDER_ID"
	WHERE o."STATE" NOT IN ('CANCELLED', 'VOID')
),
state_totals AS (
	SELECT state, COUNT(*) AS cnt, COUNT(DISTINCT oid) AS uniq_orders,
	       SUM(amt) AS sum_amt, AVG(amt) AS avg_amt, MIN(amt) AS min_amt, MAX(amt) AS max_amt
	FROM order_lines
	GROUP BY state
	HAVING SUM(amt) >= 100 AND COUNT(*) > 0
)
SELECT s.state, s.cnt, s.sum_amt
FROM state_totals AS s
ORDER BY s.sum_amt DESC
OFFSET 0 ROWS FETCH NEXT 10 ROWS ONLY;
`
		ast, err := ParseOracleRestrictedSelect(sql)
		if err != nil {
			t.Fatalf("CTE query failed to parse: %v", err)
		}
		if len(ast.CTEs) != 2 {
			t.Fatalf("want 2 CTEs, got %d", len(ast.CTEs))
		}
		if ast.CTEs[0].Name.Name != "ORDER_LINES" || len(ast.CTEs[0].Columns) != 3 {
			t.Fatalf("unexpected first CTE: %+v", ast.CTEs[0])
		}
		if ast.CTEs[1].Name.Name != "STATE_TOTALS" || len(ast.CTEs[1].Query.GroupBy) != 1 || ast.CTEs[1].Query.Having == nil {
			t.Fatalf("unexpected second CTE: %+v", ast.CTEs[1])
		}
	})

	t.Run("aggregations, GROUP BY, HAVING, CASE, arithmetic, parenthesized predicates", func(t *testing.T) {
		cases := []string{
			`SELECT state FROM orders GROUP BY state`,
			`SELECT COUNT(*) AS c, COUNT(DISTINCT state) AS ds, SUM(total) AS s, AVG(total) AS a, MIN(total) AS mn, MAX(total) AS mx FROM orders`,
			`SELECT state, SUM(CASE WHEN total >= 200 THEN total * 2 ELSE total / 2 END) AS weighted FROM orders GROUP BY state HAVING SUM(total) > 100 ORDER BY weighted DESC`,
			`SELECT CASE state WHEN 'OPEN' THEN 1 WHEN 'CLOSED' THEN 2 ELSE NULL END AS state_code, (total - 10) * 1.05 AS net FROM orders WHERE (total + 10) > 100 AND (total * 2) BETWEEN 100 AND 2000`,
			`SELECT -total AS neg_total, +total AS pos_total FROM orders WHERE (total - 50) IS NOT NULL`,
			`WITH probe (v) AS (SELECT 1 FROM DUAL) SELECT v FROM probe`,
			`SELECT COUNT(*) AS cnt FROM orders HAVING COUNT(*) > 0 ORDER BY cnt DESC`,
			`SELECT state, SUM(total) AS s FROM orders GROUP BY state ORDER BY SUM(total) DESC`,
		}
		for _, sql := range cases {
			if _, err := ParseOracleRestrictedSelect(sql); err != nil {
				t.Errorf("valid query failed to parse:\n%s\nerr: %v", sql, err)
			}
		}
	})
}

func TestParseOracleRestrictedSelectRejected(t *testing.T) {
	rejected := []struct {
		name string
		sql  string
	}{
		{"empty", "   -- only comment\n /* block */ "},
		{"insert", "INSERT INTO t(id) VALUES (1)"},
		{"update", "UPDATE t SET a = 1 WHERE id = 1"},
		{"delete", "DELETE FROM t WHERE id = 1"},
		{"merge", "MERGE INTO t USING s ON (t.id = s.id) WHEN MATCHED THEN UPDATE SET t.a = 1"},
		{"create", "CREATE TABLE t (id NUMBER)"},
		{"drop", "DROP TABLE t"},
		{"truncate", "TRUNCATE TABLE t"},
		{"alter", "ALTER SESSION SET CURRENT_SCHEMA = OTHER"},
		{"grant", "GRANT READ ON t TO u"},
		{"commit", "COMMIT"},
		{"rollback", "ROLLBACK"},
		{"set", "SET TRANSACTION READ WRITE"},
		{"explain", "EXPLAIN PLAN FOR SELECT 1 FROM DUAL"},
		{"plsql begin", "BEGIN NULL; END;"},
		{"plsql declare", "DECLARE x NUMBER; BEGIN x := 1; END;"},
		{"call", "CALL pkg.proc()"},
		{"exec", "EXEC pkg.proc"},
		{"with function", "WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM DUAL"},
		{"with procedure", "WITH PROCEDURE p IS BEGIN NULL; END; SELECT 1 FROM DUAL"},
		{"with recursive keyword", "WITH RECURSIVE c (n) AS (SELECT 1 FROM DUAL) SELECT n FROM c"},
		{"self recursive cte", "WITH c AS (SELECT id FROM c) SELECT id FROM c"},
		{"forward ref cte", "WITH a AS (SELECT id FROM b), b AS (SELECT id FROM orders) SELECT id FROM a"},
		{"duplicate cte name", "WITH a AS (SELECT 1 AS x FROM DUAL), a AS (SELECT 2 AS x FROM DUAL) SELECT x FROM a"},
		{"nested with in cte", "WITH a AS (WITH b AS (SELECT 1 AS x FROM DUAL) SELECT x FROM b) SELECT x FROM a"},
		{"cte search cycle", "WITH a AS (SELECT id FROM orders) SEARCH DEPTH FIRST BY id SET ord SELECT id FROM a"},
		{"cte materialized", "WITH a AS MATERIALIZED (SELECT id FROM orders) SELECT id FROM a"},
		{"cte unaliased expr", "WITH a AS (SELECT total + 1 FROM orders) SELECT * FROM a"},
		{"cte for update", "WITH a AS (SELECT id FROM orders FOR UPDATE) SELECT id FROM a"},
		{"for update", "SELECT * FROM orders FOR UPDATE"},
		{"for update nowait", "SELECT * FROM orders FOR UPDATE NOWAIT"},
		{"select into", "SELECT id INTO v_id FROM orders"},
		{"comma join", "SELECT * FROM a, b"},
		{"natural join", "SELECT * FROM a NATURAL JOIN b"},
		{"join using", "SELECT * FROM a JOIN b USING (id)"},
		{"cross join with on", "SELECT * FROM a CROSS JOIN b ON a.id = b.id"},
		{"inner join missing on", "SELECT * FROM a INNER JOIN b"},
		{"cross apply", "SELECT * FROM a CROSS APPLY b"},
		{"join dual", "SELECT a.id FROM a JOIN dual ON a.id = 1"},
		{"duplicate join alias", "SELECT o.id FROM orders o JOIN order_items o ON o.id = o.id"},
		{"self join no alias", "SELECT orders.id FROM orders JOIN orders ON orders.id = orders.id"},
		{"forward qualifier in on", "SELECT a.id FROM a JOIN b ON a.id = c.id JOIN c ON b.id = c.id"},
		{"flashback as of", "SELECT * FROM orders AS OF TIMESTAMP TIMESTAMP '2026-01-01 00:00:00'"},
		{"subquery in from", "SELECT * FROM (SELECT * FROM orders)"},
		{"subquery in where", "SELECT * FROM orders WHERE id IN (SELECT id FROM other)"},
		{"subquery in compare", "SELECT * FROM orders WHERE id = (SELECT MAX(id) FROM other)"},
		{"exists subquery", "SELECT * FROM orders WHERE EXISTS (SELECT 1 FROM other)"},
		{"subquery in select", "SELECT (SELECT 1 FROM DUAL) FROM orders"},
		{"union", "SELECT id FROM a UNION SELECT id FROM b"},
		{"minus", "SELECT id FROM a MINUS SELECT id FROM b"},
		{"intersect", "SELECT id FROM a INTERSECT SELECT id FROM b"},
		{"dblink from", "SELECT * FROM orders@remote_db"},
		{"dblink join", "SELECT a.id FROM a JOIN b@remote_db ON a.id = b.id"},
		{"dblink cte", "WITH c AS (SELECT id FROM orders@remote_db) SELECT id FROM c"},
		{"user function select", "SELECT pkg.evil_fn(id) FROM orders"},
		{"builtin disallowed function", "SELECT UPPER(state) FROM orders"},
		{"user function where", "SELECT id FROM orders WHERE pkg.evil_fn(id) = 1"},
		{"user function having", "SELECT state FROM orders GROUP BY state HAVING evil_fn(COUNT(*)) > 1"},
		{"user function case", "SELECT CASE WHEN evil_fn(id) = 1 THEN 1 ELSE 0 END FROM orders"},
		{"user function join on", "SELECT a.id FROM a JOIN b ON evil_fn(a.id) = b.id"},
		{"window function over", "SELECT SUM(total) OVER (PARTITION BY state) FROM orders"},
		{"agg in where", "SELECT id FROM orders WHERE COUNT(*) > 1"},
		{"agg in join on", "SELECT a.id FROM a JOIN b ON SUM(a.id) = b.id"},
		{"agg in group by", "SELECT state FROM orders GROUP BY COUNT(*)"},
		{"nested agg", "SELECT SUM(COUNT(*)) FROM orders"},
		{"sum star", "SELECT SUM(*) FROM orders"},
		{"count distinct star", "SELECT COUNT(DISTINCT *) FROM orders"},
		{"count empty", "SELECT COUNT() FROM orders"},
		{"sum multi arg", "SELECT SUM(a, b) FROM orders"},
		{"agg keep", "SELECT MAX(total) KEEP (DENSE_RANK FIRST ORDER BY id) FROM orders"},
		{"sequence nextval", "SELECT my_seq.NEXTVAL FROM DUAL"},
		{"sequence currval", "SELECT my_seq.CURRVAL FROM orders"},
		{"rownum", "SELECT * FROM orders WHERE ROWNUM <= 10"},
		{"sysdate", "SELECT SYSDATE FROM DUAL"},
		{"optimizer hint", "SELECT /*+ FULL(orders) */ * FROM orders"},
		{"sqlplus at", "@script.sql"},
		{"sqlplus slash", "SELECT 1 FROM DUAL\n/"},
		{"sqlplus slash after select", "SELECT total / 2 FROM orders\n/"},
		{"two statements", "SELECT 1 FROM DUAL; SELECT 1 FROM DUAL"},
		{"second statement dml", "SELECT 1 FROM DUAL; DELETE FROM orders"},
		{"mismatched qualifier", "SELECT x.id FROM orders o"},
		{"positional order by", "SELECT id FROM orders ORDER BY 1"},
		{"positional group by", "SELECT state FROM orders GROUP BY 1"},
		{"count with col", "SELECT id, COUNT(*) FROM orders"},
		{"count with order by", "SELECT COUNT(*) FROM orders ORDER BY id"},
		{"fetch zero", "SELECT * FROM orders FETCH FIRST 0 ROWS ONLY"},
		{"fetch percent", "SELECT * FROM orders FETCH FIRST 10 PERCENT ROWS ONLY"},
		{"fetch with ties", "SELECT * FROM orders FETCH FIRST 10 ROWS WITH TIES"},
		{"bind variable", "SELECT * FROM orders WHERE id = :1"},
		{"backtick ident", "SELECT `id` FROM orders"},
		{"equals null", "SELECT * FROM orders WHERE id = NULL"},
		{"case when null", "SELECT CASE state WHEN NULL THEN 1 ELSE 0 END FROM orders"},
		{"invalid date", "SELECT * FROM orders WHERE d = DATE '2026-02-30'"},
		{"invalid timestamp", "SELECT * FROM orders WHERE ts = TIMESTAMP '2026-01-01'"},
		{"unclosed string", "SELECT * FROM orders WHERE s = 'abc"},
		{"unclosed q quote", "SELECT * FROM orders WHERE s = q'[abc"},
		{"unclosed block comment", "SELECT /* unclosed FROM orders"},
		{"empty quoted ident", `SELECT "" FROM orders`},
		{"null byte", "SELECT 1 FROM DUAL\x00"},
		{"concat operator", "SELECT * FROM orders WHERE a = 'x' || 'y'"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := ParseOracleRestrictedSelect(tc.sql)
			if err == nil {
				t.Fatalf("expected error for %q, got AST %+v", tc.sql, ast)
			}
			var pe *OracleParseError
			if !errors.As(err, &pe) {
				t.Fatalf("expected *OracleParseError, got %T: %v", err, err)
			}
			if pe.Line < 1 || pe.Col < 1 {
				t.Fatalf("expected valid 1-based line/col, got line=%d col=%d (%v)", pe.Line, pe.Col, pe)
			}
		})
	}
}

func TestParseOracleRestrictedWhere(t *testing.T) {
	valid := []string{
		`"STATE" = 'OPEN'`,
		`("TOTAL" >= 100 AND "TOTAL" <= 500) OR "FLAG" IS NULL`,
		`id NOT IN (1, 2, 3) AND created BETWEEN DATE '2026-01-01' AND DATE '2026-12-31'`,
		`name LIKE 'A%' ESCAPE '\'`,
		`("TOTAL" * 2) > 100 AND CASE WHEN "STATE" = 'OPEN' THEN "TOTAL" ELSE 0 END >= 50`,
	}
	for _, f := range valid {
		expr, err := ParseOracleRestrictedWhere(f)
		if err != nil || expr == nil {
			t.Errorf("valid FilterWhere %q failed: %v", f, err)
		}
	}

	invalid := []string{
		``,
		`1 = 1`,
		`1 = 1 OR id = 5`,
		`COUNT(*) > 1`,
		`id = 1; DROP TABLE orders`,
		`id = 1 OR (SELECT 1 FROM DUAL) = 1`,
		`id IN (SELECT id FROM other)`,
		`EXISTS (SELECT 1 FROM other)`,
		`pkg.evil(id) = 1`,
		`my_seq.NEXTVAL = 1`,
		`id = NULL`,
		`id = 1 ORDER BY id`,
		`id = 1 UNION SELECT 1 FROM DUAL`,
		`id = :1`,
	}
	for _, f := range invalid {
		if expr, err := ParseOracleRestrictedWhere(f); err == nil {
			t.Errorf("unsafe FilterWhere %q unexpectedly parsed: %+v", f, expr)
		}
	}
}

func TestParseOracleNestedParenthesesBoundedBacktracking(t *testing.T) {
	// Finding #4: nested parenthesized CASE predicates (which double-visit at each level
	// if exprNodes were refunded on backtrack) and deeply nested parenthesized LHS expressions
	// must fail rapidly under monotonic exprNodes accounting instead of backtracking exponentially.
	nestedCase := "a = 1"
	for i := 0; i < 25; i++ {
		nestedCase = "(CASE WHEN " + nestedCase + " THEN 1 ELSE 0 END) = 1"
	}
	for _, sqlIn := range []string{
		"SELECT 1 FROM orders WHERE " + nestedCase,
		"SELECT 1 FROM orders WHERE " + strings.Repeat("(", 60) + "a + 1" + strings.Repeat(")", 60) + " > 0",
	} {
		start := time.Now()
		_, err := ParseOracleRestrictedSelect(sqlIn)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("expected deeply nested parenthesized predicate to exceed expression budget: %s", sqlIn)
		}
		var pe *OracleParseError
		if !errors.As(err, &pe) {
			t.Fatalf("expected *OracleParseError, got %T: %v", err, err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("parser took too long (%v) on deeply nested parentheses; monotonic node budget broken", elapsed)
		}
	}

	// Normal parenthesized value expressions and predicates must continue to parse.
	if _, err := ParseOracleRestrictedSelect(`SELECT (a + 1) FROM orders WHERE ((a + 1) > 10 AND (b = 2))`); err != nil {
		t.Fatalf("valid parenthesized expression/predicate failed: %v", err)
	}
}

func TestParseOracleDualShadowedByCTE(t *testing.T) {
	// Finding #9: CTE named DUAL shadows unqualified FROM/JOIN DUAL while SYS.DUAL stays DUAL probe.
	ast1, err := ParseOracleRestrictedSelect(`WITH "DUAL" (n) AS (SELECT 7 FROM SYS.DUAL) SELECT n FROM dual`)
	if err != nil {
		t.Fatalf("CTE named DUAL failed to parse: %v", err)
	}
	if len(ast1.CTEs) != 1 || !ast1.CTEs[0].Query.IsDual {
		t.Fatalf("expected CTE body to remain SYS.DUAL probe: %+v", ast1.CTEs)
	}
	if ast1.IsDual || ast1.Table == nil || ast1.Table.Table.Name != "DUAL" {
		t.Fatalf("expected main SELECT FROM dual to target CTE DUAL, got IsDual=%v Table=%+v", ast1.IsDual, ast1.Table)
	}

	ast2, err := ParseOracleRestrictedSelect(`WITH "DUAL" (n) AS (SELECT 7 FROM SYS.DUAL) SELECT o.order_id, d.n FROM orders o CROSS JOIN dual d`)
	if err != nil {
		t.Fatalf("JOIN to CTE named DUAL failed to parse: %v", err)
	}
	if len(ast2.Joins) != 1 || ast2.Joins[0].Table.Table.Name != "DUAL" {
		t.Fatalf("expected CROSS JOIN dual to reference CTE DUAL, got %+v", ast2.Joins)
	}

	ast3, err := ParseOracleRestrictedSelect(`WITH "DUAL" (n) AS (SELECT 7 FROM SYS.DUAL) SELECT 1 FROM SYS.DUAL`)
	if err != nil {
		t.Fatalf("explicit SYS.DUAL with CTE named DUAL failed to parse: %v", err)
	}
	if !ast3.IsDual {
		t.Fatalf("explicit SYS.DUAL must remain DUAL probe even when CTE named DUAL exists")
	}
}
