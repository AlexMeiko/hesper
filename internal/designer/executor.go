package designer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const recoveryFactVerifyTableDDL = "verify_table_ddl"

// ExecuteInput bundles everything MigrationExecutor needs to verify safety gates,
// re-inspect live schema inside the OperationLease, rebuild the single-source plan,
// and execute DDL with authoritative five-state reporting.
type ExecuteInput struct {
	PlanInput
	OriginalFingerprint string
	ConfirmText         string
	IsProduction        bool
}

// MigrationExecutor executes single-source Table Designer plans with strict five-state
// reporting (applied | rolled_back | failed | not_run | outcome_unknown), wire-sent
// tracking before any rollback/probe, SQLite 12-step safe rebuild transaction management,
// live fingerprint verification, read-only enforcement, and Oracle controlled DDL routing.
type MigrationExecutor struct{}

func NewMigrationExecutor() *MigrationExecutor {
	return &MigrationExecutor{}
}

// Execute verifies read-only, live fingerprint (in alter mode), builds the single-source
// plan via BuildPlan, enforces red-production ConfirmText, and executes every step on conn.
func (e *MigrationExecutor) Execute(ctx context.Context, conn driver.Conn, in ExecuteInput) (*dto.MigrationReport, error) {
	if in.ReadOnly || in.TargetSnapshot.ReadOnly {
		return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截表结构变更", "")
	}
	if conn == nil {
		return nil, dto.NewAppError(dto.ErrInternal, "缺少有效的数据库连接，无法执行表结构变更", "")
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode != dto.TableDesignModeCreate && mode != dto.TableDesignModeAlter {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("无效的表设计模式: %q", in.Mode), "")
	}

	// Determine authoritative live dialect from the lease connection.
	dialect := conn.Dialect()
	if fact, err := conn.ServerFact(ctx); err == nil && fact.DetectedType != "" {
		dialect = fact.DetectedType
	}
	if dialect == "" || dialect == dto.EngineFake {
		if in.Dialect != "" {
			dialect = in.Dialect
		} else if in.TargetSnapshot.Engine != "" {
			dialect = in.TargetSnapshot.Engine
		}
	}
	in.Dialect = dialect

	// In alter mode, ALWAYS re-inspect live schema on the OperationLease and verify
	// OriginalFingerprint BEFORE building any DDL. For transactional DDL engines (PostgreSQL
	// and SQLite), the fingerprint is ALSO re-verified under the transaction lock (PG LOCK TABLE
	// IN ACCESS EXCLUSIVE MODE NOWAIT; SQLite BEGIN IMMEDIATE) before step 0 so concurrent DDL
	// cannot race between pre-tx inspection and execution; MySQL/MariaDB/Oracle DDL statements
	// implicitly commit so pre-step inspection guards the boundary before step 0.
	var inTxGuard *inTxFingerprintGuard
	if mode == dto.TableDesignModeAlter {
		origTable := in.OriginalTable
		if strings.TrimSpace(origTable) == "" {
			origTable = in.Draft.Table
		}
		if strings.TrimSpace(origTable) == "" {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "修改表结构必须提供原表名", "")
		}
		inspector, ok := conn.(driver.TableDesignInspector)
		if !ok {
			return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持表结构元数据探测", string(dialect))
		}
		liveSpec, err := inspector.InspectTableDesign(ctx, in.Database, in.Schema, origTable)
		if err != nil {
			classified := conn.ClassifyError(err, false)
			if classified != nil && classified.Code != "" {
				return nil, classified
			}
			return nil, dto.NewAppError(dto.ErrInternal, "执行前重新核对表结构失败", err.Error()).WithCause(err)
		}
		if liveSpec == nil {
			return nil, dto.NewAppError(dto.ErrSchemaChanged, "目标表已不存在，无法执行表结构变更，请刷新表列表", origTable)
		}
		if liveSpec.ReadOnly {
			return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "目标表或连接处于只读状态，已拦截表结构变更", origTable)
		}
		expectedFP := strings.TrimSpace(in.OriginalFingerprint)
		if expectedFP == "" || liveSpec.Fingerprint != expectedFP {
			return nil, dto.NewAppError(
				dto.ErrSchemaChanged,
				"目标表结构在预览后已发生变更 (指纹不匹配)，为确保数据安全已中止执行，请重新加载表结构并预览",
				fmt.Sprintf("expected=%s live=%s", expectedFP, liveSpec.Fingerprint),
			)
		}
		in.Original = liveSpec
		in.OriginalTable = origTable
		inTxGuard = &inTxFingerprintGuard{
			inspector:           inspector,
			database:            in.Database,
			schema:              in.Schema,
			table:               origTable,
			expectedFingerprint: expectedFP,
		}
	}

	// Single-source SQL: Apply calls the EXACT same BuildPlan(...) function as Preview!
	built, err := BuildPlan(in.PlanInput)
	if err != nil {
		return nil, err
	}
	if len(built.Plan.UnsupportedReasons) > 0 {
		return nil, dto.NewAppError(dto.ErrUnsupported, strings.Join(built.Plan.UnsupportedReasons, "; "), "")
	}
	if !built.Plan.CanApply || len(built.ExecSteps) == 0 {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "当前设计草稿没有可执行的表结构变更", "")
	}

	// Re-verify red-production ConfirmText against the exact authoritative plan before step 0.
	if in.IsProduction {
		expectedConfirm := built.Plan.ConfirmTarget
		if expectedConfirm == "" || in.ConfirmText != expectedConfirm {
			return nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("生产环境连接必须准确输入确认文本 (%s) 才能执行表结构变更", expectedConfirm),
				"",
			)
		}
	}

	return e.executeBuiltPlanWithGuard(ctx, conn, built, inTxGuard)
}

type inTxFingerprintGuard struct {
	inspector           driver.TableDesignInspector
	database            string
	schema              string
	table               string
	expectedFingerprint string
}

// ExecuteBuiltPlan dispatches an already-built plan onto conn with full five-state tracking.
func (e *MigrationExecutor) ExecuteBuiltPlan(ctx context.Context, conn driver.Conn, built *BuiltPlan) (*dto.MigrationReport, error) {
	return e.executeBuiltPlanWithGuard(ctx, conn, built, nil)
}

func (e *MigrationExecutor) executeBuiltPlanWithGuard(ctx context.Context, conn driver.Conn, built *BuiltPlan, guard *inTxFingerprintGuard) (*dto.MigrationReport, error) {
	if built == nil || len(built.ExecSteps) == 0 {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "变更计划为空", "")
	}
	dialect := built.Plan.Engine

	if dialect == dto.EngineOracle {
		oraExec, ok := conn.(driver.OracleDesignerExecutor)
		if !ok {
			return nil, dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 驱动不支持受控表设计器 DDL 执行", string(dialect))
		}
		return executeNonAtomicPlan(ctx, conn, nil, nil, oraExec, dialect, built), nil
	}

	qExec, ok := conn.(driver.QueryExecutor)
	if !ok {
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持 SQL 执行", string(dialect))
	}
	ctxExec, _ := conn.(driver.ContextExecutor)

	if dialect == dto.EngineSQLite {
		return executeSQLitePlan(ctx, conn, qExec, ctxExec, built, guard)
	}
	if built.Plan.PlanAtomicity == dto.AtomicityTransactional {
		return executeTransactionalPlan(ctx, conn, qExec, ctxExec, dialect, built, guard)
	}
	return executeNonAtomicPlan(ctx, conn, qExec, ctxExec, nil, dialect, built), nil
}

