package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	oranet "github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// --- Minimal self-contained mock driver.Conn for internal/transfer unit & fault-injection tests ---

type mockTransferRowStream struct {
	cols     []dto.ColumnMeta
	rows     [][]dto.CellValue
	blobs    map[int]map[int][]byte // rowIdx -> colIdx -> raw bytes (delivered via registerBlob)
	idx      int
	nextErr  error
	errAtRow int // 1-based row index to inject nextErr
	onNext   func(rowIdx int)
	closed   bool
}

func (s *mockTransferRowStream) Columns() []dto.ColumnMeta { return s.cols }

func (s *mockTransferRowStream) Next(registerBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if s.errAtRow > 0 && s.idx+1 == s.errAtRow && s.nextErr != nil {
		return nil, false, s.nextErr
	}
	if s.idx >= len(s.rows) {
		return nil, false, nil
	}
	if s.onNext != nil {
		s.onNext(s.idx)
	}
	src := s.rows[s.idx]
	row := make([]dto.CellValue, len(src))
	copy(row, src)
	if colBlobs, ok := s.blobs[s.idx]; ok && registerBlob != nil {
		for colIdx, raw := range colBlobs {
			row[colIdx].StreamRef = registerBlob("application/octet-stream", "blob", raw)
		}
	}
	s.idx++
	return row, true, nil
}

func (s *mockTransferRowStream) Close() error {
	s.closed = true
	return nil
}

type mockTransferConn struct {
	mu           sync.Mutex
	dialect      dto.EngineType
	specs        map[string]*driver.ExportTableSpec
	streams      map[string]*mockTransferRowStream
	executed     []string
	execFn       func(sql string) (driver.ExecFact, bool, error) // returns fact, writeSent, err
	queryFn      func(sql string) (driver.RowStream, bool, error)
	txState      driver.ConnTxState
	txStateFn    func() (driver.ConnTxState, error)
	writeSent    bool
	abortedCount atomic.Int32
}

func newMockTransferConn(dialect dto.EngineType) *mockTransferConn {
	return &mockTransferConn{
		dialect: dialect,
		specs:   make(map[string]*driver.ExportTableSpec),
		streams: make(map[string]*mockTransferRowStream),
		txState: driver.ConnTxIdle,
	}
}

func (c *mockTransferConn) Ping(context.Context) error { return nil }
func (c *mockTransferConn) Close() error               { return nil }
func (c *mockTransferConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{DetectedType: c.dialect}, nil
}
func (c *mockTransferConn) Capabilities(string) dto.Capabilities { return dto.Capabilities{} }
func (c *mockTransferConn) Dialect() dto.EngineType              { return c.dialect }
func (c *mockTransferConn) WriteSent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeSent
}
func (c *mockTransferConn) WriteSentWithoutResponse() bool { return c.WriteSent() }
func (c *mockTransferConn) ResetWireTracker() {
	c.mu.Lock()
	c.writeSent = false
	c.mu.Unlock()
}
func (c *mockTransferConn) AbortInFlight() { c.abortedCount.Add(1) }

func (c *mockTransferConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		if pe.Code == "57014" {
			return &dto.AppError{Code: dto.ErrStatementCanceled, Message: pe.Message, SQLState: pe.Code}
		}
		return &dto.AppError{Code: dto.ErrSQLSyntax, Message: pe.Message, SQLState: pe.Code}
	}
	var me *mysqldrv.MySQLError
	if errors.As(err, &me) {
		if me.Number == 1317 {
			return &dto.AppError{Code: dto.ErrStatementCanceled, Message: me.Message}
		}
		return &dto.AppError{Code: dto.ErrSQLSyntax, Message: me.Message}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &dto.AppError{Code: dto.ErrSessionLost, Message: err.Error()}
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}

func (c *mockTransferConn) InspectTableForExport(_ context.Context, _, _, table string) (*driver.ExportTableSpec, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	spec, ok := c.specs[table]
	if !ok {
		return nil, dto.NewAppError(dto.ErrNotFound, "table not found: "+table, table)
	}
	return spec, nil
}

func (c *mockTransferConn) InspectTxState(_ context.Context) (driver.ConnTxState, error) {
	c.mu.Lock()
	fn := c.txStateFn
	st := c.txState
	c.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return st, nil
}

func (c *mockTransferConn) Exec(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.mu.Lock()
	c.executed = append(c.executed, stmt.SQL)
	fn := c.execFn
	c.mu.Unlock()
	if fn != nil {
		fact, ws, err := fn(stmt.SQL)
		c.mu.Lock()
		c.writeSent = ws
		c.mu.Unlock()
		return fact, err
	}
	upper := strings.ToUpper(strings.TrimSpace(stmt.SQL))
	c.mu.Lock()
	c.writeSent = true
	switch {
	case strings.HasPrefix(upper, "BEGIN") || strings.HasPrefix(upper, "START TRANSACTION") || strings.HasPrefix(upper, "SAVEPOINT"):
		c.txState = driver.ConnTxInTx
	case upper == "COMMIT" || strings.HasPrefix(upper, "ROLLBACK"):
		c.txState = driver.ConnTxIdle
	}
	c.mu.Unlock()
	return driver.ExecFact{AffectedRows: 1}, nil
}

func (c *mockTransferConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.mu.Lock()
	c.executed = append(c.executed, stmt.SQL)
	qfn := c.queryFn
	c.mu.Unlock()
	if qfn != nil {
		st, ws, err := qfn(stmt.SQL)
		c.mu.Lock()
		c.writeSent = ws
		c.mu.Unlock()
		return st, err
	}
	c.mu.Lock()
	c.writeSent = true
	for tbl, st := range c.streams {
		if strings.Contains(stmt.SQL, tbl) {
			c.mu.Unlock()
			return st, nil
		}
	}
	c.mu.Unlock()
	return &mockTransferRowStream{}, nil
}

func TestFormatCellLiteralAllDialects(t *testing.T) {
	col := dto.ColumnMeta{Name: "c"}

	// NULL
	for _, d := range []dto.EngineType{dto.EngineMySQL, dto.EngineMariaDB, dto.EnginePostgres, dto.EngineSQLite} {
		got, err := FormatCellLiteral(d, dto.CellValue{Kind: dto.KindNull}, col, nil)
		if err != nil || got != "NULL" {
			t.Fatalf("%s NULL = (%q, %v)", d, got, err)
		}
	}

	// Bool
	if got, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindBool, Text: "t"}, col, nil); err != nil || got != "TRUE" {
		t.Fatalf("PG bool true = (%q, %v)", got, err)
	}
	if got, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindBool, Text: "f"}, col, nil); err != nil || got != "FALSE" {
		t.Fatalf("PG bool false = (%q, %v)", got, err)
	}
	if got, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindBool, Text: "true"}, col, nil); err != nil || got != "1" {
		t.Fatalf("MySQL bool true = (%q, %v)", got, err)
	}
	if got, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindBool, Text: "0"}, col, nil); err != nil || got != "0" {
		t.Fatalf("SQLite bool false = (%q, %v)", got, err)
	}

	// Lossless BIGINT & DECIMAL (no float64 rounding)
	if got, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindBigInt, Text: "9007199254740993"}, col, nil); err != nil || got != "9007199254740993" {
		t.Fatalf("BIGINT = (%q, %v)", got, err)
	}
	if got, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindDecimal, Text: "12345678901234567890.1234567890"}, col, nil); err != nil || got != "12345678901234567890.1234567890" {
		t.Fatalf("DECIMAL = (%q, %v)", got, err)
	}
	// PG special float 'NaN' quoted
	if got, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindFloat, Text: "NaN"}, col, nil); err != nil || got != "'NaN'" {
		t.Fatalf("PG NaN = (%q, %v)", got, err)
	}

	// SQLite StorageClass == "text" ALWAYS single-quoted (preserves leading zeros & text dates)
	if got, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindInt, Text: "00123", StorageClass: "text"}, col, nil); err != nil || got != "'00123'" {
		t.Fatalf("SQLite text storageClass = (%q, %v)", got, err)
	}

	// Binary: 0-byte & full BLOB via StreamRef
	if got, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindBinary, Text: "0x", ByteLength: 0}, col, nil); err != nil || got != "X''" {
		t.Fatalf("MySQL 0-byte binary = (%q, %v)", got, err)
	}
	if got, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindBinary, Text: "0x", ByteLength: 0}, col, nil); err != nil || got != `E'\\x'` {
		t.Fatalf("PG 0-byte binary = (%q, %v)", got, err)
	}
	bigBlob := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 40)
	blobs := map[string][]byte{"b1": bigBlob}
	gotMyBin, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindBinary, Text: "0xDEAD...", Truncated: true, ByteLength: int64(len(bigBlob)), StreamRef: "b1"}, col, blobs)
	if err != nil || !strings.HasPrefix(gotMyBin, "X'DEADBEEF") || len(gotMyBin) != 3+len(bigBlob)*2 {
		t.Fatalf("MySQL full blob failed: len=%d err=%v", len(gotMyBin), err)
	}
	gotPGBin, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindBinary, Text: "0xDEAD...", Truncated: true, ByteLength: int64(len(bigBlob)), StreamRef: "b1"}, col, blobs)
	if err != nil || !strings.HasPrefix(gotPGBin, "decode('deadbeef") || !strings.HasSuffix(gotPGBin, "', 'hex')") {
		t.Fatalf("PG full blob failed: %q err=%v", gotPGBin, err)
	}

	// Truncated without StreamRef MUST fail closed!
	if _, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindString, Text: "trunc", Truncated: true}, col, nil); err == nil {
		t.Fatal("truncated cell without StreamRef must fail closed")
	}

	// Long text > 64 KiB via StreamRef
	longText := strings.Repeat("你好world", 12000)
	longBlobs := map[string][]byte{"t1": []byte(longText)}
	gotLong, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindString, Text: "prefix", Truncated: true, ByteLength: int64(len(longText)), StreamRef: "t1"}, col, longBlobs)
	if err != nil || gotLong != "'"+longText+"'" {
		t.Fatalf("long text round-trip failed: len=%d want=%d err=%v", len(gotLong), len(longText)+2, err)
	}

	// MySQL NO_BACKSLASH_ESCAPES-independent strings
	if got, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindString, Text: "it's ok"}, col, nil); err != nil || got != "'it''s ok'" {
		t.Fatalf("MySQL plain string = (%q, %v)", got, err)
	}
	bsText := "a\\b\n'c\\\\d"
	gotBS, err := FormatCellLiteral(dto.EngineMySQL, dto.CellValue{Kind: dto.KindString, Text: bsText}, col, nil)
	if err != nil || !strings.HasPrefix(gotBS, "CONVERT(X'") || !strings.HasSuffix(gotBS, "' USING utf8mb4)") {
		t.Fatalf("MySQL backslash/newline string must use CONVERT(X'...' USING utf8mb4), got %q err=%v", gotBS, err)
	}

	// PG control-char and backslash escape strings (lossless even under standard_conforming_strings=off)
	gotPGCtrl, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindString, Text: bsText}, col, nil)
	if err != nil || gotPGCtrl != `E'a\\b\n''c\\\\d'` {
		t.Fatalf("PG control string = (%q, %v)", gotPGCtrl, err)
	}
	gotPGSlash, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindString, Text: `dir\sub`}, col, nil)
	if err != nil || gotPGSlash != `E'dir\\sub'` {
		t.Fatalf("PG backslash-only string must use E'...' escape literal, got (%q, %v)", gotPGSlash, err)
	}

	// SQLite control-char char(...) concatenation (short) vs balanced O(log N) concat tree (long)
	// so restore is encoding-independent across UTF-8 and UTF-16 and stays under SQLITE_MAX_EXPR_DEPTH.
	gotSQLiteCtrl, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindString, Text: "a'b\r\nc", StorageClass: "text"}, col, nil)
	if err != nil || gotSQLiteCtrl != `'a''b' || char(13,10) || 'c'` {
		t.Fatalf("SQLite control string = (%q, %v)", gotSQLiteCtrl, err)
	}
	manyLines := strings.Repeat("line\r\n", 100)
	gotSQLiteMany, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindString, Text: manyLines, StorageClass: "text"}, col, nil)
	if err != nil || !strings.HasPrefix(gotSQLiteMany, "(") || strings.Contains(gotSQLiteMany, "CAST(X'") || !strings.Contains(gotSQLiteMany, "char(13,10)") {
		t.Fatalf("SQLite many-line string must use UTF-8/UTF-16-safe balanced concat tree, got %q err=%v", gotSQLiteMany, err)
	}
	manyNul := strings.Repeat("a\x00", 50)
	gotSQLiteNul, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindString, Text: manyNul, StorageClass: "text"}, col, nil)
	if err != nil || !strings.HasPrefix(gotSQLiteNul, "(") || !strings.Contains(gotSQLiteNul, "char(0)") {
		t.Fatalf("SQLite many-NUL string must use balanced concat tree preserving char(0), got %q err=%v", gotSQLiteNul, err)
	}

	// Emitted export table identifiers: unqualified for MySQL/MariaDB/SQLite, schema-qualified for PG.
	if got := ExportTableIdent(dto.EngineMySQL, "", "orders"); got != "`orders`" {
		t.Fatalf("MySQL ExportTableIdent = %q", got)
	}
	if got := ExportTableIdent(dto.EnginePostgres, "app", "orders"); got != `"app"."orders"` {
		t.Fatalf("PG ExportTableIdent = %q", got)
	}
	if got := ExportTableIdent(dto.EngineSQLite, "", "orders"); got != `"orders"` {
		t.Fatalf("SQLite ExportTableIdent = %q", got)
	}
}

