package schemadiff_test

import (
	"strings"
	"testing"

	"hesper/internal/dto"
	"hesper/internal/schemadiff"
	"hesper/internal/sqlsplit"
)

func strPtr(s string) *string { return &s }

func findTable(t *testing.T, res *dto.SchemaDiffResult, name string) dto.TableDiffItem {
	t.Helper()
	for _, tbl := range res.Tables {
		if tbl.TableName == name {
			return tbl
		}
	}
	t.Fatalf("table %q not found in diff result (got %d tables)", name, len(res.Tables))
	return dto.TableDiffItem{}
}

func TestCompare_AllFiveStatusesAndSummary(t *testing.T) {
	srcIdentical := &dto.TableDesignSpec{
		Database: "src_db",
		Table:    "t_identical",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Charset:  "utf8mb4",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1, AutoIncrement: true},
			{Name: "name", DataType: "VARCHAR(64)", Nullable: false},
		},
	}
	dstIdentical := &dto.TableDesignSpec{
		Database: "dst_db",
		Table:    "t_identical",
		Dialect:  dto.EngineMySQL,
		Engine:   "innodb",
		Charset:  "UTF8MB4",
		Columns: []dto.DesignerColumn{
			{Name: "ID", DataType: "bigint", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1, AutoIncrement: true},
			{Name: "name", DataType: "varchar(64)", Nullable: false},
		},
	}

	srcOnly := &dto.TableDesignSpec{
		Database: "src_db",
		Table:    "t_only_src",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true},
		},
	}

	dstOnly := &dto.TableDesignSpec{
		Database: "dst_db",
		Table:    "t_only_dst",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true},
		},
	}

	srcMod := &dto.TableDesignSpec{
		Database: "src_db",
		Table:    "t_modified",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Comment:  "v2 comment",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true},
			{Name: "title", DataType: "VARCHAR(128)", Nullable: false, DefaultExpr: strPtr("'untitled'")},
			{Name: "extra_col", DataType: "INT", Nullable: true},
		},
	}
	dstMod := &dto.TableDesignSpec{
		Database: "dst_db",
		Table:    "t_modified",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Comment:  "v1 comment",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true},
			{Name: "title", DataType: "VARCHAR(64)", Nullable: true},
			{Name: "legacy_col", DataType: "TEXT", Nullable: true},
		},
	}

	srcUnsupported := &dto.TableDesignSpec{
		Database:           "src_db",
		Table:              "t_unsupported",
		Dialect:            dto.EngineMySQL,
		UnsupportedReasons: []string{"分区表暂不支持自动设计"},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EngineMySQL,
		TargetEngine:   dto.EngineMySQL,
		SourceLabel:    "src / src_db",
		TargetLabel:    "dst / dst_db",
		SourceDatabase: "src_db",
		TargetDatabase: "dst_db",
		SourceTables:   []*dto.TableDesignSpec{srcIdentical, srcOnly, srcMod, srcUnsupported},
		TargetTables:   []*dto.TableDesignSpec{dstIdentical, dstOnly, dstMod},
		TargetReadOnly: true,
	})

	if !res.SameEngine {
		t.Fatalf("expected SameEngine=true")
	}
	if res.Summary.TotalTables != 5 ||
		res.Summary.Identical != 1 ||
		res.Summary.OnlyInSource != 1 ||
		res.Summary.OnlyInTarget != 1 ||
		res.Summary.Modified != 1 ||
		res.Summary.Unsupported != 1 {
		t.Fatalf("unexpected summary: %+v", res.Summary)
	}

	if got := findTable(t, res, "t_identical").Status; got != dto.SchemaDiffStatusIdentical {
		t.Fatalf("t_identical status = %q", got)
	}
	onlySrcItem := findTable(t, res, "t_only_src")
	if onlySrcItem.Status != dto.SchemaDiffStatusOnlyInSource || !strings.Contains(onlySrcItem.SyncSQL, "CREATE TABLE `dst_db`.`t_only_src`") {
		t.Fatalf("t_only_src unexpected: %+v", onlySrcItem)
	}

	onlyDstItem := findTable(t, res, "t_only_dst")
	if onlyDstItem.Status != dto.SchemaDiffStatusOnlyInTarget {
		t.Fatalf("t_only_dst status = %q", onlyDstItem.Status)
	}
	if !strings.Contains(onlyDstItem.SyncSQL, "-- DROP TABLE IF EXISTS `dst_db`.`t_only_dst`;") {
		t.Fatalf("expected commented DROP TABLE safety note, got: %s", onlyDstItem.SyncSQL)
	}
	// Ensure no uncommented DROP TABLE exists in combined SyncSQL!
	for _, line := range strings.Split(res.SyncSQL, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToUpper(trimmed), "DROP TABLE") {
			t.Fatalf("SyncSQL must NEVER emit uncommented DROP TABLE, got line: %q", line)
		}
	}

	modItem := findTable(t, res, "t_modified")
	if modItem.Status != dto.SchemaDiffStatusModified {
		t.Fatalf("t_modified status = %q", modItem.Status)
	}
	if !strings.Contains(modItem.SyncSQL, "ALTER TABLE `dst_db`.`t_modified`") {
		t.Fatalf("expected ALTER TABLE in t_modified SyncSQL, got: %s", modItem.SyncSQL)
	}

	unsupItem := findTable(t, res, "t_unsupported")
	if unsupItem.Status != dto.SchemaDiffStatusUnsupported || len(unsupItem.UnsupportedReasons) == 0 || unsupItem.SyncSQL != "" {
		t.Fatalf("t_unsupported unexpected: %+v", unsupItem)
	}

	// Read-only target must still produce SyncSQL preview plus a clear read-only note.
	hasROWarning := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "只读") {
			hasROWarning = true
			break
		}
	}
	if !hasROWarning {
		t.Fatalf("expected read-only preview warning, got: %v", res.Warnings)
	}
}

