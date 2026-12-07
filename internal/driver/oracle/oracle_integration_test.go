package oracle

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/tunnel"
)

func realConfig(t *testing.T) driver.ResolvedConfig {
	t.Helper()
	if os.Getenv("HESPER_REQUIRE_ORACLE") != "1" && os.Getenv("HESPER_REQUIRE_ORACLE_VIEWS") != "1" && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST, ORACLE_PORT, ORACLE_SERVICE, ORACLE_USER and ORACLE_PASSWORD to run against an Oracle PDB")
	}
	port, err := strconv.Atoi(os.Getenv("ORACLE_PORT"))
	cfg := driver.ResolvedConfig{
		Engine: engine, Host: os.Getenv("ORACLE_HOST"), Port: port, Database: os.Getenv("ORACLE_SERVICE"),
		Username: os.Getenv("ORACLE_USER"), Password: os.Getenv("ORACLE_PASSWORD"), ReadOnly: true, TimeoutSec: 10,
	}
	if err != nil || cfg.Host == "" || cfg.Database == "" || cfg.Username == "" || cfg.Password == "" {
		t.Fatal("a complete Oracle PDB fixture is required")
	}
	return cfg
}

func openReal(t *testing.T, opener *Opener, cfg driver.ResolvedConfig) *Conn {
	t.Helper()
	conn, err := opener.Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Oracle open: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("Oracle close: %v", err)
		}
	})
	return conn.(*Conn)
}