func TestExportPlanTopoSortCyclesExternalParentsAndValidation(t *testing.T) {
	// IncludeDropTable without IncludeDDL rejected
	if _, _, _, err := ValidateExportArgs(dto.EnginePostgres, []string{"t"}, false, true, true, 0, 0); err == nil || err.Code != dto.ErrInvalidArgument {
		t.Fatalf("IncludeDropTable without IncludeDDL must fail with ErrInvalidArgument, got %v", err)
	}
	// Oracle export args accepted; empty Oracle owner rejected in InspectExportPlan; non-empty owner works with identity warning.
	if _, _, _, err := ValidateExportArgs(dto.EngineOracle, []string{"ORDERS"}, true, true, false, 0, 0); err != nil {
		t.Fatalf("Oracle ValidateExportArgs must succeed, got %v", err)
	}
	oraConn := newMockTransferConn(dto.EngineOracle)
	oraConn.specs["ORDERS"] = &driver.ExportTableSpec{
		Schema: "APP", Table: "ORDERS", IsTransactional: true,
		Columns: []driver.ExportColumnSpec{{Name: "ID", Kind: dto.KindInt, IdentityKind: "always"}},
	}
	if _, err := InspectExportPlan(context.Background(), oraConn, dto.EngineOracle, "FREEPDB1", "", []string{"ORDERS"}, true, true); err == nil {
		t.Fatal("Oracle InspectExportPlan without owner must fail")
	} else {
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("Oracle InspectExportPlan without owner must return ErrInvalidArgument, got %v", err)
		}
	}
	oraPlan, err := InspectExportPlan(context.Background(), oraConn, dto.EngineOracle, "FREEPDB1", "APP", []string{"ORDERS"}, true, true)
	if err != nil || !oraPlan.CanExport || len(oraPlan.SnapshotWarnings) == 0 {
		t.Fatalf("Oracle InspectExportPlan with owner + identity expected CanExport=true + identity warning, got plan=%+v err=%v", oraPlan, err)
	}

	// Topo order [child, parent] -> [parent, child] + missing parent + cross-schema parent + warnings
	conn := newMockTransferConn(dto.EnginePostgres)
	conn.specs["parent"] = &driver.ExportTableSpec{
		Schema: "app", Table: "parent", StorageEngine: "heap", IsTransactional: true,
		PostDataSequences: []driver.ExportSequenceSpec{{Schema: "app", Name: "parent_id_seq", LastValue: 100, IsCalled: true}},
	}
	conn.specs["child"] = &driver.ExportTableSpec{
		Schema: "app", Table: "child", StorageEngine: "heap", IsTransactional: true,
		ForeignKeyParents: []string{"parent", "missing_parent"},
		ExternalFKParents: []string{`"other"."ref_tbl"`},
	}
	plan, err := InspectExportPlan(context.Background(), conn, dto.EnginePostgres, "db1", "app", []string{"child", "parent"}, true, true)
	if err != nil || !plan.CanExport {
		t.Fatalf("InspectExportPlan failed: plan=%+v err=%v", plan, err)
	}
	if len(plan.Specs) != 2 || plan.Specs[0].Table != "parent" || plan.Specs[1].Table != "child" {
		t.Fatalf("expected topo order [parent, child], got %+v", plan.Specs)
	}
	if !slices.Equal(plan.ExternalFKParents, []string{"missing_parent"}) ||
		!slices.Equal(plan.CrossSchemaFKParents, []string{`"other"."ref_tbl"`}) ||
		len(plan.SnapshotWarnings) == 0 {
		t.Fatalf("unexpected FK parents / warnings: %+v", plan)
	}

	// Multi-table FK cycle A <-> B blocked
	cycConn := newMockTransferConn(dto.EngineMySQL)
	cycConn.specs["a"] = &driver.ExportTableSpec{Database: "d", Table: "a", StorageEngine: "MyISAM", IsTransactional: false, ForeignKeyParents: []string{"b"}}
	cycConn.specs["b"] = &driver.ExportTableSpec{Database: "d", Table: "b", StorageEngine: "InnoDB", IsTransactional: true, ForeignKeyParents: []string{"a"}}
	cycPlan, err := InspectExportPlan(context.Background(), cycConn, dto.EngineMySQL, "d", "", []string{"a", "b"}, true, true)
	if err != nil || cycPlan.CanExport || len(cycPlan.UnsupportedObjects) != 2 || len(cycPlan.SnapshotWarnings) == 0 {
		t.Fatalf("expected cycle rejection + MyISAM snapshot warning, got plan=%+v err=%v", cycPlan, err)
	}

	// Self-referencing FK blocked with IncludeData=true, allowed with IncludeData=false
	selfConn := newMockTransferConn(dto.EnginePostgres)
	selfConn.specs["nodes"] = &driver.ExportTableSpec{Schema: "public", Table: "nodes", IsTransactional: true, ForeignKeyParents: []string{"nodes"}}
	pData, err := InspectExportPlan(context.Background(), selfConn, dto.EnginePostgres, "d", "public", []string{"nodes"}, true, true)
	if err != nil || pData.CanExport {
		t.Fatalf("self-FK with data must block export, got %+v err=%v", pData, err)
	}
	pDDLOnly, err := InspectExportPlan(context.Background(), selfConn, dto.EnginePostgres, "d", "public", []string{"nodes"}, true, false)
	if err != nil || !pDDLOnly.CanExport {
		t.Fatalf("self-FK DDL-only should be allowed, got %+v err=%v", pDDLOnly, err)
	}
}

