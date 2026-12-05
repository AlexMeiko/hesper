package schemadiff_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	go_ora "github.com/sijms/go-ora/v3"
	_ "modernc.org/sqlite"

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
	"hesper/internal/sqlsplit"
	"hesper/internal/tunnel"
)

type realSchemaDiffStack struct {
	connSvc       *service.ConnectionService
	schemaDiffSvc *service.SchemaDiffService
	sessMgr       *session.Manager
	tmpDir        string
}

func newRealSchemaDiffStack(t *testing.T) *realSchemaDiffStack {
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

	sdSvc := service.NewSchemaDiffService(sessMgr)
	sdSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	sdSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realSchemaDiffStack{
		connSvc:       connSvc,
		schemaDiffSvc: sdSvc,
		sessMgr:       sessMgr,
		tmpDir:        dir,
	}
}

func saveDiffConn(t *testing.T, svc *service.ConnectionService, req dto.SaveConnectionRequest) dto.ConnectionDTO {
	t.Helper()
	p, err := svc.SaveConnection(context.Background(), req)
	if err != nil {
		t.Fatalf("SaveConnection(%s): %v", req.Name, err)
	}
	return p
}

func diffSuffix() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func requireRealDiffEndpoint(t *testing.T, label, host string, port int) {
	t.Helper()
	strict := os.Getenv("HESPER_REQUIRE_REAL_DB") == "1"
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 1500*time.Millisecond)
	if err != nil {
		if strict {
			t.Fatalf("%s at %s unreachable while HESPER_REQUIRE_REAL_DB=1: %v", label, addr, err)
		}
		t.Skipf("%s at %s unreachable (%v); start docker-compose.test.yml to run real DB schema diff tests", label, addr, err)
	}
	_ = conn.Close()
}

