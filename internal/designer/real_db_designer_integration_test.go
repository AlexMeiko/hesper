package designer_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	go_ora "github.com/sijms/go-ora/v3"
	_ "modernc.org/sqlite"

	"hesper/internal/designer"
	"hesper/internal/driver"
	mysqldrv "hesper/internal/driver/mysql"
	oracledrv "hesper/internal/driver/oracle"
	pgdrv "hesper/internal/driver/postgres"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type realDesignerStack struct {
	connSvc     *service.ConnectionService
	designerSvc *service.DesignerService
	sessMgr     *session.Manager
	tmpDir      string
}

func newRealDesignerStack(t *testing.T) *realDesignerStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	reg.Register(sqlitedrv.NewOpener())
	reg.Register(mysqldrv.NewOpener(dto.EngineMySQL))
	reg.Register(mysqldrv.NewOpener(dto.EngineMariaDB))
	reg.Register(pgdrv.NewOpener())
	reg.Register(oracledrv.NewOpener())

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(resMgr.CloseAll)

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	designerSvc := service.NewDesignerService(sessMgr)
	designerSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	designerSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realDesignerStack{
		connSvc:     connSvc,
		designerSvc: designerSvc,
		sessMgr:     sessMgr,
		tmpDir:      dir,
	}
}

func saveDesignerConn(t *testing.T, svc *service.ConnectionService, req dto.SaveConnectionRequest) dto.ConnectionDTO {
	t.Helper()
	p, err := svc.SaveConnection(context.Background(), req)
	if err != nil {
		t.Fatalf("SaveConnection(%s): %v", req.Name, err)
	}
	return p
}

func designerSuffix() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func strP(s string) *string { return &s }

func requireRealDesignerEndpoint(t *testing.T, label, host string, port int) {
	t.Helper()
	strict := os.Getenv("HESPER_REQUIRE_REAL_DB") == "1"
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 1500*time.Millisecond)
	if err != nil {
		if strict {
			t.Fatalf("%s at %s unreachable while HESPER_REQUIRE_REAL_DB=1: %v", label, addr, err)
		}
		t.Skipf("%s at %s unreachable (%v); start docker-compose.test.yml to run real DB designer tests", label, addr, err)
	}
	_ = conn.Close()
}

