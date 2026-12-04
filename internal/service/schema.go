package service

import (
	"context"
	"errors"
	"strings"
	"sync"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/session"
)

// SchemaService uses Track A (independent metadata pool) to browse databases, schemas, tables, views,
// optional sequences, DDL, and completion catalogs without interfering with query tab sessions.
type SchemaService struct {
	sessMgr          *session.Manager
	inspectSnapshot  func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)
	prepareSSHSecret func(ctx context.Context, connID string, carrier *runtimeSSHSecret)

	cleanupMu     sync.Mutex
	activeCleanup map[string]struct{}
}

// tryAcquireCleanupScope serializes cleanup execution per (connID, effectiveDB) so a second cleanup
// request cannot overlap an already-running cleanup on the same database (e.g. if an IPC transport
// rejected on the caller side while the backend cleanup goroutine was still running).
func (s *SchemaService) tryAcquireCleanupScope(connID, database string) (func(), bool) {
	key := connID + "\x00" + database
	s.cleanupMu.Lock()
	if s.activeCleanup == nil {
		s.activeCleanup = make(map[string]struct{})
	}
	if _, busy := s.activeCleanup[key]; busy {
		s.cleanupMu.Unlock()
		return nil, false
	}
	s.activeCleanup[key] = struct{}{}
	s.cleanupMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.cleanupMu.Lock()
			delete(s.activeCleanup, key)
			s.cleanupMu.Unlock()
		})
	}, true
}

func NewSchemaService(sessMgr *session.Manager) *SchemaService {
	return &SchemaService{sessMgr: sessMgr}
}

// SetTargetSnapshotInspector wires ConnectionService.InspectTargetSnapshot so PreviewCleanup
// captures public physical target metadata without reading secrets or dialing SSH.
func (s *SchemaService) SetTargetSnapshotInspector(fn func(ctx context.Context, connID, overrideDB, schema string) (TargetSnapshotInfo, error)) {
	s.inspectSnapshot = fn
}

// SetSSHSecretPreparer wires ConnectionService.PrepareRuntimeSSHCredential for SSH-tunneled cleanup execution.
func (s *SchemaService) SetSSHSecretPreparer(fn func(ctx context.Context, connID string, carrier *runtimeSSHSecret)) {
	s.prepareSSHSecret = fn
}

func (s *SchemaService) ListDatabases(ctx context.Context, connID string) ([]dto.DatabaseInfo, error) {
	var out []dto.DatabaseInfo
	runList := func(db string) error {
		return s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
			insp, ok := conn.(driver.MetaInspector)
			if !ok {
				return dto.NewAppError(dto.ErrUnsupported, "当前驱动不支持数据库列表浏览", "")
			}
			var err error
			out, err = insp.ListDatabases(ctx)
			return err
		})
	}
	err := runList("")
	if err != nil {
		var ae *dto.AppError
		if errors.As(err, &ae) {
			if ae.SQLState == "3D000" {
				// Configured defaultDatabase was dropped (PostgreSQL invalid_catalog_name): fall back to maintenance DB.
				err = runList("postgres")
			} else if isMySQLUnknownDatabaseErr(ae) {
				// Configured defaultDatabase was dropped (MySQL/MariaDB 1049): fall back to built-in information_schema.
				err = runList("information_schema")
			}
		}
	}
	return out, wrapErr(err, dto.ErrInternal, "获取数据库列表失败")
}

func isMySQLUnknownDatabaseErr(ae *dto.AppError) bool {
	if ae == nil || ae.SQLState != "42000" {
		return false
	}
	return strings.Contains(ae.Message, "(1049)") ||
		strings.Contains(strings.ToLower(ae.Detail), "unknown database") ||
		strings.Contains(strings.ToLower(ae.Message), "unknown database")
}

func (s *SchemaService) ListSchemas(ctx context.Context, connID, db string) ([]string, error) {
	var out []string
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return nil
		}
		var err error
		out, err = insp.ListSchemas(ctx, db)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "获取 Schema 列表失败")
}

