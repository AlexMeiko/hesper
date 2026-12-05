package oracle

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sijms/go-ora/v3/network"
	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var (
	_ driver.OracleDataImporter = (*Conn)(nil)
	_ driver.OracleDataImportTx = (*oracleDataImportTx)(nil)
)

type oracleImportColKind uint8

const (
	oracleImportColGeneric oracleImportColKind = iota
	oracleImportColNumber
	oracleImportColBinaryFloat
	oracleImportColString
	oracleImportColClob
	oracleImportColNClob
	oracleImportColRaw
	oracleImportColBlob
	oracleImportColBool
	oracleImportColDate
	oracleImportColTimestamp
	oracleImportColTimestampTZ
	oracleImportColTimestampLTZ
)

type preparedOracleImportCol struct {
	name       string
	quotedName string
	kind       oracleImportColKind
}

func classifyOracleImportColKind(dataType string) oracleImportColKind {
	upper := strings.ToUpper(strings.TrimSpace(dataType))
	if upper == "" {
		return oracleImportColGeneric
	}
	// Strip precision/scale suffixes like NUMBER(38,10), VARCHAR2(100 CHAR), TIMESTAMP(6) WITH TIME ZONE.
	if strings.HasPrefix(upper, "TIMESTAMP") {
		if strings.Contains(upper, "WITH LOCAL TIME ZONE") {
			return oracleImportColTimestampLTZ
		}
		if strings.Contains(upper, "WITH TIME ZONE") {
			return oracleImportColTimestampTZ
		}
		return oracleImportColTimestamp
	}
	base := upper
	if idx := strings.IndexByte(base, '('); idx >= 0 {
		base = strings.TrimSpace(base[:idx])
	}
	switch base {
	case "NUMBER", "FLOAT", "INTEGER", "INT", "SMALLINT", "DECIMAL", "DEC", "NUMERIC", "DOUBLE PRECISION", "REAL":
		return oracleImportColNumber
	case "BINARY_FLOAT", "BINARY_DOUBLE":
		return oracleImportColBinaryFloat
	case "VARCHAR2", "NVARCHAR2", "VARCHAR", "CHAR", "NCHAR", "CHARACTER", "JSON":
		return oracleImportColString
	case "CLOB":
		return oracleImportColClob
	case "NCLOB":
		return oracleImportColNClob
	case "RAW":
		return oracleImportColRaw
	case "BLOB":
		return oracleImportColBlob
	case "BOOLEAN", "BOOL":
		return oracleImportColBool
	case "DATE":
		return oracleImportColDate
	default:
		return oracleImportColGeneric
	}
}

