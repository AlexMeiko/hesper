package oracle

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const oracleRollbackCleanupTimeout = 3 * time.Second

var (
	_ driver.TableWriteInspector = (*Conn)(nil)
	_ driver.TableWriteStarter   = (*Conn)(nil)
	_ driver.TableWriteTx        = (*oracleTableWriteTx)(nil)
)

// oraclePhysicalTarget captures the live durable server/PDB/owner/object identity
// verified on the active Oracle physical session.
type oraclePhysicalTarget struct {
	DBUniqueName  string
	ConName       string
	ConID         string
	ServiceName   string
	SessionUser   string
	GlobalName    string
	Owner         string
	OwnerUserID   uint32
	Table         string
	ObjectID      uint32
	DataObjectID  uint64
	TableReadOnly bool
	Temporary     bool
	CanDelete     bool
}

func nonZeroFNV32a(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	v := h.Sum32()
	if v == 0 {
		return 1
	}
	return v
}

func (t oraclePhysicalTarget) tableIdentity() *dto.TableIdentity {
	if t.ObjectID == 0 || t.OwnerUserID == 0 {
		return nil
	}
	dbOID := nonZeroFNV32a(fmt.Sprintf("oracle|%s|%s|%s|%s",
		strings.ToUpper(t.DBUniqueName),
		strings.ToUpper(t.ConName),
		strings.ToUpper(t.ServiceName),
		strings.ToUpper(t.GlobalName),
	))
	return &dto.TableIdentity{
		DatabaseOID: dbOID,
		SchemaOID:   t.OwnerUserID,
		RelationOID: t.ObjectID,
	}
}

func (t oraclePhysicalTarget) fingerprintDefinition() string {
	return fmt.Sprintf(
		"oracle|db=%s|con=%s|svc=%s|global=%s|user=%s|owner=%s(uid=%d)|table=%s|obj=%d|data_obj=%d|ro=%t|temp=%t|del=%t",
		t.DBUniqueName, t.ConName, t.ServiceName, t.GlobalName, t.SessionUser,
		t.Owner, t.OwnerUserID, t.Table, t.ObjectID, t.DataObjectID,
		t.TableReadOnly, t.Temporary, t.CanDelete,
	)
}

func isOracleOptionalDictDenied(err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	var dbErr *network.OracleError
	return errors.As(err, &dbErr) && (dbErr.ErrCode == 942 || dbErr.ErrCode == 1031)
}

// readOraclePhysicalTarget verifies live DB/PDB/service/user/owner/object identity
// directly on q (an active connection or transaction). It never requires DBA-only V$ views.
func (c *Conn) readOraclePhysicalTarget(
	ctx context.Context,
	q sqlQuerier,
	owner, table string,
	knownObjectID uint32,
	requireOrdinaryTable bool,
) (oraclePhysicalTarget, error) {
	pt := oraclePhysicalTarget{
		Owner: owner,
		Table: table,
	}

	var (
		dbUnique sql.NullString
		conName  sql.NullString
		conID    sql.NullString
		svcName  sql.NullString
		sessUser sql.NullString
	)
	const envSQL = `SELECT SYS_CONTEXT('USERENV', 'DB_UNIQUE_NAME'),
			SYS_CONTEXT('USERENV', 'CON_NAME'),
			SYS_CONTEXT('USERENV', 'CON_ID'),
			SYS_CONTEXT('USERENV', 'SERVICE_NAME'),
			SYS_CONTEXT('USERENV', 'SESSION_USER')
		FROM SYS.DUAL`
	if err := q.QueryRowContext(ctx, envSQL).Scan(&dbUnique, &conName, &conID, &svcName, &sessUser); err != nil {
		return oraclePhysicalTarget{}, err
	}
	pt.DBUniqueName = strings.TrimSpace(dbUnique.String)
	pt.ConName = strings.TrimSpace(conName.String)
	pt.ConID = strings.TrimSpace(conID.String)
	pt.ServiceName = strings.TrimSpace(svcName.String)
	pt.SessionUser = strings.TrimSpace(sessUser.String)
	if pt.DBUniqueName == "" || pt.ConName == "" || pt.ServiceName == "" || pt.SessionUser == "" ||
		strings.EqualFold(pt.SessionUser, "SYS") {
		return oraclePhysicalTarget{}, dto.NewAppError(dto.ErrUnsupported, "无法核实 Oracle 业务库物理身份，已拒绝操作", "")
	}
	if err := validateOracleContainer(pt.ConID, pt.ConName); err != nil {
		return oraclePhysicalTarget{}, err
	}

	var globalName sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT global_name FROM SYS.GLOBAL_NAME`).Scan(&globalName); err != nil {
		if !isOracleOptionalDictDenied(err) {
			return oraclePhysicalTarget{}, err
		}
	} else {
		pt.GlobalName = strings.TrimSpace(globalName.String)
	}

	var userID sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT user_id FROM SYS.ALL_USERS WHERE username = :1`, owner).Scan(&userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return oraclePhysicalTarget{}, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("Oracle Schema %q 不存在或当前账号不可见", owner), "")
		}
		return oraclePhysicalTarget{}, err
	}
	if userID.Valid && userID.Int64 > 0 && userID.Int64 <= math.MaxUint32 {
		pt.OwnerUserID = uint32(userID.Int64)
	} else {
		pt.OwnerUserID = nonZeroFNV32a("oracle-owner|" + owner)
	}

	// For verified non-base-table targets (views and materialized views), trust the
	// object_id already read in the same transaction instead of querying ALL_TABLES
	// (a materialized view's container TABLE row carries a different OBJECT_ID).
	if !requireOrdinaryTable && knownObjectID > 0 {
		pt.ObjectID = knownObjectID
		pt.TableReadOnly = true
		return pt, nil
	}

	var (
		objID     sql.NullInt64
		dataObjID sql.NullInt64
		readOnly  sql.NullString
		temporary sql.NullString
	)
	const objSQL = `SELECT o.object_id, NVL(o.data_object_id, 0), NVL(t.read_only, 'NO'), NVL(t.temporary, 'N')
		FROM SYS.ALL_TABLES t
		JOIN SYS.ALL_OBJECTS o
		  ON o.owner = t.owner
		 AND o.object_name = t.table_name
		 AND o.object_type = 'TABLE'
		 AND o.subobject_name IS NULL
		WHERE t.owner = :1
		  AND t.table_name = :2`
	err := q.QueryRowContext(ctx, objSQL, owner, table).Scan(&objID, &dataObjID, &readOnly, &temporary)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) && !requireOrdinaryTable && knownObjectID > 0 {
			pt.ObjectID = knownObjectID
			pt.TableReadOnly = true
			return pt, nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return oraclePhysicalTarget{}, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %q.%q 不存在或当前账号无权查看", owner, table), "")
		}
		return oraclePhysicalTarget{}, err
	}
	if !objID.Valid || objID.Int64 <= 0 || objID.Int64 > math.MaxUint32 {
		return oraclePhysicalTarget{}, dto.NewAppError(dto.ErrSchemaChanged, "无法核实 Oracle 目标表的物理 OBJECT_ID", "")
	}
	pt.ObjectID = uint32(objID.Int64)
	if dataObjID.Valid && dataObjID.Int64 > 0 {
		pt.DataObjectID = uint64(dataObjID.Int64)
	}
	pt.TableReadOnly = strings.EqualFold(strings.TrimSpace(readOnly.String), "YES")
	pt.Temporary = strings.EqualFold(strings.TrimSpace(temporary.String), "Y")
	if knownObjectID > 0 && pt.ObjectID != knownObjectID {
		return oraclePhysicalTarget{}, dto.NewAppError(
			dto.ErrSchemaChanged,
			fmt.Sprintf("目标表 %q.%q 的物理 OBJECT_ID 在读取期间发生变化 (%d -> %d)", owner, table, knownObjectID, pt.ObjectID),
			"",
		)
	}
	return pt, nil
}

