package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/session"
)

// erInspectWorkers is intentionally capped to 2 (strictly below defaultMetaPoolConcurrency=3)
// so at least 1 Track A metadata/control slot always remains free for bypass cancel or interactive calls.
const erInspectWorkers = 2

type erSemKey struct {
	connID    string
	db        string
	lifecycle uint64
}

// ERService orchestrates read-only 5-engine ER graph inspection over Track A metadata
// connections (MetaInspector + TableDesignInspector). It works on both read-only and
// writable connections and never mutates the target database.
type ERService struct {
	sessMgr          *session.Manager
	inspectSnapshot  func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)
	prepareSSHSecret func(ctx context.Context, connID string, carrier *runtimeSSHSecret)

	erSemMu sync.Mutex
	erSems  map[erSemKey]chan struct{}
}

func NewERService(sessMgr *session.Manager) *ERService {
	return &ERService{
		sessMgr: sessMgr,
		erSems:  make(map[erSemKey]chan struct{}),
	}
}

// acquireERSemaphore bounds combined concurrent ER Track A metadata pool slots per
// (connID, db, lifecycle) across ALL overlapping GetSchemaERGraph calls to erInspectWorkers (2),
// leaving ordinary metadata slots and metaPool's dedicated ctrlSem permit unblocked, while ensuring
// requests in a newer lifecycle never wait on permits stalled in a previous lifecycle.
func (s *ERService) acquireERSemaphore(ctx context.Context, connID, db string, lifecycle uint64) (func(), error) {
	key := erSemKey{connID: connID, db: db, lifecycle: lifecycle}
	s.erSemMu.Lock()
	if s.erSems == nil {
		s.erSems = make(map[erSemKey]chan struct{})
	}
	sem, ok := s.erSems[key]
	if !ok {
		for existing := range s.erSems {
			if existing.connID == connID && existing.db == db && existing.lifecycle < lifecycle {
				delete(s.erSems, existing)
			}
		}
		sem = make(chan struct{}, erInspectWorkers)
		s.erSems[key] = sem
	}
	s.erSemMu.Unlock()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SetTargetSnapshotInspector wires ConnectionService.InspectTargetSnapshot so ERService
// validates connection metadata and engine rules cleanly before dialing.
func (s *ERService) SetTargetSnapshotInspector(fn func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)) {
	s.inspectSnapshot = fn
}

// SetSSHSecretPreparer wires ConnectionService.PrepareRuntimeSSHCredential for SSH-tunneled connections.
func (s *ERService) SetSSHSecretPreparer(fn func(ctx context.Context, connID string, carrier *runtimeSSHSecret)) {
	s.prepareSSHSecret = fn
}

type resolvedEREndpoint struct {
	connID         string
	engine         dto.EngineType
	database       string
	schema         string // exact, untrimmed schema name
	rawDB          string
	rawSchema      string // exact, untrimmed caller schema
	configVersion  uint64
	lifecycleEpoch uint64
	hasSnapshot    bool
}

type erTableInspectSlot struct {
	summary  dto.TableSummary
	spec     *dto.TableDesignSpec
	fallback *dto.ERTableNode
	warning  string
}

type erCaseRules struct {
	foldTableASCII bool // SQLite: ASCII-only case folding (asciiFoldLower)
	foldTableFull  bool // MySQL / MariaDB when @@lower_case_table_names IN (1, 2)
	foldColASCII   bool // SQLite: ASCII-only case folding (asciiFoldLower)
	foldColFull    bool // MySQL / MariaDB: column names are always case-insensitive
}

func newERCaseRules(engine dto.EngineType, mysqlFoldTables bool) erCaseRules {
	switch engine {
	case dto.EngineSQLite:
		return erCaseRules{
			foldTableASCII: true,
			foldColASCII:   true,
		}
	case dto.EngineMySQL, dto.EngineMariaDB:
		return erCaseRules{
			foldTableFull: mysqlFoldTables,
			foldColFull:   true,
		}
	default:
		// PostgreSQL, Oracle, and others: case-sensitive for schemas, tables, and columns.
		return erCaseRules{}
	}
}

func (r erCaseRules) canFoldTable() bool { return r.foldTableASCII || r.foldTableFull }
func (r erCaseRules) canFoldCol() bool   { return r.foldColASCII || r.foldColFull }

func (r erCaseRules) tableKey(s string) string {
	if r.foldTableASCII {
		return asciiFoldLower(s)
	}
	if r.foldTableFull {
		return strings.ToLower(s)
	}
	return s
}

