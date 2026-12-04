package fake

import (
	"context"
	"errors"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// Like the PostgreSQL driver, the fake refuses an empty guards list before anything else: nothing is counted,
// logged or sent, whatever faults and candidates are configured, so a service test cannot pass on a path the
// real driver never takes.
func TestExecGuardedDropRejectsEmptyGuardsBeforeAnySQL(t *testing.T) {
	ctx := context.Background()
	op := NewOpener(FaultBehavior{
		DetectedType: dto.EnginePostgres,
		DropTargets:  map[string]driver.RelationIdentity{"s": {OID: 1, Kind: dto.ObjectSequence}},
		// Faults that would fire if the call got past the empty check.
		GuardCheckErr: errors.New("pre-lock read"),
		ExecErrAtStep: map[int]error{1: errors.New("drop")},
	})
	conn, err := op.Open(ctx, driver.ResolvedConfig{})
	if err != nil {
		t.Fatalf("open fake: %v", err)
	}
	fc := conn.(*Conn)
	stmt := driver.BoundStatement{SQL: `DROP SEQUENCE "public"."s"`}
	for _, candidates := range [][]driver.RelationGuard{nil, {{Name: "s", Kind: dto.ObjectSequence, OID: 1}}} {
		res, err := fc.ExecGuardedDrop(ctx, "public", nil, candidates, stmt)
		var gdErr *driver.GuardedDropError
		if !errors.As(err, &gdErr) || gdErr.Phase != driver.GuardedDropBeforeDrop || gdErr.Err == nil || errors.Is(err, op.Behavior.GuardCheckErr) {
			t.Fatalf("candidates %+v: want the empty-guards GuardedDropBeforeDrop error, got %v", candidates, err)
		}
		if len(res.Cascaded) != 0 {
			t.Fatalf("a refused step proves nothing, got %+v", res)
		}
	}
	if fc.ExecCount.Load() != 0 || fc.QueryCount.Load() != 0 || fc.WriteSent() {
		t.Fatalf("nothing may be counted or sent: exec=%d query=%d writeSent=%v", fc.ExecCount.Load(), fc.QueryCount.Load(), fc.WriteSent())
	}
	if n := len(op.ExecutedStatements()) + len(op.QueriedStatements()) + len(op.GuardedDropCalls()); n != 0 {
		t.Fatalf("nothing may be logged, got %d entries", n)
	}
}

// Mirror PostgreSQL: a candidate lock failing with SQLSTATE 42P01 reports an identity change with Err cleared,
// while other candidate lock errors (such as 55P03 lock timeout) stay on LockFailed and preserve rollback facts.
func TestExecGuardedDropCandidateLock42P01MapsToChanged(t *testing.T) {
	ctx := context.Background()
	rbErr := errors.New("rollback err")
	guards := []driver.RelationGuard{{Name: "t", Kind: dto.ObjectTable, OID: 10}}
	candidates := []driver.RelationGuard{{Name: "s", Kind: dto.ObjectSequence, OID: 20}}
	stmt := driver.BoundStatement{SQL: `DROP TABLE "public"."t" RESTRICT`}

	t.Run("42P01_reports_changed_and_clears_err", func(t *testing.T) {
		op := NewOpener(FaultBehavior{
			DetectedType:          dto.EnginePostgres,
			GuardCandidateLockErr: &dto.AppError{Code: dto.ErrInternal, Message: `relation "s" does not exist`, SQLState: "42P01"},
			GuardRollbackErr:      rbErr,
		})
		conn, err := op.Open(ctx, driver.ResolvedConfig{})
		if err != nil {
			t.Fatalf("open fake: %v", err)
		}
		_, err = conn.(*Conn).ExecGuardedDrop(ctx, "public", guards, candidates, stmt)
		var gdErr *driver.GuardedDropError
		if !errors.As(err, &gdErr) {
			t.Fatalf("want *GuardedDropError, got %v", err)
		}
		if gdErr.Phase != driver.GuardedDropBeforeDrop || !gdErr.Candidate || gdErr.Changed != "s" ||
			gdErr.LockFailed != "" || gdErr.Err != nil || !errors.Is(gdErr.RollbackErr, rbErr) {
			t.Fatalf("unexpected 42P01 candidate error: %+v", gdErr)
		}
	})

	t.Run("55P03_stays_on_lock_failed", func(t *testing.T) {
		lockErr := &dto.AppError{Code: dto.ErrInternal, Message: "canceling statement due to lock timeout", SQLState: "55P03"}
		op := NewOpener(FaultBehavior{
			DetectedType:          dto.EnginePostgres,
			GuardCandidateLockErr: lockErr,
			GuardLockTimedOut:     true,
			GuardRollbackErr:      rbErr,
		})
		conn, err := op.Open(ctx, driver.ResolvedConfig{})
		if err != nil {
			t.Fatalf("open fake: %v", err)
		}
		_, err = conn.(*Conn).ExecGuardedDrop(ctx, "public", guards, candidates, stmt)
		var gdErr *driver.GuardedDropError
		if !errors.As(err, &gdErr) {
			t.Fatalf("want *GuardedDropError, got %v", err)
		}
		if gdErr.Phase != driver.GuardedDropBeforeDrop || !gdErr.Candidate || gdErr.Changed != "" ||
			gdErr.LockFailed != "s" || !errors.Is(gdErr.Err, lockErr) || !gdErr.LockTimedOut || !errors.Is(gdErr.RollbackErr, rbErr) {
			t.Fatalf("unexpected 55P03 candidate error: %+v", gdErr)
		}
	})
}
