package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	go_ora "github.com/sijms/go-ora/v3"
	_ "modernc.org/sqlite"

	"hesper/internal/binding"
	"hesper/internal/driver"
	mysqldrv "hesper/internal/driver/mysql"
	oracledrv "hesper/internal/driver/oracle"
	pgdrv "hesper/internal/driver/postgres"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type realERStack struct {
	connSvc   *service.ConnectionService
	erSvc     *service.ERService
	erBinding *binding.ERBinding
	sessMgr   *session.Manager
	tmpDir    string
}

func newRealERStack(t *testing.T) *realERStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	reg.Register(sqlitedrv.NewOpener())
	reg.Register(mysqldrv.NewOpener(dto.EngineMySQL))
	reg.Register(mysqldrv.NewOpener(dto.EngineMariaDB))
	reg.Register(pgdrv.NewOpener())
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

	erSvc := service.NewERService(sessMgr)
	erSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	erSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &realERStack{
		connSvc:   connSvc,
		erSvc:     erSvc,
		erBinding: binding.NewERBinding(erSvc),
		sessMgr:   sessMgr,
		tmpDir:    dir,
	}
}

func saveERConn(t *testing.T, svc *service.ConnectionService, req dto.SaveConnectionRequest) dto.ConnectionDTO {
	t.Helper()
	p, err := svc.SaveConnection(context.Background(), req)
	if err != nil {
		t.Fatalf("SaveConnection(%s): %v", req.Name, err)
	}
	return p
}

func erSuffix() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func requireRealEREndpoint(t *testing.T, label, host string, port int) {
	t.Helper()
	strict := os.Getenv("HESPER_REQUIRE_REAL_DB") == "1"
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 1500*time.Millisecond)
	if err != nil {
		if strict {
			t.Fatalf("%s at %s unreachable while HESPER_REQUIRE_REAL_DB=1: %v", label, addr, err)
		}
		t.Skipf("%s at %s unreachable (%v); start docker-compose.test.yml to run real DB ER tests", label, addr, err)
	}
	_ = conn.Close()
}

func findEREdgeByTarget(t *testing.T, res *dto.ERGraphResult, srcTable, tgtTable string) dto.EREdge {
	t.Helper()
	for _, e := range res.Edges {
		if e.SourceTable == srcTable && e.TargetTable == tgtTable {
			return e
		}
	}
	t.Fatalf("ER edge %s -> %s not found in %+v", srcTable, tgtTable, res.Edges)
	return dto.EREdge{}
}

