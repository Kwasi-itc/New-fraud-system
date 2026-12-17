import { test, expect } from "@playwright/test";

test("switch tenants and create a case with a self-reported profile", async ({ browser }) => {
  const origin = `http://localhost:${process.env.POSTGRES_GATEWAY_PORT || "8088"}`;
  const context = await browser.newContext({ baseURL: origin });
  const page = await context.newPage();
  const errors: string[] = [];
  page.on("pageerror", error => errors.push(error.message));
  const tenants = (await (await context.request.get("/services/data-model/v1/tenants")).json()).tenants;
  const north = tenants.find((t: {external_key: string}) => t.external_key === "open_demo_north");
  const south = tenants.find((t: {external_key: string}) => t.external_key === "open_demo_south");
  await page.goto("/tenants");
  const search = page.getByRole("searchbox", { name: "Search tenants" });
  await search.fill(north.id);
  await expect(page.getByRole("button", { name: /South Demo/ })).toHaveCount(0);
  await search.press("Enter");
  await expect(page).toHaveURL(/\/tenants$/);
  await page.getByLabel("Name", { exact: true }).fill("Alex Reviewer");
  await page.getByLabel("Email", { exact: true }).fill("alex@example.test");
  await page.getByRole("button", { name: /North Demo/ }).click();
  await expect(page).toHaveURL(/\/dashboard$/);
  const switcher = page.getByRole("button", { name: /Switch tenant/ });
  await expect(switcher).toContainText("North Demo");
  const path = `/api/cases/tenants/${north.id}`;
  const inbox = (await (await context.request.get(path + "/inboxes")).json()).inboxes[0];
  const response = await context.request.post(path + "/cases", {
    headers: { Origin: origin }, data: { name: "Browser review", inbox_id: inbox.id },
  });
  expect(response.status(), await response.text()).toBe(201);
  const id = (await response.json()).case.id;
  await page.goto(`/cases/${id}`);
  await expect(page.getByText(/alex@example.test/).first()).toBeVisible();
  await switcher.click();
  const panel = page.getByRole("region", { name: "Tenant workspaces" });
  const current = panel.getByRole("button", { name: /North Demo/ });
  await expect(current).toBeDisabled();
  await expect(current).toHaveAttribute("aria-current", "true");
  await search.fill("no-such-tenant");
  await expect(panel.getByText("No matching tenants")).toBeVisible();
  await search.press("Escape");
  await expect(panel).toBeHidden();
  await expect(switcher).toBeFocused();
  await switcher.click();
  await search.fill("sOUTH");
  await expect(current).toHaveCount(0);
  await page.getByRole("button", { name: /South Demo/ }).click();
  await expect(page).toHaveURL(/\/dashboard$/);
  await expect(switcher).toContainText("South Demo");
  expect((await context.cookies()).some(c => c.name === "fraud_case_profile")).toBe(false);
  expect((await context.request.get(path + "/cases")).ok()).toBe(false);
  expect((await context.request.get(`/api/cases/tenants/${south.id}/cases`)).ok()).toBe(true);
  await switcher.click();
  await panel.getByRole("link", { name: "View all tenants" }).click();
  await expect(page.getByRole("button", { name: /South Demo/ })).toHaveAttribute("aria-current", "true");
  await expect(page.getByLabel("Email", { exact: true })).toBeEmpty();
  expect(errors).toEqual([]);
  await context.close();
});

test("dashboard picker recovers from a directory outage and works on a small screen", async ({ page }) => {
  const origin = `http://localhost:${process.env.POSTGRES_GATEWAY_PORT || "8088"}`;
  await page.goto(origin + "/tenants");
  await page.getByRole("button", { name: /North Demo/ }).click();
  await page.getByRole("button", { name: "Collapse sidebar" }).click();
  const switcher = page.getByRole("button", { name: /Switch tenant, North Demo/ });
  await page.route("**/api/workspace", route => route.fulfill({ status: 503 }), { times: 1 });
  await switcher.click();
  const panel = page.getByRole("region", { name: "Tenant workspaces" });
  await panel.getByRole("button", { name: "Try again" }).click();
  await expect(panel.getByRole("button", { name: /South Demo/ })).toBeVisible();
  await page.getByRole("button", { name: "Expand sidebar" }).click();
  await expect(panel).toBeHidden();
  await page.setViewportSize({ width: 375, height: 700 });
  await switcher.click();
  await expect(panel).toBeInViewport({ ratio: 1 });
  await panel.getByRole("button", { name: /South Demo/ }).click();
  await expect(page.getByRole("button", { name: /Switch tenant, South Demo/ })).toBeVisible();
  await expect(page).toHaveURL(/\/dashboard$/);
});

test("an unavailable tenant leaves the selected workspace unchanged", async ({ request }) => {
  const origin = `http://localhost:${process.env.POSTGRES_GATEWAY_PORT || "8088"}`;
  const tenants = (await (await request.get(origin + "/services/data-model/v1/tenants")).json()).tenants;
  const north = tenants.find((t: { external_key: string }) => t.external_key === "open_demo_north");
  const select = (tenant: string) => request.post(origin + "/api/workspace", {
    form: { tenant }, headers: { Origin: origin }, maxRedirects: 0,
  });
  expect((await select(north.id)).headers().location).toBe("/dashboard");
  const stale = await select("00000000-0000-0000-0000-000000000000");
  expect(stale.headers().location).toBe("/tenants?error=tenant");
  expect((await request.get(`${origin}/api/cases/tenants/${north.id}/cases`)).ok()).toBe(true);
});

test("workspace scrolling does not exhaust the browser history write budget", async ({ page }) => {
  const origin = `http://localhost:${process.env.POSTGRES_GATEWAY_PORT || "8088"}`;
  const errors: string[] = [];
  page.on("pageerror", error => errors.push(error.message));
  await page.addInitScript(() => {
    const replace = history.replaceState;
    let writes = 0;
    history.replaceState = function (...args) {
      if (++writes > 100) throw new DOMException("History write limit reached", "SecurityError");
      return replace.apply(this, args);
    };
  });
  await page.goto(`${origin}/tenants`);
  await page.getByRole("button", { name: /North Demo/ }).click();
  await expect(page).toHaveURL(/\/dashboard$/);
  await page.waitForFunction(() => !!history.state?.__fraudNavigation);
  const y = await page.evaluate(async () => {
    const spacer = document.createElement("div");
    spacer.style.height = "3000px";
    document.body.append(spacer);
    for (let i = 1; i <= 130; i++) {
      window.scrollTo(0, i * 4);
      // Dispatch directly to make cadence independent of native scroll coalescing.
      window.dispatchEvent(new Event("scroll"));
      await new Promise(requestAnimationFrame);
    }
    return window.scrollY;
  });
  expect(y).toBeGreaterThan(0);
  expect(errors).toEqual([]);
  await expect.poll(() => page.evaluate(() => history.state.__fraudNavigation.scroll.y)).toBe(y);
});
