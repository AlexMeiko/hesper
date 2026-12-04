package sqlite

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
	_ driver.TableExportInspector   = (*Conn)(nil)
	_ driver.TableExportRowStreamer = (*Conn)(nil)
	_ driver.TxStateInspector       = (*Conn)(nil)
	_ driver.InFlightAborter        = (*Conn)(nil)
)

// InspectTableForExport implements driver.TableExportInspector for SQLite.
// Separates CREATE TABLE DDL, non-autoindex standalone indexes, post-data triggers,
// foreign key parents, generated columns (via PRAGMA table_xinfo), and live sqlite_sequence.seq.
func (c *Conn) InspectTableForExport(ctx context.Context, db, _, table string) (*driver.ExportTableSpec, error) {
	if db == "" {
		db = "main"
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "SQLite 导出缺少目标表名", "")
	}

	master := QuoteIdent(db) + ".sqlite_master"
	var actualName, objType string
	var tableSQL sql.NullString
	err := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT name, type, sql
		FROM %s
		WHERE name = ? COLLATE NOCASE AND type IN ('table', 'view')
		LIMIT 1`, master), table).Scan(&actualName, &objType, &tableSQL)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在", table), table)
		}
		return nil, classifySQLiteError(err)
	}

	spec := &driver.ExportTableSpec{
		Database:        db,
		Table:           actualName,
		StorageEngine:   "SQLite",
		IsTransactional: true,
	}

	if objType != "table" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s 不是普通表 (%s)", actualName, objType))
		return spec, nil
	}
	if strings.HasPrefix(strings.ToLower(actualName), "sqlite_") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("不支持导出 SQLite 内部系统表: %s", actualName))
		return spec, nil
	}
	rawDDL := strings.TrimSpace(tableSQL.String)
	if rawDDL == "" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s 缺少建表 DDL 定义", actualName))
		return spec, nil
	}
	if isSQLiteVirtualTableDDL(rawDDL) {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持导出 SQLite 虚拟表 (VIRTUAL TABLE): %s", actualName))
		return spec, nil
	}
	spec.CreateTableSQL = strings.TrimRight(rawDDL, ";") + ";"

	// 1. Columns via PRAGMA table_xinfo (distinguishes VIRTUAL/STORED generated columns).
	cols, pkNames, err := c.readColumns(ctx, db, actualName)
	if err != nil {
		return nil, err
	}
	hasAutoIncKeyword := hasSQLiteAutoIncrementKeyword(rawDDL)
	for _, col := range cols {
		isAutoInc := len(pkNames) == 1 &&
			col.IsPrimaryKey &&
			hasAutoIncKeyword &&
			strings.EqualFold(strings.TrimSpace(col.DataType), "INTEGER")
		spec.Columns = append(spec.Columns, driver.ExportColumnSpec{
			Name:          col.Name,
			Kind:          classifySQLiteColumnKind(col.DataType),
			IsGenerated:   col.GeneratedKind != "",
			AutoIncrement: isAutoInc,
		})
	}

	// 2. Foreign key parents via PRAGMA foreign_key_list (includes self-references for cycle detection).
	fkQuery := fmt.Sprintf("PRAGMA %s.foreign_key_list(%s)", QuoteIdent(db), QuoteIdent(actualName))
	fkRows, err := c.conn.QueryContext(ctx, fkQuery)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	var rawFKTables []string
	for fkRows.Next() {
		var id, seq int
		var refTable, fromCol string
		var toCol sql.NullString
		var onUpdate, onDelete, match string
		if err := fkRows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
			_ = fkRows.Close()
			return nil, classifySQLiteError(err)
		}
		if refTable != "" {
			rawFKTables = append(rawFKTables, refTable)
		}
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = fkRows.Close()

	fkSeen := make(map[string]bool)
	for _, refTable := range rawFKTables {
		resolved := refTable
		var canonical string
		if qerr := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT name FROM %s WHERE type = 'table' AND name = ? COLLATE NOCASE LIMIT 1`, master),
			refTable).Scan(&canonical); qerr == nil && canonical != "" {
			resolved = canonical
		}
		if !fkSeen[resolved] {
			fkSeen[resolved] = true
			spec.ForeignKeyParents = append(spec.ForeignKeyParents, resolved)
		}
	}
	sort.Strings(spec.ForeignKeyParents)

	// 3. Standalone indexes (sql IS NOT NULL excludes all SQLite autoindexes without relying on
	// LIKE '_' wildcards that would drop user-created indexes such as sqliteXautoindexY_...).
	idxRows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT sql
		FROM %s
		WHERE type = 'index'
		  AND tbl_name = ? COLLATE NOCASE
		  AND sql IS NOT NULL
		ORDER BY name`, master), actualName)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	for idxRows.Next() {
		var idxSQL string
		if err := idxRows.Scan(&idxSQL); err != nil {
			_ = idxRows.Close()
			return nil, classifySQLiteError(err)
		}
		trimmed := strings.TrimSpace(idxSQL)
		if trimmed != "" {
			spec.StandaloneIndexes = append(spec.StandaloneIndexes, strings.TrimRight(trimmed, ";")+";")
		}
	}
	if err := idxRows.Err(); err != nil {
		_ = idxRows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = idxRows.Close()

	// 4. Table triggers (emitted post-data so audit/side-effect triggers never double-fire on restore).
	trigRows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT sql
		FROM %s
		WHERE type = 'trigger'
		  AND tbl_name = ? COLLATE NOCASE
		  AND sql IS NOT NULL
		ORDER BY name`, master), actualName)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	for trigRows.Next() {
		var trigSQL string
		if err := trigRows.Scan(&trigSQL); err != nil {
			_ = trigRows.Close()
			return nil, classifySQLiteError(err)
		}
		trimmed := strings.TrimSpace(trigSQL)
		if trimmed != "" {
			spec.PostDataTriggers = append(spec.PostDataTriggers, strings.TrimRight(trimmed, ";")+";")
		}
	}
	if err := trigRows.Err(); err != nil {
		_ = trigRows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = trigRows.Close()

	// 5. Live sqlite_sequence value (only if sqlite_sequence exists and contains an entry for this table).
	var hasSeqTable int
	if err := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COUNT(*) FROM %s WHERE type = 'table' AND name = 'sqlite_sequence'`, master)).Scan(&hasSeqTable); err != nil {
		return nil, classifySQLiteError(err)
	}
	if hasSeqTable > 0 {
		var seqVal int64
		seqErr := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT seq FROM %s.sqlite_sequence WHERE name = ? COLLATE NOCASE LIMIT 1`, QuoteIdent(db)),
			actualName).Scan(&seqVal)
		if seqErr == nil {
			v := seqVal
			spec.SQLiteSeqValue = &v
		} else if !errors.Is(seqErr, sql.ErrNoRows) {
			return nil, classifySQLiteError(seqErr)
		}
	}

	return spec, nil
}