// =============================================================================
// Real SQLite 3.54.1 ER Graph Integration Test (ALWAYS runs!)
// Covers:
//   - Read-only connection allowance
//   - Parent -> Child 1:N FK (orders -> users)
//   - 1:1 via Primary Key (user_profiles -> users)
//   - 1:1 via non-partial UNIQUE index (user_settings -> users)
//   - 1:N with partial UNIQUE index (user_active_sessions -> users)
//   - Self-referencing category tree (categories -> categories)
//   - Composite multi-column FK (1:N tenant_order_lines & 1:1 tenant_product_extras -> tenant_products)
//   - Virtual table (fts5) tolerated with UnsupportedReasons
//   - Subset filter (ExternalTarget + missing-table warning) & MaxTables truncation
//
// =============================================================================
func TestRealDBER_SQLite(t *testing.T) {
	ctx := context.Background()
	st := newRealERStack(t)

	dbPath := filepath.Join(st.tmpDir, "er_sqlite.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ddl := `
		PRAGMA foreign_keys = ON;

		CREATE TABLE users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			email TEXT NOT NULL UNIQUE,
			display_name TEXT NOT NULL DEFAULT 'guest'
		);

		CREATE TABLE user_profiles (
			user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
			bio TEXT
		);

		CREATE TABLE user_settings (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
			theme TEXT NOT NULL DEFAULT 'light'
		);

		CREATE TABLE orders (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE RESTRICT ON UPDATE CASCADE,
			total REAL NOT NULL DEFAULT 0
		);

		CREATE TABLE user_active_sessions (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			active INTEGER NOT NULL DEFAULT 1
		);
		CREATE UNIQUE INDEX uq_active_session_user ON user_active_sessions (user_id) WHERE active = 1;

		CREATE TABLE categories (
			id INTEGER PRIMARY KEY,
			parent_id INTEGER REFERENCES categories(id) ON DELETE SET NULL,
			title TEXT NOT NULL
		);

		CREATE TABLE tenant_products (
			tenant_id INTEGER NOT NULL,
			sku TEXT NOT NULL,
			price REAL NOT NULL DEFAULT 0,
			PRIMARY KEY (tenant_id, sku)
		);

		CREATE TABLE tenant_order_lines (
			id INTEGER PRIMARY KEY,
			tenant_id INTEGER NOT NULL,
			product_sku TEXT NOT NULL,
			qty INTEGER NOT NULL DEFAULT 1,
			FOREIGN KEY (tenant_id, product_sku) REFERENCES tenant_products(tenant_id, sku) ON DELETE CASCADE
		);

		CREATE TABLE tenant_product_extras (
			tenant_id INTEGER NOT NULL,
			sku TEXT NOT NULL,
			notes TEXT,
			PRIMARY KEY (tenant_id, sku),
			FOREIGN KEY (tenant_id, sku) REFERENCES tenant_products(tenant_id, sku) ON DELETE CASCADE
		);

		CREATE VIRTUAL TABLE docs_fts USING fts5(title, body);
	`
	if _, err := db.Exec(ddl); err != nil {
		_ = db.Close()
		t.Fatalf("seed SQLite ER schema: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seeded SQLite db: %v", err)
	}

	roConn := saveERConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "sqlite-er-ro",
		Driver:   dto.EngineSQLite,
		ReadOnly: true,
		Params:   dto.ConnectionParams{FilePath: dbPath},
	})

	res, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: roConn.ID,
		Database:     "main",
	})
	if err != nil {
		t.Fatalf("SQLite GetSchemaERGraph failed: %v", err)
	}
	if res.Engine != dto.EngineSQLite || res.Database != "main" || res.Truncated {
		t.Fatalf("unexpected SQLite ER header: engine=%s db=%s truncated=%v", res.Engine, res.Database, res.Truncated)
	}

	// Verify virtual table fts5 is tolerated gracefully with UnsupportedReasons.
	ftsNode := findERNode(t, res, "docs_fts")
	if len(ftsNode.UnsupportedReasons) == 0 {
		t.Fatalf("expected docs_fts virtual table to carry UnsupportedReasons")
	}

	// Verify users columns & PK/UQ flags.
	usersNode := findERNode(t, res, "users")
	if !reflect.DeepEqual(usersNode.PrimaryKeys, []string{"id"}) {
		t.Fatalf("expected users PK [id], got %v", usersNode.PrimaryKeys)
	}
	if c := findERColumn(t, usersNode, "email"); !c.IsUnique || c.IsPrimaryKey || c.IsForeignKey {
		t.Fatalf("expected users.email IsUnique=true, got %+v", c)
	}

	// Verify 1:N regular FK.
	if e := findEREdgeByTarget(t, res, "orders", "users"); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget || e.OnDelete != "RESTRICT" || e.OnUpdate != "CASCADE" {
		t.Fatalf("unexpected orders -> users edge: %+v", e)
	}

	// Verify 1:1 via PK.
	if e := findEREdgeByTarget(t, res, "user_profiles", "users"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget || e.OnDelete != "CASCADE" {
		t.Fatalf("unexpected 1:1 PK user_profiles -> users edge: %+v", e)
	}

	// Verify 1:1 via non-partial UNIQUE index.
	if e := findEREdgeByTarget(t, res, "user_settings", "users"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
		t.Fatalf("unexpected 1:1 UNIQUE user_settings -> users edge: %+v", e)
	}
	if c := findERColumn(t, findERNode(t, res, "user_settings"), "user_id"); !c.IsUnique || !c.IsForeignKey {
		t.Fatalf("expected user_settings.user_id IsUnique=true IsForeignKey=true, got %+v", c)
	}

	// Verify partial UNIQUE index stays 1:N and IsUnique=false!
	if e := findEREdgeByTarget(t, res, "user_active_sessions", "users"); e.Cardinality != dto.ERCardinalityOneToMany {
		t.Fatalf("partial unique index on SQLite must produce 1:N, got %+v", e)
	}
	if c := findERColumn(t, findERNode(t, res, "user_active_sessions"), "user_id"); c.IsUnique || !c.IsForeignKey {
		t.Fatalf("partial unique index must NOT set IsUnique=true, got %+v", c)
	}

	// Verify self-referencing FK.
	if e := findEREdgeByTarget(t, res, "categories", "categories"); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget || e.OnDelete != "SET NULL" {
		t.Fatalf("unexpected self-ref categories edge: %+v", e)
	}

	// Verify composite 1:N FK and composite 1:1 PK FK.
	if e := findEREdgeByTarget(t, res, "tenant_order_lines", "tenant_products"); e.Cardinality != dto.ERCardinalityOneToMany ||
		!reflect.DeepEqual(e.SourceColumns, []string{"tenant_id", "product_sku"}) ||
		!reflect.DeepEqual(e.TargetColumns, []string{"tenant_id", "sku"}) {
		t.Fatalf("unexpected composite 1:N edge: %+v", e)
	}
	if e := findEREdgeByTarget(t, res, "tenant_product_extras", "tenant_products"); e.Cardinality != dto.ERCardinalityOneToOne ||
		!reflect.DeepEqual(e.SourceColumns, []string{"tenant_id", "sku"}) ||
		!reflect.DeepEqual(e.TargetColumns, []string{"tenant_id", "sku"}) {
		t.Fatalf("unexpected composite 1:1 edge: %+v", e)
	}

	// Verify subset filter marks excluded parent as ExternalTarget=true & reports missing table warning.
	subRes, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: roConn.ID,
		Database:     "main",
		Tables:       []string{"orders", "nonexistent_tbl"},
	})
	if err != nil {
		t.Fatalf("SQLite subset ER failed: %v", err)
	}
	if len(subRes.Tables) != 1 || subRes.Tables[0].Name != "orders" {
		t.Fatalf("expected only orders in subset, got %+v", subRes.Tables)
	}
	if e := findEREdgeByTarget(t, subRes, "orders", "users"); e.CrossSchema || !e.ExternalTarget {
		t.Fatalf("expected ExternalTarget=true CrossSchema=false when parent excluded, got %+v", e)
	}
	if !strings.Contains(strings.Join(subRes.Warnings, "\n"), "nonexistent_tbl") {
		t.Fatalf("expected missing table warning, got %v", subRes.Warnings)
	}

	// Verify MaxTables truncation on real SQLite.
	truncRes, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: roConn.ID,
		Database:     "main",
		MaxTables:    3,
	})
	if err != nil {
		t.Fatalf("SQLite truncated ER failed: %v", err)
	}
	if !truncRes.Truncated || len(truncRes.Tables) != 3 || truncRes.TotalTables <= 3 {
		t.Fatalf("expected SQLite truncation to 3 tables, got truncated=%v len=%d total=%d", truncRes.Truncated, len(truncRes.Tables), truncRes.TotalTables)
	}
}

// =============================================================================
// Real MySQL 8.4 & MariaDB 11.4 ER Graph Tests (guarded by HESPER_REQUIRE_REAL_DB)
// =============================================================================
func TestRealDBER_MySQLAndMariaDB(t *testing.T) {
	engines := []struct {
		label  string
		engine dto.EngineType
		port   int
	}{
		{label: "MySQL 8.4", engine: dto.EngineMySQL, port: 13306},
		{label: "MariaDB 11.4", engine: dto.EngineMariaDB, port: 13307},
	}

	for _, tc := range engines {
		tc := tc
		t.Run(string(tc.engine), func(t *testing.T) {
			requireRealEREndpoint(t, tc.label, "127.0.0.1", tc.port)
			ctx := context.Background()
			st := newRealERStack(t)

			suf := erSuffix()
			mainDB := "er_main_" + suf
			extDB := "er_ext_" + suf

			adminDB, err := sql.Open("mysql", fmt.Sprintf("root:sqlm_root_pw@tcp(127.0.0.1:%d)/sqlm_demo?multiStatements=true", tc.port))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + mainDB + "`")
				_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + extDB + "`")
				_ = adminDB.Close()
			})

			setupSQL := fmt.Sprintf(`
				CREATE DATABASE %s CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
				CREATE DATABASE %s CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;

				CREATE TABLE %s.ext_accounts (
					id BIGINT NOT NULL PRIMARY KEY,
					acct_no VARCHAR(32) NOT NULL
				) ENGINE=InnoDB;

				CREATE TABLE %s.users (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					email VARCHAR(128) NOT NULL UNIQUE
				) ENGINE=InnoDB COMMENT='App users';

				CREATE TABLE %s.user_profiles (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					user_id BIGINT NOT NULL,
					bio VARCHAR(255),
					UNIQUE KEY uq_prof_user (user_id),
					CONSTRAINT fk_prof_user FOREIGN KEY (user_id) REFERENCES %s.users (id) ON DELETE CASCADE
				) ENGINE=InnoDB;

				CREATE TABLE %s.orders (
					id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
					user_id BIGINT NOT NULL,
					ext_account_id BIGINT NULL,
					CONSTRAINT fk_orders_user FOREIGN KEY (user_id) REFERENCES %s.users (id) ON DELETE RESTRICT ON UPDATE CASCADE,
					CONSTRAINT fk_orders_ext FOREIGN KEY (ext_account_id) REFERENCES %s.ext_accounts (id) ON DELETE SET NULL
				) ENGINE=InnoDB;

				CREATE TABLE %s.categories (
					id BIGINT NOT NULL PRIMARY KEY,
					parent_id BIGINT NULL,
					CONSTRAINT fk_cat_parent FOREIGN KEY (parent_id) REFERENCES %s.categories (id) ON DELETE SET NULL
				) ENGINE=InnoDB;

				CREATE TABLE %s.tenant_items (
					tenant_id BIGINT NOT NULL,
					item_code VARCHAR(32) NOT NULL,
					PRIMARY KEY (tenant_id, item_code)
				) ENGINE=InnoDB;

				CREATE TABLE %s.tenant_events (
					id BIGINT NOT NULL PRIMARY KEY,
					tenant_id BIGINT NOT NULL,
					item_code VARCHAR(32) NOT NULL,
					CONSTRAINT fk_evt_item FOREIGN KEY (tenant_id, item_code) REFERENCES %s.tenant_items (tenant_id, item_code) ON DELETE CASCADE
				) ENGINE=InnoDB;
			`,
				"`"+mainDB+"`", "`"+extDB+"`",
				"`"+extDB+"`",
				"`"+mainDB+"`",
				"`"+mainDB+"`", "`"+mainDB+"`",
				"`"+mainDB+"`", "`"+mainDB+"`", "`"+extDB+"`",
				"`"+mainDB+"`", "`"+mainDB+"`",
				"`"+mainDB+"`",
				"`"+mainDB+"`", "`"+mainDB+"`",
			)
			if _, err := adminDB.ExecContext(ctx, setupSQL); err != nil {
				t.Fatalf("%s setup failed: %v", tc.label, err)
			}

			roConn := saveERConn(t, st.connSvc, dto.SaveConnectionRequest{
				Name:     "real-er-" + string(tc.engine),
				Driver:   tc.engine,
				ReadOnly: true,
				Params: dto.ConnectionParams{
					Host: "127.0.0.1", Port: tc.port, Username: "root", DefaultDatabase: mainDB,
				},
				Password:       "sqlm_root_pw",
				UpdatePassword: true,
			})

			res, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
				ConnectionID: roConn.ID,
				Database:     mainDB,
			})
			if err != nil {
				t.Fatalf("%s GetSchemaERGraph failed: %v", tc.label, err)
			}
			if res.Engine != tc.engine || res.Database != mainDB || len(res.Tables) != 6 {
				t.Fatalf("%s unexpected graph header: engine=%s db=%s tables=%d", tc.label, res.Engine, res.Database, len(res.Tables))
			}
			if u := findERNode(t, res, "users"); u.Comment != "App users" {
				t.Fatalf("%s expected users comment, got %q", tc.label, u.Comment)
			}
			if e := findEREdge(t, res, "user_profiles", "fk_prof_user"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
				t.Fatalf("%s expected 1:1 user_profiles edge, got %+v", tc.label, e)
			}
			if e := findEREdge(t, res, "orders", "fk_orders_user"); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget || e.OnUpdate != "CASCADE" {
				t.Fatalf("%s expected 1:N orders -> users edge, got %+v", tc.label, e)
			}
			if e := findEREdge(t, res, "orders", "fk_orders_ext"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != extDB || e.TargetTable != "ext_accounts" {
				t.Fatalf("%s expected cross-db external edge, got %+v", tc.label, e)
			}
			if e := findEREdge(t, res, "categories", "fk_cat_parent"); e.SourceTable != "categories" || e.TargetTable != "categories" || e.ExternalTarget {
				t.Fatalf("%s expected self-ref categories edge, got %+v", tc.label, e)
			}
			if e := findEREdge(t, res, "tenant_events", "fk_evt_item"); e.Cardinality != dto.ERCardinalityOneToMany ||
				!reflect.DeepEqual(e.SourceColumns, []string{"tenant_id", "item_code"}) ||
				!reflect.DeepEqual(e.TargetColumns, []string{"tenant_id", "item_code"}) {
				t.Fatalf("%s expected composite FK edge, got %+v", tc.label, e)
			}
		})
	}
}

