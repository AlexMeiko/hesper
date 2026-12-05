package schemadiff

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"hesper/internal/designer"
	"hesper/internal/dto"
)

// UnsupportedTable records a table that could not be inspected into a full TableDesignSpec
// (for example, an unsupported object type or driver ErrUnsupported) so comparison can classify
// it cleanly as "unsupported" without aborting the rest of the schema diff.
type UnsupportedTable struct {
	TableName string
	Side      string // "source" | "target" | "both"
	Reasons   []string
}

// CompareInput supplies inspected source and target table metadata for a pure, read-only diff.
type CompareInput struct {
	SourceEngine   dto.EngineType
	TargetEngine   dto.EngineType
	SourceLabel    string
	TargetLabel    string
	SourceDatabase string
	SourceSchema   string
	TargetDatabase string
	TargetSchema   string
	SourceTables   []*dto.TableDesignSpec
	TargetTables   []*dto.TableDesignSpec
	Unsupported    []UnsupportedTable
	SinglePairMode bool
	TargetSnapshot dto.OperationTargetSnapshot
	TargetReadOnly bool
}

// AreEnginesCompatible reports whether target DDL sync preview can be generated from source.
// Identical engines are always compatible; MySQL and MariaDB are treated as mutually compatible
// and emit DDL targeting TargetEngine's exact dialect.
func AreEnginesCompatible(src, dst dto.EngineType) bool {
	if src == "" || dst == "" {
		return false
	}
	if src == dst {
		return true
	}
	return (src == dto.EngineMySQL && dst == dto.EngineMariaDB) ||
		(src == dto.EngineMariaDB && dst == dto.EngineMySQL)
}

// Compare executes a deterministic, 100% read-only structural comparison between SourceTables and
// TargetTables, classifying every table and generating preview-only Sync SQL via designer.BuildPlan
// whenever SourceEngine and TargetEngine are dialect-compatible.
func Compare(in CompareInput) *dto.SchemaDiffResult {
	sameEngine := AreEnginesCompatible(in.SourceEngine, in.TargetEngine)
	res := &dto.SchemaDiffResult{
		SourceEngine:   in.SourceEngine,
		TargetEngine:   in.TargetEngine,
		SourceLabel:    in.SourceLabel,
		TargetLabel:    in.TargetLabel,
		SourceDatabase: in.SourceDatabase,
		SourceSchema:   in.SourceSchema,
		TargetDatabase: in.TargetDatabase,
		TargetSchema:   in.TargetSchema,
		SameEngine:     sameEngine,
		Tables:         make([]dto.TableDiffItem, 0),
	}

	if !sameEngine {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"跨引擎对比 (%s -> %s) 仅展示结构差异，不自动生成同步 DDL 脚本；仅同方言目标 (含 MySQL 与 MariaDB 互容) 支持自动生成同步 DDL 预览",
			engineDisplayName(in.SourceEngine),
			engineDisplayName(in.TargetEngine),
		))
	} else if in.SourceEngine != in.TargetEngine {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"源库 (%s) 与目标库 (%s) 属于兼容方言，已按目标方言生成同步 DDL 预览，执行前请留意字符集、排序规则及约束语法差异",
			engineDisplayName(in.SourceEngine),
			engineDisplayName(in.TargetEngine),
		))
	}

	if in.TargetReadOnly && sameEngine {
		res.Warnings = append(res.Warnings, "目标连接处于只读模式；以下同步 DDL 仅为只读预览，不会修改目标数据库")
	}

	if in.SinglePairMode {
		compareSinglePair(in, res)
		return res
	}

	compareSchemaTables(in, res)
	return res
}

func compareSinglePair(in CompareInput, res *dto.SchemaDiffResult) {
	var src, dst *dto.TableDesignSpec
	if len(in.SourceTables) > 0 {
		src = in.SourceTables[0]
	}
	if len(in.TargetTables) > 0 {
		dst = in.TargetTables[0]
	}

	var extraUnsupported []string
	for _, u := range in.Unsupported {
		extraUnsupported = append(extraUnsupported, formatUnsupportedWithSide(u.Side, u.Reasons)...)
	}

	srcName, dstName := "", ""
	if src != nil {
		srcName = src.Table
	}
	if dst != nil {
		dstName = dst.Table
	}
	displayName := dstName
	if srcName != "" && dstName != "" {
		if identMatchKey(in.SourceEngine, in.TargetEngine, srcName) == identMatchKey(in.SourceEngine, in.TargetEngine, dstName) {
			displayName = srcName
		} else {
			displayName = srcName + " -> " + dstName
		}
	} else if srcName != "" {
		displayName = srcName
	} else if len(in.Unsupported) > 0 {
		displayName = in.Unsupported[0].TableName
	}

	item := buildTableDiffItem(in, displayName, src, dst, extraUnsupported)
	res.Tables = append(res.Tables, item)
	tallySummary(&res.Summary, item.Status)

	if res.SameEngine {
		var sections []string
		switch item.Status {
		case dto.SchemaDiffStatusOnlyInSource:
			if src != nil {
				sqlText, warns, unsup := buildCreateSyncSQL(in, src)
				item.SyncSQL = sqlText
				item.SyncWarnings = appendUniqueStrings(item.SyncWarnings, warns...)
				if len(unsup) > 0 {
					item.UnsupportedReasons = appendUniqueStrings(item.UnsupportedReasons, unsup...)
				}
				if sqlText != "" {
					sections = append(sections, sqlText)
				}
			}
		case dto.SchemaDiffStatusModified:
			if src != nil && dst != nil {
				sqlText, rebuild, warns, unsup := buildAlterSyncSQL(in, src, dst)
				item.SyncSQL = sqlText
				item.RequiresRebuild = rebuild
				item.SyncWarnings = appendUniqueStrings(item.SyncWarnings, warns...)
				if len(unsup) > 0 {
					item.UnsupportedReasons = appendUniqueStrings(item.UnsupportedReasons, unsup...)
				}
				if sqlText != "" {
					sections = append(sections, sqlText)
				}
			}
		case dto.SchemaDiffStatusOnlyInTarget:
			if dst != nil {
				dropNote := buildDropCommentSQL(in.TargetEngine, in.TargetDatabase, in.TargetSchema, dst.Table)
				item.SyncSQL = dropNote
				item.SyncWarnings = appendUniqueStrings(item.SyncWarnings, "仅目标库存在的表默认以注释形式提示，不会自动生成可执行 DROP 语句")
				sections = append(sections, dropNote)
			}
		}
		res.Tables[0] = item
		res.SyncSQL = strings.Join(sections, "\n\n")
	}
}

