package mysql

import (
	"context"
	"database/sql"
	"encoding/binary"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestConfigureTLSUsesDirectConfigAndStrictFallback(t *testing.T) {
	for _, mode := range []string{"disable", "prefer", "require", "verify-ca", "verify-full"} {
		mc := mysqldriver.NewConfig()
		if err := configureTLS(mc, dto.TLSConfig{Mode: mode}, "mysql.internal"); err != nil {
			t.Fatalf("configureTLS(%s): %v", mode, err)
		}
		if mc.TLSConfig != "" {
			t.Fatalf("mode=%s should not use global RegisterTLSConfig name, got %q", mode, mc.TLSConfig)
		}
		if mode == "disable" {
			if mc.TLS != nil || mc.AllowFallbackToPlaintext {
				t.Fatalf("disable must have TLS=nil and AllowFallbackToPlaintext=false")
			}
			continue
		}
		if mc.TLS == nil {
			t.Fatalf("mode=%s must populate mc.TLS directly", mode)
		}
		wantFallback := (mode == "prefer")
		if mc.AllowFallbackToPlaintext != wantFallback {
			t.Fatalf("mode=%s AllowFallbackToPlaintext=%v, want %v", mode, mc.AllowFallbackToPlaintext, wantFallback)
		}
		if mode == "verify-full" && mc.TLS.ServerName != "mysql.internal" {
			t.Fatalf("verify-full ServerName=%q, want mysql.internal", mc.TLS.ServerName)
		}
	}
}

// TestStrictTLSRefusesServerWithoutSSL starts a minimal MySQL v10 handshake stub without
// CLIENT_SSL capability and verifies strict TLS modes fail before sending auth credentials.
func TestStrictTLSRefusesServerWithoutSSL(t *testing.T) {
	// Minimal MySQL protocol v10 initial handshake packet with CLIENT_PROTOCOL_41 (0x0200)
	// and WITHOUT CLIENT_SSL (0x0800).
	buildHandshake := func() []byte {
		var payload []byte
		payload = append(payload, 10) // protocol version 10
		payload = append(payload, []byte("8.4.0-stub\x00")...)
		payload = append(payload, 1, 0, 0, 0)            // connection id
		payload = append(payload, []byte("12345678")...) // auth-plugin-data-part-1
		payload = append(payload, 0)                     // filler
		payload = append(payload, 0x00, 0x02)            // capability flags lower (CLIENT_PROTOCOL_41 only, NO CLIENT_SSL)
		payload = append(payload, 33)                    // charset
		payload = append(payload, 0x02, 0x00)            // status flags
		payload = append(payload, 0x00, 0x00)            // capability flags upper
		payload = append(payload, 0)                     // auth plugin data len
		payload = append(payload, make([]byte, 10)...)   // reserved
		pkt := make([]byte, 4+len(payload))
		pkt[0] = byte(len(payload))
		pkt[1] = byte(len(payload) >> 8)
		pkt[2] = byte(len(payload) >> 16)
		pkt[3] = 0 // seq 0
		copy(pkt[4:], payload)
		return pkt
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				_, _ = conn.Write(buildHandshake())
				buf := make([]byte, 64)
				_, _ = conn.Read(buf)
			}(c)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	opener := NewOpener(dto.EngineMySQL)

	for _, mode := range []string{"require", "verify-ca", "verify-full"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := opener.Open(ctx, driver.ResolvedConfig{
			Engine:   dto.EngineMySQL,
			Host:     host,
			Port:     port,
			Username: "root",
			TLS:      dto.TLSConfig{Mode: mode},
		})
		cancel()
		if err == nil {
			t.Fatalf("mode=%s MUST fail when server does not advertise CLIENT_SSL", mode)
		}
	}
}

func TestV17_ClassifyMySQLCommand_SetTargetsAndPreparedStmtIDIsolation(t *testing.T) {
	cases := []struct {
		name           string
		sql            string
		wantCallOrExec bool
		wantSysVars    bool
		wantSchema     bool
	}{
		{name: "rhs_session_track_schema", sql: "SET @x = @@SESSION.session_track_schema"},
		{name: "rhs_multi_vars", sql: "SET @x = @@session_track_system_variables, @y = @@LOCAL.session_track_schema"},
		{name: "string_single_quote", sql: "SET @x = 'session_track_system_variables,session_track_schema'"},
		{name: "string_double_quote", sql: `SET @x = "session_track_schema"`},
		{name: "block_comment", sql: "SET /* session_track_schema session_track_system_variables */ @x = 1"},
		{name: "dash_comment", sql: "SET -- session_track_system_variables\n@x = 1"},
		{name: "hash_comment", sql: "SET # session_track_schema\n@x = 1"},
		{name: "rhs_concat_with_comma", sql: "SET @a = CONCAT('session_track_schema', ',', 'session_track_system_variables')"},
		{name: "global_scope_sysvars", sql: "SET GLOBAL session_track_system_variables = DEFAULT"},
		{name: "global_at_at_schema", sql: "SET @@GLOBAL.session_track_schema = OFF"},
		{name: "persist_scope", sql: "SET PERSIST session_track_system_variables = ''"},
		{name: "persist_only_scope", sql: "SET PERSIST_ONLY session_track_schema = OFF"},
		{name: "set_names", sql: "SET NAMES utf8mb4"},
		{name: "set_transaction", sql: "SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED"},
		{
			name:        "valid_watch_list_does_not_mark_schema_lhs",
			sql:         "SET SESSION session_track_system_variables = 'autocommit,session_track_schema,session_track_system_variables'",
			wantSysVars: true,
			wantSchema:  false,
		},
		{
			name:        "at_at_session_valid_watch_list",
			sql:         "SET @@SESSION.session_track_system_variables = 'session_track_schema,session_track_system_variables'",
			wantSysVars: true,
			wantSchema:  false,
		},
		{
			name:        "unqualified_sysvars_default",
			sql:         "SET session_track_system_variables = DEFAULT",
			wantSysVars: true,
		},
		{
			name:       "local_schema_off",
			sql:        "SET LOCAL session_track_schema = OFF",
			wantSchema: true,
		},
		{
			name:        "backtick_at_at_colon_eq",
			sql:         "SET @@`session_track_system_variables` := 'autocommit'",
			wantSysVars: true,
		},
		{
			name:       "at_at_local_schema",
			sql:        "SET @@LOCAL.session_track_schema = 0",
			wantSchema: true,
		},
		{
			name:        "multi_assignment_second_item",
			sql:         "SET @a = CONCAT('x', ','), SESSION session_track_system_variables = DEFAULT",
			wantSysVars: true,
		},
		{
			name:        "mysql_exec_comment",
			sql:         "SET /*!50706 SESSION session_track_system_variables = DEFAULT */",
			wantSysVars: true,
		},
		{
			name:       "mariadb_exec_comment",
			sql:        "SET /*M! SESSION session_track_schema = OFF */",
			wantSchema: true,
		},
		{
			name:       "ansi_quotes_lhs",
			sql:        `SET SESSION "session_track_schema" = OFF`,
			wantSchema: true,
		},
		{
			name:       "mariadb_set_statement",
			sql:        "SET STATEMENT session_track_schema = OFF FOR SELECT 1",
			wantSchema: true,
		},
		{
			name:        "both_lhs_assigned",
			sql:         "SET SESSION session_track_schema = ON, SESSION session_track_system_variables = '*'",
			wantSysVars: true,
			wantSchema:  true,
		},
		{
			name:           "call_stmt",
			sql:            "CALL my_proc()",
			wantCallOrExec: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyMySQLCommand([]byte(tc.sql), false)
			if got.isCallOrExec != tc.wantCallOrExec ||
				got.touchesTrackSysVars != tc.wantSysVars ||
				got.touchesTrackSchema != tc.wantSchema {
				t.Fatalf("classifyMySQLCommand(%q) = %+v, want callOrExec=%v sysVars=%v schema=%v",
					tc.sql, got, tc.wantCallOrExec, tc.wantSysVars, tc.wantSchema)
			}
		})
	}

	// Verify per-stmtID preparedFlags map isolation, COM_STMT_CLOSE cleanup, and COM_RESET_CONNECTION clearing.
	st := newSessionTrackConn(nil, nil, false, "")
	st.phase = stPhaseCommands
	st.sessionTrackNegotiated = true
	st.deprecateEOF = true
	if !st.MarkTrackingActive("alpha") {
		t.Fatalf("MarkTrackingActive expected true")
	}

	makePrepareOK := func(stmtID uint32) []byte {
		payload := make([]byte, 12)
		payload[0] = 0x00
		binary.LittleEndian.PutUint32(payload[1:5], stmtID)
		return encodeMySQLPacket(1, payload)
	}
	makeSimpleOK := func() []byte {
		return encodeMySQLPacket(1, []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00})
	}
	makeStmtCmd := func(cmd byte, stmtID uint32) []byte {
		payload := make([]byte, 5)
		payload[0] = cmd
		binary.LittleEndian.PutUint32(payload[1:5], stmtID)
		return encodeMySQLPacket(0, payload)
	}

	// Prepare stmtID=11 (SET session_track_system_variables = ?) and stmtID=22 (SELECT ?).
	st.feedClientBytes(encodeMySQLPacket(0, append([]byte{comStmtPrepare}, []byte("SET SESSION session_track_system_variables = ?")...)))
	st.feedServerBytes(makePrepareOK(11))
	st.feedClientBytes(encodeMySQLPacket(0, append([]byte{comStmtPrepare}, []byte("SELECT ?")...)))
	st.feedServerBytes(makePrepareOK(22))

	if len(st.preparedFlags) != 1 || !st.preparedFlags[11].touchesTrackSysVars {
		t.Fatalf("expected only stmtID=11 tracked in preparedFlags, got %+v", st.preparedFlags)
	}

	// Executing independent stmtID=22 (SELECT ?) MUST NOT inherit stmtID=11's flag and MUST stay Trusted=true!
	st.feedClientBytes(makeStmtCmd(comStmtExecute, 22))
	st.feedServerBytes(makeSimpleOK())
	if !st.State().Trusted {
		t.Fatalf("independent SELECT ? handle (stmtID=22) must remain Trusted=true, got %+v", st.State())
	}

	// Closing stmtID=11 via COM_STMT_CLOSE removes its entry immediately.
	st.feedClientBytes(makeStmtCmd(comStmtClose, 11))
	if _, exists := st.preparedFlags[11]; exists {
		t.Fatalf("expected stmtID=11 removed after COM_STMT_CLOSE, got %+v", st.preparedFlags)
	}

	// Re-prepare stmtID=33 (SET) and verify COM_RESET_CONNECTION clears preparedFlags completely.
	st.feedClientBytes(encodeMySQLPacket(0, append([]byte{comStmtPrepare}, []byte("SET SESSION session_track_schema = ?")...)))
	st.feedServerBytes(makePrepareOK(33))
	if !st.preparedFlags[33].touchesTrackSchema {
		t.Fatalf("expected stmtID=33 touchesTrackSchema=true, got %+v", st.preparedFlags)
	}
	st.feedClientBytes(encodeMySQLPacket(0, []byte{comResetConnection}))
	st.feedServerBytes(makeSimpleOK())
	if len(st.preparedFlags) != 0 {
		t.Fatalf("expected preparedFlags cleared after COM_RESET_CONNECTION, got %+v", st.preparedFlags)
	}
}

