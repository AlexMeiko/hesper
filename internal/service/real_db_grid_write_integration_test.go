package service_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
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

	"hesper/internal/changeset"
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

type realGridStack struct {
	connSvc   *service.ConnectionService
	schemaSvc *service.SchemaService
	querySvc  *service.QueryService
	changeSvc *service.ChangeService
	sessMgr   *session.Manager
	tunnelMgr *tunnel.Manager
	planStore *changeset.PlanStore
	repo      *repository.LocalDB
}

func newRealGridStack(t *testing.T) *realGridStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	reg.Register(mysqldrv.NewOpener(dto.EngineMySQL))
	reg.Register(mysqldrv.NewOpener(dto.EngineMariaDB))
	reg.Register(pgdrv.NewOpener())
	reg.Register(sqlitedrv.NewOpener())

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(func() { resMgr.CloseAll() })

	connSvc := service.NewConnectionService(localDB, secret.NewStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	planStore := changeset.NewPlanStore(changeset.PlanStoreOptions{})
	changeSvc := service.NewChangeService(sessMgr, localDB, planStore)
	changeSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	querySvc := service.NewQueryService(sessMgr, resMgr, localDB)
	querySvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realGridStack{
		connSvc:   connSvc,
		schemaSvc: service.NewSchemaService(sessMgr),
		querySvc:  querySvc,
		changeSvc: changeSvc,
		sessMgr:   sessMgr,
		tunnelMgr: tunnelMgr,
		planStore: planStore,
		repo:      localDB,
	}
}

type proxyAction int

const (
	proxyActionNone proxyAction = iota
	proxyActionDropCommit
	proxyActionStallCommit
	proxyActionStallRollback
)

// commitDropProxy forwards TCP traffic to a real database and, when armed, parses complete plaintext
// MySQL/MariaDB or PostgreSQL protocol frames to intercept:
//   - COMMIT drop: enters drop mode BEFORE forwarding COMMIT, lets server->client emit 1 partial byte, then closes sockets.
//   - COMMIT stall: enters blackhole mode BEFORE forwarding COMMIT, invokes onTrigger, and stalls replies.
//   - ROLLBACK stall: enters blackhole mode BEFORE forwarding ROLLBACK and stalls replies.
type commitDropProxy struct {
	host                string
	port                int
	backend             string
	engine              dto.EngineType
	ln                  net.Listener
	mu                  sync.Mutex
	closed              bool
	action              proxyAction
	onTrigger           func()
	activeConn          []net.Conn
	wg                  sync.WaitGroup
	stallTimedOut       atomic.Bool
	rollbackIntercepted atomic.Bool
	requireRealReply    atomic.Bool
	missingBackendReply atomic.Bool
}

func startCommitDropProxy(t *testing.T, backendAddr string, engine dto.EngineType) *commitDropProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(pStr)
	px := &commitDropProxy{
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
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			px.wg.Add(1)
			go func(c net.Conn) {
				defer px.wg.Done()
				px.handleConn(c)
			}(clientConn)
		}
	}()
	return px
}

func (p *commitDropProxy) ArmNextCommit() {
	p.ArmNextCommitWith(nil)
}

func (p *commitDropProxy) ArmNextCommitWith(fn func()) {
	p.missingBackendReply.Store(false)
	p.mu.Lock()
	p.action = proxyActionDropCommit
	p.onTrigger = fn
	p.mu.Unlock()
}

func (p *commitDropProxy) ArmNextCommitStall(fn func()) {
	p.stallTimedOut.Store(false)
	p.mu.Lock()
	p.action = proxyActionStallCommit
	p.onTrigger = fn
	p.mu.Unlock()
}

func (p *commitDropProxy) ArmNextRollbackStall() {
	p.stallTimedOut.Store(false)
	p.rollbackIntercepted.Store(false)
	p.mu.Lock()
	p.action = proxyActionStallRollback
	p.onTrigger = nil
	p.mu.Unlock()
}

func (p *commitDropProxy) isArmed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.action != proxyActionNone
}

func (p *commitDropProxy) StallTimedOut() bool {
	return p.stallTimedOut.Load()
}

func (p *commitDropProxy) RollbackIntercepted() bool {
	return p.rollbackIntercepted.Load()
}

func (p *commitDropProxy) SetRequireRealReply(v bool) {
	p.requireRealReply.Store(v)
}

func (p *commitDropProxy) MissingBackendReply() bool {
	return p.missingBackendReply.Load()
}

