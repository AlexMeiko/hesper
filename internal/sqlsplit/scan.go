package sqlsplit

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"hesper/internal/dto"
)

const (
	// DefaultMaxStmtBytes caps one streamed SQL statement at 64 MiB.
	DefaultMaxStmtBytes = 64 << 20
	defaultScanChunk    = 64 << 10
)

// ScanOptions configures the incremental streaming SQL scanner.
type ScanOptions struct {
	MaxStmtBytes int // <= 0 defaults to DefaultMaxStmtBytes (64 MiB)
	ChunkSize    int // <= 0 defaults to 64 KiB
}

type scanLexMode uint8

const (
	lexNormal scanLexMode = iota
	lexLineComment
	lexBlockComment
	lexSingleQuote
	lexPGSQAfterClose
	lexDoubleQuote
	lexBacktick
	lexBracket
	lexDollarQuote
	lexOracleQQuote
)

// Scan incrementally scans SQL statements from r using the exact same dialect lexical rules
// and compound-block state machine as Split, while keeping memory bounded to O(single statement).
//
// Features & guardrails:
//   - Strips a leading UTF-8 BOM (\xEF\xBB\xBF) automatically.
//   - Skips blank and comment-only segments.
//   - Enforces opts.MaxStmtBytes (default 64 MiB -> *dto.AppError with ErrStatementTooLarge).
//   - Supports Oracle PL/SQL blocks (anonymous BEGIN/DECLARE/<<label>>, CREATE [OR REPLACE]
//     TRIGGER/PROCEDURE/FUNCTION/PACKAGE/TYPE/LIBRARY) terminated by a standalone '/' line while
//     preserving internal/trailing ';' and rejecting stray '/', SQL*Plus directives, and unquoted
//     &var/&&var substitution variables.
//   - Rejects PostgreSQL COPY ... FROM stdin, psql metacommands (\connect, \c, \set, \., \i, ...),
//     and MySQL non-DELIMITER client metacommands (SOURCE, \., \u, ...) with ErrUnsupported + line.
//   - Propagates any non-nil error returned by onStmt or r immediately.
func Scan(r io.Reader, dialect Dialect, opts ScanOptions, onStmt func(Statement) error) error {
	if r == nil {
		return dto.NewAppError(dto.ErrInvalidArgument, "SQL 输入流不能为空", "")
	}
	maxStmtBytes := opts.MaxStmtBytes
	if maxStmtBytes <= 0 {
		maxStmtBytes = DefaultMaxStmtBytes
	}
	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultScanChunk
	}

	s := &streamScanner{
		r:            r,
		dialect:      dialect,
		maxStmtBytes: maxStmtBytes,
		chunkSize:    chunkSize,
		delimiter:    ";",
		line:         1,
		atLineStart:  true,
		stmtStart:    -1,
		tracker:      newCompoundTracker(dialect),
		onStmt:       onStmt,
		tmpRead:      make([]byte, chunkSize),
	}
	return s.run()
}

type streamScanner struct {
	r            io.Reader
	dialect      Dialect
	maxStmtBytes int
	chunkSize    int
	onStmt       func(Statement) error

	buf        []byte
	tmpRead    []byte
	pos        int
	baseOffset int
	eof        bool
	readErr    error
	emptyReads int

	delimiter     string
	line          int
	atLineStart   bool
	inExecComment bool
	tracker       compoundTracker

	stmtStart        int // index in buf, or -1 outside a statement
	stmtStartLine    int
	lastNonSpaceEnd  int // index in buf after last non-whitespace byte of active statement
	lastNonSpaceLine int

	// Active lexical mode across chunk refills
	mode              scanLexMode
	blockDepth        int
	sqAllowBackslash  bool
	pgSQResumePos     int
	pgSQResumeLine    int
	pgSQSawNewline    bool
	pgSQInLineComment bool
	dollarTag         string
	oracleQCloseDelim rune
	inWord            bool
	wordBuf           strings.Builder
}

func (s *streamScanner) compactIfIdle() {
	if s.stmtStart >= 0 || s.pos == 0 {
		return
	}
	rem := len(s.buf) - s.pos
	if rem > 0 {
		copy(s.buf, s.buf[s.pos:])
		s.buf = s.buf[:rem]
	} else {
		s.buf = s.buf[:0]
	}
	s.baseOffset += s.pos
	s.pos = 0
}

func (s *streamScanner) fillOnce() error {
	if s.eof {
		return nil
	}
	if s.readErr != nil {
		err := s.readErr
		s.readErr = nil
		return err
	}
	if s.stmtStart >= 0 {
		if err := s.checkStmtLimit(); err != nil {
			return err
		}
	}
	s.compactIfIdle()
	n, err := s.r.Read(s.tmpRead)
	if n > 0 {
		s.emptyReads = 0
		s.buf = append(s.buf, s.tmpRead[:n]...)
		if s.stmtStart >= 0 && len(s.buf)-s.stmtStart > s.maxStmtBytes+s.chunkSize*2 {
			return &dto.AppError{
				Code:    dto.ErrStatementTooLarge,
				Line:    s.stmtStartLine,
				Message: fmt.Sprintf("第 %d 行起始的 SQL 语句超过单句字节上限 (%d 字节)", s.stmtStartLine, s.maxStmtBytes),
				Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
			}
		}
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			s.eof = true
			return nil
		}
		if n > 0 {
			// Retain non-EOF error until buffered bytes (and any complete statements within them)
			// have been processed.
			s.readErr = err
			return nil
		}
		s.readErr = err
		return err
	}
	if n == 0 {
		s.emptyReads++
		if s.emptyReads >= 100 {
			return io.ErrNoProgress
		}
	}
	return nil
}

