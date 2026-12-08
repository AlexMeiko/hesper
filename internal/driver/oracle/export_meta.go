package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var (
	_ driver.ExportSnapshotStarter  = (*Conn)(nil)
	_ driver.TableExportInspector   = (*Conn)(nil)
	_ driver.TableExportRowStreamer = (*Conn)(nil)
)

const (
	maxOracleExportDefaultBytes = 32767
	maxOracleExportBlobBytes    = 32 << 20 // 32 MiB raw bytes -> 64 MiB hex cap
	maxOracleExportClobChars    = 64 << 20 // 64M chars cap before transferring over wire
	maxOracleTriggerBodyBytes   = 64 << 20
)

// BeginExportSnapshot implements driver.ExportSnapshotStarter by opening a single
// Oracle SET TRANSACTION READ ONLY snapshot directly on Conn without exposing Conn.Exec.
// Subsequent InspectTableForExport and StreamTableForExport calls share this snapshot
// until the returned cleanup function rolls it back.
func (c *Conn) BeginExportSnapshot(ctx context.Context) (func(), error) {
	err := c.use(ctx, func(physCtx context.Context) error {
		if c.exportTx != nil {
			return dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 连接已存在活跃的导出只读快照事务", "")
		}
		if c.importTx != nil {
			return dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 连接存在未提交的导入事务，无法开启导出只读快照", "")
		}
		tx, beginErr := c.beginReadOnlyTx(physCtx)
		if beginErr != nil {
			return beginErr
		}
		c.exportTx = tx
		return nil
	})
	if err != nil {
		return nil, err
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			select {
			case c.active <- struct{}{}:
				defer func() { <-c.active }()
			case <-cleanCtx.Done():
				c.AbortInFlight()
				return
			}
			tx := c.exportTx
			c.exportTx = nil
			if tx == nil {
				return
			}
			if c.closed.Load() {
				_ = tx.Rollback()
				return
			}
			_ = c.withInterrupt(cleanCtx, func() error {
				return c.rollbackReadOnlyTx(tx)
			})
		})
	}
	return cleanup, nil
}

