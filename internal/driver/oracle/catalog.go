package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var (
	_ driver.TableRowChecker      = (*Conn)(nil)
	_ driver.CatalogObjectChecker = (*Conn)(nil)
)

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (c *Conn) checkRoute(db string) error {
	if db != "" && db != c.route {
		return dto.NewAppError(dto.ErrInvalidArgument, "此连接仅可访问已配置的 Oracle service", "")
	}
	return nil
}

func (c *Conn) ListDatabases(ctx context.Context) ([]dto.DatabaseInfo, error) {
	fact, err := c.ServerFact(ctx)
	if err != nil {
		return nil, err
	}
	return []dto.DatabaseInfo{{Name: fact.CurrentDB}}, nil
}

func (c *Conn) ListSchemas(ctx context.Context, db string) ([]string, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	const query = `SELECT owner FROM (
		SELECT DISTINCT t.owner FROM SYS.ALL_TABLES t
		JOIN SYS.ALL_USERS u ON u.username = t.owner
		WHERE u.oracle_maintained = 'N'
		  AND t.nested = 'NO'
		  AND t.secondary = 'N'
		  AND (t.iot_type IS NULL OR t.iot_type = 'IOT')
		  AND NVL(t.dropped, 'NO') = 'NO'
		  AND t.table_name NOT LIKE 'BIN$%'
		UNION
		SELECT DISTINCT v.owner FROM SYS.ALL_VIEWS v
		JOIN SYS.ALL_USERS u ON u.username = v.owner
		WHERE u.oracle_maintained = 'N'
		UNION
		SELECT DISTINCT mv.owner FROM SYS.ALL_MVIEWS mv
		JOIN SYS.ALL_USERS u ON u.username = mv.owner
		WHERE u.oracle_maintained = 'N'
		UNION
		SELECT DISTINCT s.sequence_owner AS owner FROM SYS.ALL_SEQUENCES s
		JOIN SYS.ALL_USERS u ON u.username = s.sequence_owner
		WHERE u.oracle_maintained = 'N'
		UNION
		SELECT SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM SYS.DUAL
	)
	ORDER BY CASE WHEN owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') THEN 0 ELSE 1 END, owner`
	var owners []string
	err := c.use(ctx, func(ctx context.Context) error {
		rows, err := c.session.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var owner string
			if err := rows.Scan(&owner); err != nil {
				return err
			}
			owners = append(owners, owner)
		}
		return rows.Err()
	})
	return owners, err
}

func (c *Conn) ListTables(ctx context.Context, db, owner string) ([]dto.TableSummary, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	const query = `SELECT t.table_name, o.object_id, t.temporary, t.iot_type, t.partitioned, t.num_rows, tc.comments
		FROM SYS.ALL_TABLES t
		JOIN SYS.ALL_OBJECTS o
		  ON o.owner = t.owner
		 AND o.object_name = t.table_name
		 AND o.object_type = 'TABLE'
		 AND o.subobject_name IS NULL
		LEFT JOIN SYS.ALL_TAB_COMMENTS tc
		  ON tc.owner = t.owner
		 AND tc.table_name = t.table_name
		 AND tc.table_type = 'TABLE'
		WHERE t.owner = :1
		  AND t.nested = 'NO'
		  AND t.secondary = 'N'
		  AND (t.iot_type IS NULL OR t.iot_type = 'IOT')
		  AND NVL(t.dropped, 'NO') = 'NO'
		  AND t.table_name NOT LIKE 'BIN$%'
		  AND NOT EXISTS (
			SELECT 1 FROM SYS.ALL_MVIEWS mv
			WHERE mv.owner = t.owner AND mv.container_name = t.table_name
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES et
			WHERE et.owner = t.owner AND et.table_name = t.table_name
		  )
		ORDER BY t.table_name`
	var tables []dto.TableSummary
	err := c.use(ctx, func(ctx context.Context) error {
		rows, err := c.session.QueryContext(ctx, query, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				name        string
				objID       sql.NullInt64
				temporary   sql.NullString
				iotType     sql.NullString
				partitioned sql.NullString
				numRows     sql.NullInt64
				comment     sql.NullString
			)
			if err := rows.Scan(&name, &objID, &temporary, &iotType, &partitioned, &numRows, &comment); err != nil {
				return err
			}
			var oid uint32
			if objID.Valid && objID.Int64 > 0 && objID.Int64 <= math.MaxUint32 {
				oid = uint32(objID.Int64)
			}
			estRows := int64(-1)
			if numRows.Valid {
				estRows = numRows.Int64
			}
			tables = append(tables, dto.TableSummary{
				Database:      c.route,
				Schema:        owner,
				Name:          name,
				OID:           oid,
				Engine:        oracleTableEngineLabel(temporary.String, iotType.String, partitioned.String),
				EstimatedRows: estRows,
				Comment:       comment.String,
			})
		}
		return rows.Err()
	})
	return tables, err
}

func oracleTableEngineLabel(temporary, iotType, partitioned string) string {
	if strings.EqualFold(temporary, "Y") {
		return "Temporary"
	}
	if strings.TrimSpace(iotType) != "" {
		return "IOT"
	}
	if strings.EqualFold(partitioned, "YES") {
		return "Partitioned"
	}
	return "Heap"
}

// ListViews returns both ordinary views (SYS.ALL_VIEWS, kind="view") and read-only
// materialized views (SYS.ALL_MVIEWS, kind="matview"), accurately distinguished.
func (c *Conn) ListViews(ctx context.Context, db, owner string) ([]dto.ObjectSummary, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	const query = `SELECT name, kind, object_id, comments FROM (
		SELECT v.view_name AS name,
		       'view' AS kind,
		       o.object_id AS object_id,
		       tc.comments AS comments
		FROM SYS.ALL_VIEWS v
		LEFT JOIN SYS.ALL_OBJECTS o
		  ON o.owner = v.owner
		 AND o.object_name = v.view_name
		 AND o.object_type = 'VIEW'
		 AND o.subobject_name IS NULL
		LEFT JOIN SYS.ALL_TAB_COMMENTS tc
		  ON tc.owner = v.owner
		 AND tc.table_name = v.view_name
		 AND tc.table_type = 'VIEW'
		WHERE v.owner = :1
		UNION ALL
		SELECT mv.mview_name AS name,
		       'matview' AS kind,
		       o.object_id AS object_id,
		       mc.comments AS comments
		FROM SYS.ALL_MVIEWS mv
		LEFT JOIN SYS.ALL_OBJECTS o
		  ON o.owner = mv.owner
		 AND o.object_name = mv.mview_name
		 AND o.object_type = 'MATERIALIZED VIEW'
		 AND o.subobject_name IS NULL
		LEFT JOIN SYS.ALL_MVIEW_COMMENTS mc
		  ON mc.owner = mv.owner
		 AND mc.mview_name = mv.mview_name
		WHERE mv.owner = :2
	)
	ORDER BY name, kind`
	var views []dto.ObjectSummary
	err := c.use(ctx, func(ctx context.Context) error {
		rows, err := c.session.QueryContext(ctx, query, owner, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				name    string
				kind    string
				objID   sql.NullInt64
				comment sql.NullString
			)
			if err := rows.Scan(&name, &kind, &objID, &comment); err != nil {
				return err
			}
			var oid uint32
			if objID.Valid && objID.Int64 > 0 && objID.Int64 <= math.MaxUint32 {
				oid = uint32(objID.Int64)
			}
			objKind := string(dto.ObjectView)
			if kind == string(dto.ObjectMatView) {
				objKind = string(dto.ObjectMatView)
			}
			views = append(views, dto.ObjectSummary{
				Database: c.route,
				Schema:   owner,
				Name:     name,
				OID:      oid,
				Kind:     objKind,
				Comment:  comment.String,
			})
		}
		return rows.Err()
	})
	return views, err
}

// ListSequences implements driver.SequenceInspector by inspecting SYS.ALL_SEQUENCES
// read-only metadata without ever executing NEXTVAL or CURRVAL.
func (c *Conn) ListSequences(ctx context.Context, db, owner string) ([]dto.ObjectSummary, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	const query = `SELECT s.sequence_name, o.object_id,
			TO_CHAR(s.min_value), TO_CHAR(s.max_value), TO_CHAR(s.increment_by),
			s.cycle_flag, TO_CHAR(s.cache_size), TO_CHAR(s.last_number)
		FROM SYS.ALL_SEQUENCES s
		LEFT JOIN SYS.ALL_OBJECTS o
		  ON o.owner = s.sequence_owner
		 AND o.object_name = s.sequence_name
		 AND o.object_type = 'SEQUENCE'
		 AND o.subobject_name IS NULL
		WHERE s.sequence_owner = :1
		ORDER BY s.sequence_name`
	var seqs []dto.ObjectSummary
	err := c.use(ctx, func(ctx context.Context) error {
		rows, err := c.session.QueryContext(ctx, query, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				name      string
				objID     sql.NullInt64
				minVal    sql.NullString
				maxVal    sql.NullString
				incBy     sql.NullString
				cycleFlag sql.NullString
				cacheSize sql.NullString
				lastNum   sql.NullString
			)
			if err := rows.Scan(&name, &objID, &minVal, &maxVal, &incBy, &cycleFlag, &cacheSize, &lastNum); err != nil {
				return err
			}
			var oid uint32
			if objID.Valid && objID.Int64 > 0 && objID.Int64 <= math.MaxUint32 {
				oid = uint32(objID.Int64)
			}
			seqs = append(seqs, dto.ObjectSummary{
				Database: c.route,
				Schema:   owner,
				Name:     name,
				OID:      oid,
				Kind:     string(dto.ObjectSequence),
				Comment: formatOracleSequenceComment(
					minVal.String, maxVal.String, incBy.String,
					cycleFlag.String, cacheSize.String, lastNum.String,
				),
			})
		}
		return rows.Err()
	})
	return seqs, err
}

