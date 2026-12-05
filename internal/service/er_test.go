package service_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	engine                    dto.EngineType
	currentDB                 string
	tableNamesCaseInsensitive bool
	tableCasePolicyErr        error
	onTableCasePolicy         func(ctx context.Context) (bool, error)
	tables                    []dto.TableSummary
	listErr                   error
	onListTables              func(ctx context.Context, db, schema string) ([]dto.TableSummary, error)
	specs                     map[string]*dto.TableDesignSpec
	inspectErrs               map[string]error
	onInspect                 func(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error)
}

type erMockOpener struct {
	engine dto.EngineType
	mu     sync.Mutex
	beh    erMockBehavior
	opened atomic.Int32
}

func newERMockOpener(engine dto.EngineType, beh erMockBehavior) *erMockOpener {
	beh.engine = engine
	return &erMockOpener{engine: engine, beh: beh}
}

func (o *erMockOpener) Type() dto.EngineType { return o.engine }

func (o *erMockOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.opened.Add(1)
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
	_ driver.Conn                     = (*erMockConn)(nil)
	_ driver.MetaInspector            = (*erMockConn)(nil)
	_ driver.TableDesignInspector     = (*erMockConn)(nil)
	_ driver.TableCasePolicyInspector = (*erMockConn)(nil)
)

func (c *erMockConn) TableNamesCaseInsensitive(ctx context.Context) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if c.beh.onTableCasePolicy != nil {
		return c.beh.onTableCasePolicy(ctx)
	}
	if c.beh.tableCasePolicyErr != nil {
		return false, c.beh.tableCasePolicyErr
	}
	return c.beh.tableNamesCaseInsensitive, nil
}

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

