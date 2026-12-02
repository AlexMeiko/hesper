package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"hesper/internal/driver"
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
