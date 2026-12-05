package designer

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"hesper/internal/dto"
)

// ExecStepKind classifies how MigrationExecutor runs one PlannedStep.
type ExecStepKind string

const (
	StepKindSQL                ExecStepKind = "sql"
	StepKindSQLiteFKCheck      ExecStepKind = "sqlite_fk_check"
	StepKindSQLiteViewCheck    ExecStepKind = "sqlite_view_check"
	StepKindSQLiteTriggerCheck ExecStepKind = "sqlite_trigger_check"
)

// PlannedStep pairs a preview step shown to the user with the exact execution metadata
// consumed by MigrationExecutor (single source of truth between Preview and Apply).
type PlannedStep struct {
	Preview           dto.MigrationStepPreview
	Kind              ExecStepKind
	SQL               string
	Targets           []string
	CheckTable        string   // non-empty for StepKindSQLiteFKCheck
	CheckView         string   // non-empty for StepKindSQLiteViewCheck / StepKindSQLiteTriggerCheck
	CheckTrigger      string   // non-empty for StepKindSQLiteTriggerCheck
	CheckTriggerEvent string   // "INSERT" | "UPDATE" | "DELETE" for StepKindSQLiteTriggerCheck
	CheckTriggerCols  []string // optional UPDATE OF columns for StepKindSQLiteTriggerCheck
}

// BuiltPlan is the authoritative output of BuildPlan shared verbatim by PreviewTableDesign
// and ApplyTableDesign.
type BuiltPlan struct {
	Plan                  dto.TableDesignPlan
	ExecSteps             []PlannedStep
	SQLiteRebuild         bool
	SQLitePreserveAutoInc bool
	SQLiteOrigTable       string
	SQLiteNewTable        string
}

// PlanInput contains all inputs needed to produce a deterministic BuiltPlan.
type PlanInput struct {
	Dialect        dto.EngineType
	Database       string
	Schema         string
	Mode           string // dto.TableDesignModeCreate | dto.TableDesignModeAlter
	OriginalTable  string
	Original       *dto.TableDesignSpec // required in alter mode
	Draft          dto.TableDesignSpec
	TargetSnapshot dto.OperationTargetSnapshot
	ConnectionName string
	ReadOnly       bool
}

var (
	safeKeywordIdentRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	validFKActions     = map[string]bool{
		"":            true,
		"NO ACTION":   true,
		"RESTRICT":    true,
		"CASCADE":     true,
		"SET NULL":    true,
		"SET DEFAULT": true,
	}
	validOracleFKDelete = map[string]bool{
		"":          true,
		"NO ACTION": true,
		"CASCADE":   true,
		"SET NULL":  true,
	}
)

// BuildPlan computes the authoritative migration plan for either CREATE TABLE or ALTER TABLE
// across all 5 supported database engines (MySQL, MariaDB, PostgreSQL, SQLite, Oracle).
// Both PreviewTableDesign and ApplyTableDesign MUST call this single function.
func BuildPlan(in PlanInput) (*BuiltPlan, error) {
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode != dto.TableDesignModeCreate && mode != dto.TableDesignModeAlter {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("无效的表设计模式: %q", in.Mode), "")
	}
	if mode == dto.TableDesignModeAlter && in.Original == nil {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "修改表结构缺少原表元数据快照", "")
	}

	dialect := in.Dialect
	if dialect == "" {
		dialect = in.TargetSnapshot.Engine
	}
	if dialect == "" {
		dialect = in.Draft.Dialect
	}
	if dialect == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "无法识别目标数据库方言", "")
	}

	db := strings.TrimSpace(in.Database)
	if db == "" {
		db = strings.TrimSpace(in.TargetSnapshot.Database)
	}
	if db == "" {
		db = strings.TrimSpace(in.Draft.Database)
	}
	schema := strings.TrimSpace(in.Schema)
	if schema == "" {
		schema = strings.TrimSpace(in.TargetSnapshot.Schema)
	}
	if schema == "" {
		schema = strings.TrimSpace(in.Draft.Schema)
	}
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}

	origTable := in.OriginalTable
	if mode == dto.TableDesignModeAlter && strings.TrimSpace(origTable) == "" && in.Original != nil {
		origTable = in.Original.Table
	}

	draft := cloneTableDesignSpec(in.Draft)
	draft.Database = db
	draft.Schema = schema
	if strings.TrimSpace(draft.Table) == "" {
		draft.Table = ""
	}

	built := &BuiltPlan{
		Plan: dto.TableDesignPlan{
			Mode:           mode,
			Engine:         dialect,
			TargetSnapshot: in.TargetSnapshot,
			ConfirmTarget:  ComputeConfirmTarget(mode, origTable, draft.Table, db, schema, in.ConnectionName),
		},
	}
	if in.Original != nil {
		built.Plan.OriginalFingerprint = in.Original.Fingerprint
	}

	// Propagate any inspector-reported unsupported table features first (fail-closed on alter).
	if mode == dto.TableDesignModeAlter && in.Original != nil && len(in.Original.UnsupportedReasons) > 0 {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, in.Original.UnsupportedReasons...)
	}

	// Normalize column rename mappings and validate draft integrity before emitting any DDL.
	colMatches, renameMap, validationReasons := validateAndMatchDraft(dialect, mode, in.Original, &draft)
	if len(validationReasons) > 0 {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, validationReasons...)
	}

	if in.ReadOnly || in.TargetSnapshot.ReadOnly || (in.Original != nil && in.Original.ReadOnly) {
		built.Plan.Warnings = append(built.Plan.Warnings, "当前连接处于只读模式，仅支持查看表结构与 SQL 预览，无法应用变更")
	}

	if len(built.Plan.UnsupportedReasons) > 0 {
		built.Plan.Steps = []dto.MigrationStepPreview{}
		built.Plan.PlanAtomicity = defaultAtomicityForDialect(dialect, 0)
		built.Plan.CanApply = false
		return built, nil
	}

	switch mode {
	case dto.TableDesignModeCreate:
		planCreateTable(dialect, db, schema, draft, built)
	case dto.TableDesignModeAlter:
		switch dialect {
		case dto.EngineSQLite:
			planSQLiteAlterTable(origTable, in.Original, draft, colMatches, renameMap, built)
		case dto.EnginePostgres:
			planPostgresAlterTable(schema, origTable, in.Original, draft, colMatches, built)
		case dto.EngineMySQL, dto.EngineMariaDB:
			planMySQLAlterTable(dialect, db, origTable, in.Original, draft, colMatches, built)
		case dto.EngineOracle:
			planOracleAlterTable(schema, origTable, in.Original, draft, colMatches, built)
		default:
			// Fallback standard SQL (e.g. fake engine in pure unit tests).
			planPostgresAlterTable(schema, origTable, in.Original, draft, colMatches, built)
		}
	}

	if len(built.Plan.UnsupportedReasons) > 0 {
		built.ExecSteps = nil
		built.Plan.Steps = []dto.MigrationStepPreview{}
		built.Plan.PlanAtomicity = defaultAtomicityForDialect(dialect, 0)
		built.Plan.CanApply = false
		return built, nil
	}

	// Materialize 0-indexed MigrationStepPreview slice directly from ExecSteps (single source).
	previewSteps := make([]dto.MigrationStepPreview, len(built.ExecSteps))
	for i := range built.ExecSteps {
		built.ExecSteps[i].Preview.Index = i
		built.ExecSteps[i].Preview.SQL = built.ExecSteps[i].SQL
		previewSteps[i] = built.ExecSteps[i].Preview
	}
	built.Plan.Steps = previewSteps

	// Finalize CanApply: requires zero unsupported blockers, at least 1 step, and non-read-only.
	isRO := in.ReadOnly || in.TargetSnapshot.ReadOnly || (in.Original != nil && in.Original.ReadOnly)
	built.Plan.CanApply = !isRO && len(built.Plan.UnsupportedReasons) == 0 && len(built.ExecSteps) > 0
	if len(built.ExecSteps) == 0 && len(built.Plan.UnsupportedReasons) == 0 && mode == dto.TableDesignModeAlter {
		built.Plan.Warnings = append(built.Plan.Warnings, "未检测到需要执行的表结构变更")
	}

	return built, nil
}

// ComputeConfirmTarget computes the deterministic confirmation text required for red-production connections.
func ComputeConfirmTarget(mode, originalTable, draftTable, db, schema, connName string) string {
	tbl := draftTable
	if mode == dto.TableDesignModeAlter && strings.TrimSpace(originalTable) != "" {
		tbl = originalTable
	}
	if strings.TrimSpace(tbl) != "" {
		return tbl
	}
	if strings.TrimSpace(db) != "" {
		return strings.TrimSpace(db)
	}
	if strings.TrimSpace(schema) != "" {
		return strings.TrimSpace(schema)
	}
	return strings.TrimSpace(connName)
}

func defaultAtomicityForDialect(dialect dto.EngineType, stepCount int) dto.DDLAtomicity {
	switch dialect {
	case dto.EnginePostgres, dto.EngineSQLite:
		return dto.AtomicityTransactional
	case dto.EngineMySQL, dto.EngineMariaDB, dto.EngineOracle:
		if stepCount <= 1 {
			return dto.AtomicitySingleStmt
		}
		return dto.AtomicityNonAtomic
	default:
		return dto.AtomicityTransactional
	}
}

