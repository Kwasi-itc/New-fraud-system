package service

import (
	"context"

	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/access"
	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/ports"
	"github.com/google/uuid"
)

// CaseCountService serves the bounded open-case counts used by the live
// dashboard (GET /v1/tenants/{tenantId}/case-counts).
type CaseCountService struct {
	Counts ports.CaseCountRepository
}

// OpenCaseCounts counts the open cases the caller can read: human users of
// the tenant only; administrators (cases:access-all) count every inbox,
// other users the inboxes they are members of, as the case queue does.
func (s CaseCountService) OpenCaseCounts(ctx context.Context, tenant uuid.UUID) (casepkg.OpenCaseCounts, error) {
	if err := requireIDs(tenant); err != nil {
		return casepkg.OpenCaseCounts{}, err
	}
	p, err := access.Tenant(ctx, tenant)
	if err != nil {
		return casepkg.OpenCaseCounts{}, err
	}
	if p.Kind != access.User {
		return casepkg.OpenCaseCounts{}, casepkg.ErrForbidden
	}
	user := p.Subject
	if p.Admin {
		user = ""
	}
	open, unassigned, err := s.Counts.OpenCaseCounts(ctx, tenant, user, casepkg.OpenCaseCountCap+1)
	if err != nil {
		return casepkg.OpenCaseCounts{}, err
	}
	out := casepkg.OpenCaseCounts{Open: open, Unassigned: unassigned, Cap: casepkg.OpenCaseCountCap}
	if open > casepkg.OpenCaseCountCap {
		out.Open, out.Capped = casepkg.OpenCaseCountCap, true
	}
	if unassigned > casepkg.OpenCaseCountCap {
		out.Unassigned, out.Capped = casepkg.OpenCaseCountCap, true
	}
	return out, nil
}
