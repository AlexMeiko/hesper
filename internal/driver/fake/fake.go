package fake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

// FaultBehavior controls deterministic fault injection for pure unit tests in internal/session, internal/changeset & internal/service.
// Never counted as real database acceptance (per Criterion #4).
type FaultBehavior struct {
	QueryDelay                   time.Duration
	ExecDelay                    time.Duration
	OnExecStart                  func(step int, stmt driver.BoundStatement)
	CancelDelay                  time.Duration
	OpenDelay                    time.Duration
	CancelConfirmed              bool
	DropAfterWrite               bool // simulates EOF after wire write with zero server response bytes
	DropAfterPartialResponse     bool // simulates EOF after wire write AND partial response bytes (WriteSent=true, WriteSentWithoutResponse=false)
	DropAtStep                   int  // if > 0, apply DropAfterWrite/DropAfterPartialResponse only on this 1-indexed Exec call
	ReturnReadOnlyErr            bool
	WriteSchema                  *driver.WriteSchema
	MutateSchemaBeforeBeginWrite func() driver.WriteSchema
	BeginWriteErr                error
	ExecAffectedRows             []int64
	ExecErrAtStep                map[int]error
	CommitResultOverride         *driver.CommitResult
	DropOnCommitZeroBytes        bool
	DropOnCommitPartialBytes     bool // simulates COMMIT written + partial response bytes received before EOF
	// DetectedType, if set, overrides ServerFact().DetectedType (e.g. EnginePostgres to run PostgreSQL
	// cleanup plans); ViewDependencies are served by ListViewDependencies (filtered to the requested
	// names) unless ViewDependenciesErr is set.
	DetectedType        dto.EngineType
	ViewDependencies    []driver.ViewDependency
	ViewDependenciesErr error
	// QueryAnswer, if set, answers every Query with the returned rows (or error) instead of the default two
	// rows; every Query is recorded in the opener's QueryLog either way.
	QueryAnswer func(stmt driver.BoundStatement) ([][]dto.CellValue, error)
	// ReadDropEvidence serves DropTargets (targets that exist before step 0) and DropRemoves (dropping the key
	// also removes these names) unless DropEvidenceErr is set; ExistingRelations reports ExistingOIDs unless
	// ExistingRelationsErr is set.
	DropTargets          map[string]driver.RelationIdentity
	DropRemoves          map[string][]string
	DropEvidenceErr      error
	ExistingOIDs         map[int64]bool
	ExistingRelationsErr error
	// ExecGuardedDrop fails the pre-lock schema read with GuardCheckErr when that is set, then reports
	// GuardSchemaMissing (the schema was gone at the pre-lock read, so no DROP is sent), then fails to lock its
	// first target with GuardLockErr when that is set, and otherwise resolves
	// every guarded name through GuardIdentity, or through DropTargets when only that is set (a missing name
	// fails like locking a missing relation); with neither set every guard passes.
	// GuardSchemaMovedBeforeDrop reports, after the locks and identity check but before the DROP, that the
	// schema name moved during locking, so no DROP is sent. After the DROP, GuardSurvivor names a guarded
	// target that is still there and GuardSchemaMoved reports that the schema name moved to another schema.
	// GuardCommitErr fails the COMMIT (GuardCommitSent: it reached the wire), GuardCommitRolledBack makes the
	// server answer COMMIT with ROLLBACK, and GuardRollbackErr is reported as the failed ROLLBACK of every
	// guarded DROP that does not commit.
	//
	// Candidates are resolved the same way after the guards: one whose name resolves to nothing or to another
	// identity stops the step before the DROP. GuardCandidateLockErr fails the lock of the first candidate
	// instead. After the DROP every candidate counts as removed by it, except those GuardCandidateSurvivors names
	// (an owned sequence whose owner changed meanwhile, say).
	//
	// GuardLockTimedOut marks the errors of GuardLockErr, GuardCandidateLockErr, of the statement itself and of
	// GuardCommitErr as the server ending a lock wait at the cap, GuardLockWaitCap (5s when zero), which every
	// failure after the cap was set reports. ExecLockCapped runs its statement through ExecWithContext as well and
	// answers COMMIT with the same commit and rollback faults.
	//
	// CheckTableRows answers each table with TableRowChecks[table], TableHasRows when it has no entry, or fails it
	// with TableRowCheckErrs[table]. OnTableRowCheck runs first with the check's context and may block on it (a
	// lock wait, say); an error it returns fails the check. Every table checked is logged, in order.
	TableRowChecks             map[string]driver.TableRowCheck
	TableRowCheckErrs          map[string]error
	OnTableRowCheck            func(ctx context.Context, table string) error
	CatalogObjects             map[string]driver.CatalogObjectCheck
	CatalogCheckErr            error
	CatalogTeardownErr         error
	CatalogCheckTargetErrs     map[string]error
	OnCatalogCheck             func(ctx context.Context, names []string) error
	OnCatalogCheckTarget       func(ctx context.Context, name string) error
	GuardIdentity              func(name string) (driver.RelationIdentity, bool)
	GuardCheckErr              error
	GuardSchemaMissing         bool
	GuardLockErr               error
	GuardCandidateLockErr      error
	GuardCandidateSurvivors    map[string]bool
	GuardLockTimedOut          bool
	GuardLockWaitCap           time.Duration
	GuardSurvivor              string
	GuardSchemaMovedBeforeDrop bool
	GuardSchemaMoved           bool
	GuardCommitErr             error
	GuardCommitSent            bool
	GuardCommitRolledBack      bool
	GuardRollbackErr           error
	// Streaming SQL transfer (PR #15 / PR #16) inspection & fault hooks:
	ExportSpecs        map[string]*driver.ExportTableSpec
	ExportInspectErr   error
	OnInspectExport    func(ctx context.Context, db, schema, table string) (*driver.ExportTableSpec, error)
	ExportStreamAnswer func(ctx context.Context, db, schema, table string, columns []string) (driver.RowStream, error)
	OnExecImportStmt   func(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error)
	OnRollbackImportTx func(ctx context.Context) error
	TxState            driver.ConnTxState
	TxStateErr         error
	OnInspectTxState   func(ctx context.Context) (driver.ConnTxState, error)
	OnAbortInFlight    func()
	// Streaming CSV/JSON data import (PR #17) BulkCopyImporter & OracleDataImporter hooks:
	OnCopyFromRows           func(ctx context.Context, schema, table string, columns []string, rows [][]any) (int64, error)
	CopyFromErr              error
	CopyFromErrAtBatch       map[int]error // 1-indexed batch number
	CopyFromDropAfterWrite   bool          // simulates transport drop after wire write (WriteSent=true)
	CopyFromDelay            time.Duration
	OnBeginOracleDataImport  func(ctx context.Context, target driver.OracleDataImportTarget, clientReadOnly bool) (driver.OracleDataImportTx, error)
	BeginOracleDataImportErr error
	OracleDataInsertErrAtRow map[int]error // 1-indexed row number across the tx
	OracleDataDropAfterWrite bool
	OracleDataDropAtRow      int // if > 0, drop after wire write on this 1-indexed row
	// Table Designer (PR #18) inspection & Oracle DDL executor hooks:
	DesignSpecs             map[string]*dto.TableDesignSpec
	DesignInspectErr        error
	OnInspectDesign         func(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error)
	OnExecOracleDesignerDDL func(ctx context.Context, sql string) error
	// EXPLAIN Tree Analyzer (PR #19) QueryExplainer mock hooks:
	SupportsExplain              *bool
	CurrentSchema                string
	CurrentSearchPath            string
	ExplainResult                *dto.ExplainResult
	ExplainErr                   error
	OnExplainQuery               func(ctx context.Context, schema, querySQL string) (*dto.ExplainResult, error)
	OnExplainQueryWithSearchPath func(ctx context.Context, searchPath []string, querySQL string) (*dto.ExplainResult, error)
}