func cloneTableDesignSpec(in dto.TableDesignSpec) dto.TableDesignSpec {
	out := in
	out.Columns = make([]dto.DesignerColumn, len(in.Columns))
	for i, c := range in.Columns {
		cc := c
		if c.DefaultExpr != nil {
			v := *c.DefaultExpr
			cc.DefaultExpr = &v
		}
		out.Columns[i] = cc
	}
	out.Indexes = make([]dto.DesignerIndex, len(in.Indexes))
	for i, idx := range in.Indexes {
		ii := idx
		ii.Columns = append([]string(nil), idx.Columns...)
		if len(idx.PrefixLengths) > 0 {
			ii.PrefixLengths = append([]int(nil), idx.PrefixLengths...)
		}
		out.Indexes[i] = ii
	}
	out.ForeignKeys = make([]dto.DesignerForeignKey, len(in.ForeignKeys))
	for i, fk := range in.ForeignKeys {
		ff := fk
		ff.Columns = append([]string(nil), fk.Columns...)
		ff.RefColumns = append([]string(nil), fk.RefColumns...)
		if len(fk.OnDeleteColumns) > 0 {
			ff.OnDeleteColumns = append([]string(nil), fk.OnDeleteColumns...)
		}
		out.ForeignKeys[i] = ff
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

type columnMatch struct {
	draftIdx int
	origIdx  int // -1 for newly added column
	draft    dto.DesignerColumn
	orig     *dto.DesignerColumn
}

func identKey(dialect dto.EngineType, ident string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB, dto.EngineSQLite:
		return strings.ToLower(ident)
	default:
		return ident
	}
}

func identEqual(dialect dto.EngineType, a, b string) bool {
	return identKey(dialect, a) == identKey(dialect, b)
}

func validateIdent(dialect dto.EngineType, ident, label string) string {
	if strings.TrimSpace(ident) == "" {
		return fmt.Sprintf("%s不能为空", label)
	}
	if strings.ContainsRune(ident, '\x00') {
		return fmt.Sprintf("%s包含非法空字符", label)
	}
	if dialect == dto.EngineOracle {
		if strings.ContainsRune(ident, '"') {
			return fmt.Sprintf("Oracle %s不允许包含双引号字符 (\")", label)
		}
		if len(ident) > 128 {
			return fmt.Sprintf("Oracle %s长度超过 128 字节限制", label)
		}
	}
	return ""
}

func hasDefaultExpr(col dto.DesignerColumn) (string, bool) {
	if col.DefaultExpr == nil {
		return "", false
	}
	v := strings.TrimSpace(*col.DefaultExpr)
	if v == "" {
		return "", false
	}
	return v, true
}

func defaultExprEqual(a, b *string) bool {
	var sa, sb string
	if a != nil {
		sa = strings.TrimSpace(*a)
	}
	if b != nil {
		sb = strings.TrimSpace(*b)
	}
	return sa == sb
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

func validateAndMatchDraft(
	dialect dto.EngineType,
	mode string,
	orig *dto.TableDesignSpec,
	draft *dto.TableDesignSpec,
) ([]columnMatch, map[string]string, []string) {
	var reasons []string
	addReason := func(msg string) {
		if msg != "" {
			reasons = append(reasons, msg)
		}
	}

	if msg := validateIdent(dialect, draft.Table, "表名"); msg != "" {
		addReason(msg)
	}
	if dialect == dto.EngineOracle && strings.TrimSpace(draft.Schema) != "" {
		if msg := validateIdent(dialect, draft.Schema, "Schema 名称"); msg != "" {
			addReason(msg)
		}
	}

	if len(draft.Columns) == 0 {
		addReason("表至少需要包含一个列")
	}

	// Build lookup map of original columns when in alter mode.
	origByKey := make(map[string]int)
	if mode == dto.TableDesignModeAlter && orig != nil {
		for i, oc := range orig.Columns {
			origByKey[identKey(dialect, oc.Name)] = i
		}
	}

	seenColKeys := make(map[string]bool, len(draft.Columns))
	claimedOrigIdx := make(map[int]bool)
	matches := make([]columnMatch, 0, len(draft.Columns))
	renameMap := make(map[string]string) // identKey(oldName) -> newName
	autoIncCount := 0
	pkCols := 0

	// First pass: resolve explicit OriginalName references.
	explicitOrig := make([]int, len(draft.Columns))
	for i := range draft.Columns {
		explicitOrig[i] = -1
		draft.Columns[i].Name = strings.TrimSpace(draft.Columns[i].Name)
		draft.Columns[i].OriginalName = strings.TrimSpace(draft.Columns[i].OriginalName)
		draft.Columns[i].DataType = strings.TrimSpace(draft.Columns[i].DataType)
		draft.Columns[i].Charset = strings.TrimSpace(draft.Columns[i].Charset)
		draft.Columns[i].Collation = strings.TrimSpace(draft.Columns[i].Collation)
		draft.Columns[i].IdentityKind = strings.ToLower(strings.TrimSpace(draft.Columns[i].IdentityKind))
		draft.Columns[i].GeneratedExpr = strings.TrimSpace(draft.Columns[i].GeneratedExpr)

		c := draft.Columns[i]
		if msg := validateIdent(dialect, c.Name, fmt.Sprintf("第 %d 列名称", i+1)); msg != "" {
			addReason(msg)
		} else {
			key := identKey(dialect, c.Name)
			if seenColKeys[key] {
				addReason(fmt.Sprintf("存在重复列名: %s", c.Name))
			}
			seenColKeys[key] = true
		}
		if c.DataType == "" {
			addReason(fmt.Sprintf("列 %s 的数据类型不能为空", c.Name))
		}
		if c.PrimaryKey {
			pkCols++
		}
		if c.AutoIncrement || c.IdentityKind != "" {
			autoIncCount++
		}
		if c.IsGenerated && c.GeneratedExpr == "" {
			addReason(fmt.Sprintf("生成列 %s 缺少生成表达式", c.Name))
		}
		if c.Charset != "" && !safeKeywordIdentRe.MatchString(c.Charset) {
			addReason(fmt.Sprintf("列 %s 字符集名称无效: %s", c.Name, c.Charset))
		}
		if c.Collation != "" && dialect != dto.EnginePostgres && !safeKeywordIdentRe.MatchString(c.Collation) {
			addReason(fmt.Sprintf("列 %s 排序规则名称无效: %s", c.Name, c.Collation))
		}
		if c.IdentityKind != "" && c.IdentityKind != "always" && c.IdentityKind != "by_default" && c.IdentityKind != "by_default_on_null" {
			addReason(fmt.Sprintf("列 %s 的标识列类型无效: %s", c.Name, c.IdentityKind))
		}
		if dialect == dto.EnginePostgres && c.IdentityKind == "by_default_on_null" {
			addReason(fmt.Sprintf("PostgreSQL 列 %s 不支持 BY DEFAULT ON NULL 标识列", c.Name))
		}
		if dialect == dto.EnginePostgres && c.IsGenerated && !c.GeneratedStored {
			addReason(fmt.Sprintf("PostgreSQL 仅支持 STORED 生成列 (列 %s)", c.Name))
		}
		if dialect == dto.EngineOracle && c.IsGenerated && c.GeneratedStored {
			addReason(fmt.Sprintf("Oracle 仅支持 VIRTUAL 虚拟生成列 (列 %s)", c.Name))
		}

		if mode == dto.TableDesignModeAlter && orig != nil && c.OriginalName != "" {
			oi, ok := origByKey[identKey(dialect, c.OriginalName)]
			if !ok {
				addReason(fmt.Sprintf("列 %s 引用的原列名 %s 不存在", c.Name, c.OriginalName))
			} else if claimedOrigIdx[oi] {
				addReason(fmt.Sprintf("多个列同时映射到了同一个原列: %s", c.OriginalName))
			} else {
				explicitOrig[i] = oi
				claimedOrigIdx[oi] = true
			}
		}
	}

	// Second pass: match remaining columns without OriginalName by exact/dialect name.
	for i := range draft.Columns {
		c := draft.Columns[i]
		oi := explicitOrig[i]
		if oi == -1 && mode == dto.TableDesignModeAlter && orig != nil && c.OriginalName == "" && c.Name != "" {
			if idx, ok := origByKey[identKey(dialect, c.Name)]; ok && !claimedOrigIdx[idx] {
				oi = idx
				claimedOrigIdx[idx] = true
				draft.Columns[i].OriginalName = orig.Columns[idx].Name
				c = draft.Columns[i]
			}
		}

		var oc *dto.DesignerColumn
		if oi >= 0 && orig != nil {
			origCopy := orig.Columns[oi]
			oc = &origCopy
			if !identEqual(dialect, origCopy.Name, c.Name) {
				renameMap[identKey(dialect, origCopy.Name)] = c.Name
			}
			// Reject editing existing generated columns (or converting regular <-> generated).
			if origCopy.IsGenerated {
				if !c.IsGenerated ||
					!strings.EqualFold(strings.TrimSpace(origCopy.DataType), strings.TrimSpace(c.DataType)) ||
					strings.TrimSpace(origCopy.GeneratedExpr) != strings.TrimSpace(c.GeneratedExpr) ||
					origCopy.GeneratedStored != c.GeneratedStored ||
					origCopy.Nullable != c.Nullable ||
					origCopy.PrimaryKey != c.PrimaryKey ||
					origCopy.AutoIncrement != c.AutoIncrement ||
					!defaultExprEqual(origCopy.DefaultExpr, c.DefaultExpr) {
					addReason(fmt.Sprintf("暂不支持直接修改生成列 %s 的定义，请删除后重新创建", origCopy.Name))
				}
			} else if c.IsGenerated {
				addReason(fmt.Sprintf("暂不支持将普通列 %s 直接修改为生成列", origCopy.Name))
			}
		}

		matches = append(matches, columnMatch{
			draftIdx: i,
			origIdx:  oi,
			draft:    c,
			orig:     oc,
		})
	}

	// Reject column reordering / inserting new columns before existing columns on engines that do not support it.
	if mode == dto.TableDesignModeAlter && (dialect == dto.EnginePostgres || dialect == dto.EngineOracle) && hasColumnReordering(matches) {
		addReason(fmt.Sprintf("%s 不支持调整已有列顺序或在已有列之前插入新列；请保持原有列顺序并将新增列追加到末尾", dialectDisplayName(dialect)))
	}

	// Engine-specific column checks.
	if (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB || dialect == dto.EngineSQLite) && autoIncCount > 1 {
		addReason("当前数据库引擎每张表最多只能有一个自增列")
	}
	if dialect == dto.EngineSQLite {
		for _, c := range draft.Columns {
			if c.AutoIncrement {
				if !c.PrimaryKey || pkCols != 1 || !strings.EqualFold(strings.TrimSpace(c.DataType), "INTEGER") || (c.PrimaryKeyDesc && !c.PrimaryKeyTableLevel) {
					addReason(fmt.Sprintf("SQLite 的 AUTOINCREMENT 仅允许用于单列 INTEGER PRIMARY KEY 或表级 PRIMARY KEY (col DESC AUTOINCREMENT) (列 %s)", c.Name))
				}
				if draft.WithoutRowID {
					addReason(fmt.Sprintf("SQLite WITHOUT ROWID 表不支持 AUTOINCREMENT (列 %s)", c.Name))
				}
			}
		}
		if draft.WithoutRowID && pkCols == 0 {
			addReason("SQLite WITHOUT ROWID 表必须定义主键")
		}
	}

	// Validate MySQL/MariaDB table options.
	draft.Engine = strings.TrimSpace(draft.Engine)
	draft.Charset = strings.TrimSpace(draft.Charset)
	draft.Collation = strings.TrimSpace(draft.Collation)
	if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
		if draft.Engine != "" && !safeKeywordIdentRe.MatchString(draft.Engine) {
			addReason(fmt.Sprintf("无效的存储引擎名称: %s", draft.Engine))
		}
		if draft.Charset != "" && !safeKeywordIdentRe.MatchString(draft.Charset) {
			addReason(fmt.Sprintf("无效的表字符集名称: %s", draft.Charset))
		}
		if draft.Collation != "" && !safeKeywordIdentRe.MatchString(draft.Collation) {
			addReason(fmt.Sprintf("无效的表排序规则名称: %s", draft.Collation))
		}
	}

	// Helper to remap renamed columns in index/FK column lists.
	remapCol := func(colName string) string {
		trimmed := strings.TrimSpace(colName)
		if trimmed == "" {
			return ""
		}
		if seenColKeys[identKey(dialect, trimmed)] {
			return trimmed
		}
		if renamed, ok := renameMap[identKey(dialect, trimmed)]; ok {
			return renamed
		}
		return trimmed
	}

	// Validate indexes (ignoring IsPrimary entries which are governed by column PrimaryKey flags).
	seenIdxKeys := make(map[string]bool)
	origIdxByKey := make(map[string]dto.DesignerIndex)
	if orig != nil {
		for _, oi := range orig.Indexes {
			if !oi.IsPrimary {
				origIdxByKey[identKey(dialect, oi.Name)] = oi
			}
		}
	}
	for i := range draft.Indexes {
		idx := &draft.Indexes[i]
		if idx.IsPrimary {
			continue
		}
		idx.Name = strings.TrimSpace(idx.Name)
		idx.OriginalName = strings.TrimSpace(idx.OriginalName)
		idx.Method = strings.TrimSpace(idx.Method)
		idx.WhereClause = strings.TrimSpace(idx.WhereClause)

		if msg := validateIdent(dialect, idx.Name, fmt.Sprintf("第 %d 个索引名称", i+1)); msg != "" {
			addReason(msg)
		} else {
			key := identKey(dialect, idx.Name)
			if seenIdxKeys[key] {
				addReason(fmt.Sprintf("存在重复索引名称: %s", idx.Name))
			}
			seenIdxKeys[key] = true
		}

		if !idx.IsExpression {
			upperMethod := strings.ToUpper(idx.Method)
			switch dialect {
			case dto.EngineOracle:
				if upperMethod != "" && upperMethod != "NORMAL" && upperMethod != "BITMAP" {
					addReason(fmt.Sprintf("Oracle 索引 %s 仅支持 NORMAL 或 BITMAP 类型 (不支持 %s)", idx.Name, idx.Method))
				}
				if upperMethod == "BITMAP" && idx.Unique {
					addReason(fmt.Sprintf("Oracle 不支持同时为 UNIQUE 和 BITMAP 的索引 (%s)", idx.Name))
				}
			case dto.EngineMySQL, dto.EngineMariaDB:
				if upperMethod != "" && upperMethod != "BTREE" && upperMethod != "HASH" && upperMethod != "FULLTEXT" && upperMethod != "SPATIAL" {
					addReason(fmt.Sprintf("%s 索引 %s 仅支持 BTREE、HASH、FULLTEXT 或 SPATIAL 类型 (不支持 %s)", dialectDisplayName(dialect), idx.Name, idx.Method))
				}
				if (upperMethod == "FULLTEXT" || upperMethod == "SPATIAL") && idx.Unique {
					addReason(fmt.Sprintf("%s 不支持同时为 UNIQUE 和 %s 的索引 (%s)", dialectDisplayName(dialect), upperMethod, idx.Name))
				}
			case dto.EnginePostgres:
				if idx.Method != "" && !safeKeywordIdentRe.MatchString(idx.Method) {
					addReason(fmt.Sprintf("索引 %s 的索引方法无效: %s", idx.Name, idx.Method))
				}
			case dto.EngineSQLite:
				if upperMethod != "" && upperMethod != "BTREE" {
					addReason(fmt.Sprintf("SQLite 索引 %s 仅支持默认 BTREE 索引 (不支持 %s)", idx.Name, idx.Method))
				}
			}
		}
		if idx.WhereClause != "" && (dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB || dialect == dto.EngineOracle) {
			addReason(fmt.Sprintf("%s 不支持带 WHERE 条件的部分索引 (%s)", dialectDisplayName(dialect), idx.Name))
		}
		if idx.IsExpression {
			origKey := identKey(dialect, idx.OriginalName)
			if origKey == "" {
				origKey = identKey(dialect, idx.Name)
			}
			origIdx, ok := origIdxByKey[origKey]
			if !ok || strings.TrimSpace(idx.RawCreateSQL) != strings.TrimSpace(origIdx.RawCreateSQL) || !identEqual(dialect, idx.Name, origIdx.Name) {
				addReason(fmt.Sprintf("暂不支持在表设计器中新建或修改表达式索引: %s", idx.Name))
			}
			continue
		}

		if len(idx.Columns) == 0 {
			addReason(fmt.Sprintf("索引 %s 至少需要包含一个列", idx.Name))
			continue
		}
		for j, colName := range idx.Columns {
			remapped := remapCol(colName)
			idx.Columns[j] = remapped
			if remapped == "" || !seenColKeys[identKey(dialect, remapped)] {
				addReason(fmt.Sprintf("索引 %s 引用了不存在的列: %s", idx.Name, colName))
			}
		}
		if len(idx.PrefixLengths) > len(idx.Columns) {
			addReason(fmt.Sprintf("索引 %s 的前缀长度数量 (%d) 超过索引列数量 (%d)", idx.Name, len(idx.PrefixLengths), len(idx.Columns)))
		}
		for _, plen := range idx.PrefixLengths {
			if plen < 0 {
				addReason(fmt.Sprintf("索引 %s 包含无效的前缀长度: %d", idx.Name, plen))
			}
		}
	}

	// Validate foreign keys.
	seenFKKeys := make(map[string]bool)
	for i := range draft.ForeignKeys {
		fk := &draft.ForeignKeys[i]
		fk.Name = strings.TrimSpace(fk.Name)
		fk.OriginalName = strings.TrimSpace(fk.OriginalName)
		fk.RefSchema = strings.TrimSpace(fk.RefSchema)
		fk.RefTable = strings.TrimSpace(fk.RefTable)
		fk.OnUpdate = strings.ToUpper(strings.TrimSpace(fk.OnUpdate))
		fk.OnDelete = strings.ToUpper(strings.TrimSpace(fk.OnDelete))
		fk.Deferrable = normalizeFKDeferrable(fk.Deferrable)

		if fk.Name != "" {
			if msg := validateIdent(dialect, fk.Name, fmt.Sprintf("第 %d 个外键名称", i+1)); msg != "" {
				addReason(msg)
			} else {
				key := identKey(dialect, fk.Name)
				if seenFKKeys[key] {
					addReason(fmt.Sprintf("存在重复外键名称: %s", fk.Name))
				}
				seenFKKeys[key] = true
			}
		}
		if msg := validateIdent(dialect, fk.RefTable, fmt.Sprintf("外键 %s 的引用目标表名", fkLabel(*fk, i))); msg != "" {
			addReason(msg)
		}
		if fk.RefSchema != "" {
			if msg := validateIdent(dialect, fk.RefSchema, fmt.Sprintf("外键 %s 的引用 Schema 名称", fkLabel(*fk, i))); msg != "" {
				addReason(msg)
			}
		}
		if len(fk.Columns) == 0 || len(fk.RefColumns) == 0 {
			addReason(fmt.Sprintf("外键 %s 必须指定本表列与目标引用列", fkLabel(*fk, i)))
		} else if len(fk.Columns) != len(fk.RefColumns) {
			addReason(fmt.Sprintf("外键 %s 的本表列数 (%d) 与引用列数 (%d) 不一致", fkLabel(*fk, i), len(fk.Columns), len(fk.RefColumns)))
		}
		for j, colName := range fk.Columns {
			remapped := remapCol(colName)
			fk.Columns[j] = remapped
			if remapped == "" || !seenColKeys[identKey(dialect, remapped)] {
				addReason(fmt.Sprintf("外键 %s 引用了不存在的本表列: %s", fkLabel(*fk, i), colName))
			}
		}
		for j, rc := range fk.RefColumns {
			fk.RefColumns[j] = strings.TrimSpace(rc)
			if msg := validateIdent(dialect, fk.RefColumns[j], fmt.Sprintf("外键 %s 的引用列名", fkLabel(*fk, i))); msg != "" {
				addReason(msg)
			}
		}
		if !validFKActions[fk.OnUpdate] {
			addReason(fmt.Sprintf("外键 %s 的 ON UPDATE 动作无效: %s", fkLabel(*fk, i), fk.OnUpdate))
		}
		if !validFKActions[fk.OnDelete] {
			addReason(fmt.Sprintf("外键 %s 的 ON DELETE 动作无效: %s", fkLabel(*fk, i), fk.OnDelete))
		}
		if fk.Deferrable != "" && !validFKDeferrable(fk.Deferrable) {
			addReason(fmt.Sprintf("外键 %s 的延迟约束属性无效: %s", fkLabel(*fk, i), fk.Deferrable))
		}
		fk.Modifier = normalizeFKModifier(fk.Modifier)
		if fk.Modifier != "" && !validFKModifier(dialect, fk.Modifier) {
			addReason(fmt.Sprintf("%s 外键 %s 的修饰符无效或不受支持: %s", dialectDisplayName(dialect), fkLabel(*fk, i), fk.Modifier))
		}
		if len(fk.OnDeleteColumns) > 0 {
			if dialect != dto.EnginePostgres {
				addReason(fmt.Sprintf("%s 外键 %s 不支持 ON DELETE 列子集 (OnDeleteColumns)", dialectDisplayName(dialect), fkLabel(*fk, i)))
			} else if fk.OnDelete != "SET NULL" && fk.OnDelete != "SET DEFAULT" {
				addReason(fmt.Sprintf("PostgreSQL 外键 %s 的 ON DELETE 列子集仅支持 SET NULL 或 SET DEFAULT (当前为 %s)", fkLabel(*fk, i), fk.OnDelete))
			} else {
				fkColSet := make(map[string]bool, len(fk.Columns))
				for _, fc := range fk.Columns {
					fkColSet[identKey(dialect, fc)] = true
				}
				seenDelCols := make(map[string]bool, len(fk.OnDeleteColumns))
				for j, delCol := range fk.OnDeleteColumns {
					remapped := remapCol(delCol)
					fk.OnDeleteColumns[j] = remapped
					dk := identKey(dialect, remapped)
					if remapped == "" || !seenColKeys[dk] {
						addReason(fmt.Sprintf("外键 %s 的 ON DELETE 列子集引用了不存在或已删除的列: %s", fkLabel(*fk, i), delCol))
					} else if !fkColSet[dk] {
						addReason(fmt.Sprintf("外键 %s 的 ON DELETE 列子集列 %s 必须属于该外键的本表列", fkLabel(*fk, i), remapped))
					} else if seenDelCols[dk] {
						addReason(fmt.Sprintf("外键 %s 的 ON DELETE 列子集包含重复列: %s", fkLabel(*fk, i), remapped))
					}
					seenDelCols[dk] = true
				}
			}
		}
		if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
			if fk.Deferrable != "" {
				addReason(fmt.Sprintf("%s 外键 %s 不支持延迟约束属性 (%s)", dialectDisplayName(dialect), fkLabel(*fk, i), fk.Deferrable))
			}
			if fk.OnDelete == "SET DEFAULT" {
				addReason(fmt.Sprintf("%s InnoDB 外键 %s 不支持 ON DELETE SET DEFAULT", dialectDisplayName(dialect), fkLabel(*fk, i)))
			}
			if fk.OnUpdate == "SET DEFAULT" {
				addReason(fmt.Sprintf("%s InnoDB 外键 %s 不支持 ON UPDATE SET DEFAULT", dialectDisplayName(dialect), fkLabel(*fk, i)))
			}
		}
		if dialect == dto.EngineOracle {
			if fk.OnUpdate != "" && fk.OnUpdate != "NO ACTION" {
				addReason(fmt.Sprintf("Oracle 外键 %s 不支持 ON UPDATE %s 动作", fkLabel(*fk, i), fk.OnUpdate))
			}
			if !validOracleFKDelete[fk.OnDelete] {
				addReason(fmt.Sprintf("Oracle 外键 %s 仅支持 ON DELETE CASCADE 或 SET NULL (不支持 %s)", fkLabel(*fk, i), fk.OnDelete))
			}
		}
	}

	// Validate CHECK constraints.
	seenChkKeys := make(map[string]bool)
	for i := range draft.Checks {
		chk := &draft.Checks[i]
		chk.Name = strings.TrimSpace(chk.Name)
		chk.OriginalName = strings.TrimSpace(chk.OriginalName)
		chk.Expression = strings.TrimSpace(chk.Expression)
		chk.Modifier = normalizeCheckModifier(chk.Modifier)
		if chk.Modifier != "" && !validCheckModifier(chk.Modifier) {
			addReason(fmt.Sprintf("检查约束 %s 的修饰符无效: %s", chkLabel(*chk, i), chk.Modifier))
		}

		if chk.Name != "" {
			if msg := validateIdent(dialect, chk.Name, fmt.Sprintf("第 %d 个检查约束名称", i+1)); msg != "" {
				addReason(msg)
			} else {
				key := identKey(dialect, chk.Name)
				if seenChkKeys[key] {
					addReason(fmt.Sprintf("存在重复检查约束名称: %s", chk.Name))
				}
				seenChkKeys[key] = true
			}
		}
		if chk.Expression == "" {
			addReason(fmt.Sprintf("检查约束 %s 的表达式不能为空", chkLabel(*chk, i)))
		}
	}

	return matches, renameMap, reasons
}

