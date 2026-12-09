import { expect, test, type BrowserContext } from "@playwright/test";

// Backfills of decision-outcome exclusions against training-exclusion-fixture.mjs,
// through the real BFF proxy. Each read of an active backfill advances it one
// step in the fixture (queued, running block_and_review, running decline, completed).

const fixture = "http://127.0.0.1:3199";
const tenant = "11111111-1111-4111-8111-111111111111";
const api = `/api/decisions/tenants/${tenant}/training-exclusions/backfills`;
const headers = { Origin: "http://127.0.0.1:3100" };
const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

async function signIn(context: BrowserContext, session: string) {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

test("an administrator confirms a backfill, follows its progress to completion and sees it in the history", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/training-exclusions/backfill-history`);
  await signIn(context, "fixture-admin");
  const posts: Array<{ operation_id: string }> = [];
  page.on("request", item => { if (item.method() === "POST" && item.url().endsWith("/training-exclusions/backfills")) posts.push(item.postDataJSON()); });
  await page.goto("/training-exclusions");
  const history = page.getByRole("list", { name: "Backfill history" });
  await expect(history).toContainText("Failed");
  await expect(history).toContainText("storage unavailable");

  await page.getByRole("button", { name: "Start a backfill" }).click();
  const confirm = page.getByRole("group", { name: "Confirm backfill" });
  await expect(confirm).toContainText("scan every declined and block-and-review decision of this tenant created up to now");
  await confirm.getByRole("button", { name: "Start backfill" }).click();
  await expect(page.getByLabel("Backfill result")).toContainText("Backfill queued.");
  expect(posts).toHaveLength(1);
  expect(posts[0].operation_id).toMatch(UUID_V4);
  expect(Object.keys(posts[0])).toEqual(["operation_id"]);

  const progress = page.getByRole("region", { name: "Backfill progress" });
  await expect(progress).toContainText("Running");
  await expect(progress).toContainText("Walking Block and review decisions");
  await expect(progress).toContainText("Completed", { timeout: 15_000 });
  await expect(progress).toContainText("1,240 decisions examined · 455 exclusions added (785 already had one) · 3 batches");
  await expect(page.getByRole("button", { name: "Start a backfill" })).toBeEnabled();
  await expect(history.getByRole("listitem")).toHaveCount(2);
  await expect(history.getByRole("listitem").first()).toContainText("Completed");
});

test("a second backfill while one is active is refused with the active one's progress", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/training-exclusions");
  // Another administrator started one moments ago.
  const other = await page.request.post(api, { headers, data: { operation_id: "0f000000-0000-4000-8000-0000000000aa" } });
  expect(other.status()).toBe(202);
  const otherId = (await other.json()).backfill.id;
  // A replay of the same operation is acknowledged, not duplicated.
  const replay = await page.request.post(api, { headers, data: { operation_id: "0f000000-0000-4000-8000-0000000000aa" } });
  expect(replay.status()).toBe(200);
  expect(await replay.json()).toMatchObject({ replayed: true, backfill: { id: otherId } });
  const conflict = await page.request.post(api, { headers, data: { operation_id: "0f000000-0000-4000-8000-0000000000bb" } });
  expect(conflict.status()).toBe(409);
  expect(await conflict.json()).toMatchObject({ error: { code: "training_exclusion_backfill_active", details: { backfill_id: otherId, status: "queued" } } });

  // The page loaded before the other backfill existed, so the button is still offered; the 409 is explained.
  await page.getByRole("button", { name: "Start a backfill" }).click();
  await page.getByRole("group", { name: "Confirm backfill" }).getByRole("button", { name: "Start backfill" }).click();
  await expect(page.getByLabel("Backfill result")).toContainText(`A backfill is already queued for this tenant (${otherId})`);
  await expect(page.getByRole("region", { name: "Backfill progress" })).toContainText(/Queued|Running/);
});

test("a read-only reviewer sees backfills but cannot start one", async ({ page, context }) => {
  await signIn(context, "fixture-exclusion-reader");
  await page.goto("/training-exclusions");
  await expect(page.getByRole("heading", { name: "Backfill decision-outcome exclusions" })).toBeVisible();
  await expect(page.getByText("No backfill has run for this tenant.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Start a backfill" })).toHaveCount(0);
  const denied = await page.request.post(api, { headers, data: { operation_id: "0f000000-0000-4000-8000-0000000000cc" } });
  expect(denied.status()).toBe(403);
});