// buildOracleTableIdentity builds the complete 3-field dto.TableIdentity for BrowseTableAtomic,
// matching InspectWriteSchema.Identity identically.
func (c *Conn) buildOracleTableIdentity(ctx context.Context, q sqlQuerier, meta *oracleTableMeta) (*dto.TableIdentity, error) {
	if meta == nil || meta.Owner == "" || meta.Name == "" {
		return nil, nil
	}
	pt, err := c.readOraclePhysicalTarget(ctx, q, meta.Owner, meta.Name, meta.ObjectID, meta.IsOrdinaryTable)
	if err != nil {
		return nil, err
	}
	return pt.tableIdentity(), nil
}

type oracleWritePrivileges struct {
	TableInsert bool
	TableUpdate bool
	TableDelete bool
	ColInsert   map[string]bool
	ColUpdate   map[string]bool
}

func (p oracleWritePrivileges) hasAnyDML() bool {
	return p.TableInsert || p.TableUpdate || p.TableDelete || len(p.ColInsert) > 0 || len(p.ColUpdate) > 0
}

func (p oracleWritePrivileges) canInsertCol(col string) bool {
	return p.TableInsert || p.ColInsert[col]
}

func (p oracleWritePrivileges) canUpdateCol(col string) bool {
	return p.TableUpdate || p.ColUpdate[col]
}

