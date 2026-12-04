package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	recoveryFactVerifyObjectExists = "verify_object_exists"
	recoveryFactVerifyTableData    = "verify_table_data"
)

// cleanupExecStep binds one preview step to its exact execution metadata so PreviewCleanup,
// TruncateTables, and DropObjects share a single backend source of truth.
type cleanupExecStep struct {
	preview             dto.CleanupPreviewStep
	dropKind            dto.ObjectKind
	sqliteSingleTableTx bool
	sqliteTableName     string
	sqliteResetSequence bool
	stmt                driver.BoundStatement
	// dependencyOrdered marks a PostgreSQL per-object view / materialized view DROP ... RESTRICT step.
	// Execution reorders these steps among themselves from pg_depend before dispatching step 0.
	dependencyOrdered bool
}

// oracleCleanupRiskInspector is an optional driver capability implemented by Oracle to inspect
// live inbound foreign keys, dependent object invalidations, identity columns, and triggers
// without creating any stateful PlanStore.
type oracleCleanupRiskInspector interface {
	InspectOracleCleanupRisks(ctx context.Context, db, owner string, action dto.CleanupAction, targets []dto.ObjectRef) (mayAffectOtherTables bool, warnings []string, err error)
}

// oracleCleanupExecutor is an optional driver capability implemented by Oracle to execute one
// allowlisted, dictionary-verified TRUNCATE/DROP step while keeping Conn.Exec fail-closed for
// free-form SQL Editor requests.
type oracleCleanupExecutor interface {
	ExecOracleCleanupStep(ctx context.Context, db, owner string, action dto.CleanupAction, kind dto.ObjectKind, name string) (writeSent bool, err error)
}

type cleanupBuildInput struct {
	action          dto.CleanupAction
	database        string
	schema          string
	tables          []string
	objects         []dto.ObjectRef
	restartIdentity bool
	cascade         bool
	continueOnError bool
	connName        string
	confirmText     string
}

type cleanupPlan struct {
	action               dto.CleanupAction
	dialect              dto.EngineType
	planAtomicity        dto.DDLAtomicity
	steps                []cleanupExecStep
	warnings             []string
	mayAffectOtherTables bool
	confirmTarget        string
}

// PreviewCleanup returns the authoritative backend cleanup SQL steps, warnings, and a
// credential-free OperationTargetSnapshot without reading secrets, dialing SSH, or opening DB connections.
func (s *SchemaService) PreviewCleanup(ctx context.Context, req dto.CleanupPreviewRequest) (dto.CleanupPreview, error) {
	if s.inspectSnapshot == nil {
		return dto.CleanupPreview{}, dto.NewAppError(dto.ErrInternal, "目标快照服务未初始化", "")
	}
	info, err := s.inspectSnapshot(ctx, req.ConnectionID, req.Database, req.Schema)
	if err != nil {
		return dto.CleanupPreview{}, err
	}
	if info.Snapshot.ReadOnly {
		return dto.CleanupPreview{}, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截清理操作", "")
	}
	if info.Snapshot.Engine == dto.EngineSQLite || info.EffectiveDialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(req.Database); dbErr != nil {
			return dto.CleanupPreview{}, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(info.Snapshot.Database); dbErr != nil {
			return dto.CleanupPreview{}, dbErr
		}
	}

	plan, appErr := buildCleanupSteps(info.EffectiveDialect, cleanupBuildInput{
		action:          req.Action,
		database:        info.Snapshot.Database,
		schema:          info.Snapshot.Schema,
		tables:          req.Tables,
		objects:         req.Objects,
		restartIdentity: req.RestartIdentity,
		cascade:         req.Cascade,
		continueOnError: req.ContinueOnError,
		connName:        info.ConnectionName,
	})
	if appErr != nil {
		return dto.CleanupPreview{}, appErr
	}

	if plan.dialect == dto.EngineOracle && s.sessMgr != nil {
		s.enrichOracleCleanupRisks(ctx, req.ConnectionID, info.Snapshot.Database, info.Snapshot.Schema, info.Snapshot.LifecycleEpoch, plan.action, cleanupTargetRefs(&plan), &plan)
	}

	previewSteps := make([]dto.CleanupPreviewStep, len(plan.steps))
	for i, st := range plan.steps {
		previewSteps[i] = st.preview
	}
	return dto.CleanupPreview{
		Action:               plan.action,
		Engine:               plan.dialect,
		TargetSnapshot:       info.Snapshot,
		PlanAtomicity:        plan.planAtomicity,
		Steps:                previewSteps,
		Warnings:             plan.warnings,
		MayAffectOtherTables: plan.mayAffectOtherTables,
		ConfirmTarget:        plan.confirmTarget,
	}, nil
}

// TruncateTables clears one or more tables after verifying TargetSnapshot against the live connection config.
func (s *SchemaService) TruncateTables(ctx context.Context, req dto.TruncateTablesRequest) (dto.MigrationReport, error) {
	return s.executeCleanupInternal(ctx, req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot, cleanupBuildInput{
		action:          dto.CleanupActionTruncate,
		database:        req.Database,
		schema:          req.Schema,
		tables:          req.Tables,
		restartIdentity: req.RestartIdentity,
		cascade:         req.Cascade,
		continueOnError: req.ContinueOnError,
		confirmText:     req.ConfirmText,
	}, nil)
}

// TruncateTablesWithSSHSecret executes TruncateTables supplying a runtime SSH password or passphrase.
func (s *SchemaService) TruncateTablesWithSSHSecret(
	ctx context.Context,
	req dto.TruncateTablesRequest,
	sshSecret string,
	saveSecret bool,
) (dto.MigrationReport, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.executeCleanupInternal(reqCtx, req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot, cleanupBuildInput{
		action:          dto.CleanupActionTruncate,
		database:        req.Database,
		schema:          req.Schema,
		tables:          req.Tables,
		restartIdentity: req.RestartIdentity,
		cascade:         req.Cascade,
		continueOnError: req.ContinueOnError,
		confirmText:     req.ConfirmText,
	}, carrier)
}

// DropObjects drops one or more schema objects after verifying TargetSnapshot against the live connection config.
func (s *SchemaService) DropObjects(ctx context.Context, req dto.DropObjectsRequest) (dto.MigrationReport, error) {
	return s.executeCleanupInternal(ctx, req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot, cleanupBuildInput{
		action:          dto.CleanupActionDrop,
		database:        req.Database,
		schema:          req.Schema,
		objects:         req.Objects,
		cascade:         req.Cascade,
		continueOnError: req.ContinueOnError,
		confirmText:     req.ConfirmText,
	}, nil)
}

// DropObjectsWithSSHSecret executes DropObjects supplying a runtime SSH password or passphrase.
func (s *SchemaService) DropObjectsWithSSHSecret(
	ctx context.Context,
	req dto.DropObjectsRequest,
	sshSecret string,
	saveSecret bool,
) (dto.MigrationReport, error) {
	reqCtx, carrier := withRuntimeSSHSecret(ctx, sshSecret, saveSecret)
	return s.executeCleanupInternal(reqCtx, req.ConnectionID, req.Database, req.Schema, req.TargetSnapshot, cleanupBuildInput{
		action:          dto.CleanupActionDrop,
		database:        req.Database,
		schema:          req.Schema,
		objects:         req.Objects,
		cascade:         req.Cascade,
		continueOnError: req.ContinueOnError,
		confirmText:     req.ConfirmText,
	}, carrier)
}

