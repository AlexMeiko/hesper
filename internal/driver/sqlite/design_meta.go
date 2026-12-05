package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

var _ driver.TableDesignInspector = (*Conn)(nil)

// InspectTableDesign implements driver.TableDesignInspector for SQLite.
// It inspects PRAGMA table_xinfo, PRAGMA table_list, PRAGMA index_list/index_info,
// PRAGMA foreign_key_list, sqlite_master table DDL (inline CHECK, AUTOINCREMENT,
// GENERATED expressions, COLLATE, CONSTRAINT names), standalone indexes (RawCreateSQL),
// table triggers, all transitive dependent views in dependency/creation order,
// every INSTEAD OF trigger attached to those views, and computes a deterministic SHA-256 fingerprint.
func (c *Conn) InspectTableDesign(ctx context.Context, db, _, table string) (*dto.TableDesignSpec, error) {
	if db == "" {
		db = "main"
	}
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "SQLite 表设计器缺少目标表名", "")
	}

	master := QuoteIdent(db) + ".sqlite_master"
	var actualName, objType string
	var tableSQL sql.NullString
	err := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT name, type, sql
		FROM %s
		WHERE name = ? COLLATE NOCASE AND type IN ('table', 'view')
		LIMIT 1`, master), table).Scan(&actualName, &objType, &tableSQL)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在", table), table)
		}
		return nil, classifySQLiteError(err)
	}

	spec := &dto.TableDesignSpec{
		Database:    db,
		Table:       actualName,
		Dialect:     dto.EngineSQLite,
		Engine:      "SQLite",
		Columns:     make([]dto.DesignerColumn, 0),
		Indexes:     make([]dto.DesignerIndex, 0),
		ForeignKeys: make([]dto.DesignerForeignKey, 0),
		Checks:      make([]dto.DesignerCheck, 0),
		ReadOnly:    c.readOnly,
	}

	if objType != "table" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("对象 %s 不是普通表 (%s)", actualName, objType))
		return spec, nil
	}
	if strings.HasPrefix(strings.ToLower(actualName), "sqlite_") {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("不支持设计 SQLite 内部系统表: %s", actualName))
		return spec, nil
	}
	rawDDL := strings.TrimSpace(tableSQL.String)
	if rawDDL == "" {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("表 %s 缺少建表 DDL 定义", actualName))
		return spec, nil
	}
	if isSQLiteVirtualTableDDL(rawDDL) {
		spec.UnsupportedReasons = append(spec.UnsupportedReasons, fmt.Sprintf("暂不支持设计 SQLite 虚拟表 (VIRTUAL TABLE): %s", actualName))
		return spec, nil
	}

	spec.CreateTableSQL = strings.TrimRight(rawDDL, ";") + ";"

	flags, flagErr := c.readTableFlags(ctx, c.conn, db, actualName)
	if flagErr == nil {
		spec.WithoutRowID = flags.withoutRowID
		spec.Strict = flags.strict
	}

	parsedDDL := parseSQLiteCreateTableDDL(rawDDL)
	if !spec.WithoutRowID && parsedDDL.withoutRowID {
		spec.WithoutRowID = true
	}
	if !spec.Strict && parsedDDL.strict {
		spec.Strict = true
	}

	// 1. Columns via PRAGMA table_xinfo (preserving PrimaryKeyOrdinal, generated columns, defaults).
	colQuery := fmt.Sprintf("PRAGMA %s.table_xinfo(%s)", QuoteIdent(db), QuoteIdent(actualName))
	colRows, err := c.conn.QueryContext(ctx, colQuery)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	pkCount := 0
	for colRows.Next() {
		var cid int
		var name, colType string
		var notNull, pk, hidden int
		var dflt sql.NullString
		if err := colRows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk, &hidden); err != nil {
			_ = colRows.Close()
			return nil, classifySQLiteError(err)
		}
		if hidden == 1 {
			continue
		}
		isGen := hidden == 2 || hidden == 3
		genStored := hidden == 3
		var dfltPtr *string
		if dflt.Valid {
			v := dflt.String
			dfltPtr = &v
		}
		if pk > 0 {
			pkCount++
		}
		lowerName := strings.ToLower(name)
		spec.Columns = append(spec.Columns, dto.DesignerColumn{
			OriginalName:      name,
			Name:              name,
			DataType:          colType,
			Nullable:          notNull == 0,
			DefaultExpr:       dfltPtr,
			PrimaryKey:        pk > 0,
			PrimaryKeyOrdinal: pk,
			IsGenerated:       isGen,
			GeneratedExpr:     parsedDDL.genExprByCol[lowerName],
			GeneratedStored:   genStored,
			Collation:         parsedDDL.collationByCol[lowerName],
		})
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = colRows.Close()

	hasGlobalAutoInc := hasSQLiteAutoIncrementKeyword(rawDDL)
	for i := range spec.Columns {
		col := &spec.Columns[i]
		lowerName := strings.ToLower(col.Name)
		if pkCount == 1 && col.PrimaryKey && !spec.WithoutRowID && strings.EqualFold(strings.TrimSpace(col.DataType), "INTEGER") {
			if parsedDDL.autoIncByCol[lowerName] || hasGlobalAutoInc {
				col.AutoIncrement = true
			}
		}
	}

	// 2. Standalone indexes + inline UNIQUE/PK indexes via PRAGMA index_list/index_info + sqlite_master.
	idxSQLByName := make(map[string]string)
	idxSQLRows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT name, sql
		FROM %s
		WHERE type = 'index'
		  AND tbl_name = ? COLLATE NOCASE
		  AND sql IS NOT NULL
		ORDER BY name`, master), actualName)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	for idxSQLRows.Next() {
		var idxName, idxSQL string
		if err := idxSQLRows.Scan(&idxName, &idxSQL); err != nil {
			_ = idxSQLRows.Close()
			return nil, classifySQLiteError(err)
		}
		trimmed := strings.TrimSpace(idxSQL)
		if trimmed != "" {
			idxSQLByName[strings.ToLower(idxName)] = strings.TrimRight(trimmed, ";") + ";"
		}
	}
	if err := idxSQLRows.Err(); err != nil {
		_ = idxSQLRows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = idxSQLRows.Close()

	_, idxMetas, err := c.readIndexesWith(ctx, c.conn, db, actualName)
	if err != nil {
		return nil, err
	}
	for _, meta := range idxMetas {
		rawCreate := idxSQLByName[strings.ToLower(meta.name)]
		whereClause := ""
		if meta.partial && rawCreate != "" {
			whereClause = extractSQLiteIndexWhere(rawCreate)
		}
		cols := make([]string, len(meta.columns))
		copy(cols, meta.columns)
		spec.Indexes = append(spec.Indexes, dto.DesignerIndex{
			OriginalName: meta.name,
			Name:         meta.name,
			Unique:       meta.unique,
			Method:       "BTREE",
			Columns:      cols,
			IsPrimary:    meta.origin == "pk",
			IsExpression: meta.hasExpression,
			RawCreateSQL: rawCreate,
			WhereClause:  whereClause,
		})
	}
	sort.Slice(spec.Indexes, func(i, j int) bool {
		if spec.Indexes[i].IsPrimary != spec.Indexes[j].IsPrimary {
			return spec.Indexes[i].IsPrimary
		}
		return strings.ToLower(spec.Indexes[i].Name) < strings.ToLower(spec.Indexes[j].Name)
	})

	// 3. Foreign keys via PRAGMA foreign_key_list (grouped by id, ordered by seq).
	if err := c.loadSQLiteDesignForeignKeys(ctx, db, actualName, master, parsedDDL, spec); err != nil {
		return nil, err
	}

	// 4. Inline CHECK constraints parsed from CREATE TABLE DDL.
	usedCheckNames := make(map[string]bool)
	for _, chk := range parsedDDL.checks {
		if chk.name != "" {
			usedCheckNames[strings.ToLower(chk.name)] = true
		}
	}
	synthIdx := 1
	for _, chk := range parsedDDL.checks {
		name := chk.name
		if name == "" {
			for {
				cand := fmt.Sprintf("chk_%s_%d", actualName, synthIdx)
				synthIdx++
				if !usedCheckNames[strings.ToLower(cand)] {
					name = cand
					usedCheckNames[strings.ToLower(cand)] = true
					break
				}
			}
		}
		spec.Checks = append(spec.Checks, dto.DesignerCheck{
			OriginalName: name,
			Name:         name,
			Expression:   chk.expression,
		})
	}

	// 5. Table triggers attached directly to this table.
	trigRows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT name, sql
		FROM %s
		WHERE type = 'trigger'
		  AND tbl_name = ? COLLATE NOCASE
		  AND sql IS NOT NULL
		ORDER BY name`, master), actualName)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	for trigRows.Next() {
		var trigName, trigSQL string
		if err := trigRows.Scan(&trigName, &trigSQL); err != nil {
			_ = trigRows.Close()
			return nil, classifySQLiteError(err)
		}
		trimmed := strings.TrimSpace(trigSQL)
		if trimmed == "" {
			continue
		}
		timing, event := parseSQLiteTriggerHeader(trimmed)
		spec.Triggers = append(spec.Triggers, dto.DesignerTrigger{
			Name:       trigName,
			Timing:     timing,
			Event:      event,
			Definition: strings.TrimRight(trimmed, ";") + ";",
		})
	}
	if err := trigRows.Err(); err != nil {
		_ = trigRows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = trigRows.Close()

	// 6. Dependent views (direct AND multi-hop transitive!) in exact creation/dependency order,
	//    plus EVERY trigger (INSTEAD OF INSERT/UPDATE/DELETE) attached to each dependent view!
	depViews, err := c.loadSQLiteDependentViews(ctx, db, master, actualName)
	if err != nil {
		return nil, err
	}
	spec.DependentViews = depViews

	// 7. Compute deterministic SHA-256 fingerprint covering table DDL, columns, indexes, FKs, checks,
	//    table triggers, and dependent views + INSTEAD OF triggers.
	spec.Fingerprint = computeSQLiteDesignFingerprint(spec)

	return spec, nil
}

func (c *Conn) loadSQLiteDesignForeignKeys(
	ctx context.Context,
	db, actualName, master string,
	parsed parsedSQLiteTableDDL,
	spec *dto.TableDesignSpec,
) error {
	fkQuery := fmt.Sprintf("PRAGMA %s.foreign_key_list(%s)", QuoteIdent(db), QuoteIdent(actualName))
	fkRows, err := c.conn.QueryContext(ctx, fkQuery)
	if err != nil {
		return classifySQLiteError(err)
	}

	type fkPart struct {
		seq     int
		fromCol string
		toCol   string
		toValid bool
	}
	type fkGroup struct {
		id       int
		refTable string
		onUpdate string
		onDelete string
		parts    []fkPart
	}
	groupsByID := make(map[int]*fkGroup)
	var groupIDs []int
	for fkRows.Next() {
		var id, seq int
		var refTable, fromCol string
		var toCol sql.NullString
		var onUpdate, onDelete, match string
		if err := fkRows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
			_ = fkRows.Close()
			return classifySQLiteError(err)
		}
		g, ok := groupsByID[id]
		if !ok {
			g = &fkGroup{
				id:       id,
				refTable: refTable,
				onUpdate: strings.ToUpper(strings.TrimSpace(onUpdate)),
				onDelete: strings.ToUpper(strings.TrimSpace(onDelete)),
			}
			groupsByID[id] = g
			groupIDs = append(groupIDs, id)
		}
		g.parts = append(g.parts, fkPart{
			seq:     seq,
			fromCol: fromCol,
			toCol:   toCol.String,
			toValid: toCol.Valid && toCol.String != "",
		})
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return classifySQLiteError(err)
	}
	_ = fkRows.Close()

	sort.Ints(groupIDs)

	// Collect parsed explicit FK constraint names by signature (cols + refTable).
	fkNamesBySig := make(map[string][]string)
	usedFKNames := make(map[string]bool)
	for _, pf := range parsed.fkNames {
		if pf.name != "" {
			sig := sqliteFKSig(pf.cols, pf.refTable)
			fkNamesBySig[sig] = append(fkNamesBySig[sig], pf.name)
			usedFKNames[strings.ToLower(pf.name)] = true
		}
	}

	refPKCache := make(map[string][]string)
	for _, id := range groupIDs {
		g := groupsByID[id]
		sort.Slice(g.parts, func(i, j int) bool { return g.parts[i].seq < g.parts[j].seq })

		resolvedRefTable := g.refTable
		var canonical string
		if qerr := c.conn.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT name FROM %s WHERE type = 'table' AND name = ? COLLATE NOCASE LIMIT 1`, master),
			g.refTable).Scan(&canonical); qerr == nil && canonical != "" {
			resolvedRefTable = canonical
		}

		fromCols := make([]string, 0, len(g.parts))
		toCols := make([]string, 0, len(g.parts))
		missingTo := false
		for _, p := range g.parts {
			fromCols = append(fromCols, p.fromCol)
			if p.toValid {
				toCols = append(toCols, p.toCol)
			} else {
				missingTo = true
			}
		}
		if missingTo {
			pkCols, ok := refPKCache[strings.ToLower(resolvedRefTable)]
			if !ok {
				_, pks, rerr := c.readColumns(ctx, db, resolvedRefTable)
				if rerr == nil {
					pkCols = pks
				}
				refPKCache[strings.ToLower(resolvedRefTable)] = pkCols
			}
			if len(pkCols) == len(fromCols) {
				toCols = append([]string(nil), pkCols...)
			}
		}

		sig := sqliteFKSig(fromCols, resolvedRefTable)
		fkName := ""
		if list := fkNamesBySig[sig]; len(list) > 0 {
			fkName = list[0]
			fkNamesBySig[sig] = list[1:]
		} else {
			baseIdx := id + 1
			for {
				cand := fmt.Sprintf("fk_%s_%d", actualName, baseIdx)
				baseIdx++
				if !usedFKNames[strings.ToLower(cand)] {
					fkName = cand
					usedFKNames[strings.ToLower(cand)] = true
					break
				}
			}
		}

		spec.ForeignKeys = append(spec.ForeignKeys, dto.DesignerForeignKey{
			OriginalName: fkName,
			Name:         fkName,
			Columns:      fromCols,
			RefTable:     resolvedRefTable,
			RefColumns:   toCols,
			OnUpdate:     g.onUpdate,
			OnDelete:     g.onDelete,
		})
	}
	return nil
}

