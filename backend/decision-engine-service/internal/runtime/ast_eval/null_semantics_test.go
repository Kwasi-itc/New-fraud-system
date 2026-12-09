package ast_eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// Null semantics: v3 makes null a value (README "Rule evaluation semantics");
// v1 and v2 keep their published behaviour.

func nfield(name string) domainast.Node {
	return domainast.Node{Function: "field_ref", NamedChildren: map[string]domainast.Node{"field": {Constant: name}}}
}

func nconst(value any) domainast.Node { return domainast.Node{Constant: value} }

func nfn(function string, children ...domainast.Node) domainast.Node {
	return domainast.Node{Function: function, Children: children}
}

// nullFields: "missing" is null, "present" is not.
func nullRuntime(semantics string) Runtime {
	return Runtime{
		TenantID: "t1", ObjectID: "o1", ObjectType: "transactions", Now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		Fields: map[string]any{
			"missing": nil, "amount": 50.0, "name": "alice", "when": "2026-12-01T10:00:00Z",
			"tags": []any{"a", "b"}, "flag": true,
		},
		EvaluationSemantics: semantics,
	}
}

func mustEval(t *testing.T, node domainast.Node, rt Runtime) any {
	t.Helper()
	value, err := EvaluateNode(context.Background(), node, rt)
	if err != nil {
		t.Fatalf("EvaluateNode(%s) error = %v", node.Function, err)
	}
	return value
}

