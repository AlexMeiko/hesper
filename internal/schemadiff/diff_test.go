package schemadiff_test

import (
	"regexp"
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

func TestCompare_CrossSectionFKOrdering_PG_MySQL_SQLite(t *testing.T) {
	t.Run("PostgreSQL_DefersChildFKAfterParentUniqueIndex", func(t *testing.T) {
		srcParent := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
			},
		}
		dstParent := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
			},
		}
		srcChild := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_code", DataType: "VARCHAR(32)", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_child_pcode", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"code"}},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
			SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
			SourceTables: []*dto.TableDesignSpec{srcChild, srcParent},
			TargetTables: []*dto.TableDesignSpec{dstParent},
		})
		createIdxPos := strings.Index(res.SyncSQL, `CREATE UNIQUE INDEX "uq_parents_code"`)
		addFKPos := strings.Index(res.SyncSQL, `ALTER TABLE "public"."children" ADD CONSTRAINT "fk_child_pcode" FOREIGN KEY`)
		createChildPos := strings.Index(res.SyncSQL, `CREATE TABLE "public"."children"`)
		if createChildPos < 0 || createIdxPos < 0 || addFKPos < 0 {
			t.Fatalf("expected CREATE children, parent UNIQUE index, and deferred ADD CONSTRAINT FK:\n%s", res.SyncSQL)
		}
		if !(createChildPos < createIdxPos && createIdxPos < addFKPos) {
			t.Fatalf("expected CREATE children (%d) < CREATE UNIQUE INDEX (%d) < deferred ADD FK (%d):\n%s",
				createChildPos, createIdxPos, addFKPos, res.SyncSQL)
		}
		// CREATE TABLE children must NOT embed the deferred FK inline!
		if strings.Contains(res.SyncSQL[createChildPos:createIdxPos], "fk_child_pcode") {
			t.Fatalf("section-1 CREATE TABLE children must strip dependent FK:\n%s", res.SyncSQL)
		}
	})

	t.Run("MySQL_DefersChildFKAfterParentPKChange", func(t *testing.T) {
		srcParent := &dto.TableDesignSpec{
			Database: "db1", Table: "accounts", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "acct_no", DataType: "VARCHAR(32)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_acct_no", Unique: true, Columns: []string{"acct_no"}},
			},
		}
		dstParent := &dto.TableDesignSpec{
			Database: "db2", Table: "accounts", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			},
		}
		srcChild := &dto.TableDesignSpec{
			Database: "db1", Table: "ledger", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "acct_no", DataType: "VARCHAR(32)", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_ledger_acct", Columns: []string{"acct_no"}, RefSchema: "db1", RefTable: "accounts", RefColumns: []string{"acct_no"}},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineMySQL, TargetEngine: dto.EngineMySQL,
			SourceDatabase: "db1", TargetDatabase: "db2",
			SourceTables: []*dto.TableDesignSpec{srcChild, srcParent},
			TargetTables: []*dto.TableDesignSpec{dstParent},
		})
		alterParentPos := strings.Index(res.SyncSQL, "ALTER TABLE `db2`.`accounts`")
		deferFKPos := strings.Index(res.SyncSQL, "ALTER TABLE `db2`.`ledger`")
		if alterParentPos < 0 || deferFKPos < 0 || alterParentPos >= deferFKPos {
			t.Fatalf("expected MySQL parent ALTER (%d) before deferred ledger FK ALTER (%d):\n%s", alterParentPos, deferFKPos, res.SyncSQL)
		}
		if !strings.Contains(res.SyncSQL[deferFKPos:], "ADD CONSTRAINT `fk_ledger_acct` FOREIGN KEY") {
			t.Fatalf("expected deferred ADD CONSTRAINT fk_ledger_acct in Section 2b:\n%s", res.SyncSQL)
		}
	})

	t.Run("SQLite_DefersChildAndGrandchildCreateAfterParentRebuild", func(t *testing.T) {
		srcParent := &dto.TableDesignSpec{
			Database: "main", Table: "parents", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
			},
		}
		dstParent := &dto.TableDesignSpec{
			Database: "main", Table: "parents", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: true},
			},
		}
		srcChild := &dto.TableDesignSpec{
			Database: "main", Table: "children", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "parent_code", DataType: "TEXT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Columns: []string{"parent_code"}, RefTable: "parents", RefColumns: []string{"code"}},
			},
		}
		srcGrandchild := &dto.TableDesignSpec{
			Database: "main", Table: "grandchildren", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "child_id", DataType: "INTEGER", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Columns: []string{"child_id"}, RefTable: "children", RefColumns: []string{"id"}},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
			SourceDatabase: "main", TargetDatabase: "main",
			SourceTables: []*dto.TableDesignSpec{srcGrandchild, srcChild, srcParent},
			TargetTables: []*dto.TableDesignSpec{dstParent},
		})
		parentRebuildPos := strings.Index(res.SyncSQL, `-- 安全重建 SQLite 表 parents`)
		childCreatePos := strings.Index(res.SyncSQL, `CREATE TABLE "main"."children"`)
		grandchildCreatePos := strings.Index(res.SyncSQL, `CREATE TABLE "main"."grandchildren"`)
		if parentRebuildPos < 0 || childCreatePos < 0 || grandchildCreatePos < 0 {
			t.Fatalf("missing expected SQLite rebuild/create blocks:\n%s", res.SyncSQL)
		}
		if !(parentRebuildPos < childCreatePos && childCreatePos < grandchildCreatePos) {
			t.Fatalf("expected SQLite parent rebuild (%d) < children create (%d) < grandchildren create (%d):\n%s",
				parentRebuildPos, childCreatePos, grandchildCreatePos, res.SyncSQL)
		}
	})
}

