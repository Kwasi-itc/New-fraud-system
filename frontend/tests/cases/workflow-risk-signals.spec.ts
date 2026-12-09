import { expect, test, type Page } from "@playwright/test";

// Risk signals in the workflow editor, against the workflow-authoring fixture
// (tests/cases/service-fixture.mjs), which mirrors the decision engine's
// set_risk_signal contract: placement, kind-change and id rules, 409 and 503.
const scenario = "88888888-8888-4888-8888-888888888888";
const url = `/api/workflows/scenarios/${scenario}`;
const inbox = "22222222-2222-4222-8222-222222222222";
const headers = { Origin: "http://127.0.0.1:3100" };
const lowerUuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

async function mockTriggerModel(page: Page) {
  await page.route("**/api/decisions/tenants/*/scenarios/*", route => route.fulfill({ json: { scenario: { id: scenario, name: "Payment checks", trigger_object_type: "transactions" } } }));
  await page.route("**/api/data-model/**", route => route.fulfill({ json: { data_model: { tables: { t1: { name: "transactions", fields: {
    f1: { name: "ip_address", data_type: "ip_address", archived: false },
    f2: { name: "api_key_id", data_type: "string", archived: false },
    f3: { name: "amount", data_type: "float", archived: false },
    f4: { name: "legacy_key", data_type: "string", archived: true },
  } } } } } }));
}