func (r erCaseRules) colKey(s string) string {
	if r.foldColASCII {
		return asciiFoldLower(s)
	}
	if r.foldColFull {
		return strings.ToLower(s)
	}
	return s
}

// GetSchemaERGraph inspects table metadata and foreign key relationships for one database/schema
// and returns a deterministic, read-only ER graph suitable for visualization.
func (s *ERService) GetSchemaERGraph(ctx context.Context, req dto.ERGraphRequest) (*dto.ERGraphResult, error) {
	startedAt := time.Now()

	connID := strings.TrimSpace(req.ConnectionID)
	if connID == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "连接 ID 不能为空", "")
	}

	rawDB := strings.TrimSpace(req.Database)
	rawSchema := req.Schema // preserve exact whitespace-bearing schema identifiers verbatim

	maxTables := req.MaxTables
	if maxTables <= 0 {
		maxTables = dto.DefaultERMaxTables
	}
	if maxTables > dto.HardMaxERTables {
		maxTables = dto.HardMaxERTables
	}

	// Capture lifecycle epoch BEFORE reading saved profile so a Disconnect/SaveConnection racing
	// during resolveEndpoint is caught immediately before opening any pool in the next lifecycle.
	preReadLifecycle := s.sessMgr.CurrentLifecycleEpoch(connID)

	ep, err := s.resolveEndpoint(ctx, connID, rawDB, rawSchema)
	if err != nil {
		return nil, err
	}

	if (ep.hasSnapshot && ep.lifecycleEpoch != preReadLifecycle) ||
		s.sessMgr.CurrentLifecycleEpoch(ep.connID) != preReadLifecycle {
		return nil, dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更或会话已重置，ER 图请求已失效，请重试", "")
	}
	expectedLifecycle := preReadLifecycle
	expectedConfigVer := ep.configVersion

	reqCtx := ctx
	if expectedConfigVer > 0 {
		reqCtx = withExpectedConfigVersion(reqCtx, expectedConfigVer)
	}

	if s.prepareSSHSecret != nil && s.sessMgr.CurrentLifecycleEpoch(ep.connID) == expectedLifecycle {
		s.prepareSSHSecret(reqCtx, ep.connID, nil)
	}

	// Step 1: Discover tables, authoritative live dialect, and table-name case sensitivity on Track A.
	var (
		detectedEngine  dto.EngineType
		mysqlFoldTables bool
		summaries       []dto.TableSummary
	)
	step1Release, semErr := s.acquireERSemaphore(reqCtx, ep.connID, ep.database, expectedLifecycle)
	if semErr != nil {
		return nil, wrapErr(semErr, dto.ErrInternal, "获取 ER 图表列表失败")
	}
	err = s.sessMgr.WithMetaConnPinned(reqCtx, ep.connID, ep.database, expectedLifecycle, expectedConfigVer, func(conn driver.Conn) error {
		var fact driver.ServerFact
		if f, ferr := conn.ServerFact(reqCtx); ferr == nil {
			fact = f
		}
		if fact.DetectedType != "" {
			detectedEngine = fact.DetectedType
		} else if d := conn.Dialect(); d != "" {
			detectedEngine = d
		} else {
			detectedEngine = ep.engine
		}

		// Live-dialect guards (also enforce rules when inspectSnapshot is not wired).
		if (detectedEngine == dto.EnginePostgres || detectedEngine == dto.EngineOracle) && strings.TrimSpace(ep.schema) == "" {
			return dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL / Oracle ER 图必须指定 Schema", "")
		}
		if detectedEngine == dto.EngineOracle {
			if ep.rawDB != "" && fact.CurrentDB != "" && ep.rawDB != fact.CurrentDB {
				return dto.NewAppError(dto.ErrInvalidArgument, "此连接仅可访问已配置的 Oracle service", "")
			}
			if ep.database == "" && fact.CurrentDB != "" {
				ep.database = fact.CurrentDB
			}
		}
		if detectedEngine == dto.EngineSQLite {
			if err := validateSQLiteERDB(ep.rawDB); err != nil {
				return err
			}
			if ep.database == "" {
				ep.database = "main"
			}
			ep.schema = ""
		}
		if detectedEngine == dto.EngineMySQL || detectedEngine == dto.EngineMariaDB {
			if strings.TrimSpace(ep.database) == "" && strings.TrimSpace(fact.CurrentDB) != "" {
				ep.database = strings.TrimSpace(fact.CurrentDB)
			}
			if strings.TrimSpace(ep.database) == "" {
				return dto.NewAppError(dto.ErrInvalidArgument, "MySQL / MariaDB ER 图必须指定数据库名称", "")
			}
			ep.schema = ""
			if policyInsp, ok := conn.(driver.TableCasePolicyInspector); ok {
				foldTables, pErr := policyInsp.TableNamesCaseInsensitive(reqCtx)
				if pErr != nil {
					if isFatalERInspectErr(reqCtx, pErr) {
						return pErr
					}
					foldTables = false
				}
				mysqlFoldTables = foldTables
			}
		}

		if _, ok := conn.(driver.TableDesignInspector); !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持 ER 图表结构探测", string(detectedEngine))
		}
		metaInsp, ok := conn.(driver.MetaInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持表列表浏览", string(detectedEngine))
		}

		listed, lerr := metaInsp.ListTables(reqCtx, ep.database, ep.schema)
		if lerr != nil {
			return lerr
		}
		summaries = listed
		return nil
	})
	step1Release()
	if err != nil {
		return nil, wrapErr(err, dto.ErrInternal, "获取 ER 图表列表失败")
	}

	if detectedEngine == "" {
		detectedEngine = ep.engine
	}
	rules := newERCaseRules(detectedEngine, mysqlFoldTables)

	// Step 2: Deduplicate, filter, deterministically sort, and apply MaxTables cap.
	candidates, filterWarnings := selectERTables(rules, summaries, req.Tables)
	totalTables := len(candidates)

	var warnings []string
	warnings = append(warnings, filterWarnings...)

	truncated := false
	selected := candidates
	if len(candidates) > maxTables {
		truncated = true
		selected = candidates[:maxTables]
		warnings = append(warnings, fmt.Sprintf(
			"当前库/Schema 共有 %d 张表，已按上限截断展示前 %d 张表 (可通过表筛选或调整上限查看其余表)",
			totalTables, maxTables,
		))
	}

	if len(selected) == 0 {
		if pinErr := s.verifyERPin(ctx, ep, expectedLifecycle, expectedConfigVer); pinErr != nil {
			return nil, pinErr
		}
		return &dto.ERGraphResult{
			Engine:      detectedEngine,
			Database:    ep.database,
			Schema:      ep.schema,
			Tables:      make([]dto.ERTableNode, 0),
			Edges:       make([]dto.EREdge, 0),
			Warnings:    warnings,
			Truncated:   truncated,
			TotalTables: totalTables,
			DurationMs:  time.Since(startedAt).Milliseconds(),
		}, nil
	}

	// Step 3: Inspect selected tables concurrently on Track A with pinned lifecycle/configVersion
	// and per-table fault tolerance.
	workers := erInspectWorkers
	if workers > len(selected) {
		workers = len(selected)
	}
	if workers < 1 {
		workers = 1
	}

	workCtx, cancel := context.WithCancel(reqCtx)
	defer cancel()

	slots := make([]erTableInspectSlot, len(selected))
	jobs := make(chan int, len(selected))
	for i := range selected {
		jobs <- i
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordFatal := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
			cancel()
		}
		errMu.Unlock()
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if workCtx.Err() != nil {
					recordFatal(workCtx.Err())
					return
				}
				slot, fatalErr := s.inspectOneERTable(workCtx, ep, detectedEngine, expectedLifecycle, expectedConfigVer, selected[idx])
				if fatalErr != nil {
					recordFatal(fatalErr)
					return
				}
				slots[idx] = slot
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, wrapErr(firstErr, dto.ErrInternal, "探测 ER 图表结构失败")
	}

	if pinErr := s.verifyERPin(ctx, ep, expectedLifecycle, expectedConfigVer); pinErr != nil {
		return nil, pinErr
	}

	// Step 4: Assemble deterministic ERTableNode list and EREdge list.
	nodes, edges, inspectWarnings := buildERGraph(detectedEngine, rules, ep.database, ep.schema, slots)
	warnings = append(warnings, inspectWarnings...)

	return &dto.ERGraphResult{
		Engine:      detectedEngine,
		Database:    ep.database,
		Schema:      ep.schema,
		Tables:      nodes,
		Edges:       edges,
		Warnings:    warnings,
		Truncated:   truncated,
		TotalTables: totalTables,
		DurationMs:  time.Since(startedAt).Milliseconds(),
	}, nil
}

