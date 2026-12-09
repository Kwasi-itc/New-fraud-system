package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/payload"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

type referenceReaderStub struct {
	profiles map[string]ports.ProfileDefinition
	sets     map[string]ports.SeenValueSet
	err      error
	calls    int
}

func (s *referenceReaderStub) ProfileDefinition(_ context.Context, _ string, name, scope string) (ports.ProfileDefinition, bool, error) {
	s.calls++
	if s.err != nil {
		return ports.ProfileDefinition{}, false, s.err
	}
	def, ok := s.profiles[scope+"|"+name]
	return def, ok, nil
}

func (s *referenceReaderStub) EntityProfile(context.Context, string, ports.ProfileDefinition, string, string) (ports.EntityProfile, bool, error) {
	return ports.EntityProfile{}, false, errors.New("not used by the reference check")
}

func (s *referenceReaderStub) SeenValueSet(_ context.Context, _ string, name string) (ports.SeenValueSet, bool, error) {
	s.calls++
	if s.err != nil {
		return ports.SeenValueSet{}, false, s.err
	}
	set, ok := s.sets[name]
	return set, ok, nil
}

func (s *referenceReaderStub) SeenValueObservation(context.Context, string, ports.SeenValueSet, string, string, string) (ports.SeenValueObservation, error) {
	return ports.SeenValueObservation{}, errors.New("not used by the reference check")
}

func referenceModel() ports.TenantModel {
	return ports.TenantModel{RevisionID: "rev-1", Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
		"merchant_id": {Name: "merchant_id", Type: "string"},
		"product":     {Name: "product", Type: "string"},
		"amount":      {Name: "amount", Type: "float"},
		"device_id":   {Name: "device_id", Type: "string"},
		"account_id":  {Name: "account_id", Type: "int"},
		"old_field":   {Name: "old_field", Type: "string", Archived: true},
	}}}}
}

func referenceStub() *referenceReaderStub {
	return &referenceReaderStub{
		profiles: map[string]ports.ProfileDefinition{
			"entity|merchant_amount": {DefinitionID: "d1", ProfileName: "merchant_amount", Scope: "entity", Status: "ready", TableName: "transactions", EntityField: "merchant_id", ValueField: "amount", ValueType: "float"},
			"entity|merchant_rows":   {DefinitionID: "d2", ProfileName: "merchant_rows", Scope: "entity", Status: "ready", TableName: "transactions", EntityField: "merchant_id", ValueField: "object_id", ValueType: "lookup_count"},
			"entity|building":        {DefinitionID: "d3", ProfileName: "building", Scope: "entity", Status: "backfilling", TableName: "transactions", EntityField: "merchant_id"},
			"entity|archived_key":    {DefinitionID: "d4", ProfileName: "archived_key", Scope: "entity", Status: "ready", TableName: "transactions", EntityField: "old_field"},
			"entity|float_key":       {DefinitionID: "d5", ProfileName: "float_key", Scope: "entity", Status: "ready", TableName: "transactions", EntityField: "amount"},
			"entity|capturing":       {DefinitionID: "d6", ProfileName: "capturing", Scope: "entity", Status: "capturing", TableName: "transactions", EntityField: "merchant_id"},
			"entity|switched_off":    {DefinitionID: "d7", ProfileName: "switched_off", Scope: "entity", Status: "disabled", TableName: "transactions", EntityField: "merchant_id"},
		},
		sets: map[string]ports.SeenValueSet{
			"account_devices": {DefinitionID: "s1", SetName: "account_devices", Status: "active", TableName: "transactions", EntityField: "account_id", ValueField: "device_id"},
			"retired":         {DefinitionID: "s2", SetName: "retired", Status: "disabled", TableName: "transactions", EntityField: "account_id", ValueField: "device_id"},
		},
	}
}

func formula(t *testing.T, raw string) json.RawMessage {
	t.Helper()
	if !json.Valid([]byte(raw)) {
		t.Fatalf("invalid test formula %s", raw)
	}
	return json.RawMessage(raw)
}

func profileStatFormula(profile, stat string) string {
	return `{"function":"gt","children":[{"function":"profile_stat","named_children":{"profile":{"constant":"` + profile + `"},"stat":{"constant":"` + stat + `"}}},{"constant":1}]}`
}

func novelFormula(set, field string) string {
	return `{"function":"is_novel","named_children":{"set":{"constant":"` + set + `"},"value":{"function":"Payload","children":[{"constant":"` + field + `"}]},"lookback":{"constant":"P30D"}}}`
}

func TestStatisticalReferenceCheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		formula string
		want    string
	}{
		{"usable profile", profileStatFormula("merchant_amount", "p99"), ""},
		{"usable hourly count on lookup_count profile", profileStatFormula("merchant_rows", "hourly_count_p99"), ""},
		{"usable set", novelFormula("account_devices", "device_id"), ""},
		{"usable new anchor statistic", profileStatFormula("merchant_amount", "p25"), ""},
		{"usable uncapped max", profileStatFormula("merchant_amount", "max"), ""},
		{"missing profile", profileStatFormula("nope", "p99"), `references profile "nope", which is not defined for this tenant`},
		{"profile backfilling", profileStatFormula("building", "p99"), `is not ready yet (definition status "backfilling")`},
		{"profile capturing", profileStatFormula("capturing", "p99"), `is not ready yet (definition status "capturing")`},
		{"profile disabled", profileStatFormula("switched_off", "p99"), `is not ready (definition status "disabled")`},
		{"new anchor statistic on lookup_count profile", profileStatFormula("merchant_rows", "min"), "counts rows without a numeric value"},
		{"archived key field", profileStatFormula("archived_key", "p99"), `not an active field of trigger object type`},
		{"unsupported key type", profileStatFormula("float_key", "p99"), `only string, int, bool and ip_address keys are supported`},
		{"value statistic on lookup_count profile", profileStatFormula("merchant_rows", "p99"), "counts rows without a numeric value"},
		{"missing set", novelFormula("nope", "device_id"), `references seen-value set "nope", which is not defined for this tenant`},
		{"disabled set", novelFormula("retired", "device_id"), `is not active (status "disabled")`},
		{"value type mismatch", novelFormula("account_devices", "amount"), "value resolves to number but seen-value set \"account_devices\" records string values"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := referenceStub()
			checker := statisticalReferenceChecker{profiles: stub, seenValues: stub}
			errs, err := checker.check(context.Background(), "tenant-1", referenceModel(), "transactions", formula(t, tc.formula))
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(errs, "; ")
			if tc.want == "" && len(errs) > 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			if tc.want != "" && !strings.Contains(joined, tc.want) {
				t.Fatalf("errors = %v, want %q", errs, tc.want)
			}
		})
	}

	// Duplicated references cost one lookup each.
	stub := referenceStub()
	checker := statisticalReferenceChecker{profiles: stub, seenValues: stub}
	twice := `{"function":"and","children":[` + profileStatFormula("merchant_amount", "p99") + `,` + profileStatFormula("merchant_amount", "p99") + `]}`
	if _, err := checker.check(context.Background(), "t", referenceModel(), "transactions", formula(t, twice)); err != nil || stub.calls != 1 {
		t.Fatalf("calls = %d, err = %v", stub.calls, err)
	}
	// Infrastructure errors are errors, not verdicts.
	stub.err = errors.New("connection refused")
	if _, err := checker.check(context.Background(), "t", referenceModel(), "transactions", formula(t, profileStatFormula("merchant_amount", "p99"))); err == nil {
		t.Fatal("reader failure must be returned as an error")
	}
	// Without readers a formula using the functions cannot validate.
	errs, err := statisticalReferenceChecker{}.check(context.Background(), "t", referenceModel(), "transactions", formula(t, profileStatFormula("merchant_amount", "p99")))
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "not configured") {
		t.Fatalf("unconfigured: %v %v", errs, err)
	}
	// Formulas without statistical functions need no readers.
	if errs, err := (statisticalReferenceChecker{}).check(context.Background(), "t", referenceModel(), "transactions", formula(t, `{"constant":true}`)); err != nil || len(errs) != 0 {
		t.Fatalf("plain formula: %v %v", errs, err)
	}
}

func TestValidateFormulaRejectsUnusableStatisticalReference(t *testing.T) {
	t.Parallel()
	stub := referenceStub()
	svc := ValidationService{dataModelReader: dataModelReaderStub{model: referenceModel()}, scenarioRepo: validationScenarioRepoStub{scenario: scenario.Scenario{ID: "scenario-1", TenantID: "tenant-1", TriggerObjectType: "transactions"}}}
	svc.SetStatisticsReaders(stub, stub)
	result, err := svc.ValidateFormula(context.Background(), "tenant-1", "scenario-1", formula(t, profileStatFormula("nope", "p99")))
	if err != nil {
		t.Fatal(err)
	}
	if result.Valid || !strings.Contains(strings.Join(result.Errors, ";"), `profile "nope"`) {
		t.Fatalf("result = %#v", result)
	}
	result, err = svc.ValidateFormula(context.Background(), "tenant-1", "scenario-1", formula(t, profileStatFormula("merchant_amount", "p99")))
	if err != nil || !result.Valid {
		t.Fatalf("usable reference rejected: %#v %v", result, err)
	}
}

