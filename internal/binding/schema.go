package binding

import (
	"context"

	"hesper/internal/dto"
	"hesper/internal/service"
)

// SchemaBinding is the Wails v3 boundary adapter for object explorer and metadata lookup.
type SchemaBinding struct {
	svc *service.SchemaService
}

func NewSchemaBinding(svc *service.SchemaService) *SchemaBinding {
	return &SchemaBinding{svc: svc}
}

func (b *SchemaBinding) ListDatabases(ctx context.Context, connID string) ([]dto.DatabaseInfo, error) {
	return b.svc.ListDatabases(ctx, connID)
}

func (b *SchemaBinding) ListSchemas(ctx context.Context, connID, db string) ([]string, error) {
	return b.svc.ListSchemas(ctx, connID, db)
}

func (b *SchemaBinding) ListSchemaInfos(ctx context.Context, connID, db string) ([]dto.SchemaInfo, error) {
	return b.svc.ListSchemaInfos(ctx, connID, db)
}

func (b *SchemaBinding) ListTables(ctx context.Context, connID, db, schema string) ([]dto.TableSummary, error) {
	return b.svc.ListTables(ctx, connID, db, schema)
}

func (b *SchemaBinding) ListViews(ctx context.Context, connID, db, schema string) ([]dto.ObjectSummary, error) {
	return b.svc.ListViews(ctx, connID, db, schema)
}

func (b *SchemaBinding) ListSequences(ctx context.Context, connID, db, schema string) ([]dto.ObjectSummary, error) {
	return b.svc.ListSequences(ctx, connID, db, schema)
}

func (b *SchemaBinding) GetTableDetail(ctx context.Context, connID, db, schema, table string) (*dto.TableDetail, error) {
	return b.svc.GetTableDetail(ctx, connID, db, schema, table)
}

func (b *SchemaBinding) GetTableDDL(ctx context.Context, connID, db, schema, table string) (string, error) {
	return b.svc.GetTableDDL(ctx, connID, db, schema, table)
}

func (b *SchemaBinding) GetViewDefinition(ctx context.Context, connID, db, schema, view string) (dto.ViewDefinition, error) {
	return b.svc.GetViewDefinition(ctx, connID, db, schema, view)
}

func (b *SchemaBinding) FetchCompletionCatalog(ctx context.Context, connID, db, schema string) (*dto.CompletionCatalog, error) {
	return b.svc.FetchCompletionCatalog(ctx, connID, db, schema)
}

func (b *SchemaBinding) PreviewCleanup(ctx context.Context, req dto.CleanupPreviewRequest) (dto.CleanupPreview, error) {
	return b.svc.PreviewCleanup(ctx, req)
}

func (b *SchemaBinding) TruncateTables(ctx context.Context, req dto.TruncateTablesRequest) (dto.MigrationReport, error) {
	return b.svc.TruncateTables(ctx, req)
}

func (b *SchemaBinding) TruncateTablesWithSSHSecret(
	ctx context.Context,
	req dto.TruncateTablesRequest,
	sshSecret string,
	saveSecret bool,
) (dto.MigrationReport, error) {
	return b.svc.TruncateTablesWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *SchemaBinding) DropObjects(ctx context.Context, req dto.DropObjectsRequest) (dto.MigrationReport, error) {
	return b.svc.DropObjects(ctx, req)
}

func (b *SchemaBinding) DropObjectsWithSSHSecret(
	ctx context.Context,
	req dto.DropObjectsRequest,
	sshSecret string,
	saveSecret bool,
) (dto.MigrationReport, error) {
	return b.svc.DropObjectsWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *SchemaBinding) VerifyCleanupTargets(ctx context.Context, req dto.CleanupVerifyRequest) (dto.CleanupVerifyResult, error) {
	return b.svc.VerifyCleanupTargets(ctx, req)
}

func (b *SchemaBinding) VerifyCleanupTargetsWithSSHSecret(
	ctx context.Context,
	req dto.CleanupVerifyRequest,
	sshSecret string,
	saveSecret bool,
) (dto.CleanupVerifyResult, error) {
	return b.svc.VerifyCleanupTargetsWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *SchemaBinding) VerifyDropTargets(ctx context.Context, req dto.DropVerifyRequest) (dto.DropVerifyResult, error) {
	return b.svc.VerifyDropTargets(ctx, req)
}

func (b *SchemaBinding) VerifyDropTargetsWithSSHSecret(
	ctx context.Context,
	req dto.DropVerifyRequest,
	sshSecret string,
	saveSecret bool,
) (dto.DropVerifyResult, error) {
	return b.svc.VerifyDropTargetsWithSSHSecret(ctx, req, sshSecret, saveSecret)
}
