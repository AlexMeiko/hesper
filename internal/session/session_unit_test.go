package session_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	"hesper/internal/dto"
	"hesper/internal/session"
	"hesper/internal/sqlsplit"
)

func newFakeSessionManager(b fake.FaultBehavior) (*session.Manager, *fake.Opener) {
	reg := driver.NewRegistry()
	opener := fake.NewOpener(b)
	reg.Register(opener)
	mgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineFake,
			Database:     db,
		}, nil
	})
	return mgr, opener
}

// Pure unit test (mock driver — NOT real MySQL acceptance):
// Verifies that when a cancel cannot be confirmed, TabSession stops reusing the connection
// and transitions to SessionLost rather than letting a queued query B run on an uncertain connection.
func TestUnconfirmedCancelMarksSessionLost(t *testing.T) {
	mgr, _ := newFakeSessionManager(fake.FaultBehavior{
		QueryDelay:      120 * time.Millisecond,
		CancelDelay:     40 * time.Millisecond,
		CancelConfirmed: false, // simulates failed/unconfirmed cancel
	})
	defer mgr.CloseAll()

	ctx := context.Background()
	ts, err := mgr.GetOrCreateTabSession(ctx, "tab-1", "c1", "db1", "")
	if err != nil {
		t.Fatalf("open tab session: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		st := sqlsplit.Split("SELECT 1", sqlsplit.DialectMySQL)[0]
		_ = ts.ExecuteStatement(ctx, "exec-A", st, func(s driver.RowStream) error {
			for {
				_, ok, err := s.Next(nil)
				if err != nil || !ok {
					return err
				}
			}
		})
	}()

	time.Sleep(20 * time.Millisecond)
	cancelResp := ts.CancelExecution(ctx, "exec-A")
	wg.Wait()

	if cancelResp.Status != "session_lost" {
		t.Fatalf("expected session_lost cancel status, got %+v", cancelResp)
	}
	if ts.State() != dto.SessionLost {
		t.Fatalf("expected tab session state SessionLost, got %s", ts.State())
	}

	// Next queued statement B must be refused with ErrSessionLost instead of silently reusing connection.
	stB := sqlsplit.Split("SELECT 2", sqlsplit.DialectMySQL)[0]
	outB := ts.ExecuteStatement(ctx, "exec-B", stB, nil)
	if outB.Error == nil || outB.Error.Code != dto.ErrSessionLost {
		t.Fatalf("expected ErrSessionLost on subsequent execution, got %+v", outB)
	}
}

// Pure unit test (mock driver — NOT real MySQL acceptance):
// Verifies autocommit write or explicit COMMIT dropping after wire write triggers ErrCommitOutcomeUnknown.
func TestDropAfterWriteReturnsCommitOutcomeUnknown(t *testing.T) {
	mgr, _ := newFakeSessionManager(fake.FaultBehavior{
		DropAfterWrite: true,
	})
	defer mgr.CloseAll()

	ctx := context.Background()
	ts, err := mgr.GetOrCreateTabSession(ctx, "tab-w", "c1", "db1", "")
	if err != nil {
		t.Fatalf("open tab session: %v", err)
	}

	stmt := sqlsplit.Split("INSERT INTO t VALUES (1)", sqlsplit.DialectMySQL)[0]
	out := ts.ExecuteStatement(ctx, "exec-w1", stmt, nil)
	if out.Error == nil || out.Error.Code != dto.ErrCommitOutcomeUnknown {
		t.Fatalf("expected ErrCommitOutcomeUnknown, got %+v", out)
	}
	if out.Error.RetrySafe {
		t.Fatal("RetrySafe must be false for CommitOutcomeUnknown")
	}
	if ts.State() != dto.SessionCommitUnknown {
		t.Fatalf("expected SessionCommitUnknown, got %s", ts.State())
	}
}

// Pure unit test (mock driver/fake — NOT real DB acceptance):
// Verifies TabSession.ExecuteStatement routes parenthesized queries, EXPLAIN ANALYZE DML,
// MariaDB ANALYZE DML, and WITH ... SELECT ... FOR UPDATE through Query (preserving result sets),
// and enforces client read-only guardrails on MySQL executable comments and mutating ANALYZE statements.
func TestExecuteStatement_QueryRoutingAndReadOnlyGuardrail(t *testing.T) {
	ctx := context.Background()

	// 1. Verify Query path (IsResultSet == true && onStream invoked)
	mgrRW, _ := newFakeSessionManager(fake.FaultBehavior{})
	defer mgrRW.CloseAll()

	tsRW, err := mgrRW.GetOrCreateTabSession(ctx, "tab-route", "c-rw", "db1", "")
	if err != nil {
		t.Fatalf("open rw tab session: %v", err)
	}

	queryCases := []struct {
		name    string
		sql     string
		dialect sqlsplit.Dialect
	}{
		{"paren_union", "(SELECT 1) UNION (SELECT 2)", sqlsplit.DialectPostgres},
		{"paren_single", "(SELECT * FROM t)", sqlsplit.DialectMySQL},
		{"explain_analyze_delete", "EXPLAIN ANALYZE DELETE FROM t WHERE id = 1", sqlsplit.DialectPostgres},
		{"explain_parens_analyze_update", "EXPLAIN (ANALYZE, BUFFERS) UPDATE t SET a = 1 WHERE id = 1", sqlsplit.DialectPostgres},
		{"mariadb_analyze_delete", "ANALYZE DELETE FROM t WHERE id = 1", sqlsplit.DialectMySQL},
		{"with_select_for_update", "WITH c AS (SELECT 1) SELECT * FROM c FOR UPDATE", sqlsplit.DialectPostgres},
		{"with_cte_delete_then_select", "WITH d AS (DELETE FROM t WHERE id = 1) SELECT 1", sqlsplit.DialectPostgres},
	}

	for _, tc := range queryCases {
		t.Run("query_"+tc.name, func(t *testing.T) {
			stmts := sqlsplit.Split(tc.sql, tc.dialect)
			if len(stmts) != 1 {
				t.Fatalf("expected 1 statement, got %d", len(stmts))
			}
			streamCalled := false
			out := tsRW.ExecuteStatement(ctx, "exec-"+tc.name, stmts[0], func(s driver.RowStream) error {
				streamCalled = true
				for {
					_, ok, err := s.Next(nil)
					if err != nil || !ok {
						return err
					}
				}
			})
			if out.Error != nil {
				t.Fatalf("unexpected error: %+v", out.Error)
			}
			if !out.IsResultSet || !streamCalled {
				t.Fatalf("expected Query path (IsResultSet=true, streamCalled=true), got IsResultSet=%v streamCalled=%v",
					out.IsResultSet, streamCalled)
			}
		})
	}

	// 1b. Verify Exec path (IsResultSet == false && !streamCalled) so AffectedRows is preserved
	execCases := []struct {
		name    string
		sql     string
		dialect sqlsplit.Dialect
	}{
		{"update_returning_ident", "UPDATE t SET returning_flag = 1 WHERE id = 1", sqlsplit.DialectPostgres},
		{"cte_returning_outer_update", "WITH d AS (DELETE FROM t WHERE id = 1 RETURNING id) UPDATE audit SET done = 1 WHERE id IN (SELECT id FROM d)", sqlsplit.DialectPostgres},
	}
	for _, tc := range execCases {
		t.Run("exec_"+tc.name, func(t *testing.T) {
			st := sqlsplit.Split(tc.sql, tc.dialect)[0]
			streamCalled := false
			out := tsRW.ExecuteStatement(ctx, "exec-"+tc.name, st, func(s driver.RowStream) error {
				streamCalled = true
				return nil
			})
			if out.Error != nil {
				t.Fatalf("unexpected error: %+v", out.Error)
			}
			if out.IsResultSet || streamCalled {
				t.Fatalf("expected Exec path (IsResultSet=false, streamCalled=false), got IsResultSet=%v streamCalled=%v",
					out.IsResultSet, streamCalled)
			}
		})
	}

	// 2. Verify client read-only guardrail blocks executable comment DROP / SET escape / EXPLAIN ANALYZE / MariaDB ANALYZE DML / malformed WITH write
	regRO := driver.NewRegistry()
	regRO.Register(fake.NewOpener(fake.FaultBehavior{}))
	mgrRO := session.NewManager(regRO, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineFake,
			Database:     db,
			ReadOnly:     true,
		}, nil
	})
	defer mgrRO.CloseAll()

	tsRO, err := mgrRO.GetOrCreateTabSession(ctx, "tab-ro", "c-ro", "db1", "")
	if err != nil {
		t.Fatalf("open ro tab session: %v", err)
	}

	blockedCases := []struct {
		name    string
		sql     string
		dialect sqlsplit.Dialect
	}{
		{"exec_comment_drop", "/*! DROP */ TABLE t", sqlsplit.DialectMySQL},
		{"exec_comment_set_rw", "/*! SET */ TRANSACTION READ WRITE", sqlsplit.DialectMySQL},
		{"explain_analyze_delete", "EXPLAIN ANALYZE DELETE FROM t WHERE id = 1", sqlsplit.DialectPostgres},
		{"mariadb_analyze_delete", "ANALYZE DELETE FROM t WHERE id = 1", sqlsplit.DialectMySQL},
		{"malformed_with_delete", "WITH unrecognized_syntax DELETE FROM t", sqlsplit.DialectPostgres},
	}

	for _, tc := range blockedCases {
		t.Run("ro_block_"+tc.name, func(t *testing.T) {
			stmts := sqlsplit.Split(tc.sql, tc.dialect)
			if len(stmts) != 1 {
				t.Fatalf("expected 1 statement, got %d", len(stmts))
			}
			out := tsRO.ExecuteStatement(ctx, "ro-"+tc.name, stmts[0], nil)
			if out.Error == nil || out.Error.Code != dto.ErrReadOnlyDenied {
				t.Fatalf("expected ErrReadOnlyDenied, got %+v", out)
			}
		})
	}

	// Read-only session MUST still allow parenthesized UNION and WITH ... SELECT ... FOR UPDATE via Query
	for _, tc := range []struct {
		name    string
		sql     string
		dialect sqlsplit.Dialect
	}{
		{"ro_paren_union", "(SELECT 1) UNION (SELECT 2)", sqlsplit.DialectPostgres},
		{"ro_with_for_update", "WITH c AS (SELECT 1) SELECT * FROM c FOR UPDATE", sqlsplit.DialectPostgres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := sqlsplit.Split(tc.sql, tc.dialect)[0]
			out := tsRO.ExecuteStatement(ctx, tc.name, st, func(s driver.RowStream) error {
				for {
					_, ok, err := s.Next(nil)
					if err != nil || !ok {
						return err
					}
				}
			})
			if out.Error != nil || !out.IsResultSet {
				t.Fatalf("expected read-only query to succeed with result set, got %+v", out)
			}
		})
	}
}

