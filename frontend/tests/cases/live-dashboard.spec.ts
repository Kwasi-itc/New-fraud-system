import { expect, test, type BrowserContext, type Page } from "@playwright/test";

// The live dashboard (components/dashboard/live-operations.tsx) against the
// dashboard fixture (tests/cases/dashboard-fixture.mjs) and the monitor
// fixture's signal summary.

const tenant = "11111111-1111-4111-8111-111111111111";
const scenario = "88888888-8888-4888-8888-888888888888";

test.beforeEach(async ({ request }) => { await request.get("http://127.0.0.1:3199/reset"); });

const login = (context: BrowserContext, value: string) =>
  context.addCookies([{ name: "case_test_session", value, domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);

/** One published scenario, so a role that reads scenarios gets the operations view rather than setup. */
async function liveScenario(page: Page, live = true) {
  await page.route(/\/api\/decisions\/tenants\/[^/]+\/scenarios(\?.*)?$/, (route) =>
    route.fulfill({ json: { scenarios: [{ id: scenario, tenant_id: tenant, name: "Card payments", trigger_object_type: "payment", created_at: "2026-01-01T00:00:00Z", ...(live ? { live_iteration_id: scenario } : {}) }] } }));
}

/** The dashboard's own reads, as the browser sends them. */
function recordDashboardReads(page: Page) {
  const reads: string[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (/\/dashboard\/decision-activity$|\/monitor-signals\/summary$|\/case-counts$/.test(url.pathname)) reads.push(url.pathname + url.search);
  });
  return {
    reads,
    activity: () => reads.filter((path) => path.includes("/dashboard/decision-activity")),
    monitors: () => reads.filter((path) => path.endsWith("/monitor-signals/summary")),
    cases: () => reads.filter((path) => path.endsWith("/case-counts")),
  };
}

async function setVisibility(page: Page, state: "hidden" | "visible") {
  await page.evaluate((value) => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => value });
    Object.defineProperty(document, "hidden", { configurable: true, get: () => value === "hidden" });
    document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
  }, state);
}

test("full access: activity, totals, top rules, anomaly bins, open signals and cases, latency and last decision", async ({ page, context }) => {
  await login(context, "fixture-admin");
  await liveScenario(page);
  const reads = recordDashboardReads(page);
  await page.goto("/dashboard");

  const activity = page.getByRole("region", { name: "Decision activity" });
  await expect(activity).toBeVisible();
  await expect(activity.getByRole("radio", { name: "1 hour" })).toBeChecked();
  await expect(activity.getByText("in 2-minute buckets")).toBeVisible();
  const totals = activity.getByRole("list", { name: "Outcome totals in this window" });
  await expect(totals.getByText("All decisions")).toBeVisible();
  await expect(totals.getByRole("link", { name: /Approved/ })).toHaveAttribute("href", "/detection?tab=Decisions&outcome=approve");
  // The timeline has a text alternative and the same figures as a table, one row per bucket.
  await expect(activity.getByRole("img", { name: /^Decisions per 2-minute bucket from .* in total/ })).toBeVisible();
  await activity.getByText("Show decisions per bucket as a table").click();
  await expect(activity.getByRole("table").getByRole("row")).toHaveCount(31);
  await expect(page.getByTestId("last-decision")).toHaveText(/Last decision (1|2) min ago/);

  const rules = page.getByRole("region", { name: "Top triggered rules" });
  await expect(rules.getByRole("listitem")).toHaveCount(2);
  await expect(rules.getByRole("listitem").first()).toContainText("High amount");
  await expect(rules.getByRole("listitem").first()).toContainText("87 matches");
  const anomaly = page.getByRole("region", { name: "Anomaly score distribution" });
  await expect(anomaly.getByRole("img", { name: /0–10: 40, 10–20: 60/ })).toBeVisible();

  await expect(page.getByTestId("open-monitor-signals")).toHaveText(/^\d+\+?$/);
  await expect(page.getByTestId("open-cases")).toHaveText("17");
  await expect(page.getByRole("link", { name: "Open cases" })).toHaveAttribute("href", "/cases");
  await expect(page.getByTestId("latency-not-recorded")).toContainText("does not store how long each decision took");

  // Each window is its own bounded read.
  await activity.getByText("15 min", { exact: true }).click();
  await expect(activity.getByText("in 1-minute buckets")).toBeVisible();
  await expect.poll(() => reads.activity()).toEqual([
    `/api/decisions/tenants/${tenant}/dashboard/decision-activity?window=1h`,
    `/api/decisions/tenants/${tenant}/dashboard/decision-activity?window=15m`,
  ]);
  await activity.getByText("24 hours", { exact: true }).click();
  await expect(activity.getByText("in 30-minute buckets")).toBeVisible();
  expect(reads.monitors()).toHaveLength(1);
  expect(reads.cases()).toHaveLength(1);
});

for (const session of ["fixture-anomaly-reader", "fixture-platform"]) {
  test(`partial access (${session}): decision activity only, no monitor or case reads`, async ({ page, context }) => {
    await login(context, session);
    await liveScenario(page);
    const reads = recordDashboardReads(page);
    await page.goto("/dashboard");
    await expect(page.getByRole("region", { name: "Decision activity" })).toBeVisible();
    await expect(page.getByRole("region", { name: "Top triggered rules" })).toBeVisible();
    await expect(page.getByTestId("latency-not-recorded")).toBeVisible();
    await expect(page.getByText("Open monitor signals")).toHaveCount(0);
    await expect(page.getByText("Open cases", { exact: true })).toHaveCount(0);
    await page.waitForTimeout(500);
    expect(reads.activity()).toHaveLength(1);
    expect(reads.monitors()).toEqual([]);
    expect(reads.cases()).toEqual([]);
  });
}

