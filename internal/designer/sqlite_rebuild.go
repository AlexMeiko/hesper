package designer

import (
	"fmt"
	"strings"

	"hesper/internal/dto"
)

func isSQLiteAutoIndex(idx dto.DesignerIndex) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(idx.Name)), "sqlite_autoindex_") &&
		strings.TrimSpace(idx.RawCreateSQL) == ""
}

// buildSQLiteCreateTableSQL constructs a complete SQLite CREATE TABLE statement for tableName
// using draft's columns, primary key (inline for single INTEGER PRIMARY KEY [AUTOINCREMENT]),
// foreign keys, CHECK constraints, and WITHOUT ROWID / STRICT options.
func buildSQLiteCreateTableSQL(tableName string, draft dto.TableDesignSpec) string {
	pkCols := orderedPKColumns(draft.Columns)
	colByKey := make(map[string]dto.DesignerColumn, len(draft.Columns))
	for _, c := range draft.Columns {
		colByKey[identKey(dto.EngineSQLite, c.Name)] = c
	}

	inlinePKCol := ""
	inlinePKDesc := false
	if len(pkCols) == 1 && !draft.WithoutRowID {
		if c, ok := colByKey[identKey(dto.EngineSQLite, pkCols[0])]; ok {
			if strings.EqualFold(strings.TrimSpace(c.DataType), "INTEGER") {
				// Table-level PRIMARY KEY ("col" DESC) is a SQLite rowid alias, whereas
				// inline "col" INTEGER PRIMARY KEY DESC is NOT a rowid alias. Preserve exact form.
				if !(c.PrimaryKeyDesc && c.PrimaryKeyTableLevel) {
					inlinePKCol = c.Name
					inlinePKDesc = c.PrimaryKeyDesc
				}
			}
		}
	}

	var defs []string
	for _, col := range draft.Columns {
		var sb strings.Builder
		sb.WriteString("  ")
		sb.WriteString(quoteIdent(dto.EngineSQLite, col.Name))
		sb.WriteString(" ")
		sb.WriteString(col.DataType)

		if col.IsGenerated {
			sb.WriteString(" GENERATED ALWAYS AS (")
			sb.WriteString(col.GeneratedExpr)
			sb.WriteString(") ")
			if col.GeneratedStored {
				sb.WriteString("STORED")
			} else {
				sb.WriteString("VIRTUAL")
			}
			if !col.Nullable {
				sb.WriteString(" NOT NULL")
			}
			if col.Collation != "" {
				sb.WriteString(" COLLATE ")
				sb.WriteString(col.Collation)
			}
		} else {
			if inlinePKCol != "" && identEqual(dto.EngineSQLite, col.Name, inlinePKCol) {
				sb.WriteString(" PRIMARY KEY")
				if inlinePKDesc {
					sb.WriteString(" DESC")
				} else if col.AutoIncrement {
					sb.WriteString(" AUTOINCREMENT")
				}
			}
			isRowIDAliasTablePK := len(pkCols) == 1 && !draft.WithoutRowID &&
				strings.EqualFold(strings.TrimSpace(col.DataType), "INTEGER") &&
				col.PrimaryKey && col.PrimaryKeyDesc && col.PrimaryKeyTableLevel
			// Preserve NOT NULL when explicitly non-null, or for non-rowid-alias PK columns (composite / WITHOUT ROWID).
			if !col.Nullable || (col.PrimaryKey && inlinePKCol == "" && !isRowIDAliasTablePK) {
				sb.WriteString(" NOT NULL")
			}
			if def, ok := hasDefaultExpr(col); ok {
				sb.WriteString(" DEFAULT ")
				sb.WriteString(def)
			}
			if col.Collation != "" {
				sb.WriteString(" COLLATE ")
				sb.WriteString(col.Collation)
			}
		}
		defs = append(defs, sb.String())
	}

	if len(pkCols) > 0 && inlinePKCol == "" {
		pkParts := make([]string, len(pkCols))
		for i, pkCol := range pkCols {
			part := quoteIdent(dto.EngineSQLite, pkCol)
			if c, ok := colByKey[identKey(dto.EngineSQLite, pkCol)]; ok && c.PrimaryKeyDesc {
				part += " DESC"
			}
			pkParts[i] = part
		}
		defs = append(defs, fmt.Sprintf("  PRIMARY KEY (%s)", strings.Join(pkParts, ", ")))
	}
	for _, idx := range draft.Indexes {
		if !idx.IsPrimary && isSQLiteAutoIndex(idx) && len(idx.Columns) > 0 {
			defs = append(defs, fmt.Sprintf("  UNIQUE (%s)", joinQuotedCols(dto.EngineSQLite, idx.Columns)))
		}
	}
	for _, fk := range draft.ForeignKeys {
		defs = append(defs, "  "+buildForeignKeyClause(dto.EngineSQLite, "", fk))
	}
	for _, chk := range draft.Checks {
		defs = append(defs, "  "+buildCheckClause(dto.EngineSQLite, chk))
	}

	var tableOpts []string
	if draft.WithoutRowID {
		tableOpts = append(tableOpts, "WITHOUT ROWID")
	}
	if draft.Strict {
		tableOpts = append(tableOpts, "STRICT")
	}
	optSuffix := ""
	if len(tableOpts) > 0 {
		optSuffix = " " + strings.Join(tableOpts, ", ")
	}

	return fmt.Sprintf("CREATE TABLE \"main\".%s (\n%s\n)%s", quoteIdent(dto.EngineSQLite, tableName), strings.Join(defs, ",\n"), optSuffix)
}

