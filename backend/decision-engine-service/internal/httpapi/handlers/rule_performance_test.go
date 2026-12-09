package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// Window caps and identifier validation happen before the service is called.
func TestRulePerformanceRejectsInvalidParameters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	h := RulePerformanceHandler{}
	engine.GET("/t/:tenantId/s/:scenarioId", h.Scenario)
	engine.GET("/t/:tenantId/s/:scenarioId/r/:ruleId", h.Rule)
	scenario := "0b6e1c6e-8a0e-4f43-9d55-2d7c0a4f0d11"
	for path, code := range map[string]string{
		"/t/x/s/" + scenario + "?window_days=91":                     "invalid_window_days",
		"/t/x/s/" + scenario + "?window_days=0":                      "invalid_window_days",
		"/t/x/s/" + scenario + "?window_days=week":                   "invalid_window_days",
		"/t/x/s/not-a-uuid":                                          "invalid_scenario_id",
		"/t/x/s/" + scenario + "/r/nope":                             "invalid_rule_id",
		"/t/x/s/" + scenario + "/r/" + scenario + "?window_days=365": "invalid_window_days",
	} {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("%s: %d %s, want 400 %s", path, rec.Code, rec.Body.String(), code)
		}
	}
}
