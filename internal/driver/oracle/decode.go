package oracle

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	oracleReadOnlyReason     = "Oracle 当前版本仅支持只读浏览与受限查询，暂不支持网格写入"
	oracleClientReadOnlyNote = "当前连接已开启只读保护模式"
	oracleNoKeyNote          = "该表无主键或非空唯一键，实时翻页无法保证稳定排序"
	oracleBinPreviewLen      = 64
	oracleTextTruncLimit     = 64 * 1024
	maxOracleRawBytes        = 32767
)

// quoteOracleIdent double-quotes one Oracle identifier segment verbatim without trimming whitespace.
// Rejects empty identifiers and embedded NUL bytes.
func quoteOracleIdent(ident string) (string, error) {
	if ident == "" {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "Oracle 标识符不能为空", "")
	}
	if strings.IndexByte(ident, 0) >= 0 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "Oracle 标识符包含非法空字节", "")
	}
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`, nil
}

// oracleColumnSpec captures dictionary-verified structural and projection metadata for one column.
type oracleColumnSpec struct {
	Detail            dto.ColumnDetail
	BaseType          string
	DataTypeOwner     string
	DataLength        int64
	ZeroLength        bool
	Precision         sql.NullInt64
	Scale             sql.NullInt64
	Virtual           bool
	Supported         bool
	UnsupportedReason string
	ValueKind         dto.ValueKind
	Sortable          bool
	TimestampScale    int
	ProjectionKind    oracleProjectionKind
}

type oracleProjectionKind uint8

const (
	projDirect oracleProjectionKind = iota
	projDate
	projTimestamp
	projTimestampTZ
	projTimestampLTZ
	projInterval
	projZeroLenChar
	projZeroLenNChar
	projZeroLenRaw
)

func isZeroLenProj(k oracleProjectionKind) bool {
	return k == projZeroLenChar || k == projZeroLenNChar || k == projZeroLenRaw
}

func (s oracleColumnSpec) projectionExpr(quotedCol string) string {
	switch s.ProjectionKind {
	case projDate:
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE LTRIM(TO_CHAR(%s, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')) END", quotedCol, quotedCol)
	case projTimestamp:
		fmtStr := timestampFormatModel(s.TimestampScale)
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE LTRIM(TO_CHAR(%s, '%s', 'NLS_CALENDAR=GREGORIAN')) END", quotedCol, quotedCol, fmtStr)
	case projTimestampTZ:
		fmtStr := timestampFormatModel(s.TimestampScale)
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL WHEN SUBSTR(TO_CHAR(%s, 'TZR'), 1, 1) IN ('+', '-') THEN LTRIM(TO_CHAR(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN')) ELSE LTRIM(TO_CHAR(%s, '%s TZH:TZM TZR', 'NLS_CALENDAR=GREGORIAN')) END",
			quotedCol, quotedCol, quotedCol, fmtStr, quotedCol, fmtStr)
	case projTimestampLTZ:
		fmtStr := timestampFormatModel(s.TimestampScale)
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE LTRIM(TO_CHAR(%s, '%s', 'NLS_CALENDAR=GREGORIAN')) || ' ' || SESSIONTIMEZONE END", quotedCol, quotedCol, fmtStr)
	case projInterval:
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE TO_CHAR(%s) END", quotedCol, quotedCol)
	case projZeroLenChar:
		// Work around go-ora/v3 BasicRead skipping GetClr() when MaxLen == 0 (e.g. Oracle view CHAR(0) from ''),
		// which leaves the 0x00 NULL byte unread and desynchronizes the TTC wire stream.
		return fmt.Sprintf("CAST(%s AS VARCHAR2(1))", quotedCol)
	case projZeroLenNChar:
		return fmt.Sprintf("CAST(%s AS NVARCHAR2(1))", quotedCol)
	case projZeroLenRaw:
		return fmt.Sprintf("CAST(%s AS RAW(1))", quotedCol)
	default:
		return quotedCol
	}
}

func timestampFormatModel(scale int) string {
	if scale <= 0 {
		return "SYYYY-MM-DD HH24:MI:SS"
	}
	if scale > 9 {
		scale = 9
	}
	return fmt.Sprintf("SYYYY-MM-DD HH24:MI:SS.FF%d", scale)
}

func parseTimestampScale(dataType string, fallback sql.NullInt64) int {
	if open := strings.IndexByte(dataType, '('); open >= 0 {
		if closeIdx := strings.IndexByte(dataType[open+1:], ')'); closeIdx > 0 {
			if n, err := strconv.Atoi(strings.TrimSpace(dataType[open+1 : open+1+closeIdx])); err == nil && n >= 0 && n <= 9 {
				return n
			}
		}
	}
	if fallback.Valid && fallback.Int64 >= 0 && fallback.Int64 <= 9 {
		return int(fallback.Int64)
	}
	return 6
}

func formatOracleColumnType(dataType string, dataLength, precision, scale, charLength sql.NullInt64, charUsed sql.NullString) string {
	upper := strings.ToUpper(dataType)
	switch upper {
	case "NUMBER":
		if precision.Valid {
			if scale.Valid && scale.Int64 != 0 {
				return fmt.Sprintf("NUMBER(%d,%d)", precision.Int64, scale.Int64)
			}
			return fmt.Sprintf("NUMBER(%d)", precision.Int64)
		}
		if scale.Valid && scale.Int64 == 0 {
			return "NUMBER(*,0)"
		}
		return "NUMBER"
	case "FLOAT":
		if precision.Valid {
			return fmt.Sprintf("FLOAT(%d)", precision.Int64)
		}
		return "FLOAT"
	case "VARCHAR2", "CHAR":
		if charLength.Valid && charLength.Int64 > 0 {
			unit := "BYTE"
			if strings.EqualFold(charUsed.String, "C") {
				unit = "CHAR"
			}
			return fmt.Sprintf("%s(%d %s)", upper, charLength.Int64, unit)
		}
		if dataLength.Valid && dataLength.Int64 > 0 {
			return fmt.Sprintf("%s(%d)", upper, dataLength.Int64)
		}
		return upper
	case "NVARCHAR2", "NCHAR":
		if charLength.Valid && charLength.Int64 > 0 {
			return fmt.Sprintf("%s(%d)", upper, charLength.Int64)
		}
		if dataLength.Valid && dataLength.Int64 > 0 {
			return fmt.Sprintf("%s(%d)", upper, dataLength.Int64)
		}
		return upper
	case "RAW":
		if dataLength.Valid && dataLength.Int64 > 0 {
			return fmt.Sprintf("RAW(%d)", dataLength.Int64)
		}
		return "RAW"
	default:
		return dataType
	}
}

func classifyOracleColumn(spec *oracleColumnSpec) {
	upper := strings.ToUpper(spec.BaseType)
	if spec.Virtual {
		spec.Supported = false
		spec.Sortable = false
		spec.ValueKind = dto.KindString
		spec.UnsupportedReason = fmt.Sprintf("列 %q 为虚拟列 (可能触发服务端表达式或自定义函数)，受限只读模式暂不支持读取", spec.Detail.Name)
		return
	}
	if spec.DataTypeOwner != "" {
		spec.Supported = false
		spec.Sortable = false
		spec.ValueKind = dto.KindString
		spec.UnsupportedReason = fmt.Sprintf("列 %q 的类型 %s.%s (对象/自定义/扩展类型) 暂不支持在受限只读模式中投影", spec.Detail.Name, spec.DataTypeOwner, spec.BaseType)
		return
	}

	switch {
	case upper == "NUMBER":
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projDirect
		if spec.Precision.Valid && spec.Scale.Valid && spec.Scale.Int64 == 0 {
			if spec.Precision.Int64 <= 9 {
				spec.ValueKind = dto.KindInt
			} else if spec.Precision.Int64 <= 18 {
				spec.ValueKind = dto.KindBigInt
			} else {
				spec.ValueKind = dto.KindDecimal
			}
		} else {
			spec.ValueKind = dto.KindDecimal
		}
	case upper == "FLOAT":
		// Oracle FLOAT(p) is a NUMBER subtype, never binary float64.
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projDirect
		spec.ValueKind = dto.KindDecimal
	case upper == "BINARY_FLOAT" || upper == "BINARY_DOUBLE":
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projDirect
		spec.ValueKind = dto.KindFloat
	case upper == "CHAR" || upper == "VARCHAR2":
		spec.Supported = true
		spec.Sortable = true
		if spec.ZeroLength {
			spec.ProjectionKind = projZeroLenChar
		} else {
			spec.ProjectionKind = projDirect
		}
		spec.ValueKind = dto.KindString
	case upper == "NCHAR" || upper == "NVARCHAR2":
		spec.Supported = true
		spec.Sortable = true
		if spec.ZeroLength {
			spec.ProjectionKind = projZeroLenNChar
		} else {
			spec.ProjectionKind = projDirect
		}
		spec.ValueKind = dto.KindString
	case upper == "BOOLEAN":
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projDirect
		spec.ValueKind = dto.KindBool
	case upper == "DATE":
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projDate
		spec.ValueKind = dto.KindDateTime
	case strings.HasPrefix(upper, "TIMESTAMP"):
		spec.Supported = true
		spec.Sortable = true
		spec.TimestampScale = parseTimestampScale(upper, spec.Scale)
		spec.ValueKind = dto.KindDateTime
		switch {
		case strings.Contains(upper, "WITH LOCAL TIME ZONE"):
			spec.ProjectionKind = projTimestampLTZ
		case strings.Contains(upper, "WITH TIME ZONE"):
			spec.ProjectionKind = projTimestampTZ
		default:
			spec.ProjectionKind = projTimestamp
		}
	case strings.HasPrefix(upper, "INTERVAL "):
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projInterval
		spec.ValueKind = dto.KindString
	case upper == "RAW":
		if spec.DataLength > maxOracleRawBytes {
			spec.Supported = false
			spec.Sortable = false
			spec.ValueKind = dto.KindBinary
			spec.UnsupportedReason = fmt.Sprintf("列 %q 的 RAW 长度 (%d) 超过有界读取上限", spec.Detail.Name, spec.DataLength)
			return
		}
		spec.Supported = true
		spec.Sortable = true
		if spec.ZeroLength {
			spec.ProjectionKind = projZeroLenRaw
		} else {
			spec.ProjectionKind = projDirect
		}
		spec.ValueKind = dto.KindBinary
	case upper == "ROWID" || upper == "UROWID":
		spec.Supported = true
		spec.Sortable = true
		spec.ProjectionKind = projDirect
		spec.ValueKind = dto.KindString
	case upper == "CLOB" || upper == "NCLOB" || upper == "BLOB" || upper == "BFILE" ||
		upper == "LONG" || upper == "LONG RAW" || upper == "XMLTYPE" ||
		upper == "JSON" || upper == "VECTOR" || upper == "ANYDATA" || upper == "REF":
		spec.Supported = false
		spec.Sortable = false
		if upper == "BLOB" || upper == "LONG RAW" || upper == "BFILE" {
			spec.ValueKind = dto.KindBinary
		} else if upper == "JSON" {
			spec.ValueKind = dto.KindJSON
		} else {
			spec.ValueKind = dto.KindString
		}
		spec.UnsupportedReason = fmt.Sprintf("列 %q 的类型 %s 暂不支持在首版受限只读模式中直接读取，请显式选择普通标量列", spec.Detail.Name, spec.BaseType)
	default:
		spec.Supported = false
		spec.Sortable = false
		spec.ValueKind = dto.KindString
		spec.UnsupportedReason = fmt.Sprintf("列 %q 的 Oracle 类型 %s 暂未纳入受限只读模式支持范围", spec.Detail.Name, spec.BaseType)
	}
}

// encodeOracleNumberLiteral encodes an exact decimal/scientific string literal directly into
// Oracle's binary NUMBER wire representation without float64 conversion and without depending
// on session NLS_NUMERIC_CHARACTERS. It also avoids go-ora's negative >20-digit sentinel bug.
func encodeOracleNumberLiteral(raw string) (oraTypes.Number, error) {
	var num oraTypes.Number
	num.SetDataType(oraTypes.NUMBER)

	s := strings.TrimSpace(raw)
	if s == "" {
		return num, fmt.Errorf("empty Oracle numeric literal")
	}
	negative := false
	if s[0] == '-' {
		negative = true
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return num, fmt.Errorf("invalid Oracle numeric literal %q", raw)
	}

	var exp10 int
	if eIdx := strings.IndexAny(s, "eE"); eIdx >= 0 {
		parsedExp, err := strconv.Atoi(s[eIdx+1:])
		if err != nil {
			return num, fmt.Errorf("invalid exponent in Oracle numeric literal %q", raw)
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
				return num, fmt.Errorf("multiple decimal points in %q", raw)
			}
			dotSeen = true
			continue
		}
		if c < '0' || c > '9' {
			return num, fmt.Errorf("invalid digit in Oracle numeric literal %q", raw)
		}
		digitsBuf.WriteByte(c)
		if dotSeen {
			fracDigits++
		}
	}
	digits := digitsBuf.String()
	if digits == "" {
		return num, fmt.Errorf("no digits in Oracle numeric literal %q", raw)
	}
	exp10 -= fracDigits

	// Strip leading zeros
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		num.SetBytes([]byte{0x80})
		return num, nil
	}
	// Strip trailing zeros and adjust exponent
	trimmed := strings.TrimRight(digits, "0")
	exp10 += len(digits) - len(trimmed)
	digits = trimmed

	if len(digits) > 40 {
		return num, fmt.Errorf("Oracle NUMBER literal exceeds 40 significant digits")
	}

	// Scientific exponent: value = d0.d1... * 10^sciExp.
	sciExp := exp10 + len(digits) - 1
	if sciExp < -130 || sciExp > 125 {
		return num, fmt.Errorf("Oracle NUMBER literal exponent %d out of range [-130, 125]", sciExp)
	}

	// Align digits to base-100 pairs: if sciExp is even, d0 sits in the units place of the first
	// base-100 byte (so prepend '0'); if sciExp is odd, d0 sits in the tens place.
	if sciExp%2 == 0 {
		digits = "0" + digits
	}
	if len(digits)%2 == 1 {
		digits += "0"
	}
	pairCount := len(digits) / 2
	if pairCount > 20 {
		return num, fmt.Errorf("Oracle NUMBER literal exceeds 20 base-100 mantissa bytes")
	}

	// Base-100 exponent: floor(sciExp / 2) + 1.
	base100Exp := sciExp / 2
	if sciExp < 0 && sciExp%2 != 0 {
		base100Exp--
	}
	base100Exp++
	if base100Exp < -64 || base100Exp > 63 {
		return num, fmt.Errorf("Oracle NUMBER base-100 exponent %d out of range", base100Exp)
	}

	// Wire size: 1 exponent byte + pairCount mantissa bytes (+ 1 trailing 0x66 for negative < 20 pairs).
	size := 1 + pairCount
	needNegSentinel := negative && pairCount < 20
	if needNegSentinel {
		size++
	}
	wire := make([]byte, size)
	if negative {
		wire[0] = byte(base100Exp+64) ^ 0x7f
	} else {
		wire[0] = byte(base100Exp+64) | 0x80
	}
	for p := 0; p < pairCount; p++ {
		val := (digits[2*p]-'0')*10 + (digits[2*p+1] - '0')
		if negative {
			wire[1+p] = (100 - val) + 1
		} else {
			wire[1+p] = val + 1
		}
	}
	if needNegSentinel {
		wire[size-1] = 0x66
	}

	num.SetBytes(wire)
	return num, nil
}

func decodeOracleCell(col dto.ColumnMeta, raw any, registerBlob driver.BlobRegistrar) dto.CellValue {
	if raw == nil {
		return dto.CellValue{Kind: dto.KindNull}
	}
	switch v := raw.(type) {
	case string:
		kind := col.Kind
		if kind == "" {
			kind = dto.KindString
		}
		if kind == dto.KindDecimal || kind == dto.KindInt || kind == dto.KindBigInt {
			// Preserve exact lossless decimal text from go-ora Number.String(); never round via float64.
			return dto.CellValue{Kind: kind, Text: v}
		}
		if kind == dto.KindDateTime {
			return dto.CellValue{Kind: dto.KindDateTime, Text: v}
		}
		if len(v) > oracleTextTruncLimit {
			b := []byte(v)
			var streamRef string
			if registerBlob != nil {
				streamRef = registerBlob("text/plain; charset=utf-8", col.Name+".txt", b)
			}
			return dto.CellValue{
				Kind:       kind,
				Text:       truncateOracleUTF8(b, oracleTextTruncLimit),
				Truncated:  true,
				ByteLength: int64(len(b)),
				StreamRef:  streamRef,
			}
		}
		return dto.CellValue{Kind: kind, Text: v}
	case []byte:
		if col.Kind == dto.KindBinary {
			previewN := len(v)
			truncated := false
			if previewN > oracleBinPreviewLen {
				previewN = oracleBinPreviewLen
				truncated = true
			}
			var streamRef string
			if registerBlob != nil && len(v) > 0 {
				cp := make([]byte, len(v))
				copy(cp, v)
				streamRef = registerBlob("application/octet-stream", col.Name+".bin", cp)
			}
			return dto.CellValue{
				Kind:       dto.KindBinary,
				Text:       "0x" + strings.ToUpper(hex.EncodeToString(v[:previewN])),
				Truncated:  truncated,
				ByteLength: int64(len(v)),
				StreamRef:  streamRef,
			}
		}
		return decodeOracleCell(col, string(v), registerBlob)
	case bool:
		if v {
			return dto.CellValue{Kind: dto.KindBool, Text: "true"}
		}
		return dto.CellValue{Kind: dto.KindBool, Text: "false"}
	case int64:
		kind := col.Kind
		if kind == "" {
			kind = dto.KindBigInt
		}
		return dto.CellValue{Kind: kind, Text: strconv.FormatInt(v, 10)}
	case int:
		kind := col.Kind
		if kind == "" {
			kind = dto.KindInt
		}
		return dto.CellValue{Kind: kind, Text: strconv.Itoa(v)}
	case uint64:
		kind := col.Kind
		if kind == "" {
			kind = dto.KindBigInt
		}
		return dto.CellValue{Kind: kind, Text: strconv.FormatUint(v, 10)}
	case float32:
		return dto.CellValue{Kind: dto.KindFloat, Text: strconv.FormatFloat(float64(v), 'g', -1, 32)}
	case float64:
		return dto.CellValue{Kind: dto.KindFloat, Text: strconv.FormatFloat(v, 'g', -1, 64)}
	case time.Time:
		if v.Nanosecond() == 0 {
			return dto.CellValue{Kind: dto.KindDateTime, Text: v.UTC().Format("2006-01-02 15:04:05")}
		}
		return dto.CellValue{Kind: dto.KindDateTime, Text: v.UTC().Format("2006-01-02 15:04:05.999999999")}
	default:
		return dto.CellValue{Kind: dto.KindString, Text: fmt.Sprint(v)}
	}
}

func truncateOracleUTF8(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	b = b[:limit]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}