// =============================================================================
// Gate 4 Real SQLite 3.54.1 Regression (ALWAYS runs locally & in CI!)
// Exercises:
//   - CREATE TABLE + native fast path (RequiresTableRebuild == false)
//   - Full 12-Step Safe Table Rebuild preserving:
//   - existing data + renamed column mapping + generated column skip
//   - standalone indexes & table audit triggers
//   - dependent writable view `v_items` + chained view `v_items_summary`
//   - EVERY `INSTEAD OF INSERT` & `INSTEAD OF UPDATE` trigger on `v_items`
//   - inserting & updating through `v_items` AFTER rebuild mutates rebuilt base table!
//   - Failing rebuild #1 (NOT NULL without default) -> OverallStatus == "rolled_back",
//     all prior steps StepRolledBack, original table + v_items + INSTEAD OF triggers 100% intact!
//   - Failing rebuild #2 (PRAGMA foreign_key_check violation) -> OverallStatus == "rolled_back",
//     all prior steps StepRolledBack, original table + v_items + INSTEAD OF triggers 100% intact!
//
// =============================================================================
func TestRealDBDesigner_SQLiteWritableViewRebuildAndRollback(t *testing.T) {
	ctx := context.Background()
	st := newRealDesignerStack(t)

	dbPath := filepath.Join(st.tmpDir, "gate4_sqlite.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	seedSQL := `
		PRAGMA foreign_keys = ON;
		CREATE TABLE categories (
			id INTEGER PRIMARY KEY,
			label TEXT NOT NULL
		);
		INSERT INTO categories (id, label) VALUES (1, 'Books'), (2, 'Hardware');

		CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			item_name TEXT NOT NULL
		);

		CREATE TABLE items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			cat_id INTEGER NOT NULL REFERENCES categories(id),
			name TEXT,
			note TEXT,
			price REAL NOT NULL DEFAULT 0,
			orphan_ref INTEGER,
			doubled REAL GENERATED ALWAYS AS (price * 2) STORED
		);
		CREATE INDEX idx_items_cat ON items (cat_id);
		CREATE INDEX idx_items_name_ci ON items (name COLLATE NOCASE DESC);

		CREATE TRIGGER trg_items_audit
		AFTER INSERT ON items
		BEGIN
			INSERT INTO audit_log (item_name) VALUES (NEW.name);
		END;

		CREATE VIEW v_items AS
		SELECT id, cat_id, name, price FROM items;

		CREATE TRIGGER trg_v_items_ins
		INSTEAD OF INSERT ON v_items
		BEGIN
			INSERT INTO items (cat_id, name, price) VALUES (NEW.cat_id, NEW.name, NEW.price);
		END;

		CREATE TRIGGER trg_v_items_upd
		INSTEAD OF UPDATE ON v_items
		BEGIN
			UPDATE items SET name = NEW.name, price = NEW.price WHERE id = OLD.id;
		END;

		CREATE VIEW v_items_summary AS
		SELECT cat_id, COUNT(*) AS cnt, SUM(price) AS total_price FROM v_items GROUP BY cat_id;

		INSERT INTO items (cat_id, name, note, price, orphan_ref) VALUES
			(1, 'Go Book', 'first edition', 49.5, 9999),
			(2, 'SSD', 'nvme', 120.0, 9999),
			(1, 'Deleted High Water', 'temp', 10.0, 9999);
		DELETE FROM items WHERE id = 3;
	`
	if _, err := rawDB.Exec(seedSQL); err != nil {
		t.Fatalf("seed SQLite fixture: %v", err)
	}

	connDTO := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-gate4-rw",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})

	// 1. Load live table design and verify dependent views & INSTEAD OF triggers were captured!
	spec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "items")
	if err != nil {
		t.Fatalf("LoadTableDesign(items): %v", err)
	}
	if len(spec.DependentViews) != 2 || spec.DependentViews[0].Name != "v_items" || spec.DependentViews[1].Name != "v_items_summary" {
		t.Fatalf("expected dependent views [v_items, v_items_summary] in dependency order, got: %+v", spec.DependentViews)
	}
	if len(spec.DependentViews[0].InsteadOfTriggers) != 2 {
		t.Fatalf("expected 2 INSTEAD OF triggers on v_items, got: %+v", spec.DependentViews[0].InsteadOfTriggers)
	}
	if len(spec.Triggers) != 1 || spec.Triggers[0].Name != "trg_items_audit" {
		t.Fatalf("expected table trigger trg_items_audit, got: %+v", spec.Triggers)
	}

	// 2. Plan & apply 12-Step Safe Table Rebuild:
	//    - Change `name` to NOT NULL
	//    - Change `price` type REAL -> NUMERIC
	//    - Rename `note` -> `remarks`
	//    - Add new column `sku TEXT NOT NULL DEFAULT 'UNSET'`
	//    - Add CHECK `price >= 0`
	//    - Add standalone index `idx_items_sku`
	draft := *spec
	draft.Columns = append([]dto.DesignerColumn(nil), spec.Columns...)
	draft.Indexes = append([]dto.DesignerIndex(nil), spec.Indexes...)
	draft.ForeignKeys = append([]dto.DesignerForeignKey(nil), spec.ForeignKeys...)
	draft.Checks = append([]dto.DesignerCheck(nil), spec.Checks...)

	for i := range draft.Columns {
		switch draft.Columns[i].Name {
		case "name":
			draft.Columns[i].Nullable = false
		case "price":
			draft.Columns[i].DataType = "NUMERIC"
		case "note":
			draft.Columns[i].Name = "remarks"
		}
	}
	draft.Columns = append(draft.Columns, dto.DesignerColumn{
		Name: "sku", DataType: "TEXT", Nullable: false, DefaultExpr: strP("'UNSET'"),
	})
	draft.Checks = append(draft.Checks, dto.DesignerCheck{
		Name: "chk_items_price_nonneg", Expression: "price >= 0",
	})
	draft.Indexes = append(draft.Indexes, dto.DesignerIndex{
		Name: "idx_items_sku", Columns: []string{"sku"},
	})

	plan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID:        connDTO.ID,
		Database:            "main",
		Mode:                dto.TableDesignModeAlter,
		OriginalTable:       "items",
		Draft:               draft,
		OriginalFingerprint: spec.Fingerprint,
	})
	if err != nil {
		t.Fatalf("PreviewTableDesign(rebuild): %v", err)
	}
	if !plan.CanApply || !plan.RequiresTableRebuild || plan.PlanAtomicity != dto.AtomicityTransactional {
		t.Fatalf("expected CanApply=true, RequiresTableRebuild=true, Transactional: %+v", plan)
	}
	if !slices.Equal(plan.AffectedViews, []string{"v_items", "v_items_summary"}) {
		t.Fatalf("unexpected AffectedViews: %v", plan.AffectedViews)
	}
	for _, wantTrig := range []string{"trg_items_audit", "trg_v_items_ins", "trg_v_items_upd"} {
		if !slices.Contains(plan.AffectedTriggers, wantTrig) {
			t.Fatalf("AffectedTriggers missing %q: %v", wantTrig, plan.AffectedTriggers)
		}
	}

	rep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID:        connDTO.ID,
		Database:            "main",
		Mode:                dto.TableDesignModeAlter,
		OriginalTable:       "items",
		Draft:               draft,
		OriginalFingerprint: plan.OriginalFingerprint,
		TargetSnapshot:      plan.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("ApplyTableDesign(rebuild): %v", err)
	}
	if rep.OverallStatus != "succeeded" || rep.SucceededCount != len(plan.Steps) || rep.RequireInspectDDL {
		t.Fatalf("expected succeeded rebuild report, got: %+v", rep)
	}

	// Verify existing rows, renamed `remarks`, new default `sku`, and recomputed generated `doubled`!
	var gotName, gotRemarks, gotSKU string
	var gotPrice, gotDoubled float64
	if err := rawDB.QueryRow(`SELECT name, remarks, sku, price, doubled FROM items WHERE id = 1`).
		Scan(&gotName, &gotRemarks, &gotSKU, &gotPrice, &gotDoubled); err != nil {
		t.Fatalf("query rebuilt row 1: %v", err)
	}
	if gotName != "Go Book" || gotRemarks != "first edition" || gotSKU != "UNSET" || gotPrice != 49.5 || gotDoubled != 99.0 {
		t.Fatalf("rebuilt row 1 mismatch: name=%q remarks=%q sku=%q price=%v doubled=%v",
			gotName, gotRemarks, gotSKU, gotPrice, gotDoubled)
	}

	// Verify chained view `v_items_summary` still queries accurately!
	var sumCnt int
	var sumPrice float64
	if err := rawDB.QueryRow(`SELECT cnt, total_price FROM v_items_summary WHERE cat_id = 1`).Scan(&sumCnt, &sumPrice); err != nil {
		t.Fatalf("query v_items_summary after rebuild: %v", err)
	}
	if sumCnt != 1 || sumPrice != 49.5 {
		t.Fatalf("v_items_summary mismatch: cnt=%d total=%v", sumCnt, sumPrice)
	}

	// CRITICAL GATE 4 REGRESSION: INSERT & UPDATE directly through writable view `v_items`
	// MUST STILL trigger `INSTEAD OF INSERT` & `INSTEAD OF UPDATE` and mutate rebuilt base table `items`,
	// AND the next AUTOINCREMENT id MUST be strictly > 3 (preserving sqlite_sequence high-water mark after row 3 was deleted)!
	if _, err := rawDB.Exec(`INSERT INTO v_items (cat_id, name, price) VALUES (1, 'Rust Book', 55.0)`); err != nil {
		t.Fatalf("INSTEAD OF INSERT through v_items failed after rebuild: %v", err)
	}
	var insertedID int64
	if err := rawDB.QueryRow(`SELECT id FROM items WHERE name = 'Rust Book' AND sku = 'UNSET'`).Scan(&insertedID); err != nil {
		t.Fatalf("expected Rust Book inserted into rebuilt items via v_items: %v", err)
	}
	if insertedID <= 3 {
		t.Fatalf("AUTOINCREMENT high-water mark lost during rebuild: expected next id > 3, got %d", insertedID)
	}
	// Unchanged standalone index with COLLATE NOCASE DESC must have been preserved verbatim!
	var idxSQL string
	if err := rawDB.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_items_name_ci'`).Scan(&idxSQL); err != nil {
		t.Fatalf("query preserved idx_items_name_ci: %v", err)
	}
	if !strings.Contains(strings.ToUpper(idxSQL), "COLLATE NOCASE DESC") {
		t.Fatalf("expected idx_items_name_ci to preserve COLLATE NOCASE DESC verbatim, got: %s", idxSQL)
	}
	// Table audit trigger `trg_items_audit` must also have fired on the rebuilt table!
	var auditCnt int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE item_name = 'Rust Book'`).Scan(&auditCnt); err != nil || auditCnt != 1 {
		t.Fatalf("expected trg_items_audit to fire after rebuild, auditCnt=%d err=%v", auditCnt, err)
	}
	if _, err := rawDB.Exec(`UPDATE v_items SET name = 'Rust Book 2e', price = 60.0 WHERE name = 'Rust Book'`); err != nil {
		t.Fatalf("INSTEAD OF UPDATE through v_items failed after rebuild: %v", err)
	}
	var updPrice float64
	if err := rawDB.QueryRow(`SELECT price FROM items WHERE name = 'Rust Book 2e'`).Scan(&updPrice); err != nil || updPrice != 60.0 {
		t.Fatalf("expected v_items INSTEAD OF UPDATE to mutate rebuilt items, price=%v err=%v", updPrice, err)
	}

	// 3. Failing Rebuild #1: Add NOT NULL column with NO default on populated table -> atomic rollback!
	specAfter, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "items")
	if err != nil {
		t.Fatalf("reload items after rebuild: %v", err)
	}
	failNotNullDraft := *specAfter
	failNotNullDraft.Columns = append([]dto.DesignerColumn(nil), specAfter.Columns...)
	failNotNullDraft.Columns = append(failNotNullDraft.Columns, dto.DesignerColumn{
		Name: "required_no_default", DataType: "TEXT", Nullable: false,
	})
	failPlan1, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "items", Draft: failNotNullDraft, OriginalFingerprint: specAfter.Fingerprint,
	})
	if err != nil || !failPlan1.CanApply || !failPlan1.RequiresTableRebuild {
		t.Fatalf("preview failNotNull failed: plan=%+v err=%v", failPlan1, err)
	}
	failRep1, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "items", Draft: failNotNullDraft,
		OriginalFingerprint: failPlan1.OriginalFingerprint, TargetSnapshot: failPlan1.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("ApplyTableDesign(failNotNull) unexpected err: %v", err)
	}
	if failRep1.OverallStatus != "rolled_back" || failRep1.FailedCount != 1 || failRep1.RequireInspectDDL {
		t.Fatalf("expected rolled_back on NOT NULL violation, got: %+v", failRep1)
	}
	failedIdx1 := -1
	for i, s := range failRep1.StepResults {
		if s.Outcome == dto.StepFailed {
			failedIdx1 = i
			break
		}
	}
	if failedIdx1 <= 0 {
		t.Fatalf("expected failure after at least step 0, got failedIdx=%d: %+v", failedIdx1, failRep1.StepResults)
	}
	for i := 0; i < failedIdx1; i++ {
		if failRep1.StepResults[i].Outcome != dto.StepRolledBack {
			t.Errorf("prior step %d outcome=%s, want rolled_back", i, failRep1.StepResults[i].Outcome)
		}
	}

	// 4. Failing Rebuild #2: Add FK referencing categories(id) on `orphan_ref` (value 9999) ->
	//    PRAGMA foreign_key_check catches violation & atomically rolls back entire rebuild!
	failFKDraft := *specAfter
	failFKDraft.ForeignKeys = append([]dto.DesignerForeignKey(nil), specAfter.ForeignKeys...)
	failFKDraft.ForeignKeys = append(failFKDraft.ForeignKeys, dto.DesignerForeignKey{
		Name: "fk_orphan_cat", Columns: []string{"orphan_ref"}, RefTable: "categories", RefColumns: []string{"id"},
	})
	failPlan2, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "items", Draft: failFKDraft, OriginalFingerprint: specAfter.Fingerprint,
	})
	if err != nil || !failPlan2.CanApply || !failPlan2.RequiresTableRebuild {
		t.Fatalf("preview failFK failed: plan=%+v err=%v", failPlan2, err)
	}
	failRep2, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "items", Draft: failFKDraft,
		OriginalFingerprint: failPlan2.OriginalFingerprint, TargetSnapshot: failPlan2.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("ApplyTableDesign(failFK) unexpected err: %v", err)
	}
	if failRep2.OverallStatus != "rolled_back" || failRep2.FailedCount != 1 || failRep2.RequireInspectDDL {
		t.Fatalf("expected rolled_back on PRAGMA foreign_key_check violation, got: %+v", failRep2)
	}
	lastStep := len(failRep2.StepResults) - 1
	if failRep2.StepResults[lastStep].Outcome != dto.StepFailed {
		t.Fatalf("expected final PRAGMA foreign_key_check step to fail, got: %+v", failRep2.StepResults[lastStep])
	}
	for i := 0; i < lastStep; i++ {
		if failRep2.StepResults[i].Outcome != dto.StepRolledBack {
			t.Errorf("prior step %d outcome=%s, want rolled_back", i, failRep2.StepResults[i].Outcome)
		}
	}

	// 4b. Failing Rebuild #3: Renaming column `name` (referenced by dependent view `v_items`,
	//     and NOT referenced by generated column `doubled` or CHECK `price >= 0`!) ->
	//     All table rebuild & view recreate steps succeed, then the post-view-recreate resolution
	//     check (`SELECT 1 FROM "main"."v_items" WHERE 0`) catches the broken view BEFORE COMMIT
	//     and rolls back the entire rebuild atomically!
	brokenViewDraft := *specAfter
	brokenViewDraft.Columns = append([]dto.DesignerColumn(nil), specAfter.Columns...)
	for i := range brokenViewDraft.Columns {
		if brokenViewDraft.Columns[i].Name == "name" {
			brokenViewDraft.Columns[i].Name = "item_title"
			brokenViewDraft.Columns[i].Nullable = true // force 12-step rebuild!
		}
	}
	brokenViewPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "items", Draft: brokenViewDraft, OriginalFingerprint: specAfter.Fingerprint,
	})
	if err != nil || !brokenViewPlan.CanApply || !brokenViewPlan.RequiresTableRebuild {
		t.Fatalf("preview brokenView failed: plan=%+v err=%v", brokenViewPlan, err)
	}
	brokenViewRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "items", Draft: brokenViewDraft,
		OriginalFingerprint: brokenViewPlan.OriginalFingerprint, TargetSnapshot: brokenViewPlan.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("ApplyTableDesign(brokenView) unexpected err: %v", err)
	}
	if brokenViewRep.OverallStatus != "rolled_back" || brokenViewRep.FailedCount != 1 || brokenViewRep.RequireInspectDDL {
		t.Fatalf("expected rolled_back when rebuild breaks dependent view v_items, got: %+v", brokenViewRep)
	}
	failedViewStepIdx := -1
	for i, sr := range brokenViewRep.StepResults {
		if sr.Outcome == dto.StepFailed {
			failedViewStepIdx = i
			if sr.SQL != `SELECT 1 FROM "main"."v_items" WHERE 0` {
				t.Fatalf("expected failing step to be dependent view check for v_items, got step %d SQL=%q err=%q", i, sr.SQL, sr.RawDBError)
			}
		}
	}
	if failedViewStepIdx < 0 {
		t.Fatalf("expected one StepFailed for v_items view check, got: %+v", brokenViewRep.StepResults)
	}
	for i := 0; i < failedViewStepIdx; i++ {
		if brokenViewRep.StepResults[i].Outcome != dto.StepRolledBack {
			t.Errorf("prior step %d must be StepRolledBack, got %s", i, brokenViewRep.StepResults[i].Outcome)
		}
	}
	for i := failedViewStepIdx + 1; i < len(brokenViewRep.StepResults); i++ {
		if brokenViewRep.StepResults[i].Outcome != dto.StepNotRun {
			t.Errorf("subsequent step %d must be StepNotRun, got %s", i, brokenViewRep.StepResults[i].Outcome)
		}
	}

	// Verify original table data, views, AND INSTEAD OF triggers remain 100% intact & writable after all rollbacks!
	var rowCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&rowCount); err != nil || rowCount != 3 {
		t.Fatalf("expected 3 intact rows after rollbacks, got %d err=%v", rowCount, err)
	}
	if _, err := rawDB.Exec(`INSERT INTO v_items (cat_id, name, price) VALUES (2, 'Monitor', 299.0)`); err != nil {
		t.Fatalf("writable view v_items INSTEAD OF INSERT broke after rolled-back rebuilds: %v", err)
	}

	// 5. Verify SQLite CREATE TABLE + Native Fast Path (RequiresTableRebuild == false).
	createDraft := dto.TableDesignSpec{
		Table: "simple_notes",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "INTEGER", PrimaryKey: true, AutoIncrement: true},
			{Name: "body", DataType: "TEXT", Nullable: true},
		},
	}
	cPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeCreate, Draft: createDraft,
	})
	if err != nil || !cPlan.CanApply {
		t.Fatalf("SQLite create preview failed: %+v err=%v", cPlan, err)
	}
	cRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeCreate,
		Draft: createDraft, TargetSnapshot: cPlan.TargetSnapshot,
	})
	if err != nil || cRep.OverallStatus != "succeeded" {
		t.Fatalf("SQLite create apply failed: %+v err=%v", cRep, err)
	}

	noteSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "simple_notes")
	if err != nil {
		t.Fatal(err)
	}
	fastDraft := *noteSpec
	fastDraft.Columns = append([]dto.DesignerColumn(nil), noteSpec.Columns...)
	fastDraft.Columns = append(fastDraft.Columns, dto.DesignerColumn{Name: "author", DataType: "TEXT", Nullable: true})
	fastPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "simple_notes", Draft: fastDraft, OriginalFingerprint: noteSpec.Fingerprint,
	})
	if err != nil || !fastPlan.CanApply || fastPlan.RequiresTableRebuild {
		t.Fatalf("expected SQLite native fast path (RequiresTableRebuild=false): plan=%+v err=%v", fastPlan, err)
	}
	fastRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "simple_notes", Draft: fastDraft,
		OriginalFingerprint: fastPlan.OriginalFingerprint, TargetSnapshot: fastPlan.TargetSnapshot,
	})
	if err != nil || fastRep.OverallStatus != "succeeded" {
		t.Fatalf("SQLite native fast path apply failed: %+v err=%v", fastRep, err)
	}

	// 6. Verify rebuilding a PARENT table (`categories`) referenced by child FK (`items.cat_id`)
	//    on a live SQLite connection with `PRAGMA foreign_keys = ON` succeeds (proving canonical
	//    connection-level `PRAGMA foreign_keys = OFF` took effect outside tx) AND restores
	//    `PRAGMA foreign_keys` to `1` afterwards!
	sqConn, err := sqlitedrv.NewOpener().Open(ctx, driver.ResolvedConfig{
		Engine:   dto.EngineSQLite,
		FilePath: dbPath,
		Database: "main",
	})
	if err != nil {
		t.Fatalf("open direct sqlite.Conn: %v", err)
	}
	t.Cleanup(func() { _ = sqConn.Close() })

	qExec := sqConn.(driver.QueryExecutor)
	if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: `PRAGMA foreign_keys = ON`}); err != nil {
		t.Fatalf("enable PRAGMA foreign_keys = ON: %v", err)
	}

	readFKPragma := func() string {
		stream, qErr := qExec.Query(ctx, driver.BoundStatement{SQL: `PRAGMA foreign_keys`})
		if qErr != nil {
			t.Fatalf("query PRAGMA foreign_keys: %v", qErr)
		}
		defer func() { _ = stream.Close() }()
		row, ok, nErr := stream.Next(nil)
		if nErr != nil || !ok || len(row) == 0 {
			t.Fatalf("read PRAGMA foreign_keys row: ok=%v err=%v", ok, nErr)
		}
		return strings.TrimSpace(row[0].Text)
	}
	if got := readFKPragma(); got != "1" {
		t.Fatalf("expected PRAGMA foreign_keys = 1 before parent rebuild, got %q", got)
	}

	catSpec, err := sqConn.(driver.TableDesignInspector).InspectTableDesign(ctx, "main", "", "categories")
	if err != nil {
		t.Fatalf("InspectTableDesign(categories): %v", err)
	}
	catDraft := *catSpec
	catDraft.Columns = append([]dto.DesignerColumn(nil), catSpec.Columns...)
	catDraft.Columns = append(catDraft.Columns, dto.DesignerColumn{
		Name: "code", DataType: "TEXT", Nullable: false, DefaultExpr: strP("'GEN'"),
	})
	catDraft.Checks = append([]dto.DesignerCheck(nil), catSpec.Checks...)
	catDraft.Checks = append(catDraft.Checks, dto.DesignerCheck{
		Name: "chk_cat_label", Expression: "(length(label) > 0) AND (length(code) > 0)",
	})

	parentRep, err := designer.NewMigrationExecutor().Execute(ctx, sqConn, designer.ExecuteInput{
		PlanInput: designer.PlanInput{
			Dialect:       dto.EngineSQLite,
			Database:      "main",
			Mode:          dto.TableDesignModeAlter,
			OriginalTable: "categories",
			Draft:         catDraft,
		},
		OriginalFingerprint: catSpec.Fingerprint,
	})
	if err != nil || parentRep.OverallStatus != "succeeded" {
		t.Fatalf("rebuilding FK-referenced parent table `categories` failed: rep=%+v err=%v", parentRep, err)
	}
	if got := readFKPragma(); got != "1" {
		t.Fatalf("PRAGMA foreign_keys MUST be restored to 1 after parent rebuild, got %q", got)
	}
	var catCode string
	if err := rawDB.QueryRow(`SELECT code FROM categories WHERE id = 1`).Scan(&catCode); err != nil || catCode != "GEN" {
		t.Fatalf("expected rebuilt parent table `categories` data intact with code='GEN', got %q err=%v", catCode, err)
	}
}

func TestRealDBDesigner_SQLiteRound2Regressions(t *testing.T) {
	ctx := context.Background()
	st := newRealDesignerStack(t)

	dbPath := filepath.Join(st.tmpDir, "sqlite_r2.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	seedSQL := `
		CREATE TABLE pk_inline (
			id INTEGER PRIMARY KEY DESC,
			val TEXT
		);
		CREATE TABLE pk_table (
			id INTEGER,
			val TEXT,
			PRIMARY KEY (id DESC)
		);
		CREATE TABLE idx_src (
			id INTEGER PRIMARY KEY,
			code TEXT
		);
		CREATE INDEX idx_src_code_ci ON idx_src (code COLLATE NOCASE DESC) WHERE code IS NOT NULL;
		INSERT INTO idx_src (code) VALUES ('abc');

		CREATE TABLE trg_log (evt TEXT);
		CREATE TABLE trg_items (
			id INTEGER PRIMARY KEY,
			title TEXT,
			price REAL
		);
		CREATE TRIGGER trg_upd_price AFTER UPDATE OF price ON trg_items BEGIN
			INSERT INTO trg_log (evt) VALUES ('price');
		END;
		CREATE TRIGGER trg_upd_title AFTER UPDATE OF title ON trg_items BEGIN
			INSERT INTO trg_log (evt) VALUES ('title');
		END;
		INSERT INTO trg_items (title, price) VALUES ('Pen', 1.5);
	`
	if _, err := rawDB.Exec(seedSQL); err != nil {
		t.Fatalf("seed SQLite R2 fixture: %v", err)
	}

	connDTO := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-r2-rw",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})

	// 1. Inline vs table-level INTEGER PRIMARY KEY DESC rebuild fidelity + live rowid semantics!
	inlineSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "pk_inline")
	if err != nil {
		t.Fatalf("LoadTableDesign(pk_inline): %v", err)
	}
	if !inlineSpec.Columns[0].PrimaryKeyDesc || inlineSpec.Columns[0].PrimaryKeyTableLevel {
		t.Fatalf("pk_inline expected PrimaryKeyDesc=true PrimaryKeyTableLevel=false, got %+v", inlineSpec.Columns[0])
	}
	tableSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "pk_table")
	if err != nil {
		t.Fatalf("LoadTableDesign(pk_table): %v", err)
	}
	if !tableSpec.Columns[0].PrimaryKeyDesc || !tableSpec.Columns[0].PrimaryKeyTableLevel {
		t.Fatalf("pk_table expected PrimaryKeyDesc=true PrimaryKeyTableLevel=true, got %+v", tableSpec.Columns[0])
	}

	for _, tc := range []struct {
		name string
		spec *dto.TableDesignSpec
	}{
		{name: "pk_inline", spec: inlineSpec},
		{name: "pk_table", spec: tableSpec},
	} {
		draft := *tc.spec
		draft.Columns = append([]dto.DesignerColumn(nil), tc.spec.Columns...)
		draft.Columns[1].Nullable = false
		draft.Columns[1].DefaultExpr = strP("''")
		plan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
			ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: tc.name, Draft: draft, OriginalFingerprint: tc.spec.Fingerprint,
		})
		if err != nil || !plan.CanApply || !plan.RequiresTableRebuild {
			t.Fatalf("%s preview rebuild failed: plan=%+v err=%v", tc.name, plan, err)
		}
		rep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
			ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
			OriginalTable: tc.name, Draft: draft,
			OriginalFingerprint: plan.OriginalFingerprint, TargetSnapshot: plan.TargetSnapshot,
		})
		if err != nil || rep.OverallStatus != "succeeded" {
			t.Fatalf("%s apply rebuild failed: rep=%+v err=%v", tc.name, rep, err)
		}
	}

	// Verify live SQLite rowid semantics AFTER rebuild:
	// - pk_inline (inline INTEGER PRIMARY KEY DESC): NOT a rowid alias -> omitted id stays NULL!
	// - pk_table (table-level PRIMARY KEY (id DESC)): IS a rowid alias -> omitted id auto-populates == _rowid_!
	if _, err := rawDB.Exec(`INSERT INTO pk_inline (val) VALUES ('a')`); err != nil {
		t.Fatalf("insert pk_inline: %v", err)
	}
	var inlineID sql.NullInt64
	var inlineRowID int64
	if err := rawDB.QueryRow(`SELECT id, _rowid_ FROM pk_inline LIMIT 1`).Scan(&inlineID, &inlineRowID); err != nil {
		t.Fatalf("query pk_inline: %v", err)
	}
	if inlineID.Valid || inlineRowID <= 0 {
		t.Fatalf("rebuilt pk_inline must NOT be a rowid alias (id should remain NULL), got id=%+v rowid=%d", inlineID, inlineRowID)
	}

	if _, err := rawDB.Exec(`INSERT INTO pk_table (val) VALUES ('a')`); err != nil {
		t.Fatalf("insert pk_table: %v", err)
	}
	var tableID sql.NullInt64
	var tableRowID int64
	if err := rawDB.QueryRow(`SELECT id, _rowid_ FROM pk_table LIMIT 1`).Scan(&tableID, &tableRowID); err != nil {
		t.Fatalf("query pk_table: %v", err)
	}
	if !tableID.Valid || tableID.Int64 != tableRowID || tableRowID <= 0 {
		t.Fatalf("rebuilt pk_table MUST remain a rowid alias (id == _rowid_), got id=%+v rowid=%d", tableID, tableRowID)
	}

	// 2. Table rename + rebuild rewrites ON idx_src -> ON "idx_dst" preserving COLLATE NOCASE DESC & WHERE!
	idxSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "idx_src")
	if err != nil {
		t.Fatalf("LoadTableDesign(idx_src): %v", err)
	}
	idxDraft := *idxSpec
	idxDraft.Table = "idx_dst"
	idxDraft.Columns = append([]dto.DesignerColumn(nil), idxSpec.Columns...)
	idxDraft.Columns[1].Nullable = false
	idxPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "idx_src", Draft: idxDraft, OriginalFingerprint: idxSpec.Fingerprint,
	})
	if err != nil || !idxPlan.CanApply || !idxPlan.RequiresTableRebuild {
		t.Fatalf("idx_src rename+rebuild preview failed: plan=%+v err=%v", idxPlan, err)
	}
	idxRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "idx_src", Draft: idxDraft,
		OriginalFingerprint: idxPlan.OriginalFingerprint, TargetSnapshot: idxPlan.TargetSnapshot,
	})
	if err != nil || idxRep.OverallStatus != "succeeded" {
		t.Fatalf("idx_src rename+rebuild apply failed: rep=%+v err=%v", idxRep, err)
	}
	var idxTblName, idxSQL string
	if err := rawDB.QueryRow(`SELECT tbl_name, sql FROM sqlite_master WHERE type='index' AND name='idx_src_code_ci'`).Scan(&idxTblName, &idxSQL); err != nil {
		t.Fatalf("query rebuilt renamed index: %v", err)
	}
	if idxTblName != "idx_dst" || !strings.Contains(strings.ToUpper(idxSQL), "COLLATE NOCASE DESC") || !strings.Contains(strings.ToUpper(idxSQL), "WHERE CODE IS NOT NULL") {
		t.Fatalf("renamed index lost table binding or COLLATE/DESC/WHERE semantics: tbl=%q sql=%q", idxTblName, idxSQL)
	}

	// 3. UPDATE OF trigger guard on live SQLite: blocks renaming referenced col, allows safe rebuild!
	trgSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "trg_items")
	if err != nil {
		t.Fatalf("LoadTableDesign(trg_items): %v", err)
	}
	badTrgDraft := *trgSpec
	badTrgDraft.Columns = append([]dto.DesignerColumn(nil), trgSpec.Columns...)
	badTrgDraft.Columns[2].Name = "unit_price"
	badTrgDraft.Columns[2].Nullable = false
	badTrgPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "trg_items", Draft: badTrgDraft, OriginalFingerprint: trgSpec.Fingerprint,
	})
	if err != nil || badTrgPlan.CanApply || len(badTrgPlan.UnsupportedReasons) == 0 {
		t.Fatalf("renaming UPDATE OF trigger column must be blocked: plan=%+v err=%v", badTrgPlan, err)
	}
	if !strings.Contains(strings.Join(badTrgPlan.UnsupportedReasons, ";"), "trg_upd_price") {
		t.Fatalf("expected UnsupportedReasons to identify trg_upd_price, got: %v", badTrgPlan.UnsupportedReasons)
	}

	safeTrgDraft := *trgSpec
	safeTrgDraft.Columns = append([]dto.DesignerColumn(nil), trgSpec.Columns...)
	safeTrgDraft.Columns[2].DataType = "NUMERIC"
	safeTrgDraft.Columns[2].Nullable = false
	safeTrgPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "trg_items", Draft: safeTrgDraft, OriginalFingerprint: trgSpec.Fingerprint,
	})
	if err != nil || !safeTrgPlan.CanApply || !safeTrgPlan.RequiresTableRebuild {
		t.Fatalf("safe rebuild not renaming/dropping UPDATE OF columns must succeed: plan=%+v err=%v", safeTrgPlan, err)
	}
	safeTrgRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "trg_items", Draft: safeTrgDraft,
		OriginalFingerprint: safeTrgPlan.OriginalFingerprint, TargetSnapshot: safeTrgPlan.TargetSnapshot,
	})
	if err != nil || safeTrgRep.OverallStatus != "succeeded" {
		t.Fatalf("safe trigger rebuild apply failed: rep=%+v err=%v", safeTrgRep, err)
	}
	if _, err := rawDB.Exec(`UPDATE trg_items SET price = 2.5 WHERE id = 1`); err != nil {
		t.Fatalf("update price after trigger rebuild: %v", err)
	}
	if _, err := rawDB.Exec(`UPDATE trg_items SET title = 'Marker' WHERE id = 1`); err != nil {
		t.Fatalf("update title after trigger rebuild: %v", err)
	}
	var logCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM trg_log`).Scan(&logCount); err != nil || logCount != 2 {
		t.Fatalf("expected both UPDATE OF triggers to fire after rebuild (2 log rows), got %d err=%v", logCount, err)
	}
}

