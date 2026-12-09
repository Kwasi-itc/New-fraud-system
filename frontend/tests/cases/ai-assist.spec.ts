import { expect, test, type Page } from "@playwright/test";
import { readFileSync } from "node:fs";
const tenant = "11111111-1111-4111-8111-111111111111",
  run = "55555555-5555-4555-8555-555555555555",
  proposal = "77777777-7777-4777-8777-777777777777";
const observation = {
  run_id: run,
  observation_id: "repeated-transfers",
  title: "Repeated 9000 USD transfers",
  category: "suspicious_pattern",
  confidence: "medium",
  created_at: "2026-11-30T14:00:00Z",
  details: "A customer repeatedly sent 9000 USD to the same beneficiary.",
  analysis:
    "The individual amount rule did not match the repetition. Legitimate batch payments remain possible.",
  why_suspicious: "Rapid repetition warrants investigation.",
  relevant_entities: [{ entity_type: "customer", id: "customer-a" }],
  alternative_explanations: ["Legitimate payroll"],
  limitations: ["Sample only"],
  recommended_action: "Review customer activity",
  related_proposals: [{ proposal_id: proposal, duplicate: false }],
};
const job = {
  id: run,
  trigger_source: "scheduled",
  status: "completed",
  created_at: "2026-11-30T14:00:00Z",
  updated_at: "2026-11-30T14:02:00Z",
  window_start: "2026-11-30T13:00:00Z",
  window_end: "2026-11-30T14:00:00Z",
  observation_count: 1,
  proposal_count: 1,
  projection_version: 1,
  stage: "review.completed",
  coverage: {
    available_history_hours: 3,
    expected_history_hours: 840,
    limitations: ["Recency-biased sample"],
  },
};
const content = {
  rationale: "Repeated payments pass the individual amount rule",
  expected_impact: "Review fast repetition",
  limitations: ["No fraud labels"],
  validation_plan: ["Test legitimate payroll"],
  observation_ids: [observation.observation_id],
  definition: {
    trigger_formula_json: '{"constant":true}',
    score_review_threshold: 50,
    score_block_and_review_threshold: 75,
    score_decline_threshold: 100,
    rules: [
      {
        name: "Repeated transfer pattern",
        description: "Review repeated transfers",
        stable_rule_id: "",
        formula_json: '{"constant":true}',
        score_modifier: 50,
        score_justification: {
          rationale: "Provisional review signal",
          relative_weight_explanation: "Reaches review alone",
          standalone_outcome: "review",
        },
      },
    ],
    scoring_calibration: { status: "provisional", limitations: ["No labels"] },
    outcome_justifications: {
      review: {
        rationale: "Investigate repetition",
        operational_effect: "Send for review",
      },
    },
    outcome_examples: [
      {
        matched_rule_indexes: [],
        total_score: 0,
        expected_outcome: "approve",
        explanation: "No rule matched",
      },
      {
        matched_rule_indexes: [0],
        total_score: 50,
        expected_outcome: "review",
        explanation: "Review only",
      },
    ],
  },
};
const proposed = {
  id: proposal,
  run_id: run,
  title: "Transfer velocity review",
  kind: "new_scenario",
  object_type: "transactions",
  status: "pending",
  review_version: 0,
  revision: 1,
  baseline_current: true,
  created_at: job.created_at,
  validation: { valid: true },
  content,
};
test.beforeEach(async ({ page, context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([
    {
      name: "case_test_session",
      value: "fixture-admin",
      domain: "127.0.0.1",
      path: "/",
    },
  ]);
  await page.route("**/api/decisions/tenants/*/adaptation/**", (route) => {
    const u = new URL(route.request().url());
    expect(u.pathname).toContain(tenant);
    const p = u.pathname.split("/adaptation/")[1];
    if (p === "run-requests")
      return route.fulfill({
        json: { run_requests: [], pagination: { has_more: false } },
      });
    if (p === "settings")
      return route.fulfill({ json: { model_calls_enabled: true, explicit: true, version: 1, deployment: null } });
    if (p.startsWith("settings/events"))
      return route.fulfill({ json: { events: [], pagination: { has_more: false } } });
    if (p === "summary")
      return route.fulfill({
        json: {
          pending_proposals: 1,
          observation_count: 1,
          unprojected_runs: 0,
          from: "2026-11-23T00:00:00Z",
          to: "2026-11-30T23:00:00Z",
          latest_run: job,
          latest_completed: job,
        },
      });
    if (p === "observations")
      return route.fulfill({
        json: { observations: [observation], pagination: { has_more: false } },
      });
    if (p === "proposals")
      return route.fulfill({
        json: { proposals: [proposed], pagination: { has_more: false } },
      });
    if (p === "runs")
      return route.fulfill({
        json: { runs: [job], pagination: { has_more: false } },
      });
    if (p === `proposals/${proposal}`) return route.fulfill({ json: proposed });
    if (p === `proposals/${proposal}/feedback`)
      return route.fulfill({
        json: { feedback: [], pagination: { has_more: false } },
      });
    if (p === `runs/${run}`) return route.fulfill({ json: job });
    if (p === `runs/${run}/events` || p === `runs/${run}/attempts`)
      return route.fulfill({ json: [] });
    if (p === `runs/${run}/proposals`)
      return route.fulfill({
        json: [
          {
            proposal_id: proposal,
            title: proposed.title,
            status: "pending",
            duplicate: false,
          },
        ],
      });
    if (p === `runs/${run}/observations/repeated-transfers`)
      return route.fulfill({ json: observation });
    if (p.endsWith("/evidence"))
      return route.fulfill({
        json: [
          {
            evidence_id: "decision:fixture",
            transaction_id: "payment-1",
            source_type: "decision",
            explanation: "Recorded approval for the transfer",
          },
        ],
      });
    if (p.includes("/evidence/"))
      return route.fulfill({
        json: {
          evidence_id: "decision:fixture",
          explanation: "Recorded approval for the transfer",
          record: {
            source_type: "decision",
            transaction_id: "payment-1",
            request_body: {
              fields: {
                amount: 9000,
                currency: "USD",
                customer_id: "customer-a",
              },
            },
            evaluation: {
              outcome: "approve",
              score: 0,
              score_thresholds: { score_review_threshold: 50 },
              rule_executions: [
                {
                  rule_name: "Amount above 10000",
                  outcome: "no_hit",
                  score_modifier: 0,
                },
              ],
            },
          },
        },
      });
    return route.fulfill({
      status: 404,
      json: { error: { message: "Unknown fixture route" } },
    });
  });
});
test("history-first navigation, scoped overview and saved transaction evidence", async ({
  page,
}) => {
  await page.goto("/ai-assist");
  await expect(
    page
      .getByRole("navigation", { name: "Product navigation" })
      .getByRole("link", { name: "AI Assist", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("heading", { name: "Run history", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("navigation", { name: "Selected run sections" }),
  ).toHaveCount(0);
  const history = page.getByRole("table", { name: "AI Assist run history" });
  await expect(history.locator("a")).toHaveCount(0);
  await history.locator("tbody tr").first().locator("td").last().click();
  await expect(page).toHaveURL(`/ai-assist/runs/${run}`);
  await expect(
    page
      .getByRole("navigation", { name: "Selected run sections" })
      .getByRole("link"),
  ).toHaveCount(3);
  await page.screenshot({path:"test-results/ai-assist-overview-desktop.png",fullPage:true});
  await page
    .locator(".ai-findings .ai-click-row")
    .first()
    .click({ position: { x: 300, y: 30 } });
  await expect(
    page.getByRole("heading", { name: "AI assessment" }),
  ).toBeVisible();
  await page.getByRole("button", { name: "Transaction evaluation", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("9000", { exact: true })).toBeVisible();
  await expect(
    dialog.getByText("Amount above 10000", { exact: true }),
  ).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "Transaction evaluation", exact: true }),
  ).toBeFocused();
});
test("rejection requires reasons and keeps them on concurrent-review conflict", async ({
  page,
}) => {
  await page.route(
    `**/adaptation/proposals/${proposal}/feedback`,
    async (route) => {
      if (route.request().method() === "GET")
        return route.fulfill({
          json: { feedback: [], pagination: { has_more: false } },
        });
      expect(route.request().postDataJSON()).toMatchObject({
        revision: 1,
        expected_review_version: 0,
        action: "reject",
        reason_code: "legitimate_pattern",
        explanation: "Verified payroll processor",
      });
      expect(route.request().headers()["idempotency-key"]).toMatch(
        /[0-9a-f-]{36}/,
      );
      return route.fulfill({
        status: 409,
        json: {
          error: { message: "Another reviewer completed this proposal." },
        },
      });
    },
  );
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await page.getByRole("button", { name: "Reject", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(
    dialog.getByRole("button", { name: "Save feedback" }),
  ).toBeDisabled();
  await dialog
    .getByLabel("Reason", { exact: true })
    .selectOption("legitimate_pattern");
  await dialog
    .getByLabel("Explanation", { exact: true })
    .fill("Verified payroll processor");
  await dialog.getByRole("button", { name: "Save feedback" }).click();
  await expect(dialog.getByRole("alert")).toContainText("Another reviewer");
  await expect(dialog.getByLabel("Explanation", { exact: true })).toHaveValue(
    "Verified payroll processor",
  );
});
test("approval navigates to the existing draft editor", async ({ page }) => {
  await page.route(
    `**/adaptation/proposals/${proposal}/approve-draft`,
    (route) =>
      route.fulfill({
        status: 201,
        json: {
          proposal_id: proposal,
          status: "approved",
          review_version: 1,
          draft: {
            editor_path: `/detection/${proposal}/edit?iterationId=${run}`,
          },
        },
      }),
  );
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await page.getByRole("button", { name: "Approve and create draft" }).click();
  await page.getByRole("button", { name: "Create draft", exact: true }).click();
  await expect(page).toHaveURL(
    new RegExp(`/detection/${proposal}/edit\\?iterationId=${run}`),
  );
});
test("run coverage and mobile evidence remain readable", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(
    page.getByText(/Historical context is incomplete/),
  ).toBeVisible();
  await page
    .locator("details > summary")
    .filter({ hasText: "Progress timeline and technical details" })
    .click();
  await expect(
    page.getByRole("heading", { name: "Progress timeline", exact: true }),
  ).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBeTruthy();
  await page.screenshot({
    path: "test-results/ai-assist-mobile.png",
    fullPage: true,
  });
  await page.getByRole("navigation",{name:"Selected run sections"}).getByRole("link",{name:/Observations/}).click();
  await expect(page.getByRole("table",{name:"Selected run observations"})).toBeVisible();
  expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();
  await page.getByRole("table",{name:"Selected run observations"}).locator("tbody tr").first().locator("td").last().click();
  await expect(page.getByRole("table",{name:"Observation evidence"})).toBeVisible();
  expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();

});
test("users without adaptation access cannot enter the workspace", async ({
  page,
  context,
}) => {
  await context.addCookies([
    {
      name: "case_test_session",
      value: "fixture-analyst",
      domain: "127.0.0.1",
      path: "/",
    },
  ]);
  await page.goto("/ai-assist");
  await expect(
    page.getByRole("alert").filter({ hasText: "do not have permission" }),
  ).toBeVisible();
  await expect(
    page
      .getByRole("navigation", { name: "Product navigation" })
      .getByRole("link", { name: "AI Assist", exact: true }),
  ).toHaveCount(0);
});

test("statistics evidence is shown as source details rather than an invented transaction", async ({
  page,
}) => {
  await page.route("**/adaptation/runs/*/observations/*/evidence/*", (route) =>
    route.fulfill({
      json: {
        evidence_id: "statistic:fixture",
        explanation: "All sampled decisions approved",
        record: {
          source_type: "statistic",
          details: { count: 25000, outcome: "approve" },
        },
      },
    }),
  );
  await page.goto(`/ai-assist/runs/${run}/observations/repeated-transfers`);
  await page.getByRole("button", { name: "Transaction evaluation", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(
    dialog.getByRole("heading", { name: "Exported source details" }),
  ).toBeVisible();
  await expect(dialog.getByText("25000", { exact: true })).toBeVisible();
  await expect(
    dialog.getByRole("heading", { name: "Saved transaction fields" }),
  ).toHaveCount(0);
});

test("observations preserve date and entity filters in the URL", async ({
  page,
}) => {
  await page.goto("/ai-assist/observations");
  await expect(
    page.getByRole("heading", { name: "Observations", exact: true }).first(),
  ).toBeVisible();
  expect(new URL(page.url()).searchParams.has("from")).toBeTruthy();
  await page.getByRole("button", { name: "All available history" }).click();
  await expect(page).toHaveURL(/period=all/);
  await page.route("**/adaptation/reference-options?*", route => route.fulfill({json:{options:[{id:"customer-a",label:"Customer · Repeated transfers",type:"customer"}],has_more:false}}));
  await page.getByRole("button", {name:"Filter by entity"}).click();
  await page.getByRole("button", {name:"Customer · Repeated transfers",exact:true}).click();
  await expect(page).toHaveURL(/entity_type=customer/);
  expect(new URL(page.url()).searchParams.get("entity_id")).toBe("customer-a");
});

test("deleted native drafts retain approval history without a broken editor action", async ({
  page,
}) => {
  await page.route(`**/adaptation/proposals/${proposal}`, (route) =>
    route.fulfill({
      json: {
        ...proposed,
        status: "approved",
        draft: {
          scenario_id: proposal,
          iteration_id: run,
          editor_path: "/missing-draft",
          available: false,
          status: "unavailable",
        },
      },
    }),
  );
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await expect(
    page.getByText(/created draft is no longer available/),
  ).toBeVisible();
  await expect(
    page.getByRole("link", { name: "Open created draft" }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "Approve and create draft" }),
  ).toHaveCount(0);
});

test("manual review queues once and displays its source without changing scheduled history", async ({
  page,
}) => {
  const queued = {
    id: "99999999-9999-4999-8999-999999999999",
    status: "queued",
    requested_by: "fixture-reviewer",
    created_at: "2026-12-01T10:31:00Z",
  };
  let accepted = false;
  let posts = 0;
  await page.route(
    /\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/,
    async (route) => {
      if (route.request().method() === "POST") {
        expect(route.request().postDataJSON()).toEqual({});
        expect(route.request().headers()["idempotency-key"]).toMatch(
          /^[0-9a-f-]{36}$/,
        );
        posts++;
        accepted = true;
        return route.fulfill({ status: 202, json: queued });
      }
      if (new URL(route.request().url()).pathname.includes("/run-requests/"))
        return route.fulfill({ json: queued });
      return route.fulfill({
        json: {
          run_requests: accepted ? [queued] : [],
          pagination: { has_more: false },
        },
      });
    },
  );
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(
    page.getByRole("button", { name: "Review queued" }),
  ).toBeDisabled();
  await expect(page.getByRole("status")).toContainText("Manual review queued");
  await expect(
    page.getByRole("table", { name: "Manual review requests" }),
  ).toBeVisible();
  await expect(
    page
      .getByRole("table", { name: "Manual review requests" })
      .getByText("Name unavailable", { exact: true }),
  ).toBeVisible();
  await expect(
    page
      .getByRole("table", { name: "AI Assist run history" })
      .getByText("Scheduled", { exact: true }),
  ).toBeVisible();
  await page
    .getByRole("combobox", { name: "Run source" })
    .selectOption("scheduled");
  await expect(page).toHaveURL(/trigger_source=scheduled/);
  expect(posts).toBe(1);
});

test("manual review retries keep the idempotency key after an ambiguous failure", async ({
  page,
}) => {
  const keys: string[] = [];
  await page.route(
    /\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/,
    async (route) => {
      if (route.request().method() === "GET")
        return route.fulfill({
          json: new URL(route.request().url()).pathname.includes(
            "/run-requests/",
          )
            ? {
                id: "99999999-9999-4999-8999-999999999999",
                status: "queued",
                requested_by: "fixture-reviewer",
                created_at: new Date().toISOString(),
              }
            : { run_requests: [], pagination: { has_more: false } },
        });
      keys.push(route.request().headers()["idempotency-key"]);
      if (keys.length === 1)
        return route.fulfill({
          status: 503,
          json: { error: { message: "Temporary request failure" } },
        });
      return route.fulfill({
        status: 202,
        json: {
          id: "99999999-9999-4999-8999-999999999999",
          status: "queued",
          requested_by: "fixture-reviewer",
          created_at: "2026-12-01T10:31:00Z",
        },
      });
    },
  );
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(page.getByText("Temporary request failure")).toBeVisible();
  await page.getByRole("button", { name: "Retry", exact: true }).click();
  await expect.poll(() => keys.length).toBe(2);
  expect(keys[1]).toBe(keys[0]);
});

test("manual review sends the selected UTC range and retains it on retry", async ({
  page,
}) => {
  const end = new Date(
    Math.floor(Date.now() / 3600000) * 3600000 - 24 * 3600000,
  );
  const start = new Date(end.getTime() - 6 * 3600000);
  const commands: unknown[] = [];
  const keys: string[] = [];
  await page.route(
    /\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/,
    async (route) => {
      if (route.request().method() === "GET")
        return route.fulfill({
          json: new URL(route.request().url()).pathname.includes(
            "/run-requests/",
          )
            ? {
                id: "99999999-9999-4999-8999-999999999999",
                status: "queued",
                requested_by: "fixture-reviewer",
                created_at: new Date().toISOString(),
              }
            : { run_requests: [], pagination: { has_more: false } },
        });
      commands.push(route.request().postDataJSON());
      keys.push(route.request().headers()["idempotency-key"]);
      if (commands.length === 1)
        return route.fulfill({
          status: 503,
          json: { error: { message: "Retry the selected range" } },
        });
      return route.fulfill({
        status: 202,
        json: { id: "99999999-9999-4999-8999-999999999999", status: "queued" },
      });
    },
  );
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page
    .getByRole("combobox", { name: "Review period", exact: true })
    .selectOption("custom");
  await page
    .getByLabel("Review from (UTC)", { exact: true })
    .fill(start.toISOString().slice(0, 16));
  await page
    .getByLabel("Review until (UTC)", { exact: true })
    .fill(end.toISOString().slice(0, 16));
  await page.screenshot({path:"test-results/ai-assist-manual-desktop.png",fullPage:true});
  await page.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(
    page.getByText("Retry the selected range", { exact: true }),
  ).toBeVisible();
  await page.getByRole("button", {name:"Cancel",exact:true}).click();
  await page.getByRole("button", {name:"Run review",exact:true}).click();
  await expect(page.getByLabel("Review from (UTC)", {exact:true})).toBeDisabled();
  await page.getByRole("button", { name: "Retry", exact: true }).click();
  await expect.poll(() => commands.length).toBe(2);
  expect(commands).toEqual(
    Array(2).fill({
      window_start: start.toISOString(),
      window_end: end.toISOString(),
    }),
  );
  expect(keys[1]).toBe(keys[0]);
});

test("manual review rejects incomplete and oversized ranges before enqueue", async ({
  page,
}) => {
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page
    .getByRole("combobox", { name: "Review period", exact: true })
    .selectOption("custom");
  await expect(
    page.getByRole("button", { name: "Queue review", exact: true }),
  ).toBeDisabled();
  const end = new Date(
    Math.floor(Date.now() / 3600000) * 3600000 - 24 * 3600000,
  );
  await page
    .getByLabel("Review from (UTC)", { exact: true })
    .fill(new Date(end.getTime() - 25 * 3600000).toISOString().slice(0, 16));
  await page
    .getByLabel("Review until (UTC)", { exact: true })
    .fill(end.toISOString().slice(0, 16));
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("1 to 24 hours");
  await expect(
    page.getByRole("button", { name: "Queue review", exact: true }),
  ).toBeDisabled();
  await page
    .getByRole("combobox", { name: "Review period", exact: true })
    .selectOption("24");
  await expect(
    page.getByRole("button", { name: "Queue review", exact: true }),
  ).toBeEnabled();
});

test("manual review waits for an explicit row click before opening run progress", async ({
  page,
}) => {
  let phase: "queued" | "running" | "completed" = "queued";
  let submitted = false;
  const requestId = "99999999-9999-4999-8999-999999999999";
  const currentRequest = () => ({
    id: requestId,
    status: phase,
    requested_by: "fixture-reviewer",
    created_at: new Date().toISOString(),
    ...(phase === "queued"
      ? {}
      : { run_id: run, started_at: new Date().toISOString() }),
  });
  await page.route(
    /\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/,
    async (route) => {
      if (route.request().method() === "POST") {
        submitted = true;
        return route.fulfill({ status: 202, json: currentRequest() });
      }
      return route.fulfill({
        json: new URL(route.request().url()).pathname.includes("/run-requests/")
          ? currentRequest()
          : {
              run_requests: submitted ? [currentRequest()] : [],
              pagination: { has_more: false },
            },
      });
    },
  );
  await page.route(`**/adaptation/runs/${run}`, (route) =>
    route.fulfill({
      json: {
        ...job,
        status: phase === "completed" ? "completed" : "running",
        stage: phase === "completed" ? "review.completed" : "codex.request",
        proposal_count: 0,
        summary:
          phase === "completed"
            ? "No new proposal is recommended: existing rules cover the observed pattern."
            : undefined,
      },
    }),
  );
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(
    page.getByRole("button", { name: "Review queued", exact: true }),
  ).toBeDisabled();
  await expect(page.getByRole("status")).toContainText(
    "a run has not started yet",
  );
  phase = "running";
  await expect(
    page.getByRole("button", { name: "Review running", exact: true }),
  ).toBeDisabled();
  await expect(page).toHaveURL("/ai-assist");
  await page
    .getByRole("table", { name: "Manual review requests" })
    .locator("tbody tr")
    .first()
    .locator("td")
    .last()
    .click();
  await expect(page).toHaveURL(`/ai-assist/runs/${run}`);
  await expect(
    page
      .getByRole("region", { name: "Review progress" })
      .getByText("Analysing activity", { exact: true })
      .first(),
  ).toBeVisible();
  phase = "completed";
  await expect(
    page
      .getByRole("region", { name: "Review progress" })
      .getByText("Review completed", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("heading", {
      name: "No new proposal is recommended",
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    page.getByText(
      "No new proposal is recommended: existing rules cover the observed pattern.",
      { exact: true },
    ),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Back", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "Run review", exact: true }),
  ).toBeEnabled();
});

test("manual request failure stays visible and allows a new request", async ({
  page,
}) => {
  let failed = false;
  let submitted = false;
  const currentRequest = () => ({
    id: "99999999-9999-4999-8999-999999999999",
    status: failed ? "failed" : "queued",
    requested_by: "fixture-reviewer",
    created_at: new Date().toISOString(),
    failure_code: failed ? "worker_start_failed" : null,
  });
  await page.route(
    /\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/,
    async (route) => {
      if (route.request().method() === "POST") {
        submitted = true;
        return route.fulfill({ status: 202, json: currentRequest() });
      }
      return route.fulfill({
        json: new URL(route.request().url()).pathname.includes("/run-requests/")
          ? currentRequest()
          : {
              run_requests: submitted ? [currentRequest()] : [],
              pagination: { has_more: false },
            },
      });
    },
  );
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Manual review queued");
  failed = true;
  await expect(page.getByText(/Manual review failed:/)).toBeVisible();
  await expect(page.getByText(/worker start failed/)).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Run review", exact: true }),
  ).toBeEnabled();
});

test("run tabs cannot widen queries to another run", async ({ page }) => {
  const otherRun = "88888888-8888-4888-8888-888888888888";
  const seen: string[] = [];
  await page.route("**/adaptation/observations?*", (route) => {
    const url = new URL(route.request().url());
    seen.push(url.searchParams.get("run_id") ?? "");
    return route.fulfill({
      json: { observations: [observation], pagination: { has_more: false } },
    });
  });
  await page.goto(`/ai-assist/runs/${run}/observations?run_id=${otherRun}`);
  await expect(
    page.getByRole("table", { name: "Selected run observations" }),
  ).toBeVisible();
  expect(seen).toEqual([run]);
  const requested: string[] = [];
  await page.route("**/adaptation/proposals?*", (route) => {
    requested.push(
      new URL(route.request().url()).searchParams.get("run_id") ?? "",
    );
    return route.fulfill({
      json: { proposals: [proposed], pagination: { has_more: false } },
    });
  });
  await page
    .getByRole("navigation", { name: "Selected run sections" })
    .getByRole("link", { name: /Proposals/ })
    .click();
  const proposals = page.getByRole("table", { name: "Selected run proposals" });
  await proposals.locator("tbody tr").first().locator("td").last().click();
  await expect(page).toHaveURL(`/ai-assist/runs/${run}/proposals/${proposal}`);
  expect(requested).toEqual([run]);
  await page.screenshot({path:"test-results/ai-assist-proposal-desktop.png",fullPage:true});
  await expect(
    page.getByRole("heading", { name: "Proposed rule change", exact: true }),
  ).toBeVisible();
  await page.setViewportSize({width:390,height:844});
  expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();

});

test("source evidence rows open scenarios and exact rules, with snapshots still inspectable", async ({
  page,
}) => {
  const scenario = "22222222-2222-4222-8222-222222222222",
    iteration = "33333333-3333-4333-8333-333333333333",
    rule = "44444444-4444-4444-8444-444444444444";
  await page.route("**/adaptation/runs/*/observations/*/evidence", (route) =>
    route.fulfill({
      json: [
        {
          evidence_id: "scenario:captured",
          source_type: "scenario",
          explanation: "Current scenario coverage",
          source: { scenario_id: scenario, name: "Transfer coverage" },
        },
        {
          evidence_id: "rule:captured",
          source_type: "historical_rule",
          explanation: "Captured rule version",
          source: {
            scenario_id: scenario,
            iteration_id: iteration,
            rule_id: rule,
            name: "Repeated transfer rule",
          },
        },
      ],
    }),
  );
  await page.goto(`/ai-assist/runs/${run}/observations/repeated-transfers`);
  const table = page.getByRole("table", { name: "Observation evidence" });
  await expect(table.locator("a")).toHaveCount(0);
  await table.locator("tbody tr").first().locator("td").nth(1).click();
  await expect(page).toHaveURL(`/detection/${scenario}`);
  await page.goBack();
  await page
    .getByRole("button", { name: "Repeated transfer rule", exact: true })
    .focus();
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(
    `/detection/${scenario}/edit/rules/${rule}?iterationId=${iteration}`,
  );
  await page.goBack();
  await page
    .getByRole("button", {
      name: "Inspect saved evidence Repeated transfer rule",
      exact: true,
    })
    .click();
  await expect(
    page
      .getByRole("dialog")
      .getByRole("heading", { name: "Saved transaction fields" }),
  ).toBeVisible();
});

test("a completed zero-proposal run shows its full explanation and retains observations", async ({
  page,
}) => {
  const summary =
    "Existing rules covered the sampled pattern. The history check was skipped because the timestamp was absent; complete history is required before reconsidering a change.";
  await page.route(`**/adaptation/runs/${run}`, (route) =>
    route.fulfill({
      json: {
        ...job,
        proposal_count: 0,
        summary,
        limitations: ["Timestamp missing; history check skipped"],
      },
    }),
  );
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(
    page.getByRole("heading", {
      name: "No new proposal is recommended",
      exact: true,
    }),
  ).toBeVisible();
  await expect(page.getByText(summary, { exact: true })).toBeVisible();
  await expect(
    page.getByText("Timestamp missing; history check skipped", { exact: true }),
  ).toBeVisible();
  await page
    .getByRole("navigation", { name: "Selected run sections" })
    .getByRole("link", { name: /Proposals/ })
    .click();
  await expect(page.getByText(summary, { exact: true })).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Approve and create draft" }),
  ).toHaveCount(0);
  await page
    .getByRole("navigation", { name: "Selected run sections" })
    .getByRole("link", { name: /Observations/ })
    .click();
  await expect(
    page.getByRole("table", { name: "Selected run observations" }),
  ).toBeVisible();
});

test("mobile history and manual dialog preserve the approved flat controls", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/ai-assist");
  const history = page.getByRole("table", { name: "AI Assist run history" });
  await expect(history).toBeVisible();
  await page.screenshot({
    path: "test-results/ai-assist-history-mobile.png",
    fullPage: true,
  });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBeTruthy();
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Run a manual review" });
  await dialog
    .getByLabel("Review period", { exact: true })
    .selectOption("custom");
  await expect(
    dialog.getByRole("button", { name: "Queue review", exact: true }),
  ).toBeDisabled();
  expect(
    await dialog
      .getByLabel("Review period", { exact: true })
      .evaluate((el) => getComputedStyle(el).appearance),
  ).toBe("none");
  expect(
    await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth),
  ).toBeTruthy();
  await page.screenshot({
    path: "test-results/ai-assist-manual-mobile.png",
    fullPage: true,
  });
  await page.keyboard.press("Escape");
  await expect(
    page.getByRole("button", { name: "Run review", exact: true }),
  ).toBeFocused();
});

test("read-only reviewers can browse history and requests without run or approval actions",async({page,context})=>{
  await context.addCookies([{name:"case_test_session",value:"fixture-ai-reader",domain:"127.0.0.1",path:"/"}]);
  await page.goto("/ai-assist");
  await expect(page.getByRole("table",{name:"AI Assist run history"})).toBeVisible();
  await expect(page.getByRole("button",{name:"Run review",exact:true})).toHaveCount(0);
  await page.locator("details.ai-requests > summary").click();
  await expect(page.getByText("No manual reviews have been requested.",{exact:true})).toBeVisible();
  await page.goto(`/ai-assist/runs/${run}/proposals/${proposal}`);
  await expect(page.getByRole("heading",{name:"Proposed rule change",exact:true})).toBeVisible();
  await expect(page.getByRole("button",{name:"Approve and create draft",exact:true})).toHaveCount(0);
  await expect(page.getByRole("button",{name:"Reject",exact:true})).toHaveCount(0);
});

test("history filters include the full To day and pagination retains filters",async({page})=>{
  await page.route("**/adaptation/runs?*",route=>{
    const params=new URL(route.request().url()).searchParams;
    return route.fulfill({json:{runs:[job],pagination:{has_more:!params.has("cursor"),next_cursor:params.has("cursor")?undefined:"cursor-next"}}});
  });
  await page.goto("/ai-assist");
  await page.getByLabel("from date",{exact:true}).fill("2026-11-30");
  await expect(page).toHaveURL(/from=/);
  await page.getByLabel("to date",{exact:true}).fill("2026-11-30");
  await expect.poll(()=>new URL(page.url()).searchParams.get("to")).toBe("2026-12-01T00:00:00.000Z");
  await expect(page.getByLabel("to date",{exact:true})).toHaveValue("2026-11-30");
  await page.getByLabel("Run source",{exact:true}).selectOption("scheduled");
  await expect(page).toHaveURL(/trigger_source=scheduled/);
  await page.getByRole("button",{name:"Next",exact:true}).click();
  await expect(page).toHaveURL(/cursor=cursor-next/);
  expect(new URL(page.url()).searchParams.get("trigger_source")).toBe("scheduled");
  await page.getByRole("button",{name:"Previous",exact:true}).click();
  await expect.poll(()=>new URL(page.url()).searchParams.has("cursor")).toBe(false);
  await page.screenshot({path:"test-results/ai-assist-history-desktop.png",fullPage:true});
});

test("unprojected legacy runs do not claim that no proposal was justified", async ({page})=>{
  await page.route(`**/adaptation/runs/${run}`,route=>route.fulfill({json:{...job,projection_version:0,proposal_count:0,observation_count:0}}));
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(page.getByText(/This saved run awaits projection backfill/)).toBeVisible();
  await expect(page.getByRole("heading",{name:"No new proposal is recommended",exact:true})).toHaveCount(0);
  await expect(page.getByRole("navigation",{name:"Selected run sections"}).getByRole("link",{name:/Observations/})).toHaveAttribute("aria-disabled","true");
});

test("larger text and surface colors remain valid in production CSS", async ({ page }) => {
  await page.goto("/ai-assist");
  const table = page.getByRole("table", { name: "AI Assist run history" });
  await expect(table).toBeVisible();
  const panel = page.getByRole("region", { name: "Review run history" });
  // Docker uses Turbopack, whose CSS lowering differs from webpack. CI/local
  // verification can provide its extracted public stylesheet to exercise the
  // production selectors and palette rather than only the host build's CSS.
  if (process.env.AI_ASSIST_PRODUCTION_STYLES) {
    const production = JSON.parse(readFileSync(process.env.AI_ASSIST_PRODUCTION_STYLES,"utf8")) as {css:string;rootClass:string};
    await page.addStyleTag({content:production.css});
    await panel.evaluate((element, rootClass) => {
      const workspace = element.parentElement;
      if (!workspace) throw new Error("AI Assist workspace missing");
      workspace.className = rootClass;
    },production.rootClass);
  }
  const colors = await table.evaluate(element => {
    const style = getComputedStyle(element);
    return ["--ai-panel","--ai-line","--ai-soft","--ai-ink"].map(name => {
      const value = style.getPropertyValue(name).trim();
      return {name,value,valid:CSS.supports("color",value)};
    });
  });
  expect(colors.every(color => color.valid),JSON.stringify(colors)).toBeTruthy();
  expect(await panel.evaluate(element => {
    const style = getComputedStyle(element);
    return { background: style.backgroundColor, border: style.borderTopColor, width: style.borderTopWidth, line: style.borderTopStyle };
  })).toEqual({background:"rgb(255, 255, 255)",border:"rgb(216, 225, 237)",width:"1px",line:"solid"});
  expect(await table.locator("thead th").first().evaluate(element => getComputedStyle(element).backgroundColor)).toBe("rgb(243, 246, 250)");
  expect(await table.locator("tbody td").first().evaluate(element => getComputedStyle(element).fontSize)).toBe("15px");
  expect(await table.getByRole("button").first().evaluate(element => getComputedStyle(element).fontSize)).toBe("15px");
  for (const width of [1280, 1024, 768, 390]) {
    await page.setViewportSize({width,height:900});
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBeTruthy();
  }
  await page.getByRole("button", {name:"Run review",exact:true}).click();
  const dialog = page.getByRole("dialog", {name:"Run a manual review"});
  expect(await dialog.evaluate(element => getComputedStyle(element).backgroundColor)).toBe("rgb(255, 255, 255)");
  await expect(dialog.getByRole("button",{name:"Queue review",exact:true})).toBeVisible();
  expect(await dialog.evaluate(element => element.scrollWidth <= element.clientWidth)).toBeTruthy();
  await page.screenshot({path:"test-results/ai-assist-surfaces-mobile.png",fullPage:true});
});

test("observations always show high, medium, low confidence and category tags", async ({page})=>{
  const findings=[
    {...observation,observation_id:"low-finding",title:"Low-confidence signal",confidence:"low",category:"data_quality"},
    {...observation,title:"Missing destination history",confidence:"high",category:"coverage_gap"},
    {...observation,observation_id:"medium-finding",title:"Repeated transfer review",confidence:"medium",category:"suspicious_pattern"},
  ];
  const orders:string[]=[];
  await page.route("**/adaptation/observations?*",route=>{
    const params=new URL(route.request().url()).searchParams;
    orders.push(params.get("order")??"");
    expect(params.get("run_id")).toBe(run);
    return route.fulfill({json:{observations:findings,pagination:{has_more:false}}});
  });
  await page.route(`**/adaptation/runs/${run}`,route=>route.fulfill({json:{...job,observation_count:3}}));
  await page.goto(`/ai-assist/runs/${run}`);
  const expected=["Missing destination history","Repeated transfer review","Low-confidence signal"];
  await expect(page.locator(".ai-findings .ai-row-title")).toHaveText(expected);
  await page.getByRole("navigation",{name:"Selected run sections"}).getByRole("link",{name:/Observations/}).click();
  const table=page.getByRole("table",{name:"Selected run observations"});
  await expect(table.locator(".ai-row-title")).toHaveText(expected);
  await expect(table.locator("tbody tr").first().locator(".ai-badge").first()).toHaveText("Coverage gap");
  await expect(table.locator("tbody tr").nth(1).getByText("Suspicious pattern",{exact:true})).toHaveClass(/ai-badge/);
  await expect(table.locator("tbody tr").last().getByText("Data quality",{exact:true})).toHaveClass(/ai-badge/);
  expect(orders.length).toBeGreaterThanOrEqual(2);
  expect(orders.every(order=>order==="confidence_desc")).toBeTruthy();
  await table.locator("tbody tr").first().locator("td").last().click();
  await expect(page).toHaveURL(`/ai-assist/runs/${run}/observations/repeated-transfers`);
});

test("an obsolete observation cursor can return to the first page",async({page})=>{
  await page.route("**/adaptation/observations?*",route=>{
    const params=new URL(route.request().url()).searchParams;
    return params.has("cursor")?route.fulfill({status:400,json:{error:{message:"Cursor does not match these filters."}}}):route.fulfill({json:{observations:[observation],pagination:{has_more:false}}});
  });
  await page.goto(`/ai-assist/runs/${run}/observations?cursor=old-cursor`);
  await page.getByRole("button",{name:"Start from first page",exact:true}).click();
  await expect(page.getByRole("table",{name:"Selected run observations"})).toBeVisible();
  expect(new URL(page.url()).searchParams.has("cursor")).toBe(false);
});

test("readable evidence preserves exact navigation and downloads without exposing technical references", async ({page}) => {
  const rule = "e1c3770f-9f63-4e6b-951c-ad7c9ea4c2f2";
  const hash = "37c854b4d5f5ea26fdf5580827c352b1438a17e483b6de6df8c9ee5c67fc41fc";
  await page.route("**/adaptation/runs/*/observations/repeated-transfers", route => route.fulfill({json:{
    ...observation, details:`Rule rule:${rule} missed statistic:${hash}.`,
    relevant_entities:[{entity_type:"rule",id:rule,display_name:"Transfer velocity"}],
  }}));
  await page.route("**/adaptation/runs/*/observations/*/evidence", route => route.fulfill({json:[
    {evidence_id:"rule:"+rule,source_type:"rule",source:{name:"Transfer velocity",rule_id:rule,scenario_id:tenant,iteration_id:proposal},explanation:"Captured rule"},
    {evidence_id:"statistic:"+hash,source_type:"statistic",display:{source:"decisions",period:"analysis",outcome:"approve",count:25000},explanation:"Recorded approvals"},
  ]}));
  await page.route("**/adaptation/runs/*/observations/*/evidence/*", route => route.fulfill({json:{
    evidence_id:"statistic:"+hash,explanation:`Compared to rule:${rule}`,
    record:{source_type:"statistic",details:{evidence_id:"statistic:"+hash,rule_id:rule,count:25000,outcome:"approve",dimensions:{[rule]:{count:1},[hash]:{count:2}}}},
  }}));
  await page.goto(`/ai-assist/runs/${run}/observations/repeated-transfers`);
  await expect(page.getByText("Rule Transfer velocity missed Decisions · Approve · Analysis period · 25,000 records.")).toBeVisible();
  await expect(page.getByRole("button",{name:"Transfer velocity",exact:true})).toBeVisible();
  await page.getByRole("button",{name:/Decisions · Approve · Analysis period · 25,000 records/}).first().click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("25000",{exact:true})).toBeVisible();
  expect(await page.locator("body").innerText()).not.toMatch(new RegExp(rule+"|"+hash+"|"+run.slice(0,8)));
  const downloadEvent = page.waitForEvent("download");
  await dialog.getByRole("button",{name:"Download technical export",exact:true}).click();
  const download = await downloadEvent;
  const exported = readFileSync((await download.path())!, "utf8");
  expect(exported).toContain(rule);
  expect(exported).toContain(hash);
  await page.keyboard.press("Escape");
  await page.getByRole("button",{name:"Transfer velocity",exact:true}).click();
  await expect(page).toHaveURL(`/detection/${tenant}/edit/rules/${rule}?iterationId=${proposal}`);
});

test("proposal relationships use finding titles, captured versions and reviewer names", async ({page}) => {
  await page.route(`**/adaptation/proposals/${proposal}`, route => route.fulfill({json:{
    ...proposed,kind:"revise_scenario",scenario_id:tenant,baseline_iteration_id:run,baseline_version:4,
    supporting_observations:[{id:observation.observation_id,title:observation.title}],
    baseline:{scenario:{id:tenant,name:"Payment safeguards",live_iteration_id:run},rules:[]},
    content:{...content,definition:{...content.definition,outcome_justifications:{review:{rationale:"Based on rule:e1c3770f-9f63-4e6b-951c-ad7c9ea4c2f2",operational_effect:"Send for review"}}}},
  }}));
  await page.route(`**/adaptation/proposals/${proposal}/feedback`, route=>route.fulfill({json:{
    feedback:[{id:run,actor_id:tenant,actor_id_name:"Ama Mensah",action:"request_revision",revision:1,reason_code:"scope",explanation:"Review the lookback period",created_at:job.created_at}],pagination:{has_more:false},
  }}));
  await page.goto(`/ai-assist/runs/${run}/proposals/${proposal}`);
  await expect(page.getByRole("button",{name:observation.title,exact:true})).toBeVisible();
  await expect(page.getByText(/Captured version 4/)).toBeVisible();
  await page.getByText("Scoring, validation, comparison, and review history",{exact:true}).click();
  await page.getByRole("button",{name:"history",exact:true}).click();
  await expect(page.getByText("Ama Mensah",{exact:true})).toBeVisible();
  await page.getByRole("button",{name:"scoring",exact:true}).click();
  await expect(page.getByText("Based on saved rule",{exact:true})).toBeVisible();
  expect(await page.locator("body").innerText()).not.toContain("e1c3770f-9f63-4e6b-951c-ad7c9ea4c2f2");
  expect(await page.locator("body").innerText()).not.toContain(tenant);
  expect(await page.locator("body").innerText()).not.toContain(run.slice(0,8));
});

const historyScenario = "88888888-8888-4888-8888-888888888888";
const historyIteration = "99999999-9999-4999-8999-999999999999";
const historyRule = "44444444-4444-4444-8444-444444444444";
const historyFinding = `/ai-assist/runs/${run}/observations/repeated-transfers?confidence=high&category=coverage_gap`;

async function mockHistoryScenario(page: Page) {
  const scenario = {id:historyScenario,tenant_id:tenant,name:"Payment safeguards",description:"Fixture scenario",trigger_object_type:"transactions",live_iteration_id:null};
  await page.route("**/api/data-model/**", route=>route.fulfill({json:{data_model:{tables:{}}}}));
  await page.route("**/api/decisions/**", route=>{
    const path = new URL(route.request().url()).pathname;
    if(path.includes("/adaptation/")) return route.fallback();
    let json: unknown = {};
    if(path.endsWith(`/scenarios/${historyScenario}`)) json={scenario};
    else if(path.endsWith("/scenarios")) json={scenarios:[scenario]};
    else if(path.endsWith("/iterations")) json={iterations:[{id:historyIteration,scenario_id:historyScenario,version:4,status:"draft",trigger_formula:{constant:true}}]};
    else if(path.endsWith("/rules")) json={rules:[{id:historyRule,iteration_id:historyIteration,tenant_id:tenant,display_order:1,name:"Transfer velocity",description:"Repeated transfers",stable_rule_id:"transfer-velocity",rule_group:"",formula:{constant:true},score_modifier:25}]};
    else if(path.endsWith("/rule-functions")) json={rule_functions:[]};
    else if(path.endsWith("/rule-groups")) json={rule_groups:[]};
    else if(path.endsWith("/editor-identifiers")) json={payload_accessors:[],database_accessors:[],derived_accessors:[]};
    else if(path.endsWith("/custom-lists")) json={custom_lists:[]};
    else if(path.endsWith("/validation")) json={validation:{valid:true,errors:[],warnings:[]}};
    return route.fulfill({json});
  });
  await page.route("**/adaptation/runs/*/observations/*/evidence", route=>route.fulfill({json:[{
    evidence_id:"scenario:history",source_type:"scenario",source:{name:"Payment safeguards",scenario_id:historyScenario},explanation:"Captured scenario",
  }]}));
}

async function openScenarioFromFinding(page: Page) {
  await mockHistoryScenario(page);
  await page.goto(historyFinding);
  await page.getByRole("button",{name:"Payment safeguards",exact:true}).click();
  await expect(page).toHaveURL(`/detection/${historyScenario}`);
}

test("back icons retrace AI Assist, scenario, draft and rule navigation", async ({page})=>{
  await openScenarioFromFinding(page);
  await page.getByRole("link",{name:"Edit Scenario",exact:true}).click();
  await page.getByRole("button",{name:"Rules",exact:true}).click();
  await expect(page).toHaveURL(/tab=Rules/);
  const draftURL=page.url();
  await page.getByRole("link",{name:"Transfer velocity",exact:true}).click();
  await expect(page).toHaveURL(`/detection/${historyScenario}/edit/rules/${historyRule}?iterationId=${historyIteration}`);
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL(draftURL);
  await expect(page.getByRole("table",{name:"Scenario rules"})).toBeVisible();
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL(`/detection/${historyScenario}`);
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL(historyFinding);
});

test("history keeps filters, framework state and the source scroll position through reload and forward", async ({page})=>{
  await mockHistoryScenario(page);
  await page.route("**/adaptation/runs/*/observations/*/evidence",route=>route.fulfill({json:Array.from({length:35},(_,i)=>({
    evidence_id:`scenario:history-${i}`,source_type:"scenario",source:{name:`Scenario evidence ${i+1}`,scenario_id:historyScenario},explanation:"Saved coverage reference",
  }))}));
  await page.goto(historyFinding);
  await page.evaluate(()=>history.replaceState({...history.state,navigationTest:"retained"},""));
  const evidence=page.getByRole("button",{name:"Scenario evidence 35",exact:true});
  await evidence.scrollIntoViewIfNeeded();
  const scroll=await page.evaluate(()=>window.scrollY);
  expect(scroll).toBeGreaterThan(500);
  await evidence.click();
  await expect(page).toHaveURL(`/detection/${historyScenario}`);
  await page.reload();
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL(historyFinding);
  await expect(page.getByRole("table",{name:"Observation evidence"})).toBeVisible();
  await expect.poll(()=>page.evaluate(()=>window.scrollY)).toBeGreaterThan(scroll-80);
  expect(await page.evaluate(()=>history.state.navigationTest)).toBe("retained");
  await page.goForward();
  await expect(page).toHaveURL(`/detection/${historyScenario}`);
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL(historyFinding);
});

test("a directly opened scenario falls back inside the app rather than returning to an external page", async ({page})=>{
  await mockHistoryScenario(page);
  await page.goto("http://127.0.0.1:3199/health");
  await page.goto(`/detection/${historyScenario}`);
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL("/detection");
});

test("a direct rule in a new tab falls back to its captured iteration without a back loop", async ({page,context})=>{
  await openScenarioFromFinding(page);
  const tab=await context.newPage();
  await mockHistoryScenario(tab);
  await tab.goto(`/detection/${historyScenario}/edit/rules/${historyRule}?iterationId=${historyIteration}`);
  await tab.getByRole("button",{name:"Back",exact:true}).click();
  await expect(tab).toHaveURL(`/detection/${historyScenario}/edit?iterationId=${historyIteration}&tab=Rules`);
  await expect(tab.getByRole("table",{name:"Scenario rules"})).toBeVisible();
  await tab.getByRole("button",{name:"Back",exact:true}).click();
  await expect(tab).toHaveURL(`/detection/${historyScenario}`);
  await tab.close();
});

test("a replaced proposal entry does not manufacture an internal predecessor", async ({page})=>{
  await page.goto("http://127.0.0.1:3199/health");
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await expect(page).toHaveURL(`/ai-assist/runs/${run}/proposals/${proposal}`);
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL(`/ai-assist/runs/${run}/proposals`);
});

test("back history is reset when the authenticated session changes", async ({page,context})=>{
  await openScenarioFromFinding(page);
  await context.addCookies([{name:"case_test_session",value:"fixture-workflow",domain:"127.0.0.1",path:"/"}]);
  await page.reload();
  await page.getByRole("button",{name:"Back",exact:true}).click();
  await expect(page).toHaveURL("/detection");
});

test("reviews and manual runs work when randomUUID is unavailable (plain HTTP)", async ({ page }) => {
  // Browsers expose crypto.randomUUID only in secure contexts; a plain-HTTP
  // deployment must still generate idempotency keys (src/lib/create-uuid.ts).
  await page.addInitScript(() => { Object.defineProperty(Crypto.prototype, "randomUUID", { value: undefined }); });
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  let reviewKey = "";
  await page.route(`**/adaptation/proposals/${proposal}/feedback`, async (route) => {
    if (route.request().method() === "GET") return route.fulfill({ json: { feedback: [], pagination: { has_more: false } } });
    reviewKey = route.request().headers()["idempotency-key"] ?? "";
    return route.fulfill({ status: 409, json: { error: { message: "Another reviewer completed this proposal." } } });
  });
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await page.getByRole("button", { name: "Reject", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Reason", { exact: true }).selectOption("legitimate_pattern");
  await dialog.getByLabel("Explanation", { exact: true }).fill("Verified payroll processor");
  await dialog.getByRole("button", { name: "Save feedback" }).click();
  await expect(dialog.getByRole("alert")).toContainText("Another reviewer");
  expect(reviewKey).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);

  let runKey = "";
  const queued = { id: "99999999-9999-4999-8999-999999999999", status: "queued", requested_by: "fixture-reviewer", created_at: "2026-12-01T10:31:00Z" };
  await page.route(/\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/, async (route) => {
    if (route.request().method() === "POST") { runKey = route.request().headers()["idempotency-key"] ?? ""; return route.fulfill({ status: 202, json: queued }); }
    if (new URL(route.request().url()).pathname.includes("/run-requests/")) return route.fulfill({ json: queued });
    return route.fulfill({ json: { run_requests: runKey ? [queued] : [], pagination: { has_more: false } } });
  });
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Manual review queued");
  expect(runKey).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  expect(errors).toEqual([]);
});

test("review items dropped during validation are listed on the run and its proposals", async ({ page }) => {
  const dropped = [
    {
      item_id: "proposal-1",
      section: "proposal",
      cause: "invalid",
      name: "Beneficiary payout burst",
      reasons: [
        "local/invalid_expression: definition.rules[0].formula ('Burst'): expected ',' or ')' in the arguments of agg( opened at character 5; found the end of the text (character 97, line 1 column 97); near: ...within('created_at', 'PT1H')<HERE>",
      ],
    },
    {
      item_id: "observation-2",
      section: "observation",
      cause: "cap",
      name: "Late-night uploads",
      reasons: ["exceeds the cap of 2 observations per response"],
    },
  ];
  await page.route(`**/adaptation/runs/${run}`, (route) =>
    route.fulfill({ json: { ...job, response_schema_version: 5, dropped_items: dropped } }),
  );
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(page.getByRole("heading", { name: "Dropped during validation", exact: true })).toBeVisible();
  const list = page.getByTestId("dropped-items");
  await expect(list.getByRole("listitem", { name: "Dropped proposal-1" })).toContainText("Proposal Beneficiary payout burst · proposal-1");
  await expect(list.getByRole("listitem", { name: "Dropped proposal-1" })).toContainText("still invalid after the last correction attempt");
  await expect(list.getByRole("listitem", { name: "Dropped proposal-1" })).toContainText("found the end of the text");
  await expect(list.getByRole("listitem", { name: "Dropped observation-2" })).toContainText("beyond the item limit of a model response");
  await expect(page.getByText("2 items were removed before this review was stored; they are not part of its observations or proposals")).toBeVisible();
  // Dropped proposals are not stored proposals: nothing can be approved from the list.
  await expect(list.getByRole("button")).toHaveCount(0);

  await page.route(`**/adaptation/proposals/${proposal}`, (route) =>
    route.fulfill({ json: { ...proposed, validation: { valid: true, run_dropped_items: dropped.slice(0, 1) } } }),
  );
  await page.goto(`/ai-assist/runs/${run}/proposals/${proposal}`);
  await expect(page.getByRole("heading", { name: "Dropped during validation", exact: true })).toBeVisible();
  await expect(page.getByText("1 other item of the review run that produced this proposal was removed during validation; it is not part of this proposal")).toBeVisible();
  await expect(page.getByTestId("dropped-items").getByRole("listitem", { name: "Dropped proposal-1" })).toContainText("Beneficiary payout burst");
});

test("review runs and proposals without dropped items show no dropped list", async ({ page }) => {
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(page.getByRole("heading", { name: "Coverage and limitations", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Dropped during validation" })).toHaveCount(0);
  await page.goto(`/ai-assist/runs/${run}/proposals/${proposal}`);
  await expect(page.getByRole("heading", { name: "Validation before publishing", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Dropped during validation" })).toHaveCount(0);
});
