package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v3/network"
	moderncsqlite "modernc.org/sqlite"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

const importFileHeadHashBytes = 64 << 10

// ImportOptions configures one streaming SQL file import execution on a caller-owned connection.
type ImportOptions struct {
	TaskID                 string
	Dialect                dto.EngineType
	Database               string
	Schema                 string
	FilePath               string
	ExpectedFileSizeBytes  int64
	ExpectedFileModTimeNs  string
	ExpectedFileHeadSHA256 string
	ContinueOnError        bool
	MaxStmtBytes           int
	CancelRequested        *atomic.Bool
	AbortedViaFallback     *atomic.Bool
	OnProgress             func(dto.TransferProgressEvent)
}

type countingReader struct {
	r    io.Reader
	read atomic.Int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	if n > 0 {
		cr.read.Add(int64(n))
	}
	return n, err
}

var errStopImport = errors.New("stop import")

// ImportSQLFile streams a .sql file through sqlsplit.Scan onto a dedicated physical connection
// with strict first-statement tx-mode guards, MySQL/MariaDB explicit-tx implicit-commit pre-rejection,
// SQLite outermost SAVEPOINT tracking, immediate WriteSent() outcome-unknown arbitration, and
// honest rollback reporting.
func ImportSQLFile(ctx context.Context, conn driver.Conn, opts ImportOptions) (dto.TransferResult, error) {
	start := time.Now()
	result := dto.TransferResult{
		TaskID:   opts.TaskID,
		Kind:     dto.TransferKindImportSQL,
		FilePath: opts.FilePath,
	}

	if strings.TrimSpace(opts.FilePath) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "导入文件路径不能为空", "")
	}
	importExec, hasImportExec := conn.(driver.SQLImportExecutor)
	qExec, hasQueryExec := conn.(driver.QueryExecutor)
	if opts.Dialect == dto.EngineOracle {
		if !hasImportExec {
			return result, dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 驱动不支持受控 SQL 导入执行", string(opts.Dialect))
		}
	} else if !hasQueryExec && !hasImportExec {
		return result, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持 SQL 导入执行", string(opts.Dialect))
	}

	f, stat, err := openRegularSQLFile(opts.FilePath)
	if err != nil {
		return result, err
	}
	defer func() { _ = f.Close() }()

	totalBytes := stat.Size()
	if opts.ExpectedFileSizeBytes > 0 || opts.ExpectedFileModTimeNs != "" || opts.ExpectedFileHeadSHA256 != "" {
		if opts.ExpectedFileSizeBytes > 0 && totalBytes != opts.ExpectedFileSizeBytes {
			return result, dto.NewAppError(
				dto.ErrPlanInvalidated,
				"所选 SQL 文件大小在预览后已发生变化，为确保安全已拒绝导入，请重新预览",
				fmt.Sprintf("expected_size=%d actual_size=%d", opts.ExpectedFileSizeBytes, totalBytes),
			)
		}
		actualModTimeNs := strconv.FormatInt(stat.ModTime().UnixNano(), 10)
		if opts.ExpectedFileModTimeNs != "" && actualModTimeNs != opts.ExpectedFileModTimeNs {
			return result, dto.NewAppError(
				dto.ErrPlanInvalidated,
				"所选 SQL 文件修改时间在预览后已发生变化，为确保安全已拒绝导入，请重新预览",
				fmt.Sprintf("expected_mtime=%s actual_mtime=%s", opts.ExpectedFileModTimeNs, actualModTimeNs),
			)
		}
		if opts.ExpectedFileHeadSHA256 != "" {
			headHash, hErr := hashOpenedFileHead(f)
			if hErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "校验导入文件摘要失败", hErr.Error())
			}
			if !strings.EqualFold(headHash, opts.ExpectedFileHeadSHA256) {
				return result, dto.NewAppError(
					dto.ErrPlanInvalidated,
					"所选 SQL 文件内容在预览后已发生变更，为确保安全已拒绝导入，请重新预览",
					fmt.Sprintf("expected_sha256=%s actual_sha256=%s", opts.ExpectedFileHeadSHA256, headHash),
				)
			}
		}
	}

	isCanceled := func() bool {
		if opts.CancelRequested != nil && opts.CancelRequested.Load() {
			return true
		}
		return ctx.Err() != nil
	}
	wasAbortedFallback := func() bool {
		return opts.AbortedViaFallback != nil && opts.AbortedViaFallback.Load()
	}

	// Session initialization BEFORE statement 1:
	// - MySQL / MariaDB: explicitly confirm SET SESSION autocommit = 1.
	// - PostgreSQL: switch to requested starting Schema if specified.
	if opts.Dialect == dto.EngineMySQL || opts.Dialect == dto.EngineMariaDB {
		if _, initErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "SET SESSION autocommit = 1"}); initErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, initErr, "初始化 MySQL/MariaDB 导入会话 autocommit=1 失败")
		}
	} else if (opts.Dialect == dto.EnginePostgres || opts.Dialect == dto.EngineOracle) && opts.Schema != "" {
		if switcher, ok := conn.(driver.SchemaSwitcher); ok {
			if swErr := switcher.SwitchSchema(ctx, opts.Schema); swErr != nil {
				return result, wrapDriverErr(conn, swErr, fmt.Sprintf("设置导入起始 Schema %q 失败", opts.Schema))
			}
		} else if opts.Dialect == dto.EnginePostgres {
			if _, swErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "SET search_path TO " + QuoteIdent(dto.EnginePostgres, opts.Schema)}); swErr != nil {
				return result, wrapDriverErr(conn, swErr, fmt.Sprintf("设置导入起始 Schema %q 失败", opts.Schema))
			}
		}
	}

	txInspector, hasTxInspector := conn.(driver.TxStateInspector)
	inspectLiveTx := func(fallbackInTx bool) driver.ConnTxState {
		if !hasTxInspector {
			if fallbackInTx {
				return driver.ConnTxInTx
			}
			return driver.ConnTxIdle
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		st, err := txInspector.InspectTxState(probeCtx)
		if err != nil {
			return driver.ConnTxUnknown
		}
		return st
	}

	// rollbackActiveTx executes ROLLBACK and returns true ONLY when an active transaction was
	// confirmed rolled back (for SQLite, "no transaction is active" returns false!).
	rollbackActiveTx := func(knownInTx bool) bool {
		if hasTxInspector {
			st := inspectLiveTx(knownInTx)
			if st == driver.ConnTxIdle {
				return false
			}
			if st == driver.ConnTxUnknown && !knownInTx {
				return false
			}
		} else if !knownInTx {
			return false
		}
		rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rbSQL := "ROLLBACK"
		if opts.Dialect == dto.EngineMySQL || opts.Dialect == dto.EngineMariaDB {
			// Avoid server completion_type=CHAIN auto-opening a replacement transaction.
			rbSQL = "ROLLBACK AND NO CHAIN NO RELEASE"
		}
		var rbErr error
		if hasImportExec && opts.Dialect == dto.EngineOracle {
			rbErr = importExec.RollbackImportTx(rbCtx)
		} else if ctxExec, ok := conn.(driver.ContextExecutor); ok {
			_, rbErr = ctxExec.ExecWithContext(rbCtx, driver.BoundStatement{SQL: rbSQL})
		} else {
			_, rbErr = qExec.Exec(rbCtx, driver.BoundStatement{SQL: rbSQL})
		}
		if rbErr != nil {
			return false
		}
		if hasTxInspector {
			after := inspectLiveTx(false)
			if after != driver.ConnTxIdle {
				return false
			}
		}
		return true
	}

	splitDialect := engineToSplitDialect(opts.Dialect)
	maxStmtBytes := opts.MaxStmtBytes
	if maxStmtBytes <= 0 {
		maxStmtBytes = ImportMaxStmtBytes
	}

	cr := &countingReader{r: f}
	var lastEmit time.Time
	var currentLine int
	emitProgress := func(status dto.TransferStatus, force bool) {
		if opts.OnProgress == nil {
			return
		}
		now := time.Now()
		if !force && !lastEmit.IsZero() && now.Sub(lastEmit) < 100*time.Millisecond {
			return
		}
		lastEmit = now
		opts.OnProgress(dto.TransferProgressEvent{
			TaskID:                 opts.TaskID,
			Kind:                   dto.TransferKindImportSQL,
			Status:                 status,
			BytesProcessed:         cr.read.Load(),
			TotalBytes:             totalBytes,
			ExecutedStmts:          result.ExecutedStmts,
			ExecutedSucceededStmts: result.ExecutedSucceededStmts,
			FailedStmts:            result.FailedStmts,
			CurrentLine:            currentLine,
		})
	}
	emitProgress(dto.TransferStatusRunning, true)

	inTx := false
	sqliteSavepointDepth := 0
	hadImplicitCommitInTx := false
	stmtIndex := 0
	stopped := false

	appendImportErr := func(idx, line int, sqlText string, code dto.ErrorCode, msg string, outcome dto.StepOutcome) {
		if len(result.Errors) >= ImportMaxErrorDetails {
			return
		}
		result.Errors = append(result.Errors, dto.ImportStatementError{
			Index:      idx,
			Line:       line,
			SQLPreview: truncateSQLPreview(sqlText, ImportSQLPreviewRunes),
			ErrorCode:  code,
			Message:    msg,
			Outcome:    outcome,
		})
	}

	scanErr := sqlsplit.Scan(cr, splitDialect, sqlsplit.ScanOptions{MaxStmtBytes: maxStmtBytes}, func(stmt sqlsplit.Statement) error {
		if isCanceled() {
			if inTx {
				if rollbackActiveTx(true) {
					result.UncommittedTxRolledBack = true
				}
				inTx = false
			}
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopImport
		}

		stmtIndex++
		currentLine = stmt.StartLine

		// Determine authoritative pre-statement transaction state.
		wasInTx := inTx
		if opts.Dialect == dto.EnginePostgres && hasTxInspector {
			st := inspectLiveTx(inTx)
			wasInTx = st == driver.ConnTxInTx || st == driver.ConnTxFailed
			inTx = wasInTx
		} else if (opts.Dialect == dto.EngineSQLite || opts.Dialect == dto.EngineOracle) && hasTxInspector {
			st := inspectLiveTx(inTx)
			if st == driver.ConnTxInTx || st == driver.ConnTxFailed {
				wasInTx = true
				inTx = true
			} else if st == driver.ConnTxIdle {
				wasInTx = false
				inTx = false
				sqliteSavepointDepth = 0
			}
		}

		// 0. Splitter refusal (e.g. unclosed compound block).
		if stmt.SplitError != "" {
			result.ExecutedStmts++
			result.FailedStmts++
			outcome := dto.StepFailed
			if wasInTx && !hadImplicitCommitInTx && rollbackActiveTx(true) {
				result.TxRolledBackOnError = true
				outcome = dto.StepRolledBack
				inTx = false
			}
			appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, dto.ErrUnsupported, stmt.SplitError, outcome)
			result.Status = dto.TransferStatusFailed
			stopped = true
			return errStopImport
		}

		// 1. First-statement & always-blocked tx-mode guard (EVEN outside explicit tx!).
		if reason := checkAlwaysBlockedTxMode(opts.Dialect, stmt.Text); reason != "" {
			result.ExecutedStmts++
			result.FailedStmts++
			outcome := dto.StepFailed
			if wasInTx && !hadImplicitCommitInTx && rollbackActiveTx(true) {
				result.TxRolledBackOnError = true
				outcome = dto.StepRolledBack
				inTx = false
			}
			appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, dto.ErrUnsupported, fmt.Sprintf("第 %d 行: %s", stmt.StartLine, reason), outcome)
			result.Status = dto.TransferStatusFailed
			stopped = true
			return errStopImport
		}

		// 2. MySQL / MariaDB & Oracle explicit/open-tx implicit-commit pre-rejection (BEFORE sending to DB!).
		//    MySQL/MariaDB explicitly allow CREATE/DROP TEMPORARY TABLE while preserving inTx=true.
		//    Oracle rejects implicit-commit DDL and SET TRANSACTION / ambiguous tx control while an open tx is active.
		if (opts.Dialect == dto.EngineMySQL || opts.Dialect == dto.EngineMariaDB) && wasInTx {
			if reason := checkMySQLDisallowedInExplicitTx(stmt); reason != "" {
				result.ExecutedStmts++
				result.FailedStmts++
				outcome := dto.StepFailed
				if !hadImplicitCommitInTx && rollbackActiveTx(true) {
					result.TxRolledBackOnError = true
					outcome = dto.StepRolledBack
					inTx = false
				}
				appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, dto.ErrUnsupported, fmt.Sprintf("第 %d 行: %s", stmt.StartLine, reason), outcome)
				result.Status = dto.TransferStatusFailed
				stopped = true
				return errStopImport
			}
		} else if opts.Dialect == dto.EngineOracle && wasInTx {
			if reason := checkOracleDisallowedInOpenTx(stmt); reason != "" {
				result.ExecutedStmts++
				result.FailedStmts++
				outcome := dto.StepFailed
				if !hadImplicitCommitInTx && rollbackActiveTx(true) {
					result.TxRolledBackOnError = true
					outcome = dto.StepRolledBack
					inTx = false
				}
				appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, dto.ErrUnsupported, fmt.Sprintf("第 %d 行: %s", stmt.StartLine, reason), outcome)
				result.Status = dto.TransferStatusFailed
				stopped = true
				return errStopImport
			}
		}

		// Re-check cancellation right before dispatching onto the wire.
		if isCanceled() {
			if wasInTx && !hadImplicitCommitInTx && rollbackActiveTx(true) {
				result.UncommittedTxRolledBack = true
				inTx = false
			}
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopImport
		}

		// 3. Dispatch statement on the dedicated physical connection.
		result.ExecutedStmts++
		conn.ResetWireTracker()

		var execErr error
		if opts.Dialect == dto.EngineOracle && hasImportExec {
			_, execErr = importExec.ExecImportStmt(ctx, driver.BoundStatement{SQL: stmt.Text})
		} else if stmt.ReturnsRows {
			stream, qErr := qExec.Query(ctx, driver.BoundStatement{SQL: stmt.Text})
			if qErr != nil {
				execErr = qErr
			} else {
				for {
					_, ok, nErr := stream.Next(nil)
					if nErr != nil {
						execErr = nErr
						break
					}
					if !ok {
						break
					}
				}
				if cErr := stream.Close(); cErr != nil && execErr == nil {
					execErr = cErr
				}
			}
		} else {
			_, execErr = qExec.Exec(ctx, driver.BoundStatement{SQL: stmt.Text})
		}

		// Capture WriteSent() IMMEDIATELY before any InspectTxState or ROLLBACK call!
		writeSent := conn.WriteSent()

		if execErr == nil {
			result.ExecutedSucceededStmts++
			inTx, sqliteSavepointDepth, hadImplicitCommitInTx = advanceTxStateAfterSuccess(
				opts.Dialect, stmt, inTx, sqliteSavepointDepth, hadImplicitCommitInTx, hasTxInspector, inspectLiveTx,
			)
			emitProgress(dto.TransferStatusRunning, false)
			return nil
		}

		// --- Error arbitration (strict priority: outcome_unknown > canceled > failed/continue) ---
		classified := conn.ClassifyError(execErr, wasInTx)
		fallbackAborted := wasAbortedFallback()
		definitiveServerOutcome := isDefinitiveImportServerOutcome(opts.Dialect, execErr, classified, fallbackAborted)
		sideEffectPossible := cannotExcludePersistentSideEffect(opts.Dialect, stmt)

		// Priority 1: outcome_unknown (HIGHER PRIORITY than canceled!).
		if sideEffectPossible && writeSent && !definitiveServerOutcome {
			result.FailedStmts++
			result.Status = dto.TransferStatusOutcomeUnknown
			result.RequireInspectDDL = true
			result.UnknownStmtIndex = stmtIndex
			result.UnknownStmtLine = stmt.StartLine
			msg := "语句已发送至数据库但未收到明确最终结果，请先核对目标库状态，切勿盲目重试"
			if classified != nil && classified.Message != "" {
				msg = classified.Message
			}
			appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, dto.ErrCommitOutcomeUnknown, msg, dto.StepOutcomeUnknown)
			stopped = true
			return errStopImport
		}

		// Priority 2: canceled (pre-send cancel, non-side-effectful statement interrupted during cancel,
		// or definitive server-confirmed cancel such as PG 57014 / MySQL 1317 / SQLite interrupt).
		if isCanceled() && (!writeSent || !sideEffectPossible || (definitiveServerOutcome && classified != nil && classified.Code == dto.ErrStatementCanceled)) {
			if wasInTx && !hadImplicitCommitInTx && rollbackActiveTx(true) {
				result.TxRolledBackOnError = true
				inTx = false
			}
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopImport
		}

		// Priority 3: server error (halt inside explicit tx regardless of ContinueOnError).
		result.FailedStmts++
		errCode := dto.ErrInternal
		errMsg := execErr.Error()
		if classified != nil {
			if classified.Code != "" {
				errCode = classified.Code
			}
			if classified.Message != "" {
				errMsg = classified.Message
				if classified.Detail != "" && !strings.Contains(errMsg, classified.Detail) {
					errMsg = fmt.Sprintf("%s (%s)", errMsg, classified.Detail)
				}
			}
		}

		if wasInTx {
			// Always stop immediately when an error occurred inside an explicit transaction
			// (ignoring ContinueOnError even if MariaDB's @@in_transaction already became 0).
			outcome := dto.StepFailed
			if !hadImplicitCommitInTx && rollbackActiveTx(true) {
				result.TxRolledBackOnError = true
				outcome = dto.StepRolledBack
			}
			inTx = false
			sqliteSavepointDepth = 0
			appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, errCode, errMsg, outcome)
			result.Status = dto.TransferStatusFailed
			stopped = true
			return errStopImport
		}

		// Statement ran outside an explicit transaction: verify connection health and live idle state
		// before permitting ContinueOnError.
		connHealthy := !fallbackAborted &&
			errCode != dto.ErrSessionLost &&
			errCode != dto.ErrConnectionFailed &&
			errCode != dto.ErrTunnelFailed &&
			errCode != dto.ErrCommitOutcomeUnknown

		afterTx := driver.ConnTxIdle
		if connHealthy && hasTxInspector {
			afterTx = inspectLiveTx(false)
		} else if !connHealthy {
			afterTx = driver.ConnTxUnknown
		}

		appendImportErr(stmtIndex, stmt.StartLine, stmt.Text, errCode, errMsg, dto.StepFailed)

		if opts.ContinueOnError && connHealthy && definitiveServerOutcome && afterTx == driver.ConnTxIdle && !isCanceled() {
			emitProgress(dto.TransferStatusRunning, false)
			return nil
		}

		if connHealthy && (afterTx == driver.ConnTxInTx || afterTx == driver.ConnTxFailed) {
			if rollbackActiveTx(true) {
				result.TxRolledBackOnError = true
			}
		}
		result.Status = dto.TransferStatusFailed
		stopped = true
		return errStopImport
	})

	if scanErr != nil && !errors.Is(scanErr, errStopImport) {
		if isCanceled() && !stopped {
			if inTx && rollbackActiveTx(true) {
				result.UncommittedTxRolledBack = true
				inTx = false
			}
			result.Status = dto.TransferStatusCanceled
		} else if !stopped {
			result.FailedStmts++
			var ae *dto.AppError
			code := dto.ErrInternal
			line := currentLine
			msg := scanErr.Error()
			if errors.As(scanErr, &ae) && ae != nil {
				code = ae.Code
				if ae.Line > 0 {
					line = ae.Line
				}
				msg = ae.Message
				if ae.Detail != "" && !strings.Contains(msg, ae.Detail) {
					msg = fmt.Sprintf("%s (%s)", msg, ae.Detail)
				}
			}
			outcome := dto.StepFailed
			if inTx && !hadImplicitCommitInTx && rollbackActiveTx(true) {
				result.TxRolledBackOnError = true
				outcome = dto.StepRolledBack
				inTx = false
			}
			appendImportErr(stmtIndex+1, line, "", code, msg, outcome)
			result.Status = dto.TransferStatusFailed
		}
	}

	if !stopped && result.Status == "" {
		// Check for uncommitted open transaction at EOF — NEVER auto-commit!
		openAtEOF := inTx
		if hasTxInspector {
			st := inspectLiveTx(inTx)
			if st == driver.ConnTxInTx || st == driver.ConnTxFailed {
				openAtEOF = true
			} else if st == driver.ConnTxIdle {
				openAtEOF = false
			}
		}
		if openAtEOF {
			rolledBack := rollbackActiveTx(true)
			result.UncommittedTxRolledBack = rolledBack
			result.FailedStmts++
			msg := "脚本执行至文件末尾 (EOF) 仍有未提交的显式事务，已拒绝自动提交"
			outcome := dto.StepFailed
			if rolledBack {
				msg += "并已回滚未提交事务"
				outcome = dto.StepRolledBack
			} else {
				msg += "，但回滚未确认成功，请核对目标库状态"
				result.RequireInspectDDL = true
			}
			appendImportErr(stmtIndex, currentLine, "", dto.ErrTxAborted, msg, outcome)
			result.Status = dto.TransferStatusFailed
		} else if result.FailedStmts > 0 {
			result.Status = dto.TransferStatusPartialFailed
		} else {
			result.Status = dto.TransferStatusSucceeded
		}
	}

	result.DurationMs = time.Since(start).Milliseconds()
	emitProgress(result.Status, true)
	return result, nil
}