func TestRealDBDesigner_SQLiteRound3Regressions(t *testing.T) {
	ctx := context.Background()
	st := newRealDesignerStack(t)

	dbPath := filepath.Join(st.tmpDir, "sqlite_r3.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	seedSQL := `
		-- 1. Table-level PRIMARY KEY (id DESC AUTOINCREMENT) with sqlite_sequence high-water mark > max(id).
		CREATE TABLE pk_desc_ai (
			id INTEGER,
			val TEXT,
			PRIMARY KEY (id DESC AUTOINCREMENT)
		);
		INSERT INTO pk_desc_ai (val) VALUES ('a'), ('b'), ('c');
		DELETE FROM pk_desc_ai WHERE id = 3;

		-- 2. Regular rowid table with nullable composite PK containing (NULL, 'b')!
		CREATE TABLE pk_nullable_comp (
			a TEXT,
			b TEXT,
			c TEXT,
			PRIMARY KEY (a, b)
		);
		INSERT INTO pk_nullable_comp (a, b, c) VALUES (NULL, 'b', 'keep');

		-- 3. Standalone index with COLLATE NOCASE DESC on column that will be renamed (code -> sku).
		CREATE TABLE idx_col_ren (
			id INTEGER PRIMARY KEY,
			code TEXT
		);
		CREATE INDEX idx_col_ren_ci ON idx_col_ren (code COLLATE NOCASE DESC);
		INSERT INTO idx_col_ren (code) VALUES ('AbC');

		-- 4. Writable view selecting ONLY id, while INSTEAD OF INSERT writes to base column note!
		CREATE TABLE trig_base (
			id INTEGER PRIMARY KEY,
			note TEXT,
			extra TEXT
		);
		INSERT INTO trig_base (id, note, extra) VALUES (1, 'orig', 'ok');
		CREATE VIEW v_id_only AS SELECT id FROM trig_base;
		CREATE TRIGGER trg_v_id_ins INSTEAD OF INSERT ON v_id_only BEGIN
			INSERT INTO trig_base (id, note, extra) VALUES (NEW.id, 'via_view', 'ok');
		END;
	`
	if _, err := rawDB.Exec(seedSQL); err != nil {
		t.Fatalf("seed SQLite R3 fixture: %v", err)
	}

	connDTO := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-r3-rw",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})

	// 1. Table-level PRIMARY KEY (id DESC AUTOINCREMENT) rebuild preserves AutoIncrement + sqlite_sequence (> 3)!
	aiSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "pk_desc_ai")
	if err != nil {
		t.Fatalf("LoadTableDesign(pk_desc_ai): %v", err)
	}
	if !aiSpec.Columns[0].PrimaryKeyDesc || !aiSpec.Columns[0].PrimaryKeyTableLevel || !aiSpec.Columns[0].AutoIncrement {
		t.Fatalf("expected table-level PRIMARY KEY (id DESC AUTOINCREMENT) metadata, got %+v", aiSpec.Columns[0])
	}
	aiDraft := *aiSpec
	aiDraft.Columns = append([]dto.DesignerColumn(nil), aiSpec.Columns...)
	aiDraft.Columns[1].Nullable = false
	aiPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "pk_desc_ai", Draft: aiDraft, OriginalFingerprint: aiSpec.Fingerprint,
	})
	if err != nil || !aiPlan.CanApply || !aiPlan.RequiresTableRebuild {
		t.Fatalf("pk_desc_ai preview failed: plan=%+v err=%v", aiPlan, err)
	}
	aiRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "pk_desc_ai", Draft: aiDraft,
		OriginalFingerprint: aiPlan.OriginalFingerprint, TargetSnapshot: aiPlan.TargetSnapshot,
	})
	if err != nil || aiRep.OverallStatus != "succeeded" {
		t.Fatalf("pk_desc_ai apply failed: rep=%+v err=%v", aiRep, err)
	}
	if _, err := rawDB.Exec(`INSERT INTO pk_desc_ai (val) VALUES ('d')`); err != nil {
		t.Fatalf("insert pk_desc_ai after rebuild: %v", err)
	}
	var nextID int64
	if err := rawDB.QueryRow(`SELECT MAX(id) FROM pk_desc_ai`).Scan(&nextID); err != nil || nextID <= 3 {
		t.Fatalf("expected sqlite_sequence high-water mark preserved (> 3) for table-level DESC AUTOINCREMENT, got %d err=%v", nextID, err)
	}

	// 2. Regular SQLite rowid table with nullable composite PK preserves (NULL, 'b') row across rebuild!
	nullPKSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "pk_nullable_comp")
	if err != nil {
		t.Fatalf("LoadTableDesign(pk_nullable_comp): %v", err)
	}
	nullPKDraft := *nullPKSpec
	nullPKDraft.Columns = append([]dto.DesignerColumn(nil), nullPKSpec.Columns...)
	nullPKDraft.Columns[2].Nullable = false
	nullPKPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "pk_nullable_comp", Draft: nullPKDraft, OriginalFingerprint: nullPKSpec.Fingerprint,
	})
	if err != nil || !nullPKPlan.CanApply || !nullPKPlan.RequiresTableRebuild {
		t.Fatalf("pk_nullable_comp preview failed: plan=%+v err=%v", nullPKPlan, err)
	}
	nullPKRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "pk_nullable_comp", Draft: nullPKDraft,
		OriginalFingerprint: nullPKPlan.OriginalFingerprint, TargetSnapshot: nullPKPlan.TargetSnapshot,
	})
	if err != nil || nullPKRep.OverallStatus != "succeeded" {
		t.Fatalf("rebuilding regular rowid table with (NULL, 'b') composite PK failed: rep=%+v err=%v", nullPKRep, err)
	}
	var nullCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM pk_nullable_comp WHERE a IS NULL AND b = 'b' AND c = 'keep'`).Scan(&nullCount); err != nil || nullCount != 1 {
		t.Fatalf("expected (NULL, 'b', 'keep') row intact after rebuild, got count=%d err=%v", nullCount, err)
	}

	// 3. Renaming indexed column `code` -> `sku` during rebuild rewrites RawCreateSQL preserving COLLATE NOCASE DESC!
	idxSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "idx_col_ren")
	if err != nil {
		t.Fatalf("LoadTableDesign(idx_col_ren): %v", err)
	}
	idxDraft := *idxSpec
	idxDraft.Columns = append([]dto.DesignerColumn(nil), idxSpec.Columns...)
	idxDraft.Columns[1].Name = "sku"
	idxDraft.Columns[1].Nullable = false
	idxPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "idx_col_ren", Draft: idxDraft, OriginalFingerprint: idxSpec.Fingerprint,
	})
	if err != nil || !idxPlan.CanApply || !idxPlan.RequiresTableRebuild {
		t.Fatalf("idx_col_ren preview failed: plan=%+v err=%v", idxPlan, err)
	}
	idxRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "idx_col_ren", Draft: idxDraft,
		OriginalFingerprint: idxPlan.OriginalFingerprint, TargetSnapshot: idxPlan.TargetSnapshot,
	})
	if err != nil || idxRep.OverallStatus != "succeeded" {
		t.Fatalf("idx_col_ren apply failed: rep=%+v err=%v", idxRep, err)
	}
	var rewrittenIdxSQL string
	if err := rawDB.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_col_ren_ci'`).Scan(&rewrittenIdxSQL); err != nil {
		t.Fatalf("query rewritten index: %v", err)
	}
	if !strings.Contains(rewrittenIdxSQL, `"sku"`) || !strings.Contains(strings.ToUpper(rewrittenIdxSQL), "COLLATE NOCASE DESC") {
		t.Fatalf("expected rewritten index on sku preserving COLLATE NOCASE DESC, got: %q", rewrittenIdxSQL)
	}

	// 4. Writable view selecting ONLY `id` while INSTEAD OF INSERT writes to `note`:
	//    Renaming `note` -> `remarks` MUST fail at EXPLAIN trigger check and roll back atomically!
	tbSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "trig_base")
	if err != nil {
		t.Fatalf("LoadTableDesign(trig_base): %v", err)
	}
	tbDraft := *tbSpec
	tbDraft.Columns = append([]dto.DesignerColumn(nil), tbSpec.Columns...)
	tbDraft.Columns[1].Name = "remarks"
	tbDraft.Columns[2].Nullable = false // force 12-step rebuild!
	tbPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "trig_base", Draft: tbDraft, OriginalFingerprint: tbSpec.Fingerprint,
	})
	if err != nil || !tbPlan.CanApply || !tbPlan.RequiresTableRebuild {
		t.Fatalf("trig_base preview failed: plan=%+v err=%v", tbPlan, err)
	}
	tbRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "trig_base", Draft: tbDraft,
		OriginalFingerprint: tbPlan.OriginalFingerprint, TargetSnapshot: tbPlan.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("trig_base apply err: %v", err)
	}
	if tbRep.OverallStatus != "rolled_back" || tbRep.FailedCount != 1 || tbRep.RequireInspectDDL {
		t.Fatalf("expected rolled_back when INSTEAD OF trigger references renamed column `note`, got: %+v", tbRep)
	}
	foundTriggerFail := false
	for _, sr := range tbRep.StepResults {
		if sr.Outcome == dto.StepFailed {
			if strings.Contains(sr.SQL, "EXPLAIN INSERT") && strings.Contains(sr.Title, "trg_v_id_ins") {
				foundTriggerFail = true
			} else {
				t.Fatalf("expected failing step to be EXPLAIN trigger check for trg_v_id_ins, got: %+v", sr)
			}
		}
	}
	if !foundTriggerFail {
		t.Fatalf("expected StepFailed on EXPLAIN trigger check, got: %+v", tbRep.StepResults)
	}
	// Verify original table + writable view + INSTEAD OF INSERT trigger remain 100% intact & working!
	if _, err := rawDB.Exec(`INSERT INTO v_id_only (id) VALUES (2)`); err != nil {
		t.Fatalf("writable view v_id_only broke after rolled-back rebuild: %v", err)
	}
	var noteVal string
	if err := rawDB.QueryRow(`SELECT note FROM trig_base WHERE id = 2`).Scan(&noteVal); err != nil || noteVal != "via_view" {
		t.Fatalf("expected row inserted through intact INSTEAD OF trigger, got %q err=%v", noteVal, err)
	}
}

