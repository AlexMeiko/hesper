package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var (
	_ driver.TableExportInspector = (*Conn)(nil)
	_ driver.TxStateInspector     = (*Conn)(nil)
	_ driver.InFlightAborter      = (*Conn)(nil)
)

// InspectTableForExport implements driver.TableExportInspector for MySQL and MariaDB.
// Uses SHOW CREATE TABLE for authoritative inline structure/indexes/AUTO_INCREMENT,
// information_schema.COLUMNS for generated & auto-increment columns,
// information_schema.KEY_COLUMN_USAGE for same-DB & cross-DB foreign key parents,
// and information_schema.TRIGGERS for definer-free post-data trigger DDL.
func (c *Conn) InspectTableForExport(ctx context.Context, db, _, table string) (*driver.ExportTableSpec, error) {
	if db == "" {
		c.mu.Lock()
		db = c.currentDB
		c.mu.Unlock()
	}
	if strings.TrimSpace(db) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "MySQL 导出缺少目标数据库名", "")
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "MySQL 导出缺少目标表名", "")
	}

	var tableType, engine string
	err := c.conn.QueryRowContext(ctx, `
		SELECT COALESCE(TABLE_TYPE, ''), COALESCE(ENGINE, '')
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, db, table).Scan(&tableType, &engine)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不存在", db, table), table)
		}
		return nil, classifyMySQLError(err, false)
	}

	spec := &driver.ExportTableSpec{
		Database:        db,
		Table:           table,
		StorageEngine:   engine,
		IsTransactional: strings.EqualFold(engine, "InnoDB"),
	}
	if !strings.EqualFold(tableType, "BASE TABLE") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 不是普通基表 (%s)", db, table, tableType))
		return spec, nil
	}

	// 1. Authoritative CREATE TABLE DDL (already includes all inline constraints, indexes, and AUTO_INCREMENT).
	// StandaloneIndexes intentionally remains empty so indexes are never emitted twice.
	createSQL, err := c.GetTableDDL(ctx, db, "", table)
	if err != nil {
		return nil, err
	}
	spec.CreateTableSQL = normalizeExportSQL(createSQL)

	// 2. Column metadata (value kinds, generated columns to skip on INSERT, and auto_increment).
	colRows, err := c.conn.QueryContext(ctx, `
		SELECT COLUMN_NAME, COALESCE(DATA_TYPE, ''), COALESCE(EXTRA, ''), COALESCE(GENERATION_EXPRESSION, '')
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION`, db, table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	for colRows.Next() {
		var colName, dataType, extra, genExpr string
		if err := colRows.Scan(&colName, &dataType, &extra, &genExpr); err != nil {
			_ = colRows.Close()
			return nil, classifyMySQLError(err, false)
		}
		isGenerated := isMySQLGeneratedColumn(extra, genExpr)
		lowerExtra := strings.ToLower(extra)
		spec.Columns = append(spec.Columns, driver.ExportColumnSpec{
			Name:          colName,
			Kind:          classifyMySQLColumnKind(dataType),
			IsGenerated:   isGenerated,
			AutoIncrement: strings.Contains(lowerExtra, "auto_increment"),
		})
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, classifyMySQLError(err, false)
	}
	_ = colRows.Close()

	// 3. Foreign key parent dependencies (same-DB parents for topological sort & cycle detection,
	// including self-references; cross-DB parents recorded in ExternalFKParents).
	fkRows, err := c.conn.QueryContext(ctx, `
		SELECT DISTINCT COALESCE(REFERENCED_TABLE_SCHEMA, '') AS ref_schema, REFERENCED_TABLE_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND REFERENCED_TABLE_NAME IS NOT NULL`, db, table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	sameDBSeen := make(map[string]bool)
	extSeen := make(map[string]bool)
	for fkRows.Next() {
		var refSchema, refTable string
		if err := fkRows.Scan(&refSchema, &refTable); err != nil {
			_ = fkRows.Close()
			return nil, classifyMySQLError(err, false)
		}
		if refTable == "" {
			continue
		}
		if refSchema == "" || refSchema == db {
			if !sameDBSeen[refTable] {
				sameDBSeen[refTable] = true
				spec.ForeignKeyParents = append(spec.ForeignKeyParents, refTable)
			}
		} else {
			qual := QuoteIdent(refSchema) + "." + QuoteIdent(refTable)
			if !extSeen[qual] {
				extSeen[qual] = true
				spec.ExternalFKParents = append(spec.ExternalFKParents, qual)
			}
		}
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return nil, classifyMySQLError(err, false)
	}
	_ = fkRows.Close()
	sort.Strings(spec.ForeignKeyParents)
	sort.Strings(spec.ExternalFKParents)

	// 4. Table triggers emitted post-data so audit/side-effect triggers never double-fire during restore.
	// Synthesized from information_schema.TRIGGERS without DEFINER clauses so replay works for regular users,
	// capturing each trigger's SQL_MODE in PostDataTriggerModes for faithful replay (e.g. ANSI_QUOTES).
	trigRows, err := c.conn.QueryContext(ctx, `
		SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION, ACTION_STATEMENT, COALESCE(SQL_MODE, '')
		FROM information_schema.TRIGGERS
		WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ?
		ORDER BY ACTION_TIMING, EVENT_MANIPULATION, ACTION_ORDER, TRIGGER_NAME`, db, table)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	for trigRows.Next() {
		var trigName, timing, eventManip, body, sqlMode string
		if err := trigRows.Scan(&trigName, &timing, &eventManip, &body, &sqlMode); err != nil {
			_ = trigRows.Close()
			return nil, classifyMySQLError(err, false)
		}
		ddl := buildMySQLTriggerDDL(table, trigName, timing, eventManip, body)
		if ddl != "" {
			spec.PostDataTriggers = append(spec.PostDataTriggers, ddl)
			spec.PostDataTriggerModes = append(spec.PostDataTriggerModes, strings.TrimSpace(sqlMode))
		}
	}
	if err := trigRows.Err(); err != nil {
		_ = trigRows.Close()
		return nil, classifyMySQLError(err, false)
	}
	_ = trigRows.Close()

	// 5. When zero triggers were returned, verify via SHOW GRANTS FOR CURRENT_USER() whether
	// this account has TRIGGER visibility on *.*, db.*, or db.table. Missing TRIGGER privilege
	// causes information_schema.TRIGGERS to silently omit rows; surface a non-blocking warning
	// instead of blocking SELECT-only users.
	if len(spec.PostDataTriggers) == 0 {
		if !c.hasMySQLTriggerVisibility(ctx, db, table) {
			spec.Warnings = append(spec.Warnings, fmt.Sprintf(
				"当前账号无法确认表 %s.%s 的 TRIGGER 权限，导出的 DDL 可能遗漏该表上的触发器",
				db, table,
			))
		}
	}

	return spec, nil
}

// isMySQLGeneratedColumn distinguishes real VIRTUAL/STORED/PERSISTENT generated columns from
// ordinary columns with expression defaults (which MySQL 8.0+ tags as DEFAULT_GENERATED in EXTRA).
func isMySQLGeneratedColumn(extra, genExpr string) bool {
	if strings.TrimSpace(genExpr) != "" {
		return true
	}
	lower := strings.ToLower(extra)
	return strings.Contains(lower, "virtual generated") ||
		strings.Contains(lower, "stored generated") ||
		strings.Contains(lower, "persistent generated")
}

func (c *Conn) hasMySQLTriggerVisibility(ctx context.Context, db, table string) bool {
	rows, err := c.conn.QueryContext(ctx, "SHOW GRANTS FOR CURRENT_USER()")
	if err != nil {
		return false
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return false
		}
		grants = append(grants, line)
	}
	if rows.Err() != nil {
		return false
	}
	return grantsConfirmTriggerVisibility(grants, db, table)
}

func grantsConfirmTriggerVisibility(grants []string, db, table string) bool {
	for _, raw := range grants {
		line := strings.TrimSpace(raw)
		if len(line) < 6 || !strings.EqualFold(line[:6], "GRANT ") {
			continue
		}
		onIdx := findUnquotedKeyword(line, 6, " ON ")
		if onIdx < 0 {
			continue
		}
		privsPart := line[6:onIdx]
		if !mysqlGrantListHasTrigger(privsPart) {
			continue
		}
		scopeStart := onIdx + 4
		toIdx := findUnquotedKeyword(line, scopeStart, " TO ")
		if toIdx < 0 {
			continue
		}
		scopePart := strings.TrimSpace(line[scopeStart:toIdx])
		scopeDB, scopeTbl, ok := splitMySQLGrantScope(scopePart)
		if !ok {
			continue
		}
		if scopeDB == "*" && scopeTbl == "*" {
			return true
		}
		if scopeTbl == "*" {
			if scopeDB == db || matchMySQLGrantDBPattern(scopeDB, db) {
				return true
			}
			continue
		}
		if scopeDB == db && scopeTbl == table {
			return true
		}
	}
	return false
}

func mysqlGrantListHasTrigger(privsPart string) bool {
	for _, item := range strings.Split(privsPart, ",") {
		p := strings.ToUpper(strings.TrimSpace(item))
		if p == "ALL PRIVILEGES" || p == "ALL" || p == "TRIGGER" {
			return true
		}
	}
	return false
}

func findUnquotedKeyword(s string, start int, kw string) int {
	upperS := strings.ToUpper(s)
	upperKW := strings.ToUpper(kw)
	inSingle := false
	inBacktick := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\\' && i+1 < len(s) {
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
		if ch == '\'' {
			inSingle = true
			continue
		}
		if ch == '`' {
			inBacktick = true
			continue
		}
		if i+len(upperKW) <= len(upperS) && upperS[i:i+len(upperKW)] == upperKW {
			return i
		}
	}
	return -1
}

