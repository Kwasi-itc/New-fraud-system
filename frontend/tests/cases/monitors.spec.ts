import { expect, test, type BrowserContext, type Page } from "@playwright/test";

// The monitors API is served by tests/cases/monitor-fixture.mjs through the
// real BFF proxy (/api/decisions), so these tests exercise the forwarded user
// token, the engine's capability checks, expected_version conflicts, keyset
// paging, structured validation errors (error.details.fields) and the
// asynchronous replay jobs (submit with Idempotency-Key, poll, page, cancel).

const fixture = "http://127.0.0.1:3199";
const tenant = "11111111-1111-4111-8111-111111111111";
// Identifiers seeded by tests/cases/monitor-fixture.mjs.
const ids = {
  payoutsRollup: "c1000000-0000-4000-8000-000000000001",
  requestsRollup: "c1000000-0000-4000-8000-000000000002",
  monitor: "c2000000-0000-4000-8000-000000000001",
  detectionSignal: "c3000000-0000-4000-8000-000000000001",
  operationalSignal: "c3000000-0000-4000-8000-000000000002",
  resolvedSignal: "c3000000-0000-4000-8000-000000000003",
  revisedSignal: "c3000000-0000-4000-8000-000000000004",
  lookupsRollup: "c1000000-0000-4000-8000-000000000004",
  inbox: "22222222-2222-4222-8222-222222222222",
  caseId: "33333333-3333-4333-8333-333333333333",
};
const monitorsApi = `/api/decisions/tenants/${tenant}/monitors`;
const replaysApi = `/api/decisions/tenants/${tenant}/monitor-replays`;
const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
/** A replay job runs to completion within a few 1.5 s polls of the fixture. */
const JOB_TIMEOUT = { timeout: 15000 };

async function signIn(context: BrowserContext, session: string) {
  await context.addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}

test.beforeEach(async ({ request }) => {
  await request.get(`${fixture}/reset`);
});

async function fillThresholdMonitor(page: Page, name: string, threshold = "25") {
  await page.getByRole("textbox", { name: "Monitor name" }).fill(name);
  await page.getByRole("combobox", { name: "Rollup definition" }).selectOption(ids.payoutsRollup);
  await page.getByRole("combobox", { name: "Filter partition mode" }).selectOption("in");
  await page.getByRole("textbox", { name: "Filter partition values" }).fill("insufficient_funds");
  await page.getByRole("spinbutton", { name: "Window minutes" }).fill("60");
  await page.getByRole("combobox", { name: "Step minutes" }).selectOption("15");
  await page.getByRole("combobox", { name: "Threshold operator" }).selectOption(">=");
  await page.getByRole("textbox", { name: "Threshold value" }).fill(threshold);
}

test("an author creates a threshold monitor with a case route and sees it summarised", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors");
  await page.getByRole("link", { name: "New monitor" }).click();
  await expect(page.getByRole("heading", { name: "New monitor", level: 1 })).toBeVisible();

  // Client validation points at the fields before anything is sent.
  await page.getByRole("button", { name: "Create monitor" }).click();
  await expect(page.getByRole("alert", { name: "Form errors" })).toBeVisible();
  await expect(page.getByText("Start with a lowercase letter")).toBeVisible();
  await expect(page.getByText("Choose a rollup definition.")).toBeVisible();

  await fillThresholdMonitor(page, "merchant_payout_failures");
  await page.getByRole("textbox", { name: "Monitor description" }).fill("Payout failures per merchant");
  await page.getByRole("combobox", { name: "Monitor severity" }).selectOption("high");
  await page.getByRole("button", { name: "Add suppression window" }).click();
  await page.getByRole("checkbox", { name: "Suppression window 1 sat" }).check();
  await page.getByRole("textbox", { name: "Suppression window 1 start" }).fill("22:00");
  await page.getByRole("textbox", { name: "Suppression window 1 end" }).fill("02:00");
  await page.getByRole("checkbox", { name: "Open cases for detection signals" }).check();
  await page.getByRole("combobox", { name: "Case inbox" }).selectOption(ids.inbox);
  await page.getByRole("textbox", { name: "Case title template" }).fill("Payout failures: {group}");
  await expect(page.getByRole("list", { name: "Monitor summary" })).toContainText("reaches 25");

  const created = page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname === monitorsApi);
  await page.getByRole("button", { name: "Create monitor" }).click();
  expect((await created).postDataJSON()).toEqual({
    name: "merchant_payout_failures",
    description: "Payout failures per merchant",
    severity: "high",
    enabled: true,
    spec: {
      kind: "threshold",
      source: { type: "rollup", rollup_definition_id: ids.payoutsRollup, population: "all_activity" },
      group_by: "group",
      metric: { aggregate: "count", filter: { partitions: { in: ["insufficient_funds"] } } },
      window: { minutes: 60, step_minutes: 15, settle_seconds: 300 },
      confirmation: { consecutive_windows: 1, resolve_after_windows: 3, update_cooldown_minutes: 0 },
      max_groups: 1000,
      threshold: { operator: ">=", value: 25 },
      suppression_windows: [{ days: ["sat"], start: "22:00", end: "02:00" }],
      case: { inbox_id: ids.inbox, title_template: "Payout failures: {group}" },
    },
  });
  await expect(page.getByRole("heading", { name: "merchant_payout_failures", level: 1 })).toBeVisible();
  const summary = page.getByRole("list", { name: "Monitor summary" });
  await expect(summary).toContainText("for each merchant_id over the last 1 hour");
  await expect(summary).toContainText("failure_reason is \"insufficient_funds\"");
  await expect(summary).toContainText("Suppressed every Sat from 22:00 to 02:00 UTC");
  await expect(summary).toContainText("Detection signals open or update one case per group");
});

