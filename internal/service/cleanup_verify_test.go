package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
)

func verifyStatuses(res dto.CleanupVerifyResult) map[string]dto.CleanupVerifyTargetResult {
	out := make(map[string]dto.CleanupVerifyTargetResult, len(res.Targets))
	for _, r := range res.Targets {
		out[r.Table] = r
	}
	return out
}

// verifyFake previews a TRUNCATE of tables on the fake PostgreSQL connection to get the report's target snapshot
// and runs the check on it.
func verifyFake(t *testing.T, st *cleanupTestStack, connID string, tables []string) dto.CleanupVerifyResult {
	t.Helper()
	ctx := context.Background()
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: connID, Database: "app_db", Schema: "public", Tables: tables,
	})
	if err != nil {
		t.Fatalf("preview truncate: %v", err)
	}
	res, err := st.schemaSvc.VerifyCleanupTargets(ctx, dto.CleanupVerifyRequest{
		ConnectionID: connID, Database: "app_db", Schema: "public", Tables: tables, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyCleanupTargets: %v", err)
	}
	if len(res.Targets) != len(tables) {
		t.Fatalf("every requested target must get a result, in order: %+v", res.Targets)
	}
	for i, r := range res.Targets {
		if r.Table != tables[i] {
			t.Fatalf("result %d is for %q, want %q", i, r.Table, tables[i])
		}
	}
	return res
}

// Each table is checked by the driver, in request order, and what it found becomes the table's status. Only a
// table the driver confirmed and read gets a "rows" status. The service itself sends no statement, nothing is
// written, and once the connection breaks the rest is left unchecked without being checked.
func TestVerifyCleanupTargets_MapsEachDriverFindingInOrder(t *testing.T) {
	denied := &dto.AppError{Code: dto.ErrReadOnlyDenied, Message: "数据库拒绝写入操作", Detail: "permission denied for table locked", SQLState: "42501"}
	st := newCleanupTestStack(t, fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
		TableRowChecks: map[string]driver.TableRowCheck{
			"full":     {Finding: driver.TableHasRows},
			"empty":    {Finding: driver.TableNoRows},
			"gone":     {Finding: driver.TableMissing},
			"now_view": {Finding: driver.TableOtherKind, Kind: dto.ObjectView},
			"hidden":   {Finding: driver.TableKindUnconfirmed},
			"swapped":  {Finding: driver.TableSchemaChanged},
			"locked":   {Finding: driver.TableNoPrivilege, Err: denied},
		},
		TableRowCheckErrs: map[string]error{"broken": dto.NewAppError(dto.ErrSessionLost, "connection lost", "EOF")},
	}, withPGTypedFake)
	pgConn := savePGFakeConn(t, st, "pg-verify")
	tables := []string{"full", "empty", "gone", "now_view", "hidden", "swapped", "locked", "broken", "after"}
	got := verifyStatuses(verifyFake(t, st, pgConn.ID, tables))
	want := map[string]dto.CleanupVerifyStatus{
		"full":     dto.VerifyHasVisibleRows,
		"empty":    dto.VerifyNoVisibleRows,
		"gone":     dto.VerifyTargetMissing,
		"now_view": dto.VerifyKindChanged,
		"hidden":   dto.VerifyKindUnconfirmed,
		"swapped":  dto.VerifySchemaChanged,
		"locked":   dto.VerifyNoPrivilege,
		"broken":   dto.VerifyFailed,
		"after":    dto.VerifyNotChecked,
	}
	for name, status := range want {
		if got[name].Status != status {
			t.Fatalf("%s: status %q, want %q (%+v)", name, got[name].Status, status, got[name])
		}
	}
	if got["now_view"].ActualKind != dto.ObjectView {
		t.Fatalf("a name that now is a view must say so, got %+v", got["now_view"])
	}
	// The privilege error keeps the server's own text, not the driver's wording for writes.
	if got["locked"].RawDBError != "permission denied for table locked (SQLSTATE 42501)" {
		t.Fatalf("an unreadable table keeps the server's text, got %+v", got["locked"])
	}
	if got["broken"].ErrorCode != dto.ErrSessionLost || got["broken"].RawDBError == "" {
		t.Fatalf("a failed check keeps the database error, got %+v", got["broken"])
	}
	// The session was lost, so the table after it says the connection is gone.
	if !got["after"].Disconnected {
		t.Fatalf("a target left after a lost session must say so, got %+v", got["after"])
	}
	if checked := st.fakeOpener.CheckedTables(); !slices.Equal(checked, tables[:len(tables)-1]) {
		t.Fatalf("checked %v, want every table up to the broken one and none after it", checked)
	}
	if len(st.fakeOpener.ExecutedStatements()) != 0 || len(st.fakeOpener.QueriedStatements()) != 0 {
		t.Fatalf("the service must send nothing itself, executed %+v queried %+v",
			st.fakeOpener.ExecutedStatements(), st.fakeOpener.QueriedStatements())
	}
}

