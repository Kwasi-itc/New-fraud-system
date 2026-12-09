import { expect, test } from "@playwright/test";
import { importId, mockRulePacks, signIn } from "./rule-pack-fixture";

// Browser contract of the starter rule-pack import against mocked
// decision-engine routes.

test.beforeEach(async ({ request }) => {
  await request.get("http://127.0.0.1:3199/reset");
});

test("the scenarios list links to the starter rule packs", async ({ page }) => {
  await signIn(page);
  await mockRulePacks(page);
  await page.goto("/detection");
  const link = page.getByRole("link", { name: "Import a starter rule pack" });
  await expect(link).toBeVisible();
  await link.click();
  await expect(page).toHaveURL(/\/detection\/rule-packs$/);
  await expect(page.getByRole("heading", { name: "Starter rule packs", exact: true })).toBeVisible();
});

test("map fields, choose rules and import a pack for review", async ({ page }) => {
  await signIn(page);
  const { calls } = await mockRulePacks(page);
  await page.goto("/detection/rule-packs");
  await expect(page.getByRole("note").filter({ hasText: "Generated from a starter rule pack, not by AI." })).toContainText("No AI model is called");
  await expect(page.getByRole("list", { name: "Previous imports" })).toContainText("Demo key misuse");
  await page.getByRole("button", { name: /Demo key misuse/ }).click();

  // The suggested mapping is shown for confirmation.
  await expect(page.getByLabel("Field for Callback URL")).toHaveValue("callback_target");
  await expect(page.getByLabel("Records to score")).toHaveValue("api_requests");
  await expect(page.getByTestId("pack-validation")).toContainText("3 rule(s) ready to import");

  // Unmapping a role makes its rule unavailable with the reason; it is still listed.
  await page.getByLabel("Field for Callback URL").selectOption("");
  const callback = page.getByTestId("pack-rule").filter({ hasText: "Out-of-band callback" });
  await expect(callback.getByTestId("unavailable-reason")).toHaveText("Needs a field for: Callback URL.");
  await expect(callback.getByRole("checkbox")).toBeDisabled();

  // Adjust a score and a parameter, deselect nothing else.
  await page.getByLabel("Score for Revoked key used").fill("55");
  await page.getByLabel("New source IP for key Look back").fill("P14D");
  await expect(page.getByTestId("pack-validation")).toContainText("2 rule(s) ready to import");
  await expect(page.getByTestId("pack-validation")).toContainText("dmk_key_source_ips · will be created");
  await expect(page.getByTestId("pack-validation")).toContainText("Empty lists to create: dmk_revoked_api_keys");

  await page.getByRole("button", { name: "Import for review" }).click();
  await expect(page).toHaveURL(new RegExp(`/detection/rule-packs/imports/${importId}$`));
  const post = calls.find((c) => c.path.endsWith("/imports"));
  expect(post?.key).toMatch(/^[0-9a-f-]{36}$/);
  expect(post?.body).toMatchObject({
    pack_version: 1,
    object_type: "api_requests",
    roles: { event_time: "created_at", api_key: "key_id", source_ip: "client_ip", callback_url: "" },
  });
  const sent = (post?.body as { rules: { id: string; score?: number; parameters?: Record<string, unknown> }[] }).rules;
  expect(sent.find((r) => r.id === "revoked_key")?.score).toBe(55);
  expect(sent.find((r) => r.id === "new_source_ip")?.parameters).toEqual({ lookback: "P14D" });
});

test("deselecting every rule blocks the import", async ({ page }) => {
  await signIn(page);
  await mockRulePacks(page);
  await page.goto("/detection/rule-packs");
  await page.getByRole("button", { name: /Demo key misuse/ }).click();
  await expect(page.getByTestId("pack-validation")).toContainText("3 rule(s) ready to import");
  for (const name of ["New source IP for key", "Revoked key used", "Out-of-band callback"]) await page.getByLabel(`Select ${name}`).uncheck();
  await expect(page.getByTestId("pack-validation")).toContainText("Select at least one available rule.");
  await expect(page.getByRole("button", { name: "Import for review" })).toBeDisabled();
});

test("selection problems from the preview are listed", async ({ page }) => {
  await signIn(page);
  await mockRulePacks(page, { previewError: { status: 422, json: { error: { code: "rule_pack_selection_invalid", message: "The selection cannot be bound to this table.", details: [{ path: "roles.amount", message: "field \"note\" has type string; Amount needs float or int" }] } } } });
  await page.goto("/detection/rule-packs");
  await page.getByRole("button", { name: /Demo key misuse/ }).click();
  const problems = page.getByRole("list", { name: "Problems" });
  await expect(problems).toContainText("roles.amount");
  await expect(problems).toContainText("Amount needs float or int");
  await expect(page.getByRole("button", { name: "Import for review" })).toBeDisabled();
});

test("a viewer without write access can explore but not import", async ({ page }) => {
  await signIn(page, "fixture-platform");
  await mockRulePacks(page);
  await page.goto("/detection/rule-packs");
  await page.getByRole("button", { name: /Demo key misuse/ }).click();
  await expect(page.getByTestId("pack-validation")).toContainText("3 rule(s) ready to import");
  await expect(page.getByText("Importing requires the scenarios:write and adaptation:read permissions.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Import for review" })).toBeDisabled();
  await expect(page.getByRole("heading", { name: "Previous imports" })).toHaveCount(0);
});

test("an import is reviewed with the setup components and labelled as not AI", async ({ page }) => {
  await signIn(page);
  const { calls } = await mockRulePacks(page);
  await page.goto(`/detection/rule-packs/imports/${importId}`);
  await expect(page.getByTestId("setup-notice")).toHaveText(/^Generated from a starter rule pack, not by AI\./);
  await expect(page.getByText(/language model/)).toHaveCount(0);
  await expect(page.getByTestId("proposal-generator")).toHaveText("Generated from a starter rule pack · rule-pack:demo-key-misuse@1 · no AI model");
  await expect(page.getByRole("heading", { name: "Model features", exact: true })).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "Field mapping", exact: true })).toBeVisible();
  await expect(page.getByRole("list", { name: "Pack lists" })).toContainText("dmk_revoked_api_keys");
  await expect(page.getByTestId("rule-not-imported")).toContainText("Needs a field for: Callback URL.");
  await expect(page.getByTestId("list-chip")).toHaveText("List dmk_revoked_api_keys · created empty");
  await expect(page.getByRole("heading", { name: "Step 2: Create the scenario draft" })).toBeVisible();
  await expect(page.getByRole("heading", { name: /Create the feature set version/ })).toHaveCount(0);

  await page.getByRole("button", { name: "Accept scenario trigger and thresholds" }).click();
  await page.getByRole("button", { name: "Accept rule Revoked key used" }).click();
  await expect(page.getByTestId("apply-lists")).toContainText("Also creates 1 empty list(s) the accepted rules read: dmk_revoked_api_keys");
  await page.getByRole("button", { name: "Create the scenario draft" }).click();
  await expect.poll(() => calls.find((c) => c.path.endsWith("/setup-apply"))?.body).toEqual({ revision: 1, section: "scenario" });
});
