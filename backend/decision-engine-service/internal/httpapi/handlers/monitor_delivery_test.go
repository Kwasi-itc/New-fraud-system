package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The re-drive routes accept an empty body or one JSON object; anything else
// is a 400 before the service runs. A request without a principal is 403.
func TestMonitorRedriveBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := MonitorHandler{}
	tenant, id := uuid.NewString(), uuid.NewString()
	for _, tc := range []struct {
		name, body string
		bulk       bool
		status     int
		code       string
	}{
		{"signal, empty body", "", false, http.StatusForbidden, "authorization_denied"},
		{"signal, empty object", "{}", false, http.StatusForbidden, "authorization_denied"},
		{"signal, unknown field", `{"limit": 5}`, false, http.StatusBadRequest, "invalid_request"},
		{"monitor, limit", `{"limit": 5}`, true, http.StatusForbidden, "authorization_denied"},
		{"monitor, wrong type", `{"limit": "5"}`, true, http.StatusBadRequest, "invalid_request"},
		{"monitor, two objects", `{} {}`, true, http.StatusBadRequest, "invalid_request"},
		{"monitor, too large", `{"limit": 5` + strings.Repeat(" ", 8<<10) + `}`, true, http.StatusBadRequest, "invalid_request"},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		c.Params = gin.Params{{Key: "tenantId", Value: tenant}, {Key: "signalId", Value: id}, {Key: "monitorId", Value: id}}
		if tc.bulk {
			h.RedriveMonitorDeliveries(c)
		} else {
			h.RedriveSignalDeliveries(c)
		}
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}