func (s *SchemaService) executeCleanupInternal(
	ctx context.Context,
	connID string,
	database string,
	schema string,
	snapshot dto.OperationTargetSnapshot,
	buildIn cleanupBuildInput,
	carrier *runtimeSSHSecret,
) (dto.MigrationReport, error) {
	expected, snapErr := validateTargetSnapshot(connID, database, schema, snapshot)
	if snapErr != nil {
		attachSaveOutcomeToError(snapErr, carrier)
		return dto.MigrationReport{}, snapErr
	}
	if snapshot.ReadOnly {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截清理操作", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.MigrationReport{}, appErr
	}
	if snapshot.Engine == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.MigrationReport{}, dbErr
		}
		if dbErr := validateSQLiteCleanupDB(snapshot.Database); dbErr != nil {
			attachSaveOutcomeToError(dbErr, carrier)
			return dto.MigrationReport{}, dbErr
		}
	}

	isProduction := false
	if s.inspectSnapshot != nil {
		liveInfo, err := s.inspectSnapshot(ctx, connID, database, schema)
		if err != nil {
			appErr := asAppError(err, dto.ErrInternal, "读取连接配置失败")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.MigrationReport{}, appErr
		}
		if liveInfo.Snapshot.ReadOnly {
			appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截清理操作", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.MigrationReport{}, appErr
		}
		if liveInfo.Snapshot.Engine == dto.EngineSQLite || liveInfo.EffectiveDialect == dto.EngineSQLite {
			if dbErr := validateSQLiteCleanupDB(liveInfo.Snapshot.Database); dbErr != nil {
				attachSaveOutcomeToError(dbErr, carrier)
				return dto.MigrationReport{}, dbErr
			}
		}
		if liveInfo.Snapshot.ConfigVersion != expected.ConfigVersion {
			appErr := dto.NewAppError(dto.ErrPlanInvalidated, "连接配置在预览后已被修改，为确保目标安全已拒绝执行，请重新预览", "")
			attachSaveOutcomeToError(appErr, carrier)
			return dto.MigrationReport{}, appErr
		}
		isProduction = liveInfo.EnvColor == "red"
		buildIn.connName = liveInfo.ConnectionName
		if isProduction {
			preInput := buildIn
			if preInput.database == "" {
				preInput.database = liveInfo.Snapshot.Database
			}
			if preInput.schema == "" {
				preInput.schema = liveInfo.Snapshot.Schema
			}
			prePlan, preErr := buildCleanupSteps(liveInfo.EffectiveDialect, preInput)
			if preErr != nil {
				attachSaveOutcomeToError(preErr, carrier)
				return dto.MigrationReport{}, preErr
			}
			if buildIn.confirmText == "" || buildIn.confirmText != prePlan.confirmTarget {
				appErr := dto.NewAppError(
					dto.ErrInvalidArgument,
					fmt.Sprintf("生产环境连接必须准确输入确认文本 (%s) 才能执行清理操作", prePlan.confirmTarget),
					"",
				)
				attachSaveOutcomeToError(appErr, carrier)
				return dto.MigrationReport{}, appErr
			}
		}
	}

	// Pin expectedConfigVersion BEFORE preparing SSH secrets or dialing so stale configs fail closed
	// before accessing stored credentials or opening a tunnel to an edited host.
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

	releaseScope, acquired := s.tryAcquireCleanupScope(connID, effectiveDB)
	if !acquired {
		appErr := dto.NewAppError(
			dto.ErrConcurrencyConflict,
			"当前数据库已有正在执行的清理操作，请等待其完成并刷新核对对象状态后再试",
			fmt.Sprintf("conn=%s db=%s", connID, effectiveDB),
		)
		attachSaveOutcomeToError(appErr, carrier)
		return dto.MigrationReport{}, appErr
	}
	defer releaseScope()

	lease, err := s.sessMgr.AcquireOperation(ctx, connID, effectiveDB, &expected)
	if err != nil {
		appErr := asAppError(err, dto.ErrConnectionFailed, "建立清理执行连接失败")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.MigrationReport{}, appErr
	}
	defer lease.Release()

	if lease.ReadOnly() {
		appErr := dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截清理操作", "")
		attachSaveOutcomeToError(appErr, carrier)
		return dto.MigrationReport{}, appErr
	}

	execConn, ok := lease.Conn().(driver.QueryExecutor)
	if !ok {
		appErr := dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持 SQL 执行", string(lease.Conn().Dialect()))
		attachSaveOutcomeToError(appErr, carrier)
		return dto.MigrationReport{}, appErr
	}
	ctxExec, hasCtxExec := lease.Conn().(driver.ContextExecutor)

	dialect := lease.Conn().Dialect()
	if fact, factErr := lease.Conn().ServerFact(lease.Context()); factErr == nil && fact.DetectedType != "" {
		dialect = fact.DetectedType
	}

	buildIn.database = lease.SourceRef().Target.Database
	if buildIn.database == "" {
		buildIn.database = effectiveDB
	}
	if buildIn.schema == "" {
		buildIn.schema = snapshot.Schema
	}

	plan, appErr := buildCleanupSteps(dialect, buildIn)
	if appErr != nil {
		attachSaveOutcomeToError(appErr, carrier)
		return dto.MigrationReport{}, appErr
	}

	// Re-verify stateless production confirmation against the exact plan right before dispatching step 0.
	if isProduction && (buildIn.confirmText == "" || buildIn.confirmText != plan.confirmTarget) {
		confirmErr := dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("生产环境连接必须准确输入确认文本 (%s) 才能执行清理操作", plan.confirmTarget),
			"",
		)
		attachSaveOutcomeToError(confirmErr, carrier)
		return dto.MigrationReport{}, confirmErr
	}

	// PostgreSQL views and materialized views can depend on each other in either direction, so the
	// per-object RESTRICT steps are ordered from the live catalog on this lease connection before step 0.
	if dialect == dto.EnginePostgres && plan.action == dto.CleanupActionDrop {
		if orderErr := orderPGDependencyOrderedSteps(lease.Context(), lease.Conn(), buildIn.schema, plan.steps, !buildIn.continueOnError); orderErr != nil {
			attachSaveOutcomeToError(orderErr, carrier)
			return dto.MigrationReport{}, orderErr
		}
	}

	// Before step 0, read in one catalog snapshot the identity (OID and kind) of every PostgreSQL DROP target
	// and which later targets each step removes implicitly: a table takes its owned sequences and partitions
	// along, and under CASCADE a dropped object takes its dependents along. Every step then checks under lock,
	// right before its DROP, that each target name still is the relation read here, so a name another session
	// gave to a new object is never dropped; and a later target found gone counts as applied only when an
	// earlier step of this batch removes the original object according to the evidence and its OID is gone.
	// Nothing has been dispatched yet, so a failed read, or a target that already is an object of another kind
	// than the one selected, aborts the request.
	var pgEvidence *driver.DropEvidence
	if dialect == dto.EnginePostgres && plan.action == dto.CleanupActionDrop {
		evidence, evidenceErr := readPGDropEvidence(lease.Context(), lease.Conn(), buildIn.schema, buildIn.cascade, plan.steps)
		if evidenceErr != nil {
			attachSaveOutcomeToError(evidenceErr, carrier)
			return dto.MigrationReport{}, evidenceErr
		}
		pgEvidence = evidence
	}
	// removedBy holds the batch's removal records, one per original object: it maps the original OID of a selected
	// target to the index of the step whose own transaction locked and checked it before its DROP, saw that OID
	// gone after it, and got COMMIT confirmed, be it a target of that step or one of a later step. The prediction
	// in the evidence alone never counts: a rolled-back step, a rejected COMMIT or a COMMIT without an answer adds
	// nothing, and another session may have dropped the object. The report's attribution is built from these
	// records once every step is done (see allocatePGRemovals).
	removedBy := make(map[int64]int)

	// A PostgreSQL TRUNCATE runs in a transaction of its own with its lock waits capped, like every DROP step, so
	// a lock another session holds ends it instead of blocking it indefinitely. Nothing has been dispatched yet.
	pgTruncate := dialect == dto.EnginePostgres && plan.action == dto.CleanupActionTruncate
	if _, ok := lease.Conn().(driver.LockCappedExecutor); pgTruncate && !ok {
		capErr := dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动无法限制清空时的等锁时长，尚未执行任何清空语句", string(lease.Conn().Dialect()))
		attachSaveOutcomeToError(capErr, carrier)
		return dto.MigrationReport{}, capErr
	}

	var oraExec oracleCleanupExecutor
	if dialect == dto.EngineOracle {
		oe, ok := lease.Conn().(oracleCleanupExecutor)
		if !ok {
			oraErr := dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 驱动不支持受控对象清理执行", string(dialect))
			attachSaveOutcomeToError(oraErr, carrier)
			return dto.MigrationReport{}, oraErr
		}
		oraExec = oe
		if riskInsp, ok := lease.Conn().(oracleCleanupRiskInspector); ok {
			if mayAffect, _, rerr := riskInsp.InspectOracleCleanupRisks(lease.Context(), buildIn.database, buildIn.schema, plan.action, cleanupTargetRefs(&plan)); rerr == nil && mayAffect {
				plan.mayAffectOtherTables = true
			}
		}
	}

	report := dto.MigrationReport{
		Action:               plan.action,
		PlanAtomicity:        plan.planAtomicity,
		StepResults:          make([]dto.MigrationStepResult, len(plan.steps)),
		MayAffectOtherTables: plan.mayAffectOtherTables,
	}
	if carrier != nil {
		report.CredentialSaved = carrier.credentialSaved.Load()
		report.SaveWarning = carrier.getSaveWarning()
	}

	recoveryFact := recoveryFactVerifyObjectExists
	if plan.action == dto.CleanupActionTruncate {
		recoveryFact = recoveryFactVerifyTableData
	}

	execStmtWithLease := func(stmt driver.BoundStatement) error {
		if hasCtxExec {
			_, err := ctxExec.ExecWithContext(lease.Context(), stmt)
			return err
		}
		_, err := execConn.Exec(lease.Context(), stmt)
		return err
	}

	stopped := false
	for i, step := range plan.steps {
		res := dto.MigrationStepResult{
			Index:   step.preview.Index,
			Targets: append([]string(nil), step.preview.Targets...),
			Title:   step.preview.Title,
			SQL:     step.preview.SQL,
		}
		// Re-check lease cancellation BEFORE dispatching every step.
		// This is the ONLY place where SQLite marks a step not_run (confirmed canceled pre-dispatch).
		if stopped || lease.Context().Err() != nil {
			res.Outcome = dto.StepNotRun
			report.StepResults[i] = res
			stopped = true
			continue
		}

		if step.sqliteSingleTableTx {
			sqRes := executeSQLiteTruncateStep(lease.Context(), lease.Conn(), execConn, ctxExec, step)
			switch sqRes.outcome {
			case dto.StepApplied:
				res.Outcome = dto.StepApplied
				report.SucceededCount++
			case dto.StepNotRun:
				res.Outcome = dto.StepNotRun
				stopped = true
			case dto.StepRolledBack:
				res.Outcome = dto.StepRolledBack
				classified, msg := formatCleanupStepError(lease.Conn(), sqRes.err, sqRes.rollbackErr)
				if classified != nil && classified.Code != "" {
					res.ErrorCode = classified.Code
				} else {
					res.ErrorCode = dto.ErrSessionLost
				}
				res.RawDBError = msg
				stopped = true
			case dto.StepOutcomeUnknown:
				_, msg := formatCleanupStepError(lease.Conn(), sqRes.err, sqRes.rollbackErr)
				res.Outcome = dto.StepOutcomeUnknown
				res.ErrorCode = dto.ErrCommitOutcomeUnknown
				res.RawDBError = msg
				res.RecoveryFact = recoveryFact
				report.UnknownCount++
				report.RequireInspectDDL = true
				stopped = true
			default:
				classified, msg := formatCleanupStepError(lease.Conn(), sqRes.err, sqRes.rollbackErr)
				res.Outcome = dto.StepFailed
				if classified != nil {
					res.ErrorCode = classified.Code
				} else {
					res.ErrorCode = dto.ErrInternal
				}
				res.RawDBError = msg
				report.FailedCount++
				if sqRes.stopBatch || !buildIn.continueOnError || lease.Context().Err() != nil {
					stopped = true
				}
			}
			report.StepResults[i] = res
			continue
		}

		if pgEvidence != nil || pgTruncate {
			var pgRes pgStepResult
			if pgTruncate {
				pgRes = executePGTruncateStep(lease.Context(), lease.Conn(), step)
			} else {
				pgRes = executePGGuardedDropStep(lease.Context(), lease.Conn(), buildIn.schema, i, step, pgEvidence, removedBy)
			}
			res.Outcome = pgRes.outcome
			res.ErrorCode = pgRes.code
			res.RawDBError = pgRes.rawError
			res.Completion = pgRes.completion
			res.ChangedTargets = pgRes.changed
			res.VerifyTargets = pgRes.verifyTargets
			switch pgRes.outcome {
			case dto.StepApplied:
				res.ErrorCode, res.RawDBError = "", ""
				report.SucceededCount++
				for _, removed := range pgRes.removed {
					removedBy[removed.OID] = step.preview.Index
				}
			case dto.StepFailed:
				report.FailedCount++
			case dto.StepOutcomeUnknown:
				res.RecoveryFact = recoveryFact
				report.UnknownCount++
				report.RequireInspectDDL = true
			}
			report.StepResults[i] = res
			if pgRes.stop || (pgRes.outcome == dto.StepFailed && !buildIn.continueOnError) || lease.Context().Err() != nil {
				stopped = true
			}
			continue
		}

		var execErr error
		var writeSent bool
		if oraExec != nil {
			stepKind := dto.ObjectTable
			if plan.action == dto.CleanupActionDrop {
				stepKind = step.dropKind
			}
			writeSent, execErr = oraExec.ExecOracleCleanupStep(lease.Context(), buildIn.database, buildIn.schema, plan.action, stepKind, step.preview.Targets[0])
		} else {
			lease.Conn().ResetWireTracker()
			execErr = execStmtWithLease(step.stmt)
			// Capture WriteSent() BEFORE any follow-up call so partial response bytes followed by disconnect
			// are still faithfully classified as outcome_unknown.
			writeSent = lease.Conn().WriteSent()
		}

		if execErr == nil {
			res.Outcome = dto.StepApplied
			report.SucceededCount++
			report.StepResults[i] = res
			continue
		}

		// For network databases (where WriteSent tracks TCP bytes), lease cancellation before any bytes
		// reached the wire proves the statement was never sent -> not_run.
		// For in-process SQLite (e.g. DROP TABLE/VIEW), WriteSent() is always false; once execution has
		// been dispatched past the pre-dispatch check above, a cancellation/session-lost error cannot prove
		// the DROP did not already complete and MUST be classified conservatively as outcome_unknown below.
		if dialect != dto.EngineSQLite && !writeSent && lease.Context().Err() != nil {
			res.Outcome = dto.StepNotRun
			report.StepResults[i] = res
			stopped = true
			continue
		}

		classified := lease.Conn().ClassifyError(execErr, false)
		if isCleanupOutcomeUnknown(dialect, execErr, classified, writeSent) ||
			(writeSent && lease.Context().Err() != nil && !hasDefinitiveServerRejection(dialect, classified)) {
			res.Outcome = dto.StepOutcomeUnknown
			res.ErrorCode = dto.ErrCommitOutcomeUnknown
			res.RawDBError = formatCleanupRawError(execErr, classified)
			res.RecoveryFact = recoveryFact
			report.UnknownCount++
			report.RequireInspectDDL = true
			report.StepResults[i] = res
			stopped = true
			continue
		}

		res.Outcome = dto.StepFailed
		if classified != nil {
			res.ErrorCode = classified.Code
		} else {
			res.ErrorCode = dto.ErrInternal
		}
		res.RawDBError = formatCleanupRawError(execErr, classified)
		report.FailedCount++
		report.StepResults[i] = res
		if !buildIn.continueOnError || lease.Context().Err() != nil {
			stopped = true
		}
	}

	if pgEvidence != nil {
		report.Removal = allocatePGRemovals(report.StepResults, plan.steps, pgEvidence, removedBy)
	}
	report.OverallStatus = computeCleanupOverallStatus(report, len(plan.steps))
	return report, nil
}

// allocatePGRemovals writes the removal records of a PostgreSQL DROP batch into its report, once, whatever each
// step's outcome: a target whose original object another step removed goes into the Cascaded list of its own
// step and into the AlsoRemoved list of the step that removed it, and the summary counts every record once. The
// outcomes stay as they are: a step that did not run is still not_run even when its targets are gone.
func allocatePGRemovals(
	results []dto.MigrationStepResult,
	steps []cleanupExecStep,
	evidence *driver.DropEvidence,
	removedBy map[int64]int,
) *dto.RemovalSummary {
	summary := &dto.RemovalSummary{}
	position := make(map[int]int, len(results))
	for i := range results {
		position[results[i].Index] = i
		results[i].Cascaded, results[i].AlsoRemoved = nil, nil
	}
	perStep := make(map[int]int)
	for i := range results {
		res := &results[i]
		if res.Outcome == dto.StepApplied && res.Completion == dto.CompletionExplicit {
			summary.ExplicitSteps++
		}
		for _, name := range steps[i].preview.Targets {
			identity, existed := evidence.Targets[name]
			if !existed {
				continue
			}
			by, removed := removedBy[identity.OID]
			if !removed {
				continue
			}
			summary.Targets++
			if by == res.Index {
				continue
			}
			res.Cascaded = append(res.Cascaded, dto.CascadedTarget{Target: name, ByStep: by})
			if at, ok := position[by]; ok {
				results[at].AlsoRemoved = append(results[at].AlsoRemoved, dto.RemovedTarget{Target: name, Step: res.Index})
			}
			perStep[by]++
		}
	}
	for i := range results {
		if n := perStep[results[i].Index]; n > 0 {
			summary.Cascaded = append(summary.Cascaded, dto.CascadeCount{ByStep: results[i].Index, Count: n})
		}
	}
	return summary
}

