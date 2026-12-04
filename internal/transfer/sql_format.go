package transfer

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"hesper/internal/dto"
)

// QuoteIdent quotes a single SQL identifier segment for the given dialect.
func QuoteIdent(dialect dto.EngineType, ident string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
	default:
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
}

// QualifyTable returns the dialect-qualified table identifier for querying the source table
// during export (e.g. `db`.`table` for MySQL/MariaDB, "schema"."table" for PostgreSQL).
func QualifyTable(dialect dto.EngineType, db, schema, table string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		if db != "" {
			return QuoteIdent(dialect, db) + "." + QuoteIdent(dialect, table)
		}
		return QuoteIdent(dialect, table)
	case dto.EnginePostgres:
		if schema == "" {
			schema = "public"
		}
		return QuoteIdent(dialect, schema) + "." + QuoteIdent(dialect, table)
	case dto.EngineSQLite:
		return QuoteIdent(dialect, table)
	default:
		if schema != "" {
			return QuoteIdent(dialect, schema) + "." + QuoteIdent(dialect, table)
		}
		if db != "" {
			return QuoteIdent(dialect, db) + "." + QuoteIdent(dialect, table)
		}
		return QuoteIdent(dialect, table)
	}
}

// ExportTableIdent returns the table identifier emitted in exported DROP/INSERT SQL statements:
//   - MySQL / MariaDB: unqualified `table` matching SHOW CREATE TABLE so restoring into either
//     the same database or a different empty database targets the active connection database.
//   - PostgreSQL: explicit "schema"."table" matching pg_dump and CREATE TABLE / setval DDL.
//   - Oracle: explicit "OWNER"."TABLE" when schema/owner is set, else "TABLE".
//   - SQLite: unqualified "table" matching sqlite_master DDL.
func ExportTableIdent(dialect dto.EngineType, schema, table string) string {
	switch dialect {
	case dto.EnginePostgres:
		if schema == "" {
			schema = "public"
		}
		return QuoteIdent(dialect, schema) + "." + QuoteIdent(dialect, table)
	case dto.EngineOracle:
		if schema != "" {
			return QuoteIdent(dialect, schema) + "." + QuoteIdent(dialect, table)
		}
		return QuoteIdent(dialect, table)
	default:
		return QuoteIdent(dialect, table)
	}
}

// FormatCellLiteral formats one streamed database cell into a lossless, dialect-accurate
// SQL literal suitable for same-dialect round-trip import.
//
// Invariants:
//   - Truncated cells without a captured full-value blob in blobs fail closed (never emit truncated previews).
//   - Numeric values emit exact text verbatim (never passing through float64).
//   - SQLite cells with StorageClass == "text" are ALWAYS quoted as text literals.
//   - MySQL/MariaDB strings containing '\' or control chars use CONVERT(X'<utf8_hex>' USING utf8mb4)
//     so re-import is 100% lossless under both default sql_mode and NO_BACKSLASH_ESCAPES.
func FormatCellLiteral(dialect dto.EngineType, cell dto.CellValue, col dto.ColumnMeta, blobs map[string][]byte) (string, error) {
	if cell.Truncated && cell.StreamRef == "" {
		return "", dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的数据已被截断且缺少完整数据引用，已终止导出以避免数据丢失", col.Name),
			"",
		)
	}

	if cell.Kind == dto.KindNull {
		return "NULL", nil
	}

	// Authoritative SQLite storage-class handling prevents affinity/type drift on round-trip.
	if dialect == dto.EngineSQLite && cell.StorageClass != "" {
		switch strings.ToLower(cell.StorageClass) {
		case "null":
			return "NULL", nil
		case "text":
			text, err := resolveFullText(cell, col, blobs)
			if err != nil {
				return "", err
			}
			return formatSQLiteString(text), nil
		case "blob":
			raw, err := resolveFullBinary(cell, col, blobs)
			if err != nil {
				return "", err
			}
			return formatHexBinary(dialect, raw), nil
		case "integer", "real":
			text, err := resolveFullText(cell, col, blobs)
			if err != nil {
				return "", err
			}
			trimmed := strings.TrimSpace(text)
			if isValidSQLNumber(trimmed) {
				return trimmed, nil
			}
			return formatSQLiteString(text), nil
		}
	}

	// Oracle requires explicit NLS-independent DATE/TIMESTAMP functions, EMPTY_CLOB()/EMPTY_BLOB(),
	// HEXTORAW/TO_BLOB, and chunked TO_CLOB/TO_NCLOB literals.
	if dialect == dto.EngineOracle {
		return formatOracleCellLiteral(cell, col, blobs)
	}

	switch cell.Kind {
	case dto.KindBool:
		v := isTruthyBoolText(cell.Text)
		if dialect == dto.EnginePostgres {
			if v {
				return "TRUE", nil
			}
			return "FALSE", nil
		}
		if v {
			return "1", nil
		}
		return "0", nil

	case dto.KindBinary:
		raw, err := resolveFullBinary(cell, col, blobs)
		if err != nil {
			return "", err
		}
		return formatHexBinary(dialect, raw), nil

	case dto.KindInt, dto.KindBigInt, dto.KindDecimal, dto.KindFloat:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return "", err
		}
		trimmed := strings.TrimSpace(text)
		if isValidSQLNumber(trimmed) {
			return trimmed, nil
		}
		// Special values such as PostgreSQL 'NaN'/'Infinity'/'-Infinity' or SQLite text stored in
		// a numeric-affinity column must be quoted as string literals.
		return formatDialectString(dialect, text), nil

	default:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return "", err
		}
		return formatDialectString(dialect, text), nil
	}
}

