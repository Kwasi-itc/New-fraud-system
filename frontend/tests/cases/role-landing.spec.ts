import { expect, test, type BrowserContext, type Page } from "@playwright/test";

const origin = "http://127.0.0.1:3100";

test.beforeEach(async ({ request }) => { await request.get("http://127.0.0.1:3199/reset"); });

const login = (context: BrowserContext, value: string) =>
  context.addCookies([{ name: "case_test_session", value, domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);

/** Records every dashboard-section read the browser makes. */
function recordReads(page: Page) {
  const reads: string[] = [];
  page.on("request", (request) => {
    const { pathname } = new URL(request.url());
    if (pathname.startsWith("/api/decisions/") || pathname.startsWith("/api/data-model/")) reads.push(pathname);
  });
  return reads;
}

test("an investigator signs in to the case inbox, not the dashboard", async ({ page, context }) => {
  const start = await page.request.post("/api/auth/start", { headers: { Origin: origin }, maxRedirects: 0 });
  expect(start.status()).toBe(303);
  await page.goto("/api/auth/callback?state=fixture-state&code=fixture-code");
  await expect(page).toHaveURL(`${origin}/cases`);
  expect((await context.cookies()).find((cookie) => cookie.name === "case_test_session")?.value).toBe("fixture-analyst");

  // The logo goes through the same landing choice.
  await page.locator("aside").getByRole("link").filter({ has: page.locator("img") }).first().click();
  await expect(page).toHaveURL(`${origin}/cases`);
});

test("roles that can read the dashboard still land on it", async ({ page, context }) => {
  for (const session of ["fixture-admin", "fixture-platform", "fixture-anomaly-reader"]) {
    await context.clearCookies();
    await login(context, session);
    await page.goto("/");
    await expect(page).toHaveURL(`${origin}/dashboard`);
  }
  // A role with neither the dashboard nor cases lands on the first area it can open.
  await context.clearCookies();
  await login(context, "fixture-exclusion-reader");
  await page.goto("/");
  await expect(page).toHaveURL(`${origin}/training-exclusions`);
});

test("an investigator opening /dashboard directly sees plain wording and no refused reads", async ({ page, context }) => {
  await login(context, "fixture-analyst");
  const reads = recordReads(page);
  await page.goto("/dashboard");
  await expect(page.getByRole("heading", { name: "Your role doesn't include the dashboard" })).toBeVisible();
  const areas = page.getByRole("list", { name: "Areas you can open" });
  await expect(areas.getByRole("link")).toHaveText([/^Cases/, /^Screening/, /^My Account/]);
  await expect(areas.getByRole("link", { name: /^Cases/ })).toHaveAttribute("href", "/cases");
  await expect(page.getByText("Dashboard data is unavailable")).toHaveCount(0);
  await expect(page.getByText(/insufficient_permissions/)).toHaveCount(0);

  // The sidebar offers only what the role can open: the case inbox and screening, then the account.
  const navigation = page.locator("aside");
  for (const label of ["Dashboard", "Scenarios", "Lists", "Decisions", "Your Data Model"]) {
    await expect(navigation.getByRole("link", { name: label, exact: true })).toHaveCount(0);
  }
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link")).toHaveText(["Cases", "Screening"]);
  await expect(navigation.getByRole("link", { name: "My Account", exact: true })).toBeVisible();
  await page.waitForTimeout(500);
  expect(reads).toEqual([]);
});

test("a role with only decisions:read sees the decision sections and requests nothing else", async ({ page, context }) => {
  await login(context, "fixture-anomaly-reader");
  const reads = recordReads(page);
  await page.goto("/dashboard");
  await expect(page.getByRole("heading", { name: "Dashboard", exact: true })).toBeVisible();
  await expect(page.getByRole("region", { name: "Decision activity" })).toBeVisible();
  await expect(page.getByText("All decisions")).toBeVisible();
  await expect(page.getByRole("link", { name: /Review decisions/ })).toBeVisible();
  for (const hidden of ["Total scenarios", "Live scenarios", "Getting started"]) {
    await expect(page.getByText(hidden, { exact: true })).toHaveCount(0);
  }
  await expect(page.getByRole("link", { name: /Create scenario|Manage scenarios|Manage lists/ })).toHaveCount(0);

  const navigation = page.getByRole("navigation", { name: "Product navigation" });
  await expect(navigation.getByRole("link", { name: "Dashboard", exact: true })).toBeVisible();
  await expect(navigation.getByRole("link", { name: "Decisions", exact: true })).toBeVisible();
  for (const label of ["Scenarios", "Lists"]) await expect(navigation.getByRole("link", { name: label, exact: true })).toHaveCount(0);
  await expect(page.locator("aside").getByRole("link", { name: "Your Data Model", exact: true })).toHaveCount(0);

  await expect.poll(() => reads.filter((path) => path.endsWith("/dashboard/decision-activity")).length).toBe(1);
  expect(reads.filter((path) => path.startsWith("/api/data-model/") || /\/scenarios(\/|$)|\/monitor-signals\/|\/decisions\/count$/.test(path))).toEqual([]);
});

test("a refused dashboard read is described in plain words, never as a machine code", async ({ page, context }) => {
  await login(context, "fixture-platform");
  await page.route(/\/api\/decisions\/.*\/scenarios(\?.*)?$/, (route) =>
    route.fulfill({ status: 403, json: { error: { code: "insufficient_permissions", message: "insufficient_permissions" } } }));
  await page.goto("/dashboard");
  await expect(page.getByText("Dashboard data is unavailable")).toBeVisible();
  await expect(page.getByText("Your role doesn't include this information.")).toBeVisible();
  await expect(page.getByText(/insufficient_permissions/)).toHaveCount(0);
});

test("Cases and Screening links appear only for roles that can open them", async ({ page, context }) => {
  const navigation = page.getByRole("navigation", { name: "Product navigation" });
  const expectations: [string, string, boolean, boolean][] = [
    // session, a page it can open, shows Cases, shows Screening
    ["fixture-admin", "/dashboard", true, true],
    ["fixture-monitor-reader", "/monitors", true, false],
    ["fixture-platform", "/dashboard", false, false],
    ["fixture-exclusion-reader", "/training-exclusions", false, false],
  ];
  for (const [session, path, cases, screening] of expectations) {
    await context.clearCookies();
    await login(context, session);
    await page.goto(path);
    await expect(navigation).toBeVisible();
    await expect(navigation.getByRole("link", { name: "Cases", exact: true })).toHaveCount(cases ? 1 : 0);
    await expect(navigation.getByRole("link", { name: "Screening", exact: true })).toHaveCount(screening ? 1 : 0);
  }
  // Within the Workspace group, Cases and Screening follow the dashboard, before detection.
  await context.clearCookies();
  await login(context, "fixture-admin");
  await page.goto("/dashboard");
  const labels = await navigation.getByRole("link").allTextContents();
  expect(labels.slice(0, 4)).toEqual(["Dashboard", "Cases", "Screening", "Scenarios"]);
});

test("an investigator opens Cases and Screening from the sidebar without refused requests", async ({ page, context }) => {
  await login(context, "fixture-analyst");
  const refused: string[] = [];
  page.on("response", (response) => {
    const { pathname } = new URL(response.url());
    if (pathname.startsWith("/api/") && [401, 403].includes(response.status())) refused.push(`${response.status()} ${pathname}`);
  });
  await page.goto("/cases");
  const navigation = page.getByRole("navigation", { name: "Product navigation" });
  await navigation.getByRole("link", { name: "Screening", exact: true }).click();
  await expect(page).toHaveURL(/\/screening-search$/);
  await expect(page.getByRole("heading", { name: "Watchlist & Sanctions Search" })).toBeVisible();
  // Private lists need private-lists:read, which an investigator does not hold.
  await expect(page.getByRole("link", { name: "Private lists" })).toHaveCount(0);
  await page.getByRole("link", { name: "Search history" }).click();
  await expect(page).toHaveURL(/\/screening-search\/history$/);
  await expect(page.getByRole("link", { name: "Private lists" })).toHaveCount(0);
  await navigation.getByRole("link", { name: "Cases", exact: true }).click();
  await expect(page).toHaveURL(/\/cases$/);
  await page.waitForLoadState("networkidle");
  expect(refused).toEqual([]);

  // Typed directly, the private lists page says so in plain words.
  await page.goto("/screening-search/lists");
  await expect(page.getByRole("alert").filter({ hasText: "Your role doesn't include private screening lists." })).toBeVisible();
});

test("an administrator's screening pages link to private lists", async ({ page, context }) => {
  await login(context, "fixture-admin");
  await page.goto("/screening-search");
  await expect(page.getByRole("link", { name: "Private lists" })).toBeVisible();
});
