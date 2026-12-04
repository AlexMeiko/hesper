package transfer

const (
	// DefaultBatchRows is the default number of rows grouped into one multi-row INSERT statement.
	DefaultBatchRows = 100
	// MaxBatchRows is the hard upper bound on rows per batched INSERT statement.
	MaxBatchRows = 500
	// DefaultMaxBatchBytes is the default encoded SQL byte cap for one batched INSERT statement (4 MiB).
	DefaultMaxBatchBytes = 4 << 20
	// ImportMaxStmtBytes is the shared upper bound for one SQL statement on both export and import (64 MiB).
	ImportMaxStmtBytes = 64 << 20
	// ImportMaxErrorDetails caps detailed per-statement error entries retained in TransferResult.Errors.
	ImportMaxErrorDetails = 200
	// ImportSQLPreviewRunes caps SQLPreview stored per ImportStatementError.
	ImportSQLPreviewRunes = 240
	// PreviewMaxBytes caps the bounded script preview read by PreviewImportSQL (8 KiB).
	PreviewMaxBytes = 8 << 10
	// PreviewMaxLines caps the number of lines returned in ImportSQLPreview.PreviewText.
	PreviewMaxLines = 20
)