func compareSchemaTables(in CompareInput, res *dto.SchemaDiffResult) {
	srcByKey := make(map[string]*dto.TableDesignSpec, len(in.SourceTables))
	dstByKey := make(map[string]*dto.TableDesignSpec, len(in.TargetTables))
	unsupByKey := make(map[string][]string)
	displayByKey := make(map[string]string)

	for _, s := range in.SourceTables {
		if s == nil {
			continue
		}
		k := identMatchKey(in.SourceEngine, in.TargetEngine, s.Table)
		srcByKey[k] = s
		if displayByKey[k] == "" {
			displayByKey[k] = s.Table
		}
	}
	for _, d := range in.TargetTables {
		if d == nil {
			continue
		}
		k := identMatchKey(in.SourceEngine, in.TargetEngine, d.Table)
		dstByKey[k] = d
		if displayByKey[k] == "" {
			displayByKey[k] = d.Table
		}
	}
	for _, u := range in.Unsupported {
		k := identMatchKey(in.SourceEngine, in.TargetEngine, u.TableName)
		unsupByKey[k] = appendUniqueStrings(unsupByKey[k], formatUnsupportedWithSide(u.Side, u.Reasons)...)
		if displayByKey[k] == "" {
			displayByKey[k] = u.TableName
		}
	}

	keys := make([]string, 0, len(displayByKey))
	for k := range displayByKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		li := strings.ToLower(displayByKey[keys[i]])
		lj := strings.ToLower(displayByKey[keys[j]])
		if li != lj {
			return li < lj
		}
		return displayByKey[keys[i]] < displayByKey[keys[j]]
	})

	itemIdxByKey := make(map[string]int, len(keys))
	var onlyInSourceSpecs []*dto.TableDesignSpec
	var modifiedKeys []string
	var onlyInTargetKeys []string
	var unsupportedKeys []string

	for _, k := range keys {
		src := srcByKey[k]
		dst := dstByKey[k]
		item := buildTableDiffItem(in, displayByKey[k], src, dst, unsupByKey[k])
		itemIdxByKey[k] = len(res.Tables)
		res.Tables = append(res.Tables, item)
		tallySummary(&res.Summary, item.Status)

		switch item.Status {
		case dto.SchemaDiffStatusOnlyInSource:
			if src != nil {
				onlyInSourceSpecs = append(onlyInSourceSpecs, src)
			}
		case dto.SchemaDiffStatusModified:
			modifiedKeys = append(modifiedKeys, k)
		case dto.SchemaDiffStatusOnlyInTarget:
			onlyInTargetKeys = append(onlyInTargetKeys, k)
		case dto.SchemaDiffStatusUnsupported:
			unsupportedKeys = append(unsupportedKeys, k)
		}
	}

	if !res.SameEngine {
		return
	}

	var sections []string

	// 1. CREATE TABLE for only_in_source tables in FK dependency order.
	if len(onlyInSourceSpecs) > 0 {
		srcScope := effectiveOwnerScope(in.SourceEngine, in.SourceDatabase, in.SourceSchema)
		orderedCreates, cyclic := topoSortCreateTables(in.TargetEngine, srcScope, onlyInSourceSpecs)
		if len(cyclic) > 0 {
			warn := fmt.Sprintf("检测到新增表之间存在循环外键依赖 (%s)，建表顺序已按名称排序；执行前可能需要分步添加外键", strings.Join(cyclic, ", "))
			res.Warnings = appendUniqueStrings(res.Warnings, warn)
		}
		var createBlocks []string
		for _, spec := range orderedCreates {
			k := identMatchKey(in.SourceEngine, in.TargetEngine, spec.Table)
			idx := itemIdxByKey[k]
			sqlText, warns, unsup := buildCreateSyncSQL(in, spec)
			res.Tables[idx].SyncSQL = sqlText
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, warns...)
			if len(unsup) > 0 {
				res.Tables[idx].UnsupportedReasons = appendUniqueStrings(res.Tables[idx].UnsupportedReasons, unsup...)
				res.Warnings = appendUniqueStrings(res.Warnings, fmt.Sprintf("表 %s 无法自动生成 CREATE 同步语句: %s", spec.Table, strings.Join(unsup, "; ")))
			}
			if sqlText != "" {
				createBlocks = append(createBlocks, sqlText)
			}
		}
		if len(createBlocks) > 0 {
			sections = append(sections, "-- ============================================================\n-- 1. 新增源库独有表 (按外键依赖顺序)\n-- ============================================================\n\n"+strings.Join(createBlocks, "\n\n"))
		}
	}

	// 2. ALTER TABLE / SQLite safe rebuild for modified tables.
	if len(modifiedKeys) > 0 {
		var alterBlocks []string
		for _, k := range modifiedKeys {
			idx := itemIdxByKey[k]
			src := srcByKey[k]
			dst := dstByKey[k]
			sqlText, rebuild, warns, unsup := buildAlterSyncSQL(in, src, dst)
			res.Tables[idx].SyncSQL = sqlText
			res.Tables[idx].RequiresRebuild = rebuild
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, warns...)
			if len(unsup) > 0 {
				res.Tables[idx].UnsupportedReasons = appendUniqueStrings(res.Tables[idx].UnsupportedReasons, unsup...)
				res.Warnings = appendUniqueStrings(res.Warnings, fmt.Sprintf("表 %s 无法自动生成 ALTER 同步语句: %s", res.Tables[idx].TableName, strings.Join(unsup, "; ")))
			}
			if sqlText != "" {
				alterBlocks = append(alterBlocks, sqlText)
			}
		}
		if len(alterBlocks) > 0 {
			sections = append(sections, "-- ============================================================\n-- 2. 修改存在结构差异的表\n-- ============================================================\n\n"+strings.Join(alterBlocks, "\n\n"))
		}
	}

	// 3. Commented DROP safety notes for only_in_target tables (NEVER auto-dropped silently).
	if len(onlyInTargetKeys) > 0 {
		var dropNotes []string
		for _, k := range onlyInTargetKeys {
			idx := itemIdxByKey[k]
			dst := dstByKey[k]
			if dst == nil {
				continue
			}
			note := buildDropCommentSQL(in.TargetEngine, in.TargetDatabase, in.TargetSchema, dst.Table)
			res.Tables[idx].SyncSQL = note
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, "仅目标库存在的表默认以注释形式提示，不会自动生成可执行 DROP 语句")
			dropNotes = append(dropNotes, note)
		}
		if len(dropNotes) > 0 {
			sections = append(sections, "-- ============================================================\n-- 3. 仅目标库存在的表 (安全提示: 默认注释，请人工确认后处理)\n-- ============================================================\n\n"+strings.Join(dropNotes, "\n\n"))
		}
	}

	// 4. Optional informational note for unsupported tables skipped from sync SQL.
	if len(unsupportedKeys) > 0 {
		var skipLines []string
		for _, k := range unsupportedKeys {
			idx := itemIdxByKey[k]
			item := res.Tables[idx]
			skipLines = append(skipLines, fmt.Sprintf("-- [已跳过不支持的表] %s: %s", sanitizeCommentInline(item.TableName), sanitizeCommentInline(strings.Join(item.UnsupportedReasons, "; "))))
		}
		if len(skipLines) > 0 {
			sections = append(sections, "-- ============================================================\n-- 4. 已跳过的不支持对象\n-- ============================================================\n\n"+strings.Join(skipLines, "\n"))
		}
	}

	res.SyncSQL = strings.Join(sections, "\n\n")
}