func TestTabSessionSplitErrorAndChainAndMySQLEnd(t *testing.T) {
	ctx := context.Background()

	// 1. SplitError guard + COMMIT/END/ROLLBACK AND CHAIN session state transitions.
	mgr, _ := newFakeSessionManager(fake.FaultBehavior{})
	defer mgr.CloseAll()

	ts, err := mgr.GetOrCreateTabSession(ctx, "tab-chain", "conn-chain", "demo", "")
	if err != nil {
		t.Fatalf("GetOrCreateTabSession: %v", err)
	}

	// Unclosed compound block with SplitError MUST be rejected without executing on driver!
	unclosed := sqlsplit.Split("CREATE FUNCTION f() RETURNS INT LANGUAGE SQL BEGIN ATOMIC SELECT 1;", sqlsplit.DialectPostgres)[0]
	outBlocked := ts.ExecuteStatement(ctx, "e-split-err", unclosed, nil)
	if outBlocked.Error == nil || outBlocked.Error.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument for SplitError statement, got %+v", outBlocked)
	}

	// BEGIN -> InTx -> END AND CHAIN -> stays InTx -> ROLLBACK AND CHAIN -> stays InTx -> END WORK AND NO CHAIN -> Idle!
	if out := ts.ExecuteStatement(ctx, "e-begin", sqlsplit.Split("BEGIN", sqlsplit.DialectPostgres)[0], nil); out.Error != nil || out.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected InTx after BEGIN, got %+v", out)
	}
	if out := ts.ExecuteStatement(ctx, "e-end-chain", sqlsplit.Split("END AND CHAIN", sqlsplit.DialectPostgres)[0], nil); out.Error != nil || out.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected InTx after PG END AND CHAIN, got %+v", out)
	}
	if out := ts.ExecuteStatement(ctx, "e-rb-chain", sqlsplit.Split("ROLLBACK AND CHAIN", sqlsplit.DialectPostgres)[0], nil); out.Error != nil || out.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected InTx after PG ROLLBACK AND CHAIN, got %+v", out)
	}
	if out := ts.ExecuteStatement(ctx, "e-end-no-chain", sqlsplit.Split("END WORK AND NO CHAIN", sqlsplit.DialectPostgres)[0], nil); out.Error != nil || out.SessionState != dto.SessionAliveIdle {
		t.Fatalf("expected Idle after PG END WORK AND NO CHAIN, got %+v", out)
	}

	// 2. MySQL standalone END is KindOther (NOT KindCommit): wire drop after write MUST NOT report SessionCommitUnknown!
	dropMgr, _ := newFakeSessionManager(fake.FaultBehavior{DropAfterWrite: true})
	defer dropMgr.CloseAll()

	tsMy, err := dropMgr.GetOrCreateTabSession(ctx, "tab-my-end", "conn-my", "demo", "")
	if err != nil {
		t.Fatalf("GetOrCreateTabSession mysql: %v", err)
	}

	myEnd := sqlsplit.Split("END", sqlsplit.DialectMySQL)[0]
	outMyEnd := tsMy.ExecuteStatement(ctx, "e-my-end", myEnd, nil)
	if outMyEnd.Error == nil || outMyEnd.Error.Code == dto.ErrCommitOutcomeUnknown || outMyEnd.SessionState == dto.SessionCommitUnknown {
		t.Fatalf("MySQL standalone END must NOT enter commit-unknown tracking, got %+v", outMyEnd)
	}
}

