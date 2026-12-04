package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

const oracleTableAlias = "t_hesper"

var (
	_ driver.Conn                = (*Conn)(nil)
	_ driver.MetaInspector       = (*Conn)(nil)
	_ driver.SequenceInspector   = (*Conn)(nil)
	_ driver.TableBrowser        = (*Conn)(nil)
	_ driver.AtomicTableBrowser  = (*Conn)(nil)
	_ driver.SchemaSwitcher      = (*Conn)(nil)
	_ driver.LiveSchemaInspector = (*Conn)(nil)
	_ driver.QueryExecutor       = (*Conn)(nil)
)

// SwitchSchema validates targetSchema against SYS.ALL_USERS, runs quoted
// ALTER SESSION SET CURRENT_SCHEMA, and verifies the live readback via SYS_CONTEXT.
func (c *Conn) SwitchSchema(ctx context.Context, targetSchema string) error {
	if targetSchema == "" {
		return dto.NewAppError(dto.ErrInvalidArgument, "目标 Schema (owner) 不能为空", "")
	}
	quoted, err := quoteOracleIdent(targetSchema)
	if err != nil {
		return err
	}
	return c.use(ctx, func(ctx context.Context) error {
		var found string
		if err := c.session.QueryRowContext(ctx,
			"SELECT username FROM SYS.ALL_USERS WHERE username = :1", targetSchema).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("Oracle Schema %q 不存在或当前账号不可见", targetSchema), "")
			}
			return err
		}
		if _, err := c.session.ExecContext(ctx, "ALTER SESSION SET CURRENT_SCHEMA = "+quoted); err != nil {
			return err
		}
		var live string
		if err := c.session.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM SYS.DUAL").Scan(&live); err != nil {
			return err
		}
		c.setCurrentSchema(live)
		if live != targetSchema {
			return dto.NewAppError(dto.ErrSchemaChanged,
				fmt.Sprintf("切换 Oracle Schema 后实际会话 Schema 为 %q，与目标 %q 不一致", live, targetSchema),
				"")
		}
		return nil
	})
}

// CurrentSchemaLive reads the live CURRENT_SCHEMA directly from SYS_CONTEXT on the physical session.
func (c *Conn) CurrentSchemaLive(ctx context.Context) (string, error) {
	var live string
	err := c.use(ctx, func(ctx context.Context) error {
		if err := c.session.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM SYS.DUAL").Scan(&live); err != nil {
			return err
		}
		c.setCurrentSchema(live)
		return nil
	})
	return live, err
}

// Exec always fails closed in Oracle Read-Only Query Edition without touching the wire.
func (c *Conn) Exec(_ context.Context, _ driver.BoundStatement) (driver.ExecFact, error) {
	return driver.ExecFact{}, dto.NewAppError(dto.ErrReadOnlyDenied,
		"Oracle 当前版本仅支持受限只读 SELECT 查询，已拒绝写入、DDL 或会话修改操作", "")
}

type oracleTableKey struct {
	Owner string
	Name  string
}

// Query parses stmt.SQL through the full-token restricted Oracle SELECT parser,
// verifies every referenced table (FROM, JOINs, and CTEs) and columns against the
// dictionary inside a SET TRANSACTION READ ONLY transaction, and streams lossless rows.
func (c *Conn) Query(ctx context.Context, stmt driver.BoundStatement) (driver.RowStream, error) {
	if len(stmt.Args) > 0 {
		return nil, dto.NewAppError(dto.ErrUnsupported, "Oracle 受限只读查询不接受外部原始绑定参数", "")
	}
	ast, parseErr := sqlsplit.ParseOracleRestrictedSelect(stmt.SQL)
	if parseErr != nil {
		return nil, oracleParseErrorToAppError(parseErr)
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

	interruptDone := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		c.AbortInFlight()
		close(interruptDone)
	})
	physicalCtx := context.WithoutCancel(ctx)

	failCleanup := func(tx *sql.Tx, rows *sql.Rows, rawErr error) (driver.RowStream, error) {
		if rows != nil {
			_ = rows.Close()
		}
		if tx != nil {
			_ = c.rollbackReadOnlyTx(tx)
		}
		if !stopInterrupt() {
			<-interruptDone
		}
		ctxErr := ctx.Err()
		appErr := classify(rawErr, false)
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

	tx, err := c.beginReadOnlyTx(physicalCtx)
	if err != nil {
		return failCleanup(nil, nil, err)
	}

	defaultOwner := c.currentSchema()
	baseRefs := collectOracleBaseTables(ast, defaultOwner)
	tableMetas := make(map[oracleTableKey]*oracleTableMeta, len(baseRefs))
	for _, key := range baseRefs {
		if _, loaded := tableMetas[key]; loaded {
			continue
		}
		meta, loadErr := c.loadTableMeta(physicalCtx, tx, key.Owner, key.Name, true, false)
		if loadErr != nil {
			return failCleanup(tx, nil, loadErr)
		}
		tableMetas[key] = meta
	}

	compiled, err := compileRestrictedSelectWithCatalog(ast, defaultOwner, tableMetas)
	if err != nil {
		return failCleanup(tx, nil, err)
	}

	rows, err := tx.QueryContext(physicalCtx, compiled.SQL, compiled.Args...)
	if err != nil {
		return failCleanup(tx, nil, err)
	}

	return &oracleRowStream{
		conn:          c,
		tx:            tx,
		rows:          rows,
		cols:          compiled.Columns,
		ctx:           ctx,
		stopInterrupt: stopInterrupt,
		interruptDone: interruptDone,
	}, nil
}

func collectOracleBaseTables(ast *sqlsplit.OracleRestrictedSelect, defaultOwner string) []oracleTableKey {
	var out []oracleTableKey
	seen := make(map[oracleTableKey]bool)
	cteVisible := make(map[string]bool, len(ast.CTEs))

	addRef := func(ref sqlsplit.OracleTableRef) {
		if ref.Owner.Name == "" && cteVisible[ref.Table.Name] {
			return
		}
		owner := ref.Owner.Name
		if owner == "" {
			owner = defaultOwner
		}
		key := oracleTableKey{Owner: owner, Name: ref.Table.Name}
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}

	collectCore := func(core *sqlsplit.OracleSelectCore) {
		if core == nil || core.IsDual {
			return
		}
		if core.Table != nil {
			addRef(*core.Table)
		}
		for _, j := range core.Joins {
			addRef(j.Table)
		}
	}

	for i := range ast.CTEs {
		collectCore(ast.CTEs[i].Query)
		cteVisible[ast.CTEs[i].Name.Name] = true
	}
	collectCore(&ast.OracleSelectCore)
	return out
}

func oracleParseErrorToAppError(err error) *dto.AppError {
	var pe *sqlsplit.OracleParseError
	if errors.As(err, &pe) {
		return dto.NewAppError(dto.ErrUnsupported, pe.Error(), pe.Detail)
	}
	return dto.NewAppError(dto.ErrUnsupported, err.Error(), "")
}

type oracleRowStream struct {
	conn          *Conn
	tx            *sql.Tx
	rows          *sql.Rows
	cols          []dto.ColumnMeta
	ctx           context.Context
	stopInterrupt func() bool
	interruptDone chan struct{}
	closeOnce     sync.Once
	closed        bool
	closeErr      error
}

func (s *oracleRowStream) Columns() []dto.ColumnMeta {
	return s.cols
}