// A check whose transaction could not be ended leaves the connection unusable, so the rest is not checked.
func TestVerifyCleanupTargets_StopsWhenACheckCannotEndItsTransaction(t *testing.T) {
	unended := &driver.TableRowCheckError{
		Err:         &dto.AppError{Code: dto.ErrInternal, Message: "canceling statement due to statement timeout", SQLState: "57014"},
		RollbackErr: errors.New("ROLLBACK failed"),
	}
	st := newCleanupTestStack(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		TableRowCheckErrs: map[string]error{"t1": unended},
	}, withPGTypedFake)
	pgConn := savePGFakeConn(t, st, "pg-verify-unended")
	got := verifyStatuses(verifyFake(t, st, pgConn.ID, []string{"t1", "t2"}))
	if got["t1"].Status != dto.VerifyFailed || got["t2"].Status != dto.VerifyNotChecked {
		t.Fatalf("want t1 failed and t2 not checked, got %+v", got)
	}
	// The connection may well be up: t2 says only that the run stopped before it.
	if got["t2"].Disconnected {
		t.Fatalf("a stop that is not a lost connection must not be reported as one, got %+v", got["t2"])
	}
	if checked := st.fakeOpener.CheckedTables(); !slices.Equal(checked, []string{"t1"}) {
		t.Fatalf("checked %v, want only t1", checked)
	}
}

// A disconnect while a check waits (on a lock, say) ends that wait at once through the lease context: the check
// returns promptly, the waiting table is reported as not checked, and no later table is checked at all.
func TestVerifyCleanupTargets_DisconnectEndsAWaitingCheck(t *testing.T) {
	var st *cleanupTestStack
	waiting := make(chan struct{})
	st = newCleanupTestStack(t, fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
		OnTableRowCheck: func(ctx context.Context, table string) error {
			if table != "t2" {
				return nil
			}
			close(waiting)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errors.New("the wait was never ended")
			}
		},
	}, withPGTypedFake)
	pgConn := savePGFakeConn(t, st, "pg-verify-disconnect")
	go func() {
		<-waiting
		time.Sleep(30 * time.Millisecond)
		st.connSvc.Disconnect(pgConn.ID)
	}()
	start := time.Now()
	got := verifyStatuses(verifyFake(t, st, pgConn.ID, []string{"t1", "t2", "t3", "t4"}))
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the disconnect must end the waiting check promptly, took %v", took)
	}
	for name, status := range map[string]dto.CleanupVerifyStatus{
		"t1": dto.VerifyHasVisibleRows,
		"t2": dto.VerifyNotChecked,
		"t3": dto.VerifyNotChecked,
		"t4": dto.VerifyNotChecked,
	} {
		if got[name].Status != status {
			t.Fatalf("%s: status %q, want %q (%+v)", name, got[name].Status, status, got)
		}
		if wantGone := status == dto.VerifyNotChecked; got[name].Disconnected != wantGone {
			t.Fatalf("%s: disconnected = %v, want %v", name, got[name].Disconnected, wantGone)
		}
	}
	if checked := st.fakeOpener.CheckedTables(); !slices.Equal(checked, []string{"t1", "t2"}) {
		t.Fatalf("checked %v, want t1 and the interrupted t2 only", checked)
	}
}

// The check is pinned to the report's target: a snapshot of another connection, a connection edited after the
// cleanup, and a connection rebuilt since are refused, the first two before any connection is opened.
func TestVerifyCleanupTargets_RefusesAnotherTarget(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, withPGTypedFake)
	pgConn := savePGFakeConn(t, st, "pg-verify-pin")
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("preview truncate: %v", err)
	}
	verify := func(snap dto.OperationTargetSnapshot) error {
		_, err := st.schemaSvc.VerifyCleanupTargets(ctx, dto.CleanupVerifyRequest{
			ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1"}, TargetSnapshot: snap,
		})
		// There is no plan to preview again after a report, so a refusal never asks for that.
		var ae *dto.AppError
		if errors.As(err, &ae) && strings.Contains(ae.Message, "预览") {
			t.Errorf("a refused check must not ask to preview again: %q", ae.Message)
		}
		return err
	}

	other := prev.TargetSnapshot
	other.ConnectionID = "someone-else"
	assertAppErrorCode(t, verify(other), dto.ErrPlanInvalidated)
	assertAppErrorCode(t, verify(dto.OperationTargetSnapshot{}), dto.ErrPlanInvalidated)

	_ = saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		ID:     pgConn.ID,
		Name:   "pg-verify-pin",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "10.0.0.9", Port: 5432, Username: "postgres", DefaultDatabase: "app_db"},
	})
	assertAppErrorCode(t, verify(prev.TargetSnapshot), dto.ErrPlanInvalidated)
	if st.fakeOpener.Opened.Load() != 0 {
		t.Fatalf("a refused check must not open a connection, opened %d", st.fakeOpener.Opened.Load())
	}

	prev2, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("re-preview truncate: %v", err)
	}
	st.connSvc.Disconnect(pgConn.ID)
	assertAppErrorCode(t, verify(prev2.TargetSnapshot), dto.ErrPlanInvalidated)
	if checked := st.fakeOpener.CheckedTables(); len(checked) != 0 {
		t.Fatalf("a refused check must check nothing, checked %v", checked)
	}
}