func runExecBoundStmt(ctx context.Context, qExec driver.QueryExecutor, ctxExec driver.ContextExecutor, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if ctxExec != nil {
		return ctxExec.ExecWithContext(ctx, stmt)
	}
	return qExec.Exec(ctx, stmt)
}

func runExecStmt(ctx context.Context, qExec driver.QueryExecutor, ctxExec driver.ContextExecutor, sql string) (driver.ExecFact, error) {
	return runExecBoundStmt(ctx, qExec, ctxExec, driver.BoundStatement{SQL: sql})
}

// --- Engine Path 1: SQLite (BEGIN IMMEDIATE + optional PRAGMA foreign_keys=OFF outside tx + PRAGMA foreign_key_check) ---

func executeSQLitePlan(
	ctx context.Context,
	conn driver.Conn,
	qExec driver.QueryExecutor,
	ctxExec driver.ContextExecutor,
	built *BuiltPlan,
	guard *inTxFingerprintGuard,
) (report *dto.MigrationReport, retErr error) {
	n := len(built.ExecSteps)
	report = newEmptyMigrationReport(built)

	// Step 0 (SQLite 12-step rebuild only): PRAGMA foreign_keys MUST be toggled OUTSIDE the transaction,
	// recorded beforehand, and ALWAYS restored & verified in defer after COMMIT/ROLLBACK completes.
	origFKEnabled := false
	fkDisabled := false
	if built.SQLiteRebuild {
		fkOn, err := querySQLiteForeignKeysPragma(ctx, qExec)
		if err != nil {
			failAllPreBegin(conn, report, err)
			return report, nil
		}
		origFKEnabled = fkOn
		if origFKEnabled {
			if _, err := runExecStmt(ctx, qExec, ctxExec, `PRAGMA foreign_keys = OFF`); err != nil {
				failAllPreBegin(conn, report, err)
				return report, nil
			}
			fkDisabled = true
		}
	}
	defer func() {
		if !fkDisabled || !origFKEnabled {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		restoreErr := error(nil)
		if _, err := runExecStmt(restoreCtx, qExec, ctxExec, `PRAGMA foreign_keys = ON`); err != nil {
			restoreErr = err
		} else {
			restoredOn, verifyErr := querySQLiteForeignKeysPragma(restoreCtx, qExec)
			if verifyErr != nil {
				restoreErr = verifyErr
			} else if !restoredOn {
				restoreErr = errors.New("PRAGMA foreign_keys remained OFF after restore attempt")
			}
		}
		if restoreErr != nil {
			// Discard the dirty physical connection so foreign_keys=OFF can never leak to reuse,
			// while preserving the confirmed DDL outcome on report (or attaching to retErr when report==nil)!
			_ = conn.Close()
			diag := fmt.Sprintf("SQLite 重建结束后恢复 PRAGMA foreign_keys = ON 失败，已主动关闭该物理连接 (%v)", restoreErr)
			if report != nil {
				appendReportSaveWarning(report, diag)
			} else if retErr != nil {
				var ae *dto.AppError
				if errors.As(retErr, &ae) && ae != nil {
					if ae.Detail != "" {
						ae.Detail += "; " + diag
					} else {
						ae.Detail = diag
					}
					if ae.SaveWarning != "" {
						ae.SaveWarning += "; " + diag
					} else {
						ae.SaveWarning = diag
					}
				} else {
					retErr = fmt.Errorf("%w; %s", retErr, diag)
				}
			}
		}
	}()

	if err := ctx.Err(); err != nil {
		markAllNotRun(report)
		report.OverallStatus = "failed"
		return report, nil
	}

	if _, err := runExecStmt(ctx, qExec, ctxExec, "BEGIN IMMEDIATE"); err != nil {
		failAllPreBegin(conn, report, err)
		return report, nil
	}

	rollbackSQLiteTx := func() error {
		rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, rbErr := runExecStmt(rbCtx, qExec, ctxExec, "ROLLBACK")
		if rbErr != nil && isSQLiteNoActiveTxErr(rbErr) {
			return nil
		}
		return rbErr
	}

	// Re-verify OriginalFingerprint AFTER BEGIN IMMEDIATE (under SQLite write lock!) before step 0
	// so any concurrent writer modifying the table between pre-tx inspect and BEGIN IMMEDIATE fails closed!
	if guard != nil && guard.inspector != nil {
		liveSpec, ierr := guard.inspector.InspectTableDesign(ctx, guard.database, guard.schema, guard.table)
		if ierr != nil {
			rbErr := rollbackSQLiteTx()
			if rbErr != nil {
				_ = conn.Close()
			}
			classified := conn.ClassifyError(ierr, true)
			var appErr *dto.AppError
			if classified != nil && classified.Code != "" {
				appErr = classified
			} else {
				appErr = dto.NewAppError(dto.ErrInternal, "事务加锁后核对 SQLite 表结构失败", ierr.Error()).WithCause(ierr)
			}
			if rbErr != nil {
				appErr.Message += fmt.Sprintf("；回滚清理失败，已关闭连接 (%v)", rbErr)
				if appErr.Detail != "" {
					appErr.Detail += fmt.Sprintf("; rollback_err=%v", rbErr)
				} else {
					appErr.Detail = fmt.Sprintf("rollback_err=%v", rbErr)
				}
			}
			return nil, appErr
		}
		if liveSpec == nil || liveSpec.Fingerprint != guard.expectedFingerprint {
			rbErr := rollbackSQLiteTx()
			if rbErr != nil {
				_ = conn.Close()
			}
			liveFP := ""
			if liveSpec != nil {
				liveFP = liveSpec.Fingerprint
			}
			msg := "获取 SQLite 写锁后检测到目标表结构已发生变更 (指纹不匹配)，已确认回滚事务，请重新加载表结构并预览"
			detail := fmt.Sprintf("expected=%s live=%s", guard.expectedFingerprint, liveFP)
			if rbErr != nil {
				msg = "获取 SQLite 写锁后检测到目标表结构已发生变更 (指纹不匹配)，但回滚清理失败，已关闭连接，请重新加载表结构并预览"
				detail += fmt.Sprintf("; rollback_err=%v", rbErr)
			}
			return nil, dto.NewAppError(dto.ErrSchemaChanged, msg, detail)
		}
	}

	// Capture pre-rebuild view column sets for any view having an INSTEAD OF UPDATE OF trigger
	// BEFORE Step 0 drops views/tables, so post-recreate validation can detect lost or newly bound columns!
	preRebuildViewCols := make(map[string]map[string]bool)
	if built.SQLiteRebuild {
		for _, step := range built.ExecSteps {
			if step.Kind != StepKindSQLiteTriggerCheck || step.CheckTriggerEvent != "UPDATE" || len(step.CheckTriggerCols) == 0 {
				continue
			}
			vk := asciiFoldSQLite(step.CheckView)
			if _, seen := preRebuildViewCols[vk]; seen {
				continue
			}
			_, colSet, vErr := querySQLiteViewColumns(ctx, qExec, step.CheckView)
			if vErr != nil {
				rbErr := rollbackSQLiteTx()
				finalizeSQLitePreStepMetaFailure(conn, report, fmt.Sprintf("读取依赖视图 %s 重建前列信息", step.CheckView), vErr, rbErr)
				return report, nil
			}
			preRebuildViewCols[vk] = colSet
		}
	}

	// Capture original AUTOINCREMENT high-water mark inside the rebuild transaction BEFORE dropping origTable.
	var origAutoIncSeq int64
	var hasOrigAutoIncSeq bool
	if built.SQLiteRebuild && built.SQLitePreserveAutoInc && built.SQLiteOrigTable != "" {
		seq, ok, seqErr := querySQLiteSequenceValue(ctx, qExec, built.SQLiteOrigTable)
		if seqErr != nil {
			rbErr := rollbackSQLiteTx()
			finalizeSQLitePreStepSequenceFailure(conn, report, seqErr, rbErr)
			return report, nil
		}
		origAutoIncSeq = seq
		hasOrigAutoIncSeq = ok
	}

	for i, step := range built.ExecSteps {
		if cerr := ctx.Err(); cerr != nil {
			rbErr := rollbackSQLiteTx()
			finalizeSQLiteTxFailure(conn, report, i, cerr, rbErr, true)
			return report, nil
		}

		var stepErr error
		switch step.Kind {
		case StepKindSQLiteFKCheck:
			stepErr = runSQLiteForeignKeyCheck(ctx, qExec, step.SQL)
		case StepKindSQLiteViewCheck:
			stepErr = runSQLiteViewCheck(ctx, qExec, step.CheckView, step.SQL)
		case StepKindSQLiteTriggerCheck:
			var executedSQL string
			executedSQL, stepErr = runSQLiteTriggerCheck(ctx, qExec, step, preRebuildViewCols)
			if executedSQL != "" {
				report.StepResults[i].SQL = executedSQL
			}
		default:
			conn.ResetWireTracker()
			_, stepErr = runExecStmt(ctx, qExec, ctxExec, step.SQL)
		}

		if stepErr != nil {
			rbErr := rollbackSQLiteTx()
			finalizeSQLiteTxFailure(conn, report, i, stepErr, rbErr, false)
			return report, nil
		}

		report.StepResults[i].Outcome = dto.StepApplied
	}

	// Restore AUTOINCREMENT high-water mark inside the rebuild transaction BEFORE COMMIT so
	// sqlite_sequence.seq = max(origSeq, newSeq) even when highest rows were deleted or table is empty!
	if built.SQLiteRebuild && built.SQLitePreserveAutoInc && hasOrigAutoIncSeq && origAutoIncSeq > 0 && built.SQLiteNewTable != "" {
		if seqErr := ensureSQLiteSequenceHighWater(ctx, qExec, ctxExec, built.SQLiteNewTable, origAutoIncSeq); seqErr != nil {
			rbErr := rollbackSQLiteTx()
			finalizeSQLitePostStepSequenceFailure(conn, report, seqErr, rbErr)
			return report, nil
		}
	}

	// Check cancellation before COMMIT.
	if cerr := ctx.Err(); cerr != nil {
		rbErr := rollbackSQLiteTx()
		finalizeSQLiteCommitFailure(conn, report, cerr, rbErr, false)
		return report, nil
	}

	// COMMIT the entire SQLite transaction.
	conn.ResetWireTracker()
	if _, commitErr := runExecStmt(ctx, qExec, ctxExec, "COMMIT"); commitErr != nil {
		rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, rbErr := runExecStmt(rbCtx, qExec, ctxExec, "ROLLBACK")
		// On SQLite COMMIT failure: ONLY an explicit nil ROLLBACK proves COMMIT did NOT commit.
		// Even "no transaction is active" after COMMIT cannot prove COMMIT did not succeed!
		finalizeSQLiteCommitFailure(conn, report, commitErr, rbErr, true)
		return report, nil
	}

	report.SucceededCount = n
	report.OverallStatus = "succeeded"
	return report, nil
}

func querySQLiteForeignKeysPragma(ctx context.Context, qExec driver.QueryExecutor) (bool, error) {
	stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: `PRAGMA foreign_keys`})
	if err != nil {
		return false, err
	}
	defer func() { _ = stream.Close() }()
	row, ok, err := stream.Next(nil)
	if err != nil {
		return false, err
	}
	if !ok || len(row) == 0 {
		return false, nil
	}
	val := strings.TrimSpace(row[0].Text)
	return val == "1" || strings.EqualFold(val, "on") || strings.EqualFold(val, "true"), nil
}