func (p *commitDropProxy) consumeActionForFrame(frame []byte) (proxyAction, func()) {
	cmd := extractWireSQLCommand(p.engine, frame)
	if cmd == "" {
		return proxyActionNone, nil
	}
	isCommit := strings.EqualFold(cmd, "COMMIT") || strings.EqualFold(cmd, "COMMIT;")
	isRollback := strings.EqualFold(cmd, "ROLLBACK") || strings.EqualFold(cmd, "ROLLBACK;")
	if !isCommit && !isRollback {
		return proxyActionNone, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.action {
	case proxyActionDropCommit, proxyActionStallCommit:
		if !isCommit {
			return proxyActionNone, nil
		}
		act := p.action
		cb := p.onTrigger
		p.action = proxyActionNone
		p.onTrigger = nil
		return act, cb
	case proxyActionStallRollback:
		if !isRollback {
			return proxyActionNone, nil
		}
		p.action = proxyActionNone
		p.onTrigger = nil
		p.rollbackIntercepted.Store(true)
		return proxyActionStallRollback, nil
	default:
		return proxyActionNone, nil
	}
}

func (p *commitDropProxy) Close() {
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

func (p *commitDropProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = c.Close()
		return false
	}
	p.activeConn = append(p.activeConn, c)
	return true
}

// nextPlaintextFrame extracts one complete MySQL/MariaDB or PostgreSQL plaintext client message
// from pending so arbitrary TCP read boundaries never split COMMIT or ROLLBACK across reads.
func nextPlaintextFrame(engine dto.EngineType, pending []byte) (frame []byte, rest []byte, ok bool) {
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
		// PostgreSQL StartupMessage / SSLRequest have no 1-byte type tag (4-byte BE length < 16MB -> pending[0] == 0).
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

func extractWireSQLCommand(engine dto.EngineType, frame []byte) string {
	switch engine {
	case dto.EngineMySQL, dto.EngineMariaDB:
		// MySQL COM_QUERY: [3-byte len][1-byte seq][0x03][sql text...]
		if len(frame) >= 5 && frame[4] == 0x03 {
			return strings.TrimSpace(string(frame[5:]))
		}
		return ""
	case dto.EnginePostgres:
		if len(frame) < 6 {
			return ""
		}
		switch frame[0] {
		case 'Q': // Simple Query: 'Q' + len + query + '\x00'
			return strings.TrimSpace(strings.TrimRight(string(frame[5:]), "\x00"))
		case 'P': // Parse: 'P' + len + stmt\0 + query\0 + ...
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

func (p *commitDropProxy) handleConn(clientConn net.Conn) {
	if !p.track(clientConn) {
		return
	}
	serverConn, err := net.DialTimeout("tcp", p.backend, 5*time.Second)
	if err != nil {
		_ = clientConn.Close()
		return
	}
	if !p.track(serverConn) {
		_ = clientConn.Close()
		return
	}

	dropCh := make(chan struct{}, 1)
	serverDone := make(chan struct{})
	clientDone := make(chan struct{})
	var dropping atomic.Bool
	var stalling atomic.Bool
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})
	}
	defer func() {
		closeBoth()
		<-clientDone
	}()

	// Client -> Server
	go func() {
		defer close(clientDone)
		defer closeBoth()
		buf := make([]byte, 16*1024)
		var pending []byte
		for {
			n, rerr := clientConn.Read(buf)
			if n > 0 {
				// Fast raw passthrough when unarmed and no buffered partial frame (keeps TLS/mTLS untouched).
				if !p.isArmed() && len(pending) == 0 {
					if _, werr := serverConn.Write(buf[:n]); werr != nil {
						return
					}
				} else {
					pending = append(pending, buf[:n]...)
					for len(pending) > 0 {
						frame, rest, complete := nextPlaintextFrame(p.engine, pending)
						if !complete {
							break
						}
						pending = rest

						act, cb := p.consumeActionForFrame(frame)
						if act == proxyActionDropCommit {
							// Arm drop mode BEFORE forwarding COMMIT so server->client can NEVER forward the full reply.
							dropping.Store(true)
						} else if act == proxyActionStallCommit || act == proxyActionStallRollback {
							// Enter blackhole mode BEFORE forwarding command so fast OK replies cannot leak.
							stalling.Store(true)
						}

						if _, werr := serverConn.Write(frame); werr != nil {
							return
						}

						if act == proxyActionDropCommit {
							// Forward any remaining pipelined frames (e.g. PG Bind/Execute/Sync) before triggering drop.
							if len(pending) > 0 {
								_, _ = serverConn.Write(pending)
								pending = nil
							}
							if cb != nil {
								cb()
							}
							select {
							case dropCh <- struct{}{}:
							default:
							}
							// Wait for server->client goroutine to emit 1 partial response byte and close both sockets
							// instead of returning early and closing clientConn via defer closeBoth().
							<-serverDone
							return
						}

						if act == proxyActionStallCommit || act == proxyActionStallRollback {
							if cb != nil {
								cb()
							}
							// Independent 3s watchdog: if client cancellation/timeout fails to unblock on its own,
							// force-close the socket and set stallTimedOut so the test fails fast instead of hanging!
							_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
							for {
								if _, derr := clientConn.Read(buf); derr != nil {
									var ne net.Error
									if errors.As(derr, &ne) && ne.Timeout() {
										p.stallTimedOut.Store(true)
									}
									return
								}
							}
						}
					}
					if len(pending) == 0 {
						pending = nil
					}
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Server -> Client
	defer close(serverDone)
	handleMissingReply := func() {
		if p.requireRealReply.Load() {
			p.missingBackendReply.Store(true)
			return
		}
		_, _ = clientConn.Write([]byte{0x01})
	}
	buf := make([]byte, 16*1024)
	for {
		select {
		case <-dropCh:
			// Read 1 byte from server (or synthesize 1 partial header byte when allowed) and immediately close socket!
			wait := 200 * time.Millisecond
			if p.requireRealReply.Load() {
				wait = 2 * time.Second
			}
			_ = serverConn.SetReadDeadline(time.Now().Add(wait))
			one := make([]byte, 1)
			if n, _ := serverConn.Read(one); n == 1 {
				_, _ = clientConn.Write(one)
			} else {
				handleMissingReply()
			}
			closeBoth()
			return
		default:
		}
		_ = serverConn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		n, rerr := serverConn.Read(buf)
		if n > 0 {
			if stalling.Load() {
				// Swallow server reply while keeping clientConn open to simulate a hung server.
				continue
			}
			if dropping.Load() {
				// Write ONLY 1 partial byte of the server response, then drop immediately!
				_, _ = clientConn.Write(buf[:1])
				closeBoth()
				return
			}
			if _, werr := clientConn.Write(buf[:n]); werr != nil {
				closeBoth()
				return
			}
		}
		if rerr != nil {
			var ne net.Error
			if errors.As(rerr, &ne) && ne.Timeout() {
				continue
			}
			if dropping.Load() {
				handleMissingReply()
			}
			closeBoth()
			return
		}
	}
}

func TestRealDBGridWrite_MySQL84AndMariaDB114(t *testing.T) {
	certDir := requireRealDBsAndCerts(t)

	for _, target := range realDBTargets() {
		if target.engine != dto.EngineMySQL && target.engine != dto.EngineMariaDB {
			continue
		}
		target := target
		t.Run(target.name, func(t *testing.T) {
			ctx := context.Background()
			stack := newRealGridStack(t)

			dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/sqlm_write_test?parseTime=false&multiStatements=false",
				target.rwUser, target.rwPass, target.host, target.port)
			adminDB, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatalf("open admin mysql: %v", err)
			}
			// Register Close FIRST so LIFO t.Cleanup executes all DROP statements BEFORE closing adminDB!
			t.Cleanup(func() { _ = adminDB.Close() })

			ciCollation := "utf8mb4_0900_ai_ci"
			if target.engine == dto.EngineMariaDB {
				ciCollation = "utf8mb4_general_ci"
			}

			suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
			tblMain := "gw_main_" + suffix
			tblAudit := "gw_audit_" + suffix
			trgName := "trg_gw_" + suffix
			tblMyISAM := "gw_myisam_" + suffix
			tblSwap := "gw_swap_" + suffix
			tblFuncIdx := "gw_funcidx_" + suffix

			t.Cleanup(func() {
				for _, q := range []string{
					fmt.Sprintf("DROP TRIGGER IF EXISTS `%s`", trgName),
					fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblMain),
					fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblAudit),
					fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblMyISAM),
					fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblSwap),
					fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblFuncIdx),
				} {
					if _, derr := adminDB.Exec(q); derr != nil {
						t.Errorf("cleanup %q failed: %v", q, derr)
					}
				}
			})

			// Create test tables & AFTER UPDATE trigger (including latin1 column with 'é' to verify cross-charset safety).
			ddls := []string{
				fmt.Sprintf("CREATE TABLE `%s` (cnt INT NOT NULL) ENGINE=InnoDB", tblAudit),
				fmt.Sprintf("INSERT INTO `%s` VALUES (0)", tblAudit),
				fmt.Sprintf(`CREATE TABLE %s (
					id BIGINT PRIMARY KEY,
					big_u BIGINT UNSIGNED NULL,
					ci_name VARCHAR(64) COLLATE %s NULL,
					bin_code VARCHAR(64) COLLATE utf8mb4_bin NULL,
					latin1_txt VARCHAR(64) CHARACTER SET latin1 COLLATE latin1_swedish_ci NULL,
					note VARCHAR(128) NULL,
					amt DECIMAL(38,10) NULL,
					v_gen VARCHAR(128) GENERATED ALWAYS AS (CONCAT('v:', IFNULL(ci_name, ''))) VIRTUAL,
					s_gen INT GENERATED ALWAYS AS (CHAR_LENGTH(IFNULL(ci_name, ''))) STORED
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`, "`"+tblMain+"`", ciCollation),
				fmt.Sprintf("CREATE TRIGGER `%s` AFTER UPDATE ON `%s` FOR EACH ROW UPDATE `%s` SET cnt = cnt + 1", trgName, tblMain, tblAudit),
				fmt.Sprintf(`INSERT INTO %s (id, big_u, ci_name, bin_code, latin1_txt, note, amt) VALUES
					(9223372036854775807, 18446744073709551615, 'Alice', 'a', 'é', NULL, '1234567890123456789012345678.1234567890')`, "`"+tblMain+"`"),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY, val VARCHAR(32)) ENGINE=MyISAM", tblMyISAM),
				fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY, code VARCHAR(32) NOT NULL UNIQUE) ENGINE=InnoDB", tblSwap),
				fmt.Sprintf("INSERT INTO `%s` (id, code) VALUES (1, 'a'), (2, 'b')", tblSwap),
			}
			for _, q := range ddls {
				if _, err := adminDB.ExecContext(ctx, q); err != nil {
					t.Fatalf("setup ddl %q failed: %v", q, err)
				}
			}

			// Functional / expression unique index on MySQL 8.4 (MariaDB uses generated column syntax, MySQL 8 uses ((LOWER(name)))).
			if target.engine == dto.EngineMySQL {
				if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
					name VARCHAR(64) NOT NULL,
					val VARCHAR(64) NULL,
					UNIQUE KEY uq_lower_name ((LOWER(name)))
				) ENGINE=InnoDB`, "`"+tblFuncIdx+"`")); err != nil {
					t.Fatalf("create functional index table: %v", err)
				}
			}

			conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
				Name:     target.name + " Write",
				Driver:   target.engine,
				EnvColor: "green",
				Password: target.rwPass,
				Params: dto.ConnectionParams{
					Host:            target.host,
					Port:            target.port,
					Username:        target.rwUser,
					DefaultDatabase: "sqlm_write_test",
				},
			})
			if err != nil {
				t.Fatalf("save conn: %v", err)
			}

			// 1. Verify VIRTUAL / STORED generated columns + high-precision BIGINT / BIGINT UNSIGNED / DECIMAL(38,10).
			detail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_write_test", "", tblMain)
			if err != nil {
				t.Fatalf("GetTableDetail: %v", err)
			}
			cols := make(map[string]dto.ColumnDetail, len(detail.Columns))
			for _, c := range detail.Columns {
				cols[c.Name] = c
			}
			if cols["v_gen"].GeneratedKind != "virtual" || cols["v_gen"].Insertable || cols["v_gen"].Updatable {
				t.Fatalf("v_gen metadata mismatch: %+v", cols["v_gen"])
			}
			if cols["s_gen"].GeneratedKind != "stored" || cols["s_gen"].Insertable || cols["s_gen"].Updatable {
				t.Fatalf("s_gen metadata mismatch: %+v", cols["s_gen"])
			}

			// Explicit write to generated col rejected; omitted INSERT with high-precision values succeeds.
			_, err = stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Inserts: []dto.GridRowInsert{{RowKey: "bad-gen", Values: map[string]dto.NewCellValue{"v_gen": {Mode: dto.CellInputLiteral, Text: "x"}}}},
			})
			assertErrCode(t, err, dto.ErrInvalidArgument)

			prevIns, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Inserts: []dto.GridRowInsert{{
					RowKey: "ins-prec",
					Values: map[string]dto.NewCellValue{
						"id":       {Mode: dto.CellInputLiteral, Text: "9007199254740993"},
						"big_u":    {Mode: dto.CellInputLiteral, Text: "18446744073709551614"},
						"ci_name":  {Mode: dto.CellInputLiteral, Text: "Bob"},
						"bin_code": {Mode: dto.CellInputLiteral, Text: "b"},
						"amt":      {Mode: dto.CellInputLiteral, Text: "9876543210987654321098765432.0123456789"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview insert high-precision: %v", err)
			}
			resIns, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevIns.PlanID})
			if err != nil || resIns.Outcome != dto.GridApplyCommitted {
				t.Fatalf("apply insert high-precision failed: resp=%+v err=%v", resIns, err)
			}
			var gotID, gotBigU, gotAmt string
			if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT id, big_u, amt FROM `%s` WHERE id = 9007199254740993", tblMain)).Scan(&gotID, &gotBigU, &gotAmt); err != nil {
				t.Fatalf("read back high-precision row: %v", err)
			}
			if gotID != "9007199254740993" || gotBigU != "18446744073709551614" || gotAmt != "9876543210987654321098765432.0123456789" {
				t.Fatalf("high-precision mismatch: id=%s big_u=%s amt=%s", gotID, gotBigU, gotAmt)
			}

			keyMax := map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "9223372036854775807"}}

			// 2. No-op edit emits 0 write statements and leaves AFTER UPDATE trigger count == 0.
			prevNoop, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "noop-row",
					KeyValues:      keyMax,
					OriginalValues: map[string]dto.OriginalCellValue{"ci_name": {Kind: dto.KindString, Text: "Alice"}, "note": {Kind: dto.KindNull}},
					NewValues:      map[string]dto.NewCellValue{"ci_name": {Mode: dto.CellInputLiteral, Text: "Alice"}, "note": {Mode: dto.CellInputNull}},
				}},
			})
			if err != nil || len(prevNoop.Steps) != 0 {
				t.Fatalf("expected 0 steps for no-op, got %d err=%v", len(prevNoop.Steps), err)
			}
			resNoop, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevNoop.PlanID})
			if err != nil || resNoop.Outcome != dto.GridApplyCommitted || resNoop.AppliedCount != 0 {
				t.Fatalf("apply no-op failed: resp=%+v err=%v", resNoop, err)
			}
			var trgCnt int
			if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT cnt FROM `%s`", tblAudit)).Scan(&trgCnt); err != nil {
				t.Fatalf("query audit trigger count: %v", err)
			}
			if trgCnt != 0 {
				t.Fatalf("expected AFTER UPDATE trigger count == 0 for no-op, got %d", trgCnt)
			}

			// 3. NULL original -> value update succeeds via IS NULL predicate.
			prevNull, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "null-row",
					KeyValues:      keyMax,
					OriginalValues: map[string]dto.OriginalCellValue{"note": {Kind: dto.KindNull}},
					NewValues:      map[string]dto.NewCellValue{"note": {Mode: dto.CellInputLiteral, Text: "filled"}},
				}},
			})
			if err != nil {
				t.Fatalf("preview NULL -> value: %v", err)
			}
			resNull, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevNull.PlanID})
			if err != nil || resNull.Outcome != dto.GridApplyCommitted {
				t.Fatalf("apply NULL -> value failed: resp=%+v err=%v", resNull, err)
			}

			// 4. Case-insensitive collation ('Alice' -> 'alice'), utf8mb4_bin PAD SPACE ('a' -> 'a '),
			//    AND cross-charset latin1 ('é' unchanged -> succeeds without false conflict; concurrent 'é' -> 'É' -> conflicts)!
			prevLatin1OK, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "latin1-ok",
					KeyValues:      keyMax,
					OriginalValues: map[string]dto.OriginalCellValue{"latin1_txt": {Kind: dto.KindString, Text: "é"}},
					NewValues:      map[string]dto.NewCellValue{"latin1_txt": {Mode: dto.CellInputLiteral, Text: "é_ok"}},
				}},
			})
			if err != nil {
				t.Fatalf("preview latin1_txt update: %v", err)
			}
			resLatin1OK, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevLatin1OK.PlanID})
			if err != nil || resLatin1OK.Outcome != dto.GridApplyCommitted || resLatin1OK.AppliedCount != 1 {
				t.Fatalf("latin1 'é' update MUST NOT false-conflict across utf8mb4 connection, got resp=%+v err=%v", resLatin1OK, err)
			}

			prevLatin1Conflict, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "latin1-conflict",
					KeyValues:      keyMax,
					OriginalValues: map[string]dto.OriginalCellValue{"latin1_txt": {Kind: dto.KindString, Text: "é_ok"}},
					NewValues:      map[string]dto.NewCellValue{"latin1_txt": {Mode: dto.CellInputLiteral, Text: "é_next"}},
				}},
			})
			if err != nil {
				t.Fatalf("preview latin1 conflict: %v", err)
			}
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("UPDATE `%s` SET latin1_txt = 'É_ok' WHERE id = 9223372036854775807", tblMain)); err != nil {
				t.Fatalf("concurrent latin1 case update: %v", err)
			}
			respLatin1Conflict, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevLatin1Conflict.PlanID})
			assertApplyOutcome(t, respLatin1Conflict, err, dto.GridApplyNotCommitted, dto.ErrConcurrencyConflict)

			prevCI, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "ci-conflict",
					KeyValues:      keyMax,
					OriginalValues: map[string]dto.OriginalCellValue{"ci_name": {Kind: dto.KindString, Text: "Alice"}},
					NewValues:      map[string]dto.NewCellValue{"ci_name": {Mode: dto.CellInputLiteral, Text: "Alicia"}},
				}},
			})
			if err != nil {
				t.Fatalf("preview ci_name: %v", err)
			}
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("UPDATE `%s` SET ci_name = 'alice' WHERE id = 9223372036854775807", tblMain)); err != nil {
				t.Fatalf("concurrent ci update: %v", err)
			}
			respCI, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevCI.PlanID})
			assertApplyOutcome(t, respCI, err, dto.GridApplyNotCommitted, dto.ErrConcurrencyConflict)
			if respCI.ConflictRowKey != "ci-conflict" {
				t.Fatalf("expected ConflictRowKey=ci-conflict, got %q", respCI.ConflictRowKey)
			}

			prevPad, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "pad-conflict",
					KeyValues:      keyMax,
					OriginalValues: map[string]dto.OriginalCellValue{"bin_code": {Kind: dto.KindString, Text: "a"}},
					NewValues:      map[string]dto.NewCellValue{"bin_code": {Mode: dto.CellInputLiteral, Text: "z"}},
				}},
			})
			if err != nil {
				t.Fatalf("preview bin_code: %v", err)
			}
			// Concurrent session changes 'a' -> 'a ' (utf8mb4_bin PAD SPACE considers 'a' = 'a ', CONVERT+BINARY catches it!).
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("UPDATE `%s` SET bin_code = 'a ' WHERE id = 9223372036854775807", tblMain)); err != nil {
				t.Fatalf("concurrent pad space update: %v", err)
			}
			respPad, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevPad.PlanID})
			assertApplyOutcome(t, respPad, err, dto.GridApplyNotCommitted, dto.ErrConcurrencyConflict)
			if respPad.ConflictRowKey != "pad-conflict" {
				t.Fatalf("expected ConflictRowKey=pad-conflict, got %q", respPad.ConflictRowKey)
			}

			// 5. MyISAM table with PK -> ErrBatchNonTx.
			_, err = stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMyISAM,
				Inserts: []dto.GridRowInsert{{RowKey: "m1", Values: map[string]dto.NewCellValue{"id": {Mode: dto.CellInputLiteral, Text: "1"}}}},
			})
			assertErrCode(t, err, dto.ErrBatchNonTx)

			// 6. MySQL 8.4 functional/expression unique index: GetTableDetail & InspectWriteSchema succeed and do NOT mark stable key.
			if target.engine == dto.EngineMySQL {
				fDetail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_write_test", "", tblFuncIdx)
				if err != nil {
					t.Fatalf("GetTableDetail on functional index table failed: %v", err)
				}
				if fDetail.Editability.RowIdentity != dto.RowIdentityNone {
					t.Fatalf("functional unique index must NOT be treated as stable key, got %+v", fDetail.Editability)
				}
			}

			// 7. Two-row unique-key swap fails with duplicate error and rolls back ENTIRE batch!
			prevSwap, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblSwap,
				Updates: []dto.GridRowUpdate{
					{
						RowKey:         "swap-1",
						KeyValues:      map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "1"}},
						OriginalValues: map[string]dto.OriginalCellValue{"code": {Kind: dto.KindString, Text: "a"}},
						NewValues:      map[string]dto.NewCellValue{"code": {Mode: dto.CellInputLiteral, Text: "b"}},
					},
					{
						RowKey:         "swap-2",
						KeyValues:      map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "2"}},
						OriginalValues: map[string]dto.OriginalCellValue{"code": {Kind: dto.KindString, Text: "b"}},
						NewValues:      map[string]dto.NewCellValue{"code": {Mode: dto.CellInputLiteral, Text: "a"}},
					},
				},
			})
			if err != nil {
				t.Fatalf("preview swap: %v", err)
			}
			swapResp, swapErr := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevSwap.PlanID})
			assertApplyOutcome(t, swapResp, swapErr, dto.GridApplyNotCommitted, "")
			if swapResp.Error == nil {
				t.Fatalf("expected structured duplicate error on swapResp, got %+v", swapResp)
			}
			var c1, c2 string
			if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT code FROM `%s` WHERE id = 1", tblSwap)).Scan(&c1); err != nil {
				t.Fatalf("query swap id=1: %v", err)
			}
			if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT code FROM `%s` WHERE id = 2", tblSwap)).Scan(&c2); err != nil {
				t.Fatalf("query swap id=2: %v", err)
			}
			if c1 != "a" || c2 != "b" {
				t.Fatalf("swap rollback failed: id=1(%q) id=2(%q)", c1, c2)
			}

			// 8. TOCTOU SchemaFingerprint: ALTER DECIMAL(38,10) -> DECIMAL(38,2) after Preview MUST fail ErrSchemaChanged!
			prevDrift, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblMain,
				Inserts: []dto.GridRowInsert{{
					RowKey: "drift-1",
					Values: map[string]dto.NewCellValue{
						"id":  {Mode: dto.CellInputLiteral, Text: "777"},
						"amt": {Mode: dto.CellInputLiteral, Text: "123.1234567890"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview drift: %v", err)
			}
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("ALTER TABLE `%s` MODIFY COLUMN amt DECIMAL(38,2) NULL", tblMain)); err != nil {
				t.Fatalf("ALTER DECIMAL(38,10)->(38,2) failed: %v", err)
			}
			driftResp, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevDrift.PlanID})
			assertApplyOutcome(t, driftResp, err, dto.GridApplyNotCommitted, dto.ErrSchemaChanged)

			// 8b. Non-strict sql_mode ('') MUST reject silent overlength truncation before COMMIT while accepting values that fit!
			tblNonStrict := "gw_nonstrict_" + suffix
			t.Cleanup(func() {
				_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblNonStrict))
			})
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY, s VARCHAR(3) NOT NULL) ENGINE=InnoDB", tblNonStrict)); err != nil {
				t.Fatalf("create %s: %v", tblNonStrict, err)
			}
			rootDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(%s:%d)/sqlm_write_test?parseTime=false", target.host, target.port))
			if err != nil {
				t.Fatalf("open root db for sql_mode test: %v", err)
			}
			defer rootDB.Close()

			var savedGlobalSQLMode string
			if err := rootDB.QueryRowContext(ctx, "SELECT @@GLOBAL.sql_mode").Scan(&savedGlobalSQLMode); err != nil {
				t.Fatalf("read @@GLOBAL.sql_mode: %v", err)
			}
			if _, err := rootDB.ExecContext(ctx, "SET GLOBAL sql_mode = ''"); err != nil {
				t.Fatalf("set GLOBAL sql_mode='': %v", err)
			}
			restoreSQLMode := func() {
				if _, rerr := rootDB.ExecContext(context.Background(), "SET GLOBAL sql_mode = ?", savedGlobalSQLMode); rerr != nil {
					t.Errorf("restore GLOBAL sql_mode=%q failed: %v", savedGlobalSQLMode, rerr)
				}
			}
			func() {
				defer restoreSQLMode()

				prevTooLong, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblNonStrict,
					Inserts: []dto.GridRowInsert{{
						RowKey: "ins-trunc",
						Values: map[string]dto.NewCellValue{
							"id": {Mode: dto.CellInputLiteral, Text: "1"},
							"s":  {Mode: dto.CellInputLiteral, Text: "abcd"},
						},
					}},
				})
				if err != nil {
					t.Fatalf("preview overlength insert under non-strict sql_mode: %v", err)
				}
				respTooLong, errTooLong := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
					ConnectionID: conn.ID, PlanID: prevTooLong.PlanID,
				})
				assertApplyOutcome(t, respTooLong, errTooLong, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)

				var nsCnt int
				if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s`", tblNonStrict)).Scan(&nsCnt); err != nil {
					t.Fatalf("count %s after rejected truncation: %v", tblNonStrict, err)
				}
				if nsCnt != 0 {
					t.Fatalf("expected 0 rows after rejected non-strict truncation, got %d", nsCnt)
				}

				prevFit, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblNonStrict,
					Inserts: []dto.GridRowInsert{{
						RowKey: "ins-fit",
						Values: map[string]dto.NewCellValue{
							"id": {Mode: dto.CellInputLiteral, Text: "2"},
							"s":  {Mode: dto.CellInputLiteral, Text: "abc"},
						},
					}},
				})
				if err != nil {
					t.Fatalf("preview fitting insert under non-strict sql_mode: %v", err)
				}
				respFit, errFit := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
					ConnectionID: conn.ID, PlanID: prevFit.PlanID,
				})
				if errFit != nil || respFit.Outcome != dto.GridApplyCommitted || respFit.AppliedCount != 1 {
					t.Fatalf("fitting insert under non-strict sql_mode MUST succeed, got resp=%+v err=%v", respFit, errFit)
				}

				prevUpdTrunc, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblNonStrict,
					Updates: []dto.GridRowUpdate{{
						RowKey:         "upd-trunc",
						KeyValues:      map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "2"}},
						OriginalValues: map[string]dto.OriginalCellValue{"s": {Kind: dto.KindString, Text: "abc"}},
						NewValues:      map[string]dto.NewCellValue{"s": {Mode: dto.CellInputLiteral, Text: "wxyz"}},
					}},
				})
				if err != nil {
					t.Fatalf("preview overlength update under non-strict sql_mode: %v", err)
				}
				respUpdTrunc, errUpdTrunc := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
					ConnectionID: conn.ID, PlanID: prevUpdTrunc.PlanID,
				})
				assertApplyOutcome(t, respUpdTrunc, errUpdTrunc, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)

				var gotS string
				if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT s FROM `%s` WHERE id = 2", tblNonStrict)).Scan(&gotS); err != nil {
					t.Fatalf("read back %s id=2: %v", tblNonStrict, err)
				}
				if gotS != "abc" {
					t.Fatalf("expected original value 'abc' preserved after rejected update truncation, got %q", gotS)
				}
			}()

			// 8c. Default strict sql_mode: DECIMAL(10,0) silently rounds 2.5 -> 3 with "Note 1265" (not Warning);
			// grid write engine MUST reject fractional rounding while committing exact integer values!
			tblDecRound := "gw_dec_round_" + suffix
			t.Cleanup(func() {
				_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblDecRound))
			})
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY, amt DECIMAL(10,0) NOT NULL) ENGINE=InnoDB", tblDecRound)); err != nil {
				t.Fatalf("create %s: %v", tblDecRound, err)
			}

			prevDecRound, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblDecRound,
				Inserts: []dto.GridRowInsert{{
					RowKey: "ins-dec-round",
					Values: map[string]dto.NewCellValue{
						"id":  {Mode: dto.CellInputLiteral, Text: "1"},
						"amt": {Mode: dto.CellInputLiteral, Text: "2.5"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview DECIMAL(10,0) rounding insert: %v", err)
			}
			respDecRound, errDecRound := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
				ConnectionID: conn.ID, PlanID: prevDecRound.PlanID,
			})
			assertApplyOutcome(t, respDecRound, errDecRound, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)

			var decCnt int
			if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s`", tblDecRound)).Scan(&decCnt); err != nil {
				t.Fatalf("count %s after rejected DECIMAL rounding: %v", tblDecRound, err)
			}
			if decCnt != 0 {
				t.Fatalf("expected 0 rows after rejected DECIMAL(10,0) Note 1265 rounding, got %d", decCnt)
			}

			prevDecExact, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblDecRound,
				Inserts: []dto.GridRowInsert{{
					RowKey: "ins-dec-exact",
					Values: map[string]dto.NewCellValue{
						"id":  {Mode: dto.CellInputLiteral, Text: "2"},
						"amt": {Mode: dto.CellInputLiteral, Text: "2"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview exact DECIMAL(10,0) insert: %v", err)
			}
			respDecExact, errDecExact := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
				ConnectionID: conn.ID, PlanID: prevDecExact.PlanID,
			})
			if errDecExact != nil || respDecExact.Outcome != dto.GridApplyCommitted || respDecExact.AppliedCount != 1 {
				t.Fatalf("exact DECIMAL(10,0) insert MUST commit, got resp=%+v err=%v", respDecExact, errDecExact)
			}

			prevDecUpdRound, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblDecRound,
				Updates: []dto.GridRowUpdate{{
					RowKey:         "upd-dec-round",
					KeyValues:      map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "2"}},
					OriginalValues: map[string]dto.OriginalCellValue{"amt": {Kind: dto.KindDecimal, Text: "2"}},
					NewValues:      map[string]dto.NewCellValue{"amt": {Mode: dto.CellInputLiteral, Text: "3.5"}},
				}},
			})
			if err != nil {
				t.Fatalf("preview DECIMAL(10,0) rounding update: %v", err)
			}
			respDecUpdRound, errDecUpdRound := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
				ConnectionID: conn.ID, PlanID: prevDecUpdRound.PlanID,
			})
			assertApplyOutcome(t, respDecUpdRound, errDecUpdRound, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)

			var gotDecAmt string
			if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT CAST(amt AS CHAR) FROM `%s` WHERE id = 2", tblDecRound)).Scan(&gotDecAmt); err != nil {
				t.Fatalf("read back %s id=2: %v", tblDecRound, err)
			}
			if gotDecAmt != "2" {
				t.Fatalf("expected original DECIMAL value '2' preserved after rejected Note 1265 update, got %q", gotDecAmt)
			}

			// 8d. max_error_count=0 under non-strict sql_mode omits SHOW WARNINGS rows -> SHOW COUNT(*) WARNINGS MUST still reject!
			//     Also verify altering ONLY a generated column's GENERATION_EXPRESSION invalidates the schema fingerprint!
			func() {
				var savedMaxErr int
				if err := rootDB.QueryRowContext(ctx, "SELECT @@GLOBAL.max_error_count").Scan(&savedMaxErr); err != nil {
					t.Fatalf("read @@GLOBAL.max_error_count: %v", err)
				}
				if _, err := rootDB.ExecContext(ctx, "SET GLOBAL sql_mode = '', GLOBAL max_error_count = 0"); err != nil {
					t.Fatalf("set GLOBAL sql_mode='', max_error_count=0: %v", err)
				}
				defer func() {
					if _, rerr := rootDB.ExecContext(context.Background(), "SET GLOBAL sql_mode = ?, GLOBAL max_error_count = ?", savedGlobalSQLMode, savedMaxErr); rerr != nil {
						t.Errorf("restore GLOBAL sql_mode/max_error_count failed: %v", rerr)
					}
				}()

				prevOmit, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblNonStrict,
					Inserts: []dto.GridRowInsert{{
						RowKey: "ins-max-err-0",
						Values: map[string]dto.NewCellValue{
							"id": {Mode: dto.CellInputLiteral, Text: "9"},
							"s":  {Mode: dto.CellInputLiteral, Text: "abcd"},
						},
					}},
				})
				if err != nil {
					t.Fatalf("preview max_error_count=0 insert: %v", err)
				}
				respOmit, errOmit := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
					ConnectionID: conn.ID, PlanID: prevOmit.PlanID,
				})
				assertApplyOutcome(t, respOmit, errOmit, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)

				var omitCnt int
				if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s` WHERE id = 9", tblNonStrict)).Scan(&omitCnt); err != nil {
					t.Fatalf("count %s id=9: %v", tblNonStrict, err)
				}
				if omitCnt != 0 {
					t.Fatalf("expected 0 rows for id=9 when max_error_count=0 omitted warning details, got %d", omitCnt)
				}
			}()

			// 8e. GLOBAL sql_notes=0 would suppress Note 1265 count unless BeginTableWrite enables
			//     SET SESSION sql_notes = 1 on the dedicated write connection -> DECIMAL(10,0) 2.5 MUST still reject!
			func() {
				var savedSQLNotes int
				if err := rootDB.QueryRowContext(ctx, "SELECT @@GLOBAL.sql_notes").Scan(&savedSQLNotes); err != nil {
					t.Fatalf("read @@GLOBAL.sql_notes: %v", err)
				}
				if _, err := rootDB.ExecContext(ctx, "SET GLOBAL sql_notes = 0"); err != nil {
					t.Fatalf("set GLOBAL sql_notes=0: %v", err)
				}
				defer func() {
					if _, rerr := rootDB.ExecContext(context.Background(), "SET GLOBAL sql_notes = ?", savedSQLNotes); rerr != nil {
						t.Errorf("restore GLOBAL sql_notes failed: %v", rerr)
					}
				}()

				prevNotesOff, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblDecRound,
					Inserts: []dto.GridRowInsert{{
						RowKey: "ins-dec-sql-notes-0",
						Values: map[string]dto.NewCellValue{
							"id":  {Mode: dto.CellInputLiteral, Text: "3"},
							"amt": {Mode: dto.CellInputLiteral, Text: "2.5"},
						},
					}},
				})
				if err != nil {
					t.Fatalf("preview DECIMAL(10,0) insert under GLOBAL sql_notes=0: %v", err)
				}
				respNotesOff, errNotesOff := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
					ConnectionID: conn.ID, PlanID: prevNotesOff.PlanID,
				})
				assertApplyOutcome(t, respNotesOff, errNotesOff, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)
				if !strings.Contains(respNotesOff.Error.Error(), "1265") {
					t.Fatalf("expected Note 1265 rejection under GLOBAL sql_notes=0, got %v", respNotesOff.Error)
				}

				var notesOffCnt int
				if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s` WHERE id = 3", tblDecRound)).Scan(&notesOffCnt); err != nil {
					t.Fatalf("count %s id=3: %v", tblDecRound, err)
				}
				if notesOffCnt != 0 {
					t.Fatalf("expected 0 rows for id=3 when GLOBAL sql_notes=0, got %d", notesOffCnt)
				}
			}()

			// 8f. MariaDB 11.4 independent switch: GLOBAL note_verbosity='' suppresses Note 1265 even
			//     when sql_notes=1 unless BeginTableWrite enables SESSION note_verbosity='basic'.
			if target.engine == dto.EngineMariaDB {
				func() {
					var savedNoteVerbosity string
					if err := rootDB.QueryRowContext(ctx, "SELECT @@GLOBAL.note_verbosity").Scan(&savedNoteVerbosity); err != nil {
						t.Fatalf("read @@GLOBAL.note_verbosity: %v", err)
					}
					if _, err := rootDB.ExecContext(ctx, "SET GLOBAL note_verbosity = ''"); err != nil {
						t.Fatalf("set GLOBAL note_verbosity='': %v", err)
					}
					defer func() {
						if _, rerr := rootDB.ExecContext(context.Background(), "SET GLOBAL note_verbosity = ?", savedNoteVerbosity); rerr != nil {
							t.Errorf("restore GLOBAL note_verbosity failed: %v", rerr)
						}
					}()

					prevNVOff, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
						ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblDecRound,
						Inserts: []dto.GridRowInsert{{
							RowKey: "ins-dec-note-verbosity-empty",
							Values: map[string]dto.NewCellValue{
								"id":  {Mode: dto.CellInputLiteral, Text: "4"},
								"amt": {Mode: dto.CellInputLiteral, Text: "2.5"},
							},
						}},
					})
					if err != nil {
						t.Fatalf("preview DECIMAL(10,0) insert under GLOBAL note_verbosity='': %v", err)
					}
					respNVOff, errNVOff := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
						ConnectionID: conn.ID, PlanID: prevNVOff.PlanID,
					})
					assertApplyOutcome(t, respNVOff, errNVOff, dto.GridApplyNotCommitted, dto.ErrInvalidArgument)
					if !strings.Contains(respNVOff.Error.Error(), "1265") {
						t.Fatalf("expected Note 1265 rejection under GLOBAL note_verbosity='', got %v", respNVOff.Error)
					}

					var nvOffCnt int
					if err := adminDB.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s` WHERE id = 4", tblDecRound)).Scan(&nvOffCnt); err != nil {
						t.Fatalf("count %s id=4: %v", tblDecRound, err)
					}
					if nvOffCnt != 0 {
						t.Fatalf("expected 0 rows for id=4 when GLOBAL note_verbosity='', got %d", nvOffCnt)
					}
				}()
			}

			tblGenExpr := "gw_gen_expr_" + suffix
			t.Cleanup(func() {
				_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tblGenExpr))
			})
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` (id INT PRIMARY KEY, qty INT NOT NULL, doubled INT GENERATED ALWAYS AS (qty * 2) VIRTUAL) ENGINE=InnoDB", tblGenExpr)); err != nil {
				t.Fatalf("create %s: %v", tblGenExpr, err)
			}
			prevGenDrift, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: conn.ID, Database: "sqlm_write_test", Table: tblGenExpr,
				Inserts: []dto.GridRowInsert{{
					RowKey: "ins-gen-drift",
					Values: map[string]dto.NewCellValue{
						"id":  {Mode: dto.CellInputLiteral, Text: "1"},
						"qty": {Mode: dto.CellInputLiteral, Text: "5"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview generated expression drift: %v", err)
			}
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("ALTER TABLE `%s` MODIFY COLUMN doubled INT GENERATED ALWAYS AS (qty * 3) VIRTUAL", tblGenExpr)); err != nil {
				t.Fatalf("ALTER generated expression on %s: %v", tblGenExpr, err)
			}
			respGenDrift, errGenDrift := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
				ConnectionID: conn.ID, PlanID: prevGenDrift.PlanID,
			})
			assertApplyOutcome(t, respGenDrift, errGenDrift, dto.GridApplyNotCommitted, dto.ErrSchemaChanged)

			// 9. COMMIT partial-response disconnect via real proxy -> GridApplyUnknown (RetrySafe=false) & anti-replay!
			px := startCommitDropProxy(t, net.JoinHostPort(target.host, strconv.Itoa(target.port)), target.engine)
			proxyConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
				Name:     target.name + " Proxy",
				Driver:   target.engine,
				EnvColor: "green",
				Password: target.rwPass,
				Params: dto.ConnectionParams{
					Host:            px.host,
					Port:            px.port,
					Username:        target.rwUser,
					DefaultDatabase: "sqlm_write_test",
				},
			})
			if err != nil {
				t.Fatalf("save proxy conn: %v", err)
			}
			prevDrop, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: proxyConn.ID, Database: "sqlm_write_test", Table: tblSwap,
				Inserts: []dto.GridRowInsert{{
					RowKey: "drop-1",
					Values: map[string]dto.NewCellValue{
						"id":   {Mode: dto.CellInputLiteral, Text: "99"},
						"code": {Mode: dto.CellInputLiteral, Text: "partial_drop_row"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview drop: %v", err)
			}
			px.ArmNextCommit()
			dropResp, dropErr := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: proxyConn.ID, PlanID: prevDrop.PlanID})
			assertApplyOutcome(t, dropResp, dropErr, dto.GridApplyUnknown, dto.ErrCommitOutcomeUnknown)
			if dropResp.Error.RetrySafe {
				t.Fatalf("expected RetrySafe=false on partial-response COMMIT drop, got %+v", dropResp.Error)
			}

			// 9b. Hung COMMIT on direct connection MUST unblock promptly on CloseConnection() with GridApplyUnknown,
			//     and hung ROLLBACK MUST unblock promptly when rollback ctx times out!
			prevStallCommit, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID: proxyConn.ID, Database: "sqlm_write_test", Table: tblSwap,
				Inserts: []dto.GridRowInsert{{
					RowKey: "stall-commit-1",
					Values: map[string]dto.NewCellValue{
						"id":   {Mode: dto.CellInputLiteral, Text: "98"},
						"code": {Mode: dto.CellInputLiteral, Text: "stalled_commit_row"},
					},
				}},
			})
			if err != nil {
				t.Fatalf("preview stall commit: %v", err)
			}
			px.ArmNextCommitStall(func() {
				time.AfterFunc(100*time.Millisecond, func() {
					stack.sessMgr.CloseConnection(proxyConn.ID)
				})
			})
			stallStart := time.Now()
			stallResp, stallErr := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
				ConnectionID: proxyConn.ID,
				PlanID:       prevStallCommit.PlanID,
			})
			if px.StallTimedOut() {
				t.Fatalf("proxy watchdog fired after 3s: hung MySQL COMMIT failed to unblock on CloseConnection()")
			}
			if elapsed := time.Since(stallStart); elapsed > 2*time.Second {
				t.Fatalf("hung MySQL COMMIT did not unblock promptly on CloseConnection(): took %v", elapsed)
			}
			assertApplyOutcome(t, stallResp, stallErr, dto.GridApplyUnknown, dto.ErrCommitOutcomeUnknown)
			if stallResp.Error.RetrySafe {
				t.Fatalf("expected RetrySafe=false on canceled hung COMMIT after bytes sent, got %+v", stallResp.Error)
			}

			// Hung ROLLBACK bounded by rollback ctx deadline:
			rbLease, err := stack.sessMgr.AcquireOperation(ctx, proxyConn.ID, "sqlm_write_test", nil)
			if err != nil {
				t.Fatalf("acquire op for rollback stall test: %v", err)
			}
			rbTx, err := rbLease.Conn().(driver.TableWriteStarter).BeginTableWrite(rbLease.Context(), driver.WriteTarget{
				Database: "sqlm_write_test",
				Table:    tblSwap,
			}, false)
			if err != nil {
				rbLease.Release()
				t.Fatalf("BeginTableWrite for rollback stall test: %v", err)
			}
			px.ArmNextRollbackStall()
			rbShortCtx, rbCancel := context.WithTimeout(ctx, 200*time.Millisecond)
			rbStart := time.Now()
			rbErr := rbTx.Rollback(rbShortCtx)
			rbCancel()
			rbLease.Release()
			if !px.RollbackIntercepted() {
				t.Fatalf("expected proxy to intercept ROLLBACK frame before timeout")
			}
			if px.StallTimedOut() {
				t.Fatalf("proxy watchdog fired after 3s: hung MySQL ROLLBACK failed to respect ctx deadline")
			}
			if rbErr == nil {
				t.Fatalf("expected hung ROLLBACK to fail with deadline timeout, got nil")
			}
			if elapsed := time.Since(rbStart); elapsed > 2*time.Second {
				t.Fatalf("hung MySQL ROLLBACK did not respect ctx timeout: took %v", elapsed)
			}

			// 9c. MySQL/MariaDB Rollback(canceledCtx) leaves tx retryable AND Commit(canceledCtx) rolls back
			//     releasing InnoDB row locks immediately while the lease stays open!
			lockLease, err := stack.sessMgr.AcquireOperation(ctx, conn.ID, "sqlm_write_test", nil)
			if err != nil {
				t.Fatalf("acquire op for mysql tx cancel-cleanup test: %v", err)
			}
			defer lockLease.Release()
			canceledCtx, cancelFn := context.WithCancel(ctx)
			cancelFn()

			txRetryRB, err := lockLease.Conn().(driver.TableWriteStarter).BeginTableWrite(lockLease.Context(), driver.WriteTarget{
				Database: "sqlm_write_test",
				Table:    tblSwap,
			}, false)
			if err != nil {
				t.Fatalf("BeginTableWrite for Rollback retry: %v", err)
			}
			if _, err := txRetryRB.Exec(ctx, driver.BoundStatement{
				SQL:  fmt.Sprintf("UPDATE `%s` SET code = 'locked_rb' WHERE id = 1", tblSwap),
				Args: nil,
			}); err != nil {
				t.Fatalf("Exec inside txRetryRB: %v", err)
			}
			if err := txRetryRB.Rollback(canceledCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected MySQL Rollback(canceledCtx) to return context.Canceled, got %v", err)
			}
			// Retry with valid ctx MUST actually roll back (not silently return nil due to premature done=true).
			if err := txRetryRB.Rollback(ctx); err != nil {
				t.Fatalf("retry MySQL Rollback(ctx) failed: %v", err)
			}
			// Prove row id=1 lock is truly released while lockLease is STILL open!
			probeCtx1, probeCancel1 := context.WithTimeout(ctx, 2*time.Second)
			_, err = adminDB.ExecContext(probeCtx1, fmt.Sprintf("UPDATE `%s` SET code = 'a' WHERE id = 1", tblSwap))
			probeCancel1()
			if err != nil {
				t.Fatalf("row id=1 still locked after retry Rollback(ctx) while lease open: %v", err)
			}

			// Pre-canceled Commit(canceledCtx) MUST roll back row lock and return NotCommitted while lease stays open!
			txPreCancelCommit, err := lockLease.Conn().(driver.TableWriteStarter).BeginTableWrite(lockLease.Context(), driver.WriteTarget{
				Database: "sqlm_write_test",
				Table:    tblSwap,
			}, false)
			if err != nil {
				t.Fatalf("BeginTableWrite for pre-canceled Commit: %v", err)
			}
			if _, err := txPreCancelCommit.Exec(ctx, driver.BoundStatement{
				SQL: fmt.Sprintf("UPDATE `%s` SET code = 'locked_commit' WHERE id = 1", tblSwap),
			}); err != nil {
				t.Fatalf("Exec inside txPreCancelCommit: %v", err)
			}
			preCancelRes := txPreCancelCommit.Commit(canceledCtx)
			if preCancelRes.Outcome != driver.CommitOutcomeNotCommitted {
				t.Fatalf("expected MySQL pre-canceled Commit to return NotCommitted, got %+v", preCancelRes)
			}
			probeCtx2, probeCancel2 := context.WithTimeout(ctx, 2*time.Second)
			_, err = adminDB.ExecContext(probeCtx2, fmt.Sprintf("UPDATE `%s` SET code = 'a' WHERE id = 1", tblSwap))
			probeCancel2()
			if err != nil {
				t.Fatalf("row id=1 still locked after pre-canceled Commit while lease open: %v", err)
			}

			// 10. SSH + TLS grid write + SSH tunnel drop on COMMIT -> Unknown (MySQL 8.4).
			if target.engine == dto.EngineMySQL {
				sshSrv := startForwardingSSHServer(t, "s3cr3t", map[string]string{
					fmt.Sprintf("%s:%d", target.remoteAliasHost, target.remoteAliasPort): net.JoinHostPort(px.host, strconv.Itoa(px.port)),
				})
				sshTLSConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
					Name:              target.name + " SSH+TLS",
					Driver:            target.engine,
					EnvColor:          "green",
					Password:          target.rwPass,
					UpdatePassword:    true,
					SSHPassword:       "s3cr3t",
					UpdateSSHPassword: true,
					Params: dto.ConnectionParams{
						Host:            target.remoteAliasHost,
						Port:            target.remoteAliasPort,
						Username:        target.rwUser,
						DefaultDatabase: "sqlm_write_test",
						TLS: dto.TLSConfig{
							Mode:       "verify-ca",
							CACertPath: filepath.Join(certDir, "ca.crt"),
						},
						SSH: &dto.SSHConfig{
							Enabled:        true,
							Host:           sshSrv.host,
							Port:           sshSrv.port,
							Username:       "ops",
							AuthMethod:     "password",
							SaveCredential: true,
						},
					},
				})
				if err != nil {
					t.Fatalf("save ssh+tls conn: %v", err)
				}
				if err := stack.connSvc.TrustSSHHostKey(ctx, tunnel.NormalizeHostPort(sshSrv.host, sshSrv.port), sshSrv.algorithm, sshSrv.fingerprint); err != nil {
					t.Fatalf("trust ssh host key: %v", err)
				}
				prevSSH, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: sshTLSConn.ID, Database: "sqlm_write_test", Table: tblSwap,
					Inserts: []dto.GridRowInsert{{
						RowKey: "ssh-tls-1",
						Values: map[string]dto.NewCellValue{
							"id":   {Mode: dto.CellInputLiteral, Text: "101"},
							"code": {Mode: dto.CellInputLiteral, Text: "via_ssh_tls"},
						},
					}},
				})
				if err != nil {
					t.Fatalf("preview ssh+tls: %v", err)
				}
				resSSH, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: sshTLSConn.ID, PlanID: prevSSH.PlanID})
				if err != nil || resSSH.Outcome != dto.GridApplyCommitted {
					t.Fatalf("apply ssh+tls failed: resp=%+v err=%v", resSSH, err)
				}

				// Deterministic SSH tunnel kill on COMMIT -> GridApplyUnknown (RetrySafe=false).
				sshPlainConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
					Name:              target.name + " SSH Drop",
					Driver:            target.engine,
					EnvColor:          "green",
					Password:          target.rwPass,
					UpdatePassword:    true,
					SSHPassword:       "s3cr3t",
					UpdateSSHPassword: true,
					Params: dto.ConnectionParams{
						Host:            target.remoteAliasHost,
						Port:            target.remoteAliasPort,
						Username:        target.rwUser,
						DefaultDatabase: "sqlm_write_test",
						SSH: &dto.SSHConfig{
							Enabled:        true,
							Host:           sshSrv.host,
							Port:           sshSrv.port,
							Username:       "ops",
							AuthMethod:     "password",
							SaveCredential: true,
						},
					},
				})
				if err != nil {
					t.Fatalf("save ssh drop conn: %v", err)
				}
				prevSSHDrop, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
					ConnectionID: sshPlainConn.ID, Database: "sqlm_write_test", Table: tblSwap,
					Inserts: []dto.GridRowInsert{{
						RowKey: "ssh-drop-1",
						Values: map[string]dto.NewCellValue{
							"id":   {Mode: dto.CellInputLiteral, Text: "102"},
							"code": {Mode: dto.CellInputLiteral, Text: "via_ssh_drop"},
						},
					}},
				})
				if err != nil {
					t.Fatalf("preview ssh drop: %v", err)
				}
				px.ArmNextCommitStall(func() { sshSrv.KillAllConnections() })
				sshDropResp, sshDropErr := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
					ConnectionID: sshPlainConn.ID,
					PlanID:       prevSSHDrop.PlanID,
				})
				if px.StallTimedOut() {
					t.Fatalf("proxy watchdog fired after 3s: SSH tunnel loss failed to unblock Apply")
				}
				assertApplyOutcome(t, sshDropResp, sshDropErr, dto.GridApplyUnknown, dto.ErrCommitOutcomeUnknown)
				if sshDropResp.Error.RetrySafe {
					t.Fatalf("expected RetrySafe=false on MySQL SSH tunnel drop during COMMIT, got %+v", sshDropResp.Error)
				}
			}
		})
	}
}

func TestRealDBGridWrite_Postgres16(t *testing.T) {
	certDir := requireRealDBsAndCerts(t)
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
	// Register Close FIRST so LIFO t.Cleanup executes DROP SCHEMA BEFORE closing adminConn!
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	schemaName := "gw_pg_" + suffix
	t.Cleanup(func() {
		if _, derr := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName)); derr != nil {
			t.Errorf("cleanup DROP SCHEMA %s failed: %v", schemaName, derr)
		}
	})

	// Create isolated schema with INCLUDE keys, partial/expression unique indexes, json/jsonb,
	// non-deterministic ICU collation, IDENTITY ALWAYS/BY DEFAULT, STORED generated col,
	// DEFERRABLE unique constraint, BEFORE INSERT RETURN NULL trigger, and DEFERRABLE sleep trigger.
	setupSQLs := []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, schemaName),
		fmt.Sprintf(`CREATE COLLATION %s.ci_icu (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.audit_cnt (cnt INT NOT NULL)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.audit_cnt VALUES (0)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.t_main (
			id BIGINT GENERATED ALWAYS AS IDENTITY,
			extra TEXT NOT NULL DEFAULT 'inc',
			ci_name TEXT COLLATE %s.ci_icu NULL,
			bp_code CHAR(4) COLLATE %s.ci_icu NULL,
			j_raw JSON NULL,
			j_bin JSONB NULL,
			amt NUMERIC(38,10) NULL,
			s_gen TEXT GENERATED ALWAYS AS (COALESCE(extra, '') || '_gen') STORED,
			CONSTRAINT pk_t_main PRIMARY KEY (id) INCLUDE (extra)
		)`, schemaName, schemaName, schemaName),
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s.fn_audit() RETURNS trigger AS $$
			BEGIN UPDATE %s.audit_cnt SET cnt = cnt + 1; RETURN NEW; END;
		$$ LANGUAGE plpgsql`, schemaName, schemaName),
		fmt.Sprintf(`CREATE TRIGGER trg_main_upd AFTER UPDATE ON %s.t_main FOR EACH ROW EXECUTE FUNCTION %s.fn_audit()`, schemaName, schemaName),
		fmt.Sprintf(`INSERT INTO %s.t_main (extra, ci_name, bp_code, j_raw, j_bin, amt) VALUES
			('e1', 'Alice', 'A', '{"a": 1, "b": 2}', '{"x":1}', 1234567890123456789012345678.1234567890)`, schemaName),

		fmt.Sprintf(`CREATE TABLE %s.t_uniq_inc (
			code TEXT NOT NULL,
			extra TEXT NULL,
			val TEXT NULL
		)`, schemaName),
		fmt.Sprintf(`CREATE UNIQUE INDEX uq_code_inc ON %s.t_uniq_inc (code) INCLUDE (extra)`, schemaName),

		fmt.Sprintf(`CREATE TABLE %s.t_partial_expr (
			code TEXT NOT NULL,
			active BOOLEAN NOT NULL DEFAULT true,
			val TEXT NULL
		)`, schemaName),
		fmt.Sprintf(`CREATE UNIQUE INDEX uq_partial ON %s.t_partial_expr (code) WHERE active`, schemaName),
		fmt.Sprintf(`CREATE UNIQUE INDEX uq_expr ON %s.t_partial_expr ((lower(code)))`, schemaName),

		fmt.Sprintf(`CREATE TABLE %s.t_deferred (
			id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
			code TEXT NOT NULL,
			CONSTRAINT uq_def_code UNIQUE (code) DEFERRABLE INITIALLY DEFERRED
		)`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.t_deferred (code) VALUES ('dup_key')`, schemaName),

		// Table with BEFORE INSERT trigger returning NULL when tag = 'skip_me' (0 affected rows).
		fmt.Sprintf(`CREATE TABLE %s.t_skip_insert (
			id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
			tag TEXT NOT NULL
		)`, schemaName),
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s.fn_skip_insert() RETURNS trigger AS $$
			BEGIN IF NEW.tag = 'skip_me' THEN RETURN NULL; END IF; RETURN NEW; END;
		$$ LANGUAGE plpgsql`, schemaName),
		fmt.Sprintf(`CREATE TRIGGER trg_skip_insert BEFORE INSERT ON %s.t_skip_insert
			FOR EACH ROW EXECUTE FUNCTION %s.fn_skip_insert()`, schemaName, schemaName),

		// Table with DEFERRABLE INITIALLY DEFERRED trigger that pauses 1.5s inside COMMIT
		// so the test can deterministically drop the encrypted SSH+mTLS tunnel mid-COMMIT!
		fmt.Sprintf(`CREATE TABLE %s.t_slow_commit (
			id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
			tag TEXT NOT NULL
		)`, schemaName),
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s.fn_slow_commit() RETURNS trigger AS $$
			BEGIN PERFORM pg_sleep(1.5); RETURN NEW; END;
		$$ LANGUAGE plpgsql`, schemaName),
		fmt.Sprintf(`CREATE CONSTRAINT TRIGGER trg_slow_commit AFTER INSERT ON %s.t_slow_commit
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION %s.fn_slow_commit()`, schemaName, schemaName),

		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s TO sqlm_rw, sqlm_mtls`, schemaName),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO sqlm_rw, sqlm_mtls`, schemaName),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA %s TO sqlm_rw, sqlm_mtls`, schemaName),
	}
	for _, q := range setupSQLs {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg setup %q failed: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 Write",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save pg conn: %v", err)
	}

	// 1. Verify PRIMARY KEY (...) INCLUDE (extra), UNIQUE (...) INCLUDE (extra), and partial/expression exclusions.
	mainDetail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_demo", schemaName, "t_main")
	if err != nil {
		t.Fatalf("GetTableDetail t_main: %v", err)
	}
	if mainDetail.Editability.RowIdentity != dto.RowIdentityPrimaryKey || len(mainDetail.Editability.KeyColumns) != 1 || mainDetail.Editability.KeyColumns[0] != "id" {
		t.Fatalf("expected PK KeyColumns=[id] excluding INCLUDE(extra), got %+v", mainDetail.Editability)
	}
	colMap := make(map[string]dto.ColumnDetail, len(mainDetail.Columns))
	for _, c := range mainDetail.Columns {
		colMap[c.Name] = c
	}
	if colMap["id"].IdentityKind != "always" || colMap["id"].Insertable || colMap["id"].Updatable {
		t.Fatalf("IDENTITY ALWAYS metadata mismatch: %+v", colMap["id"])
	}
	if colMap["s_gen"].GeneratedKind != "stored" || colMap["s_gen"].Insertable || colMap["s_gen"].Updatable {
		t.Fatalf("STORED generated metadata mismatch: %+v", colMap["s_gen"])
	}

	uniqIncDetail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_demo", schemaName, "t_uniq_inc")
	if err != nil {
		t.Fatalf("GetTableDetail t_uniq_inc: %v", err)
	}
	if uniqIncDetail.Editability.RowIdentity != dto.RowIdentityUniqueNotNull || len(uniqIncDetail.Editability.KeyColumns) != 1 || uniqIncDetail.Editability.KeyColumns[0] != "code" {
		t.Fatalf("expected UNIQUE NOT NULL KeyColumns=[code] excluding INCLUDE(extra), got %+v", uniqIncDetail.Editability)
	}

	partExprDetail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_demo", schemaName, "t_partial_expr")
	if err != nil {
		t.Fatalf("GetTableDetail t_partial_expr: %v", err)
	}
	if partExprDetail.Editability.RowIdentity != dto.RowIdentityNone {
		t.Fatalf("partial and expression unique indexes MUST NOT qualify as stable key, got %+v", partExprDetail.Editability)
	}

	pgTableID := func(connID, tbl string) *dto.TableIdentity {
		b, berr := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
			ConnectionID: connID, Database: "sqlm_demo", Schema: schemaName, Table: tbl, Page: 1, PageSize: 5,
		})
		if berr != nil {
			t.Fatalf("BrowseTable(%s) for TableIdentity failed: %v", tbl, berr)
		}
		if b.TableIdentity == nil || b.TableIdentity.DatabaseOID == 0 || b.TableIdentity.SchemaOID == 0 || b.TableIdentity.RelationOID == 0 {
			t.Fatalf("expected complete TableIdentity for %s, got %+v", tbl, b.TableIdentity)
		}
		return b.TableIdentity
	}
	mainID := pgTableID(conn.ID, "t_main")

	_, err = stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: mainID,
		Inserts:       []dto.GridRowInsert{{RowKey: "bad-id", Values: map[string]dto.NewCellValue{"id": {Mode: dto.CellInputLiteral, Text: "99"}}}},
	})
	assertErrCode(t, err, dto.ErrInvalidArgument)

	_, err = stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: mainID,
		Inserts:       []dto.GridRowInsert{{RowKey: "bad-gen", Values: map[string]dto.NewCellValue{"s_gen": {Mode: dto.CellInputLiteral, Text: "x"}}}},
	})
	assertErrCode(t, err, dto.ErrInvalidArgument)

	// 2. Verify json (::text), jsonb (= $n::jsonb), No-op trigger, and non-deterministic ICU collation conflict.
	browse, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main", Page: 1, PageSize: 20,
	})
	if err != nil || len(browse.Rows) != 1 {
		t.Fatalf("BrowseTable t_main: err=%v rows=%d", err, len(browse.Rows))
	}
	idxOf := make(map[string]int, len(browse.Columns))
	for i, c := range browse.Columns {
		idxOf[c.Name] = i
	}
	if browse.Columns[idxOf["j_raw"]].DatabaseType != "JSON" || browse.Columns[idxOf["j_bin"]].DatabaseType != "JSONB" {
		t.Fatalf("expected distinct JSON vs JSONB DatabaseType, got %s / %s",
			browse.Columns[idxOf["j_raw"]].DatabaseType, browse.Columns[idxOf["j_bin"]].DatabaseType)
	}
	r0 := browse.Rows[0]
	key1 := map[string]dto.OriginalCellValue{"id": cellToOrig(r0[idxOf["id"]])}

	prevNoop, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: browse.TableIdentity,
		Updates: []dto.GridRowUpdate{{
			RowKey:         "pg-noop",
			KeyValues:      key1,
			OriginalValues: map[string]dto.OriginalCellValue{"ci_name": cellToOrig(r0[idxOf["ci_name"]])},
			NewValues:      map[string]dto.NewCellValue{"ci_name": {Mode: dto.CellInputLiteral, Text: r0[idxOf["ci_name"]].Text}},
		}},
	})
	if err != nil || len(prevNoop.Steps) != 0 {
		t.Fatalf("expected 0 steps for PG no-op, got %d err=%v", len(prevNoop.Steps), err)
	}
	_, _ = stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevNoop.PlanID})
	var pgTrgCnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT cnt FROM %s.audit_cnt`, schemaName)).Scan(&pgTrgCnt); err != nil {
		t.Fatalf("query PG audit_cnt: %v", err)
	}
	if pgTrgCnt != 0 {
		t.Fatalf("expected PG trigger count == 0 on no-op, got %d", pgTrgCnt)
	}

	prevJSON, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: browse.TableIdentity,
		Updates: []dto.GridRowUpdate{{
			RowKey:    "pg-json-ok",
			KeyValues: key1,
			OriginalValues: map[string]dto.OriginalCellValue{
				"j_raw": cellToOrig(r0[idxOf["j_raw"]]),
				"j_bin": cellToOrig(r0[idxOf["j_bin"]]),
			},
			NewValues: map[string]dto.NewCellValue{
				"j_raw": {Mode: dto.CellInputLiteral, Text: `{"a":2}`},
				"j_bin": {Mode: dto.CellInputLiteral, Text: `{"x":2}`},
			},
		}},
	})
	if err != nil {
		t.Fatalf("preview json/jsonb update: %v", err)
	}
	resJSON, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevJSON.PlanID})
	if err != nil || resJSON.Outcome != dto.GridApplyCommitted {
		t.Fatalf("apply json/jsonb update failed: resp=%+v err=%v", resJSON, err)
	}

	prevICU, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: browse.TableIdentity,
		Updates: []dto.GridRowUpdate{{
			RowKey:         "pg-icu-conflict",
			KeyValues:      key1,
			OriginalValues: map[string]dto.OriginalCellValue{"ci_name": {Kind: dto.KindString, Text: "Alice"}},
			NewValues:      map[string]dto.NewCellValue{"ci_name": {Mode: dto.CellInputLiteral, Text: "Alicia"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview ICU update: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`UPDATE %s.t_main SET ci_name = 'alice' WHERE id = 1`, schemaName)); err != nil {
		t.Fatalf("concurrent PG ICU update: %v", err)
	}
	respICU, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevICU.PlanID})
	assertApplyOutcome(t, respICU, err, dto.GridApplyNotCommitted, dto.ErrConcurrencyConflict)
	if respICU.ConflictRowKey != "pg-icu-conflict" {
		t.Fatalf("expected ConflictRowKey=pg-icu-conflict, got %q", respICU.ConflictRowKey)
	}

	// 2a. Non-deterministic CHAR(4) (bpchar) stores trailing spaces ("A   "):
	//     updating unchanged "A   " -> "B" MUST NOT false-conflict, while concurrent "B" -> "b" MUST conflict.
	if gotBP := r0[idxOf["bp_code"]].Text; gotBP != "A   " {
		t.Fatalf("expected BrowseTable bp_code CHAR(4) padded value %q, got %q", "A   ", gotBP)
	}
	prevBPOK, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: browse.TableIdentity,
		Updates: []dto.GridRowUpdate{{
			RowKey:         "pg-bpchar-ok",
			KeyValues:      key1,
			OriginalValues: map[string]dto.OriginalCellValue{"bp_code": cellToOrig(r0[idxOf["bp_code"]])},
			NewValues:      map[string]dto.NewCellValue{"bp_code": {Mode: dto.CellInputLiteral, Text: "B"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview bp_code update: %v", err)
	}
	resBPOK, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevBPOK.PlanID})
	if err != nil || resBPOK.Outcome != dto.GridApplyCommitted || resBPOK.AppliedCount != 1 {
		t.Fatalf("non-deterministic CHAR(4) padded update MUST NOT false-conflict, got resp=%+v err=%v", resBPOK, err)
	}

	prevBPConflict, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_main",
		TableIdentity: browse.TableIdentity,
		Updates: []dto.GridRowUpdate{{
			RowKey:         "pg-bpchar-conflict",
			KeyValues:      key1,
			OriginalValues: map[string]dto.OriginalCellValue{"bp_code": {Kind: dto.KindString, Text: "B   "}},
			NewValues:      map[string]dto.NewCellValue{"bp_code": {Mode: dto.CellInputLiteral, Text: "C"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview bp_code conflict: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`UPDATE %s.t_main SET bp_code = 'b' WHERE id = 1`, schemaName)); err != nil {
		t.Fatalf("concurrent PG bp_code case update: %v", err)
	}
	respBPConflict, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevBPConflict.PlanID})
	assertApplyOutcome(t, respBPConflict, err, dto.GridApplyNotCommitted, dto.ErrConcurrencyConflict)
	if respBPConflict.ConflictRowKey != "pg-bpchar-conflict" {
		t.Fatalf("expected ConflictRowKey=pg-bpchar-conflict, got %q", respBPConflict.ConflictRowKey)
	}

	// 2b. BEFORE INSERT trigger returning NULL (AffectedRows == 0) MUST roll back the entire batch!
	prevSkip, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_skip_insert",
		TableIdentity: pgTableID(conn.ID, "t_skip_insert"),
		Inserts: []dto.GridRowInsert{
			{RowKey: "ins-keep", Values: map[string]dto.NewCellValue{"tag": {Mode: dto.CellInputLiteral, Text: "keep_me"}}},
			{RowKey: "ins-skip", Values: map[string]dto.NewCellValue{"tag": {Mode: dto.CellInputLiteral, Text: "skip_me"}}},
		},
	})
	if err != nil {
		t.Fatalf("preview skip insert: %v", err)
	}
	respSkip, errSkip := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevSkip.PlanID})
	assertApplyOutcome(t, respSkip, errSkip, dto.GridApplyNotCommitted, dto.ErrTxAborted)
	if respSkip.ConflictRowKey != "ins-skip" {
		t.Fatalf("expected ConflictRowKey=ins-skip, got %q", respSkip.ConflictRowKey)
	}
	var skipTblCnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.t_skip_insert`, schemaName)).Scan(&skipTblCnt); err != nil {
		t.Fatalf("query t_skip_insert count: %v", err)
	}
	if skipTblCnt != 0 {
		t.Fatalf("expected entire batch rolled back (0 rows) when BEFORE INSERT trigger skipped row 2, got %d rows", skipTblCnt)
	}

	// 3. DEFERRABLE INITIALLY DEFERRED unique constraint fires AT COMMIT -> NotCommitted (NOT Unknown!).
	deferredID := pgTableID(conn.ID, "t_deferred")
	prevDef, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_deferred",
		TableIdentity: deferredID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "def-1",
			Values: map[string]dto.NewCellValue{
				"id":   {Mode: dto.CellInputLiteral, Text: "2"},
				"code": {Mode: dto.CellInputLiteral, Text: "dup_key"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("preview deferred insert: %v", err)
	}
	resDef, errDef := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevDef.PlanID})
	assertApplyOutcome(t, resDef, errDef, dto.GridApplyNotCommitted, "")
	if resDef.Error == nil || resDef.Error.Code == dto.ErrCommitOutcomeUnknown ||
		!strings.Contains(resDef.Error.Error(), "23505") || !strings.Contains(resDef.Error.Error(), "uq_def_code") {
		t.Fatalf("DEFERRABLE constraint violation MUST be NotCommitted with SQLSTATE 23505 (uq_def_code), got %+v", resDef)
	}

	// 3b. Legacy INHERITS parent MUST NOT grant PK/UNIQUE row identity (parent + child can share id=7),
	//     while declarative PARTITION BY RANGE tables MUST remain writable with RowIdentityPrimaryKey!
	inheritSetup := []string{
		fmt.Sprintf(`CREATE TABLE %s.t_inherit_parent (id INT PRIMARY KEY, val TEXT)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.t_inherit_child () INHERITS (%s.t_inherit_parent)`, schemaName, schemaName),
		fmt.Sprintf(`INSERT INTO %s.t_inherit_parent (id, val) VALUES (7, 'parent_row')`, schemaName),
		fmt.Sprintf(`INSERT INTO %s.t_inherit_child (id, val) VALUES (7, 'child_row')`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.t_part_parent (id INT PRIMARY KEY, val TEXT) PARTITION BY RANGE (id)`, schemaName),
		fmt.Sprintf(`CREATE TABLE %s.t_part_p1 PARTITION OF %s.t_part_parent FOR VALUES FROM (1) TO (100)`, schemaName, schemaName),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO sqlm_rw, sqlm_mtls`, schemaName),
	}
	for _, q := range inheritSetup {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg inherit/partition setup %q failed: %v", q, err)
		}
	}

	inhDetail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_demo", schemaName, "t_inherit_parent")
	if err != nil {
		t.Fatalf("GetTableDetail t_inherit_parent: %v", err)
	}
	if inhDetail.Editability.RowIdentity != dto.RowIdentityNone {
		t.Fatalf("legacy INHERITS parent MUST have RowIdentityNone, got %+v", inhDetail.Editability)
	}
	_, err = stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_inherit_parent",
		TableIdentity: pgTableID(conn.ID, "t_inherit_parent"),
		Deletes: []dto.GridRowDelete{{
			RowKey:    "inh-del",
			KeyValues: map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "7"}},
		}},
	})
	assertErrCode(t, err, dto.ErrRowNotIdentifiable)

	partDetail, err := stack.schemaSvc.GetTableDetail(ctx, conn.ID, "sqlm_demo", schemaName, "t_part_parent")
	if err != nil {
		t.Fatalf("GetTableDetail t_part_parent: %v", err)
	}
	if !partDetail.Editability.CanWrite || partDetail.Editability.RowIdentity != dto.RowIdentityPrimaryKey ||
		len(partDetail.Editability.KeyColumns) != 1 || partDetail.Editability.KeyColumns[0] != "id" {
		t.Fatalf("declarative PARTITION BY parent MUST retain RowIdentityPrimaryKey, got %+v", partDetail.Editability)
	}
	partID := pgTableID(conn.ID, "t_part_parent")
	prevPartIns, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_part_parent",
		TableIdentity: partID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "part-ins",
			Values: map[string]dto.NewCellValue{
				"id":  {Mode: dto.CellInputLiteral, Text: "10"},
				"val": {Mode: dto.CellInputLiteral, Text: "p1_v1"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("preview partitioned insert: %v", err)
	}
	resPartIns, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevPartIns.PlanID})
	if err != nil || resPartIns.Outcome != dto.GridApplyCommitted || resPartIns.AppliedCount != 1 {
		t.Fatalf("apply partitioned insert failed: resp=%+v err=%v", resPartIns, err)
	}
	prevPartUpd, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_part_parent",
		TableIdentity: partID,
		Updates: []dto.GridRowUpdate{{
			RowKey:         "part-upd",
			KeyValues:      map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "10"}},
			OriginalValues: map[string]dto.OriginalCellValue{"val": {Kind: dto.KindString, Text: "p1_v1"}},
			NewValues:      map[string]dto.NewCellValue{"val": {Mode: dto.CellInputLiteral, Text: "p1_v2"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview partitioned update: %v", err)
	}
	resPartUpd, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevPartUpd.PlanID})
	if err != nil || resPartUpd.Outcome != dto.GridApplyCommitted || resPartUpd.AppliedCount != 1 {
		t.Fatalf("apply partitioned update failed: resp=%+v err=%v", resPartUpd, err)
	}

	// 4. SSH + mTLS end-to-end: challenge retry reusing planID + saveSecret without bumping configVer +
	//    exact-once INSERT + deterministic mid-COMMIT SSH+mTLS tunnel drop -> Unknown!
	px := startCommitDropProxy(t, net.JoinHostPort(pgTarget.host, strconv.Itoa(pgTarget.port)), dto.EnginePostgres)
	sshSrv := startForwardingSSHServer(t, "pg-ssh-pw", map[string]string{
		"db.hesper.test:5432": net.JoinHostPort(px.host, strconv.Itoa(px.port)),
	})

	sshConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:           "PG16 SSH+mTLS",
		Driver:         dto.EnginePostgres,
		EnvColor:       "green",
		Password:       pgTarget.mtlsPass,
		UpdatePassword: true,
		Params: dto.ConnectionParams{
			Host:            "db.hesper.test",
			Port:            5432,
			Username:        pgTarget.mtlsUser,
			DefaultDatabase: "sqlm_demo",
			TLS: dto.TLSConfig{
				Mode:       "verify-full",
				CACertPath: filepath.Join(certDir, "ca.crt"),
				CertPath:   filepath.Join(certDir, "client.crt"),
				KeyPath:    filepath.Join(certDir, "client.key"),
			},
			SSH: &dto.SSHConfig{
				Enabled:        true,
				Host:           sshSrv.host,
				Port:           sshSrv.port,
				Username:       "ops",
				AuthMethod:     "password",
				SaveCredential: false,
			},
		},
	})
	if err != nil {
		t.Fatalf("save pg ssh+mtls conn: %v", err)
	}
	if err := stack.connSvc.TrustSSHHostKey(ctx, tunnel.NormalizeHostPort(sshSrv.host, sshSrv.port), sshSrv.algorithm, sshSrv.fingerprint); err != nil {
		t.Fatalf("trust ssh host key: %v", err)
	}

	prevSSH, err := stack.changeSvc.PreviewGridChangesWithSSHSecret(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: sshConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_deferred",
		TableIdentity: deferredID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ssh-ins-1",
			Values: map[string]dto.NewCellValue{
				"code": {Mode: dto.CellInputLiteral, Text: "ssh_once_only"},
			},
		}},
	}, "pg-ssh-pw", false)
	if err != nil {
		t.Fatalf("preview pg ssh+mtls: %v", err)
	}

	// Close ONLY the pooled SSH tunnel (LifecycleEpoch unchanged) so Apply hits SSHAuthPrompt via error channel.
	stack.tunnelMgr.CloseConnection(sshConn.ID)

	_, errPrompt := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: sshConn.ID,
		PlanID:       prevSSH.PlanID,
	})
	var aePrompt *dto.AppError
	if !errors.As(errPrompt, &aePrompt) || aePrompt.Code != dto.ErrAuthFailed || aePrompt.SSHAuthPrompt == nil || !aePrompt.RetrySafe {
		t.Fatalf("expected ErrAuthFailed + SSHAuthPrompt (RetrySafe=true) on unauthenticated SSH Apply, got %v", errPrompt)
	}

	applySSH, err := stack.changeSvc.ApplyGridChangesWithSSHSecret(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: sshConn.ID,
		PlanID:       prevSSH.PlanID,
	}, "pg-ssh-pw", true)
	if err != nil || applySSH.Outcome != dto.GridApplyCommitted || applySSH.AppliedCount != 1 {
		t.Fatalf("expected SSH challenge retry Apply to succeed, got resp=%+v err=%v", applySSH, err)
	}
	if !applySSH.CredentialSaved {
		t.Fatalf("expected CredentialSaved=true on saveSecret=true submission")
	}

	repeatSSH, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: sshConn.ID,
		PlanID:       prevSSH.PlanID,
	})
	if err != nil || repeatSSH.Outcome != dto.GridApplyCommitted || repeatSSH.AppliedCount != 1 {
		t.Fatalf("expected cached Committed on repeat Apply, got resp=%+v err=%v", repeatSSH, err)
	}
	var sshRowCnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.t_deferred WHERE code = 'ssh_once_only'`, schemaName)).Scan(&sshRowCnt); err != nil {
		t.Fatalf("query ssh_once_only count: %v", err)
	}
	if sshRowCnt != 1 {
		t.Fatalf("expected exactly 1 row inserted for ssh_once_only across challenge retry & repeat Apply, got %d", sshRowCnt)
	}

	// 5. Partial-response COMMIT drop on PG plaintext proxy -> GridApplyUnknown (RetrySafe=false).
	pgProxyConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 Proxy Drop",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            px.host,
			Port:            px.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save pg proxy conn: %v", err)
	}
	prevPGDrop, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: pgProxyConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_deferred",
		TableIdentity: deferredID,
		Inserts: []dto.GridRowInsert{{
			RowKey: "pg-drop-1",
			Values: map[string]dto.NewCellValue{"code": {Mode: dto.CellInputLiteral, Text: "pg_partial_drop"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview pg drop: %v", err)
	}
	px.ArmNextCommit()
	pgDropResp, pgDropErr := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: pgProxyConn.ID,
		PlanID:       prevPGDrop.PlanID,
	})
	assertApplyOutcome(t, pgDropResp, pgDropErr, dto.GridApplyUnknown, dto.ErrCommitOutcomeUnknown)
	if pgDropResp.Error.RetrySafe {
		t.Fatalf("expected RetrySafe=false on PG partial-response COMMIT drop, got %+v", pgDropResp.Error)
	}

	// 6. Real encrypted SSH + mTLS tunnel drop MID-COMMIT (deterministic via DEFERRABLE sleep constraint trigger)!
	prevSlow, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: sshConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "t_slow_commit",
		TableIdentity: pgTableID(conn.ID, "t_slow_commit"),
		Inserts: []dto.GridRowInsert{{
			RowKey: "pg-ssh-mtls-drop",
			Values: map[string]dto.NewCellValue{"tag": {Mode: dto.CellInputLiteral, Text: "mid_commit_drop"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview slow commit over ssh+mtls: %v", err)
	}

	donePoll := make(chan struct{})
	go func() {
		defer close(donePoll)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var active int
			_ = adminConn.QueryRow(context.Background(), `
				SELECT COUNT(*)
				FROM pg_stat_activity
				WHERE usename = 'sqlm_mtls'
				  AND state = 'active'
				  AND lower(trim(query)) LIKE 'commit%'`).Scan(&active)
			if active > 0 {
				sshSrv.KillAllConnections()
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
	}()

	slowResp, slowErr := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: sshConn.ID,
		PlanID:       prevSlow.PlanID,
	})
	<-donePoll
	assertApplyOutcome(t, slowResp, slowErr, dto.GridApplyUnknown, dto.ErrCommitOutcomeUnknown)
	if slowResp.Error.RetrySafe {
		t.Fatalf("expected RetrySafe=false on SSH+mTLS mid-COMMIT tunnel drop, got %+v", slowResp.Error)
	}
}

func TestCommitDropProxySplitReadFraming(t *testing.T) {
	// 1. MySQL COM_QUERY "COMMIT" fed 1 byte at a time MUST assemble into one exact frame.
	mysqlCommit := append([]byte{0x07, 0x00, 0x00, 0x00, 0x03}, []byte("COMMIT")...)
	var pending []byte
	var gotFrame []byte
	for i, b := range mysqlCommit {
		pending = append(pending, b)
		f, rest, ok := nextPlaintextFrame(dto.EngineMySQL, pending)
		if i < len(mysqlCommit)-1 && ok {
			t.Fatalf("expected incomplete MySQL frame at byte %d", i)
		}
		if i == len(mysqlCommit)-1 {
			if !ok || len(rest) != 0 {
				t.Fatalf("expected complete MySQL frame at last byte, ok=%v rest=%d", ok, len(rest))
			}
			gotFrame = f
		}
	}
	if cmd := extractWireSQLCommand(dto.EngineMySQL, gotFrame); cmd != "COMMIT" {
		t.Fatalf("expected MySQL command COMMIT, got %q", cmd)
	}

	// 2. PostgreSQL Simple Query 'Q' "commit\x00" fed 1 byte at a time MUST assemble cleanly.
	pgPayload := []byte("commit\x00")
	pgCommit := make([]byte, 5+len(pgPayload))
	pgCommit[0] = 'Q'
	binary.BigEndian.PutUint32(pgCommit[1:5], uint32(4+len(pgPayload)))
	copy(pgCommit[5:], pgPayload)

	pending = nil
	gotFrame = nil
	for i, b := range pgCommit {
		pending = append(pending, b)
		f, rest, ok := nextPlaintextFrame(dto.EnginePostgres, pending)
		if i < len(pgCommit)-1 && ok {
			t.Fatalf("expected incomplete PG frame at byte %d", i)
		}
		if i == len(pgCommit)-1 {
			if !ok || len(rest) != 0 {
				t.Fatalf("expected complete PG frame at last byte, ok=%v rest=%d", ok, len(rest))
			}
			gotFrame = f
		}
	}
	if cmd := extractWireSQLCommand(dto.EnginePostgres, gotFrame); !strings.EqualFold(cmd, "COMMIT") {
		t.Fatalf("expected PG command COMMIT, got %q", cmd)
	}

	// 3. End-to-end drop race test: fast local backend replies 8 bytes IMMEDIATELY upon receiving split COMMIT;
	//    client MUST receive strictly 1 partial byte followed by EOF/closed (never the full 8-byte reply!).
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake backend: %v", err)
	}
	defer backendLn.Close()
	go func() {
		sc, err := backendLn.Accept()
		if err != nil {
			return
		}
		defer sc.Close()
		buf := make([]byte, 64)
		got := 0
		for got < len(mysqlCommit) {
			n, rerr := sc.Read(buf[got:])
			if rerr != nil {
				return
			}
			got += n
		}
		_, _ = sc.Write([]byte{0x07, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x02})
	}()

	px := startCommitDropProxy(t, backendLn.Addr().String(), dto.EngineMySQL)
	px.SetRequireRealReply(true)
	px.ArmNextCommit()

	cli, err := net.DialTimeout("tcp", net.JoinHostPort(px.host, strconv.Itoa(px.port)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(3 * time.Second))

	// Split COMMIT across two TCP writes ("...COM" then "MIT").
	if _, err := cli.Write(mysqlCommit[:8]); err != nil {
		t.Fatalf("write first half: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := cli.Write(mysqlCommit[8:]); err != nil {
		t.Fatalf("write second half: %v", err)
	}

	reply := make([]byte, 16)
	totalRead := 0
	var lastErr error
	for {
		n, rerr := cli.Read(reply[totalRead:])
		totalRead += n
		if rerr != nil {
			lastErr = rerr
			break
		}
	}
	var ne net.Error
	if errors.As(lastErr, &ne) && ne.Timeout() {
		t.Fatalf("expected immediate disconnect after 1 partial byte, got read timeout: %v", lastErr)
	}
	if px.MissingBackendReply() {
		t.Fatalf("proxy timed out waiting for real backend reply before dropping connection")
	}
	if totalRead != 1 || reply[0] != 0x07 {
		t.Fatalf("expected exactly 1 partial response byte (0x07) before drop, got %d bytes (%x) err=%v", totalRead, reply[:totalRead], lastErr)
	}
}

func TestRealPG_GridWrite_RejectsSameNameSameStructureRecreatedTable(t *testing.T) {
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

	schemaName := "gw_oid_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() {
		_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName))
	})

	execAdmin := func(q string) {
		t.Helper()
		if _, e := adminConn.Exec(ctx, q); e != nil {
			t.Fatalf("admin exec %q: %v", q, e)
		}
	}
	recreateIdentical := func(recreateSchema bool) {
		if recreateSchema {
			execAdmin(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName))
			execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, schemaName))
			execAdmin(fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s TO sqlm_rw`, schemaName))
		} else {
			execAdmin(fmt.Sprintf(`DROP TABLE IF EXISTS %s.items`, schemaName))
		}
		execAdmin(fmt.Sprintf(`CREATE TABLE %s.items (id INT PRIMARY KEY, name TEXT NOT NULL)`, schemaName))
		execAdmin(fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO sqlm_rw`, schemaName))
	}

	recreateIdentical(true)
	execAdmin(fmt.Sprintf(`INSERT INTO %s.items (id, name) VALUES (1, 'old_row')`, schemaName))

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 OID Guard",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save pg conn: %v", err)
	}

	// 1. Browse original table -> response carries non-zero database/schema/relation OIDs.
	browse1, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "items", Page: 1, PageSize: 20,
	})
	if err != nil {
		t.Fatalf("BrowseTable original: %v", err)
	}
	if browse1.TableIdentity == nil || browse1.TableIdentity.DatabaseOID == 0 || browse1.TableIdentity.SchemaOID == 0 || browse1.TableIdentity.RelationOID == 0 {
		t.Fatalf("expected non-zero TableIdentity from PG BrowseTable, got %+v", browse1.TableIdentity)
	}

	// 2. Drop and recreate BOTH schema and identical table structure -> Preview of an INSERT-only draft
	//    carrying the original TableIdentity MUST fail with ErrSchemaChanged, leaving 0 rows in new table.
	recreateIdentical(true)
	_, err = stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID:  conn.ID,
		Database:      "sqlm_demo",
		Schema:        schemaName,
		Table:         "items",
		TableIdentity: browse1.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-old-draft",
			Values: map[string]dto.NewCellValue{
				"id":   {Mode: dto.CellInputLiteral, Text: "99"},
				"name": {Mode: dto.CellInputLiteral, Text: "old_draft_insert"},
			},
		}},
	})
	assertErrCode(t, err, dto.ErrSchemaChanged)

	// 3. Browse the newly recreated table, build a valid INSERT preview, THEN drop+recreate an identical
	//    table while the preview modal is open -> ApplyGridChanges MUST verify the locked relation OID
	//    inside the transaction, roll back, and return ErrSchemaChanged with 0 rows inserted!
	browse2, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "items", Page: 1, PageSize: 20,
	})
	if err != nil {
		t.Fatalf("BrowseTable recreated: %v", err)
	}
	if browse2.TableIdentity == nil || browse2.TableIdentity.RelationOID == browse1.TableIdentity.RelationOID || browse2.TableIdentity.SchemaOID == browse1.TableIdentity.SchemaOID {
		t.Fatalf("expected new schema/relation OIDs after recreate: old=%+v new=%+v", browse1.TableIdentity, browse2.TableIdentity)
	}

	prev2, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID:  conn.ID,
		Database:      "sqlm_demo",
		Schema:        schemaName,
		Table:         "items",
		TableIdentity: browse2.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-mid-preview",
			Values: map[string]dto.NewCellValue{
				"id":   {Mode: dto.CellInputLiteral, Text: "100"},
				"name": {Mode: dto.CellInputLiteral, Text: "sneaky_insert"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("PreviewGridChanges on fresh table failed: %v", err)
	}

	// Replace the table with an identical same-name, same-structure table before Apply!
	recreateIdentical(false)

	applyResp, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: conn.ID,
		PlanID:       prev2.PlanID,
	})
	if err != nil {
		t.Fatalf("ApplyGridChanges returned unexpected transport err: %v", err)
	}
	if applyResp.Outcome != dto.GridApplyNotCommitted || applyResp.Error == nil || applyResp.Error.Code != dto.ErrSchemaChanged {
		t.Fatalf("expected NotCommitted + ErrSchemaChanged on recreated same-structure table, got %+v", applyResp)
	}

	var cnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.items`, schemaName)).Scan(&cnt); err != nil {
		t.Fatalf("count new items: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("expected 0 rows in recreated table, got %d", cnt)
	}
}