func TestCompare_DetailedColumnIndexFKCheckOptionDiffs(t *testing.T) {
	src := &dto.TableDesignSpec{
		Database: "app",
		Schema:   "public",
		Table:    "orders",
		Dialect:  dto.EnginePostgres,
		Engine:   "heap",
		Comment:  "Orders v2",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1, IdentityKind: "always"},
			{Name: "status", DataType: "VARCHAR(32)", Nullable: false, DefaultExpr: strPtr("'open'"), Comment: "Order status"},
			{Name: "total_cents", DataType: "INTEGER", Nullable: true, IsGenerated: true, GeneratedExpr: "qty * price", GeneratedStored: true},
			{Name: "note", DataType: "TEXT", Nullable: true, Collation: "C"},
			{Name: "added_col", DataType: "BOOLEAN", Nullable: false, DefaultExpr: strPtr("false")},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "orders_pkey", IsPrimary: true, Unique: true, Columns: []string{"id"}},
			{Name: "idx_orders_status", Unique: true, Method: "btree", Columns: []string{"status"}, WhereClause: "status <> 'archived'"},
			{Name: "idx_orders_added", Unique: false, Method: "hash", Columns: []string{"note"}},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_orders_cust", Columns: []string{"status"}, RefSchema: "public", RefTable: "statuses", RefColumns: []string{"code"}, OnUpdate: "CASCADE", OnDelete: "RESTRICT"},
			{Name: "fk_orders_added", Columns: []string{"note"}, RefSchema: "public", RefTable: "notes", RefColumns: []string{"id"}, OnDelete: "SET NULL"},
		},
		Checks: []dto.DesignerCheck{
			{Name: "chk_status_len", Expression: "length(status) > 1"},
			{Name: "chk_added", Expression: "id > 0"},
		},
	}

	dst := &dto.TableDesignSpec{
		Database: "app",
		Schema:   "public",
		Table:    "orders",
		Dialect:  dto.EnginePostgres,
		Engine:   "heap",
		Comment:  "Orders v1",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1, IdentityKind: "by_default"},
			{Name: "status", DataType: "VARCHAR(16)", Nullable: true, DefaultExpr: strPtr("'new'"), Comment: "Old status"},
			{Name: "total_cents", DataType: "INTEGER", Nullable: true, IsGenerated: false},
			{Name: "note", DataType: "TEXT", Nullable: true, Collation: "default"},
			{Name: "removed_col", DataType: "TEXT", Nullable: true},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "orders_pkey", IsPrimary: true, Unique: true, Columns: []string{"id"}},
			{Name: "idx_orders_status", Unique: false, Method: "btree", Columns: []string{"status", "note"}, WhereClause: ""},
			{Name: "idx_orders_removed", Unique: false, Method: "btree", Columns: []string{"removed_col"}},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_orders_cust", Columns: []string{"status"}, RefSchema: "public", RefTable: "statuses", RefColumns: []string{"code"}, OnUpdate: "NO ACTION", OnDelete: "CASCADE"},
			{Name: "fk_orders_removed", Columns: []string{"removed_col"}, RefSchema: "public", RefTable: "legacy", RefColumns: []string{"id"}},
		},
		Checks: []dto.DesignerCheck{
			{Name: "chk_status_len", Expression: "length(status) > 0"},
			{Name: "chk_removed", Expression: "removed_col IS NOT NULL"},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EnginePostgres,
		TargetEngine:   dto.EnginePostgres,
		SourceDatabase: "app",
		SourceSchema:   "public",
		TargetDatabase: "app",
		TargetSchema:   "public",
		SourceTables:   []*dto.TableDesignSpec{src},
		TargetTables:   []*dto.TableDesignSpec{dst},
	})

	item := findTable(t, res, "orders")
	if item.Status != dto.SchemaDiffStatusModified {
		t.Fatalf("expected modified, got %s", item.Status)
	}

	// Verify ColumnDiffs: 4 modified (id, status, total_cents, note) + 1 added + 1 removed.
	colByName := make(map[string]dto.ColumnDiff)
	for _, cd := range item.ColumnDiffs {
		colByName[cd.Name] = cd
	}
	if len(colByName) != 6 {
		t.Fatalf("expected 6 column diffs, got %d: %+v", len(colByName), item.ColumnDiffs)
	}
	if colByName["added_col"].Kind != dto.SchemaDiffChangeAdded || colByName["removed_col"].Kind != dto.SchemaDiffChangeRemoved {
		t.Fatalf("unexpected added/removed col kinds: %+v %+v", colByName["added_col"], colByName["removed_col"])
	}
	assertFieldChangesContain(t, "id", colByName["id"].Changes, "identityKind")
	assertFieldChangesContain(t, "status", colByName["status"].Changes, "dataType", "nullable", "defaultExpr", "comment")
	assertFieldChangesContain(t, "total_cents", colByName["total_cents"].Changes, "isGenerated")
	assertFieldChangesContain(t, "note", colByName["note"].Changes, "collation")

	// Verify IndexDiffs (ignoring IsPrimary): 1 modified, 1 added, 1 removed.
	idxByName := make(map[string]dto.IndexDiff)
	for _, id := range item.IndexDiffs {
		idxByName[id.Name] = id
	}
	if len(idxByName) != 3 {
		t.Fatalf("expected 3 index diffs, got %d: %+v", len(idxByName), item.IndexDiffs)
	}
	assertFieldChangesContain(t, "idx_orders_status", idxByName["idx_orders_status"].Changes, "unique", "columns", "whereClause")
	if idxByName["idx_orders_added"].Kind != dto.SchemaDiffChangeAdded || idxByName["idx_orders_removed"].Kind != dto.SchemaDiffChangeRemoved {
		t.Fatalf("unexpected index added/removed: %+v", idxByName)
	}

	// Verify FKDiffs: 1 modified, 1 added, 1 removed.
	fkByName := make(map[string]dto.FKDiff)
	for _, fd := range item.FKDiffs {
		fkByName[fd.Name] = fd
	}
	if len(fkByName) != 3 {
		t.Fatalf("expected 3 fk diffs, got %d: %+v", len(fkByName), item.FKDiffs)
	}
	assertFieldChangesContain(t, "fk_orders_cust", fkByName["fk_orders_cust"].Changes, "onUpdate", "onDelete")

	// Verify CheckDiffs: 1 modified, 1 added, 1 removed.
	chkByName := make(map[string]dto.CheckDiff)
	for _, cd := range item.CheckDiffs {
		chkByName[cd.Name] = cd
	}
	if len(chkByName) != 3 {
		t.Fatalf("expected 3 check diffs, got %d: %+v", len(chkByName), item.CheckDiffs)
	}
	assertFieldChangesContain(t, "chk_status_len", chkByName["chk_status_len"].Changes, "expression")

	// Verify OptionDiffs: comment changed.
	if len(item.OptionDiffs) != 1 || item.OptionDiffs[0].Option != "comment" {
		t.Fatalf("expected 1 comment option diff, got: %+v", item.OptionDiffs)
	}
}