// ensure ensures at least want bytes are available at s.buf[s.pos:] unless EOF is reached.
func (s *streamScanner) ensure(want int) error {
	for len(s.buf)-s.pos < want && !s.eof {
		if err := s.fillOnce(); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) checkStmtLimit() error {
	if s.stmtStart < 0 {
		return nil
	}
	curSize := s.lastNonSpaceEnd - s.stmtStart
	if curSize <= 0 {
		curSize = s.pos - s.stmtStart
	}
	rawSpan := s.pos - s.stmtStart
	if curSize > s.maxStmtBytes || rawSpan > s.maxStmtBytes+s.chunkSize {
		return &dto.AppError{
			Code:    dto.ErrStatementTooLarge,
			Line:    s.stmtStartLine,
			Message: fmt.Sprintf("第 %d 行起始的 SQL 语句超过单句字节上限 (%d 字节)", s.stmtStartLine, s.maxStmtBytes),
			Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
		}
	}
	return nil
}

func (s *streamScanner) beginStmtAt(idx int) {
	if s.stmtStart < 0 {
		s.stmtStart = idx
		s.stmtStartLine = s.line
		s.lastNonSpaceEnd = idx
		s.lastNonSpaceLine = s.line
	}
}

func (s *streamScanner) markNonSpace(endIdx int, endLine int) error {
	if s.stmtStart >= 0 && endIdx > s.lastNonSpaceEnd {
		s.lastNonSpaceEnd = endIdx
		s.lastNonSpaceLine = endLine
		return s.checkStmtLimit()
	}
	return nil
}

func (s *streamScanner) flush(end int, atEOF bool, oraclePLSQLSlash bool) error {
	wasOraclePLSQL := s.dialect == DialectOracle && s.tracker.mode == modeOracleUnsupportedPLSQL
	var splitErr string
	if s.delimiter == ";" {
		splitErr = s.tracker.finalizeError(atEOF)
	}
	if wasOraclePLSQL && oraclePLSQLSlash {
		splitErr = ""
	}
	s.tracker.reset()
	s.inExecComment = false

	if s.stmtStart < 0 || end <= s.stmtStart {
		s.stmtStart = -1
		return nil
	}

	raw := string(s.buf[s.stmtStart:end])
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		s.stmtStart = -1
		return nil
	}
	if len(trimmed) > s.maxStmtBytes {
		line := s.stmtStartLine
		s.stmtStart = -1
		return &dto.AppError{
			Code:    dto.ErrStatementTooLarge,
			Line:    line,
			Message: fmt.Sprintf("第 %d 行起始的 SQL 语句超过单句字节上限 (%d 字节)", line, s.maxStmtBytes),
			Detail:  fmt.Sprintf("size=%d limit=%d", len(trimmed), s.maxStmtBytes),
		}
	}

	tokens := tokenizeSQL(trimmed, s.dialect)
	if len(tokens) == 0 {
		s.stmtStart = -1
		return nil
	}

	leadTrim := strings.Index(raw, trimmed)
	realStart := s.baseOffset + s.stmtStart + leadTrim
	realEnd := realStart + len(trimmed)
	realStartLine := s.stmtStartLine + strings.Count(raw[:leadTrim], "\n")
	realEndLine := realStartLine + strings.Count(trimmed, "\n")

	// Reject unterminated Oracle PL/SQL blocks at EOF (missing standalone '/' terminator line).
	if wasOraclePLSQL && !oraclePLSQLSlash && atEOF {
		s.stmtStart = -1
		return &dto.AppError{
			Code:    dto.ErrUnsupported,
			Line:    realStartLine,
			Message: fmt.Sprintf("第 %d 行起始的 Oracle PL/SQL 块缺少独立的 '/' 结束行", realStartLine),
			Detail:  "PL/SQL missing /",
		}
	}

	// Reject PostgreSQL COPY ... FROM stdin data blocks before dispatching.
	if s.dialect == DialectPostgres && isPGCopyFromStdin(tokens) {
		s.stmtStart = -1
		return &dto.AppError{
			Code:    dto.ErrUnsupported,
			Line:    realStartLine,
			Message: fmt.Sprintf("第 %d 行包含不支持的 PostgreSQL COPY ... FROM stdin 数据段，请改用 INSERT 语句脚本", realStartLine),
			Detail:  "COPY FROM stdin",
		}
	}

	kind, firstWord, mutates, returnsRows, startsNextTx := classifyTokensDetail(tokens, 0, trimmed, s.dialect)
	if s.dialect == DialectMySQL && splitErr == "" && isMySQLUnsupportedAnonBlockRaw(trimmed) {
		splitErr = errMariaDBAnonBlockUnsupported
	}
	if splitErr == errMariaDBAnonBlockUnsupported || splitErr == errOracleUnsupportedPLSQL {
		kind = KindOther
		mutates = true
		returnsRows = false
		startsNextTx = false
	}
	if wasOraclePLSQL && oraclePLSQLSlash && kind == KindOther {
		mutates = true
		returnsRows = false
		startsNextTx = false
	}

	stmt := Statement{
		Text:         trimmed,
		StartOffset:  realStart,
		EndOffset:    realEnd,
		StartLine:    realStartLine,
		EndLine:      realEndLine,
		Kind:         kind,
		FirstWord:    firstWord,
		MutatesData:  mutates,
		ReturnsRows:  returnsRows,
		StartsNextTx: startsNextTx,
		SplitError:   splitErr,
		tokens:       tokens,
	}
	s.stmtStart = -1

	if s.onStmt != nil {
		return s.onStmt(stmt)
	}
	return nil
}

func isPGCopyFromStdin(tokens []sqlToken) bool {
	if len(tokens) < 3 || tokens[0].kind != tokWord || tokens[0].depth != 0 || tokens[0].upper != "COPY" {
		return false
	}
	for i := 1; i+1 < len(tokens); i++ {
		if tokens[i].depth == 0 && tokens[i].kind == tokWord && tokens[i].upper == "FROM" &&
			tokens[i+1].depth == 0 && tokens[i+1].kind == tokWord && tokens[i+1].upper == "STDIN" {
			return true
		}
	}
	return false
}

