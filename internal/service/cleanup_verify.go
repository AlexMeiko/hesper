package service

import (
	"context"
	"errors"

	"hesper/internal/driver"
	sqlitedrv "hesper/internal/driver/sqlite"
	"hesper/internal/dto"
	"hesper/internal/session"
)

const errMsgSQLiteMemoryVerifyUnsupported = "原内存库仅存在于原会话，无法通过独立连接核实"

// verifyLease holds a dedicated operation lease pinned to a report's original TargetSnapshot together with its
// resolved database and schema names. Shared by VerifyCleanupTargets and VerifyDropTargets.
type verifyLease struct {
	lease  *session.OperationLease
	db     string
	schema string
}

// acquireVerifyLease validates TargetSnapshot against the live connection config, enforces SQLite main-only and
// non-memory-DB rules before dialing, prepares optional SSH secrets, and opens a dedicated pinned lease.
func (s *SchemaService) acquireVerifyLease(
	ctx context.Context,
	connID string,
	database string,
	schema string,
	snapshot dto.OperationTargetSnapshot,
	carrier *runtimeSSHSecret,
) (*verifyLease, *dto.AppError) {
	fail := func(appErr *dto.AppError) (*verifyLease, *dto.AppError) {
		attachSaveOutcomeToError(appErr, carrier)
		return nil, appErr
	}
	expected, snapErr := validateTargetSnapshot(connID, database, schema, snapshot)
	if snapErr != nil {
		return fail(verifyTargetError(snapErr, dto.ErrPlanInvalidated, "目标快照无效"))
	}
	if snapshot.Engine == dto.EngineSQLite {
		if sqlitedrv.IsPrivateMemoryPath(snapshot.FilePath) {
			return fail(dto.NewAppError(dto.ErrUnsupported, errMsgSQLiteMemoryVerifyUnsupported, snapshot.FilePath))
		}
		if dbErr := validateSQLiteCleanupDB(database); dbErr != nil {
			return fail(dbErr)
		}
		if dbErr := validateSQLiteCleanupDB(expected.Target.Database); dbErr != nil {
			return fail(dbErr)
		}
	}
	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, connID, database, schema)
		if err != nil {
			return fail(asAppError(err, dto.ErrInternal, "读取连接配置失败"))
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			return fail(dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在清理后已被修改，无法确认仍是原目标，已停止核对", ""))
		}
		if liveInfo.Snapshot.Engine == dto.EngineSQLite || liveInfo.EffectiveDialect == dto.EngineSQLite {
			if sqlitedrv.IsPrivateMemoryPath(liveInfo.Snapshot.FilePath) {
				return fail(dto.NewAppError(dto.ErrUnsupported, errMsgSQLiteMemoryVerifyUnsupported, liveInfo.Snapshot.FilePath))
			}
			if dbErr := validateSQLiteCleanupDB(liveInfo.Snapshot.Database); dbErr != nil {
				return fail(dbErr)
			}
		}
	}

	// Pin the config version before preparing SSH secrets or dialing, as cleanup execution does.
	ctx = withExpectedConfigVersion(ctx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, connID, carrier)
	}

	effectiveDB := database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	lease, err := s.sessMgr.AcquireOperation(ctx, connID, effectiveDB, &expected)
	if err != nil {
		return fail(verifyTargetError(err, dto.ErrConnectionFailed, "建立核对连接失败"))
	}

	db := lease.SourceRef().Target.Database
	if db == "" {
		db = effectiveDB
	}
	if lease.Conn().Dialect() == dto.EngineSQLite {
		if sqlitedrv.IsPrivateMemoryPath(lease.SourceRef().Target.FilePath) {
			lease.Release()
			return fail(dto.NewAppError(dto.ErrUnsupported, errMsgSQLiteMemoryVerifyUnsupported, lease.SourceRef().Target.FilePath))
		}
		if dbErr := validateSQLiteCleanupDB(db); dbErr != nil {
			lease.Release()
			return fail(dbErr)
		}
	}
	resolvedSchema := schema
	if resolvedSchema == "" {
		resolvedSchema = snapshot.Schema
	}
	return &verifyLease{lease: lease, db: db, schema: resolvedSchema}, nil
}

