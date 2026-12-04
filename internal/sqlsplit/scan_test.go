package sqlsplit

import (
	"errors"
	"io"
	"strings"
	"testing"

	"hesper/internal/dto"
)

func collectScan(t *testing.T, src string, dialect Dialect, opts ScanOptions) ([]Statement, error) {
	t.Helper()
	var out []Statement
	err := Scan(strings.NewReader(src), dialect, opts, func(st Statement) error {
		out = append(out, st)
		return nil
	})
	return out, err
}

func assertStmtParity(t *testing.T, label string, got, want []Statement) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: stmt count = %d, want %d\ngot=%#v\nwant=%#v", label, len(got), len(want), got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Text != w.Text ||
			g.StartOffset != w.StartOffset ||
			g.EndOffset != w.EndOffset ||
			g.StartLine != w.StartLine ||
			g.EndLine != w.EndLine ||
			g.Kind != w.Kind ||
			g.FirstWord != w.FirstWord ||
			g.MutatesData != w.MutatesData ||
			g.ReturnsRows != w.ReturnsRows ||
			g.StartsNextTx != w.StartsNextTx ||
			g.SplitError != w.SplitError {
			t.Fatalf("%s stmt[%d] mismatch:\ngot =%+v\nwant=%+v", label, i, g, w)
		}
	}
}

func TestScanParityWithSplitAcrossChunkBoundaries(t *testing.T) {
	cases := []struct {
		name    string
		dialect Dialect
		sql     string
	}{
		{
			name:    "MySQL quotes, comments, executable comments, DELIMITER // routine",
			dialect: DialectMySQL,
			sql: strings.Join([]string{
				"-- leading comment",
				"# hash comment with ; inside",
				"/*!50001 SET @saved_cs = @@character_set_client */;",
				"INSERT INTO `t;1` (`a`, `b`) VALUES ('it''s a \\'test\\';\\nline2', CONVERT(X'615C62' USING utf8mb4));",
				"DELIMITER //",
				"CREATE TRIGGER tr_audit AFTER INSERT ON `orders` FOR EACH ROW",
				"BEGIN",
				"  INSERT INTO `order_audit` VALUES (NEW.id, 'semi;inside');",
				"END //",
				"DELIMITER ;",
				"SELECT 1; /* block ; comment */ SELECT 2;",
			}, "\n"),
		},
		{
			name:    "PostgreSQL dollar-quoting, nested block comments, E-string multiline continuation, BEGIN ATOMIC",
			dialect: DialectPostgres,
			sql: strings.Join([]string{
				"/* outer /* nested ; comment */ still outer */",
				"CREATE FUNCTION f_test() RETURNS text LANGUAGE plpgsql AS $fn_body$",
				"BEGIN",
				"  RETURN 'semi;inside' || $$nested;dollar$$;",
				"END;",
				"$fn_body$;",
				"SELECT E'hello\\';still\\'in'",
				"  -- comment between multiline PG continuation segments",
				"  '\\nworld;end';",
				"CREATE FUNCTION f_sql() RETURNS int LANGUAGE SQL BEGIN ATOMIC SELECT 1; RETURN 2; END;",
				"INSERT INTO \"app\".\"users\" VALUES (1, '测试中文🎉');",
			}, "\n"),
		},
		{
			name:    "SQLite bracket identifiers, CREATE TRIGGER ... BEGIN ... END;, multi-statements",
			dialect: DialectSQLite,
			sql: strings.Join([]string{
				"-- SQLite script",
				"CREATE TABLE [my;table] ([id] INTEGER PRIMARY KEY, [note] TEXT);",
				"CREATE TRIGGER tr_orders AFTER INSERT ON [my;table]",
				"BEGIN",
				"  INSERT INTO audit_log(msg) VALUES ('inserted;row');",
				"  UPDATE stats SET cnt = cnt + 1;",
				"END;",
				"INSERT INTO [my;table] VALUES (1, 'a''b;c');",
			}, "\n"),
		},
	}

	chunkSizes := []int{1, 2, 3, 5, 7, 13, 64, 4096, 65536}
	for _, tc := range cases {
		want := Split(tc.sql, tc.dialect)
		if len(want) == 0 {
			t.Fatalf("%s: Split returned 0 statements", tc.name)
		}
		for _, cs := range chunkSizes {
			got, err := collectScan(t, tc.sql, tc.dialect, ScanOptions{ChunkSize: cs})
			if err != nil {
				t.Fatalf("%s chunk=%d: unexpected err: %v", tc.name, cs, err)
			}
			assertStmtParity(t, tc.name, got, want)
		}
	}
}

