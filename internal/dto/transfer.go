package dto

// TransferKind identifies a streaming file transfer task direction and mode.
type TransferKind string

const (
	TransferKindExportSQL  TransferKind = "export_sql"
	TransferKindImportSQL  TransferKind = "import_sql"
	TransferKindExportData TransferKind = "export_data"
	TransferKindImportData TransferKind = "import_data"
)

// DataFileFormat identifies a streaming structured data file format.
type DataFileFormat string

const (
	DataFormatCSV       DataFileFormat = "csv"
	DataFormatJSONArray DataFileFormat = "json_array"
	DataFormatNDJSON    DataFileFormat = "ndjson"
)

// DataColumnMapping maps one source column from a CSV/JSON file onto a target table column.
type DataColumnMapping struct {
	SourceColumn string `json:"sourceColumn"`
	TargetColumn string `json:"targetColumn"`
	Skip         bool   `json:"skip"`
}

// TransferStatus reports the authoritative lifecycle or terminal status of a transfer task.
type TransferStatus string

const (
	TransferStatusRunning        TransferStatus = "running"
	TransferStatusSucceeded      TransferStatus = "succeeded"
	TransferStatusPartialFailed  TransferStatus = "partial_failed"
	TransferStatusFailed         TransferStatus = "failed"
	TransferStatusCanceled       TransferStatus = "canceled"
	TransferStatusOutcomeUnknown TransferStatus = "outcome_unknown"
)

// ExportSQLPreviewRequest previews exportability, missing FK parents, and snapshot warnings
// without creating any PlanStore entry or temporary file.
type ExportSQLPreviewRequest struct {
	ConnectionID string   `json:"connectionId"`
	Database     string   `json:"database"`
	Schema       string   `json:"schema,omitempty"`
	Tables       []string `json:"tables"`
	IncludeDDL   bool     `json:"includeDdl"`
	IncludeData  bool     `json:"includeData"`
}

// ExportUnsupportedObject lists one table that cannot be faithfully round-tripped and why.
type ExportUnsupportedObject struct {
	Table   string   `json:"table"`
	Reasons []string `json:"reasons"`
}

// ExportSQLPreview carries target identity snapshot, blocking unsupported objects,
// missing same-schema/same-DB parents (ExternalFKParents), cross-schema/cross-DB parents,
// and snapshot consistency warnings.
type ExportSQLPreview struct {
	TargetSnapshot       OperationTargetSnapshot   `json:"targetSnapshot"`
	UnsupportedObjects   []ExportUnsupportedObject `json:"unsupportedObjects,omitempty"`
	ExternalFKParents    []string                  `json:"externalFkParents,omitempty"`
	CrossSchemaFKParents []string                  `json:"crossSchemaFkParents,omitempty"`
	SnapshotWarnings     []string                  `json:"snapshotWarnings,omitempty"`
	CanExport            bool                      `json:"canExport"`
	CredentialSaved      bool                      `json:"credentialSaved,omitempty"`
	SaveWarning          string                    `json:"saveWarning,omitempty"`
}

// ExportSQLRequest runs a streaming same-dialect SQL export to FilePath using TargetSnapshot.
type ExportSQLRequest struct {
	TaskID           string                  `json:"taskId"`
	ConnectionID     string                  `json:"connectionId"`
	Database         string                  `json:"database"`
	Schema           string                  `json:"schema,omitempty"`
	Tables           []string                `json:"tables"`
	FilePath         string                  `json:"filePath"`
	IncludeDDL       bool                    `json:"includeDdl"`
	IncludeData      bool                    `json:"includeData"`
	IncludeDropTable bool                    `json:"includeDropTable,omitempty"` // Only allowed when IncludeDDL == true
	BatchRows        int                     `json:"batchRows,omitempty"`        // 1..500, default 100
	MaxBatchBytes    int                     `json:"maxBatchBytes,omitempty"`    // Default 4 MiB, max <= 64 MiB
	TargetSnapshot   OperationTargetSnapshot `json:"targetSnapshot"`             // Verified via AcquireOperation
}

