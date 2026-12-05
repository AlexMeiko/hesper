package binding

import (
	"context"

	"hesper/internal/dto"
	"hesper/internal/service"
)

// SchemaDiffBinding is the thin Wails v3 boundary adapter for read-only 5-engine Schema Diff.
type SchemaDiffBinding struct {
	svc *service.SchemaDiffService
}

func NewSchemaDiffBinding(svc *service.SchemaDiffService) *SchemaDiffBinding {
	return &SchemaDiffBinding{svc: svc}
}

func (b *SchemaDiffBinding) CompareSchemas(ctx context.Context, req dto.SchemaDiffRequest) (*dto.SchemaDiffResult, error) {
	return b.svc.CompareSchemas(ctx, req)
}