// TestV3OperatorNullTruthTable covers every null-aware operator with a null
// left operand, a null right operand, both null, and no null.
func TestV3OperatorNullTruthTable(t *testing.T) {
	t.Parallel()
	rt := nullRuntime(SemanticsV3)
	null := nfield("missing")
	type row struct {
		function    string
		left, right domainast.Node
		nonNull     any // value with both operands present
	}
	rows := []row{
		{"eq", nfield("amount"), nconst(50.0), true},
		{"neq", nfield("amount"), nconst(50.0), false},
		{"gt", nfield("amount"), nconst(10.0), true},
		{"gte", nfield("amount"), nconst(50.0), true},
		{"lt", nfield("amount"), nconst(10.0), false},
		{"lte", nfield("amount"), nconst(50.0), true},
		{"=", nfield("amount"), nconst(50.0), true},
		{"!=", nfield("amount"), nconst(50.0), false},
		{"in", nfield("name"), nconst([]any{"alice", "bob"}), true},
		{"IsInList", nfield("name"), nconst([]any{"bob"}), false},
		{"IsNotInList", nfield("name"), nconst([]any{"bob"}), true},
		{"contains", nfield("name"), nconst("lic"), true},
		{"contains", nfield("tags"), nconst("a"), true},
		{"StringNotContain", nfield("name"), nconst("lic"), false},
		{"ContainsAnyOf", nfield("name"), nconst([]any{"LI"}), true},
		{"ContainsNoneOf", nfield("name"), nconst([]any{"LI"}), false},
		{"starts_with", nfield("name"), nconst("al"), true},
		{"ends_with", nfield("name"), nconst("ce"), true},
		{"add", nfield("amount"), nconst(1.0), 51.0},
		{"subtract", nfield("amount"), nconst(1.0), 49.0},
		{"multiply", nfield("amount"), nconst(2.0), 100.0},
		{"divide", nfield("amount"), nconst(2.0), 25.0},
	}
	for _, r := range rows {
		r := r
		t.Run(r.function, func(t *testing.T) {
			if got := mustEval(t, nfn(r.function, r.left, r.right), rt); !reflect.DeepEqual(got, r.nonNull) {
				t.Fatalf("%s(present, present) = %#v, want %#v", r.function, got, r.nonNull)
			}
			for label, node := range map[string]domainast.Node{
				"null left":  nfn(r.function, null, r.right),
				"null right": nfn(r.function, r.left, null),
				"both null":  nfn(r.function, null, null),
			} {
				if got := mustEval(t, node, rt); got != nil {
					t.Fatalf("%s %s = %#v, want null", r.function, label, got)
				}
			}
		})
	}
	unary := []struct {
		node    domainast.Node
		nonNull any
	}{
		{nfn("not", nfn("gt", nfield("amount"), nconst(1.0))), false},
		{nfn("lower", nfield("name")), "alice"},
		{nfn("upper", nfield("name")), "ALICE"},
		{nfn("parse_time", nfield("when")), time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
		{domainast.Node{Function: "matches_pattern", Children: []domainast.Node{nfield("name"), nconst("^a")}}, true},
	}
	for _, u := range unary {
		if got := mustEval(t, u.node, rt); !reflect.DeepEqual(got, u.nonNull) {
			t.Fatalf("%s(present) = %#v, want %#v", u.node.Function, got, u.nonNull)
		}
		nullNode := u.node
		nullNode.Children = append([]domainast.Node{null}, u.node.Children[1:]...)
		if u.node.Function == "not" {
			nullNode.Children = []domainast.Node{nfn("gt", null, nconst(1.0))}
		}
		if got := mustEval(t, nullNode, rt); got != nil {
			t.Fatalf("%s(null) = %#v, want null", u.node.Function, got)
		}
	}
}

// TestV3MembershipFollowsSQLIn pins the list-element rules: a null element
// makes a non-match unknown, a match is still a match.
func TestV3MembershipFollowsSQLIn(t *testing.T) {
	t.Parallel()
	rt := nullRuntime(SemanticsV3)
	withNull := nconst([]any{"bob", nil})
	cases := []struct {
		node domainast.Node
		want any
	}{
		{nfn("in", nconst("bob"), withNull), true},
		{nfn("in", nconst("alice"), withNull), nil},
		{nfn("IsNotInList", nconst("bob"), withNull), false},
		{nfn("IsNotInList", nconst("alice"), withNull), nil},
		{nfn("contains", nconst([]any{"bob", nil}), nconst("alice")), nil},
		{nfn("in", nconst("alice"), nconst([]any{})), false},
	}
	for _, c := range cases {
		if got := mustEval(t, c.node, rt); got != c.want {
			t.Fatalf("%s = %#v, want %#v", c.node.Function, got, c.want)
		}
	}
}

// TestV1V2ComparisonsWithNullAreUnchanged is the regression guard for
// published iterations: their comparisons still answer a boolean.
func TestV1V2ComparisonsWithNullAreUnchanged(t *testing.T) {
	t.Parallel()
	for _, semantics := range []string{"", "v1", "v2"} {
		rt := nullRuntime(semantics)
		null := nfield("missing")
		cases := []struct {
			node domainast.Node
			want any
		}{
			{nfn("eq", null, null), true},
			{nfn("eq", null, nconst(1.0)), false},
			{nfn("neq", null, nconst(1.0)), true},
			{nfn("gt", null, nconst(1.0)), false},
			{nfn("lte", nconst(1.0), null), false},
			{nfn("in", null, nconst([]any{"a"})), false},
			{nfn("IsNotInList", null, nconst([]any{"a"})), true},
			{nfn("not", nfn("gt", null, nconst(1.0))), true},
		}
		for _, c := range cases {
			if got := mustEval(t, c.node, rt); got != c.want {
				t.Fatalf("semantics %q: %s = %#v, want %#v", semantics, c.node.Function, got, c.want)
			}
		}
		// Operators that already treated null as unknown still raise it.
		_, err := EvaluateNode(context.Background(), nfn("starts_with", null, nconst("a")), rt)
		var nullErr *NullOperandError
		if !errors.As(err, &nullErr) {
			t.Fatalf("semantics %q: starts_with(null) error = %v, want NullOperandError", semantics, err)
		}
	}
}

func boolNode(value any) domainast.Node {
	switch value {
	case true:
		return nfn("gt", nfield("amount"), nconst(1.0))
	case false:
		return nfn("lt", nfield("amount"), nconst(1.0))
	default:
		return nfn("gt", nfield("missing"), nconst(1.0))
	}
}

// aggregateBool is an Aggregator-tier child: SUM(amount) > 100 against a
// reader answering sum.
func aggregateBool(t *testing.T, value any) (domainast.Node, *spyAggregateTenantDataReader) {
	t.Helper()
	reader := &spyAggregateTenantDataReader{}
	switch value {
	case true:
		reader.val = 500000.0
	case false:
		reader.val = 1.0
	default:
		reader.val = nil
	}
	return makeSumAggregatorNode("transactions", "amount"), reader
}

// TestV3KleeneTruthTable checks and/or/not over {true, false, null} in every
// child order and with the null or decisive child in the cheap or the
// Aggregator tier. Cost ordering must not change the answer.
func TestV3KleeneTruthTable(t *testing.T) {
	t.Parallel()
	values := []any{true, false, nil}
	kleeneAnd := func(a, b any) any {
		if a == false || b == false {
			return false
		}
		if a == nil || b == nil {
			return nil
		}
		return true
	}
	kleeneOr := func(a, b any) any {
		if a == true || b == true {
			return true
		}
		if a == nil || b == nil {
			return nil
		}
		return false
	}
	for _, a := range values {
		for _, b := range values {
			for _, op := range []string{"and", "or"} {
				want := kleeneAnd(a, b)
				if op == "or" {
					want = kleeneOr(a, b)
				}
				for _, aggregateSide := range []int{-1, 0, 1} {
					rt := nullRuntime(SemanticsV3)
					rt.AggregatePushdownMode = AggregatePushdownModeEnabled
					rt.AggregatePushdownAggregates = []string{"sum"}
					children := []domainast.Node{boolNode(a), boolNode(b)}
					if aggregateSide >= 0 {
						node, reader := aggregateBool(t, []any{a, b}[aggregateSide])
						children[aggregateSide] = node
						rt.TenantDataReader = reader
					}
					for _, order := range [][]int{{0, 1}, {1, 0}} {
						formula := nfn(op, children[order[0]], children[order[1]])
						label := fmt.Sprintf("%v %s %v (aggregate child %d, order %v)", a, op, b, aggregateSide, order)
						if got := mustEval(t, formula, rt); got != want {
							t.Fatalf("%s = %#v, want %#v", label, got, want)
						}
						raw, _ := json.Marshal(formula)
						matched, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, rt)
						if want == nil {
							var nullErr *NullOperandError
							if !errors.As(err, &nullErr) || evidence == nil {
								t.Fatalf("%s evidence: err = %v evidence = %v, want skipped with evidence", label, err, evidence)
							}
							if evidence.Details["null_reason"] != NullReasonNullOperand {
								t.Fatalf("%s evidence details = %#v", label, evidence.Details)
							}
						} else if err != nil || matched != want {
							t.Fatalf("%s evidence = (%v, %v), want %v", label, matched, err, want)
						}
						// not inverts true/false and keeps null.
						negated := mustEval(t, nfn("not", formula), rt)
						if want == nil && negated != nil || want != nil && negated != !want.(bool) {
							t.Fatalf("not(%s) = %#v", label, negated)
						}
					}
				}
			}
		}
	}
}