func TestCompare_SQLiteAutoIndexBoundaryNoCollision(t *testing.T) {
	src := &dto.TableDesignSpec{
		Database: "main", Table: "t_auto", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "a,b", DataType: "TEXT"},
			{Name: "a", DataType: "TEXT"},
			{Name: "b", DataType: "TEXT"},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "sqlite_autoindex_t_auto_1", Unique: true, Columns: []string{"a,b"}},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "main", Table: "t_auto", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "a,b", DataType: "TEXT"},
			{Name: "a", DataType: "TEXT"},
			{Name: "b", DataType: "TEXT"},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "sqlite_autoindex_t_auto_1", Unique: true, Columns: []string{"a", "b"}},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
		SourceDatabase: "main", TargetDatabase: "main",
		SourceTables: []*dto.TableDesignSpec{src},
		TargetTables: []*dto.TableDesignSpec{dst},
	})
	item := findTable(t, res, "t_auto")
	if item.Status != dto.SchemaDiffStatusModified || len(item.IndexDiffs) != 2 {
		t.Fatalf(`UNIQUE("a,b") must NOT collide with UNIQUE(a, b); got status=%s indexDiffs=%+v`, item.Status, item.IndexDiffs)
	}
}

func TestCompare_SinglePairSelfReferencingFK(t *testing.T) {
	src := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "org_v2", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: true},
			{Name: "dept_id", DataType: "BIGINT", Nullable: true},
			{Name: "lead_id", DataType: "BIGINT", Nullable: true},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_self_parent", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "org_v2", RefColumns: []string{"id"}},
			{Name: "fk_self_lead", Columns: []string{"lead_id"}, RefSchema: "public", RefTable: "org_v2", RefColumns: []string{"id"}},
			{Name: "fk_dept", Columns: []string{"dept_id"}, RefSchema: "public", RefTable: "departments", RefColumns: []string{"id"}},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "org_v1", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: true},
			{Name: "dept_id", DataType: "BIGINT", Nullable: true},
			{Name: "lead_id", DataType: "BIGINT", Nullable: true},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_self_parent", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "org_v1", RefColumns: []string{"id"}},
			{Name: "fk_dept", Columns: []string{"dept_id"}, RefSchema: "public", RefTable: "departments", RefColumns: []string{"id"}},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
		SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
		SourceTables: []*dto.TableDesignSpec{src}, TargetTables: []*dto.TableDesignSpec{dst},
		SinglePairMode: true,
	})
	item := res.Tables[0]
	if item.Status != dto.SchemaDiffStatusModified {
		t.Fatalf("expected modified, got %s", item.Status)
	}
	// fk_self_parent must compare as UNCHANGED (only fk_self_lead is added)!
	if len(item.FKDiffs) != 1 || item.FKDiffs[0].Name != "fk_self_lead" || item.FKDiffs[0].Kind != dto.SchemaDiffChangeAdded {
		t.Fatalf("expected only fk_self_lead added (fk_self_parent unchanged), got: %+v", item.FKDiffs)
	}
	// SyncSQL must rewrite newly added self-ref fk_self_lead to target org_v1 and never touch fk_dept or org_v2!
	if !strings.Contains(res.SyncSQL, `REFERENCES "public"."org_v1" ("id")`) {
		t.Fatalf("expected rewritten self-ref REFERENCES org_v1 in SyncSQL:\n%s", res.SyncSQL)
	}
	if strings.Contains(res.SyncSQL, "org_v2") || strings.Contains(res.SyncSQL, "fk_self_parent") || strings.Contains(res.SyncSQL, "fk_dept") {
		t.Fatalf("unexpected org_v2 / unchanged FK mutation in SyncSQL:\n%s", res.SyncSQL)
	}
}

func TestCompare_PreserveDistinctCaseVariantTablesAndColumns(t *testing.T) {
	t.Run("MySQL_CaseSensitiveTablesNotOverwritten", func(t *testing.T) {
		upperSrc := &dto.TableDesignSpec{
			Database: "db1", Table: "Orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}
		lowerSrc := &dto.TableDesignSpec{
			Database: "db1", Table: "orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}},
		}
		upperDst := &dto.TableDesignSpec{
			Database: "db2", Table: "ORDERS", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineMySQL, TargetEngine: dto.EngineMySQL,
			SourceDatabase: "db1", TargetDatabase: "db2",
			SourceTables: []*dto.TableDesignSpec{upperSrc, lowerSrc},
			TargetTables: []*dto.TableDesignSpec{upperDst},
		})
		if res.Summary.TotalTables != 3 || res.Summary.OnlyInSource != 2 || res.Summary.OnlyInTarget != 1 {
			t.Fatalf("distinct case-variant tables must all be preserved without overwriting; got summary=%+v tables=%+v", res.Summary, res.Tables)
		}
		hasAmbiguityWarn := false
		for _, w := range res.Warnings {
			if strings.Contains(w, "仅大小写不同") {
				hasAmbiguityWarn = true
				break
			}
		}
		if !hasAmbiguityWarn {
			t.Fatalf("expected ambiguity warning for case-variant tables, got warnings=%v", res.Warnings)
		}
	})

	t.Run("CrossEngine_DistinctCaseColumnsPreserved", func(t *testing.T) {
		pgTbl := &dto.TableDesignSpec{
			Database: "pgdb", Schema: "public", Table: "items", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "Id", DataType: "TEXT", Nullable: true},
			},
		}
		myTbl := &dto.TableDesignSpec{
			Database: "mydb", Table: "items", Dialect: dto.EngineMySQL,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			},
		}
		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EngineMySQL,
			SourceDatabase: "pgdb", SourceSchema: "public", TargetDatabase: "mydb",
			SourceTables: []*dto.TableDesignSpec{pgTbl}, TargetTables: []*dto.TableDesignSpec{myTbl},
		})
		item := findTable(t, res, "items")
		if item.Status != dto.SchemaDiffStatusModified || len(item.ColumnDiffs) != 1 ||
			item.ColumnDiffs[0].Name != "Id" || item.ColumnDiffs[0].Kind != dto.SchemaDiffChangeAdded {
			t.Fatalf(`expected exact match on "id" and "Id" reported as added, got: %+v`, item.ColumnDiffs)
		}
	})
}

