package transfer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// ExportPlan holds the inspected, topologically ordered table specs and warnings shared
// between PreviewExportSQL and ExportTablesSQL.
type ExportPlan struct {
	Dialect              dto.EngineType
	Database             string
	Schema               string
	Specs                []*driver.ExportTableSpec // Topologically ordered (parents before children) when CanExport == true
	UnsupportedObjects   []dto.ExportUnsupportedObject
	ExternalFKParents    []string // Missing same-DB/same-schema parent tables
	CrossSchemaFKParents []string // Referenced parent tables in other schemas/databases
	SnapshotWarnings     []string
	CanExport            bool
}

// ExportOptions configures one streaming SQL export execution on a caller-owned connection.
type ExportOptions struct {
	TaskID           string
	Dialect          dto.EngineType
	Database         string
	Schema           string
	Tables           []string
	FilePath         string
	SourceFilePath   string // Optional source DB file path (SQLite) guarded against overwrite
	IncludeDDL       bool
	IncludeData      bool
	IncludeDropTable bool
	BatchRows        int
	MaxBatchBytes    int
	CancelRequested  *atomic.Bool
	CommitGate       func() bool // Optional atomic gate invoked right before replaceFileAtomic; false aborts as canceled
	OnProgress       func(dto.TransferProgressEvent)
}

// ValidateExportArgs validates request arguments independent of database inspection.
func ValidateExportArgs(dialect dto.EngineType, tables []string, includeDDL, includeData, includeDropTable bool, batchRows, maxBatchBytes int) ([]string, int, int, *dto.AppError) {
	if !includeDDL && !includeData {
		return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "请至少选择导出表结构 (DDL) 或表数据 (INSERT)", "")
	}
	if includeDropTable && !includeDDL {
		return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "仅数据导出模式不允许勾选 DROP TABLE IF EXISTS", "")
	}
	cleanTables, err := sanitizeUniqueTableNames(tables)
	if err != nil {
		return nil, 0, 0, err
	}
	if len(cleanTables) == 0 {
		return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "请至少选择一张要导出的表", "")
	}

	effBatchRows := batchRows
	if effBatchRows == 0 {
		effBatchRows = DefaultBatchRows
	}
	if effBatchRows < 1 || effBatchRows > MaxBatchRows {
		return nil, 0, 0, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("每批 INSERT 行数必须在 1..%d 之间 (收到 %d)", MaxBatchRows, batchRows),
			"",
		)
	}

	effMaxBytes := maxBatchBytes
	if effMaxBytes == 0 {
		effMaxBytes = DefaultMaxBatchBytes
	}
	if effMaxBytes < 1024 || effMaxBytes > ImportMaxStmtBytes {
		return nil, 0, 0, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("单条 INSERT 字节上限必须在 1024..%d 之间 (收到 %d)", ImportMaxStmtBytes, maxBatchBytes),
			"",
		)
	}
	return cleanTables, effBatchRows, effMaxBytes, nil
}

func sanitizeUniqueTableNames(names []string) ([]string, *dto.AppError) {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "表名不能为空", "")
		}
		if strings.ContainsRune(n, '\x00') {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "表名包含非法空字符", "")
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out, nil
}

// InspectExportPlan inspects every selected table via TableExportInspector, analyzes FK dependencies,
// computes topological order (parents before children), detects cycles and unsupported structures,
// and gathers external FK prerequisites and snapshot warnings.
func InspectExportPlan(
	ctx context.Context,
	conn driver.Conn,
	dialect dto.EngineType,
	db, schema string,
	tables []string,
	includeDDL, includeData bool,
) (*ExportPlan, error) {
	inspector, ok := conn.(driver.TableExportInspector)
	if !ok {
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持流式 SQL 导出结构探测", string(dialect))
	}
	cleanTables, appErr := sanitizeUniqueTableNames(tables)
	if appErr != nil {
		return nil, appErr
	}
	if len(cleanTables) == 0 {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "请至少选择一张要导出的表", "")
	}
	if dialect == dto.EngineOracle && strings.TrimSpace(schema) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
	}
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	if dialect == dto.EngineSQLite && db == "" {
		db = "main"
	}

	specMap := make(map[string]*driver.ExportTableSpec, len(cleanTables))
	canonicalTables := make([]string, 0, len(cleanTables))
	origSpecs := make([]*driver.ExportTableSpec, 0, len(cleanTables))
	for _, tbl := range cleanTables {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		spec, err := inspector.InspectTableForExport(ctx, db, schema, tbl)
		if err != nil {
			return nil, err
		}
		if spec == nil {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在或无法读取导出元数据", tbl), tbl)
		}
		if spec.Table == "" {
			spec.Table = tbl
		}
		if spec.Database == "" {
			spec.Database = db
		}
		if spec.Schema == "" {
			spec.Schema = schema
		}
		canonical := spec.Table
		if _, dup := specMap[canonical]; dup {
			continue
		}
		specMap[canonical] = spec
		canonicalTables = append(canonicalTables, canonical)
		origSpecs = append(origSpecs, spec)
	}

	return buildExportPlanFromSpecs(dialect, db, schema, canonicalTables, origSpecs, specMap, includeDDL, includeData), nil
}

