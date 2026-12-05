package service_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"hesper/internal/binding"
	"hesper/internal/driver"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type erMockBehavior struct {
	engine      dto.EngineType
	currentDB   string
	tables      []dto.TableSummary
	listErr     error
	specs       map[string]*dto.TableDesignSpec
	inspectErrs map[string]error
	onInspect   func(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error)
}

type erMockOpener struct {
	engine dto.EngineType
	mu     sync.Mutex
	beh    erMockBehavior
}

func newERMockOpener(engine dto.EngineType, beh erMockBehavior) *erMockOpener {
	beh.engine = engine
	return &erMockOpener{engine: engine, beh: beh}
}

func (o *erMockOpener) Type() dto.EngineType { return o.engine }

func (o *erMockOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.mu.Lock()
	b := o.beh
	o.mu.Unlock()
	if b.currentDB == "" {
		b.currentDB = cfg.Database
	}
	return &erMockConn{
		engine:   o.engine,
		readOnly: cfg.ReadOnly,
		dbName:   cfg.Database,
		beh:      b,
	}, nil
}

type erMockConn struct {
	engine   dto.EngineType
	readOnly bool
	dbName   string
	beh      erMockBehavior
}

var (
	_ driver.Conn                 = (*erMockConn)(nil)
	_ driver.MetaInspector        = (*erMockConn)(nil)
	_ driver.TableDesignInspector = (*erMockConn)(nil)
)

func (c *erMockConn) Ping(ctx context.Context) error { return ctx.Err() }
func (c *erMockConn) Close() error                   { return nil }
func (c *erMockConn) Dialect() dto.EngineType        { return c.engine }
func (c *erMockConn) WriteSent() bool                { return false }
func (c *erMockConn) WriteSentWithoutResponse() bool { return false }
func (c *erMockConn) ResetWireTracker()              {}
func (c *erMockConn) ClassifyError(err error, _ bool) *dto.AppError {
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}

func (c *erMockConn) ServerFact(ctx context.Context) (driver.ServerFact, error) {
	if err := ctx.Err(); err != nil {
		return driver.ServerFact{}, err
	}
	return driver.ServerFact{
		DetectedType:  c.engine,
		ServerVersion: "mock-1.0",
		CurrentDB:     c.beh.currentDB,
	}, nil
}

func (c *erMockConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{
		HasDatabases: true,
		HasSchemas:   c.engine == dto.EnginePostgres || c.engine == dto.EngineOracle,
	}
}

func (c *erMockConn) ListDatabases(context.Context) ([]dto.DatabaseInfo, error) {
	return []dto.DatabaseInfo{{Name: c.beh.currentDB}}, nil
}

func (c *erMockConn) ListSchemas(context.Context, string) ([]string, error) {
	return []string{"public"}, nil
}

func (c *erMockConn) ListTables(ctx context.Context, _, _ string) ([]dto.TableSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.beh.listErr != nil {
		return nil, c.beh.listErr
	}
	out := make([]dto.TableSummary, len(c.beh.tables))
	copy(out, c.beh.tables)
	return out, nil
}

func (c *erMockConn) GetTableDetail(context.Context, string, string, string) (*dto.TableDetail, error) {
	return nil, dto.NewAppError(dto.ErrUnsupported, "unused", "")
}

func (c *erMockConn) GetTableDDL(context.Context, string, string, string) (string, error) {
	return "", dto.NewAppError(dto.ErrUnsupported, "unused", "")
}

func (c *erMockConn) InspectTableEditability(context.Context, string, string, string, bool) (dto.TableEditability, error) {
	return dto.TableEditability{}, nil
}

func (c *erMockConn) ListViews(context.Context, string, string) ([]dto.ObjectSummary, error) {
	return nil, nil
}

func (c *erMockConn) FetchCompletionCatalog(context.Context, string, string) (*dto.CompletionCatalog, error) {
	return &dto.CompletionCatalog{}, nil
}