// ImportSQLPreviewRequest inspects local file metadata and a bounded text preview (<= 8 KiB / 20 lines)
// plus the credential-free OperationTargetSnapshot without dialing the database.
type ImportSQLPreviewRequest struct {
	ConnectionID string `json:"connectionId"`
	Database     string `json:"database"`
	Schema       string `json:"schema,omitempty"`
	FilePath     string `json:"filePath"`
}

// ImportSQLPreview describes the selected SQL script and starting execution target before import.
type ImportSQLPreview struct {
	TargetSnapshot   OperationTargetSnapshot `json:"targetSnapshot"`
	FilePath         string                  `json:"filePath"`
	FileSizeBytes    int64                   `json:"fileSizeBytes"`
	FileModTimeNs    string                  `json:"fileModTimeNs,omitempty"`
	FileHeadSHA256   string                  `json:"fileHeadSha256,omitempty"`
	StartingDB       string                  `json:"startingDb"`
	StartingSchema   string                  `json:"startingSchema,omitempty"`
	PreviewText      string                  `json:"previewText"`
	PreviewTruncated bool                    `json:"previewTruncated"`
	ConfirmTarget    string                  `json:"confirmTarget"`
	Warnings         []string                `json:"warnings,omitempty"`
}

// ImportSQLRequest streams a SQL file through sqlsplit.Scan into a dedicated physical connection.
type ImportSQLRequest struct {
	TaskID                 string                  `json:"taskId"`
	ConnectionID           string                  `json:"connectionId"`
	Database               string                  `json:"database"`
	Schema                 string                  `json:"schema,omitempty"`
	FilePath               string                  `json:"filePath"`
	ExpectedFileSizeBytes  int64                   `json:"expectedFileSizeBytes,omitempty"`
	ExpectedFileModTimeNs  string                  `json:"expectedFileModTimeNs,omitempty"`
	ExpectedFileHeadSHA256 string                  `json:"expectedFileHeadSha256,omitempty"`
	ContinueOnError        bool                    `json:"continueOnError,omitempty"` // Effective only outside explicit tx when healthy & definitive server error
	TargetSnapshot         OperationTargetSnapshot `json:"targetSnapshot"`            // Required, verified via AcquireOperation
}

// ExportDataPreviewRequest previews single-table structured data exportability,
// available columns, and snapshot warnings without creating any temporary file.
type ExportDataPreviewRequest struct {
	ConnectionID string `json:"connectionId"`
	Database     string `json:"database"`
	Schema       string `json:"schema,omitempty"`
	Table        string `json:"table"`
}

// ExportDataPreview carries target identity snapshot, table columns, blocking unsupported reasons,
// and snapshot consistency warnings for CSV/JSON table export.
type ExportDataPreview struct {
	TargetSnapshot     OperationTargetSnapshot `json:"targetSnapshot"`
	Columns            []ColumnDetail          `json:"columns"`
	UnsupportedReasons []string                `json:"unsupportedReasons,omitempty"`
	SnapshotWarnings   []string                `json:"snapshotWarnings,omitempty"`
	CanExport          bool                    `json:"canExport"`
	CredentialSaved    bool                    `json:"credentialSaved,omitempty"`
	SaveWarning        string                  `json:"saveWarning,omitempty"`
}

// ExportDataRequest runs a streaming single-table CSV/JSON export to FilePath using TargetSnapshot.
type ExportDataRequest struct {
	TaskID         string                  `json:"taskId"`
	ConnectionID   string                  `json:"connectionId"`
	Database       string                  `json:"database"`
	Schema         string                  `json:"schema,omitempty"`
	Table          string                  `json:"table"`
	FilePath       string                  `json:"filePath"`
	Format         DataFileFormat          `json:"format"`
	Columns        []string                `json:"columns,omitempty"`       // Optional subset; empty exports all non-unsupported columns
	Delimiter      string                  `json:"delimiter,omitempty"`     // CSV only: ",", ";", or "\t" (default ",")
	IncludeHeader  bool                    `json:"includeHeader,omitempty"` // CSV only: emit header row
	IncludeBOM     bool                    `json:"includeBom,omitempty"`    // CSV only: prepend UTF-8 BOM
	NullToken      string                  `json:"nullToken,omitempty"`     // CSV only: string emitted for SQL NULL (e.g. "", "\\N", "NULL")
	LineEnding     string                  `json:"lineEnding,omitempty"`    // "lf" (default) | "crlf"
	PrettyJSON     bool                    `json:"prettyJson,omitempty"`    // json_array only: indented JSON output
	TargetSnapshot OperationTargetSnapshot `json:"targetSnapshot"`          // Verified via AcquireOperation
}