func buildTableDiffItem(
	in CompareInput,
	displayName string,
	src *dto.TableDesignSpec,
	dst *dto.TableDesignSpec,
	extraUnsupported []string,
) dto.TableDiffItem {
	item := dto.TableDiffItem{
		TableName: displayName,
	}
	if src != nil {
		item.SourceTable = src.Table
	}
	if dst != nil {
		item.TargetTable = dst.Table
	}

	var unsupportedReasons []string
	if len(extraUnsupported) > 0 {
		unsupportedReasons = appendUniqueStrings(unsupportedReasons, extraUnsupported...)
	}
	if src != nil && len(src.UnsupportedReasons) > 0 {
		unsupportedReasons = appendUniqueStrings(unsupportedReasons, formatUnsupportedWithSide("source", src.UnsupportedReasons)...)
	}
	if dst != nil && len(dst.UnsupportedReasons) > 0 {
		unsupportedReasons = appendUniqueStrings(unsupportedReasons, formatUnsupportedWithSide("target", dst.UnsupportedReasons)...)
	}

	if len(unsupportedReasons) > 0 {
		item.Status = dto.SchemaDiffStatusUnsupported
		item.UnsupportedReasons = unsupportedReasons
		// Still compute available structural diffs if both sides have column metadata for visibility.
		if src != nil && dst != nil && (len(src.Columns) > 0 || len(dst.Columns) > 0) {
			populateTableStructuralDiffs(in, src, dst, &item)
		}
		return item
	}

	if src != nil && dst == nil {
		item.Status = dto.SchemaDiffStatusOnlyInSource
		for _, col := range src.Columns {
			cp := cloneDesignerColumn(col)
			item.ColumnDiffs = append(item.ColumnDiffs, dto.ColumnDiff{
				Name:   col.Name,
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
		}
		return item
	}
	if src == nil && dst != nil {
		item.Status = dto.SchemaDiffStatusOnlyInTarget
		for _, col := range dst.Columns {
			cp := cloneDesignerColumn(col)
			item.ColumnDiffs = append(item.ColumnDiffs, dto.ColumnDiff{
				Name:   col.Name,
				Kind:   dto.SchemaDiffChangeRemoved,
				Target: &cp,
			})
		}
		return item
	}
	if src == nil && dst == nil {
		item.Status = dto.SchemaDiffStatusUnsupported
		item.UnsupportedReasons = []string{"缺少源表与目标表元数据"}
		return item
	}

	populateTableStructuralDiffs(in, src, dst, &item)
	if len(item.ColumnDiffs) == 0 &&
		len(item.IndexDiffs) == 0 &&
		len(item.FKDiffs) == 0 &&
		len(item.CheckDiffs) == 0 &&
		len(item.OptionDiffs) == 0 {
		item.Status = dto.SchemaDiffStatusIdentical
	} else {
		item.Status = dto.SchemaDiffStatusModified
	}
	return item
}

func populateTableStructuralDiffs(in CompareInput, src, dst *dto.TableDesignSpec, item *dto.TableDiffItem) {
	sameEngine := AreEnginesCompatible(in.SourceEngine, in.TargetEngine)
	srcScope := effectiveOwnerScope(in.SourceEngine, in.SourceDatabase, in.SourceSchema)
	dstScope := effectiveOwnerScope(in.TargetEngine, in.TargetDatabase, in.TargetSchema)
	item.ColumnDiffs = diffColumns(in.SourceEngine, in.TargetEngine, sameEngine, src.Columns, dst.Columns)
	item.IndexDiffs = diffIndexes(in.SourceEngine, in.TargetEngine, sameEngine, src.Indexes, dst.Indexes)
	item.FKDiffs = diffForeignKeys(in.SourceEngine, in.TargetEngine, srcScope, dstScope, src.ForeignKeys, dst.ForeignKeys)
	item.CheckDiffs = diffChecks(in.SourceEngine, in.TargetEngine, src.Checks, dst.Checks)
	item.OptionDiffs = diffOptions(in.SourceEngine, in.TargetEngine, sameEngine, src, dst)
}

func tallySummary(sum *dto.SchemaDiffSummary, status string) {
	sum.TotalTables++
	switch status {
	case dto.SchemaDiffStatusIdentical:
		sum.Identical++
	case dto.SchemaDiffStatusOnlyInSource:
		sum.OnlyInSource++
	case dto.SchemaDiffStatusOnlyInTarget:
		sum.OnlyInTarget++
	case dto.SchemaDiffStatusModified:
		sum.Modified++
	case dto.SchemaDiffStatusUnsupported:
		sum.Unsupported++
	}
}

func formatUnsupportedWithSide(side string, reasons []string) []string {
	prefix := ""
	switch side {
	case "source":
		prefix = "源表: "
	case "target":
		prefix = "目标表: "
	}
	out := make([]string, 0, len(reasons))
	for _, r := range reasons {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		if prefix != "" && !strings.HasPrefix(trimmed, prefix) {
			trimmed = prefix + trimmed
		}
		out = append(out, trimmed)
	}
	return out
}

// --- Column Diff ---

func diffColumns(
	srcEngine, dstEngine dto.EngineType,
	sameEngine bool,
	srcCols, dstCols []dto.DesignerColumn,
) []dto.ColumnDiff {
	dstByKey := make(map[string]dto.DesignerColumn, len(dstCols))
	for _, dc := range dstCols {
		dstByKey[identMatchKey(srcEngine, dstEngine, dc.Name)] = dc
	}

	matchedDst := make(map[string]bool, len(dstCols))
	var diffs []dto.ColumnDiff

	for _, sc := range srcCols {
		k := identMatchKey(srcEngine, dstEngine, sc.Name)
		dc, ok := dstByKey[k]
		if !ok {
			cp := cloneDesignerColumn(sc)
			diffs = append(diffs, dto.ColumnDiff{
				Name:   sc.Name,
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}
		matchedDst[k] = true
		changes := compareColumnFields(srcEngine, dstEngine, sameEngine, sc, dc)
		if len(changes) > 0 {
			scp := cloneDesignerColumn(sc)
			dcp := cloneDesignerColumn(dc)
			diffs = append(diffs, dto.ColumnDiff{
				Name:    sc.Name,
				Kind:    dto.SchemaDiffChangeModified,
				Source:  &scp,
				Target:  &dcp,
				Changes: changes,
			})
		}
	}

	for _, dc := range dstCols {
		k := identMatchKey(srcEngine, dstEngine, dc.Name)
		if matchedDst[k] {
			continue
		}
		cp := cloneDesignerColumn(dc)
		diffs = append(diffs, dto.ColumnDiff{
			Name:   dc.Name,
			Kind:   dto.SchemaDiffChangeRemoved,
			Target: &cp,
		})
	}
	return diffs
}

func compareColumnFields(
	srcEngine, dstEngine dto.EngineType,
	sameEngine bool,
	sc, dc dto.DesignerColumn,
) []dto.FieldChange {
	var changes []dto.FieldChange
	add := func(field, sVal, tVal string) {
		changes = append(changes, dto.FieldChange{
			Field:       field,
			SourceValue: sVal,
			TargetValue: tVal,
		})
	}

	// 1. DataType (quote-aware case-insensitive, whitespace normalized around punctuation).
	if normalizeSQLType(sc.DataType) != normalizeSQLType(dc.DataType) {
		add("dataType", strings.TrimSpace(sc.DataType), strings.TrimSpace(dc.DataType))
	}

	// 2. Nullable (respecting non-SQLite implicit NOT NULL on PK columns).
	sNull := effectiveColumnNullable(srcEngine, sc)
	tNull := effectiveColumnNullable(dstEngine, dc)
	if sNull != tNull {
		add("nullable", formatBool(sNull), formatBool(tNull))
	}

	// 3. PrimaryKey (flag, composite ordinal, and SQLite DESC).
	if !primaryKeyColumnEqual(srcEngine, dstEngine, sc, dc) {
		add("primaryKey", formatPKValue(sc), formatPKValue(dc))
	}

	// 4. AutoIncrement & IdentityKind.
	sID := effectiveIdentityKind(srcEngine, sc)
	tID := effectiveIdentityKind(dstEngine, dc)
	if sc.AutoIncrement != dc.AutoIncrement {
		add("autoIncrement", formatBool(sc.AutoIncrement), formatBool(dc.AutoIncrement))
	}
	if sID != tID {
		add("identityKind", sID, tID)
	}

	// 5. DefaultExpr (ignored when both sides are identity columns).
	if sID == "" || tID == "" {
		sDef := normalizeDefaultExpr(sc.DefaultExpr)
		tDef := normalizeDefaultExpr(dc.DefaultExpr)
		if sDef != tDef {
			add("defaultExpr", rawDefaultExpr(sc.DefaultExpr), rawDefaultExpr(dc.DefaultExpr))
		}
	}

	// 6. Generated column attributes.
	if sc.IsGenerated != dc.IsGenerated {
		add("isGenerated", formatBool(sc.IsGenerated), formatBool(dc.IsGenerated))
	} else if sc.IsGenerated {
		if normalizeSQLExpr(sc.GeneratedExpr) != normalizeSQLExpr(dc.GeneratedExpr) {
			add("generatedExpr", strings.TrimSpace(sc.GeneratedExpr), strings.TrimSpace(dc.GeneratedExpr))
		}
		if sc.GeneratedStored != dc.GeneratedStored {
			add("generatedStored", formatGeneratedStorage(sc.GeneratedStored), formatGeneratedStorage(dc.GeneratedStored))
		}
	}

	// 7. OnUpdateExpr (MySQL/MariaDB ON UPDATE CURRENT_TIMESTAMP etc.).
	if !strings.EqualFold(strings.TrimSpace(sc.OnUpdateExpr), strings.TrimSpace(dc.OnUpdateExpr)) {
		add("onUpdateExpr", strings.TrimSpace(sc.OnUpdateExpr), strings.TrimSpace(dc.OnUpdateExpr))
	}

	// 8. Comment (skip when SQLite cannot store column comments).
	if srcEngine != dto.EngineSQLite && dstEngine != dto.EngineSQLite {
		if strings.TrimSpace(sc.Comment) != strings.TrimSpace(dc.Comment) {
			add("comment", strings.TrimSpace(sc.Comment), strings.TrimSpace(dc.Comment))
		}
	}

	// 9. Charset & Collation (compare strictly in same-engine mode; in cross-engine only if both non-empty).
	sCharset := strings.TrimSpace(sc.Charset)
	tCharset := strings.TrimSpace(dc.Charset)
	if sameEngine || (sCharset != "" && tCharset != "") {
		if !strings.EqualFold(sCharset, tCharset) {
			add("charset", sCharset, tCharset)
		}
	}

	sColl := formatCollationValue(sc.CollationSchema, sc.Collation)
	tColl := formatCollationValue(dc.CollationSchema, dc.Collation)
	if sameEngine || (sColl != "" && tColl != "") {
		collEqual := strings.EqualFold(sColl, tColl)
		if sameEngine && dstEngine == dto.EnginePostgres {
			collEqual = sColl == tColl
		}
		if !collEqual {
			add("collation", sColl, tColl)
		}
	}

	return changes
}

func effectiveColumnNullable(engine dto.EngineType, col dto.DesignerColumn) bool {
	if engine != dto.EngineSQLite && col.PrimaryKey {
		return false
	}
	return col.Nullable
}

func primaryKeyColumnEqual(srcEngine, dstEngine dto.EngineType, sc, dc dto.DesignerColumn) bool {
	if sc.PrimaryKey != dc.PrimaryKey {
		return false
	}
	if !sc.PrimaryKey {
		return true
	}
	so := sc.PrimaryKeyOrdinal
	do := dc.PrimaryKeyOrdinal
	if so > 0 && do > 0 && so != do {
		return false
	}
	if srcEngine == dto.EngineSQLite && dstEngine == dto.EngineSQLite {
		if sc.PrimaryKeyDesc != dc.PrimaryKeyDesc {
			return false
		}
	}
	return true
}

func formatPKValue(c dto.DesignerColumn) string {
	if !c.PrimaryKey {
		return "false"
	}
	parts := []string{"true"}
	if c.PrimaryKeyOrdinal > 0 {
		parts = append(parts, fmt.Sprintf("#%d", c.PrimaryKeyOrdinal))
	}
	if c.PrimaryKeyDesc {
		parts = append(parts, "DESC")
	}
	return strings.Join(parts, " ")
}

func formatGeneratedStorage(stored bool) string {
	if stored {
		return "STORED"
	}
	return "VIRTUAL"
}

func formatCollationValue(schema, coll string) string {
	c := strings.TrimSpace(coll)
	if c == "" {
		return ""
	}
	s := strings.TrimSpace(schema)
	if s != "" {
		return s + "." + c
	}
	return c
}

// --- Index Diff ---

func diffIndexes(
	srcEngine, dstEngine dto.EngineType,
	sameEngine bool,
	srcIdxs, dstIdxs []dto.DesignerIndex,
) []dto.IndexDiff {
	var srcNamed, srcAuto []dto.DesignerIndex
	for _, idx := range srcIdxs {
		if idx.IsPrimary {
			continue
		}
		if isSQLiteAutoIndex(idx) {
			srcAuto = append(srcAuto, idx)
		} else {
			srcNamed = append(srcNamed, idx)
		}
	}

	var dstNamed, dstAuto []dto.DesignerIndex
	for _, idx := range dstIdxs {
		if idx.IsPrimary {
			continue
		}
		if isSQLiteAutoIndex(idx) {
			dstAuto = append(dstAuto, idx)
		} else {
			dstNamed = append(dstNamed, idx)
		}
	}

	var diffs []dto.IndexDiff

	// 1. Named indexes matched by identifier key.
	dstByKey := make(map[string]dto.DesignerIndex, len(dstNamed))
	for _, di := range dstNamed {
		dstByKey[identMatchKey(srcEngine, dstEngine, di.Name)] = di
	}
	matchedDst := make(map[string]bool, len(dstNamed))

	for _, si := range srcNamed {
		k := identMatchKey(srcEngine, dstEngine, si.Name)
		di, ok := dstByKey[k]
		if !ok {
			cp := cloneDesignerIndex(si)
			diffs = append(diffs, dto.IndexDiff{
				Name:   si.Name,
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}
		matchedDst[k] = true
		changes := compareIndexFields(srcEngine, dstEngine, sameEngine, si, di)
		if len(changes) > 0 {
			scp := cloneDesignerIndex(si)
			dcp := cloneDesignerIndex(di)
			diffs = append(diffs, dto.IndexDiff{
				Name:    si.Name,
				Kind:    dto.SchemaDiffChangeModified,
				Source:  &scp,
				Target:  &dcp,
				Changes: changes,
			})
		}
	}
	for _, di := range dstNamed {
		k := identMatchKey(srcEngine, dstEngine, di.Name)
		if matchedDst[k] {
			continue
		}
		cp := cloneDesignerIndex(di)
		diffs = append(diffs, dto.IndexDiff{
			Name:   di.Name,
			Kind:   dto.SchemaDiffChangeRemoved,
			Target: &cp,
		})
	}

	// 2. SQLite inline UNIQUE autoindexes matched structurally by (Unique, Columns).
	matchedAutoDst := make([]bool, len(dstAuto))
	for _, si := range srcAuto {
		sig := autoIndexSig(srcEngine, dstEngine, si)
		found := -1
		for j, di := range dstAuto {
			if !matchedAutoDst[j] && autoIndexSig(srcEngine, dstEngine, di) == sig {
				found = j
				break
			}
		}
		if found >= 0 {
			matchedAutoDst[found] = true
			continue
		}
		cp := cloneDesignerIndex(si)
		diffs = append(diffs, dto.IndexDiff{
			Name:   fmt.Sprintf("UNIQUE (%s)", strings.Join(si.Columns, ", ")),
			Kind:   dto.SchemaDiffChangeAdded,
			Source: &cp,
		})
	}
	for j, di := range dstAuto {
		if matchedAutoDst[j] {
			continue
		}
		cp := cloneDesignerIndex(di)
		diffs = append(diffs, dto.IndexDiff{
			Name:   fmt.Sprintf("UNIQUE (%s)", strings.Join(di.Columns, ", ")),
			Kind:   dto.SchemaDiffChangeRemoved,
			Target: &cp,
		})
	}

	return diffs
}

func compareIndexFields(
	srcEngine, dstEngine dto.EngineType,
	sameEngine bool,
	si, di dto.DesignerIndex,
) []dto.FieldChange {
	var changes []dto.FieldChange
	add := func(field, sVal, tVal string) {
		changes = append(changes, dto.FieldChange{
			Field:       field,
			SourceValue: sVal,
			TargetValue: tVal,
		})
	}

	if si.Unique != di.Unique {
		add("unique", formatBool(si.Unique), formatBool(di.Unique))
	}

	sMethod := normalizeIndexMethodForDiff(srcEngine, si.Method, sameEngine)
	tMethod := normalizeIndexMethodForDiff(dstEngine, di.Method, sameEngine)
	if sMethod != tMethod {
		add("method", sMethod, tMethod)
	}

	if si.IsExpression || di.IsExpression {
		if si.IsExpression != di.IsExpression || normalizeSQLExpr(si.RawCreateSQL) != normalizeSQLExpr(di.RawCreateSQL) {
			add("columns", indexExprDisplay(si), indexExprDisplay(di))
		}
	} else {
		if !indexColumnsEqual(srcEngine, dstEngine, si.Columns, si.PrefixLengths, di.Columns, di.PrefixLengths) {
			add("columns", formatIndexColumns(si.Columns, si.PrefixLengths), formatIndexColumns(di.Columns, di.PrefixLengths))
		}
	}

	sWhere := normalizeSQLExpr(si.WhereClause)
	tWhere := normalizeSQLExpr(di.WhereClause)
	if sWhere != tWhere {
		add("whereClause", strings.TrimSpace(si.WhereClause), strings.TrimSpace(di.WhereClause))
	}

	return changes
}

func normalizeIndexMethodForDiff(engine dto.EngineType, method string, sameEngine bool) string {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		if engine == dto.EngineOracle && sameEngine {
			return "NORMAL"
		}
		return "BTREE"
	}
	if !sameEngine && m == "NORMAL" {
		return "BTREE"
	}
	return m
}

func indexColumnsEqual(
	srcEngine, dstEngine dto.EngineType,
	aCols []string, aPref []int,
	bCols []string, bPref []int,
) bool {
	if len(aCols) != len(bCols) {
		return false
	}
	for i := range aCols {
		if identMatchKey(srcEngine, dstEngine, aCols[i]) != identMatchKey(srcEngine, dstEngine, bCols[i]) {
			return false
		}
		pa, pb := 0, 0
		if i < len(aPref) && aPref[i] > 0 {
			pa = aPref[i]
		}
		if i < len(bPref) && bPref[i] > 0 {
			pb = bPref[i]
		}
		if pa != pb {
			return false
		}
	}
	return true
}

func formatIndexColumns(cols []string, prefs []int) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		if i < len(prefs) && prefs[i] > 0 {
			parts[i] = fmt.Sprintf("%s(%d)", c, prefs[i])
		} else {
			parts[i] = c
		}
	}
	return strings.Join(parts, ", ")
}

func indexExprDisplay(idx dto.DesignerIndex) string {
	if strings.TrimSpace(idx.RawCreateSQL) != "" {
		return strings.TrimSpace(idx.RawCreateSQL)
	}
	return formatIndexColumns(idx.Columns, idx.PrefixLengths)
}

func isSQLiteAutoIndex(idx dto.DesignerIndex) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(idx.Name)), "sqlite_autoindex_") &&
		strings.TrimSpace(idx.RawCreateSQL) == ""
}

