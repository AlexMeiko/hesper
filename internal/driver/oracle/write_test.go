package oracle

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/converters"
	"github.com/sijms/go-ora/v3/network"
	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func TestClassifyOracleCommitErrorMatrix(t *testing.T) {
	const secret = "sensitive-oracle-server-detail-token"

	t.Run("nil error means committed", func(t *testing.T) {
		res := ClassifyOracleCommitError(nil, true)
		if res.Outcome != driver.CommitOutcomeCommitted || res.Err != nil {
			t.Fatalf("got %+v, want CommitOutcomeCommitted", res)
		}
	})

	t.Run("sql.ErrTxDone means NotCommitted even if writeSent is true", func(t *testing.T) {
		res := ClassifyOracleCommitError(sql.ErrTxDone, true)
		if res.Outcome != driver.CommitOutcomeNotCommitted || res.Err == nil || res.Err.Code != dto.ErrTxAborted {
			t.Fatalf("got %+v, want NotCommitted + ErrTxAborted", res)
		}
	})

	t.Run("writeSent false is always NotCommitted", func(t *testing.T) {
		for _, err := range []error{
			context.Canceled,
			context.DeadlineExceeded,
			io.EOF,
			&network.OracleError{ErrCode: 3113, ErrMsg: secret},
		} {
			res := ClassifyOracleCommitError(err, false)
			if res.Outcome != driver.CommitOutcomeNotCommitted || res.Err == nil {
				t.Fatalf("writeSent=false for %v: got %+v, want NotCommitted", err, res)
			}
			assertNoSecretLeak(t, res.Err, secret)
		}
	})

	t.Run("writeSent true with strictly whitelisted Oracle rollback ORA codes is NotCommitted", func(t *testing.T) {
		cases := []struct {
			code int
			want dto.ErrorCode
		}{
			{2091, dto.ErrTxAborted}, // deferred constraint rollback on COMMIT
			{2092, dto.ErrTxAborted},
			{60, dto.ErrTxAborted}, // deadlock
			{1, dto.ErrInvalidArgument},
			{1400, dto.ErrInvalidArgument},
			{1407, dto.ErrInvalidArgument},
			{2290, dto.ErrInvalidArgument},
			{2291, dto.ErrInvalidArgument},
			{2292, dto.ErrInvalidArgument},
			{54, dto.ErrConcurrencyConflict},
			{1456, dto.ErrReadOnlyDenied},
			{1031, dto.ErrUnsupported},
			{8177, dto.ErrInternal},
		}
		for _, tc := range cases {
			err := &network.OracleError{ErrCode: tc.code, ErrMsg: secret}
			res := ClassifyOracleCommitError(err, true)
			if res.Outcome != driver.CommitOutcomeNotCommitted || res.Err == nil || res.Err.Code != tc.want {
				t.Fatalf("ORA-%05d: got %+v, want NotCommitted + %s", tc.code, res, tc.want)
			}
			assertNoSecretLeak(t, res.Err, secret)
		}
	})

	t.Run("writeSent true with disconnect/EOF/partial/cancel/unknown ORA is CommitOutcomeUnknown", func(t *testing.T) {
		ambiguous := []error{
			&network.OracleError{ErrCode: 3113, ErrMsg: secret},  // end-of-file on communication channel
			&network.OracleError{ErrCode: 3114, ErrMsg: secret},  // not connected to ORACLE
			&network.OracleError{ErrCode: 3135, ErrMsg: secret},  // connection lost contact
			&network.OracleError{ErrCode: 28, ErrMsg: secret},    // session killed
			&network.OracleError{ErrCode: 1013, ErrMsg: secret},  // cancel after COMMIT already sent
			&network.OracleError{ErrCode: 600, ErrMsg: secret},   // internal error
			&network.OracleError{ErrCode: 20999, ErrMsg: secret}, // unknown ORA code
			io.EOF,
			io.ErrUnexpectedEOF,
			net.ErrClosed,
			sqldriver.ErrBadConn,
			network.ErrConnReset,
			context.Canceled,
			context.DeadlineExceeded,
			errors.New("partial TNS packet containing " + secret),
		}
		for _, err := range ambiguous {
			res := ClassifyOracleCommitError(err, true)
			if res.Outcome != driver.CommitOutcomeUnknown || res.Err == nil {
				t.Fatalf("err=%v: got %+v, want CommitOutcomeUnknown", err, res)
			}
			if res.Err.Code != dto.ErrCommitOutcomeUnknown || res.Err.RetrySafe || res.Err.Session != dto.SessionCommitUnknown {
				t.Fatalf("err=%v: unexpected AppError metadata: %+v", err, res.Err)
			}
			assertNoSecretLeak(t, res.Err, secret)
		}
	})
}

func assertNoSecretLeak(t *testing.T, appErr *dto.AppError, secret string) {
	t.Helper()
	body, err := json.Marshal(appErr)
	if err != nil {
		t.Fatalf("marshal AppError: %v", err)
	}
	if strings.Contains(string(body), secret) {
		t.Fatalf("serialized AppError leaked untrusted server text: %s", string(body))
	}
	for e := error(appErr); e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), secret) {
			t.Fatalf("unwrapped error leaked untrusted server text: %v", e)
		}
	}
}

