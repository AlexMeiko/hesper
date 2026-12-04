package sqlsplit

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// OracleParseError reports why a SQL input or filter predicate was rejected by
// Hesper's restricted Oracle read-only parser, including 1-based line and column.
type OracleParseError struct {
	Line    int
	Col     int
	Message string
	Detail  string
}

func (e *OracleParseError) Error() string {
	if e == nil {
		return ""
	}
	if e.Line > 0 && e.Col > 0 {
		return fmt.Sprintf("第 %d 行第 %d 列: %s", e.Line, e.Col, e.Message)
	}
	if e.Line > 0 {
		return fmt.Sprintf("第 %d 行: %s", e.Line, e.Message)
	}
	return e.Message
}

// OracleIdent represents one parsed Oracle identifier segment.
// Unquoted identifiers are folded to ASCII uppercase per Oracle SQL rules;
// double-quoted identifiers preserve exact characters, case, dots, and spaces.
type OracleIdent struct {
	Name   string
	Quoted bool
	Line   int
	Col    int
}

// OracleTableRef identifies one local Oracle table or CTE reference in a FROM or JOIN clause.
type OracleTableRef struct {
	Owner OracleIdent
	Table OracleIdent
	Alias OracleIdent
}

// EffectiveName returns the visible reference name (alias if present, otherwise table/CTE name).
func (r OracleTableRef) EffectiveName() string {
	if r.Alias.Name != "" {
		return r.Alias.Name
	}
	return r.Table.Name
}

type OracleJoinType string

const (
	OracleJoinInner OracleJoinType = "INNER"
	OracleJoinLeft  OracleJoinType = "LEFT"
	OracleJoinRight OracleJoinType = "RIGHT"
	OracleJoinFull  OracleJoinType = "FULL"
	OracleJoinCross OracleJoinType = "CROSS"
)

type OracleJoin struct {
	Type  OracleJoinType
	Table OracleTableRef
	On    OracleExpr // required for INNER/LEFT/RIGHT/FULL; nil for CROSS
	Line  int
	Col   int
}

type OracleCTE struct {
	Name    OracleIdent
	Columns []OracleIdent
	Query   *OracleSelectCore
	Line    int
	Col     int
}

type OracleSelectItemKind uint8

const (
	OracleSelectStar OracleSelectItemKind = iota
	OracleSelectCountStar
	OracleSelectColumn
	OracleSelectLiteral
	OracleSelectExpr
)

type OracleSelectItem struct {
	Kind      OracleSelectItemKind
	Qualifier OracleIdent
	Column    OracleIdent
	Literal   *OracleLiteral
	Expr      OracleValueExpr
	Alias     OracleIdent
	Line      int
	Col       int
}

type OracleLiteralKind uint8

const (
	OracleLitString OracleLiteralKind = iota
	OracleLitNumber
	OracleLitBool
	OracleLitNull
	OracleLitDate
	OracleLitTimestamp
)

type OracleLiteral struct {
	Kind       OracleLiteralKind
	Text       string
	IsNational bool
	Line       int
	Col        int
}

type OracleColRef struct {
	Qualifier OracleIdent
	Column    OracleIdent
	Line      int
	Col       int
}

// OracleValueExpr is a safe scalar or aggregate expression node.
type OracleValueExpr interface {
	oracleValueExprNode()
	Pos() (line, col int)
}

type OracleColRefExpr struct {
	Ref OracleColRef
}

func (*OracleColRefExpr) oracleValueExprNode() {}
func (e *OracleColRefExpr) Pos() (int, int)    { return e.Ref.Line, e.Ref.Col }

type OracleLiteralExpr struct {
	Literal OracleLiteral
}

func (*OracleLiteralExpr) oracleValueExprNode() {}
func (e *OracleLiteralExpr) Pos() (int, int)    { return e.Literal.Line, e.Literal.Col }

type OracleUnaryExpr struct {
	Op   string // "+" | "-"
	Expr OracleValueExpr
	Line int
	Col  int
}

func (*OracleUnaryExpr) oracleValueExprNode() {}
func (e *OracleUnaryExpr) Pos() (int, int)    { return e.Line, e.Col }

type OracleBinaryExpr struct {
	Op    string // "+" | "-" | "*" | "/"
	Left  OracleValueExpr
	Right OracleValueExpr
	Line  int
	Col   int
}

func (*OracleBinaryExpr) oracleValueExprNode() {}
func (e *OracleBinaryExpr) Pos() (int, int)    { return e.Line, e.Col }

type OracleAggExpr struct {
	Func     string // "COUNT" | "SUM" | "AVG" | "MIN" | "MAX"
	Star     bool
	Distinct bool
	Arg      OracleValueExpr // nil iff Star == true
	Line     int
	Col      int
}

func (*OracleAggExpr) oracleValueExprNode() {}
func (e *OracleAggExpr) Pos() (int, int)    { return e.Line, e.Col }

type OracleCaseWhen struct {
	Cond  OracleExpr      // non-nil for searched CASE WHEN <cond> THEN <then>
	Match OracleValueExpr // non-nil for simple CASE <operand> WHEN <match> THEN <then>
	Then  OracleValueExpr
	Line  int
	Col   int
}

type OracleCaseExpr struct {
	Operand OracleValueExpr // nil for searched CASE
	Whens   []OracleCaseWhen
	Else    OracleValueExpr // optional
	Line    int
	Col     int
}

func (*OracleCaseExpr) oracleValueExprNode() {}
func (e *OracleCaseExpr) Pos() (int, int)    { return e.Line, e.Col }

// OracleExpr is a boolean predicate node in a restricted Oracle WHERE / ON / HAVING / CASE WHEN clause.
type OracleExpr interface {
	oracleExprNode()
}

type OracleLogicalExpr struct {
	Op    string // "AND" | "OR"
	Left  OracleExpr
	Right OracleExpr
}

func (*OracleLogicalExpr) oracleExprNode() {}

type OracleNotExpr struct {
	Expr OracleExpr
}

func (*OracleNotExpr) oracleExprNode() {}

type OracleIsNullExpr struct {
	Expr OracleValueExpr
	Not  bool
}

func (*OracleIsNullExpr) oracleExprNode() {}

type OracleCompareExpr struct {
	Left  OracleValueExpr
	Op    string // "=", "!=", "<>", "<", "<=", ">", ">="
	Right OracleValueExpr
}

func (*OracleCompareExpr) oracleExprNode() {}

type OracleInExpr struct {
	Expr  OracleValueExpr
	Not   bool
	Items []OracleValueExpr
}

func (*OracleInExpr) oracleExprNode() {}

type OracleBetweenExpr struct {
	Expr OracleValueExpr
	Not  bool
	Low  OracleValueExpr
	High OracleValueExpr
}

func (*OracleBetweenExpr) oracleExprNode() {}

type OracleLikeExpr struct {
	Expr    OracleValueExpr
	Not     bool
	Pattern OracleValueExpr
	Escape  *OracleLiteral
}

func (*OracleLikeExpr) oracleExprNode() {}

type OracleOrderItem struct {
	Expr  OracleValueExpr
	Desc  bool
	Nulls string // "" | "FIRST" | "LAST"
	Line  int
	Col   int
}

type OracleRowLimit struct {
	HasOffset bool
	Offset    int64
	HasFetch  bool
	Fetch     int64
}

// OracleSelectCore represents one SELECT ... FROM ... [JOIN ...] [WHERE ...] [GROUP BY ...] [HAVING ...] [ORDER BY ...] [OFFSET/FETCH] block.
type OracleSelectCore struct {
	IsDual   bool
	Distinct bool
	Items    []OracleSelectItem
	Table    *OracleTableRef
	Joins    []OracleJoin
	Where    OracleExpr
	GroupBy  []OracleValueExpr
	Having   OracleExpr
	OrderBy  []OracleOrderItem
	Limit    OracleRowLimit
}

// OracleRestrictedSelect is the fully parsed AST for one restricted read-only Oracle SELECT
// (with optional non-recursive read-only CTEs).
type OracleRestrictedSelect struct {
	CTEs []OracleCTE
	OracleSelectCore
}

func (t *compoundTracker) onOracleWord(upper string) {
	switch t.mode {
	case modeInit:
		switch upper {
		case "BEGIN", "DECLARE":
			t.mode = modeOracleUnsupportedPLSQL
		case "CREATE":
			t.mode = modeOracleCreate
		case "WITH":
			t.mode = modeOracleWith
		default:
			t.mode = modeNormal
		}
	case modeOracleCreate:
		switch upper {
		case "OR":
			t.mode = modeOracleCreateOr
		case "EDITIONABLE", "NONEDITIONABLE":
			// stay in modeOracleCreate
		case "PROCEDURE", "FUNCTION", "TRIGGER", "PACKAGE", "TYPE", "LIBRARY":
			t.mode = modeOracleUnsupportedPLSQL
		default:
			t.mode = modeNormal
		}
	case modeOracleCreateOr:
		if upper == "REPLACE" {
			t.mode = modeOracleCreate
		} else {
			t.mode = modeNormal
		}
	case modeOracleWith:
		if upper == "FUNCTION" || upper == "PROCEDURE" {
			t.mode = modeOracleUnsupportedPLSQL
		} else {
			t.mode = modeNormal
		}
	case modeOracleLabelAngle:
		t.mode = modeNormal
	}
}

func hasTopLevelForUpdate(tokens []sqlToken, baseDepth int) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i].depth == baseDepth && tokens[i].kind == tokWord && tokens[i].upper == "FOR" {
			for j := i + 1; j < len(tokens); j++ {
				if tokens[j].depth == baseDepth && tokens[j].kind == tokWord {
					if tokens[j].upper == "UPDATE" {
						return true
					}
					break
				}
			}
		}
	}
	return false
}

// oracleAltQuoteClose returns the matching closing delimiter for an Oracle q'...' quote.
func oracleAltQuoteClose(open rune) rune {
	switch open {
	case '[':
		return ']'
	case '(':
		return ')'
	case '{':
		return '}'
	case '<':
		return '>'
	default:
		return open
	}
}

// oracleStringPrefix checks whether s[start:] starts with Oracle string prefix
// q', Q', nq', nQ', Nq', NQ', n', N', or '.
// Returns (quoteIdx, isAlt, isNational, ok) where quoteIdx is the byte index of '\''.
func oracleStringPrefix(s string, start int, prevWasIdent bool) (quoteIdx int, isAlt bool, isNational bool, ok bool) {
	n := len(s)
	if start >= n {
		return 0, false, false, false
	}
	ch := s[start]
	if ch == '\'' {
		return start, false, false, true
	}
	if prevWasIdent {
		return 0, false, false, false
	}
	if (ch == 'n' || ch == 'N') && start+1 < n {
		if s[start+1] == '\'' {
			return start + 1, false, true, true
		}
		if (s[start+1] == 'q' || s[start+1] == 'Q') && start+2 < n && s[start+2] == '\'' {
			return start + 2, true, true, true
		}
	}
	if (ch == 'q' || ch == 'Q') && start+1 < n && s[start+1] == '\'' {
		return start + 1, true, false, true
	}
	return 0, false, false, false
}