func TestRealDBDesigner_SQLiteRound4Regressions(t *testing.T) {
	ctx := context.Background()
	st := newRealDesignerStack(t)

	dbPath := filepath.Join(st.tmpDir, "sqlite_r4.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	seedSQL := `
		-- 1. View triggers with single-quoted UPDATE OF column + unresolved column (legacy),
		--    all-unresolved UPDATE OF trigger (ghost_old), and unconditional UPDATE trigger.
		CREATE TABLE t_r4 (
			id INTEGER PRIMARY KEY,
			note TEXT,
			extra TEXT
		);
		INSERT INTO t_r4 (id, note, extra) VALUES (1, 'hello', 'ok');

		CREATE VIEW v_upd_mixed AS SELECT id, note FROM t_r4;
		CREATE TRIGGER trg_upd_mixed INSTEAD OF UPDATE OF 'note', legacy ON v_upd_mixed BEGIN
			UPDATE t_r4 SET note = NEW.note WHERE id = OLD.id;
		END;

		CREATE VIEW v_upd_dead AS SELECT id FROM t_r4;
		CREATE TRIGGER trg_upd_dead INSTEAD OF UPDATE OF ghost_old ON v_upd_dead BEGIN
			SELECT 1;
		END;

		CREATE VIEW v_upd_any AS SELECT id, note FROM t_r4;
		CREATE TRIGGER trg_upd_any INSTEAD OF UPDATE ON v_upd_any BEGIN
			UPDATE t_r4 SET note = NEW.note WHERE id = OLD.id;
		END;

		-- 2. SELECT * view with previously unresolved UPDATE OF archived trigger -> adding archived activates it!
		CREATE TABLE t_star (
			id INTEGER PRIMARY KEY,
			title TEXT
		);
		INSERT INTO t_star (id, title) VALUES (1, 'first');
		CREATE VIEW v_star AS SELECT * FROM t_star;
		CREATE TRIGGER trg_star_arch INSTEAD OF UPDATE OF archived ON v_star BEGIN
			UPDATE t_star SET title = NEW.title WHERE id = OLD.id;
		END;

		-- 3. Partial index WHERE active = 1 where active is dropped and status is renamed to active.
		CREATE TABLE t_part (
			id INTEGER PRIMARY KEY,
			active INTEGER,
			status INTEGER
		);
		CREATE INDEX idx_part_act ON t_part (id) WHERE active = 1;
	`
	if _, err := rawDB.Exec(seedSQL); err != nil {
		t.Fatalf("seed SQLite R4 fixture: %v", err)
	}

	connDTO := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-r4-rw",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})

	// 1. Rebuild t_r4 (changing extra -> NOT NULL):
	//    - Single-quoted 'note' + unresolved legacy passes, probing ONLY resolved "note" and echoing concrete SQL!
	//    - All-unresolved ghost_old skips UPDATE probe and passes!
	//    - Unconditional INSTEAD OF UPDATE has valid comment preview (no SET ...), executes concrete EXPLAIN UPDATE,
	//      and echoes concrete SQL in report.StepResults!
	r4Spec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "t_r4")
	if err != nil {
		t.Fatalf("LoadTableDesign(t_r4): %v", err)
	}
	r4Draft := *r4Spec
	r4Draft.Columns = append([]dto.DesignerColumn(nil), r4Spec.Columns...)
	r4Draft.Columns[2].Nullable = false
	r4Plan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_r4", Draft: r4Draft, OriginalFingerprint: r4Spec.Fingerprint,
	})
	if err != nil || !r4Plan.CanApply || !r4Plan.RequiresTableRebuild {
		t.Fatalf("t_r4 preview failed: plan=%+v err=%v", r4Plan, err)
	}
	for _, stp := range r4Plan.Steps {
		if strings.Contains(stp.SQL, "SET ...") {
			t.Fatalf("preview step must not contain invalid SET ... placeholder: %+v", stp)
		}
	}
	r4Rep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_r4", Draft: r4Draft,
		OriginalFingerprint: r4Plan.OriginalFingerprint, TargetSnapshot: r4Plan.TargetSnapshot,
	})
	if err != nil || r4Rep.OverallStatus != "succeeded" {
		t.Fatalf("t_r4 rebuild with mixed/unresolved/unconditional UPDATE triggers failed: rep=%+v err=%v", r4Rep, err)
	}
	sawMixedResolvedSQL := false
	sawUncondSQL := false
	for _, sr := range r4Rep.StepResults {
		if strings.Contains(sr.Title, "trg_upd_mixed") && sr.SQL == `EXPLAIN UPDATE "main"."v_upd_mixed" SET "note" = NULL WHERE 0` {
			sawMixedResolvedSQL = true
		}
		if strings.Contains(sr.Title, "trg_upd_any") && strings.HasPrefix(sr.SQL, `EXPLAIN UPDATE "main"."v_upd_any" SET "`) && strings.HasSuffix(sr.SQL, `" = NULL WHERE 0`) {
			sawUncondSQL = true
		}
	}
	if !sawMixedResolvedSQL || !sawUncondSQL {
		t.Fatalf("expected concrete runtime EXPLAIN UPDATE SQL echoed in MigrationReport (mixed=%v uncond=%v): %+v", sawMixedResolvedSQL, sawUncondSQL, r4Rep.StepResults)
	}
	if _, err := rawDB.Exec(`UPDATE v_upd_mixed SET note = 'updated' WHERE id = 1`); err != nil {
		t.Fatalf("v_upd_mixed INSTEAD OF UPDATE broke after rebuild: %v", err)
	}
	var updatedNote string
	if err := rawDB.QueryRow(`SELECT note FROM t_r4 WHERE id = 1`).Scan(&updatedNote); err != nil || updatedNote != "updated" {
		t.Fatalf("expected base table t_r4.note updated via v_upd_mixed trigger from 'hello' to 'updated', got %q err=%v", updatedNote, err)
	}

	// 2. Adding column `archived` to `t_star` newly binds `trg_star_arch` (UPDATE OF archived on SELECT * view v_star) ->
	//    MUST fail at trigger check step and atomically roll back the entire rebuild!
	starSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "t_star")
	if err != nil {
		t.Fatalf("LoadTableDesign(t_star): %v", err)
	}
	starDraft := *starSpec
	starDraft.Columns = append([]dto.DesignerColumn(nil), starSpec.Columns...)
	starDraft.Columns[1].Nullable = false // force 12-step rebuild!
	starDraft.Columns = append(starDraft.Columns, dto.DesignerColumn{Name: "archived", DataType: "INTEGER", Nullable: true})
	starPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_star", Draft: starDraft, OriginalFingerprint: starSpec.Fingerprint,
	})
	if err != nil || !starPlan.CanApply || !starPlan.RequiresTableRebuild {
		t.Fatalf("t_star preview failed: plan=%+v err=%v", starPlan, err)
	}
	starRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_star", Draft: starDraft,
		OriginalFingerprint: starPlan.OriginalFingerprint, TargetSnapshot: starPlan.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("t_star apply err: %v", err)
	}
	if starRep.OverallStatus != "rolled_back" || starRep.FailedCount != 1 || starRep.RequireInspectDDL {
		t.Fatalf("expected rolled_back when SELECT * view newly binds UPDATE OF archived trigger, got: %+v", starRep)
	}
	foundNewlyBoundFail := false
	for _, sr := range starRep.StepResults {
		if sr.Outcome == dto.StepFailed && strings.Contains(sr.Title, "trg_star_arch") && strings.Contains(sr.RawDBError, "新绑定") {
			foundNewlyBoundFail = true
		}
	}
	if !foundNewlyBoundFail {
		t.Fatalf("expected failing step to report newly bound UPDATE OF archived on trg_star_arch: %+v", starRep.StepResults)
	}
	// Verify `archived` column did NOT leak onto t_star after rollback!
	starAfter, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "t_star")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range starAfter.Columns {
		if c.Name == "archived" {
			t.Fatalf("t_star rollback failed: archived column leaked!")
		}
	}

	// 3. Partial index WHERE active = 1: dropping `active` and renaming `status` -> `active` MUST block in planning!
	partSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "t_part")
	if err != nil {
		t.Fatalf("LoadTableDesign(t_part): %v", err)
	}
	partDraft := *partSpec
	partDraft.Columns = []dto.DesignerColumn{
		partSpec.Columns[0],
		{OriginalName: "status", Name: "active", DataType: "INTEGER", Nullable: true},
	}
	partPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_part", Draft: partDraft, OriginalFingerprint: partSpec.Fingerprint,
	})
	if err != nil || partPlan.CanApply || len(partPlan.UnsupportedReasons) == 0 {
		t.Fatalf("dropping active and renaming status->active must block partial index WHERE active = 1: plan=%+v err=%v", partPlan, err)
	}

	// 4. Column identity replacement on base table with dependent INSTEAD OF trigger view:
	//    dropping `note` and renaming `spare` -> `note` MUST block rebuild so `v_rep` & trigger cannot silently rebind!
	if _, err := rawDB.Exec(`
		CREATE TABLE t_rep (id INTEGER PRIMARY KEY, note TEXT, spare TEXT);
		INSERT INTO t_rep (id, note, spare) VALUES (1, 'orig_note', 'spare_val');
		CREATE VIEW v_rep AS SELECT id, note FROM t_rep;
		CREATE TRIGGER trg_v_rep_upd INSTEAD OF UPDATE OF note ON v_rep BEGIN
			UPDATE t_rep SET note = NEW.note WHERE id = OLD.id;
		END;

		CREATE TABLE t_expr (id INTEGER PRIMARY KEY, name TEXT, other TEXT);
		INSERT INTO t_expr (id, name, other) VALUES (1, 'Alpha', 'keep');
		CREATE INDEX idx_t_expr_lo ON t_expr (lower(name));
	`); err != nil {
		t.Fatalf("seed R5 SQLite tables: %v", err)
	}
	repSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "t_rep")
	if err != nil {
		t.Fatalf("LoadTableDesign(t_rep): %v", err)
	}
	repDraft := *repSpec
	repDraft.Columns = []dto.DesignerColumn{
		repSpec.Columns[0],
		{OriginalName: "spare", Name: "note", DataType: "TEXT", Nullable: true},
	}
	repPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_rep", Draft: repDraft, OriginalFingerprint: repSpec.Fingerprint,
	})
	if err != nil || repPlan.CanApply || len(repPlan.UnsupportedReasons) == 0 {
		t.Fatalf("dropping note and renaming spare->note must block rebuild with INSTEAD OF view v_rep: plan=%+v err=%v", repPlan, err)
	}

	// 5. Expression index on live SQLite: blocks when referenced column `name` is renamed/dropped,
	//    allows rebuild when unrelated column `other` is dropped!
	exprSpec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "main", "", "t_expr")
	if err != nil {
		t.Fatalf("LoadTableDesign(t_expr): %v", err)
	}
	exprBad := *exprSpec
	exprBad.Columns = append([]dto.DesignerColumn(nil), exprSpec.Columns...)
	exprBad.Columns[1].Name = "title"
	exprBad.Columns[1].Nullable = false
	exprBadPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_expr", Draft: exprBad, OriginalFingerprint: exprSpec.Fingerprint,
	})
	if err != nil || exprBadPlan.CanApply || len(exprBadPlan.UnsupportedReasons) == 0 {
		t.Fatalf("renaming expression-indexed column `name` must block SQLite rebuild: plan=%+v err=%v", exprBadPlan, err)
	}
	exprSafe := *exprSpec
	exprSafe.Columns = append([]dto.DesignerColumn(nil), exprSpec.Columns[:2]...) // drop unrelated `other`!
	exprSafePlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_expr", Draft: exprSafe, OriginalFingerprint: exprSpec.Fingerprint,
	})
	if err != nil || !exprSafePlan.CanApply || !exprSafePlan.RequiresTableRebuild {
		t.Fatalf("dropping unrelated column `other` with surviving expression index must succeed: plan=%+v err=%v", exprSafePlan, err)
	}
	exprSafeRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "main", Mode: dto.TableDesignModeAlter,
		OriginalTable: "t_expr", Draft: exprSafe,
		OriginalFingerprint: exprSafePlan.OriginalFingerprint, TargetSnapshot: exprSafePlan.TargetSnapshot,
	})
	if err != nil || exprSafeRep.OverallStatus != "succeeded" {
		t.Fatalf("rebuilding t_expr dropping unrelated column failed: rep=%+v err=%v", exprSafeRep, err)
	}
	var exprSQL string
	if err := rawDB.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_t_expr_lo'`).Scan(&exprSQL); err != nil || !strings.Contains(strings.ToLower(exprSQL), "lower(name)") {
		t.Fatalf("expected expression index idx_t_expr_lo intact after safe rebuild, got %q err=%v", exprSQL, err)
	}
}