test("an author creates a change-point monitor on decision counts with the documented defaults", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  await page.getByRole("textbox", { name: "Monitor name" }).fill("declines_per_scenario");
  await page.getByRole("radio", { name: "Decision counts" }).check();
  await expect(page.getByText("Decision counts are not aggregated yet.")).toBeVisible();
  // Decision counts have no population: the choice is not offered and not sent.
  await expect(page.getByRole("radio", { name: /Count all activity/ })).toHaveCount(0);
  await page.getByRole("combobox", { name: "Grouping" }).selectOption("scenario");
  await page.getByRole("group", { name: "Filter outcomes" }).getByRole("checkbox", { name: "Decline" }).check();
  await page.getByRole("radio", { name: "Change-point test (seasonal)" }).check();
  await expect(page.getByRole("spinbutton", { name: "Window minutes" })).toBeDisabled();
  await expect(page.getByRole("textbox", { name: "Baseline weeks" })).toHaveValue("8");
  await expect(page.getByRole("textbox", { name: "z threshold" })).toHaveValue("4");
  await page.getByRole("textbox", { name: "Baseline weeks" }).fill("3");
  await expect(page.getByText("A whole number of weeks from 4 to 12.")).toHaveCount(0);
  await page.getByRole("button", { name: "Create monitor" }).click();
  await expect(page.getByText("A whole number of weeks from 4 to 12.")).toBeVisible();
  await page.getByRole("textbox", { name: "Baseline weeks" }).fill("8");

  const created = page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname === monitorsApi);
  await page.getByRole("button", { name: "Create monitor" }).click();
  const body = (await created).postDataJSON();
  expect(body.spec).toEqual({
    kind: "change_point",
    source: { type: "decision_counts" },
    group_by: "scenario",
    metric: { aggregate: "count", filter: { outcomes: ["decline"] } },
    window: { minutes: 60, step_minutes: 60, settle_seconds: 300 },
    confirmation: { consecutive_windows: 2, resolve_after_windows: 3, update_cooldown_minutes: 0 },
    max_groups: 1000,
    change_point: { baseline_weeks: 8, min_baseline_points: 4, z_threshold: 4, direction: "up", min_observed: 0, min_abs_change: 0, scale_floor_fraction: 0.1 },
  });
  await expect(page.getByRole("heading", { name: "declines_per_scenario", level: 1 })).toBeVisible();
  await expect(page.getByRole("list", { name: "Monitor summary" })).toContainText("rises at least 4 robust standard deviations away from the same hour of the week over the previous 8 weeks");
});

test("server validation errors are shown on the field they name", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  await fillThresholdMonitor(page, "payout_failures_per_merchant");
  const taken = page.waitForResponse((response) => response.request().method() === "POST" && new URL(response.url()).pathname === monitorsApi);
  await page.getByRole("button", { name: "Create monitor" }).click();
  expect((await taken).status()).toBe(409);
  await expect(page.locator("#monitor-field-name")).toContainText('a monitor named "payout_failures_per_merchant" already exists');

  await page.getByRole("textbox", { name: "Monitor name" }).fill("client_mix");
  await page.getByRole("combobox", { name: "Rollup definition" }).selectOption(ids.requestsRollup);
  await page.getByRole("combobox", { name: "Filter partition mode" }).selectOption("in");
  await page.getByRole("textbox", { name: "Filter partition values" }).fill("scripted-client");
  await request.get(`${fixture}/fixture/monitors/drop-rollup?id=${ids.requestsRollup}`);
  const rejected = page.waitForResponse((response) => response.request().method() === "POST" && new URL(response.url()).pathname === monitorsApi);
  await page.getByRole("button", { name: "Create monitor" }).click();
  expect((await rejected).status()).toBe(400);
  await expect(page.locator("#monitor-field-source")).toContainText("source.rollup_definition_id names no rollup definition of the tenant");
  // The error locates the field structurally (MonitorError details.fields).
  const body = await (await rejected).json();
  expect(body.error.details.fields).toEqual([{ path: "spec.source.rollup_definition_id", code: "not_found", message: "source.rollup_definition_id names no rollup definition of the tenant" }]);
});

test("a settle delay under 60 seconds is refused before saving", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  await fillThresholdMonitor(page, "fast_settle");
  await expect(page.getByText("Wait for late data: 60–3600 seconds (default 300).")).toBeVisible();
  await page.getByRole("textbox", { name: "Settle seconds" }).fill("30");
  await page.getByRole("button", { name: "Create monitor" }).click();
  await expect(page.locator("#monitor-field-window-settle-seconds")).toContainText("Whole seconds from 60 to 3600");
});