func TestRealPG_SchemaVerification_PrefixFilter_And_OIDTracking(t *testing.T) {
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
	roleName := "hesper_sch_u_" + suffix
	rolePass := "sch_u_pw_" + suffix
	noUsageSch := "no_usage_" + suffix
	validSch := "valid_sch_" + suffix
	vanishSch := "vanish_sch_" + suffix
	pgSalesSch := "pgsales_" + suffix

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, noUsageSch))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, validSch))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, vanishSch))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, pgSalesSch))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`REVOKE ALL ON DATABASE sqlm_demo FROM %s`, roleName))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`REVOKE ALL ON SCHEMA public FROM %s`, roleName))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP ROLE IF EXISTS %s`, roleName))
	})

	execAdmin := func(q string) {
		t.Helper()
		if _, e := adminConn.Exec(ctx, q); e != nil {
			t.Fatalf("admin exec %q: %v", q, e)
		}
	}

	execAdmin(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, roleName, rolePass))
	execAdmin(fmt.Sprintf(`GRANT CONNECT ON DATABASE sqlm_demo TO %s`, roleName))
	execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, roleName))
	execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, noUsageSch))
	execAdmin(fmt.Sprintf(`REVOKE ALL ON SCHEMA %s FROM PUBLIC, %s`, noUsageSch, roleName))
	execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, validSch))
	execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, validSch, roleName))
	execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, vanishSch))
	execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, vanishSch, roleName))
	execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, pgSalesSch))
	execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, pgSalesSch, roleName))

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 Schema Verify",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: rolePass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        roleName,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save pg restricted conn: %v", err)
	}

	// 1. P2-5 + P2-3: ListSchemas & ListSchemaInfos MUST include 'pgsales_*' with non-zero OID and exclude pg_catalog / pg_toast / information_schema.
	infos1, err := stack.schemaSvc.ListSchemaInfos(ctx, conn.ID, "sqlm_demo")
	if err != nil {
		t.Fatalf("ListSchemaInfos: %v", err)
	}
	oidByName1 := map[string]uint32{}
	for _, info := range infos1 {
		if info.Name == "pg_catalog" || info.Name == "pg_toast" || info.Name == "information_schema" || strings.HasPrefix(info.Name, "pg_") {
			t.Fatalf("system schema %q must be excluded from ListSchemaInfos", info.Name)
		}
		oidByName1[info.Name] = info.OID
	}
	if oidByName1[pgSalesSch] == 0 {
		t.Fatalf("valid schema %q must be retained with non-zero OID, got %+v", pgSalesSch, infos1)
	}
	// Drop and recreate pgsales_* -> OID MUST change!
	execAdmin(fmt.Sprintf(`DROP SCHEMA %s`, pgSalesSch))
	execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, pgSalesSch))
	execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, pgSalesSch, roleName))
	infos2, err := stack.schemaSvc.ListSchemaInfos(ctx, conn.ID, "sqlm_demo")
	if err != nil {
		t.Fatalf("ListSchemaInfos after recreate: %v", err)
	}
	var pgSalesOID2 uint32
	for _, info := range infos2 {
		if info.Name == pgSalesSch {
			pgSalesOID2 = info.OID
		}
	}
	if pgSalesOID2 == 0 || pgSalesOID2 == oidByName1[pgSalesSch] {
		t.Fatalf("expected changed OID for recreated %q: old=%d new=%d", pgSalesSch, oidByName1[pgSalesSch], pgSalesOID2)
	}

	// 2. P1-2a: Explicit OpenTabSession on schema without USAGE privilege MUST fail (never silently bind to public!).
	_, err = stack.querySvc.OpenTabSession(ctx, "tab-no-usage", conn.ID, "sqlm_demo", noUsageSch)
	assertErrCode(t, err, dto.ErrSchemaChanged)

	// 3. P1-2b: Schema confirmed in catalog then dropped before OpenTabSession -> MUST fail.
	if oidByName1[vanishSch] == 0 {
		t.Fatalf("expected %q in initial schema list", vanishSch)
	}
	execAdmin(fmt.Sprintf(`DROP SCHEMA %s`, vanishSch))
	_, err = stack.querySvc.OpenTabSession(ctx, "tab-vanished", conn.ID, "sqlm_demo", vanishSch)
	assertErrCode(t, err, dto.ErrSchemaChanged)

	// 4. P1-2c: Open valid session on validSch, attempt SwitchTabSchema to noUsageSch -> MUST fail,
	//    restore original search_path, and keep the tab alive and usable on validSch!
	tabInfo, err := stack.querySvc.OpenTabSession(ctx, "tab-live", conn.ID, "sqlm_demo", validSch)
	if err != nil {
		t.Fatalf("OpenTabSession validSch: %v", err)
	}
	if tabInfo.CurrentSchema != validSch {
		t.Fatalf("expected CurrentSchema=%q, got %q", validSch, tabInfo.CurrentSchema)
	}

	_, err = stack.querySvc.SwitchTabSchema(ctx, "tab-live", noUsageSch)
	assertErrCode(t, err, dto.ErrSchemaChanged)

	execResp, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-live",
		ExecID:       "exec-verify-restored",
		ConnectionID: conn.ID,
		Database:     "sqlm_demo",
		Schema:       validSch,
		SQL:          "SELECT COALESCE(pg_catalog.current_schema(), '')",
		RunMode:      "all",
		PageSize:     10,
	})
	if err != nil || execResp.Error != nil || len(execResp.Statements) != 1 || execResp.Statements[0].Error != nil {
		t.Fatalf("expected tab-live to stay usable after failed switch: err=%v resp=%+v", err, execResp)
	}
	if execResp.CurrentSchema != validSch {
		t.Fatalf("expected restored CurrentSchema=%q, got %q", validSch, execResp.CurrentSchema)
	}
	if len(execResp.Statements[0].Rows) != 1 || execResp.Statements[0].Rows[0][0].Text != validSch {
		t.Fatalf("expected physical pg_catalog.current_schema()=%q, got %+v", validSch, execResp.Statements[0].Rows)
	}

	// 5. P2-2: Opening without explicit schema honors role's default search_path (validSch, NOT forced public!).
	execAdmin(fmt.Sprintf(`ALTER ROLE %s SET search_path TO %s, public`, roleName, validSch))
	defaultInfo, err := stack.querySvc.OpenTabSession(ctx, "tab-role-default", conn.ID, "sqlm_demo", "")
	if err != nil {
		t.Fatalf("OpenTabSession default: %v", err)
	}
	if defaultInfo.CurrentSchema != validSch {
		t.Fatalf("expected role default CurrentSchema=%q, got %q", validSch, defaultInfo.CurrentSchema)
	}

	// 6. P1-2d: Drop validSch while tab-live exists -> ReconnectTabSession targeting validSch MUST fail!
	execAdmin(fmt.Sprintf(`DROP SCHEMA %s`, validSch))
	_, err = stack.querySvc.ReconnectTabSession(ctx, "tab-live", "sqlm_demo", validSch)
	assertErrCode(t, err, dto.ErrSchemaChanged)
}

func TestRealPG_BrowseIdentityFail_EmptyTable_And_MissingIdentityPreview(t *testing.T) {
	ctx := context.Background()
	var pgTarget *realDBTarget
	for _, tgt := range realDBTargets() {
		if tgt.engine == dto.EnginePostgres {
			cp := tgt
			pgTarget = &cp
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}
	_ = requireRealDBsAndCerts(t)
	adminConn, err := pgx.Connect(ctx, fmt.Sprintf(
		"postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable",
		pgTarget.host, pgTarget.port,
	))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	defer adminConn.Close(ctx)

	sch := fmt.Sprintf("r7_p1_1_%d", time.Now().UnixNano()%1_000_000_000)
	defer func() {
		_, _ = adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sch))
	}()
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sch),
		fmt.Sprintf(`CREATE TABLE %s.empty_tbl (id INT PRIMARY KEY, name TEXT NOT NULL)`, sch),
		fmt.Sprintf(`CREATE TABLE %s.seeded_tbl (id INT PRIMARY KEY, name TEXT NOT NULL)`, sch),
		fmt.Sprintf(`INSERT INTO %s.seeded_tbl VALUES (1, 'v1')`, sch),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO sqlm_rw`, sch),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO sqlm_rw`, sch),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 P1-1",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	// 1. Normal empty table (0 rows) MUST return CanWrite=true and complete 3-OID TableIdentity via FieldDescriptions,
	//    and allow preview + commit of a pure INSERT draft!
	emptyBrowse, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sch, Table: "empty_tbl", Page: 1, PageSize: 20,
	})
	if err != nil {
		t.Fatalf("BrowseTable empty_tbl: %v", err)
	}
	if len(emptyBrowse.Rows) != 0 || !emptyBrowse.Editability.CanWrite {
		t.Fatalf("expected 0 rows & CanWrite=true on empty_tbl, got rows=%d edit=%+v", len(emptyBrowse.Rows), emptyBrowse.Editability)
	}
	if emptyBrowse.TableIdentity == nil || emptyBrowse.TableIdentity.DatabaseOID == 0 ||
		emptyBrowse.TableIdentity.SchemaOID == 0 || emptyBrowse.TableIdentity.RelationOID == 0 {
		t.Fatalf("expected complete 3-OID TableIdentity on empty PG table, got %+v", emptyBrowse.TableIdentity)
	}
	prevEmpty, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID:  conn.ID,
		Database:      "sqlm_demo",
		Schema:        sch,
		Table:         "empty_tbl",
		TableIdentity: emptyBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "ins-empty-1",
			Values: map[string]dto.NewCellValue{
				"id":   {Mode: dto.CellInputLiteral, Text: "10"},
				"name": {Mode: dto.CellInputLiteral, Text: "ok_empty"},
			},
		}},
	})
	if err != nil || prevEmpty.PlanID == "" {
		t.Fatalf("expected PreviewGridChanges on empty_tbl to succeed, got prev=%+v err=%v", prevEmpty, err)
	}
	resEmpty, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: conn.ID, PlanID: prevEmpty.PlanID})
	if err != nil || resEmpty.Outcome != dto.GridApplyCommitted || resEmpty.AppliedCount != 1 {
		t.Fatalf("expected ApplyGridChanges on empty_tbl to commit, got res=%+v err=%v", resEmpty, err)
	}

	// 2. Identity verification failure during browse MUST still display rows, force CanWrite=false with reload reason,
	//    and leave TableIdentity=nil!
	restoreHook := pgdrv.SetGridWriteTestHooks(pgdrv.GridWriteTestHooks{
		FailBrowseIdentity: func(schema, table string) bool {
			return schema == sch && table == "seeded_tbl"
		},
	})
	failBrowse, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sch, Table: "seeded_tbl", Page: 1, PageSize: 20,
	})
	restoreHook()
	if err != nil {
		t.Fatalf("BrowseTable with identity fail should still return rows, got err=%v", err)
	}
	if len(failBrowse.Rows) != 1 {
		t.Fatalf("expected 1 viewable row when identity check fails, got %d", len(failBrowse.Rows))
	}
	if failBrowse.Editability.CanWrite {
		t.Fatalf("expected CanWrite=false when identity check fails, got %+v", failBrowse.Editability)
	}
	if failBrowse.TableIdentity != nil {
		t.Fatalf("expected nil TableIdentity when identity check fails, got %+v", failBrowse.TableIdentity)
	}
	if !strings.Contains(strings.Join(failBrowse.Editability.Reasons, " "), "重新读取") {
		t.Fatalf("expected reload reason when identity check fails, got %+v", failBrowse.Editability.Reasons)
	}

	// 3. Old/legacy PG PreviewGridChanges request omitting TableIdentity OR passing incomplete OIDs MUST fail with
	//    ErrSchemaChanged (generating NO planId), including for pure INSERT drafts, leaving seeded_tbl untouched!
	for _, tc := range []struct {
		name string
		id   *dto.TableIdentity
	}{
		{"nil_identity", nil},
		{"missing_rel_oid", &dto.TableIdentity{DatabaseOID: emptyBrowse.TableIdentity.DatabaseOID, SchemaOID: emptyBrowse.TableIdentity.SchemaOID, RelationOID: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prevBad, perr := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
				ConnectionID:  conn.ID,
				Database:      "sqlm_demo",
				Schema:        sch,
				Table:         "seeded_tbl",
				TableIdentity: tc.id,
				Inserts: []dto.GridRowInsert{{
					RowKey: "legacy-ins",
					Values: map[string]dto.NewCellValue{
						"id":   {Mode: dto.CellInputLiteral, Text: "99"},
						"name": {Mode: dto.CellInputLiteral, Text: "must_not_bind"},
					},
				}},
			})
			assertErrCode(t, perr, dto.ErrSchemaChanged)
			if prevBad.PlanID != "" {
				t.Fatalf("must not issue planId when PG identity is missing/incomplete, got %q", prevBad.PlanID)
			}
		})
	}
	var seededCnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.seeded_tbl`, sch)).Scan(&seededCnt); err != nil {
		t.Fatalf("count seeded_tbl: %v", err)
	}
	if seededCnt != 1 {
		t.Fatalf("expected seeded_tbl row count unchanged (1), got %d", seededCnt)
	}
}

