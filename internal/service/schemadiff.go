package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/schemadiff"
	"hesper/internal/session"
)

const (
	schemaDiffWorkersSingleSide = 3
	schemaDiffWorkersDualSide   = 2
)

// SchemaDiffService orchestrates read-only 5-engine structural schema comparisons over Track A
// metadata connections (MetaInspector + TableDesignInspector) and delegates diffing and preview-only
// Sync SQL generation to internal/schemadiff. It works on both read-only and writable connections
// and never mutates either database.
type SchemaDiffService struct {
	sessMgr          *session.Manager
	inspectSnapshot  func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)
	prepareSSHSecret func(ctx context.Context, connID string, carrier *runtimeSSHSecret)
}

func NewSchemaDiffService(sessMgr *session.Manager) *SchemaDiffService {
	return &SchemaDiffService{sessMgr: sessMgr}
}

// SetTargetSnapshotInspector wires ConnectionService.InspectTargetSnapshot so SchemaDiffService
// validates connection metadata, engine rules, and read-only status cleanly before dialing.
func (s *SchemaDiffService) SetTargetSnapshotInspector(fn func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)) {
	s.inspectSnapshot = fn
}

// SetSSHSecretPreparer wires ConnectionService.PrepareRuntimeSSHCredential for SSH-tunneled connections.
func (s *SchemaDiffService) SetSSHSecretPreparer(fn func(ctx context.Context, connID string, carrier *runtimeSSHSecret)) {
	s.prepareSSHSecret = fn
}

type resolvedDiffEndpoint struct {
	side          string // "source" | "target"
	connID        string
	connName      string
	engine        dto.EngineType
	database      string
	schema        string
	table         string
	readOnly      bool
	snapshot      dto.OperationTargetSnapshot
	configVersion uint64
}

type sideInspectionResult struct {
	engine      dto.EngineType
	specs       []*dto.TableDesignSpec
	unsupported []schemadiff.UnsupportedTable
	notFound    bool // single-pair mode: target table returned ErrNotFound
}

// CompareSchemas performs a strictly read-only structural comparison between source and target
// databases/schemas (or a single table pair when SourceTable/TargetTable are specified).
func (s *SchemaDiffService) CompareSchemas(ctx context.Context, req dto.SchemaDiffRequest) (*dto.SchemaDiffResult, error) {
	startedAt := time.Now()

	srcConnID := strings.TrimSpace(req.SourceConnectionID)
	dstConnID := strings.TrimSpace(req.TargetConnectionID)
	if srcConnID == "" || dstConnID == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "源连接 ID 与目标连接 ID 不能为空", "")
	}

	srcTable := req.SourceTable
	if strings.TrimSpace(srcTable) == "" {
		srcTable = ""
	}
	dstTable := req.TargetTable
	if strings.TrimSpace(dstTable) == "" {
		dstTable = ""
	}
	singlePair := srcTable != "" || dstTable != ""
	if singlePair {
		if srcTable == "" {
			srcTable = dstTable
		}
		if dstTable == "" {
			dstTable = srcTable
		}
	}

	srcEp, err := s.resolveEndpoint(ctx, "source", srcConnID, strings.TrimSpace(req.SourceDatabase), strings.TrimSpace(req.SourceSchema), srcTable)
	if err != nil {
		return nil, err
	}
	dstEp, err := s.resolveEndpoint(ctx, "target", dstConnID, strings.TrimSpace(req.TargetDatabase), strings.TrimSpace(req.TargetSchema), dstTable)
	if err != nil {
		return nil, err
	}

	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, srcEp.connID, nil)
		if dstEp.connID != srcEp.connID {
			s.prepareSSHSecret(ctx, dstEp.connID, nil)
		}
	}

	var srcRes, dstRes sideInspectionResult
	if srcEp.connID != dstEp.connID {
		// Different connections: inspect source and target concurrently with bounded per-side workers.
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var (
			wg        sync.WaitGroup
			errMu     sync.Mutex
			firstErr  error
			firstSide string
		)
		recordSideErr := func(side string, e error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = e
				firstSide = side
				cancel()
			}
			errMu.Unlock()
		}

		wg.Add(2)
		go func() {
			defer wg.Done()
			r, e := s.inspectSide(runCtx, srcEp, singlePair, req.Tables, schemaDiffWorkersDualSide)
			if e != nil {
				recordSideErr("source", e)
				return
			}
			srcRes = r
		}()
		go func() {
			defer wg.Done()
			r, e := s.inspectSide(runCtx, dstEp, singlePair, req.Tables, schemaDiffWorkersDualSide)
			if e != nil {
				recordSideErr("target", e)
				return
			}
			dstRes = r
		}()
		wg.Wait()
		if firstErr != nil {
			if firstSide == "target" {
				return nil, wrapErr(firstErr, dto.ErrInternal, "探测目标库表结构失败")
			}
			return nil, wrapErr(firstErr, dto.ErrInternal, "探测源库表结构失败")
		}
	} else {
		// Same connection: run sequentially so Track A metaPool slots are never contended across sides.
		r1, e1 := s.inspectSide(ctx, srcEp, singlePair, req.Tables, schemaDiffWorkersSingleSide)
		if e1 != nil {
			return nil, wrapErr(e1, dto.ErrInternal, "探测源库表结构失败")
		}
		srcRes = r1

		r2, e2 := s.inspectSide(ctx, dstEp, singlePair, req.Tables, schemaDiffWorkersSingleSide)
		if e2 != nil {
			return nil, wrapErr(e2, dto.ErrInternal, "探测目标库表结构失败")
		}
		dstRes = r2
	}

	if singlePair && srcRes.notFound && dstRes.notFound {
		return nil, dto.NewAppError(
			dto.ErrNotFound,
			fmt.Sprintf("源表 %s 与目标表 %s 均不存在或不可见", srcEp.table, dstEp.table),
			"",
		)
	}

	srcEngine := srcRes.engine
	if srcEngine == "" {
		srcEngine = srcEp.engine
	}
	dstEngine := dstRes.engine
	if dstEngine == "" {
		dstEngine = dstEp.engine
	}

	combinedUnsupported := make([]schemadiff.UnsupportedTable, 0, len(srcRes.unsupported)+len(dstRes.unsupported))
	combinedUnsupported = append(combinedUnsupported, srcRes.unsupported...)
	combinedUnsupported = append(combinedUnsupported, dstRes.unsupported...)

	res := schemadiff.Compare(schemadiff.CompareInput{
		SourceEngine:   srcEngine,
		TargetEngine:   dstEngine,
		SourceLabel:    formatDiffEndpointLabel(srcEp),
		TargetLabel:    formatDiffEndpointLabel(dstEp),
		SourceDatabase: srcEp.database,
		SourceSchema:   srcEp.schema,
		TargetDatabase: dstEp.database,
		TargetSchema:   dstEp.schema,
		SourceTables:   srcRes.specs,
		TargetTables:   dstRes.specs,
		Unsupported:    combinedUnsupported,
		SinglePairMode: singlePair,
		TargetSnapshot: dstEp.snapshot,
		TargetReadOnly: dstEp.readOnly,
	})
	res.DurationMs = time.Since(startedAt).Milliseconds()
	return res, nil
}