// Caller context cancellation or deadline expiry (before dispatch, during a table check, or between two checks)
// stops verification with VerifyNotChecked and Disconnected=false, unlike an explicit connection disconnect or
// driver-confirmed ErrSessionLost which sets Disconnected=true.
func TestVerifyCleanupTargets_CallerCancelAndDeadlineDoNotClaimDisconnect(t *testing.T) {
	t.Run("canceled_before_first_table", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-verify-pre-cancel")
		prev, err := st.schemaSvc.PreviewCleanup(context.Background(), dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2"},
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		// Cancel caller context immediately after AcquireOperation succeeds (inside first OnTableRowCheck or via deadline).
		// Here we trigger caller cancel inside a custom context after dialing by using OnTableRowCheck on t1.
		cancelCtx, cancel := context.WithCancel(context.Background())
		st.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			OnTableRowCheck: func(ctx context.Context, table string) error {
				cancel()
				<-ctx.Done()
				return ctx.Err()
			},
		})
		res, err := st.schemaSvc.VerifyCleanupTargets(cancelCtx, dto.CleanupVerifyRequest{
			ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyCleanupTargets: %v", err)
		}
		got := verifyStatuses(res)
		for _, name := range []string{"t1", "t2"} {
			if got[name].Status != dto.VerifyNotChecked || got[name].Disconnected {
				t.Fatalf("%s: want not_checked with Disconnected=false on caller cancel, got %+v", name, got[name])
			}
		}
		if checked := st.fakeOpener.CheckedTables(); !slices.Equal(checked, []string{"t1"}) {
			t.Fatalf("t2 must not be dispatched after caller cancel, checked %v", checked)
		}
	})

	t.Run("deadline_expires_between_tables", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-verify-between-deadline")
		prev, err := st.schemaSvc.PreviewCleanup(context.Background(), dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2", "t3"},
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		// Trigger deadline deterministically right after t1 enters OnTableRowCheck so slow runners
		// never expire before t1 is dispatched.
		dlCtx := newTriggerableDeadlineCtx()
		st.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			OnTableRowCheck: func(checkCtx context.Context, table string) error {
				if table == "t1" {
					dlCtx.expire()
					<-checkCtx.Done()
				}
				return nil
			},
		})
		res, err := st.schemaSvc.VerifyCleanupTargets(dlCtx, dto.CleanupVerifyRequest{
			ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2", "t3"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyCleanupTargets: %v", err)
		}
		if !errors.Is(dlCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", dlCtx.Err())
		}
		got := verifyStatuses(res)
		if got["t1"].Status != dto.VerifyHasVisibleRows {
			t.Fatalf("t1 finished before deadline check of t2, got %+v", got["t1"])
		}
		for _, name := range []string{"t2", "t3"} {
			if got[name].Status != dto.VerifyNotChecked || got[name].Disconnected {
				t.Fatalf("%s: pre-dispatch deadline expiry must keep Disconnected=false, got %+v", name, got[name])
			}
		}
		if checked := st.fakeOpener.CheckedTables(); !slices.Equal(checked, []string{"t1"}) {
			t.Fatalf("only t1 may be dispatched before deadline, got %v", checked)
		}
	})

	t.Run("deadline_expires_during_table_read", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-verify-during-deadline")
		prev, err := st.schemaSvc.PreviewCleanup(context.Background(), dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2"},
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		// Trigger deadline deterministically while t1 is executing, then wait for derived checkCtx to observe it.
		dlCtx := newTriggerableDeadlineCtx()
		st.fakeOpener.SetBehavior(fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			OnTableRowCheck: func(checkCtx context.Context, table string) error {
				if table == "t1" {
					dlCtx.expire()
				}
				<-checkCtx.Done()
				return checkCtx.Err()
			},
		})
		res, err := st.schemaSvc.VerifyCleanupTargets(dlCtx, dto.CleanupVerifyRequest{
			ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyCleanupTargets: %v", err)
		}
		if !errors.Is(dlCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", dlCtx.Err())
		}
		got := verifyStatuses(res)
		for _, name := range []string{"t1", "t2"} {
			if got[name].Status != dto.VerifyNotChecked || got[name].Disconnected {
				t.Fatalf("%s: mid-read deadline expiry must keep Disconnected=false, got %+v", name, got[name])
			}
		}
		if checked := st.fakeOpener.CheckedTables(); !slices.Equal(checked, []string{"t1"}) {
			t.Fatalf("t1 must be dispatched and t2 must not be dispatched, got %v", checked)
		}
	})

	t.Run("driver_session_lost_during_caller_cancel_preserves_disconnect", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			OnTableRowCheck: func(_ context.Context, _ string) error {
				cancel()
				return errors.New("EOF")
			},
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-verify-lost-during-cancel")
		prev, err := st.schemaSvc.PreviewCleanup(context.Background(), dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2"},
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		res, err := st.schemaSvc.VerifyCleanupTargets(cancelCtx, dto.CleanupVerifyRequest{
			ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Tables: []string{"t1", "t2"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyCleanupTargets: %v", err)
		}
		got := verifyStatuses(res)
		for _, name := range []string{"t1", "t2"} {
			if got[name].Status != dto.VerifyNotChecked || !got[name].Disconnected {
				t.Fatalf("%s: driver-confirmed session loss must preserve Disconnected=true, got %+v", name, got[name])
			}
		}
	})
}

// VerifyDropTargets pins the catalog check to TargetSnapshot, returns results only for requested targets with
// their kinds, distinguishes disconnect from caller cancellation, and rejects edited/stale snapshots before dialing.
func TestVerifyDropTargets_MapsCatalogFindingsAndPinsSnapshot(t *testing.T) {
	ctx := context.Background()
	st := newCleanupTestStack(t, fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
		CatalogObjects: map[string]driver.CatalogObjectCheck{
			"t_still":  {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable},
			"v_now":    {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectView},
			"extra_db": {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable},
		},
	}, withPGTypedFake)
	pgConn := savePGFakeConn(t, st, "pg-drop-verify")
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t_still"}, {Kind: dto.ObjectTable, Name: "gone"}},
	})
	if err != nil {
		t.Fatalf("preview drop: %v", err)
	}
	res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Targets: []string{"t_still", "v_now", "gone"}, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyDropTargets: %v", err)
	}
	if len(res.Targets) != 3 ||
		res.Targets[0].Target != "t_still" || res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
		res.Targets[1].Target != "v_now" || res.Targets[1].Status != dto.DropVerifyVisible || res.Targets[1].ActualKind != dto.ObjectView ||
		res.Targets[2].Target != "gone" || res.Targets[2].Status != dto.DropVerifyNotFound {
		t.Fatalf("unexpected VerifyDropTargets results: %+v", res.Targets)
	}

	// Caller cancellation sets DropVerifyNotChecked with Disconnected=false.
	cancelCtx, cancel := context.WithCancel(ctx)
	st.fakeOpener.SetBehavior(fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
		OnCatalogCheck: func(checkCtx context.Context, _ []string) error {
			cancel()
			<-checkCtx.Done()
			return checkCtx.Err()
		},
	})
	canceledRes, err := st.schemaSvc.VerifyDropTargets(cancelCtx, dto.DropVerifyRequest{
		ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Targets: []string{"t_still"}, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyDropTargets canceled: %v", err)
	}
	if len(canceledRes.Targets) != 1 || canceledRes.Targets[0].Status != dto.DropVerifyNotChecked || canceledRes.Targets[0].Disconnected {
		t.Fatalf("caller cancel must yield not_checked with Disconnected=false, got %+v", canceledRes.Targets)
	}

	// Explicit disconnect sets DropVerifyNotChecked with Disconnected=true.
	waiting := make(chan struct{})
	st.fakeOpener.SetBehavior(fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
		OnCatalogCheck: func(checkCtx context.Context, _ []string) error {
			close(waiting)
			<-checkCtx.Done()
			return checkCtx.Err()
		},
	})
	go func() {
		<-waiting
		st.connSvc.Disconnect(pgConn.ID)
	}()
	discRes, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Targets: []string{"t_still"}, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyDropTargets disconnected: %v", err)
	}
	if len(discRes.Targets) != 1 || discRes.Targets[0].Status != dto.DropVerifyNotChecked || !discRes.Targets[0].Disconnected {
		t.Fatalf("disconnect must yield not_checked with Disconnected=true, got %+v", discRes.Targets)
	}

	// Stale snapshot (after disconnect above) is rejected with ERR_PLAN_INVALIDATED without opening a connection.
	openedBefore := st.fakeOpener.Opened.Load()
	_, err = st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Targets: []string{"t_still"}, TargetSnapshot: prev.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)
	_, err = st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Targets: []string{"t_still"}, TargetSnapshot: dto.OperationTargetSnapshot{},
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)
	if st.fakeOpener.Opened.Load() != openedBefore {
		t.Fatalf("refused VerifyDropTargets must not open a connection")
	}

	// Editing the connection config bumps ConfigVersion and invalidates the previous snapshot before dialing.
	prev2, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t_still"}},
	})
	if err != nil {
		t.Fatalf("re-preview drop: %v", err)
	}
	_ = saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		ID:     pgConn.ID,
		Name:   "pg-drop-verify",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "10.0.0.99", Port: 5432, Username: "postgres", DefaultDatabase: "app_db"},
	})
	openedBeforeEdit := st.fakeOpener.Opened.Load()
	_, err = st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
		Targets: []string{"t_still"}, TargetSnapshot: prev2.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrPlanInvalidated)
	if st.fakeOpener.Opened.Load() != openedBeforeEdit {
		t.Fatalf("config-invalidated VerifyDropTargets must not open a connection")
	}
}