func TestOracleRealIdentity(t *testing.T) {
	cfg := realConfig(t)
	a := openReal(t, NewOpener(), cfg)
	b := openReal(t, NewOpener(), cfg)
	if err := a.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	f, err := a.ServerFact(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id := a.Identity()
	if f.CurrentDB != cfg.Database || f.DetectedType != engine || f.CurrentSchema != id.Schema ||
		f.ServerService != id.Service || f.ServerPDB != id.PDB || f.TransportMode != "TCP" ||
		id.Version != f.ServerVersion || !strings.EqualFold(cfg.Username, id.SessionUser) ||
		id.DatabaseUniqueName == "" || id.PDB == "" || id.Service == "" || id.Instance == "" || id.SID == "" {
		t.Fatal("incomplete or incorrect authenticated Oracle identity")
	}
	other := b.Identity()
	if id.Instance == other.Instance && id.SID == other.SID {
		t.Fatal("two live physical connections have the same Oracle session ID")
	}
	if _, ok := any(a).(driver.QueryExecutor); !ok {
		t.Fatal("Oracle connection must implement driver.QueryExecutor for restricted read-only queries")
	}
	if _, err := a.Exec(t.Context(), driver.BoundStatement{SQL: "DELETE FROM dual"}); err == nil {
		t.Fatal("Oracle Exec must always fail closed")
	} else {
		requireCode(t, err, dto.ErrReadOnlyDenied)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = a.ServerFact(t.Context())
	requireCode(t, err, dto.ErrSessionLost)
	if err := b.Ping(t.Context()); err != nil {
		t.Fatalf("closing first session affected sibling: %v", err)
	}
	t.Logf("authenticated %s %s, route=%s, database=%s, PDB=%s (%s), service=%s, schema=%s",
		id.Product, id.Version, f.CurrentDB, id.DatabaseUniqueName, id.PDB, id.ContainerID, id.Service, id.Schema)
}

func TestOracleRealLoginErrors(t *testing.T) {
	cfg := realConfig(t)
	missingUser := cfg
	// Use a nonexistent account to avoid locking the fixture's real reader.
	missingUser.Username = "HESPER_ABSENT_DIAGNOSTIC_USER"
	missingUser.Password = "invalid-credential"
	_, err := NewOpener().Open(t.Context(), missingUser)
	requireCode(t, err, dto.ErrAuthFailed)
	cfg.Database = "HESPER_MISSING_SERVICE"
	_, err = NewOpener().Open(t.Context(), cfg)
	ae := requireCode(t, err, dto.ErrConnectionFailed)
	if ae.Detail != "ORA-12514" {
		t.Fatalf("want unknown service, got %v", ae)
	}
}

func TestOracleRealViewDefinition(t *testing.T) {
	if os.Getenv("HESPER_REQUIRE_ORACLE_VIEWS") != "1" {
		t.Skip("set HESPER_REQUIRE_ORACLE_VIEWS=1 and supply a view fixture")
	}
	owner, view := os.Getenv("HESPER_ORACLE_TEST_OWNER"), os.Getenv("HESPER_ORACLE_TEST_VIEW")
	kind := os.Getenv("HESPER_ORACLE_EXPECT_KIND")
	if owner == "" || view == "" || (kind != "ddl" && kind != "query_text" && kind != "unsupported") {
		t.Fatal("supply a view owner, name and expected definition kind")
	}
	cfg := realConfig(t)
	c := openReal(t, NewOpener(), cfg)
	ctx := t.Context()
	dbs, err := c.ListDatabases(ctx)
	if err != nil || len(dbs) != 1 || dbs[0].Name != cfg.Database {
		t.Fatalf("configured service missing: %v", err)
	}
	owners, err := c.ListSchemas(ctx, cfg.Database)
	if err != nil || !slices.Contains(owners, owner) || !slices.Contains(owners, c.Identity().Schema) {
		t.Fatalf("expected visible owner and current schema: %v", err)
	}
	views, err := c.ListViews(ctx, cfg.Database, owner)
	if err != nil {
		t.Fatal(err)
	}
	found := slices.ContainsFunc(views, func(v dto.ObjectSummary) bool {
		return v.Database == cfg.Database && v.Schema == owner && v.Name == view && v.Kind == "view"
	})
	if !found {
		t.Fatalf("missing %s.%s in visible views", owner, view)
	}
	if invisible := os.Getenv("HESPER_ORACLE_INVISIBLE_VIEW"); invisible != "" {
		if slices.ContainsFunc(views, func(v dto.ObjectSummary) bool { return v.Name == invisible }) {
			t.Fatal("catalog exposed an ungranted view")
		}
		_, err := c.GetViewDefinition(ctx, cfg.Database, owner, invisible)
		requireCode(t, err, dto.ErrNotFound)
	}
	def, err := c.GetViewDefinition(ctx, cfg.Database, owner, view)
	if kind == "unsupported" {
		requireCode(t, err, dto.ErrUnsupported)
		if def.Text != "" || def.Kind != "" {
			t.Fatal("dictionary returned unverified source to the reader")
		}
		if err := c.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s.%s: unverified query text rejected", owner, view)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if def.Kind != kind || !strings.Contains(strings.ToUpper(def.Text), "SELECT") {
		t.Fatalf("expected %s with SELECT, got %q (%d bytes)", kind, def.Kind, len(def.Text))
	}
	if marker := os.Getenv("HESPER_ORACLE_TEST_MARKER"); marker != "" && !strings.Contains(def.Text, marker) {
		t.Fatal("source marker is missing")
	}
	if minimum := os.Getenv("HESPER_ORACLE_MIN_BYTES"); minimum != "" {
		n, err := strconv.Atoi(minimum)
		if err != nil || len(def.Text) < n {
			t.Fatalf("declaration below expected size: %d bytes", len(def.Text))
		}
	}
	ddl, err := c.GetTableDDL(ctx, cfg.Database, owner, view)
	if kind == "ddl" {
		if err != nil || ddl != def.Text || !strings.Contains(ddl, "CREATE OR REPLACE") ||
			!strings.Contains(ddl, `"`+owner+`"."`+view+`"`) {
			t.Fatalf("complete server declaration did not round-trip: %v", err)
		}
		err = c.use(ctx, func(ctx context.Context) error {
			_, err := c.readViewDDL(ctx, owner, view, 8)
			return err
		})
		if e := requireCode(t, err, dto.ErrUnsupported); e.Detail != "ORA-20001" {
			t.Fatalf("oversize declaration was not rejected by Oracle: %v", err)
		}
	} else {
		if ddl != "" || strings.Contains(strings.ToUpper(def.Text), "CREATE OR REPLACE") {
			t.Fatal("the query body was represented as a complete declaration")
		}
		if e := requireCode(t, err, dto.ErrNotFound); e.Detail != "ORA-31603" {
			t.Fatalf("DDL-only route hid the original dictionary error: %v", err)
		}
	}
	var original string
	var sourceErr error
	if kind == "ddl" {
		sourceErr = c.session.QueryRowContext(ctx, "SELECT SYS.DBMS_METADATA.GET_DDL('VIEW', :1, :2) FROM SYS.DUAL", view, owner).Scan(&original)
	} else {
		sourceErr = c.session.QueryRowContext(ctx, "SELECT text FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2", owner, view).Scan(&original)
	}
	if sourceErr != nil || original != def.Text {
		t.Fatalf("application text differs from original dictionary source: %v", sourceErr)
	}
	if kind == "ddl" && os.Getenv("HESPER_ORACLE_EXPECT_TRUNCATED_BODY") == "1" {
		var (
			textLen      int64
			textVC       sql.NullString
			lang         sql.NullString
			bodyOriginal string
		)
		if err := c.session.QueryRowContext(ctx,
			"SELECT text_length, text_vc, SYS_CONTEXT('USERENV', 'LANGUAGE'), text FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2",
			owner, view).Scan(&textLen, &textVC, &lang, &bodyOriginal); err != nil {
			t.Fatalf("read original dictionary view body: %v", err)
		}
		if textVC.Valid && textVC.String != bodyOriginal && oracleSourceLengthMatches(textVC.String, textLen, lang.String) {
			t.Fatal("truncated dictionary TEXT_VC prefix unexpectedly passed completeness verification")
		}
		text, err := c.readViewBody(ctx, owner, view)
		if textLen > maxViewDDL {
			if e := requireCode(t, err, dto.ErrUnsupported); e.Detail != "ORA-20001" {
				t.Fatalf("oversize view body was not rejected with ORA-20001: %v", err)
			}
			if text != "" {
				t.Fatal("oversize view body returned non-empty text")
			}
		} else {
			if err != nil {
				t.Fatalf("readViewBody LONG fallback failed for view below maxViewDDL: %v", err)
			}
			if text != bodyOriginal {
				t.Fatalf("readViewBody LONG fallback mismatch: got %d bytes, want %d bytes", len(text), len(bodyOriginal))
			}
		}
	}
	_, err = c.GetViewDefinition(ctx, "HESPER_OTHER_SERVICE", owner, view)
	requireCode(t, err, dto.ErrInvalidArgument)
	_, err = c.GetViewDefinition(ctx, cfg.Database, owner, "HESPER_ABSENT_VIEW")
	requireCode(t, err, dto.ErrNotFound)
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("an object-level failure interrupted the catalog session: %v", err)
	}
	if _, ok := any(c).(driver.TableBrowser); !ok {
		t.Fatal("Oracle connection must implement driver.TableBrowser")
	}
	// Views support live read-only browsing while remaining non-writable (CanWrite=false, non_base_table).
	viewBrowse, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{Database: cfg.Database, Schema: owner, Table: view, Page: 1, PageSize: 20}, true)
	if err != nil {
		t.Fatalf("BrowseTableAtomic(view %s) failed: %v", view, err)
	}
	if len(viewBrowse.Columns) == 0 || viewBrowse.Editability.CanWrite || !slices.Contains(viewBrowse.Editability.Reasons, "non_base_table") {
		t.Fatalf("BrowseTableAtomic(view %s) unexpected editability: cols=%d edit=%+v", view, len(viewBrowse.Columns), viewBrowse.Editability)
	}
	t.Logf("%s.%s: %s (%d UTF-8 bytes)", owner, view, def.Kind, len(def.Text))
}

// blockReads pauses the next real network read until Close. This makes the
// same cancellation paths deterministic without sleeping or database writes.
type blockReads struct {
	net.Conn
	armed                 atomic.Bool
	blocked, closed       chan struct{}
	reportOnce, closeOnce sync.Once
}

func (s *blockReads) Read(buf []byte) (int, error) {
	if s.armed.Load() {
		s.reportOnce.Do(func() { close(s.blocked) })
		<-s.closed
		return 0, net.ErrClosed
	}
	return s.Conn.Read(buf)
}

func (s *blockReads) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return s.Conn.Close()
}