func (c *erMockConn) ListTables(ctx context.Context, db, schema string) ([]dto.TableSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.beh.onListTables != nil {
		return c.beh.onListTables(ctx, db, schema)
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

	// MySQL with lower_case_table_names=0 (TableNamesCaseInsensitive=false, Linux default): DB & table names
	// are case-sensitive ("SHOP" != "shop" => CrossSchema=true ExternalTarget=true; "USERS" != "users" => ExternalTarget=true),
	// while column names remain case-insensitive!
	t.Run("MySQL_LowerCaseTableNames0_CaseSensitiveDBAndTables", func(t *testing.T) {
		myOp := newERMockOpener(dto.EngineMySQL, erMockBehavior{
			currentDB:                 "shop",
			tableNamesCaseInsensitive: false,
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
						{Name: "other_user_id", DataType: "bigint"},
					},
					Indexes: []dto.DesignerIndex{
						{Name: "uq_user_id", Unique: true, Columns: []string{"user_id"}},
					},
					ForeignKeys: []dto.DesignerForeignKey{
						{Name: "fk_cross_db_case", Columns: []string{"USER_ID"}, RefSchema: "SHOP", RefTable: "users", RefColumns: []string{"id"}},
						{Name: "fk_diff_table_case", Columns: []string{"other_user_id"}, RefSchema: "", RefTable: "USERS", RefColumns: []string{"id"}},
					},
				},
			},
		})
		stMy := newERTestStack(t, myOp)
		myConn, err := stMy.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "my-lctn-0",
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
		if e := findEREdge(t, myRes, "orders", "fk_cross_db_case"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != "SHOP" || e.Cardinality != dto.ERCardinalityOneToOne || !reflect.DeepEqual(e.SourceColumns, []string{"user_id"}) {
			t.Fatalf("MySQL lctn=0 must treat 'SHOP' vs 'shop' as CrossSchema+External while keeping columns case-insensitive (1:1), got %+v", e)
		}
		if e := findEREdge(t, myRes, "orders", "fk_diff_table_case"); e.CrossSchema || !e.ExternalTarget || e.TargetTable != "USERS" {
			t.Fatalf("MySQL lctn=0 must treat 'USERS' vs 'users' as distinct (ExternalTarget=true), got %+v", e)
		}
		if c := findERColumn(t, findERNode(t, myRes, "orders"), "user_id"); !c.IsForeignKey || !c.IsUnique {
			t.Fatalf("MySQL columns must stay case-insensitive even under lctn=0, got %+v", c)
		}
	})

	// MySQL with lower_case_table_names=1/2 (TableNamesCaseInsensitive=true): DB & table names fold
	// ("SHOP" == "shop" => local, "USERS" -> "users").
	t.Run("MySQL_LowerCaseTableNames1_CaseInsensitiveDBAndTables", func(t *testing.T) {
		myOp := newERMockOpener(dto.EngineMySQL, erMockBehavior{
			currentDB:                 "shop",
			tableNamesCaseInsensitive: true,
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
			Name:   "my-lctn-1",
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
			t.Fatalf("MySQL lctn=1 must resolve 'SHOP'.'USERS'('ID') locally and canonicalize names, got %+v", e)
		}
	})

	// MySQL when TableNamesCaseInsensitive returns non-fatal error: defaults safely to case-sensitive (false).
	t.Run("MySQL_LowerCaseTableNamesUnavailable_DefaultsCaseSensitive", func(t *testing.T) {
		myOp := newERMockOpener(dto.EngineMySQL, erMockBehavior{
			currentDB:          "shop",
			tableCasePolicyErr: dto.NewAppError(dto.ErrUnsupported, "lower_case_table_names unavailable", ""),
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
						{Name: "fk_probe_fallback", Columns: []string{"user_id"}, RefSchema: "SHOP", RefTable: "users", RefColumns: []string{"id"}},
					},
				},
			},
		})
		stMy := newERTestStack(t, myOp)
		myConn, err := stMy.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "my-lctn-nil",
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
		if e := findEREdge(t, myRes, "orders", "fk_probe_fallback"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != "SHOP" {
			t.Fatalf("MySQL unavailable lctn probe must default to case-sensitive (CrossSchema=true), got %+v", e)
		}
	})

	// MySQL TableNamesCaseInsensitive(ctx) MUST propagate context cancellation instead of falling back to false!
	t.Run("MySQL_TableCasePolicyCancelPropagates", func(t *testing.T) {
		listCalled := false
		cctx, cancel := context.WithCancel(ctx)
		myOp := newERMockOpener(dto.EngineMySQL, erMockBehavior{
			currentDB: "shop",
			onTableCasePolicy: func(pctx context.Context) (bool, error) {
				cancel()
				return false, pctx.Err()
			},
			onListTables: func(context.Context, string, string) ([]dto.TableSummary, error) {
				listCalled = true
				return nil, nil
			},
		})
		stMy := newERTestStack(t, myOp)
		myConn, err := stMy.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "my-lctn-cancel",
			Driver: dto.EngineMySQL,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, Username: "root", DefaultDatabase: "shop"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = stMy.erSvc.GetSchemaERGraph(cctx, dto.ERGraphRequest{
			ConnectionID: myConn.ID,
			Database:     "shop",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled propagated from TableNamesCaseInsensitive, got: %v", err)
		}
		if listCalled {
			t.Fatalf("ListTables must NOT run after TableNamesCaseInsensitive was canceled")
		}
	})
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

func TestERService_SpacedSchemaAndRefSchemaPreserved(t *testing.T) {
	ctx := context.Background()
	const spacedSchema = " sales "

	var (
		mu              sync.Mutex
		listedSchemas   []string
		inspectedSchema []string
	)
	pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		onListTables: func(_ context.Context, db, schema string) ([]dto.TableSummary, error) {
			mu.Lock()
			listedSchemas = append(listedSchemas, schema)
			mu.Unlock()
			return []dto.TableSummary{
				{Database: db, Schema: schema, Name: "customers"},
				{Database: db, Schema: schema, Name: "orders"},
			}, nil
		},
		onInspect: func(_ context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
			mu.Lock()
			inspectedSchema = append(inspectedSchema, schema)
			mu.Unlock()
			if table == "customers" {
				return &dto.TableDesignSpec{
					Database: db, Schema: schema, Table: "customers", Dialect: dto.EnginePostgres,
					Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
				}, nil
			}
			return &dto.TableDesignSpec{
				Database: db, Schema: schema, Table: "orders", Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "bigint", PrimaryKey: true},
					{Name: "same_cust_id", DataType: "bigint"},
					{Name: "trimmed_cust_id", DataType: "bigint"},
					{Name: "spaced_auth_id", DataType: "bigint"},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_same_spaced", Columns: []string{"same_cust_id"}, RefSchema: spacedSchema, RefTable: "customers", RefColumns: []string{"id"}},
					{Name: "fk_trimmed_diff", Columns: []string{"trimmed_cust_id"}, RefSchema: "sales", RefTable: "customers", RefColumns: []string{"id"}},
					{Name: "fk_spaced_ext", Columns: []string{"spaced_auth_id"}, RefSchema: " auth ", RefTable: "accounts", RefColumns: []string{"id"}},
				},
			}, nil
		},
	})
	st := newERTestStack(t, pgOp)
	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-spaced",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Whitespace-only schema is still blank and must be rejected.
	_, err = st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "app",
		Schema:       "   ",
	})
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument for blank whitespace-only schema, got: %v", err)
	}

	res, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "app",
		Schema:       spacedSchema,
	})
	if err != nil {
		t.Fatalf("GetSchemaERGraph on spaced schema failed: %v", err)
	}
	if res.Schema != spacedSchema {
		t.Fatalf("expected exact schema %q, got %q", spacedSchema, res.Schema)
	}
	if len(listedSchemas) != 1 || listedSchemas[0] != spacedSchema {
		t.Fatalf("expected ListTables to receive exact %q, got %q", spacedSchema, listedSchemas)
	}
	for _, s := range inspectedSchema {
		if s != spacedSchema {
			t.Fatalf("expected InspectTableDesign to receive exact %q, got %q", spacedSchema, s)
		}
	}
	if e := findEREdge(t, res, "orders", "fk_same_spaced"); e.CrossSchema || e.ExternalTarget || e.TargetSchema != spacedSchema {
		t.Fatalf("RefSchema %q matching graph schema must stay local with verbatim TargetSchema, got %+v", spacedSchema, e)
	}
	if e := findEREdge(t, res, "orders", "fk_trimmed_diff"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != "sales" {
		t.Fatalf("RefSchema 'sales' vs graph schema %q must be CrossSchema=true ExternalTarget=true, got %+v", spacedSchema, e)
	}
	if e := findEREdge(t, res, "orders", "fk_spaced_ext"); !e.CrossSchema || !e.ExternalTarget || e.TargetSchema != " auth " {
		t.Fatalf("RefSchema ' auth ' must be preserved verbatim without trimming, got %+v", e)
	}
}