// VerifyCleanupTargets checks, after a TRUNCATE whose outcome is unknown and only when the user asks for it,
// whether each target table still has a row the connection's account can see. It runs on a dedicated
// connection pinned to the report's target snapshot, so a connection that was edited or rebuilt since is
// refused. Each table is checked by the driver (driver.TableRowChecker) in a read-only transaction of its own
// that binds the name to one object, confirms that object is a table and only then reads at most one constant
// row from it, so a name that now belongs to a view or another object is reported and never read through. It
// reads no business column and accepts no SQL, filter, offset or order. Every check is bound to the lease
// context: a disconnect ends a check that waits, on a lock say, and the targets after it are not checked. The
// result only tells what each table looked like when it was read.
func (s *SchemaService) VerifyCleanupTargets(ctx context.Context, req dto.CleanupVerifyRequest) (dto.CleanupVerifyResult, error) {
	return s.verifyCleanupTargetsInternal(ctx, req, nil)
}

// VerifyCleanupTargetsWithSSHSecret runs VerifyCleanupTargets supplying a runtime SSH password or passphrase.
func (s *SchemaService) VerifyCleanupTargetsWithSSHSecret(
	ctx context.Context,
	req dto.CleanupVerifyRequest,
	sshSecret string,
	saveSecret bool,
) (dto.CleanupVerifyResult, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.verifyCleanupTargetsInternal(reqCtx, req, carrier)
}

