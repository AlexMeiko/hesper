package changeset

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// quoteIdent safely quotes one SQL identifier according to the target database dialect.
func quoteIdent(dialect dto.EngineType, ident string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
	default:
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
}

// qualifyTable produces the fully qualified table reference for DML statements.
func qualifyTable(ws driver.WriteSchema) string {
	switch ws.Dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		if ws.Database != "" {
			return quoteIdent(ws.Dialect, ws.Database) + "." + quoteIdent(ws.Dialect, ws.Table)
		}
		return quoteIdent(ws.Dialect, ws.Table)
	case dto.EnginePostgres:
		schema := ws.Schema
		if schema == "" {
			schema = "public"
		}
		return quoteIdent(ws.Dialect, schema) + "." + quoteIdent(ws.Dialect, ws.Table)
	case dto.EngineOracle:
		if ws.Schema != "" {
			return quoteIdent(ws.Dialect, ws.Schema) + "." + quoteIdent(ws.Dialect, ws.Table)
		}
		return quoteIdent(ws.Dialect, ws.Table)
	default:
		if ws.Database != "" {
			return quoteIdent(ws.Dialect, ws.Database) + "." + quoteIdent(ws.Dialect, ws.Table)
		}
		return quoteIdent(ws.Dialect, ws.Table)
	}
}

func placeholder(dialect dto.EngineType, paramIndex int) string {
	switch dialect {
	case dto.EnginePostgres:
		return fmt.Sprintf("$%d", paramIndex)
	case dto.EngineOracle:
		return fmt.Sprintf(":%d", paramIndex)
	default:
		return "?"
	}
}

// formatSQLPreviewLiteral formats one bound Go parameter strictly for human-readable SQL preview.
// Actual execution ALWAYS uses BoundStatement.SQL + BoundStatement.Args (never interpolated SQL).
func formatSQLPreviewLiteral(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case driver.OracleNumberParam:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	default:
		s := fmt.Sprint(x)
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
}

func formatParamDisplay(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case driver.OracleNumberParam:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// trimSQLiteWhitespace trims ASCII whitespace matching SQLite's sqlite3Isspace:
// space (' '), '\t', '\n', '\v', '\f', and '\r'.
func trimSQLiteWhitespace(s string) string {
	return strings.Trim(s, " \t\n\v\f\r")
}

// isSQLiteNumericLiteral reports whether s matches SQLite's well-formed numeric literal grammar
// that triggers affinity conversion on INTEGER / NUMERIC / REAL columns:
// optional SQLite ASCII whitespace, optional +/-, digits with optional fractional part, optional exponent.
// Non-numeric text such as ISO timestamps ("2026-11-27T12:00:00Z") or JSON ("{\"a\":1}") returns false.
func isSQLiteNumericLiteral(s string) bool {
	s = trimSQLiteWhitespace(s)
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '+' || s[i] == '-' {
		i++
	}
	if i >= len(s) {
		return false
	}

	digitsBeforeDot := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		digitsBeforeDot++
		i++
	}
	digitsAfterDot := 0
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			digitsAfterDot++
			i++
		}
	}
	if digitsBeforeDot == 0 && digitsAfterDot == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			i++
		}
		if expDigits == 0 {
			return false
		}
	}
	return i == len(s)
}