func (s *oracleRowStream) Next(registerBlob driver.BlobRegistrar) ([]dto.CellValue, bool, error) {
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
	vals := make([]any, len(s.cols))
	ptrs := make([]any, len(s.cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := s.rows.Scan(ptrs...); err != nil {
		return nil, false, s.classifyStreamErr(err)
	}
	cells := make([]dto.CellValue, len(s.cols))
	for i, col := range s.cols {
		cells[i] = decodeOracleCell(col, vals[i], registerBlob)
	}
	return cells, true, nil
}

func (s *oracleRowStream) classifyStreamErr(err error) error {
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

func (s *oracleRowStream) Close() error {
	s.closeOnce.Do(func() {
		s.closed = true
		var rowsErr error
		if s.rows != nil {
			rowsErr = s.rows.Close()
		}
		rbErr := s.conn.rollbackReadOnlyTx(s.tx)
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
			return
		}
		if s.conn.closed.Load() {
			s.closeErr = classify(net.ErrClosed, false)
		}
	})
	return s.closeErr
}

// --- Parameterized SQL Compiler for Restricted SELECT, JOIN, CTE, Aggregations & WHERE ---

type compiledOracleQuery struct {
	SQL     string
	Args    []any
	Columns []dto.ColumnMeta
}

type oracleBindBuilder struct {
	args []any
}

func (b *oracleBindBuilder) bindArg(v any) string {
	b.args = append(b.args, v)
	return fmt.Sprintf(":%d", len(b.args))
}

func (b *oracleBindBuilder) bindLiteral(lit sqlsplit.OracleLiteral, bareNull bool) (string, error) {
	switch lit.Kind {
	case sqlsplit.OracleLitString:
		return b.bindArg(lit.Text), nil
	case sqlsplit.OracleLitNumber:
		num, err := encodeOracleNumberLiteral(lit.Text)
		if err != nil {
			return "", dto.NewAppError(dto.ErrInvalidArgument, "Oracle 数值字面量超出范围或格式无效", err.Error())
		}
		return b.bindArg(num), nil
	case sqlsplit.OracleLitBool:
		return b.bindArg(lit.Text == "TRUE"), nil
	case sqlsplit.OracleLitNull:
		if bareNull {
			return "NULL", nil
		}
		return "CAST(NULL AS VARCHAR2(1))", nil
	case sqlsplit.OracleLitDate:
		p := b.bindArg(lit.Text)
		return fmt.Sprintf("TO_DATE(%s, 'YYYY-MM-DD', 'NLS_CALENDAR=GREGORIAN')", p), nil
	case sqlsplit.OracleLitTimestamp:
		p := b.bindArg(lit.Text)
		if strings.Contains(lit.Text, ".") {
			return fmt.Sprintf("TO_TIMESTAMP(%s, 'YYYY-MM-DD HH24:MI:SS.FF9', 'NLS_CALENDAR=GREGORIAN')", p), nil
		}
		return fmt.Sprintf("TO_TIMESTAMP(%s, 'YYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN')", p), nil
	default:
		return "", dto.NewAppError(dto.ErrUnsupported, "不支持的 Oracle 字面量类型", "")
	}
}

type oracleRelation struct {
	Owner        string
	Name         string
	SQLName      string // quoted "OWNER"."TABLE" for base table, or cte_hN for CTE
	IsCTE        bool
	Columns      []oracleColumnSpec
	ColumnByName map[string]int
}

type oracleFromEntry struct {
	RefName     string
	SQLAlias    string
	Rel         *oracleRelation
	ForceNull   bool // true for outer-joined side
}

type oracleQueryScope struct {
	Entries      []oracleFromEntry
	ByRefName    map[string]int
	AllowAnyQual bool // true only for standalone BrowseTable FilterWhere single-table scope
	GroupLift    *oracleGroupLiftPlan
}

type oracleGroupLiftEntry struct {
	Key       string
	Expr      sqlsplit.OracleValueExpr
	InnerCol  string
	Spec      oracleColumnSpec
	ForceNull bool
}

type oraclePassCol struct {
	EntryIdx  int
	ColName   string
	InnerCol  string
	Spec      oracleColumnSpec
	ForceNull bool
}

type oracleGroupLiftPlan struct {
	GroupAlias  string
	LiftedByKey map[string]*oracleGroupLiftEntry
	LiftedOrder []*oracleGroupLiftEntry
	PassByKey   map[string]*oraclePassCol
	PassOrder   []*oraclePassCol
}

func newSingleTableScope(meta *oracleTableMeta, allowAnyQual bool) *oracleQueryScope {
	rel := &oracleRelation{
		Owner:        meta.Owner,
		Name:         meta.Name,
		IsCTE:        false,
		Columns:      meta.Columns,
		ColumnByName: meta.ColumnByName,
	}
	return &oracleQueryScope{
		Entries: []oracleFromEntry{{
			RefName:  meta.Name,
			SQLAlias: oracleTableAlias,
			Rel:      rel,
		}},
		ByRefName:    map[string]int{meta.Name: 0},
		AllowAnyQual: allowAnyQual,
	}
}

func (s *oracleQueryScope) resolveColumnWithIndex(ref sqlsplit.OracleColRef, maxEntries int) (int, string, oracleColumnSpec, bool, error) {
	limit := len(s.Entries)
	if maxEntries > 0 && maxEntries < limit {
		limit = maxEntries
	}
	if ref.Qualifier.Name != "" {
		if s.AllowAnyQual && limit == 1 {
			entry := s.Entries[0]
			if ref.Qualifier.Name != entry.RefName {
				return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
					fmt.Sprintf("列限定符 %q 与目标表 %q 不匹配", ref.Qualifier.Name, entry.RefName), "")
			}
			colSQL, spec, forceNull, err := resolveColumnInEntry(entry, ref.Column.Name)
			return 0, colSQL, spec, forceNull, err
		}
		idx, ok := s.ByRefName[ref.Qualifier.Name]
		if !ok || idx >= limit {
			return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
				fmt.Sprintf("列限定符 %q 未在当前 FROM / JOIN 作用域中定义", ref.Qualifier.Name), "")
		}
		colSQL, spec, forceNull, err := resolveColumnInEntry(s.Entries[idx], ref.Column.Name)
		return idx, colSQL, spec, forceNull, err
	}

	// Unqualified column lookup across all visible entries
	matchedIdx := -1
	var matchedSQL string
	var matchedSpec oracleColumnSpec
	var matchedForceNull bool
	for i := 0; i < limit; i++ {
		entry := s.Entries[i]
		colIdx, exists := entry.Rel.ColumnByName[ref.Column.Name]
		if !exists {
			continue
		}
		if matchedIdx >= 0 {
			return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
				fmt.Sprintf("列 %q 在多个表或 CTE 中同时存在，请使用表别名限定", ref.Column.Name), "")
		}
		spec := entry.Rel.Columns[colIdx]
		if !spec.Supported {
			return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
		}
		qCol, err := quoteOracleIdent(spec.Detail.Name)
		if err != nil {
			return -1, "", oracleColumnSpec{}, false, err
		}
		matchedIdx = i
		matchedSQL = entry.SQLAlias + "." + qCol
		matchedSpec = spec
		matchedForceNull = entry.ForceNull
	}
	if matchedIdx < 0 {
		if limit == 1 {
			e := s.Entries[0]
			if e.Rel.IsCTE {
				return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
					fmt.Sprintf("CTE %q 中不存在列 %q", e.Rel.Name, ref.Column.Name), "")
			}
			return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
				fmt.Sprintf("表 %q.%q 中不存在列 %q", e.Rel.Owner, e.Rel.Name, ref.Column.Name), "")
		}
		return -1, "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
			fmt.Sprintf("未在 FROM / JOIN 对象中找到列 %q", ref.Column.Name), "")
	}
	return matchedIdx, matchedSQL, matchedSpec, matchedForceNull, nil
}

func (s *oracleQueryScope) resolveColumn(ref sqlsplit.OracleColRef, maxEntries int) (string, oracleColumnSpec, bool, error) {
	_, colSQL, spec, forceNull, err := s.resolveColumnWithIndex(ref, maxEntries)
	return colSQL, spec, forceNull, err
}

func (s *oracleQueryScope) resolveColumnIdentity(ref sqlsplit.OracleColRef) (int, string, bool) {
	if s == nil {
		return -1, "", false
	}
	if ref.Qualifier.Name != "" {
		idx, ok := s.ByRefName[ref.Qualifier.Name]
		if !ok || idx >= len(s.Entries) {
			return -1, "", false
		}
		colIdx, exists := s.Entries[idx].Rel.ColumnByName[ref.Column.Name]
		if !exists {
			return -1, "", false
		}
		return idx, s.Entries[idx].Rel.Columns[colIdx].Detail.Name, true
	}
	matchedIdx := -1
	matchedCol := ""
	for i, entry := range s.Entries {
		colIdx, exists := entry.Rel.ColumnByName[ref.Column.Name]
		if !exists {
			continue
		}
		if matchedIdx >= 0 {
			return -1, "", false
		}
		matchedIdx = i
		matchedCol = entry.Rel.Columns[colIdx].Detail.Name
	}
	if matchedIdx < 0 {
		return -1, "", false
	}
	return matchedIdx, matchedCol, true
}

func resolveColumnInEntry(entry oracleFromEntry, colName string) (string, oracleColumnSpec, bool, error) {
	colIdx, ok := entry.Rel.ColumnByName[colName]
	if !ok {
		if entry.Rel.IsCTE {
			return "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
				fmt.Sprintf("CTE %q 中不存在列 %q", entry.Rel.Name, colName), "")
		}
		return "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrInvalidArgument,
			fmt.Sprintf("表 %q.%q 中不存在列 %q", entry.Rel.Owner, entry.Rel.Name, colName), "")
	}
	spec := entry.Rel.Columns[colIdx]
	if !spec.Supported {
		return "", oracleColumnSpec{}, false, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
	}
	qCol, err := quoteOracleIdent(spec.Detail.Name)
	if err != nil {
		return "", oracleColumnSpec{}, false, err
	}
	return entry.SQLAlias + "." + qCol, spec, entry.ForceNull, nil
}

type compiledValueExpr struct {
	RawSQL        string
	Spec          oracleColumnSpec
	IsPlainColumn bool
	HasBinds      bool
	ForceNull     bool
}

func compileOracleValueExpr(expr sqlsplit.OracleValueExpr, scope *oracleQueryScope, maxEntries int, bb *oracleBindBuilder, bareNull bool, requireSortable bool) (compiledValueExpr, error) {
	if expr == nil {
		return compiledValueExpr{}, dto.NewAppError(dto.ErrUnsupported, "空的 SQL 表达式节点", "")
	}
	if scope != nil && scope.GroupLift != nil {
		key := canonicalValueExprKey(expr, scope)
		if lifted, ok := scope.GroupLift.LiftedByKey[key]; ok {
			if requireSortable && !lifted.Spec.Sortable {
				return compiledValueExpr{}, dto.NewAppError(dto.ErrUnsupported, lifted.Spec.UnsupportedReason, "")
			}
			return compiledValueExpr{
				RawSQL:    scope.GroupLift.GroupAlias + `."` + lifted.InnerCol + `"`,
				Spec:      lifted.Spec,
				ForceNull: lifted.ForceNull,
			}, nil
		}
	}
	beforeArgs := len(bb.args)
	switch e := expr.(type) {
	case *sqlsplit.OracleColRefExpr:
		if scope == nil {
			return compiledValueExpr{}, dto.NewAppError(dto.ErrInvalidArgument, "FROM DUAL 常量探测不支持列引用", "")
		}
		entryIdx, colSQL, spec, forceNull, err := scope.resolveColumnWithIndex(e.Ref, maxEntries)
		if err != nil {
			return compiledValueExpr{}, err
		}
		if requireSortable && !spec.Sortable {
			return compiledValueExpr{}, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
		}
		if scope.GroupLift != nil {
			passKey := fmt.Sprintf("%d.%s", entryIdx, spec.Detail.Name)
			if pass, ok := scope.GroupLift.PassByKey[passKey]; ok {
				colSQL = scope.GroupLift.GroupAlias + `."` + pass.InnerCol + `"`
			}
		}
		return compiledValueExpr{
			RawSQL:        colSQL,
			Spec:          spec,
			IsPlainColumn: true,
			ForceNull:     forceNull,
		}, nil

	case *sqlsplit.OracleLiteralExpr:
		sqlText, err := bb.bindLiteral(e.Literal, bareNull)
		if err != nil {
			return compiledValueExpr{}, err
		}
		spec := literalOracleColumnSpec(e.Literal)
		return compiledValueExpr{
			RawSQL:   sqlText,
			Spec:     spec,
			HasBinds: len(bb.args) > beforeArgs,
		}, nil

	case *sqlsplit.OracleUnaryExpr:
		inner, err := compileOracleValueExpr(e.Expr, scope, maxEntries, bb, true, requireSortable)
		if err != nil {
			return compiledValueExpr{}, err
		}
		spec := numericExprColumnSpec(inner.Spec.ValueKind == dto.KindFloat)
		return compiledValueExpr{
			RawSQL:   "(" + e.Op + inner.RawSQL + ")",
			Spec:     spec,
			HasBinds: len(bb.args) > beforeArgs,
		}, nil

	case *sqlsplit.OracleBinaryExpr:
		left, err := compileOracleValueExpr(e.Left, scope, maxEntries, bb, true, requireSortable)
		if err != nil {
			return compiledValueExpr{}, err
		}
		right, err := compileOracleValueExpr(e.Right, scope, maxEntries, bb, true, requireSortable)
		if err != nil {
			return compiledValueExpr{}, err
		}
		spec := inferBinaryExprColumnSpec(e.Op, left.Spec, right.Spec)
		return compiledValueExpr{
			RawSQL:   "(" + left.RawSQL + " " + e.Op + " " + right.RawSQL + ")",
			Spec:     spec,
			HasBinds: len(bb.args) > beforeArgs,
		}, nil

	case *sqlsplit.OracleAggExpr:
		if e.Star {
			spec := oracleColumnSpec{
				Detail:         dto.ColumnDetail{ColumnType: "NUMBER", Nullable: false},
				BaseType:       "NUMBER",
				Supported:      true,
				Sortable:       true,
				ValueKind:      dto.KindBigInt,
				ProjectionKind: projDirect,
			}
			return compiledValueExpr{
				RawSQL:   "COUNT(*)",
				Spec:     spec,
				HasBinds: false,
			}, nil
		}
		arg, err := compileOracleValueExpr(e.Arg, scope, maxEntries, bb, true, requireSortable)
		if err != nil {
			return compiledValueExpr{}, err
		}
		var sb strings.Builder
		sb.WriteString(e.Func)
		sb.WriteByte('(')
		if e.Distinct {
			sb.WriteString("DISTINCT ")
		}
		sb.WriteString(arg.RawSQL)
		sb.WriteByte(')')
		spec := inferAggColumnSpec(e.Func, arg.Spec)
		return compiledValueExpr{
			RawSQL:   sb.String(),
			Spec:     spec,
			HasBinds: len(bb.args) > beforeArgs,
		}, nil

	case *sqlsplit.OracleCaseExpr:
		var sb strings.Builder
		sb.WriteString("CASE")
		if e.Operand != nil {
			opVal, err := compileOracleValueExpr(e.Operand, scope, maxEntries, bb, false, requireSortable)
			if err != nil {
				return compiledValueExpr{}, err
			}
			sb.WriteByte(' ')
			sb.WriteString(opVal.RawSQL)
		}
		var branchSpecs []oracleColumnSpec
		for _, w := range e.Whens {
			sb.WriteString(" WHEN ")
			if w.Cond != nil {
				condSQL, err := compileOraclePredExpr(w.Cond, scope, maxEntries, bb)
				if err != nil {
					return compiledValueExpr{}, err
				}
				sb.WriteString(condSQL)
			} else {
				matchVal, err := compileOracleValueExpr(w.Match, scope, maxEntries, bb, false, requireSortable)
				if err != nil {
					return compiledValueExpr{}, err
				}
				sb.WriteString(matchVal.RawSQL)
			}
			sb.WriteString(" THEN ")
			thenVal, err := compileOracleValueExpr(w.Then, scope, maxEntries, bb, true, requireSortable)
			if err != nil {
				return compiledValueExpr{}, err
			}
			sb.WriteString(thenVal.RawSQL)
			branchSpecs = append(branchSpecs, thenVal.Spec)
		}
		if e.Else != nil {
			elseVal, err := compileOracleValueExpr(e.Else, scope, maxEntries, bb, true, requireSortable)
			if err != nil {
				return compiledValueExpr{}, err
			}
			sb.WriteString(" ELSE ")
			sb.WriteString(elseVal.RawSQL)
			branchSpecs = append(branchSpecs, elseVal.Spec)
		}
		sb.WriteString(" END")
		spec := inferCaseColumnSpec(branchSpecs)
		return compiledValueExpr{
			RawSQL:   sb.String(),
			Spec:     spec,
			HasBinds: len(bb.args) > beforeArgs,
		}, nil

	default:
		return compiledValueExpr{}, dto.NewAppError(dto.ErrUnsupported, "不支持的 Oracle 表达式节点", "")
	}
}

