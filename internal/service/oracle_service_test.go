package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"hesper/internal/changeset"
	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/sqlsplit"
)

type fakeOracleOpener struct {
	mu    sync.Mutex
	conns []*fakeOracleConn
	onNew func(*fakeOracleConn)
}

func (o *fakeOracleOpener) Type() dto.EngineType { return dto.EngineOracle }

func (o *fakeOracleOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	c := &fakeOracleConn{
		route:         cfg.Database,
		currentSchema: strings.ToUpper(cfg.Username),
	}
	if o.onNew != nil {
		o.onNew(c)
	}
	o.mu.Lock()
	o.conns = append(o.conns, c)
	o.mu.Unlock()
	return c, nil
}

type fakeOracleConn struct {
	mu            sync.Mutex
	route         string
	currentSchema string
	closed        atomic.Bool
	queryCalls    atomic.Int64
	execCalls     atomic.Int64
	browseCalls   atomic.Int64
	blockNextCh   chan struct{}
	unblockCh     chan struct{}
	nextCloseErr  error
}

func (c *fakeOracleConn) Ping(context.Context) error {
	if c.closed.Load() {
		return dto.NewAppError(dto.ErrSessionLost, "closed", "")
	}
	return nil
}

func (c *fakeOracleConn) Close() error {
	c.closed.Store(true)
	c.mu.Lock()
	ch := c.unblockCh
	c.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	return nil
}

func (c *fakeOracleConn) ServerFact(context.Context) (driver.ServerFact, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return driver.ServerFact{
		DetectedType:  dto.EngineOracle,
		ServerVersion: "23.26.4.0.0",
		CurrentDB:     c.route,
		CurrentSchema: c.currentSchema,
		ServerConnID:  "1/42",
		ServerService: "freepdb1",
		ServerPDB:     "FREEPDB1",
		TransportMode: "TCP",
	}, nil
}

func (c *fakeOracleConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{
		FixedDatabase:           true,
		ViewsDefinitionOnly:     true,
		RestrictedReadOnlyQuery: true,
		HasDatabases:            true,
		HasSchemas:              true,
		SupportsViews:           true,
		SupportsMatViews:        true,
		SupportsSequences:       true,
	}
}

func (c *fakeOracleConn) Dialect() dto.EngineType        { return dto.EngineOracle }
func (c *fakeOracleConn) WriteSent() bool                { return false }
func (c *fakeOracleConn) WriteSentWithoutResponse() bool { return false }
func (c *fakeOracleConn) ResetWireTracker()              {}
func (c *fakeOracleConn) ClassifyError(err error, _ bool) *dto.AppError {
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	return dto.NewAppError(dto.ErrInternal, err.Error(), "")
}

func (c *fakeOracleConn) SwitchSchema(_ context.Context, schema string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if schema == "NO_SUCH_OWNER" {
		return dto.NewAppError(dto.ErrNotFound, "schema not found", "")
	}
	c.currentSchema = schema
	return nil
}

func (c *fakeOracleConn) CurrentSchemaLive(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentSchema, nil
}

func (c *fakeOracleConn) ListDatabases(context.Context) ([]dto.DatabaseInfo, error) {
	return []dto.DatabaseInfo{{Name: c.route}}, nil
}

func (c *fakeOracleConn) ListSchemas(context.Context, string) ([]string, error) {
	return []string{"APP_USER", "SALES"}, nil
}

func (c *fakeOracleConn) ListTables(_ context.Context, db, schema string) ([]dto.TableSummary, error) {
	return []dto.TableSummary{{
		Database:      db,
		Schema:        schema,
		Name:          "ORDERS",
		Engine:        "Heap",
		EstimatedRows: 3,
	}}, nil
}

func (c *fakeOracleConn) ListViews(_ context.Context, db, schema string) ([]dto.ObjectSummary, error) {
	return []dto.ObjectSummary{
		{Database: db, Schema: schema, Name: "V_ORDERS", OID: 201, Kind: string(dto.ObjectView), Comment: "Active orders view"},
		{Database: db, Schema: schema, Name: "MV_ORDER_SUMMARY", OID: 202, Kind: string(dto.ObjectMatView), Comment: "Order totals summary by state"},
	}, nil
}

func (c *fakeOracleConn) ListSequences(_ context.Context, db, schema string) ([]dto.ObjectSummary, error) {
	return []dto.ObjectSummary{
		{
			Database: db,
			Schema:   schema,
			Name:     "SEQ_ORDER_NO",
			OID:      301,
			Kind:     string(dto.ObjectSequence),
			Comment:  "min=1, max=999999, inc=10, cache=20, cycle=N, last=100",
		},
	}, nil
}

