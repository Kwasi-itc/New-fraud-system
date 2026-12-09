package training

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func caseTestEvent(event string, status, outcome *string) CaseTrainingEvent {
	return CaseTrainingEvent{SchemaVersion: 1, EventID: uuid.NewString(), TenantID: uuid.NewString(), CaseID: uuid.NewString(), DecisionID: uuid.NewString(),
		Sequence: 1, Event: event, CaseStatus: status, Outcome: outcome, OccurredAt: time.Now()}
}

func p(v string) *string { return &v }

func TestCaseTrainingEventEffect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		event   CaseTrainingEvent
		want    CaseExclusionEffect
		invalid bool
	}{
		{"linked open", caseTestEvent("linked", p("open"), nil), CaseEffectActive, false},
		{"reopened", caseTestEvent("reopened", p("open"), nil), CaseEffectActive, false},
		{"unlinked", caseTestEvent("unlinked", nil, nil), CaseEffectNone, false},
		{"closed false positive", caseTestEvent("closed", p("closed"), p("false_positive")), CaseEffectReversed, false},
		{"closed confirmed risk", caseTestEvent("closed", p("closed"), p("confirmed_risk")), CaseEffectActive, false},
		{"closed valuable alert (product default: keep)", caseTestEvent("closed", p("closed"), p("valuable_alert")), CaseEffectActive, false},
		{"closed unset", caseTestEvent("closed", p("closed"), p("unset")), CaseEffectActive, false},
		{"closed unknown outcome keeps", caseTestEvent("closed", p("closed"), p("account_takeover")), CaseEffectActive, false},
		{"linked to a closed case", caseTestEvent("linked", p("closed"), p("false_positive")), CaseEffectReversed, false},
		{"unknown event with consistent snapshot", caseTestEvent("merged", p("open"), nil), CaseEffectActive, false},
		{"unlinked with status", caseTestEvent("unlinked", p("open"), nil), "", true},
		{"closed event while open", caseTestEvent("closed", p("open"), nil), "", true},
		{"open with outcome", caseTestEvent("linked", p("open"), p("false_positive")), "", true},
		{"closed without outcome", caseTestEvent("closed", p("closed"), nil), "", true},
		{"null status with outcome", caseTestEvent("unlinked", nil, p("false_positive")), "", true},
		{"unknown status", caseTestEvent("linked", p("pending"), nil), "", true},
	} {
		err := tc.event.Validate()
		if tc.invalid {
			var invalid *Error
			if !errors.As(err, &invalid) || invalid.Status != 400 {
				t.Errorf("%s: Validate = %v, want 400", tc.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: Validate = %v", tc.name, err)
			continue
		}
		if got := tc.event.Effect(); got != tc.want {
			t.Errorf("%s: Effect = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestCaseTrainingEventValidateFields(t *testing.T) {
	base := caseTestEvent("linked", p("open"), nil)
	for name, mutate := range map[string]func(*CaseTrainingEvent){
		"missing schema":  func(e *CaseTrainingEvent) { e.SchemaVersion = 0 },
		"nil event id":    func(e *CaseTrainingEvent) { e.EventID = uuid.Nil.String() },
		"bad decision id": func(e *CaseTrainingEvent) { e.DecisionID = "decision-1" },
		"zero sequence":   func(e *CaseTrainingEvent) { e.Sequence = 0 },
		"empty event":     func(e *CaseTrainingEvent) { e.Event = "" },
		"no occurred_at":  func(e *CaseTrainingEvent) { e.OccurredAt = time.Time{} },
		"long outcome": func(e *CaseTrainingEvent) {
			e.CaseStatus, e.Outcome = p("closed"), p(string(make([]byte, MaxCaseOutcomeBytes+1)))
		},
	} {
		e := base
		mutate(&e)
		var invalid *Error
		if err := e.Validate(); !errors.As(err, &invalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	future := base
	future.SchemaVersion = 2
	var unsupported ErrUnsupportedCaseSchema
	if err := future.Validate(); !errors.As(err, &unsupported) || unsupported.Version != 2 {
		t.Fatalf("future schema = %v", err)
	}
	if len(CaseReversingOutcomes) != 1 || CaseReversingOutcomes[0] != CaseOutcomeFalsePositive {
		t.Fatalf("reversing outcomes = %v", CaseReversingOutcomes)
	}
}
