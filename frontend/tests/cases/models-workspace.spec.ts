import { expect, test, type BrowserContext, type Page } from "@playwright/test";
// Identifiers seeded by tests/cases/anomaly-fixture.mjs.
const anomalyIds = {
  featureSet: "a1000000-0000-4000-8000-000000000001",
  previousModel: "a4000000-0000-4000-8000-000000000000",
  approval: "a5000000-0000-4000-8000-000000000001",
  activeModel: "a4000000-0000-4000-8000-000000000001",
  notShadowing: "a4000000-0000-4000-8000-000000000004",
  disagreementDecision: "44444444-4444-4444-8444-444444444444",
};

// The anomaly registry is served by tests/cases/anomaly-fixture.mjs through the
// real BFF proxy, so these tests exercise the same-origin /api/decisions path,
// the forwarded user token and the engine's capability and revision checks.

const fixture = "http://127.0.0.1:3199";

async function signIn(context: BrowserContext, session: string) {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

async function openApproval(page: Page) {
  await page.goto("/models");
  await expect(page.getByRole("heading", { name: "Anomaly models", level: 1 })).toBeVisible();
  const approvals = page.getByRole("list", { name: "Approval requests" });
  await expect(approvals).toContainText("payments_anomaly");
  await approvals.getByRole("link", { name: "Review" }).click();
  await expect(page.getByRole("heading", { name: "Review candidate for payments_anomaly" })).toBeVisible();
}

test("an approver reviews the gate evidence and approves with a note", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await openApproval(page);
  const gate = page.getByRole("table", { name: "Gate tests" });
  await expect(gate).toContainText("0.82");
  await expect(gate).toContainText("0.9");
  await expect(page.getByRole("table", { name: "Alert rates at thresholds" })).toContainText("Unusual payment");
  await expect(page.getByRole("img", { name: /score distribution/i })).toBeVisible();
  await expect(page.getByRole("note", { name: "Approximate" }).first()).toBeVisible();
  await expect(page.getByRole("link", { name: `Decision ${anomalyIds.disagreementDecision}` })).toHaveAttribute("href", `/detection/decisions/${anomalyIds.disagreementDecision}`);

  const approveRequest = page.waitForRequest(request => request.method() === "POST" && request.url().endsWith(`/anomaly/approvals/${anomalyIds.approval}/approve`));
  await page.getByRole("textbox", { name: "Decision note" }).fill("Checked the disagreements; the candidate scores are plausible.");
  await page.getByRole("button", { name: "Approve candidate" }).click();
  expect((await approveRequest).postDataJSON()).toEqual({ note: "Checked the disagreements; the candidate scores are plausible.", expected_revision: 3 });
  await expect(page.getByRole("note", { name: "Decision result" })).toContainText("Approved. payments_anomaly now points at the candidate");

  await page.getByRole("link", { name: "Open alias" }).click();
  await expect(page.getByRole("list", { name: "Alias history" })).toContainText("Checked the disagreements");
});

test("an approver rejects with a reason code", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await openApproval(page);
  await page.getByRole("radio", { name: "Reject" }).check();
  await expect(page.getByRole("button", { name: "Reject candidate" })).toBeDisabled();
  await page.getByRole("combobox", { name: "Reject reason" }).selectOption("alert_rate_unacceptable");
  await page.getByRole("textbox", { name: "Decision note" }).fill("Alert rate nearly doubles at the live threshold.");
  const rejectRequest = page.waitForRequest(request => request.method() === "POST" && request.url().endsWith("/reject"));
  await page.getByRole("button", { name: "Reject candidate" }).click();
  expect((await rejectRequest).postDataJSON()).toEqual({ reason_code: "alert_rate_unacceptable", note: "Alert rate nearly doubles at the live threshold.", expected_revision: 3 });
  await expect(page.getByRole("note", { name: "Decision result" })).toContainText("Rejected.");
  await expect(page.getByRole("button", { name: "Reject candidate" })).toHaveCount(0);
});