// InspectTableForExport implements driver.TableExportInspector for Oracle.
// It inspects ordinary local table metadata, columns (including bounded defaults,
// virtual columns, identity columns, CLOB/NCLOB/BLOB/RAW), constraints (PK/UK/CHECK/FK),
// standalone indexes (including function-based and DESC), and triggers from SYS.ALL_* views.
// It never calls NEXTVAL on any source sequence.
func (c *Conn) InspectTableForExport(ctx context.Context, db, schema, table string) (*driver.ExportTableSpec, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出缺少目标表名", "")
	}
	owner := schema
	if owner == "" {
		owner = c.currentSchema()
	}
	if _, err := quoteOracleIdent(owner); err != nil {
		return nil, err
	}
	if _, err := quoteOracleIdent(table); err != nil {
		return nil, err
	}

	var spec *driver.ExportTableSpec
	err := c.use(ctx, func(physCtx context.Context) error {
		if c.exportTx != nil {
			var (
				sp   *driver.ExportTableSpec
				iErr error
			)
			for attempt := 0; ; attempt++ {
				sp, iErr = c.inspectTableForExportWith(physCtx, c.exportTx, owner, table)
				if iErr == nil || !isOracleTableDefChangedErr(iErr) || c.closed.Load() || attempt >= oracleReadOnlyMaxRetries {
					break
				}
				// Reopen snapshot across Oracle's post-DDL OBJ$.MTIME / SMON_SCN_TIME ORA-01466 window.
				if waitErr := waitOracleReadOnlyRetry(ctx); waitErr != nil {
					return waitErr
				}
				if c.closed.Load() {
					return net.ErrClosed
				}
				oldTx := c.exportTx
				c.exportTx = nil
				if rbErr := c.rollbackReadOnlyTx(oldTx); rbErr != nil {
					return rbErr
				}
				newTx, bErr := c.beginReadOnlyTx(physCtx)
				if bErr != nil {
					return bErr
				}
				c.exportTx = newTx
			}
			if iErr != nil {
				return iErr
			}
			spec = sp
			return nil
		}

		// Preview mode (no active export snapshot): run inside a short read-only tx.
		runShort := func() (*driver.ExportTableSpec, error) {
			tx, bErr := c.beginReadOnlyTx(physCtx)
			if bErr != nil {
				return nil, bErr
			}
			sp, iErr := c.inspectTableForExportWith(physCtx, tx, owner, table)
			if rbErr := c.rollbackReadOnlyTx(tx); rbErr != nil {
				return nil, rbErr
			}
			return sp, iErr
		}
		var (
			sp   *driver.ExportTableSpec
			iErr error
		)
		for attempt := 0; ; attempt++ {
			sp, iErr = runShort()
			if iErr == nil || !isOracleTableDefChangedErr(iErr) || c.closed.Load() || attempt >= oracleReadOnlyMaxRetries {
				break
			}
			if waitErr := waitOracleReadOnlyRetry(ctx); waitErr != nil {
				return waitErr
			}
			if c.closed.Load() {
				return net.ErrClosed
			}
		}
		if iErr != nil {
			return iErr
		}
		spec = sp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return spec, nil
}

func waitOracleReadOnlyRetry(ctx context.Context) error {
	if oracleReadOnlyRetryDelay <= 0 {
		return nil
	}
	timer := time.NewTimer(oracleReadOnlyRetryDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type oracleExportColMeta struct {
	Name          string
	BaseType      string
	FormattedType string
	DataTypeOwner string
	DataLength    int64
	ZeroLength    bool
	Precision     sql.NullInt64
	Scale         sql.NullInt64
	Nullable      bool
	DefaultLen    int64
	DefaultExpr   string
	DefaultOnNull bool
	Virtual       bool
	Identity      bool
	IdentityGen   string // "ALWAYS" | "BY DEFAULT"
	IdentityOpts  string
	ValueKind     dto.ValueKind
	ProjKind      oracleProjectionKind
	TimestampScale int
	IsLOB         bool
	Unsupported   string
}

type oracleExportConstraint struct {
	Name            string
	Type            string // P, U, C, R
	SearchCondition string
	ROwner          string
	RConstraintName string
	RefTableName    string
	DeleteRule      string
	Status          string // ENABLED | DISABLED
	Deferrable      string // DEFERRABLE | NOT DEFERRABLE
	Deferred        string // DEFERRED | IMMEDIATE
	Generated       string // GENERATED NAME | USER NAME
	IndexOwner      string
	IndexName       string
	Columns         []string
	RefColumns      []string
}

type oracleExportIndex struct {
	Owner      string
	Name       string
	IndexType  string
	Uniqueness string
	Status     string
	Columns    []oracleExportIndexCol
}

type oracleExportIndexCol struct {
	Position   int
	ColumnName string
	Expression string
	Descend    string
}

func (c *Conn) inspectTableForExportWith(ctx context.Context, q sqlQuerier, owner, table string) (*driver.ExportTableSpec, error) {
	spec := &driver.ExportTableSpec{
		Database:        c.route,
		Schema:          owner,
		Table:           table,
		StorageEngine:   "Heap",
		IsTransactional: true,
	}

	// 1. Verify table existence and ordinary local table eligibility.
	const tblSQL = `SELECT t.temporary, t.iot_type, t.partitioned, t.nested, t.secondary, NVL(t.dropped, 'NO'),
		CASE WHEN EXISTS (SELECT 1 FROM SYS.ALL_MVIEWS mv WHERE mv.owner = t.owner AND mv.container_name = t.table_name) THEN 'Y' ELSE 'N' END,
		CASE WHEN EXISTS (SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES et WHERE et.owner = t.owner AND et.table_name = t.table_name) THEN 'Y' ELSE 'N' END,
		CASE WHEN EXISTS (SELECT 1 FROM SYS.ALL_OBJECT_TABLES ot WHERE ot.owner = t.owner AND ot.table_name = t.table_name) THEN 'Y' ELSE 'N' END
		FROM SYS.ALL_TABLES t
		WHERE t.owner = :1 AND t.table_name = :2`

	var (
		temporary, iotType, partitioned, nested, secondary, dropped sql.NullString
		isMVContainer, isExternal, isObjectTable                    string
	)
	err := q.QueryRowContext(ctx, tblSQL, owner, table).Scan(
		&temporary, &iotType, &partitioned, &nested, &secondary, &dropped,
		&isMVContainer, &isExternal, &isObjectTable,
	)
	if errors.Is(err, sql.ErrNoRows) {
		var objType string
		altErr := q.QueryRowContext(ctx,
			`SELECT object_type FROM SYS.ALL_OBJECTS
			 WHERE owner = :1 AND object_name = :2 AND subobject_name IS NULL
			   AND object_type IN ('VIEW', 'MATERIALIZED VIEW', 'SYNONYM', 'SEQUENCE')
			 FETCH FIRST 1 ROW ONLY`, owner, table).Scan(&objType)
		if errors.Is(altErr, sql.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不存在或当前 Oracle 账号无权查看", owner, table), table)
		}
		if altErr != nil {
			return nil, altErr
		}
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 为 %s，流式 SQL 导出仅支持本地普通基表", owner, table, objType))
		return spec, nil
	}
	if err != nil {
		return nil, err
	}

	spec.StorageEngine = oracleTableEngineLabel(temporary.String, iotType.String, partitioned.String)
	if strings.EqualFold(dropped.String, "YES") || strings.HasPrefix(table, "BIN$") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 位于回收站或已删除，不支持导出", owner, table))
	}
	if isMVContainer == "Y" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 为物化视图底层容器表，不支持作为普通表导出", owner, table))
	}
	if isExternal == "Y" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为外部表 (EXTERNAL TABLE)，不支持流式 SQL 导出", owner, table))
	}
	if isObjectTable == "Y" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为对象表 (OBJECT TABLE)，不支持流式 SQL 导出", owner, table))
	}
	if strings.EqualFold(nested.String, "YES") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为嵌套表 (NESTED TABLE)，不支持流式 SQL 导出", owner, table))
	}
	if strings.EqualFold(secondary.String, "Y") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为域索引辅助表 (SECONDARY)，不支持流式 SQL 导出", owner, table))
	}
	if strings.EqualFold(temporary.String, "Y") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为临时表 (TEMPORARY)，不支持流式 SQL 导出", owner, table))
	}
	if strings.TrimSpace(iotType.String) != "" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为索引组织表 (%s)，暂不支持流式 SQL 导出", owner, table, strings.TrimSpace(iotType.String)))
	}
	if strings.EqualFold(partitioned.String, "YES") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为分区表 (PARTITIONED)，暂不支持流式 SQL 导出", owner, table))
	}
	if len(spec.UnsupportedReasons) > 0 {
		return spec, nil
	}

	// Probe SELECT privilege and validate OBJ$.MTIME against the active READ ONLY snapshot
	// before inspecting remaining dictionary metadata or creating any output file.
	qOwner, _ := quoteOracleIdent(owner)
	qTable, _ := quoteOracleIdent(table)
	probeRows, probeErr := q.QueryContext(ctx, fmt.Sprintf("SELECT 1 FROM %s.%s WHERE 1 = 0", qOwner, qTable))
	if probeErr != nil {
		return nil, probeErr
	}
	_ = probeRows.Close()

	// Check for user-defined INVISIBLE columns that would otherwise be silently omitted.
	var invisibleCnt int64
	if invErr := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM SYS.ALL_TAB_COLS
		 WHERE owner = :1 AND table_name = :2 AND hidden_column = 'YES' AND user_generated = 'YES'`,
		owner, table).Scan(&invisibleCnt); invErr != nil {
		return nil, invErr
	}
	if invisibleCnt > 0 {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 包含 %d 个 INVISIBLE 隐藏列，暂不支持流式 SQL 导出", owner, table, invisibleCnt))
	}

	// 2. Load visible columns + identity metadata + bounded DATA_DEFAULT expressions.
	cols, err := loadOracleExportColumns(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不含可见列或当前 Oracle 账号无权查看", owner, table), table)
	}

	notNullColSet := make(map[string]bool, len(cols))
	hasIdentity := false
	for _, col := range cols {
		if !col.Nullable {
			notNullColSet[col.Name] = true
		}
		if col.Unsupported != "" {
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, col.Unsupported)
		}
		identityKind := ""
		if col.Identity {
			hasIdentity = true
			if strings.EqualFold(col.IdentityGen, "ALWAYS") {
				identityKind = "always"
			} else {
				identityKind = "by_default"
			}
		}
		spec.Columns = append(spec.Columns, driver.ExportColumnSpec{
			Name:          col.Name,
			DatabaseType:  col.FormattedType,
			Kind:          col.ValueKind,
			IsGenerated:   col.Virtual,
			IdentityKind:  identityKind,
			AutoIncrement: col.Identity,
		})
		if col.Identity {
			alterSQL, aErr := buildOracleIdentityPostDataAlter(owner, table, col)
			if aErr != nil {
				return nil, aErr
			}
			spec.PostDataAlters = append(spec.PostDataAlters, alterSQL)
		}
	}
	if hasIdentity {
		spec.Warnings = append(spec.Warnings,
			"Oracle IDENTITY 序列在数据导入后通过 ALTER TABLE ... MODIFY (... START WITH LIMIT VALUE) 从当前表内极值续接，不会消费源库 NEXTVAL (源库 ALL_SEQUENCES.LAST_NUMBER 受 CACHE 缓存上界影响)。")
	}

	// 3. Load table constraints (PK, UNIQUE, CHECK, FK) and track constraint-backing indexes.
	cons, conUnsupported, err := loadOracleExportConstraints(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	spec.UnsupportedReasons = append(spec.UnsupportedReasons, conUnsupported...)

	backingIndexes := make(map[string]bool)
	sameSchemaFK := make(map[string]bool)
	extSchemaFK := make(map[string]bool)
	for _, con := range cons {
		if (con.Type == "P" || con.Type == "U") && con.IndexName != "" && (con.IndexOwner == "" || con.IndexOwner == owner) {
			backingIndexes[con.IndexName] = true
		}
		if con.Type == "R" && con.RefTableName != "" {
			if con.ROwner == "" || con.ROwner == owner {
				if !sameSchemaFK[con.RefTableName] {
					sameSchemaFK[con.RefTableName] = true
					spec.ForeignKeyParents = append(spec.ForeignKeyParents, con.RefTableName)
				}
			} else {
				qRefOwner, _ := quoteOracleIdent(con.ROwner)
				qRefTable, _ := quoteOracleIdent(con.RefTableName)
				qual := qRefOwner + "." + qRefTable
				if !extSchemaFK[qual] {
					extSchemaFK[qual] = true
					spec.ExternalFKParents = append(spec.ExternalFKParents, qual)
				}
			}
		}
	}
	sort.Strings(spec.ForeignKeyParents)
	sort.Strings(spec.ExternalFKParents)

	createSQL, err := buildOracleCreateTableSQL(owner, table, cols, cons, notNullColSet)
	if err != nil {
		return nil, err
	}
	spec.CreateTableSQL = createSQL

	// 4. Load standalone VALID indexes not backing any PK/UK constraint.
	indexes, idxUnsupported, err := loadOracleExportStandaloneIndexes(ctx, q, owner, table, backingIndexes)
	if err != nil {
		return nil, err
	}
	spec.UnsupportedReasons = append(spec.UnsupportedReasons, idxUnsupported...)
	for _, idx := range indexes {
		idxSQL, iErr := buildOracleCreateIndexSQL(owner, table, idx)
		if iErr != nil {
			spec.UnsupportedReasons = append(spec.UnsupportedReasons, iErr.Error())
			continue
		}
		spec.StandaloneIndexes = append(spec.StandaloneIndexes, idxSQL)
	}

	// 5. Load table triggers (emitted in Phase 4 with standalone "/" terminator).
	trigs, trigDisableAlters, trigUnsupported, err := loadOracleExportTriggers(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	spec.UnsupportedReasons = append(spec.UnsupportedReasons, trigUnsupported...)
	spec.PostDataTriggers = append(spec.PostDataTriggers, trigs...)
	spec.PostDataAlters = append(spec.PostDataAlters, trigDisableAlters...)

	return spec, nil
}

func loadOracleExportColumns(ctx context.Context, q sqlQuerier, owner, table string) ([]oracleExportColMeta, error) {
	const colsSQL = `SELECT c.column_name,
			c.data_type,
			c.data_type_owner,
			c.data_length,
			c.data_precision,
			c.data_scale,
			c.char_length,
			c.char_used,
			c.nullable,
			c.default_length,
			c.virtual_column,
			c.identity_column,
			c.default_on_null,
			ic.generation_type,
			ic.identity_options
		FROM SYS.ALL_TAB_COLS c
		LEFT JOIN SYS.ALL_TAB_IDENTITY_COLS ic
		  ON ic.owner = c.owner
		 AND ic.table_name = c.table_name
		 AND ic.column_name = c.column_name
		WHERE c.owner = :1
		  AND c.table_name = :2
		  AND c.hidden_column = 'NO'
		ORDER BY c.column_id`

	rows, err := q.QueryContext(ctx, colsSQL, owner, table)
	if err != nil {
		return nil, err
	}
	var cols []oracleExportColMeta
	needDefaults := false
	for rows.Next() {
		var (
			colName, dataType                          string
			dataTypeOwner, charUsed, nullable          sql.NullString
			dataLength, precision, scale, charLength   sql.NullInt64
			defaultLen                                 sql.NullInt64
			virtualCol, identityCol, defaultOnNull     sql.NullString
			genType, identityOpts                      sql.NullString
		)
		if scanErr := rows.Scan(
			&colName, &dataType, &dataTypeOwner, &dataLength,
			&precision, &scale, &charLength, &charUsed,
			&nullable, &defaultLen, &virtualCol, &identityCol,
			&defaultOnNull, &genType, &identityOpts,
		); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		isVirtual := strings.EqualFold(virtualCol.String, "YES")
		isIdentity := strings.EqualFold(identityCol.String, "YES")
		defLen := int64(0)
		if defaultLen.Valid {
			defLen = defaultLen.Int64
		}
		col := oracleExportColMeta{
			Name:          colName,
			BaseType:      dataType,
			FormattedType: formatOracleExportColumnType(dataType, dataLength, precision, scale, charLength, charUsed),
			DataTypeOwner: strings.TrimSpace(dataTypeOwner.String),
			DataLength:    dataLength.Int64,
			ZeroLength:    dataLength.Valid && dataLength.Int64 == 0,
			Precision:     precision,
			Scale:         scale,
			Nullable:      !strings.EqualFold(nullable.String, "N"),
			DefaultLen:    defLen,
			DefaultOnNull: strings.EqualFold(defaultOnNull.String, "YES"),
			Virtual:       isVirtual,
			Identity:      isIdentity,
			IdentityGen:   strings.ToUpper(strings.TrimSpace(genType.String)),
			IdentityOpts:  strings.TrimSpace(identityOpts.String),
		}
		classifyOracleExportColumn(&col)
		if !isIdentity && defLen > maxOracleExportDefaultBytes {
			col.Unsupported = fmt.Sprintf("列 %q 的默认值或虚拟列表达式长度 (%d 字节) 超过安全上限 (%d 字节)", col.Name, defLen, maxOracleExportDefaultBytes)
		} else if !isIdentity && defLen > 0 {
			needDefaults = true
		}
		cols = append(cols, col)
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, cErr
	}

	if needDefaults {
		defMap := make(map[string]string)
		const defSQL = `SELECT c.column_name, c.data_default
			FROM SYS.ALL_TAB_COLS c
			WHERE c.owner = :1
			  AND c.table_name = :2
			  AND c.hidden_column = 'NO'
			  AND c.identity_column = 'NO'
			  AND c.default_length IS NOT NULL
			  AND c.default_length > 0
			  AND c.default_length <= :3`
		dRows, dErr := q.QueryContext(ctx, defSQL, owner, table, maxOracleExportDefaultBytes)
		if dErr != nil {
			return nil, dErr
		}
		for dRows.Next() {
			var cName string
			var expr sql.NullString
			if scanErr := dRows.Scan(&cName, &expr); scanErr != nil {
				_ = dRows.Close()
				return nil, scanErr
			}
			if expr.Valid {
				defMap[cName] = strings.TrimSpace(expr.String)
			}
		}
		if rErr := dRows.Err(); rErr != nil {
			_ = dRows.Close()
			return nil, rErr
		}
		if cErr := dRows.Close(); cErr != nil {
			return nil, cErr
		}
		for i := range cols {
			if cols[i].Identity || cols[i].DefaultLen <= 0 || cols[i].DefaultLen > maxOracleExportDefaultBytes {
				continue
			}
			cols[i].DefaultExpr = defMap[cols[i].Name]
			if cols[i].Virtual && cols[i].DefaultExpr == "" && cols[i].Unsupported == "" {
				cols[i].Unsupported = fmt.Sprintf("虚拟列 %q 缺少可读取的生成表达式", cols[i].Name)
			}
		}
	}
	for i := range cols {
		if cols[i].Virtual && cols[i].DefaultExpr == "" && cols[i].Unsupported == "" {
			cols[i].Unsupported = fmt.Sprintf("虚拟列 %q 缺少可读取的生成表达式", cols[i].Name)
		}
	}
	return cols, nil
}

func formatOracleExportColumnType(dataType string, dataLength, precision, scale, charLength sql.NullInt64, charUsed sql.NullString) string {
	upper := strings.ToUpper(strings.TrimSpace(dataType))
	if upper == "UROWID" && dataLength.Valid && dataLength.Int64 > 0 {
		return fmt.Sprintf("UROWID(%d)", dataLength.Int64)
	}
	return formatOracleColumnType(dataType, dataLength, precision, scale, charLength, charUsed)
}

func classifyOracleExportColumn(col *oracleExportColMeta) {
	upper := strings.ToUpper(strings.TrimSpace(col.BaseType))
	if col.DataTypeOwner != "" {
		col.ValueKind = dto.KindString
		col.Unsupported = fmt.Sprintf("列 %q 的类型 %s.%s (对象/自定义/扩展类型) 暂不支持流式 SQL 导出", col.Name, col.DataTypeOwner, col.BaseType)
		return
	}

	switch {
	case upper == "NUMBER":
		col.ProjKind = projDirect
		if col.Precision.Valid && col.Scale.Valid && col.Scale.Int64 == 0 {
			if col.Precision.Int64 <= 9 {
				col.ValueKind = dto.KindInt
			} else if col.Precision.Int64 <= 18 {
				col.ValueKind = dto.KindBigInt
			} else {
				col.ValueKind = dto.KindDecimal
			}
		} else {
			col.ValueKind = dto.KindDecimal
		}
	case upper == "FLOAT":
		col.ProjKind = projDirect
		col.ValueKind = dto.KindDecimal
	case upper == "BINARY_FLOAT" || upper == "BINARY_DOUBLE":
		col.ProjKind = projDirect
		col.ValueKind = dto.KindFloat
	case upper == "CHAR" || upper == "VARCHAR2":
		if col.ZeroLength {
			col.ProjKind = projZeroLenChar
		} else {
			col.ProjKind = projDirect
		}
		col.ValueKind = dto.KindString
	case upper == "NCHAR" || upper == "NVARCHAR2":
		if col.ZeroLength {
			col.ProjKind = projZeroLenNChar
		} else {
			col.ProjKind = projDirect
		}
		col.ValueKind = dto.KindString
	case upper == "BOOLEAN":
		col.ProjKind = projDirect
		col.ValueKind = dto.KindBool
	case upper == "DATE":
		col.ProjKind = projDate
		col.ValueKind = dto.KindDateTime
	case strings.HasPrefix(upper, "TIMESTAMP"):
		col.TimestampScale = parseTimestampScale(upper, col.Scale)
		col.ValueKind = dto.KindDateTime
		switch {
		case strings.Contains(upper, "WITH LOCAL TIME ZONE"):
			col.ProjKind = projTimestampLTZ
		case strings.Contains(upper, "WITH TIME ZONE"):
			col.ProjKind = projTimestampTZ
		default:
			col.ProjKind = projTimestamp
		}
	case strings.HasPrefix(upper, "INTERVAL "):
		col.ProjKind = projInterval
		col.ValueKind = dto.KindString
	case upper == "RAW":
		if col.ZeroLength {
			col.ProjKind = projZeroLenRaw
		} else {
			col.ProjKind = projDirect
		}
		col.ValueKind = dto.KindBinary
		if col.DataLength > maxOracleRawBytes {
			col.Unsupported = fmt.Sprintf("列 %q 的 RAW 长度 (%d) 超过导出上限 (%d)", col.Name, col.DataLength, maxOracleRawBytes)
		}
	case upper == "CLOB" || upper == "NCLOB":
		col.IsLOB = true
		col.ProjKind = projDirect
		col.ValueKind = dto.KindString
	case upper == "BLOB":
		col.IsLOB = true
		col.ProjKind = projDirect
		col.ValueKind = dto.KindBinary
	case upper == "ROWID" || upper == "UROWID":
		col.ProjKind = projDirect
		col.ValueKind = dto.KindString
	default:
		col.ValueKind = dto.KindString
		if upper == "BLOB" || upper == "LONG RAW" || upper == "BFILE" {
			col.ValueKind = dto.KindBinary
		} else if upper == "JSON" {
			col.ValueKind = dto.KindJSON
		}
		col.Unsupported = fmt.Sprintf("列 %q 的 Oracle 类型 %s 暂不支持流式 SQL 导出", col.Name, col.BaseType)
	}
}

func loadOracleExportConstraints(ctx context.Context, q sqlQuerier, owner, table string) ([]oracleExportConstraint, []string, error) {
	const conSQL = `SELECT con.constraint_name,
			con.constraint_type,
			con.search_condition_vc,
			con.r_owner,
			con.r_constraint_name,
			con.delete_rule,
			con.status,
			con.deferrable,
			con.deferred,
			con.generated,
			con.index_owner,
			con.index_name,
			rcon.table_name
		FROM SYS.ALL_CONSTRAINTS con
		LEFT JOIN SYS.ALL_CONSTRAINTS rcon
		  ON con.constraint_type = 'R'
		 AND rcon.owner = con.r_owner
		 AND rcon.constraint_name = con.r_constraint_name
		WHERE con.owner = :1
		  AND con.table_name = :2
		  AND con.constraint_type IN ('P', 'U', 'C', 'R')
		ORDER BY CASE con.constraint_type WHEN 'P' THEN 1 WHEN 'U' THEN 2 WHEN 'C' THEN 3 WHEN 'R' THEN 4 ELSE 5 END,
		         con.constraint_name`

	rows, err := q.QueryContext(ctx, conSQL, owner, table)
	if err != nil {
		return nil, nil, err
	}
	var cons []oracleExportConstraint
	var unsupported []string
	for rows.Next() {
		var (
			name, cType                                     string
			searchCond, rOwner, rConName, deleteRule        sql.NullString
			status, deferrable, deferred, generated         sql.NullString
			indexOwner, indexName, refTableName             sql.NullString
		)
		if scanErr := rows.Scan(
			&name, &cType, &searchCond, &rOwner, &rConName, &deleteRule,
			&status, &deferrable, &deferred, &generated, &indexOwner, &indexName, &refTableName,
		); scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr
		}
		con := oracleExportConstraint{
			Name:            name,
			Type:            cType,
			SearchCondition: strings.TrimSpace(searchCond.String),
			ROwner:          rOwner.String,
			RConstraintName: rConName.String,
			RefTableName:    refTableName.String,
			DeleteRule:      strings.ToUpper(strings.TrimSpace(deleteRule.String)),
			Status:          strings.ToUpper(strings.TrimSpace(status.String)),
			Deferrable:      strings.ToUpper(strings.TrimSpace(deferrable.String)),
			Deferred:        strings.ToUpper(strings.TrimSpace(deferred.String)),
			Generated:       strings.ToUpper(strings.TrimSpace(generated.String)),
			IndexOwner:      indexOwner.String,
			IndexName:       indexName.String,
		}
		if con.Type == "C" && con.SearchCondition == "" {
			unsupported = append(unsupported, fmt.Sprintf("CHECK 约束 %q 的条件表达式超过 4000 字节上限或不可读取，暂不支持导出", con.Name))
			continue
		}
		if con.Type == "R" && con.RefTableName == "" {
			unsupported = append(unsupported, fmt.Sprintf("外键约束 %q 引用的父表约束 (%s.%s) 不可见，无法安全导出外键定义", con.Name, con.ROwner, con.RConstraintName))
			continue
		}
		cons = append(cons, con)
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, nil, cErr
	}

	if len(cons) == 0 {
		return cons, unsupported, nil
	}

	// Load local constraint columns in one query.
	localCols := make(map[string][]string)
	cRows, cErr := q.QueryContext(ctx,
		`SELECT constraint_name, column_name
		 FROM SYS.ALL_CONS_COLUMNS
		 WHERE owner = :1 AND table_name = :2 AND position IS NOT NULL
		 ORDER BY constraint_name, position`, owner, table)
	if cErr != nil {
		return nil, nil, cErr
	}
	for cRows.Next() {
		var conName, colName string
		if scanErr := cRows.Scan(&conName, &colName); scanErr != nil {
			_ = cRows.Close()
			return nil, nil, scanErr
		}
		localCols[conName] = append(localCols[conName], colName)
	}
	if rErr := cRows.Err(); rErr != nil {
		_ = cRows.Close()
		return nil, nil, rErr
	}
	if closeErr := cRows.Close(); closeErr != nil {
		return nil, nil, closeErr
	}

	// Load referenced parent columns for foreign keys.
	type refKey struct{ owner, name string }
	refColCache := make(map[refKey][]string)
	for i := range cons {
		cons[i].Columns = localCols[cons[i].Name]
		if cons[i].Type != "R" {
			continue
		}
		rk := refKey{owner: cons[i].ROwner, name: cons[i].RConstraintName}
		refCols, ok := refColCache[rk]
		if !ok {
			rRows, rErr := q.QueryContext(ctx,
				`SELECT column_name
				 FROM SYS.ALL_CONS_COLUMNS
				 WHERE owner = :1 AND constraint_name = :2 AND position IS NOT NULL
				 ORDER BY position`, rk.owner, rk.name)
			if rErr != nil {
				return nil, nil, rErr
			}
			for rRows.Next() {
				var colName string
				if scanErr := rRows.Scan(&colName); scanErr != nil {
					_ = rRows.Close()
					return nil, nil, scanErr
				}
				refCols = append(refCols, colName)
			}
			if rowErr := rRows.Err(); rowErr != nil {
				_ = rRows.Close()
				return nil, nil, rowErr
			}
			if closeErr := rRows.Close(); closeErr != nil {
				return nil, nil, closeErr
			}
			refColCache[rk] = refCols
		}
		if len(refCols) == 0 || len(cons[i].Columns) == 0 {
			unsupported = append(unsupported, fmt.Sprintf("外键约束 %q 缺少完整的列映射信息，无法安全导出", cons[i].Name))
		}
		cons[i].RefColumns = refCols
	}
	return cons, unsupported, nil
}

func loadOracleExportStandaloneIndexes(
	ctx context.Context,
	q sqlQuerier,
	owner, table string,
	backingIndexes map[string]bool,
) ([]oracleExportIndex, []string, error) {
	const idxSQL = `SELECT idx.owner, idx.index_name, idx.index_type, idx.uniqueness, idx.status
		FROM SYS.ALL_INDEXES idx
		WHERE idx.table_owner = :1
		  AND idx.table_name = :2
		  AND idx.index_type NOT IN ('LOB', 'IOT - TOP')
		ORDER BY idx.owner, idx.index_name`

	rows, err := q.QueryContext(ctx, idxSQL, owner, table)
	if err != nil {
		return nil, nil, err
	}
	var indexes []oracleExportIndex
	var unsupported []string
	for rows.Next() {
		var idxOwner, idxName, idxType, uniqueness, status string
		if scanErr := rows.Scan(&idxOwner, &idxName, &idxType, &uniqueness, &status); scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr
		}
		if idxOwner == owner && backingIndexes[idxName] {
			continue
		}
		upperStatus := strings.ToUpper(strings.TrimSpace(status))
		if upperStatus != "VALID" && upperStatus != "N/A" {
			unsupported = append(unsupported, fmt.Sprintf("索引 %s.%s 当前状态为 %s (非 VALID)，暂不支持导出", idxOwner, idxName, status))
			continue
		}
		upperType := strings.ToUpper(strings.TrimSpace(idxType))
		switch upperType {
		case "NORMAL", "NORMAL/REV", "FUNCTION-BASED NORMAL", "FUNCTION-BASED NORMAL/REV", "BITMAP", "FUNCTION-BASED BITMAP":
			indexes = append(indexes, oracleExportIndex{
				Owner:      idxOwner,
				Name:       idxName,
				IndexType:  upperType,
				Uniqueness: strings.ToUpper(strings.TrimSpace(uniqueness)),
				Status:     upperStatus,
			})
		default:
			unsupported = append(unsupported, fmt.Sprintf("索引 %s.%s 的类型 %s 暂不支持流式 SQL 导出", idxOwner, idxName, idxType))
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, nil, cErr
	}
	if len(indexes) == 0 {
		return nil, unsupported, nil
	}

	type idxKey struct{ owner, name string }
	colsByIdx := make(map[idxKey][]oracleExportIndexCol)
	icRows, icErr := q.QueryContext(ctx,
		`SELECT index_owner, index_name, column_position, column_name, descend
		 FROM SYS.ALL_IND_COLUMNS
		 WHERE table_owner = :1 AND table_name = :2
		 ORDER BY index_owner, index_name, column_position`, owner, table)
	if icErr != nil {
		return nil, nil, icErr
	}
	for icRows.Next() {
		var iOwner, iName, colName, descend string
		var pos int
		if scanErr := icRows.Scan(&iOwner, &iName, &pos, &colName, &descend); scanErr != nil {
			_ = icRows.Close()
			return nil, nil, scanErr
		}
		k := idxKey{owner: iOwner, name: iName}
		colsByIdx[k] = append(colsByIdx[k], oracleExportIndexCol{
			Position:   pos,
			ColumnName: colName,
			Descend:    strings.ToUpper(strings.TrimSpace(descend)),
		})
	}
	if rErr := icRows.Err(); rErr != nil {
		_ = icRows.Close()
		return nil, nil, rErr
	}
	if cErr := icRows.Close(); cErr != nil {
		return nil, nil, cErr
	}

	// Load expression texts only when at least one function-based index exists.
	hasFuncBased := false
	for _, idx := range indexes {
		if strings.HasPrefix(idx.IndexType, "FUNCTION-BASED") {
			hasFuncBased = true
			break
		}
	}
	exprByPos := make(map[idxKey]map[int]string)
	if hasFuncBased {
		eRows, eErr := q.QueryContext(ctx,
			`SELECT index_owner, index_name, column_position, column_expression
			 FROM SYS.ALL_IND_EXPRESSIONS
			 WHERE table_owner = :1 AND table_name = :2
			 ORDER BY index_owner, index_name, column_position`, owner, table)
		if eErr != nil {
			return nil, nil, eErr
		}
		for eRows.Next() {
			var iOwner, iName string
			var pos int
			var expr sql.NullString
			if scanErr := eRows.Scan(&iOwner, &iName, &pos, &expr); scanErr != nil {
				_ = eRows.Close()
				return nil, nil, scanErr
			}
			k := idxKey{owner: iOwner, name: iName}
			if exprByPos[k] == nil {
				exprByPos[k] = make(map[int]string)
			}
			if expr.Valid {
				exprByPos[k][pos] = strings.TrimSpace(expr.String)
			}
		}
		if rErr := eRows.Err(); rErr != nil {
			_ = eRows.Close()
			return nil, nil, rErr
		}
		if cErr := eRows.Close(); cErr != nil {
			return nil, nil, cErr
		}
	}

	for i := range indexes {
		k := idxKey{owner: indexes[i].Owner, name: indexes[i].Name}
		idxCols := colsByIdx[k]
		if exprs := exprByPos[k]; exprs != nil {
			for j := range idxCols {
				if e, ok := exprs[idxCols[j].Position]; ok && e != "" {
					idxCols[j].Expression = e
				}
			}
		}
		indexes[i].Columns = idxCols
	}
	return indexes, unsupported, nil
}

func loadOracleExportTriggers(ctx context.Context, q sqlQuerier, owner, table string) (ddls []string, postAlters []string, unsupported []string, err error) {
	const trigSQL = `SELECT owner, trigger_name, description, when_clause, trigger_body, status, action_type
		FROM SYS.ALL_TRIGGERS
		WHERE table_owner = :1
		  AND table_name = :2
		ORDER BY owner, trigger_name`

	rows, err := q.QueryContext(ctx, trigSQL, owner, table)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var (
			trigOwner, trigName                          string
			desc, whenClause, body, status, actionType   sql.NullString
		)
		if scanErr := rows.Scan(&trigOwner, &trigName, &desc, &whenClause, &body, &status, &actionType); scanErr != nil {
			_ = rows.Close()
			return nil, nil, nil, scanErr
		}
		act := strings.ToUpper(strings.TrimSpace(actionType.String))
		if act != "" && act != "PL/SQL" && act != "CALL" {
			unsupported = append(unsupported, fmt.Sprintf("触发器 %s.%s 的动作类型 %s 暂不支持流式 SQL 导出", trigOwner, trigName, act))
			continue
		}
		if len(body.String) > maxOracleTriggerBodyBytes {
			unsupported = append(unsupported, fmt.Sprintf("触发器 %s.%s 定义体积超过上限 (%d 字节)", trigOwner, trigName, maxOracleTriggerBodyBytes))
			continue
		}
		ddl, bErr := buildOracleTriggerDDL(trigOwner, trigName, desc.String, whenClause.String, body.String, act)
		if bErr != nil {
			unsupported = append(unsupported, fmt.Sprintf("触发器 %s.%s 无法安全重建 DDL: %s", trigOwner, trigName, bErr.Error()))
			continue
		}
		ddls = append(ddls, ddl)
		if strings.EqualFold(strings.TrimSpace(status.String), "DISABLED") {
			qTO, _ := quoteOracleIdent(trigOwner)
			qTN, _ := quoteOracleIdent(trigName)
			postAlters = append(postAlters, fmt.Sprintf("ALTER TRIGGER %s.%s DISABLE;", qTO, qTN))
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, nil, nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, nil, nil, cErr
	}
	return ddls, postAlters, unsupported, nil
}

// buildOracleCreateTableSQL reconstructs a clean, executable Oracle CREATE TABLE DDL statement.
// Identity columns are emitted as GENERATED BY DEFAULT [ON NULL] AS IDENTITY in Phase 2
// (even when source is GENERATED ALWAYS) so Phase 3 INSERTs can load exact original IDs
// without hitting ORA-32795; Phase 4 PostDataAlters restores GENERATED ALWAYS/BY DEFAULT
// and advances the sequence via START WITH LIMIT VALUE.
func buildOracleCreateTableSQL(
	owner, table string,
	cols []oracleExportColMeta,
	cons []oracleExportConstraint,
	notNullCols map[string]bool,
) (string, error) {
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		return "", err
	}
	qTable, err := quoteOracleIdent(table)
	if err != nil {
		return "", err
	}

	var lines []string
	for _, col := range cols {
		qCol, err := quoteOracleIdent(col.Name)
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "  %s %s", qCol, col.FormattedType)
		switch {
		case col.Virtual:
			fmt.Fprintf(&sb, " GENERATED ALWAYS AS (%s) VIRTUAL", col.DefaultExpr)
			if !col.Nullable {
				sb.WriteString(" NOT NULL")
			}
		case col.Identity:
			mode := "BY DEFAULT"
			if col.DefaultOnNull {
				mode = "BY DEFAULT ON NULL"
			}
			opts := parseOracleIdentityOptions(col.IdentityOpts)
			if opts != "" {
				fmt.Fprintf(&sb, " GENERATED %s AS IDENTITY (%s)", mode, opts)
			} else {
				fmt.Fprintf(&sb, " GENERATED %s AS IDENTITY", mode)
			}
		default:
			if col.DefaultExpr != "" {
				if col.DefaultOnNull {
					fmt.Fprintf(&sb, " DEFAULT ON NULL %s", col.DefaultExpr)
				} else {
					fmt.Fprintf(&sb, " DEFAULT %s", col.DefaultExpr)
				}
			}
			if !col.Nullable && !col.DefaultOnNull {
				sb.WriteString(" NOT NULL")
			}
		}
		lines = append(lines, sb.String())
	}

	for _, con := range cons {
		if con.Type == "C" && con.Generated == "GENERATED NAME" && isOracleAutoNotNullCheck(con.SearchCondition, notNullCols) {
			continue
		}
		clause, err := buildOracleConstraintClause(con)
		if err != nil {
			return "", err
		}
		if clause != "" {
			lines = append(lines, "  "+clause)
		}
	}

	return fmt.Sprintf("CREATE TABLE %s.%s (\n%s\n);", qOwner, qTable, strings.Join(lines, ",\n")), nil
}

func isOracleAutoNotNullCheck(searchCond string, notNullCols map[string]bool) bool {
	trimmed := strings.TrimSpace(searchCond)
	const suffix = " IS NOT NULL"
	if len(trimmed) <= len(suffix) || !strings.EqualFold(trimmed[len(trimmed)-len(suffix):], suffix) {
		return false
	}
	colPart := strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
	if len(colPart) >= 2 && colPart[0] == '"' && colPart[len(colPart)-1] == '"' {
		colName := strings.ReplaceAll(colPart[1:len(colPart)-1], `""`, `"`)
		return notNullCols[colName]
	}
	return notNullCols[strings.ToUpper(colPart)]
}