func advanceTxStateAfterSuccess(
	dialect dto.EngineType,
	stmt sqlsplit.Statement,
	inTx bool,
	sqliteSavepointDepth int,
	hadImplicitCommit bool,
	hasTxInspector bool,
	inspectLiveTx func(bool) driver.ConnTxState,
) (bool, int, bool) {
	switch stmt.Kind {
	case sqlsplit.KindBegin:
		inTx = true
		hadImplicitCommit = false
	case sqlsplit.KindCommit, sqlsplit.KindRollback:
		if stmt.StartsNextTx {
			inTx = true
			hadImplicitCommit = false
		} else {
			inTx = false
			sqliteSavepointDepth = 0
			hadImplicitCommit = false
		}
	case sqlsplit.KindWrite:
		if dialect == dto.EngineOracle {
			words := extractImportWordsLimit(stmt.Text, dialect, 1)
			if len(words) > 0 {
				switch words[0].upper {
				case "INSERT", "UPDATE", "DELETE", "MERGE", "CALL":
					inTx = true
					hadImplicitCommit = false
				}
			}
		}
	default:
		if dialect == dto.EngineOracle {
			if stmt.Kind == sqlsplit.KindQuery && stmt.MutatesData {
				// SELECT ... FOR UPDATE acquires row locks and starts an Oracle transaction.
				inTx = true
				hadImplicitCommit = false
			} else {
				words := extractImportWordsLimit(stmt.Text, dialect, 1)
				if len(words) > 0 && (words[0].upper == "DECLARE" || words[0].upper == "BEGIN" || words[0].upper == "LOCK") {
					inTx = true
					hadImplicitCommit = false
				}
			}
		} else if dialect == dto.EngineSQLite {
			words := extractImportWordsLimit(stmt.Text, dialect, 1)
			if len(words) > 0 {
				switch words[0].upper {
				case "SAVEPOINT":
					inTx = true
					sqliteSavepointDepth++
				case "RELEASE":
					if sqliteSavepointDepth > 0 {
						sqliteSavepointDepth--
					}
				}
			}
		}
	}

	if hasTxInspector {
		st := inspectLiveTx(inTx)
		switch st {
		case driver.ConnTxInTx, driver.ConnTxFailed:
			inTx = true
		case driver.ConnTxIdle:
			inTx = false
			sqliteSavepointDepth = 0
			hadImplicitCommit = false
		}
	}
	return inTx, sqliteSavepointDepth, hadImplicitCommit
}