func sqliteFKSig(cols []string, refTable string) string {
	lowerCols := make([]string, len(cols))
	for i, col := range cols {
		lowerCols[i] = strings.ToLower(col)
	}
	return strings.Join(lowerCols, ",") + "->" + strings.ToLower(refTable)
}

func (c *Conn) loadSQLiteDependentViews(ctx context.Context, db, master, targetTable string) ([]dto.DesignerDependentView, error) {
	type rawView struct {
		name      string
		lowerName string
		ddl       string
		refs      map[string]bool
	}
	rows, err := c.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT name, sql
		FROM %s
		WHERE type = 'view'
		  AND sql IS NOT NULL
		ORDER BY name`, master))
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	var allViews []rawView
	for rows.Next() {
		var vName, vSQL string
		if err := rows.Scan(&vName, &vSQL); err != nil {
			_ = rows.Close()
			return nil, classifySQLiteError(err)
		}
		trimmed := strings.TrimSpace(vSQL)
		if trimmed == "" {
			continue
		}
		allViews = append(allViews, rawView{
			name:      vName,
			lowerName: strings.ToLower(vName),
			ddl:       strings.TrimRight(trimmed, ";") + ";",
			refs:      extractSQLiteViewReferencedRelations(trimmed, db),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, classifySQLiteError(err)
	}
	_ = rows.Close()

	if len(allViews) == 0 {
		return nil, nil
	}

	// Fixed-point transitive closure over views referencing targetTable or another dependent view.
	affected := map[string]bool{
		strings.ToLower(targetTable): true,
	}
	depMap := make(map[string]rawView)
	for {
		added := false
		for _, v := range allViews {
			if _, exists := depMap[v.lowerName]; exists {
				continue
			}
			for ref := range v.refs {
				if affected[ref] {
					depMap[v.lowerName] = v
					affected[v.lowerName] = true
					added = true
					break
				}
			}
		}
		if !added {
			break
		}
	}
	if len(depMap) == 0 {
		return nil, nil
	}

	// Topological sort (Kahn's algorithm with deterministic alphabetical tie-breaking):
	// if view B references view A, view A appears before view B (creation order).
	inDegree := make(map[string]int, len(depMap))
	dependents := make(map[string][]string, len(depMap))
	for k := range depMap {
		inDegree[k] = 0
	}
	for k, v := range depMap {
		for ref := range v.refs {
			if ref == k {
				continue
			}
			if _, isDepView := depMap[ref]; isDepView {
				inDegree[k]++
				dependents[ref] = append(dependents[ref], k)
			}
		}
	}

	ready := make([]string, 0, len(depMap))
	for k, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, k)
		}
	}
	sort.Strings(ready)

	ordered := make([]rawView, 0, len(depMap))
	visited := make(map[string]bool, len(depMap))
	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		visited[curr] = true
		ordered = append(ordered, depMap[curr])

		nexts := dependents[curr]
		sort.Strings(nexts)
		inserted := false
		for _, nxt := range nexts {
			inDegree[nxt]--
			if inDegree[nxt] == 0 {
				ready = append(ready, nxt)
				inserted = true
			}
		}
		if inserted {
			sort.Strings(ready)
		}
	}
	if len(ordered) < len(depMap) {
		var remaining []string
		for k := range depMap {
			if !visited[k] {
				remaining = append(remaining, k)
			}
		}
		sort.Strings(remaining)
		for _, k := range remaining {
			ordered = append(ordered, depMap[k])
		}
	}

	// Load every trigger (INSTEAD OF INSERT/UPDATE/DELETE) attached to each dependent view verbatim.
	result := make([]dto.DesignerDependentView, 0, len(ordered))
	for _, v := range ordered {
		dv := dto.DesignerDependentView{
			Name:       v.name,
			Definition: v.ddl,
		}
		tRows, terr := c.conn.QueryContext(ctx, fmt.Sprintf(`
			SELECT name, sql
			FROM %s
			WHERE type = 'trigger'
			  AND tbl_name = ? COLLATE NOCASE
			  AND sql IS NOT NULL
			ORDER BY name`, master), v.name)
		if terr != nil {
			return nil, classifySQLiteError(terr)
		}
		for tRows.Next() {
			var tName, tSQL string
			if scanErr := tRows.Scan(&tName, &tSQL); scanErr != nil {
				_ = tRows.Close()
				return nil, classifySQLiteError(scanErr)
			}
			trimmed := strings.TrimSpace(tSQL)
			if trimmed == "" {
				continue
			}
			timing, event := parseSQLiteTriggerHeader(trimmed)
			dv.InsteadOfTriggers = append(dv.InsteadOfTriggers, dto.DesignerTrigger{
				Name:       tName,
				Timing:     timing,
				Event:      event,
				Definition: strings.TrimRight(trimmed, ";") + ";",
				TargetView: v.name,
			})
		}
		if rerr := tRows.Err(); rerr != nil {
			_ = tRows.Close()
			return nil, classifySQLiteError(rerr)
		}
		_ = tRows.Close()
		result = append(result, dv)
	}
	return result, nil
}

func computeSQLiteDesignFingerprint(spec *dto.TableDesignSpec) string {
	payload := struct {
		Dialect        dto.EngineType              `json:"dialect"`
		Database       string                      `json:"database"`
		Table          string                      `json:"table"`
		WithoutRowID   bool                        `json:"withoutRowId"`
		Strict         bool                        `json:"strict"`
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
		Table:          spec.Table,
		WithoutRowID:   spec.WithoutRowID,
		Strict:         spec.Strict,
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

// --- SQLite Lexer & DDL/View/Trigger Parsers ---

type sqliteTokKind uint8

const (
	sTokIdent sqliteTokKind = iota
	sTokQuotedIdent
	sTokString
	sTokLParen
	sTokRParen
	sTokComma
	sTokDot
	sTokSemi
	sTokOther
)

type sqliteToken struct {
	kind  sqliteTokKind
	text  string // unquoted value for quoted idents; raw text otherwise
	upper string // uppercase text for sTokIdent
	start int
	end   int
}

func (t sqliteToken) isKeyword(kw string) bool {
	return t.kind == sTokIdent && t.upper == kw
}

func (t sqliteToken) isIdent() bool {
	return t.kind == sTokIdent || t.kind == sTokQuotedIdent
}

func tokenizeSQLite(src string) []sqliteToken {
	var toks []sqliteToken
	n := len(src)
	for i := 0; i < n; {
		ch := src[i]
		// Whitespace
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' {
			i++
			continue
		}
		// Line comment --
		if ch == '-' && i+1 < n && src[i+1] == '-' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
		if ch == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		// Single-quoted string literal
		if ch == '\'' {
			start := i
			i++
			for i < n {
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			toks = append(toks, sqliteToken{kind: sTokString, text: src[start:i], start: start, end: i})
			continue
		}
		// Double-quoted or backtick-quoted identifier
		if ch == '"' || ch == '`' {
			start := i
			q := ch
			i++
			var sb strings.Builder
			for i < n {
				if src[i] == q {
					if i+1 < n && src[i+1] == q {
						sb.WriteByte(q)
						i += 2
						continue
					}
					i++
					break
				}
				sb.WriteByte(src[i])
				i++
			}
			toks = append(toks, sqliteToken{kind: sTokQuotedIdent, text: sb.String(), start: start, end: i})
			continue
		}
		// Bracket-quoted identifier [...]
		if ch == '[' {
			start := i
			i++
			innerStart := i
			for i < n && src[i] != ']' {
				i++
			}
			inner := src[innerStart:i]
			if i < n {
				i++
			}
			toks = append(toks, sqliteToken{kind: sTokQuotedIdent, text: inner, start: start, end: i})
			continue
		}
		// Single-char punctuation
		switch ch {
		case '(':
			toks = append(toks, sqliteToken{kind: sTokLParen, text: "(", start: i, end: i + 1})
			i++
			continue
		case ')':
			toks = append(toks, sqliteToken{kind: sTokRParen, text: ")", start: i, end: i + 1})
			i++
			continue
		case ',':
			toks = append(toks, sqliteToken{kind: sTokComma, text: ",", start: i, end: i + 1})
			i++
			continue
		case '.':
			toks = append(toks, sqliteToken{kind: sTokDot, text: ".", start: i, end: i + 1})
			i++
			continue
		case ';':
			toks = append(toks, sqliteToken{kind: sTokSemi, text: ";", start: i, end: i + 1})
			i++
			continue
		}
		// Unquoted identifier or keyword (supports ASCII & UTF-8 non-ASCII identifier bytes)
		if isSQLiteWordStart(ch) {
			start := i
			for i < n && isSQLiteWordPart(src[i]) {
				i++
			}
			word := src[start:i]
			toks = append(toks, sqliteToken{
				kind:  sTokIdent,
				text:  word,
				upper: strings.ToUpper(word),
				start: start,
				end:   i,
			})
			continue
		}
		// Numbers / operators / other punctuation
		start := i
		i++
		toks = append(toks, sqliteToken{kind: sTokOther, text: src[start:i], start: start, end: i})
	}
	return toks
}

func isSQLiteWordStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b >= 0x80
}

func isSQLiteWordPart(b byte) bool {
	return isSQLiteWordStart(b) || (b >= '0' && b <= '9') || b == '$'
}

type parsedSQLiteCheck struct {
	name       string
	expression string
}

type parsedSQLiteFKName struct {
	name     string
	cols     []string
	refTable string
}

type parsedSQLiteTableDDL struct {
	withoutRowID   bool
	strict         bool
	genExprByCol   map[string]string
	collationByCol map[string]string
	autoIncByCol   map[string]bool
	checks         []parsedSQLiteCheck
	fkNames        []parsedSQLiteFKName
}

func parseSQLiteCreateTableDDL(ddl string) parsedSQLiteTableDDL {
	out := parsedSQLiteTableDDL{
		genExprByCol:   make(map[string]string),
		collationByCol: make(map[string]string),
		autoIncByCol:   make(map[string]bool),
	}
	toks := tokenizeSQLite(ddl)
	if len(toks) == 0 {
		return out
	}

	openIdx := -1
	for i, tk := range toks {
		if tk.kind == sTokLParen {
			openIdx = i
			break
		}
	}
	if openIdx < 0 {
		return out
	}
	closeIdx := findMatchingRParen(toks, openIdx)
	if closeIdx < 0 {
		return out
	}

	// Trailing table options after closing ')' (WITHOUT ROWID, STRICT).
	for i := closeIdx + 1; i < len(toks); i++ {
		if toks[i].isKeyword("WITHOUT") && i+1 < len(toks) && toks[i+1].isKeyword("ROWID") {
			out.withoutRowID = true
		}
		if toks[i].isKeyword("STRICT") {
			out.strict = true
		}
	}

	// Split table elements at depth 0 inside (...).
	var elements [][]sqliteToken
	depth := 0
	segStart := openIdx + 1
	for i := openIdx + 1; i < closeIdx; i++ {
		switch toks[i].kind {
		case sTokLParen:
			depth++
		case sTokRParen:
			if depth > 0 {
				depth--
			}
		case sTokComma:
			if depth == 0 {
				if segStart < i {
					elements = append(elements, toks[segStart:i])
				}
				segStart = i + 1
			}
		}
	}
	if segStart < closeIdx {
		elements = append(elements, toks[segStart:closeIdx])
	}

	for _, elem := range elements {
		if len(elem) == 0 {
			continue
		}
		if isSQLiteTableConstraint(elem) {
			parseSQLiteTableConstraintElement(ddl, elem, &out)
		} else {
			parseSQLiteColumnElement(ddl, elem, &out)
		}
	}
	return out
}

