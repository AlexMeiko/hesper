package oracle

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"strings"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

var (
	_ driver.InFlightAborter   = (*Conn)(nil)
	_ driver.TxStateInspector  = (*Conn)(nil)
	_ driver.SQLImportExecutor = (*Conn)(nil)
)

type oracleImportStmtKind uint8

const (
	importKindDMLOrPLSQL oracleImportStmtKind = iota
	importKindCommit
	importKindRollback
	importKindTxControl
	importKindDDL
	importKindReadQuery
	importKindSessionExec
)

func classifyOracleImportStmt(sqlText string) oracleImportStmtKind {
	kind, firstWord, mutates := sqlsplit.Classify(sqlText, sqlsplit.DialectOracle)
	switch kind {
	case sqlsplit.KindCommit:
		return importKindCommit
	case sqlsplit.KindRollback:
		return importKindRollback
	case sqlsplit.KindRollbackToSavepoint:
		return importKindTxControl
	case sqlsplit.KindSet:
		// SET TRANSACTION / SET CONSTRAINT[S] bind to the transaction; SET ROLE is session-level.
		if sqlsplit.HasTopLevelKeyword(sqlText, sqlsplit.DialectOracle, "ROLE") &&
			!sqlsplit.HasTopLevelKeyword(sqlText, sqlsplit.DialectOracle, "TRANSACTION") &&
			!sqlsplit.HasTopLevelKeyword(sqlText, sqlsplit.DialectOracle, "CONSTRAINT") &&
			!sqlsplit.HasTopLevelKeyword(sqlText, sqlsplit.DialectOracle, "CONSTRAINTS") {
			return importKindSessionExec
		}
		return importKindTxControl
	case sqlsplit.KindDDL:
		// LOCK TABLE acquires row/table locks within the active transaction and does NOT implicitly commit.
		if firstWord == "LOCK" {
			return importKindDMLOrPLSQL
		}
		return importKindDDL
	case sqlsplit.KindQuery:
		if !mutates {
			return importKindReadQuery
		}
		return importKindDMLOrPLSQL
	}

	switch firstWord {
	case "SAVEPOINT":
		return importKindTxControl
	case "COMMENT", "PURGE", "FLASHBACK", "AUDIT", "NOAUDIT", "ASSOCIATE", "DISASSOCIATE":
		return importKindDDL
	default:
		return importKindDMLOrPLSQL
	}
}

func isSimpleOracleCommitOrRollback(sqlText string, verb string) bool {
	// Check whether stmt is plain "COMMIT", "COMMIT WORK", "ROLLBACK", or "ROLLBACK WORK".
	stmts := sqlsplit.Split(sqlText, sqlsplit.DialectOracle)
	if len(stmts) != 1 {
		return false
	}
	fields := strings.Fields(strings.ToUpper(stmts[0].Text))
	if len(fields) == 1 && fields[0] == verb {
		return true
	}
	if len(fields) == 2 && fields[0] == verb && fields[1] == "WORK" {
		return true
	}
	return false
}

// InspectTxState implements driver.TxStateInspector using Oracle's authoritative
// SYS.DBMS_TRANSACTION.LOCAL_TRANSACTION_ID function. When a lazy importTx wrapper holds
// no server-side transaction ID and was not explicitly opened via SAVEPOINT / SET TRANSACTION
// (for example, a single DML that failed or a PL/SQL block that committed internally),
// the empty Go sql.Tx wrapper is cleaned up and ConnTxIdle is returned.
func (c *Conn) InspectTxState(ctx context.Context) (driver.ConnTxState, error) {
	state := driver.ConnTxUnknown
	err := c.use(ctx, func(physCtx context.Context) error {
		var q interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		} = c.session
		if c.importTx != nil {
			q = c.importTx
		} else if c.exportTx != nil {
			q = c.exportTx
		}

		var txID sql.NullString
		if scanErr := q.QueryRowContext(physCtx, "SELECT SYS.DBMS_TRANSACTION.LOCAL_TRANSACTION_ID FROM SYS.DUAL").Scan(&txID); scanErr != nil {
			return scanErr
		}
		if txID.Valid && strings.TrimSpace(txID.String) != "" {
			state = driver.ConnTxInTx
			return nil
		}
		if c.importTx != nil {
			if c.importTxExplicit {
				state = driver.ConnTxInTx
				return nil
			}
			tx := c.importTx
			c.importTx = nil
			c.importTxDirty = false
			if rbErr := c.rollbackReadOnlyTx(tx); rbErr != nil {
				return rbErr
			}
			state = driver.ConnTxIdle
			return nil
		}
		if c.exportTx != nil {
			state = driver.ConnTxInTx
			return nil
		}
		state = driver.ConnTxIdle
		return nil
	})
	if err != nil {
		return driver.ConnTxUnknown, err
	}
	return state, nil
}