func runSQLiteForeignKeyCheck(ctx context.Context, qExec driver.QueryExecutor, sql string) error {
	stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: sql})
	if err != nil {
		return err
	}
	var violations []string
	for {
		row, ok, nextErr := stream.Next(nil)
		if nextErr != nil {
			_ = stream.Close()
			return nextErr
		}
		if !ok {
			break
		}
		if len(violations) < 5 {
			tbl, rowid, parent, fkid := cellTextAt(row, 0), cellTextAt(row, 1), cellTextAt(row, 2), cellTextAt(row, 3)
			violations = append(violations, fmt.Sprintf("表 %s (rowid=%s) 引用父表 %s 失败 (fkid=%s)", tbl, rowid, parent, fkid))
		}
	}
	// Explicitly close stream BEFORE caller can issue ROLLBACK or PRAGMA foreign_keys = ON!
	_ = stream.Close()

	if len(violations) > 0 {
		return dto.NewAppError(
			dto.ErrTxAborted,
			"PRAGMA foreign_key_check 检测到外键完整性违例，已阻止提交",
			strings.Join(violations, "; "),
		)
	}
	return nil
}

func runSQLiteViewCheck(ctx context.Context, qExec driver.QueryExecutor, viewName, sql string) error {
	stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: sql})
	if err != nil {
		return dto.NewAppError(
			dto.ErrTxAborted,
			fmt.Sprintf("依赖视图 %s 在重建后无法解析 (可能引用了已删除或重命名的列)，已阻止提交", viewName),
			err.Error(),
		).WithCause(err)
	}
	for {
		_, ok, nextErr := stream.Next(nil)
		if nextErr != nil {
			_ = stream.Close()
			return dto.NewAppError(
				dto.ErrTxAborted,
				fmt.Sprintf("依赖视图 %s 在重建后解析失败，已阻止提交", viewName),
				nextErr.Error(),
			).WithCause(nextErr)
		}
		if !ok {
			break
		}
	}
	_ = stream.Close()
	return nil
}

func querySQLiteViewColumns(ctx context.Context, qExec driver.QueryExecutor, viewName string) ([]string, map[string]bool, error) {
	stream, err := qExec.Query(ctx, driver.BoundStatement{
		SQL: fmt.Sprintf(`PRAGMA "main".table_info(%s)`, quoteIdent(dto.EngineSQLite, viewName)),
	})
	if err != nil {
		return nil, nil, err
	}
	var cols []string
	colSet := make(map[string]bool)
	for {
		row, ok, nextErr := stream.Next(nil)
		if nextErr != nil {
			_ = stream.Close()
			return nil, nil, nextErr
		}
		if !ok {
			break
		}
		if len(row) >= 2 {
			name := cellTextAt(row, 1)
			if name != "" {
				cols = append(cols, name)
				colSet[asciiFoldSQLite(name)] = true
			}
		}
	}
	_ = stream.Close()
	return cols, colSet, nil
}