func TestRealPG_GridWrite_PortalGuardBlocksConcurrentSchemaSwap_And_ColumnOnlyPrivilege(t *testing.T) {
	ctx := context.Background()
	var pgTarget *realDBTarget
	for _, tgt := range realDBTargets() {
		if tgt.engine == dto.EnginePostgres {
			cp := tgt
			pgTarget = &cp
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}
	_ = requireRealDBsAndCerts(t)
	adminConn, err := pgx.Connect(ctx, fmt.Sprintf(
		"postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable",
		pgTarget.host, pgTarget.port,
	))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	defer adminConn.Close(ctx)

	suffix := time.Now().UnixNano() % 1_000_000_000
	sActive := fmt.Sprintf("r7_act_%d", suffix)
	sOrigMoved := fmt.Sprintf("r7_moved_%d", suffix)
	sFake1 := fmt.Sprintf("r7_fake1_%d", suffix)
	sFake2 := fmt.Sprintf("r7_fake2_%d", suffix)
	sTmp := fmt.Sprintf("r7_tmp_%d", suffix)
	sCol := fmt.Sprintf("r7_col_%d", suffix)
	rrRole := fmt.Sprintf("r7_rr_role_%d", suffix)
	colRole := fmt.Sprintf("r7_col_role_%d", suffix)
	rolePass := "r7_pw_12345"

	execAdmin := func(q string) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("admin exec %q: %v", q, err)
		}
	}
	defer func() {
		bg := context.Background()
		for _, s := range []string{sActive, sOrigMoved, sFake1, sFake2, sTmp, sCol} {
			_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s))
		}
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP ROLE IF EXISTS %s`, rrRole))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP ROLE IF EXISTS %s`, colRole))
	}()

	execAdmin(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, rrRole, rolePass))
	execAdmin(fmt.Sprintf(`ALTER ROLE %s SET default_transaction_isolation = 'repeatable read'`, rrRole))
	execAdmin(fmt.Sprintf(`GRANT CONNECT ON DATABASE sqlm_demo TO %s`, rrRole))

	execAdmin(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, colRole, rolePass))
	execAdmin(fmt.Sprintf(`GRANT CONNECT ON DATABASE sqlm_demo TO %s`, colRole))

	createSameTable := func(sch string) {
		execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, sch))
		execAdmin(fmt.Sprintf(`CREATE TABLE %s.items (id SERIAL PRIMARY KEY, label TEXT NOT NULL)`, sch))
		execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, sch, rrRole))
		execAdmin(fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO %s`, sch, rrRole))
		execAdmin(fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA %s TO %s`, sch, rrRole))
	}
	createSameTable(sActive)
	createSameTable(sFake1)
	createSameTable(sFake2)

	stack := newRealGridStack(t)
	rrConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 RR Portal Guard",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: rolePass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        rrRole,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save rrConn: %v", err)
	}

	assertZeroRowsAndUnadvancedSeq := func(label, sch string) {
		t.Helper()
		var cnt int
		if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.items`, sch)).Scan(&cnt); err != nil {
			t.Fatalf("%s count %s.items: %v", label, sch, err)
		}
		if cnt != 0 {
			t.Fatalf("%s: expected 0 rows in %s.items, got %d", label, sch, cnt)
		}
		var isCalled bool
		if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT is_called FROM %s.items_id_seq`, sch)).Scan(&isCalled); err != nil {
			t.Fatalf("%s inspect %s.items_id_seq: %v", label, sch, err)
		}
		if isCalled {
			t.Fatalf("%s: expected %s.items_id_seq NOT advanced (is_called=false), got is_called=true!", label, sch)
		}
	}

	// Window 1 (lock -> before Bind, under role default REPEATABLE READ):
	// Rename sActive -> sOrigMoved and sFake1 -> sActive right before Bind.
	// Portal Bind binds to sFake1's table, post-Bind READ COMMITTED guard sees schema changed, aborts BEFORE Execute!
	// Neither fake table rows NOR fake table's SERIAL sequence may advance!
	b1, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rrConn.ID, Database: "sqlm_demo", Schema: sActive, Table: "items", Page: 1, PageSize: 10,
	})
	if err != nil {
		t.Fatalf("browse window1: %v", err)
	}
	prev1, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rrConn.ID, Database: "sqlm_demo", Schema: sActive, Table: "items",
		TableIdentity: b1.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "w1-ins",
			Values: map[string]dto.NewCellValue{"label": {Mode: dto.CellInputLiteral, Text: "must_not_land"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview window1: %v", err)
	}
	var swapped1 atomic.Bool
	restore1 := pgdrv.SetGridWriteTestHooks(pgdrv.GridWriteTestHooks{
		BeforeBind: func(_ context.Context) {
			if swapped1.CompareAndSwap(false, true) {
				execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sActive, sOrigMoved))
				execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sFake1, sActive))
			}
		},
	})
	res1, err1 := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rrConn.ID, PlanID: prev1.PlanID})
	restore1()
	assertApplyOutcome(t, res1, err1, dto.GridApplyNotCommitted, dto.ErrSchemaChanged)
	assertZeroRowsAndUnadvancedSeq("window1-fake(now sActive)", sActive)
	assertZeroRowsAndUnadvancedSeq("window1-orig(now sOrigMoved)", sOrigMoved)

	// Restore sActive back to original schema for Window 2 (rename away AND rename back!).
	execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sActive, sFake1))
	execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sOrigMoved, sActive))

	// Window 2 (lock -> before Bind, rename away AND rename back -> same OID, new xmin!):
	b2, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rrConn.ID, Database: "sqlm_demo", Schema: sActive, Table: "items", Page: 1, PageSize: 10,
	})
	if err != nil {
		t.Fatalf("browse window2: %v", err)
	}
	prev2, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rrConn.ID, Database: "sqlm_demo", Schema: sActive, Table: "items",
		TableIdentity: b2.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "w2-ins",
			Values: map[string]dto.NewCellValue{"label": {Mode: dto.CellInputLiteral, Text: "must_not_land_aba"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview window2: %v", err)
	}
	var swapped2 atomic.Bool
	restore2 := pgdrv.SetGridWriteTestHooks(pgdrv.GridWriteTestHooks{
		BeforeBind: func(_ context.Context) {
			if swapped2.CompareAndSwap(false, true) {
				execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sActive, sTmp))
				execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sTmp, sActive))
			}
		},
	})
	res2, err2 := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rrConn.ID, PlanID: prev2.PlanID})
	restore2()
	assertApplyOutcome(t, res2, err2, dto.GridApplyNotCommitted, dto.ErrSchemaChanged)
	assertZeroRowsAndUnadvancedSeq("window2-aba", sActive)

	// Window 3 (after Bind -> before Execute):
	// Rename sActive -> sOrigMoved and sFake2 -> sActive AFTER BindComplete and BEFORE Execute!
	b3, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: rrConn.ID, Database: "sqlm_demo", Schema: sActive, Table: "items", Page: 1, PageSize: 10,
	})
	if err != nil {
		t.Fatalf("browse window3: %v", err)
	}
	prev3, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: rrConn.ID, Database: "sqlm_demo", Schema: sActive, Table: "items",
		TableIdentity: b3.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "w3-ins",
			Values: map[string]dto.NewCellValue{"label": {Mode: dto.CellInputLiteral, Text: "must_not_exec"}},
		}},
	})
	if err != nil {
		t.Fatalf("preview window3: %v", err)
	}
	var swapped3 atomic.Bool
	restore3 := pgdrv.SetGridWriteTestHooks(pgdrv.GridWriteTestHooks{
		AfterBind: func(_ context.Context) {
			if swapped3.CompareAndSwap(false, true) {
				execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sActive, sOrigMoved))
				execAdmin(fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sFake2, sActive))
			}
		},
	})
	res3, err3 := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{ConnectionID: rrConn.ID, PlanID: prev3.PlanID})
	restore3()
	assertApplyOutcome(t, res3, err3, dto.GridApplyNotCommitted, dto.ErrSchemaChanged)
	assertZeroRowsAndUnadvancedSeq("window3-fake(now sActive)", sActive)
	assertZeroRowsAndUnadvancedSeq("window3-orig(now sOrigMoved)", sOrigMoved)

	// P2-3: Business-column-only privileges (NO table-level SELECT, NO tableoid grant!).
	execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, sCol))
	execAdmin(fmt.Sprintf(`CREATE TABLE %s.biz (id INT PRIMARY KEY, name TEXT NOT NULL)`, sCol))
	execAdmin(fmt.Sprintf(`INSERT INTO %s.biz VALUES (1, 'init')`, sCol))
	execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, sCol, colRole))
	execAdmin(fmt.Sprintf(`GRANT SELECT (id, name), INSERT (id, name), UPDATE (id, name) ON %s.biz TO %s`, sCol, colRole))
	execAdmin(fmt.Sprintf(`GRANT DELETE ON %s.biz TO %s`, sCol, colRole))

	// Sanity check: confirm colRole truly lacks SELECT on system column tableoid (fails with 42501)!
	colDirect, err := pgx.Connect(ctx, fmt.Sprintf(
		"postgres://%s:%s@%s:%d/sqlm_demo?sslmode=disable",
		colRole, rolePass, pgTarget.host, pgTarget.port,
	))
	if err != nil {
		t.Fatalf("connect colRole: %v", err)
	}
	defer colDirect.Close(ctx)
	if _, err := colDirect.Exec(ctx, fmt.Sprintf(`SELECT tableoid FROM %s.biz WHERE false`, sCol)); err == nil {
		t.Fatalf("expected colRole to lack tableoid privilege, but SELECT tableoid succeeded!")
	}

	colConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 Column-Only",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: rolePass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        colRole,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save colConn: %v", err)
	}
	colBrowse, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: colConn.ID, Database: "sqlm_demo", Schema: sCol, Table: "biz", Page: 1, PageSize: 10,
	})
	if err != nil || !colBrowse.Editability.CanWrite || colBrowse.TableIdentity == nil {
		t.Fatalf("BrowseTable with column-only role failed: err=%v edit=%+v id=%+v", err, colBrowse, colBrowse.TableIdentity)
	}
	colPrev, err := stack.changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID:  colConn.ID,
		Database:      "sqlm_demo",
		Schema:        sCol,
		Table:         "biz",
		TableIdentity: colBrowse.TableIdentity,
		Inserts: []dto.GridRowInsert{{
			RowKey: "col-ins",
			Values: map[string]dto.NewCellValue{
				"id":   {Mode: dto.CellInputLiteral, Text: "2"},
				"name": {Mode: dto.CellInputLiteral, Text: "added"},
			},
		}},
		Updates: []dto.GridRowUpdate{{
			RowKey:         "col-upd",
			KeyValues:      map[string]dto.OriginalCellValue{"id": {Kind: dto.KindInt, Text: "1"}},
			OriginalValues: map[string]dto.OriginalCellValue{"name": {Kind: dto.KindString, Text: "init"}},
			NewValues:      map[string]dto.NewCellValue{"name": {Mode: dto.CellInputLiteral, Text: "updated"}},
		}},
	})
	if err != nil {
		t.Fatalf("PreviewGridChanges with column-only role failed: %v", err)
	}
	colApply, err := stack.changeSvc.ApplyGridChanges(ctx, dto.ApplyGridChangesRequest{
		ConnectionID: colConn.ID,
		PlanID:       colPrev.PlanID,
	})
	if err != nil || colApply.Outcome != dto.GridApplyCommitted || colApply.AppliedCount != 2 {
		t.Fatalf("ApplyGridChanges with column-only role failed: res=%+v err=%v", colApply, err)
	}
	var updatedName string
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT name FROM %s.biz WHERE id = 1`, sCol)).Scan(&updatedName); err != nil || updatedName != "updated" {
		t.Fatalf("expected id=1 name=updated, got %q err=%v", updatedName, err)
	}
}

func TestRealPG_QuerySession_SchemaSyncAcrossRollbackSavepointSetLocalAndEmpty(t *testing.T) {
	ctx := context.Background()
	var pgTarget *realDBTarget
	for _, tgt := range realDBTargets() {
		if tgt.engine == dto.EnginePostgres {
			cp := tgt
			pgTarget = &cp
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}
	_ = requireRealDBsAndCerts(t)
	adminConn, err := pgx.Connect(ctx, fmt.Sprintf(
		"postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable",
		pgTarget.host, pgTarget.port,
	))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	defer adminConn.Close(ctx)

	suffix := time.Now().UnixNano() % 1_000_000_000
	sPub := fmt.Sprintf("r7_pub_%d", suffix)
	sAna := fmt.Sprintf("r7_ana_%d", suffix)
	tbl := fmt.Sprintf("shared_t_%d", suffix)
	execAdmin := func(q string) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("admin exec %q: %v", q, err)
		}
	}
	defer func() {
		bg := context.Background()
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sPub))
		_, _ = adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sAna))
	}()

	for _, pair := range [][2]string{{sPub, "from_pub"}, {sAna, "from_ana"}} {
		execAdmin(fmt.Sprintf(`CREATE SCHEMA %s`, pair[0]))
		execAdmin(fmt.Sprintf(`CREATE TABLE %s.%s (src TEXT NOT NULL)`, pair[0], tbl))
		execAdmin(fmt.Sprintf(`INSERT INTO %s.%s VALUES ('%s')`, pair[0], tbl, pair[1]))
		execAdmin(fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO sqlm_rw`, pair[0]))
		execAdmin(fmt.Sprintf(`GRANT SELECT ON ALL TABLES IN SCHEMA %s TO sqlm_rw`, pair[0]))
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 P1-3 Sync",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	tabID := "tab-p1-3-sync"
	openInfo, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "sqlm_demo", sPub)
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	if openInfo.CurrentSchema != sPub || !openInfo.CurrentSchemaKnown {
		t.Fatalf("expected CurrentSchema=%q Known=true, got %+v", sPub, openInfo)
	}

	runSQL := func(execID, staleClientSchema, sqlStr string) *dto.ExecuteSQLResponse {
		t.Helper()
		resp, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID:        tabID,
			ExecID:       execID,
			ConnectionID: conn.ID,
			Database:     "sqlm_demo",
			Schema:       staleClientSchema,
			SQL:          sqlStr,
			RunMode:      "all",
			PageSize:     10,
		})
		if err != nil || resp.Error != nil {
			t.Fatalf("ExecuteSQL(%s) failed: err=%v respErr=%+v", sqlStr, err, resp.Error)
		}
		return resp
	}

	// 1. BEGIN + first query -> SwitchTabSchema(sAna) -> verify reads from_ana -> ROLLBACK -> MUST sync back to sPub
	//    and next unqualified SELECT (even if request carries stale Schema=sAna!) MUST read from_pub!
	runSQL("e1", sPub, "BEGIN; SELECT 1;")
	swInfo, err := stack.querySvc.SwitchTabSchema(ctx, tabID, sAna)
	if err != nil || swInfo.CurrentSchema != sAna {
		t.Fatalf("SwitchTabSchema(sAna) inside tx: err=%v info=%+v", err, swInfo)
	}
	rAna := runSQL("e2", sAna, fmt.Sprintf("SELECT src FROM %s;", tbl))
	if rAna.Statements[0].Rows[0][0].Text != "from_ana" {
		t.Fatalf("expected from_ana inside tx, got %+v", rAna.Statements[0].Rows)
	}
	rRb := runSQL("e3", sAna, "ROLLBACK;")
	if rRb.CurrentSchema != sPub || !rRb.CurrentSchemaKnown {
		t.Fatalf("after ROLLBACK expected CurrentSchema=%q Known=true, got %q Known=%v", sPub, rRb.CurrentSchema, rRb.CurrentSchemaKnown)
	}
	// Stale Schema=sAna on established session MUST be rejected with ErrPlanInvalidated (never silently switches back to sAna)!
	rStale, staleErr := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "e4-stale", ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sAna,
		SQL: fmt.Sprintf("SELECT src FROM %s;", tbl), RunMode: "all", PageSize: 10,
	})
	if staleErr != nil || rStale.Error == nil || rStale.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ErrPlanInvalidated for stale Schema=%q after ROLLBACK, err=%v respErr=%+v", sAna, staleErr, rStale.Error)
	}
	rAfterRb := runSQL("e4", sPub, fmt.Sprintf("SELECT src FROM %s;", tbl))
	if rAfterRb.Statements[0].Rows[0][0].Text != "from_pub" || rAfterRb.CurrentSchema != sPub {
		t.Fatalf("after ROLLBACK expected from_pub & %q, got rows=%+v schema=%q", sPub, rAfterRb.Statements[0].Rows, rAfterRb.CurrentSchema)
	}

	// 2. ROLLBACK TO SAVEPOINT reverts search_path set after savepoint (inside a tx that already took a snapshot).
	rSpSet := runSQL("e5", sPub, fmt.Sprintf("BEGIN; SELECT 1; SAVEPOINT sp1; SET search_path TO %s;", sAna))
	if rSpSet.CurrentSchema != sAna || !rSpSet.CurrentSchemaKnown {
		t.Fatalf("after SET search_path in active tx expected %q Known=true, got %q Known=%v", sAna, rSpSet.CurrentSchema, rSpSet.CurrentSchemaKnown)
	}
	rSpRb := runSQL("e6", sAna, "ROLLBACK TO SAVEPOINT sp1;")
	if rSpRb.CurrentSchema != sPub || !rSpRb.CurrentSchemaKnown {
		t.Fatalf("after ROLLBACK TO SAVEPOINT expected CurrentSchema=%q Known=true, got %q Known=%v", sPub, rSpRb.CurrentSchema, rSpRb.CurrentSchemaKnown)
	}
	rAfterSp := runSQL("e7", sPub, fmt.Sprintf("SELECT src FROM %s; COMMIT;", tbl))
	if rAfterSp.Statements[0].Rows[0][0].Text != "from_pub" {
		t.Fatalf("after ROLLBACK TO SAVEPOINT expected from_pub, got %+v", rAfterSp.Statements[0].Rows)
	}

	// 3. SET LOCAL inside tx reverts on COMMIT.
	rLocal := runSQL("e8", sPub, fmt.Sprintf("BEGIN; SET LOCAL search_path TO %s; SELECT src FROM %s;", sAna, tbl))
	if rLocal.CurrentSchema != sAna || rLocal.Statements[2].Rows[0][0].Text != "from_ana" {
		t.Fatalf("inside SET LOCAL expected sAna & from_ana, got schema=%q rows=%+v", rLocal.CurrentSchema, rLocal.Statements[2].Rows)
	}
	rCommit := runSQL("e9", sAna, "COMMIT;")
	if rCommit.CurrentSchema != sPub || !rCommit.CurrentSchemaKnown {
		t.Fatalf("after COMMIT ending SET LOCAL expected CurrentSchema=%q Known=true, got %q Known=%v", sPub, rCommit.CurrentSchema, rCommit.CurrentSchemaKnown)
	}
	rAfterCommit := runSQL("e10", sPub, fmt.Sprintf("SELECT src FROM %s;", tbl))
	if rAfterCommit.Statements[0].Rows[0][0].Text != "from_pub" {
		t.Fatalf("after COMMIT ending SET LOCAL expected from_pub, got %+v", rAfterCommit.Statements[0].Rows)
	}

	// 4. Empty search_path reports CurrentSchema="" AND CurrentSchemaKnown=true!
	rEmpty := runSQL("e11", sPub, "SET search_path TO '';")
	if rEmpty.CurrentSchema != "" || !rEmpty.CurrentSchemaKnown {
		t.Fatalf("after SET search_path TO '' expected CurrentSchema='' Known=true, got %q Known=%v", rEmpty.CurrentSchema, rEmpty.CurrentSchemaKnown)
	}
}