// readOracleWritePrivileges inspects effective INSERT/UPDATE/DELETE privileges for sessionUser
// on owner.table across ownership, SESSION_PRIVS, ALL_TAB_PRIVS (user/PUBLIC/enabled roles),
// and ALL_COL_PRIVS.
func (c *Conn) readOracleWritePrivileges(
	ctx context.Context,
	q sqlQuerier,
	sessionUser, owner, table string,
) (oracleWritePrivileges, error) {
	if owner == sessionUser {
		return oracleWritePrivileges{
			TableInsert: true,
			TableUpdate: true,
			TableDelete: true,
		}, nil
	}

	privs := oracleWritePrivileges{
		ColInsert: make(map[string]bool),
		ColUpdate: make(map[string]bool),
	}

	// 1. System ANY TABLE privileges (e.g. delegated app service accounts).
	sysRows, err := q.QueryContext(ctx, `SELECT privilege FROM SYS.SESSION_PRIVS
		WHERE privilege IN ('INSERT ANY TABLE', 'UPDATE ANY TABLE', 'DELETE ANY TABLE')`)
	if err != nil {
		return oracleWritePrivileges{}, err
	}
	for sysRows.Next() {
		var p string
		if scanErr := sysRows.Scan(&p); scanErr != nil {
			_ = sysRows.Close()
			return oracleWritePrivileges{}, scanErr
		}
		switch strings.ToUpper(strings.TrimSpace(p)) {
		case "INSERT ANY TABLE":
			privs.TableInsert = true
		case "UPDATE ANY TABLE":
			privs.TableUpdate = true
		case "DELETE ANY TABLE":
			privs.TableDelete = true
		}
	}
	if err := sysRows.Err(); err != nil {
		_ = sysRows.Close()
		return oracleWritePrivileges{}, err
	}
	if err := sysRows.Close(); err != nil {
		return oracleWritePrivileges{}, err
	}

	if privs.TableInsert && privs.TableUpdate && privs.TableDelete {
		return privs, nil
	}

	// 2. Table-level privileges granted to sessionUser, PUBLIC, or currently enabled roles.
	const tabPrivSQL = `SELECT DISTINCT privilege
		FROM SYS.ALL_TAB_PRIVS
		WHERE table_schema = :1
		  AND table_name = :2
		  AND privilege IN ('INSERT', 'UPDATE', 'DELETE')
		  AND (grantee = :3
		       OR grantee = 'PUBLIC'
		       OR grantee IN (SELECT role FROM SYS.SESSION_ROLES))`
	tabRows, err := q.QueryContext(ctx, tabPrivSQL, owner, table, sessionUser)
	if err != nil {
		return oracleWritePrivileges{}, err
	}
	for tabRows.Next() {
		var p string
		if scanErr := tabRows.Scan(&p); scanErr != nil {
			_ = tabRows.Close()
			return oracleWritePrivileges{}, scanErr
		}
		switch strings.ToUpper(strings.TrimSpace(p)) {
		case "INSERT":
			privs.TableInsert = true
		case "UPDATE":
			privs.TableUpdate = true
		case "DELETE":
			privs.TableDelete = true
		}
	}
	if err := tabRows.Err(); err != nil {
		_ = tabRows.Close()
		return oracleWritePrivileges{}, err
	}
	if err := tabRows.Close(); err != nil {
		return oracleWritePrivileges{}, err
	}

	if privs.TableInsert && privs.TableUpdate {
		return privs, nil
	}

	// 3. Column-level INSERT / UPDATE grants when table-level grant is absent.
	const colPrivSQL = `SELECT column_name, privilege
		FROM SYS.ALL_COL_PRIVS
		WHERE table_schema = :1
		  AND table_name = :2
		  AND privilege IN ('INSERT', 'UPDATE')
		  AND (grantee = :3
		       OR grantee = 'PUBLIC'
		       OR grantee IN (SELECT role FROM SYS.SESSION_ROLES))`
	colRows, err := q.QueryContext(ctx, colPrivSQL, owner, table, sessionUser)
	if err != nil {
		return oracleWritePrivileges{}, err
	}
	for colRows.Next() {
		var colName, p string
		if scanErr := colRows.Scan(&colName, &p); scanErr != nil {
			_ = colRows.Close()
			return oracleWritePrivileges{}, scanErr
		}
		switch strings.ToUpper(strings.TrimSpace(p)) {
		case "INSERT":
			privs.ColInsert[colName] = true
		case "UPDATE":
			privs.ColUpdate[colName] = true
		}
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return oracleWritePrivileges{}, err
	}
	if err := colRows.Close(); err != nil {
		return oracleWritePrivileges{}, err
	}

	return privs, nil
}

