package oracle

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestClassifyOracleExportColumn(t *testing.T) {
	supported := []struct {
		name     string
		col      oracleExportColMeta
		wantKind dto.ValueKind
		wantLOB  bool
		wantProj oracleProjectionKind
	}{
		{
			name:     "NUMBER(9,0)",
			col:      oracleExportColMeta{Name: "ID", BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 9, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
			wantKind: dto.KindInt,
			wantProj: projDirect,
		},
		{
			name:     "NUMBER(18,0)",
			col:      oracleExportColMeta{Name: "BIG_ID", BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}},
			wantKind: dto.KindBigInt,
			wantProj: projDirect,
		},
		{
			name:     "NUMBER(38,10)",
			col:      oracleExportColMeta{Name: "AMOUNT", BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 38, Valid: true}, Scale: sql.NullInt64{Int64: 10, Valid: true}},
			wantKind: dto.KindDecimal,
			wantProj: projDirect,
		},
		{
			name:     "BINARY_DOUBLE",
			col:      oracleExportColMeta{Name: "RATIO", BaseType: "BINARY_DOUBLE"},
			wantKind: dto.KindFloat,
			wantProj: projDirect,
		},
		{
			name:     "BOOLEAN",
			col:      oracleExportColMeta{Name: "ACTIVE", BaseType: "BOOLEAN"},
			wantKind: dto.KindBool,
			wantProj: projDirect,
		},
		{
			name:     "DATE",
			col:      oracleExportColMeta{Name: "D", BaseType: "DATE"},
			wantKind: dto.KindDateTime,
			wantProj: projDate,
		},
		{
			name:     "TIMESTAMP(6) WITH TIME ZONE",
			col:      oracleExportColMeta{Name: "TSZ", BaseType: "TIMESTAMP(6) WITH TIME ZONE"},
			wantKind: dto.KindDateTime,
			wantProj: projTimestampTZ,
		},
		{
			name:     "TIMESTAMP(3) WITH LOCAL TIME ZONE",
			col:      oracleExportColMeta{Name: "TSL", BaseType: "TIMESTAMP(3) WITH LOCAL TIME ZONE"},
			wantKind: dto.KindDateTime,
			wantProj: projTimestampLTZ,
		},
		{
			name:     "INTERVAL DAY(2) TO SECOND(6)",
			col:      oracleExportColMeta{Name: "DUR", BaseType: "INTERVAL DAY(2) TO SECOND(6)"},
			wantKind: dto.KindString,
			wantProj: projInterval,
		},
		{
			name:     "RAW(16)",
			col:      oracleExportColMeta{Name: "UUID", BaseType: "RAW", DataLength: 16},
			wantKind: dto.KindBinary,
			wantProj: projDirect,
		},
		{
			name:     "CHAR(0) view placeholder",
			col:      oracleExportColMeta{Name: "EMPTY_STR", BaseType: "CHAR", ZeroLength: true},
			wantKind: dto.KindString,
			wantProj: projZeroLenChar,
		},
		{
			name:     "NVARCHAR2(0) view placeholder",
			col:      oracleExportColMeta{Name: "EMPTY_NSTR", BaseType: "NVARCHAR2", ZeroLength: true},
			wantKind: dto.KindString,
			wantProj: projZeroLenNChar,
		},
		{
			name:     "RAW(0) view placeholder",
			col:      oracleExportColMeta{Name: "EMPTY_RAW", BaseType: "RAW", ZeroLength: true},
			wantKind: dto.KindBinary,
			wantProj: projZeroLenRaw,
		},
		{
			name:     "CLOB",
			col:      oracleExportColMeta{Name: "BODY", BaseType: "CLOB"},
			wantKind: dto.KindString,
			wantLOB:  true,
			wantProj: projDirect,
		},
		{
			name:     "NCLOB",
			col:      oracleExportColMeta{Name: "NBODY", BaseType: "NCLOB"},
			wantKind: dto.KindString,
			wantLOB:  true,
			wantProj: projDirect,
		},
		{
			name:     "BLOB",
			col:      oracleExportColMeta{Name: "BIN", BaseType: "BLOB"},
			wantKind: dto.KindBinary,
			wantLOB:  true,
			wantProj: projDirect,
		},
	}

	for _, tc := range supported {
		c := tc.col
		classifyOracleExportColumn(&c)
		if c.Unsupported != "" {
			t.Fatalf("%s: unexpectedly unsupported: %s", tc.name, c.Unsupported)
		}
		if c.ValueKind != tc.wantKind || c.IsLOB != tc.wantLOB || c.ProjKind != tc.wantProj {
			t.Fatalf("%s: got kind=%s lob=%v proj=%d, want kind=%s lob=%v proj=%d",
				tc.name, c.ValueKind, c.IsLOB, c.ProjKind, tc.wantKind, tc.wantLOB, tc.wantProj)
		}
	}

	unsupported := []oracleExportColMeta{
		{Name: "F", BaseType: "BFILE"},
		{Name: "L", BaseType: "LONG"},
		{Name: "LR", BaseType: "LONG RAW"},
		{Name: "X", BaseType: "XMLTYPE"},
		{Name: "J", BaseType: "JSON"},
		{Name: "V", BaseType: "VECTOR"},
		{Name: "A", BaseType: "ANYDATA"},
		{Name: "R", BaseType: "REF"},
		{Name: "G", BaseType: "SDO_GEOMETRY", DataTypeOwner: "MDSYS"},
		{Name: "BIGRAW", BaseType: "RAW", DataLength: maxOracleRawBytes + 1},
	}
	for _, col := range unsupported {
		c := col
		classifyOracleExportColumn(&c)
		if c.Unsupported == "" {
			t.Fatalf("expected column %s (%s/%s) to be rejected as unsupported", c.Name, c.DataTypeOwner, c.BaseType)
		}
	}
}

