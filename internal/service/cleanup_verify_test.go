package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"hesper/internal/driver"
	"hesper/internal/driver/fake"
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