func fkLabel(fk dto.DesignerForeignKey, idx int) string {
	if fk.Name != "" {
		return fk.Name
	}
	return fmt.Sprintf("#%d", idx+1)
}

func chkLabel(chk dto.DesignerCheck, idx int) string {
	if chk.Name != "" {
		return chk.Name
	}
	return fmt.Sprintf("#%d", idx+1)
}

func dialectDisplayName(dialect dto.EngineType) string {
	switch dialect {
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
		return string(dialect)
	}
}

// --- Quoting & Formatting Helpers ---

func quoteIdent(dialect dto.EngineType, ident string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
	default:
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
}

func qualifyTable(dialect dto.EngineType, db, schema, table string) string {
	switch dialect {
	case dto.EngineMySQL, dto.EngineMariaDB:
		if db != "" {
			return quoteIdent(dialect, db) + "." + quoteIdent(dialect, table)
		}
		return quoteIdent(dialect, table)
	case dto.EnginePostgres:
		if schema == "" {
			schema = "public"
		}
		return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, table)
	case dto.EngineSQLite:
		return `"main".` + quoteIdent(dialect, table)
	case dto.EngineOracle:
		if schema != "" {
			return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, table)
		}
		return quoteIdent(dialect, table)
	default:
		if schema != "" {
			return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, table)
		}
		return quoteIdent(dialect, table)
	}
}

func qualifyIndex(dialect dto.EngineType, db, schema, idxName string) string {
	switch dialect {
	case dto.EnginePostgres:
		if schema == "" {
			schema = "public"
		}
		return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, idxName)
	case dto.EngineSQLite:
		return `"main".` + quoteIdent(dialect, idxName)
	case dto.EngineOracle:
		if schema != "" {
			return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, idxName)
		}
		return quoteIdent(dialect, idxName)
	default:
		return quoteIdent(dialect, idxName)
	}
}