func (s *SchemaDiffService) resolveEndpoint(
	ctx context.Context,
	side, connID, rawDB, rawSchema, table string,
) (resolvedDiffEndpoint, error) {
	sideLabel := "源"
	if side == "target" {
		sideLabel = "目标"
	}

	ep := resolvedDiffEndpoint{
		side:     side,
		connID:   connID,
		connName: connID,
		database: rawDB,
		schema:   rawSchema,
		table:    table,
	}

	if s.inspectSnapshot != nil {
		info, err := s.inspectSnapshot(ctx, connID, rawDB, rawSchema)
		if err != nil {
			return resolvedDiffEndpoint{}, asAppError(err, dto.ErrInternal, fmt.Sprintf("读取%s连接配置失败", sideLabel))
		}
		ep.connName = strings.TrimSpace(info.ConnectionName)
		if ep.connName == "" {
			ep.connName = connID
		}
		ep.engine = info.EffectiveDialect
		if ep.engine == "" {
			ep.engine = info.Snapshot.Engine
		}
		ep.database = info.Snapshot.Database
		ep.readOnly = info.Snapshot.ReadOnly
		ep.snapshot = info.Snapshot
		ep.configVersion = info.Snapshot.ConfigVersion

		// Validate explicit schema requirement for PostgreSQL and Oracle BEFORE applying any fallback.
		if ep.engine == dto.EnginePostgres || ep.engine == dto.EngineOracle ||
			info.Snapshot.Engine == dto.EnginePostgres || info.Snapshot.Engine == dto.EngineOracle {
			if strings.TrimSpace(rawSchema) == "" {
				return resolvedDiffEndpoint{}, dto.NewAppError(
					dto.ErrInvalidArgument,
					fmt.Sprintf("PostgreSQL / Oracle 结构对比必须指定%s Schema", sideLabel),
					"",
				)
			}
			ep.schema = strings.TrimSpace(rawSchema)
		} else {
			ep.schema = strings.TrimSpace(rawSchema)
		}

		// Validate SQLite database name (only main is valid for standard SQLite files).
		if ep.engine == dto.EngineSQLite || info.Snapshot.Engine == dto.EngineSQLite {
			if dbErr := validateSQLiteCleanupDB(rawDB); dbErr != nil {
				return resolvedDiffEndpoint{}, dbErr
			}
			if ep.database == "" {
				ep.database = "main"
			}
		}

		// Validate MySQL / MariaDB database name is non-empty.
		if (ep.engine == dto.EngineMySQL || ep.engine == dto.EngineMariaDB) && strings.TrimSpace(ep.database) == "" {
			return resolvedDiffEndpoint{}, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("MySQL / MariaDB 结构对比必须指定%s数据库名称", sideLabel),
				"",
			)
		}
	}

	return ep, nil
}

