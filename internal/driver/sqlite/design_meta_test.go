package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestSQLiteInspectTableDesign_FullSchemaDependentViewsAndInsteadOfTriggers(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	ddls := []string{
		`CREATE TABLE categories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE
		)`,
		`CREATE TABLE items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			category_id INTEGER NOT NULL CONSTRAINT fk_items_cat REFERENCES categories(id) ON UPDATE CASCADE ON DELETE RESTRICT,
			sku TEXT NOT NULL COLLATE NOCASE,
			price INTEGER NOT NULL DEFAULT 0 CONSTRAINT chk_price_nonneg CHECK (price >= 0),
			qty INTEGER NOT NULL DEFAULT 1,
			total INTEGER GENERATED ALWAYS AS (price * qty) STORED,
			label TEXT GENERATED ALWAYS AS (sku || ':' || price) VIRTUAL,
			CONSTRAINT chk_qty_pos CHECK (qty > 0),
			CHECK (length(sku) > 0)
		) STRICT`,
		`CREATE UNIQUE INDEX idx_items_sku ON items(sku)`,
		`CREATE INDEX idx_items_active_price ON items(price) WHERE price > 0`,
		`CREATE INDEX idx_items_lower_sku ON items(lower(sku))`,
		`CREATE TABLE audit_log (msg TEXT)`,
		`CREATE TRIGGER trg_items_after_ins AFTER INSERT ON items
		BEGIN
			INSERT INTO audit_log(msg) VALUES ('inserted:' || NEW.sku);
		END`,
		`CREATE VIEW v_items AS
			SELECT id, category_id, sku, price, qty FROM items`,
		`CREATE TRIGGER trg_v_items_ins INSTEAD OF INSERT ON v_items
		BEGIN
			INSERT INTO items(category_id, sku, price, qty)
			VALUES (NEW.category_id, NEW.sku, NEW.price, NEW.qty);
		END`,
		`CREATE TRIGGER trg_v_items_upd INSTEAD OF UPDATE ON v_items
		BEGIN
			UPDATE items SET sku = NEW.sku, price = NEW.price, qty = NEW.qty WHERE id = OLD.id;
		END`,
		// Multi-hop dependent view: v_items_summary depends on v_items which depends on items!
		`CREATE VIEW v_items_summary AS
			SELECT v.category_id, COUNT(*) AS cnt, SUM(v.price * v.qty) AS gross
			FROM v_items v
			JOIN categories c ON c.id = v.category_id
			GROUP BY v.category_id`,
		`CREATE TRIGGER trg_v_summary_del INSTEAD OF DELETE ON v_items_summary
		BEGIN
			DELETE FROM items WHERE category_id = OLD.category_id;
		END`,
		// Unrelated view (and CTE shadowing items) must NOT be falsely included!
		`CREATE VIEW v_unrelated AS
			WITH items AS (SELECT 1 AS id)
			SELECT id FROM items`,
		`CREATE VIEW v_categories AS SELECT id, name FROM categories`,
	}
	for _, stmt := range ddls {
		if _, err := c.Exec(ctx, driver.BoundStatement{SQL: stmt}); err != nil {
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}

	spec, err := c.InspectTableDesign(ctx, "main", "", "items")
	if err != nil {
		t.Fatalf("InspectTableDesign(items) failed: %v", err)
	}

	if spec.Table != "items" || spec.Database != "main" || spec.Dialect != dto.EngineSQLite {
		t.Fatalf("unexpected spec header: %+v", spec)
	}
	if !spec.Strict || spec.WithoutRowID {
		t.Fatalf("expected Strict=true WithoutRowID=false, got strict=%v withoutRowId=%v", spec.Strict, spec.WithoutRowID)
	}
	if spec.ReadOnly {
		t.Fatalf("expected ReadOnly=false")
	}
	if len(spec.UnsupportedReasons) != 0 {
		t.Fatalf("expected no unsupported reasons, got %v", spec.UnsupportedReasons)
	}
	if len(spec.Columns) != 7 {
		t.Fatalf("expected 7 columns, got %d: %+v", len(spec.Columns), spec.Columns)
	}

	// Verify columns
	colByName := make(map[string]dto.DesignerColumn, len(spec.Columns))
	for _, col := range spec.Columns {
		colByName[col.Name] = col
		if col.OriginalName != col.Name {
			t.Fatalf("column %q OriginalName mismatch: %q", col.Name, col.OriginalName)
		}
	}
	if !colByName["id"].PrimaryKey || colByName["id"].PrimaryKeyOrdinal != 1 || !colByName["id"].AutoIncrement {
		t.Fatalf("unexpected id column: %+v", colByName["id"])
	}
	if colByName["sku"].Collation != "NOCASE" {
		t.Fatalf("expected sku collation NOCASE, got %q", colByName["sku"].Collation)
	}
	if colByName["price"].DefaultExpr == nil || *colByName["price"].DefaultExpr != "0" {
		t.Fatalf("expected price default '0', got %+v", colByName["price"].DefaultExpr)
	}
	if !colByName["total"].IsGenerated || !colByName["total"].GeneratedStored || colByName["total"].GeneratedExpr != "price * qty" {
		t.Fatalf("unexpected generated stored col total: %+v", colByName["total"])
	}
	if !colByName["label"].IsGenerated || colByName["label"].GeneratedStored || !strings.Contains(colByName["label"].GeneratedExpr, "sku") {
		t.Fatalf("unexpected generated virtual col label: %+v", colByName["label"])
	}

	// Verify indexes (unique, partial with WhereClause, expression index with RawCreateSQL)
	idxByName := make(map[string]dto.DesignerIndex, len(spec.Indexes))
	for _, idx := range spec.Indexes {
		idxByName[idx.Name] = idx
	}
	if !idxByName["idx_items_sku"].Unique || idxByName["idx_items_sku"].RawCreateSQL == "" {
		t.Fatalf("unexpected idx_items_sku: %+v", idxByName["idx_items_sku"])
	}
	if idxByName["idx_items_active_price"].WhereClause != "price > 0" {
		t.Fatalf("expected partial index WhereClause 'price > 0', got %q", idxByName["idx_items_active_price"].WhereClause)
	}
	if !idxByName["idx_items_lower_sku"].IsExpression || idxByName["idx_items_lower_sku"].RawCreateSQL == "" {
		t.Fatalf("expected expression index idx_items_lower_sku, got %+v", idxByName["idx_items_lower_sku"])
	}

	// Verify foreign keys
	if len(spec.ForeignKeys) != 1 {
		t.Fatalf("expected 1 FK, got %d: %+v", len(spec.ForeignKeys), spec.ForeignKeys)
	}
	fk := spec.ForeignKeys[0]
	if fk.Name != "fk_items_cat" || fk.RefTable != "categories" || fk.OnUpdate != "CASCADE" || fk.OnDelete != "RESTRICT" {
		t.Fatalf("unexpected FK: %+v", fk)
	}
	if len(fk.Columns) != 1 || fk.Columns[0] != "category_id" || len(fk.RefColumns) != 1 || fk.RefColumns[0] != "id" {
		t.Fatalf("unexpected FK columns: %+v", fk)
	}

	// Verify CHECK constraints (column-level named, table-level named, table-level unnamed)
	if len(spec.Checks) != 3 {
		t.Fatalf("expected 3 checks, got %d: %+v", len(spec.Checks), spec.Checks)
	}
	chkExprs := make(map[string]string)
	for _, chk := range spec.Checks {
		if chk.Name == "" {
			t.Fatalf("expected non-empty check name: %+v", chk)
		}
		chkExprs[chk.Name] = chk.Expression
	}
	if chkExprs["chk_price_nonneg"] != "price >= 0" {
		t.Fatalf("missing chk_price_nonneg: %+v", chkExprs)
	}
	if chkExprs["chk_qty_pos"] != "qty > 0" {
		t.Fatalf("missing chk_qty_pos: %+v", chkExprs)
	}

	// Verify table triggers
	if len(spec.Triggers) != 1 || spec.Triggers[0].Name != "trg_items_after_ins" || spec.Triggers[0].Timing != "AFTER" || spec.Triggers[0].Event != "INSERT" {
		t.Fatalf("unexpected table triggers: %+v", spec.Triggers)
	}

	// Verify dependent views in exact creation/dependency order (v_items BEFORE v_items_summary)
	// AND verify every INSTEAD OF trigger attached to each view!
	if len(spec.DependentViews) != 2 {
		t.Fatalf("expected 2 dependent views (v_items, v_items_summary), got %d: %+v", len(spec.DependentViews), spec.DependentViews)
	}
	if spec.DependentViews[0].Name != "v_items" || spec.DependentViews[1].Name != "v_items_summary" {
		t.Fatalf("expected topological order [v_items, v_items_summary], got [%s, %s]",
			spec.DependentViews[0].Name, spec.DependentViews[1].Name)
	}
	if len(spec.DependentViews[0].InsteadOfTriggers) != 2 {
		t.Fatalf("expected 2 INSTEAD OF triggers on v_items, got %+v", spec.DependentViews[0].InsteadOfTriggers)
	}
	for _, tr := range spec.DependentViews[0].InsteadOfTriggers {
		if tr.Timing != "INSTEAD OF" || tr.TargetView != "v_items" || !strings.Contains(tr.Definition, "INSTEAD OF") {
			t.Fatalf("unexpected INSTEAD OF trigger on v_items: %+v", tr)
		}
	}
	if len(spec.DependentViews[1].InsteadOfTriggers) != 1 ||
		spec.DependentViews[1].InsteadOfTriggers[0].Name != "trg_v_summary_del" ||
		spec.DependentViews[1].InsteadOfTriggers[0].TargetView != "v_items_summary" ||
		spec.DependentViews[1].InsteadOfTriggers[0].Event != "DELETE" {
		t.Fatalf("unexpected INSTEAD OF trigger on v_items_summary: %+v", spec.DependentViews[1].InsteadOfTriggers)
	}

	// Fingerprint stability & sensitivity to trigger/view/index changes
	fp1 := spec.Fingerprint
	if len(fp1) != 64 {
		t.Fatalf("expected 64-char SHA-256 fingerprint, got %q", fp1)
	}
	spec2, err := c.InspectTableDesign(ctx, "main", "", "items")
	if err != nil {
		t.Fatalf("second InspectTableDesign failed: %v", err)
	}
	if spec2.Fingerprint != fp1 {
		t.Fatalf("fingerprint not deterministic: %s != %s", fp1, spec2.Fingerprint)
	}

	// Mutating a dependent view's INSTEAD OF trigger must change the fingerprint!
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `DROP TRIGGER trg_v_items_upd`}); err != nil {
		t.Fatalf("drop view trigger failed: %v", err)
	}
	spec3, err := c.InspectTableDesign(ctx, "main", "", "items")
	if err != nil {
		t.Fatalf("third InspectTableDesign failed: %v", err)
	}
	if spec3.Fingerprint == fp1 {
		t.Fatalf("expected fingerprint to change after dropping INSTEAD OF trigger on dependent view")
	}
}

