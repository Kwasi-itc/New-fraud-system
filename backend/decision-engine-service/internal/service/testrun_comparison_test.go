package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

func liveResult(outcome decision.Outcome, score int, rules ...[3]string) DecisionEvaluationResult {
	res := DecisionEvaluationResult{Triggered: true, Decision: &decision.Decision{Outcome: outcome, Score: score}, semantics: "v2", stableRuleIDs: map[string]string{}}
	for _, r := range rules { // id, name, outcome; stable id = "s-" + name
		res.RuleExecutions = append(res.RuleExecutions, decision.RuleExecution{RuleID: r[0], RuleName: r[1], Outcome: r[2]})
		res.stableRuleIDs[r[0]] = "s-" + r[1]
	}
	return res
}

func draftResult(outcome decision.Outcome, score int, rules ...[4]string) phantomEvaluation {
	out := phantomEvaluation{decision: &decision.PhantomDecision{Outcome: outcome, Score: score}, semantics: "v3"}
	for _, r := range rules { // id, name, outcome, stable id
		out.executions = append(out.executions, decision.PhantomRuleExecution{RuleID: r[0], RuleName: r[1], Outcome: r[2]})
		out.stableRuleIDs = append(out.stableRuleIDs, r[3])
		out.evaluations = append(out.evaluations, &domainast.EvaluationNode{Function: "gt", ReturnValue: r[2] == "hit"})
	}
	return out
}

func TestCompareLiveDraftCategories(t *testing.T) {
	t.Parallel()
	live := liveResult(decision.OutcomeDecline, 30, [3]string{"l1", "nulls", "hit"}, [3]string{"l2", "big", "no_hit"}, [3]string{"l3", "gone", "no_hit"})
	draft := draftResult(decision.OutcomeApprove, 1,
		[4]string{"d1", "nulls renamed", "skipped", "s-nulls"}, // matched by stable id despite rename
		[4]string{"d2", "big", "no_hit", ""},                   // matched by name, unchanged
		[4]string{"d3", "new", "hit", "s-new"})                 // draft only
	cmp := compareLiveDraft(live, draft)
	if cmp.Category != decision.OutcomeChangeOutcome || cmp.LiveSemantics != "v2" || cmp.DraftSemantics != "v3" || cmp.LiveScore != 30 || cmp.DraftScore != 1 {
		t.Fatalf("comparison %#v", cmp)
	}
	if len(cmp.RuleChanges) != 3 {
		t.Fatalf("rule changes %#v", cmp.RuleChanges)
	}
	want := []TestRunRuleChange{
		{RuleName: "nulls renamed", StableRuleID: "s-nulls", LiveRuleID: "l1", DraftRuleID: "d1", LiveOutcome: "hit", DraftOutcome: "skipped", MatchedBy: "stable_rule_id", EvaluationStored: true},
		{RuleName: "new", StableRuleID: "s-new", DraftRuleID: "d3", LiveOutcome: RuleOutcomeAbsent, DraftOutcome: "hit", MatchedBy: "none", EvaluationStored: true},
		{RuleName: "gone", StableRuleID: "s-gone", LiveRuleID: "l3", LiveOutcome: "no_hit", DraftOutcome: RuleOutcomeAbsent, MatchedBy: "none"},
	}
	for i := range want {
		if cmp.RuleChanges[i] != want[i] {
			t.Fatalf("change %d = %#v, want %#v", i, cmp.RuleChanges[i], want[i])
		}
	}
	// Only differing executions carry a live outcome and a tree.
	if draft.executions[0].LiveOutcome != "hit" || draft.executions[0].Evaluation == nil ||
		draft.executions[1].LiveOutcome != "" || draft.executions[1].Evaluation != nil ||
		draft.executions[2].LiveOutcome != RuleOutcomeAbsent || draft.executions[2].Evaluation == nil {
		t.Fatalf("executions %#v", draft.executions)
	}

	cases := []struct {
		name  string
		live  DecisionEvaluationResult
		draft phantomEvaluation
		want  string
	}{
		{"trigger", liveResult(decision.OutcomeApprove, 0), phantomEvaluation{semantics: "v3"}, decision.OutcomeChangeTrigger},
		{"neither triggered", DecisionEvaluationResult{}, phantomEvaluation{semantics: "v3"}, decision.OutcomeChangeNone},
		{"score", liveResult(decision.OutcomeApprove, 0, [3]string{"l", "r", "no_hit"}), draftResult(decision.OutcomeApprove, 5, [4]string{"d", "r", "hit", "s-r"}), decision.OutcomeChangeScore},
		{"rule outcomes", liveResult(decision.OutcomeApprove, 0, [3]string{"l", "r", "no_hit"}), draftResult(decision.OutcomeApprove, 0, [4]string{"d", "r", "skipped", "s-r"}), decision.OutcomeChangeRuleOutcomes},
		{"unchanged", liveResult(decision.OutcomeApprove, 0, [3]string{"l", "r", "no_hit"}), draftResult(decision.OutcomeApprove, 0, [4]string{"d", "r", "no_hit", "s-r"}), decision.OutcomeChangeNone},
	}
	for _, tc := range cases {
		got := compareLiveDraft(tc.live, tc.draft)
		if got.Category != tc.want {
			t.Fatalf("%s: category %s, want %s (%#v)", tc.name, got.Category, tc.want, got)
		}
		if tc.want == decision.OutcomeChangeTrigger && len(got.RuleChanges) != 0 {
			t.Fatalf("trigger change lists rule changes: %#v", got.RuleChanges)
		}
	}
	// Duplicate live names never match by name.
	dup := liveResult(decision.OutcomeApprove, 0, [3]string{"l1", "same", "hit"}, [3]string{"l2", "same", "hit"})
	dup.stableRuleIDs = map[string]string{}
	got := compareLiveDraft(dup, draftResult(decision.OutcomeApprove, 0, [4]string{"d", "same", "hit", ""}))
	if got.RuleChanges[0].MatchedBy != "none" || len(got.RuleChanges) != 3 {
		t.Fatalf("ambiguous name matched: %#v", got.RuleChanges)
	}
}