func TestParsePGEffectiveSearchPath_PreservesBoundaries(t *testing.T) {
	sig := `schemas=["pg_temp_3","pg_catalog","common","a, b|raw=1:x","q\"s"]|raw=32:common, "a, b|raw=1:x", "q""s"`
	got := session.ParsePGEffectiveSearchPath(sig)
	want := []string{"pg_temp_3", "pg_catalog", "common", "a, b|raw=1:x", `q"s`}
	if !slices.Equal(got, want) {
		t.Fatalf("ParsePGEffectiveSearchPath got=%#v want=%#v", got, want)
	}
	if got := session.ParsePGEffectiveSearchPath(""); got != nil {
		t.Fatalf("expected nil for empty signature, got %#v", got)
	}
	if got := session.ParsePGEffectiveSearchPath("schemas=not-json|raw=0:"); got != nil {
		t.Fatalf("expected nil for malformed signature, got %#v", got)
	}
}

type mockProtoTrackerState struct {
	mu       sync.Mutex
	trusted  bool
	known    bool
	protoDB  string
	liveDB   string
	seq      uint64
	bumpSeq  bool
	execs    int
	lastExec string
}

type mockProtoTrackerOpener struct {
	state *mockProtoTrackerState
}

func (o *mockProtoTrackerOpener) Type() dto.EngineType { return dto.EngineMySQL }

func (o *mockProtoTrackerOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.state.mu.Lock()
	o.state.liveDB = cfg.Database
	if o.state.trusted && o.state.known {
		o.state.protoDB = cfg.Database
		if o.state.bumpSeq {
			o.state.seq++
		}
	}
	o.state.mu.Unlock()
	return &mockProtoTrackerConn{state: o.state}, nil
}

