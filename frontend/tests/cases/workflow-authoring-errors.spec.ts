import { expect, test, type Page } from "@playwright/test";
import { describeWorkflowError } from "../../src/lib/workflow-errors";

// Workflow-authoring errors {error, code, details} and the body cap, against the
// fixture in service-fixture.mjs, which mirrors the decision engine's codes.
const scenario = "88888888-8888-4888-8888-888888888888";
const url = `/api/workflows/scenarios/${scenario}`;
const headers = { Origin: "http://127.0.0.1:3100" };
const ruleId = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const baseRule = { id: ruleId, name: "Do nothing on approve", enabled: false, outcomes: [], condition: { kind: "always" }, action_type: "do_nothing", inbox_id: "", title: "", tag_ids: [], updated_at: null };

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

async function forceError(page: Page, status: number, code: string, details: Record<string, unknown>) {
  const query = new URLSearchParams({ status: String(status), code, details: JSON.stringify(details) });
  expect((await page.request.get(`http://127.0.0.1:3199/fixture/workflow-error?${query}`)).status()).toBe(204);
}

async function openSavedRule(page: Page) {
  const saved = await (await page.request.put(`${url}/rules/${ruleId}`, { headers, data: baseRule })).json();
  await page.goto(`/detection/${scenario}/workflow`);
  const editor = page.getByRole("form").nth(0);
  await expect(editor.getByLabel("Rule name", { exact: true })).toHaveValue(baseRule.name);
  page.on("dialog", dialog => dialog.accept());
  return { saved, editor };
}

test("each code reads as a precise message", () => {
  expect(describeWorkflowError(409, "workflow_trigger_changed", { expected_trigger_object_type: "transactions", current_trigger_object_type: "accounts" }, "x")).toContain("from transactions to accounts");
  expect(describeWorkflowError(409, "workflow_rule_limit_reached", { limit: 500 }, "x")).toContain("maximum of 500 workflow rules");
  expect(describeWorkflowError(413, "workflow_body_too_large", { limit_bytes: 327680 }, "x")).toContain("327,680 bytes (320 KiB)");
  expect(describeWorkflowError(409, "workflow_risk_signal_id_in_use", { risk_signal_ids: ["cccccccc-cccc-4ccc-8ccc-cccccccccccc"] }, "x")).toContain("cccccccc-cccc-4ccc-8ccc-cccccccccccc");
  expect(describeWorkflowError(409, "workflow_legacy_workflows_active", { scenario_id: scenario }, "x")).toContain("legacy workflows");
  expect(describeWorkflowError(409, "workflow_rule_version_stale", { rule_id: ruleId, current_updated_at: "2026-12-01T10:00:00Z" }, "x")).toContain("changed by someone else");
  // Unknown codes keep the server's message; an unknown 409 keeps the general explanation.
  expect(describeWorkflowError(400, "workflow_rule_invalid", {}, "subject expression must be a string")).toBe("subject expression must be a string");
  expect(describeWorkflowError(409, "", {}, "Conflict")).toContain("another user may have saved a newer version");
});