func copyFile(t *testing.T, srcPath, dstPath string) {
	t.Helper()
	in, err := os.Open(srcPath)
	if err != nil {
		t.Fatalf("open %s: %v", srcPath, err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dstPath)
	if err != nil {
		t.Fatalf("create %s: %v", dstPath, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy %s -> %s: %v", srcPath, dstPath, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dstPath, err)
	}
}

// =============================================================================
// Real SQLite 3.54.1 Two-DB Diff & Sync SQL Convergence Proof (ALWAYS runs!)
// Exercises:
//   - All 5 statuses: identical, only_in_source, only_in_target, modified, unsupported
//   - Read-only connections allowed on both source & target
//   - FK dependency ordering of CREATE TABLE (parent_new BEFORE child_new)
//   - SQLite 12-step safe rebuild in preview Sync SQL for modified table
//   - Commented DROP safety note for only_in_target table (NEVER auto-dropped!)
//   - Actually replaying generated Sync SQL onto a scratch copy of target.db proves
//     all non-target-only tables converge to "identical", and uncommenting the DROP
//     note converges the entire regular schema to 100% "identical"!
//
// =============================================================================
func TestRealDBSchemaDiff_SQLiteTwoDBDiffAndConvergence(t *testing.T) {
	ctx := context.Background()
	st := newRealSchemaDiffStack(t)

	srcPath := filepath.Join(st.tmpDir, "source.db")
	dstPath := filepath.Join(st.tmpDir, "target.db")

	srcDB, err := sql.Open("sqlite", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE tbl_same (
			id INTEGER PRIMARY KEY,
			code TEXT NOT NULL,
			amount REAL NOT NULL DEFAULT 0
		);
		CREATE INDEX idx_same_code ON tbl_same (code);

		CREATE TABLE parent_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE
		);
		CREATE TABLE child_new (
			id INTEGER PRIMARY KEY,
			parent_id INTEGER NOT NULL REFERENCES parent_new(id) ON DELETE CASCADE,
			label TEXT NOT NULL DEFAULT 'n/a',
			CHECK (length(label) > 0)
		);
		CREATE INDEX idx_child_parent ON child_new (parent_id);

		CREATE TABLE tbl_modified (
			id INTEGER PRIMARY KEY,
			title TEXT NOT NULL DEFAULT 'untitled',
			price REAL NOT NULL DEFAULT 0,
			parent_id INTEGER REFERENCES parent_new(id),
			CHECK (price >= 0)
		);
		CREATE UNIQUE INDEX idx_mod_title ON tbl_modified (title);

		CREATE VIRTUAL TABLE fts_docs USING fts5(title, body);
	`); err != nil {
		_ = srcDB.Close()
		t.Fatalf("seed SQLite source.db: %v", err)
	}
	_ = srcDB.Close()

	dstDB, err := sql.Open("sqlite", dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dstDB.Exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE tbl_same (
			id INTEGER PRIMARY KEY,
			code TEXT NOT NULL,
			amount REAL NOT NULL DEFAULT 0
		);
		CREATE INDEX idx_same_code ON tbl_same (code);

		CREATE TABLE tbl_modified (
			id INTEGER PRIMARY KEY,
			title TEXT,
			price INTEGER,
			legacy_note TEXT
		);
		CREATE INDEX idx_mod_legacy ON tbl_modified (legacy_note);
		INSERT INTO tbl_modified (id, title, price, legacy_note) VALUES (1, 'Widget', 42, 'old');

		CREATE TABLE tbl_target_only (
			id INTEGER PRIMARY KEY,
			archive_tag TEXT
		);
		INSERT INTO tbl_target_only (id, archive_tag) VALUES (10, 'keep-safe');
	`); err != nil {
		_ = dstDB.Close()
		t.Fatalf("seed SQLite target.db: %v", err)
	}
	_ = dstDB.Close()

	// Use ReadOnly connections to verify Schema Diff never needs write privileges!
	srcConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "sqlite-src-ro",
		Driver:   dto.EngineSQLite,
		ReadOnly: true,
		Params:   dto.ConnectionParams{FilePath: srcPath},
	})
	dstConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "sqlite-dst-ro",
		Driver:   dto.EngineSQLite,
		ReadOnly: true,
		Params:   dto.ConnectionParams{FilePath: dstPath},
	})

	res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: srcConn.ID,
		SourceDatabase:     "main",
		TargetConnectionID: dstConn.ID,
		TargetDatabase:     "main",
		Tables:             []string{"tbl_same", "parent_new", "child_new", "tbl_modified", "tbl_target_only", "fts_docs"},
	})
	if err != nil {
		t.Fatalf("SQLite CompareSchemas failed: %v", err)
	}
	if !res.SameEngine || res.SourceEngine != dto.EngineSQLite || res.TargetEngine != dto.EngineSQLite {
		t.Fatalf("unexpected engines: %+v", res)
	}
	if res.Summary.TotalTables != 6 ||
		res.Summary.Identical != 1 ||
		res.Summary.OnlyInSource != 2 ||
		res.Summary.OnlyInTarget != 1 ||
		res.Summary.Modified != 1 ||
		res.Summary.Unsupported != 1 {
		t.Fatalf("unexpected SQLite diff summary: %+v\ntables=%+v", res.Summary, res.Tables)
	}

	// Verify FK dependency ordering: parent_new MUST be created BEFORE child_new!
	pIdx := strings.Index(res.SyncSQL, `CREATE TABLE "main"."parent_new"`)
	cIdx := strings.Index(res.SyncSQL, `CREATE TABLE "main"."child_new"`)
	if pIdx < 0 || cIdx < 0 || pIdx >= cIdx {
		t.Fatalf("expected parent_new (%d) before child_new (%d) in SyncSQL:\n%s", pIdx, cIdx, res.SyncSQL)
	}

	// Verify tbl_modified requires SQLite 12-step rebuild & has column/index/FK/check diffs.
	modItem := findTable(t, res, "tbl_modified")
	if !modItem.RequiresRebuild {
		t.Fatalf("expected tbl_modified RequiresRebuild=true")
	}
	if len(modItem.ColumnDiffs) == 0 || len(modItem.IndexDiffs) == 0 || len(modItem.FKDiffs) == 0 || len(modItem.CheckDiffs) == 0 {
		t.Fatalf("expected column/index/FK/check diffs on tbl_modified, got: col=%d idx=%d fk=%d chk=%d",
			len(modItem.ColumnDiffs), len(modItem.IndexDiffs), len(modItem.FKDiffs), len(modItem.CheckDiffs))
	}

	// Verify target-only table is commented out, never silently dropped.
	targetOnlyItem := findTable(t, res, "tbl_target_only")
	if !strings.Contains(targetOnlyItem.SyncSQL, `-- DROP TABLE IF EXISTS "main"."tbl_target_only";`) {
		t.Fatalf("expected commented DROP TABLE for tbl_target_only, got:\n%s", targetOnlyItem.SyncSQL)
	}

	// CONVERGENCE PROOF: Copy target.db to scratch converged.db and replay res.SyncSQL verbatim!
	convPath := filepath.Join(st.tmpDir, "converged.db")
	copyFile(t, dstPath, convPath)

	convDB, err := sql.Open("sqlite", convPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = convDB.Close() })

	sqlConn, err := convDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stmts := sqlsplit.Split(res.SyncSQL, sqlsplit.DialectSQLite)
	if len(stmts) == 0 {
		t.Fatalf("expected executable statements in SyncSQL:\n%s", res.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, "pragma_foreign_key_check") || !strings.Contains(res.SyncSQL, "INSERT OR ROLLBACK") {
		t.Fatalf("expected standalone SQLite FK check rollback guard in SyncSQL:\n%s", res.SyncSQL)
	}
	for _, stmt := range stmts {
		text := strings.TrimSpace(stmt.Text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(text), "PRAGMA ") && strings.Contains(strings.ToLower(text), "foreign_key_check") {
			rows, qErr := sqlConn.QueryContext(ctx, text)
			if qErr != nil {
				t.Fatalf("replay %q failed: %v", text, qErr)
			}
			if rows.Next() {
				_ = rows.Close()
				t.Fatalf("unexpected foreign_key_check violation after replay")
			}
			if rErr := rows.Err(); rErr != nil {
				_ = rows.Close()
				t.Fatalf("foreign_key_check rows error: %v", rErr)
			}
			_ = rows.Close()
			continue
		}
		if _, eErr := sqlConn.ExecContext(ctx, text); eErr != nil {
			t.Fatalf("replay SQLite SyncSQL stmt failed:\nSQL: %s\nErr: %v\nFull SyncSQL:\n%s", text, eErr, res.SyncSQL)
		}
	}
	// Verify preserved row data in tbl_modified and untouched tbl_target_only!
	var title string
	var price float64
	if err := sqlConn.QueryRowContext(ctx, `SELECT title, price FROM tbl_modified WHERE id = 1`).Scan(&title, &price); err != nil {
		t.Fatalf("verify tbl_modified row survived rebuild: %v", err)
	}
	if title != "Widget" || price != 42 {
		t.Fatalf("unexpected row after rebuild: title=%q price=%v", title, price)
	}
	var archiveTag string
	if err := sqlConn.QueryRowContext(ctx, `SELECT archive_tag FROM tbl_target_only WHERE id = 10`).Scan(&archiveTag); err != nil || archiveTag != "keep-safe" {
		t.Fatalf("tbl_target_only must remain completely intact after replaying SyncSQL: tag=%q err=%v", archiveTag, err)
	}
	_ = sqlConn.Close()

	convConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-converged",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: convPath},
	})

	// Step A: Re-diff regular tables -> parent_new, child_new, tbl_modified, tbl_same MUST all be identical,
	// and tbl_target_only MUST still be only_in_target (proving NO silent auto-drop!).
	regularTables := []string{"tbl_same", "parent_new", "child_new", "tbl_modified", "tbl_target_only"}
	afterReplay, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: srcConn.ID,
		SourceDatabase:     "main",
		TargetConnectionID: convConn.ID,
		TargetDatabase:     "main",
		Tables:             regularTables,
	})
	if err != nil {
		t.Fatalf("re-diff after SyncSQL replay failed: %v", err)
	}
	if afterReplay.Summary.Identical != 4 || afterReplay.Summary.OnlyInTarget != 1 ||
		afterReplay.Summary.OnlyInSource != 0 || afterReplay.Summary.Modified != 0 {
		t.Fatalf("expected 4 identical + 1 preserved only_in_target after SyncSQL replay, got summary=%+v\ntables=%+v",
			afterReplay.Summary, afterReplay.Tables)
	}

	// Step B: Explicitly apply the commented DROP statement from tbl_target_only -> 100% identical!
	uncommentedDrop := ""
	for _, line := range strings.Split(targetOnlyItem.SyncSQL, "\n") {
		tline := strings.TrimSpace(line)
		if strings.HasPrefix(tline, "-- DROP TABLE") {
			uncommentedDrop = strings.TrimPrefix(tline, "-- ")
			break
		}
	}
	if uncommentedDrop == "" {
		t.Fatalf("could not extract commented DROP TABLE line from %q", targetOnlyItem.SyncSQL)
	}
	if _, err := convDB.ExecContext(ctx, uncommentedDrop); err != nil {
		t.Fatalf("exec uncommented drop %q: %v", uncommentedDrop, err)
	}

	finalDiff, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: srcConn.ID,
		SourceDatabase:     "main",
		TargetConnectionID: convConn.ID,
		TargetDatabase:     "main",
		Tables:             regularTables,
	})
	if err != nil {
		t.Fatalf("final convergence diff failed: %v", err)
	}
	if finalDiff.Summary.TotalTables != 4 || finalDiff.Summary.Identical != 4 ||
		finalDiff.Summary.OnlyInSource != 0 || finalDiff.Summary.OnlyInTarget != 0 ||
		finalDiff.Summary.Modified != 0 || finalDiff.SyncSQL != "" {
		t.Fatalf("expected 100%% schema convergence (4 identical, empty SyncSQL), got summary=%+v sql=%q tables=%+v",
			finalDiff.Summary, finalDiff.SyncSQL, finalDiff.Tables)
	}
}