func runSQLiteTriggerCheck(
	ctx context.Context,
	qExec driver.QueryExecutor,
	step PlannedStep,
	preRebuildViewCols map[string]map[string]bool,
) (string, error) {
	qView := `"main".` + quoteIdent(dto.EngineSQLite, step.CheckView)
	explainSQL := ""
	switch step.CheckTriggerEvent {
	case "DELETE":
		explainSQL = fmt.Sprintf("EXPLAIN DELETE FROM %s WHERE 0", qView)
	case "UPDATE":
		newCols, newSet, ferr := querySQLiteViewColumns(ctx, qExec, step.CheckView)
		if ferr != nil {
			return "", dto.NewAppError(
				dto.ErrTxAborted,
				fmt.Sprintf("校验视图触发器 %s (视图 %s) 前读取视图列信息失败，已阻止提交", step.CheckTrigger, step.CheckView),
				ferr.Error(),
			).WithCause(ferr)
		}
		if len(step.CheckTriggerCols) > 0 {
			if len(newCols) == 0 {
				// Unit-test mock without PRAGMA table_info rows: fall back to probing declared UPDATE OF columns.
				sets := make([]string, len(step.CheckTriggerCols))
				for i, c := range step.CheckTriggerCols {
					sets[i] = quoteIdent(dto.EngineSQLite, c) + " = NULL"
				}
				explainSQL = fmt.Sprintf("EXPLAIN UPDATE %s SET %s WHERE 0", qView, strings.Join(sets, ", "))
			} else {
				origSet := preRebuildViewCols[asciiFoldSQLite(step.CheckView)]
				hasOrig := len(origSet) > 0
				var resolvedCols []string
				seenResolved := make(map[string]bool)
				for _, col := range step.CheckTriggerCols {
					ck := asciiFoldSQLite(col)
					wasResolved := hasOrig && origSet[ck]
					nowResolved := newSet[ck]
					if hasOrig && wasResolved && !nowResolved {
						return "", dto.NewAppError(
							dto.ErrTxAborted,
							fmt.Sprintf("视图 INSTEAD OF 触发器 %s (视图 %s) 的 UPDATE OF 列 %s 在重建后视图中已丢失，已阻止提交", step.CheckTrigger, step.CheckView, col),
							fmt.Sprintf("view=%s trigger=%s column=%s", step.CheckView, step.CheckTrigger, col),
						)
					}
					if hasOrig && !wasResolved && nowResolved {
						return "", dto.NewAppError(
							dto.ErrTxAborted,
							fmt.Sprintf("视图 INSTEAD OF 触发器 %s (视图 %s) 的 UPDATE OF 列 %s 原本在视图中未绑定，重建后新绑定到该列并可能激活旧触发器，已阻止提交", step.CheckTrigger, step.CheckView, col),
							fmt.Sprintf("view=%s trigger=%s column=%s", step.CheckView, step.CheckTrigger, col),
						)
					}
					if nowResolved && !seenResolved[ck] {
						seenResolved[ck] = true
						resolvedCols = append(resolvedCols, col)
					}
				}
				if len(resolvedCols) == 0 {
					// Every UPDATE OF column remained unresolved both before and after rebuild: skip UPDATE probe cleanly.
					return fmt.Sprintf("-- 视图 %s 的 INSTEAD OF UPDATE OF 触发器 %s 声明列重建前后均未解析，已跳过 UPDATE 编译探测", step.CheckView, step.CheckTrigger), nil
				}
				sets := make([]string, len(resolvedCols))
				for i, c := range resolvedCols {
					sets[i] = quoteIdent(dto.EngineSQLite, c) + " = NULL"
				}
				explainSQL = fmt.Sprintf("EXPLAIN UPDATE %s SET %s WHERE 0", qView, strings.Join(sets, ", "))
			}
		} else {
			if len(newCols) == 0 {
				return step.SQL, nil
			}
			explainSQL = fmt.Sprintf("EXPLAIN UPDATE %s SET %s = NULL WHERE 0", qView, quoteIdent(dto.EngineSQLite, newCols[0]))
		}
	default: // INSERT
		newCols, _, ferr := querySQLiteViewColumns(ctx, qExec, step.CheckView)
		if ferr != nil {
			return "", dto.NewAppError(
				dto.ErrTxAborted,
				fmt.Sprintf("校验视图触发器 %s (视图 %s) 前读取视图列信息失败，已阻止提交", step.CheckTrigger, step.CheckView),
				ferr.Error(),
			).WithCause(ferr)
		}
		if len(newCols) > 0 {
			explainSQL = fmt.Sprintf("EXPLAIN INSERT INTO %s (%s) VALUES (NULL)", qView, quoteIdent(dto.EngineSQLite, newCols[0]))
		} else {
			explainSQL = fmt.Sprintf("EXPLAIN INSERT INTO %s DEFAULT VALUES", qView)
		}
	}

	stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: explainSQL})
	if err != nil {
		return explainSQL, dto.NewAppError(
			dto.ErrTxAborted,
			fmt.Sprintf("视图 INSTEAD OF 触发器 %s (视图 %s) 在重建后编译失败 (可能引用了已删除或重命名的基表列)，已阻止提交", step.CheckTrigger, step.CheckView),
			err.Error(),
		).WithCause(err)
	}
	for {
		_, ok, nextErr := stream.Next(nil)
		if nextErr != nil {
			_ = stream.Close()
			return explainSQL, dto.NewAppError(
				dto.ErrTxAborted,
				fmt.Sprintf("视图 INSTEAD OF 触发器 %s (视图 %s) 在重建后编译校验失败，已阻止提交", step.CheckTrigger, step.CheckView),
				nextErr.Error(),
			).WithCause(nextErr)
		}
		if !ok {
			break
		}
	}
	_ = stream.Close()
	return explainSQL, nil
}

func querySQLiteSequenceValue(ctx context.Context, qExec driver.QueryExecutor, tableName string) (int64, bool, error) {
	existsStream, err := qExec.Query(ctx, driver.BoundStatement{
		SQL: `SELECT 1 FROM "main".sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence' LIMIT 1`,
	})
	if err != nil {
		return 0, false, err
	}
	_, hasTable, nextErr := existsStream.Next(nil)
	_ = existsStream.Close()
	if nextErr != nil {
		return 0, false, nextErr
	}
	if !hasTable {
		return 0, false, nil
	}

	seqStream, err := qExec.Query(ctx, driver.BoundStatement{
		SQL:  `SELECT seq FROM "main".sqlite_sequence WHERE name = ? COLLATE NOCASE LIMIT 1`,
		Args: []any{tableName},
	})
	if err != nil {
		return 0, false, err
	}
	row, ok, nextErr := seqStream.Next(nil)
	_ = seqStream.Close()
	if nextErr != nil {
		return 0, false, nextErr
	}
	if !ok || len(row) == 0 {
		return 0, false, nil
	}
	val, parseErr := strconv.ParseInt(strings.TrimSpace(row[0].Text), 10, 64)
	if parseErr != nil {
		return 0, false, nil
	}
	return val, true, nil
}