func buildOracleConstraintClause(con oracleExportConstraint) (string, error) {
	var sb strings.Builder
	// Omit system-generated SYS_C* constraint names so re-import never collides with Oracle's
	// internal SYS_C sequence; preserve all explicit user-defined constraint names verbatim.
	if con.Generated != "GENERATED NAME" && con.Name != "" {
		qName, err := quoteOracleIdent(con.Name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&sb, "CONSTRAINT %s ", qName)
	}

	switch con.Type {
	case "P":
		if len(con.Columns) == 0 {
			return "", nil
		}
		cols, err := quoteOracleIdentList(con.Columns)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&sb, "PRIMARY KEY (%s)", cols)
	case "U":
		if len(con.Columns) == 0 {
			return "", nil
		}
		cols, err := quoteOracleIdentList(con.Columns)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&sb, "UNIQUE (%s)", cols)
	case "C":
		if con.SearchCondition == "" {
			return "", nil
		}
		fmt.Fprintf(&sb, "CHECK (%s)", con.SearchCondition)
	case "R":
		if len(con.Columns) == 0 || len(con.RefColumns) == 0 || con.RefTableName == "" {
			return "", nil
		}
		localCols, err := quoteOracleIdentList(con.Columns)
		if err != nil {
			return "", err
		}
		refCols, err := quoteOracleIdentList(con.RefColumns)
		if err != nil {
			return "", err
		}
		qRefTable, err := quoteOracleIdent(con.RefTableName)
		if err != nil {
			return "", err
		}
		refTarget := qRefTable
		if con.ROwner != "" {
			qRefOwner, err := quoteOracleIdent(con.ROwner)
			if err != nil {
				return "", err
			}
			refTarget = qRefOwner + "." + qRefTable
		}
		fmt.Fprintf(&sb, "FOREIGN KEY (%s) REFERENCES %s (%s)", localCols, refTarget, refCols)
		switch con.DeleteRule {
		case "CASCADE":
			sb.WriteString(" ON DELETE CASCADE")
		case "SET NULL":
			sb.WriteString(" ON DELETE SET NULL")
		}
	default:
		return "", nil
	}

	if con.Deferrable == "DEFERRABLE" {
		sb.WriteString(" DEFERRABLE")
		if con.Deferred == "DEFERRED" {
			sb.WriteString(" INITIALLY DEFERRED")
		}
	}
	if con.Status == "DISABLED" {
		sb.WriteString(" DISABLE")
	}
	return sb.String(), nil
}