func resolveFullText(cell dto.CellValue, col dto.ColumnMeta, blobs map[string][]byte) (string, error) {
	if cell.StreamRef != "" {
		raw, ok := blobs[cell.StreamRef]
		if !ok {
			if cell.Truncated {
				return "", dto.NewAppError(
					dto.ErrInternal,
					fmt.Sprintf("列 %s 的完整长文本缓冲区缺失，已终止导出以避免数据截断", col.Name),
					cell.StreamRef,
				)
			}
			return cell.Text, nil
		}
		return string(raw), nil
	}
	if cell.Truncated {
		return "", dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的数据已被截断且缺少完整数据引用，已终止导出", col.Name),
			"",
		)
	}
	return cell.Text, nil
}

func resolveFullBinary(cell dto.CellValue, col dto.ColumnMeta, blobs map[string][]byte) ([]byte, error) {
	if cell.StreamRef != "" {
		raw, ok := blobs[cell.StreamRef]
		if !ok {
			return nil, dto.NewAppError(
				dto.ErrInternal,
				fmt.Sprintf("列 %s 的完整二进制缓冲区缺失，已终止导出以避免数据截断", col.Name),
				cell.StreamRef,
			)
		}
		return raw, nil
	}
	if cell.Truncated {
		return nil, dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的二进制数据已被截断且缺少完整数据引用，已终止导出", col.Name),
			"",
		)
	}
	if cell.ByteLength == 0 && (cell.Text == "" || cell.Text == "0x" || cell.Text == "0X") {
		return nil, nil
	}
	hexPart := strings.TrimSpace(cell.Text)
	hexPart = strings.TrimPrefix(hexPart, "0x")
	hexPart = strings.TrimPrefix(hexPart, "0X")
	hexPart = strings.TrimPrefix(hexPart, `\x`)
	hexPart = strings.TrimPrefix(hexPart, `\X`)
	if hexPart == "" {
		return nil, nil
	}
	decoded, err := hex.DecodeString(hexPart)
	if err != nil {
		return nil, dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的二进制数据解码失败", col.Name),
			err.Error(),
		)
	}
	return decoded, nil
}

func formatHexBinary(dialect dto.EngineType, raw []byte) string {
	if dialect == dto.EnginePostgres {
		if len(raw) == 0 {
			return `E'\\x'`
		}
		return "decode('" + hex.EncodeToString(raw) + "', 'hex')"
	}
	if len(raw) == 0 {
		return "X''"
	}
	return "X'" + strings.ToUpper(hex.EncodeToString(raw)) + "'"
}

func formatDialectString(dialect dto.EngineType, s string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		return formatMySQLString(s)
	case dto.EnginePostgres:
		return formatPostgresString(s)
	case dto.EngineSQLite:
		return formatSQLiteString(s)
	default:
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
}

// formatMySQLString emits a NO_BACKSLASH_ESCAPES-independent literal for MySQL / MariaDB:
// plain strings without '\' or control bytes (< 0x20, 0x7f) use single quotes with '' escaping;
// strings containing '\' or control bytes use CONVERT(X'<utf8_hex>' USING utf8mb4).
func formatMySQLString(s string) string {
	if !needsMySQLHexEncoding(s) {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	return "CONVERT(X'" + strings.ToUpper(hex.EncodeToString([]byte(s))) + "' USING utf8mb4)"
}

func needsMySQLHexEncoding(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '\\' || b < 0x20 || b == 0x7f {
			return true
		}
	}
	return !utf8.ValidString(s)
}

