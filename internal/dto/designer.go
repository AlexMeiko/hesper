package dto

// Table design request mode values.
const (
	TableDesignModeCreate = "create"
	TableDesignModeAlter  = "alter"
)

// DesignerColumn describes one column in the Table Designer draft or inspected schema.
type DesignerColumn struct {
	OriginalName      string  `json:"originalName,omitempty"`
	Name              string  `json:"name"`
	DataType          string  `json:"dataType"`
	Nullable          bool    `json:"nullable"`
	DefaultExpr       *string `json:"defaultExpr,omitempty"`
	PrimaryKey           bool    `json:"primaryKey"`
	PrimaryKeyOrdinal    int     `json:"primaryKeyOrdinal,omitempty"`
	PrimaryKeyDesc       bool    `json:"primaryKeyDesc,omitempty"`
	PrimaryKeyTableLevel bool    `json:"primaryKeyTableLevel,omitempty"`
	AutoIncrement     bool    `json:"autoIncrement"`
	IdentityKind      string  `json:"identityKind,omitempty"` // "" | "always" | "by_default" | "by_default_on_null"
	IsGenerated       bool    `json:"isGenerated"`
	GeneratedExpr     string  `json:"generatedExpr,omitempty"`
	GeneratedStored   bool    `json:"generatedStored"`
	OnUpdateExpr      string  `json:"onUpdateExpr,omitempty"`
	Comment           string  `json:"comment,omitempty"`
	Charset           string  `json:"charset,omitempty"`
	CollationSchema   string  `json:"collationSchema,omitempty"`
	Collation         string  `json:"collation,omitempty"`
}

// DesignerIndex describes one index on the designed table.
type DesignerIndex struct {
	OriginalName   string   `json:"originalName,omitempty"`
	Name           string   `json:"name"`
	Unique         bool     `json:"unique"`
	Method         string   `json:"method,omitempty"`
	Columns        []string `json:"columns"`
	PrefixLengths  []int    `json:"prefixLengths,omitempty"`
	ConstraintName string   `json:"constraintName,omitempty"`
	IsPrimary      bool     `json:"isPrimary"`
	IsExpression   bool     `json:"isExpression"`
	RawCreateSQL   string   `json:"rawCreateSql,omitempty"`
	WhereClause    string   `json:"whereClause,omitempty"`
}

// DesignerForeignKey describes one foreign key constraint on the designed table.
type DesignerForeignKey struct {
	OriginalName    string   `json:"originalName,omitempty"`
	Name            string   `json:"name"`
	Columns         []string `json:"columns"`
	RefSchema       string   `json:"refSchema,omitempty"`
	RefTable        string   `json:"refTable"`
	RefColumns      []string `json:"refColumns"`
	OnUpdate        string   `json:"onUpdate,omitempty"`
	OnDelete        string   `json:"onDelete,omitempty"`
	OnDeleteColumns []string `json:"onDeleteColumns,omitempty"`
	Deferrable      string   `json:"deferrable,omitempty"`
	Modifier        string   `json:"modifier,omitempty"`
}

// DesignerCheck describes one CHECK constraint on the designed table.
type DesignerCheck struct {
	OriginalName string `json:"originalName,omitempty"`
	Name         string `json:"name"`
	Expression   string `json:"expression"`
	Modifier     string `json:"modifier,omitempty"`
}

// DesignerTrigger describes a trigger attached to the table or a dependent view (e.g. SQLite INSTEAD OF trigger).
type DesignerTrigger struct {
	Name       string `json:"name"`
	Timing     string `json:"timing,omitempty"`
	Event      string `json:"event,omitempty"`
	Status     string `json:"status,omitempty"`
	Definition string `json:"definition"`
	TargetView string `json:"targetView,omitempty"`
}

// DesignerDependentView describes a view that depends on the designed table and any INSTEAD OF triggers on it.
// Views are ordered in creation/dependency order (a view referencing another view appears after its dependency).
type DesignerDependentView struct {
	Name              string            `json:"name"`
	Definition        string            `json:"definition"`
	Bequeath          string            `json:"bequeath,omitempty"`
	InsteadOfTriggers []DesignerTrigger `json:"insteadOfTriggers,omitempty"`
}

