package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver/fake"
	"hesper/internal/dto"
	"hesper/internal/service"
)

// realVerifyTargets previews a TRUNCATE of tables to get the target snapshot the report would carry, runs the
// read-only check on it, and returns the results by table after checking that every table got exactly one
// result, in request order.
func realVerifyTargets(
	t *testing.T,
	svc *service.SchemaService,
	connID, database, schema string,
	tables []string,
) map[string]dto.CleanupVerifyTargetResult {
	t.Helper()
	prev := realVerifyPreview(t, svc, connID, database, schema, tables)
	return realVerifyRun(t, svc, connID, database, schema, tables, prev)
}

func realVerifyPreview(t *testing.T, svc *service.SchemaService, connID, database, schema string, tables []string) dto.CleanupPreview {
	t.Helper()
	prev, err := svc.PreviewCleanup(context.Background(), dto.CleanupPreviewRequest{
		Action: dto.CleanupActionTruncate, ConnectionID: connID, Database: database, Schema: schema, Tables: tables,
	})
	if err != nil {
		t.Fatalf("preview truncate: %v", err)
	}
	return prev
}

func realVerifyRun(
	t *testing.T,
	svc *service.SchemaService,
	connID, database, schema string,
	tables []string,
	prev dto.CleanupPreview,
) map[string]dto.CleanupVerifyTargetResult {
	t.Helper()
	res, err := svc.VerifyCleanupTargets(context.Background(), dto.CleanupVerifyRequest{
		ConnectionID: connID, Database: database, Schema: schema, Tables: tables, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Errorf("VerifyCleanupTargets: %v", err)
		return nil
	}
	if len(res.Targets) != len(tables) {
		t.Errorf("want one result per table %v, got %+v", tables, res.Targets)
		return nil
	}
	out := make(map[string]dto.CleanupVerifyTargetResult, len(tables))
	for i, r := range res.Targets {
		if r.Table != tables[i] {
			t.Errorf("result %d is for %q, want %q", i, r.Table, tables[i])
		}
		out[r.Table] = r
	}
	return out
}

func assertVerifyStatuses(
	t *testing.T,
	got map[string]dto.CleanupVerifyTargetResult,
	want map[string]dto.CleanupVerifyStatus,
	kinds map[string]dto.ObjectKind,
) {
	t.Helper()
	for name, status := range want {
		if got[name].Status != status {
			t.Errorf("%s: status %q, want %q (%+v)", name, got[name].Status, status, got[name])
		}
	}
	for name, kind := range kinds {
		if got[name].ActualKind != kind {
			t.Errorf("%s: actual kind %q, want %q (%+v)", name, got[name].ActualKind, kind, got[name])
		}
	}
}

// rowReadsIn returns the tables of stmts that were read for rows (SELECT 1 FROM <target> LIMIT 1), keyed by the
// quoted target as written in the statement.
func rowReadsIn(stmts []string) map[string]bool {
	out := make(map[string]bool)
	for _, s := range stmts {
		if strings.HasPrefix(s, "SELECT 1 FROM ") && strings.HasSuffix(s, " LIMIT 1") {
			out[strings.TrimSuffix(strings.TrimPrefix(s, "SELECT 1 FROM "), " LIMIT 1")] = true
		}
	}
	return out
}

// pgCursorFetches walks the statements of PostgreSQL checks and returns the targets whose expected cursor
// (hesper_table_check) was fetched from, keyed by the quoted target the cursor was declared for. Every FETCH
// statement must name a cursor declared in the current transaction (and specifically hesper_table_check); any
// unexpected FETCH (wrong cursor name, undeclared cursor, or malformed syntax) is returned in unexpected.
func pgCursorFetches(stmts []string) (map[string]bool, []string) {
	const (
		expectedCursor = "hesper_table_check"
		declarePrefix  = "DECLARE "
		declareMid     = " NO SCROLL CURSOR FOR SELECT 1 FROM "
	)
	out := make(map[string]bool)
	var unexpected []string
	declared := make(map[string]string)
	for _, s := range stmts {
		upper := strings.ToUpper(strings.TrimSpace(s))
		switch {
		case strings.HasPrefix(s, declarePrefix):
			rest := strings.TrimPrefix(s, declarePrefix)
			cursor, after, ok := strings.Cut(rest, declareMid)
			if ok && cursor != "" && strings.HasSuffix(after, " LIMIT 1") {
				declared[cursor] = strings.TrimSuffix(after, " LIMIT 1")
			}
		case strings.HasPrefix(upper, "FETCH "):
			idx := strings.Index(upper, " FROM ")
			if idx < 0 {
				unexpected = append(unexpected, s)
				continue
			}
			cursor := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[idx+len(" FROM "):]), ";"))
			target, ok := declared[cursor]
			if !ok || cursor != expectedCursor {
				unexpected = append(unexpected, s)
				continue
			}
			out[target] = true
		case strings.HasPrefix(upper, "ROLLBACK"):
			clear(declared)
		}
	}
	return out, unexpected
}

// pgDeclaredCursors returns the quoted targets for which a hesper_table_check cursor was declared.
func pgDeclaredCursors(stmts []string) map[string]bool {
	const declare = "DECLARE hesper_table_check NO SCROLL CURSOR FOR SELECT 1 FROM "
	out := make(map[string]bool)
	for _, s := range stmts {
		if strings.HasPrefix(s, declare) && strings.HasSuffix(s, " LIMIT 1") {
			out[strings.TrimSuffix(strings.TrimPrefix(s, declare), " LIMIT 1")] = true
		}
	}
	return out
}

// pgBoomView returns statements that create, in schema, a function that fails when it runs and a view name that
// reads from it, readable by user. Planning the view does not call the function; only running its query does.
func pgBoomView(schema, name, user string) []string {
	return []string{
		fmt.Sprintf(`CREATE FUNCTION %s.%s_boom() RETURNS SETOF int LANGUAGE plpgsql VOLATILE AS $$
			BEGIN RAISE EXCEPTION 'the query of view %s.%s ran'; END $$`, schema, name, schema, name),
		fmt.Sprintf(`CREATE VIEW %s.%s AS SELECT b AS id FROM %s.%s_boom() AS b`, schema, name, schema, name),
		fmt.Sprintf(`GRANT SELECT ON %s.%s TO %s`, schema, name, user),
	}
}