// parseLosslessSQLiteFloat64 verifies that a numeric literal string is represented with ZERO
// IEEE 754 binary64 rounding error by comparing big.Rat.SetFloat64(f) directly against the exact
// rational value of the input (rejecting rounded values such as 1e23 -> 99999999999999991611392).
// Reading and rebinding existing REAL values for WHERE checks uses bindOriginalSQLiteValue instead.
func parseLosslessSQLiteFloat64(trimmed string) (float64, bool) {
	if len(trimmed) > 400 {
		return 0, false
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	rIn, okIn := new(big.Rat).SetString(trimmed)
	if !okIn {
		return 0, false
	}
	rFloat := new(big.Rat).SetFloat64(f)
	if rFloat == nil || rIn.Cmp(rFloat) != 0 {
		return 0, false
	}
	return f, true
}

// bindNewValue validates and converts one user-supplied NewCellValue into a bound parameter
// strictly separated from bindOriginalValue.
// Also returns the resulting SQLite storage class ("null"|"integer"|"real"|"text") for no-op detection.
func bindNewValue(dialect dto.EngineType, col driver.WriteColumn, val dto.NewCellValue) (any, string, error) {
	switch val.Mode {
	case dto.CellInputNull:
		return nil, "null", nil
	case dto.CellInputLiteral:
		// handled below
	case dto.CellInputDefault:
		return nil, "", dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("列 %s 不允许以 default 模式直接绑定值", col.Detail.Name),
			"",
		)
	default:
		return nil, "", dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("列 %s 的输入模式无效: %q", col.Detail.Name, val.Mode),
			"",
		)
	}

	if dialect == dto.EngineOracle {
		v, err := bindOracleNewValue(col, val.Text)
		return v, "", err
	}

	if dialect != dto.EngineSQLite {
		// PostgreSQL (QueryExecModeExec text format) and MySQL/MariaDB (prepared-statement string)
		// parse exact decimal / bigint / date / json / enum text directly on the server with zero float64 rounding.
		return val.Text, "", nil
	}

	// SQLite affinity rules:
	switch col.SQLiteAffinity {
	case "text", "blob", "any":
		// TEXT, untyped (blob), and STRICT table ANY columns have no numeric coercion;
		// preserve exact input text (including leading zeros such as "000123" and arbitrary precision strings).
		return val.Text, "text", nil
	case "integer":
		if !isSQLiteNumericLiteral(val.Text) {
			// Non-numeric text is stored verbatim as TEXT in non-STRICT SQLite (and rejected natively by STRICT).
			return val.Text, "text", nil
		}
		trimmed := trimSQLiteWhitespace(val.Text)
		i64, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return nil, "", dto.NewAppError(
				dto.ErrPrecisionUnsupported,
				fmt.Sprintf("SQLite INTEGER 亲和性列 %s 仅支持精确 64 位整数，值 %q 将溢出或发生精度转换，已拒绝写入", col.Detail.Name, val.Text),
				"",
			)
		}
		return i64, "integer", nil
	case "real":
		if !isSQLiteNumericLiteral(val.Text) {
			return val.Text, "text", nil
		}
		trimmed := trimSQLiteWhitespace(val.Text)
		f, ok := parseLosslessSQLiteFloat64(trimmed)
		if !ok {
			return nil, "", dto.NewAppError(
				dto.ErrPrecisionUnsupported,
				fmt.Sprintf("SQLite REAL 列 %s 无法无损保存数值 %q (超出 IEEE-754 float64 精度)，请改用 TEXT 列保存高精度十进制", col.Detail.Name, val.Text),
				"",
			)
		}
		return f, "real", nil
	default: // "numeric" (covers DECIMAL(38,10), DATETIME, TIMESTAMP, JSON, BOOLEAN, etc.)
		if !isSQLiteNumericLiteral(val.Text) {
			// SQLite NUMERIC affinity leaves non-numeric text (e.g. ISO datetime, JSON objects) untouched as TEXT.
			return val.Text, "text", nil
		}
		trimmed := trimSQLiteWhitespace(val.Text)
		if i64, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return i64, "integer", nil
		}
		f, ok := parseLosslessSQLiteFloat64(trimmed)
		if !ok {
			return nil, "", dto.NewAppError(
				dto.ErrPrecisionUnsupported,
				fmt.Sprintf("SQLite NUMERIC 亲和性列 %s 无法无损保存高精度数字 %q (SQLite 会转为 IEEE-754 浮点舍入)，请改用 TEXT 列存储", col.Detail.Name, val.Text),
				"",
			)
		}
		// SQLite NUMERIC affinity stores exact integral floating-point values that fit in int64
		// (e.g. 42.0, 1e2) with INTEGER storage class rather than REAL.
		if rIn, okIn := new(big.Rat).SetString(trimmed); okIn && rIn.IsInt() && rIn.Num().IsInt64() {
			return rIn.Num().Int64(), "integer", nil
		}
		return f, "real", nil
	}
}

// normalizeSQLiteOriginalStorageClass resolves the authoritative SQLite typeof() storage class
// for an OriginalCellValue (using StorageClass from BrowseTable, with safe fallback for Kind).
func normalizeSQLiteOriginalStorageClass(orig dto.OriginalCellValue) (string, error) {
	sc := strings.ToLower(strings.TrimSpace(orig.StorageClass))
	if orig.Kind == dto.KindNull {
		if sc != "" && sc != "null" {
			return "", dto.NewAppError(dto.ErrInvalidArgument, "原值类型与 SQLite 存储类型不一致", "")
		}
		return "null", nil
	}
	if sc == "null" {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "原值类型与 SQLite 存储类型不一致", "")
	}
	if sc != "" {
		switch sc {
		case "integer", "real", "text", "blob":
			return sc, nil
		default:
			return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("无效的 SQLite 存储类型: %q", orig.StorageClass), "")
		}
	}
	switch orig.Kind {
	case dto.KindInt:
		return "integer", nil
	case dto.KindFloat:
		return "real", nil
	case dto.KindBinary:
		return "blob", nil
	default:
		return "text", nil
	}
}