// BeginDataImport implements driver.OracleDataImporter strictly for OperationLease streaming
// CSV/JSON data imports. Conn.Exec remains 100% untouched and fail-closed for SQL Editor usage.
//
// Safety guarantees:
//   - Fails closed with ErrReadOnlyDenied BEFORE touching the wire if clientReadOnly || c.readOnly.
//   - Validates route, schema/table/column identifiers BEFORE acquiring the session slot.
//   - Opens an explicit Oracle transaction and acquires
//     LOCK TABLE "OWNER"."TABLE" IN ROW SHARE MODE NOWAIT before any DML is executed.
//   - Rolls back and releases c.active cleanly on any setup/lock error (including ORA-00054).
func (c *Conn) BeginDataImport(
	ctx context.Context,
	target driver.OracleDataImportTarget,
	clientReadOnly bool,
) (driver.OracleDataImportTx, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if clientReadOnly || c.readOnly {
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读保护模式，已拒绝开启 Oracle 数据导入事务", "read_only_connection")
	}
	if err := c.checkRoute(target.Database); err != nil {
		c.ResetWireTracker()
		return nil, err
	}
	if strings.TrimSpace(target.Table) == "" {
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入目标表名不能为空", "")
	}
	if len(target.Columns) == 0 {
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入目标列列表不能为空", "")
	}

	owner := target.Schema
	if owner == "" {
		owner = c.currentSchema()
	}
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		c.ResetWireTracker()
		return nil, err
	}
	qTable, err := quoteOracleIdent(target.Table)
	if err != nil {
		c.ResetWireTracker()
		return nil, err
	}

	preparedCols := make([]preparedOracleImportCol, len(target.Columns))
	quotedColList := make([]string, len(target.Columns))
	seenCols := make(map[string]struct{}, len(target.Columns))
	for i, col := range target.Columns {
		if strings.TrimSpace(col.Name) == "" {
			c.ResetWireTracker()
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入目标列名不能为空", "")
		}
		if _, dup := seenCols[col.Name]; dup {
			c.ResetWireTracker()
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 导入目标列 %q 重复", col.Name), "")
		}
		seenCols[col.Name] = struct{}{}
		qCol, qErr := quoteOracleIdent(col.Name)
		if qErr != nil {
			c.ResetWireTracker()
			return nil, qErr
		}
		preparedCols[i] = preparedOracleImportCol{
			name:       col.Name,
			quotedName: qCol,
			kind:       classifyOracleImportColKind(col.DataType),
		}
		quotedColList[i] = qCol
	}

	select {
	case c.active <- struct{}{}:
	case <-ctx.Done():
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 数据导入尚未发出", "").WithCause(ctx.Err())
	}
	if c.closed.Load() {
		<-c.active
		c.ResetWireTracker()
		return nil, classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		<-c.active
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 数据导入尚未发出", "").WithCause(err)
	}
	if c.exportTx != nil {
		<-c.active
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 连接存在活跃的导出快照事务，无法开启数据导入事务", "")
	}
	if c.importTx != nil {
		<-c.active
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 连接已存在未结束的 SQL 导入事务，无法开启数据导入事务", "")
	}

	qualifiedTable := qOwner + "." + qTable
	lockSQL := "LOCK TABLE " + qualifiedTable + " IN ROW SHARE MODE NOWAIT"
	insertPrefix := "INSERT INTO " + qualifiedTable + " (" + strings.Join(quotedColList, ", ") + ") VALUES ("

	physicalCtx := context.WithoutCancel(ctx)
	var tx *sql.Tx

	setupErr := c.withInterrupt(ctx, func() error {
		var beginErr error
		tx, beginErr = c.session.BeginTx(physicalCtx, nil)
		if beginErr != nil {
			return beginErr
		}
		c.ResetWireTracker()
		_, lockErr := tx.ExecContext(physicalCtx, lockSQL)
		return lockErr
	})

	if setupErr != nil {
		appErr := classify(setupErr, false)
		if tx != nil {
			if !c.closed.Load() {
				rbCtx, rbCancel := context.WithTimeout(context.Background(), oracleRollbackCleanupTimeout)
				rbErr := c.withInterrupt(rbCtx, func() error { return tx.Rollback() })
				rbCancel()
				if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
					c.AbortInFlight()
				}
			} else {
				_ = tx.Rollback()
			}
		}
		if ctx.Err() != nil || appErr.Code == dto.ErrSessionLost {
			c.AbortInFlight()
		}
		<-c.active
		if c.closed.Load() && appErr.Code != dto.ErrSessionLost && appErr.Code != dto.ErrStatementCanceled && ctx.Err() != nil {
			return nil, classify(ctx.Err(), false)
		}
		return nil, appErr
	}

	return &oracleDataImportTx{
		conn:         c,
		tx:           tx,
		insertPrefix: insertPrefix,
		columns:      preparedCols,
	}, nil
}

// oracleDataImportTx owns one locked Oracle data import transaction and holds c.active
// until Commit or Rollback finishes.
type oracleDataImportTx struct {
	conn            *Conn
	tx              *sql.Tx
	insertPrefix    string
	columns         []preparedOracleImportCol
	done            bool
	commitAttempted bool
	releaseOnce     sync.Once
}

func (t *oracleDataImportTx) releaseActive() {
	t.releaseOnce.Do(func() {
		<-t.conn.active
	})
}

// InsertRow executes one parameterized INSERT INTO "OWNER"."TABLE" (...) VALUES (:1, :2, ...)
// inside the locked Oracle import transaction.
func (t *oracleDataImportTx) InsertRow(ctx context.Context, values []any) error {
	if t.done || t.commitAttempted {
		return dto.NewAppError(dto.ErrTxAborted, "Oracle 导入事务已结束，无法继续写入行数据", "")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		t.conn.ResetWireTracker()
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle 写入语句尚未发出", "").WithCause(err)
	}
	if t.conn.closed.Load() {
		t.conn.ResetWireTracker()
		return classify(net.ErrClosed, false)
	}

	sqlText, boundArgs, err := buildOracleDataInsertStmt(t.insertPrefix, t.columns, values)
	if err != nil {
		t.conn.ResetWireTracker()
		return err
	}

	physicalCtx := context.WithoutCancel(ctx)
	execErr := t.conn.withInterrupt(ctx, func() error {
		t.conn.ResetWireTracker()
		_, err := t.tx.ExecContext(physicalCtx, sqlText, boundArgs...)
		return err
	})
	if execErr != nil {
		// Never reset wire tracker on error so Conn.WriteSent() preserves honest outcome-unknown detection.
		appErr := classifyOracleDataImportError(execErr)
		if appErr.Code == dto.ErrSessionLost || ctx.Err() != nil {
			t.conn.AbortInFlight()
		}
		return appErr
	}
	return nil
}

