// Browser contract fixture for the decision engine's rule performance reads
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, RulePerformance*):
//   GET /v1/tenants/{tenantId}/scenarios/{scenarioId}/rule-performance?window_days=N
//   GET /v1/tenants/{tenantId}/scenarios/{scenarioId}/rule-performance/{ruleId}?window_days=N
// It mirrors the documented capabilities (scenarios:read and decisions:read),
// window validation (1..90, 400 invalid_window_days), 404 not_found, and the
// precision rule (withheld below counting.min_resolved_for_precision); it is not
// an implementation of the engine's rollup.

const tenant = "11111111-1111-4111-8111-111111111111";
export const rulePerformanceIds = {
  scenario: "88888888-8888-4888-8888-888888888888",
  iteration: "99999999-9999-4999-8999-999999999999",
  highAmount: "77777777-7777-4777-8777-777777777777",
  newDevice: "77777777-7777-4777-8777-777777777778",
  oldVelocity: "77777777-7777-4777-8777-777777777779",
};
const I = rulePerformanceIds;

// mode: "ok" | "empty" | "denied" | "error"; minResolved mirrors ruleperf.MinResolvedForPrecision (overridable to prove the UI reads it).
let mode = "ok", minResolved = 20, requests = [];
function reset() { mode = "ok"; minResolved = 20; requests = []; }
reset();

function caseOutcomes({ cases = 0, open = 0, confirmed = 0, falsePositive = 0, valuable = 0, noOutcome = 0, decisions = cases } = {}) {
  const resolved = confirmed + falsePositive;
  const status = resolved === 0 ? "no_resolved_cases" : resolved < minResolved ? "insufficient_sample" : "ok";
  return {
    decisions_in_cases: decisions, cases, open, closed: cases - open, confirmed_risk: confirmed, false_positive: falsePositive,
    valuable_alert: valuable, closed_without_outcome: noOutcome, resolved, precision: status === "ok" ? confirmed / resolved : null, precision_status: status,
  };
}

const hitDecisions = (approve, review, blockAndReview, decline) => ({ approve, review, block_and_review: blockAndReview, decline });

function window(days) {
  const requestedAt = new Date();
  const to = new Date(Math.floor(requestedAt.getTime() / 3600000) * 3600000 - 3600000);
  const from = new Date(Math.floor((requestedAt.getTime() - days * 86400000) / 3600000) * 3600000);
  // The rollup holds 40 days, so only the 90-day window is incomplete.
  const coveredFrom = new Date(Math.floor((requestedAt.getTime() - 40 * 86400000) / 3600000) * 3600000);
  return { days, from: from.toISOString(), to: to.toISOString(), requested_at: requestedAt.toISOString(), covered_from: coveredFrom.toISOString(), complete: coveredFrom <= from };
}

function rules(days) {
  const empty = mode === "empty";
  // Executions scale with the window so a window change is visible in the table.
  const scale = days / 30;
  return [
    { rule_id: I.highAmount, name: "High amount", iteration_id: I.iteration, iteration_version: 3, stable_rule_id: "high_amount", live: true,
      executions: Math.round(1200 * scale), hits: Math.round(85 * scale), skipped: 0, snoozed: 0, hit_decisions: hitDecisions(10, 50, 20, 5),
      cases: empty ? caseOutcomes() : caseOutcomes({ cases: 30, open: 8, confirmed: 15, falsePositive: 5, valuable: 2, decisions: 40 }) },
    { rule_id: I.newDevice, name: "New device", iteration_id: I.iteration, iteration_version: 3, stable_rule_id: "new_device", live: true,
      executions: Math.round(1200 * scale), hits: Math.round(12 * scale), skipped: 0, snoozed: 0, hit_decisions: hitDecisions(0, 9, 3, 0),
      cases: empty ? caseOutcomes() : caseOutcomes({ cases: 5, open: 1, confirmed: 3, falsePositive: 1 }) },
    { rule_id: I.oldVelocity, name: "Old velocity", iteration_id: "99999999-9999-4999-8999-999999999990", iteration_version: 2, stable_rule_id: "velocity", live: false,
      executions: Math.round(300 * scale), hits: 0, skipped: 0, snoozed: 0, hit_decisions: hitDecisions(0, 0, 0, 0), cases: caseOutcomes() },
  ];
}

