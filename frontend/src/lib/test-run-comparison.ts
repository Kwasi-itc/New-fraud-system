import type {
  PhantomRuleExecution,
  RuleEvaluationNode,
  TestRun,
  TestRunOutcomeChangeCategory,
} from "@/lib/decision-engine-api";

// Presentation helpers for comparing a test run's draft with the live
// iteration (GET .../outcome-changes and .../phantom-decisions/{id}/rule-executions).

export const OUTCOME_CHANGE_LABELS: Record<TestRunOutcomeChangeCategory, { label: string; help: string }> = {
  trigger_changed: { label: "Trigger changed", help: "One side selected the record and the other did not." },
  outcome_changed: { label: "Outcome changed", help: "Both triggered; the decision outcome differs." },
  score_changed: { label: "Score changed", help: "Same outcome; the score differs." },
  rule_outcomes_changed: { label: "Rule outcomes changed", help: "Same outcome and score; at least one rule's outcome differs." },
  unchanged: { label: "Unchanged", help: "Trigger, outcome, score and every rule outcome are the same." },
};

/**
 * Where the v3 warning points: the outcome changes of the newest test run of
 * this version against the live one when there is one, otherwise the test runs
 * page to start one.
 */
export function semanticsComparisonLink(
  scenarioId: string,
  testRuns: readonly TestRun[] | undefined,
  draftIterationId: string | undefined,
  liveIterationId: string | undefined
): { href: string; existing: boolean } {
  const latest = (testRuns ?? [])
    .filter((run) => run.phantom_iteration_id === draftIterationId && run.live_iteration_id === liveIterationId)
    .sort((a, b) => b.created_at.localeCompare(a.created_at))[0];
  return latest
    ? { href: `/detection/${scenarioId}/tests/${latest.id}#outcome-changes`, existing: true }
    : { href: `/detection/${scenarioId}/tests`, existing: false };
}


/** Rule outcome on one side of a comparison; `absent` means the rule is not in that version. */
export function comparisonOutcomeLabel(outcome: string | undefined, label: (value: string) => string) {
  if (!outcome) return "Same as the other side";
  if (outcome === "absent") return "Not in this version";
  return label(outcome);
}

export type OmittedEvaluation = { reason: "too_large" | "decision_limit" | string; limitBytes: number | null };

/**
 * The engine stores at most 16 trees of at most 16 KiB per phantom decision;
 * any other changed rule keeps a root stub with details.evaluation_omitted.
 */
export function omittedEvaluation(node: RuleEvaluationNode | null | undefined): OmittedEvaluation | null {
  const reason = node?.details?.evaluation_omitted;
  if (typeof reason !== "string" || !reason) return null;
  const limit = node?.details?.limit_bytes;
  return { reason, limitBytes: typeof limit === "number" ? limit : null };
}

export function omittedEvaluationText(omitted: OmittedEvaluation) {
  if (omitted.reason === "too_large") {
    return `The draft's evaluation tree was larger than ${omitted.limitBytes ? `${omitted.limitBytes.toLocaleString("en-US")} bytes` : "the storage limit"}, so only its result was stored; the evidence below it is not available.`;
  }
  if (omitted.reason === "decision_limit") {
    return "The engine stores evaluation trees for at most 16 changed rules per decision; this rule was beyond that limit, so only its result was stored.";
  }
  return `The evaluation tree was not stored (${omitted.reason}).`;
}

/** Draft rule executions whose outcome differs from the live rule's, in rule display order. */
export function changedRuleExecutions(executions: readonly PhantomRuleExecution[]) {
  return executions.filter((execution) => Boolean(execution.live_outcome));
}