func TestParseOracleIdentityOptionsAndPostDataAlter(t *testing.T) {
	opts := parseOracleIdentityOptions("START WITH: 10, INCREMENT BY: 2, MAX_VALUE: 999999, MIN_VALUE: 1, CYCLE_FLAG: Y, CACHE_SIZE: 0, ORDER_FLAG: Y, SCALE_FLAG: Y, EXTEND_FLAG: N")
	want := "START WITH 10 INCREMENT BY 2 MINVALUE 1 MAXVALUE 999999 NOCACHE CYCLE ORDER SCALE NOEXTEND"
	if opts != want {
		t.Fatalf("parseOracleIdentityOptions:\ngot : %s\nwant: %s", opts, want)
	}

	optsCache := parseOracleIdentityOptions("START WITH: 1, INCREMENT BY: 1, MIN_VALUE: 1, MAX_VALUE: 99999, CACHE_SIZE: 20, CYCLE_FLAG: N, ORDER_FLAG: N")
	wantCache := "START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 99999 CACHE 20 NOCYCLE NOORDER"
	if optsCache != wantCache {
		t.Fatalf("parseOracleIdentityOptions cache:\ngot : %s\nwant: %s", optsCache, wantCache)
	}

	cases := []struct {
		gen      string
		defOnNul bool
		want     string
	}{
		{"ALWAYS", false, `ALTER TABLE "APP"."ORDERS" MODIFY ("ID" GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE));`},
		{"BY DEFAULT", false, `ALTER TABLE "APP"."ORDERS" MODIFY ("ID" GENERATED BY DEFAULT AS IDENTITY (START WITH LIMIT VALUE));`},
		{"BY DEFAULT", true, `ALTER TABLE "APP"."ORDERS" MODIFY ("ID" GENERATED BY DEFAULT ON NULL AS IDENTITY (START WITH LIMIT VALUE));`},
	}
	for _, tc := range cases {
		got, err := buildOracleIdentityPostDataAlter("APP", "ORDERS", oracleExportColMeta{
			Name:          "ID",
			Identity:      true,
			IdentityGen:   tc.gen,
			DefaultOnNull: tc.defOnNul,
		})
		if err != nil {
			t.Fatalf("buildOracleIdentityPostDataAlter(%s/%v): %v", tc.gen, tc.defOnNul, err)
		}
		if got != tc.want {
			t.Fatalf("buildOracleIdentityPostDataAlter(%s/%v):\ngot : %s\nwant: %s", tc.gen, tc.defOnNul, got, tc.want)
		}
	}
}