// =============================================================================
// Real SQLite 3.54.1 Standalone FK Guard Rollback Proof (ALWAYS runs!)
// Proves that when target contains an orphan row violating a newly added FK,
// executing the generated standalone SyncSQL (even continuing blindly to COMMIT;)
// aborts on INSERT OR ROLLBACK and rolls back the entire rebuild transaction!
// =============================================================================
func TestRealDBSchemaDiff_SQLiteRebuildOrphanRowAbortsAndRollsBack(t *testing.T) {
	ctx := context.Background()
	st := newRealSchemaDiffStack(t)

	srcPath := filepath.Join(st.tmpDir, "orphan_src.db")
	dstPath := filepath.Join(st.tmpDir, "orphan_dst.db")

	srcDB, err := sql.Open("sqlite", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE parents (id INTEGER PRIMARY KEY);
		CREATE TABLE items (
			id INTEGER PRIMARY KEY,
			parent_id INTEGER NOT NULL REFERENCES parents(id)
		);
	`); err != nil {
		_ = srcDB.Close()
		t.Fatalf("seed orphan_src.db: %v", err)
	}
	_ = srcDB.Close()

	dstDB, err := sql.Open("sqlite", dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dstDB.Exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE parents (id INTEGER PRIMARY KEY);
		INSERT INTO parents (id) VALUES (1);
		CREATE TABLE items (
			id INTEGER PRIMARY KEY,
			parent_id INTEGER NOT NULL
		);
		INSERT INTO items (id, parent_id) VALUES (10, 9999);
	`); err != nil {
		_ = dstDB.Close()
		t.Fatalf("seed orphan_dst.db: %v", err)
	}
	_ = dstDB.Close()

	srcConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sq-orphan-src",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: srcPath},
	})
	dstConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sq-orphan-dst",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dstPath},
	})

	res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: srcConn.ID,
		SourceDatabase:     "main",
		TargetConnectionID: dstConn.ID,
		TargetDatabase:     "main",
	})
	if err != nil {
		t.Fatalf("CompareSchemas failed: %v", err)
	}
	modItem := findTable(t, res, "items")
	if modItem.Status != dto.SchemaDiffStatusModified || !modItem.RequiresRebuild {
		t.Fatalf("expected items modified + rebuild, got %+v", modItem)
	}
	if !strings.Contains(res.SyncSQL, `CREATE TEMP TABLE "__hesper_fk_guard_`) || strings.Contains(res.SyncSQL, `"__hesper_fk_check_guard"`) {
		t.Fatalf("expected unique randomized __hesper_fk_guard_<hex> temp guard table in SyncSQL:\n%s", res.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, "PRAGMA foreign_keys = ON;") {
		t.Fatalf("expected PRAGMA foreign_keys = ON reminder/restore in SyncSQL:\n%s", res.SyncSQL)
	}

	// Verify BOTH stopping on first error AND a naive runner blindly continuing through COMMIT;
	// while ensuring a pre-existing decoy temp table "__hesper_fk_check_guard" is never touched or dropped!
	for _, stopOnErr := range []bool{true, false} {
		label := "continue_to_commit"
		if stopOnErr {
			label = "stop_on_first_error"
		}
		t.Run(label, func(t *testing.T) {
			scratchPath := filepath.Join(st.tmpDir, "orphan_replay_"+label+".db")
			copyFile(t, dstPath, scratchPath)

			replayDB, err := sql.Open("sqlite", scratchPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = replayDB.Close() })

			sqlConn, err := replayDB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sqlConn.Close() }()

			// Enable PRAGMA foreign_keys = ON on this pinned connection before replay, and pre-create
			// decoy temp table "__hesper_fk_check_guard" to prove it is never touched or dropped!
			if _, err := sqlConn.ExecContext(ctx, `PRAGMA foreign_keys = ON; CREATE TEMP TABLE "__hesper_fk_check_guard" ("fk_violation" INTEGER); INSERT INTO "temp"."__hesper_fk_check_guard" VALUES (42);`); err != nil {
				t.Fatalf("setup pinned sqlite conn: %v", err)
			}

			guardFailed := false
			commitFailed := false
			for _, stmt := range sqlsplit.Split(res.SyncSQL, sqlsplit.DialectSQLite) {
				text := strings.TrimSpace(stmt.Text)
				if text == "" {
					continue
				}
				_, eErr := sqlConn.ExecContext(ctx, text)
				if eErr != nil {
					if strings.Contains(text, "__hesper_fk_guard_") && strings.Contains(strings.ToUpper(text), "INSERT OR ROLLBACK") {
						guardFailed = true
					}
					if strings.EqualFold(strings.TrimRight(text, "; "), "COMMIT") {
						commitFailed = true
					}
					if stopOnErr {
						break
					}
				}
			}
			if !guardFailed {
				t.Fatalf("expected INSERT OR ROLLBACK guard to fail on orphan row! SyncSQL:\n%s", res.SyncSQL)
			}
			if !stopOnErr {
				if !commitFailed {
					t.Fatalf("expected COMMIT to fail because INSERT OR ROLLBACK already rolled back the tx! SyncSQL:\n%s", res.SyncSQL)
				}
				var fkEnabled int
				if err := sqlConn.QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&fkEnabled); err != nil || fkEnabled != 1 {
					t.Fatalf("expected PRAGMA foreign_keys restored to 1 on same conn after continue_to_commit, got %d err=%v", fkEnabled, err)
				}
			}

			// Decoy temp table "__hesper_fk_check_guard" must remain intact and untouched!
			var decoyVal int
			if err := sqlConn.QueryRowContext(ctx, `SELECT fk_violation FROM "temp"."__hesper_fk_check_guard"`).Scan(&decoyVal); err != nil || decoyVal != 42 {
				t.Fatalf("pre-existing decoy temp table must remain untouched with value 42, got val=%d err=%v", decoyVal, err)
			}
			// No temporary __hesper_fk_guard_* table should remain leaked in sqlite_temp_master!
			var leakedGuards int
			if err := sqlConn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_temp_master WHERE type='table' AND name LIKE '__hesper_fk_guard_%'`).Scan(&leakedGuards); err != nil || leakedGuards != 0 {
				t.Fatalf("expected 0 leaked __hesper_fk_guard_* tables, got %d err=%v", leakedGuards, err)
			}

			// Verify original table schema (NO FK added) and orphan row (10, 9999) are 100% intact (0 orphan rows committed under new FK)!
			var fkCount int
			if err := sqlConn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_foreign_key_list('items')`).Scan(&fkCount); err != nil {
				t.Fatalf("inspect rolled-back items FKs: %v", err)
			}
			if fkCount != 0 {
				t.Fatalf("expected original items table (0 FKs) after rollback, got %d FKs", fkCount)
			}
			var parentID int
			if err := sqlConn.QueryRowContext(ctx, `SELECT parent_id FROM items WHERE id = 10`).Scan(&parentID); err != nil || parentID != 9999 {
				t.Fatalf("expected original row (10, 9999) intact after rollback, got parentID=%d err=%v", parentID, err)
			}
		})
	}
}