// bindOriginalSQLiteValue faithfully restores an existing SQLite cell value by its StorageClass
// WITHOUT applying new-value precision limits (e.g. existing REAL 0.1 parses cleanly to float64).
func bindOriginalSQLiteValue(colName string, orig dto.OriginalCellValue, isKey bool) (any, string, error) {
	sc, err := normalizeSQLiteOriginalStorageClass(orig)
	if err != nil {
		return nil, "", err
	}
	switch sc {
	case "integer":
		v, perr := strconv.ParseInt(strings.TrimSpace(orig.Text), 10, 64)
		if perr != nil {
			return nil, "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("列 %s 的整数原值无法解析: %q", colName, orig.Text), perr.Error())
		}
		return v, "integer", nil
	case "real":
		v, perr := strconv.ParseFloat(strings.TrimSpace(orig.Text), 64)
		if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("列 %s 的浮点原值无法解析: %q", colName, orig.Text), "")
		}
		return v, "real", nil
	case "text":
		return orig.Text, "text", nil
	default:
		if isKey {
			return nil, "", dto.NewAppError(dto.ErrRowNotIdentifiable, fmt.Sprintf("稳定键列 %s 的原值为二进制或不支持比较，无法安全定位行", colName), "")
		}
		return nil, "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("列 %s 的原值为二进制，不支持并发校验", colName), "")
	}
}

type builtPredicate struct {
	SQL        string
	PreviewSQL string
	Args       []any
}