// scanOracleQuotedString scans standard '...', N'...', and Oracle q'...' / NQ'...' string literals.
// Oracle strings never treat '\' as an escape character.
func scanOracleQuotedString(s string, start int, prevWasIdent bool) (next int, newlines int, ok bool) {
	n := len(s)
	quoteIdx, isAlt, _, matched := oracleStringPrefix(s, start, prevWasIdent)
	if !matched {
		return start, 0, false
	}
	if !isAlt {
		i := quoteIdx + 1
		for i < n {
			if s[i] == '\n' {
				newlines++
			}
			if s[i] == '\'' {
				if i+1 < n && s[i+1] == '\'' {
					i += 2
					continue
				}
				return i + 1, newlines, true
			}
			i++
		}
		return n, newlines, true
	}

	bodyStart := quoteIdx + 1
	if bodyStart >= n {
		return n, 0, true
	}
	openDelim, delimSize := utf8.DecodeRuneInString(s[bodyStart:])
	if openDelim == utf8.RuneError && delimSize == 1 {
		return n, 0, true
	}
	if openDelim == ' ' || openDelim == '\t' || openDelim == '\r' || openDelim == '\n' {
		return start, 0, false
	}
	closeDelim := oracleAltQuoteClose(openDelim)
	i := bodyStart + delimSize
	for i < n {
		if s[i] == '\n' {
			newlines++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == closeDelim && i+size < n && s[i+size] == '\'' {
			return i + size + 1, newlines, true
		}
		i += size
	}
	return n, newlines, true
}

// --- Full-token Oracle lexer & restricted recursive-descent parser ---

type oraTokKind uint8

const (
	oraTokEOF oraTokKind = iota
	oraTokIdent
	oraTokString
	oraTokNumber
	oraTokLParen
	oraTokRParen
	oraTokComma
	oraTokDot
	oraTokStar
	oraTokSemi
	oraTokPlus
	oraTokMinus
	oraTokEq
	oraTokNeq
	oraTokLt
	oraTokLte
	oraTokGt
	oraTokGte
	oraTokSlash
	oraTokAt
	oraTokColon
)

type oraToken struct {
	kind       oraTokKind
	raw        string
	text       string
	quoted     bool
	isNational bool
	line       int
	col        int
}

const (
	maxOracleExprDepth   = 64
	maxOracleExprNodes   = 1024
	maxOracleInItems     = 256
	maxOracleSelectItems = 512
	maxOracleGroupItems  = 64
	maxOracleOrderItems  = 64
	maxOracleJoins       = 16
	maxOracleCTEs        = 16
	maxOracleCaseWhens   = 64
	maxOracleNumLen      = 64
)

func foldOracleUnquoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			b.WriteByte(c - ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func lexOracle(src string) ([]oraToken, error) {
	var tokens []oraToken
	n := len(src)
	i := 0
	line := 1
	col := 1

	advanceByte := func() byte {
		c := src[i]
		i++
		if c == '\n' {
			line++
			col = 1
		} else {
			col++
		}
		return c
	}

	for i < n {
		ch := src[i]

		if ch == 0 {
			return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 中包含非法空字节"}
		}

		// Whitespace
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' || ch == '\v' {
			advanceByte()
			continue
		}

		// Single-line comment --
		if ch == '-' && i+1 < n && src[i+1] == '-' {
			advanceByte()
			advanceByte()
			for i < n && src[i] != '\n' {
				if src[i] == 0 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 注释中包含非法空字节"}
				}
				advanceByte()
			}
			continue
		}

		// Block comment /* ... */ (non-nested; reject optimizer hints /*+ ... */)
		if ch == '/' && i+1 < n && src[i+1] == '*' {
			startLine, startCol := line, col
			if i+2 < n && src[i+2] == '+' {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "Oracle 受限只读模式不支持 /*+ ... */ 优化器提示"}
			}
			advanceByte()
			advanceByte()
			closed := false
			for i < n {
				if src[i] == 0 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 注释中包含非法空字节"}
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					advanceByte()
					advanceByte()
					closed = true
					break
				}
				advanceByte()
			}
			if !closed {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "存在未闭合的块注释 /* ... */"}
			}
			continue
		}

		startLine, startCol := line, col
		startIdx := i

		// Oracle string literal: '...', N'...', q'...', NQ'...'
		if quoteIdx, isAlt, isNational, ok := oracleStringPrefix(src, i, false); ok {
			for i <= quoteIdx {
				advanceByte()
			}
			if !isAlt {
				var sb strings.Builder
				closed := false
				for i < n {
					if src[i] == 0 {
						return nil, &OracleParseError{Line: line, Col: col, Message: "字符串字面量中包含非法空字节"}
					}
					if src[i] == '\'' {
						advanceByte()
						if i < n && src[i] == '\'' {
							sb.WriteByte('\'')
							advanceByte()
							continue
						}
						closed = true
						break
					}
					r, size := utf8.DecodeRuneInString(src[i:])
					if r == utf8.RuneError && size == 1 {
						return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 包含无效的 UTF-8 字节序列"}
					}
					sb.WriteString(src[i : i+size])
					for k := 0; k < size; k++ {
						advanceByte()
					}
				}
				if !closed {
					return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "存在未闭合的字符串字面量"}
				}
				tokens = append(tokens, oraToken{
					kind:       oraTokString,
					raw:        src[startIdx:i],
					text:       sb.String(),
					isNational: isNational,
					line:       startLine,
					col:        startCol,
				})
				continue
			}

			// Alternative quoting q'<delim>...<closeDelim>'
			if i >= n {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "存在未闭合的 Oracle 替代引号字面量"}
			}
			openDelim, delimSize := utf8.DecodeRuneInString(src[i:])
			if openDelim == utf8.RuneError && delimSize == 1 {
				return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 包含无效的 UTF-8 字节序列"}
			}
			if openDelim == ' ' || openDelim == '\t' || openDelim == '\r' || openDelim == '\n' || openDelim == 0 {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "Oracle 替代引号 q'...' 的分隔符不能为空白或空字节"}
			}
			closeDelim := oracleAltQuoteClose(openDelim)
			for k := 0; k < delimSize; k++ {
				advanceByte()
			}
			var sb strings.Builder
			closed := false
			for i < n {
				if src[i] == 0 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "字符串字面量中包含非法空字节"}
				}
				r, size := utf8.DecodeRuneInString(src[i:])
				if r == utf8.RuneError && size == 1 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 包含无效的 UTF-8 字节序列"}
				}
				if r == closeDelim && i+size < n && src[i+size] == '\'' {
					for k := 0; k < size; k++ {
						advanceByte()
					}
					advanceByte() // closing '\''
					closed = true
					break
				}
				sb.WriteString(src[i : i+size])
				for k := 0; k < size; k++ {
					advanceByte()
				}
			}
			if !closed {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "存在未闭合的 Oracle 替代引号字面量"}
			}
			tokens = append(tokens, oraToken{
				kind:       oraTokString,
				raw:        src[startIdx:i],
				text:       sb.String(),
				isNational: isNational,
				line:       startLine,
				col:        startCol,
			})
			continue
		}

		// Double-quoted identifier "..."
		if ch == '"' {
			advanceByte()
			var sb strings.Builder
			closed := false
			for i < n {
				if src[i] == 0 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "双引号标识符中包含非法空字节"}
				}
				if src[i] == '"' {
					advanceByte()
					if i < n && src[i] == '"' {
						sb.WriteByte('"')
						advanceByte()
						continue
					}
					closed = true
					break
				}
				r, size := utf8.DecodeRuneInString(src[i:])
				if r == utf8.RuneError && size == 1 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 包含无效的 UTF-8 字节序列"}
				}
				sb.WriteString(src[i : i+size])
				for k := 0; k < size; k++ {
					advanceByte()
				}
			}
			if !closed {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "存在未闭合的双引号标识符"}
			}
			name := sb.String()
			if name == "" {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "Oracle 双引号标识符不能为空"}
			}
			tokens = append(tokens, oraToken{
				kind:   oraTokIdent,
				raw:    src[startIdx:i],
				text:   name,
				quoted: true,
				line:   startLine,
				col:    startCol,
			})
			continue
		}

		// Numeric literal (unsigned; leading +/- are separate unary tokens)
		if (ch >= '0' && ch <= '9') || (ch == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
			for i < n && src[i] >= '0' && src[i] <= '9' {
				advanceByte()
			}
			if i < n && src[i] == '.' {
				advanceByte()
				for i < n && src[i] >= '0' && src[i] <= '9' {
					advanceByte()
				}
			}
			if i < n && (src[i] == 'e' || src[i] == 'E') {
				advanceByte()
				if i < n && (src[i] == '+' || src[i] == '-') {
					advanceByte()
				}
				expDigits := 0
				for i < n && src[i] >= '0' && src[i] <= '9' {
					expDigits++
					advanceByte()
				}
				if expDigits == 0 {
					return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "数字字面量指数部分不完整"}
				}
			}
			// Reject trailing letters/dots/underscores/Oracle float suffixes like 1.2f / 1.2d / 1.2.3
			if i < n {
				nr, _ := utf8.DecodeRuneInString(src[i:])
				if nr == '.' || nr == '_' || nr == '$' || nr == '#' || unicode.IsLetter(nr) {
					return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "无法识别的数字字面量格式"}
				}
			}
			raw := src[startIdx:i]
			if len(raw) > maxOracleNumLen {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "数字字面量过长"}
			}
			tokens = append(tokens, oraToken{
				kind: oraTokNumber,
				raw:  raw,
				text: raw,
				line: startLine,
				col:  startCol,
			})
			continue
		}

		// Unquoted identifier or keyword
		r, size := utf8.DecodeRuneInString(src[i:])
		if r == utf8.RuneError && size == 1 {
			return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "SQL 包含无效的 UTF-8 字节序列"}
		}
		if unicode.IsLetter(r) {
			for k := 0; k < size; k++ {
				advanceByte()
			}
			for i < n {
				nr, nsize := utf8.DecodeRuneInString(src[i:])
				if nr == utf8.RuneError && nsize == 1 {
					return nil, &OracleParseError{Line: line, Col: col, Message: "SQL 包含无效的 UTF-8 字节序列"}
				}
				if unicode.IsLetter(nr) || unicode.IsDigit(nr) || nr == '_' || nr == '$' || nr == '#' {
					for k := 0; k < nsize; k++ {
						advanceByte()
					}
					continue
				}
				break
			}
			raw := src[startIdx:i]
			tokens = append(tokens, oraToken{
				kind: oraTokIdent,
				raw:  raw,
				text: foldOracleUnquoted(raw),
				line: startLine,
				col:  startCol,
			})
			continue
		}

		// Multi-char and single-char operators / punctuation
		switch ch {
		case '(':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokLParen, raw: "(", text: "(", line: startLine, col: startCol})
		case ')':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokRParen, raw: ")", text: ")", line: startLine, col: startCol})
		case ',':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokComma, raw: ",", text: ",", line: startLine, col: startCol})
		case '.':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokDot, raw: ".", text: ".", line: startLine, col: startCol})
		case '*':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokStar, raw: "*", text: "*", line: startLine, col: startCol})
		case ';':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokSemi, raw: ";", text: ";", line: startLine, col: startCol})
		case '+':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokPlus, raw: "+", text: "+", line: startLine, col: startCol})
		case '-':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokMinus, raw: "-", text: "-", line: startLine, col: startCol})
		case '=':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokEq, raw: "=", text: "=", line: startLine, col: startCol})
		case '!':
			if i+1 < n && src[i+1] == '=' {
				advanceByte()
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokNeq, raw: "!=", text: "!=", line: startLine, col: startCol})
			} else {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "Oracle 受限只读模式不支持运算符 '!'"}
			}
		case '^':
			if i+1 < n && src[i+1] == '=' {
				advanceByte()
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokNeq, raw: "^=", text: "!=", line: startLine, col: startCol})
			} else {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "Oracle 受限只读模式不支持运算符 '^'"}
			}
		case '<':
			if i+1 < n && src[i+1] == '>' {
				advanceByte()
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokNeq, raw: "<>", text: "<>", line: startLine, col: startCol})
			} else if i+1 < n && src[i+1] == '=' {
				advanceByte()
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokLte, raw: "<=", text: "<=", line: startLine, col: startCol})
			} else if i+1 < n && src[i+1] == '<' {
				return nil, &OracleParseError{Line: startLine, Col: startCol, Message: "Oracle 受限只读模式不支持 PL/SQL 标签或块"}
			} else {
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokLt, raw: "<", text: "<", line: startLine, col: startCol})
			}
		case '>':
			if i+1 < n && src[i+1] == '=' {
				advanceByte()
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokGte, raw: ">=", text: ">=", line: startLine, col: startCol})
			} else {
				advanceByte()
				tokens = append(tokens, oraToken{kind: oraTokGt, raw: ">", text: ">", line: startLine, col: startCol})
			}
		case '/':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokSlash, raw: "/", text: "/", line: startLine, col: startCol})
		case '@':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokAt, raw: "@", text: "@", line: startLine, col: startCol})
		case ':':
			advanceByte()
			tokens = append(tokens, oraToken{kind: oraTokColon, raw: ":", text: ":", line: startLine, col: startCol})
		default:
			return nil, &OracleParseError{
				Line:    startLine,
				Col:     startCol,
				Message: fmt.Sprintf("Oracle 受限只读模式不支持词法符号 %q", string(r)),
			}
		}
	}

	tokens = append(tokens, oraToken{kind: oraTokEOF, line: line, col: col})
	return tokens, nil
}

