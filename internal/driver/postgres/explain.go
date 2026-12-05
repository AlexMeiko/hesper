package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

var (
	_ driver.QueryExplainer           = (*Conn)(nil)
	_ driver.SearchPathQueryExplainer = (*Conn)(nil)
)

// ExplainQuery executes a strictly plan-only "EXPLAIN (FORMAT JSON)" query on PostgreSQL 16
// inside a short READ ONLY transaction, always rolling back so pooled Track A connections never
// leak session state or mutate data. When schema is empty, the connection/role's full inherited
// search_path is preserved; when schema is explicitly provided, transaction-local SET LOCAL search_path
// is applied and verified via current_schema().
func (c *Conn) ExplainQuery(ctx context.Context, schema string, querySQL string) (*dto.ExplainResult, error) {
	return c.explainQueryInternal(ctx, strings.TrimSpace(schema), false, nil, querySQL)
}

// ExplainQueryWithSearchPath executes a strictly plan-only "EXPLAIN (FORMAT JSON)" query on PostgreSQL 16
// inside a short READ ONLY transaction with an exact ordered transaction-local search_path
// (or empty search_path when searchPath has no user schemas), verifying current_schemas(false) matches
// before planning and always rolling back afterwards.
func (c *Conn) ExplainQueryWithSearchPath(ctx context.Context, searchPath []string, querySQL string) (*dto.ExplainResult, error) {
	return c.explainQueryInternal(ctx, "", true, searchPath, querySQL)
}

func (c *Conn) explainQueryInternal(ctx context.Context, schema string, useExplicitSearchPath bool, searchPath []string, querySQL string) (result *dto.ExplainResult, retErr error) {
	stmtSQL, appErr := validatePGExplainQuery(querySQL)
	if appErr != nil {
		return nil, appErr
	}

	startedAt := time.Now()
	txStatus := c.conn.PgConn().TxStatus()
	switch txStatus {
	case 'E':
		return nil, dto.NewAppError(dto.ErrTxAborted, "PostgreSQL 当前事务已中止，无法分析执行计划", "")
	case 'T':
		if _, err := c.conn.Exec(ctx, "SAVEPOINT hesper_explain"); err != nil {
			return nil, c.classifyError(err)
		}
		defer func() {
			if c.conn.IsClosed() {
				return
			}
			cleanCtx, cancel := context.WithTimeout(context.Background(), pgRollbackCleanupTimeout)
			defer cancel()
			_, rbErr := c.conn.Exec(cleanCtx, "ROLLBACK TO SAVEPOINT hesper_explain")
			_, relErr := c.conn.Exec(cleanCtx, "RELEASE SAVEPOINT hesper_explain")
			if rbErr != nil || relErr != nil {
				_ = c.Close()
				if retErr == nil {
					retErr = &dto.AppError{
						Code:    dto.ErrSessionLost,
						Message: "EXPLAIN 执行计划结束后恢复保存点失败",
						Detail:  fmt.Sprintf("rbErr=%v relErr=%v", rbErr, relErr),
						Session: dto.SessionLost,
					}
				}
			}
		}()
	default:
		if _, err := c.conn.Exec(ctx, "BEGIN TRANSACTION READ ONLY"); err != nil {
			return nil, c.classifyError(err)
		}
		defer func() {
			if rbErr := c.rollbackTx(); rbErr != nil {
				_ = c.Close()
				if retErr == nil {
					retErr = &dto.AppError{
						Code:    dto.ErrSessionLost,
						Message: "EXPLAIN 只读事务回滚失败",
						Detail:  rbErr.Error(),
						Session: dto.SessionLost,
					}
				}
			}
		}()
	}

	if useExplicitSearchPath {
		ordered, expectedEffective := normalizePGExplainSearchPath(searchPath)
		var setSQL string
		if len(ordered) == 0 {
			setSQL = "SET LOCAL search_path TO ''"
		} else {
			quoted := make([]string, len(ordered))
			for i, s := range ordered {
				quoted[i] = QuoteIdent(s)
			}
			setSQL = fmt.Sprintf("SET LOCAL search_path TO %s", strings.Join(quoted, ", "))
		}
		if _, err := c.conn.Exec(ctx, setSQL); err != nil {
			return nil, c.classifyError(err)
		}
		var actualJSON string
		if err := c.conn.QueryRow(ctx, "SELECT COALESCE(pg_catalog.array_to_json(pg_catalog.current_schemas(true))::pg_catalog.text, '[]')").Scan(&actualJSON); err != nil {
			return nil, c.classifyError(err)
		}
		var actualRaw []string
		if err := json.Unmarshal([]byte(actualJSON), &actualRaw); err != nil {
			return nil, dto.NewAppError(dto.ErrInternal, "解析 PostgreSQL current_schemas(true) 失败", err.Error())
		}
		actual := stripPGTempSchemas(actualRaw)
		if !slices.Equal(actual, expectedEffective) {
			return nil, dto.NewAppError(
				dto.ErrSchemaChanged,
				fmt.Sprintf("无法在分析连接上复现会话 search_path (%s): 实际解析为 (%s)，请显式选择 Schema 或重新连接会话后重试",
					formatPGSearchPathList(expectedEffective), formatPGSearchPathList(actual)),
				fmt.Sprintf("expected=%v actual=%v", expectedEffective, actual),
			)
		}
	} else if schema != "" {
		q := fmt.Sprintf("SET LOCAL search_path TO %s, public", QuoteIdent(schema))
		if _, err := c.conn.Exec(ctx, q); err != nil {
			return nil, c.classifyError(err)
		}
		var resolvedSchema string
		if err := c.conn.QueryRow(ctx, "SELECT COALESCE(pg_catalog.current_schema(), '')").Scan(&resolvedSchema); err != nil {
			return nil, c.classifyError(err)
		}
		if resolvedSchema != schema {
			actualLabel := resolvedSchema
			if actualLabel == "" {
				actualLabel = "(empty)"
			}
			return nil, dto.NewAppError(
				dto.ErrSchemaChanged,
				fmt.Sprintf("无法切换至 Schema「%s」分析执行计划: 该 Schema 不存在或缺少 USAGE 权限 (实际解析为 %s)", schema, actualLabel),
				fmt.Sprintf("requested=%s actual=%s", schema, actualLabel),
			)
		}
	}

	var rawJSON string
	// Use extended protocol (QueryExecModeExec) so PostgreSQL enforces single-statement framing at wire level too.
	if err := c.conn.QueryRow(ctx, "EXPLAIN (FORMAT JSON)\n"+stmtSQL, pgx.QueryExecModeExec).Scan(&rawJSON); err != nil {
		return nil, c.classifyError(err)
	}

	res, err := ParseExplainJSON(stmtSQL, rawJSON)
	if err != nil {
		return nil, err
	}
	res.DurationMs = time.Since(startedAt).Milliseconds()
	return res, nil
}