func autoIndexSig(srcEngine, dstEngine dto.EngineType, idx dto.DesignerIndex) string {
	cols := make([]string, len(idx.Columns))
	for i, c := range idx.Columns {
		cols[i] = identMatchKey(srcEngine, dstEngine, c)
	}
	return fmt.Sprintf("%t:%s", idx.Unique, strings.Join(cols, ","))
}

// --- Foreign Key Diff ---

func diffForeignKeys(
	srcEngine, dstEngine dto.EngineType,
	srcSchema, dstSchema string,
	srcFKs, dstFKs []dto.DesignerForeignKey,
) []dto.FKDiff {
	matchedDst := make([]bool, len(dstFKs))
	var diffs []dto.FKDiff

	for _, sfk := range srcFKs {
		found := -1
		if strings.TrimSpace(sfk.Name) != "" {
			sk := identMatchKey(srcEngine, dstEngine, sfk.Name)
			for j, dfk := range dstFKs {
				if !matchedDst[j] && strings.TrimSpace(dfk.Name) != "" && identMatchKey(srcEngine, dstEngine, dfk.Name) == sk {
					found = j
					break
				}
			}
		}
		if found == -1 && strings.TrimSpace(sfk.Name) == "" {
			// Match unnamed FKs first by exact structural equality, then by (columns, refTable, refColumns).
			for j, dfk := range dstFKs {
				if !matchedDst[j] && strings.TrimSpace(dfk.Name) == "" &&
					len(compareFKFields(srcEngine, dstEngine, srcSchema, dstSchema, sfk, dfk)) == 0 {
					found = j
					break
				}
			}
			if found == -1 {
				for j, dfk := range dstFKs {
					if !matchedDst[j] && strings.TrimSpace(dfk.Name) == "" &&
						fkAnchorEqual(srcEngine, dstEngine, srcSchema, dstSchema, sfk, dfk) {
						found = j
						break
					}
				}
			}
		}

		if found == -1 {
			cp := cloneDesignerFK(sfk)
			diffs = append(diffs, dto.FKDiff{
				Name:   fkDisplayName(sfk),
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}

		matchedDst[found] = true
		dfk := dstFKs[found]
		changes := compareFKFields(srcEngine, dstEngine, srcSchema, dstSchema, sfk, dfk)
		if len(changes) > 0 {
			scp := cloneDesignerFK(sfk)
			dcp := cloneDesignerFK(dfk)
			diffs = append(diffs, dto.FKDiff{
				Name:    fkDisplayName(sfk),
				Kind:    dto.SchemaDiffChangeModified,
				Source:  &scp,
				Target:  &dcp,
				Changes: changes,
			})
		}
	}

	for j, dfk := range dstFKs {
		if matchedDst[j] {
			continue
		}
		cp := cloneDesignerFK(dfk)
		diffs = append(diffs, dto.FKDiff{
			Name:   fkDisplayName(dfk),
			Kind:   dto.SchemaDiffChangeRemoved,
			Target: &cp,
		})
	}
	return diffs
}

func fkDisplayName(fk dto.DesignerForeignKey) string {
	if strings.TrimSpace(fk.Name) != "" {
		return strings.TrimSpace(fk.Name)
	}
	return fmt.Sprintf("(%s) -> %s(%s)", strings.Join(fk.Columns, ", "), fk.RefTable, strings.Join(fk.RefColumns, ", "))
}

func fkAnchorEqual(
	srcEngine, dstEngine dto.EngineType,
	srcSchema, dstSchema string,
	a, b dto.DesignerForeignKey,
) bool {
	return identSliceEqual(srcEngine, dstEngine, a.Columns, b.Columns) &&
		effectiveRefSchemaKey(srcEngine, dstEngine, srcSchema, a.RefSchema) == effectiveRefSchemaKey(srcEngine, dstEngine, dstSchema, b.RefSchema) &&
		identMatchKey(srcEngine, dstEngine, a.RefTable) == identMatchKey(srcEngine, dstEngine, b.RefTable) &&
		identSliceEqual(srcEngine, dstEngine, a.RefColumns, b.RefColumns)
}

func compareFKFields(
	srcEngine, dstEngine dto.EngineType,
	srcSchema, dstSchema string,
	a, b dto.DesignerForeignKey,
) []dto.FieldChange {
	var changes []dto.FieldChange
	add := func(field, sVal, tVal string) {
		changes = append(changes, dto.FieldChange{
			Field:       field,
			SourceValue: sVal,
			TargetValue: tVal,
		})
	}

	if !identSliceEqual(srcEngine, dstEngine, a.Columns, b.Columns) {
		add("columns", strings.Join(a.Columns, ", "), strings.Join(b.Columns, ", "))
	}
	sRefSchKey := effectiveRefSchemaKey(srcEngine, dstEngine, srcSchema, a.RefSchema)
	tRefSchKey := effectiveRefSchemaKey(srcEngine, dstEngine, dstSchema, b.RefSchema)
	if sRefSchKey != tRefSchKey {
		add("refSchema", strings.TrimSpace(a.RefSchema), strings.TrimSpace(b.RefSchema))
	}
	if identMatchKey(srcEngine, dstEngine, a.RefTable) != identMatchKey(srcEngine, dstEngine, b.RefTable) {
		add("refTable", a.RefTable, b.RefTable)
	}
	if !identSliceEqual(srcEngine, dstEngine, a.RefColumns, b.RefColumns) {
		add("refColumns", strings.Join(a.RefColumns, ", "), strings.Join(b.RefColumns, ", "))
	}

	sUpd := normalizeFKAction(a.OnUpdate)
	tUpd := normalizeFKAction(b.OnUpdate)
	if sUpd != tUpd {
		add("onUpdate", sUpd, tUpd)
	}

	sDel := formatFKDeleteAction(a.OnDelete, a.OnDeleteColumns)
	tDel := formatFKDeleteAction(b.OnDelete, b.OnDeleteColumns)
	if normalizeFKAction(a.OnDelete) != normalizeFKAction(b.OnDelete) ||
		!identSliceEqual(srcEngine, dstEngine, a.OnDeleteColumns, b.OnDeleteColumns) {
		add("onDelete", sDel, tDel)
	}

	sDef := normalizeSpaceUpper(a.Deferrable)
	tDef := normalizeSpaceUpper(b.Deferrable)
	if sDef != tDef {
		add("deferrable", sDef, tDef)
	}

	sMod := normalizeSpaceUpper(a.Modifier)
	tMod := normalizeSpaceUpper(b.Modifier)
	if sMod != tMod {
		add("modifier", sMod, tMod)
	}

	return changes
}

func effectiveRefSchemaKey(srcEngine, dstEngine dto.EngineType, ownSchema, refSchema string) string {
	rs := strings.TrimSpace(refSchema)
	os := strings.TrimSpace(ownSchema)
	if rs == "" || (os != "" && identMatchKey(srcEngine, dstEngine, rs) == identMatchKey(srcEngine, dstEngine, os)) {
		return "<same_schema>"
	}
	return identMatchKey(srcEngine, dstEngine, rs)
}

func normalizeFKAction(action string) string {
	u := strings.ToUpper(strings.TrimSpace(action))
	if u == "" {
		return "NO ACTION"
	}
	return u
}

func formatFKDeleteAction(action string, cols []string) string {
	base := normalizeFKAction(action)
	if len(cols) > 0 {
		return fmt.Sprintf("%s (%s)", base, strings.Join(cols, ", "))
	}
	return base
}

// --- Check Constraint Diff ---

func diffChecks(
	srcEngine, dstEngine dto.EngineType,
	srcChecks, dstChecks []dto.DesignerCheck,
) []dto.CheckDiff {
	matchedDst := make([]bool, len(dstChecks))
	var diffs []dto.CheckDiff

	for _, sc := range srcChecks {
		found := -1
		if strings.TrimSpace(sc.Name) != "" {
			sk := identMatchKey(srcEngine, dstEngine, sc.Name)
			for j, dc := range dstChecks {
				if !matchedDst[j] && strings.TrimSpace(dc.Name) != "" && identMatchKey(srcEngine, dstEngine, dc.Name) == sk {
					found = j
					break
				}
			}
		} else {
			sExpr := normalizeSQLExpr(sc.Expression)
			sMod := normalizeSpaceUpper(sc.Modifier)
			for j, dc := range dstChecks {
				if !matchedDst[j] && strings.TrimSpace(dc.Name) == "" &&
					normalizeSQLExpr(dc.Expression) == sExpr &&
					normalizeSpaceUpper(dc.Modifier) == sMod {
					found = j
					break
				}
			}
		}

		if found == -1 {
			cp := sc
			diffs = append(diffs, dto.CheckDiff{
				Name:   checkDisplayName(sc),
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}

		matchedDst[found] = true
		dc := dstChecks[found]
		var changes []dto.FieldChange
		if normalizeSQLExpr(sc.Expression) != normalizeSQLExpr(dc.Expression) {
			changes = append(changes, dto.FieldChange{
				Field:       "expression",
				SourceValue: strings.TrimSpace(sc.Expression),
				TargetValue: strings.TrimSpace(dc.Expression),
			})
		}
		if normalizeSpaceUpper(sc.Modifier) != normalizeSpaceUpper(dc.Modifier) {
			changes = append(changes, dto.FieldChange{
				Field:       "modifier",
				SourceValue: normalizeSpaceUpper(sc.Modifier),
				TargetValue: normalizeSpaceUpper(dc.Modifier),
			})
		}
		if len(changes) > 0 {
			scp := sc
			dcp := dc
			diffs = append(diffs, dto.CheckDiff{
				Name:    checkDisplayName(sc),
				Kind:    dto.SchemaDiffChangeModified,
				Source:  &scp,
				Target:  &dcp,
				Changes: changes,
			})
		}
	}

	for j, dc := range dstChecks {
		if matchedDst[j] {
			continue
		}
		cp := dc
		diffs = append(diffs, dto.CheckDiff{
			Name:   checkDisplayName(dc),
			Kind:   dto.SchemaDiffChangeRemoved,
			Target: &cp,
		})
	}
	return diffs
}

func checkDisplayName(c dto.DesignerCheck) string {
	if strings.TrimSpace(c.Name) != "" {
		return strings.TrimSpace(c.Name)
	}
	return strings.TrimSpace(c.Expression)
}

// --- Table Option Diff ---

func diffOptions(
	srcEngine, dstEngine dto.EngineType,
	sameEngine bool,
	src, dst *dto.TableDesignSpec,
) []dto.OptionDiff {
	var diffs []dto.OptionDiff
	add := func(opt, sVal, tVal string) {
		diffs = append(diffs, dto.OptionDiff{
			Option:      opt,
			SourceValue: sVal,
			TargetValue: tVal,
		})
	}

	if sameEngine {
		if strings.TrimSpace(src.Engine) != "" || strings.TrimSpace(dst.Engine) != "" {
			if !strings.EqualFold(strings.TrimSpace(src.Engine), strings.TrimSpace(dst.Engine)) {
				add("engine", strings.TrimSpace(src.Engine), strings.TrimSpace(dst.Engine))
			}
		}
		if strings.TrimSpace(src.Charset) != "" || strings.TrimSpace(dst.Charset) != "" {
			if !strings.EqualFold(strings.TrimSpace(src.Charset), strings.TrimSpace(dst.Charset)) {
				add("charset", strings.TrimSpace(src.Charset), strings.TrimSpace(dst.Charset))
			}
		}
		if strings.TrimSpace(src.Collation) != "" || strings.TrimSpace(dst.Collation) != "" {
			if !strings.EqualFold(strings.TrimSpace(src.Collation), strings.TrimSpace(dst.Collation)) {
				add("collation", strings.TrimSpace(src.Collation), strings.TrimSpace(dst.Collation))
			}
		}
		if srcEngine == dto.EngineSQLite && dstEngine == dto.EngineSQLite {
			if src.WithoutRowID != dst.WithoutRowID {
				add("withoutRowId", formatBool(src.WithoutRowID), formatBool(dst.WithoutRowID))
			}
			if src.Strict != dst.Strict {
				add("strict", formatBool(src.Strict), formatBool(dst.Strict))
			}
		}
	}

	if srcEngine != dto.EngineSQLite && dstEngine != dto.EngineSQLite {
		if strings.TrimSpace(src.Comment) != strings.TrimSpace(dst.Comment) {
			add("comment", strings.TrimSpace(src.Comment), strings.TrimSpace(dst.Comment))
		}
	}

	return diffs
}

// --- FK Dependency Ordering for CREATE TABLE ---

func topoSortCreateTables(
	dialect dto.EngineType,
	srcSchema string,
	specs []*dto.TableDesignSpec,
) ([]*dto.TableDesignSpec, []string) {
	if len(specs) <= 1 {
		return append([]*dto.TableDesignSpec(nil), specs...), nil
	}

	byKey := make(map[string]*dto.TableDesignSpec, len(specs))
	inDegree := make(map[string]int, len(specs))
	dependents := make(map[string][]string, len(specs))
	var allKeys []string

	for _, sp := range specs {
		k := identMatchKey(dialect, dialect, sp.Table)
		if _, dup := byKey[k]; dup {
			continue
		}
		byKey[k] = sp
		inDegree[k] = 0
		allKeys = append(allKeys, k)
	}

	for _, k := range allKeys {
		sp := byKey[k]
		seenDep := make(map[string]bool)
		for _, fk := range sp.ForeignKeys {
			if fk.RefTable == "" {
				continue
			}
			// Only order intra-schema FK edges between tables both in the create batch.
			if effectiveRefSchemaKey(dialect, dialect, srcSchema, fk.RefSchema) != "<same_schema>" {
				continue
			}
			parentKey := identMatchKey(dialect, dialect, fk.RefTable)
			if parentKey == k || seenDep[parentKey] {
				continue
			}
			if _, exists := byKey[parentKey]; !exists {
				continue
			}
			seenDep[parentKey] = true
			dependents[parentKey] = append(dependents[parentKey], k)
			inDegree[k]++
		}
	}

	var ready []string
	for _, k := range allKeys {
		if inDegree[k] == 0 {
			ready = append(ready, k)
		}
	}
	sortKeysByTableName(ready, byKey)

	ordered := make([]*dto.TableDesignSpec, 0, len(allKeys))
	visited := make(map[string]bool, len(allKeys))

	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		visited[curr] = true
		ordered = append(ordered, byKey[curr])

		next := dependents[curr]
		for _, child := range next {
			inDegree[child]--
			if inDegree[child] == 0 {
				ready = append(ready, child)
			}
		}
		sortKeysByTableName(ready, byKey)
	}

	var cyclic []string
	if len(ordered) < len(allKeys) {
		var rem []string
		for _, k := range allKeys {
			if !visited[k] {
				rem = append(rem, k)
			}
		}
		sortKeysByTableName(rem, byKey)
		for _, k := range rem {
			ordered = append(ordered, byKey[k])
			cyclic = append(cyclic, byKey[k].Table)
		}
	}
	return ordered, cyclic
}

func sortKeysByTableName(keys []string, byKey map[string]*dto.TableDesignSpec) {
	sort.Slice(keys, func(i, j int) bool {
		ni := byKey[keys[i]].Table
		nj := byKey[keys[j]].Table
		li := strings.ToLower(ni)
		lj := strings.ToLower(nj)
		if li != lj {
			return li < lj
		}
		return ni < nj
	})
}

// --- Authoritative Preview-Only Sync SQL via internal/designer.BuildPlan ---

func buildCreateSyncSQL(in CompareInput, src *dto.TableDesignSpec) (string, []string, []string) {
	draft := adaptSourceForTargetCreate(in, src)
	snap := in.TargetSnapshot
	snap.Engine = in.TargetEngine
	snap.Database = in.TargetDatabase
	snap.Schema = in.TargetSchema
	snap.ReadOnly = false

	built, err := designer.BuildPlan(designer.PlanInput{
		Dialect:        in.TargetEngine,
		Database:       in.TargetDatabase,
		Schema:         in.TargetSchema,
		Mode:           dto.TableDesignModeCreate,
		Draft:          draft,
		TargetSnapshot: snap,
		ReadOnly:       false,
	})
	if err != nil {
		return "", nil, []string{err.Error()}
	}
	if len(built.Plan.UnsupportedReasons) > 0 {
		return fmt.Sprintf("-- [跳过创建表 %s] %s", sanitizeCommentInline(draft.Table), sanitizeCommentInline(strings.Join(built.Plan.UnsupportedReasons, "; "))),
			built.Plan.Warnings,
			built.Plan.UnsupportedReasons
	}
	header := fmt.Sprintf("-- 创建表 %s", sanitizeCommentInline(draft.Table))
	body := renderBuiltPlanSQL(in.TargetEngine, built)
	if body == "" {
		return "", built.Plan.Warnings, nil
	}
	return header + "\n" + body, built.Plan.Warnings, nil
}

func buildAlterSyncSQL(in CompareInput, src, dst *dto.TableDesignSpec) (string, bool, []string, []string) {
	draft, adaptWarnings := adaptSourceForTargetAlter(in, src, dst)
	origCopy := cloneTableDesignSpec(dst)
	origCopy.Database = in.TargetDatabase
	origCopy.Schema = in.TargetSchema
	origCopy.Dialect = in.TargetEngine
	origCopy.ReadOnly = false
	if in.TargetEngine == dto.EngineMySQL || in.TargetEngine == dto.EngineMariaDB {
		dstScope := effectiveOwnerScope(in.TargetEngine, in.TargetDatabase, in.TargetSchema)
		for i := range origCopy.ForeignKeys {
			if dstScope != "" && identMatchKey(in.TargetEngine, in.TargetEngine, origCopy.ForeignKeys[i].RefSchema) == identMatchKey(in.TargetEngine, in.TargetEngine, dstScope) {
				origCopy.ForeignKeys[i].RefSchema = ""
			}
		}
	}

	snap := in.TargetSnapshot
	snap.Engine = in.TargetEngine
	snap.Database = in.TargetDatabase
	snap.Schema = in.TargetSchema
	snap.ReadOnly = false

	built, err := designer.BuildPlan(designer.PlanInput{
		Dialect:        in.TargetEngine,
		Database:       in.TargetDatabase,
		Schema:         in.TargetSchema,
		Mode:           dto.TableDesignModeAlter,
		OriginalTable:  origCopy.Table,
		Original:       &origCopy,
		Draft:          draft,
		TargetSnapshot: snap,
		ReadOnly:       false,
	})
	if err != nil {
		return "", false, adaptWarnings, []string{err.Error()}
	}
	warnings := appendUniqueStrings(adaptWarnings, built.Plan.Warnings...)
	if len(built.Plan.UnsupportedReasons) > 0 {
		return fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(origCopy.Table), sanitizeCommentInline(strings.Join(built.Plan.UnsupportedReasons, "; "))),
			built.SQLiteRebuild,
			warnings,
			built.Plan.UnsupportedReasons
	}
	body := renderBuiltPlanSQL(in.TargetEngine, built)
	if body == "" {
		return "", built.SQLiteRebuild, warnings, nil
	}
	header := fmt.Sprintf("-- 修改表 %s", sanitizeCommentInline(origCopy.Table))
	if built.SQLiteRebuild {
		header = fmt.Sprintf("-- 安全重建 SQLite 表 %s (12 步事务重建)", sanitizeCommentInline(origCopy.Table))
	}
	return header + "\n" + body, built.SQLiteRebuild, warnings, nil
}

func adaptSourceForTargetCreate(in CompareInput, src *dto.TableDesignSpec) dto.TableDesignSpec {
	draft := cloneTableDesignSpec(src)
	draft.Database = in.TargetDatabase
	draft.Schema = in.TargetSchema
	draft.Dialect = in.TargetEngine
	draft.ReadOnly = false
	draft.Triggers = nil
	draft.DependentViews = nil
	draft.UnsupportedReasons = nil

	for i := range draft.Columns {
		draft.Columns[i].OriginalName = ""
	}
	for i := range draft.Indexes {
		draft.Indexes[i].OriginalName = ""
		draft.Indexes[i].ConstraintName = ""
	}
	for i := range draft.ForeignKeys {
		draft.ForeignKeys[i].OriginalName = ""
		draft.ForeignKeys[i].RefSchema = rewriteFKRefSchema(
			in.SourceEngine, in.TargetEngine,
			in.SourceDatabase, in.SourceSchema,
			in.TargetDatabase, in.TargetSchema,
			draft.ForeignKeys[i].RefSchema,
		)
	}
	for i := range draft.Checks {
		draft.Checks[i].OriginalName = ""
	}
	return draft
}

func adaptSourceForTargetAlter(in CompareInput, src, dst *dto.TableDesignSpec) (dto.TableDesignSpec, []string) {
	var warnings []string
	draft := cloneTableDesignSpec(dst)
	draft.Database = in.TargetDatabase
	draft.Schema = in.TargetSchema
	draft.Table = dst.Table
	draft.Dialect = in.TargetEngine
	draft.ReadOnly = false
	draft.UnsupportedReasons = nil

	// Table options from source (keeping target values if source left MySQL metadata empty).
	if strings.TrimSpace(src.Engine) != "" {
		draft.Engine = src.Engine
	}
	if strings.TrimSpace(src.Charset) != "" {
		draft.Charset = src.Charset
	}
	if strings.TrimSpace(src.Collation) != "" {
		draft.Collation = src.Collation
	}
	draft.Comment = src.Comment
	draft.WithoutRowID = src.WithoutRowID
	draft.Strict = src.Strict

	// Match columns by identifier key.
	dstColsByKey := make(map[string]dto.DesignerColumn, len(dst.Columns))
	dstColOrder := make(map[string]int, len(dst.Columns))
	for i, dc := range dst.Columns {
		k := identMatchKey(in.SourceEngine, in.TargetEngine, dc.Name)
		dstColsByKey[k] = dc
		dstColOrder[k] = i
	}

	mappedCols := make([]dto.DesignerColumn, 0, len(src.Columns))
	for _, sc := range src.Columns {
		col := cloneDesignerColumn(sc)
		k := identMatchKey(in.SourceEngine, in.TargetEngine, sc.Name)
		if dc, ok := dstColsByKey[k]; ok {
			col.OriginalName = dc.Name
			// On case-insensitive engines, avoid spurious case-only column rename when key matches.
			if in.TargetEngine == dto.EngineMySQL || in.TargetEngine == dto.EngineMariaDB || in.TargetEngine == dto.EngineSQLite {
				col.Name = dc.Name
			}
		} else {
			col.OriginalName = ""
		}
		mappedCols = append(mappedCols, col)
	}

	// PostgreSQL and Oracle do not support reordering existing columns or inserting columns before existing ones.
	// Preserve target's surviving column order and append newly added columns so designer.BuildPlan succeeds cleanly!
	if in.TargetEngine == dto.EnginePostgres || in.TargetEngine == dto.EngineOracle {
		reordered := false
		lastDstPos := -1
		seenAdded := false
		for _, c := range mappedCols {
			if c.OriginalName == "" {
				seenAdded = true
				continue
			}
			pos := dstColOrder[identMatchKey(in.SourceEngine, in.TargetEngine, c.OriginalName)]
			if seenAdded || pos < lastDstPos {
				reordered = true
				break
			}
			lastDstPos = pos
		}
		if reordered {
			var surviving, added []dto.DesignerColumn
			for _, c := range mappedCols {
				if c.OriginalName == "" {
					added = append(added, c)
				} else {
					surviving = append(surviving, c)
				}
			}
			sort.SliceStable(surviving, func(i, j int) bool {
				pi := dstColOrder[identMatchKey(in.SourceEngine, in.TargetEngine, surviving[i].OriginalName)]
				pj := dstColOrder[identMatchKey(in.SourceEngine, in.TargetEngine, surviving[j].OriginalName)]
				return pi < pj
			})
			mappedCols = append(surviving, added...)
			warnings = append(warnings, fmt.Sprintf("%s 不支持调整已有列顺序，同步 DDL 已按目标表列顺序保留既有列并将新增列追加至末尾", engineDisplayName(in.TargetEngine)))
		}
	}
	draft.Columns = mappedCols

	// Match non-primary indexes against target.
	dstIdxByKey := make(map[string]dto.DesignerIndex, len(dst.Indexes))
	var dstAutoIdxs []dto.DesignerIndex
	for _, di := range dst.Indexes {
		if di.IsPrimary {
			continue
		}
		if isSQLiteAutoIndex(di) {
			dstAutoIdxs = append(dstAutoIdxs, di)
		} else {
			dstIdxByKey[identMatchKey(in.SourceEngine, in.TargetEngine, di.Name)] = di
		}
	}
	usedAuto := make([]bool, len(dstAutoIdxs))
	mappedIdxs := make([]dto.DesignerIndex, 0, len(src.Indexes))
	for _, si := range src.Indexes {
		if si.IsPrimary {
			continue
		}
		idx := cloneDesignerIndex(si)
		idx.OriginalName = ""
		idx.ConstraintName = ""
		if isSQLiteAutoIndex(si) {
			sig := autoIndexSig(in.SourceEngine, in.TargetEngine, si)
			for j, di := range dstAutoIdxs {
				if !usedAuto[j] && autoIndexSig(in.SourceEngine, in.TargetEngine, di) == sig {
					usedAuto[j] = true
					idx.OriginalName = di.Name
					idx.Name = di.Name
					break
				}
			}
		} else {
			k := identMatchKey(in.SourceEngine, in.TargetEngine, si.Name)
			if di, ok := dstIdxByKey[k]; ok {
				idx.OriginalName = di.Name
				if in.TargetEngine == dto.EngineMySQL || in.TargetEngine == dto.EngineMariaDB || in.TargetEngine == dto.EngineSQLite {
					idx.Name = di.Name
				}
				if di.ConstraintName != "" {
					idx.ConstraintName = di.ConstraintName
					// Preserve PG backing unique constraint name when index structure is unchanged.
					if in.TargetEngine == dto.EnginePostgres && len(compareIndexFields(in.SourceEngine, in.TargetEngine, true, si, di)) == 0 {
						idx.Name = di.ConstraintName
					}
				}
			}
		}
		mappedIdxs = append(mappedIdxs, idx)
	}
	draft.Indexes = mappedIdxs

	// Match FKs against target and rewrite same-schema / same-database RefSchema.
	srcScope := effectiveOwnerScope(in.SourceEngine, in.SourceDatabase, in.SourceSchema)
	dstScope := effectiveOwnerScope(in.TargetEngine, in.TargetDatabase, in.TargetSchema)
	matchedDstFK := make([]bool, len(dst.ForeignKeys))
	mappedFKs := make([]dto.DesignerForeignKey, 0, len(src.ForeignKeys))
	for _, sfk := range src.ForeignKeys {
		fk := cloneDesignerFK(sfk)
		fk.OriginalName = ""
		fk.RefSchema = rewriteFKRefSchema(
			in.SourceEngine, in.TargetEngine,
			in.SourceDatabase, in.SourceSchema,
			in.TargetDatabase, in.TargetSchema,
			fk.RefSchema,
		)
		found := -1
		if strings.TrimSpace(sfk.Name) != "" {
			sk := identMatchKey(in.SourceEngine, in.TargetEngine, sfk.Name)
			for j, dfk := range dst.ForeignKeys {
				if !matchedDstFK[j] && strings.TrimSpace(dfk.Name) != "" && identMatchKey(in.SourceEngine, in.TargetEngine, dfk.Name) == sk {
					found = j
					break
				}
			}
		} else {
			for j, dfk := range dst.ForeignKeys {
				if !matchedDstFK[j] && strings.TrimSpace(dfk.Name) == "" &&
					fkAnchorEqual(in.SourceEngine, in.TargetEngine, srcScope, dstScope, sfk, dfk) {
					found = j
					break
				}
			}
		}
		if found >= 0 {
			matchedDstFK[found] = true
			fk.OriginalName = dst.ForeignKeys[found].Name
		}
		mappedFKs = append(mappedFKs, fk)
	}
	draft.ForeignKeys = mappedFKs

	// Match CHECK constraints against target.
	matchedDstChk := make([]bool, len(dst.Checks))
	mappedChecks := make([]dto.DesignerCheck, 0, len(src.Checks))
	for _, sc := range src.Checks {
		chk := sc
		chk.OriginalName = ""
		found := -1
		if strings.TrimSpace(sc.Name) != "" {
			sk := identMatchKey(in.SourceEngine, in.TargetEngine, sc.Name)
			for j, dc := range dst.Checks {
				if !matchedDstChk[j] && strings.TrimSpace(dc.Name) != "" && identMatchKey(in.SourceEngine, in.TargetEngine, dc.Name) == sk {
					found = j
					break
				}
			}
		} else {
			sExpr := normalizeSQLExpr(sc.Expression)
			for j, dc := range dst.Checks {
				if !matchedDstChk[j] && strings.TrimSpace(dc.Name) == "" && normalizeSQLExpr(dc.Expression) == sExpr {
					found = j
					break
				}
			}
		}
		if found >= 0 {
			matchedDstChk[found] = true
			chk.OriginalName = dst.Checks[found].Name
		}
		mappedChecks = append(mappedChecks, chk)
	}
	draft.Checks = mappedChecks

	return draft, warnings
}

func effectiveOwnerScope(engine dto.EngineType, db, schema string) string {
	if s := strings.TrimSpace(schema); s != "" {
		return s
	}
	if engine == dto.EngineMySQL || engine == dto.EngineMariaDB {
		return strings.TrimSpace(db)
	}
	return ""
}

func rewriteFKRefSchema(srcEngine, dstEngine dto.EngineType, srcDB, srcSchema, dstDB, dstSchema, refSchema string) string {
	rs := strings.TrimSpace(refSchema)
	sameScopeTarget := strings.TrimSpace(dstSchema)
	if dstEngine == dto.EngineMySQL || dstEngine == dto.EngineMariaDB {
		sameScopeTarget = ""
	}
	if rs == "" {
		return sameScopeTarget
	}
	srcScope := effectiveOwnerScope(srcEngine, srcDB, srcSchema)
	if srcScope != "" && identMatchKey(srcEngine, dstEngine, rs) == identMatchKey(srcEngine, dstEngine, srcScope) {
		return sameScopeTarget
	}
	return rs
}

func sanitizeCommentInline(s string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return strings.ReplaceAll(norm, "\n", `\n`)
}

func commentOutSQLBlock(sqlBlock string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(sqlBlock, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	for i, line := range lines {
		lines[i] = "-- " + line
	}
	return strings.Join(lines, "\n")
}

func renderBuiltPlanSQL(dialect dto.EngineType, built *designer.BuiltPlan) string {
	if built == nil || len(built.ExecSteps) == 0 {
		return ""
	}
	var lines []string
	if dialect == dto.EngineSQLite && built.SQLiteRebuild {
		lines = append(lines, "PRAGMA foreign_keys = OFF;")
		lines = append(lines, "BEGIN IMMEDIATE;")
	}
	for _, st := range built.ExecSteps {
		s := strings.TrimSpace(st.SQL)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "--") {
			norm := strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
			for _, cl := range strings.Split(norm, "\n") {
				if strings.HasPrefix(strings.TrimSpace(cl), "--") {
					lines = append(lines, cl)
				} else {
					lines = append(lines, "-- "+cl)
				}
			}
			continue
		}
		lines = append(lines, strings.TrimRight(s, "; \t\r\n")+";")
	}
	if dialect == dto.EngineSQLite && built.SQLiteRebuild {
		lines = append(lines, "COMMIT;")
		lines = append(lines, "PRAGMA foreign_keys = ON;")
	}
	return strings.Join(lines, "\n")
}

func buildDropCommentSQL(dialect dto.EngineType, db, schema, table string) string {
	qTbl := qualifyTargetTable(dialect, db, schema, table)
	dropStmt := fmt.Sprintf("DROP TABLE IF EXISTS %s;", qTbl)
	if dialect == dto.EngineOracle {
		dropStmt = fmt.Sprintf("DROP TABLE %s;", qTbl)
	}
	return fmt.Sprintf(
		"-- [仅目标库存在] 表 %s 未在源库中出现，默认不自动删除；如需清理请人工确认后取消注释:\n%s",
		sanitizeCommentInline(table),
		commentOutSQLBlock(dropStmt),
	)
}

func qualifyTargetTable(dialect dto.EngineType, db, schema, table string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		if strings.TrimSpace(db) != "" {
			return quoteIdent(dialect, db) + "." + quoteIdent(dialect, table)
		}
		return quoteIdent(dialect, table)
	case dto.EnginePostgres:
		sch := strings.TrimSpace(schema)
		if sch == "" {
			sch = "public"
		}
		return quoteIdent(dialect, sch) + "." + quoteIdent(dialect, table)
	case dto.EngineOracle:
		if strings.TrimSpace(schema) != "" {
			return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, table)
		}
		return quoteIdent(dialect, table)
	case dto.EngineSQLite:
		dbName := strings.TrimSpace(db)
		if dbName == "" {
			dbName = "main"
		}
		return quoteIdent(dialect, dbName) + "." + quoteIdent(dialect, table)
	default:
		return quoteIdent(dialect, table)
	}
}

