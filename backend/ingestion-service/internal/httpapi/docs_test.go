package httpapi

import (
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

func TestDocsRoutesServeOpenAPISpecAndDocsPages(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	router := gin.New()
	registerDocsRoutes(authtest.DomainRouter(router))

	specReq := httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil)
	specRec := httptest.NewRecorder()
	router.ServeHTTP(specRec, specReq)

	if specRec.Code != http.StatusOK {
		t.Fatalf("expected openapi.yaml 200, got %d", specRec.Code)
	}
	if !strings.Contains(specRec.Body.String(), "openapi: 3.0.3") {
		t.Fatal("expected OpenAPI header in served spec")
	}

	docsReq := httptest.NewRequest(http.MethodGet, "/docs", nil)
	docsRec := httptest.NewRecorder()
	router.ServeHTTP(docsRec, docsReq)

	if docsRec.Code != http.StatusOK {
		t.Fatalf("expected docs 200, got %d", docsRec.Code)
	}
	if !strings.Contains(docsRec.Body.String(), "SwaggerUIBundle") {
		t.Fatal("expected swagger UI bootstrap in docs page")
	}

	redocReq := httptest.NewRequest(http.MethodGet, "/redoc", nil)
	redocRec := httptest.NewRecorder()
	router.ServeHTTP(redocRec, redocReq)

	if redocRec.Code != http.StatusOK {
		t.Fatalf("expected redoc 200, got %d", redocRec.Code)
	}
	if !strings.Contains(redocRec.Body.String(), "redoc.standalone.js") {
		t.Fatal("expected redoc bootstrap in redoc page")
	}
}

// TestOpenAPIDocumentsStatisticalDefinitionRoutes pins the profile and
// seen-value set routes and checks that every local $ref resolves.
func TestOpenAPIDocumentsStatisticalDefinitionRoutes(t *testing.T) {
	var doc map[string]any
	if err := yaml.Unmarshal(openAPISpec, &doc); err != nil {
		t.Fatalf("openapi.yaml does not parse: %v", err)
	}
	paths, _ := doc["paths"].(map[string]any)
	for path, methods := range map[string][]string{
		"/v1/tenants/{tenantId}/profiles":                               {"get", "post"},
		"/v1/tenants/{tenantId}/profiles/{profileName}/disable":         {"post"},
		"/v1/tenants/{tenantId}/seen-value-sets":                        {"get", "post"},
		"/v1/tenants/{tenantId}/seen-value-sets/{definitionId}/disable": {"post"},
		"/v1/statistical-definitions/name-constraints":                  {"get"},
	} {
		item, ok := paths[path].(map[string]any)
		if !ok {
			t.Fatalf("path %s missing", path)
		}
		for _, m := range methods {
			if _, ok := item[m]; !ok {
				t.Fatalf("%s %s missing", m, path)
			}
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if k == "$ref" {
					ref, _ := child.(string)
					if !strings.HasPrefix(ref, "#/") {
						t.Fatalf("non-local ref %q", ref)
					}
					var node any = doc
					for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
						m, ok := node.(map[string]any)
						if !ok {
							t.Fatalf("unresolvable ref %q", ref)
						}
						if node, ok = m[part]; !ok {
							t.Fatalf("unresolvable ref %q", ref)
						}
					}
					continue
				}
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(doc)
}
