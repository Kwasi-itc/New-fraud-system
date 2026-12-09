import { expect, test } from "@playwright/test";

const tenant = "11111111-1111-4111-8111-111111111111";
const decision = "44444444-4444-4444-8444-444444444444";
const scenario = "88888888-8888-4888-8888-888888888888";
const constant = (value: string | number | boolean) => ({ constant: value, return_value: value });
const amount = { function: "Payload", return_value: 950, children: [constant("amount")] };
// A null statistical result is evaluated (not short-circuited): return_value is null and
// details carry null_reason. Evidence shapes recorded by the decision engine (internal/runtime/ast_eval/statistics.go).
const skippedZScore = {
  function: "z_score", return_value: null,
  named_children: { value: amount, profile: constant("merchant_amount") },
  details: { profile: "merchant_amount", scope: "entity", entity_field: "merchant_id", entity_value: "m-1", definition_status: "ready", min_samples: 30, sample_count: 4, row_count: 4, sufficient_history: false, computed_at: "2026-11-26T12:00:00Z", null_reason: "insufficient_history" },
};
const peerRank = {
  function: "percentile_rank", return_value: 97,
  named_children: { value: amount, profile: constant("merchant_amount") },
  details: {
    profile: "merchant_amount", scope: "peer_group", peer_group_fallback: true, entity_profile_reason: "no_profile_row",
    entity_field: "segment", entity_value: "retail", min_samples: 30, sample_count: 1200, row_count: 1300, sufficient_history: true,
    computed_at: "2026-11-26T12:00:00Z", value: 950, rank_lower: 95, rank_upper: 99,
    percentile_anchors: { "0": 1, "50": 120, "95": 900, "99": 1100, "100": 5000 }, histogram_relative_error: 0.02,
  },
};
// is_novel "seen" answers carry exclusion evidence; "never true" is the engine's contract.
const novelBase = {
  set: "device_ips", lookback: "P30D", entity_field: "device_id", entity_value: "d-1", seen_value: "203.0.113.7",
  trigger_time: "2026-11-26T13:40:00Z", trigger_time_source: "record_marker_approximate", evaluated_at: "2026-11-26T13:42:18Z",
  record_marker_sighted_at: "2026-11-26T13:40:00Z", record_marker_matches: true, record_marker_approximate: true,
  record_marker_sighted_not_before: "2026-11-20T00:00:00Z", marker_backfill_state: "completed",
  trigger_ingested_at: "2026-11-26T13:41:00Z", trigger_ingested_at_source: "stored_record",
};
const novelNode = (returnValue: boolean | null, details: object) => ({
  function: "is_novel", return_value: returnValue,
  named_children: { set: constant("device_ips"), value: { function: "Payload", return_value: "203.0.113.7", children: [constant("ip")] }, lookback: constant("P30D") },
  details: { ...novelBase, ...details },
});
const seenUnknown = novelNode(false, { result: "seen", seen_only_by_excluded_records: "unknown", exclusion_probe: { examined: 64, excluded: 64, limit: 64, window_start: "2026-10-21T00:00:00Z", window_end: "2026-11-20T00:00:00Z" } });
const seenClaimedTrue = novelNode(false, { result: "seen", seen_only_by_excluded_records: true, exclusion_probe: "failed" });
const undetermined = novelNode(null, { result: "unknown", null_reason: "approximate_marker_undetermined" });
const execution = (id: string, name: string, evaluation: object, outcome = "hit") => ({
  id, decision_id: decision, rule_id: id, rule_name: name, outcome, score_modifier: 30, evaluation, created_at: "2026-11-26T13:42:18Z",
});