func TestCompare_FKDependencyOrderingForCreateTables(t *testing.T) {
	// Intentionally pass in reverse order: child -> parent -> grandparent.
	child := &dto.TableDesignSpec{
		Table:   "a_child",
		Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_child_parent", Columns: []string{"parent_id"}, RefSchema: "src_s", RefTable: "m_parent", RefColumns: []string{"id"}},
		},
	}
	parent := &dto.TableDesignSpec{
		Table:   "m_parent",
		Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "gp_id", DataType: "BIGINT", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_parent_gp", Columns: []string{"gp_id"}, RefSchema: "src_s", RefTable: "z_grandparent", RefColumns: []string{"id"}},
		},
	}
	grandparent := &dto.TableDesignSpec{
		Table:   "z_grandparent",
		Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EnginePostgres,
		TargetEngine:   dto.EnginePostgres,
		SourceDatabase: "db1",
		SourceSchema:   "src_s",
		TargetDatabase: "db2",
		TargetSchema:   "dst_s",
		SourceTables:   []*dto.TableDesignSpec{child, parent, grandparent},
		TargetTables:   nil,
	})

	gpPos := strings.Index(res.SyncSQL, `CREATE TABLE "dst_s"."z_grandparent"`)
	pPos := strings.Index(res.SyncSQL, `CREATE TABLE "dst_s"."m_parent"`)
	cPos := strings.Index(res.SyncSQL, `CREATE TABLE "dst_s"."a_child"`)
	if gpPos < 0 || pPos < 0 || cPos < 0 {
		t.Fatalf("missing CREATE TABLE in SyncSQL:\n%s", res.SyncSQL)
	}
	if !(gpPos < pPos && pPos < cPos) {
		t.Fatalf("expected grandparent (%d) < parent (%d) < child (%d) in SyncSQL:\n%s", gpPos, pPos, cPos, res.SyncSQL)
	}
	// Verify FK RefSchema was rewritten from src_s -> dst_s!
	if strings.Contains(res.SyncSQL, `"src_s"`) {
		t.Fatalf("expected source schema src_s to be rewritten to dst_s in SyncSQL:\n%s", res.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, `REFERENCES "dst_s"."z_grandparent"`) {
		t.Fatalf("expected rewritten REFERENCES dst_s.z_grandparent in SyncSQL:\n%s", res.SyncSQL)
	}
}

