import type { RuleAstNode } from "@/lib/rule-builder";

// anomaly_score(alias) of the decision engine (internal/runtime/ast_eval/catalog.go):
// the calibrated 0–100 score of the trigger record from the model an alias
// points to. The alias is a constant named argument; rules never name a model.

export const ANOMALY_SCORE_FUNCTION = "anomaly_score";
export const ANOMALY_THRESHOLD_OPERATORS = ["gte", "gt", "lte", "lt"] as const;
export type AnomalyThresholdOperator = (typeof ANOMALY_THRESHOLD_OPERATORS)[number];

export function isAnomalyScoreName(value: string | undefined) {
  return value === ANOMALY_SCORE_FUNCTION;
}

export function buildAnomalyScoreAst(alias: string): RuleAstNode {
  return { function: ANOMALY_SCORE_FUNCTION, named_children: { alias: { constant: alias } } };
}

/** The alias of a saved anomaly_score call, or null when the node is not one. */
export function parseAnomalyScoreAst(ast: RuleAstNode): { alias: string } | null {
  if (!isAnomalyScoreName(ast.function ?? ast.name)) return null;
  const alias = ast.named_children?.alias?.constant;
  return { alias: typeof alias === "string" ? alias : "" };
}

export function anomalyScoreLabel(ast: RuleAstNode) {
  const parsed = parseAnomalyScoreAst(ast);
  if (!parsed) return null;
  return `Anomaly score (${parsed.alias || "alias"})`;
}

export function anomalyThresholdError(text: string) {
  if (!text.trim()) return null;
  const value = Number(text);
  if (!Number.isFinite(value) || value < 0 || value > 100) return "The threshold must be a number from 0 to 100.";
  return null;
}