func quoteSQLString(dialect dto.EngineType, s string) string {
	escaped := strings.ReplaceAll(s, "'", "''")
	if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
		escaped = strings.ReplaceAll(escaped, `\`, `\\`)
	}
	return "'" + escaped + "'"
}

func joinQuotedCols(dialect dto.EngineType, cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = quoteIdent(dialect, c)
	}
	return strings.Join(parts, ", ")
}

func orderedPKColumns(cols []dto.DesignerColumn) []string {
	type pkEntry struct {
		name    string
		ordinal int
		pos     int
	}
	var entries []pkEntry
	for i, c := range cols {
		if c.PrimaryKey {
			entries = append(entries, pkEntry{
				name:    c.Name,
				ordinal: c.PrimaryKeyOrdinal,
				pos:     i,
			})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		oi, oj := entries[i].ordinal, entries[j].ordinal
		if oi > 0 && oj > 0 && oi != oj {
			return oi < oj
		}
		if oi > 0 && oj <= 0 {
			return true
		}
		if oi <= 0 && oj > 0 {
			return false
		}
		return entries[i].pos < entries[j].pos
	})
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.name
	}
	return out
}

func buildForeignKeyClause(dialect dto.EngineType, defaultSchema string, fk dto.DesignerForeignKey) string {
	var sb strings.Builder
	if fk.Name != "" {
		sb.WriteString("CONSTRAINT ")
		sb.WriteString(quoteIdent(dialect, fk.Name))
		sb.WriteString(" ")
	}
	sb.WriteString("FOREIGN KEY (")
	sb.WriteString(joinQuotedCols(dialect, fk.Columns))
	sb.WriteString(") REFERENCES ")

	switch dialect {
	case dto.EngineSQLite:
		sb.WriteString(quoteIdent(dialect, fk.RefTable))
	case dto.EnginePostgres:
		refSch := fk.RefSchema
		if refSch == "" {
			refSch = defaultSchema
		}
		if refSch == "" {
			refSch = "public"
		}
		sb.WriteString(quoteIdent(dialect, refSch))
		sb.WriteString(".")
		sb.WriteString(quoteIdent(dialect, fk.RefTable))
	case dto.EngineOracle:
		refSch := fk.RefSchema
		if refSch == "" {
			refSch = defaultSchema
		}
		if refSch != "" {
			sb.WriteString(quoteIdent(dialect, refSch))
			sb.WriteString(".")
		}
		sb.WriteString(quoteIdent(dialect, fk.RefTable))
	default: // MySQL / MariaDB
		if fk.RefSchema != "" {
			sb.WriteString(quoteIdent(dialect, fk.RefSchema))
			sb.WriteString(".")
		}
		sb.WriteString(quoteIdent(dialect, fk.RefTable))
	}

	sb.WriteString(" (")
	sb.WriteString(joinQuotedCols(dialect, fk.RefColumns))
	sb.WriteString(")")

	if dialect == dto.EngineOracle {
		if fk.OnDelete == "CASCADE" || fk.OnDelete == "SET NULL" {
			sb.WriteString(" ON DELETE ")
			sb.WriteString(fk.OnDelete)
		}
		if defClause := normalizeFKDeferrable(fk.Deferrable); defClause != "" {
			sb.WriteString(" ")
			sb.WriteString(defClause)
		}
		if mod := normalizeFKModifier(fk.Modifier); mod != "" {
			sb.WriteString(" ")
			sb.WriteString(mod)
		}
		return sb.String()
	}

	if fk.OnDelete != "" && fk.OnDelete != "NO ACTION" {
		sb.WriteString(" ON DELETE ")
		sb.WriteString(fk.OnDelete)
		if dialect == dto.EnginePostgres && len(fk.OnDeleteColumns) > 0 && (fk.OnDelete == "SET NULL" || fk.OnDelete == "SET DEFAULT") {
			sb.WriteString(" (")
			sb.WriteString(joinQuotedCols(dialect, fk.OnDeleteColumns))
			sb.WriteString(")")
		}
	}
	if fk.OnUpdate != "" && fk.OnUpdate != "NO ACTION" {
		sb.WriteString(" ON UPDATE ")
		sb.WriteString(fk.OnUpdate)
	}
	if (dialect == dto.EngineSQLite || dialect == dto.EnginePostgres) && normalizeFKDeferrable(fk.Deferrable) != "" {
		sb.WriteString(" ")
		sb.WriteString(normalizeFKDeferrable(fk.Deferrable))
	}
	if dialect == dto.EnginePostgres {
		if mod := normalizeFKModifier(fk.Modifier); mod != "" {
			sb.WriteString(" ")
			sb.WriteString(mod)
		}
	}
	return sb.String()
}

func buildCheckClause(dialect dto.EngineType, chk dto.DesignerCheck) string {
	expr := "(" + normalizeCheckExpr(chk.Expression) + ")"
	suffix := ""
	if dialect == dto.EnginePostgres {
		if mod := normalizeCheckModifier(chk.Modifier); mod != "" {
			suffix = " " + mod
		}
	}
	if chk.Name != "" {
		return fmt.Sprintf("CONSTRAINT %s CHECK %s%s", quoteIdent(dialect, chk.Name), expr, suffix)
	}
	return fmt.Sprintf("CHECK %s%s", expr, suffix)
}

func formatMySQLColumnDef(dialect dto.EngineType, col dto.DesignerColumn) string {
	var sb strings.Builder
	sb.WriteString(quoteIdent(dialect, col.Name))
	sb.WriteString(" ")
	sb.WriteString(col.DataType)
	if col.Charset != "" {
		sb.WriteString(" CHARACTER SET ")
		sb.WriteString(col.Charset)
	}
	if col.Collation != "" {
		sb.WriteString(" COLLATE ")
		sb.WriteString(col.Collation)
	}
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
	} else {
		if !col.Nullable || col.PrimaryKey || col.AutoIncrement {
			sb.WriteString(" NOT NULL")
		} else {
			sb.WriteString(" NULL")
		}
		if def, ok := hasDefaultExpr(col); ok && !col.AutoIncrement {
			sb.WriteString(" DEFAULT ")
			sb.WriteString(def)
		}
		if onUpd := strings.TrimSpace(col.OnUpdateExpr); onUpd != "" && !col.AutoIncrement {
			sb.WriteString(" ON UPDATE ")
			sb.WriteString(onUpd)
		}
		if col.AutoIncrement {
			sb.WriteString(" AUTO_INCREMENT")
		}
	}
	if col.Comment != "" {
		sb.WriteString(" COMMENT ")
		sb.WriteString(quoteSQLString(dialect, col.Comment))
	}
	return sb.String()
}

func formatPostgresCollationClause(col dto.DesignerColumn) string {
	if strings.TrimSpace(col.Collation) == "" {
		return ""
	}
	if strings.TrimSpace(col.CollationSchema) != "" {
		return fmt.Sprintf(" COLLATE %s.%s", quoteIdent(dto.EnginePostgres, col.CollationSchema), quoteIdent(dto.EnginePostgres, col.Collation))
	}
	return " COLLATE " + quoteIdent(dto.EnginePostgres, col.Collation)
}

func formatPostgresColumnDef(col dto.DesignerColumn) string {
	var sb strings.Builder
	sb.WriteString(quoteIdent(dto.EnginePostgres, col.Name))
	sb.WriteString(" ")
	sb.WriteString(col.DataType)
	sb.WriteString(formatPostgresCollationClause(col))
	if col.IsGenerated {
		sb.WriteString(" GENERATED ALWAYS AS (")
		sb.WriteString(col.GeneratedExpr)
		sb.WriteString(") STORED")
	} else if idKind := effectiveIdentityKind(dto.EnginePostgres, col); idKind != "" {
		if idKind == "always" {
			sb.WriteString(" GENERATED ALWAYS AS IDENTITY")
		} else {
			sb.WriteString(" GENERATED BY DEFAULT AS IDENTITY")
		}
	}
	if !col.Nullable || col.PrimaryKey {
		sb.WriteString(" NOT NULL")
	}
	if !col.IsGenerated && effectiveIdentityKind(dto.EnginePostgres, col) == "" {
		if def, ok := hasDefaultExpr(col); ok {
			sb.WriteString(" DEFAULT ")
			sb.WriteString(def)
		}
	}
	return sb.String()
}

func formatOracleColumnDef(col dto.DesignerColumn) string {
	var sb strings.Builder
	sb.WriteString(quoteIdent(dto.EngineOracle, col.Name))
	sb.WriteString(" ")
	sb.WriteString(col.DataType)
	if col.IsGenerated {
		sb.WriteString(" GENERATED ALWAYS AS (")
		sb.WriteString(col.GeneratedExpr)
		sb.WriteString(") VIRTUAL")
	} else if idKind := effectiveIdentityKind(dto.EngineOracle, col); idKind != "" {
		switch idKind {
		case "always":
			sb.WriteString(" GENERATED ALWAYS AS IDENTITY")
		case "by_default":
			sb.WriteString(" GENERATED BY DEFAULT AS IDENTITY")
		default:
			sb.WriteString(" GENERATED BY DEFAULT ON NULL AS IDENTITY")
		}
	} else if def, ok := hasDefaultExpr(col); ok {
		sb.WriteString(" DEFAULT ")
		sb.WriteString(def)
	}
	if !col.Nullable || col.PrimaryKey {
		sb.WriteString(" NOT NULL")
	}
	return sb.String()
}

func buildCreateIndexSQL(dialect dto.EngineType, db, schema, table string, idx dto.DesignerIndex) string {
	if idx.IsExpression && strings.TrimSpace(idx.RawCreateSQL) != "" {
		return strings.TrimSpace(idx.RawCreateSQL)
	}
	uniqueKW := ""
	if idx.Unique {
		uniqueKW = "UNIQUE "
	}
	colsSQL := joinQuotedCols(dialect, idx.Columns)

	switch dialect {
	case dto.EngineSQLite:
		sql := fmt.Sprintf(`CREATE %sINDEX "main".%s ON %s (%s)`,
			uniqueKW,
			quoteIdent(dialect, idx.Name),
			quoteIdent(dialect, table),
			colsSQL,
		)
		if idx.WhereClause != "" {
			sql += " WHERE " + idx.WhereClause
		}
		return sql
	case dto.EnginePostgres:
		methodSQL := ""
		if idx.Method != "" {
			methodSQL = " USING " + idx.Method
		}
		sql := fmt.Sprintf("CREATE %sINDEX %s ON %s%s (%s)",
			uniqueKW,
			quoteIdent(dialect, idx.Name),
			qualifyTable(dialect, db, schema, table),
			methodSQL,
			colsSQL,
		)
		if idx.WhereClause != "" {
			sql += " WHERE " + idx.WhereClause
		}
		return sql
	case dto.EngineOracle:
		prefix := uniqueKW
		if strings.EqualFold(strings.TrimSpace(idx.Method), "BITMAP") {
			prefix = "BITMAP "
		}
		return fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)",
			prefix,
			qualifyIndex(dialect, db, schema, idx.Name),
			qualifyTable(dialect, db, schema, table),
			colsSQL,
		)
	default: // MySQL / MariaDB
		upperMethod := strings.ToUpper(strings.TrimSpace(idx.Method))
		prefix := uniqueKW
		methodSQL := ""
		switch upperMethod {
		case "FULLTEXT", "SPATIAL":
			prefix = upperMethod + " "
		case "BTREE", "HASH":
			methodSQL = " USING " + upperMethod
		}
		return fmt.Sprintf("CREATE %sINDEX %s%s ON %s (%s)",
			prefix,
			quoteIdent(dialect, idx.Name),
			methodSQL,
			qualifyTable(dialect, db, schema, table),
			joinMySQLIndexCols(dialect, idx.Columns, idx.PrefixLengths),
		)
	}
}

// --- CREATE TABLE Planning (all 5 engines) ---

func planCreateTable(dialect dto.EngineType, db, schema string, draft dto.TableDesignSpec, built *BuiltPlan) {
	addStep := func(title, sql string, notes ...string) {
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{
				Title: title,
				SQL:   sql,
				Notes: notes,
			},
			Kind:    StepKindSQL,
			SQL:     sql,
			Targets: []string{draft.Table},
		})
	}

	switch dialect {
	case dto.EngineSQLite:
		createSQL := buildSQLiteCreateTableSQL(draft.Table, draft)
		addStep(fmt.Sprintf("创建表 %s", draft.Table), createSQL)
		for _, idx := range draft.Indexes {
			if idx.IsPrimary || isSQLiteAutoIndex(idx) {
				continue
			}
			addStep(fmt.Sprintf("创建索引 %s", idx.Name), buildCreateIndexSQL(dialect, db, schema, draft.Table, idx))
		}
		if draft.Comment != "" || hasAnyColumnComment(draft.Columns) {
			built.Plan.Warnings = append(built.Plan.Warnings, "SQLite 不支持表注释或列注释，建表语句已忽略注释字段")
		}
		built.Plan.PlanAtomicity = dto.AtomicityTransactional

	case dto.EngineMySQL, dto.EngineMariaDB:
		var defs []string
		for _, col := range draft.Columns {
			defs = append(defs, "  "+formatMySQLColumnDef(dialect, col))
		}
		if pkCols := orderedPKColumns(draft.Columns); len(pkCols) > 0 {
			defs = append(defs, fmt.Sprintf("  PRIMARY KEY (%s)", joinQuotedCols(dialect, pkCols)))
		}
		for _, idx := range draft.Indexes {
			if idx.IsPrimary {
				continue
			}
			defs = append(defs, "  "+formatMySQLInlineIndexDef(dialect, idx, false))
		}
		for _, fk := range draft.ForeignKeys {
			defs = append(defs, "  "+buildForeignKeyClause(dialect, schema, fk))
		}
		for _, chk := range draft.Checks {
			defs = append(defs, "  "+buildCheckClause(dialect, chk))
		}
		var opts []string
		if draft.Engine != "" {
			opts = append(opts, "ENGINE="+draft.Engine)
		}
		if draft.Charset != "" {
			opts = append(opts, "DEFAULT CHARSET="+draft.Charset)
		}
		if draft.Collation != "" {
			opts = append(opts, "COLLATE="+draft.Collation)
		}
		if draft.Comment != "" {
			opts = append(opts, "COMMENT="+quoteSQLString(dialect, draft.Comment))
		}
		suffix := ""
		if len(opts) > 0 {
			suffix = " " + strings.Join(opts, " ")
		}
		createSQL := fmt.Sprintf("CREATE TABLE %s (\n%s\n)%s", qualifyTable(dialect, db, schema, draft.Table), strings.Join(defs, ",\n"), suffix)
		addStep(fmt.Sprintf("创建表 %s", draft.Table), createSQL)
		built.Plan.PlanAtomicity = dto.AtomicitySingleStmt

	case dto.EngineOracle:
		var defs []string
		for _, col := range draft.Columns {
			defs = append(defs, "  "+formatOracleColumnDef(col))
		}
		if pkCols := orderedPKColumns(draft.Columns); len(pkCols) > 0 {
			defs = append(defs, fmt.Sprintf("  PRIMARY KEY (%s)", joinQuotedCols(dialect, pkCols)))
		}
		for _, fk := range draft.ForeignKeys {
			defs = append(defs, "  "+buildForeignKeyClause(dialect, schema, fk))
		}
		for _, chk := range draft.Checks {
			defs = append(defs, "  "+buildCheckClause(dialect, chk))
		}
		createSQL := fmt.Sprintf("CREATE TABLE %s (\n%s\n)", qualifyTable(dialect, db, schema, draft.Table), strings.Join(defs, ",\n"))
		addStep(fmt.Sprintf("创建表 %s", draft.Table), createSQL)
		for _, idx := range draft.Indexes {
			if idx.IsPrimary || isSQLiteAutoIndex(idx) {
				continue
			}
			addStep(fmt.Sprintf("创建索引 %s", idx.Name), buildCreateIndexSQL(dialect, db, schema, draft.Table, idx))
		}
		if draft.Comment != "" {
			addStep(
				fmt.Sprintf("设置表注释 %s", draft.Table),
				fmt.Sprintf("COMMENT ON TABLE %s IS %s", qualifyTable(dialect, db, schema, draft.Table), quoteSQLString(dialect, draft.Comment)),
			)
		}
		for _, col := range draft.Columns {
			if col.Comment != "" {
				addStep(
					fmt.Sprintf("设置列注释 %s", col.Name),
					fmt.Sprintf("COMMENT ON COLUMN %s.%s IS %s", qualifyTable(dialect, db, schema, draft.Table), quoteIdent(dialect, col.Name), quoteSQLString(dialect, col.Comment)),
				)
			}
		}
		if len(built.ExecSteps) <= 1 {
			built.Plan.PlanAtomicity = dto.AtomicitySingleStmt
		} else {
			built.Plan.PlanAtomicity = dto.AtomicityNonAtomic
			built.Plan.Warnings = append(built.Plan.Warnings, "Oracle 每条 DDL 语句均会隐式提交；本次建表包含索引或注释等多个步骤，若后续步骤失败，已创建的表不会自动回滚")
		}

	default: // PostgreSQL & fallback
		var defs []string
		for _, col := range draft.Columns {
			defs = append(defs, "  "+formatPostgresColumnDef(col))
		}
		pkCols := orderedPKColumns(draft.Columns)
		if len(pkCols) > 0 {
			defs = append(defs, fmt.Sprintf("  PRIMARY KEY (%s)", joinQuotedCols(dto.EnginePostgres, pkCols)))
		}
		var deferredFKs []dto.DesignerForeignKey
		for _, fk := range draft.ForeignKeys {
			isNotValid := normalizeFKModifier(fk.Modifier) == "NOT VALID"
			needsSupportingIdx := isSelfReferencingFK(dto.EnginePostgres, schema, draft.Table, fk) &&
				!matchesPrimaryKeyColSet(dto.EnginePostgres, pkCols, fk.RefColumns)
			if isNotValid || needsSupportingIdx {
				deferredFKs = append(deferredFKs, fk)
				continue
			}
			defs = append(defs, "  "+buildForeignKeyClause(dto.EnginePostgres, schema, fk))
		}
		var deferredChecks []dto.DesignerCheck
		for _, chk := range draft.Checks {
			if strings.Contains(normalizeCheckModifier(chk.Modifier), "NOT VALID") {
				deferredChecks = append(deferredChecks, chk)
				continue
			}
			defs = append(defs, "  "+buildCheckClause(dto.EnginePostgres, chk))
		}
		createSQL := fmt.Sprintf("CREATE TABLE %s (\n%s\n)", qualifyTable(dto.EnginePostgres, db, schema, draft.Table), strings.Join(defs, ",\n"))
		addStep(fmt.Sprintf("创建表 %s", draft.Table), createSQL)
		// Create draft indexes (including non-partial UNIQUE indexes) BEFORE deferred FKs
		// so self-referencing FKs (both validated and NOT VALID) targeting UNIQUE-indexed columns succeed!
		for _, idx := range draft.Indexes {
			if idx.IsPrimary {
				continue
			}
			addStep(fmt.Sprintf("创建索引 %s", idx.Name), buildCreateIndexSQL(dto.EnginePostgres, db, schema, draft.Table, idx))
		}
		for i, fk := range deferredFKs {
			title := fmt.Sprintf("添加外键约束 %s", fkLabel(fk, i))
			if normalizeFKModifier(fk.Modifier) == "NOT VALID" {
				title = fmt.Sprintf("添加延迟校验外键约束 %s", fkLabel(fk, i))
			}
			addStep(
				title,
				fmt.Sprintf("ALTER TABLE %s ADD %s", qualifyTable(dto.EnginePostgres, db, schema, draft.Table), buildForeignKeyClause(dto.EnginePostgres, schema, fk)),
			)
		}
		for i, chk := range deferredChecks {
			addStep(
				fmt.Sprintf("添加延迟校验检查约束 %s", chkLabel(chk, i)),
				fmt.Sprintf("ALTER TABLE %s ADD %s", qualifyTable(dto.EnginePostgres, db, schema, draft.Table), buildCheckClause(dto.EnginePostgres, chk)),
			)
		}
		if draft.Comment != "" {
			addStep(
				fmt.Sprintf("设置表注释 %s", draft.Table),
				fmt.Sprintf("COMMENT ON TABLE %s IS %s", qualifyTable(dto.EnginePostgres, db, schema, draft.Table), quoteSQLString(dto.EnginePostgres, draft.Comment)),
			)
		}
		for _, col := range draft.Columns {
			if col.Comment != "" {
				addStep(
					fmt.Sprintf("设置列注释 %s", col.Name),
					fmt.Sprintf("COMMENT ON COLUMN %s.%s IS %s", qualifyTable(dto.EnginePostgres, db, schema, draft.Table), quoteIdent(dto.EnginePostgres, col.Name), quoteSQLString(dto.EnginePostgres, col.Comment)),
				)
			}
		}
		built.Plan.PlanAtomicity = dto.AtomicityTransactional
	}
}

func hasAnyColumnComment(cols []dto.DesignerColumn) bool {
	for _, c := range cols {
		if strings.TrimSpace(c.Comment) != "" {
			return true
		}
	}
	return false
}

// --- Shared Diff Helpers for ALTER TABLE ---

type constraintRename struct {
	oldName string
	newName string
	kind    string
}

type oracleConstraintStateChange struct {
	name  string
	state string
}

type indexDiff struct {
	drop               []dto.DesignerIndex
	create             []dto.DesignerIndex
	renameConstraints  []constraintRename
	unsupportedReasons []string
}

type fkDiff struct {
	drop        []dto.DesignerForeignKey
	add         []dto.DesignerForeignKey
	rename      []constraintRename
	modifyState []oracleConstraintStateChange
}

// columnIdentityMap maps original and draft column names to original physical column indices
// so constraint/index diffing detects drop+rename-replacement (e.g. drop `ref` and rename `spare` -> `ref`)
// instead of falsely matching columns by name alone.
type columnIdentityMap struct {
	origIdxByOrigName  map[string]int
	origIdxByDraftName map[string]int
}

func buildColumnIdentityMap(dialect dto.EngineType, orig *dto.TableDesignSpec, matches []columnMatch) *columnIdentityMap {
	if orig == nil {
		return nil
	}
	m := &columnIdentityMap{
		origIdxByOrigName:  make(map[string]int, len(orig.Columns)),
		origIdxByDraftName: make(map[string]int, len(matches)),
	}
	for i, oc := range orig.Columns {
		m.origIdxByOrigName[identKey(dialect, oc.Name)] = i
	}
	for _, cm := range matches {
		m.origIdxByDraftName[identKey(dialect, cm.draft.Name)] = cm.origIdx
	}
	return m
}

func columnIdentitiesEqual(dialect dto.EngineType, idMap *columnIdentityMap, origCols, draftCols []string, renameMap map[string]string) bool {
	if len(origCols) != len(draftCols) {
		return false
	}
	if idMap == nil {
		return stringSliceEqual(dialect, remapNames(dialect, origCols, renameMap), draftCols)
	}
	for i := range origCols {
		oIdx, oOK := idMap.origIdxByOrigName[identKey(dialect, origCols[i])]
		dOrigIdx, dOK := idMap.origIdxByDraftName[identKey(dialect, draftCols[i])]
		if !oOK || !dOK || dOrigIdx < 0 || oIdx != dOrigIdx {
			return false
		}
	}
	return true
}

type checkDiff struct {
	drop []dto.DesignerCheck
	add  []dto.DesignerCheck
}

func stringSliceEqual(dialect dto.EngineType, a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !identEqual(dialect, a[i], b[i]) {
			return false
		}
	}
	return true
}

func remapNames(dialect dto.EngineType, cols []string, renameMap map[string]string) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		if renamed, ok := renameMap[identKey(dialect, c)]; ok {
			out[i] = renamed
		} else {
			out[i] = c
		}
	}
	return out
}

func buildRenameMap(dialect dto.EngineType, matches []columnMatch) map[string]string {
	m := make(map[string]string)
	for _, cm := range matches {
		if cm.orig != nil && !identEqual(dialect, cm.orig.Name, cm.draft.Name) {
			m[identKey(dialect, cm.orig.Name)] = cm.draft.Name
		}
	}
	return m
}

func diffIndexes(dialect dto.EngineType, origIdxs, draftIdxs []dto.DesignerIndex, renameMap map[string]string, colIDMap *columnIdentityMap) indexDiff {
	var res indexDiff
	origMap := make(map[string]dto.DesignerIndex)
	var origOrder []string
	for _, idx := range origIdxs {
		if idx.IsPrimary {
			continue
		}
		k := identKey(dialect, idx.Name)
		origMap[k] = idx
		origOrder = append(origOrder, k)
	}
	matchedOrig := make(map[string]bool)

	for _, di := range draftIdxs {
		if di.IsPrimary {
			continue
		}
		lookupKey := identKey(dialect, di.OriginalName)
		if lookupKey == "" {
			lookupKey = identKey(dialect, di.Name)
		}
		oi, existed := origMap[lookupKey]
		if !existed || matchedOrig[lookupKey] {
			res.create = append(res.create, di)
			continue
		}
		matchedOrig[lookupKey] = true
		structSame := oi.Unique == di.Unique &&
			normalizeIndexMethod(dialect, oi.Method) == normalizeIndexMethod(dialect, di.Method) &&
			strings.TrimSpace(oi.WhereClause) == strings.TrimSpace(di.WhereClause) &&
			oi.IsExpression == di.IsExpression &&
			(oi.IsExpression || (columnIdentitiesEqual(dialect, colIDMap, oi.Columns, di.Columns, renameMap) && prefixLengthsEqual(oi.PrefixLengths, di.PrefixLengths, len(di.Columns))))
		if dialect == dto.EnginePostgres && strings.TrimSpace(oi.ConstraintName) != "" {
			if structSame && di.Unique {
				if !identEqual(dialect, oi.ConstraintName, di.Name) {
					res.renameConstraints = append(res.renameConstraints, constraintRename{
						oldName: strings.TrimSpace(oi.ConstraintName),
						newName: di.Name,
						kind:    "唯一约束",
					})
				}
			} else {
				res.unsupportedReasons = append(
					res.unsupportedReasons,
					fmt.Sprintf("PostgreSQL 唯一约束 %s 不支持直接修改列或属性 (重建为普通唯一索引会丢失约束与延迟校验语义)；请先删除该唯一约束，再新建索引或约束", oi.ConstraintName),
				)
			}
			continue
		}
		same := identEqual(dialect, oi.Name, di.Name) && structSame
		if !same {
			res.drop = append(res.drop, oi)
			res.create = append(res.create, di)
		}
	}
	for _, k := range origOrder {
		if !matchedOrig[k] {
			res.drop = append(res.drop, origMap[k])
		}
	}
	return res
}

func oracleFKStateClause(normModifier string) string {
	if normModifier == "" {
		return "ENABLE VALIDATE"
	}
	return normModifier
}

type fkSelfRefContext struct {
	schema     string
	origTable  string
	draftTable string
}

func isSelfReferencingFK(dialect dto.EngineType, defaultSchema, tableName string, fk dto.DesignerForeignKey) bool {
	if tableName == "" || !identEqual(dialect, fk.RefTable, tableName) {
		return false
	}
	effTableSch := strings.TrimSpace(defaultSchema)
	effRefSch := strings.TrimSpace(fk.RefSchema)
	if dialect == dto.EnginePostgres {
		if effTableSch == "" {
			effTableSch = "public"
		}
		if effRefSch == "" {
			effRefSch = effTableSch
		}
	} else if effRefSch == "" {
		effRefSch = effTableSch
	}
	return identEqual(dialect, effRefSch, effTableSch)
}

func matchesPrimaryKeyColSet(dialect dto.EngineType, pkCols, refCols []string) bool {
	if len(pkCols) == 0 || len(pkCols) != len(refCols) {
		return false
	}
	pkSet := make(map[string]bool, len(pkCols))
	for _, c := range pkCols {
		pkSet[identKey(dialect, c)] = true
	}
	seen := make(map[string]bool, len(refCols))
	for _, rc := range refCols {
		k := identKey(dialect, rc)
		if !pkSet[k] || seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}

func fkCoreEqual(dialect dto.EngineType, a, b dto.DesignerForeignKey, renameMap map[string]string, colIDMap *columnIdentityMap, selfCtx fkSelfRefContext) bool {
	normAction := func(s string) string {
		u := strings.ToUpper(strings.TrimSpace(s))
		if u == "" {
			return "NO ACTION"
		}
		return u
	}
	aSelf := isSelfReferencingFK(dialect, selfCtx.schema, selfCtx.origTable, a)
	bSelf := isSelfReferencingFK(dialect, selfCtx.schema, selfCtx.draftTable, b)
	var refTargetEqual bool
	if aSelf && bSelf {
		// Self-referencing FK: compare target RefColumns by physical column identity!
		refTargetEqual = columnIdentitiesEqual(dialect, colIDMap, a.RefColumns, b.RefColumns, renameMap)
	} else {
		refTargetEqual = identEqual(dialect, a.RefSchema, b.RefSchema) &&
			identEqual(dialect, a.RefTable, b.RefTable) &&
			stringSliceEqual(dialect, a.RefColumns, b.RefColumns)
	}
	return columnIdentitiesEqual(dialect, colIDMap, a.Columns, b.Columns, renameMap) &&
		refTargetEqual &&
		normAction(a.OnUpdate) == normAction(b.OnUpdate) &&
		normAction(a.OnDelete) == normAction(b.OnDelete) &&
		columnIdentitiesEqual(dialect, colIDMap, a.OnDeleteColumns, b.OnDeleteColumns, renameMap) &&
		normalizeFKDeferrable(a.Deferrable) == normalizeFKDeferrable(b.Deferrable)
}

func fkBodyEqual(dialect dto.EngineType, a, b dto.DesignerForeignKey, renameMap map[string]string, colIDMap *columnIdentityMap, selfCtx fkSelfRefContext) bool {
	return fkCoreEqual(dialect, a, b, renameMap, colIDMap, selfCtx) &&
		normalizeFKModifier(a.Modifier) == normalizeFKModifier(b.Modifier)
}

func fkStructEqual(dialect dto.EngineType, a, b dto.DesignerForeignKey, renameMap map[string]string, colIDMap *columnIdentityMap, selfCtx fkSelfRefContext) bool {
	return identEqual(dialect, a.Name, b.Name) && fkBodyEqual(dialect, a, b, renameMap, colIDMap, selfCtx)
}

func diffForeignKeys(dialect dto.EngineType, origFKs, draftFKs []dto.DesignerForeignKey, renameMap map[string]string, colIDMap *columnIdentityMap, selfCtx fkSelfRefContext) fkDiff {
	var res fkDiff
	matched := make([]bool, len(origFKs))
	for _, dfk := range draftFKs {
		foundIdx := -1
		if dfk.OriginalName != "" {
			for i, ofk := range origFKs {
				if !matched[i] && identEqual(dialect, ofk.Name, dfk.OriginalName) {
					foundIdx = i
					break
				}
			}
		}
		if foundIdx == -1 && dfk.Name != "" {
			for i, ofk := range origFKs {
				if !matched[i] && identEqual(dialect, ofk.Name, dfk.Name) {
					foundIdx = i
					break
				}
			}
		}
		if foundIdx == -1 && dfk.Name == "" {
			for i, ofk := range origFKs {
				if !matched[i] && fkStructEqual(dialect, ofk, dfk, renameMap, colIDMap, selfCtx) {
					foundIdx = i
					break
				}
			}
		}
		if foundIdx == -1 {
			res.add = append(res.add, dfk)
			continue
		}
		matched[foundIdx] = true
		if fkStructEqual(dialect, origFKs[foundIdx], dfk, renameMap, colIDMap, selfCtx) {
			continue
		}
		// On Oracle, state-only (Modifier) and/or rename-only FK changes use native RENAME CONSTRAINT
		// and/or MODIFY CONSTRAINT <state> without ever dropping the FK (preventing permanent constraint
		// loss if ENABLE VALIDATE rejects orphan rows after an implicitly-committed DROP CONSTRAINT).
		if dialect == dto.EngineOracle &&
			origFKs[foundIdx].Name != "" && dfk.Name != "" &&
			fkCoreEqual(dialect, origFKs[foundIdx], dfk, renameMap, colIDMap, selfCtx) {
			if !identEqual(dialect, origFKs[foundIdx].Name, dfk.Name) {
				res.rename = append(res.rename, constraintRename{
					oldName: origFKs[foundIdx].Name,
					newName: dfk.Name,
					kind:    "外键约束",
				})
			}
			if normalizeFKModifier(origFKs[foundIdx].Modifier) != normalizeFKModifier(dfk.Modifier) {
				res.modifyState = append(res.modifyState, oracleConstraintStateChange{
					name:  dfk.Name,
					state: oracleFKStateClause(normalizeFKModifier(dfk.Modifier)),
				})
			}
			continue
		}
		// On PostgreSQL, a rename-only FK change uses native RENAME CONSTRAINT so NOT VALID / DEFERRABLE
		// state and existing rows are never re-validated!
		if dialect == dto.EnginePostgres &&
			origFKs[foundIdx].Name != "" && dfk.Name != "" &&
			fkBodyEqual(dialect, origFKs[foundIdx], dfk, renameMap, colIDMap, selfCtx) {
			res.rename = append(res.rename, constraintRename{
				oldName: origFKs[foundIdx].Name,
				newName: dfk.Name,
				kind:    "外键约束",
			})
			continue
		}
		res.drop = append(res.drop, origFKs[foundIdx])
		res.add = append(res.add, dfk)
	}
	for i, ofk := range origFKs {
		if !matched[i] {
			res.drop = append(res.drop, ofk)
		}
	}
	return res
}

func normalizeIndexMethod(dialect dto.EngineType, method string) string {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		switch dialect {
		case dto.EngineOracle:
			return "NORMAL"
		case dto.EngineMySQL, dto.EngineMariaDB, dto.EnginePostgres, dto.EngineSQLite:
			return "BTREE"
		}
	}
	return m
}

func formatMySQLInlineIndexDef(dialect dto.EngineType, idx dto.DesignerIndex, forAlterAdd bool) string {
	upperMethod := strings.ToUpper(strings.TrimSpace(idx.Method))
	noun := "KEY"
	if forAlterAdd {
		noun = "INDEX"
	}
	keyType := noun
	methodSQL := ""
	switch upperMethod {
	case "FULLTEXT":
		keyType = "FULLTEXT " + noun
	case "SPATIAL":
		keyType = "SPATIAL " + noun
	default:
		if idx.Unique {
			keyType = "UNIQUE " + noun
		}
		if upperMethod == "BTREE" || upperMethod == "HASH" {
			methodSQL = " USING " + upperMethod
		}
	}
	return fmt.Sprintf("%s %s (%s)%s", keyType, quoteIdent(dialect, idx.Name), joinMySQLIndexCols(dialect, idx.Columns, idx.PrefixLengths), methodSQL)
}

func joinMySQLIndexCols(dialect dto.EngineType, cols []string, prefixLengths []int) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		q := quoteIdent(dialect, c)
		if i < len(prefixLengths) && prefixLengths[i] > 0 {
			q = fmt.Sprintf("%s(%d)", q, prefixLengths[i])
		}
		parts[i] = q
	}
	return strings.Join(parts, ", ")
}

func prefixLengthsEqual(a, b []int, colCount int) bool {
	for i := 0; i < colCount; i++ {
		va, vb := 0, 0
		if i < len(a) && a[i] > 0 {
			va = a[i]
		}
		if i < len(b) && b[i] > 0 {
			vb = b[i]
		}
		if va != vb {
			return false
		}
	}
	return true
}

func normalizeFKDeferrable(s string) string {
	return strings.Join(strings.Fields(strings.ToUpper(strings.TrimSpace(s))), " ")
}

func validFKDeferrable(norm string) bool {
	switch norm {
	case "", "DEFERRABLE", "DEFERRABLE INITIALLY DEFERRED", "DEFERRABLE INITIALLY IMMEDIATE",
		"NOT DEFERRABLE", "NOT DEFERRABLE INITIALLY IMMEDIATE", "NOT DEFERRABLE INITIALLY DEFERRED":
		return true
	default:
		return false
	}
}

func normalizeFKModifier(s string) string {
	return strings.Join(strings.Fields(strings.ToUpper(strings.TrimSpace(s))), " ")
}

func validFKModifier(dialect dto.EngineType, norm string) bool {
	if norm == "" {
		return true
	}
	switch dialect {
	case dto.EngineOracle:
		switch norm {
		case "DISABLE", "DISABLE NOVALIDATE", "DISABLE VALIDATE", "ENABLE NOVALIDATE":
			return true
		}
	case dto.EnginePostgres:
		if norm == "NOT VALID" {
			return true
		}
	}
	return false
}

// collectReservedConstraintNames returns:
//   - reservedConstraints: every constraint name on the same table that remains occupied after planned
//     drops and is NOT being renamed away (PK, UNIQUE ConstraintName, FK, CHECK) plus newly added FK/CHECK constraints.
//   - reservedPGIndexes: on PostgreSQL, surviving standalone index names plus newly created index names
//     (checked ONLY for PG UNIQUE constraint renames whose backing index is renamed in pg_class, NOT for PG FKs).
func collectReservedConstraintNames(
	dialect dto.EngineType,
	origTable string,
	orig *dto.TableDesignSpec,
	pkChanged, hadOrigPK bool,
	iDiff indexDiff,
	fDiff fkDiff,
	cDiff checkDiff,
	pendingRenames []constraintRename,
) (reservedConstraints map[string]string, reservedPGIndexes map[string]string) {
	reservedConstraints = make(map[string]string)
	reservedPGIndexes = make(map[string]string)
	droppedConstraints := make(map[string]bool)
	droppedIndexes := make(map[string]bool)
	renamedAway := make(map[string]bool)
	for _, fk := range fDiff.drop {
		if fk.Name != "" {
			droppedConstraints[identKey(dialect, fk.Name)] = true
		}
	}
	for _, chk := range cDiff.drop {
		if chk.Name != "" {
			droppedConstraints[identKey(dialect, chk.Name)] = true
		}
	}
	for _, idx := range iDiff.drop {
		if strings.TrimSpace(idx.ConstraintName) != "" {
			droppedConstraints[identKey(dialect, idx.ConstraintName)] = true
		}
		if strings.TrimSpace(idx.Name) != "" {
			droppedIndexes[identKey(dialect, idx.Name)] = true
		}
	}
	for _, cr := range pendingRenames {
		renamedAway[identKey(dialect, cr.oldName)] = true
	}

	addReservedConstraint := func(name string) {
		if strings.TrimSpace(name) == "" {
			return
		}
		k := identKey(dialect, name)
		if !droppedConstraints[k] && !renamedAway[k] {
			reservedConstraints[k] = name
		}
	}

	// Surviving PK constraint name (when PK is NOT being dropped).
	if !pkChanged && hadOrigPK {
		pkName := findOrigPrimaryIndexName(orig)
		if pkName == "" && dialect == dto.EnginePostgres {
			pkName = origTable + "_pkey"
		}
		addReservedConstraint(pkName)
	}
	for _, idx := range orig.Indexes {
		if idx.IsPrimary {
			continue
		}
		if strings.TrimSpace(idx.ConstraintName) != "" {
			addReservedConstraint(strings.TrimSpace(idx.ConstraintName))
		} else if dialect == dto.EnginePostgres && strings.TrimSpace(idx.Name) != "" {
			ik := identKey(dialect, idx.Name)
			if !droppedIndexes[ik] {
				reservedPGIndexes[ik] = idx.Name
			}
		}
	}
	if dialect == dto.EnginePostgres {
		for _, idx := range iDiff.create {
			if strings.TrimSpace(idx.Name) != "" {
				reservedPGIndexes[identKey(dialect, idx.Name)] = idx.Name
			}
		}
	}
	for _, fk := range orig.ForeignKeys {
		addReservedConstraint(fk.Name)
	}
	for _, chk := range orig.Checks {
		addReservedConstraint(chk.Name)
	}
	// Newly added constraints (in the same ALTER batch) cannot share names with rename targets either.
	for _, fk := range fDiff.add {
		if strings.TrimSpace(fk.Name) != "" {
			reservedConstraints[identKey(dialect, fk.Name)] = fk.Name
		}
	}
	for _, chk := range cDiff.add {
		if strings.TrimSpace(chk.Name) != "" {
			reservedConstraints[identKey(dialect, chk.Name)] = chk.Name
		}
	}
	return reservedConstraints, reservedPGIndexes
}

// scheduleConstraintRenames checks every rename target (even single renames) for collisions against
// surviving & newly added same-table constraints, PG standalone indexes (for UNIQUE constraint renames only),
// and duplicate targets, then topologically orders batch renames so a chain like uq_b -> uq_c, uq_a -> uq_b
// executes uq_b -> uq_c BEFORE uq_a -> uq_b.
func scheduleConstraintRenames(
	dialect dto.EngineType,
	pending []constraintRename,
	reservedConstraints map[string]string,
	reservedPGIndexes map[string]string,
) ([]constraintRename, string) {
	if len(pending) == 0 {
		return nil, ""
	}
	seenTargets := make(map[string]string, len(pending))
	for _, cr := range pending {
		tk := identKey(dialect, cr.newName)
		if conflict, exists := reservedConstraints[tk]; exists {
			return nil, fmt.Sprintf("约束重命名目标 %s 与同表保留或新增约束 %s 名称冲突，请更换名称或先删除冲突约束", cr.newName, conflict)
		}
		if dialect == dto.EnginePostgres && cr.kind == "唯一约束" {
			if conflictIdx, exists := reservedPGIndexes[tk]; exists {
				return nil, fmt.Sprintf("PostgreSQL 唯一约束重命名目标 %s 与同表索引 %s 名称冲突 (PostgreSQL 将同步重命名底层索引)，请更换名称或先删除该索引", cr.newName, conflictIdx)
			}
		}
		if prevOld, dup := seenTargets[tk]; dup {
			return nil, fmt.Sprintf("多个约束 (%s 与 %s) 同时重命名为重复名称 %s", prevOld, cr.oldName, cr.newName)
		}
		seenTargets[tk] = cr.oldName
	}
	if len(pending) == 1 {
		return pending, ""
	}
	scheduled := make([]bool, len(pending))
	ordered := make([]constraintRename, 0, len(pending))
	for len(ordered) < len(pending) {
		remainingOrig := make(map[string]bool, len(pending))
		for i, cr := range pending {
			if !scheduled[i] {
				remainingOrig[identKey(dialect, cr.oldName)] = true
			}
		}
		progressed := false
		for i, cr := range pending {
			if scheduled[i] {
				continue
			}
			if !remainingOrig[identKey(dialect, cr.newName)] {
				scheduled[i] = true
				ordered = append(ordered, cr)
				progressed = true
			}
		}
		if !progressed {
			var cyc []string
			for i, cr := range pending {
				if !scheduled[i] {
					cyc = append(cyc, fmt.Sprintf("%s -> %s", cr.oldName, cr.newName))
				}
			}
			return nil, fmt.Sprintf("检测到循环约束重命名 (%s)，无法按顺序直接执行，请分步重命名", strings.Join(cyc, ", "))
		}
	}
	return ordered, ""
}

func normalizeCheckModifier(s string) string {
	return strings.Join(strings.Fields(strings.ToUpper(strings.TrimSpace(s))), " ")
}

func validCheckModifier(norm string) bool {
	switch norm {
	case "", "NOT VALID", "NO INHERIT", "NO INHERIT NOT VALID", "NOT VALID NO INHERIT":
		return true
	default:
		return false
	}
}

func hasColumnReordering(matches []columnMatch) bool {
	lastOrig := -1
	seenNew := false
	for _, cm := range matches {
		if cm.origIdx < 0 {
			seenNew = true
			continue
		}
		if seenNew || cm.origIdx < lastOrig {
			return true
		}
		lastOrig = cm.origIdx
	}
	return false
}

// scheduleColumnRenames topologically orders column renames so a chain like B -> D, A -> B
// executes B -> D BEFORE A -> B. Returns a non-empty reason if a rename cycle (e.g. A <-> B)
// cannot be executed sequentially without a temporary column.
func scheduleColumnRenames(dialect dto.EngineType, matches []columnMatch) ([]columnMatch, string) {
	var pending []columnMatch
	for _, cm := range matches {
		if cm.orig != nil && !identEqual(dialect, cm.orig.Name, cm.draft.Name) {
			pending = append(pending, cm)
		}
	}
	if len(pending) <= 1 {
		return pending, ""
	}

	scheduled := make([]bool, len(pending))
	ordered := make([]columnMatch, 0, len(pending))
	for len(ordered) < len(pending) {
		remainingOrig := make(map[string]bool, len(pending))
		for i, cm := range pending {
			if !scheduled[i] {
				remainingOrig[identKey(dialect, cm.orig.Name)] = true
			}
		}
		progressed := false
		for i, cm := range pending {
			if scheduled[i] {
				continue
			}
			if !remainingOrig[identKey(dialect, cm.draft.Name)] {
				scheduled[i] = true
				ordered = append(ordered, cm)
				progressed = true
			}
		}
		if !progressed {
			var cycNames []string
			for i, cm := range pending {
				if !scheduled[i] {
					cycNames = append(cycNames, fmt.Sprintf("%s -> %s", cm.orig.Name, cm.draft.Name))
				}
			}
			return nil, fmt.Sprintf("检测到循环列重命名 (%s)，无法按顺序直接执行，请分步重命名", strings.Join(cycNames, ", "))
		}
	}
	return ordered, ""
}

// sqlTypeEqualQuoteAware compares two SQL column type strings case-insensitively outside
// quoted literals while preserving exact case inside single-quoted string values (such as
// MySQL ENUM('pending') vs ENUM('PENDING')).
func sqlTypeEqualQuoteAware(a, b string) bool {
	return normalizeSQLTypeQuoteAware(a) == normalizeSQLTypeQuoteAware(b)
}

func normalizeSQLTypeQuoteAware(s string) string {
	trimmed := strings.TrimSpace(s)
	var sb strings.Builder
	sb.Grow(len(trimmed))
	var quote byte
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
			quote = ch
			sb.WriteByte(ch)
			continue
		}
		if ch >= 'A' && ch <= 'Z' {
			sb.WriteByte(ch + ('a' - 'A'))
		} else {
			sb.WriteByte(ch)
		}
	}
	return sb.String()
}

func hasBalancedOuterParens(s string) bool {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return false
	}
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++ // doubled quote escape ('', "", ``)
					continue
				}
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"', '`':
			quote = ch
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
			if depth == 0 && i < len(s)-1 {
				return false
			}
		}
	}
	return depth == 0 && quote == 0
}