test("a role without decisions:read is not shown the dashboard and makes no dashboard reads", async ({ page, context }) => {
  await login(context, "fixture-analyst");
  const reads = recordDashboardReads(page);
  await page.goto("/dashboard");
  await expect(page.getByRole("heading", { name: "Your role doesn't include the dashboard" })).toBeVisible();
  await page.waitForTimeout(500);
  expect(reads.reads).toEqual([]);
});

test("an empty workspace says so instead of drawing empty charts", async ({ page, context, request }) => {
  await request.get("http://127.0.0.1:3199/fixture/dashboard?mode=empty");
  await login(context, "fixture-anomaly-reader");
  await page.goto("/dashboard");
  await expect(page.getByTestId("last-decision")).toHaveText("No decision has been recorded yet.");
  await expect(page.getByText("No rule matched in this window.")).toBeVisible();
  await expect(page.getByText("No decision in this window carried an anomaly score.")).toBeVisible();
});

test("auto-refresh pauses while the tab is hidden and refreshes once on return", async ({ page, context }) => {
  await login(context, "fixture-anomaly-reader");
  const reads = recordDashboardReads(page);
  await page.clock.install();
  await page.goto("/dashboard");
  await expect(page.getByRole("region", { name: "Decision activity" })).toBeVisible();
  await expect.poll(() => reads.activity().length).toBe(1);

  // The 1-hour window refreshes every minute while visible.
  await page.clock.fastForward(61_000);
  await expect.poll(() => reads.activity().length).toBe(2);

  await setVisibility(page, "hidden");
  await expect(page.getByTestId("decision-activity-freshness")).toContainText("auto-refresh paused while this tab is hidden");
  await page.clock.fastForward(5 * 60_000);
  await page.waitForTimeout(500);
  expect(reads.activity()).toHaveLength(2);

  // Back in view: one read, because the figures are older than the interval; then the normal interval.
  await setVisibility(page, "visible");
  await expect.poll(() => reads.activity().length).toBe(3);
  await expect(page.getByTestId("decision-activity-freshness")).not.toContainText("paused");
  await page.waitForTimeout(500);
  expect(reads.activity()).toHaveLength(3);
  await page.clock.fastForward(61_000);
  await expect.poll(() => reads.activity().length).toBe(4);
});

test("a failing refresh keeps the last figures, shows their age, and backs off without retrying", async ({ page, context }) => {
  await login(context, "fixture-anomaly-reader");
  let failing = false;
  let served = 0;
  await page.route(/\/api\/decisions\/tenants\/[^/]+\/dashboard\/decision-activity/, async (route) => {
    served += 1;
    if (failing) return route.fulfill({ status: 503, json: { error: { code: "dashboard_unavailable", message: "dashboard data is temporarily unavailable" } } });
    return route.continue();
  });
  await page.clock.install();
  await page.goto("/dashboard");
  const activity = page.getByRole("region", { name: "Decision activity" });
  await expect(activity.getByText("All decisions")).toBeVisible();
  expect(served).toBe(1);

  failing = true;
  await page.clock.fastForward(61_000);
  await expect.poll(() => served).toBe(2);
  const notice = activity.getByRole("status");
  await expect(notice).toContainText("Decision activity is temporarily unavailable.");
  await expect(notice).toContainText(/Showing figures from .*\(1 min ago\)/);
  await expect(page.getByTestId("decision-activity-freshness")).toContainText("retrying in about 2 min");
  // The figures stay on screen.
  await expect(activity.getByText("All decisions")).toBeVisible();

  // No retry storm: nothing more until the doubled interval has passed.
  await page.clock.fastForward(90_000);
  await page.waitForTimeout(500);
  expect(served).toBe(2);
  await page.clock.fastForward(40_000);
  await expect.poll(() => served).toBe(3);
  await expect(page.getByTestId("decision-activity-freshness")).toContainText("retrying in about 4 min");

  // Recovery restores the normal interval and clears the notice.
  failing = false;
  await page.clock.fastForward(241_000);
  await expect.poll(() => served).toBe(4);
  await expect(notice).toHaveCount(0);
  await expect(page.getByTestId("decision-activity-freshness")).toContainText("Updated 0 s ago");
});

test("the setup checklist offers starter rule packs to roles that can write scenarios", async ({ page, context }) => {
  await page.route("**/api/data-model/**", (route) => route.fulfill({ json: { data_model: { tables: {} } } }));
  await page.route(/\/api\/decisions\/tenants\/[^/]+\/scenarios(\?.*)?$/, (route) => route.fulfill({ json: { scenarios: [] } }));
  await login(context, "fixture-admin");
  await page.goto("/dashboard");
  await expect(page.getByRole("heading", { name: "Getting started", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Start from a starter rule pack" })).toBeVisible();
  await expect(page.getByRole("link", { name: "Browse rule packs" })).toHaveAttribute("href", "/detection/rule-packs");
  await expect(page.getByText("0 of 4 complete")).toBeVisible();

  await context.clearCookies();
  await login(context, "fixture-platform");
  await page.goto("/dashboard");
  await expect(page.getByRole("heading", { name: "Getting started", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Start from a starter rule pack" })).toHaveCount(0);
});
