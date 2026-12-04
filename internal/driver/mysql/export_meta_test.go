package mysql

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"hesper/internal/driver"
)

func buildTestOKPacket(seq byte, status uint16) []byte {
	// 0x00, affected_rows=0, last_insert_id=0, status(2), warnings(2)
	payload := make([]byte, 7)
	payload[0] = 0x00
	binary.LittleEndian.PutUint16(payload[3:5], status)
	return encodeMySQLPacket(seq, payload)
}

func buildTestEOFPacket(seq byte, status uint16) []byte {
	// 0xfe, warnings(2), status(2)
	payload := make([]byte, 5)
	payload[0] = 0xfe
	binary.LittleEndian.PutUint16(payload[3:5], status)
	return encodeMySQLPacket(seq, payload)
}

func buildTestErrPacket(seq byte, code uint16) []byte {
	payload := make([]byte, 4)
	payload[0] = 0xff
	binary.LittleEndian.PutUint16(payload[1:3], code)
	return encodeMySQLPacket(seq, payload)
}

func TestSessionTrackConn_ProtocolTxStateTracking(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	st := newSessionTrackConn(c1, nil, false, "")
	st.phase = stPhaseCommands
	st.deprecateEOF = false

	// Initially unknown before any completed command packet.
	if _, known := st.ProtocolTxState(); known {
		t.Fatalf("expected known=false before first packet")
	}

	// 1. OK packet with SERVER_STATUS_IN_TRANS set -> inTrans=true, known=true.
	st.respState = respQueryHeader
	st.feedServerBytes(buildTestOKPacket(1, statusInTrans))
	inTrans, known := st.ProtocolTxState()
	if !known || !inTrans {
		t.Fatalf("after BEGIN OK: got (inTrans=%v, known=%v), want (true, true)", inTrans, known)
	}

	// 2. ERR packet (e.g. constraint error or deadlock) -> known becomes false (forces live probe).
	st.respState = respQueryHeader
	st.feedServerBytes(buildTestErrPacket(1, 1213))
	if _, known := st.ProtocolTxState(); known {
		t.Fatalf("after ERR packet: expected known=false")
	}

	// 3. OK packet with status=0 (e.g. DO 0 after deadlock auto-rollback) -> inTrans=false, known=true.
	st.respState = respQueryHeader
	st.feedServerBytes(buildTestOKPacket(1, 0))
	inTrans, known = st.ProtocolTxState()
	if !known || inTrans {
		t.Fatalf("after DO 0 idle OK: got (inTrans=%v, known=%v), want (false, true)", inTrans, known)
	}

	// 4. Resultset EOF packet (non-deprecateEOF) with SERVER_STATUS_IN_TRANS_READONLY -> inTrans=true, known=true.
	st.respState = respSkipRows
	st.feedServerBytes(buildTestEOFPacket(2, statusInTransReadOnly))
	inTrans, known = st.ProtocolTxState()
	if !known || !inTrans {
		t.Fatalf("after readonly tx EOF: got (inTrans=%v, known=%v), want (true, true)", inTrans, known)
	}
}

