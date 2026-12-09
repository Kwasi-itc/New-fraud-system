package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

// The route inventory and this contract cover every route the service can
// serve, including the database-backed groups, which are declared with their
// production policies and a 503 terminal handler.
func TestEveryRegisteredAPIRouteRequiresSignedIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("SERVICE_AUTH_MODE", "disabled")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var inventory []platformauth.RoutePolicy
	observe := authtest.ObserveRoutePolicies(t, "decision-engine-service")
	router := newRouter(logger, nil, RouterConfig{PolicyObserver: func(routes []platformauth.RoutePolicy) {
		inventory = routes
		observe(routes)
	}}, declareDatabaseRoutes)
	authtest.AssertSignedRoutes(t, router)

	// Every route carries an explicit capability, or is explicitly public.
	byKey := map[string]platformauth.RoutePolicy{}
	for _, route := range inventory {
		byKey[route.Method+" "+route.Path] = route
		if route.Public {
			if route.Capability != "" {
				t.Errorf("%s %s is public but names capability %q", route.Method, route.Path, route.Capability)
			}
			continue
		}
		if route.Capability == "" {
			t.Errorf("%s %s has neither a capability nor a public classification", route.Method, route.Path)
		}
	}
	// The database-backed groups are present with their production policies.
	if !service.AnomalyCapabilitiesRegistered() || !service.MonitorCapabilitiesRegistered() {
		t.Fatal("anomaly/monitor capabilities are not registered in the platform-auth catalog")
	}
	for key, want := range map[string]platformauth.Policy{
		"GET /v1/tenants/:tenantId/monitors":                                                     {Capability: service.CapabilityMonitorsRead, PrincipalType: platformauth.PrincipalUser},
		"POST /v1/tenants/:tenantId/monitors":                                                    {Capability: service.CapabilityMonitorsWrite, PrincipalType: platformauth.PrincipalUser},
		"GET /v1/tenants/:tenantId/monitor-signals/summary":                                      {Capability: service.CapabilityMonitorsRead, PrincipalType: platformauth.PrincipalUser},
		"GET /v1/tenants/:tenantId/dashboard/decision-activity":                                  {Capability: service.CapabilityDecisionsRead, PrincipalType: platformauth.PrincipalUser},
		"GET /v1/tenants/:tenantId/anomaly/feature-sets":                                         {Capability: service.CapabilityAnomalyModelsRead, PrincipalType: platformauth.PrincipalUser},
		"PUT /internal/anomaly/tenants/:tenantId/models/:submissionId":                           {Capability: service.CapabilityAnomalyModelsSubmit, PrincipalType: platformauth.PrincipalService},
		"PUT /internal/workflow-authoring/tenants/:tenantId/scenarios/:scenarioId/rules/:ruleId": {Capability: "workflows:write", PrincipalType: platformauth.PrincipalUser},
		"GET /internal/screening-authoring/tenants/:tenantId/decisions/:decisionId/screenings":   {Capability: "screening:read", PrincipalType: platformauth.PrincipalUser},
	} {
		got, ok := byKey[key]
		if !ok {
			t.Errorf("%s is missing from the route inventory", key)
			continue
		}
		if got.Capability != want.Capability || got.PrincipalType != want.PrincipalType {
			t.Errorf("%s policy = %+v, want capability %q principal %q", key, got.Policy, want.Capability, want.PrincipalType)
		}
	}
}

// NewRouter (every production process) never declares database-backed routes
// it cannot serve, and a declared stub never reaches a handler without its
// dependencies: authentication still runs first, and the terminal answer is
// 503 rather than a nil dereference.
func TestDatabaseRouteStubsAreTestOnlyAndFailClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	served := map[string]bool{}
	NewRouter(logger, nil, RouterConfig{PolicyObserver: func(routes []platformauth.RoutePolicy) {
		for _, route := range routes {
			served[route.Method+" "+route.Path] = true
		}
	}})
	for _, key := range []string{
		"GET /v1/tenants/:tenantId/monitors",
		"GET /v1/tenants/:tenantId/anomaly/feature-sets",
		"GET /internal/workflow-authoring/tenants/:tenantId/scenarios/:scenarioId",
		"GET /internal/screening-authoring/tenants/:tenantId/scenarios/:scenarioId",
	} {
		if served[key] {
			t.Errorf("NewRouter without a database declared %s", key)
		}
	}

	engine := gin.New()
	engine.GET("/probe", routeUnavailable, func(c *gin.Context) { t.Error("handler after routeUnavailable ran") })
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/probe", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not served") {
		t.Fatalf("routeUnavailable = %d %s", w.Code, w.Body.String())
	}
}