// =============================================================================
// Real MySQL 8.4 & MariaDB 11.4 Integration Tests (guarded by HESPER_REQUIRE_REAL_DB)
// Exercises CREATE TABLE, single-stmt ALTER TABLE, and multi-step `partial_applied`!
// =============================================================================
func TestRealDBDesigner_MySQLAndMariaDB(t *testing.T) {
	engines := []struct {
		label  string
		engine dto.EngineType
		port   int
	}{
		{label: "MySQL 8.4", engine: dto.EngineMySQL, port: 13306},
		{label: "MariaDB 11.4", engine: dto.EngineMariaDB, port: 13307},
	}

	for _, tc := range engines {
		tc := tc
		t.Run(string(tc.engine), func(t *testing.T) {
			requireRealDesignerEndpoint(t, tc.label, "127.0.0.1", tc.port)
			ctx := context.Background()
			st := newRealDesignerStack(t)

			suf := designerSuffix()
			tblName := "dsgn_" + suf
			colliderName := "dsgn_col_" + suf

			adminDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/sqlm_demo", tc.port))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = adminDB.Exec("DROP TABLE IF EXISTS `" + tblName + "`")
				_, _ = adminDB.Exec("DROP TABLE IF EXISTS `" + colliderName + "`")
				_ = adminDB.Close()
			})

			connDTO := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "real-" + string(tc.engine),
				Driver: tc.engine,
				Params: dto.ConnectionParams{
					Host: "127.0.0.1", Port: tc.port, Username: "root", DefaultDatabase: "sqlm_demo",
				},
				Password:       "sqlm_root_pw",
				UpdatePassword: true,
			})

			// 1. CREATE TABLE (SingleStmt)
			createDraft := dto.TableDesignSpec{
				Table:     tblName,
				Engine:    "InnoDB",
				Charset:   "utf8mb4",
				Collation: "utf8mb4_unicode_ci",
				Comment:   "Designer test table",
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, AutoIncrement: true},
					{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
					{Name: "qty", DataType: "INT", Nullable: false, DefaultExpr: strP("1")},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "idx_" + suf + "_code", Columns: []string{"code"}, Unique: true},
				},
				Checks: []dto.DesignerCheck{
					{Name: "chk_" + suf + "_qty", Expression: "qty >= 0"},
				},
			}
			cPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
				ConnectionID: connDTO.ID, Database: "sqlm_demo", Mode: dto.TableDesignModeCreate, Draft: createDraft,
			})
			if err != nil || !cPlan.CanApply || cPlan.PlanAtomicity != dto.AtomicitySingleStmt {
				t.Fatalf("%s create preview failed: plan=%+v err=%v", tc.label, cPlan, err)
			}
			cRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
				ConnectionID: connDTO.ID, Database: "sqlm_demo", Mode: dto.TableDesignModeCreate,
				Draft: createDraft, TargetSnapshot: cPlan.TargetSnapshot,
			})
			if err != nil || cRep.OverallStatus != "succeeded" {
				t.Fatalf("%s create apply failed: rep=%+v err=%v", tc.label, cRep, err)
			}

			// 2. ALTER TABLE combined single statement (add col, rename col, modify comment)
			spec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "sqlm_demo", "", tblName)
			if err != nil {
				t.Fatalf("%s LoadTableDesign: %v", tc.label, err)
			}
			alterDraft := *spec
			alterDraft.Columns = append([]dto.DesignerColumn(nil), spec.Columns...)
			alterDraft.Columns[1].Name = "sku_code"
			alterDraft.Columns[1].DataType = "VARCHAR(64)"
			alterDraft.Columns = append(alterDraft.Columns, dto.DesignerColumn{
				Name: "note", DataType: "VARCHAR(120)", Nullable: true, Comment: "Added note",
			})
			aPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
				ConnectionID: connDTO.ID, Database: "sqlm_demo", Mode: dto.TableDesignModeAlter,
				OriginalTable: tblName, Draft: alterDraft, OriginalFingerprint: spec.Fingerprint,
			})
			if err != nil || !aPlan.CanApply || aPlan.PlanAtomicity != dto.AtomicitySingleStmt {
				t.Fatalf("%s alter preview failed: plan=%+v err=%v", tc.label, aPlan, err)
			}
			aRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
				ConnectionID: connDTO.ID, Database: "sqlm_demo", Mode: dto.TableDesignModeAlter,
				OriginalTable: tblName, Draft: alterDraft,
				OriginalFingerprint: aPlan.OriginalFingerprint, TargetSnapshot: aPlan.TargetSnapshot,
			})
			if err != nil || aRep.OverallStatus != "succeeded" {
				t.Fatalf("%s alter apply failed: rep=%+v err=%v", tc.label, aRep, err)
			}

			// 3. Multi-step partial_applied: create colliding table, then alter + rename to collider ->
			//    Step 0 (ALTER TABLE add column) succeeds, Step 1 (RENAME TABLE to existing collider) fails!
			if _, err := adminDB.Exec("CREATE TABLE `" + colliderName + "` (id INT PRIMARY KEY)"); err != nil {
				t.Fatalf("%s create collider: %v", tc.label, err)
			}
			spec2, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "sqlm_demo", "", tblName)
			if err != nil {
				t.Fatal(err)
			}
			partialDraft := *spec2
			partialDraft.Table = colliderName
			partialDraft.Columns = append([]dto.DesignerColumn(nil), spec2.Columns...)
			partialDraft.Columns = append(partialDraft.Columns, dto.DesignerColumn{
				Name: "partial_col", DataType: "INT", Nullable: true,
			})
			pPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
				ConnectionID: connDTO.ID, Database: "sqlm_demo", Mode: dto.TableDesignModeAlter,
				OriginalTable: tblName, Draft: partialDraft, OriginalFingerprint: spec2.Fingerprint,
			})
			if err != nil || !pPlan.CanApply || pPlan.PlanAtomicity != dto.AtomicityNonAtomic || len(pPlan.Steps) != 2 {
				t.Fatalf("%s partial preview unexpected: plan=%+v err=%v", tc.label, pPlan, err)
			}
			pRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
				ConnectionID: connDTO.ID, Database: "sqlm_demo", Mode: dto.TableDesignModeAlter,
				OriginalTable: tblName, Draft: partialDraft,
				OriginalFingerprint: pPlan.OriginalFingerprint, TargetSnapshot: pPlan.TargetSnapshot,
			})
			if err != nil {
				t.Fatalf("%s partial apply err: %v", tc.label, err)
			}
			if pRep.OverallStatus != "partial_applied" || pRep.SucceededCount != 1 || pRep.FailedCount != 1 {
				t.Fatalf("%s expected partial_applied (step 0 applied, step 1 failed), got: %+v", tc.label, pRep)
			}
			if pRep.StepResults[0].Outcome != dto.StepApplied || pRep.StepResults[1].Outcome != dto.StepFailed {
				t.Fatalf("%s unexpected step outcomes: %+v", tc.label, pRep.StepResults)
			}
		})
	}
}

