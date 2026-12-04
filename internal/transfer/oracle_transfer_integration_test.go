package transfer_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	go_ora "github.com/sijms/go-ora/v3"

	"hesper/internal/driver"
	oracledrv "hesper/internal/driver/oracle"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type realOracleTransferStack struct {
	connSvc     *service.ConnectionService
	transferSvc *service.TransferService
	sessMgr     *session.Manager
	tunnelMgr   *tunnel.Manager
	tmpDir      string
}

func newRealOracleTransferStack(t *testing.T) *realOracleTransferStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	reg.Register(oracledrv.NewOpener())

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(dir, "spill")})
	t.Cleanup(resMgr.CloseAll)

	connSvc := service.NewConnectionService(localDB, secret.NewFileOnlyStore(dir), nil, resMgr)
	sessMgr := session.NewManager(reg, connSvc.ResolveConfig)
	tunnelMgr := tunnel.NewManager(localDB, sessMgr.MarkConnectionLost)
	connSvc.SetSessionManager(sessMgr)
	connSvc.SetTunnelManager(tunnelMgr)
	t.Cleanup(func() {
		sessMgr.CloseAll()
		tunnelMgr.CloseAll()
	})

	transferSvc := service.NewTransferService(sessMgr)
	transferSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	transferSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realOracleTransferStack{
		connSvc:     connSvc,
		transferSvc: transferSvc,
		sessMgr:     sessMgr,
		tunnelMgr:   tunnelMgr,
		tmpDir:      dir,
	}
}