func TestERService_SQLiteNonASCIICaseStaysDistinct(t *testing.T) {
	ctx := context.Background()

	sqOp := newERMockOpener(dto.EngineSQLite, erMockBehavior{
		currentDB: "main",
		tables: []dto.TableSummary{
			{Database: "main", Name: "parent"},
			{Database: "main", Name: "child_non_ascii"},
			{Database: "main", Name: "child_ascii"},
		},
		specs: map[string]*dto.TableDesignSpec{
			"parent": {
				Database: "main", Table: "parent", Dialect: dto.EngineSQLite,
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "INTEGER", PrimaryKey: true}},
			},
			// SQLite folds ASCII only: "Ä" != "ä"! PK("Ä") and UNIQUE("Ä") must NOT match FK("ä").
			"child_non_ascii": {
				Database: "main", Table: "child_non_ascii", Dialect: dto.EngineSQLite,
				Columns: []dto.DesignerColumn{
					{Name: "Ä", DataType: "INTEGER", PrimaryKey: true, PrimaryKeyOrdinal: 1},
					{Name: "ä", DataType: "INTEGER"},
				},
				Indexes: []dto.DesignerIndex{
					{Name: "uq_upper_umlaut", Unique: true, Columns: []string{"Ä"}},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_lower_umlaut", Columns: []string{"ä"}, RefTable: "parent", RefColumns: []string{"id"}},
				},
			},
			// ASCII case folding STILL applies on SQLite: FK("USER_ID") matches PK("user_id") => 1:1.
			"child_ascii": {
				Database: "main", Table: "child_ascii", Dialect: dto.EngineSQLite,
				Columns: []dto.DesignerColumn{
					{Name: "user_id", DataType: "INTEGER", PrimaryKey: true, PrimaryKeyOrdinal: 1},
				},
				ForeignKeys: []dto.DesignerForeignKey{
					{Name: "fk_ascii_fold", Columns: []string{"USER_ID"}, RefTable: "PARENT", RefColumns: []string{"ID"}},
				},
			},
		},
	})
	st := newERTestStack(t, sqOp)
	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "sq-ascii-fold",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: filepath.Join(st.tmpDir, "ascii.db")},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "main",
	})
	if err != nil {
		t.Fatalf("SQLite non-ASCII ER failed: %v", err)
	}

	nonASCII := findERNode(t, res, "child_non_ascii")
	if c := findERColumn(t, nonASCII, "Ä"); !c.IsPrimaryKey || c.IsForeignKey || !c.IsUnique {
		t.Fatalf("expected 'Ä' to be PK+Unique and NOT FK, got %+v", c)
	}
	if c := findERColumn(t, nonASCII, "ä"); c.IsPrimaryKey || !c.IsForeignKey || c.IsUnique {
		t.Fatalf("expected 'ä' to be FK only (distinct from 'Ä'), got %+v", c)
	}
	if e := findEREdge(t, res, "child_non_ascii", "fk_lower_umlaut"); e.Cardinality != dto.ERCardinalityOneToMany {
		t.Fatalf("SQLite 'Ä' vs 'ä' must stay distinct (1:N, not 1:1), got %+v", e)
	}
	if e := findEREdge(t, res, "child_ascii", "fk_ascii_fold"); e.Cardinality != dto.ERCardinalityOneToOne || e.TargetTable != "parent" || !reflect.DeepEqual(e.SourceColumns, []string{"user_id"}) || !reflect.DeepEqual(e.TargetColumns, []string{"id"}) {
		t.Fatalf("SQLite ASCII fold should still resolve 1:1 and canonicalize names, got %+v", e)
	}
}