type sqliteTxStepResult struct {
	err         error
	rollbackErr error
	outcome     dto.StepOutcome
	stopBatch   bool
}

// executeSQLiteTruncateStep runs SQLite DELETE FROM (and optional sqlite_sequence cleanup) inside
// an explicit single-table transaction so a RAISE(FAIL, ...) or RAISE(IGNORE) delete trigger never
// leaves partial deletions or unreported remaining rows.
// All post-DELETE errors funnel through one finalizer that distinguishes whether COMMIT was attempted
// and whether the transaction is confirmed ended before allowing any subsequent step to run.
func executeSQLiteTruncateStep(
	ctx context.Context,
	conn driver.Conn,
	execConn driver.QueryExecutor,
	ctxExec driver.ContextExecutor,
	step cleanupExecStep,
) sqliteTxStepResult {
	if cerr := ctx.Err(); cerr != nil {
		return sqliteTxStepResult{err: cerr, outcome: dto.StepNotRun, stopBatch: true}
	}
	runExec := func(runCtx context.Context, stmt driver.BoundStatement) error {
		if ctxExec != nil {
			_, e := ctxExec.ExecWithContext(runCtx, stmt)
			return e
		}
		_, e := execConn.Exec(runCtx, stmt)
		return e
	}

	cleanupBeforeDelete := func(cancelErr error) sqliteTxStepResult {
		// DELETE has not been dispatched yet, so even if cleanup ROLLBACK fails we stop the batch
		// and record the rollback error without falsely telling the user the table may be cleared.
		rbErr := runExec(context.Background(), driver.BoundStatement{SQL: "ROLLBACK"})
		if rbErr == nil || isSQLiteNoActiveTxErr(rbErr) {
			return sqliteTxStepResult{err: cancelErr, outcome: dto.StepNotRun, stopBatch: true}
		}
		return sqliteTxStepResult{err: cancelErr, rollbackErr: rbErr, outcome: dto.StepFailed, stopBatch: true}
	}

	conn.ResetWireTracker()
	if err := runExec(ctx, driver.BoundStatement{SQL: "BEGIN IMMEDIATE"}); err != nil {
		if isSQLiteCancelErr(conn, err) {
			return cleanupBeforeDelete(err)
		}
		return sqliteTxStepResult{err: err, outcome: dto.StepFailed, stopBatch: ctx.Err() != nil}
	}

	finishTx := func(stepErr error, commitAttempted bool) sqliteTxStepResult {
		rbErr := runExec(context.Background(), driver.BoundStatement{SQL: "ROLLBACK"})
		if commitAttempted {
			// If explicit ROLLBACK succeeds, COMMIT definitively did not commit.
			if rbErr == nil {
				if isSQLiteCancelErr(conn, stepErr) {
					return sqliteTxStepResult{err: stepErr, outcome: dto.StepRolledBack, stopBatch: true}
				}
				return sqliteTxStepResult{err: stepErr, outcome: dto.StepFailed, stopBatch: ctx.Err() != nil}
			}
			// Otherwise (including "no transaction is active"), COMMIT may already have succeeded -> unknown!
			return sqliteTxStepResult{err: stepErr, rollbackErr: rbErr, outcome: dto.StepOutcomeUnknown, stopBatch: true}
		}

		// COMMIT was never attempted. Both explicit ROLLBACK success and "no transaction is active"
		// (e.g. SQLite auto-rolled-back after sqlite3_interrupt) confirm the transaction has ended rolled back.
		txConfirmedEnded := rbErr == nil || isSQLiteNoActiveTxErr(rbErr)
		if !txConfirmedEnded {
			// Transaction state on this connection cannot be confirmed -> never run further steps!
			return sqliteTxStepResult{err: stepErr, rollbackErr: rbErr, outcome: dto.StepOutcomeUnknown, stopBatch: true}
		}
		if isSQLiteCancelErr(conn, stepErr) {
			return sqliteTxStepResult{err: stepErr, outcome: dto.StepRolledBack, stopBatch: true}
		}
		// Engine returned an explicit non-cancel failure (e.g. trigger RAISE(FAIL, ...) or FK constraint)
		// and rollback is confirmed: preserve StepFailed even if the connection also disconnected
		// concurrently (stopBatch halts subsequent steps).
		return sqliteTxStepResult{err: stepErr, outcome: dto.StepFailed, stopBatch: ctx.Err() != nil}
	}

	if cerr := ctx.Err(); cerr != nil {
		return cleanupBeforeDelete(cerr)
	}
	if err := runExec(ctx, step.stmt); err != nil {
		return finishTx(err, false)
	}

	if step.sqliteResetSequence {
		if cerr := ctx.Err(); cerr != nil {
			return finishTx(cerr, false)
		}
		hasSeq, qerr := sqliteSequenceTableExists(ctx, execConn)
		if qerr != nil {
			return finishTx(qerr, false)
		}
		if hasSeq {
			seqStmt := driver.BoundStatement{
				SQL:  `DELETE FROM "main"."sqlite_sequence" WHERE name = ? COLLATE NOCASE`,
				Args: []any{step.sqliteTableName},
			}
			if err := runExec(ctx, seqStmt); err != nil {
				return finishTx(err, false)
			}
		}
	}

	// Verify inside the transaction before COMMIT that no rows remain (e.g. BEFORE DELETE trigger
	// calling RAISE(IGNORE) silently skips deleting a row without raising an error).
	if cerr := ctx.Err(); cerr != nil {
		return finishTx(cerr, false)
	}
	hasRemaining, checkErr := sqliteTableHasRemainingRows(ctx, execConn, step.sqliteTableName)
	if checkErr != nil {
		return finishTx(checkErr, false)
	}
	if hasRemaining {
		return finishTx(dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("表 %s 清空后仍有残留行，可能被 BEFORE DELETE 触发器 (RAISE(IGNORE)) 拦截，事务已回滚", step.sqliteTableName),
			"",
		), false)
	}

	if cerr := ctx.Err(); cerr != nil {
		return finishTx(cerr, false)
	}
	if err := runExec(ctx, driver.BoundStatement{SQL: "COMMIT"}); err != nil {
		return finishTx(err, true)
	}
	return sqliteTxStepResult{outcome: dto.StepApplied}
}

func isSQLiteNoActiveTxErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no transaction is active")
}

func isSQLiteCancelErr(conn driver.Conn, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	classified := conn.ClassifyError(err, false)
	return classified != nil && (classified.Code == dto.ErrStatementCanceled || classified.Code == dto.ErrSessionLost)
}

