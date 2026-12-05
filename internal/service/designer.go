package service

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"hesper/internal/designer"
	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/session"
)

type unknownOutcomeEntry struct {
	gen                  uint64
	allowNotFoundClear   bool
	linkedSourceKey      string             // non-empty on ALTER rename destination: points to original table's key
	linkedSourceTable    string             // original table name to verify as ErrNotFound on same connection
	linkedSourceGen      uint64             // original table's gen recorded at the same rename outcome_unknown
	linkedSourceIdentity *dto.TableIdentity // optional pre-rename physical object identity (PG OID / Oracle ObjectID)
}

// DesignerService orchestrates Table Designer inspection, single-source SQL migration planning,
// and five-state execution over dedicated OperationLeases with OperationTargetSnapshot verification.
type DesignerService struct {
	sessMgr          *session.Manager
	inspectSnapshot  func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)
	prepareSSHSecret func(ctx context.Context, connID string, carrier *runtimeSSHSecret)
	executor         *designer.MigrationExecutor

	opMu              sync.Mutex
	activeOp          map[string]struct{}
	unknownSeq        uint64
	unresolvedUnknown map[string]unknownOutcomeEntry
}

func NewDesignerService(sessMgr *session.Manager) *DesignerService {
	return &DesignerService{
		sessMgr:  sessMgr,
		executor: designer.NewMigrationExecutor(),
	}
}

// SetTargetSnapshotInspector wires ConnectionService.InspectTargetSnapshot so PreviewTableDesign
// and ApplyTableDesign verify physical target metadata without reading secrets on create preview.
func (s *DesignerService) SetTargetSnapshotInspector(fn func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)) {
	s.inspectSnapshot = fn
}

// SetSSHSecretPreparer wires ConnectionService.PrepareRuntimeSSHCredential for SSH-tunneled sessions.
func (s *DesignerService) SetSSHSecretPreparer(fn func(ctx context.Context, connID string, carrier *runtimeSSHSecret)) {
	s.prepareSSHSecret = fn
}

func asciiFoldLower(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			sb.WriteByte(ch + ('a' - 'A'))
		} else {
			sb.WriteByte(ch)
		}
	}
	return sb.String()
}

func normalizeDesignerScopeDB(engine dto.EngineType, db string) string {
	if engine == dto.EngineSQLite {
		trimmed := strings.TrimSpace(db)
		if trimmed == "" || strings.EqualFold(trimmed, "main") {
			return "main"
		}
		return asciiFoldLower(trimmed)
	}
	return db
}

func normalizeDesignerTargetTable(engine dto.EngineType, table string) string {
	if engine == dto.EngineSQLite {
		return asciiFoldLower(table)
	}
	return table
}

func normalizeSQLitePhysicalPath(engine dto.EngineType, rawPath string) (string, bool) {
	if engine != dto.EngineSQLite {
		return rawPath, false
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.EqualFold(trimmed, ":memory:") || strings.HasPrefix(strings.ToLower(trimmed), "file::memory:") {
		return trimmed, false
	}
	cleaned := filepath.Clean(trimmed)
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		cleaned = filepath.Clean(resolved)
	} else {
		// When the SQLite file itself does not exist yet (e.g. symlinked parent dir),
		// resolve symlinks on the parent directory and re-join the base filename.
		dir := filepath.Dir(cleaned)
		base := filepath.Base(cleaned)
		if resolvedDir, dirErr := filepath.EvalSymlinks(dir); dirErr == nil {
			cleaned = filepath.Join(resolvedDir, base)
		}
	}
	return cleaned, true
}

func designerScopeKey(connID, database string, targetID designerTargetIdentity) string {
	normDB := normalizeDesignerScopeDB(targetID.engine, database)
	if cleanPath, shared := normalizeSQLitePhysicalPath(targetID.engine, targetID.filePath); shared {
		return "sqlite-file\x00" + cleanPath + "\x00" + normDB
	}
	return connID + "\x00" + normDB
}

