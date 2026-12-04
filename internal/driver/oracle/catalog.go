package oracle

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/dto"
)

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
		SELECT DISTINCT v.owner FROM SYS.ALL_VIEWS v
		JOIN SYS.ALL_USERS u ON u.username = v.owner
		WHERE u.oracle_maintained = 'N'
		UNION SELECT SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM SYS.DUAL
	) ORDER BY owner`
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

func (c *Conn) ListViews(ctx context.Context, db, owner string) ([]dto.ObjectSummary, error) {
	if err := c.checkRoute(db); err != nil {
		return nil, err
	}
	if owner == "" {
		owner = c.identity.Schema
	}
	var views []dto.ObjectSummary
	err := c.use(ctx, func(ctx context.Context) error {
		rows, err := c.session.QueryContext(ctx,
			"SELECT view_name FROM SYS.ALL_VIEWS WHERE owner = :1 ORDER BY view_name", owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			view := dto.ObjectSummary{Database: c.route, Schema: owner, Kind: "view"}
			if err := rows.Scan(&view.Name); err != nil {
				return err
			}
			views = append(views, view)
		}
		return rows.Err()
	})
	return views, err
}

const maxViewDDL = 1 << 20 // Oracle CLOB character units. Checked before transfer.

// This fixed dictionary query never executes the contents of the view. The
// length prefix refers to the same CLOB as the text, even during concurrent DDL.
const viewDDLQuery = `WITH FUNCTION bounded_view_ddl(v VARCHAR2, o VARCHAR2, lim NUMBER) RETURN CLOB IS
	doc CLOB;
	n INTEGER;
BEGIN
	doc := SYS.DBMS_METADATA.GET_DDL('VIEW', v, o);
	n := SYS.DBMS_LOB.GETLENGTH(doc);
	IF n IS NULL OR n > lim THEN
		RAISE_APPLICATION_ERROR(-20001, 'view declaration exceeds display limit');
	END IF;
	RETURN TO_CLOB(TO_CHAR(n, 'FM9999999990') || CHR(10)) || doc;
END;
SELECT bounded_view_ddl(:1, :2, :3) FROM SYS.DUAL`

func (c *Conn) readViewDDL(ctx context.Context, owner, view string, limit int) (string, error) {
	var value string
	if err := c.session.QueryRowContext(ctx, viewDDLQuery, view, owner, limit).Scan(&value); err != nil {
		return "", err
	}
	header, ddl, ok := strings.Cut(value, "\n")
	want, err := strconv.Atoi(header)
	if !ok || err != nil || want < 1 || want > limit || !utf8.ValidString(ddl) {
		return "", dto.NewAppError(dto.ErrUnsupported, "未能完整读取 Oracle 视图声明", "")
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
		return "", dto.NewAppError(dto.ErrUnsupported, "Oracle 视图声明长度核对失败", "")
	}
	return ddl, nil
}

func (c *Conn) readViewBody(ctx context.Context, owner, view string) (string, error) {
	const query = `SELECT text_length, text_vc, LENGTH(text_vc), LENGTHB(text_vc),
		SYS_CONTEXT('USERENV', 'LANGUAGE')
		FROM SYS.ALL_VIEWS WHERE owner = :1 AND view_name = :2`
	var n int
	var value sql.NullString
	var chars, bytes sql.NullInt64
	var language string
	err := c.session.QueryRowContext(ctx, query, owner, view).Scan(&n, &value, &chars, &bytes, &language)
	if errors.Is(err, sql.ErrNoRows) {
		return "", dto.NewAppError(dto.ErrNotFound, "视图不存在或当前账号无权查看", "")
	}
	if err != nil {
		return "", err
	}
	// TEXT_VC has a 4000-byte ceiling. Equal character count proves that
	// no suffix is missing for single-byte text. On AL32UTF8, a source of
	// at most 1000 units fits even if TEXT_LENGTH were expressed in chars.
	complete := n > 0 && value.Valid && chars.Valid && bytes.Valid &&
		utf8.ValidString(value.String) && int64(utf8.RuneCountInString(value.String)) == chars.Int64 &&
		((int64(n) == chars.Int64 && chars.Int64 == bytes.Int64) ||
			(strings.HasSuffix(language, ".AL32UTF8") && n <= 1000 &&
				int64(len(value.String)) == bytes.Int64 && (int64(n) == bytes.Int64 || int64(n) == chars.Int64)))
	if !complete {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前账号无法读取完整视图声明，也无法核实查询正文完整性", "")
	}
	return value.String, nil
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
		text, err := c.readViewDDL(ctx, owner, view, maxViewDDL)
		if err == nil {
			result = dto.ViewDefinition{Kind: "ddl", Text: text}
			return nil
		}
		var oraErr *network.OracleError
		if !allowBody || !errors.As(err, &oraErr) || (oraErr.ErrCode != 31603 && oraErr.ErrCode != 1031) {
			return err
		}
		text, err = c.readViewBody(ctx, owner, view)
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
	result, err := c.viewDefinition(ctx, db, owner, name, false)
	return result.Text, err
}

func viewOnly() *dto.AppError {
	return dto.NewAppError(dto.ErrUnsupported, "此 Oracle 连接目前只提供视图声明浏览", "")
}

func (*Conn) ListTables(context.Context, string, string) ([]dto.TableSummary, error) {
	return nil, viewOnly()
}
func (*Conn) GetTableDetail(context.Context, string, string, string) (*dto.TableDetail, error) {
	return nil, viewOnly()
}
func (*Conn) InspectTableEditability(context.Context, string, string, string, bool) (dto.TableEditability, error) {
	return dto.TableEditability{}, viewOnly()
}
func (*Conn) FetchCompletionCatalog(context.Context, string, string) (*dto.CompletionCatalog, error) {
	return nil, viewOnly()
}
