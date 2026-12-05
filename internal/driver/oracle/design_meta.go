package oracle

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"sort"
	"strings"
	"unicode/utf8"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

var (
	_ driver.TableDesignInspector   = (*Conn)(nil)
	_ driver.OracleDesignerExecutor = (*Conn)(nil)
)

// InspectTableDesign implements driver.TableDesignInspector for Oracle.
// Runs inside a short SET TRANSACTION READ ONLY snapshot (retrying across post-DDL ORA-01466 windows)
// and reads table options, OBJECT_ID/DATA_OBJECT_ID, columns (including identity ALWAYS / BY DEFAULT /
// BY DEFAULT ON NULL, virtual columns, defaults, comments), constraints (PK ordinals, FK, CHECK excluding
// auto-generated NOT NULL checks), indexes (including PK/UNIQUE and function-based indexes), triggers,
// and dependent views from SYS.ALL_* views, producing a deterministic SHA-256 fingerprint.
func (c *Conn) InspectTableDesign(ctx context.Context, db, schema, table string) (*dto.TableDesignSpec, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 表设计器缺少目标表名", "")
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

	var spec *dto.TableDesignSpec
	err := c.use(ctx, func(physCtx context.Context) error {
		if c.exportTx != nil {
			sp, iErr := c.inspectTableDesignWith(physCtx, c.exportTx, owner, table)
			if iErr != nil {
				return iErr
			}
			spec = sp
			return nil
		}

		runShort := func() (*dto.TableDesignSpec, error) {
			tx, bErr := c.beginReadOnlyTx(physCtx)
			if bErr != nil {
				return nil, bErr
			}
			sp, iErr := c.inspectTableDesignWith(physCtx, tx, owner, table)
			if rbErr := c.rollbackReadOnlyTx(tx); rbErr != nil {
				return nil, rbErr
			}
			return sp, iErr
		}

		var (
			sp   *dto.TableDesignSpec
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

func (c *Conn) inspectTableDesignWith(ctx context.Context, q sqlQuerier, owner, table string) (*dto.TableDesignSpec, error) {
	spec := &dto.TableDesignSpec{
		Database:    c.route,
		Schema:      owner,
		Table:       table,
		Dialect:     dto.EngineOracle,
		Engine:      "Heap",
		Columns:     make([]dto.DesignerColumn, 0),
		Indexes:     make([]dto.DesignerIndex, 0),
		ForeignKeys: make([]dto.DesignerForeignKey, 0),
		Checks:      make([]dto.DesignerCheck, 0),
		ReadOnly:    c.readOnly,
	}

	// 1. Verify table existence, physical OBJECT_ID/DATA_OBJECT_ID, owner user_id, READ_ONLY, and table comment.
	const tblSQL = `SELECT t.temporary, t.iot_type, t.partitioned, t.nested, t.secondary, NVL(t.dropped, 'NO'),
		NVL(t.read_only, 'NO'),
		o.object_id, o.data_object_id, u.user_id, tc.comments,
		CASE WHEN EXISTS (SELECT 1 FROM SYS.ALL_MVIEWS mv WHERE mv.owner = t.owner AND mv.container_name = t.table_name) THEN 'Y' ELSE 'N' END,
		CASE WHEN EXISTS (SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES et WHERE et.owner = t.owner AND et.table_name = t.table_name) THEN 'Y' ELSE 'N' END,
		CASE WHEN EXISTS (SELECT 1 FROM SYS.ALL_OBJECT_TABLES ot WHERE ot.owner = t.owner AND ot.table_name = t.table_name) THEN 'Y' ELSE 'N' END
		FROM SYS.ALL_TABLES t
		JOIN SYS.ALL_OBJECTS o
		  ON o.owner = t.owner
		 AND o.object_name = t.table_name
		 AND o.object_type = 'TABLE'
		 AND o.subobject_name IS NULL
		LEFT JOIN SYS.ALL_USERS u
		  ON u.username = t.owner
		LEFT JOIN SYS.ALL_TAB_COMMENTS tc
		  ON tc.owner = t.owner
		 AND tc.table_name = t.table_name
		 AND tc.table_type = 'TABLE'
		WHERE t.owner = :1 AND t.table_name = :2`

	var (
		temporary, iotType, partitioned, nested, secondary, dropped sql.NullString
		tblReadOnly, tableComment                                   sql.NullString
		objectID, dataObjectID, ownerUserID                         sql.NullInt64
		isMVContainer, isExternal, isObjectTable                    string
	)
	err := q.QueryRowContext(ctx, tblSQL, owner, table).Scan(
		&temporary, &iotType, &partitioned, &nested, &secondary, &dropped,
		&tblReadOnly,
		&objectID, &dataObjectID, &ownerUserID, &tableComment,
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
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 为 %s，表设计器仅支持本地普通基表", owner, table, objType))
		return spec, nil
	}
	if err != nil {
		return nil, err
	}

	spec.Engine = oracleTableEngineLabel(temporary.String, iotType.String, partitioned.String)
	spec.Comment = tableComment.String
	if strings.EqualFold(tblReadOnly.String, "YES") {
		spec.ReadOnly = true
	}

	var objIDVal, dataObjIDVal int64
	if objectID.Valid {
		objIDVal = objectID.Int64
	}
	if dataObjectID.Valid {
		dataObjIDVal = dataObjectID.Int64
	}
	if objIDVal > 0 && objIDVal <= math.MaxUint32 {
		id := c.Identity()
		dbOID := nonZeroFNV32a(fmt.Sprintf("oracle|%s|%s|%s",
			strings.ToUpper(id.DatabaseUniqueName),
			strings.ToUpper(id.PDB),
			strings.ToUpper(id.Service),
		))
		var schemaOID uint32
		if ownerUserID.Valid && ownerUserID.Int64 > 0 && ownerUserID.Int64 <= math.MaxUint32 {
			schemaOID = uint32(ownerUserID.Int64)
		}
		spec.TableIdentity = &dto.TableIdentity{
			DatabaseOID: dbOID,
			SchemaOID:   schemaOID,
			RelationOID: uint32(objIDVal),
		}
	}

	if strings.EqualFold(dropped.String, "YES") || strings.HasPrefix(table, "BIN$") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 位于回收站或已删除，不支持表设计", owner, table))
	}
	if isMVContainer == "Y" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s.%s 为物化视图底层容器表，不支持作为普通表设计", owner, table))
	}
	if isExternal == "Y" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为外部表 (EXTERNAL TABLE)，不支持表设计", owner, table))
	}
	if isObjectTable == "Y" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为对象表 (OBJECT TABLE)，不支持表设计", owner, table))
	}
	if strings.EqualFold(nested.String, "YES") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为嵌套表 (NESTED TABLE)，不支持表设计", owner, table))
	}
	if strings.EqualFold(secondary.String, "Y") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为域索引辅助表 (SECONDARY)，不支持表设计", owner, table))
	}
	if strings.EqualFold(temporary.String, "Y") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为临时表 (TEMPORARY)，暂不支持表设计", owner, table))
	}
	if strings.TrimSpace(iotType.String) != "" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为索引组织表 (%s)，暂不支持表设计", owner, table, strings.TrimSpace(iotType.String)))
	}
	if strings.EqualFold(partitioned.String, "YES") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s.%s 为分区表 (PARTITIONED)，暂不支持表设计", owner, table))
	}
	if len(spec.UnsupportedReasons) > 0 {
		spec.Fingerprint = computeOracleDesignFingerprint(spec, objIDVal, dataObjIDVal)
		return spec, nil
	}

	// 2. Columns via loadOracleExportColumns + column comments from SYS.ALL_COL_COMMENTS.
	cols, err := loadOracleExportColumns(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s.%s 不含可见列或当前 Oracle 账号无权查看", owner, table), table)
	}

	colComments := make(map[string]string)
	cmRows, cmErr := q.QueryContext(ctx,
		`SELECT column_name, comments
		 FROM SYS.ALL_COL_COMMENTS
		 WHERE owner = :1 AND table_name = :2 AND comments IS NOT NULL`, owner, table)
	if cmErr != nil {
		return nil, cmErr
	}
	for cmRows.Next() {
		var cName, cmText string
		if scanErr := cmRows.Scan(&cName, &cmText); scanErr != nil {
			_ = cmRows.Close()
			return nil, scanErr
		}
		colComments[cName] = cmText
	}
	if rErr := cmRows.Err(); rErr != nil {
		_ = cmRows.Close()
		return nil, rErr
	}
	if closeErr := cmRows.Close(); closeErr != nil {
		return nil, closeErr
	}

	notNullColSet := make(map[string]bool, len(cols))
	colIdxByName := make(map[string]int, len(cols))
	for _, col := range cols {
		if !col.Nullable {
			notNullColSet[col.Name] = true
		}
		identityKind := ""
		if col.Identity {
			if strings.EqualFold(col.IdentityGen, "ALWAYS") {
				identityKind = "always"
			} else if col.DefaultOnNull {
				identityKind = "by_default_on_null"
			} else {
				identityKind = "by_default"
			}
		}
		var defaultPtr *string
		genExpr := ""
		if col.Virtual {
			genExpr = strings.TrimSpace(col.DefaultExpr)
		} else if !col.Identity && strings.TrimSpace(col.DefaultExpr) != "" {
			v := strings.TrimSpace(col.DefaultExpr)
			defaultPtr = &v
		}

		colIdxByName[col.Name] = len(spec.Columns)
		spec.Columns = append(spec.Columns, dto.DesignerColumn{
			OriginalName:    col.Name,
			Name:            col.Name,
			DataType:        col.FormattedType,
			Nullable:        col.Nullable,
			DefaultExpr:     defaultPtr,
			AutoIncrement:   col.Identity,
			IdentityKind:    identityKind,
			IsGenerated:     col.Virtual,
			GeneratedExpr:   genExpr,
			GeneratedStored: false,
			Comment:         colComments[col.Name],
		})
	}

	// 3. Constraints (PK ordinals, FK, CHECK excluding auto-generated NOT NULL checks).
	cons, conUnsupported, err := loadOracleExportConstraints(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	spec.UnsupportedReasons = append(spec.UnsupportedReasons, conUnsupported...)

	fkModifiers, err := loadOracleFKModifiers(ctx, q, owner, table, cons)
	if err != nil {
		return nil, err
	}

	pkIndexOwner := ""
	pkIndexName := ""
	for _, con := range cons {
		switch con.Type {
		case "P":
			pkIndexOwner = con.IndexOwner
			pkIndexName = con.IndexName
			for idx, colName := range con.Columns {
				if ci, ok := colIdxByName[colName]; ok {
					spec.Columns[ci].PrimaryKey = true
					spec.Columns[ci].PrimaryKeyOrdinal = idx + 1
				}
			}
		case "C":
			if con.Generated == "GENERATED NAME" && isOracleAutoNotNullCheck(con.SearchCondition, notNullColSet) {
				continue
			}
			spec.Checks = append(spec.Checks, dto.DesignerCheck{
				OriginalName: con.Name,
				Name:         con.Name,
				Expression:   strings.TrimSpace(con.SearchCondition),
			})
		case "R":
			spec.ForeignKeys = append(spec.ForeignKeys, dto.DesignerForeignKey{
				OriginalName: con.Name,
				Name:         con.Name,
				Columns:      append([]string(nil), con.Columns...),
				RefSchema:    con.ROwner,
				RefTable:     con.RefTableName,
				RefColumns:   append([]string(nil), con.RefColumns...),
				OnUpdate:     "",
				OnDelete:     con.DeleteRule,
				Deferrable:   formatOracleDeferrable(con.Deferrable, con.Deferred),
				Modifier:     fkModifiers[con.Name],
			})
		}
	}

	if createSQL, cErr := buildOracleCreateTableSQL(owner, table, cols, cons, notNullColSet); cErr == nil {
		spec.CreateTableSQL = createSQL
	}

	// 4. All valid indexes (including PK/UNIQUE backing indexes and standalone/function-based indexes).
	constraintNameByIndex := mapOracleIndexConstraintNames(owner, cons)
	allIndexes, err := loadOracleDesignIndexes(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	for _, idx := range allIndexes {
		isPrimary := pkIndexName != "" && idx.Name == pkIndexName && (pkIndexOwner == "" || idx.Owner == pkIndexOwner)
		isExpr := strings.HasPrefix(idx.IndexType, "FUNCTION-BASED")
		idxCols := make([]string, 0, len(idx.Columns))
		for _, ic := range idx.Columns {
			if ic.Expression != "" {
				isExpr = true
				idxCols = append(idxCols, ic.Expression)
			} else if ic.ColumnName != "" {
				idxCols = append(idxCols, ic.ColumnName)
			}
		}
		rawCreateSQL := ""
		if !isPrimary {
			if sqlStr, bErr := buildOracleCreateIndexSQL(owner, table, idx); bErr == nil {
				rawCreateSQL = sqlStr
			}
		}
		idxOwner := idx.Owner
		if idxOwner == "" {
			idxOwner = owner
		}
		conName := constraintNameByIndex[oracleIdxOwnerName{owner: idxOwner, name: idx.Name}]
		spec.Indexes = append(spec.Indexes, dto.DesignerIndex{
			OriginalName:   idx.Name,
			Name:           idx.Name,
			Unique:         idx.Uniqueness == "UNIQUE",
			Method:         idx.IndexType,
			Columns:        idxCols,
			ConstraintName: conName,
			IsPrimary:      isPrimary,
			IsExpression:   isExpr,
			RawCreateSQL:   rawCreateSQL,
		})
	}
	sort.Slice(spec.Indexes, func(i, j int) bool {
		if spec.Indexes[i].IsPrimary != spec.Indexes[j].IsPrimary {
			return spec.Indexes[i].IsPrimary
		}
		return spec.Indexes[i].Name < spec.Indexes[j].Name
	})

	// 5. Table triggers from SYS.ALL_TRIGGERS.
	triggers, err := loadOracleDesignTriggers(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	spec.Triggers = triggers

	// 6. Dependent views from SYS.ALL_DEPENDENCIES.
	depViews, err := loadOracleDependentViews(ctx, q, owner, table)
	if err != nil {
		return nil, err
	}
	spec.DependentViews = depViews

	// 7. Deterministic SHA-256 fingerprint including Oracle OBJECT_ID and DATA_OBJECT_ID.
	spec.Fingerprint = computeOracleDesignFingerprint(spec, objIDVal, dataObjIDVal)

	return spec, nil
}

type oracleIdxOwnerName struct {
	owner string
	name  string
}

// mapOracleIndexConstraintNames maps each Oracle PK ('P') or UNIQUE ('U') backing index
// (index_owner, index_name) to its owning ALL_CONSTRAINTS.CONSTRAINT_NAME so planner constraint
// rename validation reserves PK/UNIQUE constraint names even when index_name != constraint_name.
// Primary key constraints ('P') take precedence over UNIQUE ('U') if sharing an index.
func mapOracleIndexConstraintNames(tableOwner string, cons []oracleExportConstraint) map[oracleIdxOwnerName]string {
	out := make(map[oracleIdxOwnerName]string)
	for _, passType := range []string{"P", "U"} {
		for _, con := range cons {
			if con.Type != passType || con.Name == "" || con.IndexName == "" {
				continue
			}
			idxOwner := con.IndexOwner
			if idxOwner == "" {
				idxOwner = tableOwner
			}
			key := oracleIdxOwnerName{owner: idxOwner, name: con.IndexName}
			if _, exists := out[key]; !exists {
				out[key] = con.Name
			}
		}
	}
	return out
}

func loadOracleDesignIndexes(ctx context.Context, q sqlQuerier, owner, table string) ([]oracleExportIndex, error) {
	// Pass empty backingIndexes so loadOracleExportStandaloneIndexes returns ALL valid non-LOB indexes
	// (including PK and UNIQUE backing indexes), letting InspectTableDesign tag IsPrimary accurately.
	indexes, _, err := loadOracleExportStandaloneIndexes(ctx, q, owner, table, nil)
	return indexes, err
}

func loadOracleDesignTriggers(ctx context.Context, q sqlQuerier, owner, table string) ([]dto.DesignerTrigger, error) {
	const trigSQL = `SELECT owner, trigger_name, trigger_type, triggering_event, description, when_clause, trigger_body, action_type, status
		FROM SYS.ALL_TRIGGERS
		WHERE table_owner = :1
		  AND table_name = :2
		ORDER BY owner, trigger_name`

	rows, err := q.QueryContext(ctx, trigSQL, owner, table)
	if err != nil {
		return nil, err
	}
	var out []dto.DesignerTrigger
	for rows.Next() {
		var (
			trigOwner, trigName                                      string
			trigType, trigEvent, desc, whenClause, body, act, status sql.NullString
		)
		if scanErr := rows.Scan(&trigOwner, &trigName, &trigType, &trigEvent, &desc, &whenClause, &body, &act, &status); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		def := ""
		if ddl, bErr := buildOracleTriggerDDL(trigOwner, trigName, desc.String, whenClause.String, body.String, strings.ToUpper(strings.TrimSpace(act.String))); bErr == nil {
			def = ddl
		} else {
			def = strings.TrimSpace(desc.String + "\n" + body.String)
		}
		out = append(out, dto.DesignerTrigger{
			Name:       trigName,
			Timing:     normalizeOracleTriggerTiming(trigType.String),
			Event:      strings.ToUpper(strings.TrimSpace(trigEvent.String)),
			Status:     strings.ToUpper(strings.TrimSpace(status.String)),
			Definition: def,
		})
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, cErr
	}
	return out, nil
}

func normalizeOracleTriggerTiming(rawType string) string {
	upper := strings.ToUpper(strings.TrimSpace(rawType))
	switch {
	case strings.HasPrefix(upper, "BEFORE"):
		return "BEFORE"
	case strings.HasPrefix(upper, "AFTER"):
		return "AFTER"
	case strings.HasPrefix(upper, "INSTEAD OF"):
		return "INSTEAD OF"
	case strings.HasPrefix(upper, "COMPOUND"):
		return "COMPOUND"
	default:
		return upper
	}
}

const (
	maxOracleDependentViewDisplayBytes = 65536
	maxOracleDependentViewHashBytes    = 4 << 20
)

type oracleViewRevision struct {
	objectID    sql.NullInt64
	lastDDLTime string
	specTS      string
	status      string
	readable    bool
}

func formatOracleDeferrable(deferrable, deferred string) string {
	if !strings.EqualFold(strings.TrimSpace(deferrable), "DEFERRABLE") {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(deferred), "DEFERRED") {
		return "DEFERRABLE INITIALLY DEFERRED"
	}
	return "DEFERRABLE INITIALLY IMMEDIATE"
}

func formatOracleFKModifier(status, validated string) string {
	st := strings.ToUpper(strings.TrimSpace(status))
	val := strings.ToUpper(strings.TrimSpace(validated))
	switch st {
	case "DISABLED":
		if val == "VALIDATED" {
			return "DISABLE VALIDATE"
		}
		if val == "NOT VALIDATED" {
			return "DISABLE NOVALIDATE"
		}
		return "DISABLE"
	case "ENABLED", "":
		if val == "NOT VALIDATED" {
			return "ENABLE NOVALIDATE"
		}
		return ""
	default:
		return ""
	}
}

func loadOracleFKModifiers(ctx context.Context, q sqlQuerier, owner, table string, cons []oracleExportConstraint) (map[string]string, error) {
	hasFK := false
	for _, con := range cons {
		if con.Type == "R" {
			hasFK = true
			break
		}
	}
	out := make(map[string]string)
	if !hasFK {
		return out, nil
	}
	rows, err := q.QueryContext(ctx,
		`SELECT constraint_name, status, validated
		 FROM SYS.ALL_CONSTRAINTS
		 WHERE owner = :1 AND table_name = :2 AND constraint_type = 'R'`,
		owner, table)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		var status, validated sql.NullString
		if scanErr := rows.Scan(&name, &status, &validated); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if mod := formatOracleFKModifier(status.String, validated.String); mod != "" {
			out[name] = mod
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, cErr
	}
	return out, nil
}

func loadOracleDependentViews(ctx context.Context, q sqlQuerier, owner, table string) ([]dto.DesignerDependentView, error) {
	const depSQL = `SELECT DISTINCT d.owner, d.name, d.type
		FROM SYS.ALL_DEPENDENCIES d
		WHERE d.referenced_owner = :1
		  AND d.referenced_name = :2
		  AND d.referenced_type = 'TABLE'
		  AND d.type IN ('VIEW', 'MATERIALIZED VIEW')
		ORDER BY d.owner, d.name, d.type`

	rows, err := q.QueryContext(ctx, depSQL, owner, table)
	if err != nil {
		if isOracleOptionalDictDenied(err) {
			return nil, nil
		}
		return nil, err
	}
	type depItem struct {
		owner   string
		name    string
		objType string
	}
	var items []depItem
	for rows.Next() {
		var vOwner, vName, vType string
		if scanErr := rows.Scan(&vOwner, &vName, &vType); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		items = append(items, depItem{
			owner:   vOwner,
			name:    vName,
			objType: strings.ToUpper(strings.TrimSpace(vType)),
		})
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, cErr
	}

	out := make([]dto.DesignerDependentView, 0, len(items))
	for _, it := range items {
		displayName := it.name
		if it.owner != "" && it.owner != owner {
			displayName = it.owner + "." + it.name
		}
		def, bequeath, dErr := loadOracleDependentViewDefinition(ctx, q, it.owner, it.name, it.objType)
		if dErr != nil {
			return nil, dErr
		}
		out = append(out, dto.DesignerDependentView{
			Name:       displayName,
			Definition: def,
			Bequeath:   bequeath,
		})
	}
	return out, nil
}

func loadOracleViewRevision(ctx context.Context, q sqlQuerier, vOwner, vName, vType string) (oracleViewRevision, error) {
	var (
		objID                sql.NullInt64
		ddlTime, ts, status  sql.NullString
	)
	err := q.QueryRowContext(ctx,
		`SELECT object_id,
		        TO_CHAR(last_ddl_time, 'YYYY-MM-DD"T"HH24:MI:SS'),
		        timestamp,
		        status
		 FROM SYS.ALL_OBJECTS
		 WHERE owner = :1 AND object_name = :2 AND object_type = :3 AND subobject_name IS NULL`,
		vOwner, vName, vType).Scan(&objID, &ddlTime, &ts, &status)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isOracleOptionalDictDenied(err) {
			return oracleViewRevision{}, nil
		}
		return oracleViewRevision{}, err
	}
	return oracleViewRevision{
		objectID:    objID,
		lastDDLTime: strings.TrimSpace(ddlTime.String),
		specTS:      strings.TrimSpace(ts.String),
		status:      strings.ToUpper(strings.TrimSpace(status.String)),
		readable:    true,
	}, nil
}

func loadOracleDependentViewDefinition(ctx context.Context, q sqlQuerier, vOwner, vName, vType string) (string, string, error) {
	var textLen sql.NullInt64
	var rawText, bequeathCol sql.NullString
	var err error

	switch vType {
	case "VIEW":
		err = q.QueryRowContext(ctx,
			`SELECT text_length, text, bequeath
			 FROM SYS.ALL_VIEWS
			 WHERE owner = :1 AND view_name = :2
			   AND text_length IS NOT NULL AND text_length > 0 AND text_length <= :3`,
			vOwner, vName, maxOracleDependentViewHashBytes).Scan(&textLen, &rawText, &bequeathCol)
		if errors.Is(err, sql.ErrNoRows) {
			var actualLen sql.NullInt64
			var actualBequeath sql.NullString
			lenErr := q.QueryRowContext(ctx,
				`SELECT text_length, bequeath FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2`,
				vOwner, vName).Scan(&actualLen, &actualBequeath)
			if lenErr != nil && !errors.Is(lenErr, sql.ErrNoRows) && !isOracleOptionalDictDenied(lenErr) {
				return "", "", lenErr
			}
			rev, revErr := loadOracleViewRevision(ctx, q, vOwner, vName, vType)
			if revErr != nil {
				return "", "", revErr
			}
			return formatOracleUnavailableViewMarker(vType, vOwner, vName, actualLen, rev),
				strings.ToUpper(strings.TrimSpace(actualBequeath.String)), nil
		}
	case "MATERIALIZED VIEW":
		err = q.QueryRowContext(ctx,
			`SELECT query_len, query
			 FROM SYS.ALL_MVIEWS
			 WHERE owner = :1 AND mview_name = :2
			   AND query_len IS NOT NULL AND query_len > 0 AND query_len <= :3`,
			vOwner, vName, maxOracleDependentViewHashBytes).Scan(&textLen, &rawText)
		if errors.Is(err, sql.ErrNoRows) {
			var actualLen sql.NullInt64
			lenErr := q.QueryRowContext(ctx,
				`SELECT query_len FROM SYS.ALL_MVIEWS WHERE owner = :1 AND mview_name = :2`,
				vOwner, vName).Scan(&actualLen)
			if lenErr != nil && !errors.Is(lenErr, sql.ErrNoRows) && !isOracleOptionalDictDenied(lenErr) {
				return "", "", lenErr
			}
			rev, revErr := loadOracleViewRevision(ctx, q, vOwner, vName, vType)
			if revErr != nil {
				return "", "", revErr
			}
			return formatOracleUnavailableViewMarker(vType, vOwner, vName, actualLen, rev), "", nil
		}
	default:
		rev, revErr := loadOracleViewRevision(ctx, q, vOwner, vName, vType)
		if revErr != nil {
			return "", "", revErr
		}
		return formatOracleUnavailableViewMarker(vType, vOwner, vName, sql.NullInt64{}, rev), "", nil
	}

	if err != nil {
		if isOracleOptionalDictDenied(err) {
			rev, revErr := loadOracleViewRevision(ctx, q, vOwner, vName, vType)
			if revErr != nil {
				return "", "", revErr
			}
			return formatOracleUnavailableViewMarker(vType, vOwner, vName, sql.NullInt64{}, rev), "", nil
		}
		return "", "", err
	}
	bequeath := strings.ToUpper(strings.TrimSpace(bequeathCol.String))
	trimmed := strings.TrimSpace(rawText.String)
	if !rawText.Valid || trimmed == "" {
		rev, revErr := loadOracleViewRevision(ctx, q, vOwner, vName, vType)
		if revErr != nil {
			return "", "", revErr
		}
		return formatOracleUnavailableViewMarker(vType, vOwner, vName, textLen, rev), bequeath, nil
	}
	return formatOracleDependentViewText(trimmed, maxOracleDependentViewDisplayBytes), bequeath, nil
}

// formatOracleDependentViewText keeps short view SQL verbatim and, for oversized views,
// truncates display text to maxDisplayBytes on a valid UTF-8 rune boundary while appending
// the SHA-256 digest of the COMPLETE view text so any edit invalidates the fingerprint.
func formatOracleDependentViewText(trimmed string, maxDisplayBytes int) string {
	if maxDisplayBytes <= 0 || len(trimmed) <= maxDisplayBytes {
		return trimmed
	}
	sum := sha256.Sum256([]byte(trimmed))
	cut := maxDisplayBytes
	for cut > 0 && !utf8.RuneStart(trimmed[cut]) {
		cut--
	}
	return trimmed[:cut] + "\n-- truncated; sha256=" + hex.EncodeToString(sum[:])
}

func formatOracleUnavailableViewMarker(vType, vOwner, vName string, textLen sql.NullInt64, rev oracleViewRevision) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "-- unavailable:%s:%s.%s", vType, vOwner, vName)
	if textLen.Valid {
		fmt.Fprintf(&sb, ":len=%d", textLen.Int64)
	}
	if rev.readable {
		if rev.objectID.Valid {
			fmt.Fprintf(&sb, ":obj=%d", rev.objectID.Int64)
		}
		if rev.lastDDLTime != "" {
			fmt.Fprintf(&sb, ":ddl=%s", rev.lastDDLTime)
		}
		if rev.specTS != "" {
			fmt.Fprintf(&sb, ":ts=%s", rev.specTS)
		}
		if rev.status != "" {
			fmt.Fprintf(&sb, ":status=%s", rev.status)
		}
	} else {
		sb.WriteString(":unverifiable")
	}
	return sb.String()
}

