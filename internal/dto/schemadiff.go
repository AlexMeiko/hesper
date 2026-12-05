package dto

// Table-level schema diff status values.
const (
	SchemaDiffStatusIdentical    = "identical"
	SchemaDiffStatusOnlyInSource = "only_in_source"
	SchemaDiffStatusOnlyInTarget = "only_in_target"
	SchemaDiffStatusModified     = "modified"
	SchemaDiffStatusUnsupported  = "unsupported"
)

// Item-level change kind values inside a modified table.
const (
	SchemaDiffChangeAdded    = "added"
	SchemaDiffChangeRemoved  = "removed"
	SchemaDiffChangeModified = "modified"
)

// SchemaDiffRequest configures a read-only structural comparison between a source
// and target database/schema (or a single source/target table pair).
type SchemaDiffRequest struct {
	SourceConnectionID string   `json:"sourceConnectionId"`
	SourceDatabase     string   `json:"sourceDatabase"`
	SourceSchema       string   `json:"sourceSchema,omitempty"`
	SourceTable        string   `json:"sourceTable,omitempty"`
	TargetConnectionID string   `json:"targetConnectionId"`
	TargetDatabase     string   `json:"targetDatabase"`
	TargetSchema       string   `json:"targetSchema,omitempty"`
	TargetTable        string   `json:"targetTable,omitempty"`
	Tables             []string `json:"tables,omitempty"`
}

// FieldChange captures one normalized structural attribute difference between source and target.
type FieldChange struct {
	Field       string `json:"field"`
	SourceValue string `json:"sourceValue"`
	TargetValue string `json:"targetValue"`
}

// ColumnDiff describes a column added, removed, or modified relative to target.
type ColumnDiff struct {
	Name    string          `json:"name"`
	Kind    string          `json:"kind"` // "added" | "removed" | "modified"
	Source  *DesignerColumn `json:"source,omitempty"`
	Target  *DesignerColumn `json:"target,omitempty"`
	Changes []FieldChange   `json:"changes,omitempty"`
}

// IndexDiff describes a non-primary index added, removed, or modified relative to target.
type IndexDiff struct {
	Name    string         `json:"name"`
	Kind    string         `json:"kind"` // "added" | "removed" | "modified"
	Source  *DesignerIndex `json:"source,omitempty"`
	Target  *DesignerIndex `json:"target,omitempty"`
	Changes []FieldChange  `json:"changes,omitempty"`
}

// FKDiff describes a foreign key constraint added, removed, or modified relative to target.
type FKDiff struct {
	Name    string              `json:"name"`
	Kind    string              `json:"kind"` // "added" | "removed" | "modified"
	Source  *DesignerForeignKey `json:"source,omitempty"`
	Target  *DesignerForeignKey `json:"target,omitempty"`
	Changes []FieldChange       `json:"changes,omitempty"`
}

// CheckDiff describes a CHECK constraint added, removed, or modified relative to target.
type CheckDiff struct {
	Name    string         `json:"name"`
	Kind    string         `json:"kind"` // "added" | "removed" | "modified"
	Source  *DesignerCheck `json:"source,omitempty"`
	Target  *DesignerCheck `json:"target,omitempty"`
	Changes []FieldChange  `json:"changes,omitempty"`
}

// OptionDiff describes a table-level option difference (Engine, Charset, Collation, Comment, WithoutRowID, Strict).
type OptionDiff struct {
	Option      string `json:"option"`
	SourceValue string `json:"sourceValue"`
	TargetValue string `json:"targetValue"`
}

// TableDiffItem represents the complete comparison result for one table (or single table pair).
type TableDiffItem struct {
	TableName          string       `json:"tableName"`
	SourceTable        string       `json:"sourceTable,omitempty"`
	TargetTable        string       `json:"targetTable,omitempty"`
	Status             string       `json:"status"` // "identical" | "only_in_source" | "only_in_target" | "modified" | "unsupported"
	ColumnDiffs        []ColumnDiff `json:"columnDiffs,omitempty"`
	IndexDiffs         []IndexDiff  `json:"indexDiffs,omitempty"`
	FKDiffs            []FKDiff     `json:"fkDiffs,omitempty"`
	CheckDiffs         []CheckDiff  `json:"checkDiffs,omitempty"`
	OptionDiffs        []OptionDiff `json:"optionDiffs,omitempty"`
	SyncSQL            string       `json:"syncSql,omitempty"`
	SyncWarnings       []string     `json:"syncWarnings,omitempty"`
	UnsupportedReasons []string     `json:"unsupportedReasons,omitempty"`
	RequiresRebuild    bool         `json:"requiresRebuild,omitempty"`
}

// SchemaDiffSummary counts compared tables by classification status.
type SchemaDiffSummary struct {
	TotalTables  int `json:"totalTables"`
	Identical    int `json:"identical"`
	OnlyInSource int `json:"onlyInSource"`
	OnlyInTarget int `json:"onlyInTarget"`
	Modified     int `json:"modified"`
	Unsupported  int `json:"unsupported"`
}

// SchemaDiffResult is the complete read-only comparison output and preview-only Sync SQL script.
type SchemaDiffResult struct {
	SourceEngine   EngineType        `json:"sourceEngine"`
	TargetEngine   EngineType        `json:"targetEngine"`
	SourceLabel    string            `json:"sourceLabel"`
	TargetLabel    string            `json:"targetLabel"`
	SourceDatabase string            `json:"sourceDatabase"`
	SourceSchema   string            `json:"sourceSchema,omitempty"`
	TargetDatabase string            `json:"targetDatabase"`
	TargetSchema   string            `json:"targetSchema,omitempty"`
	SameEngine     bool              `json:"sameEngine"`
	Summary        SchemaDiffSummary `json:"summary"`
	Tables         []TableDiffItem   `json:"tables"`
	SyncSQL        string            `json:"syncSql"`
	Warnings       []string          `json:"warnings,omitempty"`
	DurationMs     int64             `json:"durationMs"`
}