// ExplainCall records one QueryExplainer.ExplainQuery or SearchPathQueryExplainer.ExplainQueryWithSearchPath invocation.
type ExplainCall struct {
	Database      string
	Schema        string
	UseSearchPath bool
	SearchPath    []string
	SQL           string
}

// CopyFromCall records one BulkCopyImporter.CopyFromRows invocation.
type CopyFromCall struct {
	Schema  string
	Table   string
	Columns []string
	Rows    [][]any
}

// OracleDataImportCall records one OracleDataImporter.BeginDataImport lifecycle.
type OracleDataImportCall struct {
	Target     driver.OracleDataImportTarget
	Rows       [][]any
	Committed  bool
	RolledBack bool
}

type Opener struct {
	mu                   sync.Mutex
	Behavior             FaultBehavior
	Opened               atomic.Int32
	Closed               atomic.Int32
	AbortCount           atomic.Int32
	ExecLog              []driver.BoundStatement
	QueryLog             []driver.BoundStatement
	GuardLog             []GuardedDropCall
	RowCheckLog          []string
	CatalogCheckLog      [][]string
	CatalogCheckItemLog  []string
	CopyFromLog          []CopyFromCall
	OracleDataImportLog  []*OracleDataImportCall
	OracleDesignerDDLLog []string
	ExplainLog           []ExplainCall
}

// ExplainCalls returns every recorded QueryExplainer.ExplainQuery invocation, in order.
func (o *Opener) ExplainCalls() []ExplainCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]ExplainCall, len(o.ExplainLog))
	for i, c := range o.ExplainLog {
		cp := c
		if c.SearchPath != nil {
			cp.SearchPath = append([]string(nil), c.SearchPath...)
		}
		out[i] = cp
	}
	return out
}

// OracleDesignerDDLCalls returns every recorded ExecOracleDesignerDDL statement, in order.
func (o *Opener) OracleDesignerDDLCalls() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.OracleDesignerDDLLog...)
}

// CopyFromCalls returns every recorded CopyFromRows invocation, in order.
func (o *Opener) CopyFromCalls() []CopyFromCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]CopyFromCall, len(o.CopyFromLog))
	for i, c := range o.CopyFromLog {
		rows := make([][]any, len(c.Rows))
		for j, r := range c.Rows {
			rows[j] = append([]any(nil), r...)
		}
		out[i] = CopyFromCall{
			Schema:  c.Schema,
			Table:   c.Table,
			Columns: append([]string(nil), c.Columns...),
			Rows:    rows,
		}
	}
	return out
}

// OracleDataImportCalls returns snapshots of every recorded OracleDataImporter session, in order.
func (o *Opener) OracleDataImportCalls() []OracleDataImportCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]OracleDataImportCall, len(o.OracleDataImportLog))
	for i, c := range o.OracleDataImportLog {
		rows := make([][]any, len(c.Rows))
		for j, r := range c.Rows {
			rows[j] = append([]any(nil), r...)
		}
		target := c.Target
		target.Columns = append([]driver.OracleDataImportColumn(nil), c.Target.Columns...)
		out[i] = OracleDataImportCall{
			Target:     target,
			Rows:       rows,
			Committed:  c.Committed,
			RolledBack: c.RolledBack,
		}
	}
	return out
}

// CheckedTables returns every table CheckTableRows was called for, in order.
func (o *Opener) CheckedTables() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.RowCheckLog...)
}

// CheckedCatalogTargets returns every name batch CheckCatalogObjects was called with, in order.
func (o *Opener) CheckedCatalogTargets() [][]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([][]string, len(o.CatalogCheckLog))
	for i, batch := range o.CatalogCheckLog {
		out[i] = append([]string(nil), batch...)
	}
	return out
}

// CheckedCatalogItems returns every individual target CheckCatalogObjects dispatched, in order.
func (o *Opener) CheckedCatalogItems() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.CatalogCheckItemLog...)
}

// GuardedDropCall records one ExecGuardedDrop that got past the empty-guards check.
type GuardedDropCall struct {
	Guards     []driver.RelationGuard
	Candidates []driver.RelationGuard
	SQL        string
}

// GuardedDropCalls returns every recorded ExecGuardedDrop call, in order.
func (o *Opener) GuardedDropCalls() []GuardedDropCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]GuardedDropCall, len(o.GuardLog))
	copy(out, o.GuardLog)
	return out
}

func NewOpener(b FaultBehavior) *Opener {
	return &Opener{Behavior: b}
}

func (o *Opener) SetBehavior(b FaultBehavior) {
	o.mu.Lock()
	o.Behavior = b
	o.mu.Unlock()
}

func (o *Opener) ExecutedStatements() []driver.BoundStatement {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]driver.BoundStatement, len(o.ExecLog))
	copy(out, o.ExecLog)
	return out
}

// QueriedStatements returns every statement sent through Query, in order.
func (o *Opener) QueriedStatements() []driver.BoundStatement {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]driver.BoundStatement, len(o.QueryLog))
	copy(out, o.QueryLog)
	return out
}

func (o *Opener) Type() dto.EngineType { return dto.EngineFake }

func (o *Opener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	o.mu.Lock()
	b := o.Behavior
	o.mu.Unlock()
	if b.OpenDelay > 0 {
		select {
		case <-time.After(b.OpenDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	o.Opened.Add(1)
	return &Conn{
		opener:   o,
		behavior: b,
		dbName:   cfg.Database,
		readOnly: cfg.ReadOnly,
		abortCh:  make(chan struct{}),
	}, nil
}

type Conn struct {
	mu            sync.Mutex
	opener        *Opener
	behavior      FaultBehavior
	dbName        string
	readOnly      bool
	closed        bool
	aborted       bool
	writeSent     bool
	partialResp   bool
	cancelCh      chan struct{}
	abortCh       chan struct{}
	QueryCount    atomic.Int32
	ExecCount     atomic.Int32
	CopyFromCount atomic.Int32
	AbortCount    atomic.Int32
}

func (c *Conn) Ping(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("connection closed")
	}
	return nil
}

func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.opener.Closed.Add(1)
	}
	return nil
}

func (c *Conn) ServerFact(_ context.Context) (driver.ServerFact, error) {
	c.mu.Lock()
	detected := c.behavior.DetectedType
	curSchema := c.behavior.CurrentSchema
	curSearchPath := c.behavior.CurrentSearchPath
	c.mu.Unlock()
	if detected == "" {
		detected = dto.EngineFake
	}
	return driver.ServerFact{
		DetectedType:      detected,
		ServerVersion:     "fake-1.0.0",
		CurrentDB:         c.dbName,
		CurrentSchema:     curSchema,
		CurrentSearchPath: curSearchPath,
		ServerConnID:      "fake-1",
	}, nil
}

func (c *Conn) Dialect() dto.EngineType { return dto.EngineFake }

func (c *Conn) Capabilities(_ string) dto.Capabilities {
	c.mu.Lock()
	supportsExplainOverride := c.behavior.SupportsExplain
	detected := c.behavior.DetectedType
	c.mu.Unlock()
	supportsExplain := detected != dto.EngineOracle
	if supportsExplainOverride != nil {
		supportsExplain = *supportsExplainOverride
	}
	return dto.Capabilities{
		FixedDatabase:           false,
		ViewsDefinitionOnly:     false,
		RestrictedReadOnlyQuery: false,
		HasDatabases:            true,
		HasSchemas:              detected == dto.EnginePostgres || detected == dto.EngineOracle,
		SupportsCancel:          true,
		SupportsViews:           true,
		SupportsExplain:         supportsExplain,
	}
}

