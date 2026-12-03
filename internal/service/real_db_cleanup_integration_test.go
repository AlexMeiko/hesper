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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	mysqldrv "hesper/internal/driver/mysql"
	pgdrv "hesper/internal/driver/postgres"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type lastConnOpener struct {
	inner driver.Opener
	mu    sync.Mutex
	last  driver.Conn
}

func (o *lastConnOpener) Type() dto.EngineType { return o.inner.Type() }

func (o *lastConnOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	c, err := o.inner.Open(ctx, cfg)
	if err == nil {
		o.mu.Lock()
		o.last = c
		o.mu.Unlock()
	}
	return c, err
}

func (o *lastConnOpener) LastConn() driver.Conn {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.last
}

type realCleanupStack struct {
	connSvc   *service.ConnectionService
	schemaSvc *service.SchemaService
	sessMgr   *session.Manager
	tunnelMgr *tunnel.Manager
	repo      *repository.LocalDB
	openers   map[dto.EngineType]*lastConnOpener
}

func (s *realCleanupStack) lastConn(engine dto.EngineType) driver.Conn {
	if op := s.openers[engine]; op != nil {
		return op.LastConn()
	}
	return nil
}

func newRealCleanupStack(t *testing.T) *realCleanupStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	openers := map[dto.EngineType]*lastConnOpener{
		dto.EngineMySQL:    {inner: mysqldrv.NewOpener(dto.EngineMySQL)},
		dto.EngineMariaDB:  {inner: mysqldrv.NewOpener(dto.EngineMariaDB)},
		dto.EnginePostgres: {inner: pgdrv.NewOpener()},
	}
	reg := driver.NewRegistry()
	for _, op := range openers {
		reg.Register(op)
	}

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(func() { resMgr.CloseAll() })

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	schemaSvc := service.NewSchemaService(sessMgr)
	schemaSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	schemaSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realCleanupStack{
		connSvc:   connSvc,
		schemaSvc: schemaSvc,
		sessMgr:   sessMgr,
		tunnelMgr: tunnelMgr,
		repo:      localDB,
		openers:   openers,
	}
}

// sqlPrefixDropProxy forwards plaintext MySQL/MariaDB/PG traffic and, when armed with a SQL prefix
// (e.g. "TRUNCATE TABLE" or "DROP TABLE"), forwards the statement to the real DB, relays 1 partial
// byte of the server's response back to the client, and immediately closes both sockets.
// This deterministically exercises WriteSent()==true && WriteSentWithoutResponse()==false on real drivers.
type sqlPrefixDropProxy struct {
	host           string
	port           int
	backend        string
	engine         dto.EngineType
	ln             net.Listener
	mu             sync.Mutex
	closed         bool
	matchUpper     string
	activeConn     []net.Conn
	wg             sync.WaitGroup
	relayedOneByte atomic.Bool
	relayWriteErr  atomic.Pointer[string]
}

func startSQLPrefixDropProxy(t *testing.T, backendAddr string, engine dto.EngineType) *sqlPrefixDropProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen sqlPrefixDropProxy: %v", err)
	}
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(pStr)
	px := &sqlPrefixDropProxy{
		host:    h,
		port:    p,
		backend: backendAddr,
		engine:  engine,
		ln:      ln,
	}
	t.Cleanup(func() { px.Close() })

	px.wg.Add(1)
	go func() {
		defer px.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			px.wg.Add(1)
			go func(cc net.Conn) {
				defer px.wg.Done()
				px.handleConn(cc)
			}(c)
		}
	}()
	return px
}

func (p *sqlPrefixDropProxy) ArmPrefix(prefix string) {
	p.mu.Lock()
	p.matchUpper = strings.ToUpper(strings.TrimSpace(prefix))
	p.mu.Unlock()
}

func (p *sqlPrefixDropProxy) consumeMatch(frame []byte) bool {
	cmd := strings.ToUpper(strings.TrimSpace(extractWireSQLCommand(p.engine, frame)))
	if cmd == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.matchUpper != "" && strings.HasPrefix(cmd, p.matchUpper) {
		p.matchUpper = ""
		return true
	}
	return false
}

func (p *sqlPrefixDropProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = c.Close()
		return false
	}
	p.activeConn = append(p.activeConn, c)
	return true
}

func (p *sqlPrefixDropProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	conns := p.activeConn
	p.activeConn = nil
	p.mu.Unlock()

	_ = p.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}

func (p *sqlPrefixDropProxy) handleConn(clientConn net.Conn) {
	if !p.track(clientConn) {
		return
	}
	backendConn, err := net.DialTimeout("tcp", p.backend, 5*time.Second)
	if err != nil {
		_ = clientConn.Close()
		return
	}
	if !p.track(backendConn) {
		_ = clientConn.Close()
		return
	}

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = clientConn.Close()
			_ = backendConn.Close()
		})
	}
	defer closeBoth()

	var dropMu sync.Mutex
	dropNextReply := false
	setDropNextReply := func() {
		dropMu.Lock()
		dropNextReply = true
		dropMu.Unlock()
	}
	shouldDropReply := func() bool {
		dropMu.Lock()
		defer dropMu.Unlock()
		return dropNextReply
	}

	// Server -> Client goroutine
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 8192)
		for {
			n, rerr := backendConn.Read(buf)
			if n > 0 {
				if shouldDropReply() {
					// Relay 1 partial response byte then sever TCP so WriteSent()==true and
					// WriteSentWithoutResponse()==false on the client wire tracker!
					nw, werr := clientConn.Write(buf[:1])
					if werr != nil {
						msg := werr.Error()
						p.relayWriteErr.Store(&msg)
					} else if nw == 1 {
						p.relayedOneByte.Store(true)
					} else {
						msg := fmt.Sprintf("expected 1 relayed byte, wrote %d", nw)
						p.relayWriteErr.Store(&msg)
					}
					closeBoth()
					return
				}
				if _, werr := clientConn.Write(buf[:n]); werr != nil {
					closeBoth()
					return
				}
			}
			if rerr != nil {
				closeBoth()
				return
			}
		}
	}()

	// Client -> Server loop
	buf := make([]byte, 8192)
	var pending []byte
	for {
		n, rerr := clientConn.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			for {
				frame, rest, ok := nextPlaintextFrame(p.engine, pending)
				if !ok {
					break
				}
				pending = rest
				if p.consumeMatch(frame) {
					setDropNextReply()
				}
				if _, werr := backendConn.Write(frame); werr != nil {
					closeBoth()
					<-done
					return
				}
			}
		}
		if rerr != nil {
			closeBoth()
			<-done
			return
		}
	}
}