test.beforeEach(async ({ page, context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-analyst", domain: "127.0.0.1", path: "/" }]);
  await page.route("**/api/decisions/tenants/**", async route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith(`/decisions/${decision}`)) return route.fulfill({ json: {
      decision: { id: decision, tenant_id: tenant, scenario_id: scenario, scenario_iteration_id: "iteration-1", object_id: "payment-1", object_type: "transactions", outcome: "review", score: 30, triggered: true, created_at: "2026-11-26T13:42:18Z", request_body: { fields: { amount: 950 } } },
      rule_executions: [
        execution("rule-z", "Unusual amount", { function: "gte", return_value: null, children: [skippedZScore, constant(3)] }, "skipped"),
        execution("rule-rank", "Top of segment", { function: "gte", return_value: true, children: [peerRank, constant(95)] }),
        execution("rule-seen", "Known device address", { function: "not", return_value: true, children: [seenUnknown] }),
        execution("rule-claimed", "Known device address again", { function: "not", return_value: true, children: [seenClaimedTrue] }),
        execution("rule-undetermined", "New device address", undetermined, "skipped"),
      ],
    } });
    if (path.endsWith(`/scenarios/${scenario}`)) return route.fulfill({ json: { scenario: { id: scenario, name: "Payment checks" } } });
    if (path.endsWith("/iterations")) return route.fulfill({ json: { iterations: [{ id: "iteration-1", version: 1, score_review_threshold: 40, score_block_and_review_threshold: 70, score_decline_threshold: 90 }] } });
    if (path.endsWith("/rules")) return route.fulfill({ json: { rules: [] } });
    return route.fulfill({ json: { workflow_executions: [], scoring_requests: [] } });
  });
});

test("a null statistical result explains why the rule was skipped", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /Unusual amount/ }).click();
  const details = page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for z_score" });
  await expect(details.getByRole("note", { name: "Why this rule was skipped" })).toHaveText(
    "No value, so the rule was skipped. The entity had too little history: fewer samples than the profile's minimum."
  );
  const summary = details.getByRole("definition").locator("xpath=..").filter({ hasText: "Sample size" });
  await expect(summary).toContainText("4 (minimum 30)");
  await expect(details).toContainText("Profile computed at");
  await expect(details).toContainText("26 Nov 2026, 12:00 UTC");
  // Unsummarised keys still render generically.
  await expect(details).toContainText("entity value");
  await expect(details).toContainText("m-1");
});

test("peer-group fallback and the percentile bracket are presented", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /Top of segment/ }).click();
  const details = page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for percentile_rank" });
  await expect(details.getByRole("note", { name: "Peer-group baseline used" })).toContainText("(no baseline exists yet for this entity)");
  const summary = details.getByRole("list", { name: "Baseline summary" }).or(details.locator("dl[aria-label='Baseline summary']"));
  await expect(summary).toContainText("True percentile rank");
  await expect(summary).toContainText("between 95 and 99");
  await expect(summary).toContainText("Observed value");
  await expect(summary).toContainText("950");
  await expect(summary).toContainText("1,200 (minimum 30)");
  await expect(details.getByRole("note", { name: "Why this rule was skipped" })).toHaveCount(0);
  // Anchors (including min "0" and max "100") stay in the generic list.
  await expect(details).toContainText("percentile anchors");
  await expect(details).toContainText("5000");
});

test("is_novel evidence: exclusion check, approximate markers and their null reasons in plain language", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /^Known device address Matched/ }).click();
  let details = page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for is_novel" });
  const summary = details.locator("dl[aria-label='Baseline summary']");
  await expect(summary).toContainText("Seen before in the lookback window");
  await expect(summary).toContainText("Seen only by records excluded from training");
  await expect(summary).toContainText("Could not be determined");
  await expect(summary).toContainText("Checked the 64 most recent sightings in the window (at most 64), 64 by excluded records.");
  await expect(summary).toContainText("Approximate (backfilled): the record used the value no earlier than 20 Nov 2026, 00:00 UTC");
  await expect(summary).toContainText("whose time was backfilled approximately");
  await expect(summary).toContainText("Record ingested at");
  await expect(summary).toContainText("(from the stored record's last update)");
  await expect(details).not.toContainText("seen only by excluded records");
  await page.keyboard.press("Escape");

  // Even if a stored value claimed true, it never reads as "yes".
  await page.getByRole("button", { name: /Known device address again/ }).click();
  details = page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for is_novel" });
  const claimed = details.locator("dl[aria-label='Baseline summary']").locator("div").filter({ hasText: "Seen only by records excluded from training" });
  await expect(claimed).toContainText("Could not be determined");
  await expect(claimed).not.toContainText("Yes");
  await expect(details).toContainText("The check failed (logged); the answer above was not affected.");
  await page.keyboard.press("Escape");

  await page.getByRole("button", { name: /New device address/ }).click();
  details = page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for is_novel" });
  await expect(details.getByRole("note", { name: "Why this rule was skipped" })).toContainText("An approximate marker can never prove a value is new.");
});