// ExecOracleDesignerDDL implements driver.OracleDesignerExecutor strictly for OperationLease
// Table Designer DDL execution while keeping SQL Editor Conn.Exec 100% fail-closed.
//
// Safety invariants:
//   - Enforces !c.readOnly BEFORE touching the wire (returns ErrReadOnlyDenied).
//   - Accepts ONLY a single Table Designer DDL statement (CREATE, ALTER, DROP, COMMENT, RENAME),
//     stripping any trailing ';' cleanly via sqlsplit.Split so Oracle never rejects with ORA-00911.
//   - Rejects execution if an export snapshot or dirty/explicit import transaction is active.
//   - Calls c.ResetWireTracker() immediately before dispatching the DDL statement and NEVER
//     clears WriteSent() on error so callers can detect wire-sent outcome-unknown accurately.
func (c *Conn) ExecOracleDesignerDDL(ctx context.Context, sqlText string) error {
	if c.readOnly {
		return dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读保护模式，已拒绝执行 Oracle 表设计器 DDL", "read_only_connection")
	}

	execSQL, err := validateOracleDesignerDDL(sqlText)
	if err != nil {
		return err
	}

	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle DDL 尚未发出", "").WithCause(ctx.Err())
	}
	if c.closed.Load() {
		return classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle DDL 尚未发出", "").WithCause(err)
	}
	if c.exportTx != nil {
		return dto.NewAppError(dto.ErrUnsupported, "当前连接存在活跃的导出快照事务，无法执行表设计器 DDL", "")
	}
	if c.importTx != nil && (c.importTxDirty || c.importTxExplicit) {
		return dto.NewAppError(dto.ErrUnsupported, "当前连接存在未提交导入事务，已阻止会触发隐式提交的 Oracle DDL", "")
	}

	runErr := c.withInterrupt(ctx, func() error {
		physCtx := context.WithoutCancel(ctx)
		if c.importTx != nil {
			tx := c.importTx
			c.importTx = nil
			c.importTxExplicit = false
			c.importTxDirty = false
			if rbErr := c.rollbackReadOnlyTx(tx); rbErr != nil {
				return rbErr
			}
		}
		c.ResetWireTracker()
		_, execErr := c.session.ExecContext(physCtx, execSQL)
		return execErr
	})
	if runErr != nil {
		appErr := classify(runErr, false)
		if c.closed.Load() || appErr.Code == dto.ErrSessionLost {
			c.AbortInFlight()
			if c.closed.Load() && appErr.Code != dto.ErrSessionLost && appErr.Code != dto.ErrStatementCanceled {
				return classify(net.ErrClosed, false)
			}
		}
		return appErr
	}
	return nil
}

