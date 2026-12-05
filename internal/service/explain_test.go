package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	"hesper/internal/dto"
	"hesper/internal/entity"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/sqlsplit"
)

func newExplainTestFixture(t *testing.T, behavior fake.FaultBehavior, extraConns ...entity.ConnectionEntity) (*service.QueryService, *fake.Opener) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	conns := []entity.ConnectionEntity{
		{ID: "fake-pg", Name: "Fake PG", Driver: string(dto.EngineFake), EnvColor: "green", ConfigJSON: "{}"},
		{ID: "ora-1", Name: "Oracle PDB", Driver: string(dto.EngineOracle), EnvColor: "amber", ReadOnly: true, ConfigJSON: "{}"},
	}
	conns = append(conns, extraConns...)
	for _, c := range conns {
		if err := repo.UpsertConnection(ctx, c); err != nil {
			t.Fatalf("upsert connection %s: %v", c.ID, err)
		}
	}

	opener := fake.NewOpener(behavior)
	reg := driver.NewRegistry()
	reg.Register(opener)

	sessMgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineFake,
			Database:     db,
		}, nil
	})
	t.Cleanup(sessMgr.CloseAll)

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
	t.Cleanup(resMgr.CloseAll)

	return service.NewQueryService(sessMgr, resMgr, repo), opener
}

func assertExplainAppError(t *testing.T, err error, wantCode dto.ErrorCode) *dto.AppError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", wantCode)
	}
	var ae *dto.AppError
	if !errors.As(err, &ae) {
		t.Fatalf("expected *dto.AppError(%s), got %T: %v", wantCode, err, err)
	}
	if ae.Code != wantCode {
		t.Fatalf("expected error code %s, got %s (msg=%q detail=%q)", wantCode, ae.Code, ae.Message, ae.Detail)
	}
	return ae
}

func TestQueryService_ExplainSQL_SafetyRejections(t *testing.T) {
	ctx := context.Background()
	svc, opener := newExplainTestFixture(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres})

	cases := []struct {
		name string
		req  dto.ExplainSQLRequest
	}{
		{
			name: "missing_connection_id",
			req:  dto.ExplainSQLRequest{SQL: "SELECT 1", RunMode: "all"},
		},
		{
			name: "empty_sql",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "   \n\t  ", RunMode: "all"},
		},
		{
			name: "comment_only_sql",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "-- just a comment\n/* block */", RunMode: "all"},
		},
		{
			name: "invalid_run_mode",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "SELECT 1", RunMode: "bogus"},
		},
		{
			name: "multi_statement_all",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "SELECT 1; SELECT 2;", RunMode: "all"},
		},
		{
			name: "multi_statement_selection",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "SELECT 1; DROP TABLE users;", RunMode: "selection"},
		},
		{
			name: "dml_insert",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "INSERT INTO users(name) VALUES ('a')", RunMode: "all"},
		},
		{
			name: "dml_update",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "UPDATE users SET name = 'b' WHERE id = 1", RunMode: "all"},
		},
		{
			name: "dml_delete",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "DELETE FROM users WHERE id = 1", RunMode: "all"},
		},
		{
			name: "ddl_create",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "CREATE TABLE t (id INT)", RunMode: "all"},
		},
		{
			name: "ddl_drop",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "DROP TABLE users", RunMode: "all"},
		},
		{
			name: "tx_begin",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "BEGIN", RunMode: "all"},
		},
		{
			name: "tx_commit",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "COMMIT", RunMode: "all"},
		},
		{
			name: "set_statement",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "SET search_path TO public", RunMode: "all"},
		},
		{
			name: "show_statement",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "SHOW TABLES", RunMode: "all"},
		},
		{
			name: "describe_statement",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "DESCRIBE users", RunMode: "all"},
		},
		{
			name: "explain_prefix_already_present",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "EXPLAIN SELECT * FROM users", RunMode: "all"},
		},
		{
			name: "explain_analyze_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "EXPLAIN ANALYZE SELECT * FROM users", RunMode: "all"},
		},
		{
			name: "explain_paren_analyze_delete_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "EXPLAIN (ANALYZE true) DELETE FROM users", RunMode: "all"},
		},
		{
			name: "cte_with_delete_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "WITH d AS (DELETE FROM users RETURNING *) SELECT * FROM d", RunMode: "all"},
		},
		{
			name: "cte_with_update_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "WITH u AS (UPDATE users SET active = 0 RETURNING *) SELECT * FROM u", RunMode: "all"},
		},
		{
			name: "select_into_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "SELECT * INTO backup_users FROM users", RunMode: "all"},
		},
		{
			name: "parenthesized_select_into_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "(SELECT * INTO backup_users FROM users)", RunMode: "all"},
		},
		{
			name: "double_parenthesized_select_into_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "((SELECT * INTO backup_users FROM users))", RunMode: "all"},
		},
		{
			name: "union_parenthesized_select_into_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "(SELECT 1) UNION (SELECT * INTO backup_users FROM users)", RunMode: "all"},
		},
		{
			name: "call_procedure_rejected",
			req:  dto.ExplainSQLRequest{ConnectionID: "fake-pg", SQL: "CALL refresh_stats()", RunMode: "all"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := svc.ExplainSQL(ctx, tc.req)
			if res != nil {
				t.Fatalf("expected nil result on rejection, got %+v", res)
			}
			assertExplainAppError(t, err, dto.ErrInvalidArgument)
		})
	}

	if calls := opener.ExplainCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 ExplainQuery dispatches on rejected inputs, got %+v", calls)
	}
}