func TestRealPG_TabContextSwitching_ReadOnlyMarkers_ConsecutiveSwitches_And_HighRiskConfirm(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/postgres?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	// Register Close FIRST so LIFO t.Cleanup executes DROP DATABASE BEFORE closing adminConn!
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := time.Now().UnixNano() % 1_000_000_000
	dbA := fmt.Sprintf("r8_ctx_a_%d", suffix)
	dbB := fmt.Sprintf("r8_ctx_b_%d", suffix)
	if err := createTempPGDatabasesWithCleanup(t, ctx, adminConn, []string{dbA, dbB}); err != nil {
		t.Fatalf("create temp pg databases: %v", err)
	}

	seedDB := func(dbName, marker string) {
		t.Helper()
		c, e := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/%s?sslmode=disable", pgTarget.host, pgTarget.port, dbName))
		if e != nil {
			t.Fatalf("connect %s: %v", dbName, e)
		}
		defer c.Close(ctx)
		for _, q := range []string{
			`CREATE TABLE public.db_marker (id INT PRIMARY KEY, marker TEXT NOT NULL)`,
			fmt.Sprintf(`INSERT INTO public.db_marker VALUES (1, '%s')`, marker),
			`GRANT ALL PRIVILEGES ON TABLE public.db_marker TO sqlm_rw`,
		} {
			if _, e := c.Exec(ctx, q); e != nil {
				t.Fatalf("seed %s %q: %v", dbName, q, e)
			}
		}
	}
	seedDB(dbA, "MARKER_A")
	seedDB(dbB, "MARKER_B")

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 P1-A Prod",
		Driver:   dto.EnginePostgres,
		EnvColor: "red",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: dbA,
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	tabID := "tab-r8-p1a"
	infoA, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, dbA, "public")
	if err != nil {
		t.Fatalf("OpenTabSession(A): %v", err)
	}
	if infoA.CurrentDB != dbA || infoA.ContextVersion <= 0 {
		t.Fatalf("expected db=%s ctxVer>0, got %+v", dbA, infoA)
	}

	// 1. Switch A -> B: stale request carrying A (both with old ctxVer and ctxVer=0) MUST be rejected and NEVER switch back to A!
	infoB, err := stack.querySvc.SwitchTabDatabase(ctx, tabID, dbB)
	if err != nil || infoB.CurrentDB != dbB || infoB.ContextVersion <= infoA.ContextVersion {
		t.Fatalf("SwitchTabDatabase(B): err=%v info=%+v", err, infoB)
	}

	for _, tc := range []struct {
		name   string
		ctxVer int64
	}{
		{"stale_ctxVer", infoA.ContextVersion},
		{"zero_ctxVer_stale_db", 0},
	} {
		resp, e := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ExecID: "stale-" + tc.name, ConnectionID: conn.ID,
			Database: dbA, Schema: "public", ExpectedContextVersion: tc.ctxVer,
			SQL: "SELECT marker FROM db_marker;", RunMode: "all", PageSize: 10,
		})
		if e != nil || resp.Error == nil || resp.Error.Code != dto.ErrPlanInvalidated {
			t.Fatalf("%s: expected ErrPlanInvalidated, err=%v resp=%+v", tc.name, e, resp)
		}
		if resp.CurrentDB != dbB || resp.ContextVersion != infoB.ContextVersion {
			t.Fatalf("%s: response must report authoritative B/%d, got %s/%d", tc.name, infoB.ContextVersion, resp.CurrentDB, resp.ContextVersion)
		}
	}

	// Verify session stayed on B by reading B's read-only marker.
	readB, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "read-b", ConnectionID: conn.ID,
		Database: dbB, Schema: infoB.CurrentSchema, ExpectedContextVersion: infoB.ContextVersion,
		SQL: "SELECT marker FROM db_marker;", RunMode: "all", PageSize: 10,
	})
	if err != nil || readB.Error != nil || readB.Statements[0].Rows[0][0].Text != "MARKER_B" {
		t.Fatalf("expected MARKER_B on dbB, err=%v resp=%+v", err, readB)
	}

	// 2. Consecutive switches B -> A -> B: old ctxVer captured on first B is STILL rejected even though DB name is B again!
	infoA2, err := stack.querySvc.SwitchTabDatabase(ctx, tabID, dbA)
	if err != nil || infoA2.CurrentDB != dbA {
		t.Fatalf("SwitchTabDatabase(A2): err=%v info=%+v", err, infoA2)
	}
	infoB2, err := stack.querySvc.SwitchTabDatabase(ctx, tabID, dbB)
	if err != nil || infoB2.CurrentDB != dbB || infoB2.ContextVersion <= infoA2.ContextVersion {
		t.Fatalf("SwitchTabDatabase(B2): err=%v info=%+v", err, infoB2)
	}
	staleOldB, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "stale-old-b", ConnectionID: conn.ID,
		Database: dbB, Schema: infoB.CurrentSchema, ExpectedContextVersion: infoB.ContextVersion,
		SQL: "SELECT marker FROM db_marker;", RunMode: "all", PageSize: 10,
	})
	if err != nil || staleOldB.Error == nil || staleOldB.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected old B ctxVer=%d to be rejected at ctxVer=%d, err=%v resp=%+v", infoB.ContextVersion, infoB2.ContextVersion, err, staleOldB)
	}

	// 3. High-risk confirmation bound to DB/Schema/ContextVersion:
	//    Request high-risk DELETE on A -> receive ConfirmToken -> switch to B -> replay token MUST NOT delete B's row!
	infoA3, err := stack.querySvc.SwitchTabDatabase(ctx, tabID, dbA)
	if err != nil {
		t.Fatalf("SwitchTabDatabase(A3): %v", err)
	}
	hr1, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "hr-1", ConnectionID: conn.ID,
		Database: dbA, Schema: infoA3.CurrentSchema, ExpectedContextVersion: infoA3.ContextVersion,
		SQL: "DELETE FROM db_marker;", RunMode: "all", PageSize: 10,
	})
	if err != nil || !hr1.RequiresConfirm || hr1.ConfirmToken == "" {
		t.Fatalf("expected RequiresConfirm+ConfirmToken on prod conn, err=%v resp=%+v", err, hr1)
	}

	// Target switches from A to B while confirmation dialog is open!
	infoB3, err := stack.querySvc.SwitchTabDatabase(ctx, tabID, dbB)
	if err != nil {
		t.Fatalf("SwitchTabDatabase(B3): %v", err)
	}
	// 3a. Replaying token with old A context -> rejected by AcquireBatch!
	hrReplayA, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "hr-replay-a", ConnectionID: conn.ID,
		Database: dbA, Schema: infoA3.CurrentSchema, ExpectedContextVersion: infoA3.ContextVersion,
		SQL: "DELETE FROM db_marker;", RunMode: "all", PageSize: 10, ConfirmToken: hr1.ConfirmToken,
	})
	if err != nil || hrReplayA.Error == nil || hrReplayA.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ErrPlanInvalidated replaying old A high-risk token, err=%v resp=%+v", err, hrReplayA)
	}
	// 3b. Even if caller updates Database/ExpectedContextVersion to B while reusing A's token -> token digest mismatches!
	hrReplayB, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "hr-replay-b", ConnectionID: conn.ID,
		Database: dbB, Schema: infoB3.CurrentSchema, ExpectedContextVersion: infoB3.ContextVersion,
		SQL: "DELETE FROM db_marker;", RunMode: "all", PageSize: 10, ConfirmToken: hr1.ConfirmToken,
	})
	if err != nil || hrReplayB.Error == nil || hrReplayB.Error.Code != dto.ErrPlanInvalidated || hrReplayB.RequiresConfirm || hrReplayB.ConfirmToken != "" || len(hrReplayB.Statements) != 0 {
		t.Fatalf("expected A's ConfirmToken to be rejected on B with ErrPlanInvalidated (no new token, 0 executed), err=%v resp=%+v", err, hrReplayB)
	}
	// Confirm B's row is completely untouched!
	verifyB, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "verify-b", ConnectionID: conn.ID,
		Database: dbB, Schema: infoB3.CurrentSchema, ExpectedContextVersion: infoB3.ContextVersion,
		SQL: "SELECT marker FROM db_marker;", RunMode: "all", PageSize: 10,
	})
	if err != nil || verifyB.Error != nil || len(verifyB.Statements[0].Rows) != 1 || verifyB.Statements[0].Rows[0][0].Text != "MARKER_B" {
		t.Fatalf("dbB marker must remain intact, err=%v resp=%+v", err, verifyB)
	}
}