// InsertRows sequentially inserts rows inside the locked Oracle transaction, stopping on the
// first error and returning (rowsInsertedBeforeError, failedRowIndex, err).
func (t *oracleDataImportTx) InsertRows(ctx context.Context, rows [][]any) (int64, int, error) {
	if len(rows) == 0 {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				t.conn.ResetWireTracker()
				return 0, 0, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 写入语句尚未发出", "").WithCause(err)
			}
		}
		return 0, -1, nil
	}
	for i, row := range rows {
		if err := t.InsertRow(ctx, row); err != nil {
			return int64(i), i, err
		}
	}
	return int64(len(rows)), -1, nil
}

// Rollback rolls back the active Oracle data import transaction and releases c.active.
// Even when ctx is already canceled, Rollback finishes the underlying transaction using a
// bounded cleanup context (falling back to AbortInFlight on timeout/failure) so c.active
// is always released and Conn.Close() can never deadlock.
func (t *oracleDataImportTx) Rollback(ctx context.Context) error {
	if t.done {
		return nil
	}
	if t.conn.closed.Load() {
		// Finish the sql.Tx even when ctx is already canceled so database/sql releases its
		// conn pin and c.active is never leaked after AbortInFlight().
		_ = t.tx.Rollback()
		t.done = true
		t.releaseActive()
		return nil
	}
	rbCtx := ctx
	var rbCancel context.CancelFunc
	if rbCtx == nil || rbCtx.Err() != nil {
		rbCtx, rbCancel = context.WithTimeout(context.Background(), oracleRollbackCleanupTimeout)
		defer rbCancel()
	}

	err := t.conn.withInterrupt(rbCtx, func() error {
		return t.tx.Rollback()
	})
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		t.done = true
		t.releaseActive()
		return nil
	}

	t.conn.AbortInFlight()
	_ = t.tx.Rollback()
	t.done = true
	t.releaseActive()
	return classify(err, false)
}

// Commit commits the active Oracle data import transaction using strict whitelist-based
// tri-state classification (Committed / NotCommitted / Unknown) backed by WriteSent().
func (t *oracleDataImportTx) Commit(ctx context.Context) driver.CommitResult {
	if t.done || t.commitAttempted {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrTxAborted, "Oracle 导入事务已结束，无法重复提交", ""),
		}
	}
	t.commitAttempted = true
	if ctx == nil {
		ctx = context.Background()
	}

	rollbackCleanup := func() error {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), oracleRollbackCleanupTimeout)
		rbErr := t.Rollback(rbCtx)
		rbCancel()
		return rbErr
	}

	if ctx.Err() != nil {
		rbErr := rollbackCleanup()
		appErr := dto.NewAppError(dto.ErrStatementCanceled, "提交操作在发送前已取消，事务已回滚", "").WithCause(ctx.Err())
		if rbErr != nil {
			appErr.Detail = "cleanup rollback failed"
		}
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     appErr,
		}
	}

	if t.conn.closed.Load() {
		_ = t.tx.Rollback()
		t.done = true
		t.releaseActive()
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     classify(net.ErrClosed, false),
		}
	}

	t.conn.ResetWireTracker()
	commitDone := make(chan struct{})
	stopCommitWatch := context.AfterFunc(ctx, func() {
		t.conn.AbortInFlight()
		close(commitDone)
	})
	err := t.tx.Commit()
	if !stopCommitWatch() {
		<-commitDone
	}
	writeSent := t.conn.WriteSent()

	if errors.Is(err, sql.ErrTxDone) {
		t.done = true
		t.releaseActive()
		return ClassifyOracleCommitError(err, false)
	}

	if err != nil && !writeSent {
		rbErr := rollbackCleanup()
		res := ClassifyOracleCommitError(err, false)
		if rbErr != nil && res.Err != nil && res.Err.Detail == "" {
			res.Err.Detail = "cleanup rollback failed"
		}
		return res
	}

	res := ClassifyOracleCommitError(err, writeSent)
	if res.Outcome == driver.CommitOutcomeUnknown || (res.Err != nil && res.Err.Code == dto.ErrSessionLost) {
		t.conn.AbortInFlight()
	}
	t.done = true
	t.releaseActive()
	return res
}

