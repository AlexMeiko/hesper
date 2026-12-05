package oracle

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestValidateOracleDesignerDDL(t *testing.T) {
	allowed := []struct {
		in   string
		want string
	}{
		{
			in:   `CREATE TABLE "APP"."ITEMS" ("ID" NUMBER PRIMARY KEY);`,
			want: `CREATE TABLE "APP"."ITEMS" ("ID" NUMBER PRIMARY KEY)`,
		},
		{
			in:   `ALTER TABLE "APP"."ITEMS" ADD ("NOTE" VARCHAR2(100))`,
			want: `ALTER TABLE "APP"."ITEMS" ADD ("NOTE" VARCHAR2(100))`,
		},
		{
			in:   `COMMENT ON COLUMN "APP"."ITEMS"."NOTE" IS 'item note';`,
			want: `COMMENT ON COLUMN "APP"."ITEMS"."NOTE" IS 'item note'`,
		},
		{
			in:   `CREATE INDEX "APP"."IDX_ITEMS_NOTE" ON "APP"."ITEMS" ("NOTE");`,
			want: `CREATE INDEX "APP"."IDX_ITEMS_NOTE" ON "APP"."ITEMS" ("NOTE")`,
		},
		{
			in:   `DROP INDEX "APP"."IDX_ITEMS_NOTE";`,
			want: `DROP INDEX "APP"."IDX_ITEMS_NOTE"`,
		},
		{
			in:   `RENAME "OLD_ITEMS" TO "NEW_ITEMS";`,
			want: `RENAME "OLD_ITEMS" TO "NEW_ITEMS"`,
		},
	}
	for _, tc := range allowed {
		got, err := validateOracleDesignerDDL(tc.in)
		if err != nil {
			t.Fatalf("validateOracleDesignerDDL(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("validateOracleDesignerDDL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	rejected := []struct {
		sql  string
		code dto.ErrorCode
	}{
		{"", dto.ErrInvalidArgument},
		{"   ;  ", dto.ErrInvalidArgument},
		{`ALTER TABLE "A" ADD ("X" NUMBER); ALTER TABLE "A" ADD ("Y" NUMBER);`, dto.ErrInvalidArgument},
		{`INSERT INTO "APP"."ITEMS" ("ID") VALUES (1)`, dto.ErrUnsupported},
		{`DELETE FROM "APP"."ITEMS"`, dto.ErrUnsupported},
		{`SELECT * FROM "APP"."ITEMS"`, dto.ErrUnsupported},
		{`GRANT SELECT ON "APP"."ITEMS" TO PUBLIC`, dto.ErrUnsupported},
		{`TRUNCATE TABLE "APP"."ITEMS"`, dto.ErrUnsupported},
		{`BEGIN NULL; END;`, dto.ErrUnsupported},
	}
	for _, tc := range rejected {
		if _, err := validateOracleDesignerDDL(tc.sql); err == nil {
			t.Fatalf("expected validateOracleDesignerDDL(%q) to fail with %s", tc.sql, tc.code)
		} else {
			requireCode(t, err, tc.code)
		}
	}
}

func TestExecOracleDesignerDDL_SafetyWireTrackingAndConnExecFailClosed(t *testing.T) {
	ctx := t.Context()

	t.Run("ReadOnly connection fails closed pre-wire and SQL Editor Conn.Exec stays fail-closed", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, true)

		err := c.ExecOracleDesignerDDL(ctx, `ALTER TABLE "HESPER_OWNER"."ORDERS" ADD ("TAG" VARCHAR2(32));`)
		requireCode(t, err, dto.ErrReadOnlyDenied)
		if len(fix.executedSQL) != 0 {
			t.Fatalf("ReadOnly connection must not touch wire, executed=%v", fix.executedSQL)
		}
		if c.WriteSent() {
			t.Fatalf("expected WriteSent=false on read-only rejection")
		}

		// Even on an RW connection, SQL Editor Conn.Exec MUST remain 100% fail-closed!
		fixRW := defaultScriptedOrdersFixture()
		cRW := newScriptedOracleConn(t, fixRW, false)
		_, execErr := cRW.Exec(ctx, driver.BoundStatement{SQL: `ALTER TABLE "HESPER_OWNER"."ORDERS" ADD ("TAG" VARCHAR2(32))`})
		requireCode(t, execErr, dto.ErrReadOnlyDenied)
	})

	t.Run("RW connection executes single DDL without trailing semicolon, resets wire tracker before send, and preserves WriteSent on error", func(t *testing.T) {
		var executed []string
		var execErr error
		var writeWire func()

		designerDDLTestOnce.Do(func() {
			sql.Register(designerDDLTestDriverName, &designerDDLTestDriver{})
		})
		designerDDLTestMu.Lock()
		designerDDLTestHandler = func(q string) error {
			executed = append(executed, q)
			if writeWire != nil {
				writeWire()
			}
			return execErr
		}
		designerDDLTestMu.Unlock()
		t.Cleanup(func() {
			designerDDLTestMu.Lock()
			designerDDLTestHandler = nil
			designerDDLTestMu.Unlock()
		})

		db, err := sql.Open(designerDDLTestDriverName, "")
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		db.SetMaxOpenConns(1)
		sess, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("db.Conn: %v", err)
		}
		clientPipe, serverPipe := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, serverPipe) }()
		tracked := driver.NewTrackedConn(clientPipe)
		c := &Conn{
			active:   make(chan struct{}, 1),
			db:       db,
			session:  sess,
			route:    "FREEPDB1",
			readOnly: false,
			identity: Identity{SessionUser: "APP", Schema: "APP"},
		}
		c.wire.Store(tracked)
		t.Cleanup(func() {
			_ = c.Close()
			_ = serverPipe.Close()
		})

		// Seed dirty wire bytes before call to verify ResetWireTracker runs before send.
		_, _ = tracked.Write([]byte("stale"))
		if !c.WriteSent() {
			t.Fatalf("precondition: expected WriteSent=true")
		}

		// 1. Successful DDL execution (trailing semicolon stripped).
		// Verify ResetWireTracker cleared the seeded stale wire bytes BEFORE sending ddl1!
		writeWire = func() {
			if c.WriteSent() {
				t.Errorf("expected ResetWireTracker to clear stale wire state before sending DDL")
			}
			_, _ = tracked.Write([]byte("ddl1"))
		}
		if err := c.ExecOracleDesignerDDL(ctx, `ALTER TABLE "APP"."ITEMS" ADD ("NOTE" VARCHAR2(64));`); err != nil {
			t.Fatalf("ExecOracleDesignerDDL failed: %v", err)
		}
		if len(executed) != 1 || strings.HasSuffix(executed[0], ";") {
			t.Fatalf("expected 1 DDL without trailing semicolon, got %v", executed)
		}

		// 2. Wire-sent EOF error preserves WriteSent() == true for outcome-unknown detection!
		writeWire = func() { _, _ = tracked.Write([]byte("ddl2")) }
		execErr = io.EOF
		err = c.ExecOracleDesignerDDL(ctx, `ALTER TABLE "APP"."ITEMS" DROP COLUMN "NOTE";`)
		if err == nil {
			t.Fatalf("expected error on EOF")
		}
		if !c.WriteSent() {
			t.Fatalf("expected WriteSent=true preserved after wire-sent EOF error")
		}
	})
}