func validateOracleDesignerDDL(rawSQL string) (string, error) {
	trimmed := strings.TrimSpace(rawSQL)
	if trimmed == "" {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "Oracle 表设计器 DDL 不能为空", "")
	}
	stmts := sqlsplit.Split(trimmed, sqlsplit.DialectOracle)
	if len(stmts) != 1 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "Oracle 表设计器每次仅允许执行单条 DDL 语句", "")
	}
	st := stmts[0]
	if st.SplitError != "" {
		if strings.Contains(st.SplitError, "不支持") {
			return "", dto.NewAppError(dto.ErrUnsupported, "Oracle 表设计器通道不支持 PL/SQL 块或复合语句", st.SplitError)
		}
		return "", dto.NewAppError(dto.ErrInvalidArgument, "Oracle 表设计器 DDL 语法不完整", st.SplitError)
	}
	if classifyOracleImportStmt(st.Text) != importKindDDL {
		return "", dto.NewAppError(dto.ErrUnsupported, "Oracle 表设计器通道仅允许执行 DDL 语句 (CREATE/ALTER/DROP/COMMENT/RENAME)", st.FirstWord)
	}
	switch strings.ToUpper(st.FirstWord) {
	case "CREATE", "ALTER", "DROP", "COMMENT", "RENAME":
		return strings.TrimSpace(st.Text), nil
	default:
		return "", dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("Oracle 表设计器通道不允许执行 %s 语句", st.FirstWord), st.FirstWord)
	}
}