// TestV3NullDoesNotStopAggregatorTier: in v2 a cheap NullOperandError stops
// Aggregator-tier children from being dispatched, so `null OR true` was
// null. In v3 null is a value and the Aggregator still decides.
func TestV3NullDoesNotStopAggregatorTier(t *testing.T) {
	t.Parallel()
	node, reader := aggregateBool(t, true)
	formula := nfn("or", nfn("starts_with", nfield("missing"), nconst("x")), node)
	rt := nullRuntime(SemanticsV3)
	rt.TenantDataReader = reader
	rt.AggregatePushdownMode = AggregatePushdownModeEnabled
	rt.AggregatePushdownAggregates = []string{"sum"}
	if got := mustEval(t, formula, rt); got != true {
		t.Fatalf("v3 null OR aggregate(true) = %#v, want true", got)
	}
	if reader.calls.Load() != 1 {
		t.Fatalf("aggregate calls = %d, want 1", reader.calls.Load())
	}
	// v2 keeps its published cost-saving behaviour.
	rt.EvaluationSemantics = "v2"
	v2Reader := &spyAggregateTenantDataReader{val: 500000.0}
	rt.TenantDataReader = v2Reader
	if _, err := EvaluateNode(context.Background(), formula, rt); !isNullOperandError(err) {
		t.Fatalf("v2 error = %v, want NullOperandError", err)
	}
	if v2Reader.calls.Load() != 0 {
		t.Fatalf("v2 aggregate calls = %d, want 0", v2Reader.calls.Load())
	}
	// A real error still stops Aggregator-tier dispatch in v3.
	rt.EvaluationSemantics = SemanticsV3
	errReader := &spyAggregateTenantDataReader{val: 500000.0}
	rt.TenantDataReader = errReader
	failing := nfn("or", nfn("multiply", nfield("name"), nconst(2.0)), node)
	if _, err := EvaluateNode(context.Background(), failing, rt); err == nil || isNullOperandError(err) {
		t.Fatalf("v3 type error = %v, want a non-null error", err)
	}
	if errReader.calls.Load() != 0 {
		t.Fatalf("aggregate dispatched after a real error: %d", errReader.calls.Load())
	}
}