func TestSQLiteInspectTableDesign_WithoutRowIDAndCompositePK(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `
		CREATE TABLE kv (
			ns TEXT NOT NULL,
			k TEXT NOT NULL,
			v BLOB,
			PRIMARY KEY (k, ns)
		) WITHOUT ROWID
	`}); err != nil {
		t.Fatalf("create table kv failed: %v", err)
	}

	spec, err := c.InspectTableDesign(ctx, "main", "", "kv")
	if err != nil {
		t.Fatalf("InspectTableDesign(kv) failed: %v", err)
	}
	if !spec.WithoutRowID || spec.Strict {
		t.Fatalf("expected WithoutRowID=true Strict=false, got %v/%v", spec.WithoutRowID, spec.Strict)
	}
	colByName := make(map[string]dto.DesignerColumn)
	for _, col := range spec.Columns {
		colByName[col.Name] = col
	}
	if colByName["k"].PrimaryKeyOrdinal != 1 || colByName["ns"].PrimaryKeyOrdinal != 2 {
		t.Fatalf("expected composite PK ordinals k=1 ns=2, got k=%d ns=%d",
			colByName["k"].PrimaryKeyOrdinal, colByName["ns"].PrimaryKeyOrdinal)
	}
}

func TestSQLiteInspectTableDesign_UnsupportedAndNotFound(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", true)
	ctx := context.Background()

	_, err := c.InspectTableDesign(ctx, "main", "", "missing_tbl")
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrNotFound {
		t.Fatalf("expected ErrNotFound for missing table, got %v", err)
	}

	cRW := openTestSQLiteConn(t, ":memory:", false)
	if _, err := cRW.Exec(ctx, driver.BoundStatement{SQL: `CREATE TABLE base (id INTEGER PRIMARY KEY); CREATE VIEW v_base AS SELECT id FROM base;`}); err != nil {
		t.Fatalf("setup failed: %v", err)
	}
	specView, err := cRW.InspectTableDesign(ctx, "main", "", "v_base")
	if err != nil {
		t.Fatalf("InspectTableDesign(v_base) returned unexpected error: %v", err)
	}
	if len(specView.UnsupportedReasons) == 0 {
		t.Fatalf("expected UnsupportedReasons for view")
	}
}