func TestCompare_LiteralSentinelSchemaNameAndUnnamedFKExactFirstPass(t *testing.T) {
	// 1. A schema literally named "<same_schema>" must NOT falsely match a local-schema FK!
	src := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "t_fk", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "ref_id", DataType: "BIGINT"},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_lit", Columns: []string{"ref_id"}, RefSchema: "<same_schema>", RefTable: "p", RefColumns: []string{"id"}},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "t_fk", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "ref_id", DataType: "BIGINT"},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_lit", Columns: []string{"ref_id"}, RefSchema: "public", RefTable: "p", RefColumns: []string{"id"}},
		},
	}
	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
		SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
		SourceTables: []*dto.TableDesignSpec{src}, TargetTables: []*dto.TableDesignSpec{dst},
	})
	item := findTable(t, res, "t_fk")
	if item.Status != dto.SchemaDiffStatusModified || len(item.FKDiffs) != 1 {
		t.Fatalf(`literal "<same_schema>" schema must differ from local schema "public", got: %+v`, item)
	}

	// 2. Unnamed FKs sharing the same anchor: exact-match pass runs across ALL unnamed source FKs
	//    before anchor fallback so modifying FK #1 does not steal FK #2's exact match!
	srcUnnamed := &dto.TableDesignSpec{
		Database: "main", Table: "t_unnamed", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "p_id", DataType: "INTEGER"},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Columns: []string{"p_id"}, RefTable: "p", RefColumns: []string{"id"}, OnDelete: "SET NULL"},
			{Columns: []string{"p_id"}, RefTable: "p", RefColumns: []string{"id"}, OnDelete: "RESTRICT"},
		},
	}
	dstUnnamed := &dto.TableDesignSpec{
		Database: "main", Table: "t_unnamed", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "p_id", DataType: "INTEGER"},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Columns: []string{"p_id"}, RefTable: "p", RefColumns: []string{"id"}, OnDelete: "RESTRICT"},
			{Columns: []string{"p_id"}, RefTable: "p", RefColumns: []string{"id"}, OnDelete: "CASCADE"},
		},
	}
	resUnnamed := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
		SourceDatabase: "main", TargetDatabase: "main",
		SourceTables: []*dto.TableDesignSpec{srcUnnamed}, TargetTables: []*dto.TableDesignSpec{dstUnnamed},
	})
	itemU := findTable(t, resUnnamed, "t_unnamed")
	if len(itemU.FKDiffs) != 1 || itemU.FKDiffs[0].Kind != dto.SchemaDiffChangeModified {
		t.Fatalf("expected exactly 1 modified unnamed FK (RESTRICT matched exactly, CASCADE->SET NULL modified), got: %+v", itemU.FKDiffs)
	}
}

func TestCompare_ModifiedToModifiedFKOrdering_PG_MySQL_SQLite(t *testing.T) {
	// `children` sorts alphabetically BEFORE `parents`; both tables are `modified`.
	// `parents` adds UNIQUE (code) in Section 2, while `children` adds an FK referencing `parents(code)`.
	t.Run("PostgreSQL", func(t *testing.T) {
		srcChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_id", DataType: "BIGINT", Nullable: false},
				{Name: "parent_code", DataType: "VARCHAR(32)", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_existing_id", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"id"}},
				{Name: "fk_child_pcode", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"code"}},
			},
		}
		dstChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_id", DataType: "BIGINT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_existing_id", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"id"}},
			},
		}
		srcParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
			},
		}
		dstParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
			SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
			SourceTables: []*dto.TableDesignSpec{srcChildren, srcParents},
			TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
		})
		addColPos := strings.Index(res.SyncSQL, `ALTER TABLE "public"."children" ADD COLUMN "parent_code"`)
		uqIdxPos := strings.Index(res.SyncSQL, `CREATE UNIQUE INDEX "uq_parents_code"`)
		addFKPos := strings.Index(res.SyncSQL, `ALTER TABLE "public"."children" ADD CONSTRAINT "fk_child_pcode" FOREIGN KEY`)
		if addColPos < 0 || uqIdxPos < 0 || addFKPos < 0 {
			t.Fatalf("missing expected PG modified-to-modified DDL blocks:\n%s", res.SyncSQL)
		}
		if !(addColPos < uqIdxPos && uqIdxPos < addFKPos) {
			t.Fatalf("expected children ADD COLUMN (%d) < parents UNIQUE INDEX (%d) < deferred children ADD FK (%d):\n%s",
				addColPos, uqIdxPos, addFKPos, res.SyncSQL)
		}
		if strings.Contains(res.SyncSQL, "fk_existing_id") {
			t.Fatalf("unchanged pre-existing FK fk_existing_id must NOT be dropped or re-added:\n%s", res.SyncSQL)
		}
	})

	t.Run("MySQL", func(t *testing.T) {
		srcChildren := &dto.TableDesignSpec{
			Database: "db1", Table: "children", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_code", DataType: "VARCHAR(32)", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_child_pcode", Columns: []string{"parent_code"}, RefSchema: "db1", RefTable: "parents", RefColumns: []string{"code"}},
			},
		}
		dstChildren := &dto.TableDesignSpec{
			Database: "db2", Table: "children", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_code", DataType: "VARCHAR(32)", Nullable: false},
			},
		}
		srcParents := &dto.TableDesignSpec{
			Database: "db1", Table: "parents", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
			},
		}
		dstParents := &dto.TableDesignSpec{
			Database: "db2", Table: "parents", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineMySQL, TargetEngine: dto.EngineMySQL,
			SourceDatabase: "db1", TargetDatabase: "db2",
			SourceTables: []*dto.TableDesignSpec{srcChildren, srcParents},
			TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
		})
		parentPos := strings.Index(res.SyncSQL, "ALTER TABLE `db2`.`parents`")
		childFKPos := strings.Index(res.SyncSQL, "ADD CONSTRAINT `fk_child_pcode` FOREIGN KEY")
		if parentPos < 0 || childFKPos < 0 || parentPos >= childFKPos {
			t.Fatalf("expected MySQL parents ALTER (%d) before deferred children ADD FK (%d):\n%s", parentPos, childFKPos, res.SyncSQL)
		}
	})

	t.Run("SQLite", func(t *testing.T) {
		srcChildren := &dto.TableDesignSpec{
			Database: "main", Table: "children", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "parent_code", DataType: "TEXT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Columns: []string{"parent_code"}, RefTable: "parents", RefColumns: []string{"code"}},
			},
		}
		dstChildren := &dto.TableDesignSpec{
			Database: "main", Table: "children", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "parent_code", DataType: "TEXT", Nullable: false},
			},
		}
		srcParents := &dto.TableDesignSpec{
			Database: "main", Table: "parents", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
			},
		}
		dstParents := &dto.TableDesignSpec{
			Database: "main", Table: "parents", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: true},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
			SourceDatabase: "main", TargetDatabase: "main",
			SourceTables: []*dto.TableDesignSpec{srcChildren, srcParents},
			TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
		})
		parentRebuildPos := strings.Index(res.SyncSQL, "-- 安全重建 SQLite 表 parents")
		childRebuildPos := strings.Index(res.SyncSQL, "-- 安全重建 SQLite 表 children")
		if parentRebuildPos < 0 || childRebuildPos < 0 || parentRebuildPos >= childRebuildPos {
			t.Fatalf("expected SQLite modified parent rebuild (%d) before modified child rebuild (%d):\n%s",
				parentRebuildPos, childRebuildPos, res.SyncSQL)
		}
		// Verify unique randomized temp guard table names are emitted and distinct across rebuilds!
		if strings.Contains(res.SyncSQL, `"__hesper_fk_check_guard"`) {
			t.Fatalf("expected unique randomized __hesper_fk_guard_<hex> name, not static __hesper_fk_check_guard:\n%s", res.SyncSQL)
		}
		guardMatches := regexp.MustCompile(`CREATE TEMP TABLE "(__hesper_fk_guard_[0-9a-f]{16})"`).FindAllStringSubmatch(res.SyncSQL, -1)
		if len(guardMatches) != 2 {
			t.Fatalf("expected exactly 2 randomized SQLite FK guard tables, got %d:\n%s", len(guardMatches), res.SyncSQL)
		}
		if guardMatches[0][1] == guardMatches[1][1] {
			t.Fatalf("expected distinct SQLite FK guard table names across rebuilds, both were %q", guardMatches[0][1])
		}
	})
}

