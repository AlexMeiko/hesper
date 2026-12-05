package dto

// ER edge cardinality constants.
const (
	ERCardinalityOneToOne  = "1:1"
	ERCardinalityOneToMany = "1:N"
)

// ER graph table limits.
const (
	DefaultERMaxTables = 200
	HardMaxERTables    = 500
)

// ERGraphRequest configures a read-only ER graph inspection for a single database or schema.
type ERGraphRequest struct {
	ConnectionID string   `json:"connectionId"`
	Database     string   `json:"database"`
	Schema       string   `json:"schema,omitempty"`
	Tables       []string `json:"tables,omitempty"`
	MaxTables    int      `json:"maxTables,omitempty"`
}

// ERColumn describes one table column rendered inside an ER table node.
type ERColumn struct {
	Name         string  `json:"name"`
	DataType     string  `json:"dataType"`
	Nullable     bool    `json:"nullable"`
	IsPrimaryKey bool    `json:"isPrimaryKey"`
	IsForeignKey bool    `json:"isForeignKey"`
	IsUnique     bool    `json:"isUnique"`
	DefaultExpr  *string `json:"defaultExpr,omitempty"`
	Comment      string  `json:"comment,omitempty"`
}

// ERTableNode represents one table entity in the ER graph.
type ERTableNode struct {
	Name               string     `json:"name"`
	Schema             string     `json:"schema,omitempty"`
	Comment            string     `json:"comment,omitempty"`
	EstimatedRows      int64      `json:"estimatedRows"`
	Columns            []ERColumn `json:"columns"`
	PrimaryKeys        []string   `json:"primaryKeys"`
	UnsupportedReasons []string   `json:"unsupportedReasons,omitempty"`
}

// EREdge represents one foreign key relationship between source and target tables.
type EREdge struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	SourceTable    string   `json:"sourceTable"`
	SourceColumns  []string `json:"sourceColumns"`
	TargetSchema   string   `json:"targetSchema,omitempty"`
	TargetTable    string   `json:"targetTable"`
	TargetColumns  []string `json:"targetColumns"`
	Cardinality    string   `json:"cardinality"` // "1:1" | "1:N"
	OnUpdate       string   `json:"onUpdate,omitempty"`
	OnDelete       string   `json:"onDelete,omitempty"`
	CrossSchema    bool     `json:"crossSchema"`
	ExternalTarget bool     `json:"externalTarget"`
}

// ERGraphResult is the complete read-only ER graph returned for a database or schema.
type ERGraphResult struct {
	Engine      EngineType    `json:"engine"`
	Database    string        `json:"database"`
	Schema      string        `json:"schema,omitempty"`
	Tables      []ERTableNode `json:"tables"`
	Edges       []EREdge      `json:"edges"`
	Warnings    []string      `json:"warnings,omitempty"`
	Truncated   bool          `json:"truncated"`
	TotalTables int           `json:"totalTables"`
	DurationMs  int64         `json:"durationMs"`
}