// =============================================================================
// Real PostgreSQL 16 ER Graph Integration Test (guarded by HESPER_REQUIRE_REAL_DB)
// =============================================================================
func TestRealDBER_PostgreSQL16(t *testing.T) {
	requireRealEREndpoint(t, "PostgreSQL 16", "127.0.0.1", 15432)
	ctx := context.Background()
	st := newRealERStack(t)

	suf := erSuffix()
	appSch := "er_app_" + suf
	authSch := "er_auth_" + suf

	pgConn, err := pgx.Connect(ctx, "postgres://postgres:sqlm_pg_pw@127.0.0.1:15432/sqlm_demo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pgConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, appSch))
		_, _ = pgConn.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, authSch))
		_ = pgConn.Close(context.Background())
	})

	stmts := []string{
		fmt.Sprintf(`CREATE SCHEMA "%s"`, appSch),
		fmt.Sprintf(`CREATE SCHEMA "%s"`, authSch),
		fmt.Sprintf(`CREATE TABLE "%s".accounts (id BIGINT PRIMARY KEY, handle TEXT NOT NULL)`, authSch),
		fmt.Sprintf(`CREATE TABLE "%s".users (id BIGINT PRIMARY KEY, email TEXT NOT NULL UNIQUE, auth_id BIGINT REFERENCES "%s".accounts(id))`, appSch, authSch),
		fmt.Sprintf(`CREATE TABLE "%s".user_profiles (user_id BIGINT PRIMARY KEY REFERENCES "%s".users(id) ON DELETE CASCADE, bio TEXT)`, appSch, appSch),
		fmt.Sprintf(`CREATE TABLE "%s".user_wallets (id BIGINT PRIMARY KEY, user_id BIGINT NOT NULL UNIQUE REFERENCES "%s".users(id))`, appSch, appSch),
		fmt.Sprintf(`CREATE TABLE "%s".active_tokens (id BIGINT PRIMARY KEY, user_id BIGINT NOT NULL REFERENCES "%s".users(id), revoked BOOLEAN NOT NULL DEFAULT false)`, appSch, appSch),
		fmt.Sprintf(`CREATE UNIQUE INDEX uq_active_token_pg ON "%s".active_tokens (user_id) WHERE NOT revoked`, appSch),
		fmt.Sprintf(`CREATE TABLE "%s".categories (id BIGINT PRIMARY KEY, parent_id BIGINT REFERENCES "%s".categories(id))`, appSch, appSch),
		fmt.Sprintf(`CREATE TABLE "%s".pairs (k1 INT NOT NULL, k2 INT NOT NULL, PRIMARY KEY (k1, k2))`, appSch),
		fmt.Sprintf(`CREATE TABLE "%s".pair_children (id BIGINT PRIMARY KEY, k1 INT NOT NULL, k2 INT NOT NULL, FOREIGN KEY (k1, k2) REFERENCES "%s".pairs(k1, k2) ON DELETE CASCADE)`, appSch, appSch),
	}
	for _, s := range stmts {
		if _, err := pgConn.Exec(ctx, s); err != nil {
			t.Fatalf("PG ER setup %q failed: %v", s, err)
		}
	}

	pgROConn := saveERConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "real-pg16-er-ro",
		Driver:   dto.EnginePostgres,
		ReadOnly: true,
		Params: dto.ConnectionParams{
			Host: "127.0.0.1", Port: 15432, Username: "postgres", DefaultDatabase: "sqlm_demo",
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       "sqlm_pg_pw",
		UpdatePassword: true,
	})

	// Empty schema must be rejected with ErrInvalidArgument.
	_, err = st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: pgROConn.ID,
		Database:     "sqlm_demo",
		Schema:       "",
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument on empty PG schema, got: %v", err)
	}

	res, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: pgROConn.ID,
		Database:     "sqlm_demo",
		Schema:       appSch,
	})
	if err != nil {
		t.Fatalf("PG GetSchemaERGraph failed: %v", err)
	}
	if res.Engine != dto.EnginePostgres || res.Schema != appSch || len(res.Tables) != 7 {
		t.Fatalf("unexpected PG ER graph: engine=%s schema=%s tables=%d", res.Engine, res.Schema, len(res.Tables))
	}

	if e := findEREdgeByTarget(t, res, "users", "accounts"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != authSch {
		t.Fatalf("expected PG cross-schema FK to %s.accounts, got %+v", authSch, e)
	}
	if e := findEREdgeByTarget(t, res, "user_profiles", "users"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
		t.Fatalf("expected PG 1:1 PK edge, got %+v", e)
	}
	if e := findEREdgeByTarget(t, res, "user_wallets", "users"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
		t.Fatalf("expected PG 1:1 UNIQUE edge, got %+v", e)
	}
	if e := findEREdgeByTarget(t, res, "active_tokens", "users"); e.Cardinality != dto.ERCardinalityOneToMany {
		t.Fatalf("PG partial UNIQUE index must yield 1:N, got %+v", e)
	}
	if c := findERColumn(t, findERNode(t, res, "active_tokens"), "user_id"); c.IsUnique {
		t.Fatalf("PG partial UNIQUE index must NOT set IsUnique=true, got %+v", c)
	}
	if e := findEREdgeByTarget(t, res, "categories", "categories"); e.CrossSchema || e.ExternalTarget {
		t.Fatalf("expected PG local self-ref edge, got %+v", e)
	}
	if e := findEREdgeByTarget(t, res, "pair_children", "pairs"); e.Cardinality != dto.ERCardinalityOneToMany ||
		!reflect.DeepEqual(e.SourceColumns, []string{"k1", "k2"}) ||
		!reflect.DeepEqual(e.TargetColumns, []string{"k1", "k2"}) {
		t.Fatalf("expected PG composite FK edge, got %+v", e)
	}
}