// planSQLiteAlterTable decides between SQLite's native fast path (ALTER TABLE ADD COLUMN /
// RENAME COLUMN / RENAME TABLE / CREATE|DROP INDEX inside BEGIN IMMEDIATE) and the full
// SQLite 12-step safe table rebuild preserving data, standalone indexes, table triggers,
// dependent views (in topological order), and all INSTEAD OF triggers on those views.
func planSQLiteAlterTable(
	origTable string,
	orig *dto.TableDesignSpec,
	draft dto.TableDesignSpec,
	matches []columnMatch,
	renameMap map[string]string,
	built *BuiltPlan,
) {
	if orig.Comment != draft.Comment || sqliteColumnCommentChanged(matches) {
		built.Plan.Warnings = append(built.Plan.Warnings, "SQLite 不支持表注释或列注释，已忽略注释变更")
	}

	pkChanged, _, _ := primaryKeyChanged(dto.EngineSQLite, orig, draft, renameMap)
	fDiff := diffForeignKeys(dto.EngineSQLite, orig.ForeignKeys, draft.ForeignKeys, renameMap)
	cDiff := diffChecks(dto.EngineSQLite, orig.Checks, draft.Checks)
	iDiff := diffIndexes(dto.EngineSQLite, orig.Indexes, draft.Indexes, renameMap)
	droppedCols := droppedOriginalColumns(orig, matches)

	needsRebuild := sqliteNeedsTableRebuild(orig, draft, matches, pkChanged, fDiff, cDiff, iDiff, droppedCols)

	if !needsRebuild {
		planSQLiteNativeFastPath(origTable, orig, draft, matches, iDiff, built)
		return
	}

	planSQLiteTwelveStepRebuild(origTable, orig, draft, matches, renameMap, built)
}

func sqliteColumnCommentChanged(matches []columnMatch) bool {
	for _, cm := range matches {
		oldC := ""
		if cm.orig != nil {
			oldC = cm.orig.Comment
		}
		if strings.TrimSpace(oldC) != strings.TrimSpace(cm.draft.Comment) {
			return true
		}
	}
	return false
}

func sqliteNeedsTableRebuild(
	orig *dto.TableDesignSpec,
	draft dto.TableDesignSpec,
	matches []columnMatch,
	pkChanged bool,
	fDiff fkDiff,
	cDiff checkDiff,
	iDiff indexDiff,
	droppedCols []dto.DesignerColumn,
) bool {
	if orig.WithoutRowID != draft.WithoutRowID || orig.Strict != draft.Strict {
		return true
	}
	if pkChanged || len(fDiff.drop) > 0 || len(fDiff.add) > 0 || len(cDiff.drop) > 0 || len(cDiff.add) > 0 {
		return true
	}
	for _, idx := range iDiff.drop {
		if isSQLiteAutoIndex(idx) {
			return true
		}
	}
	for _, idx := range iDiff.create {
		if isSQLiteAutoIndex(idx) {
			return true
		}
	}
	if len(droppedCols) > 0 {
		return true
	}

	// Check column reordering and column attribute mutations.
	lastOrigIdx := -1
	seenNewCol := false
	for _, cm := range matches {
		if cm.orig == nil {
			seenNewCol = true
			if !sqliteColumnAllowedInNativeAdd(cm.draft) {
				return true
			}
			continue
		}
		// Inserting a new column before an existing column requires rebuild to preserve order.
		if seenNewCol {
			return true
		}
		if cm.origIdx < lastOrigIdx {
			return true
		}
		lastOrigIdx = cm.origIdx

		o := *cm.orig
		d := cm.draft
		if !strings.EqualFold(strings.TrimSpace(o.DataType), strings.TrimSpace(d.DataType)) ||
			o.Nullable != d.Nullable ||
			!defaultExprEqual(o.DefaultExpr, d.DefaultExpr) ||
			o.AutoIncrement != d.AutoIncrement ||
			o.PrimaryKeyDesc != d.PrimaryKeyDesc ||
			o.PrimaryKeyTableLevel != d.PrimaryKeyTableLevel ||
			!strings.EqualFold(o.Collation, d.Collation) {
			return true
		}
	}
	return false
}