func (c *Conn) ResetWireTracker() {
	c.mu.Lock()
	c.writeSent = false
	c.partialResp = false
	c.mu.Unlock()
}

func (c *Conn) WriteSent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeSent
}

func (c *Conn) WriteSentWithoutResponse() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeSent && !c.partialResp
}

func (c *Conn) ClassifyError(err error, _ bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var ae *dto.AppError
	if errors.As(err, &ae) {
		return ae
	}
	msg := err.Error()
	if msg == "unexpected EOF" || msg == "EOF" || msg == "connection closed" || strings.Contains(msg, "i/o timeout") {
		return dto.NewAppError(dto.ErrSessionLost, "fake session lost", msg)
	}
	return dto.NewAppError(dto.ErrInternal, msg, msg)
}

func (c *Conn) Query(_ context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	c.QueryCount.Add(1)
	c.opener.mu.Lock()
	c.opener.QueryLog = append(c.opener.QueryLog, stmt)
	c.opener.mu.Unlock()
	c.mu.Lock()
	ch := make(chan struct{})
	c.cancelCh = ch
	abortCh := c.abortCh
	delay := c.behavior.QueryDelay
	answer := c.behavior.QueryAnswer
	c.mu.Unlock()
	if answer != nil {
		rows, err := answer(stmt)
		if err != nil {
			return nil, err
		}
		cols := []dto.ColumnMeta{{Name: "val", DatabaseType: "VARCHAR", Kind: dto.KindString}}
		return &fakeStream{cols: cols, rows: rows}, nil
	}

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ch:
			return nil, dto.NewAppError(dto.ErrStatementCanceled, "fake query canceled", "")
		case <-abortCh:
			return nil, errors.New("read tcp: i/o timeout")
		}
	}
	cols := []dto.ColumnMeta{{Name: "val", DatabaseType: "VARCHAR", Kind: dto.KindString}}
	rows := [][]dto.CellValue{
		{{Kind: dto.KindString, Text: stmt.SQL}},
		{{Kind: dto.KindString, Text: "row-2"}},
	}
	return &fakeStream{cols: cols, rows: rows}, nil
}

func (c *Conn) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	return c.execInternal(ctx, false, stmt)
}

func (c *Conn) execInternal(ctx context.Context, honorCtx bool, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if honorCtx && ctx != nil {
		if err := ctx.Err(); err != nil {
			return driver.ExecFact{}, err
		}
	}
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()

	stepNum := int(c.ExecCount.Add(1))
	c.opener.mu.Lock()
	c.opener.ExecLog = append(c.opener.ExecLog, stmt)
	c.opener.mu.Unlock()

	if b.ExecDelay > 0 || b.OnExecStart != nil {
		c.mu.Lock()
		ch := make(chan struct{})
		c.cancelCh = ch
		abortCh := c.abortCh
		c.writeSent = true
		c.partialResp = false
		c.mu.Unlock()
		if b.OnExecStart != nil {
			b.OnExecStart(stepNum, stmt)
		}
		if b.ExecDelay > 0 {
			var ctxDone <-chan struct{}
			if honorCtx && ctx != nil {
				ctxDone = ctx.Done()
			}
			select {
			case <-time.After(b.ExecDelay):
			case <-ch:
				return driver.ExecFact{}, dto.NewAppError(dto.ErrStatementCanceled, "fake exec canceled", "")
			case <-abortCh:
				return driver.ExecFact{}, errors.New("read tcp: i/o timeout")
			case <-ctxDone:
				return driver.ExecFact{}, ctx.Err()
			}
		} else if honorCtx && ctx != nil {
			if err := ctx.Err(); err != nil {
				return driver.ExecFact{}, err
			}
		}
	}

	return c.applyExecFaultLockedStep(stepNum, b)
}

func (c *Conn) applyExecFaultLockedStep(stepNum int, b FaultBehavior) (driver.ExecFact, error) {
	if b.ReturnReadOnlyErr {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrReadOnlyDenied, "fake read-only denied", "")
	}
	if b.ExecErrAtStep != nil {
		if stepErr, ok := b.ExecErrAtStep[stepNum]; ok && stepErr != nil {
			c.mu.Lock()
			c.writeSent = true
			c.partialResp = true
			c.mu.Unlock()
			return driver.ExecFact{}, stepErr
		}
	}
	shouldDrop := b.DropAtStep == 0 || b.DropAtStep == stepNum
	if shouldDrop && b.DropAfterPartialResponse {
		c.mu.Lock()
		c.writeSent = true
		c.partialResp = true
		c.closed = true
		c.mu.Unlock()
		return driver.ExecFact{}, errors.New("unexpected EOF")
	}
	if shouldDrop && b.DropAfterWrite {
		c.mu.Lock()
		c.writeSent = true
		c.partialResp = false
		c.closed = true
		c.mu.Unlock()
		return driver.ExecFact{}, errors.New("unexpected EOF")
	}
	return driver.ExecFact{AffectedRows: 1}, nil
}

func (c *Conn) ExecWithContext(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	return c.execInternal(ctx, true, stmt)
}

func (c *Conn) CancelInFlight(_ context.Context, _ driver.Conn) (bool, error) {
	c.mu.Lock()
	delay := c.behavior.CancelDelay
	confirmed := c.behavior.CancelConfirmed
	ch := c.cancelCh
	c.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	if !confirmed {
		return false, fmt.Errorf("cancel confirmation timed out")
	}
	return true, nil
}

// AbortInFlight implements driver.InFlightAborter for deterministic timeout/forced-abort unit tests.
// Never closes the connection across goroutines; wakes blocked Exec/Query with an i/o timeout while
// preserving WriteSent() == true.
func (c *Conn) AbortInFlight() {
	c.AbortCount.Add(1)
	c.opener.AbortCount.Add(1)
	c.mu.Lock()
	ch := c.abortCh
	already := c.aborted
	c.aborted = true
	c.mu.Unlock()
	if ch != nil && !already {
		close(ch)
	}
	c.opener.mu.Lock()
	cb := c.opener.Behavior.OnAbortInFlight
	c.opener.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// InspectTxState implements driver.TxStateInspector.
func (c *Conn) InspectTxState(ctx context.Context) (driver.ConnTxState, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return driver.ConnTxUnknown, dto.NewAppError(dto.ErrSessionLost, "fake connection closed", "")
	}
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if b.OnInspectTxState != nil {
		return b.OnInspectTxState(ctx)
	}
	if b.TxStateErr != nil {
		return driver.ConnTxUnknown, b.TxStateErr
	}
	if b.TxState != "" {
		return b.TxState, nil
	}
	return driver.ConnTxIdle, nil
}

// InspectTableForExport implements driver.TableExportInspector.
func (c *Conn) InspectTableForExport(ctx context.Context, db, schema, table string) (*driver.ExportTableSpec, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if b.OnInspectExport != nil {
		return b.OnInspectExport(ctx, db, schema, table)
	}
	if b.ExportInspectErr != nil {
		return nil, b.ExportInspectErr
	}
	if b.ExportSpecs != nil {
		keys := []string{table}
		if schema != "" {
			keys = append([]string{schema + "." + table}, keys...)
		}
		if db != "" {
			keys = append([]string{db + "." + table}, keys...)
		}
		for _, k := range keys {
			if spec, ok := b.ExportSpecs[k]; ok && spec != nil {
				cp := *spec
				return &cp, nil
			}
		}
		return nil, dto.NewAppError(dto.ErrNotFound, "fake table not found", table)
	}
	return &driver.ExportTableSpec{
		Database:        db,
		Schema:          schema,
		Table:           table,
		StorageEngine:   "InnoDB",
		IsTransactional: true,
		CreateTableSQL:  fmt.Sprintf("CREATE TABLE %s (id BIGINT PRIMARY KEY, name VARCHAR(64));", table),
		Columns: []driver.ExportColumnSpec{
			{Name: "id", Kind: dto.KindBigInt, AutoIncrement: true},
			{Name: "name", Kind: dto.KindString},
		},
	}, nil
}