func openOracleTransferAdminDB(t *testing.T, host string, port int, svc, user, pass string) *sql.DB {
	t.Helper()
	u := url.URL{
		Scheme:   "oracle",
		User:     url.UserPassword(user, pass),
		Host:     net.JoinHostPort(host, strconv.Itoa(port)),
		Path:     "/" + svc,
		RawQuery: "FAST+LOGIN=FALSE&SERVER+LOCATION=UTC",
	}
	db := sql.OpenDB(go_ora.NewConnector(u.String()))
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func readOracleCLOBViaSubstr(t *testing.T, ctx context.Context, db *sql.DB, owner, table, col, whereSQL string) string {
	t.Helper()
	var totalChars int
	qLen := fmt.Sprintf(`SELECT NVL(DBMS_LOB.GETLENGTH("%s"), -1) FROM "%s"."%s" WHERE %s`, col, owner, table, whereSQL)
	if err := db.QueryRowContext(ctx, qLen).Scan(&totalChars); err != nil {
		t.Fatalf("read CLOB length (%s.%s): %v", table, col, err)
	}
	if totalChars <= 0 {
		return ""
	}
	var sb strings.Builder
	const chunkChars = 500
	for pos := 1; pos <= totalChars; pos += chunkChars {
		var part string
		qPart := fmt.Sprintf(`SELECT DBMS_LOB.SUBSTR("%s", %d, %d) FROM "%s"."%s" WHERE %s`, col, chunkChars, pos, owner, table, whereSQL)
		if err := db.QueryRowContext(ctx, qPart).Scan(&part); err != nil {
			t.Fatalf("read CLOB chunk pos=%d (%s.%s): %v", pos, table, col, err)
		}
		sb.WriteString(part)
	}
	return sb.String()
}

func readOracleBLOBViaSubstr(t *testing.T, ctx context.Context, db *sql.DB, owner, table, col, whereSQL string) []byte {
	t.Helper()
	var totalBytes int
	qLen := fmt.Sprintf(`SELECT NVL(DBMS_LOB.GETLENGTH("%s"), -1) FROM "%s"."%s" WHERE %s`, col, owner, table, whereSQL)
	if err := db.QueryRowContext(ctx, qLen).Scan(&totalBytes); err != nil {
		t.Fatalf("read BLOB length (%s.%s): %v", table, col, err)
	}
	if totalBytes <= 0 {
		return nil
	}
	out := make([]byte, 0, totalBytes)
	const chunkBytes = 1000
	for pos := 1; pos <= totalBytes; pos += chunkBytes {
		var hexPart string
		qPart := fmt.Sprintf(`SELECT RAWTOHEX(DBMS_LOB.SUBSTR("%s", %d, %d)) FROM "%s"."%s" WHERE %s`, col, chunkBytes, pos, owner, table, whereSQL)
		if err := db.QueryRowContext(ctx, qPart).Scan(&hexPart); err != nil {
			t.Fatalf("read BLOB chunk pos=%d (%s.%s): %v", pos, table, col, err)
		}
		raw, err := hex.DecodeString(hexPart)
		if err != nil {
			t.Fatalf("decode BLOB hex chunk pos=%d: %v", pos, err)
		}
		out = append(out, raw...)
	}
	return out
}

func TestOracleRealTransferRoundTripAndSafety(t *testing.T) {
	require := os.Getenv("HESPER_REQUIRE_ORACLE") == "1"
	if !require && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD (or HESPER_REQUIRE_ORACLE=1) to run real Oracle transfer tests")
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
		t.Skip("incomplete Oracle env vars for real Oracle transfer integration test")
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
		t.Skipf("Oracle endpoint unreachable: %v", err)
	}

	// Unique isolated scratch object names so shared fixtures are never touched.
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
	tblAudit := "TR_AUD_" + sfx
	tblParent := "TR_PAR_" + sfx
	tblChild := "TR_CHD_" + sfx
	idxParentCode := "UQ_TR_" + sfx
	trgParentAud := "TRG_TR_" + sfx
	tblXML := "TR_XML_" + sfx
	tblBFile := "TR_BF_" + sfx
	tblCycA := "TR_CYCA_" + sfx
	tblCycB := "TR_CYCB_" + sfx
	tblDMLTx := "TR_TX_" + sfx
	tblLeak := "TR_LEAK_" + sfx

	execAdmin := func(stmt string) {
		t.Helper()
		if _, err := adminDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("admin SQL failed (%s): %v", stmt, err)
		}
	}
	dropIgnore := func(stmt string) {
		_, _ = adminDB.ExecContext(context.Background(), stmt)
	}
	t.Cleanup(func() {
		dropIgnore(fmt.Sprintf(`DROP TRIGGER "%s"."%s"`, owner, trgParentAud))
		for _, tbl := range []string{tblChild, tblParent, tblAudit, tblXML, tblBFile, tblCycA, tblCycB, tblDMLTx, tblLeak} {
			dropIgnore(fmt.Sprintf(`DROP TABLE "%s"."%s" CASCADE CONSTRAINTS PURGE`, owner, tbl))
		}
	})

	// Build fixture schema: audit + parent (identity ALWAYS, virtual col, standalone unique index,
	// trigger, NUMBER(38), NUMBER(20,6), DATE, TIMESTAMP(6), TSTZ, VARCHAR2, CLOB, RAW, BLOB) + child FK.
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(18) GENERATED ALWAYS AS IDENTITY NOT NULL,
		"PARENT_ID" NUMBER(18) NOT NULL,
		"EVENT_TAG" VARCHAR2(40 CHAR) NOT NULL,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblAudit, tblAudit))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(18) GENERATED ALWAYS AS IDENTITY NOT NULL,
		"CODE" VARCHAR2(40 CHAR) NOT NULL,
		"BIG_NUM" NUMBER(38, 0),
		"PRICE" NUMBER(20, 6),
		"CREATED_DT" DATE,
		"UPDATED_TS" TIMESTAMP(6),
		"TZ_TS" TIMESTAMP(6) WITH TIME ZONE,
		"NOTE" VARCHAR2(200 CHAR),
		"NOTE_LEN" NUMBER GENERATED ALWAYS AS (LENGTH("NOTE")) VIRTUAL,
		"DOC" CLOB,
		"RAW_DATA" RAW(32),
		"BIN_BLOB" BLOB,
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID")
	)`, owner, tblParent, tblParent))

	execAdmin(fmt.Sprintf(`CREATE UNIQUE INDEX "%s"."%s" ON "%s"."%s" ("CODE")`, owner, idxParentCode, owner, tblParent))

	execAdmin(fmt.Sprintf(`CREATE OR REPLACE TRIGGER "%s"."%s"
		AFTER INSERT ON "%s"."%s"
		FOR EACH ROW
	BEGIN
		INSERT INTO "%s"."%s" ("PARENT_ID", "EVENT_TAG") VALUES (:NEW."ID", 'auto');
	END;`, owner, trgParentAud, owner, tblParent, owner, tblAudit))

	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" (
		"ID" NUMBER(18) NOT NULL,
		"PARENT_ID" NUMBER(18) NOT NULL,
		"LABEL" VARCHAR2(100 CHAR),
		CONSTRAINT "PK_%s" PRIMARY KEY ("ID"),
		CONSTRAINT "FK_%s_PAR" FOREIGN KEY ("PARENT_ID") REFERENCES "%s"."%s" ("ID")
	)`, owner, tblChild, tblChild, tblChild, owner, tblParent))

	// Seed Row 1 with 4800B UTF-8 CLOB (>4000B limit) & 4096B binary BLOB (>2000B HEXTORAW limit)
	// via PL/SQL DBMS_LOB block, Row 2 with EMPTY_CLOB()/EMPTY_BLOB(), Row 3 with SQL NULLs.
	const wantBigNum = "99999999999999999999999999999999999999"
	const wantPrice = "12345678901234.567890"
	const wantDate = "2026-07-01 10:20:30"
	const wantTS = "2026-07-01 10:20:30.123456"
	const wantTSTZ = "2026-07-01 10:20:30.123456 +08:00"
	const wantNote = "it's line1\r\n中文第二行"
	const wantRawHex = "DEADBEEF01020304"

	wantCLOB := strings.Repeat("Oracle-CLOB-'quoted'-中文块-", 180) // > 4800 UTF-8 bytes
	wantBLOB := make([]byte, 4096)
	for i := range wantBLOB {
		wantBLOB[i] = byte((i*31 + 17) & 0xFF)
	}

	var seedPLSQL strings.Builder
	seedPLSQL.WriteString("DECLARE\n  v_clob CLOB;\n  v_blob BLOB;\nBEGIN\n")
	seedPLSQL.WriteString("  DBMS_LOB.CREATETEMPORARY(v_clob, TRUE, DBMS_LOB.CALL);\n")
	seedPLSQL.WriteString("  DBMS_LOB.CREATETEMPORARY(v_blob, TRUE, DBMS_LOB.CALL);\n")
	for off := 0; off < len(wantCLOB); {
		end := off + 900
		if end > len(wantCLOB) {
			end = len(wantCLOB)
		}
		for end < len(wantCLOB) && (wantCLOB[end]&0xC0) == 0x80 {
			end--
		}
		chunk := strings.ReplaceAll(wantCLOB[off:end], "'", "''")
		fmt.Fprintf(&seedPLSQL, "  DBMS_LOB.APPEND(v_clob, TO_CLOB('%s'));\n", chunk)
		off = end
	}
	for off := 0; off < len(wantBLOB); off += 1500 {
		end := off + 1500
		if end > len(wantBLOB) {
			end = len(wantBLOB)
		}
		chunk := wantBLOB[off:end]
		fmt.Fprintf(&seedPLSQL, "  DBMS_LOB.WRITEAPPEND(v_blob, %d, HEXTORAW('%s'));\n", len(chunk), strings.ToUpper(hex.EncodeToString(chunk)))
	}
	fmt.Fprintf(&seedPLSQL, `  INSERT INTO "%s"."%s" ("CODE", "BIG_NUM", "PRICE", "CREATED_DT", "UPDATED_TS", "TZ_TS", "NOTE", "DOC", "RAW_DATA", "BIN_BLOB")
    VALUES ('P1', %s, %s, TO_DATE('%s', 'YYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN'),
            TO_TIMESTAMP('%s', 'YYYY-MM-DD HH24:MI:SS.FF6', 'NLS_CALENDAR=GREGORIAN'),
            TO_TIMESTAMP_TZ('%s', 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM', 'NLS_CALENDAR=GREGORIAN'),
            'it''s line1' || CHR(13) || CHR(10) || '中文第二行', v_clob, HEXTORAW('%s'), v_blob);
  DBMS_LOB.FREETEMPORARY(v_clob);
  DBMS_LOB.FREETEMPORARY(v_blob);
END;`, owner, tblParent, wantBigNum, wantPrice, wantDate, wantTS, wantTSTZ, wantRawHex)
	execAdmin(seedPLSQL.String())

	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("CODE", "NOTE", "DOC", "BIN_BLOB") VALUES ('P2', 'empty-lobs', EMPTY_CLOB(), EMPTY_BLOB())`, owner, tblParent))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("CODE", "NOTE", "DOC", "BIN_BLOB") VALUES ('P3', NULL, NULL, NULL)`, owner, tblParent))

	var p1ID, p2ID, maxParentID, initAuditCount int64
	if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT "ID" FROM "%s"."%s" WHERE "CODE" = 'P1'`, owner, tblParent)).Scan(&p1ID); err != nil {
		t.Fatalf("query P1 ID: %v", err)
	}
	if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT "ID" FROM "%s"."%s" WHERE "CODE" = 'P2'`, owner, tblParent)).Scan(&p2ID); err != nil {
		t.Fatalf("query P2 ID: %v", err)
	}
	if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT MAX("ID") FROM "%s"."%s"`, owner, tblParent)).Scan(&maxParentID); err != nil {
		t.Fatalf("query maxParentID: %v", err)
	}
	if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"."%s"`, owner, tblAudit)).Scan(&initAuditCount); err != nil {
		t.Fatalf("query initAuditCount: %v", err)
	}
	if initAuditCount != 3 {
		t.Fatalf("expected trigger to seed 3 audit rows, got %d", initAuditCount)
	}

	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("ID", "PARENT_ID", "LABEL") VALUES (101, %d, 'child-of-p1')`, owner, tblChild, p1ID))
	execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("ID", "PARENT_ID", "LABEL") VALUES (102, %d, 'child-of-p2')`, owner, tblChild, p2ID))

	// Negative-control scratch tables.
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" ("ID" NUMBER(10) PRIMARY KEY, "DOC" XMLTYPE)`, owner, tblXML))
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" ("ID" NUMBER(10) PRIMARY KEY, "EXT_F" BFILE)`, owner, tblBFile))
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" ("ID" NUMBER(10) PRIMARY KEY, "B_ID" NUMBER(10))`, owner, tblCycA))
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" ("ID" NUMBER(10) PRIMARY KEY, "A_ID" NUMBER(10) REFERENCES "%s"."%s" ("ID"))`, owner, tblCycB, owner, tblCycA))
	execAdmin(fmt.Sprintf(`ALTER TABLE "%s"."%s" ADD CONSTRAINT "FK_%s_B" FOREIGN KEY ("B_ID") REFERENCES "%s"."%s" ("ID")`, owner, tblCycA, tblCycA, owner, tblCycB))
	execAdmin(fmt.Sprintf(`CREATE TABLE "%s"."%s" ("ID" NUMBER(10) PRIMARY KEY, "TAG" VARCHAR2(40 CHAR))`, owner, tblDMLTx))

	// Set up real Hesper ConnectionService + SessionManager + TransferService stack.
	stack := newRealOracleTransferStack(t)
	oraRW := saveTransferConn(t, stack.connSvc, dto.SaveConnectionRequest{
		Name:     "ora-real-rw",
		Driver:   dto.EngineOracle,
		ReadOnly: false,
		Params: dto.ConnectionParams{
			Host:            host,
			Port:            port,
			Username:        ownerUser,
			DefaultDatabase: svc,
		},
		Password:       ownerPass,
		UpdatePassword: true,
	})
	oraRO := saveTransferConn(t, stack.connSvc, dto.SaveConnectionRequest{
		Name:     "ora-real-ro",
		Driver:   dto.EngineOracle,
		ReadOnly: true,
		Params: dto.ConnectionParams{
			Host:            host,
			Port:            port,
			Username:        ownerUser,
			DefaultDatabase: svc,
		},
		Password:       ownerPass,
		UpdatePassword: true,
	})

	exportPath := filepath.Join(stack.tmpDir, "oracle_roundtrip.sql")

	// 1. Read-only connection: PreviewExportSQL + ExportTablesSQL succeed, PreviewImportSQL/ImportSQLFile blocked.
	t.Run("ro_preview_export_and_import_guard", func(t *testing.T) {
		childOnlyPrev, err := stack.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: oraRO.ID,
			Database:     svc,
			Schema:       owner,
			Tables:       []string{tblChild},
			IncludeDDL:   true,
			IncludeData:  true,
		})
		if err != nil {
			t.Fatalf("PreviewExportSQL(child only): %v", err)
		}
		if !childOnlyPrev.CanExport || !slices.Contains(childOnlyPrev.ExternalFKParents, tblParent) {
			t.Fatalf("expected CanExport=true and ExternalFKParents containing %s, got %+v", tblParent, childOnlyPrev)
		}

		fullPrev, err := stack.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: oraRO.ID,
			Database:     svc,
			Schema:       owner,
			Tables:       []string{tblChild, tblParent, tblAudit},
			IncludeDDL:   true,
			IncludeData:  true,
		})
		if err != nil {
			t.Fatalf("PreviewExportSQL(full): %v", err)
		}
		if !fullPrev.CanExport || len(fullPrev.SnapshotWarnings) == 0 {
			t.Fatalf("expected CanExport=true and identity SnapshotWarnings, got %+v", fullPrev)
		}

		expRes, err := stack.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID:           "ora-real-exp-ro",
			ConnectionID:     oraRO.ID,
			Database:         svc,
			Schema:           owner,
			Tables:           []string{tblChild, tblParent, tblAudit},
			FilePath:         exportPath,
			IncludeDDL:       true,
			IncludeData:      true,
			IncludeDropTable: true,
			TargetSnapshot:   fullPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("RO ExportTablesSQL failed: %v", err)
		}
		if expRes.Status != dto.TransferStatusSucceeded || expRes.TablesExported != 3 || expRes.RowsExported != 8 {
			t.Fatalf("unexpected RO export result: %+v", expRes)
		}

		// Verify exported SQL topological ordering (DROP child before parent, CREATE parent before child, COMMIT before Phase 4).
		exportedRaw, readErr := os.ReadFile(exportPath)
		if readErr != nil {
			t.Fatalf("read exported SQL: %v", readErr)
		}
		exportedSQL := string(exportedRaw)
		dropChildIdx := strings.Index(exportedSQL, fmt.Sprintf(`DROP TABLE IF EXISTS "%s"."%s";`, owner, tblChild))
		dropParentIdx := strings.Index(exportedSQL, fmt.Sprintf(`DROP TABLE IF EXISTS "%s"."%s";`, owner, tblParent))
		createParentIdx := strings.Index(exportedSQL, fmt.Sprintf(`CREATE TABLE "%s"."%s"`, owner, tblParent))
		createChildIdx := strings.Index(exportedSQL, fmt.Sprintf(`CREATE TABLE "%s"."%s"`, owner, tblChild))
		commitIdx := strings.Index(exportedSQL, "COMMIT;\n")
		triggerIdx := strings.Index(exportedSQL, fmt.Sprintf(`CREATE OR REPLACE TRIGGER "%s"."%s"`, owner, trgParentAud))
		alterLimitIdx := strings.Index(exportedSQL, fmt.Sprintf(`ALTER TABLE "%s"."%s" MODIFY ("ID" GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE));`, owner, tblParent))
		if dropChildIdx < 0 || dropParentIdx < 0 || dropChildIdx >= dropParentIdx ||
			createParentIdx < 0 || createChildIdx < 0 || createParentIdx >= createChildIdx ||
			commitIdx < 0 || triggerIdx < 0 || alterLimitIdx < 0 ||
			commitIdx >= triggerIdx || triggerIdx >= alterLimitIdx {
			t.Fatalf("unexpected Oracle 4-phase SQL ordering (dropC=%d dropP=%d createP=%d createC=%d commit=%d trigger=%d alterLimit=%d)",
				dropChildIdx, dropParentIdx, createParentIdx, createChildIdx, commitIdx, triggerIdx, alterLimitIdx)
		}

		// Read-only Oracle connection MUST reject both PreviewImportSQL and ImportSQLFile.
		var ae *dto.AppError
		if _, err := stack.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: oraRO.ID,
			Database:     svc,
			Schema:       owner,
			FilePath:     exportPath,
		}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
			t.Fatalf("RO PreviewImportSQL must return ErrReadOnlyDenied, got %v", err)
		}
		if _, err := stack.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID:         "ora-ro-imp-blocked",
			ConnectionID:   oraRO.ID,
			Database:       svc,
			Schema:         owner,
			FilePath:       exportPath,
			TargetSnapshot: fullPrev.TargetSnapshot,
		}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
			t.Fatalf("RO ImportSQLFile must return ErrReadOnlyDenied, got %v", err)
		}

		// Also verify low-privilege READ-only user (HESPER_QA) can preview export on ORDERS when configured.
		if qaUser, qaPass := os.Getenv("ORACLE_USER"), os.Getenv("ORACLE_PASSWORD"); qaUser != "" && qaPass != "" {
			oraQA := saveTransferConn(t, stack.connSvc, dto.SaveConnectionRequest{
				Name:     "ora-real-qa",
				Driver:   dto.EngineOracle,
				ReadOnly: true,
				Params: dto.ConnectionParams{
					Host:            host,
					Port:            port,
					Username:        qaUser,
					DefaultDatabase: svc,
				},
				Password:       qaPass,
				UpdatePassword: true,
			})
			qaPrev, err := stack.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
				ConnectionID: oraQA.ID,
				Database:     svc,
				Schema:       owner,
				Tables:       []string{"ORDERS"},
				IncludeDDL:   true,
				IncludeData:  true,
			})
			if err != nil || !qaPrev.CanExport {
				t.Fatalf("HESPER_QA PreviewExportSQL(ORDERS) failed: prev=%+v err=%v", qaPrev, err)
			}
		}
	})

	// 2. Full round-trip import on writable owner connection + exact fidelity + trigger non-doubling + identity continuity.
	t.Run("rw_roundtrip_import_fidelity_trigger_and_identity", func(t *testing.T) {
		impPrev, err := stack.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: oraRW.ID,
			Database:     svc,
			Schema:       owner,
			FilePath:     exportPath,
		})
		if err != nil {
			t.Fatalf("RW PreviewImportSQL: %v", err)
		}
		impRes, err := stack.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID:                 "ora-real-imp-rw",
			ConnectionID:           oraRW.ID,
			Database:               svc,
			Schema:                 owner,
			FilePath:               exportPath,
			ExpectedFileSizeBytes:  impPrev.FileSizeBytes,
			ExpectedFileModTimeNs:  impPrev.FileModTimeNs,
			ExpectedFileHeadSHA256: impPrev.FileHeadSHA256,
			TargetSnapshot:         impPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("RW ImportSQLFile transport error: %v", err)
		}
		if impRes.Status != dto.TransferStatusSucceeded || impRes.FailedStmts != 0 {
			t.Fatalf("RW ImportSQLFile failed: %+v", impRes)
		}

		// Verify Row 1 exact scalar & LOB fidelity.
		var gotID, gotNoteLen int64
		var gotBigNum, gotPrice, gotDT, gotTS, gotTSTZ, gotNote, gotRawHex string
		qRow1 := fmt.Sprintf(`SELECT "ID", TO_CHAR("BIG_NUM", 'TM9'), TO_CHAR("PRICE", 'FM99999999999999999990.000000'),
			TO_CHAR("CREATED_DT", 'YYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN'),
			TO_CHAR("UPDATED_TS", 'YYYY-MM-DD HH24:MI:SS.FF6', 'NLS_CALENDAR=GREGORIAN'),
			TO_CHAR("TZ_TS", 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM', 'NLS_CALENDAR=GREGORIAN'),
			"NOTE", "NOTE_LEN", RAWTOHEX("RAW_DATA")
			FROM "%s"."%s" WHERE "CODE" = 'P1'`, owner, tblParent)
		if err := adminDB.QueryRowContext(ctx, qRow1).Scan(&gotID, &gotBigNum, &gotPrice, &gotDT, &gotTS, &gotTSTZ, &gotNote, &gotNoteLen, &gotRawHex); err != nil {
			t.Fatalf("verify P1 scalars: %v", err)
		}
		if gotID != p1ID || gotBigNum != wantBigNum || gotPrice != wantPrice ||
			gotDT != wantDate || gotTS != wantTS || gotTSTZ != wantTSTZ ||
			gotNote != wantNote || gotRawHex != wantRawHex {
			t.Fatalf("P1 scalar mismatch: id=%d/%d big=%s price=%s dt=%s ts=%s tz=%s note=%q raw=%s",
				gotID, p1ID, gotBigNum, gotPrice, gotDT, gotTS, gotTSTZ, gotNote, gotRawHex)
		}
		if gotNoteLen != int64(len([]rune(wantNote))) {
			t.Fatalf("virtual column NOTE_LEN mismatch: got=%d want=%d", gotNoteLen, len([]rune(wantNote)))
		}
		gotCLOB := readOracleCLOBViaSubstr(t, ctx, adminDB, owner, tblParent, "DOC", `"CODE" = 'P1'`)
		if gotCLOB != wantCLOB {
			t.Fatalf("P1 CLOB mismatch: gotLen=%d wantLen=%d", len(gotCLOB), len(wantCLOB))
		}
		gotBLOB := readOracleBLOBViaSubstr(t, ctx, adminDB, owner, tblParent, "BIN_BLOB", `"CODE" = 'P1'`)
		if !bytes.Equal(gotBLOB, wantBLOB) {
			t.Fatalf("P1 BLOB mismatch: gotLen=%d wantLen=%d", len(gotBLOB), len(wantBLOB))
		}

		// Verify Row 2 EMPTY_CLOB() / EMPTY_BLOB() (length=0, NOT NULL) vs Row 3 SQL NULL (length=-1).
		var p2DocLen, p2BlobLen, p3DocLen, p3BlobLen int
		qLobState := fmt.Sprintf(`SELECT CASE WHEN "DOC" IS NULL THEN -1 ELSE DBMS_LOB.GETLENGTH("DOC") END,
			CASE WHEN "BIN_BLOB" IS NULL THEN -1 ELSE DBMS_LOB.GETLENGTH("BIN_BLOB") END
			FROM "%s"."%s" WHERE "CODE" = :1`, owner, tblParent)
		if err := adminDB.QueryRowContext(ctx, qLobState, "P2").Scan(&p2DocLen, &p2BlobLen); err != nil {
			t.Fatalf("verify P2 empty LOBs: %v", err)
		}
		if p2DocLen != 0 || p2BlobLen != 0 {
			t.Fatalf("P2 EMPTY_CLOB()/EMPTY_BLOB() must be non-NULL len 0, got doc=%d blob=%d", p2DocLen, p2BlobLen)
		}
		if err := adminDB.QueryRowContext(ctx, qLobState, "P3").Scan(&p3DocLen, &p3BlobLen); err != nil {
			t.Fatalf("verify P3 NULL LOBs: %v", err)
		}
		if p3DocLen != -1 || p3BlobLen != -1 {
			t.Fatalf("P3 SQL NULL LOBs must stay NULL (-1), got doc=%d blob=%d", p3DocLen, p3BlobLen)
		}

		// Verify child rows preserved and audit rows did NOT double during Phase 3 data load (3, not 6).
		var childCount, auditCount int64
		if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"."%s"`, owner, tblChild)).Scan(&childCount); err != nil {
			t.Fatalf("verify child count: %v", err)
		}
		if childCount != 2 {
			t.Fatalf("expected 2 child rows after import, got %d", childCount)
		}
		if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"."%s"`, owner, tblAudit)).Scan(&auditCount); err != nil {
			t.Fatalf("verify audit count: %v", err)
		}
		if auditCount != 3 {
			t.Fatalf("audit rows must NOT double during import: expected 3, got %d", auditCount)
		}

		// Verify standalone unique index & GENERATED ALWAYS identity restored.
		var uniqueness string
		if err := adminDB.QueryRowContext(ctx, `SELECT UNIQUENESS FROM ALL_INDEXES WHERE OWNER = :1 AND INDEX_NAME = :2`, owner, idxParentCode).Scan(&uniqueness); err != nil {
			t.Fatalf("verify standalone unique index: %v", err)
		}
		if uniqueness != "UNIQUE" {
			t.Fatalf("expected standalone index %s UNIQUENESS=UNIQUE, got %q", idxParentCode, uniqueness)
		}
		var genType string
		if err := adminDB.QueryRowContext(ctx, `SELECT GENERATION_TYPE FROM ALL_TAB_IDENTITY_COLS WHERE OWNER = :1 AND TABLE_NAME = :2 AND COLUMN_NAME = 'ID'`, owner, tblParent).Scan(&genType); err != nil {
			t.Fatalf("verify identity generation type: %v", err)
		}
		if genType != "ALWAYS" {
			t.Fatalf("expected restored identity GENERATION_TYPE=ALWAYS, got %q", genType)
		}

		// Insert 1 new row after import: must get ID > maxParentID (no ORA-00001) and fire trigger (+1 audit row -> 4).
		execAdmin(fmt.Sprintf(`INSERT INTO "%s"."%s" ("CODE", "NOTE") VALUES ('P4_POST', 'post-import')`, owner, tblParent))
		var newID, afterAuditCount int64
		if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT "ID" FROM "%s"."%s" WHERE "CODE" = 'P4_POST'`, owner, tblParent)).Scan(&newID); err != nil {
			t.Fatalf("query new post-import ID: %v", err)
		}
		if newID <= maxParentID {
			t.Fatalf("post-import identity must exceed %d (START WITH LIMIT VALUE), got %d", maxParentID, newID)
		}
		if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"."%s"`, owner, tblAudit)).Scan(&afterAuditCount); err != nil {
			t.Fatalf("query post-import audit count: %v", err)
		}
		if afterAuditCount != 4 {
			t.Fatalf("restored trigger must fire on post-import insert (expected 4 audit rows), got %d", afterAuditCount)
		}
	})

	// 3. Negative controls: XMLTYPE, BFILE, cyclic FKs, SQL*Plus directives, implicit-commit DDL inside open DML tx.
	t.Run("negative_controls", func(t *testing.T) {
		var ae *dto.AppError

		// 3a. XMLTYPE & BFILE rejected before creating output file.
		for _, badTbl := range []string{tblXML, tblBFile} {
			prev, err := stack.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
				ConnectionID: oraRW.ID, Database: svc, Schema: owner, Tables: []string{badTbl}, IncludeDDL: true, IncludeData: true,
			})
			if err != nil {
				t.Fatalf("PreviewExportSQL(%s): %v", badTbl, err)
			}
			if prev.CanExport || len(prev.UnsupportedObjects) == 0 {
				t.Fatalf("unsupported table %s must return CanExport=false, got %+v", badTbl, prev)
			}
			badOut := filepath.Join(stack.tmpDir, badTbl+".sql")
			if _, err := stack.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
				TaskID: "bad-" + badTbl, ConnectionID: oraRW.ID, Database: svc, Schema: owner,
				Tables: []string{badTbl}, FilePath: badOut, IncludeDDL: true, IncludeData: true,
				TargetSnapshot: prev.TargetSnapshot,
			}); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
				t.Fatalf("ExportTablesSQL(%s) must return ErrUnsupported, got %v", badTbl, err)
			}
			if _, statErr := os.Stat(badOut); !os.IsNotExist(statErr) {
				t.Fatalf("failed export of %s must not leave file %s", badTbl, badOut)
			}
		}

		// 3b. Cyclic FK tables rejected before creating output file.
		cycPrev, err := stack.transferSvc.PreviewExportSQL(ctx, dto.ExportSQLPreviewRequest{
			ConnectionID: oraRW.ID, Database: svc, Schema: owner, Tables: []string{tblCycA, tblCycB}, IncludeDDL: true, IncludeData: true,
		})
		if err != nil {
			t.Fatalf("PreviewExportSQL(cyclic): %v", err)
		}
		if cycPrev.CanExport || len(cycPrev.UnsupportedObjects) == 0 {
			t.Fatalf("cyclic FK tables must return CanExport=false, got %+v", cycPrev)
		}
		cycOut := filepath.Join(stack.tmpDir, "cyclic.sql")
		if _, err := stack.transferSvc.ExportTablesSQL(ctx, dto.ExportSQLRequest{
			TaskID: "bad-cyclic", ConnectionID: oraRW.ID, Database: svc, Schema: owner,
			Tables: []string{tblCycA, tblCycB}, FilePath: cycOut, IncludeDDL: true, IncludeData: true,
			TargetSnapshot: cycPrev.TargetSnapshot,
		}); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
			t.Fatalf("ExportTablesSQL(cyclic) must return ErrUnsupported, got %v", err)
		}
		if _, statErr := os.Stat(cycOut); !os.IsNotExist(statErr) {
			t.Fatalf("cyclic export must not leave file %s", cycOut)
		}

		// 3c. SQL*Plus directive rejected upfront (ErrUnsupported at line 1, 0 rows inserted).
		sqlplusPath := filepath.Join(stack.tmpDir, "sqlplus.sql")
		sqlplusScript := fmt.Sprintf("SET DEFINE OFF\nINSERT INTO \"%s\".\"%s\" VALUES (1, '&myvar');\nCOMMIT;\n", owner, tblDMLTx)
		if err := os.WriteFile(sqlplusPath, []byte(sqlplusScript), 0o600); err != nil {
			t.Fatal(err)
		}
		spPrev, err := stack.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: oraRW.ID, Database: svc, Schema: owner, FilePath: sqlplusPath,
		})
		if err != nil {
			t.Fatalf("PreviewImportSQL(sqlplus): %v", err)
		}
		spRes, err := stack.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "ora-sqlplus", ConnectionID: oraRW.ID, Database: svc, Schema: owner,
			FilePath: sqlplusPath, TargetSnapshot: spPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("ImportSQLFile(sqlplus) transport error: %v", err)
		}
		if spRes.Status != dto.TransferStatusFailed || len(spRes.Errors) != 1 ||
			spRes.Errors[0].ErrorCode != dto.ErrUnsupported || spRes.Errors[0].Line != 1 {
			t.Fatalf("SQL*Plus directive must fail with ErrUnsupported at line 1, got %+v", spRes)
		}

		// 3d. Implicit-commit DDL inside open DML tx rejected BEFORE dispatch + rolls back uncommitted INSERT.
		ddlTxPath := filepath.Join(stack.tmpDir, "ddl_in_tx.sql")
		ddlTxScript := fmt.Sprintf("INSERT INTO \"%s\".\"%s\" VALUES (1, 'must-rollback');\nCREATE TABLE \"%s\".\"%s\" (\"ID\" NUMBER(10));\nCOMMIT;\n",
			owner, tblDMLTx, owner, tblLeak)
		if err := os.WriteFile(ddlTxPath, []byte(ddlTxScript), 0o600); err != nil {
			t.Fatal(err)
		}
		dtPrev, err := stack.transferSvc.PreviewImportSQL(ctx, dto.ImportSQLPreviewRequest{
			ConnectionID: oraRW.ID, Database: svc, Schema: owner, FilePath: ddlTxPath,
		})
		if err != nil {
			t.Fatalf("PreviewImportSQL(ddl_in_tx): %v", err)
		}
		dtRes, err := stack.transferSvc.ImportSQLFile(ctx, dto.ImportSQLRequest{
			TaskID: "ora-ddl-in-tx", ConnectionID: oraRW.ID, Database: svc, Schema: owner,
			FilePath: ddlTxPath, TargetSnapshot: dtPrev.TargetSnapshot,
		})
		if err != nil {
			t.Fatalf("ImportSQLFile(ddl_in_tx) transport error: %v", err)
		}
		if dtRes.Status != dto.TransferStatusFailed || !dtRes.TxRolledBackOnError ||
			len(dtRes.Errors) != 1 || dtRes.Errors[0].ErrorCode != dto.ErrUnsupported || dtRes.Errors[0].Line != 2 {
			t.Fatalf("implicit-commit DDL inside open Oracle DML tx must fail at line 2 + rollback, got %+v", dtRes)
		}
		var dmlCount, leakCount int64
		if err := adminDB.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"."%s"`, owner, tblDMLTx)).Scan(&dmlCount); err != nil {
			t.Fatalf("check rolled-back DML count: %v", err)
		}
		if dmlCount != 0 {
			t.Fatalf("uncommitted DML must be rolled back (expected 0 rows), got %d", dmlCount)
		}
		if err := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_TABLES WHERE OWNER = :1 AND TABLE_NAME = :2`, owner, tblLeak).Scan(&leakCount); err != nil {
			t.Fatalf("check leaked DDL table: %v", err)
		}
		if leakCount != 0 {
			t.Fatalf("pre-rejected DDL table %s must NOT exist in ALL_TABLES, count=%d", tblLeak, leakCount)
		}
	})
}