func TestScanStripsUTF8BOMAndSkipsCommentOnly(t *testing.T) {
	bom := "\xEF\xBB\xBF"
	src := bom + "-- header comment\n/* block comment */\n\nSELECT 1;\n-- trailing only\n"
	for _, cs := range []int{1, 2, 3, 64} {
		stmts, err := collectScan(t, src, DialectMySQL, ScanOptions{ChunkSize: cs})
		if err != nil {
			t.Fatalf("chunk=%d: %v", cs, err)
		}
		if len(stmts) != 1 || stmts[0].Text != "SELECT 1" || stmts[0].StartLine != 4 {
			t.Fatalf("chunk=%d: unexpected stmts: %+v", cs, stmts)
		}
	}

	// Comment-only file yields 0 statements and nil error.
	empty, err := collectScan(t, bom+"-- only comment\n/* block */\n   \n", DialectPostgres, ScanOptions{ChunkSize: 4})
	if err != nil || len(empty) != 0 {
		t.Fatalf("comment-only file: stmts=%+v err=%v", empty, err)
	}
}

func TestScanLargeAcross64KBChunkBoundary(t *testing.T) {
	// Place quotes, dollar-quotes, and delimiter right across the 65536-byte boundary.
	pad := strings.Repeat("a", 65530)
	sqlPG := "INSERT INTO t VALUES ($tag$" + pad + ";still_in_tag$tag$);\nSELECT 42;"
	want := Split(sqlPG, DialectPostgres)
	got, err := collectScan(t, sqlPG, DialectPostgres, ScanOptions{ChunkSize: 65536})
	if err != nil {
		t.Fatalf("64KB PG dollar-quote scan failed: %v", err)
	}
	assertStmtParity(t, "PG 64KB dollar-quote", got, want)

	sqlMy := "DELIMITER //\nINSERT INTO t VALUES ('" + pad + "//still_in_str') //\nDELIMITER ;\nSELECT 99;"
	wantMy := Split(sqlMy, DialectMySQL)
	gotMy, err := collectScan(t, sqlMy, DialectMySQL, ScanOptions{ChunkSize: 65536})
	if err != nil {
		t.Fatalf("64KB MySQL DELIMITER scan failed: %v", err)
	}
	assertStmtParity(t, "MySQL 64KB DELIMITER", gotMy, wantMy)
}