// =============================================================================
// Real Oracle Free 23ai/26ai ER Graph Integration Test (guarded by HESPER_REQUIRE_ORACLE)
// =============================================================================
func TestRealDBER_OracleFree(t *testing.T) {
	require := os.Getenv("HESPER_REQUIRE_ORACLE") == "1"
	if !require && os.Getenv("ORACLE_HOST") == "" {
		t.Skip("set ORACLE_HOST/ORACLE_PORT/ORACLE_SERVICE/ORACLE_OWNER_USER/ORACLE_OWNER_PASSWORD (or HESPER_REQUIRE_ORACLE=1) to run real Oracle ER tests")
	}
	host := os.Getenv("ORACLE_HOST")
	portStr := os.Getenv("ORACLE_PORT")
	svc := os.Getenv("ORACLE_SERVICE")
	qaUser := os.Getenv("ORACLE_USER")
	qaPass := os.Getenv("ORACLE_PASSWORD")
	ownerUser := os.Getenv("ORACLE_OWNER_USER")
	ownerPass := os.Getenv("ORACLE_OWNER_PASSWORD")
	owner1 := os.Getenv("HESPER_ORACLE_FIXTURE_OWNER")
	if owner1 == "" {
		owner1 = strings.ToUpper(ownerUser)
	}
	if host == "" || portStr == "" || svc == "" || ownerUser == "" || ownerPass == "" || owner1 == "" {
		if require {
			t.Fatalf("HESPER_REQUIRE_ORACLE=1 but Oracle env vars incomplete")
		}
		t.Skip("Oracle env vars incomplete")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("invalid ORACLE_PORT: %v", err)
	}

	ctx := context.Background()
	st := newRealERStack(t)

	// 1. Minimal-privilege HESPER_QA read-only inspection of HESPER_OWNER fixtures guaranteed by
	// test/oracle/init_fixture.sql (ORDERS, KEYLESS_LOGS, IOT_DOCS).
	var qaConn dto.ConnectionDTO
	if qaUser != "" && qaPass != "" {
		qaConn = saveERConn(t, st.connSvc, dto.SaveConnectionRequest{
			Name:     "oracle-er-qa-ro",
			Driver:   dto.EngineOracle,
			ReadOnly: true,
			Params: dto.ConnectionParams{
				Host: host, Port: port, Username: qaUser, DefaultDatabase: svc,
				TLS: dto.TLSConfig{Mode: "disable"},
			},
			Password:       qaPass,
			UpdatePassword: true,
		})

		// Empty Oracle schema must fail with ErrInvalidArgument.
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: qaConn.ID,
			Database:     svc,
			Schema:       "",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument on empty Oracle schema, got: %v", err)
		}

		// Cross-service Oracle request must fail with ErrInvalidArgument.
		_, err = st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: qaConn.ID,
			Database:     svc + "_OTHER",
			Schema:       owner1,
		})
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument on wrong Oracle service, got: %v", err)
		}

		qaRes, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: qaConn.ID,
			Database:     svc,
			Schema:       owner1,
			Tables:       []string{"ORDERS", "KEYLESS_LOGS", "IOT_DOCS"},
		})
		if err != nil {
			t.Fatalf("Oracle QA GetSchemaERGraph failed: %v", err)
		}
		if qaRes.Engine != dto.EngineOracle || qaRes.Schema != owner1 {
			t.Fatalf("unexpected Oracle QA ER header: %+v", qaRes)
		}
		ordersNode := findERNode(t, qaRes, "ORDERS")
		if len(ordersNode.Columns) == 0 || len(ordersNode.PrimaryKeys) == 0 {
			t.Fatalf("expected ORDERS columns & PK, got %+v", ordersNode)
		}
		keylessNode := findERNode(t, qaRes, "KEYLESS_LOGS")
		if len(keylessNode.Columns) == 0 || len(keylessNode.PrimaryKeys) != 0 {
			t.Fatalf("expected KEYLESS_LOGS columns with 0 PKs, got %+v", keylessNode)
		}
		iotNode := findERNode(t, qaRes, "IOT_DOCS")
		if len(iotNode.UnsupportedReasons) == 0 {
			t.Fatalf("expected IOT_DOCS to report UnsupportedReasons cleanly")
		}
	}

	// 2. Scratch Oracle ER tables in HESPER_OWNER covering 1:N FK (ORDERS <-> ORDER_ITEMS pattern),
	// 1:1 UNIQUE FK, self-referencing FK, and subset ExternalTarget detection!
	suf := strings.ToUpper(erSuffix())
	if len(suf) > 8 {
		suf = suf[len(suf)-8:]
	}
	ordTbl := "HESPER_ER_ORD_" + suf
	itmTbl := "HESPER_ER_ITM_" + suf
	prfTbl := "HESPER_ER_PRF_" + suf
	catTbl := "HESPER_ER_CAT_" + suf

	u := url.URL{
		Scheme:   "oracle",
		User:     url.UserPassword(ownerUser, ownerPass),
		Host:     net.JoinHostPort(host, strconv.Itoa(port)),
		Path:     "/" + svc,
		RawQuery: "FAST+LOGIN=FALSE&SERVER+LOCATION=UTC",
	}
	adminDB := sql.OpenDB(go_ora.NewConnector(u.String()))
	adminDB.SetMaxOpenConns(2)
	adminDB.SetMaxIdleConns(0)
	t.Cleanup(func() {
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner1, itmTbl))
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner1, prfTbl))
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner1, ordTbl))
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TABLE "%s"."%s" PURGE`, owner1, catTbl))
		_ = adminDB.Close()
	})

	ddls := []string{
		fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			ORDER_ID NUMBER(18) NOT NULL,
			ORDER_NO VARCHAR2(32 CHAR) NOT NULL,
			CONSTRAINT "PK_%s" PRIMARY KEY (ORDER_ID),
			CONSTRAINT "UQ_%s_NO" UNIQUE (ORDER_NO)
		)`, owner1, ordTbl, ordTbl, suf),
		fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			ITEM_ID NUMBER(18) NOT NULL,
			ORDER_ID NUMBER(18) NOT NULL,
			QTY NUMBER(10) DEFAULT 1 NOT NULL,
			CONSTRAINT "PK_%s" PRIMARY KEY (ITEM_ID),
			CONSTRAINT "FK_%s_ORD" FOREIGN KEY (ORDER_ID) REFERENCES "%s"."%s" (ORDER_ID) ON DELETE CASCADE
		)`, owner1, itmTbl, itmTbl, suf, owner1, ordTbl),
		fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			SHIP_ID NUMBER(18) NOT NULL,
			ORDER_ID NUMBER(18) NOT NULL,
			CARRIER VARCHAR2(32 CHAR),
			CONSTRAINT "PK_%s" PRIMARY KEY (SHIP_ID),
			CONSTRAINT "UQ_%s_ORD" UNIQUE (ORDER_ID),
			CONSTRAINT "FK_%s_SHIP_ORD" FOREIGN KEY (ORDER_ID) REFERENCES "%s"."%s" (ORDER_ID) ON DELETE CASCADE
		)`, owner1, prfTbl, prfTbl, suf, suf, owner1, ordTbl),
		fmt.Sprintf(`CREATE TABLE "%s"."%s" (
			CAT_ID NUMBER(18) NOT NULL,
			PARENT_ID NUMBER(18),
			CONSTRAINT "PK_%s" PRIMARY KEY (CAT_ID),
			CONSTRAINT "FK_%s_CAT_PARENT" FOREIGN KEY (PARENT_ID) REFERENCES "%s"."%s" (CAT_ID) ON DELETE SET NULL
		)`, owner1, catTbl, catTbl, suf, owner1, catTbl),
	}
	for _, ddl := range ddls {
		if _, err := adminDB.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("Oracle ER setup DDL %q failed: %v", ddl, err)
		}
	}

	ownerROConn := saveERConn(t, st.connSvc, dto.SaveConnectionRequest{
		Name:     "oracle-er-owner-ro",
		Driver:   dto.EngineOracle,
		ReadOnly: true,
		Params: dto.ConnectionParams{
			Host: host, Port: port, Username: ownerUser, DefaultDatabase: svc,
			TLS: dto.TLSConfig{Mode: "disable"},
		},
		Password:       ownerPass,
		UpdatePassword: true,
	})

	res, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: ownerROConn.ID,
		Database:     svc,
		Schema:       owner1,
		Tables:       []string{ordTbl, itmTbl, prfTbl, catTbl},
	})
	if err != nil {
		t.Fatalf("Oracle scratch GetSchemaERGraph failed: %v", err)
	}
	if res.Engine != dto.EngineOracle || len(res.Tables) != 4 || len(res.Edges) != 3 {
		t.Fatalf("unexpected Oracle scratch ER graph: tables=%d edges=%d (%+v)", len(res.Tables), len(res.Edges), res.Edges)
	}

	if e := findEREdgeByTarget(t, res, itmTbl, ordTbl); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget || e.OnDelete != "CASCADE" {
		t.Fatalf("expected Oracle 1:N %s -> %s edge, got %+v", itmTbl, ordTbl, e)
	}
	if e := findEREdgeByTarget(t, res, prfTbl, ordTbl); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
		t.Fatalf("expected Oracle 1:1 UNIQUE %s -> %s edge, got %+v", prfTbl, ordTbl, e)
	}
	if e := findEREdgeByTarget(t, res, catTbl, catTbl); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget {
		t.Fatalf("expected Oracle self-ref %s edge, got %+v", catTbl, e)
	}

	// Subset excluding parent ordTbl -> ExternalTarget=true, CrossSchema=false!
	subRes, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: ownerROConn.ID,
		Database:     svc,
		Schema:       owner1,
		Tables:       []string{itmTbl},
	})
	if err != nil {
		t.Fatalf("Oracle subset GetSchemaERGraph failed: %v", err)
	}
	if e := findEREdgeByTarget(t, subRes, itmTbl, ordTbl); e.CrossSchema || !e.ExternalTarget {
		t.Fatalf("expected Oracle subset excluded parent ExternalTarget=true, got %+v", e)
	}

	// Self-contained minimal-privilege QA verification across all 4 scratch tables & 3 FK edges.
	if qaConn.ID != "" {
		qaGrantee := strings.ToUpper(strings.TrimSpace(qaUser))
		if qaGrantee != "" && !strings.EqualFold(qaGrantee, strings.TrimSpace(ownerUser)) {
			for _, tbl := range []string{ordTbl, itmTbl, prfTbl, catTbl} {
				grantSQL := fmt.Sprintf(`GRANT READ ON "%s"."%s" TO "%s"`, owner1, tbl, qaGrantee)
				if _, gErr := adminDB.ExecContext(ctx, grantSQL); gErr != nil {
					t.Fatalf("Oracle %s failed: %v", grantSQL, gErr)
				}
			}
		}
		qaScratchRes, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: qaConn.ID,
			Database:     svc,
			Schema:       owner1,
			Tables:       []string{ordTbl, itmTbl, prfTbl, catTbl},
		})
		if err != nil {
			t.Fatalf("Oracle QA scratch GetSchemaERGraph failed: %v", err)
		}
		if len(qaScratchRes.Tables) != 4 || len(qaScratchRes.Edges) != 3 {
			t.Fatalf("unexpected Oracle QA scratch ER graph: tables=%d edges=%d (%+v)", len(qaScratchRes.Tables), len(qaScratchRes.Edges), qaScratchRes.Edges)
		}
		if e := findEREdgeByTarget(t, qaScratchRes, itmTbl, ordTbl); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget {
			t.Fatalf("expected Oracle QA 1:N %s -> %s edge, got %+v", itmTbl, ordTbl, e)
		}
		if e := findEREdgeByTarget(t, qaScratchRes, prfTbl, ordTbl); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
			t.Fatalf("expected Oracle QA 1:1 %s -> %s edge, got %+v", prfTbl, ordTbl, e)
		}
		if e := findEREdgeByTarget(t, qaScratchRes, catTbl, catTbl); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget {
			t.Fatalf("expected Oracle QA self-ref %s edge, got %+v", catTbl, e)
		}
	}
}
