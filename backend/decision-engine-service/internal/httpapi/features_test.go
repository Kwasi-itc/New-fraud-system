package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// The tenant feature read is tenant-scoped, user-only, readable by rule
// authors, and exposes exactly the documented booleans.
func TestTenantFeaturesRoutePolicyAndShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var routes []platformauth.RoutePolicy
	NewRouter(slog.Default(), nil, RouterConfig{PolicyObserver: func(p []platformauth.RoutePolicy) { routes = p }})
	found := false
	for _, r := range routes {
		if r.Method == http.MethodGet && r.Path == "/v1/tenants/:tenantId/features" {
			found = true
			if r.Policy.Capability != "scenarios:read" || r.Policy.PrincipalType != platformauth.PrincipalUser {
				t.Fatalf("policy %+v", r.Policy)
			}
		}
	}
	if !found {
		t.Fatal("GET /v1/tenants/:tenantId/features is not registered")
	}

	engine := gin.New()
	engine.GET("/f", handlers.FeaturesHandler{Features: handlers.TenantFeatures{StatisticalFunctions: true, NetworkOwnerLookup: true}}.Get)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/f", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "private") {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
	var body struct {
		Features map[string]any `json:"features"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(body.Features))
	for k, v := range body.Features {
		if _, ok := v.(bool); !ok {
			t.Fatalf("feature %s is not a boolean: %v", k, v)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{ast_eval.FeatureAnomalyScoring, ast_eval.FeatureGeoIP, "monitors", ast_eval.FeatureNetworkOwnerLookup, ast_eval.FeatureStatisticalFunctions}
	sort.Strings(want)
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("feature keys %v, want %v", keys, want)
	}
	if body.Features["statistical_functions"] != true || body.Features["anomaly_scoring"] != false {
		t.Fatalf("values %v", body.Features)
	}
}

// Every requires_feature value in the catalogue is a key of the feature read.
func TestCatalogueFeaturesAreServed(t *testing.T) {
	raw, _ := json.Marshal(handlers.TenantFeatures{})
	var served map[string]bool
	_ = json.Unmarshal(raw, &served)
	for _, fn := range ast_eval.SupportedFunctionCatalog() {
		if fn.RequiresFeature == "" {
			continue
		}
		if _, ok := served[fn.RequiresFeature]; !ok {
			t.Errorf("%s requires feature %q, which GET /features does not serve", fn.Name, fn.RequiresFeature)
		}
	}
}