test("a decision against a moved alias is refused and the latest state reloads", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await openApproval(page);
  await expect(page.getByText("still at revision 3")).toBeVisible();
  await request.get(`${fixture}/fixture/anomaly/move-alias`);
  await page.getByRole("textbox", { name: "Decision note" }).fill("Approving");
  const response = page.waitForResponse(item => item.url().endsWith("/approve"));
  await page.getByRole("button", { name: "Approve candidate" }).click();
  expect((await response).status()).toBe(409);
  await expect(page.getByRole("note", { name: "Decision result" })).toContainText("Someone else acted on this request or the alias moved");
  await expect(page.getByText("still at revision 4")).toBeVisible();
});

test("an approver rolls an alias back after confirming", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/models/aliases/payments_anomaly");
  await page.getByRole("button", { name: "Roll back to previous model" }).click();
  const dialog = page.getByRole("dialog", { name: "Confirm rollback" });
  await expect(dialog.getByRole("button", { name: "Confirm rollback" })).toBeDisabled();
  await dialog.getByRole("textbox", { name: "Rollback note" }).fill("Alert volume spiked after activation.");
  const rollback = page.waitForRequest(request => request.method() === "POST" && request.url().endsWith("/aliases/payments_anomaly/rollback"));
  await dialog.getByRole("button", { name: "Confirm rollback" }).click();
  expect((await rollback).postDataJSON()).toEqual({ note: "Alert volume spiked after activation.", expected_revision: 3 });
  await expect(page.getByRole("note", { name: "Alias change result" })).toBeVisible();
  const history = page.getByRole("list", { name: "Alias history" });
  await expect(history).toContainText("Alert volume spiked after activation.");
  await expect(page.getByRole("region", { name: "Active model" })).toContainText(anomalyIds.previousModel.slice(0, 8));
});