func TestComputeOracleDesignFingerprint_IncludesObjectIDAndDataObjectID(t *testing.T) {
	spec := &dto.TableDesignSpec{
		Dialect:  dto.EngineOracle,
		Database: "FREEPDB1",
		Schema:   "APP",
		Table:    "ITEMS",
		Engine:   "Heap",
		TableIdentity: &dto.TableIdentity{
			DatabaseOID: 1001,
			SchemaOID:   108,
			RelationOID: 77801,
		},
		Columns: []dto.DesignerColumn{
			{OriginalName: "ID", Name: "ID", DataType: "NUMBER(18)", PrimaryKey: true, PrimaryKeyOrdinal: 1, IdentityKind: "by_default_on_null", AutoIncrement: true},
		},
		Indexes:     []dto.DesignerIndex{},
		ForeignKeys: []dto.DesignerForeignKey{},
		Checks:      []dto.DesignerCheck{},
		Triggers: []dto.DesignerTrigger{
			{Name: "TRG_ITEMS_BI", Timing: "BEFORE", Event: "INSERT", Status: "ENABLED", Definition: "CREATE OR REPLACE TRIGGER ..."},
		},
		DependentViews: []dto.DesignerDependentView{
			{Name: "V_ITEMS", Definition: "SELECT ID FROM ITEMS"},
		},
	}

	fp1 := computeOracleDesignFingerprint(spec, 77801, 77801)
	fp2 := computeOracleDesignFingerprint(spec, 77801, 77801)
	if len(fp1) != 64 || fp1 != fp2 {
		t.Fatalf("expected deterministic 64-char sha256 fingerprint, got %q / %q", fp1, fp2)
	}
	if fpDataChanged := computeOracleDesignFingerprint(spec, 77801, 77802); fpDataChanged == fp1 {
		t.Fatalf("expected fingerprint to change when DATA_OBJECT_ID changes")
	}
	if fpObjChanged := computeOracleDesignFingerprint(spec, 77809, 77809); fpObjChanged == fp1 {
		t.Fatalf("expected fingerprint to change when OBJECT_ID changes")
	}

	specTrigDisabled := *spec
	specTrigDisabled.Triggers = []dto.DesignerTrigger{
		{Name: "TRG_ITEMS_BI", Timing: "BEFORE", Event: "INSERT", Status: "DISABLED", Definition: "CREATE OR REPLACE TRIGGER ..."},
	}
	if fpTrig := computeOracleDesignFingerprint(&specTrigDisabled, 77801, 77801); fpTrig == fp1 {
		t.Fatalf("expected fingerprint to change when trigger status toggles ENABLED -> DISABLED")
	}

	specViewEdited := *spec
	specViewEdited.DependentViews = []dto.DesignerDependentView{
		{Name: "V_ITEMS", Definition: "SELECT ID, 1 AS FLAG FROM ITEMS"},
	}
	if fpView := computeOracleDesignFingerprint(&specViewEdited, 77801, 77801); fpView == fp1 {
		t.Fatalf("expected fingerprint to change when dependent view definition changes")
	}
}

