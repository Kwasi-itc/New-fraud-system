import { expect, test } from "@playwright/test";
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
    transaction_samples: [{
      object_type: "transactions", decision_samples: 30, decision_samples_with_fields: 28,
      ingestion_samples: 10, ingestion_samples_with_fields: 9,
      fields_available: ["amount", "currency"], fields_allowed: ["amount", "currency", "date"],
    }],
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
    page.getByRole("heading", { name: "Why this matters" }),
  ).toBeVisible();
  await page.getByRole("button", { name: "payment-1", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("9000", { exact: true })).toBeVisible();
  await expect(
    dialog.getByText("Amount above 10000", { exact: true }),
  ).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "payment-1", exact: true }),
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
test("new rules are explained before technical formulas", async ({ page }) => {
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await expect(page.getByRole("heading", { name: "What will change" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "New rule: Repeated transfer pattern" })).toBeVisible();
  await expect(page.getByText("50 points when this rule matches.", { exact: true })).toBeVisible();
  const details = page.locator("details").filter({ hasText: "View technical rule details" }).first();
  await expect(details).not.toHaveAttribute("open", "");
  await details.getByText("View technical rule details", { exact: true }).click();
  await expect(details).toHaveAttribute("open", "");
  await expect(details.getByText("Review repeated transfers", { exact: true })).toBeVisible();
});

test("revisions describe updates and preserved rules without claiming score changes", async ({ page }) => {
  await page.route(`**/adaptation/proposals/${proposal}`, (route) => route.fulfill({ json: {
    ...proposed, kind: "revise_scenario",
    baseline: { rules: [{ id: "stable-a", description: "Count all recent payments", score_modifier: 50 }] },
    comparison: {
      trigger_changed: false,
      rules: [{index: 0, change: "changed", before_score: 50, after_score: 50}, {index: 1, change: "preserved", before_score: 25, after_score: 25}],
      thresholds: [{name: "score_review_threshold", before: 50, after: 50}, {name: "score_decline_threshold", before: 100, after: 125}],
    },
    content: {...content, rationale: "Only count payments up to the one being checked.", definition: {...content.definition, rules: [
      {...content.definition.rules[0], stable_rule_id: "stable-a", description: "Exclude payments made after the one being checked."},
      {...content.definition.rules[0], name: "Existing amount check", stable_rule_id: "stable-b", score_modifier: 25},
    ]}},
  }}));
  await page.goto(`/ai-assist/proposals/${proposal}`);
  await expect(page.getByRole("heading", { name: "Update rule: Repeated transfer pattern" })).toBeVisible();
  await expect(page.getByText("Currently: Count all recent payments", { exact: true })).toBeVisible();
  await expect(page.getByText("Proposed: Exclude payments made after the one being checked.", { exact: true })).toBeVisible();
  await expect(page.getByText("Keeps the existing 50 points.", { exact: true })).toBeVisible();
  await expect(page.getByText("1 existing rule stays the same.", { exact: true })).toBeVisible();
  await expect(page.getByText("Review: stays at 50 points.", { exact: true })).toBeVisible();
  await expect(page.getByText("Decline: 100 → 125 points.", { exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: /New rule: Existing amount check/ })).toHaveCount(0);
});

test("run coverage and mobile evidence remain readable", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(
    page.getByText(/Historical context is incomplete/),
  ).toBeVisible();
  await expect(page.getByRole("heading", { name: "Transaction details reviewed" })).toBeVisible();
  await expect(page.getByText("28 of 30 decision samples include transaction fields.", { exact: true })).toBeVisible();
  await expect(page.getByText("Fields available: amount, currency.", { exact: true })).toBeVisible();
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
  await page.getByRole("button", { name: "payment-1", exact: true }).click();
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
  await page.getByLabel("Entity type", { exact: true }).fill("customer");
  await page.getByLabel("Exact entity ID", { exact: true }).fill("customer-a");
  await page.getByRole("button", { name: "Apply entity filter" }).click();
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
      .getByText("User fixture-", { exact: true }),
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

test("manual review sends a 12:10 to 12:30 UTC range and retains it on retry", async ({
  page,
}) => {
  const end = new Date(
    Math.floor(Date.now() / 3600000) * 3600000 - 24 * 3600000,
  );
  end.setUTCHours(12, 30, 0, 0);
  const start = new Date(end.getTime() - 20 * 60000);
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
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("1 minute to 24 hours");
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

test("manual review accepts a completed minute and rejects reversed, future and subminute bounds", async ({ page }) => {
  await page.clock.setFixedTime(new Date("2026-12-07T12:30:45Z"));
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await page.getByRole("combobox", { name: "Review period", exact: true }).selectOption("custom");
  const from = page.getByLabel("Review from (UTC)", { exact: true });
  const until = page.getByLabel("Review until (UTC)", { exact: true });
  const queue = page.getByRole("button", { name: "Queue review", exact: true });
  await from.fill("2026-12-07T12:29");
  await until.fill("2026-12-07T12:30");
  await expect(queue).toBeEnabled();
  await expect(from).toHaveAttribute("step", "60");
  await expect(until).toHaveAttribute("step", "60");
  await until.fill("2026-12-07T12:31");
  await expect(queue).toBeDisabled();
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("future or incomplete minute");
  await until.fill("2026-12-07T12:28");
  await expect(queue).toBeDisabled();
  await until.fill("2026-12-07T12:29");
  await expect(queue).toBeDisabled();
  await from.fill("2026-12-07T12:29:30");
  await until.fill("2026-12-07T12:30");
  await expect(queue).toBeDisabled();
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("whole-minute precision");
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
    .getByRole("link", { name: "Back to run history", exact: true })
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