// StreamTableForExport implements driver.TableExportRowStreamer.
func (c *Conn) StreamTableForExport(ctx context.Context, db, schema, table string, columns []string) (driver.RowStream, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if b.ExportStreamAnswer != nil {
		return b.ExportStreamAnswer(ctx, db, schema, table, columns)
	}
	stmt := driver.BoundStatement{
		SQL: fmt.Sprintf("SELECT %s FROM %s", strings.Join(columns, ", "), table),
	}
	if b.QueryAnswer != nil {
		return c.Query(ctx, stmt)
	}
	c.QueryCount.Add(1)
	c.opener.mu.Lock()
	c.opener.QueryLog = append(c.opener.QueryLog, stmt)
	c.opener.mu.Unlock()
	c.mu.Lock()
	ch := make(chan struct{})
	c.cancelCh = ch
	abortCh := c.abortCh
	delay := c.behavior.QueryDelay
	c.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ch:
			return nil, dto.NewAppError(dto.ErrStatementCanceled, "fake query canceled", "")
		case <-abortCh:
			return nil, errors.New("read tcp: i/o timeout")
		}
	}
	cols := make([]dto.ColumnMeta, len(columns))
	row := make([]dto.CellValue, len(columns))
	for i, name := range columns {
		cols[i] = dto.ColumnMeta{Name: name, DatabaseType: "VARCHAR", Kind: dto.KindString}
		row[i] = dto.CellValue{Kind: dto.KindString, Text: fmt.Sprintf("%s-1", name)}
	}
	return &fakeStream{cols: cols, rows: [][]dto.CellValue{row}}, nil
}

// ExecImportStmt implements driver.SQLImportExecutor for Oracle import unit tests.
func (c *Conn) ExecImportStmt(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if b.OnExecImportStmt != nil {
		return b.OnExecImportStmt(ctx, stmt)
	}
	return c.Exec(ctx, stmt)
}

// RollbackImportTx implements driver.SQLImportExecutor for Oracle import unit tests.
func (c *Conn) RollbackImportTx(ctx context.Context) error {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if b.OnRollbackImportTx != nil {
		return b.OnRollbackImportTx(ctx)
	}
	_, err := c.Exec(ctx, driver.BoundStatement{SQL: "ROLLBACK"})
	return err
}

var (
	_ driver.TableDesignInspector   = (*Conn)(nil)
	_ driver.OracleDesignerExecutor = (*Conn)(nil)
)

// InspectTableDesign implements driver.TableDesignInspector for Table Designer unit & fault-injection tests.
func (c *Conn) InspectTableDesign(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if b.OnInspectDesign != nil {
		return b.OnInspectDesign(ctx, db, schema, table)
	}
	if b.DesignInspectErr != nil {
		return nil, b.DesignInspectErr
	}
	if b.DesignSpecs != nil {
		keys := []string{table}
		if schema != "" {
			keys = append([]string{schema + "." + table}, keys...)
		}
		if db != "" {
			keys = append([]string{db + "." + table}, keys...)
		}
		for _, k := range keys {
			if spec, ok := b.DesignSpecs[k]; ok && spec != nil {
				cp := cloneFakeTableDesignSpec(spec)
				if c.readOnly {
					cp.ReadOnly = true
				}
				return cp, nil
			}
		}
		return nil, dto.NewAppError(dto.ErrNotFound, "fake table not found", table)
	}
	dialect := b.DetectedType
	if dialect == "" {
		dialect = dto.EngineFake
	}
	return &dto.TableDesignSpec{
		Database:       db,
		Schema:         schema,
		Table:          table,
		Dialect:        dialect,
		Engine:         "InnoDB",
		CreateTableSQL: fmt.Sprintf("CREATE TABLE %s (id BIGINT PRIMARY KEY, name VARCHAR(64));", table),
		Fingerprint:    fmt.Sprintf("fake-fp:%s:%s:%s", db, schema, table),
		ReadOnly:       c.readOnly,
		Columns: []dto.DesignerColumn{
			{
				OriginalName:      "id",
				Name:              "id",
				DataType:          "bigint",
				Nullable:          false,
				PrimaryKey:        true,
				PrimaryKeyOrdinal: 1,
				AutoIncrement:     true,
			},
			{
				OriginalName: "name",
				Name:         "name",
				DataType:     "varchar(64)",
				Nullable:     true,
			},
		},
		Indexes:     []dto.DesignerIndex{},
		ForeignKeys: []dto.DesignerForeignKey{},
		Checks:      []dto.DesignerCheck{},
	}, nil
}

func cloneFakeTableDesignSpec(in *dto.TableDesignSpec) *dto.TableDesignSpec {
	cp := *in
	if in.TableIdentity != nil {
		id := *in.TableIdentity
		cp.TableIdentity = &id
	}
	if in.Columns != nil {
		cp.Columns = make([]dto.DesignerColumn, len(in.Columns))
		for i, col := range in.Columns {
			if col.DefaultExpr != nil {
				v := *col.DefaultExpr
				col.DefaultExpr = &v
			}
			cp.Columns[i] = col
		}
	}
	if in.Indexes != nil {
		cp.Indexes = make([]dto.DesignerIndex, len(in.Indexes))
		for i, idx := range in.Indexes {
			idx.Columns = append([]string(nil), idx.Columns...)
			if idx.PrefixLengths != nil {
				idx.PrefixLengths = append([]int(nil), idx.PrefixLengths...)
			}
			cp.Indexes[i] = idx
		}
	}
	if in.ForeignKeys != nil {
		cp.ForeignKeys = make([]dto.DesignerForeignKey, len(in.ForeignKeys))
		for i, fk := range in.ForeignKeys {
			fk.Columns = append([]string(nil), fk.Columns...)
			fk.RefColumns = append([]string(nil), fk.RefColumns...)
			if fk.OnDeleteColumns != nil {
				fk.OnDeleteColumns = append([]string(nil), fk.OnDeleteColumns...)
			}
			cp.ForeignKeys[i] = fk
		}
	}
	if in.Checks != nil {
		cp.Checks = append([]dto.DesignerCheck(nil), in.Checks...)
	}
	if in.Triggers != nil {
		cp.Triggers = append([]dto.DesignerTrigger(nil), in.Triggers...)
	}
	if in.DependentViews != nil {
		cp.DependentViews = make([]dto.DesignerDependentView, len(in.DependentViews))
		for i, dv := range in.DependentViews {
			dv.InsteadOfTriggers = append([]dto.DesignerTrigger(nil), dv.InsteadOfTriggers...)
			cp.DependentViews[i] = dv
		}
	}
	if in.UnsupportedReasons != nil {
		cp.UnsupportedReasons = append([]string(nil), in.UnsupportedReasons...)
	}
	return &cp
}