// TableDesignSpec is the complete structural model of a table inspected from or edited in the Table Designer.
type TableDesignSpec struct {
	Database           string                  `json:"database"`
	Schema             string                  `json:"schema,omitempty"`
	Table              string                  `json:"table"`
	Dialect            EngineType              `json:"dialect,omitempty"`
	Engine             string                  `json:"engine,omitempty"`
	Charset            string                  `json:"charset,omitempty"`
	Collation          string                  `json:"collation,omitempty"`
	Comment            string                  `json:"comment,omitempty"`
	WithoutRowID       bool                    `json:"withoutRowId,omitempty"`
	Strict             bool                    `json:"strict,omitempty"`
	Columns            []DesignerColumn        `json:"columns"`
	Indexes            []DesignerIndex         `json:"indexes"`
	ForeignKeys        []DesignerForeignKey    `json:"foreignKeys"`
	Checks             []DesignerCheck         `json:"checks"`
	Triggers           []DesignerTrigger       `json:"triggers,omitempty"`
	DependentViews     []DesignerDependentView `json:"dependentViews,omitempty"`
	CreateTableSQL     string                  `json:"createTableSql,omitempty"`
	Fingerprint        string                  `json:"fingerprint,omitempty"`
	UnsupportedReasons []string                `json:"unsupportedReasons,omitempty"`
	ReadOnly           bool                    `json:"readOnly"`
	TableIdentity      *TableIdentity          `json:"tableIdentity,omitempty"`
}

// TableDesignPlanRequest requests an authoritative single-source SQL migration preview for create or alter mode.
type TableDesignPlanRequest struct {
	ConnectionID        string          `json:"connectionId"`
	Database            string          `json:"database"`
	Schema              string          `json:"schema,omitempty"`
	Mode                string          `json:"mode"` // "create" | "alter"
	OriginalTable       string          `json:"originalTable,omitempty"`
	Draft               TableDesignSpec `json:"draft"`
	OriginalFingerprint string          `json:"originalFingerprint,omitempty"`
}

// MigrationStepPreview describes one ordered DDL step rendered verbatim in SQL Preview and executed on Apply.
type MigrationStepPreview struct {
	Index int      `json:"index"`
	Title string   `json:"title"`
	SQL   string   `json:"sql"`
	Notes []string `json:"notes,omitempty"`
}

// TableDesignPlan is the authoritative backend preview returned to the Table Designer SQL Preview tab.
type TableDesignPlan struct {
	Mode                 string                  `json:"mode"` // "create" | "alter"
	Engine               EngineType              `json:"engine"`
	TargetSnapshot       OperationTargetSnapshot `json:"targetSnapshot"`
	PlanAtomicity        DDLAtomicity            `json:"planAtomicity"`
	RequiresTableRebuild bool                    `json:"requiresTableRebuild"`
	Steps                []MigrationStepPreview  `json:"steps"`
	Warnings             []string                `json:"warnings,omitempty"`
	UnsupportedReasons   []string                `json:"unsupportedReasons,omitempty"`
	CanApply             bool                    `json:"canApply"`
	ConfirmTarget        string                  `json:"confirmTarget"`
	AffectedViews        []string                `json:"affectedViews,omitempty"`
	AffectedTriggers     []string                `json:"affectedTriggers,omitempty"`
	OriginalFingerprint  string                  `json:"originalFingerprint,omitempty"`
}

// ApplyTableDesignRequest executes a planned Table Designer create or alter migration pinned to TargetSnapshot.
// Execution returns the shared five-state *dto.MigrationReport.
type ApplyTableDesignRequest struct {
	ConnectionID        string                  `json:"connectionId"`
	Database            string                  `json:"database"`
	Schema              string                  `json:"schema,omitempty"`
	Mode                string                  `json:"mode"` // "create" | "alter"
	OriginalTable       string                  `json:"originalTable,omitempty"`
	Draft               TableDesignSpec         `json:"draft"`
	OriginalFingerprint string                  `json:"originalFingerprint,omitempty"`
	TargetSnapshot      OperationTargetSnapshot `json:"targetSnapshot"`
	ConfirmText         string                  `json:"confirmText,omitempty"`
}