type importTok struct {
	upper   string
	raw     string
	isWord  bool
	isPunct bool
}

// extractImportWords extracts top-level words and punctuation from a SQL statement while skipping
// comments and string literals (and unwrapping MySQL executable comments /*! ... */ / /*M! ... */
// so guarded commands inside executable comments cannot bypass pre-dispatch checks).
func extractImportWords(s string, dialect dto.EngineType) []importTok {
	return extractImportWordsLimit(s, dialect, 0)
}

func extractImportWordsLimit(s string, dialect dto.EngineType, maxToks int) []importTok {
	var out []importTok
	n := len(s)
	i := 0
	inExecComment := false

	for i < n && (maxToks <= 0 || len(out) < maxToks) {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' || ch == '\v' {
			i++
			continue
		}
		// Close MySQL executable comment marker.
		if inExecComment && ch == '*' && i+1 < n && s[i+1] == '/' {
			inExecComment = false
			i += 2
			continue
		}
		// Line comments: -- (all dialects) and # (MySQL/MariaDB).
		if ch == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB) && ch == '#' {
			i++
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// Block comments (unwrap MySQL/MariaDB /*! ... */ and /*M! ... */).
		if ch == '/' && i+1 < n && s[i+1] == '*' {
			if (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB) && !inExecComment {
				if pLen := mysqlExecPrefixLen(s, i); pLen > 0 {
					inExecComment = true
					i += pLen
					continue
				}
			}
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if dialect == dto.EnginePostgres && s[i] == '/' && i+1 < n && s[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			continue
		}
		// Single-quoted strings (including PG E'...').
		if ch == '\'' || (dialect == dto.EnginePostgres && (ch == 'E' || ch == 'e') && i+1 < n && s[i+1] == '\'') {
			allowBS := dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB || ch == 'E' || ch == 'e'
			if ch != '\'' {
				i += 2
			} else {
				i++
			}
			for i < n {
				if allowBS && s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out = append(out, importTok{raw: "'...'"})
			continue
		}
		// PG dollar-quoted strings.
		if dialect == dto.EnginePostgres && ch == '$' {
			if tag, ok := matchPGDollarTag(s[i:]); ok {
				i += len(tag)
				if end := strings.Index(s[i:], tag); end >= 0 {
					i += end + len(tag)
				} else {
					i = n
				}
				out = append(out, importTok{raw: "$$"})
				continue
			}
		}
		// Quoted identifiers.
		if ch == '`' && (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB || dialect == dto.EngineSQLite) {
			start := i
			i++
			for i < n {
				if s[i] == '`' {
					if i+1 < n && s[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			raw := s[start:i]
			inner := strings.ReplaceAll(strings.Trim(raw, "`"), "``", "`")
			out = append(out, importTok{upper: strings.ToUpper(inner), raw: raw, isWord: true})
			continue
		}
		if ch == '"' {
			start := i
			i++
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			raw := s[start:i]
			inner := strings.ReplaceAll(strings.Trim(raw, `"`), `""`, `"`)
			out = append(out, importTok{upper: strings.ToUpper(inner), raw: raw, isWord: true})
			continue
		}
		if ch == '[' && dialect == dto.EngineSQLite {
			start := i
			i++
			for i < n && s[i] != ']' {
				i++
			}
			if i < n {
				i++
			}
			raw := s[start:i]
			inner := strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
			out = append(out, importTok{upper: strings.ToUpper(inner), raw: raw, isWord: true})
			continue
		}
		// Punctuation operators.
		if ch == ':' && i+1 < n && s[i+1] == '=' {
			out = append(out, importTok{upper: ":=", raw: ":=", isPunct: true})
			i += 2
			continue
		}
		if ch == '=' || ch == ',' || ch == '.' || ch == '(' || ch == ')' || ch == ';' {
			out = append(out, importTok{upper: string(ch), raw: string(ch), isPunct: true})
			i++
			continue
		}
		// Words and @@sysvars / @uservars.
		if ch == '@' {
			start := i
			i++
			if i < n && s[i] == '@' {
				i++
			}
			for i < n {
				r, sz := utf8.DecodeRuneInString(s[i:])
				if r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r) {
					i += sz
					continue
				}
				break
			}
			raw := s[start:i]
			out = append(out, importTok{upper: strings.ToUpper(raw), raw: raw, isWord: true})
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			start := i
			i += sz
			for i < n {
				nr, nsz := utf8.DecodeRuneInString(s[i:])
				if nr == '_' || nr == '$' || unicode.IsLetter(nr) || unicode.IsDigit(nr) {
					i += nsz
					continue
				}
				break
			}
			raw := s[start:i]
			out = append(out, importTok{upper: strings.ToUpper(raw), raw: raw, isWord: true})
			continue
		}
		i += sz
	}
	return out
}

func mysqlExecPrefixLen(s string, i int) int {
	n := len(s)
	if i+3 > n || s[i] != '/' || s[i+1] != '*' {
		return 0
	}
	j := i + 2
	if j < n && (s[j] == 'M' || s[j] == 'm') {
		j++
	}
	if j >= n || s[j] != '!' {
		return 0
	}
	j++
	for j < n && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	return j - i
}

func matchPGDollarTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	r, sz := utf8.DecodeRuneInString(s[1:])
	if !(r == '_' || unicode.IsLetter(r)) {
		return "", false
	}
	i := 1 + sz
	for i < len(s) {
		if s[i] == '$' {
			return s[:i+1], true
		}
		nr, nsz := utf8.DecodeRuneInString(s[i:])
		if !(nr == '_' || unicode.IsLetter(nr) || unicode.IsDigit(nr)) {
			return "", false
		}
		i += nsz
	}
	return "", false
}

// checkAlwaysBlockedTxMode rejects unsupported transaction-mode mutations from statement 1 onward
// (even outside an explicit transaction) before sending to the database.
func checkAlwaysBlockedTxMode(dialect dto.EngineType, sqlText string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		head := extractImportWordsLimit(sqlText, dialect, 1)
		if len(head) == 0 {
			return ""
		}
		if head[0].upper == "XA" {
			return "SQL 流式导入不支持 XA 分布式事务语句"
		}
		if head[0].upper == "SET" {
			toks := extractImportWords(sqlText, dialect)
			if isMySQLSetAutocommit(toks) {
				return "SQL 流式导入不支持修改 autocommit (请改用显式 BEGIN / COMMIT 事务控制)"
			}
		}
	case dto.EnginePostgres:
		toks := extractImportWordsLimit(sqlText, dialect, 2)
		if len(toks) >= 2 {
			if toks[0].upper == "PREPARE" && toks[1].upper == "TRANSACTION" {
				return "SQL 流式导入不支持 PostgreSQL 两阶段提交语句 PREPARE TRANSACTION"
			}
			if toks[0].upper == "COMMIT" && toks[1].upper == "PREPARED" {
				return "SQL 流式导入不支持 PostgreSQL 两阶段提交语句 COMMIT PREPARED"
			}
			if toks[0].upper == "ROLLBACK" && toks[1].upper == "PREPARED" {
				return "SQL 流式导入不支持 PostgreSQL 两阶段提交语句 ROLLBACK PREPARED"
			}
		}
	}
	return ""
}

// isMySQLSetAutocommit detects any LHS assignment to autocommit in a MySQL/MariaDB SET statement:
//   - SET autocommit = 0
//   - SET SESSION autocommit = OFF
//   - SET LOCAL autocommit := 0
//   - SET @@autocommit = 0 / SET @@session.autocommit = 0 / SET @@global.autocommit = 0
//   - SET @a = 1, autocommit = 0
// Does NOT false-positive on reading @@autocommit on the RHS (e.g. SET @saved = @@autocommit).
func isMySQLSetAutocommit(toks []importTok) bool {
	expectTarget := true // right after SET or top-level comma
	parenDepth := 0
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if t.upper == "(" {
			parenDepth++
			continue
		}
		if t.upper == ")" {
			if parenDepth > 0 {
				parenDepth--
			}
			continue
		}
		if parenDepth > 0 {
			continue
		}
		if t.upper == "," {
			expectTarget = true
			continue
		}
		if !expectTarget {
			continue
		}
		if t.upper == "SESSION" || t.upper == "LOCAL" || t.upper == "GLOBAL" || t.upper == "PERSIST" || t.upper == "PERSIST_ONLY" {
			continue
		}
		// Match autocommit / @@autocommit / @@session.autocommit / @@local.autocommit / @@global.autocommit
		if t.upper == "AUTOCOMMIT" || t.upper == "@@AUTOCOMMIT" {
			return true
		}
		if (t.upper == "@@SESSION" || t.upper == "@@LOCAL" || t.upper == "@@GLOBAL" || t.upper == "@@PERSIST" || t.upper == "@@PERSIST_ONLY") &&
			i+2 < len(toks) && toks[i+1].upper == "." && toks[i+2].upper == "AUTOCOMMIT" {
			return true
		}
		if t.upper == "=" || t.upper == ":=" {
			expectTarget = false
		}
	}
	return false
}

