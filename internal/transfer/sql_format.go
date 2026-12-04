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
//   - SQLite: unqualified "table" matching sqlite_master DDL.
func ExportTableIdent(dialect dto.EngineType, schema, table string) string {
	switch dialect {
	case dto.EnginePostgres:
		if schema == "" {
			schema = "public"
		}
		return QuoteIdent(dialect, schema) + "." + QuoteIdent(dialect, table)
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
