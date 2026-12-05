package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

var _ driver.QueryExplainer = (*Conn)(nil)

const mysqlExplainRollbackTimeout = 5 * time.Second

// ExplainQuery executes a strictly plan-only "EXPLAIN FORMAT=JSON" query on MySQL 8.4 or MariaDB 11.4
// inside a database-enforced READ ONLY transaction that is always rolled back, ensuring optimization
// (e.g. stored functions in derived tables or constant folding) cannot perform table writes and never
// leaves a dirty transaction on a pooled Track A connection.
func (c *Conn) ExplainQuery(ctx context.Context, _ string, querySQL string) (result *dto.ExplainResult, retErr error) {
	stmtSQL, appErr := validateMySQLExplainQuery(querySQL)
	if appErr != nil {
		return nil, appErr
	}

	startedAt := time.Now()
	if _, err := c.conn.ExecContext(ctx, "START TRANSACTION READ ONLY"); err != nil {
		return nil, classifyMySQLError(err, false)
	}
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.Background(), mysqlExplainRollbackTimeout)
		defer cancel()
		if _, rbErr := c.conn.ExecContext(rbCtx, "ROLLBACK AND NO CHAIN NO RELEASE"); rbErr != nil {
			_ = c.Close()
			if retErr == nil {
				retErr = &dto.AppError{
					Code:    dto.ErrSessionLost,
					Message: "MySQL EXPLAIN 只读事务回滚失败",
					Detail:  rbErr.Error(),
					Session: dto.SessionLost,
				}
			}
		}
	}()

	rows, err := c.conn.QueryContext(ctx, "EXPLAIN FORMAT=JSON\n"+stmtSQL)
	if err != nil {
		return nil, classifyMySQLError(err, false)
	}
	var rawPlan sql.NullString
	hasRow := rows.Next()
	var scanErr error
	if hasRow {
		scanErr = rows.Scan(&rawPlan)
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()

	if scanErr != nil {
		return nil, classifyMySQLError(scanErr, false)
	}
	if rowsErr != nil {
		return nil, classifyMySQLError(rowsErr, false)
	}
	if closeErr != nil {
		return nil, classifyMySQLError(closeErr, false)
	}
	if !hasRow {
		return nil, dto.NewAppError(dto.ErrInternal, "MySQL EXPLAIN FORMAT=JSON 未返回执行计划内容", "")
	}

	res, err := ParseExplainJSON(c.detectedType, stmtSQL, rawPlan.String)
	if err != nil {
		return nil, err
	}
	res.DurationMs = time.Since(startedAt).Milliseconds()
	return res, nil
}

func validateMySQLExplainQuery(rawSQL string) (string, *dto.AppError) {
	return driver.ValidateExplainSingleSQL(rawSQL, sqlsplit.DialectMySQL)
}

// ParseExplainJSON parses a MySQL 8.4 (both explain_json_format_version=1 and version=2) or
// MariaDB 11.4 EXPLAIN FORMAT=JSON payload into a normalized ExplainResult.
func ParseExplainJSON(engine dto.EngineType, querySQL, rawJSON string) (*dto.ExplainResult, error) {
	if engine == "" {
		engine = dto.EngineMySQL
	}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return nil, dto.NewAppError(dto.ErrInternal, "EXPLAIN JSON 输出为空", "")
	}

	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, dto.NewAppError(dto.ErrInternal, "解析 MySQL/MariaDB EXPLAIN JSON 失败", err.Error())
	}
	if doc == nil {
		return nil, dto.NewAppError(dto.ErrInternal, "MySQL/MariaDB EXPLAIN JSON 内容为空 (null)", "")
	}

	pretty := trimmed
	var buf bytes.Buffer
	if json.Indent(&buf, []byte(trimmed), "", "  ") == nil {
		pretty = buf.String()
	}

	p := &mysqlPlanParser{}
	var root dto.ExplainNode
	if qb, ok := asObject(doc["query_block"]); ok {
		root = p.parseQueryBlock(qb)
	} else if _, hasOp := doc["operation"].(string); hasOp {
		root = p.parseV2Node(doc)
	} else {
		root = dto.ExplainNode{
			ID:       p.nextID(),
			NodeType: "Query Plan",
		}
		root.Children = append(root.Children, p.parseChildrenFromMap(doc)...)
	}

	warnings := collectExplainWarnings(&root)
	nodeCount := countExplainNodes(&root)
	summary := buildMySQLExplainSummary(engine, nodeCount, root.TotalCost, len(warnings))

	return &dto.ExplainResult{
		Engine:   engine,
		SQL:      querySQL,
		Summary:  summary,
		Root:     root,
		RawPlan:  pretty,
		Warnings: warnings,
	}, nil
}

