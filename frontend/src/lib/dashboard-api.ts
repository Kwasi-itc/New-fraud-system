import { CaseApiError, requestCase } from "@/lib/case-manager-api";
import { DecisionEngineApiError, decisionEngineFetch } from "@/lib/decision-engine-api";
import { monitorApi, monitorKeys, type MonitorSignalSummary } from "@/lib/monitor-api";

// Client for the live dashboard. Each section is its own bounded read with
// its own capability, so a role sees (and requests) only what it can read:
//  - decision activity: GET /v1/tenants/{tenant}/dashboard/decision-activity
//    (decision engine, decisions:read; README "Live dashboard");
//  - open monitor signals: GET .../monitor-signals/summary (monitors:read);
//  - open cases: GET .../case-counts (case-manager, cases:read; inbox
//    membership applies).

export type DashboardWindow = "15m" | "1h" | "24h";

/** The fixed windows, with the bucket each uses and how often it refreshes. */
export const dashboardWindows: { value: DashboardWindow; label: string; bucket: string; refreshMs: number }[] = [
  { value: "15m", label: "15 min", bucket: "1-minute buckets", refreshMs: 30_000 },
  { value: "1h", label: "1 hour", bucket: "2-minute buckets", refreshMs: 60_000 },
  { value: "24h", label: "24 hours", bucket: "30-minute buckets", refreshMs: 300_000 },
];

export type DashboardOutcome = "approve" | "review" | "block_and_review" | "decline";
export const dashboardOutcomes: DashboardOutcome[] = ["approve", "review", "block_and_review", "decline"];

export type DashboardOutcomeCounts = Record<DashboardOutcome, number> & { total: number };
export type DashboardDecisionBucket = DashboardOutcomeCounts & { start: string };
export type DashboardRuleHits = { scenario_id: string; scenario_name: string; rule_key: string; rule_name: string; hits: number };
export type DashboardAnomalyBin = { from: number; to: number; decisions: number };

/** OpenAPI DashboardDecisionActivity. */
export type DashboardDecisionActivity = {
  window: DashboardWindow;
  bucket_seconds: number;
  window_start: string;
  window_end: string;
  as_of: string;
  buckets: DashboardDecisionBucket[];
  totals: DashboardOutcomeCounts;
  top_rules: DashboardRuleHits[];
  top_rules_limit: number;
  anomaly_scores: { bins: DashboardAnomalyBin[]; scored_decisions: number; unscored_decisions: number };
  last_decision_at: string | null;
  coverage_from: string;
  drained_through: string | null;
  latency_recorded: boolean;
};

/** case-manager OpenCaseCounts. */
export type OpenCaseCounts = { open: number; unassigned: number; capped: boolean; cap: number };

const count = (value: unknown) => typeof value === "number" && Number.isInteger(value) && value >= 0;
const outcomeCounts = (value: unknown) =>
  Boolean(value) && typeof value === "object" && [...dashboardOutcomes, "total"].every((key) => count((value as Record<string, unknown>)[key]));
const isTime = (value: unknown) => typeof value === "string" && !Number.isNaN(Date.parse(value));

/** Rejects a response whose shape the dashboard cannot draw, rather than drawing zeros. */
export function parseDecisionActivity(body: unknown): DashboardDecisionActivity {
  const a = body as Partial<DashboardDecisionActivity> | null;
  const valid =
    a &&
    typeof a.window === "string" &&
    count(a.bucket_seconds) &&
    isTime(a.window_start) &&
    isTime(a.window_end) &&
    isTime(a.as_of) &&
    Array.isArray(a.buckets) &&
    a.buckets.every((b) => outcomeCounts(b) && isTime(b.start)) &&
    outcomeCounts(a.totals) &&
    Array.isArray(a.top_rules) &&
    a.top_rules.every((r) => r && typeof r.rule_name === "string" && typeof r.rule_key === "string" && count(r.hits)) &&
    a.anomaly_scores &&
    Array.isArray(a.anomaly_scores.bins) &&
    a.anomaly_scores.bins.every((b) => b && count(b.from) && count(b.to) && count(b.decisions)) &&
    count(a.anomaly_scores.scored_decisions) &&
    count(a.anomaly_scores.unscored_decisions) &&
    (a.last_decision_at === null || isTime(a.last_decision_at)) &&
    isTime(a.coverage_from) &&
    (a.drained_through === null || isTime(a.drained_through)) &&
    typeof a.latency_recorded === "boolean";
  if (!valid) throw new Error("The decision activity response has an unexpected shape.");
  return a as DashboardDecisionActivity;
}

export function parseOpenCaseCounts(body: unknown): OpenCaseCounts {
  const c = body as Partial<OpenCaseCounts> | null;
  if (!c || !count(c.open) || !count(c.unassigned) || typeof c.capped !== "boolean" || !count(c.cap)) {
    throw new Error("The open case counts have an unexpected shape.");
  }
  return c as OpenCaseCounts;
}

export function parseMonitorSignalSummary(body: unknown): MonitorSignalSummary {
  const s = body as Partial<MonitorSignalSummary> | null;
  if (!s || !count(s.open_detection) || !count(s.open_operational) || typeof s.capped !== "boolean" || !count(s.cap)) {
    throw new Error("The monitor signal summary has an unexpected shape.");
  }
  return s as MonitorSignalSummary;
}

/** HTTP status of a failed dashboard read, when the service answered. */
export function dashboardErrorStatus(error: unknown) {
  if (error instanceof DecisionEngineApiError || error instanceof CaseApiError) return error.status;
  return undefined;
}

export const dashboardApi = {
  decisionActivity: async (tenantId: string, window: DashboardWindow) =>
    parseDecisionActivity(
      await decisionEngineFetch<unknown>(
        `/v1/tenants/${encodeURIComponent(tenantId)}/dashboard/decision-activity?window=${encodeURIComponent(window)}`
      )
    ),
  openMonitorSignals: async (tenantId: string) => parseMonitorSignalSummary(await monitorApi.signalSummary(tenantId)),
  openCases: async (tenantId: string) => parseOpenCaseCounts(await requestCase<unknown>(tenantId, "case-counts")),
};

export const dashboardKeys = {
  decisionActivity: (tenantId: string, window: DashboardWindow) => ["dashboard", tenantId, "decision-activity", window] as const,
  // The navigation badge's key: both observers share one cached read, and as
  // both reset their intervals on each update, their polls coincide and are
  // deduplicated into one request.
  monitorSignals: (tenantId: string) => monitorKeys.signalSummary(tenantId),
  openCases: (tenantId: string) => ["dashboard", tenantId, "open-cases"] as const,
};