func formatOracleSequenceComment(minVal, maxVal, incBy, cycleFlag, cacheSize, lastNum string) string {
	var parts []string
	if v := strings.TrimSpace(minVal); v != "" {
		parts = append(parts, "min="+v)
	}
	if v := strings.TrimSpace(maxVal); v != "" {
		parts = append(parts, "max="+v)
	}
	if v := strings.TrimSpace(incBy); v != "" {
		parts = append(parts, "inc="+v)
	}
	if v := strings.TrimSpace(cacheSize); v != "" {
		parts = append(parts, "cache="+v)
	}
	if v := strings.TrimSpace(cycleFlag); v != "" {
		parts = append(parts, "cycle="+strings.ToUpper(v))
	}
	if v := strings.TrimSpace(lastNum); v != "" {
		parts = append(parts, "last="+v)
	}
	return strings.Join(parts, ", ")
}

type oracleTableMeta struct {
	Owner              string
	Name               string
	ObjectID           uint32
	IsOrdinaryTable    bool
	IsView             bool
	Engine             string
	Comment            string
	Columns            []oracleColumnSpec
	ColumnByName       map[string]int
	Indexes            []dto.IndexDetail
	ValidUniqueKeys    [][]string
	SortableKeyColumns []string
	Editability        dto.TableEditability
}