func TestBuildOracleCreateTableSQLAndConstraints(t *testing.T) {
	cols := []oracleExportColMeta{
		{
			Name:          "ID",
			FormattedType: "NUMBER(18)",
			Nullable:      false,
			Identity:      true,
			IdentityGen:   "ALWAYS",
			IdentityOpts:  "START WITH: 1, INCREMENT BY: 1, CACHE_SIZE: 20, CYCLE_FLAG: N, ORDER_FLAG: N",
		},
		{
			Name:          "PARENT_ID",
			FormattedType: "NUMBER(18)",
			Nullable:      true,
		},
		{
			Name:          "STATUS",
			FormattedType: "VARCHAR2(20 BYTE)",
			Nullable:      false,
			DefaultExpr:   "'open'",
			DefaultOnNull: true,
		},
		{
			Name:          "PRICE",
			FormattedType: "NUMBER(12,2)",
			Nullable:      false,
			DefaultExpr:   "0",
		},
		{
			Name:          "TOTAL_LABEL",
			FormattedType: "VARCHAR2(64 BYTE)",
			Nullable:      true,
			Virtual:       true,
			DefaultExpr:   `"STATUS" || ':' || TO_CHAR("PRICE")`,
		},
	}
	cons := []oracleExportConstraint{
		{Name: "SYS_C00111", Type: "P", Generated: "GENERATED NAME", Columns: []string{"ID"}},
		{Name: "SYS_C00112", Type: "C", Generated: "GENERATED NAME", SearchCondition: `"PRICE" IS NOT NULL`},
		{Name: "CHK_PRICE", Type: "C", Generated: "USER NAME", SearchCondition: `"PRICE" >= 0`},
		{
			Name:            "FK_PARENT",
			Type:            "R",
			Generated:       "USER NAME",
			Columns:         []string{"PARENT_ID"},
			ROwner:          "APP",
			RefTableName:    "PARENTS",
			RefColumns:      []string{"ID"},
			DeleteRule:      "CASCADE",
			Deferrable:      "DEFERRABLE",
			Deferred:        "DEFERRED",
			Status:          "ENABLED",
		},
	}
	notNullCols := map[string]bool{"ID": true, "STATUS": true, "PRICE": true}

	ddl, err := buildOracleCreateTableSQL("APP", "ITEMS", cols, cons, notNullCols)
	if err != nil {
		t.Fatalf("buildOracleCreateTableSQL: %v", err)
	}

	// Phase 2 must emit GENERATED BY DEFAULT (even for source ALWAYS) so Phase 3 INSERTs succeed.
	if !strings.Contains(ddl, `"ID" NUMBER(18) GENERATED BY DEFAULT AS IDENTITY (START WITH 1 INCREMENT BY 1 CACHE 20 NOCYCLE NOORDER)`) {
		t.Fatalf("expected BY DEFAULT identity in Phase 2 DDL:\n%s", ddl)
	}
	if strings.Contains(ddl, "SYS_C00111") || strings.Contains(ddl, "SYS_C00112") {
		t.Fatalf("system-generated SYS_C* names and duplicate NOT NULL check must not appear:\n%s", ddl)
	}
	for _, want := range []string{
		`"STATUS" VARCHAR2(20 BYTE) DEFAULT ON NULL 'open'`,
		`"PRICE" NUMBER(12,2) DEFAULT 0 NOT NULL`,
		`"TOTAL_LABEL" VARCHAR2(64 BYTE) GENERATED ALWAYS AS ("STATUS" || ':' || TO_CHAR("PRICE")) VIRTUAL`,
		`PRIMARY KEY ("ID")`,
		`CONSTRAINT "CHK_PRICE" CHECK ("PRICE" >= 0)`,
		`CONSTRAINT "FK_PARENT" FOREIGN KEY ("PARENT_ID") REFERENCES "APP"."PARENTS" ("ID") ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED`,
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("DDL missing %q:\n%s", want, ddl)
		}
	}
}