// =============================================================================
// Real PostgreSQL 16 Integration Test (guarded by HESPER_REQUIRE_REAL_DB)
// Exercises CREATE TABLE, ALTER TABLE, and transactional rollback (`rolled_back`)!
// =============================================================================
func TestRealDBDesigner_PostgreSQLCreateAlterAndRollback(t *testing.T) {
	requireRealDesignerEndpoint(t, "PostgreSQL 16", "127.0.0.1", 15432)
	ctx := context.Background()
	st := newRealDesignerStack(t)

	suf := designerSuffix()
	tblName := "dsgn_pg_" + suf

	pgConn, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pgConn.Exec(context.Background(), fmt.Sprintf(`DROP TABLE IF EXISTS "public"."%s"`, tblName))
		_ = pgConn.Close(context.Background())
	})

	connDTO := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host: "127.0.0.1", Port: 15432, Username: "postgres", DefaultDatabase: "sqlm_demo",
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       "sqlm_pg_pw",
		UpdatePassword: true,
	})

	// 1. CREATE TABLE (transactional with index + comments)
	createDraft := dto.TableDesignSpec{
		Table:   tblName,
		Comment: "PG designer table",
		Columns: []dto.DesignerColumn{
			{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, IdentityKind: "by_default"},
			{Name: "raw_val", DataType: "TEXT", Nullable: false, Comment: "Raw text"},
		},
		Indexes: []dto.DesignerIndex{
			{Name: "idx_" + suf + "_raw", Columns: []string{"raw_val"}},
		},
	}
	cPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "sqlm_demo", Schema: "public", Mode: dto.TableDesignModeCreate, Draft: createDraft,
	})
	if err != nil || !cPlan.CanApply || cPlan.PlanAtomicity != dto.AtomicityTransactional {
		t.Fatalf("PG create preview failed: plan=%+v err=%v", cPlan, err)
	}
	cRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "sqlm_demo", Schema: "public", Mode: dto.TableDesignModeCreate,
		Draft: createDraft, TargetSnapshot: cPlan.TargetSnapshot,
	})
	if err != nil || cRep.OverallStatus != "succeeded" {
		t.Fatalf("PG create apply failed: rep=%+v err=%v", cRep, err)
	}

	// Seed a row violating the CHECK constraint we add in Step 1 below so Step 0 succeeds and Step 1 fails!
	if _, err := pgConn.Exec(ctx, fmt.Sprintf(`INSERT INTO "public"."%s" ("raw_val") VALUES ('not-an-int')`, tblName)); err != nil {
		t.Fatalf("seed PG row: %v", err)
	}

	// 2. Transactional ALTER TABLE rollback (preserving original column order with new column appended):
	//    Step 0 adds valid column `good_col`, Step 1 adds CHECK (`raw_val <> 'not-an-int'`) which fails on existing row ->
	//    Assert OverallStatus == "rolled_back", Step 0 == StepRolledBack, Step 1 == StepFailed, AND `good_col` NOT present!
	spec, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "sqlm_demo", "public", tblName)
	if err != nil {
		t.Fatalf("PG LoadTableDesign: %v", err)
	}
	rbDraft := *spec
	rbDraft.Columns = append([]dto.DesignerColumn(nil), spec.Columns...)
	rbDraft.Checks = append([]dto.DesignerCheck(nil), spec.Checks...)
	rbDraft.Columns = append(rbDraft.Columns, dto.DesignerColumn{Name: "good_col", DataType: "TEXT", Nullable: true})
	rbDraft.Checks = append(rbDraft.Checks, dto.DesignerCheck{
		Name:       "chk_" + suf + "_raw",
		Expression: "raw_val <> 'not-an-int'",
	})

	rbPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "sqlm_demo", Schema: "public", Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: rbDraft, OriginalFingerprint: spec.Fingerprint,
	})
	if err != nil || !rbPlan.CanApply || len(rbPlan.Steps) != 2 ||
		!strings.Contains(rbPlan.Steps[0].SQL, "ADD COLUMN") ||
		!strings.Contains(rbPlan.Steps[1].SQL, "ADD CONSTRAINT") {
		t.Fatalf("PG rollback preview unexpected: plan=%+v err=%v", rbPlan, err)
	}
	rbRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "sqlm_demo", Schema: "public", Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: rbDraft,
		OriginalFingerprint: rbPlan.OriginalFingerprint, TargetSnapshot: rbPlan.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("PG rollback apply err: %v", err)
	}
	if rbRep.OverallStatus != "rolled_back" || rbRep.StepResults[0].Outcome != dto.StepRolledBack || rbRep.StepResults[1].Outcome != dto.StepFailed {
		t.Fatalf("expected PG transactional rolled_back (step 0 rolled_back, step 1 failed), got: %+v", rbRep)
	}

	// Confirm `good_col` and the failed CHECK constraint were completely rolled back!
	specAfterRB, err := st.designerSvc.LoadTableDesign(ctx, connDTO.ID, "sqlm_demo", "public", tblName)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range specAfterRB.Columns {
		if c.Name == "good_col" {
			t.Fatalf("PG transactional rollback failed: good_col leaked into table!")
		}
	}
	for _, chk := range specAfterRB.Checks {
		if chk.Name == "chk_"+suf+"_raw" {
			t.Fatalf("PG transactional rollback failed: check constraint leaked into table!")
		}
	}

	// 3. Valid PG ALTER TABLE succeeds (add column, rename column, update comment).
	okDraft := *specAfterRB
	okDraft.Comment = "Updated PG comment"
	okDraft.Columns = append([]dto.DesignerColumn(nil), specAfterRB.Columns...)
	okDraft.Columns[1].Name = "payload_text"
	okDraft.Columns = append(okDraft.Columns, dto.DesignerColumn{Name: "tag", DataType: "VARCHAR(50)", Nullable: true})
	okPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: connDTO.ID, Database: "sqlm_demo", Schema: "public", Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: okDraft, OriginalFingerprint: specAfterRB.Fingerprint,
	})
	if err != nil || !okPlan.CanApply {
		t.Fatalf("PG valid alter preview failed: %+v err=%v", okPlan, err)
	}
	okRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: connDTO.ID, Database: "sqlm_demo", Schema: "public", Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: okDraft,
		OriginalFingerprint: okPlan.OriginalFingerprint, TargetSnapshot: okPlan.TargetSnapshot,
	})
	if err != nil || okRep.OverallStatus != "succeeded" {
		t.Fatalf("PG valid alter apply failed: %+v err=%v", okRep, err)
	}
}