func countPrefixed(stmts []string, prefix string) int {
	n := 0
	for _, s := range stmts {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

// realPGVerifyConn saves a PostgreSQL connection of the cleanup user that goes through a hook proxy, pinned by a
// first no-op hook to the connection that opens the first check transaction.
func realPGVerifyConn(t *testing.T, st *realCleanupStack, pgTarget realDBTarget, name string) (dto.ConnectionDTO, *sqlHookProxy) {
	t.Helper()
	px := startSQLHookProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	px.AddHook("BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY", func() {})
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   name,
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})
	return conn, px
}

// On a real PostgreSQL 16, as the cleanup account sees it: rows, also through a partitioned parent; no rows, also
// when row security hides every row from the account; a missing name; a name that now is a view, materialized
// view or sequence; a table the account may not read; and a schema the account has no USAGE on. Every table gets
// one read-only transaction of its own, and only a cursor bound to a confirmed table is fetched from. Both
// privilege refusals keep the server's own text. The check changes nothing.
func TestRealDBCleanupVerify_Postgres16(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_vfy_")
	q := func(name string) string { return schemaName + "." + name }
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("t_rows")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1)`, q("t_rows")),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("t_empty")),
		fmt.Sprintf(`CREATE VIEW %s AS SELECT id FROM %s`, q("v_now"), q("t_rows")),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS SELECT id FROM %s`, q("mv_now"), q("t_rows")),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS SELECT id FROM %s WITH NO DATA`, q("mv_unpop"), q("t_rows")),
		fmt.Sprintf(`CREATE SEQUENCE %s`, q("seq_now")),
		fmt.Sprintf(`CREATE TABLE %s (id INT) PARTITION BY RANGE (id)`, q("t_part")),
		fmt.Sprintf(`CREATE TABLE %s PARTITION OF %s FOR VALUES FROM (0) TO (100)`, q("t_part_1"), q("t_part")),
		fmt.Sprintf(`INSERT INTO %s VALUES (5)`, q("t_part")),
	)
	// Owned by the superuser: one table the cleanup account may not read, and one whose rows row security hides
	// from it (no policy, so every row is hidden from anyone but the owner).
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("t_locked")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1)`, q("t_locked")),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("t_rls")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1), (2)`, q("t_rls")),
		fmt.Sprintf(`ALTER TABLE %s ENABLE ROW LEVEL SECURITY`, q("t_rls")),
		fmt.Sprintf(`GRANT SELECT ON %s TO %s`, q("t_rls"), pgTarget.rwUser),
	} {
		if _, err := adminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("%q: %v", stmt, err)
		}
	}

	st := newRealCleanupStack(t)
	conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-cleanup-verify")
	tables := []string{"t_rows", "t_empty", "t_gone", "v_now", "mv_now", "mv_unpop", "seq_now", "t_locked", "t_rls", "t_part"}
	got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", schemaName, tables)
	t.Logf("schema=%s results=%+v", schemaName, got)
	assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{
		"t_rows":   dto.VerifyHasVisibleRows,
		"t_empty":  dto.VerifyNoVisibleRows,
		"t_gone":   dto.VerifyTargetMissing,
		"v_now":    dto.VerifyKindChanged,
		"mv_now":   dto.VerifyKindChanged,
		"mv_unpop": dto.VerifyKindChanged,
		"seq_now":  dto.VerifyKindChanged,
		"t_locked": dto.VerifyNoPrivilege,
		"t_rls":    dto.VerifyNoVisibleRows,
		"t_part":   dto.VerifyHasVisibleRows,
	}, map[string]dto.ObjectKind{
		"v_now":    dto.ObjectView,
		"mv_now":   dto.ObjectMatView,
		"mv_unpop": dto.ObjectMatView,
		"seq_now":  dto.ObjectSequence,
	})
	if raw := got["t_locked"].RawDBError; !strings.Contains(raw, "permission denied") || !strings.Contains(raw, "42501") ||
		strings.Contains(raw, "写入") {
		t.Errorf("an unreadable table keeps the server's own error text, got %+v", got["t_locked"])
	}

	stmts := px.HookStatements()
	quoted := func(name string) string { return fmt.Sprintf(`"%s"."%s"`, schemaName, name) }
	fetched, unexpectedFetches := pgCursorFetches(stmts)
	if len(unexpectedFetches) != 0 {
		t.Errorf("unexpected cursor FETCH statements: %q (all: %q)", unexpectedFetches, stmts)
	}
	declared := pgDeclaredCursors(stmts)
	for _, name := range []string{"t_rows", "t_empty", "t_rls", "t_part"} {
		if !fetched[quoted(name)] {
			t.Errorf("table %s must be fetched once confirmed, statements %q", name, stmts)
		}
	}
	// Non-tables (including unpopulated materialized views) are rejected before DECLARE; unreadable tables fail at DECLARE.
	for _, name := range []string{"t_gone", "v_now", "mv_now", "mv_unpop", "seq_now"} {
		if declared[quoted(name)] || fetched[quoted(name)] {
			t.Errorf("%s must neither declare a cursor nor be fetched from, statements %q", name, stmts)
		}
	}
	if fetched[quoted("t_locked")] {
		t.Errorf("t_locked must not be fetched from, statements %q", stmts)
	}
	if reads := rowReadsIn(stmts); len(reads) != 0 {
		t.Errorf("rows are only read through the bound cursor, never by name, read %v", reads)
	}
	if countPrefixed(px.HookQueryStatements(), "SELECT 1 FROM ") != 0 {
		t.Errorf("no simple query SELECT 1 FROM may execute by name (only Parse-only locks), queries %q", px.HookQueryStatements())
	}
	if n := countPrefixed(stmts, "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"); n != len(tables) {
		t.Errorf("want one read-only transaction per table, got %d BEGIN in %q", n, stmts)
	}
	if n := countPrefixed(stmts, "ROLLBACK"); n != len(tables) {
		t.Errorf("every check must end its transaction, got %d ROLLBACK in %q", n, stmts)
	}

	var n int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(
		`SELECT (SELECT COUNT(*) FROM %s) + (SELECT COUNT(*) FROM %s) + (SELECT COUNT(*) FROM %s) + (SELECT COUNT(*) FROM %s)`,
		q("t_rows"), q("t_locked"), q("t_rls"), q("t_part"),
	)).Scan(&n); err != nil || n != 5 {
		t.Fatalf("the check must not change any table, rows=%d err=%v", n, err)
	}

	// Without USAGE on the schema the name cannot even be resolved: refused as a privilege, not as a write.
	noUsage := schemaName + "_nouse"
	t.Cleanup(func() {
		_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, noUsage))
	})
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, noUsage),
		fmt.Sprintf(`CREATE TABLE %s.t_hidden (id INT)`, noUsage),
	} {
		if _, err := adminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("%q: %v", stmt, err)
		}
	}
	gotNoUsage := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", noUsage, []string{"t_hidden"})
	assertVerifyStatuses(t, gotNoUsage, map[string]dto.CleanupVerifyStatus{"t_hidden": dto.VerifyNoPrivilege}, nil)
	if raw := gotNoUsage["t_hidden"].RawDBError; !strings.Contains(raw, "permission denied for schema") ||
		!strings.Contains(raw, "42501") || strings.Contains(raw, "写入") {
		t.Errorf("a schema without USAGE keeps the server's own error text, got %+v", gotNoUsage["t_hidden"])
	}
}

// On a real PostgreSQL 16, the check reads only the object its cursor is bound to. A view that takes the name
// before the cursor is declared is found and never fetched from. Once the cursor holds its lock nobody can rename
// the table until the check ends. A schema name moved to another schema before the identity read leaves the bound
// object unconfirmed, so nothing is read; moved after it, the fetch still reads the confirmed table through the
// cursor, and the same-named view of the other schema is never fetched from. Each replacement view reads a
// VOLATILE function that fails if it runs, so these cases also show that function never ran; a view whose query
// only calls immutable functions is not covered, since planning may evaluate those.
func TestRealDBCleanupVerify_PostgresChangesWhileTheCheckRuns(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, base := realPGSetup(t, "cln_vfc_")
	admin := func(stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := adminConn.Exec(ctx, s); err != nil {
				t.Fatalf("%q: %v", s, err)
			}
		}
	}
	// side runs a statement on its own session from inside a proxy hook with a bounded context so a lock-order
	// regression fails promptly instead of hanging.
	side := func() func(string) error {
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
		if err != nil {
			t.Fatalf("connect side session: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return func(s string) error {
			hookCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := c.Exec(hookCtx, s)
			return err
		}
	}
	// schemaWith creates schema name, usable by the cleanup user, runs stmts in it, and drops it and any schema
	// renamed from it at the end.
	schemaWith := func(name string, stmts ...string) {
		t.Helper()
		t.Cleanup(func() {
			for _, s := range []string{name, name + "_away"} {
				_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
			}
		})
		admin(fmt.Sprintf(`CREATE SCHEMA %s`, name), fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, name, pgTarget.rwUser))
		admin(stmts...)
	}
	swapSchemas := func(run func(string) error, sch, other string) func() {
		return func() {
			for _, s := range []string{
				fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s_away`, sch, sch),
				fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, other, sch),
			} {
				if err := run(s); err != nil {
					t.Errorf("hook %q: %v", s, err)
					return
				}
			}
		}
	}
	noError := func(t *testing.T, got map[string]dto.CleanupVerifyTargetResult, name string) {
		t.Helper()
		if got[name].RawDBError != "" {
			t.Fatalf("%s: no query of a replacement may run, got %+v", name, got[name])
		}
	}
	st := newRealCleanupStack(t)

	t.Run("a view takes the name before the first lock", func(t *testing.T) {
		admin(
			fmt.Sprintf(`CREATE TABLE %s.ka (id INT)`, base),
			fmt.Sprintf(`INSERT INTO %s.ka VALUES (1)`, base),
			fmt.Sprintf(`GRANT SELECT ON %s.ka TO %s`, base, pgTarget.rwUser),
		)
		run := side()
		if err := run(`SET lock_timeout = '1s'`); err != nil {
			t.Fatalf("set lock_timeout: %v", err)
		}
		conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-view-takes-name")
		px.AddHook("SELECT 1 FROM ", func() {
			for _, s := range append([]string{fmt.Sprintf(`ALTER TABLE %s.ka RENAME TO ka_old`, base)}, pgBoomView(base, "ka", pgTarget.rwUser)...) {
				if err := run(s); err != nil {
					t.Errorf("hook %q: %v", s, err)
					return
				}
			}
		})
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", base, []string{"ka"})
		if fired := px.HooksFired(); !fired[1] {
			t.Fatalf("the replacement hook never ran: %v", fired)
		}
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"ka": dto.VerifyKindChanged}, map[string]dto.ObjectKind{"ka": dto.ObjectView})
		noError(t, got, "ka")
		stmts := px.HookStatements()
		if declared := pgDeclaredCursors(stmts); len(declared) != 0 {
			t.Fatalf("the view that took the name must never declare a cursor, declared %v", declared)
		}
		if fetched, unexpected := pgCursorFetches(stmts); len(fetched) != 0 || len(unexpected) != 0 {
			t.Fatalf("the view that took the name must not be fetched from, fetched=%v unexpected=%v", fetched, unexpected)
		}
	})

	t.Run("a rename waits behind the check's lock", func(t *testing.T) {
		admin(
			fmt.Sprintf(`CREATE TABLE %s.kb (id INT)`, base),
			fmt.Sprintf(`INSERT INTO %s.kb VALUES (1)`, base),
			fmt.Sprintf(`GRANT SELECT ON %s.kb TO %s`, base, pgTarget.rwUser),
		)
		run := side()
		if err := run(`SET lock_timeout = '1s'`); err != nil {
			t.Fatalf("set lock_timeout: %v", err)
		}
		var renameErr error
		conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-rename-waits")
		px.AddHook("FETCH", func() {
			renameErr = run(fmt.Sprintf(`ALTER TABLE %s.kb RENAME TO kb_old`, base))
		})
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", base, []string{"kb"})
		var pgErr *pgconn.PgError
		if !errors.As(renameErr, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("the rename must wait behind the check's lock until its lock_timeout, got %v", renameErr)
		}
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"kb": dto.VerifyHasVisibleRows}, nil)
		// The lock ends with the check.
		if err := run(fmt.Sprintf(`ALTER TABLE %s.kb RENAME TO kb_old`, base)); err != nil {
			t.Fatalf("the rename must go through once the check ended: %v", err)
		}
	})

	t.Run("the schema name moves before the identity read", func(t *testing.T) {
		sch, other := base+"_kc", base+"_kc2"
		schemaWith(sch,
			fmt.Sprintf(`CREATE TABLE %s.kc (id INT)`, sch),
			fmt.Sprintf(`INSERT INTO %s.kc VALUES (1)`, sch),
			fmt.Sprintf(`GRANT SELECT ON %s.kc TO %s`, sch, pgTarget.rwUser))
		schemaWith(other, pgBoomView(other, "kc", pgTarget.rwUser)...)
		run := side()
		conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-schema-moves-before-identity")
		// The lock is taken on sch.kc; then the schema name leads to the other schema, whose kc is a view.
		px.AddHook("SELECT c.relname::text", swapSchemas(run, sch, other))
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", sch, []string{"kc"})
		if fired := px.HooksFired(); !fired[1] {
			t.Fatalf("the schema swap hook never ran: %v", fired)
		}
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"kc": dto.VerifySchemaChanged}, nil)
		noError(t, got, "kc")
		if fetched, unexpected := pgCursorFetches(px.HookStatements()); len(fetched) != 0 || len(unexpected) != 0 {
			t.Fatalf("nothing may be fetched once the bound object cannot be confirmed, fetched=%v unexpected=%v", fetched, unexpected)
		}
	})

	t.Run("the schema name moves before DECLARE", func(t *testing.T) {
		sch, other := base+"_ke", base+"_ke2"
		schemaWith(sch,
			fmt.Sprintf(`CREATE TABLE %s.ke (id INT)`, sch),
			fmt.Sprintf(`INSERT INTO %s.ke VALUES (1)`, sch),
			fmt.Sprintf(`GRANT SELECT ON %s.ke TO %s`, sch, pgTarget.rwUser))
		schemaWith(other, pgBoomView(other, "ke", pgTarget.rwUser)...)
		run := side()
		conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-schema-moves-before-declare")
		// First kind check confirmed sch.ke is a table; before DECLARE, the schema name is swapped to other's view.
		px.AddHook("DECLARE", swapSchemas(run, sch, other))
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", sch, []string{"ke"})
		if fired := px.HooksFired(); !fired[1] {
			t.Fatalf("the schema swap hook never ran: %v", fired)
		}
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"ke": dto.VerifySchemaChanged}, nil)
		noError(t, got, "ke")
		if fetched, unexpected := pgCursorFetches(px.HookStatements()); len(fetched) != 0 || len(unexpected) != 0 {
			t.Fatalf("nothing may be fetched when schema moved before DECLARE, fetched=%v unexpected=%v", fetched, unexpected)
		}
	})

	t.Run("the schema name moves before the fetch", func(t *testing.T) {
		sch, other := base+"_kd", base+"_kd2"
		schemaWith(sch,
			fmt.Sprintf(`CREATE TABLE %s.kd (id INT)`, sch),
			fmt.Sprintf(`INSERT INTO %s.kd VALUES (1)`, sch),
			fmt.Sprintf(`GRANT SELECT ON %s.kd TO %s`, sch, pgTarget.rwUser))
		schemaWith(other, pgBoomView(other, "kd", pgTarget.rwUser)...)
		run := side()
		conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-schema-moves-before-fetch")
		// Identity and kind are confirmed; then the schema name leads to the other schema's view of the same name.
		px.AddHook("FETCH", swapSchemas(run, sch, other))
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", sch, []string{"kd"})
		if fired := px.HooksFired(); !fired[1] {
			t.Fatalf("the schema swap hook never ran: %v", fired)
		}
		// The cursor reads the table it was bound to and confirmed: its row, not the other schema's view.
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"kd": dto.VerifyHasVisibleRows}, nil)
		noError(t, got, "kd")
	})
}