func TestBuildOracleCreateIndexAndTriggerDDL(t *testing.T) {
	idxSQL, err := buildOracleCreateIndexSQL("APP", "ORDERS", oracleExportIndex{
		Owner:      "APP",
		Name:       "IDX_ORDERS_LOWER_DESC",
		IndexType:  "FUNCTION-BASED NORMAL",
		Uniqueness: "UNIQUE",
		Columns: []oracleExportIndexCol{
			{Position: 1, ColumnName: "SYS_NC00005$", Expression: `LOWER("EMAIL")`, Descend: "ASC"},
			{Position: 2, ColumnName: "CREATED_AT", Descend: "DESC"},
		},
	})
	if err != nil {
		t.Fatalf("buildOracleCreateIndexSQL: %v", err)
	}
	wantIdx := `CREATE UNIQUE INDEX "APP"."IDX_ORDERS_LOWER_DESC" ON "APP"."ORDERS" (LOWER("EMAIL"), "CREATED_AT" DESC);`
	if idxSQL != wantIdx {
		t.Fatalf("index DDL:\ngot : %s\nwant: %s", idxSQL, wantIdx)
	}

	trigDDL, err := buildOracleTriggerDDL(
		"APP",
		"TR_AUDIT",
		"\"APP\".\"TR_AUDIT\" AFTER INSERT ON \"APP\".\"ORDERS\" FOR EACH ROW",
		"NEW.ID > 0",
		"BEGIN\n  INSERT INTO \"APP\".\"AUDIT_LOG\" VALUES (:NEW.ID);\nEND;",
		"PL/SQL",
	)
	if err != nil {
		t.Fatalf("buildOracleTriggerDDL: %v", err)
	}
	if !strings.HasPrefix(trigDDL, `CREATE OR REPLACE TRIGGER "APP"."TR_AUDIT" AFTER INSERT ON "APP"."ORDERS" FOR EACH ROW`) {
		t.Fatalf("unexpected trigger header:\n%s", trigDDL)
	}
	if !strings.Contains(trigDDL, "\nWHEN (NEW.ID > 0)\n") {
		t.Fatalf("missing WHEN clause:\n%s", trigDDL)
	}
	if !strings.HasSuffix(trigDDL, "END;") || strings.HasSuffix(trigDDL, "/") {
		t.Fatalf("trigger must preserve trailing ';' and omit '/':\n%s", trigDDL)
	}

	// Unqualified description created without schema prefix must still emit schema-qualified trigger name.
	trigUnqual, err := buildOracleTriggerDDL("APP", "TR_SIMPLE", "tr_simple BEFORE UPDATE ON orders FOR EACH ROW", "", "BEGIN NULL; END;", "PL/SQL")
	if err != nil {
		t.Fatalf("buildOracleTriggerDDL unqualified: %v", err)
	}
	if !strings.HasPrefix(trigUnqual, `CREATE OR REPLACE TRIGGER "APP"."TR_SIMPLE" BEFORE UPDATE ON orders FOR EACH ROW`) {
		t.Fatalf("unexpected unqualified trigger rewrite:\n%s", trigUnqual)
	}
}

