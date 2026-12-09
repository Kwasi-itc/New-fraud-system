package ast_eval

import (
	"context"
	"fmt"
	"sort"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// Null handling shared by the value evaluator and the evidence evaluator.
//
// Under v3 null is a value. The operators listed in nullAwareFunctions answer
// null when an operand is null, and treat an operand that fails with
// NullOperandError (raised by operators that cannot answer null, such as
// score_computation or a statistical function whose required argument is
// null) as a null operand. Under v1 and v2 nothing here changes behaviour:
// evaluateOperand is EvaluateNode, and NullOperandError propagates as before.

// nullAwareFunctions are the canonical functions that, under v3, evaluate
// every operand with evaluateOperand and answer null on a null operand
// (is_null, is_empty, is_not_empty and coalesce answer for it instead).
var nullAwareFunctions = map[string]bool{
	"not": true,
	"eq":  true, "neq": true, "gt": true, "gte": true, "lt": true, "lte": true,
	"in": true, "is_in_list": true, "is_not_in_list": true,
	"contains": true, "string_not_contain": true, "contains_any": true, "contains_none": true,
	"starts_with": true, "ends_with": true, "matches_pattern": true,
	"lower": true, "upper": true, "parse_time": true,
	"add": true, "subtract": true, "multiply": true, "divide": true,
	"is_null": true, "is_empty": true, "is_not_empty": true, "coalesce": true,
}

// absorbsNullOperands reports whether node, under runtime's semantics, turns
// a NullOperandError from one of its operands into a null operand.
func absorbsNullOperands(node domainast.Node, runtime Runtime) bool {
	return runtime.nullPropagating() && nullAwareFunctions[canonicalFunctionName(node.Function)]
}

// evaluateOperand evaluates an operand of a null-aware operator. Under v3 a
// NullOperandError raised while evaluating the operand is a null operand.
func evaluateOperand(ctx context.Context, node domainast.Node, runtime Runtime) (any, error) {
	value, err := EvaluateNode(ctx, node, runtime)
	if err != nil && runtime.nullPropagating() && isNullOperandError(err) {
		return nil, nil
	}
	return value, err
}

// kleeneNot negates a three-valued boolean (nil is null).
func kleeneNot(value any) any {
	if b, ok := value.(bool); ok {
		return !b
	}
	return nil
}

// membershipValue answers whether needle is an element of list with SQL IN
// semantics (v3): null when needle or list is null, true on a match,
// otherwise null when the list holds a null element (that element might be
// equal), otherwise false. Elements of another type never match, as in
// inValue.
func membershipValue(needle, list any) (any, error) {
	if needle == nil || list == nil {
		return nil, nil
	}
	items, ok := list.([]any)
	if !ok {
		return nil, fmt.Errorf("in expects list right operand")
	}
	sawNull := false
	for _, item := range items {
		if item == nil {
			sawNull = true
			continue
		}
		if equal, err := compareValues("eq", needle, item); err == nil && equal {
			return true, nil
		}
	}
	if sawNull {
		return nil, nil
	}
	return false, nil
}

// containsNullable is contains under v3: substring test for a string, SQL IN
// membership for a list, null when either operand is null.
func containsNullable(left, right any) (any, error) {
	if left == nil || right == nil {
		return nil, nil
	}
	if items, ok := left.([]any); ok {
		return membershipValue(right, items)
	}
	return containsValue(left, right)
}

// operandLabel names positional operand i of a node with count positional
// operands, in the wording NullOperandError messages use.
func operandLabel(index, count int) string {
	switch {
	case count == 1:
		return "child"
	case count == 2 && index == 0:
		return "left operand"
	case count == 2 && index == 1:
		return "right operand"
	default:
		return fmt.Sprintf("child %d", index+1)
	}
}

// childOperandLabel names child i of an and/or node.
func childOperandLabel(index int) string {
	return fmt.Sprintf("child %d", index+1)
}

// nullOperand is one null operand of an evaluated node: its label and its
// evidence (which may carry its own null_reason).
type nullOperand struct {
	label    string
	evidence *domainast.EvaluationNode
}

// markNull records on evaluation that its result is null because of the
// given operands. An existing null_reason (a statistical function's own
// reason) is kept.
func markNull(evaluation *domainast.EvaluationNode, operands ...nullOperand) {
	evaluation.ReturnValue = nil
	if evaluation.Details == nil {
		evaluation.Details = map[string]any{}
	}
	if _, ok := evaluation.Details["null_reason"]; !ok {
		evaluation.Details["null_reason"] = NullReasonNullOperand
	}
	if len(operands) == 0 {
		return
	}
	labels := make([]string, 0, len(operands))
	reasons := map[string]any{}
	for _, operand := range operands {
		labels = append(labels, operand.label)
		if operand.evidence == nil || operand.evidence.Details == nil {
			continue
		}
		if reason, ok := operand.evidence.Details["null_reason"].(string); ok && reason != NullReasonNullOperand {
			reasons[operand.label] = reason
		}
	}
	evaluation.Details["null_operands"] = labels
	if len(reasons) > 0 {
		evaluation.Details["operand_null_reasons"] = reasons
	}
}

// nullPositionalOperands lists the evaluated positional children whose value
// is null.
func nullPositionalOperands(evaluation *domainast.EvaluationNode) []nullOperand {
	var out []nullOperand
	for i := range evaluation.Children {
		child := &evaluation.Children[i]
		if child.Skipped || child.ReturnValue != nil {
			continue
		}
		out = append(out, nullOperand{label: operandLabel(i, len(evaluation.Children)), evidence: child})
	}
	if len(out) == 0 {
		names := make([]string, 0, len(evaluation.NamedChildren))
		for name := range evaluation.NamedChildren {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			child := evaluation.NamedChildren[name]
			if child.Skipped || child.ReturnValue != nil {
				continue
			}
			out = append(out, nullOperand{label: name, evidence: &child})
		}
	}
	return out
}

// nullFormulaError describes a formula whose result is null, following the
// null operands recorded in the evidence down to where the null came from:
// the deepest operator that reported a null operand names the operand, and
// the operand's own null_reason, if any, is the cause.
func nullFormulaError(evaluation domainast.EvaluationNode) *NullOperandError {
	out := &NullOperandError{Function: "formula", Operand: "result"}
	current := &evaluation
	for depth := 0; depth < 256 && current != nil; depth++ {
		labels := detailLabels(current.Details["null_operands"])
		if len(labels) == 0 {
			break
		}
		out.Function = current.Function
		out.Operand = labels[0]
		next := evidenceOperand(current, labels[0])
		if next == nil {
			break
		}
		if reason, ok := next.Details["null_reason"].(string); ok && reason != NullReasonNullOperand {
			out.Cause = next.Function + " " + reason
			break
		}
		current = next
	}
	return out
}

func detailLabels(raw any) []string {
	switch typed := raw.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

// evidenceOperand finds the child evidence of node that label names.
func evidenceOperand(node *domainast.EvaluationNode, label string) *domainast.EvaluationNode {
	for i := range node.Children {
		if operandLabel(i, len(node.Children)) == label || childOperandLabel(i) == label {
			return &node.Children[i]
		}
	}
	if child, ok := node.NamedChildren[label]; ok {
		return &child
	}
	return nil
}
