package service

import (
	"context"
	"errors"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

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
	expected, snapErr := validateTargetSnapshot(req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot)
	if snapErr != nil {
		return fail(verifyTargetError(snapErr, dto.ErrPlanInvalidated, "目标快照无效"))
	}
	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
		if err != nil {
			return fail(asAppError(err, dto.ErrInternal, "读取连接配置失败"))
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			return fail(dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在清理后已被修改，无法确认仍是原目标，已停止核对", ""))
		}
	}

	// Pin the config version before preparing SSH secrets or dialing, as cleanup execution does.
	ctx = withExpectedConfigVersion(ctx, expected.ConfigVersion)
	if carrier != nil {
		carrier.expectedCfgVer = expected.ConfigVersion
	}
	if s.prepareSSHSecret != nil {
		s.prepareSSHSecret(ctx, req.ConnectionID, carrier)
	}

	effectiveDB := req.Database
	if effectiveDB == "" {
		effectiveDB = expected.Target.Database
	}
	lease, err := s.sessMgr.AcquireOperation(ctx, req.ConnectionID, effectiveDB, &expected)
	if err != nil {
		return fail(verifyTargetError(err, dto.ErrConnectionFailed, "建立核对连接失败"))
	}
	defer lease.Release()

	checker, ok := lease.Conn().(driver.TableRowChecker)
	if !ok {
		return fail(dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持只读核对", string(lease.Conn().Dialect())))
	}
	db := lease.SourceRef().Target.Database
	if db == "" {
		db = effectiveDB
	}
	schema := req.Schema
	if schema == "" {
		schema = req.TargetSnapshot.Schema
	}

	opCtx := lease.Context()
	result := dto.CleanupVerifyResult{Targets: make([]dto.CleanupVerifyTargetResult, 0, len(tables))}
	for i, table := range tables {
		// A disconnect ends the operation: nothing more is read, and what was not checked says so.
		if opCtx.Err() != nil {
			result.Targets = append(result.Targets, notCheckedTargets(tables[i:], true)...)
			break
		}
		check, checkErr := checker.CheckTableRows(opCtx, db, schema, table)
		res, stop := verifyTargetResult(opCtx, lease.Conn(), table, check, checkErr)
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
	conn driver.Conn,
	table string,
	check driver.TableRowCheck,
	checkErr error,
) (dto.CleanupVerifyTargetResult, verifyStop) {
	res := dto.CleanupVerifyTargetResult{Table: table}
	if checkErr != nil {
		if opCtx.Err() != nil {
			// The check was cut off by the disconnect, so nothing is known about this target either.
			res.Status = dto.VerifyNotChecked
			res.Disconnected = true
			return res, verifyStop{stop: true, disconnected: true}
		}
		classified := conn.ClassifyError(checkErr, false)
		res.Status = dto.VerifyFailed
		res.ErrorCode = dto.ErrInternal
		if classified != nil && classified.Code != "" {
			res.ErrorCode = classified.Code
		}
		res.RawDBError = formatCleanupRawError(checkErr, classified)
		var unended *driver.TableRowCheckError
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
