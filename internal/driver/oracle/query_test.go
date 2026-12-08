package oracle

import (
	"context"
	"database/sql"
	sqlDriver "database/sql/driver"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

// assertSequentialPositionalBinds verifies that every :N bind placeholder outside
// quoted literals/identifiers appears strictly in left-to-right 1..len(args) order.
func assertSequentialPositionalBinds(t *testing.T, sqlText string, args []any) {
	t.Helper()
	var placeholders []int
	inSingle := false
	inDouble := false
	for i := 0; i < len(sqlText); i++ {
		ch := sqlText[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(sqlText) && sqlText[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			continue
		}
		if ch == '"' {
			inDouble = true
			continue
		}
		if ch == ':' && i+1 < len(sqlText) && sqlText[i+1] >= '0' && sqlText[i+1] <= '9' {
			j := i + 1
			for j < len(sqlText) && sqlText[j] >= '0' && sqlText[j] <= '9' {
				j++
			}
			n, err := strconv.Atoi(sqlText[i+1 : j])
			if err != nil {
				t.Fatalf("bad placeholder %q in %s: %v", sqlText[i:j], sqlText, err)
			}
			placeholders = append(placeholders, n)
			i = j - 1
		}
	}
	if len(placeholders) != len(args) {
		t.Fatalf("placeholder count %d (%v) != len(args) %d in SQL:\n%s", len(placeholders), placeholders, len(args), sqlText)
	}
	for i, n := range placeholders {
		if n != i+1 {
			t.Fatalf("non-sequential positional placeholder at index %d: got :%d want :%d (all=%v) in SQL:\n%s",
				i, n, i+1, placeholders, sqlText)
		}
	}
}

func makeTestOracleMeta(owner, name string, cols ...oracleColumnSpec) *oracleTableMeta {
	byName := make(map[string]int, len(cols))
	out := make([]oracleColumnSpec, len(cols))
	for i, c := range cols {
		classifyOracleColumn(&c)
		out[i] = c
		byName[c.Detail.Name] = i
	}
	return &oracleTableMeta{
		Owner:           owner,
		Name:            name,
		IsOrdinaryTable: true,
		Columns:         out,
		ColumnByName:    byName,
	}
}

func TestCompileRestrictedSelectExtensionsAndEdgeCases(t *testing.T) {
	longColName := strings.Repeat("X", 120)
	ordersMeta := makeTestOracleMeta("SALES", "ORDERS",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ORDER_ID", ColumnType: "NUMBER(18)", IsPrimaryKey: true}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "STATE", ColumnType: "VARCHAR2(32 CHAR)"}, BaseType: "VARCHAR2"},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TOTAL", ColumnType: "NUMBER(20,2)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 20, Valid: true}, Scale: sql.NullInt64{Int64: 2, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "c0", ColumnType: "VARCHAR2(16 CHAR)"}, BaseType: "VARCHAR2"},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: longColName, ColumnType: "VARCHAR2(16 CHAR)"}, BaseType: "VARCHAR2"},
	)
	itemsMeta := makeTestOracleMeta("SALES", "ORDER_ITEMS",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ITEM_ID", ColumnType: "NUMBER(18)", IsPrimaryKey: true}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ORDER_ID", ColumnType: "NUMBER(18)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "QTY", ColumnType: "NUMBER(10)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 10, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "UNIT_PRICE", ColumnType: "NUMBER(12,2)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 12, Valid: true}, Scale: sql.NullInt64{Int64: 2, Valid: true}},
	)
	lobMeta := makeTestOracleMeta("SALES", "WITH_LOB",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ID", ColumnType: "NUMBER(10)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 10, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "DOC", ColumnType: "CLOB"}, BaseType: "CLOB"},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "VIRT", ColumnType: "NUMBER"}, BaseType: "NUMBER", Virtual: true},
	)
	metas := map[oracleTableKey]*oracleTableMeta{
		{Owner: "SALES", Name: "ORDERS"}:      ordersMeta,
		{Owner: "SALES", Name: "ORDER_ITEMS"}: itemsMeta,
		{Owner: "SALES", Name: "WITH_LOB"}:    lobMeta,
	}

	t.Run("unaliased COUNT(*) with SELECT DISTINCT and ORDER BY COUNT(*) does not emit non-existent alias", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT DISTINCT COUNT(*) FROM "SALES"."ORDERS" ORDER BY COUNT(*)`)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		if strings.Contains(compiled.SQL, `AS "COUNT(*)"`) || strings.Contains(compiled.SQL, `ORDER BY "COUNT(*)"`) {
			t.Fatalf("must not emit or order by non-existent \"COUNT(*)\" alias: %s", compiled.SQL)
		}
		if !strings.Contains(compiled.SQL, `SELECT DISTINCT COUNT(*) FROM "SALES"."ORDERS" t_hesper ORDER BY COUNT(*) ASC`) {
			t.Fatalf("unexpected SQL: %s", compiled.SQL)
		}
		if len(compiled.Columns) != 1 || compiled.Columns[0].Name != "COUNT(*)" {
			t.Fatalf("unexpected column metadata: %+v", compiled.Columns)
		}
	})

	t.Run("unaliased empty string literal compiles with safe internal alias and non-empty ColumnMeta.Name", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT '' FROM "SALES"."ORDERS"`)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
		if err != nil {
			t.Fatalf("SELECT '' should compile cleanly, got: %v", err)
		}
		if !strings.Contains(compiled.SQL, `SELECT :1 AS "c1" FROM "SALES"."ORDERS" t_hesper`) {
			t.Fatalf("expected safe non-colliding internal alias (skipping real column c0), got: %s", compiled.SQL)
		}
		if len(compiled.Columns) != 1 || compiled.Columns[0].Name != "EXPR_1" {
			t.Fatalf("expected fallback ColumnMeta.Name EXPR_1, got %+v", compiled.Columns)
		}
	})

	t.Run("unaliased >128-byte literal and >128-byte aggregate label use short SQL alias avoiding ORA-00972", func(t *testing.T) {
		longLit := strings.Repeat("A", 150)
		astLit, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT '` + longLit + `' FROM "SALES"."ORDERS"`)
		if err != nil {
			t.Fatal(err)
		}
		compLit, err := compileRestrictedSelectWithCatalog(astLit, "SALES", metas)
		if err != nil {
			t.Fatalf("long literal SELECT failed: %v", err)
		}
		if strings.Contains(compLit.SQL, longLit) {
			t.Fatalf("SQL must bind long literal and never emit it as AS identifier: %s", compLit.SQL)
		}
		if len(compLit.Columns) != 1 || compLit.Columns[0].Name != longLit {
			t.Fatalf("ColumnMeta.Name mismatch: got len=%d", len(compLit.Columns[0].Name))
		}

		astAgg, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT DISTINCT COUNT(DISTINCT "` + longColName + `") FROM "SALES"."ORDERS" ORDER BY COUNT(DISTINCT "` + longColName + `") DESC`,
		)
		if err != nil {
			t.Fatal(err)
		}
		compAgg, err := compileRestrictedSelectWithCatalog(astAgg, "SALES", metas)
		if err != nil {
			t.Fatalf("long aggregate label SELECT failed: %v", err)
		}
		if strings.Contains(compAgg.SQL, `AS "COUNT(DISTINCT `) {
			t.Fatalf("must not emit >128-byte aggregate label as SQL AS identifier: %s", compAgg.SQL)
		}
		if !strings.Contains(compAgg.SQL, `AS "c1"`) || !strings.Contains(compAgg.SQL, `ORDER BY "c1" DESC`) {
			t.Fatalf("expected matching short internal alias in SELECT and ORDER BY, got: %s", compAgg.SQL)
		}
		if len(compAgg.Columns) != 1 || compAgg.Columns[0].Name != "COUNT(DISTINCT "+longColName+")" {
			t.Fatalf("unexpected ColumnMeta.Name: %+v", compAgg.Columns)
		}
	})

	t.Run("unaliased literal alongside quoted column c0 never collides on SQL alias", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT '', "c0" FROM "SALES"."ORDERS" ORDER BY "c0" ASC`)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		if strings.Count(compiled.SQL, `AS "c0"`) != 1 {
			t.Fatalf("alias \"c0\" must only be emitted once for real column c0: %s", compiled.SQL)
		}
		if !strings.Contains(compiled.SQL, `SELECT :1 AS "c1", t_hesper."c0" AS "c0"`) {
			t.Fatalf("unexpected SQL: %s", compiled.SQL)
		}
	})

	t.Run("CTE and JOIN compilation verifies every table and rejects LOB/virtual columns across tables", func(t *testing.T) {
		okSQL := `
WITH lines (oid, amt) AS (
	SELECT o."ORDER_ID", oi."QTY" * oi."UNIT_PRICE"
	FROM "SALES"."ORDERS" AS o
	INNER JOIN "SALES"."ORDER_ITEMS" oi ON o."ORDER_ID" = oi."ORDER_ID"
)
SELECT oid, SUM(amt) AS total_amt FROM lines GROUP BY oid HAVING SUM(amt) > 10 ORDER BY total_amt DESC
`
		ast, err := sqlsplit.ParseOracleRestrictedSelect(okSQL)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
		if err != nil {
			t.Fatalf("CTE+JOIN compile failed: %v", err)
		}
		if !strings.Contains(compiled.SQL, `WITH cte_h0 ("OID", "AMT") AS (`) ||
			!strings.Contains(compiled.SQL, `INNER JOIN "SALES"."ORDER_ITEMS"`) ||
			!strings.Contains(compiled.SQL, `ORDER BY "TOTAL_AMT" DESC`) {
			t.Fatalf("unexpected CTE+JOIN SQL: %s", compiled.SQL)
		}

		for _, badSQL := range []string{
			`SELECT o."ORDER_ID", w."DOC" FROM "SALES"."ORDERS" o JOIN "SALES"."WITH_LOB" w ON o."ORDER_ID" = w."ID"`,
			`SELECT o."ORDER_ID" FROM "SALES"."ORDERS" o JOIN "SALES"."WITH_LOB" w ON o."ORDER_ID" = w."VIRT"`,
			`SELECT * FROM "SALES"."ORDERS" o JOIN "SALES"."WITH_LOB" w ON o."ORDER_ID" = w."ID"`,
			`WITH bad AS (SELECT "ID", "DOC" FROM "SALES"."WITH_LOB") SELECT "ID" FROM bad`,
		} {
			badAST, err := sqlsplit.ParseOracleRestrictedSelect(badSQL)
			if err != nil {
				t.Fatalf("parse failed for %s: %v", badSQL, err)
			}
			if _, err := compileRestrictedSelectWithCatalog(badAST, "SALES", metas); err == nil {
				t.Fatalf("expected ErrUnsupported for LOB/virtual column in %s", badSQL)
			} else {
				requireCode(t, err, dto.ErrUnsupported)
			}
		}
	})
}

func TestFormatOracleSequenceComment(t *testing.T) {
	got := formatOracleSequenceComment("1", "9999999999999999999999999999", "10", "n", "20", "100")
	want := "min=1, max=9999999999999999999999999999, inc=10, cache=20, cycle=N, last=100"
	if got != want {
		t.Fatalf("formatOracleSequenceComment = %q, want %q", got, want)
	}
}

func TestCompileRestrictedSelectCodeRabbitRegressions(t *testing.T) {
	ordersMeta := makeTestOracleMeta("SALES", "ORDERS",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ORDER_ID", ColumnType: "NUMBER(18)", IsPrimaryKey: true}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "STATE", ColumnType: "VARCHAR2(32 CHAR)"}, BaseType: "VARCHAR2"},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TOTAL", ColumnType: "NUMBER(20,2)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 20, Valid: true}, Scale: sql.NullInt64{Int64: 2, Valid: true}},
	)
	itemsMeta := makeTestOracleMeta("SALES", "ORDER_ITEMS",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ITEM_ID", ColumnType: "NUMBER(18)", IsPrimaryKey: true}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ORDER_ID", ColumnType: "NUMBER(18)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "QTY", ColumnType: "NUMBER(10)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 10, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
	)
	temporalMeta := makeTestOracleMeta("SALES", "TEMPORAL",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ID", ColumnType: "NUMBER(10)", IsPrimaryKey: true}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 10, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "STATE", ColumnType: "VARCHAR2(16 CHAR)"}, BaseType: "VARCHAR2"},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "DT_COL", ColumnType: "DATE"}, BaseType: "DATE"},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TS0_COL", ColumnType: "TIMESTAMP(0)"}, BaseType: "TIMESTAMP(0)", Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TS9_COL", ColumnType: "TIMESTAMP(9)"}, BaseType: "TIMESTAMP(9)", Scale: sql.NullInt64{Int64: 9, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TSTZ_COL", ColumnType: "TIMESTAMP(6) WITH TIME ZONE"}, BaseType: "TIMESTAMP(6) WITH TIME ZONE", Scale: sql.NullInt64{Int64: 6, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TSLTZ_COL", ColumnType: "TIMESTAMP(3) WITH LOCAL TIME ZONE"}, BaseType: "TIMESTAMP(3) WITH LOCAL TIME ZONE", Scale: sql.NullInt64{Int64: 3, Valid: true}},
	)
	metas := map[oracleTableKey]*oracleTableMeta{
		{Owner: "SALES", Name: "ORDERS"}:      ordersMeta,
		{Owner: "SALES", Name: "ORDER_ITEMS"}: itemsMeta,
		{Owner: "SALES", Name: "TEMPORAL"}:    temporalMeta,
	}

	mustNumStr := func(t *testing.T, v any) string {
		t.Helper()
		num, ok := v.(oraTypes.Number)
		if !ok {
			t.Fatalf("expected oraTypes.Number, got %T (%#v)", v, v)
		}
		s, err := num.String()
		if err != nil {
			t.Fatalf("num.String: %v", err)
		}
		return s
	}

	t.Run("positional binds stay strictly sequential across SELECT, JOIN ON, WHERE, ORDER BY, OFFSET, FETCH", func(t *testing.T) {
		sqlIn := `SELECT o."ORDER_ID" + 10 AS "SHIFTED"
			FROM "SALES"."ORDERS" o
			INNER JOIN "SALES"."ORDER_ITEMS" i ON o."ORDER_ID" = i."ORDER_ID" + 2
			WHERE o."STATE" = 'OPEN'
			ORDER BY o."ORDER_ID" + 3 ASC
			OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY`
		ast, err := sqlsplit.ParseOracleRestrictedSelect(sqlIn)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, compiled.SQL, compiled.Args)
		if len(compiled.Args) != 6 {
			t.Fatalf("expected 6 args, got %d: %#v", len(compiled.Args), compiled.Args)
		}
		if mustNumStr(t, compiled.Args[0]) != "10" ||
			mustNumStr(t, compiled.Args[1]) != "2" ||
			compiled.Args[2] != "OPEN" ||
			mustNumStr(t, compiled.Args[3]) != "3" ||
			compiled.Args[4] != int64(0) ||
			compiled.Args[5] != int64(5) {
			t.Fatalf("unexpected positional bind order: %#v\nSQL: %s", compiled.Args, compiled.SQL)
		}
	})

	t.Run("projected DATE, TIMESTAMP, TSLTZ, and TSTZ expressions with binds never duplicate placeholders", func(t *testing.T) {
		cases := []struct {
			name     string
			sql      string
			wantArgs int
			contains string
		}{
			{
				name:     "DUAL DATE literal",
				sql:      `SELECT DATE '2026-01-15' FROM DUAL`,
				wantArgs: 1,
				contains: `LTRIM(TO_CHAR(TO_DATE(:1, 'YYYY-MM-DD', 'NLS_CALENDAR=GREGORIAN'), 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN'))`,
			},
			{
				name:     "DUAL TIMESTAMP literal",
				sql:      `SELECT TIMESTAMP '2026-06-15 08:09:10.123' FROM DUAL`,
				wantArgs: 1,
				contains: `LTRIM(TO_CHAR(TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF9', 'NLS_CALENDAR=GREGORIAN'), 'SYYYY-MM-DD HH24:MI:SS.FF3', 'NLS_CALENDAR=GREGORIAN'))`,
			},
			{
				name:     "DATE plus numeric literal",
				sql:      `SELECT "DT_COL" + 1 FROM "SALES"."TEMPORAL"`,
				wantArgs: 1,
				contains: `LTRIM(TO_CHAR((t_hesper."DT_COL" + :1), 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN'))`,
			},
			{
				name:     "CASE returning TSLTZ with bound condition",
				sql:      `SELECT CASE WHEN "STATE" = 'OPEN' THEN "TSLTZ_COL" ELSE NULL END FROM "SALES"."TEMPORAL"`,
				wantArgs: 2,
				contains: `SESSIONTIMEZONE`,
			},
			{
				name:     "CASE returning TSTZ with bound condition",
				sql:      `SELECT CASE WHEN "STATE" = 'OPEN' THEN "TSTZ_COL" ELSE NULL END FROM "SALES"."TEMPORAL"`,
				wantArgs: 4,
				contains: `TZH:TZM TZR`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ast, err := sqlsplit.ParseOracleRestrictedSelect(tc.sql)
				if err != nil {
					t.Fatalf("parse failed: %v", err)
				}
				compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
				if err != nil {
					t.Fatalf("compile failed: %v", err)
				}
				assertSequentialPositionalBinds(t, compiled.SQL, compiled.Args)
				if len(compiled.Args) != tc.wantArgs {
					t.Fatalf("want %d args, got %d (%#v)\nSQL: %s", tc.wantArgs, len(compiled.Args), compiled.Args, compiled.SQL)
				}
				if !strings.Contains(compiled.SQL, tc.contains) {
					t.Fatalf("SQL missing %q:\n%s", tc.contains, compiled.SQL)
				}
			})
		}
	})

	t.Run("literal-bearing GROUP BY expressions lift into inner derived view preventing ORA-00979", func(t *testing.T) {
		sql1 := `SELECT "TOTAL" + 1 AS "BUCKET", COUNT(*) AS "CNT" FROM "SALES"."ORDERS" GROUP BY "TOTAL" + 1 ORDER BY "TOTAL" + 1 ASC`
		ast1, err := sqlsplit.ParseOracleRestrictedSelect(sql1)
		if err != nil {
			t.Fatal(err)
		}
		comp1, err := compileRestrictedSelectWithCatalog(ast1, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, comp1.SQL, comp1.Args)
		if len(comp1.Args) != 1 {
			t.Fatalf("lifted GROUP BY should bind literal once, got %d args: %s", len(comp1.Args), comp1.SQL)
		}
		if !strings.Contains(comp1.SQL, `FROM (SELECT (t_hesper."TOTAL" + :1) AS "g0" FROM "SALES"."ORDERS" t_hesper) t_g0 GROUP BY t_g0."g0" ORDER BY t_g0."g0" ASC`) {
			t.Fatalf("unexpected lifted GROUP BY SQL:\n%s", comp1.SQL)
		}

		sql2 := `SELECT COUNT(*) + 10 AS "C", "ORDERS"."TOTAL" + 1 AS "B", SUM("ORDER_ITEMS"."QTY") AS "Q"
			FROM "SALES"."ORDERS"
			INNER JOIN "SALES"."ORDER_ITEMS" ON "ORDERS"."ORDER_ID" = "ORDER_ITEMS"."ORDER_ID" + 0
			WHERE "ORDERS"."STATE" = 'OPEN'
			GROUP BY "TOTAL" + 1
			HAVING SUM("ORDER_ITEMS"."QTY") > 1
			ORDER BY "TOTAL" + 1 DESC
			FETCH FIRST 5 ROWS ONLY`
		ast2, err := sqlsplit.ParseOracleRestrictedSelect(sql2)
		if err != nil {
			t.Fatal(err)
		}
		comp2, err := compileRestrictedSelectWithCatalog(ast2, "SALES", metas)
		if err != nil {
			t.Fatalf("complex lifted GROUP BY compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, comp2.SQL, comp2.Args)
		if len(comp2.Args) != 6 {
			t.Fatalf("expected 6 sequential binds, got %d: %#v\nSQL: %s", len(comp2.Args), comp2.Args, comp2.SQL)
		}
		if !strings.Contains(comp2.SQL, `GROUP BY t_g0."g0" HAVING SUM(t_g0."u0") > :5 ORDER BY t_g0."g0" DESC FETCH NEXT :6 ROWS ONLY`) {
			t.Fatalf("unexpected complex lifted SQL:\n%s", comp2.SQL)
		}
	})

	t.Run("TIMESTAMP subtraction infers INTERVAL DAY TO SECOND while DATE-DATE and TIMESTAMP-NUMBER stay numeric/DATE", func(t *testing.T) {
		for _, tc := range []struct {
			sql      string
			wantType string
			wantKind dto.ValueKind
			wantFrag string
		}{
			{`SELECT "TS9_COL" - "TS0_COL" FROM "SALES"."TEMPORAL"`, "INTERVAL DAY TO SECOND", dto.KindString, `TO_CHAR((t_hesper."TS9_COL" - t_hesper."TS0_COL"))`},
			{`SELECT "TS9_COL" - "DT_COL" FROM "SALES"."TEMPORAL"`, "INTERVAL DAY TO SECOND", dto.KindString, `TO_CHAR((t_hesper."TS9_COL" - t_hesper."DT_COL"))`},
			{`SELECT "TS9_COL" - 1 FROM "SALES"."TEMPORAL"`, "DATE", dto.KindDateTime, `LTRIM(TO_CHAR((t_hesper."TS9_COL" - :1)`},
			{`SELECT "DT_COL" - "DT_COL" FROM "SALES"."TEMPORAL"`, "NUMBER", dto.KindDecimal, `(t_hesper."DT_COL" - t_hesper."DT_COL")`},
		} {
			ast, err := sqlsplit.ParseOracleRestrictedSelect(tc.sql)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.sql, err)
			}
			compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
			if err != nil {
				t.Fatalf("compile %s: %v", tc.sql, err)
			}
			assertSequentialPositionalBinds(t, compiled.SQL, compiled.Args)
			if len(compiled.Columns) != 1 || compiled.Columns[0].DatabaseType != tc.wantType || compiled.Columns[0].Kind != tc.wantKind {
				t.Fatalf("for %s got col=%+v, want type=%s kind=%s", tc.sql, compiled.Columns, tc.wantType, tc.wantKind)
			}
			if !strings.Contains(compiled.SQL, tc.wantFrag) {
				t.Fatalf("for %s SQL missing %q:\n%s", tc.sql, tc.wantFrag, compiled.SQL)
			}
		}
	})

	t.Run("colliding projected output aliases deduplicate SQL AS identifiers while preserving ColumnMeta.Name", func(t *testing.T) {
		for _, sqlIn := range []string{
			`SELECT o."ORDER_ID", i."ORDER_ID" FROM "SALES"."ORDERS" o INNER JOIN "SALES"."ORDER_ITEMS" i ON o."ORDER_ID" = i."ORDER_ID" ORDER BY o."ORDER_ID" ASC FETCH FIRST 1 ROW ONLY`,
			`SELECT * FROM "SALES"."ORDERS" o INNER JOIN "SALES"."ORDER_ITEMS" i ON o."ORDER_ID" = i."ORDER_ID" FETCH FIRST 1 ROW ONLY`,
		} {
			ast, err := sqlsplit.ParseOracleRestrictedSelect(sqlIn)
			if err != nil {
				t.Fatal(err)
			}
			compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
			if err != nil {
				t.Fatalf("compile failed for %s: %v", sqlIn, err)
			}
			assertSequentialPositionalBinds(t, compiled.SQL, compiled.Args)
			if strings.Count(compiled.SQL, `AS "ORDER_ID"`) != 1 {
				t.Fatalf("SQL must emit AS \"ORDER_ID\" only once to avoid ORA-00918 under FETCH:\n%s", compiled.SQL)
			}
			orderIDCount := 0
			for _, col := range compiled.Columns {
				if col.Name == "ORDER_ID" {
					orderIDCount++
				}
			}
			if orderIDCount != 2 {
				t.Fatalf("ColumnMeta must preserve both ORDER_ID names, got %+v", compiled.Columns)
			}
		}

		dualAST, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT 1 AS "X", 2 AS "X" FROM DUAL FETCH FIRST 1 ROW ONLY`)
		if err != nil {
			t.Fatal(err)
		}
		dualComp, err := compileRestrictedSelectWithCatalog(dualAST, "SALES", metas)
		if err != nil {
			t.Fatalf("DUAL duplicate alias compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, dualComp.SQL, dualComp.Args)
		if strings.Count(dualComp.SQL, `AS "X"`) != 1 {
			t.Fatalf("DUAL SQL must deduplicate colliding AS \"X\" alias:\n%s", dualComp.SQL)
		}
		if len(dualComp.Columns) != 2 || dualComp.Columns[0].Name != "X" || dualComp.Columns[1].Name != "X" {
			t.Fatalf("unexpected DUAL columns: %+v", dualComp.Columns)
		}
	})

	t.Run("DISTINCT ORDER BY canonicalization normalizes qualified vs unqualified same-entry columns and distinguishes join sides", func(t *testing.T) {
		okAST, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT DISTINCT "ORDER_ID" + 1 AS x FROM "SALES"."ORDERS" ORDER BY "ORDERS"."ORDER_ID" + 1`,
		)
		if err != nil {
			t.Fatal(err)
		}
		okComp, err := compileRestrictedSelectWithCatalog(okAST, "SALES", metas)
		if err != nil {
			t.Fatalf("same-column qualified DISTINCT ORDER BY should compile: %v", err)
		}
		assertSequentialPositionalBinds(t, okComp.SQL, okComp.Args)
		if len(okComp.Args) != 1 || !strings.Contains(okComp.SQL, `ORDER BY "X" ASC`) {
			t.Fatalf("expected alias reuse with single bind, got SQL=%s args=%#v", okComp.SQL, okComp.Args)
		}

		badAST, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT DISTINCT o."ORDER_ID" + 1 AS x FROM "SALES"."ORDERS" o INNER JOIN "SALES"."ORDER_ITEMS" i ON o."ORDER_ID" = i."ORDER_ID" ORDER BY i."ORDER_ID" + 1`,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := compileRestrictedSelectWithCatalog(badAST, "SALES", metas); err == nil {
			t.Fatal("different join side in DISTINCT ORDER BY must fail")
		} else {
			requireCode(t, err, dto.ErrInvalidArgument)
		}
	})

	t.Run("CTE named DUAL resolves to CTE while explicit SYS.DUAL stays DUAL probe", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`WITH "DUAL" (n) AS (SELECT 7 FROM SYS.DUAL) SELECT n FROM dual`)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		compiled, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, compiled.SQL, compiled.Args)
		if !strings.Contains(compiled.SQL, `WITH cte_h0 ("N") AS (SELECT :1 AS "c0" FROM SYS.DUAL) SELECT t_h0."N" AS "N" FROM cte_h0 t_h0`) {
			t.Fatalf("unexpected DUAL CTE SQL:\n%s", compiled.SQL)
		}
	})

	t.Run("SELECT DISTINCT on temporal columns runs DISTINCT, ORDER BY, and FETCH natively in t_fmt before formatting", func(t *testing.T) {
		sql1 := `SELECT DISTINCT t."TSTZ_COL" FROM "SALES"."TEMPORAL" t ORDER BY t."TSTZ_COL" ASC FETCH FIRST 1 ROW ONLY`
		ast1, err := sqlsplit.ParseOracleRestrictedSelect(sql1)
		if err != nil {
			t.Fatal(err)
		}
		comp1, err := compileRestrictedSelectWithCatalog(ast1, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, comp1.SQL, comp1.Args)
		if !strings.Contains(comp1.SQL, `FROM (SELECT DISTINCT t_hesper."TSTZ_COL" AS "d0" FROM "SALES"."TEMPORAL" t_hesper ORDER BY "d0" ASC FETCH NEXT :1 ROWS ONLY) t_fmt ORDER BY t_fmt."d0" ASC`) {
			t.Fatalf("expected native DISTINCT/ORDER BY/FETCH inside t_fmt and native outer ORDER BY:\n%s", comp1.SQL)
		}
		if !strings.Contains(comp1.SQL, `TO_CHAR(t_fmt."d0", 'SYYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM TZR'`) {
			t.Fatalf("expected outer TO_CHAR formatting over t_fmt.\"d0\":\n%s", comp1.SQL)
		}

		sql2 := `SELECT DISTINCT "DT_COL" + 1 AS "D", "STATE" FROM "SALES"."TEMPORAL" ORDER BY "D" DESC NULLS LAST OFFSET 1 ROWS FETCH NEXT 2 ROWS ONLY`
		ast2, err := sqlsplit.ParseOracleRestrictedSelect(sql2)
		if err != nil {
			t.Fatal(err)
		}
		comp2, err := compileRestrictedSelectWithCatalog(ast2, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, comp2.SQL, comp2.Args)
		if len(comp2.Args) != 3 {
			t.Fatalf("want 3 sequential binds, got %d: %#v\nSQL: %s", len(comp2.Args), comp2.Args, comp2.SQL)
		}
		if !strings.Contains(comp2.SQL, `ORDER BY "d0" DESC NULLS LAST OFFSET :2 ROWS FETCH NEXT :3 ROWS ONLY) t_fmt ORDER BY t_fmt."d0" DESC NULLS LAST`) {
			t.Fatalf("unexpected wrapped DISTINCT OFFSET/FETCH SQL:\n%s", comp2.SQL)
		}

		sql3 := `SELECT DISTINCT CASE WHEN "STATE" = 'OPEN' THEN "TSTZ_COL" ELSE NULL END AS "TS" FROM "SALES"."TEMPORAL" ORDER BY "TS" ASC`
		ast3, err := sqlsplit.ParseOracleRestrictedSelect(sql3)
		if err != nil {
			t.Fatal(err)
		}
		comp3, err := compileRestrictedSelectWithCatalog(ast3, "SALES", metas)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, comp3.SQL, comp3.Args)
		if len(comp3.Args) != 1 || comp3.Args[0] != "OPEN" {
			t.Fatalf("expected single bind for wrapped DISTINCT CASE TSTZ, got %#v\nSQL: %s", comp3.Args, comp3.SQL)
		}
	})

	t.Run("CASE chooses largest TimestampScale across all branches regardless of branch order", func(t *testing.T) {
		for _, sqlIn := range []string{
			`SELECT CASE WHEN "ID" = 1 THEN "TS0_COL" ELSE "TS9_COL" END FROM "SALES"."TEMPORAL"`,
			`SELECT CASE WHEN "ID" = 1 THEN "TS9_COL" ELSE "TS0_COL" END FROM "SALES"."TEMPORAL"`,
			`SELECT CASE WHEN "ID" = 1 THEN "DT_COL" ELSE "TS9_COL" END FROM "SALES"."TEMPORAL"`,
		} {
			ast, err := sqlsplit.ParseOracleRestrictedSelect(sqlIn)
			if err != nil {
				t.Fatalf("parse %s: %v", sqlIn, err)
			}
			comp, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
			if err != nil {
				t.Fatalf("compile %s: %v", sqlIn, err)
			}
			assertSequentialPositionalBinds(t, comp.SQL, comp.Args)
			if !strings.Contains(comp.SQL, `HH24:MI:SS.FF9`) {
				t.Fatalf("expected FF9 fractional timestamp formatting for %s, got:\n%s", sqlIn, comp.SQL)
			}
		}
	})

	t.Run("unresolved column refs never collide with resolved COL(0:...) keys in lifted GROUP BY", func(t *testing.T) {
		badSQL := `SELECT "0"."TOTAL" + 1, COUNT(*) FROM "SALES"."ORDERS" o CROSS JOIN "SALES"."ORDER_ITEMS" "0" GROUP BY o."TOTAL" + 1`
		ast, err := sqlsplit.ParseOracleRestrictedSelect(badSQL)
		if err != nil {
			t.Fatalf("parse %s: %v", badSQL, err)
		}
		if _, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas); err == nil {
			t.Fatalf("invalid column ref %s must fail instead of colliding with lifted GROUP BY key", badSQL)
		} else {
			requireCode(t, err, dto.ErrInvalidArgument)
		}

		// Also directly verify canonicalValueExprKey assigns a distinct UNRESOLVED_COL prefix.
		scope := newSingleTableScope(ordersMeta, false)
		resolvedKey := canonicalValueExprKey(&sqlsplit.OracleColRefExpr{
			Ref: sqlsplit.OracleColRef{Column: sqlsplit.OracleIdent{Name: "ORDER_ID"}},
		}, scope)
		unresolvedKey := canonicalValueExprKey(&sqlsplit.OracleColRefExpr{
			Ref: sqlsplit.OracleColRef{
				Qualifier: sqlsplit.OracleIdent{Name: "0", Quoted: true},
				Column:    sqlsplit.OracleIdent{Name: "ORDER_ID"},
			},
		}, scope)
		if resolvedKey == unresolvedKey || !strings.HasPrefix(unresolvedKey, "UNRESOLVED_COL(") {
			t.Fatalf("unresolved ref must not collide with resolved key: resolved=%q unresolved=%q", resolvedKey, unresolvedKey)
		}
	})

	t.Run("length-prefixed canonical expression keys are strictly injective for IN lists and literals", func(t *testing.T) {
		astA, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT CASE WHEN "STATE" IN ('A', 'B') THEN 1 ELSE 0 END FROM "SALES"."ORDERS"`)
		if err != nil {
			t.Fatal(err)
		}
		astB, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT CASE WHEN "STATE" IN ('A),LIT(2:1:B') THEN 1 ELSE 0 END FROM "SALES"."ORDERS"`)
		if err != nil {
			t.Fatal(err)
		}
		scope := newSingleTableScope(ordersMeta, false)
		keyA := canonicalValueExprKey(astA.Items[0].Expr, scope)
		keyB := canonicalValueExprKey(astB.Items[0].Expr, scope)
		if keyA == keyB {
			t.Fatalf("canonicalValueExprKey collision detected: both produced %q", keyA)
		}

		badDistinct, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT DISTINCT CASE WHEN "STATE" IN ('A', 'B') THEN 1 ELSE 0 END AS "F" FROM "SALES"."ORDERS" ORDER BY CASE WHEN "STATE" IN ('A),LIT(2:1:B') THEN 1 ELSE 0 END`,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := compileRestrictedSelectWithCatalog(badDistinct, "SALES", metas); err == nil {
			t.Fatal("distinct ORDER BY with crafted IN literal must not match different IN list")
		} else {
			requireCode(t, err, dto.ErrInvalidArgument)
		}
	})

	t.Run("SELECT DISTINCT ORDER BY matches canonical expressions and rejects mismatched bound literals", func(t *testing.T) {
		for _, badSQL := range []string{
			// Wrapped temporal DISTINCT: mismatched literal in CASE must NOT match via :1 placeholder raw SQL.
			`SELECT DISTINCT CASE WHEN "ID" = 1 THEN "DT_COL" ELSE NULL END AS "D" FROM "SALES"."TEMPORAL" ORDER BY CASE WHEN "ID" = 2 THEN "DT_COL" ELSE NULL END`,
			// Unwrapped non-temporal DISTINCT: mismatched literal in CASE must also be rejected.
			`SELECT DISTINCT CASE WHEN "ID" = 1 THEN "STATE" ELSE NULL END AS "S" FROM "SALES"."TEMPORAL" ORDER BY CASE WHEN "ID" = 2 THEN "STATE" ELSE NULL END`,
		} {
			ast, err := sqlsplit.ParseOracleRestrictedSelect(badSQL)
			if err != nil {
				t.Fatalf("parse %s: %v", badSQL, err)
			}
			if _, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas); err == nil {
				t.Fatalf("expected ErrInvalidArgument for mismatched literal in DISTINCT ORDER BY: %s", badSQL)
			} else {
				requireCode(t, err, dto.ErrInvalidArgument)
			}
		}

		// Matching CASE (with qualified vs unqualified same column) succeeds with single bind.
		matchAST, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT DISTINCT CASE WHEN "ID" = 1 THEN "DT_COL" ELSE NULL END AS "D" FROM "SALES"."TEMPORAL" ORDER BY CASE WHEN "TEMPORAL"."ID" = 1 THEN "DT_COL" ELSE NULL END ASC`,
		)
		if err != nil {
			t.Fatal(err)
		}
		matchComp, err := compileRestrictedSelectWithCatalog(matchAST, "SALES", metas)
		if err != nil {
			t.Fatalf("matching CASE in wrapped DISTINCT ORDER BY should compile: %v", err)
		}
		assertSequentialPositionalBinds(t, matchComp.SQL, matchComp.Args)
		if len(matchComp.Args) != 1 || !strings.Contains(matchComp.SQL, `ORDER BY "d0" ASC) t_fmt ORDER BY t_fmt."d0" ASC`) {
			t.Fatalf("unexpected matching CASE SQL: %s args=%#v", matchComp.SQL, matchComp.Args)
		}

		// Preserves explicit alias and unaliased base column ordering in wrapped and unwrapped DISTINCT.
		for _, tc := range []struct {
			sql      string
			wantFrag string
		}{
			{
				sql:      `SELECT DISTINCT "DT_COL" AS "X" FROM "SALES"."TEMPORAL" ORDER BY "DT_COL" ASC`,
				wantFrag: `ORDER BY "d0" ASC) t_fmt ORDER BY t_fmt."d0" ASC`,
			},
			{
				sql:      `SELECT DISTINCT "DT_COL" AS "X" FROM "SALES"."TEMPORAL" ORDER BY "X" DESC`,
				wantFrag: `ORDER BY "d0" DESC) t_fmt ORDER BY t_fmt."d0" DESC`,
			},
			{
				sql:      `SELECT DISTINCT "ORDER_ID" AS "X" FROM "SALES"."ORDERS" ORDER BY "ORDER_ID" ASC`,
				wantFrag: `ORDER BY "X" ASC`,
			},
		} {
			ast, err := sqlsplit.ParseOracleRestrictedSelect(tc.sql)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.sql, err)
			}
			comp, err := compileRestrictedSelectWithCatalog(ast, "SALES", metas)
			if err != nil {
				t.Fatalf("compile %s: %v", tc.sql, err)
			}
			assertSequentialPositionalBinds(t, comp.SQL, comp.Args)
			if !strings.Contains(comp.SQL, tc.wantFrag) {
				t.Fatalf("SQL for %s missing %q:\n%s", tc.sql, tc.wantFrag, comp.SQL)
			}
		}
	})
}

type scriptedOracleQueryStep struct {
	wantSubstr string
	wantArgs   int
	cols       []string
	rows       [][]sqlDriver.Value
}

type scriptedOracleConnector struct {
	steps []scriptedOracleQueryStep
	idx   int
}

func (c *scriptedOracleConnector) Connect(context.Context) (sqlDriver.Conn, error) { return c, nil }
func (c *scriptedOracleConnector) Driver() sqlDriver.Driver                       { return nil }
func (c *scriptedOracleConnector) Prepare(string) (sqlDriver.Stmt, error)         { return nil, io.EOF }
func (c *scriptedOracleConnector) Close() error                                   { return nil }
func (c *scriptedOracleConnector) Begin() (sqlDriver.Tx, error)                   { return nil, io.EOF }

func (c *scriptedOracleConnector) QueryContext(_ context.Context, query string, args []sqlDriver.NamedValue) (sqlDriver.Rows, error) {
	if c.idx >= len(c.steps) {
		return nil, fmt.Errorf("unexpected extra query %d: %s", c.idx, query)
	}
	step := c.steps[c.idx]
	c.idx++
	if step.wantSubstr != "" && !strings.Contains(query, step.wantSubstr) {
		return nil, fmt.Errorf("step %d query %q missing %q", c.idx-1, query, step.wantSubstr)
	}
	if step.wantArgs >= 0 && len(args) != step.wantArgs {
		return nil, fmt.Errorf("step %d got %d args, want %d", c.idx-1, len(args), step.wantArgs)
	}
	return &scriptedOracleRows{cols: step.cols, rows: step.rows}, nil
}

type scriptedOracleRows struct {
	cols []string
	rows [][]sqlDriver.Value
	pos  int
}

func (r *scriptedOracleRows) Columns() []string { return r.cols }
func (r *scriptedOracleRows) Close() error      { return nil }
func (r *scriptedOracleRows) Next(dest []sqlDriver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.pos])
	r.pos++
	return nil
}

func TestReadMViewBodyConcurrentOversizeAndDelete(t *testing.T) {
	t.Run("concurrent oversized replacement preserves ORA-20001 without transferring LONG", func(t *testing.T) {
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{wantSubstr: "SELECT query_len FROM SYS.ALL_MVIEWS", wantArgs: 2, cols: []string{"QUERY_LEN"}, rows: [][]sqlDriver.Value{{int64(50)}}},
				{wantSubstr: "AND query_len >= 1 AND query_len <= :3", wantArgs: 3, cols: []string{"QUERY_LEN", "QUERY", "LANG"}, rows: nil},
				{wantSubstr: "SELECT query_len FROM SYS.ALL_MVIEWS", wantArgs: 2, cols: []string{"QUERY_LEN"}, rows: [][]sqlDriver.Value{{int64(500000)}}},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		_, err = c.readMViewBody(t.Context(), "SALES", "MV_BIG", 1024)
		ae := requireCode(t, err, dto.ErrUnsupported)
		if ae.Detail != "ORA-20001" {
			t.Fatalf("want ORA-20001 detail on concurrent oversize, got %+v", ae)
		}
		if sc.idx != len(sc.steps) {
			t.Fatalf("executed %d scripted steps, want %d", sc.idx, len(sc.steps))
		}
	})

	t.Run("concurrently dropped mview returns ErrNotFound", func(t *testing.T) {
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{wantSubstr: "SELECT query_len FROM SYS.ALL_MVIEWS", wantArgs: 2, cols: []string{"QUERY_LEN"}, rows: [][]sqlDriver.Value{{int64(50)}}},
				{wantSubstr: "AND query_len >= 1 AND query_len <= :3", wantArgs: 3, cols: []string{"QUERY_LEN", "QUERY", "LANG"}, rows: nil},
				{wantSubstr: "SELECT query_len FROM SYS.ALL_MVIEWS", wantArgs: 2, cols: []string{"QUERY_LEN"}, rows: nil},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		_, err = c.readMViewBody(t.Context(), "SALES", "MV_GONE", 1024)
		requireCode(t, err, dto.ErrNotFound)
		if sc.idx != len(sc.steps) {
			t.Fatalf("executed %d scripted steps, want %d", sc.idx, len(sc.steps))
		}
	})

	t.Run("ZHS16GBK Chinese mview body passes exact double-byte length check", func(t *testing.T) {
		body := "SELECT 1 AS c FROM dual -- 病历主诉统计"
		// ASCII chars = 27 (1 byte each) + 6 Chinese chars (2 bytes each in ZHS16GBK) = 39 bytes.
		gbkLen := int64(39)
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{wantSubstr: "SELECT query_len FROM SYS.ALL_MVIEWS", wantArgs: 2, cols: []string{"QUERY_LEN"}, rows: [][]sqlDriver.Value{{gbkLen}}},
				{wantSubstr: "AND query_len >= 1 AND query_len <= :3", wantArgs: 3, cols: []string{"QUERY_LEN", "QUERY", "LANG"}, rows: [][]sqlDriver.Value{{gbkLen, body, "AMERICAN_AMERICA.ZHS16GBK"}}},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		got, err := c.readMViewBody(t.Context(), "JHEMR", "MV_GBK", 1024)
		if err != nil || got != body {
			t.Fatalf("readMViewBody(ZHS16GBK): got=%q err=%v", got, err)
		}
	})
}

func TestReadViewBodyCharsetsAndLongFallback(t *testing.T) {
	t.Run("ZHS16GBK view over 1000 bytes succeeds via verified TEXT_VC fast path", func(t *testing.T) {
		body := "SELECT '" + strings.Repeat("病历主诉", 200) + "' AS note FROM dual"
		// ASCII len = 27, CJK runes = 800 -> runes = 827, GBK bytes = 27 + 1600 = 1627.
		runes := int64(utf8.RuneCountInString(body))
		gbkBytes := int64(27 + 800*2)
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{
					wantSubstr: "FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2",
					wantArgs:   2,
					cols:       []string{"TEXT_LENGTH", "TEXT_VC", "CHARS", "BYTES", "LANG"},
					rows:       [][]sqlDriver.Value{{gbkBytes, body, runes, gbkBytes, "AMERICAN_AMERICA.ZHS16GBK"}},
				},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		got, err := c.readViewBody(t.Context(), "JHEMR", "VIEW_YSTXL_CONSULTATION")
		if err != nil || got != body {
			t.Fatalf("readViewBody(ZHS16GBK TEXT_VC): got len=%d err=%v", len(got), err)
		}
		if sc.idx != 1 {
			t.Fatalf("expected 1 fast-path query without LONG fallback, ran %d", sc.idx)
		}
	})

	t.Run("view exceeding 4000 bytes falls back to bounded LONG text and verifies GBK length", func(t *testing.T) {
		fullBody := "SELECT '" + strings.Repeat("主诉现病史", 500) + "' AS note FROM dual"
		// ASCII = 27, CJK runes = 2500 -> GBK bytes = 27 + 5000 = 5027 (> 4000 ceiling).
		gbkBytes := int64(27 + 2500*2)
		vcPrefix := string([]rune(fullBody)[:1900])
		vcRunes := int64(utf8.RuneCountInString(vcPrefix))
		vcGBKBytes := int64(3790)
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{
					wantSubstr: "FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2",
					wantArgs:   2,
					cols:       []string{"TEXT_LENGTH", "TEXT_VC", "CHARS", "BYTES", "LANG"},
					rows:       [][]sqlDriver.Value{{gbkBytes, vcPrefix, vcRunes, vcGBKBytes, "AMERICAN_AMERICA.ZHS16GBK"}},
				},
				{
					wantSubstr: "AND text_length >= 1 AND text_length <= :3",
					wantArgs:   3,
					cols:       []string{"TEXT_LENGTH", "TEXT", "LANG"},
					rows:       [][]sqlDriver.Value{{gbkBytes, fullBody, "AMERICAN_AMERICA.ZHS16GBK"}},
				},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		got, err := c.readViewBody(t.Context(), "JHEMR", "VIEW_LONG_GBK")
		if err != nil || got != fullBody {
			t.Fatalf("readViewBody(>4000 LONG): got len=%d err=%v", len(got), err)
		}
		if sc.idx != 2 {
			t.Fatalf("expected 2 queries (meta + LONG), ran %d", sc.idx)
		}
	})

	t.Run("oversized view (> maxViewDDL) rejects with ORA-20001 without reading LONG", func(t *testing.T) {
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{
					wantSubstr: "FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2",
					wantArgs:   2,
					cols:       []string{"TEXT_LENGTH", "TEXT_VC", "CHARS", "BYTES", "LANG"},
					rows:       [][]sqlDriver.Value{{int64(maxViewDDL + 1), nil, nil, nil, "AMERICAN_AMERICA.AL32UTF8"}},
				},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		_, err = c.readViewBody(t.Context(), "JHEMR", "VIEW_HUGE")
		ae := requireCode(t, err, dto.ErrUnsupported)
		if ae.Detail != "ORA-20001" {
			t.Fatalf("want ORA-20001, got %+v", ae)
		}
	})

	t.Run("truncated or mismatched LONG view body is rejected fail-closed", func(t *testing.T) {
		sc := &scriptedOracleConnector{
			steps: []scriptedOracleQueryStep{
				{
					wantSubstr: "FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2",
					wantArgs:   2,
					cols:       []string{"TEXT_LENGTH", "TEXT_VC", "CHARS", "BYTES", "LANG"},
					rows:       [][]sqlDriver.Value{{int64(5000), "SELECT 1", int64(8), int64(8), "AMERICAN_AMERICA.AL32UTF8"}},
				},
				{
					wantSubstr: "AND text_length >= 1 AND text_length <= :3",
					wantArgs:   3,
					cols:       []string{"TEXT_LENGTH", "TEXT", "LANG"},
					rows:       [][]sqlDriver.Value{{int64(5000), "SELECT 1 /* truncated */", "AMERICAN_AMERICA.AL32UTF8"}},
				},
			},
		}
		db := sql.OpenDB(sc)
		defer db.Close()
		sqlConn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sqlConn.Close()
		c := &Conn{session: sqlConn}
		_, err = c.readViewBody(t.Context(), "JHEMR", "VIEW_BROKEN")
		ae := requireCode(t, err, dto.ErrUnsupported)
		if !strings.Contains(ae.Message, "无法核实查询正文完整性") {
			t.Fatalf("unexpected error message: %+v", ae)
		}
	})

	t.Run("compileRestrictedSelect accepts views/matviews (IsView=true) and rejects unsupported non-table objects", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT "ID" FROM "JHEMR"."VIEW_YSTXL_ILLNESS"`)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		viewMeta := &oracleTableMeta{
			Owner:        "JHEMR",
			Name:         "VIEW_YSTXL_ILLNESS",
			IsView:       true,
			ColumnByName: map[string]int{"ID": 0},
			Columns: []oracleColumnSpec{
				{
					Detail:         dto.ColumnDetail{Name: "ID", ColumnType: "NUMBER(10)", Nullable: false},
					BaseType:       "NUMBER",
					ValueKind:      dto.KindInt,
					Supported:      true,
					Sortable:       true,
					ProjectionKind: projDirect,
				},
			},
		}
		if _, err := compileRestrictedSelect(ast, viewMeta); err != nil {
			t.Fatalf("compileRestrictedSelect should accept IsView=true, got: %v", err)
		}
		synMeta := &oracleTableMeta{
			Owner:        "JHEMR",
			Name:         "VIEW_YSTXL_ILLNESS",
			ColumnByName: viewMeta.ColumnByName,
			Columns:      viewMeta.Columns,
		}
		_, err = compileRestrictedSelect(ast, synMeta)
		requireCode(t, err, dto.ErrUnsupported)
	})

	t.Run("JA16SJIS counts half-width katakana as 1 byte while JA16EUC counts it as 2 bytes", func(t *testing.T) {
		// ASCII "SELECT '" (8) + half-width katakana "ｱｲｳ" (3) + kanji "漢字" (2) + "' FROM dual" (11)
		// Total ASCII = 19, half-width katakana = 3, kanji = 2.
		// JA16SJIS bytes = 19*1 + 3*1 + 2*2 = 26.
		// JA16EUC bytes  = 19*1 + 3*2 + 2*2 = 29.
		text := "SELECT 'ｱｲｳ漢字' FROM dual"
		for _, lang := range []string{"JAPANESE_JAPAN.JA16SJIS", "JAPANESE_JAPAN.JA16SJISTILDE"} {
			if !oracleSourceLengthMatches(text, 26, lang) {
				t.Fatalf("%s should match 26 bytes for half-width katakana + kanji", lang)
			}
			if oracleSourceLengthMatches(text, 29, lang) {
				t.Fatalf("%s must not count half-width katakana as 2 bytes", lang)
			}
			if oracleSourceLengthMatches("SELECT '😀' FROM dual", 21, lang) {
				t.Fatalf("%s must reject supplementary-plane runes", lang)
			}
		}
		for _, lang := range []string{"JAPANESE_JAPAN.JA16EUC", "JAPANESE_JAPAN.JA16EUCTILDE"} {
			if !oracleSourceLengthMatches(text, 29, lang) {
				t.Fatalf("%s should match 29 bytes for half-width katakana (SS2+byte) + kanji", lang)
			}
			if oracleSourceLengthMatches(text, 26, lang) {
				t.Fatalf("%s must not count half-width katakana as 1 byte", lang)
			}
		}
	})
}