func (c *Conn) loadTableMeta(ctx context.Context, q sqlQuerier, owner, table string, clientReadOnly bool, allowView bool) (*oracleTableMeta, error) {
	const ordinaryTableSQL = `SELECT o.object_id, t.temporary, t.iot_type, t.partitioned, tc.comments
		FROM SYS.ALL_TABLES t
		JOIN SYS.ALL_OBJECTS o
		  ON o.owner = t.owner
		 AND o.object_name = t.table_name
		 AND o.object_type = 'TABLE'
		 AND o.subobject_name IS NULL
		LEFT JOIN SYS.ALL_TAB_COMMENTS tc
		  ON tc.owner = t.owner
		 AND tc.table_name = t.table_name
		 AND tc.table_type = 'TABLE'
		WHERE t.owner = :1
		  AND t.table_name = :2
		  AND t.nested = 'NO'
		  AND t.secondary = 'N'
		  AND (t.iot_type IS NULL OR t.iot_type = 'IOT')
		  AND NVL(t.dropped, 'NO') = 'NO'
		  AND t.table_name NOT LIKE 'BIN$%'
		  AND NOT EXISTS (
			SELECT 1 FROM SYS.ALL_MVIEWS mv
			WHERE mv.owner = t.owner AND mv.container_name = t.table_name
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES et
			WHERE et.owner = t.owner AND et.table_name = t.table_name
		  )`

	meta := &oracleTableMeta{
		Owner:        owner,
		Name:         table,
		ColumnByName: make(map[string]int),
	}

	var (
		objID       sql.NullInt64
		temporary   sql.NullString
		iotType     sql.NullString
		partitioned sql.NullString
		comment     sql.NullString
	)
	err := q.QueryRowContext(ctx, ordinaryTableSQL, owner, table).Scan(&objID, &temporary, &iotType, &partitioned, &comment)
	if err == nil {
		meta.IsOrdinaryTable = true
		if objID.Valid && objID.Int64 > 0 && objID.Int64 <= math.MaxUint32 {
			meta.ObjectID = uint32(objID.Int64)
		}
		meta.Engine = oracleTableEngineLabel(temporary.String, iotType.String, partitioned.String)
		meta.Comment = comment.String
	} else if errors.Is(err, sql.ErrNoRows) {
		// When views/matviews are allowed, check SYS.ALL_MVIEWS first: a non-owner grantee with
		// SELECT on a materialized view sees it in ALL_MVIEWS while ALL_OBJECTS may only expose
		// its underlying container TABLE row.
		handledMV := false
		if allowView {
			var mvFound int
			mvErr := q.QueryRowContext(ctx,
				`SELECT 1 FROM SYS.ALL_MVIEWS WHERE owner = :1 AND mview_name = :2 FETCH FIRST 1 ROW ONLY`,
				owner, table).Scan(&mvFound)
			if mvErr == nil {
				handledMV = true
				meta.IsView = true
				meta.Engine = "MatView"
				var mvObjID sql.NullInt64
				_ = q.QueryRowContext(ctx,
					`SELECT object_id FROM SYS.ALL_OBJECTS
					 WHERE owner = :1 AND object_name = :2 AND subobject_name IS NULL
					   AND object_type IN ('MATERIALIZED VIEW', 'TABLE')
					 ORDER BY CASE object_type WHEN 'MATERIALIZED VIEW' THEN 0 ELSE 1 END
					 FETCH FIRST 1 ROW ONLY`, owner, table).Scan(&mvObjID)
				if mvObjID.Valid && mvObjID.Int64 > 0 && mvObjID.Int64 <= math.MaxUint32 {
					meta.ObjectID = uint32(mvObjID.Int64)
				}
				var mvComment sql.NullString
				_ = q.QueryRowContext(ctx,
					`SELECT comments FROM SYS.ALL_MVIEW_COMMENTS WHERE owner = :1 AND mview_name = :2`,
					owner, table).Scan(&mvComment)
				meta.Comment = mvComment.String
			} else if !errors.Is(mvErr, sql.ErrNoRows) {
				return nil, mvErr
			}
		}

		if !handledMV {
			// Distinguish visible views, matviews, synonyms, external tables, and MV containers from absent objects.
			var objType string
			var altObjID sql.NullInt64
			objErr := q.QueryRowContext(ctx,
				`SELECT object_type, object_id FROM SYS.ALL_OBJECTS
				 WHERE owner = :1 AND object_name = :2 AND subobject_name IS NULL
				   AND object_type IN ('VIEW', 'MATERIALIZED VIEW', 'SYNONYM', 'TABLE')
				 ORDER BY CASE object_type
				   WHEN 'MATERIALIZED VIEW' THEN 0
				   WHEN 'VIEW' THEN 1
				   WHEN 'TABLE' THEN 2
				   ELSE 3
				 END
				 FETCH FIRST 1 ROW ONLY`, owner, table).Scan(&objType, &altObjID)
			if errors.Is(objErr, sql.ErrNoRows) {
				return nil, dto.NewAppError(dto.ErrNotFound, "对象不存在或当前账号无权查看", "")
			}
			if objErr != nil {
				return nil, objErr
			}
			if (objType == "VIEW" || objType == "MATERIALIZED VIEW") && allowView {
				meta.IsView = true
				if objType == "MATERIALIZED VIEW" {
					meta.Engine = "MatView"
				} else {
					meta.Engine = "View"
				}
				if altObjID.Valid && altObjID.Int64 > 0 && altObjID.Int64 <= math.MaxUint32 {
					meta.ObjectID = uint32(altObjID.Int64)
				}
				var vComment sql.NullString
				if objType == "MATERIALIZED VIEW" {
					_ = q.QueryRowContext(ctx,
						`SELECT comments FROM SYS.ALL_MVIEW_COMMENTS WHERE owner = :1 AND mview_name = :2`,
						owner, table).Scan(&vComment)
				} else {
					_ = q.QueryRowContext(ctx,
						`SELECT comments FROM SYS.ALL_TAB_COMMENTS WHERE owner = :1 AND table_name = :2 AND table_type = 'VIEW'`,
						owner, table).Scan(&vComment)
				}
				meta.Comment = vComment.String
			} else {
				return nil, dto.NewAppError(dto.ErrUnsupported,
					"Oracle 仅支持对本地普通表、视图或物化视图执行数据浏览或受限查询，暂不支持同义词、外表或内部表",
					objType)
			}
		}
	} else {
		return nil, err
	}

	// Columns (never reads LONG DATA_DEFAULT; uses DEFAULT_LENGTH for HasDefault).
	const colsSQL = `SELECT c.column_name, c.data_type, c.data_type_owner, c.data_length,
			c.data_precision, c.data_scale, c.char_length, c.char_used,
			c.nullable, c.column_id, c.default_length, c.virtual_column,
			c.identity_column, c.collation, cc.comments, ic.generation_type
		FROM SYS.ALL_TAB_COLS c
		LEFT JOIN SYS.ALL_COL_COMMENTS cc
		  ON cc.owner = c.owner
		 AND cc.table_name = c.table_name
		 AND cc.column_name = c.column_name
		LEFT JOIN SYS.ALL_TAB_IDENTITY_COLS ic
		  ON ic.owner = c.owner
		 AND ic.table_name = c.table_name
		 AND ic.column_name = c.column_name
		WHERE c.owner = :1
		  AND c.table_name = :2
		  AND c.hidden_column = 'NO'
		ORDER BY c.column_id`

	colRows, err := q.QueryContext(ctx, colsSQL, owner, table)
	if err != nil {
		return nil, err
	}
	for colRows.Next() {
		var (
			colName       string
			dataType      string
			dataTypeOwner sql.NullString
			dataLength    sql.NullInt64
			precision     sql.NullInt64
			scale         sql.NullInt64
			charLength    sql.NullInt64
			charUsed      sql.NullString
			nullable      sql.NullString
			colID         sql.NullInt64
			defaultLen    sql.NullInt64
			virtualCol    sql.NullString
			identityCol   sql.NullString
			collation     sql.NullString
			colComment    sql.NullString
			genType       sql.NullString
		)
		if scanErr := colRows.Scan(
			&colName, &dataType, &dataTypeOwner, &dataLength,
			&precision, &scale, &charLength, &charUsed,
			&nullable, &colID, &defaultLen, &virtualCol,
			&identityCol, &collation, &colComment, &genType,
		); scanErr != nil {
			_ = colRows.Close()
			return nil, scanErr
		}
		isVirtual := strings.EqualFold(virtualCol.String, "YES")
		generatedKind := ""
		if isVirtual {
			generatedKind = "virtual"
		}
		identityKind := ""
		autoInc := false
		if strings.EqualFold(identityCol.String, "YES") {
			autoInc = true
			if strings.EqualFold(genType.String, "ALWAYS") {
				identityKind = "always"
			} else {
				identityKind = "by_default"
			}
		}
		spec := oracleColumnSpec{
			Detail: dto.ColumnDetail{
				Name:           colName,
				DataType:       dataType,
				ColumnType:     formatOracleColumnType(dataType, dataLength, precision, scale, charLength, charUsed),
				Collation:      collation.String,
				Nullable:       !strings.EqualFold(nullable.String, "N"),
				HasDefault:     defaultLen.Valid && defaultLen.Int64 > 0,
				AutoIncrement:  autoInc,
				GeneratedKind:  generatedKind,
				IdentityKind:   identityKind,
				Insertable:     false,
				Updatable:      false,
				ReadOnlyReason: oracleReadOnlyReason,
				Comment:        colComment.String,
				OrdinalPos:     int(colID.Int64),
			},
			BaseType:      dataType,
			DataTypeOwner: dataTypeOwner.String,
			DataLength:    dataLength.Int64,
			ZeroLength:    dataLength.Valid && dataLength.Int64 == 0,
			Precision:     precision,
			Scale:         scale,
			Virtual:       isVirtual,
		}
		classifyOracleColumn(&spec)
		meta.ColumnByName[colName] = len(meta.Columns)
		meta.Columns = append(meta.Columns, spec)
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, err
	}
	if err := colRows.Close(); err != nil {
		return nil, err
	}

	// Primary key and unique constraints + indexes (only applicable to ordinary tables).
	var pkCols []string
	var pkIndexName string
	type uniqueCandidate struct {
		name string
		cols []string
	}
	var uniqueCandidates []uniqueCandidate

	if meta.IsOrdinaryTable {
		const consSQL = `SELECT con.constraint_name, con.constraint_type, con.index_name, col.column_name
			FROM SYS.ALL_CONSTRAINTS con
			JOIN SYS.ALL_CONS_COLUMNS col
			  ON col.owner = con.owner
			 AND col.constraint_name = con.constraint_name
			 AND col.table_name = con.table_name
			WHERE con.owner = :1
			  AND con.table_name = :2
			  AND con.constraint_type IN ('P', 'U')
			  AND con.status = 'ENABLED'
			  AND con.validated = 'VALIDATED'
			  AND NVL(con.rely, 'N') != 'RELY'
			ORDER BY con.constraint_type, con.constraint_name, col.position`

		consRows, err := q.QueryContext(ctx, consSQL, owner, table)
		if err != nil {
			return nil, err
		}
		uniqMap := make(map[string][]string)
		var uniqOrder []string
		for consRows.Next() {
			var (
				conName string
				conType string
				idxName sql.NullString
				colName string
			)
			if scanErr := consRows.Scan(&conName, &conType, &idxName, &colName); scanErr != nil {
				_ = consRows.Close()
				return nil, scanErr
			}
			if conType == "P" {
				pkCols = append(pkCols, colName)
				if idxName.Valid && pkIndexName == "" {
					pkIndexName = idxName.String
				}
			} else {
				if _, seen := uniqMap[conName]; !seen {
					uniqOrder = append(uniqOrder, conName)
				}
				uniqMap[conName] = append(uniqMap[conName], colName)
			}
		}
		if err := consRows.Err(); err != nil {
			_ = consRows.Close()
			return nil, err
		}
		if err := consRows.Close(); err != nil {
			return nil, err
		}
		for _, name := range uniqOrder {
			uniqueCandidates = append(uniqueCandidates, uniqueCandidate{name: name, cols: uniqMap[name]})
		}

		// Mark PK columns on ColumnDetail
		for _, pkCol := range pkCols {
			if idx, ok := meta.ColumnByName[pkCol]; ok {
				meta.Columns[idx].Detail.IsPrimaryKey = true
			}
		}

		// Indexes (uses ie.column_position without touching LONG column_expression).
		// Partitioned Oracle indexes report ALL_INDEXES.STATUS = 'N/A', with partition usability
		// tracked in ALL_IND_PARTITIONS / ALL_IND_SUBPARTITIONS; normalize usable partitioned
		// indexes to 'VALID' while keeping the 6-column scan shape.
		const idxSQL = `SELECT i.index_name, i.uniqueness, i.index_type,
				CASE
					WHEN i.status = 'VALID' THEN 'VALID'
					WHEN i.status = 'N/A' AND i.partitioned = 'YES'
					 AND EXISTS (
						SELECT 1 FROM SYS.ALL_IND_PARTITIONS ip
						WHERE ip.index_owner = i.owner
						  AND ip.index_name = i.index_name
					 )
					 AND NOT EXISTS (
						SELECT 1 FROM SYS.ALL_IND_PARTITIONS ip
						WHERE ip.index_owner = i.owner
						  AND ip.index_name = i.index_name
						  AND ip.status NOT IN ('USABLE', 'N/A')
					 )
					 AND NOT EXISTS (
						SELECT 1 FROM SYS.ALL_IND_SUBPARTITIONS isp
						WHERE isp.index_owner = i.owner
						  AND isp.index_name = i.index_name
						  AND isp.status != 'USABLE'
					 ) THEN 'VALID'
					ELSE i.status
				END AS effective_status,
				ic.column_name,
				CASE WHEN ie.column_position IS NOT NULL THEN 1 ELSE 0 END AS is_expr
			FROM SYS.ALL_INDEXES i
			JOIN SYS.ALL_IND_COLUMNS ic
			  ON ic.index_owner = i.owner
			 AND ic.index_name = i.index_name
			 AND ic.table_owner = i.table_owner
			 AND ic.table_name = i.table_name
			LEFT JOIN SYS.ALL_IND_EXPRESSIONS ie
			  ON ie.index_owner = i.owner
			 AND ie.index_name = i.index_name
			 AND ie.table_owner = i.table_owner
			 AND ie.table_name = i.table_name
			 AND ie.column_position = ic.column_position
			WHERE i.table_owner = :1
			  AND i.table_name = :2
			ORDER BY i.index_name, ic.column_position`

		idxRows, err := q.QueryContext(ctx, idxSQL, owner, table)
		if err != nil {
			return nil, err
		}
		type idxAcc struct {
			detail  dto.IndexDetail
			hasExpr bool
			valid   bool
		}
		idxMap := make(map[string]*idxAcc)
		var idxOrder []string
		for idxRows.Next() {
			var (
				idxName    string
				uniqueness sql.NullString
				idxType    sql.NullString
				idxStatus  sql.NullString
				colName    string
				isExpr     int
			)
			if scanErr := idxRows.Scan(&idxName, &uniqueness, &idxType, &idxStatus, &colName, &isExpr); scanErr != nil {
				_ = idxRows.Close()
				return nil, scanErr
			}
			acc, ok := idxMap[idxName]
			if !ok {
				acc = &idxAcc{
					detail: dto.IndexDetail{
						Name:      idxName,
						Unique:    strings.EqualFold(uniqueness.String, "UNIQUE"),
						Primary:   pkIndexName != "" && idxName == pkIndexName,
						IndexType: idxType.String,
					},
					valid: strings.EqualFold(strings.TrimSpace(idxStatus.String), "VALID"),
				}
				idxMap[idxName] = acc
				idxOrder = append(idxOrder, idxName)
			}
			if isExpr == 1 {
				acc.hasExpr = true
				acc.detail.Columns = append(acc.detail.Columns, "<expression>")
			} else {
				acc.detail.Columns = append(acc.detail.Columns, colName)
			}
		}
		if err := idxRows.Err(); err != nil {
			_ = idxRows.Close()
			return nil, err
		}
		if err := idxRows.Close(); err != nil {
			return nil, err
		}
		for _, name := range idxOrder {
			acc := idxMap[name]
			if !acc.detail.Primary && len(pkCols) > 0 && slices.Equal(acc.detail.Columns, pkCols) && acc.detail.Unique {
				acc.detail.Primary = true
			}
			meta.Indexes = append(meta.Indexes, acc.detail)
			if acc.detail.Unique && !acc.hasExpr && acc.valid && len(acc.detail.Columns) > 0 {
				uniqueCandidates = append(uniqueCandidates, uniqueCandidate{name: name, cols: acc.detail.Columns})
			}
		}
		// Sort validated unique candidates deterministically (fewest columns first, then name)
		// and deduplicate identical column lists for write.go fallback selection.
		slices.SortFunc(uniqueCandidates, func(a, b uniqueCandidate) int {
			if len(a.cols) != len(b.cols) {
				return len(a.cols) - len(b.cols)
			}
			return strings.Compare(a.name, b.name)
		})
		for _, cand := range uniqueCandidates {
			if len(cand.cols) == 0 {
				continue
			}
			dup := false
			for _, existing := range meta.ValidUniqueKeys {
				if slices.Equal(existing, cand.cols) {
					dup = true
					break
				}
			}
			if !dup {
				meta.ValidUniqueKeys = append(meta.ValidUniqueKeys, append([]string(nil), cand.cols...))
			}
		}
	}

	// Compute RowIdentity and stable KeyColumns (while always forcing CanWrite = false).
	allValidKeyCols := func(cols []string) bool {
		if len(cols) == 0 {
			return false
		}
		for _, col := range cols {
			idx, ok := meta.ColumnByName[col]
			if !ok {
				return false
			}
			spec := meta.Columns[idx]
			if spec.Detail.Nullable || !spec.Supported || !spec.Sortable || spec.Virtual {
				return false
			}
		}
		return true
	}

	edit := dto.TableEditability{
		CanWrite:           false,
		RowIdentity:        dto.RowIdentityNone,
		BatchTransactional: false,
		StorageEngine:      meta.Engine,
		Reasons:            []string{oracleReadOnlyReason},
	}
	if clientReadOnly {
		edit.Reasons = append(edit.Reasons, oracleClientReadOnlyNote)
	}

	if allValidKeyCols(pkCols) {
		edit.RowIdentity = dto.RowIdentityPrimaryKey
		edit.KeyColumns = append([]string(nil), pkCols...)
	} else {
		var best uniqueCandidate
		found := false
		for _, cand := range uniqueCandidates {
			if !allValidKeyCols(cand.cols) {
				continue
			}
			if !found || len(cand.cols) < len(best.cols) || (len(cand.cols) == len(best.cols) && cand.name < best.name) {
				best = cand
				found = true
			}
		}
		if found {
			edit.RowIdentity = dto.RowIdentityUniqueNotNull
			edit.KeyColumns = append([]string(nil), best.cols...)
		} else {
			edit.Reasons = append(edit.Reasons, oracleNoKeyNote)
		}
	}
	if len(edit.KeyColumns) > 0 {
		meta.SortableKeyColumns = append([]string(nil), edit.KeyColumns...)
	}
	meta.Editability = edit
	return meta, nil
}

