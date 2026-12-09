package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

// TestDashboardRoutesDocumented: the dashboard route is in openapi.yaml with
// the same method, its policy is decisions:read for human principals, and
// every Dashboard schema reference resolves.
func TestDashboardRoutesDocumented(t *testing.T) {
	var spec struct {
		Paths      map[string]map[string]any `yaml:"paths"`
		Components struct {
			Schemas map[string]any `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := authtest.DomainRouter(engine)
	registerDashboardRoutes(router.Group("/v1"), handlers.DashboardHandler{})
	param := regexp.MustCompile(`:([A-Za-z]+)`)
	routes := engine.Routes()
	if len(routes) != 1 {
		t.Fatalf("%d dashboard routes registered, want 1", len(routes))
	}
	for _, r := range routes {
		path := param.ReplaceAllString(r.Path, "{$1}")
		ops, ok := spec.Paths[path]
		if !ok {
			t.Fatalf("%s %s is not documented", r.Method, path)
		}
		if _, ok := ops[strings.ToLower(r.Method)]; !ok {
			t.Errorf("%s %s: method not documented", r.Method, path)
		}
	}
	for _, p := range router.Inventory() {
		if p.Capability != service.CapabilityDecisionsRead || p.PrincipalType != platformauth.PrincipalUser {
			t.Errorf("%s %s policy = %+v, want decisions:read for users", p.Method, p.Path, p.Policy)
		}
	}
	ref := regexp.MustCompile(`#/components/schemas/(Dashboard[A-Za-z]*)`)
	found := 0
	for _, m := range ref.FindAllStringSubmatch(string(openAPISpec), -1) {
		found++
		if _, ok := spec.Components.Schemas[m[1]]; !ok {
			t.Errorf("unresolved reference %s", m[0])
		}
	}
	if found == 0 {
		t.Error("no Dashboard schema is referenced")
	}
}

// TestDashboardRouteStubFailsClosed: without a database the route is only
// declared in the test inventory, and it answers 503 after authentication.
func TestDashboardRouteStubFailsClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	served := map[string]bool{}
	NewRouter(logger, nil, RouterConfig{PolicyObserver: func(routes []platformauth.RoutePolicy) {
		for _, route := range routes {
			served[route.Method+" "+route.Path] = true
		}
	}})
	if served["GET /v1/tenants/:tenantId/dashboard/decision-activity"] {
		t.Error("NewRouter without a database declared the dashboard route")
	}
	engine := gin.New()
	engine.GET("/probe", routeUnavailable, handlers.DashboardHandler{}.DecisionActivity)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/probe", nil))
	var body map[string]any
	if w.Code != http.StatusServiceUnavailable || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("stub = %d %s", w.Code, w.Body.String())
	}
}