func TestOracleRealInterrupt(t *testing.T) {
	cfg := realConfig(t)
	for _, byClose := range []bool{true, false} {
		name := "cancel active ping"
		if byClose {
			name = "close during active ping"
		}
		t.Run(name, func(t *testing.T) {
			var socket *blockReads
			o := Opener{dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				socket = &blockReads{Conn: raw, blocked: make(chan struct{}), closed: make(chan struct{})}
				return socket, nil
			}}
			c := openReal(t, &o, cfg)
			socket.armed.Store(true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := make(chan error, 1)
			go func() { first <- c.Ping(ctx) }()
			select {
			case <-socket.blocked:
			case <-time.After(time.Second * 3):
				t.Fatal("active Oracle ping did not reach its transport read")
			}
			// A queued probe may time out without canceling the active owner.
			queued, finish := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer finish()
			second := make(chan error, 1)
			go func() { second <- c.Ping(queued) }()
			select {
			case err := <-second:
				requireCode(t, err, dto.ErrStatementCanceled)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("queued deadline is missing its cause")
				}
			case <-time.After(time.Second):
				t.Fatal("queued context deadline was ignored")
			}
			select {
			case <-first:
				t.Fatal("queued probe interrupted the active one")
			default:
			}
			if byClose {
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			select {
			case err := <-first:
				requireCode(t, err, dto.ErrSessionLost)
			case <-time.After(3 * time.Second):
				t.Fatal("active Oracle operation did not leave its read")
			}
			requireCode(t, c.Ping(t.Context()), dto.ErrSessionLost)
		})
	}
}

func oracleFixtureEnv(t *testing.T) (owner, owner2 string) {
	t.Helper()
	owner = os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	owner2 = os.Getenv("HESPER_ORACLE_FIXTURE_OWNER2")
	if owner == "" || owner2 == "" {
		if os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
			t.Fatal("HESPER_REQUIRE_ORACLE=1 requires HESPER_ORACLE_FIXTURE_OWNER and HESPER_ORACLE_FIXTURE_OWNER2")
		}
		t.Skip("set HESPER_ORACLE_FIXTURE_OWNER and HESPER_ORACLE_FIXTURE_OWNER2 to run full Oracle catalog/browse/query tests")
	}
	return owner, owner2
}

func ownerConfigOptional(t *testing.T, base driver.ResolvedConfig) (driver.ResolvedConfig, bool) {
	t.Helper()
	u := os.Getenv("ORACLE_OWNER_USER")
	p := os.Getenv("ORACLE_OWNER_PASSWORD")
	if u == "" || p == "" {
		return driver.ResolvedConfig{}, false
	}
	cfg := base
	cfg.Username = u
	cfg.Password = p
	return cfg, true
}