func (c *erMockConn) InspectTableDesign(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.beh.onInspect != nil {
		return c.beh.onInspect(ctx, db, schema, table)
	}
	if err, ok := c.beh.inspectErrs[table]; ok && err != nil {
		return nil, err
	}
	if spec, ok := c.beh.specs[table]; ok {
		if spec == nil {
			return nil, nil
		}
		cp := *spec
		return &cp, nil
	}
	return nil, dto.NewAppError(dto.ErrNotFound, "table not found", table)
}

type erTestStack struct {
	connSvc   *service.ConnectionService
	erSvc     *service.ERService
	erBinding *binding.ERBinding
	sessMgr   *session.Manager
	tmpDir    string
}

func newERTestStack(t *testing.T, openers ...driver.Opener) *erTestStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	reg := driver.NewRegistry()
	hasSQLite := false
	for _, op := range openers {
		if op.Type() == dto.EngineSQLite {
			hasSQLite = true
		}
		reg.Register(op)
	}
	if !hasSQLite {
		reg.Register(sqlitedrv.NewOpener())
	}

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

	return &erTestStack{
		connSvc:   connSvc,
		erSvc:     erSvc,
		erBinding: binding.NewERBinding(erSvc),
		sessMgr:   sessMgr,
		tmpDir:    dir,
	}
}

func findERNode(t *testing.T, res *dto.ERGraphResult, name string) dto.ERTableNode {
	t.Helper()
	for _, n := range res.Tables {
		if n.Name == name {
			return n
		}
	}
	t.Fatalf("ER table node %q not found in %+v", name, res.Tables)
	return dto.ERTableNode{}
}

func findERColumn(t *testing.T, node dto.ERTableNode, colName string) dto.ERColumn {
	t.Helper()
	for _, c := range node.Columns {
		if c.Name == colName {
			return c
		}
	}
	t.Fatalf("ER column %q not found on table %q (%+v)", colName, node.Name, node.Columns)
	return dto.ERColumn{}
}

func findEREdge(t *testing.T, res *dto.ERGraphResult, srcTable, fkName string) dto.EREdge {
	t.Helper()
	for _, e := range res.Edges {
		if e.SourceTable == srcTable && e.Name == fkName {
			return e
		}
	}
	t.Fatalf("ER edge (%s, %s) not found in %+v", srcTable, fkName, res.Edges)
	return dto.EREdge{}
}

func TestERService_ValidationGuards(t *testing.T) {
	ctx := context.Background()
	st := newERTestStack(t)

	pgConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-val",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "postgres", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	oraConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "ora-val",
		Driver: dto.EngineOracle,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "HESPER_QA", DefaultDatabase: "FREEPDB1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mysqlNoDB, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "mysql-nodb",
		Driver: dto.EngineMySQL,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, Username: "root"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sqPath := filepath.Join(st.tmpDir, "val.db")
	seedSQLiteFile(t, sqPath, `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`)
	sqConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "sq-val",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: sqPath},
	})
	if err != nil {
		t.Fatal(err)
	}

	assertCode := func(t *testing.T, err error, want dto.ErrorCode) {
		t.Helper()
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != want {
			t.Fatalf("expected error code %s, got: %v", want, err)
		}
	}

	t.Run("EmptyConnectionID", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{})
		assertCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("UnknownConnectionID", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{ConnectionID: "missing-id", Database: "app"})
		assertCode(t, err, dto.ErrNotFound)
	})

	t.Run("PostgresEmptySchemaRejected", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: pgConn.ID,
			Database:     "app",
			Schema:       "",
		})
		assertCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("OracleEmptySchemaRejected", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: oraConn.ID,
			Database:     "FREEPDB1",
			Schema:       "",
		})
		assertCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("OracleCrossServiceRejected", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: oraConn.ID,
			Database:     "OTHERPDB",
			Schema:       "HESPER_OWNER",
		})
		assertCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("MySQLEmptyDatabaseRejected", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: mysqlNoDB.ID,
			Database:     "",
		})
		assertCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("SQLiteNonMainDatabaseRejected", func(t *testing.T) {
		_, err := st.erBinding.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: sqConn.ID,
			Database:     "attached_other",
		})
		assertCode(t, err, dto.ErrInvalidArgument)
	})
}

