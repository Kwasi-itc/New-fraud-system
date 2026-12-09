import { expect, test, type Page } from "@playwright/test";
import { catalogue } from "./rule-catalogue-fixture";

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";
const iteration = "99999999-9999-4999-8999-999999999999";
const rule = "77777777-7777-4777-8777-777777777777";
const payload = (field: string) => ({ name: "Payload", children: [{ constant: field }] });
const operators = ["eq", "neq", "gt", "gte", "lt", "lte", "in", "IsNotInList", "IsEmpty", "IsNotEmpty"];
const newFunctions = ["risk_signal_score", "has_risk_signal", "matches_pattern", "IPASN", "IPASOrg"];

type Options = { formula?: unknown; functions?: string[]; validationErrors?: string[] };

async function openRule(page: Page, options: Options = {}) {
  const saved: unknown[] = [];
  const functions = options.functions ?? [...operators, ...newFunctions];
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route("**/api/decisions/**", route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    let json: unknown = {};
    if (request.method() === "PUT" && path.endsWith(`/rules/${rule}`)) {
      const body = request.postDataJSON();
      saved.push(body.formula);
      json = { rule: { id: rule, iteration_id: iteration, ...body } };
    } else if (path.endsWith(`/scenarios/${scenario}`)) json = { scenario: { id: scenario, tenant_id: tenant, name: "Payments", trigger_object_type: "transactions", live_iteration_id: null } };
    else if (path.endsWith("/iterations")) json = { iterations: [{ id: iteration, scenario_id: scenario, version: 1, status: "draft", trigger_formula: { constant: true } }] };
    else if (path.endsWith("/rules")) json = { rules: [{ id: rule, iteration_id: iteration, name: "Carried risk", description: "", stable_rule_id: "carried-risk", rule_group: "", display_order: 1, formula: options.formula ?? { constant: true }, score_modifier: 10 }] };
    else if (path.endsWith("/rule-functions")) json = { rule_functions: catalogue(functions) };
    else if (path.endsWith("/editor-identifiers")) json = {
      payload_accessors: [payload("ip_address"), payload("user_agent")],
      database_accessors: [],
      derived_accessors: [{ name: "IPCountry", children: [payload("ip_address")] }],
    };
    else if (path.endsWith("/validate")) json = { validation: options.validationErrors
      ? { valid: false, trigger_errors: [], errors: [], rule_results: [{ rule_id: rule, name: "Carried risk", valid: false, errors: options.validationErrors }] }
      : { valid: true, trigger_errors: [], errors: [], rule_results: [] } };
    else if (path.endsWith("/custom-lists")) json = { custom_lists: [] };
    else if (path.endsWith("/rule-groups")) json = { rule_groups: [] };
    return route.fulfill({ json });
  });
  await page.goto(`/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`);
  await expect(page.getByText("Settings", { exact: true })).toBeVisible();
  return saved;
}

