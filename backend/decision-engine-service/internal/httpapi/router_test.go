package httpapi

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestClientScenarioAuthoringRoutesRemainDraftOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var routes []platformauth.RoutePolicy
	NewRouter(slog.Default(), nil, RouterConfig{
		PolicyObserver: func(policies []platformauth.RoutePolicy) { routes = policies },
	})
	byKey := make(map[string]platformauth.Policy, len(routes))
	for _, route := range routes {
		byKey[route.Method+" "+route.Path] = route.Policy
	}

	clientAuthoring := []string{
		"POST /v1/tenants/:tenantId/scenarios",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/iterations",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/draft",
		"PUT /v1/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/validate",
	}
	for _, key := range clientAuthoring {
		policy, ok := byKey[key]
		if !ok || policy.Capability != "scenarios:write" || policy.PrincipalType != "" {
			t.Errorf("%s must allow capability-authorized clients, got %+v (present=%v)", key, policy, ok)
		}
	}

	humanOnly := []string{
		"DELETE /v1/tenants/:tenantId/scenarios/:scenarioId",
		"PUT /v1/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/rules/:ruleId",
		"GET /v1/tenants/:tenantId/test-runs/:testRunId/decision-data-by-score",
		"GET /v1/tenants/:tenantId/scenarios/:scenarioId/recurring-schedule",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/iterations/:iterationId/commit",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/publications/preparation",
		"POST /v1/tenants/:tenantId/scenarios/:scenarioId/publications",
		"GET /v1/tenants/:tenantId/async-decision-executions/:executionId",
	}
	for _, key := range humanOnly {
		policy, ok := byKey[key]
		if !ok || policy.PrincipalType != platformauth.PrincipalUser {
			t.Errorf("%s must remain human-only, got %+v (present=%v)", key, policy, ok)
		}
		clientStatus := byKey["GET /v1/tenants/:tenantId/client-async-decision-executions/:executionId"]
		if clientStatus.PrincipalType != platformauth.PrincipalClient || clientStatus.Capability != "decisions:evaluate" {
			t.Errorf("client execution status requires a client with decisions:evaluate, got %+v", clientStatus)
		}
	}
}

func TestRouterHealthz(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	router := NewRouter(slog.Default(), nil, RouterConfig{

		AllowedOrigins:        []string{"http://localhost:3000"},
		DataModelServiceURL:   "http://example.com",
		IngestionServiceURL:   "http://example.com",
		TenantDataReadMode:    "ingestion_http",
		HTTPClientTimeout:     time.Second,
		AggregatePushdownMode: "enabled",
	})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouterExposesRuntimeMetricsEndpoint(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	verifier, token := authtest.HumanIdentity(t, uuid.New(), "metrics:read")
	router := NewRouter(slog.Default(), nil, RouterConfig{Verifier: verifier,

		AllowedOrigins:        []string{"http://localhost:3000"},
		DataModelServiceURL:   "http://example.com",
		IngestionServiceURL:   "http://example.com",
		TenantDataReadMode:    "ingestion_http",
		HTTPClientTimeout:     time.Second,
		AggregatePushdownMode: "enabled",
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/admin/runtime-metrics", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouterRequiresAuthTokenWhenConfigured(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	router := NewRouter(slog.Default(), nil, RouterConfig{

		AllowedOrigins:        []string{"http://localhost:3000"},
		DataModelServiceURL:   "http://example.com",
		IngestionServiceURL:   "http://example.com",
		TenantDataReadMode:    "direct_db",
		HTTPClientTimeout:     time.Second,
		AggregatePushdownMode: "enabled",
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/admin/runtime-metrics", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

// The analyst training-exclusion routes are declared only when their dedicated
// capabilities exist in the shared catalog; when they do, every route is
// user-only with the read or write capability.
func TestTrainingExclusionRoutesFollowCapabilityRegistration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var routes []platformauth.RoutePolicy
	NewRouter(slog.Default(), nil, RouterConfig{
		PolicyObserver: func(policies []platformauth.RoutePolicy) { routes = policies },
	})
	want := map[string]string{
		"GET /v1/tenants/:tenantId/training-exclusions":                       service.CapabilityTrainingExclusionsRead,
		"GET /v1/tenants/:tenantId/training-exclusions/:exclusionId":          service.CapabilityTrainingExclusionsRead,
		"POST /v1/tenants/:tenantId/training-exclusions":                      service.CapabilityTrainingExclusionsWrite,
		"POST /v1/tenants/:tenantId/training-exclusions/account-periods":      service.CapabilityTrainingExclusionsWrite,
		"POST /v1/tenants/:tenantId/training-exclusions/:exclusionId/reverse": service.CapabilityTrainingExclusionsWrite,
	}
	got := map[string]platformauth.Policy{}
	for _, route := range routes {
		if strings.Contains(route.Path, "training-exclusions") {
			got[route.Method+" "+route.Path] = route.Policy
		}
	}
	if !service.TrainingExclusionCapabilitiesRegistered() {
		if len(got) != 0 {
			t.Fatalf("training exclusion routes served without registered capabilities: %v", got)
		}
		t.Log("training-exclusions:read/write are not registered in platform-auth; analyst API not served")
		return
	}
	for key, capability := range want {
		policy, ok := got[key]
		if !ok || policy.Capability != capability || policy.PrincipalType != platformauth.PrincipalUser {
			t.Errorf("%s = %+v (present %v)", key, policy, ok)
		}
	}
}

func TestCaseTrainingStateRoutePolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var routes []platformauth.RoutePolicy
	NewRouter(slog.Default(), nil, RouterConfig{
		PolicyObserver: func(policies []platformauth.RoutePolicy) { routes = policies },
	})
	for _, route := range routes {
		if route.Method == "POST" && route.Path == "/internal/case-training-state" {
			if route.Capability != service.CapabilityTrainingExclusionsCaseEvents || route.PrincipalType != platformauth.PrincipalService || !route.BodyTenant {
				t.Fatalf("policy = %+v", route.Policy)
			}
			return
		}
	}
	t.Fatal("POST /internal/case-training-state is not registered")
}