func TestCompare_SinglePairSelfRefVsExternalSameLiteralName(t *testing.T) {
	// source.org_v2 references external table `org_v1` (NOT self-reference!),
	// while target.org_v1 references ITSELF `org_v1` (self-reference!).
	// Even though both have literal RefTable == "org_v1", aSelf != bSelf MUST report a refTable change,
	// AND automatic sync MUST mark it unsupported instead of silently turning an external FK into a self-ref!
	src := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "org_v2", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: true},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_parent", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "org_v1", RefColumns: []string{"id"}},
		},
	}
	dst := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "org_v1", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: true},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_parent", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "org_v1", RefColumns: []string{"id"}},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
		SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
		SourceTables: []*dto.TableDesignSpec{src}, TargetTables: []*dto.TableDesignSpec{dst},
		SinglePairMode: true,
	})
	item := res.Tables[0]
	if item.Status != dto.SchemaDiffStatusModified || len(item.FKDiffs) != 1 || item.FKDiffs[0].Kind != dto.SchemaDiffChangeModified {
		t.Fatalf("expected modified FK diff when aSelf != bSelf with same literal RefTable, got: %+v", item)
	}
	assertFieldChangesContain(t, "fk_parent", item.FKDiffs[0].Changes, "refTable")
	if len(item.UnsupportedReasons) == 0 {
		t.Fatalf("expected UnsupportedReasons blocking external FK collision with target table name, got: %+v", item)
	}
	if strings.Contains(res.SyncSQL, "ALTER TABLE") {
		t.Fatalf("must NOT emit executable ALTER TABLE converting external FK into self-ref:\n%s", res.SyncSQL)
	}
}

func TestCompare_DeferredFKPlanFailureNeverDropsExistingFKInStage2(t *testing.T) {
	// `children` currently has valid `fk_child_p` referencing `parents(id)`.
	// In source, `children` replaces `fk_child_p` with an unplannable deferred FK referencing `parents(code)`
	// (e.g. invalid PG FK modifier "BOGUS_STATE") while `parents` adds UNIQUE(code).
	// Stage 2 MUST NOT emit DROP CONSTRAINT "fk_child_p" when Stage 2b fails planning!
	srcChildren := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
			{Name: "parent_code", DataType: "VARCHAR(32)", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_child_p", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"code"}, Modifier: "BOGUS_STATE"},
		},
	}
	dstChildren := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "parent_id", DataType: "BIGINT", Nullable: false},
			{Name: "parent_code", DataType: "VARCHAR(32)", Nullable: false},
		},
		ForeignKeys: []dto.DesignerForeignKey{
			{Name: "fk_child_p", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"id"}},
		},
	}
	srcParents := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
		},
	}
	dstParents := &dto.TableDesignSpec{
		Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
		SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
		SourceTables: []*dto.TableDesignSpec{srcChildren, srcParents},
		TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
	})
	childItem := findTable(t, res, "children")
	if len(childItem.UnsupportedReasons) == 0 {
		t.Fatalf("expected UnsupportedReasons on children when deferred FK fails planning, got: %+v", childItem)
	}
	if strings.Contains(res.SyncSQL, `DROP CONSTRAINT "fk_child_p"`) {
		t.Fatalf("Stage 2 MUST NOT drop existing fk_child_p when Stage 2b replacement FK fails planning:\n%s", res.SyncSQL)
	}
	if !strings.Contains(childItem.SyncSQL, "-- [跳过修改表 children]") {
		t.Fatalf("expected skip comment for children, got:\n%s", childItem.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, `CREATE UNIQUE INDEX "uq_parents_code"`) {
		t.Fatalf("unrelated modified table parents should still emit its valid ALTER DDL:\n%s", res.SyncSQL)
	}
}