func (s *ERService) verifyERPin(
	ctx context.Context,
	ep resolvedEREndpoint,
	expectedLifecycle, expectedConfigVer uint64,
) error {
	if s.sessMgr.CurrentLifecycleEpoch(ep.connID) != expectedLifecycle {
		return dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更或会话已重置，ER 图探测结果已失效，请重试", "")
	}
	if s.inspectSnapshot != nil && expectedConfigVer > 0 {
		info, err := s.inspectSnapshot(ctx, ep.connID, ep.rawDB, ep.rawSchema)
		if err != nil {
			return dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更或不可用，ER 图探测结果已失效，请重试", err.Error())
		}
		if info.Snapshot.ConfigVersion != expectedConfigVer || info.Snapshot.LifecycleEpoch != expectedLifecycle {
			return dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更，ER 图探测结果已失效，请重试", "")
		}
	}
	return nil
}

func (s *ERService) resolveEndpoint(
	ctx context.Context,
	connID, rawDB, rawSchema string,
) (resolvedEREndpoint, error) {
	ep := resolvedEREndpoint{
		connID:    connID,
		database:  rawDB,
		schema:    rawSchema,
		rawDB:     rawDB,
		rawSchema: rawSchema,
	}

	if s.inspectSnapshot != nil {
		info, err := s.inspectSnapshot(ctx, connID, rawDB, rawSchema)
		if err != nil {
			return resolvedEREndpoint{}, asAppError(err, dto.ErrInternal, "读取连接配置失败")
		}
		ep.engine = info.EffectiveDialect
		if ep.engine == "" {
			ep.engine = info.Snapshot.Engine
		}
		ep.database = info.Snapshot.Database
		ep.configVersion = info.Snapshot.ConfigVersion
		ep.lifecycleEpoch = info.Snapshot.LifecycleEpoch
		ep.hasSnapshot = true

		// Validate explicit schema requirement for PostgreSQL and Oracle BEFORE applying any fallback.
		if ep.engine == dto.EnginePostgres || ep.engine == dto.EngineOracle ||
			info.Snapshot.Engine == dto.EnginePostgres || info.Snapshot.Engine == dto.EngineOracle {
			if strings.TrimSpace(rawSchema) == "" {
				return resolvedEREndpoint{}, dto.NewAppError(
					dto.ErrInvalidArgument,
					"PostgreSQL / Oracle ER 图必须指定 Schema",
					"",
				)
			}
			ep.schema = rawSchema
		} else {
			ep.schema = ""
		}

		// Validate SQLite database name (only main is valid for standard SQLite files).
		if ep.engine == dto.EngineSQLite || info.Snapshot.Engine == dto.EngineSQLite {
			if dbErr := validateSQLiteERDB(rawDB); dbErr != nil {
				return resolvedEREndpoint{}, dbErr
			}
			if ep.database == "" {
				ep.database = "main"
			}
		}

		// Validate MySQL / MariaDB database name is non-empty.
		if (ep.engine == dto.EngineMySQL || ep.engine == dto.EngineMariaDB) && strings.TrimSpace(ep.database) == "" {
			return resolvedEREndpoint{}, dto.NewAppError(
				dto.ErrInvalidArgument,
				"MySQL / MariaDB ER 图必须指定数据库名称",
				"",
			)
		}
	}

	return ep, nil
}

