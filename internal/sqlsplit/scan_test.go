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
		wantStart := strings.Index(src, "SELECT 1")
		if stmts[0].StartOffset != wantStart || stmts[0].EndOffset != wantStart+len("SELECT 1") {
			t.Fatalf("chunk=%d: BOM offset mismatch got [%d,%d), want [%d,%d)", cs, stmts[0].StartOffset, stmts[0].EndOffset, wantStart, wantStart+len("SELECT 1"))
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

func TestScanOraclePLSQLAndSlashTerminator(t *testing.T) {
	script := strings.Join([]string{
		"-- Oracle streaming SQL + PL/SQL script",
		`CREATE TABLE "APP"."ORDERS" ("ID" NUMBER PRIMARY KEY, "NOTE" VARCHAR2(200));`,
		`INSERT INTO "APP"."ORDERS" ("ID", "NOTE") VALUES (1, 'Tom & Jerry; ''quoted'' / line');`,
		`INSERT INTO "APP"."ORDERS" ("ID", "NOTE") VALUES (2, q'[&not_a_var; / still text]');`,
		`CREATE OR REPLACE TRIGGER "APP"."TR_ORDERS"`,
		`AFTER INSERT ON "APP"."ORDERS"`,
		`FOR EACH ROW`,
		`BEGIN`,
		`  -- / inside comment`,
		`  INSERT INTO "APP"."AUDIT_LOG" ("MSG") VALUES ('line1`,
		`/`,
		`line2; &in_string');`,
		`  INSERT INTO "APP"."AUDIT_LOG" ("MSG") VALUES (q'[`,
		`/`,
		`&in_qquote]');`,
		`END;`,
		`/`,
		`DECLARE`,
		`  l_b BLOB;`,
		`BEGIN`,
		`  DBMS_LOB.CREATETEMPORARY(l_b, TRUE);`,
		`  DBMS_LOB.WRITEAPPEND(l_b, 4, HEXTORAW('DEADBEEF'));`,
		`  INSERT INTO "APP"."BLOBS" VALUES (1, l_b);`,
		`  DBMS_LOB.FREETEMPORARY(l_b);`,
		`END;`,
		`  /  `,
		`<<outer_lbl>>`,
		`BEGIN`,
		`  NULL;`,
		`END outer_lbl;`,
		`/`,
		`SET TRANSACTION READ WRITE;`,
		`SELECT 10`,
		`/ 2`,
		`FROM DUAL;`,
		`COMMIT;`,
	}, "\n")

	for _, cs := range []int{1, 2, 3, 5, 7, 13, 64, 4096, 65536} {
		stmts, err := collectScan(t, script, DialectOracle, ScanOptions{ChunkSize: cs})
		if err != nil {
			t.Fatalf("Oracle script scan (chunk=%d) failed: %v", cs, err)
		}
		if len(stmts) != 9 {
			t.Fatalf("Oracle script scan (chunk=%d): got %d stmts, want 9: %#v", cs, len(stmts), stmts)
		}
		if stmts[0].Kind != KindDDL || !strings.HasPrefix(stmts[0].Text, `CREATE TABLE "APP"."ORDERS"`) {
			t.Fatalf("chunk=%d stmt[0] unexpected: %+v", cs, stmts[0])
		}
		if stmts[3].Kind != KindDDL || stmts[3].SplitError != "" || !strings.HasSuffix(stmts[3].Text, "END;") || strings.Contains(stmts[3].Text, "\n/\n") == false {
			// Trigger keeps internal '/' inside string literals and preserves trailing 'END;', strips terminator '/'
			t.Fatalf("chunk=%d stmt[3] trigger unexpected: %+v", cs, stmts[3])
		}
		if stmts[4].Kind != KindOther || !stmts[4].MutatesData || stmts[4].SplitError != "" || !strings.HasPrefix(stmts[4].Text, "DECLARE") || !strings.HasSuffix(stmts[4].Text, "END;") {
			t.Fatalf("chunk=%d stmt[4] anonymous DECLARE block unexpected: %+v", cs, stmts[4])
		}
		if stmts[5].Kind != KindOther || !stmts[5].MutatesData || stmts[5].SplitError != "" || !strings.HasPrefix(stmts[5].Text, "<<outer_lbl>>") || !strings.HasSuffix(stmts[5].Text, "END outer_lbl;") {
			t.Fatalf("chunk=%d stmt[5] labeled PL/SQL block unexpected: %+v", cs, stmts[5])
		}
		if stmts[6].Kind != KindSet || stmts[6].Text != "SET TRANSACTION READ WRITE" {
			t.Fatalf("chunk=%d stmt[6] SET TRANSACTION unexpected: %+v", cs, stmts[6])
		}
		if stmts[7].Kind != KindQuery || !strings.Contains(stmts[7].Text, "/ 2") {
			t.Fatalf("chunk=%d stmt[7] multiline division unexpected: %+v", cs, stmts[7])
		}
		if stmts[8].Kind != KindCommit || stmts[8].Text != "COMMIT" {
			t.Fatalf("chunk=%d stmt[8] COMMIT unexpected: %+v", cs, stmts[8])
		}
	}

	// Verify PL/SQL block spanning a 64KB chunk boundary and terminating with '/' at EOF (no trailing newline).
	pad := strings.Repeat("x", 65530)
	largePLSQL := "CREATE OR REPLACE TRIGGER \"APP\".\"TR_BIG\" AFTER INSERT ON \"APP\".\"T\" FOR EACH ROW\nBEGIN\n  INSERT INTO \"APP\".\"LOG\" VALUES ('" + pad + "');\nEND;\n/"
	stmts, err := collectScan(t, largePLSQL, DialectOracle, ScanOptions{ChunkSize: 65536})
	if err != nil || len(stmts) != 1 || stmts[0].SplitError != "" || !strings.HasSuffix(stmts[0].Text, "END;") {
		t.Fatalf("Oracle 64KB PL/SQL boundary failed: stmts=%d err=%v", len(stmts), err)
	}

	// Verify Split (SQL Editor) STILL fails closed on Oracle PL/SQL blocks without regression.
	editorStmts := Split("BEGIN NULL; END;", DialectOracle)
	if len(editorStmts) != 1 || editorStmts[0].SplitError == "" {
		t.Fatalf("Split(DialectOracle) must keep failing closed on PL/SQL in SQL Editor: %+v", editorStmts)
	}
}

func TestScanOracleRejectsSQLPlusAndStraySlashAndSubstVars(t *testing.T) {
	cases := []struct {
		name     string
		sql      string
		wantLine int
		wantSeen int
	}{
		{
			name:     "SET DEFINE OFF",
			sql:      "SET DEFINE OFF\nSELECT 1 FROM DUAL;\n",
			wantLine: 1,
			wantSeen: 0,
		},
		{
			name:     "SET SERVEROUTPUT ON",
			sql:      "SELECT 1 FROM DUAL;\n  SET SERVEROUTPUT ON\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "SPOOL directive",
			sql:      "SELECT 1 FROM DUAL;\nSPOOL /tmp/out.log\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "PROMPT directive",
			sql:      "-- header\nPROMPT loading rows\nINSERT INTO t VALUES (1);\n",
			wantLine: 2,
			wantSeen: 0,
		},
		{
			name:     "WHENEVER SQLERROR",
			sql:      "WHENEVER SQLERROR EXIT FAILURE\nSELECT 1 FROM DUAL;\n",
			wantLine: 1,
			wantSeen: 0,
		},
		{
			name:     "@script include",
			sql:      "SELECT 1 FROM DUAL;\n@other.sql\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "@@script include",
			sql:      "  @@nested.sql\n",
			wantLine: 1,
			wantSeen: 0,
		},
		{
			name:     "EXEC shortcut",
			sql:      "EXEC my_proc(1);\n",
			wantLine: 1,
			wantSeen: 0,
		},
		{
			name:     "stray standalone slash between statements",
			sql:      "SELECT 1 FROM DUAL;\n/\nSELECT 2 FROM DUAL;\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "standalone slash terminating non-PL/SQL statement",
			sql:      "INSERT INTO t VALUES (1)\n/\n",
			wantLine: 2,
			wantSeen: 0,
		},
		{
			name:     "unterminated PL/SQL block missing slash",
			sql:      "SELECT 1 FROM DUAL;\nBEGIN\n  NULL;\nEND;\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "unquoted &var substitution",
			sql:      "SELECT 1 FROM DUAL;\nINSERT INTO t VALUES (&my_id);\n",
			wantLine: 2,
			wantSeen: 1,
		},
		{
			name:     "unquoted &&var substitution",
			sql:      "INSERT INTO t VALUES (&&global_id);\n",
			wantLine: 1,
			wantSeen: 0,
		},
		{
			name:     "unquoted &1 positional substitution inside PL/SQL",
			sql:      "BEGIN\n  INSERT INTO t VALUES (&1);\nEND;\n/\n",
			wantLine: 2,
			wantSeen: 0,
		},
	}

	for _, tc := range cases {
		for _, cs := range []int{1, 3, 7, 64} {
			var seen int
			err := Scan(strings.NewReader(tc.sql), DialectOracle, ScanOptions{ChunkSize: cs}, func(Statement) error {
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

	// Verify allowed Oracle SQL SET statements & quoted/commented '&' are NOT rejected.
	allowed := "SET CONSTRAINTS ALL DEFERRED;\nSET ROLE ALL;\nINSERT INTO \"COL&1\" VALUES ('a & b', q'[&var]'); -- &ignored\n"
	for _, cs := range []int{1, 5, 64} {
		stmts, err := collectScan(t, allowed, DialectOracle, ScanOptions{ChunkSize: cs})
		if err != nil || len(stmts) != 3 {
			t.Fatalf("allowed Oracle SQL (chunk=%d) failed: stmts=%+v err=%v", cs, stmts, err)
		}
	}
}

func TestScanOracleQQuoteMultibyteAndPairedDelimiters(t *testing.T) {
	// Test both multibyte UTF-8 rune delimiters (q'§...§', nq'§...§') and paired ASCII
	// delimiters (q'[...]', nq'<...>') containing an interior apostrophe "'" BEFORE
	// semicolons, standalone '/' lines, embedded delimiter chars, and '&var' so ordinary
	// single-quote lexing can never accidentally pass.
	script := strings.Join([]string{
		"INSERT INTO t VALUES (q'§it's; §still-inside\n/\n&not_a_var§', nq'§wide's; §ok§');",
		"INSERT INTO t VALUES (q'[paired's; ]still-inside\n/\n&also_not_a_var]', nq'<angle's; >ok>');",
		"BEGIN",
		"  INSERT INTO t VALUES (q'§plsql's;\n/\n&safe§');",
		"  INSERT INTO t VALUES (q'[plsql2's;\n/\n&safe2]');",
		"END;",
		"/",
	}, "\n")

	for _, cs := range []int{1, 2, 3, 5, 7, 16, 64, 65536} {
		stmts, err := collectScan(t, script, DialectOracle, ScanOptions{ChunkSize: cs})
		if err != nil {
			t.Fatalf("Oracle q-quote multibyte/paired (chunk=%d) failed: %v", cs, err)
		}
		if len(stmts) != 3 {
			t.Fatalf("Oracle q-quote multibyte/paired (chunk=%d): got %d stmts, want 3: %#v", cs, len(stmts), stmts)
		}
		if !strings.Contains(stmts[0].Text, "q'§it's; §still-inside\n/\n&not_a_var§'") || !strings.Contains(stmts[0].Text, "nq'§wide's; §ok§'") {
			t.Fatalf("chunk=%d stmt[0] mismatch: %q", cs, stmts[0].Text)
		}
		if !strings.Contains(stmts[1].Text, "q'[paired's; ]still-inside\n/\n&also_not_a_var]'") || !strings.Contains(stmts[1].Text, "nq'<angle's; >ok>'") {
			t.Fatalf("chunk=%d stmt[1] mismatch: %q", cs, stmts[1].Text)
		}
		if stmts[2].SplitError != "" || !strings.HasPrefix(stmts[2].Text, "BEGIN") || !strings.HasSuffix(stmts[2].Text, "END;") {
			t.Fatalf("chunk=%d stmt[2] PL/SQL block mismatch: %+v", cs, stmts[2])
		}
	}

	// Verify Split (SQL Editor) parity on the normal SQL statements with multibyte '§' and '[...]' delimiters.
	normalSQL := "INSERT INTO t VALUES (q'§it's; §ok§', q'[a's; ]b]');\nSELECT 1 FROM DUAL;"
	want := Split(normalSQL, DialectOracle)
	for _, cs := range []int{1, 2, 3, 7, 64} {
		got, err := collectScan(t, normalSQL, DialectOracle, ScanOptions{ChunkSize: cs})
		if err != nil {
			t.Fatalf("parity chunk=%d: %v", cs, err)
		}
		assertStmtParity(t, "Oracle multibyte/paired q-quote", got, want)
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

func TestScanEdgeCases_TrailingSpacesEOFWhitespaceOOMPartialReadErrAndZeroReads(t *testing.T) {
	// 1. Trailing spaces/tabs after final newline at EOF must never panic across any chunk size.
	for _, dialect := range []Dialect{DialectMySQL, DialectPostgres, DialectSQLite} {
		for _, cs := range []int{1, 2, 3, 5, 16, 64} {
			stmts, err := collectScan(t, "SELECT 1;\n   \t  ", dialect, ScanOptions{ChunkSize: cs})
			if err != nil {
				t.Fatalf("trailing spaces EOF (%s chunk=%d): %v", dialect, cs, err)
			}
			if len(stmts) != 1 || stmts[0].Text != "SELECT 1" {
				t.Fatalf("trailing spaces EOF (%s chunk=%d): unexpected stmts %+v", dialect, cs, stmts)
			}
		}
	}

	// 2. Massive trailing whitespace inside an open statement must trigger ErrStatementTooLarge without unbounded growth.
	hugeWS := "SELECT 1" + strings.Repeat(" \n", 200) + ";"
	_, err := collectScan(t, hugeWS, DialectPostgres, ScanOptions{MaxStmtBytes: 64, ChunkSize: 16})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrStatementTooLarge {
		t.Fatalf("expected ErrStatementTooLarge for open-stmt whitespace flood, got %v", err)
	}

	// 3. PG multiline string lookahead whitespace flood must also trigger ErrStatementTooLarge.
	pgLookaheadFlood := "SELECT 'a'\n" + strings.Repeat(" ", 200) + "'b';"
	_, err = collectScan(t, pgLookaheadFlood, DialectPostgres, ScanOptions{MaxStmtBytes: 64, ChunkSize: 16})
	if !errors.As(err, &ae) || ae.Code != dto.ErrStatementTooLarge {
		t.Fatalf("expected ErrStatementTooLarge for PG string lookahead whitespace flood, got %v", err)
	}

	// 4. Reader returning (n > 0, nonEOFErr): complete statement in those n bytes must be dispatched before error surfaces.
	partialBoom := errors.New("io interrupted after partial chunk")
	var dispatched []string
	err = Scan(&partialDataErrReader{payload: "SELECT 1; SELECT 2", err: partialBoom}, DialectMySQL, ScanOptions{ChunkSize: 64}, func(st Statement) error {
		dispatched = append(dispatched, st.Text)
		return nil
	})
	if !errors.Is(err, partialBoom) {
		t.Fatalf("expected partialBoom error, got %v", err)
	}
	if len(dispatched) != 1 || dispatched[0] != "SELECT 1" {
		t.Fatalf("expected SELECT 1 dispatched before partial read error, got %v", dispatched)
	}

	// 5. Reader returning (0, nil) transiently before delivering SQL must succeed without panic or premature EOF.
	zr := &transientZeroReader{zerosLeft: 3, payload: "SELECT 7;"}
	var zStmts []Statement
	err = Scan(zr, DialectSQLite, ScanOptions{ChunkSize: 8}, func(st Statement) error {
		zStmts = append(zStmts, st)
		return nil
	})
	if err != nil || len(zStmts) != 1 || zStmts[0].Text != "SELECT 7" {
		t.Fatalf("transient (0, nil) reader: stmts=%+v err=%v", zStmts, err)
	}
}

type partialDataErrReader struct {
	payload string
	err     error
	done    bool
}

func (r *partialDataErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	n := copy(p, r.payload)
	return n, r.err
}

type transientZeroReader struct {
	zerosLeft int
	payload   string
	off       int
}

func (r *transientZeroReader) Read(p []byte) (int, error) {
	if r.zerosLeft > 0 {
		r.zerosLeft--
		return 0, nil
	}
	if r.off >= len(r.payload) {
		return 0, io.EOF
	}
	n := copy(p, r.payload[r.off:])
	r.off += n
	return n, nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

var _ io.Reader = errReader{}