func TestCompare_SQLiteCyclicModifiedFKMovesSkippedCleanly(t *testing.T) {
	// t_alpha and t_beta form a 2-table FK dependency cycle in Section 2:
	// - t_alpha adds FK -> t_beta(new_key) while t_beta adds UNIQUE(new_key)
	// - t_beta adds FK -> t_alpha(new_key) while t_alpha adds UNIQUE(new_key)
	// Neither single-table rebuild order keeps every intermediate schema valid, so both MUST be skipped
	// with UnsupportedReasons + skip comment, while an independent modified table `t_ok` still rebuilds!
	srcAlpha := &dto.TableDesignSpec{
		Database: "main", Table: "t_alpha", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "new_key", DataType: "TEXT", Nullable: false},
			{Name: "beta_key", DataType: "TEXT"},
		},
		Indexes:     []dto.DesignerIndex{{Name: "uq_alpha_new", Unique: true, Columns: []string{"new_key"}}},
		ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"beta_key"}, RefTable: "t_beta", RefColumns: []string{"new_key"}}},
	}
	dstAlpha := &dto.TableDesignSpec{
		Database: "main", Table: "t_alpha", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "new_key", DataType: "TEXT", Nullable: false},
			{Name: "beta_key", DataType: "TEXT"},
		},
	}
	srcBeta := &dto.TableDesignSpec{
		Database: "main", Table: "t_beta", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "new_key", DataType: "TEXT", Nullable: false},
			{Name: "alpha_key", DataType: "TEXT"},
		},
		Indexes:     []dto.DesignerIndex{{Name: "uq_beta_new", Unique: true, Columns: []string{"new_key"}}},
		ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"alpha_key"}, RefTable: "t_alpha", RefColumns: []string{"new_key"}}},
	}
	dstBeta := &dto.TableDesignSpec{
		Database: "main", Table: "t_beta", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "new_key", DataType: "TEXT", Nullable: false},
			{Name: "alpha_key", DataType: "TEXT"},
		},
	}
	srcOK := &dto.TableDesignSpec{
		Database: "main", Table: "t_ok", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "label", DataType: "TEXT", Nullable: false},
		},
	}
	dstOK := &dto.TableDesignSpec{
		Database: "main", Table: "t_ok", Dialect: dto.EngineSQLite,
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true},
			{Name: "label", DataType: "TEXT", Nullable: true},
		},
	}

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
		SourceDatabase: "main", TargetDatabase: "main",
		SourceTables: []*dto.TableDesignSpec{srcAlpha, srcBeta, srcOK},
		TargetTables: []*dto.TableDesignSpec{dstAlpha, dstBeta, dstOK},
	})

	for _, name := range []string{"t_alpha", "t_beta"} {
		item := findTable(t, res, name)
		if len(item.UnsupportedReasons) == 0 {
			t.Fatalf("expected UnsupportedReasons for cyclic SQLite table %s", name)
		}
		if item.RequiresRebuild {
			t.Fatalf("cyclic skipped table %s must not claim RequiresRebuild=true", name)
		}
		if !strings.HasPrefix(item.SyncSQL, "-- [跳过修改表 "+name+"]") {
			t.Fatalf("expected skip comment for cyclic table %s, got:\n%s", name, item.SyncSQL)
		}
		if stmts := sqlsplit.Split(item.SyncSQL, sqlsplit.DialectSQLite); len(stmts) != 0 {
			t.Fatalf("cyclic table %s must not emit executable SQL statements, got: %+v", name, stmts)
		}
	}
	okItem := findTable(t, res, "t_ok")
	if !okItem.RequiresRebuild || !strings.Contains(okItem.SyncSQL, "BEGIN IMMEDIATE;") {
		t.Fatalf("independent modified table t_ok must still emit rebuild SQL, got:\n%s", okItem.SyncSQL)
	}
	hasCycleWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "循环外键约束依赖") {
			hasCycleWarn = true
			break
		}
	}
	if !hasCycleWarn {
		t.Fatalf("expected top-level cyclic warning, got: %v", res.Warnings)
	}
}