// buildComparePredicate constructs a dialect-accurate WHERE predicate for either a stable key
// (isKey=true) or a modified column's optimistic concurrency check (isKey=false).
// Original NULL values ALWAYS generate "<col> IS NULL" with zero bound parameters.
func buildComparePredicate(
	dialect dto.EngineType,
	col driver.WriteColumn,
	orig dto.OriginalCellValue,
	isKey bool,
	nextParamIdx *int,
) (builtPredicate, error) {
	qCol := quoteIdent(dialect, col.Detail.Name)

	// 1. NULL original check (forbidden on stable keys; always IS NULL on modified columns).
	if orig.Kind == dto.KindNull {
		if isKey {
			return builtPredicate{}, dto.NewAppError(
				dto.ErrRowNotIdentifiable,
				fmt.Sprintf("稳定键列 %s 的值为 NULL，无法安全定位行", col.Detail.Name),
				"",
			)
		}
		return builtPredicate{
			SQL:        qCol + " IS NULL",
			PreviewSQL: qCol + " IS NULL",
		}, nil
	}

	// 2. Truncated or binary originals cannot form a trustworthy equality predicate.
	if orig.Truncated || orig.Kind == dto.KindBinary {
		if isKey {
			return builtPredicate{}, dto.NewAppError(
				dto.ErrRowNotIdentifiable,
				fmt.Sprintf("稳定键列 %s 的值被截断或为二进制，禁止修改或删除该行", col.Detail.Name),
				"",
			)
		}
		return builtPredicate{}, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("列 %s 的原值被截断或为二进制，暂不支持行内并发校验修改", col.Detail.Name),
			"",
		)
	}

	if isKey && !col.KeyComparable {
		return builtPredicate{}, dto.NewAppError(
			dto.ErrRowNotIdentifiable,
			fmt.Sprintf("列 %s 不支持作为稳定键参与可靠定位", col.Detail.Name),
			"",
		)
	}

	allocPh := func() string {
		*nextParamIdx++
		return placeholder(dialect, *nextParamIdx)
	}

	switch col.CompareStrategy {
	case driver.CompareExact:
		ph := allocPh()
		val := orig.Text
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, ph),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, formatSQLPreviewLiteral(val)),
			Args:       []any{val},
		}, nil

	case driver.CompareMySQLBinary:
		val := orig.Text
		lit := formatSQLPreviewLiteral(val)
		if isKey {
			// Combine index-friendly equality with charset-normalized byte-wise comparison:
			// CONVERT(... USING utf8mb4) prevents false conflicts on non-utf8mb4 columns (e.g. latin1 'é')
			// while CAST(... AS BINARY) preserves exact case and PAD SPACE trailing-space detection.
			ph1 := allocPh()
			ph2 := allocPh()
			return builtPredicate{
				SQL:        fmt.Sprintf("(%s = %s AND CAST(CONVERT(%s USING utf8mb4) AS BINARY) = CAST(CONVERT(%s USING utf8mb4) AS BINARY))", qCol, ph1, qCol, ph2),
				PreviewSQL: fmt.Sprintf("(%s = %s AND CAST(CONVERT(%s USING utf8mb4) AS BINARY) = CAST(CONVERT(%s USING utf8mb4) AS BINARY))", qCol, lit, qCol, lit),
				Args:       []any{val, val},
			}, nil
		}
		ph := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf("CAST(CONVERT(%s USING utf8mb4) AS BINARY) = CAST(CONVERT(%s USING utf8mb4) AS BINARY)", qCol, ph),
			PreviewSQL: fmt.Sprintf("CAST(CONVERT(%s USING utf8mb4) AS BINARY) = CAST(CONVERT(%s USING utf8mb4) AS BINARY)", qCol, lit),
			Args:       []any{val},
		}, nil

	case driver.CompareMySQLJSON:
		ph := allocPh()
		val := orig.Text
		return builtPredicate{
			SQL:        fmt.Sprintf("CAST(%s AS JSON) = CAST(%s AS JSON)", qCol, ph),
			PreviewSQL: fmt.Sprintf("CAST(%s AS JSON) = CAST(%s AS JSON)", qCol, formatSQLPreviewLiteral(val)),
			Args:       []any{val},
		}, nil

	case driver.ComparePGJSONText:
		ph := allocPh()
		val := orig.Text
		return builtPredicate{
			SQL:        fmt.Sprintf("%s::text = %s", qCol, ph),
			PreviewSQL: fmt.Sprintf("%s::text = %s", qCol, formatSQLPreviewLiteral(val)),
			Args:       []any{val},
		}, nil

	case driver.ComparePGJSONB:
		ph := allocPh()
		val := orig.Text
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s::jsonb", qCol, ph),
			PreviewSQL: fmt.Sprintf("%s = %s::jsonb", qCol, formatSQLPreviewLiteral(val)),
			Args:       []any{val},
		}, nil

	case driver.ComparePGCCollation:
		val := orig.Text
		lit := formatSQLPreviewLiteral(val)
		if isKey {
			ph1 := allocPh()
			ph2 := allocPh()
			return builtPredicate{
				SQL:        fmt.Sprintf(`(%s = %s AND %s::text COLLATE "C" = %s)`, qCol, ph1, qCol, ph2),
				PreviewSQL: fmt.Sprintf(`(%s = %s AND %s::text COLLATE "C" = %s)`, qCol, lit, qCol, lit),
				Args:       []any{val, val},
			}, nil
		}
		ph := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf(`%s::text COLLATE "C" = %s`, qCol, ph),
			PreviewSQL: fmt.Sprintf(`%s::text COLLATE "C" = %s`, qCol, lit),
			Args:       []any{val},
		}, nil

	case driver.ComparePGCCollationBPChar:
		val := orig.Text
		lit := formatSQLPreviewLiteral(val)
		if isKey {
			ph1 := allocPh()
			ph2 := allocPh()
			return builtPredicate{
				SQL:        fmt.Sprintf(`(%s = %s AND %s COLLATE "C" = %s::pg_catalog.bpchar)`, qCol, ph1, qCol, ph2),
				PreviewSQL: fmt.Sprintf(`(%s = %s AND %s COLLATE "C" = %s::pg_catalog.bpchar)`, qCol, lit, qCol, lit),
				Args:       []any{val, val},
			}, nil
		}
		ph := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf(`%s COLLATE "C" = %s::pg_catalog.bpchar`, qCol, ph),
			PreviewSQL: fmt.Sprintf(`%s COLLATE "C" = %s::pg_catalog.bpchar`, qCol, lit),
			Args:       []any{val},
		}, nil

	case driver.CompareSQLiteBinaryTypeof:
		val, sc, err := bindOriginalSQLiteValue(col.Detail.Name, orig, isKey)
		if err != nil {
			return builtPredicate{}, err
		}
		ph1 := allocPh()
		ph2 := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf("(%s COLLATE BINARY = %s AND typeof(%s) = %s)", qCol, ph1, qCol, ph2),
			PreviewSQL: fmt.Sprintf("(%s COLLATE BINARY = %s AND typeof(%s) = %s)", qCol, formatSQLPreviewLiteral(val), qCol, formatSQLPreviewLiteral(sc)),
			Args:       []any{val, sc},
		}, nil

	case driver.CompareOracleNumber:
		num, err := validateOracleNumberLiteral(col.Detail.Name, orig.Text)
		if err != nil {
			return builtPredicate{}, err
		}
		ph := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, ph),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, formatSQLPreviewLiteral(num)),
			Args:       []any{num},
		}, nil

	case driver.CompareOracleString, driver.CompareOracleChar:
		if orig.Text == "" {
			return builtPredicate{}, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("Oracle 字符列 %s 不存在非 NULL 的空字符串原值，请刷新表数据后重试", col.Detail.Name),
				"",
			)
		}
		val := orig.Text
		lit := formatSQLPreviewLiteral(val)
		if !col.Deterministic {
			if isKey {
				ph1 := allocPh()
				ph2 := allocPh()
				return builtPredicate{
					SQL:        fmt.Sprintf("(%s = %s AND %s COLLATE BINARY = %s)", qCol, ph1, qCol, ph2),
					PreviewSQL: fmt.Sprintf("(%s = %s AND %s COLLATE BINARY = %s)", qCol, lit, qCol, lit),
					Args:       []any{val, val},
				}, nil
			}
			ph := allocPh()
			return builtPredicate{
				SQL:        fmt.Sprintf("%s COLLATE BINARY = %s", qCol, ph),
				PreviewSQL: fmt.Sprintf("%s COLLATE BINARY = %s", qCol, lit),
				Args:       []any{val},
			}, nil
		}
		ph := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, ph),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, lit),
			Args:       []any{val},
		}, nil

	case driver.CompareOracleBool:
		b, err := parseOracleBoolLiteral(col.Detail.Name, orig.Text)
		if err != nil {
			return builtPredicate{}, err
		}
		ph := allocPh()
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, ph),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, formatSQLPreviewLiteral(b)),
			Args:       []any{b},
		}, nil

	case driver.CompareOracleDate:
		expr, err := buildOracleDateValueExpr(col.Detail.Name, orig.Text, allocPh)
		if err != nil {
			return builtPredicate{}, err
		}
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, expr.SQL),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, expr.PreviewSQL),
			Args:       expr.Args,
		}, nil

	case driver.CompareOracleTimestamp:
		expr, err := buildOracleTimestampValueExpr(col.Detail.Name, orig.Text, allocPh)
		if err != nil {
			return builtPredicate{}, err
		}
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, expr.SQL),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, expr.PreviewSQL),
			Args:       expr.Args,
		}, nil

	case driver.CompareOracleTimestampTZ:
		expr, err := buildOracleTimestampTZValueExpr(col.Detail.Name, orig.Text, allocPh)
		if err != nil {
			return builtPredicate{}, err
		}
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, expr.SQL),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, expr.PreviewSQL),
			Args:       expr.Args,
		}, nil

	case driver.CompareOracleTimestampLTZ:
		expr, err := buildOracleTimestampLTZValueExpr(col.Detail.Name, orig.Text, allocPh)
		if err != nil {
			return builtPredicate{}, err
		}
		return builtPredicate{
			SQL:        fmt.Sprintf("%s = %s", qCol, expr.SQL),
			PreviewSQL: fmt.Sprintf("%s = %s", qCol, expr.PreviewSQL),
			Args:       expr.Args,
		}, nil

	default:
		if isKey {
			return builtPredicate{}, dto.NewAppError(
				dto.ErrRowNotIdentifiable,
				fmt.Sprintf("稳定键列 %s 的类型不支持可靠比较", col.Detail.Name),
				"",
			)
		}
		return builtPredicate{}, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("列 %s 的类型首版暂不支持并发校验修改", col.Detail.Name),
			"",
		)
	}
}

