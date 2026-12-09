import { expect, test, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const liveIteration = "99999999-9999-4999-8999-999999999990";
const rule = "77777777-7777-4777-8777-777777777777";
const payload = (field: string) => ({ name: "Payload", children: [{ constant: field }] });
const operators = ["eq", "neq", "gt", "gte", "lt", "lte", "in", "IsNotInList", "IsEmpty", "IsNotEmpty"];
// GET /anomaly/aliases shape (openapi AnomalyAlias).
const alias = (name: string, objectType: string, activeModel: string | null) => ({ id: `${name}-id`, name, object_type: objectType, description: "", active_model_id: activeModel, feature_set_id: null, revision: 1, created_at: "2026-11-01T00:00:00Z", created_by: "admin", updated_at: "2026-11-01T00:00:00Z" });
const aliases = [alias("payments_anomaly", "transactions", "a4000000-0000-4000-8000-000000000001"), alias("new_payments", "transactions", null), alias("logins_anomaly", "logins", null)];

type Options = { formula?: unknown; functions?: string[] };

async function openRule(page: Page, options: Options = {}) {
  const saved: unknown[] = [];
  const functions = options.functions ?? [...operators, "anomaly_score"];
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/ingestion/**", route => route.fulfill({ json: { definitions: [] } }));
  await page.route("**/api/decisions/**", route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    let json: unknown = {};
    if (request.method() === "PUT" && path.endsWith(`/rules/${rule}`)) {
      const body = request.postDataJSON();
      saved.push(body.formula);
      json = { rule: { id: rule, iteration_id: iteration, ...body } };
    } else if (path.endsWith("/anomaly/aliases")) json = { aliases, next_cursor: null };
    else if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: null } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: iteration, scenario_id: scenario, version: 1, status: "draft", evaluation_semantics: "v3", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Unusual payment", description: "", stable_rule_id: "unusual", rule_group: "", display_order: 1, formula: options.formula ?? { constant: true }, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: catalogue(functions) };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [payload("amount")], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/validate")) json = { validation: { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
  await expect(page.getByText("Settings", { exact: true })).toBeVisible();
  return saved;
}

async function openAnomalyFunctions(page: Page, operand: RegExp = /Select an operand/) {
  await page.getByRole("button", { name: operand }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await page.getByRole("button", { name: /^Anomaly models/ }).click();
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("anomaly_score offers aliases of the trigger object, warns without an active model and reloads for editing", async ({ page }) => {
  const saved = await openRule(page);
  await openAnomalyFunctions(page);
  await page.getByRole("button", { name: /^Anomaly score/ }).click();
  const dialog = page.getByRole("dialog", { name: "Anomaly score" });
  const picker = dialog.getByRole("combobox", { name: "Alias" });
  await expect(picker.locator("option", { hasText: "payments_anomaly · active model" })).toHaveCount(1);
  await expect(picker.locator("option", { hasText: "logins_anomaly — scores logins" })).toHaveAttribute("disabled", "");
  await picker.selectOption("new_payments");
  await expect(dialog.getByRole("note", { name: "No active model" })).toContainText("new_payments has no active model yet.");
  await picker.selectOption("payments_anomaly");
  await expect(dialog.getByRole("note", { name: "No active model" })).toHaveCount(0);
  await dialog.getByRole("spinbutton", { name: "Threshold" }).fill("120");
  await expect(dialog.getByRole("alert")).toContainText("from 0 to 100");
  await expect(dialog.getByRole("button", { name: "Save function" })).toBeDisabled();
  await dialog.getByRole("spinbutton", { name: "Threshold" }).fill("90");
  await dialog.getByRole("combobox", { name: "Threshold comparison" }).selectOption("gte");
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByText("Anomaly score (payments_anomaly)").first()).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  const score = { function: "anomaly_score", named_children: { alias: { constant: "payments_anomaly" } } };
  expect(saved[0]).toEqual({ function: "gte", children: [score, { constant: 90 }] });

  await page.unrouteAll({ behavior: "ignoreErrors" });
  await openRule(page, { formula: saved[0] });
  await expect(page.getByText("Anomaly score (payments_anomaly)").first()).toBeVisible();
  await openAnomalyFunctions(page, /Anomaly score \(payments_anomaly\)/);
  await page.getByRole("button", { name: /^Edit anomaly score/ }).click();
  const edit = page.getByRole("dialog", { name: "Anomaly score" });
  await expect(edit.getByRole("combobox", { name: "Alias" })).toHaveValue("payments_anomaly");
  await expect(edit.getByRole("spinbutton", { name: "Threshold" })).toHaveValue("90");
  await expect(edit.getByRole("combobox", { name: "Threshold comparison" })).toHaveValue("gte");
});

test("anomaly_score is offered only when the engine's catalogue lists it", async ({ page }) => {
  await openRule(page, { functions: operators });
  await page.getByRole("button", { name: "Select an operand..." }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await expect(page.getByRole("button", { name: /^Anomaly models/ })).toHaveCount(0);
});

test("publishing a v3 version over a live v2 version warns and points to a test run without blocking", async ({ page }) => {
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/decisions/**", route => {
    const path = new URL(route.request().url()).pathname;
    let json: unknown = {};
    if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: liveIteration } };
    else if (path.endsWith("/iterations")) json = { iterations: [
      { id: iteration, scenario_id: scenario, version: 2, status: "committed", evaluation_semantics: "v3", trigger_formula: { constant: true } },
      { id: liveIteration, scenario_id: scenario, version: 1, status: "live", evaluation_semantics: "v2", trigger_formula: { constant: true } },
    ] };
    else if (path.endsWith("/preparation")) json = { preparation: { scenario_id: scenario, iteration_id: iteration, preparation_required: false, preparation_started: false, preparation_finished: true, pending_items: 0 } };
    else if (path.endsWith("/rules")) json = { rules: [] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: [] };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit?iterationId=${iteration}`);
  await expect(page.getByText("Evaluation semantics v3").first()).toBeVisible();
  await page.getByRole("button", { name: "Publish", exact: true }).click();
  const warning = page.getByRole("note", { name: "Evaluation semantics change" });
  await expect(warning).toContainText("This version evaluates rules under v3; the live version uses v2.");
  // No test run compares this version with live yet (the mock lists none): point to the test runs page.
  await expect(warning).toContainText("No test run compares this version with the live one yet");
  await expect(warning.getByRole("link", { name: "start a test run" })).toHaveAttribute("href", `/detection/${scenario}/tests`);
  await expect(page.getByRole("button", { name: "Publish", exact: true }).last()).toBeEnabled();
});

test("no semantics warning when the live version already uses v3", async ({ page }) => {
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/decisions/**", route => {
    const path = new URL(route.request().url()).pathname;
    let json: unknown = {};
    if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: liveIteration } };
    else if (path.endsWith("/iterations")) json = { iterations: [
      { id: iteration, scenario_id: scenario, version: 2, status: "committed", evaluation_semantics: "v3", trigger_formula: { constant: true } },
      { id: liveIteration, scenario_id: scenario, version: 1, status: "live", evaluation_semantics: "v3", trigger_formula: { constant: true } },
    ] };
    else if (path.endsWith("/preparation")) json = { preparation: { scenario_id: scenario, iteration_id: iteration, preparation_required: false, preparation_started: false, preparation_finished: true, pending_items: 0 } };
    else if (path.endsWith("/rules")) json = { rules: [] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: [] };
    else if (path.endsWith("/editor-identifiers")) json = { payload_accessors: [], database_accessors: [], derived_accessors: [] };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit?iterationId=${iteration}`);
  await page.getByRole("button", { name: "Publish", exact: true }).click();
  await expect(page.getByRole("button", { name: "Publish", exact: true }).last()).toBeEnabled();
  await expect(page.getByRole("note", { name: "Evaluation semantics change" })).toHaveCount(0);
});
