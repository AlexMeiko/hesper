package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/session"
	"hesper/internal/transfer"
)

const (
	defaultTransferCancelGrace = 1500 * time.Millisecond
	earlyCancelTTL             = 5 * time.Minute
	earlyCancelMaxEntries      = 1024
)

type activeTransferTask struct {
	taskID             string
	connID             string
	db                 string
	expected           driver.SourceRef
	cancelRequested    atomic.Bool
	abortedViaFallback atomic.Bool
	cancelCtx          context.CancelFunc
	done               chan struct{}
	doneOnce           sync.Once

	mu         sync.Mutex
	conn       driver.Conn
	escalating bool
	committing bool
}

func (t *activeTransferTask) tryEnterCommit() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancelRequested.Load() {
		return false
	}
	t.committing = true
	return true
}

func (t *activeTransferTask) setConn(c driver.Conn) {
	t.mu.Lock()
	t.conn = c
	t.mu.Unlock()
}

func (t *activeTransferTask) finish() {
	t.mu.Lock()
	t.conn = nil
	t.mu.Unlock()
	t.doneOnce.Do(func() {
		close(t.done)
	})
}

func (t *activeTransferTask) getConn() driver.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn
}

func (t *activeTransferTask) abortInFlightIfAttached() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conn == nil {
		return false
	}
	t.abortedViaFallback.Store(true)
	if aborter, ok := t.conn.(driver.InFlightAborter); ok {
		aborter.AbortInFlight()
		return true
	}
	return false
}

// TransferService orchestrates streaming SQL export & import tasks over dedicated OperationLeases,
// sharing OperationTargetSnapshot verification, throttled progress notifications, and
// ExecutionCanceler -> AbortInFlight cancellation with single-owner lease cleanup.
type TransferService struct {
	sessMgr          *session.Manager
	inspectSnapshot  func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)
	prepareSSHSecret func(ctx context.Context, connID string, carrier *runtimeSSHSecret)

	mu                sync.Mutex
	onProgress        func(dto.TransferProgressEvent)
	tasks             map[string]*activeTransferTask
	earlyCancels      map[string]time.Time
	cancelGracePeriod time.Duration
	bypassCancelHook  func(ctx context.Context, conn driver.Conn, connID, db string) (bool, error)
}

func NewTransferService(sessMgr *session.Manager) *TransferService {
	return &TransferService{
		sessMgr:           sessMgr,
		tasks:             make(map[string]*activeTransferTask),
		earlyCancels:      make(map[string]time.Time),
		cancelGracePeriod: defaultTransferCancelGrace,
	}
}

func (s *TransferService) SetTargetSnapshotInspector(fn func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)) {
	s.inspectSnapshot = fn
}

func (s *TransferService) SetSSHSecretPreparer(fn func(ctx context.Context, connID string, carrier *runtimeSSHSecret)) {
	s.prepareSSHSecret = fn
}

func (s *TransferService) SetOnProgress(fn func(dto.TransferProgressEvent)) {
	s.mu.Lock()
	s.onProgress = fn
	s.mu.Unlock()
}

// SetCancelGracePeriod adjusts how long CancelTransfer waits for a bypass ExecutionCanceler
// reply before falling back to InFlightAborter.AbortInFlight (primarily for tests).
func (s *TransferService) SetCancelGracePeriod(d time.Duration) {
	s.mu.Lock()
	if d > 0 {
		s.cancelGracePeriod = d
	}
	s.mu.Unlock()
}

// SetBypassCancelHook overrides the bypass ExecutionCanceler call in tests (e.g. to simulate
// bypass cancel failure triggering AbortInFlight fallback on real databases).
func (s *TransferService) SetBypassCancelHook(fn func(ctx context.Context, conn driver.Conn, connID, db string) (bool, error)) {
	s.mu.Lock()
	s.bypassCancelHook = fn
	s.mu.Unlock()
}

func (s *TransferService) emitProgress(evt dto.TransferProgressEvent) {
	s.mu.Lock()
	fn := s.onProgress
	s.mu.Unlock()
	if fn != nil {
		fn(evt)
	}
}

// PreviewExportSQL inspects selected tables via TableExportInspector without creating any PlanStore
// entry or temp file, returning TargetSnapshot, UnsupportedObjects, ExternalFKParents,
// CrossSchemaFKParents, SnapshotWarnings, and CanExport.
func (s *TransferService) PreviewExportSQL(ctx context.Context, req dto.ExportSQLPreviewRequest) (dto.ExportSQLPreview, error) {
	return s.previewExportSQLInternal(ctx, req, nil)
}

// PreviewExportSQLWithSSHSecret runs PreviewExportSQL supplying a runtime SSH password or passphrase.
func (s *TransferService) PreviewExportSQLWithSSHSecret(
	ctx context.Context,
	req dto.ExportSQLPreviewRequest,
	sshSecret string,
	saveSecret bool,
) (dto.ExportSQLPreview, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.previewExportSQLInternal(reqCtx, req, carrier)
}