func TestCompileRestrictedSelectZeroLengthViewColumns(t *testing.T) {
	viewMeta := makeTestOracleMeta("JHEMR", "VIEW_YSTXL_SCREEN",
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "RECORD_HOSPITAL_ID"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 10, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "EVALUATOR"}, BaseType: "VARCHAR2", DataLength: 11},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "SCREEN_RESULT"}, BaseType: "CHAR", ZeroLength: true},
		oracleColumnSpec{Detail: dto.ColumnDetail{Name: "SURVEY_KEY"}, BaseType: "CHAR", ZeroLength: true},
	)
	viewMeta.IsOrdinaryTable = false
	viewMeta.IsView = true

	t.Run("SELECT * casts CHAR(0) columns to VARCHAR2(1) while leaving normal VARCHAR2 untouched", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT * FROM "JHEMR"."VIEW_YSTXL_SCREEN"`)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		compiled, err := compileRestrictedSelect(ast, viewMeta)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		for _, want := range []string{
			`CAST(t_hesper."SCREEN_RESULT" AS VARCHAR2(1)) AS "SCREEN_RESULT"`,
			`CAST(t_hesper."SURVEY_KEY" AS VARCHAR2(1)) AS "SURVEY_KEY"`,
			`t_hesper."EVALUATOR" AS "EVALUATOR"`,
		} {
			if !strings.Contains(compiled.SQL, want) {
				t.Fatalf("SQL missing %q:\n%s", want, compiled.SQL)
			}
		}
		if strings.Contains(compiled.SQL, `CAST(t_hesper."EVALUATOR"`) {
			t.Fatalf("non-zero VARCHAR2 column must not be truncated via CAST:\n%s", compiled.SQL)
		}
	})

	t.Run("SELECT DISTINCT wraps CHAR(0) CAST in outer formatter", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT DISTINCT "RECORD_HOSPITAL_ID", "SCREEN_RESULT" FROM "JHEMR"."VIEW_YSTXL_SCREEN"`)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		compiled, err := compileRestrictedSelect(ast, viewMeta)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		if !strings.Contains(compiled.SQL, `CAST(t_fmt."d1" AS VARCHAR2(1)) AS "SCREEN_RESULT"`) {
			t.Fatalf("DISTINCT SQL missing outer CHAR(0) CAST:\n%s", compiled.SQL)
		}
	})

	t.Run("CASE promotes mixed CHAR(0)/VARCHAR2 without truncation while casting pure CHAR(0) and pure NULL", func(t *testing.T) {
		sqlText := `SELECT
			CASE WHEN "RECORD_HOSPITAL_ID" < 0 THEN "SCREEN_RESULT" ELSE "EVALUATOR" END AS "MIXED",
			CASE WHEN "RECORD_HOSPITAL_ID" > 0 THEN "SCREEN_RESULT" END AS "ZERO_ONLY",
			CASE WHEN "RECORD_HOSPITAL_ID" > 0 THEN NULL END AS "NULL_ONLY"
		FROM "JHEMR"."VIEW_YSTXL_SCREEN"`
		ast, err := sqlsplit.ParseOracleRestrictedSelect(sqlText)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		compiled, err := compileRestrictedSelect(ast, viewMeta)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertSequentialPositionalBinds(t, compiled.SQL, compiled.Args)
		if strings.Contains(compiled.SQL, `END AS VARCHAR2(1)) AS "MIXED"`) {
			t.Fatalf("mixed CHAR(0)/VARCHAR2 CASE must not cast to VARCHAR2(1):\n%s", compiled.SQL)
		}
		for _, want := range []string{
			`END AS VARCHAR2(1)) AS "ZERO_ONLY"`,
			`END AS VARCHAR2(1)) AS "NULL_ONLY"`,
		} {
			if !strings.Contains(compiled.SQL, want) {
				t.Fatalf("SQL missing %q:\n%s", want, compiled.SQL)
			}
		}

		aggAST, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT MAX("SCREEN_RESULT") AS "MAX_ZERO" FROM "JHEMR"."VIEW_YSTXL_SCREEN"`)
		if err != nil {
			t.Fatalf("agg parse failed: %v", err)
		}
		aggCompiled, err := compileRestrictedSelect(aggAST, viewMeta)
		if err != nil {
			t.Fatalf("agg compile failed: %v", err)
		}
		if !strings.Contains(aggCompiled.SQL, `CAST(MAX(t_hesper."SCREEN_RESULT") AS VARCHAR2(1)) AS "MAX_ZERO"`) {
			t.Fatalf("MAX(CHAR(0)) missing CAST:\n%s", aggCompiled.SQL)
		}
	})

	t.Run("CTE preserves zero-length projection kind to outer SELECT", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`WITH c AS (SELECT "SCREEN_RESULT" FROM "JHEMR"."VIEW_YSTXL_SCREEN") SELECT "SCREEN_RESULT" FROM c`)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		compiled, err := compileRestrictedSelect(ast, viewMeta)
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		if !strings.Contains(compiled.SQL, `CAST(t_h1."SCREEN_RESULT" AS VARCHAR2(1)) AS "SCREEN_RESULT"`) {
			t.Fatalf("CTE outer SELECT missing CHAR(0) CAST:\n%s", compiled.SQL)
		}
	})
}
