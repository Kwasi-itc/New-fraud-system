package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
	authtest "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth/authtest"
	"github.com/google/uuid"
)

// The receiver is built from TRAINING_STATE_CONTRACT.md; this pins the wire
// shape so a field rename cannot silently break it.
func TestTrainingStatePayloadWireShape(t *testing.T) {
	closed, outcome := "closed", "false_positive"
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.FixedZone("x", 3600))
	e := store.TrainingStateEvent{ID: uuid.MustParse("11111111-1111-4111-8111-111111111111"), TenantID: uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		CaseID: uuid.MustParse("33333333-3333-4333-8333-333333333333"), DecisionID: uuid.MustParse("44444444-4444-4444-8444-444444444444"),
		Sequence: 42, Event: "closed", CaseStatus: &closed, Outcome: &outcome, OccurredAt: at}
	raw, err := json.Marshal(NewTrainingStatePayload(e))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":1,"event_id":"11111111-1111-4111-8111-111111111111","tenant_id":"22222222-2222-4222-8222-222222222222","case_id":"33333333-3333-4333-8333-333333333333","decision_id":"44444444-4444-4444-8444-444444444444","sequence":42,"event":"closed","case_status":"closed","outcome":"false_positive","occurred_at":"2026-12-03T09:00:00Z"}`
	if string(raw) != want {
		t.Fatalf("payload:\n got %s\nwant %s", raw, want)
	}
	unlinked, err := json.Marshal(NewTrainingStatePayload(store.TrainingStateEvent{Event: "unlinked", OccurredAt: at}))
	if err != nil || !strings.Contains(string(unlinked), `"case_status":null,"outcome":null`) {
		t.Fatalf("unlinked nulls: %s %v", unlinked, err)
	}
}

func TestTrainingStateConfigurationValidation(t *testing.T) {
	for _, raw := range []string{"", "http://decision-engine-service:8082", "https://de.example/base/"} {
		if err := ValidateTrainingStateURL(raw); err != nil {
			t.Fatalf("%q rejected: %v", raw, err)
		}
	}
	for _, raw := range []string{"decision-engine:8082", "ftp://x", "http://user:pw@x", "http://x/#f", "http://x/?q=1", "/relative"} {
		if err := ValidateTrainingStateURL(raw); err == nil {
			t.Fatalf("%q accepted", raw)
		}
	}
	signer := authtest.ServiceSigner(t, "case-manager-worker")
	valid := TrainingStateDeliverer{BaseURL: "http://de:8082", Signer: signer, Timeout: 10 * time.Second, Batch: 20, Limit: 100}
	if err := valid.validate(); err != nil {
		t.Fatal(err)
	}
	if got := valid.lease(); got != 230*time.Second {
		t.Fatalf("lease %s", got)
	}
	for name, mutate := range map[string]func(*TrainingStateDeliverer){
		"no signer":   func(d *TrainingStateDeliverer) { d.Signer = nil },
		"batch 0":     func(d *TrainingStateDeliverer) { d.Batch = 0 },
		"batch 101":   func(d *TrainingStateDeliverer) { d.Batch = 101 },
		"limit 0":     func(d *TrainingStateDeliverer) { d.Limit = 0 },
		"timeout 0":   func(d *TrainingStateDeliverer) { d.Timeout = 0 },
		"timeout 61s": func(d *TrainingStateDeliverer) { d.Timeout = 61 * time.Second },
	} {
		d := valid
		mutate(&d)
		if err := d.validate(); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	var nilLane *TrainingStateDeliverer
	if nilLane.Enabled() || (&TrainingStateDeliverer{}).Enabled() {
		t.Fatal("lane without URL reported enabled")
	}
	// A disabled lane does no work and never touches the (absent) database.
	if err := (&TrainingStateDeliverer{}).Deliver(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTrainingStateBackoffSchedule(t *testing.T) {
	want := map[int]time.Duration{0: 2 * time.Second, 1: 2 * time.Second, 2: 4 * time.Second, 11: 2048 * time.Second, 12: time.Hour, 50: time.Hour}
	for attempt, delay := range want {
		if got := store.TrainingStateBackoff(attempt); got != delay {
			t.Fatalf("attempt %d: %s want %s", attempt, got, delay)
		}
	}
}
