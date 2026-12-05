package transfer

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	oranet "github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
)

// --- Extended mock driver.Conn supporting BulkCopyImporter, OracleDataImporter,
//     TableWriteInspector, ExportSnapshotStarter, and TableExportRowStreamer ---

type mockDataConn struct {
	*mockTransferConn

	writeSchema      *driver.WriteSchema
	writeSchemaErr   error
	exportSnapCalls  atomic.Int32
	exportSnapClosed atomic.Int32
	streamFn         func(db, schema, table string, columns []string) (driver.RowStream, error)

	// PostgreSQL BulkCopyImporter hook:
	enableBulkCopy bool
	copyCalls      int
	copiedCols     []string
	copiedRows     [][]any
	copyFn         func(schema, table string, columns []string, rows [][]any) (int64, bool, error)

	// Oracle OracleDataImporter hook:
	enableOracleImport bool
	oraTarget          driver.OracleDataImportTarget
	oraInsertedRows    [][]any
	oraInsertRowFn     func(rowIdx int, vals []any) (bool, error)
	oraInsertRowsFn    func(rows [][]any) (int64, int, bool, error)
	oraCommitResult    *driver.CommitResult
	oraCommitted       bool
	oraRolledBack      bool

	execWithArgsFn   func(stmt driver.BoundStatement) (driver.ExecFact, bool, error)
	execArgsLog      []driver.BoundStatement
	queryFn          func(stmt driver.BoundStatement) (driver.RowStream, error)
	onInspectSchema  func()
}

func newMockDataConn(dialect dto.EngineType) *mockDataConn {
	return &mockDataConn{
		mockTransferConn: newMockTransferConn(dialect),
	}
}

func (c *mockDataConn) Query(ctx context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.mu.Lock()
	fn := c.queryFn
	c.mu.Unlock()
	if fn != nil {
		c.mu.Lock()
		c.executed = append(c.executed, stmt.SQL)
		c.mu.Unlock()
		return fn(stmt)
	}
	if strings.HasPrefix(stmt.SQL, "SELECT 1 FROM ") && strings.HasSuffix(stmt.SQL, " WHERE 1 = 0") {
		c.mu.Lock()
		c.executed = append(c.executed, stmt.SQL)
		c.mu.Unlock()
		return &mockTransferRowStream{}, nil
	}
	return c.mockTransferConn.Query(ctx, stmt)
}

func (c *mockDataConn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.mu.Lock()
	c.execArgsLog = append(c.execArgsLog, stmt)
	fn := c.execWithArgsFn
	c.mu.Unlock()
	if fn != nil {
		c.mu.Lock()
		c.executed = append(c.executed, stmt.SQL)
		c.mu.Unlock()
		fact, ws, err := fn(stmt)
		c.mu.Lock()
		c.writeSent = ws
		c.mu.Unlock()
		return fact, err
	}
	return c.mockTransferConn.Exec(ctx, stmt)
}

func (c *mockDataConn) InspectWriteSchema(_ context.Context, target driver.WriteTarget, _ bool) (driver.WriteSchema, error) {
	c.mu.Lock()
	hook := c.onInspectSchema
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	if c.writeSchemaErr != nil {
		return driver.WriteSchema{}, c.writeSchemaErr
	}
	if c.writeSchema != nil {
		return *c.writeSchema, nil
	}
	spec, ok := c.specs[target.Table]
	if !ok {
		return driver.WriteSchema{}, dto.NewAppError(dto.ErrNotFound, "table not found: "+target.Table, target.Table)
	}
	cols := make([]driver.WriteColumn, len(spec.Columns))
	for i, sc := range spec.Columns {
		genKind := ""
		if sc.IsGenerated {
			genKind = "stored"
		}
		dt := sc.DatabaseType
		if dt == "" {
			dt = string(sc.Kind)
		}
		cols[i] = driver.WriteColumn{
			Detail: dto.ColumnDetail{
				Name:          sc.Name,
				DataType:      dt,
				ColumnType:    dt,
				Nullable:      true,
				GeneratedKind: genKind,
				IdentityKind:  sc.IdentityKind,
				Insertable:    !sc.IsGenerated && sc.IdentityKind != "always",
				OrdinalPos:    i + 1,
			},
			NativeType:     dt,
			SQLiteAffinity: inferSQLiteAffinityFromType(dt),
		}
	}
	return driver.WriteSchema{
		Dialect:  c.dialect,
		Database: target.Database,
		Schema:   target.Schema,
		Table:    target.Table,
		Columns:  cols,
		Editability: dto.TableEditability{
			CanWrite:           true,
			BatchTransactional: true,
		},
	}, nil
}

func (c *mockDataConn) StreamTableForExport(_ context.Context, db, schema, table string, columns []string) (driver.RowStream, error) {
	if c.streamFn != nil {
		return c.streamFn(db, schema, table, columns)
	}
	c.mu.Lock()
	st, ok := c.streams[table]
	c.mu.Unlock()
	if !ok {
		return nil, dto.NewAppError(dto.ErrNotFound, "stream not found: "+table, table)
	}
	return st, nil
}

// pgBulkMockConn wraps mockDataConn and implements driver.BulkCopyImporter.
type pgBulkMockConn struct {
	*mockDataConn
}

func (c *pgBulkMockConn) CopyFromRows(_ context.Context, schema, table string, columns []string, rows [][]any) (int64, error) {
	c.mu.Lock()
	c.copyCalls++
	c.copiedCols = append([]string(nil), columns...)
	fn := c.copyFn
	c.mu.Unlock()

	if fn != nil {
		n, ws, err := fn(schema, table, columns, rows)
		c.mu.Lock()
		c.writeSent = ws
		c.mu.Unlock()
		return n, err
	}
	c.mu.Lock()
	c.writeSent = true
	for _, r := range rows {
		cp := make([]any, len(r))
		copy(cp, r)
		c.copiedRows = append(c.copiedRows, cp)
	}
	c.mu.Unlock()
	return int64(len(rows)), nil
}

// oracleDataMockConn implements driver.ExportSnapshotStarter and driver.OracleDataImporter without exposing Conn.Exec writes.
type oracleDataMockConn struct {
	*mockDataConn
	execCalled atomic.Int32
}

func (c *oracleDataMockConn) BeginExportSnapshot(_ context.Context) (func(), error) {
	c.exportSnapCalls.Add(1)
	return func() {
		c.exportSnapClosed.Add(1)
	}, nil
}

func (c *oracleDataMockConn) Exec(_ context.Context, _ driver.BoundStatement) (driver.ExecFact, error) {
	c.execCalled.Add(1)
	return driver.ExecFact{}, dto.NewAppError(dto.ErrUnsupported, "Oracle Conn.Exec is fail-closed", "")
}

func (c *oracleDataMockConn) BeginDataImport(_ context.Context, target driver.OracleDataImportTarget, clientReadOnly bool) (driver.OracleDataImportTx, error) {
	if clientReadOnly {
		return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "Oracle RO denied", "")
	}
	c.mu.Lock()
	c.oraTarget = target
	c.mu.Unlock()
	return &mockOracleDataTx{conn: c}, nil
}

type mockOracleDataTx struct {
	conn *oracleDataMockConn
	rows int
}

func (t *mockOracleDataTx) InsertRow(_ context.Context, values []any) error {
	t.conn.mu.Lock()
	idx := t.rows
	t.rows++
	fn := t.conn.oraInsertRowFn
	t.conn.mu.Unlock()
	if fn != nil {
		ws, err := fn(idx, values)
		t.conn.mu.Lock()
		t.conn.writeSent = ws
		t.conn.mu.Unlock()
		if err != nil {
			return err
		}
	}
	cp := make([]any, len(values))
	copy(cp, values)
	t.conn.mu.Lock()
	t.conn.writeSent = true
	t.conn.oraInsertedRows = append(t.conn.oraInsertedRows, cp)
	t.conn.mu.Unlock()
	return nil
}

func (t *mockOracleDataTx) InsertRows(_ context.Context, rows [][]any) (int64, int, error) {
	t.conn.mu.Lock()
	fn := t.conn.oraInsertRowsFn
	t.conn.mu.Unlock()
	if fn != nil {
		n, failedIdx, ws, err := fn(rows)
		t.conn.mu.Lock()
		t.conn.writeSent = ws
		t.conn.mu.Unlock()
		return n, failedIdx, err
	}
	t.conn.mu.Lock()
	t.conn.writeSent = true
	for _, r := range rows {
		cp := make([]any, len(r))
		copy(cp, r)
		t.conn.oraInsertedRows = append(t.conn.oraInsertedRows, cp)
	}
	t.conn.mu.Unlock()
	return int64(len(rows)), -1, nil
}

func (t *mockOracleDataTx) Commit(_ context.Context) driver.CommitResult {
	t.conn.mu.Lock()
	override := t.conn.oraCommitResult
	if override == nil {
		t.conn.oraCommitted = true
	}
	t.conn.mu.Unlock()
	if override != nil {
		return *override
	}
	return driver.CommitResult{Outcome: driver.CommitOutcomeCommitted}
}

func (t *mockOracleDataTx) Rollback(_ context.Context) error {
	t.conn.mu.Lock()
	t.conn.oraRolledBack = true
	t.conn.mu.Unlock()
	return nil
}

// --- Tests ---

