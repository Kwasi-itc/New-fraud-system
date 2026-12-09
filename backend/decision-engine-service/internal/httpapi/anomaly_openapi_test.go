package httpapi

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/handlers"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

// TestAnomalyRoutesDocumented: every anomaly route the engine registers is
// in openapi.yaml with the same method, so the trainer and UI contracts
// cannot drift from the router silently.
func TestAnomalyRoutesDocumented(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	router := authtest.DomainRouter(engine)
	registerAnomalyRoutes(router.Group("/v1"), router.Group("/internal"), handlers.AnomalyHandler{})
	param := regexp.MustCompile(`:([A-Za-z]+)`)
	routes := engine.Routes()
	if len(routes) < 40 {
		t.Fatalf("only %d anomaly routes registered", len(routes))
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
}

// TestAnomalyExplanationSchemaDocumented: the lineage model references the
// explanation schema and the documented statement codes and statuses are
// exactly the engine's.
func TestAnomalyExplanationSchemaDocumented(t *testing.T) {
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Ref   string   `yaml:"$ref"`
					Enum  []string `yaml:"enum"`
					Items struct {
						Properties map[string]struct {
							Ref string `yaml:"$ref"`
						} `yaml:"properties"`
					} `yaml:"items"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatal(err)
	}
	schemas := spec.Components.Schemas
	if ref := schemas["AnomalyLineage"].Properties["models"].Items.Properties["explanation"].Ref; ref != "#/components/schemas/AnomalyExplanation" {
		t.Fatalf("lineage model explanation ref = %q", ref)
	}
	same := func(name string, got, want []string) {
		g, w := append([]string(nil), got...), append([]string(nil), want...)
		sort.Strings(g)
		sort.Strings(w)
		if strings.Join(g, ",") != strings.Join(w, ",") {
			t.Errorf("%s documented %v, engine %v", name, got, want)
		}
	}
	same("status", schemas["AnomalyExplanation"].Properties["status"].Enum,
		[]string{anomaly.ExplanationAvailable, anomaly.ExplanationUnavailable, anomaly.ExplanationNothingStoodOut})
	same("code", schemas["AnomalyExplanationFeature"].Properties["code"].Enum, []string{
		anomaly.StatementAboveTrainingRange, anomaly.StatementBelowTrainingRange, anomaly.StatementHighInTraining,
		anomaly.StatementLowInTraining, anomaly.StatementRareValue, anomaly.StatementUnseenValue,
		anomaly.StatementValueMissing, anomaly.StatementTypicalValue})
}