type builtValueExpr struct {
	SQL        string
	PreviewSQL string
	Args       []any
}

// buildAssignExpr formats the right-hand value expression for UPDATE SET or INSERT VALUES.
// Non-Oracle dialects always emit a single bare placeholder; Oracle emits literal NULL for
// CellInputNull (avoiding untyped nil bind mismatches) and explicit NLS-independent SQL
// conversion wrappers for DATE/TIMESTAMP/TSTZ/TSLTZ values.
func buildAssignExpr(
	dialect dto.EngineType,
	col driver.WriteColumn,
	val dto.NewCellValue,
	boundVal any,
	nextParamIdx *int,
) (builtValueExpr, error) {
	allocPh := func() string {
		*nextParamIdx++
		return placeholder(dialect, *nextParamIdx)
	}

	if dialect != dto.EngineOracle {
		ph := allocPh()
		return builtValueExpr{
			SQL:        ph,
			PreviewSQL: formatSQLPreviewLiteral(boundVal),
			Args:       []any{boundVal},
		}, nil
	}

	if val.Mode == dto.CellInputNull {
		return builtValueExpr{
			SQL:        "NULL",
			PreviewSQL: "NULL",
		}, nil
	}

	switch col.CompareStrategy {
	case driver.CompareOracleDate:
		return buildOracleDateValueExpr(col.Detail.Name, val.Text, allocPh)
	case driver.CompareOracleTimestamp:
		return buildOracleTimestampValueExpr(col.Detail.Name, val.Text, allocPh)
	case driver.CompareOracleTimestampTZ:
		return buildOracleTimestampTZValueExpr(col.Detail.Name, val.Text, allocPh)
	case driver.CompareOracleTimestampLTZ:
		return buildOracleTimestampLTZValueExpr(col.Detail.Name, val.Text, allocPh)
	default:
		ph := allocPh()
		return builtValueExpr{
			SQL:        ph,
			PreviewSQL: formatSQLPreviewLiteral(boundVal),
			Args:       []any{boundVal},
		}, nil
	}
}

func bindOracleNewValue(col driver.WriteColumn, raw string) (any, error) {
	switch col.CompareStrategy {
	case driver.CompareOracleNumber:
		return validateOracleNumberLiteral(col.Detail.Name, raw)
	case driver.CompareOracleString, driver.CompareOracleChar:
		if raw == "" {
			return nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("Oracle 字符列 %s 的空字符串 \"\" 在数据库层等价于 NULL，为避免静默语义偏差，请显式使用 NULL 模式", col.Detail.Name),
				"oracle_empty_string_is_null",
			)
		}
		return raw, nil
	case driver.CompareOracleBool:
		return parseOracleBoolLiteral(col.Detail.Name, raw)
	case driver.CompareOracleDate:
		return parseOracleDateText(col.Detail.Name, raw)
	case driver.CompareOracleTimestamp:
		norm, _, err := parseOracleTimestampText(col.Detail.Name, raw)
		return norm, err
	case driver.CompareOracleTimestampTZ:
		if _, _, _, _, err := parseOracleTimestampTZText(col.Detail.Name, raw, true); err != nil {
			return nil, err
		}
		return strings.TrimSpace(raw), nil
	case driver.CompareOracleTimestampLTZ:
		if _, _, _, _, err := parseOracleTimestampTZText(col.Detail.Name, raw, false); err != nil {
			return nil, err
		}
		return strings.TrimSpace(raw), nil
	default:
		return nil, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("列 %s 的 Oracle 类型暂不支持网格写入", col.Detail.Name),
			string(col.CompareStrategy),
		)
	}
}