func quoteOracleIdentList(names []string) (string, error) {
	parts := make([]string, len(names))
	for i, n := range names {
		q, err := quoteOracleIdent(n)
		if err != nil {
			return "", err
		}
		parts[i] = q
	}
	return strings.Join(parts, ", "), nil
}

// parseOracleIdentityOptions converts SYS.ALL_TAB_IDENTITY_COLS.IDENTITY_OPTIONS
// (e.g. "START WITH: 1, INCREMENT BY: 1, MAX_VALUE: ..., MIN_VALUE: 1, CYCLE_FLAG: N, CACHE_SIZE: 20, ORDER_FLAG: N")
// into a valid Oracle identity sequence options clause without ever touching NEXTVAL.
func parseOracleIdentityOptions(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	kv := make(map[string]string)
	for _, part := range strings.Split(trimmed, ",") {
		colon := strings.IndexByte(part, ':')
		if colon < 0 {
			continue
		}
		k := strings.ToUpper(strings.TrimSpace(part[:colon]))
		v := strings.TrimSpace(part[colon+1:])
		if k != "" && v != "" {
			kv[k] = v
		}
	}
	var out []string
	if v := kv["START WITH"]; v != "" {
		out = append(out, "START WITH "+v)
	}
	if v := kv["INCREMENT BY"]; v != "" {
		out = append(out, "INCREMENT BY "+v)
	}
	if v := kv["MIN_VALUE"]; v != "" {
		out = append(out, "MINVALUE "+v)
	}
	if v := kv["MAX_VALUE"]; v != "" {
		out = append(out, "MAXVALUE "+v)
	}
	if v := kv["CACHE_SIZE"]; v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n <= 1 {
			out = append(out, "NOCACHE")
		} else {
			out = append(out, "CACHE "+v)
		}
	}
	if v := strings.ToUpper(kv["CYCLE_FLAG"]); v == "Y" {
		out = append(out, "CYCLE")
	} else if v == "N" {
		out = append(out, "NOCYCLE")
	}
	if v := strings.ToUpper(kv["ORDER_FLAG"]); v == "Y" {
		out = append(out, "ORDER")
	} else if v == "N" {
		out = append(out, "NOORDER")
	}
	if strings.EqualFold(kv["SCALE_FLAG"], "Y") {
		if strings.EqualFold(kv["EXTEND_FLAG"], "Y") {
			out = append(out, "SCALE EXTEND")
		} else {
			out = append(out, "SCALE NOEXTEND")
		}
	}
	return strings.Join(out, " ")
}