func literalOracleColumnSpec(lit sqlsplit.OracleLiteral) oracleColumnSpec {
	spec := oracleColumnSpec{
		Supported:      true,
		Sortable:       true,
		ProjectionKind: projDirect,
	}
	switch lit.Kind {
	case sqlsplit.OracleLitNumber:
		spec.BaseType = "NUMBER"
		spec.Detail.ColumnType = "NUMBER"
		spec.ValueKind = dto.KindDecimal
	case sqlsplit.OracleLitString:
		spec.BaseType = "VARCHAR2"
		spec.Detail.ColumnType = "VARCHAR2"
		spec.ValueKind = dto.KindString
	case sqlsplit.OracleLitBool:
		spec.BaseType = "BOOLEAN"
		spec.Detail.ColumnType = "BOOLEAN"
		spec.ValueKind = dto.KindBool
	case sqlsplit.OracleLitDate:
		spec.BaseType = "DATE"
		spec.Detail.ColumnType = "DATE"
		spec.ValueKind = dto.KindDateTime
		spec.ProjectionKind = projDate
	case sqlsplit.OracleLitTimestamp:
		spec.BaseType = "TIMESTAMP"
		spec.Detail.ColumnType = "TIMESTAMP"
		spec.ValueKind = dto.KindDateTime
		spec.ProjectionKind = projTimestamp
		if dot := strings.IndexByte(lit.Text, '.'); dot >= 0 {
			spec.TimestampScale = len(lit.Text) - dot - 1
		} else {
			spec.TimestampScale = 0
		}
	default:
		spec.BaseType = "VARCHAR2"
		spec.Detail.ColumnType = "VARCHAR2"
		spec.ValueKind = dto.KindNull
		spec.Detail.Nullable = true
	}
	return spec
}

func numericExprColumnSpec(isFloat bool) oracleColumnSpec {
	if isFloat {
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: "BINARY_DOUBLE", Nullable: true},
			BaseType:       "BINARY_DOUBLE",
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindFloat,
			ProjectionKind: projDirect,
		}
	}
	return oracleColumnSpec{
		Detail:         dto.ColumnDetail{ColumnType: "NUMBER", Nullable: true},
		BaseType:       "NUMBER",
		Supported:      true,
		Sortable:       true,
		ValueKind:      dto.KindDecimal,
		ProjectionKind: projDirect,
	}
}

func isTimestampProj(k oracleProjectionKind) bool {
	return k == projTimestamp || k == projTimestampTZ || k == projTimestampLTZ
}

func isDateOrTimestampProj(k oracleProjectionKind) bool {
	return k == projDate || isTimestampProj(k)
}

func inferBinaryExprColumnSpec(op string, left, right oracleColumnSpec) oracleColumnSpec {
	// In Oracle, subtracting timestamps (or timestamp and date) yields INTERVAL DAY TO SECOND.
	if op == "-" && isDateOrTimestampProj(left.ProjectionKind) && isDateOrTimestampProj(right.ProjectionKind) &&
		(isTimestampProj(left.ProjectionKind) || isTimestampProj(right.ProjectionKind)) {
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: "INTERVAL DAY TO SECOND", Nullable: true},
			BaseType:       "INTERVAL DAY TO SECOND",
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindString,
			ProjectionKind: projInterval,
		}
	}
	// Adding/subtracting/scaling intervals preserves the temporal or interval type.
	if (op == "+" || op == "-") && left.ProjectionKind == projInterval && right.ProjectionKind == projInterval {
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: left.Detail.ColumnType, Nullable: true},
			BaseType:       left.BaseType,
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindString,
			ProjectionKind: projInterval,
		}
	}
	if (op == "*" && ((left.ProjectionKind == projInterval && isNumericKind(right.ValueKind)) ||
		(isNumericKind(left.ValueKind) && right.ProjectionKind == projInterval))) ||
		(op == "/" && left.ProjectionKind == projInterval && isNumericKind(right.ValueKind)) {
		iv := left
		if iv.ProjectionKind != projInterval {
			iv = right
		}
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: iv.Detail.ColumnType, Nullable: true},
			BaseType:       iv.BaseType,
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindString,
			ProjectionKind: projInterval,
		}
	}
	if (op == "+" || op == "-") && (left.ProjectionKind == projDate || isTimestampProj(left.ProjectionKind)) && right.ProjectionKind == projInterval {
		out := left
		out.Detail.Nullable = true
		out.Detail.IsPrimaryKey = false
		return out
	}
	if op == "+" && left.ProjectionKind == projInterval && (right.ProjectionKind == projDate || isTimestampProj(right.ProjectionKind)) {
		out := right
		out.Detail.Nullable = true
		out.Detail.IsPrimaryKey = false
		return out
	}
	// Adding/subtracting numeric days with DATE or TIMESTAMP yields DATE in Oracle.
	if (op == "+" || op == "-") && (left.ProjectionKind == projDate || isTimestampProj(left.ProjectionKind)) && isNumericKind(right.ValueKind) {
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: "DATE", Nullable: true},
			BaseType:       "DATE",
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindDateTime,
			ProjectionKind: projDate,
		}
	}
	if op == "+" && isNumericKind(left.ValueKind) && (right.ProjectionKind == projDate || isTimestampProj(right.ProjectionKind)) {
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: "DATE", Nullable: true},
			BaseType:       "DATE",
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindDateTime,
			ProjectionKind: projDate,
		}
	}
	if left.ValueKind == dto.KindFloat || right.ValueKind == dto.KindFloat {
		return numericExprColumnSpec(true)
	}
	return numericExprColumnSpec(false)
}

// compileProjectedOracleValueExpr compiles a SELECT projection expression and applies
// lossless temporal/interval formatting without ever duplicating positional bind placeholders.
func compileProjectedOracleValueExpr(expr sqlsplit.OracleValueExpr, scope *oracleQueryScope, maxEntries int, bb *oracleBindBuilder, bareNull bool, isCTE bool) (compiledValueExpr, string, error) {
	cv, err := compileOracleValueExpr(expr, scope, maxEntries, bb, bareNull, false)
	if err != nil {
		return compiledValueExpr{}, "", err
	}
	if isCTE || cv.Spec.ProjectionKind == projDirect {
		return cv, cv.RawSQL, nil
	}
	if !cv.HasBinds {
		return cv, cv.Spec.projectionExpr(cv.RawSQL), nil
	}
	switch cv.Spec.ProjectionKind {
	case projDate:
		return cv, fmt.Sprintf("LTRIM(TO_CHAR(%s, 'SYYYY-MM-DD HH24:MI:SS', 'NLS_CALENDAR=GREGORIAN'))", cv.RawSQL), nil
	case projTimestamp:
		fmtStr := timestampFormatModel(cv.Spec.TimestampScale)
		return cv, fmt.Sprintf("LTRIM(TO_CHAR(%s, '%s', 'NLS_CALENDAR=GREGORIAN'))", cv.RawSQL, fmtStr), nil
	case projInterval:
		return cv, fmt.Sprintf("TO_CHAR(%s)", cv.RawSQL), nil
	case projTimestampLTZ:
		fmtStr := timestampFormatModel(cv.Spec.TimestampScale)
		cv2, err := compileOracleValueExpr(expr, scope, maxEntries, bb, bareNull, false)
		if err != nil {
			return compiledValueExpr{}, "", err
		}
		return cv, fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE LTRIM(TO_CHAR(%s, '%s', 'NLS_CALENDAR=GREGORIAN')) || ' ' || SESSIONTIMEZONE END",
			cv.RawSQL, cv2.RawSQL, fmtStr), nil
	case projTimestampTZ:
		fmtStr := timestampFormatModel(cv.Spec.TimestampScale)
		cv2, err := compileOracleValueExpr(expr, scope, maxEntries, bb, bareNull, false)
		if err != nil {
			return compiledValueExpr{}, "", err
		}
		cv3, err := compileOracleValueExpr(expr, scope, maxEntries, bb, bareNull, false)
		if err != nil {
			return compiledValueExpr{}, "", err
		}
		cv4, err := compileOracleValueExpr(expr, scope, maxEntries, bb, bareNull, false)
		if err != nil {
			return compiledValueExpr{}, "", err
		}
		return cv, fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL WHEN SUBSTR(TO_CHAR(%s, 'TZR'), 1, 1) IN ('+', '-') THEN LTRIM(TO_CHAR(%s, '%s TZH:TZM', 'NLS_CALENDAR=GREGORIAN')) ELSE LTRIM(TO_CHAR(%s, '%s TZH:TZM TZR', 'NLS_CALENDAR=GREGORIAN')) END",
			cv.RawSQL, cv2.RawSQL, cv3.RawSQL, fmtStr, cv4.RawSQL, fmtStr), nil
	default:
		return cv, cv.RawSQL, nil
	}
}