func quoteIdent(dialect dto.EngineType, ident string) string {
	if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
		return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// --- Normalization & Cloning Helpers ---

func identMatchKey(srcEngine, dstEngine dto.EngineType, ident string) string {
	trimmed := strings.TrimSpace(ident)
	if !AreEnginesCompatible(srcEngine, dstEngine) {
		return strings.ToLower(trimmed)
	}
	switch dstEngine {
	case dto.EngineMySQL, dto.EngineMariaDB, dto.EngineSQLite:
		return strings.ToLower(trimmed)
	default:
		return trimmed
	}
}

func identSliceEqual(srcEngine, dstEngine dto.EngineType, a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if identMatchKey(srcEngine, dstEngine, a[i]) != identMatchKey(srcEngine, dstEngine, b[i]) {
			return false
		}
	}
	return true
}

func effectiveIdentityKind(dialect dto.EngineType, col dto.DesignerColumn) string {
	kind := strings.ToLower(strings.TrimSpace(col.IdentityKind))
	if kind != "" {
		return kind
	}
	if col.AutoIncrement {
		switch dialect {
		case dto.EnginePostgres:
			upper := strings.ToUpper(strings.TrimSpace(col.DataType))
			if upper == "SERIAL" || upper == "BIGSERIAL" || upper == "SMALLSERIAL" {
				return ""
			}
			if col.DefaultExpr != nil && strings.Contains(strings.ToLower(*col.DefaultExpr), "nextval(") {
				return ""
			}
			return "by_default"
		case dto.EngineOracle:
			return "by_default_on_null"
		}
	}
	return ""
}