func TestERService_PinnedLifecycleAndConfigVersionGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("MidFlightSaveConnectionInvalidatesERGraph", func(t *testing.T) {
		var (
			once    sync.Once
			connDTO dto.ConnectionDTO
			st      *erTestStack
			saveErr error
		)
		pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
			currentDB: "app",
			tables: []dto.TableSummary{
				{Database: "app", Schema: "public", Name: "t_a"},
				{Database: "app", Schema: "public", Name: "t_b"},
			},
			onInspect: func(_ context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
				once.Do(func() {
					// Simulate editing the connection config mid-flight while ER inspection is running.
					_, saveErr = st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
						ID:     connDTO.ID,
						Name:   "pg-edited-midflight",
						Driver: dto.EnginePostgres,
						Params: dto.ConnectionParams{Host: "127.0.0.2", Port: 5432, Username: "pg", DefaultDatabase: "app"},
					})
				})
				return &dto.TableDesignSpec{
					Database: db, Schema: schema, Table: table, Dialect: dto.EnginePostgres,
					Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
				}, nil
			},
		})
		st = newERTestStack(t, pgOp)
		var err error
		connDTO, err = st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "pg-initial",
			Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: connDTO.ID,
			Database:     "app",
			Schema:       "public",
		})
		if saveErr != nil {
			t.Fatalf("mid-flight SaveConnection failed: %v", saveErr)
		}
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ErrPlanInvalidated when connection config changes mid-flight, got: %v", err)
		}
	})

	t.Run("WarmedIdlePoolFromNewerConfigRejectedByWithMetaConnPinned", func(t *testing.T) {
		op := newERMockOpener(dto.EnginePostgres, erMockBehavior{currentDB: "app"})
		reg := driver.NewRegistry()
		reg.Register(op)

		var liveCfgVer atomic.Uint64
		liveCfgVer.Store(2) // Config B is active and warms the idle pool on lifecycle 0.

		mgr := session.NewManager(reg, func(_ context.Context, connID, overrideDB string) (driver.ResolvedConfig, error) {
			return driver.ResolvedConfig{
				ConnectionID:  connID,
				Engine:        dto.EnginePostgres,
				Database:      overrideDB,
				ConfigVersion: liveCfgVer.Load(),
			}, nil
		})
		t.Cleanup(mgr.CloseAll)

		const connID = "conn-cfg-mix"
		life := mgr.CurrentLifecycleEpoch(connID)

		// Warm the Track A idle pool with a Config B (version=2) connection.
		if err := mgr.WithMetaConnPinned(ctx, connID, "app", life, 2, func(driver.Conn) error { return nil }); err != nil {
			t.Fatalf("warm config B pool: %v", err)
		}
		if got := op.opened.Load(); got != 1 {
			t.Fatalf("expected 1 opened conn after warmup, got %d", got)
		}

		// Stale caller pinned to Config A (expectedConfigVer=1) MUST be rejected with ErrPlanInvalidated
		// without invoking fn, without opening a new conn, and without evicting Config B's idle conn!
		fnCalled := false
		err := mgr.WithMetaConnPinned(ctx, connID, "app", life, 1, func(driver.Conn) error {
			fnCalled = true
			return nil
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ErrPlanInvalidated for stale configVer=1 against warmed configVer=2 idle conn, got: %v", err)
		}
		if fnCalled {
			t.Fatalf("callback must NOT run when idle pool configVer mismatches expectedConfigVer")
		}
		if got := op.opened.Load(); got != 1 {
			t.Fatalf("expected no extra connection opened on mismatch, got %d", got)
		}

		// Subsequent Config B (expectedConfigVer=2) call still cleanly reuses the intact warmed idle conn!
		if err := mgr.WithMetaConnPinned(ctx, connID, "app", life, 2, func(driver.Conn) error { return nil }); err != nil {
			t.Fatalf("reuse warmed config B conn failed: %v", err)
		}
		if got := op.opened.Load(); got != 1 {
			t.Fatalf("expected warmed config B idle conn reused (opens=1), got %d", got)
		}

		// Advancing lifecycle rejects stale expectedLifecycle immediately without creating a next-lifecycle pool or dialing.
		mgr.AdvanceConnectionLifecycle(connID)
		staleCalled := false
		err = mgr.WithMetaConnPinned(ctx, connID, "app", life, 2, func(driver.Conn) error {
			staleCalled = true
			return nil
		})
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ErrPlanInvalidated on stale lifecycle epoch, got: %v", err)
		}
		if staleCalled || op.opened.Load() != 1 {
			t.Fatalf("stale lifecycle must not invoke fn or dial new connection (called=%v opens=%d)", staleCalled, op.opened.Load())
		}
	})

	t.Run("PreReadLifecycleAdvanceDuringResolveRejectedWithoutDialing", func(t *testing.T) {
		pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
			currentDB: "app",
			tables:    []dto.TableSummary{{Database: "app", Schema: "public", Name: "t1"}},
			specs: map[string]*dto.TableDesignSpec{
				"t1": {
					Database: "app", Schema: "public", Table: "t1", Dialect: dto.EnginePostgres,
					Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
				},
			},
		})
		st := newERTestStack(t, pgOp)
		conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "pg-preread-race",
			Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Simulate Disconnect/SaveConnection advancing lifecycle DURING resolveEndpoint (profile read).
		st.erSvc.SetTargetSnapshotInspector(func(ctx context.Context, connID, overrideDB, schema string) (service.TargetSnapshotInfo, error) {
			st.sessMgr.AdvanceConnectionLifecycle(connID)
			return st.connSvc.InspectTargetSnapshot(ctx, connID, overrideDB, schema)
		})

		_, err = st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
			t.Fatalf("expected ErrPlanInvalidated when lifecycle advances during profile read, got: %v", err)
		}
		if got := pgOp.opened.Load(); got != 0 {
			t.Fatalf("expected 0 DB connections opened when pre-read lifecycle advanced, got %d", got)
		}
	})
}

