import { expect, test } from "@playwright/test";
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
    if (p === "run-requests") return route.fulfill({json:{run_requests:[],pagination:{has_more:false}}});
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
test("sidebar, overview and saved transaction evidence", async ({ page }) => {
  await page.goto("/ai-assist");
  await expect(
    page
      .getByRole("navigation", { name: "Product navigation" })
      .getByRole("link", { name: "AI Assist", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText("Pending proposals", { exact: true }),
  ).toBeVisible();
  await page.getByRole("link", { name: /Repeated 9000 USD transfers/ }).click();
  await expect(
    page.getByRole("heading", { name: "AI assessment" }),
  ).toBeVisible();
  await page.getByRole("button", { name: /payment-1/ }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("9000", { exact: true })).toBeVisible();
  await expect(
    dialog.getByText("Amount above 10000", { exact: true }),
  ).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(page.getByRole("button", { name: /payment-1/ })).toBeFocused();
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
  await expect(
    page.getByRole("heading", { name: "Progress timeline" }),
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
  await page.getByRole("button", { name: /payment-1/ }).click();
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


test("manual review queues once and displays its source without changing scheduled history", async ({ page }) => {
  const queued = {id:"99999999-9999-4999-8999-999999999999",status:"queued",requested_by:"fixture-reviewer",created_at:"2026-12-01T10:31:00Z"};
  let accepted = false;
  let posts = 0;
  await page.route(/\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/, async route => {
    if(route.request().method()==="POST") {
      expect(route.request().postDataJSON()).toEqual({});
      expect(route.request().headers()["idempotency-key"]).toMatch(/^[0-9a-f-]{36}$/);
      posts++;accepted=true;
      return route.fulfill({status:202,json:queued});
    }
    if(new URL(route.request().url()).pathname.includes("/run-requests/")) return route.fulfill({json:queued});
    return route.fulfill({json:{run_requests:accepted?[queued]:[],pagination:{has_more:false}}});
  });
  await page.goto("/ai-assist");
  await page.getByRole("button",{name:"Run review",exact:true}).click();
  await expect(page.getByRole("button",{name:"Review queued"})).toBeDisabled();
  await expect(page.getByRole("status")).toContainText("Manual review queued");
  await page.getByRole("link",{name:"Run history",exact:true}).click();
  await expect(page.getByRole("heading",{name:"Manual review requests"})).toBeVisible();
  await expect(page.getByText("Requested by fixture-reviewer")).toBeVisible();
  await expect(page.locator(`a[href="/ai-assist/runs/${run}"]`).getByText("scheduled",{exact:true})).toBeVisible();
  await page.getByRole("combobox",{name:"trigger source"}).selectOption("scheduled");
  await expect(page).toHaveURL(/trigger_source=scheduled/);
  expect(posts).toBe(1);
});

test("manual review retries keep the idempotency key after an ambiguous failure", async ({page}) => {
  const keys:string[]=[];
  await page.route(/\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/,async route=>{
    if(route.request().method()==="GET")return route.fulfill({json:new URL(route.request().url()).pathname.includes("/run-requests/") ? {id:"99999999-9999-4999-8999-999999999999",status:"queued",requested_by:"fixture-reviewer",created_at:new Date().toISOString()} : {run_requests:[],pagination:{has_more:false}}});
    keys.push(route.request().headers()["idempotency-key"]);
    if(keys.length===1)return route.fulfill({status:503,json:{error:{message:"Temporary request failure"}}});
    return route.fulfill({status:202,json:{id:"99999999-9999-4999-8999-999999999999",status:"queued",requested_by:"fixture-reviewer",created_at:"2026-12-01T10:31:00Z"}});
  });
  await page.goto("/ai-assist");
  await page.getByRole("button",{name:"Run review",exact:true}).click();
  await expect(page.getByText("Temporary request failure")).toBeVisible();
  await page.getByRole("button",{name:"Retry",exact:true}).click();
  await expect.poll(()=>keys.length).toBe(2);
  expect(keys[1]).toBe(keys[0]);
});

test("manual review sends the selected UTC range and retains it on retry", async ({ page }) => {
  const end = new Date(Math.floor(Date.now() / 3600000) * 3600000 - 24 * 3600000);
  const start = new Date(end.getTime() - 6 * 3600000);
  const commands: unknown[] = [];
  const keys: string[] = [];
  await page.route(/\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/, async route => {
    if (route.request().method() === "GET") return route.fulfill({ json: new URL(route.request().url()).pathname.includes("/run-requests/") ? {id:"99999999-9999-4999-8999-999999999999",status:"queued",requested_by:"fixture-reviewer",created_at:new Date().toISOString()} : { run_requests: [], pagination: { has_more: false } } });
    commands.push(route.request().postDataJSON());
    keys.push(route.request().headers()["idempotency-key"]);
    if (commands.length === 1) return route.fulfill({ status: 503, json: { error: { message: "Retry the selected range" } } });
    return route.fulfill({ status: 202, json: { id: "99999999-9999-4999-8999-999999999999", status: "queued" } });
  });
  await page.goto("/ai-assist");
  await page.getByRole("combobox", { name: "Review period", exact: true }).selectOption("custom");
  await page.getByLabel("Review from (UTC)", { exact: true }).fill(start.toISOString().slice(0, 16));
  await page.getByLabel("Review until (UTC)", { exact: true }).fill(end.toISOString().slice(0, 16));
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await expect(page.getByText("Retry the selected range", { exact: true })).toBeVisible();
  await expect(page.getByLabel("Review from (UTC)", { exact: true })).toBeDisabled();
  await page.getByRole("button", { name: "Retry", exact: true }).click();
  await expect.poll(() => commands.length).toBe(2);
  expect(commands).toEqual(Array(2).fill({ window_start: start.toISOString(), window_end: end.toISOString() }));
  expect(keys[1]).toBe(keys[0]);
});

test("manual review rejects incomplete and oversized ranges before enqueue", async ({ page }) => {
  await page.goto("/ai-assist");
  await page.getByRole("combobox", { name: "Review period", exact: true }).selectOption("custom");
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeDisabled();
  const end = new Date(Math.floor(Date.now() / 3600000) * 3600000 - 24 * 3600000);
  await page.getByLabel("Review from (UTC)", { exact: true }).fill(new Date(end.getTime() - 25 * 3600000).toISOString().slice(0, 16));
  await page.getByLabel("Review until (UTC)", { exact: true }).fill(end.toISOString().slice(0, 16));
  await expect(page.getByText(/^Choose whole UTC hours/)).toContainText("1 to 24 hours");
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeDisabled();
  await page.getByRole("combobox", { name: "Review period", exact: true }).selectOption("24");
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeEnabled();
});

test("manual review shows queued then opens live progress and reports completion", async ({ page }) => {
  let phase: "queued" | "running" | "completed" = "queued";
  let submitted = false;
  const requestId = "99999999-9999-4999-8999-999999999999";
  const currentRequest = () => ({ id: requestId, status: phase, requested_by: "fixture-reviewer", created_at: new Date().toISOString(), ...(phase === "queued" ? {} : { run_id: run, started_at: new Date().toISOString() }) });
  await page.route(/\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/, async route => {
    if (route.request().method() === "POST") { submitted = true; return route.fulfill({ status: 202, json: currentRequest() }); }
    return route.fulfill({ json: new URL(route.request().url()).pathname.includes("/run-requests/") ? currentRequest() : { run_requests: submitted ? [currentRequest()] : [], pagination: { has_more: false } } });
  });
  await page.route(`**/adaptation/runs/${run}`, route => route.fulfill({ json: { ...job, status: phase === "completed" ? "completed" : "running", stage: phase === "completed" ? "review.completed" : "codex.request", proposal_count: 0, summary: phase === "completed" ? "No new proposal is recommended: existing rules cover the observed pattern." : undefined } }));
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await expect(page.getByRole("button", { name: "Review queued", exact: true })).toBeDisabled();
  await expect(page.getByText(/Waiting to start\. The reviewer is notified now/)).toBeVisible();
  phase = "running";
  await expect(page).toHaveURL(`/ai-assist/runs/${run}`);
  await expect(page.getByRole("button", { name: "Review running", exact: true })).toBeDisabled();
  await expect(page.getByRole("region", { name: "Review progress" }).getByText("Analysing activity", { exact: true }).first()).toBeVisible();
  phase = "completed";
  await expect(page.getByRole("region", { name: "Review progress" }).getByText("Review completed", { exact: true })).toBeVisible();
  await expect(page.getByText(/No new proposals recommended/)).toBeVisible();
  await expect(page.getByText("No new proposal is recommended: existing rules cover the observed pattern.", { exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeEnabled();
});

test("manual request failure stays visible and allows a new request", async ({ page }) => {
  let failed = false;
  let submitted = false;
  const currentRequest = () => ({ id: "99999999-9999-4999-8999-999999999999", status: failed ? "failed" : "queued", requested_by: "fixture-reviewer", created_at: new Date().toISOString(), failure_code: failed ? "worker_start_failed" : null });
  await page.route(/\/adaptation\/run-requests(?:\/[^?]+)?(?:\?.*)?$/, async route => {
    if (route.request().method() === "POST") { submitted = true; return route.fulfill({ status: 202, json: currentRequest() }); }
    return route.fulfill({ json: new URL(route.request().url()).pathname.includes("/run-requests/") ? currentRequest() : { run_requests: submitted ? [currentRequest()] : [], pagination: { has_more: false } } });
  });
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  await expect(page.getByText("Manual review queued", { exact: true })).toBeVisible();
  failed = true;
  await expect(page.getByText("Manual review failed", { exact: true })).toBeVisible();
  await expect(page.getByText(/worker start failed/)).toBeVisible();
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeEnabled();
});