func TestSessionTrackConn_ProtocolTxStateInvalidatedOnInFlightDrop(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	defer clientSide.Close()
	defer serverSide.Close()

	st := newSessionTrackConn(clientSide, nil, false, "")
	st.phase = stPhaseCommands
	st.deprecateEOF = false

	// 1. BEGIN completes -> inTrans=true, known=true, respIdle.
	st.respState = respQueryHeader
	st.feedServerBytes(buildTestOKPacket(1, statusInTrans))
	inTrans, known := st.ProtocolTxState()
	if !known || !inTrans {
		t.Fatalf("after BEGIN OK: got (inTrans=%v, known=%v), want (true, true)", inTrans, known)
	}

	// 2. Client writes COM_QUERY "COMMIT", server reads it and then drops TCP before replying.
	commitPkt := encodeMySQLPacket(0, append([]byte{comQuery}, []byte("COMMIT")...))
	serverReadDone := make(chan struct{})
	go func() {
		defer close(serverReadDone)
		buf := make([]byte, len(commitPkt))
		_, _ = serverSide.Read(buf)
		_ = serverSide.Close()
	}()

	if _, err := st.Write(commitPkt); err != nil {
		t.Fatalf("Write COMMIT failed: %v", err)
	}
	// While COMMIT is in flight (no OK/EOF/ERR yet), ProtocolTxState must NOT serve stale inTrans=true.
	if inTx, ok := st.ProtocolTxState(); ok || inTx {
		t.Fatalf("during in-flight COMMIT: got (inTrans=%v, known=%v), want (false, false)", inTx, ok)
	}

	<-serverReadDone
	var readBuf [16]byte
	if _, err := st.Read(readBuf[:]); err == nil {
		t.Fatalf("expected EOF after server dropped connection mid-flight")
	}
	if inTx, ok := st.ProtocolTxState(); ok || inTx {
		t.Fatalf("after mid-flight EOF: got (inTrans=%v, known=%v), want (false, false)", inTx, ok)
	}

	// 3. Even if previously idle with known=true, a Read I/O error invalidates txStateKnown.
	c1, c2 := net.Pipe()
	defer c1.Close()
	st2 := newSessionTrackConn(c1, nil, false, "")
	st2.phase = stPhaseCommands
	st2.respState = respQueryHeader
	st2.feedServerBytes(buildTestOKPacket(1, statusInTrans))
	if inTx, ok := st2.ProtocolTxState(); !ok || !inTx {
		t.Fatalf("setup st2 expected (true, true), got (%v, %v)", inTx, ok)
	}
	_ = c2.Close()
	if _, err := st2.Read(readBuf[:]); err == nil {
		t.Fatalf("expected EOF on closed peer")
	}
	if inTx, ok := st2.ProtocolTxState(); ok || inTx {
		t.Fatalf("after Read EOF on idle conn: got (inTrans=%v, known=%v), want (false, false)", inTx, ok)
	}
}