// parseCanonicalOracleNumber parses and validates an Oracle NUMBER decimal/scientific literal,
// returning its exact canonical form (neg, stripped mantissa digits, scientific exponent)
// without float64 conversion and enforcing Oracle's 20-byte base-100 mantissa alignment limit.
func parseCanonicalOracleNumber(colName, raw string) (trimmed string, neg bool, digits string, sciExp int, err error) {
	trimmed = strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, "", 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 不能为空，如需写入空值请使用 NULL 模式", colName), "")
	}
	s := trimmed
	if s[0] == '-' {
		neg = true
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return "", false, "", 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 的值 %q 格式无效", colName, raw), "")
	}

	var exp10 int
	if eIdx := strings.IndexAny(s, "eE"); eIdx >= 0 {
		parsedExp, parseErr := strconv.Atoi(s[eIdx+1:])
		if parseErr != nil {
			return "", false, "", 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 的指数格式无效: %q", colName, raw), "")
		}
		exp10 = parsedExp
		s = s[:eIdx]
	}

	var digitsBuf strings.Builder
	dotSeen := false
	fracDigits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if dotSeen {
				return "", false, "", 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 的值 %q 包含多个小数点", colName, raw), "")
			}
			dotSeen = true
			continue
		}
		if c < '0' || c > '9' {
			return "", false, "", 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 的值 %q 不是有效十进制数", colName, raw), "")
		}
		digitsBuf.WriteByte(c)
		if dotSeen {
			fracDigits++
		}
	}
	digits = digitsBuf.String()
	if digits == "" {
		return "", false, "", 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 数值列 %s 的值 %q 缺少有效数字", colName, raw), "")
	}
	exp10 -= fracDigits

	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return trimmed, false, "0", 0, nil
	}
	stripped := strings.TrimRight(digits, "0")
	exp10 += len(digits) - len(stripped)
	digits = stripped

	if len(digits) > 40 {
		return "", false, "", 0, dto.NewAppError(
			dto.ErrPrecisionUnsupported,
			fmt.Sprintf("Oracle 数值列 %s 的值 %q 超过 Oracle NUMBER 40 位有效数字上限", colName, raw),
			"",
		)
	}
	sciExp = exp10 + len(digits) - 1
	if sciExp < -130 || sciExp > 125 {
		return "", false, "", 0, dto.NewAppError(
			dto.ErrPrecisionUnsupported,
			fmt.Sprintf("Oracle 数值列 %s 的值 %q 超出 Oracle NUMBER 指数范围 [-130, 125]", colName, raw),
			"",
		)
	}
	// Mirror Oracle's base-100 mantissa byte alignment (20 pairs max):
	// even scientific exponents prepend a leading '0' to place the first digit in the units place.
	alignedDigits := len(digits)
	if sciExp%2 == 0 {
		alignedDigits++
	}
	if (alignedDigits+1)/2 > 20 {
		return "", false, "", 0, dto.NewAppError(
			dto.ErrPrecisionUnsupported,
			fmt.Sprintf("Oracle 数值列 %s 的值 %q 超出 Oracle NUMBER 20 字节尾数编码上限", colName, raw),
			"",
		)
	}
	return trimmed, neg, digits, sciExp, nil
}

// validateOracleNumberLiteral validates an exact decimal or scientific literal against
// Oracle NUMBER wire precision (<=40 significant digits, 20-byte base-100 alignment, exponent in [-130, 125]).
func validateOracleNumberLiteral(colName, raw string) (driver.OracleNumberParam, error) {
	trimmed, _, _, _, err := parseCanonicalOracleNumber(colName, raw)
	if err != nil {
		return "", err
	}
	return driver.OracleNumberParam(trimmed), nil
}

// equalOracleNumberValues compares two Oracle NUMBER decimal strings by exact canonical value
// (e.g. "10.50" == "10.5", "-0.0" == "0", "1e2" == "100").
func equalOracleNumberValues(colName, a, b string) bool {
	_, negA, digA, expA, errA := parseCanonicalOracleNumber(colName, a)
	if errA != nil {
		return false
	}
	_, negB, digB, expB, errB := parseCanonicalOracleNumber(colName, b)
	if errB != nil {
		return false
	}
	return negA == negB && digA == digB && expA == expB
}