func (s *streamScanner) run() error {
	// Strip optional leading UTF-8 BOM (\xEF\xBB\xBF).
	if err := s.ensure(3); err != nil {
		return err
	}
	if len(s.buf) >= 3 && s.buf[0] == 0xEF && s.buf[1] == 0xBB && s.buf[2] == 0xBF {
		s.buf = s.buf[3:]
		s.baseOffset += 3
	}

	for {
		for s.pos >= len(s.buf) && !s.eof {
			if err := s.fillOnce(); err != nil {
				return err
			}
		}
		if s.pos >= len(s.buf) {
			break
		}

		var err error
		switch s.mode {
		case lexNormal:
			err = s.stepNormal()
		case lexLineComment:
			err = s.stepLineComment()
		case lexBlockComment:
			err = s.stepBlockComment()
		case lexSingleQuote:
			err = s.stepSingleQuote()
		case lexPGSQAfterClose:
			err = s.stepPGSQAfterClose()
		case lexDoubleQuote:
			err = s.stepDoubleQuote()
		case lexBacktick:
			err = s.stepBacktick()
		case lexBracket:
			err = s.stepBracket()
		case lexDollarQuote:
			err = s.stepDollarQuote()
		case lexOracleQQuote:
			err = s.stepOracleQQuote()
		}
		if err != nil {
			return err
		}
	}

	// If stream ended mid-PostgreSQL continuation lookahead, restore to closing quote position.
	if s.mode == lexPGSQAfterClose {
		s.pos = s.pgSQResumePos
		s.line = s.pgSQResumeLine
		s.mode = lexNormal
	}
	// If stream ended inside an identifier word, feed it to compound tracker before final flush.
	if s.inWord {
		if s.delimiter == ";" {
			s.tracker.onWord(strings.ToUpper(s.wordBuf.String()))
		}
		s.inWord = false
		s.wordBuf.Reset()
	}

	return s.flush(len(s.buf), true, false)
}

func (s *streamScanner) consumeLineForDirective() (lineText string, err error) {
	var lineBuf strings.Builder
	for {
		for i := s.pos; i < len(s.buf); i++ {
			if s.buf[i] == '\n' {
				lineBuf.Write(s.buf[s.pos:i])
				s.pos = i + 1
				s.line++
				return lineBuf.String(), nil
			}
			if lineBuf.Len()+(i-s.pos) > s.maxStmtBytes {
				return "", &dto.AppError{
					Code:    dto.ErrStatementTooLarge,
					Line:    s.line,
					Message: fmt.Sprintf("第 %d 行指令超过单句字节上限 (%d 字节)", s.line, s.maxStmtBytes),
					Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
				}
			}
		}
		lineBuf.Write(s.buf[s.pos:])
		s.pos = len(s.buf)
		if s.eof {
			return lineBuf.String(), nil
		}
		if err := s.fillOnce(); err != nil {
			return "", err
		}
	}
}

func extractFirstToken(s string) string {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n' {
			return s[:i]
		}
	}
	return s
}