func rawDefaultExpr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func normalizeDefaultExpr(p *string) string {
	raw := rawDefaultExpr(p)
	if raw == "" {
		return ""
	}
	return normalizeSQLExpr(raw)
}

// normalizeSQLType compares SQL types case-insensitively outside quoted literals (so ENUM('Active')
// preserves case inside quotes) and collapses whitespace around commas and parentheses.
func normalizeSQLType(s string) string {
	trimmed := strings.TrimSpace(s)
	var sb strings.Builder
	sb.Grow(len(trimmed))
	var quote byte
	prevSpace := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if quote != 0 {
			sb.WriteByte(ch)
			if ch == '\\' && i+1 < len(trimmed) {
				i++
				sb.WriteByte(trimmed[i])
				continue
			}
			if ch == quote {
				if i+1 < len(trimmed) && trimmed[i+1] == quote {
					i++
					sb.WriteByte(trimmed[i])
					continue
				}
				quote = 0
			}
			prevSpace = false
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			quote = ch
			if prevSpace && sb.Len() > 0 {
				sb.WriteByte(' ')
			}
			sb.WriteByte(ch)
			prevSpace = false
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			prevSpace = true
			continue
		}
		if ch == '(' || ch == ')' || ch == ',' {
			sb.WriteByte(ch)
			prevSpace = false
			continue
		}
		if prevSpace && sb.Len() > 0 {
			last := sb.String()[sb.Len()-1]
			if last != '(' && last != ',' {
				sb.WriteByte(' ')
			}
		}
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		sb.WriteByte(ch)
		prevSpace = false
	}
	return sb.String()
}