func normalizeCheckExpr(expr string) string {
	s := strings.TrimSpace(expr)
	for hasBalancedOuterParens(s) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func diffChecks(dialect dto.EngineType, origChecks, draftChecks []dto.DesignerCheck) checkDiff {
	var res checkDiff
	matched := make([]bool, len(origChecks))
	for _, dchk := range draftChecks {
		foundIdx := -1
		if dchk.OriginalName != "" {
			for i, ochk := range origChecks {
				if !matched[i] && identEqual(dialect, ochk.Name, dchk.OriginalName) {
					foundIdx = i
					break
				}
			}
		}
		if foundIdx == -1 && dchk.Name != "" {
			for i, ochk := range origChecks {
				if !matched[i] && identEqual(dialect, ochk.Name, dchk.Name) {
					foundIdx = i
					break
				}
			}
		}
		if foundIdx == -1 && dchk.Name == "" {
			for i, ochk := range origChecks {
				if !matched[i] && normalizeCheckExpr(ochk.Expression) == normalizeCheckExpr(dchk.Expression) {
					foundIdx = i
					break
				}
			}
		}
		if foundIdx == -1 {
			res.add = append(res.add, dchk)
			continue
		}
		matched[foundIdx] = true
		same := identEqual(dialect, origChecks[foundIdx].Name, dchk.Name) &&
			normalizeCheckExpr(origChecks[foundIdx].Expression) == normalizeCheckExpr(dchk.Expression) &&
			normalizeCheckModifier(origChecks[foundIdx].Modifier) == normalizeCheckModifier(dchk.Modifier)
		if !same {
			res.drop = append(res.drop, origChecks[foundIdx])
			res.add = append(res.add, dchk)
		}
	}
	for i, ochk := range origChecks {
		if !matched[i] {
			res.drop = append(res.drop, ochk)
		}
	}
	return res
}

func primaryKeyChanged(dialect dto.EngineType, orig *dto.TableDesignSpec, draft dto.TableDesignSpec, renameMap map[string]string, colIDMap *columnIdentityMap) (changed bool, hadOrigPK bool, newPKCols []string) {
	origPK := orderedPKColumns(orig.Columns)
	newPK := orderedPKColumns(draft.Columns)
	return !columnIdentitiesEqual(dialect, colIDMap, origPK, newPK, renameMap), len(origPK) > 0, newPK
}

func findOrigPrimaryIndexName(orig *dto.TableDesignSpec) string {
	for _, idx := range orig.Indexes {
		if !idx.IsPrimary {
			continue
		}
		if strings.TrimSpace(idx.ConstraintName) != "" {
			return strings.TrimSpace(idx.ConstraintName)
		}
		if strings.TrimSpace(idx.Name) != "" {
			return strings.TrimSpace(idx.Name)
		}
	}
	return ""
}

func droppedOriginalColumns(orig *dto.TableDesignSpec, matches []columnMatch) []dto.DesignerColumn {
	kept := make(map[int]bool, len(matches))
	for _, cm := range matches {
		if cm.origIdx >= 0 {
			kept[cm.origIdx] = true
		}
	}
	var dropped []dto.DesignerColumn
	for i, oc := range orig.Columns {
		if !kept[i] {
			dropped = append(dropped, oc)
		}
	}
	return dropped
}

// --- PostgreSQL ALTER TABLE (Transactional) ---

func planPostgresAlterTable(schema, origTable string, orig *dto.TableDesignSpec, draft dto.TableDesignSpec, matches []columnMatch, built *BuiltPlan) {
	renameMap := buildRenameMap(dto.EnginePostgres, matches)
	colIDMap := buildColumnIdentityMap(dto.EnginePostgres, orig, matches)
	pkChanged, hadOrigPK, newPKCols := primaryKeyChanged(dto.EnginePostgres, orig, draft, renameMap, colIDMap)
	iDiff := diffIndexes(dto.EnginePostgres, orig.Indexes, draft.Indexes, renameMap, colIDMap)
	selfCtx := fkSelfRefContext{schema: schema, origTable: origTable, draftTable: draft.Table}
	fDiff := diffForeignKeys(dto.EnginePostgres, orig.ForeignKeys, draft.ForeignKeys, renameMap, colIDMap, selfCtx)
	cDiff := diffChecks(dto.EnginePostgres, orig.Checks, draft.Checks)
	droppedCols := droppedOriginalColumns(orig, matches)

	if len(iDiff.unsupportedReasons) > 0 {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, iDiff.unsupportedReasons...)
		return
	}

	orderedRenames, renameCycleErr := scheduleColumnRenames(dto.EnginePostgres, matches)
	if renameCycleErr != "" {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, renameCycleErr)
		return
	}

	combinedConstraintRenames := make([]constraintRename, 0, len(iDiff.renameConstraints)+len(fDiff.rename))
	combinedConstraintRenames = append(combinedConstraintRenames, iDiff.renameConstraints...)
	combinedConstraintRenames = append(combinedConstraintRenames, fDiff.rename...)
	pgReservedConstraints, pgReservedIndexes := collectReservedConstraintNames(dto.EnginePostgres, origTable, orig, pkChanged, hadOrigPK, iDiff, fDiff, cDiff, combinedConstraintRenames)
	orderedConstraintRenames, crCycleErr := scheduleConstraintRenames(dto.EnginePostgres, combinedConstraintRenames, pgReservedConstraints, pgReservedIndexes)
	if crCycleErr != "" {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, crCycleErr)
		return
	}

	curTable := origTable
	qTbl := func() string { return qualifyTable(dto.EnginePostgres, "", schema, curTable) }
	addStep := func(title, sql string) {
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{Title: title, SQL: sql},
			Kind:    StepKindSQL,
			SQL:     sql,
			Targets: []string{curTable},
		})
	}

	// 1. Drop removed/modified FKs, CHECKs, indexes, and old PK.
	for _, fk := range fDiff.drop {
		if fk.Name == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, "无法删除未命名的 PostgreSQL 外键约束")
			return
		}
		addStep(fmt.Sprintf("删除外键 %s", fk.Name), fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qTbl(), quoteIdent(dto.EnginePostgres, fk.Name)))
	}
	for _, chk := range cDiff.drop {
		if chk.Name == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, "无法删除未命名的 PostgreSQL 检查约束")
			return
		}
		addStep(fmt.Sprintf("删除检查约束 %s", chk.Name), fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qTbl(), quoteIdent(dto.EnginePostgres, chk.Name)))
	}
	for _, idx := range iDiff.drop {
		if strings.TrimSpace(idx.ConstraintName) != "" {
			addStep(
				fmt.Sprintf("删除唯一约束 %s", idx.ConstraintName),
				fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qTbl(), quoteIdent(dto.EnginePostgres, idx.ConstraintName)),
			)
		} else {
			addStep(fmt.Sprintf("删除索引 %s", idx.Name), fmt.Sprintf("DROP INDEX %s", qualifyIndex(dto.EnginePostgres, "", schema, idx.Name)))
		}
	}
	if pkChanged && hadOrigPK {
		pkName := findOrigPrimaryIndexName(orig)
		if pkName == "" {
			pkName = origTable + "_pkey"
		}
		addStep(fmt.Sprintf("删除原主键 %s", pkName), fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qTbl(), quoteIdent(dto.EnginePostgres, pkName)))
	}
	// Rename surviving unique/FK constraints AFTER dropping old PK & removed constraints so
	// renamed constraints can safely reuse a dropped PK/constraint name and obey topological order.
	for _, cr := range orderedConstraintRenames {
		kindLabel := cr.kind
		if kindLabel == "" {
			kindLabel = "约束"
		}
		addStep(
			fmt.Sprintf("重命名%s %s -> %s", kindLabel, cr.oldName, cr.newName),
			fmt.Sprintf("ALTER TABLE %s RENAME CONSTRAINT %s TO %s", qTbl(), quoteIdent(dto.EnginePostgres, cr.oldName), quoteIdent(dto.EnginePostgres, cr.newName)),
		)
	}

	// 2. Drop removed columns.
	for _, oc := range droppedCols {
		addStep(fmt.Sprintf("删除列 %s", oc.Name), fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", qTbl(), quoteIdent(dto.EnginePostgres, oc.Name)))
	}

	// 3. Rename renamed columns in safe topological order (B -> D before A -> B).
	for _, cm := range orderedRenames {
		addStep(
			fmt.Sprintf("重命名列 %s -> %s", cm.orig.Name, cm.draft.Name),
			fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", qTbl(), quoteIdent(dto.EnginePostgres, cm.orig.Name), quoteIdent(dto.EnginePostgres, cm.draft.Name)),
		)
	}

	// 4. Add new columns & alter existing columns.
	for _, cm := range matches {
		d := cm.draft
		if cm.orig == nil {
			addStep(fmt.Sprintf("新增列 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", qTbl(), formatPostgresColumnDef(d)))
			continue
		}
		o := *cm.orig
		if o.IsGenerated {
			continue
		}
		qCol := quoteIdent(dto.EnginePostgres, d.Name)

		// DataType / Collation change.
		if !strings.EqualFold(strings.TrimSpace(o.DataType), strings.TrimSpace(d.DataType)) ||
			strings.TrimSpace(o.Collation) != strings.TrimSpace(d.Collation) ||
			strings.TrimSpace(o.CollationSchema) != strings.TrimSpace(d.CollationSchema) {
			upperType := strings.ToUpper(strings.TrimSpace(d.DataType))
			if upperType == "SERIAL" || upperType == "BIGSERIAL" || upperType == "SMALLSERIAL" {
				built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, fmt.Sprintf("PostgreSQL 不支持将已有列 %s 类型直接修改为 %s，请改用 INTEGER/BIGINT 配合 IDENTITY", d.Name, d.DataType))
				return
			}
			collClause := formatPostgresCollationClause(d)
			addStep(
				fmt.Sprintf("修改列类型 %s (%s)", d.Name, d.DataType),
				fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s%s USING %s::%s", qTbl(), qCol, d.DataType, collClause, qCol, d.DataType),
			)
		}

		// Identity change.
		oldID := effectiveIdentityKind(dto.EnginePostgres, o)
		newID := effectiveIdentityKind(dto.EnginePostgres, d)
		if oldID != newID {
			if oldID != "" && newID == "" {
				addStep(fmt.Sprintf("移除标识列属性 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP IDENTITY IF EXISTS", qTbl(), qCol))
			} else if oldID != "" && newID != "" {
				genKW := "BY DEFAULT"
				if newID == "always" {
					genKW = "ALWAYS"
				}
				addStep(fmt.Sprintf("修改标识列模式 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET GENERATED %s", qTbl(), qCol, genKW))
			} else if oldID == "" && newID != "" {
				if _, hadDef := hasDefaultExpr(o); hadDef {
					addStep(fmt.Sprintf("移除列默认值 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT", qTbl(), qCol))
				}
				if o.Nullable {
					addStep(fmt.Sprintf("设置列非空 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL", qTbl(), qCol))
					o.Nullable = false
				}
				genKW := "BY DEFAULT"
				if newID == "always" {
					genKW = "ALWAYS"
				}
				addStep(fmt.Sprintf("添加标识列属性 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s ADD GENERATED %s AS IDENTITY", qTbl(), qCol, genKW))
			}
		}

		// Default change (when column is not an identity column).
		if newID == "" && !defaultExprEqual(o.DefaultExpr, d.DefaultExpr) {
			if def, ok := hasDefaultExpr(d); ok {
				addStep(fmt.Sprintf("设置列默认值 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s", qTbl(), qCol, def))
			} else {
				addStep(fmt.Sprintf("移除列默认值 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT", qTbl(), qCol))
			}
		}

		// Nullability change (PK columns are implicitly NOT NULL).
		wantNotNull := !d.Nullable || d.PrimaryKey
		origNotNull := !o.Nullable || o.PrimaryKey
		if wantNotNull != origNotNull {
			if wantNotNull {
				addStep(fmt.Sprintf("设置列非空 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL", qTbl(), qCol))
			} else {
				addStep(fmt.Sprintf("允许列为空 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL", qTbl(), qCol))
			}
		}
	}

	// 5. Add new PK, indexes (BEFORE new FKs so self-referencing/unique-backed FKs succeed), CHECKs, and FKs.
	if pkChanged && len(newPKCols) > 0 {
		addStep(fmt.Sprintf("添加主键 (%s)", strings.Join(newPKCols, ", ")), fmt.Sprintf("ALTER TABLE %s ADD PRIMARY KEY (%s)", qTbl(), joinQuotedCols(dto.EnginePostgres, newPKCols)))
	}
	for _, idx := range iDiff.create {
		addStep(fmt.Sprintf("创建索引 %s", idx.Name), buildCreateIndexSQL(dto.EnginePostgres, "", schema, curTable, idx))
	}
	for _, chk := range cDiff.add {
		addStep(fmt.Sprintf("添加检查约束 %s", chk.Name), fmt.Sprintf("ALTER TABLE %s ADD %s", qTbl(), buildCheckClause(dto.EnginePostgres, chk)))
	}
	for _, fk := range fDiff.add {
		addStep(fmt.Sprintf("添加外键 %s", fk.Name), fmt.Sprintf("ALTER TABLE %s ADD %s", qTbl(), buildForeignKeyClause(dto.EnginePostgres, schema, fk)))
	}

	// 6. Rename table if changed.
	if origTable != draft.Table {
		addStep(
			fmt.Sprintf("重命名表 %s -> %s", origTable, draft.Table),
			fmt.Sprintf("ALTER TABLE %s RENAME TO %s", qTbl(), quoteIdent(dto.EnginePostgres, draft.Table)),
		)
		curTable = draft.Table
	}

	// 7. Table & column comments.
	if orig.Comment != draft.Comment {
		val := "NULL"
		if draft.Comment != "" {
			val = quoteSQLString(dto.EnginePostgres, draft.Comment)
		}
		addStep(fmt.Sprintf("更新表注释 %s", curTable), fmt.Sprintf("COMMENT ON TABLE %s IS %s", qTbl(), val))
	}
	for _, cm := range matches {
		oldComment := ""
		if cm.orig != nil {
			oldComment = cm.orig.Comment
		}
		if oldComment != cm.draft.Comment {
			val := "NULL"
			if cm.draft.Comment != "" {
				val = quoteSQLString(dto.EnginePostgres, cm.draft.Comment)
			}
			addStep(
				fmt.Sprintf("更新列注释 %s", cm.draft.Name),
				fmt.Sprintf("COMMENT ON COLUMN %s.%s IS %s", qTbl(), quoteIdent(dto.EnginePostgres, cm.draft.Name), val),
			)
		}
	}

	built.Plan.PlanAtomicity = dto.AtomicityTransactional
}

