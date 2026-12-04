package oracle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

// oracleReadOnlyRetryDelay waits past Oracle's 1-second OBJ$.MTIME / SMON_SCN_TIME
// granularity after CREATE/TRUNCATE DDL before retrying a SET TRANSACTION READ ONLY snapshot
// that failed with ORA-01466. oracleReadOnlyMaxRetries bounds consecutive retries (up to
// 4 retries = 5 total attempts) to clear Oracle's 2-3s post-DDL ORA-01466 window.
var oracleReadOnlyRetryDelay = 1100 * time.Millisecond

const oracleReadOnlyMaxRetries = 4

func isOracleTableDefChangedErr(err error) bool {
	var oraErr *network.OracleError
	return errors.As(err, &oraErr) && oraErr.ErrCode == 1466
}

// BrowseTable implements driver.TableBrowser by delegating to BrowseTableAtomic so
// metadata verification, column type checks, and row retrieval always share one
// SET TRANSACTION READ ONLY snapshot.
func (c *Conn) BrowseTable(ctx context.Context, req dto.BrowseTableRequest, _ dto.TableEditability) (*dto.BrowseTableResponse, error) {
	return c.BrowseTableAtomic(ctx, req, c.readOnly)
}

// BrowseTableAtomic reads verified ordinary table metadata, checks every column's
// read-only scalar support, validates optional FilterWhere & SortColumn, and fetches
// one live page via OFFSET :n ROWS FETCH NEXT :m ROWS ONLY inside a read-only transaction.
func (c *Conn) BrowseTableAtomic(ctx context.Context, req dto.BrowseTableRequest, clientReadOnly bool) (*dto.BrowseTableResponse, error) {
	if err := c.checkRoute(req.Database); err != nil {
		return nil, err
	}
	if req.Table == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "必须指定表名", "")
	}
	owner := req.Schema
	if owner == "" {
		owner = c.currentSchema()
	}

	page := req.Page
	if page < 1 {
		page = 1
	}
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = 200
	}
	if pageSize > 5000 {
		pageSize = 5000
	}
	if page > 1 && int64(page-1) > math.MaxInt64/int64(pageSize) {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "分页偏移量超出允许范围", "")
	}
	offset := int64(page-1) * int64(pageSize)
	fetchCount := int64(pageSize + 1)

	var filterAST sqlsplit.OracleExpr
	if trimmedFilter := strings.TrimSpace(req.FilterWhere); trimmedFilter != "" {
		parsed, err := sqlsplit.ParseOracleRestrictedWhere(trimmedFilter)
		if err != nil {
			return nil, oracleParseErrorToAppError(err)
		}
		filterAST = parsed
	}

	var resp *dto.BrowseTableResponse
	err := c.use(ctx, func(physCtx context.Context) error {
		var (
			r   *dto.BrowseTableResponse
			err error
		)
		for attempt := 0; ; attempt++ {
			r, err = c.browseTableInTx(physCtx, owner, req, clientReadOnly, page, pageSize, offset, fetchCount, filterAST)
			if err == nil || !isOracleTableDefChangedErr(err) || c.closed.Load() || attempt >= oracleReadOnlyMaxRetries {
				break
			}
			// CREATE/TRUNCATE TABLE updates OBJ$.MTIME and SMON_SCN_TIME with 1-second+
			// granularity, so a SET TRANSACTION READ ONLY snapshot opened immediately after
			// DDL can fail with ORA-01466 for 2-3 seconds. Wait past each tick (respecting
			// outer ctx.Done()) and retry inside a fresh SET TRANSACTION READ ONLY transaction
			// so single-snapshot consistency between metadata, TableIdentity, and rows holds.
			if waitErr := waitOracleReadOnlyRetry(ctx); waitErr != nil {
				return waitErr
			}
			if c.closed.Load() {
				return net.ErrClosed
			}
		}
		if err != nil {
			return err
		}
		resp = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (c *Conn) browseTableInTx(
	ctx context.Context,
	owner string,
	req dto.BrowseTableRequest,
	clientReadOnly bool,
	page, pageSize int,
	offset, fetchCount int64,
	filterAST sqlsplit.OracleExpr,
) (resp *dto.BrowseTableResponse, retErr error) {
	tx, err := c.beginReadOnlyTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if tx != nil {
			if rbErr := c.rollbackReadOnlyTx(tx); rbErr != nil {
				retErr = rbErr
			}
		}
	}()

	effectiveRO := clientReadOnly || c.readOnly
	meta, err := c.loadTableMeta(ctx, tx, owner, req.Table, effectiveRO, false)
	if err != nil {
		return nil, err
	}
	if err := c.applyOracleWriteEditability(ctx, tx, meta, effectiveRO); err != nil {
		return nil, err
	}
	identity, err := c.buildOracleTableIdentity(ctx, tx, meta)
	if err != nil {
		return nil, err
	}
	if err := checkAllTableColumnsSupported(meta); err != nil {
		return nil, err
	}
	if len(meta.Columns) == 0 {
		return nil, dto.NewAppError(dto.ErrNotFound, "表不含可见列或当前账号无权查看", "")
	}

	qOwner, err := quoteOracleIdent(meta.Owner)
	if err != nil {
		return nil, err
	}
	qTable, err := quoteOracleIdent(meta.Name)
	if err != nil {
		return nil, err
	}

	projParts := make([]string, len(meta.Columns))
	cols := make([]dto.ColumnMeta, len(meta.Columns))
	for i, spec := range meta.Columns {
		qCol, err := quoteOracleIdent(spec.Detail.Name)
		if err != nil {
			return nil, err
		}
		projParts[i] = spec.projectionExpr(oracleTableAlias+"."+qCol) + " AS " + qCol
		cols[i] = dto.ColumnMeta{
			Name:         spec.Detail.Name,
			DatabaseType: spec.Detail.ColumnType,
			Kind:         spec.ValueKind,
			Nullable:     spec.Detail.Nullable,
			IsPrimaryKey: spec.Detail.IsPrimaryKey,
		}
	}

	var orderParts []string
	var orderCols []string
	seenOrder := make(map[string]bool)
	if req.SortColumn != "" {
		idx, ok := meta.ColumnByName[req.SortColumn]
		if !ok {
			return nil, dto.NewAppError(dto.ErrInvalidArgument,
				fmt.Sprintf("排序列 %q 在表 %q.%q 中不存在", req.SortColumn, meta.Owner, meta.Name), "")
		}
		spec := meta.Columns[idx]
		if !spec.Supported || !spec.Sortable {
			return nil, dto.NewAppError(dto.ErrUnsupported, spec.UnsupportedReason, "")
		}
		qSort, err := quoteOracleIdent(spec.Detail.Name)
		if err != nil {
			return nil, err
		}
		dir := "ASC"
		if strings.EqualFold(req.SortDir, "desc") {
			dir = "DESC"
		}
		orderParts = append(orderParts, oracleTableAlias+"."+qSort+" "+dir)
		orderCols = append(orderCols, spec.Detail.Name)
		seenOrder[spec.Detail.Name] = true
	}
	browseKeyCols := meta.SortableKeyColumns
	if len(browseKeyCols) == 0 && meta.Editability.RowIdentity != dto.RowIdentityNone {
		browseKeyCols = meta.Editability.KeyColumns
	}
	for _, k := range browseKeyCols {
		if seenOrder[k] {
			continue
		}
		qKey, err := quoteOracleIdent(k)
		if err != nil {
			return nil, err
		}
		orderParts = append(orderParts, oracleTableAlias+"."+qKey+" ASC")
		orderCols = append(orderCols, k)
		seenOrder[k] = true
	}

	bb := &oracleBindBuilder{}
	var sb strings.Builder
	sb.WriteString("SELECT ")
	sb.WriteString(strings.Join(projParts, ", "))
	sb.WriteString(" FROM ")
	sb.WriteString(qOwner)
	sb.WriteByte('.')
	sb.WriteString(qTable)
	sb.WriteByte(' ')
	sb.WriteString(oracleTableAlias)

	if filterAST != nil {
		whereSQL, err := compileOracleWhereExpr(filterAST, meta, bb)
		if err != nil {
			return nil, err
		}
		sb.WriteString(" WHERE ")
		sb.WriteString(whereSQL)
	}
	if len(orderParts) > 0 {
		sb.WriteString(" ORDER BY ")
		sb.WriteString(strings.Join(orderParts, ", "))
	}
	sb.WriteString(" OFFSET ")
	sb.WriteString(bb.bindArg(offset))
	sb.WriteString(" ROWS FETCH NEXT ")
	sb.WriteString(bb.bindArg(fetchCount))
	sb.WriteString(" ROWS ONLY")
	querySQL := sb.String()

	start := time.Now()
	rows, err := tx.QueryContext(ctx, querySQL, bb.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	resultRows := make([][]dto.CellValue, 0, pageSize)
	hasMore := false
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		for i := range vals {
			vals[i] = nil
		}
		if scanErr := rows.Scan(ptrs...); scanErr != nil {
			return nil, scanErr
		}
		if len(resultRows) == pageSize {
			hasMore = true
			break
		}
		row := make([]dto.CellValue, len(cols))
		for i, col := range cols {
			row[i] = decodeOracleCell(col, vals[i], nil)
		}
		resultRows = append(resultRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	cur := tx
	tx = nil
	if err := c.rollbackReadOnlyTx(cur); err != nil {
		return nil, err
	}

	stableOrderUsed := len(browseKeyCols) > 0
	return &dto.BrowseTableResponse{
		Columns:         cols,
		Rows:            resultRows,
		Page:            page,
		PageSize:        pageSize,
		HasMore:         hasMore,
		TotalKnown:      false,
		TotalRows:       0,
		DurationMs:      time.Since(start).Milliseconds(),
		ExecutedSQL:     querySQL,
		StableOrderUsed: stableOrderUsed,
		OrderColumns:    orderCols,
		Editability:     meta.Editability,
		TableIdentity:   identity,
	}, nil
}