type oracleParser struct {
	tokens    []oraToken
	pos       int
	exprNodes int
}

type oraExprOpts struct {
	allowAgg  bool
	inAgg     bool
	allowNull bool
}

func (p *oracleParser) peek() oraToken {
	if p.pos >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[p.pos]
}

func (p *oracleParser) peekAt(offset int) oraToken {
	idx := p.pos + offset
	if idx < 0 || idx >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[idx]
}

func (p *oracleParser) next() oraToken {
	tok := p.peek()
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
	return tok
}

func (p *oracleParser) isKeyword(kw string) bool {
	tok := p.peek()
	return tok.kind == oraTokIdent && !tok.quoted && tok.text == kw
}

func (p *oracleParser) isKeywordAt(offset int, kw string) bool {
	tok := p.peekAt(offset)
	return tok.kind == oraTokIdent && !tok.quoted && tok.text == kw
}

func (p *oracleParser) matchKeyword(kw string) bool {
	if p.isKeyword(kw) {
		p.next()
		return true
	}
	return false
}

func (p *oracleParser) errAt(tok oraToken, msg string) error {
	return &OracleParseError{Line: tok.line, Col: tok.col, Message: msg}
}

var oracleClauseKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "ORDER": true, "BY": true,
	"GROUP": true, "HAVING": true, "FETCH": true, "OFFSET": true, "FOR": true,
	"UNION": true, "INTERSECT": true, "MINUS": true, "JOIN": true, "LEFT": true,
	"RIGHT": true, "INNER": true, "OUTER": true, "FULL": true, "CROSS": true,
	"NATURAL": true, "ON": true, "USING": true, "INTO": true, "SET": true,
	"VALUES": true, "AS": true, "AND": true, "OR": true, "NOT": true,
	"IN": true, "IS": true, "NULL": true, "LIKE": true, "BETWEEN": true,
	"ASC": true, "DESC": true, "NULLS": true, "FIRST": true, "LAST": true,
	"NEXT": true, "ROW": true, "ROWS": true, "ONLY": true, "WITH": true,
	"START": true, "CONNECT": true, "PIVOT": true, "UNPIVOT": true, "SAMPLE": true,
	"MODEL": true, "MATCH_RECOGNIZE": true, "DISTINCT": true, "ALL": true,
	"CASE": true, "WHEN": true, "THEN": true, "ELSE": true, "END": true,
	"UNIQUE": true,
}

var oracleSafeAggFuncs = map[string]bool{
	"COUNT": true,
	"SUM":   true,
	"AVG":   true,
	"MIN":   true,
	"MAX":   true,
}

var oracleDisallowedUnquotedPseudoCols = map[string]bool{
	"ROWNUM":            true,
	"ROWID":             false, // allowed only if actual table column; rejected by dict lookup if absent
	"LEVEL":             true,
	"SYSDATE":           true,
	"SYSTIMESTAMP":      true,
	"CURRENT_DATE":      true,
	"CURRENT_TIMESTAMP": true,
	"LOCALTIMESTAMP":    true,
	"SESSIONTIMEZONE":   true,
	"DBTIMEZONE":        true,
	"USER":              true,
	"UID":               true,
	"NEXTVAL":           true,
	"CURRVAL":           true,
	"ORA_ROWSCN":        true,
}

// ParseOracleRestrictedSelect parses one complete restricted read-only Oracle SELECT statement
// (including optional non-recursive CTEs, JOINs, safe aggregations, GROUP BY/HAVING, DISTINCT,
// IN/BETWEEN/LIKE/CASE, arithmetic expressions, ORDER BY, and OFFSET/FETCH).
// Rejects all DML, DDL, PL/SQL, WITH FUNCTION/PROCEDURE, SQL*Plus directives, multi-statement input,
// subqueries, FOR UPDATE, arbitrary/package/user functions, sequences, DB links, and unsupported clauses.
func ParseOracleRestrictedSelect(src string) (*OracleRestrictedSelect, error) {
	tokens, err := lexOracle(src)
	if err != nil {
		return nil, err
	}
	p := &oracleParser{tokens: tokens}
	first := p.peek()
	if first.kind == oraTokEOF {
		return nil, p.errAt(first, "未找到可执行的 Oracle SELECT 语句")
	}
	if first.kind == oraTokAt {
		return nil, p.errAt(first, "Oracle 受限只读模式不支持 SQL*Plus 脚本指令 (@)")
	}
	if first.kind == oraTokSlash {
		return nil, p.errAt(first, "Oracle 受限只读模式不支持 SQL*Plus 独立斜杠 (/) 命令")
	}

	res := &OracleRestrictedSelect{}

	// Optional non-recursive CTE clause: WITH cte [(cols)] AS (SELECT ...) [, ...]
	var visibleCTEs map[string]bool
	if p.matchKeyword("WITH") {
		if p.isKeyword("FUNCTION") || p.isKeyword("PROCEDURE") {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持 WITH FUNCTION / WITH PROCEDURE PL/SQL 声明")
		}
		if p.isKeyword("RECURSIVE") {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持递归 CTE (RECURSIVE)")
		}
		ctes, cteNames, err := p.parseCTEList()
		if err != nil {
			return nil, err
		}
		res.CTEs = ctes
		visibleCTEs = cteNames
	}

	// Main SELECT
	if !p.isKeyword("SELECT") {
		tok := p.peek()
		if tok.kind == oraTokIdent && !tok.quoted {
			switch tok.text {
			case "BEGIN", "DECLARE":
				return nil, p.errAt(tok, "Oracle 受限只读模式不支持 PL/SQL 块")
			case "INSERT", "UPDATE", "DELETE", "MERGE", "CREATE", "ALTER", "DROP", "TRUNCATE", "GRANT", "REVOKE", "RENAME", "COMMENT", "PURGE", "FLASHBACK", "LOCK":
				return nil, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式已拒绝 %s 语句", tok.text))
			case "COMMIT", "ROLLBACK", "SAVEPOINT", "SET":
				return nil, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式不支持会话或事务控制语句 (%s)", tok.text))
			case "EXPLAIN":
				return nil, p.errAt(tok, "Oracle 受限只读模式不支持 EXPLAIN PLAN (可能写入 PLAN_TABLE)")
			case "CALL", "EXEC", "EXECUTE":
				return nil, p.errAt(tok, "Oracle 受限只读模式不支持过程调用 (CALL/EXEC)")
			}
		}
		return nil, p.errAt(tok, "Oracle 受限只读模式仅支持单条标准 SELECT 或非递归 WITH ... SELECT 查询")
	}

	core, err := p.parseSelectCore(visibleCTEs)
	if err != nil {
		return nil, err
	}
	res.OracleSelectCore = *core

	// Optional single trailing semicolon
	if p.peek().kind == oraTokSemi {
		p.next()
	}

	if p.peek().kind != oraTokEOF {
		tok := p.peek()
		if tok.kind == oraTokSlash {
			return nil, p.errAt(tok, "Oracle 受限只读模式不支持 SQL*Plus 斜杠 (/) 终结符")
		}
		return nil, p.errAt(tok, fmt.Sprintf("存在多余或不受支持的语法成分 %q (每次仅允许一条完整受限 SELECT)", tok.raw))
	}

	// Validate CTE acyclicity / non-recursion and per-SELECT semantic rules.
	if err := validateCTEs(res.CTEs); err != nil {
		return nil, err
	}
	for i := range res.CTEs {
		if err := validateSelectCore(res.CTEs[i].Query, true, len(res.CTEs[i].Columns) > 0); err != nil {
			return nil, err
		}
	}
	if err := validateSelectCore(&res.OracleSelectCore, false, false); err != nil {
		return nil, err
	}

	return res, nil
}

func (p *oracleParser) parseCTEList() ([]OracleCTE, map[string]bool, error) {
	var ctes []OracleCTE
	seen := make(map[string]bool)
	visible := make(map[string]bool)
	for {
		if len(ctes) >= maxOracleCTEs {
			return nil, nil, p.errAt(p.peek(), "WITH CTE 数量超过受限解析上限")
		}
		nameTok := p.peek()
		if nameTok.kind == oraTokIdent && !nameTok.quoted && (nameTok.text == "FUNCTION" || nameTok.text == "PROCEDURE") {
			return nil, nil, p.errAt(nameTok, "Oracle 受限只读模式不支持 WITH FUNCTION / WITH PROCEDURE PL/SQL 声明")
		}
		if nameTok.kind != oraTokIdent || (!nameTok.quoted && oracleClauseKeywords[nameTok.text]) {
			return nil, nil, p.errAt(nameTok, "WITH 子句缺少合法的 CTE 名称")
		}
		cteName := OracleIdent{Name: nameTok.text, Quoted: nameTok.quoted, Line: nameTok.line, Col: nameTok.col}
		if seen[cteName.Name] {
			return nil, nil, p.errAt(nameTok, fmt.Sprintf("WITH 子句中存在重复的 CTE 名称 %q", cteName.Name))
		}
		seen[cteName.Name] = true
		p.next()

		// Optional explicit column list: (col1, col2, ...)
		var cols []OracleIdent
		if p.peek().kind == oraTokLParen {
			p.next()
			seenCols := make(map[string]bool)
			for {
				if len(cols) >= maxOracleSelectItems {
					return nil, nil, p.errAt(p.peek(), "CTE 列名数量超过上限")
				}
				cTok := p.peek()
				if cTok.kind != oraTokIdent || (!cTok.quoted && oracleClauseKeywords[cTok.text]) {
					return nil, nil, p.errAt(cTok, "CTE 列名列表包含非法标识符")
				}
				if seenCols[cTok.text] {
					return nil, nil, p.errAt(cTok, fmt.Sprintf("CTE %q 的列名列表中存在重复列 %q", cteName.Name, cTok.text))
				}
				seenCols[cTok.text] = true
				cols = append(cols, OracleIdent{Name: cTok.text, Quoted: cTok.quoted, Line: cTok.line, Col: cTok.col})
				p.next()
				if p.peek().kind != oraTokComma {
					break
				}
				p.next()
			}
			if p.peek().kind != oraTokRParen {
				return nil, nil, p.errAt(p.peek(), "CTE 列名列表缺少闭合右括号")
			}
			p.next()
		}

		if !p.matchKeyword("AS") {
			return nil, nil, p.errAt(p.peek(), "CTE 定义缺少 AS 关键字")
		}
		if p.isKeyword("MATERIALIZED") || (p.isKeyword("NOT") && p.isKeywordAt(1, "MATERIALIZED")) {
			return nil, nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持 MATERIALIZED CTE 修饰符")
		}
		if p.peek().kind != oraTokLParen {
			return nil, nil, p.errAt(p.peek(), "CTE AS 后缺少 '('")
		}
		p.next()
		if p.isKeyword("WITH") {
			return nil, nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持在 CTE 内部嵌套 WITH 子句")
		}
		if !p.isKeyword("SELECT") {
			return nil, nil, p.errAt(p.peek(), "CTE 内部仅支持只读 SELECT 查询")
		}
		body, err := p.parseSelectCore(visible)
		if err != nil {
			return nil, nil, err
		}
		if p.peek().kind != oraTokRParen {
			return nil, nil, p.errAt(p.peek(), "CTE 查询体缺少闭合右括号 ')'")
		}
		p.next()

		if p.isKeyword("SEARCH") || p.isKeyword("CYCLE") {
			return nil, nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持递归 CTE 的 SEARCH / CYCLE 子句")
		}

		ctes = append(ctes, OracleCTE{
			Name:    cteName,
			Columns: cols,
			Query:   body,
			Line:    nameTok.line,
			Col:     nameTok.col,
		})
		visible[cteName.Name] = true
		if p.peek().kind != oraTokComma {
			break
		}
		p.next()
	}
	return ctes, visible, nil
}