func isSQLiteVirtualTableDDL(ddl string) bool {
	fields := strings.Fields(strings.ToUpper(ddl))
	return len(fields) >= 3 && fields[0] == "CREATE" && fields[1] == "VIRTUAL" && fields[2] == "TABLE"
}

// hasSQLiteAutoIncrementKeyword reports whether ddl contains an unquoted AUTOINCREMENT keyword token.
func hasSQLiteAutoIncrementKeyword(ddl string) bool {
	n := len(ddl)
	for i := 0; i < n; {
		ch := ddl[i]
		if ch == '\'' || ch == '"' || ch == '`' {
			q := ch
			i++
			for i < n {
				if ddl[i] == q {
					if i+1 < n && ddl[i+1] == q {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if ch == '[' {
			i++
			for i < n && ddl[i] != ']' {
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if ch == '-' && i+1 < n && ddl[i+1] == '-' {
			i += 2
			for i < n && ddl[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < n && ddl[i+1] == '*' {
			i += 2
			for i+1 < n && !(ddl[i] == '*' && ddl[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		if isSQLiteIdentByte(ch) {
			start := i
			for i < n && isSQLiteIdentByte(ddl[i]) {
				i++
			}
			if strings.EqualFold(ddl[start:i], "AUTOINCREMENT") {
				return true
			}
			continue
		}
		i++
	}
	return false
}

func isSQLiteIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