func buildOracleIdentityPostDataAlter(owner, table string, col oracleExportColMeta) (string, error) {
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		return "", err
	}
	qTable, err := quoteOracleIdent(table)
	if err != nil {
		return "", err
	}
	qCol, err := quoteOracleIdent(col.Name)
	if err != nil {
		return "", err
	}
	mode := "BY DEFAULT"
	if strings.EqualFold(col.IdentityGen, "ALWAYS") {
		mode = "ALWAYS"
	} else if col.DefaultOnNull {
		mode = "BY DEFAULT ON NULL"
	}
	return fmt.Sprintf("ALTER TABLE %s.%s MODIFY (%s GENERATED %s AS IDENTITY (START WITH LIMIT VALUE));",
		qOwner, qTable, qCol, mode), nil
}

func buildOracleCreateIndexSQL(tableOwner, tableName string, idx oracleExportIndex) (string, error) {
	if len(idx.Columns) == 0 {
		return "", fmt.Errorf("索引 %s.%s 缺少列定义", idx.Owner, idx.Name)
	}
	qIdxOwner, err := quoteOracleIdent(idx.Owner)
	if err != nil {
		return "", err
	}
	qIdxName, err := quoteOracleIdent(idx.Name)
	if err != nil {
		return "", err
	}
	qTblOwner, err := quoteOracleIdent(tableOwner)
	if err != nil {
		return "", err
	}
	qTblName, err := quoteOracleIdent(tableName)
	if err != nil {
		return "", err
	}

	colParts := make([]string, len(idx.Columns))
	for i, c := range idx.Columns {
		var keyExpr string
		if c.Expression != "" {
			keyExpr = c.Expression
		} else {
			qCol, err := quoteOracleIdent(c.ColumnName)
			if err != nil {
				return "", err
			}
			keyExpr = qCol
		}
		if c.Descend == "DESC" {
			keyExpr += " DESC"
		}
		colParts[i] = keyExpr
	}

	var sb strings.Builder
	sb.WriteString("CREATE ")
	if idx.Uniqueness == "UNIQUE" {
		sb.WriteString("UNIQUE ")
	}
	if strings.Contains(idx.IndexType, "BITMAP") {
		sb.WriteString("BITMAP ")
	}
	fmt.Fprintf(&sb, "INDEX %s.%s ON %s.%s (%s)", qIdxOwner, qIdxName, qTblOwner, qTblName, strings.Join(colParts, ", "))
	if strings.HasSuffix(idx.IndexType, "/REV") {
		sb.WriteString(" REVERSE")
	}
	sb.WriteByte(';')
	return sb.String(), nil
}

