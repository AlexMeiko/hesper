package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// CheckTableRows reads the table its lookup found, whatever another connection does in between: the lookup and
// the read share one read transaction. With a rollback journal the other connection cannot commit while the check
// holds its read lock; in WAL mode it commits, and the check still reads the snapshot its lookup saw. A view that
// replaced the table would return a row, so a read outside the lookup's transaction would report rows.
func TestCheckTableRowsReadsWhatItsLookupFound(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "check.db")
			setup, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatalf("open setup: %v", err)
			}
			for _, s := range []string{"PRAGMA journal_mode=" + mode, "CREATE TABLE t (id INTEGER PRIMARY KEY)"} {
				if _, err := setup.Exec(s); err != nil {
					t.Fatalf("%q: %v", s, err)
				}
			}
			_ = setup.Close()

			opened, err := NewOpener().Open(ctx, driver.ResolvedConfig{FilePath: path})
			if err != nil {
				t.Fatalf("open check connection: %v", err)
			}
			conn := opened.(*Conn)
			t.Cleanup(func() { _ = conn.Close() })

			writerDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(0)")
			if err != nil {
				t.Fatalf("open writer: %v", err)
			}
			t.Cleanup(func() { _ = writerDB.Close() })
			writer, err := writerDB.Conn(ctx)
			if err != nil {
				t.Fatalf("writer connection: %v", err)
			}
			t.Cleanup(func() { _ = writer.Close() })

			var commitErr error
			afterTableLookup = func() {
				for _, s := range []string{"BEGIN IMMEDIATE", "DROP TABLE t", "CREATE VIEW t AS SELECT 1 AS id"} {
					if _, err := writer.ExecContext(ctx, s); err != nil {
						t.Errorf("writer %q: %v", s, err)
						return
					}
				}
				if _, commitErr = writer.ExecContext(ctx, "COMMIT"); commitErr != nil {
					_, _ = writer.ExecContext(ctx, "ROLLBACK")
				}
			}
			t.Cleanup(func() { afterTableLookup = nil })

			check, err := conn.CheckTableRows(ctx, "main", "", "t")
			afterTableLookup = nil
			if err != nil {
				t.Fatalf("CheckTableRows: %v", err)
			}
			if check.Finding != driver.TableNoRows {
				t.Fatalf("the check must read the empty table its lookup found, got %+v", check)
			}
			switch mode {
			case "delete":
				if commitErr == nil || !strings.Contains(commitErr.Error(), "locked") {
					t.Fatalf("with a rollback journal the replacement must not commit during the check, got %v", commitErr)
				}
			case "wal":
				if commitErr != nil {
					t.Fatalf("in WAL mode the replacement commits beside the check, got %v", commitErr)
				}
				// A new check sees the view that took the name, and does not read it.
				again, err := conn.CheckTableRows(ctx, "main", "", "t")
				if err != nil || again.Finding != driver.TableOtherKind {
					t.Fatalf("a later check must find the view, got %+v %v", again, err)
				}
			}
		})
	}
}