func TestQueryService_ExplainSQL_OracleRejectedWithPlanTableReason(t *testing.T) {
	ctx := context.Background()

	// 1. Saved Oracle connection in repo rejected immediately before touching driver.
	svc, opener := newExplainTestFixture(t, fake.FaultBehavior{DetectedType: dto.EngineMySQL})
	res, err := svc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "ora-1",
		SQL:          "SELECT 1 FROM DUAL",
		RunMode:      "all",
	})
	if res != nil {
		t.Fatalf("expected nil result for Oracle, got %+v", res)
	}
	ae := assertExplainAppError(t, err, dto.ErrUnsupported)
	if !strings.Contains(ae.Message, "PLAN_TABLE") {
		t.Fatalf("expected Oracle ErrUnsupported message to mention PLAN_TABLE, got %q", ae.Message)
	}
	if opener.Opened.Load() != 0 || len(opener.ExplainCalls()) != 0 {
		t.Fatalf("expected Oracle fast-fail without opening connection, opened=%d calls=%d", opener.Opened.Load(), len(opener.ExplainCalls()))
	}

	// 2. Driver reporting DetectedType=EngineOracle with SupportsExplain=false also rejected cleanly.
	svc2, opener2 := newExplainTestFixture(t, fake.FaultBehavior{DetectedType: dto.EngineOracle})
	res2, err2 := svc2.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "fake-pg",
		SQL:          "SELECT 1",
		RunMode:      "all",
	})
	if res2 != nil {
		t.Fatalf("expected nil result for EngineOracle capabilities, got %+v", res2)
	}
	ae2 := assertExplainAppError(t, err2, dto.ErrUnsupported)
	if !strings.Contains(ae2.Message, "PLAN_TABLE") {
		t.Fatalf("expected Oracle capability rejection to mention PLAN_TABLE, got %q", ae2.Message)
	}
	if len(opener2.ExplainCalls()) != 0 {
		t.Fatalf("expected 0 ExplainQuery dispatches for Oracle driver, got %+v", opener2.ExplainCalls())
	}
}