func (s *SchemaService) verifyCleanupTargetsInternal(
	ctx context.Context,
	req dto.CleanupVerifyRequest,
	carrier *runtimeSSHSecret,
) (dto.CleanupVerifyResult, error) {
	fail := func(appErr *dto.AppError) (dto.CleanupVerifyResult, error) {
		attachSaveOutcomeToError(appErr, carrier)
		return dto.CleanupVerifyResult{}, appErr
	}
	tables, appErr := sanitizeUniqueNames(req.Tables, "表名")
	if appErr != nil {
		return fail(appErr)
	}
	if len(tables) == 0 {
		return fail(dto.NewAppError(dto.ErrInvalidArgument, "没有需要核对的目标表", ""))
	}
	vl, appErr := s.acquireVerifyLease(ctx, req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot, carrier)
	if appErr != nil {
		return dto.CleanupVerifyResult{}, appErr
	}
	defer vl.lease.Release()

	checker, ok := vl.lease.Conn().(driver.TableRowChecker)
	if !ok {
		return fail(dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持只读核对", string(vl.lease.Conn().Dialect())))
	}

	opCtx := vl.lease.Context()
	result := dto.CleanupVerifyResult{Targets: make([]dto.CleanupVerifyTargetResult, 0, len(tables))}
	for i, table := range tables {
		// Context cancellation ends the operation: nothing more is read, and Disconnected is true only when
		// the operation lease was actually aborted by connection lifecycle loss or SSH tunnel loss.
		if opCtx.Err() != nil {
			result.Targets = append(result.Targets, notCheckedTargets(tables[i:], vl.lease.AbortedByDisconnect())...)
			break
		}
		check, checkErr := checker.CheckTableRows(opCtx, vl.db, vl.schema, table)
		res, stop := verifyTargetResult(opCtx, vl.lease.AbortedByDisconnect, vl.lease.Conn(), table, check, checkErr)
		result.Targets = append(result.Targets, res)
		if stop.stop {
			// The connection can no longer be trusted, so the remaining targets are not read.
			result.Targets = append(result.Targets, notCheckedTargets(tables[i+1:], stop.disconnected)...)
			break
		}
	}
	if carrier != nil {
		result.CredentialSaved = carrier.credentialSaved.Load()
		result.SaveWarning = carrier.getSaveWarning()
	}
	return result, nil
}

// VerifyDropTargets checks, after a DROP whose outcome is unknown and only when the user asks for it, whether
// each requested target object name is currently visible in the catalog on a dedicated connection pinned to the
// report's TargetSnapshot. It returns results only for the requested targets; seeing a same-named object cannot
// distinguish an undropped original from an object recreated afterward, so callers keep the report's unknown state.
func (s *SchemaService) VerifyDropTargets(ctx context.Context, req dto.DropVerifyRequest) (dto.DropVerifyResult, error) {
	return s.verifyDropTargetsInternal(ctx, req, nil)
}

// VerifyDropTargetsWithSSHSecret runs VerifyDropTargets supplying a runtime SSH password or passphrase.
func (s *SchemaService) VerifyDropTargetsWithSSHSecret(
	ctx context.Context,
	req dto.DropVerifyRequest,
	sshSecret string,
	saveSecret bool,
) (dto.DropVerifyResult, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.verifyDropTargetsInternal(reqCtx, req, carrier)
}

func (s *SchemaService) verifyDropTargetsInternal(
	ctx context.Context,
	req dto.DropVerifyRequest,
	carrier *runtimeSSHSecret,
) (dto.DropVerifyResult, error) {
	fail := func(appErr *dto.AppError) (dto.DropVerifyResult, error) {
		attachSaveOutcomeToError(appErr, carrier)
		return dto.DropVerifyResult{}, appErr
	}
	targets, appErr := sanitizeUniqueNames(req.Targets, "对象名")
	if appErr != nil {
		return fail(appErr)
	}
	if len(targets) == 0 {
		return fail(dto.NewAppError(dto.ErrInvalidArgument, "没有需要核对的目标对象", ""))
	}
	vl, appErr := s.acquireVerifyLease(ctx, req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot, carrier)
	if appErr != nil {
		return dto.DropVerifyResult{}, appErr
	}
	defer vl.lease.Release()

	checker, ok := vl.lease.Conn().(driver.CatalogObjectChecker)
	if !ok {
		return fail(dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持只读目录核对", string(vl.lease.Conn().Dialect())))
	}

	opCtx := vl.lease.Context()
	result := dto.DropVerifyResult{Targets: make([]dto.DropVerifyTargetResult, 0, len(targets))}
	if opCtx.Err() != nil {
		result.Targets = notCheckedDropTargets(targets, vl.lease.AbortedByDisconnect())
	} else {
		batch := checker.CheckCatalogObjects(opCtx, vl.db, vl.schema, targets)
		if batch.Err == nil {
			for _, name := range targets {
				result.Targets = append(result.Targets, catalogCheckToDropResult(name, batch.Checked[name]))
			}
		} else {
			classified := vl.lease.Conn().ClassifyError(batch.Err, false)
			sessionLost := classified != nil && classified.Code == dto.ErrSessionLost
			disconnected := vl.lease.AbortedByDisconnect() || sessionLost
			allResolved := true
			for i, name := range targets {
				// Preserve every target whose catalog lookup explicitly completed (visible or not_found) before
				// the error, including when all lookups succeeded and only transaction teardown (ROLLBACK) failed.
				if item, ok := batch.Checked[name]; ok &&
					(item.Finding == driver.CatalogObjectVisible || item.Finding == driver.CatalogObjectNotFound) {
					result.Targets = append(result.Targets, catalogCheckToDropResult(name, item))
					continue
				}
				allResolved = false
				if batch.FailedIndex >= 0 && batch.FailedIndex < len(targets) {
					if i > batch.FailedIndex || opCtx.Err() != nil {
						result.Targets = append(result.Targets, dto.DropVerifyTargetResult{
							Target:       name,
							Status:       dto.DropVerifyNotChecked,
							Disconnected: disconnected,
						})
						continue
					}
					result.Targets = append(result.Targets, catalogErrorToDropResult(name, batch.Err, classified))
					continue
				}
				// Batch-level error (FailedIndex < 0, e.g. PG single-query lookup or pre-loop failure) with no
				// completed observation for this target: never report not_found.
				if opCtx.Err() != nil {
					result.Targets = append(result.Targets, dto.DropVerifyTargetResult{
						Target:       name,
						Status:       dto.DropVerifyNotChecked,
						Disconnected: disconnected,
					})
					continue
				}
				result.Targets = append(result.Targets, catalogErrorToDropResult(name, batch.Err, classified))
			}
			if allResolved {
				result.BatchWarning = "只读目录查询已完成，但结束只读事务失败：" + formatCleanupRawError(batch.Err, classified)
			}
		}
	}
	if carrier != nil {
		result.CredentialSaved = carrier.credentialSaved.Load()
		result.SaveWarning = carrier.getSaveWarning()
	}
	return result, nil
}

func catalogCheckToDropResult(name string, item driver.CatalogObjectCheck) dto.DropVerifyTargetResult {
	if item.Finding == driver.CatalogObjectVisible {
		return dto.DropVerifyTargetResult{
			Target:     name,
			Status:     dto.DropVerifyVisible,
			ActualKind: item.Kind,
		}
	}
	return dto.DropVerifyTargetResult{
		Target: name,
		Status: dto.DropVerifyNotFound,
	}
}

func catalogErrorToDropResult(name string, checkErr error, classified *dto.AppError) dto.DropVerifyTargetResult {
	if classified != nil && (classified.Code == dto.ErrReadOnlyDenied || classified.SQLState == "42501" || classified.Detail == "ORA-01031") {
		raw := formatCleanupRawError(checkErr, classified)
		if classified.Detail != "" {
			raw = classified.Detail
			if classified.SQLState != "" {
				raw += " (SQLSTATE " + classified.SQLState + ")"
			}
		}
		return dto.DropVerifyTargetResult{
			Target:     name,
			Status:     dto.DropVerifyNoPrivilege,
			ErrorCode:  classified.Code,
			RawDBError: raw,
		}
	}
	code := dto.ErrInternal
	if classified != nil && classified.Code != "" {
		code = classified.Code
	}
	return dto.DropVerifyTargetResult{
		Target:     name,
		Status:     dto.DropVerifyFailed,
		ErrorCode:  code,
		RawDBError: formatCleanupRawError(checkErr, classified),
	}
}

func notCheckedDropTargets(targets []string, disconnected bool) []dto.DropVerifyTargetResult {
	out := make([]dto.DropVerifyTargetResult, len(targets))
	for i, target := range targets {
		out[i] = dto.DropVerifyTargetResult{Target: target, Status: dto.DropVerifyNotChecked, Disconnected: disconnected}
	}
	return out
}

// notCheckedTargets reports tables the run stopped before; disconnected tells that a lost connection is the
// confirmed reason.
func notCheckedTargets(tables []string, disconnected bool) []dto.CleanupVerifyTargetResult {
	out := make([]dto.CleanupVerifyTargetResult, len(tables))
	for i, table := range tables {
		out[i] = dto.CleanupVerifyTargetResult{Table: table, Status: dto.VerifyNotChecked, Disconnected: disconnected}
	}
	return out
}

// verifyStop tells whether the run of checks stops after a target, and whether a lost connection is the
// confirmed reason: the operation was disconnected or the session is gone. A canceled statement, a connection
// error that is not known to be a loss, or a transaction whose end is not confirmed also stop the run, without
// claiming the connection is gone.
type verifyStop struct {
	stop         bool
	disconnected bool
}

// verifyTargetError rewords a refused target for the check: there is no plan to preview again here, only a
// report whose original target can no longer be confirmed. Other errors, such as SSH challenges, pass unchanged.
func verifyTargetError(err error, fallback dto.ErrorCode, fallbackMsg string) *dto.AppError {
	appErr := asAppError(err, fallback, fallbackMsg)
	if appErr.Code != dto.ErrPlanInvalidated {
		return appErr
	}
	return dto.NewAppError(dto.ErrPlanInvalidated, "无法确认仍是报告中的原执行目标，已停止核对，请手动连接原目标核实", appErr.Message)
}

// verifyTargetResult turns what the driver's check of one table returned into its result, and tells whether the
// connection can still be used for the rest (see verifyStop).
func verifyTargetResult(
	opCtx context.Context,
	abortedByDisconnect func() bool,
	conn driver.Conn,
	table string,
	check driver.TableRowCheck,
	checkErr error,
) (dto.CleanupVerifyTargetResult, verifyStop) {
	res := dto.CleanupVerifyTargetResult{Table: table}
	if checkErr != nil {
		classified := conn.ClassifyError(checkErr, false)
		var unended *driver.TableRowCheckError
		if opCtx.Err() != nil {
			// The check was cut off while the lease context was canceled: only a lifecycle/tunnel abort or a
			// confirmed driver session loss sets Disconnected; caller cancellation or deadline keeps it false.
			disconnected := (abortedByDisconnect != nil && abortedByDisconnect()) ||
				(!errors.As(checkErr, &unended) && classified != nil && classified.Code == dto.ErrSessionLost)
			res.Status = dto.VerifyNotChecked
			res.Disconnected = disconnected
			return res, verifyStop{stop: true, disconnected: disconnected}
		}
		res.Status = dto.VerifyFailed
		res.ErrorCode = dto.ErrInternal
		if classified != nil && classified.Code != "" {
			res.ErrorCode = classified.Code
		}
		res.RawDBError = formatCleanupRawError(checkErr, classified)
		lost := !errors.As(checkErr, &unended) && res.ErrorCode == dto.ErrSessionLost
		stop := lost || errors.As(checkErr, &unended) || errors.Is(checkErr, context.Canceled) ||
			res.ErrorCode == dto.ErrConnectionFailed || res.ErrorCode == dto.ErrStatementCanceled
		return res, verifyStop{stop: stop, disconnected: lost}
	}
	switch check.Finding {
	case driver.TableHasRows:
		res.Status = dto.VerifyHasVisibleRows
	case driver.TableNoRows:
		res.Status = dto.VerifyNoVisibleRows
	case driver.TableMissing:
		res.Status = dto.VerifyTargetMissing
		if check.Err != nil {
			classified := conn.ClassifyError(check.Err, false)
			res.RawDBError = formatCleanupRawError(check.Err, classified)
			if classified != nil {
				res.ErrorCode = classified.Code
			}
		}
	case driver.TableOtherKind:
		res.Status = dto.VerifyKindChanged
		res.ActualKind = check.Kind
	case driver.TableKindUnconfirmed:
		res.Status = dto.VerifyKindUnconfirmed
	case driver.TableSchemaChanged:
		res.Status = dto.VerifySchemaChanged
	case driver.TableNoPrivilege:
		res.Status = dto.VerifyNoPrivilege
		classified := conn.ClassifyError(check.Err, false)
		res.RawDBError = formatCleanupRawError(check.Err, classified)
		if classified != nil {
			res.ErrorCode = classified.Code
			// The drivers word a privilege error for writes; on this read only the server's own text is accurate.
			if classified.Detail != "" {
				res.RawDBError = classified.Detail
				if classified.SQLState != "" {
					res.RawDBError += " (SQLSTATE " + classified.SQLState + ")"
				}
			}
		}
	default:
		res.Status = dto.VerifyFailed
		res.ErrorCode = dto.ErrInternal
	}
	return res, verifyStop{}
}