func (p *oracleParser) parseSelectCore(visibleCTEs map[string]bool) (*OracleSelectCore, error) {
	selTok := p.peek()
	if !p.matchKeyword("SELECT") {
		return nil, p.errAt(selTok, "缺少 SELECT 关键字")
	}

	res := &OracleSelectCore{}
	if p.matchKeyword("DISTINCT") {
		res.Distinct = true
	} else if p.matchKeyword("UNIQUE") {
		return nil, p.errAt(p.peekAt(-1), "Oracle 受限只读模式不支持 SELECT UNIQUE，请改用 SELECT DISTINCT")
	} else if p.matchKeyword("ALL") {
		// explicit ALL is default
	}

	// Parse select list
	items, err := p.parseSelectList()
	if err != nil {
		return nil, err
	}
	res.Items = items

	// Require FROM
	if p.isKeyword("INTO") {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持 SELECT ... INTO")
	}
	if !p.matchKeyword("FROM") {
		return nil, p.errAt(p.peek(), "Oracle 受限只读 SELECT 缺少 FROM 子句")
	}

	// Parse base FROM table or DUAL
	tableRef, err := p.parseTableRef()
	if err != nil {
		return nil, err
	}

	// Reject comma joins, flashback, pivot, sample, apply
	if p.peek().kind == oraTokAt {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持数据库链接 (@dblink)")
	}
	if p.peek().kind == oraTokComma {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持隐式逗号连接，请改用显式 JOIN ... ON")
	}
	if p.isKeyword("VERSIONS") || p.isKeyword("SAMPLE") || p.isKeyword("PIVOT") || p.isKeyword("UNPIVOT") || p.isKeyword("MODEL") || p.isKeyword("MATCH_RECOGNIZE") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式不支持 FROM 子句中的 %s", p.peek().text))
	}

	isDualTarget := isOracleDualRef(tableRef, visibleCTEs)

	// Parse optional explicit JOIN clauses
	for p.isJoinStart() {
		if isDualTarget {
			return nil, p.errAt(p.peek(), "FROM DUAL 常量探测不支持 JOIN")
		}
		if len(res.Joins) >= maxOracleJoins {
			return nil, p.errAt(p.peek(), "JOIN 表数量超过受限解析上限")
		}
		j, err := p.parseJoinClause(visibleCTEs)
		if err != nil {
			return nil, err
		}
		res.Joins = append(res.Joins, j)
		if p.peek().kind == oraTokComma {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持隐式逗号连接，请改用显式 JOIN ... ON")
		}
	}

	if isDualTarget {
		if res.Distinct {
			return nil, p.errAt(selTok, "FROM DUAL 常量探测不支持 DISTINCT")
		}
		if tableRef.Alias.Name != "" {
			return nil, p.errAt(oraToken{line: tableRef.Alias.Line, col: tableRef.Alias.Col}, "FROM DUAL 常量探测不支持表别名")
		}
		res.IsDual = true
	} else {
		res.Table = tableRef
	}

	// Optional WHERE
	if p.matchKeyword("WHERE") {
		if res.IsDual {
			return nil, p.errAt(p.peekAt(-1), "FROM DUAL 常量探测不支持 WHERE 子句")
		}
		expr, err := p.parseOrExpr(0, oraExprOpts{allowAgg: false, allowNull: false})
		if err != nil {
			return nil, err
		}
		res.Where = expr
	}

	// Reject hierarchical queries
	if p.isKeyword("CONNECT") || p.isKeyword("START") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式暂不支持 %s 子句", p.peek().text))
	}

	// Optional GROUP BY
	if p.matchKeyword("GROUP") {
		if res.IsDual {
			return nil, p.errAt(p.peekAt(-1), "FROM DUAL 常量探测不支持 GROUP BY")
		}
		if !p.matchKeyword("BY") {
			return nil, p.errAt(p.peek(), "GROUP 后缺少 BY")
		}
		groupItems, err := p.parseGroupBy()
		if err != nil {
			return nil, err
		}
		res.GroupBy = groupItems
	}

	// Optional HAVING
	if p.matchKeyword("HAVING") {
		if res.IsDual {
			return nil, p.errAt(p.peekAt(-1), "FROM DUAL 常量探测不支持 HAVING")
		}
		havingExpr, err := p.parseOrExpr(0, oraExprOpts{allowAgg: true, allowNull: false})
		if err != nil {
			return nil, err
		}
		res.Having = havingExpr
	}

	// Reject set operations (UNION / INTERSECT / MINUS)
	if p.isKeyword("UNION") || p.isKeyword("INTERSECT") || p.isKeyword("MINUS") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式暂不支持集合运算 (%s)", p.peek().text))
	}

	// Optional ORDER BY
	if p.matchKeyword("ORDER") {
		if res.IsDual {
			return nil, p.errAt(p.peekAt(-1), "FROM DUAL 常量探测不支持 ORDER BY")
		}
		if !p.matchKeyword("BY") {
			return nil, p.errAt(p.peek(), "ORDER 后缺少 BY")
		}
		orderBy, err := p.parseOrderBy()
		if err != nil {
			return nil, err
		}
		res.OrderBy = orderBy
	}

	// Optional row limiting clause: [OFFSET n ROW[S]] [FETCH FIRST|NEXT m ROW[S] ONLY]
	if p.isKeyword("OFFSET") || p.isKeyword("FETCH") {
		limit, err := p.parseRowLimit()
		if err != nil {
			return nil, err
		}
		res.Limit = limit
	}

	// Explicitly diagnose FOR UPDATE
	if p.isKeyword("FOR") {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式禁止 FOR UPDATE 行锁子句")
	}

	return res, nil
}

func isOracleDualRef(ref *OracleTableRef, visibleCTEs map[string]bool) bool {
	if ref == nil {
		return false
	}
	if ref.Owner.Name == "" && visibleCTEs[ref.Table.Name] {
		return false
	}
	return ref.Table.Name == "DUAL" && !ref.Table.Quoted &&
		(ref.Owner.Name == "" || (ref.Owner.Name == "SYS" && !ref.Owner.Quoted))
}

func (p *oracleParser) isJoinStart() bool {
	return p.isKeyword("JOIN") || p.isKeyword("INNER") || p.isKeyword("LEFT") ||
		p.isKeyword("RIGHT") || p.isKeyword("FULL") || p.isKeyword("CROSS") ||
		p.isKeyword("NATURAL") || p.isKeyword("OUTER")
}

func (p *oracleParser) parseJoinClause(visibleCTEs map[string]bool) (OracleJoin, error) {
	startTok := p.peek()
	var joinType OracleJoinType

	switch {
	case p.matchKeyword("NATURAL"):
		return OracleJoin{}, p.errAt(startTok, "Oracle 受限只读模式不支持 NATURAL JOIN，请显式指定 ON 条件")
	case p.matchKeyword("OUTER"):
		return OracleJoin{}, p.errAt(startTok, "Oracle 受限只读模式不支持 OUTER APPLY 或裸 OUTER JOIN，请使用 LEFT/RIGHT/FULL OUTER JOIN")
	case p.matchKeyword("CROSS"):
		if p.isKeyword("APPLY") {
			return OracleJoin{}, p.errAt(p.peek(), "Oracle 受限只读模式不支持 CROSS APPLY")
		}
		if !p.matchKeyword("JOIN") {
			return OracleJoin{}, p.errAt(p.peek(), "CROSS 后缺少 JOIN")
		}
		joinType = OracleJoinCross
	case p.matchKeyword("INNER"):
		if !p.matchKeyword("JOIN") {
			return OracleJoin{}, p.errAt(p.peek(), "INNER 后缺少 JOIN")
		}
		joinType = OracleJoinInner
	case p.matchKeyword("LEFT"):
		_ = p.matchKeyword("OUTER")
		if !p.matchKeyword("JOIN") {
			return OracleJoin{}, p.errAt(p.peek(), "LEFT [OUTER] 后缺少 JOIN")
		}
		joinType = OracleJoinLeft
	case p.matchKeyword("RIGHT"):
		_ = p.matchKeyword("OUTER")
		if !p.matchKeyword("JOIN") {
			return OracleJoin{}, p.errAt(p.peek(), "RIGHT [OUTER] 后缺少 JOIN")
		}
		joinType = OracleJoinRight
	case p.matchKeyword("FULL"):
		_ = p.matchKeyword("OUTER")
		if !p.matchKeyword("JOIN") {
			return OracleJoin{}, p.errAt(p.peek(), "FULL [OUTER] 后缺少 JOIN")
		}
		joinType = OracleJoinFull
	case p.matchKeyword("JOIN"):
		joinType = OracleJoinInner
	default:
		return OracleJoin{}, p.errAt(startTok, "无法识别的 JOIN 类型")
	}

	tblRef, err := p.parseTableRef()
	if err != nil {
		return OracleJoin{}, err
	}
	if isOracleDualRef(tblRef, visibleCTEs) {
		return OracleJoin{}, p.errAt(oraToken{line: tblRef.Table.Line, col: tblRef.Table.Col}, "JOIN 目标不支持 DUAL，请指定本地普通表或已定义的 CTE")
	}

	if p.isKeyword("USING") {
		return OracleJoin{}, p.errAt(p.peek(), "Oracle 受限只读模式不支持 JOIN USING，请显式指定 ON 条件")
	}

	var onExpr OracleExpr
	if joinType == OracleJoinCross {
		if p.isKeyword("ON") {
			return OracleJoin{}, p.errAt(p.peek(), "CROSS JOIN 不支持 ON 子句")
		}
	} else {
		if !p.matchKeyword("ON") {
			return OracleJoin{}, p.errAt(p.peek(), fmt.Sprintf("%s JOIN 缺少 ON 连接条件", joinType))
		}
		expr, err := p.parseOrExpr(0, oraExprOpts{allowAgg: false, allowNull: false})
		if err != nil {
			return OracleJoin{}, err
		}
		onExpr = expr
	}

	return OracleJoin{
		Type:  joinType,
		Table: *tblRef,
		On:    onExpr,
		Line:  startTok.line,
		Col:   startTok.col,
	}, nil
}

func (it OracleSelectItem) tokenRef() oraToken {
	return oraToken{line: it.Line, col: it.Col}
}

// ParseOracleRestrictedWhere parses a standalone WHERE predicate (without leading "WHERE" keyword),
// used to validate and parameterize BrowseTableRequest.FilterWhere safely.
// Subqueries, aggregates, functions, sequences, and constant-only tautologies (e.g. 1 = 1) are rejected.
func ParseOracleRestrictedWhere(src string) (OracleExpr, error) {
	tokens, err := lexOracle(src)
	if err != nil {
		return nil, err
	}
	p := &oracleParser{tokens: tokens}
	if p.peek().kind == oraTokEOF {
		return nil, p.errAt(p.peek(), "过滤条件不能为空")
	}
	expr, err := p.parseOrExpr(0, oraExprOpts{allowAgg: false, allowNull: false})
	if err != nil {
		return nil, err
	}
	if p.peek().kind != oraTokEOF {
		tok := p.peek()
		return nil, p.errAt(tok, fmt.Sprintf("过滤条件包含多余或不受支持的成分 %q", tok.raw))
	}
	if hasConstantOnlyPredicate(expr) {
		return nil, p.errAt(tokens[0], "过滤条件中每个比较条件均须引用表列，不支持纯常量条件 (如 1 = 1)")
	}
	return expr, nil
}

func (p *oracleParser) parseSelectList() ([]OracleSelectItem, error) {
	var items []OracleSelectItem
	for {
		if len(items) >= maxOracleSelectItems {
			return nil, p.errAt(p.peek(), "SELECT 投影列数超过上限")
		}
		item, err := p.parseSelectItem()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		if p.peek().kind != oraTokComma {
			break
		}
		p.next()
	}
	return items, nil
}

