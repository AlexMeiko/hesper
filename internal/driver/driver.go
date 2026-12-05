package driver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

// ResolvedConfig carries complete decrypted parameters needed by a driver Opener.
// Never serialized to frontend or stored in app.db.
type ResolvedConfig struct {
	ConnectionID string
	Engine       dto.EngineType
	Host         string
	Port         int
	Username     string
	Password     string
	Database     string
	FilePath     string
	ReadOnly     bool
	TLS          dto.TLSConfig
	TimeoutSec   int
	ErrorCharset string // Fallback when the server does not report an error message encoding.
	// DialContext allows injecting custom transports (SSH tunnel or deterministic fault-injection proxy in tests).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// TunnelGen identifies the pooled SSH tunnel instance used to open this connection (0 when direct/transient).
	TunnelGen uint64
	// ConfigVersion is the monotonically increasing connection config version captured atomically at ResolveConfig time.
	ConfigVersion uint64
}

// BoundStatement is a parameterized SQL statement shared by execution and preview.
type BoundStatement struct {
	SQL  string
	Args []any
}

// ServerFact reports raw server identity facts obtained from the database after handshake.
type ServerFact struct {
	DetectedType      dto.EngineType
	ServerVersion     string
	CurrentDB         string
	CurrentSchema     string
	CurrentSearchPath string
	ServerConnID      string
	ServerService     string
	ServerPDB         string
	TransportMode     string
}

// ExecFact reports raw execution outcomes from non-row-returning statements.
type ExecFact struct {
	AffectedRows int64
	LastInsertID int64
	CommandTag   string
}

// BlobRegistrar allows drivers to offload binary or oversized cell values during streaming.
type BlobRegistrar func(contentType, filename string, data []byte) string

// RowStream streams query result rows incrementally without forcing full upfront buffering.
type RowStream interface {
	Columns() []dto.ColumnMeta
	Next(registerBlob BlobRegistrar) ([]dto.CellValue, bool, error)
	Close() error
}

// Conn is the minimal lifecycle interface held by internal/session for a single physical connection.
// Concrete driver connections implement additional small consumer interfaces as applicable.
type Conn interface {
	Ping(ctx context.Context) error
	Close() error
	ServerFact(ctx context.Context) (ServerFact, error)
	Capabilities(serverVersion string) dto.Capabilities
	Dialect() dto.EngineType
	// WriteSent returns true if the last statement wrote at least one byte onto the wire
	// since ResetWireTracker(), even if partial response bytes were received before disconnect.
	WriteSent() bool
	// WriteSentWithoutResponse returns true if the last statement wrote bytes onto the wire
	// and encountered a connection error before receiving any response bytes from the server.
	WriteSentWithoutResponse() bool
	// ResetWireTracker resets the per-command wire tracking before issuing a new SQL command.
	ResetWireTracker()
	// ClassifyError maps a raw driver error into a structured AppError fact (e.g., syntax, canceled, read-only, tx aborted).
	ClassifyError(err error, inTx bool) *dto.AppError
}

// Opener opens a physical database connection for one engine type.
type Opener interface {
	Type() dto.EngineType
	Open(ctx context.Context, cfg ResolvedConfig) (Conn, error)
}

// QueryExecutor is consumed by QueryService / Session for executing statements.
type QueryExecutor interface {
	Query(ctx context.Context, stmt BoundStatement) (RowStream, error)
	Exec(ctx context.Context, stmt BoundStatement) (ExecFact, error)
}

// ContextExecutor is implemented by drivers so dedicated OperationLease connections (e.g. cleanup DDL)
// can bind statement execution directly to the lease context and abort promptly on disconnect without
// changing Track B SQL editor cancel semantics.
type ContextExecutor interface {
	ExecWithContext(ctx context.Context, stmt BoundStatement) (ExecFact, error)
}

// ExecutionCanceler is consumed by Session to cancel an in-flight statement via bypass/protocol control.
// confirmed == true means the cancel signal has been processed by the server and will NOT arrive late
// to disturb a subsequent statement on the same physical connection.
type ExecutionCanceler interface {
	CancelInFlight(ctx context.Context, controlConn Conn) (confirmed bool, err error)
}

// ErrDatabaseSwitchUnverified wraps an error returned after a physical USE statement succeeded
// (or may have taken effect on the server) when the driver could not verify the resulting database.
var ErrDatabaseSwitchUnverified = errors.New("database switch unverified")

// ProtocolDatabaseState reports the active database observed directly from the database
// wire protocol (e.g., MySQL / MariaDB CLIENT_SESSION_TRACK SESSION_TRACK_SCHEMA) without
// issuing any synthetic SQL statements on the user's connection.
type ProtocolDatabaseState struct {
	Database string
	Known    bool
	Trusted  bool
	Seq      uint64
}

// ProtocolDatabaseTracker is an optional interface implemented by drivers (MySQL / MariaDB)
// that track active database changes from protocol OK/EOF session state packets.
type ProtocolDatabaseTracker interface {
	ProtocolDatabaseState() ProtocolDatabaseState
}

// ProtocolTrackingVerifier is an optional interface implemented by drivers (MySQL / MariaDB)
// that can independently verify live protocol tracking variables via a separate bypass control
// connection (e.g. performance_schema.variables_by_thread) without issuing any SQL on the
// user's physical connection (preserving ROW_COUNT(), LAST_INSERT_ID(), and warnings).
type ProtocolTrackingVerifier interface {
	NeedsControlTrackingVerify() bool
	VerifyTrackingViaControl(ctx context.Context, controlConn Conn) (verified bool, err error)
}

// DatabaseSwitcher is implemented by drivers that can switch databases in-place on an existing connection (e.g., MySQL USE).
// Drivers with Capabilities.SwitchDBReconnects == true (e.g., PostgreSQL) do NOT implement this and instead open a new connection.
type DatabaseSwitcher interface {
	SwitchDatabase(ctx context.Context, db string) error
}

// LiveDatabaseInspector is an optional interface implemented by engines whose active database
// can change in-place on an existing physical connection (e.g., MySQL / MariaDB via USE or
// DROP DATABASE of the current DB), allowing Session to query SELECT DATABASE() directly.
type LiveDatabaseInspector interface {
	CurrentDatabaseLive(ctx context.Context) (string, error)
}

// SchemaSwitcher is an optional interface exposed by second-driver (PostgreSQL) verification
// for engines with a Database -> Schema -> Table hierarchy (e.g., SET search_path).
type SchemaSwitcher interface {
	SwitchSchema(ctx context.Context, schema string) error
}

