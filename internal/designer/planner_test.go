package designer

import (
	"slices"
	"strings"
	"testing"

	"hesper/internal/dto"
)

func strPtr(s string) *string { return &s }

func TestBuildPlan_CreateTableAllFiveEngines(t *testing.T) {
	t.Run("MySQL_SingleStmt_FullFeatures", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect:        dto.EngineMySQL,
			Database:       "app_db",
			Mode:           dto.TableDesignModeCreate,
			ConnectionName: "prod-mysql",
			Draft: dto.TableDesignSpec{
				Table:     "orders",
				Engine:    "InnoDB",
				Charset:   "utf8mb4",
				Collation: "utf8mb4_0900_ai_ci",
				Comment:   "Order header's table",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1, AutoIncrement: true, Comment: "PK"},
					{Name: "customer_id", DataType: "BIGINT", Nullable: false},
					{Name: "status", DataType: "VARCHAR(32)", Nullable: false, DefaultExpr: strPtr("'pending'")},
					{Name: "amount", DataType: "DECIMAL(12,2)", Nullable: false, DefaultExpr: strPtr("0.00")},
					{Name: "doubled", DataType: "DECIMAL(12,2)", Nullable: true, IsGenerated: true, GeneratedExpr: "amount * 2", GeneratedStored: true},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "idx_orders_status", Columns: []string{"status"}, Unique: false, Method: "BTREE"},
					{Name: "uk_orders_cust_status", Columns: []string{"customer_id", "status"}, Unique: true},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_orders_cust", Columns: []string{"customer_id"}, RefTable: "customers", RefColumns: []string{"id"}, OnDelete: "RESTRICT", OnUpdate: "CASCADE"},
				},
				Checks: []dto.DesignerCheck{
					{Name: "chk_orders_amount", Expression: "amount >= 0"},
				},
			},
		})
		if err != nil {
			t.Fatalf("BuildPlan MySQL create: %v", err)
		}
		if !built.Plan.CanApply || built.Plan.PlanAtomicity != dto.AtomicitySingleStmt || len(built.Plan.Steps) != 1 {
			t.Fatalf("unexpected MySQL create plan: canApply=%v atom=%s steps=%d reasons=%v",
				built.Plan.CanApply, built.Plan.PlanAtomicity, len(built.Plan.Steps), built.Plan.UnsupportedReasons)
		}
		sql := built.Plan.Steps[0].SQL
		for _, want := range []string{
			"CREATE TABLE `app_db`.`orders`",
			"`id` BIGINT NOT NULL AUTO_INCREMENT COMMENT 'PK'",
			"`doubled` DECIMAL(12,2) GENERATED ALWAYS AS (amount * 2) STORED",
			"PRIMARY KEY (`id`)",
			"KEY `idx_orders_status` (`status`) USING BTREE",
			"UNIQUE KEY `uk_orders_cust_status` (`customer_id`, `status`)",
			"CONSTRAINT `fk_orders_cust` FOREIGN KEY (`customer_id`) REFERENCES `customers` (`id`) ON DELETE RESTRICT ON UPDATE CASCADE",
			"CONSTRAINT `chk_orders_amount` CHECK (amount >= 0)",
			"ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Order header''s table'",
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("MySQL CREATE SQL missing %q:\n%s", want, sql)
			}
		}
	})

	t.Run("PostgreSQL_Transactional_CompositePK_Identity_Comments", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect:  dto.EnginePostgres,
			Database: "app_db",
			Schema:   "sales",
			Mode:     dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "order_items",
				Comment: "Line items",
				Columns: []dto.DesignerColumn{
					{Name: "item_no", DataType: "INTEGER", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 2},
					{Name: "order_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
					{Name: "seq_id", DataType: "BIGINT", Nullable: false, IdentityKind: "always"},
					{Name: "qty", DataType: "INTEGER", Nullable: false, DefaultExpr: strPtr("1"), Comment: "Quantity"},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "idx_items_qty", Columns: []string{"qty"}, Method: "btree", WhereClause: "qty > 0"},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_items_order", Columns: []string{"order_id"}, RefSchema: "sales", RefTable: "orders", RefColumns: []string{"id"}, OnDelete: "CASCADE"},
				},
				Checks: []dto.DesignerCheck{
					{Name: "chk_qty", Expression: "qty > 0"},
				},
			},
		})
		if err != nil {
			t.Fatalf("BuildPlan PG create: %v", err)
		}
		if !built.Plan.CanApply || built.Plan.PlanAtomicity != dto.AtomicityTransactional || len(built.Plan.Steps) != 4 {
			t.Fatalf("unexpected PG create plan: canApply=%v atom=%s steps=%d", built.Plan.CanApply, built.Plan.PlanAtomicity, len(built.Plan.Steps))
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, `PRIMARY KEY ("order_id", "item_no")`) {
			t.Errorf("composite PK ordinal order wrong:\n%s", built.Plan.Steps[0].SQL)
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, `"seq_id" BIGINT GENERATED ALWAYS AS IDENTITY NOT NULL`) {
			t.Errorf("PG identity syntax wrong:\n%s", built.Plan.Steps[0].SQL)
		}
		if !strings.Contains(built.Plan.Steps[1].SQL, `CREATE INDEX "idx_items_qty" ON "sales"."order_items" USING btree ("qty") WHERE qty > 0`) {
			t.Errorf("PG partial index syntax wrong:\n%s", built.Plan.Steps[1].SQL)
		}
		if !strings.Contains(built.Plan.Steps[2].SQL, `COMMENT ON TABLE "sales"."order_items" IS 'Line items'`) {
			t.Errorf("PG table comment missing:\n%s", built.Plan.Steps[2].SQL)
		}
		if !strings.Contains(built.Plan.Steps[3].SQL, `COMMENT ON COLUMN "sales"."order_items"."qty" IS 'Quantity'`) {
			t.Errorf("PG column comment missing:\n%s", built.Plan.Steps[3].SQL)
		}
	})

	t.Run("SQLite_Transactional_AutoInc_Strict", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect:  dto.EngineSQLite,
			Database: "main",
			Mode:     dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:  "tasks",
				Strict: true,
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "INTEGER", PrimaryKey: true, AutoIncrement: true},
					{Name: "title", DataType: "TEXT", Nullable: false},
					{Name: "done", DataType: "INTEGER", Nullable: false, DefaultExpr: strPtr("0")},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "idx_tasks_done", Columns: []string{"done"}},
				},
				Checks: []dto.DesignerCheck{
					{Name: "chk_done", Expression: "done IN (0, 1)"},
				},
			},
		})
		if err != nil {
			t.Fatalf("BuildPlan SQLite create: %v", err)
		}
		if !built.Plan.CanApply || built.Plan.PlanAtomicity != dto.AtomicityTransactional || len(built.Plan.Steps) != 2 {
			t.Fatalf("unexpected SQLite create plan: %+v", built.Plan)
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, `"id" INTEGER PRIMARY KEY AUTOINCREMENT`) || !strings.HasSuffix(built.Plan.Steps[0].SQL, ") STRICT") {
			t.Errorf("unexpected SQLite CREATE TABLE:\n%s", built.Plan.Steps[0].SQL)
		}
	})

	t.Run("Oracle_CreateWithIndexAndComments_NonAtomicWarning", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect:  dto.EngineOracle,
			Database: "FREEPDB1",
			Schema:   "HESPER_OWNER",
			Mode:     dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "DESIGN_TEST",
				Comment: "Oracle table",
				Columns: []dto.DesignerColumn{
					{Name: "ID", DataType: "NUMBER(18)", PrimaryKey: true, IdentityKind: "by_default_on_null"},
					{Name: "NAME", DataType: "VARCHAR2(100 CHAR)", Nullable: false, DefaultExpr: strPtr("'N/A'"), Comment: "Display name"},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "IDX_DESIGN_NAME", Columns: []string{"NAME"}},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "FK_DESIGN_PARENT", Columns: []string{"ID"}, RefSchema: "HESPER_OWNER", RefTable: "PARENT_TBL", RefColumns: []string{"ID"}, OnDelete: "CASCADE"},
				},
				Checks: []dto.DesignerCheck{
					{Name: "CHK_NAME_LEN", Expression: "LENGTH(NAME) > 0"},
				},
			},
		})
		if err != nil {
			t.Fatalf("BuildPlan Oracle create: %v", err)
		}
		if !built.Plan.CanApply || built.Plan.PlanAtomicity != dto.AtomicityNonAtomic || len(built.Plan.Steps) != 4 {
			t.Fatalf("unexpected Oracle create plan: canApply=%v atom=%s steps=%d reasons=%v",
				built.Plan.CanApply, built.Plan.PlanAtomicity, len(built.Plan.Steps), built.Plan.UnsupportedReasons)
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, `"NAME" VARCHAR2(100 CHAR) DEFAULT 'N/A' NOT NULL`) {
			t.Errorf("Oracle DEFAULT must precede NOT NULL:\n%s", built.Plan.Steps[0].SQL)
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, `GENERATED BY DEFAULT ON NULL AS IDENTITY`) {
			t.Errorf("Oracle identity missing:\n%s", built.Plan.Steps[0].SQL)
		}
		if len(built.Plan.Warnings) == 0 {
			t.Errorf("expected implicit-commit multi-step warning for Oracle")
		}
	})
}

