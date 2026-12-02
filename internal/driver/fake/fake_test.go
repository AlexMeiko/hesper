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