// LiveSchemaInspector is an optional interface implemented by schema-bearing drivers (e.g. PostgreSQL)
// to query the live resolved current_schema() directly on the physical connection after statements
// such as ROLLBACK, ROLLBACK TO SAVEPOINT, COMMIT (ending SET LOCAL), or SET search_path.
type LiveSchemaInspector interface {
	CurrentSchemaLive(ctx context.Context) (string, error)
}

// LiveSearchPathInspector is an optional extension of LiveSchemaInspector (implemented by PostgreSQL)
// that returns BOTH current_schema() and a signature of the full effective search_path
// (current_schemas(false) + current_setting('search_path')) in one round-trip so changes to secondary
// search_path entries also advance contextVersion and invalidate stale high-risk confirmations.
type LiveSearchPathInspector interface {
	CurrentSearchPathLive(ctx context.Context) (currentSchema string, effectivePath string, err error)
}

// RollbackCounter is an optional interface implemented by drivers (such as SQLite via sqlite3_rollback_hook)
// that expose an engine-level monotonic counter of full-transaction rollbacks, allowing session management
// to distinguish implicit transaction-ending rollbacks (e.g. INSERT OR ROLLBACK, ON CONFLICT ROLLBACK)
// from statement-level ABORT errors that leave the transaction open.
type RollbackCounter interface {
	RollbackCount() uint64
}

// MetaInspector is consumed by SchemaService to inspect metadata and compute TableEditability.
type MetaInspector interface {
	ListDatabases(ctx context.Context) ([]dto.DatabaseInfo, error)
	ListSchemas(ctx context.Context, db string) ([]string, error)
	ListTables(ctx context.Context, db, schema string) ([]dto.TableSummary, error)
	GetTableDetail(ctx context.Context, db, schema, table string) (*dto.TableDetail, error)
	GetTableDDL(ctx context.Context, db, schema, table string) (string, error)
	InspectTableEditability(ctx context.Context, db, schema, table string, clientReadOnly bool) (dto.TableEditability, error)
	ListViews(ctx context.Context, db, schema string) ([]dto.ObjectSummary, error)
	FetchCompletionCatalog(ctx context.Context, db, schema string) (*dto.CompletionCatalog, error)
}

// TableCasePolicyInspector is an optional metadata interface implemented by drivers (MySQL / MariaDB)
// whose database and table identifier case sensitivity depends on server configuration
// (@@lower_case_table_names). Implementations MUST honor the caller's ctx directly.
type TableCasePolicyInspector interface {
	TableNamesCaseInsensitive(ctx context.Context) (bool, error)
}

// TableBrowser is consumed by QueryService for live table pagination (separate from Execute-Once SQL snapshots).
type TableBrowser interface {
	BrowseTable(ctx context.Context, req dto.BrowseTableRequest, editability dto.TableEditability) (*dto.BrowseTableResponse, error)
}

// AtomicTableBrowser is an optional interface implemented by drivers (e.g. PostgreSQL) that read table
// structure, editability, physical TableIdentity, and the live page together inside one consistent read
// transaction so writable editability and TableIdentity always refer to the exact same confirmed relation.
type AtomicTableBrowser interface {
	BrowseTableAtomic(ctx context.Context, req dto.BrowseTableRequest, clientReadOnly bool) (*dto.BrowseTableResponse, error)
}

// SequenceInspector is an optional capability interface implemented only by drivers supporting sequences (PG, MariaDB).
type SequenceInspector interface {
	ListSequences(ctx context.Context, db, schema string) ([]dto.ObjectSummary, error)
}

// ViewDependency is one dependency between two views or materialized views in the same schema: Dependent,
// or an object dropped together with it, depends on Referenced or on an object dropped together with it, so
// under RESTRICT Dependent must be dropped first or in the same statement.
type ViewDependency struct {
	Dependent  string
	Referenced string
}

// RelationIdentity is the catalog identity of one relation: its OID and the kind of object it is. Kind is
// empty for relation kinds cleanup never drops (an index, a composite type, a foreign table, ...).
type RelationIdentity struct {
	OID  int64
	Kind dto.ObjectKind
}

// DropEvidence is read in one catalog snapshot before step 0 of a DROP batch. Every step checks its targets
// against Targets before its DROP, and a later step that finds its target already gone can be told apart from
// a target that was missing, renamed or dropped by another session.
type DropEvidence struct {
	// Targets maps every target that exists before step 0 to its identity.
	Targets map[string]RelationIdentity
	// Removes[k] lists the targets of later steps that dropping the targets of step k removes as well:
	// objects depending on them automatically or internally (owned sequences, partitions, ...) and, under
	// CASCADE, also through normal dependencies, directly or via other objects. Targets are matched by OID.
	Removes [][]string
}

// DropEvidenceInspector is an optional interface implemented by drivers whose DROP can remove other
// relations implicitly (PostgreSQL). Cleanup reads the evidence on the operation lease connection before
// dispatching step 0 and checks the original OIDs again when a later step reports its target missing.
type DropEvidenceInspector interface {
	ReadDropEvidence(ctx context.Context, schema string, cascade bool, stepTargets [][]string) (DropEvidence, error)
	// ExistingRelations reports which of oids still exist.
	ExistingRelations(ctx context.Context, oids []int64) (map[int64]bool, error)
}

// RelationGuard is the identity a target of a guarded DROP must still have when its step runs. OID is 0 for a
// target that did not exist when the batch read its drop evidence.
type RelationGuard struct {
	Name string
	Kind dto.ObjectKind
	OID  int64
}

// GuardedDropExecutor is an optional interface implemented by drivers with transactional DDL (PostgreSQL).
// ExecGuardedDrop runs stmt in a transaction of its own: it rejects an empty guards list before opening the
// transaction, reads the schema before taking any lock (stopping if it no longer exists), locks every guarded
// relation and then every candidate so each name stays bound to its relation until the transaction ends, checks
// in one read that each name still is the guarded or candidate relation and that the schema is the one read
// before the locks, sends stmt, and before committing checks that the guarded relations are gone and that the
// schema name still belongs to the schema checked before stmt.
//
// Candidates are selected targets of later steps that stmt is expected to remove along with the guarded ones
// (owned sequences, partitions, dependents under CASCADE). A candidate whose name no longer resolves to it stops
// the step before stmt, because stmt could then remove an object nobody checked. After stmt, a candidate whose
// OID is gone in the same transaction is reported in GuardedDropResult.Cascaded; one still there is left for its
// own step. The result counts only when the error is nil, i.e. the server confirmed COMMIT. Every lock wait in
// the transaction is capped before the first lock is taken (see GuardedDropError.LockTimedOut). A failure is
// reported as *GuardedDropError.
type GuardedDropExecutor interface {
	ExecGuardedDrop(ctx context.Context, schema string, guards, candidates []RelationGuard, stmt BoundStatement) (GuardedDropResult, error)
}