// =============================================================================
// Real Oracle Free 23ai Integration Test (guarded by HESPER_REQUIRE_ORACLE)
// Exercises CREATE TABLE, ALTER TABLE (add/modify/rename/drop col, index, comment),
// ReadOnly=true fail-closed, and ErrSchemaChanged fingerprint guard on isolated scratch table!
// =============================================================================
func TestRealDBDesigner_OracleFreeCreateAlterAndSafety(t *testing.T) {
	require := os.Getenv("HESPER_REQUIRE_ORACLE") == "1"
	if !require && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD (or HESPER_REQUIRE_ORACLE=1) to run real Oracle designer tests")
	}
	host := os.Getenv("ORACLE_HOST")
	portStr := os.Getenv("ORACLE_PORT")
	svc := os.Getenv("ORACLE_SERVICE")
	ownerUser := os.Getenv("ORACLE_OWNER_USER")
	ownerPass := os.Getenv("ORACLE_OWNER_PASSWORD")
	owner := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner == "" {
		owner = strings.ToUpper(ownerUser)
	}
	if host == "" || portStr == "" || svc == "" || ownerUser == "" || ownerPass == "" || owner == "" {
		if require {
			t.Fatalf("HESPER_REQUIRE_ORACLE=1 but Oracle env vars incomplete")
		}
		t.Skip("Oracle env vars incomplete")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("invalid ORACLE_PORT: %v", err)
	}

	ctx := context.Background()
	st := newRealDesignerStack(t)

	suf := strings.ToUpper(designerSuffix())
	if len(suf) > 10 {
		suf = suf[len(suf)-10:]
	}
	tblName := "HESPER_DSGN_" + suf
	idxName := "IDX_DSGN_" + suf

	// Admin DB connection for guaranteed t.Cleanup drop and concurrent DDL simulation.
	u := url.URL{
		Scheme:   "oracle",
		User:     url.UserPassword(ownerUser, ownerPass),
		Host:     net.JoinHostPort(host, strconv.Itoa(port)),
		Path:     "/" + svc,
		RawQuery: "FAST+LOGIN=FALSE&SERVER+LOCATION=UTC",
	}
	adminDB := sql.OpenDB(go_ora.NewConnector(u.String()))
	adminDB.SetMaxOpenConns(2)
	adminDB.SetMaxIdleConns(0)
	t.Cleanup(func() {
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tblName))
		_ = adminDB.Close()
	})

	rwConn := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-dsgn-rw",
		Driver:   dto.EngineOracle,
		ReadOnly: false,
		Params: dto.ConnectionParams{
			Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc,
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       ownerPass,
		UpdatePassword: true,
	})
	roConn := saveDesignerConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-dsgn-ro",
		Driver:   dto.EngineOracle,
		ReadOnly: true,
		Params: dto.ConnectionParams{
			Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc,
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       ownerPass,
		UpdatePassword: true,
	})

	// 1. CREATE TABLE via DesignerService -> OracleDesignerExecutor
	createDraft := dto.TableDesignSpec{
		Table:   tblName,
		Comment: "Oracle designer scratch table",
		Columns: []dto.DesignerColumn{
			{Name: "ID", DataType: "NUMBER(18)", Nullable: false, PrimaryKey: true},
			{Name: "TITLE", DataType: "VARCHAR2(60 CHAR)", Nullable: false, DefaultExpr: strP("'INIT'"), Comment: "Title col"},
			{Name: "LEGACY", DataType: "VARCHAR2(20 CHAR)", Nullable: true},
		},
		Checks: []dto.DesignerCheck{
			{Name: "CHK_ID_" + suf, Expression: "ID > 0"},
		},
	}
	cPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeCreate, Draft: createDraft,
	})
	if err != nil || !cPlan.CanApply {
		t.Fatalf("Oracle create preview failed: plan=%+v err=%v", cPlan, err)
	}
	cRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeCreate,
		Draft: createDraft, TargetSnapshot: cPlan.TargetSnapshot,
	})
	if err != nil || cRep.OverallStatus != "succeeded" {
		t.Fatalf("Oracle create apply failed: rep=%+v err=%v", cRep, err)
	}

	// 2. Load & ALTER TABLE (add column, modify column, rename column, drop column, add index, update comment)
	spec, err := st.designerSvc.LoadTableDesign(ctx, rwConn.ID, svc, owner, tblName)
	if err != nil {
		t.Fatalf("Oracle LoadTableDesign: %v", err)
	}
	alterDraft := *spec
	alterDraft.Comment = "Updated Oracle scratch comment"
	alterDraft.Columns = []dto.DesignerColumn{
		spec.Columns[0], // ID unchanged
		{
			OriginalName: spec.Columns[1].Name,
			Name:         "HEADLINE",           // rename TITLE -> HEADLINE
			DataType:     "VARCHAR2(120 CHAR)", // widen type
			Nullable:     false,                // unchanged NOT NULL (must not emit redundant NOT NULL!)
			DefaultExpr:  spec.Columns[1].DefaultExpr,
			Comment:      "Renamed headline",
		},
		// LEGACY dropped!
		{
			Name:     "SCORE",
			DataType: "NUMBER(10)",
			Nullable: true,
			Comment:  "Added score",
		},
	}
	alterDraft.Indexes = append([]dto.DesignerIndex(nil), spec.Indexes...)
	alterDraft.Indexes = append(alterDraft.Indexes, dto.DesignerIndex{
		Name: idxName, Columns: []string{"HEADLINE"},
	})

	aPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: alterDraft, OriginalFingerprint: spec.Fingerprint,
	})
	if err != nil || !aPlan.CanApply {
		t.Fatalf("Oracle alter preview failed: plan=%+v err=%v", aPlan, err)
	}
	aRep, err := st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: alterDraft,
		OriginalFingerprint: aPlan.OriginalFingerprint, TargetSnapshot: aPlan.TargetSnapshot,
	})
	if err != nil || aRep.OverallStatus != "succeeded" {
		t.Fatalf("Oracle alter apply failed: rep=%+v err=%v", aRep, err)
	}

	// Reload & verify altered schema live!
	reloaded, err := st.designerSvc.LoadTableDesign(ctx, rwConn.ID, svc, owner, tblName)
	if err != nil {
		t.Fatalf("Oracle reload after alter: %v", err)
	}
	if reloaded.Comment != "Updated Oracle scratch comment" {
		t.Fatalf("expected updated table comment, got %q", reloaded.Comment)
	}
	var colNames []string
	for _, c := range reloaded.Columns {
		colNames = append(colNames, c.Name)
	}
	if !slices.Contains(colNames, "HEADLINE") || !slices.Contains(colNames, "SCORE") || slices.Contains(colNames, "LEGACY") {
		t.Fatalf("unexpected Oracle columns after alter: %v", colNames)
	}

	// 3. ReadOnly=true fail-closed on Oracle!
	roSpec, err := st.designerSvc.LoadTableDesign(ctx, roConn.ID, svc, owner, tblName)
	if err != nil || !roSpec.ReadOnly {
		t.Fatalf("Oracle RO LoadTableDesign failed: spec=%+v err=%v", roSpec, err)
	}
	roDraft := *roSpec
	roDraft.Columns = append([]dto.DesignerColumn(nil), roSpec.Columns...)
	roDraft.Columns = append(roDraft.Columns, dto.DesignerColumn{Name: "RO_BLOCKED", DataType: "NUMBER(5)", Nullable: true})
	roPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: roDraft, OriginalFingerprint: roSpec.Fingerprint,
	})
	if err != nil || roPlan.CanApply {
		t.Fatalf("Oracle RO preview should succeed with CanApply=false: plan=%+v err=%v", roPlan, err)
	}
	_, err = st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: roDraft,
		OriginalFingerprint: roPlan.OriginalFingerprint, TargetSnapshot: roPlan.TargetSnapshot,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("expected Oracle ErrReadOnlyDenied on RO apply, got %v", err)
	}

	// 4. ErrSchemaChanged fingerprint guard on Oracle after concurrent DDL!
	driftDraft := *reloaded
	driftDraft.Columns = append([]dto.DesignerColumn(nil), reloaded.Columns...)
	driftDraft.Columns = append(driftDraft.Columns, dto.DesignerColumn{Name: "DESIGNER_COL", DataType: "NUMBER(5)", Nullable: true})
	driftPlan, err := st.designerSvc.PreviewTableDesign(ctx, dto.TableDesignPlanRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: driftDraft, OriginalFingerprint: reloaded.Fingerprint,
	})
	if err != nil || !driftPlan.CanApply {
		t.Fatalf("Oracle drift preview failed: %+v err=%v", driftPlan, err)
	}
	if _, err := adminDB.Exec(fmt.Sprintf(`ALTER TABLE "%s"."%s" ADD ("EXT_DDL_COL" NUMBER(5))`, owner, tblName)); err != nil {
		t.Fatalf("concurrent Oracle DDL failed: %v", err)
	}
	_, err = st.designerSvc.ApplyTableDesign(ctx, dto.ApplyTableDesignRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Mode: dto.TableDesignModeAlter,
		OriginalTable: tblName, Draft: driftDraft,
		OriginalFingerprint: driftPlan.OriginalFingerprint, TargetSnapshot: driftPlan.TargetSnapshot,
	})
	if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
		t.Fatalf("expected Oracle ErrSchemaChanged after concurrent DDL, got %v", err)
	}
}
