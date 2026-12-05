package schemadiff

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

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

type matchedTableEntry struct {
	displayName string
	src         *dto.TableDesignSpec
	dst         *dto.TableDesignSpec
	unsupported []string
	itemIdx     int
}

type deferredFKJob struct {
	entryIdx  int
	tableName string
	sqlText   string
	warnings  []string
}

type plannedCreate struct {
	entry           *matchedTableEntry
	deferred        bool
	sqlText         string
	warnings        []string
	deferredFKs     []dto.DesignerForeignKey
	deferredFKSQL   string
	deferredFKWarns []string

	skipped     bool
	skipSQL     string
	unsupported []string
	resWarnings []string
}

type plannedModify struct {
	entry           *matchedTableEntry
	sqlText         string
	rebuild         bool
	warnings        []string
	changedFKs      []dto.DesignerForeignKey
	deferredFKs     []dto.DesignerForeignKey
	deferredFKSQL   string
	deferredFKWarns []string

	skipped     bool
	skipSQL     string
	unsupported []string
	resWarnings []string
}

func compareSchemaTables(in CompareInput, res *dto.SchemaDiffResult) {
	entries, ambiguousGroups := matchSchemaTables(in)
	for _, group := range ambiguousGroups {
		res.Warnings = appendUniqueStrings(
			res.Warnings,
			fmt.Sprintf("检测到仅大小写不同的表名 (%s)，已按精确表名保留各自条目，请确认数据库大小写敏感配置", strings.Join(group, ", ")),
		)
	}

	allEntries := make([]*matchedTableEntry, len(entries))
	var onlyInSourceEntries []*matchedTableEntry
	var modifiedEntries []*matchedTableEntry
	var onlyInTargetEntries []*matchedTableEntry
	var unsupportedEntries []*matchedTableEntry

	for i := range entries {
		e := &entries[i]
		allEntries[i] = e
		item := buildTableDiffItem(in, e.displayName, e.src, e.dst, e.unsupported)
		e.itemIdx = len(res.Tables)
		res.Tables = append(res.Tables, item)
		tallySummary(&res.Summary, item.Status)

		switch item.Status {
		case dto.SchemaDiffStatusOnlyInSource:
			if e.src != nil {
				onlyInSourceEntries = append(onlyInSourceEntries, e)
			}
		case dto.SchemaDiffStatusModified:
			if e.src != nil && e.dst != nil {
				modifiedEntries = append(modifiedEntries, e)
			}
		case dto.SchemaDiffStatusOnlyInTarget:
			if e.dst != nil {
				onlyInTargetEntries = append(onlyInTargetEntries, e)
			}
		case dto.SchemaDiffStatusUnsupported:
			unsupportedEntries = append(unsupportedEntries, e)
		}
	}

	if !res.SameEngine {
		return
	}

	srcScope := effectiveOwnerScope(in.SourceEngine, in.SourceDatabase, in.SourceSchema)
	dstScope := effectiveOwnerScope(in.TargetEngine, in.TargetDatabase, in.TargetSchema)
	var sections []string

	// Identify modified target entries so cross-section FKs (only_in_source child ->
	// modified parent whose PK/UNIQUE constraint is added in Section 2) are ordered safely.
	modifiedSet := make(map[*matchedTableEntry]bool, len(modifiedEntries))
	for _, me := range modifiedEntries {
		modifiedSet[me] = true
	}

	var (
		immediateCreates []*matchedTableEntry
		deferredCreates  []*matchedTableEntry // SQLite only: child tables deferred after Section 2
	)
	if len(onlyInSourceEntries) > 0 {
		if in.TargetEngine == dto.EngineSQLite {
			immediateCreates, deferredCreates = partitionSQLiteDeferredCreates(in, allEntries, srcScope, onlyInSourceEntries, modifiedSet)
		} else {
			immediateCreates = onlyInSourceEntries
		}
	}

	skippedCreatedSet := make(map[*matchedTableEntry]bool)
	skippedModifiedSet := make(map[*matchedTableEntry]bool)
	for _, ue := range unsupportedEntries {
		if ue.src != nil && ue.dst == nil {
			skippedCreatedSet[ue] = true
		} else if ue.src != nil && ue.dst != nil {
			skippedModifiedSet[ue] = true
		}
	}

	// =========================================================================
	// Phase A: Pure in-memory speculative planning for Stage 1, Stage 2, and
	// Stage 2b before publishing any SQL to res.Tables or res.SyncSQL.
	// =========================================================================

	var immediatePlans []*plannedCreate
	if len(immediateCreates) > 0 {
		orderedCreates, cyclic := topoSortCreateEntries(in, allEntries, srcScope, immediateCreates)
		if len(cyclic) > 0 {
			warn := fmt.Sprintf("检测到新增表之间存在循环外键依赖 (%s)，建表顺序已按名称排序；执行前可能需要分步添加外键", strings.Join(cyclic, ", "))
			res.Warnings = appendUniqueStrings(res.Warnings, warn)
		}
		immediatePlans = make([]*plannedCreate, 0, len(orderedCreates))
		for _, e := range orderedCreates {
			cp := &plannedCreate{entry: e}
			specForCreate := e.src
			var deferredFKs []dto.DesignerForeignKey
			if in.TargetEngine != dto.EngineSQLite && len(modifiedSet) > 0 && len(e.src.ForeignKeys) > 0 {
				var keepFKs []dto.DesignerForeignKey
				for _, fk := range e.src.ForeignKeys {
					if _, hit := fkDependsOnModifiedParent(in, allEntries, srcScope, e, fk, modifiedSet); hit {
						deferredFKs = append(deferredFKs, fk)
					} else {
						keepFKs = append(keepFKs, fk)
					}
				}
				if len(deferredFKs) > 0 {
					trimmed := cloneTableDesignSpec(e.src)
					trimmed.ForeignKeys = keepFKs
					specForCreate = &trimmed
				}
			}

			if len(deferredFKs) > 0 {
				adaptedBase := adaptSourceForTargetCreate(in, specForCreate)
				fkSQL, fkWarns, fkUnsup := buildDeferredFKsSyncSQL(in, adaptedBase, deferredFKs)
				if len(fkUnsup) > 0 {
					cp.skipped = true
					cp.skipSQL = fmt.Sprintf("-- [跳过创建表 %s] %s", sanitizeCommentInline(e.src.Table), sanitizeCommentInline(strings.Join(fkUnsup, "; ")))
					cp.warnings = fkWarns
					cp.unsupported = fkUnsup
					cp.resWarnings = []string{fmt.Sprintf("表 %s 的延迟外键无法自动生成同步语句，已跳过建表以避免产生不完整约束: %s", e.src.Table, strings.Join(fkUnsup, "; "))}
					skippedCreatedSet[e] = true
					immediatePlans = append(immediatePlans, cp)
					continue
				}
				cp.deferredFKs = deferredFKs
				cp.deferredFKSQL = fkSQL
				cp.deferredFKWarns = fkWarns
			}

			sqlText, warns, unsup := buildCreateSyncSQL(in, specForCreate)
			cp.warnings = warns
			if len(unsup) > 0 {
				if sqlText == "" {
					sqlText = fmt.Sprintf("-- [跳过创建表 %s] %s", sanitizeCommentInline(e.src.Table), sanitizeCommentInline(strings.Join(unsup, "; ")))
				}
				cp.skipped = true
				cp.skipSQL = sqlText
				cp.unsupported = unsup
				cp.resWarnings = []string{fmt.Sprintf("表 %s 无法自动生成 CREATE 同步语句: %s", e.src.Table, strings.Join(unsup, "; "))}
				cp.deferredFKs = nil
				cp.deferredFKSQL = ""
				cp.deferredFKWarns = nil
				skippedCreatedSet[e] = true
			} else {
				cp.sqlText = sqlText
			}
			immediatePlans = append(immediatePlans, cp)
		}
	}

	var modifyPlans []*plannedModify
	if len(modifiedEntries) > 0 {
		orderedModified := modifiedEntries
		var modCyclicSet map[*matchedTableEntry]bool
		var modCyclicNames []string
		if in.TargetEngine == dto.EngineSQLite && len(modifiedEntries) > 1 {
			orderedModified, modCyclicSet, modCyclicNames = topoSortModifiedSQLiteEntries(in, allEntries, srcScope, dstScope, modifiedEntries)
			if len(modCyclicNames) > 0 {
				res.Warnings = appendUniqueStrings(
					res.Warnings,
					fmt.Sprintf("检测到待修改 SQLite 表之间存在循环外键约束依赖 (%s)，无法确定安全的单步重建顺序，已跳过这些表的自动同步 DDL 生成，请人工分步迁移", strings.Join(modCyclicNames, ", ")),
				)
			}
		}

		modifyPlans = make([]*plannedModify, 0, len(orderedModified))
		for _, e := range orderedModified {
			mp := &plannedModify{entry: e}
			if modCyclicSet[e] {
				reason := fmt.Sprintf("SQLite 表 %s 参与循环外键约束变更 (%s)，无法通过单表重建按安全顺序同步，请人工分步迁移", e.dst.Table, strings.Join(modCyclicNames, ", "))
				mp.skipped = true
				mp.skipSQL = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(e.dst.Table), sanitizeCommentInline(reason))
				mp.unsupported = []string{reason}
				skippedModifiedSet[e] = true
				modifyPlans = append(modifyPlans, mp)
				continue
			}

			srcForAlter := e.src
			var deferredFKs []dto.DesignerForeignKey
			if in.TargetEngine != dto.EngineSQLite && len(e.src.ForeignKeys) > 0 {
				fkMatches, _ := matchForeignKeyPairs(
					in.SourceEngine, in.TargetEngine,
					srcScope, dstScope, e.src.Table, e.dst.Table,
					e.src.ForeignKeys, e.dst.ForeignKeys,
				)
				var keepFKs []dto.DesignerForeignKey
				for i, sfk := range e.src.ForeignKeys {
					// Keep local self-references (handled inside the table's own ALTER plan)
					// and pre-existing unchanged FKs untouched in Section 2.
					if isLocalSelfRefFK(in.SourceEngine, in.TargetEngine, srcScope, e.src.Table, sfk) {
						keepFKs = append(keepFKs, sfk)
						continue
					}
					if dj := fkMatches[i]; dj >= 0 &&
						len(compareFKFields(in.SourceEngine, in.TargetEngine, srcScope, dstScope, e.src.Table, e.dst.Table, sfk, e.dst.ForeignKeys[dj])) == 0 {
						keepFKs = append(keepFKs, sfk)
						continue
					}
					mp.changedFKs = append(mp.changedFKs, sfk)
					if len(modifiedSet) > 1 {
						if _, hit := fkDependsOnModifiedParent(in, allEntries, srcScope, e, sfk, modifiedSet); hit {
							deferredFKs = append(deferredFKs, sfk)
							continue
						}
					}
					keepFKs = append(keepFKs, sfk)
				}
				if len(deferredFKs) > 0 {
					trimmed := cloneTableDesignSpec(e.src)
					trimmed.ForeignKeys = keepFKs
					srcForAlter = &trimmed
				}
			}

			// Pre-validate Stage 2b deferred FKs BEFORE emitting Stage 2 ALTER TABLE so a failing
			// replacement FK never causes Stage 2 to destructively drop an existing FK without re-adding it!
			if len(deferredFKs) > 0 {
				adaptedBase, adaptWarns, adaptUnsup := adaptSourceForTargetAlter(in, srcForAlter, e.dst)
				if len(adaptUnsup) > 0 {
					mp.skipped = true
					mp.skipSQL = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(e.dst.Table), sanitizeCommentInline(strings.Join(adaptUnsup, "; ")))
					mp.warnings = adaptWarns
					mp.unsupported = adaptUnsup
					mp.resWarnings = []string{fmt.Sprintf("表 %s 无法自动生成 ALTER 同步语句: %s", res.Tables[e.itemIdx].TableName, strings.Join(adaptUnsup, "; "))}
					skippedModifiedSet[e] = true
					modifyPlans = append(modifyPlans, mp)
					continue
				}
				fkSQL, fkWarns, fkUnsup := buildDeferredFKsSyncSQL(in, adaptedBase, deferredFKs)
				if len(fkUnsup) > 0 {
					mp.skipped = true
					mp.skipSQL = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(e.dst.Table), sanitizeCommentInline(strings.Join(fkUnsup, "; ")))
					mp.warnings = appendUniqueStrings(adaptWarns, fkWarns...)
					mp.unsupported = fkUnsup
					mp.resWarnings = []string{fmt.Sprintf("表 %s 的延迟外键无法自动生成同步语句，已跳过原表修改以避免丢失现有外键: %s", res.Tables[e.itemIdx].TableName, strings.Join(fkUnsup, "; "))}
					skippedModifiedSet[e] = true
					modifyPlans = append(modifyPlans, mp)
					continue
				}
				mp.deferredFKs = deferredFKs
				mp.deferredFKSQL = fkSQL
				mp.deferredFKWarns = fkWarns
			}

			sqlText, rebuild, warns, unsup := buildAlterSyncSQL(in, srcForAlter, e.dst)
			mp.warnings = warns
			if len(unsup) > 0 {
				if sqlText == "" {
					sqlText = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(e.dst.Table), sanitizeCommentInline(strings.Join(unsup, "; ")))
				}
				mp.skipped = true
				mp.skipSQL = sqlText
				mp.rebuild = false
				mp.unsupported = unsup
				mp.resWarnings = []string{fmt.Sprintf("表 %s 无法自动生成 ALTER 同步语句: %s", res.Tables[e.itemIdx].TableName, strings.Join(unsup, "; "))}
				mp.deferredFKs = nil
				mp.deferredFKSQL = ""
				mp.deferredFKWarns = nil
				skippedModifiedSet[e] = true
			} else {
				mp.sqlText = sqlText
				mp.rebuild = rebuild
			}
			modifyPlans = append(modifyPlans, mp)
		}
	}

	var deferredPlans []*plannedCreate
	if len(deferredCreates) > 0 {
		orderedDeferred, cyclic := topoSortCreateEntries(in, allEntries, srcScope, deferredCreates)
		if len(cyclic) > 0 {
			warn := fmt.Sprintf("检测到延迟新增表之间存在循环外键依赖 (%s)，建表顺序已按名称排序；执行前可能需要分步添加外键", strings.Join(cyclic, ", "))
			res.Warnings = appendUniqueStrings(res.Warnings, warn)
		}
		deferredPlans = make([]*plannedCreate, 0, len(orderedDeferred))
		for _, e := range orderedDeferred {
			cp := &plannedCreate{entry: e, deferred: true}
			sqlText, warns, unsup := buildCreateSyncSQL(in, e.src)
			cp.warnings = warns
			if len(unsup) > 0 {
				if sqlText == "" {
					sqlText = fmt.Sprintf("-- [跳过创建表 %s] %s", sanitizeCommentInline(e.src.Table), sanitizeCommentInline(strings.Join(unsup, "; ")))
				}
				cp.skipped = true
				cp.skipSQL = sqlText
				cp.unsupported = unsup
				cp.resWarnings = []string{fmt.Sprintf("表 %s 无法自动生成 CREATE 同步语句: %s", e.src.Table, strings.Join(unsup, "; "))}
				skippedCreatedSet[e] = true
			} else {
				cp.sqlText = sqlText
			}
			deferredPlans = append(deferredPlans, cp)
		}
	}

	// =========================================================================
	// Phase B: Global fixed-point skip propagation across ALL immediate creates,
	// modified tables, and SQLite deferred creates using full-catalog FK resolution.
	// Ensures a skipped parent NEVER leaves a child with dropped FKs, partial DDL,
	// or broken references to an absent created table or missing parent constraint.
	// =========================================================================

	allCreatePlans := make([]*plannedCreate, 0, len(immediatePlans)+len(deferredPlans))
	allCreatePlans = append(allCreatePlans, immediatePlans...)
	allCreatePlans = append(allCreatePlans, deferredPlans...)

	propagated := true
	for propagated {
		propagated = false

		for _, cp := range allCreatePlans {
			if cp.skipped {
				continue
			}
			if blockedParent, hit := findSkippedCreatedParent(in, allEntries, srcScope, cp.entry, cp.entry.src.ForeignKeys, skippedCreatedSet); hit {
				reason := fmt.Sprintf("表 %s 的外键依赖新增父表 %s，但父表已跳过创建，已跳过建表", cp.entry.src.Table, blockedParent)
				cp.skipped = true
				cp.skipSQL = fmt.Sprintf("-- [跳过创建表 %s] %s", sanitizeCommentInline(cp.entry.src.Table), sanitizeCommentInline(reason))
				cp.sqlText = ""
				cp.warnings = nil
				cp.deferredFKs = nil
				cp.deferredFKSQL = ""
				cp.deferredFKWarns = nil
				cp.unsupported = []string{reason}
				cp.resWarnings = []string{reason}
				skippedCreatedSet[cp.entry] = true
				propagated = true
				continue
			}
			if blockedParent, hit := findSkippedModifiedParent(in, allEntries, srcScope, cp.entry, cp.entry.src.ForeignKeys, skippedModifiedSet); hit {
				reason := fmt.Sprintf("表 %s 的外键依赖父表 %s 的新增约束，但父表因循环依赖或不支持变更已被跳过，已跳过建表", cp.entry.src.Table, blockedParent)
				cp.skipped = true
				cp.skipSQL = fmt.Sprintf("-- [跳过创建表 %s] %s", sanitizeCommentInline(cp.entry.src.Table), sanitizeCommentInline(reason))
				cp.sqlText = ""
				cp.warnings = nil
				cp.deferredFKs = nil
				cp.deferredFKSQL = ""
				cp.deferredFKWarns = nil
				cp.unsupported = []string{reason}
				cp.resWarnings = []string{reason}
				skippedCreatedSet[cp.entry] = true
				propagated = true
			}
		}

		for _, mp := range modifyPlans {
			if mp.skipped {
				continue
			}
			if blockedParent, hit := findSkippedCreatedParent(in, allEntries, srcScope, mp.entry, mp.entry.src.ForeignKeys, skippedCreatedSet); hit {
				reason := fmt.Sprintf("表 %s 的外键依赖新增父表 %s，但父表已跳过创建，已跳过表修改", mp.entry.dst.Table, blockedParent)
				mp.skipped = true
				mp.skipSQL = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(mp.entry.dst.Table), sanitizeCommentInline(reason))
				mp.sqlText = ""
				mp.rebuild = false
				mp.warnings = nil
				mp.deferredFKs = nil
				mp.deferredFKSQL = ""
				mp.deferredFKWarns = nil
				mp.unsupported = []string{reason}
				mp.resWarnings = []string{reason}
				skippedModifiedSet[mp.entry] = true
				propagated = true
				continue
			}
			fksToCheck := mp.changedFKs
			if in.TargetEngine == dto.EngineSQLite {
				fksToCheck = mp.entry.src.ForeignKeys
			}
			if blockedParent, hit := findSkippedModifiedParent(in, allEntries, srcScope, mp.entry, fksToCheck, skippedModifiedSet); hit {
				reason := fmt.Sprintf("表 %s 的外键依赖父表 %s 的新增约束，但父表因循环依赖或不支持变更已被跳过，已跳过表修改", mp.entry.dst.Table, blockedParent)
				mp.skipped = true
				mp.skipSQL = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(mp.entry.dst.Table), sanitizeCommentInline(reason))
				mp.sqlText = ""
				mp.rebuild = false
				mp.warnings = nil
				mp.deferredFKs = nil
				mp.deferredFKSQL = ""
				mp.deferredFKWarns = nil
				mp.unsupported = []string{reason}
				mp.resWarnings = []string{reason}
				skippedModifiedSet[mp.entry] = true
				propagated = true
				continue
			}
			if blockedChild, hit := findSkippedModifiedChildHoldingDroppedKey(in, allEntries, dstScope, mp.entry, skippedModifiedSet); hit {
				reason := fmt.Sprintf("子表 %s 当前外键仍依赖表 %s 待移除的约束，但子表修改已被跳过，已跳过表修改", blockedChild, mp.entry.dst.Table)
				mp.skipped = true
				mp.skipSQL = fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(mp.entry.dst.Table), sanitizeCommentInline(reason))
				mp.sqlText = ""
				mp.rebuild = false
				mp.warnings = nil
				mp.deferredFKs = nil
				mp.deferredFKSQL = ""
				mp.deferredFKWarns = nil
				mp.unsupported = []string{reason}
				mp.resWarnings = []string{reason}
				skippedModifiedSet[mp.entry] = true
				propagated = true
			}
		}
	}

	// =========================================================================
	// Phase C: Publish finalized plans to res.Tables, res.Warnings, and sections.
	// =========================================================================

	var deferredFKJobs []deferredFKJob

	// 1. CREATE TABLE for immediate only_in_source tables in FK dependency order.
	if len(immediatePlans) > 0 {
		var createBlocks []string
		for _, cp := range immediatePlans {
			idx := cp.entry.itemIdx
			if cp.skipped {
				res.Tables[idx].SyncSQL = cp.skipSQL
				res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, cp.warnings...)
				res.Tables[idx].UnsupportedReasons = appendUniqueStrings(res.Tables[idx].UnsupportedReasons, cp.unsupported...)
				res.Warnings = appendUniqueStrings(res.Warnings, cp.resWarnings...)
				if cp.skipSQL != "" {
					createBlocks = append(createBlocks, cp.skipSQL)
				}
				continue
			}
			res.Tables[idx].SyncSQL = cp.sqlText
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, cp.warnings...)
			if len(cp.deferredFKs) > 0 {
				deferredFKJobs = append(deferredFKJobs, deferredFKJob{
					entryIdx:  idx,
					tableName: cp.entry.src.Table,
					sqlText:   cp.deferredFKSQL,
					warnings:  cp.deferredFKWarns,
				})
			}
			if cp.sqlText != "" {
				createBlocks = append(createBlocks, cp.sqlText)
			}
		}
		if len(createBlocks) > 0 {
			sections = append(sections, "-- ============================================================\n-- 1. 新增源库独有表 (按外键依赖顺序)\n-- ============================================================\n\n"+strings.Join(createBlocks, "\n\n"))
		}
	}

	// 2. ALTER TABLE / SQLite safe rebuild for modified tables.
	if len(modifyPlans) > 0 {
		var alterBlocks []string
		for _, mp := range modifyPlans {
			idx := mp.entry.itemIdx
			if mp.skipped {
				res.Tables[idx].SyncSQL = mp.skipSQL
				res.Tables[idx].RequiresRebuild = false
				res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, mp.warnings...)
				res.Tables[idx].UnsupportedReasons = appendUniqueStrings(res.Tables[idx].UnsupportedReasons, mp.unsupported...)
				res.Warnings = appendUniqueStrings(res.Warnings, mp.resWarnings...)
				if mp.skipSQL != "" {
					alterBlocks = append(alterBlocks, mp.skipSQL)
				}
				continue
			}
			res.Tables[idx].SyncSQL = mp.sqlText
			res.Tables[idx].RequiresRebuild = mp.rebuild
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, mp.warnings...)
			if len(mp.deferredFKs) > 0 {
				deferredFKJobs = append(deferredFKJobs, deferredFKJob{
					entryIdx:  idx,
					tableName: mp.entry.dst.Table,
					sqlText:   mp.deferredFKSQL,
					warnings:  mp.deferredFKWarns,
				})
			}
			if mp.sqlText != "" {
				alterBlocks = append(alterBlocks, mp.sqlText)
			}
		}
		if len(alterBlocks) > 0 {
			sections = append(sections, "-- ============================================================\n-- 2. 修改存在结构差异的表\n-- ============================================================\n\n"+strings.Join(alterBlocks, "\n\n"))
		}
	}

	// 2b (SQLite). Deferred CREATE TABLE for only_in_source child tables whose parent constraints are added in Section 2.
	if len(deferredPlans) > 0 {
		var deferredBlocks []string
		for _, cp := range deferredPlans {
			idx := cp.entry.itemIdx
			if cp.skipped {
				res.Tables[idx].SyncSQL = cp.skipSQL
				res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, cp.warnings...)
				res.Tables[idx].UnsupportedReasons = appendUniqueStrings(res.Tables[idx].UnsupportedReasons, cp.unsupported...)
				res.Warnings = appendUniqueStrings(res.Warnings, cp.resWarnings...)
				if cp.skipSQL != "" {
					deferredBlocks = append(deferredBlocks, cp.skipSQL)
				}
				continue
			}
			res.Tables[idx].SyncSQL = cp.sqlText
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, cp.warnings...)
			res.Tables[idx].SyncWarnings = appendUniqueStrings(res.Tables[idx].SyncWarnings, "该表外键依赖已修改父表的新增约束，已延后至父表重建完成后创建")
			if cp.sqlText != "" {
				deferredBlocks = append(deferredBlocks, cp.sqlText)
			}
		}
		if len(deferredBlocks) > 0 {
			sections = append(sections, "-- ============================================================\n-- 2b. 延迟创建依赖已修改父表约束的新增表 (按外键依赖顺序)\n-- ============================================================\n\n"+strings.Join(deferredBlocks, "\n\n"))
		}
	}

	// 2b (non-SQLite). Deferred ALTER TABLE ADD CONSTRAINT FOREIGN KEY after Section 2 parent alterations.
	if len(deferredFKJobs) > 0 {
		var fkBlocks []string
		for _, job := range deferredFKJobs {
			res.Tables[job.entryIdx].SyncWarnings = appendUniqueStrings(res.Tables[job.entryIdx].SyncWarnings, job.warnings...)
			res.Tables[job.entryIdx].SyncWarnings = appendUniqueStrings(res.Tables[job.entryIdx].SyncWarnings, "部分外键依赖已修改父表的新增主键或唯一约束，已延后至父表变更后添加")
			if job.sqlText != "" {
				if res.Tables[job.entryIdx].SyncSQL != "" {
					res.Tables[job.entryIdx].SyncSQL += "\n\n" + job.sqlText
				} else {
					res.Tables[job.entryIdx].SyncSQL = job.sqlText
				}
				fkBlocks = append(fkBlocks, job.sqlText)
			}
		}
		if len(fkBlocks) > 0 {
			sections = append(sections, "-- ============================================================\n-- 2b. 延迟添加依赖已修改父表约束的外键\n-- ============================================================\n\n"+strings.Join(fkBlocks, "\n\n"))
		}
	}

	// 3. Commented DROP safety notes for only_in_target tables (NEVER auto-dropped silently).
	if len(onlyInTargetEntries) > 0 {
		var dropNotes []string
		for _, e := range onlyInTargetEntries {
			note := buildDropCommentSQL(in.TargetEngine, in.TargetDatabase, in.TargetSchema, e.dst.Table)
			res.Tables[e.itemIdx].SyncSQL = note
			res.Tables[e.itemIdx].SyncWarnings = appendUniqueStrings(res.Tables[e.itemIdx].SyncWarnings, "仅目标库存在的表默认以注释形式提示，不会自动生成可执行 DROP 语句")
			dropNotes = append(dropNotes, note)
		}
		if len(dropNotes) > 0 {
			sections = append(sections, "-- ============================================================\n-- 3. 仅目标库存在的表 (安全提示: 默认注释，请人工确认后处理)\n-- ============================================================\n\n"+strings.Join(dropNotes, "\n\n"))
		}
	}

	// 4. Optional informational note for unsupported tables skipped from sync SQL.
	if len(unsupportedEntries) > 0 {
		var skipLines []string
		for _, e := range unsupportedEntries {
			item := res.Tables[e.itemIdx]
			skipLines = append(skipLines, fmt.Sprintf("-- [已跳过不支持的表] %s: %s", sanitizeCommentInline(item.TableName), sanitizeCommentInline(strings.Join(item.UnsupportedReasons, "; "))))
		}
		if len(skipLines) > 0 {
			sections = append(sections, "-- ============================================================\n-- 4. 已跳过的不支持对象\n-- ============================================================\n\n"+strings.Join(skipLines, "\n"))
		}
	}

	res.SyncSQL = strings.Join(sections, "\n\n")
}