// formatPostgresString emits a standard '...' string literal when s has no backslashes or control
// bytes, and an escape string E'...' whenever s contains '\' or control bytes so restore remains
// lossless even under standard_conforming_strings = off.
func formatPostgresString(s string) string {
	if !hasControlBytes(s) && !strings.ContainsRune(s, '\\') {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	sb.WriteString("E'")
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch b {
		case '\\':
			sb.WriteString(`\\`)
		case '\'':
			sb.WriteString("''")
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		case '\b':
			sb.WriteString(`\b`)
		case '\f':
			sb.WriteString(`\f`)
		default:
			if b < 0x20 || b == 0x7f {
				fmt.Fprintf(&sb, `\x%02x`, b)
			} else {
				sb.WriteByte(b)
			}
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

// FormatPostgresStringLiteral formats a PostgreSQL string literal that is safe under both
// standard_conforming_strings = on and off (e.g. for pg_catalog.setval regclass arguments).
func FormatPostgresStringLiteral(s string) string {
	return formatPostgresString(s)
}

const (
	sqliteMaxFlatConcatParts = 32
	sqliteMaxCharFuncArgs    = 64
)

// formatSQLiteString emits a single-quoted literal with '' escaping when s has no control bytes,
// or concatenates printable runs with SQLite's char(...) function when control bytes (\r, \n, \t, \0, etc.) appear.
// For large control-heavy strings that could exceed SQLite's SQLITE_MAX_EXPR_DEPTH (1000), it emits
// an O(log N)-depth balanced concatenation tree so restore is encoding-independent across UTF-8 and UTF-16.
func formatSQLiteString(s string) string {
	if !hasControlBytes(s) {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	var parts []string
	var textRun strings.Builder
	var ctrlCodes []string

	flushText := func() {
		if textRun.Len() == 0 {
			return
		}
		parts = append(parts, "'"+strings.ReplaceAll(textRun.String(), "'", "''")+"'")
		textRun.Reset()
	}
	flushCtrl := func() {
		if len(ctrlCodes) == 0 {
			return
		}
		parts = append(parts, "char("+strings.Join(ctrlCodes, ",")+")")
		ctrlCodes = ctrlCodes[:0]
	}

	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			flushText()
			ctrlCodes = append(ctrlCodes, strconv.Itoa(int(b)))
			if len(ctrlCodes) >= sqliteMaxCharFuncArgs {
				flushCtrl()
			}
		} else {
			flushCtrl()
			textRun.WriteByte(b)
		}
	}
	flushText()
	flushCtrl()
	if len(parts) == 0 {
		return "''"
	}
	if len(parts) <= sqliteMaxFlatConcatParts {
		return strings.Join(parts, " || ")
	}
	return joinSQLiteBalancedConcat(parts)
}

func joinSQLiteBalancedConcat(parts []string) string {
	if len(parts) == 0 {
		return "''"
	}
	if len(parts) == 1 {
		return parts[0]
	}
	mid := len(parts) / 2
	return "(" + joinSQLiteBalancedConcat(parts[:mid]) + " || " + joinSQLiteBalancedConcat(parts[mid:]) + ")"
}

func hasControlBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isTruthyBoolText(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// isValidSQLNumber checks whether s is an exact, well-formed SQL numeric literal
// (optional +/-, digits with optional decimal point and optional exponent) with zero float64 conversion.
func isValidSQLNumber(s string) bool {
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
	intDigits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		intDigits++
		i++
	}
	fracDigits := 0
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			fracDigits++
			i++
		}
	}
	if intDigits == 0 && fracDigits == 0 {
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

// FormatSingleQuotedLiteral formats a simple SQL single-quoted string literal (for setval / sqlite_sequence).
func FormatSingleQuotedLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

const (
	oracleMaxRawChunkBytes   = 1500
	oracleMaxStrChunkBytes   = 1000
	oracleMaxInlineCLOBBytes = 32 * 1024
)

func isOracleBLOBType(dbType string) bool {
	return strings.EqualFold(strings.TrimSpace(dbType), "BLOB")
}

func isOracleCLOBType(dbType string) bool {
	u := strings.ToUpper(strings.TrimSpace(dbType))
	return u == "CLOB" || u == "NCLOB"
}

func isOracleNCLOBType(dbType string) bool {
	return strings.EqualFold(strings.TrimSpace(dbType), "NCLOB")
}

func formatOracleCellLiteral(cell dto.CellValue, col dto.ColumnMeta, blobs map[string][]byte) (string, error) {
	upperType := strings.ToUpper(strings.TrimSpace(col.DatabaseType))

	switch cell.Kind {
	case dto.KindBool:
		if isTruthyBoolText(cell.Text) {
			return "TRUE", nil
		}
		return "FALSE", nil

	case dto.KindBinary:
		raw, err := resolveFullBinary(cell, col, blobs)
		if err != nil {
			return "", err
		}
		if isOracleBLOBType(upperType) {
			if len(raw) == 0 {
				return "EMPTY_BLOB()", nil
			}
			if len(raw) > oracleMaxRawChunkBytes {
				return "", dto.NewAppError(
					dto.ErrInternal,
					fmt.Sprintf("列 %s 的 BLOB 超过单条内联字面量上限 (%d 字节)，应使用 PL/SQL DBMS_LOB 块写出", col.Name, oracleMaxRawChunkBytes),
					"",
				)
			}
			return "TO_BLOB(HEXTORAW('" + strings.ToUpper(hex.EncodeToString(raw)) + "'))", nil
		}
		if len(raw) == 0 {
			return "NULL", nil
		}
		return "HEXTORAW('" + strings.ToUpper(hex.EncodeToString(raw)) + "')", nil

	case dto.KindInt, dto.KindBigInt, dto.KindDecimal, dto.KindFloat:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return "", err
		}
		trimmed := strings.TrimSpace(text)
		if isValidSQLNumber(trimmed) {
			return trimmed, nil
		}
		switch strings.ToLower(trimmed) {
		case "nan":
			if upperType == "BINARY_FLOAT" {
				return "BINARY_FLOAT_NAN", nil
			}
			return "BINARY_DOUBLE_NAN", nil
		case "inf", "+inf", "infinity", "+infinity":
			if upperType == "BINARY_FLOAT" {
				return "BINARY_FLOAT_INFINITY", nil
			}
			return "BINARY_DOUBLE_INFINITY", nil
		case "-inf", "-infinity":
			if upperType == "BINARY_FLOAT" {
				return "-BINARY_FLOAT_INFINITY", nil
			}
			return "-BINARY_DOUBLE_INFINITY", nil
		}
		return formatOracleVarcharLiteral(text), nil

	case dto.KindDateTime:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return "", err
		}
		return formatOracleDateTimeLiteral(text, upperType), nil

	default:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return "", err
		}
		if isOracleCLOBType(upperType) {
			if len(text) == 0 {
				return "EMPTY_CLOB()", nil
			}
			return formatOracleInlineCLOBLiteral(text, isOracleNCLOBType(upperType)), nil
		}
		if strings.HasPrefix(upperType, "INTERVAL YEAR") {
			return "TO_YMINTERVAL(" + FormatSingleQuotedLiteral(strings.TrimSpace(text)) + ")", nil
		}
		if strings.HasPrefix(upperType, "INTERVAL DAY") {
			return "TO_DSINTERVAL(" + FormatSingleQuotedLiteral(strings.TrimSpace(text)) + ")", nil
		}
		return formatOracleVarcharLiteral(text), nil
	}
}

