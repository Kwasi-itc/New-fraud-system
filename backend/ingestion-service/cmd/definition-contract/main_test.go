package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

type fixedModel struct{ model ingestion.PublishedDataModel }

func (f fixedModel) GetPublishedDataModel(context.Context, uuid.UUID) (ingestion.PublishedDataModel, error) {
	return f.model, nil
}

func testModel() ingestion.PublishedDataModel {
	return ingestion.PublishedDataModel{RevisionID: "rev-3", RecordLookupField: "object_id", Tables: map[string]ingestion.ObjectSchema{
		"payments": {Name: "payments", Fields: map[string]ingestion.FieldSchema{
			"amount": {Name: "amount", DataType: "float"}, "account_id": {Name: "account_id", DataType: "string"},
			"created_at": {Name: "created_at", DataType: "timestamp"}, "device": {Name: "device", DataType: "string"},
			"old": {Name: "old", DataType: "string", Archived: true},
		}},
	}}
}

func TestDefinitionContractValidatesLikeTheCreateHandlers(t *testing.T) {
	tenant := uuid.NewString()
	input := `{"tenant_id":"` + tenant + `","existing":[{"kind":"seen_value_set","name":"acct_devices"}],"definitions":[
{"kind":"profile","name":"acct_amount","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"amount"},
{"kind":"profile","name":"acct_rows","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"object_id","min_samples":5},
{"kind":"profile","name":"bad_time","table_name":"payments","entity_field":"account_id","time_field":"amount","value_field":"amount"},
{"kind":"seen_value_set","name":"acct_devices","table_name":"payments","entity_field":"account_id","value_field":"device"},
{"kind":"seen_value_set","name":"acct_old","table_name":"payments","entity_field":"account_id","value_field":"old"},
{"kind":"profile","name":"Bad","table_name":"missing","entity_field":"x","time_field":"y","value_field":"z"},
{"kind":"profile","name":"acct_amount","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"amount","retention_days":3}]}`
	var out bytes.Buffer
	if err := run(strings.NewReader(input), &out, fixedModel{testModel()}); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Revision string   `json:"model_revision"`
		Results  []result `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	r := resp.Results
	if resp.Revision != "rev-3" || len(r) != 7 {
		t.Fatalf("unexpected response %s", out.String())
	}
	want := []struct {
		valid     bool
		valueType string
		contains  string
	}{
		{true, "float", ""},
		{true, "lookup_count", ""},
		{false, "", "time_field must be TIMESTAMPTZ"},
		{false, "", "already exists"},
		{false, "", "value_field not found on table"},
		{false, "", "name must match"},
		{false, "float", "already exists"},
	}
	for i, w := range want {
		joined := strings.Join(r[i].Errors, "; ")
		if r[i].Valid != w.valid || r[i].ValueType != w.valueType || !strings.Contains(joined, w.contains) {
			t.Fatalf("definition %d: got %+v, want %+v", i, r[i], w)
		}
	}
	if !strings.Contains(strings.Join(r[5].Errors, ";"), "table_name not found in published model") ||
		!strings.Contains(strings.Join(r[6].Errors, ";"), "seen-value sets only") {
		t.Fatalf("missing findings: %+v %+v", r[5], r[6])
	}
}

// A profile with the same identity as an existing non-disabled profile, or an
// earlier one in the request, would be refused by the store at creation.
func TestDefinitionContractRejectsEquivalentProfiles(t *testing.T) {
	tenant := uuid.NewString()
	input := `{"tenant_id":"` + tenant + `","existing":[
{"kind":"profile","name":"live_amount","status":"ready","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"amount","partition_field":""},
{"kind":"profile","name":"old_rows","status":"disabled","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"object_id","partition_field":""}],
"definitions":[
{"kind":"profile","name":"dup_amount","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"amount"},
{"kind":"profile","name":"rows_again","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"object_id"},
{"kind":"profile","name":"rows_twice","table_name":"payments","entity_field":"account_id","time_field":"created_at","value_field":"object_id"}]}`
	var out bytes.Buffer
	if err := run(strings.NewReader(input), &out, fixedModel{testModel()}); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Results []result `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	r := resp.Results
	if len(r) != 3 {
		t.Fatalf("unexpected response %s", out.String())
	}
	if r[0].Valid || !strings.Contains(strings.Join(r[0].Errors, ";"), `profile "live_amount" already measures`) {
		t.Fatalf("duplicate of an active profile accepted: %+v", r[0])
	}
	if !r[1].Valid {
		t.Fatalf("a disabled profile must not block re-creation: %+v", r[1])
	}
	if r[2].Valid || !strings.Contains(strings.Join(r[2].Errors, ";"), `profile "rows_again" already measures`) {
		t.Fatalf("duplicate within the request accepted: %+v", r[2])
	}
}

func TestDefinitionContractRejectsMalformedRequests(t *testing.T) {
	for _, bad := range []string{`{"tenant_id":"bad"}`, `{"tenant_id":"` + uuid.NewString() + `","extra":1}`, `{"tenant_id":"` + uuid.NewString() + `"} {}`} {
		if err := run(strings.NewReader(bad), &bytes.Buffer{}, fixedModel{testModel()}); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	other := testModel()
	other.TenantID = uuid.New()
	if err := run(strings.NewReader(`{"tenant_id":"`+uuid.NewString()+`","definitions":[]}`), &bytes.Buffer{}, fixedModel{other}); err == nil {
		t.Fatal("accepted a model of another tenant")
	}
}
