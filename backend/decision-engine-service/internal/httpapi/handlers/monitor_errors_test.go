package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

// decodeForTest runs decodeMonitorCommand over body and returns the monitor
// error it produced, if any.
func decodeForTest(t *testing.T, body string) *monitor.Error {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	var cmd service.MonitorCommand
	err := decodeMonitorCommand(c, &cmd)
	if err == nil {
		return nil
	}
	var e *monitor.Error
	if !errors.As(err, &e) {
		t.Fatalf("decode error %T is not a monitor error: %v", err, err)
	}
	return e
}

func TestDecodeMonitorCommandFieldErrors(t *testing.T) {
	cases := []struct {
		name, body, path, code string
	}{
		{"unknown top-level field", `{"name":"n","colour":"red"}`, "colour", monitor.FieldUnknown},
		{"wrong type nested", `{"name":"n","spec":{"window":{"minutes":"fifteen"}}}`, "spec.window.minutes", monitor.FieldMalformed},
		{"wrong type top-level", `{"name":7}`, "name", monitor.FieldMalformed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := decodeForTest(t, c.body)
			if e == nil || len(e.Fields) != 1 {
				t.Fatalf("want one field error, got %+v", e)
			}
			if e.Fields[0].Path != c.path || e.Fields[0].Code != c.code || e.Fields[0].Message == "" {
				t.Fatalf("field = %+v, want path %q code %q", e.Fields[0], c.path, c.code)
			}
		})
	}
	// Errors that do not locate a field carry no fields.
	for _, body := range []string{`{"name":`, `{"name":"a"} {"name":"b"}`} {
		if e := decodeForTest(t, body); e == nil || len(e.Fields) != 0 || e.Code != "invalid_request" {
			t.Fatalf("body %q: %+v", body, e)
		}
	}
	if e := decodeForTest(t, `{"name":"n","severity":"high"}`); e != nil {
		t.Fatalf("valid body rejected: %+v", e)
	}
}

func TestMonitorErrorBodyShape(t *testing.T) {
	err := monitor.WithPathPrefix(monitor.InvalidField("window.settle_seconds", monitor.FieldOutOfRange,
		"settle_seconds must be between 60 and 3600"), "spec.")
	var e *monitor.Error
	if !errors.As(err, &e) {
		t.Fatalf("not a monitor error: %v", err)
	}
	raw, mErr := json.Marshal(monitorErrorBody(e))
	if mErr != nil {
		t.Fatal(mErr)
	}
	var got struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details struct {
				Fields []struct{ Path, Code, Message string } `json:"fields"`
			} `json:"details"`
		} `json:"error"`
		ValidationErrors []struct{ Field, Code, Message string } `json:"validation_errors"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Error.Code != "invalid_request" || got.Error.Message == "" {
		t.Fatalf("error = %+v", got.Error)
	}
	f := got.Error.Details.Fields
	if len(f) != 1 || f[0].Path != "spec.window.settle_seconds" || f[0].Code != monitor.FieldOutOfRange || f[0].Message != got.Error.Message {
		t.Fatalf("fields = %+v (body %s)", f, raw)
	}
	v := got.ValidationErrors
	if len(v) != 1 || v[0].Field != f[0].Path || v[0].Code != f[0].Code || v[0].Message != f[0].Message {
		t.Fatalf("validation_errors = %+v", v)
	}

	// Without fields the body is the plain envelope (no details, no validation_errors).
	plain, _ := json.Marshal(monitorErrorBody(&monitor.Error{Code: "name_taken", Message: "taken"}))
	if strings.Contains(string(plain), "details") || strings.Contains(string(plain), "validation_errors") {
		t.Fatalf("plain body = %s", plain)
	}
}

// TestMonitorCaseManagerUnavailable: saving a monitor with a case route
// before case-manager's tables exist is a 503 with its own code, not a
// generic monitor failure.
func TestMonitorCaseManagerUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	MonitorHandler{}.failure(c, fmt.Errorf("validate case route: %w", ports.ErrMonitorCaseManagerUnavailable))
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusServiceUnavailable || body.Error.Code != "case_manager_unavailable" || body.Error.Message == "" {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// Without ingestion 000016 a rollup read fails with a clear 503, never a
// silent zero.
func TestMonitorAllActivityUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	MonitorHandler{}.failure(c, fmt.Errorf("read rollup definition: %w", ports.ErrMonitorAllActivityUnavailable))
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusServiceUnavailable || body.Error.Code != "monitors_unavailable" || !strings.Contains(body.Error.Message, "000016") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}