// GuardedDropResult is what a committed guarded DROP proved besides removing its guarded relations.
type GuardedDropResult struct {
	// Cascaded lists the candidates the transaction locked and checked before the DROP and found gone after it.
	Cascaded []RelationGuard
}

// GuardedDropPhase tells how far a failed guarded DROP got.
type GuardedDropPhase int

const (
	// GuardedDropBeforeDrop means BEGIN, the schema read, a lock or the identity check failed, the schema was
	// missing or changed during locking, or the DROP failed before reaching the wire: the DROP was not sent.
	GuardedDropBeforeDrop GuardedDropPhase = iota
	// GuardedDropInDrop means the DROP statement failed after it was sent. COMMIT was not sent, so nothing
	// took effect.
	GuardedDropInDrop
	// GuardedDropAfterDrop means the DROP ran but the check before COMMIT failed or found that it removed
	// something else than the guarded relations. COMMIT was not sent, so nothing took effect.
	GuardedDropAfterDrop
	// GuardedDropInCommit means COMMIT failed; CommitSent tells whether it reached the wire.
	GuardedDropInCommit
)

// GuardedDropError reports a failed guarded DROP. Nothing can have taken effect before the commit phase.
type GuardedDropError struct {
	Phase GuardedDropPhase
	// Err is the error of the failing statement. It is nil when Changed, SchemaChanged or SchemaMissing is set.
	Err error
	// Changed names a guarded target whose name now resolves to Current instead of the guarded relation
	// (before the DROP), or that still exists after the DROP (Current then is the guarded identity). A zero
	// Current before the DROP means the name resolves to nothing.
	Changed string
	Current RelationIdentity
	// Candidate reports that Changed or LockFailed names a candidate, a selected target of a later step the DROP
	// was expected to remove, rather than a target of this step. Only set in GuardedDropBeforeDrop.
	Candidate bool
	// SchemaChanged reports that the schema name no longer belongs to the schema the step checked, keyed by
	// Phase. In GuardedDropBeforeDrop the pg_namespace row read before the first lock differs from the one the
	// identity read returned, so the schema name moved during locking and a lock may have landed on another
	// schema's relation; no DROP was sent. In GuardedDropAfterDrop the row changed across the DROP, so the DROP
	// may have resolved its names in another schema; the step rolled back.
	SchemaChanged bool
	// SchemaMissing reports that the target schema did not exist when the step read it before taking any lock,
	// so no DROP was sent. It is distinct from SchemaChanged so the failure is attributed to a missing schema
	// rather than a lock or relation error. Only set in GuardedDropBeforeDrop.
	SchemaMissing bool
	// LockFailed names the guarded target whose lock could not be taken; Err tells why. LockNeedsPrivilege
	// reports that the target can only be locked with LOCK TABLE, which needs a privilege on it: its
	// definition or a row security policy reaches it again, so it cannot even be parsed.
	LockFailed         string
	LockNeedsPrivilege bool
	// CommitSent reports, in the commit phase, whether COMMIT reached the wire.
	CommitSent bool
	// RolledBack reports, in the commit phase, that the server answered COMMIT by rolling back.
	RolledBack bool
	// RollbackErr is set when ROLLBACK failed while the connection stayed open, so the end of the
	// transaction is not confirmed and nothing else may be sent on this connection.
	RollbackErr error
	// LockTimedOut reports that Err is the server ending a lock wait at the transaction's lock wait cap,
	// LockWaitCap, in any phase: COMMIT too waits for locks when it runs deferred work such as a deferred
	// constraint check, and the server then rejects it. Any other "lock not available" error, a NOWAIT refusal
	// say, leaves it false. LockWaitCap is the cap in force once it was set, whatever the error.
	LockTimedOut bool
	LockWaitCap  time.Duration
}

// LockCappedExecutor is an optional interface implemented by drivers with transactional DDL (PostgreSQL).
// ExecLockCapped runs stmt alone in a transaction of its own, with every lock wait capped the way the guarded
// DROP caps it, and commits it: a failure before COMMIT leaves nothing applied, and only a COMMIT sent without a
// definitive answer leaves the outcome unknown. A failure is reported as *CappedTxError.
type LockCappedExecutor interface {
	ExecLockCapped(ctx context.Context, stmt BoundStatement) error
}

// CappedTxPhase tells how far a failed ExecLockCapped got.
type CappedTxPhase int

const (
	// CappedTxBeforeStmt means BEGIN or the lock wait cap failed, or stmt failed before reaching the wire:
	// stmt was not sent.
	CappedTxBeforeStmt CappedTxPhase = iota
	// CappedTxInStmt means stmt failed after it was sent. COMMIT was not sent, so nothing took effect.
	CappedTxInStmt
	// CappedTxInCommit means COMMIT failed; CommitSent tells whether it reached the wire.
	CappedTxInCommit
)

// CappedTxError reports a failed ExecLockCapped. The fields mean what they mean on GuardedDropError.
type CappedTxError struct {
	Phase        CappedTxPhase
	Err          error
	CommitSent   bool
	RolledBack   bool
	RollbackErr  error
	LockTimedOut bool
	LockWaitCap  time.Duration
}

func (e *CappedTxError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "lock-capped statement failed"
}

func (e *CappedTxError) Unwrap() error { return e.Err }