func (s *TransferService) previewExportSQLInternal(
	ctx context.Context,
	req dto.ExportSQLPreviewRequest,
	carrier *runtimeSSHSecret,
) (dto.ExportSQLPreview, error) {
	if s.inspectSnapshot == nil {
		return dto.ExportSQLPreview{}, dto.NewAppError(dto.ErrInternal, "目标快照服务未初始化", "")
	}
	info, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "读取连接目标快照失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportSQLPreview{}, appErr
	}
	if info.Snapshot.Engine == dto.EngineOracle || info.EffectiveDialect == dto.EngineOracle {
		if strings.TrimSpace(info.Snapshot.Schema) == "" {
			appErr := dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.ExportSQLPreview{}, appErr
		}
	}
	if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.ExportSQLPreview{}, dbErr
		}
	}

	cleanTables, _, _, argErr := transfer.ValidateExportArgs(
		info.EffectiveDialect, req.Tables, req.IncludeDDL, req.IncludeData, false, 0, 0,
	)
	if argErr != nil {
		attachSaveOutcomeToError(argErr, carrier)
		return dto.ExportSQLPreview{}, argErr
	}

	expected := driver.SourceRef{
		ConnectionID:   info.Snapshot.ConnectionID,
		ConfigVersion:  info.Snapshot.ConfigVersion,
		LifecycleEpoch: info.Snapshot.LifecycleEpoch,
		Target: driver.ResolvedTarget{
			Engine:   info.Snapshot.Engine,
			Host:     info.Snapshot.Host,
			Port:     info.Snapshot.Port,
			FilePath: info.Snapshot.FilePath,
			Database: info.Snapshot.Database,
			Schema:   info.Snapshot.Schema,
			ReadOnly: info.Snapshot.ReadOnly,
		},
	}

	ctx = withExpectedConfigVersion(ctx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, req.ConnectionID, carrier)
	}

	lease, err := s.sessMgr.AcquireOperation(ctx, req.ConnectionID, info.Snapshot.Database, &expected)
	if err != nil {
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立导出预览连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportSQLPreview{}, appErr
	}
	defer lease.Release()

	dialect := lease.Conn().Dialect()

	plan, err := transfer.InspectExportPlan(
		lease.Context(),
		lease.Conn(),
		dialect,
		info.Snapshot.Database,
		info.Snapshot.Schema,
		cleanTables,
		req.IncludeDDL,
		req.IncludeData,
	)
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "检查导出表结构失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportSQLPreview{}, appErr
	}

	preview := dto.ExportSQLPreview{
		TargetSnapshot:       info.Snapshot,
		UnsupportedObjects:   plan.UnsupportedObjects,
		ExternalFKParents:    plan.ExternalFKParents,
		CrossSchemaFKParents: plan.CrossSchemaFKParents,
		SnapshotWarnings:     plan.SnapshotWarnings,
		CanExport:            plan.CanExport,
	}
	if carrier != nil {
		preview.CredentialSaved = carrier.credentialSaved.Load()
		preview.SaveWarning = carrier.getSaveWarning()
	}
	return preview, nil
}

// PreviewImportSQL inspects local connection config and reads a bounded head preview (<= 8 KiB / 20 lines)
// of the selected .sql file without reading secrets, dialing SSH, or opening any DB connection.
func (s *TransferService) PreviewImportSQL(ctx context.Context, req dto.ImportSQLPreviewRequest) (dto.ImportSQLPreview, error) {
	if s.inspectSnapshot == nil {
		return dto.ImportSQLPreview{}, dto.NewAppError(dto.ErrInternal, "目标快照服务未初始化", "")
	}
	if strings.TrimSpace(req.FilePath) == "" {
		return dto.ImportSQLPreview{}, dto.NewAppError(dto.ErrInvalidArgument, "请先选择要导入的 SQL 文件", "")
	}
	info, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
	if err != nil {
		return dto.ImportSQLPreview{}, asAppError(err, dto.ErrInternal, "读取连接目标快照失败")
	}
	if info.Snapshot.ReadOnly {
		return dto.ImportSQLPreview{}, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截 SQL 导入操作", "")
	}
	if info.Snapshot.Engine == dto.EngineOracle || info.EffectiveDialect == dto.EngineOracle {
		if strings.TrimSpace(info.Snapshot.Schema) == "" {
			return dto.ImportSQLPreview{}, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入必须指定目标 Schema (Owner)", "")
		}
	}
	if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			return dto.ImportSQLPreview{}, dbErr
		}
	}

	filePrev, err := transfer.ReadBoundedSQLPreview(req.FilePath, transfer.PreviewMaxBytes, transfer.PreviewMaxLines)
	if err != nil {
		return dto.ImportSQLPreview{}, asAppError(err, dto.ErrInternal, "读取 SQL 文件预览失败")
	}

	confirmTarget := deriveImportConfirmTarget(info)

	warnings := []string{
		"脚本中显式限定的库名或 Schema 对象名将按原名执行，不做 Schema 重映射；脚本内的 USE / SET search_path 可能作用于其他库或 Schema",
		"仅在报错前后均确认处于显式事务外、连接健康且服务端返回明确拒绝错误时，“遇错跳过继续”选项才会生效；显式事务内遇错将立即停止并尝试回滚",
	}
	if info.EffectiveDialect == dto.EngineMySQL || info.EffectiveDialect == dto.EngineMariaDB {
		warnings = append(warnings, "MySQL / MariaDB 导入会话将先确认 autocommit=1，并拦截修改 autocommit、XA 及显式事务内的隐式提交 DDL")
	} else if info.EffectiveDialect == dto.EnginePostgres {
		warnings = append(warnings, "PostgreSQL 导入将拦截 COPY ... FROM stdin、psql 元命令以及两阶段提交 (PREPARE TRANSACTION) 语句")
	} else if info.EffectiveDialect == dto.EngineOracle {
		warnings = append(warnings, "Oracle 导入支持标准 SQL 与以独立 / 行结尾的 PL/SQL 块，将拦截 SQL*Plus 客户端指令 (SET DEFINE/SPOOL/@script/&var 等) 以及未提交事务内的隐式提交 DDL")
	}

	return dto.ImportSQLPreview{
		TargetSnapshot:   info.Snapshot,
		FilePath:         req.FilePath,
		FileSizeBytes:    filePrev.FileSizeBytes,
		FileModTimeNs:    filePrev.FileModTimeNs,
		FileHeadSHA256:   filePrev.FileHeadSHA256,
		StartingDB:       info.Snapshot.Database,
		StartingSchema:   info.Snapshot.Schema,
		PreviewText:      filePrev.PreviewText,
		PreviewTruncated: filePrev.Truncated,
		ConfirmTarget:    confirmTarget,
		Warnings:         warnings,
	}, nil
}

// ExportTablesSQL streams selected tables into req.FilePath after verifying TargetSnapshot.
func (s *TransferService) ExportTablesSQL(ctx context.Context, req dto.ExportSQLRequest) (dto.TransferResult, error) {
	return s.exportTablesSQLInternal(ctx, req, nil)
}

// ExportTablesSQLWithSSHSecret runs ExportTablesSQL supplying a runtime SSH password or passphrase.
func (s *TransferService) ExportTablesSQLWithSSHSecret(
	ctx context.Context,
	req dto.ExportSQLRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.exportTablesSQLInternal(reqCtx, req, carrier)
}

