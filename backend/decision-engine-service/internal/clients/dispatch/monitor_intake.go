package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Monitor-signal intake identity: the call is signed for case-manager with
// the capability decision-engine already holds for case workflow actions.
const (
	MonitorIntakeAudience   = "urn:fraud:case-manager-service"
	MonitorIntakeCapability = "workflows:execute"
)

// MonitorCaseIntakeClient posts monitor signal events to case-manager's
// POST /internal/v1/monitor-signals.
type MonitorCaseIntakeClient struct {
	Signer *platformauth.Signer
	client *http.Client
	url    string
}

// MonitorIntakePath is case-manager's monitor signal intake route.
const MonitorIntakePath = "/internal/v1/monitor-signals"

// NewMonitorCaseIntakeClient returns the client. url is case-manager's base URL, as
// MONITOR_CASE_INTAKE_URL is documented and configured (for example
// http://case-manager-service:8086); the intake path is appended. A URL that already
// ends with the intake path is used unchanged. Empty leaves the client unconfigured.
func NewMonitorCaseIntakeClient(timeout time.Duration, url string) MonitorCaseIntakeClient {
	return MonitorCaseIntakeClient{
		client: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		url:    monitorIntakeEndpoint(url),
	}
}

func monitorIntakeEndpoint(url string) string {
	url = strings.TrimRight(strings.TrimSpace(url), "/")
	if url == "" || strings.HasSuffix(url, MonitorIntakePath) {
		return url
	}
	return url + MonitorIntakePath
}

// DeliverMonitorSignal posts one event. A 2xx answer returns the case id
// (empty when no case was involved). Failures are *ports.MonitorCaseIntakeError
// classified by ClassifyMonitorIntakeStatus (README "Monitors", "Case
// delivery"): transient, configuration or rejected.
func (c MonitorCaseIntakeClient) DeliverMonitorSignal(ctx context.Context, tenantID string, payload []byte) (ports.MonitorCaseIntakeResult, error) {
	if c.url == "" {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureConfiguration,
			Message: "monitor case intake URL is not configured (MONITOR_CASE_INTAKE_URL)"}
	}
	tenant, err := uuid.Parse(tenantID)
	if err != nil {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureRejected, Message: "invalid tenant id"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureConfiguration,
			Message: "build monitor intake request: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if err := platformauth.AuthorizeServiceRequest(req, tenant, MonitorIntakeAudience, []string{MonitorIntakeCapability}, c.Signer); err != nil {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureConfiguration,
			Message: "sign monitor intake request: " + err.Error()}
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureTransient, Message: "monitor intake transport failed"}
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("monitor intake returned status %d", resp.StatusCode)
		var problem struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &problem) == nil && problem.Error.Code != "" {
			msg += ": " + problem.Error.Code + " " + problem.Error.Message
		}
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: ClassifyMonitorIntakeStatus(resp.StatusCode),
			Status: resp.StatusCode, Message: msg}
	}
	var out struct {
		CaseID *string `json:"case_id"`
	}
	if readErr != nil || json.Unmarshal(body, &out) != nil {
		// The event may have been applied; the retry carries the same
		// delivery id, which case-manager answers from its receipt.
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureTransient, Status: resp.StatusCode,
			Message: "monitor intake answered with an unreadable body"}
	}
	res := ports.MonitorCaseIntakeResult{}
	if out.CaseID != nil {
		res.CaseID = *out.CaseID
	}
	return res, nil
}

// ClassifyMonitorIntakeStatus classifies a non-2xx intake answer:
//
//   - transient: 408, 425, 429 and 5xx (retried with back-off);
//   - configuration: 3xx (redirects are not followed: the URL is wrong),
//     401, 403, 404 and 405 (credentials, trust, tenant routing, inbox or
//     URL; retried on the slower configuration schedule);
//   - rejected: every other status, notably 400, 409 and 422 (the event
//     itself was refused; failed at once and re-drivable).
func ClassifyMonitorIntakeStatus(status int) string {
	switch {
	case status == http.StatusRequestTimeout, status == http.StatusTooEarly, status == http.StatusTooManyRequests, status >= 500:
		return monitor.DeliveryFailureTransient
	case status >= 300 && status < 400, status == http.StatusUnauthorized, status == http.StatusForbidden, status == http.StatusNotFound,
		status == http.StatusMethodNotAllowed:
		return monitor.DeliveryFailureConfiguration
	default:
		return monitor.DeliveryFailureRejected
	}
}