func TestExportOracleProjectionExprAndLOBDecode(t *testing.T) {
	// TSTZ must NEVER combine TZH:TZM and TZR in the same format model (avoids ORA-01810 on TO_TIMESTAMP_TZ).
	tstzCol := oracleExportColMeta{Name: "TSZ", BaseType: "TIMESTAMP(6) WITH TIME ZONE"}
	classifyOracleExportColumn(&tstzCol)
	exprs, isLOB, _ := exportOracleProjectionExpr(tstzCol, `"TSZ"`)
	if isLOB || len(exprs) != 1 {
		t.Fatalf("TSTZ projection unexpected: isLOB=%v exprs=%v", isLOB, exprs)
	}
	if strings.Contains(exprs[0], "TZH:TZM TZR") {
		t.Fatalf("TSTZ export projection must never emit colliding 'TZH:TZM TZR': %s", exprs[0])
	}
	if !strings.Contains(exprs[0], "TZH:TZM") || !strings.Contains(exprs[0], "TZR") {
		t.Fatalf("TSTZ export projection must branch between TZH:TZM and TZR: %s", exprs[0])
	}

	// Paired LOB projection emits 2 SQL expressions with GETLENGTH guard.
	blobCol := oracleExportColMeta{Name: "BIN", BaseType: "BLOB"}
	classifyOracleExportColumn(&blobCol)
	bExprs, bLOB, bCap := exportOracleProjectionExpr(blobCol, `"BIN"`)
	if !bLOB || len(bExprs) != 2 || bCap != maxOracleExportBlobBytes {
		t.Fatalf("BLOB projection unexpected: isLOB=%v cap=%d exprs=%v", bLOB, bCap, bExprs)
	}
	if !strings.Contains(bExprs[0], "SYS.DBMS_LOB.GETLENGTH") || !strings.Contains(bExprs[1], "SYS.DBMS_LOB.GETLENGTH") {
		t.Fatalf("BLOB paired projection missing DBMS_LOB.GETLENGTH: %v", bExprs)
	}

	clobItem := oracleExportScanPlan{
		colMeta:  dto.ColumnMeta{Name: "DOC", DatabaseType: "CLOB", Kind: dto.KindString},
		isLOB:    true,
		isBinary: false,
		maxLen:   100,
	}
	blobItem := oracleExportScanPlan{
		colMeta:  dto.ColumnMeta{Name: "BIN", DatabaseType: "BLOB", Kind: dto.KindBinary},
		isLOB:    true,
		isBinary: true,
		maxLen:   100,
	}

	// -1 -> SQL NULL
	cNull, err := decodeOracleExportLOBCell(clobItem, int64(-1), nil, nil)
	if err != nil || cNull.Kind != dto.KindNull {
		t.Fatalf("CLOB NULL: got %+v err=%v", cNull, err)
	}
	// 0 -> EMPTY_CLOB() (non-null empty string) vs EMPTY_BLOB() (non-null empty binary)
	cEmpty, err := decodeOracleExportLOBCell(clobItem, "0", nil, nil)
	if err != nil || cEmpty.Kind != dto.KindString || cEmpty.Text != "" || cEmpty.ByteLength != 0 {
		t.Fatalf("EMPTY_CLOB(): got %+v err=%v", cEmpty, err)
	}
	bEmpty, err := decodeOracleExportLOBCell(blobItem, int64(0), nil, nil)
	if err != nil || bEmpty.Kind != dto.KindBinary || bEmpty.Text != "0x" || bEmpty.ByteLength != 0 {
		t.Fatalf("EMPTY_BLOB(): got %+v err=%v", bEmpty, err)
	}
	// > cap -> ErrStatementTooLarge before reading payload
	_, err = decodeOracleExportLOBCell(blobItem, int64(101), nil, nil)
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrStatementTooLarge {
		t.Fatalf("oversized BLOB expected ErrStatementTooLarge, got %v", err)
	}
	// Positive length with nil payload must fail closed (never silently turn into NULL).
	_, err = decodeOracleExportLOBCell(clobItem, int64(10), nil, nil)
	if !errors.As(err, &ae) || ae.Code != dto.ErrInternal {
		t.Fatalf("non-empty LOB with nil payload must fail closed, got %v", err)
	}
	// Large binary payload (>64B preview) registers full bytes via blob registrar without truncation loss.
	rawPayload := make([]byte, 80)
	for i := range rawPayload {
		rawPayload[i] = byte(i + 1)
	}
	var captured []byte
	reg := func(_, _ string, data []byte) string {
		captured = append([]byte(nil), data...)
		return "blob-1"
	}
	bFull, err := decodeOracleExportLOBCell(blobItem, int64(len(rawPayload)), rawPayload, reg)
	if err != nil || bFull.Kind != dto.KindBinary || !bFull.Truncated || bFull.StreamRef != "blob-1" || len(captured) != len(rawPayload) {
		t.Fatalf("full BLOB capture failed: cell=%+v captured=%d err=%v", bFull, len(captured), err)
	}
}