func TestERService_SQLiteUnicodePartialIndexNoCollision(t *testing.T) {
	ctx := context.Background()
	st := newERTestStack(t) // uses real sqlitedrv.NewOpener()

	dbPath := filepath.Join(st.tmpDir, "unicode_idx.db")
	seedSQLiteFile(t, dbPath, `
		PRAGMA foreign_keys = ON;
		CREATE TABLE parents (
			id INTEGER PRIMARY KEY
		);
		CREATE TABLE children (
			id INTEGER PRIMARY KEY,
			parent_id INTEGER NOT NULL REFERENCES parents(id),
			active INTEGER NOT NULL DEFAULT 1
		);
		CREATE UNIQUE INDEX "Ä" ON children (parent_id) WHERE active = 1;
		CREATE INDEX "ä" ON children (active);
	`)

	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "sqlite-unicode-idx",
		Driver:   dto.EngineSQLite,
		ReadOnly: true,
		Params:   dto.ConnectionParams{FilePath: dbPath},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "main",
	})
	if err != nil {
		t.Fatalf("GetSchemaERGraph failed: %v", err)
	}

	edge := findEREdgeByTarget(t, res, "children", "parents")
	if edge.Cardinality != dto.ERCardinalityOneToMany {
		t.Fatalf("partial unique index 'Ä' must NOT collide with non-unique index 'ä' and strip WHERE clause (expected 1:N), got %+v", edge)
	}
	if col := findERColumn(t, findERNode(t, res, "children"), "parent_id"); col.IsUnique || !col.IsForeignKey {
		t.Fatalf("expected children.parent_id IsUnique=false IsForeignKey=true, got %+v", col)
	}
}