// TestV3NegationOfNullComparisonIsSkippedNotHit is the benchmark finding:
// not(gte(z_score, 3)) with insufficient history was a false hit.
func TestV3NegationOfNullComparisonIsSkippedNotHit(t *testing.T) {
	t.Parallel()
	stub := statsStub()
	thin := sampleProfile()
	thin.SufficientHistory = false
	thin.SampleCount = 3
	stub.rows["entity|merchant_amount|m-1|"] = thin
	z := valueProfileNode("z_score", payloadNode("amount"), "merchant_amount")
	for _, tc := range []struct {
		semantics   string
		formula     domainast.Node
		wantMatched bool
		wantSkip    string
	}{
		{"v2", nfn("gte", z, nconst(3.0)), false, ""},
		{"v2", nfn("not", nfn("gte", z, nconst(3.0))), true, ""}, // the published v2 behaviour
		{SemanticsV3, nfn("gte", z, nconst(3.0)), false, "gte left operand is null (z_score insufficient_history)"},
		{SemanticsV3, nfn("not", nfn("gte", z, nconst(3.0))), false, "gte left operand is null (z_score insufficient_history)"},
		{SemanticsV3, nfn("and", nconst(true), nfn("gte", z, nconst(3.0))), false, "gte left operand is null (z_score insufficient_history)"},
	} {
		rt := statsRuntime(stub)
		rt.EvaluationSemantics = tc.semantics
		raw, _ := json.Marshal(tc.formula)
		matched, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, rt)
		if tc.wantSkip == "" {
			if err != nil || matched != tc.wantMatched {
				t.Fatalf("%s %s = (%v, %v), want %v", tc.semantics, tc.formula.Function, matched, err, tc.wantMatched)
			}
			continue
		}
		var nullErr *NullOperandError
		if !errors.As(err, &nullErr) || nullErr.Error() != tc.wantSkip {
			t.Fatalf("%s %s error = %v, want %q", tc.semantics, tc.formula.Function, err, tc.wantSkip)
		}
		if evidence == nil {
			t.Fatalf("%s %s: no evidence kept for a skipped rule", tc.semantics, tc.formula.Function)
		}
		comparison := findEvidence(evidence, "gte")
		if comparison == nil || comparison.ReturnValue != nil {
			t.Fatalf("comparison evidence = %#v", comparison)
		}
		if comparison.Details["null_reason"] != NullReasonNullOperand ||
			!reflect.DeepEqual(comparison.Details["null_operands"], []string{"left operand"}) ||
			!reflect.DeepEqual(comparison.Details["operand_null_reasons"], map[string]any{"left operand": "insufficient_history"}) {
			t.Fatalf("comparison details = %#v", comparison.Details)
		}
		stat := findEvidence(evidence, "z_score")
		if stat == nil || stat.Details["null_reason"] != "insufficient_history" || stat.Details["sample_count"] == nil {
			t.Fatalf("z_score evidence lost: %#v", stat)
		}
		if comparison.Children[1].ReturnValue != 3.0 {
			t.Fatalf("right operand evidence = %#v", comparison.Children[1])
		}
	}
}

