package service_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"hesper/internal/binding"
	"hesper/internal/driver"
	"hesper/internal/driver/fake"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/resultbuf"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type schemaDiffTestStack struct {
	connSvc           *service.ConnectionService
	schemaDiffSvc     *service.SchemaDiffService
	schemaDiffBinding *binding.SchemaDiffBinding
	sessMgr           *session.Manager
	fakeOpener        *fake.Opener
	tmpDir            string
}

func newSchemaDiffTestStack(t *testing.T, fb fake.FaultBehavior) *schemaDiffTestStack {
	t.Helper()
	dir := t.TempDir()
	localDB, err := repository.OpenLocalDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatalf("open local app.db: %v", err)
	}
	t.Cleanup(func() { _ = localDB.Close() })

	fakeOp := fake.NewOpener(fb)
	reg := driver.NewRegistry()
	reg.Register(fakeOp)
	reg.Register(sqlitedrv.NewOpener())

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

	sdSvc := service.NewSchemaDiffService(sessMgr)
	sdSvc.SetTargetSnapshotInspector(connSvc.InspectTargetSnapshot)
	sdSvc.SetSSHSecretPreparer(connSvc.PrepareRuntimeSSHCredential)

	return &schemaDiffTestStack{
		connSvc:           connSvc,
		schemaDiffSvc:     sdSvc,
		schemaDiffBinding: binding.NewSchemaDiffBinding(sdSvc),
		sessMgr:           sessMgr,
		fakeOpener:        fakeOp,
		tmpDir:            dir,
	}
}

func seedSQLiteFile(t *testing.T, path string, ddl string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", path, err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("seed sqlite %s: %v", path, err)
	}
}

func TestSchemaDiffService_ValidationGuards(t *testing.T) {
	ctx := context.Background()
	st := newSchemaDiffTestStack(t, fake.FaultBehavior{})

	pgConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-conn",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "postgres", DefaultDatabase: "app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	oraConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "ora-conn",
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

	assertErrCode := func(t *testing.T, err error, want dto.ErrorCode) {
		t.Helper()
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != want {
			t.Fatalf("expected error code %s, got: %v", want, err)
		}
	}

	t.Run("EmptyConnectionIDs", func(t *testing.T) {
		_, err := st.schemaDiffBinding.CompareSchemas(ctx, dto.SchemaDiffRequest{})
		assertErrCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("MissingConnectionID", func(t *testing.T) {
		_, err := st.schemaDiffBinding.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: "non-existent-id",
			TargetConnectionID: pgConn.ID,
			TargetDatabase:     "app",
			TargetSchema:       "public",
		})
		assertErrCode(t, err, dto.ErrNotFound)
	})

	t.Run("EmptyPostgresSourceSchemaRejected", func(t *testing.T) {
		_, err := st.schemaDiffBinding.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: pgConn.ID,
			SourceDatabase:     "app",
			SourceSchema:       "",
			TargetConnectionID: pgConn.ID,
			TargetDatabase:     "app",
			TargetSchema:       "public",
		})
		assertErrCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("EmptyOracleTargetSchemaRejected", func(t *testing.T) {
		_, err := st.schemaDiffBinding.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: oraConn.ID,
			SourceDatabase:     "FREEPDB1",
			SourceSchema:       "HESPER_OWNER",
			TargetConnectionID: oraConn.ID,
			TargetDatabase:     "FREEPDB1",
			TargetSchema:       "",
		})
		assertErrCode(t, err, dto.ErrInvalidArgument)
	})

	t.Run("EmptyMySQLDatabaseRejected", func(t *testing.T) {
		_, err := st.schemaDiffBinding.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: mysqlNoDB.ID,
			SourceDatabase:     "",
			TargetConnectionID: mysqlNoDB.ID,
			TargetDatabase:     "db2",
		})
		assertErrCode(t, err, dto.ErrInvalidArgument)
	})
}

