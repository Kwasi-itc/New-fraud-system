package httpapi

import (
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

// TestRulePerformanceRoutesDocumented: both rule performance routes are in
// openapi.yaml with the same method, and every RulePerformance*/CaseDisposition*
// reference resolves.
func TestRulePerformanceRoutesDocumented(t *testing.T) {
	var spec struct {
		Paths      map[string]map[string]any `yaml:"paths"`
		Components struct {
			Schemas    map[string]any `yaml:"schemas"`
			Parameters map[string]any `yaml:"parameters"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := authtest.DomainRouter(engine)
	registerRulePerformanceRoutes(router.Group("/v1"), handlers.RulePerformanceHandler{})
	param := regexp.MustCompile(`:([A-Za-z]+)`)
	routes := engine.Routes()
	if len(routes) != 2 {
		t.Fatalf("%d rule performance routes registered, want 2", len(routes))
	}
	for _, r := range routes {
		path := param.ReplaceAllString(r.Path, "{$1}")
		ops, ok := spec.Paths[path]
		if !ok {
			t.Errorf("%s %s is not documented", r.Method, path)
			continue
		}
		if _, ok := ops[strings.ToLower(r.Method)]; !ok {
			t.Errorf("%s %s: method not documented", r.Method, path)
		}
	}
	ref := regexp.MustCompile(`#/components/(schemas|parameters)/((?:RulePerformance|CaseDisposition)[A-Za-z]*)`)
	for _, m := range ref.FindAllStringSubmatch(string(openAPISpec), -1) {
		table := spec.Components.Schemas
		if m[1] == "parameters" {
			table = spec.Components.Parameters
		}
		if _, ok := table[m[2]]; !ok {
			t.Errorf("unresolved reference %s", m[0])
		}
	}
}
