package httpapi

import (
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// registerRulePackRoutes adds the starter rule-pack routes. Imports are
// reviewed and applied through the AI Assist setup routes
// (/adaptation/proposals/:proposalId/setup-items/... and setup-apply).
func registerRulePackRoutes(v1 *auth.RouteGroup, packs handlers.RulePackHandler) {
	read := auth.Policy{Capability: service.RulePackReadCapability, PrincipalType: auth.PrincipalUser}
	base := "/tenants/:tenantId/rule-packs"
	v1.GET(base, read, packs.List)
	v1.GET(base+"/:packId", read, packs.Get)
	v1.POST(base+"/:packId/preview", read, packs.Preview)
	v1.POST(base+"/:packId/imports", auth.Policy{Capability: service.RulePackImportCapability, PrincipalType: auth.PrincipalUser}, packs.Import)
	v1.GET("/tenants/:tenantId/rule-pack-imports", auth.Policy{Capability: "adaptation:read", PrincipalType: auth.PrincipalUser}, packs.Imports)
}