func parseOracleBoolLiteral(colName, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("Oracle BOOLEAN 列 %s 仅接受 true 或 false，收到 %q", colName, raw),
			"",
		)
	}
}

func parseOracleDatePart(colName, s string) (string, error) {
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
	maxDay := oracleMaxDayOfMonth(year, month, neg)
	if day > maxDay {
		return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 日期列 %s 的日期无效: %q", colName, s), "")
	}
	if neg {
		return fmt.Sprintf("-%04d-%02d-%02d", year, month, day), nil
	}
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day), nil
}

func oracleMaxDayOfMonth(year, month int, bc bool) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if bc {
			// Oracle's historical BC calendar (4712 BC..1 BC) allows Feb 29 on BC leap years;
			// defer BC leap edge cases to Oracle while rejecting Feb 30/31.
			return 29
		}
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	default:
		return 31
	}
}

func parseOracleTimePart(colName, s string, allowFrac bool) (string, bool, error) {
	base := s
	frac := ""
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		if !allowFrac {
			return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle DATE 列 %s 不支持小数秒: %q", colName, s), "")
		}
		base = s[:dot]
		frac = s[dot+1:]
		if len(frac) == 0 {
			return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 的小数秒无效: %q", colName, s), "")
		}
		if len(frac) > 9 {
			return "", false, dto.NewAppError(dto.ErrPrecisionUnsupported, fmt.Sprintf("Oracle TIMESTAMP 列 %s 最多支持 9 位小数秒 (纳秒): %q", colName, s), "")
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

func parseOracleDateText(colName, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle DATE 列 %s 不能为空，如需写入空值请使用 NULL 模式", colName), "")
	}
	sepIdx := strings.IndexAny(s, " Tt")
	if sepIdx < 0 {
		d, err := parseOracleDatePart(colName, s)
		if err != nil {
			return "", err
		}
		return d + " 00:00:00", nil
	}
	d, err := parseOracleDatePart(colName, s[:sepIdx])
	if err != nil {
		return "", err
	}
	t, _, err := parseOracleTimePart(colName, strings.TrimSpace(s[sepIdx+1:]), false)
	if err != nil {
		return "", err
	}
	return d + " " + t, nil
}

func parseOracleTimestampText(colName, raw string) (string, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 不能为空，如需写入空值请使用 NULL 模式", colName), "")
	}
	sepIdx := strings.IndexAny(s, " Tt")
	if sepIdx < 0 {
		d, err := parseOracleDatePart(colName, s)
		if err != nil {
			return "", false, err
		}
		return d + " 00:00:00", false, nil
	}
	d, err := parseOracleDatePart(colName, s[:sepIdx])
	if err != nil {
		return "", false, err
	}
	t, hasFrac, err := parseOracleTimePart(colName, strings.TrimSpace(s[sepIdx+1:]), true)
	if err != nil {
		return "", false, err
	}
	return d + " " + t, hasFrac, nil
}

func isValidOracleTZOffset(tok string) (string, bool) {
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

func isValidOracleTZRegion(tok string) bool {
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

func parseOracleTimestampTZText(colName, raw string, requireZone bool) (dtBase string, hasFrac bool, offset string, region string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle TIMESTAMP 列 %s 不能为空，如需写入空值请使用 NULL 模式", colName), "")
	}
	// Normalize ISO compact 'T' and trailing 'Z' or compact '+HH:MM'/'-HH:MM' into whitespace-separated tokens.
	if tIdx := strings.IndexAny(s, "Tt"); tIdx > 0 && tIdx <= 11 {
		s = s[:tIdx] + " " + s[tIdx+1:]
	}
	fields := strings.Fields(s)
	if len(fields) == 2 {
		// Check compact ISO suffix attached to the time token: HH:MM:SS[.fff](Z|+HH:MM|-HH:MM)
		timeTok := fields[1]
		if strings.HasSuffix(timeTok, "Z") || strings.HasSuffix(timeTok, "z") {
			fields[1] = timeTok[:len(timeTok)-1]
			fields = append(fields, "+00:00")
		} else if len(timeTok) > 6 {
			suffix := timeTok[len(timeTok)-6:]
			if normOff, ok := isValidOracleTZOffset(suffix); ok {
				fields[1] = timeTok[:len(timeTok)-6]
				fields = append(fields, normOff)
			}
		}
	}
	if len(fields) < 2 || len(fields) > 4 {
		return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 格式无效: %q", colName, raw), "")
	}

	d, err := parseOracleDatePart(colName, fields[0])
	if err != nil {
		return "", false, "", "", err
	}
	t, hasFrac, err := parseOracleTimePart(colName, fields[1], true)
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
		if normOff, ok := isValidOracleTZOffset(fields[2]); ok {
			return dtBase, hasFrac, normOff, "", nil
		}
		if strings.HasPrefix(fields[2], "+") || strings.HasPrefix(fields[2], "-") {
			return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 的时区偏移无效: %q", colName, fields[2]), "")
		}
		if isValidOracleTZRegion(fields[2]) {
			return dtBase, hasFrac, "", fields[2], nil
		}
		return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 的时区无效: %q", colName, fields[2]), "")
	default: // len(fields) == 4: "<date> <time> <offset> <region>" (matches Oracle decode projection)
		normOff, ok := isValidOracleTZOffset(fields[2])
		if !ok || !isValidOracleTZRegion(fields[3]) {
			return "", false, "", "", dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("Oracle 带时区时间列 %s 的时区格式无效: %q", colName, raw), "")
		}
		return dtBase, hasFrac, normOff, fields[3], nil
	}
}