// buildOracleTriggerDDL reconstructs a schema-qualified CREATE OR REPLACE TRIGGER statement
// from SYS.ALL_TRIGGERS columns. Trailing "/" is intentionally NOT appended because
// transfer/sql_export.go writes the standalone "/" block terminator line.
func buildOracleTriggerDDL(trigOwner, trigName, description, whenClause, triggerBody, actionType string) (string, error) {
	body := strings.TrimSpace(triggerBody)
	if body == "" {
		return "", errors.New("触发器主体为空")
	}
	desc := strings.TrimSpace(description)
	if desc == "" {
		return "", errors.New("触发器描述头为空")
	}
	qOwner, err := quoteOracleIdent(trigOwner)
	if err != nil {
		return "", err
	}
	qName, err := quoteOracleIdent(trigName)
	if err != nil {
		return "", err
	}

	headerRest := stripLeadingOracleTriggerName(desc)
	if headerRest == "" {
		return "", errors.New("触发器描述头无法解析触发时机")
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "CREATE OR REPLACE TRIGGER %s.%s %s", qOwner, qName, headerRest)
	if trimmedWhen := strings.TrimSpace(whenClause); trimmedWhen != "" {
		fmt.Fprintf(&sb, "\nWHEN (%s)", trimmedWhen)
	}
	sb.WriteByte('\n')
	sb.WriteString(body)
	// Preserve PL/SQL trailing semicolon without altering CALL triggers.
	_ = actionType
	return sb.String(), nil
}