func TestRealPG_BeginDeferSchemaProbe_SetTransaction_RepeatableReadSnapshot_And_ChainedTx(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	sch := fmt.Sprintf("r8_p1b_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		if _, e := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sch)); e != nil {
			t.Errorf("cleanup drop schema %s: %v", sch, e)
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sch),
		fmt.Sprintf(`CREATE TABLE %s.snap_items (id INT PRIMARY KEY, label TEXT NOT NULL)`, sch),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s TO sqlm_rw`, sch),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO sqlm_rw`, sch),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 P1-B Snapshot",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	tabID := "tab-r8-p1b"
	info, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "sqlm_demo", sch)
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}

	curSchema := info.CurrentSchema
	curCtxVer := info.ContextVersion
	execStep := func(execID, sqlStr string) *dto.ExecuteSQLResponse {
		t.Helper()
		resp, e := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ExecID: execID, ConnectionID: conn.ID,
			Database: "sqlm_demo", Schema: curSchema, ExpectedContextVersion: curCtxVer,
			SQL: sqlStr, RunMode: "all", PageSize: 20,
		})
		if e != nil || resp.Error != nil {
			t.Fatalf("ExecuteSQL(%q) failed: err=%v respErr=%+v", sqlStr, e, resp.Error)
		}
		if resp.CurrentSchemaKnown {
			curSchema = resp.CurrentSchema
		} else {
			curSchema = ""
		}
		curCtxVer = resp.ContextVersion
		return resp
	}

	// 1. Separate requests: BEGIN -> SET TRANSACTION ISOLATION LEVEL REPEATABLE READ must succeed (no SQLSTATE 25001!),
	//    and an external commit BEFORE the first business SELECT MUST be visible!
	rBegin := execStep("b1", "BEGIN;")
	if rBegin.SessionState != dto.SessionAliveInTx || !rBegin.CurrentSchemaKnown || rBegin.CurrentSchema != sch {
		t.Fatalf("after BEGIN expected InTx + preserved schema %q, got %+v", sch, rBegin)
	}
	rIso := execStep("b2", "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ;")
	if rIso.SessionState != dto.SessionAliveInTx {
		t.Fatalf("SET TRANSACTION failed or wrong state: %+v", rIso)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.snap_items VALUES (1, 'after_begin_1')`, sch)); err != nil {
		t.Fatalf("external insert 1: %v", err)
	}
	rSel1 := execStep("b3", "SELECT label FROM snap_items WHERE id = 1;")
	if len(rSel1.Statements[0].Rows) != 1 || rSel1.Statements[0].Rows[0][0].Text != "after_begin_1" {
		t.Fatalf("expected external commit before first SELECT to be visible in REPEATABLE READ, got %+v", rSel1.Statements[0].Rows)
	}

	// 2. COMMIT AND CHAIN: starts a chained REPEATABLE READ tx without taking a snapshot prematurely!
	rChain := execStep("b4", "COMMIT AND CHAIN;")
	if rChain.SessionState != dto.SessionAliveInTx || rChain.CurrentSchemaKnown {
		t.Fatalf("after COMMIT AND CHAIN expected InTx & CurrentSchemaKnown=false (deferred probe), got state=%s known=%v", rChain.SessionState, rChain.CurrentSchemaKnown)
	}
	// External commit AFTER COMMIT AND CHAIN and BEFORE next SELECT MUST be visible!
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.snap_items VALUES (2, 'after_commit_chain')`, sch)); err != nil {
		t.Fatalf("external insert 2: %v", err)
	}
	rSel2 := execStep("b5", fmt.Sprintf("SELECT label FROM %s.snap_items WHERE id = 2;", sch))
	if len(rSel2.Statements[0].Rows) != 1 || rSel2.Statements[0].Rows[0][0].Text != "after_commit_chain" {
		t.Fatalf("expected external commit after COMMIT AND CHAIN to be visible, got %+v", rSel2.Statements[0].Rows)
	}
	if !rSel2.CurrentSchemaKnown || rSel2.CurrentSchema != sch {
		t.Fatalf("after first business SELECT in chained tx expected live schema %q restored, got %q known=%v", sch, rSel2.CurrentSchema, rSel2.CurrentSchemaKnown)
	}

	// 3. ROLLBACK AND CHAIN -> SET TRANSACTION ISOLATION LEVEL SERIALIZABLE succeeds + external commit visible!
	rRbChain := execStep("b6", "ROLLBACK AND CHAIN;")
	if rRbChain.SessionState != dto.SessionAliveInTx || rRbChain.CurrentSchemaKnown {
		t.Fatalf("after ROLLBACK AND CHAIN expected InTx & CurrentSchemaKnown=false, got state=%s known=%v", rRbChain.SessionState, rRbChain.CurrentSchemaKnown)
	}
	execStep("b7", "SET TRANSACTION ISOLATION LEVEL SERIALIZABLE;")
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.snap_items VALUES (3, 'after_rollback_chain')`, sch)); err != nil {
		t.Fatalf("external insert 3: %v", err)
	}
	rSel3 := execStep("b8", fmt.Sprintf("SELECT label FROM %s.snap_items WHERE id = 3;", sch))
	if len(rSel3.Statements[0].Rows) != 1 || rSel3.Statements[0].Rows[0][0].Text != "after_rollback_chain" {
		t.Fatalf("expected external commit after ROLLBACK AND CHAIN to be visible, got %+v", rSel3.Statements[0].Rows)
	}
	execStep("b9", "COMMIT;")

	// 4. START TRANSACTION ISOLATION LEVEL REPEATABLE READ -> external commit before first SELECT visible!
	execStep("b10", "START TRANSACTION ISOLATION LEVEL REPEATABLE READ;")
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.snap_items VALUES (4, 'after_start_tx')`, sch)); err != nil {
		t.Fatalf("external insert 4: %v", err)
	}
	rSel4 := execStep("b11", "SELECT label FROM snap_items WHERE id = 4;")
	if len(rSel4.Statements[0].Rows) != 1 || rSel4.Statements[0].Rows[0][0].Text != "after_start_tx" {
		t.Fatalf("expected external commit after START TRANSACTION to be visible, got %+v", rSel4.Statements[0].Rows)
	}
	execStep("b12", "COMMIT;")
}

func TestRealPG_SwitchSchemaFailure_PreservesSetLocalScopeAcrossCommit(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := time.Now().UnixNano() % 1_000_000_000
	sA := fmt.Sprintf("r8_p1c_a_%d", suffix)
	sB := fmt.Sprintf("r8_p1c_b_%d", suffix)
	t.Cleanup(func() {
		bg := context.Background()
		if _, e := adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sA)); e != nil {
			t.Errorf("cleanup drop schema %s: %v", sA, e)
		}
		if _, e := adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sB)); e != nil {
			t.Errorf("cleanup drop schema %s: %v", sB, e)
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sA),
		fmt.Sprintf(`CREATE SCHEMA %s`, sB),
		fmt.Sprintf(`CREATE TABLE %s.probe (src TEXT NOT NULL)`, sA),
		fmt.Sprintf(`CREATE TABLE %s.probe (src TEXT NOT NULL)`, sB),
		fmt.Sprintf(`INSERT INTO %s.probe VALUES ('from_A')`, sA),
		fmt.Sprintf(`INSERT INTO %s.probe VALUES ('from_B')`, sB),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s, %s TO sqlm_rw`, sA, sB),
		fmt.Sprintf(`GRANT SELECT ON %s.probe, %s.probe TO sqlm_rw`, sA, sB),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 P1-C SetLocal",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	tabID := "tab-r8-p1c"
	openInfo, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "sqlm_demo", sA)
	if err != nil || openInfo.CurrentSchema != sA {
		t.Fatalf("OpenTabSession(sA): err=%v info=%+v", err, openInfo)
	}

	// 1. Inside tx, temporarily enter sB via SET LOCAL search_path.
	rInTx, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "c1", ConnectionID: conn.ID, Database: "sqlm_demo",
		Schema: sA, ExpectedContextVersion: openInfo.ContextVersion,
		SQL: fmt.Sprintf("BEGIN; SET LOCAL search_path TO %s; SELECT src FROM probe;", sB), RunMode: "all", PageSize: 10,
	})
	if err != nil || rInTx.Error != nil || rInTx.CurrentSchema != sB || rInTx.Statements[2].Rows[0][0].Text != "from_B" {
		t.Fatalf("SET LOCAL inside tx failed: err=%v resp=%+v", err, rInTx)
	}

	// 2. Attempt UI SwitchTabSchema to a non-existent schema -> MUST fail with ErrSchemaChanged via SAVEPOINT rollback!
	_, swErr := stack.querySvc.SwitchTabSchema(ctx, tabID, "no_such_schema_r8")
	if swErr == nil {
		t.Fatalf("expected SwitchTabSchema to fail on non-existent schema")
	}
	var ae *dto.AppError
	if !errors.As(swErr, &ae) || ae.Code != dto.ErrSchemaChanged {
		t.Fatalf("expected ErrSchemaChanged, got %v", swErr)
	}

	// 3. Still inside the tx: unqualified SELECT must STILL hit sB!
	ts, _ := stack.sessMgr.GetTabSession(tabID)
	postFailInfo := ts.Info()
	if postFailInfo.CurrentSchema != sB || !postFailInfo.CurrentSchemaKnown {
		t.Fatalf("after failed switch inside tx expected CurrentSchema=%q Known=true, got %+v", sB, postFailInfo)
	}
	rStillB, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "c2", ConnectionID: conn.ID, Database: "sqlm_demo",
		Schema: postFailInfo.CurrentSchema, ExpectedContextVersion: postFailInfo.ContextVersion,
		SQL: "SELECT src FROM probe;", RunMode: "all", PageSize: 10,
	})
	if err != nil || rStillB.Error != nil || rStillB.Statements[0].Rows[0][0].Text != "from_B" {
		t.Fatalf("still inside tx expected from_B, err=%v resp=%+v", err, rStillB)
	}

	// 4. COMMIT -> SET LOCAL MUST revert back to session default sA, and next unqualified SELECT MUST hit sA!
	rCommit, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "c3", ConnectionID: conn.ID, Database: "sqlm_demo",
		Schema: rStillB.CurrentSchema, ExpectedContextVersion: rStillB.ContextVersion,
		SQL: "COMMIT;", RunMode: "all", PageSize: 10,
	})
	if err != nil || rCommit.Error != nil || rCommit.CurrentSchema != sA || !rCommit.CurrentSchemaKnown {
		t.Fatalf("after COMMIT expected CurrentSchema=%q Known=true, err=%v resp=%+v", sA, err, rCommit)
	}
	rAfterCommit, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ExecID: "c4", ConnectionID: conn.ID, Database: "sqlm_demo",
		Schema: rCommit.CurrentSchema, ExpectedContextVersion: rCommit.ContextVersion,
		SQL: "SELECT src FROM probe;", RunMode: "all", PageSize: 10,
	})
	if err != nil || rAfterCommit.Error != nil || rAfterCommit.Statements[0].Rows[0][0].Text != "from_A" {
		t.Fatalf("after COMMIT unqualified SELECT MUST hit sA (from_A), err=%v resp=%+v", err, rAfterCommit)
	}
}

func TestRealPG_FailedTxCommitActualRollback_DiscardsDDL_And_SQLiteOuterSavepointDDL(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	sch := fmt.Sprintf("r8_p27_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		if _, e := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sch)); e != nil {
			t.Errorf("cleanup drop schema %s: %v", sch, e)
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sch),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s TO sqlm_rw`, sch),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	pgConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 P2-7 FailedTxCommit",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save pg conn: %v", err)
	}

	// 1. PG FailedTx + COMMIT (server actually returns ROLLBACK!) MUST discard buffered DDL!
	pgTab := "tab-r8-pg-failed-commit"
	openInfo, err := stack.querySvc.OpenTabSession(ctx, pgTab, pgConn.ID, "sqlm_demo", sch)
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	rFail, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: pgTab, ExecID: "f1", ConnectionID: pgConn.ID, Database: "sqlm_demo",
		Schema: sch, ExpectedContextVersion: openInfo.ContextVersion,
		SQL: fmt.Sprintf("BEGIN; CREATE TABLE %s.aborted_tbl (id INT); SELECT 1/0;", sch), RunMode: "all", PageSize: 10,
	})
	if err != nil || rFail.Error == nil || rFail.SessionState != dto.SessionAliveFailedTx || rFail.CurrentSchemaKnown {
		t.Fatalf("expected FailedTx with CurrentSchemaKnown=false, err=%v resp=%+v", err, rFail)
	}
	rCommitAborted, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: pgTab, ExecID: "f2", ConnectionID: pgConn.ID, Database: "sqlm_demo",
		Schema: rFail.CurrentSchema, ExpectedContextVersion: rFail.ContextVersion,
		SQL: "COMMIT;", RunMode: "all", PageSize: 10,
	})
	if err != nil || rCommitAborted.Error != nil || rCommitAborted.SessionState != dto.SessionAliveIdle {
		t.Fatalf("COMMIT on FailedTx should end tx cleanly, err=%v resp=%+v", err, rCommitAborted)
	}
	if rCommitAborted.SchemaChanges != nil {
		t.Fatalf("COMMIT on PG FailedTx actually rolled back; MUST NOT emit SchemaChanges, got %+v", rCommitAborted.SchemaChanges)
	}

	// 2. SQLite outermost SAVEPOINT without BEGIN: opens implicit tx, buffers DDL until outermost RELEASE!
	sqPath := filepath.Join(t.TempDir(), "r8_outer_sp.db")
	if err := os.WriteFile(sqPath, nil, 0o600); err != nil {
		t.Fatalf("create sqlite file: %v", err)
	}
	sqConn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "SQLite Outer Savepoint",
		Driver:   dto.EngineSQLite,
		EnvColor: "green",
		Params:   dto.ConnectionParams{FilePath: sqPath},
	})
	if err != nil {
		t.Fatalf("save sqlite conn: %v", err)
	}
	sqTab := "tab-r8-sq-sp"
	sqOpen, err := stack.querySvc.OpenTabSession(ctx, sqTab, sqConn.ID, "main", "")
	if err != nil {
		t.Fatalf("open sqlite tab: %v", err)
	}

	// 2a. Outer SAVEPOINT + CREATE TABLE -> InTx, NO premature SchemaChanges!
	sq1, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: sqTab, ExecID: "sq1", ConnectionID: sqConn.ID, Database: "main",
		ExpectedContextVersion: sqOpen.ContextVersion,
		SQL:                    "SAVEPOINT sp_outer; CREATE TABLE t_sp_rb (id INTEGER);", RunMode: "all", PageSize: 10,
	})
	if err != nil || sq1.Error != nil || sq1.SessionState != dto.SessionAliveInTx {
		t.Fatalf("SQLite outer SAVEPOINT expected InTx, err=%v resp=%+v", err, sq1)
	}
	if sq1.SchemaChanges != nil {
		t.Fatalf("SQLite outer SAVEPOINT DDL MUST NOT publish before RELEASE, got %+v", sq1.SchemaChanges)
	}

	// 2b. ROLLBACK TO sp_outer + RELEASE sp_outer -> Idle, STILL 0 SchemaChanges!
	sq2, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: sqTab, ExecID: "sq2", ConnectionID: sqConn.ID, Database: "main",
		ExpectedContextVersion: sq1.ContextVersion,
		SQL:                    "ROLLBACK TO SAVEPOINT sp_outer; RELEASE SAVEPOINT sp_outer;", RunMode: "all", PageSize: 10,
	})
	if err != nil || sq2.Error != nil || sq2.SessionState != dto.SessionAliveIdle {
		t.Fatalf("SQLite outer SAVEPOINT rollback+release expected Idle, err=%v resp=%+v", err, sq2)
	}
	if sq2.SchemaChanges != nil {
		t.Fatalf("rolled-back SQLite outer SAVEPOINT DDL MUST NOT publish, got %+v", sq2.SchemaChanges)
	}

	// 2c. Outer SAVEPOINT + CREATE TABLE (buffered) -> RELEASE commits & publishes SchemaChanges!
	sq3, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: sqTab, ExecID: "sq3", ConnectionID: sqConn.ID, Database: "main",
		ExpectedContextVersion: sq2.ContextVersion,
		SQL:                    "SAVEPOINT sp_commit; CREATE TABLE t_sp_ok (id INTEGER);", RunMode: "all", PageSize: 10,
	})
	if err != nil || sq3.Error != nil || sq3.SessionState != dto.SessionAliveInTx || sq3.SchemaChanges != nil {
		t.Fatalf("SQLite outer SAVEPOINT before RELEASE expected InTx + nil SchemaChanges, err=%v resp=%+v", err, sq3)
	}
	sq4, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: sqTab, ExecID: "sq4", ConnectionID: sqConn.ID, Database: "main",
		ExpectedContextVersion: sq3.ContextVersion,
		SQL:                    "RELEASE SAVEPOINT sp_commit;", RunMode: "all", PageSize: 10,
	})
	if err != nil || sq4.Error != nil || sq4.SessionState != dto.SessionAliveIdle {
		t.Fatalf("SQLite outer SAVEPOINT RELEASE expected Idle, err=%v resp=%+v", err, sq4)
	}
	if sq4.SchemaChanges == nil || len(sq4.SchemaChanges.ChangedObjects) == 0 {
		t.Fatalf("SQLite outer SAVEPOINT RELEASE MUST emit SchemaChanges on real commit, got %+v", sq4.SchemaChanges)
	}
}

type writeBlockingConn struct {
	net.Conn
	blockNext atomic.Bool
	entered   chan struct{}
	once      sync.Once
	mu        sync.Mutex
	deadline  time.Time
	wakeCh    chan struct{}
}

func newWriteBlockingConn(inner net.Conn) *writeBlockingConn {
	return &writeBlockingConn{
		Conn:    inner,
		entered: make(chan struct{}),
		wakeCh:  make(chan struct{}),
	}
}

func (w *writeBlockingConn) SetDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadline = t
	if !t.IsZero() && !t.After(time.Now()) {
		select {
		case <-w.wakeCh:
		default:
			close(w.wakeCh)
		}
	}
	w.mu.Unlock()
	return w.Conn.SetDeadline(t)
}

func (w *writeBlockingConn) Write(p []byte) (int, error) {
	if w.blockNext.CompareAndSwap(true, false) {
		w.once.Do(func() { close(w.entered) })
		<-w.wakeCh
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: context.DeadlineExceeded}
	}
	return w.Conn.Write(p)
}

func TestRealPG_BrowseCountGuard_EmptyCompletionCatalog_And_FlushCancelReleasesLock(t *testing.T) {
	_ = requireRealDBsAndCerts(t)
	ctx := context.Background()

	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := time.Now().UnixNano() % 1_000_000_000
	sMain := fmt.Sprintf("r8_cnt_m_%d", suffix)
	sMoved := fmt.Sprintf("r8_cnt_mv_%d", suffix)
	sFake := fmt.Sprintf("r8_cnt_f_%d", suffix)
	t.Cleanup(func() {
		bg := context.Background()
		for _, s := range []string{sMain, sMoved, sFake} {
			if _, e := adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s)); e != nil {
				t.Errorf("cleanup drop schema %s: %v", s, e)
			}
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sMain),
		fmt.Sprintf(`CREATE SCHEMA %s`, sFake),
		fmt.Sprintf(`CREATE TABLE %s.items (id INT PRIMARY KEY, name TEXT NOT NULL)`, sMain),
		fmt.Sprintf(`CREATE TABLE %s.items (id INT PRIMARY KEY, name TEXT NOT NULL)`, sFake),
		fmt.Sprintf(`INSERT INTO %s.items VALUES (1,'f1'),(2,'f2'),(3,'f3'),(4,'f4'),(5,'f5')`, sFake),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s, %s TO sqlm_rw`, sMain, sFake),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s, %s TO sqlm_rw`, sMain, sFake),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 R8 Count/Cat/Flush",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			Username:        pgTarget.rwUser,
			DefaultDatabase: "sqlm_demo",
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	// 1. Issue 9: Concurrent schema swap right before COUNT(*) on an empty 0-row table MUST return TotalKnown=false (NOT decoy's 5)!
	var swapOnce sync.Once
	restoreCountHook := pgdrv.SetGridWriteTestHooks(pgdrv.GridWriteTestHooks{
		BeforeCount: func(_ context.Context) {
			swapOnce.Do(func() {
				_, _ = adminConn.Exec(ctx, fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sMain, sMoved))
				_, _ = adminConn.Exec(ctx, fmt.Sprintf(`ALTER SCHEMA %s RENAME TO %s`, sFake, sMain))
			})
		},
	})
	browseResp, err := stack.querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sMain, Table: "items", Page: 1, PageSize: 20,
	})
	restoreCountHook()
	if err != nil {
		t.Fatalf("BrowseTable during BeforeCount swap: %v", err)
	}
	if len(browseResp.Rows) != 0 {
		t.Fatalf("expected 0 rows from empty original table, got %d", len(browseResp.Rows))
	}
	if browseResp.TotalKnown || browseResp.TotalRows != 0 {
		t.Fatalf("expected TotalKnown=false TotalRows=0 when schema swapped before COUNT(*), got TotalKnown=%v TotalRows=%d", browseResp.TotalKnown, browseResp.TotalRows)
	}

	// 2. Issue 11: FetchCompletionCatalog with empty schema "" MUST return 0 tables (never fall back to public)!
	cat, err := stack.schemaSvc.FetchCompletionCatalog(ctx, conn.ID, "sqlm_demo", "")
	if err != nil {
		t.Fatalf("FetchCompletionCatalog(''): %v", err)
	}
	if cat == nil || len(cat.Tables) != 0 || cat.Schema != "" {
		t.Fatalf("expected empty completion catalog for empty PG schema, got %+v", cat)
	}

	// 3. Issue 10: Grid write Flush() blocked on stalled socket -> canceling ctx interrupts Flush promptly,
	//    releases the PG table lock, and never commits the row!
	var blocker *writeBlockingConn
	opener := pgdrv.NewOpener()
	rawConn, err := opener.Open(ctx, driver.ResolvedConfig{
		ConnectionID: conn.ID,
		Engine:       dto.EnginePostgres,
		Host:         pgTarget.host,
		Port:         pgTarget.port,
		Username:     pgTarget.rwUser,
		Password:     pgTarget.rwPass,
		Database:     "sqlm_demo",
		TLS:          dto.TLSConfig{Mode: "disable"},
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			c, e := d.DialContext(dctx, network, addr)
			if e != nil {
				return nil, e
			}
			blocker = newWriteBlockingConn(c)
			return blocker, nil
		},
	})
	if err != nil {
		t.Fatalf("open pg conn with write-blocking dialer: %v", err)
	}
	defer rawConn.Close()

	tx, err := rawConn.(driver.TableWriteStarter).BeginTableWrite(ctx, driver.WriteTarget{
		Database: "sqlm_demo", Schema: sMoved, Table: "items",
	}, false)
	if err != nil {
		t.Fatalf("BeginTableWrite on %s.items: %v", sMoved, err)
	}

	execCtx, cancelExec := context.WithCancel(ctx)
	var armed sync.Once
	restoreFlushHook := pgdrv.SetGridWriteTestHooks(pgdrv.GridWriteTestHooks{
		BeforeFlush: func(_ context.Context) {
			armed.Do(func() {
				blocker.blockNext.Store(true)
			})
		},
	})
	defer restoreFlushHook()

	execDone := make(chan error, 1)
	go func() {
		_, e := tx.Exec(execCtx, driver.BoundStatement{
			SQL:  fmt.Sprintf(`INSERT INTO %s.items (id, name) VALUES ($1, $2)`, sMoved),
			Args: []any{"99", "blocked_flush"},
		})
		execDone <- e
	}()

	select {
	case <-blocker.entered:
	case <-time.After(3 * time.Second):
		cancelExec()
		t.Fatalf("timed out waiting for Flush() to enter blocked Write")
	}

	cancelExec()
	select {
	case e := <-execDone:
		if e == nil {
			t.Fatalf("expected error after canceling blocked Flush()")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Exec stayed blocked after ctx cancellation during Flush()")
	}

	// Server-side transaction MUST release its ACCESS SHARE lock once socket is closed (retry briefly for server EOF processing).
	lockReleased := false
	for i := 0; i < 30; i++ {
		checkTx, err := adminConn.Begin(ctx)
		if err != nil {
			t.Fatalf("admin begin: %v", err)
		}
		_, lockErr := checkTx.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s.items IN ACCESS EXCLUSIVE MODE NOWAIT`, sMoved))
		_ = checkTx.Rollback(ctx)
		if lockErr == nil {
			lockReleased = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !lockReleased {
		t.Fatalf("expected PG table lock to be released promptly after canceling blocked Flush()")
	}
	var cnt int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.items`, sMoved)).Scan(&cnt); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("expected 0 committed rows after canceled Flush(), got %d", cnt)
	}
}

