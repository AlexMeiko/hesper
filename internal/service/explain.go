package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/session"
	"hesper/internal/sqlsplit"
)

func oracleExplainUnsupportedErr() *dto.AppError {
	return dto.NewAppError(
		dto.ErrUnsupported,
		"Oracle 受限只读模式不支持 EXPLAIN 执行计划: Oracle EXPLAIN PLAN 可能写入 PLAN_TABLE",
		"Oracle EXPLAIN PLAN may write to PLAN_TABLE and is disabled in restricted read-only mode",
	)
}

// ExplainSQL analyzes a single read-only SQL query using plan-only EXPLAIN on a Track A metadata
// connection so it never executes data-modifying statements or disturbs an active Track B tab transaction.
func (s *QueryService) ExplainSQL(ctx context.Context, req dto.ExplainSQLRequest) (*dto.ExplainResult, error) {
	connID := strings.TrimSpace(req.ConnectionID)
	if connID == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "连接 ID 不能为空", "")
	}
	if strings.TrimSpace(req.SQL) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "SQL 内容不能为空", "")
	}
	runMode := strings.TrimSpace(req.RunMode)
	switch runMode {
	case "", "current", "all", "selection":
	default:
		return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("不支持的 EXPLAIN 执行模式: %s", runMode), "")
	}

	// Fast-fail Oracle before dialing or acquiring a connection: Oracle EXPLAIN PLAN may write PLAN_TABLE.
	if s.repo != nil {
		if ent, rerr := s.repo.GetConnection(ctx, connID); rerr == nil && ent != nil {
			if dto.EngineType(ent.Driver) == dto.EngineOracle {
				return nil, oracleExplainUnsupportedErr()
			}
		}
	}

	var result *dto.ExplainResult
	startedAt := time.Now()
	err := s.sessMgr.WithMetaConn(ctx, connID, req.Database, func(conn driver.Conn) error {
		fact, ferr := conn.ServerFact(ctx)
		if ferr != nil {
			return ferr
		}
		engine := fact.DetectedType
		if engine == "" {
			engine = conn.Dialect()
		}
		caps := conn.Capabilities(fact.ServerVersion)
		if !caps.SupportsExplain {
			if engine == dto.EngineOracle || conn.Dialect() == dto.EngineOracle {
				return oracleExplainUnsupportedErr()
			}
			return dto.NewAppError(
				dto.ErrUnsupported,
				fmt.Sprintf("当前数据库引擎 (%s) 不支持 EXPLAIN 执行计划", engine),
				"",
			)
		}
		explainer, ok := conn.(driver.QueryExplainer)
		if !ok {
			if engine == dto.EngineOracle || conn.Dialect() == dto.EngineOracle {
				return oracleExplainUnsupportedErr()
			}
			return dto.NewAppError(
				dto.ErrUnsupported,
				fmt.Sprintf("当前驱动 (%s) 未实现安全 EXPLAIN 执行计划分析", engine),
				"",
			)
		}

		dialect := explainDialectForEngine(engine)
		stmtSQL, valErr := selectAndValidateExplainStatement(req.SQL, runMode, req.CursorOffset, dialect)
		if valErr != nil {
			return valErr
		}

		schema := strings.TrimSpace(req.Schema)
		var (
			res  *dto.ExplainResult
			eerr error
		)
		if engine == dto.EnginePostgres && schema == "" {
			if tabID := strings.TrimSpace(req.TabID); tabID != "" {
				if ts, exists := s.sessMgr.GetTabSession(tabID); exists && ts.ConnectionID() == connID {
					// Atomically read Track B tab session state purely in memory (ZERO queries on Track B).
					info, pathSig := ts.InfoAndSearchPath()
					sameDB := req.Database == "" || !info.CurrentDBKnown || info.CurrentDB == "" || info.CurrentDB == req.Database
					if sameDB {
						spExplainer, hasSP := conn.(driver.SearchPathQueryExplainer)
						if !info.CurrentSchemaKnown || info.SessionState == dto.SessionAliveFailedTx || (hasSP && pathSig == "") {
							return dto.NewAppError(
								dto.ErrSchemaChanged,
								"当前标签页的 PostgreSQL search_path 状态未知或处于中止事务中，无法在独立分析连接上可靠复现，请使用 schema.table 限定表名或恢复会话后重试",
								fmt.Sprintf("tabId=%s sessionState=%s schemaKnown=%v hasPathSig=%v", tabID, info.SessionState, info.CurrentSchemaKnown, pathSig != ""),
							)
						}
						if pathSig != "" {
							rawSchemas := session.ParsePGEffectiveSearchPath(pathSig)
							if rawSchemas == nil {
								return dto.NewAppError(
									dto.ErrSchemaChanged,
									"无法解析当前标签页的 PostgreSQL search_path，请使用 schema.table 限定表名或重连会话后重试",
									fmt.Sprintf("tabId=%s pathSig=%q", tabID, pathSig),
								)
							}
							if hasPGTempSchema(rawSchemas) {
								return dto.NewAppError(
									dto.ErrSchemaChanged,
									"当前标签页会话包含临时表 Schema (pg_temp)，独立的只读分析连接无法复现临时表遮蔽关系，请使用 schema.table 限定表名或显式选择 Schema 后重试",
									fmt.Sprintf("tabId=%s schemas=%v", tabID, rawSchemas),
								)
							}
							if hasSP {
								orderedSchemas := preservePGSearchPathOrder(rawSchemas)
								res, eerr = spExplainer.ExplainQueryWithSearchPath(ctx, orderedSchemas, stmtSQL)
							} else {
								res, eerr = explainer.ExplainQuery(ctx, schema, stmtSQL)
							}
						}
					}
				}
			}
		}
		if res == nil && eerr == nil {
			res, eerr = explainer.ExplainQuery(ctx, schema, stmtSQL)
		}
		if eerr != nil {
			return eerr
		}
		if res == nil {
			return dto.NewAppError(dto.ErrInternal, "EXPLAIN 执行计划返回为空", "")
		}
		if res.Engine == "" {
			res.Engine = engine
		}
		if res.SQL == "" {
			res.SQL = stmtSQL
		}
		if res.DurationMs <= 0 {
			res.DurationMs = time.Since(startedAt).Milliseconds()
		}
		result = res
		return nil
	})
	if err != nil {
		return nil, wrapErr(err, dto.ErrInternal, "分析 SQL 执行计划失败")
	}
	return result, nil
}