func TestBoundPhantomEvaluation(t *testing.T) {
	t.Parallel()
	small := &domainast.EvaluationNode{Function: "gt", ReturnValue: true}
	if got := decision.BoundPhantomEvaluation(small, 0); got != small {
		t.Fatalf("small tree replaced: %#v", got)
	}
	big := &domainast.EvaluationNode{Function: "is_in_list", ReturnValue: false, Children: []domainast.EvaluationNode{{Constant: strings.Repeat("x", decision.MaxPhantomEvaluationBytes)}}}
	got := decision.BoundPhantomEvaluation(big, 0)
	if got == big || got.Details["evaluation_omitted"] != decision.PhantomEvaluationOmittedTooLarge || got.ReturnValue != false || got.Function != "is_in_list" || len(got.Children) != 0 {
		t.Fatalf("large tree: %#v", got)
	}
	if size, _ := got.Details["evaluation_bytes"].(int); size <= decision.MaxPhantomEvaluationBytes {
		t.Fatalf("large tree size %#v", got.Details)
	}
	got = decision.BoundPhantomEvaluation(small, decision.MaxPhantomEvaluationsPerDecision)
	if got == small || got.Details["evaluation_omitted"] != decision.PhantomEvaluationOmittedDecisionLimit {
		t.Fatalf("per-decision limit: %#v", got)
	}
	// The per-decision cap applies across one comparison.
	live := liveResult(decision.OutcomeApprove, 0)
	rules := make([][4]string, 0, decision.MaxPhantomEvaluationsPerDecision+2)
	for i := 0; i < decision.MaxPhantomEvaluationsPerDecision+2; i++ {
		rules = append(rules, [4]string{"d", "r" + string(rune('a'+i)), "hit", ""})
	}
	draft := draftResult(decision.OutcomeApprove, 0, rules...)
	compareLiveDraft(live, draft)
	full, stubbed := 0, 0
	for _, exec := range draft.executions {
		if exec.Evaluation != nil && exec.Evaluation.Details["evaluation_omitted"] == decision.PhantomEvaluationOmittedDecisionLimit {
			stubbed++
		} else if exec.Evaluation != nil {
			full++
		}
	}
	if full != decision.MaxPhantomEvaluationsPerDecision || stubbed != 2 {
		t.Fatalf("stored %d full and %d stub trees", full, stubbed)
	}
}