func (p *oracleParser) parseSelectItem() (OracleSelectItem, error) {
	tok := p.peek()

	// Unqualified wildcard *
	if tok.kind == oraTokStar {
		p.next()
		return OracleSelectItem{Kind: OracleSelectStar, Line: tok.line, Col: tok.col}, nil
	}

	// Qualified wildcard qual.*
	if tok.kind == oraTokIdent && p.peekAt(1).kind == oraTokDot && p.peekAt(2).kind == oraTokStar {
		if !tok.quoted && oracleClauseKeywords[tok.text] {
			return OracleSelectItem{}, p.errAt(tok, fmt.Sprintf("SELECT 投影中出现意外关键字 %s", tok.raw))
		}
		qual := OracleIdent{Name: tok.text, Quoted: tok.quoted, Line: tok.line, Col: tok.col}
		p.next() // qual
		p.next() // .
		p.next() // *
		return OracleSelectItem{
			Kind:      OracleSelectStar,
			Qualifier: qual,
			Line:      tok.line,
			Col:       tok.col,
		}, nil
	}

	expr, err := p.parseValueExpr(0, oraExprOpts{allowAgg: true, allowNull: true})
	if err != nil {
		return OracleSelectItem{}, err
	}
	alias, err := p.parseOptionalSelectAlias()
	if err != nil {
		return OracleSelectItem{}, err
	}

	item := OracleSelectItem{
		Expr:  expr,
		Alias: alias,
		Line:  tok.line,
		Col:   tok.col,
	}
	switch e := expr.(type) {
	case *OracleColRefExpr:
		item.Kind = OracleSelectColumn
		item.Qualifier = e.Ref.Qualifier
		item.Column = e.Ref.Column
	case *OracleLiteralExpr:
		item.Kind = OracleSelectLiteral
		litCopy := e.Literal
		item.Literal = &litCopy
	case *OracleAggExpr:
		if e.Func == "COUNT" && e.Star {
			item.Kind = OracleSelectCountStar
		} else {
			item.Kind = OracleSelectExpr
		}
	default:
		item.Kind = OracleSelectExpr
	}
	return item, nil
}

func (p *oracleParser) parseOptionalSelectAlias() (OracleIdent, error) {
	if p.matchKeyword("AS") {
		tok := p.peek()
		if tok.kind != oraTokIdent || (!tok.quoted && oracleClauseKeywords[tok.text]) {
			return OracleIdent{}, p.errAt(tok, "AS 后缺少合法的列别名")
		}
		p.next()
		return OracleIdent{Name: tok.text, Quoted: tok.quoted, Line: tok.line, Col: tok.col}, nil
	}
	tok := p.peek()
	if tok.kind == oraTokIdent && (tok.quoted || !oracleClauseKeywords[tok.text]) {
		p.next()
		return OracleIdent{Name: tok.text, Quoted: tok.quoted, Line: tok.line, Col: tok.col}, nil
	}
	return OracleIdent{}, nil
}

func (p *oracleParser) parseTableRef() (*OracleTableRef, error) {
	tok := p.peek()
	if tok.kind == oraTokLParen {
		return nil, p.errAt(tok, "Oracle 受限只读模式不支持子查询 (FROM (...))")
	}
	if tok.kind == oraTokIdent && !tok.quoted && tok.text == "LATERAL" {
		return nil, p.errAt(tok, "Oracle 受限只读模式不支持 LATERAL 子查询")
	}
	if tok.kind != oraTokIdent || (!tok.quoted && oracleClauseKeywords[tok.text]) {
		return nil, p.errAt(tok, "FROM / JOIN 后缺少合法的表名")
	}
	if p.peekAt(1).kind == oraTokLParen {
		return nil, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式不支持表函数 %s(...)", tok.raw))
	}
	first := OracleIdent{Name: tok.text, Quoted: tok.quoted, Line: tok.line, Col: tok.col}
	p.next()

	ref := &OracleTableRef{}
	if p.peek().kind == oraTokDot {
		p.next()
		tblTok := p.peek()
		if tblTok.kind != oraTokIdent || (!tblTok.quoted && oracleClauseKeywords[tblTok.text]) {
			return nil, p.errAt(tblTok, "owner '.' 后缺少合法的表名")
		}
		if p.peekAt(1).kind == oraTokDot {
			return nil, p.errAt(p.peekAt(1), "Oracle 受限只读模式仅支持 [owner.]table 两段表名")
		}
		if p.peekAt(1).kind == oraTokLParen {
			return nil, p.errAt(tblTok, "Oracle 受限只读模式不支持表函数")
		}
		p.next()
		ref.Owner = first
		ref.Table = OracleIdent{Name: tblTok.text, Quoted: tblTok.quoted, Line: tblTok.line, Col: tblTok.col}
	} else {
		ref.Table = first
	}

	if p.peek().kind == oraTokAt {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持数据库链接 (@dblink)")
	}

	// Optional table alias: [AS] alias (reject Oracle flashback AS OF).
	// The compiler always emits Oracle-native alias syntax without AS.
	if p.matchKeyword("AS") {
		aliasTok := p.peek()
		if aliasTok.kind == oraTokIdent && !aliasTok.quoted && aliasTok.text == "OF" {
			return nil, p.errAt(aliasTok, "Oracle 受限只读模式不支持闪回查询 (AS OF)")
		}
		if aliasTok.kind != oraTokIdent || (!aliasTok.quoted && (oracleClauseKeywords[aliasTok.text] || aliasTok.text == "VERSIONS" || aliasTok.text == "FLASHBACK")) {
			return nil, p.errAt(aliasTok, "AS 后缺少合法的表别名")
		}
		p.next()
		ref.Alias = OracleIdent{Name: aliasTok.text, Quoted: aliasTok.quoted, Line: aliasTok.line, Col: aliasTok.col}
	} else {
		aliasTok := p.peek()
		if aliasTok.kind == oraTokIdent && (aliasTok.quoted || !oracleClauseKeywords[aliasTok.text]) {
			if aliasTok.quoted || (aliasTok.text != "VERSIONS" && aliasTok.text != "FLASHBACK" && aliasTok.text != "APPLY") {
				p.next()
				ref.Alias = OracleIdent{Name: aliasTok.text, Quoted: aliasTok.quoted, Line: aliasTok.line, Col: aliasTok.col}
			}
		}
	}

	return ref, nil
}

func (p *oracleParser) countExprNode(tok oraToken) error {
	p.exprNodes++
	if p.exprNodes > maxOracleExprNodes {
		return p.errAt(tok, "SQL 表达式过于复杂，超出受限解析上限")
	}
	return nil
}

// --- Value Expression Recursive-Descent Parser ---

func (p *oracleParser) parseValueExpr(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	if depth > maxOracleExprDepth {
		return nil, p.errAt(p.peek(), "表达式括号或嵌套过深")
	}
	return p.parseAddExpr(depth, opts)
}

func (p *oracleParser) parseAddExpr(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	left, err := p.parseMulExpr(depth, opts)
	if err != nil {
		return nil, err
	}
	for p.peek().kind == oraTokPlus || p.peek().kind == oraTokMinus {
		opTok := p.next()
		if err := p.countExprNode(opTok); err != nil {
			return nil, err
		}
		right, err := p.parseMulExpr(depth, opts)
		if err != nil {
			return nil, err
		}
		left = &OracleBinaryExpr{
			Op:    opTok.text,
			Left:  left,
			Right: right,
			Line:  opTok.line,
			Col:   opTok.col,
		}
	}
	return left, nil
}

func (p *oracleParser) parseMulExpr(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	left, err := p.parseUnaryExpr(depth, opts)
	if err != nil {
		return nil, err
	}
	for p.peek().kind == oraTokStar || p.peek().kind == oraTokSlash {
		opTok := p.next()
		if err := p.countExprNode(opTok); err != nil {
			return nil, err
		}
		right, err := p.parseUnaryExpr(depth, opts)
		if err != nil {
			return nil, err
		}
		left = &OracleBinaryExpr{
			Op:    opTok.text,
			Left:  left,
			Right: right,
			Line:  opTok.line,
			Col:   opTok.col,
		}
	}
	return left, nil
}

func (p *oracleParser) parseUnaryExpr(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	if depth > maxOracleExprDepth {
		return nil, p.errAt(p.peek(), "表达式括号或嵌套过深")
	}
	tok := p.peek()
	if tok.kind == oraTokPlus || tok.kind == oraTokMinus {
		// Fold signed numeric literal directly into OracleLiteral for exact NUMBER bind encoding.
		if p.peekAt(1).kind == oraTokNumber {
			p.next()
			numTok := p.next()
			if err := p.countExprNode(tok); err != nil {
				return nil, err
			}
			text := numTok.text
			if tok.kind == oraTokMinus {
				text = "-" + text
			}
			return &OracleLiteralExpr{
				Literal: OracleLiteral{Kind: OracleLitNumber, Text: text, Line: tok.line, Col: tok.col},
			}, nil
		}
		p.next()
		if err := p.countExprNode(tok); err != nil {
			return nil, err
		}
		inner, err := p.parseUnaryExpr(depth+1, opts)
		if err != nil {
			return nil, err
		}
		return &OracleUnaryExpr{Op: tok.text, Expr: inner, Line: tok.line, Col: tok.col}, nil
	}
	return p.parsePrimaryValue(depth, opts)
}

func (p *oracleParser) parsePrimaryValue(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	tok := p.peek()
	if err := p.countExprNode(tok); err != nil {
		return nil, err
	}

	// Parenthesized scalar expression (strictly rejecting subqueries)
	if tok.kind == oraTokLParen {
		p.next()
		if p.isKeyword("SELECT") || p.isKeyword("WITH") {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持子查询")
		}
		inner, err := p.parseValueExpr(depth+1, opts)
		if err != nil {
			return nil, err
		}
		if p.peek().kind != oraTokRParen {
			return nil, p.errAt(p.peek(), "表达式缺少闭合右括号 ')'")
		}
		p.next()
		return inner, nil
	}

	// CASE expression
	if p.isKeyword("CASE") {
		return p.parseCaseExpr(depth+1, opts)
	}

	// Safe aggregate function calls: COUNT/SUM/AVG/MIN/MAX(...)
	if tok.kind == oraTokIdent && !tok.quoted && oracleSafeAggFuncs[tok.text] && p.peekAt(1).kind == oraTokLParen {
		return p.parseAggExpr(depth+1, opts)
	}

	// Literals: string, number, DATE '...', TIMESTAMP '...', TRUE, FALSE, NULL
	if tok.kind == oraTokString || tok.kind == oraTokNumber {
		lit, err := p.parseLiteral(opts.allowNull)
		if err != nil {
			return nil, err
		}
		return &OracleLiteralExpr{Literal: lit}, nil
	}
	if tok.kind == oraTokIdent && !tok.quoted {
		switch tok.text {
		case "TRUE", "FALSE", "NULL":
			lit, err := p.parseLiteral(opts.allowNull)
			if err != nil {
				return nil, err
			}
			return &OracleLiteralExpr{Literal: lit}, nil
		case "DATE", "TIMESTAMP":
			if p.peekAt(1).kind == oraTokString {
				lit, err := p.parseLiteral(opts.allowNull)
				if err != nil {
					return nil, err
				}
				return &OracleLiteralExpr{Literal: lit}, nil
			}
		}
	}

	if tok.kind == oraTokColon {
		return nil, p.errAt(tok, "Oracle 受限只读模式不支持未绑定宿主变量 (:var)")
	}

	// Column reference (rejects arbitrary functions, package functions, sequences, pseudo-cols)
	col, err := p.parseColRef()
	if err != nil {
		return nil, err
	}
	return &OracleColRefExpr{Ref: col}, nil
}