func TestQueryService_ExplainSQL_CursorSelectionSchemaAndValidReadOnlyForms(t *testing.T) {
	ctx := context.Background()
	svc, opener := newExplainTestFixture(t, fake.FaultBehavior{DetectedType: dto.EnginePostgres})

	script := "-- 顶部中文注释\nDELETE FROM audit_log;\nSELECT id, val FROM metrics WHERE val > 10;\nDROP TABLE audit_log;"
	cursorInDelete := strings.Index(script, "DELETE")
	if _, err := svc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "analytics",
		SQL:          script,
		CursorOffset: cursorInDelete,
		RunMode:      "current",
	}); err == nil {
		t.Fatalf("expected cursor on DELETE in current mode to be rejected")
	} else {
		assertExplainAppError(t, err, dto.ErrInvalidArgument)
	}

	cursorInSelect := strings.Index(script, "metrics")

	res, err := svc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "analytics",
		SQL:          script,
		CursorOffset: cursorInSelect,
		RunMode:      "current",
	})
	if err != nil {
		t.Fatalf("ExplainSQL(current) failed: %v", err)
	}
	if res.Engine != dto.EnginePostgres || res.SQL != "SELECT id, val FROM metrics WHERE val > 10" {
		t.Fatalf("unexpected explain result: %+v", res)
	}
	calls := opener.ExplainCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 ExplainQuery call, got %d", len(calls))
	}
	if calls[0].Database != "sqlm_demo" || calls[0].Schema != "analytics" || calls[0].SQL != "SELECT id, val FROM metrics WHERE val > 10" {
		t.Fatalf("unexpected ExplainCall forwarding: %+v", calls[0])
	}

	// Verify CTE read-only query, parenthesized UNION, VALUES, and quoted/qualified "into" are accepted.
	validQueries := []string{
		"WITH top_m AS (SELECT id, val FROM metrics) SELECT * FROM top_m",
		"(SELECT 1) UNION ALL (SELECT 2)",
		"VALUES (1, 'ok')",
		"SELECT 'INTO' AS label, \"into\", t.into, $tag$INTO$tag$ FROM metrics t",
	}
	for _, q := range validQueries {
		if _, err := svc.ExplainSQL(ctx, dto.ExplainSQLRequest{
			ConnectionID: "fake-pg",
			Database:     "sqlm_demo",
			Schema:       "analytics",
			SQL:          q,
			RunMode:      "all",
		}); err != nil {
			t.Fatalf("expected valid read-only query %q to succeed, got %v", q, err)
		}
	}

	// Verify shared driver validator enforces parenthesized INTO & MySQL executable-comment INTO across all dialects.
	for _, tc := range []struct {
		dialect sqlsplit.Dialect
		sql     string
	}{
		{sqlsplit.DialectMySQL, "(SELECT * INTO OUTFILE '/tmp/x' FROM users)"},
		{sqlsplit.DialectMySQL, "SELECT 1 /*!50000 INTO @x */"},
		{sqlsplit.DialectPostgres, "(SELECT * INTO backup FROM users)"},
		{sqlsplit.DialectSQLite, "(SELECT * INTO backup FROM users)"},
	} {
		if _, err := driver.ValidateExplainSingleSQL(tc.sql, tc.dialect); err == nil || err.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument for %s query %q, got %v", tc.dialect, tc.sql, err)
		}
	}
}