type mockProtoTrackerConn struct {
	state *mockProtoTrackerState
}

func (c *mockProtoTrackerConn) Ping(context.Context) error { return nil }
func (c *mockProtoTrackerConn) Close() error               { return nil }
func (c *mockProtoTrackerConn) ServerFact(context.Context) (driver.ServerFact, error) {
	c.state.mu.Lock()
	db := c.state.liveDB
	c.state.mu.Unlock()
	return driver.ServerFact{
		DetectedType:  dto.EngineMySQL,
		ServerVersion: "8.4.0-mock",
		CurrentDB:     db,
		ServerConnID:  "1",
	}, nil
}
func (c *mockProtoTrackerConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{HasDatabases: true, SwitchDBReconnects: false}
}
func (c *mockProtoTrackerConn) Dialect() dto.EngineType        { return dto.EngineMySQL }
func (c *mockProtoTrackerConn) WriteSent() bool                { return false }
func (c *mockProtoTrackerConn) WriteSentWithoutResponse() bool { return false }
func (c *mockProtoTrackerConn) ResetWireTracker()              {}
func (c *mockProtoTrackerConn) ClassifyError(err error, _ bool) *dto.AppError {
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mockProtoTrackerConn) SwitchDatabase(_ context.Context, db string) error {
	c.state.mu.Lock()
	c.state.liveDB = db
	if c.state.trusted && c.state.known {
		c.state.protoDB = db
		if c.state.bumpSeq {
			c.state.seq++
		}
	}
	c.state.mu.Unlock()
	return nil
}
func (c *mockProtoTrackerConn) CurrentDatabaseLive(context.Context) (string, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	return c.state.liveDB, nil
}
func (c *mockProtoTrackerConn) ProtocolDatabaseState() driver.ProtocolDatabaseState {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	return driver.ProtocolDatabaseState{
		Database: c.state.protoDB,
		Known:    c.state.known,
		Trusted:  c.state.trusted,
		Seq:      c.state.seq,
	}
}
func (c *mockProtoTrackerConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.state.mu.Lock()
	c.state.execs++
	c.state.lastExec = c.state.liveDB + ":" + stmt.SQL
	c.state.mu.Unlock()
	return &mockProtoRowStream{}, nil
}
func (c *mockProtoTrackerConn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.state.mu.Lock()
	c.state.execs++
	c.state.lastExec = c.state.liveDB + ":" + stmt.SQL
	c.state.mu.Unlock()
	return driver.ExecFact{AffectedRows: 1}, nil
}

type mockProtoRowStream struct{ done bool }

func (r *mockProtoRowStream) Columns() []dto.ColumnMeta {
	return []dto.ColumnMeta{{Name: "ok", Kind: dto.KindInt}}
}
func (r *mockProtoRowStream) Next(driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if r.done {
		return nil, false, nil
	}
	r.done = true
	return []dto.CellValue{{Kind: dto.KindInt, Text: "1"}}, true, nil
}
func (r *mockProtoRowStream) Close() error { return nil }