test("save-time case route errors are shown on the inbox", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}/edit`);
  await expect(page.getByRole("combobox", { name: "Case inbox" })).toHaveValue(ids.inbox);
  for (const [query, text, code] of [
    ["status=inactive", "This inbox is not active.", "inactive"],
    ["status=missing", "This inbox does not exist in this workspace.", "not_found"],
  ] as const) {
    await request.get(`${fixture}/fixture/monitors/inbox?${query}`);
    const saved = page.waitForResponse((item) => item.request().method() === "PUT");
    await page.getByRole("button", { name: "Save changes" }).click();
    const response = await saved;
    expect(response.status()).toBe(400);
    expect((await response.json()).error.details.fields[0]).toMatchObject({ path: "spec.case.inbox_id", code });
    await expect(page.locator("#monitor-field-case-inbox-id")).toContainText(text);
  }
  // An administrator holding cases:access-all may route to an inbox they are not a member of.
  await request.get(`${fixture}/fixture/monitors/inbox?status=active&member=false`);
  const saved = page.waitForResponse((item) => item.request().method() === "PUT");
  await page.getByRole("button", { name: "Save changes" }).click();
  expect((await saved).status()).toBe(200);
});

test("a lookup-count rollup offers counts only", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  await page.getByRole("combobox", { name: "Rollup definition" }).selectOption(ids.lookupsRollup);
  await expect(page.getByText("lookup counts only (sum and mean are not available)")).toBeVisible();
  const metric = page.getByRole("combobox", { name: "Metric" });
  await expect(metric.locator("option[value=sum]")).toHaveCount(0);
  await expect(metric.locator("option[value=mean]")).toHaveCount(0);
});

test("starting from an example fills a neutral catalogue shape", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  await page.getByRole("combobox", { name: "Example monitor" }).selectOption("failures_across_groups");
  await page.getByRole("button", { name: "Use example" }).click();
  await expect(page.getByRole("textbox", { name: "Monitor name" })).toHaveValue("failures_across_groups");
  await expect(page.getByRole("combobox", { name: "Grouping" })).toHaveValue("none");
  await expect(page.getByRole("textbox", { name: "Threshold value" })).toHaveValue("3");
  // The example has no source: the author picks the tenant's rollup.
  await expect(page.getByRole("combobox", { name: "Rollup definition" })).toHaveValue("");
  await page.getByRole("combobox", { name: "Rollup definition" }).selectOption(ids.payoutsRollup);
  await expect(page.getByRole("combobox", { name: "Metric" })).toHaveValue("distinct_groups");
  await expect(page.getByRole("textbox", { name: "Filter partition values" })).toHaveValue("insufficient_funds");
  await expect(page.getByRole("list", { name: "Monitor summary" })).toContainText("the number of merchant_id values with at least 1 matching row");
});

test("saving over a stale version warns and reloads the latest definition", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}/edit`);
  await expect(page.getByRole("textbox", { name: "Threshold value" })).toHaveValue("20");
  await request.get(`${fixture}/fixture/monitors/bump?name=payout_failures_per_merchant`);
  await page.getByRole("textbox", { name: "Threshold value" }).fill("30");
  const conflict = page.waitForResponse((response) => response.request().method() === "PUT");
  await page.getByRole("button", { name: "Save changes" }).click();
  const response = await conflict;
  expect(response.status()).toBe(409);
  expect(response.request().postDataJSON().expected_version).toBe(1);
  await expect(page.getByRole("note", { name: "Monitor changed" })).toContainText("the form now shows version 2");
  await expect(page.getByRole("textbox", { name: "Threshold value" })).toHaveValue("20");

  await page.getByRole("textbox", { name: "Threshold value" }).fill("30");
  const saved = page.waitForRequest((item) => item.method() === "PUT");
  await page.getByRole("button", { name: "Save changes" }).click();
  const body = (await saved).postDataJSON();
  expect(body.expected_version).toBe(2);
  expect(body.spec.threshold).toEqual({ operator: ">=", value: 30 });
  expect(body).not.toHaveProperty("enabled");
  await expect(page.getByRole("heading", { name: "payout_failures_per_merchant", level: 1 })).toBeVisible();
  await expect(page.getByRole("list", { name: "Monitor summary" })).toContainText("reaches 30");
});

