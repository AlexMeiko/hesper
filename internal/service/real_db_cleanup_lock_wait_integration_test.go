package service_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"hesper/internal/dto"
)

// On a real PostgreSQL 16, a cleanup waits for a lock another session holds at most for the lock wait cap of its
// transaction: 5 seconds, or the shorter non-zero lock_timeout its session already has. A wait the cap ends is
// reported as "等待数据库锁超时" with the 55P03 of the server, the step's transaction is rolled back, and a
// continue-on-error batch goes on. The cap belongs to the cleanup's transaction: no other connection's setting
// changes.
func TestRealDBCleanup_PostgresLockWaitCap(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_pglk_")
	q := func(name string) string { return schemaName + "." + name }
	exec := func(conn *pgx.Conn, stmt string) {
		t.Helper()
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatalf("%q: %v", stmt, err)
		}
	}
	showLockTimeout := func(conn *pgx.Conn) string {
		t.Helper()
		var v string
		if err := conn.QueryRow(ctx, "SHOW lock_timeout").Scan(&v); err != nil {
			t.Fatalf("SHOW lock_timeout: %v", err)
		}
		return v
	}
	dsn := func(user, pass string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%d/sqlm_demo?sslmode=disable", user, pass, pgTarget.host, pgTarget.port)
	}
	business, err := pgx.Connect(ctx, dsn("postgres", "sqlm_pg_pw"))
	if err != nil {
		t.Fatalf("connect business session: %v", err)
	}
	t.Cleanup(func() { _ = business.Close(context.Background()) })
	businessSetting := showLockTimeout(business)

	// A login role whose sessions already wait at most one second. It owns lk_t4 so it may drop it.
	role := "cln_lk_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	rolePass := role + "_pw"
	exec(adminConn, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, role, rolePass))
	t.Cleanup(func() {
		for _, s := range []string{fmt.Sprintf(`DROP OWNED BY %s`, role), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, role)} {
			if _, err := adminConn.Exec(context.Background(), s); err != nil {
				t.Errorf("cleanup %q: %v", s, err)
			}
		}
	})
	for _, s := range []string{
		fmt.Sprintf(`ALTER ROLE %s SET lock_timeout = '1s'`, role),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schemaName, role),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("lk_t3")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1), (2)`, q("lk_t3")),
		fmt.Sprintf(`GRANT SELECT, TRUNCATE ON %s TO %s`, q("lk_t3"), role),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("lk_t4")),
		fmt.Sprintf(`ALTER TABLE %s OWNER TO %s`, q("lk_t4"), role),
	} {
		exec(adminConn, s)
	}
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("lk_t1")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1)`, q("lk_t1")),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("lk_t2")),
	)

	st := newRealCleanupStack(t)
	connAs := func(name, user, pass string) dto.ConnectionDTO {
		return saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name:   name,
			Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{
				Host: pgTarget.host, Port: pgTarget.port, Username: user, DefaultDatabase: "sqlm_demo", TLS: dto.TLSConfig{Mode: "disable"},
			},
			Password:       pass,
			UpdatePassword: true,
		})
	}
	rwConn := connAs("real-pg16-lock-wait-rw", pgTarget.rwUser, pgTarget.rwPass)
	roleConn := connAs("real-pg16-lock-wait-role", role, rolePass)
	// holdLock opens a business transaction that holds lockStmt until the returned release runs. A watchdog
	// releases it after 20 seconds, so a cleanup that never gives up waiting fails the timing checks below
	// instead of hanging the test.
	holdLock := func(lockStmt string) func() {
		t.Helper()
		tx, err := business.Begin(ctx)
		if err != nil {
			t.Fatalf("begin business transaction: %v", err)
		}
		if _, err := tx.Exec(ctx, lockStmt); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%q: %v", lockStmt, err)
		}
		var once sync.Once
		rollback := func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
		watchdog := time.AfterFunc(20*time.Second, rollback)
		release := func() {
			watchdog.Stop()
			rollback()
		}
		t.Cleanup(release)
		return release
	}
	timed := func(run func() (dto.MigrationReport, error)) (dto.MigrationReport, time.Duration) {
		t.Helper()
		start := time.Now()
		rep, err := run()
		if err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		return rep, time.Since(start)
	}
	drop := func(conn dto.ConnectionDTO, objs []dto.ObjectRef) (dto.MigrationReport, error) {
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Objects: objs, ContinueOnError: true,
		})
		if err != nil {
			return dto.MigrationReport{}, err
		}
		return st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Objects: objs, ContinueOnError: true, TargetSnapshot: prev.TargetSnapshot,
		})
	}
	truncate := func(conn dto.ConnectionDTO, tables []string) (dto.MigrationReport, error) {
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Tables: tables,
		})
		if err != nil {
			return dto.MigrationReport{}, err
		}
		return st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Tables: tables, TargetSnapshot: prev.TargetSnapshot,
		})
	}
	wantTimedOut := func(label string, res dto.MigrationStepResult, limit string, what string) {
		t.Helper()
		if res.Outcome != dto.StepFailed || res.ErrorCode != dto.ErrLockTimeout ||
			!strings.Contains(res.RawDBError, "等待数据库锁超时 (上限 "+limit+")：") || !strings.Contains(res.RawDBError, what) ||
			!strings.Contains(res.RawDBError, "55P03") {
			t.Fatalf("%s: want a lock wait timeout at %s keeping 55P03, got %+v", label, limit, res)
		}
	}
	count := func(name string) int {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, `SELECT COUNT(*) FROM `+q(name)).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		return n
	}
	exists := func(name string) bool {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, schemaName, name).Scan(&n); err != nil {
			t.Fatalf("check %s: %v", name, err)
		}
		return n == 1
	}

	// 1. A business transaction holds lk_t1. Its session has no lock_timeout, so the DROP step waits for its lock
	// 5 seconds, rolls back and reports the timeout; continuing on error, the independent lk_t2 is dropped.
	release := holdLock(fmt.Sprintf(`LOCK TABLE %s IN ACCESS EXCLUSIVE MODE`, q("lk_t1")))
	rep1, took1 := timed(func() (dto.MigrationReport, error) {
		return drop(rwConn, []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "lk_t1"}, {Kind: dto.ObjectTable, Name: "lk_t2"}})
	})
	release()
	t.Logf("DROP under the 5 second cap took %v: %+v", took1, rep1.StepResults)
	if rep1.OverallStatus != "partial_applied" || rep1.StepResults[1].Outcome != dto.StepApplied {
		t.Fatalf("want lk_t1 timed out and lk_t2 dropped, got %+v", rep1)
	}
	wantTimedOut("DROP under the 5 second cap", rep1.StepResults[0], "5 秒", "删除前未能锁定 lk_t1，为避免删错对象没有发出 DROP 语句")
	if took1 < 4500*time.Millisecond || took1 > 15*time.Second {
		t.Fatalf("the DROP must end at the 5 second cap, took %v", took1)
	}
	if !exists("lk_t1") || count("lk_t1") != 1 || exists("lk_t2") {
		t.Fatalf("lk_t1 must keep its row and lk_t2 be gone")
	}

	// 2. The role's sessions wait at most 1 second, shorter than the cap: the TRUNCATE ends there and its
	// transaction rolls back, so the rows stay.
	release = holdLock(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, q("lk_t3")))
	rep2, took2 := timed(func() (dto.MigrationReport, error) { return truncate(roleConn, []string{"lk_t3"}) })
	release()
	t.Logf("TRUNCATE under the role's 1 second lock_timeout took %v: %+v", took2, rep2.StepResults)
	if rep2.OverallStatus != "failed" || rep2.RequireInspectDDL {
		t.Fatalf("a TRUNCATE whose lock wait timed out is a definite failure, got %+v", rep2)
	}
	wantTimedOut("TRUNCATE under 1 second", rep2.StepResults[0], "1 秒", "TRUNCATE 语句没有执行完，整步已回滚，没有清空任何表")
	if took2 < 800*time.Millisecond || took2 > 4*time.Second {
		t.Fatalf("the TRUNCATE must end at the role's 1 second lock_timeout, took %v", took2)
	}
	if got := count("lk_t3"); got != 2 {
		t.Fatalf("the rows must stay after the rolled-back TRUNCATE, got %d", got)
	}

	// 3. The same shorter value bounds a DROP of the role.
	release = holdLock(fmt.Sprintf(`LOCK TABLE %s IN ACCESS EXCLUSIVE MODE`, q("lk_t4")))
	rep3, took3 := timed(func() (dto.MigrationReport, error) {
		return drop(roleConn, []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "lk_t4"}})
	})
	release()
	wantTimedOut("DROP under 1 second", rep3.StepResults[0], "1 秒", "删除前未能锁定 lk_t4")
	if took3 < 800*time.Millisecond || took3 > 4*time.Second {
		t.Fatalf("the DROP must end at the role's 1 second lock_timeout, took %v", took3)
	}
	if !exists("lk_t4") {
		t.Fatalf("lk_t4 must remain")
	}

	// 4. Without a competing lock both now go through, and no other connection's setting changed.
	if rep, _ := timed(func() (dto.MigrationReport, error) { return truncate(roleConn, []string{"lk_t3"}) }); rep.OverallStatus != "succeeded" || count("lk_t3") != 0 {
		t.Fatalf("an uncontended TRUNCATE must succeed, got %+v", rep)
	}
	if got := showLockTimeout(business); got != businessSetting {
		t.Fatalf("the business session's lock_timeout must stay %q, got %q", businessSetting, got)
	}
	fresh, err := pgx.Connect(ctx, dsn(role, rolePass))
	if err != nil {
		t.Fatalf("connect as %s: %v", role, err)
	}
	defer func() { _ = fresh.Close(context.Background()) }()
	if got := showLockTimeout(fresh); got != "1s" {
		t.Fatalf("a new session of the role must keep its own lock_timeout 1s, got %q", got)
	}
}

