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

// OracleTableRef identifies one local Oracle table in a FROM clause.
type OracleTableRef struct {
	Owner OracleIdent
	Table OracleIdent
	Alias OracleIdent
}

type OracleSelectItemKind uint8

const (
	OracleSelectStar OracleSelectItemKind = iota
	OracleSelectCountStar
	OracleSelectColumn
	OracleSelectLiteral
)

type OracleSelectItem struct {
	Kind      OracleSelectItemKind
	Qualifier OracleIdent
	Column    OracleIdent
	Literal   *OracleLiteral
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

// OracleExpr is a boolean predicate node in a restricted Oracle WHERE clause.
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
	Column OracleColRef
	Not    bool
}

func (*OracleIsNullExpr) oracleExprNode() {}

type OracleCompareExpr struct {
	Column  OracleColRef
	Op      string // "=", "!=", "<>", "<", "<=", ">", ">="
	Literal OracleLiteral
}

func (*OracleCompareExpr) oracleExprNode() {}

type OracleInExpr struct {
	Column   OracleColRef
	Not      bool
	Literals []OracleLiteral
}

func (*OracleInExpr) oracleExprNode() {}

type OracleBetweenExpr struct {
	Column OracleColRef
	Not    bool
	Low    OracleLiteral
	High   OracleLiteral
}

func (*OracleBetweenExpr) oracleExprNode() {}

type OracleLikeExpr struct {
	Column  OracleColRef
	Not     bool
	Pattern OracleLiteral
	Escape  *OracleLiteral
}

func (*OracleLikeExpr) oracleExprNode() {}

type OracleOrderItem struct {
	Column OracleColRef
	Desc   bool
	Nulls  string // "" | "FIRST" | "LAST"
}

type OracleRowLimit struct {
	HasOffset bool
	Offset    int64
	HasFetch  bool
	Fetch     int64
}