test("an author creates a new feature set version and an identical one is reported", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/models/feature-sets/${anomalyIds.featureSet}`);
  await expect(page.getByRole("article", { name: "Version 2" })).toBeVisible();
  await expect(page.getByRole("note", { name: "Data model changed" })).toBeVisible();

  await page.getByRole("button", { name: "New version" }).click();
  const form = page.getByRole("form", { name: "New feature set version" });
  await expect(form.getByRole("textbox", { name: "Feature set name" })).toHaveValue("payment_features");
  const identical = page.waitForResponse(response => response.request().method() === "POST" && response.url().endsWith("/anomaly/feature-set-versions"));
  await form.getByRole("button", { name: "Create version" }).click();
  expect((await identical).status()).toBe(200);
  await expect(page.getByRole("note", { name: "Feature set result" })).toContainText("identical to version 2");

  await page.getByRole("button", { name: "New version" }).click();
  await form.getByRole("button", { name: "Add feature" }).click();
  await form.getByRole("textbox", { name: "Feature 3 name" }).fill("hour_of_day");
  // The JSON editor stays available as the advanced option.
  await form.getByRole("checkbox", { name: "Feature 3 edit as JSON" }).check();
  await form.getByRole("textbox", { name: "Feature 3 expression" }).fill('{"function": "Payload", "children": [{"constant": "hour"}]}');
  const created = page.waitForRequest(request => request.method() === "POST" && request.url().endsWith("/anomaly/feature-set-versions"));
  await form.getByRole("button", { name: "Create version" }).click();
  const body = (await created).postDataJSON();
  expect(body.name).toBe("payment_features");
  expect(body.object_type).toBe("transactions");
  expect(body.features.map((feature: { name: string }) => feature.name)).toEqual(["amount", "channel", "hour_of_day"]);
  await expect(page.getByRole("note", { name: "Feature set result" })).toContainText("Version 3 created");
  await expect(page.getByRole("article", { name: "Version 3" })).toBeVisible();
});

test("an author overrides a training setting with the loaded revision and a stale save reloads", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/models/settings");
  const form = page.getByRole("form", { name: "Tenant training settings" });
  await form.getByRole("textbox", { name: "Training window (days)" }).fill("30");
  const save = page.waitForRequest(item => item.method() === "PUT" && item.url().endsWith("/anomaly/training-settings"));
  await form.getByRole("button", { name: "Save overrides" }).click();
  expect((await save).postDataJSON()).toEqual({ overrides: { training: { window_days: 30 } }, expected_revision: 0 });
  await expect(form.getByText("Revision 1")).toBeVisible();
  await expect(form.getByRole("row", { name: /Training window \(days\)/ })).toContainText("30overridden");

  await request.get(`${fixture}/fixture/anomaly/bump-settings`);
  await form.getByRole("textbox", { name: "Trees" }).fill("300");
  const stale = page.waitForResponse(item => item.request().method() === "PUT");
  await form.getByRole("button", { name: "Save overrides" }).click();
  expect((await stale).status()).toBe(409);
  await expect(page.getByRole("note", { name: "Settings result" })).toContainText("Someone else changed these settings");
  await expect(page.getByRole("form", { name: "Tenant training settings" }).getByText("Revision 2")).toBeVisible();
});

test("the models workspace is hidden without anomaly-models:read", async ({ page, context }) => {
  await signIn(context, "fixture-analyst");
  await page.goto("/models");
  await expect(page.getByText("You do not have permission to view anomaly models.")).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Models", exact: true })).toHaveCount(0);
});

test("a read-only reviewer sees the evidence but no decision or rollback controls", async ({ page, context }) => {
  await signIn(context, "fixture-anomaly-reader");
  await page.goto("/models");
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Models", exact: true })).toBeVisible();
  await page.getByRole("list", { name: "Approval requests" }).getByRole("link", { name: "Review" }).click();
  await expect(page.getByRole("table", { name: "Gate tests" })).toBeVisible();
  await expect(page.getByText("Approving or rejecting it needs the anomaly-models:approve capability.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Approve candidate" })).toHaveCount(0);
  await page.goto("/models/aliases/payments_anomaly");
  await expect(page.getByRole("list", { name: "Alias history" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Roll back to previous model" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Set training source" })).toHaveCount(0);
  for (const name of ["Activate a model", "Deactivate"]) await expect(page.getByRole("button", { name })).toHaveCount(0);
  await expect(page.getByRole("list", { name: "Approval history" })).toBeVisible();
  await page.goto(`/models/model/${anomalyIds.notShadowing}`);
  await expect(page.getByText("Rejecting or retiring a model needs the anomaly-models:approve capability.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Reject model" })).toHaveCount(0);
});

test("approval requests name their alias and feature set without an alias-list read", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const aliasReads: string[] = [];
  page.on("request", (item) => { if (new URL(item.url()).pathname.endsWith("/anomaly/aliases")) aliasReads.push(item.url()); });
  await page.goto(`/models/approvals/${anomalyIds.approval}`);
  await expect(page.getByRole("heading", { name: "Review candidate for payments_anomaly" })).toBeVisible();
  await expect(page.getByText("Candidate trained on payment_features version 2 · scores transactions")).toBeVisible();
  await expect(page.getByText("still at revision 3")).toBeVisible();
  expect(aliasReads).toEqual([]);
  await page.goto("/models");
  await expect(page.getByRole("list", { name: "Approval requests" })).toContainText("payment_features v2");
});

test("an approver activates a trained model on an alias without one", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/models/aliases/new_payments");
  await page.getByRole("button", { name: "Activate a model" }).click();
  const dialog = page.getByRole("dialog", { name: "Activate a model" });
  await dialog.getByRole("combobox", { name: "Activation feature set" }).selectOption(anomalyIds.featureSet);
  await expect(dialog.getByRole("combobox", { name: "Activation version" })).toHaveValue("a2000000-0000-4000-8000-000000000002");
  const eligible = dialog.getByRole("list", { name: "Eligible models" });
  // Trained and shadowing models only; the active and retired ones are not offered.
  await expect(eligible.getByRole("radio")).toHaveCount(3);
  await expect(eligible).not.toContainText(anomalyIds.activeModel);
  await expect(eligible).toContainText("Not in shadow. The model's feature set version was no longer serving");
  await dialog.getByRole("radio", { name: `Model ${anomalyIds.notShadowing}` }).check();
  await expect(dialog.getByRole("button", { name: "Confirm activation" })).toBeDisabled();
  await dialog.getByRole("textbox", { name: "Activation note" }).fill("Validated offline against last month's payments.");
  const activate = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith("/aliases/new_payments/activate"));
  await dialog.getByRole("button", { name: "Confirm activation" }).click();
  expect((await activate).postDataJSON()).toEqual({ model_id: anomalyIds.notShadowing, note: "Validated offline against last month's payments.", expected_revision: 1 });
  await expect(page.getByRole("note", { name: "Alias change result" })).toContainText("Activated. new_payments now points at model a4000000");
  await expect(page.getByRole("region", { name: "Active model" })).toContainText(anomalyIds.notShadowing);
  await expect(page.getByRole("list", { name: "Approval history" })).toContainText("Validated offline");
});

test("an approver deactivates an alias; a moved revision is refused and reloads", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/models/aliases/payments_anomaly");
  const history = page.getByRole("list", { name: "Approval history" });
  await expect(history).toContainText("Material difference");
  await expect(history).toContainText("Replaces the first model");

  await request.get(`${fixture}/fixture/anomaly/move-alias`);
  await page.getByRole("button", { name: "Deactivate" }).click();
  const dialog = page.getByRole("dialog", { name: "Confirm deactivation" });
  await dialog.getByRole("textbox", { name: "Deactivation note" }).fill("Scores look wrong after the data model change.");
  const stale = page.waitForResponse((item) => item.url().endsWith("/deactivate"));
  await dialog.getByRole("button", { name: "Confirm deactivation" }).click();
  const response = await stale;
  expect(response.status()).toBe(409);
  expect(response.request().postDataJSON().expected_revision).toBe(3);
  await expect(page.getByRole("note", { name: "Alias change result" })).toContainText("The alias was not deactivated");
  await expect(page.getByText("revision 4 · rules call")).toBeVisible();

  await page.getByRole("button", { name: "Deactivate" }).click();
  await page.getByRole("dialog", { name: "Confirm deactivation" }).getByRole("textbox", { name: "Deactivation note" }).fill("Scores look wrong after the data model change.");
  const deactivate = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith("/deactivate"));
  await page.getByRole("dialog", { name: "Confirm deactivation" }).getByRole("button", { name: "Confirm deactivation" }).click();
  expect((await deactivate).postDataJSON()).toEqual({ note: "Scores look wrong after the data model change.", expected_revision: 4 });
  await expect(page.getByRole("note", { name: "Alias change result" })).toContainText("Deactivated. payments_anomaly has no active model");
  await expect(page.getByRole("region", { name: "Active model" })).toContainText("No active model");
});

test("an approver rejects and then retires a model that is not active", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/models/model/${anomalyIds.notShadowing}`);
  await expect(page.getByText("Not in shadow. The model's feature set version was no longer serving when the model was accepted.")).toBeVisible();
  await page.getByRole("button", { name: "Reject model" }).click();
  const dialog = page.getByRole("dialog", { name: "Confirm rejection" });
  await dialog.getByRole("textbox", { name: "Model status note" }).fill("Trained while the version was disabled.");
  const reject = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith(`/models/${anomalyIds.notShadowing}/status`));
  await dialog.getByRole("button", { name: "Confirm rejection" }).click();
  expect((await reject).postDataJSON()).toEqual({ status: "rejected", note: "Trained while the version was disabled." });
  await expect(page.getByRole("note", { name: "Model status result" })).toContainText("The model is now rejected.");
  await expect(page.getByRole("button", { name: "Reject model" })).toHaveCount(0);
  await page.getByRole("button", { name: "Retire model" }).click();
  await page.getByRole("dialog", { name: "Confirm retirement" }).getByRole("textbox", { name: "Model status note" }).fill("Clean-up.");
  await page.getByRole("dialog", { name: "Confirm retirement" }).getByRole("button", { name: "Confirm retirement" }).click();
  await expect(page.getByRole("note", { name: "Model status result" })).toContainText("The model is now retired.");
  await expect(page.getByText("A retired model cannot change status.")).toBeVisible();

  await page.goto(`/models/model/${anomalyIds.activeModel}`);
  await expect(page.getByText("This is an alias's active model.")).toBeVisible();
});