func TestExportTablesSQL4PhasesBatchingOversizeAndTempCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	outPath := filepath.Join(tmpDir, "dump.sql")

	// Pre-populate original target file to verify cancel/error NEVER overwrites it.
	const originalContent = "-- original preserved content\n"
	if err := os.WriteFile(outPath, []byte(originalContent), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := newMockTransferConn(dto.EnginePostgres)
	conn.specs["parent"] = &driver.ExportTableSpec{
		Database: "d", Schema: "app", Table: "parent", StorageEngine: "heap", IsTransactional: true,
		PreTableSequences:  []driver.ExportSequenceSpec{{Schema: "app", Name: "parent_serial_seq", CreateSQL: `CREATE SEQUENCE "app"."parent_serial_seq";`}},
		CreateTableSQL:     `CREATE TABLE "app"."parent" ("id" BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, "val" TEXT, "gen" TEXT GENERATED ALWAYS AS ("val" || '!') STORED)`,
		PostTableAlterSeqs: []string{`ALTER SEQUENCE "app"."parent_serial_seq" OWNED BY "app"."parent"."id";`},
		StandaloneIndexes:  []string{`CREATE UNIQUE INDEX idx_parent_val ON "app"."parent" ("val");`},
		PostDataSequences:  []driver.ExportSequenceSpec{{Schema: "app", Name: "parent_id_seq", IsIdentity: true, LastValue: 100, IsCalled: true}},
		Columns: []driver.ExportColumnSpec{
			{Name: "id", Kind: dto.KindBigInt, IdentityKind: "always"},
			{Name: "val", Kind: dto.KindString},
			{Name: "gen", Kind: dto.KindString, IsGenerated: true},
		},
	}
	conn.specs["child"] = &driver.ExportTableSpec{
		Database: "d", Schema: "app", Table: "child", StorageEngine: "heap", IsTransactional: true,
		CreateTableSQL:    `CREATE TABLE "app"."child" ("cid" INT PRIMARY KEY, "pid" BIGINT REFERENCES "app"."parent"("id"))`,
		ForeignKeyParents: []string{"parent"},
		Columns: []driver.ExportColumnSpec{
			{Name: "cid", Kind: dto.KindInt},
			{Name: "pid", Kind: dto.KindBigInt},
		},
	}
	conn.streams["parent"] = &mockTransferRowStream{
		cols: []dto.ColumnMeta{{Name: "id", Kind: dto.KindBigInt}, {Name: "val", Kind: dto.KindString}},
		rows: [][]dto.CellValue{
			{{Kind: dto.KindBigInt, Text: "10"}, {Kind: dto.KindString, Text: "a"}},
			{{Kind: dto.KindBigInt, Text: "42"}, {Kind: dto.KindString, Text: "b"}},
			{{Kind: dto.KindBigInt, Text: "43"}, {Kind: dto.KindString, Text: "c"}},
		},
	}
	conn.streams["child"] = &mockTransferRowStream{
		cols: []dto.ColumnMeta{{Name: "cid", Kind: dto.KindInt}, {Name: "pid", Kind: dto.KindBigInt}},
		rows: [][]dto.CellValue{
			{{Kind: dto.KindInt, Text: "1"}, {Kind: dto.KindBigInt, Text: "10"}},
		},
	}

	// 1. Full 4-phase export with BatchRows=2 -> splits parent into 2 INSERT statements.
	res, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
		TaskID: "t1", Dialect: dto.EnginePostgres, Database: "d", Schema: "app",
		Tables: []string{"child", "parent"}, FilePath: outPath,
		IncludeDDL: true, IncludeData: true, IncludeDropTable: true, BatchRows: 2,
	})
	if err != nil || res.Status != dto.TransferStatusSucceeded || res.TablesExported != 2 || res.RowsExported != 4 {
		t.Fatalf("ExportTablesSQL failed: res=%+v err=%v", res, err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	sqlOut := string(raw)
	// Verify 4-phase ordering: DROP child before DROP parent -> CREATE parent + StandaloneIndex before CREATE child -> INSERT parent OVERRIDING SYSTEM VALUE (skipping gen) before INSERT child -> setval(..., 100, true).
	idxDropChild := strings.Index(sqlOut, `DROP TABLE IF EXISTS "app"."child";`)
	idxDropParent := strings.Index(sqlOut, `DROP TABLE IF EXISTS "app"."parent";`)
	idxPreSeq := strings.Index(sqlOut, `CREATE SEQUENCE "app"."parent_serial_seq";`)
	idxCreateParent := strings.Index(sqlOut, `CREATE TABLE "app"."parent"`)
	idxStandIdx := strings.Index(sqlOut, `CREATE UNIQUE INDEX idx_parent_val`)
	idxCreateChild := strings.Index(sqlOut, `CREATE TABLE "app"."child"`)
	idxInsParent := strings.Index(sqlOut, `INSERT INTO "app"."parent" ("id", "val") OVERRIDING SYSTEM VALUE VALUES`)
	idxInsChild := strings.Index(sqlOut, `INSERT INTO "app"."child" ("cid", "pid") VALUES`)
	idxSetval := strings.Index(sqlOut, `SELECT pg_catalog.setval('"app"."parent_id_seq"', 100, true);`)
	if !(idxDropChild >= 0 && idxDropChild < idxDropParent && idxDropParent < idxPreSeq &&
		idxPreSeq < idxCreateParent && idxCreateParent < idxStandIdx && idxStandIdx < idxCreateChild &&
		idxCreateChild < idxInsParent && idxInsParent < idxInsChild && idxInsChild < idxSetval) {
		t.Fatalf("unexpected 4-phase ordering in exported SQL:\n%s", sqlOut)
	}
	if strings.Count(sqlOut, `INSERT INTO "app"."parent"`) != 2 {
		t.Fatalf("expected BatchRows=2 to split 3 parent rows into 2 INSERTs, got:\n%s", sqlOut)
	}
	// Verify snapshot tx used REPEATABLE READ READ ONLY.
	if len(conn.executed) == 0 || !strings.Contains(conn.executed[0], "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY") {
		t.Fatalf("expected PG REPEATABLE READ READ ONLY snapshot, executed=%v", conn.executed)
	}

	// 2. Data-only export omits setval but preserves OVERRIDING SYSTEM VALUE.
	dataOnlyPath := filepath.Join(tmpDir, "data_only.sql")
	conn.streams["parent"].idx = 0
	resData, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
		TaskID: "t-data", Dialect: dto.EnginePostgres, Database: "d", Schema: "app",
		Tables: []string{"parent"}, FilePath: dataOnlyPath, IncludeDDL: false, IncludeData: true,
	})
	if err != nil || resData.Status != dto.TransferStatusSucceeded {
		t.Fatalf("data-only export failed: res=%+v err=%v", resData, err)
	}
	dataSQL, _ := os.ReadFile(dataOnlyPath)
	if strings.Contains(string(dataSQL), "setval") || !strings.Contains(string(dataSQL), "OVERRIDING SYSTEM VALUE") {
		t.Fatalf("data-only export must omit setval and keep OVERRIDING SYSTEM VALUE:\n%s", string(dataSQL))
	}

	// 3. Cancel mid-export cleans up temp file and preserves original target file!
	if err := os.WriteFile(outPath, []byte(originalContent), 0o600); err != nil {
		t.Fatal(err)
	}
	var cancelFlag atomic.Bool
	conn.streams["parent"] = &mockTransferRowStream{
		cols: []dto.ColumnMeta{{Name: "id", Kind: dto.KindBigInt}, {Name: "val", Kind: dto.KindString}},
		rows: [][]dto.CellValue{
			{{Kind: dto.KindBigInt, Text: "1"}, {Kind: dto.KindString, Text: "a"}},
			{{Kind: dto.KindBigInt, Text: "2"}, {Kind: dto.KindString, Text: "b"}},
		},
		onNext: func(rowIdx int) {
			if rowIdx == 1 {
				cancelFlag.Store(true)
			}
		},
	}
	resCancel, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
		TaskID: "t-cancel", Dialect: dto.EnginePostgres, Database: "d", Schema: "app",
		Tables: []string{"parent"}, FilePath: outPath, IncludeDDL: true, IncludeData: true,
		CancelRequested: &cancelFlag,
	})
	if err != nil || resCancel.Status != dto.TransferStatusCanceled {
		t.Fatalf("canceled export expected Status=canceled, got res=%+v err=%v", resCancel, err)
	}
	preserved, _ := os.ReadFile(outPath)
	if string(preserved) != originalContent {
		t.Fatalf("original file must remain intact after cancel, got %q", string(preserved))
	}
	entries, _ := os.ReadDir(tmpDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hesper-export-") {
			t.Fatalf("temp file leaked after cancel: %s", e.Name())
		}
	}

	// 4. Single row exceeding ImportMaxStmtBytes (64 MiB) fails with ErrStatementTooLarge naming table and preserves original file.
	hugeText := bytes.Repeat([]byte("A"), ImportMaxStmtBytes+128)
	conn.streams["parent"] = &mockTransferRowStream{
		cols:  []dto.ColumnMeta{{Name: "id", Kind: dto.KindBigInt}, {Name: "val", Kind: dto.KindString}},
		rows:  [][]dto.CellValue{{{Kind: dto.KindBigInt, Text: "1"}, {Kind: dto.KindString, Text: "A", Truncated: true, ByteLength: int64(len(hugeText))}}},
		blobs: map[int]map[int][]byte{0: {1: hugeText}},
	}
	_, err = ExportTablesSQL(context.Background(), conn, ExportOptions{
		TaskID: "t-big", Dialect: dto.EnginePostgres, Database: "d", Schema: "app",
		Tables: []string{"parent"}, FilePath: outPath, IncludeDDL: false, IncludeData: true,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrStatementTooLarge || !strings.Contains(ae.Message, "parent") {
		t.Fatalf("oversize row must fail with ErrStatementTooLarge naming table, got %v", err)
	}
	preserved2, _ := os.ReadFile(outPath)
	if string(preserved2) != originalContent {
		t.Fatalf("original file must remain intact after oversize failure")
	}
}

func TestImportSQLFileGuardsTransactionsAndOutcomeUnknown(t *testing.T) {
	tmpDir := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. First-statement SET autocommit=0 and XA START rejected BEFORE sending to DB (line 1).
	for _, tc := range []struct {
		name    string
		dialect dto.EngineType
		sql     string
	}{
		{"mysql_autocommit", dto.EngineMySQL, "SET autocommit = 0;\nINSERT INTO t VALUES (1);"},
		{"mysql_exec_comment_autocommit", dto.EngineMySQL, "/*!50000 SET SESSION autocommit = OFF */;\nINSERT INTO t VALUES (1);"},
		{"mysql_xa", dto.EngineMySQL, "XA START 'x1';\nINSERT INTO t VALUES (1);"},
		{"pg_prepare_tx", dto.EnginePostgres, "PREPARE TRANSACTION 'g1';\nINSERT INTO t VALUES (1);"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newMockTransferConn(tc.dialect)
			res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
				TaskID: tc.name, Dialect: tc.dialect, FilePath: writeFile(tc.name+".sql", tc.sql),
			})
			if err != nil || res.Status != dto.TransferStatusFailed || len(res.Errors) != 1 ||
				res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 1 {
				t.Fatalf("expected ErrUnsupported at line 1, got res=%+v err=%v", res, err)
			}
			var wantExecuted []string
			if tc.dialect == dto.EngineMySQL || tc.dialect == dto.EngineMariaDB {
				wantExecuted = []string{"SET SESSION autocommit = 1"}
			}
			if !slices.Equal(conn.executed, wantExecuted) {
				t.Fatalf("unexpected executed statements (blocked statement must never reach DB): got=%v want=%v", conn.executed, wantExecuted)
			}
		})
	}

	// 2. MySQL explicit tx: CREATE TEMPORARY TABLE allowed & keeps inTx, plain CREATE TABLE pre-rejected + rollback!
	t.Run("mysql_explicit_tx_temp_vs_plain_ddl", func(t *testing.T) {
		conn := newMockTransferConn(dto.EngineMySQL)
		script := "BEGIN;\nINSERT INTO t VALUES (1);\nCREATE TEMPORARY TABLE tmp_x (v INT);\nCREATE TABLE plain_ddl (v INT);\nCOMMIT;\n"
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "my-tx", Dialect: dto.EngineMySQL, FilePath: writeFile("my_tx.sql", script), ContinueOnError: true,
		})
		if err != nil || res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError || len(res.Errors) != 1 ||
			res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 4 || res.Errors[0].Outcome != dto.StepRolledBack {
			t.Fatalf("unexpected MySQL explicit-tx result: res=%+v err=%v", res, err)
		}
		if !slices.Contains(conn.executed, "CREATE TEMPORARY TABLE tmp_x (v INT)") {
			t.Fatalf("CREATE TEMPORARY TABLE must be allowed in explicit tx: %v", conn.executed)
		}
		if slices.Contains(conn.executed, "CREATE TABLE plain_ddl (v INT)") {
			t.Fatalf("plain CREATE TABLE must be rejected BEFORE sending: %v", conn.executed)
		}
		if !slices.Contains(conn.executed, "ROLLBACK AND NO CHAIN NO RELEASE") {
			t.Fatalf("active tx must be rolled back with ROLLBACK AND NO CHAIN NO RELEASE after pre-rejection: %v", conn.executed)
		}
	})

	// 3. MariaDB error inside explicit tx where @@in_transaction already became 0 MUST STILL halt (ignore ContinueOnError).
	t.Run("mariadb_in_tx_error_halts_even_if_after_idle", func(t *testing.T) {
		conn := newMockTransferConn(dto.EngineMariaDB)
		conn.execFn = func(sql string) (driver.ExecFact, bool, error) {
			switch {
			case sql == "BEGIN":
				conn.txState = driver.ConnTxInTx
				return driver.ExecFact{}, true, nil
			case strings.Contains(sql, "bad_int"):
				// Simulate MariaDB deadlock/server-aborted tx clearing @@in_transaction to 0.
				conn.txState = driver.ConnTxIdle
				return driver.ExecFact{}, true, &mysqldrv.MySQLError{Number: 1213, Message: "Deadlock found"}
			default:
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
		}
		script := "BEGIN;\nINSERT INTO t VALUES (1);\nINSERT INTO t VALUES ('bad_int');\nINSERT INTO t VALUES (999);\nCOMMIT;\n"
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "maria-dl", Dialect: dto.EngineMariaDB, FilePath: writeFile("maria_dl.sql", script), ContinueOnError: true,
		})
		if err != nil || res.Status != dto.TransferStatusFailed {
			t.Fatalf("MariaDB error in explicit tx must halt immediately: res=%+v err=%v", res, err)
		}
		if slices.Contains(conn.executed, "INSERT INTO t VALUES (999)") {
			t.Fatalf("must NOT continue after error inside explicit tx: %v", conn.executed)
		}
	})

	// 4. COMMIT and SELECT pg_catalog.setval(...) partial-response disconnect -> outcome_unknown (PRIORITY > canceled!).
	for _, tc := range []struct {
		name      string
		sql       string
		wantLine  int
		wantIndex int
	}{
		{"commit_drop", "BEGIN;\nINSERT INTO t VALUES (1);\nCOMMIT;\n", 3, 3},
		{"setval_drop", "INSERT INTO t VALUES (1);\nSELECT pg_catalog.setval('\"app\".\"seq\"', 100, true);\n", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancelFlag atomic.Bool
			conn := newMockTransferConn(dto.EnginePostgres)
			conn.execFn = func(sql string) (driver.ExecFact, bool, error) {
				if strings.EqualFold(strings.TrimSpace(sql), "COMMIT") {
					cancelFlag.Store(true) // concurrent cancel must NOT downgrade outcome_unknown to canceled!
					return driver.ExecFact{}, true, io.ErrUnexpectedEOF
				}
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
			conn.queryFn = func(sql string) (driver.RowStream, bool, error) {
				if strings.Contains(sql, "setval") {
					cancelFlag.Store(true)
					return &mockTransferRowStream{nextErr: io.ErrUnexpectedEOF, errAtRow: 1}, true, nil
				}
				return &mockTransferRowStream{}, true, nil
			}
			res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
				TaskID: tc.name, Dialect: dto.EnginePostgres, FilePath: writeFile(tc.name+".sql", tc.sql),
				CancelRequested: &cancelFlag,
			})
			if err != nil || res.Status != dto.TransferStatusOutcomeUnknown || !res.RequireInspectDDL ||
				res.UnknownStmtIndex != tc.wantIndex || res.UnknownStmtLine != tc.wantLine {
				t.Fatalf("expected outcome_unknown (priority > canceled) at idx=%d line=%d, got res=%+v err=%v",
					tc.wantIndex, tc.wantLine, res, err)
			}
		})
	}

	// 5. EOF with open uncommitted tx rolls back (NEVER commits) and sets UncommittedTxRolledBack=true + Status=failed.
	t.Run("eof_uncommitted_tx_rollback", func(t *testing.T) {
		conn := newMockTransferConn(dto.EnginePostgres)
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "eof-tx", Dialect: dto.EnginePostgres, FilePath: writeFile("eof.sql", "BEGIN;\nINSERT INTO t VALUES (1);\n"),
		})
		if err != nil || res.Status != dto.TransferStatusFailed || !res.UncommittedTxRolledBack {
			t.Fatalf("expected EOF uncommitted rollback + failed, got res=%+v err=%v", res, err)
		}
		if slices.Contains(conn.executed, "COMMIT") || !slices.Contains(conn.executed, "ROLLBACK") {
			t.Fatalf("EOF open tx must ROLLBACK and never COMMIT: %v", conn.executed)
		}
	})

	// 6. ContinueOnError outside explicit tx caps Errors at 200 while reporting full FailedStmts and partial_failed.
	t.Run("continue_on_error_cap_200", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("INSERT INTO t VALUES (0);\n")
		for i := 1; i <= 205; i++ {
			fmt.Fprintf(&sb, "INSERT INTO bad VALUES (%d);\n", i)
		}
		conn := newMockTransferConn(dto.EnginePostgres)
		conn.execFn = func(sql string) (driver.ExecFact, bool, error) {
			if strings.Contains(sql, "INSERT INTO bad") {
				return driver.ExecFact{}, true, &pgconn.PgError{Code: "23505", Message: "duplicate key"}
			}
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "cap-200", Dialect: dto.EnginePostgres, FilePath: writeFile("cap200.sql", sb.String()), ContinueOnError: true,
		})
		if err != nil || res.Status != dto.TransferStatusPartialFailed || res.ExecutedSucceededStmts != 1 ||
			res.FailedStmts != 205 || len(res.Errors) != ImportMaxErrorDetails {
			t.Fatalf("expected partial_failed with 205 failed / 200 capped details, got res=%+v err=%v", res, err)
		}
	})

	// 7. COPY FROM stdin and psql metacommand rejected at exact line number.
	t.Run("copy_from_stdin_and_psql_metacommand", func(t *testing.T) {
		conn := newMockTransferConn(dto.EnginePostgres)
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "copy", Dialect: dto.EnginePostgres, FilePath: writeFile("copy.sql", "SELECT 1;\nCOPY t FROM stdin;\n1\n\\.\n"),
		})
		if err != nil || res.Status != dto.TransferStatusFailed || len(res.Errors) != 1 ||
			res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 2 {
			t.Fatalf("expected COPY FROM stdin ErrUnsupported at line 2, got res=%+v err=%v", res, err)
		}

		resMeta, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "psql", Dialect: dto.EnginePostgres, FilePath: writeFile("psql.sql", "SELECT 1;\n\\connect other_db\n"),
		})
		if err != nil || resMeta.Status != dto.TransferStatusFailed || len(resMeta.Errors) != 1 ||
			resMeta.Errors[0].ErrorCode != dto.ErrUnsupported || resMeta.Errors[0].Line != 2 {
			t.Fatalf("expected \\connect ErrUnsupported at line 2, got res=%+v err=%v", resMeta, err)
		}
	})

	// 8. ReadBoundedSQLPreview strips UTF-8 BOM, computes file identity, preserves inner valid text on invalid byte, and caps at 20 lines / 8 KiB.
	var previewContent strings.Builder
	previewContent.WriteString("\xEF\xBB\xBF")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&previewContent, "-- line %d\n", i)
	}
	pPath := writeFile("bom_preview.sql", previewContent.String())
	prev, err := ReadBoundedSQLPreview(pPath, PreviewMaxBytes, PreviewMaxLines)
	if err != nil || !prev.Truncated || prev.FileSizeBytes <= 0 || prev.FileModTimeNs == "" || len(prev.FileHeadSHA256) != 64 ||
		strings.HasPrefix(prev.PreviewText, "\xEF\xBB\xBF") || len(strings.Split(prev.PreviewText, "\n")) != 20 {
		t.Fatalf("unexpected ReadBoundedSQLPreview result: %+v err=%v", prev, err)
	}
	// Invalid inner byte followed by valid ASCII truncated mid-UTF8 rune must NOT strip back to the earlier invalid byte!
	mixedBytes := append([]byte{'a', 0xFF, 'b', 'c', 'd'}, []byte("中")...) // len = 8, cut at 7 splits 3-byte '中'
	mixedPath := filepath.Join(tmpDir, "mixed_utf8.sql")
	if err := os.WriteFile(mixedPath, mixedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	mixedPrev, err := ReadBoundedSQLPreview(mixedPath, 7, 20)
	if err != nil || !mixedPrev.Truncated || mixedPrev.PreviewText != "a\uFFFDbcd" {
		t.Fatalf("expected inner invalid byte replaced with U+FFFD while preserving trailing 'bcd', got %+v err=%v", mixedPrev, err)
	}
}