func TestOracleWriteErrorClassificationAndNoLeak(t *testing.T) {
	const secret = "untrusted-ora-err-msg"
	cases := []struct {
		oraCode int
		want    dto.ErrorCode
	}{
		{54, dto.ErrConcurrencyConflict},
		{60, dto.ErrTxAborted},
		{2091, dto.ErrTxAborted},
		{2092, dto.ErrTxAborted},
		{1, dto.ErrInvalidArgument},
		{1400, dto.ErrInvalidArgument},
		{1407, dto.ErrInvalidArgument},
		{1438, dto.ErrInvalidArgument},
		{2290, dto.ErrInvalidArgument},
		{2291, dto.ErrInvalidArgument},
		{2292, dto.ErrInvalidArgument},
		{2266, dto.ErrInvalidArgument},
		{2449, dto.ErrInvalidArgument},
		{12899, dto.ErrInvalidArgument},
		{32795, dto.ErrInvalidArgument},
		{32796, dto.ErrInvalidArgument},
		{54013, dto.ErrInvalidArgument},
		{54017, dto.ErrInvalidArgument},
		{1456, dto.ErrReadOnlyDenied},
		{12081, dto.ErrReadOnlyDenied},
		{942, dto.ErrNotFound},
		{2289, dto.ErrNotFound},
		{4043, dto.ErrNotFound},
		{12003, dto.ErrNotFound},
		{31603, dto.ErrNotFound},
		{1031, dto.ErrUnsupported},
		{3113, dto.ErrSessionLost},
	}
	for _, tc := range cases {
		ae := classify(&network.OracleError{ErrCode: tc.oraCode, ErrMsg: secret}, false)
		if ae == nil || ae.Code != tc.want {
			t.Fatalf("ORA-%05d: got %+v, want %s", tc.oraCode, ae, tc.want)
		}
		assertNoSecretLeak(t, ae, secret)
	}
}

func TestClassifyOracleWriteColumnMatrix(t *testing.T) {
	cases := []struct {
		name          string
		spec          oracleColumnSpec
		wantStrategy  driver.CompareStrategy
		wantKeyComp   bool
		wantIns       bool
		wantUpd       bool
		wantHasReason bool
	}{
		{"NUMBER", oracleColumnSpec{BaseType: "NUMBER"}, driver.CompareOracleNumber, true, true, true, false},
		{"FLOAT subtype", oracleColumnSpec{BaseType: "FLOAT"}, driver.CompareOracleNumber, true, true, true, false},
		{"VARCHAR2", oracleColumnSpec{BaseType: "VARCHAR2"}, driver.CompareOracleString, true, true, true, false},
		{"NVARCHAR2", oracleColumnSpec{BaseType: "NVARCHAR2"}, driver.CompareOracleString, true, true, true, false},
		{"CHAR", oracleColumnSpec{BaseType: "CHAR"}, driver.CompareOracleChar, true, true, true, false},
		{"NCHAR", oracleColumnSpec{BaseType: "NCHAR"}, driver.CompareOracleChar, true, true, true, false},
		{"DATE", oracleColumnSpec{BaseType: "DATE"}, driver.CompareOracleDate, true, true, true, false},
		{"TIMESTAMP(6)", oracleColumnSpec{BaseType: "TIMESTAMP(6)"}, driver.CompareOracleTimestamp, true, true, true, false},
		{"TIMESTAMP TZ", oracleColumnSpec{BaseType: "TIMESTAMP(6) WITH TIME ZONE"}, driver.CompareOracleTimestampTZ, false, true, true, false},
		{"TIMESTAMP LTZ", oracleColumnSpec{BaseType: "TIMESTAMP(3) WITH LOCAL TIME ZONE"}, driver.CompareOracleTimestampLTZ, true, true, true, false},
		{"BOOLEAN", oracleColumnSpec{BaseType: "BOOLEAN"}, driver.CompareOracleBool, true, true, true, false},
		{"IDENTITY ALWAYS PK", oracleColumnSpec{BaseType: "NUMBER", Detail: dto.ColumnDetail{IdentityKind: "always"}}, driver.CompareOracleNumber, true, false, false, true},
		{"IDENTITY BY DEFAULT", oracleColumnSpec{BaseType: "NUMBER", Detail: dto.ColumnDetail{IdentityKind: "by_default"}}, driver.CompareOracleNumber, true, true, true, false},
		{"IDENTITY BY DEFAULT ON NULL", oracleColumnSpec{BaseType: "NUMBER", Detail: dto.ColumnDetail{IdentityKind: "by_default_on_null"}}, driver.CompareOracleNumber, true, true, true, false},
		{"VIRTUAL", oracleColumnSpec{BaseType: "NUMBER", Virtual: true}, driver.CompareUnsupported, false, false, false, true},
		{"UDT", oracleColumnSpec{BaseType: "MY_OBJ", DataTypeOwner: "APP"}, driver.CompareUnsupported, false, false, false, true},
		{"BINARY_FLOAT", oracleColumnSpec{BaseType: "BINARY_FLOAT"}, driver.CompareUnsupported, false, false, false, true},
		{"BINARY_DOUBLE", oracleColumnSpec{BaseType: "BINARY_DOUBLE"}, driver.CompareUnsupported, false, false, false, true},
		{"RAW", oracleColumnSpec{BaseType: "RAW"}, driver.CompareUnsupported, false, false, false, true},
		{"ROWID", oracleColumnSpec{BaseType: "ROWID"}, driver.CompareUnsupported, false, false, false, true},
		{"INTERVAL", oracleColumnSpec{BaseType: "INTERVAL DAY(2) TO SECOND(6)"}, driver.CompareUnsupported, false, false, false, true},
		{"CLOB", oracleColumnSpec{BaseType: "CLOB"}, driver.CompareUnsupported, false, false, false, true},
		{"BLOB", oracleColumnSpec{BaseType: "BLOB"}, driver.CompareUnsupported, false, false, false, true},
		{"JSON", oracleColumnSpec{BaseType: "JSON"}, driver.CompareUnsupported, false, false, false, true},
		{"VECTOR", oracleColumnSpec{BaseType: "VECTOR"}, driver.CompareUnsupported, false, false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			strat, keyComp, ins, upd, reason := classifyOracleWriteColumn(tc.spec)
			if strat != tc.wantStrategy || keyComp != tc.wantKeyComp || ins != tc.wantIns || upd != tc.wantUpd || (reason != "") != tc.wantHasReason {
				t.Fatalf("got (%s, key=%v, ins=%v, upd=%v, reason=%q), want (%s, key=%v, ins=%v, upd=%v, hasReason=%v)",
					strat, keyComp, ins, upd, reason, tc.wantStrategy, tc.wantKeyComp, tc.wantIns, tc.wantUpd, tc.wantHasReason)
			}
		})
	}
}