func validateSQLiteERDB(db string) *dto.AppError {
	if db == "" || asciiFoldLower(db) == "main" {
		return nil
	}
	return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("SQLite ER 图仅支持 main 数据库，不支持 %q", db), db)
}

func (s *ERService) inspectOneERTable(
	ctx context.Context,
	ep resolvedEREndpoint,
	detectedEngine dto.EngineType,
	expectedLifecycle, expectedConfigVer uint64,
	sm dto.TableSummary,
) (erTableInspectSlot, error) {
	releaseSem, semErr := s.acquireERSemaphore(ctx, ep.connID, ep.database, expectedLifecycle)
	if semErr != nil {
		return erTableInspectSlot{}, semErr
	}
	defer releaseSem()

	slot := erTableInspectSlot{summary: sm}
	err := s.sessMgr.WithMetaConnPinned(ctx, ep.connID, ep.database, expectedLifecycle, expectedConfigVer, func(conn driver.Conn) error {
		insp, ok := conn.(driver.TableDesignInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持 ER 图表结构探测", string(detectedEngine))
		}
		loaded, ierr := insp.InspectTableDesign(ctx, ep.database, ep.schema, sm.Name)
		if ierr != nil {
			if isFatalERInspectErr(ctx, ierr) {
				return ierr
			}
			var ae *dto.AppError
			if errors.As(ierr, &ae) && ae.Code == dto.ErrNotFound {
				slot.warning = fmt.Sprintf("表 %s 在探测期间已删除或不可见，已跳过", sm.Name)
				return nil
			}
			reason := formatERErrorReason(ierr)
			nodeSchema := sm.Schema
			if nodeSchema == "" {
				nodeSchema = ep.schema
			}
			slot.fallback = &dto.ERTableNode{
				Name:               sm.Name,
				Schema:             nodeSchema,
				Comment:            sm.Comment,
				EstimatedRows:      sm.EstimatedRows,
				Columns:            make([]dto.ERColumn, 0),
				PrimaryKeys:        make([]string, 0),
				UnsupportedReasons: []string{reason},
			}
			slot.warning = fmt.Sprintf("表 %s 元数据探测受限，已降级展示为空节点: %s", sm.Name, reason)
			return nil
		}
		if loaded == nil {
			slot.warning = fmt.Sprintf("表 %s 在探测期间已删除或不可见，已跳过", sm.Name)
			return nil
		}
		if loaded.Dialect == "" {
			loaded.Dialect = detectedEngine
		}
		slot.spec = loaded
		return nil
	})
	if err != nil {
		return erTableInspectSlot{}, err
	}
	return slot, nil
}

