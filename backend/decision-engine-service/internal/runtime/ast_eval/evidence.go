package ast_eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
)

// EvaluateFormulaWithEvidence evaluates a rule formula and records evidence.
//
// When the formula's result is null the error is a *NullOperandError (the rule
// is skipped) and the evidence is returned with it: the evaluated part of the
// tree, the null nodes carrying details.null_reason (and, for operators,
// details.null_operands), and unevaluated branches marked skipped. For any
// other error the evidence is nil.
func EvaluateFormulaWithEvidence(ctx context.Context, formula json.RawMessage, runtime Runtime) (bool, *domainast.EvaluationNode, error) {
	var node domainast.Node
	if err := json.Unmarshal(formula, &node); err != nil {
		return false, nil, err
	}
	evaluation, err := evaluateNodeWithEvidence(ctx, node, runtime)
	if err != nil {
		if isNullOperandError(err) {
			return false, &evaluation, err
		}
		return false, nil, err
	}
	boolResult, ok := evaluation.ReturnValue.(bool)
	if !ok {
		if evaluation.ReturnValue == nil {
			if runtime.nullPropagating() {
				return false, &evaluation, nullFormulaError(evaluation)
			}
			return false, &evaluation, nullOperandError("formula", "result", nil)
		}
		return false, nil, fmt.Errorf("formula did not evaluate to boolean")
	}
	return boolResult, &evaluation, nil
}

// evaluateNodeWithEvidence evaluates node and records evidence. On error the
// returned evidence is partial: evaluated children are kept, children that
// were not evaluated are marked skipped, and when the error is a
// NullOperandError the node records which operand was null. Callers keep
// partial evidence only for NullOperandError.
func evaluateNodeWithEvidence(ctx context.Context, node domainast.Node, runtime Runtime) (domainast.EvaluationNode, error) {
	evaluation := domainast.EvaluationNode{
		Function: node.Function,
		Constant: node.Constant,
	}
	if node.Function == "" || strings.EqualFold(node.Function, "constant") {
		evaluation.ReturnValue = node.Constant
		return evaluation, nil
	}

	switch canonicalFunctionName(node.Function) {
	case "and", "or":
		op := canonicalFunctionName(node.Function)
		if runtime.isV2Semantics() {
			return evaluateLogicalWithEvidenceV2(ctx, evaluation, op, node.Children, runtime)
		}
		shortCircuit := op == "or"
		evaluation.Children = make([]domainast.EvaluationNode, 0, len(node.Children))
		for index, child := range node.Children {
			childEval, err := evaluateNodeWithEvidence(ctx, child, runtime)
			evaluation.Children = append(evaluation.Children, childEval)
			if err != nil {
				appendSkipped(&evaluation, node.Children[index+1:])
				if isNullOperandError(err) {
					markNull(&evaluation, nullOperand{label: childOperandLabel(index), evidence: &evaluation.Children[index]})
				}
				return evaluation, err
			}
			boolValue, ok := childEval.ReturnValue.(bool)
			if !ok {
				appendSkipped(&evaluation, node.Children[index+1:])
				if err := nullOperandError(op, fmt.Sprintf("child %d", index+1), childEval.ReturnValue); err != nil {
					markNull(&evaluation, nullOperand{label: childOperandLabel(index), evidence: &evaluation.Children[index]})
					return evaluation, err
				}
				return evaluation, fmt.Errorf("%s expects boolean children", op)
			}
			if boolValue == shortCircuit {
				appendSkipped(&evaluation, node.Children[index+1:])
				evaluation.ReturnValue = shortCircuit
				return evaluation, nil
			}
		}
		evaluation.ReturnValue = !shortCircuit
		return evaluation, nil
	case "not":
		if len(node.Children) != 1 {
			return domainast.EvaluationNode{}, fmt.Errorf("not expects exactly one child")
		}
		childEval, err := evaluateNodeWithEvidence(ctx, node.Children[0], runtime)
		evaluation.Children = []domainast.EvaluationNode{childEval}
		if err != nil {
			if !isNullOperandError(err) {
				return evaluation, err
			}
			markNull(&evaluation, nullOperand{label: "child", evidence: &evaluation.Children[0]})
			if runtime.nullPropagating() {
				return evaluation, nil
			}
			return evaluation, err
		}
		boolValue, ok := childEval.ReturnValue.(bool)
		if !ok {
			if childEval.ReturnValue == nil {
				markNull(&evaluation, nullOperand{label: "child", evidence: &evaluation.Children[0]})
				if runtime.nullPropagating() {
					return evaluation, nil
				}
				return evaluation, nullOperandError("not", "child", nil)
			}
			return evaluation, fmt.Errorf("not expects boolean child")
		}
		evaluation.ReturnValue = !boolValue
		return evaluation, nil
	case "coalesce":
		evaluation.Children = make([]domainast.EvaluationNode, 0, len(node.Children))
		for index, child := range node.Children {
			childEval, err := evaluateNodeWithEvidence(ctx, child, runtime)
			evaluation.Children = append(evaluation.Children, childEval)
			if err != nil {
				if absorbsNullOperands(node, runtime) && isNullOperandError(err) {
					continue
				}
				appendSkipped(&evaluation, node.Children[index+1:])
				if isNullOperandError(err) {
					markNull(&evaluation, nullOperand{label: operandLabel(index, len(node.Children)), evidence: &evaluation.Children[index]})
				}
				return evaluation, err
			}
			if childEval.ReturnValue != nil {
				appendSkipped(&evaluation, node.Children[index+1:])
				evaluation.ReturnValue = childEval.ReturnValue
				return evaluation, nil
			}
		}
		evaluation.ReturnValue = nil
		return evaluation, nil
	}

	absorbs := absorbsNullOperands(node, runtime)
	names := sortedNamedChildren(node)
	if len(node.Children) > 0 {
		evaluation.Children = make([]domainast.EvaluationNode, len(node.Children))
		for i, child := range node.Children {
			childEval, err := evaluateNodeWithEvidence(ctx, child, runtime)
			evaluation.Children[i] = childEval
			if err != nil && !(absorbs && isNullOperandError(err)) {
				for j := i + 1; j < len(node.Children); j++ {
					evaluation.Children[j] = skippedEvaluation(node.Children[j])
				}
				skipNamedChildren(&evaluation, node, names)
				return failedEvidence(evaluation, operandLabel(i, len(node.Children)), &evaluation.Children[i], err)
			}
		}
	}
	if len(names) > 0 {
		evaluation.NamedChildren = make(map[string]domainast.EvaluationNode, len(names))
		for i, name := range names {
			childEval, err := evaluateNodeWithEvidence(ctx, node.NamedChildren[name], runtime)
			evaluation.NamedChildren[name] = childEval
			if err != nil && !(absorbs && isNullOperandError(err)) {
				skipNamedChildren(&evaluation, node, names[i+1:])
				return failedEvidence(evaluation, name, &childEval, err)
			}
		}
	}

	value, err := EvaluateNode(ctx, node, runtime)
	if err != nil {
		var nullErr *NullOperandError
		if errors.As(err, &nullErr) {
			markNull(&evaluation, nullOperand{label: nullErr.Operand, evidence: evidenceOperand(&evaluation, nullErr.Operand)})
		}
		return evaluation, err
	}
	evaluation.ReturnValue = value
	details, err := evaluationDetails(ctx, node, runtime, evaluation)
	if err != nil {
		return evaluation, err
	}
	evaluation.Details = details
	if value == nil && absorbs {
		switch canonicalFunctionName(node.Function) {
		case "is_null", "is_empty", "is_not_empty":
			// Never null.
		default:
			operands := nullPositionalOperands(&evaluation)
			if len(operands) == 0 {
				// Membership with no match in a list holding a null element.
				operands = []nullOperand{{label: "list element"}}
			}
			markNull(&evaluation, operands...)
		}
	}
	return evaluation, nil
}