// OracleRestrictedSelect is the fully parsed AST for one restricted read-only Oracle SELECT.
type OracleRestrictedSelect struct {
	IsDual   bool
	Distinct bool
	Items    []OracleSelectItem
	Table    *OracleTableRef
	Where    OracleExpr
	OrderBy  []OracleOrderItem
	Limit    OracleRowLimit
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

// oracleAltQuotePrefixLen checks whether s[start:] starts with Oracle string prefix
// q', Q', nq', nQ', Nq', NQ', n', N', or '.
// Returns (quoteIdx, isAlt, isNational, ok) where quoteIdx is the byte index of '\”.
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
	maxOracleExprNodes   = 512
	maxOracleInItems     = 256
	maxOracleSelectItems = 512
	maxOracleOrderItems  = 64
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
			hasDot := false
			hasExp := false
			for i < n && src[i] >= '0' && src[i] <= '9' {
				advanceByte()
			}
			if i < n && src[i] == '.' {
				hasDot = true
				advanceByte()
				for i < n && src[i] >= '0' && src[i] <= '9' {
					advanceByte()
				}
			}
			if i < n && (src[i] == 'e' || src[i] == 'E') {
				hasExp = true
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
			_ = hasDot
			_ = hasExp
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

// ParseOracleRestrictedSelect parses one complete restricted read-only Oracle SELECT statement.
// Rejects all DML, DDL, PL/SQL, SQL*Plus directives, multi-statement input, subqueries, joins,
// CTE/WITH, FOR UPDATE, functions, DB links, and unsupported expressions before database dispatch.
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
	if !p.matchKeyword("SELECT") {
		if first.kind == oraTokIdent && !first.quoted {
			switch first.text {
			case "WITH":
				return nil, p.errAt(first, "Oracle 受限只读模式暂不支持 WITH (CTE 或本地函数)，请执行单表 SELECT 查询")
			case "BEGIN", "DECLARE":
				return nil, p.errAt(first, "Oracle 受限只读模式不支持 PL/SQL 块")
			case "INSERT", "UPDATE", "DELETE", "MERGE", "CREATE", "ALTER", "DROP", "TRUNCATE", "GRANT", "REVOKE", "RENAME", "COMMENT", "PURGE", "FLASHBACK", "LOCK":
				return nil, p.errAt(first, fmt.Sprintf("Oracle 受限只读模式已拒绝 %s 语句", first.text))
			case "COMMIT", "ROLLBACK", "SAVEPOINT", "SET":
				return nil, p.errAt(first, fmt.Sprintf("Oracle 受限只读模式不支持会话或事务控制语句 (%s)", first.text))
			case "EXPLAIN":
				return nil, p.errAt(first, "Oracle 受限只读模式不支持 EXPLAIN PLAN (可能写入 PLAN_TABLE)")
			case "CALL", "EXEC", "EXECUTE":
				return nil, p.errAt(first, "Oracle 受限只读模式不支持过程调用 (CALL/EXEC)")
			}
		}
		return nil, p.errAt(first, "Oracle 受限只读模式仅支持单条标准 SELECT 查询")
	}

	res := &OracleRestrictedSelect{}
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

	// Parse single local table target (or SYS.DUAL / DUAL)
	tableRef, err := p.parseTableRef()
	if err != nil {
		return nil, err
	}

	// Reject joins, comma joins, DB links, flashback, pivot, sample
	if p.peek().kind == oraTokAt {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持数据库链接 (@dblink)")
	}
	if p.peek().kind == oraTokComma {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持多表连接 (JOIN / 逗号连接)")
	}
	if p.isKeyword("JOIN") || p.isKeyword("LEFT") || p.isKeyword("RIGHT") || p.isKeyword("INNER") ||
		p.isKeyword("OUTER") || p.isKeyword("FULL") || p.isKeyword("CROSS") || p.isKeyword("NATURAL") {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式暂不支持 JOIN，请执行单表 SELECT 查询")
	}
	if p.isKeyword("AS") || p.isKeyword("VERSIONS") || p.isKeyword("SAMPLE") || p.isKeyword("PIVOT") || p.isKeyword("UNPIVOT") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式不支持 FROM 子句中的 %s", p.peek().text))
	}

	isDualTarget := tableRef.Table.Name == "DUAL" && !tableRef.Table.Quoted &&
		(tableRef.Owner.Name == "" || (tableRef.Owner.Name == "SYS" && !tableRef.Owner.Quoted))

	hasLiteralItems := false
	hasTableItems := false
	hasCountStar := false
	for _, it := range res.Items {
		switch it.Kind {
		case OracleSelectLiteral:
			hasLiteralItems = true
		case OracleSelectCountStar:
			hasCountStar = true
			hasTableItems = true
		default:
			hasTableItems = true
		}
	}

	if hasCountStar && len(res.Items) > 1 {
		return nil, p.errAt(res.Items[0].tokenRef(), "COUNT(*) 不能与普通列或其它投影混用")
	}
	if hasCountStar && res.Distinct {
		return nil, p.errAt(res.Items[0].tokenRef(), "受限只读模式不支持 DISTINCT 与 COUNT(*) 组合")
	}

	if isDualTarget && hasLiteralItems && !hasTableItems {
		if res.Distinct {
			return nil, p.errAt(first, "FROM DUAL 常量探测不支持 DISTINCT")
		}
		if tableRef.Alias.Name != "" {
			return nil, p.errAt(p.peek(), "FROM DUAL 常量探测不支持表别名")
		}
		res.IsDual = true
	} else {
		if hasLiteralItems {
			return nil, p.errAt(res.Items[0].tokenRef(), "普通表受限 SELECT 投影仅支持列名、* 或 COUNT(*)，常量探测请使用 SELECT 1 FROM DUAL")
		}
		res.Table = tableRef
	}

	// Optional WHERE
	if p.matchKeyword("WHERE") {
		if res.IsDual {
			return nil, p.errAt(p.peekAt(-1), "FROM DUAL 常量探测不支持 WHERE 子句")
		}
		expr, err := p.parseOrExpr(0)
		if err != nil {
			return nil, err
		}
		res.Where = expr
	}

	// Reject GROUP BY, HAVING, CONNECT BY, START WITH, set operations
	if p.isKeyword("GROUP") || p.isKeyword("HAVING") || p.isKeyword("CONNECT") || p.isKeyword("START") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式暂不支持 %s 子句", p.peek().text))
	}
	if p.isKeyword("UNION") || p.isKeyword("INTERSECT") || p.isKeyword("MINUS") {
		return nil, p.errAt(p.peek(), fmt.Sprintf("Oracle 受限只读模式暂不支持集合运算 (%s)", p.peek().text))
	}

	// Optional ORDER BY
	if p.matchKeyword("ORDER") {
		if res.IsDual {
			return nil, p.errAt(p.peekAt(-1), "FROM DUAL 常量探测不支持 ORDER BY")
		}
		if hasCountStar {
			return nil, p.errAt(p.peekAt(-1), "COUNT(*) 查询不支持 ORDER BY")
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

	// Verify table/alias qualifiers across SELECT, WHERE, and ORDER BY when querying a table
	if res.Table != nil {
		if err := validateTableQualifiers(res); err != nil {
			return nil, err
		}
	}

	return res, nil
}

func (it OracleSelectItem) tokenRef() oraToken {
	return oraToken{line: it.Line, col: it.Col}
}

// ParseOracleRestrictedWhere parses a standalone WHERE predicate (without leading "WHERE" keyword),
// used to validate and parameterize BrowseTableRequest.FilterWhere safely.
func ParseOracleRestrictedWhere(src string) (OracleExpr, error) {
	tokens, err := lexOracle(src)
	if err != nil {
		return nil, err
	}
	p := &oracleParser{tokens: tokens}
	if p.peek().kind == oraTokEOF {
		return nil, p.errAt(p.peek(), "过滤条件不能为空")
	}
	expr, err := p.parseOrExpr(0)
	if err != nil {
		return nil, err
	}
	if p.peek().kind != oraTokEOF {
		tok := p.peek()
		return nil, p.errAt(tok, fmt.Sprintf("过滤条件包含多余或不受支持的成分 %q", tok.raw))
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

	// Wildcard *
	if tok.kind == oraTokStar {
		p.next()
		return OracleSelectItem{Kind: OracleSelectStar, Line: tok.line, Col: tok.col}, nil
	}

	// Literal item (accepted only for FROM DUAL; validated once FROM is parsed)
	if tok.kind == oraTokNumber || tok.kind == oraTokString || tok.kind == oraTokPlus || tok.kind == oraTokMinus ||
		(tok.kind == oraTokIdent && !tok.quoted && (tok.text == "NULL" || tok.text == "TRUE" || tok.text == "FALSE")) {
		lit, err := p.parseLiteral(true)
		if err != nil {
			return OracleSelectItem{}, err
		}
		alias, err := p.parseOptionalSelectAlias()
		if err != nil {
			return OracleSelectItem{}, err
		}
		return OracleSelectItem{
			Kind:    OracleSelectLiteral,
			Literal: &lit,
			Alias:   alias,
			Line:    tok.line,
			Col:     tok.col,
		}, nil
	}

	// COUNT(*)
	if tok.kind == oraTokIdent && !tok.quoted && tok.text == "COUNT" && p.peekAt(1).kind == oraTokLParen {
		p.next() // COUNT
		p.next() // (
		if p.peek().kind != oraTokStar {
			return OracleSelectItem{}, p.errAt(p.peek(), "Oracle 受限只读模式仅支持 COUNT(*)，不支持其它聚合参数或函数")
		}
		p.next() // *
		if p.peek().kind != oraTokRParen {
			return OracleSelectItem{}, p.errAt(p.peek(), "COUNT(*) 缺少闭合右括号")
		}
		p.next() // )
		alias, err := p.parseOptionalSelectAlias()
		if err != nil {
			return OracleSelectItem{}, err
		}
		return OracleSelectItem{
			Kind:  OracleSelectCountStar,
			Alias: alias,
			Line:  tok.line,
			Col:   tok.col,
		}, nil
	}

	if tok.kind != oraTokIdent {
		return OracleSelectItem{}, p.errAt(tok, fmt.Sprintf("SELECT 投影不支持表达式或符号 %q", tok.raw))
	}

	// Reject arbitrary function calls like fn(...) or schema.fn(...)
	if p.peekAt(1).kind == oraTokLParen {
		return OracleSelectItem{}, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式禁止调用函数 %s(...)", tok.raw))
	}

	// Reject reserved keywords or disallowed pseudo-columns when unquoted
	if !tok.quoted {
		if oracleClauseKeywords[tok.text] {
			return OracleSelectItem{}, p.errAt(tok, fmt.Sprintf("SELECT 投影中出现意外关键字 %s", tok.raw))
		}
		if oracleDisallowedUnquotedPseudoCols[tok.text] {
			return OracleSelectItem{}, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式不支持伪列或环境函数 %s", tok.raw))
		}
	}

	firstIdent := OracleIdent{Name: tok.text, Quoted: tok.quoted, Line: tok.line, Col: tok.col}
	p.next()

	// Check for qualifier: qual.* or qual.col (reject qual.fn(...) or a.b.c)
	if p.peek().kind == oraTokDot {
		p.next()
		if p.peek().kind == oraTokStar {
			p.next()
			return OracleSelectItem{
				Kind:      OracleSelectStar,
				Qualifier: firstIdent,
				Line:      tok.line,
				Col:       tok.col,
			}, nil
		}
		colTok := p.peek()
		if colTok.kind != oraTokIdent {
			return OracleSelectItem{}, p.errAt(colTok, "限定符 '.' 后缺少有效列名")
		}
		if p.peekAt(1).kind == oraTokLParen {
			return OracleSelectItem{}, p.errAt(colTok, fmt.Sprintf("Oracle 受限只读模式禁止调用包或函数 %s.%s(...)", firstIdent.Name, colTok.raw))
		}
		if p.peekAt(1).kind == oraTokDot {
			return OracleSelectItem{}, p.errAt(p.peekAt(1), "Oracle 受限只读模式不支持三段式列引用或对象属性访问")
		}
		if !colTok.quoted && oracleDisallowedUnquotedPseudoCols[colTok.text] {
			return OracleSelectItem{}, p.errAt(colTok, fmt.Sprintf("Oracle 受限只读模式不支持序列或伪列 %s", colTok.raw))
		}
		p.next()
		colIdent := OracleIdent{Name: colTok.text, Quoted: colTok.quoted, Line: colTok.line, Col: colTok.col}
		alias, err := p.parseOptionalSelectAlias()
		if err != nil {
			return OracleSelectItem{}, err
		}
		return OracleSelectItem{
			Kind:      OracleSelectColumn,
			Qualifier: firstIdent,
			Column:    colIdent,
			Alias:     alias,
			Line:      tok.line,
			Col:       tok.col,
		}, nil
	}

	alias, err := p.parseOptionalSelectAlias()
	if err != nil {
		return OracleSelectItem{}, err
	}
	return OracleSelectItem{
		Kind:   OracleSelectColumn,
		Column: firstIdent,
		Alias:  alias,
		Line:   tok.line,
		Col:    tok.col,
	}, nil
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
	if tok.kind != oraTokIdent || (!tok.quoted && oracleClauseKeywords[tok.text]) {
		return nil, p.errAt(tok, "FROM 后缺少合法的表名")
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

	// Optional table alias (Oracle does not allow AS before table alias)
	aliasTok := p.peek()
	if aliasTok.kind == oraTokIdent && (aliasTok.quoted || !oracleClauseKeywords[aliasTok.text]) {
		if aliasTok.quoted || (aliasTok.text != "VERSIONS" && aliasTok.text != "FLASHBACK") {
			p.next()
			ref.Alias = OracleIdent{Name: aliasTok.text, Quoted: aliasTok.quoted, Line: aliasTok.line, Col: aliasTok.col}
		}
	}

	return ref, nil
}

func (p *oracleParser) countExprNode(tok oraToken) error {
	p.exprNodes++
	if p.exprNodes > maxOracleExprNodes {
		return p.errAt(tok, "WHERE 过滤条件过于复杂，超出受限解析上限")
	}
	return nil
}

func (p *oracleParser) parseOrExpr(depth int) (OracleExpr, error) {
	if depth > maxOracleExprDepth {
		return nil, p.errAt(p.peek(), "WHERE 括号或逻辑嵌套过深")
	}
	left, err := p.parseAndExpr(depth)
	if err != nil {
		return nil, err
	}
	for p.matchKeyword("OR") {
		opTok := p.peekAt(-1)
		if err := p.countExprNode(opTok); err != nil {
			return nil, err
		}
		right, err := p.parseAndExpr(depth)
		if err != nil {
			return nil, err
		}
		left = &OracleLogicalExpr{Op: "OR", Left: left, Right: right}
	}
	return left, nil
}

func (p *oracleParser) parseAndExpr(depth int) (OracleExpr, error) {
	left, err := p.parseNotExpr(depth)
	if err != nil {
		return nil, err
	}
	for p.matchKeyword("AND") {
		opTok := p.peekAt(-1)
		if err := p.countExprNode(opTok); err != nil {
			return nil, err
		}
		right, err := p.parseNotExpr(depth)
		if err != nil {
			return nil, err
		}
		left = &OracleLogicalExpr{Op: "AND", Left: left, Right: right}
	}
	return left, nil
}

func (p *oracleParser) parseNotExpr(depth int) (OracleExpr, error) {
	if depth > maxOracleExprDepth {
		return nil, p.errAt(p.peek(), "WHERE 括号或逻辑嵌套过深")
	}
	if p.matchKeyword("NOT") {
		tok := p.peekAt(-1)
		if err := p.countExprNode(tok); err != nil {
			return nil, err
		}
		inner, err := p.parseNotExpr(depth + 1)
		if err != nil {
			return nil, err
		}
		return &OracleNotExpr{Expr: inner}, nil
	}
	return p.parsePrimaryExpr(depth)
}

func (p *oracleParser) parsePrimaryExpr(depth int) (OracleExpr, error) {
	tok := p.peek()
	if err := p.countExprNode(tok); err != nil {
		return nil, err
	}
	if tok.kind == oraTokLParen {
		p.next()
		if p.isKeyword("SELECT") || p.isKeyword("WITH") {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持子查询")
		}
		inner, err := p.parseOrExpr(depth + 1)
		if err != nil {
			return nil, err
		}
		if p.peek().kind != oraTokRParen {
			return nil, p.errAt(p.peek(), "WHERE 条件缺少闭合右括号")
		}
		p.next()
		return inner, nil
	}

	if p.isKeyword("EXISTS") {
		return nil, p.errAt(tok, "Oracle 受限只读模式不支持 EXISTS 子查询")
	}

	// Support literal <op> col as well as col <op> literal
	if p.isLiteralStart() {
		lit, err := p.parseLiteral(false)
		if err != nil {
			return nil, err
		}
		op, ok := p.parseCompareOp()
		if !ok {
			return nil, p.errAt(p.peek(), "WHERE 常量字面量后缺少受支持的比较运算符 (=, !=, <>, <, <=, >, >=)")
		}
		col, err := p.parseColRef()
		if err != nil {
			return nil, err
		}
		return &OracleCompareExpr{
			Column:  col,
			Op:      flipCompareOp(op),
			Literal: lit,
		}, nil
	}

	col, err := p.parseColRef()
	if err != nil {
		return nil, err
	}

	// IS [NOT] NULL
	if p.matchKeyword("IS") {
		neg := p.matchKeyword("NOT")
		if !p.matchKeyword("NULL") {
			return nil, p.errAt(p.peek(), "IS [NOT] 后仅支持 NULL")
		}
		return &OracleIsNullExpr{Column: col, Not: neg}, nil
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
		var lits []OracleLiteral
		for {
			if len(lits) >= maxOracleInItems {
				return nil, p.errAt(p.peek(), "IN 列表项数超过上限")
			}
			lit, err := p.parseLiteral(false)
			if err != nil {
				return nil, err
			}
			lits = append(lits, lit)
			if p.peek().kind != oraTokComma {
				break
			}
			p.next()
		}
		if p.peek().kind != oraTokRParen {
			return nil, p.errAt(p.peek(), "IN 列表缺少闭合右括号")
		}
		p.next()
		return &OracleInExpr{Column: col, Not: neg, Literals: lits}, nil
	}

	if p.matchKeyword("BETWEEN") {
		low, err := p.parseLiteral(false)
		if err != nil {
			return nil, err
		}
		if !p.matchKeyword("AND") {
			return nil, p.errAt(p.peek(), "BETWEEN 缺少 AND")
		}
		high, err := p.parseLiteral(false)
		if err != nil {
			return nil, err
		}
		return &OracleBetweenExpr{Column: col, Not: neg, Low: low, High: high}, nil
	}

	if p.matchKeyword("LIKE") {
		pat, err := p.parseLiteral(false)
		if err != nil {
			return nil, err
		}
		if pat.Kind != OracleLitString {
			return nil, p.errAt(oraToken{line: pat.Line, col: pat.Col}, "LIKE 模式必须为字符串字面量")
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
		return &OracleLikeExpr{Column: col, Not: neg, Pattern: pat, Escape: esc}, nil
	}

	if neg {
		return nil, p.errAt(p.peek(), "列名后的 NOT 仅支持 NOT IN / NOT BETWEEN / NOT LIKE")
	}

	op, ok := p.parseCompareOp()
	if !ok {
		return nil, p.errAt(p.peek(), "WHERE 条件中列名后缺少受支持的比较运算符 (=, !=, <>, <, <=, >, >=, IS NULL, IN, BETWEEN, LIKE)")
	}
	if p.peek().kind == oraTokLParen {
		return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持比较右侧使用子查询或括号表达式")
	}
	lit, err := p.parseLiteral(false)
	if err != nil {
		return nil, err
	}
	return &OracleCompareExpr{Column: col, Op: op, Literal: lit}, nil
}

func (p *oracleParser) parseColRef() (OracleColRef, error) {
	tok := p.peek()
	if tok.kind != oraTokIdent {
		return OracleColRef{}, p.errAt(tok, fmt.Sprintf("此处需要列名，不支持 %q", tok.raw))
	}
	if p.peekAt(1).kind == oraTokLParen {
		return OracleColRef{}, p.errAt(tok, fmt.Sprintf("Oracle 受限只读模式禁止调用函数 %s(...)", tok.raw))
	}
	if !tok.quoted {
		if oracleClauseKeywords[tok.text] {
			return OracleColRef{}, p.errAt(tok, fmt.Sprintf("此处需要列名，出现意外关键字 %s", tok.raw))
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
			return OracleColRef{}, p.errAt(colTok, fmt.Sprintf("Oracle 受限只读模式禁止调用函数 %s.%s(...)", first.Name, colTok.raw))
		}
		if p.peekAt(1).kind == oraTokDot {
			return OracleColRef{}, p.errAt(p.peekAt(1), "Oracle 受限只读模式不支持三段式列引用")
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

func (p *oracleParser) isLiteralStart() bool {
	tok := p.peek()
	switch tok.kind {
	case oraTokString, oraTokNumber, oraTokPlus, oraTokMinus:
		return true
	case oraTokIdent:
		if tok.quoted {
			return false
		}
		if tok.text == "TRUE" || tok.text == "FALSE" {
			return true
		}
		if (tok.text == "DATE" || tok.text == "TIMESTAMP") && p.peekAt(1).kind == oraTokString {
			return true
		}
	}
	return false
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

func flipCompareOp(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	default:
		return op
	}
}

func (p *oracleParser) parseOrderBy() ([]OracleOrderItem, error) {
	var items []OracleOrderItem
	for {
		if len(items) >= maxOracleOrderItems {
			return nil, p.errAt(p.peek(), "ORDER BY 排序项数超过上限")
		}
		if p.peek().kind == oraTokNumber {
			return nil, p.errAt(p.peek(), "Oracle 受限只读模式不支持位置序号 ORDER BY，请指定列名")
		}
		col, err := p.parseColRef()
		if err != nil {
			return nil, err
		}
		item := OracleOrderItem{Column: col}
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

func validateTableQualifiers(sel *OracleRestrictedSelect) error {
	expected := sel.Table.Table.Name
	if sel.Table.Alias.Name != "" {
		expected = sel.Table.Alias.Name
	}
	checkQual := func(q OracleIdent) error {
		if q.Name == "" {
			return nil
		}
		if q.Name != expected {
			return &OracleParseError{
				Line:    q.Line,
				Col:     q.Col,
				Message: fmt.Sprintf("列限定符 %q 与 FROM 目标 %q 不匹配", q.Name, expected),
			}
		}
		return nil
	}
	for _, it := range sel.Items {
		if err := checkQual(it.Qualifier); err != nil {
			return err
		}
	}
	if err := validateExprQualifiers(sel.Where, checkQual); err != nil {
		return err
	}
	for _, ord := range sel.OrderBy {
		if err := checkQual(ord.Column.Qualifier); err != nil {
			return err
		}
	}
	return nil
}

func validateExprQualifiers(expr OracleExpr, checkQual func(OracleIdent) error) error {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *OracleLogicalExpr:
		if err := validateExprQualifiers(e.Left, checkQual); err != nil {
			return err
		}
		return validateExprQualifiers(e.Right, checkQual)
	case *OracleNotExpr:
		return validateExprQualifiers(e.Expr, checkQual)
	case *OracleIsNullExpr:
		return checkQual(e.Column.Qualifier)
	case *OracleCompareExpr:
		return checkQual(e.Column.Qualifier)
	case *OracleInExpr:
		return checkQual(e.Column.Qualifier)
	case *OracleBetweenExpr:
		return checkQual(e.Column.Qualifier)
	case *OracleLikeExpr:
		return checkQual(e.Column.Qualifier)
	default:
		return nil
	}
}
