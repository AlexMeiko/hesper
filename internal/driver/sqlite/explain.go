package sqlite

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

var _ driver.QueryExplainer = (*Conn)(nil)

// EQPRow represents one raw row returned by SQLite's "EXPLAIN QUERY PLAN <stmt>".
type EQPRow struct {
	ID      int
	Parent  int
	NotUsed int
	Detail  string
}

// ExplainQuery executes a strictly plan-only "EXPLAIN QUERY PLAN" query on SQLite
// and builds a normalized hierarchical dto.ExplainNode tree from (id, parent, notused, detail) rows.
func (c *Conn) ExplainQuery(ctx context.Context, _ string, querySQL string) (*dto.ExplainResult, error) {
	stmtSQL, appErr := validateSQLiteExplainQuery(querySQL)
	if appErr != nil {
		return nil, appErr
	}

	startedAt := time.Now()
	qCtx, qCancel := context.WithCancel(ctx)
	seq := c.setActiveCancel(qCancel)
	defer func() {
		c.clearActiveCancel(seq)
		qCancel()
	}()

	rows, err := c.conn.QueryContext(qCtx, "EXPLAIN QUERY PLAN\n"+stmtSQL)
	if err != nil {
		return nil, classifySQLiteError(err)
	}
	defer rows.Close()

	var eqpRows []EQPRow
	for rows.Next() {
		var r EQPRow
		if err := rows.Scan(&r.ID, &r.Parent, &r.NotUsed, &r.Detail); err != nil {
			return nil, classifySQLiteError(err)
		}
		eqpRows = append(eqpRows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, classifySQLiteError(err)
	}

	res, err := ParseExplainQueryPlan(stmtSQL, eqpRows)
	if err != nil {
		return nil, err
	}
	res.DurationMs = time.Since(startedAt).Milliseconds()
	return res, nil
}

func validateSQLiteExplainQuery(rawSQL string) (string, *dto.AppError) {
	return driver.ValidateExplainSingleSQL(rawSQL, sqlsplit.DialectSQLite)
}

// ParseExplainQueryPlan builds a normalized ExplainResult tree from SQLite EXPLAIN QUERY PLAN rows.
func ParseExplainQueryPlan(querySQL string, rows []EQPRow) (*dto.ExplainResult, error) {
	if len(rows) == 0 {
		return nil, dto.NewAppError(dto.ErrInternal, "SQLite EXPLAIN QUERY PLAN 未返回任何计划节点", "")
	}

	// Build parent -> child index map while preserving original row order.
	idToIdx := make(map[int]int, len(rows))
	for i, r := range rows {
		idToIdx[r.ID] = i
	}
	childrenByIdx := make([][]int, len(rows))
	var rootIndices []int
	for i, r := range rows {
		if r.Parent == 0 {
			rootIndices = append(rootIndices, i)
			continue
		}
		if pIdx, ok := idToIdx[r.Parent]; ok && pIdx != i {
			childrenByIdx[pIdx] = append(childrenByIdx[pIdx], i)
		} else {
			rootIndices = append(rootIndices, i)
		}
	}

	// Mark reachable nodes from rootIndices and promote any unvisited cycle nodes as fallback roots
	// so cyclic Parent references never produce empty rootIndices or drop rows.
	reachable := make([]bool, len(rows))
	var markReachable func(idx int)
	markReachable = func(idx int) {
		if reachable[idx] {
			return
		}
		reachable[idx] = true
		for _, k := range childrenByIdx[idx] {
			markReachable(k)
		}
	}
	for _, rIdx := range rootIndices {
		markReachable(rIdx)
	}
	for i := range rows {
		if !reachable[i] {
			rootIndices = append(rootIndices, i)
			markReachable(i)
		}
	}

	built := make([]bool, len(rows))
	var buildNode func(idx int) dto.ExplainNode
	buildNode = func(idx int) dto.ExplainNode {
		built[idx] = true
		r := rows[idx]
		node := parseSQLiteDetail(r)
		if kidIdxs := childrenByIdx[idx]; len(kidIdxs) > 0 {
			node.Children = make([]dto.ExplainNode, 0, len(kidIdxs))
			for _, k := range kidIdxs {
				if built[k] {
					continue
				}
				node.Children = append(node.Children, buildNode(k))
			}
		}
		return node
	}

	var root dto.ExplainNode
	if len(rootIndices) == 1 {
		root = buildNode(rootIndices[0])
	} else {
		kids := make([]dto.ExplainNode, 0, len(rootIndices))
		for _, idx := range rootIndices {
			kids = append(kids, buildNode(idx))
		}
		root = dto.ExplainNode{
			ID:       "n0",
			NodeType: "Query Plan",
			Children: kids,
		}
	}

	rawPlan := formatSQLiteRawPlan(rows, childrenByIdx, rootIndices)
	warnings := collectSQLiteExplainWarnings(&root)
	nodeCount := countSQLiteExplainNodes(&root)
	summary := buildSQLiteExplainSummary(nodeCount, len(warnings))

	return &dto.ExplainResult{
		Engine:   dto.EngineSQLite,
		SQL:      querySQL,
		Summary:  summary,
		Root:     root,
		RawPlan:  rawPlan,
		Warnings: warnings,
	}, nil
}

var (
	reSQLiteScanOrSearch = regexp.MustCompile(`(?i)^(SCAN|SEARCH)\s+(?:TABLE\s+)?(.+)$`)
	reSQLiteConstantRows = regexp.MustCompile(`(?i)^(?:\d+\s+)?CONSTANT\s+ROWS?$`)
	reSQLiteValuesClause = regexp.MustCompile(`(?i)^\d+-ROW\s+VALUES\s+CLAUSE$`)
	reSQLiteLeftJoin     = regexp.MustCompile(`(?i)^(.*?)\s+LEFT-JOIN$`)
	reSQLiteVirtualTable = regexp.MustCompile(`(?i)^(.*?)\s+VIRTUAL\s+TABLE\s+INDEX\s+((?:[0-9]+|0x[0-9a-fA-F]+):.*)$`)
	reSQLiteUsingIdx     = regexp.MustCompile(`(?i)^(.*?)\s+USING\s+(.+)$`)
	reSQLiteAlias        = regexp.MustCompile(`(?i)^(.+?)\s+AS\s+([^\s(]+)$`)
	reSQLiteTrailingCond = regexp.MustCompile(`^(.*?)\s*\((.+)\)\s*$`)
	reSQLiteMaterialize  = regexp.MustCompile(`(?i)^(MATERIALIZE|CO-ROUTINE)\s+(.+)$`)
)

func parseSQLiteDetail(row EQPRow) dto.ExplainNode {
	detail := strings.TrimSpace(row.Detail)
	upper := strings.ToUpper(detail)
	node := dto.ExplainNode{
		ID: fmt.Sprintf("n%d", row.ID),
	}

	// 1. USE TEMP B-TREE FOR ...
	if strings.HasPrefix(upper, "USE TEMP B-TREE") {
		node.NodeType = "Temp B-Tree"
		node.AccessType = "TEMP B-TREE"
		node.Extra = append(node.Extra, detail)
		node.Warnings = append(node.Warnings, "临时排序/分组 (USE TEMP B-TREE)")
		return node
	}

	// 2. COMPOUND QUERY / LEFT-MOST SUBQUERY / UNION / INTERSECT / EXCEPT
	if upper == "COMPOUND QUERY" || strings.HasPrefix(upper, "COMPOUND ") {
		node.NodeType = "Compound Query"
		node.Extra = append(node.Extra, detail)
		return node
	}
	if strings.HasPrefix(upper, "LEFT-MOST SUBQUERY") {
		node.NodeType = "Left-Most Subquery"
		node.Extra = append(node.Extra, detail)
		return node
	}
	if strings.HasPrefix(upper, "UNION") || strings.HasPrefix(upper, "INTERSECT") || strings.HasPrefix(upper, "EXCEPT") {
		node.NodeType = detail
		if strings.Contains(upper, "TEMP B-TREE") {
			node.AccessType = "TEMP B-TREE"
			node.Warnings = append(node.Warnings, "临时排序/分组 (USE TEMP B-TREE)")
		}
		return node
	}

	// 3. Subquery markers: CORRELATED SCALAR SUBQUERY / SCALAR SUBQUERY / LIST SUBQUERY / CORRELATED LIST SUBQUERY
	if strings.Contains(upper, "SUBQUERY") && !strings.HasPrefix(upper, "SCAN ") && !strings.HasPrefix(upper, "SEARCH ") {
		switch {
		case strings.HasPrefix(upper, "CORRELATED SCALAR SUBQUERY"):
			node.NodeType = "Correlated Scalar Subquery"
		case strings.HasPrefix(upper, "SCALAR SUBQUERY"):
			node.NodeType = "Scalar Subquery"
		case strings.HasPrefix(upper, "CORRELATED LIST SUBQUERY"):
			node.NodeType = "Correlated List Subquery"
		case strings.HasPrefix(upper, "LIST SUBQUERY"):
			node.NodeType = "List Subquery"
		default:
			node.NodeType = detail
		}
		node.Extra = append(node.Extra, detail)
		return node
	}

	// 4. MATERIALIZE / CO-ROUTINE
	if m := reSQLiteMaterialize.FindStringSubmatch(detail); len(m) == 3 {
		if strings.EqualFold(m[1], "MATERIALIZE") {
			node.NodeType = "Materialize"
		} else {
			node.NodeType = "Co-Routine"
		}
		node.Relation = strings.TrimSpace(m[2])
		node.Extra = append(node.Extra, detail)
		return node
	}

	// 5. SCAN / SEARCH
	if m := reSQLiteScanOrSearch.FindStringSubmatch(detail); len(m) == 3 {
		verb := strings.ToUpper(m[1])
		rest := strings.TrimSpace(m[2])

		if verb == "SCAN" && reSQLiteConstantRows.MatchString(rest) {
			node.NodeType = "Constant Row"
			if strings.HasSuffix(strings.ToUpper(rest), "ROWS") {
				node.NodeType = "Constant Rows"
			}
			node.AccessType = "CONSTANT"
			node.Extra = append(node.Extra, detail)
			return node
		}
		if verb == "SCAN" && reSQLiteValuesClause.MatchString(rest) {
			node.NodeType = "Values Scan"
			node.AccessType = "CONSTANT"
			node.Extra = append(node.Extra, detail)
			return node
		}

		// Strip trailing LEFT-JOIN marker before parsing conditions/virtual-table/aliases
		// while preserving LEFT-JOIN in Extra and leaving RawPlan unchanged.
		isLeftJoin := false
		if lm := reSQLiteLeftJoin.FindStringSubmatch(rest); len(lm) == 2 {
			rest = strings.TrimSpace(lm[1])
			isLeftJoin = true
		}

		// Recognize SQLite virtual-table access (e.g. "SCAN docs VIRTUAL TABLE INDEX 0:M1") without full-table-scan warning.
		if vm := reSQLiteVirtualTable.FindStringSubmatch(rest); len(vm) == 3 {
			relation, alias := splitSQLiteTargetAlias(vm[1])
			strategy := strings.TrimSpace(vm[2])
			node.NodeType = "Virtual Table Scan"
			node.Relation = relation
			node.Alias = alias
			node.AccessType = "VIRTUAL TABLE"
			if strategy != "" {
				node.IndexName = "VIRTUAL TABLE INDEX " + strategy
			} else {
				node.IndexName = "VIRTUAL TABLE INDEX"
			}
			if isLeftJoin {
				node.Extra = append(node.Extra, "LEFT-JOIN")
			}
			node.Extra = append(node.Extra, detail)
			return node
		}

		// Extract optional trailing "(expr)" filter/search condition.
		cond := ""
		if cm := reSQLiteTrailingCond.FindStringSubmatch(rest); len(cm) == 3 {
			// Ensure we only strip parenthesized condition when it appears at the end.
			rest = strings.TrimSpace(cm[1])
			cond = strings.TrimSpace(cm[2])
		}
		if cond != "" {
			node.Filter = cond
		}

		targetPart := rest
		usingPart := ""
		if um := reSQLiteUsingIdx.FindStringSubmatch(rest); len(um) == 3 {
			targetPart = strings.TrimSpace(um[1])
			usingPart = strings.TrimSpace(um[2])
		}

		relation, alias := splitSQLiteTargetAlias(targetPart)
		node.Relation = relation
		node.Alias = alias

		if usingPart != "" {
			idxName, covering, automatic, isPK := parseSQLiteUsingClause(usingPart)
			node.IndexName = idxName
			if verb == "SEARCH" {
				if covering {
					node.NodeType = "Covering Index Search"
					node.AccessType = "SEARCH (COVERING INDEX)"
					node.Extra = append(node.Extra, "Covering Index")
				} else if isPK {
					node.NodeType = "Primary Key Search"
					node.AccessType = "SEARCH (PK)"
				} else {
					node.NodeType = "Index Search"
					node.AccessType = "SEARCH"
				}
			} else {
				if covering {
					node.NodeType = "Covering Index Scan"
					node.AccessType = "SCAN (COVERING INDEX)"
					node.Extra = append(node.Extra, "Covering Index")
				} else if isPK {
					node.NodeType = "Primary Key Scan"
					node.AccessType = "SCAN (PK)"
				} else {
					node.NodeType = "Index Scan"
					node.AccessType = "SCAN (INDEX)"
				}
			}
			if automatic {
				node.Extra = append(node.Extra, "Automatic Transient Index")
			}
		} else if verb == "SCAN" {
			if strings.HasPrefix(strings.ToUpper(relation), "SUBQUERY ") {
				node.NodeType = "Subquery Scan"
				node.AccessType = "SCAN SUBQUERY"
			} else {
				node.NodeType = "Table Scan"
				node.AccessType = "SCAN"
				node.Warnings = append(node.Warnings, "全表扫描 (SCAN)")
			}
		} else {
			node.NodeType = "Search"
			node.AccessType = "SEARCH"
		}

		if isLeftJoin {
			node.Extra = append(node.Extra, "LEFT-JOIN")
		}
		node.Extra = append(node.Extra, detail)
		return node
	}

	// Fallback for any other SQLite EQP step (e.g. BLOOM FILTER ON ..., MULTI-INDEX OR, MERGE)
	node.NodeType = detail
	if strings.Contains(upper, "TEMP B-TREE") {
		node.Warnings = append(node.Warnings, "临时排序/分组 (USE TEMP B-TREE)")
	}
	return node
}

func splitSQLiteTargetAlias(s string) (relation, alias string) {
	trimmed := strings.TrimSpace(s)
	if m := reSQLiteAlias.FindStringSubmatch(trimmed); len(m) == 3 {
		return strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	}
	return trimmed, ""
}

func parseSQLiteUsingClause(usingPart string) (indexName string, covering bool, automatic bool, isPK bool) {
	u := strings.TrimSpace(usingPart)
	upper := strings.ToUpper(u)

	switch {
	case strings.HasPrefix(upper, "INTEGER PRIMARY KEY"):
		return "INTEGER PRIMARY KEY", false, false, true
	case strings.HasPrefix(upper, "PRIMARY KEY"):
		return "PRIMARY KEY", false, false, true
	case strings.HasPrefix(upper, "COVERING INDEX "):
		return strings.TrimSpace(u[len("COVERING INDEX "):]), true, false, false
	case strings.HasPrefix(upper, "INDEX "):
		return strings.TrimSpace(u[len("INDEX "):]), false, false, false
	case strings.HasPrefix(upper, "AUTOMATIC "):
		return u, strings.Contains(upper, "COVERING"), true, false
	default:
		return u, strings.Contains(upper, "COVERING"), strings.Contains(upper, "AUTOMATIC"), false
	}
}

func formatSQLiteRawPlan(rows []EQPRow, childrenByIdx [][]int, rootIndices []int) string {
	var lines []string
	visited := make([]bool, len(rows))
	var walk func(idx, depth int)
	walk = func(idx, depth int) {
		if visited[idx] {
			return
		}
		visited[idx] = true
		r := rows[idx]
		indent := strings.Repeat("  ", depth)
		lines = append(lines, fmt.Sprintf("%sid=%d parent=%d | %s", indent, r.ID, r.Parent, r.Detail))
		for _, k := range childrenByIdx[idx] {
			walk(k, depth+1)
		}
	}
	for _, rIdx := range rootIndices {
		walk(rIdx, 0)
	}
	return strings.Join(lines, "\n")
}

func collectSQLiteExplainWarnings(root *dto.ExplainNode) []string {
	var out []string
	seen := make(map[string]struct{})
	var walk func(n *dto.ExplainNode)
	walk = func(n *dto.ExplainNode) {
		if n == nil {
			return
		}
		for _, w := range n.Warnings {
			msg := w
			if n.Relation != "" {
				msg = fmt.Sprintf("%s: %s", n.Relation, w)
			}
			if _, ok := seen[msg]; !ok {
				seen[msg] = struct{}{}
				out = append(out, msg)
			}
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(root)
	return out
}

func countSQLiteExplainNodes(root *dto.ExplainNode) int {
	if root == nil {
		return 0
	}
	total := 1
	for i := range root.Children {
		total += countSQLiteExplainNodes(&root.Children[i])
	}
	return total
}

func buildSQLiteExplainSummary(nodeCount, warnCount int) string {
	parts := []string{"SQLite 执行计划", fmt.Sprintf("%d 个节点", nodeCount)}
	if warnCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 项性能提醒", warnCount))
	}
	return strings.Join(parts, " · ")
}
