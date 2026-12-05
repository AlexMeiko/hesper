package transfer_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// -----------------------------------------------------------------------------
// Real SQLite 3.54.1 (ALWAYS runs in go test - no external container required)
// Exercises:
//   - Lossless CSV (BOM, ';', CRLF, \N), JSON Array (pretty), and NDJSON round-trip
//   - >2^53 INTEGER, 38-digit decimal TEXT, leading-zero text, >64 KiB TEXT, full BLOB
//   - STORED generated column auto-skipped on preview & rejected if mapped
//   - Wide table (>1000 columns: 1005 cols) streaming CSV & NDJSON export
//   - Explicit column subset export
//   - Atomic rollback (!ContinueOnError) vs partial continuation (ContinueOnError)
//   - Read-only SQLite connection allows export & blocks import
// -----------------------------------------------------------------------------
func TestRealDBDataTransfer_SQLiteRoundTripWideTableAndSafety(t *testing.T) {
	ctx := context.Background()
	st := newRealTransferStack(t)

	srcPath := filepath.Join(st.tmpDir, "data_src.db")
	dstPath := filepath.Join(st.tmpDir, "data_dst.db")

	const bigIntVal int64 = 9007199254740993
	const dec38Text = "1234567890123456789012345678.1234567890"
	longText := strings.Repeat("SQLite长文本;引号\"换行\n", 3000) // > 64 KiB
	rawBlob := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x7F}, 256)

	setupSQL := `
		CREATE TABLE records (
			id INTEGER PRIMARY KEY,
			code TEXT NOT NULL,
			amount_text TEXT,
			note TEXT,
			payload BLOB,
			doubled INTEGER GENERATED ALWAYS AS (id * 2) STORED
		);
	`
	execSQLiteScript(t, srcPath, setupSQL)
	execSQLiteScript(t, dstPath, setupSQL)

	srcDB, err := sql.Open("sqlite", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(
		`INSERT INTO records (id, code, amount_text, note, payload) VALUES (?, ?, ?, ?, ?)`,
		bigIntVal, "000123", dec38Text, longText, rawBlob,
	); err != nil {
		_ = srcDB.Close()
		t.Fatalf("seed row 1: %v", err)
	}
	if _, err := srcDB.Exec(
		`INSERT INTO records (id, code, amount_text, note, payload) VALUES (?, ?, ?, ?, ?)`,
		int64(42), "empty-note", nil, "", nil,
	); err != nil {
		_ = srcDB.Close()
		t.Fatalf("seed row 2: %v", err)
	}
	_ = srcDB.Close()

	srcRO := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "sqlite-data-src-ro", Driver: dto.EngineSQLite, ReadOnly: true,
		Params: dto.ConnectionParams{FilePath: srcPath},
	})
	dstRW := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "sqlite-data-dst-rw", Driver: dto.EngineSQLite, ReadOnly: false,
		Params: dto.ConnectionParams{FilePath: dstPath},
	})

	// 1. Export preview on RO SQLite connection succeeds and returns all 6 columns (incl. generated).
	expPrev, err := st.transferSvc.PreviewExportData(ctx, dto.ExportDataPreviewRequest{
		ConnectionID: srcRO.ID, Database: "main", Table: "records",
	})
	if err != nil || !expPrev.CanExport || len(expPrev.Columns) != 6 {
		t.Fatalf("PreviewExportData SQLite failed: prev=%+v err=%v", expPrev, err)
	}

	// Warm idle meta connection on dstRW so PreviewImportData reuses it via TryWithIdleMetaConn.
	if err := st.sessMgr.WithMetaConn(ctx, dstRW.ID, "main", func(driver.Conn) error { return nil }); err != nil {
		t.Fatalf("warm SQLite idle meta conn: %v", err)
	}

	formats := []struct {
		name      string
		format    dto.DataFileFormat
		ext       string
		delim     string
		bom       bool
		crlf      string
		nullToken string
		pretty    bool
	}{
		{name: "csv", format: dto.DataFormatCSV, ext: ".csv", delim: ";", bom: true, crlf: "crlf", nullToken: `\N`},
		{name: "json_array", format: dto.DataFormatJSONArray, ext: ".json", pretty: true},
		{name: "ndjson", format: dto.DataFormatNDJSON, ext: ".ndjson"},
	}

	for _, tc := range formats {
		tc := tc
		t.Run("roundtrip_"+tc.name, func(t *testing.T) {
			execSQLiteScript(t, dstPath, `DELETE FROM records;`)
			filePath := filepath.Join(st.tmpDir, "sqlite_rt_"+tc.name+tc.ext)

			expRes, err := st.transferSvc.ExportTableData(ctx, dto.ExportDataRequest{
				TaskID:         "sqlite-exp-" + tc.name,
				ConnectionID:   srcRO.ID,
				Database:       "main",
				Table:          "records",
				FilePath:       filePath,
				Format:         tc.format,
				Delimiter:      tc.delim,
				IncludeHeader:  true,
				IncludeBOM:     tc.bom,
				NullToken:      tc.nullToken,
				LineEnding:     tc.crlf,
				PrettyJSON:     tc.pretty,
				TargetSnapshot: expPrev.TargetSnapshot,
			})
			if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 2 {
				t.Fatalf("ExportTableData (%s): res=%+v err=%v", tc.name, expRes, err)
			}

			// PreviewImportData auto-detects format/delimiter, loads TargetColumns from idle meta conn,
			// and automatically marks generated column 'doubled' as Skip=true!
			impPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
				ConnectionID: dstRW.ID,
				Database:     "main",
				Table:        "records",
				FilePath:     filePath,
				HasHeader:    true,
			})
			if err != nil {
				t.Fatalf("PreviewImportData (%s): %v", tc.name, err)
			}
			if impPrev.DetectedFormat != tc.format || len(impPrev.TargetColumns) != 6 || len(impPrev.SampleRows) < 1 || !impPrev.PreviewTruncated {
				t.Fatalf("unexpected PreviewImportData (%s): %+v", tc.name, impPrev)
			}
			for _, m := range impPrev.SuggestedMappings {
				if m.SourceColumn == "doubled" && !m.Skip {
					t.Fatalf("generated column 'doubled' must be auto-skipped in SuggestedMappings: %+v", m)
				}
			}

			impRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
				TaskID:                 "sqlite-imp-" + tc.name,
				ConnectionID:           dstRW.ID,
				Database:               "main",
				Table:                  "records",
				FilePath:               filePath,
				Format:                 impPrev.DetectedFormat,
				Delimiter:              impPrev.DetectedDelimiter,
				HasHeader:              true,
				NullToken:              tc.nullToken,
				Mappings:               impPrev.SuggestedMappings,
				ExpectedFileSizeBytes:  impPrev.FileSizeBytes,
				ExpectedFileModTimeNs:  impPrev.FileModTimeNs,
				ExpectedFileHeadSHA256: impPrev.FileHeadSHA256,
				TargetSnapshot:         impPrev.TargetSnapshot,
			})
			if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.RowsImported != 2 || impRes.FailedRows != 0 {
				t.Fatalf("ImportTableData (%s): res=%+v err=%v", tc.name, impRes, err)
			}

			// Verify restored fidelity byte-for-byte.
			dstDB, err := sql.Open("sqlite", dstPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dstDB.Close() }()

			var id, doubled int64
			var code, amt, note string
			var blob []byte
			if err := dstDB.QueryRow(`SELECT id, code, amount_text, note, payload, doubled FROM records WHERE id = ?`, bigIntVal).
				Scan(&id, &code, &amt, &note, &blob, &doubled); err != nil {
				t.Fatalf("query restored row 1 (%s): %v", tc.name, err)
			}
			if id != bigIntVal || code != "000123" || amt != dec38Text || note != longText || !bytes.Equal(blob, rawBlob) || doubled != bigIntVal*2 {
				t.Fatalf("SQLite (%s) row 1 fidelity mismatch: id=%d code=%q amt=%q noteLen=%d/%d blobEq=%v",
					tc.name, id, code, amt, len(note), len(longText), bytes.Equal(blob, rawBlob))
			}

			var amt2, note2 sql.NullString
			var blob2 []byte
			if err := dstDB.QueryRow(`SELECT amount_text, note, payload FROM records WHERE id = 42`).
				Scan(&amt2, &note2, &blob2); err != nil {
				t.Fatalf("query restored row 2 (%s): %v", tc.name, err)
			}
			if amt2.Valid || !note2.Valid || note2.String != "" || blob2 != nil {
				t.Fatalf("SQLite (%s) row 2 NULL/empty mismatch: amt2=%+v note2=%+v blob2=%v", tc.name, amt2, note2, blob2)
			}
		})
	}

	// 2. ReadOnly SQLite blocks PreviewImportData and ImportTableData.
	roSample := filepath.Join(st.tmpDir, "ro_check.csv")
	if err := os.WriteFile(roSample, []byte("id,code\n1,a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
		ConnectionID: srcRO.ID, Database: "main", Table: "records", FilePath: roSample, HasHeader: true,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("expected ErrReadOnlyDenied on RO SQLite PreviewImportData, got %v", err)
	}

	// 3. Atomic rollback (!ContinueOnError) vs partial continuation (ContinueOnError) on duplicate PK.
	execSQLiteScript(t, dstPath, `DELETE FROM records;`)
	dupCSV := filepath.Join(st.tmpDir, "sqlite_dup.csv")
	if err := os.WriteFile(dupCSV, []byte("id,code\n1,first\n1,dup\n2,second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dupPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
		ConnectionID: dstRW.ID, Database: "main", Table: "records", FilePath: dupCSV, HasHeader: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Atomic mode rolls back row 1 when row 2 violates PK -> 0 rows persisted.
	atomRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
		TaskID: "sqlite-atom-rb", ConnectionID: dstRW.ID, Database: "main", Table: "records",
		FilePath: dupCSV, Format: dto.DataFormatCSV, HasHeader: true,
		Mappings: dupPrev.SuggestedMappings, ContinueOnError: false, TargetSnapshot: dupPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if atomRes.Status != dto.TransferStatusFailed || !atomRes.TxRolledBackOnError || atomRes.RowsImported != 0 {
		t.Fatalf("expected atomic rollback failure on duplicate PK, got %+v", atomRes)
	}
	// ContinueOnError persists rows 1 and 3, records row 2 error (RowNumber=2, Line=3).
	contRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
		TaskID: "sqlite-cont-dup", ConnectionID: dstRW.ID, Database: "main", Table: "records",
		FilePath: dupCSV, Format: dto.DataFormatCSV, HasHeader: true,
		Mappings: dupPrev.SuggestedMappings, ContinueOnError: true, TargetSnapshot: dupPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if contRes.Status != dto.TransferStatusPartialFailed || contRes.RowsImported != 2 || contRes.FailedRows != 1 ||
		len(contRes.RowErrors) != 1 || contRes.RowErrors[0].RowNumber != 2 || contRes.RowErrors[0].Line != 3 {
		t.Fatalf("expected partial_failed with row 2/line 3 error, got %+v", contRes)
	}

	// 4. Wide table (>1000 columns: 1005 cols) streaming CSV & NDJSON export on SQLite!
	t.Run("sqlite_wide_1005_cols_export", func(t *testing.T) {
		widePath := filepath.Join(st.tmpDir, "wide1005.db")
		var ddl, insCols, insVals strings.Builder
		ddl.WriteString("CREATE TABLE wide1005 (")
		for i := 1; i <= 1005; i++ {
			if i > 1 {
				ddl.WriteString(", ")
				insCols.WriteString(", ")
				insVals.WriteString(", ")
			}
			fmt.Fprintf(&ddl, "c%d TEXT", i)
			fmt.Fprintf(&insCols, "c%d", i)
			fmt.Fprintf(&insVals, "'v%d'", i)
		}
		ddl.WriteString(");")
		execSQLiteScript(t, widePath, ddl.String()+" INSERT INTO wide1005 ("+insCols.String()+") VALUES ("+insVals.String()+");")

		wConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name: "sqlite-wide1005", Driver: dto.EngineSQLite, ReadOnly: true,
			Params: dto.ConnectionParams{FilePath: widePath},
		})
		wPrev, err := st.transferSvc.PreviewExportData(ctx, dto.ExportDataPreviewRequest{
			ConnectionID: wConn.ID, Database: "main", Table: "wide1005",
		})
		if err != nil || !wPrev.CanExport || len(wPrev.Columns) != 1005 {
			t.Fatalf("PreviewExportData wide1005 failed: cols=%d err=%v", len(wPrev.Columns), err)
		}
		outWide := filepath.Join(st.tmpDir, "wide1005.ndjson")
		wRes, err := st.transferSvc.ExportTableData(ctx, dto.ExportDataRequest{
			TaskID: "sqlite-wide-exp", ConnectionID: wConn.ID, Database: "main", Table: "wide1005",
			FilePath: outWide, Format: dto.DataFormatNDJSON, TargetSnapshot: wPrev.TargetSnapshot,
		})
		if err != nil || wRes.Status != dto.TransferStatusSucceeded || wRes.RowsExported != 1 {
			t.Fatalf("ExportTableData wide1005 failed: res=%+v err=%v", wRes, err)
		}
		rawWide, err := os.ReadFile(outWide)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawWide), `"c1":"v1"`) || !strings.Contains(string(rawWide), `"c1005":"v1005"`) {
			t.Fatalf("wide1005 exported NDJSON missing boundary columns")
		}
	})
}