// ImportDataPreviewRequest inspects local file metadata, bounded sample rows (<= 64 KiB / <= 20 rows),
// and credential-free target/idle-column metadata without dialing the database.
type ImportDataPreviewRequest struct {
	ConnectionID string         `json:"connectionId"`
	Database     string         `json:"database"`
	Schema       string         `json:"schema,omitempty"`
	Table        string         `json:"table"`
	FilePath     string         `json:"filePath"`
	Format       DataFileFormat `json:"format,omitempty"`    // Empty = auto-detect from content/extension
	Delimiter    string         `json:"delimiter,omitempty"` // CSV only: ",", ";", or "\t"
	HasHeader    bool           `json:"hasHeader"`           // CSV only: true if row 1 contains column names
}

// ImportDataPreview describes the selected CSV/JSON file, bounded sample rows, target table columns
// (when available via idle metadata connection), and suggested column mappings before import.
type ImportDataPreview struct {
	TargetSnapshot    OperationTargetSnapshot `json:"targetSnapshot"`
	FilePath          string                  `json:"filePath"`
	FileSizeBytes     int64                   `json:"fileSizeBytes"`
	FileModTimeNs     string                  `json:"fileModTimeNs,omitempty"`  // Lossless decimal string (UnixNano)
	FileHeadSHA256    string                  `json:"fileHeadSha256,omitempty"` // SHA-256 of bounded file prefix
	DetectedFormat    DataFileFormat          `json:"detectedFormat"`
	DetectedDelimiter string                  `json:"detectedDelimiter,omitempty"`
	DetectedColumns   []string                `json:"detectedColumns"`
	SampleRows        [][]string              `json:"sampleRows"` // Bounded <= 20 rows
	TargetColumns     []ColumnDetail          `json:"targetColumns,omitempty"`
	SuggestedMappings []DataColumnMapping     `json:"suggestedMappings,omitempty"`
	ConfirmTarget     string                  `json:"confirmTarget"`
	Warnings          []string                `json:"warnings,omitempty"`
	PreviewTruncated  bool                    `json:"previewTruncated"`
}

// ImportDataRequest streams a CSV, JSON Array, or NDJSON file into one target table on a dedicated connection.
type ImportDataRequest struct {
	TaskID                 string                  `json:"taskId"`
	ConnectionID           string                  `json:"connectionId"`
	Database               string                  `json:"database"`
	Schema                 string                  `json:"schema,omitempty"`
	Table                  string                  `json:"table"`
	FilePath               string                  `json:"filePath"`
	Format                 DataFileFormat          `json:"format"`
	Delimiter              string                  `json:"delimiter,omitempty"`         // CSV only: ",", ";", or "\t" (default ",")
	HasHeader              bool                    `json:"hasHeader"`                   // CSV only: skip row 1 as header
	NullToken              string                  `json:"nullToken,omitempty"`         // CSV only: token interpreted as SQL NULL (e.g. "\\N", "NULL")
	EmptyStringAsNull      bool                    `json:"emptyStringAsNull,omitempty"` // CSV only: treat empty string "" as SQL NULL
	Mappings               []DataColumnMapping     `json:"mappings"`
	BatchRows              int                     `json:"batchRows,omitempty"`              // Default 500, max 2000
	ContinueOnError        bool                    `json:"continueOnError,omitempty"`        // false: single atomic tx; true: row-isolated continue
	ConfirmTarget          string                  `json:"confirmTarget,omitempty"`          // Required for production (red) connections
	TargetSnapshot         OperationTargetSnapshot `json:"targetSnapshot"`                   // Required, verified via AcquireOperation
	ExpectedFileSizeBytes  int64                   `json:"expectedFileSizeBytes,omitempty"`  // Optional staleness check
	ExpectedFileModTimeNs  string                  `json:"expectedFileModTimeNs,omitempty"`  // Optional staleness check (lossless decimal string)
	ExpectedFileHeadSHA256 string                  `json:"expectedFileHeadSha256,omitempty"` // Optional staleness check
}