// On a real PostgreSQL 16, a disconnect ends a check that waits for a lock a business transaction holds, at once,
// and no later table is checked: their names never reach the server.
func TestRealDBCleanupVerify_PostgresDisconnectEndsALockWait(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_vfd_")
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE TABLE %s.w_first (id INT)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.w_held (id INT)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.w_after (id INT)`, schemaName),
	)
	business, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect business session: %v", err)
	}
	t.Cleanup(func() { _ = business.Close(context.Background()) })
	tx, err := business.Begin(ctx)
	if err != nil {
		t.Fatalf("begin business transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.w_held IN ACCESS EXCLUSIVE MODE`, schemaName)); err != nil {
		t.Fatalf("business lock: %v", err)
	}

	st := newRealCleanupStack(t)
	conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-disconnect")
	tables := []string{"w_first", "w_held", "w_after"}
	prev := realVerifyPreview(t, st.schemaSvc, conn.ID, "sqlm_demo", schemaName, tables)
	done := make(chan map[string]dto.CleanupVerifyTargetResult, 1)
	go func() { done <- realVerifyRun(t, st.schemaSvc, conn.ID, "sqlm_demo", schemaName, tables, prev) }()

	waiting := func() bool {
		var n int
		err := adminConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_locks l
			WHERE NOT l.granted AND l.relation = ($1 || '.w_held')::regclass`, schemaName).Scan(&n)
		return err == nil && n > 0
	}
	deadline := time.Now().Add(10 * time.Second)
	for !waiting() {
		if time.Now().After(deadline) {
			t.Fatalf("the check never waited for the held lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	st.connSvc.Disconnect(conn.ID)
	var got map[string]dto.CleanupVerifyTargetResult
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the disconnect did not end the check's lock wait")
	}
	took := time.Since(start)
	t.Logf("the check returned %v after the disconnect: %+v", took, got)
	if took > 3*time.Second {
		t.Fatalf("the check must return promptly after the disconnect, took %v", took)
	}
	assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{
		"w_first": dto.VerifyNoVisibleRows,
		"w_held":  dto.VerifyNotChecked,
		"w_after": dto.VerifyNotChecked,
	}, nil)
	if !got["w_held"].Disconnected || !got["w_after"].Disconnected {
		t.Fatalf("both unchecked tables must give the disconnect as the reason, got %+v", got)
	}
	for _, s := range px.HookStatements() {
		if strings.Contains(s, "w_after") {
			t.Fatalf("no statement may name a table after the disconnect, got %q", s)
		}
	}
}

// realMySQLVerifySetup opens a root session to target and returns it together with a unique suffix for names.
func realMySQLVerifySetup(t *testing.T, target realDBTarget) (*sql.DB, string) {
	t.Helper()
	rootDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(%s:%d)/sqlm_write_test?parseTime=false", target.host, target.port))
	if err != nil {
		t.Fatalf("open root mysql: %v", err)
	}
	t.Cleanup(func() { _ = rootDB.Close() })
	return rootDB, strconv.FormatInt(time.Now().UnixNano(), 36)
}

// realMySQLVerifyConn saves a connection to target as user through a hook proxy, pinned by a first no-op hook to
// the connection that opens the first check transaction. Only COM_QUERY statements show in the proxy's log: the
// catalog lookups, which take arguments, go as prepared statements.
func realMySQLVerifyConn(t *testing.T, st *realCleanupStack, target realDBTarget, name, user, pass string) (dto.ConnectionDTO, *sqlHookProxy) {
	t.Helper()
	px := startSQLHookProxy(t, net.JoinHostPort(target.host, strconv.Itoa(target.port)), target.engine)
	px.AddHook("START TRANSACTION READ ONLY", func() {})
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   name,
		Driver: target.engine,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        user,
			DefaultDatabase: "sqlm_write_test",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pass,
		UpdatePassword: true,
	})
	return conn, px
}

// On real MySQL 8.4 and MariaDB 11.4, as the read-write account sees it: rows, no rows, a missing name, and a name
// that now is a view (on MariaDB also a sequence), which is not read. For an account granted SELECT on one table
// and INSERT on another, information_schema hides every other table: such a name cannot be confirmed to be a
// table and nothing under it is read, while the listed table it may not read is reported as unreadable.
func TestRealDBCleanupVerify_MySQL84AndMariaDB114(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	for _, target := range realDBTargets() {
		if target.engine != dto.EngineMySQL && target.engine != dto.EngineMariaDB {
			continue
		}
		target := target
		t.Run(target.name, func(t *testing.T) {
			rootDB, suffix := realMySQLVerifySetup(t, target)
			tRows, tEmpty, tGone := "vfy_rows_"+suffix, "vfy_empty_"+suffix, "vfy_gone_"+suffix
			tHidden, tInsert, vNow, seqNow := "vfy_hidden_"+suffix, "vfy_ins_"+suffix, "vfy_view_"+suffix, "vfy_seq_"+suffix
			limitedUser, limitedPass := "vfy_"+suffix, "vfy_pw_"+suffix
			t.Cleanup(func() {
				_, _ = rootDB.Exec(fmt.Sprintf("DROP VIEW IF EXISTS `%s`", vNow))
				for _, name := range []string{tRows, tEmpty, tHidden, tInsert} {
					_, _ = rootDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", name))
				}
				if target.engine == dto.EngineMariaDB {
					_, _ = rootDB.Exec(fmt.Sprintf("DROP SEQUENCE IF EXISTS `%s`", seqNow))
				}
				_, _ = rootDB.Exec(fmt.Sprintf("DROP USER IF EXISTS '%s'@'%%'", limitedUser))
			})
			setup := []string{
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tRows),
				fmt.Sprintf("INSERT INTO `%s` VALUES (1)", tRows),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tEmpty),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tHidden),
				fmt.Sprintf("INSERT INTO `%s` VALUES (1)", tHidden),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tInsert),
				fmt.Sprintf("INSERT INTO `%s` VALUES (1)", tInsert),
				fmt.Sprintf("CREATE VIEW `%s` AS SELECT id FROM `%s`", vNow, tRows),
				fmt.Sprintf("CREATE USER '%s'@'%%' IDENTIFIED BY '%s'", limitedUser, limitedPass),
				fmt.Sprintf("GRANT SELECT ON `sqlm_write_test`.`%s` TO '%s'@'%%'", tRows, limitedUser),
				fmt.Sprintf("GRANT INSERT ON `sqlm_write_test`.`%s` TO '%s'@'%%'", tInsert, limitedUser),
			}
			if target.engine == dto.EngineMariaDB {
				setup = append(setup, fmt.Sprintf("CREATE SEQUENCE `%s`", seqNow))
			}
			for _, stmt := range setup {
				if _, err := rootDB.Exec(stmt); err != nil {
					t.Fatalf("setup %q: %v", stmt, err)
				}
			}

			st := newRealCleanupStack(t)
			rw, rwProxy := realMySQLVerifyConn(t, st, target, "real-"+target.name+"-verify-rw", target.rwUser, target.rwPass)
			tables := []string{tRows, tEmpty, tGone, vNow}
			want := map[string]dto.CleanupVerifyStatus{
				tRows:  dto.VerifyHasVisibleRows,
				tEmpty: dto.VerifyNoVisibleRows,
				tGone:  dto.VerifyTargetMissing,
				vNow:   dto.VerifyKindChanged,
			}
			kinds := map[string]dto.ObjectKind{vNow: dto.ObjectView}
			if target.engine == dto.EngineMariaDB {
				tables = append(tables, seqNow)
				want[seqNow] = dto.VerifyKindChanged
				kinds[seqNow] = dto.ObjectSequence
			}
			got := realVerifyTargets(t, st.schemaSvc, rw.ID, "sqlm_write_test", "", tables)
			t.Logf("rw results=%+v", got)
			assertVerifyStatuses(t, got, want, kinds)
			quoted := func(name string) string { return "`sqlm_write_test`.`" + name + "`" }
			rwStmts := rwProxy.HookStatements()
			reads := rowReadsIn(rwStmts)
			if !reads[quoted(tRows)] || !reads[quoted(tEmpty)] || len(reads) != 2 {
				t.Errorf("only the two tables may be read, read %v (statements %q)", reads, rwStmts)
			}
			for _, name := range []string{vNow, seqNow} {
				if countPrefixed(rwStmts, "SELECT 1 FROM "+quoted(name)) != 0 {
					t.Errorf("%s is no table and must not even be opened, statements %q", name, rwStmts)
				}
			}
			if n := countPrefixed(rwStmts, "START TRANSACTION READ ONLY"); n != len(tables) {
				t.Errorf("want one read-only transaction per table, got %d in %q", n, rwStmts)
			}
			if n := countPrefixed(rwStmts, "ROLLBACK"); n != len(tables) {
				t.Errorf("every check must end its transaction, got %d ROLLBACK in %q", n, rwStmts)
			}

			limited, limitedProxy := realMySQLVerifyConn(t, st, target, "real-"+target.name+"-verify-limited", limitedUser, limitedPass)
			gotLimited := realVerifyTargets(t, st.schemaSvc, limited.ID, "sqlm_write_test", "", []string{tRows, tHidden, tInsert})
			t.Logf("limited results=%+v", gotLimited)
			assertVerifyStatuses(t, gotLimited, map[string]dto.CleanupVerifyStatus{
				tRows:   dto.VerifyHasVisibleRows,
				tHidden: dto.VerifyKindUnconfirmed,
				tInsert: dto.VerifyNoPrivilege,
			}, nil)
			if raw := gotLimited[tInsert].RawDBError; !strings.Contains(raw, "denied") || strings.Contains(raw, "写入") {
				t.Errorf("an unreadable table keeps the server's own error text, got %+v", gotLimited[tInsert])
			}
			if reads := rowReadsIn(limitedProxy.HookStatements()); reads[quoted(tHidden)] || reads[quoted(tInsert)] {
				t.Errorf("an unconfirmed or unreadable name must not be read, read %v", reads)
			}

			var n int
			if err := rootDB.QueryRow(fmt.Sprintf("SELECT (SELECT COUNT(*) FROM `%s`) + (SELECT COUNT(*) FROM `%s`) + (SELECT COUNT(*) FROM `%s`)",
				tRows, tHidden, tInsert)).Scan(&n); err != nil || n != 3 {
				t.Fatalf("the check must not change any table, rows=%d err=%v", n, err)
			}
		})
	}
}

// On real MySQL 8.4 and MariaDB 11.4, the name stays bound to one object for the whole check of a table: a view
// that takes the name before the metadata lock is found under the lock and not read, a rename waits behind the
// lock until its lock_wait_timeout, and a disconnect ends a check that waits for a business lock at once, without
// any later table reaching the server.
func TestRealDBCleanupVerify_MySQLAndMariaDBChangesWhileTheCheckRuns(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	for _, target := range realDBTargets() {
		if target.engine != dto.EngineMySQL && target.engine != dto.EngineMariaDB {
			continue
		}
		target := target
		t.Run(target.name, func(t *testing.T) {
			ctx := context.Background()
			rootDB, suffix := realMySQLVerifySetup(t, target)
			kA, kB, kHeld, kAfter := "vfk_a_"+suffix, "vfk_b_"+suffix, "vfk_held_"+suffix, "vfk_after_"+suffix
			t.Cleanup(func() {
				_, _ = rootDB.Exec(fmt.Sprintf("DROP VIEW IF EXISTS `%s`", kA))
				for _, name := range []string{kA, kA + "_old", kB, kB + "_old", kHeld, kAfter} {
					_, _ = rootDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", name))
				}
			})
			for _, stmt := range []string{
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", kA),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", kB),
				fmt.Sprintf("INSERT INTO `%s` VALUES (1)", kB),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", kHeld),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", kAfter),
			} {
				if _, err := rootDB.Exec(stmt); err != nil {
					t.Fatalf("setup %q: %v", stmt, err)
				}
			}
			// side is a dedicated root session for hooks, so session settings stay on it.
			side, err := rootDB.Conn(ctx)
			if err != nil {
				t.Fatalf("side session: %v", err)
			}
			t.Cleanup(func() { _ = side.Close() })
			run := func(s string) error {
				qCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, err := side.ExecContext(qCtx, s)
				return err
			}
			// Bound metadata-lock waits before the first hook so a regression taking a lock early fails promptly.
			if err := run("SET SESSION lock_wait_timeout = 1"); err != nil {
				t.Fatalf("set lock_wait_timeout: %v", err)
			}
			quoted := func(name string) string { return "`sqlm_write_test`.`" + name + "`" }
			st := newRealCleanupStack(t)

			// 1. Between the kind read and the lock, a view takes the name: the lock opens the view, the kind read
			// under the lock finds it, and no row is read.
			connA, pxA := realMySQLVerifyConn(t, st, target, "real-"+target.name+"-verify-view-takes-name", target.rwUser, target.rwPass)
			pxA.AddHook("SELECT 1 FROM "+quoted(kA)+" LIMIT 0", func() {
				if err := run(fmt.Sprintf("RENAME TABLE `%s` TO `%s_old`", kA, kA)); err != nil {
					t.Errorf("hook rename %s: %v", kA, err)
					return
				}
				if err := run(fmt.Sprintf("CREATE VIEW `%s` AS SELECT 1 AS id", kA)); err != nil {
					t.Errorf("hook create view %s: %v", kA, err)
				}
			})
			gotA := realVerifyTargets(t, st.schemaSvc, connA.ID, "sqlm_write_test", "", []string{kA})
			if fired := pxA.HooksFired(); !fired[1] {
				t.Fatalf("the replacement hook never ran: %v", fired)
			}
			assertVerifyStatuses(t, gotA, map[string]dto.CleanupVerifyStatus{kA: dto.VerifyKindChanged}, map[string]dto.ObjectKind{kA: dto.ObjectView})
			if reads := rowReadsIn(pxA.HookStatements()); len(reads) != 0 {
				t.Fatalf("the view that took the name must not be read, read %v", reads)
			}

			// 2. Under the metadata lock a rename waits until its lock_wait_timeout, and the table is read.
			var renameErr error
			connB, pxB := realMySQLVerifyConn(t, st, target, "real-"+target.name+"-verify-rename-waits", target.rwUser, target.rwPass)
			pxB.AddHook("SELECT 1 FROM "+quoted(kB)+" LIMIT 1", func() {
				renameErr = run(fmt.Sprintf("RENAME TABLE `%s` TO `%s_old`", kB, kB))
			})
			gotB := realVerifyTargets(t, st.schemaSvc, connB.ID, "sqlm_write_test", "", []string{kB})
			var me *mysqldrv.MySQLError
			if !errors.As(renameErr, &me) || me.Number != 1205 {
				t.Fatalf("the rename must wait behind the check's metadata lock until lock_wait_timeout, got %v", renameErr)
			}
			assertVerifyStatuses(t, gotB, map[string]dto.CleanupVerifyStatus{kB: dto.VerifyHasVisibleRows}, nil)
			if err := run(fmt.Sprintf("RENAME TABLE `%s` TO `%s_old`", kB, kB)); err != nil {
				t.Fatalf("the rename must go through once the check ended: %v", err)
			}

			// 3. A business session holds kHeld: the check waits for its metadata lock until the disconnect.
			if err := run(fmt.Sprintf("LOCK TABLES `%s` WRITE", kHeld)); err != nil {
				t.Fatalf("business lock: %v", err)
			}
			t.Cleanup(func() { _ = run("UNLOCK TABLES") })
			connD, pxD := realMySQLVerifyConn(t, st, target, "real-"+target.name+"-verify-disconnect", target.rwUser, target.rwPass)
			tables := []string{kHeld, kAfter}
			prev := realVerifyPreview(t, st.schemaSvc, connD.ID, "sqlm_write_test", "", tables)
			done := make(chan map[string]dto.CleanupVerifyTargetResult, 1)
			go func() { done <- realVerifyRun(t, st.schemaSvc, connD.ID, "sqlm_write_test", "", tables, prev) }()
			waiting := func() bool {
				var n int
				err := rootDB.QueryRow(`SELECT COUNT(*) FROM information_schema.PROCESSLIST
					WHERE STATE LIKE 'Waiting for table metadata lock%' AND INFO LIKE ?`, "%"+kHeld+"%").Scan(&n)
				return err == nil && n > 0
			}
			deadline := time.Now().Add(10 * time.Second)
			for !waiting() {
				if time.Now().After(deadline) {
					t.Fatalf("the check never waited for the held lock")
				}
				time.Sleep(20 * time.Millisecond)
			}
			start := time.Now()
			st.connSvc.Disconnect(connD.ID)
			var gotD map[string]dto.CleanupVerifyTargetResult
			select {
			case gotD = <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("the disconnect did not end the check's lock wait")
			}
			took := time.Since(start)
			t.Logf("the check returned %v after the disconnect: %+v", took, gotD)
			if took > 3*time.Second {
				t.Fatalf("the check must return promptly after the disconnect, took %v", took)
			}
			assertVerifyStatuses(t, gotD, map[string]dto.CleanupVerifyStatus{
				kHeld:  dto.VerifyNotChecked,
				kAfter: dto.VerifyNotChecked,
			}, nil)
			if !gotD[kHeld].Disconnected || !gotD[kAfter].Disconnected {
				t.Fatalf("both unchecked tables must give the disconnect as the reason, got %+v", gotD)
			}
			for _, s := range pxD.HookStatements() {
				if strings.Contains(s, kAfter) {
					t.Fatalf("no statement may name a table after the disconnect, got %q", s)
				}
			}
		})
	}
}

// On a real SQLite file: rows, no rows (the name matched without regard to case, as SQLite does), a missing name,
// and a name that now is a view, which is not read.
func TestRealSQLite_CleanupVerifyTargets(t *testing.T) {
	st := newCleanupTestStack(t, fake.FaultBehavior{})
	dbPath := filepath.Join(t.TempDir(), "verify.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE t_rows (id INTEGER PRIMARY KEY)`,
		`INSERT INTO t_rows VALUES (1)`,
		`CREATE TABLE t_empty (id INTEGER PRIMARY KEY)`,
		`CREATE VIEW v_now AS SELECT id FROM t_rows`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	_ = db.Close()
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-verify",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbPath},
	})
	got := realVerifyTargets(t, st.schemaSvc, conn.ID, "main", "", []string{"t_rows", "T_EMPTY", "t_gone", "v_now"})
	assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{
		"t_rows":  dto.VerifyHasVisibleRows,
		"T_EMPTY": dto.VerifyNoVisibleRows,
		"t_gone":  dto.VerifyTargetMissing,
		"v_now":   dto.VerifyKindChanged,
	}, map[string]dto.ObjectKind{"v_now": dto.ObjectView})
}

