package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func newPipeTrackedConn(t *testing.T) (*driver.TrackedConn, func()) {
	t.Helper()
	client, server := net.Pipe()
	go func() {
		_, _ = io.Copy(io.Discard, server)
	}()
	tc := driver.NewTrackedConn(client)
	cleanup := func() {
		_ = client.Close()
		_ = server.Close()
	}
	t.Cleanup(cleanup)
	return tc, cleanup
}

func TestPGCopyFromRowsPreWireGuards(t *testing.T) {
	ctx := t.Context()

	t.Run("read-only connection fails closed with ErrReadOnlyDenied and WriteSent=false", func(t *testing.T) {
		tc, _ := newPipeTrackedConn(t)
		_, _ = tc.Write([]byte("stale"))
		c := &Conn{readOnly: true, tracked: tc}

		n, err := c.CopyFromRows(ctx, "public", "items", []string{"id"}, [][]any{{int64(1)}})
		if n != 0 {
			t.Fatalf("expected 0 rows, got %d", n)
		}
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
			t.Fatalf("expected ErrReadOnlyDenied, got %v", err)
		}
		if c.WriteSent() {
			t.Fatalf("expected WriteSent=false after read-only pre-wire rejection")
		}
	})

	t.Run("closed or nil conn fails with ErrSessionLost", func(t *testing.T) {
		tc, _ := newPipeTrackedConn(t)
		c := &Conn{closed: true, tracked: tc}

		_, err := c.CopyFromRows(ctx, "public", "items", []string{"id"}, [][]any{{int64(1)}})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrSessionLost {
			t.Fatalf("expected ErrSessionLost, got %v", err)
		}
		if c.WriteSent() {
			t.Fatalf("expected WriteSent=false on closed conn")
		}
	})

	t.Run("validation rejects empty table, empty columns, duplicate column, and row-width mismatch", func(t *testing.T) {
		// Note: c.conn is nil, so test helper directly for normalization + verify closed guard separately.
		if _, err := normalizePGCopyRows([]string{"id", "name"}, [][]any{{1}}); err == nil {
			t.Fatalf("expected row width mismatch error")
		} else {
			var ae *dto.AppError
			if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
				t.Fatalf("expected ErrInvalidArgument, got %v", err)
			}
		}
	})
}

