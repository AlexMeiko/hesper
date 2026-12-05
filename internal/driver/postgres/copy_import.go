package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var _ driver.BulkCopyImporter = (*Conn)(nil)

// CopyFromRows implements driver.BulkCopyImporter using PostgreSQL's binary COPY protocol
// via pgx.Conn.CopyFrom directly on the connection's active transaction (or standalone session).
//
// Pre-wire checks (read-only guard, closed guard, identifier/column validation, row-width
// validation, value normalization, and pre-canceled ctx) run BEFORE writing to the wire so
// WriteSent() stays false when rejected early. Immediately before invoking pgx.Conn.CopyFrom,
// ResetWireTracker() is called and never cleared on error so callers can accurately observe
// WriteSent() for outcome-unknown arbitration.
func (c *Conn) CopyFromRows(
	ctx context.Context,
	schema, table string,
	columns []string,
	rows [][]any,
) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	closed := c.closed
	readOnly := c.readOnly
	conn := c.conn
	c.mu.Unlock()

	if readOnly {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读保护模式，已拒绝执行 PostgreSQL COPY 批量导入", "read_only_connection")
	}
	if closed || conn == nil || conn.IsClosed() {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrSessionLost, "PostgreSQL 连接已关闭", "")
	}
	if strings.TrimSpace(table) == "" {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL COPY 目标表名不能为空", "")
	}
	if len(columns) == 0 {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL COPY 导入列列表不能为空", "")
	}
	seenCols := make(map[string]struct{}, len(columns))
	for _, col := range columns {
		if col == "" {
			c.ResetWireTracker()
			return 0, dto.NewAppError(dto.ErrInvalidArgument, "PostgreSQL COPY 导入列名不能为空", "")
		}
		if _, dup := seenCols[col]; dup {
			c.ResetWireTracker()
			return 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("PostgreSQL COPY 导入列 %q 重复", col), "")
		}
		seenCols[col] = struct{}{}
	}
	if err := ctx.Err(); err != nil {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrStatementCanceled, "PostgreSQL COPY 批量导入尚未发出", "").WithCause(err)
	}
	if len(rows) == 0 {
		return 0, nil
	}

	normalized, err := normalizePGCopyRows(columns, rows)
	if err != nil {
		c.ResetWireTracker()
		return 0, err
	}

	// Register any user-defined column types (such as custom ENUMs or DOMAINs) on conn.TypeMap()
	// before starting COPY FROM STDIN BINARY so pgx can locate a binary encode plan.
	if err := c.ensureCopyColumnTypes(ctx, conn, schema, table, columns); err != nil {
		c.ResetWireTracker()
		return 0, c.classifyCopyError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrStatementCanceled, "PostgreSQL COPY 批量导入尚未发出", "").WithCause(err)
	}

	var tableIdent pgx.Identifier
	if schema != "" {
		tableIdent = pgx.Identifier{schema, table}
	} else {
		tableIdent = pgx.Identifier{table}
	}

	c.ResetWireTracker()
	copied, err := conn.CopyFrom(ctx, tableIdent, columns, pgx.CopyFromRows(normalized))
	if err != nil {
		// Never reset wire tracker here: WriteSent() must remain accurate on disconnect/timeout.
		return copied, c.classifyCopyError(ctx, err)
	}
	return copied, nil
}

// normalizePGCopyRows validates row width against columns and converts portable lossless cell
// representations (such as json.Number, driver.OracleNumberParam, and large uint64) into values
// that pgx's binary CopyFrom encoder handles without float64 precision loss.
func normalizePGCopyRows(columns []string, rows [][]any) ([][]any, error) {
	colCount := len(columns)
	out := make([][]any, len(rows))
	for i, row := range rows {
		if len(row) != colCount {
			return nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("第 %d 行列数 (%d) 与目标列数 (%d) 不匹配", i+1, len(row), colCount),
				"",
			)
		}
		normRow := make([]any, colCount)
		for j, val := range row {
			normRow[j] = normalizePGCopyValue(val)
		}
		out[i] = normRow
	}
	return out, nil
}

func normalizePGCopyValue(val any) any {
	switch v := val.(type) {
	case nil:
		return nil
	case json.Number:
		// pgx CopyFrom scans PostgreSQL text format directly into int2/int4/int8/pgtype.Numeric
		// (arbitrary-precision *big.Int + Exp) without passing through float64.
		return string(v)
	case driver.OracleNumberParam:
		return string(v)
	case uint64:
		if v <= math.MaxInt64 {
			return int64(v)
		}
		return strconv.FormatUint(v, 10)
	case uint:
		if uint64(v) <= math.MaxInt64 {
			return int64(v)
		}
		return strconv.FormatUint(uint64(v), 10)
	default:
		return val
	}
}