func mariadbTestHostPortFromEnv() (string, int) {
	if addr := os.Getenv("HESPER_TEST_MARIADB_ADDR"); addr != "" {
		if h, p, err := net.SplitHostPort(addr); err == nil {
			if port, convErr := strconv.Atoi(p); convErr == nil {
				return h, port
			}
		}
	}
	return "127.0.0.1", 13307
}

func TestMariaDBTestHostPortFromEnv(t *testing.T) {
	t.Setenv("HESPER_TEST_MARIADB_ADDR", "")
	if h, p := mariadbTestHostPortFromEnv(); h != "127.0.0.1" || p != 13307 {
		t.Fatalf("default addr: got %s:%d, want 127.0.0.1:13307", h, p)
	}
	t.Setenv("HESPER_TEST_MARIADB_ADDR", "127.0.0.1:23307")
	if h, p := mariadbTestHostPortFromEnv(); h != "127.0.0.1" || p != 23307 {
		t.Fatalf("custom addr: got %s:%d, want 127.0.0.1:23307", h, p)
	}
}

// TestRealMySQLAndMariaDB_V17_ConcurrentPreparedHandlesIsolation verifies on BOTH real MySQL 8.4
// and real MariaDB 11.4 that simultaneously open binary prepared statements (one SET touching
// session_track_system_variables and one independent SELECT ?) maintain strict per-statement_id
// flag isolation across interleaved executions, handle close/re-prepare, and SwitchDatabase recovery.
func TestRealMySQLAndMariaDB_V17_ConcurrentPreparedHandlesIsolation(t *testing.T) {
	mariaHost, mariaPort := mariadbTestHostPortFromEnv()
	targets := []struct {
		name   string
		engine dto.EngineType
		host   string
		port   int
	}{
		{"MySQL84", dto.EngineMySQL, "127.0.0.1", 13306},
		{"MariaDB114", dto.EngineMariaDB, mariaHost, mariaPort},
	}

	for _, target := range targets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			probe, err := net.DialTimeout("tcp", net.JoinHostPort(target.host, strconv.Itoa(target.port)), 2*time.Second)
			if err != nil {
				if os.Getenv("HESPER_REQUIRE_REAL_DB") == "1" {
					t.Fatalf("%s not reachable at %s:%d (HESPER_REQUIRE_REAL_DB=1): %v", target.name, target.host, target.port, err)
				}
				t.Skipf("%s not reachable at %s:%d: %v", target.name, target.host, target.port, err)
			}
			_ = probe.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			rawConn, err := NewOpener(target.engine).Open(ctx, driver.ResolvedConfig{
				Engine:   target.engine,
				Host:     target.host,
				Port:     target.port,
				Database: "sqlm_demo",
				Username: "sqlm_rw",
				Password: "sqlm_rw_pw",
				TLS:      dto.TLSConfig{Mode: "disable"},
			})
			if err != nil {
				t.Fatalf("%s open: %v", target.name, err)
			}
			c := rawConn.(*Conn)
			defer func() { _ = c.Close() }()

			// Open TWO independent binary prepared handles concurrently on the same physical connection.
			stmtSel, err := c.conn.PrepareContext(ctx, "SELECT ?")
			if err != nil {
				t.Fatalf("%s prepare SELECT ?: %v", target.name, err)
			}
			stmtSet, err := c.conn.PrepareContext(ctx, "SET SESSION session_track_system_variables = ?")
			if err != nil {
				_ = stmtSel.Close()
				t.Fatalf("%s prepare SET: %v", target.name, err)
			}

			// 1. Interleave SELECT ? -> SET '*' -> SELECT ? while BOTH handles remain open!
			var got int
			if err := stmtSel.QueryRowContext(ctx, 101).Scan(&got); err != nil || got != 101 {
				t.Fatalf("%s SELECT 101 failed: got=%d err=%v", target.name, got, err)
			}
			if st := c.ProtocolDatabaseState(); !st.Trusted || !st.Known || st.Database != "sqlm_demo" {
				t.Fatalf("%s expected trusted after 1st SELECT ?, got %+v", target.name, st)
			}
			if _, err := stmtSet.ExecContext(ctx, "*"); err != nil {
				t.Fatalf("%s prepared SET '*': %v", target.name, err)
			}
			if st := c.ProtocolDatabaseState(); !st.Trusted || !st.Known {
				t.Fatalf("%s expected trusted after prepared SET '*', got %+v", target.name, st)
			}
			if err := stmtSel.QueryRowContext(ctx, 202).Scan(&got); err != nil || got != 202 {
				t.Fatalf("%s SELECT 202 failed: got=%d err=%v", target.name, got, err)
			}
			if st := c.ProtocolDatabaseState(); !st.Trusted || !st.Known {
				t.Fatalf("%s independent SELECT ? handle must stay Trusted=true while SET handle is open, got %+v", target.name, st)
			}

			// 2. Weakening via the SET handle MUST still revoke Trusted=false!
			if _, err := stmtSet.ExecContext(ctx, "autocommit"); err != nil {
				t.Fatalf("%s prepared SET 'autocommit': %v", target.name, err)
			}
			if st := c.ProtocolDatabaseState(); st.Trusted {
				t.Fatalf("%s prepared SET 'autocommit' must revoke Trusted=false, got %+v", target.name, st)
			}

			// 3. Close both handles (COM_STMT_CLOSE), verify map cleaned up, recover via SwitchDatabase,
			//    create a fresh SELECT ? handle, and confirm Trusted stays true!
			if err := stmtSet.Close(); err != nil {
				t.Fatalf("%s close stmtSet: %v", target.name, err)
			}
			if err := stmtSel.Close(); err != nil {
				t.Fatalf("%s close stmtSel: %v", target.name, err)
			}
			c.sessionTrack.mu.Lock()
			remaining := len(c.sessionTrack.preparedFlags)
			c.sessionTrack.mu.Unlock()
			if remaining != 0 {
				t.Fatalf("%s expected preparedFlags empty after closing handles, got %d", target.name, remaining)
			}

			if err := c.SwitchDatabase(ctx, "sqlm_demo"); err != nil {
				t.Fatalf("%s SwitchDatabase recover: %v", target.name, err)
			}
			stmtSel2, err := c.conn.PrepareContext(ctx, "SELECT ?")
			if err != nil {
				t.Fatalf("%s prepare 2nd SELECT ?: %v", target.name, err)
			}
			defer func() { _ = stmtSel2.Close() }()
			if err := stmtSel2.QueryRowContext(ctx, 303).Scan(&got); err != nil || got != 303 {
				t.Fatalf("%s 2nd SELECT 303 failed: got=%d err=%v", target.name, got, err)
			}
			if st := c.ProtocolDatabaseState(); !st.Trusted || !st.Known || st.Database != "sqlm_demo" {
				t.Fatalf("%s expected Trusted=true after recovery + fresh SELECT ?, got %+v", target.name, st)
			}
		})
	}
}