func TestERService_FiveEnginesCardinalityAndRelationships(t *testing.T) {
	ctx := context.Background()
	defZero := "0"

	type engineCase struct {
		engine         dto.EngineType
		db             string
		schema         string
		crossRefSchema string
		sameRefSchema  string
		caseSensitive  bool
	}
	cases := []engineCase{
		{engine: dto.EngineMySQL, db: "shop", schema: "", crossRefSchema: "billing", sameRefSchema: "", caseSensitive: false},
		{engine: dto.EngineMariaDB, db: "shop", schema: "", crossRefSchema: "billing", sameRefSchema: "shop", caseSensitive: false},
		{engine: dto.EnginePostgres, db: "app", schema: "public", crossRefSchema: "auth", sameRefSchema: "public", caseSensitive: true},
		{engine: dto.EngineSQLite, db: "main", schema: "", crossRefSchema: "attached", sameRefSchema: "", caseSensitive: false},
		{engine: dto.EngineOracle, db: "FREEPDB1", schema: "HESPER_OWNER", crossRefSchema: "HESPER_OWNER2", sameRefSchema: "HESPER_OWNER", caseSensitive: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(string(tc.engine), func(t *testing.T) {
			beh := erMockBehavior{
				engine:    tc.engine,
				currentDB: tc.db,
				tables: []dto.TableSummary{
					{Database: tc.db, Schema: tc.schema, Name: "orders", EstimatedRows: 420, Comment: "Order summary"},
					{Database: tc.db, Schema: tc.schema, Name: "users", EstimatedRows: 50},
					{Database: tc.db, Schema: tc.schema, Name: "user_profiles", EstimatedRows: 50},
					{Database: tc.db, Schema: tc.schema, Name: "user_wallets", EstimatedRows: 50},
					{Database: tc.db, Schema: tc.schema, Name: "user_tokens", EstimatedRows: 120},
					{Database: tc.db, Schema: tc.schema, Name: "categories", EstimatedRows: 15},
					{Database: tc.db, Schema: tc.schema, Name: "order_items", EstimatedRows: 900},
					{Database: tc.db, Schema: tc.schema, Name: "tenant_docs", EstimatedRows: 30},
					{Database: tc.db, Schema: tc.schema, Name: "tenant_doc_meta", EstimatedRows: 30},
					{Database: tc.db, Schema: tc.schema, Name: "tenant_doc_logs", EstimatedRows: 100},
				},
				specs: map[string]*dto.TableDesignSpec{
					"users": {
						Database: tc.db, Schema: tc.schema, Table: "users", Dialect: tc.engine, Comment: "Users table",
						Columns: []dto.DesignerColumn{
							{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "email", DataType: "VARCHAR(128)", Nullable: false, Comment: "Login email"},
							{Name: "code", DataType: "VARCHAR(32)", Nullable: false},
						},
						Indexes: []dto.DesignerIndex{
							{Name: "pk_users", Unique: true, IsPrimary: true, Columns: []string{"id"}},
							{Name: "uq_users_email", Unique: true, Columns: []string{"email"}},
							{Name: "uq_users_code_expr", Unique: true, IsExpression: true, Columns: []string{"lower(code)"}},
						},
					},
					// 1:1 via Primary Key
					"user_profiles": {
						Database: tc.db, Schema: tc.schema, Table: "user_profiles", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "user_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "bio", DataType: "TEXT", Nullable: true},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_profile_user", Columns: []string{"user_id"}, RefSchema: tc.sameRefSchema, RefTable: "users", RefColumns: []string{"id"}, OnDelete: "cascade", OnUpdate: "no action"},
						},
					},
					// 1:1 via non-partial, non-expression UNIQUE index
					"user_wallets": {
						Database: tc.db, Schema: tc.schema, Table: "user_wallets", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "user_id", DataType: "BIGINT", Nullable: false},
							{Name: "balance", DataType: "NUMERIC(12,2)", Nullable: false, DefaultExpr: &defZero},
						},
						Indexes: []dto.DesignerIndex{
							{Name: "uq_wallet_user", Unique: true, Columns: []string{"user_id"}},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_wallet_user", Columns: []string{"user_id"}, RefSchema: tc.sameRefSchema, RefTable: "users", RefColumns: []string{"id"}, OnDelete: "RESTRICT"},
						},
					},
					// 1:N with PARTIAL unique index AND EXPRESSION unique index -> MUST stay 1:N and IsUnique=false!
					"user_tokens": {
						Database: tc.db, Schema: tc.schema, Table: "user_tokens", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "user_id", DataType: "BIGINT", Nullable: false},
							{Name: "user_code", DataType: "VARCHAR(32)", Nullable: false},
						},
						Indexes: []dto.DesignerIndex{
							{Name: "uq_active_token_user", Unique: true, Columns: []string{"user_id"}, WhereClause: "revoked_at IS NULL"},
							{Name: "uq_expr_user_code", Unique: true, IsExpression: true, Columns: []string{"user_code"}},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_token_user", Columns: []string{"user_id"}, RefSchema: tc.sameRefSchema, RefTable: "users", RefColumns: []string{"id"}},
							{Name: "fk_token_code", Columns: []string{"user_code"}, RefSchema: tc.sameRefSchema, RefTable: "users", RefColumns: []string{"code"}},
						},
					},
					// Regular 1:N + cross-schema FK
					"orders": {
						Database: tc.db, Schema: tc.schema, Table: "orders", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "user_id", DataType: "BIGINT", Nullable: false},
							{Name: "ext_account_id", DataType: "BIGINT", Nullable: true},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_orders_user", Columns: []string{"user_id"}, RefSchema: tc.sameRefSchema, RefTable: "users", RefColumns: []string{"id"}, OnDelete: "RESTRICT"},
							{Name: "fk_orders_ext_account", Columns: []string{"ext_account_id"}, RefSchema: tc.crossRefSchema, RefTable: "accounts", RefColumns: []string{"id"}, OnDelete: "SET NULL"},
						},
					},
					// Strict subset of composite PK -> MUST be 1:N!
					"order_items": {
						Database: tc.db, Schema: tc.schema, Table: "order_items", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "line_no", DataType: "INT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 2},
							{Name: "order_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_items_order", Columns: []string{"order_id"}, RefSchema: tc.sameRefSchema, RefTable: "orders", RefColumns: []string{"id"}, OnDelete: "CASCADE"},
						},
					},
					// Self-referencing FK
					"categories": {
						Database: tc.db, Schema: tc.schema, Table: "categories", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "parent_id", DataType: "BIGINT", Nullable: true},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_categories_parent", Columns: []string{"parent_id"}, RefSchema: tc.sameRefSchema, RefTable: "categories", RefColumns: []string{"id"}, OnDelete: "SET NULL"},
						},
					},
					// Composite PK parent
					"tenant_docs": {
						Database: tc.db, Schema: tc.schema, Table: "tenant_docs", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "tenant_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "doc_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 2},
						},
					},
					// Composite 1:1 FK (reordered PK columns!)
					"tenant_doc_meta": {
						Database: tc.db, Schema: tc.schema, Table: "tenant_doc_meta", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "doc_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 2},
							{Name: "tenant_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_meta_doc", Columns: []string{"doc_id", "tenant_id"}, RefSchema: tc.sameRefSchema, RefTable: "tenant_docs", RefColumns: []string{"doc_id", "tenant_id"}},
						},
					},
					// Composite 1:N FK
					"tenant_doc_logs": {
						Database: tc.db, Schema: tc.schema, Table: "tenant_doc_logs", Dialect: tc.engine,
						Columns: []dto.DesignerColumn{
							{Name: "log_id", DataType: "BIGINT", Nullable: false, PrimaryKey: true, PrimaryKeyOrdinal: 1},
							{Name: "tenant_id", DataType: "BIGINT", Nullable: false},
							{Name: "doc_id", DataType: "BIGINT", Nullable: false},
						},
						ForeignKeys: []dto.DesignerForeignKey{
							{Name: "fk_logs_doc", Columns: []string{"tenant_id", "doc_id"}, RefSchema: tc.sameRefSchema, RefTable: "tenant_docs", RefColumns: []string{"tenant_id", "doc_id"}},
						},
					},
				},
			}

			st := newERTestStack(t, newERMockOpener(tc.engine, beh))
			saveReq := dto.SaveConnectionRequest{
				Name:     "ro-" + string(tc.engine),
				Driver:   tc.engine,
				ReadOnly: true, // MUST succeed on read-only connections for ALL 5 engines!
				Params: dto.ConnectionParams{
					Host:            "127.0.0.1",
					Port:            3306,
					Username:        "reader",
					DefaultDatabase: tc.db,
				},
			}
			if tc.engine == dto.EngineSQLite {
				saveReq.Params = dto.ConnectionParams{FilePath: filepath.Join(st.tmpDir, "mock.db")}
			}
			connDTO, err := st.connSvc.SaveConnection(ctx, saveReq)
			if err != nil {
				t.Fatalf("save conn: %v", err)
			}

			req := dto.ERGraphRequest{
				ConnectionID: connDTO.ID,
				Database:     tc.db,
				Schema:       tc.schema,
			}
			res, err := st.erBinding.GetSchemaERGraph(ctx, req)
			if err != nil {
				t.Fatalf("GetSchemaERGraph(%s) failed: %v", tc.engine, err)
			}
			if res.Engine != tc.engine || res.Database != tc.db || res.Schema != tc.schema {
				t.Fatalf("unexpected header: engine=%s db=%s schema=%s", res.Engine, res.Database, res.Schema)
			}
			if res.Truncated || res.TotalTables != 10 || len(res.Tables) != 10 {
				t.Fatalf("unexpected table count: truncated=%v total=%d len=%d", res.Truncated, res.TotalTables, len(res.Tables))
			}

			// Verify deterministic ordering of tables & EstimatedRows + Comment fallback + PK ordinal ordering.
			ordersNode := findERNode(t, res, "orders")
			if ordersNode.EstimatedRows != 420 || ordersNode.Comment != "Order summary" {
				t.Fatalf("unexpected orders metadata: %+v", ordersNode)
			}
			itemsNode := findERNode(t, res, "order_items")
			if !reflect.DeepEqual(itemsNode.PrimaryKeys, []string{"order_id", "line_no"}) {
				t.Fatalf("expected PrimaryKeys sorted by ordinal [order_id line_no], got %+v", itemsNode.PrimaryKeys)
			}

			// Verify column badges: IsPrimaryKey, IsForeignKey, IsUnique (excluding PK/partial/expression).
			usersNode := findERNode(t, res, "users")
			if c := findERColumn(t, usersNode, "email"); !c.IsUnique || c.IsPrimaryKey || c.IsForeignKey {
				t.Fatalf("expected users.email IsUnique=true, got %+v", c)
			}
			if c := findERColumn(t, usersNode, "code"); c.IsUnique {
				t.Fatalf("expression unique index must NOT set IsUnique=true, got %+v", c)
			}
			if c := findERColumn(t, findERNode(t, res, "user_tokens"), "user_id"); c.IsUnique || !c.IsForeignKey {
				t.Fatalf("partial unique index must NOT set IsUnique=true (and must be FK), got %+v", c)
			}
			if c := findERColumn(t, findERNode(t, res, "user_wallets"), "user_id"); !c.IsUnique || !c.IsForeignKey || c.IsPrimaryKey {
				t.Fatalf("expected user_wallets.user_id IsUnique=true IsForeignKey=true, got %+v", c)
			}

			// Verify cardinality rules:
			if e := findEREdge(t, res, "user_profiles", "fk_profile_user"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget || e.OnDelete != "CASCADE" || e.OnUpdate != "NO ACTION" {
				t.Fatalf("expected 1:1 PK edge, got %+v", e)
			}
			if e := findEREdge(t, res, "user_wallets", "fk_wallet_user"); e.Cardinality != dto.ERCardinalityOneToOne || e.CrossSchema || e.ExternalTarget {
				t.Fatalf("expected 1:1 non-partial UNIQUE edge, got %+v", e)
			}
			if e := findEREdge(t, res, "user_tokens", "fk_token_user"); e.Cardinality != dto.ERCardinalityOneToMany {
				t.Fatalf("partial UNIQUE index must produce 1:N, got %+v", e)
			}
			if e := findEREdge(t, res, "user_tokens", "fk_token_code"); e.Cardinality != dto.ERCardinalityOneToMany {
				t.Fatalf("expression UNIQUE index must produce 1:N, got %+v", e)
			}
			if e := findEREdge(t, res, "orders", "fk_orders_user"); e.Cardinality != dto.ERCardinalityOneToMany || e.CrossSchema || e.ExternalTarget {
				t.Fatalf("expected regular 1:N edge, got %+v", e)
			}
			if e := findEREdge(t, res, "order_items", "fk_items_order"); e.Cardinality != dto.ERCardinalityOneToMany {
				t.Fatalf("subset of composite PK must produce 1:N, got %+v", e)
			}
			if e := findEREdge(t, res, "categories", "fk_categories_parent"); e.Cardinality != dto.ERCardinalityOneToMany || e.SourceTable != "categories" || e.TargetTable != "categories" || e.CrossSchema || e.ExternalTarget {
				t.Fatalf("expected local self-referencing edge, got %+v", e)
			}
			if e := findEREdge(t, res, "tenant_doc_meta", "fk_meta_doc"); e.Cardinality != dto.ERCardinalityOneToOne || !reflect.DeepEqual(e.SourceColumns, []string{"doc_id", "tenant_id"}) {
				t.Fatalf("expected composite 1:1 edge matching reordered PK set, got %+v", e)
			}
			if e := findEREdge(t, res, "tenant_doc_logs", "fk_logs_doc"); e.Cardinality != dto.ERCardinalityOneToMany || !reflect.DeepEqual(e.SourceColumns, []string{"tenant_id", "doc_id"}) || !reflect.DeepEqual(e.TargetColumns, []string{"tenant_id", "doc_id"}) {
				t.Fatalf("expected composite 1:N edge, got %+v", e)
			}
			if e := findEREdge(t, res, "orders", "fk_orders_ext_account"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != tc.crossRefSchema || e.TargetTable != "accounts" {
				t.Fatalf("expected cross-schema external edge, got %+v", e)
			}

			// Verify determinism of edge IDs across repeated invocations!
			res2, err := st.erBinding.GetSchemaERGraph(ctx, req)
			if err != nil {
				t.Fatalf("second GetSchemaERGraph failed: %v", err)
			}
			if len(res.Edges) != len(res2.Edges) {
				t.Fatalf("edge count mismatch across runs")
			}
			seenIDs := make(map[string]bool, len(res.Edges))
			for i := range res.Edges {
				if res.Edges[i].ID == "" {
					t.Fatalf("edge %d has empty ID", i)
				}
				if seenIDs[res.Edges[i].ID] {
					t.Fatalf("duplicate edge ID %q", res.Edges[i].ID)
				}
				seenIDs[res.Edges[i].ID] = true
				if res.Edges[i].ID != res2.Edges[i].ID {
					t.Fatalf("non-deterministic edge ID at %d: %q vs %q", i, res.Edges[i].ID, res2.Edges[i].ID)
				}
			}
		})
	}
}