// ensureCopyColumnTypes loads any unregistered user-defined PostgreSQL types (OID >= 16384,
// such as ENUMs, ENUM arrays, DOMAINs, COMPOSITEs, or RANGEs) for the target columns into
// conn.TypeMap() using pgx v5's dependency-aware Conn.LoadTypes.
//
// Returns a clear error instead of starting binary COPY when a required custom codec cannot
// be loaded.
func (c *Conn) ensureCopyColumnTypes(
	ctx context.Context,
	conn *pgx.Conn,
	schema, table string,
	columns []string,
) error {
	if conn == nil || conn.IsClosed() || conn.PgConn().TxStatus() == 'E' {
		return nil
	}

	type customTypeRef struct {
		oid        uint32
		typeSchema string
		typeName   string
	}

	var (
		pgRows pgx.Rows
		err    error
	)
	if schema != "" {
		pgRows, err = conn.Query(ctx, `
			SELECT DISTINCT a.atttypid, tn.nspname, t.typname
			FROM pg_catalog.pg_class cls
			JOIN pg_catalog.pg_namespace n ON n.oid = cls.relnamespace
			JOIN pg_catalog.pg_attribute a ON a.attrelid = cls.oid
			JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
			JOIN pg_catalog.pg_namespace tn ON tn.oid = t.typnamespace
			WHERE n.nspname = $1
			  AND cls.relname = $2
			  AND a.attnum > 0
			  AND NOT a.attisdropped
			  AND a.attname = ANY($3)
			  AND a.atttypid >= 16384`,
			pgx.QueryExecModeExec, schema, table, columns)
	} else {
		pgRows, err = conn.Query(ctx, `
			SELECT DISTINCT a.atttypid, tn.nspname, t.typname
			FROM pg_catalog.pg_class cls
			JOIN pg_catalog.pg_attribute a ON a.attrelid = cls.oid
			JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
			JOIN pg_catalog.pg_namespace tn ON tn.oid = t.typnamespace
			WHERE pg_catalog.pg_table_is_visible(cls.oid)
			  AND cls.relname = $1
			  AND a.attnum > 0
			  AND NOT a.attisdropped
			  AND a.attname = ANY($2)
			  AND a.atttypid >= 16384`,
			pgx.QueryExecModeExec, table, columns)
	}
	if err != nil {
		if ctx.Err() != nil || conn.IsClosed() || isPGTransportErr(err) {
			return err
		}
		// Best-effort only on catalog lookup errors: let CopyFrom report missing table/permission cleanly.
		return nil
	}

	var missing []customTypeRef
	typeMap := conn.TypeMap()
	for pgRows.Next() {
		var ref customTypeRef
		if scanErr := pgRows.Scan(&ref.oid, &ref.typeSchema, &ref.typeName); scanErr != nil {
			pgRows.Close()
			if ctx.Err() != nil || conn.IsClosed() || isPGTransportErr(scanErr) {
				return scanErr
			}
			return nil
		}
		if _, exists := typeMap.TypeForOID(ref.oid); !exists {
			missing = append(missing, ref)
		}
	}
	if rErr := pgRows.Err(); rErr != nil {
		pgRows.Close()
		if ctx.Err() != nil || conn.IsClosed() || isPGTransportErr(rErr) {
			return rErr
		}
		return nil
	}
	pgRows.Close()

	if len(missing) == 0 {
		return nil
	}

	// pgx Conn.LoadTypes matches against unquoted `nspname || '.' || typname` and resolves
	// element/base/composite dependencies topologically (e.g. enum element before enum[] array).
	missingNames := make([]string, 0, len(missing))
	seenNames := make(map[string]struct{}, len(missing))
	for _, ref := range missing {
		name := ref.typeName
		if ref.typeSchema != "" {
			name = ref.typeSchema + "." + ref.typeName
		}
		if _, dup := seenNames[name]; !dup {
			seenNames[name] = struct{}{}
			missingNames = append(missingNames, name)
		}
	}

	loaded, loadErr := conn.LoadTypes(ctx, missingNames)
	if loadErr != nil {
		if ctx.Err() != nil || conn.IsClosed() || isPGTransportErr(loadErr) {
			return loadErr
		}
		return dto.NewAppError(
			dto.ErrUnsupported,
			fmt.Sprintf("PostgreSQL COPY 无法加载目标表的自定义类型编解码器 (%s)", strings.Join(missingNames, ", ")),
			loadErr.Error(),
		).WithCause(loadErr)
	}
	typeMap.RegisterTypes(loaded)

	// Verify every missing column OID now has a registered codec; fall back to single-type
	// quoted LoadType for edge-case schema/type names, and fail closed if still unresolved.
	for _, ref := range missing {
		if _, exists := typeMap.TypeForOID(ref.oid); exists {
			continue
		}
		qualified := QuoteIdent(ref.typeSchema) + "." + QuoteIdent(ref.typeName)
		dt, singleErr := conn.LoadType(ctx, qualified)
		if singleErr != nil {
			if ctx.Err() != nil || conn.IsClosed() || isPGTransportErr(singleErr) {
				return singleErr
			}
			return dto.NewAppError(
				dto.ErrUnsupported,
				fmt.Sprintf("PostgreSQL COPY 暂不支持目标列的自定义类型 %s.%s", ref.typeSchema, ref.typeName),
				singleErr.Error(),
			).WithCause(singleErr)
		}
		typeMap.RegisterType(dt)
		if _, exists := typeMap.TypeForOID(ref.oid); !exists {
			return dto.NewAppError(
				dto.ErrUnsupported,
				fmt.Sprintf("PostgreSQL COPY 无法注册目标列的自定义类型 %s.%s (OID=%d)", ref.typeSchema, ref.typeName, ref.oid),
				"",
			)
		}
	}
	return nil
}

func isPGTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "eof") ||
		strings.Contains(lower, "closed") ||
		strings.Contains(lower, "reset by peer") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "connection refused")
}

func (c *Conn) classifyCopyError(ctx context.Context, err error) *dto.AppError {
	reported, fallback := pgErrorCharsets(c.conn, c.errorCharset)
	connClosed := c.conn != nil && c.conn.IsClosed()
	return classifyPGCopyError(ctx, err, reported, fallback, connClosed)
}

func classifyPGCopyError(
	ctx context.Context,
	err error,
	reportedCharset, fallbackCharset string,
	connClosed bool,
) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		pgErr = decodePGError(pgErr, reportedCharset, fallbackCharset)
		switch pgErr.Code {
		case "57014":
			return (&dto.AppError{
				Code:     dto.ErrStatementCanceled,
				Message:  "PostgreSQL COPY 批量导入已取消",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}).WithCause(err)
		case "25P02":
			return (&dto.AppError{
				Code:     dto.ErrTxAborted,
				Message:  "当前事务内前序语句出错，事务已中止，请先执行 ROLLBACK",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}).WithCause(err)
		case "25006", "42501":
			return (&dto.AppError{
				Code:     dto.ErrReadOnlyDenied,
				Message:  "数据库拒绝写入操作 (只读权限或只读事务限制)",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
			}).WithCause(err)
		case "42601":
			return (&dto.AppError{
				Code:     dto.ErrSQLSyntax,
				Message:  "SQL 语法错误",
				Detail:   pgErr.Message,
				SQLState: pgErr.Code,
				Position: int(pgErr.Position),
			}).WithCause(err)
		case "42P01":
			return (&dto.AppError{
				Code:     dto.ErrNotFound,
				Message:  fmt.Sprintf("目标表不存在: %s", pgErr.Message),
				Detail:   pgErr.Detail,
				SQLState: pgErr.Code,
			}).WithCause(err)
		case "42703":
			return (&dto.AppError{
				Code:     dto.ErrSchemaChanged,
				Message:  fmt.Sprintf("目标列不存在或表结构已变更: %s", pgErr.Message),
				Detail:   pgErr.Detail,
				SQLState: pgErr.Code,
			}).WithCause(err)
		case "40001", "40P01":
			return (&dto.AppError{
				Code:     dto.ErrTxAborted,
				Message:  fmt.Sprintf("PostgreSQL 事务并发冲突或死锁 (%s): %s", pgErr.Code, pgErr.Message),
				Detail:   pgErr.Detail,
				SQLState: pgErr.Code,
			}).WithCause(err)
		case "55P03":
			return (&dto.AppError{
				Code:     dto.ErrConcurrencyConflict,
				Message:  fmt.Sprintf("目标表当前被其他会话锁定 (%s): %s", pgErr.Code, pgErr.Message),
				Detail:   pgErr.Detail,
				SQLState: pgErr.Code,
			}).WithCause(err)
		}
		if len(pgErr.Code) >= 2 && (pgErr.Code[:2] == "22" || pgErr.Code[:2] == "23") {
			detail := pgErr.Detail
			if detail == "" {
				detail = pgErr.Message
			}
			return (&dto.AppError{
				Code:     dto.ErrInvalidArgument,
				Message:  fmt.Sprintf("PostgreSQL 数据校验或约束失败 (%s): %s", pgErr.Code, pgErr.Message),
				Detail:   detail,
				SQLState: pgErr.Code,
			}).WithCause(err)
		}
		return (&dto.AppError{
			Code:     dto.ErrInternal,
			Message:  fmt.Sprintf("PostgreSQL 错误 (%s): %s", pgErr.Code, pgErr.Message),
			Detail:   pgErr.Detail,
			SQLState: pgErr.Code,
		}).WithCause(err)
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil) {
		cause := err
		if ctx != nil && ctx.Err() != nil &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			cause = fmt.Errorf("%w: %w", ctx.Err(), err)
		}
		return (&dto.AppError{
			Code:    dto.ErrStatementCanceled,
			Message: "PostgreSQL COPY 批量导入已取消或超时",
			Detail:  err.Error(),
		}).WithCause(cause)
	}

	if connClosed || isPGTransportErr(err) {
		return (&dto.AppError{
			Code:    dto.ErrSessionLost,
			Message: "PostgreSQL 连接已断开，COPY 批量导入中断",
			Detail:  err.Error(),
		}).WithCause(err)
	}

	// Non-PgError on a healthy open connection originates from pgx local binary value encoding
	// (for example scanning an invalid CSV string into int8/numeric/date/uuid).
	return (&dto.AppError{
		Code:    dto.ErrInvalidArgument,
		Message: fmt.Sprintf("PostgreSQL COPY 字段值编码失败: %s", err.Error()),
		Detail:  err.Error(),
	}).WithCause(err)
}