func (p *oracleParser) parseAggExpr(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	fnTok := p.next() // COUNT | SUM | AVG | MIN | MAX
	if !opts.allowAgg {
		return nil, p.errAt(fnTok, fmt.Sprintf("聚合函数 %s(...) 不能出现在 WHERE / ON / GROUP BY 子句中", fnTok.text))
	}
	if opts.inAgg {
		return nil, p.errAt(fnTok, fmt.Sprintf("Oracle 受限只读模式不支持嵌套聚合函数 %s(...)", fnTok.text))
	}
	p.next() // '('

	agg := &OracleAggExpr{
		Func: fnTok.text,
		Line: fnTok.line,
		Col:  fnTok.col,
	}

	if p.peek().kind == oraTokStar {
		if fnTok.text != "COUNT" {
			return nil, p.errAt(p.peek(), fmt.Sprintf("聚合函数 %s 不支持 '*' 参数", fnTok.text))
		}
		p.next() // '*'
		agg.Star = true
	} else {
		if p.matchKeyword("DISTINCT") {
			agg.Distinct = true
			if p.peek().kind == oraTokStar {
				return nil, p.errAt(p.peek(), "COUNT(DISTINCT *) 语法无效，请指定列名或表达式")
			}
		} else if p.matchKeyword("ALL") {
			// explicit ALL is default
		}
		if p.peek().kind == oraTokRParen {
			return nil, p.errAt(p.peek(), fmt.Sprintf("聚合函数 %s() 缺少参数", fnTok.text))
		}
		argOpts := oraExprOpts{allowAgg: false, inAgg: true, allowNull: false}
		arg, err := p.parseValueExpr(depth, argOpts)
		if err != nil {
			return nil, err
		}
		agg.Arg = arg
	}

	if p.peek().kind == oraTokComma {
		return nil, p.errAt(p.peek(), fmt.Sprintf("聚合函数 %s(...) 仅接受单个参数", fnTok.text))
	}
	if p.peek().kind != oraTokRParen {
		return nil, p.errAt(p.peek(), fmt.Sprintf("聚合函数 %s(...) 缺少闭合右括号 ')'", fnTok.text))
	}
	p.next() // ')'

	// Reject analytic/window functions and Oracle aggregate modifiers fail-closed.
	if p.isKeyword("OVER") {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式暂不支持窗口函数 (OVER)")
	}
	if p.isKeyword("FILTER") || p.isKeyword("KEEP") || p.isKeyword("WITHIN") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式不支持聚合修饰子句 %s", p.peek().text))
	}
	return agg, nil
}

func (p *oracleParser) parseCaseExpr(depth int, opts oraExprOpts) (OracleValueExpr, error) {
	caseTok := p.next() // CASE
	res := &OracleCaseExpr{Line: caseTok.line, Col: caseTok.col}

	searched := p.isKeyword("WHEN")
	if !searched {
		opOpts := opts
		opOpts.allowNull = false
		operand, err := p.parseValueExpr(depth, opOpts)
		if err != nil {
			return nil, err
		}
		res.Operand = operand
	}

	for p.matchKeyword("WHEN") {
		whenTok := p.peekAt(-1)
		if len(res.Whens) >= maxOracleCaseWhens {
			return nil, p.errAt(whenTok, "CASE WHEN 分支数超过受限解析上限")
		}
		if err := p.countExprNode(whenTok); err != nil {
			return nil, err
		}
		w := OracleCaseWhen{Line: whenTok.line, Col: whenTok.col}
		if searched {
			condOpts := opts
			condOpts.allowNull = false
			cond, err := p.parseOrExpr(depth, condOpts)
			if err != nil {
				return nil, err
			}
			w.Cond = cond
		} else {
			matchOpts := opts
			matchOpts.allowNull = false
			matchExpr, err := p.parseValueExpr(depth, matchOpts)
			if err != nil {
				return nil, err
			}
			w.Match = matchExpr
		}
		if !p.matchKeyword("THEN") {
			return nil, p.errAt(p.peek(), "CASE WHEN 缺少 THEN")
		}
		thenOpts := opts
		thenOpts.allowNull = true
		thenExpr, err := p.parseValueExpr(depth, thenOpts)
		if err != nil {
			return nil, err
		}
		w.Then = thenExpr
		res.Whens = append(res.Whens, w)
	}

	if len(res.Whens) == 0 {
		return nil, p.errAt(p.peek(), "CASE 表达式至少需要一个 WHEN ... THEN 分支")
	}

	if p.matchKeyword("ELSE") {
		elseOpts := opts
		elseOpts.allowNull = true
		elseExpr, err := p.parseValueExpr(depth, elseOpts)
		if err != nil {
			return nil, err
		}
		res.Else = elseExpr
	}

	if !p.matchKeyword("END") {
		return nil, p.errAt(p.peek(), "CASE 表达式缺少 END")
	}
	return res, nil
}

// --- Boolean Predicate Recursive-Descent Parser ---

func (p *oracleParser) parseOrExpr(depth int, opts oraExprOpts) (OracleExpr, error) {
	if depth > maxOracleExprDepth {
		return nil, p.errAt(p.peek(), "条件括号或逻辑嵌套过深")
	}
	left, err := p.parseAndExpr(depth, opts)
	if err != nil {
		return nil, err
	}
	for p.matchKeyword("OR") {
		opTok := p.peekAt(-1)
		if err := p.countExprNode(opTok); err != nil {
			return nil, err
		}
		right, err := p.parseAndExpr(depth, opts)
		if err != nil {
			return nil, err
		}
		left = &OracleLogicalExpr{Op: "OR", Left: left, Right: right}
	}
	return left, nil
}

func (p *oracleParser) parseAndExpr(depth int, opts oraExprOpts) (OracleExpr, error) {
	left, err := p.parseNotExpr(depth, opts)
	if err != nil {
		return nil, err
	}
	for p.matchKeyword("AND") {
		opTok := p.peekAt(-1)
		if err := p.countExprNode(opTok); err != nil {
			return nil, err
		}
		right, err := p.parseNotExpr(depth, opts)
		if err != nil {
			return nil, err
		}
		left = &OracleLogicalExpr{Op: "AND", Left: left, Right: right}
	}
	return left, nil
}

func (p *oracleParser) parseNotExpr(depth int, opts oraExprOpts) (OracleExpr, error) {
	if depth > maxOracleExprDepth {
		return nil, p.errAt(p.peek(), "条件括号或逻辑嵌套过深")
	}
	if p.matchKeyword("NOT") {
		tok := p.peekAt(-1)
		if err := p.countExprNode(tok); err != nil {
			return nil, err
		}
		inner, err := p.parseNotExpr(depth+1, opts)
		if err != nil {
			return nil, err
		}
		return &OracleNotExpr{Expr: inner}, nil
	}
	return p.parsePrimaryExpr(depth, opts)
}

func (p *oracleParser) startsValueOrPredicateOp() bool {
	tok := p.peek()
	switch tok.kind {
	case oraTokPlus, oraTokMinus, oraTokStar, oraTokSlash,
		oraTokEq, oraTokNeq, oraTokLt, oraTokLte, oraTokGt, oraTokGte:
		return true
	case oraTokIdent:
		if tok.quoted {
			return false
		}
		switch tok.text {
		case "IS", "IN", "BETWEEN", "LIKE":
			return true
		case "NOT":
			return p.isKeywordAt(1, "IN") || p.isKeywordAt(1, "BETWEEN") || p.isKeywordAt(1, "LIKE")
		}
	}
	return false
}

func (p *oracleParser) parsePrimaryExpr(depth int, opts oraExprOpts) (OracleExpr, error) {
	tok := p.peek()
	if err := p.countExprNode(tok); err != nil {
		return nil, err
	}

	if p.isKeyword("EXISTS") {
		return nil, p.errAt(tok, "Oracle 受限只读模式不支持 EXISTS 子查询")
	}

	// Disambiguate parenthesized boolean predicate "(a = 1 OR b = 2)" vs
	// parenthesized scalar expression LHS "(a + b) > 10" while rejecting subqueries "(SELECT ...)".
	if tok.kind == oraTokLParen {
		// Look past nested '(' to reject subqueries immediately.
		look := 1
		for p.peekAt(look).kind == oraTokLParen {
			look++
		}
		if p.isKeywordAt(look, "SELECT") || p.isKeywordAt(look, "WITH") {
			return nil, p.errAt(p.peekAt(look), "Oracle 受限只读模式不支持子查询")
		}

		savedPos := p.pos
		p.next() // '('
		inner, innerErr := p.parseOrExpr(depth+1, opts)
		if innerErr == nil {
			if p.peek().kind != oraTokRParen {
				return nil, p.errAt(p.peek(), "条件缺少闭合右括号 ')'")
			}
			p.next() // ')'
			if !p.startsValueOrPredicateOp() {
				return inner, nil
			}
		} else if p.exprNodes > maxOracleExprNodes {
			return nil, innerErr
		}
		// Backtrack without refunding p.exprNodes so deeply nested parens cannot trigger exponential work.
		p.pos = savedPos
	}

	valOpts := opts
	valOpts.allowNull = false
	lhs, err := p.parseValueExpr(depth, valOpts)
	if err != nil {
		return nil, err
	}

	// IS [NOT] NULL
	if p.matchKeyword("IS") {
		neg := p.matchKeyword("NOT")
		if !p.matchKeyword("NULL") {
			return nil, p.errAt(p.peek(), "IS [NOT] 后仅支持 NULL")
		}
		return &OracleIsNullExpr{Expr: lhs, Not: neg}, nil
	}

	// Optional NOT before IN / BETWEEN / LIKE
	neg := p.matchKeyword("NOT")

	if p.matchKeyword("IN") {
		if p.peek().kind != oraTokLParen {
			return nil, p.errAt(p.peek(), "IN 后缺少 '('")
		}
		p.next()
		if p.isKeyword("SELECT") || p.isKeyword("WITH") {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持 IN 子查询")
		}
		var items []OracleValueExpr
		for {
			if len(items) >= maxOracleInItems {
				return nil, p.errAt(p.peek(), "IN 列表项数超过上限")
			}
			item, err := p.parseValueExpr(depth+1, valOpts)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
			if p.peek().kind != oraTokComma {
				break
			}
			p.next()
		}
		if p.peek().kind != oraTokRParen {
			return nil, p.errAt(p.peek(), "IN 列表缺少闭合右括号 ')'")
		}
		p.next()
		return &OracleInExpr{Expr: lhs, Not: neg, Items: items}, nil
	}

	if p.matchKeyword("BETWEEN") {
		low, err := p.parseValueExpr(depth+1, valOpts)
		if err != nil {
			return nil, err
		}
		if !p.matchKeyword("AND") {
			return nil, p.errAt(p.peek(), "BETWEEN 缺少 AND")
		}
		high, err := p.parseValueExpr(depth+1, valOpts)
		if err != nil {
			return nil, err
		}
		return &OracleBetweenExpr{Expr: lhs, Not: neg, Low: low, High: high}, nil
	}

	if p.matchKeyword("LIKE") {
		pat, err := p.parseValueExpr(depth+1, valOpts)
		if err != nil {
			return nil, err
		}
		if litExpr, ok := pat.(*OracleLiteralExpr); ok && litExpr.Literal.Kind != OracleLitString {
			return nil, p.errAt(oraToken{line: litExpr.Literal.Line, col: litExpr.Literal.Col}, "LIKE 模式必须为字符串表达式或字面量")
		}
		var esc *OracleLiteral
		if p.matchKeyword("ESCAPE") {
			eLit, err := p.parseLiteral(false)
			if err != nil {
				return nil, err
			}
			if eLit.Kind != OracleLitString || utf8.RuneCountInString(eLit.Text) != 1 {
				return nil, p.errAt(oraToken{line: eLit.Line, col: eLit.Col}, "LIKE ESCAPE 必须为单字符字符串字面量")
			}
			esc = &eLit
		}
		return &OracleLikeExpr{Expr: lhs, Not: neg, Pattern: pat, Escape: esc}, nil
	}

	if neg {
		return nil, p.errAt(p.peek(), "表达式后的 NOT 仅支持 NOT IN / NOT BETWEEN / NOT LIKE")
	}

	op, ok := p.parseCompareOp()
	if !ok {
		return nil, p.errAt(p.peek(), "条件中缺少受支持的比较运算符 (=, !=, <>, <, <=, >, >=, IS NULL, IN, BETWEEN, LIKE)")
	}
	if p.isKeyword("ANY") || p.isKeyword("ALL") || p.isKeyword("SOME") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式不支持 %s 子查询比较", p.peek().text))
	}
	rhs, err := p.parseValueExpr(depth+1, valOpts)
	if err != nil {
		return nil, err
	}
	return &OracleCompareExpr{Left: lhs, Op: op, Right: rhs}, nil
}