func formatOracleVarcharLiteral(s string) string {
	if s == "" {
		return "''"
	}
	if !hasControlBytes(s) {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	var parts []string
	var textRun strings.Builder
	flushText := func() {
		if textRun.Len() == 0 {
			return
		}
		parts = append(parts, "'"+strings.ReplaceAll(textRun.String(), "'", "''")+"'")
		textRun.Reset()
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			flushText()
			parts = append(parts, "CHR("+strconv.Itoa(int(b))+")")
		} else {
			textRun.WriteByte(b)
		}
	}
	flushText()
	if len(parts) == 0 {
		return "''"
	}
	return strings.Join(parts, " || ")
}

func splitOracleUTF8Chunks(s string, maxBytes int) []string {
	if len(s) <= maxBytes {
		return []string{s}
	}
	var chunks []string
	start := 0
	for start < len(s) {
		end := start + maxBytes
		if end >= len(s) {
			chunks = append(chunks, s[start:])
			break
		}
		// Never split mid-UTF-8 rune.
		for end > start && !utf8.RuneStart(s[end]) {
			end--
		}
		if end == start {
			_, sz := utf8.DecodeRuneInString(s[start:])
			if sz <= 0 {
				sz = 1
			}
			end = start + sz
		}
		chunks = append(chunks, s[start:end])
		start = end
	}
	return chunks
}