func TestMySQLAbortInFlight_UnblocksBlockedSocketWithoutClosing(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	defer clientSide.Close()
	defer serverSide.Close()

	tracked := driver.NewTrackedConn(clientSide)
	connCtx, connCancel := context.WithCancel(context.Background())
	c := &Conn{
		tracked:    tracked,
		connCtx:    connCtx,
		connCancel: connCancel,
	}

	readDone := make(chan error, 1)
	go func() {
		var buf [8]byte
		_, err := tracked.Read(buf[:])
		readDone <- err
	}()

	time.Sleep(25 * time.Millisecond)
	c.AbortInFlight()

	select {
	case err := <-readDone:
		if err == nil {
			t.Fatalf("expected deadline error from blocked Read")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("AbortInFlight did not unblock blocked socket Read")
	}

	if connCtx.Err() == nil {
		t.Fatalf("expected connCtx to be canceled by AbortInFlight")
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		t.Fatalf("AbortInFlight must NEVER mark Conn closed or call Close() across goroutines")
	}

	// Verify underlying socket remains open (only deadline was tripped, not Close()).
	if err := tracked.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("failed to clear deadline on underlying socket: %v", err)
	}
	writeDone := make(chan error, 1)
	go func() {
		_, err := serverSide.Write([]byte("ok"))
		writeDone <- err
	}()
	var pingBuf [2]byte
	if _, err := tracked.Read(pingBuf[:]); err != nil || string(pingBuf[:]) != "ok" {
		t.Fatalf("underlying socket should still be open after AbortInFlight: got %q err=%v", string(pingBuf[:]), err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("serverSide write failed: %v", err)
	}
}

func TestIsMySQLGeneratedColumn(t *testing.T) {
	if isMySQLGeneratedColumn("DEFAULT_GENERATED", "") {
		t.Fatalf("DEFAULT_GENERATED expression default must NOT be treated as generated column")
	}
	if isMySQLGeneratedColumn("DEFAULT_GENERATED on update CURRENT_TIMESTAMP", "") {
		t.Fatalf("DEFAULT_GENERATED timestamp default must NOT be treated as generated column")
	}
	if isMySQLGeneratedColumn("auto_increment", "") {
		t.Fatalf("auto_increment must NOT be treated as generated column")
	}
	if !isMySQLGeneratedColumn("VIRTUAL GENERATED", "") {
		t.Fatalf("VIRTUAL GENERATED must be detected")
	}
	if !isMySQLGeneratedColumn("STORED GENERATED", "") {
		t.Fatalf("STORED GENERATED must be detected")
	}
	if !isMySQLGeneratedColumn("PERSISTENT GENERATED", "") {
		t.Fatalf("MariaDB PERSISTENT GENERATED must be detected")
	}
	if !isMySQLGeneratedColumn("", "`a` + `b`") {
		t.Fatalf("non-empty GENERATION_EXPRESSION must be detected")
	}
}

func TestGrantsConfirmTriggerVisibility(t *testing.T) {
	cases := []struct {
		name   string
		grants []string
		db     string
		table  string
		want   bool
	}{
		{
			name:   "global_all_privileges",
			grants: []string{"GRANT ALL PRIVILEGES ON *.* TO `root`@`%` WITH GRANT OPTION"},
			db:     "app_db", table: "orders", want: true,
		},
		{
			name:   "global_trigger",
			grants: []string{"GRANT SELECT, TRIGGER ON *.* TO `u`@`%`"},
			db:     "app_db", table: "orders", want: true,
		},
		{
			name:   "db_escaped_underscore_trigger",
			grants: []string{"GRANT TRIGGER ON `app\\_db`.* TO `u`@`%`"},
			db:     "app_db", table: "orders", want: true,
		},
		{
			name:   "db_escaped_underscore_no_false_wildcard",
			grants: []string{"GRANT TRIGGER ON `app\\_db`.* TO `u`@`%`"},
			db:     "appXdb", table: "orders", want: false,
		},
		{
			name:   "table_level_trigger",
			grants: []string{"GRANT SELECT, TRIGGER ON `app_db`.`orders` TO `u`@`%`"},
			db:     "app_db", table: "orders", want: true,
		},
		{
			name:   "table_level_other_table",
			grants: []string{"GRANT SELECT, TRIGGER ON `app_db`.`other` TO `u`@`%`"},
			db:     "app_db", table: "orders", want: false,
		},
		{
			name:   "select_only_no_trigger",
			grants: []string{"GRANT USAGE ON *.* TO `ro`@`%`", "GRANT SELECT ON `app_db`.* TO `ro`@`%`"},
			db:     "app_db", table: "orders", want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := grantsConfirmTriggerVisibility(tc.grants, tc.db, tc.table); got != tc.want {
				t.Fatalf("grantsConfirmTriggerVisibility(%q, %s, %s) = %v, want %v", tc.grants, tc.db, tc.table, got, tc.want)
			}
		})
	}
}

func TestBuildMySQLTriggerDDL(t *testing.T) {
	ddl := buildMySQLTriggerDDL("orders", "trg_audit", "AFTER", "INSERT", "BEGIN INSERT INTO order_audit VALUES (NEW.id); END;")
	if strings.Contains(ddl, "DEFINER") {
		t.Fatalf("trigger DDL must omit DEFINER: %q", ddl)
	}
	wantPrefix := "CREATE TRIGGER `trg_audit` AFTER INSERT ON `orders` FOR EACH ROW BEGIN"
	if !strings.HasPrefix(ddl, wantPrefix) || !strings.HasSuffix(ddl, "END;") {
		t.Fatalf("unexpected trigger DDL: %q", ddl)
	}
}