func TestERService_CrossSchemaCaseSensitivityPerDialect(t *testing.T) {
	ctx := context.Background()

	// PostgreSQL: case-sensitive schema ("Public" != "public" => CrossSchema=true, ExternalTarget=true).
	pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		tables: []dto.TableSummary{
			{Database: "app", Schema: "public", Name: "users"},
			{Database: "app", Schema: "public", Name: "orders"},
		},
		specs: map[string]*dto.TableDesignSpec{
			"users": {
				Database: "app", Schema: "public", Table: "users", Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
			},
			"orders": {
				Database: "app", Schema: "public", Table: "orders", Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "user_id", DataType: "bigint"},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_case_diff", Columns: []string{"user_id"}, RefSchema: "Public", RefTable: "users", RefColumns: []string{"id"}},
				},
			},
		},
	})
	stPG := newERTestStack(t, pgOp)
	pgConn, err := stPG.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-case",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pgRes, err := stPG.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: pgConn.ID,
		Database:     "app",
		Schema:       "public",
	})
	if err != nil {
		t.Fatal(err)
	}
	if e := findEREdge(t, pgRes, "orders", "fk_case_diff"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != "Public" {
		t.Fatalf("PG case-differing RefSchema 'Public' vs 'public' must be CrossSchema=true ExternalTarget=true, got %+v", e)
	}

	// MySQL: case-insensitive scope ("SHOP" == "shop" => CrossSchema=false, ExternalTarget=false).
	myOp := newERMockOpener(dto.EngineMySQL, erMockBehavior{
		currentDB: "shop",
		tables: []dto.TableSummary{
			{Database: "shop", Name: "users"},
			{Database: "shop", Name: "orders"},
		},
		specs: map[string]*dto.TableDesignSpec{
			"users": {
				Database: "shop", Table: "users", Dialect: dto.EngineMySQL,
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
			},
			"orders": {
				Database: "shop", Table: "orders", Dialect: dto.EngineMySQL,
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "user_id", DataType: "bigint"},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_same_case_fold", Columns: []string{"user_id"}, RefSchema: "SHOP", RefTable: "USERS", RefColumns: []string{"ID"}},
				},
			},
		},
	})
	stMy := newERTestStack(t, myOp)
	myConn, err := stMy.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "my-case",
		Driver: dto.EngineMySQL,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, Username: "root", DefaultDatabase: "shop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	myRes, err := stMy.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: myConn.ID,
		Database:     "shop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if e := findEREdge(t, myRes, "orders", "fk_same_case_fold"); e.CrossSchema || e.ExternalTarget || e.TargetTable != "users" || !reflect.DeepEqual(e.TargetColumns, []string{"id"}) {
		t.Fatalf("MySQL case-folded same DB/table must resolve locally and canonicalize names, got %+v", e)
	}
}