func TestOracleRealCatalogAndStructure(t *testing.T) {
	cfg := realConfig(t)
	owner, owner2 := oracleFixtureEnv(t)
	c := openReal(t, NewOpener(), cfg)
	ctx := t.Context()

	// ListSchemas prioritizes current schema and includes visible business owners.
	schemas, err := c.ListSchemas(ctx, cfg.Database)
	if err != nil {
		t.Fatalf("ListSchemas: %v", err)
	}
	if len(schemas) == 0 || schemas[0] != c.Identity().Schema {
		t.Fatalf("expected current schema %q first in %v", c.Identity().Schema, schemas)
	}
	if !slices.Contains(schemas, owner) || !slices.Contains(schemas, owner2) {
		t.Fatalf("expected visible owners %q and %q in %v", owner, owner2, schemas)
	}

	// ListTables returns ordinary tables (including quoted names) and excludes MV containers & ungranted tables.
	tables, err := c.ListTables(ctx, cfg.Database, owner)
	if err != nil {
		t.Fatalf("ListTables(%s): %v", owner, err)
	}
	names := make([]string, len(tables))
	for i, tbl := range tables {
		names[i] = tbl.Name
	}
	for _, want := range []string{"ORDERS", "Sales.Orders", "Mixed Case", "KEYLESS_LOGS", "TYPE_MATRIX", "WITH_LOB_AND_VIRT", "IOT_DOCS"} {
		if !slices.Contains(names, want) {
			t.Fatalf("missing table %q in %v", want, names)
		}
	}
	for _, tbl := range tables {
		if tbl.Name == "IOT_DOCS" && tbl.Engine != "IOT" {
			t.Fatalf("IOT_DOCS expected Engine=IOT, got %q", tbl.Engine)
		}
		if strings.HasPrefix(tbl.Name, "SYS_IOT_OVER_") {
			t.Fatalf("ListTables must not expose IOT overflow table %q", tbl.Name)
		}
	}
	if slices.Contains(names, "SECRET_UNGRANTED_TBL") {
		t.Fatalf("ListTables must not include ungranted table SECRET_UNGRANTED_TBL: %v", names)
	}

	// Real IOT with overflow segment is browsable through its ordinary table name.
	iotPage, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "IOT_DOCS", Page: 1, PageSize: 10,
	}, true)
	if err != nil || !iotPage.StableOrderUsed || len(iotPage.Rows) != 1 || iotPage.Rows[0][2].Text != "iot-overflow-summary" {
		t.Fatalf("BrowseTableAtomic(IOT_DOCS) failed: resp=%+v err=%v", iotPage, err)
	}

	// Ungranted table lookup returns ErrNotFound.
	if _, err := c.GetTableDetail(ctx, cfg.Database, owner, "SECRET_UNGRANTED_TBL"); err == nil {
		t.Fatal("ungranted table must return ErrNotFound")
	} else {
		requireCode(t, err, dto.ErrNotFound)
	}

	// Composite PK ordered by POSITION + function-based index + read-only columns/editability.
	detail, err := c.GetTableDetail(ctx, cfg.Database, owner, "ORDERS")
	if err != nil {
		t.Fatalf("GetTableDetail(ORDERS): %v", err)
	}
	if detail.Editability.CanWrite || detail.Editability.RowIdentity != dto.RowIdentityPrimaryKey ||
		!slices.Equal(detail.Editability.KeyColumns, []string{"ORDER_ID", "LINE_NO"}) {
		t.Fatalf("unexpected ORDERS editability: %+v", detail.Editability)
	}
	for _, col := range detail.Columns {
		if col.Insertable || col.Updatable || col.ReadOnlyReason == "" {
			t.Fatalf("Oracle column must report Insertable=false, Updatable=false, ReadOnlyReason: %+v", col)
		}
	}
	hasExprIdx := slices.ContainsFunc(detail.Indexes, func(idx dto.IndexDetail) bool {
		return strings.Contains(strings.ToUpper(idx.IndexType), "FUNCTION") && slices.Contains(idx.Columns, "<expression>")
	})
	if !hasExprIdx {
		t.Fatalf("expected function-based expression index in ORDERS indexes: %+v", detail.Indexes)
	}

	// Unique NOT NULL key vs nullable UNIQUE key on quoted table "Mixed Case".
	mixedDetail, err := c.GetTableDetail(ctx, cfg.Database, owner, "Mixed Case")
	if err != nil {
		t.Fatalf("GetTableDetail(Mixed Case): %v", err)
	}
	if mixedDetail.Editability.RowIdentity != dto.RowIdentityUniqueNotNull ||
		!slices.Equal(mixedDetail.Editability.KeyColumns, []string{"CODE"}) {
		t.Fatalf("expected RowIdentityUniqueNotNull on [CODE], got %+v", mixedDetail.Editability)
	}

	// Keyless table reports RowIdentityNone.
	keylessDetail, err := c.GetTableDetail(ctx, cfg.Database, owner, "KEYLESS_LOGS")
	if err != nil {
		t.Fatalf("GetTableDetail(KEYLESS_LOGS): %v", err)
	}
	if keylessDetail.Editability.RowIdentity != dto.RowIdentityNone || len(keylessDetail.Editability.KeyColumns) != 0 {
		t.Fatalf("expected RowIdentityNone on KEYLESS_LOGS, got %+v", keylessDetail.Editability)
	}

	// FetchCompletionCatalog includes visible ordinary tables and views.
	cat, err := c.FetchCompletionCatalog(ctx, cfg.Database, owner)
	if err != nil {
		t.Fatalf("FetchCompletionCatalog: %v", err)
	}
	if len(cat.Tables["ORDERS"]) < 5 || len(cat.Tables["Sales.Orders"]) < 1 {
		t.Fatalf("incomplete completion catalog: %+v", cat.Tables)
	}

	// SwitchSchema validates owner, runs ALTER SESSION SET CURRENT_SCHEMA, and updates live schema.
	if err := c.SwitchSchema(ctx, owner2); err != nil {
		t.Fatalf("SwitchSchema(%s): %v", owner2, err)
	}
	live, err := c.CurrentSchemaLive(ctx)
	if err != nil || live != owner2 || c.Identity().Schema != owner2 {
		t.Fatalf("unexpected live schema after switch: live=%q id=%q err=%v", live, c.Identity().Schema, err)
	}
	if err := c.SwitchSchema(ctx, "HESPER_ABSENT_OWNER_XYZ"); err == nil {
		t.Fatal("SwitchSchema to missing owner must fail")
	} else {
		requireCode(t, err, dto.ErrNotFound)
	}
	// Failed SwitchSchema leaves active schema unchanged.
	if live2, err := c.CurrentSchemaLive(ctx); err != nil || live2 != owner2 {
		t.Fatalf("failed SwitchSchema mutated schema: live=%q err=%v", live2, err)
	}

	// Owner connection can fetch bounded TABLE DDL via GetTableDDL and directly proves that
	// MV_ORDERS and IOT_OVERFLOW tables exist in SYS.ALL_TABLES yet are excluded by catalog APIs.
	ownerCfg, hasOwner := ownerConfigOptional(t, cfg)
	if !hasOwner && os.Getenv("HESPER_REQUIRE_ORACLE") == "1" {
		t.Fatal("HESPER_REQUIRE_ORACLE=1 requires ORACLE_OWNER_USER and ORACLE_OWNER_PASSWORD to verify MV/IOT exclusion and owner DDL")
	}
	if hasOwner {
		oc := openReal(t, NewOpener(), ownerCfg)
		var mvInAllTables int
		if err := oc.session.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM SYS.ALL_TABLES WHERE owner = :1 AND table_name = 'MV_ORDERS'`, owner).Scan(&mvInAllTables); err != nil || mvInAllTables != 1 {
			t.Fatalf("fixture prerequisite failed: MV_ORDERS container must exist in SYS.ALL_TABLES for %s (count=%d, err=%v)", owner, mvInAllTables, err)
		}
		var iotOverflowName string
		if err := oc.session.QueryRowContext(ctx,
			`SELECT table_name FROM SYS.ALL_TABLES WHERE owner = :1 AND iot_type = 'IOT_OVERFLOW' FETCH FIRST 1 ROW ONLY`, owner).Scan(&iotOverflowName); err != nil || iotOverflowName == "" {
			t.Fatalf("fixture prerequisite failed: IOT_OVERFLOW table must exist in SYS.ALL_TABLES for %s (name=%q, err=%v)", owner, iotOverflowName, err)
		}

		ownerTables, err := oc.ListTables(ctx, ownerCfg.Database, owner)
		if err != nil {
			t.Fatalf("owner ListTables(%s): %v", owner, err)
		}
		ownerNames := make([]string, len(ownerTables))
		for i, tbl := range ownerTables {
			ownerNames[i] = tbl.Name
		}
		if !slices.Contains(ownerNames, "IOT_DOCS") {
			t.Fatalf("owner ListTables missing real IOT IOT_DOCS: %v", ownerNames)
		}
		for _, excluded := range []string{"MV_ORDERS", iotOverflowName} {
			if slices.Contains(ownerNames, excluded) {
				t.Fatalf("owner ListTables must exclude %q: %v", excluded, ownerNames)
			}
		}

		ownerCat, err := oc.FetchCompletionCatalog(ctx, ownerCfg.Database, owner)
		if err != nil {
			t.Fatalf("owner FetchCompletionCatalog(%s): %v", owner, err)
		}
		if len(ownerCat.Tables["IOT_DOCS"]) < 3 {
			t.Fatalf("owner completion catalog missing IOT_DOCS columns: %+v", ownerCat.Tables)
		}
		for _, excluded := range []string{"MV_ORDERS", iotOverflowName} {
			if _, present := ownerCat.Tables[excluded]; present {
				t.Fatalf("owner completion catalog must exclude %q", excluded)
			}
		}

		// Materialized view supports read-only browsing (CanWrite=false, non_base_table),
		// while internal IOT overflow tables must remain rejected.
		mvBrowse, err := oc.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
			Database: ownerCfg.Database, Schema: owner, Table: "MV_ORDERS", Page: 1, PageSize: 10,
		}, true)
		if err != nil {
			t.Fatalf("owner BrowseTableAtomic(MV_ORDERS) failed: %v", err)
		}
		if len(mvBrowse.Columns) == 0 || mvBrowse.Editability.CanWrite || !slices.Contains(mvBrowse.Editability.Reasons, "non_base_table") {
			t.Fatalf("owner BrowseTableAtomic(MV_ORDERS) unexpected editability: cols=%d edit=%+v", len(mvBrowse.Columns), mvBrowse.Editability)
		}
		if _, err := oc.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
			Database: ownerCfg.Database, Schema: owner, Table: iotOverflowName, Page: 1, PageSize: 10,
		}, true); err == nil {
			t.Fatalf("owner BrowseTableAtomic must reject %q", iotOverflowName)
		} else {
			requireCode(t, err, dto.ErrUnsupported)
		}

		tableDDL, err := oc.GetTableDDL(ctx, ownerCfg.Database, owner, "ORDERS")
		if err != nil || !strings.Contains(strings.ToUpper(tableDDL), "CREATE TABLE") || !strings.Contains(tableDDL, `"ORDERS"`) {
			t.Fatalf("GetTableDDL(ORDERS) as owner failed: err=%v ddl=%q", err, tableDDL)
		}
	}
}

func TestOracleRealBrowseAndTypeMatrix(t *testing.T) {
	cfg := realConfig(t)
	owner, _ := oracleFixtureEnv(t)
	c := openReal(t, NewOpener(), cfg)
	ctx := t.Context()

	// Paginated browse on PK table ORDERS with FilterWhere and stable order.
	p1, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "ORDERS",
		Page: 1, PageSize: 2, SortColumn: "TOTAL", SortDir: "desc",
		FilterWhere: `"STATE" = 'OPEN' AND "TOTAL" >= 100`,
	}, true)
	if err != nil {
		t.Fatalf("BrowseTableAtomic ORDERS p1: %v", err)
	}
	if p1.Editability.CanWrite || !p1.StableOrderUsed || len(p1.Rows) != 2 || !p1.HasMore {
		t.Fatalf("unexpected ORDERS page 1: canWrite=%v stable=%v rows=%d hasMore=%v", p1.Editability.CanWrite, p1.StableOrderUsed, len(p1.Rows), p1.HasMore)
	}
	p2, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "ORDERS",
		Page: 2, PageSize: 2, SortColumn: "TOTAL", SortDir: "desc",
		FilterWhere: `"STATE" = 'OPEN' AND "TOTAL" >= 100`,
	}, true)
	if err != nil || len(p2.Rows) != 1 || p2.HasMore {
		t.Fatalf("unexpected ORDERS page 2: rows=%d hasMore=%v err=%v", len(p2.Rows), p2.HasMore, err)
	}

	// Keyless table reports StableOrderUsed=false.
	kl, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "KEYLESS_LOGS", Page: 1, PageSize: 10,
	}, true)
	if err != nil || kl.StableOrderUsed || len(kl.Rows) == 0 {
		t.Fatalf("unexpected KEYLESS_LOGS browse: stable=%v rows=%d err=%v", kl.StableOrderUsed, len(kl.Rows), err)
	}

	// Quoted table name with dot.
	dotted, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "Sales.Orders", Page: 1, PageSize: 10,
	}, true)
	if err != nil || !dotted.StableOrderUsed || len(dotted.Rows) == 0 {
		t.Fatalf("unexpected Sales.Orders browse: stable=%v rows=%d err=%v", dotted.StableOrderUsed, len(dotted.Rows), err)
	}

	// Unsafe FilterWhere rejected upfront.
	if _, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "ORDERS",
		FilterWhere: `1 = 1 OR (SELECT 1 FROM DUAL) = 1`,
	}, true); err == nil {
		t.Fatal("unsafe FilterWhere must be rejected")
	} else {
		requireCode(t, err, dto.ErrUnsupported)
	}

	// Table containing CLOB, BLOB, and VIRTUAL column is rejected upfront on BrowseTableAtomic & SELECT *,
	// while explicit scalar projection succeeds.
	if _, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
		Database: cfg.Database, Schema: owner, Table: "WITH_LOB_AND_VIRT", Page: 1, PageSize: 10,
	}, true); err == nil {
		t.Fatal("BrowseTableAtomic must reject table containing LOB/virtual columns")
	} else {
		ae := requireCode(t, err, dto.ErrUnsupported)
		if !strings.Contains(ae.Message, "DOC") || !strings.Contains(ae.Message, "BIN_DATA") || !strings.Contains(ae.Message, "VIRT_COL") {
			t.Fatalf("rejection message must name offending columns: %v", ae)
		}
	}
	stream, err := c.Query(ctx, driver.BoundStatement{
		SQL: `SELECT "ID", "LABEL" FROM "` + owner + `"."WITH_LOB_AND_VIRT" ORDER BY "ID"`,
	})
	if err != nil {
		t.Fatalf("explicit scalar SELECT on WITH_LOB_AND_VIRT should succeed: %v", err)
	}
	row, ok, err := stream.Next(nil)
	if closeErr := stream.Close(); closeErr != nil {
		t.Fatalf("stream.Close: %v", closeErr)
	}
	if err != nil || !ok || len(row) != 2 || row[0].Text != "1" {
		t.Fatalf("unexpected scalar row: row=%+v ok=%v err=%v", row, ok, err)
	}

	// Verify full lossless scalar type matrix under default AND non-default NLS/session timezone!
	verifyTypeMatrix := func(t *testing.T, conn *Conn, expectSessionTZ string) {
		t.Helper()
		resp, err := conn.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
			Database: cfg.Database, Schema: owner, Table: "TYPE_MATRIX", Page: 1, PageSize: 10,
		}, true)
		if err != nil {
			t.Fatalf("BrowseTableAtomic(TYPE_MATRIX): %v", err)
		}
		if len(resp.Rows) < 3 {
			t.Fatalf("expected >= 3 rows in TYPE_MATRIX, got %d", len(resp.Rows))
		}
		colIdx := make(map[string]int, len(resp.Columns))
		for i, cm := range resp.Columns {
			colIdx[cm.Name] = i
		}
		cell := func(rowIdx int, name string) dto.CellValue {
			idx, ok := colIdx[name]
			if !ok {
				t.Fatalf("missing column %q in TYPE_MATRIX", name)
			}
			return resp.Rows[rowIdx][idx]
		}

		// Row 0: positive 38-digit NUMBER, negative decimal, negative scale, CHAR trailing spaces, UTF-8, AD DATE, TS9, fixed-offset TSTZ, TSLTZ, RAW, BOOL true
		if got := cell(0, "BIG_NUM").Text; got != "12345678901234567890123456789012345678" {
			t.Fatalf("38-digit positive NUMBER corrupted: %q", got)
		}
		if got := cell(0, "DEC_NUM").Text; got != "-0.005" {
			t.Fatalf("DEC_NUM = %q, want -0.005", got)
		}
		if got := cell(0, "NEG_SCALE").Text; got != "12300" {
			t.Fatalf("NEG_SCALE = %q, want 12300", got)
		}
		if got := cell(0, "CHAR_COL").Text; got != "AB    " {
			t.Fatalf("CHAR trailing spaces lost: %q", got)
		}
		if got := cell(0, "VCHAR_COL").Text; got != "你好 Oracle 世界" {
			t.Fatalf("UTF-8 VARCHAR2 corrupted: %q", got)
		}
		if got := cell(0, "DT_COL").Text; got != "2026-12-04 19:30:45" {
			t.Fatalf("DATE = %q, want 2026-12-04 19:30:45", got)
		}
		if got := cell(0, "TS0_COL").Text; got != "2026-06-15 08:09:10" {
			t.Fatalf("TIMESTAMP(0) = %q", got)
		}
		if got := cell(0, "TS9_COL").Text; got != "2026-06-15 08:09:10.123456789" {
			t.Fatalf("TIMESTAMP(9) = %q", got)
		}
		if got := cell(0, "TSTZ_COL").Text; got != "2026-07-01 10:00:00.123456 +05:30" {
			t.Fatalf("fixed-offset TSTZ = %q", got)
		}
		if got := cell(0, "TSLTZ_COL").Text; expectSessionTZ != "" && !strings.HasSuffix(got, " "+expectSessionTZ) {
			t.Fatalf("TSLTZ %q missing session timezone %q", got, expectSessionTZ)
		}
		if got := cell(0, "RAW_COL"); got.Kind != dto.KindBinary || got.Text != "0xDEADBEEF0102" || got.ByteLength != 6 {
			t.Fatalf("RAW_COL = %+v", got)
		}
		if got := cell(0, "BOOL_COL"); got.Kind != dto.KindBool || got.Text != "true" {
			t.Fatalf("BOOL_COL row 0 = %+v", got)
		}

		// Row 1: negative 38-digit NUMBER, NULL empty string, BC DATE, DST summer America/New_York (-04:00), BOOL false
		if got := cell(1, "BIG_NUM").Text; got != "-12345678901234567890123456789012345678" {
			t.Fatalf("38-digit negative NUMBER corrupted: %q", got)
		}
		if got := cell(1, "VCHAR_COL"); got.Kind != dto.KindNull {
			t.Fatalf("Oracle empty VARCHAR2 must decode as KindNull, got %+v", got)
		}
		if got := cell(1, "DT_COL").Text; got != "-0044-03-15 12:34:56" {
			t.Fatalf("BC DATE = %q, want -0044-03-15 12:34:56", got)
		}
		if got := cell(1, "TSTZ_COL").Text; !strings.EqualFold(got, "2026-07-01 10:00:00.000000 -04:00 America/New_York") {
			t.Fatalf("DST summer TSTZ = %q", got)
		}
		if got := cell(1, "BOOL_COL"); got.Kind != dto.KindBool || got.Text != "false" {
			t.Fatalf("BOOL_COL row 1 = %+v", got)
		}

		// Row 2: >2^53 NUMBER, DST winter America/New_York (-05:00), BOOL null
		if got := cell(2, "BIG_NUM").Text; got != "9007199254740993" {
			t.Fatalf(">2^53 NUMBER corrupted: %q", got)
		}
		if got := cell(2, "TSTZ_COL").Text; !strings.EqualFold(got, "2026-01-15 10:00:00.000000 -05:00 America/New_York") {
			t.Fatalf("DST winter TSTZ = %q", got)
		}
		if got := cell(2, "BOOL_COL"); got.Kind != dto.KindNull {
			t.Fatalf("BOOL_COL row 2 = %+v", got)
		}
	}

	t.Run("default NLS", func(t *testing.T) {
		verifyTypeMatrix(t, c, "")
	})

	t.Run("non-default NLS_NUMERIC_CHARACTERS and TIME_ZONE", func(t *testing.T) {
		nlsConn := openReal(t, NewOpener(), cfg)
		if _, err := nlsConn.session.ExecContext(ctx, `ALTER SESSION SET NLS_NUMERIC_CHARACTERS = ',.' TIME_ZONE = '+05:30' NLS_DATE_FORMAT = 'DD-MON-RR'`); err != nil {
			t.Fatalf("ALTER SESSION NLS: %v", err)
		}
		verifyTypeMatrix(t, nlsConn, "+05:30")

		// Verify decimal bind parameter in WHERE still matches -0.005 and -12345678901234567890123456789012345678 under European decimal comma!
		s, err := nlsConn.Query(ctx, driver.BoundStatement{
			SQL: `SELECT "ID", "BIG_NUM" FROM "` + owner + `"."TYPE_MATRIX" WHERE "DEC_NUM" = -0.005 OR "BIG_NUM" = -12345678901234567890123456789012345678 ORDER BY "ID"`,
		})
		if err != nil {
			t.Fatalf("restricted query under non-default NLS failed: %v", err)
		}
		defer s.Close()
		var ids []string
		for {
			row, ok, err := s.Next(nil)
			if err != nil {
				t.Fatalf("stream.Next: %v", err)
			}
			if !ok {
				break
			}
			ids = append(ids, row[0].Text)
		}
		if !slices.Equal(ids, []string{"1", "2"}) {
			t.Fatalf("NLS-independent NUMBER bind returned ids=%v, want [1 2]", ids)
		}
	})
}

func TestOracleRealRestrictedQueryAndIsolation(t *testing.T) {
	cfg := realConfig(t)
	owner, _ := oracleFixtureEnv(t)

	runSuite := func(t *testing.T, roleCfg driver.ResolvedConfig) {
		t.Helper()
		c := openReal(t, NewOpener(), roleCfg)
		ctx := t.Context()

		countOrders := func() string {
			t.Helper()
			st, err := c.Query(ctx, driver.BoundStatement{SQL: `SELECT COUNT(*) AS cnt FROM "` + owner + `"."ORDERS"`})
			if err != nil {
				t.Fatalf("COUNT(*): %v", err)
			}
			defer st.Close()
			row, ok, err := st.Next(nil)
			if err != nil || !ok || len(row) != 1 {
				t.Fatalf("COUNT(*) row: row=%+v ok=%v err=%v", row, ok, err)
			}
			return row[0].Text
		}

		beforeCount := countOrders()

		// Section 5.4 reference query
		st, err := c.Query(ctx, driver.BoundStatement{SQL: `
			SELECT "ORDER_ID", "TOTAL"
			FROM "` + owner + `"."ORDERS"
			WHERE "STATE" = 'OPEN' AND "TOTAL" >= 100
			ORDER BY "TOTAL" DESC, "ORDER_ID"
			FETCH FIRST 50 ROWS ONLY
		`})
		if err != nil {
			t.Fatalf("section 5.4 query failed: %v", err)
		}
		var totals []string
		for {
			row, ok, err := st.Next(nil)
			if err != nil {
				_ = st.Close()
				t.Fatalf("Next: %v", err)
			}
			if !ok {
				break
			}
			totals = append(totals, row[1].Text)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !slices.Equal(totals, []string{"999.99", "250.5", "100"}) {
			t.Fatalf("unexpected totals from section 5.4 query: %v", totals)
		}

		// SELECT 1 FROM DUAL + early stream close + consecutive query proving SET TRANSACTION READ ONLY resets cleanly!
		stDual, err := c.Query(ctx, driver.BoundStatement{SQL: `SELECT 1 AS ok FROM DUAL`})
		if err != nil {
			t.Fatalf("SELECT 1 FROM DUAL: %v", err)
		}
		row, ok, err := stDual.Next(nil)
		if closeErr := stDual.Close(); closeErr != nil {
			t.Fatalf("dual Close: %v", closeErr)
		}
		if err != nil || !ok || row[0].Text != "1" {
			t.Fatalf("unexpected dual row: %+v ok=%v err=%v", row, ok, err)
		}

		// Early close after reading 1 of 5 rows must roll back read-only tx cleanly so the next query succeeds!
		stEarly, err := c.Query(ctx, driver.BoundStatement{SQL: `SELECT "ORDER_ID" FROM "` + owner + `"."ORDERS" ORDER BY "ORDER_ID"`})
		if err != nil {
			t.Fatalf("early close query: %v", err)
		}
		if _, ok, err := stEarly.Next(nil); err != nil || !ok {
			t.Fatalf("early Next: ok=%v err=%v", ok, err)
		}
		if err := stEarly.Close(); err != nil {
			t.Fatalf("early Close: %v", err)
		}

		// Blocked DML/DDL/PLSQL/function/sequence/FOR UPDATE must fail without mutating ORDERS!
		for _, bad := range []string{
			`DELETE FROM "` + owner + `"."ORDERS"`,
			`UPDATE "` + owner + `"."ORDERS" SET "TOTAL" = 0 WHERE "ORDER_ID" = 1`,
			`INSERT INTO "` + owner + `"."ORDERS"("ORDER_ID","LINE_NO","STATE","TOTAL") VALUES (99,1,'OPEN',1)`,
			`DROP TABLE "` + owner + `"."ORDERS"`,
			`BEGIN DELETE FROM "` + owner + `"."ORDERS"; COMMIT; END;`,
			`SELECT "` + owner + `"."FN_SIDE_EFFECT"(1) FROM DUAL`,
			`SELECT "` + owner + `"."SEQ_TEST".NEXTVAL FROM DUAL`,
			`SELECT * FROM "` + owner + `"."ORDERS" FOR UPDATE`,
			`SET TRANSACTION READ WRITE`,
		} {
			if _, err := c.Query(ctx, driver.BoundStatement{SQL: bad}); err == nil {
				t.Fatalf("disallowed SQL unexpectedly succeeded: %s", bad)
			} else {
				requireCode(t, err, dto.ErrUnsupported)
			}
		}

		// Session remains healthy and ORDERS row count is unchanged!
		afterCount := countOrders()
		if afterCount != beforeCount {
			t.Fatalf("ORDERS row count changed from %s to %s after blocked statements!", beforeCount, afterCount)
		}
	}

	t.Run("restricted reader", func(t *testing.T) {
		runSuite(t, cfg)
	})
	if ownerCfg, ok := ownerConfigOptional(t, cfg); ok {
		t.Run("privileged owner still blocked by Hesper backend", func(t *testing.T) {
			runSuite(t, ownerCfg)
		})
	}
}

func TestOracleRealSSHAndTCPSProxy(t *testing.T) {
	baseCfg := realConfig(t)
	normParams := dto.ConnectionParams{
		Host:            baseCfg.Host,
		Port:            baseCfg.Port,
		Username:        baseCfg.Username,
		DefaultDatabase: baseCfg.Database,
		ConnectTimeoutS: baseCfg.TimeoutSec,
	}
	if err := driver.NormalizeOracleParams(&normParams); err != nil {
		t.Fatalf("normalize Oracle fixture endpoint: %v", err)
	}
	upstreamAddr := net.JoinHostPort(normParams.Host, strconv.Itoa(normParams.Port))
	pkiA := generateOracleTestPKI(t, "Oracle Real Proxy CA A")
	pkiB := generateOracleTestPKI(t, "Oracle Real Proxy CA B")

	proxyIPCert := pkiA.issueServerCert(t, "127.0.0.1", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	proxyHostOnlyCert := pkiA.issueServerCert(t, "oracle-proxy.internal", []string{"oracle-proxy.internal"}, nil)
	wrongCACert := pkiB.issueServerCert(t, "127.0.0.1", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})

	verifyDual := func(t *testing.T, c *Conn, wantTransport string) {
		t.Helper()
		f, err := c.ServerFact(t.Context())
		if err != nil {
			t.Fatalf("ServerFact: %v", err)
		}
		if f.TransportMode != wantTransport {
			t.Fatalf("TransportMode = %q, want %q", f.TransportMode, wantTransport)
		}
		if err := c.Ping(t.Context()); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		st, err := c.Query(t.Context(), driver.BoundStatement{SQL: "SELECT 1 FROM DUAL"})
		if err != nil {
			t.Fatalf("SELECT 1 FROM DUAL: %v", err)
		}
		defer st.Close()
		row, ok, err := st.Next(nil)
		if err != nil || !ok || len(row) != 1 || row[0].Text != "1" {
			t.Fatalf("SELECT 1 FROM DUAL row=%+v ok=%v err=%v", row, ok, err)
		}
	}

	t.Run("SSH+TCP against real Oracle Free 23ai", func(t *testing.T) {
		sshSrv := startOracleTestSSHServer(t, "oracle-ssh-pass", nil)
		kv := newOracleMemKV()
		tunMgr := tunnel.NewManager(kv, nil)
		t.Cleanup(tunMgr.CloseAll)
		if err := tunMgr.TrustHostKey(t.Context(), sshSrv.addr, sshSrv.algorithm, sshSrv.fingerprint); err != nil {
			t.Fatalf("TrustHostKey: %v", err)
		}
		dialFn, gen, err := tunMgr.AcquireDialer(t.Context(), "real-ora-ssh", 1, tunnel.SSHConfig{
			Host:           sshSrv.host,
			Port:           sshSrv.port,
			Username:       "bastion",
			AuthMethod:     "password",
			Password:       "oracle-ssh-pass",
			ConnectTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("AcquireDialer: %v", err)
		}
		cfg := baseCfg
		cfg.DialContext = dialFn
		cfg.TunnelGen = gen
		c := openReal(t, NewOpener(), cfg)
		verifyDual(t, c, "SSH+TCP")

		// Dropping the SSH transport must fail subsequent Ping with ErrSessionLost.
		sshSrv.dropAll()
		requireCode(t, c.Ping(t.Context()), dto.ErrSessionLost)
	})

	t.Run("TCPS verify-full one-way CA against real Oracle proxy", func(t *testing.T) {
		_, proxyPort, handshakes, _ := startTCPTLSProxy(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{proxyIPCert},
			ClientAuth:   tls.NoClientCert,
		}, upstreamAddr)
		cfg := baseCfg
		cfg.Host = "127.0.0.1"
		cfg.Port = proxyPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}
		c := openReal(t, NewOpener(), cfg)
		verifyDual(t, c, "TCPS (verify-full)")
		if handshakes.Load() < 1 {
			t.Fatal("expected at least 1 completed TLS handshake at TCPS proxy")
		}

		// Even when client cert+key are configured, a NoClientCert server must report TCPS (verify-full), not mTLS.
		cfgWithCert := cfg
		cfgWithCert.TLS.CertPath = pkiA.clientCert
		cfgWithCert.TLS.KeyPath = pkiA.clientKey
		c2 := openReal(t, NewOpener(), cfgWithCert)
		verifyDual(t, c2, "TCPS (verify-full)")
	})

	t.Run("TCPS mTLS and missing client cert rejection against real Oracle proxy", func(t *testing.T) {
		_, proxyPort, handshakes, lastState := startTCPTLSProxy(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{proxyIPCert},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pkiA.caPool,
		}, upstreamAddr)

		// Without client cert -> must fail closed.
		noCertCfg := baseCfg
		noCertCfg.Host = "127.0.0.1"
		noCertCfg.Port = proxyPort
		noCertCfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}
		if _, err := NewOpener().Open(t.Context(), noCertCfg); err == nil {
			t.Fatal("mTLS proxy must reject client without client cert")
		} else {
			requireCode(t, err, dto.ErrConnectionFailed)
		}
		if handshakes.Load() != 0 {
			t.Fatalf("expected 0 successful handshakes without client cert, got %d", handshakes.Load())
		}

		// With valid client cert+key -> succeeds with TCPS (mTLS).
		mtlsCfg := noCertCfg
		mtlsCfg.TLS.CertPath = pkiA.clientCert
		mtlsCfg.TLS.KeyPath = pkiA.clientKey
		c := openReal(t, NewOpener(), mtlsCfg)
		verifyDual(t, c, "TCPS (mTLS)")
		st := lastState()
		if len(st.PeerCertificates) != 1 || st.PeerCertificates[0].Subject.CommonName != "oracle-mtls-client" {
			t.Fatalf("proxy did not observe expected mTLS client cert: %+v", st.PeerCertificates)
		}
	})

	t.Run("SSH+TCPS mTLS verifies DB hostname oracle-proxy.internal not SSH host", func(t *testing.T) {
		proxyAddr, proxyPort, _, lastState := startTCPTLSProxy(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{proxyHostOnlyCert},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pkiA.caPool,
		}, upstreamAddr)

		expectedTarget := net.JoinHostPort("oracle-proxy.internal", strconv.Itoa(proxyPort))
		sshSrv := startOracleTestSSHServer(t, "oracle-ssh-pass", func(dest string) string {
			if dest == expectedTarget {
				return proxyAddr
			}
			return ""
		})
		kv := newOracleMemKV()
		tunMgr := tunnel.NewManager(kv, nil)
		t.Cleanup(tunMgr.CloseAll)
		if err := tunMgr.TrustHostKey(t.Context(), sshSrv.addr, sshSrv.algorithm, sshSrv.fingerprint); err != nil {
			t.Fatalf("TrustHostKey: %v", err)
		}
		dialFn, gen, err := tunMgr.AcquireDialer(t.Context(), "real-ora-ssh-tcps", 1, tunnel.SSHConfig{
			Host:           sshSrv.host,
			Port:           sshSrv.port,
			Username:       "bastion",
			AuthMethod:     "password",
			Password:       "oracle-ssh-pass",
			ConnectTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("AcquireDialer: %v", err)
		}

		cfg := baseCfg
		cfg.Host = "oracle-proxy.internal"
		cfg.Port = proxyPort
		cfg.TLS = dto.TLSConfig{
			Mode:       "verify-full",
			CACertPath: pkiA.caPath,
			CertPath:   pkiA.clientCert,
			KeyPath:    pkiA.clientKey,
		}
		cfg.DialContext = dialFn
		cfg.TunnelGen = gen
		c := openReal(t, NewOpener(), cfg)
		verifyDual(t, c, "SSH+TCPS (mTLS)")
		if gotSNI := lastState().ServerName; gotSNI != "oracle-proxy.internal" {
			t.Fatalf("TLS proxy observed SNI %q, want oracle-proxy.internal", gotSNI)
		}
	})

	t.Run("TCPS wrong CA fails closed with zero TCP fallback against real proxy", func(t *testing.T) {
		_, proxyPort, handshakes, _ := startTCPTLSProxy(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{wrongCACert},
		}, upstreamAddr)
		cfg := baseCfg
		cfg.Host = "127.0.0.1"
		cfg.Port = proxyPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}
		_, err := NewOpener().Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "tls: unknown authority" {
			t.Fatalf("expected tls: unknown authority, got %+v", ae)
		}
		if handshakes.Load() != 0 {
			t.Fatalf("expected 0 completed handshakes for wrong CA, got %d", handshakes.Load())
		}
	})
}
