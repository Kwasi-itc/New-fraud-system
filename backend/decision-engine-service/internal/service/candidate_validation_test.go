package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

func TestCandidateValidationUsesExistingASTTypesAndPolicy(t *testing.T) {
	model := ports.TenantModel{RevisionID: "revision-1", Tables: map[string]ports.TenantModelTable{
		"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
			"amount": {Name: "amount", Type: "float"}, "old_amount": {Name: "old_amount", Type: "float", Archived: true},
		}},
	}}
	base := CandidateDefinition{ObjectType: "transactions", TriggerFormula: json.RawMessage(`{"constant":true}`),
		ScoreReviewThreshold: 1, ScoreBlockAndReviewThreshold: 10, ScoreDeclineThreshold: 20,
		Rules: []CandidateRule{{Name: "Amount", Formula: json.RawMessage(`{"function":"gt","children":[{"function":"field_ref","named_children":{"field":{"constant":"amount"}}},{"constant":10000}]}`), ScoreModifier: 5}},
	}
	validator := ValidationService{}
	valid := validator.ValidateCandidateWithModel(model, base)
	if !valid.Valid || valid.ModelRevision != "revision-1" {
		t.Fatalf("unexpected validation: %#v", valid)
	}
	for _, field := range []string{"missing", "old_amount"} {
		candidate := base
		candidate.Rules = append([]CandidateRule(nil), base.Rules...)
		candidate.Rules[0].Formula = json.RawMessage(strings.ReplaceAll(string(base.Rules[0].Formula), `"amount"`, `"`+field+`"`))
		if validator.ValidateCandidateWithModel(model, candidate).Valid {
			t.Fatalf("accepted field %s", field)
		}
	}
	if len(model.Tables["transactions"].Fields) != 2 {
		t.Fatal("validation mutated shared model")
	}
	badTypes := base
	badTypes.Rules = []CandidateRule{{Name: "Bad types", Formula: json.RawMessage(`{"function":"gt","children":[{"constant":1},{"constant":"100"}]}`)}}
	if validator.ValidateCandidateWithModel(model, badTypes).Valid {
		t.Fatal("accepted incompatible operands")
	}
	badThresholds := base
	badThresholds.ScoreReviewThreshold = 30
	if validator.ValidateCandidateWithModel(model, badThresholds).Valid {
		t.Fatal("accepted unordered thresholds")
	}
	unknownObject := base
	unknownObject.ObjectType = "other_tenant_table"
	if validator.ValidateCandidateWithModel(model, unknownObject).Valid {
		t.Fatal("accepted unavailable object type")
	}
}

func TestCandidateValidationRejectsNonBooleanAndArchivedTables(t *testing.T) {
	model := ports.TenantModel{Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{}}}}
	validator := ValidationService{}
	candidate := CandidateDefinition{ObjectType: "transactions", TriggerFormula: json.RawMessage(`{"constant":true}`), Rules: []CandidateRule{{Name: "Number", Formula: json.RawMessage(`{"constant":5}`)}}}
	if validator.ValidateCandidateWithModel(model, candidate).Valid {
		t.Fatal("accepted nonboolean rule")
	}
	table := model.Tables["transactions"]
	table.Archived = true
	model.Tables["transactions"] = table
	if validator.ValidateCandidateWithModel(model, candidate).Valid {
		t.Fatal("accepted archived table")
	}
}
