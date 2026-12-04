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
	// Completion tells, on an applied step of a PostgreSQL DROP, what removed its targets. Reports of other
	// operations and reports written before it existed leave it empty; only the outcome is known then.
	Completion StepCompletion `json:"completion,omitempty"`
	// Cascaded lists the targets of this step whose original object an earlier step of the batch removed, as
	// the batch's removal records prove, whatever this step's own outcome: every target when Completion is
	// cascaded, and some or all of them on a step that failed or did not run.
	Cascaded []CascadedTarget `json:"cascaded,omitempty"`
	// AlsoRemoved lists the selected targets of later steps that this step's own committed transaction removed
	// together with its own targets. Each of them is also in the Cascaded list of its own step.
	AlsoRemoved []RemovedTarget `json:"alsoRemoved,omitempty"`
	// ChangedTargets names the selected targets whose object this step could not confirm to be the one read before
	// step 0: the name led to another object or to none, or its schema was renamed, replaced or gone meanwhile (a
	// schema renamed away and back counts, although its relations may be the original ones). A tab showing one of
	// these names cannot tell which object it shows now. A target the step stopped for any other reason is not
	// listed, even when the step fails with ErrSchemaChanged.
	ChangedTargets []string `json:"changedTargets,omitempty"`
	// VerifyTargets lists the target names that post-check should verify when this step's outcome is unknown,
	// combining this step's explicit Targets with any selected cascade candidates that were guarded in the same
	// transaction (for example a column-owned sequence or partition on a PostgreSQL DROP whose COMMIT answer was
	// lost). Targets continues to express only the explicit SQL targets; when VerifyTargets is empty, callers
	// fall back to Targets.
	VerifyTargets []string `json:"verifyTargets,omitempty"`
}

// RemovedTarget is a selected target of another step that a step removed.
type RemovedTarget struct {
	Target string `json:"target"`
	// Step is the index of the step the target belongs to.
	Step int `json:"step"`
}

// RemovalSummary counts the removal records of a PostgreSQL DROP batch. There is one record per selected target
// whose original object a step of the batch removed in a transaction whose COMMIT the server confirmed, whatever
// the outcome of the target's own step, so every count is of distinct targets.
type RemovalSummary struct {
	// Targets is the number of targets with a removal record.
	Targets int `json:"targets"`
	// ExplicitSteps is the number of applied steps whose own statement ran and committed.
	ExplicitSteps int `json:"explicitSteps"`
	// Cascaded counts, per removing step in step order, the targets of other steps it removed.
	Cascaded []CascadeCount `json:"cascaded,omitempty"`
}

// CascadeCount is the number of targets of other steps that one step removed.
type CascadeCount struct {
	ByStep int `json:"byStep"`
	Count  int `json:"count"`
}

// StepCompletion tells what removed the targets of an applied step.
type StepCompletion string

const (
	// CompletionExplicit: the step's own statement ran and its transaction committed.
	CompletionExplicit StepCompletion = "explicit"
	// CompletionCascaded: earlier steps removed every target, as Cascaded tells; this step sent nothing.
	CompletionCascaded StepCompletion = "cascaded"
)

// CascadedTarget is a target that an earlier step of the batch removed: that step's own transaction locked and
// checked the target's original object before its DROP, found the original OID gone after it, and the server
// confirmed its COMMIT.
type CascadedTarget struct {
	Target string `json:"target"`
	// ByStep is the index of the step that removed it.
	ByStep int `json:"byStep"`
}

// MigrationReport is the shared five-state report of the cleanup operations (TRUNCATE and DROP).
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
	// Removal counts what a PostgreSQL DROP batch removed, from the same removal records as the steps' Cascaded
	// and AlsoRemoved lists. Reports of other operations leave it nil.
	Removal         *RemovalSummary `json:"removal,omitempty"`
	CredentialSaved bool            `json:"credentialSaved,omitempty"`
	SaveWarning     string          `json:"saveWarning,omitempty"`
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
	// confirmed gone: the operation was disconnected (lifecycle or tunnel abort), or the session was lost.
	// False means the check stopped for another reason (caller cancellation or deadline, a canceled statement,
	// a transaction whose end is not confirmed, ...).
	Disconnected bool `json:"disconnected,omitempty"`
}

// CleanupVerifyResult lists the check of every requested target, in request order.
type CleanupVerifyResult struct {
	Targets         []CleanupVerifyTargetResult `json:"targets"`
	CredentialSaved bool                        `json:"credentialSaved,omitempty"`
	SaveWarning     string                      `json:"saveWarning,omitempty"`
}

// DropVerifyRequest asks, after a DROP whose outcome is unknown, whether each target object name is currently
// visible in the catalog on the report's original physical target. It is pinned to the report's TargetSnapshot
// via AcquireOperation and returns results only for the requested targets.
type DropVerifyRequest struct {
	ConnectionID   string                  `json:"connectionId"`
	Database       string                  `json:"database"`
	Schema         string                  `json:"schema,omitempty"`
	Targets        []string                `json:"targets"`
	TargetSnapshot OperationTargetSnapshot `json:"targetSnapshot"`
}

// DropVerifyStatus is what checking one DROP target in the catalog found at the time of the check. Even a
// visible same-named object may have been recreated afterward, so none of these statuses proves the DROP outcome.
type DropVerifyStatus string

const (
	// DropVerifyVisible: an object with the target name is currently visible in the catalog (ActualKind tells
	// its kind, or "" for a kind outside cleanup's supported object kinds).
	DropVerifyVisible DropVerifyStatus = "visible"
	// DropVerifyNotFound: no object with the target name is visible in the catalog to the current account.
	DropVerifyNotFound DropVerifyStatus = "not_found"
	// DropVerifyNoPrivilege: the current account may not inspect the catalog for the target; RawDBError keeps
	// the server's own text.
	DropVerifyNoPrivilege DropVerifyStatus = "no_privilege"
	// DropVerifyFailed: the catalog check failed for another reason; ErrorCode and RawDBError tell which.
	DropVerifyFailed DropVerifyStatus = "failed"
	// DropVerifyNotChecked: the catalog check did not complete or never started; Disconnected tells whether a
	// lost connection is the confirmed reason.
	DropVerifyNotChecked DropVerifyStatus = "not_checked"
)

// DropVerifyTargetResult is the catalog check of one target object after an unknown DROP.
type DropVerifyTargetResult struct {
	Target       string           `json:"target"`
	Status       DropVerifyStatus `json:"status"`
	ActualKind   ObjectKind       `json:"actualKind,omitempty"`
	ErrorCode    ErrorCode        `json:"errorCode,omitempty"`
	RawDBError   string           `json:"rawDbError,omitempty"`
	Disconnected bool             `json:"disconnected,omitempty"`
}

// DropVerifyResult lists the catalog check of every requested DROP target, in request order.
type DropVerifyResult struct {
	Targets []DropVerifyTargetResult `json:"targets"`
	// BatchWarning reports a batch teardown error (such as failing to end a read-only transaction after all
	// target lookups already completed) alongside the preserved per-target observations.
	BatchWarning    string `json:"batchWarning,omitempty"`
	CredentialSaved bool   `json:"credentialSaved,omitempty"`
	SaveWarning     string `json:"saveWarning,omitempty"`
}