func TestV18_StreamingSetLengthVersionCommentsAndCallStateMachine(t *testing.T) {
	// 1. Live sql_mode NO_BACKSLASH_ESCAPES handling.
	sqlBackslash := `SET @a = 'C:\', SESSION session_track_schema = OFF`
	if got := classifyMySQLCommandWithConfig([]byte(sqlBackslash), mysqlLexConfig{noBackslashEscapes: true}); !got.touchesTrackSchema {
		t.Fatalf("NO_BACKSLASH_ESCAPES=true must detect trailing SESSION session_track_schema = OFF, got %+v", got)
	}
	if got := classifyMySQLCommandWithConfig([]byte(sqlBackslash), mysqlLexConfig{noBackslashEscapes: false}); got.touchesTrackSchema {
		t.Fatalf("NO_BACKSLASH_ESCAPES=false treats \\' as escaped quote, got %+v", got)
	}

	// 2. Streaming O(1)-memory classification across 70,000+ byte SET strings in odd chunk sizes.
	longPayload := strings.Repeat("a", 70000)
	feedChunked := func(sql string, cfg mysqlLexConfig) preparedCmdFlags {
		var sc mysqlStreamClassifier
		sc.Reset(cfg, false)
		b := []byte(sql)
		for i := 0; i < len(b); i += 13 {
			end := i + 13
			if end > len(b) {
				end = len(b)
			}
			sc.Feed(b[i:end])
		}
		return sc.Finish().flags
	}
	if got := feedChunked("SET @big = '"+longPayload+"'", mysqlLexConfig{}); got.touchesTrackSysVars || got.touchesTrackSchema {
		t.Fatalf("70KB pure user-var SET must NOT mark tracking vars, got %+v", got)
	}
	if got := feedChunked("SET @big = '"+longPayload+"', SESSION session_track_system_variables = DEFAULT", mysqlLexConfig{}); !got.touchesTrackSysVars {
		t.Fatalf("70KB SET followed by SESSION session_track_system_variables = DEFAULT MUST be caught, got %+v", got)
	}

	// 3. Engine + version conditional comment matrix (MySQL 8.4.13 vs MariaDB 11.4.14).
	mysqlCfg := mysqlLexConfig{isMariaDB: false, serverVersionNum: parseMySQLServerVersion("8.4.13", false)}
	mariaCfg := mysqlLexConfig{isMariaDB: true, serverVersionNum: parseMySQLServerVersion("5.5.5-11.4.14-MariaDB-ubu2404", true)}
	if mysqlCfg.serverVersionNum != 80413 || mariaCfg.serverVersionNum != 110414 {
		t.Fatalf("unexpected parsed versions: mysql=%d maria=%d", mysqlCfg.serverVersionNum, mariaCfg.serverVersionNum)
	}
	condCases := []struct {
		name        string
		cfg         mysqlLexConfig
		sql         string
		wantSysVars bool
	}{
		{"mysql_80400_applies", mysqlCfg, "SET @a = 1 /*!80400 , SESSION session_track_system_variables = DEFAULT */", true},
		{"mysql_80500_skipped", mysqlCfg, "SET @a = 1 /*!80500 , SESSION session_track_system_variables = DEFAULT */", false},
		{"mysql_99999_skipped", mysqlCfg, "SET @a = 1 /*!99999 , SESSION session_track_system_variables = DEFAULT */", false},
		{"mysql_maria_M_skipped", mysqlCfg, "SET @a = 1 /*M! , SESSION session_track_system_variables = DEFAULT */", false},
		{"maria_50699_applies", mariaCfg, "SET @a = 1 /*!50699 , SESSION session_track_system_variables = DEFAULT */", true},
		{"maria_50706_skipped", mariaCfg, "SET @a = 1 /*!50706 , SESSION session_track_system_variables = DEFAULT */", false},
		{"maria_80000_skipped", mariaCfg, "SET @a = 1 /*!80000 , SESSION session_track_system_variables = DEFAULT */", false},
		{"maria_110400_applies", mariaCfg, "SET @a = 1 /*!110400 , SESSION session_track_system_variables = DEFAULT */", true},
		{"maria_110500_skipped", mariaCfg, "SET @a = 1 /*!110500 , SESSION session_track_system_variables = DEFAULT */", false},
		{"maria_M_110400_applies", mariaCfg, "SET @a = 1 /*M!110400 , SESSION session_track_system_variables = DEFAULT */", true},
		{"maria_M_999999_skipped", mariaCfg, "SET @a = 1 /*M!999999 , SESSION session_track_system_variables = DEFAULT */", false},
	}
	for _, tc := range condCases {
		t.Run(tc.name, func(t *testing.T) {
			got := feedChunked(tc.sql, tc.cfg)
			if got.touchesTrackSysVars != tc.wantSysVars {
				t.Fatalf("%s: got touchesTrackSysVars=%v, want %v", tc.name, got.touchesTrackSysVars, tc.wantSysVars)
			}
		})
	}

	// 4. Protocol state machine check for P1:
	//    (a) Without session_track_state_change active, a plain no-notification CALL OK revokes Trusted=false.
	//    (b) With session_track_state_change active, no-notification CALL OK keeps Trusted=true,
	//        while STATE_CHANGE (0x02) or empty 0x4000 changes immediately revokes Trusted=false.
	makeOK := func(status uint16, changes []byte) []byte {
		payload := []byte{0x00, 0x00, 0x00, byte(status), byte(status >> 8), 0x00, 0x00}
		if status&statusSessionStateChanged != 0 {
			payload = append(payload, 0x00) // empty info
			payload = append(payload, encodeLenEncInt(uint64(len(changes)))...)
			payload = append(payload, changes...)
		}
		return encodeMySQLPacket(1, payload)
	}

	stNoSC := newSessionTrackConn(nil, nil, false, "")
	stNoSC.phase = stPhaseCommands
	stNoSC.sessionTrackNegotiated = true
	stNoSC.deprecateEOF = true
	if !stNoSC.MarkTrackingActive("alpha") {
		t.Fatalf("MarkTrackingActive failed")
	}
	stNoSC.feedClientBytes(encodeMySQLPacket(0, append([]byte{comQuery}, []byte("CALL p_unverified()")...)))
	stNoSC.feedServerBytes(makeOK(0x0002, nil))
	if stNoSC.State().Trusted {
		t.Fatalf("CALL without active session_track_state_change proof MUST revoke Trusted=false, got %+v", stNoSC.State())
	}

	stWithSC := newSessionTrackConn(nil, nil, false, "")
	stWithSC.phase = stPhaseCommands
	stWithSC.sessionTrackNegotiated = true
	stWithSC.deprecateEOF = true
	if !stWithSC.MarkTrackingActiveWithMeta("alpha", true, "", true) {
		t.Fatalf("MarkTrackingActiveWithMeta failed")
	}
	// Clean CALL (status=0x0002, no state change) -> stays Trusted=true!
	stWithSC.feedClientBytes(encodeMySQLPacket(0, append([]byte{comQuery}, []byte("CALL p_healthy()")...)))
	stWithSC.feedServerBytes(makeOK(0x0002, nil))
	if st := stWithSC.State(); !st.Trusted || !st.Known || st.Database != "alpha" {
		t.Fatalf("healthy CALL with session_track_state_change proof must keep Trusted=true, got %+v", st)
	}
	// CALL emitting STATE_CHANGE (0x02) -> immediately revokes Trusted=false + sets NeedsControlVerify!
	stateChangeItem := []byte{sessionTrackStateChange, 0x01, 0x00}
	stWithSC.feedClientBytes(encodeMySQLPacket(0, append([]byte{comQuery}, []byte("CALL p_reset_sysvars()")...)))
	stWithSC.feedServerBytes(makeOK(0x4002, stateChangeItem))
	if st := stWithSC.State(); st.Trusted || !stWithSC.NeedsControlVerify() {
		t.Fatalf("CALL with STATE_CHANGE must revoke Trusted=false and flag NeedsControlVerify, got st=%+v needsVerify=%v",
			st, stWithSC.NeedsControlVerify())
	}
	// Re-arm and verify statusSessionStateChanged with empty changes (p_off_sc_then_reset signature) also revokes!
	if !stWithSC.MarkTrackingActiveWithMeta("alpha", true, "", true) {
		t.Fatalf("re-arm MarkTrackingActiveWithMeta failed")
	}
	stWithSC.feedClientBytes(encodeMySQLPacket(0, append([]byte{comQuery}, []byte("CALL p_off_sc_then_reset()")...)))
	stWithSC.feedServerBytes(makeOK(0x4002, nil))
	if st := stWithSC.State(); st.Trusted || !stWithSC.NeedsControlVerify() {
		t.Fatalf("CALL with status=0x4002 and empty changes must revoke Trusted=false, got st=%+v needsVerify=%v",
			st, stWithSC.NeedsControlVerify())
	}
}

