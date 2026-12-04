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

// Query parses stmt.SQL through the full-token restricted Oracle SELECT parser,
// verifies the target object and columns against the dictionary inside a
// SET TRANSACTION READ ONLY transaction, and streams lossless rows.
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

	var meta *oracleTableMeta
	if !ast.IsDual {
		owner := ast.Table.Owner.Name
		if owner == "" {
			owner = c.currentSchema()
		}
		meta, err = c.loadTableMeta(physicalCtx, tx, owner, ast.Table.Table.Name, true, false)
		if err != nil {
			return failCleanup(tx, nil, err)
		}
	}

	compiled, err := compileRestrictedSelect(ast, meta)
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

// --- Parameterized SQL Compiler for Restricted SELECT & WHERE ---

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

func (b *oracleBindBuilder) bindLiteral(lit sqlsplit.OracleLiteral) (string, error) {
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

func compileOracleWhereExpr(expr sqlsplit.OracleExpr, meta *oracleTableMeta, bb *oracleBindBuilder) (string, error) {
	if expr == nil {
		return "", nil
	}
	resolveCol := func(ref sqlsplit.OracleColRef) (string, oracleColumnSpec, error) {
		idx, ok := meta.ColumnByName[ref.Column.Name]
		if !ok {
			return "", oracleColumnSpec{}, dto.NewAppError(dto.ErrInvalidArgument,
				fmt.Sprintf("表 %q.%q 中不存在列 %q", meta.Owner, meta.Name, ref.Column.Name), "")
		}
		spec := meta.Columns[idx]
		if !spec.Supported {
			return "", oracleColumnSpec{}, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
		}
		qCol, err := quoteOracleIdent(spec.Detail.Name)
		if err != nil {
			return "", oracleColumnSpec{}, err
		}
		return oracleTableAlias + "." + qCol, spec, nil
	}

	switch e := expr.(type) {
	case *sqlsplit.OracleLogicalExpr:
		left, err := compileOracleWhereExpr(e.Left, meta, bb)
		if err != nil {
			return "", err
		}
		right, err := compileOracleWhereExpr(e.Right, meta, bb)
		if err != nil {
			return "", err
		}
		return "(" + left + " " + e.Op + " " + right + ")", nil

	case *sqlsplit.OracleNotExpr:
		inner, err := compileOracleWhereExpr(e.Expr, meta, bb)
		if err != nil {
			return "", err
		}
		return "(NOT (" + inner + "))", nil

	case *sqlsplit.OracleIsNullExpr:
		colSQL, _, err := resolveCol(e.Column)
		if err != nil {
			return "", err
		}
		if e.Not {
			return colSQL + " IS NOT NULL", nil
		}
		return colSQL + " IS NULL", nil

	case *sqlsplit.OracleCompareExpr:
		colSQL, _, err := resolveCol(e.Column)
		if err != nil {
			return "", err
		}
		rhs, err := bb.bindLiteral(e.Literal)
		if err != nil {
			return "", err
		}
		return colSQL + " " + e.Op + " " + rhs, nil

	case *sqlsplit.OracleInExpr:
		colSQL, _, err := resolveCol(e.Column)
		if err != nil {
			return "", err
		}
		parts := make([]string, len(e.Literals))
		for i, lit := range e.Literals {
			p, err := bb.bindLiteral(lit)
			if err != nil {
				return "", err
			}
			parts[i] = p
		}
		kw := "IN"
		if e.Not {
			kw = "NOT IN"
		}
		return fmt.Sprintf("%s %s (%s)", colSQL, kw, strings.Join(parts, ", ")), nil

	case *sqlsplit.OracleBetweenExpr:
		colSQL, _, err := resolveCol(e.Column)
		if err != nil {
			return "", err
		}
		low, err := bb.bindLiteral(e.Low)
		if err != nil {
			return "", err
		}
		high, err := bb.bindLiteral(e.High)
		if err != nil {
			return "", err
		}
		kw := "BETWEEN"
		if e.Not {
			kw = "NOT BETWEEN"
		}
		return fmt.Sprintf("%s %s %s AND %s", colSQL, kw, low, high), nil

	case *sqlsplit.OracleLikeExpr:
		colSQL, _, err := resolveCol(e.Column)
		if err != nil {
			return "", err
		}
		pat, err := bb.bindLiteral(e.Pattern)
		if err != nil {
			return "", err
		}
		kw := "LIKE"
		if e.Not {
			kw = "NOT LIKE"
		}
		if e.Escape != nil {
			esc, err := bb.bindLiteral(*e.Escape)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s %s %s ESCAPE %s", colSQL, kw, pat, esc), nil
		}
		return fmt.Sprintf("%s %s %s", colSQL, kw, pat), nil

	default:
		return "", dto.NewAppError(dto.ErrUnsupported, "不支持的 WHERE 谓词节点", "")
	}
}

func checkAllTableColumnsSupported(meta *oracleTableMeta) error {
	var unsupported []string
	for _, spec := range meta.Columns {
		if !spec.Supported {
			label := spec.BaseType
			if spec.Virtual {
				label = "VIRTUAL " + label
			}
			unsupported = append(unsupported, fmt.Sprintf("%s (%s)", spec.Detail.Name, label))
		}
	}
	if len(unsupported) > 0 {
		return dto.NewAppError(dto.ErrUnsupported,
			fmt.Sprintf("表 %q.%q 包含受限只读模式暂不支持直接读取的列: %s；请改选普通标量列",
				meta.Owner, meta.Name, strings.Join(unsupported, ", ")),
			"")
	}
	return nil
}

func compileRestrictedSelect(ast *sqlsplit.OracleRestrictedSelect, meta *oracleTableMeta) (*compiledOracleQuery, error) {
	bb := &oracleBindBuilder{}

	if ast.IsDual {
		var proj []string
		cols := make([]dto.ColumnMeta, 0, len(ast.Items))
		for _, item := range ast.Items {
			lit := *item.Literal
			exprSQL, err := bb.bindLiteral(lit)
			if err != nil {
				return nil, err
			}
			name := item.Alias.Name
			if name == "" {
				name = lit.Text
			}
			if item.Alias.Name != "" {
				qAlias, err := quoteOracleIdent(item.Alias.Name)
				if err != nil {
					return nil, err
				}
				exprSQL += " AS " + qAlias
			}
			proj = append(proj, exprSQL)

			cm := dto.ColumnMeta{Name: name, Nullable: lit.Kind == sqlsplit.OracleLitNull}
			switch lit.Kind {
			case sqlsplit.OracleLitNumber:
				cm.DatabaseType = "NUMBER"
				cm.Kind = dto.KindDecimal
			case sqlsplit.OracleLitString:
				cm.DatabaseType = "VARCHAR2"
				cm.Kind = dto.KindString
			case sqlsplit.OracleLitBool:
				cm.DatabaseType = "BOOLEAN"
				cm.Kind = dto.KindBool
			case sqlsplit.OracleLitDate:
				cm.DatabaseType = "DATE"
				cm.Kind = dto.KindDateTime
			case sqlsplit.OracleLitTimestamp:
				cm.DatabaseType = "TIMESTAMP"
				cm.Kind = dto.KindDateTime
			default:
				cm.DatabaseType = "VARCHAR2"
				cm.Kind = dto.KindNull
			}
			cols = append(cols, cm)
		}
		var sb strings.Builder
		sb.WriteString("SELECT ")
		sb.WriteString(strings.Join(proj, ", "))
		sb.WriteString(" FROM SYS.DUAL")
		if ast.Limit.HasOffset {
			sb.WriteString(" OFFSET ")
			sb.WriteString(bb.bindArg(ast.Limit.Offset))
			sb.WriteString(" ROWS")
		}
		if ast.Limit.HasFetch {
			sb.WriteString(" FETCH NEXT ")
			sb.WriteString(bb.bindArg(ast.Limit.Fetch))
			sb.WriteString(" ROWS ONLY")
		}
		return &compiledOracleQuery{SQL: sb.String(), Args: bb.args, Columns: cols}, nil
	}

	if meta == nil || !meta.IsOrdinaryTable {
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

	var projParts []string
	var cols []dto.ColumnMeta
	aliasToCol := make(map[string]string)
	aliasAmbiguous := make(map[string]bool)
	projectedColExpr := make(map[string]string)

	for _, item := range ast.Items {
		switch item.Kind {
		case sqlsplit.OracleSelectCountStar:
			name := "COUNT(*)"
			exprSQL := "COUNT(*)"
			if item.Alias.Name != "" {
				name = item.Alias.Name
				qAlias, err := quoteOracleIdent(name)
				if err != nil {
					return nil, err
				}
				exprSQL += " AS " + qAlias
			}
			projParts = append(projParts, exprSQL)
			cols = append(cols, dto.ColumnMeta{
				Name:         name,
				DatabaseType: "NUMBER",
				Kind:         dto.KindBigInt,
				Nullable:     false,
			})

		case sqlsplit.OracleSelectStar:
			if err := checkAllTableColumnsSupported(meta); err != nil {
				return nil, err
			}
			for _, spec := range meta.Columns {
				qCol, err := quoteOracleIdent(spec.Detail.Name)
				if err != nil {
					return nil, err
				}
				exprSQL := spec.projectionExpr(oracleTableAlias + "." + qCol)
				projParts = append(projParts, exprSQL+" AS "+qCol)
				projectedColExpr[spec.Detail.Name] = exprSQL
				if prev, exists := aliasToCol[spec.Detail.Name]; exists && prev != spec.Detail.Name {
					aliasAmbiguous[spec.Detail.Name] = true
				} else {
					aliasToCol[spec.Detail.Name] = spec.Detail.Name
				}
				cols = append(cols, dto.ColumnMeta{
					Name:         spec.Detail.Name,
					DatabaseType: spec.Detail.ColumnType,
					Kind:         spec.ValueKind,
					Nullable:     spec.Detail.Nullable,
					IsPrimaryKey: spec.Detail.IsPrimaryKey,
				})
			}

		case sqlsplit.OracleSelectColumn:
			idx, ok := meta.ColumnByName[item.Column.Name]
			if !ok {
				return nil, dto.NewAppError(dto.ErrInvalidArgument,
					fmt.Sprintf("表 %q.%q 中不存在列 %q", meta.Owner, meta.Name, item.Column.Name), "")
			}
			spec := meta.Columns[idx]
			if !spec.Supported {
				return nil, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
			}
			qCol, err := quoteOracleIdent(spec.Detail.Name)
			if err != nil {
				return nil, err
			}
			outName := spec.Detail.Name
			if item.Alias.Name != "" {
				outName = item.Alias.Name
			}
			if prev, exists := aliasToCol[outName]; exists && prev != spec.Detail.Name {
				aliasAmbiguous[outName] = true
			} else {
				aliasToCol[outName] = spec.Detail.Name
			}
			qOut, err := quoteOracleIdent(outName)
			if err != nil {
				return nil, err
			}
			exprSQL := spec.projectionExpr(oracleTableAlias + "." + qCol)
			projParts = append(projParts, exprSQL+" AS "+qOut)
			projectedColExpr[spec.Detail.Name] = exprSQL
			cols = append(cols, dto.ColumnMeta{
				Name:         outName,
				DatabaseType: spec.Detail.ColumnType,
				Kind:         spec.ValueKind,
				Nullable:     spec.Detail.Nullable,
				IsPrimaryKey: spec.Detail.IsPrimaryKey,
			})
		default:
			return nil, dto.NewAppError(dto.ErrUnsupported, "不支持的 SELECT 投影项", "")
		}
	}

	var sb strings.Builder
	sb.WriteString("SELECT ")
	if ast.Distinct {
		sb.WriteString("DISTINCT ")
	}
	sb.WriteString(strings.Join(projParts, ", "))
	sb.WriteString(" FROM ")
	sb.WriteString(qOwner)
	sb.WriteByte('.')
	sb.WriteString(qTable)
	sb.WriteByte(' ')
	sb.WriteString(oracleTableAlias)

	if ast.Where != nil {
		whereSQL, err := compileOracleWhereExpr(ast.Where, meta, bb)
		if err != nil {
			return nil, err
		}
		sb.WriteString(" WHERE ")
		sb.WriteString(whereSQL)
	}

	if len(ast.OrderBy) > 0 {
		orderParts := make([]string, 0, len(ast.OrderBy))
		for _, ord := range ast.OrderBy {
			colName := ord.Column.Column.Name
			var idx int
			var ok bool
			if ord.Column.Qualifier.Name == "" {
				if aliasAmbiguous[colName] {
					return nil, dto.NewAppError(dto.ErrInvalidArgument,
						fmt.Sprintf("ORDER BY 中的列别名 %q 存在歧义", colName), "")
				}
				if mapped, found := aliasToCol[colName]; found {
					idx, ok = meta.ColumnByName[mapped]
				} else {
					idx, ok = meta.ColumnByName[colName]
				}
			} else {
				idx, ok = meta.ColumnByName[colName]
			}
			if !ok {
				return nil, dto.NewAppError(dto.ErrInvalidArgument,
					fmt.Sprintf("ORDER BY 中的列 %q 在表 %q.%q 中不存在", colName, meta.Owner, meta.Name), "")
			}
			spec := meta.Columns[idx]
			if !spec.Supported || !spec.Sortable {
				return nil, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
			}
			qCol, err := quoteOracleIdent(spec.Detail.Name)
			if err != nil {
				return nil, err
			}
			ordExpr := oracleTableAlias + "." + qCol
			if ast.Distinct {
				// Oracle requires ORDER BY expressions under SELECT DISTINCT to match a projected expression.
				projExpr, isProj := projectedColExpr[spec.Detail.Name]
				if !isProj {
					return nil, dto.NewAppError(dto.ErrInvalidArgument,
						fmt.Sprintf("SELECT DISTINCT 的 ORDER BY 列 %q 必须出现在 SELECT 投影列表中", spec.Detail.Name), "")
				}
				ordExpr = projExpr
			}
			if ord.Desc {
				ordExpr += " DESC"
			} else {
				ordExpr += " ASC"
			}
			if ord.Nulls != "" {
				ordExpr += " NULLS " + ord.Nulls
			}
			orderParts = append(orderParts, ordExpr)
		}
		sb.WriteString(" ORDER BY ")
		sb.WriteString(strings.Join(orderParts, ", "))
	}

	if ast.Limit.HasOffset {
		sb.WriteString(" OFFSET ")
		sb.WriteString(bb.bindArg(ast.Limit.Offset))
		sb.WriteString(" ROWS")
	}
	if ast.Limit.HasFetch {
		sb.WriteString(" FETCH NEXT ")
		sb.WriteString(bb.bindArg(ast.Limit.Fetch))
		sb.WriteString(" ROWS ONLY")
	}

	return &compiledOracleQuery{
		SQL:     sb.String(),
		Args:    bb.args,
		Columns: cols,
	}, nil
}