func buildExportPlanFromSpecs(
	dialect dto.EngineType,
	db, schema string,
	cleanTables []string,
	origSpecs []*driver.ExportTableSpec,
	specMap map[string]*driver.ExportTableSpec,
	includeDDL, includeData bool,
) *ExportPlan {
	plan := &ExportPlan{
		Dialect:  dialect,
		Database: db,
		Schema:   schema,
	}

	selectedSet := make(map[string]int, len(cleanTables))
	for i, tbl := range cleanTables {
		selectedSet[tbl] = i
	}

	unsupportedMap := make(map[string][]string)
	addUnsupported := func(tbl, reason string) {
		if reason == "" {
			return
		}
		if !slices.Contains(unsupportedMap[tbl], reason) {
			unsupportedMap[tbl] = append(unsupportedMap[tbl], reason)
		}
	}

	extParentSet := make(map[string]struct{})
	crossSchemaSet := make(map[string]struct{})
	var nonTxTables []string
	var specWarnings []string
	hasPGSequences := false
	hasOracleIdentity := false

	// Build directed dependency graph: parentIdx -> childIdx (parents must precede children).
	n := len(cleanTables)
	adj := make([][]int, n)
	refs := make([][]int, n) // childIdx -> parentIdx (for Tarjan SCC cycle detection)
	inDegree := make([]int, n)

	for i, spec := range origSpecs {
		tbl := cleanTables[i]
		for _, r := range spec.UnsupportedReasons {
			addUnsupported(tbl, r)
		}
		if includeData && len(spec.Columns) > 0 {
			writableCols := 0
			for _, col := range spec.Columns {
				if !col.IsGenerated {
					writableCols++
				}
			}
			if writableCols == 0 {
				addUnsupported(tbl, "表的所有列均为生成列，含数据导出无法生成可插入的列清单")
			}
		}
		if includeDDL {
			for _, w := range spec.Warnings {
				trimmed := strings.TrimSpace(w)
				if trimmed != "" && !slices.Contains(specWarnings, trimmed) {
					specWarnings = append(specWarnings, trimmed)
				}
			}
		}
		if !spec.IsTransactional && spec.StorageEngine != "" {
			nonTxTables = append(nonTxTables, fmt.Sprintf("%s (%s)", tbl, spec.StorageEngine))
		}
		if dialect == dto.EnginePostgres && includeDDL && len(spec.PostDataSequences) > 0 {
			hasPGSequences = true
		}
		if dialect == dto.EngineOracle && includeDDL {
			if len(spec.PostDataAlters) > 0 {
				hasOracleIdentity = true
			} else {
				for _, col := range spec.Columns {
					if col.IdentityKind != "" {
						hasOracleIdentity = true
						break
					}
				}
			}
		}

		seenParent := make(map[string]struct{})
		for _, parent := range spec.ForeignKeyParents {
			if parent == "" {
				continue
			}
			if _, dup := seenParent[parent]; dup {
				continue
			}
			seenParent[parent] = struct{}{}
			if parent == tbl {
				if includeData {
					addUnsupported(tbl, "表存在自引用外键环，含数据导出无法保证单次 INSERT 满足父子外键顺序")
				}
				continue
			}
			pIdx, inSelection := selectedSet[parent]
			if !inSelection {
				extParentSet[parent] = struct{}{}
				continue
			}
			adj[pIdx] = append(adj[pIdx], i)
			refs[i] = append(refs[i], pIdx)
			inDegree[i]++
		}
		for _, ext := range spec.ExternalFKParents {
			if ext != "" {
				crossSchemaSet[ext] = struct{}{}
			}
		}
	}

	// Deterministic Kahn topological sort (lowest original index first when tie-breaking).
	ready := make([]int, 0, n)
	for i := 0; i < n; i++ {
		if inDegree[i] == 0 {
			ready = append(ready, i)
		}
	}
	orderedIdx := make([]int, 0, n)
	for len(ready) > 0 {
		slices.Sort(ready)
		cur := ready[0]
		ready = ready[1:]
		orderedIdx = append(orderedIdx, cur)
		for _, child := range adj[cur] {
			inDegree[child]--
			if inDegree[child] == 0 {
				ready = append(ready, child)
			}
		}
	}

	if len(orderedIdx) < n {
		cycles := findExportCycles(refs)
		for _, cyc := range cycles {
			names := make([]string, len(cyc))
			for i, idx := range cyc {
				names[i] = cleanTables[idx]
			}
			msg := fmt.Sprintf("检测到循环外键依赖 (%s)，无法确定安全的建表与写入顺序", strings.Join(names, " -> "))
			for _, idx := range cyc {
				addUnsupported(cleanTables[idx], msg)
			}
		}
		// Fallback if any non-cycle node was still blocked behind a cycle: attach to plan in original order.
		plan.Specs = origSpecs
	} else {
		plan.Specs = make([]*driver.ExportTableSpec, len(orderedIdx))
		for i, idx := range orderedIdx {
			plan.Specs[i] = specMap[cleanTables[idx]]
		}
	}

	for _, tbl := range cleanTables {
		if reasons := unsupportedMap[tbl]; len(reasons) > 0 {
			plan.UnsupportedObjects = append(plan.UnsupportedObjects, dto.ExportUnsupportedObject{
				Table:   tbl,
				Reasons: reasons,
			})
		}
	}
	for p := range extParentSet {
		plan.ExternalFKParents = append(plan.ExternalFKParents, p)
	}
	slices.Sort(plan.ExternalFKParents)
	for p := range crossSchemaSet {
		plan.CrossSchemaFKParents = append(plan.CrossSchemaFKParents, p)
	}
	slices.Sort(plan.CrossSchemaFKParents)

	if len(nonTxTables) > 0 {
		plan.SnapshotWarnings = append(plan.SnapshotWarnings, fmt.Sprintf(
			"所选包含非事务存储引擎表 (%s)，单连接只读快照无法保证非事务表与事务表之间的一致性；此导出面向所选表迁移，不替代整库逻辑备份工具",
			strings.Join(nonTxTables, ", "),
		))
	}
	if hasPGSequences {
		plan.SnapshotWarnings = append(plan.SnapshotWarnings,
			"PostgreSQL 序列状态 (last_value, is_called) 不受表数据 MVCC 读快照约束，导出文件记录的是读取序列瞬间的观察值",
		)
	}
	if hasOracleIdentity {
		plan.SnapshotWarnings = append(plan.SnapshotWarnings,
			"Oracle 身份列恢复后将通过 START WITH LIMIT VALUE 从已装载数据继续发号 (不消耗源库 NEXTVAL)；ALL_SEQUENCES.LAST_NUMBER 受序列缓存影响，不能代表精确下一发号值",
		)
	}
	for _, w := range specWarnings {
		if !slices.Contains(plan.SnapshotWarnings, w) {
			plan.SnapshotWarnings = append(plan.SnapshotWarnings, w)
		}
	}

	plan.CanExport = len(plan.UnsupportedObjects) == 0
	return plan
}