// matchSchemaTables pairs source and target tables without ever overwriting distinct catalog identifiers.
// Pass 1 matches exact names; Pass 2 performs case-folded fallback ONLY when case folding is allowed
// AND strictly 1 unmatched source and 1 unmatched target share the folded key without colliding with an
// exact match. Otherwise every distinct table is preserved and ambiguous case-variant groups are reported.
func matchSchemaTables(in CompareInput) ([]matchedTableEntry, [][]string) {
	allowFold := identFoldAllowed(in.SourceEngine, in.TargetEngine)

	var srcList []*dto.TableDesignSpec
	srcSeen := make(map[string]bool, len(in.SourceTables))
	for _, s := range in.SourceTables {
		if s == nil || srcSeen[s.Table] {
			continue
		}
		srcSeen[s.Table] = true
		srcList = append(srcList, s)
	}

	var dstList []*dto.TableDesignSpec
	dstSeen := make(map[string]bool, len(in.TargetTables))
	for _, d := range in.TargetTables {
		if d == nil || dstSeen[d.Table] {
			continue
		}
		dstSeen[d.Table] = true
		dstList = append(dstList, d)
	}

	unsupByExact := make(map[string][]string)
	var unsupOrder []string
	for _, u := range in.Unsupported {
		if _, exists := unsupByExact[u.TableName]; !exists {
			unsupOrder = append(unsupOrder, u.TableName)
		}
		unsupByExact[u.TableName] = appendUniqueStrings(unsupByExact[u.TableName], formatUnsupportedWithSide(u.Side, u.Reasons)...)
	}
	consumedUnsup := make(map[string]bool)

	dstIdxByExact := make(map[string]int, len(dstList))
	for j, d := range dstList {
		dstIdxByExact[d.Table] = j
	}

	srcMatched := make([]bool, len(srcList))
	dstMatched := make([]bool, len(dstList))
	exactFoldNames := make(map[string][]string)

	var entries []matchedTableEntry

	// Pass 1: exact table name matches.
	for i, s := range srcList {
		if j, ok := dstIdxByExact[s.Table]; ok && !dstMatched[j] {
			srcMatched[i] = true
			dstMatched[j] = true
			var unsup []string
			if u, has := unsupByExact[s.Table]; has {
				unsup = appendUniqueStrings(unsup, u...)
				consumedUnsup[s.Table] = true
			}
			entries = append(entries, matchedTableEntry{
				displayName: s.Table,
				src:         s,
				dst:         dstList[j],
				unsupported: unsup,
			})
			fk := strings.ToLower(s.Table)
			exactFoldNames[fk] = appendUniqueStrings(exactFoldNames[fk], s.Table)
		}
	}

	var ambiguousGroups [][]string

	// Pass 2: unambiguous 1-to-1 case-fold fallback (when engine / cross-engine permits folding).
	if allowFold {
		unmatchedSrcByFold := make(map[string][]int)
		unmatchedDstByFold := make(map[string][]int)
		foldKeysSet := make(map[string]bool)

		for i, s := range srcList {
			if srcMatched[i] {
				continue
			}
			fk := strings.ToLower(s.Table)
			unmatchedSrcByFold[fk] = append(unmatchedSrcByFold[fk], i)
			foldKeysSet[fk] = true
		}
		for j, d := range dstList {
			if dstMatched[j] {
				continue
			}
			fk := strings.ToLower(d.Table)
			unmatchedDstByFold[fk] = append(unmatchedDstByFold[fk], j)
			foldKeysSet[fk] = true
		}

		foldKeys := make([]string, 0, len(foldKeysSet))
		for fk := range foldKeysSet {
			foldKeys = append(foldKeys, fk)
		}
		sort.Strings(foldKeys)

		for _, fk := range foldKeys {
			sIdxs := unmatchedSrcByFold[fk]
			dIdxs := unmatchedDstByFold[fk]
			hasExact := len(exactFoldNames[fk]) > 0

			if len(sIdxs) == 1 && len(dIdxs) == 1 && !hasExact {
				si, dj := sIdxs[0], dIdxs[0]
				srcMatched[si] = true
				dstMatched[dj] = true
				var unsup []string
				if u, has := unsupByExact[srcList[si].Table]; has {
					unsup = appendUniqueStrings(unsup, u...)
					consumedUnsup[srcList[si].Table] = true
				}
				if u, has := unsupByExact[dstList[dj].Table]; has {
					unsup = appendUniqueStrings(unsup, u...)
					consumedUnsup[dstList[dj].Table] = true
				}
				entries = append(entries, matchedTableEntry{
					displayName: srcList[si].Table,
					src:         srcList[si],
					dst:         dstList[dj],
					unsupported: unsup,
				})
				continue
			}

			// Check if multiple distinct case variants coexist across unmatched/exact entries.
			var distinct []string
			distinct = appendUniqueStrings(distinct, exactFoldNames[fk]...)
			for _, si := range sIdxs {
				distinct = appendUniqueStrings(distinct, srcList[si].Table)
			}
			for _, dj := range dIdxs {
				distinct = appendUniqueStrings(distinct, dstList[dj].Table)
			}
			if len(distinct) > 1 {
				sort.Strings(distinct)
				ambiguousGroups = append(ambiguousGroups, distinct)
			}
		}
	}

	// Pass 3: remaining unmatched source tables, target tables, and standalone unsupported tables.
	for i, s := range srcList {
		if srcMatched[i] {
			continue
		}
		var unsup []string
		if u, has := unsupByExact[s.Table]; has {
			unsup = appendUniqueStrings(unsup, u...)
			consumedUnsup[s.Table] = true
		}
		entries = append(entries, matchedTableEntry{
			displayName: s.Table,
			src:         s,
			unsupported: unsup,
		})
	}
	for j, d := range dstList {
		if dstMatched[j] {
			continue
		}
		var unsup []string
		if u, has := unsupByExact[d.Table]; has {
			unsup = appendUniqueStrings(unsup, u...)
			consumedUnsup[d.Table] = true
		}
		entries = append(entries, matchedTableEntry{
			displayName: d.Table,
			dst:         d,
			unsupported: unsup,
		})
	}
	for _, name := range unsupOrder {
		if consumedUnsup[name] {
			continue
		}
		entries = append(entries, matchedTableEntry{
			displayName: name,
			unsupported: unsupByExact[name],
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		li := strings.ToLower(entries[i].displayName)
		lj := strings.ToLower(entries[j].displayName)
		if li != lj {
			return li < lj
		}
		return entries[i].displayName < entries[j].displayName
	})

	return entries, ambiguousGroups
}

// matchDistinctPairs performs exact-first matching between source and target slices without ever
// overwriting distinct identifiers on the same side. When allowFold is true, remaining unmatched
// items fall back to case-insensitive matching ONLY when strictly 1 unmatched source and 1 unmatched
// target share the folded key and no exact match already claimed that folded key.
func matchDistinctPairs(srcNames, dstNames []string, allowFold bool) (srcToDst []int, dstMatched []bool) {
	srcToDst = make([]int, len(srcNames))
	for i := range srcToDst {
		srcToDst[i] = -1
	}
	dstMatched = make([]bool, len(dstNames))

	dstByExact := make(map[string][]int, len(dstNames))
	for j, dn := range dstNames {
		dstByExact[dn] = append(dstByExact[dn], j)
	}
	exactFolded := make(map[string]bool)

	// Pass 1: exact matches.
	for i, sn := range srcNames {
		if cands, ok := dstByExact[sn]; ok {
			for _, j := range cands {
				if !dstMatched[j] {
					srcToDst[i] = j
					dstMatched[j] = true
					exactFolded[strings.ToLower(sn)] = true
					break
				}
			}
		}
	}

	if !allowFold {
		return srcToDst, dstMatched
	}

	// Pass 2: unambiguous 1-to-1 case-fold fallback.
	unmatchedSrc := make(map[string][]int)
	unmatchedDst := make(map[string][]int)
	for i, sn := range srcNames {
		if srcToDst[i] >= 0 {
			continue
		}
		fk := strings.ToLower(sn)
		unmatchedSrc[fk] = append(unmatchedSrc[fk], i)
	}
	for j, dn := range dstNames {
		if dstMatched[j] {
			continue
		}
		fk := strings.ToLower(dn)
		unmatchedDst[fk] = append(unmatchedDst[fk], j)
	}
	for fk, sIdxs := range unmatchedSrc {
		dIdxs := unmatchedDst[fk]
		if len(sIdxs) == 1 && len(dIdxs) == 1 && !exactFolded[fk] {
			srcToDst[sIdxs[0]] = dIdxs[0]
			dstMatched[dIdxs[0]] = true
		}
	}
	return srcToDst, dstMatched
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
	item.FKDiffs = diffForeignKeys(in.SourceEngine, in.TargetEngine, srcScope, dstScope, src.Table, dst.Table, src.ForeignKeys, dst.ForeignKeys)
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
	srcNames := make([]string, len(srcCols))
	for i, c := range srcCols {
		srcNames[i] = c.Name
	}
	dstNames := make([]string, len(dstCols))
	for j, c := range dstCols {
		dstNames[j] = c.Name
	}

	srcToDst, dstMatched := matchDistinctPairs(srcNames, dstNames, identFoldAllowed(srcEngine, dstEngine))
	var diffs []dto.ColumnDiff

	for i, sc := range srcCols {
		dj := srcToDst[i]
		if dj < 0 {
			cp := cloneDesignerColumn(sc)
			diffs = append(diffs, dto.ColumnDiff{
				Name:   sc.Name,
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}
		dc := dstCols[dj]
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

	for j, dc := range dstCols {
		if dstMatched[j] {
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

	// 1. Named indexes matched via exact-first + unambiguous 1-to-1 case-fold fallback.
	srcNames := make([]string, len(srcNamed))
	for i, idx := range srcNamed {
		srcNames[i] = idx.Name
	}
	dstNames := make([]string, len(dstNamed))
	for j, idx := range dstNamed {
		dstNames[j] = idx.Name
	}
	srcToDst, dstMatched := matchDistinctPairs(srcNames, dstNames, identFoldAllowed(srcEngine, dstEngine))

	for i, si := range srcNamed {
		dj := srcToDst[i]
		if dj < 0 {
			cp := cloneDesignerIndex(si)
			diffs = append(diffs, dto.IndexDiff{
				Name:   si.Name,
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}
		di := dstNamed[dj]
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
	for j, di := range dstNamed {
		if dstMatched[j] {
			continue
		}
		cp := cloneDesignerIndex(di)
		diffs = append(diffs, dto.IndexDiff{
			Name:   di.Name,
			Kind:   dto.SchemaDiffChangeRemoved,
			Target: &cp,
		})
	}

	// 2. SQLite inline UNIQUE autoindexes matched structurally by length-prefixed (Unique, Columns).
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

// autoIndexSig encodes (Unique, len(Columns), length-prefixed column keys) so composite column
// boundaries are unambiguous (e.g. UNIQUE("a,b") never collides with UNIQUE(a, b)).
func autoIndexSig(srcEngine, dstEngine dto.EngineType, idx dto.DesignerIndex) string {
	var sb strings.Builder
	if idx.Unique {
		sb.WriteString("1:")
	} else {
		sb.WriteString("0:")
	}
	sb.WriteString(strconv.Itoa(len(idx.Columns)))
	for _, c := range idx.Columns {
		k := identMatchKey(srcEngine, dstEngine, c)
		sb.WriteByte('|')
		sb.WriteString(strconv.Itoa(len(k)))
		sb.WriteByte(':')
		sb.WriteString(k)
	}
	return sb.String()
}

// --- Foreign Key Diff ---

// refSchemaKey distinguishes local-schema/local-database references from external schema names
// without relying on a string sentinel that could collide with a literal schema name.
type refSchemaKey struct {
	local bool
	key   string
}

func effectiveRefSchemaKey(srcEngine, dstEngine dto.EngineType, ownScope, refSchema string) refSchemaKey {
	rs := strings.TrimSpace(refSchema)
	os := strings.TrimSpace(ownScope)
	if rs == "" || (os != "" && identMatchKey(srcEngine, dstEngine, rs) == identMatchKey(srcEngine, dstEngine, os)) {
		return refSchemaKey{local: true}
	}
	return refSchemaKey{local: false, key: identMatchKey(srcEngine, dstEngine, rs)}
}

func isLocalSelfRefFK(
	srcEngine, dstEngine dto.EngineType,
	ownScope, ownTable string,
	fk dto.DesignerForeignKey,
) bool {
	if ownTable == "" || fk.RefTable == "" {
		return false
	}
	if !effectiveRefSchemaKey(srcEngine, dstEngine, ownScope, fk.RefSchema).local {
		return false
	}
	return identMatchKey(srcEngine, dstEngine, fk.RefTable) == identMatchKey(srcEngine, dstEngine, ownTable)
}

func matchForeignKeyPairs(
	srcEngine, dstEngine dto.EngineType,
	srcScope, dstScope, srcTable, dstTable string,
	srcFKs, dstFKs []dto.DesignerForeignKey,
) (srcToDst []int, dstMatched []bool) {
	srcToDst = make([]int, len(srcFKs))
	for i := range srcToDst {
		srcToDst[i] = -1
	}
	dstMatched = make([]bool, len(dstFKs))

	// Pass 1a: named FKs matched via exact-first + unambiguous case-fold fallback.
	var namedSrcIdx, namedDstIdx []int
	var namedSrcNames, namedDstNames []string
	for i, sfk := range srcFKs {
		if strings.TrimSpace(sfk.Name) != "" {
			namedSrcIdx = append(namedSrcIdx, i)
			namedSrcNames = append(namedSrcNames, sfk.Name)
		}
	}
	for j, dfk := range dstFKs {
		if strings.TrimSpace(dfk.Name) != "" {
			namedDstIdx = append(namedDstIdx, j)
			namedDstNames = append(namedDstNames, dfk.Name)
		}
	}
	namedMatches, _ := matchDistinctPairs(namedSrcNames, namedDstNames, identFoldAllowed(srcEngine, dstEngine))
	for ni, djRel := range namedMatches {
		if djRel >= 0 {
			si := namedSrcIdx[ni]
			dj := namedDstIdx[djRel]
			srcToDst[si] = dj
			dstMatched[dj] = true
		}
	}

	// Pass 1b: exact structural match across ALL unnamed source FKs before any anchor fallback.
	for i, sfk := range srcFKs {
		if srcToDst[i] >= 0 || strings.TrimSpace(sfk.Name) != "" {
			continue
		}
		for j, dfk := range dstFKs {
			if dstMatched[j] || strings.TrimSpace(dfk.Name) != "" {
				continue
			}
			if len(compareFKFields(srcEngine, dstEngine, srcScope, dstScope, srcTable, dstTable, sfk, dfk)) == 0 {
				srcToDst[i] = j
				dstMatched[j] = true
				break
			}
		}
	}

	// Pass 2: anchor fallback (columns, refSchema, refTable, refColumns) for remaining unnamed FKs.
	for i, sfk := range srcFKs {
		if srcToDst[i] >= 0 || strings.TrimSpace(sfk.Name) != "" {
			continue
		}
		for j, dfk := range dstFKs {
			if dstMatched[j] || strings.TrimSpace(dfk.Name) != "" {
				continue
			}
			if fkAnchorEqual(srcEngine, dstEngine, srcScope, dstScope, srcTable, dstTable, sfk, dfk) {
				srcToDst[i] = j
				dstMatched[j] = true
				break
			}
		}
	}

	return srcToDst, dstMatched
}

func diffForeignKeys(
	srcEngine, dstEngine dto.EngineType,
	srcScope, dstScope, srcTable, dstTable string,
	srcFKs, dstFKs []dto.DesignerForeignKey,
) []dto.FKDiff {
	srcToDst, dstMatched := matchForeignKeyPairs(srcEngine, dstEngine, srcScope, dstScope, srcTable, dstTable, srcFKs, dstFKs)
	var diffs []dto.FKDiff

	for i, sfk := range srcFKs {
		dj := srcToDst[i]
		if dj < 0 {
			cp := cloneDesignerFK(sfk)
			diffs = append(diffs, dto.FKDiff{
				Name:   fkDisplayName(sfk),
				Kind:   dto.SchemaDiffChangeAdded,
				Source: &cp,
			})
			continue
		}
		dfk := dstFKs[dj]
		changes := compareFKFields(srcEngine, dstEngine, srcScope, dstScope, srcTable, dstTable, sfk, dfk)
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
		if dstMatched[j] {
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
	srcScope, dstScope, srcTable, dstTable string,
	a, b dto.DesignerForeignKey,
) bool {
	if !identSliceEqual(srcEngine, dstEngine, a.Columns, b.Columns) ||
		!identSliceEqual(srcEngine, dstEngine, a.RefColumns, b.RefColumns) {
		return false
	}
	aSelf := isLocalSelfRefFK(srcEngine, dstEngine, srcScope, srcTable, a)
	bSelf := isLocalSelfRefFK(srcEngine, dstEngine, dstScope, dstTable, b)
	if aSelf && bSelf {
		return true
	}
	if aSelf != bSelf {
		return false
	}
	return effectiveRefSchemaKey(srcEngine, dstEngine, srcScope, a.RefSchema) == effectiveRefSchemaKey(srcEngine, dstEngine, dstScope, b.RefSchema) &&
		identMatchKey(srcEngine, dstEngine, a.RefTable) == identMatchKey(srcEngine, dstEngine, b.RefTable)
}

func compareFKFields(
	srcEngine, dstEngine dto.EngineType,
	srcScope, dstScope, srcTable, dstTable string,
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

	aSelf := isLocalSelfRefFK(srcEngine, dstEngine, srcScope, srcTable, a)
	bSelf := isLocalSelfRefFK(srcEngine, dstEngine, dstScope, dstTable, b)
	if !(aSelf && bSelf) {
		sRefSchKey := effectiveRefSchemaKey(srcEngine, dstEngine, srcScope, a.RefSchema)
		tRefSchKey := effectiveRefSchemaKey(srcEngine, dstEngine, dstScope, b.RefSchema)
		if sRefSchKey != tRefSchKey {
			add("refSchema", strings.TrimSpace(a.RefSchema), strings.TrimSpace(b.RefSchema))
		}
		if aSelf != bSelf {
			sLabel := a.RefTable
			if aSelf {
				sLabel = a.RefTable + " (self)"
			}
			tLabel := b.RefTable
			if bSelf {
				tLabel = b.RefTable + " (self)"
			}
			add("refTable", sLabel, tLabel)
		} else if identMatchKey(srcEngine, dstEngine, a.RefTable) != identMatchKey(srcEngine, dstEngine, b.RefTable) {
			add("refTable", a.RefTable, b.RefTable)
		}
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

// --- Cross-Section FK Dependency Detection & Topological Sort ---

// tableSupportsFKTarget checks whether spec already defines a PRIMARY KEY or non-partial,
// non-expression, full-column UNIQUE index/constraint matching refCols as a column set.
func tableSupportsFKTarget(dialect dto.EngineType, spec *dto.TableDesignSpec, refCols []string) bool {
	if spec == nil || len(refCols) == 0 {
		return false
	}
	wantSet := make(map[string]bool, len(refCols))
	for _, rc := range refCols {
		k := identMatchKey(dialect, dialect, rc)
		if wantSet[k] {
			return false
		}
		wantSet[k] = true
	}

	// Check PRIMARY KEY column set.
	pkSet := make(map[string]bool)
	for _, col := range spec.Columns {
		if col.PrimaryKey {
			pkSet[identMatchKey(dialect, dialect, col.Name)] = true
		}
	}
	if len(pkSet) == len(wantSet) {
		allMatch := true
		for k := range wantSet {
			if !pkSet[k] {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}

	// Check non-partial, non-expression, full-column UNIQUE indexes/constraints.
	for _, idx := range spec.Indexes {
		if !idx.Unique || idx.IsExpression || strings.TrimSpace(idx.WhereClause) != "" {
			continue
		}
		if hasAnyPrefixLength(idx.PrefixLengths) || len(idx.Columns) != len(wantSet) {
			continue
		}
		idxSet := make(map[string]bool, len(idx.Columns))
		dup := false
		for _, c := range idx.Columns {
			k := identMatchKey(dialect, dialect, c)
			if idxSet[k] {
				dup = true
				break
			}
			idxSet[k] = true
		}
		if dup || len(idxSet) != len(wantSet) {
			continue
		}
		allMatch := true
		for k := range wantSet {
			if !idxSet[k] {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

func hasAnyPrefixLength(prefs []int) bool {
	for _, p := range prefs {
		if p > 0 {
			return true
		}
	}
	return false
}

// resolveSourceCatalogEntry resolves a source FK's RefTable against the FULL catalog
// before any subset/skip membership check, preventing case-folding an exact table (e.g. "orders")
// onto a differently cased subset member (e.g. skipped "Orders") on case-sensitive engines.
func resolveSourceCatalogEntry(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope string,
	fk dto.DesignerForeignKey,
) *matchedTableEntry {
	if fk.RefTable == "" || !effectiveRefSchemaKey(in.SourceEngine, in.TargetEngine, srcScope, fk.RefSchema).local {
		return nil
	}
	for _, e := range allEntries {
		if e != nil && e.src != nil && e.src.Table == fk.RefTable {
			return e
		}
	}
	for _, e := range allEntries {
		if e != nil && e.dst != nil && e.dst.Table == fk.RefTable {
			return e
		}
	}
	if !identFoldAllowed(in.SourceEngine, in.TargetEngine) {
		return nil
	}
	var match *matchedTableEntry
	for _, e := range allEntries {
		if e == nil {
			continue
		}
		if (e.src != nil && strings.EqualFold(e.src.Table, fk.RefTable)) ||
			(e.dst != nil && strings.EqualFold(e.dst.Table, fk.RefTable)) {
			if match != nil {
				return nil // ambiguous folded ref across distinct catalog tables
			}
			match = e
		}
	}
	return match
}

// resolveTargetCatalogEntry resolves a target FK's RefTable against the FULL catalog
// (prioritizing exact target names, then exact source names, then unambiguous case-fold).
func resolveTargetCatalogEntry(
	in CompareInput,
	allEntries []*matchedTableEntry,
	dstScope string,
	fk dto.DesignerForeignKey,
) *matchedTableEntry {
	if fk.RefTable == "" || !effectiveRefSchemaKey(in.TargetEngine, in.TargetEngine, dstScope, fk.RefSchema).local {
		return nil
	}
	for _, e := range allEntries {
		if e != nil && e.dst != nil && e.dst.Table == fk.RefTable {
			return e
		}
	}
	for _, e := range allEntries {
		if e != nil && e.src != nil && e.src.Table == fk.RefTable {
			return e
		}
	}
	if !identFoldAllowed(in.TargetEngine, in.TargetEngine) {
		return nil
	}
	var match *matchedTableEntry
	for _, e := range allEntries {
		if e == nil {
			continue
		}
		if (e.dst != nil && strings.EqualFold(e.dst.Table, fk.RefTable)) ||
			(e.src != nil && strings.EqualFold(e.src.Table, fk.RefTable)) {
			if match != nil {
				return nil // ambiguous folded ref across distinct catalog tables
			}
			match = e
		}
	}
	return match
}

func fkDependsOnModifiedParent(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope string,
	selfEntry *matchedTableEntry,
	fk dto.DesignerForeignKey,
	targetSet map[*matchedTableEntry]bool,
) (*matchedTableEntry, bool) {
	if len(targetSet) == 0 {
		return nil, false
	}
	refEntry := resolveSourceCatalogEntry(in, allEntries, srcScope, fk)
	if refEntry == nil || refEntry == selfEntry || !targetSet[refEntry] || refEntry.dst == nil {
		return nil, false
	}
	if tableSupportsFKTarget(in.TargetEngine, refEntry.dst, fk.RefColumns) {
		return nil, false
	}
	return refEntry, true
}

func findSkippedCreatedParent(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope string,
	selfEntry *matchedTableEntry,
	fks []dto.DesignerForeignKey,
	skippedCreatedSet map[*matchedTableEntry]bool,
) (string, bool) {
	if len(fks) == 0 || len(skippedCreatedSet) == 0 {
		return "", false
	}
	for _, fk := range fks {
		refEntry := resolveSourceCatalogEntry(in, allEntries, srcScope, fk)
		if refEntry == nil || refEntry == selfEntry || !skippedCreatedSet[refEntry] || refEntry.src == nil {
			continue
		}
		return refEntry.src.Table, true
	}
	return "", false
}

func findSkippedModifiedParent(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope string,
	selfEntry *matchedTableEntry,
	fks []dto.DesignerForeignKey,
	skippedModifiedSet map[*matchedTableEntry]bool,
) (string, bool) {
	if len(fks) == 0 || len(skippedModifiedSet) == 0 {
		return "", false
	}
	for _, fk := range fks {
		if refEntry, hit := fkDependsOnModifiedParent(in, allEntries, srcScope, selfEntry, fk, skippedModifiedSet); hit {
			return refEntry.dst.Table, true
		}
	}
	return "", false
}

func findSkippedModifiedChildHoldingDroppedKey(
	in CompareInput,
	allEntries []*matchedTableEntry,
	dstScope string,
	parentEntry *matchedTableEntry,
	skippedModifiedSet map[*matchedTableEntry]bool,
) (string, bool) {
	if parentEntry == nil || parentEntry.src == nil || parentEntry.dst == nil || len(skippedModifiedSet) == 0 {
		return "", false
	}
	for _, e := range allEntries {
		if e == nil || e == parentEntry || !skippedModifiedSet[e] || e.dst == nil {
			continue
		}
		for _, fk := range e.dst.ForeignKeys {
			refEntry := resolveTargetCatalogEntry(in, allEntries, dstScope, fk)
			if refEntry != parentEntry {
				continue
			}
			if tableSupportsFKTarget(in.TargetEngine, parentEntry.dst, fk.RefColumns) &&
				!tableSupportsFKTarget(in.TargetEngine, parentEntry.src, fk.RefColumns) {
				return e.dst.Table, true
			}
		}
	}
	return "", false
}

func partitionSQLiteDeferredCreates(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope string,
	entries []*matchedTableEntry,
	modifiedSet map[*matchedTableEntry]bool,
) (immediate, deferred []*matchedTableEntry) {
	if len(modifiedSet) == 0 || len(entries) == 0 {
		return entries, nil
	}
	isDeferred := make([]bool, len(entries))
	for i, e := range entries {
		for _, fk := range e.src.ForeignKeys {
			if _, hit := fkDependsOnModifiedParent(in, allEntries, srcScope, e, fk, modifiedSet); hit {
				isDeferred[i] = true
				break
			}
		}
	}

	// Transitive closure: if an only_in_source table references a deferred only_in_source table,
	// defer it as well so it is created after its deferred parent in Section 2b.
	idxByEntry := make(map[*matchedTableEntry]int, len(entries))
	for i, e := range entries {
		idxByEntry[e] = i
	}
	changed := true
	for changed {
		changed = false
		for i, e := range entries {
			if isDeferred[i] {
				continue
			}
			for _, fk := range e.src.ForeignKeys {
				refEntry := resolveSourceCatalogEntry(in, allEntries, srcScope, fk)
				if refEntry == nil {
					continue
				}
				if parentIdx, ok := idxByEntry[refEntry]; ok && parentIdx != i && isDeferred[parentIdx] {
					isDeferred[i] = true
					changed = true
					break
				}
			}
		}
	}

	for i, e := range entries {
		if isDeferred[i] {
			deferred = append(deferred, e)
		} else {
			immediate = append(immediate, e)
		}
	}
	return immediate, deferred
}

func topoSortCreateEntries(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope string,
	entries []*matchedTableEntry,
) ([]*matchedTableEntry, []string) {
	if len(entries) <= 1 {
		return append([]*matchedTableEntry(nil), entries...), nil
	}

	idxByEntry := make(map[*matchedTableEntry]int, len(entries))
	for i, e := range entries {
		idxByEntry[e] = i
	}

	inDegree := make([]int, len(entries))
	dependents := make([][]int, len(entries))

	for i, e := range entries {
		seenParent := make(map[int]bool)
		for _, fk := range e.src.ForeignKeys {
			refEntry := resolveSourceCatalogEntry(in, allEntries, srcScope, fk)
			if refEntry == nil {
				continue
			}
			pIdx, ok := idxByEntry[refEntry]
			if !ok || pIdx == i || seenParent[pIdx] {
				continue
			}
			seenParent[pIdx] = true
			dependents[pIdx] = append(dependents[pIdx], i)
			inDegree[i]++
		}
	}

	var ready []int
	for i := range entries {
		if inDegree[i] == 0 {
			ready = append(ready, i)
		}
	}
	sortEntryIndices(ready, entries)

	ordered := make([]*matchedTableEntry, 0, len(entries))
	visited := make([]bool, len(entries))

	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		visited[curr] = true
		ordered = append(ordered, entries[curr])

		for _, child := range dependents[curr] {
			inDegree[child]--
			if inDegree[child] == 0 {
				ready = append(ready, child)
			}
		}
		sortEntryIndices(ready, entries)
	}

	var cyclic []string
	if len(ordered) < len(entries) {
		var rem []int
		for i := range entries {
			if !visited[i] {
				rem = append(rem, i)
			}
		}
		sortEntryIndices(rem, entries)
		for _, i := range rem {
			ordered = append(ordered, entries[i])
			cyclic = append(cyclic, entries[i].src.Table)
		}
	}
	return ordered, cyclic
}

func topoSortModifiedSQLiteEntries(
	in CompareInput,
	allEntries []*matchedTableEntry,
	srcScope, dstScope string,
	entries []*matchedTableEntry,
) ([]*matchedTableEntry, map[*matchedTableEntry]bool, []string) {
	if len(entries) <= 1 {
		return append([]*matchedTableEntry(nil), entries...), nil, nil
	}

	idxByEntry := make(map[*matchedTableEntry]int, len(entries))
	for i, e := range entries {
		idxByEntry[e] = i
	}

	inDegree := make([]int, len(entries))
	adj := make([][]int, len(entries))
	edgeSeen := make(map[[2]int]bool)
	addEdge := func(before, after int) {
		if before == after {
			return
		}
		pair := [2]int{before, after}
		if edgeSeen[pair] {
			return
		}
		edgeSeen[pair] = true
		adj[before] = append(adj[before], after)
		inDegree[after]++
	}

	for childIdx, child := range entries {
		// Edge parent -> child: child adds/updates an FK referencing a modified parent whose dst lacks matching PK/UNIQUE.
		for _, fk := range child.src.ForeignKeys {
			parentEntry := resolveSourceCatalogEntry(in, allEntries, srcScope, fk)
			if parentEntry == nil {
				continue
			}
			parentIdx, ok := idxByEntry[parentEntry]
			if !ok || parentIdx == childIdx {
				continue
			}
			if !tableSupportsFKTarget(in.TargetEngine, parentEntry.dst, fk.RefColumns) {
				addEdge(parentIdx, childIdx)
			}
		}
		// Edge child -> parent: child currently holds an FK to a parent key that parent removes in src.
		for _, fk := range child.dst.ForeignKeys {
			parentEntry := resolveTargetCatalogEntry(in, allEntries, dstScope, fk)
			if parentEntry == nil {
				continue
			}
			parentIdx, ok := idxByEntry[parentEntry]
			if !ok || parentIdx == childIdx {
				continue
			}
			if !tableSupportsFKTarget(in.TargetEngine, parentEntry.src, fk.RefColumns) {
				addEdge(childIdx, parentIdx)
			}
		}
	}

	var ready []int
	for i := range entries {
		if inDegree[i] == 0 {
			ready = append(ready, i)
		}
	}
	sortEntryIndices(ready, entries)

	ordered := make([]*matchedTableEntry, 0, len(entries))
	visited := make([]bool, len(entries))
	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		visited[curr] = true
		ordered = append(ordered, entries[curr])
		for _, next := range adj[curr] {
			inDegree[next]--
			if inDegree[next] == 0 {
				ready = append(ready, next)
			}
		}
		sortEntryIndices(ready, entries)
	}

	var cyclic []string
	var cyclicSet map[*matchedTableEntry]bool
	if len(ordered) < len(entries) {
		cyclicSet = make(map[*matchedTableEntry]bool)
		var rem []int
		for i := range entries {
			if !visited[i] {
				rem = append(rem, i)
			}
		}
		sortEntryIndices(rem, entries)
		for _, i := range rem {
			ordered = append(ordered, entries[i])
			cyclicSet[entries[i]] = true
			cyclic = append(cyclic, entries[i].dst.Table)
		}
	}
	return ordered, cyclicSet, cyclic
}

func sortEntryIndices(indices []int, entries []*matchedTableEntry) {
	sort.Slice(indices, func(i, j int) bool {
		ni := entries[indices[i]].src.Table
		nj := entries[indices[j]].src.Table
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

func buildDeferredFKsSyncSQL(in CompareInput, adaptedBase dto.TableDesignSpec, deferredFKs []dto.DesignerForeignKey) (string, []string, []string) {
	orig := cloneTableDesignSpec(&adaptedBase)
	for i := range orig.Columns {
		orig.Columns[i].OriginalName = orig.Columns[i].Name
	}
	for i := range orig.Indexes {
		orig.Indexes[i].OriginalName = orig.Indexes[i].Name
	}
	for i := range orig.ForeignKeys {
		orig.ForeignKeys[i].OriginalName = orig.ForeignKeys[i].Name
	}
	for i := range orig.Checks {
		orig.Checks[i].OriginalName = orig.Checks[i].Name
	}

	draft := cloneTableDesignSpec(&orig)
	for _, rawFK := range deferredFKs {
		fk := cloneDesignerFK(rawFK)
		fk.OriginalName = ""
		fk.RefSchema = rewriteFKRefSchema(
			in.SourceEngine, in.TargetEngine,
			in.SourceDatabase, in.SourceSchema,
			in.TargetDatabase, in.TargetSchema,
			fk.RefSchema,
		)
		draft.ForeignKeys = append(draft.ForeignKeys, fk)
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
		OriginalTable:  orig.Table,
		Original:       &orig,
		Draft:          draft,
		TargetSnapshot: snap,
		ReadOnly:       false,
	})
	if err != nil {
		return "", nil, []string{err.Error()}
	}
	if len(built.Plan.UnsupportedReasons) > 0 {
		return fmt.Sprintf("-- [跳过延迟外键 %s] %s", sanitizeCommentInline(orig.Table), sanitizeCommentInline(strings.Join(built.Plan.UnsupportedReasons, "; "))),
			built.Plan.Warnings,
			built.Plan.UnsupportedReasons
	}
	body := renderBuiltPlanSQL(in.TargetEngine, built)
	if body == "" {
		return "", built.Plan.Warnings, nil
	}
	header := fmt.Sprintf("-- 延迟添加表 %s 的外键约束", sanitizeCommentInline(orig.Table))
	return header + "\n" + body, built.Plan.Warnings, nil
}

func buildAlterSyncSQL(in CompareInput, src, dst *dto.TableDesignSpec) (string, bool, []string, []string) {
	draft, adaptWarnings, adaptUnsupported := adaptSourceForTargetAlter(in, src, dst)
	if len(adaptUnsupported) > 0 {
		return fmt.Sprintf("-- [跳过修改表 %s] %s", sanitizeCommentInline(dst.Table), sanitizeCommentInline(strings.Join(adaptUnsupported, "; "))),
			false,
			adaptWarnings,
			adaptUnsupported
	}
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

func adaptSourceForTargetAlter(in CompareInput, src, dst *dto.TableDesignSpec) (dto.TableDesignSpec, []string, []string) {
	var warnings []string
	var unsupported []string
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

	// Match columns via exact-first + unambiguous 1-to-1 case-fold fallback.
	srcColNames := make([]string, len(src.Columns))
	for i, sc := range src.Columns {
		srcColNames[i] = sc.Name
	}
	dstColNames := make([]string, len(dst.Columns))
	for j, dc := range dst.Columns {
		dstColNames[j] = dc.Name
	}
	colMatches, _ := matchDistinctPairs(srcColNames, dstColNames, identFoldAllowed(in.SourceEngine, in.TargetEngine))
	dstColOrderByExact := make(map[string]int, len(dst.Columns))
	for j, dc := range dst.Columns {
		dstColOrderByExact[dc.Name] = j
	}

	mappedCols := make([]dto.DesignerColumn, 0, len(src.Columns))
	for i, sc := range src.Columns {
		col := cloneDesignerColumn(sc)
		if dj := colMatches[i]; dj >= 0 {
			dc := dst.Columns[dj]
			col.OriginalName = dc.Name
			// On case-insensitive engines, avoid spurious case-only column rename when matched.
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
			pos := dstColOrderByExact[c.OriginalName]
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
				return dstColOrderByExact[surviving[i].OriginalName] < dstColOrderByExact[surviving[j].OriginalName]
			})
			mappedCols = append(surviving, added...)
			warnings = append(warnings, fmt.Sprintf("%s 不支持调整已有列顺序，同步 DDL 已按目标表列顺序保留既有列并将新增列追加至末尾", engineDisplayName(in.TargetEngine)))
		}
	}
	draft.Columns = mappedCols

	// Match non-primary indexes against target.
	var srcNamedIdxs, srcAutoIdxs []dto.DesignerIndex
	for _, si := range src.Indexes {
		if si.IsPrimary {
			continue
		}
		if isSQLiteAutoIndex(si) {
			srcAutoIdxs = append(srcAutoIdxs, si)
		} else {
			srcNamedIdxs = append(srcNamedIdxs, si)
		}
	}
	var dstNamedIdxs, dstAutoIdxs []dto.DesignerIndex
	for _, di := range dst.Indexes {
		if di.IsPrimary {
			continue
		}
		if isSQLiteAutoIndex(di) {
			dstAutoIdxs = append(dstAutoIdxs, di)
		} else {
			dstNamedIdxs = append(dstNamedIdxs, di)
		}
	}

	srcIdxNames := make([]string, len(srcNamedIdxs))
	for i, si := range srcNamedIdxs {
		srcIdxNames[i] = si.Name
	}
	dstIdxNames := make([]string, len(dstNamedIdxs))
	for j, di := range dstNamedIdxs {
		dstIdxNames[j] = di.Name
	}
	idxMatches, _ := matchDistinctPairs(srcIdxNames, dstIdxNames, identFoldAllowed(in.SourceEngine, in.TargetEngine))

	mappedIdxs := make([]dto.DesignerIndex, 0, len(srcNamedIdxs)+len(srcAutoIdxs))
	for i, si := range srcNamedIdxs {
		idx := cloneDesignerIndex(si)
		idx.OriginalName = ""
		idx.ConstraintName = ""
		if dj := idxMatches[i]; dj >= 0 {
			di := dstNamedIdxs[dj]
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
		mappedIdxs = append(mappedIdxs, idx)
	}
	usedAuto := make([]bool, len(dstAutoIdxs))
	for _, si := range srcAutoIdxs {
		idx := cloneDesignerIndex(si)
		idx.OriginalName = ""
		idx.ConstraintName = ""
		sig := autoIndexSig(in.SourceEngine, in.TargetEngine, si)
		for j, di := range dstAutoIdxs {
			if !usedAuto[j] && autoIndexSig(in.SourceEngine, in.TargetEngine, di) == sig {
				usedAuto[j] = true
				idx.OriginalName = di.Name
				idx.Name = di.Name
				break
			}
		}
		mappedIdxs = append(mappedIdxs, idx)
	}
	draft.Indexes = mappedIdxs

	// Match FKs against target (exact-first across all unnamed FKs before anchor fallback),
	// rewrite same-schema / same-database RefSchema, and rewrite local self-referencing RefTable -> dst.Table.
	srcScope := effectiveOwnerScope(in.SourceEngine, in.SourceDatabase, in.SourceSchema)
	dstScope := effectiveOwnerScope(in.TargetEngine, in.TargetDatabase, in.TargetSchema)
	fkMatches, _ := matchForeignKeyPairs(
		in.SourceEngine, in.TargetEngine,
		srcScope, dstScope, src.Table, dst.Table,
		src.ForeignKeys, dst.ForeignKeys,
	)
	mappedFKs := make([]dto.DesignerForeignKey, 0, len(src.ForeignKeys))
	for i, sfk := range src.ForeignKeys {
		fk := cloneDesignerFK(sfk)
		fk.OriginalName = ""
		srcIsSelf := isLocalSelfRefFK(in.SourceEngine, in.TargetEngine, srcScope, src.Table, sfk)
		fk.RefSchema = rewriteFKRefSchema(
			in.SourceEngine, in.TargetEngine,
			in.SourceDatabase, in.SourceSchema,
			in.TargetDatabase, in.TargetSchema,
			fk.RefSchema,
		)
		if srcIsSelf {
			fk.RefTable = dst.Table
		} else if isLocalSelfRefFK(in.SourceEngine, in.TargetEngine, dstScope, dst.Table, fk) {
			unsupported = append(unsupported, fmt.Sprintf(
				"源表外键 %s 引用外部表 %s，与目标表同名，自动同步会将其误转为自引用外键；请人工确认并调整外键目标",
				fkDisplayName(sfk), sfk.RefTable,
			))
		}
		if dj := fkMatches[i]; dj >= 0 {
			fk.OriginalName = dst.ForeignKeys[dj].Name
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

	return draft, warnings, unsupported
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

func newSQLiteFKGuardTableName() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("__hesper_fk_guard_%016x", time.Now().UnixNano())
	}
	return "__hesper_fk_guard_" + hex.EncodeToString(b[:])
}

func renderBuiltPlanSQL(dialect dto.EngineType, built *designer.BuiltPlan) string {
	if built == nil || len(built.ExecSteps) == 0 {
		return ""
	}
	var lines []string
	if dialect == dto.EngineSQLite && built.SQLiteRebuild {
		lines = append(lines,
			"-- 注意: 若重建事务仍处于活动状态时脚本中途失败，请先执行 ROLLBACK; 再执行 PRAGMA foreign_keys = ON; 与 PRAGMA foreign_key_check;",
			"-- 若已由 INSERT OR ROLLBACK 自动回滚结束事务，可直接执行 PRAGMA foreign_keys = ON; (或重新建立连接) 后再继续操作",
		)
		lines = append(lines, "PRAGMA foreign_keys = OFF;")
		lines = append(lines, "BEGIN IMMEDIATE;")
	}
	for _, st := range built.ExecSteps {
		if dialect == dto.EngineSQLite && st.Kind == designer.StepKindSQLiteFKCheck {
			// Plain PRAGMA foreign_key_check only returns rows without raising an error, so a standalone
			// script would proceed to COMMIT and persist orphan rows. This pure-SQLite guard uses a unique
			// temp table name so it never collides with pre-existing temp tables, and fails with CHECK +
			// OR ROLLBACK on the very first violation, aborting and rolling back the transaction!
			guardTbl := quoteIdent(dto.EngineSQLite, newSQLiteFKGuardTableName())
			lines = append(lines,
				fmt.Sprintf(`CREATE TEMP TABLE %s ("fk_violation" INTEGER NOT NULL CHECK ("fk_violation" = 0));`, guardTbl),
				fmt.Sprintf(`INSERT OR ROLLBACK INTO "temp".%s ("fk_violation") SELECT 1 FROM pragma_foreign_key_check LIMIT 1;`, guardTbl),
				fmt.Sprintf(`DROP TABLE "temp".%s;`, guardTbl),
			)
			continue
		}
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

func identFoldAllowed(srcEngine, dstEngine dto.EngineType) bool {
	if !AreEnginesCompatible(srcEngine, dstEngine) {
		return true
	}
	switch dstEngine {
	case dto.EngineMySQL, dto.EngineMariaDB, dto.EngineSQLite:
		return true
	default:
		return false
	}
}

func identMatchKey(srcEngine, dstEngine dto.EngineType, ident string) string {
	if identFoldAllowed(srcEngine, dstEngine) {
		return strings.ToLower(ident)
	}
	return ident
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
