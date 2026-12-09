import { expect, test, type BrowserContext, type Page } from "@playwright/test";

// Feature set name and description edits (PATCH feature-sets/{id}) and their
// history (GET feature-sets/{id}/events), served by tests/cases/anomaly-fixture.mjs
// through the real BFF proxy: the PATCH carries the user's token and the
// fixture applies the engine's write capability, revision and name checks.

const fixture = "http://127.0.0.1:3199";
const tenant = "11111111-1111-4111-8111-111111111111";
const featureSet = "a1000000-0000-4000-8000-000000000001";

async function signIn(context: BrowserContext, session: string) {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

async function openFeatureSet(page: Page) {
  await page.goto(`/models/feature-sets/${featureSet}`);
  await expect(page.getByRole("heading", { name: "payment_features", level: 1 })).toBeVisible();
}

const isPatch = (url: string, method: string) => method === "PATCH" && url.endsWith(`/api/decisions/tenants/${tenant}/anomaly/feature-sets/${featureSet}`);

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

test("an author renames a feature set and changes its description; the history and versions follow", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await openFeatureSet(page);
  await expect(page.getByText("revision 1", { exact: false })).toBeVisible();
  await expect(page.getByRole("region", { name: "Change history" })).toContainText("have not been changed since the feature set was created");
  // Each version shows its own description.
  await expect(page.getByRole("article", { name: "Version 2" })).toContainText("Adds the payment channel");

  await page.getByRole("button", { name: "Edit details" }).click();
  const form = page.getByRole("form", { name: "Edit feature set details" });
  await expect(form.getByRole("button", { name: "Save details" })).toBeDisabled();
  await form.getByRole("textbox", { name: "Feature set name" }).fill("Payment Features");
  await expect(form.getByText("Lowercase letters, digits and underscores")).toBeVisible();
  await expect(form.getByRole("button", { name: "Save details" })).toBeDisabled();
  await form.getByRole("textbox", { name: "Feature set name" }).fill("card_payment_features");
  await form.getByRole("textbox", { name: "Feature set description" }).fill("Card payment amount and channel");
  await form.getByRole("textbox", { name: "Change reason" }).fill("Only card payments are scored");

  const patch = page.waitForRequest((request) => isPatch(request.url(), request.method()));
  await form.getByRole("button", { name: "Save details" }).click();
  expect((await patch).postDataJSON()).toEqual({ expected_revision: 1, name: "card_payment_features", description: "Card payment amount and channel", reason: "Only card payments are scored" });
  await expect(page.getByRole("note", { name: "Feature set result" })).toContainText("Renamed to card_payment_features (revision 2)");
  await expect(page.getByRole("heading", { name: "card_payment_features", level: 1 })).toBeVisible();
  await expect(page.getByText("Card payment amount and channel", { exact: true })).toBeVisible();
  await expect(page.getByText(/revision 2 · last edited .* by admin/)).toBeVisible();

  const history = page.getByRole("list", { name: "Feature set change history" });
  await expect(history.getByRole("listitem")).toHaveCount(1);
  await expect(history).toContainText("Revision 2");
  await expect(history).toContainText("Renamed from payment_features to card_payment_features.");
  await expect(history).toContainText("Description changed from “Payment amount and channel” to “Card payment amount and channel”.");
  await expect(history).toContainText("Reason: Only card payments are scored");

  // Clearing the description sends an empty string and only the changed field.
  await page.getByRole("button", { name: "Edit details" }).click();
  await form.getByRole("textbox", { name: "Feature set description" }).fill("");
  const cleared = page.waitForRequest((request) => isPatch(request.url(), request.method()));
  await form.getByRole("button", { name: "Save details" }).click();
  expect((await cleared).postDataJSON()).toEqual({ expected_revision: 2, description: "" });
  await expect(history.getByRole("listitem")).toHaveCount(2);
  await expect(history.getByRole("listitem").first()).toContainText("Description cleared (was “Card payment amount and channel”).");
});

test("a stale revision is refused; reloading keeps the edits and saves against the new revision", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await openFeatureSet(page);
  await page.getByRole("button", { name: "Edit details" }).click();
  const form = page.getByRole("form", { name: "Edit feature set details" });
  await form.getByRole("textbox", { name: "Feature set description" }).fill("Mine");
  // Another administrator changes the set meanwhile.
  await request.get(`${fixture}/fixture/anomaly/edit-feature-set?description=Theirs`);
  await form.getByRole("button", { name: "Save details" }).click();
  const conflict = form.getByRole("note", { name: "Feature set not saved" });
  await expect(conflict).toContainText("Not saved: feature set revision is 2, not 1.");
  await expect(conflict).toContainText("Reload the current details; your edits are kept");

  await conflict.getByRole("button", { name: "Reload feature set" }).click();
  await expect(conflict).toHaveCount(0);
  await expect(page.getByText("Theirs", { exact: true })).toBeVisible();
  await expect(form.getByRole("textbox", { name: "Feature set description" })).toHaveValue("Mine");
  await expect(form).toContainText("Editing revision 2.");
  const retry = page.waitForRequest((item) => isPatch(item.url(), item.method()));
  await form.getByRole("button", { name: "Save details" }).click();
  expect((await retry).postDataJSON()).toEqual({ expected_revision: 2, description: "Mine" });
  await expect(page.getByRole("note", { name: "Feature set result" })).toContainText("Details saved (revision 3).");
  const history = page.getByRole("list", { name: "Feature set change history" });
  await expect(history.getByRole("listitem")).toHaveCount(2);
  await expect(history.getByRole("listitem").last()).toContainText("by other-admin");
});

test("a name used by another feature set is refused with the engine's message", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/anomaly/add-feature-set?name=login_features`);
  await signIn(context, "fixture-admin");
  await openFeatureSet(page);
  await page.getByRole("button", { name: "Edit details" }).click();
  const form = page.getByRole("form", { name: "Edit feature set details" });
  await form.getByRole("textbox", { name: "Feature set name" }).fill("login_features");
  await form.getByRole("button", { name: "Save details" }).click();
  await expect(form.getByRole("note", { name: "Feature set not saved" })).toContainText("Not saved: feature set name \"login_features\" is already used.");
  await expect(page.getByRole("heading", { name: "payment_features", level: 1 })).toBeVisible();
  await expect(page.getByRole("list", { name: "Feature set change history" })).toHaveCount(0);
});

test("a reader sees the history but cannot edit, and the engine refuses a PATCH without anomaly-models:write", async ({ page, context }) => {
  await signIn(context, "fixture-anomaly-reader");
  await openFeatureSet(page);
  await expect(page.getByRole("region", { name: "Change history" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Edit details" })).toHaveCount(0);
  const status = await page.evaluate(async ({ tenant, featureSet }) => {
    const response = await fetch(`/api/decisions/tenants/${tenant}/anomaly/feature-sets/${featureSet}`, { method: "PATCH", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ expected_revision: 1, description: "x" }) });
    return response.status;
  }, { tenant, featureSet });
  expect(status).toBe(403);
});
