package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// On a real PostgreSQL 16 both "lock not available" errors carry SQLSTATE 55P03. Only the one the lock timeout
// raised is a lock wait that timed out; a NOWAIT refusal is not, whatever language the server writes in.
func TestIsLockTimeoutTellsALockTimeoutFromANowaitRefusal(t *testing.T) {
	host, port := dialRealPGOrSkip(t)
	ctx := context.Background()
	dsn := fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", host, port)
	connect := func() *pgx.Conn {
		t.Helper()
		c, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect pg: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	// Cleanups run last-in first-out: the table is dropped after both sessions are closed.
	admin, holder, waiter := connect(), connect(), connect()
	table := "public.hesper_lk_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := admin.Exec(ctx, "CREATE TABLE "+table+" (id INT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP TABLE IF EXISTS "+table) })
	holding, err := holder.Begin(ctx)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	defer func() { _ = holding.Rollback(context.Background()) }()
	if _, err := holding.Exec(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("hold the lock: %v", err)
	}
	tryLock := func(setup, lock string) error {
		t.Helper()
		tx, err := waiter.Begin(ctx)
		if err != nil {
			t.Fatalf("begin waiter: %v", err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if setup != "" {
			if _, err := tx.Exec(ctx, setup); err != nil {
				t.Fatalf("%q: %v", setup, err)
			}
		}
		_, err = tx.Exec(ctx, lock)
		return err
	}
	nowait := tryLock("", "LOCK TABLE "+table+" IN ACCESS SHARE MODE NOWAIT")
	timedOut := tryLock("SET LOCAL lock_timeout = '100ms'", "LOCK TABLE "+table+" IN ACCESS SHARE MODE")
	for label, err := range map[string]error{"NOWAIT": nowait, "lock_timeout": timedOut} {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("%s: want SQLSTATE 55P03, got %v", label, err)
		}
	}
	if isLockTimeout(nowait) {
		t.Fatalf("a NOWAIT refusal must not count as a lock timeout: %v", nowait)
	}
	if !isLockTimeout(timedOut) {
		t.Fatalf("a wait ended by lock_timeout must count as a lock timeout: %v", timedOut)
	}
}

// The cap applies to the transaction only: inside it lock_timeout is 5 seconds, or the session's own value when
// that is shorter and not zero, and once the transaction ends the session's value is back.
func TestCapLockWaitKeepsAShorterSessionValueForTheTransactionOnly(t *testing.T) {
	host, port := dialRealPGOrSkip(t)
	ctx := context.Background()
	raw, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", host, port))
	if err != nil {
		t.Fatalf("connect pg: %v", err)
	}
	defer func() { _ = raw.Close(context.Background()) }()
	c := &Conn{conn: raw}
	show := func() string {
		t.Helper()
		var v string
		if err := raw.QueryRow(ctx, "SHOW lock_timeout").Scan(&v); err != nil {
			t.Fatalf("SHOW lock_timeout: %v", err)
		}
		return v
	}
	for i, tc := range []struct {
		session    string
		want       time.Duration
		wantInside string
	}{
		{"0", 5 * time.Second, "5s"},
		{"1s", time.Second, "1s"},
		{"10s", 5 * time.Second, "5s"},
		{"250ms", 250 * time.Millisecond, "250ms"},
	} {
		if _, err := raw.Exec(ctx, "SET lock_timeout = '"+tc.session+"'"); err != nil {
			t.Fatalf("set session lock_timeout: %v", err)
		}
		before := show()
		if _, err := raw.Exec(ctx, "BEGIN"); err != nil {
			t.Fatalf("begin: %v", err)
		}
		got, err := c.capLockWait(ctx)
		if err != nil {
			t.Fatalf("session %s: capLockWait: %v", tc.session, err)
		}
		inside := show()
		end := "COMMIT"
		if i%2 == 1 {
			end = "ROLLBACK"
		}
		if _, err := raw.Exec(ctx, end); err != nil {
			t.Fatalf("%s: %v", end, err)
		}
		if got != tc.want || inside != tc.wantInside {
			t.Fatalf("session %s: cap %v (lock_timeout %q), want %v (%q)", tc.session, got, inside, tc.want, tc.wantInside)
		}
		if after := show(); after != before {
			t.Fatalf("session %s: after %s lock_timeout is %q, want the session's %q back", tc.session, end, after, before)
		}
	}
}

// An empty guards list is refused before anything reaches the server: no BEGIN, no read, no DROP, and the
// connection is left outside any transaction. Candidates alone do not make a step guarded. The fake driver
// refuses it the same way (see the fake package tests).
func TestExecGuardedDropRejectsEmptyGuardsBeforeAnySQL(t *testing.T) {
	host, port := dialRealPGOrSkip(t)
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", host, port))
	if err != nil {
		t.Fatalf("parse pg config: %v", err)
	}
	tracer := &sqlRecorder{}
	cfg.Tracer = tracer
	raw, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect pg for Conn: %v", err)
	}
	defer func() { _ = raw.Close(context.Background()) }()
	c := &Conn{conn: raw}
	tracer.reset()
	stmt := driver.BoundStatement{SQL: `DROP SEQUENCE "public"."hesper_never_dropped"`}
	for _, candidates := range [][]driver.RelationGuard{nil, {{Name: "hesper_never_dropped", Kind: dto.ObjectSequence, OID: 1}}} {
		res, err := c.ExecGuardedDrop(ctx, "public", nil, candidates, stmt)
		var gdErr *driver.GuardedDropError
		if !errors.As(err, &gdErr) || gdErr.Phase != driver.GuardedDropBeforeDrop {
			t.Fatalf("candidates %+v: want a GuardedDropBeforeDrop error, got %v", candidates, err)
		}
		if len(res.Cascaded) != 0 {
			t.Fatalf("a refused step proves nothing, got %+v", res)
		}
	}
	if calls := tracer.calls(); len(calls) != 0 {
		t.Fatalf("nothing may be sent for an empty guards list, sent %q", calls)
	}
	if status := raw.PgConn().TxStatus(); status != 'I' {
		t.Fatalf("the connection must stay outside a transaction, status %q", status)
	}
}

func TestCommitTagRolledBack(t *testing.T) {
	for tag, want := range map[string]bool{"COMMIT": false, "ROLLBACK": true, "rollback": true, "": false} {
		if got := commitTagRolledBack(pgconn.NewCommandTag(tag)); got != want {
			t.Fatalf("commitTagRolledBack(%q) = %v, want %v", tag, got, want)
		}
	}
}

// sqlRecorder is a pgx.QueryTracer that records the SQL of every statement the connection sends.
type sqlRecorder struct {
	mu  sync.Mutex
	sql []string
}

func (r *sqlRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	r.sql = append(r.sql, data.SQL)
	r.mu.Unlock()
	return ctx
}

func (r *sqlRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *sqlRecorder) reset() {
	r.mu.Lock()
	r.sql = nil
	r.mu.Unlock()
}

func (r *sqlRecorder) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sql...)
}

