import { expect, test, type BrowserContext } from "@playwright/test";

// The training-exclusion API is served by tests/cases/training-exclusion-fixture.mjs
// through the real BFF proxy (/api/decisions), so these tests exercise the
// forwarded token, capability checks, operation_id idempotency, filters and
// keyset paging.

const fixture = "http://127.0.0.1:3199";
const tenant = "11111111-1111-4111-8111-111111111111";
const api = `/api/decisions/tenants/${tenant}/training-exclusions`;
const ids = { manual: "e1000000-0000-4000-8000-000000000002", openCase: "e1000000-0000-4000-8000-000000000003", decisionOutcome: "e1000000-0000-4000-8000-000000000001" };
const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

async function signIn(context: BrowserContext, session: string) {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

test("an analyst lists exclusions by source and state; system exclusions are final", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/dashboard");
  await page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Training exclusions" }).click();
  await expect(page.getByRole("heading", { name: "Training exclusions", level: 1 })).toBeVisible();
  const list = page.getByRole("list", { name: "Training exclusions" });
  await expect(list.getByRole("listitem")).toHaveCount(3);
  await expect(list.getByRole("listitem", { name: `Exclusion ${ids.decisionOutcome}` })).toContainText("Final: system exclusions of this source cannot be reversed.");
  await expect(list.getByRole("listitem", { name: `Exclusion ${ids.openCase}` })).toContainText("Reversed by the case closing as a false positive");
  await expect(list.getByRole("listitem", { name: `Exclusion ${ids.openCase}` })).toContainText("not yet published to consumers");

  const filtered = page.waitForRequest((item) => new URL(item.url()).pathname === api && new URL(item.url()).searchParams.get("source") === "manual");
  await page.getByRole("combobox", { name: "Filter source" }).selectOption("manual");
  await page.getByRole("button", { name: "Apply filters" }).click();
  expect(new URL((await filtered).url()).searchParams.get("active")).toBe("true");
  await expect(list.getByRole("listitem")).toHaveCount(1);

  // object_id needs object_type.
  await page.getByRole("textbox", { name: "Filter object id" }).fill("payment-test-17");
  await expect(page.getByText("Filtering by object id needs the object type too.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Apply filters" })).toBeDisabled();
});

test("an analyst excludes a record; a retry after a server failure reuses the operation id", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/training-exclusions");
  await page.getByRole("button", { name: "Exclude a record" }).click();
  const form = page.getByRole("form", { name: "Exclude a record" });
  await form.getByRole("textbox", { name: "Record object type" }).fill("transactions");
  await form.getByRole("textbox", { name: "Record object id" }).fill("payment-4411");
  await form.getByRole("combobox", { name: "Record reason" }).selectOption("confirmed_fraud");
  await form.getByRole("textbox", { name: "Record note" }).fill("Chargeback confirmed by the issuer.");

  const operations: string[] = [];
  let failFirst = true;
  await page.route(`**${api}`, async (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    operations.push(route.request().postDataJSON().operation_id);
    if (failFirst) { failFirst = false; return route.fulfill({ status: 503, json: { error: { code: "unavailable", message: "storage unavailable" } } }); }
    return route.fallback();
  });
  await form.getByRole("button", { name: "Exclude record" }).click();
  await expect(form.getByRole("alert")).toContainText("unavailable");
  const created = page.waitForResponse((item) => item.request().method() === "POST" && new URL(item.url()).pathname === api);
  await form.getByRole("button", { name: "Exclude record" }).click();
  const response = await created;
  expect(response.status()).toBe(201);
  expect(operations).toHaveLength(2);
  expect(operations[0]).toMatch(UUID_V4);
  expect(operations[1]).toBe(operations[0]);
  expect(response.request().postDataJSON()).toEqual({ operation_id: operations[0], object_type: "transactions", object_id: "payment-4411", reason_code: "confirmed_fraud", note: "Chargeback confirmed by the issuer." });
  await expect(page.getByRole("note", { name: "Exclusion result" })).toContainText("Excluded transactions payment-4411");
  await expect(page.getByRole("list", { name: "Training exclusions" })).toContainText("transactions payment-4411");
});

