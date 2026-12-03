package service_test

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"hesper/internal/dto"
)

// On a real PostgreSQL 16: which selected targets a step may count as removed by an earlier step. Only a step
// whose own transaction locked and checked the target before its DROP, saw the original OID gone after it, and
// got COMMIT confirmed may be named as the one that removed it. A target replaced or dropped by another session
// before that step stops the step before its DROP; a rolled-back step or a COMMIT without an answer records
// nothing for later steps.
func TestRealDBCleanup_PostgresCascadeAttribution(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_pgca_")
	backend := net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port))
	st := newRealCleanupStack(t)
	connVia := func(name, host string, port int) dto.ConnectionDTO {
		return saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name:   name,
			Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{
				Host:            host,
				Port:            port,
				Username:        pgTarget.rwUser,
				DefaultDatabase: "sqlm_demo",
				TLS:             dto.TLSConfig{Mode: "disable"},
			},
			Password:       pgTarget.rwPass,
			UpdatePassword: true,
		})
	}
	preview := func(conn dto.ConnectionDTO, objs []dto.ObjectRef, cascade, continueOnError bool) dto.CleanupPreview {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action: dto.CleanupActionDrop, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName,
			Objects: objs, Cascade: cascade, ContinueOnError: continueOnError,
		})
		if err != nil {
			t.Fatalf("preview drop %+v: %v", objs, err)
		}
		return prev
	}
	execute := func(conn dto.ConnectionDTO, objs []dto.ObjectRef, cascade, continueOnError bool, prev dto.CleanupPreview) dto.MigrationReport {
		t.Helper()
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName,
			Objects: objs, Cascade: cascade, ContinueOnError: continueOnError, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("DropObjects %+v: %v", objs, err)
		}
		return rep
	}
	drop := func(conn dto.ConnectionDTO, objs []dto.ObjectRef, cascade, continueOnError bool) dto.MigrationReport {
		t.Helper()
		return execute(conn, objs, cascade, continueOnError, preview(conn, objs, cascade, continueOnError))
	}
	present := func(names ...string) string {
		t.Helper()
		rows, err := adminConn.Query(ctx, `
			SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = ANY($2) ORDER BY c.relname`, schemaName, names)
		if err != nil {
			t.Fatalf("query PG objects: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatalf("scan PG object: %v", err)
			}
			out = append(out, n)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate PG objects: %v", err)
		}
		return strings.Join(out, ",")
	}
	// summary is "status: outcome/completion, ..." for every step.
	summary := func(rep dto.MigrationReport) string {
		parts := make([]string, len(rep.StepResults))
		for i, res := range rep.StepResults {
			parts[i] = string(res.Outcome) + "/" + string(res.Completion)
		}
		return rep.OverallStatus + ": " + strings.Join(parts, ", ")
	}
	wantRaw := func(rep dto.MigrationReport, step int, code dto.ErrorCode, sub string) {
		t.Helper()
		res := rep.StepResults[step]
		if res.ErrorCode != code || !strings.Contains(res.RawDBError, sub) {
			t.Fatalf("step %d: code=%q raw=%q, want code %q containing %q", step, res.ErrorCode, res.RawDBError, code, sub)
		}
	}
	wantRemoval := func(rep dto.MigrationReport, want dto.RemovalSummary) {
		t.Helper()
		if rep.Removal == nil || !reflect.DeepEqual(*rep.Removal, want) {
			t.Fatalf("removal summary = %+v, want %+v", rep.Removal, want)
		}
	}
	// sideSession runs statements as the cleanup user from inside a proxy hook, so it may only report errors.
	sideSession := func() *pgx.Conn {
		t.Helper()
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/sqlm_demo?sslmode=disable",
			pgTarget.rwUser, pgTarget.rwPass, pgTarget.host, pgTarget.port))
		if err != nil {
			t.Fatalf("connect side session: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	q := func(name string) string { return schemaName + "." + name }
	quoted := func(name string) string { return fmt.Sprintf(`"%s"."%s"`, schemaName, name) }

	t.Run("a committed table step proves it removed the owned sequence", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("a1_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s OWNED BY %s.id`, q("a1_seq"), q("a1_t")),
		)
		px := startSQLHookProxy(t, backend, dto.EnginePostgres)
		px.AddHook("BEGIN ISOLATION LEVEL READ COMMITTED", func() {})
		conn := connVia("real-pg16-attr-owned", px.host, px.port)
		rep := drop(conn, []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "a1_t"}, {Kind: dto.ObjectSequence, Name: "a1_seq"}}, false, false)
		if got := summary(rep); got != "succeeded: applied/explicit, applied/cascaded" {
			t.Fatalf("got %s (report %+v)", got, rep)
		}
		if !slices.Equal(rep.StepResults[1].Cascaded, []dto.CascadedTarget{{Target: "a1_seq", ByStep: 0}}) {
			t.Fatalf("the sequence must be attributed to step 0, got %+v", rep.StepResults[1].Cascaded)
		}
		if !slices.Equal(rep.StepResults[0].AlsoRemoved, []dto.RemovedTarget{{Target: "a1_seq", Step: 1}}) {
			t.Fatalf("step 0 must list the sequence it removed, got %+v", rep.StepResults[0].AlsoRemoved)
		}
		wantRemoval(rep, dto.RemovalSummary{Targets: 2, ExplicitSteps: 1, Cascaded: []dto.CascadeCount{{ByStep: 0, Count: 1}}})
		stmts := px.HookStatements()
		var begins, drops []string
		for _, s := range stmts {
			switch up := strings.ToUpper(s); {
			case strings.HasPrefix(up, "BEGIN"):
				begins = append(begins, s)
			case strings.HasPrefix(up, "DROP"):
				drops = append(drops, s)
			}
		}
		// One transaction and one DROP: the step of the sequence sent nothing.
		if len(begins) != 1 || !slices.Equal(drops, []string{fmt.Sprintf(`DROP TABLE %s RESTRICT`, quoted("a1_t"))}) {
			t.Fatalf("want one BEGIN and only the table DROP, got BEGIN %q DROP %q", begins, drops)
		}
		tableLock := "SELECT 1 FROM " + quoted("a1_t")
		if problems := guardedDropStatementShapeProblems(stmts, tableLock); len(problems) != 0 {
			t.Fatalf("statement shape: %q (statements %q)", problems, stmts)
		}
		// The sequence is locked after the table and checked by the same identity read, before the DROP.
		at := func(match func(string) bool) int {
			for i, s := range stmts {
				if match(s) {
					return i
				}
			}
			return -1
		}
		lockT := at(func(s string) bool { return s == tableLock })
		lockSeq := at(func(s string) bool { return s == "SELECT 1 FROM "+quoted("a1_seq") })
		ident := at(func(s string) bool {
			return strings.Contains(s, "pg_catalog.pg_class") && strings.Contains(s, "relkind") && strings.Contains(s, "n.xmin")
		})
		dropAt := at(func(s string) bool { return strings.HasPrefix(s, "DROP TABLE") })
		if !(lockT >= 0 && lockT < lockSeq && lockSeq < ident && ident < dropAt) {
			t.Fatalf("want table lock < sequence lock < identity read < DROP, got %d %d %d %d (statements %q)", lockT, lockSeq, ident, dropAt, stmts)
		}
		if got := present("a1_t", "a1_seq"); got != "" {
			t.Fatalf("expected both objects dropped, remaining %q", got)
		}
	})

	t.Run("a matview replaced before the view step that expects to remove it stops that step", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE VIEW %s AS SELECT 1 AS id`, q("a2_v")),
			fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS SELECT id FROM %s`, q("a2_m"), q("a2_v")),
		)
		side := sideSession()
		px := startSQLHookProxy(t, backend, dto.EnginePostgres)
		// After the evidence read, before step 0: the matview is renamed and a new one, reading the same view,
		// takes its name. DROP VIEW ... CASCADE would remove both.
		px.AddHook("BEGIN ISOLATION LEVEL READ COMMITTED", func() {
			for _, s := range []string{
				fmt.Sprintf(`ALTER MATERIALIZED VIEW %s RENAME TO a2_m_old`, q("a2_m")),
				fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS SELECT id FROM %s`, q("a2_m"), q("a2_v")),
			} {
				if _, err := side.Exec(context.Background(), s); err != nil {
					t.Errorf("hook %q: %v", s, err)
				}
			}
		})
		conn := connVia("real-pg16-attr-replaced", px.host, px.port)
		rep := drop(conn, []dto.ObjectRef{{Kind: dto.ObjectView, Name: "a2_v"}, {Kind: dto.ObjectMatView, Name: "a2_m"}}, true, true)
		if fired := px.HooksFired(); len(fired) != 1 || !fired[0] {
			t.Fatalf("the replacement hook never ran: %v", fired)
		}
		if got := summary(rep); got != "failed: failed/, failed/" {
			t.Fatalf("got %s (report %+v)", got, rep)
		}
		wantRaw(rep, 0, dto.ErrSchemaChanged, "本步预计会连带删除已选的物化视图 a2_m，但原名下未找到预期对象，本步未发送 DROP")
		wantRaw(rep, 1, dto.ErrSchemaChanged, "a2_m 已不是本次执行开始时的那个物化视图")
		// The view of step 0 is as it was: both steps name only the matview as changed.
		for i := range rep.StepResults {
			if got := rep.StepResults[i].ChangedTargets; !slices.Equal(got, []string{"a2_m"}) {
				t.Fatalf("step %d must report only a2_m as changed, got %q", i, got)
			}
		}
		wantRemoval(rep, dto.RemovalSummary{})
		if px.DropForwarded() {
			t.Fatalf("no DROP may reach the server")
		}
		if got := present("a2_v", "a2_m", "a2_m_old"); got != "a2_m,a2_m_old,a2_v" {
			t.Fatalf("the view, the original matview and its replacement must all remain, got %q", got)
		}
	})

	t.Run("an owned sequence dropped by another session before the table step", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("a3_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s OWNED BY %s.id`, q("a3_seq"), q("a3_t")),
		)
		side := sideSession()
		px := startSQLHookProxy(t, backend, dto.EnginePostgres)
		px.AddHook("BEGIN ISOLATION LEVEL READ COMMITTED", func() {
			if _, err := side.Exec(context.Background(), fmt.Sprintf(`DROP SEQUENCE %s`, q("a3_seq"))); err != nil {
				t.Errorf("hook drop sequence: %v", err)
			}
		})
		conn := connVia("real-pg16-attr-external", px.host, px.port)
		rep := drop(conn, []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "a3_t"}, {Kind: dto.ObjectSequence, Name: "a3_seq"}}, false, true)
		if got := summary(rep); got != "failed: failed/, failed/" {
			t.Fatalf("got %s (report %+v)", got, rep)
		}
		wantRaw(rep, 0, dto.ErrSchemaChanged, "本步预计会连带删除已选的序列 a3_seq，但原名下未找到预期对象，本步未发送 DROP")
		wantRaw(rep, 1, dto.ErrSchemaChanged, "原对象 a3_seq 已不存在，无法确认删除来源")
		if px.DropForwarded() {
			t.Fatalf("no DROP may reach the server")
		}
		if got := present("a3_t", "a3_seq"); got != "a3_t" {
			t.Fatalf("the table must remain, got %q", got)
		}
	})

	t.Run("a rolled-back table step leaves the owned sequence to its own step", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("a4_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s OWNED BY %s.id`, q("a4_seq"), q("a4_t")),
			fmt.Sprintf(`CREATE VIEW %s AS SELECT id FROM %s`, q("a4_dep"), q("a4_t")),
		)
		conn := connVia("real-pg16-attr-rollback", pgTarget.host, pgTarget.port)
		rep := drop(conn, []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "a4_t"}, {Kind: dto.ObjectSequence, Name: "a4_seq"}}, false, true)
		if got := summary(rep); got != "partial_applied: failed/, applied/explicit" {
			t.Fatalf("got %s (report %+v)", got, rep)
		}
		wantRaw(rep, 0, dto.ErrInternal, "2BP01")
		if got := present("a4_t", "a4_seq", "a4_dep"); got != "a4_dep,a4_t" {
			t.Fatalf("the table and its view must remain and the sequence be dropped, got %q", got)
		}
	})

	t.Run("a stopped batch keeps the removal record of a step that did not run", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("a6_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s OWNED BY %s.id`, q("a6_seq"), q("a6_t")),
		)
		// Owned by the superuser, so the cleanup user's DROP of it fails and the batch stops there.
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(`CREATE SEQUENCE %s`, q("a6_foreign"))); err != nil {
			t.Fatalf("create a6_foreign: %v", err)
		}
		conn := connVia("real-pg16-attr-stopped", pgTarget.host, pgTarget.port)
		rep := drop(conn, []dto.ObjectRef{
			{Kind: dto.ObjectTable, Name: "a6_t"},
			{Kind: dto.ObjectSequence, Name: "a6_foreign"},
			{Kind: dto.ObjectSequence, Name: "a6_seq"},
		}, false, false)
		if got := summary(rep); got != "partial_applied: applied/explicit, failed/, not_run/" {
			t.Fatalf("got %s (report %+v)", got, rep)
		}
		wantRaw(rep, 1, dto.ErrReadOnlyDenied, "must be owner of sequence a6_foreign")
		if !slices.Equal(rep.StepResults[2].Cascaded, []dto.CascadedTarget{{Target: "a6_seq", ByStep: 0}}) {
			t.Fatalf("the step that did not run must name step 0 as the one that removed its target, got %+v", rep.StepResults[2])
		}
		wantRemoval(rep, dto.RemovalSummary{Targets: 2, ExplicitSteps: 1, Cascaded: []dto.CascadeCount{{ByStep: 0, Count: 1}}})
		if got := present("a6_t", "a6_seq", "a6_foreign"); got != "a6_foreign" {
			t.Fatalf("only the foreign sequence may remain, got %q", got)
		}
	})

	t.Run("a name reused after its object was removed along is never touched", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("a7_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s OWNED BY %s.id`, q("a7_seq"), q("a7_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s`, q("a7_tail")),
		)
		side := sideSession()
		px := startSQLHookProxy(t, backend, dto.EnginePostgres)
		px.AddHook("BEGIN ISOLATION LEVEL READ COMMITTED", func() {})
		// Step 0 has committed and removed a7_seq along with the table: another session takes the name.
		px.AddHook("BEGIN ISOLATION LEVEL READ COMMITTED", func() {
			if _, err := side.Exec(context.Background(), fmt.Sprintf(`CREATE SEQUENCE %s START 500`, q("a7_seq"))); err != nil {
				t.Errorf("hook reuse the name: %v", err)
			}
		})
		conn := connVia("real-pg16-attr-reused", px.host, px.port)
		rep := drop(conn, []dto.ObjectRef{
			{Kind: dto.ObjectTable, Name: "a7_t"},
			{Kind: dto.ObjectSequence, Name: "a7_seq"},
			{Kind: dto.ObjectSequence, Name: "a7_tail"},
		}, false, true)
		if fired := px.HooksFired(); len(fired) != 2 || !fired[1] {
			t.Fatalf("the reuse hook never ran: %v", fired)
		}
		if got := summary(rep); got != "succeeded: applied/explicit, applied/cascaded, applied/explicit" {
			t.Fatalf("got %s (report %+v)", got, rep)
		}
		if !slices.Equal(rep.StepResults[1].Cascaded, []dto.CascadedTarget{{Target: "a7_seq", ByStep: 0}}) {
			t.Fatalf("the original a7_seq must be attributed to step 0, got %+v", rep.StepResults[1])
		}
		wantRemoval(rep, dto.RemovalSummary{Targets: 3, ExplicitSteps: 2, Cascaded: []dto.CascadeCount{{ByStep: 0, Count: 1}}})
		for _, s := range px.HookStatements() {
			if strings.HasPrefix(s, "DROP") && strings.Contains(s, "a7_seq") {
				t.Fatalf("nothing may be sent for a7_seq, got %q", s)
			}
		}
		var last int64
		if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT last_value FROM %s`, q("a7_seq"))).Scan(&last); err != nil || last != 500 {
			t.Fatalf("the sequence that took the name must remain untouched, last_value=%d err=%v", last, err)
		}
	})

	t.Run("a COMMIT without an answer records nothing and stops the batch", func(t *testing.T) {
		realPGExecAsCleanupUser(t, pgTarget,
			fmt.Sprintf(`CREATE TABLE %s (id INT)`, q("a5_t")),
			fmt.Sprintf(`CREATE SEQUENCE %s OWNED BY %s.id`, q("a5_seq"), q("a5_t")),
		)
		px := startSQLPrefixDropProxy(t, backend, dto.EnginePostgres)
		conn := connVia("real-pg16-attr-unknown", px.host, px.port)
		objs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "a5_t"}, {Kind: dto.ObjectSequence, Name: "a5_seq"}}
		prev := preview(conn, objs, false, true)
		px.ArmPrefix("COMMIT")
		rep := execute(conn, objs, false, true, prev)
		if !px.relayedOneByte.Load() {
			t.Fatalf("the proxy never cut the connection on COMMIT")
		}
		if got := summary(rep); got != "outcome_unknown: outcome_unknown/, not_run/" || !rep.RequireInspectDDL {
			t.Fatalf("got %s inspect=%v (report %+v)", got, rep.RequireInspectDDL, rep)
		}
		if len(rep.StepResults[1].Cascaded) != 0 {
			t.Fatalf("an unconfirmed COMMIT must not attribute anything, got %+v", rep.StepResults[1].Cascaded)
		}
		// Step 0 keeps explicit Targets as only the SQL target, while VerifyTargets merges the guarded cascade
		// candidate (the owned sequence) so post-check verifies both without rewriting outcome_unknown.
		if !slices.Equal(rep.StepResults[0].Targets, []string{"a5_t"}) {
			t.Fatalf("step 0 explicit Targets must remain [a5_t], got %v", rep.StepResults[0].Targets)
		}
		if !slices.Equal(rep.StepResults[0].VerifyTargets, []string{"a5_t", "a5_seq"}) {
			t.Fatalf("step 0 VerifyTargets must include guarded cascade candidate [a5_t a5_seq], got %v", rep.StepResults[0].VerifyTargets)
		}
		// COMMIT reached the server, so both are in fact gone; the report cannot know that.
		if got := present("a5_t", "a5_seq"); got != "" {
			t.Fatalf("expected the committed DROP to have removed both, remaining %q", got)
		}
		// Post-check using the report's VerifyTargets on the same pinned snapshot checks both names cleanly.
		dvRes, err := st.schemaSvc.VerifyDropTargets(ctx, dto.DropVerifyRequest{
			ConnectionID:   conn.ID,
			Database:       "sqlm_demo",
			Schema:         schemaName,
			Targets:        rep.StepResults[0].VerifyTargets,
			TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("VerifyDropTargets with VerifyTargets: %v", err)
		}
		if len(dvRes.Targets) != 2 ||
			dvRes.Targets[0].Target != "a5_t" || dvRes.Targets[0].Status != dto.DropVerifyNotFound ||
			dvRes.Targets[1].Target != "a5_seq" || dvRes.Targets[1].Status != dto.DropVerifyNotFound {
			t.Fatalf("expected both a5_t and a5_seq checked as not_found, got %+v", dvRes.Targets)
		}
		if rep.OverallStatus != "outcome_unknown" || !rep.RequireInspectDDL {
			t.Fatalf("original report must remain outcome_unknown after verification, got %+v", rep)
		}
	})
}