// checkMySQLDisallowedInExplicitTx enforces pre-dispatch rejection of implicit-commit DDL and
// ambiguous statements while inside an explicit MySQL/MariaDB transaction, while explicitly
// permitting CREATE TEMPORARY TABLE and DROP TEMPORARY TABLE (which do not trigger implicit commit).
func checkMySQLDisallowedInExplicitTx(stmt sqlsplit.Statement) string {
	toks := extractImportWordsLimit(stmt.Text, dto.EngineMySQL, 5)
	if len(toks) == 0 {
		return ""
	}
	first := toks[0].upper

	// Explicitly allow CREATE [OR REPLACE] TEMPORARY TABLE and DROP TEMPORARY TABLE
	// (neither causes an implicit commit in MySQL / MariaDB).
	if (first == "CREATE" || first == "DROP") && len(toks) >= 3 && toks[1].upper == "TEMPORARY" && toks[2].upper == "TABLE" {
		return ""
	}
	if first == "CREATE" && len(toks) >= 5 && toks[1].upper == "OR" && toks[2].upper == "REPLACE" && toks[3].upper == "TEMPORARY" && toks[4].upper == "TABLE" {
		return ""
	}

	switch first {
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE", "DO",
		"SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "VALUES", "TABLE",
		"COMMIT", "ROLLBACK", "SAVEPOINT", "USE":
		return ""
	case "SET":
		if len(toks) >= 2 && toks[1].upper == "PASSWORD" {
			return "MySQL/MariaDB 显式事务内禁止执行会触发隐式提交的语句 (SET PASSWORD)，已于发送前拦截"
		}
		if len(toks) >= 3 && toks[1].upper == "DEFAULT" && toks[2].upper == "ROLE" {
			return "MySQL/MariaDB 显式事务内禁止执行会触发隐式提交的语句 (SET DEFAULT ROLE)，已于发送前拦截"
		}
		return ""
	case "RELEASE":
		if len(toks) >= 2 && toks[1].upper == "SAVEPOINT" {
			return ""
		}
		return fmt.Sprintf("MySQL/MariaDB 显式事务内禁止执行无法确认无隐式提交边界的语句 (%s)", first)
	case "BEGIN", "START":
		return "MySQL/MariaDB 显式事务内禁止嵌套开启新事务 (BEGIN / START TRANSACTION 会触发隐式提交)"
	default:
		return fmt.Sprintf("MySQL/MariaDB 显式事务内禁止执行会触发隐式提交的语句 (%s)，已于发送前拦截", first)
	}
}