func (e *GuardedDropError) Error() string {
	switch {
	case e.SchemaMissing:
		return "guarded drop: the target schema did not exist before the DROP"
	case e.SchemaChanged && e.Phase == GuardedDropBeforeDrop:
		return "guarded drop: the schema name moved during locking, before the DROP"
	case e.SchemaChanged:
		return "guarded drop: the schema name was moved to another schema during the DROP"
	case e.Changed != "" && e.Phase == GuardedDropAfterDrop:
		return fmt.Sprintf("guarded drop: %q (relation %d) still exists after the DROP", e.Changed, e.Current.OID)
	case e.Changed != "" && e.Candidate && e.Current.OID == 0:
		return fmt.Sprintf("guarded drop: %q, which the DROP was expected to remove, no longer exists under its name", e.Changed)
	case e.Changed != "" && e.Candidate:
		return fmt.Sprintf("guarded drop: %q, which the DROP was expected to remove, now resolves to relation %d of kind %q", e.Changed, e.Current.OID, e.Current.Kind)
	case e.Changed != "":
		return fmt.Sprintf("guarded drop: %q now resolves to relation %d of kind %q", e.Changed, e.Current.OID, e.Current.Kind)
	case e.Err != nil:
		return e.Err.Error()
	default:
		return "guarded drop failed"
	}
}

func (e *GuardedDropError) Unwrap() error { return e.Err }

// TableRowChecker is an optional interface for the read-only check, after a TRUNCATE whose outcome is unknown, of
// whether a table still has a row the account can see. CheckTableRows works in a read-only transaction of its
// own on the given connection and always ends it. Inside it the name is first bound to one object so nobody can
// drop, rename or replace that object until the transaction ends, then that object is confirmed to be a table,
// and only then is at most one constant row read from it: never a business column, never through a view or any
// other object that took the name. Every statement is bound to ctx, so canceling ctx (a disconnect, say) ends a
// wait at once, a lock wait included.
//
// What the check found is returned with a nil error, including a missing name or a table the account may not
// read. A non-nil error means the check could not be completed; it is a *TableRowCheckError when the end of the
// transaction is not confirmed, after which nothing else may be sent on the connection.
type TableRowChecker interface {
	CheckTableRows(ctx context.Context, db, schema, table string) (TableRowCheck, error)
}

// TableRowFinding is what CheckTableRows found under a name.
type TableRowFinding string

const (
	// TableHasRows: the name is a table, and reading it returned a row.
	TableHasRows TableRowFinding = "has_rows"
	// TableNoRows: the name is a table, and reading it returned no row.
	TableNoRows TableRowFinding = "no_rows"
	// TableMissing: nothing has the name.
	TableMissing TableRowFinding = "missing"
	// TableOtherKind: the name belongs to another kind of object, TableRowCheck.Kind; no row of it was read.
	TableOtherKind TableRowFinding = "other_kind"
	// TableKindUnconfirmed: the catalog does not show the name to the account (MySQL and MariaDB list only what an
	// account may access), so it cannot be confirmed to be a table; nothing under it was read.
	TableKindUnconfirmed TableRowFinding = "kind_unconfirmed"
	// TableNoPrivilege: the account may not check the target, whichever step refused it (resolving the name,
	// reading the catalog or the object); TableRowCheck.Err is the server's error.
	TableNoPrivilege TableRowFinding = "no_privilege"
	// TableSchemaChanged: the schema name was renamed or replaced while the check ran (PostgreSQL). Relation locks
	// do not pin a schema name, so the check cannot tell which object it bound; nothing was read.
	TableSchemaChanged TableRowFinding = "schema_changed"
)

// TableRowCheck is what CheckTableRows found.
type TableRowCheck struct {
	Finding TableRowFinding
	// Kind is the kind of object the name belongs to for TableOtherKind, "" for a kind cleanup does not handle.
	Kind dto.ObjectKind
	// Err is the server's error behind TableNoPrivilege, and behind a TableMissing that a statement reported.
	Err error
}

// TableRowCheckError reports a check that could not be completed and whose transaction could not be ended
// either: RollbackErr failed while the connection stayed open.
type TableRowCheckError struct {
	Err         error
	RollbackErr error
}

func (e *TableRowCheckError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%v; ROLLBACK failed: %v", e.Err, e.RollbackErr)
	}
	return fmt.Sprintf("ROLLBACK failed: %v", e.RollbackErr)
}

func (e *TableRowCheckError) Unwrap() error {
	if e.Err != nil {
		return e.Err
	}
	return e.RollbackErr
}

// CatalogObjectFinding is what CheckCatalogObjects found in the catalog for one target name.
type CatalogObjectFinding string

const (
	// CatalogObjectVisible: an object under the name is currently visible in the catalog (Kind tells its kind,
	// or "" for a kind outside cleanup's supported object kinds).
	CatalogObjectVisible CatalogObjectFinding = "visible"
	// CatalogObjectNotFound: no object under the name is visible in the catalog to the current account.
	CatalogObjectNotFound CatalogObjectFinding = "not_found"
)

// CatalogObjectCheck is the catalog lookup result for one target name.
type CatalogObjectCheck struct {
	Finding CatalogObjectFinding
	Kind    dto.ObjectKind
}

// CatalogObjectBatchResult reports the outcome of CheckCatalogObjects across the requested names in order.
// Checked holds ONLY targets whose catalog lookup completed with an explicit CatalogObjectVisible or
// CatalogObjectNotFound finding before any error. When Err != nil:
//   - Any target present in Checked with an explicit finding is preserved in the service report (including when
//     every lookup completed and only read-only transaction teardown such as ROLLBACK failed with FailedIndex < 0).
//   - FailedIndex >= 0 (and < len(names)) identifies the target index where a per-target driver loop stopped
//     (MySQL / MariaDB / SQLite): names[FailedIndex] is the failing or interrupted target, and
//     names[FailedIndex+1:] were never dispatched.
//   - FailedIndex < 0 indicates a batch-level failure (such as a single-query PG catalog read leaving Checked
//     nil/empty, a pre-loop context / BEGIN error, or a post-lookup ROLLBACK error where Checked holds all items).
type CatalogObjectBatchResult struct {
	Checked     map[string]CatalogObjectCheck
	FailedIndex int
	Err         error
}

// CatalogObjectChecker is an optional interface for the snapshot-pinned read-only check, after a DROP whose
// outcome is unknown, of whether each requested target name is currently visible in the catalog and its kind.
// Every query is bound to ctx, reads only catalog metadata on the given connection, and preserves completed
// lookups if a per-target driver fails mid-batch.
type CatalogObjectChecker interface {
	CheckCatalogObjects(ctx context.Context, db, schema string, names []string) CatalogObjectBatchResult
}

// ViewDependencyInspector is an optional interface implemented by drivers whose views and materialized
// views can depend on each other in either direction (PostgreSQL). Cleanup uses it on the operation lease
// connection to order per-object DROP ... RESTRICT steps before dispatching any of them.
type ViewDependencyInspector interface {
	// ListViewDependencies returns the dependencies among the named views and materialized views of schema
	// that RESTRICT enforces. Edges involving relations outside names are omitted.
	ListViewDependencies(ctx context.Context, schema string, names []string) ([]ViewDependency, error)
}