async function openPlatformFunctions(page: Page) {
  await page.getByRole("button", { name: /Select an operand|matches|Risk signal|has risk signal/ }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await page.getByRole("button", { name: /^Date and platform/ }).click();
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("has_risk_signal is configured with validated constants and saved as a boolean condition", async ({ page }) => {
  const saved = await openRule(page);
  await openPlatformFunctions(page);
  await page.getByRole("button", { name: /^Has risk signal/ }).click();
  const dialog = page.getByRole("dialog", { name: "Has risk signal" });
  await dialog.getByRole("button", { name: "Select a field..." }).click();
  await dialog.getByRole("button", { name: /^Fields/ }).click();
  await dialog.getByRole("button", { name: /^From transactions/ }).click();
  await dialog.getByRole("button", { name: /^ip_address/ }).click();
  await dialog.getByLabel("Subject type").fill("IP");
  await expect(dialog.getByRole("alert")).toContainText("Subject type must start with a lowercase letter");
  await expect(dialog.getByRole("alert")).toContainText("Enter a signal name.");
  await dialog.getByLabel("Signal name").fill("Bad Name");
  await expect(dialog.getByRole("alert")).toContainText("Signal name must start with a lowercase letter or digit");
  await expect(dialog.getByRole("alert")).toContainText("^[a-z0-9][a-z0-9_.:-]{0,99}$");
  await expect(dialog.getByRole("button", { name: "Save function" })).toBeDisabled();
  await dialog.getByLabel("Subject type").fill("ip");
  await dialog.getByLabel("Signal name").fill("reconnaissance");
  await expect(dialog.getByRole("alert")).toHaveCount(0);
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.getByText("ip ip_address has risk signal reconnaissance")).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual({
    function: "eq",
    children: [
      { function: "has_risk_signal", named_children: { subject_type: { constant: "ip" }, value: { function: "Payload", children: [{ constant: "ip_address" }] }, signal: { constant: "reconnaissance" } } },
      { constant: true },
    ],
  });
});

test("risk_signal_score is a number operand", async ({ page }) => {
  const saved = await openRule(page);
  await openPlatformFunctions(page);
  await page.getByRole("button", { name: /^Risk signal score/ }).click();
  const dialog = page.getByRole("dialog", { name: "Risk signal score" });
  await expect(dialog.getByLabel("Signal name")).toHaveCount(0);
  await dialog.getByRole("button", { name: "Select a field..." }).click();
  await dialog.getByRole("button", { name: /^Fields/ }).click();
  await dialog.getByRole("button", { name: /^From transactions/ }).click();
  await dialog.getByRole("button", { name: /^ip_address/ }).click();
  await dialog.getByRole("button", { name: "Save function" }).click();
  await page.getByRole("button", { name: "...", exact: true }).click();
  await page.getByRole("button", { name: ">=", exact: true }).click();
  await page.getByRole("button", { name: "Select an operand..." }).click();
  await page.getByPlaceholder("Select or create an operand").fill("50");
  await page.getByRole("button", { name: /^50 Number/ }).click();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual({
    function: "gte",
    children: [
      { function: "risk_signal_score", named_children: { subject_type: { constant: "ip" }, value: { function: "Payload", children: [{ constant: "ip_address" }] } } },
      { constant: 50 },
    ],
  });
});

test("matches_pattern can be edited and backend pattern errors are shown in the validation panel", async ({ page }) => {
  const formula = { function: "eq", children: [{ function: "matches_pattern", children: [payload("user_agent"), { constant: "(" }] }, { constant: true }] };
  const saved = await openRule(page, { formula, validationErrors: ["matches_pattern: invalid pattern: error parsing regexp: missing closing ): `(`"] });
  await expect(page.getByText("Rule: matches_pattern: invalid pattern: error parsing regexp: missing closing ): `(`")).toBeVisible();
  await expect(page.getByText("user_agent matches /(/")).toBeVisible();
  await openPlatformFunctions(page);
  await page.getByRole("button", { name: /^Edit matches pattern/ }).click();
  const dialog = page.getByRole("dialog", { name: "Matches pattern" });
  await expect(dialog.getByLabel("Pattern")).toHaveValue("(");
  await dialog.getByLabel("Pattern").fill("x".repeat(513));
  await expect(dialog.getByRole("alert")).toHaveText("Pattern must be at most 512 bytes.");
  await dialog.getByLabel("Pattern").fill("(?i)^curl/");
  await dialog.getByRole("button", { name: "Save function" }).click();
  await expect(page.getByText("user_agent matches /(?i)^curl//")).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toEqual({ function: "eq", children: [{ function: "matches_pattern", children: [{ function: "Payload", children: [{ constant: "user_agent" }] }, { constant: "(?i)^curl/" }] }, { constant: true }] });
});

test("network-owner accessors are offered on IP fields only when the catalogue lists them", async ({ page }) => {
  await openRule(page);
  await page.getByRole("button", { name: "Select an operand..." }).first().click();
  await page.getByRole("button", { name: /^Fields/ }).click();
  await page.getByRole("button", { name: /^IP network owner/ }).click();
  await expect(page.getByRole("button", { name: /\(ip_address\)\.as_org/ })).toBeVisible();
  await page.getByRole("button", { name: /\(ip_address\)\.asn/ }).click();
  await expect(page.getByText("IP network owner · Autonomous system number")).toBeVisible();
  await expect(page.getByText("IP geolocation by")).toBeVisible();
});

test("functions missing from the catalogue are not offered", async ({ page }) => {
  await openRule(page, { functions: operators });
  await page.getByRole("button", { name: "Select an operand..." }).first().click();
  await page.getByRole("button", { name: /^Fields/ }).click();
  await expect(page.getByRole("button", { name: /^IP geolocation/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^IP network owner/ })).toHaveCount(0);
  await page.getByRole("button", { name: "Fields" }).first().click();
  await page.getByRole("button", { name: /^Functions/ }).click();
  await page.getByRole("button", { name: /^Date and platform/ }).click();
  await expect(page.getByRole("button", { name: /^Adjust time/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Risk signal score|^Has risk signal|^Matches pattern/ })).toHaveCount(0);
});