// sqliteColumnAllowedInNativeAdd checks SQLite's strict ALTER TABLE ADD COLUMN restrictions:
// no PRIMARY KEY, no AUTOINCREMENT, no generated column, must be nullable or have a constant
// non-expression default (no CURRENT_TIME / CURRENT_DATE / CURRENT_TIMESTAMP / parenthesized expr).
func sqliteColumnAllowedInNativeAdd(col dto.DesignerColumn) bool {
	if col.PrimaryKey || col.AutoIncrement || col.IsGenerated {
		return false
	}
	def, hasDef := hasDefaultExpr(col)
	if !col.Nullable && !hasDef {
		return false
	}
	if hasDef {
		upper := strings.ToUpper(strings.TrimSpace(def))
		if upper == "CURRENT_TIME" || upper == "CURRENT_DATE" || upper == "CURRENT_TIMESTAMP" || strings.HasPrefix(upper, "(") {
			return false
		}
	}
	return true
}

func planSQLiteNativeFastPath(
	origTable string,
	orig *dto.TableDesignSpec,
	draft dto.TableDesignSpec,
	matches []columnMatch,
	iDiff indexDiff,
	built *BuiltPlan,
) {
	orderedRenames, renameCycleErr := scheduleColumnRenames(dto.EngineSQLite, matches)
	if renameCycleErr != "" {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, renameCycleErr)
		return
	}

	curTable := origTable
	addStep := func(title, sql string) {
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{Title: title, SQL: sql},
			Kind:    StepKindSQL,
			SQL:     sql,
			Targets: []string{curTable},
		})
	}

	// 1. Drop removed/modified standalone indexes before renames.
	for _, idx := range iDiff.drop {
		addStep(fmt.Sprintf("删除索引 %s", idx.Name), fmt.Sprintf(`DROP INDEX "main".%s`, quoteIdent(dto.EngineSQLite, idx.Name)))
	}

	// 2. Rename table if changed.
	if !identEqual(dto.EngineSQLite, origTable, draft.Table) {
		addStep(
			fmt.Sprintf("重命名表 %s -> %s", origTable, draft.Table),
			fmt.Sprintf(`ALTER TABLE "main".%s RENAME TO %s`, quoteIdent(dto.EngineSQLite, origTable), quoteIdent(dto.EngineSQLite, draft.Table)),
		)
		curTable = draft.Table
	}

	// 3. Rename renamed columns in safe topological order (B -> D before A -> B).
	for _, cm := range orderedRenames {
		addStep(
			fmt.Sprintf("重命名列 %s -> %s", cm.orig.Name, cm.draft.Name),
			fmt.Sprintf(`ALTER TABLE "main".%s RENAME COLUMN %s TO %s`, quoteIdent(dto.EngineSQLite, curTable), quoteIdent(dto.EngineSQLite, cm.orig.Name), quoteIdent(dto.EngineSQLite, cm.draft.Name)),
		)
	}

	// 4. Add simple appended columns.
	for _, cm := range matches {
		if cm.orig != nil {
			continue
		}
		d := cm.draft
		var sb strings.Builder
		sb.WriteString(`ALTER TABLE "main".`)
		sb.WriteString(quoteIdent(dto.EngineSQLite, curTable))
		sb.WriteString(" ADD COLUMN ")
		sb.WriteString(quoteIdent(dto.EngineSQLite, d.Name))
		sb.WriteString(" ")
		sb.WriteString(d.DataType)
		if !d.Nullable {
			sb.WriteString(" NOT NULL")
		}
		if def, ok := hasDefaultExpr(d); ok {
			sb.WriteString(" DEFAULT ")
			sb.WriteString(def)
		}
		if d.Collation != "" {
			sb.WriteString(" COLLATE ")
			sb.WriteString(d.Collation)
		}
		addStep(fmt.Sprintf("新增列 %s", d.Name), sb.String())
	}

	// 5. Create new/modified standalone indexes.
	for _, idx := range iDiff.create {
		addStep(fmt.Sprintf("创建索引 %s", idx.Name), buildCreateIndexSQL(dto.EngineSQLite, "", "", curTable, idx))
	}

	built.Plan.RequiresTableRebuild = false
	built.SQLiteRebuild = false
	built.Plan.PlanAtomicity = dto.AtomicityTransactional
}