func TestRealDBCleanup_Postgres16(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget realDBTarget
	for _, tgt := range realDBTargets() {
		if tgt.engine == dto.EnginePostgres {
			pgTarget = tgt
			break
		}
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg superuser: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	schemaName := "cln_pg_" + suffix
	t.Cleanup(func() {
		if _, derr := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName)); derr != nil {
			t.Errorf("cleanup DROP SCHEMA %s failed: %v", schemaName, derr)
		}
	})

	setupSQLs := []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, schemaName),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`CREATE TABLE %s.parent (id INT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name TEXT)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.child (id INT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, parent_id INT NOT NULL REFERENCES %s.parent(id))`, schemaName, schemaName),
		fmt.Sprintf(`INSERT INTO %s.parent (name) VALUES ('p1'), ('p2')`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.child (parent_id) VALUES (1), (2)`, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.v_parent AS SELECT id, name FROM %s.parent`, schemaName, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.v_parent_checked AS SELECT id, name FROM %s.parent WHERE id > 0 WITH CASCADED CHECK OPTION`, schemaName, schemaName),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv_parent AS SELECT id, name FROM %s.parent`, schemaName, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.seq_custom START WITH 100`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.cas_orders (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.cas_order_summary AS SELECT id FROM %s.cas_orders`, schemaName, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.cas_audit_seq START WITH 1`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.cas_serial (id SERIAL PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.cas_free_seq`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rs_orders (id SERIAL PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.rs_free_seq`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rs_ident (id INT GENERATED ALWAYS AS IDENTITY PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.drop_net_target (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.drop_net_target VALUES (1), (2)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.drop_net_commit (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.drop_net_commit VALUES (1), (2)`, schemaName),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA %s TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.parent OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.child OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER VIEW %s.v_parent OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER VIEW %s.v_parent_checked OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER MATERIALIZED VIEW %s.mv_parent OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER SEQUENCE %s.seq_custom OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.cas_orders OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER VIEW %s.cas_order_summary OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER SEQUENCE %s.cas_audit_seq OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.cas_serial OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER SEQUENCE %s.cas_free_seq OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.rs_orders OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER SEQUENCE %s.rs_free_seq OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.rs_ident OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.drop_net_target OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.drop_net_commit OWNER TO %s`, schemaName, pgTarget.rwUser),
	}
	for _, q := range setupSQLs {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg setup %q failed: %v", q, err)
		}
	}

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-cleanup",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})

	// 1. Truncate ONLY parent under default RESTRICT -> MUST fail (FK violation), rows intact!
	prevParentOnly, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: pgConn.ID,
		Database:     "sqlm_demo",
		Schema:       schemaName,
		Tables:       []string{"parent"},
		Cascade:      false,
	})
	if err != nil {
		t.Fatalf("preview parent only: %v", err)
	}
	repParentOnly, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   pgConn.ID,
		Database:       "sqlm_demo",
		Schema:         schemaName,
		Tables:         []string{"parent"},
		Cascade:        false,
		TargetSnapshot: prevParentOnly.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables parent only transport err: %v", err)
	}
	if repParentOnly.OverallStatus != "failed" || repParentOnly.StepResults[0].Outcome != dto.StepFailed {
		t.Fatalf("expected parent-only RESTRICT truncate to fail, got %+v", repParentOnly)
	}
	var parentAfterReject, childAfterReject int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.parent`, schemaName)).Scan(&parentAfterReject); err != nil {
		t.Fatalf("count parent after rejected truncate: %v", err)
	}
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.child`, schemaName)).Scan(&childAfterReject); err != nil {
		t.Fatalf("count child after rejected truncate: %v", err)
	}
	if parentAfterReject != 2 || childAfterReject != 2 {
		t.Fatalf("expected both parent and child to retain 2 rows after rejected RESTRICT truncate, got parent=%d child=%d", parentAfterReject, childAfterReject)
	}

	// 2. Batch TRUNCATE child + parent under default RESTRICT + RESTART IDENTITY -> 1 step, 2 targets, SUCCEEDS!
	prevPair, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionTruncate,
		ConnectionID:    pgConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Tables:          []string{"child", "parent"},
		RestartIdentity: true,
		Cascade:         false,
	})
	if err != nil {
		t.Fatalf("preview parent+child: %v", err)
	}
	if len(prevPair.Steps) != 1 || len(prevPair.Steps[0].Targets) != 2 {
		t.Fatalf("expected 1 merged PG step with 2 targets, got %+v", prevPair.Steps)
	}
	repPair, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:    pgConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Tables:          []string{"child", "parent"},
		RestartIdentity: true,
		Cascade:         false,
		TargetSnapshot:  prevPair.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("TruncateTables parent+child failed: %v", err)
	}
	if repPair.OverallStatus != "succeeded" || len(repPair.StepResults) != 1 || repPair.StepResults[0].Outcome != dto.StepApplied {
		t.Fatalf("expected parent+child merged RESTRICT truncate to succeed, got %+v", repPair)
	}
	// Verify identity restarted at 1!
	var newID int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`INSERT INTO %s.parent (name) VALUES ('restarted') RETURNING id`, schemaName)).Scan(&newID); err != nil {
		t.Fatalf("re-insert parent: %v", err)
	}
	if newID != 1 {
		t.Fatalf("expected PG RESTART IDENTITY to restart id at 1, got %d", newID)
	}

	// 2b. Verify GetTableDDL returns genuine VIEW (with CHECK OPTION preserved) and MATERIALIZED VIEW definitions
	// (never CREATE TABLE), works under standard_conforming_strings=off via pgx.QueryExecModeExec, and fails closed on non-tables/missing objects.
	vDDL, err := st.schemaSvc.GetTableDDL(ctx, pgConn.ID, "sqlm_demo", schemaName, "v_parent")
	if err != nil {
		t.Fatalf("PG GetTableDDL on view failed: %v", err)
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(vDDL)), "CREATE VIEW ") || strings.Contains(strings.ToUpper(vDDL), "CREATE TABLE") {
		t.Fatalf("expected CREATE VIEW DDL for PG view, got:\n%s", vDDL)
	}
	vCheckedDDL, err := st.schemaSvc.GetTableDDL(ctx, pgConn.ID, "sqlm_demo", schemaName, "v_parent_checked")
	if err != nil {
		t.Fatalf("PG GetTableDDL on view with CHECK OPTION failed: %v", err)
	}
	if !strings.Contains(strings.ToUpper(vCheckedDDL), "WITH CASCADED CHECK OPTION") {
		t.Fatalf("expected WITH CASCADED CHECK OPTION preserved in view DDL, got:\n%s", vCheckedDDL)
	}
	mvDDL, err := st.schemaSvc.GetTableDDL(ctx, pgConn.ID, "sqlm_demo", schemaName, "mv_parent")
	if err != nil {
		t.Fatalf("PG GetTableDDL on matview failed: %v", err)
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(mvDDL)), "CREATE MATERIALIZED VIEW ") || strings.Contains(strings.ToUpper(mvDDL), "CREATE TABLE") {
		t.Fatalf("expected CREATE MATERIALIZED VIEW DDL for PG matview, got:\n%s", mvDDL)
	}
	// Non-table (sequence) and missing object MUST fail closed, never fall back to CREATE TABLE.
	_, seqDDLErr := st.schemaSvc.GetTableDDL(ctx, pgConn.ID, "sqlm_demo", schemaName, "seq_custom")
	assertAppErrorCode(t, seqDDLErr, dto.ErrUnsupported)
	_, missDDLErr := st.schemaSvc.GetTableDDL(ctx, pgConn.ID, "sqlm_demo", schemaName, "nonexistent_obj")
	assertAppErrorCode(t, missDDLErr, dto.ErrNotFound)

	// Explicitly verify GetTableDDL on a PG session with standard_conforming_strings = off!
	rawPGConn, err := pgdrv.NewOpener().Open(ctx, driver.ResolvedConfig{
		Engine:   dto.EnginePostgres,
		Host:     pgTarget.host,
		Port:     pgTarget.port,
		Username: pgTarget.rwUser,
		Password: pgTarget.rwPass,
		Database: "sqlm_demo",
		TLS:      dto.TLSConfig{Mode: "disable"},
	})
	if err != nil {
		t.Fatalf("open raw PG conn for standard_conforming_strings=off test: %v", err)
	}
	t.Cleanup(func() { _ = rawPGConn.Close() })
	if _, err := rawPGConn.(driver.QueryExecutor).Exec(ctx, driver.BoundStatement{SQL: "SET standard_conforming_strings = off"}); err != nil {
		t.Fatalf("SET standard_conforming_strings = off: %v", err)
	}
	scsViewDDL, err := rawPGConn.(driver.MetaInspector).GetTableDDL(ctx, "sqlm_demo", schemaName, "v_parent")
	if err != nil {
		t.Fatalf("PG GetTableDDL on view with standard_conforming_strings=off failed: %v", err)
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(scsViewDDL)), "CREATE VIEW ") {
		t.Fatalf("expected CREATE VIEW under standard_conforming_strings=off, got:\n%s", scsViewDDL)
	}

	// 3. Drop views, matview, sequence, AND grouped child+parent tables under RESTRICT, then verify catalog absence!
	objs := []dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "v_parent"},
		{Kind: dto.ObjectView, Name: "v_parent_checked"},
		{Kind: dto.ObjectMatView, Name: "mv_parent"},
		{Kind: dto.ObjectSequence, Name: "seq_custom"},
		{Kind: dto.ObjectTable, Name: "child"},
		{Kind: dto.ObjectTable, Name: "parent"},
	}
	prevDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: pgConn.ID,
		Database:     "sqlm_demo",
		Schema:       schemaName,
		Objects:      objs,
		Cascade:      false,
	})
	if err != nil {
		t.Fatalf("preview PG drop: %v", err)
	}
	repDrop, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:   pgConn.ID,
		Database:       "sqlm_demo",
		Schema:         schemaName,
		Objects:        objs,
		Cascade:        false,
		TargetSnapshot: prevDrop.TargetSnapshot,
	})
	if err != nil || repDrop.OverallStatus != "succeeded" {
		t.Fatalf("PG DropObjects failed: err=%v report=%+v", err, repDrop)
	}
	var remainingPGObjs int
	if err := adminConn.QueryRow(ctx, `
		SELECT COUNT(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		  AND c.relname = ANY($2)
	`, schemaName, []string{"v_parent", "v_parent_checked", "mv_parent", "seq_custom", "child", "parent"}).Scan(&remainingPGObjs); err != nil {
		t.Fatalf("verify PG dropped objects in pg_class: %v", err)
	}
	if remainingPGObjs != 0 {
		t.Fatalf("expected all 6 PG objects absent from pg_class after DROP, found %d", remainingPGObjs)
	}

	// 3b. PG CASCADE drop with [table, dependent view, independent sequence] in that input order (continueOnError=false)
	// MUST drop all 3 cleanly without the dependent view failing and skipping the independent sequence!
	casObjs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "cas_orders"},
		{Kind: dto.ObjectView, Name: "cas_order_summary"},
		{Kind: dto.ObjectSequence, Name: "cas_audit_seq"},
	}
	prevCasDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    pgConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Objects:         casObjs,
		Cascade:         true,
		ContinueOnError: false,
	})
	if err != nil {
		t.Fatalf("preview PG cascade drop: %v", err)
	}
	repCasDrop, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:    pgConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Objects:         casObjs,
		Cascade:         true,
		ContinueOnError: false,
		TargetSnapshot:  prevCasDrop.TargetSnapshot,
	})
	if err != nil || repCasDrop.OverallStatus != "succeeded" {
		t.Fatalf("PG CASCADE drop of [table, dependent view, independent seq] failed: err=%v rep=%+v", err, repCasDrop)
	}
	var remainingCasObjs int
	if err := adminConn.QueryRow(ctx, `
		SELECT COUNT(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		  AND c.relname = ANY($2)
	`, schemaName, []string{"cas_orders", "cas_order_summary", "cas_audit_seq"}).Scan(&remainingCasObjs); err != nil {
		t.Fatalf("verify PG cascade dropped objects: %v", err)
	}
	if remainingCasObjs != 0 {
		t.Fatalf("expected all 3 PG cascade objects absent from pg_class, found %d", remainingCasObjs)
	}

	// 3c. DROP TABLE ... CASCADE takes the SERIAL column's owned sequence along; the later sequence group is
	// dropped one object per step, so the owned sequence is recognized as already removed and the
	// independent sequence is still dropped.
	serialObjs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "cas_serial"},
		{Kind: dto.ObjectSequence, Name: "cas_serial_id_seq"},
		{Kind: dto.ObjectSequence, Name: "cas_free_seq"},
	}
	prevSerial, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: pgConn.ID,
		Database:     "sqlm_demo",
		Schema:       schemaName,
		Objects:      serialObjs,
		Cascade:      true,
	})
	if err != nil {
		t.Fatalf("preview PG cascade drop with owned sequence: %v", err)
	}
	if len(prevSerial.Steps) != 3 {
		t.Fatalf("expected table step plus one step per sequence, got %+v", prevSerial.Steps)
	}
	repSerial, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:   pgConn.ID,
		Database:       "sqlm_demo",
		Schema:         schemaName,
		Objects:        serialObjs,
		Cascade:        true,
		TargetSnapshot: prevSerial.TargetSnapshot,
	})
	if err != nil || repSerial.OverallStatus != "succeeded" {
		t.Fatalf("PG CASCADE drop of [table, owned sequence, independent sequence] failed: err=%v rep=%+v", err, repSerial)
	}
	var remainingSerialObjs int
	if err := adminConn.QueryRow(ctx, `
		SELECT COUNT(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		  AND c.relname = ANY($2)
	`, schemaName, []string{"cas_serial", "cas_serial_id_seq", "cas_free_seq"}).Scan(&remainingSerialObjs); err != nil {
		t.Fatalf("verify PG serial cascade dropped objects: %v", err)
	}
	if remainingSerialObjs != 0 {
		t.Fatalf("expected table and both sequences absent from pg_class, found %d", remainingSerialObjs)
	}

	// 3d. Default RESTRICT: the table still takes its SERIAL / identity sequence along. The owned sequence
	// counts as dropped because the evidence read before step 0 shows the table step removes it and its OID
	// is gone afterwards, the independent sequence is still dropped, and a sequence that never existed still
	// fails.
	restrictDrop := func(objs []dto.ObjectRef) (dto.CleanupPreview, dto.MigrationReport) {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionDrop,
			ConnectionID: pgConn.ID,
			Database:     "sqlm_demo",
			Schema:       schemaName,
			Objects:      objs,
		})
		if err != nil {
			t.Fatalf("preview PG RESTRICT drop %+v: %v", objs, err)
		}
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:   pgConn.ID,
			Database:       "sqlm_demo",
			Schema:         schemaName,
			Objects:        objs,
			TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("PG RESTRICT DropObjects %+v: %v", objs, err)
		}
		return prev, rep
	}
	countPG := func(names ...string) int {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, `
			SELECT COUNT(*) FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = ANY($2)
		`, schemaName, names).Scan(&n); err != nil {
			t.Fatalf("count PG objects: %v", err)
		}
		return n
	}
	prevRS, repRS := restrictDrop([]dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "rs_orders"},
		{Kind: dto.ObjectSequence, Name: "rs_orders_id_seq"},
		{Kind: dto.ObjectSequence, Name: "rs_free_seq"},
	})
	if len(prevRS.Steps) != 3 || repRS.OverallStatus != "succeeded" {
		t.Fatalf("RESTRICT drop of [table, owned sequence, independent sequence] must complete, preview=%+v report=%+v", prevRS.Steps, repRS)
	}
	if left := countPG("rs_orders", "rs_orders_id_seq", "rs_free_seq"); left != 0 {
		t.Fatalf("expected table and both sequences gone under RESTRICT, %d left", left)
	}
	_, repIdent := restrictDrop([]dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "rs_ident"},
		{Kind: dto.ObjectSequence, Name: "rs_ident_id_seq"},
		{Kind: dto.ObjectSequence, Name: "rs_missing_seq"},
	})
	if repIdent.OverallStatus != "partial_applied" ||
		repIdent.StepResults[0].Outcome != dto.StepApplied ||
		repIdent.StepResults[1].Outcome != dto.StepApplied ||
		repIdent.StepResults[2].Outcome != dto.StepFailed {
		t.Fatalf("expected [applied table, applied identity sequence, failed missing sequence], got %+v", repIdent)
	}
	if left := countPG("rs_ident", "rs_ident_id_seq"); left != 0 {
		t.Fatalf("expected identity table and its sequence gone, %d left", left)
	}

	// 4. Leading-space PG schema (" audit_...") vs trimmed schema ("audit_...") MUST stay strictly isolated!
	spacedSchema := " audit_" + suffix
	plainSchema := "audit_" + suffix
	qSpaced := `"` + spacedSchema + `"`
	qPlain := `"` + plainSchema + `"`
	t.Cleanup(func() {
		_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, qSpaced))
		_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, qPlain))
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, qSpaced),
		fmt.Sprintf(`CREATE SCHEMA %s`, qPlain),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, qSpaced, pgTarget.rwUser),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, qPlain, pgTarget.rwUser),
		fmt.Sprintf(`CREATE TABLE %s.orders (id INT PRIMARY KEY)`, qSpaced),
		fmt.Sprintf(`CREATE TABLE %s.orders (id INT PRIMARY KEY)`, qPlain),
		fmt.Sprintf(`INSERT INTO %s.orders VALUES (1), (2)`, qSpaced),
		fmt.Sprintf(`INSERT INTO %s.orders VALUES (10), (20)`, qPlain),
		fmt.Sprintf(`ALTER TABLE %s.orders OWNER TO %s`, qSpaced, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.orders OWNER TO %s`, qPlain, pgTarget.rwUser),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("spaced schema setup %q failed: %v", q, err)
		}
	}
	prevSpaced, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: pgConn.ID,
		Database:     "sqlm_demo",
		Schema:       spacedSchema,
		Tables:       []string{"orders"},
	})
	if err != nil {
		t.Fatalf("preview spaced schema: %v", err)
	}
	if prevSpaced.TargetSnapshot.Schema != spacedSchema {
		t.Fatalf("expected snapshot schema %q, got %q", spacedSchema, prevSpaced.TargetSnapshot.Schema)
	}
	if !strings.Contains(prevSpaced.Steps[0].SQL, qSpaced+`."orders"`) {
		t.Fatalf("expected SQL to quote exact spaced schema %s, got: %s", qSpaced, prevSpaced.Steps[0].SQL)
	}
	repSpaced, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   pgConn.ID,
		Database:       "sqlm_demo",
		Schema:         spacedSchema,
		Tables:         []string{"orders"},
		TargetSnapshot: prevSpaced.TargetSnapshot,
	})
	if err != nil || repSpaced.OverallStatus != "succeeded" {
		t.Fatalf("truncate spaced schema failed: err=%v report=%+v", err, repSpaced)
	}
	var spacedCnt, plainCnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.orders`, qSpaced)).Scan(&spacedCnt); err != nil {
		t.Fatalf("count spaced orders: %v", err)
	}
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.orders`, qPlain)).Scan(&plainCnt); err != nil {
		t.Fatalf("count plain orders: %v", err)
	}
	if spacedCnt != 0 || plainCnt != 2 {
		t.Fatalf("expected spaced schema emptied (0) and plain schema untouched (2), got spaced=%d plain=%d", spacedCnt, plainCnt)
	}

	// 5. Real PG lock-wait + Disconnect(): deterministically observe Lock wait in pg_stat_activity before disconnecting!
	for _, q := range []string{
		fmt.Sprintf(`CREATE TABLE %s.lock_t1 (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.lock_t2 (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.lock_t1 VALUES (1)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.lock_t2 VALUES (2)`, schemaName),
		fmt.Sprintf(`ALTER TABLE %s.lock_t1 OWNER TO %s`, schemaName, pgTarget.rwUser),
		fmt.Sprintf(`ALTER TABLE %s.lock_t2 OWNER TO %s`, schemaName, pgTarget.rwUser),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg lock table setup %q: %v", q, err)
		}
	}
	lockConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-lock-disc",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})
	lockObjs := []dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "lock_t1"},
		{Kind: dto.ObjectTable, Name: "lock_t2"},
	}
	prevLockDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    lockConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Objects:         lockObjs,
		ContinueOnError: true, // emits 2 separate DROP TABLE steps
	})
	if err != nil {
		t.Fatalf("preview lock drop: %v", err)
	}
	observerConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg observer: %v", err)
	}
	t.Cleanup(func() { _ = observerConn.Close(context.Background()) })

	lockTx, err := adminConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin PG lock tx: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	if _, err := lockTx.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.lock_t1 IN ACCESS EXCLUSIVE MODE`, schemaName)); err != nil {
		t.Fatalf("acquire PG ACCESS EXCLUSIVE lock: %v", err)
	}

	type dropOut struct {
		rep dto.MigrationReport
		err error
	}
	doneCh := make(chan dropOut, 1)
	go func() {
		r, e := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:    lockConn.ID,
			Database:        "sqlm_demo",
			Schema:          schemaName,
			Objects:         lockObjs,
			ContinueOnError: true,
			TargetSnapshot:  prevLockDrop.TargetSnapshot,
		})
		doneCh <- dropOut{rep: r, err: e}
	}()

	// Poll pg_stat_activity with a deadline-bounded context until DROP TABLE on lock_t1 is waiting on the lock.
	waitDeadline := time.Now().Add(5 * time.Second)
	waitCtx, waitCancel := context.WithDeadline(ctx, waitDeadline)
	defer waitCancel()
	observedLockWait := false
	for time.Now().Before(waitDeadline) {
		var waiting int
		qErr := observerConn.QueryRow(waitCtx, `
			SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database()
			  AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock'
			  AND query LIKE $1
		`, "%"+schemaName+`"."lock_t1"%`).Scan(&waiting)
		if qErr == nil && waiting > 0 {
			observedLockWait = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !observedLockWait {
		_ = lockTx.Rollback(context.Background())
		t.Fatalf("timed out waiting to observe PG DROP TABLE waiting on lock in pg_stat_activity")
	}

	// Bound combined Disconnect + cleanup wait so neither can block past the deadline.
	discDeadline := time.Now().Add(5 * time.Second)
	discStart := time.Now()
	discDone := make(chan struct{})
	go func() {
		st.connSvc.Disconnect(lockConn.ID)
		close(discDone)
	}()

	var lockRes dropOut
	select {
	case lockRes = <-doneCh:
	case <-time.After(time.Until(discDeadline)):
		_ = lockTx.Rollback(context.Background())
		t.Fatalf("PG DropObjects did NOT abort promptly after Disconnect while waiting on lock")
	}
	select {
	case <-discDone:
	case <-time.After(time.Until(discDeadline)):
		_ = lockTx.Rollback(context.Background())
		t.Fatalf("PG Disconnect blocked past deadline")
	}
	if time.Since(discStart) > 3*time.Second {
		t.Fatalf("expected prompt abort on PG Disconnect, took %v", time.Since(discStart))
	}
	if lockRes.err != nil {
		t.Fatalf("PG disconnect drop returned unexpected transport error: %v", lockRes.err)
	}
	// Step 0 was still waiting to lock lock_t1 before its DROP, inside its own transaction, so its DROP was
	// never sent and nothing needs to be verified.
	if lockRes.rep.RequireInspectDDL ||
		lockRes.rep.StepResults[0].Outcome != dto.StepNotRun ||
		lockRes.rep.StepResults[1].Outcome != dto.StepNotRun {
		t.Fatalf("expected step0=not_run step1=not_run on PG disconnect, got %+v", lockRes.rep)
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback PG lock tx: %v", err)
	}
	var lockT1Cnt, lockT2Cnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.lock_t1`, schemaName)).Scan(&lockT1Cnt); err != nil {
		t.Fatalf("query lock_t1 after disconnect: %v", err)
	}
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.lock_t2`, schemaName)).Scan(&lockT2Cnt); err != nil {
		t.Fatalf("query lock_t2 after disconnect: %v", err)
	}
	if lockT1Cnt != 1 || lockT2Cnt != 1 {
		t.Fatalf("lock_t1 and lock_t2 MUST remain untouched after disconnect aborted the batch, got lock_t1=%d lock_t2=%d", lockT1Cnt, lockT2Cnt)
	}

	// 6. Real TCP partial-response drop proxy on TRUNCATE TABLE. The TRUNCATE runs inside its own transaction,
	// so losing the connection after it was sent but before COMMIT rolls it back: the report says so, the rows
	// stay, and nothing needs to be verified. The PG wire tracker still sees the partial response.
	px := startSQLPrefixDropProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	pxConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-proxy",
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
	prevNet, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: pxConn.ID,
		Database:     "sqlm_demo",
		Schema:       schemaName,
		Tables:       []string{"drop_net_target"},
	})
	if err != nil {
		t.Fatalf("preview proxy truncate: %v", err)
	}
	px.ArmPrefix("TRUNCATE TABLE")
	repNet, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   pxConn.ID,
		Database:       "sqlm_demo",
		Schema:         schemaName,
		Tables:         []string{"drop_net_target"},
		TargetSnapshot: prevNet.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("proxy TruncateTables unexpected err: %v", err)
	}
	if errMsg := px.relayWriteErr.Load(); errMsg != nil {
		t.Fatalf("PG proxy failed to relay 1 partial response byte: %s", *errMsg)
	}
	if !px.relayedOneByte.Load() {
		t.Fatalf("PG proxy did not observe 1-byte partial response relay")
	}
	if lastPG := st.lastConn(dto.EnginePostgres); lastPG == nil || !lastPG.WriteSent() || lastPG.WriteSentWithoutResponse() {
		t.Fatalf("expected PG wire tracker WriteSent()==true && WriteSentWithoutResponse()==false after partial response, got conn=%v writeSent=%v writeSentWithoutResp=%v",
			lastPG != nil, lastPG != nil && lastPG.WriteSent(), lastPG != nil && lastPG.WriteSentWithoutResponse())
	}
	if repNet.OverallStatus != "rolled_back" || repNet.RequireInspectDDL ||
		repNet.StepResults[0].Outcome != dto.StepRolledBack || repNet.StepResults[0].RecoveryFact != "" {
		t.Fatalf("expected a TRUNCATE cut before COMMIT to be reported rolled back, got %+v", repNet)
	}
	var netRows int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.drop_net_target`, schemaName)).Scan(&netRows); err != nil || netRows != 2 {
		t.Fatalf("a TRUNCATE whose transaction never committed must leave the rows, got %d (err %v)", netRows, err)
	}

	// 6b. The connection is cut after COMMIT reached the server: only now is the outcome unknown, and the report
	// asks to check the table data. The server did commit, so the rows are gone.
	prevCommit, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: pxConn.ID,
		Database:     "sqlm_demo",
		Schema:       schemaName,
		Tables:       []string{"drop_net_commit"},
	})
	if err != nil {
		t.Fatalf("preview proxy truncate before COMMIT cut: %v", err)
	}
	px.relayedOneByte.Store(false)
	px.ArmPrefix("COMMIT")
	repCommit, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
		ConnectionID:   pxConn.ID,
		Database:       "sqlm_demo",
		Schema:         schemaName,
		Tables:         []string{"drop_net_commit"},
		TargetSnapshot: prevCommit.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("proxy TruncateTables with COMMIT cut: %v", err)
	}
	if !px.relayedOneByte.Load() {
		t.Fatalf("PG proxy never cut the connection on COMMIT")
	}
	if repCommit.OverallStatus != "outcome_unknown" || !repCommit.RequireInspectDDL ||
		repCommit.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
		repCommit.StepResults[0].RecoveryFact != "verify_table_data" {
		t.Fatalf("expected a COMMIT without an answer to yield outcome_unknown + verify_table_data, got %+v", repCommit)
	}
	var commitRows int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.drop_net_commit`, schemaName)).Scan(&commitRows); err != nil || commitRows != 0 {
		t.Fatalf("COMMIT reached the server, so drop_net_commit must be empty, got %d (err %v)", commitRows, err)
	}
}

