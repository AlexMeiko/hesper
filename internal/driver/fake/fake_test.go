package fake

import (
	"context"
	"errors"
	"testing"
	"time"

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

func TestFakeConn_TransferHooks(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{}, 1)
	opener := NewOpener(FaultBehavior{
		ExecDelay: 2 * time.Second,
		OnExecStart: func(_ int, _ driver.BoundStatement) {
			started <- struct{}{}
		},
		TxState: driver.ConnTxInTx,
		ExportSpecs: map[string]*driver.ExportTableSpec{
			"orders": {
				Database:        "app",
				Table:           "orders",
				StorageEngine:   "InnoDB",
				IsTransactional: true,
				CreateTableSQL:  "CREATE TABLE orders (id INT PRIMARY KEY);",
			},
		},
	})

	raw, err := opener.Open(ctx, driver.ResolvedConfig{Database: "app"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	c := raw.(*Conn)
	defer c.Close()

	// 1. InspectTableForExport
	spec, err := c.InspectTableForExport(ctx, "app", "", "orders")
	if err != nil || spec.Table != "orders" {
		t.Fatalf("InspectTableForExport = (%+v, %v)", spec, err)
	}

	// 2. InspectTxState
	txState, err := c.InspectTxState(ctx)
	if err != nil || txState != driver.ConnTxInTx {
		t.Fatalf("InspectTxState = (%q, %v), want in_tx", txState, err)
	}

	// 3. AbortInFlight wakes blocked ExecWithContext with i/o timeout while preserving WriteSent() == true.
	done := make(chan error, 1)
	go func() {
		_, e := c.ExecWithContext(ctx, driver.BoundStatement{SQL: "UPDATE orders SET id = 2"})
		done <- e
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatalf("ExecWithContext did not start in time")
	}
	c.AbortInFlight()

	select {
	case execErr := <-done:
		if execErr == nil {
			t.Fatalf("expected i/o timeout after AbortInFlight")
		}
		if !c.WriteSent() {
			t.Fatalf("expected WriteSent() == true after AbortInFlight")
		}
		appErr := c.ClassifyError(execErr, true)
		if appErr == nil || appErr.Code != dto.ErrSessionLost {
			t.Fatalf("expected ErrSessionLost for i/o timeout, got %+v", appErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("AbortInFlight did not unblock ExecWithContext")
	}

	if opener.AbortCount.Load() != 1 || c.AbortCount.Load() != 1 {
		t.Fatalf("AbortCount = (opener=%d, conn=%d), want (1, 1)", opener.AbortCount.Load(), c.AbortCount.Load())
	}

	// 4. Default StreamTableForExport matches requested column count and names.
	stream, err := c.StreamTableForExport(ctx, "app", "", "orders", []string{"id", "name", "email"})
	if err != nil {
		t.Fatalf("StreamTableForExport: %v", err)
	}
	defer stream.Close()
	if gotCols := stream.Columns(); len(gotCols) != 3 || gotCols[0].Name != "id" || gotCols[2].Name != "email" {
		t.Fatalf("unexpected default stream columns: %+v", gotCols)
	}
	row, ok, err := stream.Next(nil)
	if err != nil || !ok || len(row) != 3 {
		t.Fatalf("unexpected default stream row: ok=%v err=%v row=%+v", ok, err, row)
	}

	// 5. Exec() also honors ExecDelay + AbortInFlight (without canceling on caller ctx).
	started2 := make(chan struct{}, 1)
	opener2 := NewOpener(FaultBehavior{
		ExecDelay: 2 * time.Second,
		OnExecStart: func(_ int, _ driver.BoundStatement) {
			started2 <- struct{}{}
		},
	})
	raw2, err := opener2.Open(ctx, driver.ResolvedConfig{Database: "app"})
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	c2 := raw2.(*Conn)
	defer c2.Close()
	execDone := make(chan error, 1)
	go func() {
		_, e := c2.Exec(ctx, driver.BoundStatement{SQL: "UPDATE orders SET id = 3"})
		execDone <- e
	}()
	select {
	case <-started2:
	case <-time.After(time.Second):
		t.Fatalf("Exec did not start in time")
	}
	c2.AbortInFlight()
	select {
	case execErr := <-execDone:
		if execErr == nil || !c2.WriteSent() {
			t.Fatalf("expected i/o timeout with WriteSent=true on Exec after AbortInFlight, got err=%v writeSent=%v", execErr, c2.WriteSent())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("AbortInFlight did not unblock Exec")
	}

	// 6. SQLImportExecutor hooks (custom callbacks and default Exec fallback).
	var importedSQL string
	var rolledBack bool
	opener3 := NewOpener(FaultBehavior{
		OnExecImportStmt: func(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
			importedSQL = stmt.SQL
			return driver.ExecFact{AffectedRows: 7}, nil
		},
		OnRollbackImportTx: func(_ context.Context) error {
			rolledBack = true
			return nil
		},
	})
	raw3, err := opener3.Open(ctx, driver.ResolvedConfig{Database: "app"})
	if err != nil {
		t.Fatalf("Open 3: %v", err)
	}
	c3 := raw3.(*Conn)
	defer c3.Close()
	fact, err := c3.ExecImportStmt(ctx, driver.BoundStatement{SQL: "INSERT INTO t VALUES (1)"})
	if err != nil || fact.AffectedRows != 7 || importedSQL != "INSERT INTO t VALUES (1)" {
		t.Fatalf("ExecImportStmt hook: fact=%+v sql=%q err=%v", fact, importedSQL, err)
	}
	if err := c3.RollbackImportTx(ctx); err != nil || !rolledBack {
		t.Fatalf("RollbackImportTx hook: rolledBack=%v err=%v", rolledBack, err)
	}
}