func planSQLiteTwelveStepRebuild(
	origTable string,
	orig *dto.TableDesignSpec,
	draft dto.TableDesignSpec,
	matches []columnMatch,
	renameMap map[string]string,
	built *BuiltPlan,
) {
	newTable := draft.Table
	tableRenamed := !identEqual(dto.EngineSQLite, origTable, newTable)
	built.SQLiteOrigTable = origTable
	built.SQLiteNewTable = newTable
	built.SQLitePreserveAutoInc = hasSQLiteAutoIncColumn(orig.Columns) && hasSQLiteAutoIncColumn(draft.Columns)

	// Populate AffectedViews and AffectedTriggers so the UI clearly lists every dependent view
	// and EVERY INSTEAD OF / table trigger participating in the rebuild.
	affectedViews := make([]string, 0, len(orig.DependentViews))
	affectedTriggers := make([]string, 0, len(orig.Triggers))
	seenTrig := make(map[string]bool)
	for _, trg := range orig.Triggers {
		if trg.Name != "" && !seenTrig[strings.ToLower(trg.Name)] {
			seenTrig[strings.ToLower(trg.Name)] = true
			affectedTriggers = append(affectedTriggers, trg.Name)
		}
	}
	for _, v := range orig.DependentViews {
		affectedViews = append(affectedViews, v.Name)
		for _, trg := range v.InsteadOfTriggers {
			if trg.Name != "" && !seenTrig[strings.ToLower(trg.Name)] {
				seenTrig[strings.ToLower(trg.Name)] = true
				affectedTriggers = append(affectedTriggers, trg.Name)
			}
		}
	}
	built.Plan.AffectedViews = affectedViews
	built.Plan.AffectedTriggers = affectedTriggers
	built.Plan.RequiresTableRebuild = true
	built.SQLiteRebuild = true
	built.Plan.PlanAtomicity = dto.AtomicityTransactional

	// Safety guard: verbatim dependent views, table triggers, and surviving expression indexes
	// reference origTable by name. Block simultaneous table rename + rebuild cleanly when any exist,
	// advising the user to rename the table as a standalone native step first.
	hasSurvivingExprIndex := false
	for _, idx := range draft.Indexes {
		if !idx.IsPrimary && idx.IsExpression {
			hasSurvivingExprIndex = true
			break
		}
	}
	if tableRenamed && (len(orig.DependentViews) > 0 || len(orig.Triggers) > 0 || hasSurvivingExprIndex) {
		built.Plan.UnsupportedReasons = append(
			built.Plan.UnsupportedReasons,
			fmt.Sprintf("当前 SQLite 表 %s 存在关联触发器、依赖视图或表达式索引，不支持在重建表结构的同时重命名表；请先单独重命名表，再执行表结构修改", origTable),
		)
		return
	}

	// Verify verbatim definitions exist for all dependent views and triggers before building steps.
	for _, v := range orig.DependentViews {
		if strings.TrimSpace(v.Definition) == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, fmt.Sprintf("缺少依赖视图 %s 的原始 CREATE VIEW 定义，无法安全重建", v.Name))
			return
		}
		for _, trg := range v.InsteadOfTriggers {
			if strings.TrimSpace(trg.Definition) == "" {
				built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, fmt.Sprintf("缺少视图 %s 上 INSTEAD OF 触发器 %s 的原始定义，无法安全重建", v.Name, trg.Name))
				return
			}
		}
	}
	for _, trg := range orig.Triggers {
		if strings.TrimSpace(trg.Definition) == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, fmt.Sprintf("缺少表触发器 %s 的原始定义，无法安全重建", trg.Name))
			return
		}
	}

	// Check table triggers for UPDATE OF <cols> references to dropped or renamed columns so
	// verbatim trigger recreation cannot silently fail or invalidate triggers on rebuild.
	droppedCols := droppedOriginalColumns(orig, matches)
	droppedColKeys := make(map[string]bool, len(droppedCols))
	for _, oc := range droppedCols {
		droppedColKeys[asciiFoldSQLite(oc.Name)] = true
	}
	renamedColMap := make(map[string]string)
	for _, cm := range matches {
		if cm.orig != nil && !identEqual(dto.EngineSQLite, cm.orig.Name, cm.draft.Name) {
			renamedColMap[asciiFoldSQLite(cm.orig.Name)] = cm.draft.Name
		}
	}
	for _, trg := range orig.Triggers {
		updateOfCols, ok := extractSQLiteTriggerUpdateOfColumns(trg.Definition)
		if !ok {
			if len(droppedColKeys) > 0 || len(renamedColMap) > 0 {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("无法解析表触发器 %s 的定义头部，无法确认其是否引用已变更列；请先检查或移除该触发器后再重建表", trg.Name),
				)
				return
			}
			continue
		}
		for _, refCol := range updateOfCols {
			rk := asciiFoldSQLite(refCol)
			if droppedColKeys[rk] {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("表触发器 %s 的 UPDATE OF 子句引用了已删除列 %s，按原定义重建将导致触发器失效；请先修改或删除该触发器", trg.Name, refCol),
				)
				return
			}
			if newCol, renamed := renamedColMap[rk]; renamed {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("表触发器 %s 的 UPDATE OF 子句引用了已重命名列 %s -> %s，按原定义重建将导致触发器失效；请先更新或删除该触发器", trg.Name, refCol, newCol),
				)
				return
			}
		}
	}

	// Precompute standalone index recreation SQL BEFORE emitting steps so any unchanged index
	// whose RawCreateSQL cannot be safely table-name rewritten during a rename fails closed cleanly.
	origStandaloneByKey := make(map[string]dto.DesignerIndex)
	for _, oi := range orig.Indexes {
		if !oi.IsPrimary && !isSQLiteAutoIndex(oi) {
			origStandaloneByKey[identKey(dto.EngineSQLite, oi.Name)] = oi
		}
	}
	type plannedSQLiteIndex struct {
		name string
		sql  string
	}
	var plannedIndexes []plannedSQLiteIndex
	for _, idx := range draft.Indexes {
		if idx.IsPrimary || isSQLiteAutoIndex(idx) {
			continue
		}
		createIdxSQL := buildCreateIndexSQL(dto.EngineSQLite, "", "", newTable, idx)
		if !idx.IsExpression {
			origKey := identKey(dto.EngineSQLite, idx.OriginalName)
			if origKey == "" {
				origKey = identKey(dto.EngineSQLite, idx.Name)
			}
			if oi, ok := origStandaloneByKey[origKey]; ok && strings.TrimSpace(oi.RawCreateSQL) != "" {
				colRenamed := false
				for _, col := range oi.Columns {
					if _, renamed := renameMap[identKey(dto.EngineSQLite, col)]; renamed {
						colRenamed = true
						break
					}
				}
				same := !colRenamed &&
					identEqual(dto.EngineSQLite, oi.Name, idx.Name) &&
					oi.Unique == idx.Unique &&
					normalizeIndexMethod(dto.EngineSQLite, oi.Method) == normalizeIndexMethod(dto.EngineSQLite, idx.Method) &&
					strings.TrimSpace(oi.WhereClause) == strings.TrimSpace(idx.WhereClause) &&
					stringSliceEqual(dto.EngineSQLite, oi.Columns, idx.Columns)
				if same {
					if !tableRenamed {
						createIdxSQL = strings.TrimRight(strings.TrimSpace(oi.RawCreateSQL), ";")
					} else {
						rewritten, rwOK := rewriteSQLiteIndexTableName(oi.RawCreateSQL, origTable, newTable)
						if !rwOK {
							built.Plan.UnsupportedReasons = append(
								built.Plan.UnsupportedReasons,
								fmt.Sprintf("重命名表 %s -> %s 时无法安全重写索引 %s 的原始定义以保留排序规则与排序方向，请先单独重命名表再修改结构", origTable, newTable, oi.Name),
							)
							return
						}
						createIdxSQL = rewritten
					}
				}
			}
		}
		plannedIndexes = append(plannedIndexes, plannedSQLiteIndex{name: idx.Name, sql: createIdxSQL})
	}

	// Warn if columns are renamed or dropped while dependent views or triggers exist.
	hasColRenameOrDrop := len(droppedCols) > 0 || len(renamedColMap) > 0
	if hasColRenameOrDrop && (len(orig.DependentViews) > 0 || len(orig.Triggers) > 0) {
		built.Plan.Warnings = append(built.Plan.Warnings, "检测到重命名或删除列操作；重建后将按原定义恢复依赖视图与触发器，请确认其中未引用已变更的旧列名")
	}

	// Warn if a newly added NOT NULL column has no default (fails & rolls back atomically if table has rows).
	for _, cm := range matches {
		if cm.orig == nil && !cm.draft.IsGenerated && !cm.draft.Nullable {
			if _, ok := hasDefaultExpr(cm.draft); !ok {
				built.Plan.Warnings = append(built.Plan.Warnings, fmt.Sprintf("新增的非空列 %s 未设置默认值；若原表已有数据，数据迁移步骤将失败并自动回滚整个事务", cm.draft.Name))
			}
		}
	}

	built.Plan.Warnings = append(
		built.Plan.Warnings,
		"本次修改需执行 SQLite 安全重建表流程 (12 步标准重建)：事务外临时关闭外键检查并在结束后恢复原值，事务内完成删视图、建临时表、迁移数据、替换原表、重建索引/触发器/视图与 INSTEAD OF 触发器，并在 COMMIT 前执行 PRAGMA foreign_key_check 校验外键完整性",
	)

	tmpTable := chooseDeterministicTempTableName(origTable, newTable, orig, draft)

	addStep := func(title, sql string, notes ...string) {
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{
				Title: title,
				SQL:   sql,
				Notes: notes,
			},
			Kind:    StepKindSQL,
			SQL:     sql,
			Targets: []string{newTable},
		})
	}

	// Step A: Drop dependent views in REVERSE dependency order (dropping a view also drops its INSTEAD OF triggers).
	for i := len(orig.DependentViews) - 1; i >= 0; i-- {
		v := orig.DependentViews[i]
		var notes []string
		if len(v.InsteadOfTriggers) > 0 {
			trigNames := make([]string, len(v.InsteadOfTriggers))
			for j, t := range v.InsteadOfTriggers {
				trigNames[j] = t.Name
			}
			notes = append(notes, fmt.Sprintf("随视图暂删的 INSTEAD OF 触发器将在后续步骤原样重建: %s", strings.Join(trigNames, ", ")))
		}
		addStep(
			fmt.Sprintf("暂删依赖视图 %s", v.Name),
			fmt.Sprintf(`DROP VIEW IF EXISTS "main".%s`, quoteIdent(dto.EngineSQLite, v.Name)),
			notes...,
		)
	}

	// Step B: Create temporary table with the exact target schema (columns, PK, FKs, CHECKs, options).
	addStep(
		fmt.Sprintf("创建临时重建表 %s", tmpTable),
		buildSQLiteCreateTableSQL(tmpTable, draft),
	)

	// Step C: Copy surviving non-generated columns, mapping renamed columns via OriginalName.
	var dstCols, srcCols []string
	for _, cm := range matches {
		if cm.orig == nil || cm.draft.IsGenerated {
			continue
		}
		dstCols = append(dstCols, quoteIdent(dto.EngineSQLite, cm.draft.Name))
		srcCols = append(srcCols, quoteIdent(dto.EngineSQLite, cm.orig.Name))
	}
	if len(dstCols) > 0 {
		copySQL := fmt.Sprintf(
			`INSERT INTO "main".%s (%s) SELECT %s FROM "main".%s`,
			quoteIdent(dto.EngineSQLite, tmpTable),
			strings.Join(dstCols, ", "),
			strings.Join(srcCols, ", "),
			quoteIdent(dto.EngineSQLite, origTable),
		)
		addStep(fmt.Sprintf("迁移原表数据 (%d 列)", len(dstCols)), copySQL)
	} else {
		built.Plan.Warnings = append(built.Plan.Warnings, "新表未保留任何可迁移的原表非生成列，原表行数据不会被复制")
	}

	// Step D: Drop original table (also removes its standalone indexes and table triggers).
	addStep(
		fmt.Sprintf("删除原表 %s", origTable),
		fmt.Sprintf(`DROP TABLE "main".%s`, quoteIdent(dto.EngineSQLite, origTable)),
	)

	// Step E: Rename temporary table to final target table name.
	addStep(
		fmt.Sprintf("重命名临时表为 %s", newTable),
		fmt.Sprintf(`ALTER TABLE "main".%s RENAME TO %s`, quoteIdent(dto.EngineSQLite, tmpTable), quoteIdent(dto.EngineSQLite, newTable)),
	)

	// Step F: Recreate all non-primary standalone indexes (autoindex UNIQUE constraints are inline in CREATE TABLE).
	// Unchanged standalone indexes preserve verbatim RawCreateSQL (with ON <old> rewritten to ON <new> on rename)
	// so column collations (COLLATE NOCASE) and DESC sort orders survive intact.
	for _, pi := range plannedIndexes {
		addStep(
			fmt.Sprintf("重建索引 %s", pi.name),
			pi.sql,
		)
	}

	// Step G: Recreate table triggers verbatim.
	for _, trg := range orig.Triggers {
		addStep(
			fmt.Sprintf("重建表触发器 %s", trg.Name),
			strings.TrimSpace(trg.Definition),
		)
	}

	// Step H: Recreate ALL dependent views in topological creation order AND EVERY INSTEAD OF trigger attached to them!
	for _, v := range orig.DependentViews {
		addStep(
			fmt.Sprintf("重建依赖视图 %s", v.Name),
			strings.TrimSpace(v.Definition),
		)
		for _, trg := range v.InsteadOfTriggers {
			addStep(
				fmt.Sprintf("重建视图 INSTEAD OF 触发器 %s (视图 %s)", trg.Name, v.Name),
				strings.TrimSpace(trg.Definition),
			)
		}
	}

	// Step H2: Verify every recreated dependent view resolves cleanly against the rebuilt table
	// before COMMIT so renaming/dropping a column referenced by a view rolls back atomically!
	for _, v := range orig.DependentViews {
		checkSQL := fmt.Sprintf(`SELECT 1 FROM "main".%s WHERE 0`, quoteIdent(dto.EngineSQLite, v.Name))
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{
				Title: fmt.Sprintf("校验依赖视图定义 (%s)", v.Name),
				SQL:   checkSQL,
				Notes: []string{"提交前校验重建后的依赖视图可正常解析，若视图引用的列已变更或删除则立即回滚整个事务"},
			},
			Kind:      StepKindSQLiteViewCheck,
			SQL:       checkSQL,
			Targets:   []string{newTable, v.Name},
			CheckView: v.Name,
		})
	}

	// Step I: Run PRAGMA foreign_key_check before COMMIT; any returned violation row fails & rolls back entire tx.
	built.ExecSteps = append(built.ExecSteps, PlannedStep{
		Preview: dto.MigrationStepPreview{
			Title: fmt.Sprintf("校验外键完整性 (%s)", newTable),
			SQL:   `PRAGMA "main".foreign_key_check`,
			Notes: []string{"提交前校验全库外键完整性，若发现任何违例行立即回滚整个事务并保持原表与视图完整不变"},
		},
		Kind:       StepKindSQLiteFKCheck,
		SQL:        `PRAGMA "main".foreign_key_check`,
		Targets:    []string{newTable},
		CheckTable: newTable,
	})
}