func TestQueryService_ExplainSQL_TrackAIsolationFromOpenTrackBTx(t *testing.T) {
	ctx := context.Background()
	svc, opener := newExplainTestFixture(t, fake.FaultBehavior{DetectedType: dto.EngineMySQL})

	tabID := "tab-trackb-tx"
	if _, err := svc.OpenTabSession(ctx, tabID, "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession failed: %v", err)
	}
	beginResp, err := svc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        tabID,
		ExecID:       "exec-tx-1",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		SQL:          "BEGIN; INSERT INTO items VALUES (1);",
		RunMode:      "all",
	})
	if err != nil || beginResp.Error != nil || beginResp.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected open Track B tx, err=%v resp=%+v", err, beginResp)
	}
	openedBefore := opener.Opened.Load()

	// Run EXPLAIN via Track A meta connection while Track B holds an open transaction.
	res, err := svc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		SQL:          "SELECT * FROM items WHERE id = 1",
		RunMode:      "all",
	})
	if err != nil {
		t.Fatalf("ExplainSQL failed while Track B tx active: %v", err)
	}
	if res.SQL != "SELECT * FROM items WHERE id = 1" {
		t.Fatalf("unexpected explained SQL: %q", res.SQL)
	}

	// Must have opened a separate Track A connection rather than reusing Track B's tx connection.
	if opener.Opened.Load() <= openedBefore {
		t.Fatalf("expected Track A meta connection to be separate from Track B (openedBefore=%d, now=%d)", openedBefore, opener.Opened.Load())
	}
	info, ok := svc.GetTabSessionInfo(tabID)
	if !ok || info.SessionState != dto.SessionAliveInTx {
		t.Fatalf("Track B tx state must remain AliveInTx after Track A EXPLAIN, got ok=%v info=%+v", ok, info)
	}
}

type pgSearchPathFakeOpener struct {
	*fake.Opener
}

func (o *pgSearchPathFakeOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	c, err := o.Opener.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &pgSearchPathFakeConn{Conn: c.(*fake.Conn)}, nil
}

type pgSearchPathFakeConn struct {
	*fake.Conn
}

func (c *pgSearchPathFakeConn) SwitchSchema(_ context.Context, _ string) error { return nil }

func (c *pgSearchPathFakeConn) CurrentSearchPathLive(ctx context.Context) (string, string, error) {
	fact, err := c.ServerFact(ctx)
	if err != nil {
		return "", "", err
	}
	return fact.CurrentSchema, fact.CurrentSearchPath, nil
}

func newPGTabExplainFixture(t *testing.T, behavior fake.FaultBehavior) (*service.QueryService, *fake.Opener) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	if err := repo.UpsertConnection(ctx, entity.ConnectionEntity{
		ID: "fake-pg", Name: "Fake PG", Driver: string(dto.EngineFake), EnvColor: "green", ConfigJSON: "{}",
	}); err != nil {
		t.Fatalf("upsert connection: %v", err)
	}

	baseOpener := fake.NewOpener(behavior)
	reg := driver.NewRegistry()
	reg.Register(&pgSearchPathFakeOpener{Opener: baseOpener})

	sessMgr := session.NewManager(reg, func(_ context.Context, connID, db string) (driver.ResolvedConfig, error) {
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineFake,
			Database:     db,
		}, nil
	})
	t.Cleanup(sessMgr.CloseAll)

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmpDir, "results")})
	t.Cleanup(resMgr.CloseAll)

	return service.NewQueryService(sessMgr, resMgr, repo), baseOpener
}