// =============================================================================
// Real MySQL 8.4 & MariaDB 11.4 Integration Tests (guarded by HESPER_REQUIRE_REAL_DB)
// =============================================================================
func TestRealDBSchemaDiff_MySQLAndMariaDB(t *testing.T) {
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
			requireRealDiffEndpoint(t, tc.label, "127.0.0.1", tc.port)
			ctx := context.Background()
			st := newRealSchemaDiffStack(t)

			suf := diffSuffix()
			srcDBName := "sd_src_" + suf
			dstDBName := "sd_dst_" + suf

			adminDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/sqlm_demo?multiStatements=true", tc.port))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + srcDBName + "`")
				_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dstDBName + "`")
				_ = adminDB.Close()
			})

			setupSQL := fmt.Sprintf(`
				CREATE DATABASE %s CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
				CREATE DATABASE %s CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;

				CREATE TABLE %s.t_same (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					name VARCHAR(64) NOT NULL
				) ENGINE=InnoDB;
				CREATE TABLE %s.t_same (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					name VARCHAR(64) NOT NULL
				) ENGINE=InnoDB;

				CREATE TABLE %s.t_parent_new (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					code VARCHAR(32) NOT NULL UNIQUE
				) ENGINE=InnoDB;
				CREATE TABLE %s.t_child_new (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					parent_id BIGINT NOT NULL,
					CONSTRAINT fk_child_parent FOREIGN KEY (parent_id) REFERENCES %s.t_parent_new (id) ON DELETE CASCADE
				) ENGINE=InnoDB;

				CREATE TABLE %s.t_mod (
					id BIGINT NOT NULL PRIMARY KEY,
					title VARCHAR(128) NOT NULL COMMENT 'New title',
					qty INT NOT NULL DEFAULT 1,
					CONSTRAINT chk_mod_qty CHECK (qty >= 0),
					INDEX idx_mod_title (title)
				) ENGINE=InnoDB COMMENT='Updated table';

				CREATE TABLE %s.t_mod (
					id BIGINT NOT NULL PRIMARY KEY,
					title VARCHAR(64) NULL COMMENT 'Old title',
					legacy VARCHAR(32) NULL
				) ENGINE=InnoDB COMMENT='Old table';

				CREATE TABLE %s.t_dst_only (
					id BIGINT NOT NULL PRIMARY KEY
				) ENGINE=InnoDB;
			`,
				"`"+srcDBName+"`", "`"+dstDBName+"`",
				"`"+srcDBName+"`", "`"+dstDBName+"`",
				"`"+srcDBName+"`", "`"+srcDBName+"`", "`"+srcDBName+"`",
				"`"+srcDBName+"`", "`"+dstDBName+"`", "`"+dstDBName+"`",
			)
			if _, err := adminDB.ExecContext(ctx, setupSQL); err != nil {
				t.Fatalf("%s setup databases failed: %v", tc.label, err)
			}

			// Verify read-only connection works cleanly on MySQL / MariaDB!
			roConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:     "real-ro-" + string(tc.engine),
				Driver:   tc.engine,
				ReadOnly: true,
				Params: dto.ConnectionParams{
					Host: "127.0.0.1", Port: tc.port, Username: "root", DefaultDatabase: srcDBName,
				},
				Password:       "sqlm_root_pw",
				UpdatePassword: true,
			})

			res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
				SourceConnectionID: roConn.ID,
				SourceDatabase:     srcDBName,
				TargetConnectionID: roConn.ID,
				TargetDatabase:     dstDBName,
			})
			if err != nil {
				t.Fatalf("%s CompareSchemas failed: %v", tc.label, err)
			}
			if !res.SameEngine || res.Summary.Identical != 1 || res.Summary.OnlyInSource != 2 || res.Summary.OnlyInTarget != 1 || res.Summary.Modified != 1 {
				t.Fatalf("%s unexpected summary: %+v\ntables=%+v", tc.label, res.Summary, res.Tables)
			}
			pIdx := strings.Index(res.SyncSQL, "CREATE TABLE `"+dstDBName+"`.`t_parent_new`")
			cIdx := strings.Index(res.SyncSQL, "CREATE TABLE `"+dstDBName+"`.`t_child_new`")
			if pIdx < 0 || cIdx < 0 || pIdx >= cIdx {
				t.Fatalf("%s expected FK-ordered CREATE TABLE in SyncSQL:\n%s", tc.label, res.SyncSQL)
			}
			if !strings.Contains(res.SyncSQL, "-- DROP TABLE IF EXISTS `"+dstDBName+"`.`t_dst_only`;") {
				t.Fatalf("%s expected commented DROP TABLE note:\n%s", tc.label, res.SyncSQL)
			}
		})
	}
}