// Per-target CheckCatalogObjects (MySQL / MariaDB / SQLite) preserves already-checked targets when a later
// target fails mid-batch, records the error reason on the failing target, and marks undispatched targets
// not_checked with Disconnected set only on confirmed session loss or disconnect.
func TestVerifyDropTargets_MidBatchFailurePreservesCompletedResults(t *testing.T) {
	ctx := context.Background()
	baseCatalog := map[string]driver.CatalogObjectCheck{
		"t1": {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable},
		"t2": {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectView},
		"t3": {Finding: driver.CatalogObjectNotFound},
	}
	setupConn := func(t *testing.T, name string, behavior fake.FaultBehavior) (*cleanupTestStack, dto.ConnectionDTO, dto.CleanupPreview) {
		t.Helper()
		behavior.DetectedType = dto.EngineMySQL
		behavior.CatalogObjects = baseCatalog
		st := newCleanupTestStack(t, behavior)
		conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: name, Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, Username: "root", DefaultDatabase: "app_db"},
		})
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "app_db",
			Objects: []dto.ObjectRef{
				{Kind: dto.ObjectTable, Name: "t1"},
				{Kind: dto.ObjectTable, Name: "t2"},
				{Kind: dto.ObjectTable, Name: "t3"},
			},
		})
		if err != nil {
			t.Fatalf("preview drop: %v", err)
		}
		return st, conn, prev
	}

	t.Run("second_target_db_error", func(t *testing.T) {
		st, conn, prev := setupConn(t, "drop-mid-err", fake.FaultBehavior{
			CatalogCheckTargetErrs: map[string]error{"t2": errors.New("Error 1205: lock wait timeout")},
		})
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "app_db", Targets: []string{"t1", "t2", "t3"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != 3 ||
			res.Targets[0].Target != "t1" || res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
			res.Targets[1].Target != "t2" || res.Targets[1].Status != dto.DropVerifyFailed || !strings.Contains(res.Targets[1].RawDBError, "1205") ||
			res.Targets[2].Target != "t3" || res.Targets[2].Status != dto.DropVerifyNotChecked || res.Targets[2].Disconnected {
			t.Fatalf("unexpected results on mid-batch DB error: %+v", res.Targets)
		}
		if items := st.fakeOpener.CheckedCatalogItems(); !slices.Equal(items, []string{"t1", "t2"}) {
			t.Fatalf("t3 must never be dispatched after t2 failed, got %v", items)
		}
	})

	t.Run("second_target_caller_cancel", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		st, conn, prev := setupConn(t, "drop-mid-cancel", fake.FaultBehavior{
			OnCatalogCheckTarget: func(checkCtx context.Context, name string) error {
				if name == "t2" {
					cancel()
					<-checkCtx.Done()
					return checkCtx.Err()
				}
				return nil
			},
		})
		res, err := st.schemaSvc.VerifyDropTargets(cancelCtx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "app_db", Targets: []string{"t1", "t2", "t3"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != 3 ||
			res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
			res.Targets[1].Status != dto.DropVerifyNotChecked || res.Targets[1].Disconnected ||
			res.Targets[2].Status != dto.DropVerifyNotChecked || res.Targets[2].Disconnected {
			t.Fatalf("unexpected results on mid-batch caller cancel: %+v", res.Targets)
		}
		if items := st.fakeOpener.CheckedCatalogItems(); !slices.Equal(items, []string{"t1", "t2"}) {
			t.Fatalf("t3 must never be dispatched after caller cancel, got %v", items)
		}
	})

	t.Run("second_target_driver_session_lost", func(t *testing.T) {
		st, conn, prev := setupConn(t, "drop-mid-eof", fake.FaultBehavior{
			CatalogCheckTargetErrs: map[string]error{"t2": errors.New("EOF")},
		})
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "app_db", Targets: []string{"t1", "t2", "t3"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != 3 ||
			res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
			res.Targets[1].Status != dto.DropVerifyFailed || res.Targets[1].ErrorCode != dto.ErrSessionLost ||
			res.Targets[2].Status != dto.DropVerifyNotChecked || !res.Targets[2].Disconnected {
			t.Fatalf("unexpected results on mid-batch session loss: %+v", res.Targets)
		}
		if items := st.fakeOpener.CheckedCatalogItems(); !slices.Equal(items, []string{"t1", "t2"}) {
			t.Fatalf("t3 must never be dispatched after session loss, got %v", items)
		}
	})

	t.Run("second_target_lifecycle_disconnect", func(t *testing.T) {
		waiting := make(chan struct{})
		st, conn, prev := setupConn(t, "drop-mid-disc", fake.FaultBehavior{
			OnCatalogCheckTarget: func(checkCtx context.Context, name string) error {
				if name == "t2" {
					close(waiting)
					<-checkCtx.Done()
					return checkCtx.Err()
				}
				return nil
			},
		})
		go func() {
			<-waiting
			st.connSvc.Disconnect(conn.ID)
		}()
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "app_db", Targets: []string{"t1", "t2", "t3"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != 3 ||
			res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
			res.Targets[1].Status != dto.DropVerifyNotChecked || !res.Targets[1].Disconnected ||
			res.Targets[2].Status != dto.DropVerifyNotChecked || !res.Targets[2].Disconnected {
			t.Fatalf("unexpected results on mid-batch lifecycle disconnect: %+v", res.Targets)
		}
		if items := st.fakeOpener.CheckedCatalogItems(); !slices.Equal(items, []string{"t1", "t2"}) {
			t.Fatalf("t3 must never be dispatched after disconnect, got %v", items)
		}
	})
}

// When all catalog lookups completed with explicit visible/not_found findings and only read-only transaction
// teardown (such as SQLite ROLLBACK) failed, every completed finding is preserved and the teardown error is
// reported as BatchWarning. By contrast, when a single-query catalog read (such as PG) fails with no Checked
// observations, no target may be reported as not_found.
func TestVerifyDropTargets_TeardownErrorPreservesFindingsVsBatchFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("all_checked_then_rollback_teardown_error", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EngineSQLite,
			CatalogObjects: map[string]driver.CatalogObjectCheck{
				"tbl_a": {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable},
				"tbl_b": {Finding: driver.CatalogObjectNotFound},
			},
			CatalogTeardownErr: errors.New("SQLITE_BUSY: cannot rollback read tx"),
		})
		conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "drop-teardown-warn", Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, DefaultDatabase: "main"},
		})
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "main",
			Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "tbl_a"}, {Kind: dto.ObjectTable, Name: "tbl_b"}},
		})
		if err != nil {
			t.Fatalf("preview drop: %v", err)
		}
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "main", Targets: []string{"tbl_a", "tbl_b"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != 2 ||
			res.Targets[0].Target != "tbl_a" || res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
			res.Targets[1].Target != "tbl_b" || res.Targets[1].Status != dto.DropVerifyNotFound {
			t.Fatalf("all explicit observations must be preserved across teardown error, got %+v", res.Targets)
		}
		if !strings.Contains(res.BatchWarning, "结束只读事务失败") || !strings.Contains(res.BatchWarning, "cannot rollback read tx") {
			t.Fatalf("expected BatchWarning naming rollback teardown failure, got %q", res.BatchWarning)
		}
	})

	t.Run("batch_query_failure_without_checked_never_reports_not_found", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{
			DetectedType:    dto.EnginePostgres,
			CatalogCheckErr: errors.New("ERROR: pg_class query failed"),
		}, withPGTypedFake)
		pgConn := savePGFakeConn(t, st, "pg-drop-batch-err")
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "app_db", Schema: "public",
			Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "tbl_a"}, {Kind: dto.ObjectTable, Name: "tbl_b"}},
		})
		if err != nil {
			t.Fatalf("preview drop: %v", err)
		}
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: pgConn.ID, Database: "app_db", Schema: "public", Targets: []string{"tbl_a", "tbl_b"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != 2 {
			t.Fatalf("want 2 target results, got %+v", res.Targets)
		}
		for _, r := range res.Targets {
			if r.Status == dto.DropVerifyNotFound || r.Status != dto.DropVerifyFailed || !strings.Contains(r.RawDBError, "pg_class query failed") {
				t.Fatalf("batch failure without Checked must report failed (never not_found), got %+v", r)
			}
		}
		if res.BatchWarning != "" {
			t.Fatalf("batch failure with no completed targets must not set BatchWarning, got %q", res.BatchWarning)
		}
	})
}