func TestTriggerIngestionTimeSources(t *testing.T) {
	t.Parallel()
	stamp := time.Date(2026, 12, 3, 10, 0, 0, 123456789, time.UTC)
	stored := time.Date(2026, 12, 3, 9, 0, 0, 654321000, time.UTC)

	if got, source := triggerIngestionTime(map[string]any{"updated_at": stored}, true, &stamp); !got.Equal(stored) || source != asteval.TriggerIngestedAtSourceStoredRecord {
		t.Fatalf("stored fields: %s %s (the stored version wins over an event time)", got, source)
	}
	if got, source := triggerIngestionTime(map[string]any{}, false, &stamp); !got.Equal(stamp.Truncate(time.Microsecond)) || source != asteval.TriggerIngestedAtSourceIngestionEvent || got.Nanosecond()%1000 != 0 {
		t.Fatalf("event: %s %s, want microsecond truncation as PostgreSQL stores it", got, source)
	}
	// A client-supplied updated_at in an inline payload is not an ingestion time.
	if got, source := triggerIngestionTime(map[string]any{"updated_at": stored}, false, nil); !got.IsZero() || source != "" {
		t.Fatalf("inline payload: %s %s, want unknown", got, source)
	}
	if got, _ := triggerIngestionTime(map[string]any{}, true, nil); !got.IsZero() {
		t.Fatalf("stored record without updated_at: %s, want unknown", got)
	}
}

func TestPreparedObjectCarriesTriggerIngestionTime(t *testing.T) {
	t.Parallel()
	model := preparationModel()
	stored := "2026-12-03T09:00:00.654321+00:00"
	reader := stubTenantDataReader{records: []ports.TenantRecord{{ObjectID: "t", ObjectType: "transactions", Fields: map[string]any{"object_id": "t", "amount": json.Number("4"), "updated_at": stored}}}}
	req, err := prepareObject(context.Background(), "tenant", DecisionEvaluationRequest{ObjectID: "t", ObjectType: "transactions"}, model, reader, payload.NewValidator())
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 3, 9, 0, 0, 654321000, time.UTC)
	if !req.prepared.triggerIngestedAt.Equal(want) || req.prepared.triggerIngestedAtSource != asteval.TriggerIngestedAtSourceStoredRecord {
		t.Fatalf("stored: %s %s", req.prepared.triggerIngestedAt, req.prepared.triggerIngestedAtSource)
	}
	inline, err := prepareObject(context.Background(), "tenant", DecisionEvaluationRequest{ObjectID: "t", ObjectType: "transactions", Fields: map[string]any{"amount": 4, "updated_at": stored}}, model, reader, payload.NewValidator())
	if err != nil {
		t.Fatal(err)
	}
	if !inline.prepared.triggerIngestedAt.IsZero() {
		t.Fatalf("inline payload must leave the ingestion time unknown, got %s", inline.prepared.triggerIngestedAt)
	}
	event := time.Date(2026, 12, 3, 10, 0, 0, 999, time.UTC)
	fromEvent, err := prepareObject(context.Background(), "tenant", DecisionEvaluationRequest{ObjectID: "t", ObjectType: "transactions", Fields: map[string]any{"amount": 4}, IngestedAt: &event}, model, reader, payload.NewValidator())
	if err != nil {
		t.Fatal(err)
	}
	if !fromEvent.prepared.triggerIngestedAt.Equal(event.Truncate(time.Microsecond)) || fromEvent.prepared.triggerIngestedAtSource != asteval.TriggerIngestedAtSourceIngestionEvent {
		t.Fatalf("event: %s %s", fromEvent.prepared.triggerIngestedAt, fromEvent.prepared.triggerIngestedAtSource)
	}
	// The event time survives the async request body round trip.
	body, err := json.Marshal(AsyncDecisionExecutionRequest{Items: []DecisionEvaluationRequest{{ObjectID: "t", ObjectType: "transactions", IngestedAt: &event}}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded AsyncDecisionExecutionRequest
	if err := json.Unmarshal(body, &decoded); err != nil || decoded.Items[0].IngestedAt == nil || !decoded.Items[0].IngestedAt.Equal(event) {
		t.Fatalf("async body %s lost ingested_at: %v", body, err)
	}
}