// TestPhantomEvaluationTreeSizes measures the evaluation trees of realistic
// rules (the justification for decision.MaxPhantomEvaluationBytes).
func TestPhantomEvaluationTreeSizes(t *testing.T) {
	t.Parallel()
	field := func(name string) domainast.Node {
		return domainast.Node{Function: "field_ref", NamedChildren: map[string]domainast.Node{"field": {Constant: name}}}
	}
	fn := func(name string, children ...domainast.Node) domainast.Node {
		return domainast.Node{Function: name, Children: children}
	}
	list := make([]any, 50)
	for i := range list {
		list[i] = "country-" + string(rune('A'+i%26)) + string(rune('A'+i/26))
	}
	formulas := map[string]domainast.Node{
		"threshold":          fn("gt", field("amount"), domainast.Node{Constant: 1000.0}),
		"three conditions":   fn("and", fn("gt", field("amount"), domainast.Node{Constant: 1000.0}), fn("eq", field("channel"), domainast.Node{Constant: "web"}), fn("not", fn("eq", field("optional_field"), domainast.Node{Constant: "card"}))),
		"50-value list":      fn("in", field("country"), domainast.Node{Constant: list}),
		"nested any/all (9)": fn("or", fn("and", fn("gt", field("amount"), domainast.Node{Constant: 1.0}), fn("lt", field("amount"), domainast.Node{Constant: 5.0}), fn("eq", field("channel"), domainast.Node{Constant: "pos"})), fn("and", fn("gt", field("amount"), domainast.Node{Constant: 100.0}), fn("eq", field("channel"), domainast.Node{Constant: "web"}), fn("eq", field("country"), domainast.Node{Constant: "country-AA"})), fn("and", fn("gte", field("amount"), domainast.Node{Constant: 1000.0}), fn("neq", field("channel"), domainast.Node{Constant: "atm"}), fn("eq", field("optional_field"), domainast.Node{Constant: "x"}))),
	}
	rt := asteval.Runtime{TenantID: "t1", ObjectType: "transactions", EvaluationSemantics: scenario.EvaluationSemanticsV3,
		Fields: map[string]any{"amount": 1500.0, "channel": "web", "country": "country-ZZ", "optional_field": nil}}
	for name, node := range formulas {
		raw, _ := json.Marshal(node)
		_, tree, _ := asteval.EvaluateFormulaWithEvidence(context.Background(), raw, rt)
		encoded, err := json.Marshal(tree)
		if err != nil || tree == nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s: %d bytes", name, len(encoded))
		if len(encoded) > decision.MaxPhantomEvaluationBytes/2 {
			t.Fatalf("%s tree %d bytes: a realistic rule should fit well under the bound", name, len(encoded))
		}
	}
}

// Live-only rule changes are the part of the changed-rule count that has no
// phantom rule execution; the count stays exact beyond the stored bound.
func TestLiveOnlyRuleChangesAreCountedAndBounded(t *testing.T) {
	changes := []TestRunRuleChange{
		{RuleName: "both", LiveRuleID: "l1", DraftRuleID: "d1", LiveOutcome: "hit", DraftOutcome: "no_hit"},
		{RuleName: "draft only", DraftRuleID: "d2", LiveOutcome: RuleOutcomeAbsent, DraftOutcome: "hit"},
	}
	for i := 0; i < decision.MaxStoredLiveOnlyRuleChanges+1; i++ {
		changes = append(changes, TestRunRuleChange{RuleName: "live only", LiveRuleID: "l", StableRuleID: "s", LiveOutcome: "hit", DraftOutcome: RuleOutcomeAbsent})
	}
	count, stored := liveOnlyRuleChanges(changes)
	if count != decision.MaxStoredLiveOnlyRuleChanges+1 || len(stored) != decision.MaxStoredLiveOnlyRuleChanges {
		t.Fatalf("count %d stored %d", count, len(stored))
	}
	if stored[0] != (decision.LiveOnlyRuleChange{RuleName: "live only", LiveRuleID: "l", StableRuleID: "s", LiveOutcome: "hit"}) {
		t.Fatalf("stored[0] = %+v", stored[0])
	}
	if count, stored := liveOnlyRuleChanges(changes[:2]); count != 0 || stored != nil {
		t.Fatalf("no live-only changes: %d %v", count, stored)
	}
}