func TestOracleImportExecutorClassificationAndGuards(t *testing.T) {
	// Classification matrix
	cases := []struct {
		sql  string
		want oracleImportStmtKind
	}{
		{"COMMIT", importKindCommit},
		{"COMMIT WORK", importKindCommit},
		{"ROLLBACK", importKindRollback},
		{"ROLLBACK TO SAVEPOINT sp1", importKindTxControl},
		{"SAVEPOINT sp1", importKindTxControl},
		{"SET TRANSACTION READ WRITE", importKindTxControl},
		{"SET CONSTRAINTS ALL DEFERRED", importKindTxControl},
		{"-- comment\nSET ROLE ALL", importKindSessionExec},
		{"CREATE TABLE t (id NUMBER)", importKindDDL},
		{"ALTER TABLE t MODIFY (id GENERATED ALWAYS AS IDENTITY (START WITH LIMIT VALUE))", importKindDDL},
		{"CREATE OR REPLACE TRIGGER tr AFTER INSERT ON t FOR EACH ROW BEGIN NULL; END;", importKindDDL},
		{"COMMENT ON TABLE t IS 'note'", importKindDDL},
		{"LOCK TABLE t IN EXCLUSIVE MODE", importKindDMLOrPLSQL},
		{"INSERT INTO t VALUES (1)", importKindDMLOrPLSQL},
		{"BEGIN INSERT INTO t VALUES (1); END;", importKindDMLOrPLSQL},
		{"DECLARE v NUMBER := 1; BEGIN NULL; END;", importKindDMLOrPLSQL},
		{"SELECT 1 FROM SYS.DUAL", importKindReadQuery},
		{"SELECT * FROM t FOR UPDATE", importKindDMLOrPLSQL},
	}
	for _, tc := range cases {
		if got := classifyOracleImportStmt(tc.sql); got != tc.want {
			t.Fatalf("classifyOracleImportStmt(%q) = %d, want %d", tc.sql, got, tc.want)
		}
	}

	// Read-only connection MUST fail closed with ErrReadOnlyDenied before touching session/wire.
	roConn := &Conn{
		readOnly: true,
		active:   make(chan struct{}, 1),
	}
	_, err := roConn.ExecImportStmt(context.Background(), driver.BoundStatement{SQL: "INSERT INTO t VALUES (1)"})
	requireCode(t, err, dto.ErrReadOnlyDenied)

	// Bound args MUST fail closed with ErrUnsupported before touching session/wire.
	rwConn := &Conn{
		readOnly: false,
		active:   make(chan struct{}, 1),
	}
	_, err = rwConn.ExecImportStmt(context.Background(), driver.BoundStatement{SQL: "INSERT INTO t VALUES (:1)", Args: []any{1}})
	requireCode(t, err, dto.ErrUnsupported)

	// Empty SQL MUST fail closed with ErrInvalidArgument.
	_, err = rwConn.ExecImportStmt(context.Background(), driver.BoundStatement{SQL: "   "})
	requireCode(t, err, dto.ErrInvalidArgument)

	// SQL Editor Conn.Exec MUST remain 100% fail-closed!
	_, err = rwConn.Exec(context.Background(), driver.BoundStatement{SQL: "INSERT INTO t VALUES (1)"})
	requireCode(t, err, dto.ErrReadOnlyDenied)
}