// checkOracleDisallowedInOpenTx enforces pre-dispatch rejection of Oracle implicit-commit DDL,
// SET TRANSACTION / SET ROLE, and unrecognized transaction control statements while an uncommitted
// transaction is active, while permitting DML, COMMIT, ROLLBACK, SAVEPOINT, and anonymous PL/SQL
// blocks (needed for large DBMS_LOB inserts).
func checkOracleDisallowedInOpenTx(stmt sqlsplit.Statement) string {
	toks := extractImportWordsLimit(stmt.Text, dto.EngineOracle, 3)
	if len(toks) == 0 {
		return ""
	}
	first := toks[0].upper
	switch first {
	case "INSERT", "UPDATE", "DELETE", "MERGE", "SELECT", "WITH",
		"COMMIT", "ROLLBACK", "SAVEPOINT", "DECLARE", "BEGIN":
		return ""
	case "SET":
		return "Oracle 未提交事务内禁止执行 SET TRANSACTION / SET CONSTRAINTS / SET ROLE 等会话事务控制语句，已于发送前拦截"
	default:
		return fmt.Sprintf("Oracle 未提交事务内禁止执行会触发隐式提交或边界不明的语句 (%s)，已于发送前拦截", first)
	}
}

// cannotExcludePersistentSideEffect reports whether stmt could have caused persistent side effects
// if bytes reached the database wire before an ambiguous transport error.
// Covers all writes, DDL, COMMIT, and queries that may invoke mutating functions (such as
// PostgreSQL SELECT pg_catalog.setval(...)) without maintaining a brittle function blacklist.
func cannotExcludePersistentSideEffect(dialect dto.EngineType, stmt sqlsplit.Statement) bool {
	if dialect == dto.EngineOracle && stmt.Kind == sqlsplit.KindBegin {
		// In Oracle, BEGIN ... END; is an executable PL/SQL block that may mutate data.
		return true
	}
	switch stmt.Kind {
	case sqlsplit.KindRollback, sqlsplit.KindRollbackToSavepoint, sqlsplit.KindBegin, sqlsplit.KindUse:
		return false
	case sqlsplit.KindWrite, sqlsplit.KindDDL, sqlsplit.KindCommit, sqlsplit.KindOther:
		return true
	case sqlsplit.KindQuery:
		head := extractImportWordsLimit(stmt.Text, dialect, 1)
		if len(head) == 0 {
			return true
		}
		switch head[0].upper {
		case "SHOW", "DESCRIBE", "DESC":
			return false
		case "EXPLAIN":
			// EXPLAIN ANALYZE / ANALYSE (PG British spelling alias) executes the underlying statement.
			toks := extractImportWords(stmt.Text, dialect)
			for _, t := range toks[1:] {
				if t.upper == "ANALYZE" || t.upper == "ANALYSE" {
					return true
				}
			}
			return false
		default:
			// SELECT / WITH / VALUES / TABLE may invoke server functions with persistent side effects
			// (e.g. SELECT pg_catalog.setval(...)).
			return true
		}
	case sqlsplit.KindSet:
		// Session-only SET/SAVEPOINT generally cannot persist, except SQLite PRAGMA / unknown SET.
		toks := extractImportWordsLimit(stmt.Text, dialect, 1)
		if len(toks) > 0 && toks[0].upper == "SAVEPOINT" {
			return false
		}
		return true
	default:
		return true
	}
}