function scenarioBody(days) {
  const empty = mode === "empty";
  return {
    scenario_id: I.scenario, window: window(days),
    counting: { min_resolved_for_precision: minResolved, max_window_days: 90, attribution: "case_once_per_rule" },
    rules: rules(days), rules_truncated: false,
    anomaly_bands: empty ? [] : [
      { alias: "payments_iforest", band: "0_49", decisions: 900, decision_outcomes: hitDecisions(880, 20, 0, 0), cases: caseOutcomes({ cases: 2, open: 0, confirmed: 0, falsePositive: 2 }) },
      { alias: "payments_iforest", band: "90_100", decisions: 40, decision_outcomes: hitDecisions(0, 28, 9, 3), cases: caseOutcomes({ cases: 24, open: 3, confirmed: 17, falsePositive: 4 }) },
    ],
    totals: empty ? caseOutcomes() : caseOutcomes({ cases: 33, open: 9, confirmed: 16, falsePositive: 6, valuable: 2, decisions: 44 }),
  };
}

function ruleBody(days, ruleId) {
  const rule = rules(days).find(item => item.rule_id === ruleId);
  if (!rule) return null;
  const daily = rule.executions === 0 ? [] : [
    { day: "2026-12-05", executions: 40, hits: 3 },
    { day: "2026-12-06", executions: 44, hits: 2 },
    { day: "2026-12-07", executions: 38, hits: 5 },
  ];
  return { scenario_id: I.scenario, window: window(days), counting: { min_resolved_for_precision: minResolved, max_window_days: 90, attribution: "case_once_per_rule" }, rule, daily };
}

const route = /^\/v1\/tenants\/([^/]+)\/scenarios\/([^/]+)\/rule-performance(?:\/([^/]+))?$/;

/** Returns true when the request was answered. capabilitiesFor maps a bearer token to its capabilities. */
export async function handleRulePerformance(req, url, send, capabilitiesFor) {
  if (url.pathname === "/reset") { reset(); return false; }
  if (url.pathname === "/fixture/rule-performance") {
    mode = url.searchParams.get("mode") ?? "ok";
    minResolved = Number(url.searchParams.get("min_resolved") ?? 20);
    send(204);
    return true;
  }
  if (url.pathname === "/fixture/rule-performance/requests") { send(200, { requests }); return true; }
  const match = route.exec(url.pathname);
  if (!match || req.method !== "GET") return false;
  const reply = (status, body) => { send(status, body); return true; };
  const fail = (status, code, message) => reply(status, { error: { code, message } });
  const caps = capabilitiesFor((req.headers.authorization ?? "").replace(/^Bearer /, ""));
  requests.push({ path: url.pathname, window_days: url.searchParams.get("window_days") });
  if (match[1] !== tenant) return fail(403, "authorization_denied", "tenant access denied");
  if (!caps.includes("scenarios:read") || !caps.includes("decisions:read") || mode === "denied") return fail(403, "authorization_denied", "decisions:read is required");
  const raw = url.searchParams.get("window_days");
  const days = raw === null ? 30 : Number(raw);
  if (!Number.isInteger(days) || days < 1 || days > 90) return fail(400, "invalid_window_days", "window_days must be an integer from 1 to 90");
  if (mode === "error") return fail(500, "rule_performance_failed", "rule performance could not be read");
  if (match[2] !== I.scenario) return fail(404, "not_found", "scenario or rule not found");
  if (!match[3]) return reply(200, scenarioBody(days));
  const body = ruleBody(days, match[3]);
  return body ? reply(200, body) : fail(404, "not_found", "scenario or rule not found");
}