func classifyOracleDataImportError(err error) *dto.AppError {
	var dbErr *network.OracleError
	if errors.As(err, &dbErr) {
		switch dbErr.ErrCode {
		case 1465: // ORA-01465: invalid hex number
			return dto.NewAppError(dto.ErrInvalidArgument, "十六进制二进制数据格式无效，写入已被 Oracle 拒绝", fmt.Sprintf("ORA-%05d", dbErr.ErrCode))
		case 1722: // ORA-01722: invalid number
			return dto.NewAppError(dto.ErrInvalidArgument, "数值格式无效，写入已被 Oracle 拒绝", fmt.Sprintf("ORA-%05d", dbErr.ErrCode))
		}
		if dbErr.ErrCode >= 1800 && dbErr.ErrCode <= 1899 {
			return dto.NewAppError(dto.ErrInvalidArgument, "日期或时间戳格式无效，写入已被 Oracle 拒绝", fmt.Sprintf("ORA-%05d", dbErr.ErrCode))
		}
	}
	return classify(err, false)
}

// buildOracleDataInsertStmt constructs one sequential parameterized INSERT statement
// (using :1, :2, ... placeholders and hardcoded NLS-independent Oracle conversion expressions
// where needed) and encodes all bind parameters losslessly before any wire I/O occurs.
func buildOracleDataInsertStmt(
	insertPrefix string,
	cols []preparedOracleImportCol,
	values []any,
) (string, []any, error) {
	if len(values) != len(cols) {
		return "", nil, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("导入行列数 (%d) 与目标列数 (%d) 不匹配", len(values), len(cols)),
			"",
		)
	}

	var b strings.Builder
	b.WriteString(insertPrefix)
	args := make([]any, 0, len(cols))
	paramIdx := 0
	allocPh := func() string {
		paramIdx++
		return ":" + strconv.Itoa(paramIdx)
	}

	for i, col := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		expr, colArgs, err := encodeOracleImportCell(col, values[i], allocPh)
		if err != nil {
			return "", nil, err
		}
		b.WriteString(expr)
		args = append(args, colArgs...)
	}
	b.WriteByte(')')
	return b.String(), args, nil
}

func encodeOracleImportCell(
	col preparedOracleImportCol,
	raw any,
	allocPh func() string,
) (string, []any, error) {
	if raw == nil {
		return allocPh(), []any{nil}, nil
	}

	// Typed nil byte slice maps cleanly to SQL NULL.
	if b, ok := raw.([]byte); ok && b == nil {
		return allocPh(), []any{nil}, nil
	}

	// Explicit OracleNumberParam always encodes directly to lossless binary oraTypes.Number.
	if numParam, ok := raw.(driver.OracleNumberParam); ok {
		num, err := encodeOracleNumberLiteral(string(numParam))
		if err != nil {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 参数格式无效或超出精度范围", col.name), err.Error())
		}
		return allocPh(), []any{num}, nil
	}

	switch col.kind {
	case oracleImportColNumber:
		return encodeOracleNumberCell(col.name, raw, allocPh)
	case oracleImportColBinaryFloat:
		return encodeOracleBinaryFloatCell(col.name, raw, allocPh)
	case oracleImportColBool:
		return encodeOracleBoolCell(col.name, raw, allocPh)
	case oracleImportColDate:
		return encodeOracleDateCell(col.name, raw, allocPh)
	case oracleImportColTimestamp:
		return encodeOracleTimestampCell(col.name, raw, allocPh)
	case oracleImportColTimestampTZ:
		return encodeOracleTimestampTZCell(col.name, raw, allocPh, true)
	case oracleImportColTimestampLTZ:
		return encodeOracleTimestampTZCell(col.name, raw, allocPh, false)
	case oracleImportColRaw:
		return encodeOracleRawCell(col.name, raw, allocPh)
	case oracleImportColBlob:
		return encodeOracleBlobCell(col.name, raw, allocPh)
	case oracleImportColClob:
		return encodeOracleClobCell(col.name, raw, false, allocPh)
	case oracleImportColNClob:
		return encodeOracleClobCell(col.name, raw, true, allocPh)
	case oracleImportColString:
		return encodeOracleStringCell(raw, allocPh)
	default:
		return encodeOracleGenericCell(col.name, raw, allocPh)
	}
}

func encodeOracleNumberCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	var lit string
	switch v := raw.(type) {
	case json.Number:
		lit = string(v)
	case string:
		lit = strings.TrimSpace(v)
		if lit == "" {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 不能为空字符串，如需写入空值请映射为 NULL", colName), "")
		}
	case int:
		lit = strconv.Itoa(v)
	case int8:
		lit = strconv.FormatInt(int64(v), 10)
	case int16:
		lit = strconv.FormatInt(int64(v), 10)
	case int32:
		lit = strconv.FormatInt(int64(v), 10)
	case int64:
		lit = strconv.FormatInt(v, 10)
	case uint:
		lit = strconv.FormatUint(uint64(v), 10)
	case uint8:
		lit = strconv.FormatUint(uint64(v), 10)
	case uint16:
		lit = strconv.FormatUint(uint64(v), 10)
	case uint32:
		lit = strconv.FormatUint(uint64(v), 10)
	case uint64:
		lit = strconv.FormatUint(v, 10)
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle NUMBER 列 %s 不支持 NaN 或 Infinity", colName), "")
		}
		lit = strconv.FormatFloat(f, 'g', -1, 32)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle NUMBER 列 %s 不支持 NaN 或 Infinity", colName), "")
		}
		lit = strconv.FormatFloat(v, 'g', -1, 64)
	case oraTypes.Number:
		return allocPh(), []any{v}, nil
	default:
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 不支持的值类型 %T", colName, raw), "")
	}

	num, err := encodeOracleNumberLiteral(lit)
	if err != nil {
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 的值 %q 格式无效或超出精度范围", colName, lit), err.Error())
	}
	return allocPh(), []any{num}, nil
}

func encodeOracleBinaryFloatCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	switch v := raw.(type) {
	case float32:
		return allocPh(), []any{float64(v)}, nil
	case float64:
		return allocPh(), []any{v}, nil
	case int:
		return allocPh(), []any{float64(v)}, nil
	case int64:
		return allocPh(), []any{float64(v)}, nil
	case uint64:
		return allocPh(), []any{float64(v)}, nil
	case json.Number:
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 浮点列 %s 的值 %q 无效", colName, string(v)), err.Error())
		}
		return allocPh(), []any{f}, nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 浮点列 %s 不能为空字符串，如需写入空值请映射为 NULL", colName), "")
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 浮点列 %s 的值 %q 无效", colName, v), err.Error())
		}
		return allocPh(), []any{f}, nil
	default:
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 浮点列 %s 不支持的值类型 %T", colName, raw), "")
	}
}

func encodeOracleBoolCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	switch v := raw.(type) {
	case bool:
		return allocPh(), []any{v}, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "t", "1", "yes":
			return allocPh(), []any{true}, nil
		case "false", "f", "0", "no":
			return allocPh(), []any{false}, nil
		default:
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle BOOLEAN 列 %s 的值 %q 无效 (需要 true/false)", colName, v), "")
		}
	case json.Number:
		switch string(v) {
		case "1":
			return allocPh(), []any{true}, nil
		case "0":
			return allocPh(), []any{false}, nil
		default:
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle BOOLEAN 列 %s 的值 %q 无效", colName, string(v)), "")
		}
	case int:
		if v == 1 {
			return allocPh(), []any{true}, nil
		}
		if v == 0 {
			return allocPh(), []any{false}, nil
		}
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle BOOLEAN 列 %s 的值 %d 无效", colName, v), "")
	case int64:
		if v == 1 {
			return allocPh(), []any{true}, nil
		}
		if v == 0 {
			return allocPh(), []any{false}, nil
		}
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle BOOLEAN 列 %s 的值 %d 无效", colName, v), "")
	default:
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle BOOLEAN 列 %s 不支持的值类型 %T", colName, raw), "")
	}
}

func decodeOracleBinaryInput(colName string, raw any) ([]byte, error) {
	switch v := raw.(type) {
	case []byte:
		return v, nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return []byte{}, nil
		}
		hexStr := s
		if strings.HasPrefix(hexStr, "0x") || strings.HasPrefix(hexStr, "0X") ||
			strings.HasPrefix(hexStr, `\x`) || strings.HasPrefix(hexStr, `\X`) {
			hexStr = hexStr[2:]
		}
		if len(hexStr)%2 != 0 {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 二进制列 %s 的十六进制长度必须为偶数", colName), "")
		}
		b, err := hex.DecodeString(hexStr)
		if err != nil {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 二进制列 %s 的十六进制值无效", colName), err.Error())
		}
		return b, nil
	default:
		return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 二进制列 %s 不支持的值类型 %T", colName, raw), "")
	}
}

func encodeOracleRawCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	b, err := decodeOracleBinaryInput(colName, raw)
	if err != nil {
		return "", nil, err
	}
	if len(b) == 0 {
		// Oracle RAW treats empty byte slice as NULL.
		return allocPh(), []any{nil}, nil
	}
	return allocPh(), []any{b}, nil
}

func encodeOracleBlobCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	b, err := decodeOracleBinaryInput(colName, raw)
	if err != nil {
		return "", nil, err
	}
	if len(b) == 0 {
		// Preserve non-null 0-byte BLOB distinct from SQL NULL.
		return "EMPTY_BLOB()", nil, nil
	}
	var blob oraTypes.Blob
	if err := blob.SetValue(b); err != nil {
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle BLOB 列 %s 编码失败", colName), err.Error())
	}
	return allocPh(), []any{blob}, nil
}

func encodeOracleClobCell(colName string, raw any, useNClob bool, allocPh func() string) (string, []any, error) {
	s := stringifyOracleText(raw)
	if s == "" {
		// Preserve non-null 0-length CLOB/NCLOB distinct from SQL NULL.
		return "EMPTY_CLOB()", nil, nil
	}
	var clob oraTypes.Clob
	clob.UseNCharset = useNClob
	if err := clob.SetValue(s); err != nil {
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle CLOB 列 %s 编码失败", colName), err.Error())
	}
	return allocPh(), []any{clob}, nil
}

func encodeOracleStringCell(raw any, allocPh func() string) (string, []any, error) {
	s := stringifyOracleText(raw)
	// In Oracle, VARCHAR2/NVARCHAR2/CHAR/NCHAR treats "" as SQL NULL (and rejects "" on NOT NULL columns
	// with ORA-01400). Passing "" via :N preserves standard Oracle semantics cleanly.
	return allocPh(), []any{s}, nil
}

func encodeOracleGenericCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	switch v := raw.(type) {
	case json.Number:
		if num, err := encodeOracleNumberLiteral(string(v)); err == nil {
			return allocPh(), []any{num}, nil
		}
		return allocPh(), []any{string(v)}, nil
	case uint64:
		if v <= math.MaxInt64 {
			return allocPh(), []any{int64(v)}, nil
		}
		num, err := encodeOracleNumberLiteral(strconv.FormatUint(v, 10))
		if err != nil {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 列 %s 无符号整数编码失败", colName), err.Error())
		}
		return allocPh(), []any{num}, nil
	case uint:
		if uint64(v) <= math.MaxInt64 {
			return allocPh(), []any{int64(v)}, nil
		}
		num, err := encodeOracleNumberLiteral(strconv.FormatUint(uint64(v), 10))
		if err != nil {
			return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 列 %s 无符号整数编码失败", colName), err.Error())
		}
		return allocPh(), []any{num}, nil
	default:
		return allocPh(), []any{raw}, nil
	}
}

func stringifyOracleText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case json.Number:
		return string(v)
	case []byte:
		return string(v)
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case time.Time:
		return v.Format(time.RFC3339Nano)
	default:
		return fmt.Sprint(raw)
	}
}

// --- Oracle NLS-independent Gregorian Temporal Encoding Helpers ---

func encodeOracleDateCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	var text string
	switch v := raw.(type) {
	case time.Time:
		text = v.Format("2006-01-02 15:04:05")
	case string:
		norm, err := normalizeOracleDateText(colName, v)
		if err != nil {
			return "", nil, err
		}
		text = norm
	default:
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle DATE 列 %s 不支持的值类型 %T", colName, raw), "")
	}
	ph := allocPh()
	return fmt.Sprintf("TO_DATE(%s, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')", ph), []any{text}, nil
}

func encodeOracleTimestampCell(colName string, raw any, allocPh func() string) (string, []any, error) {
	var (
		text    string
		hasFrac bool
	)
	switch v := raw.(type) {
	case time.Time:
		if v.Nanosecond() > 0 {
			text = strings.TrimRight(v.Format("2006-01-02 15:04:05.000000000"), "0")
			hasFrac = true
		} else {
			text = v.Format("2006-01-02 15:04:05")
		}
	case string:
		norm, frac, err := normalizeOracleTimestampText(colName, v)
		if err != nil {
			return "", nil, err
		}
		text, hasFrac = norm, frac
	default:
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 不支持的值类型 %T", colName, raw), "")
	}
	mask := "SYYYY-MM-DD HH24:MI:SS"
	if hasFrac {
		mask = "SYYYY-MM-DD HH24:MI:SS.FF9"
	}
	ph := allocPh()
	return fmt.Sprintf("TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN')", ph, mask), []any{text}, nil
}

