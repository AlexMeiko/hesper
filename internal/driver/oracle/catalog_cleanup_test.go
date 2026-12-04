package oracle

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

type catalogTestRows struct {
	cols []string
	rows [][]sqldriver.Value
	idx  int
}

func (r *catalogTestRows) Columns() []string { return r.cols }
func (r *catalogTestRows) Close() error      { return nil }
func (r *catalogTestRows) Next(dest []sqldriver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

type catalogScript struct {
	mu            sync.Mutex
	queryFn       func(query string, args []sqldriver.NamedValue) (sqldriver.Rows, error)
	execFn        func(query string, args []sqldriver.NamedValue) (sqldriver.Result, error)
	onRollback    func(rollbackCount int)
	executed      []string
	txBeginCount  int
	txRollbackCnt int
}

type catalogScriptConnector struct {
	script *catalogScript
}

func (c *catalogScriptConnector) Connect(context.Context) (sqldriver.Conn, error) {
	return &catalogScriptConn{script: c.script}, nil
}
func (c *catalogScriptConnector) Driver() sqldriver.Driver { return nil }

type catalogScriptConn struct {
	script *catalogScript
}

func (c *catalogScriptConn) Prepare(string) (sqldriver.Stmt, error) { return nil, errors.New("unused") }
func (c *catalogScriptConn) Close() error                           { return nil }
func (c *catalogScriptConn) Begin() (sqldriver.Tx, error) {
	c.script.mu.Lock()
	c.script.txBeginCount++
	c.script.mu.Unlock()
	return &catalogScriptTx{script: c.script}, nil
}
func (c *catalogScriptConn) BeginTx(context.Context, sqldriver.TxOptions) (sqldriver.Tx, error) {
	c.script.mu.Lock()
	c.script.txBeginCount++
	c.script.mu.Unlock()
	return &catalogScriptTx{script: c.script}, nil
}
func (c *catalogScriptConn) CheckNamedValue(*sqldriver.NamedValue) error { return nil }
func (c *catalogScriptConn) ExecContext(_ context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Result, error) {
	c.script.mu.Lock()
	c.script.executed = append(c.script.executed, query)
	fn := c.script.execFn
	c.script.mu.Unlock()
	if fn != nil {
		return fn(query, args)
	}
	return sqldriver.RowsAffected(0), nil
}
func (c *catalogScriptConn) QueryContext(_ context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
	c.script.mu.Lock()
	fn := c.script.queryFn
	c.script.mu.Unlock()
	if fn != nil {
		return fn(query, args)
	}
	return &catalogTestRows{}, nil
}

type catalogScriptTx struct {
	script *catalogScript
}

func (*catalogScriptTx) Commit() error { return nil }
func (t *catalogScriptTx) Rollback() error {
	if t.script != nil {
		t.script.mu.Lock()
		t.script.txRollbackCnt++
		cnt := t.script.txRollbackCnt
		cb := t.script.onRollback
		t.script.mu.Unlock()
		if cb != nil {
			cb(cnt)
		}
	}
	return nil
}

func newScriptedCatalogOracleConn(t *testing.T, sessionUser string, readOnly bool, script *catalogScript) (*Conn, *driver.TrackedConn) {
	t.Helper()
	clientPipe, serverPipe := net.Pipe()
	t.Cleanup(func() {
		_ = clientPipe.Close()
		_ = serverPipe.Close()
	})
	go func() {
		buf := make([]byte, 256)
		for {
			if _, err := serverPipe.Read(buf); err != nil {
				return
			}
		}
	}()
	tracked := driver.NewTrackedConn(clientPipe)

	db := sql.OpenDB(&catalogScriptConnector{script: script})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	session, err := db.Conn(context.Background())
	if err != nil {
		_ = db.Close()
		t.Fatalf("open scripted session: %v", err)
	}
	c := &Conn{
		db:       db,
		session:  session,
		route:    "FREEPDB1",
		readOnly: readOnly,
		active:   make(chan struct{}, 1),
		identity: Identity{
			Product:            "Oracle AI Database 26ai Free",
			Version:            "23.26.4.0.0",
			Service:            "freepdb1",
			PDB:                "FREEPDB1",
			ContainerID:        "3",
			DatabaseUniqueName: "FREE",
			SessionUser:        sessionUser,
			Schema:             sessionUser,
			Instance:           "FREE",
			SID:                "42",
		},
	}
	c.wire.Store(tracked)
	t.Cleanup(func() { _ = c.Close() })
	return c, tracked
}

func TestBrowseTableAtomicRetainsSortableRAWPrimaryKey(t *testing.T) {
	script := &catalogScript{
		queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_TAB_COMMENTS"):
				return &catalogTestRows{
					cols: []string{"OBJECT_ID", "TEMPORARY", "IOT_TYPE", "PARTITIONED", "COMMENTS"},
					rows: [][]sqldriver.Value{{int64(7001), "N", nil, "NO", "RAW PK table"}},
				}, nil
			case strings.Contains(u, "DEFAULT_ON_NULL") && strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
				return &catalogTestRows{cols: []string{"COLUMN_NAME", "DEFAULT_ON_NULL"}}, nil
			case strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
				return &catalogTestRows{
					cols: []string{"COLUMN_NAME", "DATA_TYPE", "DATA_TYPE_OWNER", "DATA_LENGTH", "DATA_PRECISION", "DATA_SCALE", "CHAR_LENGTH", "CHAR_USED", "NULLABLE", "COLUMN_ID", "DEFAULT_LENGTH", "VIRTUAL_COLUMN", "IDENTITY_COLUMN", "COLLATION", "COMMENTS", "GENERATION_TYPE"},
					rows: [][]sqldriver.Value{
						{"RAW_ID", "RAW", nil, int64(16), nil, nil, nil, nil, "N", int64(1), nil, "NO", "NO", nil, nil, nil},
						{"NOTE", "VARCHAR2", nil, int64(100), nil, nil, int64(50), "C", "Y", int64(2), nil, "NO", "NO", "USING_NLS_COMP", nil, nil},
					},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
				return &catalogTestRows{
					cols: []string{"CONSTRAINT_NAME", "CONSTRAINT_TYPE", "INDEX_NAME", "COLUMN_NAME"},
					rows: [][]sqldriver.Value{
						{"PK_RAW_TBL", "P", "PK_RAW_TBL", "RAW_ID"},
					},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_INDEXES"):
				return &catalogTestRows{
					cols: []string{"INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "STATUS", "COLUMN_NAME", "IS_EXPR"},
					rows: [][]sqldriver.Value{
						{"PK_RAW_TBL", "UNIQUE", "NORMAL", "VALID", "RAW_ID", int64(0)},
					},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_OBJECTS") && strings.Contains(u, "DATA_OBJECT_ID"):
				return &catalogTestRows{
					cols: []string{"OBJECT_ID", "DATA_OBJECT_ID", "READ_ONLY", "TEMPORARY"},
					rows: [][]sqldriver.Value{{int64(7001), int64(7001), "NO", "N"}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "READ_ONLY"):
				return &catalogTestRows{
					cols: []string{"READ_ONLY", "TEMPORARY"},
					rows: [][]sqldriver.Value{{"NO", "N"}},
				}, nil
			case strings.Contains(u, "FROM SYS.DUAL") && strings.Contains(u, "DB_UNIQUE_NAME"):
				return &catalogTestRows{
					cols: []string{"DB_UNIQUE_NAME", "CON_NAME", "CON_ID", "SERVICE_NAME", "SESSION_USER"},
					rows: [][]sqldriver.Value{{"FREE", "FREEPDB1", "3", "freepdb1", "HESPER_OWNER"}},
				}, nil
			case strings.Contains(u, "FROM SYS.GLOBAL_NAME"):
				return &catalogTestRows{
					cols: []string{"GLOBAL_NAME"},
					rows: [][]sqldriver.Value{{"FREEPDB1"}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_USERS"):
				return &catalogTestRows{
					cols: []string{"USER_ID"},
					rows: [][]sqldriver.Value{{int64(101)}},
				}, nil
			case strings.Contains(u, `FROM "HESPER_OWNER"."RAW_PK_TBL"`):
				return &catalogTestRows{
					cols: []string{"RAW_ID", "NOTE"},
					rows: [][]sqldriver.Value{{[]byte{0xde, 0xad, 0xbe, 0xef}, "row-1"}},
				}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
	resp, err := c.BrowseTableAtomic(context.Background(), dto.BrowseTableRequest{
		Database: "FREEPDB1",
		Schema:   "HESPER_OWNER",
		Table:    "RAW_PK_TBL",
		Page:     1,
		PageSize: 50,
	}, false)
	if err != nil {
		t.Fatalf("BrowseTableAtomic(RAW_PK_TBL): %v", err)
	}
	if !resp.Editability.CanWrite || resp.Editability.RowIdentity != dto.RowIdentityNone || len(resp.Editability.KeyColumns) != 0 {
		t.Fatalf("RAW(16) PK must remain INSERT-only for grid writes: %+v", resp.Editability)
	}
	if !resp.StableOrderUsed || !slices.Equal(resp.OrderColumns, []string{"RAW_ID"}) || !strings.Contains(resp.ExecutedSQL, `ORDER BY `+oracleTableAlias+`."RAW_ID" ASC`) {
		t.Fatalf("RAW(16) PK must preserve deterministic pagination ordering: stable=%v cols=%v sql=%q", resp.StableOrderUsed, resp.OrderColumns, resp.ExecutedSQL)
	}
}

func TestOracleCheckCatalogObjectsOwnVsCrossOwner(t *testing.T) {
	visible := map[string]string{
		"HESPER_OWNER.T_KEEP":  "TABLE",
		"HESPER_OWNER.MV_KEEP": "MATERIALIZED VIEW",
		"OTHER.T_VISIBLE":      "TABLE",
	}
	script := &catalogScript{
		queryFn: func(query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_USERS"):
				owner, _ := args[0].Value.(string)
				if owner == "OTHER" || owner == "HESPER_OWNER" {
					return &catalogTestRows{
						cols: []string{"USERNAME"},
						rows: [][]sqldriver.Value{{owner}},
					}, nil
				}
				return &catalogTestRows{cols: []string{"USERNAME"}}, nil
			case strings.Contains(u, "FROM SYS.ALL_OBJECTS"):
				owner, _ := args[0].Value.(string)
				name, _ := args[1].Value.(string)
				if kind, ok := visible[owner+"."+name]; ok {
					return &catalogTestRows{
						cols: []string{"OBJECT_TYPE"},
						rows: [][]sqldriver.Value{{kind}},
					}, nil
				}
				return &catalogTestRows{cols: []string{"OBJECT_TYPE"}}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)

	// 1. Own schema: missing object is definitively CatalogObjectNotFound.
	ownRes := c.CheckCatalogObjects(context.Background(), "FREEPDB1", "HESPER_OWNER", []string{"T_KEEP", "MV_KEEP", "T_GONE"})
	if ownRes.Err != nil || ownRes.FailedIndex != -1 {
		t.Fatalf("own-schema CheckCatalogObjects failed: %+v", ownRes)
	}
	if ownRes.Checked["T_KEEP"].Finding != driver.CatalogObjectVisible || ownRes.Checked["T_KEEP"].Kind != dto.ObjectTable ||
		ownRes.Checked["MV_KEEP"].Finding != driver.CatalogObjectVisible || ownRes.Checked["MV_KEEP"].Kind != dto.ObjectMatView ||
		ownRes.Checked["T_GONE"].Finding != driver.CatalogObjectNotFound {
		t.Fatalf("unexpected own-schema findings: %+v", ownRes.Checked)
	}

	// 2. Cross-owner schema with mixed visible + invisible objects:
	// visible object MUST be recorded as CatalogObjectVisible, while invisible object MUST NOT be
	// recorded as CatalogObjectNotFound (omitted from Checked with batch-level ErrReadOnlyDenied).
	crossRes := c.CheckCatalogObjects(context.Background(), "FREEPDB1", "OTHER", []string{"T_VISIBLE", "T_INVISIBLE"})
	var ae *dto.AppError
	if crossRes.FailedIndex != -1 || !errors.As(crossRes.Err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("cross-owner invisible object must return FailedIndex=-1 + ErrReadOnlyDenied, got %+v", crossRes)
	}
	if crossRes.Checked["T_VISIBLE"].Finding != driver.CatalogObjectVisible || crossRes.Checked["T_VISIBLE"].Kind != dto.ObjectTable {
		t.Fatalf("cross-owner visible object must be preserved: %+v", crossRes.Checked)
	}
	if _, exists := crossRes.Checked["T_INVISIBLE"]; exists {
		t.Fatalf("cross-owner invisible object must NOT be marked CatalogObjectNotFound: %+v", crossRes.Checked)
	}

	// 3. Cross-owner schema where ALL targets are visible succeeds cleanly with Err == nil.
	crossAllVis := c.CheckCatalogObjects(context.Background(), "FREEPDB1", "OTHER", []string{"T_VISIBLE"})
	if crossAllVis.Err != nil || crossAllVis.Checked["T_VISIBLE"].Finding != driver.CatalogObjectVisible {
		t.Fatalf("cross-owner all-visible check must succeed: %+v", crossAllVis)
	}
}

func TestOracleExecCleanupStepPostAckCancelAndIdentValidation(t *testing.T) {
	// 1. Post-ack cancellation: ExecContext wrote to wire and returned nil, while caller ctx
	// cancels before withInterrupt teardown finishes -> ExecOracleCleanupStep returns (true, nil).
	ctx, cancel := context.WithCancel(context.Background())
	var tracked *driver.TrackedConn
	script := &catalogScript{
		queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
			if strings.Contains(strings.ToUpper(query), "FROM SYS.ALL_TABLES") {
				return &catalogTestRows{
					cols: []string{"OBJECT_ID"},
					rows: [][]sqldriver.Value{{int64(8001)}},
				}, nil
			}
			return &catalogTestRows{}, nil
		},
		execFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Result, error) {
			if strings.HasPrefix(strings.ToUpper(query), "TRUNCATE TABLE") {
				_, _ = tracked.Write([]byte("ddl-ack"))
				cancel()
				return sqldriver.RowsAffected(0), nil
			}
			return sqldriver.RowsAffected(0), nil
		},
	}
	c, wire := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
	tracked = wire

	writeSent, err := c.ExecOracleCleanupStep(ctx, "FREEPDB1", "HESPER_OWNER", dto.CleanupActionTruncate, dto.ObjectTable, "SCRATCH")
	if !writeSent || err != nil {
		t.Fatalf("post-ack cancel must return writeSent=true, err=nil, got writeSent=%v err=%v", writeSent, err)
	}

	// 2. Pre-ack disconnect after writeSent still returns (true, ErrSessionLost) so caller marks outcome_unknown.
	var trackedDrop *driver.TrackedConn
	dropScript := &catalogScript{
		execFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Result, error) {
			if strings.HasPrefix(strings.ToUpper(query), "DROP SEQUENCE") {
				_, _ = trackedDrop.Write([]byte("ddl-sent"))
				return nil, net.ErrClosed
			}
			return sqldriver.RowsAffected(0), nil
		},
	}
	c2, wire2 := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, dropScript)
	trackedDrop = wire2

	writeSent2, err2 := c2.ExecOracleCleanupStep(context.Background(), "FREEPDB1", "HESPER_OWNER", dto.CleanupActionDrop, dto.ObjectSequence, "SEQ_1")
	var ae *dto.AppError
	if !writeSent2 || !errors.As(err2, &ae) || ae.Code != dto.ErrSessionLost {
		t.Fatalf("pre-ack disconnect must return writeSent=true + ErrSessionLost, got writeSent=%v err=%v", writeSent2, err2)
	}

	// 3. Invalid identifiers (embedded double quote or >128 bytes) fail closed before wire dispatch.
	c3, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, &catalogScript{})
	for _, tc := range []struct {
		owner string
		name  string
	}{
		{"HESPER_OWNER", `T"C`},
		{`BAD"OWNER`, "T1"},
		{"HESPER_OWNER", strings.Repeat("A", 129)},
		{strings.Repeat("B", 129), "T1"},
	} {
		ws, err := c3.ExecOracleCleanupStep(context.Background(), "FREEPDB1", tc.owner, dto.CleanupActionDrop, dto.ObjectTable, tc.name)
		if ws || !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("ExecOracleCleanupStep(%q, %q) must fail pre-dispatch with ErrInvalidArgument, got writeSent=%v err=%v", tc.owner, tc.name, ws, err)
		}
	}
}

func TestOracleInspectCleanupRisksFKFiltering(t *testing.T) {
	onlySelf := false
	script := &catalogScript{
		queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
				rows := [][]sqldriver.Value{
					{"SALES", "PARENT", "FK_SELF"},
				}
				if !onlySelf {
					rows = append(rows, []sqldriver.Value{"SALES", "CHILD_EN", "FK_CHILD_ENABLED"})
					if !strings.Contains(u, "FK.STATUS = 'ENABLED'") {
						rows = append(rows, []sqldriver.Value{"SALES", "CHILD_DIS", "FK_CHILD_DISABLED"})
					}
				}
				return &catalogTestRows{
					cols: []string{"OWNER", "TABLE_NAME", "CONSTRAINT_NAME"},
					rows: rows,
				}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "SALES", false, script)
	targets := []dto.ObjectRef{{Kind: dto.ObjectTable, Name: "PARENT"}}

	// 1. TRUNCATE excludes self-referencing FK and disabled cross-table FK; includes enabled cross-table FK.
	mayAffect, warnings, err := c.InspectOracleCleanupRisks(context.Background(), "FREEPDB1", "SALES", dto.CleanupActionTruncate, targets)
	if err != nil {
		t.Fatalf("InspectOracleCleanupRisks(TRUNCATE): %v", err)
	}
	joined := strings.Join(warnings, "\n")
	if !mayAffect || !strings.Contains(joined, "FK_CHILD_ENABLED") || strings.Contains(joined, "FK_SELF") || strings.Contains(joined, "FK_CHILD_DISABLED") {
		t.Fatalf("unexpected TRUNCATE FK risks: mayAffect=%v warnings=%v", mayAffect, warnings)
	}

	// 2. DROP excludes self-referencing FK and includes BOTH enabled AND disabled cross-table FKs (ORA-02449).
	mayAffectDrop, dropWarnings, err := c.InspectOracleCleanupRisks(context.Background(), "FREEPDB1", "SALES", dto.CleanupActionDrop, targets)
	if err != nil {
		t.Fatalf("InspectOracleCleanupRisks(DROP): %v", err)
	}
	dropJoined := strings.Join(dropWarnings, "\n")
	if !mayAffectDrop || !strings.Contains(dropJoined, "FK_CHILD_ENABLED") || !strings.Contains(dropJoined, "FK_CHILD_DISABLED") ||
		strings.Contains(dropJoined, "FK_SELF") || strings.Contains(dropJoined, "启用的") {
		t.Fatalf("unexpected DROP FK risks: mayAffect=%v warnings=%v", mayAffectDrop, dropWarnings)
	}

	// 3. Self-referencing FK alone does not flag MayAffectOtherTables or emit blocking FK warning.
	onlySelf = true
	mayAffectSelf, selfWarnings, err := c.InspectOracleCleanupRisks(context.Background(), "FREEPDB1", "SALES", dto.CleanupActionTruncate, targets)
	if err != nil {
		t.Fatalf("InspectOracleCleanupRisks(self FK only): %v", err)
	}
	if mayAffectSelf || len(selfWarnings) != 0 {
		t.Fatalf("self-referencing FK must not emit blocking TRUNCATE risk: mayAffect=%v warnings=%v", mayAffectSelf, selfWarnings)
	}
}

func TestBrowseTableAtomicFallsBackOnORA01466(t *testing.T) {
	origDelay := oracleReadOnlyRetryDelay
	oracleReadOnlyRetryDelay = time.Millisecond
	t.Cleanup(func() { oracleReadOnlyRetryDelay = origDelay })

	selectAttempts := 0
	var firstErr error = &network.OracleError{ErrCode: 1466, ErrMsg: "ORA-01466: unable to read data - table definition has changed"}
	var onFirstSelect func()
	script := &catalogScript{
		queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_TAB_COMMENTS"):
				return &catalogTestRows{
					cols: []string{"OBJECT_ID", "TEMPORARY", "IOT_TYPE", "PARTITIONED", "COMMENTS"},
					rows: [][]sqldriver.Value{{int64(7101), "N", nil, "NO", "Truncated table"}},
				}, nil
			case strings.Contains(u, "DEFAULT_ON_NULL") && strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
				return &catalogTestRows{cols: []string{"COLUMN_NAME", "DEFAULT_ON_NULL"}}, nil
			case strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
				return &catalogTestRows{
					cols: []string{"COLUMN_NAME", "DATA_TYPE", "DATA_TYPE_OWNER", "DATA_LENGTH", "DATA_PRECISION", "DATA_SCALE", "CHAR_LENGTH", "CHAR_USED", "NULLABLE", "COLUMN_ID", "DEFAULT_LENGTH", "VIRTUAL_COLUMN", "IDENTITY_COLUMN", "COLLATION", "COMMENTS", "GENERATION_TYPE"},
					rows: [][]sqldriver.Value{
						{"ID", "NUMBER", nil, int64(22), int64(10), int64(0), nil, nil, "N", int64(1), nil, "NO", "NO", nil, nil, nil},
						{"MSG", "VARCHAR2", nil, int64(40), nil, nil, int64(40), "C", "Y", int64(2), nil, "NO", "NO", "USING_NLS_COMP", nil, nil},
					},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
				return &catalogTestRows{
					cols: []string{"CONSTRAINT_NAME", "CONSTRAINT_TYPE", "INDEX_NAME", "COLUMN_NAME"},
					rows: [][]sqldriver.Value{{"PK_TRUNC_TBL", "P", "PK_TRUNC_TBL", "ID"}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_INDEXES"):
				return &catalogTestRows{
					cols: []string{"INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "STATUS", "COLUMN_NAME", "IS_EXPR"},
					rows: [][]sqldriver.Value{{"PK_TRUNC_TBL", "UNIQUE", "NORMAL", "VALID", "ID", int64(0)}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_OBJECTS") && strings.Contains(u, "DATA_OBJECT_ID"):
				return &catalogTestRows{
					cols: []string{"OBJECT_ID", "DATA_OBJECT_ID", "READ_ONLY", "TEMPORARY"},
					rows: [][]sqldriver.Value{{int64(7101), int64(7102), "NO", "N"}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "READ_ONLY"):
				return &catalogTestRows{
					cols: []string{"READ_ONLY", "TEMPORARY"},
					rows: [][]sqldriver.Value{{"NO", "N"}},
				}, nil
			case strings.Contains(u, "FROM SYS.DUAL") && strings.Contains(u, "DB_UNIQUE_NAME"):
				return &catalogTestRows{
					cols: []string{"DB_UNIQUE_NAME", "CON_NAME", "CON_ID", "SERVICE_NAME", "SESSION_USER"},
					rows: [][]sqldriver.Value{{"FREE", "FREEPDB1", "3", "freepdb1", "HESPER_OWNER"}},
				}, nil
			case strings.Contains(u, "FROM SYS.GLOBAL_NAME"):
				return &catalogTestRows{
					cols: []string{"GLOBAL_NAME"},
					rows: [][]sqldriver.Value{{"FREEPDB1"}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_USERS"):
				return &catalogTestRows{
					cols: []string{"USER_ID"},
					rows: [][]sqldriver.Value{{int64(101)}},
				}, nil
			case strings.Contains(u, `FROM "HESPER_OWNER"."TRUNC_TBL"`):
				selectAttempts++
				if selectAttempts == 1 && firstErr != nil {
					if onFirstSelect != nil {
						onFirstSelect()
					}
					return nil, firstErr
				}
				return &catalogTestRows{cols: []string{"ID", "MSG"}}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
	resp, err := c.BrowseTableAtomic(context.Background(), dto.BrowseTableRequest{
		Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "TRUNC_TBL", Page: 1, PageSize: 50,
	}, false)
	if err != nil {
		t.Fatalf("BrowseTableAtomic should recover from ORA-01466 via SET TRANSACTION READ ONLY retry: %v", err)
	}
	if len(resp.Rows) != 0 || resp.TableIdentity == nil || !resp.Editability.CanWrite || !resp.StableOrderUsed {
		t.Fatalf("unexpected retry browse response: %+v", resp)
	}
	script.mu.Lock()
	roSetCount := 0
	for _, s := range script.executed {
		if strings.EqualFold(strings.TrimSpace(s), "SET TRANSACTION READ ONLY") {
			roSetCount++
		}
	}
	begins, rollbacks := script.txBeginCount, script.txRollbackCnt
	script.mu.Unlock()
	if selectAttempts != 2 || roSetCount != 2 || begins != 2 || rollbacks != 2 {
		t.Fatalf("expected 2 SET TRANSACTION READ ONLY txs with 2 clean rollbacks: attempts=%d roSet=%d begins=%d rollbacks=%d",
			selectAttempts, roSetCount, begins, rollbacks)
	}

	// Non-ORA-01466 error (e.g. ORA-00942) must NOT retry.
	selectAttempts = 0
	firstErr = &network.OracleError{ErrCode: 942, ErrMsg: "ORA-00942: table or view does not exist"}
	_, err = c.BrowseTableAtomic(context.Background(), dto.BrowseTableRequest{
		Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "TRUNC_TBL", Page: 1, PageSize: 50,
	}, false)
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrNotFound || selectAttempts != 1 {
		t.Fatalf("ORA-00942 must fail without retry: err=%v attempts=%d", err, selectAttempts)
	}

	// Context cancellation during the ORA-01466 retry delay must abort promptly without a second attempt.
	oracleReadOnlyRetryDelay = 5 * time.Second
	selectAttempts = 0
	firstErr = &network.OracleError{ErrCode: 1466, ErrMsg: "ORA-01466: unable to read data - table definition has changed"}
	cancelCtx, cancel := context.WithCancel(context.Background())
	onFirstSelect = cancel
	start := time.Now()
	_, err = c.BrowseTableAtomic(cancelCtx, dto.BrowseTableRequest{
		Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "TRUNC_TBL", Page: 1, PageSize: 50,
	}, false)
	if err == nil || selectAttempts != 1 || time.Since(start) > time.Second {
		t.Fatalf("canceled ORA-01466 retry delay must abort promptly without retry: err=%v attempts=%d elapsed=%v", err, selectAttempts, time.Since(start))
	}
}

func TestOracleCheckTableRowsReadCommittedAndObjectIDVerification(t *testing.T) {
	hasRow := false
	afterObjID := int64(9001)
	ordChecks := 0
	script := &catalogScript{
		queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_TABLES"):
				ordChecks++
				id := int64(9001)
				if ordChecks%2 == 0 {
					id = afterObjID
				}
				return &catalogTestRows{
					cols: []string{"OBJECT_ID"},
					rows: [][]sqldriver.Value{{id}},
				}, nil
			case strings.Contains(u, "SELECT 1 FROM"):
				if hasRow {
					return &catalogTestRows{
						cols: []string{"1"},
						rows: [][]sqldriver.Value{{int64(1)}},
					}, nil
				}
				return &catalogTestRows{cols: []string{"1"}}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)

	// 1. Empty table returns TableNoRows without invoking SET TRANSACTION READ ONLY (avoiding ORA-01466).
	chkEmpty, err := c.CheckTableRows(context.Background(), "FREEPDB1", "HESPER_OWNER", "W_TR_1")
	if err != nil || chkEmpty.Finding != driver.TableNoRows {
		t.Fatalf("CheckTableRows(empty) = (%+v, %v), want TableNoRows", chkEmpty, err)
	}

	// 2. Non-empty table returns TableHasRows.
	hasRow = true
	chkFull, err := c.CheckTableRows(context.Background(), "FREEPDB1", "HESPER_OWNER", "W_TR_1")
	if err != nil || chkFull.Finding != driver.TableHasRows {
		t.Fatalf("CheckTableRows(full) = (%+v, %v), want TableHasRows", chkFull, err)
	}

	// 3. OBJECT_ID change across read fails closed with ErrPlanInvalidated.
	afterObjID = 9002
	_, err = c.CheckTableRows(context.Background(), "FREEPDB1", "HESPER_OWNER", "W_TR_1")
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrPlanInvalidated {
		t.Fatalf("CheckTableRows with changed OBJECT_ID must return ErrPlanInvalidated, got %v", err)
	}

	script.mu.Lock()
	for _, s := range script.executed {
		if strings.Contains(strings.ToUpper(s), "SET TRANSACTION READ ONLY") {
			t.Fatalf("CheckTableRows must use READ COMMITTED (not SET TRANSACTION READ ONLY), executed=%v", script.executed)
		}
	}
	begins, rollbacks := script.txBeginCount, script.txRollbackCnt
	script.mu.Unlock()
	if begins != 3 || rollbacks != 3 {
		t.Fatalf("CheckTableRows must explicitly roll back every READ COMMITTED tx: begins=%d rollbacks=%d", begins, rollbacks)
	}
}

func TestOraclePartitionedUniqueIndexUsabilityInLoadTableMeta(t *testing.T) {
	var seenIdxSQL string
	effectiveStatus := "VALID"
	script := &catalogScript{
		queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_TAB_COMMENTS"):
				return &catalogTestRows{
					cols: []string{"OBJECT_ID", "TEMPORARY", "IOT_TYPE", "PARTITIONED", "COMMENTS"},
					rows: [][]sqldriver.Value{{int64(7201), "N", nil, "YES", "Partitioned table"}},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
				return &catalogTestRows{
					cols: []string{"COLUMN_NAME", "DATA_TYPE", "DATA_TYPE_OWNER", "DATA_LENGTH", "DATA_PRECISION", "DATA_SCALE", "CHAR_LENGTH", "CHAR_USED", "NULLABLE", "COLUMN_ID", "DEFAULT_LENGTH", "VIRTUAL_COLUMN", "IDENTITY_COLUMN", "COLLATION", "COMMENTS", "GENERATION_TYPE"},
					rows: [][]sqldriver.Value{
						{"PART_KEY", "NUMBER", nil, int64(22), int64(18), int64(0), nil, nil, "N", int64(1), nil, "NO", "NO", nil, nil, nil},
						{"CODE", "VARCHAR2", nil, int64(40), nil, nil, int64(40), "C", "N", int64(2), nil, "NO", "NO", "USING_NLS_COMP", nil, nil},
					},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
				return &catalogTestRows{
					cols: []string{"CONSTRAINT_NAME", "CONSTRAINT_TYPE", "INDEX_NAME", "COLUMN_NAME"},
				}, nil
			case strings.Contains(u, "FROM SYS.ALL_INDEXES"):
				seenIdxSQL = u
				return &catalogTestRows{
					cols: []string{"INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "EFFECTIVE_STATUS", "COLUMN_NAME", "IS_EXPR"},
					rows: [][]sqldriver.Value{
						{"UK_PART_IDX", "UNIQUE", "NORMAL", effectiveStatus, "PART_KEY", int64(0)},
						{"UK_PART_IDX", "UNIQUE", "NORMAL", effectiveStatus, "CODE", int64(0)},
					},
				}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)

	// 1. Usable partitioned unique index (normalized by idxSQL to 'VALID' when i.status='N/A' and
	//    ALL_IND_PARTITIONS / ALL_IND_SUBPARTITIONS have no unusable partitions) is accepted as a key.
	metaUsable, err := c.loadTableMeta(context.Background(), c.session, "HESPER_OWNER", "PART_TBL", false, false)
	if err != nil {
		t.Fatalf("loadTableMeta(usable partitioned index): %v", err)
	}
	if !strings.Contains(seenIdxSQL, "I.STATUS = 'N/A' AND I.PARTITIONED = 'YES'") ||
		!strings.Contains(seenIdxSQL, "SYS.ALL_IND_PARTITIONS") ||
		!strings.Contains(seenIdxSQL, "SYS.ALL_IND_SUBPARTITIONS") {
		t.Fatalf("idxSQL must evaluate partitioned index usability via ALL_IND_PARTITIONS and ALL_IND_SUBPARTITIONS, got: %s", seenIdxSQL)
	}
	if metaUsable.Editability.RowIdentity != dto.RowIdentityUniqueNotNull ||
		!slices.Equal(metaUsable.Editability.KeyColumns, []string{"PART_KEY", "CODE"}) ||
		len(metaUsable.ValidUniqueKeys) != 1 || !slices.Equal(metaUsable.ValidUniqueKeys[0], []string{"PART_KEY", "CODE"}) {
		t.Fatalf("usable partitioned unique index must qualify as stable key: edit=%+v keys=%v", metaUsable.Editability, metaUsable.ValidUniqueKeys)
	}

	// 2. Partitioned unique index with an unusable partition/subpartition stays 'N/A' and is excluded.
	effectiveStatus = "N/A"
	metaUnusable, err := c.loadTableMeta(context.Background(), c.session, "HESPER_OWNER", "PART_TBL", false, false)
	if err != nil {
		t.Fatalf("loadTableMeta(unusable partitioned index): %v", err)
	}
	if metaUnusable.Editability.RowIdentity != dto.RowIdentityNone || len(metaUnusable.Editability.KeyColumns) != 0 || len(metaUnusable.ValidUniqueKeys) != 0 {
		t.Fatalf("unusable partitioned unique index ('N/A') must be excluded from key candidates: edit=%+v keys=%v", metaUnusable.Editability, metaUnusable.ValidUniqueKeys)
	}
}

func TestOracleCaseSensitiveOwnerCheckInVerification(t *testing.T) {
	// Session user is uppercase "APP", while target owner is quoted lowercase "app".
	// Oracle quoted usernames are case-sensitive ("app" != "APP"), so absence in ALL_OBJECTS
	// MUST stay unconfirmed/indeterminate rather than taking the own-schema missing/not_found branch.
	script := &catalogScript{
		queryFn: func(query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
			u := strings.ToUpper(query)
			switch {
			case strings.Contains(u, "FROM SYS.ALL_USERS"):
				owner, _ := args[0].Value.(string)
				if owner == "app" {
					return &catalogTestRows{
						cols: []string{"USERNAME"},
						rows: [][]sqldriver.Value{{"app"}},
					}, nil
				}
				return &catalogTestRows{cols: []string{"USERNAME"}}, nil
			default:
				return &catalogTestRows{}, nil
			}
		},
	}

	c, _ := newScriptedCatalogOracleConn(t, "APP", false, script)

	rowChk, err := c.CheckTableRows(context.Background(), "FREEPDB1", "app", "T_HIDDEN")
	if err != nil || rowChk.Finding != driver.TableKindUnconfirmed {
		t.Fatalf("CheckTableRows for quoted lowercase owner \"app\" under session user \"APP\" must return TableKindUnconfirmed, got (%+v, %v)", rowChk, err)
	}

	catRes := c.CheckCatalogObjects(context.Background(), "FREEPDB1", "app", []string{"T_HIDDEN"})
	var ae *dto.AppError
	if catRes.FailedIndex != -1 || !errors.As(catRes.Err, &ae) || ae.Code != dto.ErrReadOnlyDenied {
		t.Fatalf("CheckCatalogObjects for quoted lowercase owner \"app\" under session user \"APP\" must return ErrReadOnlyDenied, got %+v", catRes)
	}
	if _, exists := catRes.Checked["T_HIDDEN"]; exists {
		t.Fatalf("lowercase owner \"app\" under session user \"APP\" must NOT be marked CatalogObjectNotFound: %+v", catRes.Checked)
	}
}

func TestBrowseTableAtomicORA01466MultiRetryRecoveryAndExhaustion(t *testing.T) {
	newBrowseScript := func(failLimit int, failErr error, dataAttempts *int) *catalogScript {
		return &catalogScript{
			queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
				u := strings.ToUpper(query)
				switch {
				case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_TAB_COMMENTS"):
					return &catalogTestRows{
						cols: []string{"OBJECT_ID", "TEMPORARY", "IOT_TYPE", "PARTITIONED", "COMMENTS"},
						rows: [][]sqldriver.Value{{int64(7301), "N", nil, "NO", "retry test"}},
					}, nil
				case strings.Contains(u, "DEFAULT_ON_NULL") && strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
					return &catalogTestRows{cols: []string{"COLUMN_NAME", "DEFAULT_ON_NULL"}}, nil
				case strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
					return &catalogTestRows{
						cols: []string{"COLUMN_NAME", "DATA_TYPE", "DATA_TYPE_OWNER", "DATA_LENGTH", "DATA_PRECISION", "DATA_SCALE", "CHAR_LENGTH", "CHAR_USED", "NULLABLE", "COLUMN_ID", "DEFAULT_LENGTH", "VIRTUAL_COLUMN", "IDENTITY_COLUMN", "COLLATION", "COMMENTS", "GENERATION_TYPE"},
						rows: [][]sqldriver.Value{
							{"ID", "NUMBER", nil, int64(22), int64(18), int64(0), nil, nil, "N", int64(1), nil, "NO", "NO", nil, nil, nil},
						},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
					return &catalogTestRows{
						cols: []string{"CONSTRAINT_NAME", "CONSTRAINT_TYPE", "INDEX_NAME", "COLUMN_NAME"},
						rows: [][]sqldriver.Value{{"PK_RETRY_TBL", "P", "PK_RETRY_TBL", "ID"}},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_INDEXES"):
					return &catalogTestRows{
						cols: []string{"INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "STATUS", "COLUMN_NAME", "IS_EXPR"},
						rows: [][]sqldriver.Value{{"PK_RETRY_TBL", "UNIQUE", "NORMAL", "VALID", "ID", int64(0)}},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_OBJECTS") && strings.Contains(u, "DATA_OBJECT_ID"):
					return &catalogTestRows{
						cols: []string{"OBJECT_ID", "DATA_OBJECT_ID", "READ_ONLY", "TEMPORARY"},
						rows: [][]sqldriver.Value{{int64(7301), int64(7301), "NO", "N"}},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "READ_ONLY"):
					return &catalogTestRows{
						cols: []string{"READ_ONLY", "TEMPORARY"},
						rows: [][]sqldriver.Value{{"NO", "N"}},
					}, nil
				case strings.Contains(u, "FROM SYS.DUAL") && strings.Contains(u, "DB_UNIQUE_NAME"):
					return &catalogTestRows{
						cols: []string{"DB_UNIQUE_NAME", "CON_NAME", "CON_ID", "SERVICE_NAME", "SESSION_USER"},
						rows: [][]sqldriver.Value{{"FREE", "FREEPDB1", "3", "freepdb1", "HESPER_OWNER"}},
					}, nil
				case strings.Contains(u, "FROM SYS.GLOBAL_NAME"):
					return &catalogTestRows{
						cols: []string{"GLOBAL_NAME"},
						rows: [][]sqldriver.Value{{"FREEPDB1"}},
					}, nil
				case strings.Contains(u, "FROM SYS.ALL_USERS"):
					return &catalogTestRows{
						cols: []string{"USER_ID"},
						rows: [][]sqldriver.Value{{int64(101)}},
					}, nil
				case strings.Contains(u, `FROM "HESPER_OWNER"."RETRY_TBL"`):
					*dataAttempts++
					if *dataAttempts <= failLimit {
						return nil, failErr
					}
					return &catalogTestRows{
						cols: []string{"ID"},
						rows: [][]sqldriver.Value{{"42"}},
					}, nil
				default:
					return &catalogTestRows{}, nil
				}
			},
		}
	}

	origDelay := oracleReadOnlyRetryDelay
	t.Cleanup(func() { oracleReadOnlyRetryDelay = origDelay })
	oracleReadOnlyRetryDelay = 0

	t.Run("recovers_on_attempt_3", func(t *testing.T) {
		attempts := 0
		script := newBrowseScript(2, network.NewOracleError(1466), &attempts)
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		resp, err := c.BrowseTableAtomic(context.Background(), dto.BrowseTableRequest{
			Database: "FREEPDB1",
			Schema:   "HESPER_OWNER",
			Table:    "RETRY_TBL",
			Page:     1,
			PageSize: 20,
		}, false)
		if err != nil {
			t.Fatalf("BrowseTableAtomic expected recovery on attempt 3, got %v", err)
		}
		if attempts != 3 || len(resp.Rows) != 1 || resp.Rows[0][0].Text != "42" {
			t.Fatalf("unexpected recovery result: attempts=%d rows=%+v", attempts, resp.Rows)
		}
		script.mu.Lock()
		begins, rollbacks := script.txBeginCount, script.txRollbackCnt
		script.mu.Unlock()
		if begins != 3 || rollbacks != 3 {
			t.Fatalf("expected 3 fresh read-only txs began and rolled back, got begins=%d rollbacks=%d", begins, rollbacks)
		}
	})

	t.Run("exhausts_after_max_retries_with_concurrency_conflict", func(t *testing.T) {
		attempts := 0
		script := newBrowseScript(100, network.NewOracleError(1466), &attempts)
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		_, err := c.BrowseTableAtomic(context.Background(), dto.BrowseTableRequest{
			Database: "FREEPDB1",
			Schema:   "HESPER_OWNER",
			Table:    "RETRY_TBL",
			Page:     1,
			PageSize: 20,
		}, false)
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrConcurrencyConflict || ae.Detail != "ORA-01466" {
			t.Fatalf("expected ErrConcurrencyConflict (ORA-01466), got %v", err)
		}
		var oraErr *network.OracleError
		if !errors.As(err, &oraErr) || oraErr.ErrCode != 1466 {
			t.Fatalf("expected unwrapped ORA-01466 cause, got %v", err)
		}
		wantAttempts := oracleReadOnlyMaxRetries + 1
		if attempts != wantAttempts {
			t.Fatalf("attempts = %d, want %d", attempts, wantAttempts)
		}
	})

	t.Run("non_1466_error_stops_without_retry", func(t *testing.T) {
		attempts := 0
		script := newBrowseScript(100, network.NewOracleError(942), &attempts)
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		_, err := c.BrowseTableAtomic(context.Background(), dto.BrowseTableRequest{
			Database: "FREEPDB1",
			Schema:   "HESPER_OWNER",
			Table:    "RETRY_TBL",
			Page:     1,
			PageSize: 20,
		}, false)
		var ae *dto.AppError
		if !errors.As(err, &ae) || ae.Code != dto.ErrNotFound {
			t.Fatalf("expected ErrNotFound for ORA-00942, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("non-1466 error must not retry: attempts=%d", attempts)
		}
	})

	t.Run("canceled_context_aborts_retry_wait", func(t *testing.T) {
		oracleReadOnlyRetryDelay = 5 * time.Second
		t.Cleanup(func() { oracleReadOnlyRetryDelay = 0 })
		attempts := 0
		script := newBrowseScript(100, network.NewOracleError(1466), &attempts)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Cancel deterministically once attempt 1 fails with ORA-01466 and rolls back its tx,
		// eliminating timing races on loaded CI runners while proving retry wait honors ctx.Done().
		script.onRollback = func(rollbackCount int) {
			if rollbackCount == 1 {
				cancel()
			}
		}
		c, _ := newScriptedCatalogOracleConn(t, "HESPER_OWNER", false, script)
		start := time.Now()
		_, err := c.BrowseTableAtomic(ctx, dto.BrowseTableRequest{
			Database: "FREEPDB1",
			Schema:   "HESPER_OWNER",
			Table:    "RETRY_TBL",
			Page:     1,
			PageSize: 20,
		}, false)
		if err == nil {
			t.Fatal("expected cancellation error during ORA-01466 retry wait")
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("retry wait did not abort promptly on ctx cancellation: elapsed=%v", elapsed)
		}
		if attempts != 1 {
			t.Fatalf("canceled retry wait must stop after attempt 1, got attempts=%d", attempts)
		}
	})
}