// pgCursorFetches must match each FETCH to its declared cursor name and reject unexpected cursor fetches.
func TestPGCursorFetches_RejectsUnexpectedCursor(t *testing.T) {
	stmts := []string{
		`DECLARE hesper_table_check NO SCROLL CURSOR FOR SELECT 1 FROM "s"."t_ok" LIMIT 1`,
		`FETCH 1 FROM hesper_table_check`,
		`FETCH 1 FROM rogue_cursor`,
		`ROLLBACK`,
	}
	fetched, unexpected := pgCursorFetches(stmts)
	if !fetched[`"s"."t_ok"`] || len(fetched) != 1 {
		t.Fatalf("want only t_ok fetched, got %v", fetched)
	}
	if !slices.Equal(unexpected, []string{`FETCH 1 FROM rogue_cursor`}) {
		t.Fatalf("want rogue cursor flagged as unexpected, got %q", unexpected)
	}
}

// On real PostgreSQL 16, MySQL 8.4, MariaDB 11.4 and SQLite 3.54.1, VerifyDropTargets pins the read-only catalog
// lookup to the report's TargetSnapshot, returns results ONLY for the requested targets with accurate kinds, and
// refuses a stale or edited snapshot without querying the new target.
func TestRealDBCleanupVerify_DropTargetsSnapshotPinned(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	t.Run("postgres16", func(t *testing.T) {
		pgTarget, _, schemaName := realPGSetup(t, "cln_dvfy_")
		q := func(name string) string { return schemaName + "." + name }
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("t_stay")),
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("t_unrelated")),
			fmt.Sprintf(`CREATE VIEW %s AS SELECT 1 AS id`, q("v_stay")),
			fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS SELECT 1 AS id WITH NO DATA`, q("mv_unpop")),
			fmt.Sprintf(`CREATE SEQUENCE %s`, q("seq_stay")),
		)
		st := newRealCleanupStack(t)
		conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name:   "real-pg16-drop-verify",
			Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{
				Host: pgTarget.host, Port: pgTarget.port, Username: pgTarget.rwUser, DefaultDatabase: "sqlm_demo",
				TLS: dto.TLSConfig{Mode: "disable"},
			},
			Password: pgTarget.rwPass, UpdatePassword: true,
		})
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName,
			Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t_stay"}},
		})
		if err != nil {
			t.Fatalf("preview drop: %v", err)
		}
		reqTargets := []string{"t_stay", "v_stay", "mv_unpop", "seq_stay", "gone_obj"}
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Targets: reqTargets, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets: %v", err)
		}
		if len(res.Targets) != len(reqTargets) {
			t.Fatalf("must return ONLY the %d requested targets (excluding t_unrelated), got %+v", len(reqTargets), res.Targets)
		}
		got := map[string]dto.DropVerifyTargetResult{}
		for _, r := range res.Targets {
			got[r.Target] = r
		}
		if got["t_stay"].Status != dto.DropVerifyVisible || got["t_stay"].ActualKind != dto.ObjectTable ||
			got["v_stay"].Status != dto.DropVerifyVisible || got["v_stay"].ActualKind != dto.ObjectView ||
			got["mv_unpop"].Status != dto.DropVerifyVisible || got["mv_unpop"].ActualKind != dto.ObjectMatView ||
			got["seq_stay"].Status != dto.DropVerifyVisible || got["seq_stay"].ActualKind != dto.ObjectSequence ||
			got["gone_obj"].Status != dto.DropVerifyNotFound {
			t.Fatalf("unexpected PG drop verify results: %+v", got)
		}
		// Editing the connection invalidates the report snapshot.
		_ = saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			ID: conn.ID, Name: "real-pg16-drop-verify-edited", Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{
				Host: pgTarget.host, Port: pgTarget.port, Username: pgTarget.rwUser, DefaultDatabase: "sqlm_demo",
				TLS: dto.TLSConfig{Mode: "disable"},
			},
			Password: pgTarget.rwPass, UpdatePassword: true,
		})
		_, err = st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Targets: reqTargets, TargetSnapshot: prev.TargetSnapshot,
		})
		assertAppErrorCode(t, err, dto.ErrPlanInvalidated)
	})

	for _, target := range realDBTargets() {
		if target.engine != dto.EngineMySQL && target.engine != dto.EngineMariaDB {
			continue
		}
		target := target
		t.Run(target.name, func(t *testing.T) {
			rootDB, suffix := realMySQLVerifySetup(t, target)
			tStay, tExtra, vStay, sStay, gone := "dv_t_"+suffix, "dv_extra_"+suffix, "dv_v_"+suffix, "dv_s_"+suffix, "dv_gone_"+suffix
			t.Cleanup(func() {
				_, _ = rootDB.Exec(fmt.Sprintf("DROP VIEW IF EXISTS `%s`", vStay))
				if target.engine == dto.EngineMariaDB {
					_, _ = rootDB.Exec(fmt.Sprintf("DROP SEQUENCE IF EXISTS `%s`", sStay))
				}
				_, _ = rootDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tStay))
				_, _ = rootDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tExtra))
			})
			stmts := []string{
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tStay),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tExtra),
				fmt.Sprintf("CREATE VIEW `%s` AS SELECT 1 AS id", vStay),
			}
			reqTargets := []string{tStay, vStay, gone}
			if target.engine == dto.EngineMariaDB {
				stmts = append(stmts, fmt.Sprintf("CREATE SEQUENCE `%s`", sStay))
				reqTargets = []string{tStay, vStay, sStay, gone}
			}
			for _, s := range stmts {
				if _, err := rootDB.Exec(s); err != nil {
					t.Fatalf("setup %q: %v", s, err)
				}
			}
			st := newRealCleanupStack(t)
			conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "real-" + target.name + "-drop-verify",
				Driver: target.engine,
				Params: dto.ConnectionParams{
					Host: target.host, Port: target.port, Username: target.rwUser, DefaultDatabase: "sqlm_write_test",
					TLS: dto.TLSConfig{Mode: "disable"},
				},
				Password: target.rwPass, UpdatePassword: true,
			})
			prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "sqlm_write_test",
				Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: tStay}},
			})
			if err != nil {
				t.Fatalf("preview drop: %v", err)
			}
			res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Targets: reqTargets, TargetSnapshot: prev.TargetSnapshot,
			})
			if err != nil {
				t.Fatalf("VerifyDropTargets: %v", err)
			}
			if len(res.Targets) != len(reqTargets) {
				t.Fatalf("must return only %d requested targets, got %+v", len(reqTargets), res.Targets)
			}
			got := map[string]dto.DropVerifyTargetResult{}
			for _, r := range res.Targets {
				got[r.Target] = r
			}
			if got[tStay].Status != dto.DropVerifyVisible || got[tStay].ActualKind != dto.ObjectTable ||
				got[vStay].Status != dto.DropVerifyVisible || got[vStay].ActualKind != dto.ObjectView ||
				got[gone].Status != dto.DropVerifyNotFound {
				t.Fatalf("unexpected %s drop verify results: %+v", target.name, got)
			}
			if target.engine == dto.EngineMariaDB && (got[sStay].Status != dto.DropVerifyVisible || got[sStay].ActualKind != dto.ObjectSequence) {
				t.Fatalf("MariaDB sequence must be visible, got %+v", got[sStay])
			}
		})
	}

	t.Run("sqlite", func(t *testing.T) {
		st := newCleanupTestStack(t, fake.FaultBehavior{})
		dbPath := filepath.Join(t.TempDir(), "drop_verify.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		for _, s := range []string{
			`CREATE TABLE t_stay (id INTEGER PRIMARY KEY)`,
			`CREATE TABLE t_extra (id INTEGER PRIMARY KEY)`,
			`CREATE VIEW v_stay AS SELECT 1 AS id`,
			`CREATE INDEX idx_taken ON t_stay (id)`,
		} {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("setup %q: %v", s, err)
			}
		}
		_ = db.Close()
		conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name:   "sqlite-drop-verify",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: dbPath},
		})
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "MAIN",
			Objects: []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t_stay"}},
		})
		if err != nil {
			t.Fatalf("preview drop: %v", err)
		}
		res, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID: conn.ID, Database: "MAIN", Targets: []string{"T_STAY", "v_stay", "idx_taken", "gone_obj"}, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets sqlite: %v", err)
		}
		if len(res.Targets) != 4 ||
			res.Targets[0].Status != dto.DropVerifyVisible || res.Targets[0].ActualKind != dto.ObjectTable ||
			res.Targets[1].Status != dto.DropVerifyVisible || res.Targets[1].ActualKind != dto.ObjectView ||
			res.Targets[2].Status != dto.DropVerifyVisible || res.Targets[2].ActualKind != "" ||
			res.Targets[3].Status != dto.DropVerifyNotFound {
			t.Fatalf("unexpected SQLite drop verify results: %+v", res.Targets)
		}
	})
}