func TestERService_TruncationSubsetFilterAndHardCap(t *testing.T) {
	ctx := context.Background()

	// Build 505 tables to verify both custom MaxTables and hard 500 cap.
	tables := make([]dto.TableSummary, 0, 505)
	specs := make(map[string]*dto.TableDesignSpec, 505)
	for i := 504; i >= 0; i-- { // deliberately unsorted input
		name := fmt.Sprintf("tbl_%03d", i)
		tables = append(tables, dto.TableSummary{Database: "app", Schema: "public", Name: name, EstimatedRows: int64(i)})
		sp := &dto.TableDesignSpec{
			Database: "app", Schema: "public", Table: name, Dialect: dto.EnginePostgres,
			Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
		}
		if i == 0 {
			// tbl_000 references tbl_504 (truncated away under MaxTables=3 and MaxTables=500!)
			sp.Columns = append(sp.Columns, dto.DesignerColumn{Name: "last_id", DataType: "bigint"})
			sp.ForeignKeys = []dto.DesignerForeignKey{
				{Name: "fk_to_last", Columns: []string{"last_id"}, RefSchema: "public", RefTable: "tbl_504", RefColumns: []string{"id"}},
			}
		}
		specs[name] = sp
	}

	st := newERTestStack(t, newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		tables:    tables,
		specs:     specs,
	}))
	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-cap",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("CustomMaxTablesTruncatesDeterministically", func(t *testing.T) {
		res, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
			MaxTables:    3,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Truncated || res.TotalTables != 505 || len(res.Tables) != 3 {
			t.Fatalf("expected truncated 3/505, got truncated=%v total=%d len=%d", res.Truncated, res.TotalTables, len(res.Tables))
		}
		wantNames := []string{"tbl_000", "tbl_001", "tbl_002"}
		for i, want := range wantNames {
			if res.Tables[i].Name != want {
				t.Fatalf("expected deterministic sorted table %q at %d, got %q", want, i, res.Tables[i].Name)
			}
		}
		if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "505") {
			t.Fatalf("expected truncation warning mentioning 505, got %v", res.Warnings)
		}
		if e := findEREdge(t, res, "tbl_000", "fk_to_last"); e.CrossSchema || !e.ExternalTarget {
			t.Fatalf("edge targeting truncated-out table must be CrossSchema=false ExternalTarget=true, got %+v", e)
		}
	})

	t.Run("DefaultMaxTablesIs200AndHardCapIs500", func(t *testing.T) {
		defRes, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !defRes.Truncated || defRes.TotalTables != 505 || len(defRes.Tables) != dto.DefaultERMaxTables {
			t.Fatalf("expected default cap %d/505, got truncated=%v total=%d len=%d", dto.DefaultERMaxTables, defRes.Truncated, defRes.TotalTables, len(defRes.Tables))
		}

		hardRes, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
			MaxTables:    9999,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hardRes.Truncated || hardRes.TotalTables != 505 || len(hardRes.Tables) != dto.HardMaxERTables {
			t.Fatalf("expected hard cap %d/505, got truncated=%v total=%d len=%d", dto.HardMaxERTables, hardRes.Truncated, hardRes.TotalTables, len(hardRes.Tables))
		}
	})

	t.Run("SubsetFilterAndMissingTableWarning", func(t *testing.T) {
		res, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
			Tables:       []string{"tbl_000", "does_not_exist"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Truncated || res.TotalTables != 1 || len(res.Tables) != 1 || res.Tables[0].Name != "tbl_000" {
			t.Fatalf("unexpected subset result: truncated=%v total=%d tables=%+v", res.Truncated, res.TotalTables, res.Tables)
		}
		if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "does_not_exist") {
			t.Fatalf("expected missing table warning, got %v", res.Warnings)
		}
		if e := findEREdge(t, res, "tbl_000", "fk_to_last"); e.CrossSchema || !e.ExternalTarget {
			t.Fatalf("subset-excluded target must be ExternalTarget=true CrossSchema=false, got %+v", e)
		}
	})
}