func hasSQLiteAutoIncColumn(cols []dto.DesignerColumn) bool {
	for _, c := range cols {
		if c.AutoIncrement && c.PrimaryKey && !c.PrimaryKeyDesc {
			return true
		}
	}
	return false
}

func chooseDeterministicTempTableName(origTable, newTable string, orig *dto.TableDesignSpec, draft dto.TableDesignSpec) string {
	used := map[string]bool{
		strings.ToLower(origTable): true,
		strings.ToLower(newTable):  true,
	}
	for _, v := range orig.DependentViews {
		used[strings.ToLower(v.Name)] = true
		for _, t := range v.InsteadOfTriggers {
			used[strings.ToLower(t.Name)] = true
		}
	}
	for _, t := range orig.Triggers {
		used[strings.ToLower(t.Name)] = true
	}
	for _, idx := range orig.Indexes {
		used[strings.ToLower(idx.Name)] = true
	}
	for _, idx := range draft.Indexes {
		used[strings.ToLower(idx.Name)] = true
	}

	base := "__hesper_rebuild_" + origTable
	if !used[strings.ToLower(base)] {
		return base
	}
	for n := 1; ; n++ {
		cand := fmt.Sprintf("%s_%d", base, n)
		if !used[strings.ToLower(cand)] {
			return cand
		}
	}
}