func (s *DesignerService) tryAcquireDesignerScope(
	connID, database string,
	targetID designerTargetIdentity,
	tables ...string,
) (func(), string, dto.ErrorCode) {
	key := designerScopeKey(connID, database, targetID)
	s.opMu.Lock()
	if s.activeOp == nil {
		s.activeOp = make(map[string]struct{})
	}
	if _, busy := s.activeOp[key]; busy {
		s.opMu.Unlock()
		return nil, "", dto.ErrConcurrencyConflict
	}
	for _, tbl := range tables {
		if strings.TrimSpace(tbl) == "" {
			continue
		}
		if entry, blocked := s.unresolvedUnknown[designerTargetKey(targetID, tbl)]; blocked && entry.gen > 0 {
			s.opMu.Unlock()
			return nil, tbl, dto.ErrCommitOutcomeUnknown
		}
	}
	s.activeOp[key] = struct{}{}
	s.opMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.opMu.Lock()
			delete(s.activeOp, key)
			s.opMu.Unlock()
		})
	}, "", ""
}

type designerTargetIdentity struct {
	connID   string
	engine   dto.EngineType
	host     string
	port     int
	filePath string
	database string
	schema   string
}

func designerTargetIdentityFromSnapshot(snap dto.OperationTargetSnapshot) designerTargetIdentity {
	return designerTargetIdentity{
		connID:   snap.ConnectionID,
		engine:   snap.Engine,
		host:     snap.Host,
		port:     snap.Port,
		filePath: snap.FilePath,
		database: normalizeDesignerScopeDB(snap.Engine, snap.Database),
		schema:   normalizeDesignerScopeDB(snap.Engine, snap.Schema),
	}
}

func designerTargetKey(id designerTargetIdentity, table string) string {
	normDB := normalizeDesignerScopeDB(id.engine, id.database)
	normSchema := normalizeDesignerScopeDB(id.engine, id.schema)
	normTbl := normalizeDesignerTargetTable(id.engine, table)
	if cleanPath, shared := normalizeSQLitePhysicalPath(id.engine, id.filePath); shared {
		return fmt.Sprintf("sqlite-file\x00%s\x00%s\x00%s\x00%s", cleanPath, normDB, normSchema, normTbl)
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\x00%s",
		id.connID, id.engine, id.host, id.port, id.filePath, normDB, normSchema, normTbl)
}

type unknownTargetSpec struct {
	table                string
	allowNotFoundClear   bool
	linkedSourceTable    string             // non-empty on ALTER rename destination: links back to origTable recorded in the same event
	linkedSourceIdentity *dto.TableIdentity // optional pre-rename physical TableIdentity
}

func cloneTableIdentity(id *dto.TableIdentity) *dto.TableIdentity {
	if id == nil {
		return nil
	}
	cp := *id
	return &cp
}

func tableIdentityEqual(a, b *dto.TableIdentity) bool {
	if a == nil || b == nil {
		return true
	}
	return a.DatabaseOID == b.DatabaseOID && a.SchemaOID == b.SchemaOID && a.RelationOID == b.RelationOID
}

func (s *DesignerService) markOutcomeUnknown(id designerTargetIdentity, targets ...unknownTargetSpec) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.unresolvedUnknown == nil {
		s.unresolvedUnknown = make(map[string]unknownOutcomeEntry)
	}
	s.unknownSeq++
	gen := s.unknownSeq
	for _, t := range targets {
		if strings.TrimSpace(t.table) == "" {
			continue
		}
		entry := unknownOutcomeEntry{
			gen:                gen,
			allowNotFoundClear: t.allowNotFoundClear,
		}
		if strings.TrimSpace(t.linkedSourceTable) != "" {
			entry.linkedSourceKey = designerTargetKey(id, t.linkedSourceTable)
			entry.linkedSourceTable = t.linkedSourceTable
			entry.linkedSourceGen = gen
			entry.linkedSourceIdentity = cloneTableIdentity(t.linkedSourceIdentity)
		}
		s.unresolvedUnknown[designerTargetKey(id, t.table)] = entry
	}
}

func (s *DesignerService) hasOutcomeUnknown(id designerTargetIdentity, tables ...string) (string, bool) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	for _, tbl := range tables {
		if strings.TrimSpace(tbl) == "" {
			continue
		}
		if entry, blocked := s.unresolvedUnknown[designerTargetKey(id, tbl)]; blocked && entry.gen > 0 {
			return tbl, true
		}
	}
	return "", false
}

