package dto

// DDLAtomicity classifies the execution atomicity boundary of a DDL or cleanup plan.
type DDLAtomicity string

const (
	AtomicityTransactional DDLAtomicity = "transactional"
	AtomicitySingleStmt    DDLAtomicity = "single_stmt"
	AtomicityNonAtomic     DDLAtomicity = "non_atomic"
)

// StepOutcome represents the authoritative five-state outcome of one DDL or cleanup execution unit.
type StepOutcome string

const (
	StepApplied        StepOutcome = "applied"
	StepRolledBack     StepOutcome = "rolled_back"
	StepFailed         StepOutcome = "failed"
	StepNotRun         StepOutcome = "not_run"
	StepOutcomeUnknown StepOutcome = "outcome_unknown"
)

// CleanupAction identifies a database overview cleanup operation.
type CleanupAction string

const (
	CleanupActionTruncate CleanupAction = "truncate"
	CleanupActionDrop     CleanupAction = "drop"
)

// ObjectKind identifies the type of schema object targeted by DropObjects.
type ObjectKind string

const (
	ObjectTable    ObjectKind = "table"
	ObjectView     ObjectKind = "view"
	ObjectMatView  ObjectKind = "matview"
	ObjectSequence ObjectKind = "sequence"
)

// ObjectRef identifies a single schema object by kind and name.
type ObjectRef struct {
	Kind ObjectKind `json:"kind"`
	Name string     `json:"name"`
}

// OperationTargetSnapshot captures public physical target metadata (never credentials) at preview time.
// Execution endpoints verify this snapshot via session.Manager.AcquireOperation(..., expected) and
// expectedConfigVersion so config edits after preview (e.g. SQLite a.db -> b.db) fail closed.
type OperationTargetSnapshot struct {
	ConnectionID   string     `json:"connectionId"`
	ConfigVersion  uint64     `json:"configVersion"`
	LifecycleEpoch uint64     `json:"lifecycleEpoch"`
	Engine         EngineType `json:"engine"` // configured driver type matching ResolvedConfig.Engine
	Host           string     `json:"host,omitempty"`
	Port           int        `json:"port,omitempty"`
	FilePath       string     `json:"filePath,omitempty"`
	Database       string     `json:"database"`
	Schema         string     `json:"schema,omitempty"`
	ReadOnly       bool       `json:"readOnly"`
}

// CleanupPreviewRequest requests an authoritative backend preview of TRUNCATE or DROP steps.
type CleanupPreviewRequest struct {
	Action          CleanupAction `json:"action"`
	ConnectionID    string        `json:"connectionId"`
	Database        string        `json:"database"`
	Schema          string        `json:"schema,omitempty"`
	Tables          []string      `json:"tables,omitempty"`
	Objects         []ObjectRef   `json:"objects,omitempty"`
	RestartIdentity bool          `json:"restartIdentity,omitempty"`
	Cascade         bool          `json:"cascade,omitempty"`
	ContinueOnError bool          `json:"continueOnError,omitempty"`
}