// WriteTarget identifies the concrete table targeted by a transactional grid write operation.
type WriteTarget struct {
	Database string
	Schema   string
	Table    string
}

// ResolvedTarget captures the resolved physical destination of a grid write plan.
type ResolvedTarget struct {
	Engine   dto.EngineType
	Host     string
	Port     int
	FilePath string
	Database string
	Schema   string
	Table    string
	ReadOnly bool
}

// SourceRef binds an immutable ChangePlan to the exact connection config version,
// session lifecycle epoch, and resolved target captured at Preview time.
type SourceRef struct {
	ConnectionID   string
	ConfigVersion  uint64
	LifecycleEpoch uint64
	Target         ResolvedTarget
}

// CompareStrategy tells internal/changeset how to construct exact equality predicates
// for optimistic concurrency checks without leaking dialect rules into frontend or ChangeService.
type CompareStrategy string

const (
	CompareExact              CompareStrategy = "exact"
	CompareMySQLBinary        CompareStrategy = "mysql_binary"
	CompareMySQLJSON          CompareStrategy = "mysql_json"
	ComparePGJSONText         CompareStrategy = "pg_json_text"
	ComparePGJSONB            CompareStrategy = "pg_jsonb"
	ComparePGCCollation       CompareStrategy = "pg_c_collation"
	ComparePGCCollationBPChar CompareStrategy = "pg_c_collation_bpchar"
	CompareSQLiteBinaryTypeof CompareStrategy = "sqlite_binary_typeof"
	CompareUnsupported        CompareStrategy = "unsupported"
)

// WriteColumn combines UI-facing ColumnDetail with backend-only native metadata needed
// for accurate binding, comparison predicate generation, and schema fingerprinting.
type WriteColumn struct {
	Detail               dto.ColumnDetail
	NativeType           string // PG format_type / MySQL DATA_TYPE / SQLite declared type
	Collation            string
	Deterministic        bool   // PG pg_collation.collisdeterministic (defaults to true)
	SQLiteAffinity       string // integer | text | blob | real | numeric
	GenerationExpression string // MySQL/MariaDB information_schema.COLUMNS.GENERATION_EXPRESSION
	CompareStrategy      CompareStrategy
	KeyComparable        bool // whether this column may participate as a stable key in WHERE
}

// WriteSchema is the authoritative backend table schema snapshot shared identically
// between PreviewGridChanges and ApplyGridChanges (inside the locked transaction).
type WriteSchema struct {
	Dialect         dto.EngineType
	Database        string
	Schema          string
	Table           string
	Identity        *dto.TableIdentity
	StorageEngine   string
	WithoutRowID    bool   // SQLite PRAGMA table_list wr == 1
	Strict          bool   // SQLite PRAGMA table_list strict == 1
	TableDefinition string // Canonical table DDL when catalog column metadata omits expressions (e.g. SQLite sqlite_schema.sql)
	Editability     dto.TableEditability
	Columns         []WriteColumn
}

// SchemaMetadataInspector is an optional capability for drivers that expose engine-level schema OIDs
// alongside schema names (e.g. PostgreSQL pg_namespace.oid) to detect external drop-and-recreate.
type SchemaMetadataInspector interface {
	ListSchemaInfos(ctx context.Context, db string) ([]dto.SchemaInfo, error)
}

// CommitOutcome is the driver-authoritative tri-state result of TableWriteTx.Commit.
type CommitOutcome string

const (
	CommitOutcomeCommitted    CommitOutcome = "committed"
	CommitOutcomeNotCommitted CommitOutcome = "not_committed"
	CommitOutcomeUnknown      CommitOutcome = "unknown"
)

// CommitResult carries the authoritative commit outcome and structured error when non-committed.
type CommitResult struct {
	Outcome CommitOutcome
	Err     *dto.AppError
}

// TableWriteInspector reads the authoritative WriteSchema for PreviewGridChanges.
type TableWriteInspector interface {
	InspectWriteSchema(ctx context.Context, target WriteTarget, clientReadOnly bool) (WriteSchema, error)
}

// TableWriteStarter atomically starts a write transaction, acquires driver-appropriate
// table metadata/write protection, and reads the authoritative WriteSchema inside that transaction.
// On any error, the driver MUST roll back / clean up any internal transaction before returning.
type TableWriteStarter interface {
	TableWriteInspector
	BeginTableWrite(ctx context.Context, target WriteTarget, clientReadOnly bool) (TableWriteTx, error)
}

// TableWriteTx represents a protected transactional grid write session on a dedicated short connection.
type TableWriteTx interface {
	Schema() WriteSchema
	Exec(ctx context.Context, stmt BoundStatement) (ExecFact, error)
	Commit(ctx context.Context) CommitResult
	Rollback(ctx context.Context) error
}

// --- Streaming SQL Export & Import Support Interfaces ---

// InFlightAborter provides a thread-safe wakeup mechanism to interrupt blocking driver I/O
// when bypass ExecutionCanceler fails or times out. Implementations MUST NOT call Conn.Close()
// across goroutines; the task goroutine retains sole ownership of closing the connection.
type InFlightAborter interface {
	AbortInFlight()
}

// ExportColumnSpec describes one table column for same-dialect streaming SQL export.
type ExportColumnSpec struct {
	Name          string
	DatabaseType  string // Dialect column type (e.g. DATE, TIMESTAMP(6) WITH TIME ZONE, CLOB, NCLOB, BLOB, RAW(16), NUMBER(38))
	Kind          dto.ValueKind
	IsGenerated   bool   // VIRTUAL / STORED generated column: MUST be skipped in INSERT
	IdentityKind  string // "" | "always" | "by_default" | "by_default_on_null"
	AutoIncrement bool
}

// ExportSequenceSpec describes a PostgreSQL owned sequence definition and the real
// (last_value, is_called) state observed during export (covering both IDENTITY and SERIAL).
type ExportSequenceSpec struct {
	Schema        string
	Name          string
	OwnedByColumn string
	IsIdentity    bool   // true: created implicitly by GENERATED ... AS IDENTITY; false: ordinary SERIAL needing CREATE SEQUENCE before table
	CreateSQL     string // CREATE SEQUENCE ... definition for ordinary SERIAL/BIGSERIAL
	AlterOwnedSQL string // ALTER SEQUENCE ... OWNED BY "s"."t"."col";
	LastValue     int64  // Real value observed via SELECT last_value, is_called FROM <seq>
	IsCalled      bool
}