func TestNormalizeOracleTriggerTiming(t *testing.T) {
	cases := map[string]string{
		"BEFORE EACH ROW":  "BEFORE",
		"AFTER STATEMENT":  "AFTER",
		"INSTEAD OF":       "INSTEAD OF",
		"COMPOUND":         "COMPOUND",
	}
	for in, want := range cases {
		if got := normalizeOracleTriggerTiming(in); got != want {
			t.Errorf("normalizeOracleTriggerTiming(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- Minimal scripted database/sql driver for ExecOracleDesignerDDL wire-tracking tests ---

const designerDDLTestDriverName = "hesper_oracle_designer_ddl_test"

var (
	designerDDLTestOnce    sync.Once
	designerDDLTestMu      sync.Mutex
	designerDDLTestHandler func(query string) error
)

type designerDDLTestDriver struct{}

func (d *designerDDLTestDriver) Open(_ string) (sqldriver.Conn, error) {
	return &designerDDLTestConn{}, nil
}

type designerDDLTestConn struct{}

func (c *designerDDLTestConn) Prepare(_ string) (sqldriver.Stmt, error) { return nil, sqldriver.ErrSkip }
func (c *designerDDLTestConn) Close() error                             { return nil }
func (c *designerDDLTestConn) Begin() (sqldriver.Tx, error)             { return nil, sqldriver.ErrSkip }
func (c *designerDDLTestConn) ExecContext(_ context.Context, query string, _ []sqldriver.NamedValue) (sqldriver.Result, error) {
	designerDDLTestMu.Lock()
	h := designerDDLTestHandler
	designerDDLTestMu.Unlock()
	if h != nil {
		if err := h(query); err != nil {
			return nil, err
		}
	}
	return sqldriver.RowsAffected(0), nil
}