func formatOracleInlineCLOBLiteral(s string, isNCLOB bool) string {
	fn := "TO_CLOB"
	if isNCLOB {
		fn = "TO_NCLOB"
	}
	chunks := splitOracleUTF8Chunks(s, oracleMaxStrChunkBytes)
	parts := make([]string, len(chunks))
	for i, ch := range chunks {
		parts[i] = fn + "(" + formatOracleVarcharLiteral(ch) + ")"
	}
	return strings.Join(parts, " || ")
}

func formatOracleDateTimeLiteral(rawText, upperType string) string {
	s := strings.TrimSpace(rawText)
	if s == "" {
		return "NULL"
	}
	yearFmt := "YYYY"
	if strings.HasPrefix(s, "-") {
		yearFmt = "SYYYY"
	}
	if upperType == "DATE" {
		return fmt.Sprintf("TO_DATE(%s, '%s-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')", FormatSingleQuotedLiteral(s), yearFmt)
	}

	isLTZ := strings.Contains(upperType, "LOCAL TIME ZONE")
	isTZ := !isLTZ && strings.Contains(upperType, "TIME ZONE")

	if isLTZ || isTZ {
		fields := strings.Fields(s)
		// Expected shapes:
		//   [date, time, tz]           -> e.g. 2026-07-01 10:00:00.123456 +05:30 or America/New_York
		//   [date, time, offset, tzr]  -> decode.go TZH:TZM TZR shape; pass date+time+tzr to avoid ORA-01810
		if len(fields) >= 3 {
			datePart := fields[0]
			timePart := fields[1]
			tzPart := fields[2]
			if len(fields) >= 4 && (strings.HasPrefix(tzPart, "+") || strings.HasPrefix(tzPart, "-")) {
				tzPart = fields[3]
			}
			tsFmt := oracleTimestampFormat(yearFmt, timePart)
			tzFmt := "TZR"
			if strings.HasPrefix(tzPart, "+") || strings.HasPrefix(tzPart, "-") {
				tzFmt = "TZH:TZM"
			}
			lit := FormatSingleQuotedLiteral(datePart + " " + timePart + " " + tzPart)
			expr := fmt.Sprintf("TO_TIMESTAMP_TZ(%s, '%s %s', 'NLS_CALENDAR=GREGORIAN')", lit, tsFmt, tzFmt)
			if isLTZ {
				return "CAST(" + expr + " AS TIMESTAMP WITH LOCAL TIME ZONE)"
			}
			return expr
		}
	}

	// Plain TIMESTAMP (or fallback when timezone token absent).
	fields := strings.Fields(s)
	timePart := ""
	if len(fields) >= 2 {
		timePart = fields[1]
	}
	tsFmt := oracleTimestampFormat(yearFmt, timePart)
	return fmt.Sprintf("TO_TIMESTAMP(%s, '%s', 'NLS_CALENDAR=GREGORIAN')", FormatSingleQuotedLiteral(s), tsFmt)
}

func oracleTimestampFormat(yearFmt, timePart string) string {
	base := yearFmt + "-MM-DD HH24:MI:SS"
	if dot := strings.IndexByte(timePart, '.'); dot >= 0 && dot+1 < len(timePart) {
		frac := len(timePart) - dot - 1
		if frac > 9 {
			frac = 9
		}
		if frac > 0 {
			return fmt.Sprintf("%s.FF%d", base, frac)
		}
	}
	return base
}

type oracleLOBVar struct {
	varName string
	isBLOB  bool
	isNCLOB bool
	raw     []byte
	text    string
}