// normalizePGExplainSearchPath deduplicates searchPath while preserving pg_catalog in its exact
// position (stripping empty and pg_temp* entries), returning:
//   - ordered: exact schema list to pass to SET LOCAL search_path
//   - expectedEffective: expected current_schemas(true) minus pg_temp* (prepending implicit pg_catalog
//     when pg_catalog was not explicitly present in ordered)
func normalizePGExplainSearchPath(raw []string) (ordered []string, expectedEffective []string) {
	ordered = make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	hasPGCatalog := false
	for _, s := range raw {
		if s == "" || s == "pg_temp" || strings.HasPrefix(s, "pg_temp_") {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		if s == "pg_catalog" {
			hasPGCatalog = true
		}
		ordered = append(ordered, s)
	}
	if hasPGCatalog {
		return ordered, ordered
	}
	expectedEffective = make([]string, 0, len(ordered)+1)
	expectedEffective = append(expectedEffective, "pg_catalog")
	expectedEffective = append(expectedEffective, ordered...)
	return ordered, expectedEffective
}

func stripPGTempSchemas(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s == "pg_temp" || strings.HasPrefix(s, "pg_temp_") {
			continue
		}
		out = append(out, s)
	}
	return out
}

func formatPGSearchPathList(schemas []string) string {
	if len(schemas) == 0 {
		return "(empty)"
	}
	return strings.Join(schemas, ", ")
}

func validatePGExplainQuery(rawSQL string) (string, *dto.AppError) {
	return driver.ValidateExplainSingleSQL(rawSQL, sqlsplit.DialectPostgres)
}