// findExportCycles returns strongly connected components with >1 member (Tarjan's algorithm).
func findExportCycles(refs [][]int) [][]int {
	n := len(refs)
	index := make([]int, n)
	low := make([]int, n)
	onStack := make([]bool, n)
	for i := range index {
		index[i] = -1
	}
	var stack []int
	var cycles [][]int
	nextIdx := 0

	var dfs func(v int)
	dfs = func(v int) {
		index[v] = nextIdx
		low[v] = nextIdx
		nextIdx++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range refs[v] {
			if index[w] < 0 {
				dfs(w)
				if low[w] < low[v] {
					low[v] = low[w]
				}
			} else if onStack[w] && index[w] < low[v] {
				low[v] = index[w]
			}
		}
		if low[v] != index[v] {
			return
		}
		var comp []int
		for {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[w] = false
			comp = append(comp, w)
			if w == v {
				break
			}
		}
		if len(comp) > 1 {
			slices.Sort(comp)
			cycles = append(cycles, comp)
		}
	}
	for i := 0; i < n; i++ {
		if index[i] < 0 {
			dfs(i)
		}
	}
	slices.SortFunc(cycles, func(a, b []int) int { return a[0] - b[0] })
	return cycles
}

type countingWriter struct {
	w       io.Writer
	written atomic.Int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	if n > 0 {
		cw.written.Add(int64(n))
	}
	return n, err
}