test("an author disables, enables and archives a monitor with expected versions", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}`);
  await expect(page.getByRole("table", { name: "Evaluations" })).toContainText("Suppressed");
  await expect(page.getByRole("table", { name: "Evaluations" })).toContainText("Skipped (gap)");
  await expect(page.getByRole("table", { name: "Evaluations" })).toContainText("Group cap hit");
  await expect(page.getByRole("region", { name: "Evaluation state" })).toContainText("waits so it is evaluated once");

  const disable = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith(`/monitors/${ids.monitor}/disable`));
  await page.getByRole("button", { name: "Disable" }).click();
  expect((await disable).postDataJSON()).toEqual({ expected_version: 1 });
  const enable = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith("/enable"));
  await page.getByRole("button", { name: "Enable" }).click();
  expect((await enable).postDataJSON()).toEqual({ expected_version: 2 });
  await expect(page.getByRole("button", { name: "Disable" })).toBeVisible();
  // The action stays pending until its follow-up monitor refetch settles; bumping
  // before then lets that refetch pick up the bumped version and defeats the check.
  await expect(page.getByRole("button", { name: "Disable" })).toBeEnabled();

  // A stale status change is refused and the latest version reloads.
  await request.get(`${fixture}/fixture/monitors/bump?name=payout_failures_per_merchant`);
  const stale = page.waitForResponse((item) => item.url().endsWith("/disable"));
  await page.getByRole("button", { name: "Disable" }).click();
  expect((await stale).status()).toBe(409);
  await expect(page.getByRole("note", { name: "Monitor changed" })).toBeVisible();
  await expect(page.getByText("(changed elsewhere)")).toBeVisible();

  await page.getByRole("button", { name: "Archive" }).click();
  const archive = page.waitForRequest((item) => item.method() === "DELETE");
  await page.getByRole("group", { name: "Confirm archive" }).getByRole("button", { name: "Archive monitor" }).click();
  expect((await archive).postDataJSON()).toEqual({ expected_version: 4 });
  await expect(page.getByRole("link", { name: "Edit" })).toHaveCount(0);
  await expect(page.getByRole("region", { name: "Evaluation state" })).toContainText("Archived");
});

test("a dry-run is queued as a job, shows progress and pages its windows and events", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  await fillThresholdMonitor(page, "dry_run_candidate", "10");
  await page.getByRole("textbox", { name: "Max groups" }).fill("2");
  await expect(page.getByText("Replay reads current rollup data")).toBeVisible();

  await page.getByLabel("Backtest from").fill("2026-11-01T00:00");
  await page.getByLabel("Backtest to").fill("2026-11-30T00:00");
  await expect(page.getByText("A replay may cover at most 1,000 windows (this one covers 2,784)")).toBeVisible();
  await expect(page.getByRole("button", { name: "Run dry-run" })).toBeDisabled();

  await page.getByLabel("Backtest from").fill("2026-11-20T00:00");
  const dryRun = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith("/monitors/dry-run"));
  const accepted = page.waitForResponse((item) => item.request().method() === "POST" && item.url().endsWith("/monitors/dry-run"));
  await page.getByRole("button", { name: "Run dry-run" }).click();
  const request = await dryRun;
  const body = request.postDataJSON();
  expect(body.from).toBe("2026-11-20T00:00:00.000Z");
  expect(body.to).toBe("2026-11-30T00:00:00.000Z");
  expect(body.spec.max_groups).toBe(2);
  expect(request.headers()["idempotency-key"]).toMatch(UUID_V4);
  const response = await accepted;
  expect(response.status()).toBe(202);
  const job = await response.json();
  // The job id is kept in the URL so a reload resumes the job.
  await expect(page).toHaveURL(new RegExp(`\\?replay=${job.id}$`));
  await expect(page.getByRole("region", { name: "Backtest job" })).toContainText("Dry-run");

  const result = page.getByRole("region", { name: "Backtest result" });
  await expect(result).toContainText("960 of 960", JOB_TIMEOUT);
  await expect(page.getByRole("region", { name: "Backtest job" })).toContainText("Finished");
  await expect(page.getByRole("note", { name: "Group cap reached" })).toContainText("Of the first 200 loaded windows: 200 windows hit max groups");
  await expect(page.getByRole("img", { name: /Replay timeline/ })).toBeVisible();
  const events = page.getByRole("table", { name: "Backtest events" });
  await expect(events).toContainText("merchant-a");
  await expect(events).toContainText("Opened");
  await expect(events).toContainText("threshold 10");
  await expect(page.getByRole("list", { name: "Replay notes" })).toContainText("stores nothing and delivers nothing");
  await expect(page.getByRole("note", { name: "Events truncated" })).toHaveCount(0);

  // Events are paged (100 at a time) with the returned cursor.
  await expect(events.locator("tbody tr")).toHaveCount(100);
  const more = page.waitForRequest((item) => new URL(item.url()).pathname === `${replaysApi}/${job.id}/events` && new URL(item.url()).searchParams.has("cursor"));
  await result.getByRole("button", { name: "Load more" }).first().click();
  await more;
  await expect(events.locator("tbody tr")).toHaveCount(200);
});

test("a saved monitor replays its definition, resumes after reload, and lists recent replays", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}`);
  await page.getByRole("link", { name: "Replay" }).click();
  await expect(page.getByRole("heading", { name: "Replay payout_failures_per_merchant", level: 1 })).toBeVisible();
  await expect(page.getByText("No replay of this monitor in the last 24 hours.")).toBeVisible();
  await page.getByLabel("Backtest from").fill("2026-11-27T00:00");
  await page.getByLabel("Backtest to").fill("2026-11-28T00:00");
  const replay = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith(`/monitors/${ids.monitor}/replay`));
  await page.getByRole("button", { name: "Run replay" }).click();
  // Without a proposed change the saved spec is replayed.
  expect((await replay).postDataJSON()).toEqual({ from: "2026-11-27T00:00:00.000Z", to: "2026-11-28T00:00:00.000Z" });
  await expect(page).toHaveURL(/\?replay=[0-9a-f-]{36}$/);
  await page.reload();
  await expect(page.getByRole("region", { name: "Backtest job" })).toContainText("Replay of version 1");
  await expect(page.getByRole("table", { name: "Backtest events" })).toContainText("Would be sent", JOB_TIMEOUT);
  const recent = page.getByRole("list", { name: "Recent replays" });
  await expect(recent).toContainText("Finished");
  await expect(recent).toContainText("Shown above");
});

test("a running replay shows progress and can be cancelled; partial results remain", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/monitors/replay-mode?mode=hold`);
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}/replay`);
  await page.getByLabel("Backtest from").fill("2026-11-27T00:00");
  await page.getByLabel("Backtest to").fill("2026-11-28T00:00");
  await page.getByRole("button", { name: "Run replay" }).click();
  const job = page.getByRole("region", { name: "Backtest job" });
  await expect(job).toContainText("Running", JOB_TIMEOUT);
  await expect(page.getByRole("progressbar", { name: "Replay progress" })).toHaveAttribute("aria-valuetext", "48 of 96 windows");
  const cancel = page.waitForRequest((item) => item.method() === "POST" && item.url().endsWith("/cancel"));
  await job.getByRole("button", { name: "Cancel replay" }).click();
  expect((await cancel).postData()).toBeNull();
  await expect(job).toContainText("Cancelled", JOB_TIMEOUT);
  await expect(page.getByRole("note", { name: "Replay cancelled" })).toContainText("of 96 windows");
  await expect(page.getByRole("region", { name: "Backtest result" })).toContainText("Signal totals are reported only for a replay that finished");
});

test("a failed replay reports the engine's error code", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/monitors/replay-mode?mode=fail`);
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}/replay`);
  await page.getByLabel("Backtest from").fill("2026-11-27T00:00");
  await page.getByLabel("Backtest to").fill("2026-11-28T00:00");
  await page.getByRole("button", { name: "Run replay" }).click();
  await expect(page.getByRole("alert", { name: "Replay failed" })).toContainText("failed after 3 attempts (replay_failed): reading rollup buckets failed", JOB_TIMEOUT);
});