test.beforeEach(async ({ context, page, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
  await mockTriggerModel(page);
  page.on("dialog", dialog => dialog.accept());
});

test("set_risk_signal rules are created before existing rules, edited with stable ids and deleted", async ({ page }) => {
  const existing = { id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", name: "Existing exception", enabled: true, outcomes: [], condition: { kind: "always" }, action_type: "do_nothing", inbox_id: "", title: "", tag_ids: [], updated_at: null };
  expect((await page.request.put(`${url}/rules/${existing.id}`, { headers, data: existing })).status()).toBe(200);
  await page.goto(`/detection/${scenario}/workflow`);
  await expect(page.getByRole("form")).toHaveCount(1);

  await page.getByRole("button", { name: "Create rule" }).click();
  const editor = page.getByRole("form", { name: "Workflow rule New Rule" });
  await editor.getByLabel("Rule name", { exact: true }).fill("Flag declined IPs");
  await editor.getByRole("button", { name: "Choose action" }).click();
  await editor.getByRole("button", { name: /^Set risk signals/ }).click();
  await expect(editor.getByLabel("Destination inbox")).toHaveCount(0);
  await expect(editor.getByLabel("Continue to later rules after setting signals")).toBeChecked();
  await editor.getByRole("button", { name: "Add Condition" }).click();
  await editor.getByRole("button", { name: "Outcome is in", exact: false }).click();
  await editor.getByLabel("Decline", { exact: true }).check();

  const signal = editor.getByRole("region", { name: "Risk signal 1" });
  // Only active text and IP fields of the trigger object can be subjects.
  await expect(signal.getByLabel("Subject field").locator("option")).toHaveText(["Select a trigger field", "api_key_id · text", "ip_address · IP address"]);
  await expect(signal.getByRole("alert")).toContainText("Select the trigger field");
  await expect(editor.getByRole("button", { name: "Save", exact: true })).toBeDisabled();
  await signal.getByLabel("Subject field").selectOption("ip_address");
  await signal.getByLabel("Signal name").fill("declined_payment");
  await signal.getByLabel("Weight", { exact: true }).fill("0");
  await expect(signal.getByRole("alert")).toContainText("Weight must be a non-zero whole number");
  await signal.getByLabel("Weight", { exact: true }).fill("25");
  await signal.getByLabel("Lifetime unit").selectOption("hours");
  await signal.getByLabel("Lifetime", { exact: true }).fill("2161");
  await expect(signal.getByRole("alert")).toContainText("between 1 minute and 90 days");
  await signal.getByLabel("Lifetime", { exact: true }).fill("48");
  await expect(signal.getByRole("alert")).toHaveCount(0);
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");

  let saved = (await (await page.request.get(url)).json()).rules;
  expect(saved.map((rule: { name: string }) => rule.name)).toEqual(["Flag declined IPs", "Existing exception"]);
  const created = saved[0];
  expect(created).toMatchObject({ action_type: "set_risk_signal", inbox_id: "", title: "", tag_ids: [], continue_evaluation: true });
  expect(created.risk_signals).toHaveLength(1);
  expect(created.risk_signals[0]).toEqual({ id: created.risk_signals[0].id, subject_type: "ip", subject_field: "ip_address", signal: "declined_payment", weight: 25, ttl_seconds: 172800 });
  expect(created.risk_signals[0].id).toMatch(lowerUuid);
  const signalId = created.risk_signals[0].id;

  // The returned order is shown as is: the continuing signal rule runs first and lets later rules run.
  await page.reload();
  await expect(page.getByRole("form").nth(0).getByLabel("Rule name", { exact: true })).toHaveValue("Flag declined IPs");
  await expect(page.getByText("Then also", { exact: true })).toBeVisible();

  // A saved signal rule cannot change family.
  const savedEditor = page.getByRole("form").nth(0);
  await savedEditor.getByRole("button", { name: "Choose action" }).click();
  const menu = savedEditor.getByRole("group", { name: "Case actions" });
  await expect(menu.getByRole("button")).toHaveCount(1);
  await expect(menu).toContainText("cannot become a case or Do nothing rule. Delete it and create a new rule instead.");
  await savedEditor.getByRole("button", { name: "Choose action" }).click();

  await savedEditor.getByRole("region", { name: "Risk signal 1" }).getByLabel("Weight", { exact: true }).fill("-5");
  await savedEditor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  saved = (await (await page.request.get(url)).json()).rules;
  expect(saved[0].risk_signals).toEqual([{ id: signalId, subject_type: "ip", subject_field: "ip_address", signal: "declined_payment", weight: -5, ttl_seconds: 172800 }]);

  await page.getByRole("form").nth(0).getByRole("button", { name: "Delete", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Rule deleted");
  saved = (await (await page.request.get(url)).json()).rules;
  expect(saved.map((rule: { name: string }) => rule.name)).toEqual(["Existing exception"]);
});

test("case rules carry risk signals; stale versions (409) and an unavailable data model (503) are explained", async ({ page, request }) => {
  await page.goto(`/detection/${scenario}/workflow`);
  await page.getByRole("button", { name: "Create rule" }).click();
  const editor = page.getByRole("form", { name: "Workflow rule New Rule" });
  await editor.getByLabel("Rule name", { exact: true }).fill("Review and flag key");
  await editor.getByRole("button", { name: "Choose action" }).click();
  await editor.getByRole("button", { name: "Create case", exact: false }).click();
  await editor.getByLabel("Case title", { exact: true }).fill("Review payment");
  await editor.getByLabel("Destination inbox").selectOption(inbox);
  await editor.getByRole("button", { name: "Add Condition" }).click();
  await editor.getByRole("button", { name: "Outcome is in", exact: false }).click();
  await editor.getByLabel("Review", { exact: true }).check();
  await expect(editor.getByRole("region", { name: /^Risk signal/ })).toHaveCount(0);
  await editor.getByRole("button", { name: "Add signal", exact: true }).click();
  const signal = editor.getByRole("region", { name: "Risk signal 1" });
  await signal.getByLabel("Subject type").fill("api_key");
  await signal.getByLabel("Subject field").selectOption("api_key_id");
  await signal.getByLabel("Signal name").fill("manual_review");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");

  const [stored] = (await (await page.request.get(url)).json()).rules;
  expect(stored).toMatchObject({ action_type: "create_case", inbox_id: inbox, continue_evaluation: false });
  expect(stored.risk_signals).toEqual([{ id: stored.risk_signals[0].id, subject_type: "api_key", subject_field: "api_key_id", signal: "manual_review", weight: 10, ttl_seconds: 86400 }]);

  // A saved case rule can switch between case kinds but not to set_risk_signal.
  await page.reload();
  const savedEditor = page.getByRole("form").nth(0);
  await savedEditor.getByRole("button", { name: "Choose action" }).click();
  await expect(savedEditor.getByRole("button", { name: /^Set risk signals/ })).toHaveCount(0);
  await expect(savedEditor.getByRole("group", { name: "Case actions" })).toContainText("cannot become a risk-signal rule");
  await savedEditor.getByRole("button", { name: "Choose action" }).click();

  // Another user saves first: the stale version is rejected and explained.
  expect((await page.request.put(`${url}/rules/${stored.id}`, { headers, data: { ...stored, name: "Concurrent edit" } })).status()).toBe(200);
  await savedEditor.getByRole("region", { name: "Risk signal 1" }).getByLabel("Weight", { exact: true }).fill("40");
  await savedEditor.getByRole("button", { name: "Save", exact: true }).click();
  const conflict = page.getByRole("alert").filter({ hasText: "changed by someone else" });
  const [current] = (await (await page.request.get(url)).json()).rules;
  // workflow_rule_version_stale names the stored version and offers to load it.
  await expect(conflict).toContainText("Your edit was not saved.");
  await expect(conflict.getByRole("button", { name: `Discard my edit and load the saved version (${current.updated_at})` })).toBeVisible();
  // The draft is kept while the saved list refreshes underneath it.
  await expect(savedEditor.getByRole("region", { name: "Risk signal 1" }).getByLabel("Weight", { exact: true })).toHaveValue("40");

  // Discard the draft, then fail validation of the subject because the model cannot be read.
  await savedEditor.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(savedEditor.getByLabel("Rule name", { exact: true })).toHaveValue("Concurrent edit");
  await request.get("http://127.0.0.1:3199/fixture/workflow-model-unavailable");
  await savedEditor.getByRole("region", { name: "Risk signal 1" }).getByLabel("Weight", { exact: true }).fill("30");
  await savedEditor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("alert").filter({ hasText: "data model could not be read" })).toBeVisible();
  const [unchanged] = (await (await page.request.get(url)).json()).rules;
  expect(unchanged.risk_signals[0].weight).toBe(10);
});

test("removing all signals from a case rule clears them; a reused signal id is a conflict", async ({ page }) => {
  const caseRule = { id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", name: "Case with signal", enabled: false, outcomes: ["review"], action_type: "create_case", inbox_id: inbox, title: "Review", tag_ids: [], risk_signals: [{ id: "cccccccc-cccc-4ccc-8ccc-cccccccccccc", subject_type: "ip", subject_field: "ip_address", signal: "seen", weight: 5, ttl_seconds: 3600 }], updated_at: null };
  expect((await page.request.put(`${url}/rules/${caseRule.id}`, { headers, data: caseRule })).status()).toBe(200);
  // A second rule reusing the same signal id is refused by the service.
  const reuse = { ...caseRule, id: "dddddddd-dddd-4ddd-8ddd-dddddddddddd", name: "Reuse" };
  expect((await page.request.put(`${url}/rules/${reuse.id}`, { headers, data: reuse })).status()).toBe(409);

  await page.goto(`/detection/${scenario}/workflow`);
  const editor = page.getByRole("form").nth(0);
  const signal = editor.getByRole("region", { name: "Risk signal 1" });
  await expect(signal.getByLabel("Lifetime", { exact: true })).toHaveValue("1");
  await expect(signal.getByLabel("Lifetime unit")).toHaveValue("hours");
  await editor.getByRole("button", { name: "Remove risk signal 1" }).click();
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  const [stored] = (await (await page.request.get(url)).json()).rules;
  expect(stored.risk_signals).toEqual([]);
});