func TestBuildPlan_ValidationAndUnsupportedGuards(t *testing.T) {
	t.Run("RejectOracleFKOnUpdate", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle,
			Schema:  "HESPER_OWNER",
			Mode:    dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "T1",
				Columns: []dto.DesignerColumn{
					{Name: "ID", DataType: "NUMBER(10)", PrimaryKey: true},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "FK_1", Columns: []string{"ID"}, RefTable: "P1", RefColumns: []string{"ID"}, OnUpdate: "CASCADE"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if built.Plan.CanApply || len(built.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expected Oracle ON UPDATE FK rejection, got canApply=%v reasons=%v", built.Plan.CanApply, built.Plan.UnsupportedReasons)
		}
	})

	t.Run("RejectDuplicateColumnsAndEditingGeneratedColumn", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-1",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "price", DataType: "REAL"},
				{Name: "total", DataType: "REAL", IsGenerated: true, GeneratedExpr: "price * 2", GeneratedStored: true},
			},
		}
		built, err := BuildPlan(PlanInput{
			Dialect:       dto.EngineSQLite,
			Mode:          dto.TableDesignModeAlter,
			OriginalTable: "items",
			Original:      orig,
			Draft: dto.TableDesignSpec{
				Table: "items",
				Columns: []dto.DesignerColumn{
					{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
					{OriginalName: "price", Name: "price", DataType: "REAL"},
					{OriginalName: "total", Name: "total", DataType: "REAL", IsGenerated: true, GeneratedExpr: "price * 3", GeneratedStored: true},
					{Name: "PRICE", DataType: "REAL"}, // duplicate case-insensitive on SQLite
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if built.Plan.CanApply || len(built.Plan.UnsupportedReasons) < 2 {
			t.Fatalf("expected duplicate col & generated col edit blockers, got: %+v", built.Plan.UnsupportedReasons)
		}
	})

	t.Run("ReadOnlyPreviewStillBuildsSQLButDisablesApply", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect:  dto.EnginePostgres,
			Schema:   "public",
			Mode:     dto.TableDesignModeCreate,
			ReadOnly: true,
			Draft: dto.TableDesignSpec{
				Table:   "ro_preview",
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if built.Plan.CanApply {
			t.Fatalf("expected CanApply=false on ReadOnly")
		}
		if len(built.Plan.Steps) != 1 {
			t.Fatalf("expected preview SQL step even on ReadOnly, got %d", len(built.Plan.Steps))
		}
	})

	t.Run("SQLiteBlockRenameAndRebuildWithDependentViews", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-views",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "price", DataType: "TEXT", Nullable: true},
			},
			DependentViews: []dto.DesignerDependentView{
				{Name: "v_items", Definition: `CREATE VIEW v_items AS SELECT id, price FROM items`},
			},
		}
		built, err := BuildPlan(PlanInput{
			Dialect:       dto.EngineSQLite,
			Mode:          dto.TableDesignModeAlter,
			OriginalTable: "items",
			Original:      orig,
			Draft: dto.TableDesignSpec{
				Table: "items_v2", // simultaneous table rename + type change rebuild!
				Columns: []dto.DesignerColumn{
					{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
					{OriginalName: "price", Name: "price", DataType: "REAL", Nullable: false},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if built.Plan.CanApply || len(built.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expected simultaneous SQLite rename+rebuild with dependent views to fail closed, got canApply=%v reasons=%v",
				built.Plan.CanApply, built.Plan.UnsupportedReasons)
		}
	})
}

func TestBuildPlan_SQLiteNativeFastPathVsTwelveStepRebuild(t *testing.T) {
	orig := &dto.TableDesignSpec{
		Table:       "items",
		Fingerprint: "fp-sqlite-1",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true, AutoIncrement: true},
			{Name: "name", DataType: "TEXT", Nullable: true},
			{Name: "note", DataType: "TEXT", Nullable: true},
			{Name: "calc", DataType: "INTEGER", IsGenerated: true, GeneratedExpr: "id * 10", GeneratedStored: true},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "idx_items_name", Columns: []string{"name"}},
		},
		Triggers: []dto.DesignerTrigger{
			{Name: "trg_items_ins", Definition: `CREATE TRIGGER trg_items_ins AFTER INSERT ON items BEGIN SELECT 1; END`},
		},
		DependentViews: []dto.DesignerDependentView{
			{
				Name:       "v_items",
				Definition: `CREATE VIEW v_items AS SELECT id, name FROM items`,
				InsteadOfTriggers: []dto.DesignerTrigger{
					{Name: "trg_v_items_ins", TargetView: "v_items", Definition: `CREATE TRIGGER trg_v_items_ins INSTEAD OF INSERT ON v_items BEGIN INSERT INTO items(name) VALUES (NEW.name); END`},
					{Name: "trg_v_items_upd", TargetView: "v_items", Definition: `CREATE TRIGGER trg_v_items_upd INSTEAD OF UPDATE ON v_items BEGIN UPDATE items SET name = NEW.name WHERE id = OLD.id; END`},
				},
			},
			{
				Name:       "v_items_top",
				Definition: `CREATE VIEW v_items_top AS SELECT id, name FROM v_items WHERE id > 0`,
			},
		},
	}

	t.Run("NativeFastPath_AddNullableColRenameColAddIndex", func(t *testing.T) {
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[2].OriginalName = "note"
		draft.Columns[2].Name = "remarks"
		draft.Columns = append(draft.Columns, dto.DesignerColumn{
			Name: "tag", DataType: "TEXT", Nullable: true, DefaultExpr: strPtr("'default'"),
		})
		draft.Indexes = append(draft.Indexes, dto.DesignerIndex{
			Name: "idx_items_tag", Columns: []string{"tag"},
		})

		built, err := BuildPlan(PlanInput{
			Dialect:       dto.EngineSQLite,
			Database:      "main",
			Mode:          dto.TableDesignModeAlter,
			OriginalTable: "items",
			Original:      orig,
			Draft:         draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !built.Plan.CanApply || built.Plan.RequiresTableRebuild || built.SQLiteRebuild {
			t.Fatalf("expected SQLite native fast path, got rebuild=%v canApply=%v reasons=%v",
				built.Plan.RequiresTableRebuild, built.Plan.CanApply, built.Plan.UnsupportedReasons)
		}
		if built.Plan.PlanAtomicity != dto.AtomicityTransactional || len(built.Plan.Steps) != 3 {
			t.Fatalf("expected 3 native steps, got %d: %+v", len(built.Plan.Steps), built.Plan.Steps)
		}
	})

	t.Run("TwelveStepRebuild_PreservesDependentViewsAndInsteadOfTriggers", func(t *testing.T) {
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].OriginalName = "name"
		draft.Columns[1].Nullable = false // nullability change forces 12-step rebuild!
		draft.Columns[2].OriginalName = "note"
		draft.Columns[2].Name = "remarks" // column rename mapped in INSERT...SELECT!
		draft.Checks = append(draft.Checks, dto.DesignerCheck{Name: "chk_name", Expression: "length(name) > 0"})

		built, err := BuildPlan(PlanInput{
			Dialect:       dto.EngineSQLite,
			Database:      "main",
			Mode:          dto.TableDesignModeAlter,
			OriginalTable: "items",
			Original:      orig,
			Draft:         draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !built.Plan.CanApply || !built.Plan.RequiresTableRebuild || !built.SQLiteRebuild {
			t.Fatalf("expected SQLite 12-step rebuild, got rebuild=%v canApply=%v reasons=%v",
				built.Plan.RequiresTableRebuild, built.Plan.CanApply, built.Plan.UnsupportedReasons)
		}
		if !slices.Equal(built.Plan.AffectedViews, []string{"v_items", "v_items_top"}) {
			t.Fatalf("unexpected AffectedViews: %v", built.Plan.AffectedViews)
		}
		for _, wantTrig := range []string{"trg_items_ins", "trg_v_items_ins", "trg_v_items_upd"} {
			if !slices.Contains(built.Plan.AffectedTriggers, wantTrig) {
				t.Errorf("AffectedTriggers missing %q: %v", wantTrig, built.Plan.AffectedTriggers)
			}
		}

		// Verify strict topological order of SQLite rebuild steps:
		// 0: DROP VIEW v_items_top (reverse order!)
		// 1: DROP VIEW v_items
		// 2: CREATE TABLE __hesper_rebuild_items
		// 3: INSERT INTO __hesper_rebuild_items ("id", "name", "remarks") SELECT "id", "name", "note" FROM "main"."items" (skips generated col!)
		// 4: DROP TABLE items
		// 5: ALTER TABLE __hesper_rebuild_items RENAME TO items
		// 6: CREATE INDEX idx_items_name
		// 7: CREATE TRIGGER trg_items_ins
		// 8: CREATE VIEW v_items
		// 9: CREATE TRIGGER trg_v_items_ins
		// 10: CREATE TRIGGER trg_v_items_upd
		// 11: CREATE VIEW v_items_top
		// 12: SELECT 1 FROM "main"."v_items" WHERE 0 (verify recreated view resolves!)
		// 13: SELECT 1 FROM "main"."v_items_top" WHERE 0 (verify recreated chained view resolves!)
		// 14: EXPLAIN INSERT INTO "main"."v_items" DEFAULT VALUES (compile-check trg_v_items_ins!)
		// 15: EXPLAIN UPDATE "main"."v_items" SET ... WHERE 0 (compile-check trg_v_items_upd!)
		// 16: PRAGMA "main".foreign_key_check
		if len(built.ExecSteps) != 17 {
			t.Fatalf("expected 17 rebuild steps, got %d:\n%+v", len(built.ExecSteps), built.Plan.Steps)
		}
		if !strings.Contains(built.ExecSteps[0].SQL, `DROP VIEW IF EXISTS "main"."v_items_top"`) {
			t.Errorf("step 0 should drop dependent leaf view first: %s", built.ExecSteps[0].SQL)
		}
		if !strings.Contains(built.ExecSteps[1].SQL, `DROP VIEW IF EXISTS "main"."v_items"`) {
			t.Errorf("step 1 should drop base view second: %s", built.ExecSteps[1].SQL)
		}
		wantCopy := `INSERT INTO "main"."__hesper_rebuild_items" ("id", "name", "remarks") SELECT "id", "name", "note" FROM "main"."items"`
		if built.ExecSteps[3].SQL != wantCopy {
			t.Errorf("data copy SQL mismatch:\ngot:  %s\nwant: %s", built.ExecSteps[3].SQL, wantCopy)
		}
		if built.ExecSteps[8].SQL != orig.DependentViews[0].Definition {
			t.Errorf("step 8 should restore v_items verbatim: %s", built.ExecSteps[8].SQL)
		}
		if built.ExecSteps[9].SQL != orig.DependentViews[0].InsteadOfTriggers[0].Definition ||
			built.ExecSteps[10].SQL != orig.DependentViews[0].InsteadOfTriggers[1].Definition {
			t.Errorf("steps 9/10 should restore INSTEAD OF triggers verbatim")
		}
		if built.ExecSteps[11].SQL != orig.DependentViews[1].Definition {
			t.Errorf("step 11 should restore v_items_top verbatim: %s", built.ExecSteps[11].SQL)
		}
		if built.ExecSteps[12].Kind != StepKindSQLiteViewCheck ||
			built.ExecSteps[12].CheckView != "v_items" ||
			built.ExecSteps[12].SQL != `SELECT 1 FROM "main"."v_items" WHERE 0` {
			t.Errorf("step 12 must verify v_items view, got kind=%s view=%q sql=%q", built.ExecSteps[12].Kind, built.ExecSteps[12].CheckView, built.ExecSteps[12].SQL)
		}
		if built.ExecSteps[13].Kind != StepKindSQLiteViewCheck ||
			built.ExecSteps[13].CheckView != "v_items_top" ||
			built.ExecSteps[13].SQL != `SELECT 1 FROM "main"."v_items_top" WHERE 0` {
			t.Errorf("step 13 must verify v_items_top view, got kind=%s view=%q sql=%q", built.ExecSteps[13].Kind, built.ExecSteps[13].CheckView, built.ExecSteps[13].SQL)
		}
		if built.ExecSteps[14].Kind != StepKindSQLiteTriggerCheck ||
			built.ExecSteps[14].CheckView != "v_items" ||
			built.ExecSteps[14].CheckTrigger != "trg_v_items_ins" ||
			built.ExecSteps[14].CheckTriggerEvent != "INSERT" {
			t.Errorf("step 14 must verify trg_v_items_ins INSERT trigger, got %+v", built.ExecSteps[14])
		}
		if built.ExecSteps[15].Kind != StepKindSQLiteTriggerCheck ||
			built.ExecSteps[15].CheckView != "v_items" ||
			built.ExecSteps[15].CheckTrigger != "trg_v_items_upd" ||
			built.ExecSteps[15].CheckTriggerEvent != "UPDATE" {
			t.Errorf("step 15 must verify trg_v_items_upd UPDATE trigger, got %+v", built.ExecSteps[15])
		}
		if strings.Contains(built.ExecSteps[15].Preview.SQL, "SET ...") || !strings.HasPrefix(built.ExecSteps[15].Preview.SQL, "-- ") {
			t.Errorf("unconditional INSTEAD OF UPDATE preview must be a valid comment without SET ... placeholder, got: %q", built.ExecSteps[15].Preview.SQL)
		}
		if built.ExecSteps[16].Kind != StepKindSQLiteFKCheck {
			t.Errorf("final step must be StepKindSQLiteFKCheck, got %s", built.ExecSteps[16].Kind)
		}
	})
}

func TestBuildPlan_MySQLMariaDBAndOracleAlter(t *testing.T) {
	t.Run("MySQL_CombinedSingleStmt_And_MariaDB_DropConstraint", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "users",
			Engine:      "InnoDB",
			Charset:     "utf8mb4",
			Fingerprint: "fp-my",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true, AutoIncrement: true},
				{Name: "age", DataType: "INT", Nullable: true},
			},
			Checks: []dto.DesignerCheck{
				{Name: "chk_age", Expression: "age >= 0"},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].OriginalName = "age"
		draft.Columns[1].Name = "years"
		draft.Columns[1].Nullable = false
		draft.Columns = append(draft.Columns, dto.DesignerColumn{Name: "bio", DataType: "VARCHAR(200)", Nullable: true})
		draft.Checks = nil

		myBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "users", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if myBuilt.Plan.PlanAtomicity != dto.AtomicitySingleStmt || len(myBuilt.Plan.Steps) != 1 {
			t.Fatalf("expected MySQL single-stmt ALTER, got atom=%s steps=%d", myBuilt.Plan.PlanAtomicity, len(myBuilt.Plan.Steps))
		}
		if !strings.Contains(myBuilt.Plan.Steps[0].SQL, "DROP CHECK `chk_age`") {
			t.Errorf("MySQL should use DROP CHECK:\n%s", myBuilt.Plan.Steps[0].SQL)
		}

		mariaBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMariaDB, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "users", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(mariaBuilt.Plan.Steps[0].SQL, "DROP CONSTRAINT `chk_age`") {
			t.Errorf("MariaDB should use DROP CONSTRAINT:\n%s", mariaBuilt.Plan.Steps[0].SQL)
		}

		// Adding table rename makes MySQL multi-step AtomicityNonAtomic with honest warning.
		draft.Table = "members"
		multiBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "users", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if multiBuilt.Plan.PlanAtomicity != dto.AtomicityNonAtomic || len(multiBuilt.Plan.Steps) != 2 || len(multiBuilt.Plan.Warnings) == 0 {
			t.Fatalf("expected MySQL multi-step NonAtomic + warning, got atom=%s steps=%d warnings=%v",
				multiBuilt.Plan.PlanAtomicity, len(multiBuilt.Plan.Steps), multiBuilt.Plan.Warnings)
		}
	})

	t.Run("Oracle_AlterOmitsRedundantNotNull_AvoidsORA01442", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "EMP",
			Schema:      "HESPER_OWNER",
			Fingerprint: "fp-ora",
			Columns: []dto.DesignerColumn{
				{Name: "ID", DataType: "NUMBER(18)", Nullable: false, PrimaryKey: true},
				{Name: "TITLE", DataType: "VARCHAR2(50 CHAR)", Nullable: false},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].OriginalName = "TITLE"
		draft.Columns[1].DataType = "VARCHAR2(120 CHAR)" // still NOT NULL -> must NOT emit redundant NOT NULL!
		draft.Columns[1].Comment = "Updated title"

		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "HESPER_OWNER", Mode: dto.TableDesignModeAlter,
			OriginalTable: "EMP", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !built.Plan.CanApply || len(built.Plan.Steps) != 2 || built.Plan.PlanAtomicity != dto.AtomicityNonAtomic {
			t.Fatalf("unexpected Oracle alter plan: %+v", built.Plan)
		}
		if strings.Contains(built.Plan.Steps[0].SQL, "NOT NULL") {
			t.Errorf("Oracle MODIFY must omit redundant NOT NULL (prevents ORA-01442):\n%s", built.Plan.Steps[0].SQL)
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, `MODIFY ("TITLE" VARCHAR2(120 CHAR))`) {
			t.Errorf("unexpected Oracle MODIFY SQL:\n%s", built.Plan.Steps[0].SQL)
		}
	})
}