func (s *TransferService) exportTablesSQLInternal(
	ctx context.Context,
	req dto.ExportSQLRequest,
	carrier *runtimeSSHSecret,
) (dto.TransferResult, error) {
	expected, snapErr := validateTargetSnapshot(req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot)
	if snapErr != nil {
		attachSaveOutcomeToError(snapErr, carrier)
		return dto.TransferResult{}, snapErr
	}
	if req.TargetSnapshot.Engine == dto.EngineOracle {
		if strings.TrimSpace(req.Schema) == "" && strings.TrimSpace(req.TargetSnapshot.Schema) == "" {
			appErr := dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}
	if req.TargetSnapshot.Engine == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(req.TargetSnapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
	}
	if strings.TrimSpace(req.FilePath) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "导出目标文件路径不能为空", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}

	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			appErr := dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在预览后已被修改，为确保目标安全已拒绝导出，请重新预览", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}

	if _, _, _, argErr := transfer.ValidateExportArgs(
		req.TargetSnapshot.Engine, req.Tables, req.IncludeDDL, req.IncludeData, req.IncludeDropTable, req.BatchRows, req.MaxBatchBytes,
	); argErr != nil {
		attachSaveOutcomeToError(argErr, carrier)
		return dto.TransferResult{}, argErr
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = uuid.NewString()
	}
	effectiveDB := req.Database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	effectiveSchema := req.Schema
	if effectiveSchema == "" {
		effectiveSchema = expected.Target.Schema
	}

	taskCtx, cancelTask := context.WithCancel(ctx)
	task, earlyCanceled, regErr := s.registerTask(taskID, req.ConnectionID, effectiveDB, expected, cancelTask)
	if regErr != nil {
		cancelTask()
		attachSaveOutcomeToError(regErr, carrier)
		return dto.TransferResult{}, regErr
	}
	if earlyCanceled {
		cancelTask()
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindExportSQL,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
		}, nil
	}
	defer func() {
		task.finish()
		s.unregisterTask(taskID)
		cancelTask()
	}()

	acquireCtx := withExpectedConfigVersion(taskCtx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(acquireCtx, req.ConnectionID, carrier)
	}

	lease, err := s.sessMgr.AcquireOperation(acquireCtx, req.ConnectionID, effectiveDB, &expected)
	if err != nil {
		if task.cancelRequested.Load() {
			return dto.TransferResult{
				TaskID:   taskID,
				Kind:     dto.TransferKindExportSQL,
				Status:   dto.TransferStatusCanceled,
				FilePath: req.FilePath,
			}, nil
		}
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立导出专用连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	defer func() {
		// Detach conn and signal done BEFORE releasing lease so CancelTransfer's escalation
		// goroutine can never race AbortInFlight() against lease.Release().
		task.finish()
		lease.Release()
	}()
	task.setConn(lease.Conn())
	if task.cancelRequested.Load() {
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindExportSQL,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
		}, nil
	}

	dialect := lease.Conn().Dialect()
	sourceFilePath := ""
	if dialect == dto.EngineSQLite {
		sourceFilePath = expected.Target.FilePath
	}
	res, err := transfer.ExportTablesSQL(lease.Context(), lease.Conn(), transfer.ExportOptions{
		TaskID:           taskID,
		Dialect:          dialect,
		Database:         effectiveDB,
		Schema:           effectiveSchema,
		Tables:           req.Tables,
		FilePath:         req.FilePath,
		SourceFilePath:   sourceFilePath,
		IncludeDDL:       req.IncludeDDL,
		IncludeData:      req.IncludeData,
		IncludeDropTable: req.IncludeDropTable,
		BatchRows:        req.BatchRows,
		MaxBatchBytes:    req.MaxBatchBytes,
		CancelRequested:  &task.cancelRequested,
		CommitGate:       task.tryEnterCommit,
		OnProgress:       s.emitProgress,
	})
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "流式 SQL 导出失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	if carrier != nil {
		res.CredentialSaved = carrier.credentialSaved.Load()
		res.SaveWarning = carrier.getSaveWarning()
	}
	return res, nil
}

// ImportSQLFile streams req.FilePath into a dedicated physical connection after verifying TargetSnapshot.
func (s *TransferService) ImportSQLFile(ctx context.Context, req dto.ImportSQLRequest) (dto.TransferResult, error) {
	return s.importSQLFileInternal(ctx, req, nil)
}

// ImportSQLFileWithSSHSecret runs ImportSQLFile supplying a runtime SSH password or passphrase.
func (s *TransferService) ImportSQLFileWithSSHSecret(
	ctx context.Context,
	req dto.ImportSQLRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.importSQLFileInternal(reqCtx, req, carrier)
}

