package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	moderncsqlite "modernc.org/sqlite"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func openTestSQLiteConn(t *testing.T, filePath string, readOnly bool) *Conn {
	t.Helper()
	opener := NewOpener()
	raw, err := opener.Open(context.Background(), driver.ResolvedConfig{
		Engine:   dto.EngineSQLite,
		FilePath: filePath,
		ReadOnly: readOnly,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	c := raw.(*Conn)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestSQLiteInspectTableForExport_FullMetadataSeparation(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	ddls := []string{
		`CREATE TABLE parent (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL UNIQUE,
			email TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX idx_parent_email ON parent(email)`,
		`CREATE INDEX sqliteXautoindexY_email ON parent(code, email)`,
		`INSERT INTO parent(id, code, email) VALUES (10, 'p1', 'a@example.com'), (42, 'p2', 'b@example.com')`,
		`UPDATE sqlite_sequence SET seq = 100 WHERE name = 'parent'`,
		`CREATE TABLE order_audit (
			audit_id INTEGER PRIMARY KEY AUTOINCREMENT,
			order_id INTEGER NOT NULL
		)`,
		`CREATE TABLE orders (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			parent_id INTEGER NOT NULL REFERENCES PARENT(id),
			parent_email TEXT REFERENCES parent(email),
			qty INTEGER NOT NULL,
			unit_price INTEGER NOT NULL,
			total_virtual INTEGER GENERATED ALWAYS AS (qty * unit_price) VIRTUAL,
			total_stored INTEGER GENERATED ALWAYS AS (qty * unit_price) STORED
		)`,
		`CREATE INDEX idx_orders_parent ON orders(parent_id)`,
		`CREATE TRIGGER trg_orders_audit AFTER INSERT ON orders
		BEGIN
			INSERT INTO order_audit(order_id) VALUES (NEW.id);
		END`,
		`CREATE TABLE node_self (
			id INTEGER PRIMARY KEY,
			parent_id INTEGER REFERENCES node_self(id)
		)`,
		`CREATE VIEW v_orders AS SELECT id, parent_id FROM orders`,
	}
	for _, stmt := range ddls {
		if _, err := c.Exec(ctx, driver.BoundStatement{SQL: stmt}); err != nil {
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}

	// 1. Parent table: inline UNIQUE must NOT duplicate into StandaloneIndexes; idx_parent_email MUST be kept; sqlite_sequence == 100.
	parentSpec, err := c.InspectTableForExport(ctx, "main", "", "parent")
	if err != nil {
		t.Fatalf("InspectTableForExport(parent) failed: %v", err)
	}
	if parentSpec.StorageEngine != "SQLite" || !parentSpec.IsTransactional {
		t.Fatalf("unexpected engine/tx flags: %+v", parentSpec)
	}
	if len(parentSpec.UnsupportedReasons) != 0 {
		t.Fatalf("unexpected unsupported reasons: %v", parentSpec.UnsupportedReasons)
	}
	if !strings.HasPrefix(parentSpec.CreateTableSQL, "CREATE TABLE parent") || !strings.HasSuffix(parentSpec.CreateTableSQL, ";") {
		t.Fatalf("unexpected CreateTableSQL: %q", parentSpec.CreateTableSQL)
	}
	if len(parentSpec.StandaloneIndexes) != 2 ||
		!strings.Contains(parentSpec.StandaloneIndexes[0], "idx_parent_email") ||
		!strings.Contains(parentSpec.StandaloneIndexes[1], "sqliteXautoindexY_email") {
		t.Fatalf("expected idx_parent_email & sqliteXautoindexY_email in StandaloneIndexes (excluding real sqlite_autoindex_*), got %v", parentSpec.StandaloneIndexes)
	}
	if parentSpec.SQLiteSeqValue == nil || *parentSpec.SQLiteSeqValue != 100 {
		t.Fatalf("expected SQLiteSeqValue=100, got %v", parentSpec.SQLiteSeqValue)
	}
	if len(parentSpec.Columns) != 3 || !parentSpec.Columns[0].AutoIncrement || parentSpec.Columns[1].AutoIncrement {
		t.Fatalf("unexpected parent columns: %+v", parentSpec.Columns)
	}

	// 2. Child table orders: FK parent canonicalized to "parent", generated cols flagged, trigger separated from CREATE TABLE.
	ordersSpec, err := c.InspectTableForExport(ctx, "", "", "orders")
	if err != nil {
		t.Fatalf("InspectTableForExport(orders) failed: %v", err)
	}
	if len(ordersSpec.ForeignKeyParents) != 1 || ordersSpec.ForeignKeyParents[0] != "parent" {
		t.Fatalf("expected canonical ForeignKeyParents=[parent], got %v", ordersSpec.ForeignKeyParents)
	}
	if len(ordersSpec.StandaloneIndexes) != 1 || !strings.Contains(ordersSpec.StandaloneIndexes[0], "idx_orders_parent") {
		t.Fatalf("unexpected orders StandaloneIndexes: %v", ordersSpec.StandaloneIndexes)
	}
	if len(ordersSpec.PostDataTriggers) != 1 || !strings.Contains(ordersSpec.PostDataTriggers[0], "trg_orders_audit") {
		t.Fatalf("unexpected orders PostDataTriggers: %v", ordersSpec.PostDataTriggers)
	}
	if strings.Contains(ordersSpec.CreateTableSQL, "trg_orders_audit") || strings.Contains(ordersSpec.CreateTableSQL, "idx_orders_parent") {
		t.Fatalf("CreateTableSQL must not mix triggers or standalone indexes: %q", ordersSpec.CreateTableSQL)
	}
	genCols := map[string]bool{}
	for _, col := range ordersSpec.Columns {
		if col.IsGenerated {
			genCols[col.Name] = true
		}
	}
	if !genCols["total_virtual"] || !genCols["total_stored"] || len(genCols) != 2 {
		t.Fatalf("expected total_virtual & total_stored generated, got %+v", ordersSpec.Columns)
	}

	// 3. Self-referencing FK must appear in ForeignKeyParents for cycle detection.
	selfSpec, err := c.InspectTableForExport(ctx, "main", "", "node_self")
	if err != nil {
		t.Fatalf("InspectTableForExport(node_self) failed: %v", err)
	}
	if len(selfSpec.ForeignKeyParents) != 1 || selfSpec.ForeignKeyParents[0] != "node_self" {
		t.Fatalf("expected self-FK ForeignKeyParents=[node_self], got %v", selfSpec.ForeignKeyParents)
	}

	// 4. Views must report UnsupportedReasons cleanly.
	viewSpec, err := c.InspectTableForExport(ctx, "main", "", "v_orders")
	if err != nil {
		t.Fatalf("InspectTableForExport(v_orders) unexpected error: %v", err)
	}
	if len(viewSpec.UnsupportedReasons) == 0 {
		t.Fatalf("expected view to be blocked via UnsupportedReasons")
	}

	// 5. Missing table returns ErrNotFound.
	_, err = c.InspectTableForExport(ctx, "main", "", "no_such_table")
	if err == nil {
		t.Fatalf("expected ErrNotFound for missing table")
	}
}

func TestSQLiteStreamTableForExport_PairedAndWide1005Cols(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	// 1. Standard table (<= 1000 cols): test storage classes, datetime text fidelity, >64KiB text & >64B blob capture.
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: `
		CREATE TABLE fidelity (
			id INTEGER PRIMARY KEY,
			dt DATETIME,
			num_as_text INTEGER,
			code_txt TEXT,
			big_txt TEXT,
			bin_col BLOB,
			real_col REAL
		)`}); err != nil {
		t.Fatalf("create fidelity table: %v", err)
	}
	longText := strings.Repeat("a\\b'c\n", 15000) // > 64 KiB
	bigBlob := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 40) // 160 bytes (> 64 B)
	if _, err := c.Exec(ctx, driver.BoundStatement{
		SQL:  `INSERT INTO fidelity(id, dt, num_as_text, code_txt, big_txt, bin_col, real_col) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		Args: []any{int64(1), "2026-05-01 08:00:00", "text-in-int-col", "0042", longText, bigBlob, 3.5},
	}); err != nil {
		t.Fatalf("insert fidelity row: %v", err)
	}

	stream, err := c.StreamTableForExport(ctx, "main", "", "fidelity", []string{"id", "dt", "num_as_text", "code_txt", "big_txt", "bin_col", "real_col"})
	if err != nil {
		t.Fatalf("StreamTableForExport(fidelity): %v", err)
	}
	defer stream.Close()

	blobs := map[string][]byte{}
	seq := 0
	reg := func(_, _ string, data []byte) string {
		seq++
		ref := fmt.Sprintf("b%d", seq)
		cp := make([]byte, len(data))
		copy(cp, data)
		blobs[ref] = cp
		return ref
	}
	row, ok, err := stream.Next(reg)
	if err != nil || !ok {
		t.Fatalf("stream.Next failed: ok=%v err=%v", ok, err)
	}
	if row[0].StorageClass != "integer" || row[0].Text != "1" {
		t.Fatalf("col id mismatch: %+v", row[0])
	}
	if row[1].StorageClass != "text" || row[1].Text != "2026-05-01 08:00:00" {
		t.Fatalf("col dt must preserve raw text without time.Time reformat: %+v", row[1])
	}
	if row[2].StorageClass != "text" || row[2].Text != "text-in-int-col" {
		t.Fatalf("col num_as_text must preserve text storage class: %+v", row[2])
	}
	if row[3].StorageClass != "text" || row[3].Text != "0042" {
		t.Fatalf("col code_txt must preserve leading-zero text: %+v", row[3])
	}
	if !row[4].Truncated || row[4].StreamRef == "" || string(blobs[row[4].StreamRef]) != longText {
		t.Fatalf("long text blob capture mismatch: truncated=%v ref=%q len=%d", row[4].Truncated, row[4].StreamRef, len(blobs[row[4].StreamRef]))
	}
	if !row[5].Truncated || row[5].StreamRef == "" || !bytes.Equal(blobs[row[5].StreamRef], bigBlob) {
		t.Fatalf("binary blob capture mismatch: truncated=%v ref=%q", row[5].Truncated, row[5].StreamRef)
	}
	if row[6].StorageClass != "real" || row[6].Text != "3.5" {
		t.Fatalf("col real mismatch: %+v", row[6])
	}
	_ = stream.Close()

	// 2. Wide table (1005 columns > maxPairedTypeofCols): must NOT hit SQLite's 2000-column limit and must preserve storage classes.
	const wideCols = 1005
	var colDefs, colNames, placeholders []string
	vals := make([]any, wideCols)
	for i := 0; i < wideCols; i++ {
		name := fmt.Sprintf("c%04d", i)
		colNames = append(colNames, name)
		placeholders = append(placeholders, "?")
		switch i {
		case 0:
			colDefs = append(colDefs, name+" INTEGER PRIMARY KEY")
			vals[i] = int64(7)
		case 1:
			colDefs = append(colDefs, name+" DATETIME")
			vals[i] = "2026-12-05 03:30:00"
		case 2:
			colDefs = append(colDefs, name+" BLOB")
			vals[i] = []byte{0x01, 0x02, 0xFF}
		case 3:
			colDefs = append(colDefs, name+" REAL")
			vals[i] = 1.25
		case 1004:
			colDefs = append(colDefs, name+" TEXT")
			vals[i] = "tail-col-value"
		default:
			colDefs = append(colDefs, name+" TEXT")
			vals[i] = nil
		}
	}
	if _, err := c.Exec(ctx, driver.BoundStatement{
		SQL: "CREATE TABLE wide_1005 (" + strings.Join(colDefs, ", ") + ")",
	}); err != nil {
		t.Fatalf("create wide_1005: %v", err)
	}
	if _, err := c.Exec(ctx, driver.BoundStatement{
		SQL:  "INSERT INTO wide_1005 VALUES (" + strings.Join(placeholders, ", ") + ")",
		Args: vals,
	}); err != nil {
		t.Fatalf("insert wide_1005: %v", err)
	}

	wStream, err := c.StreamTableForExport(ctx, "main", "", "wide_1005", colNames)
	if err != nil {
		t.Fatalf("StreamTableForExport(wide_1005) failed: %v", err)
	}
	defer wStream.Close()

	wRow, ok, err := wStream.Next(reg)
	if err != nil || !ok {
		t.Fatalf("wide_1005 Next failed: ok=%v err=%v", ok, err)
	}
	if len(wRow) != wideCols {
		t.Fatalf("wide_1005 col count = %d, want %d", len(wRow), wideCols)
	}
	if wRow[0].StorageClass != "integer" || wRow[0].Text != "7" {
		t.Fatalf("wide[0] mismatch: %+v", wRow[0])
	}
	if wRow[1].StorageClass != "text" || wRow[1].Text != "2026-12-05 03:30:00" {
		t.Fatalf("wide[1] DATETIME text mismatch: %+v", wRow[1])
	}
	if wRow[2].StorageClass != "blob" || wRow[2].Kind != dto.KindBinary {
		t.Fatalf("wide[2] blob mismatch: %+v", wRow[2])
	}
	if wRow[3].StorageClass != "real" || wRow[3].Text != "1.25" {
		t.Fatalf("wide[3] real mismatch: %+v", wRow[3])
	}
	if wRow[4].Kind != dto.KindNull || wRow[4].StorageClass != "null" {
		t.Fatalf("wide[4] null mismatch: %+v", wRow[4])
	}
	if wRow[1004].StorageClass != "text" || wRow[1004].Text != "tail-col-value" {
		t.Fatalf("wide[1004] mismatch: %+v", wRow[1004])
	}
}

func TestSQLiteInspectTxState_IdleBeginSavepointReadOnly(t *testing.T) {
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "tx_state.db")
	if err := os.WriteFile(dbFile, nil, 0600); err != nil {
		t.Fatalf("create empty db file: %v", err)
	}

	// Create schema first via rw connection.
	rw := openTestSQLiteConn(t, dbFile, false)
	ctx := context.Background()
	if _, err := rw.Exec(ctx, driver.BoundStatement{SQL: "CREATE TABLE t (id INTEGER PRIMARY KEY)"}); err != nil {
		t.Fatalf("create t: %v", err)
	}

	beforeRB := rw.RollbackCount()
	st, err := rw.InspectTxState(ctx)
	if err != nil || st != driver.ConnTxIdle {
		t.Fatalf("idle state = (%q, %v), want idle", st, err)
	}
	if rw.RollbackCount() != beforeRB {
		t.Fatalf("InspectTxState must not fire rollback hook when idle")
	}

	// Explicit BEGIN -> ConnTxInTx, active write preserved.
	if _, err := rw.Exec(ctx, driver.BoundStatement{SQL: "BEGIN"}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if _, err := rw.Exec(ctx, driver.BoundStatement{SQL: "INSERT INTO t VALUES (1)"}); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	st, err = rw.InspectTxState(ctx)
	if err != nil || st != driver.ConnTxInTx {
		t.Fatalf("in BEGIN state = (%q, %v), want in_tx", st, err)
	}
	if _, err := rw.Exec(ctx, driver.BoundStatement{SQL: "COMMIT"}); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	st, err = rw.InspectTxState(ctx)
	if err != nil || st != driver.ConnTxIdle {
		t.Fatalf("after COMMIT state = (%q, %v), want idle", st, err)
	}

	// Outermost SAVEPOINT -> ConnTxInTx, RELEASE -> ConnTxIdle.
	if _, err := rw.Exec(ctx, driver.BoundStatement{SQL: "SAVEPOINT sp1"}); err != nil {
		t.Fatalf("SAVEPOINT: %v", err)
	}
	st, err = rw.InspectTxState(ctx)
	if err != nil || st != driver.ConnTxInTx {
		t.Fatalf("in outermost SAVEPOINT state = (%q, %v), want in_tx", st, err)
	}
	if _, err := rw.Exec(ctx, driver.BoundStatement{SQL: "RELEASE sp1"}); err != nil {
		t.Fatalf("RELEASE: %v", err)
	}
	st, err = rw.InspectTxState(ctx)
	if err != nil || st != driver.ConnTxIdle {
		t.Fatalf("after RELEASE state = (%q, %v), want idle", st, err)
	}

	// Read-only connection: InspectTxState must also return ConnTxIdle cleanly.
	ro := openTestSQLiteConn(t, dbFile, true)
	st, err = ro.InspectTxState(ctx)
	if err != nil || st != driver.ConnTxIdle {
		t.Fatalf("read-only idle state = (%q, %v), want idle", st, err)
	}
}

func TestSQLiteAbortInFlight_InterruptsLongQueryWithoutClosing(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()

	errCh := make(chan error, 1)
	go func() {
		stream, err := c.Query(ctx, driver.BoundStatement{
			SQL: "WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r WHERE x < 50000000) SELECT SUM(x) FROM r",
		})
		if err != nil {
			errCh <- err
			return
		}
		defer stream.Close()
		_, _, nerr := stream.Next(nil)
		errCh <- nerr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		c.cancelMu.Lock()
		active := c.activeCancel != nil
		c.cancelMu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for SQLite query to register activeCancel")
		}
		time.Sleep(2 * time.Millisecond)
	}
	c.AbortInFlight()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("expected long recursive query to be interrupted")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("AbortInFlight failed to interrupt SQLite query in time")
	}

	// Connection must remain alive (AbortInFlight never calls Close).
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("connection should still be alive after AbortInFlight: %v", err)
	}
}

func TestSQLiteClassifyConstraintErrorPreservesCauseAndSQLState(t *testing.T) {
	c := openTestSQLiteConn(t, ":memory:", false)
	ctx := context.Background()
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: "CREATE TABLE u (id INTEGER PRIMARY KEY)"}); err != nil {
		t.Fatalf("create u: %v", err)
	}
	if _, err := c.Exec(ctx, driver.BoundStatement{SQL: "INSERT INTO u VALUES (1)"}); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	_, err := c.Exec(ctx, driver.BoundStatement{SQL: "INSERT INTO u VALUES (1)"})
	var appErr *dto.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *dto.AppError, got %v", err)
	}
	if appErr.Code != dto.ErrInternal || appErr.SQLState != "23000" {
		t.Fatalf("expected Code=ErrInternal SQLState=23000, got Code=%s SQLState=%q", appErr.Code, appErr.SQLState)
	}
	var sqlErr *moderncsqlite.Error
	if !errors.As(err, &sqlErr) || (sqlErr.Code()&0xff) != sqlitePrimaryConstraint {
		t.Fatalf("expected wrapped *moderncsqlite.Error with primary code 19, got %v", err)
	}
}