// --- Scripted in-process sql/driver mock for testing write.go end-to-end ---

type scriptedOracleFixture struct {
	mu              sync.Mutex
	dbUniqueName    string
	conName         string
	conID           string
	serviceName     string
	sessionUser     string
	globalName      string
	globalNameErr   error
	ownerUserID     int64
	objectID        int64
	dataObjectID    int64
	tableReadOnly   string
	temporary       string
	columns         [][]sqldriver.Value
	defaultOnNull   [][]sqldriver.Value
	constraints     [][]sqldriver.Value
	indexes         [][]sqldriver.Value
	sessionPrivs    []string
	tabPrivs        []string
	colPrivs        [][]sqldriver.Value
	lockErr         error
	lockHook        func()
	execErr         error
	execAffected    int64
	commitErr       error
	commitHook      func()
	rollbackCount   int
	commitCount     int
	executedSQL     []string
	executedArgs    [][]any
	wireForCommit   *driver.TrackedConn
	writeOnCommit   bool
}

type scriptedWriteConnector struct {
	fix *scriptedOracleFixture
}

func (c *scriptedWriteConnector) Connect(context.Context) (sqldriver.Conn, error) {
	return &scriptedWriteDriverConn{fix: c.fix}, nil
}
func (c *scriptedWriteConnector) Driver() sqldriver.Driver { return nil }

type scriptedWriteDriverConn struct {
	fix *scriptedOracleFixture
}

func (c *scriptedWriteDriverConn) Prepare(string) (sqldriver.Stmt, error) {
	return nil, errors.New("unused")
}
func (c *scriptedWriteDriverConn) Close() error { return nil }
func (c *scriptedWriteDriverConn) Begin() (sqldriver.Tx, error) {
	return &scriptedWriteTx{fix: c.fix}, nil
}
func (c *scriptedWriteDriverConn) BeginTx(context.Context, sqldriver.TxOptions) (sqldriver.Tx, error) {
	return &scriptedWriteTx{fix: c.fix}, nil
}
func (c *scriptedWriteDriverConn) CheckNamedValue(*sqldriver.NamedValue) error { return nil }

func (c *scriptedWriteDriverConn) ExecContext(_ context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Result, error) {
	c.fix.mu.Lock()
	c.fix.executedSQL = append(c.fix.executedSQL, query)
	rawArgs := make([]any, len(args))
	for i, a := range args {
		rawArgs[i] = a.Value
	}
	c.fix.executedArgs = append(c.fix.executedArgs, rawArgs)
	lockErr := c.fix.lockErr
	lockHook := c.fix.lockHook
	execErr := c.fix.execErr
	affected := c.fix.execAffected
	c.fix.mu.Unlock()

	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "LOCK TABLE") {
		if lockHook != nil {
			lockHook()
		}
		if lockErr != nil {
			return nil, lockErr
		}
		return sqldriver.RowsAffected(0), nil
	}
	if execErr != nil {
		return nil, execErr
	}
	if affected == 0 {
		affected = 1
	}
	return sqldriver.RowsAffected(affected), nil
}