func TestSchemaDiffService_ReadOnlyAllowedAndUnsupportedReported(t *testing.T) {
	ctx := context.Background()
	st := newSchemaDiffTestStack(t, fake.FaultBehavior{})

	srcPath := filepath.Join(st.tmpDir, "ro_src.db")
	dstPath := filepath.Join(st.tmpDir, "ro_dst.db")
	seedSQLiteFile(t, srcPath, `
		CREATE TABLE same_tbl (id INTEGER PRIMARY KEY, label TEXT NOT NULL);
		CREATE TABLE mod_tbl (id INTEGER PRIMARY KEY, price REAL NOT NULL DEFAULT 0, sku TEXT);
		CREATE TABLE src_only (id INTEGER PRIMARY KEY, body TEXT);
		CREATE VIRTUAL TABLE docs_fts USING fts5(title, body);
	`)
	seedSQLiteFile(t, dstPath, `
		CREATE TABLE same_tbl (id INTEGER PRIMARY KEY, label TEXT NOT NULL);
		CREATE TABLE mod_tbl (id INTEGER PRIMARY KEY, price INTEGER);
		CREATE TABLE dst_only (id INTEGER PRIMARY KEY, note TEXT);
	`)

	srcConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "sqlite-ro-src",
		Driver:   dto.EngineSQLite,
		ReadOnly: true,
		Params:   dto.ConnectionParams{FilePath: srcPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	dstConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:     "sqlite-ro-dst",
		Driver:   dto.EngineSQLite,
		ReadOnly: true,
		Params:   dto.ConnectionParams{FilePath: dstPath},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.schemaDiffBinding.CompareSchemas(ctx, dto.SchemaDiffRequest{
		SourceConnectionID: srcConn.ID,
		SourceDatabase:     "main",
		TargetConnectionID: dstConn.ID,
		TargetDatabase:     "main",
		Tables:             []string{"same_tbl", "mod_tbl", "src_only", "dst_only", "docs_fts"},
	})
	if err != nil {
		t.Fatalf("CompareSchemas on read-only connections must succeed: %v", err)
	}
	if !res.SameEngine || res.SourceEngine != dto.EngineSQLite || res.TargetEngine != dto.EngineSQLite {
		t.Fatalf("unexpected engines: %+v", res)
	}
	if res.Summary.Identical != 1 || res.Summary.Modified != 1 || res.Summary.OnlyInSource != 1 || res.Summary.OnlyInTarget != 1 || res.Summary.Unsupported != 1 {
		t.Fatalf("unexpected 5-status summary: %+v (tables=%+v)", res.Summary, res.Tables)
	}
	if !strings.Contains(res.SyncSQL, `CREATE TABLE "main"."src_only"`) {
		t.Fatalf("expected CREATE TABLE preview even on ReadOnly connections, got:\n%s", res.SyncSQL)
	}
	if !strings.Contains(res.SyncSQL, `-- DROP TABLE IF EXISTS "main"."dst_only";`) {
		t.Fatalf("expected commented DROP safety note, got:\n%s", res.SyncSQL)
	}
}

func TestSchemaDiffService_SingleTablePairAndCrossEngineAndCancel(t *testing.T) {
	ctx := context.Background()
	st := newSchemaDiffTestStack(t, fake.FaultBehavior{
		DetectedType: dto.EnginePostgres,
		DesignSpecs: map[string]*dto.TableDesignSpec{
			"public.orders": {
				Database: "pgdb",
				Schema:   "public",
				Table:    "orders",
				Dialect:  dto.EnginePostgres,
				Columns: []dto.DesignerColumn{
					{Name: "id", DataType: "BIGINT", PrimaryKey: true},
					{Name: "amount", DataType: "NUMERIC(10,2)", Nullable: false},
				},
			},
		},
	})

	sqPath := filepath.Join(st.tmpDir, "pair.db")
	seedSQLiteFile(t, sqPath, `
		CREATE TABLE orders_v1 (id INTEGER PRIMARY KEY, amount REAL);
		CREATE TABLE orders_v2 (id INTEGER PRIMARY KEY, amount REAL NOT NULL DEFAULT 0, tag TEXT);
	`)
	sqConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "sq-pair",
		Driver: dto.EngineSQLite,
		Params: dto.ConnectionParams{FilePath: sqPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	fakePGConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "fake-pg",
		Driver: dto.EngineFake,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "pgdb"},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("SinglePairDifferentNamesSameConn", func(t *testing.T) {
		res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: sqConn.ID,
			SourceDatabase:     "main",
			SourceTable:        "orders_v2",
			TargetConnectionID: sqConn.ID,
			TargetDatabase:     "main",
			TargetTable:        "orders_v1",
		})
		if err != nil {
			t.Fatalf("single pair CompareSchemas: %v", err)
		}
		if len(res.Tables) != 1 || res.Tables[0].Status != dto.SchemaDiffStatusModified {
			t.Fatalf("unexpected single pair result: %+v", res.Tables)
		}
		if res.Tables[0].SourceTable != "orders_v2" || res.Tables[0].TargetTable != "orders_v1" {
			t.Fatalf("unexpected pair table names: %+v", res.Tables[0])
		}
	})

	t.Run("SinglePairMissingBothReturnsNotFound", func(t *testing.T) {
		_, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: sqConn.ID,
			SourceDatabase:     "main",
			SourceTable:        "no_such_src",
			TargetConnectionID: sqConn.ID,
			TargetDatabase:     "main",
			TargetTable:        "no_such_dst",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrNotFound {
			t.Fatalf("expected ErrNotFound when both single-pair tables missing, got: %v", err)
		}
	})

	t.Run("CrossEngineFakePGVsSQLite", func(t *testing.T) {
		res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: fakePGConn.ID,
			SourceDatabase:     "pgdb",
			SourceSchema:       "public",
			SourceTable:        "orders",
			TargetConnectionID: sqConn.ID,
			TargetDatabase:     "main",
			TargetTable:        "orders_v1",
		})
		if err != nil {
			t.Fatalf("cross-engine CompareSchemas: %v", err)
		}
		if res.SameEngine || res.SyncSQL != "" {
			t.Fatalf("expected SameEngine=false and empty SyncSQL, got same=%v sql=%q", res.SameEngine, res.SyncSQL)
		}
		if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "跨引擎") {
			t.Fatalf("expected cross-engine warning, got: %v", res.Warnings)
		}
	})

	t.Run("CanceledContextAbortsCleanly", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := st.schemaDiffSvc.CompareSchemas(cctx, dto.SchemaDiffRequest{
			SourceConnectionID: sqConn.ID,
			SourceDatabase:     "main",
			TargetConnectionID: sqConn.ID,
			TargetDatabase:     "main",
		})
		if err == nil {
			t.Fatalf("expected error on canceled context")
		}
	})

	t.Run("TargetErrorPreservedOverSiblingCancel", func(t *testing.T) {
		errStack := newSchemaDiffTestStack(t, fake.FaultBehavior{
			DetectedType:     dto.EnginePostgres,
			DesignInspectErr: dto.NewAppError(dto.ErrAuthFailed, "target auth denied", ""),
		})
		sqSrcPath := filepath.Join(errStack.tmpDir, "src_ok.db")
		seedSQLiteFile(t, sqSrcPath, `CREATE TABLE items (id INTEGER PRIMARY KEY)`)
		srcOK, err := errStack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-src-ok",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: sqSrcPath},
		})
		if err != nil {
			t.Fatal(err)
		}
		dstErr, err := errStack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-dst-err",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "pgdb"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = errStack.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: srcOK.ID,
			SourceDatabase:     "main",
			SourceTable:        "items",
			TargetConnectionID: dstErr.ID,
			TargetDatabase:     "pgdb",
			TargetSchema:       "public",
			TargetTable:        "items",
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrAuthFailed {
			t.Fatalf("expected target ErrAuthFailed preserved, got: %v", err)
		}
	})

	t.Run("DistinctWhitespaceBearingTableNamesPreserved", func(t *testing.T) {
		wsPath := filepath.Join(st.tmpDir, "ws_names.db")
		seedSQLiteFile(t, wsPath, `
			CREATE TABLE "padded" (id INTEGER PRIMARY KEY);
			CREATE TABLE "padded " (id INTEGER PRIMARY KEY, extra TEXT);
		`)
		wsConn, err := st.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-ws-names",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: wsPath},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := st.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: wsConn.ID,
			SourceDatabase:     "main",
			TargetConnectionID: wsConn.ID,
			TargetDatabase:     "main",
		})
		if err != nil {
			t.Fatalf("CompareSchemas on distinct whitespace-bearing table names failed: %v", err)
		}
		if res.Summary.TotalTables != 2 || res.Summary.Identical != 2 {
			t.Fatalf(`expected both "padded" and "padded " preserved distinctly as identical, got summary=%+v tables=%+v`, res.Summary, res.Tables)
		}
	})

	t.Run("WhitespaceOnlyTableNamePreservedVerbatim", func(t *testing.T) {
		wsStack := newSchemaDiffTestStack(t, fake.FaultBehavior{
			DetectedType: dto.EnginePostgres,
			DesignSpecs: map[string]*dto.TableDesignSpec{
				"public. ": {
					Database: "pgdb",
					Schema:   "public",
					Table:    " ",
					Dialect:  dto.EnginePostgres,
					Columns:  []dto.DesignerColumn{{Name: "id", DataType: "BIGINT", PrimaryKey: true}},
				},
			},
		})
		pgConn, err := wsStack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "fake-pg-ws",
			Driver: dto.EngineFake,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, Username: "pg", DefaultDatabase: "pgdb"},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Single-pair mode MUST preserve " " verbatim instead of trimming to empty and falling back to full schema list!
		res, err := wsStack.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: pgConn.ID,
			SourceDatabase:     "pgdb",
			SourceSchema:       "public",
			SourceTable:        " ",
			TargetConnectionID: pgConn.ID,
			TargetDatabase:     "pgdb",
			TargetSchema:       "public",
			TargetTable:        " ",
		})
		if err != nil {
			t.Fatalf(`CompareSchemas single-pair on whitespace-only table " " failed: %v`, err)
		}
		if len(res.Tables) != 1 || res.Tables[0].TableName != " " || res.Tables[0].Status != dto.SchemaDiffStatusIdentical {
			t.Fatalf(`expected single-pair table " " identical, got: %+v`, res.Tables)
		}

		// Schema-level filterTableNames MUST NOT strip or skip " " when filtering discovered tables!
		sqWSPath := filepath.Join(wsStack.tmpDir, "ws_only.db")
		seedSQLiteFile(t, sqWSPath, `CREATE TABLE " " (id INTEGER PRIMARY KEY); CREATE TABLE other (id INTEGER PRIMARY KEY);`)
		sqWSConn, err := wsStack.connSvc.SaveConnection(ctx, dto.SaveConnectionRequest{
			Name:   "sq-ws-only",
			Driver: dto.EngineSQLite,
			Params: dto.ConnectionParams{FilePath: sqWSPath},
		})
		if err != nil {
			t.Fatal(err)
		}
		// SQLite InspectTableDesign itself rejects TrimSpace(table)=="", so receiving ErrInvalidArgument
		// (rather than silently returning 0 tables) proves filterTableNames preserved " " verbatim!
		_, err = wsStack.schemaDiffSvc.CompareSchemas(ctx, dto.SchemaDiffRequest{
			SourceConnectionID: sqWSConn.ID,
			SourceDatabase:     "main",
			TargetConnectionID: sqWSConn.ID,
			TargetDatabase:     "main",
			Tables:             []string{" "},
		})
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf(`expected filterTableNames to preserve " " and forward it to InspectTableDesign, got err=%v`, err)
		}
	})
}
