package binding

import (
	"context"

	"hesper/internal/dto"
	"hesper/internal/service"
)

// DesignerBinding is the thin Wails v3 boundary adapter for the Transparent Table Designer.
type DesignerBinding struct {
	svc *service.DesignerService
}

func NewDesignerBinding(svc *service.DesignerService) *DesignerBinding {
	return &DesignerBinding{svc: svc}
}

func (b *DesignerBinding) LoadTableDesign(ctx context.Context, connID, db, schema, table string) (*dto.TableDesignSpec, error) {
	return b.svc.LoadTableDesign(ctx, connID, db, schema, table)
}

func (b *DesignerBinding) LoadTableDesignWithSSHSecret(
	ctx context.Context,
	connID, db, schema, table, sshSecret string,
	saveSecret bool,
) (*dto.TableDesignSpec, error) {
	return b.svc.LoadTableDesignWithSSHSecret(ctx, connID, db, schema, table, sshSecret, saveSecret)
}

func (b *DesignerBinding) PreviewTableDesign(ctx context.Context, req dto.TableDesignPlanRequest) (*dto.TableDesignPlan, error) {
	return b.svc.PreviewTableDesign(ctx, req)
}

func (b *DesignerBinding) PreviewTableDesignWithSSHSecret(
	ctx context.Context,
	req dto.TableDesignPlanRequest,
	sshSecret string,
	saveSecret bool,
) (*dto.TableDesignPlan, error) {
	return b.svc.PreviewTableDesignWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *DesignerBinding) ApplyTableDesign(ctx context.Context, req dto.ApplyTableDesignRequest) (*dto.MigrationReport, error) {
	return b.svc.ApplyTableDesign(ctx, req)
}

func (b *DesignerBinding) ApplyTableDesignWithSSHSecret(
	ctx context.Context,
	req dto.ApplyTableDesignRequest,
	sshSecret string,
	saveSecret bool,
) (*dto.MigrationReport, error) {
	return b.svc.ApplyTableDesignWithSSHSecret(ctx, req, sshSecret, saveSecret)
}