// =============================================================================
// Real PostgreSQL 16 Integration Test + Cross-Engine Guard (guarded by HESPER_REQUIRE_REAL_DB)
// =============================================================================
func TestRealDBSchemaDiff_PostgreSQL16AndCrossEngine(t *testing.T) {
	requireRealDiffEndpoint(t, "PostgreSQL 16", "127.0.0.1", 15432)
	ctx := context.Background()
	st := newRealSchemaDiffStack(t)

	suf := diffSuffix()
	srcSch := "sd_src_" + suf
	dstSch := "sd_dst_" + suf

	pgConn, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pgConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, srcSch))
		_, _ = pgConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, dstSch))
		_ = pgConn.Close(context.Background())
	})

	setupStmts := []string{
		fmt.Sprintf(`CREATE SCHEMA "%s"`, srcSch),
		fmt.Sprintf(`CREATE SCHEMA "%s"`, dstSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_same (id BIGINT PRIMARY KEY, label TEXT NOT NULL)`, srcSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_same (id BIGINT PRIMARY KEY, label TEXT NOT NULL)`, dstSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_parent (id BIGINT PRIMARY KEY, code TEXT NOT NULL)`, srcSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_child (id BIGINT PRIMARY KEY, parent_id BIGINT NOT NULL REFERENCES "%s".t_parent(id) ON DELETE CASCADE)`, srcSch, srcSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_mod (id BIGINT PRIMARY KEY, mid_col TEXT, title VARCHAR(120) NOT NULL DEFAULT 'x', CONSTRAINT chk_title CHECK (length(title) > 0))`, srcSch),
		fmt.Sprintf(`CREATE INDEX idx_mod_title ON "%s".t_mod (title)`, srcSch),
		fmt.Sprintf(`COMMENT ON TABLE "%s".t_mod IS 'PG v2 comment'`, srcSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_mod (id BIGINT PRIMARY KEY, title VARCHAR(60))`, dstSch),
		fmt.Sprintf(`CREATE TABLE "%s".t_dst_only (id BIGINT PRIMARY KEY)`, dstSch),
	}
	for _, s := range setupStmts {
		if _, err := pgConn.Exec(ctx, s); err != nil {
			t.Fatalf("PG setup %q failed: %v", s, err)
		}
	}

	pgROConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "real-pg16-ro",
		Driver:   dto.EnginePostgres,
		ReadOnly: true,
		Params: dto.ConnectionParams{
			Host: "127.0.0.1", Port: 15432, Username: "postgres", DefaultDatabase: "sqlm_demo",
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       "sqlm_pg_pw",
		UpdatePassword: true,
	})

	// Empty schema must be rejected cleanly!
	_, err = st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: pgROConn.ID, SourceDatabase: "sqlm_demo", SourceSchema: "",
		TargetConnectionID: pgROConn.ID, TargetDatabase: "sqlm_demo", TargetSchema: dstSch,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument on empty PG schema, got: %v", err)
	}

	res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: pgROConn.ID, SourceDatabase: "sqlm_demo", SourceSchema: srcSch,
		TargetConnectionID: pgROConn.ID, TargetDatabase: "sqlm_demo", TargetSchema: dstSch,
	})
	if err != nil {
		t.Fatalf("PG CompareSchemas failed: %v", err)
	}
	if !res.SameEngine || res.Summary.Identical != 1 || res.Summary.OnlyInSource != 2 || res.Summary.OnlyInTarget != 1 || res.Summary.Modified != 1 {
		t.Fatalf("PG unexpected summary: %+v\ntables=%+v", res.Summary, res.Tables)
	}
	// Verify RefSchema rewritten to target schema & FK-ordered CREATE TABLE!
	pIdx := strings.Index(res.SyncSQL, fmt.Sprintf(`CREATE TABLE "%s"."t_parent"`, dstSch))
	cIdx := strings.Index(res.SyncSQL, fmt.Sprintf(`CREATE TABLE "%s"."t_child"`, dstSch))
	if pIdx < 0 || cIdx < 0 || pIdx >= cIdx {
		t.Fatalf("PG expected t_parent before t_child in SyncSQL:\n%s", res.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, fmt.Sprintf(`REFERENCES "%s"."t_parent"`, dstSch)) {
		t.Fatalf("PG expected rewritten target schema in REFERENCES:\n%s", res.SyncSQL)
	}

	// Replay generated PG SyncSQL onto dstSch and prove convergence (while preserving t_dst_only)!
	for _, stmt := range sqlsplit.Split(res.SyncSQL, sqlsplit.DialectPostgres) {
		text := strings.TrimSpace(stmt.Text)
		if text == "" {
			continue
		}
		if _, err := pgConn.Exec(ctx, text); err != nil {
			t.Fatalf("replay PG SyncSQL failed:\nSQL: %s\nErr: %v\nFull:\n%s", text, err, res.SyncSQL)
		}
	}
	afterPG, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: pgROConn.ID, SourceDatabase: "sqlm_demo", SourceSchema: srcSch,
		TargetConnectionID: pgROConn.ID, TargetDatabase: "sqlm_demo", TargetSchema: dstSch,
	})
	if err != nil {
		t.Fatalf("PG re-diff after SyncSQL replay failed: %v", err)
	}
	if afterPG.Summary.Identical != 4 || afterPG.Summary.OnlyInTarget != 1 || afterPG.Summary.OnlyInSource != 0 || afterPG.Summary.Modified != 0 {
		t.Fatalf("PG expected 4 identical + 1 preserved only_in_target after replay, got summary=%+v\ntables=%+v", afterPG.Summary, afterPG.Tables)
	}

	// Cross-engine test: real PG 16 vs real SQLite 3.54.1 -> SameEngine=false, SyncSQL=""!
	sqPath := filepath.Join(st.tmpDir, "cross_pg.db")
	sqDB, err := sql.Open("sqlite", sqPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqDB.Exec(`CREATE TABLE t_same (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`); err != nil {
		_ = sqDB.Close()
		t.Fatalf("seed cross_pg.db: %v", err)
	}
	if err := sqDB.Close(); err != nil {
		t.Fatalf("close cross_pg.db: %v", err)
	}

	sqConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "cross-sqlite",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: sqPath},
	})
	crossRes, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: pgROConn.ID, SourceDatabase: "sqlm_demo", SourceSchema: srcSch, SourceTable: "t_same",
		TargetConnectionID: sqConn.ID, TargetDatabase: "main", TargetTable: "t_same",
	})
	if err != nil {
		t.Fatalf("PG vs SQLite cross-engine diff failed: %v", err)
	}
	if crossRes.SameEngine || crossRes.SyncSQL != "" || len(crossRes.Warnings) == 0 {
		t.Fatalf("expected cross-engine SameEngine=false + empty SyncSQL + warning, got: %+v", crossRes)
	}
	if len(crossRes.Tables) != 1 || crossRes.Tables[0].Status != dto.SchemaDiffStatusModified {
		t.Fatalf("expected cross-engine t_same modified (bigint vs INTEGER), got: %+v", crossRes.Tables)
	}
	foundIDTypeDiff := false
	for _, cd := range crossRes.Tables[0].ColumnDiffs {
		if cd.Name == "id" && cd.Kind == dto.SchemaDiffChangeModified {
			for _, ch := range cd.Changes {
				if ch.Field == "dataType" && strings.EqualFold(ch.SourceValue, "bigint") && strings.EqualFold(ch.TargetValue, "INTEGER") {
					foundIDTypeDiff = true
				}
			}
		}
	}
	if !foundIDTypeDiff {
		t.Fatalf("expected id dataType diff (bigint vs INTEGER) in PG vs SQLite diff, got: %+v", crossRes.Tables[0].ColumnDiffs)
	}
}

