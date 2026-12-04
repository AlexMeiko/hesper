package oracle

import (
	"context"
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
		id.Version != f.ServerVersion || !strings.EqualFold(cfg.Username, id.SessionUser) ||
		id.DatabaseUniqueName == "" || id.PDB == "" || id.Service == "" || id.Instance == "" || id.SID == "" {
		t.Fatal("incomplete or incorrect authenticated Oracle identity")
	}
	other := b.Identity()
	if id.Instance == other.Instance && id.SID == other.SID {
		t.Fatal("two live physical connections have the same Oracle session ID")
	}
	if _, ok := any(a).(driver.QueryExecutor); ok {
		t.Fatal("connection diagnostic exposes user SQL execution")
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
		text, err := c.readViewBody(ctx, owner, view)
		requireCode(t, err, dto.ErrUnsupported)
		if text != "" {
			t.Fatal("dictionary TEXT_VC prefix was returned as a complete body")
		}
	}
	_, err = c.GetViewDefinition(ctx, "HESPER_OTHER_SERVICE", owner, view)
	requireCode(t, err, dto.ErrInvalidArgument)
	_, err = c.GetViewDefinition(ctx, cfg.Database, owner, "HESPER_ABSENT_VIEW")
	requireCode(t, err, dto.ErrNotFound)
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("an object-level failure interrupted the catalog session: %v", err)
	}
	if _, ok := any(c).(driver.TableBrowser); ok {
		t.Fatal("Oracle view catalog exposes row browsing")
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
