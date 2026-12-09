import { expect, test, type Locator, type Page } from "@playwright/test";
import { catalogue, allFeatures } from "./rule-catalogue-fixture";
import { catalogueFromList } from "../../src/lib/rule-catalogue";
import { compileSubjectExpression, parseSubjectExpression, subjectExpressionErrors, subjectFunctions } from "../../src/lib/subject-expression";
import type { RuleFunction } from "../../src/lib/decision-engine-api";

// Risk-signal subjects computed by an expression (SetRiskSignalActionConfig.subject_expression),
// against the workflow-authoring fixture, which mirrors the engine's validation.
const scenario = "88888888-8888-4888-8888-888888888888";
const url = `/api/workflows/scenarios/${scenario}`;
const headers = { Origin: "http://127.0.0.1:3100" };
const functions = catalogue(["lower", "upper", "IPCountryCode", "IPASOrg", "StringConcat", "eq"]);
const lib = catalogueFromList(functions as unknown as RuleFunction[]);
const payload = (field: string) => ({ function: "Payload", children: [{ constant: field }] });

test("expressions the editor can hold round-trip exactly; others are left to the expression's owner", () => {
  for (const ast of [payload("api_key_id"), { function: "lower", children: [payload("api_key_id")] }, { function: "upper", children: [{ function: "IPCountryCode", children: [payload("ip_address")] }] }]) {
    const parsed = parseSubjectExpression(ast, lib);
    expect(parsed, JSON.stringify(ast)).not.toBeNull();
    expect(compileSubjectExpression(parsed!)).toEqual(ast);
  }
  for (const ast of [
    { function: "StringConcat", children: [payload("a"), payload("b")], named_children: { with_separator: { constant: true } } },
    { function: "lower", children: [payload("a"), payload("b")] },
    { function: "Payload", children: [{ constant: "a", extra: 1 }] },
    { function: "unknown_fn", children: [payload("a")] },
    { function: "eq", children: [payload("a"), { constant: "x" }] },
  ]) expect(parseSubjectExpression(ast, lib), JSON.stringify(ast)).toBeNull();
  // Only text functions with positional inputs are offered, gated by tenant features.
  expect(subjectFunctions(lib, allFeatures).map(fn => fn.name)).toEqual(["IPASOrg", "IPCountryCode", "lower", "upper"]);
  expect(subjectFunctions(lib, { ...allFeatures, geoip: false }).map(fn => fn.name)).toEqual(["IPASOrg", "lower", "upper"]);
  const fields = new Set(["api_key_id", "ip_address"]);
  expect(subjectExpressionErrors({ kind: "empty" }, fields)).toEqual(["Choose what the subject expression computes."]);
  expect(subjectExpressionErrors({ kind: "function", name: "lower", args: [{ kind: "empty" }] }, fields)).toEqual(["Fill every input of the subject expression."]);
  expect(subjectExpressionErrors({ kind: "function", name: "lower", args: [{ kind: "constant", value: "X" }] }, fields)[0]).toContain("must read a field of the trigger record");
  expect(subjectExpressionErrors({ kind: "field", field: "amount" }, fields)[0]).toContain("“amount” is not a text or IP address field");
  expect(subjectExpressionErrors({ kind: "field", field: "api_key_id" }, fields)).toEqual([]);
});

async function setup(page: Page) {
  await page.route("**/rule-functions*", route => route.fulfill({ json: { rule_functions: functions } }));
  await page.route("**/api/decisions/tenants/*/scenarios/*", route => route.fulfill({ json: { scenario: { id: scenario, name: "Payment checks", trigger_object_type: "transactions" } } }));
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: { t1: { name: "transactions", fields: {
    f1: { name: "ip_address", data_type: "ip_address", archived: false },
    f2: { name: "api_key_id", data_type: "string", archived: false },
  } } } } } }));
  page.on("dialog", dialog => dialog.accept());
}