func computeOracleDesignFingerprint(spec *dto.TableDesignSpec, objectID, dataObjectID int64) string {
	payload := struct {
		Dialect        dto.EngineType              `json:"dialect"`
		Database       string                      `json:"database"`
		Schema         string                      `json:"schema"`
		Table          string                      `json:"table"`
		ObjectID       int64                       `json:"objectId"`
		DataObjectID   int64                       `json:"dataObjectId"`
		TableIdentity  *dto.TableIdentity          `json:"tableIdentity"`
		Engine         string                      `json:"engine"`
		Comment        string                      `json:"comment"`
		CreateTableSQL string                      `json:"createTableSql"`
		Columns        []dto.DesignerColumn        `json:"columns"`
		Indexes        []dto.DesignerIndex         `json:"indexes"`
		ForeignKeys    []dto.DesignerForeignKey    `json:"foreignKeys"`
		Checks         []dto.DesignerCheck         `json:"checks"`
		Triggers       []dto.DesignerTrigger       `json:"triggers"`
		DependentViews []dto.DesignerDependentView `json:"dependentViews"`
	}{
		Dialect:        spec.Dialect,
		Database:       spec.Database,
		Schema:         spec.Schema,
		Table:          spec.Table,
		ObjectID:       objectID,
		DataObjectID:   dataObjectID,
		TableIdentity:  spec.TableIdentity,
		Engine:         spec.Engine,
		Comment:        spec.Comment,
		CreateTableSQL: spec.CreateTableSQL,
		Columns:        spec.Columns,
		Indexes:        spec.Indexes,
		ForeignKeys:    spec.ForeignKeys,
		Checks:         spec.Checks,
		Triggers:       spec.Triggers,
		DependentViews: spec.DependentViews,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