// ExportTablesSQL executes a streaming 4-phase SQL export on the caller-provided dedicated connection.
// It opens a consistent read snapshot, re-verifies exportability and topological ordering before
// creating any temporary file, streams rows with dual row+byte batch caps, flushes+syncs+atomically
// replaces FilePath, and removes the temporary file on any cancellation or error.
func ExportTablesSQL(ctx context.Context, conn driver.Conn, opts ExportOptions) (dto.TransferResult, error) {
	start := time.Now()
	result := dto.TransferResult{
		TaskID:   opts.TaskID,
		Kind:     dto.TransferKindExportSQL,
		FilePath: opts.FilePath,
	}

	isCanceled := func() bool {
		if opts.CancelRequested != nil && opts.CancelRequested.Load() {
			return true
		}
		return ctx.Err() != nil
	}

	cleanTables, batchRows, maxBatchBytes, appErr := ValidateExportArgs(
		opts.Dialect, opts.Tables, opts.IncludeDDL, opts.IncludeData, opts.IncludeDropTable, opts.BatchRows, opts.MaxBatchBytes,
	)
	if appErr != nil {
		return result, appErr
	}
	if strings.TrimSpace(opts.FilePath) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "导出目标文件路径不能为空", "")
	}
	if opts.Dialect == dto.EngineSQLite && strings.TrimSpace(opts.SourceFilePath) != "" &&
		sameFilePathIdentity(opts.SourceFilePath, opts.FilePath) {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "导出目标文件路径不能与源 SQLite 数据库文件相同，避免覆盖源库", opts.FilePath)
	}
	qExec, hasQueryExec := conn.(driver.QueryExecutor)
	rowStreamerCheck, hasRowStreamerCheck := conn.(driver.TableExportRowStreamer)
	snapStarter, hasSnapStarter := conn.(driver.ExportSnapshotStarter)
	_ = rowStreamerCheck
	if !hasQueryExec && !(hasRowStreamerCheck && hasSnapStarter) {
		return result, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持流式导出查询", string(opts.Dialect))
	}

	dialect := opts.Dialect
	db := opts.Database
	schema := opts.Schema
	if dialect == dto.EngineOracle && strings.TrimSpace(schema) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
	}
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	if dialect == dto.EngineSQLite && db == "" {
		db = "main"
	}

	// Open single-connection consistent read snapshot BEFORE inspecting specs and streaming rows.
	// Drivers implementing ExportSnapshotStarter (such as Oracle using session.BeginTx +
	// SET TRANSACTION READ ONLY) manage the read-only snapshot transaction directly without exposing Conn.Exec.
	var (
		cleanupSnapshot func()
		snapErr         error
	)
	if hasSnapStarter {
		cleanupSnapshot, snapErr = snapStarter.BeginExportSnapshot(ctx)
	} else {
		cleanupSnapshot, snapErr = beginExportSnapshot(ctx, qExec, dialect)
	}
	if snapErr != nil {
		if isCanceled() {
			result.Status = dto.TransferStatusCanceled
			result.DurationMs = time.Since(start).Milliseconds()
			return result, nil
		}
		return result, wrapDriverErr(conn, snapErr, "开启导出只读一致快照失败")
	}
	if cleanupSnapshot != nil {
		defer cleanupSnapshot()
	}

	// For PostgreSQL, acquire ACCESS SHARE locks in deterministic sorted order BEFORE the first
	// query establishes the REPEATABLE READ snapshot (matching pg_dump), preventing concurrent TRUNCATE
	// from making a table appear empty.
	if dialect == dto.EnginePostgres {
		if lockErr := lockPGExportTablesAccessShare(ctx, qExec, schema, cleanTables); lockErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, lockErr, "锁定 PostgreSQL 导出表只读快照失败")
		}
	}

	plan, err := InspectExportPlan(ctx, conn, dialect, db, schema, cleanTables, opts.IncludeDDL, opts.IncludeData)
	if err != nil {
		if isCanceled() {
			result.Status = dto.TransferStatusCanceled
			result.DurationMs = time.Since(start).Milliseconds()
			return result, nil
		}
		return result, wrapDriverErr(conn, err, "检查导出表结构失败")
	}
	result.SnapshotWarnings = append([]string(nil), plan.SnapshotWarnings...)
	if len(plan.ExternalFKParents) > 0 || len(plan.CrossSchemaFKParents) > 0 {
		prereqs := make([]string, 0, len(plan.ExternalFKParents)+len(plan.CrossSchemaFKParents))
		prereqs = append(prereqs, plan.ExternalFKParents...)
		prereqs = append(prereqs, plan.CrossSchemaFKParents...)
		result.ExternalFKPrerequisites = prereqs
	}

	if !plan.CanExport {
		var details []string
		for _, u := range plan.UnsupportedObjects {
			details = append(details, fmt.Sprintf("%s: %s", u.Table, strings.Join(u.Reasons, "; ")))
		}
		return result, dto.NewAppError(
			dto.ErrUnsupported,
			"存在不支持导出或存在循环外键依赖的对象，已取消导出 (未生成文件)",
			strings.Join(details, " | "),
		)
	}

	if isCanceled() {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}

	// Create unique temp file in destination directory so final replace is atomic on the same volume.
	targetDir := filepath.Dir(opts.FilePath)
	if info, statErr := os.Stat(targetDir); statErr != nil || !info.IsDir() {
		return result, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("导出目标目录不存在: %s", targetDir), "")
	}
	tmpFile, err := os.CreateTemp(targetDir, ".hesper-export-*.tmp")
	if err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "无法在目标目录创建临时导出文件", err.Error())
	}
	tmpPath := tmpFile.Name()
	committedFile := false
	defer func() {
		if !committedFile {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	cw := &countingWriter{w: tmpFile}
	bw := bufio.NewWriterSize(cw, 256*1024)
	var rowsExported int64
	completedTables := 0
	totalTables := len(plan.Specs)

	var lastEmit time.Time
	emitProgress := func(status dto.TransferStatus, curObj string, force bool) {
		if opts.OnProgress == nil {
			return
		}
		now := time.Now()
		if !force && !lastEmit.IsZero() && now.Sub(lastEmit) < 100*time.Millisecond {
			return
		}
		lastEmit = now
		opts.OnProgress(dto.TransferProgressEvent{
			TaskID:          opts.TaskID,
			Kind:            dto.TransferKindExportSQL,
			Status:          status,
			CurrentObject:   curObj,
			CompletedTables: completedTables,
			TotalTables:     totalTables,
			RowsProcessed:   rowsExported,
			BytesProcessed:  cw.written.Load() + int64(bw.Buffered()),
		})
	}
	emitProgress(dto.TransferStatusRunning, "", true)

	// Header comments (source dialect/database/schema, no schema remapping note, prerequisites & warnings).
	if err := writeExportHeader(bw, dialect, db, schema, totalTables, result.ExternalFKPrerequisites, result.SnapshotWarnings); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "写入导出文件头失败", err.Error())
	}

	// Phase 1: Reverse-topological DROP TABLE IF EXISTS (children before parents).
	if opts.IncludeDDL && opts.IncludeDropTable {
		phase1Header := "-- Phase 1: DROP TABLE (reverse dependency order)\n"
		if dialect == dto.EngineOracle {
			phase1Header = "-- Phase 1: DROP TABLE (reverse dependency order; DROP TABLE IF EXISTS requires Oracle 23ai+)\n"
		}
		if _, err := bw.WriteString(phase1Header); err != nil {
			return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
		}
		for i := len(plan.Specs) - 1; i >= 0; i-- {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			spec := plan.Specs[i]
			dropTarget := ExportTableIdent(dialect, spec.Schema, spec.Table)
			if _, err := fmt.Fprintf(bw, "DROP TABLE IF EXISTS %s;\n", dropTarget); err != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 DROP 语句失败", err.Error())
			}
		}
		if _, err := bw.WriteString("\n"); err != nil {
			return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
		}
	}

	// Phase 2: Topological CREATE TABLE + Pre/Post SERIAL sequences + StandaloneIndexes.
	if opts.IncludeDDL {
		if _, err := bw.WriteString("-- Phase 2: CREATE TABLE and standalone indexes (dependency order)\n"); err != nil {
			return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
		}
		for _, spec := range plan.Specs {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			emitProgress(dto.TransferStatusRunning, spec.Table, false)
			for _, seq := range spec.PreTableSequences {
				if strings.TrimSpace(seq.CreateSQL) == "" {
					continue
				}
				if err := writeBoundedDDLStmt(bw, spec.Table, "序列建表 DDL", ensureTrailingSemicolon(seq.CreateSQL)); err != nil {
					return result, err
				}
			}
			if strings.TrimSpace(spec.CreateTableSQL) != "" {
				if err := writeBoundedDDLStmt(bw, spec.Table, "建表 DDL", ensureTrailingSemicolon(spec.CreateTableSQL)); err != nil {
					return result, err
				}
			}
			for _, alter := range spec.PostTableAlterSeqs {
				if strings.TrimSpace(alter) == "" {
					continue
				}
				if err := writeBoundedDDLStmt(bw, spec.Table, "序列归属 DDL", ensureTrailingSemicolon(alter)); err != nil {
					return result, err
				}
			}
			for _, idxSQL := range spec.StandaloneIndexes {
				if strings.TrimSpace(idxSQL) == "" {
					continue
				}
				if err := writeBoundedDDLStmt(bw, spec.Table, "独立索引 DDL", ensureTrailingSemicolon(idxSQL)); err != nil {
					return result, err
				}
			}
			if _, err := bw.WriteString("\n"); err != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
			}
		}
	}

	// Phase 3: Topological batched INSERT statements (skip generated columns, PG OVERRIDING SYSTEM VALUE).
	if opts.IncludeData {
		if _, err := bw.WriteString("-- Phase 3: INSERT data (dependency order)\n"); err != nil {
			return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
		}
		wrapMySQLNoAutoZero := false
		if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
			for _, sp := range plan.Specs {
				for _, col := range sp.Columns {
					if col.AutoIncrement {
						wrapMySQLNoAutoZero = true
						break
					}
				}
				if wrapMySQLNoAutoZero {
					break
				}
			}
		}
		if wrapMySQLNoAutoZero {
			if _, err := bw.WriteString("SET @hesper_old_sql_mode = @@SESSION.sql_mode;\nSET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@SESSION.sql_mode, ''), 'NO_AUTO_VALUE_ON_ZERO');\n\n"); err != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 MySQL NO_AUTO_VALUE_ON_ZERO 会话设置失败", err.Error())
			}
		}
		rowStreamer, hasRowStreamer := conn.(driver.TableExportRowStreamer)
		for _, spec := range plan.Specs {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			emitProgress(dto.TransferStatusRunning, spec.Table, true)

			insertCols := make([]driver.ExportColumnSpec, 0, len(spec.Columns))
			colNames := make([]string, 0, len(spec.Columns))
			quotedCols := make([]string, 0, len(spec.Columns))
			hasAlwaysIdentity := false
			for _, col := range spec.Columns {
				if col.IsGenerated {
					continue
				}
				insertCols = append(insertCols, col)
				colNames = append(colNames, col.Name)
				quotedCols = append(quotedCols, QuoteIdent(dialect, col.Name))
				if dialect == dto.EnginePostgres && strings.EqualFold(col.IdentityKind, "always") {
					hasAlwaysIdentity = true
				}
			}
			if len(insertCols) == 0 {
				completedTables++
				continue
			}

			emitTbl := ExportTableIdent(dialect, spec.Schema, spec.Table)
			readTbl := QualifyTable(dialect, spec.Database, spec.Schema, spec.Table)
			colList := strings.Join(quotedCols, ", ")
			var insertPrefix string
			if hasAlwaysIdentity {
				insertPrefix = fmt.Sprintf("INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE VALUES\n", emitTbl, colList)
			} else {
				insertPrefix = fmt.Sprintf("INSERT INTO %s (%s) VALUES\n", emitTbl, colList)
			}

			var stream driver.RowStream
			if hasRowStreamer {
				stream, err = rowStreamer.StreamTableForExport(ctx, spec.Database, spec.Schema, spec.Table, colNames)
			} else {
				selectSQL := fmt.Sprintf("SELECT %s FROM %s", colList, readTbl)
				stream, err = qExec.Query(ctx, driver.BoundStatement{SQL: selectSQL})
			}
			if err != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, err, fmt.Sprintf("读取表 %s 数据失败", spec.Table))
			}

			streamCols := stream.Columns()
			if len(streamCols) < len(insertCols) {
				streamCols = make([]dto.ColumnMeta, len(insertCols))
				for i, c := range insertCols {
					streamCols[i] = dto.ColumnMeta{Name: c.Name, DatabaseType: c.DatabaseType, Kind: c.Kind}
				}
			} else {
				// Copy and backfill DatabaseType from inspected ExportColumnSpec when omitted by the stream.
				enriched := make([]dto.ColumnMeta, len(insertCols))
				for i, c := range insertCols {
					enriched[i] = streamCols[i]
					if enriched[i].DatabaseType == "" {
						enriched[i].DatabaseType = c.DatabaseType
					}
					if enriched[i].Name == "" {
						enriched[i].Name = c.Name
					}
				}
				streamCols = enriched
			}

			var batchBuf strings.Builder
			batchCount := 0
			var tableRowNum int64

			flushBatch := func() error {
				if batchCount == 0 {
					return nil
				}
				batchBuf.WriteString(";\n")
				if _, wErr := bw.WriteString(batchBuf.String()); wErr != nil {
					return dto.NewAppError(dto.ErrInternal, "写入导出 INSERT 语句失败", wErr.Error())
				}
				batchBuf.Reset()
				batchCount = 0
				return nil
			}

			var tupleBuf strings.Builder
			for {
				if isCanceled() {
					_ = stream.Close()
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}

				rowBlobs := make(map[string][]byte)
				blobSeq := 0
				captureBlob := func(_, _ string, data []byte) string {
					blobSeq++
					ref := "b" + strconv.Itoa(blobSeq)
					cp := make([]byte, len(data))
					copy(cp, data)
					rowBlobs[ref] = cp
					return ref
				}

				row, ok, nextErr := stream.Next(captureBlob)
				if nextErr != nil {
					_ = stream.Close()
					if isCanceled() {
						result.Status = dto.TransferStatusCanceled
						result.DurationMs = time.Since(start).Milliseconds()
						return result, nil
					}
					return result, wrapDriverErr(conn, nextErr, fmt.Sprintf("流式读取表 %s 第 %d 行失败", spec.Table, tableRowNum+1))
				}
				if !ok {
					break
				}
				tableRowNum++
				if len(row) < len(insertCols) {
					_ = stream.Close()
					return result, dto.NewAppError(
						dto.ErrInternal,
						fmt.Sprintf("表 %s 第 %d 行返回列数不足 (%d < %d)", spec.Table, tableRowNum, len(row), len(insertCols)),
						"",
					)
				}

				if dialect == dto.EngineOracle {
					rowStmt, fmtErr := formatOracleRowStatement(emitTbl, colList, row[:len(insertCols)], streamCols, rowBlobs)
					// Release per-row blob references immediately after formatting this row.
					rowBlobs = nil
					if fmtErr != nil {
						_ = stream.Close()
						return result, fmtErr
					}
					if len(rowStmt) > ImportMaxStmtBytes {
						_ = stream.Close()
						return result, dto.NewAppError(
							dto.ErrStatementTooLarge,
							fmt.Sprintf(
								"表 %s 第 %d 行编码后的单条 INSERT 语句大小 (%d 字节) 超过上限 (%d 字节)，已终止导出以确保文件可被流式导入",
								spec.Table, tableRowNum, len(rowStmt), ImportMaxStmtBytes,
							),
							fmt.Sprintf("table=%s row=%d bytes=%d limit=%d", spec.Table, tableRowNum, len(rowStmt), ImportMaxStmtBytes),
						)
					}
					if _, wErr := bw.WriteString(rowStmt); wErr != nil {
						_ = stream.Close()
						return result, dto.NewAppError(dto.ErrInternal, "写入 Oracle INSERT 语句失败", wErr.Error())
					}
					rowsExported++
					emitProgress(dto.TransferStatusRunning, spec.Table, false)
					continue
				}

				tupleBuf.Reset()
				tupleBuf.WriteByte('(')
				for i := range insertCols {
					if i > 0 {
						tupleBuf.WriteString(", ")
					}
					lit, fmtErr := FormatCellLiteral(dialect, row[i], streamCols[i], rowBlobs)
					if fmtErr != nil {
						_ = stream.Close()
						return result, fmtErr
					}
					tupleBuf.WriteString(lit)
				}
				tupleBuf.WriteByte(')')
				rowTuple := tupleBuf.String()
				// Release per-row blob references immediately after formatting this row.
				rowBlobs = nil

				singleStmtBytes := len(insertPrefix) + len(rowTuple) + 2 // ";\n"
				if singleStmtBytes > ImportMaxStmtBytes {
					_ = stream.Close()
					return result, dto.NewAppError(
						dto.ErrStatementTooLarge,
						fmt.Sprintf(
							"表 %s 第 %d 行编码后的单条 INSERT 语句大小 (%d 字节) 超过上限 (%d 字节)，已终止导出以确保文件可被流式导入",
							spec.Table, tableRowNum, singleStmtBytes, ImportMaxStmtBytes,
						),
						fmt.Sprintf("table=%s row=%d bytes=%d limit=%d", spec.Table, tableRowNum, singleStmtBytes, ImportMaxStmtBytes),
					)
				}

				if batchCount > 0 && (batchCount >= batchRows || batchBuf.Len()+2+len(rowTuple)+2 > maxBatchBytes) {
					if fErr := flushBatch(); fErr != nil {
						_ = stream.Close()
						return result, fErr
					}
				}
				if batchCount == 0 {
					batchBuf.WriteString(insertPrefix)
				} else {
					batchBuf.WriteString(",\n")
				}
				batchBuf.WriteString(rowTuple)
				batchCount++
				rowsExported++
				emitProgress(dto.TransferStatusRunning, spec.Table, false)
			}

			if closeErr := stream.Close(); closeErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, closeErr, fmt.Sprintf("关闭表 %s 数据游标失败", spec.Table))
			}
			if fErr := flushBatch(); fErr != nil {
				return result, fErr
			}
			if tableRowNum > 0 {
				if _, wErr := bw.WriteString("\n"); wErr != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", wErr.Error())
				}
			}
			completedTables++
			emitProgress(dto.TransferStatusRunning, spec.Table, true)
		}
		if wrapMySQLNoAutoZero {
			if _, err := bw.WriteString("SET SESSION sql_mode = @hesper_old_sql_mode;\n\n"); err != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 MySQL sql_mode 恢复语句失败", err.Error())
			}
		}
		if dialect == dto.EngineOracle && rowsExported > 0 {
			// Explicitly commit Phase 3 DML before Phase 4 DDL (triggers / identity alters)
			// so Oracle import enters Phase 4 with an idle transaction.
			if _, err := bw.WriteString("COMMIT;\n\n"); err != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 Oracle COMMIT 语句失败", err.Error())
			}
		}
	} else {
		completedTables = totalTables
	}

	// Phase 4: Post-Data (triggers + exact sequence state restore, ONLY when IncludeDDL == true).
	if opts.IncludeDDL {
		wrotePostHeader := false
		ensurePostHeader := func() error {
			if wrotePostHeader {
				return nil
			}
			wrotePostHeader = true
			_, err := bw.WriteString("-- Phase 4: Post-data triggers and sequence state restore\n")
			return err
		}
		for _, spec := range plan.Specs {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			for ti, trig := range spec.PostDataTriggers {
				trimmed := strings.TrimSpace(trig)
				if trimmed == "" {
					continue
				}
				if err := ensurePostHeader(); err != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
				}
				trigMode := ""
				if ti < len(spec.PostDataTriggerModes) {
					trigMode = strings.TrimSpace(spec.PostDataTriggerModes[ti])
				}
				if err := writeTriggerDDL(bw, dialect, spec.Table, trimmed, trigMode); err != nil {
					return result, err
				}
			}
			if dialect == dto.EnginePostgres {
				for _, seq := range spec.PostDataSequences {
					if err := ensurePostHeader(); err != nil {
						return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
					}
					seqSchema := seq.Schema
					if seqSchema == "" {
						seqSchema = spec.Schema
					}
					if seqSchema == "" {
						seqSchema = "public"
					}
					regclassIdent := QuoteIdent(dto.EnginePostgres, seqSchema) + "." + QuoteIdent(dto.EnginePostgres, seq.Name)
					if _, err := fmt.Fprintf(bw, "SELECT pg_catalog.setval(%s, %d, %t);\n", FormatPostgresStringLiteral(regclassIdent), seq.LastValue, seq.IsCalled); err != nil {
						return result, dto.NewAppError(dto.ErrInternal, "写入 PostgreSQL 序列状态恢复语句失败", err.Error())
					}
				}
			}
			if dialect == dto.EngineSQLite && spec.SQLiteSeqValue != nil {
				if err := ensurePostHeader(); err != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
				}
				lit := FormatSingleQuotedLiteral(spec.Table)
				if _, err := fmt.Fprintf(bw, "DELETE FROM sqlite_sequence WHERE name = %s;\n", lit); err != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入 SQLite 序列重置语句失败", err.Error())
				}
				if _, err := fmt.Fprintf(bw, "INSERT INTO sqlite_sequence(name, seq) VALUES (%s, %d);\n", lit, *spec.SQLiteSeqValue); err != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入 SQLite 序列恢复语句失败", err.Error())
				}
			}
			for _, alter := range spec.PostDataAlters {
				trimmed := strings.TrimSpace(alter)
				if trimmed == "" {
					continue
				}
				if err := ensurePostHeader(); err != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入导出文件失败", err.Error())
				}
				if err := writeBoundedDDLStmt(bw, spec.Table, "后置结构调整 DDL", ensureTrailingSemicolon(trimmed)); err != nil {
					return result, err
				}
			}
		}
	}

	if isCanceled() {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}

	if err := bw.Flush(); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "刷新导出文件缓冲区失败", err.Error())
	}
	if err := tmpFile.Sync(); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "同步临时导出文件落盘失败", err.Error())
	}
	if err := tmpFile.Close(); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "关闭临时导出文件失败", err.Error())
	}
	if isCanceled() || (opts.CommitGate != nil && !opts.CommitGate()) {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}
	if err := replaceFileAtomic(tmpPath, opts.FilePath); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "原子替换导出目标文件失败", err.Error())
	}
	committedFile = true

	result.Status = dto.TransferStatusSucceeded
	result.DurationMs = time.Since(start).Milliseconds()
	result.TablesExported = totalTables
	result.RowsExported = rowsExported
	result.BytesWritten = cw.written.Load()
	emitProgress(dto.TransferStatusSucceeded, "", true)
	return result, nil
}