func isFatalERInspectErr(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		switch ae.Code {
		case dto.ErrStatementCanceled, dto.ErrSessionLost, dto.ErrConnectionFailed, dto.ErrTunnelFailed, dto.ErrPlanInvalidated:
			return true
		}
	}
	return false
}

func formatERErrorReason(err error) string {
	var ae *dto.AppError
	if errors.As(err, &ae) && strings.TrimSpace(ae.Message) != "" {
		return strings.TrimSpace(ae.Message)
	}
	return strings.TrimSpace(err.Error())
}

func compareERTableName(a, b string) bool {
	la := strings.ToLower(a)
	lb := strings.ToLower(b)
	if la != lb {
		return la < lb
	}
	return a < b
}

func selectERTables(
	rules erCaseRules,
	summaries []dto.TableSummary,
	filter []string,
) ([]dto.TableSummary, []string) {
	foldAllowed := rules.canFoldTable()

	// Preserve exact catalog names (including whitespace-bearing names like " ").
	all := make([]dto.TableSummary, 0, len(summaries))
	byExact := make(map[string]dto.TableSummary, len(summaries))
	var byFolded map[string][]dto.TableSummary
	if foldAllowed {
		byFolded = make(map[string][]dto.TableSummary, len(summaries))
	}
	for _, sm := range summaries {
		if sm.Name == "" {
			continue
		}
		if _, exists := byExact[sm.Name]; exists {
			continue
		}
		byExact[sm.Name] = sm
		all = append(all, sm)
		if foldAllowed {
			k := rules.tableKey(sm.Name)
			byFolded[k] = append(byFolded[k], sm)
		}
	}

	sort.Slice(all, func(i, j int) bool {
		return compareERTableName(all[i].Name, all[j].Name)
	})

	if len(filter) == 0 {
		return all, nil
	}

	selected := make([]dto.TableSummary, 0, len(filter))
	seenSelected := make(map[string]bool, len(filter))
	warnedReq := make(map[string]bool)
	var warnings []string

	for _, reqName := range filter {
		if reqName == "" {
			continue
		}
		if sm, ok := byExact[reqName]; ok {
			if !seenSelected[sm.Name] {
				seenSelected[sm.Name] = true
				selected = append(selected, sm)
			}
			continue
		}
		if foldAllowed {
			matches := byFolded[rules.tableKey(reqName)]
			if len(matches) == 1 {
				sm := matches[0]
				if !seenSelected[sm.Name] {
					seenSelected[sm.Name] = true
					selected = append(selected, sm)
				}
				continue
			}
			if len(matches) > 1 {
				if !warnedReq[reqName] {
					warnedReq[reqName] = true
					warnings = append(warnings, fmt.Sprintf("请求的表 %s 存在多个大小写变体，请使用精确表名", reqName))
				}
				continue
			}
		}
		if !warnedReq[reqName] {
			warnedReq[reqName] = true
			warnings = append(warnings, fmt.Sprintf("请求的表 %s 在当前目标中不存在或不可见，已跳过", reqName))
		}
	}

	sort.Slice(selected, func(i, j int) bool {
		return compareERTableName(selected[i].Name, selected[j].Name)
	})
	return selected, warnings
}