// --- MySQL / MariaDB ALTER TABLE (SingleStmt combined ALTER TABLE, or NonAtomic multi-step) ---

func planMySQLAlterTable(dialect dto.EngineType, db, origTable string, orig *dto.TableDesignSpec, draft dto.TableDesignSpec, matches []columnMatch, built *BuiltPlan) {
	renameMap := buildRenameMap(dialect, matches)
	colIDMap := buildColumnIdentityMap(dialect, orig, matches)
	pkChanged, hadOrigPK, newPKCols := primaryKeyChanged(dialect, orig, draft, renameMap, colIDMap)
	iDiff := diffIndexes(dialect, orig.Indexes, draft.Indexes, renameMap, colIDMap)
	selfCtx := fkSelfRefContext{schema: "", origTable: origTable, draftTable: draft.Table}
	fDiff := diffForeignKeys(dialect, orig.ForeignKeys, draft.ForeignKeys, renameMap, colIDMap, selfCtx)
	cDiff := diffChecks(dialect, orig.Checks, draft.Checks)
	droppedCols := droppedOriginalColumns(orig, matches)

	qOrig := qualifyTable(dialect, db, "", origTable)

	// Detect if any dropped FK shares a name with an added FK (MySQL requires splitting DROP & ADD FK).
	dropFKNameSet := make(map[string]bool)
	for _, fk := range fDiff.drop {
		if fk.Name != "" {
			dropFKNameSet[identKey(dialect, fk.Name)] = true
		}
	}
	splitFKAdd := false
	for _, fk := range fDiff.add {
		if fk.Name != "" && dropFKNameSet[identKey(dialect, fk.Name)] {
			splitFKAdd = true
			break
		}
	}

	// Detect column order changes among surviving columns.
	reorderedIdx := computeReorderedDraftIndices(matches)

	var mainClauses []string
	var postFKClauses []string

	// Drop FKs, CHECKs, indexes.
	for _, fk := range fDiff.drop {
		if fk.Name == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, "无法删除未命名的 MySQL / MariaDB 外键约束")
			return
		}
		mainClauses = append(mainClauses, fmt.Sprintf("DROP FOREIGN KEY %s", quoteIdent(dialect, fk.Name)))
	}
	for _, chk := range cDiff.drop {
		if chk.Name == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, "无法删除未命名的 MySQL / MariaDB 检查约束")
			return
		}
		if dialect == dto.EngineMariaDB {
			mainClauses = append(mainClauses, fmt.Sprintf("DROP CONSTRAINT %s", quoteIdent(dialect, chk.Name)))
		} else {
			mainClauses = append(mainClauses, fmt.Sprintf("DROP CHECK %s", quoteIdent(dialect, chk.Name)))
		}
	}
	for _, idx := range iDiff.drop {
		mainClauses = append(mainClauses, fmt.Sprintf("DROP INDEX %s", quoteIdent(dialect, idx.Name)))
	}

	// If dropping PK and an old column had AUTO_INCREMENT that is being removed, emit its MODIFY before DROP PRIMARY KEY.
	handledColBeforePK := make(map[int]bool)
	if pkChanged && hadOrigPK {
		for _, cm := range matches {
			if cm.orig != nil && cm.orig.AutoIncrement && !cm.draft.AutoIncrement {
				posClause := mysqlPositionClause(dialect, draft.Columns, cm.draftIdx, reorderedIdx[cm.draftIdx])
				if !identEqual(dialect, cm.orig.Name, cm.draft.Name) {
					mainClauses = append(mainClauses, fmt.Sprintf("CHANGE COLUMN %s %s%s", quoteIdent(dialect, cm.orig.Name), formatMySQLColumnDef(dialect, cm.draft), posClause))
				} else {
					mainClauses = append(mainClauses, fmt.Sprintf("MODIFY COLUMN %s%s", formatMySQLColumnDef(dialect, cm.draft), posClause))
				}
				handledColBeforePK[cm.draftIdx] = true
			}
		}
		mainClauses = append(mainClauses, "DROP PRIMARY KEY")
	}

	// Drop removed columns.
	for _, oc := range droppedCols {
		mainClauses = append(mainClauses, fmt.Sprintf("DROP COLUMN %s", quoteIdent(dialect, oc.Name)))
	}

	// Add / Modify / Rename / Reorder columns (deferring columns gaining AUTO_INCREMENT until after ADD PRIMARY KEY if PK also changed).
	var deferredAutoInc []columnMatch
	for _, cm := range matches {
		if handledColBeforePK[cm.draftIdx] {
			continue
		}
		d := cm.draft
		if cm.orig == nil {
			if pkChanged && d.AutoIncrement {
				deferredAutoInc = append(deferredAutoInc, cm)
				// Add column without AUTO_INCREMENT first if PK is added below, OR add PK right after.
				noAuto := d
				noAuto.AutoIncrement = false
				posClause := mysqlPositionClause(dialect, draft.Columns, cm.draftIdx, cm.draftIdx < len(draft.Columns)-1)
				mainClauses = append(mainClauses, fmt.Sprintf("ADD COLUMN %s%s", formatMySQLColumnDef(dialect, noAuto), posClause))
				continue
			}
			posClause := mysqlPositionClause(dialect, draft.Columns, cm.draftIdx, cm.draftIdx < len(draft.Columns)-1)
			mainClauses = append(mainClauses, fmt.Sprintf("ADD COLUMN %s%s", formatMySQLColumnDef(dialect, d), posClause))
			continue
		}
		o := *cm.orig
		renamed := !identEqual(dialect, o.Name, d.Name)
		changed := mysqlColumnChanged(o, d)
		moved := reorderedIdx[cm.draftIdx]
		if !renamed && !changed && !moved {
			continue
		}
		if pkChanged && d.AutoIncrement && !o.AutoIncrement {
			deferredAutoInc = append(deferredAutoInc, cm)
			continue
		}
		posClause := mysqlPositionClause(dialect, draft.Columns, cm.draftIdx, moved)
		if renamed {
			mainClauses = append(mainClauses, fmt.Sprintf("CHANGE COLUMN %s %s%s", quoteIdent(dialect, o.Name), formatMySQLColumnDef(dialect, d), posClause))
		} else {
			mainClauses = append(mainClauses, fmt.Sprintf("MODIFY COLUMN %s%s", formatMySQLColumnDef(dialect, d), posClause))
		}
	}

	// Add new PK.
	if pkChanged && len(newPKCols) > 0 {
		mainClauses = append(mainClauses, fmt.Sprintf("ADD PRIMARY KEY (%s)", joinQuotedCols(dialect, newPKCols)))
	}
	for _, cm := range deferredAutoInc {
		if cm.orig != nil && !identEqual(dialect, cm.orig.Name, cm.draft.Name) {
			posClause := mysqlPositionClause(dialect, draft.Columns, cm.draftIdx, reorderedIdx[cm.draftIdx])
			mainClauses = append(mainClauses, fmt.Sprintf("CHANGE COLUMN %s %s%s", quoteIdent(dialect, cm.orig.Name), formatMySQLColumnDef(dialect, cm.draft), posClause))
		} else {
			posClause := mysqlPositionClause(dialect, draft.Columns, cm.draftIdx, cm.orig != nil && reorderedIdx[cm.draftIdx])
			mainClauses = append(mainClauses, fmt.Sprintf("MODIFY COLUMN %s%s", formatMySQLColumnDef(dialect, cm.draft), posClause))
		}
	}

	// Add indexes.
	for _, idx := range iDiff.create {
		mainClauses = append(mainClauses, "ADD "+formatMySQLInlineIndexDef(dialect, idx, true))
	}

	// Add CHECKs.
	for _, chk := range cDiff.add {
		mainClauses = append(mainClauses, "ADD "+buildCheckClause(dialect, chk))
	}

	// Add FKs (split to second step if reusing a dropped FK name).
	for _, fk := range fDiff.add {
		clause := "ADD " + buildForeignKeyClause(dialect, "", fk)
		if splitFKAdd {
			postFKClauses = append(postFKClauses, clause)
		} else {
			mainClauses = append(mainClauses, clause)
		}
	}

	// Table options.
	if draft.Engine != "" && !strings.EqualFold(orig.Engine, draft.Engine) {
		mainClauses = append(mainClauses, "ENGINE = "+draft.Engine)
	}
	if draft.Charset != "" && !strings.EqualFold(orig.Charset, draft.Charset) {
		if draft.Collation != "" {
			mainClauses = append(mainClauses, fmt.Sprintf("CONVERT TO CHARACTER SET %s COLLATE %s", draft.Charset, draft.Collation))
		} else {
			mainClauses = append(mainClauses, fmt.Sprintf("CONVERT TO CHARACTER SET %s", draft.Charset))
		}
	} else if draft.Collation != "" && !strings.EqualFold(orig.Collation, draft.Collation) {
		mainClauses = append(mainClauses, "COLLATE = "+draft.Collation)
	}
	if orig.Comment != draft.Comment {
		mainClauses = append(mainClauses, "COMMENT = "+quoteSQLString(dialect, draft.Comment))
	}

	addStep := func(title, sql, target string) {
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{Title: title, SQL: sql},
			Kind:    StepKindSQL,
			SQL:     sql,
			Targets: []string{target},
		})
	}

	tableRenamed := !identEqual(dialect, origTable, draft.Table)

	if len(mainClauses) > 0 {
		sql := fmt.Sprintf("ALTER TABLE %s\n  %s", qOrig, strings.Join(mainClauses, ",\n  "))
		addStep(fmt.Sprintf("修改表结构 %s", origTable), sql, origTable)
	}
	if len(postFKClauses) > 0 {
		sql := fmt.Sprintf("ALTER TABLE %s\n  %s", qOrig, strings.Join(postFKClauses, ",\n  "))
		addStep(fmt.Sprintf("重建同名外键约束 %s", origTable), sql, origTable)
	}
	if tableRenamed {
		qNew := qualifyTable(dialect, db, "", draft.Table)
		addStep(
			fmt.Sprintf("重命名表 %s -> %s", origTable, draft.Table),
			fmt.Sprintf("RENAME TABLE %s TO %s", qOrig, qNew),
			draft.Table,
		)
	}

	if len(built.ExecSteps) <= 1 {
		built.Plan.PlanAtomicity = dto.AtomicitySingleStmt
	} else {
		built.Plan.PlanAtomicity = dto.AtomicityNonAtomic
		built.Plan.Warnings = append(built.Plan.Warnings, "MySQL / MariaDB 的每条 DDL 语句均会隐式提交；本次变更包含多步，若后续步骤失败，前序已生效步骤不会自动回滚")
	}
}

