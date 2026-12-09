package anomaly_test

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// Shape validation keeps its historical messages (clients may still parse
// them) and adds one structured detail with a stable code.
func TestFeatureShapeValidationDetails(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func([]anomaly.Feature) []anomaly.Feature
		feature string
		code    string
		message string
	}{
		{"bad name", func(f []anomaly.Feature) []anomaly.Feature { f[0].Name = "Amount"; return f }, "Amount", anomaly.DetailCodeInvalidName,
			`feature name "Amount" must match ^[a-z][a-z0-9_]{0,62}$ and must not end with "__missing"`},
		{"duplicate", func(f []anomaly.Feature) []anomaly.Feature { f[1].Name = "amount"; return f }, "amount", anomaly.DetailCodeDuplicateName,
			`feature name "amount" is used twice`},
		{"unknown kind", func(f []anomaly.Feature) []anomaly.Feature { f[0].Kind = "text"; return f }, "amount", anomaly.DetailCodeInvalidKind,
			`feature "amount": kind must be numeric, boolean or categorical`},
		{"categories numeric", func(f []anomaly.Feature) []anomaly.Feature { f[0].Categories = []string{"a"}; return f }, "amount", anomaly.DetailCodeCategoriesNotAllowed,
			`feature "amount": categories are only allowed for categorical features`},
		{"no categories", func(f []anomaly.Feature) []anomaly.Feature { f[2].Categories = nil; return f }, "currency", anomaly.DetailCodeInvalidCategories,
			fmt.Sprintf(`feature "currency": categorical features need 1 to %d categories`, anomaly.MaxCategories)},
		{"non-finite impute", func(f []anomaly.Feature) []anomaly.Feature { f[0].NullPolicy.Impute = math.Inf(1); return f }, "amount", anomaly.DetailCodeInvalidImpute,
			`feature "amount": null_policy.impute must be a finite number`},
		{"constant expression", func(f []anomaly.Feature) []anomaly.Feature { f[0].Expression = domainast.Node{Constant: 1.0}; return f }, "amount", anomaly.DetailCodeConstantExpression,
			`feature "amount": expression must be a function, not a constant`},
	}
	for _, tc := range cases {
		err := anomaly.ValidateFeatureList(tc.mutate(sampleFeatures()))
		var invalid *anomaly.Error
		if !errors.As(err, &invalid) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if invalid.Code != "invalid_request" || invalid.Message != tc.message {
			t.Errorf("%s: message = %q, want %q", tc.name, invalid.Message, tc.message)
		}
		if len(invalid.Details) != 1 || invalid.Details[0].Feature != tc.feature || invalid.Details[0].Code != tc.code {
			t.Errorf("%s: details = %+v", tc.name, invalid.Details)
		}
		// Name findings keep their historical "feature name ..." message; every
		// other finding renders exactly as the message.
		if tc.code != anomaly.DetailCodeInvalidName && tc.code != anomaly.DetailCodeDuplicateName && anomaly.JoinDetails(invalid.Details) != invalid.Message {
			t.Errorf("%s: details %+v do not render the message %q", tc.name, invalid.Details, invalid.Message)
		}
	}
	err := anomaly.ValidateFeatureList(nil)
	var invalid *anomaly.Error
	if !errors.As(err, &invalid) || invalid.Message != fmt.Sprintf("a feature set needs 1 to %d features", anomaly.MaxFeatures) ||
		len(invalid.Details) != 1 || invalid.Details[0].Feature != "" || invalid.Details[0].Code != anomaly.DetailCodeFeatureCount {
		t.Fatalf("empty list: %+v", err)
	}
}

func TestInvalidFeatureSetJoinsDetailsInOrder(t *testing.T) {
	details := []anomaly.Detail{
		{Feature: "a", Code: anomaly.DetailCodeInvalidExpression, Message: "unknown field nope"},
		{Code: anomaly.DetailCodeTooManyAggregators, Message: "a feature set may use at most 8 Aggregator nodes (has 9)"},
		{Feature: "b", Code: anomaly.DetailCodeKindMismatch, Message: "kind numeric needs a number expression, got string"},
	}
	err := anomaly.InvalidFeatureSet("feature set is invalid: ", details)
	want := `feature set is invalid: feature "a": unknown field nope; a feature set may use at most 8 Aggregator nodes (has 9); feature "b": kind numeric needs a number expression, got string`
	if err.Code != "invalid_request" || err.Message != want || err.Error() != want || len(err.Details) != 3 {
		t.Fatalf("error = %+v", err)
	}
}
