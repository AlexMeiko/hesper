package dto

// ExplainSQLRequest requests a plan-only EXPLAIN execution plan for one read-only SQL statement.
// Execution runs on a Track A metadata connection so it never disturbs an active Track B tab transaction.
type ExplainSQLRequest struct {
	TabID        string `json:"tabId,omitempty"`
	ConnectionID string `json:"connectionId"`
	Database     string `json:"database,omitempty"`
	Schema       string `json:"schema,omitempty"`
	SQL          string `json:"sql"`
	CursorOffset int    `json:"cursorOffset"` // UTF-8 byte offset >=0 when RunMode == "current"
	RunMode      string `json:"runMode"`      // "current" | "all" | "selection"
}

// ExplainNode is one normalized node in a hierarchical execution plan tree.
type ExplainNode struct {
	ID            string        `json:"id"`
	NodeType      string        `json:"nodeType"`
	Relation      string        `json:"relation,omitempty"`
	Alias         string        `json:"alias,omitempty"`
	IndexName     string        `json:"indexName,omitempty"`
	AccessType    string        `json:"accessType,omitempty"`
	StartupCost   *float64      `json:"startupCost,omitempty"`
	TotalCost     *float64      `json:"totalCost,omitempty"`
	PlanRows      *int64        `json:"planRows,omitempty"`
	PlanWidth     *int          `json:"planWidth,omitempty"`
	Filter        string        `json:"filter,omitempty"`
	JoinCondition string        `json:"joinCondition,omitempty"`
	Extra         []string      `json:"extra,omitempty"`
	Warnings      []string      `json:"warnings,omitempty"`
	Children      []ExplainNode `json:"children,omitempty"`
}

// ExplainResult carries the normalized execution plan tree, raw engine plan output,
// aggregated warnings, and elapsed planning duration.
type ExplainResult struct {
	Engine     EngineType  `json:"engine"`
	SQL        string      `json:"sql"`
	Summary    string      `json:"summary"`
	Root       ExplainNode `json:"root"`
	RawPlan    string      `json:"rawPlan"`
	Warnings   []string    `json:"warnings,omitempty"`
	DurationMs int64       `json:"durationMs"`
}
