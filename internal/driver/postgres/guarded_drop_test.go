package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCommitTagRolledBack(t *testing.T) {
	for tag, want := range map[string]bool{"COMMIT": false, "ROLLBACK": true, "rollback": true, "": false} {
		if got := commitTagRolledBack(pgconn.NewCommandTag(tag)); got != want {
			t.Fatalf("commitTagRolledBack(%q) = %v, want %v", tag, got, want)
		}
	}
}
