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
	case upper == "COMMIT" || upper == "ROLLBACK":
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

	// PG control-char escape string
	gotPGCtrl, err := FormatCellLiteral(dto.EnginePostgres, dto.CellValue{Kind: dto.KindString, Text: bsText}, col, nil)
	if err != nil || gotPGCtrl != `E'a\\b\n''c\\\\d'` {
		t.Fatalf("PG control string = (%q, %v)", gotPGCtrl, err)
	}

	// SQLite control-char char(...) concatenation (short) vs O(1) CAST(X'...' AS TEXT) (long UTF-8)
	// vs balanced O(log N) concat tree (long text with embedded NUL bytes) to stay under SQLITE_MAX_EXPR_DEPTH.
	gotSQLiteCtrl, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindString, Text: "a'b\r\nc", StorageClass: "text"}, col, nil)
	if err != nil || gotSQLiteCtrl != `'a''b' || char(13,10) || 'c'` {
		t.Fatalf("SQLite control string = (%q, %v)", gotSQLiteCtrl, err)
	}
	manyLines := strings.Repeat("line\r\n", 100)
	gotSQLiteMany, err := FormatCellLiteral(dto.EngineSQLite, dto.CellValue{Kind: dto.KindString, Text: manyLines, StorageClass: "text"}, col, nil)
	if err != nil || !strings.HasPrefix(gotSQLiteMany, "CAST(X'") || !strings.HasSuffix(gotSQLiteMany, "' AS TEXT)") {
		t.Fatalf("SQLite many-line UTF-8 must use O(1) CAST(X'...' AS TEXT), got %q err=%v", gotSQLiteMany, err)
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
	// Oracle rejected
	if _, _, _, err := ValidateExportArgs(dto.EngineOracle, []string{"t"}, true, true, false, 0, 0); err == nil || err.Code != dto.ErrUnsupported {
		t.Fatalf("Oracle export must fail with ErrUnsupported, got %v", err)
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
			for _, ex := range conn.executed {
				if strings.Contains(ex, "INSERT INTO t") || strings.Contains(ex, "XA START") || strings.Contains(ex, "autocommit = 0") || strings.Contains(ex, "PREPARE TRANSACTION") {
					t.Fatalf("blocked statement was sent to DB: %v", conn.executed)
				}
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
		if !slices.Contains(conn.executed, "ROLLBACK") {
			t.Fatalf("active tx must be rolled back after pre-rejection: %v", conn.executed)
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

	// 8. ReadBoundedSQLPreview strips UTF-8 BOM and caps at 20 lines / 8 KiB.
	var previewContent strings.Builder
	previewContent.WriteString("\xEF\xBB\xBF")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&previewContent, "-- line %d\n", i)
	}
	pPath := writeFile("bom_preview.sql", previewContent.String())
	text, size, truncated, err := ReadBoundedSQLPreview(pPath, PreviewMaxBytes, PreviewMaxLines)
	if err != nil || !truncated || size <= 0 || strings.HasPrefix(text, "\xEF\xBB\xBF") || len(strings.Split(text, "\n")) != 20 {
		t.Fatalf("unexpected ReadBoundedSQLPreview result: size=%d truncated=%v lines=%d err=%v", size, truncated, len(strings.Split(text, "\n")), err)
	}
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
				} else if u == "ROLLBACK" {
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