func (s *SchemaDiffService) inspectSide(
	ctx context.Context,
	ep resolvedDiffEndpoint,
	singlePair bool,
	tableFilter []string,
	maxWorkers int,
) (sideInspectionResult, error) {
	reqCtx := ctx
	if ep.configVersion > 0 {
		reqCtx = withExpectedConfigVersion(reqCtx, ep.configVersion)
	}

	if singlePair {
		return s.inspectSingleTable(reqCtx, ep)
	}

	// Step 1: Discover tables and authoritative server dialect on Track A.
	var detectedEngine dto.EngineType
	var tableNames []string
	err := s.sessMgr.WithMetaConn(reqCtx, ep.connID, ep.database, func(conn driver.Conn) error {
		detectedEngine = resolveLiveEngine(reqCtx, conn, ep.engine)

		// Guard empty schema for live-detected PG/Oracle even if inspectSnapshot was not wired.
		if (detectedEngine == dto.EnginePostgres || detectedEngine == dto.EngineOracle) && strings.TrimSpace(ep.schema) == "" {
			return dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL / Oracle 结构对比必须指定 Schema", "")
		}

		if _, ok := conn.(driver.TableDesignInspector); !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持结构对比表探测", string(detectedEngine))
		}
		metaInsp, ok := conn.(driver.MetaInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持表列表浏览", string(detectedEngine))
		}

		summaries, lerr := metaInsp.ListTables(reqCtx, ep.database, ep.schema)
		if lerr != nil {
			return lerr
		}
		tableNames = filterTableNames(detectedEngine, summaries, tableFilter)
		return nil
	})
	if err != nil {
		return sideInspectionResult{}, err
	}

	out := sideInspectionResult{
		engine: detectedEngine,
		specs:  make([]*dto.TableDesignSpec, 0, len(tableNames)),
	}
	if len(tableNames) == 0 {
		return out, nil
	}

	if maxWorkers < 1 {
		maxWorkers = 1
	}
	if maxWorkers > len(tableNames) {
		maxWorkers = len(tableNames)
	}

	workCtx, cancel := context.WithCancel(reqCtx)
	defer cancel()

	type inspectSlot struct {
		spec        *dto.TableDesignSpec
		unsupported *schemadiff.UnsupportedTable
	}
	slots := make([]inspectSlot, len(tableNames))
	jobs := make(chan int, len(tableNames))
	for i := range tableNames {
		jobs <- i
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
			cancel()
		}
		errMu.Unlock()
	}

	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if workCtx.Err() != nil {
					recordErr(workCtx.Err())
					return
				}
				tbl := tableNames[idx]
				spec, unsup, ierr := s.inspectOneTable(workCtx, ep, detectedEngine, tbl)
				if ierr != nil {
					recordErr(ierr)
					return
				}
				slots[idx] = inspectSlot{spec: spec, unsupported: unsup}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return sideInspectionResult{}, firstErr
	}

	for _, slot := range slots {
		if slot.spec != nil {
			out.specs = append(out.specs, slot.spec)
		}
		if slot.unsupported != nil {
			out.unsupported = append(out.unsupported, *slot.unsupported)
		}
	}
	return out, nil
}

func (s *SchemaDiffService) inspectSingleTable(ctx context.Context, ep resolvedDiffEndpoint) (sideInspectionResult, error) {
	var out sideInspectionResult
	err := s.sessMgr.WithMetaConn(ctx, ep.connID, ep.database, func(conn driver.Conn) error {
		out.engine = resolveLiveEngine(ctx, conn, ep.engine)
		if (out.engine == dto.EnginePostgres || out.engine == dto.EngineOracle) && strings.TrimSpace(ep.schema) == "" {
			return dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL / Oracle 结构对比必须指定 Schema", "")
		}
		insp, ok := conn.(driver.TableDesignInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持结构对比表探测", string(out.engine))
		}
		spec, ierr := insp.InspectTableDesign(ctx, ep.database, ep.schema, ep.table)
		if ierr != nil {
			var ae *dto.AppError
			if errors.As(ierr, &ae) {
				if ae.Code == dto.ErrNotFound {
					out.notFound = true
					return nil
				}
				if ae.Code == dto.ErrUnsupported {
					out.unsupported = append(out.unsupported, schemadiff.UnsupportedTable{
						TableName: ep.table,
						Side:      ep.side,
						Reasons:   []string{ae.Message},
					})
					return nil
				}
			}
			return ierr
		}
		if spec == nil {
			out.notFound = true
			return nil
		}
		if spec.Dialect == "" {
			spec.Dialect = out.engine
		}
		if ep.readOnly {
			spec.ReadOnly = true
		}
		out.specs = []*dto.TableDesignSpec{spec}
		return nil
	})
	if err != nil {
		return sideInspectionResult{}, err
	}
	return out, nil
}