test("replay submissions handle the active-job limit, key conflicts and retries", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}/replay`);
  await page.getByLabel("Backtest from").fill("2026-11-27T00:00");
  await page.getByLabel("Backtest to").fill("2026-11-28T00:00");

  // A server failure keeps the key, so the retry cannot queue a second job.
  const keys: string[] = [];
  let failNext = true;
  await page.route(`**${monitorsApi}/${ids.monitor}/replay`, async (route) => {
    keys.push(route.request().headers()["idempotency-key"]);
    if (failNext) { failNext = false; return route.fulfill({ status: 503, json: { error: { code: "unavailable", message: "decision engine unavailable" } } }); }
    return route.fulfill({ status: 409, json: { error: { code: "idempotency_conflict", message: "Idempotency-Key was already used for a different replay request" } } });
  });
  await page.getByRole("button", { name: "Run replay" }).click();
  await expect(page.getByRole("alert", { name: "Backtest not queued" })).toContainText("decision engine unavailable");
  await page.getByRole("button", { name: "Run replay" }).click();
  await expect(page.getByRole("alert", { name: "Backtest not queued" })).toContainText("key was already used for a different request");
  expect(keys).toHaveLength(2);
  expect(keys[0]).toBe(keys[1]);
  await page.unroute(`**${monitorsApi}/${ids.monitor}/replay`);

  // Four queued or running jobs fill the tenant's budget: 429 replay_limit.
  await request.get(`${fixture}/fixture/monitors/fill-replays`);
  const limited = page.waitForResponse((item) => item.request().method() === "POST" && item.url().endsWith("/replay"));
  await page.getByRole("button", { name: "Run replay" }).click();
  const response = await limited;
  expect(response.status()).toBe(429);
  expect(response.request().headers()["idempotency-key"]).not.toBe(keys[0]);
  await expect(page.getByRole("alert", { name: "Backtest not queued" })).toContainText("maximum number of queued or running replays");

  // Period errors the engine finds locate the from/to field: windows ending
  // within the settle delay of now are left out, so a period starting this
  // minute (later than now minus any allowed settle delay, at least 60 s) has
  // no complete window yet.
  const local = (ms: number) => new Date(ms).toISOString().slice(0, 16);
  await page.getByLabel("Backtest from").fill(local(Date.now()));
  await page.getByLabel("Backtest to").fill(local(Date.now() + 2 * 3600000));
  const tooShort = page.waitForResponse((item) => item.request().method() === "POST" && item.url().endsWith("/replay"));
  await page.getByRole("button", { name: "Run replay" }).click();
  expect((await tooShort).status()).toBe(400);
  await expect(page.locator("#backtest-error")).toContainText("no complete window ends in (from, to]");
});

test("evaluations and observations show late-data revisions", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}`);
  const revision = page.getByRole("table", { name: "Evaluations" }).getByLabel("Evaluation revision");
  await expect(revision).toContainText("1 revision");
  await expect(revision).toContainText("Ingestion changed this window's rollup data");
  await expect(revision).toContainText("1 breached · 1 changed");
  await page.goto(`/monitors/signals/${ids.revisedSignal}`);
  await expect(page.getByText("Late data withdrew the signal's only breached window")).toBeVisible();
  // The values first evaluated stand beside the revised ones (original_* of the observation).
  const revised = page.getByRole("note", { name: "Revised windows" });
  await expect(revised).toContainText("The table shows the revised values, with the values first evaluated beside them.");
  await expect(revised.getByRole("listitem")).toHaveCount(1);
  await expect(revised.getByRole("listitem")).toContainText("now normal, observed 18 · threshold 20; first evaluated breached, observed 21 · threshold 20.");
  await page.getByText("Show observations as a table").click();
  const row = page.getByRole("table", { name: "Signal observations" }).getByRole("row").nth(1);
  await expect(row).toContainText("was 21");
  await expect(row).toContainText("was Breached");
  // A revised window with no earlier observation for the group says so instead of inventing values.
  await page.goto(`/monitors/signals/${ids.detectionSignal}`);
  await expect(page.getByRole("note", { name: "Revised windows" }).getByRole("listitem")).toContainText("first evaluated no observation for this group before the revision");
});

test("the Monitors link shows open signals from the summary, capped as cap+", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/dashboard");
  const monitors = page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Monitors", exact: true });
  // Seeded: one open detection and one open operational signal.
  await expect(monitors.getByTestId("nav-count")).toHaveText("2");
  await expect(monitors).toHaveAccessibleDescription("1 open detection signal, 1 open operational signal");

  await request.get(`${fixture}/fixture/monitors/open-signals?detection=1000&operational=3`);
  await page.reload();
  await expect(monitors.getByTestId("nav-count")).toHaveText("999+");
  await expect(monitors).toHaveAccessibleDescription("999+ open detection signals, 4 open operational signals");
});

