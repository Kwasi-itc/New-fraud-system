import { expect, test, type Page } from "@playwright/test";
import { semanticsComparisonLink, omittedEvaluation, omittedEvaluationText } from "../../src/lib/test-run-comparison";

// The draft-against-live comparison of a test run, against mocks shaped like the
// decision engine's GET .../outcome-changes and .../phantom-decisions/{id}/rule-executions.

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const draft = "99999999-9999-4999-8999-999999999999";
const live = "99999999-9999-4999-8999-999999999990";
const testRun = "66666666-6666-4666-8666-666666666666";
const phantom = "55555555-5555-4555-8555-555555555551";
const field = (name: string, value: unknown) => ({ function: "Payload", children: [{ constant: name, return_value: name }], return_value: value });

const counts = { trigger_changed: 1, outcome_changed: 3, score_changed: 0, rule_outcomes_changed: 2, unchanged: 40 };
const comparison = (index: number, overrides: Record<string, unknown> = {}) => ({
  id: `44444444-4444-4444-8444-44444444444${index}`, phantom_decision_id: phantom, object_id: `record-${index}`, category: "outcome_changed",
  live_semantics: "v2", draft_semantics: "v3", live_triggered: true, draft_triggered: true, live_outcome: "decline", draft_outcome: "review",
  live_score: 90, draft_score: 40, changed_rule_count: 3, created_at: `2026-12-01T10:0${index}:00Z`, ...overrides,
});
const executions = [
  // Unchanged rule: no live_outcome, no tree.
  { id: "e0", phantom_decision_id: phantom, rule_id: "r0", rule_name: "High amount", outcome: "hit", score_modifier: 20, created_at: "2026-12-01T10:00:00Z" },
  // v3: not-equal on a missing channel is unknown, so the draft skips where live hit.
  { id: "e1", phantom_decision_id: phantom, rule_id: "r1", rule_name: "Channel is not web", outcome: "skipped", live_outcome: "hit", score_modifier: 50, created_at: "2026-12-01T10:00:00Z",
    evaluation: { function: "and", return_value: null, children: [
      { function: "neq", return_value: null, details: { null_reason: "null_operand" }, children: [field("channel", null), { constant: "web", return_value: "web" }] },
      { function: "gt", skipped: true, children: [field("amount", 12), { constant: 10, return_value: 10 }] },
    ] } },
  { id: "e2", phantom_decision_id: phantom, rule_id: "r2", rule_name: "Large list", outcome: "no_hit", live_outcome: "hit", score_modifier: 10, created_at: "2026-12-01T10:00:00Z",
    evaluation: { function: "is_in_list", return_value: false, details: { evaluation_omitted: "too_large", limit_bytes: 16384 } } },
];

async function openTestRun(page: Page, options: { failOutcomeChanges?: boolean } = {}) {
  const requests: string[] = [];
  await page.route("**/api/decisions/**", route => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    let json: unknown = {};
    if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: live } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: draft, scenario_id: scenario, version: 2, status: "committed" }, { id: live, scenario_id: scenario, version: 1, status: "live" }] };
    else if (path.endsWith(`/test-runs/${testRun}`)) json = { test_run: { id: testRun, tenant_id: tenant, scenario_id: scenario, live_iteration_id: live, phantom_iteration_id: draft, status: "up", created_at: "2026-12-01T09:00:00Z", expires_at: "2026-12-08T09:00:00Z", updated_at: "2026-12-01T09:00:00Z" } };
    else if (path.endsWith("/decision-data-by-score")) json = { decisions: [] };
    else if (path.endsWith("/data-by-rule-execution")) json = { rules: [] };
    else if (path.endsWith("/outcome-changes") && options.failOutcomeChanges) return route.fulfill({ status: 500, json: { error: "list_test_run_outcome_changes_failed" } });
    else if (path.endsWith("/outcome-changes")) {
      requests.push(url.search);
      const category = url.searchParams.get("category");
      const cursor = url.searchParams.get("cursor");
      if (!category) json = { counts, total: 46 };
      else if (category === "outcome_changed" && !cursor) json = { counts, total: 46, items: [comparison(1), comparison(2)], next_cursor: "opaque-page-2" };
      else if (category === "outcome_changed") json = { counts, total: 46, items: [comparison(3)] };
      else if (category === "trigger_changed") json = { counts, total: 46, items: [comparison(4, { category, phantom_decision_id: null, draft_triggered: false, draft_outcome: "", draft_score: 0, changed_rule_count: 0 })] };
      else json = { counts, total: 46, items: [] };
    } else if (path.endsWith(`/phantom-decisions/${phantom}/rule-executions`)) json = { rule_executions: executions };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/tests/${testRun}#outcome-changes`);
  return requests;
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("helpers: the v3 warning deep-links to the newest comparison of this version, and omitted trees are explained", () => {
  const run = (id: string, created: string, phantomIteration = draft, liveIteration = live) => ({ id, tenant_id: tenant, scenario_id: scenario, live_iteration_id: liveIteration, phantom_iteration_id: phantomIteration, status: "up", created_at: created, expires_at: created, updated_at: created });
  const runs = [run("old", "2026-11-01T00:00:00Z"), run("new", "2026-12-01T00:00:00Z"), run("other-draft", "2026-12-02T00:00:00Z", "x"), run("other-live", "2026-12-03T00:00:00Z", draft, "y")];
  expect(semanticsComparisonLink(scenario, runs, draft, live)).toEqual({ href: `/detection/${scenario}/tests/new#outcome-changes`, existing: true });
  expect(semanticsComparisonLink(scenario, [], draft, live)).toEqual({ href: `/detection/${scenario}/tests`, existing: false });
  expect(omittedEvaluation({ function: "eq", return_value: true })).toBeNull();
  expect(omittedEvaluationText(omittedEvaluation({ details: { evaluation_omitted: "too_large", limit_bytes: 16384 } })!)).toContain("larger than 16,384 bytes");
  expect(omittedEvaluationText(omittedEvaluation({ details: { evaluation_omitted: "decision_limit" } })!)).toContain("at most 16 changed rules");
});