// TestRealDBCleanup_PostgresViewMatViewDependencyOrder drops PostgreSQL views and materialized views that
// depend on each other in both directions with the default options (RESTRICT, stop on first error) and
// asserts every selected object is gone, i.e. execution ordered the per-object steps from the live pg_depend
// graph, including dependencies that only go through a row type, an array type, an index or a column
// default. Mutually dependent selections must be rejected before any DROP is dispatched. The schema name
// keeps a leading space so the dependency read must use the exact schema name.
func TestRealDBCleanup_PostgresViewMatViewDependencyOrder(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget realDBTarget
	for _, tgt := range realDBTargets() {
		if tgt.engine == dto.EnginePostgres {
			pgTarget = tgt
			break
		}
	}
	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg superuser: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	schemaName := " cln_pgdep_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	qs := `"` + schemaName + `"`
	t.Cleanup(func() {
		if _, derr := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, qs)); derr != nil {
			t.Errorf("cleanup DROP SCHEMA %s failed: %v", qs, derr)
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, qs),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, qs, pgTarget.rwUser),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg schema setup %q failed: %v", q, err)
		}
	}

	// Create every object as the cleanup user so it owns (and may drop) all of them.
	rwConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/sqlm_demo?sslmode=disable", pgTarget.rwUser, pgTarget.rwPass, pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg rw user: %v", err)
	}
	t.Cleanup(func() { _ = rwConn.Close(context.Background()) })
	for _, q := range []string{
		fmt.Sprintf(`CREATE TABLE %s.dep_src (id INT PRIMARY KEY)`, qs),
		fmt.Sprintf(`INSERT INTO %s.dep_src VALUES (1), (2)`, qs),
		// 1. materialized view reads view (name needs quoting)
		fmt.Sprintf(`CREATE VIEW %s."v1 ""base""" AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv1_on_v AS SELECT id FROM %s."v1 ""base"""`, qs, qs),
		// 2. view reads materialized view
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv2_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.v2_on_mv AS SELECT id FROM %s.mv2_base`, qs, qs),
		// 3. chain crossing both directions: mv3_top -> v3_mid -> mv3_base
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv3_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.v3_mid AS SELECT id FROM %s.mv3_base`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv3_top AS SELECT id FROM %s.v3_mid`, qs, qs),
		// 4. same shape as 1, dropped with ContinueOnError
		fmt.Sprintf(`CREATE VIEW %s.v4_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv4_on_v AS SELECT id FROM %s.v4_base`, qs, qs),
		// 5. an unselected dependent must still block the RESTRICT drop of its base view
		fmt.Sprintf(`CREATE VIEW %s.v5_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv5_on_v AS SELECT id FROM %s.v5_base`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.v5_unselected AS SELECT id FROM %s.v5_base`, qs, qs),
		// 6. matview reaches its base view only through the view's row type
		fmt.Sprintf(`CREATE VIEW %s.v6_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv6_type AS SELECT NULL::%s.v6_base AS payload`, qs, qs),
		// 7. matview column of the view's array-of-row type
		fmt.Sprintf(`CREATE VIEW %s.v7_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv7_arr AS SELECT NULL::%s.v7_base[] AS payloads`, qs, qs),
		// 8. matview index expression using the view's row type
		fmt.Sprintf(`CREATE VIEW %s.v8_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.mv8_idx AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE INDEX mv8_idx_expr ON %s.mv8_idx (((ROW(id)::%s.v8_base) IS NULL))`, qs, qs),
		// 9. view column default using another view's row type
		fmt.Sprintf(`CREATE VIEW %s.v9_base AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.v9_def AS SELECT id, NULL::text AS t FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`ALTER VIEW %s.v9_def ALTER COLUMN t SET DEFAULT ((ROW(1)::%s.v9_base)::text)`, qs, qs),
		// 10. views that depend on each other (only possible through CREATE OR REPLACE VIEW) + unrelated matview
		fmt.Sprintf(`CREATE VIEW %s.c10_a AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.c10_b AS SELECT id FROM %s.c10_a`, qs, qs),
		fmt.Sprintf(`CREATE OR REPLACE VIEW %s.c10_a AS SELECT id FROM %s.c10_b`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.c10_m AS SELECT id FROM %s.dep_src`, qs, qs),
		// 10b. views that depend on each other while a selected matview depends on the cycle
		fmt.Sprintf(`CREATE VIEW %s.c10b_a AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.c10b_b AS SELECT id FROM %s.c10b_a`, qs, qs),
		fmt.Sprintf(`CREATE OR REPLACE VIEW %s.c10b_a AS SELECT id FROM %s.c10b_b`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.c10b_m AS SELECT NULL::%s.c10b_a AS payload`, qs, qs),
		// 11. a view and a materialized view that depend on each other + unrelated view and matview
		fmt.Sprintf(`CREATE VIEW %s.c11_v AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.c11_mv AS SELECT id FROM %s.c11_v`, qs, qs),
		fmt.Sprintf(`CREATE OR REPLACE VIEW %s.c11_v AS SELECT id FROM %s.c11_mv`, qs, qs),
		fmt.Sprintf(`CREATE VIEW %s.c11_w AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.c11_m2 AS SELECT id FROM %s.dep_src`, qs, qs),
		// 11a. the same kind of cycle, plus an unrelated matview, dropped continuing on error
		fmt.Sprintf(`CREATE VIEW %s.c11a_v AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.c11a_mv AS SELECT id FROM %s.c11a_v`, qs, qs),
		fmt.Sprintf(`CREATE OR REPLACE VIEW %s.c11a_v AS SELECT id FROM %s.c11a_mv`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.c11a_free AS SELECT id FROM %s.dep_src`, qs, qs),
		// 12. CASCADE batch next to a target that never existed
		fmt.Sprintf(`CREATE VIEW %s.x12_v AS SELECT id FROM %s.dep_src`, qs, qs),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.x12_m AS SELECT id FROM %s.dep_src`, qs, qs),
	} {
		if _, err := rwConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg object setup %q failed: %v", q, err)
		}
	}

	// The driver must report exactly the dependencies RESTRICT enforces, whatever object they go through.
	rawPGConn, err := pgdrv.NewOpener().Open(ctx, driver.ResolvedConfig{
		Engine:   dto.EnginePostgres,
		Host:     pgTarget.host,
		Port:     pgTarget.port,
		Username: pgTarget.rwUser,
		Password: pgTarget.rwPass,
		Database: "sqlm_demo",
		TLS:      dto.TLSConfig{Mode: "disable"},
	})
	if err != nil {
		t.Fatalf("open raw PG conn for dependency read: %v", err)
	}
	t.Cleanup(func() { _ = rawPGConn.Close() })
	allViews := []string{
		`v1 "base"`, "mv1_on_v", "mv2_base", "v2_on_mv", "mv3_base", "v3_mid", "mv3_top", "v4_base", "mv4_on_v",
		"v5_base", "mv5_on_v", "v5_unselected", "v6_base", "mv6_type", "v7_base", "mv7_arr", "v8_base", "mv8_idx",
		"v9_base", "v9_def", "c10_a", "c10_b", "c10_m", "c10b_a", "c10b_b", "c10b_m", "c11_v", "c11_mv", "c11_w",
		"c11_m2", "x12_v", "x12_m",
	}
	deps, err := rawPGConn.(driver.ViewDependencyInspector).ListViewDependencies(ctx, schemaName, allViews)
	if err != nil {
		t.Fatalf("ListViewDependencies: %v", err)
	}
	gotEdges := make([]string, 0, len(deps))
	for _, d := range deps {
		gotEdges = append(gotEdges, d.Dependent+" -> "+d.Referenced)
	}
	slices.Sort(gotEdges)
	wantEdges := []string{
		"c10_a -> c10_b", "c10_b -> c10_a", "c10b_a -> c10b_b", "c10b_b -> c10b_a", "c10b_m -> c10b_a",
		"c11_mv -> c11_v", "c11_v -> c11_mv",
		`mv1_on_v -> v1 "base"`, "mv3_top -> v3_mid", "mv4_on_v -> v4_base", "mv5_on_v -> v5_base",
		"mv6_type -> v6_base", "mv7_arr -> v7_base", "mv8_idx -> v8_base", "v2_on_mv -> mv2_base",
		"v3_mid -> mv3_base", "v5_unselected -> v5_base", "v9_def -> v9_base",
	}
	slices.Sort(wantEdges)
	if strings.Join(gotEdges, "\n") != strings.Join(wantEdges, "\n") {
		t.Fatalf("unexpected dependency edges:\n got: %q\nwant: %q", gotEdges, wantEdges)
	}

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-view-dependency-order",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})

	dropWith := func(objs []dto.ObjectRef, cascade, continueOnError bool) (dto.CleanupPreview, dto.MigrationReport, error) {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:          dto.CleanupActionDrop,
			ConnectionID:    pgConn.ID,
			Database:        "sqlm_demo",
			Schema:          schemaName,
			Objects:         objs,
			Cascade:         cascade,
			ContinueOnError: continueOnError,
		})
		if err != nil {
			t.Fatalf("preview drop %+v: %v", objs, err)
		}
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:    pgConn.ID,
			Database:        "sqlm_demo",
			Schema:          schemaName,
			Objects:         objs,
			Cascade:         cascade,
			ContinueOnError: continueOnError,
			TargetSnapshot:  prev.TargetSnapshot,
		})
		if err != nil {
			return prev, rep, err
		}
		// Every executed statement is one of the previewed statements; only the order may differ.
		previewed := make(map[string]bool, len(prev.Steps))
		for _, s := range prev.Steps {
			previewed[s.SQL] = true
		}
		if len(rep.StepResults) != len(prev.Steps) {
			t.Fatalf("expected %d steps in report, got %+v", len(prev.Steps), rep.StepResults)
		}
		for i, res := range rep.StepResults {
			if res.Index != i || !previewed[res.SQL] {
				t.Fatalf("report step %d is not a renumbered previewed statement: %+v", i, res)
			}
		}
		return prev, rep, nil
	}
	drop := func(objs []dto.ObjectRef, continueOnError bool) (dto.CleanupPreview, dto.MigrationReport, error) {
		t.Helper()
		return dropWith(objs, false, continueOnError)
	}
	// mustDrop is drop for selections whose per-object steps are ordered at execution time.
	mustDrop := func(objs []dto.ObjectRef, continueOnError bool) (dto.CleanupPreview, dto.MigrationReport) {
		t.Helper()
		prev, rep, err := drop(objs, continueOnError)
		if err != nil {
			t.Fatalf("DropObjects %+v: %v", objs, err)
		}
		if !hasViewDependencyWarning(prev.Warnings) {
			t.Fatalf("expected dependency-order warning in preview, got %q", prev.Warnings)
		}
		return prev, rep
	}
	stepTargets := func(rep dto.MigrationReport) []string {
		out := make([]string, 0, len(rep.StepResults))
		for _, res := range rep.StepResults {
			out = append(out, strings.Join(res.Targets, ","))
		}
		return out
	}
	remaining := func(names ...string) []string {
		t.Helper()
		rows, err := adminConn.Query(ctx, `
			SELECT c.relname FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = ANY($2)
			ORDER BY c.relname`, schemaName, names)
		if err != nil {
			t.Fatalf("query remaining PG objects: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatalf("scan remaining PG object: %v", err)
			}
			out = append(out, n)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate remaining PG objects: %v", err)
		}
		return out
	}
	assertOrder := func(label string, got []string, want ...string) {
		t.Helper()
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("%s: executed order %q, want %q", label, got, want)
		}
	}

	// 1. mv1_on_v reads "v1 "base"": the preview lists the view first, execution drops the matview first.
	prev1, rep1 := mustDrop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: `v1 "base"`},
		{Kind: dto.ObjectMatView, Name: "mv1_on_v"},
	}, false)
	if prev1.Steps[0].SQL != fmt.Sprintf(`DROP VIEW %s."v1 ""base""" RESTRICT`, qs) {
		t.Fatalf("unexpected first preview step: %s", prev1.Steps[0].SQL)
	}
	if rep1.OverallStatus != "succeeded" {
		t.Fatalf("matview-on-view drop must succeed under RESTRICT, got %+v", rep1)
	}
	assertOrder("matview reads view", stepTargets(rep1), "mv1_on_v", `v1 "base"`)
	if left := remaining(`v1 "base"`, "mv1_on_v"); len(left) != 0 {
		t.Fatalf("expected both objects dropped, still present: %q", left)
	}

	// 2. v2_on_mv reads mv2_base: the preview order (views first) is already correct and is kept.
	_, rep2 := mustDrop([]dto.ObjectRef{
		{Kind: dto.ObjectMatView, Name: "mv2_base"},
		{Kind: dto.ObjectView, Name: "v2_on_mv"},
	}, false)
	if rep2.OverallStatus != "succeeded" {
		t.Fatalf("view-on-matview drop must succeed under RESTRICT, got %+v", rep2)
	}
	assertOrder("view reads matview", stepTargets(rep2), "v2_on_mv", "mv2_base")
	if left := remaining("mv2_base", "v2_on_mv"); len(left) != 0 {
		t.Fatalf("expected both objects dropped, still present: %q", left)
	}

	// 3. Chain crossing both directions in one batch.
	_, rep3 := mustDrop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "v3_mid"},
		{Kind: dto.ObjectMatView, Name: "mv3_base"},
		{Kind: dto.ObjectMatView, Name: "mv3_top"},
	}, false)
	if rep3.OverallStatus != "succeeded" {
		t.Fatalf("dependency chain drop must succeed under RESTRICT, got %+v", rep3)
	}
	assertOrder("chain", stepTargets(rep3), "mv3_top", "v3_mid", "mv3_base")
	if left := remaining("v3_mid", "mv3_base", "mv3_top"); len(left) != 0 {
		t.Fatalf("expected the whole chain dropped, still present: %q", left)
	}

	// 4. ContinueOnError uses the same ordering, so the base view is not left behind.
	_, rep4 := mustDrop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "v4_base"},
		{Kind: dto.ObjectMatView, Name: "mv4_on_v"},
	}, true)
	if rep4.OverallStatus != "succeeded" {
		t.Fatalf("continue-on-error drop must succeed, got %+v", rep4)
	}
	assertOrder("continue on error", stepTargets(rep4), "mv4_on_v", "v4_base")
	if left := remaining("v4_base", "mv4_on_v"); len(left) != 0 {
		t.Fatalf("expected both objects dropped, still present: %q", left)
	}

	// 5. RESTRICT is kept: the unselected v5_unselected still blocks v5_base after mv5_on_v is dropped.
	_, rep5 := mustDrop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "v5_base"},
		{Kind: dto.ObjectMatView, Name: "mv5_on_v"},
	}, false)
	if rep5.OverallStatus != "partial_applied" ||
		rep5.StepResults[0].Outcome != dto.StepApplied ||
		rep5.StepResults[1].Outcome != dto.StepFailed {
		t.Fatalf("expected [applied mv5_on_v, failed v5_base] under RESTRICT, got %+v", rep5)
	}
	assertOrder("unselected dependent", stepTargets(rep5), "mv5_on_v", "v5_base")
	if left := remaining("v5_base", "mv5_on_v", "v5_unselected"); strings.Join(left, ",") != "v5_base,v5_unselected" {
		t.Fatalf("expected v5_base and v5_unselected to remain, got %q", left)
	}

	// 6-9. Dependencies that only go through a row type, an array type, an index or a column default.
	for _, tc := range []struct {
		label           string
		objs            []dto.ObjectRef
		continueOnError bool
		wantOrder       []string
	}{
		{
			label:     "row type only",
			objs:      []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v6_base"}, {Kind: dto.ObjectMatView, Name: "mv6_type"}},
			wantOrder: []string{"mv6_type", "v6_base"},
		},
		{
			label:     "array of row type",
			objs:      []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v7_base"}, {Kind: dto.ObjectMatView, Name: "mv7_arr"}},
			wantOrder: []string{"mv7_arr", "v7_base"},
		},
		{
			label:     "index expression",
			objs:      []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v8_base"}, {Kind: dto.ObjectMatView, Name: "mv8_idx"}},
			wantOrder: []string{"mv8_idx", "v8_base"},
		},
		{
			label:           "column default",
			objs:            []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v9_base"}, {Kind: dto.ObjectView, Name: "v9_def"}},
			continueOnError: true,
			wantOrder:       []string{"v9_def", "v9_base"},
		},
	} {
		_, rep := mustDrop(tc.objs, tc.continueOnError)
		if rep.OverallStatus != "succeeded" {
			t.Fatalf("%s: drop must succeed under RESTRICT, got %+v", tc.label, rep)
		}
		assertOrder(tc.label, stepTargets(rep), tc.wantOrder...)
		if left := remaining(tc.wantOrder...); len(left) != 0 {
			t.Fatalf("%s: expected both objects dropped, still present: %q", tc.label, left)
		}
	}

	// 10. Mutually dependent views plus an unrelated matview: rejected before any DROP, nothing dropped.
	_, _, err10 := drop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c10_a"},
		{Kind: dto.ObjectView, Name: "c10_b"},
		{Kind: dto.ObjectMatView, Name: "c10_m"},
	}, false)
	assertAppErrorCode(t, err10, dto.ErrInvalidArgument)
	if msg := err10.Error(); !strings.Contains(msg, "c10_a、c10_b") || !strings.Contains(msg, "DROP VIEW") ||
		!strings.Contains(msg, "尚未执行任何删除语句") || strings.Contains(msg, "c10_m") {
		t.Fatalf("unexpected cycle error: %v", err10)
	}
	if left := remaining("c10_a", "c10_b", "c10_m"); strings.Join(left, ",") != "c10_a,c10_b,c10_m" {
		t.Fatalf("cycle rejection must not drop anything, remaining %q", left)
	}
	// Following the hint (only the two views) merges them into one statement that succeeds.
	prev10, rep10, err := drop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c10_a"},
		{Kind: dto.ObjectView, Name: "c10_b"},
	}, false)
	if err != nil || rep10.OverallStatus != "succeeded" || len(prev10.Steps) != 1 || hasViewDependencyWarning(prev10.Warnings) {
		t.Fatalf("expected one merged DROP VIEW for the cyclic views, got err=%v preview=%+v report=%+v", err, prev10, rep10)
	}
	if left := remaining("c10_a", "c10_b", "c10_m"); strings.Join(left, ",") != "c10_m" {
		t.Fatalf("expected only c10_m to remain, got %q", left)
	}

	// 10b. The cycle hint must name the selected matview that depends on the cycle: dropping only the cycle
	// while c10b_m still exists is refused, dropping c10b_m first and then the cycle succeeds.
	_, _, err10b := drop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c10b_a"},
		{Kind: dto.ObjectView, Name: "c10b_b"},
		{Kind: dto.ObjectMatView, Name: "c10b_m"},
	}, false)
	assertAppErrorCode(t, err10b, dto.ErrInvalidArgument)
	if msg := err10b.Error(); !strings.Contains(msg, "c10b_a、c10b_b") || !strings.Contains(msg, "请先删除依赖它们的 c10b_m") {
		t.Fatalf("cycle hint must ask to drop c10b_m first, got: %v", err10b)
	}
	if _, repCycleOnly, err := drop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c10b_a"},
		{Kind: dto.ObjectView, Name: "c10b_b"},
	}, false); err != nil || repCycleOnly.OverallStatus != "failed" {
		t.Fatalf("dropping only the cycle while c10b_m depends on it must be refused, got err=%v report=%+v", err, repCycleOnly)
	}
	if _, repDependent, err := drop([]dto.ObjectRef{{Kind: dto.ObjectMatView, Name: "c10b_m"}}, false); err != nil || repDependent.OverallStatus != "succeeded" {
		t.Fatalf("dropping c10b_m first must succeed, got err=%v report=%+v", err, repDependent)
	}
	if _, repCycle, err := drop([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c10b_a"},
		{Kind: dto.ObjectView, Name: "c10b_b"},
	}, false); err != nil || repCycle.OverallStatus != "succeeded" {
		t.Fatalf("dropping the cycle after its dependent must succeed, got err=%v report=%+v", err, repCycle)
	}
	if left := remaining("c10b_a", "c10b_b", "c10b_m"); len(left) != 0 {
		t.Fatalf("expected the whole group dropped, still present: %q", left)
	}

	// 11a. Continuing on error, such a cycle is not rejected up front: the unrelated matview goes first, then
	// PostgreSQL refuses each DROP of the cycle with 2BP01 under RESTRICT, in the order tried. The fake cleanup
	// test injects these refusals at the same positions.
	_, rep11a, err := dropWith([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c11a_v"},
		{Kind: dto.ObjectMatView, Name: "c11a_mv"},
		{Kind: dto.ObjectMatView, Name: "c11a_free"},
	}, false, true)
	if err != nil {
		t.Fatalf("continue-on-error drop of a cycle: %v", err)
	}
	if rep11a.OverallStatus != "partial_applied" {
		t.Fatalf("expected the cycle batch partially applied, got %+v", rep11a)
	}
	assertOrder("cycle continuing on error", stepTargets(rep11a), "c11a_free", "c11a_v", "c11a_mv")
	for i, want := range []dto.StepOutcome{dto.StepApplied, dto.StepFailed, dto.StepFailed} {
		res := rep11a.StepResults[i]
		if res.Outcome != want {
			t.Fatalf("cycle step %d outcome %s, want %s (report %+v)", i, res.Outcome, want, rep11a.StepResults)
		}
		if want == dto.StepFailed && (res.ErrorCode != dto.ErrInternal || !strings.Contains(res.RawDBError, "2BP01")) {
			t.Fatalf("cycle step %d must keep the RESTRICT refusal 2BP01, got code=%q raw=%q", i, res.ErrorCode, res.RawDBError)
		}
	}
	if left := remaining("c11a_v", "c11a_mv", "c11a_free"); strings.Join(left, ",") != "c11a_mv,c11a_v" {
		t.Fatalf("only the unrelated matview may be dropped, remaining %q", left)
	}

	// 11. A view and a matview that depend on each other cannot be dropped under RESTRICT at all.
	cycle11 := []dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "c11_v"},
		{Kind: dto.ObjectMatView, Name: "c11_mv"},
		{Kind: dto.ObjectView, Name: "c11_w"},
		{Kind: dto.ObjectMatView, Name: "c11_m2"},
	}
	_, _, err11 := drop(cycle11, false)
	assertAppErrorCode(t, err11, dto.ErrInvalidArgument)
	if msg := err11.Error(); !strings.Contains(msg, "c11_v、c11_mv") || !strings.Contains(msg, "CASCADE") ||
		!strings.Contains(msg, "尚未执行任何删除语句") || strings.Contains(msg, "c11_w") || strings.Contains(msg, "c11_m2") {
		t.Fatalf("unexpected cross-kind cycle error: %v", err11)
	}
	if left := remaining("c11_v", "c11_mv", "c11_w", "c11_m2"); strings.Join(left, ",") != "c11_m2,c11_mv,c11_v,c11_w" {
		t.Fatalf("cycle rejection must not drop anything, remaining %q", left)
	}
	// Following the hint with CASCADE: DROP VIEW ... CASCADE also removes c11_mv, which is then recognized as
	// already removed, and the independent c11_m2 still gets its own statement.
	prev11, rep11, err := dropWith(cycle11, true, false)
	if err != nil || rep11.OverallStatus != "succeeded" {
		t.Fatalf("CASCADE drop of the cycle must complete, got err=%v report=%+v", err, rep11)
	}
	wantSQL11 := []string{
		fmt.Sprintf(`DROP VIEW %s."c11_v", %s."c11_w" CASCADE`, qs, qs),
		fmt.Sprintf(`DROP MATERIALIZED VIEW %s."c11_mv" CASCADE`, qs),
		fmt.Sprintf(`DROP MATERIALIZED VIEW %s."c11_m2" CASCADE`, qs),
	}
	for i, want := range wantSQL11 {
		if prev11.Steps[i].SQL != want || rep11.StepResults[i].SQL != want || rep11.StepResults[i].Outcome != dto.StepApplied {
			t.Fatalf("CASCADE step %d: want %q applied, got preview=%+v report=%+v", i, want, prev11.Steps, rep11.StepResults)
		}
	}
	if left := remaining("c11_v", "c11_mv", "c11_w", "c11_m2"); len(left) != 0 {
		t.Fatalf("expected the whole CASCADE batch dropped, still present: %q", left)
	}

	// 12. The existed-before-step-0 check still rejects a target that never existed.
	_, rep12, err := dropWith([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "x12_v"},
		{Kind: dto.ObjectMatView, Name: "x12_missing"},
		{Kind: dto.ObjectMatView, Name: "x12_m"},
	}, true, false)
	if err != nil || rep12.OverallStatus != "partial_applied" ||
		rep12.StepResults[0].Outcome != dto.StepApplied ||
		rep12.StepResults[1].Outcome != dto.StepFailed ||
		rep12.StepResults[2].Outcome != dto.StepNotRun {
		t.Fatalf("expected [applied, failed missing target, not_run], got err=%v report=%+v", err, rep12)
	}
	if left := remaining("x12_v", "x12_m"); strings.Join(left, ",") != "x12_m" {
		t.Fatalf("expected only x12_m to remain after the stop, got %q", left)
	}
}

// realPGSetup returns the PG 16 target, a superuser connection and a fresh schema (dropped on cleanup) in
// which the cleanup user may create objects.
func realPGSetup(t *testing.T, prefix string) (realDBTarget, *pgx.Conn, string) {
	t.Helper()
	ctx := context.Background()
	var pgTarget realDBTarget
	for _, tgt := range realDBTargets() {
		if tgt.engine == dto.EnginePostgres {
			pgTarget = tgt
			break
		}
	}
	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg superuser: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })
	schemaName := prefix + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() {
		if _, derr := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName)); derr != nil {
			t.Errorf("cleanup DROP SCHEMA %s failed: %v", schemaName, derr)
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, schemaName),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, schemaName, pgTarget.rwUser),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg schema setup %q failed: %v", q, err)
		}
	}
	return pgTarget, adminConn, schemaName
}

// realPGExecAsCleanupUser runs setup statements as the cleanup user so it owns (and may drop) the objects.
func realPGExecAsCleanupUser(t *testing.T, pgTarget realDBTarget, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	rwConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/sqlm_demo?sslmode=disable", pgTarget.rwUser, pgTarget.rwPass, pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg rw user: %v", err)
	}
	defer func() { _ = rwConn.Close(context.Background()) }()
	for _, q := range stmts {
		if _, err := rwConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg object setup %q failed: %v", q, err)
		}
	}
}

// The evidence read before step 0 follows pg_depend the way DROP does: RESTRICT only takes owned sequences
// and partitions along, CASCADE also takes normal dependents, and a target that does not exist has no OID.
func TestRealDBCleanup_PostgresDropEvidenceRead(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_pgev_")
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE TABLE %s.ev_orders (id SERIAL PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.ev_ident (id INT GENERATED ALWAYS AS IDENTITY PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.ev_child (extra INT) INHERITS (%s.ev_orders)`, schemaName, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.ev_part (k INT) PARTITION BY RANGE (k)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.ev_part_1 PARTITION OF %s.ev_part FOR VALUES FROM (0) TO (10)`, schemaName, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.ev_free_seq`, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.ev_v AS SELECT id FROM %s.ev_orders`, schemaName, schemaName),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.ev_m AS SELECT id FROM %s.ev_v`, schemaName, schemaName),
	)

	rawPGConn, err := pgdrv.NewOpener().Open(ctx, driver.ResolvedConfig{
		Engine:   dto.EnginePostgres,
		Host:     pgTarget.host,
		Port:     pgTarget.port,
		Username: pgTarget.rwUser,
		Password: pgTarget.rwPass,
		Database: "sqlm_demo",
		TLS:      dto.TLSConfig{Mode: "disable"},
	})
	if err != nil {
		t.Fatalf("open raw PG conn for the evidence read: %v", err)
	}
	t.Cleanup(func() { _ = rawPGConn.Close() })
	inspector, ok := rawPGConn.(driver.DropEvidenceInspector)
	if !ok {
		t.Fatalf("the PG driver must implement driver.DropEvidenceInspector")
	}

	wantIdentity := map[string]driver.RelationIdentity{}
	rows, err := adminConn.Query(ctx, `
		SELECT c.relname, c.oid::bigint, c.relkind::text FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1`, schemaName)
	if err != nil {
		t.Fatalf("read OIDs: %v", err)
	}
	kindOf := map[string]dto.ObjectKind{"r": dto.ObjectTable, "p": dto.ObjectTable, "v": dto.ObjectView, "m": dto.ObjectMatView, "S": dto.ObjectSequence}
	for rows.Next() {
		var name, relkind string
		var oid int64
		if err := rows.Scan(&name, &oid, &relkind); err != nil {
			t.Fatalf("scan OID: %v", err)
		}
		wantIdentity[name] = driver.RelationIdentity{OID: oid, Kind: kindOf[relkind]}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate OIDs: %v", err)
	}

	stepTargets := [][]string{
		{"ev_v"},
		{"ev_m"},
		{"ev_orders", "ev_ident", "ev_part"},
		{"ev_orders_id_seq"},
		{"ev_ident_id_seq"},
		{"ev_free_seq"},
		{"ev_part_1"},
		{"ev_child"},
		{"ev_missing"},
		// An index is a relation too, but of a kind cleanup never drops.
		{"ev_orders_pkey"},
	}
	for _, tc := range []struct {
		label   string
		cascade bool
		removes map[int][]string
	}{
		{
			label:   "RESTRICT",
			removes: map[int][]string{2: {"ev_ident_id_seq", "ev_orders_id_seq", "ev_orders_pkey", "ev_part_1"}},
		},
		{
			label:   "CASCADE",
			cascade: true,
			removes: map[int][]string{0: {"ev_m"}, 2: {"ev_child", "ev_ident_id_seq", "ev_orders_id_seq", "ev_orders_pkey", "ev_part_1"}},
		},
	} {
		ev, err := inspector.ReadDropEvidence(ctx, schemaName, tc.cascade, stepTargets)
		if err != nil {
			t.Fatalf("%s: ReadDropEvidence: %v", tc.label, err)
		}
		if len(ev.Removes) != len(stepTargets) {
			t.Fatalf("%s: expected one Removes entry per step, got %q", tc.label, ev.Removes)
		}
		for k := range stepTargets {
			if got, want := strings.Join(ev.Removes[k], ","), strings.Join(tc.removes[k], ","); got != want {
				t.Fatalf("%s: step %d %q removes %q, want %q", tc.label, k, stepTargets[k], got, want)
			}
		}
		existingTargets := 0
		for _, targets := range stepTargets {
			for _, name := range targets {
				got, existed := ev.Targets[name]
				if got != wantIdentity[name] || existed != (name != "ev_missing") {
					t.Fatalf("%s: identity of %s = %+v (present %v), want %+v", tc.label, name, got, existed, wantIdentity[name])
				}
				if existed {
					existingTargets++
				}
			}
		}
		if len(ev.Targets) != existingTargets {
			t.Fatalf("%s: expected identities of the %d existing targets only, got %v", tc.label, existingTargets, ev.Targets)
		}
	}
	if got := wantIdentity["ev_orders_pkey"]; got.OID == 0 || got.Kind != "" {
		t.Fatalf("an index must be reported with an empty kind, got %+v", got)
	}

	// A renamed relation keeps its OID; a dropped one is gone.
	for _, q := range []string{
		fmt.Sprintf(`ALTER SEQUENCE %s.ev_free_seq RENAME TO ev_free_seq_moved`, schemaName),
		fmt.Sprintf(`DROP MATERIALIZED VIEW %s.ev_m`, schemaName),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	existing, err := inspector.ExistingRelations(ctx, []int64{wantIdentity["ev_free_seq"].OID, wantIdentity["ev_m"].OID})
	if err != nil {
		t.Fatalf("ExistingRelations: %v", err)
	}
	if !existing[wantIdentity["ev_free_seq"].OID] || existing[wantIdentity["ev_m"].OID] {
		t.Fatalf("expected the renamed sequence to exist and the dropped matview to be gone, got %v", existing)
	}
}