// ExecOracleDesignerDDL implements driver.OracleDesignerExecutor for Table Designer unit & fault-injection tests.
func (c *Conn) ExecOracleDesignerDDL(ctx context.Context, sqlText string) error {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()
	if c.readOnly || b.ReturnReadOnlyErr {
		c.ResetWireTracker()
		return dto.NewAppError(dto.ErrReadOnlyDenied, "fake oracle read-only denied", "read_only_connection")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			c.ResetWireTracker()
			return err
		}
	}
	c.opener.mu.Lock()
	c.opener.OracleDesignerDDLLog = append(c.opener.OracleDesignerDDLLog, sqlText)
	c.opener.mu.Unlock()
	if b.OnExecOracleDesignerDDL != nil {
		c.ResetWireTracker()
		return b.OnExecOracleDesignerDDL(ctx, sqlText)
	}
	c.ResetWireTracker()
	_, err := c.ExecWithContext(ctx, driver.BoundStatement{SQL: sqlText})
	return err
}

// CopyFromRows implements driver.BulkCopyImporter for unit & fault-injection tests.
func (c *Conn) CopyFromRows(ctx context.Context, schema, table string, columns []string, rows [][]any) (int64, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()

	if c.readOnly || b.ReturnReadOnlyErr {
		c.ResetWireTracker()
		return 0, dto.NewAppError(dto.ErrReadOnlyDenied, "fake read-only denied", "read_only_connection")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			c.ResetWireTracker()
			return 0, dto.NewAppError(dto.ErrStatementCanceled, "fake copy canceled before send", "").WithCause(err)
		}
	}
	if len(rows) == 0 {
		return 0, nil
	}

	copiedRows := make([][]any, len(rows))
	for i, r := range rows {
		copiedRows[i] = append([]any(nil), r...)
	}
	c.opener.mu.Lock()
	c.opener.CopyFromLog = append(c.opener.CopyFromLog, CopyFromCall{
		Schema:  schema,
		Table:   table,
		Columns: append([]string(nil), columns...),
		Rows:    copiedRows,
	})
	c.opener.mu.Unlock()

	batchNum := int(c.CopyFromCount.Add(1))
	c.ResetWireTracker()

	if b.OnCopyFromRows != nil {
		return b.OnCopyFromRows(ctx, schema, table, columns, rows)
	}

	c.mu.Lock()
	ch := make(chan struct{})
	c.cancelCh = ch
	abortCh := c.abortCh
	c.writeSent = true
	c.partialResp = false
	c.mu.Unlock()

	if b.CopyFromDelay > 0 {
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		select {
		case <-time.After(b.CopyFromDelay):
		case <-ch:
			return 0, dto.NewAppError(dto.ErrStatementCanceled, "fake copy canceled", "")
		case <-abortCh:
			return 0, errors.New("read tcp: i/o timeout")
		case <-ctxDone:
			return 0, dto.NewAppError(dto.ErrStatementCanceled, "fake copy canceled", "").WithCause(ctx.Err())
		}
	}

	if b.CopyFromDropAfterWrite {
		return 0, errors.New("unexpected EOF")
	}
	if b.CopyFromErrAtBatch != nil {
		if err, ok := b.CopyFromErrAtBatch[batchNum]; ok && err != nil {
			return 0, err
		}
	}
	if b.CopyFromErr != nil {
		return 0, b.CopyFromErr
	}
	return int64(len(rows)), nil
}

// BeginDataImport implements driver.OracleDataImporter for unit & fault-injection tests.
func (c *Conn) BeginDataImport(
	ctx context.Context,
	target driver.OracleDataImportTarget,
	clientReadOnly bool,
) (driver.OracleDataImportTx, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()

	if clientReadOnly || c.readOnly || b.ReturnReadOnlyErr {
		c.ResetWireTracker()
		return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "fake oracle read-only denied", "read_only_connection")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			c.ResetWireTracker()
			return nil, dto.NewAppError(dto.ErrStatementCanceled, "fake oracle data import canceled before send", "").WithCause(err)
		}
	}
	if b.OnBeginOracleDataImport != nil {
		return b.OnBeginOracleDataImport(ctx, target, clientReadOnly)
	}
	if b.BeginOracleDataImportErr != nil {
		return nil, b.BeginOracleDataImportErr
	}

	targetCopy := target
	targetCopy.Columns = append([]driver.OracleDataImportColumn(nil), target.Columns...)
	call := &OracleDataImportCall{Target: targetCopy}
	c.opener.mu.Lock()
	c.opener.OracleDataImportLog = append(c.opener.OracleDataImportLog, call)
	c.opener.mu.Unlock()

	return &fakeOracleDataImportTx{
		conn:     c,
		behavior: b,
		call:     call,
	}, nil
}

type fakeOracleDataImportTx struct {
	conn     *Conn
	behavior FaultBehavior
	call     *OracleDataImportCall
	rowNum   int
	done     bool
}

func (t *fakeOracleDataImportTx) InsertRow(ctx context.Context, values []any) error {
	if t.done {
		return dto.NewAppError(dto.ErrTxAborted, "fake oracle import tx closed", "")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			t.conn.ResetWireTracker()
			return dto.NewAppError(dto.ErrStatementCanceled, "fake oracle insert canceled before send", "").WithCause(err)
		}
	}
	t.rowNum++
	t.conn.mu.Lock()
	t.conn.writeSent = true
	t.conn.partialResp = false
	t.conn.mu.Unlock()

	if t.behavior.OracleDataDropAfterWrite && (t.behavior.OracleDataDropAtRow == 0 || t.behavior.OracleDataDropAtRow == t.rowNum) {
		return errors.New("unexpected EOF")
	}
	if t.behavior.OracleDataInsertErrAtRow != nil {
		if err, ok := t.behavior.OracleDataInsertErrAtRow[t.rowNum]; ok && err != nil {
			return err
		}
	}
	t.conn.opener.mu.Lock()
	t.call.Rows = append(t.call.Rows, append([]any(nil), values...))
	t.conn.opener.mu.Unlock()
	return nil
}

func (t *fakeOracleDataImportTx) InsertRows(ctx context.Context, rows [][]any) (int64, int, error) {
	for i, row := range rows {
		if err := t.InsertRow(ctx, row); err != nil {
			return int64(i), i, err
		}
	}
	return int64(len(rows)), -1, nil
}

func (t *fakeOracleDataImportTx) Rollback(_ context.Context) error {
	if t.done {
		return nil
	}
	t.done = true
	t.conn.opener.mu.Lock()
	t.call.RolledBack = true
	t.conn.opener.mu.Unlock()
	return nil
}

func (t *fakeOracleDataImportTx) Commit(ctx context.Context) driver.CommitResult {
	if t.done {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrTxAborted, "事务已结束", ""),
		}
	}
	t.done = true
	if t.behavior.CommitResultOverride != nil {
		if t.behavior.CommitResultOverride.Outcome == driver.CommitOutcomeCommitted {
			t.conn.opener.mu.Lock()
			t.call.Committed = true
			t.conn.opener.mu.Unlock()
		}
		return *t.behavior.CommitResultOverride
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return driver.CommitResult{
				Outcome: driver.CommitOutcomeNotCommitted,
				Err:     dto.NewAppError(dto.ErrStatementCanceled, "提交操作在发送前已取消", err.Error()),
			}
		}
	}
	t.conn.mu.Lock()
	t.conn.writeSent = true
	t.conn.partialResp = t.behavior.DropOnCommitPartialBytes
	t.conn.mu.Unlock()
	if t.behavior.DropOnCommitZeroBytes || t.behavior.DropOnCommitPartialBytes {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeUnknown,
			Err: &dto.AppError{
				Code:      dto.ErrCommitOutcomeUnknown,
				Message:   "提交请求已发出但未收到完整确认，请先核对目标表数据状态，切勿盲目重试",
				RetrySafe: false,
				Session:   dto.SessionCommitUnknown,
			},
		}
	}
	t.conn.opener.mu.Lock()
	t.call.Committed = true
	t.conn.opener.mu.Unlock()
	return driver.CommitResult{Outcome: driver.CommitOutcomeCommitted}
}