type sqliteTokKind int

const (
	sqTokWord sqliteTokKind = iota
	sqTokIdent
	sqTokString
	sqTokSymbol
)

type sqliteToken struct {
	kind  sqliteTokKind
	raw   string
	val   string
	start int
	end   int
}

func asciiFoldSQLite(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			sb.WriteByte(ch + ('a' - 'A'))
		} else {
			sb.WriteByte(ch)
		}
	}
	return sb.String()
}

func sqliteIdentEqualASCII(a, b string) bool {
	return asciiFoldSQLite(a) == asciiFoldSQLite(b)
}

func isSQLiteWordStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$' || b >= 0x80
}

func isSQLiteWordPart(b byte) bool {
	return isSQLiteWordStart(b) || (b >= '0' && b <= '9')
}

func tokenizeSQLiteSQL(sql string) ([]sqliteToken, bool) {
	var toks []sqliteToken
	n := len(sql)
	i := 0
	for i < n {
		ch := sql[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' || ch == '\v' {
			i++
			continue
		}
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			continue
		}
		if ch == '"' || ch == '`' || ch == '\'' {
			q := ch
			start := i
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				if sql[i] == q {
					if i+1 < n && sql[i+1] == q {
						sb.WriteByte(q)
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				sb.WriteByte(sql[i])
				i++
			}
			if !closed {
				return nil, false
			}
			kind := sqTokIdent
			if q == '\'' {
				kind = sqTokString
			}
			toks = append(toks, sqliteToken{kind: kind, raw: sql[start:i], val: sb.String(), start: start, end: i})
			continue
		}
		if ch == '[' {
			start := i
			i++
			endIdx := strings.IndexByte(sql[i:], ']')
			if endIdx < 0 {
				return nil, false
			}
			val := sql[i : i+endIdx]
			i = i + endIdx + 1
			toks = append(toks, sqliteToken{kind: sqTokIdent, raw: sql[start:i], val: val, start: start, end: i})
			continue
		}
		if isSQLiteWordStart(ch) {
			start := i
			i++
			for i < n && isSQLiteWordPart(sql[i]) {
				i++
			}
			raw := sql[start:i]
			toks = append(toks, sqliteToken{kind: sqTokWord, raw: raw, val: raw, start: start, end: i})
			continue
		}
		toks = append(toks, sqliteToken{kind: sqTokSymbol, raw: sql[i : i+1], val: sql[i : i+1], start: i, end: i + 1})
		i++
	}
	return toks, true
}