func inferAggColumnSpec(fn string, arg oracleColumnSpec) oracleColumnSpec {
	switch fn {
	case "COUNT":
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: "NUMBER", Nullable: false},
			BaseType:       "NUMBER",
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindBigInt,
			ProjectionKind: projDirect,
		}
	case "SUM", "AVG":
		return numericExprColumnSpec(arg.ValueKind == dto.KindFloat)
	case "MIN", "MAX":
		out := arg
		out.Detail.Nullable = true
		out.Detail.IsPrimaryKey = false
		return out
	default:
		return numericExprColumnSpec(false)
	}
}

func inferCaseColumnSpec(branches []oracleColumnSpec) oracleColumnSpec {
	var chosen *oracleColumnSpec
	hasDecimal := false
	hasFloat := false
	maxTimestampScale := -1
	for i := range branches {
		b := branches[i]
		if b.ValueKind == dto.KindNull {
			continue
		}
		if b.ValueKind == dto.KindFloat {
			hasFloat = true
		}
		if b.ValueKind == dto.KindDecimal {
			hasDecimal = true
		}
		if isTimestampProj(b.ProjectionKind) && b.TimestampScale > maxTimestampScale {
			maxTimestampScale = b.TimestampScale
		}
		if chosen == nil {
			cp := b
			chosen = &cp
		} else if chosen.ProjectionKind == projDate && isTimestampProj(b.ProjectionKind) {
			// Promote DATE to TIMESTAMP when another branch carries fractional seconds.
			cp := b
			chosen = &cp
		} else if chosen.ProjectionKind == projTimestamp && (b.ProjectionKind == projTimestampTZ || b.ProjectionKind == projTimestampLTZ) {
			// Promote plain TIMESTAMP to TZ/LTZ when another branch carries timezone info.
			cp := b
			chosen = &cp
		}
	}
	if chosen == nil {
		return oracleColumnSpec{
			Detail:         dto.ColumnDetail{ColumnType: "VARCHAR2", Nullable: true},
			BaseType:       "VARCHAR2",
			Supported:      true,
			Sortable:       true,
			ValueKind:      dto.KindNull,
			ProjectionKind: projDirect,
		}
	}
	chosen.Detail.Nullable = true
	chosen.Detail.IsPrimaryKey = false
	if isNumericKind(chosen.ValueKind) {
		if hasFloat {
			return numericExprColumnSpec(true)
		}
		if hasDecimal {
			return numericExprColumnSpec(false)
		}
	}
	if isTimestampProj(chosen.ProjectionKind) && maxTimestampScale > chosen.TimestampScale {
		chosen.TimestampScale = maxTimestampScale
	}
	return *chosen
}

func isNumericKind(k dto.ValueKind) bool {
	return k == dto.KindInt || k == dto.KindBigInt || k == dto.KindDecimal || k == dto.KindFloat
}