func (s *streamScanner) stepNormal() error {
	// If we are mid-word across a chunk boundary, continue accumulating identifier runes.
	if s.inWord {
		if err := s.ensure(utf8.UTFMax); err != nil {
			return err
		}
		for s.pos < len(s.buf) {
			if len(s.buf)-s.pos < utf8.UTFMax && !s.eof {
				if err := s.ensure(utf8.UTFMax); err != nil {
					return err
				}
			}
			r, size := utf8.DecodeRune(s.buf[s.pos:])
			if isDialectIdentPart(s.dialect, r, size) || r == '$' {
				s.wordBuf.Write(s.buf[s.pos : s.pos+size])
				s.pos += size
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
			break
		}
		if s.pos < len(s.buf) || s.eof {
			if s.delimiter == ";" {
				s.tracker.onWord(strings.ToUpper(s.wordBuf.String()))
			}
			s.inWord = false
			s.wordBuf.Reset()
		}
		return nil
	}

	// Closing delimiter of an active MySQL/MariaDB executable comment (/*! ... */ / /*M! ... */).
	if s.inExecComment && s.buf[s.pos] == '*' {
		if err := s.ensure(2); err != nil {
			return err
		}
		if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '/' {
			s.inExecComment = false
			s.pos += 2
			s.atLineStart = false
			return s.markNonSpace(s.pos, s.line)
		}
	}

	// Oracle standalone '/' line inside an active statement: terminates PL/SQL blocks only;
	// rejected as unsupported outside PL/SQL blocks.
	if s.dialect == DialectOracle && !s.inExecComment && s.atLineStart && s.stmtStart >= 0 {
		matched, consumeLen, sawNewline, err := s.matchOracleStandaloneSlash()
		if err != nil {
			return err
		}
		if matched {
			if s.tracker.mode == modeOracleUnsupportedPLSQL {
				if err := s.flush(s.pos, false, true); err != nil {
					return err
				}
				s.pos += consumeLen
				if sawNewline {
					s.line++
				}
				s.atLineStart = true
				return nil
			}
			return &dto.AppError{
				Code:    dto.ErrUnsupported,
				Line:    s.line,
				Message: fmt.Sprintf("第 %d 行包含非 PL/SQL 语境下的独立 '/' 终止符，标准 Oracle SQL 语句请使用 ';' 结束", s.line),
				Detail:  "/",
			}
		}
		s.atLineStart = false
	}

	// Line-start directives and unsupported client metacommands (strictly outside open statement/comment).
	if !s.inExecComment && s.atLineStart && s.stmtStart < 0 {
		// Advance past leading spaces/tabs only while inspecting directives.
		scanIdx := s.pos
		for {
			for scanIdx < len(s.buf) && (s.buf[scanIdx] == ' ' || s.buf[scanIdx] == '\t') {
				scanIdx++
			}
			if scanIdx < len(s.buf) || s.eof {
				break
			}
			// Compact spaces so huge indented whitespace doesn't bloat buf.
			s.pos = scanIdx
			if err := s.fillOnce(); err != nil {
				return err
			}
			scanIdx = s.pos
		}
		if scanIdx < len(s.buf) {
			// Ensure enough bytes from scanIdx to inspect "DELIMITER " (10 bytes) or "SOURCE " (7 bytes).
			// Recompute scanIdx after ensure because compactIfIdle may shift s.buf when stmtStart < 0.
			leadSpaces := scanIdx - s.pos
			if err := s.ensure(leadSpaces + 10); err != nil {
				return err
			}
			scanIdx = s.pos + leadSpaces
			rem := string(s.buf[scanIdx:])

			// 1. MySQL DELIMITER directive
			if s.dialect == DialectMySQL && hasPrefixFold(rem, "DELIMITER") && len(rem) > 9 && (rem[9] == ' ' || rem[9] == '\t') {
				s.pos = scanIdx + 9
				rest, err := s.consumeLineForDirective()
				if err != nil {
					return err
				}
				if newDelim := strings.TrimSpace(rest); newDelim != "" {
					s.delimiter = newDelim
				}
				s.tracker.reset()
				s.atLineStart = true
				return nil
			}

			// 2. Unsupported psql metacommands (\connect, \c, \set, \., \i, \copy, ...)
			if s.dialect == DialectPostgres && rem[0] == '\\' {
				lineNum := s.line
				s.pos = scanIdx
				lineRest, err := s.consumeLineForDirective()
				if err != nil {
					return err
				}
				cmd := extractFirstToken(lineRest)
				return &dto.AppError{
					Code:    dto.ErrUnsupported,
					Line:    lineNum,
					Message: fmt.Sprintf("第 %d 行包含不支持的 psql 元命令 (%s)，请改用标准 SQL 脚本", lineNum, cmd),
					Detail:  cmd,
				}
			}

			// 3. Unsupported MySQL client metacommands (\., \u, \r, ..., SOURCE <file>)
			if s.dialect == DialectMySQL {
				if rem[0] == '\\' {
					lineNum := s.line
					s.pos = scanIdx
					lineRest, err := s.consumeLineForDirective()
					if err != nil {
						return err
					}
					cmd := extractFirstToken(lineRest)
					return &dto.AppError{
						Code:    dto.ErrUnsupported,
						Line:    lineNum,
						Message: fmt.Sprintf("第 %d 行包含不支持的 MySQL 客户端元命令 (%s)，请改用标准 SQL 脚本", lineNum, cmd),
						Detail:  cmd,
					}
				}
				if hasPrefixFold(rem, "SOURCE") && len(rem) > 6 && (rem[6] == ' ' || rem[6] == '\t') {
					lineNum := s.line
					return &dto.AppError{
						Code:    dto.ErrUnsupported,
						Line:    lineNum,
						Message: fmt.Sprintf("第 %d 行包含不支持的 MySQL 客户端命令 SOURCE，请改用标准 SQL 脚本", lineNum),
						Detail:  "SOURCE",
					}
				}
			}

			// 4. Unsupported Oracle SQL*Plus directives and stray standalone '/'
			if s.dialect == DialectOracle {
				s.pos = scanIdx
				if err := s.checkOracleLineStartDirective(); err != nil {
					return err
				}
			}
		} else {
			// Only trailing spaces/tabs remained up to EOF.
			s.pos = scanIdx
			return nil
		}
	}

	if s.pos >= len(s.buf) {
		return nil
	}

	// Match current delimiter (ensure enough lookahead for multi-byte delimiter such as "//").
	if s.delimiter != "" {
		if err := s.ensure(len(s.delimiter)); err != nil {
			return err
		}
		if len(s.buf)-s.pos >= len(s.delimiter) && string(s.buf[s.pos:s.pos+len(s.delimiter)]) == s.delimiter {
			if s.inExecComment {
				if s.delimiter == ";" && s.stmtStart >= 0 && s.tracker.shouldSplitOnSemicolon() {
					s.tracker.execCommentSawTrailingSemi = true
				}
				for k := 0; k < len(s.delimiter); k++ {
					if s.delimiter[k] == '\n' {
						s.line++
					}
				}
				s.pos += len(s.delimiter)
				s.atLineStart = false
				return s.markNonSpace(s.pos, s.line)
			}
			if s.delimiter == ";" && s.stmtStart >= 0 && !s.tracker.shouldSplitOnSemicolon() {
				s.pos++
				s.atLineStart = false
				return s.markNonSpace(s.pos, s.line)
			}
			if err := s.flush(s.pos, false, false); err != nil {
				return err
			}
			for k := 0; k < len(s.delimiter); k++ {
				if s.delimiter[k] == '\n' {
					s.line++
				}
			}
			s.pos += len(s.delimiter)
			s.atLineStart = false
			return nil
		}
	}

	if s.pos >= len(s.buf) {
		return nil
	}
	ch := s.buf[s.pos]

	// Whitespace & newlines
	if ch == '\n' {
		s.line++
		s.pos++
		s.atLineStart = true
		return s.checkStmtLimit()
	}
	if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\f' || ch == '\v' {
		s.pos++
		return s.checkStmtLimit()
	}

	// Single-line comment: -- ...
	if ch == '-' {
		if err := s.ensure(3); err != nil {
			return err
		}
		if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '-' &&
			(s.pos+2 == len(s.buf) || s.buf[s.pos+2] == ' ' || s.buf[s.pos+2] == '\t' ||
				s.buf[s.pos+2] == '\r' || s.buf[s.pos+2] == '\n' || s.buf[s.pos+2] == '\f' ||
				s.buf[s.pos+2] == '\v' || s.dialect != DialectMySQL) {
			s.pos += 2
			s.mode = lexLineComment
			return s.markNonSpace(s.pos, s.line)
		}
	}

	// MySQL # single-line comment
	if s.dialect == DialectMySQL && ch == '#' {
		s.pos++
		s.mode = lexLineComment
		return s.markNonSpace(s.pos, s.line)
	}

	// Block comment /* ... */ or MySQL executable comment /*! ... */ / /*M! ... */
	if ch == '/' {
		if err := s.ensure(2); err != nil {
			return err
		}
		if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '*' {
			if !s.inExecComment && s.dialect == DialectMySQL {
				// Ensure enough bytes for /*M!999999 (up to 16 bytes covers any MySQL/MariaDB version digits).
				if err := s.ensure(16); err != nil {
					return err
				}
				if prefixLen := mysqlExecCommentPrefixLen(string(s.buf[s.pos:]), 0, s.dialect); prefixLen > 0 {
					s.beginStmtAt(s.pos)
					s.inExecComment = true
					s.atLineStart = false
					s.pos += prefixLen
					return s.markNonSpace(s.pos, s.line)
				}
			}
			s.pos += 2
			s.blockDepth = 1
			s.mode = lexBlockComment
			return s.markNonSpace(s.pos, s.line)
		}
	}

	// Real statement content begins here!
	s.beginStmtAt(s.pos)
	if s.delimiter == ";" {
		s.tracker.noteStmtToken()
	}
	s.atLineStart = false

	// Oracle q'...' / Q'...' / nq'...' / NQ'...' quoting (full UTF-8 rune delimiters)
	if s.dialect == DialectOracle && (ch == 'q' || ch == 'Q' || ch == 'n' || ch == 'N') {
		if err := s.ensure(3 + utf8.UTFMax); err != nil {
			return err
		}
		qIdx := s.pos
		if (ch == 'n' || ch == 'N') && qIdx+1 < len(s.buf) && (s.buf[qIdx+1] == 'q' || s.buf[qIdx+1] == 'Q') {
			qIdx++
		}
		if (s.buf[qIdx] == 'q' || s.buf[qIdx] == 'Q') && qIdx+2 < len(s.buf) && s.buf[qIdx+1] == '\'' {
			openDelim, delimSize := utf8.DecodeRune(s.buf[qIdx+2:])
			if !(openDelim == utf8.RuneError && delimSize == 1) &&
				openDelim != ' ' && openDelim != '\t' && openDelim != '\r' && openDelim != '\n' {
				if s.delimiter == ";" {
					s.tracker.onLiteralOrQuotedIdent()
				}
				s.oracleQCloseDelim = oracleAltQuoteClose(openDelim)
				s.pos = qIdx + 2 + delimSize
				s.mode = lexOracleQQuote
				return s.markNonSpace(s.pos, s.line)
			}
		}
	}

	// Single-quoted string (including PostgreSQL E'...' / e'...' and Oracle n'...' / N'...')
	if ch == '\'' {
		if s.delimiter == ";" {
			s.tracker.onLiteralOrQuotedIdent()
		}
		s.sqAllowBackslash = s.dialect == DialectMySQL
		s.pos++
		s.mode = lexSingleQuote
		return s.markNonSpace(s.pos, s.line)
	}
	if s.dialect == DialectPostgres && (ch == 'E' || ch == 'e') {
		if err := s.ensure(2); err != nil {
			return err
		}
		if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '\'' {
			if s.delimiter == ";" {
				s.tracker.onLiteralOrQuotedIdent()
			}
			s.sqAllowBackslash = true
			s.pos += 2
			s.mode = lexSingleQuote
			return s.markNonSpace(s.pos, s.line)
		}
	}
	if s.dialect == DialectOracle && (ch == 'n' || ch == 'N') {
		if err := s.ensure(2); err != nil {
			return err
		}
		if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '\'' {
			if s.delimiter == ";" {
				s.tracker.onLiteralOrQuotedIdent()
			}
			s.sqAllowBackslash = false
			s.pos += 2
			s.mode = lexSingleQuote
			return s.markNonSpace(s.pos, s.line)
		}
	}

	// Double-quoted identifier or string
	if ch == '"' {
		if s.delimiter == ";" {
			s.tracker.onLiteralOrQuotedIdent()
		}
		s.pos++
		s.mode = lexDoubleQuote
		return s.markNonSpace(s.pos, s.line)
	}

	// Backtick identifier (MySQL / SQLite)
	if ch == '`' && s.dialect != DialectPostgres && s.dialect != DialectOracle {
		if s.delimiter == ";" {
			s.tracker.onLiteralOrQuotedIdent()
		}
		s.pos++
		s.mode = lexBacktick
		return s.markNonSpace(s.pos, s.line)
	}

	// SQLite bracket-quoted identifier [...]
	if s.dialect == DialectSQLite && ch == '[' {
		if s.delimiter == ";" {
			s.tracker.onLiteralOrQuotedIdent()
		}
		s.pos++
		s.mode = lexBracket
		return s.markNonSpace(s.pos, s.line)
	}

	// PostgreSQL dollar-quoting: $$...$$ or $tag$...$tag$
	if s.dialect == DialectPostgres && ch == '$' {
		// Ensure enough bytes to scan a complete $tag$ (read ahead while still valid tag bytes).
		if tag, ok, err := s.tryParseDollarTag(); err != nil {
			return err
		} else if ok {
			if s.delimiter == ";" {
				s.tracker.onLiteralOrQuotedIdent()
			}
			s.dollarTag = tag
			s.pos += len(tag)
			s.mode = lexDollarQuote
			return s.markNonSpace(s.pos, s.line)
		}
	}

	// Oracle unquoted SQL*Plus substitution variables (&var / &&var / &1) outside quotes/comments.
	if s.dialect == DialectOracle && ch == '&' {
		if err := s.ensure(2 + utf8.UTFMax); err != nil {
			return err
		}
		j := s.pos + 1
		if j < len(s.buf) && s.buf[j] == '&' {
			j++
		}
		if j < len(s.buf) {
			r, size := utf8.DecodeRune(s.buf[j:])
			if isDialectIdentStart(s.dialect, r, size) || (r >= '0' && r <= '9') {
				return &dto.AppError{
					Code:    dto.ErrUnsupported,
					Line:    s.line,
					Message: fmt.Sprintf("第 %d 行包含不支持的 SQL*Plus 替换变量 (&/&&)，请替换为字面量值后再导入", s.line),
					Detail:  string(s.buf[s.pos : j+size]),
				}
			}
		}
	}

	if s.delimiter == ";" {
		switch ch {
		case '(':
			s.tracker.onLParen()
			s.pos++
			return s.markNonSpace(s.pos, s.line)
		case ')':
			s.tracker.onRParen()
			s.pos++
			return s.markNonSpace(s.pos, s.line)
		case ':':
			s.tracker.onColon()
			s.pos++
			return s.markNonSpace(s.pos, s.line)
		}
		if s.dialect == DialectMySQL && ch == '@' {
			if next, isSysVar, ok, err := s.tryScanMySQLAtVar(); err != nil {
				return err
			} else if ok {
				s.tracker.onMySQLAtVar(isSysVar)
				s.pos = next
				return s.markNonSpace(s.pos, s.line)
			}
		}
		if err := s.ensure(utf8.UTFMax); err != nil {
			return err
		}
		r, size := utf8.DecodeRune(s.buf[s.pos:])
		if isDialectIdentStart(s.dialect, r, size) || (r >= '0' && r <= '9') {
			s.wordBuf.Reset()
			s.wordBuf.Write(s.buf[s.pos : s.pos+size])
			s.pos += size
			s.inWord = true
			return s.markNonSpace(s.pos, s.line)
		}
		s.tracker.onSymbol(ch)
		s.pos += size
		return s.markNonSpace(s.pos, s.line)
	}

	s.pos++
	return s.markNonSpace(s.pos, s.line)
}