func TestERService_GlobalSemaphoreCapsOverlappingRequests(t *testing.T) {
	ctx := context.Background()

	var (
		active        atomic.Int32
		maxConcurrent atomic.Int32
		twoBusyOnce   sync.Once
		twoBusyCh     = make(chan struct{})
		releaseCh     = make(chan struct{})
	)

	tables := []dto.TableSummary{
		{Database: "app", Schema: "public", Name: "t1"},
		{Database: "app", Schema: "public", Name: "t2"},
		{Database: "app", Schema: "public", Name: "t3"},
	}

	pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		tables:    tables,
		onInspect: func(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
			cur := active.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				twoBusyOnce.Do(func() { close(twoBusyCh) })
			}
			select {
			case <-releaseCh:
			case <-ctx.Done():
				active.Add(-1)
				return nil, ctx.Err()
			}
			active.Add(-1)
			return &dto.TableDesignSpec{
				Database: db, Schema: schema, Table: table, Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
			}, nil
		},
	})

	st := newERTestStack(t, pgOp)
	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-sem",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}

	const overlapping = 4
	errCh := make(chan error, overlapping)
	for i := 0; i < overlapping; i++ {
		go func() {
			_, rerr := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
				ConnectionID: conn.ID,
				Database:     "app",
				Schema:       "public",
			})
			errCh <- rerr
		}()
	}

	select {
	case <-twoBusyCh:
	case <-time.After(3 * time.Second):
		close(releaseCh)
		t.Fatalf("timed out waiting for 2 concurrent ER inspect slots")
	}

	// While 2 ER slots are busy across overlapping requests, AcquireBypassControlConn MUST still
	// acquire the reserved 3rd Track A metadata pool slot immediately without blocking!
	bypassCtx, cancelBypass := context.WithTimeout(ctx, 1*time.Second)
	defer cancelBypass()
	ctrlConn, releaseCtrl, bypassErr := st.sessMgr.AcquireBypassControlConn(bypassCtx, conn.ID, "app")
	if bypassErr != nil {
		close(releaseCh)
		t.Fatalf("AcquireBypassControlConn must not be starved by overlapping ER requests: %v", bypassErr)
	}
	if ctrlConn == nil {
		close(releaseCh)
		t.Fatalf("expected non-nil bypass control connection")
	}
	releaseCtrl(false)

	// Give other overlapping goroutines a moment to prove they stay blocked at the global semaphore cap.
	time.Sleep(25 * time.Millisecond)
	if peak := maxConcurrent.Load(); peak > 2 {
		close(releaseCh)
		t.Fatalf("overlapping ER requests exceeded global per-(connID, db) cap 2: peak=%d", peak)
	}

	close(releaseCh)
	for i := 0; i < overlapping; i++ {
		if rerr := <-errCh; rerr != nil {
			t.Fatalf("overlapping ER request %d failed: %v", i, rerr)
		}
	}
	if peak := maxConcurrent.Load(); peak > 2 {
		t.Fatalf("expected peak concurrent ER inspections <= 2 across all overlapping requests, got %d", peak)
	}
}