func encodeOracleTimestampTZCell(colName string, raw any, allocPh func() string, requireZone bool) (string, []any, error) {
	var (
		dtBase  string
		hasFrac bool
		offset  string
		region  string
	)
	switch v := raw.(type) {
	case time.Time:
		if v.Nanosecond() > 0 {
			dtBase = strings.TrimRight(v.Format("2006-01-02 15:04:05.000000000"), "0")
			hasFrac = true
		} else {
			dtBase = v.Format("2006-01-02 15:04:05")
		}
		_, offSec := v.Zone()
		sign := "+"
		if offSec < 0 {
			sign = "-"
			offSec = -offSec
		}
		offset = fmt.Sprintf("%s%02d:%02d", sign, offSec/3600, (offSec%3600)/60)
	case string:
		var err error
		dtBase, hasFrac, offset, region, err = normalizeOracleTimestampTZText(colName, v, requireZone)
		if err != nil {
			return "", nil, err
		}
	default:
		return "", nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 不支持的值类型 %T", colName, raw), "")
	}

	mask := "SYYYY-MM-DD HH24:MI:SS"
	if hasFrac {
		mask = "SYYYY-MM-DD HH24:MI:SS.FF9"
	}
	if !requireZone {
		// TIMESTAMP WITH LOCAL TIME ZONE
		if offset != "" {
			ph := allocPh()
			return fmt.Sprintf("CAST(TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", ph, mask),
				[]any{dtBase + " " + offset}, nil
		}
		if region != "" {
			ph := allocPh()
			return fmt.Sprintf("CAST(TO_TIMESTAMP_TZ(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", ph, mask),
				[]any{dtBase + " " + region}, nil
		}
		ph := allocPh()
		return fmt.Sprintf("CAST(TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", ph, mask),
			[]any{dtBase}, nil
	}

	// TIMESTAMP WITH TIME ZONE
	if offset != "" && region != "" {
		ph1 := allocPh()
		ph2 := allocPh()
		return fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AT TIME ZONE %s", ph1, mask, ph2),
			[]any{dtBase + " " + offset, region}, nil
	}
	if offset != "" {
		ph := allocPh()
		return fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN')", ph, mask),
			[]any{dtBase + " " + offset}, nil
	}
	ph := allocPh()
	return fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN')", ph, mask),
		[]any{dtBase + " " + region}, nil
}

func normalizeOracleDatePart(colName, s string) (string, error) {
	neg := false
	body := s
	if strings.HasPrefix(body, "-") {
		neg = true
		body = body[1:]
	}
	parts := strings.Split(body, "-")
	if len(parts) != 3 || len(parts[0]) != 4 || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 日期列 %s 格式无效: %q (需要 YYYY-MM-DD)", colName, s), "")
	}
	year, errY := strconv.Atoi(parts[0])
	month, errM := strconv.Atoi(parts[1])
	day, errD := strconv.Atoi(parts[2])
	if errY != nil || errM != nil || errD != nil || year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 日期列 %s 的日期超出合法范围: %q", colName, s), "")
	}
	maxDay := 31
	switch month {
	case 4, 6, 9, 11:
		maxDay = 30
	case 2:
		if neg || (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			maxDay = 29
		} else {
			maxDay = 28
		}
	}
	if day > maxDay {
		return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 日期列 %s 的日期无效: %q", colName, s), "")
	}
	if neg {
		return fmt.Sprintf("-%04d-%02d-%02d", year, month, day), nil
	}
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day), nil
}

func normalizeOracleTimePart(colName, s string, allowFrac bool) (string, bool, error) {
	base := s
	frac := ""
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		if !allowFrac {
			return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle DATE 列 %s 不支持小数秒: %q", colName, s), "")
		}
		base = s[:dot]
		frac = s[dot+1:]
		if len(frac) == 0 || len(frac) > 9 {
			return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 的小数秒无效: %q", colName, s), "")
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 的小数秒包含非数字字符: %q", colName, s), "")
			}
		}
	}
	parts := strings.Split(base, ":")
	if len(parts) != 3 || len(parts[0]) != 2 || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 时间列 %s 格式无效: %q (需要 HH:MM:SS)", colName, s), "")
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	sec, errS := strconv.Atoi(parts[2])
	if errH != nil || errM != nil || errS != nil || h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
		return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 时间列 %s 的时间超出合法范围: %q", colName, s), "")
	}
	norm := fmt.Sprintf("%02d:%02d:%02d", h, m, sec)
	if frac != "" {
		return norm + "." + frac, true, nil
	}
	return norm, false, nil
}