func (s *TransferService) importSQLFileInternal(
	ctx context.Context,
	req dto.ImportSQLRequest,
	carrier *runtimeSSHSecret,
) (dto.TransferResult, error) {
	expected, snapErr := validateTargetSnapshot(req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot)
	if snapErr != nil {
		attachSaveOutcomeToError(snapErr, carrier)
		return dto.TransferResult{}, snapErr
	}
	if req.TargetSnapshot.ReadOnly {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截 SQL 导入操作", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	if req.TargetSnapshot.Engine == dto.EngineOracle {
		if strings.TrimSpace(req.Schema) == "" && strings.TrimSpace(req.TargetSnapshot.Schema) == "" {
			appErr := dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入必须指定目标 Schema (Owner)", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}
	if req.TargetSnapshot.Engine == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(req.TargetSnapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
	}
	if strings.TrimSpace(req.FilePath) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "导入文件路径不能为空", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}

	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if liveInfo.Snapshot.ReadOnly {
			appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截 SQL 导入操作", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			appErr := dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在预览后已被修改，为确保目标安全已拒绝导入，请重新预览", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = uuid.NewString()
	}
	effectiveDB := req.Database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	effectiveSchema := req.Schema
	if effectiveSchema == "" {
		effectiveSchema = expected.Target.Schema
	}

	taskCtx, cancelTask := context.WithCancel(ctx)
	task, earlyCanceled, regErr := s.registerTask(taskID, req.ConnectionID, effectiveDB, expected, cancelTask)
	if regErr != nil {
		cancelTask()
		attachSaveOutcomeToError(regErr, carrier)
		return dto.TransferResult{}, regErr
	}
	if earlyCanceled {
		cancelTask()
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindImportSQL,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
		}, nil
	}
	defer func() {
		task.finish()
		s.unregisterTask(taskID)
		cancelTask()
	}()

	acquireCtx := withExpectedConfigVersion(taskCtx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(acquireCtx, req.ConnectionID, carrier)
	}

	lease, err := s.sessMgr.AcquireOperation(acquireCtx, req.ConnectionID, effectiveDB, &expected)
	if err != nil {
		if task.cancelRequested.Load() {
			return dto.TransferResult{
				TaskID:   taskID,
				Kind:     dto.TransferKindImportSQL,
				Status:   dto.TransferStatusCanceled,
				FilePath: req.FilePath,
			}, nil
		}
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立导入专用连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	defer func() {
		// Detach conn and signal done BEFORE releasing lease so CancelTransfer's escalation
		// goroutine can never race AbortInFlight() against lease.Release().
		task.finish()
		lease.Release()
	}()

	if lease.ReadOnly() {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截 SQL 导入操作", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}

	task.setConn(lease.Conn())
	if task.cancelRequested.Load() {
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindImportSQL,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
		}, nil
	}

	dialect := lease.Conn().Dialect()
	res, err := transfer.ImportSQLFile(lease.Context(), lease.Conn(), transfer.ImportOptions{
		TaskID:                 taskID,
		Dialect:                dialect,
		Database:               effectiveDB,
		Schema:                 effectiveSchema,
		FilePath:               req.FilePath,
		ExpectedFileSizeBytes:  req.ExpectedFileSizeBytes,
		ExpectedFileModTimeNs:  req.ExpectedFileModTimeNs,
		ExpectedFileHeadSHA256: req.ExpectedFileHeadSHA256,
		ContinueOnError:        req.ContinueOnError,
		CancelRequested:        &task.cancelRequested,
		AbortedViaFallback:     &task.abortedViaFallback,
		OnProgress:             s.emitProgress,
	})
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "流式 SQL 导入失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	if carrier != nil {
		res.CredentialSaved = carrier.credentialSaved.Load()
		res.SaveWarning = carrier.getSaveWarning()
	}
	return res, nil
}

// --- Streaming Structured Data (CSV / JSON Array / NDJSON) Export & Import ---

// PreviewExportData inspects a single table's columns, exportability, and snapshot warnings
// without creating any temporary file.
func (s *TransferService) PreviewExportData(ctx context.Context, req dto.ExportDataPreviewRequest) (dto.ExportDataPreview, error) {
	return s.previewExportDataInternal(ctx, req, nil)
}

// PreviewExportDataWithSSHSecret runs PreviewExportData supplying a runtime SSH password or passphrase.
func (s *TransferService) PreviewExportDataWithSSHSecret(
	ctx context.Context,
	req dto.ExportDataPreviewRequest,
	sshSecret string,
	saveSecret bool,
) (dto.ExportDataPreview, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.previewExportDataInternal(reqCtx, req, carrier)
}

func (s *TransferService) previewExportDataInternal(
	ctx context.Context,
	req dto.ExportDataPreviewRequest,
	carrier *runtimeSSHSecret,
) (dto.ExportDataPreview, error) {
	if s.inspectSnapshot == nil {
		return dto.ExportDataPreview{}, dto.NewAppError(dto.ErrInternal, "目标快照服务未初始化", "")
	}
	if strings.TrimSpace(req.Table) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "导出表名不能为空", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportDataPreview{}, appErr
	}
	info, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "读取连接目标快照失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportDataPreview{}, appErr
	}
	if info.Snapshot.Engine == dto.EngineOracle || info.EffectiveDialect == dto.EngineOracle {
		if strings.TrimSpace(info.Snapshot.Schema) == "" {
			appErr := dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.ExportDataPreview{}, appErr
		}
	}
	if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.ExportDataPreview{}, dbErr
		}
	}

	expected := driver.SourceRef{
		ConnectionID:   info.Snapshot.ConnectionID,
		ConfigVersion:  info.Snapshot.ConfigVersion,
		LifecycleEpoch: info.Snapshot.LifecycleEpoch,
		Target: driver.ResolvedTarget{
			Engine:   info.Snapshot.Engine,
			Host:     info.Snapshot.Host,
			Port:     info.Snapshot.Port,
			FilePath: info.Snapshot.FilePath,
			Database: info.Snapshot.Database,
			Schema:   info.Snapshot.Schema,
			ReadOnly: info.Snapshot.ReadOnly,
		},
	}

	ctx = withExpectedConfigVersion(ctx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, req.ConnectionID, carrier)
	}

	lease, err := s.sessMgr.AcquireOperation(ctx, req.ConnectionID, info.Snapshot.Database, &expected)
	if err != nil {
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立数据导出预览连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportDataPreview{}, appErr
	}
	defer lease.Release()

	dialect := lease.Conn().Dialect()
	plan, err := transfer.InspectExportDataPlan(
		lease.Context(),
		lease.Conn(),
		dialect,
		info.Snapshot.Database,
		info.Snapshot.Schema,
		req.Table,
	)
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "检查数据导出表结构失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.ExportDataPreview{}, appErr
	}

	preview := dto.ExportDataPreview{
		TargetSnapshot:     info.Snapshot,
		Columns:            plan.Columns,
		UnsupportedReasons: plan.UnsupportedReasons,
		SnapshotWarnings:   plan.SnapshotWarnings,
		CanExport:          plan.CanExport,
	}
	if carrier != nil {
		preview.CredentialSaved = carrier.credentialSaved.Load()
		preview.SaveWarning = carrier.getSaveWarning()
	}
	return preview, nil
}

// ExportTableData streams a single table into CSV, JSON Array, or NDJSON after verifying TargetSnapshot.
func (s *TransferService) ExportTableData(ctx context.Context, req dto.ExportDataRequest) (dto.TransferResult, error) {
	return s.exportTableDataInternal(ctx, req, nil)
}

// ExportTableDataWithSSHSecret runs ExportTableData supplying a runtime SSH password or passphrase.
func (s *TransferService) ExportTableDataWithSSHSecret(
	ctx context.Context,
	req dto.ExportDataRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.exportTableDataInternal(reqCtx, req, carrier)
}

