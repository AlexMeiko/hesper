package sqlsplit

import (
	"errors"
	"strings"
	"testing"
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

	t.Run("dual constant probes", func(t *testing.T) {
		for _, sql := range []string{
			`SELECT 1 FROM DUAL`,
			`SELECT 1 FROM SYS.DUAL;`,
			`SELECT 1 AS ok, 'hello' msg, -42.5 num, NULL n FROM dual FETCH FIRST 1 ROW ONLY`,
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
		{"with cte", "WITH x AS (SELECT 1 FROM DUAL) SELECT * FROM x"},
		{"with function", "WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM DUAL"},
		{"for update", "SELECT * FROM orders FOR UPDATE"},
		{"for update nowait", "SELECT * FROM orders FOR UPDATE NOWAIT"},
		{"select into", "SELECT id INTO v_id FROM orders"},
		{"join", "SELECT a.id FROM a JOIN b ON a.id = b.id"},
		{"comma join", "SELECT * FROM a, b"},
		{"subquery in from", "SELECT * FROM (SELECT * FROM orders)"},
		{"subquery in where", "SELECT * FROM orders WHERE id IN (SELECT id FROM other)"},
		{"exists subquery", "SELECT * FROM orders WHERE EXISTS (SELECT 1 FROM other)"},
		{"union", "SELECT id FROM a UNION SELECT id FROM b"},
		{"minus", "SELECT id FROM a MINUS SELECT id FROM b"},
		{"dblink", "SELECT * FROM orders@remote_db"},
		{"user function select", "SELECT pkg.evil_fn(id) FROM orders"},
		{"user function where", "SELECT id FROM orders WHERE pkg.evil_fn(id) = 1"},
		{"sequence nextval", "SELECT my_seq.NEXTVAL FROM DUAL"},
		{"rownum", "SELECT * FROM orders WHERE ROWNUM <= 10"},
		{"sysdate", "SELECT SYSDATE FROM DUAL"},
		{"optimizer hint", "SELECT /*+ FULL(orders) */ * FROM orders"},
		{"sqlplus at", "@script.sql"},
		{"sqlplus slash", "SELECT 1 FROM DUAL\n/"},
		{"two statements", "SELECT 1 FROM DUAL; SELECT 1 FROM DUAL"},
		{"second statement dml", "SELECT 1 FROM DUAL; DELETE FROM orders"},
		{"table alias with AS", "SELECT * FROM orders AS o"},
		{"mismatched qualifier", "SELECT x.id FROM orders o"},
		{"positional order by", "SELECT id FROM orders ORDER BY 1"},
		{"group by", "SELECT state FROM orders GROUP BY state"},
		{"count with col", "SELECT id, COUNT(*) FROM orders"},
		{"count with order by", "SELECT COUNT(*) FROM orders ORDER BY id"},
		{"fetch zero", "SELECT * FROM orders FETCH FIRST 0 ROWS ONLY"},
		{"fetch percent", "SELECT * FROM orders FETCH FIRST 10 PERCENT ROWS ONLY"},
		{"fetch with ties", "SELECT * FROM orders FETCH FIRST 10 ROWS WITH TIES"},
		{"bind variable", "SELECT * FROM orders WHERE id = :1"},
		{"backtick ident", "SELECT `id` FROM orders"},
		{"equals null", "SELECT * FROM orders WHERE id = NULL"},
		{"invalid date", "SELECT * FROM orders WHERE d = DATE '2026-02-30'"},
		{"invalid timestamp", "SELECT * FROM orders WHERE ts = TIMESTAMP '2026-01-01'"},
		{"unclosed string", "SELECT * FROM orders WHERE s = 'abc"},
		{"unclosed q quote", "SELECT * FROM orders WHERE s = q'[abc"},
		{"unclosed block comment", "SELECT /* unclosed FROM orders"},
		{"empty quoted ident", `SELECT "" FROM orders`},
		{"null byte", "SELECT 1 FROM DUAL\x00"},
		{"concat operator", "SELECT * FROM orders WHERE a = 'x' || 'y'"},
		{"arithmetic expr", "SELECT * FROM orders WHERE a = 1 + 2"},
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
		`id = 1; DROP TABLE orders`,
		`id = 1 OR (SELECT 1 FROM DUAL) = 1`,
		`pkg.evil(id) = 1`,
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