func (c *Conn) GetTableDetail(ctx context.Context, db, owner, table string) (*dto.TableDetail, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if table == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "必须指定表名", "")
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	var detail *dto.TableDetail
	err := c.use(ctx, func(ctx context.Context) error {
		meta, err := c.loadTableMeta(ctx, c.session, owner, table, c.readOnly, true)
		if err != nil {
			return err
		}
		if err := c.applyOracleWriteEditability(ctx, c.session, meta, c.readOnly); err != nil {
			return err
		}
		cols := make([]dto.ColumnDetail, len(meta.Columns))
		for i, spec := range meta.Columns {
			cols[i] = spec.Detail
		}
		detail = &dto.TableDetail{
			Database:    c.route,
			Schema:      owner,
			Name:        table,
			Engine:      meta.Engine,
			Comment:     meta.Comment,
			Columns:     cols,
			Indexes:     meta.Indexes,
			Editability: meta.Editability,
		}
		return nil
	})
	return detail, err
}

func (c *Conn) InspectTableEditability(ctx context.Context, db, owner, table string, clientReadOnly bool) (dto.TableEditability, error) {
	if err := c.checkRoute(db); err != nil {
		return dto.TableEditability{}, err
	}
	if table == "" {
		return dto.TableEditability{}, dto.NewAppError(dto.ErrInvalidArgument, "必须指定表名", "")
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	effectiveRO := clientReadOnly || c.readOnly
	var edit dto.TableEditability
	err := c.use(ctx, func(ctx context.Context) error {
		meta, err := c.loadTableMeta(ctx, c.session, owner, table, effectiveRO, true)
		if err != nil {
			return err
		}
		if err := c.applyOracleWriteEditability(ctx, c.session, meta, effectiveRO); err != nil {
			return err
		}
		edit = meta.Editability
		return nil
	})
	return edit, err
}

func (c *Conn) FetchCompletionCatalog(ctx context.Context, db, owner string) (*dto.CompletionCatalog, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	const query = `SELECT c.table_name, c.column_name
		FROM SYS.ALL_TAB_COLS c
		WHERE c.owner = :1
		  AND c.hidden_column = 'NO'
		  AND (
			EXISTS (
				SELECT 1 FROM SYS.ALL_TABLES t
				WHERE t.owner = c.owner
				  AND t.table_name = c.table_name
				  AND t.nested = 'NO'
				  AND t.secondary = 'N'
				  AND (t.iot_type IS NULL OR t.iot_type = 'IOT')
				  AND NVL(t.dropped, 'NO') = 'NO'
				  AND t.table_name NOT LIKE 'BIN$%'
				  AND NOT EXISTS (
					SELECT 1 FROM SYS.ALL_MVIEWS mv
					WHERE mv.owner = t.owner AND mv.container_name = t.table_name
				  )
				  AND NOT EXISTS (
					SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES et
					WHERE et.owner = t.owner AND et.table_name = t.table_name
				  )
			)
			OR EXISTS (
				SELECT 1 FROM SYS.ALL_VIEWS v
				WHERE v.owner = c.owner AND v.view_name = c.table_name
			)
		  )
		ORDER BY c.table_name, c.column_id`

	tables := make(map[string][]string)
	err := c.use(ctx, func(ctx context.Context) error {
		rows, err := c.session.QueryContext(ctx, query, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tbl, col string
			if err := rows.Scan(&tbl, &col); err != nil {
				return err
			}
			tables[tbl] = append(tables[tbl], col)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &dto.CompletionCatalog{
		Database: c.route,
		Schema:   owner,
		Tables:   tables,
	}, nil
}

const maxViewDDL = 1 << 20 // Oracle CLOB character units. Checked before transfer.

// This fixed dictionary query never executes user view or table bodies. The
// length prefix refers to the same CLOB as the text, even during concurrent DDL.
const objectDDLQuery = `WITH FUNCTION bounded_object_ddl(t VARCHAR2, v VARCHAR2, o VARCHAR2, lim NUMBER) RETURN CLOB IS
	doc CLOB;
	n INTEGER;
BEGIN
	doc := SYS.DBMS_METADATA.GET_DDL(t, v, o);
	n := SYS.DBMS_LOB.GETLENGTH(doc);
	IF n IS NULL OR n > lim THEN
		RAISE_APPLICATION_ERROR(-20001, 'object declaration exceeds display limit');
	END IF;
	RETURN TO_CLOB(TO_CHAR(n, 'FM9999999990') || CHR(10)) || doc;
END;
SELECT bounded_object_ddl(:1, :2, :3, :4) FROM SYS.DUAL`

func (c *Conn) readObjectDDL(ctx context.Context, objectType, owner, name string, limit int) (string, error) {
	var value string
	if err := c.session.QueryRowContext(ctx, objectDDLQuery, objectType, name, owner, limit).Scan(&value); err != nil {
		return "", err
	}
	header, ddl, ok := strings.Cut(value, "\n")
	want, err := strconv.Atoi(header)
	if !ok || err != nil || want < 1 || want > limit || !utf8.ValidString(ddl) {
		return "", dto.NewAppError(dto.ErrUnsupported, "未能完整读取 Oracle 对象声明", "")
	}
	// Variable-width Oracle CLOB offsets count supplementary characters
	// as a pair of UCS-2 units. Single-byte database charsets use one unit.
	units := 0
	for _, r := range ddl {
		units++
		if r > 0xffff {
			units++
		}
	}
	if units != want {
		return "", dto.NewAppError(dto.ErrUnsupported, "Oracle 对象声明长度核对失败", "")
	}
	return ddl, nil
}

func (c *Conn) readViewDDL(ctx context.Context, owner, view string, limit int) (string, error) {
	return c.readObjectDDL(ctx, "VIEW", owner, view, limit)
}

func (c *Conn) readMViewDDL(ctx context.Context, owner, mview string, limit int) (string, error) {
	return c.readObjectDDL(ctx, "MATERIALIZED_VIEW", owner, mview, limit)
}

// oracleSourceLengthMatches verifies that a decoded UTF-8 view/mview query text matches
// Oracle's dictionary TEXT_LENGTH / QUERY_LEN under the database charset (UTF-8, single-byte,
// UTF-16, or East Asian double-byte charsets such as ZHS16GBK).
func oracleSourceLengthMatches(text string, expected int64, language string) bool {
	if expected < 1 || !utf8.ValidString(text) {
		return false
	}
	if int64(len(text)) == expected || int64(utf8.RuneCountInString(text)) == expected {
		return true
	}
	charset := ""
	if idx := strings.LastIndexByte(language, '.'); idx >= 0 {
		charset = strings.ToUpper(strings.TrimSpace(language[idx+1:]))
	}
	switch charset {
	case "AL16UTF16", "AL16UTF16LE":
		var bytes int64
		for _, r := range text {
			if r > 0xffff {
				bytes += 4
			} else {
				bytes += 2
			}
		}
		return bytes == expected
	case "JA16SJIS", "JA16SJISTILDE":
		var bytes int64
		for _, r := range text {
			switch {
			case r < 0x80:
				bytes++
			case r >= 0xff61 && r <= 0xff9f:
				bytes++
			case r <= 0xffff:
				bytes += 2
			default:
				return false
			}
		}
		return bytes == expected
	case "ZHS16GBK", "ZHS16CGB231280", "ZHS16GB231280",
		"ZHT16MSWIN950", "ZHT16BIG5", "ZHT16HKSCS", "ZHT16HKSCS31",
		"JA16EUC", "JA16EUCTILDE",
		"KO16MSWIN949", "KO16KSC5601":
		var bytes int64
		for _, r := range text {
			if r < 0x80 {
				bytes++
			} else if r <= 0xffff {
				bytes += 2
			} else {
				return false
			}
		}
		return bytes == expected
	default:
		return false
	}
}

func (c *Conn) readViewBody(ctx context.Context, owner, view string) (string, error) {
	const metaQuery = `SELECT text_length, text_vc, LENGTH(text_vc), LENGTHB(text_vc),
		SYS_CONTEXT('USERENV', 'LANGUAGE')
		FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2`
	var (
		textLen  sql.NullInt64
		value    sql.NullString
		chars    sql.NullInt64
		bytes    sql.NullInt64
		language sql.NullString
	)
	err := c.session.QueryRowContext(ctx, metaQuery, owner, view).Scan(&textLen, &value, &chars, &bytes, &language)
	if errors.Is(err, sql.ErrNoRows) {
		return "", dto.NewAppError(dto.ErrNotFound, "视图不存在或当前账号无权查看", "")
	}
	if err != nil {
		return "", err
	}
	if !textLen.Valid || textLen.Int64 < 1 {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取完整视图声明，也无法核实查询正文完整性", "")
	}
	if textLen.Int64 > maxViewDDL {
		return "", dto.NewAppError(dto.ErrUnsupported, "对象声明超过显示上限", "ORA-20001")
	}
	// Fast verified path when TEXT_VC holds the complete view body (up to 4000 bytes).
	// Matching LENGTH(text_vc) == decoded rune count AND LENGTHB(text_vc) == TEXT_LENGTH
	// (or LENGTH(text_vc) == TEXT_LENGTH) proves no suffix truncation across all DB charsets
	// including ZHS16GBK, AL32UTF8, and single-byte charsets.
	if value.Valid && chars.Valid && bytes.Valid &&
		utf8.ValidString(value.String) &&
		int64(utf8.RuneCountInString(value.String)) == chars.Int64 &&
		(textLen.Int64 == bytes.Int64 || textLen.Int64 == chars.Int64) {
		return value.String, nil
	}

	// Bounded LONG fallback for views exceeding TEXT_VC's 4000-byte ceiling (or NULL TEXT_VC).
	var (
		longLen  sql.NullInt64
		longText sql.NullString
		longLang sql.NullString
	)
	err = c.session.QueryRowContext(ctx,
		`SELECT text_length, text, SYS_CONTEXT('USERENV', 'LANGUAGE')
		 FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2 AND text_length >= 1 AND text_length <= :3`,
		owner, view, maxViewDDL).Scan(&longLen, &longText, &longLang)
	if errors.Is(err, sql.ErrNoRows) {
		var reLen sql.NullInt64
		reErr := c.session.QueryRowContext(ctx,
			`SELECT text_length FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2`,
			owner, view).Scan(&reLen)
		if errors.Is(reErr, sql.ErrNoRows) {
			return "", dto.NewAppError(dto.ErrNotFound, "视图不存在或当前账号无权查看", "")
		}
		if reErr != nil {
			return "", reErr
		}
		if reLen.Valid && reLen.Int64 > maxViewDDL {
			return "", dto.NewAppError(dto.ErrUnsupported, "对象声明超过显示上限", "ORA-20001")
		}
		return "", dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取完整视图声明，也无法核实查询正文完整性", "")
	}
	if err != nil {
		return "", err
	}
	lang := longLang.String
	if lang == "" {
		lang = language.String
	}
	if !longLen.Valid || longLen.Int64 < 1 || longLen.Int64 > maxViewDDL ||
		!longText.Valid || !oracleSourceLengthMatches(longText.String, longLen.Int64, lang) {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取完整视图声明，也无法核实查询正文完整性", "")
	}
	if value.Valid && value.String != "" && longLen.Int64 == textLen.Int64 && !strings.HasPrefix(longText.String, value.String) {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取完整视图声明，也无法核实查询正文完整性", "")
	}
	return longText.String, nil
}

// readMViewBody reads SYS.ALL_MVIEWS.QUERY safely for readers hitting ORA-31603/ORA-01031 on GET_DDL.
// It checks QUERY_LEN against limit before transferring the LONG column, enforces the same bound inside
// the transfer query against concurrent oversized replacements, and verifies charset-aware completeness.
func (c *Conn) readMViewBody(ctx context.Context, owner, mview string, limit int) (string, error) {
	checkQueryLen := func() error {
		var curLen sql.NullInt64
		err := c.session.QueryRowContext(ctx,
			`SELECT query_len FROM SYS.ALL_MVIEWS WHERE owner = :1 AND mview_name = :2`,
			owner, mview).Scan(&curLen)
		if errors.Is(err, sql.ErrNoRows) {
			return dto.NewAppError(dto.ErrNotFound, "物化视图不存在或当前账号无权查看", "")
		}
		if err != nil {
			return err
		}
		if !curLen.Valid || curLen.Int64 < 1 {
			return dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取物化视图查询正文", "")
		}
		if curLen.Int64 > int64(limit) {
			return dto.NewAppError(dto.ErrUnsupported, "对象声明超过显示上限", "ORA-20001")
		}
		return nil
	}

	if err := checkQueryLen(); err != nil {
		return "", err
	}

	var qLen sql.NullInt64
	var qText sql.NullString
	var qLang sql.NullString
	err := c.session.QueryRowContext(ctx,
		`SELECT query_len, query, SYS_CONTEXT('USERENV', 'LANGUAGE') FROM SYS.ALL_MVIEWS WHERE owner = :1 AND mview_name = :2 AND query_len >= 1 AND query_len <= :3`,
		owner, mview, limit).Scan(&qLen, &qText, &qLang)
	if errors.Is(err, sql.ErrNoRows) {
		if reErr := checkQueryLen(); reErr != nil {
			return "", reErr
		}
		return "", dto.NewAppError(dto.ErrNotFound, "物化视图不存在或当前账号无权查看", "")
	}
	if err != nil {
		return "", err
	}
	if !qLen.Valid || qLen.Int64 < 1 || qLen.Int64 > int64(limit) || !qText.Valid || !utf8.ValidString(qText.String) {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取完整物化视图声明，也无法核实查询正文完整性", "")
	}
	text := qText.String
	if !oracleSourceLengthMatches(text, qLen.Int64, qLang.String) {
		return "", dto.NewAppError(dto.ErrUnsupported, "物化视图查询正文长度核对失败，无法确认完整性", "")
	}
	return text, nil
}

func (c *Conn) detectViewOrMatView(ctx context.Context, owner, name string) (ddlType string, isMatView bool, err error) {
	var found int
	mvErr := c.session.QueryRowContext(ctx,
		`SELECT 1 FROM SYS.ALL_MVIEWS WHERE owner = :1 AND mview_name = :2 FETCH FIRST 1 ROW ONLY`,
		owner, name).Scan(&found)
	if mvErr == nil {
		return "MATERIALIZED_VIEW", true, nil
	}
	if !errors.Is(mvErr, sql.ErrNoRows) {
		return "", false, mvErr
	}
	vErr := c.session.QueryRowContext(ctx,
		`SELECT 1 FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2 FETCH FIRST 1 ROW ONLY`,
		owner, name).Scan(&found)
	if vErr == nil {
		return "VIEW", false, nil
	}
	if errors.Is(vErr, sql.ErrNoRows) {
		return "", false, dto.NewAppError(dto.ErrNotFound, "视图或物化视图不存在或当前账号无权查看", "")
	}
	return "", false, vErr
}

func (c *Conn) viewDefinition(ctx context.Context, db, owner, view string, allowBody bool) (dto.ViewDefinition, error) {
	if err := c.checkRoute(db); err != nil {
		return dto.ViewDefinition{}, err
	}
	if owner == "" || view == "" {
		return dto.ViewDefinition{}, dto.NewAppError(dto.ErrInvalidArgument, "必须指定视图的 owner 和名称", "")
	}
	var result dto.ViewDefinition
	err := c.use(ctx, func(ctx context.Context) error {
		ddlType, isMatView, detErr := c.detectViewOrMatView(ctx, owner, view)
		if detErr != nil {
			return detErr
		}
		text, err := c.readObjectDDL(ctx, ddlType, owner, view, maxViewDDL)
		if err == nil {
			result = dto.ViewDefinition{Kind: "ddl", Text: text}
			return nil
		}
		var oraErr *network.OracleError
		if !allowBody || !errors.As(err, &oraErr) || (oraErr.ErrCode != 31603 && oraErr.ErrCode != 1031) {
			return err
		}
		if isMatView {
			text, err = c.readMViewBody(ctx, owner, view, maxViewDDL)
		} else {
			text, err = c.readViewBody(ctx, owner, view)
		}
		if err == nil {
			result = dto.ViewDefinition{Kind: "query_text", Text: text}
		}
		return err
	})
	if err != nil {
		return dto.ViewDefinition{}, err
	}
	return result, nil
}

func (c *Conn) GetViewDefinition(ctx context.Context, db, owner, view string) (dto.ViewDefinition, error) {
	return c.viewDefinition(ctx, db, owner, view, true)
}

func (c *Conn) GetTableDDL(ctx context.Context, db, owner, name string) (string, error) {
	if err := c.checkRoute(db); err != nil {
		return "", err
	}
	if name == "" {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "必须指定对象名称", "")
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	var ddl string
	err := c.use(ctx, func(ctx context.Context) error {
		// Check MATERIALIZED_VIEW first because an MV also owns a same-named container row in ALL_OBJECTS(TABLE).
		objType := "VIEW"
		var mvFound int
		mvErr := c.session.QueryRowContext(ctx,
			`SELECT 1 FROM SYS.ALL_MVIEWS WHERE owner = :1 AND mview_name = :2 FETCH FIRST 1 ROW ONLY`,
			owner, name).Scan(&mvFound)
		if mvErr == nil {
			objType = "MATERIALIZED_VIEW"
		} else if !errors.Is(mvErr, sql.ErrNoRows) {
			return mvErr
		} else {
			var detected string
			detErr := c.session.QueryRowContext(ctx,
				`SELECT object_type FROM SYS.ALL_OBJECTS
				 WHERE owner = :1 AND object_name = :2 AND subobject_name IS NULL
				   AND object_type IN ('TABLE', 'VIEW')
				 FETCH FIRST 1 ROW ONLY`, owner, name).Scan(&detected)
			if detErr == nil && detected == "TABLE" {
				objType = "TABLE"
			} else if detErr != nil && !errors.Is(detErr, sql.ErrNoRows) {
				return detErr
			}
		}
		text, err := c.readObjectDDL(ctx, objType, owner, name, maxViewDDL)
		if err != nil {
			return err
		}
		ddl = text
		return nil
	})
	return ddl, err
}

func oracleObjectTypeToKind(objType string) dto.ObjectKind {
	switch strings.ToUpper(strings.TrimSpace(objType)) {
	case "TABLE":
		return dto.ObjectTable
	case "VIEW":
		return dto.ObjectView
	case "MATERIALIZED VIEW":
		return dto.ObjectMatView
	case "SEQUENCE":
		return dto.ObjectSequence
	default:
		return ""
	}
}

func oracleKindToObjectType(kind dto.ObjectKind) string {
	switch kind {
	case dto.ObjectTable:
		return "TABLE"
	case dto.ObjectView:
		return "VIEW"
	case dto.ObjectMatView:
		return "MATERIALIZED VIEW"
	case dto.ObjectSequence:
		return "SEQUENCE"
	default:
		return ""
	}
}

func oracleKindLabel(kind dto.ObjectKind) string {
	switch kind {
	case dto.ObjectView:
		return "视图"
	case dto.ObjectMatView:
		return "物化视图"
	case dto.ObjectSequence:
		return "序列"
	default:
		return "表"
	}
}

func summarizeOracleRiskList(items []string, maxShow int) string {
	if len(items) <= maxShow {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s 等共 %d 项", strings.Join(items[:maxShow], ", "), len(items))
}

// InspectOracleCleanupRisks inspects live Oracle dictionary metadata (inbound enabled foreign keys,
// dependent object invalidations, identity columns, and DELETE triggers) in a read-only transaction
// to populate CleanupPreview.MayAffectOtherTables and actionable warnings.
func (c *Conn) InspectOracleCleanupRisks(
	ctx context.Context,
	db, owner string,
	action dto.CleanupAction,
	targets []dto.ObjectRef,
) (bool, []string, error) {
	if err := c.checkRoute(db); err != nil {
		return false, nil, err
	}
	if len(targets) == 0 {
		return false, nil, nil
	}
	if owner == "" {
		owner = c.currentSchema()
	}

	// Oracle TRUNCATE TABLE is blocked (ORA-02266) by ENABLED foreign keys from other tables;
	// self-referencing FKs are permitted. Oracle DROP TABLE (without CASCADE CONSTRAINTS) is
	// blocked (ORA-02449) by ANY foreign key from other tables, including DISABLED foreign keys.
	const inboundEnabledFKSQL = `SELECT fk.owner, fk.table_name, fk.constraint_name
		FROM SYS.ALL_CONSTRAINTS pk
		JOIN SYS.ALL_CONSTRAINTS fk
		  ON fk.r_owner = pk.owner
		 AND fk.r_constraint_name = pk.constraint_name
		WHERE pk.owner = :1
		  AND pk.table_name = :2
		  AND pk.constraint_type IN ('P', 'U')
		  AND fk.constraint_type = 'R'
		  AND fk.status = 'ENABLED'
		ORDER BY fk.owner, fk.table_name, fk.constraint_name`

	const inboundAllFKSQL = `SELECT fk.owner, fk.table_name, fk.constraint_name
		FROM SYS.ALL_CONSTRAINTS pk
		JOIN SYS.ALL_CONSTRAINTS fk
		  ON fk.r_owner = pk.owner
		 AND fk.r_constraint_name = pk.constraint_name
		WHERE pk.owner = :1
		  AND pk.table_name = :2
		  AND pk.constraint_type IN ('P', 'U')
		  AND fk.constraint_type = 'R'
		ORDER BY fk.owner, fk.table_name, fk.constraint_name`

	const depsSQL = `SELECT d.owner, d.name, d.type
		FROM SYS.ALL_DEPENDENCIES d
		WHERE d.referenced_owner = :1
		  AND d.referenced_name = :2
		  AND d.referenced_type = :3
		  AND NOT (d.owner = :4 AND d.name = :5 AND d.type = :6)
		ORDER BY d.owner, d.type, d.name`

	const identColsSQL = `SELECT column_name
		FROM SYS.ALL_TAB_IDENTITY_COLS
		WHERE owner = :1 AND table_name = :2
		ORDER BY column_name`

	const delTriggersSQL = `SELECT owner, trigger_name
		FROM SYS.ALL_TRIGGERS
		WHERE table_owner = :1
		  AND table_name = :2
		  AND UPPER(triggering_event) LIKE '%DELETE%'
		ORDER BY owner, trigger_name`

	mayAffectOtherTables := false
	var warnings []string

	err := c.use(ctx, func(ctx context.Context) error {
		tx, err := c.beginReadOnlyTx(ctx)
		if err != nil {
			return err
		}
		defer func() {
			_ = c.rollbackReadOnlyTx(tx)
		}()

		for _, target := range targets {
			kind := target.Kind
			if action == dto.CleanupActionTruncate || kind == "" {
				kind = dto.ObjectTable
			}
			if kind == dto.ObjectTable {
				fkQuery := inboundEnabledFKSQL
				if action == dto.CleanupActionDrop {
					fkQuery = inboundAllFKSQL
				}
				fkRows, fkErr := tx.QueryContext(ctx, fkQuery, owner, target.Name)
				if fkErr != nil {
					return fkErr
				}
				var fkLabels []string
				for fkRows.Next() {
					var fkOwner, fkTable, fkName string
					if scanErr := fkRows.Scan(&fkOwner, &fkTable, &fkName); scanErr != nil {
						_ = fkRows.Close()
						return scanErr
					}
					// Self-referencing FKs do not block Oracle TRUNCATE TABLE or DROP TABLE.
					if fkOwner == owner && fkTable == target.Name {
						continue
					}
					mayAffectOtherTables = true
					fkLabels = append(fkLabels, fmt.Sprintf("%s.%s (%s)", fkOwner, fkTable, fkName))
				}
				if err := fkRows.Err(); err != nil {
					_ = fkRows.Close()
					return err
				}
				if err := fkRows.Close(); err != nil {
					return err
				}
				if len(fkLabels) > 0 {
					if action == dto.CleanupActionTruncate {
						warnings = append(warnings, fmt.Sprintf(
							"表 %s 存在其他表启用的入向外键引用 (%s)：不带 CASCADE 的 TRUNCATE TABLE 将被数据库拒绝 (ORA-02266)",
							target.Name, summarizeOracleRiskList(fkLabels, 8),
						))
					} else {
						warnings = append(warnings, fmt.Sprintf(
							"表 %s 存在其他表的入向外键引用 (%s)：不带 CASCADE CONSTRAINTS 的 DROP TABLE 将被数据库拒绝 (ORA-02449)",
							target.Name, summarizeOracleRiskList(fkLabels, 8),
						))
					}
				}
			}

			if action == dto.CleanupActionTruncate {
				idRows, idErr := tx.QueryContext(ctx, identColsSQL, owner, target.Name)
				if idErr != nil {
					return idErr
				}
				var idCols []string
				for idRows.Next() {
					var col string
					if scanErr := idRows.Scan(&col); scanErr != nil {
						_ = idRows.Close()
						return scanErr
					}
					idCols = append(idCols, col)
				}
				if err := idRows.Err(); err != nil {
					_ = idRows.Close()
					return err
				}
				if err := idRows.Close(); err != nil {
					return err
				}
				if len(idCols) > 0 {
					warnings = append(warnings, fmt.Sprintf(
						"表 %s 包含 IDENTITY 列 (%s)：Oracle TRUNCATE TABLE 不会重置其底层序列值",
						target.Name, summarizeOracleRiskList(idCols, 8),
					))
				}

				trigRows, trigErr := tx.QueryContext(ctx, delTriggersSQL, owner, target.Name)
				if trigErr != nil {
					return trigErr
				}
				var trigs []string
				for trigRows.Next() {
					var tOwner, tName string
					if scanErr := trigRows.Scan(&tOwner, &tName); scanErr != nil {
						_ = trigRows.Close()
						return scanErr
					}
					trigs = append(trigs, fmt.Sprintf("%s.%s", tOwner, tName))
				}
				if err := trigRows.Err(); err != nil {
					_ = trigRows.Close()
					return err
				}
				if err := trigRows.Close(); err != nil {
					return err
				}
				if len(trigs) > 0 {
					warnings = append(warnings, fmt.Sprintf(
						"表 %s 存在 DELETE 触发器 (%s)：Oracle TRUNCATE TABLE 不会触发这些触发器",
						target.Name, summarizeOracleRiskList(trigs, 8),
					))
				}
			}

			if action == dto.CleanupActionDrop {
				refType := oracleKindToObjectType(kind)
				if refType != "" {
					depRows, depErr := tx.QueryContext(ctx, depsSQL, owner, target.Name, refType, owner, target.Name, refType)
					if depErr != nil {
						return depErr
					}
					var deps []string
					for depRows.Next() {
						var dOwner, dName, dType string
						if scanErr := depRows.Scan(&dOwner, &dName, &dType); scanErr != nil {
							_ = depRows.Close()
							return scanErr
						}
						// Skip a materialized view's own container table row.
						if kind == dto.ObjectMatView && dOwner == owner && dName == target.Name && strings.EqualFold(dType, "TABLE") {
							continue
						}
						deps = append(deps, fmt.Sprintf("%s %s.%s", dType, dOwner, dName))
					}
					if err := depRows.Err(); err != nil {
						_ = depRows.Close()
						return err
					}
					if err := depRows.Close(); err != nil {
						return err
					}
					if len(deps) > 0 {
						warnings = append(warnings, fmt.Sprintf(
							"删除%s %s 将导致以下依赖对象变为 INVALID 状态: %s",
							oracleKindLabel(kind), target.Name, summarizeOracleRiskList(deps, 8),
						))
					}
				}
			}
		}

		return c.rollbackReadOnlyTx(tx)
	})
	if err != nil {
		return false, nil, err
	}
	return mayAffectOtherTables, warnings, nil
}

// isOracleOrdinaryTable verifies that (owner, table) is a local ordinary table (not a view,
// materialized view container, external table, nested/secondary table, or recyclebin entry).
func isOracleOrdinaryTable(ctx context.Context, q sqlQuerier, owner, table string) (int64, bool, error) {
	const ordinarySQL = `SELECT o.object_id
		FROM SYS.ALL_TABLES t
		JOIN SYS.ALL_OBJECTS o
		  ON o.owner = t.owner
		 AND o.object_name = t.table_name
		 AND o.object_type = 'TABLE'
		 AND o.subobject_name IS NULL
		WHERE t.owner = :1
		  AND t.table_name = :2
		  AND t.nested = 'NO'
		  AND t.secondary = 'N'
		  AND (t.iot_type IS NULL OR t.iot_type = 'IOT')
		  AND NVL(t.dropped, 'NO') = 'NO'
		  AND t.table_name NOT LIKE 'BIN$%'
		  AND NOT EXISTS (
			SELECT 1 FROM SYS.ALL_MVIEWS mv
			WHERE mv.owner = t.owner AND mv.container_name = t.table_name
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES et
			WHERE et.owner = t.owner AND et.table_name = t.table_name
		  )`
	var objID int64
	err := q.QueryRowContext(ctx, ordinarySQL, owner, table).Scan(&objID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return objID, true, nil
}

// lookupOracleObjectType returns the highest-priority object_type visible in SYS.ALL_OBJECTS for
// (owner, name), prioritizing MATERIALIZED VIEW ahead of its same-named underlying TABLE container.
func lookupOracleObjectType(ctx context.Context, q sqlQuerier, owner, name string) (string, bool, error) {
	const objSQL = `SELECT object_type
		FROM SYS.ALL_OBJECTS
		WHERE owner = :1
		  AND object_name = :2
		  AND subobject_name IS NULL
		ORDER BY CASE object_type
			WHEN 'MATERIALIZED VIEW' THEN 1
			WHEN 'TABLE' THEN 2
			WHEN 'VIEW' THEN 3
			WHEN 'SEQUENCE' THEN 4
			ELSE 5
		END
		FETCH FIRST 1 ROW ONLY`
	var objType string
	err := q.QueryRowContext(ctx, objSQL, owner, name).Scan(&objType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return objType, true, nil
}

// ExecOracleCleanupStep executes one allowlisted, dictionary-verified Oracle cleanup statement
// (TRUNCATE TABLE or DROP TABLE/VIEW/MATERIALIZED VIEW/SEQUENCE without CASCADE/PURGE) while
// keeping Conn.Exec fail-closed for free-form SQL Editor requests.
func (c *Conn) ExecOracleCleanupStep(
	ctx context.Context,
	db, owner string,
	action dto.CleanupAction,
	kind dto.ObjectKind,
	name string,
) (writeSent bool, err error) {
	if c.readOnly {
		return false, dto.NewAppError(dto.ErrReadOnlyDenied, "当前连接处于只读模式，已拦截清理操作", "")
	}
	if err := c.checkRoute(db); err != nil {
		return false, err
	}
	if owner == "" || name == "" {
		return false, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 清理目标的 Schema (owner) 和对象名不能为空", "")
	}
	if strings.ContainsRune(owner, '"') || strings.ContainsRune(name, '"') {
		return false, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 清理目标标识符不允许包含双引号字符 (\")", "")
	}
	if len(owner) > 128 || len(name) > 128 {
		return false, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 清理目标标识符长度超过 128 字节限制", "")
	}
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		return false, err
	}
	qName, err := quoteOracleIdent(name)
	if err != nil {
		return false, err
	}

	var sqlStr string
	switch action {
	case dto.CleanupActionTruncate:
		if kind != "" && kind != dto.ObjectTable {
			return false, dto.NewAppError(dto.ErrUnsupported, "Oracle TRUNCATE 仅支持本地普通表", string(kind))
		}
		sqlStr = fmt.Sprintf("TRUNCATE TABLE %s.%s", qOwner, qName)
	case dto.CleanupActionDrop:
		kw := oracleKindToObjectType(kind)
		if kw == "" {
			return false, dto.NewAppError(dto.ErrUnsupported, "Oracle DROP 不支持该对象类型", string(kind))
		}
		sqlStr = fmt.Sprintf("DROP %s %s.%s", kw, qOwner, qName)
	default:
		return false, dto.NewAppError(dto.ErrInvalidArgument, "不支持的 Oracle 清理操作类型", string(action))
	}

	acked := false
	err = c.use(ctx, func(ctx context.Context) error {
		// Pre-dispatch dictionary verification (writeSent remains false if rejected here).
		if action == dto.CleanupActionTruncate {
			_, isOrd, ordErr := isOracleOrdinaryTable(ctx, c.session, owner, name)
			if ordErr != nil {
				return ordErr
			}
			if !isOrd {
				objType, found, lerr := lookupOracleObjectType(ctx, c.session, owner, name)
				if lerr != nil {
					return lerr
				}
				if found {
					return dto.NewAppError(dto.ErrUnsupported,
						fmt.Sprintf("目标 %q (%s) 不是可清空的本地普通表，已拒绝 TRUNCATE", name, objType), objType)
				}
				return dto.NewAppError(dto.ErrNotFound, "目标表不存在或当前账号无权查看", "ORA-00942")
			}
		} else if action == dto.CleanupActionDrop && kind == dto.ObjectTable {
			_, isOrd, ordErr := isOracleOrdinaryTable(ctx, c.session, owner, name)
			if ordErr != nil {
				return ordErr
			}
			if !isOrd {
				var mvFound int
				mvErr := c.session.QueryRowContext(ctx,
					`SELECT 1 FROM SYS.ALL_MVIEWS WHERE owner = :1 AND container_name = :2 FETCH FIRST 1 ROW ONLY`,
					owner, name).Scan(&mvFound)
				if mvErr == nil {
					return dto.NewAppError(dto.ErrUnsupported,
						fmt.Sprintf("目标 %q 是物化视图的底层容器表，请通过删除物化视图操作执行", name), "MATERIALIZED VIEW")
				}
				if !errors.Is(mvErr, sql.ErrNoRows) {
					return mvErr
				}
				objType, found, lerr := lookupOracleObjectType(ctx, c.session, owner, name)
				if lerr != nil {
					return lerr
				}
				if found {
					return dto.NewAppError(dto.ErrUnsupported,
						fmt.Sprintf("目标 %q (%s) 不是可删除的本地普通表，已拒绝 DROP TABLE", name, objType), objType)
				}
				return dto.NewAppError(dto.ErrNotFound, "目标表不存在或当前账号无权查看", "ORA-00942")
			}
		}

		c.ResetWireTracker()
		_, execErr := c.session.ExecContext(ctx, sqlStr)
		writeSent = c.WriteSent()
		if execErr == nil {
			acked = true
		}
		return execErr
	})
	if acked {
		return writeSent, nil
	}
	return writeSent, err
}

// CheckTableRows implements driver.TableRowChecker for post-unknown Oracle TRUNCATE verification.
// Inside a dedicated READ COMMITTED transaction (always rolled back), it confirms the target is a
// local ordinary table (never reading through a view, materialized view, synonym, or external table),
// reads at most one constant row (SELECT 1 ... FETCH FIRST 1 ROW ONLY), and re-verifies live OBJECT_ID
// after rollback. Using READ COMMITTED avoids ORA-01466 ("table definition has changed") when checking
// a table within the same 1-second timestamp tick after TRUNCATE TABLE updates OBJ$.MTIME.
func (c *Conn) CheckTableRows(ctx context.Context, db, owner, table string) (driver.TableRowCheck, error) {
	if err := ctx.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}
	if err := c.checkRoute(db); err != nil {
		return driver.TableRowCheck{}, err
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	if owner == "" || table == "" {
		return driver.TableRowCheck{}, dto.NewAppError(dto.ErrInvalidArgument, "必须指定目标 Schema (owner) 与表名", "")
	}
	qOwner, err := quoteOracleIdent(owner)
	if err != nil {
		return driver.TableRowCheck{}, err
	}
	qTable, err := quoteOracleIdent(table)
	if err != nil {
		return driver.TableRowCheck{}, err
	}

	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return driver.TableRowCheck{}, ctx.Err()
	}
	if c.closed.Load() {
		return driver.TableRowCheck{}, classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		return driver.TableRowCheck{}, err
	}

	var check driver.TableRowCheck
	var checkErr error
	var rbErr error
	runErr := c.withInterrupt(ctx, func() error {
		physCtx := context.WithoutCancel(ctx)
		tx, beginErr := c.session.BeginTx(physCtx, nil)
		if beginErr != nil {
			checkErr = beginErr
			return nil
		}
		defer func() {
			if tx != nil {
				err := tx.Rollback()
				if err != nil && !errors.Is(err, sql.ErrTxDone) {
					c.AbortInFlight()
					rbErr = err
				}
			}
		}()

		objIDBefore, isOrd, ordErr := isOracleOrdinaryTable(physCtx, tx, owner, table)
		if ordErr != nil {
			checkErr = ordErr
			return nil
		}
		if !isOrd {
			objType, found, lerr := lookupOracleObjectType(physCtx, tx, owner, table)
			if lerr != nil {
				checkErr = lerr
				return nil
			}
			if found {
				check = driver.TableRowCheck{
					Finding: driver.TableOtherKind,
					Kind:    oracleObjectTypeToKind(objType),
				}
				return nil
			}
			// ALL_OBJECTS lists only objects visible to the current account. For the schema's own
			// user (exact case-sensitive match because Oracle quoted usernames are case-sensitive),
			// absence proves the object does not exist; for a cross-owner account, absence cannot
			// distinguish missing from unprivileged.
			if owner == c.Identity().SessionUser {
				check = driver.TableRowCheck{Finding: driver.TableMissing}
			} else {
				check = driver.TableRowCheck{Finding: driver.TableKindUnconfirmed}
			}
			return nil
		}

		c.ResetWireTracker()
		rows, qErr := tx.QueryContext(physCtx, fmt.Sprintf("SELECT 1 FROM %s.%s FETCH FIRST 1 ROW ONLY", qOwner, qTable))
		if qErr != nil {
			var oraErr *network.OracleError
			if errors.As(qErr, &oraErr) {
				switch oraErr.ErrCode {
				case 1031:
					check = driver.TableRowCheck{Finding: driver.TableNoPrivilege, Err: qErr}
					return nil
				case 942:
					if owner == c.Identity().SessionUser {
						check = driver.TableRowCheck{Finding: driver.TableMissing, Err: qErr}
					} else {
						check = driver.TableRowCheck{Finding: driver.TableKindUnconfirmed}
					}
					return nil
				}
			}
			checkErr = qErr
			return nil
		}
		hasRow := rows.Next()
		closeErr := rows.Close()
		iterErr := rows.Err()
		if iterErr != nil {
			checkErr = iterErr
			return nil
		}
		if closeErr != nil {
			checkErr = closeErr
			return nil
		}

		// Close the READ COMMITTED verification transaction explicitly before verifying live OBJECT_ID,
		// so a concurrent DROP + CREATE VIEW/TABLE during the read cannot silently pass off rows
		// from a replacement object. (TRUNCATE changes DATA_OBJECT_ID, not OBJECT_ID.)
		if endErr := tx.Rollback(); endErr != nil && !errors.Is(endErr, sql.ErrTxDone) {
			tx = nil
			c.AbortInFlight()
			rbErr = endErr
			return nil
		}
		tx = nil

		objIDAfter, isOrdAfter, afterErr := isOracleOrdinaryTable(physCtx, c.session, owner, table)
		if afterErr != nil {
			checkErr = afterErr
			return nil
		}
		if !isOrdAfter {
			objType, found, lerr := lookupOracleObjectType(physCtx, c.session, owner, table)
			if lerr != nil {
				checkErr = lerr
				return nil
			}
			if found {
				check = driver.TableRowCheck{
					Finding: driver.TableOtherKind,
					Kind:    oracleObjectTypeToKind(objType),
				}
				return nil
			}
			if owner == c.Identity().SessionUser {
				check = driver.TableRowCheck{Finding: driver.TableMissing}
			} else {
				check = driver.TableRowCheck{Finding: driver.TableKindUnconfirmed}
			}
			return nil
		}
		if objIDAfter != objIDBefore {
			checkErr = dto.NewAppError(dto.ErrPlanInvalidated, "核对期间目标表对象身份 (OBJECT_ID) 发生变化，请重新核对", "")
			return nil
		}
		if hasRow {
			check = driver.TableRowCheck{Finding: driver.TableHasRows}
		} else {
			check = driver.TableRowCheck{Finding: driver.TableNoRows}
		}
		return nil
	})
	if rbErr != nil {
		baseErr := checkErr
		if baseErr == nil {
			baseErr = runErr
		}
		return driver.TableRowCheck{}, &driver.TableRowCheckError{Err: baseErr, RollbackErr: rbErr}
	}
	if runErr != nil {
		return driver.TableRowCheck{}, runErr
	}
	if checkErr != nil {
		appErr := classify(checkErr, false)
		if appErr.Code == dto.ErrSessionLost {
			c.AbortInFlight()
		}
		return driver.TableRowCheck{}, appErr
	}
	return check, nil
}

// CheckCatalogObjects implements driver.CatalogObjectChecker for post-unknown Oracle DROP
// verification by inspecting SYS.ALL_OBJECTS in a dedicated read-only transaction, preserving
// completed observations on mid-batch failure and never treating an invalid/invisible owner
// as proof that objects were deleted.
func (c *Conn) CheckCatalogObjects(ctx context.Context, db, owner string, names []string) driver.CatalogObjectBatchResult {
	if err := ctx.Err(); err != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
	}
	if err := c.checkRoute(db); err != nil {
		return driver.CatalogObjectBatchResult{FailedIndex: -1, Err: err}
	}
	if owner == "" {
		owner = c.currentSchema()
	}
	if owner == "" {
		return driver.CatalogObjectBatchResult{
			FailedIndex: -1,
			Err:         dto.NewAppError(dto.ErrInvalidArgument, "缺少目标 Oracle Schema (owner)", ""),
		}
	}
	checked := make(map[string]driver.CatalogObjectCheck, len(names))
	if len(names) == 0 {
		return driver.CatalogObjectBatchResult{Checked: checked, FailedIndex: -1}
	}

	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return driver.CatalogObjectBatchResult{Checked: checked, FailedIndex: -1, Err: ctx.Err()}
	}
	if c.closed.Load() {
		return driver.CatalogObjectBatchResult{Checked: checked, FailedIndex: -1, Err: classify(net.ErrClosed, false)}
	}
	if err := ctx.Err(); err != nil {
		return driver.CatalogObjectBatchResult{Checked: checked, FailedIndex: -1, Err: err}
	}

	failedIdx := -1
	var loopErr error
	var rbErr error

	runErr := c.withInterrupt(ctx, func() error {
		physCtx := context.WithoutCancel(ctx)
		tx, beginErr := c.beginReadOnlyTx(physCtx)
		if beginErr != nil {
			loopErr = beginErr
			return nil
		}
		defer func() {
			if tx != nil {
				err := tx.Rollback()
				if err != nil && !errors.Is(err, sql.ErrTxDone) {
					c.AbortInFlight()
					rbErr = err
				}
			}
		}()

		// Verify owner exists/is visible before inspecting SYS.ALL_OBJECTS.
		// Note: ALL_USERS visibility does NOT guarantee full ALL_OBJECTS visibility across schemas.
		// For own-schema targets, absence in ALL_OBJECTS proves CatalogObjectNotFound; for
		// cross-owner targets, visible objects are still reported as CatalogObjectVisible, while
		// invisible ones are omitted from Checked and surfaced as an indeterminate privilege error.
		isOwnSchema := owner == c.Identity().SessionUser
		if !isOwnSchema {
			var foundOwner string
			ownerErr := tx.QueryRowContext(physCtx,
				`SELECT username FROM SYS.ALL_USERS WHERE username = :1`, owner).Scan(&foundOwner)
			if errors.Is(ownerErr, sql.ErrNoRows) {
				loopErr = dto.NewAppError(dto.ErrNotFound, "指定的 Oracle Schema (owner) 不存在或当前账号不可见", "ORA-01435")
				return nil
			}
			if ownerErr != nil {
				loopErr = ownerErr
				return nil
			}
		}

		hasCrossOwnerUnconfirmed := false
		for i, name := range names {
			if cerr := ctx.Err(); cerr != nil {
				failedIdx = i
				loopErr = cerr
				return nil
			}
			objType, found, lerr := lookupOracleObjectType(physCtx, tx, owner, name)
			if lerr != nil {
				failedIdx = i
				loopErr = lerr
				return nil
			}
			if found {
				checked[name] = driver.CatalogObjectCheck{
					Finding: driver.CatalogObjectVisible,
					Kind:    oracleObjectTypeToKind(objType),
				}
			} else if isOwnSchema {
				checked[name] = driver.CatalogObjectCheck{
					Finding: driver.CatalogObjectNotFound,
				}
			} else {
				hasCrossOwnerUnconfirmed = true
			}
		}
		if hasCrossOwnerUnconfirmed {
			failedIdx = -1
			loopErr = dto.NewAppError(
				dto.ErrReadOnlyDenied,
				"无法确认跨 Schema 目标对象是否已被删除：当前账号在 SYS.ALL_OBJECTS 中仅能看到有权限访问的对象，不可见并不代表对象已被删除",
				"",
			)
		}
		return nil
	})

	finalErr := loopErr
	if finalErr == nil && runErr != nil {
		finalErr = runErr
	}
	if finalErr == nil && rbErr != nil {
		finalErr = rbErr
		failedIdx = -1
	}
	if finalErr != nil {
		if c.closed.Load() {
			finalErr = classify(finalErr, false)
		} else if appErr := classify(finalErr, false); appErr != nil {
			if appErr.Code == dto.ErrSessionLost {
				c.AbortInFlight()
			}
			finalErr = appErr
		}
	}
	return driver.CatalogObjectBatchResult{
		Checked:     checked,
		FailedIndex: failedIdx,
		Err:         finalErr,
	}
}