// ExecImportStmt implements driver.SQLImportExecutor strictly for OperationLease SQL imports.
// Conn.Exec remains 100% fail-closed for free-form SQL Editor usage.
//
// Transaction semantics:
//   - Rejects read-only connections with ErrReadOnlyDenied BEFORE touching the wire.
//   - Lazily opens c.importTx (go-ora autoCommit=false, zero wire bytes) before DML, PL/SQL,
//     SAVEPOINT, ROLLBACK TO, or SET TRANSACTION so statements never silently auto-commit.
//   - Dispatches DDL on c.session only when no dirty/explicit importTx is open (failing closed
//     with ErrUnsupported otherwise).
//   - Resets the wire tracker immediately before dispatching the target statement and never
//     resets it on error so Conn.WriteSent() preserves honest outcome-unknown arbitration.
func (c *Conn) ExecImportStmt(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if c.readOnly {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读保护模式，已拒绝执行 Oracle SQL 导入语句", "read_only_connection")
	}
	if len(stmt.Args) > 0 {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrUnsupported, "Oracle SQL 导入路径仅支持无绑定参数的静态 SQL 语句", "")
	}
	sqlText := strings.TrimSpace(stmt.SQL)
	if sqlText == "" {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrInvalidArgument, "SQL 语句不能为空", "")
	}

	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return driver.ExecFact{}, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(ctx.Err())
	}
	if c.closed.Load() {
		return driver.ExecFact{}, classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(err)
	}
	if c.exportTx != nil {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrUnsupported, "当前连接存在活跃的导出快照事务，无法执行导入语句", "")
	}

	stmtKind := classifyOracleImportStmt(sqlText)
	if stmtKind == importKindDDL && c.importTx != nil && (c.importTxDirty || c.importTxExplicit) {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrUnsupported, "Oracle 存在未提交事务，已阻止会触发隐式提交的 DDL 语句执行", "")
	}

	var fact driver.ExecFact
	err := c.withInterrupt(ctx, func() error {
		physCtx := context.WithoutCancel(ctx)
		switch stmtKind {
		case importKindCommit:
			if c.importTx != nil {
				tx := c.importTx
				c.importTx = nil
				c.importTxExplicit = false
				c.importTxDirty = false
				if isSimpleOracleCommitOrRollback(sqlText, "COMMIT") {
					c.ResetWireTracker()
					return tx.Commit()
				}
				c.ResetWireTracker()
				if _, execErr := tx.ExecContext(physCtx, sqlText); execErr != nil {
					_ = tx.Rollback()
					return execErr
				}
				// Oracle already committed; finish Go sql.Tx pin and restore go-ora autoCommit=true.
				_ = tx.Rollback()
				return nil
			}
			c.ResetWireTracker()
			_, execErr := c.session.ExecContext(physCtx, sqlText)
			return execErr

		case importKindRollback:
			if c.importTx != nil {
				tx := c.importTx
				c.importTx = nil
				c.importTxExplicit = false
				c.importTxDirty = false
				if isSimpleOracleCommitOrRollback(sqlText, "ROLLBACK") {
					c.ResetWireTracker()
					return tx.Rollback()
				}
				c.ResetWireTracker()
				if _, execErr := tx.ExecContext(physCtx, sqlText); execErr != nil {
					_ = tx.Rollback()
					return execErr
				}
				_ = tx.Rollback()
				return nil
			}
			c.ResetWireTracker()
			_, execErr := c.session.ExecContext(physCtx, sqlText)
			return execErr

		case importKindDDL:
			if c.importTx != nil {
				tx := c.importTx
				c.importTx = nil
				c.importTxExplicit = false
				c.importTxDirty = false
				if rbErr := c.rollbackReadOnlyTx(tx); rbErr != nil {
					return rbErr
				}
			}
			c.ResetWireTracker()
			res, execErr := c.session.ExecContext(physCtx, sqlText)
			if execErr != nil {
				return execErr
			}
			if res != nil {
				if n, rErr := res.RowsAffected(); rErr == nil {
					fact.AffectedRows = n
				}
			}
			return nil

		case importKindReadQuery:
			var rows *sql.Rows
			var qErr error
			c.ResetWireTracker()
			if c.importTx != nil {
				rows, qErr = c.importTx.QueryContext(physCtx, sqlText)
			} else {
				rows, qErr = c.session.QueryContext(physCtx, sqlText)
			}
			if qErr != nil {
				return qErr
			}
			for rows.Next() {
			}
			rErr := rows.Err()
			cErr := rows.Close()
			if rErr != nil {
				return rErr
			}
			return cErr

		case importKindSessionExec:
			c.ResetWireTracker()
			var execErr error
			if c.importTx != nil {
				_, execErr = c.importTx.ExecContext(physCtx, sqlText)
			} else {
				_, execErr = c.session.ExecContext(physCtx, sqlText)
			}
			return execErr

		case importKindTxControl:
			if c.importTx == nil {
				tx, beginErr := c.session.BeginTx(physCtx, nil)
				if beginErr != nil {
					return beginErr
				}
				c.importTx = tx
			}
			c.ResetWireTracker()
			if _, execErr := c.importTx.ExecContext(physCtx, sqlText); execErr != nil {
				return execErr
			}
			c.importTxExplicit = true
			return nil

		default: // importKindDMLOrPLSQL
			if c.importTx == nil {
				tx, beginErr := c.session.BeginTx(physCtx, nil)
				if beginErr != nil {
					return beginErr
				}
				c.importTx = tx
			}
			c.ResetWireTracker()
			res, execErr := c.importTx.ExecContext(physCtx, sqlText)
			if execErr != nil {
				return execErr
			}
			c.importTxDirty = true
			if res != nil {
				if n, rErr := res.RowsAffected(); rErr == nil {
					fact.AffectedRows = n
				}
			}
			return nil
		}
	})

	if err != nil {
		appErr := classify(err, false)
		if c.closed.Load() || appErr.Code == dto.ErrSessionLost {
			c.AbortInFlight()
			if c.importTx != nil {
				// Release database/sql's internal conn pin on the closed wire so Close() never hangs.
				_ = c.importTx.Rollback()
				c.importTx = nil
				c.importTxExplicit = false
				c.importTxDirty = false
			}
			if c.closed.Load() && appErr.Code != dto.ErrSessionLost && appErr.Code != dto.ErrStatementCanceled {
				return driver.ExecFact{}, classify(net.ErrClosed, false)
			}
		}
		return driver.ExecFact{}, appErr
	}
	return fact, nil
}

// RollbackImportTx implements driver.SQLImportExecutor to cleanly roll back an active
// Oracle import transaction when stopping on error or cancellation.
func (c *Conn) RollbackImportTx(ctx context.Context) error {
	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(ctx.Err())
	}
	if c.closed.Load() {
		if c.importTx != nil {
			_ = c.importTx.Rollback()
			c.importTx = nil
			c.importTxExplicit = false
			c.importTxDirty = false
		}
		return classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(err)
	}
	if c.importTx == nil {
		return nil
	}
	tx := c.importTx
	c.importTx = nil
	c.importTxExplicit = false
	c.importTxDirty = false

	err := c.withInterrupt(ctx, func() error {
		return tx.Rollback()
	})
	if err != nil && !errors.Is(err, sql.ErrTxDone) {
		c.AbortInFlight()
		return classify(err, false)
	}
	return nil
}
