import { expect, test } from "@playwright/test";

// Condition-tree null_semantics in the workflow and screening condition editors,
// against fixtures that mirror the engine's defaults: a new condition saved
// without the field is three_valued; an update that omits it keeps the stored value.

const scenario = "88888888-8888-4888-8888-888888888888";
const workflowUrl = `/api/workflows/scenarios/${scenario}`;
const headers = { Origin: "http://127.0.0.1:3100" };
const ruleId = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const legacyCondition = { kind: "all", children: [{ kind: "payload", field: "channel", operator: "neq", value: "web" }], null_semantics: "two_valued" };
const legacyRule = { id: ruleId, name: "Not web", enabled: false, outcomes: [], condition: legacyCondition, action_type: "do_nothing", inbox_id: "", title: "", tag_ids: [], updated_at: null };

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("a two-valued workflow condition is shown as such and switches to three-valued only by explicit opt-in", async ({ page }) => {
  expect((await page.request.put(`${workflowUrl}/rules/${ruleId}`, { headers, data: legacyRule })).status()).toBe(200);
  const bodies: Array<{ condition?: { null_semantics?: string } }> = [];
  page.on("request", item => { if (item.method() === "PUT" && item.url().includes("/api/workflows/")) bodies.push(item.postDataJSON()); });
  await page.goto(`/detection/${scenario}/workflow`);
  page.on("dialog", dialog => dialog.accept());
  const editor = page.getByRole("form").nth(0);
  const note = editor.getByRole("note", { name: "Missing data handling" });
  await expect(note).toContainText("Missing data: two-valued");
  await expect(note).toContainText("except “not equal” and “not exists”, which match it");

  // Saving another change keeps two-valued: nothing is switched implicitly.
  await editor.getByLabel("Rule name", { exact: true }).fill("Not web (renamed)");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  expect(bodies.at(-1)?.condition?.null_semantics).toBe("two_valued");

  await note.getByRole("button", { name: "Use three-valued handling…" }).click();
  const confirm = note.getByRole("group", { name: "Switch to three-valued" });
  await expect(confirm).toContainText("“Not equal” and other negations on a missing field stop matching.");
  await expect(confirm).toContainText("An “any” group with an unknown condition and no true one no longer matches.");
  await confirm.getByRole("button", { name: "Cancel" }).click();
  await expect(note).toContainText("Missing data: two-valued");

  await note.getByRole("button", { name: "Use three-valued handling…" }).click();
  await note.getByRole("button", { name: "Switch to three-valued" }).click();
  await expect(note).toContainText("Missing data: three-valued");
  await expect(note).toContainText("takes effect when you save");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  expect(bodies.at(-1)?.condition?.null_semantics).toBe("three_valued");
  const { rules } = await (await page.request.get(workflowUrl)).json();
  expect(rules[0].condition.null_semantics).toBe("three_valued");
  await page.reload();
  const saved = page.getByRole("form").nth(0).getByRole("note", { name: "Missing data handling" });
  await expect(saved).toContainText("Missing data: three-valued");
  await expect(saved.getByRole("button")).toHaveCount(0);
});

test("a new workflow condition is described as three-valued and saved without forcing the field", async ({ page }) => {
  const bodies: Array<{ condition?: Record<string, unknown> }> = [];
  page.on("request", item => { if (item.method() === "PUT" && item.url().includes("/api/workflows/")) bodies.push(item.postDataJSON()); });
  await page.goto(`/detection/${scenario}/workflow`);
  page.on("dialog", dialog => dialog.accept());
  await page.getByRole("button", { name: "Create rule" }).click();
  const editor = page.getByRole("form").nth(0);
  await expect(editor.getByRole("note", { name: "Missing data handling" })).toContainText("New conditions are saved three-valued");
  await editor.getByRole("button", { name: "Add Condition" }).click();
  await editor.getByRole("button", { name: "Outcome is in", exact: false }).click();
  await editor.getByLabel("Review", { exact: true }).check();
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Workflow saved");
  expect(bodies.at(-1)?.condition).not.toHaveProperty("null_semantics");
  const { rules } = await (await page.request.get(workflowUrl)).json();
  expect(rules[0].condition.null_semantics).toBe("three_valued");
});

test("a screening condition shows its null semantics and offers the same opt-in for a two-valued one", async ({ page }) => {
  await page.goto(`/detection/${scenario}/screening`);
  await page.getByRole("button", { name: "Add screening" }).click();
  const form = page.getByRole("form", { name: "Screening configuration" });
  await form.getByLabel("Rule name", { exact: true }).fill("Conditional screening");
  await form.getByLabel("Name to check", { exact: true }).selectOption("beneficiary_name");
  await form.getByLabel("Review inbox").selectOption("22222222-2222-4222-8222-222222222222");
  await form.getByText("Only screen certain records", { exact: true }).click();
  await form.getByLabel("Add a condition").check();
  await expect(form.getByRole("note", { name: "Missing data handling" })).toContainText("New conditions are saved three-valued");
  await form.getByRole("button", { name: "Save screening" }).click();
  await expect(page.getByRole("status")).toContainText("saved");

  // Make the stored condition two-valued, as a configuration saved before the field existed reads.
  const listed = await (await page.request.get(`/api/scenario-screening/scenarios/${scenario}`)).json();
  const stored = listed.rules[0];
  expect(stored.condition.null_semantics).toBe("three_valued");
  const legacy = await page.request.put(`/api/scenario-screening/scenarios/${scenario}/configs/${stored.id}`, { headers, data: { ...stored, condition: { ...stored.condition, null_semantics: "two_valued" } } });
  expect(legacy.status()).toBe(200);

  await page.reload();
  await page.getByRole("button", { name: "Edit", exact: true }).click();
  const note = form.getByRole("note", { name: "Missing data handling" });
  await expect(note).toContainText("Missing data: two-valued");
  await note.getByRole("button", { name: "Use three-valued handling…" }).click();
  await note.getByRole("button", { name: "Switch to three-valued" }).click();
  await expect(note).toContainText("takes effect when you save");
  await note.getByRole("button", { name: "Keep two-valued" }).click();
  await expect(note).toContainText("Missing data: two-valued");
  await note.getByRole("button", { name: "Use three-valued handling…" }).click();
  await note.getByRole("button", { name: "Switch to three-valued" }).click();
  await form.getByRole("button", { name: "Save screening" }).click();
  await expect(page.getByRole("status")).toContainText("saved");
  const after = await (await page.request.get(`/api/scenario-screening/scenarios/${scenario}`)).json();
  expect(after.rules[0].condition.null_semantics).toBe("three_valued");
});
