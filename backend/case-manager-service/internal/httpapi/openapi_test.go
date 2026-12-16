package httpapi

import (
	_ "embed"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var openAPISpec []byte

// documentedRoutes is the subset of routes openapi.yaml covers. The document
// lists the remaining routes as not yet documented; this test does not
// claim coverage of them.
var documentedRoutes = []string{
	"POST /v1/tenants/{tenantId}/cases",
	"POST /internal/v1/monitor-signals",
	"GET /v1/tenants/{tenantId}/case-queue",
	"GET /v1/tenants/{tenantId}/case-counts",
	"GET /v1/tenants/{tenantId}/cases/{caseId}",
	"GET /v1/tenants/{tenantId}/cases/{caseId}/overview",
	"GET /v1/tenants/{tenantId}/cases/{caseId}/links/{kind}",
}

// TestOpenAPIDocumentedRoutesExist: every documented operation is a
// registered route with the same method, every route of the documented subset
// is in openapi.yaml, and every $ref resolves.
func TestOpenAPIDocumentedRoutesExist(t *testing.T) {
	var spec struct {
		Paths      map[string]map[string]any `yaml:"paths"`
		Components map[string]map[string]any `yaml:"components"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	engine := NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, RouterConfig{})
	param := regexp.MustCompile(`:([A-Za-z]+)`)
	registered := map[string]bool{}
	for _, r := range engine.Routes() {
		registered[r.Method+" "+param.ReplaceAllString(r.Path, "{$1}")] = true
	}
	documented := map[string]bool{}
	for path, ops := range spec.Paths {
		for method := range ops {
			documented[strings.ToUpper(method)+" "+path] = true
		}
	}
	for route := range documented {
		if !registered[route] {
			t.Errorf("documented %s is not a registered route", route)
		}
	}
	want := append([]string(nil), documentedRoutes...)
	sort.Strings(want)
	for _, route := range want {
		if !documented[route] {
			t.Errorf("%s is not documented", route)
		}
	}
	if len(documented) != len(documentedRoutes) {
		t.Errorf("openapi.yaml documents %d operations, documentedRoutes lists %d; keep them in step", len(documented), len(documentedRoutes))
	}
	ref := regexp.MustCompile(`\$ref: '#/components/([A-Za-z]+)/([A-Za-z]+)'`)
	matches := ref.FindAllStringSubmatch(string(openAPISpec), -1)
	if len(matches) == 0 {
		t.Fatal("no references found; the pattern no longer matches the document")
	}
	for _, m := range matches {
		if _, ok := spec.Components[m[1]][m[2]]; !ok {
			t.Errorf("unresolved reference %s", m[0])
		}
	}
}