func TestRound1Hardening_LocksAutoZeroTriggerModeGeneratedCommitGateExplainAnalyseAndFileBinding(t *testing.T) {
	tmp := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. PG LOCK TABLE ... IN ACCESS SHARE MODE + backslash sequence name E'...' + spec.Warnings surfaced.
	t.Run("pg_access_share_lock_and_backslash_setval", func(t *testing.T) {
		conn := newMockTransferConn(dto.EnginePostgres)
		conn.specs["t_b"] = &driver.ExportTableSpec{
			Database: "app", Schema: "s\\1", Table: "t_b", IsTransactional: true,
			CreateTableSQL: `CREATE TABLE "s\1"."t_b" (id INT PRIMARY KEY);`,
			Columns:        []driver.ExportColumnSpec{{Name: "id", Kind: dto.KindInt}},
			PostDataSequences: []driver.ExportSequenceSpec{{
				Schema: "s\\1", Name: "t_b_id_seq", LastValue: 50, IsCalled: true,
			}},
			Warnings: []string{"custom warning"},
		}
		conn.specs["t_a"] = &driver.ExportTableSpec{
			Database: "app", Schema: "s\\1", Table: "t_a", IsTransactional: true,
			CreateTableSQL: `CREATE TABLE "s\1"."t_a" (id INT PRIMARY KEY);`,
			Columns:        []driver.ExportColumnSpec{{Name: "id", Kind: dto.KindInt}},
		}
		outPath := filepath.Join(tmp, "pg_lock.sql")
		res, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
			TaskID: "pg-lock", Dialect: dto.EnginePostgres, Database: "app", Schema: "s\\1",
			Tables: []string{"t_b", "t_a"}, FilePath: outPath, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || res.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ExportTablesSQL PG lock: res=%+v err=%v", res, err)
		}
		if !slices.Contains(conn.executed, `LOCK TABLE "s\1"."t_a" IN ACCESS SHARE MODE`) ||
			!slices.Contains(conn.executed, `LOCK TABLE "s\1"."t_b" IN ACCESS SHARE MODE`) {
			t.Fatalf("expected deterministic LOCK TABLE ... IN ACCESS SHARE MODE, executed=%v", conn.executed)
		}
		if !slices.Contains(res.SnapshotWarnings, "custom warning") {
			t.Fatalf("expected spec.Warnings surfaced in SnapshotWarnings, got %v", res.SnapshotWarnings)
		}
		data, _ := os.ReadFile(outPath)
		if !strings.Contains(string(data), `SELECT pg_catalog.setval(E'"s\\1"."t_b_id_seq"', 50, true);`) {
			t.Fatalf("expected E'...' escaped setval regclass literal, got:\n%s", string(data))
		}
	})

	// 2. MySQL NO_AUTO_VALUE_ON_ZERO + trigger SQL_MODE wrapper + spec.Warnings.
	t.Run("mysql_no_auto_value_on_zero_and_trigger_sql_mode", func(t *testing.T) {
		conn := newMockTransferConn(dto.EngineMySQL)
		conn.specs["orders"] = &driver.ExportTableSpec{
			Database: "app", Table: "orders", StorageEngine: "InnoDB", IsTransactional: true,
			CreateTableSQL:       "CREATE TABLE `orders` (`id` INT AUTO_INCREMENT PRIMARY KEY);",
			Columns:              []driver.ExportColumnSpec{{Name: "id", Kind: dto.KindInt, AutoIncrement: true}},
			PostDataTriggers:     []string{"CREATE TRIGGER `tr_o` AFTER INSERT ON `orders` FOR EACH ROW BEGIN SET @x = 1; END;"},
			PostDataTriggerModes: []string{"ANSI_QUOTES,STRICT_TRANS_TABLES"},
			Warnings:             []string{"账号缺少 TRIGGER 权限，触发器清单可能不完整"},
		}
		outPath := filepath.Join(tmp, "my_modes.sql")
		res, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
			TaskID: "my-modes", Dialect: dto.EngineMySQL, Database: "app",
			Tables: []string{"orders"}, FilePath: outPath, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || res.Status != dto.TransferStatusSucceeded {
			t.Fatalf("ExportTablesSQL MySQL modes: res=%+v err=%v", res, err)
		}
		raw, _ := os.ReadFile(outPath)
		text := string(raw)
		for _, want := range []string{
			"SET @hesper_old_sql_mode = @@SESSION.sql_mode;",
			"NO_AUTO_VALUE_ON_ZERO",
			"SET SESSION sql_mode = @hesper_old_sql_mode;",
			"SET @hesper_trig_sql_mode = @@SESSION.sql_mode;",
			"SET SESSION sql_mode = 'ANSI_QUOTES,STRICT_TRANS_TABLES';",
			"SET SESSION sql_mode = @hesper_trig_sql_mode;",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("expected %q in MySQL export:\n%s", want, text)
			}
		}
		if !slices.Contains(res.SnapshotWarnings, "账号缺少 TRIGGER 权限，触发器清单可能不完整") {
			t.Fatalf("expected trigger permission warning in SnapshotWarnings, got %v", res.SnapshotWarnings)
		}
	})

	// 3. All-generated-column table rejected when IncludeData == true, allowed when DDL-only.
	t.Run("all_generated_columns_rejected_on_data_export", func(t *testing.T) {
		conn := newMockTransferConn(dto.EnginePostgres)
		conn.specs["gen_only"] = &driver.ExportTableSpec{
			Database: "app", Schema: "public", Table: "gen_only", IsTransactional: true,
			Columns: []driver.ExportColumnSpec{{Name: "g1", Kind: dto.KindInt, IsGenerated: true}},
		}
		planData, err := InspectExportPlan(context.Background(), conn, dto.EnginePostgres, "app", "public", []string{"gen_only"}, true, true)
		if err != nil {
			t.Fatal(err)
		}
		if planData.CanExport || len(planData.UnsupportedObjects) != 1 {
			t.Fatalf("all-generated table must be rejected when IncludeData=true, got %+v", planData)
		}
		planDDLOnly, err := InspectExportPlan(context.Background(), conn, dto.EnginePostgres, "app", "public", []string{"gen_only"}, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if !planDDLOnly.CanExport {
			t.Fatalf("all-generated table should be allowed when IncludeData=false, got %+v", planDDLOnly)
		}
	})

	// 4. Exporting over source SQLite DB rejected BEFORE creating temp file + CommitGate cancel preserves destination.
	t.Run("sqlite_overwrite_guard_and_commit_gate_cancel", func(t *testing.T) {
		srcDB := writeFile("source.db", "sqlite-placeholder")
		conn := newMockTransferConn(dto.EngineSQLite)
		conn.specs["t"] = &driver.ExportTableSpec{
			Database: "main", Table: "t", IsTransactional: true,
			CreateTableSQL: `CREATE TABLE "t" (id INT);`,
			Columns:        []driver.ExportColumnSpec{{Name: "id", Kind: dto.KindInt}},
		}
		_, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
			TaskID: "overwrite-src", Dialect: dto.EngineSQLite, Database: "main",
			Tables: []string{"t"}, FilePath: srcDB, SourceFilePath: srcDB, IncludeDDL: true,
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument when exporting over source SQLite DB, got %v", err)
		}

		dstFile := writeFile("existing_export.sql", "-- original content\n")
		res, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
			TaskID: "gate-deny", Dialect: dto.EngineSQLite, Database: "main",
			Tables: []string{"t"}, FilePath: dstFile, IncludeDDL: true,
			CommitGate: func() bool { return false },
		})
		if err != nil || res.Status != dto.TransferStatusCanceled {
			t.Fatalf("expected CommitGate denial -> canceled, got res=%+v err=%v", res, err)
		}
		kept, _ := os.ReadFile(dstFile)
		if string(kept) != "-- original content\n" {
			t.Fatalf("CommitGate denial must preserve original destination file, got %q", string(kept))
		}
	})

	// 5. PG EXPLAIN ANALYSE (British spelling) reports outcome_unknown on lost response.
	t.Run("pg_explain_analyse_outcome_unknown", func(t *testing.T) {
		conn := newMockTransferConn(dto.EnginePostgres)
		conn.queryFn = func(sql string) (driver.RowStream, bool, error) {
			return nil, true, io.ErrUnexpectedEOF
		}
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "pg-analyse", Dialect: dto.EnginePostgres,
			FilePath: writeFile("analyse.sql", "EXPLAIN (ANALYSE, BUFFERS) DELETE FROM t;\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusOutcomeUnknown || !res.RequireInspectDDL || res.UnknownStmtIndex != 1 {
			t.Fatalf("EXPLAIN ANALYSE lost response must report outcome_unknown, got %+v", res)
		}
	})

	// 6. Import file-identity mismatch rejected with ERR_PLAN_INVALIDATED before touching DB (including 1ns string mtime precision).
	t.Run("import_file_identity_mismatch_rejected", func(t *testing.T) {
		fPath := writeFile("bound.sql", "INSERT INTO t VALUES (1);\n")
		prev, err := ReadBoundedSQLPreview(fPath, PreviewMaxBytes, PreviewMaxLines)
		if err != nil {
			t.Fatal(err)
		}
		// Exact decimal string mtime succeeds without float64 rounding loss.
		okConn := newMockTransferConn(dto.EnginePostgres)
		okRes, err := ImportSQLFile(context.Background(), okConn, ImportOptions{
			TaskID:                 "bound-match",
			Dialect:                dto.EnginePostgres,
			FilePath:               fPath,
			ExpectedFileSizeBytes:  prev.FileSizeBytes,
			ExpectedFileModTimeNs:  prev.FileModTimeNs,
			ExpectedFileHeadSHA256: prev.FileHeadSHA256,
		})
		if err != nil || okRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("expected matching decimal string FileModTimeNs to succeed, got res=%+v err=%v", okRes, err)
		}
		// Single-digit tail mismatch in 19-digit ns string is caught with ERR_PLAN_INVALIDATED.
		badMtime := prev.FileModTimeNs[:len(prev.FileModTimeNs)-1] + "9"
		if badMtime == prev.FileModTimeNs {
			badMtime = prev.FileModTimeNs[:len(prev.FileModTimeNs)-1] + "8"
		}
		mtimeConn := newMockTransferConn(dto.EnginePostgres)
		_, err = ImportSQLFile(context.Background(), mtimeConn, ImportOptions{
			TaskID:                 "bound-mtime-mismatch",
			Dialect:                dto.EnginePostgres,
			FilePath:               fPath,
			ExpectedFileSizeBytes:  prev.FileSizeBytes,
			ExpectedFileModTimeNs:  badMtime,
			ExpectedFileHeadSHA256: prev.FileHeadSHA256,
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ERR_PLAN_INVALIDATED on 1ns mtime mismatch, got %v", err)
		}
		// Replace file content with same length to prove head SHA-256 catches silent edits!
		if err := os.WriteFile(fPath, []byte("INSERT INTO t VALUES (9);\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		conn := newMockTransferConn(dto.EnginePostgres)
		_, err = ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID:                 "bound-mismatch",
			Dialect:                dto.EnginePostgres,
			FilePath:               fPath,
			ExpectedFileSizeBytes:  prev.FileSizeBytes,
			ExpectedFileHeadSHA256: prev.FileHeadSHA256,
		})
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ERR_PLAN_INVALIDATED on modified import file, got %v", err)
		}
		if len(conn.executed) != 0 {
			t.Fatalf("DB must not be touched when file identity check fails, executed=%v", conn.executed)
		}
	})
}

