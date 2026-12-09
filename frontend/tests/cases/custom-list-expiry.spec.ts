import { expect, test, type Page } from "@playwright/test";

const tenant = "11111111-1111-4111-8111-111111111111";
const list = "55555555-5555-4555-8555-555555555555";
const entry = (id: string, value: string, expires_at: string | null) => ({
  id, tenant_id: tenant, list_id: list, list_name: "Blocked emails", value, created_at: "2026-11-01T00:00:00Z", expires_at,
});

test.use({ timezoneId: "UTC" });

type Request = { method: string; body: unknown };

async function openList(page: Page, options: { failCreate?: boolean } = {}) {
  const writes: Request[] = [];
  let entries = [
    entry("e1", "permanent@example.test", null),
    entry("e2", "temporary@example.test", "2099-01-02T03:04:00Z"),
    entry("e3", "lapsed@example.test", "2020-01-01T00:00:00Z"),
  ];
  await page.route("**/api/decisions/tenants/**", async route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    expect(path).toContain(`/tenants/${tenant}/`);
    if (path.endsWith(`/custom-lists/${list}`)) {
      return route.fulfill({ json: { custom_list: { id: list, tenant_id: tenant, name: "Blocked emails", description: "Fixture list", kind: "generic_text", created_at: "2026-11-01T00:00:00Z", updated_at: "2026-11-01T00:00:00Z" } } });
    }
    if (path.endsWith(`/custom-lists/${list}/entries`) && request.method() === "GET") return route.fulfill({ json: { custom_list_entries: entries } });
    if (path.endsWith(`/custom-lists/${list}/entries`) && request.method() === "POST") {
      const body = request.postDataJSON();
      writes.push({ method: "POST", body });
      if (options.failCreate) return route.fulfill({ status: 400, json: { error: "create_custom_list_entry_failed", details: "custom list entry expires_at must be in the future" } });
      const created = entry("e4", body.value, body.expires_at ?? null);
      entries = [created, ...entries];
      return route.fulfill({ status: 201, json: { custom_list_entry: created } });
    }
    const match = path.match(/\/entries\/([^/]+)$/);
    if (match && request.method() === "PUT") {
      const body = request.postDataJSON();
      writes.push({ method: "PUT", body });
      entries = entries.map(item => item.id === match[1] ? { ...item, value: body.value, expires_at: body.expires_at ?? null } : item);
      return route.fulfill({ json: { custom_list_entry: entries.find(item => item.id === match[1]) } });
    }
    return route.fulfill({ status: 404, json: { error: "Not mocked" } });
  });
  await page.goto(`/detection/lists/${list}`);
  await expect(page.getByRole("cell", { name: "permanent@example.test", exact: true })).toBeVisible();
  return writes;
}

test.beforeEach(async ({ context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-workflow", domain: "127.0.0.1", path: "/" }]);
});

test("list entries show permanent, upcoming and lapsed expiry", async ({ page }) => {
  await openList(page);
  const row = (value: string) => page.getByRole("row").filter({ hasText: value });
  await expect(row("permanent@example.test")).toContainText("Never");
  await expect(row("temporary@example.test").locator("time")).toHaveAttribute("datetime", "2099-01-02T03:04:00Z");
  await expect(row("temporary@example.test")).toContainText("2099");
  await expect(row("temporary@example.test")).not.toContainText("Expired");
  await expect(row("lapsed@example.test")).toContainText("Expired");
});

test("a new value can carry an expiry and past times are rejected before saving", async ({ page }) => {
  const writes = await openList(page);
  await page.getByRole("button", { name: "New value" }).click();
  await page.getByLabel("Value", { exact: true }).fill("new@example.test");
  const expiry = page.getByLabel("Expires");
  await expiry.fill("2020-05-05T10:00");
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveText("Expiry must be in the future.");
  await expect(page.getByRole("button", { name: "Save" })).toBeDisabled();
  await expiry.fill("2099-05-05T10:30");
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveCount(0);
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByRole("row").filter({ hasText: "new@example.test" }).locator("time")).toHaveAttribute("datetime", "2099-05-05T10:30:00.000Z");
  expect(writes).toEqual([{ method: "POST", body: { value: "new@example.test", expires_at: "2099-05-05T10:30:00.000Z" } }]);
});

test("a new value without an expiry stays permanent", async ({ page }) => {
  const writes = await openList(page);
  await page.getByRole("button", { name: "New value" }).click();
  await page.getByLabel("Value", { exact: true }).fill("forever@example.test");
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByRole("row").filter({ hasText: "forever@example.test" })).toContainText("Never");
  expect(writes).toEqual([{ method: "POST", body: { value: "forever@example.test" } }]);
});

test("editing a value shows its expiry and clearing it makes the value permanent", async ({ page }) => {
  const writes = await openList(page);
  await page.getByRole("button", { name: "Edit temporary@example.test" }).click();
  await expect(page.getByLabel("Expires")).toHaveValue("2099-01-02T03:04");
  await page.getByRole("button", { name: "Clear expiry" }).click();
  await expect(page.getByLabel("Expires")).toHaveValue("");
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByRole("row").filter({ hasText: "temporary@example.test" })).toContainText("Never");
  expect(writes).toEqual([{ method: "PUT", body: { value: "temporary@example.test" } }]);
});

test("an expired value must be given a future expiry or cleared before it is saved", async ({ page }) => {
  await openList(page);
  await page.getByRole("button", { name: "Edit lapsed@example.test" }).click();
  await expect(page.getByLabel("Expires")).toHaveValue("2020-01-01T00:00");
  await expect(page.getByRole("button", { name: "Save" })).toBeDisabled();
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveText("Expiry must be in the future.");
});

test("backend rejections are shown in the dialog with the service's reason", async ({ page }) => {
  await openList(page, { failCreate: true });
  await page.getByRole("button", { name: "New value" }).click();
  await page.getByLabel("Value", { exact: true }).fill("late@example.test");
  await page.getByLabel("Expires").fill("2099-01-01T00:00");
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveText("custom list entry expires_at must be in the future");
  await expect(page.getByLabel("Value", { exact: true })).toHaveValue("late@example.test");
});
