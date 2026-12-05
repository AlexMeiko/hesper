package oracle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/converters"
	"github.com/sijms/go-ora/v3/network"
	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestOracleBeginDataImportSafetyAndLifecycle(t *testing.T) {
	ctx := t.Context()
	defaultTarget := driver.OracleDataImportTarget{
		Database: "FREEPDB1",
		Schema:   "HESPER_OWNER",
		Table:    "ORDERS",
		Columns: []driver.OracleDataImportColumn{
			{Name: "ID", DataType: "NUMBER"},
			{Name: "TITLE", DataType: "VARCHAR2(100)"},
			{Name: "AMOUNT", DataType: "NUMBER(38,10)"},
		},
	}

	t.Run("ReadOnly connection fails closed BEFORE LOCK TABLE and SQL Editor Conn.Exec stays fail-closed", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, true)

		_, err := c.BeginDataImport(ctx, defaultTarget, false)
		requireCode(t, err, dto.ErrReadOnlyDenied)
		if len(fix.executedSQL) != 0 {
			t.Fatalf("ReadOnly connection must not touch wire, got %v", fix.executedSQL)
		}
		if c.WriteSent() {
			t.Fatalf("expected WriteSent=false after read-only rejection")
		}

		// clientReadOnly=true on RW connection also fails closed.
		fixRW := defaultScriptedOrdersFixture()
		cRW := newScriptedOracleConn(t, fixRW, false)
		_, err = cRW.BeginDataImport(ctx, defaultTarget, true)
		requireCode(t, err, dto.ErrReadOnlyDenied)
		if len(fixRW.executedSQL) != 0 {
			t.Fatalf("clientReadOnly must not touch wire, got %v", fixRW.executedSQL)
		}

		// SQL Editor Conn.Exec remains 100% fail-closed even on RW Oracle connection.
		_, execErr := cRW.Exec(ctx, driver.BoundStatement{SQL: `INSERT INTO "HESPER_OWNER"."ORDERS" ("ID") VALUES (1)`})
		requireCode(t, execErr, dto.ErrReadOnlyDenied)
	})

	t.Run("Invalid target metadata rejected pre-wire", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		_, err := c.BeginDataImport(ctx, driver.OracleDataImportTarget{
			Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "", Columns: defaultTarget.Columns,
		}, false)
		requireCode(t, err, dto.ErrInvalidArgument)

		_, err = c.BeginDataImport(ctx, driver.OracleDataImportTarget{
			Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS", Columns: nil,
		}, false)
		requireCode(t, err, dto.ErrInvalidArgument)

		_, err = c.BeginDataImport(ctx, driver.OracleDataImportTarget{
			Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS",
			Columns: []driver.OracleDataImportColumn{{Name: "ID"}, {Name: "ID"}},
		}, false)
		requireCode(t, err, dto.ErrInvalidArgument)

		if len(fix.executedSQL) != 0 {
			t.Fatalf("invalid metadata must not execute SQL, got %v", fix.executedSQL)
		}
	})

	t.Run("ORA-00054 lock contention rolls back cleanly and releases active slot", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.lockErr = &network.OracleError{ErrCode: 54, ErrMsg: "resource busy"}
		c := newScriptedOracleConn(t, fix, false)

		_, err := c.BeginDataImport(ctx, defaultTarget, false)
		requireCode(t, err, dto.ErrConcurrencyConflict)
		if len(fix.executedSQL) != 1 || fix.executedSQL[0] != `LOCK TABLE "HESPER_OWNER"."ORDERS" IN ROW SHARE MODE NOWAIT` {
			t.Fatalf("unexpected lock SQL: %v", fix.executedSQL)
		}
		if fix.rollbackCount != 1 {
			t.Fatalf("expected 1 cleanup rollback on ORA-00054, got %d", fix.rollbackCount)
		}

		// Slot released: subsequent BeginDataImport succeeds once lock contention clears.
		fix.lockErr = nil
		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("expected connection reusable after ORA-00054: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("cleanup rollback: %v", err)
		}
	})

	t.Run("InsertRows acquires ROW SHARE NOWAIT, encodes lossless 38-digit NUMBER & NULL vs empty string, and commits", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("BeginDataImport: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

		const bigID = "9007199254740993"
		const exact38 = "12345678901234567890.123456789012345678"

		inserted, failedIdx, err := tx.InsertRows(ctx, [][]any{
			{driver.OracleNumberParam(bigID), "alpha", json.Number(exact38)},
			{int64(9007199254740994), "", nil},
		})
		if err != nil || inserted != 2 || failedIdx != -1 {
			t.Fatalf("InsertRows: inserted=%d failedIdx=%d err=%v", inserted, failedIdx, err)
		}

		// Statement 0: LOCK TABLE; Statement 1 & 2: parameterized INSERT INTO ... VALUES (:1, :2, :3)
		if len(fix.executedSQL) != 3 {
			t.Fatalf("expected 3 SQL statements (LOCK + 2 INSERT), got %d: %v", len(fix.executedSQL), fix.executedSQL)
		}
		if fix.executedSQL[0] != `LOCK TABLE "HESPER_OWNER"."ORDERS" IN ROW SHARE MODE NOWAIT` {
			t.Fatalf("unexpected lock SQL: %q", fix.executedSQL[0])
		}
		wantInsertSQL := `INSERT INTO "HESPER_OWNER"."ORDERS" ("ID", "TITLE", "AMOUNT") VALUES (:1, :2, :3)`
		if fix.executedSQL[1] != wantInsertSQL || fix.executedSQL[2] != wantInsertSQL {
			t.Fatalf("unexpected insert SQLs: %q | %q", fix.executedSQL[1], fix.executedSQL[2])
		}

		// Row 1 arg 0 (bigID) & arg 2 (exact38) encoded as lossless oraTypes.Number wire bytes!
		row1Args := fix.executedArgs[1]
		idNum, ok := row1Args[0].(oraTypes.Number)
		if !ok {
			t.Fatalf("expected oraTypes.Number for ID, got %T", row1Args[0])
		}
		if decoded, dErr := converters.NumberToString(idNum.Bytes()); dErr != nil || decoded != bigID {
			t.Fatalf("ID NUMBER round-trip = (%q, %v), want %q", decoded, dErr, bigID)
		}
		amtNum, ok := row1Args[2].(oraTypes.Number)
		if !ok {
			t.Fatalf("expected oraTypes.Number for AMOUNT, got %T", row1Args[2])
		}
		if decoded, dErr := converters.NumberToString(amtNum.Bytes()); dErr != nil || decoded != exact38 {
			t.Fatalf("AMOUNT NUMBER round-trip = (%q, %v), want %q", decoded, dErr, exact38)
		}

		// Row 2: empty string "" on VARCHAR2 passes "", nil on NUMBER passes nil (SQL NULL)
		row2Args := fix.executedArgs[2]
		if s, ok := row2Args[1].(string); !ok || s != "" {
			t.Fatalf("expected empty string arg for TITLE, got %T(%#v)", row2Args[1], row2Args[1])
		}
		if row2Args[2] != nil {
			t.Fatalf("expected nil SQL NULL arg for AMOUNT, got %T(%#v)", row2Args[2], row2Args[2])
		}

		res := tx.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeCommitted || res.Err != nil {
			t.Fatalf("Commit: got %+v, want Committed", res)
		}
		// Repeat commit fails closed.
		res2 := tx.Commit(ctx)
		if res2.Outcome != driver.CommitOutcomeNotCommitted || res2.Err == nil || res2.Err.Code != dto.ErrTxAborted {
			t.Fatalf("repeat Commit: got %+v, want NotCommitted + ErrTxAborted", res2)
		}
	})

	t.Run("ContinueOnError survives statement-level constraint error and commits valid rows", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("BeginDataImport: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

		// Row 1 succeeds
		if err := tx.InsertRow(ctx, []any{int64(1), "ok-1", "10.5"}); err != nil {
			t.Fatalf("row 1: %v", err)
		}
		// Row 2 hits ORA-00001 unique constraint violation
		fix.execErr = &network.OracleError{ErrCode: 1, ErrMsg: "unique constraint violated"}
		err2 := tx.InsertRow(ctx, []any{int64(1), "dup-2", "20.5"})
		requireCode(t, err2, dto.ErrInvalidArgument)
		if c.closed.Load() {
			t.Fatalf("statement-level ORA-00001 must NOT abort healthy physical session")
		}
		// Row 3 succeeds on same open transaction
		fix.execErr = nil
		if err := tx.InsertRow(ctx, []any{int64(2), "ok-3", "30.5"}); err != nil {
			t.Fatalf("row 3: %v", err)
		}
		res := tx.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeCommitted {
			t.Fatalf("expected CommitOutcomeCommitted, got %+v", res)
		}
	})

	t.Run("InsertRows stops on first error and returns exact inserted count and failedIndex", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("BeginDataImport: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

		// Row 2 has invalid empty string on NUMBER column -> fails pre-wire validation with WriteSent=false!
		inserted, failedIdx, err := tx.InsertRows(ctx, [][]any{
			{int64(1), "ok-1", "10.0"},
			{int64(2), "bad-num", ""},
			{int64(3), "never-run", "30.0"},
		})
		requireCode(t, err, dto.ErrInvalidArgument)
		if inserted != 1 || failedIdx != 1 {
			t.Fatalf("expected inserted=1 failedIdx=1, got inserted=%d failedIdx=%d", inserted, failedIdx)
		}
		if c.WriteSent() {
			t.Fatalf("pre-wire validation failure on row 2 must keep WriteSent=false")
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
	})

	t.Run("Commit after WriteSent with EOF returns CommitOutcomeUnknown and aborts physical session", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.writeOnCommit = true
		fix.commitErr = io.EOF
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("BeginDataImport: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

		res := tx.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeUnknown || res.Err == nil || res.Err.Code != dto.ErrCommitOutcomeUnknown || res.Err.RetrySafe {
			t.Fatalf("expected CommitOutcomeUnknown (RetrySafe=false), got %+v", res)
		}
		if !c.closed.Load() {
			t.Fatalf("expected physical session aborted on CommitOutcomeUnknown")
		}
	})

	t.Run("Rollback with canceled ctx after AbortInFlight still finishes tx and releases active slot", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("BeginDataImport: %v", err)
		}
		c.AbortInFlight()

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if rbErr := tx.Rollback(canceledCtx); rbErr != nil {
			t.Fatalf("Rollback(canceledCtx) after AbortInFlight: got %v, want nil", rbErr)
		}
		if fix.rollbackCount != 1 {
			t.Fatalf("expected underlying sql.Tx rollback cleanup, got %d", fix.rollbackCount)
		}
		// Active slot must be released so acquiring c.active does not block.
		select {
		case c.active <- struct{}{}:
			<-c.active
		default:
			t.Fatalf("expected c.active slot released after Rollback on aborted conn")
		}
		// Transaction must be marked done.
		requireCode(t, tx.InsertRow(ctx, []any{int64(1), "after-rb", "1.0"}), dto.ErrTxAborted)
	})

	t.Run("Rollback with canceled ctx on OPEN conn still rolls back, releases active slot, and lets Close finish", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginDataImport(ctx, defaultTarget, false)
		if err != nil {
			t.Fatalf("BeginDataImport: %v", err)
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if rbErr := tx.Rollback(canceledCtx); rbErr != nil {
			t.Fatalf("Rollback(canceledCtx) on open conn: got %v, want nil", rbErr)
		}
		if fix.rollbackCount != 1 {
			t.Fatalf("expected underlying sql.Tx rollback on open conn, got %d", fix.rollbackCount)
		}
		select {
		case c.active <- struct{}{}:
			<-c.active
		default:
			t.Fatalf("expected c.active slot released after Rollback(canceledCtx) on open conn")
		}
		requireCode(t, tx.InsertRow(ctx, []any{int64(1), "after-rb", "1.0"}), dto.ErrTxAborted)

		closeDone := make(chan error, 1)
		go func() { closeDone <- c.Close() }()
		select {
		case closeErr := <-closeDone:
			if closeErr != nil {
				t.Fatalf("Close after Rollback(canceledCtx): %v", closeErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Conn.Close deadlocked after Rollback(canceledCtx) on open conn")
		}
	})
}

func TestBuildOracleDataInsertStmtTypedConversions(t *testing.T) {
	cols := []preparedOracleImportCol{
		{name: "D", quotedName: `"D"`, kind: classifyOracleImportColKind("DATE")},
		{name: "TS", quotedName: `"TS"`, kind: classifyOracleImportColKind("TIMESTAMP(6)")},
		{name: "TSTZ", quotedName: `"TSTZ"`, kind: classifyOracleImportColKind("TIMESTAMP(6) WITH TIME ZONE")},
		{name: "TSLTZ", quotedName: `"TSLTZ"`, kind: classifyOracleImportColKind("TIMESTAMP(6) WITH LOCAL TIME ZONE")},
		{name: "R", quotedName: `"R"`, kind: classifyOracleImportColKind("RAW(16)")},
		{name: "B", quotedName: `"B"`, kind: classifyOracleImportColKind("BLOB")},
		{name: "B_EMPTY", quotedName: `"B_EMPTY"`, kind: classifyOracleImportColKind("BLOB")},
		{name: "C", quotedName: `"C"`, kind: classifyOracleImportColKind("CLOB")},
		{name: "C_EMPTY", quotedName: `"C_EMPTY"`, kind: classifyOracleImportColKind("NCLOB")},
		{name: "FLG", quotedName: `"FLG"`, kind: classifyOracleImportColKind("BOOLEAN")},
	}
	prefix := `INSERT INTO "S"."T" ("D", "TS", "TSTZ", "TSLTZ", "R", "B", "B_EMPTY", "C", "C_EMPTY", "FLG") VALUES (`

	sqlText, args, err := buildOracleDataInsertStmt(prefix, cols, []any{
		"2026-12-05",
		"2026-12-05T14:30:15.123456",
		"2026-12-05T14:30:15Z",
		"2026-12-05 14:30:15 +08:00",
		"0xDEADBEEF",
		[]byte{0x01, 0x02},
		[]byte{},
		"long-clob-text",
		"",
		"true",
	})
	if err != nil {
		t.Fatalf("buildOracleDataInsertStmt: %v", err)
	}
	for _, want := range []string{
		`TO_DATE(:1, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')`,
		`TO_TIMESTAMP(:2, 'SYYYY-MM-DD HH24:MI:SS.FF9', 'NLS_CALENDAR=GREGORIAN')`,
		`TO_TIMESTAMP_TZ(:3, 'SYYYY-MM-DD HH24:MI:SS TZH:TZM', 'NLS_CALENDAR=GREGORIAN')`,
		`CAST(TO_TIMESTAMP_TZ(:4, 'SYYYY-MM-DD HH24:MI:SS TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)`,
		`:5`,
		`:6`,
		`EMPTY_BLOB()`,
		`:7`,
		`EMPTY_CLOB()`,
		`:8`,
	} {
		if !strings.Contains(sqlText, want) {
			t.Fatalf("SQL missing %q:\n%s", want, sqlText)
		}
	}
	if len(args) != 8 {
		t.Fatalf("expected 8 bind args, got %d: %#v", len(args), args)
	}
	if args[0] != "2026-12-05 00:00:00" {
		t.Fatalf("unexpected DATE arg: %#v", args[0])
	}
	if args[1] != "2026-12-05 14:30:15.123456" {
		t.Fatalf("unexpected TIMESTAMP arg: %#v", args[1])
	}
	if args[2] != "2026-12-05 14:30:15 +00:00" {
		t.Fatalf("unexpected TIMESTAMPTZ arg: %#v", args[2])
	}
	if args[3] != "2026-12-05 14:30:15 +08:00" {
		t.Fatalf("unexpected TIMESTAMPLTZ arg: %#v", args[3])
	}
	if rawBytes, ok := args[4].([]byte); !ok || !bytes.Equal(rawBytes, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("unexpected RAW arg: %T(%#v)", args[4], args[4])
	}
	if _, ok := args[5].(oraTypes.Blob); !ok {
		t.Fatalf("expected oraTypes.Blob arg, got %T", args[5])
	}
	if _, ok := args[6].(oraTypes.Clob); !ok {
		t.Fatalf("expected oraTypes.Clob arg, got %T", args[6])
	}
	if flg, ok := args[7].(bool); !ok || !flg {
		t.Fatalf("expected bool(true) arg, got %T(%#v)", args[7], args[7])
	}
}

func TestOracleRealDataImportRoundTripAndAtomicity(t *testing.T) {
	if os.Getenv("HESPER_REQUIRE_ORACLE") != "1" && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD to run Oracle real data import test")
	}
	ownerUser := os.Getenv("ORACLE_OWNER_USER")
	ownerPass := os.Getenv("ORACLE_OWNER_PASSWORD")
	owner := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner == "" {
		owner = ownerUser
	}
	if ownerUser == "" || ownerPass == "" || owner == "" {
		if os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
			t.Fatal("HESPER_REQUIRE_ORACLE=1 requires ORACLE_OWNER_USER, ORACLE_OWNER_PASSWORD, and HESPER_ORACLE_FIXTURE_OWNER")
		}
		t.Skip("set ORACLE_OWNER_USER and ORACLE_OWNER_PASSWORD to run Oracle real data import test")
	}
	port, err := strconv.Atoi(os.Getenv("ORACLE_PORT"))
	if err != nil {
		t.Fatalf("invalid ORACLE_PORT: %v", err)
	}

	ctx := t.Context()
	cfg := driver.ResolvedConfig{
		Engine:     engine,
		Host:       os.Getenv("ORACLE_HOST"),
		Port:       port,
		Database:   os.Getenv("ORACLE_SERVICE"),
		Username:   ownerUser,
		Password:   ownerPass,
		ReadOnly:   false,
		TimeoutSec: 15,
	}
	c := openReal(t, NewOpener(), cfg)

	tbl := fmt.Sprintf("DI_TEST_%d", time.Now().UnixNano()%1000000)
	ddl := fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		ID NUMBER(20,0) PRIMARY KEY,
		AMT NUMBER(38,10),
		TITLE VARCHAR2(100),
		D DATE,
		TS TIMESTAMP(6),
		BIN RAW(16),
		DOC CLOB,
		BIN_LOB BLOB
	)`, owner, tbl)
	if _, err := c.ExecImportStmt(ctx, driver.BoundStatement{SQL: ddl}); err != nil {
		t.Fatalf("create scratch Oracle table: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.ExecImportStmt(context.Background(), driver.BoundStatement{
			SQL: fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tbl),
		})
	})

	target := driver.OracleDataImportTarget{
		Database: cfg.Database,
		Schema:   owner,
		Table:    tbl,
		Columns: []driver.OracleDataImportColumn{
			{Name: "ID", DataType: "NUMBER(20,0)"},
			{Name: "AMT", DataType: "NUMBER(38,10)"},
			{Name: "TITLE", DataType: "VARCHAR2(100)"},
			{Name: "D", DataType: "DATE"},
			{Name: "TS", DataType: "TIMESTAMP(6)"},
			{Name: "BIN", DataType: "RAW(16)"},
			{Name: "DOC", DataType: "CLOB"},
			{Name: "BIN_LOB", DataType: "BLOB"},
		},
	}

	const bigID = "9007199254740993"
	const exactAmt = "12345678901234567890.1234567891"
	longClob := strings.Repeat("hesper-oracle-clob-", 300) // > 4000 bytes
	longBlob := bytes.Repeat([]byte{0xca, 0xfe, 0xba, 0xbe}, 1200)

	// Helper retrying post-DDL ORA-01466 (ErrConcurrencyConflict) across Oracle's SMON_SCN_TIME window.
	streamWithORA01466Retry := func(cols []string) (driver.RowStream, error) {
		var (
			s   driver.RowStream
			err error
		)
		for attempt := 0; attempt <= 5; attempt++ {
			s, err = c.StreamTableForExport(ctx, cfg.Database, owner, tbl, cols)
			if err == nil {
				return s, nil
			}
			var ae *dto.AppError
			if !errors.As(err, &ae) || ae.Code != dto.ErrConcurrencyConflict || attempt == 5 {
				return nil, err
			}
			time.Sleep(750 * time.Millisecond)
		}
		return nil, err
	}

	// 1. Atomic InsertRows + Commit
	tx, err := c.BeginDataImport(ctx, target, false)
	if err != nil {
		t.Fatalf("BeginDataImport: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	inserted, failedIdx, err := tx.InsertRows(ctx, [][]any{
		{driver.OracleNumberParam(bigID), driver.OracleNumberParam(exactAmt), "row-one", "2026-12-05 14:30:00", "2026-12-05T14:30:00.123456", "0xDEADBEEF", longClob, longBlob},
		{int64(9007199254740994), nil, nil, nil, nil, nil, "", []byte{}},
	})
	if err != nil || inserted != 2 || failedIdx != -1 {
		t.Fatalf("InsertRows: inserted=%d failedIdx=%d err=%v", inserted, failedIdx, err)
	}
	res := tx.Commit(ctx)
	if res.Outcome != driver.CommitOutcomeCommitted || res.Err != nil {
		t.Fatalf("Commit: got %+v", res)
	}

	// Verify lossless readback via StreamTableForExport (incl. CLOB > 4000, BLOB > 4000, EMPTY_CLOB, EMPTY_BLOB).
	blobs := make(map[string][]byte)
	var blobSeq int
	registerBlob := func(_, _ string, data []byte) string {
		blobSeq++
		ref := fmt.Sprintf("b%d", blobSeq)
		blobs[ref] = append([]byte(nil), data...)
		return ref
	}
	stream, err := streamWithORA01466Retry([]string{"ID", "AMT", "TITLE", "D", "TS", "BIN", "DOC", "BIN_LOB"})
	if err != nil {
		t.Fatalf("StreamTableForExport: %v", err)
	}
	byID := make(map[string][]dto.CellValue)
	for {
		r, ok, nErr := stream.Next(registerBlob)
		if nErr != nil {
			_ = stream.Close()
			t.Fatalf("stream.Next: %v", nErr)
		}
		if !ok {
			break
		}
		byID[r[0].Text] = r
	}
	_ = stream.Close()

	row1, ok := byID[bigID]
	if !ok {
		t.Fatalf("missing row1 %q in %v", bigID, byID)
	}
	gotDoc := row1[6].Text
	if row1[6].StreamRef != "" {
		gotDoc = string(blobs[row1[6].StreamRef])
	}
	gotBlob := blobs[row1[7].StreamRef]
	if row1[1].Text != exactAmt || row1[2].Text != "row-one" ||
		row1[3].Text != "2026-12-05 14:30:00" || row1[4].Text != "2026-12-05 14:30:00.123456" ||
		row1[5].Text != "0xDEADBEEF" || gotDoc != longClob || !bytes.Equal(gotBlob, longBlob) {
		t.Fatalf("unexpected Oracle row1 readback: amt=%q title=%q d=%q ts=%q bin=%q docLen=%d blobLen=%d",
			row1[1].Text, row1[2].Text, row1[3].Text, row1[4].Text, row1[5].Text, len(gotDoc), len(gotBlob))
	}
	row2, ok := byID["9007199254740994"]
	if !ok {
		t.Fatalf("missing row2 in %v", byID)
	}
	if row2[1].Kind != dto.KindNull || row2[6].Kind != dto.KindString || row2[6].Text != "" || row2[7].Kind != dto.KindBinary || row2[7].ByteLength != 0 {
		t.Fatalf("unexpected Oracle row2 readback: %+v", row2)
	}

	// 2. Duplicate PK inside ContinueOnError=false -> Rollback leaves exactly 2 rows
	tx2, err := c.BeginDataImport(ctx, target, false)
	if err != nil {
		t.Fatalf("BeginDataImport 2: %v", err)
	}
	t.Cleanup(func() { _ = tx2.Rollback(context.Background()) })
	ins2, failIdx2, err2 := tx2.InsertRows(ctx, [][]any{
		{int64(9007199254740995), "1", "temp", nil, nil, nil, nil, nil},
		{driver.OracleNumberParam(bigID), "2", "dup", nil, nil, nil, nil, nil},
	})
	requireCode(t, err2, dto.ErrInvalidArgument)
	if ins2 != 1 || failIdx2 != 1 {
		t.Fatalf("expected ins2=1 failIdx2=1, got ins2=%d failIdx2=%d", ins2, failIdx2)
	}
	if err := tx2.Rollback(ctx); err != nil {
		t.Fatalf("Rollback 2: %v", err)
	}

	// 3. ContinueOnError: ORA-00001 on row 1, valid row 2 succeeds & commits -> total 3 rows!
	tx3, err := c.BeginDataImport(ctx, target, false)
	if err != nil {
		t.Fatalf("BeginDataImport 3: %v", err)
	}
	t.Cleanup(func() { _ = tx3.Rollback(context.Background()) })
	requireCode(t, tx3.InsertRow(ctx, []any{driver.OracleNumberParam(bigID), "2", "dup", nil, nil, nil, nil, nil}), dto.ErrInvalidArgument)
	if err := tx3.InsertRow(ctx, []any{int64(9007199254740996), "99.5", "ok-after-dup", nil, nil, nil, nil, nil}); err != nil {
		t.Fatalf("InsertRow after ORA-00001 failed: %v", err)
	}
	if cRes := tx3.Commit(ctx); cRes.Outcome != driver.CommitOutcomeCommitted {
		t.Fatalf("Commit 3: got %+v", cRes)
	}
	cntStream, err := streamWithORA01466Retry([]string{"ID"})
	if err != nil {
		t.Fatalf("count StreamTableForExport: %v", err)
	}
	rowCount := 0
	for {
		_, ok, nErr := cntStream.Next(nil)
		if nErr != nil {
			_ = cntStream.Close()
			t.Fatalf("count stream.Next: %v", nErr)
		}
		if !ok {
			break
		}
		rowCount++
	}
	_ = cntStream.Close()
	if rowCount != 3 {
		t.Fatalf("expected 3 rows after ContinueOnError commit, got %d", rowCount)
	}
}