func beginExportSnapshot(ctx context.Context, qExec driver.QueryExecutor, dialect dto.EngineType) (func(), error) {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		// Must set REPEATABLE READ before START TRANSACTION WITH CONSISTENT SNAPSHOT so MySQL
		// does not ignore WITH CONSISTENT SNAPSHOT when session/global default is READ COMMITTED.
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"}); err != nil {
			return func() {}, err
		}
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY"}); err != nil {
			return func() {}, err
		}
		return func() {
			rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = qExec.Exec(rbCtx, driver.BoundStatement{SQL: "ROLLBACK"})
		}, nil

	case dto.EnginePostgres:
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"}); err != nil {
			return func() {}, err
		}
		return func() {
			rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = qExec.Exec(rbCtx, driver.BoundStatement{SQL: "ROLLBACK"})
		}, nil

	case dto.EngineSQLite:
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "PRAGMA query_only = ON"}); err != nil {
			return func() {}, err
		}
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "BEGIN DEFERRED"}); err != nil {
			rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = qExec.Exec(rbCtx, driver.BoundStatement{SQL: "PRAGMA query_only = OFF"})
			return func() {}, err
		}
		return func() {
			rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = qExec.Exec(rbCtx, driver.BoundStatement{SQL: "ROLLBACK"})
			_, _ = qExec.Exec(rbCtx, driver.BoundStatement{SQL: "PRAGMA query_only = OFF"})
		}, nil

	case dto.EngineOracle:
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "SET TRANSACTION READ ONLY"}); err != nil {
			return func() {}, err
		}
		return func() {
			rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = qExec.Exec(rbCtx, driver.BoundStatement{SQL: "ROLLBACK"})
		}, nil

	default:
		return func() {}, nil
	}
}