func buildERGraph(
	engine dto.EngineType,
	rules erCaseRules,
	database string,
	schema string,
	slots []erTableInspectSlot,
) ([]dto.ERTableNode, []dto.EREdge, []string) {
	foldAllowed := rules.canFoldTable()

	nodes := make([]dto.ERTableNode, 0, len(slots))
	var warnings []string

	type nodeSpecPair struct {
		node dto.ERTableNode
		spec *dto.TableDesignSpec
	}
	pairs := make([]nodeSpecPair, 0, len(slots))

	nodeByExact := make(map[string]dto.ERTableNode, len(slots))
	var nodesByFolded map[string][]dto.ERTableNode
	if foldAllowed {
		nodesByFolded = make(map[string][]dto.ERTableNode, len(slots))
	}

	for _, slot := range slots {
		if slot.warning != "" {
			warnings = append(warnings, slot.warning)
		}
		if slot.fallback != nil {
			n := *slot.fallback
			nodes = append(nodes, n)
			pairs = append(pairs, nodeSpecPair{node: n})
			nodeByExact[n.Name] = n
			if foldAllowed {
				k := rules.tableKey(n.Name)
				nodesByFolded[k] = append(nodesByFolded[k], n)
			}
			continue
		}
		if slot.spec == nil {
			continue
		}

		n := buildERTableNode(rules, schema, slot.summary, slot.spec)
		if len(n.Columns) == 0 && len(n.UnsupportedReasons) > 0 {
			warnings = append(warnings, fmt.Sprintf("表 %s 受限于对象类型，仅展示基础节点: %s", n.Name, strings.Join(n.UnsupportedReasons, "; ")))
		}
		nodes = append(nodes, n)
		pairs = append(pairs, nodeSpecPair{node: n, spec: slot.spec})
		nodeByExact[n.Name] = n
		if foldAllowed {
			k := rules.tableKey(n.Name)
			nodesByFolded[k] = append(nodesByFolded[k], n)
		}
	}

	resolveNode := func(tableName string) (dto.ERTableNode, bool) {
		if n, ok := nodeByExact[tableName]; ok {
			return n, true
		}
		if foldAllowed {
			matches := nodesByFolded[rules.tableKey(tableName)]
			if len(matches) == 1 {
				return matches[0], true
			}
		}
		return dto.ERTableNode{}, false
	}

	ownScope := schema
	if engine != dto.EnginePostgres && engine != dto.EngineOracle {
		ownScope = database
	}

	edges := make([]dto.EREdge, 0)
	for _, pair := range pairs {
		if pair.spec == nil {
			continue
		}
		srcNode := pair.node
		for _, fk := range pair.spec.ForeignKeys {
			if fk.RefTable == "" {
				continue
			}

			// Preserve fk.RefSchema verbatim (never trim leading/trailing spaces).
			refSchema := fk.RefSchema
			crossSchema := isCrossSchemaRef(rules, ownScope, refSchema)

			targetSchema := schema
			if crossSchema {
				targetSchema = refSchema
			}

			targetTable := fk.RefTable
			var (
				targetNode  dto.ERTableNode
				targetFound bool
			)
			if !crossSchema {
				targetNode, targetFound = resolveNode(fk.RefTable)
				if targetFound {
					targetTable = targetNode.Name
				}
			}
			externalTarget := crossSchema || !targetFound

			srcCols := canonicalizeERColumnList(rules, fk.Columns, srcNode.Columns)
			var tgtCols []string
			if !externalTarget {
				tgtCols = canonicalizeERColumnList(rules, fk.RefColumns, targetNode.Columns)
			} else {
				tgtCols = make([]string, len(fk.RefColumns))
				copy(tgtCols, fk.RefColumns)
			}

			cardinality := dto.ERCardinalityOneToMany
			if isOneToOneFK(rules, srcCols, srcNode.PrimaryKeys, pair.spec.Indexes) {
				cardinality = dto.ERCardinalityOneToOne
			}

			edges = append(edges, dto.EREdge{
				Name:           fk.Name,
				SourceTable:    srcNode.Name,
				SourceColumns:  srcCols,
				TargetSchema:   targetSchema,
				TargetTable:    targetTable,
				TargetColumns:  tgtCols,
				Cardinality:    cardinality,
				OnUpdate:       strings.ToUpper(strings.TrimSpace(fk.OnUpdate)),
				OnDelete:       strings.ToUpper(strings.TrimSpace(fk.OnDelete)),
				CrossSchema:    crossSchema,
				ExternalTarget: externalTarget,
			})
		}
	}

	sort.Slice(nodes, func(i, j int) bool {
		return compareERTableName(nodes[i].Name, nodes[j].Name)
	})

	sort.Slice(edges, func(i, j int) bool {
		return compareEREdge(edges[i], edges[j])
	})

	dupCounts := make(map[string]int, len(edges))
	for i := range edges {
		sig := erEdgeIdentityPayload(edges[i])
		dupSeq := dupCounts[sig]
		dupCounts[sig] = dupSeq + 1
		edges[i].ID = computeEREdgeID(sig, dupSeq)
	}

	return nodes, edges, warnings
}