func ensureSQLiteSequenceHighWater(
	ctx context.Context,
	qExec driver.QueryExecutor,
	ctxExec driver.ContextExecutor,
	tableName string,
	origSeq int64,
) error {
	curSeq, hasRow, err := querySQLiteSequenceValue(ctx, qExec, tableName)
	if err != nil {
		return err
	}
	targetSeq := origSeq
	if hasRow && curSeq > targetSeq {
		targetSeq = curSeq
	}
	if hasRow {
		if curSeq >= targetSeq {
			return nil
		}
		_, err = runExecBoundStmt(ctx, qExec, ctxExec, driver.BoundStatement{
			SQL:  `UPDATE "main".sqlite_sequence SET seq = ? WHERE name = ? COLLATE NOCASE`,
			Args: []any{targetSeq, tableName},
		})
		return err
	}
	_, err = runExecBoundStmt(ctx, qExec, ctxExec, driver.BoundStatement{
		SQL:  `INSERT INTO "main".sqlite_sequence (name, seq) VALUES (?, ?)`,
		Args: []any{tableName, targetSeq},
	})
	return err
}

func appendReportSaveWarning(report *dto.MigrationReport, msg string) {
	if report == nil || msg == "" {
		return
	}
	if report.SaveWarning != "" {
		report.SaveWarning += "; " + msg
	} else {
		report.SaveWarning = msg
	}
}

func finalizeSQLitePreStepMetaFailure(conn driver.Conn, report *dto.MigrationReport, label string, metaErr, rbErr error) {
	markAllNotRun(report)
	_, rawMsg := formatStepError(conn, metaErr, rbErr)
	report.OverallStatus = "failed"
	report.RequireInspectDDL = false
	if rbErr != nil {
		// No migration DDL was dispatched before this metadata read failed, so schema is guaranteed
		// unchanged; discard the dirty physical connection and record rollback cleanup failure in SaveWarning.
		_ = conn.Close()
		appendReportSaveWarning(report, fmt.Sprintf("%s失败，未发送任何 DDL 步骤；回滚清理失败，已主动关闭连接 (%s)", label, rawMsg))
		return
	}
	appendReportSaveWarning(report, fmt.Sprintf("%s失败，已确认回滚事务且未调度任何 DDL 步骤 (%s)", label, rawMsg))
}

func finalizeSQLitePreStepSequenceFailure(conn driver.Conn, report *dto.MigrationReport, seqErr, rbErr error) {
	finalizeSQLitePreStepMetaFailure(conn, report, "读取 SQLite AUTOINCREMENT 序列高水位 (sqlite_sequence)", seqErr, rbErr)
}