type pgExplainEnvelope struct {
	Plan *pgPlanNode `json:"Plan"`
}

type pgPlanNode struct {
	NodeType           string       `json:"Node Type"`
	ParentRelationship string       `json:"Parent Relationship"`
	SubplanName        string       `json:"Subplan Name"`
	JoinType           string       `json:"Join Type"`
	Strategy           string       `json:"Strategy"`
	ScanDirection      string       `json:"Scan Direction"`
	ParallelAware      bool         `json:"Parallel Aware"`
	RelationName       string       `json:"Relation Name"`
	Schema             string       `json:"Schema"`
	Alias              string       `json:"Alias"`
	IndexName          string       `json:"Index Name"`
	CTEName            string       `json:"CTE Name"`
	StartupCost        *float64     `json:"Startup Cost"`
	TotalCost          *float64     `json:"Total Cost"`
	PlanRows           *float64     `json:"Plan Rows"`
	PlanWidth          *int         `json:"Plan Width"`
	Filter             string       `json:"Filter"`
	IndexCond          string       `json:"Index Cond"`
	RecheckCond        string       `json:"Recheck Cond"`
	OneTimeFilter      string       `json:"One-Time Filter"`
	HashCond           string       `json:"Hash Cond"`
	MergeCond          string       `json:"Merge Cond"`
	JoinFilter         string       `json:"Join Filter"`
	SortKey            []string     `json:"Sort Key"`
	GroupKey           []string     `json:"Group Key"`
	Plans              []pgPlanNode `json:"Plans"`
}