var (
	_ driver.TableExportInspector   = (*Conn)(nil)
	_ driver.TableExportRowStreamer = (*Conn)(nil)
	_ driver.SQLImportExecutor      = (*Conn)(nil)
	_ driver.BulkCopyImporter       = (*Conn)(nil)
	_ driver.OracleDataImporter     = (*Conn)(nil)
	_ driver.TxStateInspector       = (*Conn)(nil)
	_ driver.InFlightAborter        = (*Conn)(nil)
)

func (c *Conn) SwitchDatabase(_ context.Context, db string) error {
	c.mu.Lock()
	c.dbName = db
	c.mu.Unlock()
	return nil
}

// ReadDropEvidence implements optional driver.DropEvidenceInspector from FaultBehavior.DropTargets / DropRemoves.
func (c *Conn) ReadDropEvidence(ctx context.Context, _ string, _ bool, stepTargets [][]string) (driver.DropEvidence, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return driver.DropEvidence{}, err
		}
	}
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	if b.DropEvidenceErr != nil {
		return driver.DropEvidence{}, b.DropEvidenceErr
	}
	evidence := driver.DropEvidence{Targets: map[string]driver.RelationIdentity{}, Removes: make([][]string, len(stepTargets))}
	stepOf := make(map[string]int)
	for k, targets := range stepTargets {
		for _, name := range targets {
			if identity, ok := b.DropTargets[name]; ok {
				evidence.Targets[name] = identity
			}
			if _, seen := stepOf[name]; !seen {
				stepOf[name] = k
			}
		}
	}
	for k, targets := range stepTargets {
		for _, name := range targets {
			for _, removed := range b.DropRemoves[name] {
				if later, ok := stepOf[removed]; ok && later > k {
					evidence.Removes[k] = append(evidence.Removes[k], removed)
				}
			}
		}
	}
	return evidence, nil
}

// ExistingRelations implements optional driver.DropEvidenceInspector from FaultBehavior.ExistingOIDs.
func (c *Conn) ExistingRelations(_ context.Context, oids []int64) (map[int64]bool, error) {
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	if b.ExistingRelationsErr != nil {
		return nil, b.ExistingRelationsErr
	}
	out := make(map[int64]bool, len(oids))
	for _, oid := range oids {
		if b.ExistingOIDs[oid] {
			out[oid] = true
		}
	}
	return out, nil
}

// ExecGuardedDrop implements optional driver.GuardedDropExecutor. Like the PostgreSQL driver it rejects an empty
// guards list first, before anything is counted or logged. The guards and then the candidates are checked as
// described on FaultBehavior.GuardIdentity; the DROP itself goes through ExecWithContext, so ExecErrAtStep and
// the drop faults apply to it and only the DROP shows up in the exec log. After the DROP every candidate counts as
// removed unless GuardCandidateSurvivors names it, and the removed ones are returned once COMMIT succeeds.
func (c *Conn) ExecGuardedDrop(
	ctx context.Context,
	_ string,
	guards, candidates []driver.RelationGuard,
	stmt driver.BoundStatement,
) (driver.GuardedDropResult, error) {
	none := driver.GuardedDropResult{}
	if len(guards) == 0 {
		return none, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Err: errors.New("guarded drop: no targets to guard")}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return none, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Err: err}
		}
	}
	c.opener.mu.Lock()
	c.opener.GuardLog = append(c.opener.GuardLog, GuardedDropCall{
		Guards:     append([]driver.RelationGuard(nil), guards...),
		Candidates: append([]driver.RelationGuard(nil), candidates...),
		SQL:        stmt.SQL,
	})
	c.opener.mu.Unlock()
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	if b.GuardCheckErr != nil {
		return none, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Err: b.GuardCheckErr, RollbackErr: b.GuardRollbackErr}
	}
	if b.GuardSchemaMissing {
		return none, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, SchemaMissing: true, RollbackErr: b.GuardRollbackErr}
	}
	if b.GuardLockErr != nil {
		return none, &driver.GuardedDropError{
			Phase: driver.GuardedDropBeforeDrop, Err: b.GuardLockErr, LockFailed: guards[0].Name, RollbackErr: b.GuardRollbackErr,
			LockTimedOut: b.GuardLockTimedOut, LockWaitCap: b.lockWaitCap(),
		}
	}
	if b.GuardCandidateLockErr != nil && len(candidates) > 0 {
		var appErr *dto.AppError
		var sqlStateErr interface{ SQLState() string }
		isMissing := (errors.As(b.GuardCandidateLockErr, &appErr) && appErr.SQLState == "42P01") ||
			(errors.As(b.GuardCandidateLockErr, &sqlStateErr) && sqlStateErr.SQLState() == "42P01")
		if isMissing {
			// Mirror PostgreSQL: locking a missing candidate (42P01) reports an identity change with Err cleared.
			return none, &driver.GuardedDropError{
				Phase: driver.GuardedDropBeforeDrop, Changed: candidates[0].Name, Candidate: true, RollbackErr: b.GuardRollbackErr,
			}
		}
		return none, &driver.GuardedDropError{
			Phase: driver.GuardedDropBeforeDrop, Err: b.GuardCandidateLockErr, LockFailed: candidates[0].Name, Candidate: true, RollbackErr: b.GuardRollbackErr,
			LockTimedOut: b.GuardLockTimedOut, LockWaitCap: b.lockWaitCap(),
		}
	}
	if b.GuardIdentity != nil || b.DropTargets != nil {
		resolve := func(name string) (driver.RelationIdentity, bool) {
			if b.GuardIdentity != nil {
				return b.GuardIdentity(name)
			}
			current, ok := b.DropTargets[name]
			return current, ok
		}
		for _, g := range guards {
			current, ok := resolve(g.Name)
			switch {
			case !ok:
				return none, &driver.GuardedDropError{
					Phase:       driver.GuardedDropBeforeDrop,
					Err:         &dto.AppError{Code: dto.ErrInternal, Message: fmt.Sprintf(`relation "%s" does not exist`, g.Name), SQLState: "42P01"},
					LockFailed:  g.Name,
					RollbackErr: b.GuardRollbackErr,
				}
			case current.OID != g.OID || current.Kind != g.Kind:
				return none, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Changed: g.Name, Current: current, RollbackErr: b.GuardRollbackErr}
			}
		}
		for _, cand := range candidates {
			current, ok := resolve(cand.Name)
			if !ok {
				current = driver.RelationIdentity{}
			}
			if current.OID != cand.OID || current.Kind != cand.Kind {
				return none, &driver.GuardedDropError{
					Phase: driver.GuardedDropBeforeDrop, Changed: cand.Name, Current: current, Candidate: true, RollbackErr: b.GuardRollbackErr,
				}
			}
		}
	}
	if b.GuardSchemaMovedBeforeDrop {
		return none, &driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, SchemaChanged: true, RollbackErr: b.GuardRollbackErr}
	}
	c.ResetWireTracker()
	if _, err := c.ExecWithContext(ctx, stmt); err != nil {
		phase := driver.GuardedDropInDrop
		if !c.WriteSent() {
			phase = driver.GuardedDropBeforeDrop
		}
		return none, &driver.GuardedDropError{
			Phase: phase, Err: err, RollbackErr: b.GuardRollbackErr, LockTimedOut: b.GuardLockTimedOut, LockWaitCap: b.lockWaitCap(),
		}
	}
	for _, g := range guards {
		if g.Name == b.GuardSurvivor {
			return none, &driver.GuardedDropError{Phase: driver.GuardedDropAfterDrop, Changed: g.Name, Current: driver.RelationIdentity{OID: g.OID, Kind: g.Kind}, RollbackErr: b.GuardRollbackErr}
		}
	}
	if b.GuardSchemaMoved {
		return none, &driver.GuardedDropError{Phase: driver.GuardedDropAfterDrop, SchemaChanged: true, RollbackErr: b.GuardRollbackErr}
	}
	var proven driver.GuardedDropResult
	for _, cand := range candidates {
		if !b.GuardCandidateSurvivors[cand.Name] {
			proven.Cascaded = append(proven.Cascaded, cand)
		}
	}
	if b.GuardCommitRolledBack {
		return none, &driver.GuardedDropError{
			Phase: driver.GuardedDropInCommit, Err: errors.New("COMMIT returned ROLLBACK"), CommitSent: true, RolledBack: true, LockWaitCap: b.lockWaitCap(),
		}
	}
	if b.GuardCommitErr != nil {
		gdErr := &driver.GuardedDropError{
			Phase: driver.GuardedDropInCommit, Err: b.GuardCommitErr, CommitSent: b.GuardCommitSent,
			LockTimedOut: b.GuardLockTimedOut, LockWaitCap: b.lockWaitCap(),
		}
		if !b.GuardCommitSent {
			gdErr.RollbackErr = b.GuardRollbackErr
		}
		return none, gdErr
	}
	return proven, nil
}

