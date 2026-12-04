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
		lowerExtra := strings.ToLower(extra)
		isGenerated := strings.Contains(lowerExtra, "generated") || strings.TrimSpace(genExpr) != ""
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
		SELECT DISTINCT COALESCE(REFERENCED_TABLE_SCHEMA, ''), REFERENCED_TABLE_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME`, db, table)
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
	// Synthesized from information_schema.TRIGGERS without DEFINER clauses so replay works for regular users.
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
		if err := trigRows.Scan(&trigName, &timing, &eventManip, &body); err != nil {
			_ = trigRows.Close()
			return nil, classifyMySQLError(err, false)
		}
		ddl := buildMySQLTriggerDDL(table, trigName, timing, eventManip, body)
		if ddl != "" {
			spec.PostDataTriggers = append(spec.PostDataTriggers, ddl)
		}
	}
	if err := trigRows.Err(); err != nil {
		_ = trigRows.Close()
		return nil, classifyMySQLError(err, false)
	}
	_ = trigRows.Close()

	return spec, nil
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