func buildERTableNode(
	rules erCaseRules,
	defaultSchema string,
	sm dto.TableSummary,
	spec *dto.TableDesignSpec,
) dto.ERTableNode {
	tableName := spec.Table
	if tableName == "" {
		tableName = sm.Name
	}
	nodeSchema := spec.Schema
	if nodeSchema == "" {
		nodeSchema = sm.Schema
	}
	if nodeSchema == "" {
		nodeSchema = defaultSchema
	}
	comment := spec.Comment
	if comment == "" {
		comment = sm.Comment
	}

	fkColKeys := make(map[string]bool)
	for _, fk := range spec.ForeignKeys {
		for _, c := range fk.Columns {
			if c != "" {
				fkColKeys[rules.colKey(c)] = true
			}
		}
	}

	// Single-column, non-primary, non-partial, non-expression UNIQUE indexes mark column IsUnique.
	uniqueColKeys := make(map[string]bool)
	for _, idx := range spec.Indexes {
		if !idx.Unique || idx.IsPrimary || idx.IsExpression || strings.TrimSpace(idx.WhereClause) != "" {
			continue
		}
		if len(idx.Columns) == 1 && idx.Columns[0] != "" {
			uniqueColKeys[rules.colKey(idx.Columns[0])] = true
		}
	}

	type pkEntry struct {
		name    string
		ordinal int
		colIdx  int
	}
	pkEntries := make([]pkEntry, 0)
	cols := make([]dto.ERColumn, 0, len(spec.Columns))
	for i, c := range spec.Columns {
		key := rules.colKey(c.Name)
		var defPtr *string
		if c.DefaultExpr != nil {
			v := *c.DefaultExpr
			defPtr = &v
		}
		if c.PrimaryKey {
			pkEntries = append(pkEntries, pkEntry{
				name:    c.Name,
				ordinal: c.PrimaryKeyOrdinal,
				colIdx:  i,
			})
		}
		cols = append(cols, dto.ERColumn{
			Name:         c.Name,
			DataType:     c.DataType,
			Nullable:     c.Nullable,
			IsPrimaryKey: c.PrimaryKey,
			IsForeignKey: fkColKeys[key],
			IsUnique:     uniqueColKeys[key],
			DefaultExpr:  defPtr,
			Comment:      c.Comment,
		})
	}

	sort.Slice(pkEntries, func(i, j int) bool {
		oi, oj := pkEntries[i].ordinal, pkEntries[j].ordinal
		if oi > 0 && oj > 0 && oi != oj {
			return oi < oj
		}
		if (oi > 0) != (oj > 0) {
			return oi > 0
		}
		return pkEntries[i].colIdx < pkEntries[j].colIdx
	})

	primaryKeys := make([]string, 0, len(pkEntries))
	for _, pe := range pkEntries {
		primaryKeys = append(primaryKeys, pe.name)
	}

	// Fallback: if a synthetic spec only marked IsPrimary on spec.Indexes without PrimaryKey on columns.
	if len(primaryKeys) == 0 {
		for _, idx := range spec.Indexes {
			if idx.IsPrimary && !idx.IsExpression && len(idx.Columns) > 0 {
				pkCols := canonicalizeERColumnList(rules, idx.Columns, cols)
				primaryKeys = append(primaryKeys, pkCols...)
				pkSet := make(map[string]bool, len(pkCols))
				for _, pk := range pkCols {
					pkSet[rules.colKey(pk)] = true
				}
				for i := range cols {
					if pkSet[rules.colKey(cols[i].Name)] {
						cols[i].IsPrimaryKey = true
					}
				}
				break
			}
		}
	}

	var unsupported []string
	if len(spec.UnsupportedReasons) > 0 {
		unsupported = append([]string(nil), spec.UnsupportedReasons...)
	}

	return dto.ERTableNode{
		Name:               tableName,
		Schema:             nodeSchema,
		Comment:            comment,
		EstimatedRows:      sm.EstimatedRows,
		Columns:            cols,
		PrimaryKeys:        primaryKeys,
		UnsupportedReasons: unsupported,
	}
}