type countingSQLiteOpener struct {
	base   driver.Opener
	opened atomic.Int32
}

func (o *countingSQLiteOpener) Type() dto.EngineType { return dto.EngineSQLite }

func (o *countingSQLiteOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.opened.Add(1)
	return o.base.Open(ctx, cfg)
}

// SQLite private in-memory databases (:memory: and file::memory:... equivalents) exist only in their original
// session: both VerifyCleanupTargets and VerifyDropTargets must refuse cross-connection verification before
// opening any new connection rather than opening an empty memory DB and misreporting objects as missing.
func TestVerifyTargets_SQLitePrivateMemoryRefused(t *testing.T) {
	ctx := context.Background()
	for _, memPath := range []string{":memory:", "file::memory:?cache=shared"} {
		t.Run(memPath, func(t *testing.T) {
			countOp := &countingSQLiteOpener{base: sqlitedrv.NewOpener()}
			st := newCleanupTestStack(t, fake.FaultBehavior{}, func(*fake.Opener) driver.Opener { return countOp })
			conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "sqlite-mem-" + memPath,
				Driver: dto.EngineSQLite,
				Params: dto.ConnectionParams{FilePath: memPath},
			})
			// Create a real table inside an active session of this private memory DB.
			if err := st.sessMgr.WithMetaConn(ctx, conn.ID, "main", func(c driver.Conn) error {
				execConn := c.(driver.QueryExecutor)
				for _, s := range []string{
					`CREATE TABLE mem_tbl (id INTEGER PRIMARY KEY)`,
					`INSERT INTO mem_tbl VALUES (1)`,
				} {
					if _, err := execConn.Exec(ctx, driver.BoundStatement{SQL: s}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("seed memory session(%q): %v", memPath, err)
			}
			openedAfterSeed := countOp.opened.Load()
			if openedAfterSeed != 1 {
				t.Fatalf("expected 1 SQLite connection opened to seed original session, got %d", openedAfterSeed)
			}

			truncPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action: dto.CleanupActionTruncate, ConnectionID: conn.ID, Database: "main", Tables: []string{"mem_tbl"},
			})
			if err != nil {
				t.Fatalf("preview truncate: %v", err)
			}
			dropPrev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "main",
				Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "mem_tbl"}},
			})
			if err != nil {
				t.Fatalf("preview drop: %v", err)
			}

			const wantMsg = "原内存库仅存在于原会话，无法通过独立连接核实"
			if res, err := st.schemaSvc.VerifyCleanupTargets(ctx, dto.CleanupVerifyRequest{
				ConnectionID: conn.ID, Database: "main", Tables: []string{"mem_tbl"}, TargetSnapshot: truncPrev.TargetSnapshot,
			}); err == nil {
				t.Fatalf("VerifyCleanupTargets(%q) must fail, got %+v", memPath, res)
			} else {
				assertAppErrorCode(t, err, dto.ErrUnsupported)
				if !strings.Contains(err.Error(), wantMsg) {
					t.Fatalf("VerifyCleanupTargets(%q): want %q, got %v", memPath, wantMsg, err)
				}
			}
			if got := countOp.opened.Load(); got != openedAfterSeed {
				t.Fatalf("VerifyCleanupTargets(%q) must refuse BEFORE opening any connection: opened %d -> %d", memPath, openedAfterSeed, got)
			}

			if res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
				ConnectionID: conn.ID, Database: "main", Targets: []string{"mem_tbl"}, TargetSnapshot: dropPrev.TargetSnapshot,
			}); err == nil {
				t.Fatalf("VerifyDropTargets(%q) must fail, got %+v", memPath, res)
			} else {
				assertAppErrorCode(t, err, dto.ErrUnsupported)
				if !strings.Contains(err.Error(), wantMsg) {
					t.Fatalf("VerifyDropTargets(%q): want %q, got %v", memPath, wantMsg, err)
				}
			}
			if got := countOp.opened.Load(); got != openedAfterSeed {
				t.Fatalf("VerifyDropTargets(%q) must refuse BEFORE opening any connection: opened %d -> %d", memPath, openedAfterSeed, got)
			}
		})
	}
}