test("the proxy accepts bodies up to the engine's 327,680-byte cap and refuses larger ones in the engine's shape", async ({ page }) => {
  await page.goto(`/detection/${scenario}/workflow`);
  // Between the old 16,384-byte proxy cap and the engine's cap: forwarded and saved.
  const medium = { ...baseRule, name: "n".repeat(40_000) };
  const accepted = await page.request.put(`${url}/rules/${ruleId}`, { headers, data: medium });
  expect(accepted.status()).toBe(200);
  const sizes = (await (await page.request.get("http://127.0.0.1:3199/fixture/workflow-body-sizes")).json()).sizes as number[];
  expect(sizes.at(-1)).toBeGreaterThan(16_384);
  expect(sizes.at(-1)).toBeLessThan(327_680);
  // Exactly at the cap is still forwarded (the fixture then decides).
  const filler = 327_680 - Buffer.byteLength(JSON.stringify({ ...baseRule, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", name: "" }));
  const atCap = await page.request.put(`${url}/rules/bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb`, { headers, data: JSON.stringify({ ...baseRule, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", name: "m".repeat(filler) }) });
  expect(atCap.status()).toBe(200);
  // One byte over: refused by the proxy before it reaches the engine.
  const before = (await (await page.request.get("http://127.0.0.1:3199/fixture/workflow-body-sizes")).json()).sizes.length;
  const over = await page.request.put(`${url}/rules/${ruleId}`, { headers, data: JSON.stringify({ ...baseRule, name: "o".repeat(filler + 1) }) });
  expect(over.status()).toBe(413);
  expect(await over.json()).toMatchObject({ code: "workflow_body_too_large", details: { limit_bytes: 327680 } });
  expect((await (await page.request.get("http://127.0.0.1:3199/fixture/workflow-body-sizes")).json()).sizes.length).toBe(before);
});

test("a stale version offers to load the saved version and shows when it was saved", async ({ page }) => {
  const { saved, editor } = await openSavedRule(page);
  const other = await (await page.request.put(`${url}/rules/${ruleId}`, { headers, data: { ...saved, name: "Edited elsewhere" } })).json();
  await editor.getByLabel("Rule name", { exact: true }).fill("My edit");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  const alert = page.getByRole("alert").filter({ hasText: "changed by someone else" });
  await expect(alert).toContainText("saved version from");
  await alert.getByRole("button", { name: `Discard my edit and load the saved version (${other.updated_at})` }).click();
  await expect(page.getByRole("form").nth(0).getByLabel("Rule name", { exact: true })).toHaveValue("Edited elsewhere");
  await expect(page.getByRole("status")).toContainText("Loaded the saved version");
});

test("trigger change, legacy workflows, rule limit and body size are explained with their details", async ({ page }) => {
  const { editor } = await openSavedRule(page);
  const save = async (name: string) => { await editor.getByLabel("Rule name", { exact: true }).fill(name); await editor.getByRole("button", { name: "Save", exact: true }).click(); };

  await forceError(page, 409, "workflow_trigger_changed", { expected_trigger_object_type: "transactions", current_trigger_object_type: "accounts" });
  await save("Edit one");
  const trigger = page.getByRole("alert").filter({ hasText: "trigger object changed" });
  await expect(trigger).toContainText("from transactions to accounts");
  await expect(trigger.getByRole("button", { name: "Discard my edit and reload the saved rule" })).toBeVisible();

  await forceError(page, 409, "workflow_legacy_workflows_active", { scenario_id: scenario });
  await save("Edit two");
  await expect(page.getByRole("alert").filter({ hasText: "still has active legacy workflows" })).toBeVisible();

  await forceError(page, 409, "workflow_rule_limit_reached", { limit: 500 });
  await save("Edit three");
  await expect(page.getByRole("alert").filter({ hasText: "maximum of 500 workflow rules" })).toBeVisible();

  await forceError(page, 413, "workflow_body_too_large", { limit_bytes: 327680 });
  await save("Edit four");
  await expect(page.getByRole("alert").filter({ hasText: "limited to 327,680 bytes (320 KiB)" })).toBeVisible();
});

test("a reused rule ID can be replaced with a fresh one and saved", async ({ page }) => {
  await page.goto(`/detection/${scenario}/workflow`);
  page.on("dialog", dialog => dialog.accept());
  await page.getByRole("button", { name: "Create rule" }).click();
  const editor = page.getByRole("form").nth(0);
  await editor.getByLabel("Rule name", { exact: true }).fill("Fresh rule");
  await editor.getByRole("button", { name: "Add Condition" }).click();
  await editor.getByRole("button", { name: "Outcome is in", exact: false }).click();
  await editor.getByLabel("Review", { exact: true }).check();
  await forceError(page, 409, "workflow_rule_id_in_use", { rule_id: "" });
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  const alert = page.getByRole("alert").filter({ hasText: "ID is already used" });
  await alert.getByRole("button", { name: "Use a new rule ID" }).click();
  await expect(page.getByRole("status")).toContainText("new IDs");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  const { rules } = await (await page.request.get(url)).json();
  expect(rules.map((rule: { name: string }) => rule.name)).toEqual(["Fresh rule"]);
});