func writeExportHeader(
	bw *bufio.Writer,
	dialect dto.EngineType,
	db, schema string,
	tableCount int,
	externalFKPrereqs []string,
	snapshotWarnings []string,
) error {
	var sb strings.Builder
	sb.WriteString("-- Hesper Streaming SQL Export\n")
	fmt.Fprintf(&sb, "-- Dialect: %s\n", dialect)
	if db != "" {
		fmt.Fprintf(&sb, "-- Source Database: %s\n", sanitizeCommentLine(db))
	}
	if schema != "" {
		fmt.Fprintf(&sb, "-- Source Schema: %s\n", sanitizeCommentLine(schema))
	}
	fmt.Fprintf(&sb, "-- Selected Tables: %d\n", tableCount)
	sb.WriteString("-- Scope: Same-dialect round-trip migration without schema remapping; qualified identifiers execute verbatim.\n")
	if len(externalFKPrereqs) > 0 {
		fmt.Fprintf(&sb, "-- Restore Prerequisites (external parent tables must exist in target): %s\n", sanitizeCommentLine(strings.Join(externalFKPrereqs, ", ")))
	}
	for _, w := range snapshotWarnings {
		fmt.Fprintf(&sb, "-- Warning: %s\n", sanitizeCommentLine(w))
	}
	sb.WriteString("\n")
	_, err := bw.WriteString(sb.String())
	return err
}

func sanitizeCommentLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func ensureTrailingSemicolon(sqlStr string) string {
	trimmed := strings.TrimRight(sqlStr, " \t\r\n")
	if strings.HasSuffix(trimmed, ";") {
		return trimmed
	}
	return trimmed + ";"
}

func writeBoundedDDLStmt(bw *bufio.Writer, table, label, stmt string) error {
	if len(stmt) > ImportMaxStmtBytes {
		return dto.NewAppError(
			dto.ErrStatementTooLarge,
			fmt.Sprintf("表 %s 的%s大小 (%d 字节) 超过上限 (%d 字节)，已终止导出以确保文件可被流式导入", table, label, len(stmt), ImportMaxStmtBytes),
			fmt.Sprintf("table=%s bytes=%d limit=%d", table, len(stmt), ImportMaxStmtBytes),
		)
	}
	if _, err := fmt.Fprintf(bw, "%s\n", stmt); err != nil {
		return dto.NewAppError(dto.ErrInternal, fmt.Sprintf("写入%s失败", label), err.Error())
	}
	return nil
}

func writeTriggerDDL(bw *bufio.Writer, dialect dto.EngineType, table, ddl, triggerSQLMode string) error {
	if dialect == dto.EngineOracle {
		body := strings.TrimSpace(ddl)
		block := body + "\n/\n"
		if len(block) > ImportMaxStmtBytes {
			return dto.NewAppError(
				dto.ErrStatementTooLarge,
				fmt.Sprintf("表 %s 的触发器 DDL 大小 (%d 字节) 超过上限 (%d 字节)", table, len(block), ImportMaxStmtBytes),
				fmt.Sprintf("table=%s bytes=%d limit=%d", table, len(block), ImportMaxStmtBytes),
			)
		}
		if _, err := bw.WriteString(block); err != nil {
			return dto.NewAppError(dto.ErrInternal, "写入 Oracle 触发器 DDL 失败", err.Error())
		}
		return nil
	}
	if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
		body := strings.TrimRight(ddl, " \t\r\n;")
		if len(body)+1 > ImportMaxStmtBytes {
			return dto.NewAppError(
				dto.ErrStatementTooLarge,
				fmt.Sprintf("表 %s 的触发器 DDL 大小 (%d 字节) 超过上限 (%d 字节)", table, len(body)+1, ImportMaxStmtBytes),
				fmt.Sprintf("table=%s bytes=%d limit=%d", table, len(body)+1, ImportMaxStmtBytes),
			)
		}
		if triggerSQLMode != "" {
			if _, err := fmt.Fprintf(bw, "SET @hesper_trig_sql_mode = @@SESSION.sql_mode;\nSET SESSION sql_mode = %s;\n", FormatSingleQuotedLiteral(triggerSQLMode)); err != nil {
				return dto.NewAppError(dto.ErrInternal, "写入触发器 sql_mode 设置失败", err.Error())
			}
		}
		if strings.Contains(body, ";") || strings.Contains(strings.ToUpper(body), "BEGIN") {
			delim := pickNonCollidingMySQLDelimiter(body)
			if _, err := fmt.Fprintf(bw, "DELIMITER %s\n%s%s\nDELIMITER ;\n", delim, body, delim); err != nil {
				return dto.NewAppError(dto.ErrInternal, "写入触发器 DDL 失败", err.Error())
			}
		} else {
			if _, err := fmt.Fprintf(bw, "%s;\n", body); err != nil {
				return dto.NewAppError(dto.ErrInternal, "写入触发器 DDL 失败", err.Error())
			}
		}
		if triggerSQLMode != "" {
			if _, err := bw.WriteString("SET SESSION sql_mode = @hesper_trig_sql_mode;\n"); err != nil {
				return dto.NewAppError(dto.ErrInternal, "写入触发器 sql_mode 恢复失败", err.Error())
			}
		}
		return nil
	}
	return writeBoundedDDLStmt(bw, table, "触发器 DDL", ensureTrailingSemicolon(ddl))
}