func sqliteSequenceTableExists(ctx context.Context, execConn driver.QueryExecutor) (bool, error) {
	stream, err := execConn.Query(ctx, driver.BoundStatement{
		SQL: `SELECT 1 FROM "main".sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence' LIMIT 1`,
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = stream.Close() }()
	_, ok, err := stream.Next(nil)
	if err != nil {
		return false, err
	}
	return ok, nil
}

func sqliteTableHasRemainingRows(ctx context.Context, execConn driver.QueryExecutor, tableName string) (bool, error) {
	stream, err := execConn.Query(ctx, driver.BoundStatement{
		SQL: fmt.Sprintf(`SELECT 1 FROM "main".%s LIMIT 1`, quoteDoubleIdent(tableName)),
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = stream.Close() }()
	_, ok, err := stream.Next(nil)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// readPGDropEvidence reads the DropEvidence of a PostgreSQL DROP plan before step 0 and rejects the plan when a
// target name already belongs to an object of another kind than the one selected.
func readPGDropEvidence(ctx context.Context, conn driver.Conn, schema string, cascade bool, steps []cleanupExecStep) (*driver.DropEvidence, *dto.AppError) {
	inspector, ok := conn.(driver.DropEvidenceInspector)
	if !ok {
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动无法读取删除依据，尚未执行任何删除语句", string(conn.Dialect()))
	}
	if _, ok := conn.(driver.GuardedDropExecutor); !ok {
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动无法在删除前核对对象身份，尚未执行任何删除语句", string(conn.Dialect()))
	}
	stepTargets := make([][]string, len(steps))
	for i, st := range steps {
		stepTargets[i] = st.preview.Targets
	}
	evidence, err := inspector.ReadDropEvidence(ctx, schema, cascade, stepTargets)
	if err != nil {
		classified := conn.ClassifyError(err, false)
		code := dto.ErrInternal
		if classified != nil && classified.Code != "" {
			code = classified.Code
		}
		return nil, dto.NewAppError(code, "读取删除依据失败，尚未执行任何删除语句", formatCleanupRawError(err, classified)).WithCause(err)
	}
	for _, st := range steps {
		for _, name := range st.preview.Targets {
			if identity, ok := evidence.Targets[name]; ok && identity.Kind != st.dropKind {
				return nil, dto.NewAppError(dto.ErrSchemaChanged, fmt.Sprintf(
					"目标对象已变化：%s 现在是%s，不是所选的%s。尚未执行任何删除语句，请刷新对象列表后重新选择",
					name, pgCurrentKindLabel(identity.Kind), objectKindLabel(st.dropKind)), "")
			}
		}
	}
	return &evidence, nil
}

func pgCurrentKindLabel(kind dto.ObjectKind) string {
	if kind == "" {
		return "其他类型的对象"
	}
	return objectKindLabel(kind)
}

// pgStepResult is the outcome of one PostgreSQL cleanup step: a guarded DROP or a lock-capped TRUNCATE.
type pgStepResult struct {
	outcome  dto.StepOutcome
	code     dto.ErrorCode
	rawError string
	// completion and changed go into the step result (see dto.MigrationStepResult).
	completion    dto.StepCompletion
	changed       []string
	verifyTargets []string
	// removed lists the selected targets, of this step and of later steps, that this step's committed
	// transaction proved it removed: they become the batch's removal records. Only set on an applied step.
	removed []driver.RelationGuard
	// stop ends the batch whatever continueOnError says: the session is gone, the step was canceled, or the
	// end of its transaction is not confirmed.
	stop bool
}

// mergeVerifyTargets merges a step's explicit targets with any selected cascade candidates that were guarded in
// the same transaction, preserving order without duplicates. Returns nil when there are no candidates so reports
// without cascade candidates continue to omit VerifyTargets and fall back to Targets.
func mergeVerifyTargets(targets []string, candidates []driver.RelationGuard) []string {
	if len(candidates) == 0 {
		return nil
	}
	out := make([]string, 0, len(targets)+len(candidates))
	seen := make(map[string]bool, len(targets)+len(candidates))
	for _, t := range targets {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, c := range candidates {
		if c.Name != "" && !seen[c.Name] {
			seen[c.Name] = true
			out = append(out, c.Name)
		}
	}
	return out
}

// executePGGuardedDropStep runs one PostgreSQL DROP step through driver.GuardedDropExecutor: in a transaction of
// its own, every target name is locked and checked against the identity read before step 0, and only then is
// the previewed DROP sent and committed. A name that now is another object stops the step without dropping
// anything. Nothing takes effect before COMMIT, so only a COMMIT sent without a definitive answer leaves the
// outcome unknown.
//
// The selected targets of later steps that the evidence predicts this DROP removes are checked in the same
// transaction as candidates: one whose name no longer resolves to its original object stops the step before the
// DROP, so the DROP cannot take along an object that took the name. The candidates the committed transaction saw
// gone are returned in removed. A target is done without sending anything only when removedBy holds its
// original OID, i.e. a committed earlier step proved it removed it. A target found missing or replaced without
// such a record fails as a changed target.
func executePGGuardedDropStep(
	ctx context.Context,
	conn driver.Conn,
	schema string,
	idx int,
	step cleanupExecStep,
	evidence *driver.DropEvidence,
	removedBy map[int64]int,
) pgStepResult {
	// Targets a committed earlier step proved it removed are done. Nothing is sent for them, so an object that
	// took one of their names since is never touched.
	var cascaded []dto.CascadedTarget
	for _, name := range step.preview.Targets {
		if identity, existed := evidence.Targets[name]; existed {
			if by, done := removedBy[identity.OID]; done {
				cascaded = append(cascaded, dto.CascadedTarget{Target: name, ByStep: by})
			}
		}
	}
	if len(cascaded) == len(step.preview.Targets) && len(cascaded) > 0 {
		return pgStepResult{outcome: dto.StepApplied, completion: dto.CompletionCascaded}
	}
	if len(cascaded) > 0 {
		// The previewed statement names every target, and one already gone fails the whole statement. Dropping
		// the rest would need SQL the user never saw. Nothing was read about the rest, so nothing is claimed.
		removed := make(map[string]bool, len(cascaded))
		for _, c := range cascaded {
			removed[c.Target] = true
		}
		var rest []string
		for _, name := range step.preview.Targets {
			if !removed[name] {
				rest = append(rest, name)
			}
		}
		msg := fmt.Sprintf("本步的部分目标已随前序步骤删除 (%s)，其余目标 %s 本步未执行，现状未核实。继续执行需要改写预览中的 SQL，本步未发送 DROP，请刷新对象列表后重新预览",
			describeCascadedTargets(cascaded), strings.Join(rest, "、"))
		return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: msg}
	}

	guards := make([]driver.RelationGuard, len(step.preview.Targets))
	for i, name := range step.preview.Targets {
		guards[i] = driver.RelationGuard{Name: name, Kind: step.dropKind, OID: evidence.Targets[name].OID}
	}
	var candidates []driver.RelationGuard
	if idx < len(evidence.Removes) {
		for _, name := range evidence.Removes[idx] {
			identity, existed := evidence.Targets[name]
			if !existed {
				continue
			}
			if _, done := removedBy[identity.OID]; done {
				continue
			}
			candidates = append(candidates, driver.RelationGuard{Name: name, Kind: identity.Kind, OID: identity.OID})
		}
	}
	result, err := conn.(driver.GuardedDropExecutor).ExecGuardedDrop(ctx, schema, guards, candidates, step.stmt)
	if err == nil {
		// The guarded targets were locked and checked under their original identity, and the DROP removed them.
		return pgStepResult{outcome: dto.StepApplied, completion: dto.CompletionExplicit, removed: append(guards, result.Cascaded...)}
	}
	var gdErr *driver.GuardedDropError
	if !errors.As(err, &gdErr) {
		// Without a phase nothing tells whether COMMIT was sent.
		classified := conn.ClassifyError(err, false)
		return pgStepResult{
			outcome:       dto.StepOutcomeUnknown,
			code:          dto.ErrCommitOutcomeUnknown,
			rawError:      formatCleanupRawError(err, classified),
			verifyTargets: mergeVerifyTargets(step.preview.Targets, candidates),
			stop:          true,
		}
	}

	var classified *dto.AppError
	if gdErr.Err != nil {
		classified = conn.ClassifyError(gdErr.Err, false)
	}
	_, rawMsg := formatCleanupStepError(conn, gdErr.Err, gdErr.RollbackErr)
	txUnconfirmed := gdErr.RollbackErr != nil
	transportLost := gdErr.Err != nil && isCleanupOutcomeUnknown(dto.EnginePostgres, gdErr.Err, classified, true)
	sqlState := ""
	if classified != nil {
		sqlState = classified.SQLState
	}
	codeOr := func(fallback dto.ErrorCode) dto.ErrorCode {
		if classified != nil && classified.Code != "" {
			return classified.Code
		}
		return fallback
	}
	withRaw := func(msg string) string {
		if rawMsg != "" {
			return msg + " (" + rawMsg + ")"
		}
		return msg
	}

	switch gdErr.Phase {
	case driver.GuardedDropBeforeDrop:
		if ctx.Err() != nil {
			return pgStepResult{outcome: dto.StepNotRun, stop: true}
		}
		if gdErr.Candidate {
			return pgCandidateFailure(gdErr, evidence, sqlState, withRaw, codeOr, txUnconfirmed || transportLost)
		}
		// Every name of the step may resolve elsewhere once its schema is gone or was renamed.
		allTargets := append([]string(nil), step.preview.Targets...)
		changed := gdErr.Changed != "" || sqlState == "42809"
		missing := !changed && sqlState == "42P01" && gdErr.LockFailed != ""
		if changed || missing {
			name := gdErr.Changed
			if missing {
				name = gdErr.LockFailed
			}
			// Nothing else may be sent on the connection while the end of the transaction is not confirmed,
			// so the original OID is only looked up once it is.
			if msg, ok := pgChangedTargetMessage(ctx, conn, step, evidence, name, missing, !txUnconfirmed); ok {
				return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: []string{name}, stop: txUnconfirmed}
			}
		}
		if changed {
			name, names := gdErr.Changed, []string{gdErr.Changed}
			if name == "" {
				name, names = strings.Join(step.preview.Targets, "、"), allTargets
			}
			msg := fmt.Sprintf("目标对象已变化：%s 已不是本次执行开始时的那个%s，可能被其他会话改名后重建。这一步已停止，没有删除任何对象，请刷新对象列表后重新预览",
				name, objectKindLabel(step.dropKind))
			return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: names, stop: txUnconfirmed}
		}
		if gdErr.SchemaMissing {
			// The first read, before any lock, found no such schema. Attribute it as a missing schema instead
			// of the lock error the missing relation would otherwise raise. No DROP was sent.
			msg := fmt.Sprintf("目标对象已变化：目标 Schema %s 已不存在，未发出 DROP 语句，请刷新对象列表后重新预览", schema)
			return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: allTargets, stop: txUnconfirmed}
		}
		if gdErr.SchemaChanged {
			// The schema row moved between the pre-lock read and the identity read, so a lock may have landed
			// on another schema's same-named relation. No DROP was sent.
			msg := fmt.Sprintf("目标对象已变化：加锁期间 Schema %s 被改名或替换，未发出 DROP 语句，请刷新对象列表后重新预览", schema)
			return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: allTargets, stop: txUnconfirmed}
		}
		stop := txUnconfirmed || transportLost
		if sqlState == "42P01" {
			return pgStepResult{outcome: dto.StepFailed, code: codeOr(dto.ErrInternal), rawError: rawMsg, stop: stop}
		}
		if gdErr.LockFailed != "" {
			// Not a failed DROP: the lock that keeps the name on the checked relation could not be taken.
			msg := fmt.Sprintf("删除前未能锁定 %s，为避免删错对象没有发出 DROP 语句", gdErr.LockFailed)
			if gdErr.LockNeedsPrivilege {
				msg = fmt.Sprintf("删除前未能锁定 %s：它的定义或行安全策略会再次引用自身，无法解析，只能用 LOCK TABLE 加锁，而这需要对它的 SELECT 权限。为避免删错对象没有发出 DROP 语句", gdErr.LockFailed)
			}
			msg, code := pgLockFailureMessage(gdErr.LockTimedOut, gdErr.LockWaitCap, sqlState, msg, codeOr(dto.ErrInternal))
			return pgStepResult{outcome: dto.StepFailed, code: code, rawError: withRaw(msg), stop: stop}
		}
		return pgStepResult{outcome: dto.StepFailed, code: codeOr(dto.ErrInternal), rawError: withRaw("删除前的核对没有完成，没有发出 DROP 语句"), stop: stop}
	case driver.GuardedDropInDrop:
		if ctx.Err() != nil || transportLost {
			// The DROP may have run, but its transaction never committed.
			return pgStepResult{outcome: dto.StepRolledBack, code: codeOr(dto.ErrSessionLost), rawError: rawMsg, stop: true}
		}
		if gdErr.LockTimedOut || sqlState == "55P03" {
			msg, code := pgLockFailureMessage(gdErr.LockTimedOut, gdErr.LockWaitCap, sqlState,
				"DROP 语句没有执行完，整步已回滚，没有删除任何对象", codeOr(dto.ErrInternal))
			return pgStepResult{outcome: dto.StepFailed, code: code, rawError: withRaw(msg), stop: txUnconfirmed}
		}
		return pgStepResult{outcome: dto.StepFailed, code: codeOr(dto.ErrInternal), rawError: rawMsg, stop: txUnconfirmed}
	case driver.GuardedDropAfterDrop:
		// Either way the DROP may have resolved its names in another schema, so every name of the step may now
		// lead to another object.
		switch {
		case gdErr.Changed != "":
			msg := fmt.Sprintf("目标对象已变化：DROP 执行后 %s 仍然存在，说明这条语句删除的不是核对过的对象 (Schema %s 可能在执行期间被改名或替换)。整步已回滚，没有删除任何对象，请刷新对象列表后重新预览",
				gdErr.Changed, schema)
			return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: append([]string(nil), step.preview.Targets...), stop: txUnconfirmed}
		case gdErr.SchemaChanged:
			msg := fmt.Sprintf("目标对象已变化：执行期间 Schema %s 被改名或替换，DROP 可能解析到了其他 Schema 中的同名对象。整步已回滚，没有删除任何对象，请刷新对象列表后重新预览", schema)
			return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: append([]string(nil), step.preview.Targets...), stop: txUnconfirmed}
		case ctx.Err() != nil || transportLost:
			return pgStepResult{outcome: dto.StepRolledBack, code: codeOr(dto.ErrSessionLost), rawError: rawMsg, stop: true}
		default:
			return pgStepResult{outcome: dto.StepFailed, code: codeOr(dto.ErrInternal), rawError: withRaw("删除后的复查没有完成，整步已回滚"), stop: txUnconfirmed}
		}
	default:
		res := pgCommitFailure(conn, pgTxEnd{
			err: gdErr.Err, commitSent: gdErr.CommitSent, rolledBack: gdErr.RolledBack, rollbackErr: gdErr.RollbackErr,
			lockTimedOut: gdErr.LockTimedOut, lockWaitCap: gdErr.LockWaitCap,
		}, "没有删除任何对象")
		if res.outcome == dto.StepOutcomeUnknown {
			res.verifyTargets = mergeVerifyTargets(step.preview.Targets, candidates)
		}
		return res
	}
}

// pgTxEnd is how the commit phase of a failed PostgreSQL cleanup transaction ended: what driver.GuardedDropError
// and driver.CappedTxError tell about it alike.
type pgTxEnd struct {
	err          error
	commitSent   bool
	rolledBack   bool
	rollbackErr  error
	lockTimedOut bool
	lockWaitCap  time.Duration
}

// pgCommitFailure words a PostgreSQL cleanup step, a guarded DROP or a lock-capped TRUNCATE, whose COMMIT failed;
// undone tells what was not changed. A server that answered COMMIT with ROLLBACK, or rejected it with an error,
// gave a definite answer and nothing took effect. A rejection keeps the server's SQLSTATE in the raw error: a lock
// wait that the transaction's cap ended while COMMIT ran deferred work (a deferred constraint check, say) becomes
// ErrLockTimeout with the cap in force, and any other 55P03 only a lock not obtained. Only a COMMIT that reached
// the wire without a definite answer leaves the outcome unknown; one that never reached it rolled back.
func pgCommitFailure(conn driver.Conn, end pgTxEnd, undone string) pgStepResult {
	if end.rolledBack {
		return pgStepResult{outcome: dto.StepRolledBack, code: dto.ErrTxAborted, rawError: "服务端对 COMMIT 回复了 ROLLBACK，这一步没有生效", stop: true}
	}
	var classified *dto.AppError
	if end.err != nil {
		classified = conn.ClassifyError(end.err, false)
	}
	_, rawMsg := formatCleanupStepError(conn, end.err, end.rollbackErr)
	code := dto.ErrInternal
	if classified != nil && classified.Code != "" {
		code = classified.Code
	}
	if isCleanupOutcomeUnknown(dto.EnginePostgres, end.err, classified, end.commitSent) {
		return pgStepResult{outcome: dto.StepOutcomeUnknown, code: dto.ErrCommitOutcomeUnknown, rawError: rawMsg, stop: true}
	}
	if !end.commitSent {
		if classified == nil || classified.Code == "" {
			code = dto.ErrStatementCanceled
		}
		return pgStepResult{outcome: dto.StepRolledBack, code: code, rawError: rawMsg, stop: true}
	}
	// The server rejected COMMIT, so the transaction is over and nothing took effect.
	stop := end.rollbackErr != nil
	sqlState := ""
	if classified != nil {
		sqlState = classified.SQLState
	}
	if end.lockTimedOut || sqlState == "55P03" {
		msg, lockCode := pgLockFailureMessage(end.lockTimedOut, end.lockWaitCap, sqlState, "服务端拒绝了 COMMIT，整步已回滚，"+undone, code)
		if rawMsg != "" {
			msg += " (" + rawMsg + ")"
		}
		return pgStepResult{outcome: dto.StepFailed, code: lockCode, rawError: msg, stop: stop}
	}
	return pgStepResult{outcome: dto.StepFailed, code: code, rawError: rawMsg, stop: stop}
}

