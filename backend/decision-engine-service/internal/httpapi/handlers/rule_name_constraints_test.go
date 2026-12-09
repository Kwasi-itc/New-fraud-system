package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// The catalogue's name constraints accept exactly the names the validators
// accept, so authoring clients need no copy of the patterns.
func TestRuleFunctionCatalogPublishesNameConstraints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/rule-functions", nil)
	ValidationHandler{}.ListRuleFunctions(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	type constraint struct {
		Pattern           string   `json:"pattern"`
		MaxBytes          int      `json:"max_bytes"`
		ForbiddenSuffixes []string `json:"forbidden_suffixes"`
	}
	var body struct {
		RuleFunctions   []json.RawMessage `json:"rule_functions"`
		NameConstraints struct {
			AnomalyAlias      *constraint `json:"anomaly_alias"`
			AnomalyFeatureSet *constraint `json:"anomaly_feature_set"`
			AnomalyFeature    *constraint `json:"anomaly_feature"`
		} `json:"name_constraints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	n := body.NameConstraints
	if len(body.RuleFunctions) == 0 || n.AnomalyAlias == nil || n.AnomalyFeatureSet == nil || n.AnomalyFeature == nil {
		t.Fatalf("body = %s", rec.Body.String())
	}
	names := []string{"payments", "a", "payments_anomaly_v2", "Payments", "1abc", "", "a-b", strings.Repeat("a", 63), strings.Repeat("a", 64), "amount__missing"}
	alias := regexp.MustCompile(n.AnomalyAlias.Pattern)
	set := regexp.MustCompile(n.AnomalyFeatureSet.Pattern)
	feature := regexp.MustCompile(n.AnomalyFeature.Pattern)
	if len(n.AnomalyFeature.ForbiddenSuffixes) != 1 || n.AnomalyFeature.MaxBytes != anomaly.MaxFeatureNameBytes {
		t.Fatalf("feature constraint = %+v", n.AnomalyFeature)
	}
	for _, name := range names {
		// Alias and feature-set names are both validated by ValidAnomalyAliasName.
		if alias.MatchString(name) != ast_eval.ValidAnomalyAliasName(name) || set.MatchString(name) != ast_eval.ValidAnomalyAliasName(name) {
			t.Errorf("alias/feature-set pattern disagrees with the validator on %q", name)
		}
		published := feature.MatchString(name) && !strings.HasSuffix(name, n.AnomalyFeature.ForbiddenSuffixes[0]) && len(name) <= n.AnomalyFeature.MaxBytes
		f := anomaly.Feature{Name: name, Kind: anomaly.FeatureKindNumeric, Expression: domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: "x"}}}}
		if accepted := anomaly.ValidateFeatureShape(f) == nil; published != accepted {
			t.Errorf("feature name %q: published=%t validator=%t", name, published, accepted)
		}
	}
}