func lockPGExportTablesAccessShare(ctx context.Context, qExec driver.QueryExecutor, schema string, tables []string) error {
	sorted := append([]string(nil), tables...)
	slices.Sort(sorted)
	for _, tbl := range sorted {
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "SAVEPOINT hesper_export_lock"}); err != nil {
			return err
		}
		lockSQL := fmt.Sprintf("LOCK TABLE %s IN ACCESS SHARE MODE", QualifyTable(dto.EnginePostgres, "", schema, tbl))
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: lockSQL}); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && (pe.Code == "42P01" || pe.Code == "42809" || pe.Code == "42501" || pe.Code == "3F000") {
				_, _ = qExec.Exec(ctx, driver.BoundStatement{SQL: "ROLLBACK TO SAVEPOINT hesper_export_lock"})
				_, _ = qExec.Exec(ctx, driver.BoundStatement{SQL: "RELEASE SAVEPOINT hesper_export_lock"})
				continue
			}
			return err
		}
		if _, err := qExec.Exec(ctx, driver.BoundStatement{SQL: "RELEASE SAVEPOINT hesper_export_lock"}); err != nil {
			return err
		}
	}
	return nil
}

func sameFilePathIdentity(srcPath, dstPath string) bool {
	if strings.TrimSpace(srcPath) == "" || strings.TrimSpace(dstPath) == "" {
		return false
	}
	if srcAbs, err1 := filepath.Abs(srcPath); err1 == nil {
		if dstAbs, err2 := filepath.Abs(dstPath); err2 == nil && sameCleanedPath(srcAbs, dstAbs) {
			return true
		}
	}
	if srcEval, err := filepath.EvalSymlinks(srcPath); err == nil {
		if dstEval, err := filepath.EvalSymlinks(dstPath); err == nil {
			if sameCleanedPath(srcEval, dstEval) {
				return true
			}
		} else if dstDirEval, derr := filepath.EvalSymlinks(filepath.Dir(dstPath)); derr == nil {
			if sameCleanedPath(srcEval, filepath.Join(dstDirEval, filepath.Base(dstPath))) {
				return true
			}
		}
	}
	srcInfo, sErr := os.Stat(srcPath)
	dstInfo, dErr := os.Stat(dstPath)
	return sErr == nil && dErr == nil && os.SameFile(srcInfo, dstInfo)
}

func sameCleanedPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func pickNonCollidingMySQLDelimiter(body string) string {
	for _, cand := range []string{"//", "$$", ";;", "$HESPER_DELIM$"} {
		if !strings.Contains(body, cand) {
			return cand
		}
	}
	for i := 1; ; i++ {
		cand := fmt.Sprintf("$HESPER_DELIM_%d$", i)
		if !strings.Contains(body, cand) {
			return cand
		}
	}
}

func wrapDriverErr(conn driver.Conn, err error, fallbackMsg string) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) && ae != nil {
		return ae
	}
	if conn != nil {
		if c := conn.ClassifyError(err, false); c != nil {
			return c
		}
	}
	return dto.NewAppError(dto.ErrInternal, fallbackMsg, err.Error()).WithCause(err)
}
