import { expect, test, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";
import { rulePerformanceIds as ids } from "./rule-performance-fixture.mjs";

// Rule performance from case outcomes. The scenario and rule editor reads are
// mocked in the browser; the two rule-performance reads go through the real
// decisions proxy to the shared fixture (rule-performance-fixture.mjs), so the
// session's own token and capabilities reach the contract.

const tenant = "11111111-1111-4111-8111-111111111111";
const fixture = "http://127.0.0.1:3199";

async function mockDetection(page: Page) {
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/decisions/**", route => {
    const path = new URL(route.request().url()).pathname;
    if (path.includes("/rule-performance")) return route.continue();
    let json: unknown = {};
    if (path.endsWith(`/scenarios/${ids.scenario}`)) json = { scenario: { id: ids.scenario, tenant_id: tenant, name: "Payments", description: "Card payments", trigger_object_type: "transactions", live_iteration_id: ids.iteration } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: ids.iteration, scenario_id: ids.scenario, version: 3, status: "live", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: ids.highAmount, iteration_id: ids.iteration, name: "High amount", description: "", stable_rule_id: "high_amount", rule_group: "", display_order: 1, formula: { function: "gt", children: [{ function: "Payload", children: [{ constant: "amount" }] }, { constant: 5000 }] }, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: catalogue(["eq", "gt", "and", "or"]) };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [{ name: "Payload", children: [{ constant: "amount" }] }], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/validate")) json = { validation: { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
}

async function signIn(page: Page, session: string) {
  await page.context().addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

async function requests(page: Page): Promise<{ path: string; window_days: string | null }[]> {
  return (await (await page.request.get(`${fixture}/fixture/rule-performance/requests`)).json()).requests;
}

const panel = (page: Page) => page.getByRole("region", { name: "Rule performance" });
const row = (page: Page, name: string) => panel(page).getByRole("row").filter({ has: page.getByRole("rowheader", { name: new RegExp(name) }) });

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

test("the scenario page lists every rule with counts and shows precision only with a sufficient sample", async ({ page }) => {
  await signIn(page, "fixture-admin");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}`);

  const highAmount = row(page, "High amount");
  await expect(highAmount).toContainText("Version 3");
  await expect(highAmount).toContainText("Live");
  await expect(highAmount.getByRole("cell")).toHaveText(["1,200", "85", "7.1%", "Approve 10 · Review 50 · Block and review 20 · Decline 5", "30", "8", "15", "5", "2", "0", "75% (15 of 20 resolved)"]);

  // Below the engine's minimum: counts and the needed sample, never a percentage.
  const newDevice = row(page, "New device");
  const precision = newDevice.getByRole("cell").last();
  await expect(precision).toHaveText("3 of 4 resolved — needs 20 for a rate");
  await expect(precision).not.toContainText("%");

  await expect(row(page, "Old velocity").getByRole("cell").last()).toHaveText("No resolved cases");
  await expect(row(page, "Old velocity")).toContainText("Version 2");
  await expect(row(page, "Old velocity")).not.toContainText("Live");

  // Scenario totals count each case once.
  await expect(row(page, "All cases in the window").getByRole("cell")).toHaveText(["33", "9", "16", "6", "2", "0", "72.7% (16 of 22 resolved)"]);

  // Anomaly score bands.
  const high = row(page, "90–100");
  await expect(high.getByRole("cell")).toHaveText(["payments_iforest", "40", "Review 28 · Block and review 9 · Decline 3", "24", "3", "17", "4", "0", "0", "81% (17 of 21 resolved)"]);
  await expect(row(page, "0–49").getByRole("cell").last()).toHaveText("0 of 2 resolved — needs 20 for a rate");

  await expect(panel(page).getByText(/^Data through .* UTC; the hourly rollup runs about an hour behind live decisions\.$/)).toBeVisible();
  await panel(page).getByText("How outcomes are counted").click();
  await expect(panel(page).getByText("A case counts once for every rule that fired on at least one of its decisions in the window.")).toBeVisible();
  await expect(panel(page).getByText(/Precision = confirmed risk \/ \(confirmed risk \+ false positive\)/)).toBeVisible();
  await expect(panel(page).getByText(/Outcomes come from case closures/)).toBeVisible();
  expect((await requests(page)).map(item => item.window_days)).toEqual(["30"]);
});

test("the window selector requests the chosen window and explains a window the rollup does not fully cover", async ({ page }) => {
  await signIn(page, "fixture-admin");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}`);
  const window = panel(page).getByRole("group", { name: "Window" });
  await expect(window.getByRole("button", { name: "30 days" })).toHaveAttribute("aria-pressed", "true");
  await expect(row(page, "High amount").getByRole("cell").first()).toHaveText("1,200");

  await window.getByRole("button", { name: "7 days" }).click();
  await expect(window.getByRole("button", { name: "7 days" })).toHaveAttribute("aria-pressed", "true");
  await expect(row(page, "High amount").getByRole("cell").first()).toHaveText("280");
  await expect(panel(page).getByRole("note").filter({ hasText: "Rule performance data starts" })).toHaveCount(0);

  await window.getByRole("button", { name: "90 days" }).click();
  await expect(row(page, "High amount").getByRole("cell").first()).toHaveText("3,600");
  await expect(panel(page).getByRole("note").filter({ hasText: /^Rule performance data starts .* UTC, after the start of this 90-day window \(.* UTC\)\. Earlier decisions are not counted\.$/ })).toBeVisible();

  expect((await requests(page)).map(item => item.window_days)).toEqual(["30", "7", "90"]);
});

test("the minimum resolved sample comes from the response, not the browser", async ({ page }) => {
  await page.request.get(`${fixture}/fixture/rule-performance?min_resolved=25`);
  await signIn(page, "fixture-admin");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}`);
  await expect(row(page, "High amount").getByRole("cell").last()).toHaveText("15 of 20 resolved — needs 25 for a rate");
  await panel(page).getByText("How outcomes are counted").click();
  await expect(panel(page).getByText(/A rate is shown only from 25 resolved cases\./)).toBeVisible();
});

test("a window without case outcomes says so and still lists rule activity", async ({ page }) => {
  await page.request.get(`${fixture}/fixture/rule-performance?mode=empty`);
  await signIn(page, "fixture-admin");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}`);
  await expect(panel(page).getByRole("note").filter({ hasText: "No case outcomes yet" })).toBeVisible();
  await expect(row(page, "High amount").getByRole("cell").first()).toHaveText("1,200");
  await expect(row(page, "High amount").getByRole("cell").last()).toHaveText("No resolved cases");
  await expect(panel(page).getByText("Anomaly score bands")).toHaveCount(0);
});

test("the rule page shows that rule version and its daily executions and hits", async ({ page }) => {
  await signIn(page, "fixture-workflow");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}/edit/rules/${ids.highAmount}?iterationId=${ids.iteration}`);
  const section = panel(page);
  await expect(section.getByText("Counts for this rule version only (version 3, live).")).toBeVisible();
  await expect(section.getByRole("definition").first()).toHaveText("1,200");
  await expect(section.getByText("75% (15 of 20 resolved)")).toBeVisible();
  await expect(section.getByText("Hit decisions: Approve 10 · Review 50 · Block and review 20 · Decline 5")).toBeVisible();
  const daily = section.getByRole("table", { name: "Daily executions and hits" });
  await expect(daily.getByRole("row")).toHaveCount(4);
  await expect(daily.getByRole("row").filter({ has: page.getByRole("rowheader", { name: "2026-12-07" }) }).getByRole("cell")).toHaveText(["38", "5", "13.2%"]);

  await section.getByRole("button", { name: "7 days" }).click();
  await expect(section.getByRole("definition").first()).toHaveText("280");
  const ruleRequests = (await requests(page)).filter(item => item.path.endsWith(`/rule-performance/${ids.highAmount}`));
  expect(ruleRequests.map(item => item.window_days)).toEqual(["30", "7"]);
});

test("a refused read explains the permission, and a failed read can be retried", async ({ page }) => {
  await page.request.get(`${fixture}/fixture/rule-performance?mode=denied`);
  await signIn(page, "fixture-admin");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}`);
  await expect(panel(page).getByText("Rule performance requires the decisions:read and scenarios:read permissions.")).toBeVisible();
  await expect(panel(page).getByRole("table")).toHaveCount(0);

  await page.request.get(`${fixture}/fixture/rule-performance?mode=error`);
  await page.reload();
  const alert = panel(page).getByRole("alert");
  await expect(alert).toContainText("rule performance could not be read");
  await page.request.get(`${fixture}/fixture/rule-performance?mode=ok`);
  await alert.getByRole("button", { name: "Retry" }).click();
  await expect(row(page, "High amount").getByRole("cell").first()).toHaveText("1,200");
});

test("a role without decision access does not see or request rule performance", async ({ page }) => {
  // The investigator role has neither scenarios:read nor decisions:read; the scenario reads are mocked.
  await signIn(page, "fixture-analyst");
  await mockDetection(page);
  await page.goto(`/detection/${ids.scenario}`);
  await expect(page.getByRole("heading", { name: "Payments" })).toBeVisible();
  await expect(panel(page)).toHaveCount(0);
  expect(await requests(page)).toEqual([]);
});