// On a real PostgreSQL 16, COMMIT itself can wait for a lock: a DROP or TRUNCATE whose trigger queued a deferred
// foreign key check runs that check at COMMIT, and the check waits for a parent row a business transaction holds
// FOR UPDATE. The step's lock wait cap ends that wait too, the server rejects COMMIT, and the step reports a lock
// wait timeout with the server's 55P03 and the cap in force; nothing took effect. Without the business lock the
// same chain commits.
func TestRealDBCleanup_PostgresLockWaitAtCommit(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_pglc_")
	q := func(name string) string { return schemaName + "." + name }
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	role, rolePass := "cln_lc_"+suffix, "cln_lc_"+suffix+"_pw"
	eventTrigger := "cln_lc_evt_" + suffix
	exec := func(stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := adminConn.Exec(ctx, s); err != nil {
				t.Fatalf("%q: %v", s, err)
			}
		}
	}
	exec(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, role, rolePass))
	t.Cleanup(func() {
		for _, s := range []string{fmt.Sprintf(`DROP OWNED BY %s`, role), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, role)} {
			if _, err := adminConn.Exec(context.Background(), s); err != nil {
				t.Errorf("cleanup %q: %v", s, err)
			}
		}
	})
	exec(
		fmt.Sprintf(`ALTER ROLE %s SET lock_timeout = '1s'`, role),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schemaName, role),
		fmt.Sprintf(`CREATE TABLE %s (id INT PRIMARY KEY)`, q("lc_parent")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1)`, q("lc_parent")),
		fmt.Sprintf(`CREATE TABLE %s (what TEXT, parent_id INT REFERENCES %s (id) DEFERRABLE INITIALLY DEFERRED)`, q("lc_log"), q("lc_parent")),
		// Both triggers log into lc_log, and each insert queues a deferred check of its parent row for COMMIT.
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS event_trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
			BEGIN
				IF EXISTS (SELECT 1 FROM pg_catalog.pg_event_trigger_dropped_objects() d
				           WHERE d.schema_name = '%s' AND d.object_type = 'table') THEN
					INSERT INTO %s VALUES ('drop', 1);
				END IF;
			END $$`, q("lc_log_drop"), schemaName, q("lc_log")),
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
			BEGIN INSERT INTO %s VALUES ('truncate', 1); RETURN NULL; END $$`, q("lc_log_truncate"), q("lc_log")),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("lc_drop")),
		fmt.Sprintf(`ALTER TABLE %s OWNER TO %s`, q("lc_drop"), role),
		fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("lc_trunc")),
		fmt.Sprintf(`INSERT INTO %s VALUES (1), (2)`, q("lc_trunc")),
		fmt.Sprintf(`ALTER TABLE %s OWNER TO %s`, q("lc_trunc"), role),
		fmt.Sprintf(`CREATE TRIGGER lc_trunc_log AFTER TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION %s()`, q("lc_trunc"), q("lc_log_truncate")),
		fmt.Sprintf(`CREATE EVENT TRIGGER %s ON sql_drop EXECUTE FUNCTION %s()`, eventTrigger, q("lc_log_drop")),
	)
	// An event trigger fires database-wide: drop it before anything else is cleaned up.
	t.Cleanup(func() {
		if _, err := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP EVENT TRIGGER IF EXISTS %s`, eventTrigger)); err != nil {
			t.Errorf("drop event trigger: %v", err)
		}
	})

	business, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect business session: %v", err)
	}
	t.Cleanup(func() { _ = business.Close(context.Background()) })
	holdParentRow := func() func() {
		t.Helper()
		tx, err := business.Begin(ctx)
		if err != nil {
			t.Fatalf("begin business transaction: %v", err)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE id = 1 FOR UPDATE`, q("lc_parent"))); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("lock the parent row: %v", err)
		}
		var once sync.Once
		rollback := func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
		watchdog := time.AfterFunc(20*time.Second, rollback)
		release := func() {
			watchdog.Stop()
			rollback()
		}
		t.Cleanup(release)
		return release
	}
	count := func(query string) int {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, query).Scan(&n); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		return n
	}

	st := newRealCleanupStack(t)
	conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-lock-wait-commit",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host: pgTarget.host, Port: pgTarget.port, Username: role, DefaultDatabase: "sqlm_demo", TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       rolePass,
		UpdatePassword: true,
	})
	drop := func() (dto.MigrationReport, time.Duration) {
		t.Helper()
		objs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "lc_drop"}}
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Objects: objs,
		})
		if err != nil {
			t.Fatalf("preview drop: %v", err)
		}
		start := time.Now()
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Objects: objs, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("DropObjects: %v", err)
		}
		return rep, time.Since(start)
	}
	truncate := func() (dto.MigrationReport, time.Duration) {
		t.Helper()
		tables := []string{"lc_trunc"}
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionTruncate, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Tables: tables,
		})
		if err != nil {
			t.Fatalf("preview truncate: %v", err)
		}
		start := time.Now()
		rep, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Tables: tables, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("TruncateTables: %v", err)
		}
		return rep, time.Since(start)
	}
	wantCommitTimedOut := func(label string, rep dto.MigrationReport, took time.Duration, undone string) {
		t.Helper()
		res := rep.StepResults[0]
		t.Logf("%s took %v: %+v", label, took, res)
		if rep.OverallStatus != "failed" || rep.RequireInspectDDL || res.Outcome != dto.StepFailed || res.ErrorCode != dto.ErrLockTimeout ||
			!strings.Contains(res.RawDBError, "等待数据库锁超时 (上限 1 秒)：服务端拒绝了 COMMIT，整步已回滚，"+undone) ||
			!strings.Contains(res.RawDBError, "55P03") {
			t.Fatalf("%s: want COMMIT rejected at the 1 second cap keeping 55P03, got %+v", label, rep)
		}
		if took < 800*time.Millisecond || took > 4*time.Second {
			t.Fatalf("%s: COMMIT must wait for the cap of 1 second, took %v", label, took)
		}
	}
	logRows := func() int { return count(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, q("lc_log"))) }
	dropTableLeft := func() int {
		return count(fmt.Sprintf(`SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = '%s' AND c.relname = 'lc_drop'`, schemaName))
	}

	release := holdParentRow()
	rep, took := drop()
	release()
	wantCommitTimedOut("DROP", rep, took, "没有删除任何对象")
	if dropTableLeft() != 1 || logRows() != 0 {
		t.Fatalf("the rejected COMMIT must leave the table and log nothing, table=%d log=%d", dropTableLeft(), logRows())
	}

	release = holdParentRow()
	rep, took = truncate()
	release()
	wantCommitTimedOut("TRUNCATE", rep, took, "没有清空任何表")
	if got := count(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, q("lc_trunc"))); got != 2 || logRows() != 0 {
		t.Fatalf("the rejected COMMIT must keep the rows and log nothing, rows=%d log=%d", got, logRows())
	}

	// Control: without the business lock the deferred checks pass at COMMIT and both steps commit.
	if rep, _ := truncate(); rep.OverallStatus != "succeeded" {
		t.Fatalf("an uncontended TRUNCATE must commit, got %+v", rep)
	}
	if rep, _ := drop(); rep.OverallStatus != "succeeded" {
		t.Fatalf("an uncontended DROP must commit, got %+v", rep)
	}
	if got := logRows(); got != 2 || dropTableLeft() != 0 {
		t.Fatalf("both triggers must have logged once each and the table be gone, log=%d table=%d", got, dropTableLeft())
	}
}