func (s *streamScanner) matchOracleStandaloneSlash() (matched bool, consumeLen int, sawNewline bool, err error) {
	off := 0
	for {
		if err := s.ensure(off + 1); err != nil {
			return false, 0, false, err
		}
		if s.pos+off >= len(s.buf) {
			return false, 0, false, nil
		}
		ch := s.buf[s.pos+off]
		if ch == ' ' || ch == '\t' {
			off++
			if s.stmtStart >= 0 && (s.pos+off)-s.stmtStart > s.maxStmtBytes+s.chunkSize {
				return false, 0, false, &dto.AppError{
					Code:    dto.ErrStatementTooLarge,
					Line:    s.stmtStartLine,
					Message: fmt.Sprintf("第 %d 行起始的 SQL 语句超过单句字节上限 (%d 字节)", s.stmtStartLine, s.maxStmtBytes),
					Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
				}
			}
			continue
		}
		break
	}
	if s.buf[s.pos+off] != '/' {
		return false, 0, false, nil
	}
	off++
	if err := s.ensure(off + 1); err != nil {
		return false, 0, false, err
	}
	if s.pos+off < len(s.buf) && s.buf[s.pos+off] == '*' {
		return false, 0, false, nil
	}
	for {
		if err := s.ensure(off + 1); err != nil {
			return false, 0, false, err
		}
		if s.pos+off >= len(s.buf) {
			return true, off, false, nil
		}
		ch := s.buf[s.pos+off]
		if ch == ' ' || ch == '\t' {
			off++
			if off > s.maxStmtBytes {
				return false, 0, false, &dto.AppError{
					Code:    dto.ErrStatementTooLarge,
					Line:    s.line,
					Message: fmt.Sprintf("第 %d 行指令超过单句字节上限 (%d 字节)", s.line, s.maxStmtBytes),
					Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
				}
			}
			continue
		}
		if ch == '\r' {
			off++
			if err := s.ensure(off + 1); err != nil {
				return false, 0, false, err
			}
			if s.pos+off < len(s.buf) && s.buf[s.pos+off] == '\n' {
				return true, off + 1, true, nil
			}
			if s.pos+off >= len(s.buf) {
				return true, off, false, nil
			}
			return false, 0, false, nil
		}
		if ch == '\n' {
			return true, off + 1, true, nil
		}
		return false, 0, false, nil
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIWordByte(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func isOracleDirectiveBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == ';'
}

func (s *streamScanner) checkOracleLineStartDirective() error {
	if s.pos >= len(s.buf) {
		return nil
	}
	first := s.buf[s.pos]
	// 1. SQL*Plus @script / @@script includes
	if first == '@' {
		lineNum := s.line
		lineRest, err := s.consumeLineForDirective()
		if err != nil {
			return err
		}
		cmd := extractFirstToken(lineRest)
		return &dto.AppError{
			Code:    dto.ErrUnsupported,
			Line:    lineNum,
			Message: fmt.Sprintf("第 %d 行包含不支持的 SQL*Plus 脚本引用命令 (%s)，请改用标准 SQL 脚本", lineNum, cmd),
			Detail:  cmd,
		}
	}
	// 2. Stray standalone '/' outside PL/SQL blocks (do not match '/*' block comments)
	if first == '/' {
		matched, _, _, err := s.matchOracleStandaloneSlash()
		if err != nil {
			return err
		}
		if matched {
			return &dto.AppError{
				Code:    dto.ErrUnsupported,
				Line:    s.line,
				Message: fmt.Sprintf("第 %d 行包含不支持的独立 SQL*Plus '/' 命令，'/' 仅允许作为 PL/SQL 块的结束符", s.line),
				Detail:  "/",
			}
		}
		return nil
	}
	if !isASCIIAlpha(first) {
		return nil
	}
	// 3. Peek first ASCII word without mutating s.pos
	const maxDirectiveWord = 48
	w1End := 0
	for w1End < maxDirectiveWord {
		if err := s.ensure(w1End + 1); err != nil {
			return err
		}
		if s.pos+w1End >= len(s.buf) || !isASCIIWordByte(s.buf[s.pos+w1End]) {
			break
		}
		w1End++
	}
	if w1End == 0 || w1End >= maxDirectiveWord {
		return nil
	}
	if err := s.ensure(w1End + 1); err != nil {
		return err
	}
	if s.pos+w1End < len(s.buf) && !isOracleDirectiveBoundary(s.buf[s.pos+w1End]) {
		return nil
	}
	w1 := strings.ToUpper(string(s.buf[s.pos : s.pos+w1End]))

	if w1 == "SET" {
		// Allow standard Oracle SQL: SET TRANSACTION / SET CONSTRAINT[S] / SET ROLE (and multiline SET\n...).
		// Reject same-line SQL*Plus SET directives (SET DEFINE, SET SERVEROUTPUT, SET FEEDBACK, ...).
		off := w1End
		sawSpace := false
		for {
			if err := s.ensure(off + 1); err != nil {
				return err
			}
			if s.pos+off >= len(s.buf) {
				return nil
			}
			b := s.buf[s.pos+off]
			if b == ' ' || b == '\t' {
				sawSpace = true
				off++
				if off > 4096 {
					return nil
				}
				continue
			}
			break
		}
		if !sawSpace || s.pos+off >= len(s.buf) || !isASCIIAlpha(s.buf[s.pos+off]) {
			return nil
		}
		w2Start := off
		for off-w2Start < maxDirectiveWord {
			if err := s.ensure(off + 1); err != nil {
				return err
			}
			if s.pos+off >= len(s.buf) || !isASCIIWordByte(s.buf[s.pos+off]) {
				break
			}
			off++
		}
		w2 := strings.ToUpper(string(s.buf[s.pos+w2Start : s.pos+off]))
		switch w2 {
		case "TRANSACTION", "CONSTRAINT", "CONSTRAINTS", "ROLE":
			return nil
		}
		return &dto.AppError{
			Code:    dto.ErrUnsupported,
			Line:    s.line,
			Message: fmt.Sprintf("第 %d 行包含不支持的 SQL*Plus 命令 (SET %s)，请改用标准 Oracle SQL", s.line, w2),
			Detail:  "SET " + w2,
		}
	}

	if isOracleSQLPlusCommand(w1) {
		return &dto.AppError{
			Code:    dto.ErrUnsupported,
			Line:    s.line,
			Message: fmt.Sprintf("第 %d 行包含不支持的 SQL*Plus 命令 (%s)，请改用标准 Oracle SQL 或 PL/SQL", s.line, w1),
			Detail:  w1,
		}
	}
	return nil
}

func isOracleSQLPlusCommand(upper string) bool {
	switch upper {
	case "SPOOL", "SPO",
		"PROMPT", "PRO",
		"WHENEVER",
		"DEFINE", "DEF",
		"UNDEFINE", "UNDEF",
		"ACCEPT", "ACC",
		"CONNECT", "CONN",
		"DISCONNECT", "DISC",
		"HOST",
		"EXIT", "QUIT",
		"START", "STA",
		"SHOW", "SHO",
		"DESCRIBE", "DESC",
		"REMARK", "REM",
		"VARIABLE", "VAR",
		"EXECUTE", "EXEC",
		"PRINT",
		"COLUMN", "COL",
		"TTITLE", "BTITLE",
		"CLEAR",
		"PAUSE",
		"TIMING", "TIMI",
		"SHUTDOWN", "STARTUP", "RECOVER",
		"PASSWORD", "ARCHIVE", "BREAK", "COMPUTE", "COPY",
		"EDIT", "GET", "HELP", "INPUT", "LIST",
		"REPFOOTER", "REPHEADER", "RUN", "SAVE", "STORE", "XQUERY":
		return true
	default:
		return false
	}
}

func (s *streamScanner) tryParseDollarTag() (string, bool, error) {
	if err := s.ensure(2); err != nil {
		return "", false, err
	}
	if s.pos+1 >= len(s.buf) || s.buf[s.pos] != '$' {
		return "", false, nil
	}
	if s.buf[s.pos+1] == '$' {
		return "$$", true, nil
	}
	if err := s.ensure(1 + utf8.UTFMax); err != nil {
		return "", false, err
	}
	r, size := utf8.DecodeRune(s.buf[s.pos+1:])
	if !isPGDollarTagStart(r, size) {
		return "", false, nil
	}
	offset := 1 + size
	for {
		if err := s.ensure(offset + utf8.UTFMax); err != nil {
			return "", false, err
		}
		if s.pos+offset >= len(s.buf) {
			return "", false, nil
		}
		if s.buf[s.pos+offset] == '$' {
			return string(s.buf[s.pos : s.pos+offset+1]), true, nil
		}
		nr, nsize := utf8.DecodeRune(s.buf[s.pos+offset:])
		if !isPGDollarTagPart(nr, nsize) {
			return "", false, nil
		}
		offset += nsize
		if offset > s.maxStmtBytes {
			return "", false, &dto.AppError{
				Code:    dto.ErrStatementTooLarge,
				Line:    s.stmtStartLine,
				Message: fmt.Sprintf("第 %d 行起始的 SQL 语句超过单句字节上限 (%d 字节)", s.stmtStartLine, s.maxStmtBytes),
				Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
			}
		}
	}
}

func (s *streamScanner) tryScanMySQLAtVar() (int, bool, bool, error) {
	if err := s.ensure(2 + utf8.UTFMax); err != nil {
		return s.pos, false, false, err
	}
	j := s.pos + 1
	isSysVar := false
	if j < len(s.buf) && s.buf[j] == '@' {
		isSysVar = true
		j++
	}
	if j >= len(s.buf) {
		return s.pos, false, false, nil
	}
	r, size := utf8.DecodeRune(s.buf[j:])
	if !(isIdentStart(r) || (r >= '0' && r <= '9') || r == '$' || r == '.') {
		return s.pos, false, false, nil
	}
	j += size
	for {
		if len(s.buf)-j < utf8.UTFMax && !s.eof {
			if err := s.fillOnce(); err != nil {
				return s.pos, false, false, err
			}
		}
		if j >= len(s.buf) {
			break
		}
		nr, nsize := utf8.DecodeRune(s.buf[j:])
		if isIdentPart(nr) || nr == '$' || nr == '.' {
			j += nsize
			if s.stmtStart >= 0 && j-s.stmtStart > s.maxStmtBytes {
				return s.pos, false, false, &dto.AppError{
					Code:    dto.ErrStatementTooLarge,
					Line:    s.stmtStartLine,
					Message: fmt.Sprintf("第 %d 行起始的 SQL 语句超过单句字节上限 (%d 字节)", s.stmtStartLine, s.maxStmtBytes),
					Detail:  fmt.Sprintf("limit=%d", s.maxStmtBytes),
				}
			}
			continue
		}
		break
	}
	return j, isSysVar, true, nil
}

func (s *streamScanner) stepLineComment() error {
	for s.pos < len(s.buf) {
		ch := s.buf[s.pos]
		if ch == '\n' || (s.dialect == DialectPostgres && ch == '\r') {
			// Leave the newline/CR for stepNormal so line numbering & atLineStart match Split verbatim.
			s.mode = lexNormal
			return nil
		}
		s.pos++
		if ch != ' ' && ch != '\t' && ch != '\r' && ch != '\f' && ch != '\v' {
			if err := s.markNonSpace(s.pos, s.line); err != nil {
				return err
			}
		} else if err := s.checkStmtLimit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) stepBlockComment() error {
	for s.pos < len(s.buf) {
		ch := s.buf[s.pos]
		if ch == '\n' {
			s.line++
			s.pos++
			if err := s.checkStmtLimit(); err != nil {
				return err
			}
			continue
		}
		if s.dialect == DialectPostgres && ch == '/' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '*' {
				s.blockDepth++
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
		}
		if ch == '*' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '/' {
				s.blockDepth--
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				if s.blockDepth == 0 {
					s.atLineStart = false
					s.mode = lexNormal
					return nil
				}
				continue
			}
		}
		s.pos++
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) stepSingleQuote() error {
	for s.pos < len(s.buf) {
		ch := s.buf[s.pos]
		if ch == '\n' {
			s.line++
			s.pos++
			if err := s.markNonSpace(s.pos, s.line); err != nil {
				return err
			}
			continue
		}
		if s.sqAllowBackslash && ch == '\\' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) {
				if s.buf[s.pos+1] == '\n' {
					s.line++
				}
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
			s.pos++
			return s.markNonSpace(s.pos, s.line)
		}
		if ch == '\'' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '\'' {
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
			s.pos++
			if err := s.markNonSpace(s.pos, s.line); err != nil {
				return err
			}
			if s.dialect == DialectPostgres {
				// Look ahead for PG multiline string continuation separated by whitespace / '--' containing a newline.
				s.pgSQResumePos = s.pos
				s.pgSQResumeLine = s.line
				s.pgSQSawNewline = false
				s.pgSQInLineComment = false
				s.mode = lexPGSQAfterClose
				return nil
			}
			s.mode = lexNormal
			return nil
		}
		s.pos++
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) stepPGSQAfterClose() error {
	for s.pos < len(s.buf) {
		if s.pgSQInLineComment {
			ch := s.buf[s.pos]
			if ch == '\n' || ch == '\r' {
				s.pgSQInLineComment = false
				continue
			}
			s.pos++
			if err := s.checkStmtLimit(); err != nil {
				return err
			}
			continue
		}
		ch := s.buf[s.pos]
		switch ch {
		case '\n':
			s.pgSQSawNewline = true
			s.line++
			s.pos++
			if err := s.checkStmtLimit(); err != nil {
				return err
			}
		case '\r':
			s.pgSQSawNewline = true
			s.pos++
			if err := s.checkStmtLimit(); err != nil {
				return err
			}
		case ' ', '\t', '\f', '\v':
			s.pos++
			if err := s.checkStmtLimit(); err != nil {
				return err
			}
		case '-':
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '-' {
				s.pgSQInLineComment = true
				s.pos += 2
				continue
			}
			// Not a continuation: rewind to right after the closing quote.
			s.pos = s.pgSQResumePos
			s.line = s.pgSQResumeLine
			s.mode = lexNormal
			return nil
		case '\'':
			if s.pgSQSawNewline {
				s.pos++
				s.mode = lexSingleQuote
				return s.markNonSpace(s.pos, s.line)
			}
			s.pos = s.pgSQResumePos
			s.line = s.pgSQResumeLine
			s.mode = lexNormal
			return nil
		default:
			s.pos = s.pgSQResumePos
			s.line = s.pgSQResumeLine
			s.mode = lexNormal
			return nil
		}
	}
	return nil
}

func (s *streamScanner) stepDoubleQuote() error {
	for s.pos < len(s.buf) {
		ch := s.buf[s.pos]
		if ch == '\n' {
			s.line++
			s.pos++
			if err := s.markNonSpace(s.pos, s.line); err != nil {
				return err
			}
			continue
		}
		if s.dialect == DialectMySQL && ch == '\\' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) {
				if s.buf[s.pos+1] == '\n' {
					s.line++
				}
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
		}
		if ch == '"' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '"' {
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
			s.pos++
			s.mode = lexNormal
			return s.markNonSpace(s.pos, s.line)
		}
		s.pos++
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) stepBacktick() error {
	for s.pos < len(s.buf) {
		ch := s.buf[s.pos]
		if ch == '\n' {
			s.line++
			s.pos++
			if err := s.markNonSpace(s.pos, s.line); err != nil {
				return err
			}
			continue
		}
		if ch == '`' {
			if err := s.ensure(2); err != nil {
				return err
			}
			if s.pos+1 < len(s.buf) && s.buf[s.pos+1] == '`' {
				s.pos += 2
				if err := s.markNonSpace(s.pos, s.line); err != nil {
					return err
				}
				continue
			}
			s.pos++
			s.mode = lexNormal
			return s.markNonSpace(s.pos, s.line)
		}
		s.pos++
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) stepBracket() error {
	for s.pos < len(s.buf) {
		ch := s.buf[s.pos]
		if ch == '\n' {
			s.line++
		}
		s.pos++
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
		if ch == ']' {
			s.mode = lexNormal
			return nil
		}
	}
	return nil
}

func (s *streamScanner) stepDollarQuote() error {
	tagLen := len(s.dollarTag)
	for s.pos < len(s.buf) {
		if s.buf[s.pos] == '$' {
			if err := s.ensure(tagLen); err != nil {
				return err
			}
			if len(s.buf)-s.pos >= tagLen && string(s.buf[s.pos:s.pos+tagLen]) == s.dollarTag {
				s.pos += tagLen
				s.mode = lexNormal
				return s.markNonSpace(s.pos, s.line)
			}
		}
		if s.buf[s.pos] == '\n' {
			s.line++
		}
		s.pos++
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamScanner) stepOracleQQuote() error {
	for s.pos < len(s.buf) {
		if s.buf[s.pos] == '\n' {
			s.line++
			s.pos++
			if err := s.markNonSpace(s.pos, s.line); err != nil {
				return err
			}
			continue
		}
		if len(s.buf)-s.pos < utf8.UTFMax && !s.eof {
			if err := s.ensure(utf8.UTFMax); err != nil {
				return err
			}
		}
		r, size := utf8.DecodeRune(s.buf[s.pos:])
		if r == s.oracleQCloseDelim {
			if err := s.ensure(size + 1); err != nil {
				return err
			}
			if s.pos+size < len(s.buf) && s.buf[s.pos+size] == '\'' {
				s.pos += size + 1
				s.mode = lexNormal
				return s.markNonSpace(s.pos, s.line)
			}
		}
		s.pos += size
		if err := s.markNonSpace(s.pos, s.line); err != nil {
			return err
		}
	}
	return nil
}
