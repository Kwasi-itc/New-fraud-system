package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
)

func TestCatalogExamplesAreCanonicalAndKeepASTMeaning(t *testing.T) {
	catalog, err := canonicalFunctionCatalog()
	if err != nil {
		t.Fatal(err)
	}
	original := ast_eval.SupportedFunctionCatalog()
	if len(catalog) != len(original) {
		t.Fatal("catalog lost functions")
	}
	for index, descriptor := range catalog {
		var before, after ast.Node
		if err := json.Unmarshal([]byte(original[index].Example), &before); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(descriptor.Example), &after); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("changed %s example semantics", descriptor.Name)
		}
		var node map[string]any
		if err := json.Unmarshal([]byte(descriptor.Example), &node); err != nil {
			t.Fatal(err)
		}
		var check func(map[string]any)
		check = func(node map[string]any) {
			for key := range node {
				if key != "function" && key != "constant" && key != "children" && key != "named_children" {
					t.Errorf("%s contains noncanonical key %s", descriptor.Name, key)
				}
			}
			if children, ok := node["children"].([]any); ok {
				for _, child := range children {
					check(child.(map[string]any))
				}
			}
			if children, ok := node["named_children"].(map[string]any); ok {
				for _, child := range children {
					check(child.(map[string]any))
				}
			}
		}
		check(node)
	}
}

func TestCanonicalExamplesPreserveLiteralObjectsAndNulls(t *testing.T) {
	var node map[string]any
	if err := json.Unmarshal([]byte(`{"name":"List","children":[{"constant":null},{"constant":false},{"constant":{"name":"literal-name","function":"literal-function"}}]}`), &node); err != nil {
		t.Fatal(err)
	}
	canonicalExampleNode(node)
	children := node["children"].([]any)
	if value, exists := children[0].(map[string]any)["constant"]; !exists || value != nil {
		t.Fatal("lost explicit null")
	}
	if children[1].(map[string]any)["constant"] != false {
		t.Fatal("lost false constant")
	}
	if children[2].(map[string]any)["constant"].(map[string]any)["name"] != "literal-name" {
		t.Fatal("rewrote literal object")
	}
}

func TestCanonicalAggregateExampleUsesDeploymentPolicy(t *testing.T) {
	catalog, err := canonicalFunctionCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var aggregate json.RawMessage
	for _, descriptor := range catalog {
		if descriptor.Name == "Aggregator" {
			aggregate = json.RawMessage(descriptor.Example)
		}
	}
	if len(aggregate) == 0 {
		t.Fatal("missing aggregate example")
	}
	formula, err := json.Marshal(map[string]any{"function": "gt", "children": []any{aggregate, map[string]any{"constant": 1000}}})
	if err != nil {
		t.Fatal(err)
	}
	model := ports.TenantModel{Tables: map[string]ports.TenantModelTable{"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
		"amount": {Name: "amount", Type: "float"}, "owner_id": {Name: "owner_id", Type: "string"},
	}}}}
	candidate := service.CandidateDefinition{ObjectType: "transactions", TriggerFormula: json.RawMessage(`{"constant":true}`), ScoreReviewThreshold: 1, ScoreBlockAndReviewThreshold: 10, ScoreDeclineThreshold: 20,
		Rules: []service.CandidateRule{{Name: "Aggregate", Formula: formula, ScoreModifier: 5}}}
	validator := service.ValidationService{}
	validator.SetAggregatePushdownPolicy("enabled", []string{"sum"})
	if result := validator.ValidateCandidateWithModel(model, candidate); !result.Valid {
		t.Fatalf("rejected supported aggregate: %#v", result)
	}
	validator.SetAggregatePushdownPolicy("enabled", []string{"count"})
	if result := validator.ValidateCandidateWithModel(model, candidate); result.Valid {
		t.Fatal("accepted disabled sum aggregate")
	}
}