func findEvidence(node *domainast.EvaluationNode, function string) *domainast.EvaluationNode {
	if node == nil {
		return nil
	}
	if node.Function == function {
		return node
	}
	for i := range node.Children {
		if found := findEvidence(&node.Children[i], function); found != nil {
			return found
		}
	}
	for name := range node.NamedChildren {
		child := node.NamedChildren[name]
		if found := findEvidence(&child, function); found != nil {
			return found
		}
	}
	return nil
}

// TestNullTestIdiomsUnderEverySemantics: is_null, IsEmpty, IsNotEmpty and
// coalesce are how authors handle missing data explicitly.
func TestNullTestIdiomsUnderEverySemantics(t *testing.T) {
	t.Parallel()
	null := nfield("missing")
	cases := []struct {
		node domainast.Node
		want any
	}{
		{nfn("is_null", null), true},
		{nfn("is_null", nfield("amount")), false},
		{nfn("IsEmpty", null), true},
		{nfn("IsNotEmpty", null), false},
		{nfn("not", nfn("is_null", null)), false},
		{nfn("or", nfn("is_null", null), nfn("gt", null, nconst(5.0))), true},
		{nfn("and", nfn("not", nfn("is_null", null)), nfn("gt", null, nconst(5.0))), false},
		{nfn("coalesce", null, nconst(7.0)), 7.0},
	}
	for _, semantics := range []string{"v1", "v2", SemanticsV3} {
		rt := nullRuntime(semantics)
		for _, c := range cases {
			if got := mustEval(t, c.node, rt); got != c.want {
				t.Fatalf("%s: %s = %#v, want %#v", semantics, c.node.Function, got, c.want)
			}
		}
	}
	// Only v3 has null booleans, so only there can coalesce default one.
	rt := nullRuntime(SemanticsV3)
	if got := mustEval(t, nfn("coalesce", nfn("gt", null, nconst(5.0)), nconst(false)), rt); got != false {
		t.Fatalf("coalesce(gt(null, 5), false) = %#v, want false", got)
	}
	// A NullOperandError below a null test is a null operand in v3.
	if got := mustEval(t, nfn("is_null", nfn("starts_with", null, nconst("a"))), rt); got != true {
		t.Fatalf("is_null(starts_with(null)) = %#v, want true", got)
	}
	if got := mustEval(t, nfn("coalesce", domainast.Node{Function: "score_computation", NamedChildren: map[string]domainast.Node{"modifier": null}, Children: []domainast.Node{nconst(true)}}, nconst("fallback")), rt); got != "fallback" {
		t.Fatalf("coalesce over a NullOperandError = %#v", got)
	}
}