func (s *TransferService) exportTableDataInternal(
	ctx context.Context,
	req dto.ExportDataRequest,
	carrier *runtimeSSHSecret,
) (dto.TransferResult, error) {
	expected, snapErr := validateTargetSnapshot(req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot)
	if snapErr != nil {
		attachSaveOutcomeToError(snapErr, carrier)
		return dto.TransferResult{}, snapErr
	}
	if req.TargetSnapshot.Engine == dto.EngineOracle {
		if strings.TrimSpace(req.Schema) == "" && strings.TrimSpace(req.TargetSnapshot.Schema) == "" {
			appErr := dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}
	if req.TargetSnapshot.Engine == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(req.TargetSnapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
	}
	if strings.TrimSpace(req.FilePath) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "导出目标文件路径不能为空", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}

	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			appErr := dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在预览后已被修改，为确保目标安全已拒绝导出，请重新预览", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}

	if _, _, _, argErr := transfer.ValidateExportDataArgs(
		req.TargetSnapshot.Engine, req.Table, req.Format, req.Columns, req.Delimiter, req.LineEnding,
	); argErr != nil {
		attachSaveOutcomeToError(argErr, carrier)
		return dto.TransferResult{}, argErr
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = uuid.NewString()
	}
	effectiveDB := req.Database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	effectiveSchema := req.Schema
	if effectiveSchema == "" {
		effectiveSchema = expected.Target.Schema
	}

	taskCtx, cancelTask := context.WithCancel(ctx)
	task, earlyCanceled, regErr := s.registerTask(taskID, req.ConnectionID, effectiveDB, expected, cancelTask)
	if regErr != nil {
		cancelTask()
		attachSaveOutcomeToError(regErr, carrier)
		return dto.TransferResult{}, regErr
	}
	if earlyCanceled {
		cancelTask()
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindExportData,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
			Format:   req.Format,
		}, nil
	}
	defer func() {
		task.finish()
		s.unregisterTask(taskID)
		cancelTask()
	}()

	acquireCtx := withExpectedConfigVersion(taskCtx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(acquireCtx, req.ConnectionID, carrier)
	}

	lease, err := s.sessMgr.AcquireOperation(acquireCtx, req.ConnectionID, effectiveDB, &expected)
	if err != nil {
		if task.cancelRequested.Load() {
			return dto.TransferResult{
				TaskID:   taskID,
				Kind:     dto.TransferKindExportData,
				Status:   dto.TransferStatusCanceled,
				FilePath: req.FilePath,
				Format:   req.Format,
			}, nil
		}
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立数据导出专用连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	defer func() {
		// Detach conn and signal done BEFORE releasing lease so CancelTransfer's escalation
		// goroutine can never race AbortInFlight() against lease.Release().
		task.finish()
		lease.Release()
	}()
	task.setConn(lease.Conn())
	if task.cancelRequested.Load() {
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindExportData,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
			Format:   req.Format,
		}, nil
	}

	dialect := lease.Conn().Dialect()
	sourceFilePath := ""
	if dialect == dto.EngineSQLite {
		sourceFilePath = expected.Target.FilePath
	}
	res, err := transfer.ExportTableData(lease.Context(), lease.Conn(), transfer.ExportDataOptions{
		TaskID:          taskID,
		Dialect:         dialect,
		Database:        effectiveDB,
		Schema:          effectiveSchema,
		Table:           req.Table,
		FilePath:        req.FilePath,
		SourceFilePath:  sourceFilePath,
		Format:          req.Format,
		Columns:         req.Columns,
		Delimiter:       req.Delimiter,
		IncludeHeader:   req.IncludeHeader,
		IncludeBOM:      req.IncludeBOM,
		NullToken:       req.NullToken,
		LineEnding:      req.LineEnding,
		PrettyJSON:      req.PrettyJSON,
		CancelRequested: &task.cancelRequested,
		CommitGate:      task.tryEnterCommit,
		OnProgress:      s.emitProgress,
	})
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "流式数据导出失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	if carrier != nil {
		res.CredentialSaved = carrier.credentialSaved.Load()
		res.SaveWarning = carrier.getSaveWarning()
	}
	return res, nil
}