func TestSQLiteInspectTableDesign_DependentViewComplexSQLAndImplicitRefPK(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	ddls := []string{
		`CREATE TABLE parent_tbl (
			pid INTEGER PRIMARY KEY,
			code TEXT UNIQUE
		)`,
		`CREATE TABLE child_tbl (
			id INTEGER PRIMARY KEY,
			pid INTEGER REFERENCES parent_tbl ON DELETE CASCADE,
			val TEXT NOT NULL UNIQUE
		)`,
		`CREATE TABLE other_tbl (id INTEGER PRIMARY KEY, label TEXT)`,
		// Comma-join dependent view
		`CREATE VIEW v_comma AS SELECT c.id, o.label FROM other_tbl o, child_tbl c WHERE o.id = c.id`,
		// Subquery in WHERE dependent view
		`CREATE VIEW v_subquery AS SELECT id FROM other_tbl WHERE id IN (SELECT id FROM child_tbl)`,
		// UNION dependent view with schema qualifier
		`CREATE VIEW v_union AS SELECT id FROM other_tbl UNION ALL SELECT id FROM main.child_tbl`,
		// 2-hop view referencing v_subquery
		`CREATE VIEW v_hop2 AS SELECT id FROM v_subquery`,
	}
	for _, stmt := range ddls {
		if _, err := c.Exec(ctx, driver.BoundStatement{SQL: stmt}); err != nil {
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}

	spec, err := c.InspectTableDesign(ctx, "main", "", "child_tbl")
	if err != nil {
		t.Fatalf("InspectTableDesign(child_tbl) failed: %v", err)
	}

	// Unnamed FK referencing parent_tbl without explicit ref column must resolve parent PK ("pid").
	if len(spec.ForeignKeys) != 1 {
		t.Fatalf("expected 1 FK, got %+v", spec.ForeignKeys)
	}
	fk := spec.ForeignKeys[0]
	if fk.Name == "" || fk.RefTable != "parent_tbl" || len(fk.RefColumns) != 1 || fk.RefColumns[0] != "pid" || fk.OnDelete != "CASCADE" {
		t.Fatalf("unexpected resolved FK: %+v", fk)
	}

	// Inline UNIQUE constraint on val produces an autoindex with Unique=true and empty RawCreateSQL.
	foundInlineUnique := false
	for _, idx := range spec.Indexes {
		if idx.Unique && !idx.IsPrimary && idx.RawCreateSQL == "" && len(idx.Columns) == 1 && idx.Columns[0] == "val" {
			foundInlineUnique = true
		}
	}
	if !foundInlineUnique {
		t.Fatalf("expected inline UNIQUE autoindex on val, got %+v", spec.Indexes)
	}

	// All 4 dependent views must be detected, with v_subquery strictly BEFORE v_hop2.
	if len(spec.DependentViews) != 4 {
		t.Fatalf("expected 4 dependent views, got %d: %+v", len(spec.DependentViews), spec.DependentViews)
	}
	pos := make(map[string]int, len(spec.DependentViews))
	for i, dv := range spec.DependentViews {
		pos[dv.Name] = i
	}
	for _, name := range []string{"v_comma", "v_subquery", "v_union", "v_hop2"} {
		if _, ok := pos[name]; !ok {
			t.Fatalf("missing expected dependent view %q in %+v", name, spec.DependentViews)
		}
	}
	if pos["v_subquery"] >= pos["v_hop2"] {
		t.Fatalf("expected v_subquery before v_hop2, got order %+v", pos)
	}
}

func TestSQLiteInspectTableDesign_ScopedCTEPrimaryKeyDescAndDeferrableFK(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	setup := []string{
		`CREATE TABLE parents (
			id INTEGER PRIMARY KEY
		)`,
		`CREATE TABLE desc_pk_col (
			id INTEGER PRIMARY KEY DESC,
			parent_id INTEGER REFERENCES parents(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
			other_id INTEGER,
			CONSTRAINT fk_other FOREIGN KEY (other_id) REFERENCES parents(id) NOT DEFERRABLE INITIALLY IMMEDIATE
		)`,
		`CREATE TABLE desc_pk_tbl (
			id INTEGER,
			name TEXT,
			PRIMARY KEY (id DESC)
		)`,
		// Outer query references desc_pk_col while an inner EXISTS subquery defines a CTE with the same name!
		`CREATE VIEW v_outer_with_inner_cte AS
			SELECT id FROM desc_pk_col
			WHERE EXISTS (WITH desc_pk_col AS (SELECT 1 AS x) SELECT x FROM desc_pk_col)`,
		// Outer WITH shadows desc_pk_col completely -> must NOT be included!
		`CREATE VIEW v_shadowed_by_outer_cte AS
			WITH desc_pk_col AS (SELECT 1 AS id)
			SELECT id FROM desc_pk_col`,
	}
	for _, stmt := range setup {
		if _, err := c.Exec(ctx, driver.BoundStatement{SQL: stmt}); err != nil {
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}

	spec, err := c.InspectTableDesign(ctx, "main", "", "desc_pk_col")
	if err != nil {
		t.Fatalf("InspectTableDesign(desc_pk_col) failed: %v", err)
	}
	colByName := make(map[string]dto.DesignerColumn)
	for _, col := range spec.Columns {
		colByName[col.Name] = col
	}
	if !colByName["id"].PrimaryKey || !colByName["id"].PrimaryKeyDesc || colByName["id"].PrimaryKeyTableLevel || colByName["id"].AutoIncrement {
		t.Fatalf("expected inline INTEGER PRIMARY KEY DESC to have PrimaryKey=true, PrimaryKeyDesc=true, PrimaryKeyTableLevel=false, AutoIncrement=false; got %+v", colByName["id"])
	}

	fkByCol := make(map[string]dto.DesignerForeignKey)
	for _, fk := range spec.ForeignKeys {
		if len(fk.Columns) == 1 {
			fkByCol[fk.Columns[0]] = fk
		}
	}
	if fkByCol["parent_id"].Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected parent_id FK Deferrable='DEFERRABLE INITIALLY DEFERRED', got %+v", fkByCol["parent_id"])
	}
	if fkByCol["other_id"].Name != "fk_other" || fkByCol["other_id"].Deferrable != "NOT DEFERRABLE INITIALLY IMMEDIATE" {
		t.Fatalf("expected other_id FK fk_other with 'NOT DEFERRABLE INITIALLY IMMEDIATE', got %+v", fkByCol["other_id"])
	}

	// Verify scoped CTE detection: v_outer_with_inner_cte MUST be detected, v_shadowed_by_outer_cte MUST NOT!
	if len(spec.DependentViews) != 1 || spec.DependentViews[0].Name != "v_outer_with_inner_cte" {
		t.Fatalf("expected exactly [v_outer_with_inner_cte], got %+v", spec.DependentViews)
	}

	// Verify table-level PRIMARY KEY (id DESC) sets PrimaryKeyDesc=true AND PrimaryKeyTableLevel=true!
	specTbl, err := c.InspectTableDesign(ctx, "main", "", "desc_pk_tbl")
	if err != nil {
		t.Fatalf("InspectTableDesign(desc_pk_tbl) failed: %v", err)
	}
	if !specTbl.Columns[0].PrimaryKey || !specTbl.Columns[0].PrimaryKeyDesc || !specTbl.Columns[0].PrimaryKeyTableLevel || specTbl.Columns[0].AutoIncrement {
		t.Fatalf("expected table-level PRIMARY KEY (id DESC) to set PrimaryKeyDesc=true PrimaryKeyTableLevel=true AutoIncrement=false, got %+v", specTbl.Columns[0])
	}
}

func TestSQLiteInspectTableDesign_Round2FKOrderingSetDefaultASCIIAndSelfRefCTE(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	setup := []string{
		`CREATE TABLE parents (
			id INTEGER PRIMARY KEY
		)`,
		// 1. Duplicate-column FKs + ON DELETE SET DEFAULT before DEFERRABLE + standalone column DEFAULT boundary.
		`CREATE TABLE child_fk_edge (
			id INTEGER PRIMARY KEY,
			a INTEGER DEFAULT 0 REFERENCES parents(id) ON DELETE SET DEFAULT DEFERRABLE INITIALLY DEFERRED CHECK (a >= 0),
			b INTEGER REFERENCES parents(id) ON UPDATE CASCADE DEFAULT 1,
			p_id INTEGER,
			CONSTRAINT fk_dup_first FOREIGN KEY (p_id) REFERENCES parents(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
			CONSTRAINT fk_dup_second FOREIGN KEY (p_id) REFERENCES parents(id) ON DELETE CASCADE
		)`,
		// 2. Non-ASCII distinct identifiers: "ä" != "Ä" in SQLite NOCASE / identifier rules.
		`CREATE TABLE "ä" (id INTEGER PRIMARY KEY)`,
		`CREATE VIEW v_nonascii_cte AS
			WITH "Ä" AS (SELECT 1 AS id)
			SELECT id FROM "ä"`,
		// 3. Self-referencing CTE without RECURSIVE keyword + schema-qualified base table inside CTE.
		`CREATE TABLE items_cte (id INTEGER PRIMARY KEY)`,
		`CREATE VIEW v_selfref_cte_no_recursive AS
			WITH items_cte(n) AS (VALUES(1) UNION ALL SELECT n + 1 FROM items_cte WHERE n < 2)
			SELECT n FROM items_cte`,
		`CREATE VIEW v_cte_schema_qual AS
			WITH items_cte AS (SELECT id FROM main.items_cte)
			SELECT id FROM items_cte`,
	}
	for _, stmt := range setup {
		if _, err := c.Exec(ctx, driver.BoundStatement{SQL: stmt}); err != nil {
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}

	// Verify FK parsing & reverse PRAGMA foreign_key_list order matching.
	specFK, err := c.InspectTableDesign(ctx, "main", "", "child_fk_edge")
	if err != nil {
		t.Fatalf("InspectTableDesign(child_fk_edge) failed: %v", err)
	}
	if len(specFK.Checks) != 1 || specFK.Checks[0].Expression != "a >= 0" {
		t.Fatalf("expected inline CHECK (a >= 0) after FK clause, got %+v", specFK.Checks)
	}
	// Assert returned FK slice order BEFORE building maps: SQLite PRAGMA foreign_key_list assigns
	// id=0 to the last declared FK (fk_dup_second), so fk_dup_second must precede fk_dup_first.
	idxDupFirst, idxDupSecond := -1, -1
	for i, fk := range specFK.ForeignKeys {
		switch fk.Name {
		case "fk_dup_first":
			idxDupFirst = i
		case "fk_dup_second":
			idxDupSecond = i
		}
	}
	if idxDupSecond < 0 || idxDupFirst < 0 || idxDupSecond >= idxDupFirst {
		t.Fatalf("expected fk_dup_second before fk_dup_first in PRAGMA order, got idxSecond=%d idxFirst=%d fks=%+v",
			idxDupSecond, idxDupFirst, specFK.ForeignKeys)
	}
	fkByName := make(map[string]dto.DesignerForeignKey)
	var fkA, fkB *dto.DesignerForeignKey
	for i := range specFK.ForeignKeys {
		fk := &specFK.ForeignKeys[i]
		fkByName[fk.Name] = *fk
		if len(fk.Columns) == 1 && fk.Columns[0] == "a" {
			fkA = fk
		}
		if len(fk.Columns) == 1 && fk.Columns[0] == "b" {
			fkB = fk
		}
	}
	if fkA == nil || fkA.OnDelete != "SET DEFAULT" || fkA.Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected FK on column a to preserve ON DELETE SET DEFAULT + DEFERRABLE INITIALLY DEFERRED, got %+v", fkA)
	}
	if fkB == nil || fkB.OnUpdate != "CASCADE" || fkB.Deferrable != "" {
		t.Fatalf("expected FK on column b to stop at standalone DEFAULT with empty Deferrable, got %+v", fkB)
	}
	if fkFirst, ok := fkByName["fk_dup_first"]; !ok || fkFirst.Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected fk_dup_first to keep DEFERRABLE INITIALLY DEFERRED, got %+v (all=%+v)", fkFirst, specFK.ForeignKeys)
	}
	if fkSecond, ok := fkByName["fk_dup_second"]; !ok || fkSecond.Deferrable != "" {
		t.Fatalf("expected fk_dup_second to keep empty Deferrable, got %+v (all=%+v)", fkSecond, specFK.ForeignKeys)
	}

	// Verify ASCII-only folding: CTE "Ä" MUST NOT shadow base table "ä"!
	specNonASCII, err := c.InspectTableDesign(ctx, "main", "", "ä")
	if err != nil {
		t.Fatalf("InspectTableDesign(ä) failed: %v", err)
	}
	if len(specNonASCII.DependentViews) != 1 || specNonASCII.DependentViews[0].Name != "v_nonascii_cte" {
		t.Fatalf("expected v_nonascii_cte to depend on table 'ä' (CTE 'Ä' must not shadow it), got %+v", specNonASCII.DependentViews)
	}

	// Verify non-RECURSIVE self-ref CTE is NOT falsely flagged as dependent, while schema-qualified main.items_cte IS!
	specCTE, err := c.InspectTableDesign(ctx, "main", "", "items_cte")
	if err != nil {
		t.Fatalf("InspectTableDesign(items_cte) failed: %v", err)
	}
	if len(specCTE.DependentViews) != 1 || specCTE.DependentViews[0].Name != "v_cte_schema_qual" {
		t.Fatalf("expected only [v_cte_schema_qual] (self-ref CTE without RECURSIVE must not depend on base table), got %+v", specCTE.DependentViews)
	}
}