// failedEvidence returns the partial evidence of a node whose operand failed.
// For a NullOperandError the node is marked null because of that operand.
func failedEvidence(evaluation domainast.EvaluationNode, label string, operand *domainast.EvaluationNode, err error) (domainast.EvaluationNode, error) {
	if isNullOperandError(err) {
		markNull(&evaluation, nullOperand{label: label, evidence: operand})
	}
	return evaluation, err
}

func appendSkipped(evaluation *domainast.EvaluationNode, children []domainast.Node) {
	for _, child := range children {
		evaluation.Children = append(evaluation.Children, skippedEvaluation(child))
	}
}

func sortedNamedChildren(node domainast.Node) []string {
	if len(node.NamedChildren) == 0 {
		return nil
	}
	names := make([]string, 0, len(node.NamedChildren))
	for name := range node.NamedChildren {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// skipNamedChildren records the named children in names as not evaluated.
func skipNamedChildren(evaluation *domainast.EvaluationNode, node domainast.Node, names []string) {
	if len(names) == 0 {
		return
	}
	if evaluation.NamedChildren == nil {
		evaluation.NamedChildren = make(map[string]domainast.EvaluationNode, len(names))
	}
	for _, name := range names {
		evaluation.NamedChildren[name] = skippedEvaluation(node.NamedChildren[name])
	}
}

// evaluationDetails returns structured evidence for functions that read
// carried state or reference data. It reads only per-decision caches that the
// value evaluation has already filled, so it adds no database or file reads.
func evaluationDetails(ctx context.Context, node domainast.Node, runtime Runtime, evaluation domainast.EvaluationNode) (map[string]any, error) {
	switch canonicalFunctionName(node.Function) {
	case "has_risk_signal":
		return riskSignalPresenceDetails(evaluation, runtime.Now), nil
	case "risk_signal_score":
		return riskSignalDetails(ctx, node, runtime)
	case "ip_asn", "ip_as_org":
		return networkOwnerDetails(ctx, node, runtime)
	case FunctionProfileStat, FunctionZScore, FunctionPercentileRank, FunctionRatioToBaseline, FunctionIsNovel, FunctionTimeOfDayRarity:
		return statisticDetails(ctx, node, runtime)
	case FunctionAnomalyScore:
		return anomalyScoreDetails(ctx, node, runtime)
	default:
		return nil, nil
	}
}

func skippedEvaluation(node domainast.Node) domainast.EvaluationNode {
	evaluation := domainast.EvaluationNode{
		Function: node.Function,
		Constant: node.Constant,
		Skipped:  true,
	}
	if len(node.Children) > 0 {
		evaluation.Children = make([]domainast.EvaluationNode, len(node.Children))
		for i, child := range node.Children {
			evaluation.Children[i] = skippedEvaluation(child)
		}
	}
	if len(node.NamedChildren) > 0 {
		evaluation.NamedChildren = make(map[string]domainast.EvaluationNode, len(node.NamedChildren))
		for name, child := range node.NamedChildren {
			evaluation.NamedChildren[name] = skippedEvaluation(child)
		}
	}
	return evaluation
}