// ExportTableSpec carries structured DDL, index, trigger, sequence, FK dependency,
// and exportability metadata for one table so streaming SQL export can faithfully
// round-trip structure and data in 4 deterministic phases.
type ExportTableSpec struct {
	Database             string
	Schema               string
	Table                string
	StorageEngine        string               // InnoDB / MyISAM / heap / SQLite
	IsTransactional      bool                 // Whether table participates in single-connection consistent read snapshot
	PreTableSequences    []ExportSequenceSpec // Ordinary SERIAL/BIGSERIAL sequences created before table DDL
	CreateTableSQL       string               // Table DDL with inline constraints (PK, inline UNIQUE, CHECK, FK)
	PostTableAlterSeqs   []string             // ALTER SEQUENCE ... OWNED BY statements emitted after table DDL
	StandaloneIndexes    []string             // Indexes not already created by CreateTableSQL (excludes PG constraint-backing indexes, MySQL SHOW CREATE TABLE indexes, SQLite autoindexes; retains standalone unique indexes referenced by child FKs)
	PostDataTriggers     []string             // Table trigger DDL emitted after data load
	PostDataTriggerModes []string             // Optional per-trigger SQL_MODE parallel to PostDataTriggers (e.g. MySQL/MariaDB)
	PostDataSequences    []ExportSequenceSpec // Sequences restored via setval after data load
	PostDataAlters       []string             // Optional post-data ALTER statements (e.g. Oracle identity START WITH LIMIT VALUE)
	ForeignKeyParents    []string             // Referenced parent table names in the SAME database/schema (used for topological sort & missing-parent detection)
	ExternalFKParents    []string             // Referenced parent tables in OTHER schemas or OTHER databases (formatted qualified names)
	Columns              []ExportColumnSpec
	SQLiteSeqValue       *int64   // Real sqlite_sequence.seq if present for this SQLite table
	Warnings             []string // Non-blocking inspection warnings surfaced into SnapshotWarnings
	UnsupportedReasons   []string // Non-empty blocks export before creating any temp file
}

// TableExportInspector inspects one table's full exportable structure and dependencies.
type TableExportInspector interface {
	InspectTableForExport(ctx context.Context, db, schema, table string) (*ExportTableSpec, error)
}

// TableExportRowStreamer is an optional interface implemented by drivers (such as SQLite and Oracle)
// whose plain SELECT loses storage-class/temporal/LOB fidelity or needs bounded/wide-table
// projection strategies during streaming SQL export.
type TableExportRowStreamer interface {
	StreamTableForExport(ctx context.Context, db, schema, table string, columns []string) (RowStream, error)
}

// ExportSnapshotStarter is an optional interface implemented by drivers (such as Oracle)
// whose driver-level transaction semantics require opening and holding a dedicated read-only
// snapshot transaction directly on the connection across InspectTableForExport and
// StreamTableForExport without exposing Conn.Exec.
type ExportSnapshotStarter interface {
	BeginExportSnapshot(ctx context.Context) (cleanup func(), err error)
}

// SQLImportExecutor is an optional interface implemented by drivers (such as Oracle)
// that keep Conn.Exec fail-closed for free-form SQL Editor usage while exposing a
// dedicated, writable statement execution path strictly for OperationLease SQL imports.
type SQLImportExecutor interface {
	ExecImportStmt(ctx context.Context, stmt BoundStatement) (ExecFact, error)
	RollbackImportTx(ctx context.Context) error
}

// --- Streaming Structured Data (CSV / JSON) Import Support Interfaces ---

// BulkCopyImporter is an optional fast-path interface implemented by drivers (such as PostgreSQL
// via pgx.CopyFrom) that support protocol-level bulk row streaming inside the connection's active
// transaction.
//
// Cell values in rows may be nil (SQL NULL), string, json.Number, signed/unsigned integers,
// float32/float64, bool, []byte, time.Time, driver.OracleNumberParam, or native driver types
// (such as pgtype.Numeric). Implementations normalize lossless numeric values without float64
// rounding, call ResetWireTracker() immediately before writing to the wire, and preserve
// WriteSent() on any transport or protocol error.
type BulkCopyImporter interface {
	CopyFromRows(ctx context.Context, schema, table string, columns []string, rows [][]any) (int64, error)
}

// OracleDataImportColumn describes one target column for Oracle parameterized data import.
// DataType is optional Oracle native type metadata (e.g. "NUMBER", "DATE", "TIMESTAMP(6)",
// "TIMESTAMP(6) WITH TIME ZONE", "TIMESTAMP(6) WITH LOCAL TIME ZONE", "RAW", "BLOB", "CLOB",
// "NCLOB", "BOOLEAN", "VARCHAR2"); when omitted, plain ":N" binding is used with automatic
// OracleNumberParam -> oraTypes.Number conversion.
type OracleDataImportColumn struct {
	Name     string
	DataType string
}

// OracleDataImportTarget identifies the Oracle table and ordered target columns for safe
// parameterized CSV/JSON data import.
type OracleDataImportTarget struct {
	Database string
	Schema   string
	Table    string
	Columns  []OracleDataImportColumn
}

// OracleDataImportTx represents a locked, parameterized Oracle data import transaction opened via
// OracleDataImporter.BeginDataImport.
//
// Implementations fail closed on read-only connections before touching the wire, acquire
// LOCK TABLE "OWNER"."TABLE" IN ROW SHARE MODE NOWAIT before any DML, execute sequential
// parameterized INSERT INTO "OWNER"."TABLE" (...) VALUES (:1, :2, ...) statements using lossless
// OracleNumberParam / oraTypes.Number encoding, reset the wire tracker before each write/commit,
// and never clear WriteSent() on error.
type OracleDataImportTx interface {
	// InsertRow inserts a single row inside the active Oracle transaction.
	// Oracle statement-level errors do not abort the enclosing transaction, enabling ContinueOnError.
	InsertRow(ctx context.Context, values []any) error
	// InsertRows inserts rows sequentially inside the active Oracle transaction, stopping on the
	// first error and returning (rowsInsertedBeforeError, failedRowIndex, err).
	// When err == nil, failedRowIndex is -1 and inserted == int64(len(rows)).
	InsertRows(ctx context.Context, rows [][]any) (inserted int64, failedIndex int, err error)
	// Commit commits the active Oracle import transaction with strict tri-state outcome reporting.
	Commit(ctx context.Context) CommitResult
	// Rollback rolls back the active Oracle import transaction and releases the physical conn slot.
	Rollback(ctx context.Context) error
}