func isSQLiteKeyword(tok sqliteToken, kw string) bool {
	return tok.kind == sqTokWord && strings.EqualFold(tok.val, kw)
}

func isSQLiteIdentTok(tok sqliteToken) bool {
	return tok.kind == sqTokWord || tok.kind == sqTokIdent
}

// rewriteSQLiteIndexTableName rewrites ONLY the target table identifier in a SQLite
// CREATE [UNIQUE] INDEX [IF NOT EXISTS] [schema.]<idx> ON <origTable> (...) statement,
// preserving collations (COLLATE NOCASE), sort orders (DESC), and WHERE clauses verbatim.
func rewriteSQLiteIndexTableName(rawSQL, origTable, newTable string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawSQL), ";")
	toks, ok := tokenizeSQLiteSQL(trimmed)
	if !ok || len(toks) < 6 {
		return "", false
	}
	i := 0
	if !isSQLiteKeyword(toks[i], "CREATE") {
		return "", false
	}
	i++
	if i < len(toks) && isSQLiteKeyword(toks[i], "UNIQUE") {
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "INDEX") {
		return "", false
	}
	i++
	if i+2 < len(toks) && isSQLiteKeyword(toks[i], "IF") && isSQLiteKeyword(toks[i+1], "NOT") && isSQLiteKeyword(toks[i+2], "EXISTS") {
		i += 3
	}
	if i >= len(toks) || !isSQLiteIdentTok(toks[i]) {
		return "", false
	}
	i++
	if i+1 < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "." {
		i++
		if i >= len(toks) || !isSQLiteIdentTok(toks[i]) {
			return "", false
		}
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "ON") {
		return "", false
	}
	i++
	if i+1 >= len(toks) || !isSQLiteIdentTok(toks[i]) {
		return "", false
	}
	tblTok := toks[i]
	if toks[i+1].kind != sqTokSymbol || toks[i+1].raw != "(" {
		return "", false
	}
	if !sqliteIdentEqualASCII(tblTok.val, origTable) {
		return "", false
	}
	return trimmed[:tblTok.start] + quoteIdent(dto.EngineSQLite, newTable) + trimmed[tblTok.end:], true
}