// isDefinitiveImportServerOutcome reports whether err proves the database server itself
// rejected or cleanly canceled the statement (as opposed to a transport disconnect, timeout,
// EOF, partial-response drop, or AbortInFlight fallback with unknown completion state).
func isDefinitiveImportServerOutcome(
	dialect dto.EngineType,
	rawErr error,
	appErr *dto.AppError,
	fallbackAborted bool,
) bool {
	if fallbackAborted || rawErr == nil {
		return false
	}
	if errors.Is(rawErr, io.EOF) || errors.Is(rawErr, io.ErrUnexpectedEOF) ||
		errors.Is(rawErr, net.ErrClosed) || errors.Is(rawErr, context.DeadlineExceeded) ||
		errors.Is(rawErr, context.Canceled) {
		return false
	}
	var netErr net.Error
	if errors.As(rawErr, &netErr) {
		return false
	}
	if appErr != nil {
		switch appErr.Code {
		case dto.ErrSessionLost, dto.ErrConnectionFailed, dto.ErrTunnelFailed, dto.ErrCommitOutcomeUnknown:
			return false
		}
	}

	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		var me *mysqldrv.MySQLError
		if errors.As(rawErr, &me) {
			// 1053 (server shutdown), 2006 (gone away), 2013 (lost connection during query) are ambiguous.
			// 1317 (ER_QUERY_INTERRUPTED) and standard SQL errors are definitive server replies.
			if me.Number == 1053 || me.Number == 2006 || me.Number == 2013 {
				return false
			}
			return true
		}
	case dto.EnginePostgres:
		var pe *pgconn.PgError
		if errors.As(rawErr, &pe) {
			if pe.Code == "40003" || strings.HasPrefix(pe.Code, "08") ||
				pe.Code == "57P01" || pe.Code == "57P02" || pe.Code == "57P03" {
				return false
			}
			return true
		}
	case dto.EngineSQLite:
		if appErr != nil {
			if appErr.Code != dto.ErrInternal {
				return true
			}
			if appErr.SQLState == "23000" {
				return true
			}
		}
		var se *moderncsqlite.Error
		if errors.As(rawErr, &se) && (se.Code()&0xFF) == 19 { // SQLITE_CONSTRAINT
			return true
		}
		return false
	case dto.EngineOracle:
		var oe *network.OracleError
		if errors.As(rawErr, &oe) {
			if oe.Bad() || oe.ErrCode == 28 || oe.ErrCode == 1089 ||
				oe.ErrCode == 3113 || oe.ErrCode == 3114 || oe.ErrCode == 3135 ||
				oe.ErrCode == 12570 || oe.ErrCode == 12571 {
				return false
			}
			return true
		}
		if appErr != nil {
			switch appErr.Code {
			case dto.ErrSQLSyntax, dto.ErrInvalidArgument, dto.ErrNotFound, dto.ErrUnsupported,
				dto.ErrReadOnlyDenied, dto.ErrTxAborted, dto.ErrConcurrencyConflict,
				dto.ErrStatementCanceled:
				return true
			}
		}
		return false
	}

	// Support driver/fake and structured *dto.AppError carrying explicit SQLSTATE or definitive error code.
	if appErr != nil {
		if appErr.SQLState != "" {
			if appErr.SQLState == "40003" || strings.HasPrefix(appErr.SQLState, "08") ||
				appErr.SQLState == "57P01" || appErr.SQLState == "57P02" || appErr.SQLState == "57P03" {
				return false
			}
			return true
		}
		switch appErr.Code {
		case dto.ErrSQLSyntax, dto.ErrInvalidArgument, dto.ErrNotFound, dto.ErrUnsupported,
			dto.ErrReadOnlyDenied, dto.ErrTxAborted, dto.ErrConcurrencyConflict, dto.ErrStatementCanceled:
			return true
		}
	}
	return false
}

