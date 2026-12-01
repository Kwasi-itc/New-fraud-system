package httpapi

import (
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

func registerAdaptationRoutes(v1 *auth.RouteGroup, assist handlers.AdaptationHandler) {
	base := "/tenants/:tenantId/adaptation"
	for _, path := range []string{"/summary", "/run-requests", "/run-requests/:requestId", "/runs", "/runs/:runId", "/runs/:runId/events", "/runs/:runId/attempts", "/runs/:runId/proposals", "/observations", "/runs/:runId/observations/:observationId", "/runs/:runId/observations/:observationId/evidence", "/runs/:runId/observations/:observationId/evidence/:evidenceId", "/proposals", "/proposals/:proposalId", "/proposals/:proposalId/feedback"} {
		v1.GET(base+path, auth.Policy{Capability: "adaptation:read", PrincipalType: auth.PrincipalUser}, assist.Handle)
	}
	v1.POST(base+"/run-requests", auth.Policy{Capability: "adaptation:run", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.POST(base+"/proposals/:proposalId/feedback", auth.Policy{Capability: "adaptation:review", PrincipalType: auth.PrincipalUser}, assist.Handle)
	v1.POST(base+"/proposals/:proposalId/approve-draft", auth.Policy{Capability: "adaptation:approve", PrincipalType: auth.PrincipalUser}, assist.Handle)
}