// normalizeSQLExpr strips redundant balanced outer parentheses and collapses runs of whitespace
// outside quoted literals while preserving string literal contents verbatim.
func normalizeSQLExpr(s string) string {
	trimmed := stripBalancedOuterParens(strings.TrimSpace(s))
	if trimmed == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(trimmed))
	var quote byte
	inSpace := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if quote != 0 {
			sb.WriteByte(ch)
			if ch == '\\' && i+1 < len(trimmed) {
				i++
				sb.WriteByte(trimmed[i])
				continue
			}
			if ch == quote {
				if i+1 < len(trimmed) && trimmed[i+1] == quote {
					i++
					sb.WriteByte(trimmed[i])
					continue
				}
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			if inSpace && sb.Len() > 0 {
				sb.WriteByte(' ')
			}
			inSpace = false
			quote = ch
			sb.WriteByte(ch)
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			inSpace = true
			continue
		}
		if inSpace && sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		inSpace = false
		sb.WriteByte(ch)
	}
	return strings.TrimSpace(sb.String())
}

func stripBalancedOuterParens(s string) string {
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		depth := 0
		var quote byte
		wrapsAll := true
		for i := 0; i < len(s); i++ {
			ch := s[i]
			if quote != 0 {
				if ch == '\\' && i+1 < len(s) {
					i++
					continue
				}
				if ch == quote {
					if i+1 < len(s) && s[i+1] == quote {
						i++
						continue
					}
					quote = 0
				}
				continue
			}
			if ch == '\'' || ch == '"' || ch == '`' {
				quote = ch
				continue
			}
			if ch == '(' {
				depth++
			} else if ch == ')' {
				depth--
				if depth == 0 && i < len(s)-1 {
					wrapsAll = false
					break
				}
			}
		}
		if !wrapsAll || depth != 0 {
			break
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func normalizeSpaceUpper(s string) string {
	return strings.Join(strings.Fields(strings.ToUpper(strings.TrimSpace(s))), " ")
}

func formatBool(b bool) string {
	return strconv.FormatBool(b)
}

func engineDisplayName(e dto.EngineType) string {
	switch e {
	case dto.EngineMySQL:
		return "MySQL"
	case dto.EngineMariaDB:
		return "MariaDB"
	case dto.EnginePostgres:
		return "PostgreSQL"
	case dto.EngineSQLite:
		return "SQLite"
	case dto.EngineOracle:
		return "Oracle"
	default:
		if e == "" {
			return "unknown"
		}
		return string(e)
	}
}

func appendUniqueStrings(dst []string, items ...string) []string {
	seen := make(map[string]bool, len(dst))
	for _, s := range dst {
		seen[s] = true
	}
	for _, s := range items {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		dst = append(dst, trimmed)
	}
	return dst
}

func cloneDesignerColumn(c dto.DesignerColumn) dto.DesignerColumn {
	cp := c
	if c.DefaultExpr != nil {
		v := *c.DefaultExpr
		cp.DefaultExpr = &v
	}
	return cp
}

func cloneDesignerIndex(idx dto.DesignerIndex) dto.DesignerIndex {
	cp := idx
	cp.Columns = append([]string(nil), idx.Columns...)
	if len(idx.PrefixLengths) > 0 {
		cp.PrefixLengths = append([]int(nil), idx.PrefixLengths...)
	}
	return cp
}

func cloneDesignerFK(fk dto.DesignerForeignKey) dto.DesignerForeignKey {
	cp := fk
	cp.Columns = append([]string(nil), fk.Columns...)
	cp.RefColumns = append([]string(nil), fk.RefColumns...)
	if len(fk.OnDeleteColumns) > 0 {
		cp.OnDeleteColumns = append([]string(nil), fk.OnDeleteColumns...)
	}
	return cp
}

func cloneTableDesignSpec(in *dto.TableDesignSpec) dto.TableDesignSpec {
	if in == nil {
		return dto.TableDesignSpec{}
	}
	out := *in
	if in.TableIdentity != nil {
		id := *in.TableIdentity
		out.TableIdentity = &id
	}
	out.Columns = make([]dto.DesignerColumn, len(in.Columns))
	for i, c := range in.Columns {
		out.Columns[i] = cloneDesignerColumn(c)
	}
	out.Indexes = make([]dto.DesignerIndex, len(in.Indexes))
	for i, idx := range in.Indexes {
		out.Indexes[i] = cloneDesignerIndex(idx)
	}
	out.ForeignKeys = make([]dto.DesignerForeignKey, len(in.ForeignKeys))
	for i, fk := range in.ForeignKeys {
		out.ForeignKeys[i] = cloneDesignerFK(fk)
	}
	out.Checks = append([]dto.DesignerCheck(nil), in.Checks...)
	out.Triggers = append([]dto.DesignerTrigger(nil), in.Triggers...)
	out.DependentViews = make([]dto.DesignerDependentView, len(in.DependentViews))
	for i, v := range in.DependentViews {
		vv := v
		vv.InsteadOfTriggers = append([]dto.DesignerTrigger(nil), v.InsteadOfTriggers...)
		out.DependentViews[i] = vv
	}
	out.UnsupportedReasons = append([]string(nil), in.UnsupportedReasons...)
	return out
}