// CleanupPreviewStep describes one real database execution unit shared verbatim between preview and execution.
type CleanupPreviewStep struct {
	Index   int      `json:"index"`
	Targets []string `json:"targets"`
	Title   string   `json:"title"`
	SQL     string   `json:"sql"`
	Params  []string `json:"params,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

// CleanupPreview is the authoritative backend preview returned to the confirmation dialog.
type CleanupPreview struct {
	Action               CleanupAction           `json:"action"`
	Engine               EngineType              `json:"engine"`
	TargetSnapshot       OperationTargetSnapshot `json:"targetSnapshot"`
	PlanAtomicity        DDLAtomicity            `json:"planAtomicity"`
	Steps                []CleanupPreviewStep    `json:"steps"`
	Warnings             []string                `json:"warnings,omitempty"`
	MayAffectOtherTables bool                    `json:"mayAffectOtherTables,omitempty"`
	ConfirmTarget        string                  `json:"confirmTarget"`
}

// MigrationStepResult reports the five-state result of one execution unit.
type MigrationStepResult struct {
	Index        int         `json:"index"`
	Targets      []string    `json:"targets,omitempty"`
	Title        string      `json:"title"`
	SQL          string      `json:"sql"`
	Outcome      StepOutcome `json:"outcome"`
	ErrorCode    ErrorCode   `json:"errorCode,omitempty"`
	RawDBError   string      `json:"rawDbError,omitempty"`
	RecoveryFact string      `json:"recoveryFact,omitempty"` // "verify_object_exists" | "verify_table_data"
}

// MigrationReport is the shared five-state report for cleanup operations and table migrations.
type MigrationReport struct {
	Action               CleanupAction         `json:"action,omitempty"`
	PlanAtomicity        DDLAtomicity          `json:"planAtomicity"`
	OverallStatus        string                `json:"overallStatus"` // succeeded | rolled_back | partial_applied | failed | outcome_unknown
	StepResults          []MigrationStepResult `json:"stepResults"`
	MayAffectOtherTables bool                  `json:"mayAffectOtherTables,omitempty"`
	RequireInspectDDL    bool                  `json:"requireInspectDdl"`
	SucceededCount       int                   `json:"succeededCount"`
	FailedCount          int                   `json:"failedCount"`
	UnknownCount         int                   `json:"unknownCount"`
	CredentialSaved      bool                  `json:"credentialSaved,omitempty"`
	SaveWarning          string                `json:"saveWarning,omitempty"`
}

// TruncateTablesRequest executes table truncation for one or more tables pinned to TargetSnapshot.
type TruncateTablesRequest struct {
	ConnectionID    string                  `json:"connectionId"`
	Database        string                  `json:"database"`
	Schema          string                  `json:"schema,omitempty"`
	Tables          []string                `json:"tables"`
	RestartIdentity bool                    `json:"restartIdentity,omitempty"`
	Cascade         bool                    `json:"cascade,omitempty"`
	ContinueOnError bool                    `json:"continueOnError,omitempty"`
	TargetSnapshot  OperationTargetSnapshot `json:"targetSnapshot"`
	ConfirmText     string                  `json:"confirmText,omitempty"`
}

// DropObjectsRequest executes object removal for one or more schema objects pinned to TargetSnapshot.
type DropObjectsRequest struct {
	ConnectionID    string                  `json:"connectionId"`
	Database        string                  `json:"database"`
	Schema          string                  `json:"schema,omitempty"`
	Objects         []ObjectRef             `json:"objects"`
	Cascade         bool                    `json:"cascade,omitempty"`
	ContinueOnError bool                    `json:"continueOnError,omitempty"`
	TargetSnapshot  OperationTargetSnapshot `json:"targetSnapshot"`
	ConfirmText     string                  `json:"confirmText,omitempty"`
}

// CleanupVerifyRequest asks, after a TRUNCATE whose outcome is unknown, whether each target table still has a
// row the connection's account can see. It names the targets of the report only and is pinned to the report's
// TargetSnapshot: it accepts no SQL, filter, offset or order.
type CleanupVerifyRequest struct {
	ConnectionID   string                  `json:"connectionId"`
	Database       string                  `json:"database"`
	Schema         string                  `json:"schema,omitempty"`
	Tables         []string                `json:"tables"`
	TargetSnapshot OperationTargetSnapshot `json:"targetSnapshot"`
}

// CleanupVerifyStatus is what checking one target found at the time of the check. Only the two "rows" statuses
// come from a read, and only from a read of the object the check confirmed to be a table.
type CleanupVerifyStatus string

const (
	// VerifyHasVisibleRows: the table has at least one row the current account can see.
	VerifyHasVisibleRows CleanupVerifyStatus = "has_visible_rows"
	// VerifyNoVisibleRows: the table has no row the current account can see (row security may hide some).
	VerifyNoVisibleRows CleanupVerifyStatus = "no_visible_rows"
	// VerifyTargetMissing: no object exists under the name.
	VerifyTargetMissing CleanupVerifyStatus = "target_missing"
	// VerifyKindChanged: the name now belongs to another kind of object; no row of it was read.
	VerifyKindChanged CleanupVerifyStatus = "kind_changed"
	// VerifyKindUnconfirmed: the catalog does not show the name to the current account (MySQL and MariaDB list
	// only what an account may access), so it could not be confirmed to be a table; nothing under it was read.
	VerifyKindUnconfirmed CleanupVerifyStatus = "kind_unconfirmed"
	// VerifySchemaChanged: the schema name was renamed or replaced while the check ran (PostgreSQL), so the check
	// could not confirm which object it had bound; nothing was read.
	VerifySchemaChanged CleanupVerifyStatus = "schema_changed"
	// VerifyNoPrivilege: the current account may not check the target: it may not resolve the name (no USAGE on
	// the schema, say) or read the object. RawDBError keeps the server's own text.
	VerifyNoPrivilege CleanupVerifyStatus = "no_privilege"
	// VerifyFailed: the check failed for another reason; ErrorCode and RawDBError tell which.
	VerifyFailed CleanupVerifyStatus = "failed"
	// VerifyNotChecked: the check of this target did not complete, or never started because the check of an
	// earlier target stopped the run. Disconnected tells whether a lost connection is the confirmed reason.
	VerifyNotChecked CleanupVerifyStatus = "not_checked"
)

// CleanupVerifyTargetResult is the check of one target table.
type CleanupVerifyTargetResult struct {
	Table      string              `json:"table"`
	Status     CleanupVerifyStatus `json:"status"`
	ActualKind ObjectKind          `json:"actualKind,omitempty"`
	ErrorCode  ErrorCode           `json:"errorCode,omitempty"`
	RawDBError string              `json:"rawDbError,omitempty"`
	// Disconnected reports, on a target that was not checked, that the run stopped because the connection is
	// confirmed gone: the operation was disconnected, or the session was lost. False means an earlier check
	// stopped the run for another reason (a canceled statement, a transaction whose end is not confirmed, ...).
	Disconnected bool `json:"disconnected,omitempty"`
}

// CleanupVerifyResult lists the check of every requested target, in request order.
type CleanupVerifyResult struct {
	Targets         []CleanupVerifyTargetResult `json:"targets"`
	CredentialSaved bool                        `json:"credentialSaved,omitempty"`
	SaveWarning     string                      `json:"saveWarning,omitempty"`
}