func (c *fakeOracleConn) GetViewDefinition(_ context.Context, db, owner, view string) (dto.ViewDefinition, error) {
	if db != "" && db != c.route {
		return dto.ViewDefinition{}, dto.NewAppError(dto.ErrInvalidArgument, "wrong service", "")
	}
	switch view {
	case "V_ORDERS":
		return dto.ViewDefinition{Kind: "query_text", Text: `SELECT ORDER_ID, TOTAL FROM "` + owner + `"."ORDERS"`}, nil
	case "MV_ORDER_SUMMARY":
		return dto.ViewDefinition{Kind: "query_text", Text: `SELECT STATE, COUNT(*) AS ORDER_CNT, SUM(TOTAL) AS TOTAL_SUM FROM "` + owner + `"."ORDERS" GROUP BY STATE`}, nil
	default:
		return dto.ViewDefinition{}, dto.NewAppError(dto.ErrNotFound, "视图或物化视图不存在", "")
	}
}

func (c *fakeOracleConn) GetTableDetail(_ context.Context, db, schema, table string) (*dto.TableDetail, error) {
	return &dto.TableDetail{
		Database: db,
		Schema:   schema,
		Name:     table,
		Engine:   "Heap",
		Columns: []dto.ColumnDetail{
			{Name: "ORDER_ID", DataType: "NUMBER", ColumnType: "NUMBER(18)", IsPrimaryKey: true, Insertable: false, Updatable: false, ReadOnlyReason: "read-only"},
			{Name: "TOTAL", DataType: "NUMBER", ColumnType: "NUMBER(20,2)", Insertable: false, Updatable: false, ReadOnlyReason: "read-only"},
		},
		Editability: dto.TableEditability{
			CanWrite:    false,
			RowIdentity: dto.RowIdentityPrimaryKey,
			KeyColumns:  []string{"ORDER_ID"},
			Reasons:     []string{"Oracle read-only"},
		},
	}, nil
}

func (c *fakeOracleConn) GetTableDDL(_ context.Context, _, owner, name string) (string, error) {
	return `CREATE TABLE "` + owner + `"."` + name + `" ("ORDER_ID" NUMBER(18))`, nil
}

func (c *fakeOracleConn) InspectTableEditability(context.Context, string, string, string, bool) (dto.TableEditability, error) {
	return dto.TableEditability{
		CanWrite:    false,
		RowIdentity: dto.RowIdentityPrimaryKey,
		KeyColumns:  []string{"ORDER_ID"},
		Reasons:     []string{"Oracle read-only"},
	}, nil
}

func (c *fakeOracleConn) FetchCompletionCatalog(_ context.Context, db, schema string) (*dto.CompletionCatalog, error) {
	return &dto.CompletionCatalog{
		Database: db,
		Schema:   schema,
		Tables:   map[string][]string{"ORDERS": {"ORDER_ID", "TOTAL"}},
	}, nil
}

func (c *fakeOracleConn) BrowseTable(ctx context.Context, req dto.BrowseTableRequest, _ dto.TableEditability) (*dto.BrowseTableResponse, error) {
	return c.BrowseTableAtomic(ctx, req, true)
}

func (c *fakeOracleConn) BrowseTableAtomic(_ context.Context, req dto.BrowseTableRequest, _ bool) (*dto.BrowseTableResponse, error) {
	if req.Database != "" && req.Database != c.route {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "wrong service", "")
	}
	if strings.TrimSpace(req.FilterWhere) != "" {
		if _, err := sqlsplit.ParseOracleRestrictedWhere(req.FilterWhere); err != nil {
			return nil, dto.NewAppError(dto.ErrUnsupported, err.Error(), "")
		}
	}
	c.browseCalls.Add(1)
	return &dto.BrowseTableResponse{
		Columns: []dto.ColumnMeta{
			{Name: "ORDER_ID", DatabaseType: "NUMBER(18)", Kind: dto.KindBigInt, IsPrimaryKey: true},
			{Name: "TOTAL", DatabaseType: "NUMBER(20,2)", Kind: dto.KindDecimal},
		},
		Rows: [][]dto.CellValue{
			{{Kind: dto.KindBigInt, Text: "1"}, {Kind: dto.KindDecimal, Text: "123.45"}},
		},
		Page:            1,
		PageSize:        200,
		StableOrderUsed: true,
		OrderColumns:    []string{"ORDER_ID"},
		Editability: dto.TableEditability{
			CanWrite:    false,
			RowIdentity: dto.RowIdentityPrimaryKey,
			KeyColumns:  []string{"ORDER_ID"},
		},
	}, nil
}

func (c *fakeOracleConn) Exec(context.Context, driver.BoundStatement) (driver.ExecFact, error) {
	c.execCalls.Add(1)
	return driver.ExecFact{}, dto.NewAppError(dto.ErrReadOnlyDenied, "oracle exec blocked", "")
}