func TestBuildPlan_AuditRegressions_CheckParensIndexMethodsAndSQLiteExprIndex(t *testing.T) {
	t.Run("QuoteAwareCheckParens_CompoundAndQuotedParen", func(t *testing.T) {
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres,
			Schema:  "public",
			Mode:    dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "checks_tbl",
				Columns: []dto.DesignerColumn{
					{Name: "a", DataType: "INTEGER", PrimaryKey: true},
					{Name: "b", DataType: "INTEGER"},
					{Name: "status", DataType: "TEXT"},
				},
				Checks: []dto.DesignerCheck{
					{Name: "chk_compound", Expression: "(a > 0) AND (b > 0)"},
					{Name: "chk_quote_paren", Expression: "(status <> ')')"},
					{Name: "chk_nested", Expression: "((a > 0) AND (b > 0))"},
				},
			},
		})
		if err != nil || !built.Plan.CanApply {
			t.Fatalf("expected valid check plan: err=%v reasons=%v", err, built.Plan.UnsupportedReasons)
		}
		sql := built.Plan.Steps[0].SQL
		for _, want := range []string{
			`CONSTRAINT "chk_compound" CHECK ((a > 0) AND (b > 0))`,
			`CONSTRAINT "chk_quote_paren" CHECK (status <> ')')`,
			`CONSTRAINT "chk_nested" CHECK ((a > 0) AND (b > 0))`,
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("CREATE TABLE CHECK SQL missing %q:\n%s", want, sql)
			}
		}

		// Diffing "(a > 0) AND (b > 0)" against "((a > 0) AND (b > 0))" and "(status <> ')')" against "status <> ')'" must be a no-op!
		orig := &dto.TableDesignSpec{
			Table:       "checks_tbl",
			Fingerprint: "fp-chk",
			Columns: []dto.DesignerColumn{
				{Name: "a", DataType: "INTEGER", PrimaryKey: true},
				{Name: "b", DataType: "INTEGER"},
				{Name: "status", DataType: "TEXT"},
			},
			Checks: []dto.DesignerCheck{
				{OriginalName: "chk_compound", Name: "chk_compound", Expression: "((a > 0) AND (b > 0))"},
				{OriginalName: "chk_quote_paren", Name: "chk_quote_paren", Expression: "(status <> ')')"},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Checks[0].Expression = "(a > 0) AND (b > 0)"
		draft.Checks[1].Expression = "status <> ')'"
		alterBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "checks_tbl", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(alterBuilt.Plan.UnsupportedReasons) != 0 || len(alterBuilt.Plan.Steps) != 0 {
			t.Fatalf("equivalent CHECK expressions must produce 0 alter steps & 0 blockers, got steps=%+v reasons=%v",
				alterBuilt.Plan.Steps, alterBuilt.Plan.UnsupportedReasons)
		}
	})

	t.Run("Oracle_BitmapAndNormalDefaultNormalization", func(t *testing.T) {
		// Create with BITMAP succeeds and emits CREATE BITMAP INDEX.
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "HESPER_OWNER", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "FACT_TBL",
				Columns: []dto.DesignerColumn{{Name: "ID", DataType: "NUMBER(18)", PrimaryKey: true}, {Name: "FLAG", DataType: "VARCHAR2(8 CHAR)"}},
				Indexes: []dto.DesignerIndex{{Name: "IDX_FACT_FLAG", Columns: []string{"FLAG"}, Method: "BITMAP"}},
			},
		})
		if err != nil || !built.Plan.CanApply || len(built.Plan.Steps) != 2 {
			t.Fatalf("Oracle BITMAP create failed: err=%v plan=%+v", err, built.Plan)
		}
		if !strings.Contains(built.Plan.Steps[1].SQL, `CREATE BITMAP INDEX "HESPER_OWNER"."IDX_FACT_FLAG"`) {
			t.Errorf("expected CREATE BITMAP INDEX, got: %s", built.Plan.Steps[1].SQL)
		}

		// UNIQUE + BITMAP on Oracle must be rejected cleanly.
		badBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "HESPER_OWNER", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "FACT_TBL",
				Columns: []dto.DesignerColumn{{Name: "ID", DataType: "NUMBER(18)", PrimaryKey: true}, {Name: "FLAG", DataType: "VARCHAR2(8 CHAR)"}},
				Indexes: []dto.DesignerIndex{{Name: "IDX_BAD", Columns: []string{"FLAG"}, Unique: true, Method: "BITMAP"}},
			},
		})
		if err != nil || badBuilt.Plan.CanApply || len(badBuilt.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expected Oracle UNIQUE + BITMAP rejection, got plan=%+v err=%v", badBuilt.Plan, err)
		}

		// Diffing inspected Method="NORMAL" against draft Method="" must NOT trigger spurious DROP+CREATE!
		orig := &dto.TableDesignSpec{
			Table:       "FACT_TBL",
			Schema:      "HESPER_OWNER",
			Fingerprint: "fp-ora-idx",
			Columns:     []dto.DesignerColumn{{Name: "ID", DataType: "NUMBER(18)", PrimaryKey: true}, {Name: "FLAG", DataType: "VARCHAR2(8 CHAR)"}},
			Indexes:     []dto.DesignerIndex{{OriginalName: "IDX_FLAG", Name: "IDX_FLAG", Columns: []string{"FLAG"}, Method: "NORMAL"}},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Indexes[0].Method = ""
		noOpBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "HESPER_OWNER", Mode: dto.TableDesignModeAlter,
			OriginalTable: "FACT_TBL", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(noOpBuilt.Plan.UnsupportedReasons) != 0 || len(noOpBuilt.Plan.Steps) != 0 {
			t.Fatalf("Oracle NORMAL vs empty index method must be no-op with 0 blockers, got steps=%+v reasons=%v",
				noOpBuilt.Plan.Steps, noOpBuilt.Plan.UnsupportedReasons)
		}
	})

	t.Run("MySQL_FulltextPrefixAndBtreeDefaultNormalization", func(t *testing.T) {
		// Create with FULLTEXT emits FULLTEXT KEY (never USING FULLTEXT!).
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "articles",
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}, {Name: "body", DataType: "TEXT"}},
				Indexes: []dto.DesignerIndex{{Name: "ft_body", Columns: []string{"body"}, Method: "FULLTEXT"}},
			},
		})
		if err != nil || !built.Plan.CanApply {
			t.Fatalf("MySQL FULLTEXT create failed: err=%v plan=%+v", err, built.Plan)
		}
		if !strings.Contains(built.Plan.Steps[0].SQL, "FULLTEXT KEY `ft_body` (`body`)") ||
			strings.Contains(built.Plan.Steps[0].SQL, "USING FULLTEXT") {
			t.Errorf("MySQL FULLTEXT create SQL wrong:\n%s", built.Plan.Steps[0].SQL)
		}

		// UNIQUE + FULLTEXT must be rejected cleanly.
		badBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "articles",
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}, {Name: "body", DataType: "TEXT"}},
				Indexes: []dto.DesignerIndex{{Name: "ft_bad", Columns: []string{"body"}, Unique: true, Method: "FULLTEXT"}},
			},
		})
		if err != nil || badBuilt.Plan.CanApply || len(badBuilt.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expected MySQL UNIQUE + FULLTEXT rejection, got plan=%+v err=%v", badBuilt.Plan, err)
		}

		// Alter: add FULLTEXT emits ADD FULLTEXT INDEX; untouched BTREE vs "" emits no spurious DROP+CREATE!
		orig := &dto.TableDesignSpec{
			Table:       "articles",
			Fingerprint: "fp-my-ft",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "BIGINT", PrimaryKey: true},
				{Name: "title", DataType: "VARCHAR(120)"},
				{Name: "body", DataType: "TEXT"},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "idx_title", Name: "idx_title", Columns: []string{"title"}, Method: "BTREE"},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Indexes[0].Method = "" // default == BTREE -> no-op for idx_title!
		draft.Indexes = append(draft.Indexes, dto.DesignerIndex{Name: "ft_body", Columns: []string{"body"}, Method: "FULLTEXT"})
		alterBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "articles", Original: orig, Draft: draft,
		})
		if err != nil || !alterBuilt.Plan.CanApply || len(alterBuilt.Plan.Steps) != 1 {
			t.Fatalf("MySQL FULLTEXT alter failed: err=%v plan=%+v", err, alterBuilt.Plan)
		}
		alterSQL := alterBuilt.Plan.Steps[0].SQL
		if strings.Contains(alterSQL, "DROP INDEX `idx_title`") {
			t.Errorf("MySQL BTREE vs empty method triggered spurious DROP INDEX:\n%s", alterSQL)
		}
		if !strings.Contains(alterSQL, "ADD FULLTEXT INDEX `ft_body` (`body`)") || strings.Contains(alterSQL, "USING FULLTEXT") {
			t.Errorf("MySQL ADD FULLTEXT INDEX SQL wrong:\n%s", alterSQL)
		}
	})

	t.Run("SQLite_BlockRenameAndRebuildWithSurvivingExpressionIndex", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "users",
			Fingerprint: "fp-sq-expr",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{Name: "email", DataType: "TEXT", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{
					OriginalName: "idx_users_lower_email",
					Name:         "idx_users_lower_email",
					IsExpression: true,
					RawCreateSQL: `CREATE INDEX idx_users_lower_email ON users (lower(email));`,
				},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Table = "accounts"          // table rename!
		draft.Columns[1].Nullable = false // forces rebuild!
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "users", Original: orig, Draft: draft,
		})
		if err != nil {
			t.Fatal(err)
		}
		if built.Plan.CanApply || len(built.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expected SQLite rename+rebuild with surviving expression index to be blocked, got plan=%+v", built.Plan)
		}
	})

	t.Run("PGAndOracle_RejectColumnReorderingAndInsertBeforeExisting", func(t *testing.T) {
		for _, dialect := range []dto.EngineType{dto.EnginePostgres, dto.EngineOracle} {
			orig := &dto.TableDesignSpec{
				Table:       "items",
				Schema:      "public",
				Fingerprint: "fp-order",
				Columns: []dto.DesignerColumn{
					{OriginalName: "a", Name: "a", DataType: "INT", PrimaryKey: true},
					{OriginalName: "b", Name: "b", DataType: "INT"},
				},
			}
			// Reordering existing columns b before a must be blocked!
			reorderDraft := cloneTableDesignSpec(*orig)
			reorderDraft.Columns = []dto.DesignerColumn{orig.Columns[1], orig.Columns[0]}
			b1, err := BuildPlan(PlanInput{
				Dialect: dialect, Schema: "public", Mode: dto.TableDesignModeAlter,
				OriginalTable: "items", Original: orig, Draft: reorderDraft,
			})
			if err != nil || b1.Plan.CanApply || len(b1.Plan.UnsupportedReasons) == 0 {
				t.Fatalf("%s reorder existing cols must be rejected: err=%v plan=%+v", dialect, err, b1.Plan)
			}

			// Inserting new column before existing column b must be blocked!
			insertMidDraft := cloneTableDesignSpec(*orig)
			insertMidDraft.Columns = []dto.DesignerColumn{
				orig.Columns[0],
				{Name: "mid", DataType: "INT", Nullable: true},
				orig.Columns[1],
			}
			b2, err := BuildPlan(PlanInput{
				Dialect: dialect, Schema: "public", Mode: dto.TableDesignModeAlter,
				OriginalTable: "items", Original: orig, Draft: insertMidDraft,
			})
			if err != nil || b2.Plan.CanApply || len(b2.Plan.UnsupportedReasons) == 0 {
				t.Fatalf("%s insert column before existing col must be rejected: err=%v plan=%+v", dialect, err, b2.Plan)
			}

			// Positive control: appending a new column at the end + adding a CHECK constraint succeeds
			// with ADD COLUMN in Step 0 and ADD CONSTRAINT in Step 1.
			appendDraft := cloneTableDesignSpec(*orig)
			appendDraft.Columns = append(appendDraft.Columns, dto.DesignerColumn{Name: "good_col", DataType: "TEXT", Nullable: true})
			appendDraft.Checks = append(appendDraft.Checks, dto.DesignerCheck{Name: "chk_b_valid", Expression: "b >= 0"})
			b3, err := BuildPlan(PlanInput{
				Dialect: dialect, Schema: "public", Mode: dto.TableDesignModeAlter,
				OriginalTable: "items", Original: orig, Draft: appendDraft,
			})
			if err != nil || !b3.Plan.CanApply || len(b3.Plan.Steps) != 2 ||
				!strings.Contains(b3.Plan.Steps[0].SQL, "ADD") ||
				!strings.Contains(b3.Plan.Steps[1].SQL, "ADD CONSTRAINT") {
				t.Fatalf("%s append col + check positive control failed: err=%v plan=%+v", dialect, err, b3.Plan)
			}
		}
	})

	t.Run("PG_UniqueConstraintDrop_CollationSchema_CheckModifier", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "docs",
			Schema:      "app",
			Fingerprint: "fp-pg-meta",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "text", CollationSchema: "pg_catalog", Collation: "C"},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "uq_docs_code", Name: "uq_docs_code", Unique: true, Columns: []string{"code"}, ConstraintName: "uq_docs_code"},
			},
			Checks: []dto.DesignerCheck{
				{OriginalName: "chk_code", Name: "chk_code", Expression: "length(code) > 0", Modifier: "NOT VALID"},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].CollationSchema = "custom_sch"
		draft.Columns[1].Collation = "my_ci"
		draft.Indexes = nil // drop constraint-owned unique index -> must emit ALTER TABLE DROP CONSTRAINT!
		draft.Checks[0].Modifier = "NO INHERIT"
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "docs", Original: orig, Draft: draft,
		})
		if err != nil || !built.Plan.CanApply {
			t.Fatalf("PG constraint/collation/modifier alter failed: err=%v plan=%+v", err, built.Plan)
		}
		allSQL := ""
		for _, s := range built.Plan.Steps {
			allSQL += s.SQL + "\n"
		}
		for _, want := range []string{
			`ALTER TABLE "app"."docs" DROP CONSTRAINT "uq_docs_code"`,
			`COLLATE "custom_sch"."my_ci"`,
			`ADD CONSTRAINT "chk_code" CHECK (length(code) > 0) NO INHERIT`,
		} {
			if !strings.Contains(allSQL, want) {
				t.Errorf("PG alter SQL missing %q:\n%s", want, allSQL)
			}
		}
	})

	t.Run("MySQL_RejectSetDefault_OnUpdate_PrefixLengths_QuoteAwareEnum", func(t *testing.T) {
		// Reject InnoDB FK SET DEFAULT.
		badFK, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table:   "child",
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "INT", PrimaryKey: true}, {Name: "pid", DataType: "INT"}},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_p", Columns: []string{"pid"}, RefTable: "parent", RefColumns: []string{"id"}, OnDelete: "SET DEFAULT"},
				},
			},
		})
		if err != nil || badFK.Plan.CanApply || len(badFK.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expected MySQL ON DELETE SET DEFAULT rejection, got plan=%+v err=%v", badFK.Plan, err)
		}

		// Preserve OnUpdateExpr, PrefixLengths, and detect ENUM('pending') -> ENUM('PENDING')!
		orig := &dto.TableDesignSpec{
			Table:       "events",
			Fingerprint: "fp-ev",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true, AutoIncrement: true},
				{OriginalName: "state", Name: "state", DataType: "enum('pending','done')", Nullable: false},
				{OriginalName: "updated_at", Name: "updated_at", DataType: "timestamp(6)", Nullable: false, DefaultExpr: strPtr("CURRENT_TIMESTAMP(6)"), OnUpdateExpr: "CURRENT_TIMESTAMP(6)"},
				{OriginalName: "code", Name: "code", DataType: "varchar(255)", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "idx_code", Name: "idx_code", Columns: []string{"code"}, PrefixLengths: []int{8}},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[1].DataType = "enum('PENDING','done')" // case change INSIDE quotes MUST trigger MODIFY!
		draft.Indexes[0].PrefixLengths = []int{16}           // prefix length change MUST rebuild index!

		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "events", Original: orig, Draft: draft,
		})
		if err != nil || !built.Plan.CanApply {
			t.Fatalf("MySQL OnUpdate/Prefix/ENUM alter failed: err=%v plan=%+v", err, built.Plan)
		}
		sql := built.Plan.Steps[0].SQL
		for _, want := range []string{
			"MODIFY COLUMN `state` enum('PENDING','done')",
			"ADD INDEX `idx_code` (`code`(16))",
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("MySQL alter SQL missing %q:\n%s", want, sql)
			}
		}

		// Creating table preserves ON UPDATE CURRENT_TIMESTAMP(6) and prefix length (8)!
		cBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: *orig,
		})
		if err != nil || !cBuilt.Plan.CanApply {
			t.Fatalf("MySQL create failed: err=%v plan=%+v", err, cBuilt.Plan)
		}
		cSQL := cBuilt.Plan.Steps[0].SQL
		if !strings.Contains(cSQL, "ON UPDATE CURRENT_TIMESTAMP(6)") || !strings.Contains(cSQL, "KEY `idx_code` (`code`(8))") {
			t.Errorf("MySQL CREATE missing OnUpdateExpr or PrefixLength:\n%s", cSQL)
		}
	})

	t.Run("TopologicalColumnRenames_And_CycleRejection", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "t_ren",
			Schema:      "HESPER_OWNER",
			Fingerprint: "fp-ren",
			Columns: []dto.DesignerColumn{
				{OriginalName: "ID", Name: "ID", DataType: "NUMBER(10)", PrimaryKey: true},
				{OriginalName: "A", Name: "A", DataType: "VARCHAR2(20)"},
				{OriginalName: "B", Name: "B", DataType: "VARCHAR2(20)"},
			},
		}
		// Chain: A -> B, B -> D. Planner MUST emit B -> D BEFORE A -> B!
		chainDraft := cloneTableDesignSpec(*orig)
		chainDraft.Columns[1].Name = "B"
		chainDraft.Columns[2].Name = "D"
		for _, dialect := range []dto.EngineType{dto.EngineOracle, dto.EnginePostgres, dto.EngineSQLite} {
			built, err := BuildPlan(PlanInput{
				Dialect: dialect, Schema: "HESPER_OWNER", Database: "main", Mode: dto.TableDesignModeAlter,
				OriginalTable: "t_ren", Original: orig, Draft: chainDraft,
			})
			if err != nil || !built.Plan.CanApply || len(built.Plan.Steps) != 2 {
				t.Fatalf("%s chain rename failed: err=%v plan=%+v", dialect, err, built.Plan)
			}
			if !strings.Contains(built.Plan.Steps[0].SQL, `RENAME COLUMN "B" TO "D"`) ||
				!strings.Contains(built.Plan.Steps[1].SQL, `RENAME COLUMN "A" TO "B"`) {
				t.Errorf("%s chain rename order wrong:\n0: %s\n1: %s", dialect, built.Plan.Steps[0].SQL, built.Plan.Steps[1].SQL)
			}
		}

		// Cycle: A -> B, B -> A must be rejected with 0 steps on Oracle/PG/SQLite fast path!
		cycleDraft := cloneTableDesignSpec(*orig)
		cycleDraft.Columns[1].Name = "B"
		cycleDraft.Columns[2].Name = "A"
		for _, dialect := range []dto.EngineType{dto.EngineOracle, dto.EnginePostgres, dto.EngineSQLite} {
			built, err := BuildPlan(PlanInput{
				Dialect: dialect, Schema: "HESPER_OWNER", Database: "main", Mode: dto.TableDesignModeAlter,
				OriginalTable: "t_ren", Original: orig, Draft: cycleDraft,
			})
			if err != nil || built.Plan.CanApply || len(built.Plan.UnsupportedReasons) == 0 || len(built.Plan.Steps) != 0 {
				t.Fatalf("%s cycle rename must fail closed with 0 steps: err=%v plan=%+v", dialect, err, built.Plan)
			}
		}
	})

	t.Run("SQLite_GeneratedNotNullCollate_PrimaryKeyDesc_DeferrableFK_VerbatimIndex", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-sq-meta",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true, PrimaryKeyDesc: true},
				{OriginalName: "parent_id", Name: "parent_id", DataType: "INTEGER", Nullable: true},
				{OriginalName: "name", Name: "name", DataType: "TEXT", Nullable: true},
				{OriginalName: "upper_name", Name: "upper_name", DataType: "TEXT", Nullable: false, IsGenerated: true, GeneratedExpr: "upper(name)", GeneratedStored: true, Collation: "NOCASE"},
			},
			Indexes: []dto.DesignerIndex{
				{
					OriginalName: "idx_items_name_ci",
					Name:         "idx_items_name_ci",
					Columns:      []string{"name"},
					RawCreateSQL: `CREATE INDEX idx_items_name_ci ON items (name COLLATE NOCASE DESC);`,
				},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{
					OriginalName: "fk_parent",
					Name:         "fk_parent",
					Columns:      []string{"parent_id"},
					RefTable:     "parents",
					RefColumns:   []string{"id"},
					OnDelete:     "CASCADE",
					Deferrable:   "DEFERRABLE INITIALLY DEFERRED",
				},
			},
		}
		draft := cloneTableDesignSpec(*orig)
		draft.Columns[2].Nullable = false // force 12-step rebuild!
		built, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: orig, Draft: draft,
		})
		if err != nil || !built.Plan.CanApply || !built.SQLiteRebuild {
			t.Fatalf("SQLite metadata rebuild failed: err=%v plan=%+v", err, built.Plan)
		}
		createStep := built.ExecSteps[0].SQL
		for _, want := range []string{
			`"id" INTEGER PRIMARY KEY DESC`,
			`"upper_name" TEXT GENERATED ALWAYS AS (upper(name)) STORED NOT NULL COLLATE NOCASE`,
			`DEFERRABLE INITIALLY DEFERRED`,
		} {
			if !strings.Contains(createStep, want) {
				t.Errorf("SQLite rebuild CREATE TABLE missing %q:\n%s", want, createStep)
			}
		}
		foundVerbatimIdx := false
		for _, st := range built.ExecSteps {
			if st.SQL == `CREATE INDEX idx_items_name_ci ON items (name COLLATE NOCASE DESC)` {
				foundVerbatimIdx = true
				break
			}
		}
		if !foundVerbatimIdx {
			t.Errorf("expected unchanged SQLite standalone index to replay RawCreateSQL verbatim preserving COLLATE NOCASE DESC; steps=%+v", built.Plan.Steps)
		}
	})

	t.Run("PG_UniqueConstraintRenameAndStructuralBlock_And_CreateNotValidCheckSplit", func(t *testing.T) {
		orig := &dto.TableDesignSpec{
			Table:       "docs",
			Schema:      "app",
			Fingerprint: "fp-pg-uq",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "text"},
				{OriginalName: "slug", Name: "slug", DataType: "text"},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "uq_docs_code", Name: "uq_docs_code", Unique: true, Columns: []string{"code"}, ConstraintName: "uq_docs_code"},
			},
		}

		// 1. Rename-only on PG UNIQUE constraint emits RENAME CONSTRAINT (never DROP + CREATE UNIQUE INDEX).
		renDraft := cloneTableDesignSpec(*orig)
		renDraft.Indexes[0].Name = "uq_docs_code_v2"
		bRen, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "docs", Original: orig, Draft: renDraft,
		})
		if err != nil || !bRen.Plan.CanApply || len(bRen.Plan.Steps) != 1 {
			t.Fatalf("PG unique constraint rename failed: err=%v plan=%+v", err, bRen.Plan)
		}
		wantRen := `ALTER TABLE "app"."docs" RENAME CONSTRAINT "uq_docs_code" TO "uq_docs_code_v2"`
		if bRen.Plan.Steps[0].SQL != wantRen {
			t.Errorf("PG unique constraint rename SQL mismatch:\ngot:  %s\nwant: %s", bRen.Plan.Steps[0].SQL, wantRen)
		}

		// 2. Structural edit (columns changed) on PG UNIQUE constraint MUST be blocked!
		modColsDraft := cloneTableDesignSpec(*orig)
		modColsDraft.Indexes[0].Columns = []string{"code", "slug"}
		bModCols, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "docs", Original: orig, Draft: modColsDraft,
		})
		if err != nil || bModCols.Plan.CanApply || len(bModCols.Plan.UnsupportedReasons) == 0 || len(bModCols.Plan.Steps) != 0 {
			t.Fatalf("PG unique constraint column edit must be blocked: err=%v plan=%+v", err, bModCols.Plan)
		}

		// 3. Structural edit (toggling Unique=false) on PG UNIQUE constraint MUST be blocked!
		modUniqDraft := cloneTableDesignSpec(*orig)
		modUniqDraft.Indexes[0].Unique = false
		bModUniq, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "app", Mode: dto.TableDesignModeAlter,
			OriginalTable: "docs", Original: orig, Draft: modUniqDraft,
		})
		if err != nil || bModUniq.Plan.CanApply || len(bModUniq.Plan.UnsupportedReasons) == 0 || len(bModUniq.Plan.Steps) != 0 {
			t.Fatalf("PG unique constraint Unique=false edit must be blocked: err=%v plan=%+v", err, bModUniq.Plan)
		}

		// 4. PG CREATE TABLE splits NOT VALID CHECK into standalone ALTER TABLE ADD CONSTRAINT ... NOT VALID
		//    while keeping plain NO INHERIT inline inside CREATE TABLE.
		cBuilt, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "events",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "qty", DataType: "integer"},
				},
				Checks: []dto.DesignerCheck{
					{Name: "chk_no_inherit", Expression: "qty >= 0", Modifier: "NO INHERIT"},
					{Name: "chk_not_valid", Expression: "qty < 1000", Modifier: "NOT VALID"},
					{Name: "chk_both", Expression: "qty <> 999", Modifier: "NO INHERIT NOT VALID"},
				},
			},
		})
		if err != nil || !cBuilt.Plan.CanApply || len(cBuilt.Plan.Steps) != 3 {
			t.Fatalf("PG create with NOT VALID checks expected 3 steps: err=%v plan=%+v", err, cBuilt.Plan)
		}
		if strings.Contains(cBuilt.Plan.Steps[0].SQL, "NOT VALID") {
			t.Errorf("PG CREATE TABLE must NOT contain NOT VALID (ignored by PG 16):\n%s", cBuilt.Plan.Steps[0].SQL)
		}
		if !strings.Contains(cBuilt.Plan.Steps[0].SQL, `CONSTRAINT "chk_no_inherit" CHECK (qty >= 0) NO INHERIT`) {
			t.Errorf("PG CREATE TABLE should retain NO INHERIT inline:\n%s", cBuilt.Plan.Steps[0].SQL)
		}
		if cBuilt.Plan.Steps[1].SQL != `ALTER TABLE "public"."events" ADD CONSTRAINT "chk_not_valid" CHECK (qty < 1000) NOT VALID` {
			t.Errorf("step 1 NOT VALID mismatch: %s", cBuilt.Plan.Steps[1].SQL)
		}
		if cBuilt.Plan.Steps[2].SQL != `ALTER TABLE "public"."events" ADD CONSTRAINT "chk_both" CHECK (qty <> 999) NO INHERIT NOT VALID` {
			t.Errorf("step 2 NO INHERIT NOT VALID mismatch: %s", cBuilt.Plan.Steps[2].SQL)
		}
	})

	t.Run("MySQLAndMariaDB_RejectNonEmptyFKDeferrable", func(t *testing.T) {
		for _, dialect := range []dto.EngineType{dto.EngineMySQL, dto.EngineMariaDB} {
			built, err := BuildPlan(PlanInput{
				Dialect: dialect, Database: "app", Mode: dto.TableDesignModeCreate,
				Draft: dto.TableDesignSpec{
					Table: "child",
					Columns: []dto.DesignerColumn{
						{Name: "id", DataType: "BIGINT", PrimaryKey: true},
						{Name: "parent_id", DataType: "BIGINT"},
					},
					ForeignKeys: []dto.DesignerForeignKey{
						{
							Name:       "fk_parent",
							Columns:    []string{"parent_id"},
							RefTable:   "parent",
							RefColumns: []string{"id"},
							Deferrable: "DEFERRABLE INITIALLY DEFERRED",
						},
					},
				},
			})
			if err != nil || built.Plan.CanApply || len(built.Plan.UnsupportedReasons) == 0 {
				t.Fatalf("%s must reject non-empty fk.Deferrable: err=%v plan=%+v", dialect, err, built.Plan)
			}
		}
	})

	t.Run("SQLite_PrimaryKeyTableLevel_TableRenameIndexRewrite_And_TriggerUpdateOfGuard", func(t *testing.T) {
		// 1. PrimaryKeyTableLevel=true emits table-level PRIMARY KEY ("id" DESC) (rowid alias),
		//    whereas PrimaryKeyTableLevel=false emits inline "id" INTEGER PRIMARY KEY DESC (non-rowid alias).
		tblLevelSpec := dto.TableDesignSpec{
			Table: "pk_tbl",
			Columns: []dto.DesignerColumn{
				{Name: "id", DataType: "INTEGER", Nullable: true, PrimaryKey: true, PrimaryKeyDesc: true, PrimaryKeyTableLevel: true},
				{Name: "val", DataType: "TEXT", Nullable: true},
			},
		}
		bTbl, err := BuildPlan(PlanInput{Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeCreate, Draft: tblLevelSpec})
		if err != nil || !bTbl.Plan.CanApply {
			t.Fatalf("SQLite table-level PK DESC create failed: err=%v plan=%+v", err, bTbl.Plan)
		}
		sqlTbl := bTbl.Plan.Steps[0].SQL
		if strings.Contains(sqlTbl, `"id" INTEGER PRIMARY KEY`) || !strings.Contains(sqlTbl, `PRIMARY KEY ("id" DESC)`) {
			t.Errorf("expected table-level PRIMARY KEY (\"id\" DESC) without inline PK:\n%s", sqlTbl)
		}
		if strings.Contains(sqlTbl, `"id" INTEGER NOT NULL`) {
			t.Errorf("nullable table-level INTEGER PRIMARY KEY DESC rowid alias should not force NOT NULL:\n%s", sqlTbl)
		}

		// Toggling PrimaryKeyTableLevel from true -> false triggers 12-step rebuild!
		origPK := cloneTableDesignSpec(tblLevelSpec)
		origPK.Fingerprint = "fp-pk-tl"
		origPK.Columns[0].OriginalName = "id"
		origPK.Columns[1].OriginalName = "val"
		draftInline := cloneTableDesignSpec(origPK)
		draftInline.Columns[0].PrimaryKeyTableLevel = false
		bToggle, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "pk_tbl", Original: &origPK, Draft: draftInline,
		})
		if err != nil || !bToggle.Plan.CanApply || !bToggle.SQLiteRebuild {
			t.Fatalf("toggling PrimaryKeyTableLevel must trigger SQLite rebuild: err=%v plan=%+v", err, bToggle.Plan)
		}
		if !strings.Contains(bToggle.ExecSteps[0].SQL, `"id" INTEGER PRIMARY KEY DESC`) {
			t.Errorf("expected inline PRIMARY KEY DESC after toggling PrimaryKeyTableLevel=false:\n%s", bToggle.ExecSteps[0].SQL)
		}

		// 2. Table rename + rebuild rewrites ONLY ON <old> -> ON "<new>" in unchanged standalone index RawCreateSQL!
		origIdx := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-idx-ren",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "TEXT", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{
					OriginalName: "idx_code_ci",
					Name:         "idx_code_ci",
					Columns:      []string{"code"},
					WhereClause:  "code IS NOT NULL",
					RawCreateSQL: `CREATE INDEX idx_code_ci ON items (code COLLATE NOCASE DESC) WHERE code IS NOT NULL;`,
				},
			},
		}
		draftRenameIdx := cloneTableDesignSpec(*origIdx)
		draftRenameIdx.Table = "items_v2"
		draftRenameIdx.Columns[1].Nullable = false // force rebuild + table rename!
		bIdxRen, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: origIdx, Draft: draftRenameIdx,
		})
		if err != nil || !bIdxRen.Plan.CanApply || !bIdxRen.SQLiteRebuild {
			t.Fatalf("SQLite table rename + rebuild index rewrite failed: err=%v plan=%+v", err, bIdxRen.Plan)
		}
		wantRewritten := `CREATE INDEX idx_code_ci ON "items_v2" (code COLLATE NOCASE DESC) WHERE code IS NOT NULL`
		foundRewritten := false
		for _, st := range bIdxRen.ExecSteps {
			if st.SQL == wantRewritten {
				foundRewritten = true
				break
			}
		}
		if !foundRewritten {
			t.Errorf("expected index RawCreateSQL rewritten to %q; steps=%+v", wantRewritten, bIdxRen.Plan.Steps)
		}

		// Malformed/unrecognized RawCreateSQL during table rename must block safely!
		badIdxOrig := cloneTableDesignSpec(*origIdx)
		badIdxOrig.Indexes[0].RawCreateSQL = `CREATE INDEX idx_code_ci ON other_table (code COLLATE NOCASE DESC)`
		bIdxBad, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: &badIdxOrig, Draft: draftRenameIdx,
		})
		if err != nil || bIdxBad.Plan.CanApply || len(bIdxBad.Plan.UnsupportedReasons) == 0 || len(bIdxBad.Plan.Steps) != 0 {
			t.Fatalf("unrewritable index RawCreateSQL on rename must block: err=%v plan=%+v", err, bIdxBad.Plan)
		}

		// 3. Trigger UPDATE OF <cols> guard: blocks renaming/dropping referenced column, allows unrelated triggers!
		origTrg := &dto.TableDesignSpec{
			Table:       "products",
			Fingerprint: "fp-trg",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
				{OriginalName: "price", Name: "price", DataType: "REAL", Nullable: true},
			},
			Triggers: []dto.DesignerTrigger{
				{
					Name:       "trg_price_upd",
					Definition: `CREATE TRIGGER trg_price_upd AFTER UPDATE OF "price" ON products BEGIN SELECT 1; END`,
				},
				{
					Name:       "trg_title_upd",
					Definition: `CREATE TRIGGER trg_title_upd AFTER UPDATE OF title ON products BEGIN SELECT 1; END`,
				},
				{
					Name:       "trg_ins",
					Definition: `CREATE TRIGGER trg_ins AFTER INSERT ON products BEGIN SELECT 1; END`,
				},
			},
		}
		// Renaming `price` -> `unit_price` with rebuild MUST be blocked due to trg_price_upd!
		draftRenPrice := cloneTableDesignSpec(*origTrg)
		draftRenPrice.Columns[2].Name = "unit_price"
		draftRenPrice.Columns[2].Nullable = false
		bTrgRen, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "products", Original: origTrg, Draft: draftRenPrice,
		})
		if err != nil || bTrgRen.Plan.CanApply || len(bTrgRen.Plan.UnsupportedReasons) == 0 || len(bTrgRen.Plan.Steps) != 0 {
			t.Fatalf("UPDATE OF trigger referencing renamed column must block rebuild: err=%v plan=%+v", err, bTrgRen.Plan)
		}
		// Dropping `price` MUST also be blocked due to trg_price_upd!
		draftDropPrice := cloneTableDesignSpec(*origTrg)
		draftDropPrice.Columns = draftDropPrice.Columns[:2]
		bTrgDrop, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "products", Original: origTrg, Draft: draftDropPrice,
		})
		if err != nil || bTrgDrop.Plan.CanApply || len(bTrgDrop.Plan.UnsupportedReasons) == 0 || len(bTrgDrop.Plan.Steps) != 0 {
			t.Fatalf("UPDATE OF trigger referencing dropped column must block rebuild: err=%v plan=%+v", err, bTrgDrop.Plan)
		}
		// Rebuilding WITHOUT renaming/dropping any UPDATE OF column (e.g. changing price type + nullability) MUST SUCCEED!
		draftSafeTrg := cloneTableDesignSpec(*origTrg)
		draftSafeTrg.Columns[2].DataType = "NUMERIC"
		draftSafeTrg.Columns[2].Nullable = false
		bTrgSafe, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "products", Original: origTrg, Draft: draftSafeTrg,
		})
		if err != nil || !bTrgSafe.Plan.CanApply || !bTrgSafe.SQLiteRebuild {
			t.Fatalf("triggers not referencing dropped/renamed UPDATE OF columns must allow rebuild: err=%v plan=%+v", err, bTrgSafe.Plan)
		}
	})

	t.Run("Round3_OracleAndPG_FKModifiers_OnDeleteCols_NativeRenames_And_ConstraintTopoSort", func(t *testing.T) {
		// 1. Oracle FK native RENAME CONSTRAINT + Modifier preservation + invalid modifier rejection.
		oraOrig := &dto.TableDesignSpec{
			Table:       "CHILD_T",
			Schema:      "APP",
			Fingerprint: "fp-ora-fk",
			Columns: []dto.DesignerColumn{
				{OriginalName: "ID", Name: "ID", DataType: "NUMBER(10)", PrimaryKey: true},
				{OriginalName: "PID", Name: "PID", DataType: "NUMBER(10)"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{
					OriginalName: "FK_OLD",
					Name:         "FK_OLD",
					Columns:      []string{"PID"},
					RefTable:     "PARENT_T",
					RefColumns:   []string{"ID"},
					Modifier:     "DISABLE NOVALIDATE",
				},
			},
		}
		oraRenDraft := cloneTableDesignSpec(*oraOrig)
		oraRenDraft.ForeignKeys[0].Name = "FK_NEW"
		bOraRen, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "CHILD_T", Original: oraOrig, Draft: oraRenDraft,
		})
		if err != nil || !bOraRen.Plan.CanApply || len(bOraRen.Plan.Steps) != 1 {
			t.Fatalf("Oracle FK rename-only failed: err=%v plan=%+v", err, bOraRen.Plan)
		}
		wantOraRen := `ALTER TABLE "APP"."CHILD_T" RENAME CONSTRAINT "FK_OLD" TO "FK_NEW"`
		if bOraRen.Plan.Steps[0].SQL != wantOraRen {
			t.Errorf("Oracle FK rename SQL mismatch:\ngot:  %s\nwant: %s", bOraRen.Plan.Steps[0].SQL, wantOraRen)
		}

		// Changing Oracle FK modifier ONLY uses atomic MODIFY CONSTRAINT (NEVER DROP + ADD)!
		oraModDraft := cloneTableDesignSpec(*oraOrig)
		oraModDraft.ForeignKeys[0].Modifier = "ENABLE NOVALIDATE"
		bOraMod, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "CHILD_T", Original: oraOrig, Draft: oraModDraft,
		})
		if err != nil || !bOraMod.Plan.CanApply || len(bOraMod.Plan.Steps) != 1 ||
			bOraMod.Plan.Steps[0].SQL != `ALTER TABLE "APP"."CHILD_T" MODIFY CONSTRAINT "FK_OLD" ENABLE NOVALIDATE` {
			t.Fatalf("Oracle FK state-only change must emit atomic MODIFY CONSTRAINT: err=%v plan=%+v", err, bOraMod.Plan)
		}

		// Resetting Oracle FK modifier to default ("") emits explicit ENABLE VALIDATE without dropping!
		oraEnableDef := cloneTableDesignSpec(*oraOrig)
		oraEnableDef.ForeignKeys[0].Modifier = ""
		bOraDef, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "CHILD_T", Original: oraOrig, Draft: oraEnableDef,
		})
		if err != nil || !bOraDef.Plan.CanApply || len(bOraDef.Plan.Steps) != 1 ||
			bOraDef.Plan.Steps[0].SQL != `ALTER TABLE "APP"."CHILD_T" MODIFY CONSTRAINT "FK_OLD" ENABLE VALIDATE` {
			t.Fatalf("Oracle FK reset to default state must emit MODIFY CONSTRAINT ... ENABLE VALIDATE: err=%v plan=%+v", err, bOraDef.Plan)
		}

		// Simultaneous Oracle FK rename + state change emits RENAME CONSTRAINT then MODIFY CONSTRAINT (0 drops)!
		oraRenAndMod := cloneTableDesignSpec(*oraOrig)
		oraRenAndMod.ForeignKeys[0].Name = "FK_RENAMED"
		oraRenAndMod.ForeignKeys[0].Modifier = ""
		bOraBoth, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "CHILD_T", Original: oraOrig, Draft: oraRenAndMod,
		})
		if err != nil || !bOraBoth.Plan.CanApply || len(bOraBoth.Plan.Steps) != 2 ||
			bOraBoth.Plan.Steps[0].SQL != `ALTER TABLE "APP"."CHILD_T" RENAME CONSTRAINT "FK_OLD" TO "FK_RENAMED"` ||
			bOraBoth.Plan.Steps[1].SQL != `ALTER TABLE "APP"."CHILD_T" MODIFY CONSTRAINT "FK_RENAMED" ENABLE VALIDATE` {
			t.Fatalf("Oracle FK rename+state change must emit RENAME + MODIFY CONSTRAINT without DROP: err=%v plan=%+v", err, bOraBoth.Plan)
		}

		// Invalid Oracle FK modifier must be rejected via UnsupportedReasons!
		oraBadMod := cloneTableDesignSpec(*oraOrig)
		oraBadMod.ForeignKeys[0].Modifier = "NOT VALID"
		bOraBad, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "CHILD_T", Original: oraOrig, Draft: oraBadMod,
		})
		if err != nil || bOraBad.Plan.CanApply || len(bOraBad.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("Oracle must reject PG-only NOT VALID FK modifier: err=%v plan=%+v", err, bOraBad.Plan)
		}

		// 2. PG FK NOT VALID (CREATE split vs ALTER inline), OnDeleteColumns, native RENAME CONSTRAINT,
		//    PK drop BEFORE constraint rename, and topological constraint rename ordering + cycle rejection!
		bPGCreate, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "orders",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "tenant_id", DataType: "bigint"},
					{Name: "user_id", DataType: "bigint", Nullable: true},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{
						Name:            "fk_orders_user",
						Columns:         []string{"tenant_id", "user_id"},
						RefTable:        "users",
						RefColumns:      []string{"tenant_id", "id"},
						OnDelete:        "SET NULL",
						OnDeleteColumns: []string{"user_id"},
						Modifier:        "NOT VALID",
					},
				},
			},
		})
		if err != nil || !bPGCreate.Plan.CanApply || len(bPGCreate.Plan.Steps) != 2 {
			t.Fatalf("PG CREATE with NOT VALID FK expected 2 steps: err=%v plan=%+v", err, bPGCreate.Plan)
		}
		if strings.Contains(bPGCreate.Plan.Steps[0].SQL, "NOT VALID") {
			t.Errorf("PG CREATE TABLE must not include NOT VALID FK inline:\n%s", bPGCreate.Plan.Steps[0].SQL)
		}
		wantFKAdd := `ALTER TABLE "public"."orders" ADD CONSTRAINT "fk_orders_user" FOREIGN KEY ("tenant_id", "user_id") REFERENCES "public"."users" ("tenant_id", "id") ON DELETE SET NULL ("user_id") NOT VALID`
		if bPGCreate.Plan.Steps[1].SQL != wantFKAdd {
			t.Errorf("PG deferred FK SQL mismatch:\ngot:  %s\nwant: %s", bPGCreate.Plan.Steps[1].SQL, wantFKAdd)
		}

		// Non-PG must reject OnDeleteColumns!
		bMyBadDel, err := BuildPlan(PlanInput{
			Dialect: dto.EngineMySQL, Database: "app", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "orders",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "BIGINT", PrimaryKey: true},
					{Name: "uid", DataType: "BIGINT", Nullable: true},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{
						Name: "fk_u", Columns: []string{"uid"}, RefTable: "users", RefColumns: []string{"id"},
						OnDelete: "SET NULL", OnDeleteColumns: []string{"uid"},
					},
				},
			},
		})
		if err != nil || bMyBadDel.Plan.CanApply || len(bMyBadDel.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("MySQL must reject OnDeleteColumns: err=%v plan=%+v", err, bMyBadDel.Plan)
		}

		// PG PK drop BEFORE constraint rename + topological chain (uq_b -> orders_pkey BEFORE uq_a -> uq_b, plus fk_1 -> fk_2)!
		pgOrig := &dto.TableDesignSpec{
			Table:       "orders",
			Schema:      "public",
			Fingerprint: "fp-pg-topo",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "a", Name: "a", DataType: "text"},
				{OriginalName: "b", Name: "b", DataType: "text"},
				{OriginalName: "pid", Name: "pid", DataType: "bigint", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "orders_pkey", Name: "orders_pkey", IsPrimary: true, Unique: true, Columns: []string{"id"}},
				{OriginalName: "uq_a", Name: "uq_a", Unique: true, Columns: []string{"a"}, ConstraintName: "uq_a"},
				{OriginalName: "uq_b", Name: "uq_b", Unique: true, Columns: []string{"b"}, ConstraintName: "uq_b"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{OriginalName: "fk_1", Name: "fk_1", Columns: []string{"pid"}, RefTable: "parents", RefColumns: []string{"id"}, Modifier: "NOT VALID"},
			},
		}
		pgTopoDraft := cloneTableDesignSpec(*pgOrig)
		pgTopoDraft.Columns[0].PrimaryKey = false // drop orders_pkey!
		pgTopoDraft.Indexes[1].Name = "uq_b"      // uq_a -> uq_b (must run AFTER uq_b -> orders_pkey!)
		pgTopoDraft.Indexes[2].Name = "orders_pkey"
		pgTopoDraft.ForeignKeys[0].Name = "fk_2" // native RENAME CONSTRAINT preserving NOT VALID!
		bPGTopo, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: pgOrig, Draft: pgTopoDraft,
		})
		if err != nil || !bPGTopo.Plan.CanApply || len(bPGTopo.Plan.Steps) != 4 {
			t.Fatalf("PG PK-drop + topo constraint rename expected 4 steps: err=%v plan=%+v", err, bPGTopo.Plan)
		}
		if bPGTopo.Plan.Steps[0].SQL != `ALTER TABLE "public"."orders" DROP CONSTRAINT "orders_pkey"` {
			t.Errorf("step 0 must DROP old PK before renaming constraints: %s", bPGTopo.Plan.Steps[0].SQL)
		}
		if bPGTopo.Plan.Steps[1].SQL != `ALTER TABLE "public"."orders" RENAME CONSTRAINT "uq_b" TO "orders_pkey"` {
			t.Errorf("step 1 must rename uq_b -> orders_pkey before uq_a -> uq_b: %s", bPGTopo.Plan.Steps[1].SQL)
		}
		if bPGTopo.Plan.Steps[2].SQL != `ALTER TABLE "public"."orders" RENAME CONSTRAINT "fk_1" TO "fk_2"` {
			t.Errorf("step 2 must natively rename independent FK constraint: %s", bPGTopo.Plan.Steps[2].SQL)
		}
		if bPGTopo.Plan.Steps[3].SQL != `ALTER TABLE "public"."orders" RENAME CONSTRAINT "uq_a" TO "uq_b"` {
			t.Errorf("step 3 must rename uq_a -> uq_b after uq_b -> orders_pkey: %s", bPGTopo.Plan.Steps[3].SQL)
		}

		// PG constraint rename cycle (uq_a -> uq_b, uq_b -> uq_a) must be blocked with 0 steps!
		pgCycleDraft := cloneTableDesignSpec(*pgOrig)
		pgCycleDraft.Indexes[1].Name = "uq_b"
		pgCycleDraft.Indexes[2].Name = "uq_a"
		bPGCycle, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: pgOrig, Draft: pgCycleDraft,
		})
		if err != nil || bPGCycle.Plan.CanApply || len(bPGCycle.Plan.UnsupportedReasons) == 0 || len(bPGCycle.Plan.Steps) != 0 {
			t.Fatalf("PG constraint rename cycle must be rejected with 0 steps: err=%v plan=%+v", err, bPGCycle.Plan)
		}
	})

	t.Run("Round3_SQLite_TableLevelDescAutoInc_UpdateOfNewBinding_And_IndexColAndSingleQuoteRewrite", func(t *testing.T) {
		// 1. Table-level PRIMARY KEY (id DESC AUTOINCREMENT) is allowed & sets SQLitePreserveAutoInc=true;
		//    inline INTEGER PRIMARY KEY DESC AUTOINCREMENT remains rejected!
		tlAutoOrig := &dto.TableDesignSpec{
			Table:       "seq_tbl",
			Fingerprint: "fp-tl-ai",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", Nullable: true, PrimaryKey: true, PrimaryKeyDesc: true, PrimaryKeyTableLevel: true, AutoIncrement: true},
				{OriginalName: "v", Name: "v", DataType: "TEXT", Nullable: true},
			},
		}
		tlAutoDraft := cloneTableDesignSpec(*tlAutoOrig)
		tlAutoDraft.Columns[1].Nullable = false
		bTL, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "seq_tbl", Original: tlAutoOrig, Draft: tlAutoDraft,
		})
		if err != nil || !bTL.Plan.CanApply || !bTL.SQLiteRebuild || !bTL.SQLitePreserveAutoInc {
			t.Fatalf("table-level DESC AUTOINCREMENT rebuild failed: err=%v built=%+v", err, bTL)
		}
		if !strings.Contains(bTL.ExecSteps[0].SQL, `PRIMARY KEY ("id" DESC AUTOINCREMENT)`) {
			t.Errorf("expected table-level PRIMARY KEY (\"id\" DESC AUTOINCREMENT):\n%s", bTL.ExecSteps[0].SQL)
		}

		inlineBad := cloneTableDesignSpec(*tlAutoOrig)
		inlineBad.Columns[0].PrimaryKeyTableLevel = false
		bInlineBad, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeCreate,
			Draft: inlineBad,
		})
		if err != nil || bInlineBad.Plan.CanApply || len(bInlineBad.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("inline INTEGER PRIMARY KEY DESC AUTOINCREMENT must still be rejected: err=%v plan=%+v", err, bInlineBad.Plan)
		}

		// 2. Single-quoted table name (ON 'items') + indexed column rename preserves COLLATE NOCASE DESC!
		idxOrig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-idx-sq",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "TEXT", Nullable: true},
				{OriginalName: "active", Name: "active", DataType: "INTEGER", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{
					OriginalName: "idx_code_ci",
					Name:         "idx_code_ci",
					Columns:      []string{"code"},
					WhereClause:  "active = 1",
					RawCreateSQL: `CREATE INDEX idx_code_ci ON 'items' (code COLLATE NOCASE DESC) WHERE active = 1;`,
				},
			},
		}
		idxDraft := cloneTableDesignSpec(*idxOrig)
		idxDraft.Table = "items_v2"
		idxDraft.Columns[1].Name = "sku"
		idxDraft.Columns[1].Nullable = false
		bIdx, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: idxOrig, Draft: idxDraft,
		})
		if err != nil || !bIdx.Plan.CanApply || !bIdx.SQLiteRebuild {
			t.Fatalf("SQLite single-quote table + col rename index rewrite failed: err=%v plan=%+v", err, bIdx.Plan)
		}
		wantIdx := `CREATE INDEX idx_code_ci ON "items_v2" ("sku" COLLATE NOCASE DESC) WHERE active = 1`
		foundIdx := false
		for _, st := range bIdx.ExecSteps {
			if st.SQL == wantIdx {
				foundIdx = true
				break
			}
		}
		if !foundIdx {
			t.Errorf("expected rewritten index %q; steps=%+v", wantIdx, bIdx.Plan.Steps)
		}

		// Partial index WHERE referencing renamed column (`active -> is_active`) MUST block!
		idxBadWhereDraft := cloneTableDesignSpec(*idxOrig)
		idxBadWhereDraft.Columns[2].Name = "is_active"
		idxBadWhereDraft.Columns[2].Nullable = false
		bIdxBadWhere, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: idxOrig, Draft: idxBadWhereDraft,
		})
		if err != nil || bIdxBadWhere.Plan.CanApply || len(bIdxBadWhere.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("partial index WHERE referencing renamed column must block: err=%v plan=%+v", err, bIdxBadWhere.Plan)
		}

		// 3. UPDATE OF trigger newly binding a previously unresolved column (via ADD or RENAME) MUST block!
		ghostOrig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-ghost",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "title", Name: "title", DataType: "TEXT", Nullable: true},
			},
			Triggers: []dto.DesignerTrigger{
				{
					Name:       "trg_ghost",
					Definition: `CREATE TRIGGER trg_ghost AFTER UPDATE OF ghost ON items BEGIN SELECT 1; END`,
				},
			},
		}
		// Adding column `ghost` newly binds `trg_ghost` -> MUST block!
		ghostAddDraft := cloneTableDesignSpec(*ghostOrig)
		ghostAddDraft.Columns[1].Nullable = false
		ghostAddDraft.Columns = append(ghostAddDraft.Columns, dto.DesignerColumn{Name: "ghost", DataType: "TEXT", Nullable: true})
		bGhostAdd, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: ghostOrig, Draft: ghostAddDraft,
		})
		if err != nil || bGhostAdd.Plan.CanApply || len(bGhostAdd.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("newly binding previously unresolved UPDATE OF column via ADD must block: err=%v plan=%+v", err, bGhostAdd.Plan)
		}
		// Keeping `ghost` unresolved while rebuilding `title` -> MUST succeed!
		ghostSafeDraft := cloneTableDesignSpec(*ghostOrig)
		ghostSafeDraft.Columns[1].Nullable = false
		bGhostSafe, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: ghostOrig, Draft: ghostSafeDraft,
		})
		if err != nil || !bGhostSafe.Plan.CanApply || !bGhostSafe.SQLiteRebuild {
			t.Fatalf("unchanged unresolved UPDATE OF binding must still allow rebuild: err=%v plan=%+v", err, bGhostSafe.Plan)
		}
	})

	t.Run("Round4_PGCreateIndexBeforeDeferredFK_ColumnIdentity_ConstraintCollisions_And_SQLiteWhereDrop", func(t *testing.T) {
		// 1. PG CREATE TABLE emits draft UNIQUE index BEFORE deferred NOT VALID self-referencing FK!
		bPGOrder, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "nodes",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "code", DataType: "text", Nullable: false},
					{Name: "parent_code", DataType: "text", Nullable: true},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "uq_nodes_code", Unique: true, Columns: []string{"code"}},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{
						Name:       "fk_nodes_parent",
						Columns:    []string{"parent_code"},
						RefTable:   "nodes",
						RefColumns: []string{"code"},
						Modifier:   "NOT VALID",
					},
				},
			},
		})
		if err != nil || !bPGOrder.Plan.CanApply || len(bPGOrder.Plan.Steps) != 3 {
			t.Fatalf("PG CREATE with unique index + self-ref NOT VALID FK expected 3 steps: err=%v plan=%+v", err, bPGOrder.Plan)
		}
		if !strings.Contains(bPGOrder.Plan.Steps[1].SQL, `CREATE UNIQUE INDEX "uq_nodes_code"`) {
			t.Errorf("step 1 must create UNIQUE index BEFORE deferred NOT VALID FK, got: %s", bPGOrder.Plan.Steps[1].SQL)
		}
		if !strings.Contains(bPGOrder.Plan.Steps[2].SQL, `ADD CONSTRAINT "fk_nodes_parent"`) || !strings.Contains(bPGOrder.Plan.Steps[2].SQL, "NOT VALID") {
			t.Errorf("step 2 must add deferred NOT VALID FK AFTER unique index, got: %s", bPGOrder.Plan.Steps[2].SQL)
		}

		// 2. Column IDENTITY check: drop `ref` AND rename `spare` -> `ref` MUST NOT use native RENAME CONSTRAINT
		//    (for PG FK, PG OnDeleteColumns, Oracle FK, or PG UNIQUE constraint)!
		origIdentPG := &dto.TableDesignSpec{
			Table:       "items",
			Schema:      "public",
			Fingerprint: "fp-col-id",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "ref", Name: "ref", DataType: "bigint", Nullable: true},
				{OriginalName: "spare", Name: "spare", DataType: "bigint", Nullable: true},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{
					OriginalName:    "fk_ref",
					Name:            "fk_ref",
					Columns:         []string{"ref"},
					RefTable:        "parents",
					RefColumns:      []string{"id"},
					OnDelete:        "SET NULL",
					OnDeleteColumns: []string{"ref"},
				},
			},
		}
		swapColDraftPG := cloneTableDesignSpec(*origIdentPG)
		// Drop original `ref` (index 1) and rename `spare` (index 2) -> `ref`, also renaming FK!
		swapColDraftPG.Columns = []dto.DesignerColumn{
			origIdentPG.Columns[0],
			{OriginalName: "spare", Name: "ref", DataType: "bigint", Nullable: true},
		}
		swapColDraftPG.ForeignKeys[0].Name = "fk_ref_v2"
		bSwapPG, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: origIdentPG, Draft: swapColDraftPG,
		})
		if err != nil || !bSwapPG.Plan.CanApply {
			t.Fatalf("PG drop+rename replacement FK plan failed: err=%v plan=%+v", err, bSwapPG.Plan)
		}
		allPGSQL := joinStepSQL(bSwapPG.Plan.Steps)
		if strings.Contains(allPGSQL, "RENAME CONSTRAINT") {
			t.Errorf("drop `ref` + rename `spare->ref` MUST NOT use RENAME CONSTRAINT:\n%s", allPGSQL)
		}
		if !strings.Contains(allPGSQL, `DROP CONSTRAINT "fk_ref"`) || !strings.Contains(allPGSQL, `ADD CONSTRAINT "fk_ref_v2"`) {
			t.Errorf("drop `ref` + rename `spare->ref` must DROP old FK and ADD new FK:\n%s", allPGSQL)
		}

		// Same column identity check on PG UNIQUE constraint: drop `ref` + rename `spare->ref` MUST block!
		origUniqIdent := cloneTableDesignSpec(*origIdentPG)
		origUniqIdent.ForeignKeys = nil
		origUniqIdent.Indexes = []dto.DesignerIndex{
			{OriginalName: "uq_ref", Name: "uq_ref", Unique: true, Columns: []string{"ref"}, ConstraintName: "uq_ref"},
		}
		swapUniqDraft := cloneTableDesignSpec(origUniqIdent)
		swapUniqDraft.Columns = []dto.DesignerColumn{
			origIdentPG.Columns[0],
			{OriginalName: "spare", Name: "ref", DataType: "bigint", Nullable: true},
		}
		bSwapUniq, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: &origUniqIdent, Draft: swapUniqDraft,
		})
		if err != nil || bSwapUniq.Plan.CanApply || len(bSwapUniq.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("PG UNIQUE constraint whose column was dropped & replaced by renamed column must be blocked: err=%v plan=%+v", err, bSwapUniq.Plan)
		}

		// 3. Constraint rename collision detection (single & batch) against surviving PK, CHECK, and newly added FK!
		origColl := &dto.TableDesignSpec{
			Table:       "orders",
			Schema:      "public",
			Fingerprint: "fp-coll",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "text"},
				{OriginalName: "pid", Name: "pid", DataType: "bigint", Nullable: true},
				{OriginalName: "pid2", Name: "pid2", DataType: "bigint", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "orders_pkey", Name: "orders_pkey", IsPrimary: true, Unique: true, Columns: []string{"id"}},
				{OriginalName: "uq_code", Name: "uq_code", Unique: true, Columns: []string{"code"}, ConstraintName: "uq_code"},
			},
			Checks: []dto.DesignerCheck{
				{OriginalName: "chk_code", Name: "chk_code", Expression: "length(code) > 0"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{OriginalName: "fk_1", Name: "fk_1", Columns: []string{"pid"}, RefTable: "parents", RefColumns: []string{"id"}},
			},
		}
		// 3a. Single rename colliding with surviving CHECK constraint (`uq_code` -> `chk_code`) -> BLOCK!
		collChk := cloneTableDesignSpec(*origColl)
		collChk.Indexes[1].Name = "chk_code"
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: origColl, Draft: collChk,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 || len(b.Plan.Steps) != 0 {
			t.Fatalf("single constraint rename colliding with surviving CHECK must block: err=%v plan=%+v", err, b.Plan)
		}
		// 3b. Single rename colliding with surviving PK (`fk_1` -> `orders_pkey`) -> BLOCK!
		collPK := cloneTableDesignSpec(*origColl)
		collPK.ForeignKeys[0].Name = "orders_pkey"
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: origColl, Draft: collPK,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 || len(b.Plan.Steps) != 0 {
			t.Fatalf("single FK rename colliding with surviving PK must block: err=%v plan=%+v", err, b.Plan)
		}
		// 3c. Single rename colliding with newly added FK in same batch -> BLOCK!
		collNewFK := cloneTableDesignSpec(*origColl)
		collNewFK.Indexes[1].Name = "fk_new_conflict"
		collNewFK.ForeignKeys = append(collNewFK.ForeignKeys, dto.DesignerForeignKey{
			Name: "fk_new_conflict", Columns: []string{"pid2"}, RefTable: "parents", RefColumns: []string{"id"},
		})
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: origColl, Draft: collNewFK,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 || len(b.Plan.Steps) != 0 {
			t.Fatalf("constraint rename colliding with newly added FK in same batch must block: err=%v plan=%+v", err, b.Plan)
		}

		// 4. SQLite partial index WHERE referencing a DROPPED original column (even when replaced by a renamed column!) MUST block!
		sqWhereOrig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-where-drop",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "active", Name: "active", DataType: "INTEGER", Nullable: true},
				{OriginalName: "status", Name: "status", DataType: "INTEGER", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{
					OriginalName: "idx_active_only",
					Name:         "idx_active_only",
					Columns:      []string{"id"},
					WhereClause:  "active = 1",
					RawCreateSQL: `CREATE INDEX idx_active_only ON items (id) WHERE active = 1`,
				},
			},
		}
		sqWhereDropReplace := cloneTableDesignSpec(*sqWhereOrig)
		// Drop original `active`, rename `status` -> `active` (would silently rebind WHERE active = 1 to status!)
		sqWhereDropReplace.Columns = []dto.DesignerColumn{
			sqWhereOrig.Columns[0],
			{OriginalName: "status", Name: "active", DataType: "INTEGER", Nullable: true},
		}
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: sqWhereOrig, Draft: sqWhereDropReplace,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 || len(b.Plan.Steps) != 0 {
			t.Fatalf("partial index WHERE referencing dropped & replaced column `active` must block: err=%v plan=%+v", err, b.Plan)
		}
	})

	t.Run("Round5_PGValidatedSelfRefFK_AlterIndexBeforeFK_SelfRefIdentity_NamespaceCollisions_And_SQLiteExprIndex", func(t *testing.T) {
		// 1. PG CREATE TABLE defers VALIDATED (Modifier=="") self-ref FK targeting non-PK UNIQUE-indexed col
		//    until AFTER CREATE UNIQUE INDEX, without injecting NOT VALID!
		bPGVal, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeCreate,
			Draft: dto.TableDesignSpec{
				Table: "nodes",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "code", DataType: "text", Nullable: false},
					{Name: "parent_code", DataType: "text", Nullable: true},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "uq_nodes_code", Unique: true, Columns: []string{"code"}},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{
						Name:       "fk_nodes_parent",
						Columns:    []string{"parent_code"},
						RefTable:   "nodes",
						RefColumns: []string{"code"},
					},
				},
			},
		})
		if err != nil || !bPGVal.Plan.CanApply || len(bPGVal.Plan.Steps) != 3 {
			t.Fatalf("PG CREATE validated self-ref FK expected 3 steps: err=%v plan=%+v", err, bPGVal.Plan)
		}
		if !strings.Contains(bPGVal.Plan.Steps[1].SQL, `CREATE UNIQUE INDEX "uq_nodes_code"`) {
			t.Errorf("step 1 must create UNIQUE index before self-ref FK: %s", bPGVal.Plan.Steps[1].SQL)
		}
		wantValFK := `ALTER TABLE "public"."nodes" ADD CONSTRAINT "fk_nodes_parent" FOREIGN KEY ("parent_code") REFERENCES "public"."nodes" ("code")`
		if bPGVal.Plan.Steps[2].SQL != wantValFK || strings.Contains(bPGVal.Plan.Steps[2].SQL, "NOT VALID") {
			t.Errorf("step 2 must add validated self-ref FK without NOT VALID:\ngot:  %s\nwant: %s", bPGVal.Plan.Steps[2].SQL, wantValFK)
		}

		// 2. PG ALTER TABLE creates new indexes (iDiff.create) BEFORE adding new FKs (fDiff.add)!
		pgAltOrig := &dto.TableDesignSpec{
			Table:       "nodes",
			Schema:      "public",
			Fingerprint: "fp-pg-alt-idx-fk",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "text"},
				{OriginalName: "parent_code", Name: "parent_code", DataType: "text", Nullable: true},
			},
		}
		pgAltDraft := cloneTableDesignSpec(*pgAltOrig)
		pgAltDraft.Indexes = append(pgAltDraft.Indexes, dto.DesignerIndex{Name: "uq_nodes_code", Unique: true, Columns: []string{"code"}})
		pgAltDraft.ForeignKeys = append(pgAltDraft.ForeignKeys, dto.DesignerForeignKey{
			Name: "fk_nodes_parent", Columns: []string{"parent_code"}, RefTable: "nodes", RefColumns: []string{"code"},
		})
		bPGAlt, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "nodes", Original: pgAltOrig, Draft: pgAltDraft,
		})
		if err != nil || !bPGAlt.Plan.CanApply || len(bPGAlt.Plan.Steps) != 2 {
			t.Fatalf("PG ALTER adding unique index + FK expected 2 steps: err=%v plan=%+v", err, bPGAlt.Plan)
		}
		if !strings.Contains(bPGAlt.Plan.Steps[0].SQL, `CREATE UNIQUE INDEX "uq_nodes_code"`) ||
			!strings.Contains(bPGAlt.Plan.Steps[1].SQL, `ADD CONSTRAINT "fk_nodes_parent"`) {
			t.Errorf("PG ALTER must create index before adding FK:\n0: %s\n1: %s", bPGAlt.Plan.Steps[0].SQL, bPGAlt.Plan.Steps[1].SQL)
		}

		// 3. Self-referencing FK target column replacement (`id` dropped + `spare` renamed to `id` as new PK):
		//    must DROP FK before DROP PK, then ADD PK before ADD FK!
		selfOrig := &dto.TableDesignSpec{
			Table:       "tree",
			Schema:      "public",
			Fingerprint: "fp-self-pk",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "parent_id", Name: "parent_id", DataType: "bigint", Nullable: true},
				{OriginalName: "spare", Name: "spare", DataType: "bigint", Nullable: false},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "tree_pkey", Name: "tree_pkey", IsPrimary: true, Unique: true, Columns: []string{"id"}},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{OriginalName: "fk_tree_parent", Name: "fk_tree_parent", Columns: []string{"parent_id"}, RefTable: "tree", RefColumns: []string{"id"}},
			},
		}
		selfDraft := cloneTableDesignSpec(*selfOrig)
		selfDraft.Columns = []dto.DesignerColumn{
			selfOrig.Columns[1],
			{OriginalName: "spare", Name: "id", DataType: "bigint", PrimaryKey: true, Nullable: false},
		}
		bSelf, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "tree", Original: selfOrig, Draft: selfDraft,
		})
		if err != nil || !bSelf.Plan.CanApply {
			t.Fatalf("self-ref FK target col replacement failed: err=%v plan=%+v", err, bSelf.Plan)
		}
		dropFKIdx, dropPKIdx, addPKIdx, addFKIdx := -1, -1, -1, -1
		for i, st := range bSelf.Plan.Steps {
			switch {
			case strings.Contains(st.SQL, `DROP CONSTRAINT "fk_tree_parent"`):
				dropFKIdx = i
			case strings.Contains(st.SQL, `DROP CONSTRAINT "tree_pkey"`):
				dropPKIdx = i
			case strings.Contains(st.SQL, `ADD PRIMARY KEY ("id")`):
				addPKIdx = i
			case strings.Contains(st.SQL, `ADD CONSTRAINT "fk_tree_parent"`):
				addFKIdx = i
			}
		}
		if dropFKIdx < 0 || dropPKIdx < 0 || addPKIdx < 0 || addFKIdx < 0 ||
			!(dropFKIdx < dropPKIdx && dropPKIdx < addPKIdx && addPKIdx < addFKIdx) {
			t.Fatalf("expected DROP FK < DROP PK < ADD PK < ADD FK, got indices (%d,%d,%d,%d) in:\n%s",
				dropFKIdx, dropPKIdx, addPKIdx, addFKIdx, joinStepSQL(bSelf.Plan.Steps))
		}

		// 4a. PG UNIQUE constraint rename collides with surviving standalone index (`idx_plain`) -> BLOCK!
		//     PG FK constraint rename to standalone index name (`idx_plain`) -> ALLOWED (pg_constraint != pg_class)!
		pgNSOrig := &dto.TableDesignSpec{
			Table:       "orders",
			Schema:      "public",
			Fingerprint: "fp-pg-ns",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "bigint", PrimaryKey: true},
				{OriginalName: "code", Name: "code", DataType: "text"},
				{OriginalName: "pid", Name: "pid", DataType: "bigint", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "uq_code", Name: "uq_code", Unique: true, Columns: []string{"code"}, ConstraintName: "uq_code"},
				{OriginalName: "idx_plain", Name: "idx_plain", Unique: false, Columns: []string{"pid"}},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{OriginalName: "fk_pid", Name: "fk_pid", Columns: []string{"pid"}, RefTable: "parents", RefColumns: []string{"id"}},
			},
		}
		pgUniqCollideIdx := cloneTableDesignSpec(*pgNSOrig)
		pgUniqCollideIdx.Indexes[0].Name = "idx_plain"
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: pgNSOrig, Draft: pgUniqCollideIdx,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("PG UNIQUE constraint rename colliding with standalone index idx_plain must block: err=%v plan=%+v", err, b.Plan)
		}
		pgFKToIdxName := cloneTableDesignSpec(*pgNSOrig)
		pgFKToIdxName.ForeignKeys[0].Name = "idx_plain"
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EnginePostgres, Schema: "public", Mode: dto.TableDesignModeAlter,
			OriginalTable: "orders", Original: pgNSOrig, Draft: pgFKToIdxName,
		}); err != nil || !b.Plan.CanApply || len(b.Plan.Steps) != 1 ||
			b.Plan.Steps[0].SQL != `ALTER TABLE "public"."orders" RENAME CONSTRAINT "fk_pid" TO "idx_plain"` {
			t.Fatalf("PG FK rename must NOT be falsely blocked by standalone index name idx_plain: err=%v plan=%+v", err, b.Plan)
		}

		// 4b. Oracle reserves PK & Unique ConstraintName on FK rename without misrouting Oracle unique indexes to PG block!
		oraNSOrig := &dto.TableDesignSpec{
			Table:       "ORDERS",
			Schema:      "APP",
			Fingerprint: "fp-ora-ns",
			Columns: []dto.DesignerColumn{
				{OriginalName: "ID", Name: "ID", DataType: "NUMBER(10)", PrimaryKey: true},
				{OriginalName: "CODE", Name: "CODE", DataType: "VARCHAR2(32)"},
				{OriginalName: "PID", Name: "PID", DataType: "NUMBER(10)", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{OriginalName: "IDX_PK_ORDERS", Name: "IDX_PK_ORDERS", IsPrimary: true, Unique: true, Columns: []string{"ID"}, ConstraintName: "PK_ORDERS"},
				{OriginalName: "IDX_UQ_CODE", Name: "IDX_UQ_CODE", Unique: true, Columns: []string{"CODE"}, ConstraintName: "UQ_ORDERS_CODE"},
			},
			ForeignKeys: []dto.DesignerForeignKey{
				{OriginalName: "FK_PID", Name: "FK_PID", Columns: []string{"PID"}, RefTable: "PARENTS", RefColumns: []string{"ID"}},
			},
		}
		// Colliding with Oracle PK ConstraintName ("PK_ORDERS") -> BLOCK!
		oraColPK := cloneTableDesignSpec(*oraNSOrig)
		oraColPK.ForeignKeys[0].Name = "PK_ORDERS"
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "ORDERS", Original: oraNSOrig, Draft: oraColPK,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("Oracle FK rename colliding with PK ConstraintName must block: err=%v plan=%+v", err, b.Plan)
		}
		// Colliding with Oracle Unique ConstraintName ("UQ_ORDERS_CODE") -> BLOCK!
		oraColUQ := cloneTableDesignSpec(*oraNSOrig)
		oraColUQ.ForeignKeys[0].Name = "UQ_ORDERS_CODE"
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "ORDERS", Original: oraNSOrig, Draft: oraColUQ,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("Oracle FK rename colliding with Unique ConstraintName must block: err=%v plan=%+v", err, b.Plan)
		}
		// Non-colliding Oracle edit (modifying unique index columns) must NOT enter PG's unique constraint block!
		oraModIdx := cloneTableDesignSpec(*oraNSOrig)
		oraModIdx.Indexes[1].Columns = []string{"CODE", "PID"}
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EngineOracle, Schema: "APP", Mode: dto.TableDesignModeAlter,
			OriginalTable: "ORDERS", Original: oraNSOrig, Draft: oraModIdx,
		}); err != nil || !b.Plan.CanApply {
			t.Fatalf("Oracle unique index with ConstraintName must NOT be blocked by PG-only unique constraint guard: err=%v plan=%+v", err, b.Plan)
		}

		// 5. SQLite expression index validation: blocks when expression or WHERE references mutated col, allows unrelated!
		exprOrig := &dto.TableDesignSpec{
			Table:       "items",
			Fingerprint: "fp-expr",
			Columns: []dto.DesignerColumn{
				{OriginalName: "id", Name: "id", DataType: "INTEGER", PrimaryKey: true},
				{OriginalName: "name", Name: "name", DataType: "TEXT", Nullable: true},
				{OriginalName: "other", Name: "other", DataType: "TEXT", Nullable: true},
			},
			Indexes: []dto.DesignerIndex{
				{
					OriginalName: "idx_lower_name",
					Name:         "idx_lower_name",
					IsExpression: true,
					RawCreateSQL: `CREATE INDEX idx_lower_name ON items (lower(name))`,
				},
			},
		}
		// Renaming `name` -> `title` breaks `lower(name)` -> MUST BLOCK!
		exprBadDraft := cloneTableDesignSpec(*exprOrig)
		exprBadDraft.Columns[1].Name = "title"
		exprBadDraft.Columns[1].Nullable = false
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: exprOrig, Draft: exprBadDraft,
		}); err != nil || b.Plan.CanApply || len(b.Plan.UnsupportedReasons) == 0 {
			t.Fatalf("expression index referencing renamed column `name` must block rebuild: err=%v plan=%+v", err, b.Plan)
		}
		// Dropping unrelated `other` leaves `lower(name)` intact -> MUST ALLOW!
		exprSafeDraft := cloneTableDesignSpec(*exprOrig)
		exprSafeDraft.Columns = exprSafeDraft.Columns[:2]
		if b, err := BuildPlan(PlanInput{
			Dialect: dto.EngineSQLite, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: "items", Original: exprOrig, Draft: exprSafeDraft,
		}); err != nil || !b.Plan.CanApply || !b.SQLiteRebuild {
			t.Fatalf("expression index unaffected by dropping unrelated column `other` must allow rebuild: err=%v plan=%+v", err, b.Plan)
		}
	})
}

func joinStepSQL(steps []dto.MigrationStepPreview) string {
	parts := make([]string, len(steps))
	for i, s := range steps {
		parts[i] = s.SQL
	}
	return strings.Join(parts, "\n")
}