func TestERService_PerTableErrorToleranceAndContextCancel(t *testing.T) {
	ctx := context.Background()

	st := newERTestStack(t, newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		tables: []dto.TableSummary{
			{Database: "app", Schema: "public", Name: "good_tbl", EstimatedRows: 10},
			{Database: "app", Schema: "public", Name: "denied_tbl", EstimatedRows: 77, Comment: "Restricted table"},
			{Database: "app", Schema: "public", Name: "dropped_tbl"},
		},
		specs: map[string]*dto.TableDesignSpec{
			"good_tbl": {
				Database: "app", Schema: "public", Table: "good_tbl", Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "denied_id", DataType: "bigint"},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_good_denied", Columns: []string{"denied_id"}, RefSchema: "public", RefTable: "denied_tbl", RefColumns: []string{"id"}},
				},
			},
		},
		inspectErrs: map[string]error{
			"denied_tbl":  dto.NewAppError(dto.ErrAuthFailed, "permission denied for table denied_tbl", ""),
			"dropped_tbl": dto.NewAppError(dto.ErrNotFound, "table dropped_tbl does not exist", ""),
		},
	}))

	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-tolerant",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "app",
		Schema:       "public",
	})
	if err != nil {
		t.Fatalf("per-table privilege/drop errors must NOT fail whole ER graph: %v", err)
	}
	if len(res.Tables) != 2 {
		t.Fatalf("expected 2 tables (good_tbl + fallback denied_tbl; dropped_tbl skipped), got %+v", res.Tables)
	}
	deniedNode := findERNode(t, res, "denied_tbl")
	if len(deniedNode.Columns) != 0 || deniedNode.EstimatedRows != 77 || len(deniedNode.UnsupportedReasons) == 0 || !strings.Contains(deniedNode.UnsupportedReasons[0], "permission denied") {
		t.Fatalf("expected fallback node for denied_tbl with UnsupportedReasons, got %+v", deniedNode)
	}
	// Edge from good_tbl -> denied_tbl still connects cleanly to the fallback node!
	if e := findEREdge(t, res, "good_tbl", "fk_good_denied"); e.ExternalTarget || e.CrossSchema || e.TargetTable != "denied_tbl" {
		t.Fatalf("expected edge targeting fallback node to remain internal, got %+v", e)
	}
	joinedWarnings := strings.Join(res.Warnings, "\n")
	if !strings.Contains(joinedWarnings, "denied_tbl") || !strings.Contains(joinedWarnings, "dropped_tbl") {
		t.Fatalf("expected warnings for both denied_tbl and dropped_tbl, got %v", res.Warnings)
	}

	// Canceled context MUST abort cleanly with error.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = st.erSvc.GetSchemaERGraph(cctx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "app",
		Schema:       "public",
	})
	if err == nil {
		t.Fatalf("expected error on canceled context")
	}
}