// OracleDataImporter is an optional interface implemented by the Oracle driver strictly for
// OperationLease streaming CSV/JSON data imports, leaving Conn.Exec fail-closed.
type OracleDataImporter interface {
	BeginDataImport(ctx context.Context, target OracleDataImportTarget, clientReadOnly bool) (OracleDataImportTx, error)
}

// --- Transparent Table Designer Support Interfaces ---

// TableDesignInspector inspects a table's full structural definition, indexes, foreign keys,
// CHECK constraints, triggers, dependent views, and deterministic schema fingerprint for the Table Designer.
type TableDesignInspector interface {
	InspectTableDesign(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error)
}

// OracleDesignerExecutor is an optional interface implemented by the Oracle driver strictly for
// OperationLease Table Designer DDL execution, keeping SQL Editor Conn.Exec 100% fail-closed.
// Implementations MUST enforce !readOnly before touching the wire, reset the wire tracker
// immediately before dispatching DDL, and preserve WriteSent() on any transport or protocol error.
type OracleDesignerExecutor interface {
	ExecOracleDesignerDDL(ctx context.Context, sql string) error
}

// ConnTxState is the driver-observed transaction state on a physical connection.
type ConnTxState string

const (
	ConnTxIdle    ConnTxState = "idle"
	ConnTxInTx    ConnTxState = "in_tx"
	ConnTxFailed  ConnTxState = "failed"
	ConnTxUnknown ConnTxState = "unknown"
)

// TxStateInspector inspects the authoritative live transaction state of a physical connection.
type TxStateInspector interface {
	InspectTxState(ctx context.Context) (ConnTxState, error)
}

// QueryExplainer is an optional interface implemented by engines that support safe, plan-only EXPLAIN
// without executing side effects or mutating database tables (MySQL, MariaDB, PostgreSQL, SQLite).
// Oracle intentionally does NOT implement QueryExplainer because EXPLAIN PLAN may write to PLAN_TABLE.
type QueryExplainer interface {
	ExplainQuery(ctx context.Context, schema string, querySQL string) (*dto.ExplainResult, error)
}

// SearchPathQueryExplainer is an optional extension of QueryExplainer (implemented by PostgreSQL)
// that reproduces an exact ordered schema search_path transaction-locally during plan-only EXPLAIN
// without mutating the pooled Track A connection's session search_path.
type SearchPathQueryExplainer interface {
	ExplainQueryWithSearchPath(ctx context.Context, searchPath []string, querySQL string) (*dto.ExplainResult, error)
}

// ValidateExplainSingleSQL splits rawSQL under dialect and validates that it contains exactly one
// safe read-only query eligible for plan-only EXPLAIN.
func ValidateExplainSingleSQL(rawSQL string, dialect sqlsplit.Dialect) (string, *dto.AppError) {
	stmts := sqlsplit.Split(rawSQL, dialect)
	if len(stmts) == 0 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "SQL 内容不能为空", "")
	}
	if len(stmts) > 1 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "EXPLAIN 每次仅支持分析单条查询语句", "")
	}
	if err := ValidateExplainStatement(stmts[0], dialect); err != nil {
		return "", err
	}
	return stmts[0].Text, nil
}

// ValidateExplainStatement enforces the strict read-only query whitelist for plan-only EXPLAIN,
// rejecting non-SELECT/mutating statements, EXPLAIN/ANALYZE wrappers, and INTO clauses (including
// parenthesized query branches such as "(SELECT * INTO backup FROM users)").
func ValidateExplainStatement(st sqlsplit.Statement, dialect sqlsplit.Dialect) *dto.AppError {
	if st.SplitError != "" {
		return dto.NewAppError(dto.ErrInvalidArgument, st.SplitError, st.Text)
	}
	if st.FirstWord == "EXPLAIN" {
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			"请直接输入要分析的 SELECT 查询语句，无需手动添加 EXPLAIN 前缀",
			st.Text,
		)
	}
	if st.FirstWord == "ANALYZE" {
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			"EXPLAIN 仅支持计划分析，不支持 ANALYZE 语句",
			st.Text,
		)
	}
	label := st.FirstWord
	if label == "" {
		label = string(st.Kind)
	}
	if st.MutatesData || st.Kind != sqlsplit.KindQuery {
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("EXPLAIN 仅支持只读 SELECT/WITH/VALUES 查询语句，已拒绝 %s 语句", label),
			st.Text,
		)
	}
	switch st.FirstWord {
	case "SELECT", "WITH", "VALUES", "TABLE":
	default:
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("EXPLAIN 仅支持 SELECT/WITH/VALUES/TABLE 查询语句，不支持 %s 语句", label),
			st.Text,
		)
	}
	if hasExplainIntoKeyword(st.Text, dialect) {
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			"EXPLAIN 不支持包含 INTO 子句的查询语句",
			st.Text,
		)
	}
	return nil
}