// extractSQLiteTriggerUpdateOfColumns parses a SQLite CREATE TRIGGER header and returns
// every column listed in `UPDATE OF col1, col2, ...` (or nil if the trigger is INSERT,
// DELETE, or unconditional UPDATE). Returns ok=false if the header cannot be recognized.
func extractSQLiteTriggerUpdateOfColumns(def string) ([]string, bool) {
	toks, ok := tokenizeSQLiteSQL(def)
	if !ok || len(toks) < 6 {
		return nil, false
	}
	i := 0
	if !isSQLiteKeyword(toks[i], "CREATE") {
		return nil, false
	}
	i++
	if i < len(toks) && (isSQLiteKeyword(toks[i], "TEMP") || isSQLiteKeyword(toks[i], "TEMPORARY")) {
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "TRIGGER") {
		return nil, false
	}
	i++
	if i+2 < len(toks) && isSQLiteKeyword(toks[i], "IF") && isSQLiteKeyword(toks[i+1], "NOT") && isSQLiteKeyword(toks[i+2], "EXISTS") {
		i += 3
	}
	if i >= len(toks) || !isSQLiteIdentTok(toks[i]) {
		return nil, false
	}
	i++
	if i+1 < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "." {
		i++
		if i >= len(toks) || !isSQLiteIdentTok(toks[i]) {
			return nil, false
		}
		i++
	}
	// Optional timing: BEFORE | AFTER | INSTEAD OF
	if i < len(toks) && (isSQLiteKeyword(toks[i], "BEFORE") || isSQLiteKeyword(toks[i], "AFTER")) {
		i++
	} else if i+1 < len(toks) && isSQLiteKeyword(toks[i], "INSTEAD") && isSQLiteKeyword(toks[i+1], "OF") {
		i += 2
	}
	if i >= len(toks) {
		return nil, false
	}
	var cols []string
	switch {
	case isSQLiteKeyword(toks[i], "INSERT"), isSQLiteKeyword(toks[i], "DELETE"):
		i++
	case isSQLiteKeyword(toks[i], "UPDATE"):
		i++
		if i < len(toks) && isSQLiteKeyword(toks[i], "OF") {
			i++
			for {
				if i >= len(toks) || !isSQLiteIdentTok(toks[i]) {
					return nil, false
				}
				cols = append(cols, toks[i].val)
				i++
				if i < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "," {
					i++
					continue
				}
				break
			}
		}
	default:
		return nil, false
	}
	if i+1 >= len(toks) || !isSQLiteKeyword(toks[i], "ON") || !isSQLiteIdentTok(toks[i+1]) {
		return nil, false
	}
	return cols, true
}