// Session contract test for v17 P1:
// When a driver implementing ProtocolDatabaseTracker reports tracking unavailable
// (Trusted=false / Known=false) even though one-shot ServerFact and CurrentDatabaseLive
// can still read the current DB name, all three entry points (Open, SwitchDatabase, Reconnect)
// MUST keep CurrentDBKnown=false and reject AcquireBatch / ExecuteStatement with zero dispatches.
// Once tracking genuinely becomes available, SwitchDatabase and Reconnect recover execution
// and the very first normal query runs in the target DB.
func TestV17_UntrustedProtocolTrackerBlocksOpenSwitchReconnectAndRecovers(t *testing.T) {
	ctx := context.Background()
	st := &mockProtoTrackerState{trusted: false, known: false, bumpSeq: true}
	reg := driver.NewRegistry()
	reg.Register(&mockProtoTrackerOpener{state: st})
	mgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineMySQL,
			Database:     db,
		}, nil
	})
	defer mgr.CloseAll()

	stmtSel := sqlsplit.Split("SELECT 1", sqlsplit.DialectMySQL)[0]
	assertBlocked := func(label string, ts *session.TabSession, expectedDB string) {
		t.Helper()
		info := ts.Info()
		if info.CurrentDBKnown || info.CurrentDB != "" {
			t.Fatalf("%s: expected CurrentDBKnown=false and CurrentDB='', got db=%q known=%v", label, info.CurrentDB, info.CurrentDBKnown)
		}
		if rel, _, berr := ts.AcquireBatch(expectedDB, "", info.ContextVersion); berr == nil || berr.Code != dto.ErrPlanInvalidated {
			if rel != nil {
				rel()
			}
			t.Fatalf("%s: AcquireBatch(expectedDB=%q) must fail with ErrPlanInvalidated, got err=%+v", label, expectedDB, berr)
		}
		if rel, _, berr := ts.AcquireBatch("", "", info.ContextVersion); berr == nil || berr.Code != dto.ErrPlanInvalidated {
			if rel != nil {
				rel()
			}
			t.Fatalf("%s: AcquireBatch(expectedDB='') must fail with ErrPlanInvalidated, got err=%+v", label, berr)
		}
		out := ts.ExecuteStatement(ctx, "exec-"+label, stmtSel, nil)
		if out.Error == nil || out.Error.Code != dto.ErrPlanInvalidated {
			t.Fatalf("%s: direct ExecuteStatement must fail with ErrPlanInvalidated, got %+v", label, out)
		}
	}

	// 1. Open entry point with tracking unavailable (Trusted=false, Known=false).
	ts, err := mgr.GetOrCreateTabSession(ctx, "tab-proto", "c1", "alpha", "")
	if err != nil {
		t.Fatalf("GetOrCreateTabSession: %v", err)
	}
	assertBlocked("open_untrusted", ts, "alpha")

	// 2. Toolbar SwitchDatabase entry point with tracking still unavailable.
	if err := ts.SwitchDatabase(ctx, "beta"); err == nil {
		t.Fatalf("SwitchDatabase(beta) must fail when protocol tracking is unavailable")
	}
	assertBlocked("switch_untrusted", ts, "beta")

	// 3. Reconnect entry point with tracking still unavailable.
	if err := ts.Reconnect(ctx, "beta", ""); err != nil {
		t.Fatalf("Reconnect(beta): %v", err)
	}
	assertBlocked("reconnect_untrusted", ts, "beta")

	// 4. Half-available states (Trusted=true, Known=false and Trusted=false, Known=true) MUST also block!
	st.mu.Lock()
	st.trusted, st.known, st.protoDB = true, false, "beta"
	st.mu.Unlock()
	if err := ts.SwitchDatabase(ctx, "beta"); err == nil {
		t.Fatalf("SwitchDatabase must fail when Known=false")
	}
	assertBlocked("known_false", ts, "beta")

	st.mu.Lock()
	st.trusted, st.known, st.protoDB = false, true, "beta"
	st.mu.Unlock()
	if err := ts.Reconnect(ctx, "beta", ""); err != nil {
		t.Fatalf("Reconnect(beta) trusted=false: %v", err)
	}
	assertBlocked("trusted_false", ts, "beta")

	st.mu.Lock()
	dispatchedWhileUntrusted := st.execs
	st.mu.Unlock()
	if dispatchedWhileUntrusted != 0 {
		t.Fatalf("expected 0 statements dispatched while tracking unavailable, got %d", dispatchedWhileUntrusted)
	}

	// 5. Tracking becomes available -> toolbar SwitchDatabase recovers -> first query succeeds on target DB "beta"!
	st.mu.Lock()
	st.trusted, st.known, st.bumpSeq = true, true, true
	st.mu.Unlock()
	if err := ts.SwitchDatabase(ctx, "beta"); err != nil {
		t.Fatalf("SwitchDatabase recovery failed: %v", err)
	}
	infoRec := ts.Info()
	if !infoRec.CurrentDBKnown || infoRec.CurrentDB != "beta" {
		t.Fatalf("expected recovered CurrentDB=beta known=true, got %+v", infoRec)
	}
	rel, _, berr := ts.AcquireBatch("beta", "", infoRec.ContextVersion)
	if berr != nil {
		t.Fatalf("AcquireBatch after SwitchDatabase recovery failed: %+v", berr)
	}
	out1 := ts.ExecuteStatement(ctx, "exec-rec-1", stmtSel, func(s driver.RowStream) error {
		for {
			_, ok, err := s.Next(nil)
			if err != nil || !ok {
				return err
			}
		}
	})
	rel()
	if out1.Error != nil {
		t.Fatalf("first query after SwitchDatabase recovery failed: %+v", out1)
	}
	st.mu.Lock()
	if st.execs != 1 || st.lastExec != "beta:SELECT 1" {
		t.Fatalf("expected 1 dispatch on beta, got execs=%d lastExec=%q", st.execs, st.lastExec)
	}
	// 6. Out-of-band trust drop -> AcquireBatch refuses AND same-DB SwitchDatabase does NOT short-circuit!
	st.trusted = false
	st.mu.Unlock()
	if rel2, _, berr2 := ts.AcquireBatch("beta", "", infoRec.ContextVersion); berr2 == nil || berr2.Code != dto.ErrPlanInvalidated {
		if rel2 != nil {
			rel2()
		}
		t.Fatalf("AcquireBatch must block after out-of-band trust drop, got %+v", berr2)
	}
	if err := ts.SwitchDatabase(ctx, "beta"); err == nil {
		t.Fatalf("same-DB SwitchDatabase must NOT short-circuit while protocol tracking is untrusted")
	}

	// 7. Recovery via Reconnect (even without seq bump, verified via LiveDatabaseInspector + ProtocolDatabaseTracker).
	st.mu.Lock()
	st.trusted, st.known, st.bumpSeq = true, true, false
	st.mu.Unlock()
	if err := ts.Reconnect(ctx, "gamma", ""); err != nil {
		t.Fatalf("Reconnect(gamma) recovery failed: %v", err)
	}
	infoGamma := ts.Info()
	if !infoGamma.CurrentDBKnown || infoGamma.CurrentDB != "gamma" {
		t.Fatalf("expected recovered CurrentDB=gamma known=true, got %+v", infoGamma)
	}
	rel3, _, berr3 := ts.AcquireBatch("gamma", "", infoGamma.ContextVersion)
	if berr3 != nil {
		t.Fatalf("AcquireBatch after Reconnect recovery failed: %+v", berr3)
	}
	out2 := ts.ExecuteStatement(ctx, "exec-rec-2", stmtSel, func(s driver.RowStream) error {
		for {
			_, ok, err := s.Next(nil)
			if err != nil || !ok {
				return err
			}
		}
	})
	rel3()
	if out2.Error != nil {
		t.Fatalf("first query after Reconnect recovery failed: %+v", out2)
	}
	st.mu.Lock()
	if st.execs != 2 || st.lastExec != "gamma:SELECT 1" {
		t.Fatalf("expected 2nd dispatch on gamma, got execs=%d lastExec=%q", st.execs, st.lastExec)
	}
	st.mu.Unlock()
}