func (c *fakeOracleConn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.queryCalls.Add(1)
	if _, err := sqlsplit.ParseOracleRestrictedSelect(stmt.SQL); err != nil {
		return nil, dto.NewAppError(dto.ErrUnsupported, err.Error(), "")
	}
	c.mu.Lock()
	blockCh := c.blockNextCh
	unblockCh := c.unblockCh
	closeErr := c.nextCloseErr
	c.nextCloseErr = nil
	c.mu.Unlock()
	if blockCh != nil {
		select {
		case blockCh <- struct{}{}:
		default:
		}
		<-unblockCh
		return nil, dto.NewAppError(dto.ErrSessionLost, "aborted", "")
	}
	return &fakeOracleRowStream{
		cols: []dto.ColumnMeta{
			{Name: "ORDER_ID", DatabaseType: "NUMBER(18)", Kind: dto.KindBigInt},
			{Name: "TOTAL", DatabaseType: "NUMBER(20,2)", Kind: dto.KindDecimal},
		},
		rows: [][]dto.CellValue{
			{{Kind: dto.KindBigInt, Text: "1"}, {Kind: dto.KindDecimal, Text: "100.50"}},
			{{Kind: dto.KindBigInt, Text: "2"}, {Kind: dto.KindDecimal, Text: "200.75"}},
			{{Kind: dto.KindBigInt, Text: "3"}, {Kind: dto.KindDecimal, Text: "300.00"}},
		},
		closeErr: closeErr,
	}, nil
}

type fakeOracleRowStream struct {
	cols     []dto.ColumnMeta
	rows     [][]dto.CellValue
	idx      int
	closeErr error
}

func (s *fakeOracleRowStream) Columns() []dto.ColumnMeta { return s.cols }
func (s *fakeOracleRowStream) Close() error              { return s.closeErr }
func (s *fakeOracleRowStream) Next(driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if s.idx >= len(s.rows) {
		return nil, false, nil
	}
	row := s.rows[s.idx]
	s.idx++
	return row, true, nil
}