func isCrossSchemaRef(rules erCaseRules, ownScope, refSchema string) bool {
	if refSchema == "" {
		return false
	}
	if ownScope == "" {
		return true
	}
	return rules.tableKey(refSchema) != rules.tableKey(ownScope)
}

func canonicalizeERColumnList(rules erCaseRules, raw []string, tableCols []dto.ERColumn) []string {
	out := make([]string, 0, len(raw))
	if len(raw) == 0 {
		return out
	}
	foldAllowed := rules.canFoldCol()
	exact := make(map[string]string, len(tableCols))
	var folded map[string][]string
	if foldAllowed {
		folded = make(map[string][]string, len(tableCols))
	}
	for _, c := range tableCols {
		exact[c.Name] = c.Name
		if foldAllowed {
			k := rules.colKey(c.Name)
			folded[k] = append(folded[k], c.Name)
		}
	}

	for _, col := range raw {
		if c, ok := exact[col]; ok {
			out = append(out, c)
			continue
		}
		if foldAllowed {
			if matches := folded[rules.colKey(col)]; len(matches) == 1 {
				out = append(out, matches[0])
				continue
			}
		}
		out = append(out, col)
	}
	return out
}

// isOneToOneFK returns true ONLY when fkCols (as a column set) matches the source table's
// Primary Key OR a non-partial (WhereClause == ""), non-expression (!IsExpression) UNIQUE index.
func isOneToOneFK(
	rules erCaseRules,
	fkCols []string,
	primaryKeys []string,
	indexes []dto.DesignerIndex,
) bool {
	fkSet := columnNameSet(rules, fkCols)
	if len(fkSet) == 0 {
		return false
	}
	if len(primaryKeys) > 0 && columnSetsEqual(fkSet, columnNameSet(rules, primaryKeys)) {
		return true
	}
	for _, idx := range indexes {
		if !idx.Unique || idx.IsExpression || strings.TrimSpace(idx.WhereClause) != "" {
			continue
		}
		if len(idx.Columns) == 0 {
			continue
		}
		if columnSetsEqual(fkSet, columnNameSet(rules, idx.Columns)) {
			return true
		}
	}
	return false
}

func columnNameSet(rules erCaseRules, cols []string) map[string]struct{} {
	set := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		if c == "" {
			continue
		}
		set[rules.colKey(c)] = struct{}{}
	}
	return set
}

func columnSetsEqual(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func compareEREdge(a, b dto.EREdge) bool {
	if a.SourceTable != b.SourceTable {
		return compareERTableName(a.SourceTable, b.SourceTable)
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	if a.TargetSchema != b.TargetSchema {
		return a.TargetSchema < b.TargetSchema
	}
	if a.TargetTable != b.TargetTable {
		return compareERTableName(a.TargetTable, b.TargetTable)
	}
	aSrc := strings.Join(a.SourceColumns, "\x00")
	bSrc := strings.Join(b.SourceColumns, "\x00")
	if aSrc != bSrc {
		return aSrc < bSrc
	}
	return strings.Join(a.TargetColumns, "\x00") < strings.Join(b.TargetColumns, "\x00")
}

func writeLenPrefixedField(sb *strings.Builder, s string) {
	sb.WriteString(strconv.Itoa(len(s)))
	sb.WriteByte(':')
	sb.WriteString(s)
	sb.WriteByte('|')
}

func erEdgeIdentityPayload(e dto.EREdge) string {
	var sb strings.Builder
	writeLenPrefixedField(&sb, e.SourceTable)
	writeLenPrefixedField(&sb, e.Name)
	writeLenPrefixedField(&sb, strconv.Itoa(len(e.SourceColumns)))
	for _, c := range e.SourceColumns {
		writeLenPrefixedField(&sb, c)
	}
	writeLenPrefixedField(&sb, e.TargetSchema)
	writeLenPrefixedField(&sb, e.TargetTable)
	writeLenPrefixedField(&sb, strconv.Itoa(len(e.TargetColumns)))
	for _, c := range e.TargetColumns {
		writeLenPrefixedField(&sb, c)
	}
	return sb.String()
}

func computeEREdgeID(payload string, dupSeq int) string {
	sum := sha256.Sum256([]byte(payload + "#" + strconv.Itoa(dupSeq)))
	return "er_edge_" + hex.EncodeToString(sum[:8])
}