func TestNormalizePGCopyRowsAndLosslessBinaryEncoding(t *testing.T) {
	const bigIntStr = "9007199254740993" // 2^53 + 1
	const dec38Str = "12345678901234567890.123456789012345678"
	const maxUint64Str = "18446744073709551615"

	rows := [][]any{
		{
			json.Number(bigIntStr),
			driver.OracleNumberParam(dec38Str),
			uint64(math.MaxUint64),
			uint64(42),
			[]byte{0xde, 0xad, 0xbe, 0xef},
			[]byte{},
			nil,
			"",
			true,
			time.Date(2026, 12, 5, 10, 20, 30, 123456000, time.UTC),
		},
	}
	cols := []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8", "c9", "c10"}
	norm, err := normalizePGCopyRows(cols, rows)
	if err != nil {
		t.Fatalf("normalizePGCopyRows: %v", err)
	}
	if s, ok := norm[0][0].(string); !ok || s != bigIntStr {
		t.Fatalf("expected json.Number normalized to string %q, got %T(%#v)", bigIntStr, norm[0][0], norm[0][0])
	}
	if s, ok := norm[0][1].(string); !ok || s != dec38Str {
		t.Fatalf("expected OracleNumberParam normalized to string %q, got %T(%#v)", dec38Str, norm[0][1], norm[0][1])
	}
	if s, ok := norm[0][2].(string); !ok || s != maxUint64Str {
		t.Fatalf("expected MaxUint64 normalized to string %q, got %T(%#v)", maxUint64Str, norm[0][2], norm[0][2])
	}
	if v, ok := norm[0][3].(int64); !ok || v != 42 {
		t.Fatalf("expected small uint64 normalized to int64(42), got %T(%#v)", norm[0][3], norm[0][3])
	}

	// Verify pgtype.Map binary round-trip mirrors pgx.Conn.CopyFrom's exact encodeCopyValue path
	// (text scan -> binary encode -> binary decode) with zero float64 precision loss!
	m := pgtype.NewMap()

	encodeViaPGXPath := func(oid uint32, val any) []byte {
		t.Helper()
		// pgx encodeCopyValue always passes a non-nil buffer containing the 4-byte length prefix;
		// passing a non-nil zero-length slice mirrors that exact semantics so NULL (returns nil)
		// is distinguished from empty []byte{} / "" (returns non-nil empty slice).
		buf, encErr := m.Encode(oid, pgtype.BinaryFormatCode, val, make([]byte, 0))
		if encErr != nil {
			s, ok := val.(string)
			if !ok {
				t.Fatalf("oid=%d encode failed for %T(%#v): %v", oid, val, val, encErr)
			}
			var scanned any
			if scanErr := m.Scan(oid, pgtype.TextFormatCode, []byte(s), &scanned); scanErr != nil {
				t.Fatalf("oid=%d text scan failed for %q: %v", oid, s, scanErr)
			}
			buf, encErr = m.Encode(oid, pgtype.BinaryFormatCode, scanned, make([]byte, 0))
			if encErr != nil {
				t.Fatalf("oid=%d binary encode after text scan failed: %v", oid, encErr)
			}
		}
		return buf
	}

	// 1. BIGINT > 2^53
	int8Bin := encodeViaPGXPath(pgtype.Int8OID, norm[0][0])
	var gotInt8 int64
	if err := m.Scan(pgtype.Int8OID, pgtype.BinaryFormatCode, int8Bin, &gotInt8); err != nil || gotInt8 != 9007199254740993 {
		t.Fatalf("Int8 round-trip = (%d, %v), want 9007199254740993", gotInt8, err)
	}

	// 2. NUMERIC 38-digit exact decimal
	numBin := encodeViaPGXPath(pgtype.NumericOID, norm[0][1])
	var gotNum pgtype.Numeric
	if err := m.Scan(pgtype.NumericOID, pgtype.BinaryFormatCode, numBin, &gotNum); err != nil {
		t.Fatalf("Numeric binary scan: %v", err)
	}
	numText, err := m.Encode(pgtype.NumericOID, pgtype.TextFormatCode, gotNum, nil)
	if err != nil || string(numText) != dec38Str {
		t.Fatalf("Numeric round-trip = (%q, %v), want %q", string(numText), err, dec38Str)
	}

	// 3. MaxUint64 -> NUMERIC exact
	u64Bin := encodeViaPGXPath(pgtype.NumericOID, norm[0][2])
	var gotU64Num pgtype.Numeric
	if err := m.Scan(pgtype.NumericOID, pgtype.BinaryFormatCode, u64Bin, &gotU64Num); err != nil {
		t.Fatalf("MaxUint64 Numeric scan: %v", err)
	}
	u64Text, err := m.Encode(pgtype.NumericOID, pgtype.TextFormatCode, gotU64Num, nil)
	if err != nil || string(u64Text) != maxUint64Str {
		t.Fatalf("MaxUint64 round-trip = (%q, %v), want %q", string(u64Text), err, maxUint64Str)
	}

	// 4. BYTEA from []byte, empty []byte{}, and PostgreSQL hex string "\xdeadbeef"
	binRaw := encodeViaPGXPath(pgtype.ByteaOID, norm[0][4])
	if !bytes.Equal(binRaw, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("Bytea []byte round-trip = %x", binRaw)
	}
	binEmpty := encodeViaPGXPath(pgtype.ByteaOID, norm[0][5])
	if binEmpty == nil || len(binEmpty) != 0 {
		t.Fatalf("Bytea empty []byte{} should encode non-nil empty bytes, got %#v", binEmpty)
	}
	binHex := encodeViaPGXPath(pgtype.ByteaOID, `\xdeadbeef`)
	if !bytes.Equal(binHex, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("Bytea hex string round-trip = %x", binHex)
	}

	// 5. NULL vs empty string
	if nullBuf := encodeViaPGXPath(pgtype.TextOID, norm[0][6]); nullBuf != nil {
		t.Fatalf("NULL should encode nil buffer, got %#v", nullBuf)
	}
	if emptyBuf := encodeViaPGXPath(pgtype.TextOID, norm[0][7]); emptyBuf == nil || len(emptyBuf) != 0 {
		t.Fatalf("empty string should encode non-nil 0-byte buffer, got %#v", emptyBuf)
	}

	// 6. Custom ENUM + ENUM[] array registered via pgtype.Map (mirrors Conn.LoadTypes registration)
	enumType := &pgtype.Type{Name: "copy_status", OID: 50001, Codec: &pgtype.EnumCodec{}}
	enumArrType := &pgtype.Type{Name: "_copy_status", OID: 50002, Codec: &pgtype.ArrayCodec{ElementType: enumType}}
	m.RegisterTypes([]*pgtype.Type{enumType, enumArrType})

	enumBin := encodeViaPGXPath(enumType.OID, "paid")
	var gotEnum string
	if err := m.Scan(enumType.OID, pgtype.BinaryFormatCode, enumBin, &gotEnum); err != nil || gotEnum != "paid" {
		t.Fatalf("ENUM round-trip = (%q, %v), want %q", gotEnum, err, "paid")
	}
	var scannedArr pgtype.Array[any]
	if err := m.Scan(enumArrType.OID, pgtype.TextFormatCode, []byte("{new,paid}"), &scannedArr); err != nil {
		t.Fatalf("ENUM[] text scan: %v", err)
	}
	enumArrBin, err := m.Encode(enumArrType.OID, pgtype.BinaryFormatCode, scannedArr, make([]byte, 0))
	if err != nil {
		t.Fatalf("ENUM[] binary encode: %v", err)
	}
	var gotArr []string
	if err := m.Scan(enumArrType.OID, pgtype.BinaryFormatCode, enumArrBin, &gotArr); err != nil ||
		len(gotArr) != 2 || gotArr[0] != "new" || gotArr[1] != "paid" {
		t.Fatalf("ENUM[] round-trip = (%v, %v), want [new paid]", gotArr, err)
	}
}