// Read-only contract test for v19 P1 (VerifyTrackingViaControl physical instance, session, and live DB check).
// Covers same instance/same DB, different instance/same PROCESSLIST_ID, mismatched THREAD_ID, mismatched
// sessionNonce, missing row (0 rows), existing thread with NULL DB (""), changed DB (preserving spaces),
// contradictory rows, and missing user-conn identity.
func TestV19_VerifyTrackingViaControl_IdentityAndDBContract(t *testing.T) {
	ctx := context.Background()
	const (
		uuidA  = "11111111-2222-3333-4444-555555555555"
		uuidB  = "99999999-8888-7777-6666-555555555555"
		nonceA = "0123456789abcdef0123456789abcdef"
		nonceB = "fedcba9876543210fedcba9876543210"
		cid    = uint64(42)
		tid    = uint64(1042)
	)
	makeRows := func(srvUUID string, procID, thrID uint64, nonce string, db sql.NullString, scVal, sysVars string) []controlVerifyRow {
		return []controlVerifyRow{
			{ServerUUID: srvUUID, ProcesslistID: procID, ThreadID: thrID, ProcesslistDB: db, SessionNonce: nonce, VarName: "session_track_schema", VarValue: "ON"},
			{ServerUUID: srvUUID, ProcesslistID: procID, ThreadID: thrID, ProcesslistDB: db, SessionNonce: nonce, VarName: "session_track_system_variables", VarValue: sysVars},
			{ServerUUID: srvUUID, ProcesslistID: procID, ThreadID: thrID, ProcesslistDB: db, SessionNonce: nonce, VarName: "session_track_state_change", VarValue: scVal},
			{ServerUUID: srvUUID, ProcesslistID: procID, ThreadID: thrID, ProcesslistDB: db, SessionNonce: nonce, VarName: "sql_mode", VarValue: "STRICT_TRANS_TABLES"},
		}
	}
	fullSysVars := "session_track_schema,session_track_state_change,session_track_system_variables,sql_mode"

	newTarget := func(initialDB string) (*Conn, *Conn, uint64) {
		st := newSessionTrackConn(nil, nil, false, "")
		st.phase = stPhaseCommands
		st.sessionTrackNegotiated = true
		st.deprecateEOF = true
		if !st.MarkTrackingActiveWithMeta(initialDB, true, "", true) {
			t.Fatalf("MarkTrackingActiveWithMeta failed")
		}
		seqBefore := st.State().Seq
		// Simulate CALL with STATE_CHANGE revoking trust and requesting control verify.
		st.feedClientBytes(encodeMySQLPacket(0, append([]byte{comQuery}, []byte("CALL p_u()")...)))
		okPayload := []byte{0x00, 0x00, 0x00, 0x02, 0x40, 0x00, 0x00, 0x00, 0x03, sessionTrackStateChange, 0x01, '1'}
		st.feedServerBytes(encodeMySQLPacket(1, okPayload))
		if st.State().Trusted || !st.NeedsControlVerify() {
			t.Fatalf("expected untrusted + NeedsControlVerify before control check")
		}
		userConn := &Conn{
			sessionTrack:   st,
			serverConnID:   cid,
			serverUUID:     uuidA,
			serverThreadID: tid,
			sessionNonce:   nonceA,
			currentDB:      initialDB,
		}
		ctrlConn := &Conn{serverUUID: uuidA}
		return userConn, ctrlConn, seqBefore
	}

	t.Run("same_instance_same_thread_same_db", func(t *testing.T) {
		u, ctrl, seqBefore := newTarget("sqlm_demo")
		u.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			return makeRows(uuidA, cid, tid, nonceA, sql.NullString{String: "sqlm_demo", Valid: true}, "ON", fullSysVars), nil
		}
		ok, err := u.VerifyTrackingViaControl(ctx, ctrl)
		if err != nil || !ok {
			t.Fatalf("expected verified=true, got ok=%v err=%v", ok, err)
		}
		st := u.ProtocolDatabaseState()
		if !st.Trusted || !st.Known || st.Database != "sqlm_demo" || st.Seq != seqBefore {
			t.Fatalf("unexpected state: %+v (seqBefore=%d)", st, seqBefore)
		}
		if u.NeedsControlTrackingVerify() {
			t.Fatalf("NeedsControlTrackingVerify must be cleared")
		}
	})

	t.Run("different_instance_same_processlist_id", func(t *testing.T) {
		u, ctrl, _ := newTarget("sqlm_demo")
		u.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			return makeRows(uuidB, cid, tid, nonceA, sql.NullString{String: "sqlm_demo", Valid: true}, "ON", fullSysVars), nil
		}
		ok, err := u.VerifyTrackingViaControl(ctx, ctrl)
		if err != nil || ok {
			t.Fatalf("different server_uuid MUST fail closed, got ok=%v err=%v", ok, err)
		}
		if u.ProtocolDatabaseState().Trusted || u.NeedsControlTrackingVerify() {
			t.Fatalf("must stay untrusted and clear needsVerify, got st=%+v", u.ProtocolDatabaseState())
		}
	})

	t.Run("mismatched_thread_id_and_nonce", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			thrID uint64
			nonce string
		}{
			{"wrong_thread_id", tid + 1, nonceA},
			{"wrong_nonce", tid, nonceB},
		} {
			t.Run(tc.name, func(t *testing.T) {
				u, ctrl, _ := newTarget("sqlm_demo")
				u.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
					return makeRows(uuidA, cid, tc.thrID, tc.nonce, sql.NullString{String: "sqlm_demo", Valid: true}, "ON", fullSysVars), nil
				}
				ok, err := u.VerifyTrackingViaControl(ctx, ctrl)
				if err != nil || ok || u.ProtocolDatabaseState().Trusted {
					t.Fatalf("%s MUST fail closed, got ok=%v err=%v st=%+v", tc.name, ok, err, u.ProtocolDatabaseState())
				}
			})
		}
	})

	t.Run("missing_row_thread_gone", func(t *testing.T) {
		u, ctrl, _ := newTarget("sqlm_demo")
		u.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			return nil, nil
		}
		ok, err := u.VerifyTrackingViaControl(ctx, ctrl)
		if err != nil || ok || u.ProtocolDatabaseState().Trusted {
			t.Fatalf("missing thread (0 rows) MUST fail closed, got ok=%v err=%v st=%+v", ok, err, u.ProtocolDatabaseState())
		}
	})

	t.Run("existing_thread_null_db", func(t *testing.T) {
		u, ctrl, seqBefore := newTarget("sqlm_demo")
		u.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			return makeRows(uuidA, cid, tid, nonceA, sql.NullString{Valid: false}, "ON", fullSysVars), nil
		}
		ok, err := u.VerifyTrackingViaControl(ctx, ctrl)
		if err != nil || !ok {
			t.Fatalf("existing thread with NULL PROCESSLIST_DB must verify cleanly, got ok=%v err=%v", ok, err)
		}
		st := u.ProtocolDatabaseState()
		if !st.Trusted || !st.Known || st.Database != "" || st.Seq <= seqBefore {
			t.Fatalf("NULL DB must sync Database=\"\", Known=true, Trusted=true, and bump Seq; got %+v (prevSeq=%d)", st, seqBefore)
		}
	})

	t.Run("db_mismatch_syncs_live_db_verbatim_and_bumps_seq", func(t *testing.T) {
		u, ctrl, seqBefore := newTarget("sqlm_demo")
		u.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			return makeRows(uuidA, cid, tid, nonceA, sql.NullString{String: " ops  east ", Valid: true}, "ON", fullSysVars), nil
		}
		ok, err := u.VerifyTrackingViaControl(ctx, ctrl)
		if err != nil || !ok {
			t.Fatalf("db mismatch on verified same thread must sync live DB, got ok=%v err=%v", ok, err)
		}
		st := u.ProtocolDatabaseState()
		if !st.Trusted || !st.Known || st.Database != " ops  east " || st.Seq <= seqBefore {
			t.Fatalf("expected synced live DB with verbatim spaces & bumped Seq, got %+v (prevSeq=%d)", st, seqBefore)
		}
	})

	t.Run("contradictory_rows_and_missing_identity", func(t *testing.T) {
		// Contradictory PROCESSLIST_DB across rows
		u1, ctrl1, _ := newTarget("sqlm_demo")
		u1.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			r := makeRows(uuidA, cid, tid, nonceA, sql.NullString{String: "sqlm_demo", Valid: true}, "ON", fullSysVars)
			r[1].ProcesslistDB = sql.NullString{String: "other_db", Valid: true}
			return r, nil
		}
		if ok, err := u1.VerifyTrackingViaControl(ctx, ctrl1); err != nil || ok || u1.ProtocolDatabaseState().Trusted {
			t.Fatalf("contradictory PROCESSLIST_DB MUST fail closed, got ok=%v err=%v", ok, err)
		}

		// Contradictory duplicate variable values
		u2, ctrl2, _ := newTarget("sqlm_demo")
		u2.controlVerifyQuery = func(_ context.Context, _ *Conn, _ mysqlControlIdentity) ([]controlVerifyRow, error) {
			r := makeRows(uuidA, cid, tid, nonceA, sql.NullString{String: "sqlm_demo", Valid: true}, "ON", fullSysVars)
			r = append(r, controlVerifyRow{
				ServerUUID: uuidA, ProcesslistID: cid, ThreadID: tid,
				ProcesslistDB: sql.NullString{String: "sqlm_demo", Valid: true}, SessionNonce: nonceA,
				VarName: "session_track_schema", VarValue: "OFF",
			})
			return r, nil
		}
		if ok, err := u2.VerifyTrackingViaControl(ctx, ctrl2); err != nil || ok || u2.ProtocolDatabaseState().Trusted {
			t.Fatalf("contradictory duplicate var MUST fail closed, got ok=%v err=%v", ok, err)
		}

		// Missing physical identity on user conn (e.g. MariaDB or pre-8.0 MySQL)
		u3, ctrl3, _ := newTarget("sqlm_demo")
		u3.serverUUID = ""
		if ok, err := u3.VerifyTrackingViaControl(ctx, ctrl3); err == nil || ok || u3.ProtocolDatabaseState().Trusted {
			t.Fatalf("missing serverUUID MUST fail closed with error, got ok=%v err=%v", ok, err)
		}
	})
}

