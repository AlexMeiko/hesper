package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var _ driver.TableDesignInspector = (*Conn)(nil)

// InspectTableDesign implements driver.TableDesignInspector for MySQL 8.x and MariaDB 10.x/11.x.
// It inspects table options (engine, charset, collation, comment), columns (full COLUMN_TYPE,
// defaults normalized across MySQL 8 & MariaDB 11, AUTO_INCREMENT, VIRTUAL/STORED/PERSISTENT
// generated columns, comments), PRIMARY KEY ordinals & secondary/functional indexes, foreign keys,
// CHECK constraints (handling both MySQL 8 TABLE_CONSTRAINTS+CHECK_CONSTRAINTS and MariaDB's
// direct CHECK_CONSTRAINTS), triggers, dependent views when visible, and computes a deterministic
// SHA-256 schema fingerprint.
func (c *Conn) InspectTableDesign(ctx context.Context, db, _, table string) (*dto.TableDesignSpec, error) {
	db = c.resolveTargetDB(db)
	if strings.TrimSpace(db) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "MySQL 表设计器缺少目标数据库名", "")
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "MySQL 表设计器缺少目标表名", "")
	}

	// 1. Table metadata (type, storage engine, collation, charset, comment).
	var tableType, engine, collation, charset, comment string
	err := c.conn.QueryRowContext(ctx, `
		SELECT COALESCE(t.TABLE_TYPE, ''),
		       COALESCE(t.ENGINE, ''),
		       COALESCE(t.TABLE_COLLATION, ''),
		       COALESCE(ccsa.CHARACTER_SET_NAME, ''),
		       COALESCE(t.TABLE_COMMENT, '')
		FROM information_schema.TABLES t
		LEFT JOIN information_schema.COLLATION_CHARACTER_SET_APPLICABILITY ccsa
		  ON ccsa.COLLATION_NAME = t.TABLE_COLLATION
		WHERE t.TABLE_SCHEMA = ? AND t.TABLE_NAME = ?`, db, table).Scan(
		&tableType, &engine, &collation, &charset, &comment,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不存在", db, table), table)
		}
		return nil, classifyMySQLError(err, false)
	}
	if charset == "" && collation != "" {
		if idx := strings.IndexByte(collation, '_'); idx > 0 {
			charset = collation[:idx]
		}
	}

	spec := &dto.TableDesignSpec{
		Database:    db,
		Table:       table,
		Dialect:     c.detectedType,
		Engine:      engine,
		Charset:     charset,
		Collation:   collation,
		Comment:     comment,
		Columns:     make([]dto.DesignerColumn, 0),
		Indexes:     make([]dto.DesignerIndex, 0),
		ForeignKeys: make([]dto.DesignerForeignKey, 0),
		Checks:      make([]dto.DesignerCheck, 0),
		ReadOnly:    c.readOnly,
	}

	if !strings.EqualFold(tableType, "BASE TABLE") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 不是普通基表 (%s)", db, table, tableType))
		return spec, nil
	}

	// 2. Authoritative CREATE TABLE DDL & active session sql_mode (for NO_BACKSLASH_ESCAPES).
	createSQL, err := c.GetTableDDL(ctx, db, "", table)
	if err != nil {
		return nil, err
	}
	spec.CreateTableSQL = normalizeExportSQL(createSQL)

	var sessionSQLMode string
	if c.detectedType != dto.EngineMariaDB {
		_ = c.conn.QueryRowContext(ctx, "SELECT COALESCE(@@SESSION.sql_mode, '')").Scan(&sessionSQLMode)
	}
	noBackslashEscapes := hasMySQLNoBackslashEscapes(sessionSQLMode)

	// 3. Columns from information_schema.COLUMNS.
	colRows, err := c.conn.QueryContext(ctx, `
		SELECT COLUMN_NAME,
		       COALESCE(DATA_TYPE, ''),
		       COALESCE(COLUMN_TYPE, DATA_TYPE, ''),
		       IS_NULLABLE,
		       COLUMN_DEFAULT,
		       COALESCE(EXTRA, ''),
		       COALESCE(GENERATION_EXPRESSION, ''),
		       COALESCE(CHARACTER_SET_NAME, ''),
		       COALESCE(COLLATION_NAME, ''),
		       COALESCE(COLUMN_COMMENT, '')
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION`, db, table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	colIdxByName := make(map[string]int)
	for colRows.Next() {
		var (
			colName, dataType, colType, isNullable string
			colDef                                 sql.NullString
			extra, genExpr, colCharset, colColl    string
			colComment                             string
		)
		if scanErr := colRows.Scan(
			&colName, &dataType, &colType, &isNullable, &colDef,
			&extra, &genExpr, &colCharset, &colColl, &colComment,
		); scanErr != nil {
			_ = colRows.Close()
			return nil, classifyMySQLError(scanErr, false)
		}
		nullable := !strings.EqualFold(isNullable, "NO")
		isGen := isMySQLGeneratedColumn(extra, genExpr)
		lowerExtra := strings.ToLower(extra)
		genStored := strings.Contains(lowerExtra, "stored generated") || strings.Contains(lowerExtra, "persistent generated")
		autoInc := strings.Contains(lowerExtra, "auto_increment")

		var defaultPtr *string
		if !isGen {
			defaultPtr = normalizeMySQLDefaultExpr(c.detectedType, dataType, colDef, extra, nullable, noBackslashEscapes)
		}
		trimmedGenExpr := ""
		if isGen {
			trimmedGenExpr = strings.TrimSpace(genExpr)
		}

		onUpdateExpr := ""
		if !isGen {
			onUpdateExpr = extractMySQLOnUpdateExpr(extra)
		}

		colIdxByName[colName] = len(spec.Columns)
		spec.Columns = append(spec.Columns, dto.DesignerColumn{
			OriginalName:    colName,
			Name:            colName,
			DataType:        colType,
			Nullable:        nullable,
			DefaultExpr:     defaultPtr,
			AutoIncrement:   autoInc,
			IsGenerated:     isGen,
			GeneratedExpr:   trimmedGenExpr,
			GeneratedStored: genStored,
			OnUpdateExpr:    onUpdateExpr,
			Comment:         colComment,
			Charset:         colCharset,
			Collation:       colColl,
		})
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, classifyMySQLError(err, false)
	}
	_ = colRows.Close()

	// 4. Indexes & PRIMARY KEY ordinals from information_schema.STATISTICS.
	if err := c.loadMySQLDesignIndexes(ctx, db, table, colIdxByName, spec); err != nil {
		return nil, err
	}

	// 5. Foreign keys from KEY_COLUMN_USAGE + REFERENTIAL_CONSTRAINTS.
	if err := c.loadMySQLDesignForeignKeys(ctx, db, table, spec); err != nil {
		return nil, err
	}

	// 6. CHECK constraints (handling MySQL 8.0.16+ vs MariaDB 10.2+ schema differences).
	if err := c.loadMySQLDesignChecks(ctx, db, table, spec); err != nil {
		return nil, err
	}

	// 7. Table triggers from information_schema.TRIGGERS.
	trigRows, err := c.conn.QueryContext(ctx, `
		SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION, ACTION_STATEMENT
		FROM information_schema.TRIGGERS
		WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ?
		ORDER BY ACTION_TIMING, EVENT_MANIPULATION, ACTION_ORDER, TRIGGER_NAME`, db, table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	for trigRows.Next() {
		var trigName, timing, eventManip, body string
		if scanErr := trigRows.Scan(&trigName, &timing, &eventManip, &body); scanErr != nil {
			_ = trigRows.Close()
			return nil, classifyMySQLError(scanErr, false)
		}
		ddl := buildMySQLTriggerDDL(table, trigName, timing, eventManip, body)
		if ddl == "" {
			continue
		}
		spec.Triggers = append(spec.Triggers, dto.DesignerTrigger{
			Name:       trigName,
			Timing:     strings.ToUpper(strings.TrimSpace(timing)),
			Event:      strings.ToUpper(strings.TrimSpace(eventManip)),
			Definition: ddl,
		})
	}
	if err := trigRows.Err(); err != nil {
		_ = trigRows.Close()
		return nil, classifyMySQLError(err, false)
	}
	_ = trigRows.Close()

	// 8. Dependent views (best-effort via VIEW_TABLE_USAGE on MySQL 8+; skipped cleanly if unavailable).
	spec.DependentViews = c.loadMySQLDependentViewsBestEffort(ctx, db, table)

	// 9. Deterministic SHA-256 fingerprint.
	spec.Fingerprint = computeMySQLDesignFingerprint(spec)

	return spec, nil
}

func (c *Conn) loadMySQLDesignIndexes(
	ctx context.Context,
	db, table string,
	colIdxByName map[string]int,
	spec *dto.TableDesignSpec,
) error {
	useExpr := c.detectedType != dto.EngineMariaDB
	queryWithExpr := `
		SELECT INDEX_NAME, NON_UNIQUE, SEQ_IN_INDEX,
		       COALESCE(COLUMN_NAME, ''), COALESCE(EXPRESSION, ''),
		       COALESCE(INDEX_TYPE, ''), COALESCE(SUB_PART, 0)
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY CASE WHEN INDEX_NAME = 'PRIMARY' THEN 0 ELSE 1 END, INDEX_NAME, SEQ_IN_INDEX`
	queryNoExpr := `
		SELECT INDEX_NAME, NON_UNIQUE, SEQ_IN_INDEX,
		       COALESCE(COLUMN_NAME, ''), '',
		       COALESCE(INDEX_TYPE, ''), COALESCE(SUB_PART, 0)
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY CASE WHEN INDEX_NAME = 'PRIMARY' THEN 0 ELSE 1 END, INDEX_NAME, SEQ_IN_INDEX`

	var (
		rows *sql.Rows
		err  error
	)
	if useExpr {
		rows, err = c.conn.QueryContext(ctx, queryWithExpr, db, table)
		if err != nil && isMySQLUnknownColumn(err) {
			rows, err = c.conn.QueryContext(ctx, queryNoExpr, db, table)
		}
	} else {
		rows, err = c.conn.QueryContext(ctx, queryNoExpr, db, table)
	}
	if err != nil {
		return classifyMySQLError(err, false)
	}

	type idxAccum struct {
		idx       *dto.DesignerIndex
		prefixes  []int
		hasPrefix bool
	}
	idxMap := make(map[string]*idxAccum)
	var idxOrder []string
	for rows.Next() {
		var (
			idxName, colName, expr, idxType string
			nonUnique, seqInIdx, subPart    int
		)
		if scanErr := rows.Scan(&idxName, &nonUnique, &seqInIdx, &colName, &expr, &idxType, &subPart); scanErr != nil {
			_ = rows.Close()
			return classifyMySQLError(scanErr, false)
		}
		isPrimary := strings.EqualFold(idxName, "PRIMARY")
		if isPrimary && colName != "" {
			if ci, ok := colIdxByName[colName]; ok {
				spec.Columns[ci].PrimaryKey = true
				spec.Columns[ci].PrimaryKeyOrdinal = seqInIdx
			}
		}
		acc, ok := idxMap[idxName]
		if !ok {
			acc = &idxAccum{
				idx: &dto.DesignerIndex{
					OriginalName: idxName,
					Name:         idxName,
					Unique:       nonUnique == 0,
					Method:       strings.ToUpper(strings.TrimSpace(idxType)),
					Columns:      make([]string, 0),
					IsPrimary:    isPrimary,
				},
			}
			idxMap[idxName] = acc
			idxOrder = append(idxOrder, idxName)
		}
		if colName == "" {
			acc.idx.IsExpression = true
			if trimmed := strings.TrimSpace(expr); trimmed != "" {
				acc.idx.Columns = append(acc.idx.Columns, trimmed)
				acc.prefixes = append(acc.prefixes, 0)
			}
		} else {
			acc.idx.Columns = append(acc.idx.Columns, colName)
			if subPart > 0 {
				acc.hasPrefix = true
				acc.prefixes = append(acc.prefixes, subPart)
			} else {
				acc.prefixes = append(acc.prefixes, 0)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return classifyMySQLError(err, false)
	}
	_ = rows.Close()

	for _, name := range idxOrder {
		acc := idxMap[name]
		if acc.hasPrefix {
			acc.idx.PrefixLengths = acc.prefixes
		}
		spec.Indexes = append(spec.Indexes, *acc.idx)
	}
	return nil
}

func (c *Conn) loadMySQLDesignForeignKeys(ctx context.Context, db, table string, spec *dto.TableDesignSpec) error {
	rows, err := c.conn.QueryContext(ctx, `
		SELECT kcu.CONSTRAINT_NAME,
		       kcu.COLUMN_NAME,
		       COALESCE(kcu.REFERENCED_TABLE_SCHEMA, ''),
		       kcu.REFERENCED_TABLE_NAME,
		       kcu.REFERENCED_COLUMN_NAME,
		       COALESCE(rc.UPDATE_RULE, 'RESTRICT'),
		       COALESCE(rc.DELETE_RULE, 'RESTRICT')
		FROM information_schema.KEY_COLUMN_USAGE kcu
		LEFT JOIN information_schema.REFERENTIAL_CONSTRAINTS rc
		  ON rc.CONSTRAINT_SCHEMA = kcu.CONSTRAINT_SCHEMA
		 AND rc.TABLE_NAME = kcu.TABLE_NAME
		 AND rc.CONSTRAINT_NAME = kcu.CONSTRAINT_NAME
		WHERE kcu.TABLE_SCHEMA = ?
		  AND kcu.TABLE_NAME = ?
		  AND kcu.REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION`, db, table)
	if err != nil {
		return classifyMySQLError(err, false)
	}

	fkMap := make(map[string]*dto.DesignerForeignKey)
	var fkOrder []string
	for rows.Next() {
		var conName, colName, refSchema, refTable, refCol, onUpd, onDel string
		if scanErr := rows.Scan(&conName, &colName, &refSchema, &refTable, &refCol, &onUpd, &onDel); scanErr != nil {
			_ = rows.Close()
			return classifyMySQLError(scanErr, false)
		}
		fk, ok := fkMap[conName]
		if !ok {
			effectiveRefSchema := ""
			if refSchema != "" && refSchema != db {
				effectiveRefSchema = refSchema
			}
			fk = &dto.DesignerForeignKey{
				OriginalName: conName,
				Name:         conName,
				Columns:      make([]string, 0),
				RefSchema:    effectiveRefSchema,
				RefTable:     refTable,
				RefColumns:   make([]string, 0),
				OnUpdate:     strings.ToUpper(strings.TrimSpace(onUpd)),
				OnDelete:     strings.ToUpper(strings.TrimSpace(onDel)),
			}
			fkMap[conName] = fk
			fkOrder = append(fkOrder, conName)
		}
		fk.Columns = append(fk.Columns, colName)
		fk.RefColumns = append(fk.RefColumns, refCol)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return classifyMySQLError(err, false)
	}
	_ = rows.Close()

	for _, name := range fkOrder {
		spec.ForeignKeys = append(spec.ForeignKeys, *fkMap[name])
	}
	return nil
}

func (c *Conn) loadMySQLDesignChecks(ctx context.Context, db, table string, spec *dto.TableDesignSpec) error {
	var (
		rows *sql.Rows
		err  error
	)
	if c.detectedType == dto.EngineMariaDB {
		rows, err = c.conn.QueryContext(ctx, `
			SELECT CONSTRAINT_NAME, COALESCE(CHECK_CLAUSE, '')
			FROM information_schema.CHECK_CONSTRAINTS
			WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ?
			ORDER BY CONSTRAINT_NAME`, db, table)
	} else {
		rows, err = c.conn.QueryContext(ctx, `
			SELECT tc.CONSTRAINT_NAME, COALESCE(cc.CHECK_CLAUSE, '')
			FROM information_schema.TABLE_CONSTRAINTS tc
			JOIN information_schema.CHECK_CONSTRAINTS cc
			  ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA
			 AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME
			WHERE tc.TABLE_SCHEMA = ?
			  AND tc.TABLE_NAME = ?
			  AND tc.CONSTRAINT_TYPE = 'CHECK'
			ORDER BY tc.CONSTRAINT_NAME`, db, table)
	}
	if err != nil {
		// Older MySQL 5.7 lacks information_schema.CHECK_CONSTRAINTS (ER_UNKNOWN_TABLE 1109).
		if isMySQLUnknownTable(err) {
			return nil
		}
		return classifyMySQLError(err, false)
	}
	for rows.Next() {
		var name, clause string
		if scanErr := rows.Scan(&name, &clause); scanErr != nil {
			_ = rows.Close()
			return classifyMySQLError(scanErr, false)
		}
		expr := stripBalancedOuterParens(strings.TrimSpace(clause))
		spec.Checks = append(spec.Checks, dto.DesignerCheck{
			OriginalName: name,
			Name:         name,
			Expression:   expr,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return classifyMySQLError(err, false)
	}
	_ = rows.Close()
	return nil
}

func (c *Conn) loadMySQLDependentViewsBestEffort(ctx context.Context, db, table string) []dto.DesignerDependentView {
	if c.detectedType == dto.EngineMariaDB {
		return nil
	}
	rows, err := c.conn.QueryContext(ctx, `
		SELECT DISTINCT vtu.VIEW_SCHEMA, vtu.VIEW_NAME, COALESCE(v.VIEW_DEFINITION, '')
		FROM information_schema.VIEW_TABLE_USAGE vtu
		LEFT JOIN information_schema.VIEWS v
		  ON v.TABLE_SCHEMA = vtu.VIEW_SCHEMA AND v.TABLE_NAME = vtu.VIEW_NAME
		WHERE vtu.TABLE_SCHEMA = ? AND vtu.TABLE_NAME = ?
		ORDER BY vtu.VIEW_SCHEMA, vtu.VIEW_NAME`, db, table)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []dto.DesignerDependentView
	for rows.Next() {
		var viewSchema, name, def string
		if scanErr := rows.Scan(&viewSchema, &name, &def); scanErr != nil {
			return nil
		}
		displayName := name
		if viewSchema != "" && viewSchema != db {
			displayName = viewSchema + "." + name
		}
		out = append(out, dto.DesignerDependentView{
			Name:       displayName,
			Definition: strings.TrimSpace(def),
		})
	}
	if rows.Err() != nil {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// extractMySQLOnUpdateExpr extracts the ON UPDATE expression (e.g. CURRENT_TIMESTAMP,
// CURRENT_TIMESTAMP(6), current_timestamp()) from information_schema.COLUMNS.EXTRA.
func extractMySQLOnUpdateExpr(extra string) string {
	lower := strings.ToLower(extra)
	n := len(extra)
	for i := 0; i < n; {
		idx := strings.Index(lower[i:], "on update")
		if idx < 0 {
			return ""
		}
		pos := i + idx
		endKW := pos + len("on update")
		// Verify word boundaries around "on update".
		if pos > 0 && isMySQLWordChar(extra[pos-1]) {
			i = endKW
			continue
		}
		if endKW < n && isMySQLWordChar(extra[endKW]) {
			i = endKW
			continue
		}
		j := endKW
		for j < n && (extra[j] == ' ' || extra[j] == '\t') {
			j++
		}
		if j >= n || !isMySQLWordChar(extra[j]) {
			return ""
		}
		exprStart := j
		for j < n && isMySQLWordChar(extra[j]) {
			j++
		}
		// Include optional function argument list like CURRENT_TIMESTAMP(6) or current_timestamp().
		if j < n && extra[j] == '(' {
			depth := 0
			for j < n {
				if extra[j] == '(' {
					depth++
				} else if extra[j] == ')' {
					depth--
					j++
					if depth == 0 {
						break
					}
					continue
				}
				j++
			}
		}
		return strings.TrimSpace(extra[exprStart:j])
	}
	return ""
}

func isMySQLWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// normalizeMySQLDefaultExpr normalizes information_schema.COLUMNS.COLUMN_DEFAULT into a valid SQL
// expression across both MariaDB 10.2+/11.x (already SQL-formatted, returning literal "NULL" when
// unset) and MySQL 8.x (returns unquoted string literals and unparenthesized DEFAULT_GENERATED exprs).
func normalizeMySQLDefaultExpr(
	engine dto.EngineType,
	dataType string,
	colDef sql.NullString,
	extra string,
	nullable bool,
	noBackslashEscapes bool,
) *string {
	if !colDef.Valid {
		return nil
	}
	raw := colDef.String
	trimmed := strings.TrimSpace(raw)
	if engine == dto.EngineMariaDB {
		if nullable && strings.EqualFold(trimmed, "NULL") {
			return nil
		}
		val := raw
		return &val
	}

	// MySQL 8.x: DEFAULT_GENERATED indicates a SQL expression default (e.g. CURRENT_TIMESTAMP or uuid()).
	lowerExtra := strings.ToLower(extra)
	if strings.Contains(lowerExtra, "default_generated") {
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(upper, "CURRENT_TIMESTAMP") || strings.HasPrefix(upper, "LOCALTIME") || strings.HasPrefix(upper, "NOW(") {
			val := trimmed
			return &val
		}
		if hasBalancedOuterParens(trimmed, noBackslashEscapes) {
			val := trimmed
			return &val
		}
		val := "(" + trimmed + ")"
		return &val
	}

	// Plain MySQL 8.x defaults: numeric / bit literals stay unquoted; temporal CURRENT_TIMESTAMP stays unquoted;
	// string/char/enum/set/date/time literals must be SQL single-quoted so DDL generators emit valid SQL.
	dt := strings.ToLower(strings.TrimSpace(dataType))
	switch dt {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint",
		"decimal", "dec", "numeric", "fixed", "float", "double", "real", "bit", "bool", "boolean", "year":
		val := trimmed
		return &val
	case "timestamp", "datetime":
		if strings.HasPrefix(strings.ToUpper(trimmed), "CURRENT_TIMESTAMP") {
			val := trimmed
			return &val
		}
	}
	escaped := raw
	if !noBackslashEscapes {
		escaped = strings.ReplaceAll(escaped, `\`, `\\`)
	}
	escaped = strings.ReplaceAll(escaped, "'", "''")
	val := "'" + escaped + "'"
	return &val
}

func hasMySQLNoBackslashEscapes(sqlMode string) bool {
	for _, part := range strings.Split(sqlMode, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "NO_BACKSLASH_ESCAPES") {
			return true
		}
	}
	return false
}

func hasBalancedOuterParens(s string, noBackslashEscapes bool) bool {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return false
	}
	depth := 0
	inSingle := false
	inDouble := false
	inBacktick := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if !noBackslashEscapes && ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if !noBackslashEscapes && ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if ch == '`' {
				if i+1 < len(s) && s[i+1] == '`' {
					i++
					continue
				}
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i < len(s)-1 {
				return false
			}
		}
	}
	return depth == 0
}

func stripBalancedOuterParens(s string) string {
	s = strings.TrimSpace(s)
	if hasBalancedOuterParens(s, false) {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func isMySQLUnknownColumn(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1054
}

func isMySQLUnknownTable(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1109
}

// stripMySQLAutoIncrementOption strips the volatile table-level AUTO_INCREMENT=<N> counter
// from the table-options tail of SHOW CREATE TABLE DDL while leaving all structural DDL and
// quoted literals (such as COMMENT='AUTO_INCREMENT=42') completely untouched.
func stripMySQLAutoIncrementOption(createSQL string) string {
	n := len(createSQL)
	if n == 0 {
		return createSQL
	}
	// Locate the closing ')' of the CREATE TABLE (...) column/constraint definition block.
	depth := 0
	seenOpen := false
	tailStart := -1
	inSingle := false
	inDouble := false
	inBacktick := false
	for i := 0; i < n; i++ {
		ch := createSQL[i]
		if inSingle {
			if ch == '\\' && i+1 < n {
				i++
				continue
			}
			if ch == '\'' {
				if i+1 < n && createSQL[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '\\' && i+1 < n {
				i++
				continue
			}
			if ch == '"' {
				if i+1 < n && createSQL[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if ch == '`' {
				if i+1 < n && createSQL[i+1] == '`' {
					i++
					continue
				}
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '(':
			depth++
			seenOpen = true
		case ')':
			if depth > 0 {
				depth--
				if seenOpen && depth == 0 {
					tailStart = i + 1
				}
			}
		}
		if tailStart >= 0 {
			break
		}
	}
	if tailStart < 0 || tailStart >= n {
		return createSQL
	}

	head := createSQL[:tailStart]
	tail := createSQL[tailStart:]

	var out strings.Builder
	out.Grow(len(tail))
	inSingle = false
	inDouble = false
	inBacktick = false
	tn := len(tail)
	for i := 0; i < tn; {
		ch := tail[i]
		if inSingle {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < tn {
				i++
				out.WriteByte(tail[i])
			} else if ch == '\'' {
				if i+1 < tn && tail[i+1] == '\'' {
					i++
					out.WriteByte(tail[i])
				} else {
					inSingle = false
				}
			}
			i++
			continue
		}
		if inDouble {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < tn {
				i++
				out.WriteByte(tail[i])
			} else if ch == '"' {
				if i+1 < tn && tail[i+1] == '"' {
					i++
					out.WriteByte(tail[i])
				} else {
					inDouble = false
				}
			}
			i++
			continue
		}
		if inBacktick {
			out.WriteByte(ch)
			if ch == '`' {
				if i+1 < tn && tail[i+1] == '`' {
					i++
					out.WriteByte(tail[i])
				} else {
					inBacktick = false
				}
			}
			i++
			continue
		}
		if ch == '\'' {
			inSingle = true
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '"' {
			inDouble = true
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '`' {
			inBacktick = true
			out.WriteByte(ch)
			i++
			continue
		}
		// Match unquoted AUTO_INCREMENT = <digits>
		const kw = "AUTO_INCREMENT"
		if i+len(kw) <= tn && strings.EqualFold(tail[i:i+len(kw)], kw) &&
			(i == 0 || !isMySQLWordChar(tail[i-1])) &&
			(i+len(kw) == tn || !isMySQLWordChar(tail[i+len(kw)])) {
			j := i + len(kw)
			for j < tn && (tail[j] == ' ' || tail[j] == '\t') {
				j++
			}
			if j < tn && tail[j] == '=' {
				j++
				for j < tn && (tail[j] == ' ' || tail[j] == '\t') {
					j++
				}
				dStart := j
				for j < tn && tail[j] >= '0' && tail[j] <= '9' {
					j++
				}
				if j > dStart {
					// Skip trailing spaces after AUTO_INCREMENT=N so surrounding options do not double-space.
					for j < tn && (tail[j] == ' ' || tail[j] == '\t') {
						j++
					}
					i = j
					continue
				}
			}
		}
		out.WriteByte(ch)
		i++
	}
	cleanedTail := strings.TrimRight(out.String(), " \t")
	if strings.HasSuffix(cleanedTail, " ;") {
		cleanedTail = strings.TrimRight(cleanedTail[:len(cleanedTail)-1], " \t") + ";"
	}
	return head + cleanedTail
}

func computeMySQLDesignFingerprint(spec *dto.TableDesignSpec) string {
	payload := struct {
		Dialect        dto.EngineType              `json:"dialect"`
		Database       string                      `json:"database"`
		Table          string                      `json:"table"`
		Engine         string                      `json:"engine"`
		Charset        string                      `json:"charset"`
		Collation      string                      `json:"collation"`
		Comment        string                      `json:"comment"`
		CreateTableSQL string                      `json:"createTableSql"`
		Columns        []dto.DesignerColumn        `json:"columns"`
		Indexes        []dto.DesignerIndex         `json:"indexes"`
		ForeignKeys    []dto.DesignerForeignKey    `json:"foreignKeys"`
		Checks         []dto.DesignerCheck         `json:"checks"`
		Triggers       []dto.DesignerTrigger       `json:"triggers"`
		DependentViews []dto.DesignerDependentView `json:"dependentViews"`
	}{
		Dialect:        spec.Dialect,
		Database:       spec.Database,
		Table:          spec.Table,
		Engine:         spec.Engine,
		Charset:        spec.Charset,
		Collation:      spec.Collation,
		Comment:        spec.Comment,
		CreateTableSQL: stripMySQLAutoIncrementOption(spec.CreateTableSQL),
		Columns:        spec.Columns,
		Indexes:        spec.Indexes,
		ForeignKeys:    spec.ForeignKeys,
		Checks:         spec.Checks,
		Triggers:       spec.Triggers,
		DependentViews: spec.DependentViews,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