type mysqlPlanParser struct {
	seq int
}

func (p *mysqlPlanParser) nextID() string {
	p.seq++
	return fmt.Sprintf("n%d", p.seq)
}

// parseV2Node parses one node of MySQL 8.4 explain_json_format_version = 2 iterator-based JSON.
func (p *mysqlPlanParser) parseV2Node(m map[string]any) dto.ExplainNode {
	op := parseJSONString(m["operation"])
	accessType := parseJSONString(m["access_type"])
	indexAccessType := parseJSONString(m["index_access_type"])
	lowerAccess := strings.ToLower(accessType)
	lowerOp := strings.ToLower(op)

	node := dto.ExplainNode{
		ID:         p.nextID(),
		NodeType:   mysqlV2NodeType(op, accessType, indexAccessType),
		Relation:   parseJSONString(m["table_name"]),
		Alias:      parseJSONString(m["alias"]),
		IndexName:  parseJSONString(m["index_name"]),
		AccessType: accessType,
	}

	if v, ok := parseJSONFloat64(m["estimated_first_row_cost"]); ok {
		node.StartupCost = floatPtr(v)
	}
	if v, ok := parseJSONFloat64(m["estimated_total_cost"]); ok {
		node.TotalCost = floatPtr(v)
	}
	if v, ok := parseJSONInt64(m["estimated_rows"]); ok {
		node.PlanRows = int64Ptr(v)
	}

	// Filter & join conditions
	cond := parseJSONString(m["condition"])
	lookupCond := parseJSONString(m["lookup_condition"])
	hashConds := parseJSONStringSlice(m["hash_condition"])
	if len(hashConds) == 0 {
		if hc := parseJSONString(m["hash_condition"]); hc != "" {
			hashConds = []string{hc}
		}
	}
	joinCond := parseJSONString(m["join_condition"])

	var joinParts []string
	joinParts = append(joinParts, hashConds...)
	if joinCond != "" {
		joinParts = append(joinParts, joinCond)
	}
	if len(joinParts) > 0 {
		node.JoinCondition = strings.Join(joinParts, " AND ")
	}
	if cond != "" {
		if node.JoinCondition == "" && (strings.Contains(lowerAccess, "join") || strings.Contains(lowerOp, "join")) {
			node.JoinCondition = cond
		} else {
			node.Filter = cond
		}
	} else if lookupCond != "" {
		node.Filter = lookupCond
	} else if ranges := parseJSONStringSlice(m["ranges"]); len(ranges) > 0 {
		node.Filter = strings.Join(ranges, ", ")
	}

	// Extra metadata
	if op != "" && !strings.EqualFold(op, node.NodeType) {
		node.Extra = append(node.Extra, op)
	}
	if indexAccessType != "" {
		node.Extra = append(node.Extra, "index_access_type: "+indexAccessType)
	}
	if schemaName := parseJSONString(m["schema_name"]); schemaName != "" {
		node.Extra = append(node.Extra, "schema: "+schemaName)
	}
	if jt := parseJSONString(m["join_type"]); jt != "" {
		node.Extra = append(node.Extra, "join_type: "+jt)
	}
	if parseJSONBool(m["covering"]) {
		node.Extra = append(node.Extra, "Using index (covering)")
	}
	if sf := parseJSONStringSlice(m["sort_fields"]); len(sf) > 0 {
		node.Extra = append(node.Extra, "sort: "+strings.Join(sf, ", "))
	}
	if gf := parseJSONStringSlice(m["group_by_fields"]); len(gf) > 0 {
		node.Extra = append(node.Extra, "group: "+strings.Join(gf, ", "))
	}
	if fns := parseJSONStringSlice(m["functions"]); len(fns) > 0 {
		node.Extra = append(node.Extra, "functions: "+strings.Join(fns, ", "))
	}

	// Warnings
	if lowerAccess == "table" || lowerAccess == "all" || strings.HasPrefix(lowerOp, "table scan") {
		node.Warnings = appendUnique(node.Warnings, "全表扫描 (ALL)")
	}
	if parseJSONBool(m["using_filesort"]) || lowerAccess == "sort" || strings.HasPrefix(lowerOp, "sort:") || strings.HasPrefix(lowerOp, "sort ") {
		node.Extra = appendUnique(node.Extra, "Using filesort")
		node.Warnings = appendUnique(node.Warnings, "Using filesort")
	}
	if parseJSONBool(m["using_temporary_table"]) || parseJSONBool(m["temp_table"]) ||
		strings.Contains(lowerAccess, "temp_table") || strings.Contains(lowerOp, "temporary table") {
		node.Extra = appendUnique(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}

	if inputs, ok := asSlice(m["inputs"]); ok {
		for _, item := range inputs {
			if childObj, ok := asObject(item); ok {
				node.Children = append(node.Children, p.parseV2Node(childObj))
			}
		}
	}
	if selectInputs, ok := asSlice(m["inputs_from_select_list"]); ok {
		for _, item := range selectInputs {
			if childObj, ok := asObject(item); ok {
				node.Children = append(node.Children, p.parseV2Node(childObj))
			}
		}
	}
	return node
}

func mysqlV2NodeType(op, accessType, indexAccessType string) string {
	lowerAccess := strings.ToLower(strings.TrimSpace(accessType))
	lowerIdxAccess := strings.ToLower(strings.TrimSpace(indexAccessType))
	lowerOp := strings.ToLower(strings.TrimSpace(op))

	switch {
	case lowerAccess == "table" || strings.HasPrefix(lowerOp, "table scan"):
		return "Table Scan"
	case lowerAccess == "sort" || strings.HasPrefix(lowerOp, "sort:") || strings.HasPrefix(lowerOp, "sort "):
		return "Sort"
	case lowerAccess == "filter" || strings.HasPrefix(lowerOp, "filter:"):
		return "Filter"
	case lowerAccess == "index" && lowerIdxAccess == "multi_range_read":
		return "Multi-Range Index Lookup"
	case lowerAccess == "index" && lowerIdxAccess == "single_row":
		return "Unique Index Lookup"
	case strings.HasPrefix(lowerOp, "covering index scan"):
		return "Covering Index Scan"
	case strings.HasPrefix(lowerOp, "covering index lookup"):
		return "Covering Index Lookup"
	case strings.HasPrefix(lowerOp, "covering index range scan"):
		return "Covering Index Range Scan"
	case lowerAccess == "index" && (lowerIdxAccess == "ref" || lowerIdxAccess == "ref_or_null"):
		return "Index Lookup"
	case lowerAccess == "index" && lowerIdxAccess == "range":
		return "Index Range Scan"
	case strings.HasPrefix(lowerOp, "single-row index lookup") || lowerAccess == "eq_ref":
		return "Unique Index Lookup"
	case strings.HasPrefix(lowerOp, "index lookup") || lowerAccess == "ref":
		return "Index Lookup"
	case strings.HasPrefix(lowerOp, "index range scan") || lowerAccess == "range":
		return "Index Range Scan"
	case strings.HasPrefix(lowerOp, "index scan") || lowerAccess == "index":
		return "Full Index Scan"
	case lowerAccess == "const" || lowerAccess == "system":
		return "Const Lookup"
	case strings.Contains(lowerOp, "hash join") || lowerAccess == "hash_join":
		return "Hash Join"
	case strings.Contains(lowerOp, "nested loop"):
		return "Nested Loop"
	case strings.HasPrefix(lowerOp, "temporary table"):
		return "Temporary Table"
	case strings.HasPrefix(lowerOp, "materialize"):
		return "Materialize"
	case strings.HasPrefix(lowerOp, "aggregate"):
		return "Aggregate"
	case strings.HasPrefix(lowerOp, "limit"):
		return "Limit"
	case op != "":
		if idx := strings.IndexByte(op, ':'); idx > 0 {
			return strings.TrimSpace(op[:idx])
		}
		return op
	case accessType != "":
		return accessType
	default:
		return "Plan Node"
	}
}

func (p *mysqlPlanParser) parseQueryBlock(m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Query Block",
	}
	if sid, ok := parseJSONInt64(m["select_id"]); ok {
		node.NodeType = fmt.Sprintf("Query Block #%d", sid)
	}
	if ci, ok := asObject(m["cost_info"]); ok {
		if c, ok := parseJSONFloat64(ci["query_cost"]); ok {
			node.TotalCost = floatPtr(c)
		}
	}
	if node.TotalCost == nil {
		if c, ok := parseJSONFloat64(m["cost"]); ok {
			node.TotalCost = floatPtr(c)
		}
	}
	if msg := parseJSONString(m["message"]); msg != "" {
		node.Extra = append(node.Extra, msg)
	}
	if parseJSONBool(m["using_temporary_table"]) {
		node.Extra = append(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}
	if parseJSONBool(m["using_filesort"]) {
		node.Extra = append(node.Extra, "Using filesort")
		node.Warnings = appendUnique(node.Warnings, "Using filesort")
	}

	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseChildrenFromMap(m map[string]any) []dto.ExplainNode {
	var children []dto.ExplainNode

	if op, ok := asObject(m["ordering_operation"]); ok {
		children = append(children, p.parseOperation("Ordering", op))
	}
	if op, ok := asObject(m["grouping_operation"]); ok {
		children = append(children, p.parseOperation("Grouping", op))
	}
	if op, ok := asObject(m["duplicates_removal"]); ok {
		children = append(children, p.parseOperation("Duplicates Removal", op))
	}
	if op, ok := asObject(m["windowing"]); ok {
		children = append(children, p.parseOperation("Windowing", op))
	}
	if op, ok := asObject(m["buffer_result"]); ok {
		children = append(children, p.parseOperation("Buffer Result", op))
	}
	if rsf, ok := asObject(m["read_sorted_file"]); ok {
		children = append(children, p.parseReadSortedFile(rsf))
	}
	if fs, ok := asObject(m["filesort"]); ok {
		children = append(children, p.parseFilesort(fs))
	}
	if tt, ok := asObject(m["temporary_table"]); ok {
		children = append(children, p.parseTemporaryTable(tt))
	}
	if bnl, ok := asObject(m["block-nl-join"]); ok {
		children = append(children, p.parseBlockNLJoin(bnl))
	}
	if nl, ok := asSlice(m["nested_loop"]); ok {
		children = append(children, p.parseNestedLoop(nl))
	}
	if tbl, ok := asObject(m["table"]); ok {
		children = append(children, p.parseTable(tbl))
	}
	if ec, ok := asObject(m["expression_cache"]); ok {
		children = append(children, p.parseExpressionCache(ec))
	}
	if ur, ok := asObject(m["union_result"]); ok {
		children = append(children, p.parseSetOperationResult("Union Result", ur))
	}
	if ir, ok := asObject(m["intersect_result"]); ok {
		children = append(children, p.parseSetOperationResult("Intersect Result", ir))
	}
	if er, ok := asObject(m["except_result"]); ok {
		children = append(children, p.parseSetOperationResult("Except Result", er))
	}
	if specs, ok := asSlice(m["query_specifications"]); ok {
		for _, item := range specs {
			if specObj, ok := asObject(item); ok {
				children = append(children, p.parseSubqueryWrapper("Set Branch", specObj))
			}
		}
	}
	if mat, ok := asObject(m["materialized_from_subquery"]); ok {
		children = append(children, p.parseMaterialized(mat))
	}
	if mat, ok := asObject(m["materialized"]); ok {
		children = append(children, p.parseMaterialized(mat))
	}
	for _, subKey := range []string{"attached_subqueries", "optimized_away_subqueries", "having_subqueries", "select_list_subqueries", "subqueries"} {
		if subs, ok := asSlice(m[subKey]); ok {
			for _, item := range subs {
				if subObj, ok := asObject(item); ok {
					children = append(children, p.parseSubqueryWrapper("Subquery", subObj))
				}
			}
		}
	}
	return children
}

func (p *mysqlPlanParser) parseExpressionCache(m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Expression Cache",
	}
	if st := parseJSONString(m["state"]); st != "" {
		node.Extra = append(node.Extra, "state: "+st)
	}
	if c, ok := parseJSONFloat64(m["cost"]); ok {
		node.TotalCost = floatPtr(c)
	}
	if qb, ok := asObject(m["query_block"]); ok {
		node.Children = append(node.Children, p.parseQueryBlock(qb))
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseOperation(nodeType string, m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: nodeType,
	}
	if ci, ok := asObject(m["cost_info"]); ok {
		if c, ok := parseJSONFloat64(ci["sort_cost"]); ok {
			node.TotalCost = floatPtr(c)
		} else if c, ok := parseJSONFloat64(ci["query_cost"]); ok {
			node.TotalCost = floatPtr(c)
		}
	}
	if node.TotalCost == nil {
		if c, ok := parseJSONFloat64(m["cost"]); ok {
			node.TotalCost = floatPtr(c)
		}
	}
	if parseJSONBool(m["using_temporary_table"]) {
		node.Extra = append(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}
	if parseJSONBool(m["using_filesort"]) {
		node.Extra = append(node.Extra, "Using filesort")
		node.Warnings = appendUnique(node.Warnings, "Using filesort")
	}
	if sk := parseJSONString(m["sort_key"]); sk != "" {
		node.Extra = append(node.Extra, "sort_key: "+sk)
	}
	if cond := parseJSONString(m["attached_condition"]); cond != "" {
		node.Filter = cond
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseReadSortedFile(m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Read Sorted File",
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseFilesort(m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Filesort",
		Extra:    []string{"Using filesort"},
		Warnings: []string{"Using filesort"},
	}
	if sk := parseJSONString(m["sort_key"]); sk != "" {
		node.Extra = append(node.Extra, "sort_key: "+sk)
	}
	if parseJSONBool(m["using_temporary_table"]) {
		node.Extra = append(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}
	if c, ok := parseJSONFloat64(m["cost"]); ok {
		node.TotalCost = floatPtr(c)
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseTemporaryTable(m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Temporary Table",
		Extra:    []string{"Using temporary"},
		Warnings: []string{"Using temporary"},
	}
	if fn := parseJSONString(m["function"]); fn != "" {
		node.Extra = append(node.Extra, "function: "+fn)
	}
	if c, ok := parseJSONFloat64(m["cost"]); ok {
		node.TotalCost = floatPtr(c)
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseBlockNLJoin(m map[string]any) dto.ExplainNode {
	joinType := parseJSONString(m["join_type"])
	nodeType := "Block Nested Loop Join"
	if joinType != "" {
		nodeType = fmt.Sprintf("Join (%s)", joinType)
	}
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: nodeType,
	}
	if bt := parseJSONString(m["buffer_type"]); bt != "" {
		node.Extra = append(node.Extra, "buffer: "+bt)
	}
	if bs := parseJSONString(m["buffer_size"]); bs != "" {
		node.Extra = append(node.Extra, "buffer_size: "+bs)
	}
	if cond := parseJSONString(m["attached_condition"]); cond != "" {
		node.JoinCondition = cond
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func (p *mysqlPlanParser) parseNestedLoop(items []any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Nested Loop",
	}
	for _, raw := range items {
		obj, ok := asObject(raw)
		if !ok {
			continue
		}
		node.Children = append(node.Children, p.parseChildrenFromMap(obj)...)
	}
	return node
}

func (p *mysqlPlanParser) parseTable(m map[string]any) dto.ExplainNode {
	accessType := parseJSONString(m["access_type"])
	msg := parseJSONString(m["message"])
	node := dto.ExplainNode{
		ID:         p.nextID(),
		NodeType:   mysqlAccessNodeType(accessType, msg),
		Relation:   parseJSONString(m["table_name"]),
		IndexName:  parseJSONString(m["key"]),
		AccessType: accessType,
		Filter:     parseJSONString(m["attached_condition"]),
	}

	if rows, ok := parseJSONInt64(m["rows_examined_per_scan"]); ok {
		node.PlanRows = int64Ptr(rows)
	} else if rows, ok := parseJSONInt64(m["rows"]); ok {
		node.PlanRows = int64Ptr(rows)
	} else if rows, ok := parseJSONInt64(m["rows_produced_per_join"]); ok {
		node.PlanRows = int64Ptr(rows)
	}

	if ci, ok := asObject(m["cost_info"]); ok {
		if pc, ok := parseJSONFloat64(ci["prefix_cost"]); ok {
			node.TotalCost = floatPtr(pc)
		} else {
			rc, hasR := parseJSONFloat64(ci["read_cost"])
			ec, hasE := parseJSONFloat64(ci["eval_cost"])
			if hasR || hasE {
				node.TotalCost = floatPtr(math.Round((rc+ec)*10000) / 10000)
			}
		}
	}
	if node.TotalCost == nil {
		if c, ok := parseJSONFloat64(m["cost"]); ok {
			node.TotalCost = floatPtr(c)
		}
	}

	keyParts := parseJSONStringSlice(m["used_key_parts"])
	refs := parseJSONStringSlice(m["ref"])
	if len(refs) > 0 {
		var joinExprs []string
		for idx, ref := range refs {
			if strings.Contains(ref, ".") && ref != "const" && ref != "func" {
				if idx < len(keyParts) && keyParts[idx] != "" {
					joinExprs = append(joinExprs, fmt.Sprintf("%s = %s", keyParts[idx], ref))
				} else {
					joinExprs = append(joinExprs, ref)
				}
			}
		}
		if len(joinExprs) > 0 {
			node.JoinCondition = strings.Join(joinExprs, " AND ")
		}
		node.Extra = append(node.Extra, "ref: "+strings.Join(refs, ", "))
	}

	if kl := parseJSONString(m["key_length"]); kl != "" {
		node.Extra = append(node.Extra, "key_len: "+kl)
	}
	if flt, ok := parseJSONFloat64(m["filtered"]); ok {
		node.Extra = append(node.Extra, fmt.Sprintf("filtered: %.2f%%", flt))
	}
	if parseJSONBool(m["using_index"]) {
		node.Extra = append(node.Extra, "Using index")
	}
	if parseJSONBool(m["using_index_condition"]) {
		node.Extra = append(node.Extra, "Using index condition")
	}
	if parseJSONBool(m["using_where"]) {
		node.Extra = append(node.Extra, "Using where")
	}
	if jb := parseJSONString(m["using_join_buffer"]); jb != "" {
		node.Extra = append(node.Extra, "Using join buffer ("+jb+")")
	}
	if parseJSONBool(m["using_MRR"]) {
		node.Extra = append(node.Extra, "Using MRR")
	}
	if msg != "" {
		node.Extra = append(node.Extra, msg)
	}

	if strings.EqualFold(accessType, "ALL") {
		node.Warnings = appendUnique(node.Warnings, "全表扫描 (ALL)")
	}
	if parseJSONBool(m["using_temporary_table"]) {
		node.Extra = append(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}
	if parseJSONBool(m["using_filesort"]) {
		node.Extra = append(node.Extra, "Using filesort")
		node.Warnings = appendUnique(node.Warnings, "Using filesort")
	}

	if mat, ok := asObject(m["materialized_from_subquery"]); ok {
		node.Children = append(node.Children, p.parseMaterialized(mat))
	}
	if mat, ok := asObject(m["materialized"]); ok {
		node.Children = append(node.Children, p.parseMaterialized(mat))
	}
	if subs, ok := asSlice(m["attached_subqueries"]); ok {
		for _, item := range subs {
			if subObj, ok := asObject(item); ok {
				node.Children = append(node.Children, p.parseSubqueryWrapper("Subquery", subObj))
			}
		}
	}
	return node
}

func (p *mysqlPlanParser) parseMaterialized(m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: "Materialized Subquery",
	}
	if parseJSONBool(m["dependent"]) {
		node.Extra = append(node.Extra, "dependent")
	}
	if parseJSONBool(m["using_temporary_table"]) {
		node.Extra = append(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}
	if qb, ok := asObject(m["query_block"]); ok {
		node.Children = append(node.Children, p.parseQueryBlock(qb))
	} else {
		node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	}
	return node
}

func (p *mysqlPlanParser) parseSetOperationResult(nodeType string, m map[string]any) dto.ExplainNode {
	node := dto.ExplainNode{
		ID:         p.nextID(),
		NodeType:   nodeType,
		Relation:   parseJSONString(m["table_name"]),
		AccessType: parseJSONString(m["access_type"]),
	}
	if parseJSONBool(m["using_temporary_table"]) {
		node.Extra = append(node.Extra, "Using temporary")
		node.Warnings = appendUnique(node.Warnings, "Using temporary")
	}
	if specs, ok := asSlice(m["query_specifications"]); ok {
		for _, item := range specs {
			if specObj, ok := asObject(item); ok {
				node.Children = append(node.Children, p.parseSubqueryWrapper("Set Branch", specObj))
			}
		}
	}
	return node
}

func (p *mysqlPlanParser) parseSubqueryWrapper(defaultType string, m map[string]any) dto.ExplainNode {
	nodeType := defaultType
	if parseJSONBool(m["dependent"]) && defaultType == "Subquery" {
		nodeType = "Dependent Subquery"
	}
	if qb, ok := asObject(m["query_block"]); ok {
		child := p.parseQueryBlock(qb)
		if defaultType == "Set Branch" {
			return child
		}
		node := dto.ExplainNode{
			ID:       p.nextID(),
			NodeType: nodeType,
			Relation: parseJSONString(m["table_name"]),
			Children: []dto.ExplainNode{child},
		}
		if parseJSONBool(m["using_temporary_table"]) {
			node.Extra = append(node.Extra, "Using temporary")
			node.Warnings = appendUnique(node.Warnings, "Using temporary")
		}
		return node
	}
	if ec, ok := asObject(m["expression_cache"]); ok {
		child := p.parseExpressionCache(ec)
		if defaultType == "Set Branch" {
			return child
		}
		node := dto.ExplainNode{
			ID:       p.nextID(),
			NodeType: nodeType,
			Relation: parseJSONString(m["table_name"]),
			Children: []dto.ExplainNode{child},
		}
		if parseJSONBool(m["using_temporary_table"]) {
			node.Extra = append(node.Extra, "Using temporary")
			node.Warnings = appendUnique(node.Warnings, "Using temporary")
		}
		return node
	}
	node := dto.ExplainNode{
		ID:       p.nextID(),
		NodeType: nodeType,
		Relation: parseJSONString(m["table_name"]),
	}
	node.Children = append(node.Children, p.parseChildrenFromMap(m)...)
	return node
}

func mysqlAccessNodeType(accessType, msg string) string {
	switch strings.ToLower(strings.TrimSpace(accessType)) {
	case "all":
		return "Table Scan"
	case "index":
		return "Full Index Scan"
	case "range":
		return "Index Range Scan"
	case "ref", "ref_or_null", "index_subquery":
		return "Index Lookup"
	case "eq_ref", "unique_subquery":
		return "Unique Index Lookup"
	case "const", "system":
		return "Const Lookup"
	case "fulltext":
		return "Fulltext Index Scan"
	case "index_merge":
		return "Index Merge"
	default:
		if msg != "" {
			return "Plan Message"
		}
		return "Table Access"
	}
}

func buildMySQLExplainSummary(engine dto.EngineType, nodeCount int, totalCost *float64, warnCount int) string {
	label := "MySQL"
	if engine == dto.EngineMariaDB {
		label = "MariaDB"
	}
	parts := []string{fmt.Sprintf("%s 执行计划", label), fmt.Sprintf("%d 个节点", nodeCount)}
	if totalCost != nil {
		parts = append(parts, fmt.Sprintf("总代价 %.2f", *totalCost))
	}
	if warnCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 项性能提醒", warnCount))
	}
	return strings.Join(parts, " · ")
}

func collectExplainWarnings(root *dto.ExplainNode) []string {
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

func countExplainNodes(root *dto.ExplainNode) int {
	if root == nil {
		return 0
	}
	total := 1
	for i := range root.Children {
		total += countExplainNodes(&root.Children[i])
	}
	return total
}

func appendUnique(slice []string, item string) []string {
	for _, existing := range slice {
		if existing == item {
			return slice
		}
	}
	return append(slice, item)
}

func asObject(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func asSlice(v any) ([]any, bool) {
	s, ok := v.([]any)
	return s, ok
}

func parseJSONString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

func parseJSONBool(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func parseJSONFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func parseJSONInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(math.Round(f)), true
		}
		return 0, false
	case float64:
		return int64(math.Round(x)), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(math.Round(f)), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func parseJSONStringSlice(v any) []string {
	raw, ok := asSlice(v)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		if s := parseJSONString(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func floatPtr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64     { return &v }