// hasExplainIntoKeyword scans SQL using dialect-aware lexical rules and returns true if an unquoted
// standalone INTO keyword appears at any nesting depth (catching both "SELECT * INTO t FROM ..." and
// parenthesized forms like "(SELECT * INTO t FROM ...)" or MySQL executable comments "/*! INTO ... */"),
// while ignoring string literals, quoted identifiers, non-executable comments, and qualified ".into" fields.
func hasExplainIntoKeyword(s string, dialect sqlsplit.Dialect) bool {
	n := len(s)
	i := 0
	inExecComment := false
	prevDot := false

	for i < n {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' || ch == '\v' {
			i++
			continue
		}
		if inExecComment && ch == '*' && i+1 < n && s[i+1] == '/' {
			inExecComment = false
			i += 2
			continue
		}
		// Single-line comment --
		if ch == '-' && i+1 < n && s[i+1] == '-' && (dialect != sqlsplit.DialectMySQL || i+2 == n || s[i+2] == ' ' || s[i+2] == '\t' || s[i+2] == '\r' || s[i+2] == '\n' || s[i+2] == '\f' || s[i+2] == '\v') {
			i += 2
			for i < n && s[i] != '\n' && !(dialect == sqlsplit.DialectPostgres && s[i] == '\r') {
				i++
			}
			continue
		}
		// MySQL # line comment
		if dialect == sqlsplit.DialectMySQL && ch == '#' {
			i++
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */ (nested in PG; expand MySQL/MariaDB /*! ... */ and /*M! ... */)
		if ch == '/' && i+1 < n && s[i+1] == '*' {
			if !inExecComment && dialect == sqlsplit.DialectMySQL {
				if pLen := explainMySQLExecCommentLen(s, i); pLen > 0 {
					inExecComment = true
					i += pLen
					continue
				}
			}
			cdepth := 1
			i += 2
			for i < n && cdepth > 0 {
				if dialect == sqlsplit.DialectPostgres && s[i] == '/' && i+1 < n && s[i+1] == '*' {
					cdepth++
					i += 2
					continue
				}
				if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					cdepth--
					i += 2
					continue
				}
				i++
			}
			continue
		}
		// PostgreSQL E'...' / e'...' escape string literal
		if dialect == sqlsplit.DialectPostgres && (ch == 'E' || ch == 'e') && i+1 < n && s[i+1] == '\'' {
			i = skipExplainSingleQuote(s, i+1, true)
			prevDot = false
			continue
		}
		// Single-quoted string literal
		if ch == '\'' {
			i = skipExplainSingleQuote(s, i, dialect == sqlsplit.DialectMySQL)
			prevDot = false
			continue
		}
		// Double-quoted identifier / string
		if ch == '"' {
			i++
			for i < n {
				if dialect == sqlsplit.DialectMySQL && s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			prevDot = false
			continue
		}
		// Backtick identifier (MySQL / SQLite)
		if ch == '`' && dialect != sqlsplit.DialectPostgres && dialect != sqlsplit.DialectOracle {
			i++
			for i < n {
				if s[i] == '`' {
					if i+1 < n && s[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			prevDot = false
			continue
		}
		// SQLite [...] identifier
		if ch == '[' && dialect == sqlsplit.DialectSQLite {
			i++
			for i < n && s[i] != ']' {
				i++
			}
			if i < n {
				i++
			}
			prevDot = false
			continue
		}
		// PostgreSQL $tag$...$tag$ dollar-quoted string
		if ch == '$' && dialect == sqlsplit.DialectPostgres {
			if tagEnd := explainPGDollarTagEnd(s, i); tagEnd > i {
				tag := s[i : tagEnd+1]
				if closeIdx := strings.Index(s[tagEnd+1:], tag); closeIdx >= 0 {
					i = tagEnd + 1 + closeIdx + len(tag)
				} else {
					i = n
				}
				prevDot = false
				continue
			}
		}
		if ch == '.' {
			prevDot = true
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsLetter(r) || r == '_' {
			start := i
			i += size
			for i < n {
				nr, nsize := utf8.DecodeRuneInString(s[i:])
				if unicode.IsLetter(nr) || unicode.IsDigit(nr) || nr == '_' || nr == '$' {
					i += nsize
					continue
				}
				break
			}
			word := strings.ToUpper(s[start:i])
			if word == "INTO" && !prevDot {
				return true
			}
			prevDot = false
			continue
		}
		prevDot = false
		i += size
	}
	return false
}

func explainMySQLExecCommentLen(s string, i int) int {
	if i+2 >= len(s) || s[i] != '/' || s[i+1] != '*' {
		return 0
	}
	var j int
	if s[i+2] == '!' {
		j = i + 3
	} else if s[i+2] == 'M' && i+3 < len(s) && s[i+3] == '!' {
		j = i + 4
	} else {
		return 0
	}
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	return j - i
}

func skipExplainSingleQuote(s string, quotePos int, allowBackslash bool) int {
	n := len(s)
	i := quotePos + 1
	for i < n {
		if allowBackslash && s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == '\'' {
			if i+1 < n && s[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return n
}

func explainPGDollarTagEnd(s string, start int) int {
	n := len(s)
	if start >= n || s[start] != '$' {
		return -1
	}
	j := start + 1
	if j < n && s[j] == '$' {
		return j
	}
	if j >= n {
		return -1
	}
	r, size := utf8.DecodeRuneInString(s[j:])
	if !(unicode.IsLetter(r) || r == '_') {
		return -1
	}
	j += size
	for j < n {
		if s[j] == '$' {
			return j
		}
		nr, nsize := utf8.DecodeRuneInString(s[j:])
		if !(unicode.IsLetter(nr) || unicode.IsDigit(nr) || nr == '_') {
			return -1
		}
		j += nsize
	}
	return -1
}

// --- Static Driver Registry ---

type Registry struct {
	mu      sync.RWMutex
	openers map[dto.EngineType]Opener
}

func NewRegistry() *Registry {
	return &Registry{openers: make(map[dto.EngineType]Opener)}
}

func (r *Registry) Register(o Opener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.openers[o.Type()] = o
}

func (r *Registry) Get(engine dto.EngineType) (Opener, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	o, ok := r.openers[engine]
	return o, ok
}

// --- Wire Tracker for Commit/Write Outcome-Unknown Detection ---

// TrackedConn wraps a net.Conn to track whether bytes were written to the socket
// for the current SQL command without yet receiving any response byte from the server.
type TrackedConn struct {
	net.Conn
	bytesWritten atomic.Int64
	bytesRead    atomic.Int64
}

func NewTrackedConn(c net.Conn) *TrackedConn {
	return &TrackedConn{Conn: c}
}

func (t *TrackedConn) Reset() {
	t.bytesWritten.Store(0)
	t.bytesRead.Store(0)
}

func (t *TrackedConn) Write(p []byte) (int, error) {
	n, err := t.Conn.Write(p)
	if n > 0 {
		t.bytesWritten.Add(int64(n))
	}
	return n, err
}

func (t *TrackedConn) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	if n > 0 {
		t.bytesRead.Add(int64(n))
	}
	return n, err
}

// WriteSent returns true if at least one byte was sent on the wire since Reset(),
// regardless of whether partial response bytes or TLS record headers were read afterwards.
func (t *TrackedConn) WriteSent() bool {
	if t == nil {
		return false
	}
	return t.bytesWritten.Load() > 0
}

// WriteSentWithoutResponse returns true if at least one byte was sent on the wire
// since Reset() and zero response bytes were received before the read failed.
func (t *TrackedConn) WriteSentWithoutResponse() bool {
	if t == nil {
		return false
	}
	return t.bytesWritten.Load() > 0 && t.bytesRead.Load() == 0
}
