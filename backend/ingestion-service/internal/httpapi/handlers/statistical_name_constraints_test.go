package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// The published name constraints are the validators' own pattern: every
// name the endpoint's pattern accepts, profile and seen-value set creation
// accept, and vice versa.
func TestStatisticalDefinitionNameConstraintsMatchValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/statistical-definitions/name-constraints", nil)
	StatisticalDefinitionNameConstraints(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body DefinitionNameConstraints
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Profile.Pattern == "" || body.SeenValueSet.Pattern == "" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	profile := regexp.MustCompile(body.Profile.Pattern)
	seen := regexp.MustCompile(body.SeenValueSet.Pattern)
	for _, name := range []string{"merchant_amount", "a", "Merchant", "1x", "", "a-b", strings.Repeat("a", 63), strings.Repeat("a", 64)} {
		want := definitionNamePattern.MatchString(name)
		if profile.MatchString(name) != want || seen.MatchString(name) != want {
			t.Errorf("published pattern disagrees with validation on %q", name)
		}
	}
}