type mockMismatchState struct {
	mu       sync.Mutex
	serverDB string
	liveDB   string
	protoDB  string
	trusted  bool
	known    bool
	seq      uint64
	execs    int
}

type mockMismatchOpener struct {
	state *mockMismatchState
}

func (o *mockMismatchOpener) Type() dto.EngineType { return dto.EngineMySQL }
func (o *mockMismatchOpener) Open(_ context.Context, _ driver.ResolvedConfig) (driver.Conn, error) {
	return &mockMismatchConn{state: o.state}, nil
}

type mockMismatchConn struct {
	state *mockMismatchState
}

func (c *mockMismatchConn) Ping(context.Context) error { return nil }
func (c *mockMismatchConn) Close() error               { return nil }
func (c *mockMismatchConn) ServerFact(context.Context) (driver.ServerFact, error) {
	c.state.mu.Lock()
	db := c.state.serverDB
	c.state.mu.Unlock()
	return driver.ServerFact{
		DetectedType:  dto.EngineMySQL,
		ServerVersion: "8.4.0-mock",
		CurrentDB:     db,
		ServerConnID:  "1",
	}, nil
}
func (c *mockMismatchConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{HasDatabases: true, SwitchDBReconnects: false}
}
func (c *mockMismatchConn) Dialect() dto.EngineType        { return dto.EngineMySQL }
func (c *mockMismatchConn) WriteSent() bool                { return false }
func (c *mockMismatchConn) WriteSentWithoutResponse() bool { return false }
func (c *mockMismatchConn) ResetWireTracker()              {}
func (c *mockMismatchConn) ClassifyError(err error, _ bool) *dto.AppError {
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mockMismatchConn) SwitchDatabase(_ context.Context, _ string) error {
	// Keep seq unchanged so TabSession exercises the CurrentDatabaseLive + ProtocolDatabaseTracker cross-check.
	return nil
}
func (c *mockMismatchConn) CurrentDatabaseLive(context.Context) (string, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	return c.state.liveDB, nil
}
func (c *mockMismatchConn) ProtocolDatabaseState() driver.ProtocolDatabaseState {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	return driver.ProtocolDatabaseState{
		Database: c.state.protoDB,
		Known:    c.state.known,
		Trusted:  c.state.trusted,
		Seq:      c.state.seq,
	}
}
func (c *mockMismatchConn) Query(_ context.Context, _ driver.BoundStatement) (driver.RowStream, error) {
	c.state.mu.Lock()
	c.state.execs++
	c.state.mu.Unlock()
	return &mockProtoRowStream{}, nil
}
func (c *mockMismatchConn) Exec(_ context.Context, _ driver.BoundStatement) (driver.ExecFact, error) {
	c.state.mu.Lock()
	c.state.execs++
	c.state.mu.Unlock()
	return driver.ExecFact{AffectedRows: 1}, nil
}

