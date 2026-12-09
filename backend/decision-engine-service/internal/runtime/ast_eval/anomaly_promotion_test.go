package ast_eval

import (
	"encoding/json"
	"reflect"
	"testing"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

func anomalyScoreNode(alias string) domainast.Node {
	return domainast.Node{Function: FunctionAnomalyScore, NamedChildren: map[string]domainast.Node{"alias": {Constant: alias}}}
}

func TestExtractAnomalyThresholds(t *testing.T) {
	score := anomalyScoreNode("payments_anomaly")
	other := anomalyScoreNode("other_alias")
	formula := domainast.Node{Function: "And", Children: []domainast.Node{
		{Function: ">=", Children: []domainast.Node{score, {Constant: 70}}},
		// Constant on the left: 90 < score means score > 90.
		{Function: "<", Children: []domainast.Node{{Constant: json.Number("90")}, score}},
		{Function: "lte", Children: []domainast.Node{score, {Function: "Constant", Constant: 99.5}}},
		// Another alias is ignored.
		{Function: ">", Children: []domainast.Node{other, {Constant: 10}}},
		// Not reducible: compared with a field, used in arithmetic.
		{Function: ">", Children: []domainast.Node{score, {Function: "Payload", Children: []domainast.Node{{Constant: "limit"}}}}},
		{Function: ">", Children: []domainast.Node{{Function: "+", Children: []domainast.Node{score, {Constant: 1}}}, {Constant: 50}}},
	}}
	got, unextracted := ExtractAnomalyThresholds(formula, "payments_anomaly")
	want := []AnomalyThreshold{{Operator: "gte", Value: 70}, {Operator: "gt", Value: 90}, {Operator: "lte", Value: 99.5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("thresholds = %+v, want %+v", got, want)
	}
	if unextracted != 2 {
		t.Fatalf("unextracted = %d, want 2", unextracted)
	}
	if got, n := ExtractAnomalyThresholds(formula, "absent"); len(got) != 0 || n != 0 {
		t.Fatalf("absent alias = %+v %d", got, n)
	}
}

func TestFeatureNotReplayable(t *testing.T) {
	payload := func(f string) domainast.Node {
		return domainast.Node{Function: "Payload", Children: []domainast.Node{{Constant: f}}}
	}
	replayable := domainast.Node{Function: "Divide", Children: []domainast.Node{payload("amount"),
		{Function: "Coalesce", Children: []domainast.Node{payload("limit"), {Constant: 1}}}}}
	if got := FeatureNotReplayable(replayable); len(got) != 0 {
		t.Fatalf("replayable feature reported %v", got)
	}
	// State that may have changed since the decision (aggregates over later
	// records, mutable lists) cannot be replayed.
	stateful := domainast.Node{Function: "Add", Children: []domainast.Node{
		{Function: "Aggregator", NamedChildren: map[string]domainast.Node{"aggregator": {Constant: "COUNT"}}},
		{Function: "Aggregator", NamedChildren: map[string]domainast.Node{"aggregator": {Constant: "SUM"}}},
		payload("amount"),
	}}
	if got := FeatureNotReplayable(stateful); !reflect.DeepEqual(got, []string{"aggregator"}) {
		t.Fatalf("stateful feature = %v, want [aggregator]", got)
	}
}