func (s *SchemaDiffService) inspectOneTable(
	ctx context.Context,
	ep resolvedDiffEndpoint,
	detectedEngine dto.EngineType,
	tableName string,
) (*dto.TableDesignSpec, *schemadiff.UnsupportedTable, error) {
	var (
		spec  *dto.TableDesignSpec
		unsup *schemadiff.UnsupportedTable
	)
	err := s.sessMgr.WithMetaConn(ctx, ep.connID, ep.database, func(conn driver.Conn) error {
		insp, ok := conn.(driver.TableDesignInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持结构对比表探测", string(detectedEngine))
		}
		loaded, ierr := insp.InspectTableDesign(ctx, ep.database, ep.schema, tableName)
		if ierr != nil {
			var ae *dto.AppError
			if errors.As(ierr, &ae) {
				if ae.Code == dto.ErrNotFound {
					// Table dropped concurrently between ListTables and InspectTableDesign; skip cleanly.
					return nil
				}
				if ae.Code == dto.ErrUnsupported {
					unsup = &schemadiff.UnsupportedTable{
						TableName: tableName,
						Side:      ep.side,
						Reasons:   []string{ae.Message},
					}
					return nil
				}
			}
			return ierr
		}
		if loaded == nil {
			return nil
		}
		if loaded.Dialect == "" {
			loaded.Dialect = detectedEngine
		}
		if ep.readOnly {
			loaded.ReadOnly = true
		}
		spec = loaded
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return spec, unsup, nil
}

func resolveLiveEngine(ctx context.Context, conn driver.Conn, fallback dto.EngineType) dto.EngineType {
	if fact, err := conn.ServerFact(ctx); err == nil && fact.DetectedType != "" {
		return fact.DetectedType
	}
	if d := conn.Dialect(); d != "" {
		return d
	}
	return fallback
}

func filterTableNames(engine dto.EngineType, summaries []dto.TableSummary, filter []string) []string {
	caseInsensitive := engine == dto.EngineMySQL || engine == dto.EngineMariaDB || engine == dto.EngineSQLite

	// Preserve exact catalog names; never trim non-whitespace-only names or case-fold during dedup.
	exactDiscovered := make(map[string]bool, len(summaries))
	for _, sm := range summaries {
		if strings.TrimSpace(sm.Name) == "" {
			continue
		}
		exactDiscovered[sm.Name] = true
	}

	var allowExact map[string]bool
	var allowFolded map[string]bool
	if len(filter) > 0 {
		allowExact = make(map[string]bool, len(filter))
		if caseInsensitive {
			allowFolded = make(map[string]bool, len(filter))
		}
		for _, f := range filter {
			if strings.TrimSpace(f) == "" {
				continue
			}
			if exactDiscovered[f] {
				allowExact[f] = true
			} else if caseInsensitive {
				allowFolded[strings.ToLower(f)] = true
			} else {
				allowExact[f] = true
			}
		}
	}

	out := make([]string, 0, len(summaries))
	seen := make(map[string]bool, len(summaries))
	for _, sm := range summaries {
		name := sm.Name
		if strings.TrimSpace(name) == "" {
			continue
		}
		if seen[name] {
			continue
		}
		if len(filter) > 0 {
			matched := allowExact[name] || (allowFolded != nil && allowFolded[strings.ToLower(name)])
			if !matched {
				continue
			}
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func formatDiffEndpointLabel(ep resolvedDiffEndpoint) string {
	var scopeParts []string
	if strings.TrimSpace(ep.database) != "" {
		scopeParts = append(scopeParts, strings.TrimSpace(ep.database))
	}
	if strings.TrimSpace(ep.schema) != "" {
		scopeParts = append(scopeParts, strings.TrimSpace(ep.schema))
	}
	if strings.TrimSpace(ep.table) != "" {
		scopeParts = append(scopeParts, strings.TrimSpace(ep.table))
	}
	scope := strings.Join(scopeParts, ".")
	if scope == "" {
		return ep.connName
	}
	return fmt.Sprintf("%s / %s", ep.connName, scope)
}