func TestCompare_CircularFKCreateTablesWarning(t *testing.T) {
	a := &dto.TableDesignSpec{
		Table:   "cyc_a",
		Dialect: dto.EngineMySQL,
		Columns: []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}, {Name: "b_id", DataType: "INT"}},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_a_b", Columns: []string{"b_id"}, RefTable: "cyc_b", RefColumns: []string{"id"}},
		},
	}
	b := &dto.TableDesignSpec{
		Table:   "cyc_b",
		Dialect: dto.EngineMySQL,
		Columns: []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}, {Name: "a_id", DataType: "INT"}},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_b_a", Columns: []string{"a_id"}, RefTable: "cyc_a", RefColumns: []string{"id"}},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EngineMySQL,
		TargetEngine:   dto.EngineMySQL,
		SourceDatabase: "d1",
		TargetDatabase: "d2",
		SourceTables:   []*dto.TableDesignSpec{b, a},
	})
	foundCycleWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "循环外键") {
			foundCycleWarn = true
			break
		}
	}
	if !foundCycleWarn {
		t.Fatalf("expected circular FK warning, got warnings=%v", res.Warnings)
	}
	if !strings.Contains(res.SyncSQL, "cyc_a") || !strings.Contains(res.SyncSQL, "cyc_b") {
		t.Fatalf("expected both cyclic tables emitted in SyncSQL:\n%s", res.SyncSQL)
	}
}