func splitMySQLGrantScope(scope string) (dbName, tblName string, ok bool) {
	inBacktick := false
	dotIdx := -1
	for i := 0; i < len(scope); i++ {
		ch := scope[i]
		if inBacktick {
			if ch == '`' {
				if i+1 < len(scope) && scope[i+1] == '`' {
					i++
					continue
				}
				inBacktick = false
			}
			continue
		}
		if ch == '`' {
			inBacktick = true
			continue
		}
		if ch == '.' {
			dotIdx = i
			break
		}
	}
	if dotIdx < 0 {
		return "", "", false
	}
	return unquoteMySQLGrantIdent(scope[:dotIdx]), unquoteMySQLGrantIdent(scope[dotIdx+1:]), true
}

func unquoteMySQLGrantIdent(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '`' && s[len(s)-1] == '`' {
		return strings.ReplaceAll(s[1:len(s)-1], "``", "`")
	}
	return s
}

// matchMySQLGrantDBPattern matches a MySQL DB-level grant pattern (supporting \% and \_ escapes
// as well as % and _ SQL wildcards) against a target database name.
func matchMySQLGrantDBPattern(pattern, target string) bool {
	return matchWildcard(pattern, 0, target, 0)
}

func matchWildcard(pat string, pi int, s string, si int) bool {
	for pi < len(pat) {
		switch pat[pi] {
		case '\\':
			pi++
			if pi >= len(pat) {
				return false
			}
			if si >= len(s) || s[si] != pat[pi] {
				return false
			}
			pi++
			si++
		case '%':
			for pi < len(pat) && pat[pi] == '%' {
				pi++
			}
			if pi == len(pat) {
				return true
			}
			for k := si; k <= len(s); k++ {
				if matchWildcard(pat, pi, s, k) {
					return true
				}
			}
			return false
		case '_':
			if si >= len(s) {
				return false
			}
			pi++
			si++
		default:
			if si >= len(s) || s[si] != pat[pi] {
				return false
			}
			pi++
			si++
		}
	}
	return si == len(s)
}

func buildMySQLTriggerDDL(table, trigName, timing, eventManip, body string) string {
	trimmedBody := strings.TrimSpace(body)
	if trigName == "" || trimmedBody == "" {
		return ""
	}
	trimmedBody = strings.TrimRight(trimmedBody, ";")
	return fmt.Sprintf(
		"CREATE TRIGGER %s %s %s ON %s FOR EACH ROW %s;",
		QuoteIdent(trigName),
		strings.TrimSpace(timing),
		strings.TrimSpace(eventManip),
		QuoteIdent(table),
		trimmedBody,
	)
}

func normalizeExportSQL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return strings.TrimRight(trimmed, ";") + ";"
}