func normalizeOracleDateText(colName, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle DATE 列 %s 不能为空字符串，如需写入空值请映射为 NULL", colName), "")
	}
	sepIdx := strings.IndexAny(s, " Tt")
	if sepIdx < 0 {
		d, err := normalizeOracleDatePart(colName, s)
		if err != nil {
			return "", err
		}
		return d + " 00:00:00", nil
	}
	d, err := normalizeOracleDatePart(colName, s[:sepIdx])
	if err != nil {
		return "", err
	}
	t, _, err := normalizeOracleTimePart(colName, strings.TrimSpace(s[sepIdx+1:]), false)
	if err != nil {
		return "", err
	}
	return d + " " + t, nil
}

func normalizeOracleTimestampText(colName, raw string) (string, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 不能为空字符串，如需写入空值请映射为 NULL", colName), "")
	}
	sepIdx := strings.IndexAny(s, " Tt")
	if sepIdx < 0 {
		d, err := normalizeOracleDatePart(colName, s)
		if err != nil {
			return "", false, err
		}
		return d + " 00:00:00", false, nil
	}
	d, err := normalizeOracleDatePart(colName, s[:sepIdx])
	if err != nil {
		return "", false, err
	}
	t, hasFrac, err := normalizeOracleTimePart(colName, strings.TrimSpace(s[sepIdx+1:]), true)
	if err != nil {
		return "", false, err
	}
	return d + " " + t, hasFrac, nil
}

func parseOracleImportTZOffset(tok string) (string, bool) {
	if tok == "Z" || tok == "z" {
		return "+00:00", true
	}
	if len(tok) != 6 || (tok[0] != '+' && tok[0] != '-') || tok[3] != ':' {
		return "", false
	}
	hh, errH := strconv.Atoi(tok[1:3])
	mm, errM := strconv.Atoi(tok[4:6])
	if errH != nil || errM != nil || hh < 0 || hh > 14 || mm < 0 || mm > 59 {
		return "", false
	}
	return tok, true
}

func isOracleImportTZRegion(tok string) bool {
	if tok == "" || len(tok) > 64 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '_' || c == '-' || c == '+' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

func normalizeOracleTimestampTZText(colName, raw string, requireZone bool) (dtBase string, hasFrac bool, offset string, region string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 不能为空字符串，如需写入空值请映射为 NULL", colName), "")
	}
	if tIdx := strings.IndexAny(s, "Tt"); tIdx > 0 && tIdx <= 11 {
		s = s[:tIdx] + " " + s[tIdx+1:]
	}
	fields := strings.Fields(s)
	if len(fields) == 2 {
		timeTok := fields[1]
		if strings.HasSuffix(timeTok, "Z") || strings.HasSuffix(timeTok, "z") {
			fields[1] = timeTok[:len(timeTok)-1]
			fields = append(fields, "+00:00")
		} else if len(timeTok) > 6 {
			suffix := timeTok[len(timeTok)-6:]
			if normOff, ok := parseOracleImportTZOffset(suffix); ok {
				fields[1] = timeTok[:len(timeTok)-6]
				fields = append(fields, normOff)
			}
		}
	}
	if len(fields) < 2 || len(fields) > 4 {
		return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 格式无效: %q", colName, raw), "")
	}

	d, err := normalizeOracleDatePart(colName, fields[0])
	if err != nil {
		return "", false, "", "", err
	}
	t, hasFrac, err := normalizeOracleTimePart(colName, fields[1], true)
	if err != nil {
		return "", false, "", "", err
	}
	dtBase = d + " " + t

	switch len(fields) {
	case 2:
		if requireZone {
			return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP WITH TIME ZONE 列 %s 需要包含时区偏移或区域名: %q", colName, raw), "")
		}
		return dtBase, hasFrac, "", "", nil
	case 3:
		if normOff, ok := parseOracleImportTZOffset(fields[2]); ok {
			return dtBase, hasFrac, normOff, "", nil
		}
		if strings.HasPrefix(fields[2], "+") || strings.HasPrefix(fields[2], "-") {
			return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 的时区偏移无效: %q", colName, fields[2]), "")
		}
		if isOracleImportTZRegion(fields[2]) {
			return dtBase, hasFrac, "", fields[2], nil
		}
		return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 的时区无效: %q", colName, fields[2]), "")
	default:
		normOff, ok := parseOracleImportTZOffset(fields[2])
		if !ok || !isOracleImportTZRegion(fields[3]) {
			return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 的时区格式无效: %q", colName, raw), "")
		}
		return dtBase, hasFrac, normOff, fields[3], nil
	}
}