func (s *DesignerService) captureOutcomeUnknownEntry(id designerTargetIdentity, table string) unknownOutcomeEntry {
	if strings.TrimSpace(table) == "" {
		return unknownOutcomeEntry{}
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	entry := s.unresolvedUnknown[designerTargetKey(id, table)]
	entry.linkedSourceIdentity = cloneTableIdentity(entry.linkedSourceIdentity)
	return entry
}

func (s *DesignerService) clearOutcomeUnknownIfGen(id designerTargetIdentity, table string, expectedGen uint64, fromNotFound bool, linkedSourceConfirmed bool) {
	if strings.TrimSpace(table) == "" || expectedGen == 0 {
		return
	}
	key := designerTargetKey(id, table)
	s.opMu.Lock()
	if cur, ok := s.unresolvedUnknown[key]; ok && cur.gen == expectedGen {
		if !fromNotFound || cur.allowNotFoundClear {
			delete(s.unresolvedUnknown, key)
			// Release the linked original source table lock ONLY when live LoadTableDesign(newTable)
			// SUCCEEDED, verified on the same connection that origTable is ErrNotFound (and physical
			// TableIdentity matched when available), AND origTable's gen still matches the exact rename event.
			if !fromNotFound && linkedSourceConfirmed && cur.linkedSourceKey != "" && cur.linkedSourceGen > 0 {
				if srcCur, srcOK := s.unresolvedUnknown[cur.linkedSourceKey]; srcOK && srcCur.gen == cur.linkedSourceGen {
					delete(s.unresolvedUnknown, cur.linkedSourceKey)
				}
			}
		}
	}
	s.opMu.Unlock()
}

// LoadTableDesign inspects the live structural metadata of an existing table for the Table Designer.
func (s *DesignerService) LoadTableDesign(ctx context.Context, connID, db, schema, table string) (*dto.TableDesignSpec, error) {
	return s.loadTableDesignInternal(ctx, connID, db, schema, table, nil)
}

// LoadTableDesignWithSSHSecret loads live table structure supplying a runtime SSH password or passphrase.
func (s *DesignerService) LoadTableDesignWithSSHSecret(
	ctx context.Context,
	connID, db, schema, table, sshSecret string,
	saveSecret bool,
) (*dto.TableDesignSpec, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.loadTableDesignInternal(reqCtx, connID, db, schema, table, carrier)
}

func (s *DesignerService) loadTableDesignInternal(
	ctx context.Context,
	connID, db, schema, table string,
	carrier *runtimeSSHSecret,
) (*dto.TableDesignSpec, error) {
	if strings.TrimSpace(connID) == "" || strings.TrimSpace(table) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "连接 ID 与表名不能为空", "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	effectiveDB := db
	effectiveSchema := schema
	isConnReadOnly := false
	targetID := designerTargetIdentity{
		connID:   connID,
		database: effectiveDB,
		schema:   effectiveSchema,
	}
	if s.inspectSnapshot != nil {
		info, err := s.inspectSnapshot(ctx, connID, db, schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return nil, appErr
		}
		if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
			if dbErr := validateSQLiteCleanupDB(db); dbErr != nil {
				attachSaveOutcomeToError(dbErr, carrier)
				return nil, dbErr
			}
			if dbErr := validateSQLiteCleanupDB(info.Snapshot.Database); dbErr != nil {
				attachSaveOutcomeToError(dbErr, carrier)
				return nil, dbErr
			}
		}
		effectiveDB = info.Snapshot.Database
		effectiveSchema = info.Snapshot.Schema
		isConnReadOnly = info.Snapshot.ReadOnly
		targetID = designerTargetIdentityFromSnapshot(info.Snapshot)
		if info.EffectiveDialect == dto.EngineSQLite {
			targetID.engine = dto.EngineSQLite
			targetID.database = normalizeDesignerScopeDB(dto.EngineSQLite, effectiveDB)
		}
		ctx = withExpectedConfigVersion(ctx, info.Snapshot.ConfigVersion)
		if carrier != nil {
			carrier.expectedCfgVer = info.Snapshot.ConfigVersion
		}
	}

	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, connID, carrier)
	}

	// Capture the target's unknown-outcome entry BEFORE live inspection so a stale
	// concurrent LoadTableDesign cannot clear a newer outcome_unknown lock recorded while in flight.
	capturedUnknown := s.captureOutcomeUnknownEntry(targetID, table)

	var spec *dto.TableDesignSpec
	linkedSourceConfirmed := false
	err := s.sessMgr.WithMetaConn(ctx, connID, effectiveDB, func(conn driver.Conn) error {
		insp, ok := conn.(driver.TableDesignInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持表结构设计器探测", string(conn.Dialect()))
		}
		loaded, ierr := insp.InspectTableDesign(ctx, effectiveDB, effectiveSchema, table)
		if ierr != nil {
			return ierr
		}
		if loaded == nil {
			return dto.NewAppError(dto.ErrNotFound, "目标表不存在或不可见", table)
		}
		if loaded.Dialect == "" {
			dialect := conn.Dialect()
			if fact, ferr := conn.ServerFact(ctx); ferr == nil && fact.DetectedType != "" {
				dialect = fact.DetectedType
			}
			loaded.Dialect = dialect
		}
		if isConnReadOnly {
			loaded.ReadOnly = true
		}
		// When reconciling an ALTER rename destination that exists live, verify on the SAME connection
		// that the linked source table is now definitively ErrNotFound AND (when available on both sides)
		// physical TableIdentity matches before allowing the linked source lock to be released!
		if capturedUnknown.gen > 0 && capturedUnknown.linkedSourceTable != "" {
			if tableIdentityEqual(capturedUnknown.linkedSourceIdentity, loaded.TableIdentity) {
				srcLoaded, srcErr := insp.InspectTableDesign(ctx, effectiveDB, effectiveSchema, capturedUnknown.linkedSourceTable)
				if srcErr != nil {
					if asAppError(srcErr, dto.ErrInternal, "").Code == dto.ErrNotFound {
						linkedSourceConfirmed = true
					}
				} else if srcLoaded == nil {
					linkedSourceConfirmed = true
				}
			}
		}
		spec = loaded
		return nil
	})
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "加载表结构设计信息失败")
		if appErr.Code == dto.ErrNotFound {
			// Clear on ErrNotFound ONLY when the target was locked for a CREATE or ALTER rename destination
			// (preventing invisible/missing table lookups from erroneously unlocking in-place ALTERs).
			s.clearOutcomeUnknownIfGen(targetID, table, capturedUnknown.gen, true, false)
		}
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	// Live catalog inspection succeeded: clear the unresolved outcome_unknown lock only if its generation
	// did not advance while this inspection was running (and release linked rename source only if confirmed gone).
	s.clearOutcomeUnknownIfGen(targetID, table, capturedUnknown.gen, false, linkedSourceConfirmed)
	return spec, nil
}

