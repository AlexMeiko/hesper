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

	// Switching BEQUEATH between DEFINER and CURRENT_USER MUST change fingerprint even when query text is identical!
	specBequeathDefiner := *spec
	specBequeathDefiner.DependentViews = []dto.DesignerDependentView{
		{Name: "V_ITEMS", Definition: "SELECT ID FROM ITEMS", Bequeath: "DEFINER"},
	}
	specBequeathCurrentUser := *spec
	specBequeathCurrentUser.DependentViews = []dto.DesignerDependentView{
		{Name: "V_ITEMS", Definition: "SELECT ID FROM ITEMS", Bequeath: "CURRENT_USER"},
	}
	if computeOracleDesignFingerprint(&specBequeathDefiner, 77801, 77801) == computeOracleDesignFingerprint(&specBequeathCurrentUser, 77801, 77801) {
		t.Fatalf("expected fingerprint to change when dependent view BEQUEATH switches DEFINER <-> CURRENT_USER")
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

func TestFormatOracleDeferrable(t *testing.T) {
	tests := []struct {
		deferrable string
		deferred   string
		want       string
	}{
		{"NOT DEFERRABLE", "IMMEDIATE", ""},
		{"", "", ""},
		{"DEFERRABLE", "IMMEDIATE", "DEFERRABLE INITIALLY IMMEDIATE"},
		{"DEFERRABLE", "DEFERRED", "DEFERRABLE INITIALLY DEFERRED"},
		{"deferrable", "deferred", "DEFERRABLE INITIALLY DEFERRED"},
	}
	for _, tc := range tests {
		if got := formatOracleDeferrable(tc.deferrable, tc.deferred); got != tc.want {
			t.Errorf("formatOracleDeferrable(%q, %q) = %q, want %q", tc.deferrable, tc.deferred, got, tc.want)
		}
	}
}

func TestFormatOracleFKModifier(t *testing.T) {
	tests := []struct {
		status    string
		validated string
		want      string
	}{
		{"ENABLED", "VALIDATED", ""},
		{"ENABLED", "NOT VALIDATED", "ENABLE NOVALIDATE"},
		{"DISABLED", "NOT VALIDATED", "DISABLE NOVALIDATE"},
		{"DISABLED", "VALIDATED", "DISABLE VALIDATE"},
		{"DISABLED", "", "DISABLE"},
		{"", "", ""},
	}
	for _, tc := range tests {
		if got := formatOracleFKModifier(tc.status, tc.validated); got != tc.want {
			t.Errorf("formatOracleFKModifier(%q, %q) = %q, want %q", tc.status, tc.validated, got, tc.want)
		}
	}
}

func TestFormatOracleDependentViewTextAndUnavailableMarker(t *testing.T) {
	// 1. Short view stays verbatim.
	shortSQL := "SELECT ID FROM ITEMS"
	if got := formatOracleDependentViewText(shortSQL, 128); got != shortSQL {
		t.Fatalf("expected short view verbatim, got %q", got)
	}

	// 2. Oversized views of IDENTICAL length with 1-byte tail difference MUST produce distinct digests!
	prefix := "SELECT " + strings.Repeat("A", 100) + " FROM ITEMS WHERE NOTE = '"
	v1 := prefix + "X'"
	v2 := prefix + "Y'"
	if len(v1) != len(v2) {
		t.Fatalf("precondition failed: len(v1)=%d len(v2)=%d", len(v1), len(v2))
	}
	d1 := formatOracleDependentViewText(v1, 64)
	d2 := formatOracleDependentViewText(v2, 64)
	if !strings.Contains(d1, "-- truncated; sha256=") || !strings.Contains(d2, "-- truncated; sha256=") {
		t.Fatalf("expected truncated sha256 marker, got %q / %q", d1, d2)
	}
	if d1 == d2 {
		t.Fatalf("expected distinct truncated definitions for same-length oversized views differing in tail")
	}

	// 3. Unreadable / >4MiB view carries revision metadata (or explicit :unverifiable when ALL_OBJECTS unreadable).
	rev1 := oracleViewRevision{
		objectID:    sql.NullInt64{Int64: 9001, Valid: true},
		lastDDLTime: "2026-12-05T10:00:00",
		specTS:      "2026-12-05:10:00:00",
		status:      "VALID",
		readable:    true,
	}
	rev2 := rev1
	rev2.lastDDLTime = "2026-12-05T10:05:00"
	m1 := formatOracleUnavailableViewMarker("VIEW", "APP", "V_HUGE", sql.NullInt64{Int64: 5000000, Valid: true}, rev1)
	m2 := formatOracleUnavailableViewMarker("VIEW", "APP", "V_HUGE", sql.NullInt64{Int64: 5000000, Valid: true}, rev2)
	if m1 == m2 || !strings.Contains(m1, ":obj=9001") || !strings.Contains(m1, ":ddl=2026-12-05T10:00:00") {
		t.Fatalf("expected revision-sensitive marker, got %q vs %q", m1, m2)
	}
	mUnver := formatOracleUnavailableViewMarker("VIEW", "APP", "V_DENIED", sql.NullInt64{}, oracleViewRevision{})
	if !strings.Contains(mUnver, ":unverifiable") {
		t.Fatalf("expected explicit :unverifiable marker when revision is unreadable, got %q", mUnver)
	}
}

func TestMapOracleIndexConstraintNames(t *testing.T) {
	cons := []oracleExportConstraint{
		// UNIQUE listed before PK on same shared index -> PK must still win.
		{Name: "UQ_SHARED", Type: "U", IndexOwner: "APP", IndexName: "IDX_PK_ITEMS"},
		{Name: "PK_ITEMS", Type: "P", IndexOwner: "APP", IndexName: "IDX_PK_ITEMS"},
		{Name: "UQ_ITEMS_CODE", Type: "U", IndexOwner: "", IndexName: "IDX_ITEMS_CODE"},
		// FK / CHECK constraints must be ignored.
		{Name: "FK_ITEMS_PARENT", Type: "R", IndexOwner: "APP", IndexName: "IDX_FK_IGNORED"},
		{Name: "CHK_ITEMS_POS", Type: "C"},
	}
	got := mapOracleIndexConstraintNames("APP", cons)
	if got[oracleIdxOwnerName{owner: "APP", name: "IDX_PK_ITEMS"}] != "PK_ITEMS" {
		t.Fatalf("expected IDX_PK_ITEMS -> PK_ITEMS, got %+v", got)
	}
	if got[oracleIdxOwnerName{owner: "APP", name: "IDX_ITEMS_CODE"}] != "UQ_ITEMS_CODE" {
		t.Fatalf("expected IDX_ITEMS_CODE -> UQ_ITEMS_CODE, got %+v", got)
	}
	if _, exists := got[oracleIdxOwnerName{owner: "APP", name: "IDX_FK_IGNORED"}]; exists {
		t.Fatalf("expected FK constraint not mapped into index constraint map, got %+v", got)
	}
	if _, exists := got[oracleIdxOwnerName{owner: "APP", name: "IDX_STANDALONE"}]; exists {
		t.Fatalf("expected standalone index absent from map")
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