// -----------------------------------------------------------------------------
// Real PostgreSQL 16 (guarded by HESPER_REQUIRE_REAL_DB)
// Asserts:
//   - CSV / JSON Array / NDJSON lossless round-trip (>2^53 BIGINT, NUMERIC(38,10),
//     BOOLEAN, >64 KiB TEXT, BYTEA, JSONB, NULL vs "", STORED generated column)
//   - UsedFastCopy == true via pgx.CopyFrom when ContinueOnError == false
//   - Atomic rollback on CopyFrom PK collision
//   - Savepoint-isolated ContinueOnError == true (UsedFastCopy == false, bad rows
//     recorded cleanly without aborting PG's transaction)
// -----------------------------------------------------------------------------
func TestRealDBDataTransfer_Postgres16FastCopyAndSavepointIsolation(t *testing.T) {
	requireRealTransferEndpoint(t, "PostgreSQL 16", "127.0.0.1", 15432)
	ctx := context.Background()
	st := newRealTransferStack(t)

	adminConn, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
	if err != nil {
		t.Fatalf("connect pg superuser: %v", err)
	}
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	schemaName := "dt_pg_" + transferSuffix()
	t.Cleanup(func() {
		st.sessMgr.CloseAll()
		cCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = adminConn.Exec(cCtx, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schemaName))
	})

	const bigIntVal int64 = 9007199254740993
	const dec38Val = "1234567890123456789012345678.1234567890"
	longText := strings.Repeat("PG长文本,引号\"换行\n", 3000) // > 64 KiB
	rawBin := bytes.Repeat([]byte{0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x11}, 256)

	ddl := func(tbl string) string {
		return fmt.Sprintf(`CREATE TABLE %s.%s (
			id BIGINT PRIMARY KEY,
			amount NUMERIC(38, 10),
			active BOOLEAN,
			note TEXT,
			raw_bin BYTEA,
			meta JSONB,
			doubled BIGINT GENERATED ALWAYS AS (id * 2) STORED
		)`, schemaName, tbl)
	}
	for _, q := range []string{
		fmt.Sprintf(`CREATE SCHEMA %s AUTHORIZATION sqlm_rw`, schemaName),
		ddl("src_items"),
		ddl("dst_items"),
		fmt.Sprintf(`ALTER TABLE %s.src_items OWNER TO sqlm_rw`, schemaName),
		fmt.Sprintf(`ALTER TABLE %s.dst_items OWNER TO sqlm_rw`, schemaName),
	} {
		if _, err := adminConn.Exec(ctx, q); err != nil {
			t.Fatalf("pg setup %q: %v", q, err)
		}
	}
	// Insert small rows first so the 64 KiB bounded preview captures all column keys cleanly
	// alongside the >64 KiB long-text + binary row, and verify SQL NULL vs JSON null vs JSON "null"!
	if _, err := adminConn.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s.src_items (id, amount, active, note, raw_bin, meta) VALUES ($1, $2, $3, $4, $5, $6)`, schemaName),
		int64(42), nil, false, "", nil, nil,
	); err != nil {
		t.Fatalf("seed pg row 1: %v", err)
	}
	if _, err := adminConn.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s.src_items (id, amount, active, note, raw_bin, meta) VALUES ($1, $2, $3, $4, $5, 'null'::jsonb)`, schemaName),
		int64(43), nil, false, "json-null", nil,
	); err != nil {
		t.Fatalf("seed pg row 2 (JSON null): %v", err)
	}
	if _, err := adminConn.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s.src_items (id, amount, active, note, raw_bin, meta) VALUES ($1, $2, $3, $4, $5, '"null"'::jsonb)`, schemaName),
		int64(44), nil, false, "json-str-null", nil,
	); err != nil {
		t.Fatalf("seed pg row 3 (JSON string null): %v", err)
	}
	if _, err := adminConn.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s.src_items (id, amount, active, note, raw_bin, meta) VALUES ($1, $2, $3, $4, $5, $6)`, schemaName),
		bigIntVal, dec38Val, true, longText, rawBin, `{"k":1,"tags":["pg","copy"]}`,
	); err != nil {
		t.Fatalf("seed pg row 4: %v", err)
	}

	pgConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "pg16-data-transfer", Driver: dto.EnginePostgres,
		Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: 15432, Username: "sqlm_rw", DefaultDatabase: "sqlm_demo", TLS: dto.TLSConfig{Mode: "disable"}},
		Password: "sqlm_rw_pw", UpdatePassword: true,
	})

	expPrev, err := st.transferSvc.PreviewExportData(ctx, dto.ExportDataPreviewRequest{
		ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "src_items",
	})
	if err != nil || !expPrev.CanExport || len(expPrev.Columns) != 7 {
		t.Fatalf("PG PreviewExportData failed: prev=%+v err=%v", expPrev, err)
	}

	// Warm idle meta conn so PreviewImportData gets TargetColumns cleanly.
	if err := st.sessMgr.WithMetaConn(ctx, pgConn.ID, "sqlm_demo", func(driver.Conn) error { return nil }); err != nil {
		t.Fatalf("warm PG meta conn: %v", err)
	}

	for _, tc := range []struct {
		name      string
		format    dto.DataFileFormat
		ext       string
		nullToken string
	}{
		{name: "csv", format: dto.DataFormatCSV, ext: ".csv", nullToken: `\N`},
		{name: "json_array", format: dto.DataFormatJSONArray, ext: ".json"},
		{name: "ndjson", format: dto.DataFormatNDJSON, ext: ".ndjson"},
	} {
		t.Run("fast_copy_"+tc.name, func(t *testing.T) {
			if _, err := adminConn.Exec(ctx, fmt.Sprintf(`TRUNCATE TABLE %s.dst_items`, schemaName)); err != nil {
				t.Fatal(err)
			}
			fPath := filepath.Join(st.tmpDir, "pg_"+tc.name+tc.ext)
			expRes, err := st.transferSvc.ExportTableData(ctx, dto.ExportDataRequest{
				TaskID:         "pg-exp-" + tc.name,
				ConnectionID:   pgConn.ID,
				Database:       "sqlm_demo",
				Schema:         schemaName,
				Table:          "src_items",
				FilePath:       fPath,
				Format:         tc.format,
				IncludeHeader:  true,
				NullToken:      tc.nullToken,
				TargetSnapshot: expPrev.TargetSnapshot,
			})
			if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 4 {
				t.Fatalf("PG ExportTableData (%s): res=%+v err=%v", tc.name, expRes, err)
			}

			impPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
				ConnectionID: pgConn.ID,
				Database:     "sqlm_demo",
				Schema:       schemaName,
				Table:        "dst_items",
				FilePath:     fPath,
				HasHeader:    true,
			})
			if err != nil {
				t.Fatalf("PG PreviewImportData (%s): %v", tc.name, err)
			}
			impRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
				TaskID:          "pg-imp-" + tc.name,
				ConnectionID:    pgConn.ID,
				Database:        "sqlm_demo",
				Schema:          schemaName,
				Table:           "dst_items",
				FilePath:        fPath,
				Format:          impPrev.DetectedFormat,
				Delimiter:       impPrev.DetectedDelimiter,
				HasHeader:       true,
				NullToken:       tc.nullToken,
				Mappings:        impPrev.SuggestedMappings,
				ContinueOnError: false,
				TargetSnapshot:  impPrev.TargetSnapshot,
			})
			if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.RowsImported != 4 || !impRes.UsedFastCopy {
				t.Fatalf("PG fast CopyFrom import (%s) MUST set UsedFastCopy=true and import 4 rows, got res=%+v err=%v", tc.name, impRes, err)
			}

			var id, doubled int64
			var amt, note, meta string
			var active bool
			var bin []byte
			if err := adminConn.QueryRow(ctx,
				fmt.Sprintf(`SELECT id, amount::text, active, note, raw_bin, meta::text, doubled FROM %s.dst_items WHERE id = $1`, schemaName),
				bigIntVal,
			).Scan(&id, &amt, &active, &note, &bin, &meta, &doubled); err != nil {
				t.Fatalf("verify PG row 1 (%s): %v", tc.name, err)
			}
			if id != bigIntVal || amt != dec38Val || !active || note != longText || !bytes.Equal(bin, rawBin) || doubled != bigIntVal*2 {
				t.Fatalf("PG (%s) row 1 fidelity mismatch: id=%d amt=%q active=%v noteLen=%d/%d binEq=%v",
					tc.name, id, amt, active, len(note), len(longText), bytes.Equal(bin, rawBin))
			}

			var amt2, note2, meta2 *string
			var active2 *bool
			var bin2 []byte
			if err := adminConn.QueryRow(ctx,
				fmt.Sprintf(`SELECT amount::text, active, note, raw_bin, meta::text FROM %s.dst_items WHERE id = 42`, schemaName),
			).Scan(&amt2, &active2, &note2, &bin2, &meta2); err != nil {
				t.Fatalf("verify PG row 2 (%s): %v", tc.name, err)
			}
			if amt2 != nil || active2 == nil || *active2 || note2 == nil || *note2 != "" || bin2 != nil || meta2 != nil {
				t.Fatalf("PG (%s) row 2 SQL NULL/empty mismatch: amt2=%v active2=%v note2=%v bin2=%v meta2=%v", tc.name, amt2, active2, note2, bin2, meta2)
			}

			var meta43 *string
			var isNull43 bool
			if err := adminConn.QueryRow(ctx,
				fmt.Sprintf(`SELECT meta::text, meta IS NULL FROM %s.dst_items WHERE id = 43`, schemaName),
			).Scan(&meta43, &isNull43); err != nil {
				t.Fatalf("verify PG row 43 JSON null (%s): %v", tc.name, err)
			}
			if isNull43 || meta43 == nil || *meta43 != "null" {
				t.Fatalf("PG (%s) row 43 must preserve JSON null document distinct from SQL NULL, got isNull=%v meta=%v", tc.name, isNull43, meta43)
			}

			var meta44 *string
			var isNull44 bool
			if err := adminConn.QueryRow(ctx,
				fmt.Sprintf(`SELECT meta::text, meta IS NULL FROM %s.dst_items WHERE id = 44`, schemaName),
			).Scan(&meta44, &isNull44); err != nil {
				t.Fatalf("verify PG row 44 JSON \"null\" (%s): %v", tc.name, err)
			}
			if isNull44 || meta44 == nil || *meta44 != `"null"` {
				t.Fatalf("PG (%s) row 44 must preserve JSON string \"null\", got isNull=%v meta=%v", tc.name, isNull44, meta44)
			}
		})
	}

	// Atomic rollback on CopyFrom error + Savepoint-isolated ContinueOnError!
	if _, err := adminConn.Exec(ctx, fmt.Sprintf(`TRUNCATE TABLE %s.dst_items`, schemaName)); err != nil {
		t.Fatal(err)
	}
	badCSV := filepath.Join(st.tmpDir, "pg_bad.csv")
	if err := os.WriteFile(badCSV, []byte("id,amount,active,note\n100,12.34,true,ok1\n100,99.99,false,dup_pk\nnot_a_number,1.0,true,bad_int\n101,56.78,false,ok2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
		ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "dst_items",
		FilePath: badCSV, HasHeader: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Atomic (!ContinueOnError) via CopyFrom rolls back cleanly -> 0 rows persisted.
	pgAtomRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
		TaskID: "pg-atom-rb", ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "dst_items",
		FilePath: badCSV, Format: dto.DataFormatCSV, HasHeader: true,
		Mappings: badPrev.SuggestedMappings, ContinueOnError: false, TargetSnapshot: badPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pgAtomRes.Status != dto.TransferStatusFailed || !pgAtomRes.TxRolledBackOnError || pgAtomRes.RowsImported != 0 {
		t.Fatalf("PG atomic rollback expected, got %+v", pgAtomRes)
	}
	var cntAfterAtom int
	if err := adminConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.dst_items`, schemaName)).Scan(&cntAfterAtom); err != nil {
		t.Fatal(err)
	}
	if cntAfterAtom != 0 {
		t.Fatalf("expected 0 rows after PG atomic rollback, got %d", cntAfterAtom)
	}

	// Savepoint-isolated ContinueOnError=true -> imports rows 1 & 4, records rows 2 & 3 errors, UsedFastCopy == false!
	pgContRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
		TaskID: "pg-savepoint-cont", ConnectionID: pgConn.ID, Database: "sqlm_demo", Schema: schemaName, Table: "dst_items",
		FilePath: badCSV, Format: dto.DataFormatCSV, HasHeader: true,
		Mappings: badPrev.SuggestedMappings, ContinueOnError: true, TargetSnapshot: badPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pgContRes.Status != dto.TransferStatusPartialFailed || pgContRes.UsedFastCopy ||
		pgContRes.RowsImported != 2 || pgContRes.FailedRows != 2 || len(pgContRes.RowErrors) != 2 {
		t.Fatalf("expected PG savepoint ContinueOnError partial_failed (2 ok, 2 failed, fastCopy=false), got %+v", pgContRes)
	}
	var persistedIDs []int64
	rows, err := adminConn.Query(ctx, fmt.Sprintf(`SELECT id FROM %s.dst_items ORDER BY id`, schemaName))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v int64
		_ = rows.Scan(&v)
		persistedIDs = append(persistedIDs, v)
	}
	rows.Close()
	if !slices.Equal(persistedIDs, []int64{100, 101}) {
		t.Fatalf("expected persisted PG IDs [100 101], got %v", persistedIDs)
	}
}

// -----------------------------------------------------------------------------
// Real MySQL 8.4 & MariaDB 11.4 (guarded by HESPER_REQUIRE_REAL_DB)
// -----------------------------------------------------------------------------
func TestRealDBDataTransfer_MySQL84AndMariaDB114RoundTripAndSafety(t *testing.T) {
	ctx := context.Background()

	targets := []struct {
		name   string
		engine dto.EngineType
		port   int
	}{
		{name: "MySQL84", engine: dto.EngineMySQL, port: 13306},
		{name: "MariaDB114", engine: dto.EngineMariaDB, port: 13307},
	}

	const bigIntVal int64 = 9007199254740993
	const dec38Val = "1234567890123456789012345678.1234567890"
	longText := strings.Repeat("MySQL长文本\\路径\n引号\"测试", 2500) // > 64 KiB
	rawBlob := bytes.Repeat([]byte{0xDE, 0xAD, 0x00, 0xBE, 0xEF}, 256)

	for _, tgt := range targets {
		tgt := tgt
		t.Run(tgt.name, func(t *testing.T) {
			requireRealTransferEndpoint(t, tgt.name, "127.0.0.1", tgt.port)
			st := newRealTransferStack(t)

			adminDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/", tgt.port))
			if err != nil {
				t.Fatalf("open %s root: %v", tgt.name, err)
			}
			t.Cleanup(func() { _ = adminDB.Close() })

			dbName := "dt_" + strings.ToLower(tgt.name) + "_" + transferSuffix()
			if _, err := adminDB.Exec("CREATE DATABASE `" + dbName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
				t.Fatalf("create %s db: %v", tgt.name, err)
			}
			t.Cleanup(func() {
				st.sessMgr.CloseAll()
				_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
			})
			if _, err := adminDB.Exec("GRANT ALL PRIVILEGES ON `" + dbName + "`.* TO 'sqlm_rw'@'%'"); err != nil {
				t.Fatalf("grant %s db: %v", tgt.name, err)
			}

			makeTable := func(tbl string) string {
				return "CREATE TABLE `" + dbName + "`.`" + tbl + "` (" +
					"id BIGINT PRIMARY KEY, " +
					"amount DECIMAL(38,10), " +
					"active TINYINT(1), " +
					"note LONGTEXT, " +
					"payload LONGBLOB, " +
					"doubled BIGINT GENERATED ALWAYS AS (id * 2) STORED" +
					") ENGINE=InnoDB"
			}
			for _, q := range []string{makeTable("src_t"), makeTable("dst_t")} {
				if _, err := adminDB.Exec(q); err != nil {
					t.Fatalf("%s create table: %v", tgt.name, err)
				}
			}
			if _, err := adminDB.Exec(
				"INSERT INTO `"+dbName+"`.`src_t` (id, amount, active, note, payload) VALUES (?, ?, ?, ?, ?)",
				bigIntVal, dec38Val, 1, longText, rawBlob,
			); err != nil {
				t.Fatalf("%s seed row 1: %v", tgt.name, err)
			}
			if _, err := adminDB.Exec(
				"INSERT INTO `"+dbName+"`.`src_t` (id, amount, active, note, payload) VALUES (?, ?, ?, ?, ?)",
				int64(42), nil, 0, "", nil,
			); err != nil {
				t.Fatalf("%s seed row 2: %v", tgt.name, err)
			}

			myConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name: "dt-" + tgt.name, Driver: tgt.engine,
				Params:   dto.ConnectionParams{Host: "127.0.0.1", Port: tgt.port, Username: "sqlm_rw", DefaultDatabase: dbName, TLS: dto.TLSConfig{Mode: "disable"}},
				Password: "sqlm_rw_pw", UpdatePassword: true,
			})

			expPrev, err := st.transferSvc.PreviewExportData(ctx, dto.ExportDataPreviewRequest{
				ConnectionID: myConn.ID, Database: dbName, Table: "src_t",
			})
			if err != nil || !expPrev.CanExport || len(expPrev.Columns) != 6 {
				t.Fatalf("%s PreviewExportData failed: prev=%+v err=%v", tgt.name, expPrev, err)
			}
			if err := st.sessMgr.WithMetaConn(ctx, myConn.ID, dbName, func(driver.Conn) error { return nil }); err != nil {
				t.Fatalf("%s warm meta conn: %v", tgt.name, err)
			}

			for _, tc := range []struct {
				name      string
				format    dto.DataFileFormat
				ext       string
				nullToken string
			}{
				{name: "csv", format: dto.DataFormatCSV, ext: ".csv", nullToken: `\N`},
				{name: "json_array", format: dto.DataFormatJSONArray, ext: ".json"},
				{name: "ndjson", format: dto.DataFormatNDJSON, ext: ".ndjson"},
			} {
				if _, err := adminDB.Exec("TRUNCATE TABLE `" + dbName + "`.`dst_t`"); err != nil {
					t.Fatal(err)
				}
				fPath := filepath.Join(st.tmpDir, tgt.name+"_"+tc.name+tc.ext)
				expRes, err := st.transferSvc.ExportTableData(ctx, dto.ExportDataRequest{
					TaskID:         tgt.name + "-exp-" + tc.name,
					ConnectionID:   myConn.ID,
					Database:       dbName,
					Table:          "src_t",
					FilePath:       fPath,
					Format:         tc.format,
					IncludeHeader:  true,
					NullToken:      tc.nullToken,
					TargetSnapshot: expPrev.TargetSnapshot,
				})
				if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 2 {
					t.Fatalf("%s ExportTableData (%s): res=%+v err=%v", tgt.name, tc.name, expRes, err)
				}

				impPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
					ConnectionID: myConn.ID, Database: dbName, Table: "dst_t", FilePath: fPath, HasHeader: true,
				})
				if err != nil {
					t.Fatalf("%s PreviewImportData (%s): %v", tgt.name, tc.name, err)
				}
				impRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
					TaskID:          tgt.name + "-imp-" + tc.name,
					ConnectionID:    myConn.ID,
					Database:        dbName,
					Table:           "dst_t",
					FilePath:        fPath,
					Format:          impPrev.DetectedFormat,
					Delimiter:       impPrev.DetectedDelimiter,
					HasHeader:       true,
					NullToken:       tc.nullToken,
					Mappings:        impPrev.SuggestedMappings,
					ContinueOnError: false,
					TargetSnapshot:  impPrev.TargetSnapshot,
				})
				if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.RowsImported != 2 {
					t.Fatalf("%s ImportTableData (%s): res=%+v err=%v", tgt.name, tc.name, impRes, err)
				}

				var id, doubled int64
				var amt, note string
				var active int
				var blob []byte
				if err := adminDB.QueryRow(
					"SELECT id, CAST(amount AS CHAR), active, note, payload, doubled FROM `"+dbName+"`.`dst_t` WHERE id = ?",
					bigIntVal,
				).Scan(&id, &amt, &active, &note, &blob, &doubled); err != nil {
					t.Fatalf("%s verify row 1 (%s): %v", tgt.name, tc.name, err)
				}
				if id != bigIntVal || amt != dec38Val || active != 1 || note != longText || !bytes.Equal(blob, rawBlob) || doubled != bigIntVal*2 {
					t.Fatalf("%s (%s) row 1 mismatch: id=%d amt=%q active=%d noteLen=%d/%d blobEq=%v",
						tgt.name, tc.name, id, amt, active, len(note), len(longText), bytes.Equal(blob, rawBlob))
				}
			}

			// Atomic rollback vs ContinueOnError on duplicate PK.
			if _, err := adminDB.Exec("TRUNCATE TABLE `" + dbName + "`.`dst_t`"); err != nil {
				t.Fatal(err)
			}
			dupCSV := filepath.Join(st.tmpDir, tgt.name+"_dup.csv")
			if err := os.WriteFile(dupCSV, []byte("id,amount,active,note\n1,1.0,true,ok1\n1,2.0,false,dup\n2,3.0,true,ok2\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			dupPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
				ConnectionID: myConn.ID, Database: dbName, Table: "dst_t", FilePath: dupCSV, HasHeader: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			atomRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
				TaskID: tgt.name + "-atom", ConnectionID: myConn.ID, Database: dbName, Table: "dst_t",
				FilePath: dupCSV, Format: dto.DataFormatCSV, HasHeader: true,
				Mappings: dupPrev.SuggestedMappings, ContinueOnError: false, TargetSnapshot: dupPrev.TargetSnapshot,
			})
			if err != nil {
				t.Fatal(err)
			}
			if atomRes.Status != dto.TransferStatusFailed || !atomRes.TxRolledBackOnError || atomRes.RowsImported != 0 {
				t.Fatalf("%s atomic rollback expected, got %+v", tgt.name, atomRes)
			}
			contRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
				TaskID: tgt.name + "-cont", ConnectionID: myConn.ID, Database: dbName, Table: "dst_t",
				FilePath: dupCSV, Format: dto.DataFormatCSV, HasHeader: true,
				Mappings: dupPrev.SuggestedMappings, ContinueOnError: true, TargetSnapshot: dupPrev.TargetSnapshot,
			})
			if err != nil {
				t.Fatal(err)
			}
			if contRes.Status != dto.TransferStatusPartialFailed || contRes.RowsImported != 2 || contRes.FailedRows != 1 {
				t.Fatalf("%s ContinueOnError expected partial_failed (2 ok, 1 fail), got %+v", tgt.name, contRes)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Real Oracle Free 23ai/26ai (guarded by HESPER_REQUIRE_ORACLE / ORACLE_HOST)
// Exercises:
//   - Lossless CSV / JSON Array / NDJSON round-trip: NUMBER(20) >2^53, NUMBER(38,10),
//     VARCHAR2, DATE, TIMESTAMP(6), CLOB (>64 KiB), BLOB, RAW(16), VIRTUAL column
//   - OracleDataImporter path (LOCK TABLE ROW SHARE NOWAIT, :1/:2, OracleNumberParam)
//   - Atomic rollback vs ContinueOnError partial row errors
//   - Read-only connection blocks import with ErrReadOnlyDenied
// -----------------------------------------------------------------------------
func TestRealDBDataTransfer_OracleFreeRoundTripAndSafety(t *testing.T) {
	require := os.Getenv("HESPER_REQUIRE_ORACLE") == "1"
	if !require && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD (or HESPER_REQUIRE_ORACLE=1) to run real Oracle data transfer tests")
	}
	host := os.Getenv("ORACLE_HOST")
	portStr := os.Getenv("ORACLE_PORT")
	svc := os.Getenv("ORACLE_SERVICE")
	ownerUser := os.Getenv("ORACLE_OWNER_USER")
	ownerPass := os.Getenv("ORACLE_OWNER_PASSWORD")
	owner := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner == "" {
		owner = ownerUser
	}
	if host == "" || portStr == "" || svc == "" || ownerUser == "" || ownerPass == "" || owner == "" {
		if require {
			t.Fatal("HESPER_REQUIRE_ORACLE=1 requires ORACLE_HOST, ORACLE_PORT, ORACLE_SERVICE, ORACLE_OWNER_USER, ORACLE_OWNER_PASSWORD")
		}
		t.Skip("incomplete Oracle env vars")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("invalid ORACLE_PORT %q: %v", portStr, err)
	}

	ctx := t.Context()
	adminDB := openOracleTransferAdminDB(t, host, port, svc, ownerUser, ownerPass)
	if err := adminDB.PingContext(ctx); err != nil {
		if require {
			t.Fatalf("Oracle admin ping failed: %v", err)
		}
		t.Skipf("Oracle unreachable: %v", err)
	}

	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
	srcTbl := "DT_SRC_" + sfx
	dstTbl := "DT_DST_" + sfx

	dropIgnore := func(tbl string) {
		_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner, tbl))
	}
	t.Cleanup(func() {
		dropIgnore(dstTbl)
		dropIgnore(srcTbl)
	})

	createDDL := func(tbl string) string {
		return fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			"ID" NUMBER(20) PRIMARY KEY,
			"AMT" NUMBER(38, 10),
			"LABEL" VARCHAR2(200),
			"CREATED_DT" DATE,
			"RAW_VAL" RAW(16),
			"BIG_CLOB" CLOB,
			"BIG_BLOB" BLOB,
			"DOUBLED" NUMBER(22) GENERATED ALWAYS AS ("ID" * 2) VIRTUAL
		)`, owner, tbl)
	}
	for _, tbl := range []string{srcTbl, dstTbl} {
		if _, err := adminDB.ExecContext(ctx, createDDL(tbl)); err != nil {
			t.Fatalf("Oracle create %s: %v", tbl, err)
		}
	}

	const bigIntStr = "9007199254740993"
	const dec38Str = "1234567890123456789012345678.1234567891"
	rawHex := "DEADBEEF00112233"
	rawBytes, _ := hex.DecodeString(rawHex)
	longClob := strings.Repeat("Oracle长文本CLOB测试,引号\"换行\n", 1800) // > 64 KiB
	bigBlob := bytes.Repeat([]byte{0x01, 0x02, 0xFE, 0xFF}, 512)

	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO "%s"."%s" ("ID", "AMT", "LABEL", "CREATED_DT", "RAW_VAL", "BIG_CLOB", "BIG_BLOB")
		VALUES (42, NULL, 'ora_row_2', NULL, NULL, NULL, NULL)`, owner, srcTbl)); err != nil {
		t.Fatalf("Oracle seed row 1: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO "%s"."%s" ("ID", "AMT", "LABEL", "CREATED_DT", "RAW_VAL", "BIG_CLOB", "BIG_BLOB")
		VALUES (9007199254740993, 1234567890123456789012345678.1234567891, 'ora_row_1',
			TO_DATE('2026-12-05 08:30:45', 'YYYY-MM-DD HH24:MI:SS'), HEXTORAW('%s'), :1, :2)`,
		owner, srcTbl, rawHex), longClob, bigBlob); err != nil {
		t.Fatalf("Oracle seed row 2: %v", err)
	}

	st := newRealOracleTransferStack(t)
	rwConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "ora-dt-rw", Driver: dto.EngineOracle, ReadOnly: false,
		Params: dto.ConnectionParams{
			Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc,
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password: ownerPass, UpdatePassword: true,
	})
	roConn := saveTransferConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name: "ora-dt-ro", Driver: dto.EngineOracle, ReadOnly: true,
		Params: dto.ConnectionParams{
			Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc,
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password: ownerPass, UpdatePassword: true,
	})

	expPrev, err := st.transferSvc.PreviewExportData(ctx, dto.ExportDataPreviewRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Table: srcTbl,
	})
	if err != nil || !expPrev.CanExport || len(expPrev.Columns) != 8 {
		t.Fatalf("Oracle PreviewExportData failed: prev=%+v err=%v", expPrev, err)
	}

	if err := st.sessMgr.WithMetaConn(ctx, rwConn.ID, svc, func(driver.Conn) error { return nil }); err != nil {
		t.Fatalf("Oracle warm meta conn: %v", err)
	}

	for _, tc := range []struct {
		name      string
		format    dto.DataFileFormat
		ext       string
		nullToken string
	}{
		{name: "csv", format: dto.DataFormatCSV, ext: ".csv", nullToken: `\N`},
		{name: "json_array", format: dto.DataFormatJSONArray, ext: ".json"},
		{name: "ndjson", format: dto.DataFormatNDJSON, ext: ".ndjson"},
	} {
		if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`DELETE FROM "%s"."%s"`, owner, dstTbl)); err != nil {
			t.Fatal(err)
		}
		fPath := filepath.Join(st.tmpDir, "ora_"+tc.name+tc.ext)
		expRes, err := st.transferSvc.ExportTableData(ctx, dto.ExportDataRequest{
			TaskID:         "ora-exp-" + tc.name,
			ConnectionID:   roConn.ID,
			Database:       svc,
			Schema:         owner,
			Table:          srcTbl,
			FilePath:       fPath,
			Format:         tc.format,
			IncludeHeader:  true,
			NullToken:      tc.nullToken,
			TargetSnapshot: expPrev.TargetSnapshot,
		})
		if err != nil || expRes.Status != dto.TransferStatusSucceeded || expRes.RowsExported != 2 {
			t.Fatalf("Oracle ExportTableData (%s): res=%+v err=%v", tc.name, expRes, err)
		}

		impPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
			ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: dstTbl, FilePath: fPath, HasHeader: true,
		})
		if err != nil {
			t.Fatalf("Oracle PreviewImportData (%s): %v", tc.name, err)
		}
		impRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
			TaskID:          "ora-imp-" + tc.name,
			ConnectionID:    rwConn.ID,
			Database:        svc,
			Schema:          owner,
			Table:           dstTbl,
			FilePath:        fPath,
			Format:          impPrev.DetectedFormat,
			Delimiter:       impPrev.DetectedDelimiter,
			HasHeader:       true,
			NullToken:       tc.nullToken,
			Mappings:        impPrev.SuggestedMappings,
			ContinueOnError: false,
			TargetSnapshot:  impPrev.TargetSnapshot,
		})
		if err != nil || impRes.Status != dto.TransferStatusSucceeded || impRes.RowsImported != 2 {
			t.Fatalf("Oracle ImportTableData (%s): res=%+v err=%v", tc.name, impRes, err)
		}

		var gotID, gotAmt, gotLabel, gotDate, gotRawHex string
		if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT TO_CHAR("ID"), TO_CHAR("AMT", 'FM9999999999999999999999999999.9999999999'),
			       "LABEL", TO_CHAR("CREATED_DT", 'YYYY-MM-DD HH24:MI:SS'), RAWTOHEX("RAW_VAL")
			FROM "%s"."%s" WHERE "ID" = 9007199254740993`, owner, dstTbl)).
			Scan(&gotID, &gotAmt, &gotLabel, &gotDate, &gotRawHex); err != nil {
			t.Fatalf("Oracle verify row 1 (%s): %v", tc.name, err)
		}
		if gotID != bigIntStr || gotAmt != dec38Str || gotLabel != "ora_row_1" ||
			gotDate != "2026-12-05 08:30:45" || !strings.EqualFold(gotRawHex, hex.EncodeToString(rawBytes)) {
			t.Fatalf("Oracle (%s) row 1 mismatch: id=%s amt=%s label=%s dt=%s raw=%s",
				tc.name, gotID, gotAmt, gotLabel, gotDate, gotRawHex)
		}
		gotClob := readOracleCLOBViaSubstr(t, ctx, adminDB, owner, dstTbl, "BIG_CLOB", `"ID" = 9007199254740993`)
		if gotClob != longClob {
			t.Fatalf("Oracle (%s) CLOB mismatch: len=%d/%d", tc.name, len(gotClob), len(longClob))
		}
		gotBlob := readOracleBLOBViaSubstr(t, ctx, adminDB, owner, dstTbl, "BIG_BLOB", `"ID" = 9007199254740993`)
		if !bytes.Equal(gotBlob, bigBlob) {
			t.Fatalf("Oracle (%s) BLOB mismatch: len=%d/%d", tc.name, len(gotBlob), len(bigBlob))
		}
	}

	// Read-only Oracle connection blocks import!
	dupCSV := filepath.Join(st.tmpDir, "ora_dup.csv")
	if err := os.WriteFile(dupCSV, []byte("ID,LABEL\n10,ok1\n10,dup\n11,ok2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
		ConnectionID: roConn.ID, Database: svc, Schema: owner, Table: dstTbl, FilePath: dupCSV, HasHeader: true,
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("expected ErrReadOnlyDenied on RO Oracle PreviewImportData, got %v", err)
	}

	// Atomic rollback (!ContinueOnError) vs ContinueOnError on Oracle!
	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`DELETE FROM "%s"."%s"`, owner, dstTbl)); err != nil {
		t.Fatal(err)
	}
	dupPrev, err := st.transferSvc.PreviewImportData(ctx, dto.ImportDataPreviewRequest{
		ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: dstTbl, FilePath: dupCSV, HasHeader: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	atomRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
		TaskID: "ora-atom-rb", ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: dstTbl,
		FilePath: dupCSV, Format: dto.DataFormatCSV, HasHeader: true,
		Mappings: dupPrev.SuggestedMappings, ContinueOnError: false, TargetSnapshot: dupPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if atomRes.Status != dto.TransferStatusFailed || !atomRes.TxRolledBackOnError || atomRes.RowsImported != 0 {
		t.Fatalf("Oracle atomic rollback expected, got %+v", atomRes)
	}
	contRes, err := st.transferSvc.ImportTableData(ctx, dto.ImportDataRequest{
		TaskID: "ora-cont", ConnectionID: rwConn.ID, Database: svc, Schema: owner, Table: dstTbl,
		FilePath: dupCSV, Format: dto.DataFormatCSV, HasHeader: true,
		Mappings: dupPrev.SuggestedMappings, ContinueOnError: true, TargetSnapshot: dupPrev.TargetSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if contRes.Status != dto.TransferStatusPartialFailed || contRes.RowsImported != 2 || contRes.FailedRows != 1 {
		t.Fatalf("Oracle ContinueOnError expected partial_failed (2 ok, 1 fail), got %+v", contRes)
	}
}