// PreviewImportData inspects bounded file metadata & sample rows (<= 64 KiB / <= 20 rows),
// captures OperationTargetSnapshot, and reuses an already-idle metadata connection via
// TryWithIdleMetaConn (zero secrets, zero SSH dial, zero new DB connections when offline)
// to populate TargetColumns and SuggestedMappings.
func (s *TransferService) PreviewImportData(ctx context.Context, req dto.ImportDataPreviewRequest) (dto.ImportDataPreview, error) {
	if s.inspectSnapshot == nil {
		return dto.ImportDataPreview{}, dto.NewAppError(dto.ErrInternal, "目标快照服务未初始化", "")
	}
	if strings.TrimSpace(req.Table) == "" {
		return dto.ImportDataPreview{}, dto.NewAppError(dto.ErrInvalidArgument, "导入目标表名不能为空", "")
	}
	if strings.TrimSpace(req.FilePath) == "" {
		return dto.ImportDataPreview{}, dto.NewAppError(dto.ErrInvalidArgument, "请先选择要导入的数据文件", "")
	}
	info, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
	if err != nil {
		return dto.ImportDataPreview{}, asAppError(err, dto.ErrInternal, "读取连接目标快照失败")
	}
	if info.Snapshot.ReadOnly {
		return dto.ImportDataPreview{}, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截数据导入操作", "")
	}
	if info.Snapshot.Engine == dto.EngineOracle || info.EffectiveDialect == dto.EngineOracle {
		if strings.TrimSpace(info.Snapshot.Schema) == "" {
			return dto.ImportDataPreview{}, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入必须指定目标 Schema (Owner)", "")
		}
	}
	if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			return dto.ImportDataPreview{}, dbErr
		}
	}

	filePrev, err := transfer.ReadBoundedDataPreview(req.FilePath, req.Format, req.Delimiter, req.HasHeader)
	if err != nil {
		return dto.ImportDataPreview{}, asAppError(err, dto.ErrInternal, "读取数据文件预览失败")
	}

	var targetCols []dto.ColumnDetail
	var metaWarning string
	usedIdleMeta := false
	if s.sessMgr != nil {
		used, idleErr := s.sessMgr.TryWithIdleMetaConn(
			ctx,
			req.ConnectionID,
			info.Snapshot.Database,
			info.Snapshot.LifecycleEpoch,
			func(conn driver.Conn) error {
				cols, fetchErr := loadIdleImportTargetColumns(ctx, conn, info.Snapshot.Database, info.Snapshot.Schema, req.Table)
				if fetchErr != nil {
					var ae *dto.AppError
					if errors.As(fetchErr, &ae) && ae != nil {
						switch ae.Code {
						case dto.ErrSessionLost, dto.ErrConnectionFailed, dto.ErrTunnelFailed:
							return fetchErr
						default:
							metaWarning = fmt.Sprintf("读取目标表 %s 列元数据失败: %s", req.Table, ae.Message)
							return nil
						}
					}
					metaWarning = fmt.Sprintf("读取目标表 %s 列元数据失败: %v", req.Table, fetchErr)
					return nil
				}
				targetCols = cols
				return nil
			},
		)
		usedIdleMeta = used && idleErr == nil
	}

	suggested := transfer.BuildSuggestedDataMappings(
		filePrev.DetectedColumns,
		targetCols,
		filePrev.DetectedFormat,
		req.HasHeader,
	)

	confirmTarget := deriveImportConfirmTarget(info)

	var warnings []string
	if len(filePrev.Warnings) > 0 {
		warnings = append(warnings, filePrev.Warnings...)
	}
	if metaWarning != "" {
		warnings = append(warnings, metaWarning)
	} else if !usedIdleMeta || len(targetCols) == 0 {
		warnings = append(warnings, "当前未复用在线空闲元数据会话，未自动加载目标表列清单；执行导入前仍会从数据库核验所有映射目标列")
	} else {
		for _, tc := range targetCols {
			if strings.TrimSpace(tc.GeneratedKind) != "" || strings.EqualFold(strings.TrimSpace(tc.IdentityKind), "always") {
				warnings = append(warnings, "目标表包含生成列或 GENERATED ALWAYS 身份列，已自动跳过且禁止映射写入")
				break
			}
		}
	}

	switch info.EffectiveDialect {
	case dto.EnginePostgres:
		warnings = append(warnings, "PostgreSQL 未勾选遇错继续时将启用协议级 pgx.CopyFrom 快速批量导入 (单事务原子提交)；勾选遇错继续时将改用保存点隔离的逐行参数化 INSERT")
	case dto.EngineOracle:
		warnings = append(warnings, "Oracle 导入将先申请 ROW SHARE NOWAIT 表锁并使用参数化绑定写入；注意 Oracle 将空字符串视作 NULL")
	}

	return dto.ImportDataPreview{
		TargetSnapshot:    info.Snapshot,
		FilePath:          req.FilePath,
		FileSizeBytes:     filePrev.FileSizeBytes,
		FileModTimeNs:     filePrev.FileModTimeNs,
		FileHeadSHA256:    filePrev.FileHeadSHA256,
		DetectedFormat:    filePrev.DetectedFormat,
		DetectedDelimiter: filePrev.DetectedDelimiter,
		DetectedColumns:   filePrev.DetectedColumns,
		SampleRows:        filePrev.SampleRows,
		TargetColumns:     targetCols,
		SuggestedMappings: suggested,
		ConfirmTarget:     confirmTarget,
		Warnings:          warnings,
		PreviewTruncated:  filePrev.PreviewTruncated,
	}, nil
}