// dialRealPGOrSkip returns the PG 16 host and port if reachable; otherwise it fails under
// HESPER_REQUIRE_REAL_DB=1 and skips otherwise.
func dialRealPGOrSkip(t *testing.T) (string, int) {
	t.Helper()
	host := "127.0.0.1"
	port := 15432
	if h := os.Getenv("HESPER_TEST_PG_HOST"); h != "" {
		host = h
	}
	if p := os.Getenv("HESPER_TEST_PG_PORT"); p != "" {
		if v, err := strconv.Atoi(p); err == nil {
			port = v
		}
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		if os.Getenv("HESPER_REQUIRE_REAL_DB") == "1" {
			t.Fatalf("real PostgreSQL 16 not reachable at %s:%d (HESPER_REQUIRE_REAL_DB=1): %v", host, port, err)
		}
		t.Skipf("real PostgreSQL 16 not reachable at %s:%d: %v", host, port, err)
	}
	_ = c.Close()
	return host, port
}

// TestGuardedIdentitiesReturnsRelationAndSchemaInOneCall guards the contract the r11 fix rests on: a single
// guardedIdentities call returns, for each name, both the relation identity (OID and kind) and the identity of
// the pg_namespace row it was resolved in (OID and xmin), all from one query and one snapshot. If a later change
// split this back into separate relation and schema reads, a name that changes owner between the two reads could
// pair the real relation with a schema that took over the name. The assertion holds the one-call-two-identities
// shape so that regression is caught directly, independent of any swap timing.
func TestGuardedIdentitiesReturnsRelationAndSchemaInOneCall(t *testing.T) {
	host, port := dialRealPGOrSkip(t)
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", host, port))
	if err != nil {
		t.Fatalf("connect pg superuser: %v", err)
	}
	// Cleanups run last-in first-out and only after the test function and its defers return. Closing the
	// connection is registered first, so it runs last, after the schema drop registered below has used it.
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	schema := "gi_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	mustExec := func(q string) {
		t.Helper()
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	mustExec(fmt.Sprintf("CREATE SCHEMA %s", schema))
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", schema)); err != nil {
			t.Errorf("cleanup DROP SCHEMA %s failed: %v", schema, err)
		}
	})
	mustExec(fmt.Sprintf("CREATE TABLE %s.t (id INT)", schema))
	mustExec(fmt.Sprintf("CREATE VIEW %s.v AS SELECT 1 AS id", schema))

	var oidT, oidV, nspOID int64
	var nspXmin string
	if err := admin.QueryRow(ctx, fmt.Sprintf("SELECT '%s.t'::regclass::oid::bigint", schema)).Scan(&oidT); err != nil {
		t.Fatalf("oid t: %v", err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf("SELECT '%s.v'::regclass::oid::bigint", schema)).Scan(&oidV); err != nil {
		t.Fatalf("oid v: %v", err)
	}
	if err := admin.QueryRow(ctx, "SELECT oid::bigint, xmin::text FROM pg_namespace WHERE nspname = $1", schema).Scan(&nspOID, &nspXmin); err != nil {
		t.Fatalf("nsp identity: %v", err)
	}

	cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", host, port))
	if err != nil {
		t.Fatalf("parse pg config: %v", err)
	}
	tracer := &sqlRecorder{}
	cfg.Tracer = tracer
	raw, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect pg for Conn: %v", err)
	}
	defer func() { _ = raw.Close(context.Background()) }()
	c := &Conn{conn: raw}
	tracer.reset()
	got, err := c.guardedIdentities(ctx, schema, []string{"t", "v"})
	if err != nil {
		t.Fatalf("guardedIdentities: %v", err)
	}
	// SQL-call contract: exactly one statement, and it returns both the relation and the schema identity.
	calls := tracer.calls()
	if len(calls) != 1 {
		t.Fatalf("guardedIdentities must issue exactly one SQL statement, issued %d: %q", len(calls), calls)
	}
	upper := strings.ToUpper(calls[0])
	for _, col := range []string{"C.OID", "C.RELKIND", "N.OID", "N.XMIN"} {
		if !strings.Contains(upper, col) {
			t.Fatalf("the single identity statement must select %s, got %q", col, calls[0])
		}
	}
	for name, want := range map[string]struct {
		oid  int64
		kind dto.ObjectKind
	}{"t": {oidT, dto.ObjectTable}, "v": {oidV, dto.ObjectView}} {
		gi, ok := got[name]
		if !ok {
			t.Fatalf("%s missing from guardedIdentities result", name)
		}
		if gi.relation.OID != want.oid || gi.relation.Kind != want.kind {
			t.Fatalf("%s relation = {%d,%s}, want {%d,%s}", name, gi.relation.OID, gi.relation.Kind, want.oid, want.kind)
		}
		if gi.namespace.oid != nspOID || gi.namespace.xmin != nspXmin {
			t.Fatalf("%s namespace = {%d,%s}, want {%d,%s}: one call must also return the schema identity",
				name, gi.namespace.oid, gi.namespace.xmin, nspOID, nspXmin)
		}
	}
}