// Session contract test for v18 P2 (empty physical DB vs protocol DB contradiction):
// Verifies Open, Reconnect, and SwitchDatabase live-fallback treat an observed empty physical DB ""
// as a real observation (not "absent"), rejecting any contradiction ("" vs "beta", "alpha" vs "",
// "alpha" vs "beta") as CurrentDBKnown=false with 0 dispatches, while accepting "" vs "" and "beta" vs "beta".
func TestV18_ProtocolDatabaseMismatchMatrix(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		physDB    string
		protoDB   string
		wantKnown bool
		wantDB    string
	}{
		{name: "both_empty", physDB: "", protoDB: "", wantKnown: true, wantDB: ""},
		{name: "both_same", physDB: "beta", protoDB: "beta", wantKnown: true, wantDB: "beta"},
		{name: "phys_empty_proto_beta", physDB: "", protoDB: "beta", wantKnown: false, wantDB: ""},
		{name: "phys_alpha_proto_empty", physDB: "alpha", protoDB: "", wantKnown: false, wantDB: ""},
		{name: "both_nonempty_different", physDB: "alpha", protoDB: "beta", wantKnown: false, wantDB: ""},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			st := &mockMismatchState{
				serverDB: tc.physDB,
				liveDB:   tc.physDB,
				protoDB:  tc.protoDB,
				trusted:  true,
				known:    true,
			}
			reg := driver.NewRegistry()
			reg.Register(&mockMismatchOpener{state: st})
			mgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
				return driver.ResolvedConfig{
					ConnectionID: connID,
					Engine:       dto.EngineMySQL,
					Database:     db,
				}, nil
			})
			defer mgr.CloseAll()

			// 1. Open entry point
			ts, err := mgr.GetOrCreateTabSession(ctx, "tab-mm-"+tc.name, "c1", "alpha", "")
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			infoOpen := ts.Info()
			if infoOpen.CurrentDBKnown != tc.wantKnown || infoOpen.CurrentDB != tc.wantDB {
				t.Fatalf("open: got db=%q known=%v, want db=%q known=%v", infoOpen.CurrentDB, infoOpen.CurrentDBKnown, tc.wantDB, tc.wantKnown)
			}
			if !tc.wantKnown {
				if rel, _, berr := ts.AcquireBatch(tc.protoDB, "", infoOpen.ContextVersion); berr == nil || berr.Code != dto.ErrPlanInvalidated {
					if rel != nil {
						rel()
					}
					t.Fatalf("open mismatch must reject AcquireBatch, got %+v", berr)
				}
			}

			// 2. Reconnect entry point
			if err := ts.Reconnect(ctx, "alpha", ""); err != nil {
				t.Fatalf("reconnect: %v", err)
			}
			infoRec := ts.Info()
			if infoRec.CurrentDBKnown != tc.wantKnown || infoRec.CurrentDB != tc.wantDB {
				t.Fatalf("reconnect: got db=%q known=%v, want db=%q known=%v", infoRec.CurrentDB, infoRec.CurrentDBKnown, tc.wantDB, tc.wantKnown)
			}

			// 3. SwitchDatabase live-fallback entry point (targetDB differs from currentDB so short-circuit is bypassed)
			switchTarget := "switch_target"
			if tc.wantDB == switchTarget {
				switchTarget = "other_target"
			}
			swErr := ts.SwitchDatabase(ctx, switchTarget)
			infoSw := ts.Info()
			if tc.wantKnown {
				if swErr != nil || !infoSw.CurrentDBKnown || infoSw.CurrentDB != tc.wantDB {
					t.Fatalf("switch concordant case failed: err=%v info=%+v (want db=%q)", swErr, infoSw, tc.wantDB)
				}
			} else {
				if swErr == nil || infoSw.CurrentDBKnown || infoSw.CurrentDB != "" {
					t.Fatalf("switch contradictory case must fail closed: err=%v info=%+v", swErr, infoSw)
				}
			}
			st.mu.Lock()
			execs := st.execs
			st.mu.Unlock()
			if execs != 0 {
				t.Fatalf("expected 0 query dispatches in mismatch check, got %d", execs)
			}
		})
	}
}

// --- v19 P1 TabSession contract test for control-connection identity & live DB sync ---

type mockCtrlVerifyScenario struct {
	mu           sync.Mutex
	protoDB      string
	known        bool
	trusted      bool
	seq          uint64
	needsVerify  bool
	verifyOK     bool
	verifyLiveDB string
	verifyCalled int
	execCount    int
}

type mockCtrlVerifyOpener struct {
	scen *mockCtrlVerifyScenario
}

func (o *mockCtrlVerifyOpener) Type() dto.EngineType { return dto.EngineMySQL }
func (o *mockCtrlVerifyOpener) Open(_ context.Context, _ driver.ResolvedConfig) (driver.Conn, error) {
	return &mockCtrlVerifyConn{scen: o.scen}, nil
}

type mockCtrlVerifyConn struct {
	scen *mockCtrlVerifyScenario
}

func (c *mockCtrlVerifyConn) Close() error                 { return nil }
func (c *mockCtrlVerifyConn) Ping(_ context.Context) error { return nil }
func (c *mockCtrlVerifyConn) Dialect() dto.EngineType      { return dto.EngineMySQL }
func (c *mockCtrlVerifyConn) Capabilities(_ string) dto.Capabilities {
	return dto.Capabilities{HasDatabases: true}
}
func (c *mockCtrlVerifyConn) WriteSent() bool                { return true }
func (c *mockCtrlVerifyConn) WriteSentWithoutResponse() bool { return false }
func (c *mockCtrlVerifyConn) ResetWireTracker()              {}
func (c *mockCtrlVerifyConn) ClassifyError(err error, _ bool) *dto.AppError {
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mockCtrlVerifyConn) ServerFact(_ context.Context) (driver.ServerFact, error) {
	c.scen.mu.Lock()
	db := c.scen.protoDB
	c.scen.mu.Unlock()
	return driver.ServerFact{DetectedType: dto.EngineMySQL, ServerVersion: "8.4.13", CurrentDB: db, ServerConnID: "42"}, nil
}
func (c *mockCtrlVerifyConn) ProtocolDatabaseState() driver.ProtocolDatabaseState {
	c.scen.mu.Lock()
	defer c.scen.mu.Unlock()
	return driver.ProtocolDatabaseState{
		Database: c.scen.protoDB,
		Known:    c.scen.known,
		Trusted:  c.scen.trusted,
		Seq:      c.scen.seq,
	}
}
func (c *mockCtrlVerifyConn) NeedsControlTrackingVerify() bool {
	c.scen.mu.Lock()
	defer c.scen.mu.Unlock()
	return c.scen.needsVerify
}
func (c *mockCtrlVerifyConn) VerifyTrackingViaControl(_ context.Context, ctrl driver.Conn) (bool, error) {
	c.scen.mu.Lock()
	defer c.scen.mu.Unlock()
	c.scen.needsVerify = false
	if ctrl == nil {
		return false, nil
	}
	c.scen.verifyCalled++
	if !c.scen.verifyOK {
		return false, nil
	}
	c.scen.trusted = true
	if !c.scen.known || c.scen.protoDB != c.scen.verifyLiveDB {
		c.scen.protoDB = c.scen.verifyLiveDB
		c.scen.known = true
		c.scen.seq++
	}
	return true, nil
}
func (c *mockCtrlVerifyConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.scen.mu.Lock()
	c.scen.execCount++
	if stmt.SQL == "CALL p_state()" {
		c.scen.trusted = false
		c.scen.needsVerify = true
	}
	c.scen.mu.Unlock()
	return &mockProtoRowStream{}, nil
}
func (c *mockCtrlVerifyConn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.scen.mu.Lock()
	c.scen.execCount++
	if stmt.SQL == "CALL p_state()" {
		c.scen.trusted = false
		c.scen.needsVerify = true
	}
	c.scen.mu.Unlock()
	return driver.ExecFact{}, nil
}