test("an analyst excludes an account period within the 366-day limit", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/training-exclusions");
  await page.getByRole("button", { name: "Exclude an account period" }).click();
  const form = page.getByRole("form", { name: "Exclude an account period" });
  await form.getByRole("textbox", { name: "Period object type" }).fill("logins");
  await form.getByRole("textbox", { name: "Period account field" }).fill("account_id");
  await form.getByRole("textbox", { name: "Period account value" }).fill("account-77");
  await form.getByRole("textbox", { name: "Period time field" }).fill("created_at");
  await form.getByLabel("Period start").fill("2025-01-01T00:00");
  await form.getByLabel("Period end").fill("2026-11-01T00:00");
  await form.getByRole("combobox", { name: "Period reason" }).selectOption("account_takeover");
  await form.getByRole("textbox", { name: "Period note" }).fill("Takeover confirmed by the customer.");
  await expect(form.getByText("A period may span at most 366 days.")).toBeVisible();
  await expect(form.getByRole("button", { name: "Exclude account period" })).toBeDisabled();
  await form.getByLabel("Period start").fill("2026-10-01T00:00");
  const created = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith("/training-exclusions/account-periods"));
  await form.getByRole("button", { name: "Exclude account period" }).click();
  const body = (await created).postDataJSON();
  expect(body).toMatchObject({ object_type: "logins", entity_field: "account_id", entity_value: "account-77", time_field: "created_at", period_start: "2026-10-01T00:00:00.000Z", period_end: "2026-11-01T00:00:00.000Z", reason_code: "account_takeover" });
  await expect(page.getByRole("note", { name: "Exclusion result" })).toContainText("Excluded every logins record with account_id = account-77");
});

test("an analyst reverses a manual exclusion; one reversed elsewhere is refused and reloads", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/training-exclusions");
  const row = page.getByRole("listitem", { name: `Exclusion ${ids.manual}` });
  await row.getByRole("button", { name: "Reverse" }).click();
  await row.getByRole("textbox", { name: "Reversal note" }).fill("The payment was real traffic.");
  await request.get(`${fixture}/fixture/training-exclusions/reverse-elsewhere?id=${ids.manual}`);
  const refused = page.waitForResponse((item) => item.url().endsWith(`/${ids.manual}/reverse`));
  await row.getByRole("button", { name: "Confirm reversal" }).click();
  expect((await refused).status()).toBe(409);
  await expect(page.getByRole("note", { name: "Exclusion result" })).toContainText("Not reversed: the exclusion was already reversed by another operation");
  await expect(page.getByRole("listitem", { name: `Exclusion ${ids.manual}` })).toHaveCount(0);
  await page.getByRole("combobox", { name: "Filter state" }).selectOption("false");
  await page.getByRole("button", { name: "Apply filters" }).click();
  await expect(page.getByRole("listitem", { name: `Exclusion ${ids.manual}` })).toContainText("Reversed elsewhere");
});

test("a read-only reviewer sees exclusions but cannot add or reverse them", async ({ page, context }) => {
  await signIn(context, "fixture-exclusion-reader");
  await page.goto("/training-exclusions");
  await expect(page.getByRole("list", { name: "Training exclusions" }).getByRole("listitem")).toHaveCount(3);
  await expect(page.getByRole("button", { name: "Exclude a record" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Reverse" })).toHaveCount(0);
});

test("without training-exclusions:read there is no Training exclusions section", async ({ page, context }) => {
  await signIn(context, "fixture-analyst");
  await page.goto("/training-exclusions");
  await expect(page.getByText("You do not have permission to view training exclusions.")).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Training exclusions" })).toHaveCount(0);
});