// pgCandidateFailure reports a step stopped before its DROP by a candidate: a selected target of a later step that
// the DROP was expected to remove. No DROP was sent and nothing is attributed to the step.
func pgCandidateFailure(
	gdErr *driver.GuardedDropError,
	evidence *driver.DropEvidence,
	sqlState string,
	withRaw func(string) string,
	codeOr func(dto.ErrorCode) dto.ErrorCode,
	stop bool,
) pgStepResult {
	name := gdErr.Changed
	if name == "" {
		name = gdErr.LockFailed
	}
	what := objectKindLabel(evidence.Targets[name].Kind) + " " + name
	if gdErr.Changed != "" {
		// The candidate changed, not this step's own targets: only its name may now show another object.
		msg := fmt.Sprintf("目标对象已变化：本步预计会连带删除已选的%s，但原名下未找到预期对象，本步未发送 DROP，没有删除任何对象，请刷新对象列表后重新预览", what)
		return pgStepResult{outcome: dto.StepFailed, code: dto.ErrSchemaChanged, rawError: withRaw(msg), changed: []string{name}, stop: stop}
	}
	msg := fmt.Sprintf("删除前未能锁定本步预计会连带删除的%s，为避免删错对象没有发出 DROP 语句", what)
	if gdErr.LockNeedsPrivilege {
		msg = fmt.Sprintf("删除前未能锁定本步预计会连带删除的%s：它的定义或行安全策略会再次引用自身，无法解析，只能用 LOCK TABLE 加锁，而这需要对它的 SELECT 权限。为避免删错对象没有发出 DROP 语句", what)
	}
	msg, code := pgLockFailureMessage(gdErr.LockTimedOut, gdErr.LockWaitCap, sqlState, msg, codeOr(dto.ErrInternal))
	return pgStepResult{outcome: dto.StepFailed, code: code, rawError: withRaw(msg), stop: stop}
}

// pgLockFailureMessage words a statement of a PostgreSQL cleanup transaction that could not get its lock. A wait
// the transaction's lock wait cap ended becomes "等待数据库锁超时" with ErrLockTimeout and the cap in force. Any
// other 55P03, a NOWAIT refusal say, only says the lock was not available and keeps its code. Other errors keep
// msg and code. The SQLSTATE stays in the raw database error either way.
func pgLockFailureMessage(timedOut bool, limit time.Duration, sqlState, msg string, code dto.ErrorCode) (string, dto.ErrorCode) {
	switch {
	case timedOut:
		return fmt.Sprintf("等待数据库锁超时 (上限 %s)：%s", formatLockWait(limit), msg), dto.ErrLockTimeout
	case sqlState == "55P03":
		return "未能取得锁：" + msg, code
	default:
		return msg, code
	}
}

// executePGTruncateStep runs the previewed PostgreSQL TRUNCATE through driver.LockCappedExecutor: the same single
// statement, in a transaction of its own on the lease connection, with each lock wait capped. A statement that
// fails, or a connection lost before COMMIT, has taken no effect, so only a COMMIT sent without a definitive
// answer leaves the outcome unknown. A step that ends with its transaction confirmed over lets a
// continue-on-error batch go on; otherwise the batch stops.
func executePGTruncateStep(ctx context.Context, conn driver.Conn, step cleanupExecStep) pgStepResult {
	err := conn.(driver.LockCappedExecutor).ExecLockCapped(ctx, step.stmt)
	if err == nil {
		return pgStepResult{outcome: dto.StepApplied}
	}
	var txErr *driver.CappedTxError
	if !errors.As(err, &txErr) {
		// Without a phase nothing tells whether COMMIT was sent.
		classified := conn.ClassifyError(err, false)
		return pgStepResult{outcome: dto.StepOutcomeUnknown, code: dto.ErrCommitOutcomeUnknown, rawError: formatCleanupRawError(err, classified), stop: true}
	}
	var classified *dto.AppError
	if txErr.Err != nil {
		classified = conn.ClassifyError(txErr.Err, false)
	}
	_, rawMsg := formatCleanupStepError(conn, txErr.Err, txErr.RollbackErr)
	txUnconfirmed := txErr.RollbackErr != nil
	transportLost := txErr.Err != nil && isCleanupOutcomeUnknown(dto.EnginePostgres, txErr.Err, classified, true)
	sqlState := ""
	codeOr := func(fallback dto.ErrorCode) dto.ErrorCode {
		if classified != nil && classified.Code != "" {
			return classified.Code
		}
		return fallback
	}
	if classified != nil {
		sqlState = classified.SQLState
	}
	withRaw := func(msg string) string {
		if rawMsg != "" {
			return msg + " (" + rawMsg + ")"
		}
		return msg
	}

	switch txErr.Phase {
	case driver.CappedTxBeforeStmt:
		if ctx.Err() != nil {
			return pgStepResult{outcome: dto.StepNotRun, stop: true}
		}
		return pgStepResult{outcome: dto.StepFailed, code: codeOr(dto.ErrInternal), rawError: withRaw("清空前的准备没有完成，没有发出 TRUNCATE 语句"), stop: txUnconfirmed || transportLost}
	case driver.CappedTxInStmt:
		if ctx.Err() != nil || transportLost {
			// The TRUNCATE may have run, but its transaction never committed.
			return pgStepResult{outcome: dto.StepRolledBack, code: codeOr(dto.ErrSessionLost), rawError: rawMsg, stop: true}
		}
		if txErr.LockTimedOut || sqlState == "55P03" {
			msg, code := pgLockFailureMessage(txErr.LockTimedOut, txErr.LockWaitCap, sqlState,
				"TRUNCATE 语句没有执行完，整步已回滚，没有清空任何表", codeOr(dto.ErrInternal))
			return pgStepResult{outcome: dto.StepFailed, code: code, rawError: withRaw(msg), stop: txUnconfirmed}
		}
		return pgStepResult{outcome: dto.StepFailed, code: codeOr(dto.ErrInternal), rawError: rawMsg, stop: txUnconfirmed}
	default:
		return pgCommitFailure(conn, pgTxEnd{
			err: txErr.Err, commitSent: txErr.CommitSent, rolledBack: txErr.RolledBack, rollbackErr: txErr.RollbackErr,
			lockTimedOut: txErr.LockTimedOut, lockWaitCap: txErr.LockWaitCap,
		}, "没有清空任何表")
	}
}

// formatLockWait writes a lock wait cap in whole seconds when it is one, in milliseconds otherwise.
func formatLockWait(d time.Duration) string {
	if d > 0 && d%time.Second == 0 {
		return fmt.Sprintf("%d 秒", d/time.Second)
	}
	return fmt.Sprintf("%d 毫秒", d.Milliseconds())
}

// pgChangedTargetMessage describes a target of this step whose name no longer resolves to the object read before
// step 0: missing tells that the name resolves to nothing at all. No committed earlier step proved it removed the
// original, or the step would not have run, so the source is never claimed. The original is called gone only
// after its OID was looked up, which needs mayQuery. ok is false for a target that did not exist before step 0.
func pgChangedTargetMessage(
	ctx context.Context,
	conn driver.Conn,
	step cleanupExecStep,
	evidence *driver.DropEvidence,
	name string,
	missing, mayQuery bool,
) (string, bool) {
	identity, existed := evidence.Targets[name]
	if name == "" || !existed {
		return "", false
	}
	gone, known := false, false
	if inspector, ok := conn.(driver.DropEvidenceInspector); ok && mayQuery {
		if stillThere, err := inspector.ExistingRelations(ctx, []int64{identity.OID}); err == nil {
			gone, known = !stillThere[identity.OID], true
		}
	}
	const tail = "。本步未发送 DROP，没有删除任何对象，请刷新对象列表后重新预览"
	kind := objectKindLabel(step.dropKind)
	switch {
	case missing && known && gone:
		return fmt.Sprintf("目标对象已变化：原对象 %s 已不存在，无法确认删除来源%s", name, tail), true
	case missing && known:
		return fmt.Sprintf("目标对象已变化：原名下已找不到 %s，原对象仍在，可能已被改名或移到其他 Schema%s", name, tail), true
	case missing:
		return fmt.Sprintf("目标对象已变化：原名下已找不到 %s%s", name, tail), true
	case known && gone:
		return fmt.Sprintf("目标对象已变化：%s 已不是本次执行开始时的那个%s，原对象已不存在，无法确认删除来源%s", name, kind, tail), true
	default:
		return fmt.Sprintf("目标对象已变化：%s 已不是本次执行开始时的那个%s，可能被其他会话改名后重建%s", name, kind, tail), true
	}
}

// describeCascadedTargets lists cascaded targets by the step that removed them, numbering steps from 1.
func describeCascadedTargets(cascaded []dto.CascadedTarget) string {
	var order []int
	byStep := make(map[int][]string)
	for _, c := range cascaded {
		if _, seen := byStep[c.ByStep]; !seen {
			order = append(order, c.ByStep)
		}
		byStep[c.ByStep] = append(byStep[c.ByStep], c.Target)
	}
	parts := make([]string, len(order))
	for i, step := range order {
		parts[i] = fmt.Sprintf("%s 随步骤 %d 删除", strings.Join(byStep[step], "、"), step+1)
	}
	return strings.Join(parts, "；")
}

// orderPGDependencyOrderedSteps reads the dependencies among the views / materialized views of the
// dependencyOrdered steps and rearranges those steps, within the positions they already occupy, so each
// object is dropped before the relations it depends on. Other steps keep their positions and every step
// keeps its exact SQL; indexes are renumbered to the execution order. Nothing has been dispatched when
// this runs, so a failed dependency read aborts the request without executing any step. When stopOnError
// is set, mutually dependent objects are rejected here as well: one DROP each can never succeed for them
// under RESTRICT, and running the batch would only drop unrelated objects before failing at the cycle.
func orderPGDependencyOrderedSteps(ctx context.Context, conn driver.Conn, schema string, steps []cleanupExecStep, stopOnError bool) *dto.AppError {
	var slots []int
	for i, st := range steps {
		if st.dependencyOrdered && len(st.preview.Targets) == 1 {
			slots = append(slots, i)
		}
	}
	if len(slots) < 2 {
		return nil
	}
	inspector, ok := conn.(driver.ViewDependencyInspector)
	if !ok {
		return dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动无法读取视图依赖关系，尚未执行任何删除语句", string(conn.Dialect()))
	}
	names := make([]string, len(slots))
	for i, slot := range slots {
		names[i] = steps[slot].preview.Targets[0]
	}
	deps, err := inspector.ListViewDependencies(ctx, schema, names)
	if err != nil {
		classified := conn.ClassifyError(err, false)
		code := dto.ErrInternal
		if classified != nil && classified.Code != "" {
			code = classified.Code
		}
		return dto.NewAppError(code, "读取视图依赖关系失败，尚未执行任何删除语句", formatCleanupRawError(err, classified)).WithCause(err)
	}

	references := viewDependencyGraph(names, deps)
	if stopOnError {
		if cycles := dependencyCycles(references); len(cycles) > 0 {
			return dependencyCycleError(steps, slots, references, cycles)
		}
	}

	order := dependentsFirstOrder(references)
	picked := make([]cleanupExecStep, len(slots))
	for i, pos := range order {
		picked[i] = steps[slots[pos]]
	}
	for i, slot := range slots {
		steps[slot] = picked[i]
	}
	for i := range steps {
		steps[i].preview.Index = i
	}
	return nil
}

// viewDependencyGraph maps deps onto positions in names: references[d] lists the positions that names[d]
// depends on, so d must be dropped before each of them. Unknown names, self-references and duplicate
// edges are ignored.
func viewDependencyGraph(names []string, deps []driver.ViewDependency) [][]int {
	pos := make(map[string]int, len(names))
	for i, n := range names {
		if _, dup := pos[n]; !dup {
			pos[n] = i
		}
	}
	references := make([][]int, len(names))
	seen := make(map[[2]int]bool, len(deps))
	for _, dep := range deps {
		d, okD := pos[dep.Dependent]
		r, okR := pos[dep.Referenced]
		if !okD || !okR || d == r || seen[[2]int{d, r}] {
			continue
		}
		seen[[2]int{d, r}] = true
		references[d] = append(references[d], r)
	}
	return references
}