func TestCompare_TransitiveSkippedCreateAndModifiedParentPropagation(t *testing.T) {
	t.Run("SQLite_CyclicModifiedParentsSkipChildAndGrandchildCreates", func(t *testing.T) {
		// Cyclic modified parents: p <-> q
		// Deferred source-only child: c -> p(new_key)
		// Deferred source-only grandchild: g -> c(id)
		// Independent source-only table: indep (must still generate CREATE TABLE!)
		srcP := &dto.TableDesignSpec{
			Database: "main", Table: "p", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "new_key", DataType: "TEXT", Nullable: false},
				{Name: "q_key", DataType: "TEXT"},
			},
			Indexes:     []dto.DesignerIndex{{Name: "uq_p_new", Unique: true, Columns: []string{"new_key"}}},
			ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"q_key"}, RefTable: "q", RefColumns: []string{"new_key"}}},
		}
		dstP := &dto.TableDesignSpec{
			Database: "main", Table: "p", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "new_key", DataType: "TEXT", Nullable: false},
				{Name: "q_key", DataType: "TEXT"},
			},
		}
		srcQ := &dto.TableDesignSpec{
			Database: "main", Table: "q", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "new_key", DataType: "TEXT", Nullable: false},
				{Name: "p_key", DataType: "TEXT"},
			},
			Indexes:     []dto.DesignerIndex{{Name: "uq_q_new", Unique: true, Columns: []string{"new_key"}}},
			ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"p_key"}, RefTable: "p", RefColumns: []string{"new_key"}}},
		}
		dstQ := &dto.TableDesignSpec{
			Database: "main", Table: "q", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "new_key", DataType: "TEXT", Nullable: false},
				{Name: "p_key", DataType: "TEXT"},
			},
		}
		srcC := &dto.TableDesignSpec{
			Database: "main", Table: "c", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "p_key", DataType: "TEXT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"p_key"}, RefTable: "p", RefColumns: []string{"new_key"}}},
		}
		srcG := &dto.TableDesignSpec{
			Database: "main", Table: "g", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "c_id", DataType: "INTEGER", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"c_id"}, RefTable: "c", RefColumns: []string{"id"}}},
		}
		srcIndep := &dto.TableDesignSpec{
			Database: "main", Table: "indep", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "note", DataType: "TEXT"},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
			SourceDatabase: "main", TargetDatabase: "main",
			SourceTables: []*dto.TableDesignSpec{srcG, srcC, srcP, srcQ, srcIndep},
			TargetTables: []*dto.TableDesignSpec{dstP, dstQ},
		})

		for _, skippedName := range []string{"p", "q", "c", "g"} {
			item := findTable(t, res, skippedName)
			if len(item.UnsupportedReasons) == 0 {
				t.Fatalf("expected UnsupportedReasons on skipped table %s, got: %+v", skippedName, item)
			}
			if stmts := sqlsplit.Split(item.SyncSQL, sqlsplit.DialectSQLite); len(stmts) != 0 {
				t.Fatalf("skipped table %s must emit 0 executable statements, got:\n%s", skippedName, item.SyncSQL)
			}
		}
		for _, createdName := range []string{"c", "g"} {
			item := findTable(t, res, createdName)
			if !strings.HasPrefix(item.SyncSQL, "-- [跳过创建表 "+createdName+"]") {
				t.Fatalf("expected skip-create comment for %s, got:\n%s", createdName, item.SyncSQL)
			}
		}
		if strings.Contains(res.SyncSQL, `CREATE TABLE "main"."c"`) || strings.Contains(res.SyncSQL, `CREATE TABLE "main"."g"`) {
			t.Fatalf("SyncSQL must NOT create c or g when parent p/q cycle was skipped:\n%s", res.SyncSQL)
		}
		indepItem := findTable(t, res, "indep")
		if !strings.Contains(indepItem.SyncSQL, `CREATE TABLE "main"."indep"`) {
			t.Fatalf("independent new table indep must still generate CREATE TABLE, got:\n%s", indepItem.SyncSQL)
		}
	})

	t.Run("SQLite_UnsupportedSourceOnlyParentSkipsDependentChildCreate", func(t *testing.T) {
		srcUnsupParent := &dto.TableDesignSpec{
			Database: "main", Table: "unsup_parent", Dialect: dto.EngineSQLite,
			Columns:            []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
			UnsupportedReasons: []string{"virtual table unsupported"},
		}
		srcChild := &dto.TableDesignSpec{
			Database: "main", Table: "child_of_unsup", Dialect: dto.EngineSQLite,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "parent_id", DataType: "INTEGER", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{{Columns: []string{"parent_id"}, RefTable: "unsup_parent", RefColumns: []string{"id"}}},
		}
		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineSQLite, TargetEngine: dto.EngineSQLite,
			SourceDatabase: "main", TargetDatabase: "main",
			SourceTables: []*dto.TableDesignSpec{srcChild, srcUnsupParent},
		})
		childItem := findTable(t, res, "child_of_unsup")
		if len(childItem.UnsupportedReasons) == 0 || !strings.HasPrefix(childItem.SyncSQL, "-- [跳过创建表 child_of_unsup]") {
			t.Fatalf("expected child_of_unsup to be skipped cleanly when parent is unsupported, got: %+v", childItem)
		}
		if stmts := sqlsplit.Split(childItem.SyncSQL, sqlsplit.DialectSQLite); len(stmts) != 0 {
			t.Fatalf("child_of_unsup must emit 0 executable statements, got:\n%s", childItem.SyncSQL)
		}
	})

	t.Run("Postgres_SkippedStage1ParentSkipsChildCreateAndDependentModifiedTable", func(t *testing.T) {
		// bad_parent has an expression index (fails Create planning) -> skipped in Stage 1.
		// child_of_bad (only_in_source) and mod_refs_bad (modified) both reference bad_parent -> both skipped!
		// good_table (only_in_source) still creates cleanly!
		srcBadParent := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "bad_parent", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "TEXT"},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "idx_bad_expr", IsExpression: true, RawCreateSQL: `CREATE INDEX idx_bad_expr ON bad_parent (lower(code))`},
			},
		}
		srcChild := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "child_of_bad", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "bad_id", DataType: "BIGINT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_c_bad", Columns: []string{"bad_id"}, RefSchema: "public", RefTable: "bad_parent", RefColumns: []string{"id"}},
			},
		}
		srcMod := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "mod_refs_bad", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "bad_id", DataType: "BIGINT"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_m_bad", Columns: []string{"bad_id"}, RefSchema: "public", RefTable: "bad_parent", RefColumns: []string{"id"}},
			},
		}
		dstMod := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "mod_refs_bad", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "bad_id", DataType: "BIGINT"},
			},
		}
		srcGood := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "good_table", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
			SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
			SourceTables: []*dto.TableDesignSpec{srcChild, srcBadParent, srcMod, srcGood},
			TargetTables: []*dto.TableDesignSpec{dstMod},
		})
		for _, skippedName := range []string{"bad_parent", "child_of_bad", "mod_refs_bad"} {
			item := findTable(t, res, skippedName)
			if len(item.UnsupportedReasons) == 0 {
				t.Fatalf("expected UnsupportedReasons on %s, got: %+v", skippedName, item)
			}
			if stmts := sqlsplit.Split(item.SyncSQL, sqlsplit.DialectPostgres); len(stmts) != 0 {
				t.Fatalf("skipped table %s must emit 0 executable statements, got:\n%s", skippedName, item.SyncSQL)
			}
		}
		if !strings.Contains(findTable(t, res, "good_table").SyncSQL, `CREATE TABLE "public"."good_table"`) {
			t.Fatalf("independent good_table must still generate CREATE TABLE:\n%s", res.SyncSQL)
		}
	})
}