test("the signal summary is read sparingly, and a failure hides the badge without retries", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/monitors/summary?fail=503`);
  await signIn(context, "fixture-admin");
  const summaryReads: string[] = [];
  page.on("request", (item) => { if (item.url().includes("/monitor-signals/summary")) summaryReads.push(item.url()); });
  await page.goto("/dashboard");
  const monitors = page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Monitors", exact: true });
  await expect.poll(() => summaryReads.length).toBe(1);
  // Navigating within the workspace inside the stale time reuses the answer instead of reading again.
  await monitors.click();
  await expect(page).toHaveURL(/\/monitors$/);
  await page.waitForTimeout(1500);
  expect(summaryReads).toHaveLength(1);
  await expect(monitors.getByTestId("nav-count")).toHaveCount(0);
  await expect(monitors).not.toHaveAttribute("aria-describedby");
});

test("no signal summary is requested without monitors:read or with monitors switched off", async ({ page, context, request }) => {
  const summaryReads: string[] = [];
  page.on("request", (item) => { if (item.url().includes("/monitor-signals/summary")) summaryReads.push(item.url()); });
  await signIn(context, "fixture-analyst");
  await page.goto("/dashboard");
  await expect(page.getByRole("navigation", { name: "Product navigation" })).toBeVisible();
  await page.waitForTimeout(1000);
  expect(summaryReads).toEqual([]);

  await request.get(`${fixture}/fixture/features?monitors=false`);
  await context.clearCookies();
  await signIn(context, "fixture-admin");
  await page.goto("/dashboard");
  // The features read settles first; the section and its badge stay hidden.
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Models", exact: true })).toBeVisible();
  await page.waitForTimeout(1000);
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Monitors", exact: true })).toHaveCount(0);
  expect(summaryReads).toEqual([]);
});

test("signals list filters by kind and monitor; operational and detection details explain themselves", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/signals");
  const list = page.getByRole("list", { name: "Monitor signals" });
  await expect(list).toContainText("Group cap exceeded");
  await expect(list).toContainText("Fired for merchant-a");
  await expect(list.getByText("Operational", { exact: true })).toBeVisible();

  const filtered = page.waitForRequest((item) => item.url().includes("/monitor-signals?") && item.url().includes("kind=operational"));
  await page.getByRole("combobox", { name: "Signal kind" }).selectOption("operational");
  await filtered;
  await expect(list).not.toContainText("Fired for merchant-a");

  const perMonitor = page.waitForRequest((item) => item.url().includes("/monitor-signals?") && new URL(item.url()).searchParams.get("monitor_id") === ids.monitor);
  await page.getByRole("combobox", { name: "Signal monitor" }).selectOption(ids.monitor);
  await perMonitor;
  await expect(page.getByRole("list", { name: "Monitor signals" })).toContainText("Fired for merchant-b");

  await page.goto(`/monitors/signals/${ids.operationalSignal}`);
  await expect(page.getByRole("heading", { name: "Group cap exceeded", level: 1 })).toBeVisible();
  await expect(page.getByRole("note", { name: "What this means" })).toContainText("What to do: Raise max groups");
  await expect(page.getByText("Operational signals do not open cases")).toBeVisible();

  await page.goto(`/monitors/signals/${ids.detectionSignal}`);
  await expect(page.getByRole("heading", { name: "Fired for merchant-a", level: 1 })).toBeVisible();
  await expect(page.getByText("merchant_id = merchant-a")).toBeVisible();
  await expect(page.getByText("observed 31 · threshold 20")).toBeVisible();
  await expect(page.getByRole("img", { name: /Observed value per window/ })).toBeVisible();
  await expect(page.getByRole("table", { name: "Case deliveries" })).toContainText("case-manager returned 503");
  await expect(page.getByRole("link", { name: "Open case" })).toHaveAttribute("href", `/cases/${ids.caseId}`);

  await page.goto(`/monitors/signals/${ids.resolvedSignal}`);
  await expect(page.getByRole("alert", { name: "Case delivery failed" })).toContainText("inbox is not active");
  await expect(page.getByText("Returned to normal for the configured number of windows.")).toBeVisible();
});

test("the monitor list loads further pages with the returned cursor", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/monitors/bulk?count=60`);
  await signIn(context, "fixture-admin");
  const signalReads: string[] = [];
  // The navigation badge's bounded summary read is not a signal list read.
  page.on("request", (item) => { if (item.url().includes("/monitor-signals") && !item.url().includes("/monitor-signals/summary")) signalReads.push(item.url()); });
  await page.goto("/monitors");
  const table = page.getByRole("table", { name: "Monitors" });
  await expect(table.getByRole("row")).toHaveCount(51);
  const next = page.waitForRequest((item) => new URL(item.url()).pathname === monitorsApi && new URL(item.url()).searchParams.has("cursor"));
  await page.getByRole("button", { name: "Load more" }).click();
  await next;
  await expect(table.getByRole("row")).toHaveCount(62);
  await expect(page.getByRole("button", { name: "Load more" })).toHaveCount(0);
  const row = table.getByRole("row", { name: /payout_failures_per_merchant/ });
  await expect(row.getByLabel("1 open detection signal")).toBeVisible();
  await expect(row).toContainText("1 operational");
  // Counts come from the monitor resource: no tenant-wide signal read.
  expect(signalReads).toEqual([]);
});

