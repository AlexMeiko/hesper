package postgres

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestBuildPGSequenceDDLHelpers(t *testing.T) {
	seq := pgOwnedSeqRow{
		seqSchema:    "app",
		seqName:      "parent_serial_no_seq",
		colName:      "serial_no",
		depType:      "a",
		seqType:      "integer",
		seqStart:     1,
		seqIncrement: 1,
		seqMin:       1,
		seqMax:       2147483647,
		seqCache:     1,
		seqCycle:     false,
	}
	createSQL := buildPGCreateSequenceSQL(seq)
	wantCreate := `CREATE SEQUENCE "app"."parent_serial_no_seq" AS integer START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 2147483647 CACHE 1 NO CYCLE;`
	if createSQL != wantCreate {
		t.Fatalf("createSQL =\n  %s\nwant:\n  %s", createSQL, wantCreate)
	}

	idSeq := pgOwnedSeqRow{
		seqSchema:    "app",
		seqName:      "parent_id_seq",
		colName:      "id",
		depType:      "i",
		seqType:      "bigint",
		seqStart:     10,
		seqIncrement: 2,
		seqMin:       1,
		seqMax:       9223372036854775807,
		seqCache:     5,
		seqCycle:     true,
	}
	idOpts := buildPGIdentitySeqOptions(idSeq)
	wantOpts := `SEQUENCE NAME "app"."parent_id_seq" START WITH 10 INCREMENT BY 2 MINVALUE 1 MAXVALUE 9223372036854775807 CACHE 5 CYCLE`
	if idOpts != wantOpts {
		t.Fatalf("idOpts =\n  %s\nwant:\n  %s", idOpts, wantOpts)
	}
}

func TestCheckUnsupportedPGColumnType(t *testing.T) {
	cases := []struct {
		name     string
		typType  string
		schema   string
		typName  string
		eType    string
		eSchema  string
		eName    string
		wantFail bool
	}{
		{name: "builtin_int4", typType: "b", schema: "pg_catalog", typName: "int4", wantFail: false},
		{name: "builtin_text_array", typType: "b", schema: "pg_catalog", typName: "_text", eType: "b", eSchema: "pg_catalog", eName: "text", wantFail: false},
		{name: "user_domain", typType: "d", schema: "app", typName: "pos_int", wantFail: true},
		{name: "user_enum", typType: "e", schema: "app", typName: "order_status", wantFail: true},
		{name: "user_enum_array", typType: "b", schema: "app", typName: "_order_status", eType: "e", eSchema: "app", eName: "order_status", wantFail: true},
		{name: "user_composite", typType: "c", schema: "app", typName: "address_t", wantFail: true},
		{name: "extension_citext", typType: "b", schema: "public", typName: "citext", wantFail: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := checkUnsupportedPGColumnType("col1", tc.typType, tc.schema, tc.typName, tc.eType, tc.eSchema, tc.eName)
			if tc.wantFail && reason == "" {
				t.Fatalf("expected unsupported reason for %s", tc.name)
			}
			if !tc.wantFail && reason != "" {
				t.Fatalf("unexpected unsupported reason for %s: %s", tc.name, reason)
			}
		})
	}
}

func TestPostgresAbortInFlight_UnblocksBlockedSocketWithoutClosing(t *testing.T) {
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

func TestPostgresInspectTxState_ClosedConn(t *testing.T) {
	c := &Conn{closed: true}
	st, err := c.InspectTxState(context.Background())
	if st != driver.ConnTxUnknown || err == nil {
		t.Fatalf("closed conn InspectTxState = (%q, %v), want (unknown, err)", st, err)
	}
	if !strings.Contains(err.Error(), string(dto.ErrSessionLost)) && !strings.Contains(err.Error(), "已关闭") {
		t.Fatalf("unexpected closed error: %v", err)
	}
}