func mysqlColumnChanged(o, d dto.DesignerColumn) bool {
	return !sqlTypeEqualQuoteAware(o.DataType, d.DataType) ||
		o.Nullable != d.Nullable ||
		!defaultExprEqual(o.DefaultExpr, d.DefaultExpr) ||
		!strings.EqualFold(strings.TrimSpace(o.OnUpdateExpr), strings.TrimSpace(d.OnUpdateExpr)) ||
		o.AutoIncrement != d.AutoIncrement ||
		o.Comment != d.Comment ||
		!strings.EqualFold(o.Charset, d.Charset) ||
		!strings.EqualFold(o.Collation, d.Collation)
}

func mysqlPositionClause(dialect dto.EngineType, cols []dto.DesignerColumn, idx int, includePos bool) string {
	if !includePos {
		return ""
	}
	if idx == 0 {
		return " FIRST"
	}
	return " AFTER " + quoteIdent(dialect, cols[idx-1].Name)
}

func computeReorderedDraftIndices(matches []columnMatch) map[int]bool {
	reordered := make(map[int]bool)
	lastOrig := -1
	for _, cm := range matches {
		if cm.origIdx < 0 {
			continue
		}
		if cm.origIdx < lastOrig {
			reordered[cm.draftIdx] = true
		} else {
			lastOrig = cm.origIdx
		}
	}
	return reordered
}