test("a monitor case without a decision shows its signal and links back", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/monitor-case`);
  await request.get(`${fixture}/fixture/monitors/case-signals?count=60`);
  await signIn(context, "fixture-admin");
  await page.goto("/cases");
  await expect(page.getByText("Monitor signal", { exact: true })).toBeVisible();
  // The queue row carries the case's monitor summary.
  await expect(page.getByLabel("Monitor and group")).toHaveText("payout_failures_per_merchant · merchant_id = merchant-a · 1 open");
  await page.goto(`/cases/${ids.caseId}`);
  await expect(page.getByRole("heading", { name: "Payout failures: merchant-a", level: 1 })).toBeVisible();
  await expect(page.getByRole("tab", { name: /Overview & Signals/ })).toBeVisible();
  await expect(page.getByRole("tab", { name: /Investigation & Connections/ })).toHaveCount(0);
  await expect(page.getByRole("tab", { name: /Screening Matches/ })).toHaveCount(0);
  // Newest attachment first: the open signal, then earlier resolved episodes of the group.
  const signal = page.getByRole("article", { name: "Monitor signal payout_failures_per_merchant" }).first();
  await expect(signal).toContainText("merchant_id = merchant-a");
  await expect(signal).toContainText("Observed31");
  await expect(signal).toContainText(">= 20");
  await expect(signal).toContainText("2 breached");
  await expect(signal.getByRole("link", { name: "Open monitor" })).toHaveAttribute("href", `/monitors/${ids.monitor}`);
  await expect(signal.getByRole("link", { name: "Open signal" })).toHaveAttribute("href", `/monitors/signals/${ids.detectionSignal}`);
  await expect(page.getByLabel("Monitor summary")).toContainText("61 attached signals, 1 open");
  // Attached signals are paged (50 at a time) through links/monitor_signals.
  await expect(page.getByRole("article", { name: /^Monitor signal / })).toHaveCount(50);
  const more = page.waitForRequest((item) => item.url().includes("/links/monitor_signals") && item.url().includes("cursor="));
  await page.getByRole("button", { name: "Load more signals" }).click();
  await more;
  await expect(page.getByRole("article", { name: /^Monitor signal / })).toHaveCount(61);
  await expect(page.getByText("No linked decisions")).toHaveCount(0);
  // Case work still functions on a decision-less case.
  await page.getByRole("tab", { name: /Activity & Audit/ }).click();
  await expect(page.getByRole("tabpanel")).toBeVisible();
});

test("without monitors:read there is no Monitors section", async ({ page, context }) => {
  await signIn(context, "fixture-analyst");
  await page.goto("/dashboard");
  await expect(page.getByRole("navigation", { name: "Product navigation" })).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Monitors", exact: true })).toHaveCount(0);
  await page.goto("/monitors");
  await expect(page.getByText("You do not have permission to view monitors.")).toBeVisible();
});

test("a read-only reviewer sees monitors and signals but no write controls", async ({ page, context }) => {
  await signIn(context, "fixture-monitor-reader");
  await page.goto("/monitors");
  await expect(page.getByRole("navigation", { name: "Product navigation" }).getByRole("link", { name: "Monitors", exact: true })).toBeVisible();
  await expect(page.getByRole("table", { name: "Monitors" })).toContainText("payout_failures_per_merchant");
  await expect(page.getByRole("link", { name: "New monitor" })).toHaveCount(0);
  await page.getByRole("link", { name: "payout_failures_per_merchant" }).click();
  await expect(page.getByRole("list", { name: "Monitor summary" })).toBeVisible();
  await expect(page.getByRole("link", { name: "Edit", exact: true })).toHaveCount(0);
  for (const name of ["Disable", "Enable", "Archive"]) await expect(page.getByRole("button", { name, exact: true })).toHaveCount(0);
  // Replaying the saved definition needs only monitors:read.
  await page.getByRole("link", { name: "Replay", exact: true }).click();
  await page.getByLabel("Backtest from").fill("2026-11-27T00:00");
  await page.getByLabel("Backtest to").fill("2026-11-28T00:00");
  await page.getByRole("button", { name: "Run replay" }).click();
  await expect(page.getByRole("table", { name: "Backtest events" })).toContainText("merchant-a", JOB_TIMEOUT);
  await page.goto("/monitors/new");
  await expect(page.getByText("You do not have permission to manage monitors.")).toBeVisible();
  await page.goto(`/monitors/signals/${ids.detectionSignal}`);
  await expect(page.getByRole("heading", { name: "Fired for merchant-a", level: 1 })).toBeVisible();
  // Re-driving deliveries needs monitors:write.
  await expect(page.getByRole("table", { name: "Case deliveries" })).toContainText("Temporary failure – retrying");
  await expect(page.getByRole("button", { name: "Retry delivery" })).toHaveCount(0);
});

test("monitor capabilities are labelled in the role editor", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  const definitions = [
    { name: "monitors:read", human: true, service: false, client: "" },
    { name: "monitors:write", human: true, service: false, client: "" },
  ];
  await page.route("**/api/identity/**", (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/capabilities")) return route.fulfill({ json: { capabilities: definitions } });
    return route.fulfill({ json: { roles: [] } });
  });
  await page.goto("/administration/roles/new");
  const detection = page.getByRole("region", { name: "Detection" });
  await expect(detection).toContainText("View monitors");
  await expect(detection).toContainText("Manage monitors");
  await expect(page.getByRole("checkbox", { name: "monitors:write", exact: true })).toBeEnabled();
});

const signalRedrive = (signalId: string) => `/api/decisions/tenants/${tenant}/monitor-signals/${signalId}/deliveries/redrive`;
const monitorRedrive = (monitorId: string) => `${monitorsApi}/${monitorId}/deliveries/redrive`;

test("a new rollup monitor counts all activity unless the author chooses baseline-eligible activity", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto("/monitors/new");
  const allActivity = page.getByRole("radio", { name: /Count all activity \(recommended for alarms\)/ });
  const baselineOnly = page.getByRole("radio", { name: /Count only baseline-eligible activity/ });
  await expect(allActivity).toBeChecked();
  await expect(allActivity).toHaveAccessibleName(/includes records held out of model training, such as those in open cases/i);
  await expect(baselineOnly).not.toBeChecked();

  await page.getByRole("textbox", { name: "Monitor name" }).fill("client_requests_per_merchant");
  // This profile rollup has all-activity counts only from a later date.
  await page.getByRole("combobox", { name: "Rollup definition" }).selectOption(ids.requestsRollup);
  const note = page.getByRole("note", { name: "All-activity availability" });
  await expect(note).toContainText("All-activity counts are available from");
  await expect(note).toContainText("earlier windows are skipped, not counted as zero.");
  await expect(page.getByRole("list", { name: "Monitor summary" })).toHaveCount(0);
  await page.getByRole("textbox", { name: "Threshold value" }).fill("5");
  await expect(page.getByRole("list", { name: "Monitor summary" })).toContainText("Rows held out of model training (for example in open cases) are counted.");
  await baselineOnly.check();
  await expect(note).toHaveCount(0);
  await expect(page.getByRole("list", { name: "Monitor summary" })).toContainText("Rows excluded from model training are not counted.");

  const created = page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname === monitorsApi);
  await page.getByRole("button", { name: "Create monitor" }).click();
  expect((await created).postDataJSON().spec.source).toEqual({ type: "rollup", rollup_definition_id: ids.requestsRollup, population: "baseline_eligible" });
  await expect(page.getByRole("heading", { name: "client_requests_per_merchant", level: 1 })).toBeVisible();
  await expect(page.getByRole("definition").filter({ hasText: "Baseline-eligible activity only" })).toBeVisible();

  // A rollup whose all-activity counts are complete from the start shows no note.
  await page.goto("/monitors/new");
  await page.getByRole("combobox", { name: "Rollup definition" }).selectOption(ids.payoutsRollup);
  await expect(page.getByRole("radio", { name: /Count all activity/ })).toBeChecked();
  await expect(page.getByRole("note", { name: "All-activity availability" })).toHaveCount(0);
});

test("editing a monitor shows its stored population and sends the explicit choice", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/${ids.monitor}`);
  const definition = page.getByRole("definition").filter({ hasText: "Baseline-eligible activity only (records excluded from training are left out)" });
  await expect(definition).toBeVisible();
  // A window without all-activity counts is skipped, not evaluated as zero.
  await expect(page.getByRole("table", { name: "Evaluations" })).toContainText("Skipped (all-activity data not available yet)");

  await page.getByRole("link", { name: "Edit", exact: true }).click();
  await expect(page.getByRole("radio", { name: /Count only baseline-eligible activity/ })).toBeChecked();
  const unchanged = page.waitForRequest((item) => item.method() === "PUT");
  await page.getByRole("button", { name: "Save changes" }).click();
  expect((await unchanged).postDataJSON().spec.source.population).toBe("baseline_eligible");
  await expect(definition).toBeVisible();

  await page.getByRole("link", { name: "Edit", exact: true }).click();
  await page.getByRole("radio", { name: /Count all activity/ }).check();
  const saved = page.waitForRequest((item) => item.method() === "PUT");
  await page.getByRole("button", { name: "Save changes" }).click();
  expect((await saved).postDataJSON().spec.source).toEqual({ type: "rollup", rollup_definition_id: ids.payoutsRollup, population: "all_activity" });
  await expect(page.getByRole("definition").filter({ hasText: "All activity, including records held out of model training" })).toBeVisible();
});