// stripLeadingOracleTriggerName strips the leading trigger identifier (owner.name or name,
// quoted or unquoted) from SYS.ALL_TRIGGERS.DESCRIPTION so we can prepend an explicitly
// schema-qualified "OWNER"."TRIGGER_NAME".
func stripLeadingOracleTriggerName(desc string) string {
	s := strings.TrimSpace(desc)
	if startsWithOracleTriggerTiming(s) {
		return s
	}
	next, ok := consumeOracleIdentToken(s, 0)
	if !ok {
		return s
	}
	j := skipASCIIWhitespace(s, next)
	if j < len(s) && s[j] == '.' {
		j = skipASCIIWhitespace(s, j+1)
		next2, ok2 := consumeOracleIdentToken(s, j)
		if !ok2 {
			return s
		}
		j = skipASCIIWhitespace(s, next2)
	}
	rest := strings.TrimSpace(s[j:])
	if rest == "" {
		return ""
	}
	return rest
}

func startsWithOracleTriggerTiming(s string) bool {
	upper := strings.ToUpper(s)
	for _, kw := range []string{"BEFORE ", "BEFORE\n", "BEFORE\t", "AFTER ", "AFTER\n", "AFTER\t", "INSTEAD ", "INSTEAD\n", "INSTEAD\t", "FOR ", "FOR\n", "FOR\t"} {
		if strings.HasPrefix(upper, kw) {
			return true
		}
	}
	return false
}

func consumeOracleIdentToken(s string, pos int) (int, bool) {
	if pos >= len(s) {
		return pos, false
	}
	if s[pos] == '"' {
		i := pos + 1
		for i < len(s) {
			if s[i] == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i += 2
					continue
				}
				return i + 1, true
			}
			i++
		}
		return pos, false
	}
	i := pos
	for i < len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' || c == '#' {
			i++
			continue
		}
		break
	}
	return i, i > pos
}

func skipASCIIWhitespace(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\r' || s[pos] == '\n') {
		pos++
	}
	return pos
}

// exportOracleProjectionExpr builds the export SELECT expression(s) for one column.
// Non-LOB columns emit 1 SQL expression; CLOB/NCLOB/BLOB emit a bounded (length, value) pair
// so NULL, EMPTY_CLOB()/EMPTY_BLOB(), and oversized LOBs are distinguished without transferring
// oversized LOB payloads across the wire.
func exportOracleProjectionExpr(col oracleExportColMeta, quotedCol string) ([]string, bool, int64) {
	if col.IsLOB {
		upper := strings.ToUpper(strings.TrimSpace(col.BaseType))
		capLimit := int64(maxOracleExportClobChars)
		if upper == "BLOB" {
			capLimit = int64(maxOracleExportBlobBytes)
		}
		lenExpr := fmt.Sprintf("CASE WHEN %s IS NULL THEN -1 ELSE SYS.DBMS_LOB.GETLENGTH(%s) END", quotedCol, quotedCol)
		valExpr := fmt.Sprintf("CASE WHEN %s IS NULL OR SYS.DBMS_LOB.GETLENGTH(%s) = 0 OR SYS.DBMS_LOB.GETLENGTH(%s) > %d THEN NULL ELSE %s END",
			quotedCol, quotedCol, quotedCol, capLimit, quotedCol)
		return []string{lenExpr, valExpr}, true, capLimit
	}

	switch col.ProjKind {
	case projDate:
		return []string{fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE TRIM(TO_CHAR(%s, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')) END", quotedCol, quotedCol)}, false, 0
	case projTimestamp:
		fmtStr := timestampFormatModel(col.TimestampScale)
		return []string{fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE TRIM(TO_CHAR(%s, '%s', 'NLS_CALENDAR=GREGORIAN')) END", quotedCol, quotedCol, fmtStr)}, false, 0
	case projTimestampTZ:
		fmtStr := timestampFormatModel(col.TimestampScale)
		return []string{fmt.Sprintf(
			"CASE WHEN %s IS NULL THEN NULL WHEN SUBSTR(TO_CHAR(%s, 'TZR'), 1, 1) IN ('+', '-') THEN TRIM(TO_CHAR(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN')) ELSE TRIM(TO_CHAR(%s, '%s TZR', 'NLS_CALENDAR=GREGORIAN')) END",
			quotedCol, quotedCol, quotedCol, fmtStr, quotedCol, fmtStr,
		)}, false, 0
	case projTimestampLTZ:
		fmtStr := timestampFormatModel(col.TimestampScale)
		return []string{fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE TRIM(TO_CHAR(%s, '%s', 'NLS_CALENDAR=GREGORIAN')) || ' ' || SESSIONTIMEZONE END", quotedCol, quotedCol, fmtStr)}, false, 0
	case projInterval:
		return []string{fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE TO_CHAR(%s) END", quotedCol, quotedCol)}, false, 0
	case projZeroLenChar:
		return []string{fmt.Sprintf("CAST(%s AS VARCHAR2(1))", quotedCol)}, false, 0
	case projZeroLenNChar:
		return []string{fmt.Sprintf("CAST(%s AS NVARCHAR2(1))", quotedCol)}, false, 0
	case projZeroLenRaw:
		return []string{fmt.Sprintf("CAST(%s AS RAW(1))", quotedCol)}, false, 0
	default:
		return []string{quotedCol}, false, 0
	}
}

type oracleExportScanPlan struct {
	colMeta  dto.ColumnMeta
	isLOB    bool
	isBinary bool
	maxLen   int64
	sqlIdx0  int
	sqlIdx1  int
}

// StreamTableForExport implements driver.TableExportRowStreamer for Oracle.
// It projects DATE/TIMESTAMP/TSTZ/TSLTZ/INTERVAL into NLS-independent Gregorian text
// without TZH:TZM+TZR collisions, and projects CLOB/NCLOB/BLOB via bounded paired
// (length, value) expressions that distinguish NULL from EMPTY_CLOB()/EMPTY_BLOB()
// and fail closed with ErrStatementTooLarge before transferring oversized LOBs.
func (c *Conn) StreamTableForExport(ctx context.Context, db, schema, table string, columns []string) (driver.RowStream, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出缺少目标表名", "")
	}
	if len(columns) == 0 {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出列清单不能为空", "")
	}
	owner := schema
	if owner == "" {
		owner = c.currentSchema()
	}
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		return nil, err
	}
	qTable, err := quoteOracleIdent(table)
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
	interruptDone := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		c.AbortInFlight()
		close(interruptDone)
	})

	ownsTx := false
	failCleanup := func(tx *sql.Tx, rows *sql.Rows, cause error) (driver.RowStream, error) {
		if rows != nil {
			_ = rows.Close()
		}
		if ownsTx && tx != nil {
			_ = c.rollbackReadOnlyTx(tx)
		}
		if !stopInterrupt() {
			<-interruptDone
		}
		ctxErr := ctx.Err()
		appErr := classify(cause, false)
		if ctxErr != nil || appErr.Code == dto.ErrSessionLost {
			c.AbortInFlight()
		}
		<-c.active
		if ctxErr != nil {
			return nil, classify(ctxErr, false)
		}
		if c.closed.Load() && appErr.Code != dto.ErrSessionLost {
			return nil, classify(net.ErrClosed, false)
		}
		return nil, appErr
	}

	var tx *sql.Tx
	if c.exportTx != nil {
		tx = c.exportTx
	} else {
		var bErr error
		tx, bErr = c.beginReadOnlyTx(physicalCtx)
		if bErr != nil {
			return failCleanup(nil, nil, bErr)
		}
		ownsTx = true
	}

	allCols, err := loadOracleExportColumns(physicalCtx, tx, owner, table)
	if err != nil {
		return failCleanup(tx, nil, err)
	}
	colByName := make(map[string]oracleExportColMeta, len(allCols))
	for _, col := range allCols {
		colByName[col.Name] = col
	}

	var projExprs []string
	plan := make([]oracleExportScanPlan, 0, len(columns))
	colMetas := make([]dto.ColumnMeta, 0, len(columns))

	for _, name := range columns {
		col, ok := colByName[name]
		if !ok {
			return failCleanup(tx, nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 中不存在列 %q", owner, table, name), name))
		}
		if col.Unsupported != "" {
			return failCleanup(tx, nil, dto.NewAppError(dto.ErrUnsupported, col.Unsupported, name))
		}
		qCol, qErr := quoteOracleIdent(col.Name)
		if qErr != nil {
			return failCleanup(tx, nil, qErr)
		}
		exprs, isLOB, maxLen := exportOracleProjectionExpr(col, qCol)
		idx0 := len(projExprs)
		projExprs = append(projExprs, exprs...)
		idx1 := -1
		if isLOB {
			idx1 = idx0 + 1
		}
		cm := dto.ColumnMeta{
			Name:         col.Name,
			DatabaseType: col.FormattedType,
			Kind:         col.ValueKind,
			Nullable:     col.Nullable,
		}
		colMetas = append(colMetas, cm)
		plan = append(plan, oracleExportScanPlan{
			colMeta:  cm,
			isLOB:    isLOB,
			isBinary: strings.EqualFold(strings.TrimSpace(col.BaseType), "BLOB"),
			maxLen:   maxLen,
			sqlIdx0:  idx0,
			sqlIdx1:  idx1,
		})
	}

	selectSQL := fmt.Sprintf("SELECT %s FROM %s.%s", strings.Join(projExprs, ", "), qOwner, qTable)
	rows, err := tx.QueryContext(physicalCtx, selectSQL)
	if err != nil {
		return failCleanup(tx, nil, err)
	}

	return &oracleExportRowStream{
		conn:          c,
		tx:            tx,
		ownsTx:        ownsTx,
		rows:          rows,
		cols:          colMetas,
		plan:          plan,
		sqlColCount:   len(projExprs),
		ctx:           ctx,
		stopInterrupt: stopInterrupt,
		interruptDone: interruptDone,
	}, nil
}

type oracleExportRowStream struct {
	conn          *Conn
	tx            *sql.Tx
	ownsTx        bool
	rows          *sql.Rows
	cols          []dto.ColumnMeta
	plan          []oracleExportScanPlan
	sqlColCount   int
	ctx           context.Context
	stopInterrupt func() bool
	interruptDone chan struct{}
	closeOnce     sync.Once
	closed        bool
	closeErr      error
}

func (s *oracleExportRowStream) Columns() []dto.ColumnMeta {
	return s.cols
}

func (s *oracleExportRowStream) Next(registerBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
	if s.closed {
		return nil, false, nil
	}
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return nil, false, s.classifyStreamErr(err)
		}
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			return nil, false, s.classifyStreamErr(ctxErr)
		}
		return nil, false, nil
	}
	vals := make([]any, s.sqlColCount)
	ptrs := make([]any, s.sqlColCount)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := s.rows.Scan(ptrs...); err != nil {
		return nil, false, s.classifyStreamErr(err)
	}

	cells := make([]dto.CellValue, len(s.plan))
	for i, item := range s.plan {
		if !item.isLOB {
			cells[i] = decodeOracleCell(item.colMeta, vals[item.sqlIdx0], registerBlob)
			continue
		}
		cell, err := decodeOracleExportLOBCell(item, vals[item.sqlIdx0], vals[item.sqlIdx1], registerBlob)
		if err != nil {
			return nil, false, err
		}
		cells[i] = cell
	}
	return cells, true, nil
}