func loadIdleImportTargetColumns(ctx context.Context, conn driver.Conn, db, schema, table string) ([]dto.ColumnDetail, error) {
	if writeInsp, ok := conn.(driver.TableWriteInspector); ok {
		ws, err := writeInsp.InspectWriteSchema(ctx, driver.WriteTarget{
			Database: db,
			Schema:   schema,
			Table:    table,
		}, false)
		if err != nil {
			return nil, err
		}
		cols := make([]dto.ColumnDetail, len(ws.Columns))
		for i, wc := range ws.Columns {
			cols[i] = wc.Detail
		}
		return cols, nil
	}
	if metaInsp, ok := conn.(driver.MetaInspector); ok {
		detail, err := metaInsp.GetTableDetail(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if detail != nil {
			return append([]dto.ColumnDetail(nil), detail.Columns...), nil
		}
	}
	if expInsp, ok := conn.(driver.TableExportInspector); ok {
		spec, err := expInsp.InspectTableForExport(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if spec != nil {
			cols := make([]dto.ColumnDetail, len(spec.Columns))
			for i, c := range spec.Columns {
				genKind := ""
				if c.IsGenerated {
					genKind = "generated"
				}
				dt := c.DatabaseType
				if dt == "" {
					dt = string(c.Kind)
				}
				ins := !c.IsGenerated && !strings.EqualFold(c.IdentityKind, "always")
				cols[i] = dto.ColumnDetail{
					Name:          c.Name,
					DataType:      dt,
					ColumnType:    dt,
					Nullable:      true,
					AutoIncrement: c.AutoIncrement,
					GeneratedKind: genKind,
					IdentityKind:  c.IdentityKind,
					Insertable:    ins,
					Updatable:     ins,
					OrdinalPos:    i + 1,
				}
			}
			return cols, nil
		}
	}
	return nil, nil
}

func deriveImportConfirmTarget(info TargetSnapshotInfo) string {
	confirmTarget := info.Snapshot.Database
	if info.EffectiveDialect == dto.EngineSQLite && strings.TrimSpace(info.ConnectionName) != "" {
		confirmTarget = strings.TrimSpace(info.ConnectionName)
	}
	if confirmTarget == "" {
		confirmTarget = strings.TrimSpace(info.ConnectionName)
	}
	return confirmTarget
}

// ImportTableData streams CSV, JSON Array, or NDJSON data into req.Table on a dedicated physical connection
// after verifying TargetSnapshot, ReadOnly status, and live target column metadata.
func (s *TransferService) ImportTableData(ctx context.Context, req dto.ImportDataRequest) (dto.TransferResult, error) {
	return s.importTableDataInternal(ctx, req, nil)
}

// ImportTableDataWithSSHSecret runs ImportTableData supplying a runtime SSH password or passphrase.
func (s *TransferService) ImportTableDataWithSSHSecret(
	ctx context.Context,
	req dto.ImportDataRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.importTableDataInternal(reqCtx, req, carrier)
}

func (s *TransferService) importTableDataInternal(
	ctx context.Context,
	req dto.ImportDataRequest,
	carrier *runtimeSSHSecret,
) (dto.TransferResult, error) {
	expected, snapErr := validateTargetSnapshot(req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot)
	if snapErr != nil {
		attachSaveOutcomeToError(snapErr, carrier)
		return dto.TransferResult{}, snapErr
	}
	if req.TargetSnapshot.ReadOnly {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截数据导入操作", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	if req.TargetSnapshot.Engine == dto.EngineOracle {
		if strings.TrimSpace(req.Schema) == "" && strings.TrimSpace(req.TargetSnapshot.Schema) == "" {
			appErr := dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入必须指定目标 Schema (Owner)", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
	}
	if req.TargetSnapshot.Engine == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(req.TargetSnapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.TransferResult{}, dbErr
		}
	}
	if strings.TrimSpace(req.FilePath) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "导入文件路径不能为空", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}

	if _, _, _, argErr := transfer.ValidateImportDataArgs(
		req.Table, req.Format, req.Delimiter, req.HasHeader, req.Mappings, req.BatchRows,
	); argErr != nil {
		attachSaveOutcomeToError(argErr, carrier)
		return dto.TransferResult{}, argErr
	}

	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if liveInfo.Snapshot.ReadOnly {
			appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截数据导入操作", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			appErr := dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在预览后已被修改，为确保目标安全已拒绝导入，请重新预览", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.TransferResult{}, appErr
		}
		if strings.EqualFold(strings.TrimSpace(liveInfo.EnvColor), "red") {
			expectedConfirm := deriveImportConfirmTarget(liveInfo)
			if expectedConfirm == "" || req.ConfirmTarget != expectedConfirm {
				appErr := dto.NewAppError(
					dto.ErrInvalidArgument,
					"生产环境 (红色) 数据导入必须提供与目标库/连接完全匹配的确认名称",
					"confirm_target_mismatch",
				)
				attachSaveOutcomeToError(appErr, carrier)
				return dto.TransferResult{}, appErr
			}
		}
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = uuid.NewString()
	}
	effectiveDB := req.Database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	effectiveSchema := req.Schema
	if effectiveSchema == "" {
		effectiveSchema = expected.Target.Schema
	}

	taskCtx, cancelTask := context.WithCancel(ctx)
	task, earlyCanceled, regErr := s.registerTask(taskID, req.ConnectionID, effectiveDB, expected, cancelTask)
	if regErr != nil {
		cancelTask()
		attachSaveOutcomeToError(regErr, carrier)
		return dto.TransferResult{}, regErr
	}
	if earlyCanceled {
		cancelTask()
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindImportData,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
			Format:   req.Format,
		}, nil
	}
	defer func() {
		task.finish()
		s.unregisterTask(taskID)
		cancelTask()
	}()

	acquireCtx := withExpectedConfigVersion(taskCtx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(acquireCtx, req.ConnectionID, carrier)
	}

	lease, err := s.sessMgr.AcquireOperation(acquireCtx, req.ConnectionID, effectiveDB, &expected)
	if err != nil {
		if task.cancelRequested.Load() {
			return dto.TransferResult{
				TaskID:   taskID,
				Kind:     dto.TransferKindImportData,
				Status:   dto.TransferStatusCanceled,
				FilePath: req.FilePath,
				Format:   req.Format,
			}, nil
		}
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立数据导入专用连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	defer func() {
		// Detach conn and signal done BEFORE releasing lease so CancelTransfer's escalation
		// goroutine can never race AbortInFlight() against lease.Release().
		task.finish()
		lease.Release()
	}()

	if lease.ReadOnly() {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截数据导入操作", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}

	task.setConn(lease.Conn())
	if task.cancelRequested.Load() {
		return dto.TransferResult{
			TaskID:   taskID,
			Kind:     dto.TransferKindImportData,
			Status:   dto.TransferStatusCanceled,
			FilePath: req.FilePath,
			Format:   req.Format,
		}, nil
	}

	dialect := lease.Conn().Dialect()
	res, err := transfer.ImportTableData(lease.Context(), lease.Conn(), transfer.ImportDataOptions{
		TaskID:                 taskID,
		Dialect:                dialect,
		Database:               effectiveDB,
		Schema:                 effectiveSchema,
		Table:                  req.Table,
		FilePath:               req.FilePath,
		Format:                 req.Format,
		Delimiter:              req.Delimiter,
		HasHeader:              req.HasHeader,
		NullToken:              req.NullToken,
		EmptyStringAsNull:      req.EmptyStringAsNull,
		Mappings:               req.Mappings,
		BatchRows:              req.BatchRows,
		ContinueOnError:        req.ContinueOnError,
		ExpectedFileSizeBytes:  req.ExpectedFileSizeBytes,
		ExpectedFileModTimeNs:  req.ExpectedFileModTimeNs,
		ExpectedFileHeadSHA256: req.ExpectedFileHeadSHA256,
		CancelRequested:        &task.cancelRequested,
		AbortedViaFallback:     &task.abortedViaFallback,
		OnProgress:             s.emitProgress,
	})
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "流式数据导入失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.TransferResult{}, appErr
	}
	if carrier != nil {
		res.CredentialSaved = carrier.credentialSaved.Load()
		res.SaveWarning = carrier.getSaveWarning()
	}
	return res, nil
}

