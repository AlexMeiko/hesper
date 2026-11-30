package service_test

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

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
		fmt.Sprintf(`CREATE TABLE %s.drop_net_target (id INT PRIMARY KEY)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.drop_net_target VALUES (1), (2)`, schemaName),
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
		fmt.Sprintf(`ALTER TABLE %s.drop_net_target OWNER TO %s`, schemaName, pgTarget.rwUser),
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
	if lockRes.rep.OverallStatus != "outcome_unknown" || !lockRes.rep.RequireInspectDDL ||
		lockRes.rep.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
		lockRes.rep.StepResults[1].Outcome != dto.StepNotRun {
		t.Fatalf("expected step0=outcome_unknown step1=not_run on PG disconnect, got %+v", lockRes.rep)
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback PG lock tx: %v", err)
	}
	var lockT2Cnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.lock_t2`, schemaName)).Scan(&lockT2Cnt); err != nil {
		t.Fatalf("query lock_t2 after disconnect: %v", err)
	}
	if lockT2Cnt != 1 {
		t.Fatalf("lock_t2 MUST remain untouched after disconnect aborted step 1, got count=%d", lockT2Cnt)
	}

	// 6. Real TCP partial-response drop proxy on TRUNCATE TABLE -> MUST return StepOutcomeUnknown + verify_table_data
	// and observe 1-byte relay + WriteSent()==true && WriteSentWithoutResponse()==false on the PG driver!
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
	if repNet.OverallStatus != "outcome_unknown" || !repNet.RequireInspectDDL ||
		repNet.StepResults[0].Outcome != dto.StepOutcomeUnknown ||
		repNet.StepResults[0].RecoveryFact != "verify_table_data" {
		t.Fatalf("expected PG partial-response drop to yield outcome_unknown + verify_table_data, got %+v", repNet)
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
