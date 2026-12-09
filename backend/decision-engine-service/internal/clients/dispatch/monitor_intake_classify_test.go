package dispatch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

func intakeFailure(t *testing.T, err error) *ports.MonitorCaseIntakeError {
	t.Helper()
	var ie *ports.MonitorCaseIntakeError
	if !errors.As(err, &ie) {
		t.Fatalf("error = %v (%T), want *ports.MonitorCaseIntakeError", err, err)
	}
	return ie
}

// Every intake answer is classified as the README documents: transient
// (back-off), configuration (slow schedule until fixed) or rejected
// (failed at once, re-drivable). The answers come from a real HTTP server.
func TestMonitorCaseIntakeClientClassifiesAnswers(t *testing.T) {
	status := http.StatusOK
	body := `{"case_id":"c1"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status >= 300 && status < 400 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	client := NewMonitorCaseIntakeClient(time.Second, server.URL)
	client.Signer = authtest.ServiceSigner(t, "decision-engine-worker")
	tenant := uuid.NewString()

	for _, tc := range []struct {
		status int
		class  string
	}{
		{http.StatusRequestTimeout, monitor.DeliveryFailureTransient},
		{http.StatusTooEarly, monitor.DeliveryFailureTransient},
		{http.StatusTooManyRequests, monitor.DeliveryFailureTransient},
		{http.StatusInternalServerError, monitor.DeliveryFailureTransient},
		{http.StatusBadGateway, monitor.DeliveryFailureTransient},
		{http.StatusServiceUnavailable, monitor.DeliveryFailureTransient},
		{http.StatusFound, monitor.DeliveryFailureConfiguration},
		{http.StatusPermanentRedirect, monitor.DeliveryFailureConfiguration},
		{http.StatusUnauthorized, monitor.DeliveryFailureConfiguration},
		{http.StatusForbidden, monitor.DeliveryFailureConfiguration},
		{http.StatusNotFound, monitor.DeliveryFailureConfiguration},
		{http.StatusMethodNotAllowed, monitor.DeliveryFailureConfiguration},
		{http.StatusBadRequest, monitor.DeliveryFailureRejected},
		{http.StatusConflict, monitor.DeliveryFailureRejected},
		{http.StatusRequestEntityTooLarge, monitor.DeliveryFailureRejected},
		{http.StatusUnprocessableEntity, monitor.DeliveryFailureRejected},
	} {
		status, body = tc.status, `{"error":{"code":"x","message":"refused"}}`
		_, err := client.DeliverMonitorSignal(context.Background(), tenant, []byte(`{}`))
		ie := intakeFailure(t, err)
		if ie.Class != tc.class || ie.Status != tc.status {
			t.Fatalf("status %d: class %q status %d, want %q", tc.status, ie.Class, ie.Status, tc.class)
		}
		if ClassifyMonitorIntakeStatus(tc.status) != tc.class {
			t.Fatalf("ClassifyMonitorIntakeStatus(%d) = %q", tc.status, ClassifyMonitorIntakeStatus(tc.status))
		}
	}

	// A 2xx with an unreadable body may have been applied: retried (the
	// receipt answers the retry).
	status, body = http.StatusOK, `not json`
	if _, err := client.DeliverMonitorSignal(context.Background(), tenant, []byte(`{}`)); intakeFailure(t, err).Class != monitor.DeliveryFailureTransient {
		t.Fatalf("unreadable 2xx = %v", err)
	}
	status, body = http.StatusOK, `{"case_id":"c1"}`
	if res, err := client.DeliverMonitorSignal(context.Background(), tenant, []byte(`{}`)); err != nil || res.CaseID != "c1" {
		t.Fatalf("2xx = %+v, %v", res, err)
	}

	// Misconfiguration in this process.
	if _, err := NewMonitorCaseIntakeClient(time.Second, "").DeliverMonitorSignal(context.Background(), tenant, []byte(`{}`)); intakeFailure(t, err).Class != monitor.DeliveryFailureConfiguration {
		t.Fatalf("unconfigured URL = %v", err)
	}
	unsigned := NewMonitorCaseIntakeClient(time.Second, server.URL) // no signer
	if _, err := unsigned.DeliverMonitorSignal(context.Background(), tenant, []byte(`{}`)); intakeFailure(t, err).Class != monitor.DeliveryFailureConfiguration {
		t.Fatalf("signing failure = %v", err)
	}
	if _, err := client.DeliverMonitorSignal(context.Background(), "not-a-tenant", []byte(`{}`)); intakeFailure(t, err).Class != monitor.DeliveryFailureRejected {
		t.Fatalf("invalid tenant = %v", err)
	}

	// Transport failure: nothing listens on the port.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + listener.Addr().String()
	listener.Close()
	down := NewMonitorCaseIntakeClient(time.Second, closed)
	down.Signer = client.Signer
	if _, err := down.DeliverMonitorSignal(context.Background(), tenant, []byte(`{}`)); intakeFailure(t, err).Class != monitor.DeliveryFailureTransient {
		t.Fatalf("transport failure = %v", err)
	}
}