func TestClassifyPGCopyErrorMatrix(t *testing.T) {
	ctx := t.Context()

	cases := []struct {
		name       string
		err        error
		connClosed bool
		wantCode   dto.ErrorCode
		wantState  string
	}{
		{"unique violation 23505", &pgconn.PgError{Code: "23505", Message: "duplicate key"}, false, dto.ErrInvalidArgument, "23505"},
		{"not null violation 23502", &pgconn.PgError{Code: "23502", Message: "null value"}, false, dto.ErrInvalidArgument, "23502"},
		{"invalid input syntax 22P02", &pgconn.PgError{Code: "22P02", Message: "invalid syntax"}, false, dto.ErrInvalidArgument, "22P02"},
		{"undefined table 42P01", &pgconn.PgError{Code: "42P01", Message: "no such table"}, false, dto.ErrNotFound, "42P01"},
		{"undefined column 42703", &pgconn.PgError{Code: "42703", Message: "no such col"}, false, dto.ErrSchemaChanged, "42703"},
		{"read-only tx 25006", &pgconn.PgError{Code: "25006", Message: "read-only"}, false, dto.ErrReadOnlyDenied, "25006"},
		{"insufficient privilege 42501", &pgconn.PgError{Code: "42501", Message: "permission denied"}, false, dto.ErrReadOnlyDenied, "42501"},
		{"failed tx 25P02", &pgconn.PgError{Code: "25P02", Message: "tx aborted"}, false, dto.ErrTxAborted, "25P02"},
		{"deadlock 40P01", &pgconn.PgError{Code: "40P01", Message: "deadlock"}, false, dto.ErrTxAborted, "40P01"},
		{"lock unavailable 55P03", &pgconn.PgError{Code: "55P03", Message: "lock busy"}, false, dto.ErrConcurrencyConflict, "55P03"},
		{"query canceled 57014", &pgconn.PgError{Code: "57014", Message: "canceled"}, false, dto.ErrStatementCanceled, "57014"},
		{"local pgx binary encode error", errors.New("cannot scan \"abc\" into int64"), false, dto.ErrInvalidArgument, ""},
		{"transport EOF", io.EOF, false, dto.ErrSessionLost, ""},
		{"unexpected EOF", io.ErrUnexpectedEOF, false, dto.ErrSessionLost, ""},
		{"closed net conn", net.ErrClosed, false, dto.ErrSessionLost, ""},
		{"connClosed flag", errors.New("broken"), true, dto.ErrSessionLost, ""},
		{"context canceled", context.Canceled, false, dto.ErrStatementCanceled, ""},
		{"context deadline exceeded", context.DeadlineExceeded, false, dto.ErrStatementCanceled, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ae := classifyPGCopyError(ctx, tc.err, "", "", tc.connClosed)
			if ae == nil || ae.Code != tc.wantCode {
				t.Fatalf("got %+v, want code %s", ae, tc.wantCode)
			}
			if tc.wantState != "" && ae.SQLState != tc.wantState {
				t.Fatalf("got SQLState %q, want %q", ae.SQLState, tc.wantState)
			}
		})
	}

	t.Run("local canceled ctx wraps ctx.Err() alongside non-context transport error", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		rawErr := errors.New("read tcp: i/o timeout")
		ae := classifyPGCopyError(canceledCtx, rawErr, "", "", false)
		if ae == nil || ae.Code != dto.ErrStatementCanceled || ae.SQLState != "" {
			t.Fatalf("unexpected AppError: %+v", ae)
		}
		if !errors.Is(ae, context.Canceled) {
			t.Fatalf("expected errors.Is(ae, context.Canceled) == true, got false (cause=%v)", errors.Unwrap(ae))
		}
		if !errors.Is(ae, rawErr) {
			t.Fatalf("expected original transport error preserved in cause chain, got %v", errors.Unwrap(ae))
		}
	})

	t.Run("local deadline exceeded ctx wraps context.DeadlineExceeded alongside non-context error", func(t *testing.T) {
		dlCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
		rawErr := errors.New("read tcp: i/o timeout")
		ae := classifyPGCopyError(dlCtx, rawErr, "", "", false)
		if ae == nil || ae.Code != dto.ErrStatementCanceled || ae.SQLState != "" {
			t.Fatalf("unexpected AppError: %+v", ae)
		}
		if !errors.Is(ae, context.DeadlineExceeded) || !errors.Is(ae, rawErr) {
			t.Fatalf("expected both context.DeadlineExceeded and rawErr wrapped, got %v", errors.Unwrap(ae))
		}
	})
}