func (p *oracleParser) parseColRef() (OracleColRef, error) {
	tok := p.peek()
	if tok.kind != oraTokIdent {
		return OracleColRef{}, p.errAt(tok, fmt.Sprintf("此处需要列名或受控表达式，不支持 %q", tok.raw))
	}
	if p.peekAt(1).kind == oraTokLParen {
		return OracleColRef{}, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式禁止调用函数 %s(...)", tok.raw))
	}
	if !tok.quoted {
		if oracleClauseKeywords[tok.text] {
			return OracleColRef{}, p.errAt(tok, fmt.Sprintf("此处需要列名或表达式，出现意外关键字 %s", tok.raw))
		}
		if oracleDisallowedUnquotedPseudoCols[tok.text] {
			return OracleColRef{}, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式不支持伪列或环境函数 %s", tok.raw))
		}
	}
	first := OracleIdent{Name: tok.text, Quoted: tok.quoted, Line: tok.line, Col: tok.col}
	p.next()
	if p.peek().kind == oraTokDot {
		p.next()
		colTok := p.peek()
		if colTok.kind != oraTokIdent {
			return OracleColRef{}, p.errAt(colTok, "限定符 '.' 后缺少有效列名")
		}
		if p.peekAt(1).kind == oraTokLParen {
			return OracleColRef{}, p.errAt(colTok, fmt.Sprintf("Oracle 受限只读模式禁止调用包或函数 %s.%s(...)", first.Name, colTok.raw))
		}
		if p.peekAt(1).kind == oraTokDot {
			return OracleColRef{}, p.errAt(p.peekAt(1), "Oracle 受限只读模式不支持三段式列引用或对象属性访问")
		}
		if !colTok.quoted && oracleDisallowedUnquotedPseudoCols[colTok.text] {
			return OracleColRef{}, p.errAt(colTok, fmt.Sprintf("Oracle 受限只读模式不支持序列或伪列 %s", colTok.raw))
		}
		p.next()
		return OracleColRef{
			Qualifier: first,
			Column:    OracleIdent{Name: colTok.text, Quoted: colTok.quoted, Line: colTok.line, Col: colTok.col},
			Line:      tok.line,
			Col:       tok.col,
		}, nil
	}
	return OracleColRef{Column: first, Line: tok.line, Col: tok.col}, nil
}

func (p *oracleParser) parseLiteral(allowNull bool) (OracleLiteral, error) {
	tok := p.peek()
	switch tok.kind {
	case oraTokString:
		p.next()
		return OracleLiteral{
			Kind:       OracleLitString,
			Text:       tok.text,
			IsNational: tok.isNational,
			Line:       tok.line,
			Col:        tok.col,
		}, nil
	case oraTokNumber:
		p.next()
		return OracleLiteral{Kind: OracleLitNumber, Text: tok.text, Line: tok.line, Col: tok.col}, nil
	case oraTokPlus, oraTokMinus:
		sign := tok.raw
		p.next()
		numTok := p.peek()
		if numTok.kind != oraTokNumber {
			return OracleLiteral{}, p.errAt(numTok, "符号后缺少数字字面量")
		}
		p.next()
		text := numTok.text
		if sign == "-" {
			text = "-" + text
		}
		return OracleLiteral{Kind: OracleLitNumber, Text: text, Line: tok.line, Col: tok.col}, nil
	case oraTokIdent:
		if !tok.quoted {
			switch tok.text {
			case "TRUE", "FALSE":
				p.next()
				return OracleLiteral{Kind: OracleLitBool, Text: tok.text, Line: tok.line, Col: tok.col}, nil
			case "NULL":
				if !allowNull {
					return OracleLiteral{}, p.errAt(tok, "NULL 比较请使用 IS NULL 或 IS NOT NULL")
				}
				p.next()
				return OracleLiteral{Kind: OracleLitNull, Text: "NULL", Line: tok.line, Col: tok.col}, nil
			case "DATE":
				if p.peekAt(1).kind == oraTokString {
					p.next()
					strTok := p.next()
					if err := validateOracleDateLiteral(strTok.text); err != nil {
						return OracleLiteral{}, p.errAt(strTok, err.Error())
					}
					return OracleLiteral{Kind: OracleLitDate, Text: strTok.text, Line: tok.line, Col: tok.col}, nil
				}
			case "TIMESTAMP":
				if p.peekAt(1).kind == oraTokString {
					p.next()
					strTok := p.next()
					if err := validateOracleTimestampLiteral(strTok.text); err != nil {
						return OracleLiteral{}, p.errAt(strTok, err.Error())
					}
					return OracleLiteral{Kind: OracleLitTimestamp, Text: strTok.text, Line: tok.line, Col: tok.col}, nil
				}
			}
		}
	}
	if tok.kind == oraTokColon {
		return OracleLiteral{}, p.errAt(tok, "Oracle 受限只读模式不支持未绑定宿主变量 (:var)")
	}
	return OracleLiteral{}, p.errAt(tok, fmt.Sprintf("此处仅支持受控字面量 (字符串/数字/DATE/TIMESTAMP/TRUE/FALSE)，不支持 %q", tok.raw))
}

func validateOracleDateLiteral(s string) error {
	if len(s) != 10 {
		return fmt.Errorf("DATE 字面量格式必须为 YYYY-MM-DD")
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Year() < 1 || t.Year() > 9999 {
		return fmt.Errorf("无效的 DATE 字面量 %q，格式必须为 YYYY-MM-DD", s)
	}
	return nil
}

func validateOracleTimestampLiteral(s string) error {
	base := s
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		frac := s[dot+1:]
		if len(frac) == 0 || len(frac) > 9 {
			return fmt.Errorf("TIMESTAMP 小数秒长度必须为 1 到 9 位")
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return fmt.Errorf("TIMESTAMP 小数秒包含非数字字符")
			}
		}
		base = s[:dot]
	}
	if len(base) != 19 {
		return fmt.Errorf("TIMESTAMP 字面量格式必须为 YYYY-MM-DD HH:MM:SS[.fff]")
	}
	t, err := time.Parse("2006-01-02 15:04:05", base)
	if err != nil || t.Year() < 1 || t.Year() > 9999 {
		return fmt.Errorf("无效的 TIMESTAMP 字面量 %q", s)
	}
	return nil
}

func (p *oracleParser) parseCompareOp() (string, bool) {
	tok := p.peek()
	switch tok.kind {
	case oraTokEq:
		p.next()
		return "=", true
	case oraTokNeq:
		p.next()
		return tok.text, true
	case oraTokLt:
		p.next()
		return "<", true
	case oraTokLte:
		p.next()
		return "<=", true
	case oraTokGt:
		p.next()
		return ">", true
	case oraTokGte:
		p.next()
		return ">=", true
	default:
		return "", false
	}
}

func (p *oracleParser) parseGroupBy() ([]OracleValueExpr, error) {
	var items []OracleValueExpr
	for {
		if len(items) >= maxOracleGroupItems {
			return nil, p.errAt(p.peek(), "GROUP BY 分组项数超过上限")
		}
		tok := p.peek()
		if tok.kind == oraTokNumber {
			return nil, p.errAt(tok, "Oracle 受限只读模式不支持位置序号 GROUP BY，请指定列名或表达式")
		}
		expr, err := p.parseValueExpr(0, oraExprOpts{allowAgg: false, allowNull: false})
		if err != nil {
			return nil, err
		}
		items = append(items, expr)
		if p.peek().kind != oraTokComma {
			break
		}
		p.next()
	}
	return items, nil
}

func (p *oracleParser) parseOrderBy() ([]OracleOrderItem, error) {
	var items []OracleOrderItem
	for {
		if len(items) >= maxOracleOrderItems {
			return nil, p.errAt(p.peek(), "ORDER BY 排序项数超过上限")
		}
		tok := p.peek()
		if tok.kind == oraTokNumber {
			return nil, p.errAt(tok, "Oracle 受限只读模式不支持位置序号 ORDER BY，请指定列名或表达式")
		}
		expr, err := p.parseValueExpr(0, oraExprOpts{allowAgg: true, allowNull: false})
		if err != nil {
			return nil, err
		}
		item := OracleOrderItem{Expr: expr, Line: tok.line, Col: tok.col}
		if p.matchKeyword("ASC") {
			item.Desc = false
		} else if p.matchKeyword("DESC") {
			item.Desc = true
		}
		if p.matchKeyword("NULLS") {
			if p.matchKeyword("FIRST") {
				item.Nulls = "FIRST"
			} else if p.matchKeyword("LAST") {
				item.Nulls = "LAST"
			} else {
				return nil, p.errAt(p.peek(), "NULLS 后仅支持 FIRST 或 LAST")
			}
		}
		items = append(items, item)
		if p.peek().kind != oraTokComma {
			break
		}
		p.next()
	}
	return items, nil
}

func (p *oracleParser) parseNonNegInt(label string) (int64, error) {
	tok := p.peek()
	if tok.kind != oraTokNumber || strings.ContainsAny(tok.text, ".eE") {
		return 0, p.errAt(tok, fmt.Sprintf("%s 必须为非负整数", label))
	}
	v, err := strconv.ParseInt(tok.text, 10, 64)
	if err != nil || v < 0 {
		return 0, p.errAt(tok, fmt.Sprintf("%s 超出有效整数范围", label))
	}
	p.next()
	return v, nil
}

func (p *oracleParser) parseRowLimit() (OracleRowLimit, error) {
	var lim OracleRowLimit
	if p.matchKeyword("OFFSET") {
		v, err := p.parseNonNegInt("OFFSET 行数")
		if err != nil {
			return lim, err
		}
		if !p.matchKeyword("ROW") && !p.matchKeyword("ROWS") {
			return lim, p.errAt(p.peek(), "OFFSET 行数后缺少 ROW 或 ROWS")
		}
		lim.HasOffset = true
		lim.Offset = v
	}
	if p.matchKeyword("FETCH") {
		if !p.matchKeyword("FIRST") && !p.matchKeyword("NEXT") {
			return lim, p.errAt(p.peek(), "FETCH 后必须为 FIRST 或 NEXT")
		}
		v, err := p.parseNonNegInt("FETCH 行数")
		if err != nil {
			return lim, err
		}
		if v == 0 {
			return lim, p.errAt(p.peekAt(-1), "FETCH 行数必须为正整数")
		}
		if p.isKeyword("PERCENT") {
			return lim, p.errAt(p.peek(), "Oracle 受限只读模式不支持 FETCH PERCENT")
		}
		if !p.matchKeyword("ROW") && !p.matchKeyword("ROWS") {
			return lim, p.errAt(p.peek(), "FETCH 行数后缺少 ROW 或 ROWS")
		}
		if p.isKeyword("WITH") {
			return lim, p.errAt(p.peek(), "Oracle 受限只读模式不支持 WITH TIES，请使用 ONLY")
		}
		if !p.matchKeyword("ONLY") {
			return lim, p.errAt(p.peek(), "FETCH 子句缺少 ONLY")
		}
		lim.HasFetch = true
		lim.Fetch = v
	}
	return lim, nil
}

// --- Post-parse AST semantic validators ---