// TransferProgressEvent is pushed at throttled intervals (~100ms) over Wails event "transfer:progress".
type TransferProgressEvent struct {
	TaskID                 string         `json:"taskId"`
	Kind                   TransferKind   `json:"kind"`
	Status                 TransferStatus `json:"status"`
	CurrentObject          string         `json:"currentObject,omitempty"`
	CompletedTables        int            `json:"completedTables,omitempty"`
	TotalTables            int            `json:"totalTables,omitempty"`
	RowsProcessed          int64          `json:"rowsProcessed,omitempty"`
	BytesProcessed         int64          `json:"bytesProcessed"`
	TotalBytes             int64          `json:"totalBytes,omitempty"`
	ExecutedStmts          int64          `json:"executedStmts,omitempty"`
	ExecutedSucceededStmts int64          `json:"executedSucceededStmts,omitempty"` // Display as executed-succeeded statements, never committed count
	FailedStmts            int64          `json:"failedStmts,omitempty"`
	FailedRows             int64          `json:"failedRows,omitempty"`
	CurrentLine            int            `json:"currentLine,omitempty"`
}

// ImportStatementError records one failed or outcome-unknown statement during SQL import.
type ImportStatementError struct {
	Index      int         `json:"index"`
	Line       int         `json:"line"`
	SQLPreview string      `json:"sqlPreview"` // Truncated to 240 runes
	ErrorCode  ErrorCode   `json:"errorCode"`
	Message    string      `json:"message"`
	Outcome    StepOutcome `json:"outcome"` // failed | rolled_back | outcome_unknown
}

// ImportRowError records one failed or outcome-unknown row during CSV/JSON data import.
type ImportRowError struct {
	RowNumber int64       `json:"rowNumber"` // 1-based data row number
	Line      int64       `json:"line"`      // 1-based source file line number (0 if unavailable)
	Message   string      `json:"message"`
	ErrorCode ErrorCode   `json:"errorCode"`
	Outcome   StepOutcome `json:"outcome"` // failed | rolled_back | outcome_unknown
}

// TransferResult is the authoritative terminal report returned by SQL and structured data transfers.
type TransferResult struct {
	TaskID                  string                 `json:"taskId"`
	Kind                    TransferKind           `json:"kind"`
	Status                  TransferStatus         `json:"status"`
	FilePath                string                 `json:"filePath"`
	DurationMs              int64                  `json:"durationMs"`
	Format                  DataFileFormat         `json:"format,omitempty"`
	TablesExported          int                    `json:"tablesExported,omitempty"`
	RowsExported            int64                  `json:"rowsExported,omitempty"`
	BytesWritten            int64                  `json:"bytesWritten,omitempty"`
	RowsImported            int64                  `json:"rowsImported,omitempty"`
	FailedRows              int64                  `json:"failedRows,omitempty"`
	UsedFastCopy            bool                   `json:"usedFastCopy,omitempty"`
	SnapshotWarnings        []string               `json:"snapshotWarnings,omitempty"`
	ExternalFKPrerequisites []string               `json:"externalFkPrerequisites,omitempty"`
	ExecutedStmts           int64                  `json:"executedStmts,omitempty"`
	ExecutedSucceededStmts  int64                  `json:"executedSucceededStmts,omitempty"` // Display as executed-succeeded statements, never committed count
	FailedStmts             int64                  `json:"failedStmts,omitempty"`
	TxRolledBackOnError     bool                   `json:"txRolledBackOnError,omitempty"`     // True only when an active tx without implicit commit was confirmed rolled back
	UncommittedTxRolledBack bool                   `json:"uncommittedTxRolledBack,omitempty"` // True only when EOF uncommitted tx was confirmed rolled back
	RequireInspectDDL       bool                   `json:"requireInspectDdl,omitempty"`
	UnknownStmtIndex        int                    `json:"unknownStmtIndex,omitempty"`
	UnknownStmtLine         int                    `json:"unknownStmtLine,omitempty"`
	Errors                  []ImportStatementError `json:"errors,omitempty"`
	RowErrors               []ImportRowError       `json:"rowErrors,omitempty"`
	CredentialSaved         bool                   `json:"credentialSaved,omitempty"`
	SaveWarning             string                 `json:"saveWarning,omitempty"`
}
