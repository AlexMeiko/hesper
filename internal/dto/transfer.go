package dto

// TransferKind identifies a streaming SQL file transfer task direction.
type TransferKind string

const (
	TransferKindExportSQL TransferKind = "export_sql"
	TransferKindImportSQL TransferKind = "import_sql"
)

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

// TransferResult is the authoritative terminal report returned by ExportTablesSQL and ImportSQLFile.
type TransferResult struct {
	TaskID                  string                 `json:"taskId"`
	Kind                    TransferKind           `json:"kind"`
	Status                  TransferStatus         `json:"status"`
	FilePath                string                 `json:"filePath"`
	DurationMs              int64                  `json:"durationMs"`
	TablesExported          int                    `json:"tablesExported,omitempty"`
	RowsExported            int64                  `json:"rowsExported,omitempty"`
	BytesWritten            int64                  `json:"bytesWritten,omitempty"`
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
	CredentialSaved         bool                   `json:"credentialSaved,omitempty"`
	SaveWarning             string                 `json:"saveWarning,omitempty"`
}