test("a tenant override that conflicts with a feature set's overrides lists the conflict and keeps the form", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/anomaly/feature-set-settings?min_rows=5000`);
  await signIn(context, "fixture-admin");
  await page.goto("/models/settings");
  const form = page.getByRole("form", { name: "Tenant training settings" });
  await form.getByRole("textbox", { name: "Maximum training rows" }).fill("2000");
  const save = page.waitForResponse((item) => item.request().method() === "PUT");
  await form.getByRole("button", { name: "Save overrides" }).click();
  const response = await save;
  expect(response.status()).toBe(409);
  expect((await response.json()).error.code).toBe("training_settings_conflict");
  const conflict = page.getByRole("alert", { name: "Settings conflict" });
  await expect(conflict).toContainText("Not saved.");
  const scopes = conflict.getByRole("list", { name: "Conflicting scopes" });
  await expect(scopes.getByRole("link", { name: "payment_features" })).toHaveAttribute("href", `/models/feature-sets/${anomalyIds.featureSet}`);
  await expect(scopes).toContainText("Maximum training rows, Minimum logged vectors");
  await expect(form.getByRole("textbox", { name: "Maximum training rows" })).toHaveValue("2000");
  await expect(form.getByText("Revision 0")).toBeVisible();
});

test("new operator signals and training-request shadow state are explained", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/models");
  const signals = page.getByRole("list", { name: "Open signals" });
  await expect(signals).toContainText("An accepted model was stored as trained without entering shadow");
  await expect(signals).toContainText("The decision itself was committed");
  await page.goto("/models/aliases/payments_anomaly");
  await expect(page.getByRole("list", { name: "Training requests" }).getByLabel("Shadow state").first()).toContainText("Not in shadow. The model's feature set version was no longer serving");
});

test("anomaly model capabilities are labelled and the service-only submit capability is not offered", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  // The same flags as backend/platform-auth/capabilities.json.
  const definitions = [
    { name: "anomaly-models:read", human: true, service: false, client: "" },
    { name: "anomaly-models:write", human: true, service: false, client: "" },
    { name: "anomaly-models:approve", human: true, service: false, client: "" },
    { name: "anomaly-models:submit", human: false, service: true, client: "" },
  ];
  await page.route("**/api/identity/**", route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/capabilities")) return route.fulfill({ json: { capabilities: definitions } });
    return route.fulfill({ json: { roles: [] } });
  });
  await page.goto("/administration/roles/new");
  const detection = page.getByRole("region", { name: "Detection" });
  await expect(detection).toContainText("View anomaly models, feature sets and approval requests");
  await expect(detection).toContainText("Author anomaly feature sets, aliases and training settings");
  await expect(detection).toContainText("Approve, reject and roll back anomaly models");
  await expect(page.getByRole("checkbox", { name: "anomaly-models:approve", exact: true })).toBeEnabled();
  await expect(page.getByRole("checkbox", { name: "anomaly-models:submit", exact: true })).toHaveCount(0);
});

test("the Models link shows the number of open approval requests and clears it after a decision", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/dashboard");
  const nav = page.getByRole("navigation", { name: "Product navigation" });
  const models = nav.getByRole("link", { name: "Models", exact: true });
  await expect(models.getByTestId("nav-count")).toHaveText("1");
  await expect(models).toHaveAccessibleDescription("1 model approval request waiting");
  await models.click();
  await page.getByRole("list", { name: "Approval requests" }).getByRole("link", { name: "Review" }).click();
  await page.getByRole("textbox", { name: "Decision note" }).fill("Checked.");
  await page.getByRole("button", { name: "Approve candidate" }).click();
  await expect(page.getByRole("note", { name: "Decision result" })).toContainText("Approved.");
  await expect(models.getByTestId("nav-count")).toHaveCount(0);
});

test("no approval count is requested without anomaly-models:read", async ({ page, context }) => {
  await signIn(context, "fixture-analyst");
  const approvalReads: string[] = [];
  page.on("request", (item) => { if (item.url().includes("/anomaly/approvals")) approvalReads.push(item.url()); });
  await page.goto("/dashboard");
  await expect(page.getByRole("navigation", { name: "Product navigation" })).toBeVisible();
  expect(approvalReads).toEqual([]);
});