// dependentsFirstOrder returns all positions ordered so that every dependent comes before the positions it
// references. Unconstrained objects keep their original relative order. A dependency cycle (only reached
// with ContinueOnError) cannot be dropped under RESTRICT in any order, so it is broken at its earliest
// object and PostgreSQL rejects those statements as usual.
func dependentsFirstOrder(references [][]int) []int {
	n := len(references)
	pendingDependents := make([]int, n)
	for _, refs := range references {
		for _, r := range refs {
			pendingDependents[r]++
		}
	}

	done := make([]bool, n)
	order := make([]int, 0, n)
	for len(order) < n {
		next := -1
		for i := 0; i < n; i++ {
			if !done[i] && pendingDependents[i] == 0 {
				next = i
				break
			}
		}
		if next < 0 {
			for i := 0; i < n; i++ {
				if !done[i] {
					next = i
					break
				}
			}
		}
		done[next] = true
		order = append(order, next)
		for _, r := range references[next] {
			pendingDependents[r]--
		}
	}
	return order
}

// dependencyCycles returns the strongly connected components with more than one member (Tarjan), each as
// ascending positions, ordered by their first position.
func dependencyCycles(references [][]int) [][]int {
	n := len(references)
	index := make([]int, n)
	low := make([]int, n)
	onStack := make([]bool, n)
	for i := range index {
		index[i] = -1
	}
	var stack []int
	var cycles [][]int
	nextIndex := 0
	var visit func(v int)
	visit = func(v int) {
		index[v] = nextIndex
		low[v] = nextIndex
		nextIndex++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range references[v] {
			if index[w] < 0 {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] != index[v] {
			return
		}
		var component []int
		for {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[w] = false
			component = append(component, w)
			if w == v {
				break
			}
		}
		if len(component) > 1 {
			slices.Sort(component)
			cycles = append(cycles, component)
		}
	}
	for v := 0; v < n; v++ {
		if index[v] < 0 {
			visit(v)
		}
	}
	slices.SortFunc(cycles, func(a, b []int) int { return a[0] - b[0] })
	return cycles
}

// dependencyCycleError names every group of mutually dependent objects and how the user can still drop
// it, before any DROP has been dispatched.
func dependencyCycleError(steps []cleanupExecStep, slots []int, references [][]int, cycles [][]int) *dto.AppError {
	dependents := make([][]int, len(references))
	for d, refs := range references {
		for _, r := range refs {
			dependents[r] = append(dependents[r], d)
		}
	}
	nameAt := func(p int) string { return steps[slots[p]].preview.Targets[0] }
	joinNames := func(positions []int) string {
		names := make([]string, len(positions))
		for i, p := range positions {
			names[i] = nameAt(p)
		}
		return strings.Join(names, "、")
	}

	parts := make([]string, 0, len(cycles))
	for _, cycle := range cycles {
		kind := steps[slots[cycle[0]]].dropKind
		sameKind := true
		inCycle := make(map[int]bool, len(cycle))
		for _, p := range cycle {
			inCycle[p] = true
			if steps[slots[p]].dropKind != kind {
				sameKind = false
			}
		}
		list := joinNames(cycle)
		if sameKind {
			// Selected objects outside the cycle that depend on it, directly or through each other, keep
			// blocking the merged DROP of the cycle, so they have to be dropped first.
			var outside []int
			queued := make(map[int]bool)
			queue := append([]int(nil), cycle...)
			for len(queue) > 0 {
				p := queue[0]
				queue = queue[1:]
				for _, d := range dependents[p] {
					if inCycle[d] || queued[d] {
						continue
					}
					queued[d] = true
					outside = append(outside, d)
					queue = append(queue, d)
				}
			}
			slices.Sort(outside)
			label := objectKindLabel(kind)
			hint := fmt.Sprintf("请只勾选这几个%s重新发起删除 (若它们仍被未选中的对象依赖，RESTRICT 依旧会拒绝)", label)
			if len(outside) > 0 {
				hint = fmt.Sprintf("请先删除依赖它们的 %s，再只勾选这几个%s重新发起删除", joinNames(outside), label)
			}
			parts = append(parts, fmt.Sprintf(
				"%s %s 互相依赖，RESTRICT 下只能写进同一条 DROP %s 一起删除：%s",
				label, list, pgDropKeyword(kind), hint,
			))
			continue
		}
		parts = append(parts, fmt.Sprintf(
			"视图与物化视图 %s 互相依赖，无法写进同一条 DROP，RESTRICT 下无法删除：如确需删除请勾选 CASCADE",
			list,
		))
	}
	return dto.NewAppError(dto.ErrInvalidArgument, strings.Join(parts, "；")+"。尚未执行任何删除语句", "")
}

func validateTargetSnapshot(
	connID string,
	database string,
	schema string,
	snap dto.OperationTargetSnapshot,
) (driver.SourceRef, *dto.AppError) {
	if strings.TrimSpace(connID) == "" {
		return driver.SourceRef{}, dto.NewAppError(dto.ErrInvalidArgument, "连接 ID 不能为空", "")
	}
	if snap.ConnectionID == "" || snap.ConfigVersion == 0 {
		return driver.SourceRef{}, dto.NewAppError(dto.ErrPlanInvalidated, "缺少预览目标快照，请重新预览后再执行", "")
	}
	if snap.ConnectionID != connID {
		return driver.SourceRef{}, dto.NewAppError(dto.ErrPlanInvalidated, "目标快照所属连接与当前请求不一致，请重新预览", "")
	}
	if database != "" && (snap.Database == "" || !cleanupDBEqual(snap.Engine, database, snap.Database)) {
		return driver.SourceRef{}, dto.NewAppError(dto.ErrPlanInvalidated, "目标快照所属数据库与当前请求不一致，请重新预览", "")
	}
	if schema != "" && (snap.Schema == "" || schema != snap.Schema) {
		return driver.SourceRef{}, dto.NewAppError(dto.ErrPlanInvalidated, "目标快照所属 Schema 与当前请求不一致，请重新预览", "")
	}
	return driver.SourceRef{
		ConnectionID:   snap.ConnectionID,
		ConfigVersion:  snap.ConfigVersion,
		LifecycleEpoch: snap.LifecycleEpoch,
		Target: driver.ResolvedTarget{
			Engine:   snap.Engine,
			Host:     snap.Host,
			Port:     snap.Port,
			FilePath: snap.FilePath,
			Database: snap.Database,
			Schema:   snap.Schema,
			ReadOnly: snap.ReadOnly,
		},
	}, nil
}

func cleanupDBEqual(engine dto.EngineType, a, b string) bool {
	if engine == dto.EngineSQLite {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// validateSQLiteCleanupDB ensures SQLite cleanup preview, execution, and post-checks only ever target the "main"
// database: an empty name defaults to "main", case variants of "main" are accepted, and any other name is
// rejected verbatim (without TrimSpace). This constraint applies only to dedicated cleanup/verify connections.
func validateSQLiteCleanupDB(db string) *dto.AppError {
	if db == "" || strings.EqualFold(db, "main") {
		return nil
	}
	return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("SQLite 清理与核对仅支持 main 数据库，不支持 %q", db), db)
}

// buildCleanupSteps is the single source of truth shared between PreviewCleanup and execution.
func buildCleanupSteps(dialect dto.EngineType, in cleanupBuildInput) (cleanupPlan, *dto.AppError) {
	switch in.action {
	case dto.CleanupActionTruncate:
		return buildTruncateSteps(dialect, in)
	case dto.CleanupActionDrop:
		return buildDropSteps(dialect, in)
	default:
		return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "不支持的清理操作类型", string(in.action))
	}
}

func buildTruncateSteps(dialect dto.EngineType, in cleanupBuildInput) (cleanupPlan, *dto.AppError) {
	tables, err := sanitizeUniqueNames(in.tables, "表名")
	if err != nil {
		return cleanupPlan{}, err
	}
	if len(tables) == 0 {
		return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "请至少选择一张要清空的表", "")
	}

	schema := in.schema
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	db := in.database
	if (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB) && db == "" {
		return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "请先指定目标数据库", "")
	}
	if dialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(db); dbErr != nil {
			return cleanupPlan{}, dbErr
		}
	}

	plan := cleanupPlan{
		action:        dto.CleanupActionTruncate,
		dialect:       dialect,
		confirmTarget: computeConfirmTarget(dialect, db, in.connName, tables),
	}

	switch dialect {
	case dto.EnginePostgres:
		// PostgreSQL: merge all selected tables into ONE statement so selecting parent + child tables
		// succeeds under default RESTRICT without requiring CASCADE.
		qualified := make([]string, len(tables))
		for i, t := range tables {
			qualified[i] = quoteDoubleIdent(schema) + "." + quoteDoubleIdent(t)
		}
		var sb strings.Builder
		sb.WriteString("TRUNCATE TABLE ")
		sb.WriteString(strings.Join(qualified, ", "))
		if in.restartIdentity {
			sb.WriteString(" RESTART IDENTITY")
		}
		if in.cascade {
			sb.WriteString(" CASCADE")
		} else {
			sb.WriteString(" RESTRICT")
		}
		sqlStr := sb.String()
		title := fmt.Sprintf("清空表 %s", tables[0])
		if len(tables) > 1 {
			title = fmt.Sprintf("合并清空 %d 张表 (%s)", len(tables), strings.Join(tables, ", "))
		}
		plan.steps = []cleanupExecStep{{
			preview: dto.CleanupPreviewStep{
				Index:   0,
				Targets: tables,
				Title:   title,
				SQL:     sqlStr,
			},
			stmt: driver.BoundStatement{SQL: sqlStr},
		}}
		plan.planAtomicity = dto.AtomicitySingleStmt
		// PG TRUNCATE without ONLY includes partitioned/inherited child tables even under RESTRICT.
		plan.mayAffectOtherTables = true
		if in.cascade {
			plan.warnings = append(plan.warnings, "已勾选 CASCADE：PostgreSQL 将级联清空所有外键引用所选表的其他表 (可能包含未选中的表)")
		}
		plan.warnings = append(plan.warnings, "PostgreSQL 不带 ONLY 的 TRUNCATE 默认包含分区子表或继承子表，影响可能超出当前所选表")

	case dto.EngineSQLite:
		plan.steps = make([]cleanupExecStep, len(tables))
		for i, t := range tables {
			qTable := quoteDoubleIdent("main") + "." + quoteDoubleIdent(t)
			delSQL := fmt.Sprintf("DELETE FROM %s", qTable)
			displaySQL := fmt.Sprintf("BEGIN IMMEDIATE;\n%s;\nCOMMIT;", delSQL)
			var params []string
			var notes []string
			if in.restartIdentity {
				displaySQL = fmt.Sprintf("BEGIN IMMEDIATE;\n%s;\nDELETE FROM \"main\".\"sqlite_sequence\" WHERE name = ? COLLATE NOCASE;\nCOMMIT;", delSQL)
				params = []string{t}
				notes = []string{"仅在目标库存在 sqlite_sequence 表时执行自增序列重置"}
			}
			plan.steps[i] = cleanupExecStep{
				preview: dto.CleanupPreviewStep{
					Index:   i,
					Targets: []string{t},
					Title:   fmt.Sprintf("清空表 %s", t),
					SQL:     displaySQL,
					Params:  params,
					Notes:   notes,
				},
				sqliteSingleTableTx: true,
				sqliteTableName:     t,
				sqliteResetSequence: in.restartIdentity,
				stmt:                driver.BoundStatement{SQL: delSQL},
			}
		}
		if len(tables) == 1 {
			plan.planAtomicity = dto.AtomicityTransactional
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		plan.mayAffectOtherTables = true
		plan.warnings = append(plan.warnings, "SQLite 不支持 TRUNCATE TABLE，已改用单表显式事务内的 DELETE FROM；该操作会触发适用的删除触发器，启用外键 (PRAGMA foreign_keys = ON) 时还会执行 ON DELETE 动作，实际影响可能超出所选表")

	case dto.EngineMySQL, dto.EngineMariaDB, dto.EngineFake:
		plan.steps = make([]cleanupExecStep, len(tables))
		for i, t := range tables {
			targetSQL := quoteBacktickIdent(t)
			if db != "" {
				targetSQL = quoteBacktickIdent(db) + "." + targetSQL
			}
			sqlStr := fmt.Sprintf("TRUNCATE TABLE %s", targetSQL)
			plan.steps[i] = cleanupExecStep{
				preview: dto.CleanupPreviewStep{
					Index:   i,
					Targets: []string{t},
					Title:   fmt.Sprintf("清空表 %s", t),
					SQL:     sqlStr,
				},
				stmt: driver.BoundStatement{SQL: sqlStr},
			}
		}
		if len(tables) == 1 {
			plan.planAtomicity = dto.AtomicitySingleStmt
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		plan.mayAffectOtherTables = false
		plan.warnings = append(plan.warnings, "MySQL / MariaDB 的 TRUNCATE 属于 DDL，会触发隐式提交且无法回滚，并将重置自增计数")

	case dto.EngineOracle:
		if schema == "" {
			return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 清空表必须指定目标 Schema (owner)", "")
		}
		if err := validateOracleCleanupIdent(schema, "Schema (owner)"); err != nil {
			return cleanupPlan{}, err
		}
		if in.cascade {
			return cleanupPlan{}, dto.NewAppError(dto.ErrUnsupported, "Oracle 受限清理暂不支持 TRUNCATE ... CASCADE，请先单独处理子表外键引用", "")
		}
		if in.restartIdentity {
			return cleanupPlan{}, dto.NewAppError(dto.ErrUnsupported, "Oracle 受限清理不支持通用 RESTART IDENTITY 选项", "")
		}
		plan.steps = make([]cleanupExecStep, len(tables))
		for i, t := range tables {
			if err := validateOracleCleanupIdent(t, "表名"); err != nil {
				return cleanupPlan{}, err
			}
			sqlStr := fmt.Sprintf("TRUNCATE TABLE %s.%s", quoteDoubleIdent(schema), quoteDoubleIdent(t))
			plan.steps[i] = cleanupExecStep{
				preview: dto.CleanupPreviewStep{
					Index:   i,
					Targets: []string{t},
					Title:   fmt.Sprintf("清空表 %s", t),
					SQL:     sqlStr,
				},
				dropKind: dto.ObjectTable,
				stmt:     driver.BoundStatement{SQL: sqlStr},
			}
		}
		if len(tables) == 1 {
			plan.planAtomicity = dto.AtomicitySingleStmt
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		plan.mayAffectOtherTables = false
		plan.warnings = append(plan.warnings,
			"Oracle 的 TRUNCATE TABLE 属于自动提交 DDL，无法在失败后回滚，且不会重置 IDENTITY 自增序列值；执行时按 \"OWNER\".\"NAME\" 解析目标且无法在 DDL 期间跨语句持锁，请避免并发执行 DDL 或同名重建",
			"若存在其他表指向目标表的启用外键，不带 CASCADE 的 TRUNCATE 将被数据库拒绝 (ORA-02266)",
		)

	default:
		return cleanupPlan{}, dto.NewAppError(dto.ErrUnsupported, "当前引擎暂不支持清空表操作", string(dialect))
	}

	return plan, nil
}

func buildDropSteps(dialect dto.EngineType, in cleanupBuildInput) (cleanupPlan, *dto.AppError) {
	objs, err := sanitizeUniqueObjects(dialect, in.objects)
	if err != nil {
		return cleanupPlan{}, err
	}
	if len(objs) == 0 {
		return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "请至少选择一个要删除的对象", "")
	}

	schema := in.schema
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	db := in.database
	if (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB) && db == "" {
		return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "请先指定目标数据库", "")
	}
	if dialect == dto.EngineSQLite {
		if dbErr := validateSQLiteCleanupDB(db); dbErr != nil {
			return cleanupPlan{}, dbErr
		}
	}

	allNames := make([]string, len(objs))
	hasTable := false
	hasView := false
	for i, o := range objs {
		allNames[i] = o.Name
		switch o.Kind {
		case dto.ObjectTable:
			hasTable = true
		case dto.ObjectView:
			hasView = true
		}
	}

	plan := cleanupPlan{
		action:        dto.CleanupActionDrop,
		dialect:       dialect,
		confirmTarget: computeConfirmTarget(dialect, db, in.connName, allNames),
	}

	switch dialect {
	case dto.EnginePostgres:
		suffix := " RESTRICT"
		if in.cascade {
			suffix = " CASCADE"
		}
		if !in.continueOnError {
			// Group objects of the same kind in dependency-safe order (view -> matview -> table -> sequence)
			// so dependent views/matviews are dropped before underlying tables, parent+child tables drop
			// together cleanly, and sequences drop after tables referencing them.
			grouped := make(map[dto.ObjectKind][]string)
			for _, o := range objs {
				grouped[o.Kind] = append(grouped[o.Kind], o.Name)
			}
			kindPriority := []dto.ObjectKind{
				dto.ObjectView,
				dto.ObjectMatView,
				dto.ObjectTable,
				dto.ObjectSequence,
			}
			// Under RESTRICT a view and a materialized view may depend on each other in either direction and
			// one DROP statement cannot name both kinds, so when both are selected each of them gets its own
			// step and execution orders those steps by their actual dependencies.
			splitViews := !in.cascade && len(grouped[dto.ObjectView]) > 0 && len(grouped[dto.ObjectMatView]) > 0
			// An earlier statement may already have removed some targets of a later group: DROP VIEW ... CASCADE
			// takes the materialized views reading from it along, and a table or a view takes the sequences
			// owned by its columns along even under RESTRICT. One missing name fails a whole merged statement,
			// so such groups get one step per object; execution then recognizes an implicitly removed target
			// while the others are still dropped.
			mayLoseTargets := func(kind dto.ObjectKind) bool {
				switch kind {
				case dto.ObjectMatView:
					return in.cascade && len(grouped[dto.ObjectView]) > 0
				case dto.ObjectSequence:
					return len(grouped[dto.ObjectTable]) > 0 || len(grouped[dto.ObjectView]) > 0
				default:
					return false
				}
			}
			for _, kind := range kindPriority {
				names := grouped[kind]
				if len(names) == 0 {
					continue
				}
				if splitViews && (kind == dto.ObjectView || kind == dto.ObjectMatView) {
					for _, n := range names {
						step := pgSingleObjectDropStep(len(plan.steps), schema, kind, n, suffix)
						step.dependencyOrdered = true
						plan.steps = append(plan.steps, step)
					}
					continue
				}
				if mayLoseTargets(kind) {
					for _, n := range names {
						plan.steps = append(plan.steps, pgSingleObjectDropStep(len(plan.steps), schema, kind, n, suffix))
					}
					continue
				}
				qualified := make([]string, len(names))
				for i, n := range names {
					qualified[i] = quoteDoubleIdent(schema) + "." + quoteDoubleIdent(n)
				}
				kw := pgDropKeyword(kind)
				sqlStr := fmt.Sprintf("DROP %s %s%s", kw, strings.Join(qualified, ", "), suffix)
				title := fmt.Sprintf("删除%s %s", objectKindLabel(kind), names[0])
				if len(names) > 1 {
					title = fmt.Sprintf("合并删除 %d 个%s (%s)", len(names), objectKindLabel(kind), strings.Join(names, ", "))
				}
				plan.steps = append(plan.steps, cleanupExecStep{
					preview: dto.CleanupPreviewStep{
						Index:   len(plan.steps),
						Targets: names,
						Title:   title,
						SQL:     sqlStr,
					},
					dropKind: kind,
					stmt:     driver.BoundStatement{SQL: sqlStr},
				})
			}
		} else {
			plan.steps = make([]cleanupExecStep, len(objs))
			for i, o := range objs {
				plan.steps[i] = pgSingleObjectDropStep(i, schema, o.Kind, o.Name, suffix)
				plan.steps[i].dependencyOrdered = !in.cascade && (o.Kind == dto.ObjectView || o.Kind == dto.ObjectMatView)
			}
		}
		dependencyOrdered := 0
		for _, st := range plan.steps {
			if st.dependencyOrdered {
				dependencyOrdered++
			}
		}
		if dependencyOrdered < 2 {
			for i := range plan.steps {
				plan.steps[i].dependencyOrdered = false
			}
		} else {
			plan.warnings = append(plan.warnings, "所选视图 / 物化视图将逐个删除：执行前会读取它们之间的实际依赖，先删除依赖方，再删除被依赖的对象 (仍为 RESTRICT)，因此实际执行顺序可能与此处列出的不同")
		}
		if len(plan.steps) == 1 {
			plan.planAtomicity = dto.AtomicitySingleStmt
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		// Even under RESTRICT, dropping a table drops what it owns: the partitions of a partitioned table, which
		// may live in other schemas, and the sequences owned by its columns. A view column can also own a
		// sequence that DROP VIEW ... RESTRICT removes along with the view.
		plan.mayAffectOtherTables = in.cascade || hasTable
		if hasTable {
			plan.warnings = append(plan.warnings, "删除分区父表可能同时删除未选中的分区；列拥有的序列也可能随所属对象删除")
		} else if hasView {
			plan.warnings = append(plan.warnings, "列拥有的序列也可能随所属视图删除")
		}
		if in.cascade {
			plan.warnings = append(plan.warnings, "已勾选 CASCADE：PostgreSQL 将级联删除依赖上述对象的视图、外键约束或其他对象 (可能包含未选中的对象)")
		}

	case dto.EngineSQLite:
		plan.steps = make([]cleanupExecStep, len(objs))
		for i, o := range objs {
			kw := "TABLE"
			if o.Kind == dto.ObjectView {
				kw = "VIEW"
			}
			sqlStr := fmt.Sprintf("DROP %s %s.%s", kw, quoteDoubleIdent("main"), quoteDoubleIdent(o.Name))
			plan.steps[i] = cleanupExecStep{
				preview: dto.CleanupPreviewStep{
					Index:   i,
					Targets: []string{o.Name},
					Title:   fmt.Sprintf("删除%s %s", objectKindLabel(o.Kind), o.Name),
					SQL:     sqlStr,
				},
				stmt: driver.BoundStatement{SQL: sqlStr},
			}
		}
		if len(plan.steps) == 1 {
			plan.planAtomicity = dto.AtomicitySingleStmt
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		// SQLite DROP TABLE performs implicit row deletion and may trigger ON DELETE actions when foreign_keys = ON.
		plan.mayAffectOtherTables = hasTable
		if hasTable {
			plan.warnings = append(plan.warnings, "SQLite 启用外键 (PRAGMA foreign_keys = ON) 时，DROP TABLE 会隐式删除表内行并可能触发 ON DELETE 动作波及其他表")
		}

	case dto.EngineMySQL, dto.EngineMariaDB, dto.EngineFake:
		plan.steps = make([]cleanupExecStep, len(objs))
		for i, o := range objs {
			kw := mysqlDropKeyword(o.Kind)
			targetSQL := quoteBacktickIdent(o.Name)
			if db != "" {
				targetSQL = quoteBacktickIdent(db) + "." + targetSQL
			}
			sqlStr := fmt.Sprintf("DROP %s %s", kw, targetSQL)
			plan.steps[i] = cleanupExecStep{
				preview: dto.CleanupPreviewStep{
					Index:   i,
					Targets: []string{o.Name},
					Title:   fmt.Sprintf("删除%s %s", objectKindLabel(o.Kind), o.Name),
					SQL:     sqlStr,
				},
				stmt: driver.BoundStatement{SQL: sqlStr},
			}
		}
		if len(plan.steps) == 1 {
			plan.planAtomicity = dto.AtomicitySingleStmt
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		plan.mayAffectOtherTables = false
		plan.warnings = append(plan.warnings, "MySQL / MariaDB 的 DROP 属于 DDL，会触发隐式提交且无法回滚")

	case dto.EngineOracle:
		if schema == "" {
			return cleanupPlan{}, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 删除对象必须指定目标 Schema (owner)", "")
		}
		if err := validateOracleCleanupIdent(schema, "Schema (owner)"); err != nil {
			return cleanupPlan{}, err
		}
		if in.cascade {
			return cleanupPlan{}, dto.NewAppError(dto.ErrUnsupported, "Oracle 受限清理暂不支持 DROP ... CASCADE CONSTRAINTS / PURGE，请先手动处理依赖对象", "")
		}
		plan.steps = make([]cleanupExecStep, len(objs))
		for i, o := range objs {
			if err := validateOracleCleanupIdent(o.Name, "对象名"); err != nil {
				return cleanupPlan{}, err
			}
			kw := pgDropKeyword(o.Kind)
			sqlStr := fmt.Sprintf("DROP %s %s.%s", kw, quoteDoubleIdent(schema), quoteDoubleIdent(o.Name))
			plan.steps[i] = cleanupExecStep{
				preview: dto.CleanupPreviewStep{
					Index:   i,
					Targets: []string{o.Name},
					Title:   fmt.Sprintf("删除%s %s", objectKindLabel(o.Kind), o.Name),
					SQL:     sqlStr,
				},
				dropKind: o.Kind,
				stmt:     driver.BoundStatement{SQL: sqlStr},
			}
		}
		if len(plan.steps) == 1 {
			plan.planAtomicity = dto.AtomicitySingleStmt
		} else {
			plan.planAtomicity = dto.AtomicityNonAtomic
		}
		plan.mayAffectOtherTables = false
		plan.warnings = append(plan.warnings, "Oracle 的 DROP 属于自动提交 DDL，无法在失败后回滚；多目标清理如中途失败，已完成步骤不会撤销；执行时按 \"OWNER\".\"NAME\" 解析目标且无法在 DDL 期间跨语句持锁，请避免并发执行 DDL 或同名重建")
		if hasTable {
			plan.warnings = append(plan.warnings, "不带 PURGE 的 DROP TABLE 可能将表移入 Oracle 回收站 (RECYCLEBIN)，同时会删除附属索引与触发器；若存在其他表的外键引用 (包括已禁用的外键) 将被数据库拒绝 (ORA-02449)")
		}

	default:
		return cleanupPlan{}, dto.NewAppError(dto.ErrUnsupported, "当前引擎暂不支持删除对象操作", string(dialect))
	}

	return plan, nil
}

func sanitizeUniqueNames(names []string, label string) ([]string, *dto.AppError) {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("%s不能为空", label), "")
		}
		if strings.ContainsRune(n, '\x00') {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("%s包含非法空字符", label), "")
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out, nil
}

func sanitizeUniqueObjects(dialect dto.EngineType, objs []dto.ObjectRef) ([]dto.ObjectRef, *dto.AppError) {
	type key struct {
		kind dto.ObjectKind
		name string
	}
	seen := make(map[key]struct{}, len(objs))
	out := make([]dto.ObjectRef, 0, len(objs))
	for _, o := range objs {
		if o.Name == "" {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "对象名不能为空", "")
		}
		if strings.ContainsRune(o.Name, '\x00') {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "对象名包含非法空字符", "")
		}
		if err := validateObjectKindForDialect(dialect, o.Kind); err != nil {
			return nil, err
		}
		k := key{kind: o.Kind, name: o.Name}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, o)
	}
	return out, nil
}