func validateCTEs(ctes []OracleCTE) error {
	for i := range ctes {
		disallowed := make(map[string]bool, len(ctes)-i)
		for j := i; j < len(ctes); j++ {
			disallowed[ctes[j].Name.Name] = true
		}
		checkRef := func(ref OracleTableRef) error {
			if ref.Owner.Name == "" && disallowed[ref.Table.Name] {
				return &OracleParseError{
					Line:    ref.Table.Line,
					Col:     ref.Table.Col,
					Message: fmt.Sprintf("Oracle 受限只读模式不支持递归或前向引用的 CTE %q", ref.Table.Name),
				}
			}
			return nil
		}
		q := ctes[i].Query
		if q.Table != nil {
			if err := checkRef(*q.Table); err != nil {
				return err
			}
		}
		for _, j := range q.Joins {
			if err := checkRef(j.Table); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSelectCore(sel *OracleSelectCore, isCTE bool, hasExplicitCTECols bool) error {
	if sel.IsDual {
		for _, it := range sel.Items {
			if it.Kind == OracleSelectStar {
				return &OracleParseError{Line: it.Line, Col: it.Col, Message: "FROM DUAL 常量探测不支持通配符 '*'"}
			}
			if valueExprHasColRef(it.Expr) {
				return &OracleParseError{Line: it.Line, Col: it.Col, Message: "FROM DUAL 常量探测不支持引用列名"}
			}
			if isCTE && !hasExplicitCTECols && it.Alias.Name == "" {
				return &OracleParseError{Line: it.Line, Col: it.Col, Message: "CTE 中未指定列名列表时，表达式必须声明列别名"}
			}
		}
		return nil
	}

	if sel.Table == nil {
		return &OracleParseError{Line: 1, Col: 1, Message: "SELECT 缺少 FROM 表目标"}
	}

	// Track visible table/alias names incrementally so ON clauses cannot forward-reference later joins
	// and duplicate table aliases are rejected upfront.
	visible := map[string]bool{
		sel.Table.EffectiveName(): true,
	}

	checkQualIn := func(scope map[string]bool) func(OracleIdent) error {
		return func(q OracleIdent) error {
			if q.Name == "" {
				return nil
			}
			if !scope[q.Name] {
				return &OracleParseError{
					Line:    q.Line,
					Col:     q.Col,
					Message: fmt.Sprintf("列限定符 %q 未在 FROM 或 JOIN 子句中定义", q.Name),
				}
			}
			return nil
		}
	}

	for _, j := range sel.Joins {
		eff := j.Table.EffectiveName()
		if visible[eff] {
			line, col := j.Table.Table.Line, j.Table.Table.Col
			if j.Table.Alias.Name != "" {
				line, col = j.Table.Alias.Line, j.Table.Alias.Col
			}
			return &OracleParseError{
				Line:    line,
				Col:     col,
				Message: fmt.Sprintf("FROM / JOIN 中存在重复的表名或别名 %q，请为每张表指定唯一别名", eff),
			}
		}
		visible[eff] = true
		if j.On != nil {
			if err := validatePredQualifiers(j.On, checkQualIn(visible)); err != nil {
				return err
			}
		}
	}

	checkAll := checkQualIn(visible)
	for _, it := range sel.Items {
		if it.Kind == OracleSelectStar {
			if err := checkAll(it.Qualifier); err != nil {
				return err
			}
			continue
		}
		if err := validateValueExprQualifiers(it.Expr, checkAll); err != nil {
			return err
		}
		if isCTE && !hasExplicitCTECols && it.Alias.Name == "" && it.Kind != OracleSelectColumn {
			return &OracleParseError{
				Line:    it.Line,
				Col:     it.Col,
				Message: "CTE 中未指定列名列表时，聚合或计算表达式必须声明列别名",
			}
		}
	}
	if err := validatePredQualifiers(sel.Where, checkAll); err != nil {
		return err
	}
	for _, g := range sel.GroupBy {
		if err := validateValueExprQualifiers(g, checkAll); err != nil {
			return err
		}
	}
	if err := validatePredQualifiers(sel.Having, checkAll); err != nil {
		return err
	}
	for _, ord := range sel.OrderBy {
		if err := validateValueExprQualifiers(ord.Expr, checkAll); err != nil {
			return err
		}
	}

	// Enforce single-group aggregate consistency when GROUP BY is absent.
	if len(sel.GroupBy) == 0 {
		hasAgg := predHasAgg(sel.Having)
		for _, it := range sel.Items {
			if it.Kind != OracleSelectStar && valueExprHasAgg(it.Expr) {
				hasAgg = true
				break
			}
		}
		if hasAgg {
			aggAliases := make(map[string]bool)
			for _, it := range sel.Items {
				if it.Kind == OracleSelectStar {
					return &OracleParseError{Line: it.Line, Col: it.Col, Message: "无 GROUP BY 时，通配符 '*' 不能与聚合函数混用"}
				}
				if valueExprHasUnaggregatedCol(it.Expr) {
					return &OracleParseError{Line: it.Line, Col: it.Col, Message: "无 GROUP BY 时，普通列不能与聚合函数混用，请添加 GROUP BY 子句"}
				}
				if it.Alias.Name != "" {
					aggAliases[it.Alias.Name] = true
				}
			}
			for _, ord := range sel.OrderBy {
				if colRef, ok := ord.Expr.(*OracleColRefExpr); ok && colRef.Ref.Qualifier.Name == "" && aggAliases[colRef.Ref.Column.Name] {
					continue
				}
				if valueExprHasUnaggregatedCol(ord.Expr) {
					return &OracleParseError{Line: ord.Line, Col: ord.Col, Message: "无 GROUP BY 的聚合查询不支持按未聚合列排序"}
				}
			}
		}
	}

	return nil
}

func validateValueExprQualifiers(expr OracleValueExpr, checkQual func(OracleIdent) error) error {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *OracleColRefExpr:
		return checkQual(e.Ref.Qualifier)
	case *OracleLiteralExpr:
		return nil
	case *OracleUnaryExpr:
		return validateValueExprQualifiers(e.Expr, checkQual)
	case *OracleBinaryExpr:
		if err := validateValueExprQualifiers(e.Left, checkQual); err != nil {
			return err
		}
		return validateValueExprQualifiers(e.Right, checkQual)
	case *OracleAggExpr:
		if e.Star {
			return nil
		}
		return validateValueExprQualifiers(e.Arg, checkQual)
	case *OracleCaseExpr:
		if err := validateValueExprQualifiers(e.Operand, checkQual); err != nil {
			return err
		}
		for _, w := range e.Whens {
			if w.Cond != nil {
				if err := validatePredQualifiers(w.Cond, checkQual); err != nil {
					return err
				}
			}
			if w.Match != nil {
				if err := validateValueExprQualifiers(w.Match, checkQual); err != nil {
					return err
				}
			}
			if err := validateValueExprQualifiers(w.Then, checkQual); err != nil {
				return err
			}
		}
		return validateValueExprQualifiers(e.Else, checkQual)
	default:
		return nil
	}
}

func validatePredQualifiers(expr OracleExpr, checkQual func(OracleIdent) error) error {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *OracleLogicalExpr:
		if err := validatePredQualifiers(e.Left, checkQual); err != nil {
			return err
		}
		return validatePredQualifiers(e.Right, checkQual)
	case *OracleNotExpr:
		return validatePredQualifiers(e.Expr, checkQual)
	case *OracleIsNullExpr:
		return validateValueExprQualifiers(e.Expr, checkQual)
	case *OracleCompareExpr:
		if err := validateValueExprQualifiers(e.Left, checkQual); err != nil {
			return err
		}
		return validateValueExprQualifiers(e.Right, checkQual)
	case *OracleInExpr:
		if err := validateValueExprQualifiers(e.Expr, checkQual); err != nil {
			return err
		}
		for _, it := range e.Items {
			if err := validateValueExprQualifiers(it, checkQual); err != nil {
				return err
			}
		}
		return nil
	case *OracleBetweenExpr:
		if err := validateValueExprQualifiers(e.Expr, checkQual); err != nil {
			return err
		}
		if err := validateValueExprQualifiers(e.Low, checkQual); err != nil {
			return err
		}
		return validateValueExprQualifiers(e.High, checkQual)
	case *OracleLikeExpr:
		if err := validateValueExprQualifiers(e.Expr, checkQual); err != nil {
			return err
		}
		return validateValueExprQualifiers(e.Pattern, checkQual)
	default:
		return nil
	}
}

func valueExprHasColRef(expr OracleValueExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleColRefExpr:
		return true
	case *OracleLiteralExpr:
		return false
	case *OracleUnaryExpr:
		return valueExprHasColRef(e.Expr)
	case *OracleBinaryExpr:
		return valueExprHasColRef(e.Left) || valueExprHasColRef(e.Right)
	case *OracleAggExpr:
		return !e.Star && valueExprHasColRef(e.Arg)
	case *OracleCaseExpr:
		if valueExprHasColRef(e.Operand) || valueExprHasColRef(e.Else) {
			return true
		}
		for _, w := range e.Whens {
			if predHasColRef(w.Cond) || valueExprHasColRef(w.Match) || valueExprHasColRef(w.Then) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func predHasColRef(expr OracleExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleLogicalExpr:
		return predHasColRef(e.Left) || predHasColRef(e.Right)
	case *OracleNotExpr:
		return predHasColRef(e.Expr)
	case *OracleIsNullExpr:
		return valueExprHasColRef(e.Expr)
	case *OracleCompareExpr:
		return valueExprHasColRef(e.Left) || valueExprHasColRef(e.Right)
	case *OracleInExpr:
		if valueExprHasColRef(e.Expr) {
			return true
		}
		for _, it := range e.Items {
			if valueExprHasColRef(it) {
				return true
			}
		}
		return false
	case *OracleBetweenExpr:
		return valueExprHasColRef(e.Expr) || valueExprHasColRef(e.Low) || valueExprHasColRef(e.High)
	case *OracleLikeExpr:
		return valueExprHasColRef(e.Expr) || valueExprHasColRef(e.Pattern)
	default:
		return false
	}
}

func hasConstantOnlyPredicate(expr OracleExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleLogicalExpr:
		return hasConstantOnlyPredicate(e.Left) || hasConstantOnlyPredicate(e.Right)
	case *OracleNotExpr:
		return hasConstantOnlyPredicate(e.Expr)
	default:
		return !predHasColRef(expr)
	}
}

func valueExprHasAgg(expr OracleValueExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleAggExpr:
		return true
	case *OracleUnaryExpr:
		return valueExprHasAgg(e.Expr)
	case *OracleBinaryExpr:
		return valueExprHasAgg(e.Left) || valueExprHasAgg(e.Right)
	case *OracleCaseExpr:
		if valueExprHasAgg(e.Operand) || valueExprHasAgg(e.Else) {
			return true
		}
		for _, w := range e.Whens {
			if predHasAgg(w.Cond) || valueExprHasAgg(w.Match) || valueExprHasAgg(w.Then) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func predHasAgg(expr OracleExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleLogicalExpr:
		return predHasAgg(e.Left) || predHasAgg(e.Right)
	case *OracleNotExpr:
		return predHasAgg(e.Expr)
	case *OracleIsNullExpr:
		return valueExprHasAgg(e.Expr)
	case *OracleCompareExpr:
		return valueExprHasAgg(e.Left) || valueExprHasAgg(e.Right)
	case *OracleInExpr:
		if valueExprHasAgg(e.Expr) {
			return true
		}
		for _, it := range e.Items {
			if valueExprHasAgg(it) {
				return true
			}
		}
		return false
	case *OracleBetweenExpr:
		return valueExprHasAgg(e.Expr) || valueExprHasAgg(e.Low) || valueExprHasAgg(e.High)
	case *OracleLikeExpr:
		return valueExprHasAgg(e.Expr) || valueExprHasAgg(e.Pattern)
	default:
		return false
	}
}

func valueExprHasUnaggregatedCol(expr OracleValueExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleColRefExpr:
		return true
	case *OracleAggExpr:
		return false
	case *OracleUnaryExpr:
		return valueExprHasUnaggregatedCol(e.Expr)
	case *OracleBinaryExpr:
		return valueExprHasUnaggregatedCol(e.Left) || valueExprHasUnaggregatedCol(e.Right)
	case *OracleCaseExpr:
		if valueExprHasUnaggregatedCol(e.Operand) || valueExprHasUnaggregatedCol(e.Else) {
			return true
		}
		for _, w := range e.Whens {
			if predHasUnaggregatedCol(w.Cond) || valueExprHasUnaggregatedCol(w.Match) || valueExprHasUnaggregatedCol(w.Then) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func predHasUnaggregatedCol(expr OracleExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *OracleLogicalExpr:
		return predHasUnaggregatedCol(e.Left) || predHasUnaggregatedCol(e.Right)
	case *OracleNotExpr:
		return predHasUnaggregatedCol(e.Expr)
	case *OracleIsNullExpr:
		return valueExprHasUnaggregatedCol(e.Expr)
	case *OracleCompareExpr:
		return valueExprHasUnaggregatedCol(e.Left) || valueExprHasUnaggregatedCol(e.Right)
	case *OracleInExpr:
		if valueExprHasUnaggregatedCol(e.Expr) {
			return true
		}
		for _, it := range e.Items {
			if valueExprHasUnaggregatedCol(it) {
				return true
			}
		}
		return false
	case *OracleBetweenExpr:
		return valueExprHasUnaggregatedCol(e.Expr) || valueExprHasUnaggregatedCol(e.Low) || valueExprHasUnaggregatedCol(e.High)
	case *OracleLikeExpr:
		return valueExprHasUnaggregatedCol(e.Expr) || valueExprHasUnaggregatedCol(e.Pattern)
	default:
		return false
	}
}