// --- Oracle ALTER TABLE (SingleStmt if 1 step, NonAtomic if >1 steps) ---

func planOracleAlterTable(schema, origTable string, orig *dto.TableDesignSpec, draft dto.TableDesignSpec, matches []columnMatch, built *BuiltPlan) {
	renameMap := buildRenameMap(dto.EngineOracle, matches)
	colIDMap := buildColumnIdentityMap(dto.EngineOracle, orig, matches)
	pkChanged, hadOrigPK, newPKCols := primaryKeyChanged(dto.EngineOracle, orig, draft, renameMap, colIDMap)
	iDiff := diffIndexes(dto.EngineOracle, orig.Indexes, draft.Indexes, renameMap, colIDMap)
	selfCtx := fkSelfRefContext{schema: schema, origTable: origTable, draftTable: draft.Table}
	fDiff := diffForeignKeys(dto.EngineOracle, orig.ForeignKeys, draft.ForeignKeys, renameMap, colIDMap, selfCtx)
	cDiff := diffChecks(dto.EngineOracle, orig.Checks, draft.Checks)
	droppedCols := droppedOriginalColumns(orig, matches)

	orderedRenames, renameCycleErr := scheduleColumnRenames(dto.EngineOracle, matches)
	if renameCycleErr != "" {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, renameCycleErr)
		return
	}
	oraReservedConstraints, _ := collectReservedConstraintNames(dto.EngineOracle, origTable, orig, pkChanged, hadOrigPK, iDiff, fDiff, cDiff, fDiff.rename)
	orderedFKRenames, fkCycleErr := scheduleConstraintRenames(dto.EngineOracle, fDiff.rename, oraReservedConstraints, nil)
	if fkCycleErr != "" {
		built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, fkCycleErr)
		return
	}

	curTable := origTable
	qTbl := func() string { return qualifyTable(dto.EngineOracle, "", schema, curTable) }
	addStep := func(title, sql string) {
		built.ExecSteps = append(built.ExecSteps, PlannedStep{
			Preview: dto.MigrationStepPreview{Title: title, SQL: sql},
			Kind:    StepKindSQL,
			SQL:     sql,
			Targets: []string{curTable},
		})
	}

	// 1. Drop removed/modified FKs, CHECKs, indexes, old PK.
	for _, fk := range fDiff.drop {
		if fk.Name == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, "无法删除未命名的 Oracle 外键约束")
			return
		}
		addStep(fmt.Sprintf("删除外键 %s", fk.Name), fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qTbl(), quoteIdent(dto.EngineOracle, fk.Name)))
	}
	for _, chk := range cDiff.drop {
		if chk.Name == "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, "无法删除未命名的 Oracle 检查约束")
			return
		}
		addStep(fmt.Sprintf("删除检查约束 %s", chk.Name), fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qTbl(), quoteIdent(dto.EngineOracle, chk.Name)))
	}
	for _, idx := range iDiff.drop {
		addStep(fmt.Sprintf("删除索引 %s", idx.Name), fmt.Sprintf("DROP INDEX %s", qualifyIndex(dto.EngineOracle, "", schema, idx.Name)))
	}
	if pkChanged && hadOrigPK {
		addStep("删除原主键", fmt.Sprintf("ALTER TABLE %s DROP PRIMARY KEY", qTbl()))
	}
	for _, cr := range orderedFKRenames {
		addStep(
			fmt.Sprintf("重命名外键约束 %s -> %s", cr.oldName, cr.newName),
			fmt.Sprintf("ALTER TABLE %s RENAME CONSTRAINT %s TO %s", qTbl(), quoteIdent(dto.EngineOracle, cr.oldName), quoteIdent(dto.EngineOracle, cr.newName)),
		)
	}

	// 2. Drop removed columns.
	for _, oc := range droppedCols {
		addStep(fmt.Sprintf("删除列 %s", oc.Name), fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", qTbl(), quoteIdent(dto.EngineOracle, oc.Name)))
	}

	// 3. Rename renamed columns in safe topological order (B -> D before A -> B).
	for _, cm := range orderedRenames {
		addStep(
			fmt.Sprintf("重命名列 %s -> %s", cm.orig.Name, cm.draft.Name),
			fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", qTbl(), quoteIdent(dto.EngineOracle, cm.orig.Name), quoteIdent(dto.EngineOracle, cm.draft.Name)),
		)
	}

	// 4. Add new columns & modify existing columns.
	for _, cm := range matches {
		d := cm.draft
		if cm.orig == nil {
			addStep(fmt.Sprintf("新增列 %s", d.Name), fmt.Sprintf("ALTER TABLE %s ADD (%s)", qTbl(), formatOracleColumnDef(d)))
			continue
		}
		o := *cm.orig
		if o.IsGenerated {
			continue
		}
		qCol := quoteIdent(dto.EngineOracle, d.Name)

		oldID := effectiveIdentityKind(dto.EngineOracle, o)
		newID := effectiveIdentityKind(dto.EngineOracle, d)
		if oldID == "" && newID != "" {
			built.Plan.UnsupportedReasons = append(built.Plan.UnsupportedReasons, fmt.Sprintf("Oracle 不支持为已有列 %s 直接添加 IDENTITY 自增属性", d.Name))
			return
		}
		if oldID != "" && newID == "" {
			addStep(fmt.Sprintf("移除标识列属性 %s", d.Name), fmt.Sprintf("ALTER TABLE %s MODIFY (%s DROP IDENTITY)", qTbl(), qCol))
		}

		var modParts []string
		if !strings.EqualFold(strings.TrimSpace(o.DataType), strings.TrimSpace(d.DataType)) {
			modParts = append(modParts, d.DataType)
		}
		if newID != "" && oldID != newID {
			switch newID {
			case "always":
				modParts = append(modParts, "GENERATED ALWAYS AS IDENTITY")
			case "by_default":
				modParts = append(modParts, "GENERATED BY DEFAULT AS IDENTITY")
			default:
				modParts = append(modParts, "GENERATED BY DEFAULT ON NULL AS IDENTITY")
			}
		} else if newID == "" && !defaultExprEqual(o.DefaultExpr, d.DefaultExpr) {
			if def, ok := hasDefaultExpr(d); ok {
				modParts = append(modParts, "DEFAULT "+def)
			} else {
				modParts = append(modParts, "DEFAULT NULL")
			}
		}
		// Oracle throws ORA-01442 / ORA-01451 if NOT NULL / NULL is emitted redundantly!
		origNotNull := !o.Nullable || o.PrimaryKey
		wantNotNull := !d.Nullable || d.PrimaryKey
		if wantNotNull != origNotNull {
			if wantNotNull {
				modParts = append(modParts, "NOT NULL")
			} else {
				modParts = append(modParts, "NULL")
			}
		}

		if len(modParts) > 0 {
			addStep(
				fmt.Sprintf("修改列定义 %s", d.Name),
				fmt.Sprintf("ALTER TABLE %s MODIFY (%s %s)", qTbl(), qCol, strings.Join(modParts, " ")),
			)
		}
	}

	// 5. Add new PK, CHECKs, FKs, indexes.
	if pkChanged && len(newPKCols) > 0 {
		addStep(fmt.Sprintf("添加主键 (%s)", strings.Join(newPKCols, ", ")), fmt.Sprintf("ALTER TABLE %s ADD PRIMARY KEY (%s)", qTbl(), joinQuotedCols(dto.EngineOracle, newPKCols)))
	}
	for _, chk := range cDiff.add {
		addStep(fmt.Sprintf("添加检查约束 %s", chk.Name), fmt.Sprintf("ALTER TABLE %s ADD %s", qTbl(), buildCheckClause(dto.EngineOracle, chk)))
	}
	for _, fk := range fDiff.add {
		addStep(fmt.Sprintf("添加外键 %s", fk.Name), fmt.Sprintf("ALTER TABLE %s ADD %s", qTbl(), buildForeignKeyClause(dto.EngineOracle, schema, fk)))
	}
	for _, ms := range fDiff.modifyState {
		addStep(
			fmt.Sprintf("修改外键约束状态 %s (%s)", ms.name, ms.state),
			fmt.Sprintf("ALTER TABLE %s MODIFY CONSTRAINT %s %s", qTbl(), quoteIdent(dto.EngineOracle, ms.name), ms.state),
		)
	}
	for _, idx := range iDiff.create {
		addStep(fmt.Sprintf("创建索引 %s", idx.Name), buildCreateIndexSQL(dto.EngineOracle, "", schema, curTable, idx))
	}

	// 6. Rename table (Oracle RENAME TO target must NOT include schema prefix).
	if origTable != draft.Table {
		addStep(
			fmt.Sprintf("重命名表 %s -> %s", origTable, draft.Table),
			fmt.Sprintf("ALTER TABLE %s RENAME TO %s", qTbl(), quoteIdent(dto.EngineOracle, draft.Table)),
		)
		curTable = draft.Table
	}

	// 7. Table & column comments.
	if orig.Comment != draft.Comment {
		addStep(
			fmt.Sprintf("更新表注释 %s", curTable),
			fmt.Sprintf("COMMENT ON TABLE %s IS %s", qTbl(), quoteSQLString(dto.EngineOracle, draft.Comment)),
		)
	}
	for _, cm := range matches {
		oldComment := ""
		if cm.orig != nil {
			oldComment = cm.orig.Comment
		}
		if oldComment != cm.draft.Comment {
			addStep(
				fmt.Sprintf("更新列注释 %s", cm.draft.Name),
				fmt.Sprintf("COMMENT ON COLUMN %s.%s IS %s", qTbl(), quoteIdent(dto.EngineOracle, cm.draft.Name), quoteSQLString(dto.EngineOracle, cm.draft.Comment)),
			)
		}
	}

	if len(built.ExecSteps) <= 1 {
		built.Plan.PlanAtomicity = dto.AtomicitySingleStmt
	} else {
		built.Plan.PlanAtomicity = dto.AtomicityNonAtomic
		built.Plan.Warnings = append(built.Plan.Warnings, "Oracle 每条 DDL 语句均会隐式提交；本次变更包含多个步骤，若后续步骤失败，前序已生效步骤不会自动回滚")
	}
}
