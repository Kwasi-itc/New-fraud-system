package dispatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
)

// MONITOR_CASE_INTAKE_URL is documented (service README, deployment guide) and
// configured by compose as case-manager's base URL. Posting to that base
// verbatim reached case-manager's root and failed every monitor case delivery
// with 404 (case_delivery_failed). The client must post to the intake route
// whether it is given the base URL or, as before, the full intake URL.
func TestMonitorCaseIntakeClientPostsToIntakeRouteFromBaseOrFullURL(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.URL.Path != MonitorIntakePath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"case_id":"case-1"}`))
	}))
	defer server.Close()

	signer := authtest.ServiceSigner(t, "decision-engine-worker")
	for _, configured := range []string{server.URL, server.URL + "/", server.URL + MonitorIntakePath, " " + server.URL + MonitorIntakePath + "/ "} {
		client := NewMonitorCaseIntakeClient(time.Second, configured)
		client.Signer = signer
		if _, err := client.DeliverMonitorSignal(context.Background(), uuid.NewString(), []byte(`{}`)); err != nil {
			t.Fatalf("configured %q: delivery failed: %v", configured, err)
		}
	}
	for _, got := range paths {
		if got != "POST "+MonitorIntakePath {
			t.Fatalf("requests = %v, want every request at POST %s", paths, MonitorIntakePath)
		}
	}
	if len(paths) != 4 {
		t.Fatalf("requests = %v, want 4", paths)
	}

	if _, err := NewMonitorCaseIntakeClient(time.Second, "  ").DeliverMonitorSignal(context.Background(), uuid.NewString(), []byte(`{}`)); err == nil {
		t.Fatal("an empty intake URL must stay unconfigured")
	}
}