func TestCompare_CrossEngineSameEngineFalseAndEmptySyncSQL(t *testing.T) {
	pgTbl := &dto.TableDesignSpec{
		Database: "pgdb",
		Schema:   "public",
		Table:    "users",
		Dialect:  dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true},
			{Name: "email", DataType: "VARCHAR(120)", Nullable: false},
			{Name: "bio", DataType: "TEXT", Nullable: true},
		},
	}
	oraTbl := &dto.TableDesignSpec{
		Database: "FREEPDB1",
		Schema:   "APP",
		Table:    "USERS",
		Dialect:  dto.EngineOracle,
		Engine:   "Heap",
		Columns: []dto.DesignerColumn{
			{Name: "ID", DataType: "NUMBER(18)", Nullable: false, PrimaryKey: true},
			{Name: "EMAIL", DataType: "VARCHAR2(120 CHAR)", Nullable: false},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EnginePostgres,
		TargetEngine:   dto.EngineOracle,
		SourceDatabase: "pgdb",
		SourceSchema:   "public",
		TargetDatabase: "FREEPDB1",
		TargetSchema:   "APP",
		SourceTables:   []*dto.TableDesignSpec{pgTbl},
		TargetTables:   []*dto.TableDesignSpec{oraTbl},
	})

	if res.SameEngine {
		t.Fatalf("expected SameEngine=false for Postgres vs Oracle")
	}
	if res.SyncSQL != "" {
		t.Fatalf("expected empty SyncSQL for cross-engine diff, got:\n%s", res.SyncSQL)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "跨引擎对比") {
		t.Fatalf("expected cross-engine warning, got: %v", res.Warnings)
	}
	if len(res.Tables) != 1 || res.Tables[0].Status != dto.SchemaDiffStatusModified {
		t.Fatalf("expected case-insensitive cross-engine match -> modified, got: %+v", res.Tables)
	}
	if res.Tables[0].SyncSQL != "" {
		t.Fatalf("expected empty per-table SyncSQL in cross-engine mode")
	}
	// OptionDiffs should NOT spam Oracle 'Heap' vs Postgres '' storage engine noise.
	if len(res.Tables[0].OptionDiffs) != 0 {
		t.Fatalf("expected no cross-engine storage engine noise in OptionDiffs, got: %+v", res.Tables[0].OptionDiffs)
	}
}

func TestCompare_MySQLMariaDBCompatibility(t *testing.T) {
	src := &dto.TableDesignSpec{
		Database: "src_mysql",
		Table:    "items",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INT", PrimaryKey: true},
			{Name: "qty", DataType: "INT", Nullable: false},
		},
		Checks: []dto.DesignerCheck{
			{Name: "chk_qty", Expression: "qty >= 0"},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "dst_maria",
		Table:    "items",
		Dialect:  dto.EngineMariaDB,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INT", PrimaryKey: true},
			{Name: "qty", DataType: "INT", Nullable: false},
		},
		Checks: []dto.DesignerCheck{
			{Name: "chk_qty", Expression: "qty > 10"},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EngineMySQL,
		TargetEngine:   dto.EngineMariaDB,
		SourceDatabase: "src_mysql",
		TargetDatabase: "dst_maria",
		SourceTables:   []*dto.TableDesignSpec{src},
		TargetTables:   []*dto.TableDesignSpec{dst},
	})
	if !res.SameEngine {
		t.Fatalf("expected MySQL <-> MariaDB SameEngine=true")
	}
	// MariaDB uses DROP CONSTRAINT (not MySQL's DROP CHECK)!
	if !strings.Contains(res.SyncSQL, "DROP CONSTRAINT `chk_qty`") {
		t.Fatalf("expected MariaDB target dialect DROP CONSTRAINT, got:\n%s", res.SyncSQL)
	}
}

func TestCompare_PostgresMiddleColumnInsertionAdaptedCleanly(t *testing.T) {
	// Source inserts `mid_col` before existing `tail_col`; PG does not allow column reordering,
	// so schemadiff should preserve target order and append `mid_col` cleanly with a warning.
	src := &dto.TableDesignSpec{
		Database: "app",
		Schema:   "s1",
		Table:    "docs",
		Dialect:  dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "mid_col", DataType: "TEXT", Nullable: true},
			{Name: "tail_col", DataType: "TEXT", Nullable: true},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "app",
		Schema:   "s2",
		Table:    "docs",
		Dialect:  dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "tail_col", DataType: "TEXT", Nullable: true},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EnginePostgres,
		TargetEngine:   dto.EnginePostgres,
		SourceDatabase: "app",
		SourceSchema:   "s1",
		TargetDatabase: "app",
		TargetSchema:   "s2",
		SourceTables:   []*dto.TableDesignSpec{src},
		TargetTables:   []*dto.TableDesignSpec{dst},
	})
	item := findTable(t, res, "docs")
	if item.Status != dto.SchemaDiffStatusModified {
		t.Fatalf("expected modified, got %s", item.Status)
	}
	if len(item.UnsupportedReasons) != 0 {
		t.Fatalf("PG column-order adaptation should avoid UnsupportedReasons, got: %v", item.UnsupportedReasons)
	}
	if !strings.Contains(item.SyncSQL, `ALTER TABLE "s2"."docs" ADD COLUMN "mid_col" TEXT;`) {
		t.Fatalf("expected valid PG ADD COLUMN SyncSQL, got:\n%s", item.SyncSQL)
	}
	if len(item.SyncWarnings) == 0 {
		t.Fatalf("expected column order adaptation warning")
	}
}