func findMatchingRParen(toks []sqliteToken, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind == sTokLParen {
			depth++
		} else if toks[i].kind == sTokRParen {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isSQLiteTableConstraint(elem []sqliteToken) bool {
	if len(elem) == 0 {
		return false
	}
	idx := 0
	if elem[0].isKeyword("CONSTRAINT") {
		if len(elem) < 3 {
			return false
		}
		idx = 2
	}
	if idx >= len(elem) {
		return false
	}
	t := elem[idx]
	return t.isKeyword("PRIMARY") || t.isKeyword("UNIQUE") || t.isKeyword("CHECK") || t.isKeyword("FOREIGN")
}

func parseSQLiteTableConstraintElement(ddl string, elem []sqliteToken, out *parsedSQLiteTableDDL) {
	idx := 0
	constraintName := ""
	if elem[0].isKeyword("CONSTRAINT") && len(elem) >= 3 && elem[1].isIdent() {
		constraintName = elem[1].text
		idx = 2
	}
	if idx >= len(elem) {
		return
	}
	switch {
	case elem[idx].isKeyword("CHECK"):
		if idx+1 < len(elem) && elem[idx+1].kind == sTokLParen {
			closeIdx := findMatchingRParen(elem, idx+1)
			if closeIdx > idx+1 {
				expr := strings.TrimSpace(ddl[elem[idx+1].end:elem[closeIdx].start])
				if expr != "" {
					out.checks = append(out.checks, parsedSQLiteCheck{
						name:       constraintName,
						expression: expr,
					})
				}
			}
		}
	case elem[idx].isKeyword("FOREIGN"):
		// FOREIGN KEY (col1, col2) REFERENCES ref_table ...
		if constraintName == "" {
			return
		}
		j := idx + 1
		if j < len(elem) && elem[j].isKeyword("KEY") {
			j++
		}
		if j >= len(elem) || elem[j].kind != sTokLParen {
			return
		}
		colClose := findMatchingRParen(elem, j)
		if colClose < 0 {
			return
		}
		var cols []string
		for k := j + 1; k < colClose; k++ {
			if elem[k].isIdent() {
				cols = append(cols, elem[k].text)
			}
		}
		j = colClose + 1
		if j+1 < len(elem) && elem[j].isKeyword("REFERENCES") && elem[j+1].isIdent() {
			out.fkNames = append(out.fkNames, parsedSQLiteFKName{
				name:     constraintName,
				cols:     cols,
				refTable: elem[j+1].text,
			})
		}
	}
}

func parseSQLiteColumnElement(ddl string, elem []sqliteToken, out *parsedSQLiteTableDDL) {
	if len(elem) == 0 || !elem[0].isIdent() {
		return
	}
	colName := elem[0].text
	lowerCol := strings.ToLower(colName)

	pendingConstraintName := ""
	depth := 0
	for i := 1; i < len(elem); i++ {
		tk := elem[i]
		if tk.kind == sTokLParen {
			depth++
			continue
		}
		if tk.kind == sTokRParen {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}

		if tk.isKeyword("CONSTRAINT") && i+1 < len(elem) && elem[i+1].isIdent() {
			pendingConstraintName = elem[i+1].text
			i++
			continue
		}
		if tk.isKeyword("AUTOINCREMENT") {
			out.autoIncByCol[lowerCol] = true
			continue
		}
		if tk.isKeyword("COLLATE") && i+1 < len(elem) && elem[i+1].isIdent() {
			out.collationByCol[lowerCol] = elem[i+1].text
			i++
			continue
		}
		if tk.isKeyword("CHECK") && i+1 < len(elem) && elem[i+1].kind == sTokLParen {
			closeIdx := findMatchingRParen(elem, i+1)
			if closeIdx > i+1 {
				expr := strings.TrimSpace(ddl[elem[i+1].end:elem[closeIdx].start])
				if expr != "" {
					out.checks = append(out.checks, parsedSQLiteCheck{
						name:       pendingConstraintName,
						expression: expr,
					})
				}
				pendingConstraintName = ""
				i = closeIdx
				continue
			}
		}
		if tk.isKeyword("REFERENCES") && i+1 < len(elem) && elem[i+1].isIdent() {
			if pendingConstraintName != "" {
				out.fkNames = append(out.fkNames, parsedSQLiteFKName{
					name:     pendingConstraintName,
					cols:     []string{colName},
					refTable: elem[i+1].text,
				})
				pendingConstraintName = ""
			}
			i++
			continue
		}
		if tk.isKeyword("AS") && i+1 < len(elem) && elem[i+1].kind == sTokLParen {
			closeIdx := findMatchingRParen(elem, i+1)
			if closeIdx > i+1 {
				expr := strings.TrimSpace(ddl[elem[i+1].end:elem[closeIdx].start])
				if expr != "" {
					out.genExprByCol[lowerCol] = expr
				}
				pendingConstraintName = ""
				i = closeIdx
				continue
			}
		}
		// Reset pending CONSTRAINT name after non-matching constraint starts.
		if tk.isKeyword("PRIMARY") || tk.isKeyword("NOT") || tk.isKeyword("NULL") ||
			tk.isKeyword("UNIQUE") || tk.isKeyword("DEFAULT") {
			pendingConstraintName = ""
		}
	}
}

func extractSQLiteIndexWhere(createSQL string) string {
	toks := tokenizeSQLite(createSQL)
	onIdx := -1
	for i, tk := range toks {
		if tk.isKeyword("ON") {
			onIdx = i
			break
		}
	}
	if onIdx < 0 {
		return ""
	}
	openIdx := -1
	for i := onIdx + 1; i < len(toks); i++ {
		if toks[i].kind == sTokLParen {
			openIdx = i
			break
		}
	}
	if openIdx < 0 {
		return ""
	}
	closeIdx := findMatchingRParen(toks, openIdx)
	if closeIdx < 0 {
		return ""
	}
	for i := closeIdx + 1; i < len(toks); i++ {
		if toks[i].isKeyword("WHERE") {
			rest := strings.TrimSpace(createSQL[toks[i].end:])
			return strings.TrimSpace(strings.TrimRight(rest, ";"))
		}
	}
	return ""
}

func parseSQLiteTriggerHeader(trigSQL string) (timing, event string) {
	toks := tokenizeSQLite(trigSQL)
	i := 0
	if i < len(toks) && toks[i].isKeyword("CREATE") {
		i++
	}
	if i < len(toks) && (toks[i].isKeyword("TEMP") || toks[i].isKeyword("TEMPORARY")) {
		i++
	}
	if i < len(toks) && toks[i].isKeyword("TRIGGER") {
		i++
	}
	if i+2 < len(toks) && toks[i].isKeyword("IF") && toks[i+1].isKeyword("NOT") && toks[i+2].isKeyword("EXISTS") {
		i += 3
	}
	// Skip trigger name (optionally schema.name).
	if i < len(toks) && toks[i].isIdent() {
		i++
		if i+1 < len(toks) && toks[i].kind == sTokDot && toks[i+1].isIdent() {
			i += 2
		}
	}
	if i < len(toks) {
		switch {
		case toks[i].isKeyword("BEFORE"):
			timing = "BEFORE"
			i++
		case toks[i].isKeyword("AFTER"):
			timing = "AFTER"
			i++
		case toks[i].isKeyword("INSTEAD") && i+1 < len(toks) && toks[i+1].isKeyword("OF"):
			timing = "INSTEAD OF"
			i += 2
		default:
			timing = "BEFORE"
		}
	}
	if i < len(toks) {
		switch {
		case toks[i].isKeyword("INSERT"):
			event = "INSERT"
		case toks[i].isKeyword("UPDATE"):
			event = "UPDATE"
		case toks[i].isKeyword("DELETE"):
			event = "DELETE"
		}
	}
	return timing, event
}

// extractSQLiteViewReferencedRelations returns the set of lowercased table/view names
// in db directly referenced in the SELECT body of a SQLite CREATE VIEW statement.
func extractSQLiteViewReferencedRelations(viewSQL, db string) map[string]bool {
	toks := tokenizeSQLite(viewSQL)
	refs := make(map[string]bool)
	if len(toks) == 0 {
		return refs
	}

	// Find the top-level AS separating the view header from its SELECT query.
	depth := 0
	bodyStart := -1
	for i, tk := range toks {
		if tk.kind == sTokLParen {
			depth++
			continue
		}
		if tk.kind == sTokRParen {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && tk.isKeyword("AS") {
			bodyStart = i + 1
			break
		}
	}
	if bodyStart < 0 || bodyStart >= len(toks) {
		return refs
	}
	body := toks[bodyStart:]

	// First pass: collect CTE names declared via WITH [RECURSIVE] cte_name ... AS (...)
	cteNames := collectSQLiteCTENames(body)

	// Second pass: walk FROM / JOIN clauses tracking paren frames accurately.
	type parenFrame struct {
		isFromClause bool
		expectTable  bool
		isFuncCall   bool
	}
	stack := []parenFrame{{}}
	top := func() *parenFrame { return &stack[len(stack)-1] }

	for i := 0; i < len(body); i++ {
		tk := body[i]
		frame := top()

		if tk.kind == sTokLParen {
			nextIsSubquery := i+1 < len(body) &&
				(body[i+1].isKeyword("SELECT") || body[i+1].isKeyword("WITH") || body[i+1].isKeyword("VALUES"))
			isParenJoin := frame.expectTable && !nextIsSubquery
			if frame.expectTable {
				frame.expectTable = false
			}
			isFunc := false
			if !isParenJoin && !nextIsSubquery && i > 0 && body[i-1].isIdent() && !isNonFuncKeywordBeforeLParen(body[i-1]) {
				isFunc = true
			}
			stack = append(stack, parenFrame{
				isFromClause: isParenJoin,
				expectTable:  isParenJoin,
				isFuncCall:   isFunc,
			})
			continue
		}
		if tk.kind == sTokRParen {
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if frame.isFuncCall {
			continue
		}

		if tk.isKeyword("FROM") {
			frame.isFromClause = true
			frame.expectTable = true
			continue
		}

		if frame.isFromClause {
			if tk.kind == sTokComma {
				frame.expectTable = true
				continue
			}
			if tk.isKeyword("JOIN") {
				frame.expectTable = true
				continue
			}
			if isSQLiteFromClauseTerminator(tk) {
				frame.isFromClause = false
				frame.expectTable = false
				continue
			}
			if frame.expectTable && tk.isIdent() {
				// Parse optional schema.table
				qualSchema := ""
				targetName := tk.text
				nextIdx := i + 1
				if nextIdx+1 < len(body) && body[nextIdx].kind == sTokDot && body[nextIdx+1].isIdent() {
					qualSchema = tk.text
					targetName = body[nextIdx+1].text
					nextIdx += 2
				}
				// Skip table-valued functions like json_each(...) or pragma_table_info(...)
				if nextIdx < len(body) && body[nextIdx].kind == sTokLParen {
					frame.expectTable = false
					i = nextIdx - 1
					continue
				}
				if qualSchema != "" {
					if strings.EqualFold(qualSchema, db) {
						refs[strings.ToLower(targetName)] = true
					}
				} else {
					lowerTarget := strings.ToLower(targetName)
					if !cteNames[lowerTarget] {
						refs[lowerTarget] = true
					}
				}
				frame.expectTable = false
				i = nextIdx - 1
				continue
			}
		}
	}
	return refs
}

func collectSQLiteCTENames(toks []sqliteToken) map[string]bool {
	names := make(map[string]bool)
	for i := 0; i < len(toks); i++ {
		if !toks[i].isKeyword("WITH") {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].isKeyword("RECURSIVE") {
			j++
		}
		for j < len(toks) {
			if !toks[j].isIdent() {
				break
			}
			cteName := strings.ToLower(toks[j].text)
			j++
			// Optional column list: (col1, col2)
			if j < len(toks) && toks[j].kind == sTokLParen {
				closeIdx := findMatchingRParen(toks, j)
				if closeIdx < 0 {
					break
				}
				j = closeIdx + 1
			}
			if j >= len(toks) || !toks[j].isKeyword("AS") {
				break
			}
			j++
			// Optional [NOT] MATERIALIZED
			if j < len(toks) && toks[j].isKeyword("NOT") {
				j++
			}
			if j < len(toks) && toks[j].isKeyword("MATERIALIZED") {
				j++
			}
			if j >= len(toks) || toks[j].kind != sTokLParen {
				break
			}
			closeIdx := findMatchingRParen(toks, j)
			if closeIdx < 0 {
				break
			}
			names[cteName] = true
			j = closeIdx + 1
			if j < len(toks) && toks[j].kind == sTokComma {
				j++
				continue
			}
			break
		}
	}
	return names
}

func isSQLiteFromClauseTerminator(tk sqliteToken) bool {
	if tk.kind == sTokSemi {
		return true
	}
	if tk.kind != sTokIdent {
		return false
	}
	switch tk.upper {
	case "WHERE", "GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT", "UNION", "INTERSECT", "EXCEPT", "VALUES":
		return true
	}
	return false
}

func isNonFuncKeywordBeforeLParen(tk sqliteToken) bool {
	if tk.kind != sTokIdent {
		return false
	}
	switch tk.upper {
	case "SELECT", "FROM", "JOIN", "IN", "EXISTS", "AS", "WHERE", "AND", "OR", "NOT",
		"ON", "USING", "UNION", "INTERSECT", "EXCEPT", "CASE", "WHEN", "THEN", "ELSE",
		"VALUES", "WITH", "OVER", "FILTER", "HAVING", "ORDER", "GROUP", "BY", "LIMIT",
		"OFFSET", "DISTINCT", "ALL", "ANY", "SOME", "BETWEEN", "LIKE", "GLOB", "MATCH",
		"REGEXP", "IS", "COLLATE", "MATERIALIZED":
		return true
	}
	return false
}