// =============================================================================
// Real Oracle Free 23ai Integration Test (guarded by HESPER_REQUIRE_ORACLE)
// Exercises:
//  1. Two-owner read-only comparison (HESPER_OWNER vs HESPER_OWNER2 as HESPER_QA)
//  2. Scratch-table pair diff (HESPER_SD_SRC_* vs HESPER_SD_DST_*) with Sync DDL preview
//  3. Empty Oracle schema rejection (ErrInvalidArgument)
//
// =============================================================================
func TestRealDBSchemaDiff_OracleFreeTwoOwnerAndScratchPair(t *testing.T) {
	require := os.Getenv("HESPER_REQUIRE_ORACLE") == "1"
	if !require && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD (or HESPER_REQUIRE_ORACLE=1) to run real Oracle schema diff tests")
	}
	host := os.Getenv("ORACLE_HOST")
	portStr := os.Getenv("ORACLE_PORT")
	svc := os.Getenv("ORACLE_SERVICE")
	qaUser := os.Getenv("ORACLE_USER")
	qaPass := os.Getenv("ORACLE_PASSWORD")
	ownerUser := os.Getenv("ORACLE_OWNER_USER")
	ownerPass := os.Getenv("ORACLE_OWNER_PASSWORD")
	owner1 := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner1 == "" {
		owner1 = strings.ToUpper(ownerUser)
	}
	owner2 := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER2")
	if host == "" || portStr == "" || svc == "" || ownerUser == "" || ownerPass == "" || owner1 == "" {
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
	st := newRealSchemaDiffStack(t)

	// 1. Two-owner read-only schema comparison as minimal-privilege HESPER_QA (when configured).
	if qaUser != "" && qaPass != "" && owner2 != "" {
		qaConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name:     "oracle-qa-ro",
			Driver:   dto.EngineOracle,
			ReadOnly: true,
			Params: dto.ConnectionParams{
				Host: host, Port: port, Username: qaUser, DefaultDatabase: svc,
				TLS: dto.TLSConfig{Mode: "disable"},
			},
			Password:       qaPass,
			UpdatePassword: true,
		})

		// Empty schema must fail cleanly with ErrInvalidArgument.
		_, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: qaConn.ID, SourceDatabase: svc, SourceSchema: "",
			TargetConnectionID: qaConn.ID, TargetDatabase: svc, TargetSchema: owner2,
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument on empty Oracle schema, got: %v", err)
		}

		twoOwnerRes, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: qaConn.ID, SourceDatabase: svc, SourceSchema: owner1,
			TargetConnectionID: qaConn.ID, TargetDatabase: svc, TargetSchema: owner2,
			Tables: []string{"ORDERS", "KEYLESS_LOGS", "ORDER_ITEMS", "IOT_DOCS", "CROSS_ITEMS"},
		})
		if err != nil {
			t.Fatalf("Oracle two-owner CompareSchemas failed: %v", err)
		}
		if !twoOwnerRes.SameEngine || twoOwnerRes.SourceEngine != dto.EngineOracle || twoOwnerRes.TargetEngine != dto.EngineOracle {
			t.Fatalf("Oracle two-owner unexpected engines: %+v", twoOwnerRes)
		}
		if got := findTable(t, twoOwnerRes, "ORDERS").Status; got != dto.SchemaDiffStatusOnlyInSource {
			t.Fatalf("expected ORDERS only_in_source, got %s", got)
		}
		if got := findTable(t, twoOwnerRes, "KEYLESS_LOGS").Status; got != dto.SchemaDiffStatusOnlyInSource {
			t.Fatalf("expected KEYLESS_LOGS only_in_source, got %s", got)
		}
		if got := findTable(t, twoOwnerRes, "CROSS_ITEMS").Status; got != dto.SchemaDiffStatusOnlyInTarget {
			t.Fatalf("expected CROSS_ITEMS only_in_target, got %s", got)
		}
		if got := findTable(t, twoOwnerRes, "IOT_DOCS").Status; got != dto.SchemaDiffStatusUnsupported {
			t.Fatalf("expected IOT_DOCS unsupported, got %s", got)
		}
		if !strings.Contains(twoOwnerRes.SyncSQL, fmt.Sprintf(`CREATE TABLE "%s"."KEYLESS_LOGS"`, owner2)) {
			t.Fatalf("expected CREATE TABLE for KEYLESS_LOGS targeting %s, got:\n%s", owner2, twoOwnerRes.SyncSQL)
		}
		// ORDER_ITEMS is provisioned in CI on top of init_fixture.sql; assert when present without failing local init_fixture.sql runs.
		for _, tbl := range twoOwnerRes.Tables {
			if tbl.TableName == "ORDER_ITEMS" {
				if tbl.Status != dto.SchemaDiffStatusOnlyInSource {
					t.Fatalf("expected ORDER_ITEMS only_in_source, got %s", tbl.Status)
				}
				if !strings.Contains(twoOwnerRes.SyncSQL, fmt.Sprintf(`CREATE TABLE "%s"."ORDER_ITEMS"`, owner2)) {
					t.Fatalf("expected CREATE TABLE for ORDER_ITEMS targeting %s, got:\n%s", owner2, twoOwnerRes.SyncSQL)
				}
			}
		}
		if !strings.Contains(twoOwnerRes.SyncSQL, fmt.Sprintf(`-- DROP TABLE "%s"."CROSS_ITEMS";`, owner2)) {
			t.Fatalf("expected commented Oracle DROP TABLE for CROSS_ITEMS, got:\n%s", twoOwnerRes.SyncSQL)
		}
	}

	// 2. Scratch table pair comparison on HESPER_OWNER with column/index/check/comment diffs + Sync SQL preview.
	suf := strings.ToUpper(diffSuffix())
	if len(suf) > 8 {
		suf = suf[len(suf)-8:]
	}
	srcTbl := "HESPER_SD_S_" + suf
	dstTbl := "HESPER_SD_T_" + suf
	idxName := "IDX_SD_" + suf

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
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner1, srcTbl))
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner1, dstTbl))
		_ = adminDB.Close()
	})

	oraDDLs := []string{
		fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			ID NUMBER(18) NOT NULL,
			TITLE VARCHAR2(120 CHAR) DEFAULT 'INIT' NOT NULL,
			SCORE NUMBER(10),
			CONSTRAINT "PK_%s" PRIMARY KEY (ID),
			CONSTRAINT "CHK_%s_ID" CHECK (ID > 0)
		)`, owner1, srcTbl, srcTbl, suf),
		fmt.Sprintf(`CREATE INDEX "%s"."%s" ON "%s"."%s" (TITLE)`, owner1, idxName, owner1, srcTbl),
		fmt.Sprintf(`COMMENT ON TABLE "%s"."%s" IS 'Oracle diff source comment'`, owner1, srcTbl),
		fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			ID NUMBER(18) NOT NULL,
			TITLE VARCHAR2(60 CHAR),
			LEGACY_COL VARCHAR2(30 CHAR),
			CONSTRAINT "PK_%s" PRIMARY KEY (ID)
		)`, owner1, dstTbl, dstTbl),
	}
	for _, ddl := range oraDDLs {
		if _, err := adminDB.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("Oracle setup DDL %q failed: %v", ddl, err)
		}
	}

	ownerROConn := saveDiffConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-owner-ro",
		Driver:   dto.EngineOracle,
		ReadOnly: true,
		Params: dto.ConnectionParams{
			Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc,
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       ownerPass,
		UpdatePassword: true,
	})

	pairRes, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: ownerROConn.ID, SourceDatabase: svc, SourceSchema: owner1, SourceTable: srcTbl,
		TargetConnectionID: ownerROConn.ID, TargetDatabase: svc, TargetSchema: owner1, TargetTable: dstTbl,
	})
	if err != nil {
		t.Fatalf("Oracle scratch pair CompareSchemas failed: %v", err)
	}
	if len(pairRes.Tables) != 1 || pairRes.Tables[0].Status != dto.SchemaDiffStatusModified {
		t.Fatalf("Oracle scratch pair expected 1 modified table, got: %+v", pairRes.Tables)
	}
	item := pairRes.Tables[0]
	if len(item.ColumnDiffs) < 3 || len(item.IndexDiffs) != 1 || len(item.CheckDiffs) != 1 || len(item.OptionDiffs) != 1 {
		t.Fatalf("Oracle scratch pair unexpected diffs: col=%+v idx=%+v chk=%+v opt=%+v",
			item.ColumnDiffs, item.IndexDiffs, item.CheckDiffs, item.OptionDiffs)
	}
	if !strings.Contains(pairRes.SyncSQL, fmt.Sprintf(`ALTER TABLE "%s"."%s"`, owner1, dstTbl)) ||
		!strings.Contains(pairRes.SyncSQL, fmt.Sprintf(`COMMENT ON TABLE "%s"."%s"`, owner1, dstTbl)) {
		t.Fatalf("Oracle expected ALTER TABLE & COMMENT ON SyncSQL targeting %s, got:\n%s", dstTbl, pairRes.SyncSQL)
	}
}