func finalizeSQLitePostStepSequenceFailure(conn driver.Conn, report *dto.MigrationReport, seqErr, rbErr error) {
	n := len(report.StepResults)
	_, rawMsg := formatStepError(conn, seqErr, rbErr)
	if rbErr != nil {
		_ = conn.Close()
		report.RequireInspectDDL = true
		for j := 0; j < n; j++ {
			report.StepResults[j].Outcome = dto.StepOutcomeUnknown
			report.StepResults[j].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		report.OverallStatus = "outcome_unknown"
		appendReportSaveWarning(report, fmt.Sprintf("恢复 SQLite AUTOINCREMENT 序列高水位 (sqlite_sequence) 失败且回滚清理未确认 (%s)", rawMsg))
		return
	}
	for j := 0; j < n; j++ {
		report.StepResults[j].Outcome = dto.StepRolledBack
	}
	report.OverallStatus = "rolled_back"
	appendReportSaveWarning(report, fmt.Sprintf("恢复 SQLite AUTOINCREMENT 序列高水位 (sqlite_sequence) 失败，已确认回滚全部已执行步骤 (%s)", rawMsg))
}

func cellTextAt(row []dto.CellValue, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return row[idx].Text
}

func finalizeSQLiteTxFailure(conn driver.Conn, report *dto.MigrationReport, failIdx int, stepErr, rbErr error, canceledBeforeDispatch bool) {
	n := len(report.StepResults)
	classified, rawMsg := formatStepError(conn, stepErr, rbErr)
	errCode := dto.ErrInternal
	if classified != nil && classified.Code != "" {
		errCode = classified.Code
	}

	if rbErr != nil {
		// Rollback could NOT be confirmed -> conservative outcome_unknown + RequireInspectDDL!
		// Keep undispatched step failIdx marked StepNotRun when canceledBeforeDispatch is true.
		report.RequireInspectDDL = true
		for j := 0; j < failIdx; j++ {
			report.StepResults[j].Outcome = dto.StepOutcomeUnknown
			report.StepResults[j].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		if canceledBeforeDispatch {
			report.StepResults[failIdx].Outcome = dto.StepNotRun
			if failIdx > 0 {
				report.StepResults[failIdx-1].ErrorCode = dto.ErrCommitOutcomeUnknown
				report.StepResults[failIdx-1].RawDBError = rawMsg
			} else if report.SaveWarning == "" {
				report.SaveWarning = rawMsg
			}
		} else {
			report.StepResults[failIdx].Outcome = dto.StepOutcomeUnknown
			report.StepResults[failIdx].ErrorCode = dto.ErrCommitOutcomeUnknown
			report.StepResults[failIdx].RawDBError = rawMsg
			report.StepResults[failIdx].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		for j := failIdx + 1; j < n; j++ {
			report.StepResults[j].Outcome = dto.StepNotRun
		}
		report.OverallStatus = "outcome_unknown"
		return
	}

	// Rollback explicitly confirmed!
	for j := 0; j < failIdx; j++ {
		report.StepResults[j].Outcome = dto.StepRolledBack
	}
	if canceledBeforeDispatch {
		report.StepResults[failIdx].Outcome = dto.StepNotRun
	} else {
		report.StepResults[failIdx].Outcome = dto.StepFailed
		report.StepResults[failIdx].ErrorCode = errCode
		report.StepResults[failIdx].RawDBError = rawMsg
		report.FailedCount = 1
	}
	for j := failIdx + 1; j < n; j++ {
		report.StepResults[j].Outcome = dto.StepNotRun
	}

	if failIdx > 0 {
		report.OverallStatus = "rolled_back"
	} else {
		report.OverallStatus = "failed"
	}
}

func finalizeSQLiteCommitFailure(conn driver.Conn, report *dto.MigrationReport, commitErr, rbErr error, commitAttempted bool) {
	n := len(report.StepResults)
	classified, rawMsg := formatStepError(conn, commitErr, rbErr)

	// If COMMIT was attempted and ROLLBACK did not return explicit nil, COMMIT may have succeeded!
	if commitAttempted && rbErr != nil {
		report.RequireInspectDDL = true
		for j := 0; j < n; j++ {
			report.StepResults[j].Outcome = dto.StepOutcomeUnknown
			report.StepResults[j].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		if n > 0 {
			report.StepResults[n-1].ErrorCode = dto.ErrCommitOutcomeUnknown
			report.StepResults[n-1].RawDBError = rawMsg
		}
		report.OverallStatus = "outcome_unknown"
		return
	}

	if !commitAttempted && rbErr != nil && !isSQLiteNoActiveTxErr(rbErr) {
		report.RequireInspectDDL = true
		for j := 0; j < n; j++ {
			report.StepResults[j].Outcome = dto.StepOutcomeUnknown
			report.StepResults[j].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		if n > 0 {
			report.StepResults[n-1].ErrorCode = dto.ErrCommitOutcomeUnknown
			report.StepResults[n-1].RawDBError = rawMsg
		}
		report.OverallStatus = "outcome_unknown"
		return
	}

	// Confirmed rolled back!
	for j := 0; j < n; j++ {
		report.StepResults[j].Outcome = dto.StepRolledBack
	}
	if n > 0 {
		if classified != nil && classified.Code != "" {
			report.StepResults[n-1].ErrorCode = classified.Code
		} else {
			report.StepResults[n-1].ErrorCode = dto.ErrTxAborted
		}
		report.StepResults[n-1].RawDBError = rawMsg
	}
	report.OverallStatus = "rolled_back"
}

// --- Engine Path 2: Transactional DDL (PostgreSQL, or Fake transactional) ---

func executeTransactionalPlan(
	ctx context.Context,
	conn driver.Conn,
	qExec driver.QueryExecutor,
	ctxExec driver.ContextExecutor,
	dialect dto.EngineType,
	built *BuiltPlan,
	guard *inTxFingerprintGuard,
) (*dto.MigrationReport, error) {
	n := len(built.ExecSteps)
	report := newEmptyMigrationReport(built)

	if err := ctx.Err(); err != nil {
		markAllNotRun(report)
		report.OverallStatus = "failed"
		return report, nil
	}

	conn.ResetWireTracker()
	if _, err := runExecStmt(ctx, qExec, ctxExec, "BEGIN"); err != nil {
		failAllPreBegin(conn, report, err)
		return report, nil
	}

	// For PostgreSQL alter mode, acquire an ACCESS EXCLUSIVE NOWAIT lock on the target table
	// and re-verify OriginalFingerprint inside the transaction (using a SAVEPOINT in InspectTableDesign)
	// before dispatching step 0 so concurrent table replacement or DDL fails closed!
	if dialect == dto.EnginePostgres && guard != nil && guard.inspector != nil {
		attachRollbackFailure := func(appErr *dto.AppError, rbErr error) *dto.AppError {
			if rbErr == nil || appErr == nil {
				return appErr
			}
			appErr.Message += fmt.Sprintf("；回滚清理失败，已关闭连接 (%v)", rbErr)
			if appErr.Detail != "" {
				appErr.Detail += fmt.Sprintf("; rollback_err=%v", rbErr)
			} else {
				appErr.Detail = fmt.Sprintf("rollback_err=%v", rbErr)
			}
			return appErr
		}
		lockSQL := fmt.Sprintf(
			"LOCK TABLE %s IN ACCESS EXCLUSIVE MODE NOWAIT",
			qualifyTable(dto.EnginePostgres, guard.database, guard.schema, guard.table),
		)
		if _, lockErr := runExecStmt(ctx, qExec, ctxExec, lockSQL); lockErr != nil {
			rbErr := execBestEffortRollback(qExec, ctxExec)
			if rbErr != nil {
				_ = conn.Close()
			}
			classified := conn.ClassifyError(lockErr, true)
			if classified != nil && classified.SQLState == "42P01" {
				return nil, attachRollbackFailure(dto.NewAppError(dto.ErrSchemaChanged, "目标表已被删除或重命名，请刷新表列表后重试", formatRawError(lockErr, classified)), rbErr)
			}
			if classified != nil && classified.SQLState == "55P03" {
				return nil, attachRollbackFailure(dto.NewAppError(dto.ErrConcurrencyConflict, "目标表当前被其他会话锁定，无法获取排他锁，请稍后重试", formatRawError(lockErr, classified)), rbErr)
			}
			if classified != nil && classified.Code != "" {
				return nil, attachRollbackFailure(classified, rbErr)
			}
			return nil, attachRollbackFailure(dto.NewAppError(dto.ErrInternal, "事务内锁定目标表失败", lockErr.Error()).WithCause(lockErr), rbErr)
		}

		liveSpec, ierr := guard.inspector.InspectTableDesign(ctx, guard.database, guard.schema, guard.table)
		if ierr != nil {
			rbErr := execBestEffortRollback(qExec, ctxExec)
			if rbErr != nil {
				_ = conn.Close()
			}
			classified := conn.ClassifyError(ierr, true)
			if classified != nil && classified.Code != "" {
				return nil, attachRollbackFailure(classified, rbErr)
			}
			return nil, attachRollbackFailure(dto.NewAppError(dto.ErrInternal, "锁表后核对 PostgreSQL 表结构失败", ierr.Error()).WithCause(ierr), rbErr)
		}
		if liveSpec == nil || liveSpec.Fingerprint != guard.expectedFingerprint {
			rbErr := execBestEffortRollback(qExec, ctxExec)
			if rbErr != nil {
				_ = conn.Close()
			}
			liveFP := ""
			if liveSpec != nil {
				liveFP = liveSpec.Fingerprint
			}
			msg := "获取表锁后检测到目标表结构已发生变更 (指纹不匹配)，已确认回滚事务，请重新加载表结构并预览"
			detail := fmt.Sprintf("expected=%s live=%s", guard.expectedFingerprint, liveFP)
			if rbErr != nil {
				msg = "获取表锁后检测到目标表结构已发生变更 (指纹不匹配)，但回滚清理失败，已关闭连接，请重新加载表结构并预览"
				detail += fmt.Sprintf("; rollback_err=%v", rbErr)
			}
			return nil, dto.NewAppError(dto.ErrSchemaChanged, msg, detail)
		}
	}

	for i, step := range built.ExecSteps {
		if cerr := ctx.Err(); cerr != nil {
			rbErr := execBestEffortRollback(qExec, ctxExec)
			finalizeTransactionalStepError(conn, report, i, cerr, rbErr, true, false)
			return report, nil
		}

		conn.ResetWireTracker()
		_, execErr := runExecStmt(ctx, qExec, ctxExec, step.SQL)
		// Capture WriteSent() IMMEDIATELY BEFORE any rollback or probe!
		writeSent := conn.WriteSent()

		if execErr == nil {
			report.StepResults[i].Outcome = dto.StepApplied
			continue
		}

		if !writeSent && ctx.Err() != nil {
			rbErr := execBestEffortRollback(qExec, ctxExec)
			finalizeTransactionalStepError(conn, report, i, execErr, rbErr, true, false)
			return report, nil
		}

		classified := conn.ClassifyError(execErr, true)
		if isDesignerOutcomeUnknown(dialect, execErr, classified, writeSent) ||
			(writeSent && ctx.Err() != nil && !hasDefinitiveDesignerRejection(dialect, classified)) {
			// Wire-sent disconnect / partial-response / timeout -> MUST return StepOutcomeUnknown
			// + RequireInspectDDL = true and halt immediately marking later steps StepNotRun!
			finalizeTransactionalStepError(conn, report, i, execErr, nil, false, true)
			return report, nil
		}

		// Definitive server rejection inside transaction -> explicitly ROLLBACK and verify!
		rbErr := execBestEffortRollback(qExec, ctxExec)
		finalizeTransactionalStepError(conn, report, i, execErr, rbErr, false, false)
		return report, nil
	}

	// Check cancellation before dispatching COMMIT.
	if cerr := ctx.Err(); cerr != nil {
		rbErr := execBestEffortRollback(qExec, ctxExec)
		finalizeTransactionalCommitError(conn, dialect, report, cerr, rbErr, false)
		return report, nil
	}

	conn.ResetWireTracker()
	commitFact, commitErr := runExecStmt(ctx, qExec, ctxExec, "COMMIT")
	// Capture WriteSent() IMMEDIATELY BEFORE any follow-up call!
	commitWriteSent := conn.WriteSent()

	if commitErr == nil {
		// PostgreSQL answers COMMIT with command tag "ROLLBACK" when the transaction was already
		// aborted or rolled back by deferred constraints!
		if strings.EqualFold(strings.TrimSpace(commitFact.CommandTag), "ROLLBACK") {
			for j := 0; j < n; j++ {
				report.StepResults[j].Outcome = dto.StepRolledBack
			}
			if n > 0 {
				report.StepResults[n-1].ErrorCode = dto.ErrTxAborted
				report.StepResults[n-1].RawDBError = "服务端对 COMMIT 回复了 ROLLBACK，本次表结构变更未生效"
			}
			report.OverallStatus = "rolled_back"
			return report, nil
		}
		report.SucceededCount = n
		report.OverallStatus = "succeeded"
		return report, nil
	}

	classified := conn.ClassifyError(commitErr, true)
	if isDesignerOutcomeUnknown(dialect, commitErr, classified, commitWriteSent) ||
		(commitWriteSent && !hasDefinitiveDesignerRejection(dialect, classified)) {
		finalizeTransactionalCommitError(conn, dialect, report, commitErr, nil, true)
		return report, nil
	}

	if !commitWriteSent {
		rbErr := execBestEffortRollback(qExec, ctxExec)
		finalizeTransactionalCommitError(conn, dialect, report, commitErr, rbErr, false)
		return report, nil
	}

	// Server definitively rejected COMMIT (e.g., deferred constraint violation) -> transaction rolled back.
	for j := 0; j < n; j++ {
		report.StepResults[j].Outcome = dto.StepRolledBack
	}
	if n > 0 {
		if classified != nil && classified.Code != "" {
			report.StepResults[n-1].ErrorCode = classified.Code
		} else {
			report.StepResults[n-1].ErrorCode = dto.ErrTxAborted
		}
		report.StepResults[n-1].RawDBError = formatRawError(commitErr, classified)
	}
	report.OverallStatus = "rolled_back"
	return report, nil
}

func execBestEffortRollback(qExec driver.QueryExecutor, ctxExec driver.ContextExecutor) error {
	rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := runExecStmt(rbCtx, qExec, ctxExec, "ROLLBACK")
	return err
}

func finalizeTransactionalStepError(
	conn driver.Conn,
	report *dto.MigrationReport,
	failIdx int,
	stepErr error,
	rbErr error,
	canceledBeforeDispatch bool,
	wireOutcomeUnknown bool,
) {
	n := len(report.StepResults)
	classified, rawMsg := formatStepError(conn, stepErr, rbErr)
	errCode := dto.ErrInternal
	if classified != nil && classified.Code != "" {
		errCode = classified.Code
	}

	if wireOutcomeUnknown || rbErr != nil {
		report.RequireInspectDDL = true
		for j := 0; j < failIdx; j++ {
			report.StepResults[j].Outcome = dto.StepOutcomeUnknown
			report.StepResults[j].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		if canceledBeforeDispatch && !wireOutcomeUnknown {
			report.StepResults[failIdx].Outcome = dto.StepNotRun
			if failIdx > 0 {
				report.StepResults[failIdx-1].ErrorCode = dto.ErrCommitOutcomeUnknown
				report.StepResults[failIdx-1].RawDBError = rawMsg
			} else if report.SaveWarning == "" {
				report.SaveWarning = rawMsg
			}
		} else {
			report.StepResults[failIdx].Outcome = dto.StepOutcomeUnknown
			report.StepResults[failIdx].ErrorCode = dto.ErrCommitOutcomeUnknown
			report.StepResults[failIdx].RawDBError = rawMsg
			report.StepResults[failIdx].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		for j := failIdx + 1; j < n; j++ {
			report.StepResults[j].Outcome = dto.StepNotRun
		}
		report.OverallStatus = "outcome_unknown"
		return
	}

	// Explicit ROLLBACK succeeded!
	for j := 0; j < failIdx; j++ {
		report.StepResults[j].Outcome = dto.StepRolledBack
	}
	if canceledBeforeDispatch {
		report.StepResults[failIdx].Outcome = dto.StepNotRun
	} else {
		report.StepResults[failIdx].Outcome = dto.StepFailed
		report.StepResults[failIdx].ErrorCode = errCode
		report.StepResults[failIdx].RawDBError = rawMsg
		report.FailedCount = 1
	}
	for j := failIdx + 1; j < n; j++ {
		report.StepResults[j].Outcome = dto.StepNotRun
	}

	if failIdx > 0 {
		report.OverallStatus = "rolled_back"
	} else {
		report.OverallStatus = "failed"
	}
}

func finalizeTransactionalCommitError(
	conn driver.Conn,
	_ dto.EngineType,
	report *dto.MigrationReport,
	commitErr error,
	rbErr error,
	wireOutcomeUnknown bool,
) {
	n := len(report.StepResults)
	classified, rawMsg := formatStepError(conn, commitErr, rbErr)
	if wireOutcomeUnknown || rbErr != nil {
		report.RequireInspectDDL = true
		for j := 0; j < n; j++ {
			report.StepResults[j].Outcome = dto.StepOutcomeUnknown
			report.StepResults[j].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
		}
		if n > 0 {
			report.StepResults[n-1].ErrorCode = dto.ErrCommitOutcomeUnknown
			report.StepResults[n-1].RawDBError = rawMsg
		}
		report.OverallStatus = "outcome_unknown"
		return
	}

	for j := 0; j < n; j++ {
		report.StepResults[j].Outcome = dto.StepRolledBack
	}
	if n > 0 {
		if classified != nil && classified.Code != "" {
			report.StepResults[n-1].ErrorCode = classified.Code
		} else {
			report.StepResults[n-1].ErrorCode = dto.ErrStatementCanceled
		}
		report.StepResults[n-1].RawDBError = rawMsg
	}
	report.OverallStatus = "rolled_back"
}

// --- Engine Path 3: Auto-Commit / Non-Atomic DDL (MySQL, MariaDB, Oracle) ---

func executeNonAtomicPlan(
	ctx context.Context,
	conn driver.Conn,
	qExec driver.QueryExecutor,
	ctxExec driver.ContextExecutor,
	oraExec driver.OracleDesignerExecutor,
	dialect dto.EngineType,
	built *BuiltPlan,
) *dto.MigrationReport {
	n := len(built.ExecSteps)
	report := newEmptyMigrationReport(built)

	stopped := false
	for i, step := range built.ExecSteps {
		if stopped || ctx.Err() != nil {
			report.StepResults[i].Outcome = dto.StepNotRun
			stopped = true
			continue
		}

		var execErr error
		var writeSent bool
		conn.ResetWireTracker()
		if oraExec != nil {
			execErr = oraExec.ExecOracleDesignerDDL(ctx, step.SQL)
		} else {
			_, execErr = runExecStmt(ctx, qExec, ctxExec, step.SQL)
		}
		// Capture WriteSent() IMMEDIATELY BEFORE any follow-up call!
		writeSent = conn.WriteSent()

		if execErr == nil {
			report.StepResults[i].Outcome = dto.StepApplied
			report.SucceededCount++
			continue
		}

		if !writeSent && ctx.Err() != nil {
			report.StepResults[i].Outcome = dto.StepNotRun
			stopped = true
			continue
		}

		classified := conn.ClassifyError(execErr, false)
		if isDesignerOutcomeUnknown(dialect, execErr, classified, writeSent) ||
			(writeSent && ctx.Err() != nil && !hasDefinitiveDesignerRejection(dialect, classified)) {
			report.StepResults[i].Outcome = dto.StepOutcomeUnknown
			report.StepResults[i].ErrorCode = dto.ErrCommitOutcomeUnknown
			report.StepResults[i].RawDBError = formatRawError(execErr, classified)
			report.StepResults[i].RecoveryFact = recoveryFactVerifyTableDDL
			report.UnknownCount++
			report.RequireInspectDDL = true
			stopped = true
			continue
		}

		report.StepResults[i].Outcome = dto.StepFailed
		if classified != nil && classified.Code != "" {
			report.StepResults[i].ErrorCode = classified.Code
		} else {
			report.StepResults[i].ErrorCode = dto.ErrInternal
		}
		report.StepResults[i].RawDBError = formatRawError(execErr, classified)
		report.FailedCount++
		stopped = true
	}

	report.OverallStatus = computeOverallStatus(report, n)
	return report
}

// --- Shared Report & Error Classification Helpers ---

func newEmptyMigrationReport(built *BuiltPlan) *dto.MigrationReport {
	n := len(built.ExecSteps)
	results := make([]dto.MigrationStepResult, n)
	for i, st := range built.ExecSteps {
		results[i] = dto.MigrationStepResult{
			Index:   i,
			Targets: append([]string(nil), st.Targets...),
			Title:   st.Preview.Title,
			SQL:     st.SQL,
			Outcome: dto.StepNotRun,
		}
	}
	return &dto.MigrationReport{
		PlanAtomicity: built.Plan.PlanAtomicity,
		StepResults:   results,
	}
}

func markAllNotRun(report *dto.MigrationReport) {
	for i := range report.StepResults {
		report.StepResults[i].Outcome = dto.StepNotRun
	}
}

func failAllPreBegin(conn driver.Conn, report *dto.MigrationReport, err error) {
	n := len(report.StepResults)
	if n == 0 {
		report.OverallStatus = "failed"
		return
	}
	classified := conn.ClassifyError(err, false)
	report.StepResults[0].Outcome = dto.StepFailed
	if classified != nil && classified.Code != "" {
		report.StepResults[0].ErrorCode = classified.Code
	} else {
		report.StepResults[0].ErrorCode = dto.ErrInternal
	}
	report.StepResults[0].RawDBError = formatRawError(err, classified)
	report.FailedCount = 1
	for i := 1; i < n; i++ {
		report.StepResults[i].Outcome = dto.StepNotRun
	}
	report.OverallStatus = "failed"
}

func computeOverallStatus(report *dto.MigrationReport, totalSteps int) string {
	if report.UnknownCount > 0 || report.RequireInspectDDL {
		return "outcome_unknown"
	}
	if report.FailedCount == 0 && report.SucceededCount == totalSteps && totalSteps > 0 {
		return "succeeded"
	}
	if report.SucceededCount > 0 {
		return "partial_applied"
	}
	for _, st := range report.StepResults {
		if st.Outcome == dto.StepRolledBack {
			return "rolled_back"
		}
	}
	return "failed"
}

func isSQLiteNoActiveTxErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no transaction is active")
}

func isDesignerOutcomeUnknown(dialect dto.EngineType, rawErr error, appErr *dto.AppError, writeSent bool) bool {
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
	// PG 57P01/57P02/57P03 (admin/crash shutdown).
	if appErr.SQLState == "40003" || strings.HasPrefix(appErr.SQLState, "08") ||
		appErr.SQLState == "57P01" || appErr.SQLState == "57P02" || appErr.SQLState == "57P03" {
		return true
	}
	var myErr *mysqldrv.MySQLError
	if errors.As(rawErr, &myErr) && (myErr.Number == 1053 || myErr.Number == 2006 || myErr.Number == 2013) {
		return true
	}
	// Unclassified non-SQL internal/protocol error after wire write is treated conservatively as unknown.
	if appErr.Code == dto.ErrInternal && !hasDefinitiveDesignerRejection(dialect, appErr) {
		return true
	}
	return false
}

func hasDefinitiveDesignerRejection(dialect dto.EngineType, appErr *dto.AppError) bool {
	if appErr == nil {
		return false
	}
	switch appErr.Code {
	case dto.ErrSQLSyntax,
		dto.ErrInvalidArgument,
		dto.ErrReadOnlyDenied,
		dto.ErrNotFound,
		dto.ErrUnsupported,
		dto.ErrConcurrencyConflict,
		dto.ErrTxAborted,
		dto.ErrSchemaChanged,
		dto.ErrLockTimeout:
		return true
	}
	if appErr.SQLState != "" {
		if appErr.SQLState == "40003" || strings.HasPrefix(appErr.SQLState, "08") ||
			appErr.SQLState == "57P01" || appErr.SQLState == "57P02" || appErr.SQLState == "57P03" {
			return false
		}
		return true
	}
	if dialect == dto.EngineOracle {
		return isDefinitiveOracleDesignerRejection(appErr.Detail)
	}
	return false
}

// isDefinitiveOracleDesignerRejection strictly whitelists Oracle ORA codes proving a DDL statement
// was rejected by the server and did NOT take effect. Internal/crash errors (ORA-00600, ORA-07445),
// user interrupts (ORA-01013), and channel drops (ORA-03113/03114/03135) are excluded so they
// classify conservatively as outcome_unknown.
func isDefinitiveOracleDesignerRejection(detail string) bool {
	if !strings.HasPrefix(detail, "ORA-") || len(detail) < 9 {
		return false
	}
	code, err := strconv.Atoi(detail[4:9])
	if err != nil {
		return false
	}
	switch {
	case code == 1, code == 54, code == 1031, code == 1735, code == 1756, code == 1758,
		code == 4043, code == 12081, code == 12899, code == 12983, code == 12988,
		code == 12991, code == 12992, code == 14452:
		return true
	case code >= 900 && code <= 999:
		return true
	case code >= 1400 && code <= 1499 && code != 1466:
		return true
	case code >= 2251 && code <= 2449:
		return true
	case code >= 30667 && code <= 30675:
		return true
	case code >= 54013 && code <= 54033:
		return true
	default:
		return false
	}
}

func formatStepError(conn driver.Conn, rawErr error, rollbackErr error) (*dto.AppError, string) {
	classified := conn.ClassifyError(rawErr, false)
	msg := formatRawError(rawErr, classified)
	if rollbackErr != nil {
		rbClassified := conn.ClassifyError(rollbackErr, false)
		rbMsg := formatRawError(rollbackErr, rbClassified)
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

func formatRawError(rawErr error, appErr *dto.AppError) string {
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