func TestQueryService_ExplainSQL_PGTabSearchPathSync(t *testing.T) {
	ctx := context.Background()

	// 1. Default-scope PG tab preserves exact ordered search_path (including pg_catalog position) on Track A without querying Track B.
	svc, opener := newPGTabExplainFixture(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		CurrentSchema:     "analytics",
		CurrentSearchPath: `schemas=["pg_catalog","analytics","reporting","public"]|raw=28:analytics, reporting, public`,
	})
	tabID := "tab-pg-sp-1"
	if _, err := svc.OpenTabSession(ctx, tabID, "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession failed: %v", err)
	}
	queriesBefore := len(opener.QueriedStatements())
	execsBefore := len(opener.ExecutedStatements())

	if _, err := svc.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        tabID,
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT * FROM events WHERE code = 'a'",
		RunMode:      "all",
	}); err != nil {
		t.Fatalf("ExplainSQL with TabID failed: %v", err)
	}
	if len(opener.QueriedStatements()) != queriesBefore || len(opener.ExecutedStatements()) != execsBefore {
		t.Fatalf("ExplainSQL must read Track B tab search_path purely in memory without touching Track B (queries=%d->%d execs=%d->%d)",
			queriesBefore, len(opener.QueriedStatements()), execsBefore, len(opener.ExecutedStatements()))
	}
	calls := opener.ExplainCalls()
	if len(calls) != 1 || !calls[0].UseSearchPath || !slices.Equal(calls[0].SearchPath, []string{"pg_catalog", "analytics", "reporting", "public"}) {
		t.Fatalf("expected ExplainQueryWithSearchPath([pg_catalog analytics reporting public]), got %+v", calls)
	}

	// 2. Preserves explicit pg_catalog position AFTER user schema (e.g. "public, pg_catalog").
	svcCatOrder, openerCatOrder := newPGTabExplainFixture(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		CurrentSchema:     "public",
		CurrentSearchPath: `schemas=["public","pg_catalog"]|raw=18:public, pg_catalog`,
	})
	if _, err := svcCatOrder.OpenTabSession(ctx, "tab-pg-cat-order", "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession (pg_catalog order) failed: %v", err)
	}
	if _, err := svcCatOrder.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-cat-order",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT * FROM pg_class",
		RunMode:      "all",
	}); err != nil {
		t.Fatalf("ExplainSQL with public, pg_catalog failed: %v", err)
	}
	catCalls := openerCatOrder.ExplainCalls()
	if len(catCalls) != 1 || !catCalls[0].UseSearchPath || !slices.Equal(catCalls[0].SearchPath, []string{"public", "pg_catalog"}) {
		t.Fatalf("expected ExplainQueryWithSearchPath([public pg_catalog]), got %+v", catCalls)
	}

	// 3. pg_catalog-only search_path (SET search_path TO '') forwards ["pg_catalog"].
	svcEmpty, openerEmpty := newPGTabExplainFixture(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		CurrentSchema:     "",
		CurrentSearchPath: `schemas=["pg_catalog"]|raw=0:`,
	})
	if _, err := svcEmpty.OpenTabSession(ctx, "tab-pg-empty", "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession (empty sp) failed: %v", err)
	}
	if _, err := svcEmpty.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-empty",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT 1",
		RunMode:      "all",
	}); err != nil {
		t.Fatalf("ExplainSQL with empty search_path failed: %v", err)
	}
	emptyCalls := openerEmpty.ExplainCalls()
	if len(emptyCalls) != 1 || !emptyCalls[0].UseSearchPath || !slices.Equal(emptyCalls[0].SearchPath, []string{"pg_catalog"}) {
		t.Fatalf("expected ExplainQueryWithSearchPath([pg_catalog]), got %+v", emptyCalls)
	}

	// 4. Active pg_temp_* on Track B rejects schema="" with ErrSchemaChanged (cannot reproduce temp-table shadowing on Track A),
	// while explicit req.Schema still works.
	svcTemp, openerTemp := newPGTabExplainFixture(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		CurrentSchema:     "pg_temp_3",
		CurrentSearchPath: `schemas=["pg_temp_3","pg_catalog","analytics","public"]|raw=17:analytics, public`,
	})
	if _, err := svcTemp.OpenTabSession(ctx, "tab-pg-temp", "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession (pg_temp) failed: %v", err)
	}
	if _, err := svcTemp.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-temp",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT * FROM events",
		RunMode:      "all",
	}); err == nil {
		t.Fatalf("expected ErrSchemaChanged when Track B session has active pg_temp_* schema")
	} else {
		ae := assertExplainAppError(t, err, dto.ErrSchemaChanged)
		if !strings.Contains(ae.Message, "pg_temp") {
			t.Fatalf("expected pg_temp explanation in ErrSchemaChanged message, got %q", ae.Message)
		}
	}
	if len(openerTemp.ExplainCalls()) != 0 {
		t.Fatalf("expected 0 Track A EXPLAIN calls when pg_temp active, got %+v", openerTemp.ExplainCalls())
	}
	if _, err := svcTemp.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-temp",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "analytics",
		SQL:          "SELECT * FROM events",
		RunMode:      "all",
	}); err != nil {
		t.Fatalf("expected explicit req.Schema to succeed even when Track B has pg_temp, got %v", err)
	}

	// 5. Empty pathSig on a SearchPathQueryExplainer driver rejects schema="" with ErrSchemaChanged (no silent fallback to Track A default).
	svcNoSig, openerNoSig := newPGTabExplainFixture(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		CurrentSchema:     "public",
		CurrentSearchPath: "",
	})
	if _, err := svcNoSig.OpenTabSession(ctx, "tab-pg-nosig", "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession (nosig) failed: %v", err)
	}
	if _, err := svcNoSig.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-nosig",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT * FROM events",
		RunMode:      "all",
	}); err == nil {
		t.Fatalf("expected ErrSchemaChanged when pathSig is empty on SearchPathQueryExplainer")
	} else {
		assertExplainAppError(t, err, dto.ErrSchemaChanged)
	}
	if len(openerNoSig.ExplainCalls()) != 0 {
		t.Fatalf("expected 0 Track A EXPLAIN calls when pathSig is empty, got %+v", openerNoSig.ExplainCalls())
	}

	// 6. Failed PG tx rejects schema="" with ErrSchemaChanged, while explicit req.Schema still works.
	svcFail, openerFail := newPGTabExplainFixture(t, fake.FaultBehavior{
		DetectedType:      dto.EnginePostgres,
		CurrentSchema:     "public",
		CurrentSearchPath: `schemas=["pg_catalog","public"]|raw=6:public`,
		QueryAnswer: func(stmt driver.BoundStatement) ([][]dto.CellValue, error) {
			if strings.Contains(stmt.SQL, "1/0") {
				return nil, &dto.AppError{Code: dto.ErrInternal, Message: "division by zero", SQLState: "22012"}
			}
			return [][]dto.CellValue{{{Kind: dto.KindInt, Text: "1"}}}, nil
		},
	})
	if _, err := svcFail.OpenTabSession(ctx, "tab-pg-fail", "fake-pg", "sqlm_demo", ""); err != nil {
		t.Fatalf("OpenTabSession (fail) failed: %v", err)
	}
	failResp, err := svcFail.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-pg-fail",
		ExecID:       "exec-fail-1",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		SQL:          "BEGIN; SELECT 1/0;",
		RunMode:      "all",
	})
	if err != nil || failResp.SessionState != dto.SessionAliveFailedTx {
		t.Fatalf("expected AliveFailedTx on PG tab, err=%v resp=%+v", err, failResp)
	}
	if _, err := svcFail.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-fail",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "",
		SQL:          "SELECT * FROM events",
		RunMode:      "all",
	}); err == nil {
		t.Fatalf("expected ErrSchemaChanged when PG tab is in AliveFailedTx with schema=\"\"")
	} else {
		assertExplainAppError(t, err, dto.ErrSchemaChanged)
	}
	if len(openerFail.ExplainCalls()) != 0 {
		t.Fatalf("expected 0 Track A EXPLAIN calls when PG tab search_path unreliable, got %+v", openerFail.ExplainCalls())
	}

	// Explicit req.Schema bypasses tab search_path uncertainty cleanly.
	if _, err := svcFail.ExplainSQL(ctx, dto.ExplainSQLRequest{
		TabID:        "tab-pg-fail",
		ConnectionID: "fake-pg",
		Database:     "sqlm_demo",
		Schema:       "public",
		SQL:          "SELECT * FROM events",
		RunMode:      "all",
	}); err != nil {
		t.Fatalf("expected explicit req.Schema to succeed even when tab is AliveFailedTx, got %v", err)
	}
	failCalls := openerFail.ExplainCalls()
	if len(failCalls) != 1 || failCalls[0].UseSearchPath || failCalls[0].Schema != "public" {
		t.Fatalf("expected direct ExplainQuery(public), got %+v", failCalls)
	}
}