func (c *scriptedWriteDriverConn) QueryContext(_ context.Context, query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
	c.fix.mu.Lock()
	defer c.fix.mu.Unlock()
	u := strings.ToUpper(query)
	switch {
	case strings.Contains(u, "FROM SYS.DUAL") && strings.Contains(u, "DB_UNIQUE_NAME"):
		return &scriptedWriteRows{
			cols: []string{"DB_UNIQUE_NAME", "CON_NAME", "CON_ID", "SERVICE_NAME", "SESSION_USER"},
			rows: [][]sqldriver.Value{{c.fix.dbUniqueName, c.fix.conName, c.fix.conID, c.fix.serviceName, c.fix.sessionUser}},
		}, nil
	case strings.Contains(u, "FROM SYS.DUAL") && strings.Contains(u, "SESSION_USER"):
		return &scriptedWriteRows{
			cols: []string{"SESSION_USER"},
			rows: [][]sqldriver.Value{{c.fix.sessionUser}},
		}, nil
	case strings.Contains(u, "FROM SYS.GLOBAL_NAME"):
		if c.fix.globalNameErr != nil {
			return nil, c.fix.globalNameErr
		}
		return &scriptedWriteRows{
			cols: []string{"GLOBAL_NAME"},
			rows: [][]sqldriver.Value{{c.fix.globalName}},
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_USERS"):
		return &scriptedWriteRows{
			cols: []string{"USER_ID"},
			rows: [][]sqldriver.Value{{c.fix.ownerUserID}},
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_OBJECTS") && strings.Contains(u, "DATA_OBJECT_ID"):
		return &scriptedWriteRows{
			cols: []string{"OBJECT_ID", "DATA_OBJECT_ID", "READ_ONLY", "TEMPORARY"},
			rows: [][]sqldriver.Value{{c.fix.objectID, c.fix.dataObjectID, c.fix.tableReadOnly, c.fix.temporary}},
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "ALL_TAB_COMMENTS"):
		return &scriptedWriteRows{
			cols: []string{"OBJECT_ID", "TEMPORARY", "IOT_TYPE", "PARTITIONED", "COMMENTS"},
			rows: [][]sqldriver.Value{{c.fix.objectID, c.fix.temporary, nil, "NO", "Orders table"}},
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_TABLES") && strings.Contains(u, "READ_ONLY"):
		return &scriptedWriteRows{
			cols: []string{"READ_ONLY", "TEMPORARY"},
			rows: [][]sqldriver.Value{{c.fix.tableReadOnly, c.fix.temporary}},
		}, nil
	case strings.Contains(u, "DEFAULT_ON_NULL") && strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
		return &scriptedWriteRows{
			cols: []string{"COLUMN_NAME", "DEFAULT_ON_NULL"},
			rows: c.fix.defaultOnNull,
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_TAB_COLS"):
		return &scriptedWriteRows{
			cols: []string{"COLUMN_NAME", "DATA_TYPE", "DATA_TYPE_OWNER", "DATA_LENGTH", "DATA_PRECISION", "DATA_SCALE", "CHAR_LENGTH", "CHAR_USED", "NULLABLE", "COLUMN_ID", "DEFAULT_LENGTH", "VIRTUAL_COLUMN", "IDENTITY_COLUMN", "COLLATION", "COMMENTS", "GENERATION_TYPE"},
			rows: c.fix.columns,
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_CONSTRAINTS"):
		return &scriptedWriteRows{
			cols: []string{"CONSTRAINT_NAME", "CONSTRAINT_TYPE", "INDEX_NAME", "COLUMN_NAME"},
			rows: c.fix.constraints,
		}, nil
	case strings.Contains(u, "FROM SYS.ALL_INDEXES"):
		return &scriptedWriteRows{
			cols: []string{"INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "STATUS", "COLUMN_NAME", "IS_EXPR"},
			rows: c.fix.indexes,
		}, nil
	case strings.Contains(u, "FROM SYS.SESSION_PRIVS"):
		rows := make([][]sqldriver.Value, len(c.fix.sessionPrivs))
		for i, p := range c.fix.sessionPrivs {
			rows[i] = []sqldriver.Value{p}
		}
		return &scriptedWriteRows{cols: []string{"PRIVILEGE"}, rows: rows}, nil
	case strings.Contains(u, "FROM SYS.ALL_TAB_PRIVS"):
		rows := make([][]sqldriver.Value, len(c.fix.tabPrivs))
		for i, p := range c.fix.tabPrivs {
			rows[i] = []sqldriver.Value{p}
		}
		return &scriptedWriteRows{cols: []string{"PRIVILEGE"}, rows: rows}, nil
	case strings.Contains(u, "FROM SYS.ALL_COL_PRIVS"):
		return &scriptedWriteRows{
			cols: []string{"COLUMN_NAME", "PRIVILEGE"},
			rows: c.fix.colPrivs,
		}, nil
	default:
		return nil, errors.New("unexpected query in scriptedOracleFixture: " + query)
	}
}

type scriptedWriteTx struct {
	fix *scriptedOracleFixture
}

func (tx *scriptedWriteTx) Commit() error {
	tx.fix.mu.Lock()
	tx.fix.commitCount++
	hook := tx.fix.commitHook
	err := tx.fix.commitErr
	wire := tx.fix.wireForCommit
	writeBytes := tx.fix.writeOnCommit
	tx.fix.mu.Unlock()
	if writeBytes && wire != nil {
		_, _ = wire.Write([]byte("COMMIT"))
	}
	if hook != nil {
		hook()
	}
	return err
}

func (tx *scriptedWriteTx) Rollback() error {
	tx.fix.mu.Lock()
	tx.fix.rollbackCount++
	tx.fix.mu.Unlock()
	return nil
}

type scriptedWriteRows struct {
	cols []string
	rows [][]sqldriver.Value
	idx  int
}

func (r *scriptedWriteRows) Columns() []string { return r.cols }
func (r *scriptedWriteRows) Close() error      { return nil }
func (r *scriptedWriteRows) Next(dest []sqldriver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func newScriptedOracleConn(t *testing.T, fix *scriptedOracleFixture, readOnly bool) *Conn {
	t.Helper()
	db := sql.OpenDB(&scriptedWriteConnector{fix: fix})
	db.SetMaxOpenConns(1)
	sess, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("open scripted sql.Conn: %v", err)
	}
	clientPipe, serverPipe := net.Pipe()
	go func() {
		_, _ = io.Copy(io.Discard, serverPipe)
	}()
	tracked := driver.NewTrackedConn(clientPipe)
	fix.wireForCommit = tracked

	c := &Conn{
		active:   make(chan struct{}, 1),
		db:       db,
		session:  sess,
		route:    "FREEPDB1",
		readOnly: readOnly,
		identity: Identity{
			DatabaseUniqueName: fix.dbUniqueName,
			PDB:                fix.conName,
			ContainerID:        fix.conID,
			Service:            fix.serviceName,
			SessionUser:        fix.sessionUser,
			Schema:             fix.sessionUser,
		},
	}
	c.wire.Store(tracked)
	t.Cleanup(func() {
		_ = c.Close()
		_ = serverPipe.Close()
	})
	return c
}

func defaultScriptedOrdersFixture() *scriptedOracleFixture {
	return &scriptedOracleFixture{
		dbUniqueName:  "FREE",
		conName:       "FREEPDB1",
		conID:         "3",
		serviceName:   "freepdb1",
		sessionUser:   "HESPER_OWNER",
		globalName:    "FREEPDB1.LOCAL",
		ownerUserID:   108,
		objectID:      77801,
		dataObjectID:  77801,
		tableReadOnly: "NO",
		temporary:     "N",
		columns: [][]sqldriver.Value{
			{"ID", "NUMBER", nil, int64(22), int64(18), int64(0), nil, nil, "N", int64(1), int64(12), "NO", "YES", nil, "pk", "ALWAYS"},
			{"SEQ_NO", "NUMBER", nil, int64(22), int64(18), int64(0), nil, nil, "N", int64(2), int64(12), "NO", "YES", nil, "bydef", "BY DEFAULT"},
			{"TITLE", "VARCHAR2", nil, int64(400), nil, nil, int64(100), "C", "N", int64(3), nil, "NO", "NO", "USING_NLS_COMP", "", nil},
			{"AMOUNT", "NUMBER", nil, int64(22), int64(38), int64(10), nil, nil, "Y", int64(4), nil, "NO", "NO", nil, "", nil},
			{"CALC_TOTAL", "NUMBER", nil, int64(22), nil, nil, nil, nil, "Y", int64(5), nil, "YES", "NO", nil, "", nil},
			{"DOC_CLOB", "CLOB", nil, int64(4000), nil, nil, nil, nil, "Y", int64(6), nil, "NO", "NO", nil, "", nil},
		},
		defaultOnNull: [][]sqldriver.Value{
			{"ID", "NO"},
			{"SEQ_NO", "YES"},
			{"TITLE", "NO"},
			{"AMOUNT", "NO"},
			{"CALC_TOTAL", "NO"},
			{"DOC_CLOB", "NO"},
		},
		constraints: [][]sqldriver.Value{
			{"PK_ORDERS", "P", "PK_ORDERS", "ID"},
		},
		indexes: [][]sqldriver.Value{
			{"PK_ORDERS", "UNIQUE", "NORMAL", "VALID", "ID", int64(0)},
		},
	}
}

func TestOracleInspectWriteSchemaPrivilegesAndIdentity(t *testing.T) {
	ctx := t.Context()

	t.Run("owner writable table has 3-field identity, ALWAYS PK, BY DEFAULT ON NULL, virtual & CLOB RO", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.globalNameErr = &network.OracleError{ErrCode: 942, ErrMsg: "table or view does not exist"}
		c := newScriptedOracleConn(t, fix, false)

		ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema: %v", err)
		}
		if !ws.Editability.CanWrite || !ws.Editability.BatchTransactional || ws.Editability.RowIdentity != dto.RowIdentityPrimaryKey {
			t.Fatalf("unexpected editability: %+v", ws.Editability)
		}
		if ws.Identity == nil || ws.Identity.DatabaseOID == 0 || ws.Identity.SchemaOID != 108 || ws.Identity.RelationOID != 77801 {
			t.Fatalf("expected complete 3-field Oracle TableIdentity, got %+v", ws.Identity)
		}
		if !strings.Contains(ws.TableDefinition, "obj=77801|data_obj=77801") {
			t.Fatalf("expected OBJECT_ID & DATA_OBJECT_ID in TableDefinition, got %q", ws.TableDefinition)
		}

		// Verify buildOracleTableIdentity matches InspectWriteSchema.Identity 100%.
		id2, err := c.buildOracleTableIdentity(ctx, c.session, &oracleTableMeta{
			Owner: "HESPER_OWNER", Name: "ORDERS", ObjectID: 77801, IsOrdinaryTable: true,
		})
		if err != nil || id2 == nil || *id2 != *ws.Identity {
			t.Fatalf("buildOracleTableIdentity mismatch: id2=%+v ws=%+v err=%v", id2, ws.Identity, err)
		}

		colByName := make(map[string]driver.WriteColumn)
		for _, wc := range ws.Columns {
			colByName[wc.Detail.Name] = wc
		}
		// ID: GENERATED ALWAYS PK -> KeyComparable=true, Insertable=false, Updatable=false
		if idCol := colByName["ID"]; !idCol.KeyComparable || idCol.Detail.Insertable || idCol.Detail.Updatable || idCol.Detail.IdentityKind != "always" {
			t.Fatalf("unexpected ID column metadata: %+v", idCol)
		}
		// SEQ_NO: BY DEFAULT ON NULL -> identityKind=by_default_on_null, Insertable=true, Updatable=true
		if seqCol := colByName["SEQ_NO"]; !seqCol.Detail.Insertable || !seqCol.Detail.Updatable || seqCol.Detail.IdentityKind != "by_default_on_null" || !seqCol.Detail.HasDefault {
			t.Fatalf("unexpected SEQ_NO column metadata: %+v", seqCol)
		}
		// TITLE: editable string
		if titleCol := colByName["TITLE"]; !titleCol.Detail.Insertable || !titleCol.Detail.Updatable || titleCol.CompareStrategy != driver.CompareOracleString {
			t.Fatalf("unexpected TITLE column metadata: %+v", titleCol)
		}
		// CALC_TOTAL (virtual) and DOC_CLOB (CLOB): non-insertable, non-updatable, clear reason
		for _, roCol := range []string{"CALC_TOTAL", "DOC_CLOB"} {
			wc := colByName[roCol]
			if wc.Detail.Insertable || wc.Detail.Updatable || wc.Detail.ReadOnlyReason == "" {
				t.Fatalf("column %s should be non-editable with reason, got %+v", roCol, wc)
			}
		}

		// Simulate TRUNCATE TABLE changing DATA_OBJECT_ID -> TableDefinition changes!
		fix.dataObjectID = 77899
		wsAfterTrunc, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema after DATA_OBJECT_ID change: %v", err)
		}
		if wsAfterTrunc.TableDefinition == ws.TableDefinition {
			t.Fatalf("expected TableDefinition to change when DATA_OBJECT_ID changes")
		}
	})

	t.Run("non-owner reader without DML grants has CanWrite=false even when ReadOnly=false", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.sessionUser = "HESPER_QA"
		c := newScriptedOracleConn(t, fix, false)

		ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema: %v", err)
		}
		if ws.Editability.CanWrite {
			t.Fatalf("expected CanWrite=false for reader without DML grants, got %+v", ws.Editability)
		}
		for _, wc := range ws.Columns {
			if wc.Detail.Insertable || wc.Detail.Updatable {
				t.Fatalf("column %s should not be writable without privilege: %+v", wc.Detail.Name, wc.Detail)
			}
		}
	})

	t.Run("non-owner column-level UPDATE grant allows updating only granted column", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.sessionUser = "HESPER_LIMITED"
		fix.colPrivs = [][]sqldriver.Value{{"TITLE", "UPDATE"}}
		c := newScriptedOracleConn(t, fix, false)

		ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema: %v", err)
		}
		if !ws.Editability.CanWrite {
			t.Fatalf("expected CanWrite=true with column UPDATE grant, got %+v", ws.Editability)
		}
		if !slices.Contains(ws.Editability.Reasons, "no_delete_privilege") {
			t.Fatalf("expected no_delete_privilege reason when DELETE is not granted, got %+v", ws.Editability.Reasons)
		}
		if !strings.Contains(ws.TableDefinition, "|del=false") {
			t.Fatalf("expected del=false in TableDefinition, got %q", ws.TableDefinition)
		}
		colByName := make(map[string]driver.WriteColumn)
		for _, wc := range ws.Columns {
			colByName[wc.Detail.Name] = wc
		}
		if !colByName["TITLE"].Detail.Updatable || colByName["TITLE"].Detail.Insertable {
			t.Fatalf("TITLE should be Updatable=true, Insertable=false, got %+v", colByName["TITLE"].Detail)
		}
		if colByName["AMOUNT"].Detail.Updatable || colByName["AMOUNT"].Detail.Insertable {
			t.Fatalf("AMOUNT should be non-writable without grant, got %+v", colByName["AMOUNT"].Detail)
		}

		// Granting table DELETE removes no_delete_privilege and updates TableDefinition (invalidating old fingerprints).
		fix.tabPrivs = []string{"DELETE"}
		wsWithDel, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema with DELETE grant: %v", err)
		}
		if slices.Contains(wsWithDel.Editability.Reasons, "no_delete_privilege") || !strings.Contains(wsWithDel.TableDefinition, "|del=true") {
			t.Fatalf("expected DELETE grant reflected in editability & fingerprint, got reasons=%v def=%q", wsWithDel.Editability.Reasons, wsWithDel.TableDefinition)
		}
		if wsWithDel.TableDefinition == ws.TableDefinition {
			t.Fatalf("expected TableDefinition to change when DELETE privilege changes")
		}
	})

	t.Run("table READ_ONLY=YES or TEMPORARY=Y disables grid writes", func(t *testing.T) {
		fixRO := defaultScriptedOrdersFixture()
		fixRO.tableReadOnly = "YES"
		cRO := newScriptedOracleConn(t, fixRO, false)
		wsRO, err := cRO.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil || wsRO.Editability.CanWrite {
			t.Fatalf("expected READ_ONLY table CanWrite=false, got ws=%+v err=%v", wsRO.Editability, err)
		}

		fixTmp := defaultScriptedOrdersFixture()
		fixTmp.temporary = "Y"
		cTmp := newScriptedOracleConn(t, fixTmp, false)
		wsTmp, err := cTmp.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil || wsTmp.Editability.CanWrite || wsTmp.Editability.BatchTransactional {
			t.Fatalf("expected TEMPORARY table non-writable & non-batchTx, got ws=%+v err=%v", wsTmp.Editability, err)
		}
	})

	t.Run("incomparable RAW PK ignores UNUSABLE unique index and falls back only to VALID unique key", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.columns = [][]sqldriver.Value{
			{"RAW_ID", "RAW", nil, int64(16), nil, nil, nil, nil, "N", int64(1), nil, "NO", "NO", nil, "", nil},
			{"BAD_UNIQ", "VARCHAR2", nil, int64(40), nil, nil, int64(40), "C", "N", int64(2), nil, "NO", "NO", "USING_NLS_COMP", "", nil},
			{"GOOD_UNIQ", "NUMBER", nil, int64(22), int64(18), int64(0), nil, nil, "N", int64(3), nil, "NO", "NO", nil, "", nil},
		}
		fix.defaultOnNull = [][]sqldriver.Value{
			{"RAW_ID", "NO"}, {"BAD_UNIQ", "NO"}, {"GOOD_UNIQ", "NO"},
		}
		fix.constraints = [][]sqldriver.Value{
			{"PK_RAW", "P", "PK_RAW", "RAW_ID"},
		}
		// Only UNUSABLE unique index alongside RAW PK -> must degrade to RowIdentityNone!
		fix.indexes = [][]sqldriver.Value{
			{"PK_RAW", "UNIQUE", "NORMAL", "VALID", "RAW_ID", int64(0)},
			{"UX_BAD", "UNIQUE", "NORMAL", "UNUSABLE", "BAD_UNIQ", int64(0)},
		}
		c := newScriptedOracleConn(t, fix, false)
		wsNone, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema RAW PK + UNUSABLE unique index: %v", err)
		}
		if wsNone.Editability.RowIdentity != dto.RowIdentityNone || len(wsNone.Editability.KeyColumns) != 0 {
			t.Fatalf("UNUSABLE unique index must NOT be selected as stable key, got %+v", wsNone.Editability)
		}

		// Adding a VALID NOT NULL unique index on GOOD_UNIQ -> must pick GOOD_UNIQ, still ignoring UNUSABLE UX_BAD.
		fix.indexes = append(fix.indexes, []sqldriver.Value{"UX_GOOD", "UNIQUE", "NORMAL", "VALID", "GOOD_UNIQ", int64(0)})
		wsValid, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("InspectWriteSchema RAW PK + VALID unique index: %v", err)
		}
		if wsValid.Editability.RowIdentity != dto.RowIdentityUniqueNotNull || len(wsValid.Editability.KeyColumns) != 1 || wsValid.Editability.KeyColumns[0] != "GOOD_UNIQ" {
			t.Fatalf("expected fallback to VALID unique key GOOD_UNIQ, got %+v", wsValid.Editability)
		}
	})
}

