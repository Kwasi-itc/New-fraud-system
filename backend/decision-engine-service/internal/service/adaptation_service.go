package service

import (
	"context"
	"encoding/json"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
)

type AdaptationService struct{ Reader a.Reader }

func (s AdaptationService) List(ctx context.Context, tenant string, f a.Filter) (a.Page, error) {
	return s.Reader.List(ctx, tenant, f)
}
func (s AdaptationService) Detail(ctx context.Context, tenant string, f a.Filter) (json.RawMessage, error) {
	return s.Reader.Detail(ctx, tenant, f)
}
