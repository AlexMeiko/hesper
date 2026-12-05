package binding

import (
	"context"

	"hesper/internal/dto"
	"hesper/internal/service"
)

// ERBinding is the thin Wails v3 boundary adapter for read-only 5-engine ER Graph inspection.
type ERBinding struct {
	svc *service.ERService
}

func NewERBinding(svc *service.ERService) *ERBinding {
	return &ERBinding{svc: svc}
}

func (b *ERBinding) GetSchemaERGraph(ctx context.Context, req dto.ERGraphRequest) (*dto.ERGraphResult, error) {
	return b.svc.GetSchemaERGraph(ctx, req)
}