func TestAuditEdgeCases_EOFRollbackFailNonSideEffectCancelSetImplicitCommitDelimAndSQLiteCase(t *testing.T) {
	tmp := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. EOF uncommitted tx where ROLLBACK fails -> Outcome=StepFailed, UncommittedTxRolledBack=false, RequireInspectDDL=true.
	t.Run("eof_tx_rollback_failure_sets_failed_and_require_inspect", func(t *testing.T) {
		conn := newMockTransferConn(dto.EnginePostgres)
		conn.execFn = func(sql string) (driver.ExecFact, bool, error) {
			u := strings.ToUpper(strings.TrimSpace(sql))
			switch {
			case u == "BEGIN":
				conn.txState = driver.ConnTxInTx
				return driver.ExecFact{}, true, nil
			case u == "ROLLBACK":
				return driver.ExecFact{}, true, errors.New("connection lost during rollback")
			default:
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
		}
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "eof-rb-fail", Dialect: dto.EnginePostgres, FilePath: writeFile("eof_rb_fail.sql", "BEGIN;\nINSERT INTO t VALUES (1);\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusFailed || res.UncommittedTxRolledBack || !res.RequireInspectDDL ||
			len(res.Errors) != 1 || res.Errors[0].Outcome != dto.StepFailed {
			t.Fatalf("expected failed + UncommittedTxRolledBack=false + RequireInspectDDL=true + StepFailed, got %+v", res)
		}
	})

	// 2. Non-side-effectful statement (SHOW TABLES) interrupted via AbortInFlight during user cancel -> Status=canceled.
	t.Run("non_side_effect_abort_during_cancel_returns_canceled", func(t *testing.T) {
		var canceled atomic.Bool
		var fallbackAborted atomic.Bool
		conn := newMockTransferConn(dto.EngineMySQL)
		conn.queryFn = func(sql string) (driver.RowStream, bool, error) {
			canceled.Store(true)
			fallbackAborted.Store(true)
			return nil, true, net.ErrClosed
		}
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID:             "show-abort-cancel",
			Dialect:            dto.EngineMySQL,
			FilePath:           writeFile("show.sql", "SHOW TABLES;\n"),
			CancelRequested:    &canceled,
			AbortedViaFallback: &fallbackAborted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusCanceled || res.RequireInspectDDL {
			t.Fatalf("non-side-effectful SHOW TABLES aborted during cancel must return Status=canceled, got %+v", res)
		}
	})

	// 3. MySQL explicit tx rejects SET PASSWORD and SET DEFAULT ROLE before sending, while allowing SET @x = 1.
	t.Run("mysql_explicit_tx_rejects_set_password_and_set_default_role", func(t *testing.T) {
		for name, badStmt := range map[string]string{
			"set_password":     "SET PASSWORD FOR 'u'@'localhost' = 'pw';",
			"set_default_role": "SET DEFAULT ROLE ALL TO 'u'@'localhost';",
		} {
			conn := newMockTransferConn(dto.EngineMySQL)
			conn.execFn = func(sql string) (driver.ExecFact, bool, error) {
				u := strings.ToUpper(strings.TrimSpace(sql))
				if u == "BEGIN" {
					conn.txState = driver.ConnTxInTx
				} else if strings.HasPrefix(u, "ROLLBACK") {
					conn.txState = driver.ConnTxIdle
				}
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
			script := "BEGIN;\nSET @ok = 1;\n" + badStmt + "\nCOMMIT;\n"
			res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
				TaskID: name, Dialect: dto.EngineMySQL, FilePath: writeFile(name+".sql", script),
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError ||
				len(res.Errors) != 1 || res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 3 {
				t.Fatalf("%s expected ERR_UNSUPPORTED at line 3 + rollback, got %+v", name, res)
			}
			for _, ex := range conn.executed {
				if strings.Contains(strings.ToUpper(ex), "PASSWORD") || strings.Contains(strings.ToUpper(ex), "DEFAULT ROLE") {
					t.Fatalf("%s must NEVER be dispatched to DB: %v", name, conn.executed)
				}
			}
		}
	})

	// 4. Dynamic non-colliding MySQL trigger delimiter when //, $$, ;;, $HESPER_DELIM$ all appear in body.
	t.Run("dynamic_non_colliding_mysql_trigger_delimiter", func(t *testing.T) {
		body := "CREATE TRIGGER tr AFTER INSERT ON t FOR EACH ROW BEGIN SET @a='//$$;;$HESPER_DELIM$'; END"
		delim := pickNonCollidingMySQLDelimiter(body)
		if delim != "$HESPER_DELIM_1$" || strings.Contains(body, delim) {
			t.Fatalf("expected $HESPER_DELIM_1$, got %q", delim)
		}
	})

	// 5. InspectExportPlan canonicalizes mixed-case SQLite table names to spec.Table and dedupes duplicates.
	t.Run("sqlite_mixed_case_table_canonicalization", func(t *testing.T) {
		conn := newMockTransferConn(dto.EngineSQLite)
		parentSpec := &driver.ExportTableSpec{Table: "parent", IsTransactional: true}
		childSpec := &driver.ExportTableSpec{Table: "child", IsTransactional: true, ForeignKeyParents: []string{"parent"}}
		conn.specs["PARENT"] = parentSpec
		conn.specs["parent"] = parentSpec
		conn.specs["child"] = childSpec

		plan, err := InspectExportPlan(context.Background(), conn, dto.EngineSQLite, "main", "", []string{"child", "PARENT", "parent"}, true, true)
		if err != nil {
			t.Fatalf("InspectExportPlan: %v", err)
		}
		if !plan.CanExport || len(plan.ExternalFKParents) != 0 || len(plan.Specs) != 2 ||
			plan.Specs[0].Table != "parent" || plan.Specs[1].Table != "child" {
			t.Fatalf("expected canonicalized topo order [parent, child] with 0 ExternalFKParents, got %+v", plan)
		}
	})
}

// mockOracleTransferConn enforces fail-closed QueryExecutor.Exec (just like real oracle.Conn) while
// implementing ExportSnapshotStarter, TableExportRowStreamer, SQLImportExecutor, SchemaSwitcher, and TxStateInspector.
type mockOracleTransferConn struct {
	mu               sync.Mutex
	specs            map[string]*driver.ExportTableSpec
	streams          map[string]*mockTransferRowStream
	switchedSchemas  []string
	importExecuted   []string
	execCalled       atomic.Int32
	snapBegins       atomic.Int32
	snapCleanups     atomic.Int32
	importRollbacks  atomic.Int32
	importExecFn     func(sql string) (driver.ExecFact, bool, error)
	rollbackFn       func() error
	txState          driver.ConnTxState
	writeSent        bool
}

func newMockOracleTransferConn() *mockOracleTransferConn {
	return &mockOracleTransferConn{
		specs:   make(map[string]*driver.ExportTableSpec),
		streams: make(map[string]*mockTransferRowStream),
		txState: driver.ConnTxIdle,
	}
}

func (c *mockOracleTransferConn) Ping(context.Context) error { return nil }
func (c *mockOracleTransferConn) Close() error               { return nil }
func (c *mockOracleTransferConn) Dialect() dto.EngineType    { return dto.EngineOracle }
func (c *mockOracleTransferConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{DetectedType: dto.EngineOracle, CurrentDB: "FREEPDB1"}, nil
}
func (c *mockOracleTransferConn) Capabilities(string) dto.Capabilities { return dto.Capabilities{} }
func (c *mockOracleTransferConn) ResetWireTracker() {
	c.mu.Lock()
	c.writeSent = false
	c.mu.Unlock()
}
func (c *mockOracleTransferConn) WriteSent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeSent
}
func (c *mockOracleTransferConn) WriteSentWithoutResponse() bool { return c.WriteSent() }
func (c *mockOracleTransferConn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	var oe *oranet.OracleError
	if errors.As(err, &oe) {
		switch oe.ErrCode {
		case 1:
			return &dto.AppError{Code: dto.ErrConcurrencyConflict, Message: oe.ErrMsg}
		case 942:
			return &dto.AppError{Code: dto.ErrNotFound, Message: oe.ErrMsg}
		case 1013:
			return &dto.AppError{Code: dto.ErrStatementCanceled, Message: oe.ErrMsg}
		case 28, 1089, 3113, 3114, 3135, 12570, 12571:
			return &dto.AppError{Code: dto.ErrSessionLost, Message: oe.ErrMsg}
		default:
			return &dto.AppError{Code: dto.ErrSQLSyntax, Message: oe.ErrMsg}
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &dto.AppError{Code: dto.ErrSessionLost, Message: err.Error()}
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}
func (c *mockOracleTransferConn) Exec(_ context.Context, _ driver.BoundStatement) (driver.ExecFact, error) {
	c.execCalled.Add(1)
	return driver.ExecFact{}, dto.NewAppError(dto.ErrUnsupported, "Oracle SQL Editor Exec is fail-closed", "")
}
func (c *mockOracleTransferConn) Query(_ context.Context, _ driver.BoundStatement) (driver.RowStream, error) {
	return nil, dto.NewAppError(dto.ErrUnsupported, "Oracle transfer must use TableExportRowStreamer", "")
}
func (c *mockOracleTransferConn) SwitchSchema(_ context.Context, schema string) error {
	c.mu.Lock()
	c.switchedSchemas = append(c.switchedSchemas, schema)
	c.mu.Unlock()
	return nil
}
func (c *mockOracleTransferConn) BeginExportSnapshot(_ context.Context) (func(), error) {
	c.snapBegins.Add(1)
	return func() { c.snapCleanups.Add(1) }, nil
}
func (c *mockOracleTransferConn) InspectTableForExport(_ context.Context, _, _, table string) (*driver.ExportTableSpec, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	spec, ok := c.specs[table]
	if !ok {
		return nil, dto.NewAppError(dto.ErrNotFound, "table not found: "+table, table)
	}
	return spec, nil
}
func (c *mockOracleTransferConn) StreamTableForExport(_ context.Context, _, _, table string, _ []string) (driver.RowStream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.streams[table]; ok {
		return st, nil
	}
	return &mockTransferRowStream{}, nil
}
func (c *mockOracleTransferConn) InspectTxState(_ context.Context) (driver.ConnTxState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.txState, nil
}
func (c *mockOracleTransferConn) ExecImportStmt(_ context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.mu.Lock()
	c.importExecuted = append(c.importExecuted, stmt.SQL)
	fn := c.importExecFn
	c.mu.Unlock()
	if fn != nil {
		fact, ws, err := fn(stmt.SQL)
		c.mu.Lock()
		c.writeSent = ws
		c.mu.Unlock()
		return fact, err
	}
	upper := strings.ToUpper(strings.TrimSpace(stmt.SQL))
	c.mu.Lock()
	c.writeSent = true
	switch {
	case strings.HasPrefix(upper, "INSERT") || strings.HasPrefix(upper, "UPDATE") ||
		strings.HasPrefix(upper, "DELETE") || strings.HasPrefix(upper, "MERGE") ||
		strings.HasPrefix(upper, "DECLARE") || strings.HasPrefix(upper, "BEGIN"):
		c.txState = driver.ConnTxInTx
	case upper == "COMMIT" || strings.HasPrefix(upper, "ROLLBACK"):
		c.txState = driver.ConnTxIdle
	}
	c.mu.Unlock()
	return driver.ExecFact{AffectedRows: 1}, nil
}
func (c *mockOracleTransferConn) RollbackImportTx(_ context.Context) error {
	c.importRollbacks.Add(1)
	if c.rollbackFn != nil {
		return c.rollbackFn()
	}
	c.mu.Lock()
	c.txState = driver.ConnTxIdle
	c.mu.Unlock()
	return nil
}

func TestOracleSQLFormatExportAndImport(t *testing.T) {
	// 1. Oracle literal & row formatting across all supported types.
	t.Run("oracle_literal_and_lob_formatting", func(t *testing.T) {
		if got := ExportTableIdent(dto.EngineOracle, "HESPER_OWNER", "ORDERS"); got != `"HESPER_OWNER"."ORDERS"` {
			t.Fatalf("Oracle ExportTableIdent = %q", got)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindNull}, dto.ColumnMeta{Name: "c"}, nil); err != nil || got != "NULL" {
			t.Fatalf("Oracle NULL = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindBool, Text: "true"}, dto.ColumnMeta{Name: "b", DatabaseType: "BOOLEAN"}, nil); err != nil || got != "TRUE" {
			t.Fatalf("Oracle BOOLEAN true = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindBool, Text: "false"}, dto.ColumnMeta{Name: "b", DatabaseType: "BOOLEAN"}, nil); err != nil || got != "FALSE" {
			t.Fatalf("Oracle BOOLEAN false = (%q, %v)", got, err)
		}

		// Exact 38-digit NUMBER & negative decimal (no float64 rounding).
		bigNum := "99999999999999999999999999999999999999"
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDecimal, Text: bigNum}, dto.ColumnMeta{Name: "n", DatabaseType: "NUMBER(38)"}, nil); err != nil || got != bigNum {
			t.Fatalf("Oracle NUMBER(38) = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindFloat, Text: "NaN"}, dto.ColumnMeta{Name: "f", DatabaseType: "BINARY_FLOAT"}, nil); err != nil || got != "BINARY_FLOAT_NAN" {
			t.Fatalf("Oracle BINARY_FLOAT NaN = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindFloat, Text: "-Infinity"}, dto.ColumnMeta{Name: "d", DatabaseType: "BINARY_DOUBLE"}, nil); err != nil || got != "-BINARY_DOUBLE_INFINITY" {
			t.Fatalf("Oracle BINARY_DOUBLE -Inf = (%q, %v)", got, err)
		}

		// VARCHAR2 with single quote + control bytes (\r, \n, \0).
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindString, Text: "a'b\r\nc\x00d"}, dto.ColumnMeta{Name: "v", DatabaseType: "VARCHAR2(100 BYTE)"}, nil); err != nil ||
			got != `'a''b' || CHR(13) || CHR(10) || 'c' || CHR(0) || 'd'` {
			t.Fatalf("Oracle VARCHAR2 ctrl = (%q, %v)", got, err)
		}

		// CLOB / NCLOB: empty -> EMPTY_CLOB(), NULL -> NULL, >4000B UTF-8 -> chunked TO_CLOB / TO_NCLOB.
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindString, Text: ""}, dto.ColumnMeta{Name: "c", DatabaseType: "CLOB"}, nil); err != nil || got != "EMPTY_CLOB()" {
			t.Fatalf("Oracle empty CLOB = (%q, %v)", got, err)
		}
		longUTF8 := strings.Repeat("汉a", 1200) // 4800 UTF-8 bytes
		gotCLOB, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindString, Text: longUTF8}, dto.ColumnMeta{Name: "c", DatabaseType: "CLOB"}, nil)
		if err != nil || strings.Count(gotCLOB, "TO_CLOB(") < 4 {
			t.Fatalf("Oracle long CLOB must chunk with TO_CLOB, got len=%d count=%d err=%v", len(gotCLOB), strings.Count(gotCLOB, "TO_CLOB("), err)
		}
		gotNCLOB, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindString, Text: "中文"}, dto.ColumnMeta{Name: "nc", DatabaseType: "NCLOB"}, nil)
		if err != nil || gotNCLOB != "TO_NCLOB('中文')" {
			t.Fatalf("Oracle NCLOB = (%q, %v)", gotNCLOB, err)
		}

		// RAW & BLOB: EMPTY_BLOB(), TO_BLOB(HEXTORAW(...)), HEXTORAW(...).
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindBinary, StreamRef: "r1"}, dto.ColumnMeta{Name: "r", DatabaseType: "RAW(16)"}, map[string][]byte{"r1": {0xde, 0xad, 0xbe, 0xef}}); err != nil || got != "HEXTORAW('DEADBEEF')" {
			t.Fatalf("Oracle RAW = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindBinary, StreamRef: "b0"}, dto.ColumnMeta{Name: "b", DatabaseType: "BLOB"}, map[string][]byte{"b0": {}}); err != nil || got != "EMPTY_BLOB()" {
			t.Fatalf("Oracle empty BLOB = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindBinary, StreamRef: "b1"}, dto.ColumnMeta{Name: "b", DatabaseType: "BLOB"}, map[string][]byte{"b1": {0x01, 0x02, 0x03}}); err != nil || got != "TO_BLOB(HEXTORAW('010203'))" {
			t.Fatalf("Oracle small BLOB = (%q, %v)", got, err)
		}

		// DATE (AD & BC), TIMESTAMP(6), TSTZ (offset & region), TSLTZ, INTERVALs.
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDateTime, Text: "2026-07-01 10:20:30"}, dto.ColumnMeta{Name: "dt", DatabaseType: "DATE"}, nil); err != nil ||
			got != "TO_DATE('2026-07-01 10:20:30', 'YYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')" {
			t.Fatalf("Oracle DATE = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDateTime, Text: "-0044-03-15 12:00:00"}, dto.ColumnMeta{Name: "dt", DatabaseType: "DATE"}, nil); err != nil ||
			got != "TO_DATE('-0044-03-15 12:00:00', 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')" {
			t.Fatalf("Oracle BC DATE = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDateTime, Text: "2026-07-01 10:20:30.123456"}, dto.ColumnMeta{Name: "ts", DatabaseType: "TIMESTAMP(6)"}, nil); err != nil ||
			got != "TO_TIMESTAMP('2026-07-01 10:20:30.123456', 'YYYY-MM-DD HH24:MI:SS.FF6', 'NLS_CALENDAR=GREGORIAN')" {
			t.Fatalf("Oracle TIMESTAMP = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDateTime, Text: "2026-07-01 10:20:30.123456 +05:30"}, dto.ColumnMeta{Name: "tz", DatabaseType: "TIMESTAMP(6) WITH TIME ZONE"}, nil); err != nil ||
			got != "TO_TIMESTAMP_TZ('2026-07-01 10:20:30.123456 +05:30', 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM', 'NLS_CALENDAR=GREGORIAN')" {
			t.Fatalf("Oracle TSTZ offset = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDateTime, Text: "2026-07-01 10:20:30.123456 -04:00 AMERICA/NEW_YORK"}, dto.ColumnMeta{Name: "tz", DatabaseType: "TIMESTAMP(6) WITH TIME ZONE"}, nil); err != nil ||
			got != "TO_TIMESTAMP_TZ('2026-07-01 10:20:30.123456 AMERICA/NEW_YORK', 'YYYY-MM-DD HH24:MI:SS.FF6 TZR', 'NLS_CALENDAR=GREGORIAN')" {
			t.Fatalf("Oracle TSTZ region = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindDateTime, Text: "2026-07-01 10:20:30.123456 +00:00"}, dto.ColumnMeta{Name: "ltz", DatabaseType: "TIMESTAMP(6) WITH LOCAL TIME ZONE"}, nil); err != nil ||
			got != "CAST(TO_TIMESTAMP_TZ('2026-07-01 10:20:30.123456 +00:00', 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP WITH LOCAL TIME ZONE)" {
			t.Fatalf("Oracle TSLTZ = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindString, Text: "+02-05"}, dto.ColumnMeta{Name: "iy", DatabaseType: "INTERVAL YEAR(2) TO MONTH"}, nil); err != nil ||
			got != "TO_YMINTERVAL('+02-05')" {
			t.Fatalf("Oracle INTERVAL YEAR = (%q, %v)", got, err)
		}
		if got, err := FormatCellLiteral(dto.EngineOracle, dto.CellValue{Kind: dto.KindString, Text: "+03 04:05:06.123456"}, dto.ColumnMeta{Name: "id", DatabaseType: "INTERVAL DAY(2) TO SECOND(6)"}, nil); err != nil ||
			got != "TO_DSINTERVAL('+03 04:05:06.123456')" {
			t.Fatalf("Oracle INTERVAL DAY = (%q, %v)", got, err)
		}

		// Large BLOB (>1500B) & large CLOB (>32KiB) use self-contained PL/SQL DBMS_LOB block terminated by "/".
		bigBlob := bytes.Repeat([]byte{0xAB, 0xCD}, 2048) // 4096 bytes
		bigClob := strings.Repeat("Z", 34000)
		stmt, err := formatOracleRowStatement(
			`"APP"."FILES"`,
			`"ID", "PAYLOAD", "BODY"`,
			[]dto.CellValue{
				{Kind: dto.KindInt, Text: "1"},
				{Kind: dto.KindBinary, StreamRef: "blob1"},
				{Kind: dto.KindString, StreamRef: "clob1"},
			},
			[]dto.ColumnMeta{
				{Name: "ID", DatabaseType: "NUMBER(10)"},
				{Name: "PAYLOAD", DatabaseType: "BLOB"},
				{Name: "BODY", DatabaseType: "CLOB"},
			},
			map[string][]byte{"blob1": bigBlob, "clob1": []byte(bigClob)},
		)
		if err != nil {
			t.Fatalf("formatOracleRowStatement large LOBs: %v", err)
		}
		for _, want := range []string{
			"DECLARE\n  v_lob_0 BLOB;\n  v_lob_1 CLOB;\nBEGIN\n",
			"SYS.DBMS_LOB.CREATETEMPORARY(v_lob_0, TRUE, SYS.DBMS_LOB.CALL);",
			"SYS.DBMS_LOB.WRITEAPPEND(v_lob_0, 1500, HEXTORAW('",
			"SYS.DBMS_LOB.APPEND(v_lob_1, TO_CLOB('",
			`INSERT INTO "APP"."FILES" ("ID", "PAYLOAD", "BODY") VALUES (1, v_lob_0, v_lob_1);`,
			"SYS.DBMS_LOB.FREETEMPORARY(v_lob_0);",
			"EXCEPTION\n  WHEN OTHERS THEN\n",
			"\nEND;\n/\n",
		} {
			if !strings.Contains(stmt, want) {
				t.Fatalf("large LOB PL/SQL missing %q:\n%s", want, stmt)
			}
		}
	})

	// 2. Oracle 4-phase export via ExportSnapshotStarter + TableExportRowStreamer (fail-closed Conn.Exec untouched!).
	t.Run("oracle_four_phase_export", func(t *testing.T) {
		tmp := t.TempDir()
		outPath := filepath.Join(tmp, "oracle_export.sql")
		conn := newMockOracleTransferConn()
		conn.specs["PARENT"] = &driver.ExportTableSpec{
			Database: "FREEPDB1", Schema: "APP", Table: "PARENT", IsTransactional: true,
			CreateTableSQL: `CREATE TABLE "APP"."PARENT" ("ID" NUMBER GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, "PAYLOAD" BLOB, "V_COL" NUMBER GENERATED ALWAYS AS ("ID" * 2) VIRTUAL)`,
			Columns: []driver.ExportColumnSpec{
				{Name: "ID", DatabaseType: "NUMBER", Kind: dto.KindInt, IdentityKind: "always"},
				{Name: "PAYLOAD", DatabaseType: "BLOB", Kind: dto.KindBinary},
				{Name: "V_COL", DatabaseType: "NUMBER", Kind: dto.KindInt, IsGenerated: true},
			},
			StandaloneIndexes: []string{`CREATE UNIQUE INDEX "APP"."UQ_PARENT_ID" ON "APP"."PARENT" ("ID")`},
			PostDataTriggers: []string{
				`CREATE OR REPLACE TRIGGER "APP"."TRG_PARENT_AUD" AFTER INSERT ON "APP"."PARENT" FOR EACH ROW BEGIN NULL; END;`,
			},
			PostDataAlters: []string{
				`ALTER TRIGGER "APP"."TRG_PARENT_AUD" DISABLE`,
				`ALTER TABLE "APP"."PARENT" MODIFY ("ID" GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE))`,
			},
		}
		conn.specs["CHILD"] = &driver.ExportTableSpec{
			Database: "FREEPDB1", Schema: "APP", Table: "CHILD", IsTransactional: true,
			ForeignKeyParents: []string{"PARENT"},
			CreateTableSQL:    `CREATE TABLE "APP"."CHILD" ("ID" NUMBER PRIMARY KEY, "PARENT_ID" NUMBER REFERENCES "APP"."PARENT"("ID"))`,
			Columns: []driver.ExportColumnSpec{
				{Name: "ID", DatabaseType: "NUMBER", Kind: dto.KindInt},
				{Name: "PARENT_ID", DatabaseType: "NUMBER", Kind: dto.KindInt},
			},
		}
		conn.streams["PARENT"] = &mockTransferRowStream{
			cols: []dto.ColumnMeta{{Name: "ID", DatabaseType: "NUMBER"}, {Name: "PAYLOAD", DatabaseType: "BLOB"}},
			rows: [][]dto.CellValue{
				{{Kind: dto.KindInt, Text: "10"}, {Kind: dto.KindBinary}},
			},
			blobs: map[int]map[int][]byte{
				0: {1: bytes.Repeat([]byte{0x42}, 2000)},
			},
		}
		conn.streams["CHILD"] = &mockTransferRowStream{
			cols: []dto.ColumnMeta{{Name: "ID", DatabaseType: "NUMBER"}, {Name: "PARENT_ID", DatabaseType: "NUMBER"}},
			rows: [][]dto.CellValue{
				{{Kind: dto.KindInt, Text: "100"}, {Kind: dto.KindInt, Text: "10"}},
			},
		}

		res, err := ExportTablesSQL(context.Background(), conn, ExportOptions{
			TaskID: "ora-exp-1", Dialect: dto.EngineOracle, Database: "FREEPDB1", Schema: "APP",
			Tables: []string{"CHILD", "PARENT"}, FilePath: outPath,
			IncludeDDL: true, IncludeData: true, IncludeDropTable: true,
		})
		if err != nil {
			t.Fatalf("Oracle ExportTablesSQL: %v", err)
		}
		if res.Status != dto.TransferStatusSucceeded || res.TablesExported != 2 || res.RowsExported != 2 {
			t.Fatalf("unexpected export result: %+v", res)
		}
		if conn.execCalled.Load() != 0 {
			t.Fatalf("Oracle export must NEVER call fail-closed Conn.Exec, called=%d", conn.execCalled.Load())
		}
		if conn.snapBegins.Load() != 1 || conn.snapCleanups.Load() != 1 {
			t.Fatalf("expected 1 BeginExportSnapshot + 1 cleanup, got begins=%d cleanups=%d", conn.snapBegins.Load(), conn.snapCleanups.Load())
		}

		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		sqlText := string(raw)
		if strings.Contains(sqlText, `"V_COL"`) && strings.Contains(sqlText, `INSERT INTO "APP"."PARENT" ("ID", "PAYLOAD", "V_COL")`) {
			t.Fatalf("virtual generated column V_COL must be skipped from INSERT:\n%s", sqlText)
		}
		// Verify strict phase ordering:
		// DROP CHILD < DROP PARENT < CREATE PARENT < CREATE CHILD < INSERT PARENT (PLSQL) < INSERT CHILD < COMMIT < TRIGGER (/) < ALTER TRIGGER < ALTER IDENTITY
		markers := []string{
			`DROP TABLE IF EXISTS "APP"."CHILD";`,
			`DROP TABLE IF EXISTS "APP"."PARENT";`,
			`CREATE TABLE "APP"."PARENT"`,
			`CREATE UNIQUE INDEX "APP"."UQ_PARENT_ID"`,
			`CREATE TABLE "APP"."CHILD"`,
			"SYS.DBMS_LOB.WRITEAPPEND(v_lob_0, 1500, HEXTORAW('",
			"END;\n/\n",
			`INSERT INTO "APP"."CHILD" ("ID", "PARENT_ID") VALUES (100, 10);`,
			"COMMIT;\n",
			"CREATE OR REPLACE TRIGGER \"APP\".\"TRG_PARENT_AUD\" AFTER INSERT ON \"APP\".\"PARENT\" FOR EACH ROW BEGIN NULL; END;\n/\n",
			`ALTER TRIGGER "APP"."TRG_PARENT_AUD" DISABLE;`,
			`ALTER TABLE "APP"."PARENT" MODIFY ("ID" GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE));`,
		}
		cursor := 0
		for _, m := range markers {
			rel := strings.Index(sqlText[cursor:], m)
			if rel < 0 {
				t.Fatalf("Oracle export missing %q after offset %d:\n%s", m, cursor, sqlText)
			}
			cursor += rel + len(m)
		}
	})

	// 3. Oracle import safety & fault-injection suite.
	tmp := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("oracle_import_dispatches_via_SQLImportExecutor_and_switches_schema", func(t *testing.T) {
		conn := newMockOracleTransferConn()
		fPath := writeFile("ok.sql", "CREATE TABLE t (id NUMBER);\nINSERT INTO t VALUES (1);\nCOMMIT;\n")
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "ora-imp-ok", Dialect: dto.EngineOracle, Database: "FREEPDB1", Schema: "APP", FilePath: fPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusSucceeded || res.ExecutedSucceededStmts != 3 {
			t.Fatalf("unexpected Oracle import result: %+v", res)
		}
		if conn.execCalled.Load() != 0 {
			t.Fatalf("Oracle import must NEVER call fail-closed Conn.Exec, called=%d", conn.execCalled.Load())
		}
		if !slices.Equal(conn.switchedSchemas, []string{"APP"}) {
			t.Fatalf("expected SwitchSchema([APP]), got %v", conn.switchedSchemas)
		}
	})

	t.Run("oracle_implicit_commit_ddl_and_set_tx_rejected_in_open_tx_before_dispatch", func(t *testing.T) {
		cases := []struct {
			name   string
			second string
		}{
			{"create_table", "CREATE TABLE leak_tbl (id NUMBER);"},
			{"alter_table", "ALTER TABLE t ADD (x NUMBER);"},
			{"drop_table", "DROP TABLE t;"},
			{"truncate_table", "TRUNCATE TABLE t;"},
			{"set_transaction", "SET TRANSACTION READ WRITE;"},
		}
		for _, tc := range cases {
			conn := newMockOracleTransferConn()
			fPath := writeFile("ora_tx_"+tc.name+".sql", "INSERT INTO t VALUES (1);\n"+tc.second+"\nCOMMIT;\n")
			res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
				TaskID: "ora-tx-" + tc.name, Dialect: dto.EngineOracle, Schema: "APP", FilePath: fPath,
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError ||
				len(res.Errors) != 1 || res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 2 {
				t.Fatalf("%s expected ERR_UNSUPPORTED at line 2 + TxRolledBackOnError=true, got %+v", tc.name, res)
			}
			if conn.importRollbacks.Load() != 1 {
				t.Fatalf("%s expected 1 RollbackImportTx, got %d", tc.name, conn.importRollbacks.Load())
			}
			if len(conn.importExecuted) != 1 {
				t.Fatalf("%s disallowed statement must NEVER be dispatched: executed=%v", tc.name, conn.importExecuted)
			}
		}
	})

	t.Run("oracle_uncommitted_dml_at_eof_rolls_back", func(t *testing.T) {
		conn := newMockOracleTransferConn()
		fPath := writeFile("ora_eof.sql", "INSERT INTO t VALUES (1);\n")
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "ora-eof", Dialect: dto.EngineOracle, Schema: "APP", FilePath: fPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusFailed || !res.UncommittedTxRolledBack ||
			len(res.Errors) != 1 || res.Errors[0].ErrorCode != dto.ErrTxAborted {
			t.Fatalf("uncommitted Oracle DML at EOF must fail + roll back, got %+v", res)
		}
		if conn.importRollbacks.Load() != 1 {
			t.Fatalf("expected 1 RollbackImportTx at EOF, got %d", conn.importRollbacks.Load())
		}
	})

	t.Run("oracle_write_sent_ora3113_beats_cancel_with_outcome_unknown", func(t *testing.T) {
		var canceled atomic.Bool
		conn := newMockOracleTransferConn()
		conn.importExecFn = func(sql string) (driver.ExecFact, bool, error) {
			canceled.Store(true)
			return driver.ExecFact{}, true, &oranet.OracleError{ErrCode: 3113, ErrMsg: "ORA-03113: end-of-file on communication channel"}
		}
		fPath := writeFile("ora_3113.sql", "INSERT INTO t VALUES (1);\nINSERT INTO t VALUES (2);\n")
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "ora-3113", Dialect: dto.EngineOracle, Schema: "APP", FilePath: fPath, CancelRequested: &canceled,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusOutcomeUnknown || !res.RequireInspectDDL ||
			res.UnknownStmtIndex != 1 || res.UnknownStmtLine != 1 {
			t.Fatalf("ORA-03113 after WriteSent must report outcome_unknown beating canceled, got %+v", res)
		}
		if len(conn.importExecuted) != 1 {
			t.Fatalf("second statement must not run after outcome_unknown: %v", conn.importExecuted)
		}
	})

	t.Run("oracle_continue_on_error_definitive_ora00942_outside_tx_vs_halt_inside_tx", func(t *testing.T) {
		// Outside tx: ORA-00942 definitive server error with ContinueOnError=true continues cleanly.
		connIdle := newMockOracleTransferConn()
		connIdle.importExecFn = func(sql string) (driver.ExecFact, bool, error) {
			if strings.Contains(sql, "MISSING_TBL") {
				return driver.ExecFact{}, true, &oranet.OracleError{ErrCode: 942, ErrMsg: "ORA-00942: table or view does not exist"}
			}
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		resIdle, err := ImportSQLFile(context.Background(), connIdle, ImportOptions{
			TaskID: "ora-cont-idle", Dialect: dto.EngineOracle, Schema: "APP", ContinueOnError: true,
			FilePath: writeFile("ora_cont_idle.sql", "DROP TABLE MISSING_TBL;\nCREATE TABLE OK_TBL (id NUMBER);\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if resIdle.Status != dto.TransferStatusPartialFailed || resIdle.ExecutedSucceededStmts != 1 || resIdle.FailedStmts != 1 {
			t.Fatalf("expected partial_failed (1 ok, 1 failed) on definitive ORA-00942 outside tx, got %+v", resIdle)
		}

		// Inside open DML tx: ORA-00001 halts and rolls back even with ContinueOnError=true!
		connTx := newMockOracleTransferConn()
		connTx.importExecFn = func(sql string) (driver.ExecFact, bool, error) {
			if strings.Contains(sql, "DUP_KEY") {
				return driver.ExecFact{}, true, &oranet.OracleError{ErrCode: 1, ErrMsg: "ORA-00001: unique constraint violated"}
			}
			connTx.mu.Lock()
			connTx.txState = driver.ConnTxInTx
			connTx.mu.Unlock()
			return driver.ExecFact{AffectedRows: 1}, true, nil
		}
		resTx, err := ImportSQLFile(context.Background(), connTx, ImportOptions{
			TaskID: "ora-cont-tx", Dialect: dto.EngineOracle, Schema: "APP", ContinueOnError: true,
			FilePath: writeFile("ora_cont_tx.sql", "INSERT INTO t VALUES (1);\nINSERT INTO t VALUES ('DUP_KEY');\nINSERT INTO t VALUES (3);\nCOMMIT;\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if resTx.Status != dto.TransferStatusFailed || !resTx.TxRolledBackOnError || len(connTx.importExecuted) != 2 {
			t.Fatalf("error inside open Oracle DML tx must halt + rollback even with ContinueOnError, got res=%+v exec=%v", resTx, connTx.importExecuted)
		}
	})

	t.Run("oracle_plsql_slash_trigger_roundtrip_sqlplus_reject_and_begin_unknown", func(t *testing.T) {
		// 1. Exported 4-phase script with DECLARE/DBMS_LOB block + COMMIT + TRIGGER/ + ALTERs parses & executes cleanly.
		conn := newMockOracleTransferConn()
		script := strings.Join([]string{
			`DROP TABLE IF EXISTS "APP"."CHILD";`,
			`CREATE TABLE "APP"."PARENT" ("ID" NUMBER PRIMARY KEY, "PAYLOAD" BLOB);`,
			`DECLARE`,
			`  v_lob_0 BLOB;`,
			`BEGIN`,
			`  SYS.DBMS_LOB.CREATETEMPORARY(v_lob_0, TRUE, SYS.DBMS_LOB.CALL);`,
			`  SYS.DBMS_LOB.WRITEAPPEND(v_lob_0, 2, HEXTORAW('ABCD'));`,
			`  INSERT INTO "APP"."PARENT" ("ID", "PAYLOAD") VALUES (1, v_lob_0);`,
			`  SYS.DBMS_LOB.FREETEMPORARY(v_lob_0);`,
			`END;`,
			`/`,
			`COMMIT;`,
			`CREATE OR REPLACE TRIGGER "APP"."TRG_P" AFTER INSERT ON "APP"."PARENT" FOR EACH ROW BEGIN NULL; END;`,
			`/`,
			`ALTER TABLE "APP"."PARENT" MODIFY ("ID" GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE));`,
			``,
		}, "\n")
		res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
			TaskID: "ora-plsql-ok", Dialect: dto.EngineOracle, Schema: "APP",
			FilePath: writeFile("ora_plsql_ok.sql", script),
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != dto.TransferStatusSucceeded || res.ExecutedSucceededStmts != 6 {
			t.Fatalf("expected 6 succeeded Oracle stmts (DROP+CREATE+DECLARE/+COMMIT+TRIGGER/+ALTER), got %+v", res)
		}

		// 2. SQL*Plus directives rejected upfront via sqlsplit.Scan (ErrUnsupported + line 1, 0 stmts dispatched).
		connSP := newMockOracleTransferConn()
		resSP, err := ImportSQLFile(context.Background(), connSP, ImportOptions{
			TaskID: "ora-sp", Dialect: dto.EngineOracle, Schema: "APP",
			FilePath: writeFile("ora_sp.sql", "SET DEFINE OFF\nINSERT INTO t VALUES ('&var');\nCOMMIT;\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if resSP.Status != dto.TransferStatusFailed || len(resSP.Errors) != 1 ||
			resSP.Errors[0].ErrorCode != dto.ErrUnsupported || resSP.Errors[0].Line != 1 || len(connSP.importExecuted) != 0 {
			t.Fatalf("SQL*Plus SET DEFINE OFF must fail at line 1 with 0 dispatched stmts, got res=%+v exec=%v", resSP, connSP.importExecuted)
		}

		// 3. Oracle PL/SQL BEGIN ... END;/ with WriteSent + EOF + CancelRequested -> outcome_unknown (beats canceled).
		var canceled atomic.Bool
		connBegin := newMockOracleTransferConn()
		connBegin.importExecFn = func(sql string) (driver.ExecFact, bool, error) {
			canceled.Store(true)
			return driver.ExecFact{}, true, io.EOF
		}
		resBegin, err := ImportSQLFile(context.Background(), connBegin, ImportOptions{
			TaskID: "ora-begin-unk", Dialect: dto.EngineOracle, Schema: "APP", CancelRequested: &canceled,
			FilePath: writeFile("ora_begin_unk.sql", "BEGIN\n  INSERT INTO t VALUES (1);\nEND;\n/\n"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if resBegin.Status != dto.TransferStatusOutcomeUnknown || !resBegin.RequireInspectDDL ||
			resBegin.UnknownStmtIndex != 1 || resBegin.UnknownStmtLine != 1 {
			t.Fatalf("Oracle PL/SQL BEGIN lost response must return outcome_unknown, got %+v", resBegin)
		}
	})

	t.Run("oracle_open_tx_plsql_safety_and_labels", func(t *testing.T) {
		// 1. Safe labeled PL/SQL blocks (NULL, UPDATE SET, q-quote literal, and generated DBMS_LOB insert) allowed inside open tx.
		lobBlock, err := formatOracleRowStatement(
			`"APP"."NOTES"`,
			`"ID", "COMMENT", "PAYLOAD"`,
			[]dto.CellValue{
				{Kind: dto.KindInt, Text: "2"},
				{Kind: dto.KindString, Text: "safe"},
				{Kind: dto.KindBinary, StreamRef: "b1"},
			},
			[]dto.ColumnMeta{
				{Name: "ID", DatabaseType: "NUMBER(10)"},
				{Name: "COMMENT", DatabaseType: "VARCHAR2(40)"},
				{Name: "PAYLOAD", DatabaseType: "BLOB"},
			},
			map[string][]byte{"b1": bytes.Repeat([]byte{0x55}, 2000)},
		)
		if err != nil {
			t.Fatalf("formatOracleRowStatement: %v", err)
		}

		safeCases := []struct {
			name   string
			script string
			wantOK int64
		}{
			{
				name:   "labeled_null_block",
				script: "INSERT INTO t VALUES (1);\n<<safe_block>> BEGIN NULL; END;\n/\nCOMMIT;\n",
				wantOK: 3,
			},
			{
				name:   "chained_labels_update_set_and_qquote",
				script: "INSERT INTO t VALUES (q'[COMMIT]');\n<<outer>> <<inner>> BEGIN UPDATE t SET v = q'[DROP TABLE]'; UPDATE t SET v = q'§COMMIT; EXECUTE IMMEDIATE§'; NULL; END outer;\n/\nCOMMIT;\n",
				wantOK: 3,
			},
			{
				name:   "generated_dbms_lob_block_with_quoted_keyword_col",
				script: "INSERT INTO \"APP\".\"NOTES\" (\"ID\", \"COMMENT\") VALUES (1, 'seed');\n" + lobBlock + "COMMIT;\n",
				wantOK: 3,
			},
			{
				name:   "merge_when_not_matched_insert_col_list",
				script: "INSERT INTO t VALUES (1);\nBEGIN MERGE INTO t USING s ON (t.id = s.id) WHEN NOT MATCHED THEN INSERT (id) VALUES (1); END;\n/\nCOMMIT;\n",
				wantOK: 3,
			},
			{
				name:   "top_level_unrestricted_proc_when_idle",
				script: "BEGIN custom_proc(); END;\n/\nCOMMIT;\n",
				wantOK: 2,
			},
		}
		for _, tc := range safeCases {
			conn := newMockOracleTransferConn()
			res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
				TaskID: "ora-safe-" + tc.name, Dialect: dto.EngineOracle, Schema: "APP",
				FilePath: writeFile("ora_safe_"+tc.name+".sql", tc.script),
			})
			if err != nil {
				t.Fatalf("%s transport error: %v", tc.name, err)
			}
			if res.Status != dto.TransferStatusSucceeded || res.ExecutedSucceededStmts != tc.wantOK {
				t.Fatalf("%s expected succeeded (%d stmts), got %+v", tc.name, tc.wantOK, res)
			}
		}

		// 1b. Full export -> import round-trip of small BLOB row followed by large BLOB row in a table
		// with a column named "DBMS_SQL" AND a TIMESTAMP(6) WITH LOCAL TIME ZONE column (CAST ... WITH LOCAL TIME ZONE).
		expConn := newMockOracleTransferConn()
		expConn.specs["LOB_DOCS"] = &driver.ExportTableSpec{
			Database: "FREEPDB1", Schema: "APP", Table: "LOB_DOCS", IsTransactional: true,
			CreateTableSQL: `CREATE TABLE "APP"."LOB_DOCS" ("ID" NUMBER PRIMARY KEY, "CREATED_LTZ" TIMESTAMP(6) WITH LOCAL TIME ZONE, "DBMS_SQL" BLOB)`,
			Columns: []driver.ExportColumnSpec{
				{Name: "ID", DatabaseType: "NUMBER", Kind: dto.KindInt},
				{Name: "CREATED_LTZ", DatabaseType: "TIMESTAMP(6) WITH LOCAL TIME ZONE", Kind: dto.KindDateTime},
				{Name: "DBMS_SQL", DatabaseType: "BLOB", Kind: dto.KindBinary},
			},
		}
		expConn.streams["LOB_DOCS"] = &mockTransferRowStream{
			cols: []dto.ColumnMeta{
				{Name: "ID", DatabaseType: "NUMBER"},
				{Name: "CREATED_LTZ", DatabaseType: "TIMESTAMP(6) WITH LOCAL TIME ZONE"},
				{Name: "DBMS_SQL", DatabaseType: "BLOB"},
			},
			rows: [][]dto.CellValue{
				{{Kind: dto.KindInt, Text: "1"}, {Kind: dto.KindDateTime, Text: "2026-07-01 10:20:30.123456 +00:00"}, {Kind: dto.KindBinary}},
				{{Kind: dto.KindInt, Text: "2"}, {Kind: dto.KindDateTime, Text: "2026-07-01 10:20:31.654321 +00:00"}, {Kind: dto.KindBinary}},
			},
			blobs: map[int]map[int][]byte{
				0: {2: []byte{0x01, 0x02, 0x03}},
				1: {2: bytes.Repeat([]byte{0x7A}, 2048)},
			},
		}
		dbmsColSQL := filepath.Join(tmp, "ora_dbms_sql_col.sql")
		expRes, err := ExportTablesSQL(context.Background(), expConn, ExportOptions{
			TaskID: "ora-exp-dbms-col", Dialect: dto.EngineOracle, Database: "FREEPDB1", Schema: "APP",
			Tables: []string{"LOB_DOCS"}, FilePath: dbmsColSQL, IncludeDDL: true, IncludeData: true,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded {
			t.Fatalf("export column named DBMS_SQL + TSLTZ failed: res=%+v err=%v", expRes, err)
		}
		impDBMSConn := newMockOracleTransferConn()
		impDBMSRes, err := ImportSQLFile(context.Background(), impDBMSConn, ImportOptions{
			TaskID: "ora-imp-dbms-col", Dialect: dto.EngineOracle, Schema: "APP", FilePath: dbmsColSQL,
		})
		if err != nil || impDBMSRes.Status != dto.TransferStatusSucceeded || impDBMSRes.ExecutedSucceededStmts != 4 {
			t.Fatalf("import column named DBMS_SQL + TSLTZ (CREATE + small BLOB + large BLOB PL/SQL + COMMIT) must succeed, got res=%+v err=%v", impDBMSRes, err)
		}

		// 2. Unsafe PL/SQL blocks inside open tx rejected BEFORE dispatch + open tx rolled back.
		unsafeCases := []struct {
			name  string
			block string
		}{
			{"execute_immediate", "BEGIN EXECUTE IMMEDIATE 'CREATE TABLE leak (id NUMBER)'; END;\n/"},
			{"labeled_commit", "<<lbl>> BEGIN COMMIT; END;\n/"},
			{"custom_proc_parens", "BEGIN custom_proc(); END;\n/"},
			{"custom_proc_no_parens", "BEGIN custom_proc; END;\n/"},
			{"pragma_autonomous", "DECLARE PRAGMA AUTONOMOUS_TRANSACTION; BEGIN NULL; END;\n/"},
			{"set_transaction_in_block", "BEGIN SET TRANSACTION READ WRITE; END;\n/"},
			{"dbms_sql_call", "BEGIN DBMS_SQL.PARSE(1, 'DROP TABLE t', 1); END;\n/"},
			{"insert_arbitrary_func", "BEGIN INSERT INTO t (id) VALUES (app_fn(1)); END;\n/"},
			{"insert_zero_arg_func", "BEGIN INSERT INTO t (id) VALUES (evil_zero_arg_fn); END;\n/"},
			{"insert_subquery", "BEGIN INSERT INTO t (id) SELECT 1 FROM DUAL; END;\n/"},
			{"update_arbitrary_func", "BEGIN UPDATE t SET v = app_fn(1); END;\n/"},
			{"delete_subquery", "BEGIN DELETE FROM t WHERE id IN (SELECT id FROM s); END;\n/"},
			{"merge_insert_arbitrary_func", "BEGIN MERGE INTO t USING s ON (t.id = s.id) WHEN NOT MATCHED THEN INSERT (id) VALUES (app_fn(1)); END;\n/"},
			{"unqualified_dbms_lob", "DECLARE v_lob_0 BLOB; BEGIN DBMS_LOB.CREATETEMPORARY(v_lob_0, TRUE, SYS.DBMS_LOB.CALL); SYS.DBMS_LOB.FREETEMPORARY(v_lob_0); END;\n/"},
			{"unqualified_dbms_lob_duration", "DECLARE v_lob_0 BLOB; BEGIN SYS.DBMS_LOB.CREATETEMPORARY(v_lob_0, TRUE, DBMS_LOB.CALL); SYS.DBMS_LOB.FREETEMPORARY(v_lob_0); END;\n/"},
			{"quoted_sys_dbms_lob", "DECLARE v_lob_0 BLOB; BEGIN \"sys\".\"DBMS_LOB\".CREATETEMPORARY(v_lob_0, TRUE, SYS.DBMS_LOB.CALL); SYS.DBMS_LOB.FREETEMPORARY(v_lob_0); END;\n/"},
		}
		for _, tc := range unsafeCases {
			conn := newMockOracleTransferConn()
			script := "INSERT INTO t VALUES (1);\n" + tc.block + "\nCOMMIT;\n"
			res, err := ImportSQLFile(context.Background(), conn, ImportOptions{
				TaskID: "ora-unsafe-" + tc.name, Dialect: dto.EngineOracle, Schema: "APP",
				FilePath: writeFile("ora_unsafe_"+tc.name+".sql", script),
			})
			if err != nil {
				t.Fatalf("%s transport error: %v", tc.name, err)
			}
			if res.Status != dto.TransferStatusFailed || !res.TxRolledBackOnError ||
				len(res.Errors) != 1 || res.Errors[0].ErrorCode != dto.ErrUnsupported || res.Errors[0].Line != 2 {
				t.Fatalf("%s expected ERR_UNSUPPORTED at line 2 + rollback, got %+v", tc.name, res)
			}
			if conn.importRollbacks.Load() != 1 || len(conn.importExecuted) != 1 {
				t.Fatalf("%s unsafe PL/SQL block must NEVER be dispatched (rollbacks=%d exec=%v)", tc.name, conn.importRollbacks.Load(), conn.importExecuted)
			}
		}

		// 3. Labeled PL/SQL block, SAVEPOINT, SET TRANSACTION, and SET CONSTRAINTS mark inTx=true
		// even when InspectTxState returns ConnTxUnknown, pre-rejecting subsequent DDL.
		fallbackCases := []struct {
			name     string
			script   string
			wantLine int
		}{
			{"labeled_plsql", "<<lbl>>\nBEGIN\n  INSERT INTO t VALUES (1);\nEND;\n/\nCREATE TABLE leak (id NUMBER);\n", 6},
			{"savepoint", "SAVEPOINT sp1;\nCREATE TABLE leak (id NUMBER);\n", 2},
			{"set_transaction", "SET TRANSACTION READ WRITE;\nCREATE TABLE leak (id NUMBER);\n", 2},
			{"set_constraints", "SET CONSTRAINTS ALL DEFERRED;\nCREATE TABLE leak (id NUMBER);\n", 2},
		}
		for _, tc := range fallbackCases {
			connFb := newMockOracleTransferConn()
			connFb.importExecFn = func(sql string) (driver.ExecFact, bool, error) {
				connFb.mu.Lock()
				connFb.txState = driver.ConnTxUnknown
				connFb.mu.Unlock()
				return driver.ExecFact{AffectedRows: 1}, true, nil
			}
			resFb, err := ImportSQLFile(context.Background(), connFb, ImportOptions{
				TaskID: "ora-fb-" + tc.name, Dialect: dto.EngineOracle, Schema: "APP",
				FilePath: writeFile("ora_fb_"+tc.name+".sql", tc.script),
			})
			if err != nil {
				t.Fatalf("%s transport error: %v", tc.name, err)
			}
			if resFb.Status != dto.TransferStatusFailed || len(resFb.Errors) != 1 ||
				resFb.Errors[0].ErrorCode != dto.ErrUnsupported || resFb.Errors[0].Line != tc.wantLine || len(connFb.importExecuted) != 1 {
				t.Fatalf("%s must set inTx=true fallback and pre-reject DDL at line %d, got res=%+v exec=%v", tc.name, tc.wantLine, resFb, connFb.importExecuted)
			}
		}
	})
}
