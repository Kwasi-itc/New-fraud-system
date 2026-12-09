package httpapi

import (
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

func registerAdaptationRoutes(v1 *auth.RouteGroup, assist handlers.AdaptationHandler) {
	base := "/tenants/:tenantId/adaptation"
	for _, path := range []string{"/reference-options", "/summary", "/run-requests", "/run-requests/:requestId", "/runs", "/runs/:runId", "/runs/:runId/events", "/runs/:runId/attempts", "/runs/:runId/proposals", "/observations", "/runs/:runId/observations/:observationId", "/runs/:runId/observations/:observationId/evidence", "/runs/:runId/observations/:observationId/evidence/:evidenceId", "/proposals", "/proposals/:proposalId", "/proposals/:proposalId/feedback"} {
		v1.GET(base+path, auth.Policy{Capability: "adaptation:read", PrincipalType: auth.PrincipalUser}, assist.Handle)
	}
	v1.POST(base+"/run-requests", auth.Policy{Capability: "adaptation:run", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.POST(base+"/proposals/:proposalId/feedback", auth.Policy{Capability: "adaptation:review", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.POST(base+"/proposals/:proposalId/approve-draft", auth.Policy{Capability: "adaptation:approve", PrincipalType: auth.PrincipalUser}, assist.Handle)
	// Tenant setup suggestions: item review and section apply.
	v1.POST(base+"/proposals/:proposalId/setup-items/:itemId/decision", auth.Policy{Capability: "adaptation:review", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.POST(base+"/proposals/:proposalId/setup-apply", auth.Policy{Capability: "adaptation:approve", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.GET(base+"/settings", auth.Policy{Capability: "adaptation:read", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.GET(base+"/settings/events", auth.Policy{Capability: "adaptation:read", PrincipalType: auth.PrincipalUser}, assist.Handle)
	// Per-tenant opt-in for model calls. Enabling sends tenant data to an
	// external model provider, so changing it needs the administrator
	// capability for approving sensitive data access (service.SettingsChangeCapability).
	v1.PUT(base+"/settings", auth.Policy{Capability: service.SettingsChangeCapability, PrincipalType: auth.PrincipalUser}, assist.Handle)
}
