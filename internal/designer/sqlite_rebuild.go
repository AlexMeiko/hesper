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
			// On regular SQLite rowid tables (!Strict && !WithoutRowID), non-rowid-alias PK columns
			// can legitimately contain NULLs (e.g. composite PRIMARY KEY (a, b) with existing (NULL, 'b') rows);
			// only force NOT NULL when explicitly non-null or on WITHOUT ROWID / STRICT tables.
			isRowIDAliasTablePK := len(pkCols) == 1 && !draft.WithoutRowID &&
				strings.EqualFold(strings.TrimSpace(col.DataType), "INTEGER") &&
				col.PrimaryKey && col.PrimaryKeyDesc && col.PrimaryKeyTableLevel
			forcePKNotNull := col.PrimaryKey && inlinePKCol == "" && !isRowIDAliasTablePK && (draft.WithoutRowID || draft.Strict)
			if !col.Nullable || forcePKNotNull {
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
		autoIncSuffix := ""
		if len(pkCols) == 1 && !draft.WithoutRowID {
			if c, ok := colByKey[identKey(dto.EngineSQLite, pkCols[0])]; ok && c.AutoIncrement {
				autoIncSuffix = " AUTOINCREMENT"
			}
		}
		defs = append(defs, fmt.Sprintf("  PRIMARY KEY (%s%s)", strings.Join(pkParts, ", "), autoIncSuffix))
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

	colIDMap := buildColumnIdentityMap(dto.EngineSQLite, orig, matches)
	pkChanged, _, _ := primaryKeyChanged(dto.EngineSQLite, orig, draft, renameMap, colIDMap)
	selfCtx := fkSelfRefContext{schema: "", origTable: origTable, draftTable: draft.Table}
	fDiff := diffForeignKeys(dto.EngineSQLite, orig.ForeignKeys, draft.ForeignKeys, renameMap, colIDMap, selfCtx)
	cDiff := diffChecks(dto.EngineSQLite, orig.Checks, draft.Checks)
	iDiff := diffIndexes(dto.EngineSQLite, orig.Indexes, draft.Indexes, renameMap, colIDMap)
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

	// Validate INSTEAD OF trigger headers on dependent views upfront so we can run zero-side-effect
	// EXPLAIN compilation checks for every recreated INSTEAD OF trigger before COMMIT.
	type parsedViewTrigger struct {
		viewName     string
		triggerName  string
		event        string
		updateOfCols []string
	}
	var parsedInsteadOfTriggers []parsedViewTrigger
	for _, v := range orig.DependentViews {
		for _, trg := range v.InsteadOfTriggers {
			ev, updCols, ok := parseSQLiteTriggerHeader(trg.Definition)
			if !ok {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("无法解析依赖视图 %s 上 INSTEAD OF 触发器 %s 的事件类型，无法在提交前校验触发器有效性", v.Name, trg.Name),
				)
				return
			}
			parsedInsteadOfTriggers = append(parsedInsteadOfTriggers, parsedViewTrigger{
				viewName:     v.Name,
				triggerName:  trg.Name,
				event:        ev,
				updateOfCols: updCols,
			})
		}
	}

	// Check table triggers' UPDATE OF <cols> column resolution bindings between orig and draft:
	// block whenever a referenced column is dropped, renamed, rebound to a different column,
	// or newly bound (activating a previously unresolved UPDATE OF column).
	droppedCols := droppedOriginalColumns(orig, matches)
	droppedColKeys := make(map[string]bool, len(droppedCols))
	for _, oc := range droppedCols {
		droppedColKeys[asciiFoldSQLite(oc.Name)] = true
	}
	origColIdxByKey := make(map[string]int, len(orig.Columns))
	for i, oc := range orig.Columns {
		origColIdxByKey[asciiFoldSQLite(oc.Name)] = i
	}
	draftMatchByKey := make(map[string]columnMatch, len(matches))
	renamedColMap := make(map[string]string)
	for _, cm := range matches {
		draftMatchByKey[asciiFoldSQLite(cm.draft.Name)] = cm
		if cm.orig != nil && !identEqual(dto.EngineSQLite, cm.orig.Name, cm.draft.Name) {
			renamedColMap[asciiFoldSQLite(cm.orig.Name)] = cm.draft.Name
		}
	}
	hasAddedCol := false
	for _, cm := range matches {
		if cm.orig == nil {
			hasAddedCol = true
			break
		}
	}
	for _, trg := range orig.Triggers {
		_, updateOfCols, ok := parseSQLiteTriggerHeader(trg.Definition)
		if !ok {
			if len(droppedColKeys) > 0 || len(renamedColMap) > 0 || hasAddedCol {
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
			origIdx, existedInOrig := origColIdxByKey[rk]
			draftCM, existsInDraft := draftMatchByKey[rk]
			if existedInOrig {
				if existsInDraft && draftCM.origIdx == origIdx {
					continue // same physical column kept exact same name -> binding unchanged!
				}
				if droppedColKeys[rk] {
					built.Plan.UnsupportedReasons = append(
						built.Plan.UnsupportedReasons,
						fmt.Sprintf("表触发器 %s 的 UPDATE OF 子句引用了已删除列 %s，按原定义重建将导致触发器失效或重绑；请先修改或删除该触发器", trg.Name, refCol),
					)
					return
				}
				if newCol, renamed := renamedColMap[rk]; renamed {
					built.Plan.UnsupportedReasons = append(
						built.Plan.UnsupportedReasons,
						fmt.Sprintf("表触发器 %s 的 UPDATE OF 子句引用了已重命名列 %s -> %s，按原定义重建将导致触发器失效或重绑；请先更新或删除该触发器", trg.Name, refCol, newCol),
					)
					return
				}
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("表触发器 %s 的 UPDATE OF 列 %s 绑定关系在重建后发生变化；请先检查或修改该触发器", trg.Name, refCol),
				)
				return
			}
			// Previously unresolved UPDATE OF column: block if draft newly binds it (via added or renamed column)!
			if existsInDraft {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("表触发器 %s 的 UPDATE OF 子句原本未绑定列 %s，重建后将新绑定到该列并激活触发器；请先检查或删除该触发器", trg.Name, refCol),
				)
				return
			}
		}
	}

	// Check dependent views with INSTEAD OF triggers against column identity replacements
	// (e.g. dropping `note` and renaming `spare` -> `note`): a view selecting `note` or `SELECT *`
	// would keep the same column name after rebuild while silently rebinding its INSTEAD OF trigger
	// onto a different underlying source column!
	replacedColKeys := make(map[string]string)
	for origIdx, oc := range orig.Columns {
		okKey := asciiFoldSQLite(oc.Name)
		if draftCM, existsInDraft := draftMatchByKey[okKey]; existsInDraft && draftCM.origIdx != origIdx {
			replacedColKeys[okKey] = oc.Name
		}
	}
	if len(replacedColKeys) > 0 {
		for _, v := range orig.DependentViews {
			if len(v.InsteadOfTriggers) == 0 {
				continue
			}
			conflictCol, blocked := sqliteSQLReferencesReplacedColOrStar(v.Definition, replacedColKeys, true)
			if !blocked {
				for _, trg := range v.InsteadOfTriggers {
					if c, hit := sqliteSQLReferencesReplacedColOrStar(trg.Definition, replacedColKeys, false); hit {
						conflictCol = c
						blocked = true
						break
					}
				}
			}
			if blocked {
				reason := fmt.Sprintf("基表列被删除并由其他列顶替同名，依赖视图 %s (含 INSTEAD OF 触发器) 使用了 SELECT * 或引用了被替换列，重建将导致触发器静默绑定到新源列；请先调整视图或分步修改", v.Name)
				if conflictCol != "" && conflictCol != "*" {
					reason = fmt.Sprintf("基表列 %s 被删除并由其他列顶替同名，依赖视图 %s (含 INSTEAD OF 触发器) 引用了该列，重建将导致视图与触发器静默绑定到新源列；请先调整视图或分步修改", conflictCol, v.Name)
				}
				built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, reason)
				return
			}
		}
	}

	// Precompute standalone index recreation SQL BEFORE emitting steps so any index whose
	// RawCreateSQL carries extra semantics (COLLATE/DESC/WHERE) is rewritten cleanly across
	// table/column renames, expression indexes are validated against column identity mutations,
	// and unrewritable/mutated indexes fail closed cleanly.
	colIDMap := buildColumnIdentityMap(dto.EngineSQLite, orig, matches)
	mutatedColKeys := make(map[string]bool, len(droppedColKeys)+len(renamedColMap)+len(replacedColKeys))
	for k := range droppedColKeys {
		mutatedColKeys[k] = true
	}
	for k := range renamedColMap {
		mutatedColKeys[k] = true
	}
	for k := range replacedColKeys {
		mutatedColKeys[k] = true
	}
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
		if idx.IsExpression {
			rawSQL := strings.TrimSpace(idx.RawCreateSQL)
			if rawSQL == "" {
				origKey := identKey(dto.EngineSQLite, idx.OriginalName)
				if origKey == "" {
					origKey = identKey(dto.EngineSQLite, idx.Name)
				}
				if oi, ok := origStandaloneByKey[origKey]; ok {
					rawSQL = strings.TrimSpace(oi.RawCreateSQL)
				}
			}
			if rawSQL == "" {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("缺少表达式索引 %s 的原始定义，无法验证列绑定安全性，已阻止重建", idx.Name),
				)
				return
			}
			if !validateSQLiteExpressionIndexDDL(rawSQL, origTable, mutatedColKeys) {
				built.Plan.UnsupportedReasons = append(
					built.Plan.UnsupportedReasons,
					fmt.Sprintf("表达式索引 %s 的表达式或 WHERE 条件引用了已删除、重命名或被替换的列 (或无法安全解析)，已阻止重建；请先删除或更新该索引", idx.Name),
				)
				return
			}
			plannedIndexes = append(plannedIndexes, plannedSQLiteIndex{
				name: idx.Name,
				sql:  strings.TrimRight(rawSQL, ";"),
			})
			continue
		}
		createIdxSQL := buildCreateIndexSQL(dto.EngineSQLite, "", "", newTable, idx)
		origKey := identKey(dto.EngineSQLite, idx.OriginalName)
		if origKey == "" {
			origKey = identKey(dto.EngineSQLite, idx.Name)
		}
		if oi, ok := origStandaloneByKey[origKey]; ok && strings.TrimSpace(oi.RawCreateSQL) != "" {
			sameBase := identEqual(dto.EngineSQLite, oi.Name, idx.Name) &&
				oi.Unique == idx.Unique &&
				normalizeIndexMethod(dto.EngineSQLite, oi.Method) == normalizeIndexMethod(dto.EngineSQLite, idx.Method) &&
				strings.TrimSpace(oi.WhereClause) == strings.TrimSpace(idx.WhereClause) &&
				columnIdentitiesEqual(dto.EngineSQLite, colIDMap, oi.Columns, idx.Columns, renameMap)
			if sameBase {
				if !tableRenamed && len(renamedColMap) == 0 && len(droppedColKeys) == 0 {
					createIdxSQL = strings.TrimRight(strings.TrimSpace(oi.RawCreateSQL), ";")
				} else {
					rewritten, rwOK := rewriteSQLiteIndexDDL(oi.RawCreateSQL, origTable, newTable, tableRenamed, renamedColMap, droppedColKeys)
					if !rwOK {
						built.Plan.UnsupportedReasons = append(
							built.Plan.UnsupportedReasons,
							fmt.Sprintf("重建表并修改/删除/重命名列时无法安全重写索引 %s 的原始定义以保留排序规则、排序方向或 WHERE 过滤条件，请先调整该索引后再操作", oi.Name),
						)
						return
					}
					createIdxSQL = rewritten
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

	// Step H3: Compile-check every recreated INSTEAD OF trigger on dependent views via zero-side-effect
	// EXPLAIN DML before COMMIT so a trigger body referencing a renamed/dropped base table column
	// (or an INSTEAD OF UPDATE OF trigger whose column resolution binding changed) fails and rolls back
	// the entire transaction atomically!
	for _, pt := range parsedInsteadOfTriggers {
		qView := `"main".` + quoteIdent(dto.EngineSQLite, pt.viewName)
		previewSQL := ""
		notes := []string{"提交前以零副作用 EXPLAIN 编译校验重建后的视图 INSTEAD OF 触发器程序，若触发器体引用了已改名或删除的基表列则立即回滚整个事务"}
		switch pt.event {
		case "DELETE":
			previewSQL = fmt.Sprintf("EXPLAIN DELETE FROM %s WHERE 0", qView)
		case "UPDATE":
			if len(pt.updateOfCols) > 0 {
				previewSQL = fmt.Sprintf("-- 运行期动态探测: 比对视图 %s 重建前后列绑定并对已解析的 UPDATE OF (%s) 列执行 EXPLAIN UPDATE", pt.viewName, strings.Join(pt.updateOfCols, ", "))
			} else {
				previewSQL = fmt.Sprintf("-- 运行期动态探测: 读取重建后视图 %s 的有效列并执行 EXPLAIN UPDATE", pt.viewName)
			}
			notes = append(notes, "该步骤依赖重建后视图的实际列集合，运行期将动态生成具体 EXPLAIN UPDATE 语句并回显至执行报告")
		default: // INSERT
			previewSQL = fmt.Sprintf("-- 运行期动态探测: 读取重建后视图 %s 的有效列并执行 EXPLAIN INSERT", pt.viewName)
			notes = append(notes, "该步骤依赖重建后视图的实际列集合，运行期将动态生成具体 EXPLAIN INSERT 语句并回显至执行报告")
		}
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{
				Title: fmt.Sprintf("校验视图触发器程序 (%s / %s)", pt.triggerName, pt.viewName),
				SQL:   previewSQL,
				Notes: notes,
			},
			Kind:              StepKindSQLiteTriggerCheck,
			SQL:               previewSQL,
			Targets:           []string{newTable, pt.viewName, pt.triggerName},
			CheckView:         pt.viewName,
			CheckTrigger:      pt.triggerName,
			CheckTriggerEvent: pt.event,
			CheckTriggerCols:  pt.updateOfCols,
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
		if c.AutoIncrement && c.PrimaryKey && (!c.PrimaryKeyDesc || c.PrimaryKeyTableLevel) {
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

func isSQLiteNameTok(tok sqliteToken) bool {
	return tok.kind == sqTokWord || tok.kind == sqTokIdent || tok.kind == sqTokString
}

type sqlSpanReplace struct {
	start int
	end   int
	repl  string
}

// rewriteSQLiteIndexTableName rewrites ONLY the target table identifier in a SQLite
// CREATE [UNIQUE] INDEX [IF NOT EXISTS] [schema.]<idx> ON <origTable> (...) statement.
func rewriteSQLiteIndexTableName(rawSQL, origTable, newTable string) (string, bool) {
	return rewriteSQLiteIndexDDL(rawSQL, origTable, newTable, true, nil, nil)
}

// rewriteSQLiteIndexDDL rewrites the target table identifier (when tableRenamed) and any renamed
// plain indexed column identifiers in a SQLite CREATE [UNIQUE] INDEX ... ON <origTable> (...) [WHERE ...]
// statement while preserving COLLATE, ASC/DESC, and unaffected WHERE clauses verbatim.
// Accepts legacy single-quoted table names (e.g. ON 'items') and emits standard double-quoted identifiers.
// Returns ok=false if the index cannot be safely rewritten (expression item or WHERE referencing a renamed or dropped col).
func rewriteSQLiteIndexDDL(rawSQL, origTable, newTable string, tableRenamed bool, colRenameMap map[string]string, droppedColKeys map[string]bool) (string, bool) {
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
	if i >= len(toks) || !isSQLiteNameTok(toks[i]) {
		return "", false
	}
	i++
	if i+1 < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "." {
		i++
		if i >= len(toks) || !isSQLiteNameTok(toks[i]) {
			return "", false
		}
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "ON") {
		return "", false
	}
	i++
	if i+1 >= len(toks) || !isSQLiteNameTok(toks[i]) {
		return "", false
	}
	tblTok := toks[i]
	if toks[i+1].kind != sqTokSymbol || toks[i+1].raw != "(" {
		return "", false
	}
	if !sqliteIdentEqualASCII(tblTok.val, origTable) {
		return "", false
	}

	var edits []sqlSpanReplace
	if tableRenamed {
		edits = append(edits, sqlSpanReplace{
			start: tblTok.start,
			end:   tblTok.end,
			repl:  quoteIdent(dto.EngineSQLite, newTable),
		})
	}

	// Find matching ')' for the index column list starting at toks[i+1].
	openParen := i + 1
	closeParen := -1
	depth := 0
	for k := openParen; k < len(toks); k++ {
		if toks[k].kind == sqTokSymbol && toks[k].raw == "(" {
			depth++
		} else if toks[k].kind == sqTokSymbol && toks[k].raw == ")" {
			depth--
			if depth == 0 {
				closeParen = k
				break
			}
		}
	}
	if closeParen <= openParen+1 {
		return "", false
	}

	// Parse comma-separated indexed-column items and rewrite renamed plain column names
	// while keeping COLLATE <name> and ASC/DESC intact.
	if len(colRenameMap) > 0 {
		itemStart := openParen + 1
		itemDepth := 0
		for k := openParen + 1; k <= closeParen; k++ {
			isSep := false
			if k == closeParen {
				isSep = true
			} else if toks[k].kind == sqTokSymbol && toks[k].raw == "(" {
				itemDepth++
			} else if toks[k].kind == sqTokSymbol && toks[k].raw == ")" {
				itemDepth--
			} else if itemDepth == 0 && toks[k].kind == sqTokSymbol && toks[k].raw == "," {
				isSep = true
			}
			if !isSep {
				continue
			}
			item := toks[itemStart:k]
			itemStart = k + 1
			if len(item) == 0 {
				return "", false
			}
			// Match plain SQLite indexed-column syntax: <col-ident> [COLLATE <coll>] [ASC|DESC]
			if !isSQLiteIdentTok(item[0]) {
				return "", false
			}
			p := 1
			if p+1 < len(item) && isSQLiteKeyword(item[p], "COLLATE") && isSQLiteNameTok(item[p+1]) {
				p += 2
			}
			if p < len(item) && (isSQLiteKeyword(item[p], "ASC") || isSQLiteKeyword(item[p], "DESC")) {
				p++
			}
			if p != len(item) {
				// Expression index item (e.g. lower(col)) cannot be safely rewritten on column rename.
				return "", false
			}
			if newCol, renamed := colRenameMap[asciiFoldSQLite(item[0].val)]; renamed {
				edits = append(edits, sqlSpanReplace{
					start: item[0].start,
					end:   item[0].end,
					repl:  quoteIdent(dto.EngineSQLite, newCol),
				})
			}
		}
	}

	// Verify trailing WHERE clause (if any): fail closed if a renamed OR dropped original column
	// is referenced inside WHERE (preventing silent rebinding when an original column is dropped
	// and another column is renamed/added with the same name)!
	afterCols := toks[closeParen+1:]
	if len(afterCols) > 0 {
		if !isSQLiteKeyword(afterCols[0], "WHERE") {
			return "", false
		}
		if len(colRenameMap) > 0 || len(droppedColKeys) > 0 {
			for k := 1; k < len(afterCols); k++ {
				tok := afterCols[k]
				if !isSQLiteIdentTok(tok) {
					continue
				}
				// Skip function names like lower(...)
				if k+1 < len(afterCols) && afterCols[k+1].kind == sqTokSymbol && afterCols[k+1].raw == "(" {
					continue
				}
				ck := asciiFoldSQLite(tok.val)
				if _, renamed := colRenameMap[ck]; renamed || droppedColKeys[ck] {
					return "", false
				}
			}
		}
	}

	if len(edits) == 0 {
		return trimmed, true
	}
	// Apply span replacements from right to left so earlier byte offsets stay valid.
	for a := 0; a < len(edits); a++ {
		for b := a + 1; b < len(edits); b++ {
			if edits[b].start > edits[a].start {
				edits[a], edits[b] = edits[b], edits[a]
			}
		}
	}
	out := trimmed
	for _, ed := range edits {
		out = out[:ed.start] + ed.repl + out[ed.end:]
	}
	return out, true
}

// parseSQLiteTriggerHeader parses a SQLite CREATE TRIGGER header and returns its canonical event
// ("INSERT", "UPDATE", or "DELETE") and any columns listed in `UPDATE OF col1, col2, ...`.
func parseSQLiteTriggerHeader(def string) (event string, updateOfCols []string, ok bool) {
	toks, ok := tokenizeSQLiteSQL(def)
	if !ok || len(toks) < 6 {
		return "", nil, false
	}
	i := 0
	if !isSQLiteKeyword(toks[i], "CREATE") {
		return "", nil, false
	}
	i++
	if i < len(toks) && (isSQLiteKeyword(toks[i], "TEMP") || isSQLiteKeyword(toks[i], "TEMPORARY")) {
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "TRIGGER") {
		return "", nil, false
	}
	i++
	if i+2 < len(toks) && isSQLiteKeyword(toks[i], "IF") && isSQLiteKeyword(toks[i+1], "NOT") && isSQLiteKeyword(toks[i+2], "EXISTS") {
		i += 3
	}
	if i >= len(toks) || !isSQLiteNameTok(toks[i]) {
		return "", nil, false
	}
	i++
	if i+1 < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "." {
		i++
		if i >= len(toks) || !isSQLiteNameTok(toks[i]) {
			return "", nil, false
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
		return "", nil, false
	}
	switch {
	case isSQLiteKeyword(toks[i], "INSERT"):
		event = "INSERT"
		i++
	case isSQLiteKeyword(toks[i], "DELETE"):
		event = "DELETE"
		i++
	case isSQLiteKeyword(toks[i], "UPDATE"):
		event = "UPDATE"
		i++
		if i < len(toks) && isSQLiteKeyword(toks[i], "OF") {
			i++
			for {
				if i >= len(toks) || isSQLiteKeyword(toks[i], "ON") || !isSQLiteNameTok(toks[i]) {
					return "", nil, false
				}
				updateOfCols = append(updateOfCols, toks[i].val)
				i++
				if i < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "," {
					i++
					continue
				}
				break
			}
		}
	default:
		return "", nil, false
	}
	if i+1 >= len(toks) || !isSQLiteKeyword(toks[i], "ON") || !isSQLiteNameTok(toks[i+1]) {
		return "", nil, false
	}
	return event, updateOfCols, true
}

// sqliteSQLReferencesReplacedColOrStar checks whether a SQLite view or trigger definition
// references any column in replacedColKeys (or contains SELECT * when checkStar is true).
// Returns ("", true) if the SQL cannot be tokenized safely (fail closed).
func sqliteSQLReferencesReplacedColOrStar(sqlDef string, replacedColKeys map[string]string, checkStar bool) (string, bool) {
	toks, ok := tokenizeSQLiteSQL(sqlDef)
	if !ok {
		return "", true
	}
	for i, tok := range toks {
		if checkStar && tok.kind == sqTokSymbol && tok.raw == "*" {
			// Distinguish SELECT * / tbl.* from multiplication exprs conservatively (in SQLite view definitions,
			// any '*' is treated safely as potential wildcard unless clearly preceded by number/closing paren?
			// Actually fail-closed on '*' right after SELECT, DISTINCT, ALL, ',', or '.'!)
			if i > 0 {
				prev := toks[i-1]
				if (prev.kind == sqTokSymbol && (prev.raw == "," || prev.raw == ".")) ||
					isSQLiteKeyword(prev, "SELECT") || isSQLiteKeyword(prev, "DISTINCT") || isSQLiteKeyword(prev, "ALL") {
					return "*", true
				}
			}
		}
		if !isSQLiteIdentTok(tok) {
			continue
		}
		// Skip function calls like lower(...)
		if i+1 < len(toks) && toks[i+1].kind == sqTokSymbol && toks[i+1].raw == "(" {
			continue
		}
		// Skip COLLATE <collation_name>
		if i > 0 && isSQLiteKeyword(toks[i-1], "COLLATE") {
			continue
		}
		if origName, hit := replacedColKeys[asciiFoldSQLite(tok.val)]; hit {
			return origName, true
		}
	}
	return "", false
}

// validateSQLiteExpressionIndexDDL validates that a SQLite expression index RawCreateSQL matches
// origTable and that neither its indexed expressions nor its WHERE predicate reference any column
// in mutatedColKeys (dropped, renamed, or replaced original columns).
func validateSQLiteExpressionIndexDDL(rawSQL, origTable string, mutatedColKeys map[string]bool) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(rawSQL), ";")
	toks, ok := tokenizeSQLiteSQL(trimmed)
	if !ok || len(toks) < 6 {
		return false
	}
	i := 0
	if !isSQLiteKeyword(toks[i], "CREATE") {
		return false
	}
	i++
	if i < len(toks) && isSQLiteKeyword(toks[i], "UNIQUE") {
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "INDEX") {
		return false
	}
	i++
	if i+2 < len(toks) && isSQLiteKeyword(toks[i], "IF") && isSQLiteKeyword(toks[i+1], "NOT") && isSQLiteKeyword(toks[i+2], "EXISTS") {
		i += 3
	}
	if i >= len(toks) || !isSQLiteNameTok(toks[i]) {
		return false
	}
	i++
	if i+1 < len(toks) && toks[i].kind == sqTokSymbol && toks[i].raw == "." {
		i++
		if i >= len(toks) || !isSQLiteNameTok(toks[i]) {
			return false
		}
		i++
	}
	if i >= len(toks) || !isSQLiteKeyword(toks[i], "ON") {
		return false
	}
	i++
	if i+1 >= len(toks) || !isSQLiteNameTok(toks[i]) {
		return false
	}
	if !sqliteIdentEqualASCII(toks[i].val, origTable) {
		return false
	}
	if toks[i+1].kind != sqTokSymbol || toks[i+1].raw != "(" {
		return false
	}
	openParen := i + 1
	closeParen := -1
	depth := 0
	for k := openParen; k < len(toks); k++ {
		if toks[k].kind == sqTokSymbol && toks[k].raw == "(" {
			depth++
		} else if toks[k].kind == sqTokSymbol && toks[k].raw == ")" {
			depth--
			if depth == 0 {
				closeParen = k
				break
			}
		}
	}
	if closeParen <= openParen+1 {
		return false
	}
	afterCols := toks[closeParen+1:]
	if len(afterCols) > 0 && !isSQLiteKeyword(afterCols[0], "WHERE") {
		return false
	}
	if len(mutatedColKeys) == 0 {
		return true
	}
	checkSlice := func(slice []sqliteToken) bool {
		for k, tok := range slice {
			if !isSQLiteIdentTok(tok) {
				continue
			}
			// Skip function names like lower(...)
			if k+1 < len(slice) && slice[k+1].kind == sqTokSymbol && slice[k+1].raw == "(" {
				continue
			}
			// Skip COLLATE <collation_name>
			if k > 0 && isSQLiteKeyword(slice[k-1], "COLLATE") {
				continue
			}
			if mutatedColKeys[asciiFoldSQLite(tok.val)] {
				return false
			}
		}
		return true
	}
	if !checkSlice(toks[openParen+1 : closeParen]) {
		return false
	}
	if len(afterCols) > 1 && !checkSlice(afterCols[1:]) {
		return false
	}
	return true
}