func TestExportTableData_LosslessCSVJSONArrayNDJSONAndSubset(t *testing.T) {
	dir := t.TempDir()

	bigIntStr := "9007199254740993"
	dec38Str := "1234567890123456789012345678.1234567890"
	blobBytes := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0xFF}
	longText := strings.Repeat("UTF8中文,引号\"换行\n", 100)

	makeConn := func(dialect dto.EngineType) *mockDataConn {
		c := newMockDataConn(dialect)
		c.specs["orders"] = &driver.ExportTableSpec{
			Database:        "app",
			Schema:          "public",
			Table:           "orders",
			StorageEngine:   "InnoDB",
			IsTransactional: true,
			Columns: []driver.ExportColumnSpec{
				{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt},
				{Name: "amount", DatabaseType: "DECIMAL(38,10)", Kind: dto.KindDecimal},
				{Name: "active", DatabaseType: "BOOLEAN", Kind: dto.KindBool},
				{Name: "note", DatabaseType: "TEXT", Kind: dto.KindString},
				{Name: "payload", DatabaseType: "BLOB", Kind: dto.KindBinary},
				{Name: "meta", DatabaseType: "JSON", Kind: dto.KindJSON},
			},
		}
		c.streams["orders"] = &mockTransferRowStream{
			cols: []dto.ColumnMeta{
				{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt},
				{Name: "amount", DatabaseType: "DECIMAL(38,10)", Kind: dto.KindDecimal},
				{Name: "active", DatabaseType: "BOOLEAN", Kind: dto.KindBool},
				{Name: "note", DatabaseType: "TEXT", Kind: dto.KindString},
				{Name: "payload", DatabaseType: "BLOB", Kind: dto.KindBinary},
				{Name: "meta", DatabaseType: "JSON", Kind: dto.KindJSON},
			},
			rows: [][]dto.CellValue{
				{
					{Kind: dto.KindBigInt, Text: bigIntStr},
					{Kind: dto.KindDecimal, Text: dec38Str},
					{Kind: dto.KindBool, Text: "true"},
					{Kind: dto.KindString, Text: "truncated-preview", Truncated: true},
					{Kind: dto.KindBinary, Text: "0xdead", Truncated: true, ByteLength: int64(len(blobBytes))},
					{Kind: dto.KindJSON, Text: `{"k": 1, "tags": ["a", "b"]}`},
				},
				{
					{Kind: dto.KindBigInt, Text: "42"},
					{Kind: dto.KindNull},
					{Kind: dto.KindBool, Text: "0"},
					{Kind: dto.KindString, Text: `a;b,"c"` + "\nline2"},
					{Kind: dto.KindNull},
					{Kind: dto.KindNull},
				},
			},
			blobs: map[int]map[int][]byte{
				0: {
					3: []byte(longText),
					4: blobBytes,
				},
			},
		}
		return c
	}

	// 1. CSV with semicolon delimiter, UTF-8 BOM, CRLF, header, and custom NullToken "\N".
	csvPath := filepath.Join(dir, "orders.csv")
	cCSV := makeConn(dto.EngineMySQL)
	var progressEvents []dto.TransferProgressEvent
	resCSV, err := ExportTableData(context.Background(), cCSV, ExportDataOptions{
		TaskID:        "exp-csv",
		Dialect:       dto.EngineMySQL,
		Database:      "app",
		Table:         "orders",
		FilePath:      csvPath,
		Format:        dto.DataFormatCSV,
		Delimiter:     ";",
		IncludeHeader: true,
		IncludeBOM:    true,
		NullToken:     `\N`,
		LineEnding:    "crlf",
		OnProgress: func(evt dto.TransferProgressEvent) {
			progressEvents = append(progressEvents, evt)
		},
	})
	if err != nil {
		t.Fatalf("ExportTableData CSV: %v", err)
	}
	if resCSV.Status != dto.TransferStatusSucceeded || resCSV.RowsExported != 2 || resCSV.Format != dto.DataFormatCSV || resCSV.BytesWritten <= 0 {
		t.Fatalf("unexpected CSV result: %+v", resCSV)
	}
	if len(progressEvents) == 0 || progressEvents[len(progressEvents)-1].Kind != dto.TransferKindExportData {
		t.Fatalf("expected export_data progress events, got %+v", progressEvents)
	}

	rawCSV, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(rawCSV, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("expected UTF-8 BOM prefix on exported CSV")
	}
	if !bytes.Contains(rawCSV, []byte("\r\n")) {
		t.Fatalf("expected CRLF line endings in exported CSV")
	}
	rCSV := csv.NewReader(bytes.NewReader(rawCSV[3:]))
	rCSV.Comma = ';'
	records, err := rCSV.ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("expected header + 2 rows, got %d", len(records))
	}
	if !slices.Equal(records[0], []string{"id", "amount", "active", "note", "payload", "meta"}) {
		t.Fatalf("unexpected CSV header: %v", records[0])
	}
	if records[1][0] != bigIntStr || records[1][1] != dec38Str || records[1][2] != "true" ||
		records[1][3] != longText || records[1][4] != "0x"+hex.EncodeToString(blobBytes) {
		t.Fatalf("CSV row 1 precision/LOB mismatch: %q", records[1])
	}
	if records[2][0] != "42" || records[2][1] != `\N` || records[2][2] != "false" ||
		records[2][3] != "a;b,\"c\"\nline2" || records[2][4] != `\N` || records[2][5] != `\N` {
		t.Fatalf("CSV row 2 null/escape mismatch: %q", records[2])
	}

	// Verify MySQL single-connection consistent read snapshot commands.
	if len(cCSV.executed) < 3 ||
		cCSV.executed[0] != "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ" ||
		cCSV.executed[1] != "START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY" ||
		cCSV.executed[len(cCSV.executed)-1] != "ROLLBACK" {
		t.Fatalf("unexpected MySQL snapshot commands: %v", cCSV.executed)
	}

	// 2. JSON Array (pretty) preserves >2^53 bigint and 38-digit decimal losslessly (no float64 rounding!).
	jsonPath := filepath.Join(dir, "orders.json")
	cJSON := makeConn(dto.EnginePostgres)
	resJSON, err := ExportTableData(context.Background(), cJSON, ExportDataOptions{
		TaskID:     "exp-json",
		Dialect:    dto.EnginePostgres,
		Database:   "app",
		Schema:     "public",
		Table:      "orders",
		FilePath:   jsonPath,
		Format:     dto.DataFormatJSONArray,
		PrettyJSON: true,
	})
	if err != nil {
		t.Fatalf("ExportTableData JSON Array: %v", err)
	}
	if resJSON.Status != dto.TransferStatusSucceeded || resJSON.RowsExported != 2 {
		t.Fatalf("unexpected JSON Array result: %+v", resJSON)
	}
	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"`+bigIntStr+`"`) {
		t.Fatalf("expected lossless JSON string for >2^53 bigint, got:\n%s", string(rawJSON))
	}
	if !strings.Contains(string(rawJSON), `"`+dec38Str+`"`) {
		t.Fatalf("expected lossless JSON string for 38-digit decimal, got:\n%s", string(rawJSON))
	}
	// Verify valid JSON array structure and exact safe int (42) as JSON number.
	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.UseNumber()
	var parsedArr []map[string]any
	if err := dec.Decode(&parsedArr); err != nil {
		t.Fatalf("decode exported JSON Array: %v", err)
	}
	if len(parsedArr) != 2 {
		t.Fatalf("expected 2 JSON objects, got %d", len(parsedArr))
	}
	if parsedArr[0]["id"] != bigIntStr || parsedArr[0]["amount"] != dec38Str || parsedArr[0]["active"] != true {
		t.Fatalf("JSON Array row 0 mismatch: %#v", parsedArr[0])
	}
	if num, ok := parsedArr[1]["id"].(json.Number); !ok || num.String() != "42" {
		t.Fatalf("expected safe int 42 as JSON number, got %T %v", parsedArr[1]["id"], parsedArr[1]["id"])
	}
	if parsedArr[1]["amount"] != nil || parsedArr[1]["payload"] != nil {
		t.Fatalf("expected null values in JSON Array row 1: %#v", parsedArr[1])
	}

	// 3. NDJSON: strictly 1 compact JSON object per line even when PrettyJSON=true.
	ndjsonPath := filepath.Join(dir, "orders.ndjson")
	cND := makeConn(dto.EngineSQLite)
	resND, err := ExportTableData(context.Background(), cND, ExportDataOptions{
		TaskID:     "exp-ndjson",
		Dialect:    dto.EngineSQLite,
		Database:   "main",
		Table:      "orders",
		FilePath:   ndjsonPath,
		Format:     dto.DataFormatNDJSON,
		PrettyJSON: true, // Must still emit 1 object per line
	})
	if err != nil {
		t.Fatalf("ExportTableData NDJSON: %v", err)
	}
	if resND.Status != dto.TransferStatusSucceeded || resND.RowsExported != 2 {
		t.Fatalf("unexpected NDJSON result: %+v", resND)
	}
	rawND, err := os.ReadFile(ndjsonPath)
	if err != nil {
		t.Fatal(err)
	}
	ndLines := strings.Split(strings.TrimSpace(string(rawND)), "\n")
	if len(ndLines) != 2 {
		t.Fatalf("expected strictly 2 NDJSON lines, got %d:\n%s", len(ndLines), string(rawND))
	}
	for i, line := range ndLines {
		if !json.Valid([]byte(line)) {
			t.Fatalf("NDJSON line %d invalid JSON: %s", i+1, line)
		}
	}

	// 4. Explicit column subset validation: rejects unknown column BEFORE creating temp file.
	badColPath := filepath.Join(dir, "bad_col.csv")
	cBad := makeConn(dto.EngineMySQL)
	_, err = ExportTableData(context.Background(), cBad, ExportDataOptions{
		Dialect:  dto.EngineMySQL,
		Database: "app",
		Table:    "orders",
		FilePath: badColPath,
		Format:   dto.DataFormatCSV,
		Columns:  []string{"id", "non_existent_col"},
	})
	var appErr *dto.AppError
	if !errors.As(err, &appErr) || appErr.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument for unknown column subset, got %v", err)
	}
	if _, statErr := os.Stat(badColPath); !os.IsNotExist(statErr) {
		t.Fatalf("output file must NOT exist on invalid column subset")
	}
}

func TestExportTableData_FailClosedTruncatedNoStreamRefAndAtomicPreserveExisting(t *testing.T) {
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "existing.csv")
	origContent := []byte("ORIGINAL_UNTOUCHED_DATA\n")
	if err := os.WriteFile(targetPath, origContent, 0o600); err != nil {
		t.Fatal(err)
	}

	c := newMockDataConn(dto.EngineMySQL)
	c.specs["t"] = &driver.ExportTableSpec{
		Database:        "app",
		Table:           "t",
		IsTransactional: true,
		Columns:         []driver.ExportColumnSpec{{Name: "bin", Kind: dto.KindBinary}},
	}
	c.streams["t"] = &mockTransferRowStream{
		cols: []dto.ColumnMeta{{Name: "bin", Kind: dto.KindBinary}},
		rows: [][]dto.CellValue{
			{{Kind: dto.KindBinary, Text: "0xdead", Truncated: true, StreamRef: ""}}, // Missing StreamRef -> MUST fail closed!
		},
	}

	_, err := ExportTableData(context.Background(), c, ExportDataOptions{
		Dialect:  dto.EngineMySQL,
		Database: "app",
		Table:    "t",
		FilePath: targetPath,
		Format:   dto.DataFormatCSV,
	})
	if err == nil {
		t.Fatal("expected fail-closed error on Truncated && StreamRef == \"\"")
	}
	after, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, origContent) {
		t.Fatalf("existing target file was modified on export failure: %q", string(after))
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hesper-export-") {
			t.Fatalf("temporary export file leaked after failure: %s", e.Name())
		}
	}
}

func TestExportTableData_OracleORA01466BoundedRetry(t *testing.T) {
	prevDelay := oracleDataExportRetryDelay
	oracleDataExportRetryDelay = time.Millisecond
	t.Cleanup(func() { oracleDataExportRetryDelay = prevDelay })

	dir := t.TempDir()
	outPath := filepath.Join(dir, "ora.csv")

	c := &oracleDataMockConn{mockDataConn: newMockDataConn(dto.EngineOracle)}
	c.specs["EMP"] = &driver.ExportTableSpec{
		Database:        "FREEPDB1",
		Schema:          "APP",
		Table:           "EMP",
		IsTransactional: true,
		Columns:         []driver.ExportColumnSpec{{Name: "ID", DatabaseType: "NUMBER", Kind: dto.KindInt}},
	}
	var attempts atomic.Int32
	c.streamFn = func(db, schema, table string, columns []string) (driver.RowStream, error) {
		if attempts.Add(1) <= 2 {
			return nil, &oranet.OracleError{ErrCode: 1466, ErrMsg: "ORA-01466: unable to read data - table definition has changed"}
		}
		return &mockTransferRowStream{
			cols: []dto.ColumnMeta{{Name: "ID", DatabaseType: "NUMBER", Kind: dto.KindInt}},
			rows: [][]dto.CellValue{{{Kind: dto.KindInt, Text: "7"}}},
		}, nil
	}

	res, err := ExportTableData(context.Background(), c, ExportDataOptions{
		Dialect:       dto.EngineOracle,
		Database:      "FREEPDB1",
		Schema:        "APP",
		Table:         "EMP",
		FilePath:      outPath,
		Format:        dto.DataFormatCSV,
		IncludeHeader: true,
	})
	if err != nil {
		t.Fatalf("Oracle ORA-01466 retry should succeed on attempt 3, got err=%v", err)
	}
	if res.Status != dto.TransferStatusSucceeded || res.RowsExported != 1 {
		t.Fatalf("unexpected Oracle export result: %+v", res)
	}
	if attempts.Load() != 3 || c.exportSnapCalls.Load() != 3 || c.exportSnapClosed.Load() != 3 {
		t.Fatalf("expected 3 snapshot open/close cycles across ORA-01466 retries, attempts=%d open=%d close=%d",
			attempts.Load(), c.exportSnapCalls.Load(), c.exportSnapClosed.Load())
	}
}

func TestReadBoundedDataPreview_BoundsAutoDetectBOMAndMappings(t *testing.T) {
	dir := t.TempDir()

	// 1. Large CSV (> 100 KiB, > 50 rows) with UTF-8 BOM and semicolon delimiter.
	var sb strings.Builder
	sb.Write([]byte{0xEF, 0xBB, 0xBF})
	sb.WriteString("id;name;computed_col\n")
	pad := strings.Repeat("x", 2048)
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&sb, "%d;%s_%d;ignored_%d\n", i, pad, i, i)
	}
	csvPath := filepath.Join(dir, "big.csv")
	if err := os.WriteFile(csvPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	prev, err := ReadBoundedDataPreview(csvPath, "", "", true)
	if err != nil {
		t.Fatalf("ReadBoundedDataPreview CSV: %v", err)
	}
	if prev.DetectedFormat != dto.DataFormatCSV || prev.DetectedDelimiter != ";" {
		t.Fatalf("expected auto-detected csv ';', got %q %q", prev.DetectedFormat, prev.DetectedDelimiter)
	}
	if !prev.PreviewTruncated || len(prev.SampleRows) > DataPreviewMaxRows || len(prev.SampleRows) == 0 {
		t.Fatalf("expected truncated bounded preview (1..20 rows), truncated=%v rows=%d", prev.PreviewTruncated, len(prev.SampleRows))
	}
	if !slices.Equal(prev.DetectedColumns, []string{"id", "name", "computed_col"}) {
		t.Fatalf("unexpected BOM-stripped CSV header columns: %v", prev.DetectedColumns)
	}
	if prev.FileModTimeNs == "" || len(prev.FileHeadSHA256) != 64 {
		t.Fatalf("missing FileModTimeNs or FileHeadSHA256: %+v", prev)
	}

	// Suggested mappings skip generated & GENERATED ALWAYS columns automatically.
	targetCols := []dto.ColumnDetail{
		{Name: "id", DataType: "BIGINT", IdentityKind: "always"},
		{Name: "NAME", DataType: "TEXT"},
		{Name: "computed_col", DataType: "TEXT", GeneratedKind: "stored"},
	}
	suggested := BuildSuggestedDataMappings(prev.DetectedColumns, targetCols, prev.DetectedFormat, true)
	if len(suggested) != 3 {
		t.Fatalf("expected 3 suggested mappings, got %+v", suggested)
	}
	if !suggested[0].Skip || suggested[0].TargetColumn != "" {
		t.Fatalf("GENERATED ALWAYS column 'id' must be auto-skipped, got %+v", suggested[0])
	}
	if suggested[1].Skip || suggested[1].TargetColumn != "NAME" {
		t.Fatalf("case-insensitive match 'name' -> 'NAME' expected, got %+v", suggested[1])
	}
	if !suggested[2].Skip || suggested[2].TargetColumn != "" {
		t.Fatalf("STORED generated column 'computed_col' must be auto-skipped, got %+v", suggested[2])
	}

	// 2. Auto-detect JSON Array and NDJSON with huge numbers (> 2^53).
	jsonArrPath := filepath.Join(dir, "arr.dat")
	if err := os.WriteFile(jsonArrPath, []byte(`[{"id": 9007199254740993, "amt": 1234567890123456789012345678.1234567890}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	prevArr, err := ReadBoundedDataPreview(jsonArrPath, "", "", true)
	if err != nil {
		t.Fatalf("ReadBoundedDataPreview JSON Array: %v", err)
	}
	if prevArr.DetectedFormat != dto.DataFormatJSONArray || len(prevArr.SampleRows) != 1 ||
		prevArr.SampleRows[0][0] != "9007199254740993" || prevArr.SampleRows[0][1] != "1234567890123456789012345678.1234567890" {
		t.Fatalf("JSON Array preview precision/detect failed: %+v", prevArr)
	}

	ndjsonPath := filepath.Join(dir, "lines.dat")
	if err := os.WriteFile(ndjsonPath, []byte("{\"a\":1,\"b\":null}\n{\"a\":2,\"b\":\"hi\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prevND, err := ReadBoundedDataPreview(ndjsonPath, "", "", true)
	if err != nil {
		t.Fatalf("ReadBoundedDataPreview NDJSON: %v", err)
	}
	if prevND.DetectedFormat != dto.DataFormatNDJSON || len(prevND.SampleRows) != 2 || prevND.SampleRows[0][1] != "null" {
		t.Fatalf("NDJSON preview detect failed: %+v", prevND)
	}

	// 3. Oversized (> 80 KiB) FIRST row in JSON Array and NDJSON must still preview gracefully (PreviewTruncated=true, no error).
	hugeBlobStr := strings.Repeat("Z", 80*1024)
	hugeJSONArr := filepath.Join(dir, "huge_row1.json")
	if err := os.WriteFile(hugeJSONArr, []byte(`[{"id":1,"big":"`+hugeBlobStr+`"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	prevHugeArr, err := ReadBoundedDataPreview(hugeJSONArr, "", "", true)
	if err != nil {
		t.Fatalf("ReadBoundedDataPreview huge first JSON Array row must not error: %v", err)
	}
	if !prevHugeArr.PreviewTruncated || !slices.Contains(prevHugeArr.DetectedColumns, "id") || !slices.Contains(prevHugeArr.DetectedColumns, "big") {
		t.Fatalf("expected truncated preview with discovered keys [id, big], got %+v", prevHugeArr)
	}
	hugeNDJSON := filepath.Join(dir, "huge_row1.ndjson")
	if err := os.WriteFile(hugeNDJSON, []byte(`{"id":1,"big":"`+hugeBlobStr+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prevHugeND, err := ReadBoundedDataPreview(hugeNDJSON, "", "", true)
	if err != nil {
		t.Fatalf("ReadBoundedDataPreview huge first NDJSON row must not error: %v", err)
	}
	if !prevHugeND.PreviewTruncated || !slices.Contains(prevHugeND.DetectedColumns, "id") {
		t.Fatalf("expected truncated NDJSON preview with discovered key 'id', got %+v", prevHugeND)
	}
}

func TestImportTableData_ValidationGeneratedIdentityAndPerRowLimit(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "in.csv")
	if err := os.WriteFile(csvPath, []byte("id,gen,name\n1,x,alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeSchemaConn := func() *mockDataConn {
		c := newMockDataConn(dto.EnginePostgres)
		c.writeSchema = &driver.WriteSchema{
			Dialect:  dto.EnginePostgres,
			Database: "app",
			Schema:   "public",
			Table:    "users",
			Columns: []driver.WriteColumn{
				{Detail: dto.ColumnDetail{Name: "id", DataType: "bigint", IdentityKind: "always"}},
				{Detail: dto.ColumnDetail{Name: "gen", DataType: "text", GeneratedKind: "stored"}},
				{Detail: dto.ColumnDetail{Name: "name", DataType: "text"}},
			},
			Editability: dto.TableEditability{CanWrite: false, RowIdentity: dto.RowIdentityNone}, // Keyless base table allowed!
		}
		return c
	}

	// 1. Reject GENERATED ALWAYS identity column upfront.
	_, err := ImportTableData(context.Background(), makeSchemaConn(), ImportDataOptions{
		Dialect:   dto.EnginePostgres,
		Database:  "app",
		Schema:    "public",
		Table:     "users",
		FilePath:  csvPath,
		Format:    dto.DataFormatCSV,
		HasHeader: true,
		Mappings:  []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument || !strings.Contains(ae.Message, "GENERATED ALWAYS") {
		t.Fatalf("expected GENERATED ALWAYS rejection, got %v", err)
	}

	// 2. Reject VIRTUAL/STORED generated column upfront.
	_, err = ImportTableData(context.Background(), makeSchemaConn(), ImportDataOptions{
		Dialect:   dto.EnginePostgres,
		Database:  "app",
		Schema:    "public",
		Table:     "users",
		FilePath:  csvPath,
		Format:    dto.DataFormatCSV,
		HasHeader: true,
		Mappings:  []dto.DataColumnMapping{{SourceColumn: "gen", TargetColumn: "gen"}},
	})
	if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument || !strings.Contains(ae.Message, "生成列") {
		t.Fatalf("expected generated column rejection, got %v", err)
	}

	// 3. Reject missing target column upfront with ErrSchemaChanged.
	_, err = ImportTableData(context.Background(), makeSchemaConn(), ImportDataOptions{
		Dialect:   dto.EnginePostgres,
		Database:  "app",
		Schema:    "public",
		Table:     "users",
		FilePath:  csvPath,
		Format:    dto.DataFormatCSV,
		HasHeader: true,
		Mappings:  []dto.DataColumnMapping{{SourceColumn: "name", TargetColumn: "missing_col"}},
	})
	if !errors.As(err, &ae) || ae.Code != dto.ErrSchemaChanged {
		t.Fatalf("expected ErrSchemaChanged for missing column, got %v", err)
	}

	// 4. Keyless base table succeeds for writable column 'name'.
	cOK := makeSchemaConn()
	resOK, err := ImportTableData(context.Background(), cOK, ImportDataOptions{
		Dialect:   dto.EnginePostgres,
		Database:  "app",
		Schema:    "public",
		Table:     "users",
		FilePath:  csvPath,
		Format:    dto.DataFormatCSV,
		HasHeader: true,
		Mappings:  []dto.DataColumnMapping{{SourceColumn: "name", TargetColumn: "name"}},
	})
	if err != nil || resOK.Status != dto.TransferStatusSucceeded || resOK.RowsImported != 1 {
		t.Fatalf("expected keyless base table import to succeed, res=%+v err=%v", resOK, err)
	}

	// 5. Enforce per-row byte limit on NDJSON / CSV / JSON Array.
	oversizedNDJSON := filepath.Join(dir, "huge.ndjson")
	if err := os.WriteFile(oversizedNDJSON, []byte(`{"name":"`+strings.Repeat("A", 200)+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resHuge, err := ImportTableData(context.Background(), makeSchemaConn(), ImportDataOptions{
		Dialect:     dto.EnginePostgres,
		Database:    "app",
		Schema:      "public",
		Table:       "users",
		FilePath:    oversizedNDJSON,
		Format:      dto.DataFormatNDJSON,
		MaxRowBytes: 64,
		Mappings:    []dto.DataColumnMapping{{SourceColumn: "name", TargetColumn: "name"}},
	})
	if err != nil {
		t.Fatalf("unexpected transport err on oversized row: %v", err)
	}
	if resHuge.Status != dto.TransferStatusFailed || len(resHuge.RowErrors) != 1 || resHuge.RowErrors[0].ErrorCode != dto.ErrStatementTooLarge {
		t.Fatalf("expected ErrStatementTooLarge on oversized row, got %+v", resHuge)
	}
}

func TestImportTableData_PostgresFastCopyVsSavepointContinueAndWriteSentUnknown(t *testing.T) {
	dir := t.TempDir()
	// JSON Array with unquoted >2^53 integer & 38-digit decimal (testing json.NewDecoder UseNumber!).
	jsonPath := filepath.Join(dir, "pg.json")
	payload := `[
  {"id": 9007199254740993, "amt": 1234567890123456789012345678.1234567890, "raw": "0xdeadbeef"},
  {"id": 9007199254740994, "amt": "99.50", "raw": null}
]`
	if err := os.WriteFile(jsonPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	makePGConn := func() *pgBulkMockConn {
		base := newMockDataConn(dto.EnginePostgres)
		base.specs["items"] = &driver.ExportTableSpec{
			Database: "app", Schema: "public", Table: "items",
			Columns: []driver.ExportColumnSpec{
				{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt},
				{Name: "amt", DatabaseType: "numeric(38,10)", Kind: dto.KindDecimal},
				{Name: "raw", DatabaseType: "bytea", Kind: dto.KindBinary},
			},
		}
		return &pgBulkMockConn{mockDataConn: base}
	}

	mappings := []dto.DataColumnMapping{
		{SourceColumn: "id", TargetColumn: "id"},
		{SourceColumn: "amt", TargetColumn: "amt"},
		{SourceColumn: "raw", TargetColumn: "raw"},
	}

	// 1. ContinueOnError == false uses BulkCopyImporter fast path inside BEGIN..COMMIT and sets UsedFastCopy=true!
	pgFast := makePGConn()
	resFast, err := ImportTableData(context.Background(), pgFast, ImportDataOptions{
		Dialect:  dto.EnginePostgres,
		Database: "app",
		Schema:   "public",
		Table:    "items",
		FilePath: jsonPath,
		Format:   dto.DataFormatJSONArray,
		Mappings: mappings,
	})
	if err != nil {
		t.Fatalf("PG fast copy import: %v", err)
	}
	if resFast.Status != dto.TransferStatusSucceeded || !resFast.UsedFastCopy || resFast.RowsImported != 2 {
		t.Fatalf("expected UsedFastCopy=true and 2 rows imported, got %+v", resFast)
	}
	if pgFast.copyCalls != 1 || len(pgFast.copiedRows) != 2 {
		t.Fatalf("expected 1 CopyFromRows call with 2 rows, calls=%d rows=%d", pgFast.copyCalls, len(pgFast.copiedRows))
	}
	if pgFast.copiedRows[0][0] != "9007199254740993" || pgFast.copiedRows[0][1] != "1234567890123456789012345678.1234567890" {
		t.Fatalf("expected exact lossless numeric strings into CopyFromRows, got %#v", pgFast.copiedRows[0])
	}
	if b, ok := pgFast.copiedRows[0][2].([]byte); !ok || hex.EncodeToString(b) != "deadbeef" {
		t.Fatalf("expected decoded []byte for bytea, got %T %v", pgFast.copiedRows[0][2], pgFast.copiedRows[0][2])
	}

	// 2. ContinueOnError == true uses SAVEPOINT-isolated per-row INSERT (UsedFastCopy == false) and records RowErrors!
	pgCont := makePGConn()
	insertAttempts := 0
	pgCont.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
		if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
			insertAttempts++
			if insertAttempts == 1 {
				return driver.ExecFact{}, true, &pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint"}
			}
		}
		return driver.ExecFact{AffectedRows: 1}, true, nil
	}
	resCont, err := ImportTableData(context.Background(), pgCont, ImportDataOptions{
		Dialect:         dto.EnginePostgres,
		Database:        "app",
		Schema:          "public",
		Table:           "items",
		FilePath:        jsonPath,
		Format:          dto.DataFormatJSONArray,
		Mappings:        mappings,
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("PG ContinueOnError import: %v", err)
	}
	if resCont.Status != dto.TransferStatusPartialFailed || resCont.UsedFastCopy || resCont.RowsImported != 1 || resCont.FailedRows != 1 || len(resCont.RowErrors) != 1 {
		t.Fatalf("expected partial_failed with 1 imported + 1 failed (no fast copy), got %+v", resCont)
	}
	if resCont.RowErrors[0].RowNumber != 1 || !strings.Contains(resCont.RowErrors[0].Message, "duplicate key") {
		t.Fatalf("unexpected row error detail: %+v", resCont.RowErrors[0])
	}
	if !slices.Contains(pgCont.executed, "SAVEPOINT hesper_row_ins") || !slices.Contains(pgCont.executed, "ROLLBACK TO SAVEPOINT hesper_row_ins") {
		t.Fatalf("expected SAVEPOINT isolation SQL on PG ContinueOnError, executed=%v", pgCont.executed)
	}

	// 3. WriteSent() == true + EOF drop while CancelRequested ALSO true -> outcome_unknown MUST beat canceled!
	pgUnknown := makePGConn()
	var cancelFlag atomic.Bool
	pgUnknown.copyFn = func(schema, table string, columns []string, rows [][]any) (int64, bool, error) {
		cancelFlag.Store(true) // Cancel fired concurrently AFTER bytes reached the wire!
		return 0, true, io.ErrUnexpectedEOF
	}
	resUnk, err := ImportTableData(context.Background(), pgUnknown, ImportDataOptions{
		Dialect:         dto.EnginePostgres,
		Database:        "app",
		Schema:          "public",
		Table:           "items",
		FilePath:        jsonPath,
		Format:          dto.DataFormatJSONArray,
		Mappings:        mappings,
		CancelRequested: &cancelFlag,
	})
	if err != nil {
		t.Fatalf("PG WriteSent unknown error should return report, not err: %v", err)
	}
	if resUnk.Status != dto.TransferStatusOutcomeUnknown || !resUnk.RequireInspectDDL || len(resUnk.RowErrors) != 1 || resUnk.RowErrors[0].Outcome != dto.StepOutcomeUnknown {
		t.Fatalf("outcome_unknown MUST take priority over canceled when WriteSent==true, got %+v", resUnk)
	}
}

func TestImportTableData_OracleDataImporterAndCommitOutcomeUnknown(t *testing.T) {
	dir := t.TempDir()
	ndjsonPath := filepath.Join(dir, "ora.ndjson")
	content := "{\"ID\":9007199254740993,\"AMT\":\"1234567890123456789012345678.1234567890\",\"RAW_COL\":\"0xabcd\"}\n" +
		"{\"ID\":2,\"AMT\":\"bad_num\",\"RAW_COL\":null}\n" +
		"{\"ID\":3,\"AMT\":\"10.25\",\"RAW_COL\":null}\n"
	if err := os.WriteFile(ndjsonPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	makeOraConn := func() *oracleDataMockConn {
		base := newMockDataConn(dto.EngineOracle)
		base.specs["LEDGER"] = &driver.ExportTableSpec{
			Database: "FREEPDB1", Schema: "APP", Table: "LEDGER",
			Columns: []driver.ExportColumnSpec{
				{Name: "ID", DatabaseType: "NUMBER(20)", Kind: dto.KindBigInt},
				{Name: "AMT", DatabaseType: "NUMBER(38,10)", Kind: dto.KindDecimal},
				{Name: "RAW_COL", DatabaseType: "RAW(16)", Kind: dto.KindBinary},
			},
		}
		return &oracleDataMockConn{mockDataConn: base}
	}

	mappings := []dto.DataColumnMapping{
		{SourceColumn: "ID", TargetColumn: "ID"},
		{SourceColumn: "AMT", TargetColumn: "AMT"},
		{SourceColumn: "RAW_COL", TargetColumn: "RAW_COL"},
	}

	// 1. ContinueOnError=true routes through OracleDataImportTx.InsertRow and NEVER calls Conn.Exec!
	oraCont := makeOraConn()
	oraCont.oraInsertRowFn = func(rowIdx int, vals []any) (bool, error) {
		if rowIdx == 1 {
			return true, &oranet.OracleError{ErrCode: 1722, ErrMsg: "ORA-01722: invalid number"}
		}
		return true, nil
	}
	resCont, err := ImportTableData(context.Background(), oraCont, ImportDataOptions{
		Dialect:         dto.EngineOracle,
		Database:        "FREEPDB1",
		Schema:          "APP",
		Table:           "LEDGER",
		FilePath:        ndjsonPath,
		Format:          dto.DataFormatNDJSON,
		Mappings:        mappings,
		ContinueOnError: true,
	})
	if err != nil {
		t.Fatalf("Oracle ContinueOnError import: %v", err)
	}
	if oraCont.execCalled.Load() != 0 {
		t.Fatalf("Oracle data import MUST NEVER call Conn.Exec, calls=%d", oraCont.execCalled.Load())
	}
	if resCont.Status != dto.TransferStatusPartialFailed || resCont.RowsImported != 2 || resCont.FailedRows != 1 || !oraCont.oraCommitted {
		t.Fatalf("expected Oracle partial_failed (2 imported, 1 failed, committed), got %+v", resCont)
	}
	if len(oraCont.oraInsertedRows) != 2 {
		t.Fatalf("expected 2 inserted rows, got %d", len(oraCont.oraInsertedRows))
	}
	if numParam, ok := oraCont.oraInsertedRows[0][0].(driver.OracleNumberParam); !ok || string(numParam) != "9007199254740993" {
		t.Fatalf("expected OracleNumberParam for ID, got %T %v", oraCont.oraInsertedRows[0][0], oraCont.oraInsertedRows[0][0])
	}
	if decParam, ok := oraCont.oraInsertedRows[0][1].(driver.OracleNumberParam); !ok || string(decParam) != "1234567890123456789012345678.1234567890" {
		t.Fatalf("expected lossless OracleNumberParam for AMT, got %T %v", oraCont.oraInsertedRows[0][1], oraCont.oraInsertedRows[0][1])
	}

	// 2. Oracle CommitOutcomeUnknown -> TransferStatusOutcomeUnknown + RequireInspectDDL.
	oraUnk := makeOraConn()
	oraUnk.oraCommitResult = &driver.CommitResult{
		Outcome: driver.CommitOutcomeUnknown,
		Err:     dto.NewAppError(dto.ErrCommitOutcomeUnknown, "Oracle commit outcome unknown", ""),
	}
	resUnk, err := ImportTableData(context.Background(), oraUnk, ImportDataOptions{
		Dialect:  dto.EngineOracle,
		Database: "FREEPDB1",
		Schema:   "APP",
		Table:    "LEDGER",
		FilePath: ndjsonPath,
		Format:   dto.DataFormatNDJSON,
		Mappings: mappings,
	})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if resUnk.Status != dto.TransferStatusOutcomeUnknown || !resUnk.RequireInspectDDL {
		t.Fatalf("expected outcome_unknown on Oracle CommitOutcomeUnknown, got %+v", resUnk)
	}
}

func TestImportTableData_MySQLAtomicRollbackAndErrorCap200(t *testing.T) {
	dir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("id\n")
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&sb, "%d\n", i)
	}
	csvPath := filepath.Join(dir, "many.csv")
	if err := os.WriteFile(csvPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Atomic mode (!ContinueOnError): rolls back on batch error.
	cAtom := newMockDataConn(dto.EngineMySQL)
	cAtom.specs["nums"] = &driver.ExportTableSpec{
		Database: "app", Table: "nums",
		Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt}},
	}
	cAtom.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
		if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
			return driver.ExecFact{}, true, &mysqldrv.MySQLError{Number: 1062, SQLState: [5]byte{'2', '3', '0', '0', '0'}, Message: "Duplicate entry"}
		}
		return driver.ExecFact{AffectedRows: 1}, true, nil
	}
	resAtom, err := ImportTableData(context.Background(), cAtom, ImportDataOptions{
		Dialect:   dto.EngineMySQL,
		Database:  "app",
		Table:     "nums",
		FilePath:  csvPath,
		Format:    dto.DataFormatCSV,
		HasHeader: true,
		Mappings:  []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resAtom.Status != dto.TransferStatusFailed || !resAtom.TxRolledBackOnError || resAtom.RowsImported != 0 || resAtom.FailedRows != 1 {
		t.Fatalf("expected atomic rollback failure, got %+v", resAtom)
	}
	if !slices.Contains(cAtom.executed, "ROLLBACK AND NO CHAIN NO RELEASE") {
		t.Fatalf("expected MySQL explicit ROLLBACK AND NO CHAIN NO RELEASE, got %v", cAtom.executed)
	}

	// 2. ContinueOnError=true records first 200 ImportRowErrors + exact total FailedRows=250.
	cCont := newMockDataConn(dto.EngineMySQL)
	cCont.specs["nums"] = cAtom.specs["nums"]
	cCont.txState = driver.ConnTxInTx
	var mu sync.Mutex
	var rowSeen int
	cCont.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
		if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
			mu.Lock()
			rowSeen++
			mu.Unlock()
			return driver.ExecFact{}, true, &mysqldrv.MySQLError{Number: 1062, SQLState: [5]byte{'2', '3', '0', '0', '0'}, Message: "Duplicate entry"}
		}
		return driver.ExecFact{AffectedRows: 1}, true, nil
	}
	resCont, err := ImportTableData(context.Background(), cCont, ImportDataOptions{
		Dialect:         dto.EngineMySQL,
		Database:        "app",
		Table:           "nums",
		FilePath:        csvPath,
		Format:          dto.DataFormatCSV,
		HasHeader:       true,
		ContinueOnError: true,
		Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resCont.FailedRows != 250 || len(resCont.RowErrors) != DataImportMaxErrorDetails {
		t.Fatalf("expected FailedRows=250 with capped 200 RowErrors, got failed=%d details=%d", resCont.FailedRows, len(resCont.RowErrors))
	}
	if resCont.RowErrors[0].RowNumber != 1 || resCont.RowErrors[0].Line != 2 {
		t.Fatalf("expected 1-based RowNumber=1 Line=2 (after header), got %+v", resCont.RowErrors[0])
	}
}

func TestImportTableData_HeaderlessCSVNDJSONBadLinesAndStaleFileGuard(t *testing.T) {
	dir := t.TempDir()

	// 1. Headerless CSV with EmptyStringAsNull and NullToken.
	noHdrCSV := filepath.Join(dir, "no_header.csv")
	if err := os.WriteFile(noHdrCSV, []byte("10,,\\N\n20,hello,world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cCSV := newMockDataConn(dto.EngineMySQL)
	cCSV.specs["kv"] = &driver.ExportTableSpec{
		Database: "app", Table: "kv",
		Columns: []driver.ExportColumnSpec{
			{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt},
			{Name: "a", DatabaseType: "VARCHAR(32)", Kind: dto.KindString},
			{Name: "b", DatabaseType: "VARCHAR(32)", Kind: dto.KindString},
		},
	}
	var capturedArgs [][]any
	cCSV.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
		if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
			capturedArgs = append(capturedArgs, append([]any(nil), stmt.Args...))
		}
		return driver.ExecFact{AffectedRows: 1}, true, nil
	}
	resNoHdr, err := ImportTableData(context.Background(), cCSV, ImportDataOptions{
		Dialect:           dto.EngineMySQL,
		Database:          "app",
		Table:             "kv",
		FilePath:          noHdrCSV,
		Format:            dto.DataFormatCSV,
		HasHeader:         false,
		NullToken:         `\N`,
		EmptyStringAsNull: true,
		Mappings: []dto.DataColumnMapping{
			{SourceColumn: "col_1", TargetColumn: "id"},
			{SourceColumn: "col_2", TargetColumn: "a"},
			{SourceColumn: "col_3", TargetColumn: "b"},
		},
	})
	if err != nil || resNoHdr.Status != dto.TransferStatusSucceeded || resNoHdr.RowsImported != 2 {
		t.Fatalf("headerless CSV import failed: res=%+v err=%v", resNoHdr, err)
	}
	if len(capturedArgs) != 1 || len(capturedArgs[0]) != 6 {
		t.Fatalf("expected 1 batched insert with 6 args, got %#v", capturedArgs)
	}
	if capturedArgs[0][0] != "10" || capturedArgs[0][1] != nil || capturedArgs[0][2] != nil ||
		capturedArgs[0][3] != "20" || capturedArgs[0][4] != "hello" || capturedArgs[0][5] != "world" {
		t.Fatalf("headerless CSV NULL/EmptyStringAsNull mismatch: %#v", capturedArgs[0])
	}

	// 2. NDJSON ContinueOnError skips invalid JSON line while importing valid lines.
	badNDJSON := filepath.Join(dir, "mixed.ndjson")
	if err := os.WriteFile(badNDJSON, []byte("{\"id\":1,\"a\":\"ok1\"}\n{broken_json\n{\"id\":2,\"a\":\"ok2\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cND := newMockDataConn(dto.EngineMySQL)
	cND.specs["kv"] = cCSV.specs["kv"]
	cND.txState = driver.ConnTxInTx
	resND, err := ImportTableData(context.Background(), cND, ImportDataOptions{
		Dialect:         dto.EngineMySQL,
		Database:        "app",
		Table:           "kv",
		FilePath:        badNDJSON,
		Format:          dto.DataFormatNDJSON,
		ContinueOnError: true,
		Mappings: []dto.DataColumnMapping{
			{SourceColumn: "id", TargetColumn: "id"},
			{SourceColumn: "a", TargetColumn: "a"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resND.Status != dto.TransferStatusPartialFailed || resND.RowsImported != 2 || resND.FailedRows != 1 || len(resND.RowErrors) != 1 || resND.RowErrors[0].Line != 2 {
		t.Fatalf("expected NDJSON ContinueOnError partial_failed with line 2 error, got %+v", resND)
	}

	// 3. Stale ExpectedFileModTimeNs triggers ErrPlanInvalidated before touching DB.
	prev, err := ReadBoundedDataPreview(noHdrCSV, dto.DataFormatCSV, ",", false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ImportTableData(context.Background(), cCSV, ImportDataOptions{
		Dialect:               dto.EngineMySQL,
		Database:              "app",
		Table:                 "kv",
		FilePath:              noHdrCSV,
		Format:                dto.DataFormatCSV,
		HasHeader:             false,
		ExpectedFileModTimeNs: prev.FileModTimeNs + "999",
		Mappings:              []dto.DataColumnMapping{{SourceColumn: "col_1", TargetColumn: "id"}},
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected ErrPlanInvalidated on mismatched ExpectedFileModTimeNs, got %v", err)
	}
}

func TestImportTableData_AuditEdgeCases(t *testing.T) {
	dir := t.TempDir()

	// 1. Oracle BINARY_FLOAT / BINARY_DOUBLE (exponent > 125) must NOT wrap in OracleNumberParam
	//    or binary decode; and EmptyStringAsNull=false on Oracle NUMBER must pass "" (not nil).
	t.Run("oracle_binary_double_and_empty_string_not_coerced", func(t *testing.T) {
		csvPath := filepath.Join(dir, "ora_bf.csv")
		if err := os.WriteFile(csvPath, []byte("BF,BD,NUM\n1.5e38,1.75e200,\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		base := newMockDataConn(dto.EngineOracle)
		base.specs["FLOATS"] = &driver.ExportTableSpec{
			Database: "FREEPDB1", Schema: "APP", Table: "FLOATS",
			Columns: []driver.ExportColumnSpec{
				{Name: "BF", DatabaseType: "BINARY_FLOAT", Kind: dto.KindFloat},
				{Name: "BD", DatabaseType: "BINARY_DOUBLE", Kind: dto.KindFloat},
				{Name: "NUM", DatabaseType: "NUMBER(10)", Kind: dto.KindDecimal},
			},
		}
		oraConn := &oracleDataMockConn{mockDataConn: base}
		res, err := ImportTableData(context.Background(), oraConn, ImportDataOptions{
			Dialect:           dto.EngineOracle,
			Database:          "FREEPDB1",
			Schema:            "APP",
			Table:             "FLOATS",
			FilePath:          csvPath,
			Format:            dto.DataFormatCSV,
			HasHeader:         true,
			EmptyStringAsNull: false,
			Mappings: []dto.DataColumnMapping{
				{SourceColumn: "BF", TargetColumn: "BF"},
				{SourceColumn: "BD", TargetColumn: "BD"},
				{SourceColumn: "NUM", TargetColumn: "NUM"},
			},
		})
		if err != nil || res.Status != dto.TransferStatusSucceeded || len(oraConn.oraInsertedRows) != 1 {
			t.Fatalf("expected Oracle float import success, res=%+v err=%v", res, err)
		}
		row := oraConn.oraInsertedRows[0]
		if s, ok := row[0].(string); !ok || s != "1.5e38" {
			t.Fatalf("BINARY_FLOAT must bind as string, got %T(%#v)", row[0], row[0])
		}
		if s, ok := row[1].(string); !ok || s != "1.75e200" {
			t.Fatalf("BINARY_DOUBLE must bind as string, got %T(%#v)", row[1], row[1])
		}
		if s, ok := row[2].(string); !ok || s != "" {
			t.Fatalf("Oracle NUMBER with EmptyStringAsNull=false must pass empty string \"\", got %T(%#v)", row[2], row[2])
		}
		if inferValueKindFromDataType("BINARY_DOUBLE", "") != dto.KindFloat || inferValueKindFromDataType("BINARY_FLOAT", "") != dto.KindFloat {
			t.Fatal("inferValueKindFromDataType must classify BINARY_FLOAT/BINARY_DOUBLE as KindFloat, not KindBinary")
		}
	})

	// 2. Rollback honesty: mid-stream cancel after row 1 succeeded resets RowsImported=0!
	t.Run("rollback_honesty_resets_rows_imported_on_cancel", func(t *testing.T) {
		csvPath := filepath.Join(dir, "cancel_mid.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n2\n3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var cancelFlag atomic.Bool
		c := newMockDataConn(dto.EngineMySQL)
		c.specs["nums"] = &driver.ExportTableSpec{
			Database: "app", Table: "nums",
			Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt}},
		}
		inserts := 0
		c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
				inserts++
				if inserts == 1 {
					cancelFlag.Store(true) // Cancel after batch 1 succeeded, before batch 2!
				}
			}
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		res, err := ImportTableData(context.Background(), c, ImportDataOptions{
			Dialect:         dto.EngineMySQL,
			Database:        "app",
			Table:           "nums",
			FilePath:        csvPath,
			Format:          dto.DataFormatCSV,
			HasHeader:       true,
			BatchRows:       1,
			CancelRequested: &cancelFlag,
			Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusCanceled || !res.UncommittedTxRolledBack || res.RowsImported != 0 {
			t.Fatalf("rolled-back canceled import must report RowsImported=0, got %+v", res)
		}
	})

	// 3. Oracle pre-send Commit cancel returns Status=canceled + UncommittedTxRolledBack=true + RowsImported=0.
	t.Run("oracle_presend_commit_cancel_reports_canceled", func(t *testing.T) {
		csvPath := filepath.Join(dir, "ora_commit_cancel.csv")
		if err := os.WriteFile(csvPath, []byte("ID\n1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var cancelFlag atomic.Bool
		base := newMockDataConn(dto.EngineOracle)
		base.specs["T"] = &driver.ExportTableSpec{
			Database: "FREEPDB1", Schema: "APP", Table: "T",
			Columns: []driver.ExportColumnSpec{{Name: "ID", DatabaseType: "NUMBER(10)", Kind: dto.KindInt}},
		}
		oraConn := &oracleDataMockConn{mockDataConn: base}
		oraConn.oraInsertRowsFn = func(rows [][]any) (int64, int, bool, error) {
			return int64(len(rows)), -1, true, nil
		}
		oraConn.oraCommitResult = &driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrStatementCanceled, "提交操作在发送前已取消，事务已回滚", ""),
		}
		// Flip cancelFlag right inside Commit via a canceled context OR custom wrapper:
		// Use a custom wrapper around oraConn that cancels right before returning CommitResult.
		cancelOra := &commitCancelingOracleConn{oracleDataMockConn: oraConn, cancelFlag: &cancelFlag}
		res, err := ImportTableData(context.Background(), cancelOra, ImportDataOptions{
			Dialect:         dto.EngineOracle,
			Database:        "FREEPDB1",
			Schema:          "APP",
			Table:           "T",
			FilePath:        csvPath,
			Format:          dto.DataFormatCSV,
			HasHeader:       true,
			CancelRequested: &cancelFlag,
			Mappings:        []dto.DataColumnMapping{{SourceColumn: "ID", TargetColumn: "ID"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusCanceled || !res.UncommittedTxRolledBack || res.RowsImported != 0 || res.FailedRows != 0 {
			t.Fatalf("Oracle pre-send Commit cancel must report Status=canceled, UncommittedTxRolledBack=true, RowsImported=0, got %+v", res)
		}
	})

	// 4. PG ContinueOnError handles RELEASE SAVEPOINT failure after ROLLBACK TO SAVEPOINT and resets RowsImported=0.
	t.Run("pg_continue_on_error_release_savepoint_error_handled", func(t *testing.T) {
		csvPath := filepath.Join(dir, "pg_sp_err.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n2\n3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newMockDataConn(dto.EnginePostgres)
		c.specs["nums"] = &driver.ExportTableSpec{
			Database: "app", Schema: "public", Table: "nums",
			Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt}},
		}
		inserts := 0
		sawRollbackToSP := false
		c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			switch {
			case strings.HasPrefix(stmt.SQL, "INSERT INTO "):
				inserts++
				if inserts == 2 {
					return driver.ExecFact{}, true, &pgconn.PgError{Code: "23505", Message: "duplicate key"}
				}
			case stmt.SQL == "ROLLBACK TO SAVEPOINT hesper_row_ins":
				sawRollbackToSP = true
			case stmt.SQL == "RELEASE SAVEPOINT hesper_row_ins" && sawRollbackToSP:
				return driver.ExecFact{}, true, &pgconn.PgError{Code: "25P02", Message: "savepoint release failed"}
			}
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		res, err := ImportTableData(context.Background(), c, ImportDataOptions{
			Dialect:         dto.EnginePostgres,
			Database:        "app",
			Schema:          "public",
			Table:           "nums",
			FilePath:        csvPath,
			Format:          dto.DataFormatCSV,
			HasHeader:       true,
			ContinueOnError: true,
			Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError || res.RowsImported != 0 {
			t.Fatalf("PG RELEASE SAVEPOINT error must fail & roll back with RowsImported=0, got %+v", res)
		}
		if len(res.RowErrors) < 2 || !strings.Contains(res.RowErrors[1].Message, "savepoint release failed") {
			t.Fatalf("expected RELEASE SAVEPOINT error recorded in RowErrors, got %+v", res.RowErrors)
		}
	})

	// 5. MySQL/MariaDB TINYINT(1) carries DataType="tinyint", ColumnType="tinyint(1)", NativeType="tinyint"
	//    and MUST bind CSV "true"/"false" -> int64(1)/int64(0) (matching real MySQL 8.4 / MariaDB 11.4).
	t.Run("mysql_tinyint1_columntype_binds_csv_booleans", func(t *testing.T) {
		csvPath := filepath.Join(dir, "mysql_bool.csv")
		if err := os.WriteFile(csvPath, []byte("id,active\n1,true\n2,false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newMockDataConn(dto.EngineMySQL)
		c.writeSchema = &driver.WriteSchema{
			Dialect:  dto.EngineMySQL,
			Database: "app",
			Table:    "flags",
			Columns: []driver.WriteColumn{
				{
					Detail:     dto.ColumnDetail{Name: "id", DataType: "bigint", ColumnType: "bigint"},
					NativeType: "bigint",
				},
				{
					Detail:     dto.ColumnDetail{Name: "active", DataType: "tinyint", ColumnType: "tinyint(1)"},
					NativeType: "tinyint",
				},
			},
			Editability: dto.TableEditability{CanWrite: true, BatchTransactional: true},
		}
		var gotArgs []any
		c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
				gotArgs = append(gotArgs, stmt.Args...)
			}
			return driver.ExecFact{AffectedRows: 2}, true, nil
		}
		res, err := ImportTableData(context.Background(), c, ImportDataOptions{
			Dialect:   dto.EngineMySQL,
			Database:  "app",
			Table:     "flags",
			FilePath:  csvPath,
			Format:    dto.DataFormatCSV,
			HasHeader: true,
			Mappings: []dto.DataColumnMapping{
				{SourceColumn: "id", TargetColumn: "id"},
				{SourceColumn: "active", TargetColumn: "active"},
			},
		})
		if err != nil || res.Status != dto.TransferStatusSucceeded || res.RowsImported != 2 {
			t.Fatalf("MySQL tinyint(1) import failed: res=%+v err=%v", res, err)
		}
		if len(gotArgs) != 4 {
			t.Fatalf("expected 4 bound args, got %#v", gotArgs)
		}
		if v1, ok := gotArgs[1].(int64); !ok || v1 != 1 {
			t.Fatalf("expected CSV \"true\" -> int64(1) for tinyint(1), got %T(%#v)", gotArgs[1], gotArgs[1])
		}
		if v2, ok := gotArgs[3].(int64); !ok || v2 != 0 {
			t.Fatalf("expected CSV \"false\" -> int64(0) for tinyint(1), got %T(%#v)", gotArgs[3], gotArgs[3])
		}
	})
}

type commitCancelingOracleConn struct {
	*oracleDataMockConn
	cancelFlag *atomic.Bool
}

func (c *commitCancelingOracleConn) BeginDataImport(ctx context.Context, target driver.OracleDataImportTarget, clientReadOnly bool) (driver.OracleDataImportTx, error) {
	tx, err := c.oracleDataMockConn.BeginDataImport(ctx, target, clientReadOnly)
	if err != nil {
		return nil, err
	}
	return &commitCancelingOracleTx{OracleDataImportTx: tx, cancelFlag: c.cancelFlag}, nil
}

type commitCancelingOracleTx struct {
	driver.OracleDataImportTx
	cancelFlag *atomic.Bool
}

func (t *commitCancelingOracleTx) Commit(ctx context.Context) driver.CommitResult {
	t.cancelFlag.Store(true)
	return t.OracleDataImportTx.Commit(ctx)
}

func TestDataTransfer_CodeRabbitReviewFixes(t *testing.T) {
	dir := t.TempDir()

	// 1. Single-column empty string CSV export emits explicit "" so csv.Reader preserves every row.
	t.Run("csv_single_column_empty_string_roundtrip", func(t *testing.T) {
		c := newMockDataConn(dto.EngineSQLite)
		c.specs["notes"] = &driver.ExportTableSpec{
			Database:        "main",
			Table:           "notes",
			IsTransactional: true,
			Columns:         []driver.ExportColumnSpec{{Name: "note", DatabaseType: "TEXT", Kind: dto.KindString}},
		}
		c.streams["notes"] = &mockTransferRowStream{
			cols: []dto.ColumnMeta{{Name: "note", DatabaseType: "TEXT", Kind: dto.KindString}},
			rows: [][]dto.CellValue{
				{{Kind: dto.KindString, Text: ""}},
				{{Kind: dto.KindString, Text: "hello"}},
				{{Kind: dto.KindString, Text: ""}},
			},
		}
		csvPath := filepath.Join(dir, "single_empty.csv")
		expRes, err := ExportTableData(context.Background(), c, ExportDataOptions{
			Dialect:       dto.EngineSQLite,
			Database:      "main",
			Table:         "notes",
			FilePath:      csvPath,
			Format:        dto.DataFormatCSV,
			IncludeHeader: true,
			NullToken:     `\N`,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 3 {
			t.Fatalf("single-col CSV export failed: res=%+v err=%v", expRes, err)
		}
		raw, err := os.ReadFile(csvPath)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
		if err != nil {
			t.Fatalf("csv.Reader failed: %v (raw=%q)", err, string(raw))
		}
		if len(recs) != 4 || recs[0][0] != "note" || recs[1][0] != "" || recs[2][0] != "hello" || recs[3][0] != "" {
			t.Fatalf("expected header + 3 rows including both empty strings, got %#v (raw=%q)", recs, string(raw))
		}

		// Re-import and verify all 3 bound values match ["", "hello", ""].
		var importedVals []any
		c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
				importedVals = append(importedVals, stmt.Args...)
			}
			return driver.ExecFact{AffectedRows: 3}, true, nil
		}
		impRes, err := ImportTableData(context.Background(), c, ImportDataOptions{
			Dialect:   dto.EngineSQLite,
			Database:  "main",
			Table:     "notes",
			FilePath:  csvPath,
			Format:    dto.DataFormatCSV,
			HasHeader: true,
			NullToken: `\N`,
			Mappings:  []dto.DataColumnMapping{{SourceColumn: "note", TargetColumn: "note"}},
		})
		if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.RowsImported != 3 {
			t.Fatalf("single-col empty CSV re-import failed: res=%+v err=%v", impRes, err)
		}
		if len(importedVals) != 3 || importedVals[0] != "" || importedVals[1] != "hello" || importedVals[2] != "" {
			t.Fatalf("single-col empty CSV re-import bound values mismatch: %#v", importedVals)
		}
	})

	// 2. JSON scalar documents (JSON null, JSON "null", number) stay distinct from SQL NULL in JSON Array & NDJSON.
	t.Run("json_null_document_vs_sql_null_roundtrip", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			format dto.DataFileFormat
			ext    string
		}{
			{name: "json_array", format: dto.DataFormatJSONArray, ext: ".json"},
			{name: "ndjson", format: dto.DataFormatNDJSON, ext: ".ndjson"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newMockDataConn(dto.EnginePostgres)
				c.specs["docs"] = &driver.ExportTableSpec{
					Database:        "app",
					Schema:          "public",
					Table:           "docs",
					IsTransactional: true,
					Columns: []driver.ExportColumnSpec{
						{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt},
						{Name: "meta", DatabaseType: "jsonb", Kind: dto.KindJSON},
					},
				}
				c.streams["docs"] = &mockTransferRowStream{
					cols: []dto.ColumnMeta{
						{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt},
						{Name: "meta", DatabaseType: "jsonb", Kind: dto.KindJSON},
					},
					rows: [][]dto.CellValue{
						{{Kind: dto.KindBigInt, Text: "1"}, {Kind: dto.KindNull}},
						{{Kind: dto.KindBigInt, Text: "2"}, {Kind: dto.KindJSON, Text: "null"}},
						{{Kind: dto.KindBigInt, Text: "3"}, {Kind: dto.KindJSON, Text: `"null"`}},
						{{Kind: dto.KindBigInt, Text: "4"}, {Kind: dto.KindJSON, Text: `{"k": 1}`}},
						{{Kind: dto.KindBigInt, Text: "5"}, {Kind: dto.KindJSON, Text: "42"}},
					},
				}
				fPath := filepath.Join(dir, "json_null_"+tc.name+tc.ext)
				expRes, err := ExportTableData(context.Background(), c, ExportDataOptions{
					Dialect:  dto.EnginePostgres,
					Database: "app",
					Schema:   "public",
					Table:    "docs",
					FilePath: fPath,
					Format:   tc.format,
				})
				if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 5 {
					t.Fatalf("export (%s) failed: res=%+v err=%v", tc.name, expRes, err)
				}
				rawBytes, err := os.ReadFile(fPath)
				if err != nil {
					t.Fatal(err)
				}
				rawStr := string(rawBytes)
				if !strings.Contains(rawStr, `"meta":null`) ||
					!strings.Contains(rawStr, `"meta":"null"`) ||
					!strings.Contains(rawStr, `"meta":"\"null\""`) ||
					!strings.Contains(rawStr, `"meta":{"k":1}`) ||
					!strings.Contains(rawStr, `"meta":"42"`) {
					t.Fatalf("exported %s did not distinguish SQL NULL / JSON null / JSON \"null\" / object / number:\n%s", tc.name, rawStr)
				}

				// Re-import and assert exact bound values for all 5 rows!
				pgBulk := &pgBulkMockConn{mockDataConn: c}
				impRes, err := ImportTableData(context.Background(), pgBulk, ImportDataOptions{
					Dialect:  dto.EnginePostgres,
					Database: "app",
					Schema:   "public",
					Table:    "docs",
					FilePath: fPath,
					Format:   tc.format,
					Mappings: []dto.DataColumnMapping{
						{SourceColumn: "id", TargetColumn: "id"},
						{SourceColumn: "meta", TargetColumn: "meta"},
					},
				})
				if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.RowsImported != 5 {
					t.Fatalf("re-import (%s) failed: res=%+v err=%v", tc.name, impRes, err)
				}
				if len(c.copiedRows) != 5 {
					t.Fatalf("expected 5 copied rows, got %d", len(c.copiedRows))
				}
				if c.copiedRows[0][1] != nil {
					t.Fatalf("row 1 SQL NULL must bind nil, got %#v", c.copiedRows[0][1])
				}
				if c.copiedRows[1][1] != "null" {
					t.Fatalf("row 2 JSON null must bind string \"null\", got %#v", c.copiedRows[1][1])
				}
				if c.copiedRows[2][1] != `"null"` {
					t.Fatalf("row 3 JSON \"null\" must bind string `\"null\"`, got %#v", c.copiedRows[2][1])
				}
				if c.copiedRows[3][1] != `{"k":1}` {
					t.Fatalf("row 4 JSON object must bind `{\"k\":1}`, got %#v", c.copiedRows[3][1])
				}
				if c.copiedRows[4][1] != "42" {
					t.Fatalf("row 5 JSON scalar 42 must bind string \"42\", got %#v", c.copiedRows[4][1])
				}
			})
		}
	})

	// 3. NDJSON preview tolerates malformed lines when valid lines exist (emitting warning),
	//    and still rejects files where all lines are invalid.
	t.Run("ndjson_preview_tolerates_malformed_lines_with_warning", func(t *testing.T) {
		mixedPath := filepath.Join(dir, "mixed.ndjson")
		if err := os.WriteFile(mixedPath, []byte("{\"id\":1,\"name\":\"a\"}\n{bad json\n{\"id\":2,\"name\":\"b\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prev, err := ReadBoundedDataPreview(mixedPath, dto.DataFormatNDJSON, "", true)
		if err != nil {
			t.Fatalf("mixed NDJSON preview should succeed with warning, got %v", err)
		}
		if len(prev.DetectedColumns) != 2 || len(prev.SampleRows) != 2 {
			t.Fatalf("expected 2 columns and 2 valid sample rows, got cols=%v rows=%v", prev.DetectedColumns, prev.SampleRows)
		}
		if len(prev.Warnings) == 0 || !strings.Contains(prev.Warnings[0], "2") {
			t.Fatalf("expected warning mentioning line 2, got %+v", prev.Warnings)
		}

		allBadPath := filepath.Join(dir, "all_bad.ndjson")
		if err := os.WriteFile(allBadPath, []byte("not json\nalso bad\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = ReadBoundedDataPreview(allBadPath, dto.DataFormatNDJSON, "", true)
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("all-invalid NDJSON preview must fail with ErrInvalidArgument, got %v", err)
		}
	})

	// 4. PostgreSQL active Row-Level Security falls back from COPY FROM to atomic parameterized INSERT.
	t.Run("postgres_rls_active_falls_back_from_copy_to_atomic_insert", func(t *testing.T) {
		csvPath := filepath.Join(dir, "pg_rls.csv")
		if err := os.WriteFile(csvPath, []byte("id,name\n1,alice\n2,bob\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		base := newMockDataConn(dto.EnginePostgres)
		base.specs["tenant_rows"] = &driver.ExportTableSpec{
			Database:        "app",
			Schema:          "public",
			Table:           "tenant_rows",
			IsTransactional: true,
			Columns: []driver.ExportColumnSpec{
				{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt},
				{Name: "name", DatabaseType: "text", Kind: dto.KindString},
			},
		}
		base.queryFn = func(stmt driver.BoundStatement) (driver.RowStream, error) {
			if strings.Contains(stmt.SQL, "row_security_active") {
				return &mockTransferRowStream{
					cols: []dto.ColumnMeta{{Name: "row_security_active", Kind: dto.KindBool}},
					rows: [][]dto.CellValue{{{Kind: dto.KindBool, Text: "t"}}},
				}, nil
			}
			return nil, dto.NewAppError(dto.ErrUnsupported, "unexpected query", stmt.SQL)
		}
		sawInsert := false
		base.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
				sawInsert = true
			}
			return driver.ExecFact{AffectedRows: 2}, true, nil
		}
		pgBulk := &pgBulkMockConn{mockDataConn: base}
		res, err := ImportTableData(context.Background(), pgBulk, ImportDataOptions{
			Dialect:         dto.EnginePostgres,
			Database:        "app",
			Schema:          "public",
			Table:           "tenant_rows",
			FilePath:        csvPath,
			Format:          dto.DataFormatCSV,
			HasHeader:       true,
			ContinueOnError: false,
			Mappings: []dto.DataColumnMapping{
				{SourceColumn: "id", TargetColumn: "id"},
				{SourceColumn: "name", TargetColumn: "name"},
			},
		})
		if err != nil || res.Status != dto.TransferStatusSucceeded || res.RowsImported != 2 {
			t.Fatalf("PG RLS fallback import failed: res=%+v err=%v", res, err)
		}
		if res.UsedFastCopy || base.copyCalls != 0 || !sawInsert {
			t.Fatalf("PG RLS active must bypass CopyFrom and use atomic INSERT: UsedFastCopy=%v copyCalls=%d sawInsert=%v",
				res.UsedFastCopy, base.copyCalls, sawInsert)
		}
	})

	// 5. Duplicate CSV headers (explicit duplicates and empty-cell col_N collisions) are rejected
	//    upfront in both ReadBoundedDataPreview and ImportTableData.
	t.Run("csv_duplicate_headers_rejected_in_preview_and_import", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			content string
			srcCol  string
		}{
			{name: "explicit_dup", content: "id,name,id\n1,a,2\n", srcCol: "id"},
			{name: "empty_after_col2", content: "col_2,\n1,2\n", srcCol: "col_2"},
			{name: "empty_before_col1", content: ",col_1\n1,2\n", srcCol: "col_1"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := filepath.Join(dir, "dup_"+tc.name+".csv")
				if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := ReadBoundedDataPreview(p, dto.DataFormatCSV, ",", true)
				var ae *dto.AppError
				if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
					t.Fatalf("preview %s must reject duplicate header with ErrInvalidArgument, got %v", tc.name, err)
				}

				c := newMockDataConn(dto.EngineSQLite)
				c.specs["t"] = &driver.ExportTableSpec{
					Database: "main", Table: "t", IsTransactional: true,
					Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "TEXT", Kind: dto.KindString}},
				}
				_, err = ImportTableData(context.Background(), c, ImportDataOptions{
					Dialect:   dto.EngineSQLite,
					Database:  "main",
					Table:     "t",
					FilePath:  p,
					Format:    dto.DataFormatCSV,
					HasHeader: true,
					Mappings:  []dto.DataColumnMapping{{SourceColumn: tc.srcCol, TargetColumn: "id"}},
				})
				if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
					t.Fatalf("import %s must reject duplicate header with ErrInvalidArgument, got %v", tc.name, err)
				}
				if len(c.executed) != 0 {
					t.Fatalf("duplicate CSV header must fail before starting tx, executed=%v", c.executed)
				}
			})
		}
	})

	// 6. PG savepoint-control failures (SAVEPOINT and post-insert RELEASE SAVEPOINT) under
	//    ContinueOnError=true MUST abort & roll back the tx and NEVER continue to later rows.
	t.Run("pg_savepoint_control_failure_aborts_tx_never_continues", func(t *testing.T) {
		csvPath := filepath.Join(dir, "pg_sp_ctrl.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n2\n3\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 6a. SAVEPOINT fails on row 2 -> must abort & roll back, never execute row 2/3 INSERT!
		t.Run("savepoint_create_failure", func(t *testing.T) {
			c := newMockDataConn(dto.EnginePostgres)
			c.specs["nums"] = &driver.ExportTableSpec{
				Database: "app", Schema: "public", Table: "nums", IsTransactional: true,
				Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt}},
			}
			spCalls := 0
			inserts := 0
			c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
				switch {
				case stmt.SQL == "SAVEPOINT hesper_row_ins":
					spCalls++
					if spCalls == 2 {
						return driver.ExecFact{}, true, &pgconn.PgError{Code: "53200", Message: "out of memory for savepoint"}
					}
				case strings.HasPrefix(stmt.SQL, "INSERT INTO "):
					inserts++
				}
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
			res, err := ImportTableData(context.Background(), c, ImportDataOptions{
				Dialect:         dto.EnginePostgres,
				Database:        "app",
				Schema:          "public",
				Table:           "nums",
				FilePath:        csvPath,
				Format:          dto.DataFormatCSV,
				HasHeader:       true,
				ContinueOnError: true,
				Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError || res.RowsImported != 0 || inserts != 1 {
				t.Fatalf("SAVEPOINT failure must abort & roll back without continuing: res=%+v inserts=%d", res, inserts)
			}
		})

		// 6b. RELEASE SAVEPOINT after successful row 1 INSERT fails -> must abort & roll back, never attempt row 2!
		t.Run("release_savepoint_after_insert_failure", func(t *testing.T) {
			c := newMockDataConn(dto.EnginePostgres)
			c.specs["nums"] = &driver.ExportTableSpec{
				Database: "app", Schema: "public", Table: "nums", IsTransactional: true,
				Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt}},
			}
			inserts := 0
			c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
				switch {
				case strings.HasPrefix(stmt.SQL, "INSERT INTO "):
					inserts++
				case stmt.SQL == "RELEASE SAVEPOINT hesper_row_ins":
					return driver.ExecFact{}, true, &pgconn.PgError{Code: "25P02", Message: "release savepoint rejected"}
				}
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
			res, err := ImportTableData(context.Background(), c, ImportDataOptions{
				Dialect:         dto.EnginePostgres,
				Database:        "app",
				Schema:          "public",
				Table:           "nums",
				FilePath:        csvPath,
				Format:          dto.DataFormatCSV,
				HasHeader:       true,
				ContinueOnError: true,
				Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError || res.RowsImported != 0 || inserts != 1 {
				t.Fatalf("post-insert RELEASE SAVEPOINT failure must abort & roll back without continuing: res=%+v inserts=%d", res, inserts)
			}
		})
	})

	// 7. PostgreSQL COMMIT returning CommandTag="ROLLBACK" with nil error reports failed + rolled back + 0 rows.
	t.Run("pg_commit_rollback_tag_reports_failed", func(t *testing.T) {
		csvPath := filepath.Join(dir, "pg_commit_rb.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newMockDataConn(dto.EnginePostgres)
		c.specs["nums"] = &driver.ExportTableSpec{
			Database: "app", Schema: "public", Table: "nums", IsTransactional: true,
			Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "bigint", Kind: dto.KindBigInt}},
		}
		c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if stmt.SQL == "COMMIT" {
				return driver.ExecFact{CommandTag: "ROLLBACK"}, true, nil
			}
			return driver.ExecFact{AffectedRows: 2}, true, nil
		}
		res, err := ImportTableData(context.Background(), c, ImportDataOptions{
			Dialect:   dto.EnginePostgres,
			Database:  "app",
			Schema:    "public",
			Table:     "nums",
			FilePath:  csvPath,
			Format:    dto.DataFormatCSV,
			HasHeader: true,
			Mappings:  []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError || res.RowsImported != 0 || res.FailedRows != 1 {
			t.Fatalf("PG COMMIT returning ROLLBACK tag must report failed/rolled back/0 rows, got %+v", res)
		}
		if len(res.RowErrors) != 1 || res.RowErrors[0].ErrorCode != dto.ErrTxAborted || res.RowErrors[0].Outcome != dto.StepRolledBack {
			t.Fatalf("expected ErrTxAborted/StepRolledBack in RowErrors, got %+v", res.RowErrors)
		}
	})

	// 8. Nontransactional storage engines (e.g. MyISAM) are fail-closed rejected upfront in BOTH
	//    atomic (!ContinueOnError) AND ContinueOnError=true modes, AND MySQL/MariaDB acquires
	//    a transaction-scoped SHARED_READ MDL before inspecting storage engine metadata!
	t.Run("nontransactional_engine_rejected_in_both_modes_with_mysql_mdl_order", func(t *testing.T) {
		csvPath := filepath.Join(dir, "myisam.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		myisamSchema := &driver.WriteSchema{
			Dialect:  dto.EngineMySQL,
			Database: "app",
			Table:    "legacy_myisam",
			Columns: []driver.WriteColumn{
				{Detail: dto.ColumnDetail{Name: "id", DataType: "bigint", ColumnType: "bigint"}, NativeType: "bigint"},
			},
			Editability: dto.TableEditability{
				CanWrite:           true,
				BatchTransactional: false,
				Reasons:            []string{"non_transactional_engine:MyISAM"},
			},
		}

		for _, cont := range []bool{false, true} {
			name := "atomic"
			if cont {
				name = "continue_on_error"
			}
			t.Run(name, func(t *testing.T) {
				c := newMockDataConn(dto.EngineMySQL)
				c.writeSchema = myisamSchema
				var events []string
				c.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
					events = append(events, stmt.SQL)
					return driver.ExecFact{AffectedRows: 1}, true, nil
				}
				c.queryFn = func(stmt driver.BoundStatement) (driver.RowStream, error) {
					events = append(events, stmt.SQL)
					return &mockTransferRowStream{}, nil
				}
				c.onInspectSchema = func() {
					events = append(events, "INSPECT_WRITE_SCHEMA")
				}

				_, err := ImportTableData(context.Background(), c, ImportDataOptions{
					Dialect:         dto.EngineMySQL,
					Database:        "app",
					Table:           "legacy_myisam",
					FilePath:        csvPath,
					Format:          dto.DataFormatCSV,
					HasHeader:       true,
					ContinueOnError: cont,
					Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
				})
				var ae *dto.AppError
				if !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
					t.Fatalf("MyISAM (%s) must fail closed with ErrUnsupported, got %v", name, err)
				}
				wantOrder := []string{
					"SET SESSION autocommit = 1",
					"START TRANSACTION",
					"SELECT 1 FROM `app`.`legacy_myisam` WHERE 1 = 0",
					"INSPECT_WRITE_SCHEMA",
					"ROLLBACK AND NO CHAIN NO RELEASE",
					"SHOW WARNINGS",
				}
				if !slices.Equal(events, wantOrder) {
					t.Fatalf("MySQL MDL -> Inspect -> Rollback order mismatch (%s):\ngot:  %#v\nwant: %#v", name, events, wantOrder)
				}
			})
		}

		// TableExportInspector fallback also rejects non-transactional targets in both modes.
		for _, cont := range []bool{false, true} {
			expOnly := &exportOnlyDataConn{mockTransferConn: newMockTransferConn(dto.EngineMySQL)}
			expOnly.specs["legacy_myisam"] = &driver.ExportTableSpec{
				Database:        "app",
				Table:           "legacy_myisam",
				StorageEngine:   "MyISAM",
				IsTransactional: false,
				Columns:         []driver.ExportColumnSpec{{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt}},
			}
			_, err := ImportTableData(context.Background(), expOnly, ImportDataOptions{
				Dialect:         dto.EngineMySQL,
				Database:        "app",
				Table:           "legacy_myisam",
				FilePath:        csvPath,
				Format:          dto.DataFormatCSV,
				HasHeader:       true,
				ContinueOnError: cont,
				Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
			})
			var ae *dto.AppError
			if !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
				t.Fatalf("TableExportInspector MyISAM (ContinueOnError=%v) must return ErrUnsupported, got %v", cont, err)
			}
		}
	})

	// 9. SQLite ContinueOnError isolates every row in SAVEPOINT hesper_row_ins so an AFTER INSERT
	//    trigger executing RAISE(FAIL, ...) rolls back that failed row cleanly while keeping valid rows!
	t.Run("sqlite_continue_on_error_savepoint_rolls_back_after_insert_raise_fail", func(t *testing.T) {
		ctx := context.Background()
		dbPath := filepath.Join(dir, "sqlite_trigger_fail.db")
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		opener := sqlitedrv.NewOpener()
		conn, err := opener.Open(ctx, driver.ResolvedConfig{
			ConnectionID: "sqlite-sp-test",
			Engine:       dto.EngineSQLite,
			FilePath:     dbPath,
			Database:     "main",
		})
		if err != nil {
			t.Fatalf("open real sqlite: %v", err)
		}
		defer func() { _ = conn.Close() }()

		qExec := conn.(driver.QueryExecutor)
		for _, ddl := range []string{
			`CREATE TABLE items (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`,
			`CREATE TRIGGER trg_fail_row2 AFTER INSERT ON items WHEN NEW.id = 2 BEGIN SELECT RAISE(FAIL, 'blocked_after_insert'); END`,
		} {
			if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: ddl}); err != nil {
				t.Fatalf("sqlite setup %q: %v", ddl, err)
			}
		}

		csvPath := filepath.Join(dir, "sqlite_trigger_fail.csv")
		if err := os.WriteFile(csvPath, []byte("id,label\n1,ok1\n2,must_rollback\n3,ok3\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := ImportTableData(ctx, conn, ImportDataOptions{
			Dialect:         dto.EngineSQLite,
			Database:        "main",
			Table:           "items",
			FilePath:        csvPath,
			Format:          dto.DataFormatCSV,
			HasHeader:       true,
			ContinueOnError: true,
			Mappings: []dto.DataColumnMapping{
				{SourceColumn: "id", TargetColumn: "id"},
				{SourceColumn: "label", TargetColumn: "label"},
			},
		})
		if err != nil {
			t.Fatalf("SQLite ContinueOnError import failed: %v", err)
		}
		if res.Status != dto.TransferStatusPartialFailed || res.RowsImported != 2 || res.FailedRows != 1 ||
			len(res.RowErrors) != 1 || res.RowErrors[0].RowNumber != 2 || res.RowErrors[0].Line != 3 {
			t.Fatalf("expected partial_failed with rowsImported=2 failedRows=1 row 2 error, got %+v", res)
		}

		stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: `SELECT id, label FROM items ORDER BY id`})
		if err != nil {
			t.Fatalf("query sqlite items: %v", err)
		}
		defer func() { _ = stream.Close() }()
		var gotIDs []string
		for {
			row, ok, nErr := stream.Next(nil)
			if nErr != nil {
				t.Fatal(nErr)
			}
			if !ok {
				break
			}
			gotIDs = append(gotIDs, row[0].Text+":"+row[1].Text)
		}
		wantIDs := []string{"1:ok1", "3:ok3"}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("SQLite SAVEPOINT must roll back AFTER INSERT RAISE(FAIL) row 2: got %v want %v", gotIDs, wantIDs)
		}
	})

	// 10. ContextExecutor rollback prefers ExecWithContext with bounded deadline and calls
	//     InFlightAborter.AbortInFlight() when rollback fails/times out.
	t.Run("context_executor_rollback_and_abort_on_failure", func(t *testing.T) {
		csvPath := filepath.Join(dir, "ctx_rb.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name          string
			rbErr         error
			wantAborts    int32
			wantRolledBk  bool
			wantOutcome   dto.StepOutcome
		}{
			{
				name:         "succeeds_with_deadline",
				rbErr:        nil,
				wantAborts:   0,
				wantRolledBk: true,
				wantOutcome:  dto.StepRolledBack,
			},
			{
				name:         "timeout_triggers_abort_in_flight",
				rbErr:        context.DeadlineExceeded,
				wantAborts:   1,
				wantRolledBk: false,
				wantOutcome:  dto.StepFailed,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := newMockDataConn(dto.EngineMySQL)
				base.specs["nums"] = &driver.ExportTableSpec{
					Database: "app", Table: "nums", IsTransactional: true,
					Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt}},
				}
				base.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
					if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
						return driver.ExecFact{}, true, &mysqldrv.MySQLError{Number: 1062, SQLState: [5]byte{'2', '3', '0', '0', '0'}, Message: "Duplicate entry"}
					}
					if strings.HasPrefix(stmt.SQL, "ROLLBACK") {
						t.Errorf("ROLLBACK must use ContextExecutor.ExecWithContext, not plain Exec")
					}
					return driver.ExecFact{AffectedRows: 1}, true, nil
				}
				c := &ctxRollbackMockConn{
					mockDataConn: base,
					rbErr:        tc.rbErr,
				}
				res, err := ImportTableData(context.Background(), c, ImportDataOptions{
					Dialect:   dto.EngineMySQL,
					Database:  "app",
					Table:     "nums",
					FilePath:  csvPath,
					Format:    dto.DataFormatCSV,
					HasHeader: true,
					Mappings:  []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if c.ctxExecCalls.Load() != 1 || !c.sawDeadline.Load() {
					t.Fatalf("expected 1 ExecWithContext call with deadline, calls=%d deadline=%v", c.ctxExecCalls.Load(), c.sawDeadline.Load())
				}
				if c.abortCalls.Load() != tc.wantAborts {
					t.Fatalf("expected abortCalls=%d, got %d", tc.wantAborts, c.abortCalls.Load())
				}
				if res.Status != dto.TransferStatusFailed || res.TxRolledBackOnError != tc.wantRolledBk ||
					len(res.RowErrors) != 1 || res.RowErrors[0].Outcome != tc.wantOutcome {
					t.Fatalf("unexpected result for %s: %+v", tc.name, res)
				}
			})
		}
	})

	// 11. MySQL/MariaDB SHOW WARNINGS code 1196 (ER_WARNING_NOT_COMPLETE_ROLLBACK) after ROLLBACK
	//     sets RequireInspectDDL=true, emits a 1196 warning, keeps TxRolledBackOnError/UncommittedTxRolledBack=false,
	//     and records StepFailed instead of StepRolledBack.
	t.Run("mysql_incomplete_rollback_warning_1196_sets_require_inspect_ddl", func(t *testing.T) {
		csvPath := filepath.Join(dir, "mysql_1196.csv")
		if err := os.WriteFile(csvPath, []byte("id\n1\n2\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		make1196Conn := func() *mockDataConn {
			c := newMockDataConn(dto.EngineMySQL)
			c.specs["orders"] = &driver.ExportTableSpec{
				Database: "app", Table: "orders", IsTransactional: true,
				Columns: []driver.ExportColumnSpec{{Name: "id", DatabaseType: "BIGINT", Kind: dto.KindBigInt}},
			}
			c.queryFn = func(stmt driver.BoundStatement) (driver.RowStream, error) {
				if stmt.SQL == "SHOW WARNINGS" {
					return &mockTransferRowStream{
						cols: []dto.ColumnMeta{
							{Name: "Level", Kind: dto.KindString},
							{Name: "Code", Kind: dto.KindInt},
							{Name: "Message", Kind: dto.KindString},
						},
						rows: [][]dto.CellValue{
							{
								{Kind: dto.KindString, Text: "Warning"},
								{Kind: dto.KindInt, Text: "1196"},
								{Kind: dto.KindString, Text: "Some non-transactional changed tables couldn't be rolled back"},
							},
						},
					}, nil
				}
				return &mockTransferRowStream{}, nil
			}
			return c
		}

		// Subcase A: atomic error rollback reports 1196.
		cErr := make1196Conn()
		cErr.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
				return driver.ExecFact{}, true, &mysqldrv.MySQLError{Number: 1062, SQLState: [5]byte{'2', '3', '0', '0', '0'}, Message: "Duplicate entry"}
			}
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		resErr, err := ImportTableData(context.Background(), cErr, ImportDataOptions{
			Dialect:   dto.EngineMySQL,
			Database:  "app",
			Table:     "orders",
			FilePath:  csvPath,
			Format:    dto.DataFormatCSV,
			HasHeader: true,
			Mappings:  []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resErr.Status != dto.TransferStatusFailed || !resErr.RequireInspectDDL ||
			resErr.TxRolledBackOnError || resErr.UncommittedTxRolledBack || resErr.RowsImported != 0 {
			t.Fatalf("MySQL 1196 error rollback must set RequireInspectDDL=true and TxRolledBackOnError=false, got %+v", resErr)
		}
		if len(resErr.RowErrors) != 1 || resErr.RowErrors[0].Outcome != dto.StepFailed {
			t.Fatalf("MySQL 1196 must record StepFailed (not StepRolledBack), got %+v", resErr.RowErrors)
		}
		if len(resErr.SnapshotWarnings) == 0 || !strings.Contains(resErr.SnapshotWarnings[0], "1196") {
			t.Fatalf("expected 1196 warning in SnapshotWarnings, got %+v", resErr.SnapshotWarnings)
		}

		// Subcase B: mid-import cancel rollback reports 1196.
		cCancel := make1196Conn()
		var cancelFlag atomic.Bool
		cCancel.execWithArgsFn = func(stmt driver.BoundStatement) (driver.ExecFact, bool, error) {
			if strings.HasPrefix(stmt.SQL, "INSERT INTO ") {
				cancelFlag.Store(true)
			}
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		resCancel, err := ImportTableData(context.Background(), cCancel, ImportDataOptions{
			Dialect:         dto.EngineMySQL,
			Database:        "app",
			Table:           "orders",
			FilePath:        csvPath,
			Format:          dto.DataFormatCSV,
			HasHeader:       true,
			ContinueOnError: true,
			CancelRequested: &cancelFlag,
			Mappings:        []dto.DataColumnMapping{{SourceColumn: "id", TargetColumn: "id"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resCancel.Status != dto.TransferStatusCanceled || !resCancel.RequireInspectDDL ||
			resCancel.UncommittedTxRolledBack || resCancel.TxRolledBackOnError {
			t.Fatalf("MySQL 1196 cancel rollback must set RequireInspectDDL=true and UncommittedTxRolledBack=false, got %+v", resCancel)
		}
		if len(resCancel.SnapshotWarnings) == 0 || !strings.Contains(resCancel.SnapshotWarnings[0], "1196") {
			t.Fatalf("expected 1196 warning in cancel SnapshotWarnings, got %+v", resCancel.SnapshotWarnings)
		}
	})

	// 12. Real SQLite UNIQUE ON CONFLICT IGNORE counts exact ExecFact.AffectedRows (excluding
	//     silently ignored duplicate rows) in BOTH batch (!ContinueOnError) and ContinueOnError modes.
	t.Run("sqlite_on_conflict_ignore_counts_exact_affected_rows", func(t *testing.T) {
		ctx := context.Background()
		dbPath := filepath.Join(dir, "sqlite_conflict_ignore.db")
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		conn, err := sqlitedrv.NewOpener().Open(ctx, driver.ResolvedConfig{
			ConnectionID: "sqlite-ignore-test",
			Engine:       dto.EngineSQLite,
			FilePath:     dbPath,
			Database:     "main",
		})
		if err != nil {
			t.Fatalf("open real sqlite: %v", err)
		}
		defer func() { _ = conn.Close() }()

		qExec := conn.(driver.QueryExecutor)
		if _, err := qExec.Exec(ctx, driver.BoundStatement{
			SQL: `CREATE TABLE dedup_items (id INTEGER PRIMARY KEY ON CONFLICT IGNORE, label TEXT NOT NULL)`,
		}); err != nil {
			t.Fatalf("create dedup_items: %v", err)
		}

		csvPath := filepath.Join(dir, "sqlite_ignore.csv")
		if err := os.WriteFile(csvPath, []byte("id,label\n1,a\n2,b\n1,dup_ignored\n3,c\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, cont := range []bool{false, true} {
			mode := "batch"
			if cont {
				mode = "continue_on_error"
			}
			if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: `DELETE FROM dedup_items`}); err != nil {
				t.Fatal(err)
			}
			res, err := ImportTableData(ctx, conn, ImportDataOptions{
				Dialect:         dto.EngineSQLite,
				Database:        "main",
				Table:           "dedup_items",
				FilePath:        csvPath,
				Format:          dto.DataFormatCSV,
				HasHeader:       true,
				ContinueOnError: cont,
				Mappings: []dto.DataColumnMapping{
					{SourceColumn: "id", TargetColumn: "id"},
					{SourceColumn: "label", TargetColumn: "label"},
				},
			})
			if err != nil {
				t.Fatalf("SQLite ON CONFLICT IGNORE (%s) failed: %v", mode, err)
			}
			if res.Status != dto.TransferStatusSucceeded || res.RowsImported != 3 || res.FailedRows != 0 {
				t.Fatalf("SQLite ON CONFLICT IGNORE (%s) must count exactly 3 inserted rows (not 4), got %+v", mode, res)
			}
			st, err := qExec.Query(ctx, driver.BoundStatement{SQL: `SELECT COUNT(*) FROM dedup_items`})
			if err != nil {
				t.Fatal(err)
			}
			row, ok, nErr := st.Next(nil)
			_ = st.Close()
			if nErr != nil || !ok || len(row) == 0 || row[0].Text != "3" {
				t.Fatalf("expected 3 persisted rows in dedup_items (%s), got row=%+v err=%v", mode, row, nErr)
			}
		}
	})
}

type exportOnlyDataConn struct {
	*mockTransferConn
}

type ctxRollbackMockConn struct {
	*mockDataConn
	rbErr        error
	ctxExecCalls atomic.Int32
	sawDeadline  atomic.Bool
	abortCalls   atomic.Int32
}

func (c *ctxRollbackMockConn) ExecWithContext(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.ctxExecCalls.Add(1)
	if _, ok := ctx.Deadline(); ok {
		c.sawDeadline.Store(true)
	}
	c.mu.Lock()
	c.executed = append(c.executed, stmt.SQL)
	c.mu.Unlock()
	if c.rbErr != nil {
		return driver.ExecFact{}, c.rbErr
	}
	return driver.ExecFact{}, nil
}

func (c *ctxRollbackMockConn) AbortInFlight() {
	c.abortCalls.Add(1)
}