// ListSchemaInfos returns user-visible schemas with optional engine-level OIDs (e.g. PostgreSQL pg_namespace.oid)
// so the frontend can detect external drop-and-recreate under the same schema name.
func (s *SchemaService) ListSchemaInfos(ctx context.Context, connID, db string) ([]dto.SchemaInfo, error) {
	var out []dto.SchemaInfo
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		if metaInsp, ok := conn.(driver.SchemaMetadataInspector); ok {
			var err error
			out, err = metaInsp.ListSchemaInfos(ctx, db)
			return err
		}
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return nil
		}
		names, err := insp.ListSchemas(ctx, db)
		if err != nil {
			return err
		}
		out = make([]dto.SchemaInfo, len(names))
		for i, name := range names {
			out[i] = dto.SchemaInfo{Name: name}
		}
		return nil
	})
	return out, wrapErr(err, dto.ErrInternal, "获取 Schema 列表失败")
}

func (s *SchemaService) ListTables(ctx context.Context, connID, db, schema string) ([]dto.TableSummary, error) {
	var out []dto.TableSummary
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前驱动不支持表列表浏览", "")
		}
		var err error
		out, err = insp.ListTables(ctx, db, schema)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "获取数据表列表失败")
}

func (s *SchemaService) ListViews(ctx context.Context, connID, db, schema string) ([]dto.ObjectSummary, error) {
	var out []dto.ObjectSummary
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return nil
		}
		var err error
		out, err = insp.ListViews(ctx, db, schema)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "获取视图列表失败")
}

// ListSequences uses optional driver.SequenceInspector so non-sequence engines (SQLite, MySQL) are unaffected.
func (s *SchemaService) ListSequences(ctx context.Context, connID, db, schema string) ([]dto.ObjectSummary, error) {
	var out []dto.ObjectSummary
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		seqInsp, ok := conn.(driver.SequenceInspector)
		if !ok {
			return nil
		}
		var err error
		out, err = seqInsp.ListSequences(ctx, db, schema)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "获取序列列表失败")
}

func (s *SchemaService) GetTableDetail(ctx context.Context, connID, db, schema, table string) (*dto.TableDetail, error) {
	var out *dto.TableDetail
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前驱动不支持表结构浏览", "")
		}
		var err error
		out, err = insp.GetTableDetail(ctx, db, schema, table)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "获取表结构失败")
}

func (s *SchemaService) GetTableDDL(ctx context.Context, connID, db, schema, table string) (string, error) {
	var out string
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前驱动不支持 DDL 查看", "")
		}
		var err error
		out, err = insp.GetTableDDL(ctx, db, schema, table)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "获取表 DDL 失败")
}

func (s *SchemaService) FetchCompletionCatalog(ctx context.Context, connID, db, schema string) (*dto.CompletionCatalog, error) {
	var out *dto.CompletionCatalog
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		insp, ok := conn.(driver.MetaInspector)
		if !ok {
			return nil
		}
		var err error
		out, err = insp.FetchCompletionCatalog(ctx, db, schema)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "加载补全字典失败")
}

func (s *SchemaService) GetViewDefinition(ctx context.Context, connID, db, schema, view string) (dto.ViewDefinition, error) {
	var out dto.ViewDefinition
	err := s.sessMgr.WithMetaConn(ctx, connID, db, func(conn driver.Conn) error {
		reader, ok := conn.(interface {
			GetViewDefinition(context.Context, string, string, string) (dto.ViewDefinition, error)
		})
		if !ok {
			return dto.NewAppError(dto.ErrUnsupported, "当前驱动不支持读取视图声明", "")
		}
		var err error
		out, err = reader.GetViewDefinition(ctx, db, schema, view)
		return err
	})
	return out, wrapErr(err, dto.ErrInternal, "读取视图声明失败")
}
