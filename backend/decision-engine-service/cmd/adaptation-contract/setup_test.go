package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const setupTenant = "22222222-2222-4222-8222-222222222222"

// setupModelServer serves a fixed tenant model to the signed data-model client.
func setupModelServer(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "test.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data_model":{"revision_id":"rev-9","ingestion_contract":{"record_lookup_field":"object_id"},"tables":{"payments":{"name":"payments","fields":{
"amount":{"name":"amount","data_type":"float"},"account_id":{"name":"account_id","data_type":"string"},
"channel":{"name":"channel","data_type":"string"},"created_at":{"name":"created_at","data_type":"timestamp"}}}}}}`))
	}))
	t.Cleanup(server.Close)
	t.Setenv("DATA_MODEL_SERVICE_URL", server.URL)
	t.Setenv("PLATFORM_AUTH_SIGNING_KEY_FILE", keyFile)
	t.Setenv("PLATFORM_AUTH_SIGNING_KEY_ID", "test-key")
	t.Setenv("PLATFORM_AUTH_SERVICE_ID", "adaptation-review")
}

func runContract(t *testing.T, input string) map[string]json.RawMessage {
	t.Helper()
	var output bytes.Buffer
	if err := run(strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(output.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

const ref = `{"function":"field_ref","named_children":{"field":{"constant":"amount"}}}`

func zScore(profile string) string {
	return `{"function":"z_score","named_children":{"value":` + ref + `,"profile":{"constant":"` + profile + `"}}}`
}

func TestHourlyResponseKeysUnchanged(t *testing.T) {
	setupModelServer(t)
	out := runContract(t, `{"tenant_id":"`+setupTenant+`","candidates":[]}`)
	keys := []string{}
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "aggregate_policy,model,rule_functions,validations" {
		t.Fatalf("hourly response keys changed: %v", keys)
	}
}

func TestSetupValidatesAgainstExistingAndProposedDefinitions(t *testing.T) {
	setupModelServer(t)
	rule := func(profile string) string {
		return `{"name":"High z","formula":{"function":"gte","children":[` + zScore(profile) + `,{"constant":4}]},"score_modifier":30}`
	}
	input := `{"tenant_id":"` + setupTenant + `",
"statistical_definitions":{"existing":[{"kind":"profile","name":"building","status":"backfilling","table_name":"payments","entity_field":"account_id","value_field":"amount","value_type":"float"}],
 "proposed":[{"kind":"profile","name":"acct_amount","table_name":"payments","entity_field":"account_id","value_field":"amount","value_type":"float"}]},
"candidates":[{"object_type":"payments","trigger_formula":{"constant":true},"score_review_threshold":20,"score_block_and_review_threshold":50,"score_decline_threshold":80,
 "rules":[` + rule("acct_amount") + `,` + rule("nowhere") + `,` + rule("building") + `]}],
"feature_sets":[{"name":"payments_setup","object_type":"payments","features":[
 {"name":"amount_z","kind":"numeric","expression":` + zScore("acct_amount") + `,"null_policy":{"impute":0,"missing_indicator":true}},
 {"name":"channel_flag","kind":"numeric","expression":{"function":"field_ref","named_children":{"field":{"constant":"channel"}}},"null_policy":{"impute":0,"missing_indicator":false}}]}]}`
	out := runContract(t, input)
	var validations []struct {
		Valid       bool `json:"valid"`
		RuleResults []struct {
			Valid  bool     `json:"valid"`
			Errors []string `json:"errors"`
		} `json:"rule_results"`
	}
	if err := json.Unmarshal(out["validations"], &validations); err != nil || len(validations) != 1 {
		t.Fatalf("validations: %s", out["validations"])
	}
	rules := validations[0].RuleResults
	if len(rules) != 3 || !rules[0].Valid || rules[1].Valid || rules[2].Valid ||
		!strings.Contains(strings.Join(rules[1].Errors, ";"), "not defined") || !strings.Contains(strings.Join(rules[2].Errors, ";"), "not ready") {
		t.Fatalf("unexpected rule results: %s", out["validations"])
	}
	var refs [][][]reference
	if err := json.Unmarshal(out["candidate_references"], &refs); err != nil {
		t.Fatal(err)
	}
	if len(refs[0]) != 4 || len(refs[0][0]) != 0 || refs[0][1][0].Source != "proposed" || refs[0][2][0].Source != "missing" ||
		refs[0][3][0].Source != "existing" || refs[0][3][0].Status != "backfilling" {
		t.Fatalf("unexpected references: %s", out["candidate_references"])
	}
	var features []featureSetValidation
	if err := json.Unmarshal(out["feature_validations"], &features); err != nil || len(features) != 1 {
		t.Fatalf("feature validations: %s", out["feature_validations"])
	}
	f := features[0]
	if f.Valid || len(f.Details) != 1 || f.Details[0].Feature != "channel_flag" || f.Details[0].Code != "kind_mismatch" ||
		len(f.Features) != 2 || f.Features[0].References[0].Name != "acct_amount" || f.Features[0].References[0].Source != "proposed" {
		t.Fatalf("unexpected feature validation: %s", out["feature_validations"])
	}
	for _, key := range []string{"feature_functions", "name_constraints"} {
		if len(out[key]) < 3 {
			t.Fatalf("missing %s", key)
		}
	}
}

func TestSetupReportsEveryFeatureShapeFinding(t *testing.T) {
	setupModelServer(t)
	out := runContract(t, `{"tenant_id":"`+setupTenant+`","feature_sets":[{"name":"Bad Name","object_type":"payments","features":[
 {"name":"A","kind":"numeric","expression":`+ref+`,"null_policy":{"impute":0,"missing_indicator":false}},
 {"name":"b","kind":"text","expression":`+ref+`,"null_policy":{"impute":0,"missing_indicator":false}}]}]}`)
	var features []featureSetValidation
	if err := json.Unmarshal(out["feature_validations"], &features); err != nil {
		t.Fatal(err)
	}
	codes := []string{}
	for _, d := range features[0].Details {
		codes = append(codes, d.Code)
	}
	if strings.Join(codes, ",") != "invalid_name,invalid_name,invalid_kind" {
		t.Fatalf("unexpected details: %s", out["feature_validations"])
	}
}