test("counts per category, a keyset-paged list, and per decision the changed rules with the draft's stored tree", async ({ page }) => {
  const requests = await openTestRun(page);
  const categories = page.getByRole("radiogroup", { name: "Outcome change category" });
  await expect(categories.getByRole("radio", { name: /Outcome changed\s*3/ })).toHaveAttribute("aria-checked", "false");
  // The largest change with evaluations is selected first.
  await expect(categories.getByRole("radio", { name: /Trigger changed\s*1/ })).toHaveAttribute("aria-checked", "true");
  await expect(categories.getByRole("radio", { name: /Unchanged\s*40/ })).toBeVisible();
  const triggerList = page.getByRole("list", { name: "Trigger changed evaluations" });
  await triggerList.getByRole("button", { name: /record-4/ }).click();
  await expect(triggerList).toContainText("Draft: did not trigger");
  await expect(triggerList).toContainText("The draft did not trigger for this record, so no draft decision or rule evidence was stored.");

  await categories.getByRole("radio", { name: /Outcome changed/ }).click();
  const list = page.getByRole("list", { name: "Outcome changed evaluations" });
  await expect(list.getByRole("listitem")).toHaveCount(2);
  await page.getByRole("button", { name: "Load more" }).click();
  await expect(list.getByRole("button", { name: /record-3/ })).toBeVisible();
  await expect(page.getByRole("button", { name: "Load more" })).toHaveCount(0);
  expect(requests).toContain("?category=outcome_changed&limit=25&cursor=opaque-page-2");

  await list.getByRole("button", { name: /record-1/ }).click();
  const changes = page.getByRole("list", { name: "Rule changes" });
  await expect(changes.getByRole("listitem", { name: /^Rule / })).toHaveCount(2);
  await expect(changes).not.toContainText("High amount");
  const skipped = changes.getByRole("listitem", { name: "Rule Channel is not web" });
  await expect(skipped.getByRole("region", { name: "Live" })).toContainText("Hit");
  await expect(skipped.getByRole("region", { name: "Live" })).toContainText("only the live rule's outcome");
  const draftSide = skipped.getByRole("region", { name: "Draft" });
  await expect(draftSide).toContainText("Skipped: missing data");
  await expect(draftSide).toContainText("Unknown (missing data)");
  await expect(draftSide).toContainText("Not evaluated");
  const omitted = changes.getByRole("listitem", { name: "Rule Large list" }).getByRole("note", { name: "Evaluation tree not stored" });
  await expect(omitted).toContainText("larger than 16,384 bytes");
  await expect(omitted).toContainText("Recorded result: No hit");
  // Three rules changed and the draft stores two: the third exists only in the live version.
  await expect(list).toContainText("1 changed rule exists only in the live version");
});

test("a failing outcome-changes read is reported, not shown as empty", async ({ page }) => {
  await openTestRun(page, { failOutcomeChanges: true });
  await expect(page.getByRole("alert").filter({ hasText: "Outcome changes could not be loaded" })).toBeVisible();
});