func (b FaultBehavior) lockWaitCap() time.Duration {
	if b.GuardLockWaitCap > 0 {
		return b.GuardLockWaitCap
	}
	return 5 * time.Second
}

// ExecLockCapped implements optional driver.LockCappedExecutor. The statement goes through ExecWithContext, so
// ExecErrAtStep and the drop faults apply to it; COMMIT is answered by the guarded DROP's commit faults.
func (c *Conn) ExecLockCapped(ctx context.Context, stmt driver.BoundStatement) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return &driver.CappedTxError{Phase: driver.CappedTxBeforeStmt, Err: err}
		}
	}
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	c.ResetWireTracker()
	if _, err := c.ExecWithContext(ctx, stmt); err != nil {
		phase := driver.CappedTxInStmt
		if !c.WriteSent() {
			phase = driver.CappedTxBeforeStmt
		}
		return &driver.CappedTxError{
			Phase: phase, Err: err, RollbackErr: b.GuardRollbackErr, LockTimedOut: b.GuardLockTimedOut, LockWaitCap: b.lockWaitCap(),
		}
	}
	if b.GuardCommitRolledBack {
		return &driver.CappedTxError{
			Phase: driver.CappedTxInCommit, Err: errors.New("COMMIT returned ROLLBACK"), CommitSent: true, RolledBack: true, LockWaitCap: b.lockWaitCap(),
		}
	}
	if b.GuardCommitErr != nil {
		txErr := &driver.CappedTxError{
			Phase: driver.CappedTxInCommit, Err: b.GuardCommitErr, CommitSent: b.GuardCommitSent,
			LockTimedOut: b.GuardLockTimedOut, LockWaitCap: b.lockWaitCap(),
		}
		if !b.GuardCommitSent {
			txErr.RollbackErr = b.GuardRollbackErr
		}
		return txErr
	}
	return nil
}

// CheckTableRows implements optional driver.TableRowChecker from FaultBehavior.TableRowChecks, TableRowCheckErrs
// and OnTableRowCheck. It sends no statement.
func (c *Conn) CheckTableRows(ctx context.Context, _, _, table string) (driver.TableRowCheck, error) {
	if err := ctx.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	c.opener.mu.Lock()
	c.opener.RowCheckLog = append(c.opener.RowCheckLog, table)
	c.opener.mu.Unlock()
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	if b.OnTableRowCheck != nil {
		if err := b.OnTableRowCheck(ctx, table); err != nil {
			return driver.TableRowCheck{}, err
		}
	}
	if err := b.TableRowCheckErrs[table]; err != nil {
		return driver.TableRowCheck{}, err
	}
	if check, ok := b.TableRowChecks[table]; ok {
		return check, nil
	}
	return driver.TableRowCheck{Finding: driver.TableHasRows}, nil
}

// CheckCatalogObjects implements optional driver.CatalogObjectChecker from FaultBehavior.CatalogObjects,
// CatalogCheckErr, CatalogCheckTargetErrs, OnCatalogCheck and OnCatalogCheckTarget.
func (c *Conn) CheckCatalogObjects(ctx context.Context, _, _ string, names []string) driver.CatalogObjectBatchResult {
	if err := ctx.Err(); err != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
	}
	c.opener.mu.Lock()
	c.opener.CatalogCheckLog = append(c.opener.CatalogCheckLog, append([]string(nil), names...))
	c.opener.mu.Unlock()
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	if b.OnCatalogCheck != nil {
		if err := b.OnCatalogCheck(ctx, names); err != nil {
			return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
		}
	}
	if b.CatalogCheckErr != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: b.CatalogCheckErr}
	}
	out := make(map[string]driver.CatalogObjectCheck, len(names))
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: i, Err: err}
		}
		c.opener.mu.Lock()
		c.opener.CatalogCheckItemLog = append(c.opener.CatalogCheckItemLog, name)
		c.opener.mu.Unlock()
		if b.OnCatalogCheckTarget != nil {
			if err := b.OnCatalogCheckTarget(ctx, name); err != nil {
				return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: i, Err: err}
			}
		}
		if err := b.CatalogCheckTargetErrs[name]; err != nil {
			return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: i, Err: err}
		}
		if check, ok := b.CatalogObjects[name]; ok {
			out[name] = check
		} else {
			out[name] = driver.CatalogObjectCheck{Finding: driver.CatalogObjectNotFound}
		}
	}
	if b.CatalogTeardownErr != nil {
		return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: -1, Err: b.CatalogTeardownErr}
	}
	return driver.CatalogObjectBatchResult{Checked: out, FailedIndex: -1}
}

// ListViewDependencies implements optional driver.ViewDependencyInspector from FaultBehavior.ViewDependencies.
func (c *Conn) ListViewDependencies(ctx context.Context, _ string, names []string) ([]driver.ViewDependency, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()
	if b.ViewDependenciesErr != nil {
		return nil, b.ViewDependenciesErr
	}
	requested := make(map[string]bool, len(names))
	for _, n := range names {
		requested[n] = true
	}
	var out []driver.ViewDependency
	for _, dep := range b.ViewDependencies {
		if requested[dep.Dependent] && requested[dep.Referenced] {
			out = append(out, dep)
		}
	}
	return out, nil
}

func (c *Conn) InspectWriteSchema(_ context.Context, target driver.WriteTarget, clientReadOnly bool) (driver.WriteSchema, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()

	if b.WriteSchema != nil {
		ws := *b.WriteSchema
		if clientReadOnly || c.readOnly {
			ws.Editability.CanWrite = false
		}
		return ws, nil
	}
	return defaultFakeWriteSchema(target, clientReadOnly || c.readOnly), nil
}

func (c *Conn) BeginTableWrite(_ context.Context, target driver.WriteTarget, clientReadOnly bool) (driver.TableWriteTx, error) {
	c.opener.mu.Lock()
	b := c.opener.Behavior
	c.opener.mu.Unlock()

	if b.BeginWriteErr != nil {
		return nil, b.BeginWriteErr
	}
	var ws driver.WriteSchema
	if b.MutateSchemaBeforeBeginWrite != nil {
		ws = b.MutateSchemaBeforeBeginWrite()
	} else if b.WriteSchema != nil {
		ws = *b.WriteSchema
	} else {
		ws = defaultFakeWriteSchema(target, clientReadOnly || c.readOnly)
	}
	if clientReadOnly || c.readOnly {
		ws.Editability.CanWrite = false
	}
	return &fakeTableWriteTx{
		conn:     c,
		behavior: b,
		schema:   ws,
	}, nil
}