// Another session renames or replaces a target while step 0 of the batch waits for its lock, after the evidence
// was read. A later step then reports the old name missing or taken; that only counts as applied when a
// committed earlier step proved it removed the original object. A target step 0 expects to remove is locked by
// step 0 itself, so it cannot be renamed meanwhile.
func TestRealDBCleanup_PostgresRenameDuringDropBatch(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_pgrn_")
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE TABLE %s.rn_t (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.rn_seq`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.ro_t (id SERIAL PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rm_t (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.rm_v AS SELECT id FROM %s.rm_t`, schemaName, schemaName),
		fmt.Sprintf(`CREATE MATERIALIZED VIEW %s.rm_m AS SELECT id FROM %s.rm_v`, schemaName, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rp_t (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.rp_seq`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rs_src (id INT)`, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.rs_v AS SELECT id FROM %s.rs_src`, schemaName, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rs_t (id INT)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.rs_t VALUES (1), (2)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rk_t (id INT)`, schemaName),
		fmt.Sprintf(`CREATE VIEW %s.rk_m AS SELECT id FROM %s.rk_t`, schemaName, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rl_t (id INT)`, schemaName),
	)
	lockConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg locking session: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close(context.Background()) })

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-rename-during-drop",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})

	// dropWhileStep0Waits holds ACCESS SHARE on lockRel in another session, so step 0 waits for its lock after
	// the evidence read. Once it waits, that session runs concurrent and commits, which lets the batch go on.
	dropWhileStep0Waits := func(objs []dto.ObjectRef, cascade bool, lockRel string, concurrent ...string) dto.MigrationReport {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionDrop,
			ConnectionID: pgConn.ID,
			Database:     "sqlm_demo",
			Schema:       schemaName,
			Objects:      objs,
			Cascade:      cascade,
		})
		if err != nil {
			t.Fatalf("preview drop %+v: %v", objs, err)
		}
		tx, err := lockConn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin locking transaction: %v", err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.%s IN ACCESS SHARE MODE`, schemaName, lockRel)); err != nil {
			t.Fatalf("lock %s: %v", lockRel, err)
		}
		type dropResult struct {
			rep dto.MigrationReport
			err error
		}
		done := make(chan dropResult, 1)
		go func() {
			rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:   pgConn.ID,
				Database:       "sqlm_demo",
				Schema:         schemaName,
				Objects:        objs,
				Cascade:        cascade,
				TargetSnapshot: prev.TargetSnapshot,
			})
			done <- dropResult{rep: rep, err: err}
		}()
		deadline := time.Now().Add(15 * time.Second)
		for {
			var waiting int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks WHERE relation = $1::regclass AND NOT granted`,
				schemaName+"."+lockRel).Scan(&waiting); err != nil {
				t.Fatalf("poll lock waiters: %v", err)
			}
			if waiting > 0 {
				break
			}
			select {
			case r := <-done:
				t.Fatalf("the batch finished before step 0 waited for its lock: err=%v report=%+v", r.err, r.rep)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("step 0 never waited for the lock on %s", lockRel)
			}
			time.Sleep(20 * time.Millisecond)
		}
		for _, q := range concurrent {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatalf("concurrent %q: %v", q, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit locking transaction: %v", err)
		}
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("DropObjects %+v: %v", objs, r.err)
			}
			return r.rep
		case <-time.After(30 * time.Second):
			t.Fatalf("the batch did not finish after the lock was released")
		}
		return dto.MigrationReport{}
	}
	present := func(names ...string) string {
		t.Helper()
		rows, err := adminConn.Query(ctx, `
			SELECT c.relname FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = ANY($2)
			ORDER BY c.relname`, schemaName, names)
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
	outcomes := func(rep dto.MigrationReport) string {
		out := make([]string, 0, len(rep.StepResults))
		for _, res := range rep.StepResults {
			out = append(out, string(res.Outcome))
		}
		return rep.OverallStatus + ":" + strings.Join(out, ",")
	}
	applied, failed := string(dto.StepApplied), string(dto.StepFailed)

	// 1. CASCADE: the independent sequence is renamed while DROP TABLE rn_t CASCADE waits. Its old name is
	// gone, but the table step does not remove it, so its step fails.
	rep1 := dropWhileStep0Waits([]dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "rn_t"},
		{Kind: dto.ObjectSequence, Name: "rn_seq"},
	}, true, "rn_t", fmt.Sprintf(`ALTER SEQUENCE %s.rn_seq RENAME TO rn_seq_moved`, schemaName))
	if got, want := outcomes(rep1), "partial_applied:"+applied+","+failed; got != want {
		t.Fatalf("renamed independent sequence: got %s, want %s (report %+v)", got, want, rep1)
	}
	if raw := rep1.StepResults[1].RawDBError; !strings.Contains(raw, `rn_seq" does not exist`) {
		t.Fatalf("expected the sequence step to fail on its old name, got %q", raw)
	}
	if got := present("rn_t", "rn_seq", "rn_seq_moved"); got != "rn_seq_moved" {
		t.Fatalf("expected only rn_seq_moved to remain, got %q", got)
	}

	completions := func(rep dto.MigrationReport) string {
		out := make([]string, 0, len(rep.StepResults))
		for _, res := range rep.StepResults {
			out = append(out, string(res.Completion))
		}
		return strings.Join(out, ",")
	}

	// 2. RESTRICT: the owned sequence is detached from its column while DROP TABLE ro_t waits, after step 0 has
	// locked and checked it as the object it expects to remove. Detaching needs no lock that conflicts with that
	// one. The DROP then leaves the sequence in place, so step 0 does not claim it and its own step drops it.
	rep2 := dropWhileStep0Waits([]dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "ro_t"},
		{Kind: dto.ObjectSequence, Name: "ro_t_id_seq"},
	}, false, "ro_t", fmt.Sprintf(`ALTER SEQUENCE %s.ro_t_id_seq OWNED BY NONE`, schemaName))
	if got, want := outcomes(rep2), "succeeded:"+applied+","+applied; got != want {
		t.Fatalf("detached owned sequence: got %s, want %s (report %+v)", got, want, rep2)
	}
	if got := completions(rep2); got != "explicit,explicit" {
		t.Fatalf("a detached sequence must be dropped by its own step, completions %s (report %+v)", got, rep2)
	}
	if got := present("ro_t", "ro_t_id_seq"); got != "" {
		t.Fatalf("expected both objects dropped, remaining %q", got)
	}

	// 3. CASCADE: step 0 expects DROP VIEW rm_v CASCADE to remove the selected matview and holds its lock while
	// the DROP waits, so another session cannot rename the matview meanwhile: PostgreSQL refuses the rename as a
	// deadlock or a lock timeout. The DROP then removes the matview, step 0 sees its OID gone and commits, and
	// the step of the matview sends nothing.
	prev3, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, Cascade: true,
		Objects: []dto.ObjectRef{{Kind: dto.ObjectView, Name: "rm_v"}, {Kind: dto.ObjectMatView, Name: "rm_m"}},
	})
	if err != nil {
		t.Fatalf("preview rm_v drop: %v", err)
	}
	tx3, err := lockConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin locking transaction: %v", err)
	}
	defer func() { _ = tx3.Rollback(context.Background()) }()
	if _, err := tx3.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.rm_v IN ACCESS SHARE MODE`, schemaName)); err != nil {
		t.Fatalf("lock rm_v: %v", err)
	}
	done3 := make(chan dto.MigrationReport, 1)
	go func() {
		rep, _ := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, Cascade: true,
			Objects:        []dto.ObjectRef{{Kind: dto.ObjectView, Name: "rm_v"}, {Kind: dto.ObjectMatView, Name: "rm_m"}},
			TargetSnapshot: prev3.TargetSnapshot,
		})
		done3 <- rep
	}()
	for deadline := time.Now().Add(15 * time.Second); ; {
		var waiting int
		if err := tx3.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks WHERE relation = $1::regclass AND NOT granted`,
			schemaName+".rm_v").Scan(&waiting); err != nil {
			t.Fatalf("poll lock waiters: %v", err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the DROP of rm_v never waited for its lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := tx3.Exec(ctx, `SET LOCAL lock_timeout = '300ms'`); err != nil {
		t.Fatalf("set lock_timeout: %v", err)
	}
	_, renameErr3 := tx3.Exec(ctx, fmt.Sprintf(`ALTER MATERIALIZED VIEW %s.rm_m RENAME TO rm_m_moved`, schemaName))
	var pgErr3 *pgconn.PgError
	if !errors.As(renameErr3, &pgErr3) || (pgErr3.Code != "40P01" && pgErr3.Code != "55P03") {
		t.Fatalf("renaming a matview the running step expects to remove must be refused, got %v", renameErr3)
	}
	if err := tx3.Rollback(ctx); err != nil {
		t.Fatalf("rollback locking transaction: %v", err)
	}
	select {
	case rep3 := <-done3:
		if got, want := outcomes(rep3), "succeeded:"+applied+","+applied; got != want {
			t.Fatalf("pinned dependent matview: got %s, want %s (report %+v)", got, want, rep3)
		}
		if got := completions(rep3); got != "explicit,cascaded" ||
			!slices.Equal(rep3.StepResults[1].Cascaded, []dto.CascadedTarget{{Target: "rm_m", ByStep: 0}}) {
			t.Fatalf("the matview must be attributed to step 0, completions %s (report %+v)", got, rep3)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the rm_v batch did not finish after the lock was released")
	}
	if got := present("rm_v", "rm_m", "rm_m_moved", "rm_t"); got != "rm_t" {
		t.Fatalf("expected only rm_t to remain, got %q", got)
	}

	assertTargetChanged := func(label string, res dto.MigrationStepResult) {
		t.Helper()
		if res.ErrorCode != dto.ErrSchemaChanged || !strings.Contains(res.RawDBError, "目标对象已变化") ||
			!strings.Contains(res.RawDBError, "没有删除任何对象") {
			t.Fatalf("%s: expected a changed-target failure, got code=%q raw=%q", label, res.ErrorCode, res.RawDBError)
		}
	}

	// 4. RESTRICT: while DROP TABLE rp_t waits, rp_seq is renamed and a new sequence takes its name. The new
	// sequence must not be dropped in place of the original: the step stops before its DROP.
	rep4 := dropWhileStep0Waits([]dto.ObjectRef{
		{Kind: dto.ObjectTable, Name: "rp_t"},
		{Kind: dto.ObjectSequence, Name: "rp_seq"},
	}, false, "rp_t",
		fmt.Sprintf(`ALTER SEQUENCE %s.rp_seq RENAME TO rp_seq_old`, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.rp_seq`, schemaName),
		fmt.Sprintf(`ALTER SEQUENCE %s.rp_seq OWNER TO %s`, schemaName, pgTarget.rwUser),
	)
	if got, want := outcomes(rep4), "partial_applied:"+applied+","+failed; got != want {
		t.Fatalf("replaced sequence: got %s, want %s (report %+v)", got, want, rep4)
	}
	assertTargetChanged("replaced sequence", rep4.StepResults[1])
	if got := present("rp_t", "rp_seq", "rp_seq_old"); got != "rp_seq,rp_seq_old" {
		t.Fatalf("expected the new rp_seq and the renamed original to remain, got %q", got)
	}

	// 5. A matview replaced before the CASCADE step that expects to remove it is covered by
	// TestRealDBCleanup_PostgresCascadeAttribution: while that step waits, its lock pins the name (case 3).

	// 6. RESTRICT: while DROP VIEW rs_v waits, rs_t is renamed and a new partitioned table takes its name with
	// the original attached as its partition. DROP TABLE rs_t would now drop both; the step stops instead.
	rep6 := dropWhileStep0Waits([]dto.ObjectRef{
		{Kind: dto.ObjectView, Name: "rs_v"},
		{Kind: dto.ObjectTable, Name: "rs_t"},
	}, false, "rs_v",
		fmt.Sprintf(`ALTER TABLE %s.rs_t RENAME TO rs_t_old`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.rs_t (id INT) PARTITION BY RANGE (id)`, schemaName),
		fmt.Sprintf(`ALTER TABLE %s.rs_t ATTACH PARTITION %s.rs_t_old FOR VALUES FROM (MINVALUE) TO (MAXVALUE)`, schemaName, schemaName),
		fmt.Sprintf(`ALTER TABLE %s.rs_t OWNER TO %s`, schemaName, pgTarget.rwUser),
	)
	if got, want := outcomes(rep6), "partial_applied:"+applied+","+failed; got != want {
		t.Fatalf("replaced table: got %s, want %s (report %+v)", got, want, rep6)
	}
	assertTargetChanged("replaced table", rep6.StepResults[1])
	if got := present("rs_v", "rs_t", "rs_t_old"); got != "rs_t,rs_t_old" {
		t.Fatalf("expected the new rs_t and the original rows in rs_t_old to remain, got %q", got)
	}
	var rsRows int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.rs_t_old`, schemaName)).Scan(&rsRows); err != nil || rsRows != 2 {
		t.Fatalf("the original rows must survive, got %d (err %v)", rsRows, err)
	}

	// 7. The selected matview rk_m is now a view reading the selected table. With continue-on-error and CASCADE
	// the table step would remove that view and the matview step would have been reported applied; the batch
	// is rejected before any DROP instead.
	kindObjs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "rk_t"}, {Kind: dto.ObjectMatView, Name: "rk_m"}}
	prev7, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:          dto.CleanupActionDrop,
		ConnectionID:    pgConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Objects:         kindObjs,
		Cascade:         true,
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("preview kind-changed drop: %v", err)
	}
	_, err = st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID:    pgConn.ID,
		Database:        "sqlm_demo",
		Schema:          schemaName,
		Objects:         kindObjs,
		Cascade:         true,
		ContinueOnError: true,
		TargetSnapshot:  prev7.TargetSnapshot,
	})
	assertAppErrorCode(t, err, dto.ErrSchemaChanged)
	if msg := err.Error(); !strings.Contains(msg, "rk_m 现在是视图，不是所选的物化视图") || !strings.Contains(msg, "尚未执行任何删除语句") {
		t.Fatalf("unexpected kind-changed error: %v", err)
	}
	if got := present("rk_t", "rk_m"); got != "rk_m,rk_t" {
		t.Fatalf("nothing may be dropped when a target changed kind, remaining %q", got)
	}

	// 8. Between the identity check and the DROP the step holds its lock on the target: while its DROP waits
	// for another session's ACCESS SHARE lock, that session cannot rename the target, and the DROP then
	// removes exactly the relation the step checked. PostgreSQL refuses the rename at once as a deadlock,
	// because the DROP waits for that session while the rename would wait for the step's lock; without the
	// step's lock the rename would be granted.
	rlObjs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "rl_t"}}
	prev8, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: pgConn.ID,
		Database:     "sqlm_demo",
		Schema:       schemaName,
		Objects:      rlObjs,
	})
	if err != nil {
		t.Fatalf("preview rl_t drop: %v", err)
	}
	tx8, err := lockConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin locking transaction: %v", err)
	}
	defer func() { _ = tx8.Rollback(context.Background()) }()
	if _, err := tx8.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.rl_t IN ACCESS SHARE MODE`, schemaName)); err != nil {
		t.Fatalf("lock rl_t: %v", err)
	}
	done8 := make(chan dto.MigrationReport, 1)
	go func() {
		rep, _ := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:   pgConn.ID,
			Database:       "sqlm_demo",
			Schema:         schemaName,
			Objects:        rlObjs,
			TargetSnapshot: prev8.TargetSnapshot,
		})
		done8 <- rep
	}()
	for deadline := time.Now().Add(15 * time.Second); ; {
		var waiting int
		if err := tx8.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks WHERE relation = $1::regclass AND NOT granted`,
			schemaName+".rl_t").Scan(&waiting); err != nil {
			t.Fatalf("poll lock waiters: %v", err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the DROP of rl_t never waited for its lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := tx8.Exec(ctx, `SET LOCAL lock_timeout = '300ms'`); err != nil {
		t.Fatalf("set lock_timeout: %v", err)
	}
	_, renameErr := tx8.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s.rl_t RENAME TO rl_t_old`, schemaName))
	var pgErr *pgconn.PgError
	if !errors.As(renameErr, &pgErr) || (pgErr.Code != "40P01" && pgErr.Code != "55P03") {
		t.Fatalf("renaming a target locked by the running step must be refused, got %v", renameErr)
	}
	if err := tx8.Rollback(ctx); err != nil {
		t.Fatalf("rollback locking transaction: %v", err)
	}
	select {
	case rep8 := <-done8:
		if got, want := outcomes(rep8), "succeeded:"+applied; got != want {
			t.Fatalf("pinned table: got %s, want %s (report %+v)", got, want, rep8)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the rl_t batch did not finish after the lock was released")
	}
	if got := present("rl_t", "rl_t_old"); got != "" {
		t.Fatalf("expected rl_t to be dropped under its checked name, remaining %q", got)
	}
}