async function pick(slot: Locator, search: string, option: string | RegExp) {
  await slot.getByRole("button").first().click();
  await slot.getByPlaceholder("Search fields and functions, or type a value").fill(search);
  await slot.getByRole("button", { name: option }).first().click();
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("an author builds a subject expression, saves it, and edits the saved expression again", async ({ page }) => {
  await setup(page);
  await page.goto(`/detection/${scenario}/workflow`);
  await page.getByRole("button", { name: "Create rule" }).click();
  const editor = page.getByRole("form", { name: "Workflow rule New Rule" });
  await editor.getByLabel("Rule name", { exact: true }).fill("Flag keys");
  await editor.getByRole("button", { name: "Choose action" }).click();
  await editor.getByRole("button", { name: /^Set risk signals/ }).click();
  await editor.getByRole("button", { name: "Add Condition" }).click();
  await editor.getByRole("button", { name: "Outcome is in", exact: false }).click();
  await editor.getByLabel("Decline", { exact: true }).check();
  const signal = editor.getByRole("region", { name: "Risk signal 1" });
  await signal.getByLabel("Subject type").fill("api_key");
  await signal.getByLabel("Signal name").fill("declined_key");
  await signal.getByLabel("Subject field").selectOption("api_key_id");

  // Switching to an expression starts from the chosen field.
  await signal.getByRole("radio", { name: "Expression" }).check();
  await expect(signal.getByLabel("Subject expression reads as")).toHaveText("api_key_id");
  await pick(signal.getByRole("group", { name: "Subject expression", exact: true }), "lower", /^lower/);
  await expect(signal.getByLabel("Subject expression reads as")).toHaveText("lower(…)");
  await expect(signal.getByRole("alert")).toContainText("Fill every input of the subject expression.");
  await expect(editor.getByRole("button", { name: "Save", exact: true })).toBeDisabled();
  await pick(signal.getByRole("group", { name: "Subject expression › lower input 1" }), "api_key", /^api_key_id/);
  await expect(signal.getByLabel("Subject expression reads as")).toHaveText("lower(api_key_id)");
  await expect(signal.getByRole("alert")).toHaveCount(0);
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  let [stored] = (await (await page.request.get(url)).json()).rules;
  expect(stored.risk_signals[0]).toEqual({ id: stored.risk_signals[0].id, subject_type: "api_key", subject_expression: { function: "lower", children: [payload("api_key_id")] }, signal: "declined_key", weight: 10, ttl_seconds: 86400 });

  // The saved expression reloads into the editor and can be changed.
  await page.reload();
  const saved = page.getByRole("form").nth(0).getByRole("region", { name: "Risk signal 1" });
  await expect(saved.getByRole("radio", { name: "Expression" })).toBeChecked();
  await expect(saved.getByLabel("Subject expression reads as")).toHaveText("lower(api_key_id)");
  await pick(saved.getByRole("group", { name: "Subject expression", exact: true }), "upper", /^upper/);
  await pick(saved.getByRole("group", { name: "Subject expression › upper input 1" }), "IPCountry", /^IPCountryCode/);
  await pick(saved.getByRole("group", { name: "Subject expression › upper input 1 › IPCountryCode ip" }), "ip_", /^ip_address/);
  await expect(saved.getByLabel("Subject expression reads as")).toHaveText("upper(IPCountryCode(ip_address))");
  await page.getByRole("form").nth(0).getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  [stored] = (await (await page.request.get(url)).json()).rules;
  expect(stored.risk_signals[0].subject_expression).toEqual({ function: "upper", children: [{ function: "IPCountryCode", children: [payload("ip_address")] }] });
  expect(stored.risk_signals[0]).not.toHaveProperty("subject_field");
});

test("an expression the editor cannot hold is shown read-only and saved unchanged", async ({ page }) => {
  await setup(page);
  const opaque = { function: "StringConcat", children: [payload("api_key_id"), payload("ip_address")], named_children: { with_separator: { constant: true } } };
  const rule = { id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", name: "Composite subject", enabled: false, outcomes: ["decline"], action_type: "set_risk_signal", inbox_id: "", title: "", tag_ids: [], updated_at: null,
    risk_signals: [{ id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", subject_type: "pair", subject_expression: opaque, signal: "declined_pair", weight: 5, ttl_seconds: 3600 }] };
  expect((await page.request.put(`${url}/rules/${rule.id}`, { headers, data: rule })).status()).toBe(200);
  await page.goto(`/detection/${scenario}/workflow`);
  const editor = page.getByRole("form").nth(0);
  const signal = editor.getByRole("region", { name: "Risk signal 1" });
  await expect(signal.getByText("It is kept unchanged when you save")).toBeVisible();
  await signal.getByLabel("Weight", { exact: true }).fill("7");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  const [stored] = (await (await page.request.get(url)).json()).rules;
  expect(stored.risk_signals[0]).toMatchObject({ subject_expression: opaque, weight: 7 });
});