// PreviewTableDesign builds an authoritative single-source migration preview via designer.BuildPlan.
// In create mode, it stays strictly local (no secret reading, no SSH dialing, no DB connection).
// In alter mode, it inspects the live target table via WithMetaConn and checks OriginalFingerprint.
func (s *DesignerService) PreviewTableDesign(ctx context.Context, req dto.TableDesignPlanRequest) (*dto.TableDesignPlan, error) {
	return s.previewTableDesignInternal(ctx, req, nil)
}

// PreviewTableDesignWithSSHSecret previews a table design plan supplying a runtime SSH secret.
func (s *DesignerService) PreviewTableDesignWithSSHSecret(
	ctx context.Context,
	req dto.TableDesignPlanRequest,
	sshSecret string,
	saveSecret bool,
) (*dto.TableDesignPlan, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.previewTableDesignInternal(reqCtx, req, carrier)
}

func (s *DesignerService) previewTableDesignInternal(
	ctx context.Context,
	req dto.TableDesignPlanRequest,
	carrier *runtimeSSHSecret,
) (*dto.TableDesignPlan, error) {
	if s.inspectSnapshot == nil {
		appErr := dto.NewAppError(dto.ErrInternal, "目标快照服务未初始化", "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != dto.TableDesignModeCreate && mode != dto.TableDesignModeAlter {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("无效的表设计模式: %q", req.Mode), "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	info, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "读取目标快照失败")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return nil, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(info.Snapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return nil, dbErr
		}
	}

	effectiveDialect := info.EffectiveDialect
	effectiveDB := info.Snapshot.Database
	effectiveSchema := info.Snapshot.Schema

	// Create mode: strictly local, no secret reading, no SSH dialing, no DB connection!
	if mode == dto.TableDesignModeCreate {
		built, berr := designer.BuildPlan(designer.PlanInput{
			Dialect:        effectiveDialect,
			Database:       effectiveDB,
			Schema:         effectiveSchema,
			Mode:           mode,
			Draft:          req.Draft,
			TargetSnapshot: info.Snapshot,
			ConnectionName: info.ConnectionName,
			ReadOnly:       info.Snapshot.ReadOnly,
		})
		if berr != nil {
			appErr := asAppError(berr, dto.ErrInvalidArgument, "生成建表 SQL 预览失败")
			attachSaveOutcomeToError(appErr, carrier)
			return nil, appErr
		}
		return &built.Plan, nil
	}

	// Alter mode: inspect live table via WithMetaConn pinned to info.Snapshot.ConfigVersion.
	// Preserve exact catalog table names (do not TrimSpace non-blank identifiers).
	origTable := req.OriginalTable
	if strings.TrimSpace(origTable) == "" {
		origTable = req.Draft.Table
	}
	if strings.TrimSpace(origTable) == "" {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, "修改表结构必须指定原表名", "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	ctx = withExpectedConfigVersion(ctx, info.Snapshot.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = info.Snapshot.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, req.ConnectionID, carrier)
	}

	var liveSpec *dto.TableDesignSpec
	err = s.sessMgr.WithMetaConn(ctx, req.ConnectionID, effectiveDB, func(conn driver.Conn) error {
		if fact, ferr := conn.ServerFact(ctx); ferr == nil && fact.DetectedType != "" {
			effectiveDialect = fact.DetectedType
		} else if conn.Dialect() != "" && conn.Dialect() != dto.EngineFake {
			effectiveDialect = conn.Dialect()
		}
		insp, ok := conn.(driver.TableDesignInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持表结构设计器探测", string(conn.Dialect()))
		}
		loaded, ierr := insp.InspectTableDesign(ctx, effectiveDB, effectiveSchema, origTable)
		if ierr != nil {
			return ierr
		}
		if loaded == nil {
			return dto.NewAppError(dto.ErrSchemaChanged, "目标表已不存在，无法生成修改预览，请刷新对象列表", origTable)
		}
		liveSpec = loaded
		return nil
	})
	if err != nil {
		appErr := asAppError(err, dto.ErrInternal, "预览前读取目标表结构失败")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	expectedFP := strings.TrimSpace(req.OriginalFingerprint)
	if expectedFP != "" && liveSpec.Fingerprint != expectedFP {
		appErr := dto.NewAppError(
			dto.ErrSchemaChanged,
			"目标表结构已发生外部变更，请重新加载最新表结构后再预览",
			fmt.Sprintf("expected=%s live=%s", expectedFP, liveSpec.Fingerprint),
		)
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	built, berr := designer.BuildPlan(designer.PlanInput{
		Dialect:        effectiveDialect,
		Database:       effectiveDB,
		Schema:         effectiveSchema,
		Mode:           mode,
		OriginalTable:  origTable,
		Original:       liveSpec,
		Draft:          req.Draft,
		TargetSnapshot: info.Snapshot,
		ConnectionName: info.ConnectionName,
		ReadOnly:       info.Snapshot.ReadOnly || liveSpec.ReadOnly,
	})
	if berr != nil {
		appErr := asAppError(berr, dto.ErrInvalidArgument, "生成改表 SQL 预览失败")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	return &built.Plan, nil
}

// ApplyTableDesign executes a planned create or alter migration on a dedicated OperationLease,
// verifying TargetSnapshot, ReadOnly, red-production ConfirmText, and live OriginalFingerprint.
func (s *DesignerService) ApplyTableDesign(ctx context.Context, req dto.ApplyTableDesignRequest) (*dto.MigrationReport, error) {
	return s.applyTableDesignInternal(ctx, req, nil)
}

// ApplyTableDesignWithSSHSecret executes ApplyTableDesign supplying a runtime SSH secret.
func (s *DesignerService) ApplyTableDesignWithSSHSecret(
	ctx context.Context,
	req dto.ApplyTableDesignRequest,
	sshSecret string,
	saveSecret bool,
) (*dto.MigrationReport, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.applyTableDesignInternal(reqCtx, req, carrier)
}

func (s *DesignerService) applyTableDesignInternal(
	ctx context.Context,
	req dto.ApplyTableDesignRequest,
	carrier *runtimeSSHSecret,
) (*dto.MigrationReport, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != dto.TableDesignModeCreate && mode != dto.TableDesignModeAlter {
		appErr := dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("无效的表设计模式: %q", req.Mode), "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	expected, snapErr := validateTargetSnapshot(req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot)
	if snapErr != nil {
		attachSaveOutcomeToError(snapErr, carrier)
		return nil, snapErr
	}
	if req.TargetSnapshot.ReadOnly {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截表结构变更", "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	if req.TargetSnapshot.Engine == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return nil, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(req.TargetSnapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return nil, dbErr
		}
	}

	isProduction := false
	connName := ""
	effectiveDialect := req.TargetSnapshot.Engine
	targetSnap := req.TargetSnapshot
	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return nil, appErr
		}
		if liveInfo.Snapshot.ReadOnly {
			appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截表结构变更", "")
			attachSaveOutcomeToError(appErr, carrier)
			return nil, appErr
		}
		if liveInfo.Snapshot.Engine == dto.EngineSQLite || liveInfo.EffectiveDialect == dto.EngineSQLite {
			if dbErr := validateSQLiteCleanupDB(liveInfo.Snapshot.Database); dbErr != nil {
				attachSaveOutcomeToError(dbErr, carrier)
				return nil, dbErr
			}
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			appErr := dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在预览后已被修改，为确保目标安全已拒绝执行，请重新预览", "")
			attachSaveOutcomeToError(appErr, carrier)
			return nil, appErr
		}
		isProduction = strings.EqualFold(strings.TrimSpace(liveInfo.EnvColor), "red")
		connName = liveInfo.ConnectionName
		effectiveDialect = liveInfo.EffectiveDialect
		targetSnap = liveInfo.Snapshot
		if isProduction {
			expectedConfirm := designer.ComputeConfirmTarget(mode, req.OriginalTable, req.Draft.Table, liveInfo.Snapshot.Database, liveInfo.Snapshot.Schema, connName)
			if expectedConfirm == "" || req.ConfirmText != expectedConfirm {
				appErr := dto.NewAppError(
					dto.ErrInvalidArgument,
					fmt.Sprintf("生产环境连接必须准确输入确认文本 (%s) 才能执行表结构变更", expectedConfirm),
					"",
				)
				attachSaveOutcomeToError(appErr, carrier)
				return nil, appErr
			}
		}
	}

	effectiveDB := req.Database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	effectiveSchema := req.Schema
	if effectiveSchema == "" {
		effectiveSchema = req.TargetSnapshot.Schema
	}
	targetEngine := targetSnap.Engine
	if effectiveDialect == dto.EngineSQLite {
		targetEngine = dto.EngineSQLite
	}
	scopeDB := normalizeDesignerScopeDB(targetEngine, effectiveDB)
	targetID := designerTargetIdentity{
		connID:   req.ConnectionID,
		engine:   targetEngine,
		host:     targetSnap.Host,
		port:     targetSnap.Port,
		filePath: targetSnap.FilePath,
		database: scopeDB,
		schema:   effectiveSchema,
	}

	// Reject blind retry on a target with an unresolved outcome_unknown migration until
	// LoadTableDesign verifies live catalog state (before accessing SSH secrets or dialing).
	if blockedTbl, blocked := s.hasOutcomeUnknown(targetID, req.OriginalTable, req.Draft.Table); blocked {
		appErr := dto.NewAppError(
			dto.ErrCommitOutcomeUnknown,
			fmt.Sprintf("目标表 %s 上一次变更结果未知，禁止盲目重试；请先重新加载表结构核实当前状态后再操作", blockedTbl),
			fmt.Sprintf("conn=%s db=%s schema=%s table=%s", req.ConnectionID, effectiveDB, effectiveSchema, blockedTbl),
		)
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	// Pin expectedConfigVersion BEFORE preparing SSH secrets or dialing so stale snapshots fail closed
	// before accessing stored credentials or opening a tunnel to an edited host.
	ctx = withExpectedConfigVersion(ctx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, req.ConnectionID, carrier)
	}

	// Atomically acquire the apply scope and re-check unresolved outcome_unknown under s.opMu
	// so a concurrent Apply that passed the early gate before an earlier Apply recorded outcome_unknown
	// cannot slip through to AcquireOperation.
	releaseScope, blockedTbl, scopeErrCode := s.tryAcquireDesignerScope(req.ConnectionID, scopeDB, targetID, req.OriginalTable, req.Draft.Table)
	if scopeErrCode != "" {
		var appErr *dto.AppError
		if scopeErrCode == dto.ErrCommitOutcomeUnknown {
			appErr = dto.NewAppError(
				dto.ErrCommitOutcomeUnknown,
				fmt.Sprintf("目标表 %s 上一次变更结果未知，禁止盲目重试；请先重新加载表结构核实当前状态后再操作", blockedTbl),
				fmt.Sprintf("conn=%s db=%s schema=%s table=%s", req.ConnectionID, effectiveDB, effectiveSchema, blockedTbl),
			)
		} else {
			appErr = dto.NewAppError(
				dto.ErrConcurrencyConflict,
				"当前数据库已有正在执行的表结构变更，请等待完成并刷新核对后再试",
				fmt.Sprintf("conn=%s db=%s", req.ConnectionID, effectiveDB),
			)
		}
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	defer releaseScope()

	lease, err := s.sessMgr.AcquireOperation(ctx, req.ConnectionID, effectiveDB, &expected)
	if err != nil {
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立表结构变更执行连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	defer lease.Release()

	if lease.ReadOnly() {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截表结构变更", "")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	execDB := lease.SourceRef().Target.Database
	if execDB == "" {
		execDB = effectiveDB
	}

	report, execErr := s.executor.Execute(lease.Context(), lease.Conn(), designer.ExecuteInput{
		PlanInput: designer.PlanInput{
			Dialect:        effectiveDialect,
			Database:       execDB,
			Schema:         effectiveSchema,
			Mode:           mode,
			OriginalTable:  req.OriginalTable,
			Draft:          req.Draft,
			TargetSnapshot: req.TargetSnapshot,
			ConnectionName: connName,
			ReadOnly:       lease.ReadOnly(),
		},
		OriginalFingerprint: req.OriginalFingerprint,
		ConfirmText:         req.ConfirmText,
		IsProduction:        isProduction,
	})
	if execErr != nil {
		appErr := asAppError(execErr, dto.ErrInternal, "执行表结构变更失败")
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}

	if report != nil && (report.OverallStatus == "outcome_unknown" || report.RequireInspectDDL) {
		var targets []unknownTargetSpec
		if mode == dto.TableDesignModeCreate {
			targets = append(targets, unknownTargetSpec{
				table:              req.Draft.Table,
				allowNotFoundClear: true,
			})
		} else {
			origTbl := req.OriginalTable
			if strings.TrimSpace(origTbl) == "" {
				origTbl = req.Draft.Table
			}
			newTbl := req.Draft.Table
			isRename := strings.TrimSpace(origTbl) != "" &&
				strings.TrimSpace(newTbl) != "" &&
				normalizeDesignerTargetTable(targetID.engine, origTbl) != normalizeDesignerTargetTable(targetID.engine, newTbl)
			targets = append(targets, unknownTargetSpec{
				table:              origTbl,
				allowNotFoundClear: false,
			})
			if isRename {
				targets = append(targets, unknownTargetSpec{
					table:                newTbl,
					allowNotFoundClear:   true,
					linkedSourceTable:    origTbl,
					linkedSourceIdentity: req.Draft.TableIdentity,
				})
			}
		}
		s.markOutcomeUnknown(targetID, targets...)
	}

	if carrier != nil && report != nil {
		report.CredentialSaved = carrier.credentialSaved.Load()
		if warn := carrier.getSaveWarning(); warn != "" {
			if report.SaveWarning != "" {
				report.SaveWarning += "; " + warn
			} else {
				report.SaveWarning = warn
			}
		}
	}
	return report, nil
}