// CheckTableRows and CheckCatalogObjects accept empty or case-insensitive "main", reject any other database name
// verbatim (without trimming), and qualify catalog and row queries with "main" so temporary objects cannot shadow
// or fabricate main objects.
func TestCheckTableRowsAndCatalog_MainNamespaceAndTempShadowing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ns.db")
	setup, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open setup: %v", err)
	}
	for _, s := range []string{
		`CREATE TABLE t_full (id INTEGER PRIMARY KEY)`,
		`INSERT INTO t_full VALUES (1)`,
		`CREATE TABLE t_empty (id INTEGER PRIMARY KEY)`,
		`CREATE VIEW v_main AS SELECT 1 AS id`,
		`CREATE INDEX idx_taken ON t_full (id)`,
	} {
		if _, err := setup.Exec(s); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	_ = setup.Close()

	opened, err := NewOpener().Open(ctx, driver.ResolvedConfig{FilePath: path})
	if err != nil {
		t.Fatalf("open check connection: %v", err)
	}
	conn := opened.(*Conn)
	t.Cleanup(func() { _ = conn.Close() })

	// Create shadowing temporary objects on the same SQLite connection:
	// - TEMP VIEW t_full shadows main table t_full (unqualified read or lookup would misbehave);
	// - TEMP TABLE t_empty with 1 row shadows empty main table t_empty;
	// - TEMP TABLE only_temp does not exist in main.
	for _, s := range []string{
		`CREATE TEMP VIEW t_full AS SELECT 1 AS id`,
		`CREATE TEMP TABLE t_empty (id INT)`,
		`INSERT INTO temp.t_empty VALUES (99)`,
		`CREATE TEMP TABLE only_temp (id INT)`,
		`INSERT INTO temp.only_temp VALUES (1)`,
		`CREATE INDEX temp.only_temp_idx ON only_temp (id)`,
	} {
		if _, err := conn.conn.ExecContext(ctx, s); err != nil {
			t.Fatalf("temp setup %q: %v", s, err)
		}
	}

	// Non-main database names (including whitespace variants) must be rejected verbatim before any lookup.
	for _, badDB := range []string{"aux", "temp", " main ", "aux "} {
		if _, err := conn.CheckTableRows(ctx, badDB, "", "t_full"); err == nil {
			t.Fatalf("CheckTableRows(%q) must fail", badDB)
		} else {
			var ae *dto.AppError
			if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument || ae.Detail != badDB {
				t.Fatalf("CheckTableRows(%q): want ErrInvalidArgument with verbatim detail, got %v", badDB, err)
			}
		}
		if batch := conn.CheckCatalogObjects(ctx, badDB, "", []string{"t_full"}); batch.Err == nil {
			t.Fatalf("CheckCatalogObjects(%q) must fail", badDB)
		} else {
			var ae *dto.AppError
			if !errors.As(batch.Err, &ae) || ae.Code != dto.ErrInvalidArgument || ae.Detail != badDB {
				t.Fatalf("CheckCatalogObjects(%q): want ErrInvalidArgument with verbatim detail, got %v", badDB, batch.Err)
			}
		}
	}

	// Empty, "main", and "MAIN" all resolve strictly to "main", ignoring temp shadows, and recognize main indexes.
	for _, okDB := range []string{"", "main", "MAIN"} {
		full, err := conn.CheckTableRows(ctx, okDB, "", "t_full")
		if err != nil || full.Finding != driver.TableHasRows {
			t.Fatalf("db=%q t_full: want has_rows from main, got %+v err=%v", okDB, full, err)
		}
		empty, err := conn.CheckTableRows(ctx, okDB, "", "t_empty")
		if err != nil || empty.Finding != driver.TableNoRows {
			t.Fatalf("db=%q t_empty: want no_rows from main (temp shadow must not be read), got %+v err=%v", okDB, empty, err)
		}
		missing, err := conn.CheckTableRows(ctx, okDB, "", "only_temp")
		if err != nil || missing.Finding != driver.TableMissing {
			t.Fatalf("db=%q only_temp: want missing in main, got %+v err=%v", okDB, missing, err)
		}
		idxCheck, err := conn.CheckTableRows(ctx, okDB, "", "idx_taken")
		if err != nil || idxCheck.Finding != driver.TableOtherKind || idxCheck.Kind != "" {
			t.Fatalf("db=%q idx_taken: want other_kind with empty Kind for index, got %+v err=%v", okDB, idxCheck, err)
		}
		batch := conn.CheckCatalogObjects(ctx, okDB, "", []string{"t_full", "v_main", "idx_taken", "truly_absent", "only_temp", "only_temp_idx"})
		if batch.Err != nil {
			t.Fatalf("db=%q CheckCatalogObjects: %v", okDB, batch.Err)
		}
		cat := batch.Checked
		if cat["t_full"].Finding != driver.CatalogObjectVisible || cat["t_full"].Kind != dto.ObjectTable {
			t.Fatalf("db=%q cat[t_full]: want visible table, got %+v", okDB, cat["t_full"])
		}
		if cat["v_main"].Finding != driver.CatalogObjectVisible || cat["v_main"].Kind != dto.ObjectView {
			t.Fatalf("db=%q cat[v_main]: want visible view, got %+v", okDB, cat["v_main"])
		}
		if cat["idx_taken"].Finding != driver.CatalogObjectVisible || cat["idx_taken"].Kind != "" {
			t.Fatalf("db=%q cat[idx_taken]: want visible other-kind for index, got %+v", okDB, cat["idx_taken"])
		}
		if cat["truly_absent"].Finding != driver.CatalogObjectNotFound {
			t.Fatalf("db=%q cat[truly_absent]: want not_found, got %+v", okDB, cat["truly_absent"])
		}
		if cat["only_temp"].Finding != driver.CatalogObjectNotFound {
			t.Fatalf("db=%q cat[only_temp]: want not_found in main, got %+v", okDB, cat["only_temp"])
		}
		if cat["only_temp_idx"].Finding != driver.CatalogObjectNotFound {
			t.Fatalf("db=%q cat[only_temp_idx]: want not_found in main, got %+v", okDB, cat["only_temp_idx"])
		}
	}
}