func decodeOracleExportLOBCell(item oracleExportScanPlan, rawLen, rawVal any, registerBlob driver.BlobRegistrar) (dto.CellValue, error) {
	lobLen, err := parseOracleInt64(rawLen)
	if err != nil {
		return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 LOB 长度标记解析失败", item.colMeta.Name), err.Error())
	}
	if lobLen < 0 {
		return dto.CellValue{Kind: dto.KindNull}, nil
	}
	if lobLen == 0 {
		if item.isBinary {
			return dto.CellValue{Kind: dto.KindBinary, Text: "0x", ByteLength: 0}, nil
		}
		return dto.CellValue{Kind: dto.KindString, Text: "", ByteLength: 0}, nil
	}
	if item.maxLen > 0 && lobLen > item.maxLen {
		unit := "字符"
		if item.isBinary {
			unit = "字节"
		}
		return dto.CellValue{}, dto.NewAppError(
			dto.ErrStatementTooLarge,
			fmt.Sprintf("列 %s 的 LOB 值长度 (%d %s) 超过单句流式导出安全上限 (%d %s)，已终止导出", item.colMeta.Name, lobLen, unit, item.maxLen, unit),
			fmt.Sprintf("column=%s len=%d limit=%d", item.colMeta.Name, lobLen, item.maxLen),
		)
	}

	switch v := rawVal.(type) {
	case nil:
		return dto.CellValue{}, dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的非空 LOB (长度 %d) 未返回有效内容，已终止导出以避免静默写入 NULL", item.colMeta.Name, lobLen),
			item.colMeta.Name,
		)
	case *oraTypes.Clob:
		if v == nil {
			return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 CLOB 内容无效", item.colMeta.Name), item.colMeta.Name)
		}
		val, vErr := v.Value()
		if vErr != nil || val == nil {
			return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 CLOB 内容解码失败", item.colMeta.Name), item.colMeta.Name)
		}
		return decodeOracleCell(item.colMeta, val, registerBlob), nil
	case oraTypes.Clob:
		val, vErr := v.Value()
		if vErr != nil || val == nil {
			return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 CLOB 内容解码失败", item.colMeta.Name), item.colMeta.Name)
		}
		return decodeOracleCell(item.colMeta, val, registerBlob), nil
	case *oraTypes.Blob:
		if v == nil {
			return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 BLOB 内容无效", item.colMeta.Name), item.colMeta.Name)
		}
		val, vErr := v.Value()
		if vErr != nil || val == nil {
			return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 BLOB 内容解码失败", item.colMeta.Name), item.colMeta.Name)
		}
		return decodeOracleCell(item.colMeta, val, registerBlob), nil
	case oraTypes.Blob:
		val, vErr := v.Value()
		if vErr != nil || val == nil {
			return dto.CellValue{}, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("列 %s 的 BLOB 内容解码失败", item.colMeta.Name), item.colMeta.Name)
		}
		return decodeOracleCell(item.colMeta, val, registerBlob), nil
	default:
		return decodeOracleCell(item.colMeta, rawVal, registerBlob), nil
	}
}

func parseOracleInt64(raw any) (int64, error) {
	switch v := raw.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("uint64 overflow: %d", v)
		}
		return int64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("non-integer float64: %v", v)
		}
		return int64(v), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	case []byte:
		return strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
	case oraTypes.Number:
		s, err := v.String()
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	case *oraTypes.Number:
		if v == nil {
			return 0, errors.New("nil Number")
		}
		s, err := v.String()
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	default:
		return 0, fmt.Errorf("unexpected LOB length type %T", raw)
	}
}

func (s *oracleExportRowStream) classifyStreamErr(err error) error {
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		s.conn.AbortInFlight()
		return classify(ctxErr, false)
	}
	appErr := classify(err, false)
	if s.conn.closed.Load() && appErr.Code != dto.ErrSessionLost {
		return classify(net.ErrClosed, false)
	}
	if appErr.Code == dto.ErrSessionLost {
		s.conn.AbortInFlight()
	}
	return appErr
}

func (s *oracleExportRowStream) Close() error {
	s.closeOnce.Do(func() {
		s.closed = true
		var rowsErr error
		if s.rows != nil {
			rowsErr = s.rows.Close()
		}
		var rbErr error
		if s.ownsTx && s.tx != nil {
			rbErr = s.conn.rollbackReadOnlyTx(s.tx)
		}
		if s.stopInterrupt != nil && !s.stopInterrupt() {
			<-s.interruptDone
		}
		var err error
		if rbErr != nil {
			err = rbErr
		} else if rowsErr != nil {
			err = rowsErr
		}
		var ctxErr error
		if s.ctx != nil {
			ctxErr = s.ctx.Err()
		}
		var appErr *dto.AppError
		if err != nil {
			appErr = classify(err, false)
		}
		if ctxErr != nil || (appErr != nil && appErr.Code == dto.ErrSessionLost) {
			s.conn.AbortInFlight()
		}
		<-s.conn.active
		if ctxErr != nil {
			s.closeErr = classify(ctxErr, false)
			return
		}
		if appErr != nil {
			if s.conn.closed.Load() && appErr.Code != dto.ErrSessionLost {
				s.closeErr = classify(net.ErrClosed, false)
				return
			}
			s.closeErr = appErr
		}
	})
	return s.closeErr
}