test("a monitor stored without a population says so", async ({ page, context }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/c2000000-0000-4000-8000-000000000002`);
  await expect(page.getByRole("heading", { name: "old_payout_check", level: 1 })).toBeVisible();
  await expect(page.getByRole("definition").filter({ hasText: "Not set (baseline-eligible)" })).toBeVisible();
});

test("an author retries a signal's case delivery and sees what was re-queued", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await page.goto(`/monitors/signals/${ids.resolvedSignal}`);
  await expect(page.getByRole("table", { name: "Case deliveries" })).toContainText("Rejected by case manager – needs a fix, then retry");

  await page.goto(`/monitors/signals/${ids.detectionSignal}`);
  const deliveries = page.getByRole("table", { name: "Case deliveries" });
  await expect(deliveries).toContainText("Temporary failure – retrying");
  const sent = page.waitForRequest((item) => item.method() === "POST" && new URL(item.url()).pathname === signalRedrive(ids.detectionSignal));
  await page.getByRole("button", { name: "Retry delivery" }).click();
  expect((await sent).postDataJSON()).toEqual({});
  await expect(page.getByRole("note", { name: "Retry result" })).toContainText("Re-queued 1 delivery.");
  // The refreshed signal has nothing left to retry, and records who retried it.
  await expect(deliveries).toContainText("Retried by fixture-admin");
  await expect(page.getByRole("button", { name: "Retry delivery" })).toHaveCount(0);
  const served = await (await request.get(`${fixture}/fixture/monitors/redrive`)).json();
  expect(served.redrives).toHaveLength(1);
  expect(served.redrives[0]).toMatchObject({ scope: "signal", signal_id: ids.detectionSignal, requeued: 1 });
});

test("a refused retry is explained and nothing is shown as re-queued", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  await request.get(`${fixture}/fixture/monitors/redrive?fail=404`);
  await page.goto(`/monitors/signals/${ids.detectionSignal}`);
  await page.getByRole("button", { name: "Retry delivery" }).click();
  await expect(page.getByRole("alert", { name: "Retry failed" })).toContainText("This signal no longer exists");
  await expect(page.getByRole("note", { name: "Retry result" })).toHaveCount(0);

  await request.get(`${fixture}/fixture/monitors/redrive?fail=403`);
  await page.getByRole("button", { name: "Retry delivery" }).click();
  await expect(page.getByRole("alert", { name: "Retry failed" })).toContainText("You do not have permission to retry case deliveries");
  // The button stays so the author can try again once the cause is fixed.
  await expect(page.getByRole("button", { name: "Retry delivery" })).toBeEnabled();
});

test("a monitor with a case delivery failure offers a bulk retry", async ({ page, context, request }) => {
  await signIn(context, "fixture-admin");
  // An open operational signal that is not about deliveries offers no retry.
  await page.goto(`/monitors/${ids.monitor}`);
  await expect(page.getByRole("heading", { name: "payout_failures_per_merchant", level: 1 })).toBeVisible();
  await expect(page.getByRole("list", { name: "Monitor signals" })).toContainText("Group cap exceeded");
  await expect(page.getByRole("button", { name: "Retry failed deliveries" })).toHaveCount(0);

  await request.get(`${fixture}/fixture/monitors/delivery-failure`);
  await page.goto(`/monitors/signals/${ids.detectionSignal}`);
  await expect(page.getByRole("table", { name: "Case deliveries" })).toContainText("Configuration problem – retrying automatically");
  await page.goto(`/monitors/signals/c3000000-0000-4000-8000-000000000005`);
  await expect(page.getByRole("heading", { name: "Case delivery failed", level: 1 })).toBeVisible();
  await expect(page.getByRole("button", { name: "Retry failed deliveries" })).toBeVisible();

  await page.goto(`/monitors/${ids.monitor}`);
  const sent = page.waitForRequest((item) => item.method() === "POST" && new URL(item.url()).pathname === monitorRedrive(ids.monitor));
  await page.getByRole("button", { name: "Retry failed deliveries" }).click();
  expect((await sent).postDataJSON()).toEqual({});
  await expect(page.getByRole("note", { name: "Retry result" })).toContainText("Re-queued 2 deliveries.");
});

test("a read-only reviewer is not offered a bulk retry", async ({ page, context, request }) => {
  await request.get(`${fixture}/fixture/monitors/delivery-failure`);
  await signIn(context, "fixture-monitor-reader");
  await page.goto(`/monitors/${ids.monitor}`);
  await expect(page.getByRole("list", { name: "Monitor signals" })).toContainText("Case delivery failed");
  await expect(page.getByRole("button", { name: "Retry failed deliveries" })).toHaveCount(0);
  await page.goto(`/monitors/signals/c3000000-0000-4000-8000-000000000005`);
  await expect(page.getByRole("heading", { name: "Case delivery failed", level: 1 })).toBeVisible();
  await expect(page.getByRole("button", { name: "Retry failed deliveries" })).toHaveCount(0);
});