// The step's locks keep relation names stable but cannot keep a schema name stable: renaming a schema takes
// no lock. A schema swapped while the DROP waits for its lock makes the DROP remove a same-named table of the
// other schema, which the check before COMMIT notices. The locks also need no privilege beyond what DROP
// needs and run no extra DDL: the schema owner drops tables of other roles, and DDL event triggers only see
// the previewed DROP statements.
func TestRealDBCleanup_PostgresGuardedDropSchemaSwapAndPrivileges(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, base := realPGSetup(t, "cln_pggs_")
	rw := pgTarget.rwUser
	other := base + "_role"
	schOwned, schA, schB, schLog := base+"_own", base+"_a", base+"_b", base+"_log"
	trigger := base + "_ddl_log"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(q, args...)); err != nil {
			t.Fatalf("%q: %v", fmt.Sprintf(q, args...), err)
		}
	}
	// Cleanups run last-in first-out: the role goes after every schema holding its objects.
	t.Cleanup(func() { _, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, other)) })
	t.Cleanup(func() {
		for _, s := range []string{schOwned, schA, schA + "_old", schB, schLog} {
			_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
		}
	})
	exec(`CREATE ROLE %s NOLOGIN`, other)
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schOwned, rw)
	exec(`CREATE TABLE %s.t_other (id INT)`, schOwned)
	exec(`ALTER TABLE %s.t_other OWNER TO %s`, schOwned, other)
	exec(`CREATE SEQUENCE %s.s_other`, schOwned)
	exec(`ALTER SEQUENCE %s.s_other OWNER TO %s`, schOwned, other)
	for _, s := range []string{schA, schB} {
		exec(`CREATE SCHEMA %s`, s)
		exec(`GRANT ALL ON SCHEMA %s TO %s`, s, rw)
	}
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE TABLE %s.t (id INT)`, schA),
		fmt.Sprintf(`INSERT INTO %s.t VALUES (1)`, schA),
		fmt.Sprintf(`CREATE TABLE %s.t (id INT)`, schB),
		fmt.Sprintf(`INSERT INTO %s.t VALUES (1), (2)`, schB),
	)

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-schema",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        rw,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})
	preview := func(schema string, objs []dto.ObjectRef) dto.CleanupPreview {
		t.Helper()
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionDrop,
			ConnectionID: pgConn.ID,
			Database:     "sqlm_demo",
			Schema:       schema,
			Objects:      objs,
		})
		if err != nil {
			t.Fatalf("preview drop %+v: %v", objs, err)
		}
		return prev
	}
	drop := func(schema string, objs []dto.ObjectRef, prev dto.CleanupPreview) dto.MigrationReport {
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:   pgConn.ID,
			Database:       "sqlm_demo",
			Schema:         schema,
			Objects:        objs,
			TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Errorf("DropObjects %+v: %v", objs, err)
		}
		return rep
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		return n
	}

	// 1. The schema owner drops a table and a sequence owned by another role, on which it has no privilege.
	// DDL event triggers fire for every session of the database, and other test packages run DDL meanwhile, so
	// the log keeps the backend PID of each command tag. A sql_drop trigger names the session that dropped the
	// objects of schOwned, i.e. the cleanup connection, and only that session's tags inside the operation window
	// count: they must be exactly the two previewed DROP statements. Another session runs unrelated DDL inside
	// the window, so the filter is what keeps it out.
	exec(`CREATE SCHEMA %s`, schLog)
	exec(`CREATE TABLE %s.ddl_log (seq SERIAL, pid INT, tag TEXT)`, schLog)
	exec(`CREATE TABLE %s.drop_log (seq SERIAL, pid INT, schema_name TEXT, object_name TEXT)`, schLog)
	exec(`CREATE FUNCTION %s.log_ddl() RETURNS event_trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN INSERT INTO %s.ddl_log (pid, tag) VALUES (pg_backend_pid(), tg_tag); END $$`, schLog, schLog)
	exec(`CREATE FUNCTION %s.log_drop() RETURNS event_trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN INSERT INTO %s.drop_log (pid, schema_name, object_name) SELECT pg_backend_pid(), d.schema_name, d.object_name FROM pg_event_trigger_dropped_objects() d; END $$`, schLog, schLog)
	exec(`CREATE EVENT TRIGGER %s ON ddl_command_start EXECUTE FUNCTION %s.log_ddl()`, trigger, schLog)
	exec(`CREATE EVENT TRIGGER %s_drop ON sql_drop EXECUTE FUNCTION %s.log_drop()`, trigger, schLog)
	t.Cleanup(func() {
		for _, tr := range []string{trigger, trigger + "_drop"} {
			_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP EVENT TRIGGER IF EXISTS %s`, tr))
		}
	})
	noiseConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg noise session: %v", err)
	}
	t.Cleanup(func() { _ = noiseConn.Close(context.Background()) })
	logProxy := startSQLHookProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	logProxy.AddHook("DROP TABLE", func() {
		for _, s := range []string{
			fmt.Sprintf(`CREATE TABLE %s.noise_t (id INT)`, schLog),
			fmt.Sprintf(`CREATE VIEW %s.noise_v AS SELECT 1 AS id`, schLog),
			fmt.Sprintf(`DROP TABLE %s.noise_t`, schLog),
		} {
			if _, err := noiseConn.Exec(context.Background(), s); err != nil {
				t.Errorf("noise %q: %v", s, err)
			}
		}
	})
	logConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-ddl-log",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            logProxy.host,
			Port:            logProxy.port,
			Username:        rw,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pgTarget.rwPass,
		UpdatePassword: true,
	})
	ownedObjs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t_other"}, {Kind: dto.ObjectSequence, Name: "s_other"}}
	windowStart := count(fmt.Sprintf(`SELECT COALESCE(MAX(seq), 0) FROM %s.ddl_log`, schLog))
	prevOwned, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: logConn.ID, Database: "sqlm_demo", Schema: schOwned, Objects: ownedObjs,
	})
	if err != nil {
		t.Fatalf("preview owned drop: %v", err)
	}
	repOwned, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: logConn.ID, Database: "sqlm_demo", Schema: schOwned, Objects: ownedObjs, TargetSnapshot: prevOwned.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects owned: %v", err)
	}
	windowEnd := count(fmt.Sprintf(`SELECT COALESCE(MAX(seq), 0) FROM %s.ddl_log`, schLog))
	for _, tr := range []string{trigger, trigger + "_drop"} {
		exec(`DROP EVENT TRIGGER %s`, tr)
	}
	if repOwned.OverallStatus != "succeeded" {
		t.Fatalf("the schema owner must be able to drop objects of other roles, got %+v", repOwned)
	}
	if fired := logProxy.HooksFired(); len(fired) != 1 || !fired[0] {
		t.Fatalf("the concurrent DDL never ran inside the window: %v", fired)
	}
	pidRows, err := adminConn.Query(ctx, fmt.Sprintf(`SELECT DISTINCT pid FROM %s.drop_log WHERE schema_name = $1`, schLog), schOwned)
	if err != nil {
		t.Fatalf("read drop log: %v", err)
	}
	var cleanupPIDs []int32
	for pidRows.Next() {
		var pid int32
		if err := pidRows.Scan(&pid); err != nil {
			t.Fatalf("scan drop log: %v", err)
		}
		cleanupPIDs = append(cleanupPIDs, pid)
	}
	pidRows.Close()
	if len(cleanupPIDs) != 1 {
		t.Fatalf("the objects of %s must have been dropped by one cleanup session, got PIDs %v", schOwned, cleanupPIDs)
	}
	tags, otherTags := ddlLogTags(t, adminConn, schLog, windowStart, windowEnd, cleanupPIDs[0])
	if problem := ddlLogProblem(tags, []string{"DROP TABLE", "DROP SEQUENCE"}); problem != "" {
		t.Fatalf("event triggers must only see the previewed DROP statements from the cleanup session: %s", problem)
	}
	if !slices.Contains(otherTags, "CREATE TABLE") || !slices.Contains(otherTags, "CREATE VIEW") || !slices.Contains(otherTags, "DROP TABLE") {
		t.Fatalf("the window must also hold the other session's DDL, which the filter keeps out, got %q", otherTags)
	}
	// Event triggers only record committed DDL (rolled-back savepoint DDL disappears from ddl_log), so also assert
	// the proxy trace of the cleanup session's pinned connection sent only the previewed DROP DDL statements.
	var proxyDDL []string
	for _, s := range logProxy.HookStatements() {
		upper := strings.ToUpper(strings.TrimSpace(s))
		for _, kw := range []string{"CREATE ", "ALTER ", "DROP ", "TRUNCATE ", "COMMENT ", "GRANT ", "REVOKE "} {
			if strings.HasPrefix(upper, kw) {
				proxyDDL = append(proxyDDL, s)
				break
			}
		}
	}
	wantProxyDDL := make([]string, len(prevOwned.Steps))
	for i, step := range prevOwned.Steps {
		wantProxyDDL[i] = step.SQL
	}
	if !slices.Equal(proxyDDL, wantProxyDDL) {
		t.Fatalf("pinned cleanup connection DDL trace = %q, want only previewed DROPs %q", proxyDDL, wantProxyDDL)
	}

	// Views that reach each other cannot be parsed (infinite recursion), so they are locked with LOCK TABLE,
	// which needs SELECT on them. Without it the step stops with a lock error and drops nothing; with it the
	// schema owner drops both views of the other role.
	exec(`CREATE VIEW %s.cv_a AS SELECT 1 AS id`, schOwned)
	exec(`CREATE VIEW %s.cv_b AS SELECT id FROM %s.cv_a`, schOwned, schOwned)
	exec(`CREATE OR REPLACE VIEW %s.cv_a AS SELECT id FROM %s.cv_b`, schOwned, schOwned)
	exec(`ALTER VIEW %s.cv_a OWNER TO %s`, schOwned, other)
	exec(`ALTER VIEW %s.cv_b OWNER TO %s`, schOwned, other)
	cycleObjs := []dto.ObjectRef{{Kind: dto.ObjectView, Name: "cv_a"}, {Kind: dto.ObjectView, Name: "cv_b"}}
	repNoPriv := drop(schOwned, cycleObjs, preview(schOwned, cycleObjs))
	if len(repNoPriv.StepResults) != 1 || repNoPriv.StepResults[0].Outcome != dto.StepFailed ||
		!strings.Contains(repNoPriv.StepResults[0].RawDBError, "只能用 LOCK TABLE 加锁") ||
		!strings.Contains(repNoPriv.StepResults[0].RawDBError, "没有发出 DROP 语句") {
		t.Fatalf("expected a lock failure that says no DROP was sent, got %+v", repNoPriv)
	}
	viewsLeft := fmt.Sprintf(`SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = '%s' AND c.relname IN ('cv_a', 'cv_b')`, schOwned)
	if got := count(viewsLeft); got != 2 {
		t.Fatalf("both cyclic views must remain after the lock failure, got %d", got)
	}
	exec(`GRANT SELECT ON %s.cv_a, %s.cv_b TO %s`, schOwned, schOwned, rw)
	if repCycle := drop(schOwned, cycleObjs, preview(schOwned, cycleObjs)); repCycle.OverallStatus != "succeeded" {
		t.Fatalf("with SELECT the cyclic views must be locked by LOCK TABLE and dropped, got %+v", repCycle)
	}
	if got := count(viewsLeft); got != 0 {
		t.Fatalf("expected both cyclic views dropped, %d left", got)
	}

	// 2. While the DROP of schA.t waits for another session's ACCESS SHARE lock, schA is renamed away and schB
	// takes over its name. The DROP then resolves schA.t to schB's table; the check before COMMIT finds the
	// checked table still there and rolls the step back, so both tables keep their rows.
	tObjs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t"}}
	prevA := preview(schA, tObjs)
	var oidA int64
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT '%s.t'::regclass::oid::bigint`, schA)).Scan(&oidA); err != nil {
		t.Fatalf("read OID of %s.t: %v", schA, err)
	}
	lockConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg locking session: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close(context.Background()) })
	lockTx, err := lockConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin locking transaction: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	if _, err := lockTx.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.t IN ACCESS SHARE MODE`, schA)); err != nil {
		t.Fatalf("lock %s.t: %v", schA, err)
	}
	done := make(chan dto.MigrationReport, 1)
	go func() { done <- drop(schA, tObjs, prevA) }()
	for deadline := time.Now().Add(15 * time.Second); ; {
		var waiting int
		if err := adminConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks WHERE relation = $1 AND NOT granted`, oidA).Scan(&waiting); err != nil {
			t.Fatalf("poll lock waiters: %v", err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the DROP of %s.t never waited for its lock", schA)
		}
		time.Sleep(20 * time.Millisecond)
	}
	exec(`ALTER SCHEMA %s RENAME TO %s_old`, schA, schA)
	exec(`ALTER SCHEMA %s RENAME TO %s`, schB, schA)
	if err := lockTx.Commit(ctx); err != nil {
		t.Fatalf("commit locking transaction: %v", err)
	}
	var repSwap dto.MigrationReport
	select {
	case repSwap = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the swapped-schema batch did not finish after the lock was released")
	}
	if len(repSwap.StepResults) != 1 || repSwap.StepResults[0].Outcome != dto.StepFailed ||
		repSwap.StepResults[0].ErrorCode != dto.ErrSchemaChanged ||
		!strings.Contains(repSwap.StepResults[0].RawDBError, "整步已回滚") {
		t.Fatalf("expected the step to roll back as a changed target, got %+v", repSwap)
	}
	if got := count(fmt.Sprintf(`SELECT COUNT(*) FROM %s_old.t`, schA)); got != 1 {
		t.Fatalf("the checked table must keep its row, got %d", got)
	}
	if got := count(fmt.Sprintf(`SELECT COUNT(*) FROM %s.t`, schA)); got != 2 {
		t.Fatalf("the table of the schema that took over the name must not be dropped, got %d rows", got)
	}
}

// Every PostgreSQL DROP step runs in a transaction of its own, so losing the connection after the DROP was
// sent leaves nothing applied, and only a COMMIT sent without an answer leaves the outcome unknown.
func TestRealDBCleanup_PostgresGuardedDropTransactionOutcomes(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, schemaName := realPGSetup(t, "cln_pgtx_")
	realPGExecAsCleanupUser(t, pgTarget,
		fmt.Sprintf(`CREATE SEQUENCE %s.tx_commit_seq`, schemaName),
		fmt.Sprintf(`CREATE SEQUENCE %s.tx_drop_seq`, schemaName),
	)
	st := newRealCleanupStack(t)
	px := startSQLPrefixDropProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	pxConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-proxy",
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
	dropVia := func(prefix, seq string) dto.MigrationReport {
		t.Helper()
		objs := []dto.ObjectRef{{Kind: dto.ObjectSequence, Name: seq}}
		prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
			Action:       dto.CleanupActionDrop,
			ConnectionID: pxConn.ID,
			Database:     "sqlm_demo",
			Schema:       schemaName,
			Objects:      objs,
		})
		if err != nil {
			t.Fatalf("preview drop %s: %v", seq, err)
		}
		px.ArmPrefix(prefix)
		rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
			ConnectionID:   pxConn.ID,
			Database:       "sqlm_demo",
			Schema:         schemaName,
			Objects:        objs,
			TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("DropObjects %s: %v", seq, err)
		}
		if !px.relayedOneByte.Load() {
			t.Fatalf("%s: the proxy never cut the connection on %q", seq, prefix)
		}
		px.relayedOneByte.Store(false)
		return rep
	}
	exists := func(name string) bool {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, `
			SELECT COUNT(*) FROM pg_class c JOIN pg_namespace ns ON ns.oid = c.relnamespace
			WHERE ns.nspname = $1 AND c.relname = $2`, schemaName, name).Scan(&n); err != nil {
			t.Fatalf("check %s: %v", name, err)
		}
		return n == 1
	}

	// The connection breaks right after the DROP ran inside the step's transaction: COMMIT was never sent, so
	// the server rolls the DROP back and the report says so instead of "unknown".
	repDrop := dropVia("DROP SEQUENCE", "tx_drop_seq")
	if repDrop.OverallStatus != "rolled_back" || repDrop.StepResults[0].Outcome != dto.StepRolledBack || repDrop.RequireInspectDDL {
		t.Fatalf("expected a rolled back step, got %+v", repDrop)
	}
	if !exists("tx_drop_seq") {
		t.Fatalf("tx_drop_seq must survive a DROP whose transaction never committed")
	}

	// The connection breaks after COMMIT reached the server: the outcome is unknown and must be verified.
	repCommit := dropVia("COMMIT", "tx_commit_seq")
	if repCommit.OverallStatus != "outcome_unknown" || !repCommit.RequireInspectDDL ||
		repCommit.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
		repCommit.StepResults[0].RecoveryFact != "verify_object_exists" {
		t.Fatalf("expected outcome_unknown with verify_object_exists, got %+v", repCommit)
	}
	if exists("tx_commit_seq") {
		t.Fatalf("COMMIT reached the server, so tx_commit_seq must be gone")
	}
}

// sqlProxyHook runs fn once, just before the proxy relays the first client -> server message whose SQL
// command starts with prefixUpper (already upper-cased).
type sqlProxyHook struct {
	prefixUpper string
	fn          func()
	fired       bool
	trigger     string
}

// sqlProxyStmt is one relayed client statement and the proxied connection it came from.
type sqlProxyStmt struct {
	conn      int64
	frameType byte
	sql       string
}

// sqlHookProxy forwards plaintext PostgreSQL traffic between the client and the real backend and runs an
// ordered list of hooks: before it relays the first client message whose SQL command matches the next hook's
// prefix (an empty prefix matches whatever statement comes next), it runs that hook's callback (e.g. a
// concurrent schema rename on a side connection) and advances. Once the first hook fired, later hooks only
// match statements of that same connection, so a statement of another pooled connection cannot trigger them.
// It records every relayed statement per connection, the statement that triggered each hook, and whether any
// DROP was relayed, so a test can assert what the driver actually sent instead of only checking that an
// object still exists.
type sqlHookProxy struct {
	host       string
	port       int
	backend    string
	engine     dto.EngineType
	ln         net.Listener
	mu         sync.Mutex
	closed     bool
	hooks      []*sqlProxyHook
	next       int
	pinned     int64
	stmts      []sqlProxyStmt
	connSeq    atomic.Int64
	dropFwd    atomic.Bool
	activeConn []net.Conn
	wg         sync.WaitGroup
}

func startSQLHookProxy(t *testing.T, backendAddr string, engine dto.EngineType) *sqlHookProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen sqlHookProxy: %v", err)
	}
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(pStr)
	px := &sqlHookProxy{host: h, port: p, backend: backendAddr, engine: engine, ln: ln}
	t.Cleanup(func() { px.Close() })
	px.wg.Add(1)
	go func() {
		defer px.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			px.wg.Add(1)
			go func(cc net.Conn) {
				defer px.wg.Done()
				px.handleConn(cc)
			}(c)
		}
	}()
	return px
}

// AddHook appends a hook. Hooks fire in the order added, each at most once.
func (p *sqlHookProxy) AddHook(prefix string, fn func()) {
	p.mu.Lock()
	p.hooks = append(p.hooks, &sqlProxyHook{prefixUpper: strings.ToUpper(strings.TrimSpace(prefix)), fn: fn})
	p.mu.Unlock()
}

// DropForwarded reports whether any relayed client statement was a DROP.
func (p *sqlHookProxy) DropForwarded() bool { return p.dropFwd.Load() }

// HooksFired returns, in order, whether each hook ran.
func (p *sqlHookProxy) HooksFired() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]bool, len(p.hooks))
	for i, h := range p.hooks {
		out[i] = h.fired
	}
	return out
}

// HookTriggers returns, in order, the statement each hook ran before ("" if it never ran).
func (p *sqlHookProxy) HookTriggers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.hooks))
	for i, h := range p.hooks {
		out[i] = h.trigger
	}
	return out
}

// HookStatements returns every statement relayed on the connection where the first hook fired, in order.
func (p *sqlHookProxy) HookStatements() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, s := range p.stmts {
		if p.pinned != 0 && s.conn == p.pinned {
			out = append(out, s.sql)
		}
	}
	return out
}

// HookQueryStatements returns every PostgreSQL Simple Query ('Q') or MySQL COM_QUERY statement relayed on the
// pinned connection, excluding Parse-only ('P') frames.
func (p *sqlHookProxy) HookQueryStatements() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, s := range p.stmts {
		if p.pinned != 0 && s.conn == p.pinned && s.frameType != 'P' {
			out = append(out, s.sql)
		}
	}
	return out
}

// onClientFrame records the statement, runs the next matching hook (if any) and records a relayed DROP. It
// runs before the frame is forwarded so the hook's side effects are committed before the backend processes
// the statement.
func (p *sqlHookProxy) onClientFrame(conn int64, frame []byte) {
	sql := strings.TrimSpace(extractWireSQLCommand(p.engine, frame))
	if sql == "" {
		return
	}
	var frameType byte
	if len(frame) > 0 {
		frameType = frame[0]
	}
	cmd := strings.ToUpper(sql)
	if strings.HasPrefix(cmd, "DROP") {
		p.dropFwd.Store(true)
	}
	p.mu.Lock()
	p.stmts = append(p.stmts, sqlProxyStmt{conn: conn, frameType: frameType, sql: sql})
	var run func()
	if p.next < len(p.hooks) && (p.pinned == 0 || p.pinned == conn) {
		if h := p.hooks[p.next]; strings.HasPrefix(cmd, h.prefixUpper) {
			h.fired = true
			h.trigger = sql
			if p.pinned == 0 {
				p.pinned = conn
			}
			run = h.fn
			p.next++
		}
	}
	p.mu.Unlock()
	if run != nil {
		run()
	}
}

func (p *sqlHookProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = c.Close()
		return false
	}
	p.activeConn = append(p.activeConn, c)
	return true
}

func (p *sqlHookProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	conns := p.activeConn
	p.activeConn = nil
	p.mu.Unlock()
	_ = p.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}

func (p *sqlHookProxy) handleConn(clientConn net.Conn) {
	if !p.track(clientConn) {
		return
	}
	connID := p.connSeq.Add(1)
	backendConn, err := net.DialTimeout("tcp", p.backend, 5*time.Second)
	if err != nil {
		_ = clientConn.Close()
		return
	}
	if !p.track(backendConn) {
		_ = clientConn.Close()
		return
	}
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = clientConn.Close()
			_ = backendConn.Close()
		})
	}
	defer closeBoth()

	// Server -> Client: plain relay.
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 8192)
		for {
			n, rerr := backendConn.Read(buf)
			if n > 0 {
				if _, werr := clientConn.Write(buf[:n]); werr != nil {
					closeBoth()
					return
				}
			}
			if rerr != nil {
				closeBoth()
				return
			}
		}
	}()

	// Client -> Server: run matching hooks before relaying each complete frame.
	buf := make([]byte, 8192)
	var pending []byte
	for {
		n, rerr := clientConn.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			for {
				frame, rest, ok := nextPlaintextFrame(p.engine, pending)
				if !ok {
					break
				}
				pending = rest
				p.onClientFrame(connID, frame)
				if _, werr := backendConn.Write(frame); werr != nil {
					closeBoth()
					<-done
					return
				}
			}
		}
		if rerr != nil {
			closeBoth()
			<-done
			return
		}
	}
}

// realPGExecAsUser runs setup statements as an arbitrary PostgreSQL login role so that role owns the objects.
func realPGExecAsUser(t *testing.T, pgTarget realDBTarget, user, pass string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/sqlm_demo?sslmode=disable", user, pass, pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg user %s: %v", user, err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	for _, q := range stmts {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("pg setup %q as %s failed: %v", q, user, err)
		}
	}
}

// Under CASCADE a view that depends on another schema's same-named view lets a schema swap between the identity
// check and the DROP remove both objects: DROP VIEW schA.v CASCADE then resolves to the swapped-in view and
// cascades to the original, so the post-DROP "guarded relation gone" check cannot tell. Only reading the schema
// identity under READ COMMITTED after the DROP catches it and rolls the whole step back. The two subtests differ
// only in the cleanup role's default isolation level: the explicit READ COMMITTED in the driver is what keeps
// the repeatable-read role safe, where inheriting REPEATABLE READ would read a stale schema row and commit.
func TestRealDBCleanup_PostgresGuardedDropCascadeSchemaSwap(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	t.Run("default_read_committed", func(t *testing.T) { runGuardedDropCascadeSwapCase(t, false) })
	t.Run("repeatable_read_role", func(t *testing.T) { runGuardedDropCascadeSwapCase(t, true) })
}

func runGuardedDropCascadeSwapCase(t *testing.T, repeatableRead bool) {
	ctx := context.Background()
	pgTarget, adminConn, base := realPGSetup(t, "cln_pgsw_")
	schA, schB := base+"_a", base+"_b"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(q, args...)); err != nil {
			t.Fatalf("%q: %v", fmt.Sprintf(q, args...), err)
		}
	}
	user, pass := pgTarget.rwUser, pgTarget.rwPass
	if repeatableRead {
		role := base + "_rr"
		user, pass = role, "rr_pw"
		exec(`CREATE ROLE %s LOGIN PASSWORD '%s'`, role, pass)
		exec(`ALTER ROLE %s SET default_transaction_isolation = 'repeatable read'`, role)
		t.Cleanup(func() { _, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, role)) })
	}
	// Cleanup drops every schema name the swap can leave behind, owned by the cleanup user so it may drop them.
	t.Cleanup(func() {
		for _, s := range []string{schA, schB, schA + "_old"} {
			_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
		}
	})
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schA, user)
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schB, user)
	realPGExecAsUser(t, pgTarget, user, pass,
		fmt.Sprintf(`CREATE VIEW %s.v AS SELECT 1 AS id`, schB),
		fmt.Sprintf(`CREATE VIEW %s.v AS SELECT id FROM %s.v`, schA, schB),
	)
	oid := func(q string) int64 {
		t.Helper()
		var n int64
		if err := adminConn.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		return n
	}
	oidA := oid(fmt.Sprintf(`SELECT '%s.v'::regclass::oid::bigint`, schA))
	oidB := oid(fmt.Sprintf(`SELECT '%s.v'::regclass::oid::bigint`, schB))

	hookConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg hook session: %v", err)
	}
	t.Cleanup(func() { _ = hookConn.Close(context.Background()) })
	px := startSQLHookProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	px.AddHook("DROP VIEW", func() {
		if _, err := hookConn.Exec(context.Background(), fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s_old`, schA, schA)); err != nil {
			t.Errorf("hook rename %s away: %v", schA, err)
			return
		}
		if _, err := hookConn.Exec(context.Background(), fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, schB, schA)); err != nil {
			t.Errorf("hook rename %s onto %s: %v", schB, schA, err)
		}
	})

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-cascade-swap",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        user,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pass,
		UpdatePassword: true,
	})
	objs := []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v"}}
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schA, Objects: objs, Cascade: true,
	})
	if err != nil {
		t.Fatalf("preview drop view: %v", err)
	}
	rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schA, Objects: objs, Cascade: true, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects: %v", err)
	}
	exists := func(o int64) bool {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_class WHERE oid = $1`, o).Scan(&n); err != nil {
			t.Fatalf("exists %d: %v", o, err)
		}
		return n == 1
	}
	t.Logf("repeatableRead=%v oidA(%s.v)=%d oidB(%s.v)=%d hooksFired=%v dropForwarded=%v report=%+v",
		repeatableRead, schA, oidA, schB, oidB, px.HooksFired(), px.DropForwarded(), rep)
	fired := px.HooksFired()
	if len(fired) != 1 || !fired[0] {
		t.Fatalf("the swap hook never ran, so the scenario did not exercise the swap: %v", fired)
	}
	if len(rep.StepResults) != 1 || rep.StepResults[0].Outcome != dto.StepFailed ||
		rep.StepResults[0].ErrorCode != dto.ErrSchemaChanged ||
		!strings.Contains(rep.StepResults[0].RawDBError, "整步已回滚") {
		t.Fatalf("expected the step to roll back as a changed schema, got %+v", rep)
	}
	if !exists(oidA) || !exists(oidB) {
		t.Fatalf("both views must survive the rolled back step: oidA exists=%v oidB exists=%v", exists(oidA), exists(oidB))
	}
}

// guardedDropStatementShapeProblems checks the statements one guarded DROP step sent on its connection. Every
// part must be observed, in this order: BEGIN ISOLATION LEVEL READ COMMITTED, the pre-lock pg_namespace read,
// the first relation lock, which must be wantLock, and the relation identity read. A missing part is a
// violation of its own: a step that took no relation lock must not pass just because a later schema check
// happened to catch the swap. The identity read must also return the schema identity, and nothing may read
// pg_namespace again between it and the DROP (or the end of the step when no DROP was sent), so the pre-commit
// baseline can only be the schema row that came with the relation identities. It returns the violated parts.
func guardedDropStatementShapeProblems(stmts []string, wantLock string) []string {
	up := make([]string, len(stmts))
	for i, s := range stmts {
		up[i] = strings.ToUpper(strings.Join(strings.Fields(s), " "))
	}
	find := func(from int, match func(string) bool) int {
		for i := from; i < len(up); i++ {
			if match(up[i]) {
				return i
			}
		}
		return -1
	}
	begin := find(0, func(s string) bool { return s == "BEGIN ISOLATION LEVEL READ COMMITTED" })
	if begin < 0 {
		return []string{"the step did not start with BEGIN ISOLATION LEVEL READ COMMITTED"}
	}
	nsp := find(begin+1, func(s string) bool {
		return strings.Contains(s, "FROM PG_CATALOG.PG_NAMESPACE") && !strings.Contains(s, "PG_CLASS")
	})
	lock := find(begin+1, func(s string) bool {
		return strings.HasPrefix(s, "SELECT 1 FROM ") || strings.HasPrefix(s, "LOCK TABLE ONLY ")
	})
	ident := find(begin+1, func(s string) bool {
		return strings.Contains(s, "FROM PG_CATALOG.PG_CLASS") && strings.Contains(s, "RELKIND")
	})
	drop := find(begin+1, func(s string) bool { return strings.HasPrefix(s, "DROP") })
	var problems []string
	if nsp < 0 {
		problems = append(problems, "no pre-lock pg_namespace read after BEGIN")
	}
	if lock < 0 {
		problems = append(problems, "no relation lock observed, want "+wantLock)
	} else if stmts[lock] != wantLock {
		// The upper-cased text only locates the lock. The target is compared on the original statement because
		// quoted identifiers are case-sensitive: "v" and "V" are different relations.
		problems = append(problems, fmt.Sprintf("the first relation lock is %q, want %q", stmts[lock], wantLock))
	}
	if ident < 0 {
		problems = append(problems, "no relation identity read")
	}
	if nsp < 0 || lock < 0 || ident < 0 {
		return problems
	}
	if !(begin < nsp && nsp < lock && lock < ident) {
		problems = append(problems, fmt.Sprintf(
			"want BEGIN < pre-lock pg_namespace read < first relation lock < identity read, got statement indexes %d, %d, %d, %d",
			begin, nsp, lock, ident))
	}
	// A step stopped before its DROP sends none, which is a valid shape. One that sends it must do so only after
	// the identity read has confirmed every locked name.
	if drop >= 0 && drop < ident {
		problems = append(problems, fmt.Sprintf("the first DROP (statement %d) comes before the identity read (statement %d)", drop, ident))
	}
	// Only the select list counts: a JOIN ... ON n.oid = c.relnamespace mentions n.oid without returning it.
	selectList, _, _ := strings.Cut(strings.TrimPrefix(up[ident], "SELECT "), " FROM ")
	if !strings.Contains(selectList, "N.OID") || !strings.Contains(selectList, "N.XMIN") {
		problems = append(problems, "the relation identity read does not also return the schema identity (n.oid, n.xmin)")
	}
	for i := ident + 1; i < len(up); i++ {
		if strings.HasPrefix(up[i], "DROP") || up[i] == "ROLLBACK" || up[i] == "COMMIT" {
			break
		}
		if strings.Contains(up[i], "PG_NAMESPACE") {
			problems = append(problems, "a separate pg_namespace read follows the relation identity read: "+stmts[i])
		}
	}
	return problems
}

// ddlLogRow is one row of a DDL event trigger log: the backend PID that ran a command, and its tag.
type ddlLogRow struct {
	pid int32
	tag string
}

// splitDDLLog splits the command tags of a DDL log window into those of the cleanup session pid and those of
// every other session, each in log order.
func splitDDLLog(rows []ddlLogRow, pid int32) (mine, others []string) {
	for _, r := range rows {
		if r.pid == pid {
			mine = append(mine, r.tag)
		} else {
			others = append(others, r.tag)
		}
	}
	return mine, others
}

// ddlLogProblem compares the command tags of the cleanup session with the statements it was expected to send;
// any extra DDL of that session is a problem.
func ddlLogProblem(got, want []string) string {
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("logged %q, want %q", got, want)
}

// ddlLogTags reads the window (startSeq, endSeq] of schema.ddl_log and splits it by session (see splitDDLLog).
func ddlLogTags(t *testing.T, conn *pgx.Conn, schema string, startSeq, endSeq int, pid int32) (mine, others []string) {
	t.Helper()
	rows, err := conn.Query(context.Background(),
		fmt.Sprintf(`SELECT pid, tag FROM %s.ddl_log WHERE seq > $1 AND seq <= $2 ORDER BY seq`, schema), startSeq, endSeq)
	if err != nil {
		t.Fatalf("read DDL log: %v", err)
	}
	defer rows.Close()
	var log []ddlLogRow
	for rows.Next() {
		var r ddlLogRow
		if err := rows.Scan(&r.pid, &r.tag); err != nil {
			t.Fatalf("scan DDL log: %v", err)
		}
		log = append(log, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate DDL log: %v", err)
	}
	return splitDDLLog(log, pid)
}

// The DDL log filter keeps other sessions' DDL out, as other test packages may run DDL at the same time, and
// still flags any DDL the cleanup session sent besides the previewed statements.
func TestDDLLogFilterKeepsOtherSessionsOutAndFlagsExtraDDL(t *testing.T) {
	const cleanup, other int32 = 101, 202
	want := []string{"DROP TABLE", "DROP SEQUENCE"}
	concurrent := []ddlLogRow{
		{cleanup, "DROP TABLE"}, {other, "CREATE TABLE"}, {other, "CREATE VIEW"}, {other, "DROP TABLE"}, {cleanup, "DROP SEQUENCE"},
	}
	mine, others := splitDDLLog(concurrent, cleanup)
	if problem := ddlLogProblem(mine, want); problem != "" {
		t.Fatalf("other sessions' DDL must not count: %s", problem)
	}
	if len(others) != 3 {
		t.Fatalf("want the 3 tags of the other session kept apart, got %q", others)
	}
	extra := append(slices.Clone(concurrent), ddlLogRow{cleanup, "CREATE TABLE"})
	if mine, _ := splitDDLLog(extra, cleanup); ddlLogProblem(mine, want) == "" {
		t.Fatalf("extra DDL of the cleanup session must be flagged, got %q", mine)
	}
	if mine, _ := splitDDLLog(concurrent[:1], cleanup); ddlLogProblem(mine, want) == "" {
		t.Fatalf("a missing previewed statement must be flagged, got %q", mine)
	}
}

// The statement-shape check must reject a step that skips or reorders any of its parts, not only accept the
// shape a correct step sends. Each case below drops or moves one part of the shape the driver actually sent.
func TestGuardedDropStatementShapeProblems(t *testing.T) {
	const (
		begin   = "BEGIN ISOLATION LEVEL READ COMMITTED"
		nspRead = "SELECT n.oid::bigint, n.xmin::text FROM pg_catalog.pg_namespace n WHERE n.nspname = $1"
		sp      = "SAVEPOINT hesper_drop_guard"
		lock    = `SELECT 1 FROM "s"."v"`
		rel     = "RELEASE SAVEPOINT hesper_drop_guard"
		ident   = "SELECT c.relname::text, c.oid::bigint, c.relkind::text, n.oid::bigint, n.xmin::text\n\t\tFROM pg_catalog.pg_class c\n\t\tJOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace\n\t\tWHERE n.nspname = $1 AND c.relname::text = ANY($2::text[])"
		splitID = "SELECT c.relname::text, c.oid::bigint, c.relkind::text FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1"
		drop    = `DROP VIEW "s"."v" CASCADE`
		exist   = "SELECT c.oid::bigint FROM pg_catalog.pg_class c WHERE c.oid::bigint = ANY($1::bigint[])"
	)
	for _, tc := range []struct {
		name  string
		stmts []string
		want  string // substring of the single expected problem; "" means no problem
	}{
		{"the shape the driver sends", []string{begin, nspRead, sp, lock, rel, ident, drop, exist, nspRead, "ROLLBACK"}, ""},
		{"no relation lock at all", []string{begin, nspRead, ident, drop, exist, nspRead, "ROLLBACK"}, "no relation lock observed"},
		{"lock on another relation", []string{begin, nspRead, sp, `SELECT 1 FROM "s"."other"`, rel, ident, drop, "ROLLBACK"}, "the first relation lock is"},
		// Quoted identifiers are case-sensitive: "V" is a different relation from "v".
		{"lock on a relation whose name differs only in case", []string{begin, nspRead, sp, `SELECT 1 FROM "s"."V"`, rel, ident, drop, "ROLLBACK"}, "the first relation lock is"},
		{"no pre-lock schema read", []string{begin, sp, lock, rel, ident, drop, exist, nspRead, "ROLLBACK"}, "got statement indexes"},
		{"schema read only after the lock", []string{begin, sp, lock, rel, nspRead, ident, drop, "ROLLBACK"}, "got statement indexes"},
		{"identity read before the lock", []string{begin, nspRead, ident, sp, lock, rel, drop, "ROLLBACK"}, "got statement indexes"},
		{"no identity read", []string{begin, nspRead, sp, lock, rel, drop, "ROLLBACK"}, "no relation identity read"},
		{"inherited isolation level", []string{"BEGIN", nspRead, sp, lock, rel, ident, drop, "ROLLBACK"}, "did not start with BEGIN ISOLATION LEVEL READ COMMITTED"},
		{"separate baseline read after the identity read", []string{begin, nspRead, sp, lock, rel, ident, nspRead, drop, "ROLLBACK"}, "a separate pg_namespace read follows"},
		// A step stopped before its DROP is valid without any DROP.
		{"stopped before the DROP", []string{begin, nspRead, sp, lock, rel, ident, "ROLLBACK"}, ""},
		{"DROP before the identity read", []string{begin, nspRead, sp, lock, rel, drop, ident, "ROLLBACK"}, "comes before the identity read"},
		{"DROP before the lock", []string{begin, nspRead, drop, sp, lock, rel, ident, "ROLLBACK"}, "comes before the identity read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := guardedDropStatementShapeProblems(tc.stmts, lock)
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("want no problem, got %q", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("want exactly one problem containing %q, got %q", tc.want, got)
			}
		})
	}
	// Splitting the identity and baseline reads violates both parts of the single-read contract.
	got := guardedDropStatementShapeProblems([]string{begin, nspRead, sp, lock, rel, splitID, nspRead, "ROLLBACK"}, lock)
	if len(got) != 2 || !strings.Contains(got[0], "does not also return the schema identity") || !strings.Contains(got[1], "a separate pg_namespace read follows") {
		t.Fatalf("split reads: want the two single-read contract problems, got %q", got)
	}
}

// Swaps the schema name right after the statement that read the relation identities, which is where an older
// design still had to read the pre-commit schema baseline in a statement of its own. Under default READ
// COMMITTED nothing may be removed and both objects keep their original OIDs. The business outcome cannot tell
// the layers apart: with a separate baseline read the pre-lock schema check stops the swap as well. So the test
// also asserts, on the statements the driver actually sent, that the relation and schema identities come from
// one statement and nothing reads pg_namespace again before the DROP. The CASCADE swap test above stays the
// case for the check before COMMIT.
func TestRealDBCleanup_PostgresGuardedDropIdentityBaselineBoundary(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, base := realPGSetup(t, "cln_pgib_")
	schA, schB := base+"_a", base+"_b"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(q, args...)); err != nil {
			t.Fatalf("%q: %v", fmt.Sprintf(q, args...), err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{schA, schB, schA + "_old"} {
			_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
		}
	})
	user, pass := pgTarget.rwUser, pgTarget.rwPass
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schA, user)
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schB, user)
	realPGExecAsUser(t, pgTarget, user, pass,
		fmt.Sprintf(`CREATE VIEW %s.v AS SELECT 1 AS id`, schB),
		fmt.Sprintf(`CREATE VIEW %s.v AS SELECT id FROM %s.v`, schA, schB),
	)
	oid := func(q string) int64 {
		t.Helper()
		var n int64
		if err := adminConn.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		return n
	}
	oidA := oid(fmt.Sprintf(`SELECT '%s.v'::regclass::oid::bigint`, schA))
	oidB := oid(fmt.Sprintf(`SELECT '%s.v'::regclass::oid::bigint`, schB))

	hookConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg hook session: %v", err)
	}
	t.Cleanup(func() { _ = hookConn.Close(context.Background()) })
	px := startSQLHookProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	// Arm on the relation identity read, then swap before whatever statement the driver sends next.
	px.AddHook("SELECT c.relname", func() {})
	px.AddHook("", func() {
		if _, err := hookConn.Exec(context.Background(), fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s_old`, schA, schA)); err != nil {
			t.Errorf("hook rename %s away: %v", schA, err)
			return
		}
		if _, err := hookConn.Exec(context.Background(), fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, schB, schA)); err != nil {
			t.Errorf("hook rename %s onto %s: %v", schB, schA, err)
		}
	})

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-identity-boundary",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        user,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pass,
		UpdatePassword: true,
	})
	objs := []dto.ObjectRef{{Kind: dto.ObjectView, Name: "v"}}
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schA, Objects: objs, Cascade: true,
	})
	if err != nil {
		t.Fatalf("preview drop view: %v", err)
	}
	rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schA, Objects: objs, Cascade: true, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects: %v", err)
	}
	// schemaOf returns the schema an OID now lives in, or "" when the relation is gone.
	schemaOf := func(o int64) string {
		t.Helper()
		var nsp string
		err := adminConn.QueryRow(ctx, `SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = $1`, o).Scan(&nsp)
		if errors.Is(err, pgx.ErrNoRows) {
			return ""
		}
		if err != nil {
			t.Fatalf("locate %d: %v", o, err)
		}
		return nsp
	}
	stmts := px.HookStatements()
	t.Logf("oidA(%s.v)=%d now in %q, oidB(%s.v)=%d now in %q; hooksFired=%v triggers=%q dropForwarded=%v report=%+v",
		schA, oidA, schemaOf(oidA), schB, oidB, schemaOf(oidB), px.HooksFired(), px.HookTriggers(), px.DropForwarded(), rep)
	for i, s := range stmts {
		t.Logf("stmt[%d] %s", i, strings.Join(strings.Fields(s), " "))
	}
	if fired := px.HooksFired(); len(fired) != 2 || !fired[0] || !fired[1] {
		t.Fatalf("the swap never ran at the identity-read boundary: %v", fired)
	}

	// Business outcome: whichever layer stops the swap, nothing is removed and the objects keep their OIDs.
	if len(rep.StepResults) != 1 || rep.StepResults[0].Outcome != dto.StepFailed || rep.StepResults[0].ErrorCode != dto.ErrSchemaChanged {
		t.Errorf("business: expected the step to fail as a changed schema without removing anything, got %+v", rep)
	}
	if got := schemaOf(oidA); got != schA+"_old" {
		t.Errorf("business: the selected view (OID %d) must survive in %s_old, found in %q", oidA, schA, got)
	}
	if got := schemaOf(oidB); got != schA {
		t.Errorf("business: the view of the schema that took over the name (OID %d) must survive in %s, found in %q", oidB, schA, got)
	}
	// Contract: the baseline is the schema row returned together with the relation identities.
	// Contract: the step really locked the plain view, in the order BEGIN < pre-lock schema read < first relation
	// lock < identity read, and the baseline is the schema row returned together with the relation identities.
	for _, p := range guardedDropStatementShapeProblems(stmts, fmt.Sprintf(`SELECT 1 FROM "%s"."v"`, schA)) {
		t.Errorf("contract: %s", p)
	}
}

