package service_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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

// pgCursorFetches walks the statements of PostgreSQL checks and returns the targets whose cursor was fetched
// from, keyed by the quoted target the cursor was declared for. A FETCH counts for the cursor declared last in
// the same transaction.
func pgCursorFetches(stmts []string) map[string]bool {
	const declare = "DECLARE hesper_table_check NO SCROLL CURSOR FOR SELECT 1 FROM "
	out := make(map[string]bool)
	current := ""
	for _, s := range stmts {
		switch {
		case strings.HasPrefix(s, declare):
			current = strings.TrimSuffix(strings.TrimPrefix(s, declare), " LIMIT 1")
		case strings.HasPrefix(s, "FETCH") && current != "":
			out[current] = true
		case strings.HasPrefix(s, "ROLLBACK"):
			current = ""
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
	tables := []string{"t_rows", "t_empty", "t_gone", "v_now", "mv_now", "seq_now", "t_locked", "t_rls", "t_part"}
	got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", schemaName, tables)
	t.Logf("schema=%s results=%+v", schemaName, got)
	assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{
		"t_rows":   dto.VerifyHasVisibleRows,
		"t_empty":  dto.VerifyNoVisibleRows,
		"t_gone":   dto.VerifyTargetMissing,
		"v_now":    dto.VerifyKindChanged,
		"mv_now":   dto.VerifyKindChanged,
		"seq_now":  dto.VerifyKindChanged,
		"t_locked": dto.VerifyNoPrivilege,
		"t_rls":    dto.VerifyNoVisibleRows,
		"t_part":   dto.VerifyHasVisibleRows,
	}, map[string]dto.ObjectKind{
		"v_now":   dto.ObjectView,
		"mv_now":  dto.ObjectMatView,
		"seq_now": dto.ObjectSequence,
	})
	if raw := got["t_locked"].RawDBError; !strings.Contains(raw, "permission denied") || !strings.Contains(raw, "42501") ||
		strings.Contains(raw, "写入") {
		t.Errorf("an unreadable table keeps the server's own error text, got %+v", got["t_locked"])
	}

	stmts := px.HookStatements()
	quoted := func(name string) string { return fmt.Sprintf(`"%s"."%s"`, schemaName, name) }
	fetched := pgCursorFetches(stmts)
	for _, name := range []string{"t_rows", "t_empty", "t_rls", "t_part"} {
		if !fetched[quoted(name)] {
			t.Errorf("table %s must be fetched once confirmed, statements %q", name, stmts)
		}
	}
	// The table the account may not read is refused when its cursor is declared, before any fetch.
	for _, name := range []string{"t_gone", "v_now", "mv_now", "seq_now", "t_locked"} {
		if fetched[quoted(name)] {
			t.Errorf("%s must not be fetched from, statements %q", name, stmts)
		}
	}
	if countPrefixed(stmts, "SELECT 1 FROM ") != 0 {
		t.Errorf("rows are only read through the bound cursor, never by name, statements %q", stmts)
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
	// side runs a statement on its own session from inside a proxy hook, where it may only report errors.
	side := func() func(string) error {
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
		if err != nil {
			t.Fatalf("connect side session: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return func(s string) error {
			_, err := c.Exec(context.Background(), s)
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

	t.Run("a view takes the name before the cursor is declared", func(t *testing.T) {
		admin(
			fmt.Sprintf(`CREATE TABLE %s.ka (id INT)`, base),
			fmt.Sprintf(`INSERT INTO %s.ka VALUES (1)`, base),
			fmt.Sprintf(`GRANT SELECT ON %s.ka TO %s`, base, pgTarget.rwUser),
		)
		run := side()
		conn, px := realPGVerifyConn(t, st, pgTarget, "real-pg16-verify-view-takes-name")
		px.AddHook("DECLARE", func() {
			for _, s := range append([]string{fmt.Sprintf(`ALTER TABLE %s.ka RENAME TO ka_old`, base)}, pgBoomView(base, "ka", pgTarget.rwUser)...) {
				if err := run(s); err != nil {
					t.Errorf("hook %q: %v", s, err)
				}
			}
		})
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", base, []string{"ka"})
		if fired := px.HooksFired(); !fired[1] {
			t.Fatalf("the replacement hook never ran: %v", fired)
		}
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"ka": dto.VerifyKindChanged}, map[string]dto.ObjectKind{"ka": dto.ObjectView})
		noError(t, got, "ka")
		if fetched := pgCursorFetches(px.HookStatements()); len(fetched) != 0 {
			t.Fatalf("the view that took the name must not be fetched from, fetched %v", fetched)
		}
	})

	t.Run("a rename waits behind the cursor's lock", func(t *testing.T) {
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
		// The cursor is bound to sch.kc; then the schema name leads to the other schema, whose kc is a view.
		px.AddHook("SELECT c.relname::text", swapSchemas(run, sch, other))
		got := realVerifyTargets(t, st.schemaSvc, conn.ID, "sqlm_demo", sch, []string{"kc"})
		if fired := px.HooksFired(); !fired[1] {
			t.Fatalf("the schema swap hook never ran: %v", fired)
		}
		assertVerifyStatuses(t, got, map[string]dto.CleanupVerifyStatus{"kc": dto.VerifySchemaChanged}, nil)
		noError(t, got, "kc")
		if fetched := pgCursorFetches(px.HookStatements()); len(fetched) != 0 {
			t.Fatalf("nothing may be fetched once the bound object cannot be confirmed, fetched %v", fetched)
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
