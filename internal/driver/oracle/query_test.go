package oracle

import (
	"database/sql"
	"strings"
	"testing"

	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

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