// TestRealPG_V9_JSONSchemaKnownFalse_ClosedSessionReject_SearchPathConfirm_LockTableSnapshot verifies
// all v9 PostgreSQL P1 fixes against real PG 16:
//  1. P1-1: ExecuteSQLResponse and TabSessionInfo always serialize "currentSchemaKnown":false in JSON
//     (never omitted by omitempty), enabling ROLLBACK after FailedTx and queries after COMMIT AND CHAIN.
//  2. P1-3: Late ExecuteSQL carrying ExpectedContextVersion or ConfirmToken is rejected without recreating
//     a closed TabSession; recreating the same tabID yields a strictly higher monotonic ContextVersion;
//     changing secondary search_path entries while keeping the first schema unchanged advances ContextVersion
//     and invalidates prior high-risk ConfirmTokens.
//  3. P1-4: BEGIN -> LOCK TABLE -> UI SwitchTabSchema (deferred cleanly) -> SET TRANSACTION ISOLATION LEVEL
//     REPEATABLE READ succeeds and sees concurrent commits on the first business SELECT.
func TestRealPG_V9_JSONSchemaKnownFalse_ClosedSessionReject_SearchPathConfirm_LockTableSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	_ = requireRealDBsAndCerts(t)
	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	// Register Close FIRST so LIFO t.Cleanup drops schemas BEFORE closing adminConn.
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := time.Now().UnixNano() % 1_000_000_000
	sPub := fmt.Sprintf("r9_pub_%d", suffix)
	sA := fmt.Sprintf("r9_sa_%d", suffix)
	sB := fmt.Sprintf("r9_sb_%d", suffix)
	t.Cleanup(func() {
		bg := context.Background()
		for _, s := range []string{sPub, sA, sB} {
			if _, e := adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s)); e != nil {
				t.Errorf("cleanup drop schema %s: %v", s, e)
			}
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sPub),
		fmt.Sprintf(`CREATE SCHEMA %s`, sA),
		fmt.Sprintf(`CREATE SCHEMA %s`, sB),
		fmt.Sprintf(`CREATE TABLE %s.lock_items (id INT PRIMARY KEY, label TEXT NOT NULL)`, sPub),
		fmt.Sprintf(`CREATE TABLE %s.v9_target (id INT PRIMARY KEY)`, sA),
		fmt.Sprintf(`CREATE TABLE %s.v9_target (id INT PRIMARY KEY)`, sB),
		fmt.Sprintf(`INSERT INTO %s.v9_target VALUES (1)`, sA),
		fmt.Sprintf(`INSERT INTO %s.v9_target VALUES (1)`, sB),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s, %s, %s TO sqlm_rw`, sPub, sA, sB),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s, %s, %s TO sqlm_rw`, sPub, sA, sB),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 V9 Prod",
		Driver:   dto.EnginePostgres,
		EnvColor: "red",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			DefaultDatabase: "sqlm_demo",
			Username:        pgTarget.rwUser,
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	// --- Part 1 (P1-1): Real Go JSON serialization keeps "currentSchemaKnown":false on FailedTx & COMMIT AND CHAIN ---
	tabJSON := fmt.Sprintf("tab-v9-json-%d", suffix)
	infoJ, err := stack.querySvc.OpenTabSession(ctx, tabJSON, conn.ID, "sqlm_demo", sPub)
	if err != nil {
		t.Fatalf("OpenTabSession json tab: %v", err)
	}

	rBegin, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: infoJ.ContextVersion, SQL: "BEGIN;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rBegin.Error != nil {
		t.Fatalf("BEGIN failed: err=%v respErr=%+v", err, rBegin)
	}

	// Trigger FailedTx inside transaction
	rFail, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: rBegin.CurrentSchema,
		ExpectedContextVersion: rBegin.ContextVersion, SQL: "SELECT * FROM does_not_exist_v9_tbl;", RunMode: "all", PageSize: 50,
	})
	if err != nil {
		t.Fatalf("ExecuteSQL fail-tx transport err: %v", err)
	}
	if rFail.SessionState != dto.SessionAliveFailedTx || rFail.CurrentSchemaKnown {
		t.Fatalf("expected SessionAliveFailedTx with CurrentSchemaKnown=false, got state=%s known=%v", rFail.SessionState, rFail.CurrentSchemaKnown)
	}
	rawFailJSON, err := json.Marshal(rFail)
	if err != nil {
		t.Fatalf("marshal rFail: %v", err)
	}
	if !strings.Contains(string(rawFailJSON), `"currentSchemaKnown":false`) {
		t.Fatalf("expected raw JSON to contain \"currentSchemaKnown\":false, got %s", string(rawFailJSON))
	}
	// Verify TabSessionInfo JSON also always includes "currentSchemaKnown":false
	curTS, ok := stack.sessMgr.GetTabSession(tabJSON)
	if !ok {
		t.Fatalf("expected tabJSON session to exist")
	}
	rawInfoJSON, err := json.Marshal(curTS.Info())
	if err != nil {
		t.Fatalf("marshal TabSessionInfo: %v", err)
	}
	if !strings.Contains(string(rawInfoJSON), `"currentSchemaKnown":false`) {
		t.Fatalf("expected TabSessionInfo JSON to contain \"currentSchemaKnown\":false, got %s", string(rawInfoJSON))
	}

	// Simulate frontend decoding real Go JSON and issuing ROLLBACK with decoded empty schema
	var decodedFail map[string]any
	if err := json.Unmarshal(rawFailJSON, &decodedFail); err != nil {
		t.Fatalf("unmarshal rFail: %v", err)
	}
	if v, exists := decodedFail["currentSchemaKnown"]; !exists || v != false {
		t.Fatalf("decoded currentSchemaKnown = (%v, exists=%v), want (false, true)", v, exists)
	}
	rRb, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rFail.ContextVersion, SQL: "ROLLBACK;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rRb.Error != nil || rRb.SessionState != dto.SessionAliveIdle || !rRb.CurrentSchemaKnown || rRb.CurrentSchema != sPub {
		t.Fatalf("ROLLBACK after FailedTx failed: err=%v resp=%+v", err, rRb)
	}

	// COMMIT AND CHAIN must also serialize "currentSchemaKnown":false and allow subsequent query with Schema:""
	rBegin2, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rRb.ContextVersion, SQL: "BEGIN;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rBegin2.Error != nil {
		t.Fatalf("BEGIN 2 failed: %v %+v", err, rBegin2)
	}
	rChain, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rBegin2.ContextVersion, SQL: "COMMIT AND CHAIN;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rChain.Error != nil {
		t.Fatalf("COMMIT AND CHAIN failed: %v %+v", err, rChain)
	}
	rawChainJSON, _ := json.Marshal(rChain)
	if !strings.Contains(string(rawChainJSON), `"currentSchemaKnown":false`) {
		t.Fatalf("expected COMMIT AND CHAIN JSON to contain \"currentSchemaKnown\":false, got %s", string(rawChainJSON))
	}
	rAfterChain, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rChain.ContextVersion, SQL: "SELECT 1;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rAfterChain.Error != nil || !rAfterChain.CurrentSchemaKnown || rAfterChain.CurrentSchema != sPub {
		t.Fatalf("first query after COMMIT AND CHAIN failed: err=%v resp=%+v", err, rAfterChain)
	}
	_, _ = stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabJSON, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rAfterChain.ContextVersion, SQL: "ROLLBACK;", RunMode: "all", PageSize: 50,
	})

	// --- Part 2 (P1-3): Closed session reject, monotonic contextVersion across recreate, & search_path confirm invalidation ---
	tabCtx := fmt.Sprintf("tab-v9-ctx-%d", suffix)
	infoC1, err := stack.querySvc.OpenTabSession(ctx, tabCtx, conn.ID, "sqlm_demo", sPub)
	if err != nil {
		t.Fatalf("OpenTabSession tabCtx: %v", err)
	}
	// Set search_path to sPub, sA so unqualified v9_target resolves to sA.v9_target while current_schema() == sPub
	rSetA, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: infoC1.ContextVersion,
		SQL:                    fmt.Sprintf(`SET search_path TO %s, %s;`, sPub, sA),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rSetA.Error != nil {
		t.Fatalf("SET search_path sA failed: %v %+v", err, rSetA)
	}
	rGateA, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rSetA.ContextVersion,
		SQL:                    `DELETE FROM v9_target;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || !rGateA.RequiresConfirm || rGateA.ConfirmToken == "" {
		t.Fatalf("expected high-risk confirm gate for DELETE FROM v9_target, got err=%v resp=%+v", err, rGateA)
	}
	tokA := rGateA.ConfirmToken
	ctxVerA := rSetA.ContextVersion

	// Change ONLY secondary search_path entry (sPub, sA -> sPub, sB): current_schema() stays sPub!
	rSetB, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: ctxVerA,
		SQL:                    fmt.Sprintf(`SET search_path TO %s, %s;`, sPub, sB),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rSetB.Error != nil {
		t.Fatalf("SET search_path sB failed: %v %+v", err, rSetB)
	}
	if rSetB.CurrentSchema != sPub {
		t.Fatalf("expected first schema to remain %s, got %q", sPub, rSetB.CurrentSchema)
	}
	if rSetB.ContextVersion <= ctxVerA {
		t.Fatalf("expected ContextVersion to advance when secondary search_path changed (before=%d after=%d)", ctxVerA, rSetB.ContextVersion)
	}
	// Old ConfirmToken MUST be rejected even if caller passes the updated ContextVersion!
	rStaleTokPath, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rSetB.ContextVersion,
		ConfirmToken:           tokA,
		SQL:                    `DELETE FROM v9_target;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rStaleTokPath.Error == nil || rStaleTokPath.Error.Code != dto.ErrPlanInvalidated || rStaleTokPath.RequiresConfirm || rStaleTokPath.ConfirmToken != "" || len(rStaleTokPath.Statements) != 0 {
		t.Fatalf("expected old ConfirmToken invalidated with ErrPlanInvalidated (no new token) after secondary search_path change, got err=%v resp=%+v", err, rStaleTokPath)
	}

	// Close tabCtx: late requests carrying old ExpectedContextVersion OR old ConfirmToken MUST NOT recreate a session!
	if err := stack.querySvc.CloseTab(tabCtx); err != nil {
		t.Fatalf("CloseTab tabCtx: %v", err)
	}
	rLateVer, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rSetB.ContextVersion,
		SQL:                    `SELECT 1;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rLateVer.Error == nil || rLateVer.Error.Code != dto.ErrSessionLost {
		t.Fatalf("expected ErrSessionLost for late ExpectedContextVersion on closed tab, got err=%v resp=%+v", err, rLateVer)
	}
	if _, exists := stack.sessMgr.GetTabSession(tabCtx); exists {
		t.Fatalf("late ExpectedContextVersion request must NOT recreate closed TabSession")
	}
	rLateTok, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ConfirmToken: tokA,
		SQL:          `DELETE FROM v9_target;`,
		RunMode:      "all", PageSize: 50,
	})
	if err != nil || rLateTok.Error == nil || rLateTok.Error.Code != dto.ErrSessionLost {
		t.Fatalf("expected ErrSessionLost for late ConfirmToken on closed tab, got err=%v resp=%+v", err, rLateTok)
	}
	if _, exists := stack.sessMgr.GetTabSession(tabCtx); exists {
		t.Fatalf("late ConfirmToken request must NOT recreate closed TabSession")
	}

	// Recreate tab with the EXACT SAME tabID -> ContextVersion MUST be strictly greater (never reset to 1)
	infoC2, err := stack.querySvc.OpenTabSession(ctx, tabCtx, conn.ID, "sqlm_demo", sPub)
	if err != nil {
		t.Fatalf("re-OpenTabSession same tabID: %v", err)
	}
	if infoC2.ContextVersion <= rSetB.ContextVersion {
		t.Fatalf("recreated TabSession contextVersion=%d must exceed prior version=%d", infoC2.ContextVersion, rSetB.ContextVersion)
	}
	rOldVerNewSess, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabCtx, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: infoC1.ContextVersion,
		SQL:                    `SELECT 1;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rOldVerNewSess.Error == nil || rOldVerNewSess.Error.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ErrPlanInvalidated for old contextVersion on recreated tabID, got err=%v resp=%+v", err, rOldVerNewSess)
	}
	// Verify both sA.v9_target and sB.v9_target still have 1 row untouched
	for _, s := range []string{sA, sB} {
		var n int
		if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.v9_target`, s)).Scan(&n); err != nil {
			t.Fatalf("count %s.v9_target: %v", s, err)
		}
		if n != 1 {
			t.Fatalf("expected %s.v9_target untouched (1 row), got %d", s, n)
		}
	}

	// --- Part 3 (P1-4): BEGIN -> LOCK TABLE -> UI SwitchTabSchema deferred -> SET TRANSACTION REPEATABLE READ -> concurrent commit visible ---
	tabLock := fmt.Sprintf("tab-v9-lock-%d", suffix)
	infoL, err := stack.querySvc.OpenTabSession(ctx, tabLock, conn.ID, "sqlm_demo", sPub)
	if err != nil {
		t.Fatalf("OpenTabSession tabLock: %v", err)
	}
	rLBegin, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabLock, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: infoL.ContextVersion, SQL: "BEGIN;", RunMode: "all", PageSize: 50,
	})
	if err != nil || rLBegin.Error != nil {
		t.Fatalf("LOCK test BEGIN failed: %v %+v", err, rLBegin)
	}
	rLock, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabLock, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rLBegin.ContextVersion,
		SQL:                    fmt.Sprintf(`LOCK TABLE %s.lock_items IN ACCESS SHARE MODE;`, sPub),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rLock.Error != nil {
		t.Fatalf("LOCK TABLE failed: %v %+v", err, rLock)
	}
	// UI SwitchTabSchema before first query MUST be deferred (not probe current_schema() and steal snapshot)
	if _, swErr := stack.querySvc.SwitchTabSchema(ctx, tabLock, sA); swErr == nil {
		t.Fatalf("expected UI SwitchTabSchema before first snapshot-taking query to be deferred with error")
	}
	// SET TRANSACTION ISOLATION LEVEL REPEATABLE READ MUST STILL SUCCEED (no SQLSTATE 25001!)
	rIso, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabLock, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rLock.ContextVersion,
		SQL:                    `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rIso.Error != nil || len(rIso.Statements) != 1 || rIso.Statements[0].Error != nil {
		t.Fatalf("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ after LOCK TABLE failed: err=%v resp=%+v", err, rIso)
	}
	// Another connection inserts & commits a row BEFORE this transaction's first business SELECT
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.lock_items VALUES (1, 'committed_after_lock')`, sPub)); err != nil {
		t.Fatalf("concurrent insert into lock_items: %v", err)
	}
	// First business SELECT MUST acquire the first snapshot now and see the concurrently committed row (count == 1)
	rFirstSel, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabLock, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sPub,
		ExpectedContextVersion: rIso.ContextVersion,
		SQL:                    fmt.Sprintf(`SELECT COUNT(*) FROM %s.lock_items;`, sPub),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rFirstSel.Error != nil || len(rFirstSel.Statements) != 1 || len(rFirstSel.Statements[0].Rows) != 1 {
		t.Fatalf("first SELECT after LOCK TABLE failed: err=%v resp=%+v", err, rFirstSel)
	}
	if gotCnt := rFirstSel.Statements[0].Rows[0][0].Text; gotCnt != "1" {
		t.Fatalf("REPEATABLE READ first SELECT after LOCK TABLE saw count=%q, want \"1\" (snapshot was stolen early!)", gotCnt)
	}
	// After the first business SELECT took the snapshot, UI SwitchTabSchema is now allowed again!
	swInfo, swErr := stack.querySvc.SwitchTabSchema(ctx, tabLock, sA)
	if swErr != nil || !swInfo.CurrentSchemaKnown || swInfo.CurrentSchema != sA {
		t.Fatalf("expected SwitchTabSchema to succeed after first query took snapshot, got info=%+v err=%v", swInfo, swErr)
	}
	_, _ = stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabLock, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sA,
		ExpectedContextVersion: swInfo.ContextVersion, SQL: "ROLLBACK;", RunMode: "all", PageSize: 50,
	})
}

// TestRealSQLite_V9_SingleQuotedSavepoint_And_OrRollbackVsAbortTxState verifies real SQLite behavior for:
//  1. Single-quoted savepoint names (SAVEPOINT 'sp”v9', ROLLBACK TO 'sp_rb', RELEASE 'sp”v9') opening/closing
//     transactions and buffering/discarding DDL accurately.
//  2. Normal constraint error (ON CONFLICT ABORT) keeps SessionAliveInTx and preserves buffered DDL until COMMIT.
//  3. INSERT OR ROLLBACK constraint error rolls back the entire transaction via sqlite3_rollback_hook, resets
//     SessionState to SessionAliveIdle, discards rolled-back DDL, and lets subsequent autocommit DDL report immediately.
func TestRealSQLite_V9_SingleQuotedSavepoint_And_OrRollbackVsAbortTxState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stack := newRealGridStack(t)
	dbFile := filepath.Join(t.TempDir(), "v9_sqlite_sp.db")
	if err := os.WriteFile(dbFile, nil, 0o600); err != nil {
		t.Fatalf("create sqlite file: %v", err)
	}
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "SQLite V9 Savepoint & OR ROLLBACK",
		Driver:   dto.EngineSQLite,
		EnvColor: "green",
		Params:   dto.ConnectionParams{FilePath: dbFile},
	})
	if err != nil {
		t.Fatalf("save sqlite conn: %v", err)
	}
	tabID := "tab-v9-sqlite"
	if _, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "", ""); err != nil {
		t.Fatalf("OpenTabSession sqlite: %v", err)
	}

	execSQL := func(sqlText string) *dto.ExecuteSQLResponse {
		t.Helper()
		resp, e := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ConnectionID: conn.ID, SQL: sqlText, RunMode: "all", PageSize: 50,
		})
		if e != nil {
			t.Fatalf("ExecuteSQL(%q) transport err: %v", sqlText, e)
		}
		return resp
	}

	// 1. Single-quoted savepoint name with escaped quote: SAVEPOINT 'sp''v9' -> DDL buffered -> RELEASE 'sp''v9' publishes DDL
	r1 := execSQL("SAVEPOINT 'sp''v9';")
	if r1.SessionState != dto.SessionAliveInTx {
		t.Fatalf("SAVEPOINT 'sp''v9' state=%s, want alive_in_tx", r1.SessionState)
	}
	r2 := execSQL("CREATE TABLE t_sp_q (id INT PRIMARY KEY);")
	if r2.SessionState != dto.SessionAliveInTx || (r2.SchemaChanges != nil && len(r2.SchemaChanges.ChangedObjects) > 0) {
		t.Fatalf("DDL inside single-quoted savepoint should be buffered, got state=%s changes=%+v", r2.SessionState, r2.SchemaChanges)
	}
	r3 := execSQL("RELEASE 'sp''v9';")
	if r3.SessionState != dto.SessionAliveIdle || r3.SchemaChanges == nil || len(r3.SchemaChanges.ChangedObjects) == 0 {
		t.Fatalf("RELEASE 'sp''v9' should commit & publish DDL, got state=%s changes=%+v", r3.SessionState, r3.SchemaChanges)
	}

	// 1b. Single-quoted savepoint rollback discards rolled-back DDL
	_ = execSQL("SAVEPOINT 'sp_rb';")
	_ = execSQL("CREATE TABLE t_sp_discard (id INT);")
	_ = execSQL("ROLLBACK TO 'sp_rb';")
	rRelRb := execSQL("RELEASE 'sp_rb';")
	if rRelRb.SessionState != dto.SessionAliveIdle || (rRelRb.SchemaChanges != nil && len(rRelRb.SchemaChanges.ChangedObjects) > 0) {
		t.Fatalf("rolled-back single-quoted savepoint must not publish DDL, got state=%s changes=%+v", rRelRb.SessionState, rRelRb.SchemaChanges)
	}

	// 2. Normal constraint error (ON CONFLICT ABORT) keeps tx alive & preserves DDL until COMMIT
	_ = execSQL("BEGIN;")
	_ = execSQL("CREATE TABLE t_abort (id INT PRIMARY KEY);")
	_ = execSQL("INSERT INTO t_abort VALUES (1);")
	rAbortErr := execSQL("INSERT INTO t_abort VALUES (1);")
	if len(rAbortErr.Statements) != 1 || rAbortErr.Statements[0].Error == nil {
		t.Fatalf("expected PK constraint error on duplicate INSERT, got %+v", rAbortErr)
	}
	if rAbortErr.SessionState != dto.SessionAliveInTx {
		t.Fatalf("normal ON CONFLICT ABORT must keep SessionAliveInTx, got %s", rAbortErr.SessionState)
	}
	rAbortCommit := execSQL("COMMIT;")
	if rAbortCommit.SessionState != dto.SessionAliveIdle || rAbortCommit.SchemaChanges == nil || len(rAbortCommit.SchemaChanges.ChangedObjects) == 0 {
		t.Fatalf("COMMIT after normal ABORT error must publish t_abort DDL, got state=%s changes=%+v", rAbortCommit.SessionState, rAbortCommit.SchemaChanges)
	}

	// 3. INSERT OR ROLLBACK rolls back the ENTIRE transaction -> SessionAliveIdle, discards t_orb DDL, next DDL reports immediately!
	_ = execSQL("BEGIN;")
	_ = execSQL("CREATE TABLE t_orb (id INT PRIMARY KEY);")
	_ = execSQL("INSERT INTO t_orb VALUES (1);")
	rOrbErr := execSQL("INSERT OR ROLLBACK INTO t_orb VALUES (1);")
	if len(rOrbErr.Statements) != 1 || rOrbErr.Statements[0].Error == nil {
		t.Fatalf("expected PK constraint error on INSERT OR ROLLBACK, got %+v", rOrbErr)
	}
	if rOrbErr.SessionState != dto.SessionAliveIdle {
		t.Fatalf("INSERT OR ROLLBACK must transition session back to SessionAliveIdle, got %s", rOrbErr.SessionState)
	}
	if rOrbErr.SchemaChanges != nil && len(rOrbErr.SchemaChanges.ChangedObjects) > 0 {
		t.Fatalf("INSERT OR ROLLBACK must discard rolled-back t_orb DDL, got %+v", rOrbErr.SchemaChanges)
	}
	// Subsequent DDL executes in autocommit (SessionAliveIdle) and MUST immediately publish SchemaChanges (not buffered!)
	rAfterOrb := execSQL("CREATE TABLE t_after_orb (id INT);")
	if rAfterOrb.SessionState != dto.SessionAliveIdle || rAfterOrb.SchemaChanges == nil || len(rAfterOrb.SchemaChanges.ChangedObjects) == 0 {
		t.Fatalf("autocommit DDL after INSERT OR ROLLBACK must immediately publish SchemaChanges, got state=%s changes=%+v", rAfterOrb.SessionState, rAfterOrb.SchemaChanges)
	}
}

// createTempPGDatabasesWithCleanup creates each temporary PG database and IMMEDIATELY registers its
// own t.Cleanup callback upon success, so a failure creating a later database never leaks earlier ones
// AND never drops a pre-existing database whose CREATE DATABASE failed.
func createTempPGDatabasesWithCleanup(t *testing.T, ctx context.Context, adminConn *pgx.Conn, names []string) error {
	t.Helper()
	for _, dbName := range names {
		if _, err := adminConn.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s OWNER sqlm_rw`, dbName)); err != nil {
			return fmt.Errorf("create db %s: %w", dbName, err)
		}
		created := dbName
		t.Cleanup(func() {
			bg := context.Background()
			if _, e := adminConn.Exec(bg, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, created); e != nil {
				t.Errorf("cleanup terminate backends for %s: %v", created, e)
			}
			if _, e := adminConn.Exec(bg, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, created)); e != nil {
				t.Errorf("cleanup drop database %s: %v", created, e)
			}
		})
	}
	return nil
}