// TestSelectionConditionNullDoesNotSelect: triggers and workflow conditions
// use EvaluateFormula; only true selects. v1/v2 keep raising
// NullOperandError where they did.
func TestSelectionConditionNullDoesNotSelect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, formula := range []domainast.Node{
		nfn("gt", nfield("missing"), nconst(1.0)),
		nfn("not", nfn("eq", nfield("missing"), nconst("card"))),
		nfn("starts_with", nfield("missing"), nconst("a")),
	} {
		raw, _ := json.Marshal(formula)
		selected, err := EvaluateFormula(ctx, raw, nullRuntime(SemanticsV3))
		if err != nil || selected {
			t.Fatalf("v3 %s = (%v, %v), want (false, nil)", formula.Function, selected, err)
		}
	}
	raw, _ := json.Marshal(nfn("not", nfn("eq", nfield("missing"), nconst("card"))))
	if selected, err := EvaluateFormula(ctx, raw, nullRuntime("v2")); err != nil || !selected {
		t.Fatalf("v2 not(eq(null)) = (%v, %v), want (true, nil)", selected, err)
	}
	raw, _ = json.Marshal(nfn("starts_with", nfield("missing"), nconst("a")))
	if _, err := EvaluateFormula(ctx, raw, nullRuntime("v2")); !isNullOperandError(err) {
		t.Fatalf("v2 starts_with(null) error = %v, want NullOperandError", err)
	}
}

// TestSkippedEvidenceIsKeptUnderV1V2: the partial tree of a skipped rule is
// returned with the NullOperandError, with the branch that was not evaluated
// marked skipped.
func TestSkippedEvidenceIsKeptUnderV1V2(t *testing.T) {
	t.Parallel()
	formula := nfn("and",
		nfn("gte", nfield("amount"), nfn("multiply", nfield("missing"), nconst(10.0))),
		nfn("gt", nfield("amount"), nconst(1.0)),
	)
	raw, _ := json.Marshal(formula)
	for _, semantics := range []string{"v1", "v2"} {
		_, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, nullRuntime(semantics))
		var nullErr *NullOperandError
		if !errors.As(err, &nullErr) || nullErr.Error() != "multiply left operand is null" {
			t.Fatalf("%s error = %v", semantics, err)
		}
		if evidence == nil || len(evidence.Children) != 2 {
			t.Fatalf("%s evidence = %#v", semantics, evidence)
		}
		multiply := findEvidence(evidence, "multiply")
		if multiply == nil || multiply.Details["null_reason"] != NullReasonNullOperand ||
			!reflect.DeepEqual(multiply.Details["null_operands"], []string{"left operand"}) {
			t.Fatalf("%s multiply evidence = %#v", semantics, multiply)
		}
		if multiply.Children[1].ReturnValue != 10.0 {
			t.Fatalf("%s right operand evidence lost: %#v", semantics, multiply.Children[1])
		}
		if semantics == "v1" && !evidence.Children[1].Skipped {
			t.Fatalf("v1: unevaluated child not marked skipped: %#v", evidence.Children[1])
		}
		if semantics == "v2" && evidence.Children[1].ReturnValue != true {
			t.Fatalf("v2: evaluated sibling evidence lost: %#v", evidence.Children[1])
		}
	}
	// v3: the multiplication is null, the comparison is null, the rule is
	// skipped with the same tree.
	_, evidence, err := EvaluateFormulaWithEvidence(context.Background(), raw, nullRuntime(SemanticsV3))
	if err == nil || err.Error() != "multiply left operand is null" || evidence == nil {
		t.Fatalf("v3 = %v %#v", err, evidence)
	}
	if evidence.Children[1].ReturnValue != true {
		t.Fatalf("v3 sibling evidence = %#v", evidence.Children[1])
	}
}