// readOracleDefaultOnNull reads DEFAULT_ON_NULL flags from SYS.ALL_TAB_COLS for all visible columns.
func (c *Conn) readOracleDefaultOnNull(ctx context.Context, q sqlQuerier, owner, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT column_name, NVL(default_on_null, 'NO')
		FROM SYS.ALL_TAB_COLS
		WHERE owner = :1
		  AND table_name = :2
		  AND hidden_column = 'NO'`, owner, table)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool)
	for rows.Next() {
		var colName, flag string
		if scanErr := rows.Scan(&colName, &flag); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if strings.EqualFold(strings.TrimSpace(flag), "YES") {
			out[colName] = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func classifyOracleWriteColumn(spec oracleColumnSpec) (
	strategy driver.CompareStrategy,
	keyComparable bool,
	insertable bool,
	updatable bool,
	readOnlyReason string,
) {
	if spec.Virtual {
		return driver.CompareUnsupported, false, false, false, "虚拟列由 Oracle 自动计算，不可手动写入"
	}
	if spec.DataTypeOwner != "" {
		return driver.CompareUnsupported, false, false, false, "Oracle 自定义对象/扩展类型列暂不支持网格行内编辑"
	}

	upper := strings.ToUpper(strings.TrimSpace(spec.BaseType))
	switch {
	case upper == "NUMBER" || upper == "FLOAT":
		strategy, keyComparable, insertable, updatable = driver.CompareOracleNumber, true, true, true
	case upper == "VARCHAR2" || upper == "NVARCHAR2":
		strategy, keyComparable, insertable, updatable = driver.CompareOracleString, true, true, true
	case upper == "CHAR" || upper == "NCHAR":
		strategy, keyComparable, insertable, updatable = driver.CompareOracleChar, true, true, true
	case upper == "DATE":
		strategy, keyComparable, insertable, updatable = driver.CompareOracleDate, true, true, true
	case strings.HasPrefix(upper, "TIMESTAMP"):
		switch {
		case strings.Contains(upper, "WITH LOCAL TIME ZONE"):
			strategy, keyComparable, insertable, updatable = driver.CompareOracleTimestampLTZ, true, true, true
		case strings.Contains(upper, "WITH TIME ZONE"):
			strategy, keyComparable, insertable, updatable = driver.CompareOracleTimestampTZ, false, true, true
		default:
			strategy, keyComparable, insertable, updatable = driver.CompareOracleTimestamp, true, true, true
		}
	case upper == "BOOLEAN":
		strategy, keyComparable, insertable, updatable = driver.CompareOracleBool, true, true, true
	case upper == "BINARY_FLOAT" || upper == "BINARY_DOUBLE":
		return driver.CompareUnsupported, false, false, false, "Oracle 二进制浮点列 (BINARY_FLOAT/BINARY_DOUBLE) 暂不支持网格行内编辑"
	case upper == "RAW":
		return driver.CompareUnsupported, false, false, false, "Oracle 二进制 RAW 列暂不支持网格行内编辑"
	case upper == "ROWID" || upper == "UROWID":
		return driver.CompareUnsupported, false, false, false, "Oracle ROWID/UROWID 列暂不支持网格行内编辑"
	case strings.HasPrefix(upper, "INTERVAL "):
		return driver.CompareUnsupported, false, false, false, "Oracle INTERVAL 列暂不支持网格行内编辑"
	case upper == "CLOB" || upper == "NCLOB" || upper == "BLOB" || upper == "BFILE" ||
		upper == "LONG" || upper == "LONG RAW" || upper == "XMLTYPE" ||
		upper == "JSON" || upper == "VECTOR" || upper == "ANYDATA" || upper == "REF":
		return driver.CompareUnsupported, false, false, false, fmt.Sprintf("Oracle %s 列暂不支持网格行内编辑", upper)
	default:
		return driver.CompareUnsupported, false, false, false, fmt.Sprintf("Oracle %s 类型暂不支持网格行内编辑", spec.BaseType)
	}

	if strings.EqualFold(spec.Detail.IdentityKind, "always") {
		insertable = false
		updatable = false
		readOnlyReason = "GENERATED ALWAYS AS IDENTITY 列由 Oracle 自动生成，不可手动写入"
	}
	return strategy, keyComparable, insertable, updatable, readOnlyReason
}

func isOracleCollationDeterministic(collation string) bool {
	upper := strings.ToUpper(strings.TrimSpace(collation))
	return upper == "" || upper == "USING_NLS_COMP" || upper == "BINARY"
}

func allOracleWriteColsKeyComparable(cols []string, colMap map[string]driver.WriteColumn) bool {
	if len(cols) == 0 {
		return false
	}
	for _, name := range cols {
		wc, ok := colMap[name]
		if !ok || !wc.KeyComparable || wc.Detail.Nullable {
			return false
		}
	}
	return true
}

// applyOracleWriteEditability evaluates authoritative Oracle table and column editability
// (connection read-only mode, ordinary/non-temp/writable table flags, DEFAULT_ON_NULL,
// user/role/PUBLIC DML privileges, column type/identity/virtual rules, and key comparability),
// updating meta.Editability and meta.Columns in place.
func (c *Conn) applyOracleWriteEditability(
	ctx context.Context,
	q sqlQuerier,
	meta *oracleTableMeta,
	clientReadOnly bool,
) error {
	_, _, err := c.evaluateOracleWriteSchema(ctx, q, meta, clientReadOnly, false)
	return err
}

func (c *Conn) evaluateOracleWriteSchema(
	ctx context.Context,
	q sqlQuerier,
	meta *oracleTableMeta,
	clientReadOnly bool,
	needPhysicalTarget bool,
) ([]driver.WriteColumn, oraclePhysicalTarget, error) {
	effectiveRO := clientReadOnly || c.readOnly

	if !meta.IsOrdinaryTable {
		edit := dto.TableEditability{
			CanWrite:           false,
			RowIdentity:        dto.RowIdentityNone,
			BatchTransactional: false,
			StorageEngine:      meta.Engine,
			Reasons:            []string{"non_base_table"},
		}
		if effectiveRO {
			edit.Reasons = append(edit.Reasons, "read_only_connection")
		}
		writeCols := make([]driver.WriteColumn, len(meta.Columns))
		for i := range meta.Columns {
			meta.Columns[i].Detail.Insertable = false
			meta.Columns[i].Detail.Updatable = false
			meta.Columns[i].Detail.ReadOnlyReason = "当前对象不是普通本地表，不支持网格写入"
			writeCols[i] = driver.WriteColumn{
				Detail:          meta.Columns[i].Detail,
				NativeType:      meta.Columns[i].BaseType,
				Collation:       meta.Columns[i].Detail.Collation,
				Deterministic:   isOracleCollationDeterministic(meta.Columns[i].Detail.Collation),
				CompareStrategy: driver.CompareUnsupported,
				KeyComparable:   false,
			}
		}
		meta.Editability = edit
		var pt oraclePhysicalTarget
		if needPhysicalTarget {
			var ptErr error
			pt, ptErr = c.readOraclePhysicalTarget(ctx, q, meta.Owner, meta.Name, meta.ObjectID, false)
			if ptErr != nil {
				return nil, oraclePhysicalTarget{}, ptErr
			}
		}
		return writeCols, pt, nil
	}

	var (
		pt            oraclePhysicalTarget
		tableReadOnly bool
		temporary     bool
		sessionUser   string
	)
	if needPhysicalTarget {
		var err error
		pt, err = c.readOraclePhysicalTarget(ctx, q, meta.Owner, meta.Name, meta.ObjectID, true)
		if err != nil {
			return nil, oraclePhysicalTarget{}, err
		}
		tableReadOnly = pt.TableReadOnly
		temporary = pt.Temporary
		sessionUser = pt.SessionUser
	} else {
		var roFlag, tmpFlag sql.NullString
		err := q.QueryRowContext(ctx,
			`SELECT NVL(read_only, 'NO'), NVL(temporary, 'N') FROM SYS.ALL_TABLES WHERE owner = :1 AND table_name = :2`,
			meta.Owner, meta.Name).Scan(&roFlag, &tmpFlag)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, oraclePhysicalTarget{}, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %q.%q 不存在或当前账号无权查看", meta.Owner, meta.Name), "")
			}
			return nil, oraclePhysicalTarget{}, err
		}
		tableReadOnly = strings.EqualFold(strings.TrimSpace(roFlag.String), "YES")
		temporary = strings.EqualFold(strings.TrimSpace(tmpFlag.String), "Y")
		sessionUser = c.Identity().SessionUser
		if sessionUser == "" {
			var liveUser sql.NullString
			if uErr := q.QueryRowContext(ctx, `SELECT SYS_CONTEXT('USERENV', 'SESSION_USER') FROM SYS.DUAL`).Scan(&liveUser); uErr != nil {
				return nil, oraclePhysicalTarget{}, uErr
			}
			sessionUser = strings.TrimSpace(liveUser.String)
		}
	}

	defaultOnNullMap, err := c.readOracleDefaultOnNull(ctx, q, meta.Owner, meta.Name)
	if err != nil {
		return nil, oraclePhysicalTarget{}, err
	}

	var privs oracleWritePrivileges
	if !effectiveRO && !tableReadOnly && !temporary {
		privs, err = c.readOracleWritePrivileges(ctx, q, sessionUser, meta.Owner, meta.Name)
		if err != nil {
			return nil, oraclePhysicalTarget{}, err
		}
	}

	canWrite := !effectiveRO && !tableReadOnly && !temporary && privs.hasAnyDML()
	batchTx := !temporary
	pt.CanDelete = canWrite && privs.TableDelete

	var reasons []string
	if effectiveRO {
		reasons = append(reasons, "read_only_connection")
	}
	if tableReadOnly {
		reasons = append(reasons, "table_read_only")
	}
	if temporary {
		reasons = append(reasons, "temporary_table")
	}
	if !effectiveRO && !tableReadOnly && !temporary && !privs.hasAnyDML() {
		reasons = append(reasons, "no_write_privilege")
	} else if !effectiveRO && !tableReadOnly && !temporary && privs.hasAnyDML() && !privs.TableDelete {
		reasons = append(reasons, "no_delete_privilege")
	}

	writeCols := make([]driver.WriteColumn, len(meta.Columns))
	colByName := make(map[string]driver.WriteColumn, len(meta.Columns))

	for i := range meta.Columns {
		spec := &meta.Columns[i]
		isDefOnNull := defaultOnNullMap[spec.Detail.Name]
		if isDefOnNull {
			spec.Detail.HasDefault = true
			if spec.Detail.IdentityKind == "by_default" {
				spec.Detail.IdentityKind = "by_default_on_null"
			}
		}
		if spec.Detail.IdentityKind != "" {
			spec.Detail.HasDefault = true
		}

		strategy, keyComparable, typeIns, typeUpd, typeReason := classifyOracleWriteColumn(*spec)

		var insertable, updatable bool
		var roReason string

		switch {
		case !typeIns && !typeUpd:
			insertable = false
			updatable = false
			roReason = typeReason
		case effectiveRO:
			insertable = false
			updatable = false
			roReason = oracleClientReadOnlyNote
		case tableReadOnly:
			insertable = false
			updatable = false
			roReason = "目标 Oracle 表处于 READ ONLY 状态，不可写入"
		case temporary:
			insertable = false
			updatable = false
			roReason = "Oracle 全局临时表暂不支持网格写入"
		case !privs.hasAnyDML():
			insertable = false
			updatable = false
			roReason = "当前 Oracle 账号缺少该表的写入权限 (INSERT/UPDATE/DELETE)"
		default:
			insertable = typeIns && privs.canInsertCol(spec.Detail.Name)
			updatable = typeUpd && privs.canUpdateCol(spec.Detail.Name)
			if !insertable && !updatable {
				roReason = "当前 Oracle 账号缺少该列的写入权限"
			} else if !insertable {
				roReason = "当前 Oracle 账号缺少该列的 INSERT 权限"
			} else if !updatable {
				roReason = "当前 Oracle 账号缺少该列的 UPDATE 权限"
			}
		}

		spec.Detail.Insertable = insertable
		spec.Detail.Updatable = updatable
		spec.Detail.ReadOnlyReason = roReason

		genMarker := ""
		if isDefOnNull {
			genMarker = "default_on_null"
		}
		if spec.Virtual {
			genMarker = "virtual"
		}

		wc := driver.WriteColumn{
			Detail:               spec.Detail,
			NativeType:           strings.ToUpper(strings.TrimSpace(spec.BaseType)),
			Collation:            spec.Detail.Collation,
			Deterministic:        isOracleCollationDeterministic(spec.Detail.Collation),
			GenerationExpression: genMarker,
			CompareStrategy:      strategy,
			KeyComparable:        keyComparable,
		}
		writeCols[i] = wc
		colByName[spec.Detail.Name] = wc
	}

	// Verify RowIdentity & KeyColumns strictly against KeyComparable & NOT NULL.
	rowIdentity := meta.Editability.RowIdentity
	keyCols := append([]string(nil), meta.Editability.KeyColumns...)
	if rowIdentity != dto.RowIdentityNone && !allOracleWriteColsKeyComparable(keyCols, colByName) {
		// Previous key (e.g. RAW or BINARY_DOUBLE PK) is not comparable for grid writes;
		// pick the first validated unique candidate (ENABLED/VALIDATED UNIQUE constraint or
		// VALID non-expression unique index, pre-sorted shortest-first then by name in catalog.go)
		// whose columns are all NOT NULL and KeyComparable.
		rowIdentity = dto.RowIdentityNone
		keyCols = nil
		for _, candCols := range meta.ValidUniqueKeys {
			if allOracleWriteColsKeyComparable(candCols, colByName) {
				rowIdentity = dto.RowIdentityUniqueNotNull
				keyCols = append([]string(nil), candCols...)
				break
			}
		}
		if rowIdentity == dto.RowIdentityNone {
			hasPK := false
			for _, spec := range meta.Columns {
				if spec.Detail.IsPrimaryKey {
					hasPK = true
					break
				}
			}
			if hasPK {
				reasons = append(reasons, "primary_key_not_comparable")
			} else {
				reasons = append(reasons, "no_stable_unique_key")
			}
		}
	} else if rowIdentity == dto.RowIdentityNone {
		hasPK := false
		for _, spec := range meta.Columns {
			if spec.Detail.IsPrimaryKey {
				hasPK = true
				break
			}
		}
		if hasPK {
			reasons = append(reasons, "primary_key_not_comparable")
		} else {
			reasons = append(reasons, "no_stable_unique_key")
		}
	}

	meta.Editability = dto.TableEditability{
		CanWrite:           canWrite,
		RowIdentity:        rowIdentity,
		KeyColumns:         keyCols,
		BatchTransactional: batchTx,
		StorageEngine:      meta.Engine,
		Reasons:            reasons,
	}
	return writeCols, pt, nil
}

func (c *Conn) inspectWriteSchemaWith(
	ctx context.Context,
	q sqlQuerier,
	target driver.WriteTarget,
	clientReadOnly bool,
) (driver.WriteSchema, error) {
	if err := c.checkRoute(target.Database); err != nil {
		return driver.WriteSchema{}, err
	}
	if strings.TrimSpace(target.Table) == "" {
		return driver.WriteSchema{}, dto.NewAppError(dto.ErrInvalidArgument, "表名不能为空", "")
	}
	owner := target.Schema
	if owner == "" {
		owner = c.currentSchema()
	}

	meta, err := c.loadTableMeta(ctx, q, owner, target.Table, clientReadOnly, true)
	if err != nil {
		return driver.WriteSchema{}, err
	}
	writeCols, pt, err := c.evaluateOracleWriteSchema(ctx, q, meta, clientReadOnly, true)
	if err != nil {
		return driver.WriteSchema{}, err
	}

	return driver.WriteSchema{
		Dialect:         dto.EngineOracle,
		Database:        c.route,
		Schema:          meta.Owner,
		Table:           meta.Name,
		Identity:        pt.tableIdentity(),
		StorageEngine:   meta.Engine,
		TableDefinition: pt.fingerprintDefinition(),
		Editability:     meta.Editability,
		Columns:         writeCols,
	}, nil
}

// InspectWriteSchema implements driver.TableWriteInspector for PreviewGridChanges.
func (c *Conn) InspectWriteSchema(
	ctx context.Context,
	target driver.WriteTarget,
	clientReadOnly bool,
) (driver.WriteSchema, error) {
	var ws driver.WriteSchema
	err := c.use(ctx, func(ctx context.Context) error {
		var err error
		ws, err = c.inspectWriteSchemaWith(ctx, c.session, target, clientReadOnly)
		return err
	})
	return ws, err
}

// BeginTableWrite implements driver.TableWriteStarter.
// It fails closed on read-only sessions, opens an explicit Oracle transaction, acquires
// LOCK TABLE "OWNER"."TABLE" IN ROW SHARE MODE NOWAIT to block concurrent DDL/rebuilds
// (failing with ErrConcurrencyConflict on ORA-00054 before any DML is dispatched),
// and inspects the authoritative physical identity and WriteSchema inside the locked transaction.
func (c *Conn) BeginTableWrite(
	ctx context.Context,
	target driver.WriteTarget,
	clientReadOnly bool,
) (driver.TableWriteTx, error) {
	if err := c.checkRoute(target.Database); err != nil {
		return nil, err
	}
	if strings.TrimSpace(target.Table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "表名不能为空", "")
	}
	if clientReadOnly || c.readOnly {
		return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读保护模式，已拒绝开启 Oracle 写入事务", "read_only_connection")
	}

	owner := target.Schema
	if owner == "" {
		owner = c.currentSchema()
	}
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		return nil, err
	}
	qTable, err := quoteOracleIdent(target.Table)
	if err != nil {
		return nil, err
	}

	select {
	case c.active <- struct{}{}:
	case <-ctx.Done():
		return nil, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(ctx.Err())
	}
	if c.closed.Load() {
		<-c.active
		return nil, classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		<-c.active
		return nil, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(err)
	}

	physicalCtx := context.WithoutCancel(ctx)
	var (
		tx *sql.Tx
		ws driver.WriteSchema
	)

	setupErr := c.withInterrupt(ctx, func() error {
		var beginErr error
		tx, beginErr = c.session.BeginTx(physicalCtx, nil)
		if beginErr != nil {
			return beginErr
		}

		// Acquire a TM ROW SHARE table lock NOWAIT before reading structure and physical identity.
		// ROW SHARE allows concurrent OLTP DML while blocking concurrent ALTER/DROP/TRUNCATE DDL;
		// if concurrent DDL already holds an exclusive lock, Oracle raises ORA-00054 immediately.
		lockSQL := "LOCK TABLE " + qOwner + "." + qTable + " IN ROW SHARE MODE NOWAIT"
		c.ResetWireTracker()
		if _, lockErr := tx.ExecContext(physicalCtx, lockSQL); lockErr != nil {
			return lockErr
		}

		var inspErr error
		ws, inspErr = c.inspectWriteSchemaWith(physicalCtx, tx, driver.WriteTarget{
			Database: target.Database,
			Schema:   owner,
			Table:    target.Table,
		}, clientReadOnly)
		return inspErr
	})

	if setupErr != nil {
		appErr := classify(setupErr, false)
		if tx != nil {
			if !c.closed.Load() {
				rbCtx, rbCancel := context.WithTimeout(context.Background(), oracleRollbackCleanupTimeout)
				rbErr := c.withInterrupt(rbCtx, func() error { return tx.Rollback() })
				rbCancel()
				if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
					c.AbortInFlight()
				}
			} else {
				// Always finish the sql.Tx even when the wire is already closed so
				// database/sql releases its internal conn pin and sql.Conn.Close() never hangs.
				_ = tx.Rollback()
			}
		}
		if ctx.Err() != nil || appErr.Code == dto.ErrSessionLost {
			c.AbortInFlight()
		}
		<-c.active
		if c.closed.Load() && appErr.Code != dto.ErrSessionLost && appErr.Code != dto.ErrStatementCanceled && ctx.Err() != nil {
			return nil, classify(ctx.Err(), false)
		}
		return nil, appErr
	}

	return &oracleTableWriteTx{
		conn:   c,
		tx:     tx,
		schema: ws,
	}, nil
}

// oracleTableWriteTx owns the active Oracle write transaction and holds c.active
// until Commit or Rollback finishes.
type oracleTableWriteTx struct {
	conn            *Conn
	tx              *sql.Tx
	schema          driver.WriteSchema
	done            bool
	commitAttempted bool
	releaseOnce     sync.Once
}

func (t *oracleTableWriteTx) releaseActive() {
	t.releaseOnce.Do(func() {
		<-t.conn.active
	})
}

func (t *oracleTableWriteTx) Schema() driver.WriteSchema {
	return t.schema
}

func convertOracleWriteArgs(args []any) ([]any, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]any, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case driver.OracleNumberParam:
			num, err := encodeOracleNumberLiteral(string(v))
			if err != nil {
				return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 数值参数格式无效或超出精度范围", err.Error())
			}
			out[i] = num
		default:
			out[i] = a
		}
	}
	return out, nil
}

func (t *oracleTableWriteTx) Exec(ctx context.Context, stmt driver.BoundStatement) (driver.ExecFact, error) {
	if t.done || t.commitAttempted {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrTxAborted, "事务已结束，无法继续执行写入语句", "")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return driver.ExecFact{}, dto.NewAppError(dto.ErrStatementCanceled, "Oracle 写入语句尚未发出", "").WithCause(err)
	}
	if t.conn.closed.Load() {
		return driver.ExecFact{}, classify(net.ErrClosed, false)
	}

	boundArgs, err := convertOracleWriteArgs(stmt.Args)
	if err != nil {
		return driver.ExecFact{}, err
	}

	physicalCtx := context.WithoutCancel(ctx)
	var res sql.Result
	execErr := t.conn.withInterrupt(ctx, func() error {
		t.conn.ResetWireTracker()
		var err error
		res, err = t.tx.ExecContext(physicalCtx, stmt.SQL, boundArgs...)
		return err
	})
	if execErr != nil {
		appErr := classify(execErr, false)
		if appErr.Code == dto.ErrSessionLost || ctx.Err() != nil {
			t.conn.AbortInFlight()
		}
		return driver.ExecFact{}, appErr
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return driver.ExecFact{}, classify(err, false)
	}
	return driver.ExecFact{
		AffectedRows: affected,
	}, nil
}

func (t *oracleTableWriteTx) Rollback(ctx context.Context) error {
	if t.done {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		// Rollback did not execute; keep t.done == false so caller can retry with a valid context.
		return err
	}
	if t.conn.closed.Load() {
		// Finish the sql.Tx so database/sql releases its conn pin before sql.Conn.Close().
		_ = t.tx.Rollback()
		t.done = true
		t.releaseActive()
		return nil
	}

	err := t.conn.withInterrupt(ctx, func() error {
		return t.tx.Rollback()
	})
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		t.done = true
		t.releaseActive()
		return nil
	}

	// Rollback failed while session was open -> abort physical socket so Oracle immediately
	// discards the uncommitted transaction and releases all table/row locks.
	t.conn.AbortInFlight()
	t.done = true
	t.releaseActive()
	return classify(err, false)
}

func (t *oracleTableWriteTx) Commit(ctx context.Context) driver.CommitResult {
	if t.done || t.commitAttempted {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrTxAborted, "事务已结束，无法重复提交", ""),
		}
	}
	t.commitAttempted = true
	if ctx == nil {
		ctx = context.Background()
	}

	rollbackCleanup := func() error {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), oracleRollbackCleanupTimeout)
		rbErr := t.Rollback(rbCtx)
		rbCancel()
		return rbErr
	}

	// 1. Context already canceled BEFORE any COMMIT byte reaches the wire -> roll back cleanly.
	if ctx.Err() != nil {
		rbErr := rollbackCleanup()
		appErr := dto.NewAppError(dto.ErrStatementCanceled, "提交操作在发送前已取消，事务已回滚", "").WithCause(ctx.Err())
		if rbErr != nil {
			appErr.Detail = "cleanup rollback failed"
		}
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     appErr,
		}
	}

	// 2. Physical session already closed BEFORE COMMIT -> zero COMMIT bytes sent.
	//    Always finish the sql.Tx via Rollback() so database/sql releases its conn pin.
	if t.conn.closed.Load() {
		_ = t.tx.Rollback()
		t.done = true
		t.releaseActive()
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     classify(net.ErrClosed, false),
		}
	}

	// 3. Reset wire tracker immediately before issuing COMMIT, and capture WriteSent()
	//    immediately after tx.Commit() returns (before any cleanup or release).
	//    Do NOT overwrite a confirmed nil Commit() result if ctx expires right after
	//    Oracle has already returned the COMMIT OK packet.
	t.conn.ResetWireTracker()
	commitDone := make(chan struct{})
	stopCommitWatch := context.AfterFunc(ctx, func() {
		t.conn.AbortInFlight()
		close(commitDone)
	})
	err := t.tx.Commit()
	if !stopCommitWatch() {
		<-commitDone
	}
	writeSent := t.conn.WriteSent()

	if errors.Is(err, sql.ErrTxDone) {
		t.done = true
		t.releaseActive()
		return ClassifyOracleCommitError(err, false)
	}

	if err != nil && !writeSent {
		rbErr := rollbackCleanup()
		res := ClassifyOracleCommitError(err, false)
		if rbErr != nil && res.Err != nil && res.Err.Detail == "" {
			res.Err.Detail = "cleanup rollback failed"
		}
		return res
	}

	res := ClassifyOracleCommitError(err, writeSent)
	if res.Outcome == driver.CommitOutcomeUnknown || (res.Err != nil && res.Err.Code == dto.ErrSessionLost) {
		t.conn.AbortInFlight()
	}
	t.done = true
	t.releaseActive()
	return res
}

// ClassifyOracleCommitError implements the strict whitelist-based tri-state commit classification
// for Oracle. Exported for direct unit testing across ORA codes, partial-response / EOF / disconnect
// failures after WriteSent(), and pre-send cancellations.
func ClassifyOracleCommitError(err error, writeSent bool) driver.CommitResult {
	if err == nil {
		return driver.CommitResult{Outcome: driver.CommitOutcomeCommitted}
	}

	// 1. database/sql rejected Commit() before entering driver txi.Commit().
	if errors.Is(err, sql.ErrTxDone) {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     dto.NewAppError(dto.ErrTxAborted, "Oracle 事务在提交前已结束或被取消，未提交", ""),
		}
	}

	// 2. Zero COMMIT bytes reached the wire before failure.
	if !writeSent {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     classify(err, false),
		}
	}

	// 3. Explicit Oracle protocol error: ONLY strictly whitelisted definitive-rollback ORA codes
	//    prove the server did NOT commit (e.g. ORA-02091 deferred constraint rollback on COMMIT).
	//    Disconnects (ORA-03113/03114/03135), killed sessions (ORA-00028), interrupts (ORA-01013),
	//    internal errors (ORA-00600), and all unknown ORA codes MUST fall through to Unknown!
	var dbErr *network.OracleError
	if errors.As(err, &dbErr) && isOracleCommitDefinitiveNotCommitted(dbErr.ErrCode) {
		return driver.CommitResult{
			Outcome: driver.CommitOutcomeNotCommitted,
			Err:     classify(err, false),
		}
	}

	// 4. Conservative fail-safe: COMMIT bytes were sent and final confirmation is missing.
	//    Never leak arbitrary server ErrMsg text or credentials.
	detail := ""
	switch {
	case dbErr != nil:
		detail = fmt.Sprintf("ORA-%05d", dbErr.ErrCode)
	case errors.Is(err, context.DeadlineExceeded):
		detail = context.DeadlineExceeded.Error()
	case errors.Is(err, context.Canceled):
		detail = context.Canceled.Error()
	case errors.Is(err, io.ErrUnexpectedEOF):
		detail = io.ErrUnexpectedEOF.Error()
	case errors.Is(err, io.EOF):
		detail = io.EOF.Error()
	case errors.Is(err, net.ErrClosed):
		detail = net.ErrClosed.Error()
	case errors.Is(err, sqldriver.ErrBadConn):
		detail = sqldriver.ErrBadConn.Error()
	case errors.Is(err, network.ErrConnReset):
		detail = network.ErrConnReset.Error()
	}

	return driver.CommitResult{
		Outcome: driver.CommitOutcomeUnknown,
		Err: &dto.AppError{
			Code:      dto.ErrCommitOutcomeUnknown,
			Message:   "Oracle 提交请求已发出但未收到完整确认，请先核对目标表数据状态，切勿盲目重试",
			Detail:    detail,
			RetrySafe: false,
			Session:   dto.SessionCommitUnknown,
		},
	}
}

func isOracleCommitDefinitiveNotCommitted(errCode int) bool {
	switch errCode {
	case 1, // ORA-00001: unique constraint violated
		54,   // ORA-00054: resource busy (NOWAIT)
		60,   // ORA-00060: deadlock detected
		1031, // ORA-01031: insufficient privileges
		1400, // ORA-01400: cannot insert NULL
		1407, // ORA-01407: cannot update to NULL
		1456, // ORA-01456: read-only transaction rejected write
		2091, // ORA-02091: transaction rolled back (deferred constraint violation on COMMIT)
		2092, // ORA-02092: out of transaction table slots
		2290, // ORA-02290: check constraint violated
		2291, // ORA-02291: integrity constraint violated - parent key not found
		2292, // ORA-02292: integrity constraint violated - child record found
		8177: // ORA-08177: can't serialize access for this transaction
		return true
	default:
		return false
	}
}
