import { decisionEngineFetch } from "@/lib/decision-engine-api";
import { dashboardAccess } from "@/lib/workspace-areas";

// Client for the decision engine's rule performance reads
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, RulePerformance*
// schemas). Both routes are tenant scoped, reached through the same-origin
// decisions proxy, and need scenarios:read plus decisions:read on the caller's
// own token; the engine enforces both.

/** Window lengths offered in the workspace; the engine accepts 1 to counting.max_window_days. */
export const RULE_PERFORMANCE_WINDOWS = [7, 30, 90] as const;
export type RulePerformanceWindowDays = (typeof RULE_PERFORMANCE_WINDOWS)[number];
export const DEFAULT_RULE_PERFORMANCE_WINDOW: RulePerformanceWindowDays = 30;

export type RulePerformanceWindow = {
  days: number;
  /** Inclusive start: now minus the window, truncated to the hour. */
  from: string;
  /** Exclusive end: the rollup watermark ("data through"), lagging live traffic by about an hour. */
  to: string;
  requested_at: string;
  /** Earliest hour the rollup holds for the tenant; null before the first fold. */
  covered_from: string | null;
  /** False when the rollup does not reach back to `from`. */
  complete: boolean;
};

export type RulePerformanceCounting = {
  min_resolved_for_precision: number;
  max_window_days: number;
  attribution: "case_once_per_rule" | string;
};

export type RulePerformanceDecisionOutcomes = {
  approve: number;
  review: number;
  block_and_review: number;
  decline: number;
};

export type RulePerformancePrecisionStatus = "ok" | "insufficient_sample" | "no_resolved_cases";

export type RulePerformanceCaseOutcomes = {
  decisions_in_cases: number;
  cases: number;
  open: number;
  closed: number;
  confirmed_risk: number;
  false_positive: number;
  valuable_alert: number;
  closed_without_outcome: number;
  /** confirmed_risk + false_positive: the precision denominator. */
  resolved: number;
  /** confirmed_risk / resolved; null unless precision_status is "ok". */
  precision: number | null;
  precision_status: RulePerformancePrecisionStatus;
};

export type RulePerformanceRule = {
  rule_id: string;
  name: string;
  /** Absent when the rule's iteration could not be resolved. */
  iteration_id?: string;
  iteration_version?: number;
  stable_rule_id?: string;
  live: boolean;
  executions: number;
  hits: number;
  skipped: number;
  snoozed: number;
  hit_decisions: RulePerformanceDecisionOutcomes;
  cases: RulePerformanceCaseOutcomes;
};

export type AnomalyScoreBand = "no_score" | "0_49" | "50_69" | "70_89" | "90_100";

export type RulePerformanceAnomalyBand = {
  alias: string;
  band: AnomalyScoreBand | string;
  decisions: number;
  decision_outcomes: RulePerformanceDecisionOutcomes;
  cases: RulePerformanceCaseOutcomes;
};

export type ScenarioRulePerformance = {
  scenario_id: string;
  window: RulePerformanceWindow;
  counting: RulePerformanceCounting;
  rules: RulePerformanceRule[];
  rules_truncated: boolean;
  anomaly_bands: RulePerformanceAnomalyBand[];
  totals: RulePerformanceCaseOutcomes;
};

export type RulePerformanceDaily = { day: string; executions: number; hits: number };

export type SingleRulePerformance = {
  scenario_id: string;
  window: RulePerformanceWindow;
  counting: RulePerformanceCounting;
  rule: RulePerformanceRule;
  daily: RulePerformanceDaily[];
};

const seg = encodeURIComponent;
const base = (tenantId: string, scenarioId: string) =>
  `/v1/tenants/${seg(tenantId)}/scenarios/${seg(scenarioId)}/rule-performance`;

/** Rejects a body that is not a rule performance read, so views never render a partial contract. */
function checked<T extends { window?: unknown; counting?: unknown }>(body: T, has: (body: T) => boolean): T {
  if (!body || typeof body !== "object" || !body.window || !body.counting || !has(body)) {
    throw new Error("The decision engine returned an unexpected rule performance response.");
  }
  return body;
}

export const rulePerformanceApi = {
  scenario: async (tenantId: string, scenarioId: string, windowDays: number) =>
    checked(
      await decisionEngineFetch<ScenarioRulePerformance>(`${base(tenantId, scenarioId)}?window_days=${windowDays}`),
      (body) => Array.isArray(body.rules) && Array.isArray(body.anomaly_bands) && Boolean(body.totals)
    ),
  rule: async (tenantId: string, scenarioId: string, ruleId: string, windowDays: number) =>
    checked(
      await decisionEngineFetch<SingleRulePerformance>(`${base(tenantId, scenarioId)}/${seg(ruleId)}?window_days=${windowDays}`),
      (body) => Boolean(body.rule) && Array.isArray(body.daily)
    ),
};

export const rulePerformanceKeys = {
  scenario: (tenantId: string, scenarioId: string, windowDays: number) =>
    ["decision-engine", "rule-performance", tenantId, scenarioId, "scenario", windowDays] as const,
  rule: (tenantId: string, scenarioId: string, ruleId: string, windowDays: number) =>
    ["decision-engine", "rule-performance", tenantId, scenarioId, "rule", ruleId, windowDays] as const,
};

/** Workspace gating: the section reads scenarios and decisions; the engine checks both again. */
export function canViewRulePerformance(capabilities: readonly string[]) {
  const access = dashboardAccess(capabilities);
  return access.scenarios && access.decisions;
}