// triggerableDeadlineCtx is a deterministic context.Context whose Done channel closes with
// context.DeadlineExceeded only when expire() is explicitly called by a test hook.
type triggerableDeadlineCtx struct {
	done    chan struct{}
	once    sync.Once
	expired atomic.Bool
}

func newTriggerableDeadlineCtx() *triggerableDeadlineCtx {
	return &triggerableDeadlineCtx{done: make(chan struct{})}
}

func (c *triggerableDeadlineCtx) expire() {
	c.once.Do(func() {
		c.expired.Store(true)
		close(c.done)
	})
}

func (c *triggerableDeadlineCtx) Deadline() (time.Time, bool) {
	return time.Now().Add(time.Hour), true
}

func (c *triggerableDeadlineCtx) Done() <-chan struct{} {
	return c.done
}

func (c *triggerableDeadlineCtx) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *triggerableDeadlineCtx) Value(_ any) any { return nil }

func TestOracleVerifyCleanupAndDropTargets(t *testing.T) {
	ctx := context.Background()
	oraNoPriv := dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 账号缺少执行此操作的权限", "ORA-01031")
	oraOp := &mockOracleCleanupOpener{
		rowChecks: map[string]driver.TableRowCheck{
			"T_EMPTY":  {Finding: driver.TableNoRows},
			"T_FULL":   {Finding: driver.TableHasRows},
			"V_VIEW":   {Finding: driver.TableOtherKind, Kind: dto.ObjectView},
			"MV_SUM":   {Finding: driver.TableOtherKind, Kind: dto.ObjectMatView},
			"T_HIDDEN": {Finding: driver.TableKindUnconfirmed},
			"T_DENIED": {Finding: driver.TableNoPrivilege, Err: oraNoPriv},
		},
		catBatch: driver.CatalogObjectBatchResult{
			Checked: map[string]driver.CatalogObjectCheck{
				"T_KEPT":  {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable},
				"MV_KEPT": {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectMatView},
				"SEQ_OK":  {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectSequence},
				"GONE_T":  {Finding: driver.CatalogObjectNotFound},
			},
			FailedIndex: -1,
		},
	}
	st := newCleanupTestStack(t, fake.FaultBehavior{}, func(*fake.Opener) driver.Opener { return oraOp })
	rwConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-verify",
		Driver:   dto.EngineOracle,
		ReadOnly: false,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "HESPER_OWNER", DefaultDatabase: "FREEPDB1"},
		Password: "secret", UpdatePassword: true,
	})

	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Tables: []string{"T_EMPTY", "T_FULL", "V_VIEW", "MV_SUM", "T_HIDDEN", "T_DENIED"},
	})
	if err != nil {
		t.Fatalf("Oracle PreviewCleanup: %v", err)
	}

	verifyRes, err := st.schemaSvc.VerifyCleanupTargets(ctx, dto.CleanupVerifyRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Tables:         []string{"T_EMPTY", "T_FULL", "V_VIEW", "MV_SUM", "T_HIDDEN", "T_DENIED"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyCleanupTargets: %v", err)
	}
	got := verifyStatuses(verifyRes)
	if got["T_EMPTY"].Status != dto.VerifyNoVisibleRows ||
		got["T_FULL"].Status != dto.VerifyHasVisibleRows ||
		got["V_VIEW"].Status != dto.VerifyKindChanged || got["V_VIEW"].ActualKind != dto.ObjectView ||
		got["MV_SUM"].Status != dto.VerifyKindChanged || got["MV_SUM"].ActualKind != dto.ObjectMatView ||
		got["T_HIDDEN"].Status != dto.VerifyKindUnconfirmed ||
		got["T_DENIED"].Status != dto.VerifyNoPrivilege {
		t.Fatalf("unexpected Oracle VerifyCleanupTargets statuses: %+v", got)
	}

	dropRes, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Targets:        []string{"T_KEPT", "MV_KEPT", "SEQ_OK", "GONE_T"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyDropTargets: %v", err)
	}
	if len(dropRes.Targets) != 4 ||
		dropRes.Targets[0].Status != dto.DropVerifyVisible || dropRes.Targets[0].ActualKind != dto.ObjectTable ||
		dropRes.Targets[1].Status != dto.DropVerifyVisible || dropRes.Targets[1].ActualKind != dto.ObjectMatView ||
		dropRes.Targets[2].Status != dto.DropVerifyVisible || dropRes.Targets[2].ActualKind != dto.ObjectSequence ||
		dropRes.Targets[3].Status != dto.DropVerifyNotFound {
		t.Fatalf("unexpected Oracle VerifyDropTargets result: %+v", dropRes.Targets)
	}

	// ORA-01031 on CheckCatalogObjects must classify as DropVerifyNoPrivilege (never not_found).
	oraOp.catBatch = driver.CatalogObjectBatchResult{
		Checked:     map[string]driver.CatalogObjectCheck{},
		FailedIndex: 0,
		Err:         oraNoPriv,
	}
	deniedDrop, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Targets:        []string{"SECRET_OBJ"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyDropTargets(ORA-01031): %v", err)
	}
	if len(deniedDrop.Targets) != 1 || deniedDrop.Targets[0].Status != dto.DropVerifyNoPrivilege {
		t.Fatalf("ORA-01031 must map to DropVerifyNoPrivilege, got %+v", deniedDrop.Targets)
	}

	// Cross-owner CheckCatalogObjects returning visible targets plus batch-level ErrReadOnlyDenied
	// for invisible targets must preserve DropVerifyVisible and classify unconfirmed absence as
	// DropVerifyNoPrivilege (NEVER DropVerifyNotFound).
	oraOp.catBatch = driver.CatalogObjectBatchResult{
		Checked: map[string]driver.CatalogObjectCheck{
			"T_VISIBLE": {Finding: driver.CatalogObjectVisible, Kind: dto.ObjectTable},
		},
		FailedIndex: -1,
		Err:         dto.NewAppError(dto.ErrReadOnlyDenied, "跨 Schema 对象在 ALL_OBJECTS 中不可见并不代表已被删除", ""),
	}
	crossDrop, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
		ConnectionID: rwConn.ID, Database: "FREEPDB1", Schema: "SALES",
		Targets:        []string{"T_VISIBLE", "T_UNCONFIRMED"},
		TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("VerifyDropTargets(cross-owner): %v", err)
	}
	if len(crossDrop.Targets) != 2 ||
		crossDrop.Targets[0].Status != dto.DropVerifyVisible || crossDrop.Targets[0].ActualKind != dto.ObjectTable ||
		crossDrop.Targets[1].Status != dto.DropVerifyNoPrivilege || crossDrop.BatchWarning != "" {
		t.Fatalf("cross-owner verify must preserve visible and report no_privilege for unconfirmed absence, got %+v", crossDrop)
	}
}