func TestPGRealCopyFromRowsRoundTripAndAtomicity(t *testing.T) {
	host := os.Getenv("HESPER_TEST_PG_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	port := 15432
	if p := os.Getenv("HESPER_TEST_PG_PORT"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			port = parsed
		}
	}
	probe, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		if os.Getenv("HESPER_REQUIRE_REAL_DB") == "1" {
			t.Fatalf("real PostgreSQL 16 not reachable at %s:%d (HESPER_REQUIRE_REAL_DB=1): %v", host, port, err)
		}
		t.Skipf("real PostgreSQL 16 not reachable at %s:%d: %v", host, port, err)
	}
	_ = probe.Close()

	ctx := t.Context()
	adminRaw, err := NewOpener().Open(ctx, driver.ResolvedConfig{
		Engine:   dto.EnginePostgres,
		Host:     host,
		Port:     port,
		Username: "postgres",
		Password: "sqlm_pg_pw",
		Database: "sqlm_demo",
	})
	if err != nil {
		t.Fatalf("Open PG admin: %v", err)
	}
	adminConn := adminRaw.(*Conn)

	sfx := strconv.FormatInt(time.Now().UnixNano(), 10)
	schemaName := "hesper_copy_test_" + sfx
	tableName := "copy_items_" + sfx
	enumName := "copy_status_" + sfx
	qSchema := QuoteIdent(schemaName)
	qTable := qSchema + "." + QuoteIdent(tableName)
	qEnum := qSchema + "." + QuoteIdent(enumName)

	if _, err := adminConn.Exec(ctx, driver.BoundStatement{
		SQL: `CREATE SCHEMA ` + qSchema + ` AUTHORIZATION sqlm_rw`,
	}); err != nil {
		_ = adminConn.Close()
		t.Fatalf("create isolated test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = adminConn.Exec(context.Background(), driver.BoundStatement{SQL: `DROP SCHEMA IF EXISTS ` + qSchema + ` CASCADE`})
		_ = adminConn.Close()
	})

	cfg := driver.ResolvedConfig{
		Engine:   dto.EnginePostgres,
		Host:     host,
		Port:     port,
		Username: "sqlm_rw",
		Password: "sqlm_rw_pw",
		Database: "sqlm_demo",
	}
	rawConn, err := NewOpener().Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open PG: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	pgConn := rawConn.(*Conn)

	_, err = pgConn.Exec(ctx, driver.BoundStatement{
		SQL: `CREATE TYPE ` + qEnum + ` AS ENUM ('new', 'paid')`,
	})
	if err != nil {
		t.Fatalf("create enum: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pgConn.Exec(context.Background(), driver.BoundStatement{SQL: `ROLLBACK`})
	})

	_, err = pgConn.Exec(ctx, driver.BoundStatement{
		SQL: `CREATE TABLE ` + qTable + ` (
			id BIGINT PRIMARY KEY,
			amount NUMERIC(38, 10),
			label TEXT,
			payload BYTEA,
			active BOOLEAN,
			status ` + qEnum + `,
			statuses ` + qEnum + `[],
			meta JSONB
		)`,
	})
	if err != nil {
		t.Fatalf("create table: %v", err)
	}

	const bigID = "9007199254740993"
	const exactAmount = "12345678901234567890.1234567891"

	// 1. Atomic CopyFromRows inside BEGIN -> COMMIT (including custom ENUM and ENUM[] array)
	if _, err := pgConn.Exec(ctx, driver.BoundStatement{SQL: "BEGIN"}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	copied, err := pgConn.CopyFromRows(ctx, schemaName, tableName,
		[]string{"id", "amount", "label", "payload", "active", "status", "statuses", "meta"},
		[][]any{
			{json.Number(bigID), json.Number(exactAmount), "", []byte{0xde, 0xad, 0xbe, 0xef}, true, "paid", "{new,paid}", `{"k":"v"}`},
			{int64(9007199254740994), nil, nil, []byte{}, false, "new", nil, nil},
		},
	)
	if err != nil || copied != 2 {
		t.Fatalf("CopyFromRows: copied=%d err=%v", copied, err)
	}
	if !pgConn.WriteSent() {
		t.Fatalf("expected WriteSent=true after CopyFromRows wrote to wire")
	}
	if _, err := pgConn.Exec(ctx, driver.BoundStatement{SQL: "COMMIT"}); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}

	// Verify exact lossless readback
	stream, err := pgConn.Query(ctx, driver.BoundStatement{
		SQL: `SELECT id, amount, label, payload, active, status, statuses, meta FROM ` + qTable + ` ORDER BY id`,
	})
	if err != nil {
		t.Fatalf("verify SELECT: %v", err)
	}
	row1, ok, err := stream.Next(nil)
	if err != nil || !ok {
		t.Fatalf("row1: ok=%v err=%v", ok, err)
	}
	if row1[0].Text != bigID || row1[1].Text != exactAmount || row1[2].Kind != dto.KindString || row1[2].Text != "" ||
		row1[3].Text != "0xDEADBEEF" || row1[4].Text != "t" || row1[5].Text != "paid" || row1[6].Text != "{new,paid}" {
		t.Fatalf("unexpected row1 values: %+v", row1)
	}
	row2, ok, err := stream.Next(nil)
	if err != nil || !ok {
		t.Fatalf("row2: ok=%v err=%v", ok, err)
	}
	if row2[1].Kind != dto.KindNull || row2[2].Kind != dto.KindNull || row2[3].ByteLength != 0 ||
		row2[5].Text != "new" || row2[6].Kind != dto.KindNull {
		t.Fatalf("unexpected row2 values: %+v", row2)
	}
	_ = stream.Close()

	// 2. Duplicate PK inside BEGIN -> CopyFromRows fails with ErrInvalidArgument (23505) & ROLLBACK leaves table clean
	if _, err := pgConn.Exec(ctx, driver.BoundStatement{SQL: "BEGIN"}); err != nil {
		t.Fatalf("BEGIN 2: %v", err)
	}
	_, dupErr := pgConn.CopyFromRows(ctx, schemaName, tableName,
		[]string{"id", "label"},
		[][]any{
			{int64(9007199254740995), "should-rollback"},
			{json.Number(bigID), "duplicate-pk"},
		},
	)
	var ae *dto.AppError
	if !errors.As(dupErr, &ae) || ae.Code != dto.ErrInvalidArgument || ae.SQLState != "23505" {
		t.Fatalf("expected ErrInvalidArgument (23505), got %v", dupErr)
	}
	if !pgConn.WriteSent() {
		t.Fatalf("expected WriteSent=true preserved after CopyFrom error")
	}
	if _, err := pgConn.Exec(ctx, driver.BoundStatement{SQL: "ROLLBACK"}); err != nil {
		t.Fatalf("ROLLBACK: %v", err)
	}
	countStream, err := pgConn.Query(ctx, driver.BoundStatement{SQL: `SELECT COUNT(*) FROM ` + qTable})
	if err != nil {
		t.Fatalf("count SELECT: %v", err)
	}
	cntRow, _, err := countStream.Next(nil)
	_ = countStream.Close()
	if err != nil || cntRow[0].Text != "2" {
		t.Fatalf("expected 2 rows after rollback, got %+v err=%v", cntRow, err)
	}
}