// TestV3AggregateFilterNullComparand: a literal null keeps its IS NULL /
// IS NOT NULL meaning (consistent with SQL and v1/v2); a computed comparand
// that resolves to null makes the aggregate null in v3 instead of counting
// the rows whose field is NULL.
func TestV3AggregateFilterNullComparand(t *testing.T) {
	t.Parallel()
	filter := func(op string, value domainast.Node) domainast.Node {
		return domainast.Node{
			Function: "Aggregator",
			NamedChildren: map[string]domainast.Node{
				"tableName": {Constant: "transactions"}, "fieldName": {Constant: "amount"}, "aggregator": {Constant: "COUNT"},
				"filters": {Function: "List", Children: []domainast.Node{{Function: "Filter", NamedChildren: map[string]domainast.Node{
					"tableName": {Constant: "transactions"}, "fieldName": {Constant: "device_id"}, "operator": {Constant: op}, "value": value,
				}}}},
			},
		}
	}
	ctx := context.Background()
	for _, semantics := range []string{"v2", SemanticsV3} {
		rt := nullRuntime(semantics)
		for op, want := range map[string]string{"=": "is_null", "!=": "is_not_null"} {
			result, err := CompileAggregateQuery(ctx, filter(op, nconst(nil)), rt)
			if err != nil || !result.Supported || result.Query.Filter.Children[0].Op != want {
				t.Fatalf("%s literal null %s = %#v, %v", semantics, op, result, err)
			}
		}
	}
	computed := filter("=", nfield("missing"))
	result, err := CompileAggregateQuery(ctx, computed, nullRuntime("v2"))
	if err != nil || result.Query.Filter.Children[0].Op != "is_null" {
		t.Fatalf("v2 computed null comparand = %#v, %v (published behaviour)", result, err)
	}
	for _, op := range []string{"=", "!=", ">", "IsInList"} {
		_, err = CompileAggregateQuery(ctx, filter(op, nfield("missing")), nullRuntime(SemanticsV3))
		var nullErr *NullOperandError
		if !errors.As(err, &nullErr) || nullErr.Error() != "aggregator filter value for device_id is null" {
			t.Fatalf("v3 computed null comparand %s error = %v", op, err)
		}
	}
	// The aggregate is then null, and a comparison on it skips the rule
	// without querying.
	reader := &spyAggregateTenantDataReader{val: 99.0}
	rt := nullRuntime(SemanticsV3)
	rt.TenantDataReader = reader
	rt.AggregatePushdownMode = AggregatePushdownModeEnabled
	rule := nfn("gt", computed, nconst(3.0))
	if got := mustEval(t, rule, rt); got != nil {
		t.Fatalf("v3 count > 3 with null comparand = %#v, want null", got)
	}
	if reader.calls.Load() != 0 {
		t.Fatalf("aggregate queried with a null comparand: %d", reader.calls.Load())
	}
	raw, _ := json.Marshal(rule)
	_, evidence, err := EvaluateFormulaWithEvidence(ctx, raw, rt)
	// The skip reason names the node as authored.
	if err == nil || err.Error() != "Aggregator filter value for device_id is null" || evidence == nil {
		t.Fatalf("evidence err = %v evidence = %#v", err, evidence)
	}
	if agg := findEvidence(evidence, "Aggregator"); agg == nil || agg.Details["null_reason"] != NullReasonNullOperand {
		t.Fatalf("aggregator evidence = %#v", agg)
	}
}

// TestSemanticsSelection pins how the version string is read.
func TestSemanticsSelection(t *testing.T) {
	t.Parallel()
	cases := map[string][2]bool{ // costOrdered, nullPropagating
		"": {false, false}, "v1": {false, false}, "v2": {true, false}, " V2 ": {true, false},
		"v3": {true, true}, "V3": {true, true}, "v4": {false, false},
	}
	for value, want := range cases {
		rt := Runtime{EvaluationSemantics: value}
		if rt.isV2Semantics() != want[0] || rt.nullPropagating() != want[1] {
			t.Fatalf("%q = (%v, %v), want %v", value, rt.isV2Semantics(), rt.nullPropagating(), want)
		}
	}
}