// Read-only TabSession contract test for v19 P1: covers same instance/same DB, different instance/missing
// row (fail-closed), existing thread with NULL DB (""), and DB mismatch (sync + version bump).
func TestTabSession_V19_ControlVerifyIdentityAndDBSyncContract(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name           string
		initialDB      string
		verifyOK       bool
		verifyLiveDB   string
		wantKnown      bool
		wantDB         string
		wantVerBumped  bool
		wantNextSelect bool
	}{
		{
			name:           "same_instance_same_db",
			initialDB:      "db_a",
			verifyOK:       true,
			verifyLiveDB:   "db_a",
			wantKnown:      true,
			wantDB:         "db_a",
			wantVerBumped:  false,
			wantNextSelect: true,
		},
		{
			name:           "different_instance_or_missing_row",
			initialDB:      "db_a",
			verifyOK:       false,
			verifyLiveDB:   "",
			wantKnown:      false,
			wantDB:         "",
			wantVerBumped:  true,
			wantNextSelect: false,
		},
		{
			name:           "existing_thread_null_db",
			initialDB:      "db_a",
			verifyOK:       true,
			verifyLiveDB:   "",
			wantKnown:      true,
			wantDB:         "",
			wantVerBumped:  true,
			wantNextSelect: true,
		},
		{
			name:           "db_mismatch_syncs_and_bumps_version",
			initialDB:      "db_a",
			verifyOK:       true,
			verifyLiveDB:   "db_b",
			wantKnown:      true,
			wantDB:         "db_b",
			wantVerBumped:  true,
			wantNextSelect: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			scen := &mockCtrlVerifyScenario{
				protoDB:      tc.initialDB,
				known:        true,
				trusted:      true,
				seq:          1,
				verifyOK:     tc.verifyOK,
				verifyLiveDB: tc.verifyLiveDB,
			}
			reg := driver.NewRegistry()
			reg.Register(&mockCtrlVerifyOpener{scen: scen})
			mgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
				return driver.ResolvedConfig{
					ConnectionID: connID,
					Engine:       dto.EngineMySQL,
					Database:     db,
				}, nil
			})
			defer mgr.CloseAll()

			ts, err := mgr.GetOrCreateTabSession(ctx, "tab-cv-"+tc.name, "c1", tc.initialDB, "")
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			openInfo := ts.Info()
			verBefore := openInfo.ContextVersion

			rel, _, berr := ts.AcquireBatch(tc.initialDB, "", verBefore)
			if berr != nil {
				t.Fatalf("AcquireBatch before CALL: %+v", berr)
			}
			out := ts.ExecuteStatement(ctx, "exec-1", sqlsplit.Statement{
				Text:        "CALL p_state()",
				FirstWord:   "CALL",
				ReturnsRows: false,
			}, nil)
			rel()
			if out.Error != nil {
				t.Fatalf("CALL itself must not fail, got %+v", out.Error)
			}

			infoAfter := ts.Info()
			if infoAfter.CurrentDBKnown != tc.wantKnown || infoAfter.CurrentDB != tc.wantDB {
				t.Fatalf("post-CALL info mismatch: got db=%q known=%v, want db=%q known=%v",
					infoAfter.CurrentDB, infoAfter.CurrentDBKnown, tc.wantDB, tc.wantKnown)
			}
			verBumped := infoAfter.ContextVersion > verBefore
			if verBumped != tc.wantVerBumped {
				t.Fatalf("contextVersion bumped=%v (before=%d after=%d), want %v",
					verBumped, verBefore, infoAfter.ContextVersion, tc.wantVerBumped)
			}

			// Verify stale version is rejected whenever version bumped.
			if tc.wantVerBumped {
				if relStale, _, sberr := ts.AcquireBatch(tc.initialDB, "", verBefore); sberr == nil || sberr.Code != dto.ErrPlanInvalidated {
					if relStale != nil {
						relStale()
					}
					t.Fatalf("stale contextVersion %d MUST be rejected with ERR_PLAN_INVALIDATED, got %+v", verBefore, sberr)
				}
			}

			// Verify next batch admission with latest info.
			relNext, _, nberr := ts.AcquireBatch(infoAfter.CurrentDB, "", infoAfter.ContextVersion)
			if tc.wantNextSelect {
				if nberr != nil {
					t.Fatalf("expected next batch allowed with latest version, got %+v", nberr)
				}
				relNext()
			} else {
				if nberr == nil || nberr.Code != dto.ErrPlanInvalidated {
					if relNext != nil {
						relNext()
					}
					t.Fatalf("expected next batch blocked with ERR_PLAN_INVALIDATED, got %+v", nberr)
				}
			}
		})
	}
}