func TestCompare_SinglePairDifferentNamesDoesNotRenameTarget(t *testing.T) {
	src := &dto.TableDesignSpec{
		Database: "main",
		Table:    "orders_v2",
		Dialect:  dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "code", DataType: "TEXT", Nullable: false, DefaultExpr: strPtr("''")},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "main",
		Table:    "orders_v1",
		Dialect:  dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EngineSQLite,
		TargetEngine:   dto.EngineSQLite,
		SourceDatabase: "main",
		TargetDatabase: "main",
		SourceTables:   []*dto.TableDesignSpec{src},
		TargetTables:   []*dto.TableDesignSpec{dst},
		SinglePairMode: true,
	})
	if len(res.Tables) != 1 || res.Tables[0].Status != dto.SchemaDiffStatusModified {
		t.Fatalf("unexpected single-pair result: %+v", res.Tables)
	}
	if res.Tables[0].SourceTable != "orders_v2" || res.Tables[0].TargetTable != "orders_v1" {
		t.Fatalf("unexpected source/target table names: %+v", res.Tables[0])
	}
	if !strings.Contains(res.SyncSQL, `ALTER TABLE "main"."orders_v1" ADD COLUMN "code"`) {
		t.Fatalf("expected ALTER on orders_v1 without renaming, got:\n%s", res.SyncSQL)
	}
	if strings.Contains(res.SyncSQL, "RENAME TO") {
		t.Fatalf("single-pair diff must NOT rename target table, got:\n%s", res.SyncSQL)
	}
}

func assertFieldChangesContain(t *testing.T, label string, changes []dto.FieldChange, wantFields ...string) {
	t.Helper()
	got := make(map[string]bool, len(changes))
	for _, ch := range changes {
		got[ch.Field] = true
	}
	for _, wf := range wantFields {
		if !got[wf] {
			t.Fatalf("%s: expected field change %q in %+v", label, wf, changes)
		}
	}
}

func TestCompare_NewlineIdentifiersCannotEscapeSQLComments(t *testing.T) {
	evilTargetLF := &dto.TableDesignSpec{
		Database: "app",
		Schema:   "public",
		Table:    "evil\nDROP TABLE users; --",
		Dialect:  dto.EnginePostgres,
		Columns:  []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
	}
	evilTargetCRLF := &dto.TableDesignSpec{
		Database: "app",
		Schema:   "public",
		Table:    "evil2\r\nDELETE FROM accounts;\rSELECT 1;",
		Dialect:  dto.EnginePostgres,
		Columns:  []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
	}
	evilUnsupported := &dto.TableDesignSpec{
		Database:           "app",
		Schema:             "public",
		Table:              "unsup\nDROP SCHEMA public CASCADE;",
		Dialect:            dto.EnginePostgres,
		UnsupportedReasons: []string{"unsupported\nDROP TABLE secrets;"},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EnginePostgres,
		TargetEngine:   dto.EnginePostgres,
		SourceDatabase: "app",
		SourceSchema:   "public",
		TargetDatabase: "app",
		TargetSchema:   "public",
		SourceTables:   []*dto.TableDesignSpec{evilUnsupported},
		TargetTables:   []*dto.TableDesignSpec{evilTargetLF, evilTargetCRLF},
	})

	if res.SyncSQL == "" {
		t.Fatalf("expected non-empty commented SyncSQL")
	}
	for _, line := range strings.Split(res.SyncSQL, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "--") {
			t.Fatalf("newline identifier escaped SQL comment! offending line: %q\nFull SyncSQL:\n%s", line, res.SyncSQL)
		}
	}
	if stmts := sqlsplit.Split(res.SyncSQL, sqlsplit.DialectPostgres); len(stmts) != 0 {
		t.Fatalf("comment-only SyncSQL must parse to 0 executable statements, got %d: %+v", len(stmts), stmts)
	}
}