func defaultFakeWriteSchema(target driver.WriteTarget, ro bool) driver.WriteSchema {
	return driver.WriteSchema{
		Dialect:       dto.EngineMySQL,
		Database:      target.Database,
		Schema:        target.Schema,
		Table:         target.Table,
		StorageEngine: "InnoDB",
		Editability: dto.TableEditability{
			CanWrite:           !ro,
			RowIdentity:        dto.RowIdentityPrimaryKey,
			KeyColumns:         []string{"id"},
			BatchTransactional: true,
			StorageEngine:      "InnoDB",
		},
		Columns: []driver.WriteColumn{
			{
				Detail: dto.ColumnDetail{
					Name:         "id",
					DataType:     "bigint",
					ColumnType:   "bigint",
					Nullable:     false,
					IsPrimaryKey: true,
					Insertable:   true,
					Updatable:    true,
					OrdinalPos:   1,
				},
				NativeType:      "bigint",
				Deterministic:   true,
				CompareStrategy: driver.CompareExact,
				KeyComparable:   true,
			},
			{
				Detail: dto.ColumnDetail{
					Name:       "name",
					DataType:   "varchar",
					ColumnType: "varchar(64)",
					Collation:  "utf8mb4_0900_ai_ci",
					Nullable:   true,
					Insertable: true,
					Updatable:  true,
					OrdinalPos: 2,
				},
				NativeType:      "varchar",
				Collation:       "utf8mb4_0900_ai_ci",
				Deterministic:   true,
				CompareStrategy: driver.CompareMySQLBinary,
				KeyComparable:   true,
			},
		},
	}
}

type fakeTableWriteTx struct {
	conn     *Conn
	behavior FaultBehavior
	schema   driver.WriteSchema
	stepIdx  int
	done     bool
	rolled   bool
}

func (t *fakeTableWriteTx) Schema() driver.WriteSchema { return t.schema }

func (t *fakeTableWriteTx) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if err := ctx.Err(); err != nil {
		return driver.ExecFact{}, err
	}
	idx := t.stepIdx
	t.stepIdx++

	t.conn.ExecCount.Add(1)
	t.conn.opener.mu.Lock()
	t.conn.opener.ExecLog = append(t.conn.opener.ExecLog, stmt)
	t.conn.opener.mu.Unlock()

	if t.behavior.ReturnReadOnlyErr {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrReadOnlyDenied, "fake read-only denied", "")
	}
	if t.behavior.ExecErrAtStep != nil {
		if err, ok := t.behavior.ExecErrAtStep[idx]; ok && err != nil {
			return driver.ExecFact{}, err
		}
	}
	affected := int64(1)
	if idx < len(t.behavior.ExecAffectedRows) {
		affected = t.behavior.ExecAffectedRows[idx]
	}
	return driver.ExecFact{AffectedRows: affected}, nil
}

func (t *fakeTableWriteTx) Rollback(_ context.Context) error {
	if t.done {
		return nil
	}
	t.done = true
	t.rolled = true
	return nil
}

func (t *fakeTableWriteTx) Commit(ctx context.Context) driver.CommitResult {
	if t.done {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrTxAborted, "事务已结束", ""),
		}
	}
	t.done = true
	if t.behavior.CommitResultOverride != nil {
		return *t.behavior.CommitResultOverride
	}
	if err := ctx.Err(); err != nil {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeUnknown,
			Err: &dto.AppError{
				Code:      dto.ErrCommitOutcomeUnknown,
				Message:   "提交过程上下文中断，结果未知",
				Detail:    err.Error(),
				RetrySafe: false,
			},
		}
	}
	if t.behavior.DropOnCommitZeroBytes || t.behavior.DropOnCommitPartialBytes {
		detail := "EOF after COMMIT written (0 response bytes)"
		if t.behavior.DropOnCommitPartialBytes {
			detail = "unexpected EOF after partial COMMIT response bytes / TLS record header"
		}
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeUnknown,
			Err: &dto.AppError{
				Code:      dto.ErrCommitOutcomeUnknown,
				Message:   "提交请求已发出但未收到完整确认，请先核对目标表数据状态，切勿盲目重试",
				Detail:    detail,
				RetrySafe: false,
			},
		}
	}
	return driver.CommitResult{Outcome: driver.CommitOutcomeCommitted}
}

type fakeStream struct {
	cols []dto.ColumnMeta
	rows [][]dto.CellValue
	idx  int
}

func (s *fakeStream) Columns() []dto.ColumnMeta { return s.cols }
func (s *fakeStream) Close() error              { return nil }
func (s *fakeStream) Next(_ driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if s.idx >= len(s.rows) {
		return nil, false, nil
	}
	r := s.rows[s.idx]
	s.idx++
	return r, true, nil
}

var (
	_ driver.QueryExplainer           = (*Conn)(nil)
	_ driver.SearchPathQueryExplainer = (*Conn)(nil)
)

// ExplainQueryWithSearchPath implements driver.SearchPathQueryExplainer for deterministic unit testing in internal/service.
func (c *Conn) ExplainQueryWithSearchPath(ctx context.Context, searchPath []string, querySQL string) (*dto.ExplainResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spCopy := append([]string(nil), searchPath...)
	c.opener.mu.Lock()
	c.opener.ExplainLog = append(c.opener.ExplainLog, ExplainCall{
		Database:      c.dbName,
		UseSearchPath: true,
		SearchPath:    spCopy,
		SQL:           querySQL,
	})
	c.opener.mu.Unlock()

	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()

	if b.OnExplainQueryWithSearchPath != nil {
		return b.OnExplainQueryWithSearchPath(ctx, spCopy, querySQL)
	}
	if b.ExplainErr != nil {
		return nil, b.ExplainErr
	}
	if b.ExplainResult != nil {
		cp := *b.ExplainResult
		if cp.SQL == "" {
			cp.SQL = querySQL
		}
		return &cp, nil
	}
	engine := b.DetectedType
	if engine == "" {
		engine = dto.EngineFake
	}
	return &dto.ExplainResult{
		Engine:  engine,
		SQL:     querySQL,
		Summary: "Fake 执行计划 · 1 个节点",
		Root: dto.ExplainNode{
			ID:       "n1",
			NodeType: "Fake Plan",
		},
		RawPlan: `{"plan":"fake"}`,
	}, nil
}

// ExplainQuery implements driver.QueryExplainer for deterministic unit testing in internal/service.
func (c *Conn) ExplainQuery(ctx context.Context, schema string, querySQL string) (*dto.ExplainResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.opener.mu.Lock()
	c.opener.ExplainLog = append(c.opener.ExplainLog, ExplainCall{
		Database: c.dbName,
		Schema:   schema,
		SQL:      querySQL,
	})
	c.opener.mu.Unlock()

	c.mu.Lock()
	b := c.behavior
	c.mu.Unlock()

	if b.OnExplainQuery != nil {
		return b.OnExplainQuery(ctx, schema, querySQL)
	}
	if b.ExplainErr != nil {
		return nil, b.ExplainErr
	}
	if b.ExplainResult != nil {
		cp := *b.ExplainResult
		if cp.SQL == "" {
			cp.SQL = querySQL
		}
		return &cp, nil
	}
	engine := b.DetectedType
	if engine == "" {
		engine = dto.EngineFake
	}
	return &dto.ExplainResult{
		Engine:  engine,
		SQL:     querySQL,
		Summary: "Fake 执行计划 · 1 个节点",
		Root: dto.ExplainNode{
			ID:       "n1",
			NodeType: "Fake Plan",
		},
		RawPlan: `{"plan":"fake"}`,
	}, nil
}
