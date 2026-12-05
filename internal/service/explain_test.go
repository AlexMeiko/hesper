package service_test

import (
	"context"
	"errors"
	"path/filepath"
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