func TestERService_NewLifecycleDoesNotWaitOnStalledOldLifecyclePermits(t *testing.T) {
	ctx := context.Background()

	var (
		oldActive   atomic.Int32
		twoOldOnce  sync.Once
		twoOldReady = make(chan struct{})
		unblockOld  = make(chan struct{})
		stallOld    atomic.Bool
	)
	stallOld.Store(true)

	tables := []dto.TableSummary{
		{Database: "app", Schema: "public", Name: "t1"},
		{Database: "app", Schema: "public", Name: "t2"},
	}

	pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		tables:    tables,
		onInspect: func(_ context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
			if stallOld.Load() {
				if oldActive.Add(1) >= 2 {
					twoOldOnce.Do(func() { close(twoOldReady) })
				}
				// Deliberately ignore ctx here to simulate a driver call hung in an old lifecycle.
				<-unblockOld
			}
			return &dto.TableDesignSpec{
				Database: db, Schema: schema, Table: table, Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
			}, nil
		},
	})

	st := newERTestStack(t, pgOp)
	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-life-sem",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start an ER call in lifecycle 0 that stalls both permits of erSemKey{connID, "app", 0}.
	oldErrCh := make(chan error, 1)
	go func() {
		_, rerr := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
		})
		oldErrCh <- rerr
	}()

	select {
	case <-twoOldReady:
	case <-time.After(3 * time.Second):
		close(unblockOld)
		t.Fatalf("timed out waiting for 2 old-lifecycle ER workers to stall")
	}

	// Advance connection lifecycle via SaveConnection while both old permits are STILL held!
	stallOld.Store(false)
	if _, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		ID:     conn.ID,
		Name:   "pg-life-sem-v2",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.2", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	}); err != nil {
		close(unblockOld)
		t.Fatalf("SaveConnection v2 failed: %v", err)
	}

	// A new-lifecycle ER request MUST complete immediately without waiting on stalled old-lifecycle permits!
	newCtx, cancelNew := context.WithTimeout(ctx, 2*time.Second)
	defer cancelNew()
	newRes, err := st.erSvc.GetSchemaERGraph(newCtx, dto.ERGraphRequest{
		ConnectionID: conn.ID,
		Database:     "app",
		Schema:       "public",
	})
	if err != nil {
		close(unblockOld)
		t.Fatalf("new-lifecycle ER request must not wait on stalled old-lifecycle permits: %v", err)
	}
	if len(newRes.Tables) != 2 {
		close(unblockOld)
		t.Fatalf("expected 2 tables in new-lifecycle ER graph, got %+v", newRes.Tables)
	}

	// Unblock old-lifecycle workers and confirm the stale ER call fails cleanly with ErrPlanInvalidated.
	close(unblockOld)
	oldErr := <-oldErrCh
	var ae *dto.AppError
	if !errors.As(oldErr, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("expected stalled old-lifecycle ER call to fail with ErrPlanInvalidated, got: %v", oldErr)
	}
}