// formatOracleRowStatement builds either a plain single-row INSERT statement or, when any
// BLOB exceeds 1500 bytes or any CLOB/NCLOB exceeds 32 KiB, a self-contained PL/SQL DECLARE
// block using DBMS_LOB.CREATETEMPORARY + DBMS_LOB.APPEND terminated by a standalone "/" line.
func formatOracleRowStatement(
	emitTbl, colList string,
	row []dto.CellValue,
	cols []dto.ColumnMeta,
	blobs map[string][]byte,
) (string, error) {
	var lobVars []oracleLOBVar
	valExprs := make([]string, len(cols))

	for i, col := range cols {
		cell := row[i]
		if cell.Truncated && cell.StreamRef == "" {
			return "", dto.NewAppError(
				dto.ErrInternal,
				fmt.Sprintf("列 %s 的数据已被截断且缺少完整数据引用，已终止导出以避免数据丢失", col.Name),
				"",
			)
		}
		if cell.Kind == dto.KindNull {
			valExprs[i] = "NULL"
			continue
		}
		upperType := strings.ToUpper(strings.TrimSpace(col.DatabaseType))
		if cell.Kind == dto.KindBinary && isOracleBLOBType(upperType) {
			raw, err := resolveFullBinary(cell, col, blobs)
			if err != nil {
				return "", err
			}
			if len(raw) > oracleMaxRawChunkBytes {
				vn := fmt.Sprintf("v_lob_%d", len(lobVars))
				lobVars = append(lobVars, oracleLOBVar{varName: vn, isBLOB: true, raw: raw})
				valExprs[i] = vn
				continue
			}
		} else if isOracleCLOBType(upperType) {
			text, err := resolveFullText(cell, col, blobs)
			if err != nil {
				return "", err
			}
			if len(text) > oracleMaxInlineCLOBBytes {
				vn := fmt.Sprintf("v_lob_%d", len(lobVars))
				lobVars = append(lobVars, oracleLOBVar{varName: vn, isNCLOB: isOracleNCLOBType(upperType), text: text})
				valExprs[i] = vn
				continue
			}
		}
		lit, err := formatOracleCellLiteral(cell, col, blobs)
		if err != nil {
			return "", err
		}
		valExprs[i] = lit
	}

	insertStmt := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);", emitTbl, colList, strings.Join(valExprs, ", "))
	if len(lobVars) == 0 {
		return insertStmt + "\n", nil
	}

	var sb strings.Builder
	sb.WriteString("DECLARE\n")
	for _, lv := range lobVars {
		switch {
		case lv.isBLOB:
			fmt.Fprintf(&sb, "  %s BLOB;\n", lv.varName)
		case lv.isNCLOB:
			fmt.Fprintf(&sb, "  %s NCLOB;\n", lv.varName)
		default:
			fmt.Fprintf(&sb, "  %s CLOB;\n", lv.varName)
		}
	}
	sb.WriteString("BEGIN\n")
	for _, lv := range lobVars {
		fmt.Fprintf(&sb, "  SYS.DBMS_LOB.CREATETEMPORARY(%s, TRUE, SYS.DBMS_LOB.CALL);\n", lv.varName)
		if lv.isBLOB {
			for off := 0; off < len(lv.raw); off += oracleMaxRawChunkBytes {
				end := off + oracleMaxRawChunkBytes
				if end > len(lv.raw) {
					end = len(lv.raw)
				}
				chunk := lv.raw[off:end]
				fmt.Fprintf(&sb, "  SYS.DBMS_LOB.WRITEAPPEND(%s, %d, HEXTORAW('%s'));\n",
					lv.varName, len(chunk), strings.ToUpper(hex.EncodeToString(chunk)))
			}
		} else {
			fn := "TO_CLOB"
			if lv.isNCLOB {
				fn = "TO_NCLOB"
			}
			for _, ch := range splitOracleUTF8Chunks(lv.text, oracleMaxStrChunkBytes) {
				fmt.Fprintf(&sb, "  SYS.DBMS_LOB.APPEND(%s, %s(%s));\n", lv.varName, fn, formatOracleVarcharLiteral(ch))
			}
		}
	}
	fmt.Fprintf(&sb, "  %s\n", insertStmt)
	for _, lv := range lobVars {
		fmt.Fprintf(&sb, "  SYS.DBMS_LOB.FREETEMPORARY(%s);\n", lv.varName)
	}
	sb.WriteString("EXCEPTION\n  WHEN OTHERS THEN\n")
	for _, lv := range lobVars {
		fmt.Fprintf(&sb, "    IF %s IS NOT NULL AND SYS.DBMS_LOB.ISTEMPORARY(%s) = 1 THEN SYS.DBMS_LOB.FREETEMPORARY(%s); END IF;\n", lv.varName, lv.varName, lv.varName)
	}
	sb.WriteString("    RAISE;\nEND;\n/\n")
	return sb.String(), nil
}