func engineToSplitDialect(engine dto.EngineType) sqlsplit.Dialect {
	switch engine {
	case dto.EnginePostgres:
		return sqlsplit.DialectPostgres
	case dto.EngineSQLite:
		return sqlsplit.DialectSQLite
	case dto.EngineOracle:
		return sqlsplit.DialectOracle
	default:
		return sqlsplit.DialectMySQL
	}
}

func truncateSQLPreview(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	var sb strings.Builder
	count := 0
	for _, r := range trimmed {
		if count >= maxRunes {
			break
		}
		sb.WriteRune(r)
		count++
	}
	sb.WriteString("...")
	return sb.String()
}

// BoundedSQLPreview holds bounded preview text and file-identity metadata captured on one open handle.
type BoundedSQLPreview struct {
	PreviewText    string
	FileSizeBytes  int64
	FileModTimeNs  string
	FileHeadSHA256 string
	Truncated      bool
}

// ReadBoundedSQLPreview opens path as a regular file (never blocking on FIFOs), captures file
// identity (size, modTimeNs, SHA-256 of the first 64 KiB), and reads up to maxBytes / maxLines
// (stripping leading UTF-8 BOM) without loading the whole file into memory.
func ReadBoundedSQLPreview(path string, maxBytes, maxLines int) (BoundedSQLPreview, error) {
	if maxBytes <= 0 {
		maxBytes = PreviewMaxBytes
	}
	if maxLines <= 0 {
		maxLines = PreviewMaxLines
	}
	f, st, err := openRegularSQLFile(path)
	if err != nil {
		return BoundedSQLPreview{}, err
	}
	defer func() { _ = f.Close() }()

	out := BoundedSQLPreview{
		FileSizeBytes: st.Size(),
		FileModTimeNs: strconv.FormatInt(st.ModTime().UnixNano(), 10),
	}

	readCap := importFileHeadHashBytes
	if maxBytes+4 > readCap {
		readCap = maxBytes + 4
	}
	buf := make([]byte, readCap)
	n, readErr := io.ReadFull(f, buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return BoundedSQLPreview{}, dto.NewAppError(dto.ErrInternal, "读取 SQL 文件预览失败", readErr.Error())
	}
	raw := buf[:n]
	hashLen := n
	if hashLen > importFileHeadHashBytes {
		hashLen = importFileHeadHashBytes
	}
	sum := sha256.Sum256(raw[:hashLen])
	out.FileHeadSHA256 = hex.EncodeToString(sum[:])

	data := raw
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	if len(data) > maxBytes {
		data = trimTrailingIncompleteUTF8(data[:maxBytes])
		out.Truncated = true
	} else if out.FileSizeBytes > int64(n) {
		out.Truncated = true
	}

	text := strings.ToValidUTF8(string(data), "\uFFFD")
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		out.Truncated = true
	}
	out.PreviewText = strings.Join(lines, "\n")
	return out, nil
}

func hashOpenedFileHead(f *os.File) (string, error) {
	buf := make([]byte, importFileHeadHashBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
		return "", seekErr
	}
	sum := sha256.Sum256(buf[:n])
	return hex.EncodeToString(sum[:]), nil
}

func trimTrailingIncompleteUTF8(b []byte) []byte {
	// Trim only up to 3 trailing bytes belonging to an incomplete UTF-8 sequence split at the cut.
	for trim := 0; trim < 4 && len(b) > 0; trim++ {
		lastStart := len(b) - 1
		for step := 0; step < 3 && lastStart > 0 && (b[lastStart]&0xC0) == 0x80; step++ {
			lastStart--
		}
		r, sz := utf8.DecodeRune(b[lastStart:])
		if r == utf8.RuneError && sz == 1 && !utf8.FullRune(b[lastStart:]) {
			b = b[:lastStart]
			continue
		}
		break
	}
	return b
}