// A relation lock pins a relation's name, not the schema name. When the schema name is moved to another schema
// just before the lock and moved back just before the identity read, the lock lands on the other schema's
// same-named relation while the identity read still sees the intended one. Reading the schema identity before
// the first lock catches this: renaming a schema away and back changes its xmin, so the row no longer matches
// what the identity read returns and the step stops before any DROP is sent.
func TestRealDBCleanup_PostgresGuardedDropLockWindowSchemaSwap(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, base := realPGSetup(t, "cln_pglw_")
	schS, schQ := base+"_s", base+"_q"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(q, args...)); err != nil {
			t.Fatalf("%q: %v", fmt.Sprintf(q, args...), err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{schS, schQ, schS + "_old"} {
			_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
		}
	})
	user, pass := pgTarget.rwUser, pgTarget.rwPass
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schS, user)
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schQ, user)
	realPGExecAsUser(t, pgTarget, user, pass,
		fmt.Sprintf(`CREATE TABLE %s.t (id INT)`, schS),
		fmt.Sprintf(`INSERT INTO %s.t VALUES (1)`, schS),
		fmt.Sprintf(`CREATE TABLE %s.t (id INT)`, schQ),
		fmt.Sprintf(`INSERT INTO %s.t VALUES (2), (3)`, schQ),
	)
	oid := func(q string) int64 {
		t.Helper()
		var n int64
		if err := adminConn.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		return n
	}
	oidS := oid(fmt.Sprintf(`SELECT '%s.t'::regclass::oid::bigint`, schS))
	oidQ := oid(fmt.Sprintf(`SELECT '%s.t'::regclass::oid::bigint`, schQ))

	hookConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg hook session: %v", err)
	}
	t.Cleanup(func() { _ = hookConn.Close(context.Background()) })
	px := startSQLHookProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	hookExec := func(label, q string) {
		if _, err := hookConn.Exec(context.Background(), q); err != nil {
			t.Errorf("hook %s (%q): %v", label, q, err)
		}
	}
	// Before the lock: move schS away and schQ onto its name, so the lock lands on schQ's table.
	px.AddHook("SELECT 1 FROM", func() {
		hookExec("rename schS away", fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s_old`, schS, schS))
		hookExec("rename schQ onto schS", fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, schQ, schS))
	})
	// Before the identity read: move the names back, so the identity read sees the intended table while the
	// schema row's xmin has changed twice.
	px.AddHook("SELECT c.relname", func() {
		hookExec("rename schS back to schQ", fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, schS, schQ))
		hookExec("rename schS_old back to schS", fmt.Sprintf(`ALTER SCHEMA %s_old RENAME TO %s`, schS, schS))
	})

	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-lock-window",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        user,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pass,
		UpdatePassword: true,
	})
	objs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t"}}
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schS, Objects: objs,
	})
	if err != nil {
		t.Fatalf("preview drop table: %v", err)
	}
	rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schS, Objects: objs, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects: %v", err)
	}
	rowCount := func(q string) int {
		t.Helper()
		var n int
		if err := adminConn.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		return n
	}
	t.Logf("oidS(%s.t)=%d oidQ(%s.t)=%d hooksFired=%v dropForwarded=%v report=%+v",
		schS, oidS, schQ, oidQ, px.HooksFired(), px.DropForwarded(), rep)
	fired := px.HooksFired()
	if len(fired) != 2 || !fired[0] || !fired[1] {
		t.Fatalf("both lock-window hooks must run: %v", fired)
	}
	if px.DropForwarded() {
		t.Fatalf("no DROP must be relayed: the before-lock schema check must stop the step first")
	}
	if len(rep.StepResults) != 1 || rep.StepResults[0].Outcome != dto.StepFailed ||
		rep.StepResults[0].ErrorCode != dto.ErrSchemaChanged ||
		!strings.Contains(rep.StepResults[0].RawDBError, "加锁期间 Schema") {
		t.Fatalf("expected the step to stop before the DROP as a lock-window schema change, got %+v", rep)
	}
	if got := rowCount(fmt.Sprintf(`SELECT COUNT(*) FROM %s.t`, schS)); got != 1 {
		t.Fatalf("%s.t must keep its row, got %d", schS, got)
	}
	if got := rowCount(fmt.Sprintf(`SELECT COUNT(*) FROM %s.t`, schQ)); got != 2 {
		t.Fatalf("%s.t must keep its rows, got %d", schQ, got)
	}
}

// When the target schema is gone by the time the step takes its first read, the step must report a missing
// schema before any lock and send no DROP, rather than surfacing the lock or relation error that locking a
// relation in a vanished schema would otherwise raise. The hook renames the schema away just before that read.
func TestRealDBCleanup_PostgresGuardedDropSchemaMissing(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()
	pgTarget, adminConn, base := realPGSetup(t, "cln_pgsm_")
	schS := base + "_s"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(q, args...)); err != nil {
			t.Fatalf("%q: %v", fmt.Sprintf(q, args...), err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{schS, schS + "_gone"} {
			_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
		}
	})
	user, pass := pgTarget.rwUser, pgTarget.rwPass
	exec(`CREATE SCHEMA %s AUTHORIZATION %s`, schS, user)
	realPGExecAsUser(t, pgTarget, user, pass,
		fmt.Sprintf(`CREATE TABLE %s.t (id INT)`, schS),
		fmt.Sprintf(`INSERT INTO %s.t VALUES (1)`, schS),
	)
	hookConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg hook session: %v", err)
	}
	t.Cleanup(func() { _ = hookConn.Close(context.Background()) })
	px := startSQLHookProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	// The step's first statement after BEGIN is the pre-lock schema read; rename the schema away right before it.
	px.AddHook("SELECT n.oid::bigint, n.xmin", func() {
		if _, err := hookConn.Exec(context.Background(), fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s_gone`, schS, schS)); err != nil {
			t.Errorf("hook rename schema away: %v", err)
		}
	})
	st := newRealCleanupStack(t)
	pgConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "real-pg16-guarded-drop-schema-missing",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        user,
			DefaultDatabase: "sqlm_demo",
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
		Password:       pass,
		UpdatePassword: true,
	})
	objs := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "t"}}
	prev, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action: dto.CleanupActionDrop, ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schS, Objects: objs,
	})
	if err != nil {
		t.Fatalf("preview drop table: %v", err)
	}
	rep, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
		ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schS, Objects: objs, TargetSnapshot: prev.TargetSnapshot,
	})
	if err != nil {
		t.Fatalf("DropObjects: %v", err)
	}
	t.Logf("schema=%s hooksFired=%v dropForwarded=%v report=%+v", schS, px.HooksFired(), px.DropForwarded(), rep)
	fired := px.HooksFired()
	if len(fired) != 1 || !fired[0] {
		t.Fatalf("the rename-away hook never ran: %v", fired)
	}
	if px.DropForwarded() {
		t.Fatalf("no DROP must be relayed when the schema is already gone")
	}
	if len(rep.StepResults) != 1 || rep.StepResults[0].Outcome != dto.StepFailed ||
		rep.StepResults[0].ErrorCode != dto.ErrSchemaChanged ||
		!strings.Contains(rep.StepResults[0].RawDBError, "已不存在") {
		t.Fatalf("expected a missing-schema failure before the DROP, got %+v", rep)
	}
	var n int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s_gone.t`, schS)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the table must survive untouched under the renamed schema, count=%d err=%v", n, err)
	}
}

func TestRealDBCleanup_MySQL84AndMariaDB114(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	for _, target := range realDBTargets() {
		if target.engine != dto.EngineMySQL && target.engine != dto.EngineMariaDB {
			continue
		}
		target := target
		t.Run(target.name, func(t *testing.T) {
			dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/sqlm_write_test?parseTime=false&multiStatements=false",
				target.rwUser, target.rwPass, target.host, target.port)
			adminDB, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatalf("open admin mysql: %v", err)
			}
			t.Cleanup(func() { _ = adminDB.Close() })

			suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
			t1 := "cln_t1_" + suffix
			t2 := "cln_t2_" + suffix
			v1 := "cln_v1_" + suffix
			seq1 := "cln_seq_" + suffix
			tNet := "cln_net_" + suffix
			tLock1 := "cln_lk1_" + suffix
			tLock2 := "cln_lk2_" + suffix

			t.Cleanup(func() {
				_, _ = adminDB.Exec(fmt.Sprintf("DROP VIEW IF EXISTS `%s`", v1))
				_, _ = adminDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", t1))
				_, _ = adminDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", t2))
				_, _ = adminDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tNet))
				_, _ = adminDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tLock1))
				_, _ = adminDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tLock2))
				if target.engine == dto.EngineMariaDB {
					_, _ = adminDB.Exec(fmt.Sprintf("DROP SEQUENCE IF EXISTS `%s`", seq1))
				}
			})

			ddls := []string{
				fmt.Sprintf("CREATE TABLE `%s` (id INT AUTO_INCREMENT PRIMARY KEY, val VARCHAR(32)) ENGINE=InnoDB", t1),
				fmt.Sprintf("INSERT INTO `%s` (val) VALUES ('a'), ('b')", t1),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY, val VARCHAR(32)) ENGINE=InnoDB", t2),
				fmt.Sprintf("INSERT INTO `%s` VALUES (1, 'x')", t2),
				fmt.Sprintf("CREATE VIEW `%s` AS SELECT id, val FROM `%s`", v1, t1),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tNet),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tLock1),
				fmt.Sprintf("INSERT INTO `%s` VALUES (1)", tLock1),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY) ENGINE=InnoDB", tLock2),
				fmt.Sprintf("INSERT INTO `%s` VALUES (2)", tLock2),
			}
			if target.engine == dto.EngineMariaDB {
				ddls = append(ddls, fmt.Sprintf("CREATE SEQUENCE `%s` START WITH 10", seq1))
			}
			for _, q := range ddls {
				if _, err := adminDB.Exec(q); err != nil {
					t.Fatalf("setup %q failed: %v", q, err)
				}
			}

			st := newRealCleanupStack(t)
			conn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "real-" + target.name + "-cleanup",
				Driver: target.engine,
				Params: dto.ConnectionParams{
					Host:            target.host,
					Port:            target.port,
					Username:        target.rwUser,
					DefaultDatabase: "sqlm_write_test",
					TLS:             dto.TLSConfig{Mode: "disable"},
				},
				Password:       target.rwPass,
				UpdatePassword: true,
			})

			// 0. Verify GetTableDDL works cleanly on BOTH tables (2 cols) and views (4 cols)!
			viewDDL, err := st.schemaSvc.GetTableDDL(ctx, conn.ID, "sqlm_write_test", "", v1)
			if err != nil {
				t.Fatalf("%s GetTableDDL on view failed: %v", target.name, err)
			}
			if !strings.Contains(strings.ToUpper(viewDDL), "VIEW") || strings.Contains(strings.ToUpper(viewDDL), "CREATE TABLE") {
				t.Fatalf("expected CREATE VIEW DDL on %s, got:\n%s", target.name, viewDDL)
			}

			// 1. Batch TRUNCATE t1 + t2
			prevTrunc, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:       dto.CleanupActionTruncate,
				ConnectionID: conn.ID,
				Database:     "sqlm_write_test",
				Tables:       []string{t1, t2},
			})
			if err != nil {
				t.Fatalf("preview truncate: %v", err)
			}
			repTrunc, err := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
				ConnectionID:   conn.ID,
				Database:       "sqlm_write_test",
				Tables:         []string{t1, t2},
				TargetSnapshot: prevTrunc.TargetSnapshot,
			})
			if err != nil || repTrunc.OverallStatus != "succeeded" || repTrunc.SucceededCount != 2 {
				t.Fatalf("truncate failed: err=%v report=%+v", err, repTrunc)
			}
			var cnt1, cnt2 int
			if err := adminDB.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM `%s`", t1)).Scan(&cnt1); err != nil {
				t.Fatalf("scan count for %s: %v", t1, err)
			}
			if err := adminDB.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM `%s`", t2)).Scan(&cnt2); err != nil {
				t.Fatalf("scan count for %s: %v", t2, err)
			}
			if cnt1 != 0 || cnt2 != 0 {
				t.Fatalf("expected 0 rows after truncate, got t1=%d t2=%d", cnt1, cnt2)
			}

			// 2. Drop view, tables, and (on MariaDB) native SEQUENCE
			objs := []dto.ObjectRef{
				{Kind: dto.ObjectView, Name: v1},
				{Kind: dto.ObjectTable, Name: t1},
				{Kind: dto.ObjectTable, Name: t2},
			}
			if target.engine == dto.EngineMariaDB {
				objs = append(objs, dto.ObjectRef{Kind: dto.ObjectSequence, Name: seq1})
			} else {
				// MySQL MUST reject ObjectSequence
				_, seqErr := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
					Action:       dto.CleanupActionDrop,
					ConnectionID: conn.ID,
					Database:     "sqlm_write_test",
					Objects:      []dto.ObjectRef{{Kind: dto.ObjectSequence, Name: "nope"}},
				})
				assertAppErrorCode(t, seqErr, dto.ErrUnsupported)
			}

			prevDrop, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:       dto.CleanupActionDrop,
				ConnectionID: conn.ID,
				Database:     "sqlm_write_test",
				Objects:      objs,
			})
			if err != nil {
				t.Fatalf("preview drop: %v", err)
			}
			repDrop, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:   conn.ID,
				Database:       "sqlm_write_test",
				Objects:        objs,
				TargetSnapshot: prevDrop.TargetSnapshot,
			})
			if err != nil || repDrop.OverallStatus != "succeeded" {
				t.Fatalf("drop failed: err=%v report=%+v", err, repDrop)
			}
			// Verify every dropped object (view, tables, and MariaDB sequence) is absent from information_schema.TABLES.
			var remainingMyObjs int
			if target.engine == dto.EngineMariaDB {
				if err := adminDB.QueryRow(`
					SELECT COUNT(*) FROM information_schema.TABLES
					WHERE TABLE_SCHEMA = 'sqlm_write_test'
					  AND TABLE_NAME IN (?, ?, ?, ?)
				`, v1, t1, t2, seq1).Scan(&remainingMyObjs); err != nil {
					t.Fatalf("verify MariaDB dropped objects in information_schema.TABLES: %v", err)
				}
			} else {
				if err := adminDB.QueryRow(`
					SELECT COUNT(*) FROM information_schema.TABLES
					WHERE TABLE_SCHEMA = 'sqlm_write_test'
					  AND TABLE_NAME IN (?, ?, ?)
				`, v1, t1, t2).Scan(&remainingMyObjs); err != nil {
					t.Fatalf("verify MySQL dropped objects in information_schema.TABLES: %v", err)
				}
			}
			if remainingMyObjs != 0 {
				t.Fatalf("expected all dropped %s objects absent from information_schema.TABLES, found %d", target.name, remainingMyObjs)
			}

			// 3. Real lock-wait + Disconnect(): deterministically observe MDL wait in PROCESSLIST before disconnecting!
			lockConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "real-" + target.name + "-lock-disc",
				Driver: target.engine,
				Params: dto.ConnectionParams{
					Host:            target.host,
					Port:            target.port,
					Username:        target.rwUser,
					DefaultDatabase: "sqlm_write_test",
					TLS:             dto.TLSConfig{Mode: "disable"},
				},
				Password:       target.rwPass,
				UpdatePassword: true,
			})
			prevLock, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:          dto.CleanupActionTruncate,
				ConnectionID:    lockConn.ID,
				Database:        "sqlm_write_test",
				Tables:          []string{tLock1, tLock2},
				ContinueOnError: true,
			})
			if err != nil {
				t.Fatalf("preview lock truncate: %v", err)
			}
			lockTx, err := adminDB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin lock tx: %v", err)
			}
			defer func() { _ = lockTx.Rollback() }()
			// Hold shared metadata lock on tLock1 so TRUNCATE TABLE blocks waiting for exclusive MDL.
			var dummy int
			if err := lockTx.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM `%s`", tLock1)).Scan(&dummy); err != nil {
				t.Fatalf("hold MDL on %s: %v", tLock1, err)
			}

			type truncOut struct {
				rep dto.MigrationReport
				err error
			}
			doneCh := make(chan truncOut, 1)
			go func() {
				r, e := st.schemaSvc.TruncateTables(ctx, dto.TruncateTablesRequest{
					ConnectionID:    lockConn.ID,
					Database:        "sqlm_write_test",
					Tables:          []string{tLock1, tLock2},
					ContinueOnError: true,
					TargetSnapshot:  prevLock.TargetSnapshot,
				})
				doneCh <- truncOut{rep: r, err: e}
			}()

			// Poll information_schema.PROCESSLIST with a deadline-bounded context until TRUNCATE waits on MDL.
			waitDeadline := time.Now().Add(5 * time.Second)
			waitCtx, waitCancel := context.WithDeadline(ctx, waitDeadline)
			defer waitCancel()
			observedMDL := false
			for time.Now().Before(waitDeadline) {
				var waiting int
				qErr := adminDB.QueryRowContext(waitCtx, `
					SELECT COUNT(*) FROM information_schema.PROCESSLIST
					WHERE ID <> CONNECTION_ID()
					  AND INFO LIKE ?
					  AND STATE LIKE '%metadata lock%'
				`, "%"+tLock1+"%").Scan(&waiting)
				if qErr == nil && waiting > 0 {
					observedMDL = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !observedMDL {
				_ = lockTx.Rollback()
				t.Fatalf("%s timed out waiting to observe TRUNCATE TABLE waiting on metadata lock", target.name)
			}

			discDeadline := time.Now().Add(5 * time.Second)
			discStart := time.Now()
			discDone := make(chan struct{})
			go func() {
				st.connSvc.Disconnect(lockConn.ID)
				close(discDone)
			}()

			var lockRes truncOut
			select {
			case lockRes = <-doneCh:
			case <-time.After(time.Until(discDeadline)):
				_ = lockTx.Rollback()
				t.Fatalf("%s TruncateTables did NOT abort promptly after Disconnect while waiting on MDL", target.name)
			}
			select {
			case <-discDone:
			case <-time.After(time.Until(discDeadline)):
				_ = lockTx.Rollback()
				t.Fatalf("%s Disconnect blocked past deadline", target.name)
			}
			if time.Since(discStart) > 3*time.Second {
				t.Fatalf("expected prompt abort on %s Disconnect, took %v", target.name, time.Since(discStart))
			}
			if lockRes.err != nil {
				t.Fatalf("%s disconnect truncate returned unexpected err: %v", target.name, lockRes.err)
			}
			if lockRes.rep.OverallStatus != "outcome_unknown" || !lockRes.rep.RequireInspectDDL ||
				lockRes.rep.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
				lockRes.rep.StepResults[1].Outcome != dto.StepNotRun {
				t.Fatalf("expected %s step0=outcome_unknown step1=not_run on disconnect, got %+v", target.name, lockRes.rep)
			}
			if err := lockTx.Rollback(); err != nil {
				t.Fatalf("rollback lock tx: %v", err)
			}
			var lk2Cnt int
			if err := adminDB.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM `%s`", tLock2)).Scan(&lk2Cnt); err != nil {
				t.Fatalf("count %s after disconnect: %v", tLock2, err)
			}
			if lk2Cnt != 1 {
				t.Fatalf("%s %s MUST remain untouched (1 row) after disconnect aborted step 1, got %d", target.name, tLock2, lk2Cnt)
			}

			// 4. Real TCP partial-response drop proxy on DROP TABLE -> MUST return StepOutcomeUnknown + verify_object_exists
			// and observe 1-byte relay + WriteSent()==true && WriteSentWithoutResponse()==false on the driver!
			px := startSQLPrefixDropProxy(t, net.JoinHostPort(target.host, strconv.Itoa(target.port)), target.engine)
			pxConn := saveTestConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:   "real-" + target.name + "-proxy",
				Driver: target.engine,
				Params: dto.ConnectionParams{
					Host:            px.host,
					Port:            px.port,
					Username:        target.rwUser,
					DefaultDatabase: "sqlm_write_test",
					TLS:             dto.TLSConfig{Mode: "disable"},
				},
				Password:       target.rwPass,
				UpdatePassword: true,
			})
			dropNetObj := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: tNet}}
			prevNet, err := st.schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
				Action:       dto.CleanupActionDrop,
				ConnectionID: pxConn.ID,
				Database:     "sqlm_write_test",
				Objects:      dropNetObj,
			})
			if err != nil {
				t.Fatalf("preview proxy drop: %v", err)
			}
			px.ArmPrefix("DROP TABLE")
			repNet, err := st.schemaSvc.DropObjects(ctx, dto.DropObjectsRequest{
				ConnectionID:   pxConn.ID,
				Database:       "sqlm_write_test",
				Objects:        dropNetObj,
				TargetSnapshot: prevNet.TargetSnapshot,
			})
			if err != nil {
				t.Fatalf("proxy DropObjects unexpected err: %v", err)
			}
			if errMsg := px.relayWriteErr.Load(); errMsg != nil {
				t.Fatalf("%s proxy failed to relay 1 partial response byte: %s", target.name, *errMsg)
			}
			if !px.relayedOneByte.Load() {
				t.Fatalf("%s proxy did not observe 1-byte partial response relay", target.name)
			}
			if lastMy := st.lastConn(target.engine); lastMy == nil || !lastMy.WriteSent() || lastMy.WriteSentWithoutResponse() {
				t.Fatalf("expected %s wire tracker WriteSent()==true && WriteSentWithoutResponse()==false after partial response, got conn=%v writeSent=%v writeSentWithoutResp=%v",
					target.name, lastMy != nil, lastMy != nil && lastMy.WriteSent(), lastMy != nil && lastMy.WriteSentWithoutResponse())
			}
			if repNet.OverallStatus != "outcome_unknown" || !repNet.RequireInspectDDL ||
				repNet.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
				repNet.StepResults[0].RecoveryFact != "verify_object_exists" {
				t.Fatalf("expected %s partial-response drop to yield outcome_unknown + verify_object_exists, got %+v", target.name, repNet)
			}
		})
	}
}