// TestScoreComputationNullChild pins the review of score_computation's
// null-child handling (README "Rule evaluation semantics"): a branch whose
// condition is null is not triggered under every semantics, the next
// triggered branch is chosen, and when every branch is null the fallback
// applies. Under v3 this is SQL CASE WHEN: only true selects a branch.
func TestScoreComputationNullChild(t *testing.T) {
	t.Parallel()
	score := func(modifier float64, condition domainast.Node) domainast.Node {
		return domainast.Node{Function: "ScoreComputation", NamedChildren: map[string]domainast.Node{"modifier": nconst(modifier)}, Children: []domainast.Node{condition}}
	}
	nullBranch := score(10, nfn("gt", nfield("missing"), nconst(1.0)))
	hitBranch := score(20, nfn("gt", nfield("amount"), nconst(10.0)))
	sw := func(branches ...domainast.Node) domainast.Node {
		return domainast.Node{Function: "Switch", NamedChildren: map[string]domainast.Node{"field": nfield("amount"), "fallback": score(5, nconst(true))}, Children: branches}
	}
	for _, semantics := range []string{"v1", "v2", SemanticsV3} {
		rt := nullRuntime(semantics)
		got, err := EvaluateNode(context.Background(), nullBranch, rt)
		if err != nil || got != (ScoreComputationResult{}) {
			t.Fatalf("%s null child = %#v, %v; want not triggered", semantics, got, err)
		}
		got = mustEval(t, sw(nullBranch, hitBranch), rt)
		if r := got.(ScoreComputationResult); !r.Triggered || r.Modifier != 20 || r.Branch == nil || *r.Branch != 1 {
			t.Fatalf("%s switch = %#v; want branch 1", semantics, got)
		}
		got = mustEval(t, sw(nullBranch, nullBranch), rt)
		if r := got.(ScoreComputationResult); !r.Fallback || r.Modifier != 5 {
			t.Fatalf("%s all-null switch = %#v; want fallback", semantics, got)
		}
	}
}

// TestSwitchFallbackErrors pins how an evaluation error inside a Switch
// fallback is handled. v1 and v2 historically swallowed it (and a fallback
// that is not a score computation) and returned the default result; rules
// published under those versions keep that behaviour. Under v3 the error
// surfaces like any other evaluation error so the rule execution records
// "error" instead of a silent default.
func TestSwitchFallbackErrors(t *testing.T) {
	t.Parallel()
	score := func(modifier domainast.Node, condition domainast.Node) domainast.Node {
		return domainast.Node{Function: "ScoreComputation", NamedChildren: map[string]domainast.Node{"modifier": modifier}, Children: []domainast.Node{condition}}
	}
	miss := score(nconst(10.0), nfn("gt", nfield("amount"), nconst(1000.0)))
	sw := func(fallback domainast.Node) domainast.Node {
		return domainast.Node{Function: "Switch", NamedChildren: map[string]domainast.Node{"field": nfield("amount"), "fallback": fallback}, Children: []domainast.Node{miss}}
	}
	failing := score(nfield("name"), nconst(true)) // modifier is a string: evaluation error
	notScore := nconst(5.0)
	for _, semantics := range []string{"", "v1", "v2"} {
		rt := nullRuntime(semantics)
		for _, fallback := range []domainast.Node{failing, notScore} {
			got, err := EvaluateNode(context.Background(), sw(fallback), rt)
			if err != nil {
				t.Fatalf("%q fallback error surfaced: %v (published semantics must not change)", semantics, err)
			}
			if r := got.(ScoreComputationResult); !r.Default || !r.Triggered {
				t.Fatalf("%q switch = %#v; want legacy default", semantics, got)
			}
		}
	}
	rt := nullRuntime(SemanticsV3)
	if _, err := EvaluateNode(context.Background(), sw(failing), rt); err == nil || !strings.Contains(err.Error(), "modifier must resolve to number") {
		t.Fatalf("v3 fallback error = %v; want the fallback's evaluation error", err)
	}
	if _, err := EvaluateNode(context.Background(), sw(notScore), rt); err == nil || !strings.Contains(err.Error(), "switch fallback must resolve to a score_computation result") {
		t.Fatalf("v3 non-score fallback error = %v", err)
	}
	// A healthy fallback still applies under v3.
	got := mustEval(t, sw(score(nconst(5.0), nconst(true))), rt)
	if r := got.(ScoreComputationResult); !r.Fallback || r.Modifier != 5 {
		t.Fatalf("v3 healthy fallback = %#v", got)
	}
}
