// Browser contract fixture for the live dashboard's own reads:
//   GET /v1/tenants/{tenantId}/dashboard/decision-activity?window=15m|1h|24h
//     (decision engine OpenAPI DashboardDecisionActivity; decisions:read,
//     human sessions; 400 invalid_window; 503 dashboard_unavailable)
//   GET /v1/tenants/{tenantId}/case-counts
//     (case-manager OpenAPI OpenCaseCounts; cases:read)
// Open monitor signals use the monitor fixture's summary. This mirrors the
// documented shapes, bucket arithmetic and gating; it is not the rollup.

const tenant = "11111111-1111-4111-8111-111111111111";
const windows = { "15m": [60, 15], "1h": [120, 30], "24h": [1800, 48] };
const activityRoute = /^\/v1\/tenants\/([^/]+)\/dashboard\/decision-activity$/;
const caseCountsRoute = /^\/v1\/tenants\/([^/]+)\/case-counts$/;

// mode: "ok" | "empty" | "error"; requests records every read served.
let mode = "ok", requests = [];
function reset() { mode = "ok"; requests = []; }
reset();

const outcomes = (approve, review, blockAndReview, decline) =>
  ({ approve, review, block_and_review: blockAndReview, decline, total: approve + review + blockAndReview + decline });

export function decisionActivity(windowName, now = new Date(), empty = false) {
  const [seconds, count] = windows[windowName];
  const step = seconds * 1000;
  const end = Math.floor(now.getTime() / step) * step + step;
  const start = end - count * step;
  const buckets = Array.from({ length: count }, (_, i) => {
    const c = empty ? outcomes(0, 0, 0, 0) : outcomes(20 + (i % 5) * 3, 4 + (i % 3), i % 2, i % 4 === 0 ? 1 : 0);
    return { start: new Date(start + i * step).toISOString(), ...c };
  });
  const totals = buckets.reduce((sum, b) => outcomes(sum.approve + b.approve, sum.review + b.review, sum.block_and_review + b.block_and_review, sum.decline + b.decline), outcomes(0, 0, 0, 0));
  const bins = Array.from({ length: 10 }, (_, i) => ({ from: i * 10, to: i * 10 + 10, decisions: empty ? 0 : [40, 60, 30, 12, 6, 4, 3, 2, 1, 1][i] }));
  const scored = bins.reduce((sum, b) => sum + b.decisions, 0);
  return {
    window: windowName, bucket_seconds: seconds,
    window_start: new Date(start).toISOString(), window_end: new Date(end).toISOString(), as_of: now.toISOString(),
    buckets, totals,
    top_rules: empty ? [] : [
      { scenario_id: "88888888-8888-4888-8888-888888888888", scenario_name: "Card payments", rule_key: "high_amount", rule_name: "High amount", hits: 87 },
      { scenario_id: "88888888-8888-4888-8888-888888888888", scenario_name: "Card payments", rule_key: "new_device", rule_name: "New device", hits: 31 },
    ],
    top_rules_limit: 10,
    anomaly_scores: { bins, scored_decisions: scored, unscored_decisions: empty ? 0 : Math.max(0, totals.total - scored) },
    last_decision_at: empty ? null : new Date(now.getTime() - 90_000).toISOString(),
    coverage_from: new Date(now.getTime() - 3 * 86400_000).toISOString(),
    drained_through: new Date(now.getTime() - 10_000).toISOString(),
    latency_recorded: false,
  };
}

export async function handleDashboard(req, url, send, capabilitiesFor) {
  if (url.pathname === "/reset") { reset(); return false; }
  if (url.pathname === "/fixture/dashboard") { mode = url.searchParams.get("mode") ?? "ok"; send(204); return true; }
  if (url.pathname === "/fixture/dashboard/requests") { send(200, { requests }); return true; }
  const activity = activityRoute.exec(url.pathname);
  const counts = caseCountsRoute.exec(url.pathname);
  if ((!activity && !counts) || req.method !== "GET") return false;
  const reply = (status, body) => { send(status, body); return true; };
  const fail = (status, code, message) => reply(status, { error: { code, message } });
  const caps = capabilitiesFor((req.headers.authorization ?? "").replace(/^Bearer /, ""));
  requests.push({ path: url.pathname, window: url.searchParams.get("window") });
  if ((activity ?? counts)[1] !== tenant) return fail(403, "forbidden", "tenant access denied");
  if (activity) {
    if (!caps.includes("decisions:read")) return fail(403, "forbidden", "decisions:read is required");
    const name = url.searchParams.get("window") ?? "1h";
    if (!windows[name]) return fail(400, "invalid_window", "window must be one of 15m, 1h, 24h");
    if (mode === "error") return fail(503, "dashboard_unavailable", "dashboard data is temporarily unavailable");
    return reply(200, decisionActivity(name, new Date(), mode === "empty"));
  }
  if (!caps.includes("cases:read")) return reply(403, { error: "cases:read is required" });
  if (mode === "error") return reply(503, { error: "Case counts are temporarily unavailable." });
  return reply(200, mode === "empty" ? { open: 0, unassigned: 0, capped: false, cap: 9999 } : { open: 17, unassigned: 5, capped: false, cap: 9999 });
}