// TestRealPG_V10_LiveSearchPathConfirm_CrossConnVisibility_ExplicitOpen_And_DoublePreSnapshotSet verifies:
//  1. Explicit-schema OpenTabSession syncs BOTH currentSchema and currentSearchPath immediately.
//  2. Two PG connections: changing secondary schema visibility (REVOKE USAGE on sA) while a production
//     high-risk confirmation is open invalidates the old ConfirmToken on live verification (0 rows deleted
//     from either sA or sB), even though current_schema() stays "common".
//  3. Stable path allows normal confirmation execution.
//  4. Implicit pg_temp shadowing (CREATE TEMP TABLE) changes current_schemas(true) and invalidates old tokens.
//  5. Two consecutive pre-snapshot SET LOCAL search_path statements advance contextVersion on BOTH the first
//     and second modification (even while already unknown), and old confirms are never consumed before first snapshot.
func TestRealPG_V10_LiveSearchPathConfirm_CrossConnVisibility_ExplicitOpen_And_DoublePreSnapshotSet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	_ = requireRealDBsAndCerts(t)
	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	suffix := time.Now().UnixNano() % 1_000_000_000
	sCommon := fmt.Sprintf("r10_cmn_%d", suffix)
	sA := fmt.Sprintf("r10_sa_%d", suffix)
	sB := fmt.Sprintf("r10_sb_%d", suffix)
	t.Cleanup(func() {
		bg := context.Background()
		for _, s := range []string{sCommon, sA, sB} {
			if _, e := adminConn.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s)); e != nil {
				t.Errorf("cleanup drop schema %s: %v", s, e)
			}
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sCommon),
		fmt.Sprintf(`CREATE SCHEMA %s`, sA),
		fmt.Sprintf(`CREATE SCHEMA %s`, sB),
		fmt.Sprintf(`CREATE TABLE %s.v10_t (id INT PRIMARY KEY)`, sA),
		fmt.Sprintf(`CREATE TABLE %s.v10_t (id INT PRIMARY KEY)`, sB),
		fmt.Sprintf(`INSERT INTO %s.v10_t VALUES (1)`, sA),
		fmt.Sprintf(`INSERT INTO %s.v10_t VALUES (1)`, sB),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s, %s, %s TO sqlm_rw`, sCommon, sA, sB),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s, %s, %s TO sqlm_rw`, sCommon, sA, sB),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 V10 Prod LivePath",
		Driver:   dto.EnginePostgres,
		EnvColor: "red",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			DefaultDatabase: "sqlm_demo",
			Username:        pgTarget.rwUser,
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	// 1. Explicit-schema OpenTabSession MUST sync BOTH currentSchema and currentSearchPath immediately!
	tabID := fmt.Sprintf("tab-v10-hr-%d", suffix)
	infoOpen, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "sqlm_demo", sCommon)
	if err != nil {
		t.Fatalf("OpenTabSession explicit %s: %v", sCommon, err)
	}
	if !infoOpen.CurrentSchemaKnown || infoOpen.CurrentSchema != sCommon {
		t.Fatalf("expected CurrentSchema=%s known=true, got %+v", sCommon, infoOpen)
	}
	ts, ok := stack.sessMgr.GetTabSession(tabID)
	if !ok {
		t.Fatalf("expected TabSession to exist")
	}
	if !strings.Contains(ts.CurrentSearchPath(), sCommon) {
		t.Fatalf("expected CurrentSearchPath after explicit OpenTabSession to include %s, got %q", sCommon, ts.CurrentSearchPath())
	}

	// Set search_path to sCommon, sA, sB (sCommon has no v10_t; sA and sB both have v10_t).
	rSetPath, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: infoOpen.ContextVersion,
		SQL:                    fmt.Sprintf(`SET search_path TO %s, %s, %s;`, sCommon, sA, sB),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rSetPath.Error != nil {
		t.Fatalf("SET search_path failed: %v %+v", err, rSetPath)
	}

	// 2. Request confirm for unqualified DELETE FROM v10_t -> receive tok1
	rGate1, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: rSetPath.ContextVersion,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || !rGate1.RequiresConfirm || rGate1.ConfirmToken == "" {
		t.Fatalf("expected confirm gate tok1, got err=%v resp=%+v", err, rGate1)
	}
	if rGate1.ConfirmContextChanged || !slices.Equal(rGate1.EffectiveSearchPath, []string{"pg_catalog", sCommon, sA, sB}) || len(rGate1.PreviousSearchPath) != 0 {
		t.Fatalf("expected unchanged ordered EffectiveSearchPath on rGate1, got changed=%v eff=%v prev=%v", rGate1.ConfirmContextChanged, rGate1.EffectiveSearchPath, rGate1.PreviousSearchPath)
	}
	tok1 := rGate1.ConfirmToken

	// Connection 2 revokes USAGE on sA while confirm dialog is open (current_schema() is STILL sCommon!)
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`REVOKE USAGE ON SCHEMA %s FROM sqlm_rw`, sA)); err != nil {
		t.Fatalf("revoke usage on %s: %v", sA, err)
	}
	// Replaying tok1 MUST fail live check (0 statements executed, BOTH tables intact!)
	rStaleCross, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: rGate1.ContextVersion,
		ConfirmToken:           tok1,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rStaleCross.Error == nil || rStaleCross.Error.Code != dto.ErrPlanInvalidated || rStaleCross.RequiresConfirm || rStaleCross.ConfirmToken != "" || len(rStaleCross.Statements) != 0 || rStaleCross.ContextVersion <= rGate1.ContextVersion {
		t.Fatalf("expected old confirm invalidated by cross-conn visibility change with ErrPlanInvalidated (no new token), got err=%v resp=%+v", err, rStaleCross)
	}
	if !slices.Equal(rStaleCross.EffectiveSearchPath, []string{"pg_catalog", sCommon, sB}) {
		t.Fatalf("expected live EffectiveSearchPath without revoked %s on rStaleCross, got %v", sA, rStaleCross.EffectiveSearchPath)
	}
	countTable := func(sch string) int {
		t.Helper()
		var n int
		if e := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.v10_t`, sch)).Scan(&n); e != nil {
			t.Fatalf("count %s.v10_t: %v", sch, e)
		}
		return n
	}
	if countTable(sA) != 1 || countTable(sB) != 1 {
		t.Fatalf("expected BOTH %s.v10_t and %s.v10_t intact (1 row each), got sA=%d sB=%d", sA, sB, countTable(sA), countTable(sB))
	}

	// 3. Secondary path changes BEFORE token issue (GRANT USAGE back while current_schema() stays sCommon):
	//    backend MUST report ConfirmContextChanged=true with both ordered EffectiveSearchPath and PreviousSearchPath!
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO sqlm_rw`, sA)); err != nil {
		t.Fatalf("grant usage back on %s: %v", sA, err)
	}
	rGate2, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: rStaleCross.ContextVersion,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || !rGate2.RequiresConfirm || rGate2.ConfirmToken == "" {
		t.Fatalf("expected confirm gate tok2, got err=%v resp=%+v", err, rGate2)
	}
	if !rGate2.ConfirmContextChanged || !slices.Equal(rGate2.EffectiveSearchPath, []string{"pg_catalog", sCommon, sA, sB}) || !slices.Equal(rGate2.PreviousSearchPath, []string{"pg_catalog", sCommon, sB}) {
		t.Fatalf("expected ConfirmContextChanged=true with ordered current/previous search_path on rGate2, got changed=%v eff=%v prev=%v", rGate2.ConfirmContextChanged, rGate2.EffectiveSearchPath, rGate2.PreviousSearchPath)
	}
	rExec2, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: rGate2.ContextVersion,
		ConfirmToken:           rGate2.ConfirmToken,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rExec2.Error != nil || rExec2.RequiresConfirm || len(rExec2.Statements) != 1 {
		t.Fatalf("expected stable-path confirm to execute cleanly, got err=%v resp=%+v", err, rExec2)
	}
	if countTable(sA) != 0 || countTable(sB) != 1 {
		t.Fatalf("expected sA deleted (0) and sB untouched (1), got sA=%d sB=%d", countTable(sA), countTable(sB))
	}

	// 4. Implicit pg_temp shadowing invalidates prior token via current_schemas(true)
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.v10_t VALUES (2)`, sA)); err != nil {
		t.Fatalf("reseed sA.v10_t: %v", err)
	}
	rGateTemp, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: rExec2.ContextVersion,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || !rGateTemp.RequiresConfirm || rGateTemp.ConfirmToken == "" {
		t.Fatalf("expected confirm gate tokTemp, got err=%v resp=%+v", err, rGateTemp)
	}
	rTempCreate, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sCommon,
		ExpectedContextVersion: rGateTemp.ContextVersion,
		SQL:                    `CREATE TEMP TABLE v10_temp_shadow (id INT);`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rTempCreate.Error != nil {
		t.Fatalf("CREATE TEMP TABLE failed: %v %+v", err, rTempCreate)
	}
	if rTempCreate.ContextVersion <= rGateTemp.ContextVersion {
		t.Fatalf("expected ContextVersion to advance when implicit pg_temp schema entered current_schemas(true) (before=%d after=%d)", rGateTemp.ContextVersion, rTempCreate.ContextVersion)
	}
	rStaleTemp, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: rTempCreate.CurrentSchema,
		ExpectedContextVersion: rTempCreate.ContextVersion,
		ConfirmToken:           rGateTemp.ConfirmToken,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rStaleTemp.Error == nil || rStaleTemp.Error.Code != dto.ErrPlanInvalidated || rStaleTemp.RequiresConfirm || rStaleTemp.ConfirmToken != "" || len(rStaleTemp.Statements) != 0 {
		t.Fatalf("expected old confirm rejected with ErrPlanInvalidated (no new token) after implicit pg_temp creation, got err=%v resp=%+v", err, rStaleTemp)
	}
	if len(rStaleTemp.EffectiveSearchPath) == 0 || !strings.HasPrefix(rStaleTemp.EffectiveSearchPath[0], "pg_temp_") {
		t.Fatalf("expected live EffectiveSearchPath to start with implicit pg_temp_* after CREATE TEMP TABLE, got %v", rStaleTemp.EffectiveSearchPath)
	}

	// 5. Two consecutive pre-snapshot SET LOCAL search_path statements BOTH advance contextVersion,
	//    and consuming any old ConfirmToken before first snapshot is refused without taking a snapshot!
	rBeg, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: rStaleTemp.CurrentSchema,
		ExpectedContextVersion: rStaleTemp.ContextVersion,
		SQL:                    `BEGIN;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rBeg.Error != nil {
		t.Fatalf("BEGIN failed: %v %+v", err, rBeg)
	}
	rSet1, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: rBeg.CurrentSchema,
		ExpectedContextVersion: rBeg.ContextVersion,
		SQL:                    fmt.Sprintf(`SET LOCAL search_path TO %s, %s;`, sCommon, sA),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rSet1.Error != nil || rSet1.CurrentSchemaKnown || rSet1.ContextVersion <= rBeg.ContextVersion {
		t.Fatalf("1st pre-snapshot SET LOCAL failed: err=%v resp=%+v", err, rSet1)
	}
	rSet2, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rSet1.ContextVersion,
		SQL:                    fmt.Sprintf(`SET LOCAL search_path TO %s, %s;`, sCommon, sB),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rSet2.Error != nil || rSet2.CurrentSchemaKnown {
		t.Fatalf("2nd pre-snapshot SET LOCAL failed: err=%v resp=%+v", err, rSet2)
	}
	if rSet2.ContextVersion <= rSet1.ContextVersion {
		t.Fatalf("2nd pre-snapshot SET LOCAL while already unknown MUST still advance ContextVersion (set1=%d set2=%d)", rSet1.ContextVersion, rSet2.ContextVersion)
	}
	// Attempting to request OR consume a high-risk confirmation before first snapshot MUST be refused
	// (ErrPlanInvalidated, RequiresConfirm==false, 0 executed) without stealing the first snapshot!
	rUnverifiedReq, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rSet2.ContextVersion,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rUnverifiedReq.Error == nil || rUnverifiedReq.Error.Code != dto.ErrPlanInvalidated || rUnverifiedReq.RequiresConfirm || len(rUnverifiedReq.Statements) != 0 {
		t.Fatalf("expected unverified pre-snapshot high-risk request refused without issuing token, got err=%v resp=%+v", err, rUnverifiedReq)
	}
	rUnverifiedHR, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rSet2.ContextVersion,
		ConfirmToken:           rGate2.ConfirmToken,
		SQL:                    `DELETE FROM v10_t;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rUnverifiedHR.Error == nil || rUnverifiedHR.Error.Code != dto.ErrPlanInvalidated || rUnverifiedHR.RequiresConfirm || len(rUnverifiedHR.Statements) != 0 {
		t.Fatalf("expected unverified pre-snapshot high-risk confirm refused, got err=%v resp=%+v", err, rUnverifiedHR)
	}
	// Verify snapshot was STILL NOT stolen: SET TRANSACTION ISOLATION LEVEL REPEATABLE READ succeeds!
	rIsoCheck, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rSet2.ContextVersion,
		SQL:                    `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ;`,
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rIsoCheck.Error != nil || len(rIsoCheck.Statements) != 1 || rIsoCheck.Statements[0].Error != nil {
		t.Fatalf("SET TRANSACTION after refused pre-snapshot high-risk must succeed (snapshot not stolen), got err=%v resp=%+v", err, rIsoCheck)
	}
	_, _ = stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: "",
		ExpectedContextVersion: rIsoCheck.ContextVersion, SQL: `ROLLBACK;`, RunMode: "all", PageSize: 50,
	})
}

// TestRealPG_V10_WithHoldCursorFetchMove_And_FailedSetSavepoint_PreserveFirstSnapshot verifies both P1-2 paths:
//  1. WITH HOLD cursor FETCH / MOVE in a new transaction does NOT trigger internal schema probe or steal snapshot.
//  2. Errored SET inside SAVEPOINT -> ROLLBACK TO SAVEPOINT -> RELEASE SAVEPOINT preserves txBeforeFirstQuery
//     so SET TRANSACTION ISOLATION LEVEL REPEATABLE READ succeeds and first SELECT sees concurrent commits.
func TestRealPG_V10_WithHoldCursorFetchMove_And_FailedSetSavepoint_PreserveFirstSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	_ = requireRealDBsAndCerts(t)
	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminConn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	sch := fmt.Sprintf("r10_snap_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		if _, e := adminConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, sch)); e != nil {
			t.Errorf("cleanup drop schema %s: %v", sch, e)
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sch),
		fmt.Sprintf(`CREATE TABLE %s.snap_t (id INT PRIMARY KEY, note TEXT NOT NULL)`, sch),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s TO sqlm_rw`, sch),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA %s TO sqlm_rw`, sch),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 V10 Snapshot Paths",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			DefaultDatabase: "sqlm_demo",
			Username:        pgTarget.rwUser,
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	tabID := fmt.Sprintf("tab-v10-snap-%d", time.Now().UnixNano()%1_000_000_000)
	info, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "sqlm_demo", sch)
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	curCtxVer := info.ContextVersion
	curSchema := info.CurrentSchema

	run := func(sqlText string, expectStmtErr bool) *dto.ExecuteSQLResponse {
		t.Helper()
		resp, e := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: curSchema,
			ExpectedContextVersion: curCtxVer, SQL: sqlText, RunMode: "all", PageSize: 50,
		})
		if e != nil {
			t.Fatalf("ExecuteSQL(%q) transport err: %v", sqlText, e)
		}
		if !expectStmtErr && (resp.Error != nil || (len(resp.Statements) > 0 && resp.Statements[len(resp.Statements)-1].Error != nil)) {
			t.Fatalf("ExecuteSQL(%q) unexpected err: %+v", sqlText, resp)
		}
		curCtxVer = resp.ContextVersion
		if resp.CurrentSchemaKnown {
			curSchema = resp.CurrentSchema
		} else {
			curSchema = ""
		}
		return resp
	}

	// Path A: WITH HOLD cursor FETCH and MOVE before SET TRANSACTION ISOLATION LEVEL REPEATABLE READ
	run("BEGIN; DECLARE hold_cur CURSOR WITH HOLD FOR SELECT 10 UNION ALL SELECT 20; COMMIT;", false)
	run("BEGIN;", false)
	run("FETCH 1 FROM hold_cur;", false)
	run("MOVE 1 IN hold_cur;", false)
	run("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ;", false)
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.snap_t VALUES (1, 'after_hold_fetch_move')`, sch)); err != nil {
		t.Fatalf("concurrent insert 1: %v", err)
	}
	rSelA := run(fmt.Sprintf(`SELECT COUNT(*) FROM %s.snap_t;`, sch), false)
	if got := rSelA.Statements[0].Rows[0][0].Text; got != "1" {
		t.Fatalf("Path A (WITH HOLD FETCH/MOVE): expected first SELECT to see count=1, got %q (snapshot was stolen!)", got)
	}
	run("COMMIT;", false)
	run("CLOSE hold_cur;", false)

	// Path B: Errored SET inside SAVEPOINT -> ROLLBACK TO SAVEPOINT -> RELEASE -> SET TRANSACTION REPEATABLE READ
	run("BEGIN;", false)
	run("SAVEPOINT sp1;", false)
	rBadSet := run("SET hesper_invalid_guc_v10 = 'boom';", true)
	if rBadSet.SessionState != dto.SessionAliveFailedTx {
		t.Fatalf("expected SessionAliveFailedTx after invalid SET, got %s", rBadSet.SessionState)
	}
	rRbSp := run("ROLLBACK TO SAVEPOINT sp1;", false)
	if rRbSp.SessionState != dto.SessionAliveInTx {
		t.Fatalf("expected SessionAliveInTx after ROLLBACK TO SAVEPOINT, got %s", rRbSp.SessionState)
	}
	run("RELEASE SAVEPOINT sp1;", false)
	run("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ;", false)
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.snap_t VALUES (2, 'after_failed_set_sp')`, sch)); err != nil {
		t.Fatalf("concurrent insert 2: %v", err)
	}
	rSelB := run(fmt.Sprintf(`SELECT COUNT(*) FROM %s.snap_t;`, sch), false)
	if got := rSelB.Statements[0].Rows[0][0].Text; got != "2" {
		t.Fatalf("Path B (failed SET + ROLLBACK TO SAVEPOINT): expected first SELECT to see count=2, got %q (snapshot was stolen!)", got)
	}
	run("COMMIT;", false)
}

// TestRealPG_V10_TxSetLocalDDL_DoesNotMisattributeToPublic_And_PartialCreateCleanup verifies:
//  1. P2-1: BEGIN; SET LOCAL search_path TO analytics; CREATE TABLE ...; COMMIT; does NOT misattribute
//     ChangedObjects to the post-COMMIT default schema (public); it reports Schema:"" so all loaded schemas
//     refresh, and the new table actually resides in analytics.
//  2. P3: createTempPGDatabasesWithCleanup drops DB1 when creating DB2 fails (e.g. colliding with a pre-existing DB),
//     while leaving the pre-existing DB completely untouched.
func TestRealPG_V10_TxSetLocalDDL_DoesNotMisattributeToPublic_And_PartialCreateCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	_ = requireRealDBsAndCerts(t)
	var pgTarget *realDBTarget
	for i := range realDBTargets() {
		tgt := realDBTargets()[i]
		if tgt.engine == dto.EnginePostgres {
			pgTarget = &tgt
			break
		}
	}
	if pgTarget == nil {
		t.Skip("postgres target not configured")
	}

	adminDemo, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/sqlm_demo?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 admin demo: %v", err)
	}
	t.Cleanup(func() { _ = adminDemo.Close(context.Background()) })

	suffix := time.Now().UnixNano() % 1_000_000_000
	sDef := fmt.Sprintf("r10_def_%d", suffix)
	sAna := fmt.Sprintf("r10_ana_%d", suffix)
	t.Cleanup(func() {
		bg := context.Background()
		for _, s := range []string{sDef, sAna} {
			if _, e := adminDemo.Exec(bg, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, s)); e != nil {
				t.Errorf("cleanup drop schema %s: %v", s, e)
			}
		}
	})
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s`, sDef),
		fmt.Sprintf(`CREATE SCHEMA %s`, sAna),
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON SCHEMA %s, %s TO sqlm_rw`, sDef, sAna),
	} {
		if _, err := adminDemo.Exec(ctx, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}

	stack := newRealGridStack(t)
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "PG16 V10 TxSetLocal DDL",
		Driver:   dto.EnginePostgres,
		EnvColor: "green",
		Password: pgTarget.rwPass,
		Params: dto.ConnectionParams{
			Host:            pgTarget.host,
			Port:            pgTarget.port,
			DefaultDatabase: "sqlm_demo",
			Username:        pgTarget.rwUser,
			TLS:             dto.TLSConfig{Mode: "disable"},
		},
	})
	if err != nil {
		t.Fatalf("save conn: %v", err)
	}

	// 1. P2-1: Default schema is sDef; inside tx SET LOCAL search_path TO sAna -> CREATE TABLE v10_local_tbl -> COMMIT.
	tabID := fmt.Sprintf("tab-v10-ddl-%d", suffix)
	info, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "sqlm_demo", sDef)
	if err != nil {
		t.Fatalf("OpenTabSession: %v", err)
	}
	rBatch, err := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: tabID, ConnectionID: conn.ID, Database: "sqlm_demo", Schema: sDef,
		ExpectedContextVersion: info.ContextVersion,
		SQL:                    fmt.Sprintf(`BEGIN; SET LOCAL search_path TO %s; CREATE TABLE v10_local_tbl (id INT PRIMARY KEY); COMMIT;`, sAna),
		RunMode:                "all", PageSize: 50,
	})
	if err != nil || rBatch.Error != nil {
		t.Fatalf("tx SET LOCAL + CREATE TABLE + COMMIT failed: err=%v resp=%+v", err, rBatch)
	}
	if rBatch.CurrentSchema != sDef || !rBatch.CurrentSchemaKnown {
		t.Fatalf("expected post-COMMIT schema restored to %s, got %q known=%v", sDef, rBatch.CurrentSchema, rBatch.CurrentSchemaKnown)
	}
	if rBatch.SchemaChanges == nil || len(rBatch.SchemaChanges.ChangedObjects) == 0 {
		t.Fatalf("expected non-empty ChangedObjects on COMMIT, got %+v", rBatch.SchemaChanges)
	}
	sawUnknownScope := false
	for _, sc := range rBatch.SchemaChanges.ChangedObjects {
		if sc.Database == "sqlm_demo" && sc.Schema == sDef {
			t.Fatalf("unqualified DDL created under SET LOCAL %s must NOT be misattributed to post-COMMIT schema %s: %+v", sAna, sDef, rBatch.SchemaChanges.ChangedObjects)
		}
		if sc.Database == "sqlm_demo" && sc.Schema == "" {
			sawUnknownScope = true
		}
	}
	if !sawUnknownScope {
		t.Fatalf("expected ChangedObjects to contain {Database: sqlm_demo, Schema: \"\"} for unknown-schema DDL, got %+v", rBatch.SchemaChanges.ChangedObjects)
	}
	// Verify v10_local_tbl actually exists in sAna (via SchemaService.ListTables) and NOT in sDef!
	anaTables, err := stack.schemaSvc.ListTables(ctx, conn.ID, "sqlm_demo", sAna)
	if err != nil {
		t.Fatalf("ListTables(%s): %v", sAna, err)
	}
	foundInAna := false
	for _, tbl := range anaTables {
		if tbl.Name == "v10_local_tbl" {
			foundInAna = true
		}
	}
	if !foundInAna {
		t.Fatalf("expected v10_local_tbl to appear in %s, got %+v", sAna, anaTables)
	}

	// 2. P3: Partial DB creation cleanup test — create preDB first, then run a subtest where DB1 succeeds and DB2
	//    collides with preDB; after the subtest finishes, DB1 MUST be dropped and preDB MUST still exist!
	adminPG, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:sqlm_pg_pw@%s:%d/postgres?sslmode=disable", pgTarget.host, pgTarget.port))
	if err != nil {
		t.Fatalf("connect pg16 postgres db: %v", err)
	}
	t.Cleanup(func() { _ = adminPG.Close(context.Background()) })

	preDB := fmt.Sprintf("r10_pre_%d", suffix)
	tmpDB1 := fmt.Sprintf("r10_tmp1_%d", suffix)
	if err := createTempPGDatabasesWithCleanup(t, ctx, adminPG, []string{preDB}); err != nil {
		t.Fatalf("create preDB: %v", err)
	}
	t.Run("partial_create_cleans_first_keeps_preexisting", func(st *testing.T) {
		createErr := createTempPGDatabasesWithCleanup(st, ctx, adminPG, []string{tmpDB1, preDB})
		if createErr == nil {
			st.Fatalf("expected 2nd CREATE DATABASE %s to fail because preDB already exists", preDB)
		}
	})
	dbExists := func(name string) bool {
		t.Helper()
		var exists bool
		if e := adminPG.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); e != nil {
			t.Fatalf("check pg_database %s: %v", name, e)
		}
		return exists
	}
	if dbExists(tmpDB1) {
		t.Fatalf("expected first temp DB %s to be cleaned up when second creation failed", tmpDB1)
	}
	if !dbExists(preDB) {
		t.Fatalf("expected pre-existing DB %s to remain intact after failed duplicate creation", preDB)
	}
}

// TestRealSQLite_V10_EmptySavepoint_And_NonAsciiCaseSensitivity verifies P2-2 on real SQLite:
//  1. Empty-name savepoint SAVEPOINT ” is tracked distinctly from the root transaction frame across nesting & rollback.
//  2. Non-ASCII savepoint names 'Ä' and 'ä' remain distinct (matching SQLite's ASCII-only sqlite3StrICmp) in both nesting orders.
func TestRealSQLite_V10_EmptySavepoint_And_NonAsciiCaseSensitivity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stack := newRealGridStack(t)
	dbFile := filepath.Join(t.TempDir(), "v10_sqlite_sp_edge.db")
	if err := os.WriteFile(dbFile, nil, 0o600); err != nil {
		t.Fatalf("create sqlite file: %v", err)
	}
	conn, err := stack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "SQLite V10 Savepoint Edge",
		Driver:   dto.EngineSQLite,
		EnvColor: "green",
		Params:   dto.ConnectionParams{FilePath: dbFile},
	})
	if err != nil {
		t.Fatalf("save sqlite conn: %v", err)
	}
	tabID := "tab-v10-sqlite-sp"
	if _, err := stack.querySvc.OpenTabSession(ctx, tabID, conn.ID, "", ""); err != nil {
		t.Fatalf("OpenTabSession sqlite: %v", err)
	}
	execSQL := func(sqlText string) *dto.ExecuteSQLResponse {
		t.Helper()
		resp, e := stack.querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: tabID, ConnectionID: conn.ID, SQL: sqlText, RunMode: "all", PageSize: 50,
		})
		if e != nil || resp.Error != nil {
			t.Fatalf("ExecuteSQL(%q) failed: err=%v resp=%+v", sqlText, e, resp)
		}
		return resp
	}
	hasObjChanges := func(r *dto.ExecuteSQLResponse) bool {
		return r.SchemaChanges != nil && len(r.SchemaChanges.ChangedObjects) > 0
	}

	// 1a. Outermost empty-name SAVEPOINT '' nested with 'inner': DDL publishes ONCE only on outer RELEASE ''!
	if r := execSQL("SAVEPOINT '';"); r.SessionState != dto.SessionAliveInTx {
		t.Fatalf("SAVEPOINT '' state=%s, want alive_in_tx", r.SessionState)
	}
	if r := execSQL("CREATE TABLE t_empty_outer (id INT);"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("CREATE inside SAVEPOINT '' must stay buffered, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("SAVEPOINT 'inner';"); r.SessionState != dto.SessionAliveInTx {
		t.Fatalf("nested SAVEPOINT 'inner' state=%s, want alive_in_tx", r.SessionState)
	}
	if r := execSQL("CREATE TABLE t_empty_inner (id INT);"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("CREATE inside nested 'inner' must stay buffered, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("RELEASE 'inner';"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("RELEASE 'inner' must stay in outer SAVEPOINT '' tx without premature DDL publish, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("RELEASE '';"); r.SessionState != dto.SessionAliveIdle || !hasObjChanges(r) {
		t.Fatalf("outer RELEASE '' must commit to alive_idle and publish DDL once, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}

	// 1b. Empty-name savepoint ROLLBACK TO '' discards DDL
	_ = execSQL("SAVEPOINT '';")
	_ = execSQL("CREATE TABLE t_empty_rb (id INT);")
	_ = execSQL("ROLLBACK TO '';")
	if r := execSQL("RELEASE '';"); r.SessionState != dto.SessionAliveIdle || hasObjChanges(r) {
		t.Fatalf("rolled-back SAVEPOINT '' must not publish DDL, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}

	// 2a. Non-ASCII nesting: SAVEPOINT 'Ä' (outer) -> SAVEPOINT 'ä' (inner) -> RELEASE 'ä' MUST stay InTx,
	//     then RELEASE 'Ä' commits to alive_idle and publishes DDL ONCE!
	if r := execSQL("SAVEPOINT 'Ä';"); r.SessionState != dto.SessionAliveInTx {
		t.Fatalf("SAVEPOINT 'Ä' state=%s, want alive_in_tx", r.SessionState)
	}
	if r := execSQL("CREATE TABLE t_umlaut_1 (id INT);"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("CREATE inside 'Ä' must be buffered, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("SAVEPOINT 'ä';"); r.SessionState != dto.SessionAliveInTx {
		t.Fatalf("nested SAVEPOINT 'ä' state=%s, want alive_in_tx", r.SessionState)
	}
	if r := execSQL("CREATE TABLE t_umlaut_2 (id INT);"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("CREATE inside 'ä' must be buffered, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("RELEASE 'ä';"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("RELEASE 'ä' must NOT release distinct outer 'Ä' in SQLite, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("RELEASE 'Ä';"); r.SessionState != dto.SessionAliveIdle || !hasObjChanges(r) {
		t.Fatalf("outer RELEASE 'Ä' must commit to alive_idle and publish DDL once, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}

	// 2b. Reverse order: SAVEPOINT 'ä' (outer) -> SAVEPOINT 'Ä' (inner) -> RELEASE 'ä' releases BOTH in SQLite,
	//     immediately returning to alive_idle and publishing DDL ONCE!
	if r := execSQL("SAVEPOINT 'ä';"); r.SessionState != dto.SessionAliveInTx {
		t.Fatalf("outer SAVEPOINT 'ä' state=%s, want alive_in_tx", r.SessionState)
	}
	if r := execSQL("CREATE TABLE t_umlaut_3 (id INT);"); r.SessionState != dto.SessionAliveInTx || hasObjChanges(r) {
		t.Fatalf("CREATE inside outer 'ä' must be buffered, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
	if r := execSQL("SAVEPOINT 'Ä';"); r.SessionState != dto.SessionAliveInTx {
		t.Fatalf("inner SAVEPOINT 'Ä' state=%s, want alive_in_tx", r.SessionState)
	}
	if r := execSQL("RELEASE 'ä';"); r.SessionState != dto.SessionAliveIdle || !hasObjChanges(r) {
		t.Fatalf("outer RELEASE 'ä' must release inner 'Ä' too, commit to alive_idle, and publish DDL once, got state=%s changes=%+v", r.SessionState, r.SchemaChanges)
	}
}