func TestScanMaxStmtBytesEnforced(t *testing.T) {
	src := "SELECT 1;\nINSERT INTO t VALUES ('" + strings.Repeat("x", 200) + "');\nSELECT 2;"
	var seen []string
	err := Scan(strings.NewReader(src), DialectPostgres, ScanOptions{MaxStmtBytes: 128, ChunkSize: 16}, func(st Statement) error {
		seen = append(seen, st.Text)
		return nil
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrStatementTooLarge || ae.Line != 2 {
		t.Fatalf("expected ErrStatementTooLarge at line 2, got %v", err)
	}
	if len(seen) != 1 || seen[0] != "SELECT 1" {
		t.Fatalf("expected statement 1 emitted before oversized statement 2 rejected, got %v", seen)
	}
}

func TestScanRejectsUnsupportedDirectivesAndCopyFromStdin(t *testing.T) {
	cases := []struct {
		name     string
		dialect  Dialect
		sql      string
		wantLine int
		wantSeen int
	}{
		{
			name:     "PG COPY FROM stdin",
			dialect:  DialectPostgres,
			sql:      "CREATE TABLE t (id int);\nCOPY public.t (id) FROM stdin;\n1\n2\n\\.\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "PG COPY FROM STDIN WITH options",
			dialect:  DialectPostgres,
			sql:      "SELECT 1;\n\nCOPY \"app\".\"t\" FROM STDIN WITH (FORMAT csv);\n",
			wantLine: 3,
			wantSeen: 1,
		},
		{
			name:     "PG psql \\connect",
			dialect:  DialectPostgres,
			sql:      "SELECT 1;\n  \\connect other_db\nSELECT 2;\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "PG psql \\.",
			dialect:  DialectPostgres,
			sql:      "\\.\n",
			wantLine: 1,
			wantSeen: 0,
		},
		{
			name:     "PG psql \\set",
			dialect:  DialectPostgres,
			sql:      "-- comment\n\\set ON_ERROR_STOP on\nSELECT 1;",
			wantLine: 2,
			wantSeen: 0,
		},
		{
			name:     "PG psql \\i",
			dialect:  DialectPostgres,
			sql:      "SELECT 1;\n\\i other.sql\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "MySQL SOURCE command",
			dialect:  DialectMySQL,
			sql:      "SELECT 1;\nSOURCE /tmp/other.sql\nSELECT 2;",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "MySQL \\. command",
			dialect:  DialectMySQL,
			sql:      "-- header\n\\. /tmp/other.sql\n",
			wantLine: 2,
			wantSeen: 0,
		},
		{
			name:     "MySQL \\u command",
			dialect:  DialectMySQL,
			sql:      "SELECT 1;\n\\u other_db\n",
			wantLine: 2,
			wantSeen: 1,
		},
	}

	for _, tc := range cases {
		for _, cs := range []int{1, 7, 64} {
			var seen int
			err := Scan(strings.NewReader(tc.sql), tc.dialect, ScanOptions{ChunkSize: cs}, func(Statement) error {
				seen++
				return nil
			})
			var ae *dto.AppError
			if !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported || ae.Line != tc.wantLine {
				t.Fatalf("%s (chunk=%d): expected ErrUnsupported at line %d, got err=%v", tc.name, cs, tc.wantLine, err)
			}
			if seen != tc.wantSeen {
				t.Fatalf("%s (chunk=%d): seen=%d, want %d", tc.name, cs, seen, tc.wantSeen)
			}
		}
	}

	// Verify PG COPY ... TO stdout / FROM '/path' is NOT falsely rejected as COPY FROM stdin.
	stmts, err := collectScan(t, "COPY t TO STDOUT;", DialectPostgres, ScanOptions{ChunkSize: 5})
	if err != nil || len(stmts) != 1 {
		t.Fatalf("COPY TO STDOUT should not be rejected by COPY FROM stdin rule: stmts=%+v err=%v", stmts, err)
	}
}

func TestScanPropagatesCallbackAndReaderErrors(t *testing.T) {
	stopErr := errors.New("stop after first")
	calls := 0
	err := Scan(strings.NewReader("SELECT 1; SELECT 2; SELECT 3;"), DialectSQLite, ScanOptions{}, func(Statement) error {
		calls++
		return stopErr
	})
	if !errors.Is(err, stopErr) || calls != 1 {
		t.Fatalf("expected callback error on stmt 1, got calls=%d err=%v", calls, err)
	}

	boom := errors.New("disk read error")
	err = Scan(errReader{err: boom}, DialectMySQL, ScanOptions{}, func(Statement) error { return nil })
	if !errors.Is(err, boom) {
		t.Fatalf("expected reader error propagated, got %v", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

var _ io.Reader = errReader{}