func compileOraclePredExpr(expr sqlsplit.OracleExpr, scope *oracleQueryScope, maxEntries int, bb *oracleBindBuilder) (string, error) {
	if expr == nil {
		return "", nil
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleLogicalExpr:
		left, err := compileOraclePredExpr(e.Left, scope, maxEntries, bb)
		if err != nil {
			return "", err
		}
		right, err := compileOraclePredExpr(e.Right, scope, maxEntries, bb)
		if err != nil {
			return "", err
		}
		return "(" + left + " " + e.Op + " " + right + ")", nil

	case *sqlsplit.OracleNotExpr:
		inner, err := compileOraclePredExpr(e.Expr, scope, maxEntries, bb)
		if err != nil {
			return "", err
		}
		return "(NOT (" + inner + "))", nil

	case *sqlsplit.OracleIsNullExpr:
		val, err := compileOracleValueExpr(e.Expr, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		if e.Not {
			return val.RawSQL + " IS NOT NULL", nil
		}
		return val.RawSQL + " IS NULL", nil

	case *sqlsplit.OracleCompareExpr:
		lhs, err := compileOracleValueExpr(e.Left, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		rhs, err := compileOracleValueExpr(e.Right, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		return lhs.RawSQL + " " + e.Op + " " + rhs.RawSQL, nil

	case *sqlsplit.OracleInExpr:
		lhs, err := compileOracleValueExpr(e.Expr, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		parts := make([]string, len(e.Items))
		for i, item := range e.Items {
			iv, err := compileOracleValueExpr(item, scope, maxEntries, bb, false, false)
			if err != nil {
				return "", err
			}
			parts[i] = iv.RawSQL
		}
		kw := "IN"
		if e.Not {
			kw = "NOT IN"
		}
		return fmt.Sprintf("%s %s (%s)", lhs.RawSQL, kw, strings.Join(parts, ", ")), nil

	case *sqlsplit.OracleBetweenExpr:
		lhs, err := compileOracleValueExpr(e.Expr, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		low, err := compileOracleValueExpr(e.Low, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		high, err := compileOracleValueExpr(e.High, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		kw := "BETWEEN"
		if e.Not {
			kw = "NOT BETWEEN"
		}
		return fmt.Sprintf("%s %s %s AND %s", lhs.RawSQL, kw, low.RawSQL, high.RawSQL), nil

	case *sqlsplit.OracleLikeExpr:
		lhs, err := compileOracleValueExpr(e.Expr, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		pat, err := compileOracleValueExpr(e.Pattern, scope, maxEntries, bb, false, false)
		if err != nil {
			return "", err
		}
		kw := "LIKE"
		if e.Not {
			kw = "NOT LIKE"
		}
		if e.Escape != nil {
			esc, err := bb.bindLiteral(*e.Escape, false)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s %s %s ESCAPE %s", lhs.RawSQL, kw, pat.RawSQL, esc), nil
		}
		return fmt.Sprintf("%s %s %s", lhs.RawSQL, kw, pat.RawSQL), nil

	default:
		return "", dto.NewAppError(dto.ErrUnsupported, "不支持的 WHERE / ON / HAVING 谓词节点", "")
	}
}

// compileOracleWhereExpr compiles a standalone BrowseTableRequest.FilterWhere predicate for one ordinary table.
func compileOracleWhereExpr(expr sqlsplit.OracleExpr, meta *oracleTableMeta, bb *oracleBindBuilder) (string, error) {
	if expr == nil {
		return "", nil
	}
	scope := newSingleTableScope(meta, true)
	return compileOraclePredExpr(expr, scope, 0, bb)
}

func checkAllRelationColumnsSupported(rel *oracleRelation) error {
	var unsupported []string
	for _, spec := range rel.Columns {
		if !spec.Supported {
			label := spec.BaseType
			if spec.Virtual {
				label = "VIRTUAL " + label
			}
			unsupported = append(unsupported, fmt.Sprintf("%s (%s)", spec.Detail.Name, label))
		}
	}
	if len(unsupported) > 0 {
		if rel.IsCTE {
			return dto.NewAppError(dto.ErrUnsupported,
				fmt.Sprintf("CTE %q 包含受限只读模式暂不支持直接读取的列: %s", rel.Name, strings.Join(unsupported, ", ")),
				"")
		}
		return dto.NewAppError(dto.ErrUnsupported,
			fmt.Sprintf("表 %q.%q 包含受限只读模式暂不支持直接读取的列: %s；请改选普通标量列",
				rel.Owner, rel.Name, strings.Join(unsupported, ", ")),
			"")
	}
	return nil
}

func checkAllTableColumnsSupported(meta *oracleTableMeta) error {
	return checkAllRelationColumnsSupported(&oracleRelation{
		Owner:   meta.Owner,
		Name:    meta.Name,
		Columns: meta.Columns,
	})
}

// compileRestrictedSelect preserves single-table compilation entry point for unit tests.
func compileRestrictedSelect(ast *sqlsplit.OracleRestrictedSelect, meta *oracleTableMeta) (*compiledOracleQuery, error) {
	metas := make(map[oracleTableKey]*oracleTableMeta)
	defaultOwner := ""
	if meta != nil {
		defaultOwner = meta.Owner
		metas[oracleTableKey{Owner: meta.Owner, Name: meta.Name}] = meta
	}
	return compileRestrictedSelectWithCatalog(ast, defaultOwner, metas)
}

type oracleSelectCompiler struct {
	defaultOwner string
	tableMetas   map[oracleTableKey]*oracleTableMeta
	cteRels      map[string]*oracleRelation
	bb           *oracleBindBuilder
	tableSeq     int
	cteSeq       int
	groupSeq     int
	singleTable  bool
}

func (sc *oracleSelectCompiler) nextTableAlias() string {
	if sc.singleTable && sc.tableSeq == 0 {
		sc.tableSeq++
		return oracleTableAlias
	}
	alias := fmt.Sprintf("t_h%d", sc.tableSeq)
	sc.tableSeq++
	return alias
}

func (sc *oracleSelectCompiler) nextCTEAlias() string {
	alias := fmt.Sprintf("cte_h%d", sc.cteSeq)
	sc.cteSeq++
	return alias
}

func (sc *oracleSelectCompiler) nextGroupAlias() string {
	alias := fmt.Sprintf("t_g%d", sc.groupSeq)
	sc.groupSeq++
	return alias
}

func (sc *oracleSelectCompiler) resolveRelation(ref sqlsplit.OracleTableRef) (*oracleRelation, error) {
	if ref.Owner.Name == "" {
		if cteRel, ok := sc.cteRels[ref.Table.Name]; ok {
			return cteRel, nil
		}
	}
	owner := ref.Owner.Name
	if owner == "" {
		owner = sc.defaultOwner
	}
	meta, ok := sc.tableMetas[oracleTableKey{Owner: owner, Name: ref.Table.Name}]
	if !ok || meta == nil || !meta.IsOrdinaryTable {
		return nil, dto.NewAppError(dto.ErrUnsupported, "目标对象不是可查询的本地普通表", "")
	}
	qOwner, err := quoteOracleIdent(meta.Owner)
	if err != nil {
		return nil, err
	}
	qTable, err := quoteOracleIdent(meta.Name)
	if err != nil {
		return nil, err
	}
	return &oracleRelation{
		Owner:        meta.Owner,
		Name:         meta.Name,
		SQLName:      qOwner + "." + qTable,
		IsCTE:        false,
		Columns:      meta.Columns,
		ColumnByName: meta.ColumnByName,
	}, nil
}

func compileRestrictedSelectWithCatalog(ast *sqlsplit.OracleRestrictedSelect, defaultOwner string, metas map[oracleTableKey]*oracleTableMeta) (*compiledOracleQuery, error) {
	sc := &oracleSelectCompiler{
		defaultOwner: defaultOwner,
		tableMetas:   metas,
		cteRels:      make(map[string]*oracleRelation, len(ast.CTEs)),
		bb:           &oracleBindBuilder{},
		singleTable:  len(ast.CTEs) == 0 && len(ast.Joins) == 0,
	}

	var cteDefs []string
	for i := range ast.CTEs {
		cte := ast.CTEs[i]
		cteSQL, outSpecs, outNames, err := sc.compileSelectCore(cte.Query, true)
		if err != nil {
			return nil, err
		}
		if len(cte.Columns) > 0 {
			if len(cte.Columns) != len(outSpecs) {
				return nil, dto.NewAppError(dto.ErrInvalidArgument,
					fmt.Sprintf("CTE %q 声明了 %d 个列名，但查询体返回了 %d 列", cte.Name.Name, len(cte.Columns), len(outSpecs)),
					"")
			}
			outNames = make([]string, len(cte.Columns))
			for j, c := range cte.Columns {
				outNames[j] = c.Name
			}
		} else {
			// Ensure every CTE output column has a unique, well-defined name.
			seenCol := make(map[string]bool, len(outNames))
			for _, name := range outNames {
				if seenCol[name] {
					return nil, dto.NewAppError(dto.ErrInvalidArgument,
						fmt.Sprintf("CTE %q 中存在重复输出列名 %q，请指定唯一列别名或 CTE 列名列表", cte.Name.Name, name),
						"")
				}
				seenCol[name] = true
			}
		}

		cteSQLAlias := sc.nextCTEAlias()
		quotedCols := make([]string, len(outNames))
		relCols := make([]oracleColumnSpec, len(outSpecs))
		colByName := make(map[string]int, len(outNames))
		for j, name := range outNames {
			qCol, err := quoteOracleIdent(name)
			if err != nil {
				return nil, err
			}
			quotedCols[j] = qCol
			spec := outSpecs[j]
			spec.Detail.Name = name
			spec.Detail.IsPrimaryKey = false
			relCols[j] = spec
			colByName[name] = j
		}

		cteDefs = append(cteDefs, fmt.Sprintf("%s (%s) AS (%s)", cteSQLAlias, strings.Join(quotedCols, ", "), cteSQL))
		sc.cteRels[cte.Name.Name] = &oracleRelation{
			Name:         cte.Name.Name,
			SQLName:      cteSQLAlias,
			IsCTE:        true,
			Columns:      relCols,
			ColumnByName: colByName,
		}
	}

	mainSQL, outSpecs, outNames, err := sc.compileSelectCore(&ast.OracleSelectCore, false)
	if err != nil {
		return nil, err
	}

	cols := make([]dto.ColumnMeta, len(outSpecs))
	for i, spec := range outSpecs {
		dbType := spec.Detail.ColumnType
		if dbType == "" {
			dbType = spec.BaseType
		}
		cols[i] = dto.ColumnMeta{
			Name:         outNames[i],
			DatabaseType: dbType,
			Kind:         spec.ValueKind,
			Nullable:     spec.Detail.Nullable,
			IsPrimaryKey: spec.Detail.IsPrimaryKey,
		}
	}

	var finalSQL strings.Builder
	if len(cteDefs) > 0 {
		finalSQL.WriteString("WITH ")
		finalSQL.WriteString(strings.Join(cteDefs, ", "))
		finalSQL.WriteByte(' ')
	}
	finalSQL.WriteString(mainSQL)

	return &compiledOracleQuery{
		SQL:     finalSQL.String(),
		Args:    sc.bb.args,
		Columns: cols,
	}, nil
}

type projectedAliasEntry struct {
	ColIdx            int
	RawExprSQL        string
	ProjExprSQL       string
	QuotedOutAlias    string
	IsPlainColumn     bool
	HasBinds          bool
	Sortable          bool
	UnsupportedReason string
}

// selectCoreNeedsDistinctFormatWrap reports whether a non-CTE SELECT DISTINCT projects any
// temporal/interval column that requires TO_CHAR display formatting. When true, DISTINCT,
// ORDER BY, and OFFSET/FETCH run on native Oracle values in an inner derived view (t_fmt)
// so chronological ordering and deduplication stay exact, and formatting is applied outside.
func selectCoreNeedsDistinctFormatWrap(core *sqlsplit.OracleSelectCore, outerScope *oracleQueryScope, isCTE bool) bool {
	if isCTE || !core.Distinct {
		return false
	}
	for _, item := range core.Items {
		if item.Kind == sqlsplit.OracleSelectStar {
			if item.Qualifier.Name != "" {
				if idx, ok := outerScope.ByRefName[item.Qualifier.Name]; ok {
					for _, spec := range outerScope.Entries[idx].Rel.Columns {
						if spec.Supported && spec.ProjectionKind != projDirect {
							return true
						}
					}
				}
				continue
			}
			for _, ent := range outerScope.Entries {
				for _, spec := range ent.Rel.Columns {
					if spec.Supported && spec.ProjectionKind != projDirect {
						return true
					}
				}
			}
			continue
		}
		bareNull := false
		if _, isLit := item.Expr.(*sqlsplit.OracleLiteralExpr); !isLit {
			bareNull = true
		}
		cv, err := compileOracleValueExpr(item.Expr, outerScope, 0, &oracleBindBuilder{}, bareNull, false)
		if err == nil && cv.Spec.ProjectionKind != projDirect {
			return true
		}
	}
	return false
}

func valueExprHasLiteral(expr sqlsplit.OracleValueExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleLiteralExpr:
		return e.Literal.Kind != sqlsplit.OracleLitNull
	case *sqlsplit.OracleUnaryExpr:
		return valueExprHasLiteral(e.Expr)
	case *sqlsplit.OracleBinaryExpr:
		return valueExprHasLiteral(e.Left) || valueExprHasLiteral(e.Right)
	case *sqlsplit.OracleAggExpr:
		return valueExprHasLiteral(e.Arg)
	case *sqlsplit.OracleCaseExpr:
		if valueExprHasLiteral(e.Operand) || valueExprHasLiteral(e.Else) {
			return true
		}
		for _, w := range e.Whens {
			if predHasLiteral(w.Cond) || valueExprHasLiteral(w.Match) || valueExprHasLiteral(w.Then) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func predHasLiteral(expr sqlsplit.OracleExpr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleLogicalExpr:
		return predHasLiteral(e.Left) || predHasLiteral(e.Right)
	case *sqlsplit.OracleNotExpr:
		return predHasLiteral(e.Expr)
	case *sqlsplit.OracleIsNullExpr:
		return valueExprHasLiteral(e.Expr)
	case *sqlsplit.OracleCompareExpr:
		return valueExprHasLiteral(e.Left) || valueExprHasLiteral(e.Right)
	case *sqlsplit.OracleInExpr:
		if valueExprHasLiteral(e.Expr) {
			return true
		}
		for _, it := range e.Items {
			if valueExprHasLiteral(it) {
				return true
			}
		}
		return false
	case *sqlsplit.OracleBetweenExpr:
		return valueExprHasLiteral(e.Expr) || valueExprHasLiteral(e.Low) || valueExprHasLiteral(e.High)
	case *sqlsplit.OracleLikeExpr:
		return valueExprHasLiteral(e.Expr) || valueExprHasLiteral(e.Pattern) || e.Escape != nil
	default:
		return false
	}
}

func anyGroupExprHasLiteral(groupBy []sqlsplit.OracleValueExpr) bool {
	for _, g := range groupBy {
		if valueExprHasLiteral(g) {
			return true
		}
	}
	return false
}

func (p *oracleGroupLiftPlan) addPassCol(baseScope *oracleQueryScope, entryIdx int, colName string) {
	if entryIdx < 0 || entryIdx >= len(baseScope.Entries) {
		return
	}
	ent := baseScope.Entries[entryIdx]
	colIdx, ok := ent.Rel.ColumnByName[colName]
	if !ok {
		return
	}
	spec := ent.Rel.Columns[colIdx]
	if !spec.Supported {
		return
	}
	key := fmt.Sprintf("%d.%s", entryIdx, spec.Detail.Name)
	if _, exists := p.PassByKey[key]; exists {
		return
	}
	pc := &oraclePassCol{
		EntryIdx: entryIdx,
		ColName:  spec.Detail.Name,
		InnerCol: fmt.Sprintf("u%d", len(p.PassOrder)),
	}
	p.PassByKey[key] = pc
	p.PassOrder = append(p.PassOrder, pc)
}

func (p *oracleGroupLiftPlan) collectPassValueExpr(expr sqlsplit.OracleValueExpr, baseScope *oracleQueryScope) {
	if expr == nil {
		return
	}
	if _, lifted := p.LiftedByKey[canonicalValueExprKey(expr, baseScope)]; lifted {
		return
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleColRefExpr:
		if idx, colName, ok := baseScope.resolveColumnIdentity(e.Ref); ok {
			p.addPassCol(baseScope, idx, colName)
		}
	case *sqlsplit.OracleUnaryExpr:
		p.collectPassValueExpr(e.Expr, baseScope)
	case *sqlsplit.OracleBinaryExpr:
		p.collectPassValueExpr(e.Left, baseScope)
		p.collectPassValueExpr(e.Right, baseScope)
	case *sqlsplit.OracleAggExpr:
		if !e.Star {
			p.collectPassValueExpr(e.Arg, baseScope)
		}
	case *sqlsplit.OracleCaseExpr:
		p.collectPassValueExpr(e.Operand, baseScope)
		for _, w := range e.Whens {
			p.collectPassPred(w.Cond, baseScope)
			p.collectPassValueExpr(w.Match, baseScope)
			p.collectPassValueExpr(w.Then, baseScope)
		}
		p.collectPassValueExpr(e.Else, baseScope)
	}
}

func (p *oracleGroupLiftPlan) collectPassPred(expr sqlsplit.OracleExpr, baseScope *oracleQueryScope) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleLogicalExpr:
		p.collectPassPred(e.Left, baseScope)
		p.collectPassPred(e.Right, baseScope)
	case *sqlsplit.OracleNotExpr:
		p.collectPassPred(e.Expr, baseScope)
	case *sqlsplit.OracleIsNullExpr:
		p.collectPassValueExpr(e.Expr, baseScope)
	case *sqlsplit.OracleCompareExpr:
		p.collectPassValueExpr(e.Left, baseScope)
		p.collectPassValueExpr(e.Right, baseScope)
	case *sqlsplit.OracleInExpr:
		p.collectPassValueExpr(e.Expr, baseScope)
		for _, it := range e.Items {
			p.collectPassValueExpr(it, baseScope)
		}
	case *sqlsplit.OracleBetweenExpr:
		p.collectPassValueExpr(e.Expr, baseScope)
		p.collectPassValueExpr(e.Low, baseScope)
		p.collectPassValueExpr(e.High, baseScope)
	case *sqlsplit.OracleLikeExpr:
		p.collectPassValueExpr(e.Expr, baseScope)
		p.collectPassValueExpr(e.Pattern, baseScope)
	}
}

// buildOracleGroupLiftPlan lifts GROUP BY expressions containing literals into an inner
// derived view so Oracle sees a single bound expression rather than distinct bind variables
// across SELECT, GROUP BY, HAVING, and ORDER BY (preventing ORA-00979).
func buildOracleGroupLiftPlan(core *sqlsplit.OracleSelectCore, baseScope *oracleQueryScope, groupAlias string) (*oracleGroupLiftPlan, error) {
	plan := &oracleGroupLiftPlan{
		GroupAlias:  groupAlias,
		LiftedByKey: make(map[string]*oracleGroupLiftEntry),
		PassByKey:   make(map[string]*oraclePassCol),
	}
	for _, g := range core.GroupBy {
		if !valueExprHasLiteral(g) {
			continue
		}
		key := canonicalValueExprKey(g, baseScope)
		if _, exists := plan.LiftedByKey[key]; exists {
			continue
		}
		tmpBB := &oracleBindBuilder{}
		cv, err := compileOracleValueExpr(g, baseScope, 0, tmpBB, true, false)
		if err != nil {
			return nil, err
		}
		entry := &oracleGroupLiftEntry{
			InnerCol:  fmt.Sprintf("g%d", len(plan.LiftedOrder)),
			Expr:      g,
			Spec:      cv.Spec,
			ForceNull: cv.ForceNull,
		}
		plan.LiftedByKey[key] = entry
		plan.LiftedOrder = append(plan.LiftedOrder, entry)
	}

	explicitAliases := make(map[string]bool)
	for _, item := range core.Items {
		if item.Alias.Name != "" {
			explicitAliases[item.Alias.Name] = true
		}
		if item.Kind == sqlsplit.OracleSelectStar {
			if item.Qualifier.Name != "" {
				if idx, ok := baseScope.ByRefName[item.Qualifier.Name]; ok {
					for _, spec := range baseScope.Entries[idx].Rel.Columns {
						plan.addPassCol(baseScope, idx, spec.Detail.Name)
					}
				}
			} else {
				for idx, ent := range baseScope.Entries {
					for _, spec := range ent.Rel.Columns {
						plan.addPassCol(baseScope, idx, spec.Detail.Name)
					}
				}
			}
			continue
		}
		plan.collectPassValueExpr(item.Expr, baseScope)
	}
	for _, g := range core.GroupBy {
		plan.collectPassValueExpr(g, baseScope)
	}
	plan.collectPassPred(core.Having, baseScope)
	for _, ord := range core.OrderBy {
		if colRef, ok := ord.Expr.(*sqlsplit.OracleColRefExpr); ok && colRef.Ref.Qualifier.Name == "" {
			if explicitAliases[colRef.Ref.Column.Name] {
				continue
			}
		}
		plan.collectPassValueExpr(ord.Expr, baseScope)
	}
	return plan, nil
}

func (sc *oracleSelectCompiler) compileSelectCore(core *sqlsplit.OracleSelectCore, isCTE bool) (string, []oracleColumnSpec, []string, error) {
	if core.IsDual {
		return sc.compileDualSelectCore(core, isCTE)
	}

	// Phase 1: Build base FROM/JOIN scope with zero bind emissions so outer SELECT binds
	// are emitted strictly before JOIN ON and WHERE binds in left-to-right SQL text order.
	baseRel, err := sc.resolveRelation(*core.Table)
	if err != nil {
		return "", nil, nil, err
	}
	baseScope := &oracleQueryScope{
		Entries: []oracleFromEntry{{
			RefName:  core.Table.EffectiveName(),
			SQLAlias: sc.nextTableAlias(),
			Rel:      baseRel,
		}},
		ByRefName: map[string]int{core.Table.EffectiveName(): 0},
	}

	type preparedJoin struct {
		keyword  string
		sqlName  string
		sqlAlias string
		entryIdx int
		on       sqlsplit.OracleExpr
	}
	joins := make([]preparedJoin, 0, len(core.Joins))
	for _, j := range core.Joins {
		joinRel, err := sc.resolveRelation(j.Table)
		if err != nil {
			return "", nil, nil, err
		}
		var kw string
		switch j.Type {
		case sqlsplit.OracleJoinInner:
			kw = "INNER JOIN"
		case sqlsplit.OracleJoinLeft:
			kw = "LEFT OUTER JOIN"
		case sqlsplit.OracleJoinRight:
			kw = "RIGHT OUTER JOIN"
		case sqlsplit.OracleJoinFull:
			kw = "FULL OUTER JOIN"
		case sqlsplit.OracleJoinCross:
			kw = "CROSS JOIN"
		default:
			return "", nil, nil, dto.NewAppError(dto.ErrUnsupported, "不支持的 JOIN 类型", "")
		}
		entry := oracleFromEntry{
			RefName:   j.Table.EffectiveName(),
			SQLAlias:  sc.nextTableAlias(),
			Rel:       joinRel,
			ForceNull: j.Type == sqlsplit.OracleJoinLeft || j.Type == sqlsplit.OracleJoinFull,
		}
		// RIGHT or FULL join makes all previously joined left-hand tables nullable.
		if j.Type == sqlsplit.OracleJoinRight || j.Type == sqlsplit.OracleJoinFull {
			for k := range baseScope.Entries {
				baseScope.Entries[k].ForceNull = true
			}
		}
		entryIdx := len(baseScope.Entries)
		baseScope.Entries = append(baseScope.Entries, entry)
		baseScope.ByRefName[entry.RefName] = entryIdx
		joins = append(joins, preparedJoin{
			keyword:  kw,
			sqlName:  joinRel.SQLName,
			sqlAlias: entry.SQLAlias,
			entryIdx: entryIdx,
			on:       j.On,
		})
	}

	// Phase 2: Lift literal-bearing GROUP BY expressions into an inner derived view if needed.
	outerScope := baseScope
	var liftPlan *oracleGroupLiftPlan
	if len(core.GroupBy) > 0 && anyGroupExprHasLiteral(core.GroupBy) {
		liftPlan, err = buildOracleGroupLiftPlan(core, baseScope, sc.nextGroupAlias())
		if err != nil {
			return "", nil, nil, err
		}
		copiedScope := *baseScope
		copiedScope.GroupLift = liftPlan
		outerScope = &copiedScope
	}

	// Phase 3: Compile outer SELECT projection list FIRST so its positional binds precede FROM/JOIN/WHERE.
	// When !isCTE && core.Distinct projects temporal/interval columns, keep inner projection native
	// inside derived view t_fmt so DISTINCT, ORDER BY, and OFFSET/FETCH operate on native Oracle values
	// and apply TO_CHAR formatting in an outer SELECT wrapper.
	wrapDistinctFormat := selectCoreNeedsDistinctFormatWrap(core, outerScope, isCTE)
	const distinctFmtAlias = "t_fmt"

	var projParts []string
	var outerFmtProjParts []string
	var outSpecs []oracleColumnSpec
	var outNames []string

	aliasMap := make(map[string]projectedAliasEntry)
	aliasAmbiguous := make(map[string]bool)
	projectedRawToProj := make(map[string]string)
	projectedRawToIdx := make(map[string]int)
	projectedCanonicalToAlias := make(map[string]string)
	projectedCanonicalToIdx := make(map[string]int)
	emittedSQLAliases := make(map[string]bool)

	reservedAliases := make(map[string]bool)
	for _, it := range core.Items {
		if it.Alias.Name != "" {
			reservedAliases[it.Alias.Name] = true
		}
		if it.Kind == sqlsplit.OracleSelectColumn {
			reservedAliases[it.Column.Name] = true
		}
	}
	for _, ent := range baseScope.Entries {
		for _, spec := range ent.Rel.Columns {
			reservedAliases[spec.Detail.Name] = true
		}
	}
	internalAliasSeq := 0
	nextInternalColAlias := func() string {
		for {
			name := fmt.Sprintf("c%d", internalAliasSeq)
			internalAliasSeq++
			if !reservedAliases[name] {
				reservedAliases[name] = true
				return `"` + name + `"`
			}
		}
	}

	recordAlias := func(outName string, entry projectedAliasEntry) {
		if prev, exists := aliasMap[outName]; exists && prev.RawExprSQL != entry.RawExprSQL {
			aliasAmbiguous[outName] = true
		} else {
			aliasMap[outName] = entry
		}
	}

	for itemIdx, item := range core.Items {
		if item.Kind == sqlsplit.OracleSelectStar {
			var targetIndices []int
			if item.Qualifier.Name != "" {
				idx, ok := outerScope.ByRefName[item.Qualifier.Name]
				if !ok {
					return "", nil, nil, dto.NewAppError(dto.ErrInvalidArgument,
						fmt.Sprintf("列限定符 %q 未在 FROM 或 JOIN 子句中定义", item.Qualifier.Name), "")
				}
				targetIndices = []int{idx}
			} else {
				targetIndices = make([]int, len(outerScope.Entries))
				for idx := range outerScope.Entries {
					targetIndices[idx] = idx
				}
			}
			for _, entIdx := range targetIndices {
				ent := outerScope.Entries[entIdx]
				if err := checkAllRelationColumnsSupported(ent.Rel); err != nil {
					return "", nil, nil, err
				}
				for _, spec := range ent.Rel.Columns {
					qCol, err := quoteOracleIdent(spec.Detail.Name)
					if err != nil {
						return "", nil, nil, err
					}
					rawExpr := ent.SQLAlias + "." + qCol
					if outerScope.GroupLift != nil {
						passKey := fmt.Sprintf("%d.%s", entIdx, spec.Detail.Name)
						if pass, ok := outerScope.GroupLift.PassByKey[passKey]; ok {
							rawExpr = outerScope.GroupLift.GroupAlias + `."` + pass.InnerCol + `"`
						}
					}
					colIdx := len(outSpecs)
					projExpr := rawExpr
					if !isCTE && !wrapDistinctFormat {
						projExpr = spec.projectionExpr(rawExpr)
					}
					outName := spec.Detail.Name
					emitAlias := qCol
					if isCTE || emittedSQLAliases[emitAlias] {
						emitAlias = nextInternalColAlias()
					}
					emittedSQLAliases[emitAlias] = true
					if wrapDistinctFormat {
						innerAlias := fmt.Sprintf(`"d%d"`, colIdx)
						projParts = append(projParts, rawExpr+" AS "+innerAlias)
						outerFmtProjParts = append(outerFmtProjParts, spec.projectionExpr(distinctFmtAlias+"."+innerAlias)+" AS "+emitAlias)
					} else {
						projParts = append(projParts, projExpr+" AS "+emitAlias)
					}
					projectedRawToProj[rawExpr] = projExpr
					if _, exists := projectedRawToIdx[rawExpr]; !exists {
						projectedRawToIdx[rawExpr] = colIdx
					}
					canonKey := canonicalResolvedColKey(entIdx, spec.Detail.Name)
					if _, exists := projectedCanonicalToAlias[canonKey]; !exists {
						projectedCanonicalToAlias[canonKey] = emitAlias
					}
					if _, exists := projectedCanonicalToIdx[canonKey]; !exists {
						projectedCanonicalToIdx[canonKey] = colIdx
					}
					recordAlias(outName, projectedAliasEntry{
						ColIdx:            colIdx,
						RawExprSQL:        rawExpr,
						ProjExprSQL:       projExpr,
						QuotedOutAlias:    emitAlias,
						IsPlainColumn:     true,
						Sortable:          spec.Sortable,
						UnsupportedReason: spec.UnsupportedReason,
					})
					outSpec := spec
					if ent.ForceNull {
						outSpec.Detail.Nullable = true
					}
					if len(core.Joins) > 0 || ent.Rel.IsCTE {
						outSpec.Detail.IsPrimaryKey = false
					}
					outSpecs = append(outSpecs, outSpec)
					outNames = append(outNames, outName)
				}
			}
			continue
		}

		// Regular value expression item
		bareNull := false
		if _, isLit := item.Expr.(*sqlsplit.OracleLiteralExpr); !isLit {
			bareNull = true
		}
		compiledVal, projExpr, err := compileProjectedOracleValueExpr(item.Expr, outerScope, 0, sc.bb, bareNull, isCTE || wrapDistinctFormat)
		if err != nil {
			return "", nil, nil, err
		}
		colIdx := len(outSpecs)
		outName := item.Alias.Name
		if outName == "" {
			outName = defaultOracleExprLabel(item.Expr, compiledVal.Spec, itemIdx)
		}
		emitBareCountStar := item.Kind == sqlsplit.OracleSelectCountStar && item.Alias.Name == "" && !isCTE
		var emitAlias string
		switch {
		case isCTE:
			emitAlias = nextInternalColAlias()
		case emitBareCountStar:
			emitAlias = ""
		case item.Alias.Name != "" || compiledVal.IsPlainColumn:
			qOut, err := quoteOracleIdent(outName)
			if err != nil {
				return "", nil, nil, err
			}
			emitAlias = qOut
		default:
			// Use a short collision-free SQL alias for unaliased non-plain-column expressions
			// (avoiding empty identifiers for '' and ORA-00972 for >128-byte literals/labels)
			// while preserving outName as dto.ColumnMeta.Name.
			emitAlias = nextInternalColAlias()
		}
		if emitAlias != "" {
			if emittedSQLAliases[emitAlias] {
				emitAlias = nextInternalColAlias()
			}
			emittedSQLAliases[emitAlias] = true
		}
		canonKey := canonicalValueExprKey(item.Expr, outerScope)
		if wrapDistinctFormat {
			innerAlias := fmt.Sprintf(`"d%d"`, colIdx)
			projParts = append(projParts, compiledVal.RawSQL+" AS "+innerAlias)
			outerExpr := compiledVal.Spec.projectionExpr(distinctFmtAlias + "." + innerAlias)
			if emitAlias == "" {
				outerFmtProjParts = append(outerFmtProjParts, outerExpr)
			} else {
				outerFmtProjParts = append(outerFmtProjParts, outerExpr+" AS "+emitAlias)
			}
			if _, exists := projectedCanonicalToAlias[canonKey]; !exists {
				projectedCanonicalToAlias[canonKey] = innerAlias
			}
		} else if emitBareCountStar {
			projParts = append(projParts, projExpr)
			if _, exists := projectedCanonicalToAlias[canonKey]; !exists {
				projectedCanonicalToAlias[canonKey] = projExpr
			}
		} else {
			projParts = append(projParts, projExpr+" AS "+emitAlias)
			if _, exists := projectedCanonicalToAlias[canonKey]; !exists {
				projectedCanonicalToAlias[canonKey] = emitAlias
			}
		}
		if _, exists := projectedCanonicalToIdx[canonKey]; !exists {
			projectedCanonicalToIdx[canonKey] = colIdx
		}
		projectedRawToProj[compiledVal.RawSQL] = projExpr
		if _, exists := projectedRawToIdx[compiledVal.RawSQL]; !exists {
			projectedRawToIdx[compiledVal.RawSQL] = colIdx
		}
		if item.Alias.Name != "" || compiledVal.IsPlainColumn {
			recordAlias(outName, projectedAliasEntry{
				ColIdx:            colIdx,
				RawExprSQL:        compiledVal.RawSQL,
				ProjExprSQL:       projExpr,
				QuotedOutAlias:    emitAlias,
				IsPlainColumn:     compiledVal.IsPlainColumn,
				HasBinds:          compiledVal.HasBinds,
				Sortable:          compiledVal.Spec.Sortable,
				UnsupportedReason: compiledVal.Spec.UnsupportedReason,
			})
		}
		outSpec := compiledVal.Spec
		if compiledVal.ForceNull {
			outSpec.Detail.Nullable = true
		}
		if len(core.Joins) > 0 || !compiledVal.IsPlainColumn {
			outSpec.Detail.IsPrimaryKey = false
		}
		outSpecs = append(outSpecs, outSpec)
		outNames = append(outNames, outName)
	}

	// Phase 4: Build FROM / JOIN ON / WHERE (inside derived view when lifting GROUP BY).
	var sb strings.Builder
	sb.WriteString("SELECT ")
	if core.Distinct {
		sb.WriteString("DISTINCT ")
	}
	sb.WriteString(strings.Join(projParts, ", "))

	compileBaseFromJoinWhere := func(dst *strings.Builder) error {
		dst.WriteString(" FROM ")
		dst.WriteString(baseScope.Entries[0].Rel.SQLName)
		dst.WriteByte(' ')
		dst.WriteString(baseScope.Entries[0].SQLAlias)
		for _, j := range joins {
			dst.WriteByte(' ')
			dst.WriteString(j.keyword)
			dst.WriteByte(' ')
			dst.WriteString(j.sqlName)
			dst.WriteByte(' ')
			dst.WriteString(j.sqlAlias)
			if j.on != nil {
				onSQL, err := compileOraclePredExpr(j.on, baseScope, j.entryIdx+1, sc.bb)
				if err != nil {
					return err
				}
				dst.WriteString(" ON ")
				dst.WriteString(onSQL)
			}
		}
		if core.Where != nil {
			whereSQL, err := compileOraclePredExpr(core.Where, baseScope, 0, sc.bb)
			if err != nil {
				return err
			}
			dst.WriteString(" WHERE ")
			dst.WriteString(whereSQL)
		}
		return nil
	}

	if liftPlan != nil {
		innerProj := make([]string, 0, len(liftPlan.LiftedOrder)+len(liftPlan.PassOrder))
		for _, lifted := range liftPlan.LiftedOrder {
			lv, err := compileOracleValueExpr(lifted.Expr, baseScope, 0, sc.bb, true, false)
			if err != nil {
				return "", nil, nil, err
			}
			innerProj = append(innerProj, lv.RawSQL+` AS "`+lifted.InnerCol+`"`)
		}
		for _, pass := range liftPlan.PassOrder {
			qCol, err := quoteOracleIdent(pass.ColName)
			if err != nil {
				return "", nil, nil, err
			}
			innerProj = append(innerProj, baseScope.Entries[pass.EntryIdx].SQLAlias+"."+qCol+` AS "`+pass.InnerCol+`"`)
		}
		sb.WriteString(" FROM (SELECT ")
		sb.WriteString(strings.Join(innerProj, ", "))
		if err := compileBaseFromJoinWhere(&sb); err != nil {
			return "", nil, nil, err
		}
		sb.WriteString(") ")
		sb.WriteString(liftPlan.GroupAlias)
	} else {
		if err := compileBaseFromJoinWhere(&sb); err != nil {
			return "", nil, nil, err
		}
	}

	// Phase 5: Compile GROUP BY, HAVING, ORDER BY, OFFSET, FETCH in exact SQL text order.
	if len(core.GroupBy) > 0 {
		groupParts := make([]string, len(core.GroupBy))
		for i, g := range core.GroupBy {
			gv, err := compileOracleValueExpr(g, outerScope, 0, sc.bb, true, false)
			if err != nil {
				return "", nil, nil, err
			}
			groupParts[i] = gv.RawSQL
		}
		sb.WriteString(" GROUP BY ")
		sb.WriteString(strings.Join(groupParts, ", "))
	}

	if core.Having != nil {
		havingSQL, err := compileOraclePredExpr(core.Having, outerScope, 0, sc.bb)
		if err != nil {
			return "", nil, nil, err
		}
		sb.WriteString(" HAVING ")
		sb.WriteString(havingSQL)
	}

	var outerFmtOrderParts []string
	if len(core.OrderBy) > 0 {
		orderParts := make([]string, 0, len(core.OrderBy))
		for _, ord := range core.OrderBy {
			var ordExpr string
			outerOrdIdx := -1
			if colRef, ok := ord.Expr.(*sqlsplit.OracleColRefExpr); ok && colRef.Ref.Qualifier.Name == "" {
				colName := colRef.Ref.Column.Name
				if aliasAmbiguous[colName] {
					return "", nil, nil, dto.NewAppError(dto.ErrInvalidArgument,
						fmt.Sprintf("ORDER BY 中的列别名 %q 存在歧义", colName), "")
				}
				if mapped, found := aliasMap[colName]; found {
					if !mapped.Sortable {
						return "", nil, nil, dto.NewAppError(dto.ErrUnsupported, mapped.UnsupportedReason, "")
					}
					if wrapDistinctFormat {
						ordExpr = fmt.Sprintf(`"d%d"`, mapped.ColIdx)
						outerOrdIdx = mapped.ColIdx
					} else if mapped.IsPlainColumn {
						if core.Distinct {
							ordExpr = mapped.ProjExprSQL
						} else {
							ordExpr = mapped.RawExprSQL
						}
					} else {
						// Use projected output alias so computed/aggregate/bound expressions never duplicate binds or hit ORA-01791.
						ordExpr = mapped.QuotedOutAlias
					}
				} else {
					cv, err := compileOracleValueExpr(ord.Expr, outerScope, 0, sc.bb, false, true)
					if err != nil {
						return "", nil, nil, err
					}
					if wrapDistinctFormat {
						colIdx, isProj := projectedRawToIdx[cv.RawSQL]
						if !isProj {
							return "", nil, nil, dto.NewAppError(dto.ErrInvalidArgument,
								fmt.Sprintf("SELECT DISTINCT 的 ORDER BY 列 %q 必须出现在 SELECT 投影列表中", colName), "")
						}
						ordExpr = fmt.Sprintf(`"d%d"`, colIdx)
						outerOrdIdx = colIdx
					} else if core.Distinct {
						proj, isProj := projectedRawToProj[cv.RawSQL]
						if !isProj {
							return "", nil, nil, dto.NewAppError(dto.ErrInvalidArgument,
								fmt.Sprintf("SELECT DISTINCT 的 ORDER BY 列 %q 必须出现在 SELECT 投影列表中", colName), "")
						}
						ordExpr = proj
					} else {
						ordExpr = cv.RawSQL
					}
				}
			} else {
				// Direct qualified column, aggregate, arithmetic, or CASE expression in ORDER BY.
				if wrapDistinctFormat {
					if colIdx, matched := projectedCanonicalToIdx[canonicalValueExprKey(ord.Expr, outerScope)]; matched {
						tmpBB := &oracleBindBuilder{}
						if _, err := compileOracleValueExpr(ord.Expr, outerScope, 0, tmpBB, true, true); err != nil {
							return "", nil, nil, err
						}
						ordExpr = fmt.Sprintf(`"d%d"`, colIdx)
						outerOrdIdx = colIdx
					} else {
						tmpBB := &oracleBindBuilder{}
						cv, err := compileOracleValueExpr(ord.Expr, outerScope, 0, tmpBB, true, true)
						if err != nil {
							return "", nil, nil, err
						}
						colIdx, isProj := projectedRawToIdx[cv.RawSQL]
						if !isProj {
							return "", nil, nil, dto.NewAppError(dto.ErrInvalidArgument,
								"SELECT DISTINCT 的 ORDER BY 表达式必须出现在 SELECT 投影列表中", "")
						}
						ordExpr = fmt.Sprintf(`"d%d"`, colIdx)
						outerOrdIdx = colIdx
					}
				} else if core.Distinct {
					if alias, matched := projectedCanonicalToAlias[canonicalValueExprKey(ord.Expr, outerScope)]; matched {
						// Still validate columns/sortability without emitting duplicate binds.
						tmpBB := &oracleBindBuilder{}
						if _, err := compileOracleValueExpr(ord.Expr, outerScope, 0, tmpBB, true, true); err != nil {
							return "", nil, nil, err
						}
						ordExpr = alias
					} else {
						cv, err := compileOracleValueExpr(ord.Expr, outerScope, 0, sc.bb, true, true)
						if err != nil {
							return "", nil, nil, err
						}
						proj, isProj := projectedRawToProj[cv.RawSQL]
						if !isProj {
							return "", nil, nil, dto.NewAppError(dto.ErrInvalidArgument,
								"SELECT DISTINCT 的 ORDER BY 表达式必须出现在 SELECT 投影列表中", "")
						}
						ordExpr = proj
					}
				} else {
					cv, err := compileOracleValueExpr(ord.Expr, outerScope, 0, sc.bb, true, true)
					if err != nil {
						return "", nil, nil, err
					}
					ordExpr = cv.RawSQL
				}
			}
			dirSuffix := " ASC"
			if ord.Desc {
				dirSuffix = " DESC"
			}
			if ord.Nulls != "" {
				dirSuffix += " NULLS " + ord.Nulls
			}
			orderParts = append(orderParts, ordExpr+dirSuffix)
			if wrapDistinctFormat && outerOrdIdx >= 0 {
				outerFmtOrderParts = append(outerFmtOrderParts, fmt.Sprintf(`%s."d%d"%s`, distinctFmtAlias, outerOrdIdx, dirSuffix))
			}
		}
		sb.WriteString(" ORDER BY ")
		sb.WriteString(strings.Join(orderParts, ", "))
	}

	if core.Limit.HasOffset {
		sb.WriteString(" OFFSET ")
		sb.WriteString(sc.bb.bindArg(core.Limit.Offset))
		sb.WriteString(" ROWS")
	}
	if core.Limit.HasFetch {
		sb.WriteString(" FETCH NEXT ")
		sb.WriteString(sc.bb.bindArg(core.Limit.Fetch))
		sb.WriteString(" ROWS ONLY")
	}

	if wrapDistinctFormat {
		var wrapped strings.Builder
		wrapped.WriteString("SELECT ")
		wrapped.WriteString(strings.Join(outerFmtProjParts, ", "))
		wrapped.WriteString(" FROM (")
		wrapped.WriteString(sb.String())
		wrapped.WriteString(") ")
		wrapped.WriteString(distinctFmtAlias)
		if len(outerFmtOrderParts) > 0 {
			wrapped.WriteString(" ORDER BY ")
			wrapped.WriteString(strings.Join(outerFmtOrderParts, ", "))
		}
		return wrapped.String(), outSpecs, outNames, nil
	}

	return sb.String(), outSpecs, outNames, nil
}

func (sc *oracleSelectCompiler) compileDualSelectCore(core *sqlsplit.OracleSelectCore, isCTE bool) (string, []oracleColumnSpec, []string, error) {
	proj := make([]string, 0, len(core.Items))
	outSpecs := make([]oracleColumnSpec, 0, len(core.Items))
	outNames := make([]string, 0, len(core.Items))

	reservedAliases := make(map[string]bool)
	for _, it := range core.Items {
		if it.Alias.Name != "" {
			reservedAliases[it.Alias.Name] = true
		}
	}
	internalAliasSeq := 0
	nextInternalColAlias := func() string {
		for {
			name := fmt.Sprintf("c%d", internalAliasSeq)
			internalAliasSeq++
			if !reservedAliases[name] {
				reservedAliases[name] = true
				return `"` + name + `"`
			}
		}
	}
	emittedSQLAliases := make(map[string]bool)
	needsUniqueAliases := isCTE || core.Limit.HasOffset || core.Limit.HasFetch

	for idx, item := range core.Items {
		bareNull := false
		if _, isLit := item.Expr.(*sqlsplit.OracleLiteralExpr); !isLit {
			bareNull = true
		}
		cv, exprSQL, err := compileProjectedOracleValueExpr(item.Expr, nil, 0, sc.bb, bareNull, isCTE)
		if err != nil {
			return "", nil, nil, err
		}
		outName := item.Alias.Name
		if outName == "" {
			outName = defaultOracleExprLabel(item.Expr, cv.Spec, idx)
		}
		var emitAlias string
		switch {
		case isCTE:
			emitAlias = nextInternalColAlias()
		case item.Alias.Name != "":
			qAlias, err := quoteOracleIdent(item.Alias.Name)
			if err != nil {
				return "", nil, nil, err
			}
			emitAlias = qAlias
		case needsUniqueAliases:
			emitAlias = nextInternalColAlias()
		}
		if emitAlias != "" {
			if emittedSQLAliases[emitAlias] {
				emitAlias = nextInternalColAlias()
			}
			emittedSQLAliases[emitAlias] = true
			exprSQL += " AS " + emitAlias
		}
		proj = append(proj, exprSQL)
		outSpecs = append(outSpecs, cv.Spec)
		outNames = append(outNames, outName)
	}

	var sb strings.Builder
	sb.WriteString("SELECT ")
	sb.WriteString(strings.Join(proj, ", "))
	sb.WriteString(" FROM SYS.DUAL")
	if core.Limit.HasOffset {
		sb.WriteString(" OFFSET ")
		sb.WriteString(sc.bb.bindArg(core.Limit.Offset))
		sb.WriteString(" ROWS")
	}
	if core.Limit.HasFetch {
		sb.WriteString(" FETCH NEXT ")
		sb.WriteString(sc.bb.bindArg(core.Limit.Fetch))
		sb.WriteString(" ROWS ONLY")
	}
	return sb.String(), outSpecs, outNames, nil
}

func defaultOracleExprLabel(expr sqlsplit.OracleValueExpr, spec oracleColumnSpec, idx int) string {
	switch e := expr.(type) {
	case *sqlsplit.OracleColRefExpr:
		if spec.Detail.Name != "" {
			return spec.Detail.Name
		}
		return e.Ref.Column.Name
	case *sqlsplit.OracleLiteralExpr:
		if e.Literal.Text == "" {
			return fmt.Sprintf("EXPR_%d", idx+1)
		}
		return e.Literal.Text
	case *sqlsplit.OracleAggExpr:
		if e.Star {
			return "COUNT(*)"
		}
		if col, ok := e.Arg.(*sqlsplit.OracleColRefExpr); ok {
			if e.Distinct {
				return fmt.Sprintf("%s(DISTINCT %s)", e.Func, col.Ref.Column.Name)
			}
			return fmt.Sprintf("%s(%s)", e.Func, col.Ref.Column.Name)
		}
		return fmt.Sprintf("%s_%d", e.Func, idx+1)
	default:
		return fmt.Sprintf("EXPR_%d", idx+1)
	}
}

func canonicalLenStr(s string) string {
	return fmt.Sprintf("%d:%s", len(s), s)
}

func canonicalResolvedColKey(entryIdx int, colName string) string {
	return fmt.Sprintf("COL(%d:%s)", entryIdx, canonicalLenStr(colName))
}

func canonicalValueExprKey(expr sqlsplit.OracleValueExpr, scope *oracleQueryScope) string {
	if expr == nil {
		return "NIL"
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleColRefExpr:
		if scope != nil {
			if entryIdx, colName, ok := scope.resolveColumnIdentity(e.Ref); ok {
				return canonicalResolvedColKey(entryIdx, colName)
			}
		}
		return fmt.Sprintf("UNRESOLVED_COL(%s,%s)", canonicalLenStr(e.Ref.Qualifier.Name), canonicalLenStr(e.Ref.Column.Name))
	case *sqlsplit.OracleLiteralExpr:
		return fmt.Sprintf("LIT(%d:%s)", e.Literal.Kind, canonicalLenStr(e.Literal.Text))
	case *sqlsplit.OracleUnaryExpr:
		return fmt.Sprintf("UN(%s:%s)", canonicalLenStr(e.Op), canonicalValueExprKey(e.Expr, scope))
	case *sqlsplit.OracleBinaryExpr:
		return fmt.Sprintf("BIN(%s:%s,%s)", canonicalLenStr(e.Op), canonicalValueExprKey(e.Left, scope), canonicalValueExprKey(e.Right, scope))
	case *sqlsplit.OracleAggExpr:
		return fmt.Sprintf("AGG(%s:%v:%v:%s)", canonicalLenStr(e.Func), e.Star, e.Distinct, canonicalValueExprKey(e.Arg, scope))
	case *sqlsplit.OracleCaseExpr:
		var sb strings.Builder
		sb.WriteString("CASE(")
		sb.WriteString(canonicalValueExprKey(e.Operand, scope))
		sb.WriteString(fmt.Sprintf(":%d:[", len(e.Whens)))
		for i, w := range e.Whens {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("W(")
			sb.WriteString(canonicalPredKey(w.Cond, scope))
			sb.WriteByte(',')
			sb.WriteString(canonicalValueExprKey(w.Match, scope))
			sb.WriteByte(',')
			sb.WriteString(canonicalValueExprKey(w.Then, scope))
			sb.WriteByte(')')
		}
		sb.WriteString("]:")
		sb.WriteString(canonicalValueExprKey(e.Else, scope))
		sb.WriteByte(')')
		return sb.String()
	default:
		return "UNKNOWN_VAL"
	}
}

func canonicalPredKey(expr sqlsplit.OracleExpr, scope *oracleQueryScope) string {
	if expr == nil {
		return "NIL"
	}
	switch e := expr.(type) {
	case *sqlsplit.OracleLogicalExpr:
		return fmt.Sprintf("LOG(%s:%s,%s)", canonicalLenStr(e.Op), canonicalPredKey(e.Left, scope), canonicalPredKey(e.Right, scope))
	case *sqlsplit.OracleNotExpr:
		return "NOT(" + canonicalPredKey(e.Expr, scope) + ")"
	case *sqlsplit.OracleIsNullExpr:
		return fmt.Sprintf("ISNULL(%v:%s)", e.Not, canonicalValueExprKey(e.Expr, scope))
	case *sqlsplit.OracleCompareExpr:
		return fmt.Sprintf("CMP(%s:%s,%s)", canonicalLenStr(e.Op), canonicalValueExprKey(e.Left, scope), canonicalValueExprKey(e.Right, scope))
	case *sqlsplit.OracleInExpr:
		parts := make([]string, len(e.Items))
		for i, it := range e.Items {
			parts[i] = canonicalValueExprKey(it, scope)
		}
		return fmt.Sprintf("IN(%v:%s:%d:[%s])", e.Not, canonicalValueExprKey(e.Expr, scope), len(parts), strings.Join(parts, ","))
	case *sqlsplit.OracleBetweenExpr:
		return fmt.Sprintf("BTW(%v:%s,%s,%s)", e.Not, canonicalValueExprKey(e.Expr, scope), canonicalValueExprKey(e.Low, scope), canonicalValueExprKey(e.High, scope))
	case *sqlsplit.OracleLikeExpr:
		hasEsc := e.Escape != nil
		esc := ""
		if hasEsc {
			esc = e.Escape.Text
		}
		return fmt.Sprintf("LIKE(%v:%s,%s,%v:%s)", e.Not, canonicalValueExprKey(e.Expr, scope), canonicalValueExprKey(e.Pattern, scope), hasEsc, canonicalLenStr(esc))
	default:
		return "UNKNOWN_PRED"
	}
}