func TestOracleBeginTableWriteLockExecAndCommitOutcomes(t *testing.T) {
	ctx := t.Context()

	t.Run("ReadOnly profile fails closed BEFORE LOCK TABLE", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, true)
		_, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		requireCode(t, err, dto.ErrReadOnlyDenied)
		if len(fix.executedSQL) != 0 {
			t.Fatalf("ReadOnly profile must not issue LOCK TABLE, got %v", fix.executedSQL)
		}
	})

	t.Run("ORA-00054 lock contention rolls back, releases active slot, and fails before DML", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.lockErr = &network.OracleError{ErrCode: 54, ErrMsg: "resource busy"}
		c := newScriptedOracleConn(t, fix, false)

		_, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		requireCode(t, err, dto.ErrConcurrencyConflict)
		if len(fix.executedSQL) != 1 || fix.executedSQL[0] != `LOCK TABLE "HESPER_OWNER"."ORDERS" IN ROW SHARE MODE NOWAIT` {
			t.Fatalf("unexpected lock SQL: %v", fix.executedSQL)
		}
		if fix.rollbackCount != 1 {
			t.Fatalf("expected cleanup rollback on ORA-00054, got %d", fix.rollbackCount)
		}
		// Active slot must be released so subsequent operations succeed.
		fix.lockErr = nil
		ws, err := c.InspectWriteSchema(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil || !ws.Editability.CanWrite {
			t.Fatalf("connection should remain usable after ORA-00054 rollback: ws=%+v err=%v", ws.Editability, err)
		}
	})

	t.Run("Exec converts OracleNumberParam to lossless oraTypes.Number and Commit succeeds", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		const exact38 = "12345678901234567890.123456789012345678"
		fact, err := tx.Exec(ctx, driver.BoundStatement{
			SQL:  `UPDATE "HESPER_OWNER"."ORDERS" SET "AMOUNT" = :1 WHERE "ID" = :2`,
			Args: []any{driver.OracleNumberParam(exact38), driver.OracleNumberParam("42")},
		})
		if err != nil || fact.AffectedRows != 1 {
			t.Fatalf("Exec: fact=%+v err=%v", fact, err)
		}
		// Verify arg 0 was encoded as exact oraTypes.Number wire bytes!
		lastArgs := fix.executedArgs[len(fix.executedArgs)-1]
		numArg, ok := lastArgs[0].(oraTypes.Number)
		if !ok {
			t.Fatalf("expected oraTypes.Number bind arg, got %T", lastArgs[0])
		}
		decoded, err := converters.NumberToString(numArg.Bytes())
		if err != nil || decoded != exact38 {
			t.Fatalf("encoded Oracle NUMBER round-trip = (%q, %v), want %q", decoded, err, exact38)
		}

		res := tx.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeCommitted || res.Err != nil {
			t.Fatalf("Commit: got %+v, want Committed", res)
		}
		// Repeat Commit must be rejected as NotCommitted.
		res2 := tx.Commit(ctx)
		if res2.Outcome != driver.CommitOutcomeNotCommitted || res2.Err == nil || res2.Err.Code != dto.ErrTxAborted {
			t.Fatalf("repeat Commit: got %+v, want NotCommitted + ErrTxAborted", res2)
		}
	})

	t.Run("Commit after WriteSent with EOF returns CommitOutcomeUnknown and aborts physical session", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.writeOnCommit = true
		fix.commitErr = io.EOF
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		res := tx.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeUnknown || res.Err == nil || res.Err.Code != dto.ErrCommitOutcomeUnknown || res.Err.RetrySafe {
			t.Fatalf("expected CommitOutcomeUnknown (RetrySafe=false), got %+v", res)
		}
		if !c.closed.Load() {
			t.Fatalf("expected physical session aborted on CommitOutcomeUnknown")
		}
	})

	t.Run("Commit after WriteSent with ORA-02091 returns CommitOutcomeNotCommitted", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		fix.writeOnCommit = true
		fix.commitErr = &network.OracleError{ErrCode: 2091, ErrMsg: "transaction rolled back"}
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		res := tx.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeNotCommitted || res.Err == nil || res.Err.Code != dto.ErrTxAborted {
			t.Fatalf("expected NotCommitted + ErrTxAborted for ORA-02091, got %+v", res)
		}
		if c.closed.Load() {
			t.Fatalf("definitive ORA-02091 rollback should not kill healthy physical session")
		}
	})

	t.Run("Commit with pre-canceled ctx rolls back without sending COMMIT", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		res := tx.Commit(canceledCtx)
		if res.Outcome != driver.CommitOutcomeNotCommitted || res.Err == nil || res.Err.Code != dto.ErrStatementCanceled {
			t.Fatalf("expected NotCommitted + ErrStatementCanceled, got %+v", res)
		}
		if fix.commitCount != 0 || fix.rollbackCount != 1 {
			t.Fatalf("expected 0 commits and 1 rollback, got commit=%d rollback=%d", fix.commitCount, fix.rollbackCount)
		}
	})

	t.Run("Commit returning nil right as ctx expires still reports Committed", func(t *testing.T) {
		fix := defaultScriptedOrdersFixture()
		commitCtx, cancelCommit := context.WithCancel(ctx)
		fix.writeOnCommit = true
		fix.commitHook = func() {
			cancelCommit()
		}
		c := newScriptedOracleConn(t, fix, false)

		tx, err := c.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		res := tx.Commit(commitCtx)
		if res.Outcome != driver.CommitOutcomeCommitted || res.Err != nil {
			t.Fatalf("expected Committed when driver confirmed nil before cancel race, got %+v", res)
		}
	})

	t.Run("closed-socket setup error, Rollback, and Commit always finish sql.Tx so Close never hangs", func(t *testing.T) {
		assertClosePrompt := func(t *testing.T, c *Conn, fix *scriptedOracleFixture) {
			t.Helper()
			if fix.rollbackCount == 0 {
				t.Fatalf("expected sql.Tx.Rollback() called to release database/sql conn pin even when wire was closed")
			}
			closedCh := make(chan error, 1)
			go func() { closedCh <- c.Close() }()
			select {
			case <-closedCh:
			case <-time.After(1 * time.Second):
				t.Fatal("c.Close() hung due to unfinished sql.Tx")
			}
		}

		// (a) BeginTableWrite setup fails after BeginTx when wire is already aborted.
		fixSetup := defaultScriptedOrdersFixture()
		cSetup := newScriptedOracleConn(t, fixSetup, false)
		fixSetup.lockHook = func() { cSetup.AbortInFlight() }
		fixSetup.lockErr = net.ErrClosed
		if _, err := cSetup.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false); err == nil {
			t.Fatal("expected BeginTableWrite setup error")
		}
		assertClosePrompt(t, cSetup, fixSetup)

		// (b) Rollback called after AbortInFlight() still finishes sql.Tx.
		fixRB := defaultScriptedOrdersFixture()
		cRB := newScriptedOracleConn(t, fixRB, false)
		txRB, err := cRB.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite (rb): %v", err)
		}
		t.Cleanup(func() { _ = txRB.Rollback(context.Background()) })
		cRB.AbortInFlight()
		if err := txRB.Rollback(ctx); err != nil {
			t.Fatalf("Rollback after closed wire: %v", err)
		}
		assertClosePrompt(t, cRB, fixRB)

		// (c) Commit called after AbortInFlight() returns NotCommitted and still finishes sql.Tx.
		fixCommit := defaultScriptedOrdersFixture()
		cCommit := newScriptedOracleConn(t, fixCommit, false)
		txCommit, err := cCommit.BeginTableWrite(ctx, driver.WriteTarget{Database: "FREEPDB1", Schema: "HESPER_OWNER", Table: "ORDERS"}, false)
		if err != nil {
			t.Fatalf("BeginTableWrite (commit): %v", err)
		}
		t.Cleanup(func() { _ = txCommit.Rollback(context.Background()) })
		cCommit.AbortInFlight()
		res := txCommit.Commit(ctx)
		if res.Outcome != driver.CommitOutcomeNotCommitted || res.Err == nil || res.Err.Code != dto.ErrSessionLost {
			t.Fatalf("expected NotCommitted + ErrSessionLost when closed before Commit, got %+v", res)
		}
		assertClosePrompt(t, cCommit, fixCommit)
	})
}
