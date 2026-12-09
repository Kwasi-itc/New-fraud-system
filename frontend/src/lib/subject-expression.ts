import type { RuleFunction } from "@/lib/decision-engine-api";
import { utf8ByteLength, type RuleCatalogue, type TenantFeatures } from "@/lib/rule-catalogue";
import {
  compileExpressionTree,
  describeExpressionTree,
  expressionFields,
  expressionHasEmpty,
  parseExpressionTree,
  positionalFunctions,
  type ExprNode,
  type ExpressionScope,
} from "@/lib/expression-tree";

// A string-valued rule expression used as a risk signal's subject
// (SetRiskSignalActionConfig.subject_expression). Expressions the tree
// cannot hold exactly are not edited: the caller keeps them unchanged.

export { emptyFunctionNode, MAX_EXPRESSION_TREE_DEPTH as MAX_SUBJECT_EXPRESSION_DEPTH } from "@/lib/expression-tree";

/** Compact-JSON bound of one subject expression (workflow.MaxAuthoringSubjectExpressionBytes). */
export const MAX_SUBJECT_EXPRESSION_BYTES = 4096;

export type SubjectNode = ExprNode;

/** Text-returning positional functions without data reads (the engine refuses aggregators in subjects). */
export const SUBJECT_SCOPE: ExpressionScope = { returnTypes: new Set(["string"]), allowDataRead: false, constants: new Set(["string"]) };

export function subjectFunctions(catalogue: RuleCatalogue, features: TenantFeatures | null): RuleFunction[] {
  return positionalFunctions(catalogue, features, SUBJECT_SCOPE);
}

export function parseSubjectExpression(value: unknown, catalogue: RuleCatalogue): SubjectNode | null {
  return parseExpressionTree(value, catalogue, SUBJECT_SCOPE);
}

export const compileSubjectExpression = compileExpressionTree;
export const describeSubjectExpression = describeExpressionTree;

/** Validation messages for an expression subject; empty when it can be sent. */
export function subjectExpressionErrors(node: SubjectNode, subjectFields: ReadonlySet<string> | null): string[] {
  const errors: string[] = [];
  if (node.kind === "empty") return ["Choose what the subject expression computes."];
  if (expressionHasEmpty(node)) errors.push("Fill every input of the subject expression.");
  if (!expressionHasEmpty(node) && expressionFields(node).length === 0) errors.push("A subject expression must read a field of the trigger record: a fixed text would give every decision the same subject.");
  if (subjectFields) {
    for (const field of expressionFields(node)) {
      if (!subjectFields.has(field)) errors.push(`Field “${field}” is not a text or IP address field of the trigger object.`);
    }
  }
  const compiled = compileExpressionTree(node);
  if (compiled && utf8ByteLength(JSON.stringify(compiled)) > MAX_SUBJECT_EXPRESSION_BYTES) {
    errors.push(`The subject expression must be at most ${MAX_SUBJECT_EXPRESSION_BYTES.toLocaleString("en-US")} bytes of JSON.`);
  }
  return errors;
}