func TestSQLiteInspectTableDesign_Round3TablePKDescAutoIncDiffRefColsAndTrailingDeferrable(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	setup := []string{
		`CREATE TABLE parents2 (
			id INTEGER PRIMARY KEY,
			alt_id INTEGER NOT NULL UNIQUE
		)`,
		// 1. Table-level PRIMARY KEY (id DESC AUTOINCREMENT) -> rowid alias WITH AutoIncrement=true!
		`CREATE TABLE desc_pk_tbl_autoinc (
			id INTEGER,
			label TEXT,
			PRIMARY KEY (id DESC AUTOINCREMENT)
		)`,
		// 2. Two FKs on the same local column pointing to DIFFERENT parent columns on the same parent table!
		`CREATE TABLE child_diff_refcols (
			id INTEGER PRIMARY KEY,
			p_ref INTEGER,
			CONSTRAINT fk_to_id FOREIGN KEY (p_ref) REFERENCES parents2(id) DEFERRABLE INITIALLY DEFERRED,
			CONSTRAINT fk_to_alt FOREIGN KEY (p_ref) REFERENCES parents2(alt_id) NOT DEFERRABLE INITIALLY IMMEDIATE
		)`,
	}
	for _, stmt := range setup {
		if _, err := c.Exec(ctx, driver.BoundStatement{SQL: stmt}); err != nil {
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}

	specAutoInc, err := c.InspectTableDesign(ctx, "main", "", "desc_pk_tbl_autoinc")
	if err != nil {
		t.Fatalf("InspectTableDesign(desc_pk_tbl_autoinc) failed: %v", err)
	}
	if !specAutoInc.Columns[0].PrimaryKey || !specAutoInc.Columns[0].PrimaryKeyDesc || !specAutoInc.Columns[0].PrimaryKeyTableLevel || !specAutoInc.Columns[0].AutoIncrement {
		t.Fatalf("expected table-level PRIMARY KEY (id DESC AUTOINCREMENT) to set PrimaryKey=true PrimaryKeyDesc=true PrimaryKeyTableLevel=true AutoIncrement=true; got %+v", specAutoInc.Columns[0])
	}

	specDiff, err := c.InspectTableDesign(ctx, "main", "", "child_diff_refcols")
	if err != nil {
		t.Fatalf("InspectTableDesign(child_diff_refcols) failed: %v", err)
	}
	if len(specDiff.ForeignKeys) != 2 {
		t.Fatalf("expected 2 FKs, got %+v", specDiff.ForeignKeys)
	}
	fkByName := make(map[string]dto.DesignerForeignKey, len(specDiff.ForeignKeys))
	for _, fk := range specDiff.ForeignKeys {
		fkByName[fk.Name] = fk
	}
	fkID := fkByName["fk_to_id"]
	if len(fkID.RefColumns) != 1 || fkID.RefColumns[0] != "id" || fkID.Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("unexpected fk_to_id: %+v", fkID)
	}
	fkAlt := fkByName["fk_to_alt"]
	if len(fkAlt.RefColumns) != 1 || fkAlt.RefColumns[0] != "alt_id" || fkAlt.Deferrable != "NOT DEFERRABLE INITIALLY IMMEDIATE" {
		t.Fatalf("unexpected fk_to_alt: %+v", fkAlt)
	}

	// 3. Inline REFERENCES followed by CHECK then trailing DEFERRABLE INITIALLY DEFERRED:
	//    CHECK must remain parsed as a CHECK constraint AND trailing DEFERRABLE must bind to the inline FK!
	parsed := parseSQLiteCreateTableDDL(`CREATE TABLE t_trailing (
		pid INTEGER REFERENCES parents2(id) CHECK (pid > 0) DEFERRABLE INITIALLY DEFERRED
	)`)
	if len(parsed.checks) != 1 || parsed.checks[0].expression != "pid > 0" {
		t.Fatalf("expected CHECK (pid > 0) preserved, got %+v", parsed.checks)
	}
	if len(parsed.fkMetas) != 1 || parsed.fkMetas[0].deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected trailing DEFERRABLE INITIALLY DEFERRED attached to inline FK, got %+v", parsed.fkMetas)
	}

	// 4. Cross-column DEFERRABLE (matching SQLite sqlite3DeferForeignKey table-scope semantics):
	//    DEFERRABLE on a later column binds to the most recent FK declared earlier in CREATE TABLE
	//    (both inline REFERENCES and table-level FOREIGN KEY).
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `CREATE TABLE t_cross_col_defer (
		id INTEGER PRIMARY KEY,
		pid INTEGER REFERENCES parents2(id),
		marker INTEGER CHECK (marker >= 0) DEFERRABLE INITIALLY DEFERRED
	)`}); err != nil {
		t.Fatalf("create t_cross_col_defer failed: %v", err)
	}
	specCross, err := c.InspectTableDesign(ctx, "main", "", "t_cross_col_defer")
	if err != nil {
		t.Fatalf("InspectTableDesign(t_cross_col_defer) failed: %v", err)
	}
	if len(specCross.Checks) != 1 || specCross.Checks[0].Expression != "marker >= 0" {
		t.Fatalf("expected marker CHECK preserved, got %+v", specCross.Checks)
	}
	if len(specCross.ForeignKeys) != 1 || specCross.ForeignKeys[0].Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected cross-column DEFERRABLE INITIALLY DEFERRED bound to pid FK, got %+v", specCross.ForeignKeys)
	}

	// 5. Valid table-level FOREIGN KEY ... DEFERRABLE INITIALLY DEFERRED on live SQLite 3.54.1.
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `CREATE TABLE t_tbl_fk_defer (
		id INTEGER PRIMARY KEY,
		p1 INTEGER,
		CONSTRAINT fk_tbl_p1 FOREIGN KEY (p1) REFERENCES parents2(id) DEFERRABLE INITIALLY DEFERRED
	)`}); err != nil {
		t.Fatalf("create t_tbl_fk_defer failed: %v", err)
	}
	specTblFK, err := c.InspectTableDesign(ctx, "main", "", "t_tbl_fk_defer")
	if err != nil {
		t.Fatalf("InspectTableDesign(t_tbl_fk_defer) failed: %v", err)
	}
	if len(specTblFK.ForeignKeys) != 1 || specTblFK.ForeignKeys[0].Name != "fk_tbl_p1" ||
		specTblFK.ForeignKeys[0].Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected table-level FK fk_tbl_p1 with DEFERRABLE INITIALLY DEFERRED, got %+v", specTblFK.ForeignKeys)
	}

	// 6. Comma-less consecutive table-level constraints (valid SQLite DDL):
	//    DEFERRABLE on the second FK MUST NOT bleed into the first FK!
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `CREATE TABLE t_commaless_fks (
		id INTEGER PRIMARY KEY,
		a INTEGER,
		b INTEGER,
		CONSTRAINT fk_cl_a FOREIGN KEY (a) REFERENCES parents2(id)
		CHECK (a >= 0)
		CONSTRAINT fk_cl_b FOREIGN KEY (b) REFERENCES parents2(id) DEFERRABLE INITIALLY DEFERRED
	)`}); err != nil {
		t.Fatalf("create t_commaless_fks failed: %v", err)
	}
	specCL, err := c.InspectTableDesign(ctx, "main", "", "t_commaless_fks")
	if err != nil {
		t.Fatalf("InspectTableDesign(t_commaless_fks) failed: %v", err)
	}
	if len(specCL.Checks) != 1 || specCL.Checks[0].Expression != "a >= 0" {
		t.Fatalf("expected comma-less CHECK (a >= 0) preserved, got %+v", specCL.Checks)
	}
	if len(specCL.ForeignKeys) != 2 {
		t.Fatalf("expected 2 comma-less FKs, got %+v", specCL.ForeignKeys)
	}
	clByName := make(map[string]dto.DesignerForeignKey, 2)
	for _, fk := range specCL.ForeignKeys {
		clByName[fk.Name] = fk
	}
	if clByName["fk_cl_a"].Deferrable != "" {
		t.Fatalf("expected fk_cl_a Deferrable empty (must not absorb fk_cl_b's DEFERRABLE), got %+v", clByName["fk_cl_a"])
	}
	if clByName["fk_cl_b"].Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected fk_cl_b Deferrable='DEFERRABLE INITIALLY DEFERRED', got %+v", clByName["fk_cl_b"])
	}

	// Also verify unnamed comma-less consecutive FOREIGN KEY clauses on live SQLite.
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `CREATE TABLE t_commaless_unnamed_fks (
		id INTEGER PRIMARY KEY,
		a INTEGER,
		b INTEGER,
		FOREIGN KEY (a) REFERENCES parents2(id)
		FOREIGN KEY (b) REFERENCES parents2(id) DEFERRABLE INITIALLY DEFERRED
	)`}); err != nil {
		t.Fatalf("create t_commaless_unnamed_fks failed: %v", err)
	}
	specCLU, err := c.InspectTableDesign(ctx, "main", "", "t_commaless_unnamed_fks")
	if err != nil {
		t.Fatalf("InspectTableDesign(t_commaless_unnamed_fks) failed: %v", err)
	}
	cluByCol := make(map[string]dto.DesignerForeignKey, 2)
	for _, fk := range specCLU.ForeignKeys {
		if len(fk.Columns) == 1 {
			cluByCol[fk.Columns[0]] = fk
		}
	}
	if cluByCol["a"].Deferrable != "" || cluByCol["b"].Deferrable != "DEFERRABLE INITIALLY DEFERRED" {
		t.Fatalf("expected unnamed comma-less FKs a='' b='DEFERRABLE INITIALLY DEFERRED', got a=%+v b=%+v", cluByCol["a"], cluByCol["b"])
	}
}