func TestCompare_PostgresSkippedLaterModifiedParentDoesNotDropChildFK(t *testing.T) {
	t.Run("ParentFailsExpressionIndex", func(t *testing.T) {
		// children sorts alphabetically BEFORE parents in Stage 2!
		// children moves fk_parent from parents(id) -> parents(code).
		// parents adds UNIQUE(code) AND an unsupported expression index, so parents is skipped later in Stage 2.
		// new_child (only_in_source) has a deferred FK to parents(code), and new_grandchild refs new_child(id).
		// indep_table (only_in_source) has no FK and must still be created cleanly!
		dstParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: false},
			},
		}
		srcParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}},
				{Name: "idx_parents_expr", IsExpression: true, RawCreateSQL: `CREATE INDEX idx_parents_expr ON parents (lower(code))`},
			},
		}
		dstChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_id", DataType: "BIGINT"},
				{Name: "parent_code", DataType: "TEXT"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_parent", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"id"}},
			},
		}
		srcChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_id", DataType: "BIGINT"},
				{Name: "parent_code", DataType: "TEXT"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_parent", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"code"}},
			},
		}
		srcNewChild := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "new_child", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_code", DataType: "TEXT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_new_child_parent", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"code"}},
			},
		}
		srcNewGrandchild := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "new_grandchild", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "child_id", DataType: "BIGINT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_new_gc_child", Columns: []string{"child_id"}, RefSchema: "public", RefTable: "new_child", RefColumns: []string{"id"}},
			},
		}
		srcIndep := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "indep_table", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
			SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
			SourceTables: []*dto.TableDesignSpec{srcChildren, srcParents, srcNewChild, srcNewGrandchild, srcIndep},
			TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
		})

		for _, name := range []string{"parents", "children", "new_child", "new_grandchild"} {
			item := findTable(t, res, name)
			if len(item.UnsupportedReasons) == 0 {
				t.Fatalf("expected UnsupportedReasons on %s, got: %+v", name, item)
			}
			if stmts := sqlsplit.Split(item.SyncSQL, sqlsplit.DialectPostgres); len(stmts) != 0 {
				t.Fatalf("skipped table %s must emit 0 executable statements, got:\n%s", name, item.SyncSQL)
			}
		}
		childItem := findTable(t, res, "children")
		if childItem.RequiresRebuild {
			t.Fatalf("skipped children must not report RequiresRebuild=true")
		}
		if !strings.HasPrefix(childItem.SyncSQL, "-- [跳过修改表 children]") {
			t.Fatalf("expected skip-modify comment for children, got:\n%s", childItem.SyncSQL)
		}
		if strings.Contains(res.SyncSQL, "DROP CONSTRAINT") {
			t.Fatalf("SyncSQL must NEVER drop children's existing fk_parent when parents is skipped:\n%s", res.SyncSQL)
		}
		if strings.Contains(res.SyncSQL, `CREATE TABLE "public"."new_child"`) || strings.Contains(res.SyncSQL, `CREATE TABLE "public"."new_grandchild"`) {
			t.Fatalf("SyncSQL must NOT create new_child or new_grandchild when parents is skipped:\n%s", res.SyncSQL)
		}
		if !strings.Contains(findTable(t, res, "indep_table").SyncSQL, `CREATE TABLE "public"."indep_table"`) {
			t.Fatalf("independent indep_table must still generate CREATE TABLE:\n%s", res.SyncSQL)
		}
	})

	t.Run("ParentBlockedBySkippedStage1Create", func(t *testing.T) {
		// bad_root fails Stage 1 -> parents (which refs bad_root) skipped in fixed-point ->
		// children (alphabetically before parents, moving fk_parent to parents(code)) also skipped with zero DROP CONSTRAINT!
		srcBadRoot := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "bad_root", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "tag", DataType: "TEXT"},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "idx_bad_root_expr", IsExpression: true, RawCreateSQL: `CREATE INDEX idx_bad_root_expr ON bad_root (lower(tag))`},
			},
		}
		dstParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: false},
				{Name: "root_id", DataType: "BIGINT"},
			},
		}
		srcParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "TEXT", Nullable: false},
				{Name: "root_id", DataType: "BIGINT"},
			},
			Indexes: []dto.DesignerIndex{{Name: "uq_parents_code", Unique: true, Columns: []string{"code"}}},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_parent_root", Columns: []string{"root_id"}, RefSchema: "public", RefTable: "bad_root", RefColumns: []string{"id"}},
			},
		}
		dstChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_id", DataType: "BIGINT"},
				{Name: "parent_code", DataType: "TEXT"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_parent", Columns: []string{"parent_id"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"id"}},
			},
		}
		srcChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_id", DataType: "BIGINT"},
				{Name: "parent_code", DataType: "TEXT"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_parent", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"code"}},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
			SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
			SourceTables: []*dto.TableDesignSpec{srcBadRoot, srcChildren, srcParents},
			TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
		})
		for _, name := range []string{"bad_root", "parents", "children"} {
			item := findTable(t, res, name)
			if len(item.UnsupportedReasons) == 0 {
				t.Fatalf("expected UnsupportedReasons on %s, got: %+v", name, item)
			}
			if stmts := sqlsplit.Split(item.SyncSQL, sqlsplit.DialectPostgres); len(stmts) != 0 {
				t.Fatalf("skipped table %s must emit 0 executable statements, got:\n%s", name, item.SyncSQL)
			}
		}
		if strings.Contains(res.SyncSQL, "DROP CONSTRAINT") {
			t.Fatalf("SyncSQL must NEVER emit DROP CONSTRAINT on children when parents is blocked by bad_root:\n%s", res.SyncSQL)
		}
	})

	t.Run("SkippedChildStillHoldingDroppedParentKeySkipsParent", func(t *testing.T) {
		dstParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "old_code", DataType: "TEXT", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{{Name: "uq_parents_old_code", Unique: true, Columns: []string{"old_code"}}},
		}
		srcParents := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "parents", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "old_code", DataType: "TEXT", Nullable: false},
			},
		}
		dstChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_code", DataType: "TEXT"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_child_old", Columns: []string{"parent_code"}, RefSchema: "public", RefTable: "parents", RefColumns: []string{"old_code"}},
			},
		}
		srcChildren := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: "children", Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "parent_code", DataType: "TEXT"},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "idx_child_expr", IsExpression: true, RawCreateSQL: `CREATE INDEX idx_child_expr ON children (lower(parent_code))`},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EnginePostgres, TargetEngine: dto.EnginePostgres,
			SourceDatabase: "app", SourceSchema: "public", TargetDatabase: "app", TargetSchema: "public",
			SourceTables: []*dto.TableDesignSpec{srcChildren, srcParents},
			TargetTables: []*dto.TableDesignSpec{dstChildren, dstParents},
		})
		for _, name := range []string{"children", "parents"} {
			item := findTable(t, res, name)
			if len(item.UnsupportedReasons) == 0 {
				t.Fatalf("expected UnsupportedReasons on %s, got: %+v", name, item)
			}
			if stmts := sqlsplit.Split(item.SyncSQL, sqlsplit.DialectPostgres); len(stmts) != 0 {
				t.Fatalf("skipped table %s must emit 0 executable statements, got:\n%s", name, item.SyncSQL)
			}
		}
	})
}

