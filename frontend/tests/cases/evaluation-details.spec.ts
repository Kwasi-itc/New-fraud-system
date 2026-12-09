import { expect, test } from "@playwright/test";
import { detailedNodes } from "../../src/components/detection/rule-execution-evidence";

const tenant = "11111111-1111-4111-8111-111111111111";
const decision = "44444444-4444-4444-8444-444444444444";
const scenario = "88888888-8888-4888-8888-888888888888";
const constant = (value: string | number | boolean) => ({ constant: value, return_value: value });
const ipField = { function: "Payload", return_value: "203.0.113.7", children: [constant("ip_address")] };
const riskScore = {
  function: "risk_signal_score", return_value: 60,
  named_children: { subject_type: constant("ip"), value: ipField },
  details: {
    subject_type: "ip", subject_value: "203.0.113.7", evaluated_at: "2026-11-26T13:42:18Z",
    active_signal_count: 2, total_weight: 60,
    signals: { reconnaissance: { total_weight: 40, count: 1 }, declined_payment: { total_weight: 20, count: 1 } },
  },
};
const execution = (id: string, name: string, evaluation: object) => ({
  id, decision_id: decision, rule_id: id, rule_name: name, outcome: "hit", score_modifier: 30, evaluation, created_at: "2026-11-26T13:42:18Z",
});

test.beforeEach(async ({ page, context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-analyst", domain: "127.0.0.1", path: "/" }]);
  await page.route("**/api/decisions/tenants/**", async route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith(`/decisions/${decision}`)) return route.fulfill({ json: {
      decision: { id: decision, tenant_id: tenant, scenario_id: scenario, scenario_iteration_id: "iteration-1", object_id: "payment-1", object_type: "transactions", outcome: "review", score: 60, triggered: true, created_at: "2026-11-26T13:42:18Z", request_body: { fields: { ip_address: "203.0.113.7" } } },
      rule_executions: [
        execution("rule-risk", "Carried IP risk", { function: "gte", return_value: true, children: [riskScore, constant(50)] }),
        execution("rule-plain", "Large amount", { function: "gt", return_value: true, children: [{ function: "Payload", return_value: 900, children: [constant("amount")] }, constant(500)] }),
      ],
    } });
    if (path.endsWith(`/scenarios/${scenario}`)) return route.fulfill({ json: { scenario: { id: scenario, name: "Payment checks" } } });
    if (path.endsWith("/iterations")) return route.fulfill({ json: { iterations: [{ id: "iteration-1", version: 1, score_review_threshold: 40, score_block_and_review_threshold: 70, score_decline_threshold: 90 }] } });
    if (path.endsWith("/rules")) return route.fulfill({ json: { rules: [] } });
    return route.fulfill({ json: { workflow_executions: [], scoring_requests: [] } });
  });
});

test("rule evidence renders recorded function details, including nested signal breakdowns", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /Carried IP risk/ }).click();
  const dialog = page.getByRole("dialog", { name: "Rule execution" });
  await expect(dialog).toContainText("Observed: 60 ≥ 50");
  const details = dialog.getByRole("region", { name: "Details for risk_signal_score" });
  await expect(details).toBeVisible();
  const row = (label: string) => details.locator("dl > div").filter({ has: page.locator("dt", { hasText: new RegExp(`^${label}$`) }) }).first();
  await expect(row("subject type").locator("dd")).toHaveText("ip");
  await expect(row("subject value").locator("dd")).toHaveText("203.0.113.7");
  await expect(row("active signal count").locator("dd")).toHaveText("2");
  await expect(row("total weight").locator("dd").first()).toHaveText("60");
  const reconnaissance = row("reconnaissance");
  await expect(reconnaissance).toContainText("total weight");
  await expect(reconnaissance).toContainText("40");
  await expect(row("declined payment")).toContainText("20");
});

test("rules without details render unchanged", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /Large amount/ }).click();
  const dialog = page.getByRole("dialog", { name: "Rule execution" });
  await expect(dialog).toContainText("Observed: 900 > 500");
  await expect(dialog.getByRole("region", { name: /^Details for/ })).toHaveCount(0);
});

test("details are collected from nested nodes and ignore empty or malformed values", () => {
  const tree = {
    function: "and",
    children: [
      { function: "gte", children: [riskScore, constant(50)] },
      { function: "IPASN", details: {} },
      { function: "eq", details: ["not", "an", "object"] as unknown as Record<string, never> },
      { function: "has_risk_signal", named_children: { inner: { function: "IPASOrg", details: { found: false } } } },
    ],
  };
  expect(detailedNodes(tree).map(item => item.node.function)).toEqual(["risk_signal_score", "IPASOrg"]);
  expect(detailedNodes(undefined)).toEqual([]);
  expect(detailedNodes({ function: "gt", children: [constant(1), constant(0)] })).toEqual([]);
});
