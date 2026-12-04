package transfer_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"hesper/internal/driver"
	mysqldrv "hesper/internal/driver/mysql"
	pgdrv "hesper/internal/driver/postgres"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type lastTransferConnOpener struct {
	inner driver.Opener
	mu    sync.Mutex
	last  driver.Conn
}

func (o *lastTransferConnOpener) Type() dto.EngineType { return o.inner.Type() }

func (o *lastTransferConnOpener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	c, err := o.inner.Open(ctx, cfg)
	if err == nil {
		o.mu.Lock()
		o.last = c
		o.mu.Unlock()
	}
	return c, err
}

func (o *lastTransferConnOpener) LastConn() driver.Conn {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.last
}

type realTransferStack struct {
	connSvc     *service.ConnectionService
	transferSvc *service.TransferService
	sessMgr     *session.Manager
	tunnelMgr   *tunnel.Manager
	repo        *repository.LocalDB
	openers     map[dto.EngineType]*lastTransferConnOpener
	tmpDir      string
}

func (s *realTransferStack) lastConn(engine dto.EngineType) driver.Conn {
	if op := s.openers[engine]; op != nil {
		return op.LastConn()
	}
	return nil
}

func newRealTransferStack(t *testing.T) *realTransferStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	openers := map[dto.EngineType]*lastTransferConnOpener{
		dto.EngineSQLite:   {inner: sqlitedrv.NewOpener()},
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

	transferSvc := service.NewTransferService(sessMgr)
	transferSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	transferSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realTransferStack{
		connSvc:     connSvc,
		transferSvc: transferSvc,
		sessMgr:     sessMgr,
		tunnelMgr:   tunnelMgr,
		repo:        localDB,
		openers:     openers,
		tmpDir:      dir,
	}
}

func saveTransferConn(t *testing.T, svc *service.ConnectionService, req dto.SaveConnectionRequest) dto.ConnectionDTO {
	t.Helper()
	p, err := svc.SaveConnection(context.Background(), req)
	if err != nil {
		t.Fatalf("SaveConnection(%s): %v", req.Name, err)
	}
	return p
}

func requireRealTransferEndpoint(t *testing.T, label, host string, port int) {
	t.Helper()
	strict := os.Getenv("HESPER_REQUIRE_REAL_DB") == "1"
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 1500*time.Millisecond)
	if err != nil {
		if strict {
			t.Fatalf("%s at %s unreachable while HESPER_REQUIRE_REAL_DB=1: %v", label, addr, err)
		}
		t.Skipf("%s at %s unreachable (%v); start docker-compose.test.yml to run real DB transfer tests", label, addr, err)
	}
	_ = conn.Close()
}

func transferSuffix() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

// transferPrefixDropProxy forwards plaintext MySQL/MariaDB/PG traffic and, when armed with a SQL prefix,
// forwards the matching client query to the real DB, relays exactly 1 partial response byte back to the
// client, and closes both sockets to deterministically exercise WriteSent()==true && !WriteSentWithoutResponse().
type transferPrefixDropProxy struct {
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

func startTransferPrefixDropProxy(t *testing.T, backendAddr string, engine dto.EngineType) *transferPrefixDropProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen transferPrefixDropProxy: %v", err)
	}
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(pStr)
	px := &transferPrefixDropProxy{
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

func (p *transferPrefixDropProxy) ArmPrefix(prefix string) {
	p.mu.Lock()
	p.matchUpper = strings.ToUpper(strings.TrimSpace(prefix))
	p.mu.Unlock()
	p.relayedOneByte.Store(false)
	p.relayWriteErr.Store(nil)
}

func (p *transferPrefixDropProxy) consumeMatch(frame []byte) bool {
	cmd := strings.ToUpper(strings.TrimSpace(extractTransferWireSQL(p.engine, frame)))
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

func (p *transferPrefixDropProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = c.Close()
		return false
	}
	p.activeConn = append(p.activeConn, c)
	return true
}

func (p *transferPrefixDropProxy) Close() {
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

func (p *transferPrefixDropProxy) handleConn(clientConn net.Conn) {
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

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 8192)
		for {
			n, rerr := backendConn.Read(buf)
			if n > 0 {
				if shouldDropReply() {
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

	buf := make([]byte, 8192)
	var pending []byte
	for {
		n, rerr := clientConn.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			for {
				frame, rest, ok := nextTransferPlaintextFrame(p.engine, pending)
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

func nextTransferPlaintextFrame(engine dto.EngineType, pending []byte) (frame []byte, rest []byte, ok bool) {
	switch engine {
	case dto.EngineMySQL, dto.EngineMariaDB:
		if len(pending) < 4 {
			return nil, pending, false
		}
		pktLen := int(pending[0]) | int(pending[1])<<8 | int(pending[2])<<16
		total := 4 + pktLen
		if len(pending) < total {
			return nil, pending, false
		}
		return pending[:total], pending[total:], true

	case dto.EnginePostgres:
		if len(pending) < 4 {
			return nil, pending, false
		}
		if pending[0] == 0 {
			total := int(binary.BigEndian.Uint32(pending[:4]))
			if total < 8 {
				return pending, nil, true
			}
			if len(pending) < total {
				return nil, pending, false
			}
			return pending[:total], pending[total:], true
		}
		if len(pending) < 5 {
			return nil, pending, false
		}
		msgLen := int(binary.BigEndian.Uint32(pending[1:5]))
		if msgLen < 4 {
			return pending, nil, true
		}
		total := 1 + msgLen
		if len(pending) < total {
			return nil, pending, false
		}
		return pending[:total], pending[total:], true

	default:
		return pending, nil, len(pending) > 0
	}
}

func extractTransferWireSQL(engine dto.EngineType, frame []byte) string {
	switch engine {
	case dto.EngineMySQL, dto.EngineMariaDB:
		if len(frame) >= 5 && frame[4] == 0x03 {
			return strings.TrimSpace(string(frame[5:]))
		}
		return ""
	case dto.EnginePostgres:
		if len(frame) < 6 {
			return ""
		}
		switch frame[0] {
		case 'Q':
			return strings.TrimSpace(strings.TrimRight(string(frame[5:]), "\x00"))
		case 'P':
			payload := frame[5:]
			idx1 := bytes.IndexByte(payload, 0)
			if idx1 < 0 || idx1+1 >= len(payload) {
				return ""
			}
			rest := payload[idx1+1:]
			idx2 := bytes.IndexByte(rest, 0)
			if idx2 < 0 {
				return ""
			}
			return strings.TrimSpace(string(rest[:idx2]))
		default:
			return ""
		}
	default:
		return ""
	}
}

func execSQLiteScript(t *testing.T, dbPath string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("sqlite exec %q on %s: %v", s, dbPath, err)
		}
	}
}

// -----------------------------------------------------------------------------
// Gate 3 Scenario 1 (Import & Export side): SQLite OperationTargetSnapshot a.db -> b.db guard
// Always executes locally and in CI with zero external services.
// -----------------------------------------------------------------------------
func TestRealDBTransfer_Scenario1_SQLiteTargetSnapshotGuard(t *testing.T) {
	ctx := context.Background()
	st := newRealTransferStack(t)

	dbA := filepath.Join(st.tmpDir, "a.db")
	dbB := filepath.Join(st.tmpDir, "b.db")
	execSQLiteScript(t, dbA,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`,
		`INSERT INTO t VALUES (1, 'orig_a')`,
	)
	execSQLiteScript(t, dbB,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`,
		`INSERT INTO t VALUES (1, 'orig_b')`,
	)

	conn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:   "sqlite-snap-guard",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbA},
	})

	importFile := filepath.Join(st.tmpDir, "mut.sql")
	if err := os.WriteFile(importFile, []byte("INSERT INTO t (id, label) VALUES (2, 'from_import');\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	importPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: conn.ID,
		Database:     "main",
		FilePath:     importFile,
	})
	if err != nil {
		t.Fatalf("PreviewImportSQL(a.db): %v", err)
	}
	exportPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: conn.ID,
		Database:     "main",
		Tables:       []string{"t"},
		IncludeDDL:   true,
		IncludeData:  true,
	})
	if err != nil {
		t.Fatalf("PreviewExportSQL(a.db): %v", err)
	}

	// Retarget the SAME connection ID from a.db to b.db before executing import/export.
	if _, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID:     conn.ID,
		Name:   "sqlite-snap-guard",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: dbB},
	}); err != nil {
		t.Fatalf("retarget connection to b.db: %v", err)
	}

	_, err = st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
		TaskID:         "scen1-import-stale",
		ConnectionID:   conn.ID,
		Database:       "main",
		FilePath:       importFile,
		TargetSnapshot: importPrev.TargetSnapshot,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ERR_PLAN_INVALIDATED on stale import snapshot, got %v", err)
	}

	staleOut := filepath.Join(st.tmpDir, "should_not_exist.sql")
	_, err = st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
		TaskID:         "scen1-export-stale",
		ConnectionID:   conn.ID,
		Database:       "main",
		Tables:         []string{"t"},
		FilePath:       staleOut,
		IncludeDDL:     true,
		IncludeData:    true,
		TargetSnapshot: exportPrev.TargetSnapshot,
	})
	if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ERR_PLAN_INVALIDATED on stale export snapshot, got %v", err)
	}
	if _, statErr := os.Stat(staleOut); !os.IsNotExist(statErr) {
		t.Fatalf("stale export must not create target file, statErr=%v", statErr)
	}

	// Verify both a.db and b.db remain completely untouched.
	for label, p := range map[string]string{"a.db": dbA, "b.db": dbB} {
		db, oerr := sql.Open("sqlite", p)
		if oerr != nil {
			t.Fatalf("open %s: %v", label, oerr)
		}
		var cnt int
		var firstLabel string
		if qerr := db.QueryRow(`SELECT COUNT(*), MIN(label) FROM t`).Scan(&cnt, &firstLabel); qerr != nil {
			_ = db.Close()
			t.Fatalf("query %s: %v", label, qerr)
		}
		_ = db.Close()
		want := "orig_a"
		if label == "b.db" {
			want = "orig_b"
		}
		if cnt != 1 || firstLabel != want {
			t.Fatalf("%s must be untouched (cnt=1, label=%q), got cnt=%d label=%q", label, want, cnt, firstLabel)
		}
	}
}