func TestOracleServiceReadOnlyQueryBrowseAndGuards(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.db")
	repo, err := repository.OpenLocalDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	opener := &fakeOracleOpener{}
	reg := driver.NewRegistry()
	reg.Register(opener)

	resMgr := resultbuf.NewManager(resultbuf.Options{SpillDir: filepath.Join(tmp, "spool")})
	t.Cleanup(resMgr.CloseAll)

	connSvc := service.NewConnectionService(repo, secret.NewFileOnlyStore(tmp), nil, resMgr)
	mgr := session.NewManager(reg, connSvc.ResolveConfig)
	t.Cleanup(mgr.CloseAll)
	connSvc.SetSessionManager(mgr)

	querySvc := service.NewQueryService(mgr, resMgr, repo)
	schemaSvc := service.NewSchemaService(mgr)
	schemaSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	changeSvc := service.NewChangeService(mgr, repo, changeset.NewPlanStore(changeset.PlanStoreOptions{}))

	saved, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:           "Oracle PDB",
		Driver:         dto.EngineOracle,
		EnvColor:       "red",
		ReadOnly:       true,
		Params:         dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "app_user", DefaultDatabase: "FREEPDB1"},
		Password:       "fixture-pass",
		UpdatePassword: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}
	if !saved.ReadOnly {
		t.Fatal("Oracle read-only connection must preserve ReadOnly=true")
	}

	snap, err := connSvc.InspectTargetSnapshot(ctx, saved.ID, "FREEPDB1", "APP_USER")
	if err != nil || !snap.Snapshot.ReadOnly {
		t.Fatalf("InspectTargetSnapshot should preserve ReadOnly=true on Oracle read-only record: snap=%+v err=%v", snap, err)
	}
	var ae *dto.AppError
	if _, err := connSvc.InspectTargetSnapshot(ctx, saved.ID, "OTHER_SVC", "APP_USER"); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("InspectTargetSnapshot must reject cross-service override, got %v", err)
	}

	// SchemaService catalog calls succeed cleanly (including MatViews & read-only Sequences).
	tables, err := schemaSvc.ListTables(ctx, saved.ID, "FREEPDB1", "SALES")
	if err != nil || len(tables) != 1 || tables[0].Name != "ORDERS" {
		t.Fatalf("ListTables: tables=%+v err=%v", tables, err)
	}
	views, err := schemaSvc.ListViews(ctx, saved.ID, "FREEPDB1", "SALES")
	if err != nil || len(views) != 2 || views[0].Kind != "view" || views[1].Kind != "matview" || views[1].Name != "MV_ORDER_SUMMARY" {
		t.Fatalf("ListViews must distinguish view and matview: views=%+v err=%v", views, err)
	}
	mvDef, err := schemaSvc.GetViewDefinition(ctx, saved.ID, "FREEPDB1", "SALES", "MV_ORDER_SUMMARY")
	if err != nil || mvDef.Kind != "query_text" || !strings.Contains(mvDef.Text, "GROUP BY STATE") {
		t.Fatalf("GetViewDefinition(matview): def=%+v err=%v", mvDef, err)
	}
	seqs, err := schemaSvc.ListSequences(ctx, saved.ID, "FREEPDB1", "SALES")
	if err != nil || len(seqs) != 1 || seqs[0].Name != "SEQ_ORDER_NO" || seqs[0].Kind != "sequence" || !strings.Contains(seqs[0].Comment, "last=100") {
		t.Fatalf("ListSequences: seqs=%+v err=%v", seqs, err)
	}
	detail, err := schemaSvc.GetTableDetail(ctx, saved.ID, "FREEPDB1", "SALES", "ORDERS")
	if err != nil || detail.Editability.CanWrite {
		t.Fatalf("GetTableDetail: detail=%+v err=%v", detail, err)
	}
	cat, err := schemaSvc.FetchCompletionCatalog(ctx, saved.ID, "FREEPDB1", "SALES")
	if err != nil || len(cat.Tables["ORDERS"]) != 2 {
		t.Fatalf("FetchCompletionCatalog: cat=%+v err=%v", cat, err)
	}

	// BrowseTable succeeds for valid FilterWhere, rejects unsafe FilterWhere and wrong service.
	browseResp, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES", Table: "ORDERS",
		FilterWhere: `"TOTAL" >= 100`,
	})
	if err != nil || browseResp.Editability.CanWrite || !browseResp.StableOrderUsed || len(browseResp.Rows) != 1 {
		t.Fatalf("BrowseTable valid: resp=%+v err=%v", browseResp, err)
	}
	if _, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES", Table: "ORDERS",
		FilterWhere: `1 = 1 OR (SELECT 1 FROM DUAL) = 1`,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
		t.Fatalf("BrowseTable unsafe filter should fail with ErrUnsupported, got %v", err)
	}
	if _, err := querySvc.BrowseTable(ctx, dto.BrowseTableRequest{
		ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES", Table: "ORDERS",
		FilterWhere: `COUNT(*) > 1`,
	}); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
		t.Fatalf("BrowseTable aggregate filter should fail with ErrUnsupported, got %v", err)
	}

	// Open Oracle tab session and verify SwitchTabSchema + cross-service SwitchTabDatabase block + identity facts.
	tabInfo, err := querySvc.OpenTabSession(ctx, "tab-1", saved.ID, "FREEPDB1", "SALES")
	if err != nil || !tabInfo.ReadOnly || tabInfo.CurrentDB != "FREEPDB1" || tabInfo.CurrentSchema != "SALES" ||
		tabInfo.ServerService != "freepdb1" || tabInfo.ServerPDB != "FREEPDB1" || tabInfo.TransportMode != "TCP" {
		t.Fatalf("OpenTabSession: info=%+v err=%v", tabInfo, err)
	}
	if _, err := querySvc.SwitchTabDatabase(ctx, "tab-1", "OTHER_SVC"); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("SwitchTabDatabase cross-service must fail with ErrInvalidArgument, got %v", err)
	}
	switched, err := querySvc.SwitchTabSchema(ctx, "tab-1", "APP_USER")
	if err != nil || switched.CurrentSchema != "APP_USER" || switched.ContextVersion <= tabInfo.ContextVersion {
		t.Fatalf("SwitchTabSchema: info=%+v err=%v", switched, err)
	}

	// ExecuteSQL routes through DialectOracle: handles backslash & q'...' and Execute-Once pagination!
	execResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-1",
		ConnectionID: saved.ID,
		Database:     "FREEPDB1",
		Schema:       "APP_USER",
		SQL:          `SELECT "ORDER_ID", "TOTAL" FROM "SALES"."ORDERS" WHERE "STATE" = q'[OPEN;1]' AND "NOTE" != 'a\' FETCH FIRST 50 ROWS ONLY;`,
		RunMode:      "all",
		PageSize:     2,
	})
	if err != nil || execResp.Error != nil || len(execResp.Statements) != 1 || !execResp.Statements[0].IsResultSet {
		t.Fatalf("ExecuteSQL valid Oracle SELECT failed: resp=%+v err=%v", execResp, err)
	}
	if len(execResp.Statements[0].Rows) != 2 || !execResp.Statements[0].HasMorePages {
		t.Fatalf("expected page 1 of 2 rows with HasMorePages=true: %+v", execResp.Statements[0])
	}
	page2, err := querySvc.FetchResultPage(dto.FetchResultPageRequest{
		ResultID: execResp.Statements[0].ResultID,
		Page:     2,
		PageSize: 2,
	})
	if err != nil || len(page2.Rows) != 1 || page2.Rows[0][0].Text != "3" {
		t.Fatalf("FetchResultPage page 2 failed: page=%+v err=%v", page2, err)
	}

	// Verify Execute-Once: Query was dispatched exactly once on the tab connection.
	opener.mu.Lock()
	var tabConn *fakeOracleConn
	for _, c := range opener.conns {
		if c.queryCalls.Load() > 0 {
			tabConn = c
		}
	}
	opener.mu.Unlock()
	if tabConn == nil || tabConn.queryCalls.Load() != 1 || tabConn.execCalls.Load() != 0 {
		t.Fatalf("expected exactly 1 Query and 0 Exec calls, got tabConn=%+v", tabConn)
	}

	// Multi-statement script, PL/SQL, DML, DDL, WITH FUNCTION, FOR UPDATE must ALL be rejected upfront with 0 driver calls!
	// However, RunMode="current" selects a single statement at cursor so multi-query worksheets work as expected.
	multiWorksheet := "SELECT 1 FROM DUAL;\nSELECT \"ORDER_ID\" FROM \"SALES\".\"ORDERS\";"
	curBeforeQ := tabConn.queryCalls.Load()
	curResp1, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-1",
		ConnectionID: saved.ID,
		Database:     "FREEPDB1",
		Schema:       "APP_USER",
		SQL:          multiWorksheet,
		RunMode:      "current",
		CursorOffset: 5,
	})
	if err != nil || curResp1.Error != nil || len(curResp1.Statements) != 1 || !curResp1.Statements[0].IsResultSet {
		t.Fatalf("RunMode=current on first statement failed: resp=%+v err=%v", curResp1, err)
	}
	curResp2, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-1",
		ConnectionID: saved.ID,
		Database:     "FREEPDB1",
		Schema:       "APP_USER",
		SQL:          multiWorksheet,
		RunMode:      "current",
		CursorOffset: len("SELECT 1 FROM DUAL;\nSELECT "),
	})
	if err != nil || curResp2.Error != nil || len(curResp2.Statements) != 1 || !curResp2.Statements[0].IsResultSet {
		t.Fatalf("RunMode=current on second statement failed: resp=%+v err=%v", curResp2, err)
	}
	if tabConn.queryCalls.Load() != curBeforeQ+2 {
		t.Fatalf("expected 2 Query calls for two RunMode=current executions, got delta %d", tabConn.queryCalls.Load()-curBeforeQ)
	}

	// RunMode="current" still rejects a disallowed statement at cursor with accurate 1-based editor line and 0 driver calls.
	blockedCurBeforeQ := tabConn.queryCalls.Load()
	blockedCurResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-1",
		ConnectionID: saved.ID,
		Database:     "FREEPDB1",
		Schema:       "APP_USER",
		SQL:          "SELECT 1 FROM DUAL;\nDELETE FROM orders WHERE id = 1;",
		RunMode:      "current",
		CursorOffset: len("SELECT 1 FROM DUAL;\nDELETE "),
	})
	if err != nil || blockedCurResp.Error == nil || blockedCurResp.Error.Code != dto.ErrUnsupported ||
		!strings.Contains(blockedCurResp.Error.Message, "第 2 行") {
		t.Fatalf("RunMode=current on disallowed line 2 should fail with line 2 ErrUnsupported: resp=%+v err=%v", blockedCurResp, err)
	}
	if tabConn.queryCalls.Load() != blockedCurBeforeQ {
		t.Fatal("disallowed RunMode=current dispatched to driver")
	}

	// RunMode="selection" with multiple selected statements still fails closed with 0 driver calls.
	selResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID:        "tab-1",
		ConnectionID: saved.ID,
		Database:     "FREEPDB1",
		Schema:       "APP_USER",
		SQL:          multiWorksheet,
		RunMode:      "selection",
	})
	if err != nil || selResp.Error == nil || selResp.Error.Code != dto.ErrUnsupported ||
		!strings.Contains(selResp.Error.Message, "第 2 行") {
		t.Fatalf("RunMode=selection with 2 statements should fail with line 2 ErrUnsupported: resp=%+v err=%v", selResp, err)
	}

	// Extended Oracle read-only queries (JOIN, non-recursive CTE, aggregations, GROUP BY/HAVING, CASE, arithmetic, OFFSET/FETCH)
	// pass through QueryService + TabSession cleanly!
	extendedQueries := []struct {
		name string
		sql  string
	}{
		{
			name: "join with alias and case",
			sql:  `SELECT o."ORDER_ID", oi."QTY" * oi."UNIT_PRICE" AS amt, CASE WHEN o."TOTAL" >= 100 THEN 'H' ELSE 'L' END AS tier FROM "SALES"."ORDERS" AS o INNER JOIN "SALES"."ORDER_ITEMS" oi ON o."ORDER_ID" = oi."ORDER_ID" WHERE o."STATE" IN ('OPEN', 'CLOSED') ORDER BY amt DESC OFFSET 0 ROWS FETCH NEXT 10 ROWS ONLY`,
		},
		{
			name: "non-recursive CTE with group by and having",
			sql:  `WITH lines (oid, amt) AS (SELECT o."ORDER_ID", oi."QTY" * oi."UNIT_PRICE" FROM "SALES"."ORDERS" o LEFT OUTER JOIN "SALES"."ORDER_ITEMS" oi ON o."ORDER_ID" = oi."ORDER_ID") SELECT oid, COUNT(*) AS cnt, COUNT(DISTINCT amt) AS ucnt, SUM(amt) AS total_amt, AVG(amt) AS avg_amt, MIN(amt) AS min_amt, MAX(amt) AS max_amt FROM lines GROUP BY oid HAVING SUM(amt) > 0 ORDER BY total_amt DESC`,
		},
	}
	for _, tc := range extendedQueries {
		beforeQ := tabConn.queryCalls.Load()
		extResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "tab-1", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "APP_USER",
			SQL: tc.sql, RunMode: "all",
		})
		if err != nil || extResp.Error != nil || len(extResp.Statements) != 1 || extResp.Statements[0].Error != nil || !extResp.Statements[0].IsResultSet {
			t.Fatalf("extended Oracle query %s failed: resp=%+v err=%v", tc.name, extResp, err)
		}
		if tabConn.queryCalls.Load() != beforeQ+1 {
			t.Fatalf("extended Oracle query %s expected 1 driver Query call", tc.name)
		}
	}

	blockedScripts := []struct {
		name string
		sql  string
		want string
	}{
		{"multi-statement", "SELECT 1 FROM DUAL;\nSELECT 1 FROM DUAL;", "第 2 行"},
		{"plsql block", "BEGIN\nDELETE FROM orders;\nCOMMIT;\nEND;", "PL/SQL"},
		{"with function", "WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM DUAL;", "PL/SQL"},
		{"with procedure", "WITH PROCEDURE p IS BEGIN NULL; END; SELECT 1 FROM DUAL;", "PL/SQL"},
		{"recursive cte", "WITH c AS (SELECT id FROM c) SELECT id FROM c", "递归"},
		{"cte for update", "WITH c AS (SELECT id FROM orders FOR UPDATE) SELECT id FROM c", "FOR UPDATE"},
		{"user function", "SELECT pkg.evil_fn(id) FROM orders", "函数"},
		{"sequence nextval", "SELECT seq_order_no.NEXTVAL FROM DUAL", "序列"},
		{"dblink join", "SELECT a.id FROM orders a JOIN orders@remote_db b ON a.id = b.id", "数据库链接"},
		{"delete", "\n\nDELETE FROM orders WHERE id = 1", "第 3 行"},
		{"for update", "SELECT * FROM orders FOR UPDATE", "FOR UPDATE"},
		{"set read write", "SET TRANSACTION READ WRITE", "事务控制"},
	}
	for _, tc := range blockedScripts {
		t.Run(tc.name, func(t *testing.T) {
			beforeQ := tabConn.queryCalls.Load()
			beforeE := tabConn.execCalls.Load()
			resp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
				TabID:        "tab-1",
				ConnectionID: saved.ID,
				Database:     "FREEPDB1",
				Schema:       "APP_USER",
				SQL:          tc.sql,
				RunMode:      "all",
			})
			if err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			if resp.Error == nil || resp.Error.Code != dto.ErrUnsupported {
				t.Fatalf("want ErrUnsupported for %s, got %+v", tc.name, resp.Error)
			}
			if !strings.Contains(resp.Error.Message, tc.want) {
				t.Fatalf("error message %q missing %q", resp.Error.Message, tc.want)
			}
			if tabConn.queryCalls.Load() != beforeQ || tabConn.execCalls.Load() != beforeE {
				t.Fatalf("blocked script %s dispatched to driver!", tc.name)
			}
		})
	}

	// Grid writes and cleanup must fail closed on Oracle.
	if _, err := changeSvc.PreviewGridChanges(ctx, dto.PreviewGridChangesRequest{
		ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES", Table: "ORDERS",
	}); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
		t.Fatalf("PreviewGridChanges must fail with ErrUnsupported on Oracle, got %v", err)
	}
	if _, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES",
		Tables: []string{"ORDERS"},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("PreviewCleanup must fail closed with ErrReadOnlyDenied on Oracle, got %v", err)
	}
	if _, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionDrop,
		ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES",
		Objects: []dto.ObjectRef{
			{Kind: dto.ObjectMatView, Name: "MV_ORDER_SUMMARY"},
			{Kind: dto.ObjectSequence, Name: "SEQ_ORDER_NO"},
		},
	}); !errors.As(err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("PreviewCleanup DROP matview/sequence must fail closed with ErrReadOnlyDenied on Oracle, got %v", err)
	}

	// ForceAbortSession isolates tab-1 without disturbing sibling tab-2.
	if _, err := querySvc.OpenTabSession(ctx, "tab-2", saved.ID, "FREEPDB1", "SALES"); err != nil {
		t.Fatalf("open sibling tab-2: %v", err)
	}
	opener.mu.Lock()
	sibConn := opener.conns[len(opener.conns)-1]
	opener.mu.Unlock()
	tabConn.mu.Lock()
	tabConn.blockNextCh = make(chan struct{}, 1)
	tabConn.unblockCh = make(chan struct{})
	tabConn.mu.Unlock()

	type execResult struct {
		resp *dto.ExecuteSQLResponse
		err  error
	}
	doneExec := make(chan execResult, 1)
	go func() {
		r, execErr := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "tab-1", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "APP_USER",
			SQL: "SELECT 1 FROM DUAL", RunMode: "all",
		})
		doneExec <- execResult{resp: r, err: execErr}
	}()
	select {
	case <-tabConn.blockNextCh:
	case early := <-doneExec:
		t.Fatalf("tab-1 ExecuteSQL finished before reaching driver: resp=%+v err=%v", early.resp, early.err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tab-1 ExecuteSQL to dispatch")
	}
	abortedInfo := querySvc.ForceAbortSession("tab-1")
	if abortedInfo.SessionState != dto.SessionLost || abortedInfo.SessionEpoch <= switched.SessionEpoch {
		t.Fatalf("ForceAbortSession did not transition tab-1 to SessionLost: %+v", abortedInfo)
	}
	select {
	case <-doneExec:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tab-1 ExecuteSQL to return after ForceAbortSession")
	}

	// CancelExecution on Oracle (no ExecutionCanceler) atomically interrupts the exact execID,
	// closes the wire immediately, transitions tab-3 to SessionLost, and ignores stale execIDs on sibling tab-2.
	t3Info, err := querySvc.OpenTabSession(ctx, "tab-3", saved.ID, "FREEPDB1", "SALES")
	if err != nil {
		t.Fatalf("open tab-3: %v", err)
	}
	opener.mu.Lock()
	t3Conn := opener.conns[len(opener.conns)-1]
	opener.mu.Unlock()
	t3Conn.mu.Lock()
	t3Conn.blockNextCh = make(chan struct{}, 1)
	t3Conn.unblockCh = make(chan struct{})
	t3Conn.mu.Unlock()

	t3Done := make(chan execResult, 1)
	go func() {
		r, execErr := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "tab-3", ExecID: "ora-exec-1", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES",
			SQL: "SELECT 1 FROM DUAL", RunMode: "all",
		})
		t3Done <- execResult{resp: r, err: execErr}
	}()
	select {
	case <-t3Conn.blockNextCh:
	case early := <-t3Done:
		t.Fatalf("tab-3 ExecuteSQL finished before reaching driver: resp=%+v err=%v", early.resp, early.err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tab-3 ExecuteSQL to dispatch")
	}

	// Stale execID must be ignored as noop without cutting tab-3!
	staleCancel := querySvc.CancelExecution(ctx, "tab-3", "stale-exec-id")
	if staleCancel.Status != "noop" || t3Conn.closed.Load() {
		t.Fatalf("stale execID cancel must be noop without closing conn: %+v", staleCancel)
	}
	// Matching execID immediately closes physical connection and transitions tab-3 to SessionLost.
	liveCancel := querySvc.CancelExecution(ctx, "tab-3", "ora-exec-1")
	if liveCancel.Status != "session_lost" || liveCancel.SessionState != dto.SessionLost ||
		liveCancel.SessionEpoch <= t3Info.SessionEpoch || !t3Conn.closed.Load() {
		t.Fatalf("matching execID cancel must immediately interrupt and mark SessionLost: %+v", liveCancel)
	}
	select {
	case <-t3Done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tab-3 ExecuteSQL to return after CancelExecution")
	}

	// Reconnect tab-3 onto a fresh physical connection; ExecuteStatementForConnGen bound to the
	// retired physical connection generation must refuse to dispatch onto the replacement connection.
	t3TSBefore, ok := mgr.GetTabSession("tab-3")
	if !ok {
		t.Fatal("expected tab-3 session to exist before reconnect")
	}
	retiredConnGen := t3TSBefore.ConnGen()
	t3Reconn, err := querySvc.ReconnectTabSession(ctx, "tab-3", "FREEPDB1", "SALES")
	if err != nil || t3Reconn.SessionState != dto.SessionAliveIdle || t3Reconn.SessionEpoch <= liveCancel.SessionEpoch {
		t.Fatalf("ReconnectTabSession on tab-3 failed: info=%+v err=%v", t3Reconn, err)
	}
	opener.mu.Lock()
	t3ReplacementConn := opener.conns[len(opener.conns)-1]
	opener.mu.Unlock()
	if t3TS, ok := mgr.GetTabSession("tab-3"); !ok {
		t.Fatal("expected tab-3 session to exist after reconnect")
	} else {
		staleOut := t3TS.ExecuteStatementForConnGen(ctx, "ora-exec-1", retiredConnGen, sqlsplit.Statement{
			Text: "SELECT 1 FROM DUAL", Kind: sqlsplit.KindQuery, ReturnsRows: true, StartLine: 1,
		}, nil)
		if staleOut.Error == nil || staleOut.Error.Code != dto.ErrSessionLost || t3ReplacementConn.queryCalls.Load() != 0 {
			t.Fatalf("retired batch connGen must not dispatch onto replacement conn: out=%+v calls=%d", staleOut, t3ReplacementConn.queryCalls.Load())
		}
	}

	// Sibling tab-2 still executes cleanly; a late CancelExecution returning noop after completion
	// must NOT leave cancelSent behind or retire the reusable connection.
	sibResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-2", ExecID: "sib-done-1", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES",
		SQL: "SELECT 1 FROM DUAL", RunMode: "all",
	})
	if err != nil || sibResp.Error != nil || len(sibResp.Statements) != 1 || !sibResp.Statements[0].IsResultSet {
		t.Fatalf("sibling tab-2 affected by tab-1 ForceAbort: resp=%+v err=%v", sibResp, err)
	}
	lateNoop := querySvc.CancelExecution(ctx, "tab-2", "sib-done-1")
	if lateNoop.Status != "noop" || lateNoop.SessionState != dto.SessionAliveIdle || sibConn.closed.Load() {
		t.Fatalf("late CancelExecution on finished Oracle exec must be noop keeping session alive: %+v", lateNoop)
	}
	sibResp2, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-2", ExecID: "sib-done-2", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES",
		SQL: "SELECT 1 FROM DUAL", RunMode: "all",
	})
	if err != nil || sibResp2.Error != nil || len(sibResp2.Statements) != 1 || !sibResp2.Statements[0].IsResultSet || sibConn.closed.Load() {
		t.Fatalf("sibling tab-2 connection must remain reusable after noop cancel: resp=%+v err=%v", sibResp2, err)
	}

	// If stream.Close() fails after rows finalize (e.g. Oracle read-only rollback drops session),
	// ExecuteSQL must surface ErrSessionLost with no ResultID AND immediately release the snapshot.
	sibConn.mu.Lock()
	sibConn.nextCloseErr = dto.NewAppError(dto.ErrSessionLost, "rollback lost session", "")
	sibConn.mu.Unlock()
	lostResp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
		TabID: "tab-2", ConnectionID: saved.ID, Database: "FREEPDB1", Schema: "SALES",
		SQL: "SELECT 1 FROM DUAL", RunMode: "all",
	})
	if err != nil || len(lostResp.Statements) != 1 || lostResp.Statements[0].Error == nil ||
		lostResp.Statements[0].Error.Code != dto.ErrSessionLost || lostResp.Statements[0].ResultID != "" {
		t.Fatalf("expected ErrSessionLost without ResultID when stream.Close fails: resp=%+v err=%v", lostResp, err)
	}
	if leaked := resMgr.ReleaseByTab("tab-2"); leaked != 0 {
		t.Fatalf("finalized snapshot leaked after stream.Close failure: %d remaining", leaked)
	}

	// Writable opt-in (ReadOnly: false) persists on Oracle while free-form SQL Editor remains restricted read-only.
	writable, err := connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:           "Oracle Writable Opt-In",
		Driver:         dto.EngineOracle,
		EnvColor:       "blue",
		ReadOnly:       false,
		Params:         dto.ConnectionParams{Host: "127.0.0.1", Port: 1521, Username: "app_user", DefaultDatabase: "FREEPDB1"},
		Password:       "fixture-pass",
		UpdatePassword: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection(writable): %v", err)
	}
	if writable.ReadOnly {
		t.Fatal("explicit Oracle ReadOnly=false opt-in must be preserved")
	}
	rwSnap, err := connSvc.InspectTargetSnapshot(ctx, writable.ID, "FREEPDB1", "SALES")
	if err != nil || rwSnap.Snapshot.ReadOnly {
		t.Fatalf("InspectTargetSnapshot(writable): snap=%+v err=%v", rwSnap, err)
	}
	rwCleanupPrev, err := schemaSvc.PreviewCleanup(ctx, dto.CleanupPreviewRequest{
		Action:       dto.CleanupActionTruncate,
		ConnectionID: writable.ID,
		Database:     "FREEPDB1",
		Schema:       "SALES",
		Tables:       []string{"ORDERS"},
	})
	if err != nil || rwCleanupPrev.PlanAtomicity != dto.AtomicitySingleStmt ||
		len(rwCleanupPrev.Steps) != 1 || rwCleanupPrev.Steps[0].SQL != `TRUNCATE TABLE "SALES"."ORDERS"` {
		t.Fatalf("PreviewCleanup(writable Oracle) failed: prev=%+v err=%v", rwCleanupPrev, err)
	}
	rwTab, err := querySvc.OpenTabSession(ctx, "rw-tab", writable.ID, "FREEPDB1", "SALES")
	if err != nil || !rwTab.ReadOnly {
		t.Fatalf("OpenTabSession(writable) must keep SQL workbench tab read-only: info=%+v err=%v", rwTab, err)
	}
	for _, blockedSQL := range []string{
		`DELETE FROM "SALES"."ORDERS"`,
		`UPDATE "SALES"."ORDERS" SET "TOTAL" = 0`,
		`DROP TABLE "SALES"."ORDERS"`,
		`BEGIN NULL; END;`,
	} {
		resp, err := querySvc.ExecuteSQL(ctx, dto.ExecuteSQLRequest{
			TabID: "rw-tab", ConnectionID: writable.ID, Database: "FREEPDB1", Schema: "SALES",
			SQL: blockedSQL, RunMode: "all",
		})
		if err != nil || resp.Error == nil || resp.Error.Code != dto.ErrUnsupported {
			t.Fatalf("SQL editor must remain restricted read-only even on writable Oracle profile for %q: resp=%+v err=%v", blockedSQL, resp, err)
		}
	}
}