func TestInspectTableForExportORA01466MultiRetryRecoveryAndExhaustion(t *testing.T) {
	// Direct classify check for ORA-01466 and split duplicate-object vs duplicate-definition errors.
	clsErr := classify(network.NewOracleError(1466), false)
	if clsErr.Code != dto.ErrConcurrencyConflict || clsErr.Detail != "ORA-01466" || !strings.Contains(clsErr.Message, "ORA-01466") {
		t.Fatalf("classify(ORA-01466) = %+v, want ErrConcurrencyConflict with ORA-01466", clsErr)
	}
	var oraCause *network.OracleError
	if !errors.As(clsErr, &oraCause) || oraCause.ErrCode != 1466 {
		t.Fatalf("classify(ORA-01466) lost OracleError(1466) cause: %v", clsErr)
	}
	for _, code := range []int{955, 2264} {
		ae := classify(network.NewOracleError(code), false)
		if ae.Code != dto.ErrInvalidArgument || !strings.Contains(ae.Message, "名称已存在") {
			t.Fatalf("classify(ORA-%05d) = %+v, want duplicate-name ErrInvalidArgument", code, ae)
		}
	}
	for _, code := range []int{2260, 2261} {
		ae := classify(network.NewOracleError(code), false)
		if ae.Code != dto.ErrInvalidArgument || !strings.Contains(ae.Message, "相同主键或唯一键定义") {
			t.Fatalf("classify(ORA-%05d) = %+v, want duplicate-key-definition ErrInvalidArgument", code, ae)
		}
	}
	for _, code := range []int{1408, 2275} {
		ae := classify(network.NewOracleError(code), false)
		if ae.Code != dto.ErrInvalidArgument || !strings.Contains(ae.Message, "目标列组合上的索引或引用约束定义已存在") {
			t.Fatalf("classify(ORA-%05d) = %+v, want duplicate-column-definition ErrInvalidArgument", code, ae)
		}
	}

	newExportScript := func(failLimit int, probeAttempts *int) *catalogScript {
		return &catalogScript{
			queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
				u := strings.ToUpper(query)
				switch {
				case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_OBJECT_TABLES"):
					return &catalogTestRows{
						cols: []string{"TEMPORARY", "IOT_TYPE", "PARTITIONED", "NESTED", "SECONDARY", "DROPPED", "IS_MV", "IS_EXT", "IS_OBJ"},
						rows: [][]sqldriver.Value{{"N", nil, "NO", "NO", "N", "NO", "N", "N", "N"}},
					}, nil
				case strings.Contains(u, `SELECT 1 FROM "HESPER_OWNER"."EXP_RETRY_TBL" WHERE 1 = 0`):
					*probeAttempts++
					if *probeAttempts <= failLimit {
						return nil, network.NewOracleError(1466)
					}
					return &catalogTestRows{cols: []string{"1"}}, nil
				case strings.Contains(u, "SELECT COUNT(*) FROM SYS.ALL_TAB_COLS"):
					return &catalogTestRows{
						cols: []string{"CNT"},
						rows: [][]sqldriver.Value{{int64(0)}},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_TAB_COLS") && strings.Contains(u, "ALL_TAB_IDENTITY_COLS"):
					return &catalogTestRows{
						cols: []string{"COLUMN_NAME", "DATA_TYPE", "DATA_TYPE_OWNER", "DATA_LENGTH", "DATA_PRECISION", "DATA_SCALE", "CHAR_LENGTH", "CHAR_USED", "NULLABLE", "DEFAULT_LENGTH", "VIRTUAL_COLUMN", "IDENTITY_COLUMN", "DEFAULT_ON_NULL", "GENERATION_TYPE", "IDENTITY_OPTIONS"},
						rows: [][]sqldriver.Value{
							{"ID", "NUMBER", nil, int64(22), int64(18), int64(0), nil, nil, "N", nil, "NO", "NO", "NO", nil, nil},
						},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
					return &catalogTestRows{
						cols: []string{"CONSTRAINT_NAME", "CONSTRAINT_TYPE", "SEARCH_CONDITION_VC", "R_OWNER", "R_CONSTRAINT_NAME", "DELETE_RULE", "STATUS", "DEFERRABLE", "DEFERRED", "GENERATED", "INDEX_OWNER", "INDEX_NAME", "REF_TABLE_NAME"},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_INDEXES"):
					return &catalogTestRows{
						cols: []string{"OWNER", "INDEX_NAME", "INDEX_TYPE", "UNIQUENESS", "STATUS"},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_TRIGGERS"):
					return &catalogTestRows{
						cols: []string{"OWNER", "TRIGGER_NAME", "DESCRIPTION", "WHEN_CLAUSE", "TRIGGER_BODY", "STATUS", "ACTION_TYPE"},
					}, nil
				default:
					return &catalogTestRows{}, nil
				}
			},
		}
	}

	origDelay := oracleReadOnlyRetryDelay
	t.Cleanup(func() { oracleReadOnlyRetryDelay = origDelay })
	oracleReadOnlyRetryDelay = 0

	t.Run("preview_short_tx_recovers_on_attempt_3", func(t *testing.T) {
		probes := 0
		script := newExportScript(2, &probes)
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		spec, err := c.InspectTableForExport(context.Background(), "FREEPDB1", "HESPER_OWNER", "EXP_RETRY_TBL")
		if err != nil {
			t.Fatalf("InspectTableForExport preview expected recovery on attempt 3, got %v", err)
		}
		if probes != 3 || spec.Table != "EXP_RETRY_TBL" || len(spec.Columns) != 1 {
			t.Fatalf("unexpected export spec recovery: probes=%d spec=%+v", probes, spec)
		}
		script.mu.Lock()
		begins, rollbacks := script.txBeginCount, script.txRollbackCnt
		script.mu.Unlock()
		if begins != 3 || rollbacks != 3 {
			t.Fatalf("expected 3 preview read-only txs began and rolled back, got begins=%d rollbacks=%d", begins, rollbacks)
		}
	})

	t.Run("active_snapshot_reopens_and_recovers_on_attempt_3", func(t *testing.T) {
		probes := 0
		script := newExportScript(2, &probes)
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		cleanup, err := c.BeginExportSnapshot(context.Background())
		if err != nil {
			t.Fatalf("BeginExportSnapshot: %v", err)
		}
		spec, err := c.InspectTableForExport(context.Background(), "FREEPDB1", "HESPER_OWNER", "EXP_RETRY_TBL")
		if err != nil {
			cleanup()
			t.Fatalf("InspectTableForExport snapshot expected recovery on attempt 3, got %v", err)
		}
		cleanup()
		if probes != 3 || spec.Table != "EXP_RETRY_TBL" || len(spec.Columns) != 1 {
			t.Fatalf("unexpected snapshot export recovery: probes=%d spec=%+v", probes, spec)
		}
		script.mu.Lock()
		begins, rollbacks := script.txBeginCount, script.txRollbackCnt
		script.mu.Unlock()
		if begins != 3 || rollbacks != 3 {
			t.Fatalf("expected 3 snapshot txs began and rolled back, got begins=%d rollbacks=%d", begins, rollbacks)
		}
	})

	t.Run("exhausts_after_max_retries_with_concurrency_conflict", func(t *testing.T) {
		probes := 0
		script := newExportScript(100, &probes)
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		_, err := c.InspectTableForExport(context.Background(), "FREEPDB1", "HESPER_OWNER", "EXP_RETRY_TBL")
		ae := requireCode(t, err, dto.ErrConcurrencyConflict)
		if ae.Detail != "ORA-01466" {
			t.Fatalf("expected ORA-01466 detail, got %+v", ae)
		}
		wantAttempts := oracleReadOnlyMaxRetries + 1
		if probes != wantAttempts {
			t.Fatalf("probes = %d, want %d", probes, wantAttempts)
		}
	})
}