func TestCompare_MySQLCaseVariantFullCatalogFKResolution(t *testing.T) {
	t.Run("SkippedCreatedOrdersDoesNotBlockValidLowercaseOrders", func(t *testing.T) {
		// Case-sensitive MySQL catalog has BOTH:
		// - Orders (only_in_source, fails create planning via expression index -> skipped)
		// - orders (identical, exists in both source and target)
		// child_lower refs orders(id) -> MUST STILL CREATE CLEANLY!
		// child_upper refs Orders(id) -> MUST BE BLOCKED/SKIPPED!
		srcOrdersUpper := &dto.TableDesignSpec{
			Database: "app", Table: "Orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(64)"},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "idx_orders_expr", IsExpression: true, RawCreateSQL: `CREATE INDEX idx_orders_expr ON Orders ((lower(code)))`},
			},
		}
		ordersLower := &dto.TableDesignSpec{
			Database: "app", Table: "orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
			},
		}
		srcChildLower := &dto.TableDesignSpec{
			Database: "app", Table: "child_lower", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "order_id", DataType: "BIGINT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_cl_orders", Columns: []string{"order_id"}, RefTable: "orders", RefColumns: []string{"id"}},
			},
		}
		srcChildUpper := &dto.TableDesignSpec{
			Database: "app", Table: "child_upper", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "order_id", DataType: "BIGINT", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_cu_Orders", Columns: []string{"order_id"}, RefTable: "Orders", RefColumns: []string{"id"}},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineMySQL, TargetEngine: dto.EngineMySQL,
			SourceDatabase: "app", TargetDatabase: "app",
			SourceTables: []*dto.TableDesignSpec{srcOrdersUpper, ordersLower, srcChildLower, srcChildUpper},
			TargetTables: []*dto.TableDesignSpec{ordersLower},
		})

		lowerItem := findTable(t, res, "child_lower")
		if len(lowerItem.UnsupportedReasons) != 0 {
			t.Fatalf("child_lower referencing valid orders(id) must NOT be blocked by skipped Orders, got: %+v", lowerItem)
		}
		if !strings.Contains(lowerItem.SyncSQL, "CREATE TABLE `app`.`child_lower`") {
			t.Fatalf("expected CREATE TABLE for child_lower, got:\n%s", lowerItem.SyncSQL)
		}

		upperItem := findTable(t, res, "child_upper")
		if len(upperItem.UnsupportedReasons) == 0 || !strings.HasPrefix(upperItem.SyncSQL, "-- [跳过创建表 child_upper]") {
			t.Fatalf("child_upper referencing skipped Orders(id) must be blocked cleanly, got: %+v", upperItem)
		}
		if stmts := sqlsplit.Split(upperItem.SyncSQL, sqlsplit.DialectMySQL); len(stmts) != 0 {
			t.Fatalf("child_upper must emit 0 executable statements, got:\n%s", upperItem.SyncSQL)
		}
	})

	t.Run("SkippedModifiedOrdersDoesNotBlockValidLowercaseOrders", func(t *testing.T) {
		// Orders (modified, adds UNIQUE(code) + unsupported expression index -> skipped in Stage 2)
		// orders (identical, already has UNIQUE(code) in both source and target)
		// child_lower refs orders(code) -> MUST STILL CREATE CLEANLY in Stage 1 (not deferred or blocked)!
		// child_upper refs Orders(code) -> MUST BE BLOCKED/SKIPPED!
		dstOrdersUpper := &dto.TableDesignSpec{
			Database: "app", Table: "Orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(64)", Nullable: false},
			},
		}
		srcOrdersUpper := &dto.TableDesignSpec{
			Database: "app", Table: "Orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(64)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_Orders_code", Unique: true, Columns: []string{"code"}},
				{Name: "idx_Orders_expr", IsExpression: true, RawCreateSQL: `CREATE INDEX idx_Orders_expr ON Orders ((lower(code)))`},
			},
		}
		ordersLower := &dto.TableDesignSpec{
			Database: "app", Table: "orders", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "code", DataType: "VARCHAR(64)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{Name: "uq_orders_code", Unique: true, Columns: []string{"code"}},
			},
		}
		srcChildLower := &dto.TableDesignSpec{
			Database: "app", Table: "child_lower", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "order_code", DataType: "VARCHAR(64)", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_cl_orders_code", Columns: []string{"order_code"}, RefTable: "orders", RefColumns: []string{"code"}},
			},
		}
		srcChildUpper := &dto.TableDesignSpec{
			Database: "app", Table: "child_upper", Dialect: dto.EngineMySQL, Engine: "InnoDB",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "order_code", DataType: "VARCHAR(64)", Nullable: false},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{Name: "fk_cu_Orders_code", Columns: []string{"order_code"}, RefTable: "Orders", RefColumns: []string{"code"}},
			},
		}

		res := schemadiff.Compare(schemadiff.CompareInput{
			SourceEngine: dto.EngineMySQL, TargetEngine: dto.EngineMySQL,
			SourceDatabase: "app", TargetDatabase: "app",
			SourceTables: []*dto.TableDesignSpec{srcOrdersUpper, ordersLower, srcChildLower, srcChildUpper},
			TargetTables: []*dto.TableDesignSpec{dstOrdersUpper, ordersLower},
		})

		lowerItem := findTable(t, res, "child_lower")
		if len(lowerItem.UnsupportedReasons) != 0 {
			t.Fatalf("child_lower referencing valid orders(code) must NOT be blocked by skipped Orders, got: %+v", lowerItem)
		}
		if !strings.Contains(lowerItem.SyncSQL, "CREATE TABLE `app`.`child_lower`") {
			t.Fatalf("expected CREATE TABLE for child_lower, got:\n%s", lowerItem.SyncSQL)
		}

		upperItem := findTable(t, res, "child_upper")
		if len(upperItem.UnsupportedReasons) == 0 || !strings.HasPrefix(upperItem.SyncSQL, "-- [跳过创建表 child_upper]") {
			t.Fatalf("child_upper referencing skipped modified Orders(code) must be blocked cleanly, got: %+v", upperItem)
		}
		if stmts := sqlsplit.Split(upperItem.SyncSQL, sqlsplit.DialectMySQL); len(stmts) != 0 {
			t.Fatalf("child_upper must emit 0 executable statements, got:\n%s", upperItem.SyncSQL)
		}
	})
}