// ParseExplainJSON parses PostgreSQL EXPLAIN (FORMAT JSON) output ("[{"Plan": ...}]")
// into a normalized dto.ExplainResult tree.
func ParseExplainJSON(querySQL, rawJSON string) (*dto.ExplainResult, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return nil, dto.NewAppError(dto.ErrInternal, "PostgreSQL EXPLAIN JSON 输出为空", "")
	}

	var envelopes []pgExplainEnvelope
	if err := json.Unmarshal([]byte(trimmed), &envelopes); err != nil {
		return nil, dto.NewAppError(dto.ErrInternal, "解析 PostgreSQL EXPLAIN JSON 失败", err.Error())
	}
	if len(envelopes) == 0 || envelopes[0].Plan == nil {
		return nil, dto.NewAppError(dto.ErrInternal, "PostgreSQL EXPLAIN JSON 缺少 Plan 节点", "")
	}

	pretty := trimmed
	var buf bytes.Buffer
	if json.Indent(&buf, []byte(trimmed), "", "  ") == nil {
		pretty = buf.String()
	}

	seq := 0
	var convert func(p *pgPlanNode) dto.ExplainNode
	convert = func(p *pgPlanNode) dto.ExplainNode {
		seq++
		node := dto.ExplainNode{
			ID:        fmt.Sprintf("n%d", seq),
			NodeType:  strings.TrimSpace(p.NodeType),
			Relation:  strings.TrimSpace(p.RelationName),
			Alias:     strings.TrimSpace(p.Alias),
			IndexName: strings.TrimSpace(p.IndexName),
		}
		if node.NodeType == "" {
			node.NodeType = "Plan Node"
		}
		if p.StartupCost != nil {
			v := *p.StartupCost
			node.StartupCost = &v
		}
		if p.TotalCost != nil {
			v := *p.TotalCost
			node.TotalCost = &v
		}
		if p.PlanRows != nil {
			v := int64(math.Round(*p.PlanRows))
			node.PlanRows = &v
		}
		if p.PlanWidth != nil {
			v := *p.PlanWidth
			node.PlanWidth = &v
		}

		if isPGScanNode(node.NodeType) {
			node.AccessType = node.NodeType
		} else if p.JoinType != "" {
			node.AccessType = p.JoinType + " Join"
		}

		// Populate Filter (prefer Filter, fall back to Index Cond / Recheck Cond / One-Time Filter).
		filter := strings.TrimSpace(p.Filter)
		indexCond := strings.TrimSpace(p.IndexCond)
		recheckCond := strings.TrimSpace(p.RecheckCond)
		oneTimeFilter := strings.TrimSpace(p.OneTimeFilter)
		switch {
		case filter != "":
			node.Filter = filter
		case indexCond != "":
			node.Filter = indexCond
		case recheckCond != "":
			node.Filter = recheckCond
		case oneTimeFilter != "":
			node.Filter = oneTimeFilter
		}

		var joinConds []string
		for _, cond := range []string{strings.TrimSpace(p.HashCond), strings.TrimSpace(p.MergeCond), strings.TrimSpace(p.JoinFilter)} {
			if cond != "" {
				joinConds = append(joinConds, cond)
			}
		}
		if len(joinConds) > 0 {
			node.JoinCondition = strings.Join(joinConds, " AND ")
		}

		if p.Schema != "" {
			node.Extra = append(node.Extra, "Schema: "+p.Schema)
		}
		if p.JoinType != "" {
			node.Extra = append(node.Extra, "Join Type: "+p.JoinType)
		}
		if p.Strategy != "" {
			node.Extra = append(node.Extra, "Strategy: "+p.Strategy)
		}
		if indexCond != "" && filter != "" {
			node.Extra = append(node.Extra, "Index Cond: "+indexCond)
		}
		if recheckCond != "" && node.Filter != recheckCond {
			node.Extra = append(node.Extra, "Recheck Cond: "+recheckCond)
		}
		if oneTimeFilter != "" && node.Filter != oneTimeFilter {
			node.Extra = append(node.Extra, "One-Time Filter: "+oneTimeFilter)
		}
		if len(p.SortKey) > 0 {
			node.Extra = append(node.Extra, "Sort Key: "+strings.Join(p.SortKey, ", "))
		}
		if len(p.GroupKey) > 0 {
			node.Extra = append(node.Extra, "Group Key: "+strings.Join(p.GroupKey, ", "))
		}
		if p.ScanDirection != "" && !strings.EqualFold(p.ScanDirection, "Forward") {
			node.Extra = append(node.Extra, "Scan Direction: "+p.ScanDirection)
		}
		if p.CTEName != "" {
			node.Extra = append(node.Extra, "CTE: "+p.CTEName)
		}
		if p.SubplanName != "" {
			node.Extra = append(node.Extra, p.SubplanName)
		} else if p.ParentRelationship == "InitPlan" || p.ParentRelationship == "SubPlan" {
			node.Extra = append(node.Extra, p.ParentRelationship)
		}
		if p.ParallelAware {
			node.Extra = append(node.Extra, "Parallel Aware")
		}

		if strings.EqualFold(node.NodeType, "Seq Scan") {
			node.Warnings = append(node.Warnings, "全表扫描 (Seq Scan)")
		}

		if len(p.Plans) > 0 {
			node.Children = make([]dto.ExplainNode, 0, len(p.Plans))
			for i := range p.Plans {
				node.Children = append(node.Children, convert(&p.Plans[i]))
			}
		}
		return node
	}

	root := convert(envelopes[0].Plan)
	warnings := collectPGExplainWarnings(&root)
	nodeCount := countPGExplainNodes(&root)
	summary := buildPGExplainSummary(nodeCount, root.TotalCost, len(warnings))

	return &dto.ExplainResult{
		Engine:   dto.EnginePostgres,
		SQL:      querySQL,
		Summary:  summary,
		Root:     root,
		RawPlan:  pretty,
		Warnings: warnings,
	}, nil
}

func isPGScanNode(nodeType string) bool {
	lower := strings.ToLower(nodeType)
	return strings.Contains(lower, "scan")
}

func collectPGExplainWarnings(root *dto.ExplainNode) []string {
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

func countPGExplainNodes(root *dto.ExplainNode) int {
	if root == nil {
		return 0
	}
	total := 1
	for i := range root.Children {
		total += countPGExplainNodes(&root.Children[i])
	}
	return total
}

func buildPGExplainSummary(nodeCount int, totalCost *float64, warnCount int) string {
	parts := []string{"PostgreSQL 执行计划", fmt.Sprintf("%d 个节点", nodeCount)}
	if totalCost != nil {
		parts = append(parts, fmt.Sprintf("总代价 %.2f", *totalCost))
	}
	if warnCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 项性能提醒", warnCount))
	}
	return strings.Join(parts, " · ")
}