// -----------------------------------------------------------------------------
// Gate 3 Scenario 3 (plus Scenario 4 SQLite SAVEPOINT):
// Real SQLite 3.54.1 audit trigger non-doubling, sqlite_sequence=100 -> 101,
// 1005-column wide table streaming export/import, outermost SAVEPOINT rollback,
// special values (BIGINT, '' vs NULL, control chars, >64KiB text, BLOB, generated cols),
// standalone index, EOF open tx rollback, and cyclic FK rejection.
// -----------------------------------------------------------------------------
func TestRealDBTransfer_Scenario3_SQLiteRoundTripWideTableAndSavepoint(t *testing.T) {
	ctx := context.Background()
	st := newRealTransferStack(t)

	t.Run("audit_trigger_no_double_and_sqlite_sequence_101", func(t *testing.T) {
		srcPath := filepath.Join(st.tmpDir, "sqlite_trig_src.db")
		dstPath := filepath.Join(st.tmpDir, "sqlite_trig_dst.db")
		execSQLiteScript(t, srcPath,
			`CREATE TABLE orders (id INTEGER PRIMARY KEY AUTOINCREMENT, item TEXT NOT NULL)`,
			`CREATE TABLE order_audit (id INTEGER PRIMARY KEY AUTOINCREMENT, order_id INTEGER NOT NULL, action TEXT NOT NULL)`,
			`CREATE TRIGGER trg_orders_audit AFTER INSERT ON orders BEGIN INSERT INTO order_audit(order_id, action) VALUES (NEW.id, 'created'); END`,
			`INSERT INTO orders(id, item) VALUES (10, 'alpha')`,
			`INSERT INTO orders(id, item) VALUES (25, 'beta')`,
			`INSERT INTO orders(id, item) VALUES (42, 'gamma')`,
			`UPDATE sqlite_sequence SET seq = 100 WHERE name = 'orders'`,
		)
		execSQLiteScript(t, dstPath, `PRAGMA user_version = 1`)

		srcConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-trig-src", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: srcPath},
		})
		dstConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-trig-dst", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: dstPath},
		})

		expPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: srcConn.ID, Database: "main", Tables: []string{"orders", "order_audit"}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || !expPrev.CanExport {
			t.Fatalf("PreviewExportSQL failed: prev=%+v err=%v", expPrev, err)
		}
		sqlFile := filepath.Join(st.tmpDir, "sqlite_trig.sql")
		expRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "sqlite-trig-exp", ConnectionID: srcConn.ID, Database: "main",
			Tables: []string{"orders", "order_audit"}, FilePath: sqlFile,
			IncludeDDL: true, IncludeData: true, TargetSnapshot: expPrev.TargetSnapshot,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ExportTablesSQL failed: res=%+v err=%v", expRes, err)
		}

		rawBytes, err := os.ReadFile(sqlFile)
		if err != nil {
			t.Fatal(err)
		}
		sqlText := string(rawBytes)
		insPos := strings.Index(sqlText, `INSERT INTO "orders"`)
		trigPos := strings.Index(sqlText, `CREATE TRIGGER`)
		if insPos < 0 || trigPos < 0 || trigPos < insPos {
			t.Fatalf("CREATE TRIGGER must appear AFTER INSERT INTO orders (ins=%d trig=%d)\n%s", insPos, trigPos, sqlText)
		}

		impPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: dstConn.ID, Database: "main", FilePath: sqlFile,
		})
		if err != nil {
			t.Fatalf("PreviewImportSQL: %v", err)
		}
		impRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-trig-imp", ConnectionID: dstConn.ID, Database: "main",
			FilePath: sqlFile, TargetSnapshot: impPrev.TargetSnapshot,
		})
		if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.FailedStmts != 0 {
			t.Fatalf("ImportSQLFile failed: res=%+v err=%v", impRes, err)
		}

		dstDB, err := sql.Open("sqlite", dstPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dstDB.Close() }()

		var orderCnt, auditCnt int
		if err := dstDB.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&orderCnt); err != nil {
			t.Fatal(err)
		}
		if err := dstDB.QueryRow(`SELECT COUNT(*) FROM order_audit`).Scan(&auditCnt); err != nil {
			t.Fatal(err)
		}
		if orderCnt != 3 || auditCnt != 3 {
			t.Fatalf("expected orders=3 and order_audit=3 (no trigger doubling!), got orders=%d audit=%d", orderCnt, auditCnt)
		}

		var nextID int64
		if err := dstDB.QueryRow(`INSERT INTO orders(item) VALUES ('fourth') RETURNING id`).Scan(&nextID); err != nil {
			t.Fatalf("insert 4th order: %v", err)
		}
		if nextID != 101 {
			t.Fatalf("expected next autoincrement ID == 101 after sqlite_sequence restore, got %d", nextID)
		}
		if err := dstDB.QueryRow(`SELECT COUNT(*) FROM order_audit`).Scan(&auditCnt); err != nil {
			t.Fatal(err)
		}
		if auditCnt != 4 {
			t.Fatalf("expected trigger to fire on new insert making order_audit=4, got %d", auditCnt)
		}
	})

	t.Run("wide_1005_columns_round_trip", func(t *testing.T) {
		srcPath := filepath.Join(st.tmpDir, "sqlite_wide_src.db")
		dstPath := filepath.Join(st.tmpDir, "sqlite_wide_dst.db")

		const extraCols = 1004 // total = 1005 columns (> maxPairedTypeofCols=1000)
		var colDefs strings.Builder
		colDefs.WriteString("id INTEGER PRIMARY KEY")
		var colNames, row1Vals, row2Vals []string
		colNames = append(colNames, "id")
		row1Vals = append(row1Vals, "1")
		row2Vals = append(row2Vals, "2")
		for i := 1; i <= extraCols; i++ {
			name := fmt.Sprintf("c%04d", i)
			fmt.Fprintf(&colDefs, ", %s ANY", name)
			colNames = append(colNames, name)
			switch i {
			case 1:
				row1Vals = append(row1Vals, "'00123'")
				row2Vals = append(row2Vals, "'2026-01-01'")
			case 2:
				row1Vals = append(row1Vals, "9007199254740993")
				row2Vals = append(row2Vals, "-42")
			case 3:
				row1Vals = append(row1Vals, "3.141592653589793")
				row2Vals = append(row2Vals, "0.5")
			case 4:
				row1Vals = append(row1Vals, "X'DEADBEEF'")
				row2Vals = append(row2Vals, "X''")
			case 5:
				row1Vals = append(row1Vals, "''")
				row2Vals = append(row2Vals, "NULL")
			case extraCols:
				row1Vals = append(row1Vals, "'tail_1004'")
				row2Vals = append(row2Vals, "1004")
			default:
				if i%2 == 0 {
					row1Vals = append(row1Vals, strconv.Itoa(i))
					row2Vals = append(row2Vals, "NULL")
				} else {
					row1Vals = append(row1Vals, "NULL")
					row2Vals = append(row2Vals, fmt.Sprintf("'v%d'", i))
				}
			}
		}

		execSQLiteScript(t, srcPath,
			fmt.Sprintf("CREATE TABLE wide_1005 (%s) STRICT", colDefs.String()),
			fmt.Sprintf("INSERT INTO wide_1005 (%s) VALUES (%s)", strings.Join(colNames, ","), strings.Join(row1Vals, ",")),
			fmt.Sprintf("INSERT INTO wide_1005 (%s) VALUES (%s)", strings.Join(colNames, ","), strings.Join(row2Vals, ",")),
		)
		execSQLiteScript(t, dstPath, `PRAGMA user_version = 1`)

		srcConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-wide-src", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: srcPath},
		})
		dstConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-wide-dst", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: dstPath},
		})

		expPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: srcConn.ID, Database: "main", Tables: []string{"wide_1005"}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || !expPrev.CanExport {
			t.Fatalf("PreviewExportSQL wide_1005: prev=%+v err=%v", expPrev, err)
		}
		sqlFile := filepath.Join(st.tmpDir, "wide_1005.sql")
		expRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "sqlite-wide-exp", ConnectionID: srcConn.ID, Database: "main",
			Tables: []string{"wide_1005"}, FilePath: sqlFile,
			IncludeDDL: true, IncludeData: true, TargetSnapshot: expPrev.TargetSnapshot,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 2 {
			t.Fatalf("ExportTablesSQL wide_1005 failed: res=%+v err=%v", expRes, err)
		}

		impPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: dstConn.ID, Database: "main", FilePath: sqlFile,
		})
		if err != nil {
			t.Fatalf("PreviewImportSQL wide_1005: %v", err)
		}
		impRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-wide-imp", ConnectionID: dstConn.ID, Database: "main",
			FilePath: sqlFile, TargetSnapshot: impPrev.TargetSnapshot,
		})
		if err != nil || impRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ImportSQLFile wide_1005 failed: res=%+v err=%v", impRes, err)
		}

		dstDB, err := sql.Open("sqlite", dstPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dstDB.Close() }()

		var (
			c1, t1 string
			c2     int64
			t2     string
			c3     float64
			t3     string
			c4     []byte
			t4     string
			c5, t5 string
			cLast  string
			tLast  string
		)
		if err := dstDB.QueryRow(`
			SELECT c0001, typeof(c0001), c0002, typeof(c0002), c0003, typeof(c0003),
			       c0004, typeof(c0004), c0005, typeof(c0005), c1004, typeof(c1004)
			FROM wide_1005 WHERE id = 1`,
		).Scan(&c1, &t1, &c2, &t2, &c3, &t3, &c4, &t4, &c5, &t5, &cLast, &tLast); err != nil {
			t.Fatalf("verify wide_1005 row 1: %v", err)
		}
		if t1 != "text" || c1 != "00123" {
			t.Fatalf("c0001 text leading-zero drift: type=%s val=%q", t1, c1)
		}
		if t2 != "integer" || c2 != 9007199254740993 {
			t.Fatalf("c0002 bigint drift: type=%s val=%d", t2, c2)
		}
		if t3 != "real" || c3 != 3.141592653589793 {
			t.Fatalf("c0003 real drift: type=%s val=%v", t3, c3)
		}
		if t4 != "blob" || strings.ToUpper(hex.EncodeToString(c4)) != "DEADBEEF" {
			t.Fatalf("c0004 blob drift: type=%s val=%x", t4, c4)
		}
		if t5 != "text" || c5 != "" {
			t.Fatalf("c0005 empty string drift: type=%s val=%q", t5, c5)
		}
		if tLast != "text" || cLast != "tail_1004" {
			t.Fatalf("c1004 tail col drift: type=%s val=%q", tLast, cLast)
		}
	})

	t.Run("outermost_savepoint_and_eof_tx_rollback", func(t *testing.T) {
		dbPath := filepath.Join(st.tmpDir, "sqlite_sp.db")
		execSQLiteScript(t, dbPath, `CREATE TABLE sp_tbl (id INTEGER PRIMARY KEY, note TEXT NOT NULL)`)
		conn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-sp", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: dbPath},
		})

		spFile := filepath.Join(st.tmpDir, "sp_err.sql")
		spSQL := strings.Join([]string{
			"SAVEPOINT sp1;",
			"INSERT INTO sp_tbl (id, note) VALUES (1, 'ok');",
			"INSERT INTO sp_tbl (id, note) VALUES (1, 'dup_pk_error');",
			"RELEASE sp1;",
			"INSERT INTO sp_tbl (id, note) VALUES (2, 'after_sp_must_not_run');",
		}, "\n") + "\n"
		if err := os.WriteFile(spFile, []byte(spSQL), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: conn.ID, Database: "main", FilePath: spFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-sp-err", ConnectionID: conn.ID, Database: "main",
			FilePath: spFile, ContinueOnError: true, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("ImportSQLFile savepoint: %v", err)
		}
		if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError {
			t.Fatalf("expected Status=failed & TxRolledBackOnError=true for outermost SAVEPOINT error, got %+v", res)
		}

		// Also verify EOF open tx does NOT commit.
		eofFile := filepath.Join(st.tmpDir, "eof_open.sql")
		if err := os.WriteFile(eofFile, []byte("BEGIN;\nINSERT INTO sp_tbl (id, note) VALUES (99, 'uncommitted');\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		eofPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: conn.ID, Database: "main", FilePath: eofFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		eofRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-eof-tx", ConnectionID: conn.ID, Database: "main",
			FilePath: eofFile, TargetSnapshot: eofPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("ImportSQLFile EOF tx: %v", err)
		}
		if eofRes.Status != dto.TransferStatusFailed || !eofRes.UncommittedTxRolledBack {
			t.Fatalf("expected Status=failed & UncommittedTxRolledBack=true on EOF open tx, got %+v", eofRes)
		}

		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sp_tbl`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 rows after SAVEPOINT rollback and EOF rollback, got %d", cnt)
		}
	})

	t.Run("special_values_generated_cols_and_cyclic_fk_reject", func(t *testing.T) {
		srcPath := filepath.Join(st.tmpDir, "sqlite_spec_src.db")
		dstPath := filepath.Join(st.tmpDir, "sqlite_spec_dst.db")
		longText := strings.Repeat("中文行1\\path\r\n'quote'\t", 3000) // > 64 KiB
		rawBlob := bytes.Repeat([]byte{0x00, 0x01, 0xFE, 0xFF, 0xDE, 0xAD, 0xBE, 0xEF}, 1280)

		db, err := sql.Open("sqlite", srcPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`CREATE TABLE spec_tbl (
				id INTEGER PRIMARY KEY,
				big_n INTEGER NOT NULL,
				txt TEXT,
				raw_b BLOB,
				gen_stored INTEGER GENERATED ALWAYS AS (big_n + 1) STORED,
				gen_virtual INTEGER GENERATED ALWAYS AS (big_n - 1) VIRTUAL
			)`,
			`CREATE INDEX idx_spec_big ON spec_tbl (big_n)`,
			`CREATE TABLE cyc_a (id INTEGER PRIMARY KEY, b_id INTEGER REFERENCES cyc_b(id))`,
			`CREATE TABLE cyc_b (id INTEGER PRIMARY KEY, a_id INTEGER REFERENCES cyc_a(id))`,
		} {
			if _, err := db.Exec(q); err != nil {
				_ = db.Close()
				t.Fatalf("setup %q: %v", q, err)
			}
		}
		if _, err := db.Exec(`INSERT INTO spec_tbl (id, big_n, txt, raw_b) VALUES (?, ?, ?, ?)`, 1, int64(9007199254740993), longText, rawBlob); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO spec_tbl (id, big_n, txt, raw_b) VALUES (?, ?, ?, ?)`, 2, int64(-9223372036854775807), "", []byte{}); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO spec_tbl (id, big_n, txt, raw_b) VALUES (?, ?, ?, ?)`, 3, int64(42), nil, nil); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
		execSQLiteScript(t, dstPath, `PRAGMA user_version = 1`)

		srcConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-spec-src", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: srcPath},
		})
		dstConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-spec-dst", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: dstPath},
		})

		// Cyclic FK must fail preview AND reject export before creating file.
		cycPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: srcConn.ID, Database: "main", Tables: []string{"cyc_a", "cyc_b"}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil {
			t.Fatalf("PreviewExportSQL cyclic: %v", err)
		}
		if cycPrev.CanExport || len(cycPrev.UnsupportedObjects) == 0 {
			t.Fatalf("expected cyclic FK to be rejected in preview, got %+v", cycPrev)
		}
		cycOut := filepath.Join(st.tmpDir, "cyc_should_not_exist.sql")
		if _, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "sqlite-cyc-exp", ConnectionID: srcConn.ID, Database: "main",
			Tables: []string{"cyc_a", "cyc_b"}, FilePath: cycOut,
			IncludeDDL: true, IncludeData: true, TargetSnapshot: cycPrev.TargetSnapshot,
		}); err == nil {
			t.Fatal("expected cyclic FK ExportTablesSQL to fail")
		}
		if _, statErr := os.Stat(cycOut); !os.IsNotExist(statErr) {
			t.Fatalf("cyclic FK export must fail before creating target file, statErr=%v", statErr)
		}

		// Round-trip spec_tbl.
		specPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: srcConn.ID, Database: "main", Tables: []string{"spec_tbl"}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || !specPrev.CanExport {
			t.Fatalf("PreviewExportSQL spec_tbl: prev=%+v err=%v", specPrev, err)
		}
		specFile := filepath.Join(st.tmpDir, "sqlite_spec.sql")
		expRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "sqlite-spec-exp", ConnectionID: srcConn.ID, Database: "main",
			Tables: []string{"spec_tbl"}, FilePath: specFile,
			IncludeDDL: true, IncludeData: true, TargetSnapshot: specPrev.TargetSnapshot,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ExportTablesSQL spec_tbl: res=%+v err=%v", expRes, err)
		}
		impPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: dstConn.ID, Database: "main", FilePath: specFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		impRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-spec-imp", ConnectionID: dstConn.ID, Database: "main",
			FilePath: specFile, TargetSnapshot: impPrev.TargetSnapshot,
		})
		if err != nil || impRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ImportSQLFile spec_tbl: res=%+v err=%v", impRes, err)
		}

		dstDB, err := sql.Open("sqlite", dstPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dstDB.Close() }()

		var bigN, genS, genV int64
		var txt sql.NullString
		var blob []byte
		if err := dstDB.QueryRow(`SELECT big_n, txt, raw_b, gen_stored, gen_virtual FROM spec_tbl WHERE id = 1`).Scan(&bigN, &txt, &blob, &genS, &genV); err != nil {
			t.Fatal(err)
		}
		if bigN != 9007199254740993 || !txt.Valid || txt.String != longText || !bytes.Equal(blob, rawBlob) || genS != 9007199254740994 || genV != 9007199254740992 {
			t.Fatalf("row 1 round-trip mismatch: big=%d txtLen=%d/%d blobEq=%v genS=%d genV=%d", bigN, len(txt.String), len(longText), bytes.Equal(blob, rawBlob), genS, genV)
		}
		var txt2 sql.NullString
		var b2Type string
		if err := dstDB.QueryRow(`SELECT txt, typeof(raw_b) FROM spec_tbl WHERE id = 2`).Scan(&txt2, &b2Type); err != nil {
			t.Fatal(err)
		}
		if !txt2.Valid || txt2.String != "" || b2Type != "blob" {
			t.Fatalf("row 2 empty string / 0-byte blob mismatch: txt2=%+v b2Type=%s", txt2, b2Type)
		}
		var txt3, b3Type string
		if err := dstDB.QueryRow(`SELECT typeof(txt), typeof(raw_b) FROM spec_tbl WHERE id = 3`).Scan(&txt3, &b3Type); err != nil {
			t.Fatal(err)
		}
		if txt3 != "null" || b3Type != "null" {
			t.Fatalf("row 3 NULL mismatch: txt=%s blob=%s", txt3, b3Type)
		}
		var idxCnt int
		if err := dstDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_spec_big'`).Scan(&idxCnt); err != nil {
			t.Fatal(err)
		}
		if idxCnt != 1 {
			t.Fatalf("expected standalone index idx_spec_big restored, got %d", idxCnt)
		}
	})

	t.Run("utf16le_encoding_multiline_round_trip", func(t *testing.T) {
		srcPath := filepath.Join(st.tmpDir, "sqlite_utf16_src.db")
		dstPath := filepath.Join(st.tmpDir, "sqlite_utf16_dst.db")
		multiLine := strings.Repeat("UTF16中文\\path\r\n'q'\t", 600) // > 1000 control-byte parts

		srcDB, err := sql.Open("sqlite", srcPath)
		if err != nil {
			t.Fatal(err)
		}
		srcDB.SetMaxOpenConns(1)
		for _, q := range []string{
			`PRAGMA encoding = 'UTF-16le'`,
			`CREATE TABLE u16_tbl (id INTEGER PRIMARY KEY, body TEXT NOT NULL)`,
		} {
			if _, err := srcDB.Exec(q); err != nil {
				_ = srcDB.Close()
				t.Fatalf("utf16 setup %q: %v", q, err)
			}
		}
		if _, err := srcDB.Exec(`INSERT INTO u16_tbl (id, body) VALUES (1, ?)`, multiLine); err != nil {
			_ = srcDB.Close()
			t.Fatal(err)
		}
		_ = srcDB.Close()

		// Initialize dstPath with a real UTF-16le database header on a single connection.
		dstInitDB, err := sql.Open("sqlite", dstPath)
		if err != nil {
			t.Fatal(err)
		}
		dstInitDB.SetMaxOpenConns(1)
		for _, q := range []string{
			`PRAGMA encoding = 'UTF-16le'`,
			`CREATE TABLE _u16_init (x INT)`,
			`DROP TABLE _u16_init`,
		} {
			if _, err := dstInitDB.Exec(q); err != nil {
				_ = dstInitDB.Close()
				t.Fatalf("utf16 dst init %q: %v", q, err)
			}
		}
		_ = dstInitDB.Close()

		srcConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-u16-src", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: srcPath},
		})
		dstConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-u16-dst", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: dstPath},
		})
		expPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: srcConn.ID, Database: "main", Tables: []string{"u16_tbl"}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || !expPrev.CanExport {
			t.Fatalf("PreviewExportSQL utf16: prev=%+v err=%v", expPrev, err)
		}
		u16SQL := filepath.Join(st.tmpDir, "sqlite_utf16.sql")
		expRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "sqlite-u16-exp", ConnectionID: srcConn.ID, Database: "main",
			Tables: []string{"u16_tbl"}, FilePath: u16SQL, IncludeDDL: true, IncludeData: true,
			TargetSnapshot: expPrev.TargetSnapshot,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ExportTablesSQL utf16: res=%+v err=%v", expRes, err)
		}
		impPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: dstConn.ID, Database: "main", FilePath: u16SQL,
		})
		if err != nil {
			t.Fatal(err)
		}
		impRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-u16-imp", ConnectionID: dstConn.ID, Database: "main",
			FilePath: u16SQL, TargetSnapshot: impPrev.TargetSnapshot,
		})
		if err != nil || impRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ImportSQLFile utf16: res=%+v err=%v", impRes, err)
		}
		dstDB, err := sql.Open("sqlite", dstPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dstDB.Close() }()
		var gotBody, gotEnc string
		if err := dstDB.QueryRow(`PRAGMA encoding`).Scan(&gotEnc); err != nil {
			t.Fatal(err)
		}
		if err := dstDB.QueryRow(`SELECT body FROM u16_tbl WHERE id = 1`).Scan(&gotBody); err != nil {
			t.Fatal(err)
		}
		if !strings.EqualFold(gotEnc, "UTF-16le") || gotBody != multiLine {
			t.Fatalf("UTF-16le round-trip mismatch: enc=%s len=%d/%d", gotEnc, len(gotBody), len(multiLine))
		}
	})

	t.Run("sqlite_continue_on_error_duplicate_pk", func(t *testing.T) {
		dbPath := filepath.Join(st.tmpDir, "sqlite_cont.db")
		execSQLiteScript(t, dbPath, `CREATE TABLE dup_tbl (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`)
		conn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-cont", Driver: dto.EngineSQLite, Params: dto.ConnectionParams{FilePath: dbPath},
		})
		scriptPath := filepath.Join(st.tmpDir, "sqlite_cont.sql")
		script := "INSERT INTO dup_tbl VALUES (1, 'first');\nINSERT INTO dup_tbl VALUES (1, 'dup_pk');\nINSERT INTO dup_tbl VALUES (2, 'second');\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: conn.ID, Database: "main", FilePath: scriptPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "sqlite-cont-1", ConnectionID: conn.ID, Database: "main",
			FilePath: scriptPath, ContinueOnError: true, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusPartialFailed || res.ExecutedSucceededStmts != 2 || res.FailedStmts != 1 {
			t.Fatalf("expected SQLite ContinueOnError duplicate PK -> partial_failed (2 ok, 1 failed), got %+v", res)
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM dup_tbl`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 2 {
			t.Fatalf("expected 2 valid rows persisted under ContinueOnError, got %d", cnt)
		}
	})
}

// -----------------------------------------------------------------------------
// Gate 3 Scenario 2: Real PostgreSQL 16
// Custom schema "app", non-contiguous GENERATED ALWAYS AS IDENTITY (10, 42) with
// setval(100, true, inc=1), inline UNIQUE(code), ordinary SERIAL, standalone unique
// index referenced by child FK -> export & import into another empty DB's "app" schema:
//   - No duplicate CREATE INDEX for PK / inline UNIQUE(code)
//   - Standalone unique index created before child FK
//   - Exact IDs 10, 42 + next INSERT RETURNING id == 101 + SERIAL works
//   - PreviewExportSQL(["child"]) returns ExternalFKParents == ["parent"]
//   - Data-only export/import does NOT alter target sequence
//   - Unsupported partitioned table & missing sequence SELECT privilege rejected cleanly
// -----------------------------------------------------------------------------
func TestRealDBTransfer_Scenario2_Postgres16RoundTripAndSequences(t *testing.T) {
	requireRealTransferEndpoint(t, "PostgreSQL 16", "127.0.0.1", 15432)
	ctx := context.Background()
	st := newRealTransferStack(t)

	adminBase, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
	if err != nil {
		t.Fatalf("connect pg superuser: %v", err)
	}
	t.Cleanup(func() { _ = adminBase.Close(context.Background()) })

	suf := transferSuffix()
	srcDBName := "tr_pg_src_" + suf
	dstDBName := "tr_pg_dst_" + suf
	if _, err := adminBase.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s OWNER sqlm_rw`, srcDBName)); err != nil {
		t.Fatalf("create %s: %v", srcDBName, err)
	}
	t.Cleanup(func() {
		st.sessMgr.CloseAll()
		cCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = adminBase.Exec(cCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, srcDBName))
	})
	if _, err := adminBase.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s OWNER sqlm_rw`, dstDBName)); err != nil {
		t.Fatalf("create %s: %v", dstDBName, err)
	}
	t.Cleanup(func() {
		st.sessMgr.CloseAll()
		cCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = adminBase.Exec(cCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, dstDBName))
	})

	srcAdmin, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/%s?sslmode=disable", srcDBName))
	if err != nil {
		t.Fatalf("connect %s: %v", srcDBName, err)
	}
	t.Cleanup(func() { _ = srcAdmin.Close(context.Background()) })

	dstAdmin, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/%s?sslmode=disable", dstDBName))
	if err != nil {
		t.Fatalf("connect %s: %v", dstDBName, err)
	}
	t.Cleanup(func() { _ = dstAdmin.Close(context.Background()) })

	longText := strings.Repeat("PG长文本\\path\r\n'quote'\t", 3000) // > 64 KiB
	rawBin := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x11}, 512)

	setupSrc := []string{
		`CREATE SCHEMA "app" AUTHORIZATION sqlm_rw`,
		`CREATE TABLE "app"."parent" (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			code TEXT NOT NULL UNIQUE,
			serial_no SERIAL NOT NULL,
			email TEXT NOT NULL,
			amount NUMERIC(38, 10) NOT NULL,
			note TEXT,
			raw_bin BYTEA,
			doubled BIGINT GENERATED ALWAYS AS (id * 2) STORED
		)`,
		`CREATE UNIQUE INDEX idx_parent_email ON "app"."parent" (email)`,
		`CREATE TABLE "app"."child" (
			id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
			parent_id BIGINT NOT NULL REFERENCES "app"."parent"(id),
			parent_email TEXT NOT NULL REFERENCES "app"."parent"(email),
			label TEXT NOT NULL
		)`,
		`ALTER TABLE "app"."parent" OWNER TO sqlm_rw`,
		`ALTER TABLE "app"."child" OWNER TO sqlm_rw`,
		`CREATE TABLE "app"."part_tbl" (id INT NOT NULL, created_at DATE NOT NULL) PARTITION BY RANGE (created_at)`,
		`ALTER TABLE "app"."part_tbl" OWNER TO sqlm_rw`,
		// Table owned by postgres where sqlm_ro has SELECT on table ONLY, NOT on sequence!
		`CREATE TABLE "app"."seq_noperm" (id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, title TEXT)`,
		`GRANT CONNECT ON DATABASE ` + srcDBName + ` TO sqlm_ro`,
		`GRANT USAGE ON SCHEMA "app" TO sqlm_ro`,
		`GRANT SELECT ON TABLE "app"."seq_noperm" TO sqlm_ro`,
	}
	for _, q := range setupSrc {
		if _, err := srcAdmin.Exec(ctx, q); err != nil {
			t.Fatalf("pg src setup %q: %v", q, err)
		}
	}
	if _, err := srcAdmin.Exec(ctx,
		`INSERT INTO "app"."parent" (id, code, email, amount, note, raw_bin) OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3, $4, $5, $6)`,
		int64(10), "c1", "p10@example.com", "1234567890123456789012345678.1234567890", longText, rawBin,
	); err != nil {
		t.Fatalf("insert parent 10: %v", err)
	}
	if _, err := srcAdmin.Exec(ctx,
		`INSERT INTO "app"."parent" (id, code, email, amount, note, raw_bin) OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3, $4, $5, $6)`,
		int64(42), "c2", "p42@example.com", "-0.0000000001", "", []byte{},
	); err != nil {
		t.Fatalf("insert parent 42: %v", err)
	}
	if _, err := srcAdmin.Exec(ctx,
		`SELECT pg_catalog.setval(pg_get_serial_sequence('"app"."parent"', 'id'), 100, true)`,
	); err != nil {
		t.Fatalf("setval parent id seq: %v", err)
	}
	if _, err := srcAdmin.Exec(ctx,
		`INSERT INTO "app"."child" (parent_id, parent_email, label) VALUES (10, 'p10@example.com', 'k1'), (42, 'p42@example.com', 'k2')`,
	); err != nil {
		t.Fatalf("insert child: %v", err)
	}

	// Destination empty DB has the same empty schema "app".
	if _, err := dstAdmin.Exec(ctx, `CREATE SCHEMA "app" AUTHORIZATION sqlm_rw`); err != nil {
		t.Fatalf("create dst schema app: %v", err)
	}

	srcConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "pg16-tr-src", Driver: dto.EnginePostgres,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 15432, Username: "sqlm_rw", DefaultDatabase: srcDBName, TLS: dto.TLSConfig{Mode: "disable"}},
		Password: "sqlm_rw_pw", UpdatePassword: true,
	})
	dstConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "pg16-tr-dst", Driver: dto.EnginePostgres,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 15432, Username: "sqlm_rw", DefaultDatabase: dstDBName, TLS: dto.TLSConfig{Mode: "disable"}},
		Password: "sqlm_rw_pw", UpdatePassword: true,
	})
	roConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "pg16-tr-ro", Driver: dto.EnginePostgres, ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 15432, Username: "sqlm_ro", DefaultDatabase: srcDBName, TLS: dto.TLSConfig{Mode: "disable"}},
		Password: "sqlm_ro_pw", UpdatePassword: true,
	})

	// 1. PreviewExportSQL(["child"]) returns ExternalFKParents == ["parent"].
	childOnlyPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: srcConn.ID, Database: srcDBName, Schema: "app", Tables: []string{"child"}, IncludeDDL: true, IncludeData: true,
	})
	if err != nil {
		t.Fatalf("PreviewExportSQL child only: %v", err)
	}
	if !slices.Equal(childOnlyPrev.ExternalFKParents, []string{"parent"}) {
		t.Fatalf("expected ExternalFKParents=[parent], got %+v", childOnlyPrev.ExternalFKParents)
	}

	// 2. Unsupported partitioned table & missing sequence SELECT privilege must be rejected cleanly.
	partPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: srcConn.ID, Database: srcDBName, Schema: "app", Tables: []string{"part_tbl"}, IncludeDDL: true, IncludeData: true,
	})
	if err != nil {
		t.Fatalf("PreviewExportSQL part_tbl: %v", err)
	}
	if partPrev.CanExport || len(partPrev.UnsupportedObjects) == 0 {
		t.Fatalf("expected partitioned table rejected in preview, got %+v", partPrev)
	}
	noPermPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: roConn.ID, Database: srcDBName, Schema: "app", Tables: []string{"seq_noperm"}, IncludeDDL: true, IncludeData: true,
	})
	if err != nil {
		t.Fatalf("PreviewExportSQL seq_noperm: %v", err)
	}
	if noPermPrev.CanExport || len(noPermPrev.UnsupportedObjects) == 0 {
		t.Fatalf("expected missing sequence SELECT privilege rejected in preview, got %+v", noPermPrev)
	}
	noPermFile := filepath.Join(st.tmpDir, "pg_noperm_should_not_exist.sql")
	if _, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
		TaskID: "pg-noperm-exp", ConnectionID: roConn.ID, Database: srcDBName, Schema: "app",
		Tables: []string{"seq_noperm"}, FilePath: noPermFile, IncludeDDL: true, IncludeData: true,
		TargetSnapshot: noPermPrev.TargetSnapshot,
	}); err == nil {
		t.Fatal("expected missing sequence SELECT privilege export to fail")
	}
	if _, statErr := os.Stat(noPermFile); !os.IsNotExist(statErr) {
		t.Fatalf("rejected PG export must not create target file, statErr=%v", statErr)
	}

	// 3. Full export of ["child", "parent"] -> topological order puts parent + idx_parent_email before child!
	fullPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: srcConn.ID, Database: srcDBName, Schema: "app", Tables: []string{"child", "parent"}, IncludeDDL: true, IncludeData: true,
	})
	if err != nil || !fullPrev.CanExport {
		t.Fatalf("PreviewExportSQL full: prev=%+v err=%v", fullPrev, err)
	}
	if len(fullPrev.SnapshotWarnings) == 0 {
		t.Fatalf("expected PG sequence MVCC SnapshotWarnings, got none")
	}
	fullSQLFile := filepath.Join(st.tmpDir, "pg_full.sql")
	expRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
		TaskID: "pg-full-exp", ConnectionID: srcConn.ID, Database: srcDBName, Schema: "app",
		Tables: []string{"child", "parent"}, FilePath: fullSQLFile,
		IncludeDDL: true, IncludeData: true, TargetSnapshot: fullPrev.TargetSnapshot,
	})
	if err != nil || expRes.Status != dto.TransferStatusSucceeded {
		t.Fatalf("ExportTablesSQL PG full: res=%+v err=%v", expRes, err)
	}

	exportedBytes, err := os.ReadFile(fullSQLFile)
	if err != nil {
		t.Fatal(err)
	}
	exportedSQL := string(exportedBytes)
	var createIdxLines []string
	for _, line := range strings.Split(exportedSQL, "\n") {
		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(upper, "CREATE UNIQUE INDEX ") || strings.HasPrefix(upper, "CREATE INDEX ") {
			createIdxLines = append(createIdxLines, trimmed)
			if strings.Contains(trimmed, "parent_pkey") || strings.Contains(trimmed, "parent_code_key") {
				t.Fatalf("exported SQL must not emit duplicate CREATE INDEX for PK or inline UNIQUE(code): %s", trimmed)
			}
		}
	}
	if len(createIdxLines) != 1 || !strings.Contains(createIdxLines[0], "idx_parent_email") {
		t.Fatalf("expected exactly 1 standalone CREATE UNIQUE INDEX (idx_parent_email), got %v\n%s", createIdxLines, exportedSQL)
	}
	idxPos := strings.Index(exportedSQL, "idx_parent_email")
	childCreatePos := strings.Index(exportedSQL, `CREATE TABLE "app"."child"`)
	if idxPos < 0 || childCreatePos < 0 || idxPos > childCreatePos {
		t.Fatalf("idx_parent_email must be created BEFORE CREATE TABLE app.child (idx=%d child=%d)", idxPos, childCreatePos)
	}
	if !strings.Contains(exportedSQL, "OVERRIDING SYSTEM VALUE") {
		t.Fatalf("expected OVERRIDING SYSTEM VALUE for GENERATED ALWAYS AS IDENTITY")
	}

	// 4. Import into empty dstDBName ("app" schema) and verify full fidelity + next ID == 101!
	impPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: dstConn.ID, Database: dstDBName, Schema: "app", FilePath: fullSQLFile,
	})
	if err != nil {
		t.Fatalf("PreviewImportSQL PG dst: %v", err)
	}
	impRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
		TaskID: "pg-full-imp", ConnectionID: dstConn.ID, Database: dstDBName, Schema: "app",
		FilePath: fullSQLFile, TargetSnapshot: impPrev.TargetSnapshot,
	})
	if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.FailedStmts != 0 {
		t.Fatalf("ImportSQLFile PG dst failed: res=%+v err=%v", impRes, err)
	}

	rows, err := dstAdmin.Query(ctx, `SELECT id, code, email, amount::text, note, raw_bin, doubled FROM "app"."parent" ORDER BY id`)
	if err != nil {
		t.Fatalf("verify dst parent: %v", err)
	}
	var gotIDs []int64
	for rows.Next() {
		var id, doubled int64
		var code, email, amount string
		var note *string
		var bin []byte
		if err := rows.Scan(&id, &code, &email, &amount, &note, &bin, &doubled); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		gotIDs = append(gotIDs, id)
		if id == 10 {
			if code != "c1" || amount != "1234567890123456789012345678.1234567890" || note == nil || *note != longText || !bytes.Equal(bin, rawBin) || doubled != 20 {
				rows.Close()
				noteDesc := "<nil>"
				if note != nil {
					noteDesc = fmt.Sprintf("len=%d", len(*note))
				}
				t.Fatalf("parent id=10 fidelity mismatch: code=%s amt=%s note=%s binEq=%v doubled=%d", code, amount, noteDesc, bytes.Equal(bin, rawBin), doubled)
			}
		}
		if id == 42 {
			if code != "c2" || amount != "-0.0000000001" || note == nil || *note != "" || len(bin) != 0 || bin == nil || doubled != 84 {
				rows.Close()
				t.Fatalf("parent id=42 fidelity mismatch: code=%s amt=%s note=%v binNil=%v binLen=%d doubled=%d", code, amount, note, bin == nil, len(bin), doubled)
			}
		}
	}
	rows.Close()
	if !slices.Equal(gotIDs, []int64{10, 42}) {
		t.Fatalf("expected restored parent IDs [10, 42], got %v", gotIDs)
	}

	var childCnt, fkCnt int
	if err := dstAdmin.QueryRow(ctx, `SELECT COUNT(*) FROM "app"."child"`).Scan(&childCnt); err != nil {
		t.Fatal(err)
	}
	if err := dstAdmin.QueryRow(ctx, `
		SELECT COUNT(*) FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'app' AND c.relname = 'child' AND con.contype = 'f'`,
	).Scan(&fkCnt); err != nil {
		t.Fatal(err)
	}
	if childCnt != 2 || fkCnt != 2 {
		t.Fatalf("expected child rows=2 and FK count=2, got rows=%d fks=%d", childCnt, fkCnt)
	}

	var newID, newSerial int64
	if err := dstAdmin.QueryRow(ctx,
		`INSERT INTO "app"."parent" (code, email, amount) VALUES ('c3', 'next@example.com', 1.5) RETURNING id, serial_no`,
	).Scan(&newID, &newSerial); err != nil {
		t.Fatalf("insert next parent row: %v", err)
	}
	if newID != 101 {
		t.Fatalf("expected exact next IDENTITY id == 101, got %d", newID)
	}
	if newSerial <= 2 {
		t.Fatalf("expected SERIAL column to advance cleanly past restored rows (>2), got %d", newSerial)
	}

	// 5. Data-only export/import must NOT modify target sequence!
	dataPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
		ConnectionID: srcConn.ID, Database: srcDBName, Schema: "app", Tables: []string{"parent"}, IncludeDDL: false, IncludeData: true,
	})
	if err != nil || !dataPrev.CanExport {
		t.Fatalf("PreviewExportSQL data-only: prev=%+v err=%v", dataPrev, err)
	}
	dataOnlyFile := filepath.Join(st.tmpDir, "pg_data_only.sql")
	dataExpRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
		TaskID: "pg-data-only-exp", ConnectionID: srcConn.ID, Database: srcDBName, Schema: "app",
		Tables: []string{"parent"}, FilePath: dataOnlyFile,
		IncludeDDL: false, IncludeData: true, TargetSnapshot: dataPrev.TargetSnapshot,
	})
	if err != nil || dataExpRes.Status != dto.TransferStatusSucceeded {
		t.Fatalf("ExportTablesSQL data-only: res=%+v err=%v", dataExpRes, err)
	}
	dataOnlySQL, _ := os.ReadFile(dataOnlyFile)
	if strings.Contains(string(dataOnlySQL), "setval") {
		t.Fatalf("data-only export must NOT emit setval statements:\n%s", string(dataOnlySQL))
	}
	// Reset dst tables and advance dst sequence to 500, then import data-only and assert next ID == 501!
	if _, err := dstAdmin.Exec(ctx, `TRUNCATE TABLE "app"."child", "app"."parent"`); err != nil {
		t.Fatal(err)
	}
	if _, err := dstAdmin.Exec(ctx, `SELECT pg_catalog.setval(pg_get_serial_sequence('"app"."parent"', 'id'), 500, true)`); err != nil {
		t.Fatal(err)
	}
	dataImpPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
		ConnectionID: dstConn.ID, Database: dstDBName, Schema: "app", FilePath: dataOnlyFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	dataImpRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
		TaskID: "pg-data-only-imp", ConnectionID: dstConn.ID, Database: dstDBName, Schema: "app",
		FilePath: dataOnlyFile, TargetSnapshot: dataImpPrev.TargetSnapshot,
	})
	if err != nil || dataImpRes.Status != dto.TransferStatusSucceeded {
		t.Fatalf("ImportSQLFile data-only: res=%+v err=%v", dataImpRes, err)
	}
	var afterDataOnlyID int64
	if err := dstAdmin.QueryRow(ctx,
		`INSERT INTO "app"."parent" (code, email, amount) VALUES ('c4', 'after-data@example.com', 2.5) RETURNING id`,
	).Scan(&afterDataOnlyID); err != nil {
		t.Fatal(err)
	}
	if afterDataOnlyID != 501 {
		t.Fatalf("data-only import must leave target sequence at 500 (next=501), got %d", afterDataOnlyID)
	}
}

// -----------------------------------------------------------------------------
// Gate 3 Scenario 4: First-statement tx mode rejection, explicit tx guards
// (PG + MySQL/MariaDB paired temp-table vs plain-table DDL), partial-response TCP
// drop on PG COMMIT & setval -> outcome_unknown, and Dual Lock-Wait Cancel Verification
// (Scenario A bypass cancel -> canceled vs Scenario B bypass fail AbortInFlight -> outcome_unknown)
// on real PostgreSQL 16 and real MySQL 8.4.
// -----------------------------------------------------------------------------
func TestRealDBTransfer_Scenario4_TxGuardsPartialDropAndDualLockCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("postgres16", func(t *testing.T) {
		requireRealTransferEndpoint(t, "PostgreSQL 16", "127.0.0.1", 15432)
		st := newRealTransferStack(t)

		adminConn, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
		if err != nil {
			t.Fatalf("connect pg superuser: %v", err)
		}
		t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

		schemaName := "tr_s4_pg_" + transferSuffix()
		t.Cleanup(func() {
			st.sessMgr.CloseAll()
			cCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = adminConn.Exec(cCtx, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName))
		})

		for _, q := range []string{
			fmt.Sprintf(`CREATE SCHEMA %s AUTHORIZATION sqlm_rw`, schemaName),
			fmt.Sprintf(`CREATE TABLE %s.t (id INT PRIMARY KEY)`, schemaName),
			fmt.Sprintf(`CREATE TABLE %s.lock_tbl (id INT PRIMARY KEY, val TEXT NOT NULL)`, schemaName),
			fmt.Sprintf(`INSERT INTO %s.lock_tbl VALUES (1, 'init')`, schemaName),
			fmt.Sprintf(`CREATE TABLE %s.marker (tag TEXT NOT NULL)`, schemaName),
			fmt.Sprintf(`CREATE SEQUENCE %s.s_drop START WITH 1`, schemaName),
			fmt.Sprintf(`ALTER TABLE %s.t OWNER TO sqlm_rw`, schemaName),
			fmt.Sprintf(`ALTER TABLE %s.lock_tbl OWNER TO sqlm_rw`, schemaName),
			fmt.Sprintf(`ALTER TABLE %s.marker OWNER TO sqlm_rw`, schemaName),
			fmt.Sprintf(`ALTER SEQUENCE %s.s_drop OWNER TO sqlm_rw`, schemaName),
		} {
			if _, err := adminConn.Exec(ctx, q); err != nil {
				t.Fatalf("pg s4 setup %q: %v", q, err)
			}
		}

		pgConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "pg16-s4", Driver: dto.EnginePostgres,
			Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 15432, Username: "sqlm_rw", DefaultDatabase: "sqlm_demo", TLS: dto.TLSConfig{Mode: "disable"}},
			Password: "sqlm_rw_pw", UpdatePassword: true,
		})

		// 1. First-statement 2PC PREPARE TRANSACTION rejected at line 1.
		p2cFile := filepath.Join(st.tmpDir, "pg_2pc.sql")
		if err := os.WriteFile(p2cFile, []byte("PREPARE TRANSACTION 'tx_2pc';\nINSERT INTO t VALUES (1);\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p2cPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, FilePath: p2cFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		p2cRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "pg-2pc", ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName,
			FilePath: p2cFile, TargetSnapshot: p2cPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatal(err)
		}
		if p2cRes.Status != dto.TransferStatusFailed || len(p2cRes.Errors) == 0 || p2cRes.Errors[0].ErrorCode != dto.ErrUnsupported || p2cRes.Errors[0].Line != 1 {
			t.Fatalf("expected PREPARE TRANSACTION rejected at line 1 with ERR_UNSUPPORTED, got %+v", p2cRes)
		}

		// 2. Explicit tx error halts & rolls back under both ContinueOnError=false and true.
		txErrFile := filepath.Join(st.tmpDir, "pg_tx_err.sql")
		txErrSQL := "BEGIN;\nINSERT INTO t VALUES (1);\nINSERT INTO t VALUES ('bad_int');\nCOMMIT;\n"
		if err := os.WriteFile(txErrFile, []byte(txErrSQL), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, cont := range []bool{false, true} {
			prev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
				ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, FilePath: txErrFile,
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
				TaskID: fmt.Sprintf("pg-tx-err-%t", cont), ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName,
				FilePath: txErrFile, ContinueOnError: cont, TargetSnapshot: prev.TargetSnapshot,
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError {
				t.Fatalf("PG tx error (continue=%t) must fail & roll back, got %+v", cont, res)
			}
		}

		// 3. EOF open tx rolls back (never auto-commits).
		eofFile := filepath.Join(st.tmpDir, "pg_eof.sql")
		if err := os.WriteFile(eofFile, []byte("BEGIN;\nINSERT INTO t VALUES (9);\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		eofPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, FilePath: eofFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		eofRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "pg-eof", ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName,
			FilePath: eofFile, TargetSnapshot: eofPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatal(err)
		}
		if eofRes.Status != dto.TransferStatusFailed || !eofRes.UncommittedTxRolledBack {
			t.Fatalf("PG EOF open tx must fail & roll back, got %+v", eofRes)
		}
		var tCnt int
		if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.t`, schemaName)).Scan(&tCnt); err != nil {
			t.Fatal(err)
		}
		if tCnt != 0 {
			t.Fatalf("expected 0 rows in %s.t after rollbacks, got %d", schemaName, tCnt)
		}

		// 4. Partial-response TCP drop proxy on BOTH COMMIT and SELECT pg_catalog.setval(...).
		px := startTransferPrefixDropProxy(t, "127.0.0.1:15432", dto.EnginePostgres)
		pxConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "pg16-s4-proxy", Driver: dto.EnginePostgres,
			Params:   dto.ConnectionParams{Host: px.host, Port: px.port, Username: "sqlm_rw", DefaultDatabase: "sqlm_demo", TLS: dto.TLSConfig{Mode: "disable"}},
			Password: "sqlm_rw_pw", UpdatePassword: true,
		})

		commitDropFile := filepath.Join(st.tmpDir, "pg_commit_drop.sql")
		if err := os.WriteFile(commitDropFile, []byte("BEGIN;\nINSERT INTO t VALUES (7);\nCOMMIT;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: pxConn.ID, Database: "sqlm_demo", Schema: schemaName, FilePath: commitDropFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		px.ArmPrefix("COMMIT")
		cRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "pg-commit-drop", ConnectionID: pxConn.ID, Database: "sqlm_demo", Schema: schemaName,
			FilePath: commitDropFile, TargetSnapshot: cPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("proxy COMMIT import unexpected transport err: %v", err)
		}
		if errMsg := px.relayWriteErr.Load(); errMsg != nil {
			t.Fatalf("proxy failed to relay 1 partial byte on COMMIT: %s", *errMsg)
		}
		if !px.relayedOneByte.Load() {
			t.Fatal("proxy did not relay 1 partial byte on COMMIT")
		}
		if lc := st.lastConn(dto.EnginePostgres); lc == nil || !lc.WriteSent() || lc.WriteSentWithoutResponse() {
			t.Fatalf("expected WriteSent()==true && WriteSentWithoutResponse()==false after partial COMMIT response")
		}
		if cRes.Status != dto.TransferStatusOutcomeUnknown || !cRes.RequireInspectDDL || cRes.UnknownStmtIndex != 3 || cRes.UnknownStmtLine != 3 {
			t.Fatalf("expected COMMIT partial drop -> outcome_unknown idx=3 line=3, got %+v", cRes)
		}

		setvalDropFile := filepath.Join(st.tmpDir, "pg_setval_drop.sql")
		setvalSQL := fmt.Sprintf("SELECT pg_catalog.setval('\"%s\".\"s_drop\"', 88, true);\n", schemaName)
		if err := os.WriteFile(setvalDropFile, []byte(setvalSQL), 0o600); err != nil {
			t.Fatal(err)
		}
		svPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: pxConn.ID, Database: "sqlm_demo", Schema: schemaName, FilePath: setvalDropFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		px.ArmPrefix("SELECT PG_CATALOG.SETVAL")
		svRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "pg-setval-drop", ConnectionID: pxConn.ID, Database: "sqlm_demo", Schema: schemaName,
			FilePath: setvalDropFile, TargetSnapshot: svPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("proxy setval import unexpected transport err: %v", err)
		}
		if !px.relayedOneByte.Load() {
			t.Fatal("proxy did not relay 1 partial byte on setval")
		}
		if svRes.Status != dto.TransferStatusOutcomeUnknown || !svRes.RequireInspectDDL || svRes.UnknownStmtIndex != 1 || svRes.UnknownStmtLine != 1 {
			t.Fatalf("expected setval partial drop -> outcome_unknown idx=1 line=1, got %+v", svRes)
		}

		// 5. Dual Lock-Wait Cancel Verification on Real PG 16 (Scenario A bypass cancel vs Scenario B AbortInFlight).
		lockSQLFile := filepath.Join(st.tmpDir, "pg_lock_cancel.sql")
		lockSQL := fmt.Sprintf(
			"UPDATE \"%s\".\"lock_tbl\" SET val = 'pg_from_import' WHERE id = 1;\nINSERT INTO \"%s\".\"marker\" (tag) VALUES ('must_not_run');\n",
			schemaName, schemaName,
		)
		if err := os.WriteFile(lockSQLFile, []byte(lockSQL), 0o600); err != nil {
			t.Fatal(err)
		}

		runPGLockCancel := func(name string, failBypass bool) dto.TransferResult {
			t.Helper()
			if failBypass {
				st.transferSvc.SetBypassCancelHook(func(context.Context, driver.Conn, string, string) (bool, error) {
					return false, errors.New("simulated PG bypass CancelRequest failure")
				})
				defer st.transferSvc.SetBypassCancelHook(nil)
			} else {
				st.transferSvc.SetBypassCancelHook(nil)
			}

			lockHolder, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
			if err != nil {
				t.Fatalf("open PG lock holder: %v", err)
			}
			defer func() { _ = lockHolder.Close(context.Background()) }()

			lockTx, err := lockHolder.Begin(ctx)
			if err != nil {
				t.Fatalf("begin PG lock tx: %v", err)
			}
			defer func() { _ = lockTx.Rollback(context.Background()) }()
			if _, err := lockTx.Exec(ctx, fmt.Sprintf(`UPDATE %s.lock_tbl SET val = 'held' WHERE id = 1`, schemaName)); err != nil {
				t.Fatalf("hold PG row lock: %v", err)
			}

			prev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
				ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, FilePath: lockSQLFile,
			})
			if err != nil {
				t.Fatal(err)
			}

			type out struct {
				res dto.TransferResult
				err error
			}
			ch := make(chan out, 1)
			go func() {
				r, e := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
					TaskID: name, ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName,
					FilePath: lockSQLFile, TargetSnapshot: prev.TargetSnapshot,
				})
				ch <- out{res: r, err: e}
			}()

			// Deterministically wait until pg_stat_activity confirms the UPDATE is blocked on a row lock.
			deadline := time.Now().Add(5 * time.Second)
			observed := false
			for time.Now().Before(deadline) {
				var waiting int
				qErr := adminConn.QueryRow(ctx, `
					SELECT COUNT(*) FROM pg_stat_activity
					WHERE pid <> pg_backend_pid()
					  AND wait_event_type = 'Lock'
					  AND query LIKE '%pg_from_import%'`,
				).Scan(&waiting)
				if qErr == nil && waiting > 0 {
					observed = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !observed {
				_ = lockTx.Rollback(context.Background())
				t.Fatalf("%s: timed out waiting to observe PG row lock wait", name)
			}

			cancelStart := time.Now()
			if !st.transferSvc.CancelTransfer(ctx, name) {
				t.Fatalf("%s: CancelTransfer returned false", name)
			}

			var got out
			select {
			case got = <-ch:
			case <-time.After(5 * time.Second):
				_ = lockTx.Rollback(context.Background())
				t.Fatalf("%s: ImportSQLFile did NOT exit promptly while lock was still held", name)
			}
			if time.Since(cancelStart) > 4*time.Second {
				t.Fatalf("%s: cancel took too long: %v", name, time.Since(cancelStart))
			}
			if got.err != nil {
				t.Fatalf("%s: unexpected transport error: %v", name, got.err)
			}

			// Verify lock is STILL held while ImportSQLFile already exited, then roll back.
			_ = lockTx.Rollback(context.Background())

			var markerCnt int
			if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.marker`, schemaName)).Scan(&markerCnt); err != nil {
				t.Fatal(err)
			}
			if markerCnt != 0 {
				t.Fatalf("%s: must_not_run statement was dispatched (markerCnt=%d)", name, markerCnt)
			}
			return got.res
		}

		resA := runPGLockCancel("pg-lock-cancel-a", false)
		if resA.Status != dto.TransferStatusCanceled || resA.RequireInspectDDL {
			t.Fatalf("PG Scenario A must return Status=canceled & RequireInspectDDL=false, got %+v", resA)
		}
		resB := runPGLockCancel("pg-lock-cancel-b", true)
		if resB.Status != dto.TransferStatusOutcomeUnknown || !resB.RequireInspectDDL || resB.UnknownStmtIndex != 1 || resB.UnknownStmtLine != 1 {
			t.Fatalf("PG Scenario B must return Status=outcome_unknown idx=1 line=1, got %+v", resB)
		}
	})

	// MySQL 8.4 & MariaDB 11.4: first-stmt autocommit/XA guard, paired explicit-tx tests,
	// and MySQL 8.4 dual lock-wait cancel verification.
	myTargets := []struct {
		name           string
		engine         dto.EngineType
		port           int
		runLockCancel  bool
	}{
		{name: "MySQL84", engine: dto.EngineMySQL, port: 13306, runLockCancel: true},
		{name: "MariaDB114", engine: dto.EngineMariaDB, port: 13307, runLockCancel: false},
	}

	for _, tgt := range myTargets {
		tgt := tgt
		t.Run(tgt.name, func(t *testing.T) {
			requireRealTransferEndpoint(t, tgt.name, "127.0.0.1", tgt.port)
			st := newRealTransferStack(t)

			adminDSN := fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/", tgt.port)
			adminDB, err := sql.Open("mysql", adminDSN)
			if err != nil {
				t.Fatalf("open %s root: %v", tgt.name, err)
			}
			t.Cleanup(func() { _ = adminDB.Close() })

			dbName := "tr_s4_" + strings.ToLower(tgt.name) + "_" + transferSuffix()
			if _, err := adminDB.Exec("CREATE DATABASE `" + dbName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
				t.Fatalf("create %s db: %v", tgt.name, err)
			}
			t.Cleanup(func() {
				st.sessMgr.CloseAll()
				_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
			})
			if _, err := adminDB.Exec("GRANT ALL PRIVILEGES ON `" + dbName + "`.* TO 'sqlm_rw'@'%'"); err != nil {
				t.Fatalf("grant %s db: %v", tgt.name, err)
			}

			for _, q := range []string{
				"CREATE TABLE `" + dbName + "`.`t` (id INT PRIMARY KEY, note VARCHAR(64) NOT NULL) ENGINE=InnoDB",
				"CREATE TABLE `" + dbName + "`.`lock_tbl` (id INT PRIMARY KEY, val VARCHAR(64) NOT NULL) ENGINE=InnoDB",
				"INSERT INTO `" + dbName + "`.`lock_tbl` VALUES (1, 'init')",
				"CREATE TABLE `" + dbName + "`.`marker` (tag VARCHAR(64) NOT NULL) ENGINE=InnoDB",
			} {
				if _, err := adminDB.Exec(q); err != nil {
					t.Fatalf("%s setup %q: %v", tgt.name, q, err)
				}
			}

			myConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name: "s4-" + tgt.name, Driver: tgt.engine,
				Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: tgt.port, Username: "sqlm_rw", DefaultDatabase: dbName, TLS: dto.TLSConfig{Mode: "disable"}},
				Password: "sqlm_rw_pw", UpdatePassword: true,
			})

			// 1. First-statement SET autocommit = 0 and XA START rejected at line 1 before sending!
			for name, script := range map[string]string{
				"autocommit": "SET autocommit = 0;\nINSERT INTO t VALUES (1, 'nope');\n",
				"xa":         "XA START 'x1';\nINSERT INTO t VALUES (1, 'nope');\n",
			} {
				f := filepath.Join(st.tmpDir, tgt.name+"_"+name+".sql")
				if err := os.WriteFile(f, []byte(script), 0o600); err != nil {
					t.Fatal(err)
				}
				prev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
					ConnectionID: myConn.ID, Database: dbName, FilePath: f,
				})
				if err != nil {
					t.Fatal(err)
				}
				res, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
					TaskID: tgt.name + "-" + name, ConnectionID: myConn.ID, Database: dbName,
					FilePath: f, TargetSnapshot: prev.TargetSnapshot,
				})
				if err != nil {
					t.Fatal(err)
				}
				if res.Status != dto.TransferStatusFailed || len(res.Errors) == 0 || res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 1 {
					t.Fatalf("%s %s must fail at line 1 with ERR_UNSUPPORTED, got %+v", tgt.name, name, res)
				}
			}

			// 2. Paired explicit-tx test (1): CREATE TEMPORARY TABLE allowed, keeps tx -> subsequent error rolls back!
			tempScript := strings.Join([]string{
				"BEGIN;",
				"INSERT INTO t VALUES (1, 'in_tx');",
				"CREATE TEMPORARY TABLE tmp_x (v INT);",
				"INSERT INTO t VALUES (1, 'dup_pk_err');",
				"COMMIT;",
			}, "\n") + "\n"
			tempFile := filepath.Join(st.tmpDir, tgt.name+"_temp_ddl.sql")
			if err := os.WriteFile(tempFile, []byte(tempScript), 0o600); err != nil {
				t.Fatal(err)
			}
			tempPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
				ConnectionID: myConn.ID, Database: dbName, FilePath: tempFile,
			})
			if err != nil {
				t.Fatal(err)
			}
			tempRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
				TaskID: tgt.name + "-temp-ddl", ConnectionID: myConn.ID, Database: dbName,
				FilePath: tempFile, ContinueOnError: true, TargetSnapshot: tempPrev.TargetSnapshot,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tempRes.Status != dto.TransferStatusFailed || !tempRes.TxRolledBackOnError || tempRes.ExecutedSucceededStmts != 3 {
				t.Fatalf("%s paired test (1) expected failed + TxRolledBackOnError=true + 3 succeeded stmts (BEGIN, INSERT, CREATE TEMP), got %+v", tgt.name, tempRes)
			}

			// 3. Paired explicit-tx test (2): plain CREATE TABLE rejected BEFORE sending, rolls back INSERT, plain_ddl absent!
			plainScript := strings.Join([]string{
				"BEGIN;",
				"INSERT INTO t VALUES (1, 'in_tx');",
				"CREATE TABLE plain_ddl (v INT);",
				"INSERT INTO t VALUES (2, 'after');",
				"COMMIT;",
			}, "\n") + "\n"
			plainFile := filepath.Join(st.tmpDir, tgt.name+"_plain_ddl.sql")
			if err := os.WriteFile(plainFile, []byte(plainScript), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, cont := range []bool{false, true} {
				plainPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
					ConnectionID: myConn.ID, Database: dbName, FilePath: plainFile,
				})
				if err != nil {
					t.Fatal(err)
				}
				plainRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
					TaskID: fmt.Sprintf("%s-plain-ddl-%t", tgt.name, cont), ConnectionID: myConn.ID, Database: dbName,
					FilePath: plainFile, ContinueOnError: cont, TargetSnapshot: plainPrev.TargetSnapshot,
				})
				if err != nil {
					t.Fatal(err)
				}
				if plainRes.Status != dto.TransferStatusFailed || !plainRes.TxRolledBackOnError ||
					len(plainRes.Errors) == 0 || plainRes.Errors[0].ErrorCode != dto.ErrUnsupported || plainRes.Errors[0].Line != 3 {
					t.Fatalf("%s paired test (2) (continue=%t) expected ERR_UNSUPPORTED at line 3 + rollback, got %+v", tgt.name, cont, plainRes)
				}
			}

			var rowCnt, plainTblCnt int
			if err := adminDB.QueryRow("SELECT COUNT(*) FROM `" + dbName + "`.`t`").Scan(&rowCnt); err != nil {
				t.Fatal(err)
			}
			if err := adminDB.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'plain_ddl'`, dbName).Scan(&plainTblCnt); err != nil {
				t.Fatal(err)
			}
			if rowCnt != 0 || plainTblCnt != 0 {
				t.Fatalf("%s expected t=0 rows and plain_ddl absent, got rows=%d plain_ddl=%d", tgt.name, rowCnt, plainTblCnt)
			}

			// 4. Dual Lock-Wait Cancel Verification on Real MySQL 8.4 (Scenario A KILL QUERY vs Scenario B AbortInFlight).
			if tgt.runLockCancel {
				lockFile := filepath.Join(st.tmpDir, "mysql_lock_cancel.sql")
				lockScript := "UPDATE `lock_tbl` SET `val` = 'my_from_import' WHERE `id` = 1;\nINSERT INTO `marker` (`tag`) VALUES ('must_not_run');\n"
				if err := os.WriteFile(lockFile, []byte(lockScript), 0o600); err != nil {
					t.Fatal(err)
				}

				runMySQLLockCancel := func(name string, failBypass bool) dto.TransferResult {
					t.Helper()
					if failBypass {
						st.transferSvc.SetBypassCancelHook(func(context.Context, driver.Conn, string, string) (bool, error) {
							return false, errors.New("simulated MySQL bypass KILL QUERY failure")
						})
						defer st.transferSvc.SetBypassCancelHook(nil)
					} else {
						st.transferSvc.SetBypassCancelHook(nil)
					}

					lockDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/%s", tgt.port, dbName))
					if err != nil {
						t.Fatalf("open MySQL lock holder: %v", err)
					}
					defer func() { _ = lockDB.Close() }()

					lockTx, err := lockDB.BeginTx(ctx, nil)
					if err != nil {
						t.Fatalf("begin MySQL lock tx: %v", err)
					}
					defer func() { _ = lockTx.Rollback() }()
					if _, err := lockTx.ExecContext(ctx, "UPDATE `lock_tbl` SET `val` = 'held' WHERE `id` = 1"); err != nil {
						t.Fatalf("hold MySQL row lock: %v", err)
					}

					prev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
						ConnectionID: myConn.ID, Database: dbName, FilePath: lockFile,
					})
					if err != nil {
						t.Fatal(err)
					}

					type out struct {
						res dto.TransferResult
						err error
					}
					ch := make(chan out, 1)
					go func() {
						r, e := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
							TaskID: name, ConnectionID: myConn.ID, Database: dbName,
							FilePath: lockFile, TargetSnapshot: prev.TargetSnapshot,
						})
						ch <- out{res: r, err: e}
					}()

					deadline := time.Now().Add(5 * time.Second)
					observed := false
					for time.Now().Before(deadline) {
						var procCnt, waitCnt int
						e1 := adminDB.QueryRowContext(ctx, `
							SELECT COUNT(*) FROM information_schema.PROCESSLIST
							WHERE ID <> CONNECTION_ID()
							  AND INFO LIKE '%my_from_import%'`,
						).Scan(&procCnt)
						e2 := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM performance_schema.data_lock_waits`).Scan(&waitCnt)
						if e1 == nil && procCnt > 0 && (e2 != nil || waitCnt > 0) {
							observed = true
							break
						}
						time.Sleep(20 * time.Millisecond)
					}
					if !observed {
						_ = lockTx.Rollback()
						t.Fatalf("%s: timed out waiting to observe MySQL InnoDB row lock wait", name)
					}

					cancelStart := time.Now()
					if !st.transferSvc.CancelTransfer(ctx, name) {
						t.Fatalf("%s: CancelTransfer returned false", name)
					}

					var got out
					select {
					case got = <-ch:
					case <-time.After(5 * time.Second):
						_ = lockTx.Rollback()
						t.Fatalf("%s: ImportSQLFile did NOT exit promptly while InnoDB row lock was still held", name)
					}
					if time.Since(cancelStart) > 4*time.Second {
						t.Fatalf("%s: cancel took too long: %v", name, time.Since(cancelStart))
					}
					if got.err != nil {
						t.Fatalf("%s: unexpected transport err: %v", name, got.err)
					}

					_ = lockTx.Rollback()

					var markerCnt int
					if err := adminDB.QueryRow("SELECT COUNT(*) FROM `" + dbName + "`.`marker`").Scan(&markerCnt); err != nil {
						t.Fatal(err)
					}
					if markerCnt != 0 {
						t.Fatalf("%s: must_not_run statement was dispatched (markerCnt=%d)", name, markerCnt)
					}
					return got.res
				}

				resA := runMySQLLockCancel("mysql-lock-cancel-a", false)
				if resA.Status != dto.TransferStatusCanceled || resA.RequireInspectDDL {
					t.Fatalf("MySQL Scenario A must return Status=canceled & RequireInspectDDL=false, got %+v", resA)
				}
				resB := runMySQLLockCancel("mysql-lock-cancel-b", true)
				if resB.Status != dto.TransferStatusOutcomeUnknown || !resB.RequireInspectDDL || resB.UnknownStmtIndex != 1 || resB.UnknownStmtLine != 1 {
					t.Fatalf("MySQL Scenario B must return Status=outcome_unknown idx=1 line=1, got %+v", resB)
				}
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Gate 3 Scenario 5: MySQL 8.4 READ COMMITTED default -> explicit REPEATABLE READ
// consistent snapshot across multiple InnoDB tables, AND MySQL 8.4 + MariaDB 11.4
// NO_BACKSLASH_ESCAPES dual-mode string fidelity (`a\b\n'c\\d`), special values,
// unqualified trigger round-trip, MyISAM SnapshotWarnings, and cyclic FK rejection.
// -----------------------------------------------------------------------------
func TestRealDBTransfer_Scenario5_MySQLMariaDBSnapshotAndBackslashFidelity(t *testing.T) {
	ctx := context.Background()

	t.Run("mysql84_read_committed_default_repeatable_read_snapshot", func(t *testing.T) {
		requireRealTransferEndpoint(t, "MySQL 8.4", "127.0.0.1", 13306)
		st := newRealTransferStack(t)

		adminDB, err := sql.Open("mysql", "root:sqlm_root_pw@tcp(127.0.0.1:13306)/")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminDB.Close() })

		var origIso string
		if err := adminDB.QueryRow(`SELECT @@GLOBAL.transaction_isolation`).Scan(&origIso); err != nil {
			t.Fatalf("read global transaction_isolation: %v", err)
		}
		if _, err := adminDB.Exec(`SET GLOBAL transaction_isolation = 'READ-COMMITTED'`); err != nil {
			t.Fatalf("set global READ-COMMITTED: %v", err)
		}
		t.Cleanup(func() {
			_, _ = adminDB.Exec(`SET GLOBAL transaction_isolation = ?`, origIso)
		})

		dbName := "tr_s5_snap_" + transferSuffix()
		if _, err := adminDB.Exec("CREATE DATABASE `" + dbName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			st.sessMgr.CloseAll()
			_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
		})
		if _, err := adminDB.Exec("GRANT ALL PRIVILEGES ON `" + dbName + "`.* TO 'sqlm_rw'@'%'"); err != nil {
			t.Fatal(err)
		}

		for _, q := range []string{
			"CREATE TABLE `" + dbName + "`.`snap_a` (id INT PRIMARY KEY, val VARCHAR(64) NOT NULL) ENGINE=InnoDB",
			"CREATE TABLE `" + dbName + "`.`snap_b` (id INT PRIMARY KEY, val VARCHAR(64) NOT NULL) ENGINE=InnoDB",
			"INSERT INTO `" + dbName + "`.`snap_a` VALUES (1, 'before_snapshot')",
			"INSERT INTO `" + dbName + "`.`snap_b` VALUES (1, 'before_snapshot')",
		} {
			if _, err := adminDB.Exec(q); err != nil {
				t.Fatalf("setup %q: %v", q, err)
			}
		}

		myConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "mysql-s5-snap", Driver: dto.EngineMySQL,
			Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 13306, Username: "sqlm_rw", DefaultDatabase: dbName, TLS: dto.TLSConfig{Mode: "disable"}},
			Password: "sqlm_rw_pw", UpdatePassword: true,
		})
		prev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: myConn.ID, Database: dbName, Tables: []string{"snap_a", "snap_b"}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || !prev.CanExport {
			t.Fatalf("PreviewExportSQL snap: prev=%+v err=%v", prev, err)
		}

		// Deterministically mutate snap_b AFTER snapshot opens & snap_a streams, right before snap_b streams.
		var mutateOnce sync.Once
		var mutateErr atomic.Pointer[string]
		var mutated atomic.Bool
		st.transferSvc.SetOnProgress(func(ev dto.TransferProgressEvent) {
			if ev.CurrentObject == "snap_b" && ev.CompletedTables >= 1 {
				mutateOnce.Do(func() {
					if _, uErr := adminDB.Exec("UPDATE `" + dbName + "`.`snap_b` SET val = 'mutated_after_snapshot' WHERE id = 1"); uErr != nil {
						msg := uErr.Error()
						mutateErr.Store(&msg)
						return
					}
					mutated.Store(true)
				})
			}
		})
		defer st.transferSvc.SetOnProgress(nil)

		snapFile := filepath.Join(st.tmpDir, "mysql_snap.sql")
		res, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "mysql-s5-snap-exp", ConnectionID: myConn.ID, Database: dbName,
			Tables: []string{"snap_a", "snap_b"}, FilePath: snapFile,
			IncludeDDL: true, IncludeData: true, TargetSnapshot: prev.TargetSnapshot,
		})
		if err != nil || res.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ExportTablesSQL snap: res=%+v err=%v", res, err)
		}
		if errMsg := mutateErr.Load(); errMsg != nil {
			t.Fatalf("concurrent snap_b update failed: %s", *errMsg)
		}
		if !mutated.Load() {
			t.Fatal("expected concurrent snap_b mutation hook to run between snap_a and snap_b")
		}
		exportedBytes, err := os.ReadFile(snapFile)
		if err != nil {
			t.Fatal(err)
		}
		exportedSQL := string(exportedBytes)
		if strings.Contains(exportedSQL, "mutated_after_snapshot") {
			t.Fatalf("consistent snapshot violated under global READ-COMMITTED: snap_b leaked concurrent update!\n%s", exportedSQL)
		}
		if strings.Count(exportedSQL, "before_snapshot") != 2 {
			t.Fatalf("expected both snap_a and snap_b to capture 'before_snapshot', got:\n%s", exportedSQL)
		}
	})

	engines := []struct {
		name   string
		engine dto.EngineType
		port   int
	}{
		{name: "MySQL84", engine: dto.EngineMySQL, port: 13306},
		{name: "MariaDB114", engine: dto.EngineMariaDB, port: 13307},
	}

	for _, eng := range engines {
		eng := eng
		t.Run(eng.name+"_backslash_dual_mode_fidelity_myisam_and_cycles", func(t *testing.T) {
			requireRealTransferEndpoint(t, eng.name, "127.0.0.1", eng.port)
			st := newRealTransferStack(t)

			adminDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/", eng.port))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = adminDB.Close() })

			suf := transferSuffix()
			srcDBName := "tr_s5_src_" + strings.ToLower(eng.name) + "_" + suf
			dstDefName := "tr_s5_def_" + strings.ToLower(eng.name) + "_" + suf
			dstNbeName := "tr_s5_nbe_" + strings.ToLower(eng.name) + "_" + suf

			for _, name := range []string{srcDBName, dstDefName, dstNbeName} {
				dbToDrop := name
				if _, err := adminDB.Exec("CREATE DATABASE `" + dbToDrop + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
					t.Fatalf("create %s: %v", dbToDrop, err)
				}
				t.Cleanup(func() {
					st.sessMgr.CloseAll()
					_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbToDrop + "`")
				})
				if _, err := adminDB.Exec("GRANT ALL PRIVILEGES ON `" + dbToDrop + "`.* TO 'sqlm_rw'@'%'"); err != nil {
					t.Fatalf("grant %s: %v", dbToDrop, err)
				}
			}

			// Exact target string with single backslash, newline, single quote, double backslash.
			trickyText := "a\\b\n'c\\\\d"
			longText := strings.Repeat("MySQL文本\\path\r\n'q'\t", 3000) // > 64 KiB
			rawBin := bytes.Repeat([]byte{0x89, 0x50, 0x4E, 0x47, 0x00, 0xDE, 0xAD, 0xBE, 0xEF}, 256)
			jsonPayload := `{"path":"C:\\temp\\a","line":"x\ny"}`

			for _, q := range []string{
				"CREATE TABLE `" + srcDBName + "`.`fidelity` (" +
					"id BIGINT UNSIGNED NOT NULL PRIMARY KEY, " +
					"signed_min BIGINT NOT NULL, " +
					"amount DECIMAL(38, 10) NOT NULL, " +
					"tricky TEXT NULL, " +
					"long_txt LONGTEXT NULL, " +
					"meta JSON NULL, " +
					"raw_bin LONGBLOB NULL, " +
					"doubled BIGINT GENERATED ALWAYS AS (signed_min + 1) STORED" +
					") ENGINE=InnoDB",
				"CREATE TABLE `" + srcDBName + "`.`orders` (id INT NOT NULL AUTO_INCREMENT PRIMARY KEY, item VARCHAR(64) NOT NULL) ENGINE=InnoDB",
				"CREATE TABLE `" + srcDBName + "`.`order_audit` (id INT NOT NULL AUTO_INCREMENT PRIMARY KEY, order_id INT NOT NULL) ENGINE=InnoDB",
				"CREATE TRIGGER `" + srcDBName + "`.`trg_my_audit` AFTER INSERT ON `" + srcDBName + "`.`orders` FOR EACH ROW INSERT INTO `order_audit` (order_id) VALUES (NEW.id)",
				"CREATE TABLE `" + srcDBName + "`.`myisam_log` (id INT PRIMARY KEY, body VARCHAR(64)) ENGINE=MyISAM",
				"CREATE TABLE `" + srcDBName + "`.`cyc_a` (id INT PRIMARY KEY, b_id INT) ENGINE=InnoDB",
				"CREATE TABLE `" + srcDBName + "`.`cyc_b` (id INT PRIMARY KEY, a_id INT, CONSTRAINT fk_ba FOREIGN KEY (a_id) REFERENCES `" + srcDBName + "`.`cyc_a`(id)) ENGINE=InnoDB",
				"ALTER TABLE `" + srcDBName + "`.`cyc_a` ADD CONSTRAINT fk_ab FOREIGN KEY (b_id) REFERENCES `" + srcDBName + "`.`cyc_b`(id)",
			} {
				if _, err := adminDB.Exec(q); err != nil {
					t.Fatalf("%s setup %q: %v", eng.name, q, err)
				}
			}

			if _, err := adminDB.Exec(
				"INSERT INTO `"+srcDBName+"`.`fidelity` (id, signed_min, amount, tricky, long_txt, meta, raw_bin) VALUES (?, ?, ?, ?, ?, ?, ?)",
				uint64(18446744073709551615), int64(-9223372036854775807), "1234567890123456789012345678.1234567890",
				trickyText, longText, jsonPayload, rawBin,
			); err != nil {
				t.Fatalf("insert fidelity row 1: %v", err)
			}
			if _, err := adminDB.Exec(
				"INSERT INTO `"+srcDBName+"`.`fidelity` (id, signed_min, amount, tricky, long_txt, meta, raw_bin) VALUES (?, ?, ?, ?, ?, ?, ?)",
				uint64(2), int64(42), "-0.0000000001", "", nil, nil, []byte{},
			); err != nil {
				t.Fatalf("insert fidelity row 2: %v", err)
			}
			if _, err := adminDB.Exec("INSERT INTO `" + srcDBName + "`.`orders` (item) VALUES ('o1'), ('o2')"); err != nil {
				t.Fatalf("insert orders: %v", err)
			}

			srcConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name: "s5-src-" + eng.name, Driver: eng.engine,
				Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: eng.port, Username: "sqlm_rw", DefaultDatabase: srcDBName, TLS: dto.TLSConfig{Mode: "disable"}},
				Password: "sqlm_rw_pw", UpdatePassword: true,
			})
			dstDefConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name: "s5-dst-def-" + eng.name, Driver: eng.engine,
				Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: eng.port, Username: "sqlm_rw", DefaultDatabase: dstDefName, TLS: dto.TLSConfig{Mode: "disable"}},
				Password: "sqlm_rw_pw", UpdatePassword: true,
			})
			dstNbeConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name: "s5-dst-nbe-" + eng.name, Driver: eng.engine,
				Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: eng.port, Username: "sqlm_rw", DefaultDatabase: dstNbeName, TLS: dto.TLSConfig{Mode: "disable"}},
				Password: "sqlm_rw_pw", UpdatePassword: true,
			})

			// 1. MyISAM non-transactional table emits SnapshotWarnings.
			myisamPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
				ConnectionID: srcConn.ID, Database: srcDBName, Tables: []string{"myisam_log"}, IncludeDDL: true, IncludeData: true,
			})
			if err != nil || !myisamPrev.CanExport || len(myisamPrev.SnapshotWarnings) == 0 {
				t.Fatalf("%s expected MyISAM SnapshotWarnings, got prev=%+v err=%v", eng.name, myisamPrev, err)
			}

			// 2. Cyclic FK rejected before creating file.
			cycPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
				ConnectionID: srcConn.ID, Database: srcDBName, Tables: []string{"cyc_a", "cyc_b"}, IncludeDDL: true, IncludeData: true,
			})
			if err != nil || cycPrev.CanExport || len(cycPrev.UnsupportedObjects) == 0 {
				t.Fatalf("%s expected cyclic FK rejected, got prev=%+v err=%v", eng.name, cycPrev, err)
			}

			// 3. Export fidelity + orders + order_audit from srcDBName.
			expPrev, err := st.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
				ConnectionID: srcConn.ID, Database: srcDBName, Tables: []string{"fidelity", "orders", "order_audit"}, IncludeDDL: true, IncludeData: true,
			})
			if err != nil || !expPrev.CanExport {
				t.Fatalf("%s PreviewExportSQL: prev=%+v err=%v", eng.name, expPrev, err)
			}
			expFile := filepath.Join(st.tmpDir, eng.name+"_fidelity.sql")
			expRes, err := st.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
				TaskID: eng.name + "-s5-exp", ConnectionID: srcConn.ID, Database: srcDBName,
				Tables: []string{"fidelity", "orders", "order_audit"}, FilePath: expFile,
				IncludeDDL: true, IncludeData: true, TargetSnapshot: expPrev.TargetSnapshot,
			})
			if err != nil || expRes.Status != dto.TransferStatusSucceeded {
				t.Fatalf("%s ExportTablesSQL: res=%+v err=%v", eng.name, expRes, err)
			}

			rawExport, err := os.ReadFile(expFile)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(rawExport), "CONVERT(X'") {
				t.Fatalf("%s export must use NO_BACKSLASH_ESCAPES-independent CONVERT(X'...' USING utf8mb4)", eng.name)
			}

			// Prepare a second copy prefixed with SET SESSION sql_mode = CONCAT(@@sql_mode, ',NO_BACKSLASH_ESCAPES');
			nbeFile := filepath.Join(st.tmpDir, eng.name+"_fidelity_nbe.sql")
			nbePrefix := "SET SESSION sql_mode = CONCAT(@@sql_mode, ',NO_BACKSLASH_ESCAPES');\n"
			if err := os.WriteFile(nbeFile, append([]byte(nbePrefix), rawExport...), 0o600); err != nil {
				t.Fatal(err)
			}

			// 4. Import under BOTH default sql_mode AND NO_BACKSLASH_ESCAPES and verify byte-for-byte identity!
			modes := []struct {
				label  string
				connID string
				dbName string
				file   string
			}{
				{label: "default_sql_mode", connID: dstDefConn.ID, dbName: dstDefName, file: expFile},
				{label: "NO_BACKSLASH_ESCAPES", connID: dstNbeConn.ID, dbName: dstNbeName, file: nbeFile},
			}
			for _, m := range modes {
				impPrev, err := st.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
					ConnectionID: m.connID, Database: m.dbName, FilePath: m.file,
				})
				if err != nil {
					t.Fatalf("%s (%s) PreviewImportSQL: %v", eng.name, m.label, err)
				}
				impRes, err := st.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
					TaskID: eng.name + "-imp-" + m.label, ConnectionID: m.connID, Database: m.dbName,
					FilePath: m.file, TargetSnapshot: impPrev.TargetSnapshot,
				})
				if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.FailedStmts != 0 {
					t.Fatalf("%s (%s) ImportSQLFile failed: res=%+v err=%v", eng.name, m.label, impRes, err)
				}

				var (
					gotID       uint64
					gotSigned   int64
					gotAmt      string
					gotTricky   sql.NullString
					gotLong     sql.NullString
					gotMeta     sql.NullString
					gotBin      []byte
					gotDoubled  int64
				)
				if err := adminDB.QueryRow(
					"SELECT id, signed_min, CAST(amount AS CHAR), tricky, long_txt, CAST(meta AS CHAR), raw_bin, doubled FROM `"+m.dbName+"`.`fidelity` WHERE id = 18446744073709551615",
				).Scan(&gotID, &gotSigned, &gotAmt, &gotTricky, &gotLong, &gotMeta, &gotBin, &gotDoubled); err != nil {
					t.Fatalf("%s (%s) read fidelity row 1: %v", eng.name, m.label, err)
				}
				if gotID != 18446744073709551615 || gotSigned != -9223372036854775807 || gotAmt != "1234567890123456789012345678.1234567890" ||
					!gotTricky.Valid || gotTricky.String != trickyText ||
					!gotLong.Valid || gotLong.String != longText ||
					!gotMeta.Valid ||
					!bytes.Equal(gotBin, rawBin) ||
					gotDoubled != -9223372036854775806 {
					t.Fatalf("%s (%s) fidelity mismatch:\n  tricky=%q want=%q\n  longEq=%v metaValid=%v binEq=%v amt=%s doubled=%d",
						eng.name, m.label, gotTricky.String, trickyText, gotLong.String == longText, gotMeta.Valid, bytes.Equal(gotBin, rawBin), gotAmt, gotDoubled)
				}
				var gotJSON, wantJSON map[string]any
				if err := json.Unmarshal([]byte(gotMeta.String), &gotJSON); err != nil {
					t.Fatalf("%s (%s) unmarshal restored JSON %q: %v", eng.name, m.label, gotMeta.String, err)
				}
				if err := json.Unmarshal([]byte(jsonPayload), &wantJSON); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotJSON, wantJSON) {
					t.Fatalf("%s (%s) JSON payload mismatch: got=%v want=%v (raw=%q)", eng.name, m.label, gotJSON, wantJSON, gotMeta.String)
				}

				var r2Tricky, r2Long sql.NullString
				var r2Bin []byte
				if err := adminDB.QueryRow(
					"SELECT tricky, long_txt, raw_bin FROM `"+m.dbName+"`.`fidelity` WHERE id = 2",
				).Scan(&r2Tricky, &r2Long, &r2Bin); err != nil {
					t.Fatalf("%s (%s) read fidelity row 2: %v", eng.name, m.label, err)
				}
				if !r2Tricky.Valid || r2Tricky.String != "" || r2Long.Valid || r2Bin == nil || len(r2Bin) != 0 {
					t.Fatalf("%s (%s) row 2 empty-string/NULL/0-byte-BLOB mismatch: tricky=%+v long=%+v binNil=%v binLen=%d",
						eng.name, m.label, r2Tricky, r2Long, r2Bin == nil, len(r2Bin))
				}

				// Verify MySQL/MariaDB trigger restored post-data without doubling audit rows, and fires on new insert!
				var orderCnt, auditCnt int
				if err := adminDB.QueryRow("SELECT COUNT(*) FROM `" + m.dbName + "`.`orders`").Scan(&orderCnt); err != nil {
					t.Fatal(err)
				}
				if err := adminDB.QueryRow("SELECT COUNT(*) FROM `" + m.dbName + "`.`order_audit`").Scan(&auditCnt); err != nil {
					t.Fatal(err)
				}
				if orderCnt != 2 || auditCnt != 2 {
					t.Fatalf("%s (%s) expected orders=2 and order_audit=2 (no doubling!), got orders=%d audit=%d", eng.name, m.label, orderCnt, auditCnt)
				}
				if _, err := adminDB.Exec("INSERT INTO `" + m.dbName + "`.`orders` (item) VALUES ('o3')"); err != nil {
					t.Fatal(err)
				}
				if err := adminDB.QueryRow("SELECT COUNT(*) FROM `" + m.dbName + "`.`order_audit`").Scan(&auditCnt); err != nil {
					t.Fatal(err)
				}
				if auditCnt != 3 {
					t.Fatalf("%s (%s) expected restored trigger to fire making order_audit=3, got %d", eng.name, m.label, auditCnt)
				}
			}
		})
	}
}