func validateObjectKindForDialect(dialect dto.EngineType, kind dto.ObjectKind) *dto.AppError {
	switch kind {
	case dto.ObjectTable, dto.ObjectView:
		return nil
	case dto.ObjectMatView:
		if dialect == dto.EnginePostgres || dialect == dto.EngineOracle {
			return nil
		}
		return dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("当前引擎 (%s) 不支持物化视图", dialect), string(kind))
	case dto.ObjectSequence:
		if dialect == dto.EnginePostgres || dialect == dto.EngineMariaDB || dialect == dto.EngineOracle {
			return nil
		}
		return dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("当前引擎 (%s) 不支持序列对象", dialect), string(kind))
	default:
		return dto.NewAppError(dto.ErrInvalidArgument, "不支持的对象类型", string(kind))
	}
}

func computeConfirmTarget(dialect dto.EngineType, db, connName string, names []string) string {
	if len(names) == 1 {
		return names[0]
	}
	if dialect == dto.EngineSQLite && strings.TrimSpace(connName) != "" {
		return strings.TrimSpace(connName)
	}
	if db != "" {
		return db
	}
	return strings.TrimSpace(connName)
}

func quoteBacktickIdent(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func quoteDoubleIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// pgSingleObjectDropStep builds the PostgreSQL DROP step for exactly one schema-qualified object.
func pgSingleObjectDropStep(index int, schema string, kind dto.ObjectKind, name, suffix string) cleanupExecStep {
	sqlStr := fmt.Sprintf("DROP %s %s.%s%s", pgDropKeyword(kind), quoteDoubleIdent(schema), quoteDoubleIdent(name), suffix)
	return cleanupExecStep{
		preview: dto.CleanupPreviewStep{
			Index:   index,
			Targets: []string{name},
			Title:   fmt.Sprintf("删除%s %s", objectKindLabel(kind), name),
			SQL:     sqlStr,
		},
		dropKind: kind,
		stmt:     driver.BoundStatement{SQL: sqlStr},
	}
}

func pgDropKeyword(kind dto.ObjectKind) string {
	switch kind {
	case dto.ObjectView:
		return "VIEW"
	case dto.ObjectMatView:
		return "MATERIALIZED VIEW"
	case dto.ObjectSequence:
		return "SEQUENCE"
	default:
		return "TABLE"
	}
}

func mysqlDropKeyword(kind dto.ObjectKind) string {
	switch kind {
	case dto.ObjectView:
		return "VIEW"
	case dto.ObjectSequence:
		return "SEQUENCE"
	default:
		return "TABLE"
	}
}

func objectKindLabel(kind dto.ObjectKind) string {
	switch kind {
	case dto.ObjectView:
		return "视图"
	case dto.ObjectMatView:
		return "物化视图"
	case dto.ObjectSequence:
		return "序列"
	default:
		return "表"
	}
}

// isCleanupOutcomeUnknown conservatively classifies a failed cleanup step as outcome_unknown whenever
// bytes reached the wire (including partial response bytes received before disconnect) and no
// definitive server rejection was returned.
func isCleanupOutcomeUnknown(dialect dto.EngineType, rawErr error, appErr *dto.AppError, writeSent bool) bool {
	if appErr != nil && appErr.Code == dto.ErrCommitOutcomeUnknown {
		return true
	}
	if dialect == dto.EngineSQLite {
		if appErr != nil && (appErr.Code == dto.ErrSessionLost || appErr.Code == dto.ErrStatementCanceled) {
			return true
		}
		return errors.Is(rawErr, context.Canceled) || errors.Is(rawErr, context.DeadlineExceeded)
	}
	if !writeSent {
		return false
	}
	if appErr == nil {
		return true
	}
	switch appErr.Code {
	case dto.ErrSessionLost, dto.ErrConnectionFailed, dto.ErrTunnelFailed, dto.ErrCommitOutcomeUnknown:
		return true
	}
	if dialect == dto.EngineOracle && appErr.Code == dto.ErrStatementCanceled {
		return true
	}
	if errors.Is(rawErr, io.EOF) || errors.Is(rawErr, io.ErrUnexpectedEOF) ||
		errors.Is(rawErr, context.DeadlineExceeded) || errors.Is(rawErr, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(rawErr, &netErr) {
		return true
	}
	// Ambiguous SQLSTATEs: 40003 (statement_completion_unknown), 08* (connection exception),
	// PG 57P01/57P02/57P03 (admin/crash shutdown), MySQL 1053/2006/2013 (shutdown / lost connection).
	if appErr.SQLState == "40003" || strings.HasPrefix(appErr.SQLState, "08") ||
		appErr.SQLState == "57P01" || appErr.SQLState == "57P02" || appErr.SQLState == "57P03" {
		return true
	}
	var myErr *mysqldrv.MySQLError
	if errors.As(rawErr, &myErr) && (myErr.Number == 1053 || myErr.Number == 2006 || myErr.Number == 2013) {
		return true
	}
	// Unclassified non-SQL internal/protocol error after wire write is treated conservatively as unknown.
	if appErr.Code == dto.ErrInternal && !hasDefinitiveServerRejection(dialect, appErr) {
		return true
	}
	return false
}

func hasDefinitiveServerRejection(dialect dto.EngineType, appErr *dto.AppError) bool {
	if appErr == nil {
		return false
	}
	if appErr.SQLState != "" {
		return true
	}
	if dialect == dto.EngineOracle {
		return isDefinitiveOracleCleanupRejection(appErr.Detail)
	}
	return false
}

// isDefinitiveOracleCleanupRejection strictly whitelists Oracle ORA codes that prove
// a TRUNCATE/DROP DDL statement was rejected by the server and did NOT execute.
// Unexpected internal or crash errors (e.g. ORA-00600, ORA-07445) and interrupts
// (ORA-01013) are intentionally excluded so they classify conservatively as outcome_unknown.
func isDefinitiveOracleCleanupRejection(detail string) bool {
	switch detail {
	case "ORA-00054", // resource busy (NOWAIT)
		"ORA-00942", // table or view does not exist
		"ORA-01031", // insufficient privileges
		"ORA-01435", // user/schema does not exist
		"ORA-01456", // read-only transaction rejected write
		"ORA-02266", // unique/primary keys in table referenced by enabled foreign keys
		"ORA-02289", // sequence does not exist
		"ORA-02449", // unique/primary keys in table referenced by foreign keys
		"ORA-04043", // object does not exist
		"ORA-12003", // materialized view does not exist
		"ORA-12081", // update operation not allowed on read-only table
		"ORA-14452": // attempt to drop/alter temporary table in use
		return true
	default:
		return false
	}
}

func cleanupTargetRefs(plan *cleanupPlan) []dto.ObjectRef {
	refs := make([]dto.ObjectRef, 0, len(plan.steps))
	for _, st := range plan.steps {
		kind := st.dropKind
		if plan.action == dto.CleanupActionTruncate || kind == "" {
			kind = dto.ObjectTable
		}
		for _, name := range st.preview.Targets {
			refs = append(refs, dto.ObjectRef{Kind: kind, Name: name})
		}
	}
	return refs
}

const maxOracleCleanupIdentBytes = 128

func validateOracleCleanupIdent(ident, label string) *dto.AppError {
	if ident == "" {
		return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle %s不能为空", label), "")
	}
	if strings.ContainsRune(ident, '\x00') {
		return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle %s包含非法空字符", label), "")
	}
	if strings.ContainsRune(ident, '"') {
		return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle %s不允许包含双引号字符 (\")", label), "")
	}
	if len(ident) > maxOracleCleanupIdentBytes {
		return dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle %s长度超过 %d 字节限制", label, maxOracleCleanupIdentBytes), "")
	}
	return nil
}

func (s *SchemaService) enrichOracleCleanupRisks(
	ctx context.Context,
	connID string,
	db string,
	owner string,
	expectedLifecycle uint64,
	action dto.CleanupAction,
	targets []dto.ObjectRef,
	plan *cleanupPlan,
) {
	if s.sessMgr == nil || len(targets) == 0 || owner == "" {
		return
	}
	var mayAffect bool
	var extraWarnings []string
	used, err := s.sessMgr.TryWithIdleMetaConn(ctx, connID, db, expectedLifecycle, func(conn driver.Conn) error {
		insp, ok := conn.(oracleCleanupRiskInspector)
		if !ok {
			return nil
		}
		var ierr error
		mayAffect, extraWarnings, ierr = insp.InspectOracleCleanupRisks(ctx, db, owner, action, targets)
		return ierr
	})
	if !used || err != nil {
		plan.warnings = append(plan.warnings, "当前未复用在线 Oracle 目录会话，暂未自动探测入向外键与依赖失效对象；执行时仍由数据库服务端校验外键与权限")
		return
	}
	if mayAffect {
		plan.mayAffectOtherTables = true
	}
	plan.warnings = append(plan.warnings, extraWarnings...)
}

func formatCleanupStepError(conn driver.Conn, rawErr error, rollbackErr error) (*dto.AppError, string) {
	classified := conn.ClassifyError(rawErr, false)
	msg := formatCleanupRawError(rawErr, classified)
	if rollbackErr != nil {
		rbClassified := conn.ClassifyError(rollbackErr, false)
		rbMsg := formatCleanupRawError(rollbackErr, rbClassified)
		if rbMsg != "" {
			if msg != "" {
				msg = fmt.Sprintf("%s; ROLLBACK 失败: %s", msg, rbMsg)
			} else {
				msg = fmt.Sprintf("ROLLBACK 失败: %s", rbMsg)
			}
		}
	}
	return classified, msg
}

func formatCleanupRawError(rawErr error, appErr *dto.AppError) string {
	if appErr != nil {
		if appErr.Detail != "" && !strings.Contains(appErr.Message, appErr.Detail) {
			return fmt.Sprintf("%s (%s)", appErr.Message, appErr.Detail)
		}
		if appErr.Message != "" {
			return appErr.Message
		}
	}
	if rawErr != nil {
		return rawErr.Error()
	}
	return ""
}

func computeCleanupOverallStatus(report dto.MigrationReport, totalSteps int) string {
	if report.UnknownCount > 0 {
		return "outcome_unknown"
	}
	if report.FailedCount == 0 && report.SucceededCount == totalSteps {
		return "succeeded"
	}
	if report.SucceededCount > 0 {
		return "partial_applied"
	}
	hasRolledBack := false
	for _, st := range report.StepResults {
		if st.Outcome == dto.StepRolledBack {
			hasRolledBack = true
			break
		}
	}
	if report.FailedCount == 0 && hasRolledBack {
		return "rolled_back"
	}
	return "failed"
}