// CancelTransfer immediately marks taskID canceled so no further statement/table is dispatched,
// sends bypass ExecutionCanceler.CancelInFlight, and falls back to thread-safe InFlightAborter.AbortInFlight
// when bypass cancel fails or exceeds the grace period. Never closes or releases the lease cross-goroutine.
func (s *TransferService) CancelTransfer(_ context.Context, taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false
	}

	s.mu.Lock()
	task, ok := s.tasks[taskID]
	grace := s.cancelGracePeriod
	hook := s.bypassCancelHook
	if !ok {
		// Record a bounded early-cancel tombstone so CancelTransfer arriving before registerTask
		// cancels the task immediately upon admission before any dial or statement execution.
		s.recordEarlyCancelLocked(taskID)
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()

	task.mu.Lock()
	if task.committing {
		// Export atomic target file replacement has already entered the non-cancelable commit window.
		task.mu.Unlock()
		return false
	}
	task.cancelRequested.Store(true)
	conn := task.conn
	if conn == nil {
		task.mu.Unlock()
		// Still dialing / acquiring lease: cancel task context immediately to abort dialing.
		task.cancelCtx()
		return true
	}
	if task.escalating {
		task.mu.Unlock()
		return true
	}
	task.escalating = true
	task.mu.Unlock()

	go s.escalateTaskCancel(task, conn, grace, hook)
	return true
}

// CancelAll signals cancellation to every active transfer task (used on app shutdown).
func (s *TransferService) CancelAll() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.tasks))
	for id := range s.tasks {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.CancelTransfer(context.Background(), id)
	}
}

func (s *TransferService) escalateTaskCancel(
	task *activeTransferTask,
	conn driver.Conn,
	grace time.Duration,
	hook func(ctx context.Context, conn driver.Conn, connID, db string) (bool, error),
) {
	if conn == nil {
		// Task might have attached conn just after CancelTransfer read nil; check once more.
		conn = task.getConn()
		if conn == nil {
			return
		}
	}

	cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var bypassErr error
	bypassAttempted := false

	// Note: driver.ExecutionCanceler.CancelInFlight returns (confirmed bool, err error) where
	// confirmed==false means asynchronous delivery without a server ACK (PostgreSQL CancelRequest
	// ALWAYS returns (false, nil) on success per internal/driver/postgres/postgres.go:501-506).
	// Therefore only bypassErr != nil (or no ExecutionCanceler) escalates immediately to AbortInFlight;
	// a nil error enters the grace window so PG 57014 / MySQL 1317 can arrive cleanly as "canceled".
	if hook != nil {
		bypassAttempted = true
		_, bypassErr = hook(cancelCtx, conn, task.connID, task.db)
	} else if canceler, ok := conn.(driver.ExecutionCanceler); ok {
		bypassAttempted = true
		var controlConn driver.Conn
		var releaseCtrl func(bool)
		if (conn.Dialect() == dto.EngineMySQL || conn.Dialect() == dto.EngineMariaDB) && s.sessMgr != nil {
			// Verify connection target identity has NOT been retargeted before dialing a bypass
			// control connection for KILL QUERY (avoid sending KILL QUERY to a different server!).
			if !s.verifyBypassControlTarget(cancelCtx, task) {
				bypassErr = errors.New("connection target changed or unverifiable before bypass KILL QUERY")
			} else {
				ctrlCtx := withExpectedConfigVersion(cancelCtx, task.expected.ConfigVersion)
				ctrl, rel, ctrlErr := s.sessMgr.AcquireBypassControlConn(ctrlCtx, task.connID, task.db)
				if ctrlErr != nil {
					bypassErr = ctrlErr
				} else {
					controlConn = ctrl
					releaseCtrl = rel
				}
			}
		}
		if bypassErr == nil {
			_, bypassErr = canceler.CancelInFlight(cancelCtx, controlConn)
			if releaseCtrl != nil {
				releaseCtrl(bypassErr != nil)
			}
		}
	}

	if !bypassAttempted || bypassErr != nil {
		task.abortInFlightIfAttached()
		task.cancelCtx()
		return
	}

	// Bypass cancel signal was delivered; wait up to grace period for server-confirmed cancel
	// (e.g. PG 57014 / MySQL 1317) before escalating to AbortInFlight().
	if grace <= 0 {
		grace = defaultTransferCancelGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-task.done:
		return
	case <-timer.C:
		task.abortInFlightIfAttached()
		task.cancelCtx()
	}
}

func (s *TransferService) verifyBypassControlTarget(ctx context.Context, task *activeTransferTask) bool {
	if s.inspectSnapshot == nil {
		return false
	}
	live, err := s.inspectSnapshot(ctx, task.connID, task.db, task.expected.Target.Schema)
	if err != nil {
		return false
	}
	snap := live.Snapshot
	exp := task.expected
	return snap.Engine == exp.Target.Engine &&
		snap.Host == exp.Target.Host &&
		snap.Port == exp.Target.Port &&
		snap.ConfigVersion == exp.ConfigVersion &&
		snap.LifecycleEpoch == exp.LifecycleEpoch
}

func (s *TransferService) recordEarlyCancelLocked(taskID string) {
	now := time.Now()
	if s.earlyCancels == nil {
		s.earlyCancels = make(map[string]time.Time)
	}
	for id, ts := range s.earlyCancels {
		if now.Sub(ts) > earlyCancelTTL {
			delete(s.earlyCancels, id)
		}
	}
	for len(s.earlyCancels) >= earlyCancelMaxEntries {
		var oldestID string
		var oldestTS time.Time
		for id, ts := range s.earlyCancels {
			if oldestID == "" || ts.Before(oldestTS) {
				oldestID = id
				oldestTS = ts
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.earlyCancels, oldestID)
	}
	s.earlyCancels[taskID] = now
}

func (s *TransferService) registerTask(
	taskID, connID, db string,
	expected driver.SourceRef,
	cancelCtx context.CancelFunc,
) (*activeTransferTask, bool, *dto.AppError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts, early := s.earlyCancels[taskID]; early {
		delete(s.earlyCancels, taskID)
		if time.Since(ts) <= earlyCancelTTL {
			return nil, true, nil
		}
	}
	if _, exists := s.tasks[taskID]; exists {
		return nil, false, dto.NewAppError(dto.ErrConcurrencyConflict, fmt.Sprintf("传输任务 %s 已在运行中", taskID), taskID)
	}
	t := &activeTransferTask{
		taskID:    taskID,
		connID:    connID,
		db:        db,
		expected:  expected,
		cancelCtx: cancelCtx,
		done:      make(chan struct{}),
	}
	s.tasks[taskID] = t
	return t, false, nil
}

func (s *TransferService) unregisterTask(taskID string) {
	s.mu.Lock()
	delete(s.tasks, taskID)
	s.mu.Unlock()
}