func TestERService_BypassControlConnReservedWhenAllMetaSlotsBusy(t *testing.T) {
	ctx := context.Background()

	var (
		erActive   atomic.Int32
		twoEROnce  sync.Once
		twoERReady = make(chan struct{})
		metaReady  = make(chan struct{})
		releaseAll = make(chan struct{})
	)

	pgOp := newERMockOpener(dto.EnginePostgres, erMockBehavior{
		currentDB: "app",
		tables: []dto.TableSummary{
			{Database: "app", Schema: "public", Name: "t1"},
			{Database: "app", Schema: "public", Name: "t2"},
		},
		onInspect: func(ictx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
			if erActive.Add(1) >= 2 {
				twoEROnce.Do(func() { close(twoERReady) })
			}
			select {
			case <-releaseAll:
			case <-ictx.Done():
				return nil, ictx.Err()
			}
			return &dto.TableDesignSpec{
				Database: db, Schema: schema, Table: table, Dialect: dto.EnginePostgres,
				Columns: []dto.DesignerColumn{{Name: "id", DataType: "bigint", PrimaryKey: true}},
			}, nil
		},
	})

	st := newERTestStack(t, pgOp)
	conn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-ctrl-sem",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Saturate 2 p.sem slots with ER workers...
	erDone := make(chan error, 1)
	go func() {
		_, rerr := st.erSvc.GetSchemaERGraph(ctx, dto.ERGraphRequest{
			ConnectionID: conn.ID,
			Database:     "app",
			Schema:       "public",
		})
		erDone <- rerr
	}()

	select {
	case <-twoERReady:
	case <-time.After(3 * time.Second):
		close(releaseAll)
		t.Fatalf("timed out waiting for 2 ER slots")
	}

	// ...and saturate the 3rd p.sem slot with an ordinary Track A WithMetaConn!
	metaDone := make(chan error, 1)
	go func() {
		metaDone <- st.sessMgr.WithMetaConn(ctx, conn.ID, "app", func(driver.Conn) error {
			close(metaReady)
			<-releaseAll
			return nil
		})
	}()

	select {
	case <-metaReady:
	case <-time.After(3 * time.Second):
		close(releaseAll)
		t.Fatalf("timed out waiting for 3rd ordinary metaPool slot")
	}

	// Confirm all 3 p.sem slots are genuinely saturated (a 4th WithMetaConn hits deadline).
	satCtx, cancelSat := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelSat()
	if satErr := st.sessMgr.WithMetaConn(satCtx, conn.ID, "app", func(driver.Conn) error { return nil }); !errors.Is(satErr, context.DeadlineExceeded) {
		close(releaseAll)
		t.Fatalf("expected 4th WithMetaConn to block while all 3 p.sem slots are held, got: %v", satErr)
	}

	// Despite all 3 p.sem slots being held (2 ER + 1 WithMetaConn), multiple concurrent
	// AcquireBypassControlConn calls MUST succeed simultaneously via metaPool's dedicated ctrlSem!
	ctrlCtx, cancelCtrl := context.WithTimeout(ctx, 1*time.Second)
	defer cancelCtrl()
	ctrlConn1, releaseCtrl1, ctrlErr1 := st.sessMgr.AcquireBypassControlConn(ctrlCtx, conn.ID, "app")
	if ctrlErr1 != nil || ctrlConn1 == nil {
		close(releaseAll)
		t.Fatalf("first AcquireBypassControlConn must succeed via dedicated ctrlSem when all 3 p.sem slots are held: conn=%v err=%v", ctrlConn1, ctrlErr1)
	}
	ctrlConn2, releaseCtrl2, ctrlErr2 := st.sessMgr.AcquireBypassControlConn(ctrlCtx, conn.ID, "app")
	if ctrlErr2 != nil || ctrlConn2 == nil {
		releaseCtrl1(false)
		close(releaseAll)
		t.Fatalf("second concurrent AcquireBypassControlConn must also succeed via dedicated ctrlSem: conn=%v err=%v", ctrlConn2, ctrlErr2)
	}
	releaseCtrl2(false)
	releaseCtrl1(false)

	close(releaseAll)
	if rerr := <-erDone; rerr != nil {
		t.Fatalf("ER call failed after release: %v", rerr)
	}
	if merr := <-metaDone; merr != nil {
		t.Fatalf("ordinary WithMetaConn failed after release: %v", merr)
	}
}