func hasPGTempSchema(schemas []string) bool {
	for _, s := range schemas {
		if s == "pg_temp" || strings.HasPrefix(s, "pg_temp_") {
			return true
		}
	}
	return false
}

// preservePGSearchPathOrder preserves every non-empty schema in its exact original order,
// including pg_catalog (so paths like "public, pg_catalog" keep their exact resolution priority).
func preservePGSearchPathOrder(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

func explainDialectForEngine(engine dto.EngineType) sqlsplit.Dialect {
	switch engine {
	case dto.EnginePostgres:
		return sqlsplit.DialectPostgres
	case dto.EngineSQLite:
		return sqlsplit.DialectSQLite
	case dto.EngineOracle:
		return sqlsplit.DialectOracle
	default:
		return sqlsplit.DialectMySQL
	}
}

func selectAndValidateExplainStatement(rawSQL, runMode string, cursorOffset int, dialect sqlsplit.Dialect) (string, *dto.AppError) {
	allStmts := sqlsplit.Split(rawSQL, dialect)
	if len(allStmts) == 0 {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "未找到可分析的 SQL 语句", "")
	}

	var chosen sqlsplit.Statement
	if runMode == "current" {
		st, ok := sqlsplit.SelectStatementAtCursor(allStmts, cursorOffset)
		if !ok {
			return "", dto.NewAppError(dto.ErrInvalidArgument, "未找到光标处的 SQL 语句", "")
		}
		chosen = st
	} else {
		if len(allStmts) > 1 {
			return "", dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("EXPLAIN 每次仅支持分析单条查询语句，第 %d 行起包含多余语句，请选中单条 SELECT 或使用光标定位", allStmts[1].StartLine),
				"",
			)
		}
		chosen = allStmts[0]
	}

	if err := driver.ValidateExplainStatement(chosen, dialect); err != nil {
		return "", err
	}
	return chosen.Text, nil
}
