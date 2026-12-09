package screening

import (
	"testing"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
)

// A trigger condition stored before null semantics existed is decoded as
// two-valued (still canonical, so still editable) and keeps matching a
// present-but-null field with neq; a three-valued trigger does not.
func TestScreeningConditionNullSemantics(t *testing.T) {
	r := AuthoringRule{ID: uuid.NewString(), InboxID: uuid.NewString(), Name: "Conditional", EntityType: "Person", NameField: "name", Outcomes: []string{"approve"},
		Condition: &workflow.ConditionTree{Kind: "payload", Field: "channel", Operator: "neq", Value: []byte(`"web"`)}}
	got, ok := DecodeAuthoring(Config{ID: r.ID, Name: r.Name, Provider: "opensanctions", ConfigJSON: r.ConfigJSON(), AllowedOutcomes: r.Outcomes, ReviewInboxID: &r.InboxID})
	if !ok || got.Condition.NullSemantics != workflow.NullSemanticsTwoValued || !got.Condition.Matches("approve", map[string]any{"channel": nil}) {
		t.Fatalf("legacy trigger: %+v %v", got.Condition, ok)
	}
	// Echoing the decoded rule back stores an explicit two_valued that still
	// decodes canonically.
	again, ok := DecodeAuthoring(Config{ID: r.ID, Name: r.Name, Provider: "opensanctions", ConfigJSON: got.ConfigJSON(), AllowedOutcomes: r.Outcomes, ReviewInboxID: &r.InboxID})
	if !ok || again.Condition.NullSemantics != workflow.NullSemanticsTwoValued {
		t.Fatalf("echo: %+v %v", again.Condition, ok)
	}
	three := r.Condition.WithNullSemantics(workflow.NullSemanticsThreeValued)
	r.Condition = &three
	got, ok = DecodeAuthoring(Config{ID: r.ID, Name: r.Name, Provider: "opensanctions", ConfigJSON: r.ConfigJSON(), AllowedOutcomes: r.Outcomes, ReviewInboxID: &r.InboxID})
	if !ok || got.Condition.Matches("approve", map[string]any{"channel": nil}) {
		t.Fatalf("three-valued trigger: %+v %v", got.Condition, ok)
	}
}