func oracleTimestampMask(hasFrac bool) string {
	if hasFrac {
		return "SYYYY-MM-DD HH24:MI:SS.FF9"
	}
	return "SYYYY-MM-DD HH24:MI:SS"
}

func buildOracleDateValueExpr(colName, raw string, allocPh func() string) (builtValueExpr, error) {
	norm, err := parseOracleDateText(colName, raw)
	if err != nil {
		return builtValueExpr{}, err
	}
	ph := allocPh()
	return builtValueExpr{
		SQL:        fmt.Sprintf("TO_DATE(%s, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')", ph),
		PreviewSQL: fmt.Sprintf("TO_DATE(%s, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')", formatSQLPreviewLiteral(norm)),
		Args:       []any{norm},
	}, nil
}

func buildOracleTimestampValueExpr(colName, raw string, allocPh func() string) (builtValueExpr, error) {
	norm, hasFrac, err := parseOracleTimestampText(colName, raw)
	if err != nil {
		return builtValueExpr{}, err
	}
	mask := oracleTimestampMask(hasFrac)
	ph := allocPh()
	return builtValueExpr{
		SQL:        fmt.Sprintf("TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN')", ph, mask),
		PreviewSQL: fmt.Sprintf("TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN')", formatSQLPreviewLiteral(norm), mask),
		Args:       []any{norm},
	}, nil
}

func buildOracleTimestampTZValueExpr(colName, raw string, allocPh func() string) (builtValueExpr, error) {
	dtBase, hasFrac, offset, region, err := parseOracleTimestampTZText(colName, raw, true)
	if err != nil {
		return builtValueExpr{}, err
	}
	mask := oracleTimestampMask(hasFrac)
	if offset != "" && region != "" {
		val := dtBase + " " + offset
		ph1 := allocPh()
		ph2 := allocPh()
		return builtValueExpr{
			SQL:        fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AT TIME ZONE %s", ph1, mask, ph2),
			PreviewSQL: fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AT TIME ZONE %s", formatSQLPreviewLiteral(val), mask, formatSQLPreviewLiteral(region)),
			Args:       []any{val, region},
		}, nil
	}
	if offset != "" {
		val := dtBase + " " + offset
		ph := allocPh()
		return builtValueExpr{
			SQL:        fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN')", ph, mask),
			PreviewSQL: fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN')", formatSQLPreviewLiteral(val), mask),
			Args:       []any{val},
		}, nil
	}
	val := dtBase + " " + region
	ph := allocPh()
	return builtValueExpr{
		SQL:        fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN')", ph, mask),
		PreviewSQL: fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN')", formatSQLPreviewLiteral(val), mask),
		Args:       []any{val},
	}, nil
}

func buildOracleTimestampLTZValueExpr(colName, raw string, allocPh func() string) (builtValueExpr, error) {
	dtBase, hasFrac, offset, region, err := parseOracleTimestampTZText(colName, raw, false)
	if err != nil {
		return builtValueExpr{}, err
	}
	mask := oracleTimestampMask(hasFrac)
	if offset != "" {
		val := dtBase + " " + offset
		ph := allocPh()
		return builtValueExpr{
			SQL:        fmt.Sprintf("CAST(TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", ph, mask),
			PreviewSQL: fmt.Sprintf("CAST(TO_TIMESTAMP_TZ(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", formatSQLPreviewLiteral(val), mask),
			Args:       []any{val},
		}, nil
	}
	if region != "" {
		val := dtBase + " " + region
		ph := allocPh()
		return builtValueExpr{
			SQL:        fmt.Sprintf("CAST(TO_TIMESTAMP_TZ(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", ph, mask),
			PreviewSQL: fmt.Sprintf("CAST(TO_TIMESTAMP_TZ(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", formatSQLPreviewLiteral(val), mask),
			Args:       []any{val},
		}, nil
	}
	ph := allocPh()
	return builtValueExpr{
		SQL:        fmt.Sprintf("CAST(TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", ph, mask),
		PreviewSQL: fmt.Sprintf("CAST(TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN') AS TIMESTAMP(9) WITH LOCAL TIME ZONE)", formatSQLPreviewLiteral(dtBase), mask),
		Args:       []any{dtBase},
	}, nil
}