// Protocol wire-level contract test for v19 P2 (session_track_state_change recovery across all 4 orders
// plus negative controls where switch or watch list remains disabled).
func TestV19_SessionTrackConn_StateChangeRecoveryProtocolContract(t *testing.T) {
	makeSysVarItem := func(k, v string) []byte {
		var body []byte
		body = append(body, encodeLenEncInt(uint64(len(k)))...)
		body = append(body, k...)
		body = append(body, encodeLenEncInt(uint64(len(v)))...)
		body = append(body, v...)
		out := []byte{sessionTrackSysVars}
		out = append(out, encodeLenEncInt(uint64(len(body)))...)
		out = append(out, body...)
		return out
	}
	makeOK := func(status uint16, changes []byte) []byte {
		payload := []byte{0x00, 0x00, 0x00, byte(status), byte(status >> 8), 0x00, 0x00}
		if status&statusSessionStateChanged != 0 {
			payload = append(payload, 0x00)
			payload = append(payload, encodeLenEncInt(uint64(len(changes)))...)
			payload = append(payload, changes...)
		}
		return encodeMySQLPacket(1, payload)
	}
	sendCmd := func(st *sessionTrackConn, sqlText string, resp []byte) {
		st.feedClientBytes(encodeMySQLPacket(0, append([]byte{comQuery}, []byte(sqlText)...)))
		st.feedServerBytes(resp)
	}
	newArmed := func() *sessionTrackConn {
		st := newSessionTrackConn(nil, nil, false, "")
		st.phase = stPhaseCommands
		st.sessionTrackNegotiated = true
		st.deprecateEOF = true
		if !st.MarkTrackingActiveWithMeta("alpha", true, "", true) {
			t.Fatalf("MarkTrackingActiveWithMeta failed")
		}
		return st
	}
	fullList := "session_track_schema,session_track_state_change,session_track_system_variables,sql_mode"
	droppedList := "session_track_schema,session_track_system_variables,sql_mode"

	// Order 1: OFF then ON while watch list stays intact -> no echo needed, recovers immediately.
	st1 := newArmed()
	sendCmd(st1, "SET SESSION session_track_state_change = OFF", makeOK(0x4002, makeSysVarItem("session_track_state_change", "OFF")))
	if st1.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("order 1 OFF must not request echo")
	}
	sendCmd(st1, "SET SESSION session_track_state_change = ON", makeOK(0x4002, makeSysVarItem("session_track_state_change", "ON")))
	if st1.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("order 1 ON while watched must not request echo")
	}
	sendCmd(st1, "CALL p_ret_7()", makeOK(0x0002, nil))
	if !st1.State().Trusted {
		t.Fatalf("order 1 healthy CALL after recovery must remain Trusted=true")
	}

	// Order 2: Drop from watch list then re-add -> requests echo; echo SYSVAR(ON) restores trust.
	st2 := newArmed()
	sendCmd(st2, "SET SESSION session_track_system_variables = '"+droppedList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", droppedList)))
	sendCmd(st2, "SET SESSION session_track_system_variables = '"+fullList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", fullList)))
	if !st2.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("order 2 watch-list restore after gap MUST request state_change echo")
	}
	sendCmd(st2, "SET SESSION session_track_state_change = @@session_track_state_change", makeOK(0x4002, makeSysVarItem("session_track_state_change", "ON")))
	sendCmd(st2, "CALL p_ret_7()", makeOK(0x0002, nil))
	if !st2.State().Trusted {
		t.Fatalf("order 2 healthy CALL after echo ON must remain Trusted=true")
	}

	// Order 3: Disable both -> ON while unwatched (no SYSVAR) -> re-add watch list -> echo ON restores trust.
	st3 := newArmed()
	sendCmd(st3, "SET SESSION session_track_state_change = OFF", makeOK(0x4002, makeSysVarItem("session_track_state_change", "OFF")))
	sendCmd(st3, "SET SESSION session_track_system_variables = '"+droppedList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", droppedList)))
	sendCmd(st3, "SET SESSION session_track_state_change = ON", makeOK(0x0002, nil))
	sendCmd(st3, "SET SESSION session_track_system_variables = '"+fullList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", fullList)))
	if !st3.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("order 3 watch-list restore after unwatched ON MUST request echo")
	}
	sendCmd(st3, "SET SESSION session_track_state_change = @@session_track_state_change", makeOK(0x4002, makeSysVarItem("session_track_state_change", "ON")))
	sendCmd(st3, "CALL p_ret_7()", makeOK(0x0002, nil))
	if !st3.State().Trusted {
		t.Fatalf("order 3 healthy CALL after echo ON must remain Trusted=true")
	}

	// Order 4: Disable both -> re-add watch list (echo returns OFF!) -> then ON directly restores trust.
	st4 := newArmed()
	sendCmd(st4, "SET SESSION session_track_state_change = OFF", makeOK(0x4002, makeSysVarItem("session_track_state_change", "OFF")))
	sendCmd(st4, "SET SESSION session_track_system_variables = '"+droppedList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", droppedList)))
	sendCmd(st4, "SET SESSION session_track_system_variables = '"+fullList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", fullList)))
	if !st4.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("order 4 watch-list restore MUST request echo")
	}
	sendCmd(st4, "SET SESSION session_track_state_change = @@session_track_state_change", makeOK(0x4002, makeSysVarItem("session_track_state_change", "OFF")))
	sendCmd(st4, "SET SESSION session_track_state_change = ON", makeOK(0x4002, makeSysVarItem("session_track_state_change", "ON")))
	if st4.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("order 4 step 2 ON while watched must not request echo")
	}
	sendCmd(st4, "CALL p_ret_7()", makeOK(0x0002, nil))
	if !st4.State().Trusted {
		t.Fatalf("order 4 healthy CALL after recovery must remain Trusted=true")
	}

	// Negative control A: watch list restored while switch stays OFF (echo returns OFF) -> CALL revokes trust!
	stNegA := newArmed()
	sendCmd(stNegA, "SET SESSION session_track_state_change = OFF", makeOK(0x4002, makeSysVarItem("session_track_state_change", "OFF")))
	sendCmd(stNegA, "SET SESSION session_track_system_variables = '"+droppedList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", droppedList)))
	sendCmd(stNegA, "SET SESSION session_track_system_variables = '"+fullList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", fullList)))
	if !stNegA.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("neg A expected echo")
	}
	sendCmd(stNegA, "SET SESSION session_track_state_change = @@session_track_state_change", makeOK(0x4002, makeSysVarItem("session_track_state_change", "OFF")))
	sendCmd(stNegA, "CALL p_ret_7()", makeOK(0x0002, nil))
	if stNegA.State().Trusted {
		t.Fatalf("neg A: CALL while switch is OFF MUST revoke Trusted=false")
	}

	// Negative control B: switch turned ON while still dropped from watch list -> CALL revokes trust!
	stNegB := newArmed()
	sendCmd(stNegB, "SET SESSION session_track_system_variables = '"+droppedList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", droppedList)))
	sendCmd(stNegB, "SET SESSION session_track_state_change = ON", makeOK(0x0002, nil))
	sendCmd(stNegB, "CALL p_ret_7()", makeOK(0x0002, nil))
	if stNegB.State().Trusted {
		t.Fatalf("neg B: CALL while unwatched MUST revoke Trusted=false")
	}

	// Negative control C: combined SET re-adding watch list + setting SC=OFF (with STATE_CHANGE=1) -> CALL revokes trust!
	stNegC := newArmed()
	sendCmd(stNegC, "SET SESSION session_track_system_variables = '"+droppedList+"'", makeOK(0x4002, makeSysVarItem("session_track_system_variables", droppedList)))
	comboChanges := append(makeSysVarItem("session_track_state_change", "OFF"), makeSysVarItem("session_track_system_variables", fullList)...)
	comboChanges = append(comboChanges, sessionTrackStateChange, 0x01, '1')
	sendCmd(stNegC, "SET SESSION session_track_system_variables = '"+fullList+"', SESSION session_track_state_change = OFF", makeOK(0x4002, comboChanges))
	if stNegC.ConsumeNeedsStateChangeEcho() {
		t.Fatalf("neg C explicit SC=OFF must not request echo")
	}
	sendCmd(stNegC, "CALL p_ret_7()", makeOK(0x0002, nil))
	if stNegC.State().Trusted {
		t.Fatalf("neg C: CALL after combo re-add + SC=OFF MUST revoke Trusted=false")
	}
}

// Live real MySQL 8.4 driver-level test for v19 P1: verifies @@server_uuid, PS_CURRENT_THREAD_ID(),
// hesper_sid connect attribute, live PROCESSLIST_DB sync, NULL DB vs missing thread, and identity rejection.
func TestV19_RealMySQL84_VerifyTrackingViaControl_LiveIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	opener := NewOpener(dto.EngineMySQL)
	openRoot := func(dbName string) *Conn {
		raw, err := opener.Open(ctx, driver.ResolvedConfig{
			Engine:     dto.EngineMySQL,
			Host:       "127.0.0.1",
			Port:       13306,
			Username:   "root",
			Password:   "sqlm_root_pw",
			Database:   dbName,
			TimeoutSec: 5,
			TLS:        dto.TLSConfig{Mode: "disable"},
		})
		if err != nil {
			if os.Getenv("HESPER_REQUIRE_REAL_DB") == "1" {
				t.Fatalf("MySQL 8.4 not reachable: %v", err)
			}
			t.Skipf("MySQL 8.4 not reachable: %v", err)
		}
		return raw.(*Conn)
	}

	u := openRoot("sqlm_demo")
	defer func() { _ = u.Close() }()
	ctrl := openRoot("")
	defer func() { _ = ctrl.Close() }()

	if u.serverUUID == "" || u.serverThreadID == 0 || len(u.sessionNonce) != 32 {
		t.Fatalf("expected captured physical identity on MySQL 8.4, got uuid=%q tid=%d nonceLen=%d",
			u.serverUUID, u.serverThreadID, len(u.sessionNonce))
	}

	armNeedsVerify := func(c *Conn) {
		c.sessionTrack.mu.Lock()
		c.sessionTrack.trackTrusted = false
		c.sessionTrack.needsControlVerify = true
		c.sessionTrack.mu.Unlock()
	}

	// 1. Real same-instance, same-session verification succeeds with exact live DB.
	armNeedsVerify(u)
	if ok, err := u.VerifyTrackingViaControl(ctx, ctrl); err != nil || !ok {
		t.Fatalf("real same-instance VerifyTrackingViaControl failed: ok=%v err=%v", ok, err)
	}
	if st := u.ProtocolDatabaseState(); !st.Trusted || !st.Known || st.Database != "sqlm_demo" {
		t.Fatalf("unexpected state after real same-instance verify: %+v", st)
	}

	// 2. Foreign serverUUID (different instance) MUST be rejected.
	origUUID := u.serverUUID
	u.serverUUID = "00000000-0000-0000-0000-000000000000"
	armNeedsVerify(u)
	if ok, err := u.VerifyTrackingViaControl(ctx, ctrl); err != nil || ok || u.ProtocolDatabaseState().Trusted {
		t.Fatalf("foreign serverUUID MUST fail closed on real MySQL 8.4: ok=%v err=%v st=%+v", ok, err, u.ProtocolDatabaseState())
	}
	u.serverUUID = origUUID

	// 3. Mismatched serverThreadID MUST be rejected.
	origTID := u.serverThreadID
	u.serverThreadID = origTID + 999999
	armNeedsVerify(u)
	if ok, err := u.VerifyTrackingViaControl(ctx, ctrl); err != nil || ok || u.ProtocolDatabaseState().Trusted {
		t.Fatalf("mismatched threadID MUST fail closed on real MySQL 8.4: ok=%v err=%v st=%+v", ok, err, u.ProtocolDatabaseState())
	}
	u.serverThreadID = origTID

	// 4. Mismatched sessionNonce MUST be rejected.
	origNonce := u.sessionNonce
	u.sessionNonce = strings.Repeat("a", 32)
	armNeedsVerify(u)
	if ok, err := u.VerifyTrackingViaControl(ctx, ctrl); err != nil || ok || u.ProtocolDatabaseState().Trusted {
		t.Fatalf("mismatched sessionNonce MUST fail closed on real MySQL 8.4: ok=%v err=%v st=%+v", ok, err, u.ProtocolDatabaseState())
	}
	u.sessionNonce = origNonce

	// 5. Stale cached DB ("stale_db") MUST be overwritten by real live PROCESSLIST_DB ("sqlm_demo") and bump Seq.
	u.sessionTrack.mu.Lock()
	u.sessionTrack.currentDB = "stale_db"
	seqBefore := u.sessionTrack.schemaSeq
	u.sessionTrack.trackTrusted = false
	u.sessionTrack.needsControlVerify = true
	u.sessionTrack.mu.Unlock()
	if ok, err := u.VerifyTrackingViaControl(ctx, ctrl); err != nil || !ok {
		t.Fatalf("stale-DB live sync failed: ok=%v err=%v", ok, err)
	}
	if st := u.ProtocolDatabaseState(); !st.Trusted || !st.Known || st.Database != "sqlm_demo" || st.Seq <= seqBefore {
		t.Fatalf("expected synced DB=sqlm_demo and bumped Seq, got %+v (prevSeq=%d)", st, seqBefore)
	}

	// 6. Existing thread with NULL PROCESSLIST_DB ("") vs closed/missing thread.
	uEmpty := openRoot("")
	armNeedsVerify(uEmpty)
	if ok, err := uEmpty.VerifyTrackingViaControl(ctx, ctrl); err != nil || !ok {
		_ = uEmpty.Close()
		t.Fatalf("real empty-DB thread verify failed: ok=%v err=%v", ok, err)
	}
	if st := uEmpty.ProtocolDatabaseState(); !st.Trusted || !st.Known || st.Database != "" {
		_ = uEmpty.Close()
		t.Fatalf("expected Trusted=true Known=true Database=\"\" for NULL PROCESSLIST_DB, got %+v", st)
	}
	// Now close uEmpty so its thread disappears on server -> VerifyTrackingViaControl MUST return false!
	_ = uEmpty.Close()
	// Wait briefly for mysqld to remove the closed thread from performance_schema.threads.
	deadline := time.Now().Add(2 * time.Second)
	var goneOK bool
	for {
		armNeedsVerify(uEmpty)
		var gerr error
		goneOK, gerr = uEmpty.VerifyTrackingViaControl(ctx, ctrl)
		if gerr != nil {
			t.Fatalf("verify after close returned error: %v", gerr)
		}
		if !goneOK || time.Now().After(deadline) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if goneOK || uEmpty.ProtocolDatabaseState().Trusted {
		t.Fatalf("missing/closed thread MUST fail closed on real MySQL 8.4, got ok=%v st=%+v", goneOK, uEmpty.ProtocolDatabaseState())
	}
}