func TestCompare_MySQLRefSchemaDatabaseScopeEquivalenceAndTopoSort(t *testing.T) {
	// 1. Same-DB MySQL FKs carrying explicit RefSchema == dbName must compare as identical across DBs!
	srcSame := &dto.TableDesignSpec{
		Database: "db_src",
		Table:    "t_same_fk",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_same", Columns: []string{"parent_id"}, RefSchema: "db_src", RefTable: "t_ref", RefColumns: []string{"id"}},
		},
	}
	dstSame := &dto.TableDesignSpec{
		Database: "db_dst",
		Table:    "t_same_fk",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_same", Columns: []string{"parent_id"}, RefSchema: "db_dst", RefTable: "t_ref", RefColumns: []string{"id"}},
		},
	}

	// 2. Modified table carrying same-DB RefSchema on both sides must NOT spuriously drop/re-add the FK!
	srcMod := &dto.TableDesignSpec{
		Database: "db_src",
		Table:    "t_mod_fk",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
			{Name: "extra", DataType: "VARCHAR(32)", Nullable: true},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_keep", Columns: []string{"parent_id"}, RefSchema: "db_src", RefTable: "t_ref", RefColumns: []string{"id"}},
		},
	}
	dstMod := &dto.TableDesignSpec{
		Database: "db_dst",
		Table:    "t_mod_fk",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_keep", Columns: []string{"parent_id"}, RefSchema: "db_dst", RefTable: "t_ref", RefColumns: []string{"id"}},
		},
	}

	// 3. only_in_source child (passed BEFORE parent) carrying RefSchema == "db_src" must sort AFTER parent
	//    and rewrite same-DB RefSchema to "" so SyncSQL never hardcodes `db_src`!
	srcChild := &dto.TableDesignSpec{
		Database: "db_src",
		Table:    "a_child",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "p_id", DataType: "BIGINT", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_c_p", Columns: []string{"p_id"}, RefSchema: "db_src", RefTable: "z_parent", RefColumns: []string{"id"}},
			{Name: "fk_c_ext", Columns: []string{"p_id"}, RefSchema: "shared_ref_db", RefTable: "ext_tbl", RefColumns: []string{"id"}},
		},
	}
	srcParent := &dto.TableDesignSpec{
		Database: "db_src",
		Table:    "z_parent",
		Dialect:  dto.EngineMySQL,
		Engine:   "InnoDB",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   dto.EngineMySQL,
		TargetEngine:   dto.EngineMySQL,
		SourceDatabase: "db_src",
		TargetDatabase: "db_dst",
		SourceTables:   []*dto.TableDesignSpec{srcSame, srcMod, srcChild, srcParent},
		TargetTables:   []*dto.TableDesignSpec{dstSame, dstMod},
	})

	if got := findTable(t, res, "t_same_fk").Status; got != dto.SchemaDiffStatusIdentical {
		t.Fatalf("expected t_same_fk identical across MySQL DBs, got %s (fks=%+v)", got, findTable(t, res, "t_same_fk").FKDiffs)
	}
	modItem := findTable(t, res, "t_mod_fk")
	if modItem.Status != dto.SchemaDiffStatusModified || len(modItem.FKDiffs) != 0 {
		t.Fatalf("expected t_mod_fk modified with 0 FKDiffs, got status=%s fks=%+v", modItem.Status, modItem.FKDiffs)
	}
	if strings.Contains(modItem.SyncSQL, "DROP FOREIGN KEY") {
		t.Fatalf("t_mod_fk must NOT spuriously drop/re-add unchanged same-DB FK:\n%s", modItem.SyncSQL)
	}

	pPos := strings.Index(res.SyncSQL, "CREATE TABLE `db_dst`.`z_parent`")
	cPos := strings.Index(res.SyncSQL, "CREATE TABLE `db_dst`.`a_child`")
	if pPos < 0 || cPos < 0 || pPos >= cPos {
		t.Fatalf("expected z_parent (%d) before a_child (%d) via MySQL db-scope FK topo sort:\n%s", pPos, cPos, res.SyncSQL)
	}
	if strings.Contains(res.SyncSQL, "`db_src`") {
		t.Fatalf("same-DB MySQL RefSchema must be rewritten to unqualified reference, not leak `db_src`:\n%s", res.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, "REFERENCES `shared_ref_db`.`ext_tbl`") {
		t.Fatalf("external cross-DB MySQL RefSchema must be preserved verbatim:\n%s", res.SyncSQL)
	}
}
