import { expect, test, type Page, type Route } from "@playwright/test";

// Browser contract of the AI Assist tenant setup assistant against mocked
// decision-engine and ingestion APIs (the shapes of DESIGN section 4).
const tenant = "11111111-1111-4111-8111-111111111111",
  run = "56565656-5656-4565-8565-565656565656",
  setupId = "78787878-7878-4787-8787-787878787878",
  legacyId = "79797979-7979-4797-8797-797979797979";

const job = {
  id: run,
  mode: "setup",
  trigger_source: "manual",
  status: "completed",
  created_at: "2026-12-01T10:00:00Z",
  updated_at: "2026-12-01T10:02:00Z",
  window_start: "2026-11-24T10:00:00Z",
  window_end: "2026-12-01T10:00:00Z",
  observation_count: 0,
  proposal_count: 1,
  projection_version: 1,
};
const amountZ = '{"function":"z_score","named_children":{"value":{"function":"payload","children":[{"constant":"amount"}]},"profile":{"constant":"wa_key_amount"}}}';
const content = {
  schema_version: 1,
  title: "Tenant setup suggestion",
  object_type: "wallet_transactions",
  summary: "A starting point for card top-ups and payouts.",
  limitations: ["No ingested records were available; the sample is empty."],
  definitions: [
    { item_id: "def-amount", kind: "profile", name: "wa_key_amount", table_name: "wallet_transactions", entity_field: "api_key_id", time_field: "created_at", value_field: "amount", partition_field: null, segment_field: null, value_window_days: 30, min_samples: 20, cardinality_cap: null, retention_days: null, reason: "Typical amount per API key, so unusual amounts stand out.", fraud_pattern: "Stolen API key draining funds" },
    { item_id: "def-device", kind: "seen_value_set", name: "wa_key_destinations", table_name: "wallet_transactions", entity_field: "api_key_id", time_field: null, value_field: "destination_account", partition_field: null, segment_field: null, value_window_days: null, min_samples: null, cardinality_cap: 500, retention_days: 90, reason: "Remember the accounts each key pays out to.", fraud_pattern: "Payouts to a new mule account" },
  ],
  feature_set: {
    item_id: "feature_set", name: "wallet_baseline", object_type: "wallet_transactions", description: "Amount and destination novelty", reason: "Inputs for an unsupervised anomaly model.",
    features: [
      { item_id: "feat-amount", name: "amount_z", kind: "numeric", expression_json: amountZ, categories: [], impute: 0, missing_indicator: true, reason: "How unusual the amount is for this key.", depends_on: [{ kind: "profile", name: "wa_key_amount", source: "proposed", item_id: "def-amount" }] },
    ],
  },
  scenario: {
    item_id: "scenario", title: "Wallet starter rules", object_type: "wallet_transactions", description: "Starter rules for a new wallet tenant",
    trigger_formula_json: '{"constant":true}', score_review_threshold: 30, score_block_and_review_threshold: 60, score_decline_threshold: 90,
    threshold_reason: "One strong signal reviews; two signals block.",
    rules: [
      { item_id: "rule-amount", name: "Unusual amount for key", description: "Amount far above the key's usual", formula_json: '{"function":"gte","children":[' + amountZ + ',{"constant":4}]}', score_modifier: 35, reason: "Large deviation from the key's history.", fraud_pattern: "Stolen API key", depends_on: [{ kind: "profile", name: "wa_key_amount", source: "proposed", item_id: "def-amount" }] },
      { item_id: "rule-destination", name: "New payout destination", description: "First payout to this account", formula_json: '{"function":"is_novel","named_children":{"set":{"constant":"wa_key_destinations"},"value":{"function":"payload","children":[{"constant":"destination_account"}]},"lookback":{"constant":"P30D"}}}', score_modifier: 30, reason: "New destinations precede mule payouts.", fraud_pattern: "Mule account payout", depends_on: [{ kind: "seen_value_set", name: "wa_key_destinations", source: "proposed", item_id: "def-device" }] },
    ],
  },
};
type ItemState = { item_id: string; status: string; version: number; reason?: string; applied?: Record<string, unknown> };
type Calls = { method: string; path: string; body?: unknown; key?: string }[];

function legacy() {
  return {
    id: legacyId, run_id: run, title: "Transfer velocity review", kind: "new_scenario", object_type: "transactions", status: "pending",
    review_version: 0, revision: 1, baseline_current: true, created_at: job.created_at, validation: { valid: true },
    content: { rationale: "Legacy", expected_impact: "", limitations: [], validation_plan: [], observation_ids: [],
      definition: { trigger_formula_json: '{"constant":true}', score_review_threshold: 50, score_block_and_review_threshold: 75, score_decline_threshold: 100,
        rules: [{ name: "Legacy rule", description: "", stable_rule_id: "", formula_json: '{"constant":true}', score_modifier: 50, score_justification: { rationale: "r" } }],
        scoring_calibration: { status: "provisional", limitations: [] }, outcome_justifications: {}, outcome_examples: [] } },
  };
}

type Deployment = { provider: string; model: string; scheduled_reviews_enabled: boolean; reported_at: string } | null;
type SettingsState = { model_calls_enabled: boolean; explicit: boolean; version: number; reason: string | null; updated_by: string | null; updated_by_name: string | null; updated_at: string | null; deployment: Deployment };
type SettingEvent = { id: string; model_calls_enabled: boolean; previous_enabled: boolean | null; reason: string | null; actor_id: string; actor_name: string | null; version: number; occurred_at: string };
const openRouter: Deployment = { provider: "openrouter", model: "example/model-1", scheduled_reviews_enabled: true, reported_at: "2026-12-01T09:00:00Z" };

async function mock(page: Page, options: { content?: Record<string, unknown>; items?: ItemState[]; applyErrors?: Record<string, { status: number; json: unknown }>; settings?: Partial<SettingsState>; events?: SettingEvent[]; refuseRequests?: boolean } = {}) {
  const items = new Map((options.items ?? []).map((i) => [i.item_id, { ...i }]));
  const calls: Calls = [];
  const requests: Record<string, unknown>[] = [];
  let settings: SettingsState = { model_calls_enabled: true, explicit: true, version: 3, reason: null, updated_by: null, updated_by_name: null, updated_at: null, deployment: openRouter, ...options.settings };
  const events: SettingEvent[] = [...(options.events ?? [])];
  const proposal = () => ({
    id: setupId, run_id: run, title: "Tenant setup suggestion", kind: "tenant_setup", object_type: "wallet_transactions", status: "pending",
    review_version: 0, revision: 1, created_at: job.created_at, validation: { valid: true }, generator: { provider: "openrouter", model: "example/model-1" },
    content: options.content ?? content, setup: { items: [...items.values()], scenario_draft: null },
  });
  await page.route("**/api/decisions/tenants/*/adaptation/**", async (route: Route) => {
    const request = route.request();
    const u = new URL(request.url());
    expect(u.pathname).toContain(tenant);
    const p = u.pathname.split("/adaptation/")[1];
    const method = request.method();
    if (method !== "GET") calls.push({ method, path: p, body: request.postDataJSON(), key: request.headers()["idempotency-key"] });
    if (p === "run-requests" && method === "POST") {
      if (options.refuseRequests || !settings.model_calls_enabled)
        return route.fulfill({ status: 409, json: { error: { code: "model_calls_disabled", message: "AI Assist model calls are off for this tenant. An administrator must enable AI Assist for this tenant before its data is sent to a model provider." } } });
      const created = { id: "12121212-1212-4121-8121-121212121212", status: "queued", mode: "setup", has_description: true, requested_by: "analyst", created_at: "2026-12-01T11:00:00Z" };
      requests.unshift(created);
      return route.fulfill({ status: 202, json: created });
    }
    if (p === "run-requests") return route.fulfill({ json: { run_requests: requests, pagination: { has_more: false } } });
    if (p.startsWith("run-requests/")) return route.fulfill({ json: requests[0] });
    if (p === "settings" && method === "PUT") {
      const body = request.postDataJSON();
      if (body.expected_version !== settings.version)
        return route.fulfill({ status: 409, json: { error: { code: "review_conflict", message: "AI Assist settings were changed by someone else. Refresh and try again." } } });
      const version = settings.version + 1;
      events.unshift({ id: `event-${version}`, model_calls_enabled: body.model_calls_enabled, previous_enabled: settings.explicit ? settings.model_calls_enabled : null, reason: body.reason || null, actor_id: "analyst", actor_name: "Test investigator", version, occurred_at: "2026-12-01T12:00:00Z" });
      settings = { ...settings, model_calls_enabled: body.model_calls_enabled, explicit: true, reason: body.reason || null, version, updated_by: "analyst", updated_by_name: "Test investigator", updated_at: "2026-12-01T12:00:00Z" };
      return route.fulfill({ json: settings });
    }
    if (p === "settings/events") return route.fulfill({ json: { events, pagination: { has_more: false } } });
    if (p === "settings") return route.fulfill({ json: settings });
    if (p === "runs") return route.fulfill({ json: { runs: [job], pagination: { has_more: false } } });
    if (p === `runs/${run}`) return route.fulfill({ json: job });
    if (p === `runs/${run}/events`) return route.fulfill({ json: [] });
    if (p === `runs/${run}/attempts`)
      return route.fulfill({ json: [
        { attempt: 1, created_at: job.created_at, validation: { valid: false }, generator: { provider: "openrouter", model: "example/model-1", latency_ms: 4200, retries: 1, usage: { input_tokens: 1200, output_tokens: 800, cost_usd: 0.0123 } } },
        { attempt: 2, created_at: job.created_at, validation: { valid: true }, generator: null },
      ] });
    if (p === `runs/${run}/proposals`)
      return route.fulfill({ json: [
        { proposal_id: setupId, title: "Tenant setup suggestion", status: "pending", duplicate: false },
        { proposal_id: legacyId, title: "Transfer velocity review", status: "pending", duplicate: false },
      ] });
    if (p === `proposals/${setupId}`) return route.fulfill({ json: proposal() });
    if (p === `proposals/${legacyId}`) return route.fulfill({ json: legacy() });
    if (p.endsWith("/feedback")) return route.fulfill({ json: { feedback: [], pagination: { has_more: false } } });
    const decision = p.match(/^proposals\/[^/]+\/setup-items\/([^/]+)\/decision$/);
    if (decision) {
      const body = request.postDataJSON();
      const id = decodeURIComponent(decision[1]);
      const next = { item_id: id, status: body.decision === "accept" ? "accepted" : "rejected", version: (items.get(id)?.version ?? 0) + 1, reason: body.reason, actor_id: "analyst" };
      items.set(id, next);
      return route.fulfill({ json: next });
    }
    if (p === `proposals/${setupId}/setup-apply`) {
      const { section } = request.postDataJSON();
      const failure = options.applyErrors?.[section];
      if (failure) return route.fulfill(failure);
      const applied = (ids: string[], value: Record<string, unknown>) => ids.forEach((id) => { if (items.get(id)?.status === "accepted" || id === "feature_set") items.set(id, { item_id: id, status: "applied", version: (items.get(id)?.version ?? 0) + 1, applied: value }); });
      if (section === "definitions") applied(["def-amount", "def-device"], { definition_id: "d1", status: "backfilling" });
      if (section === "feature_set") applied(["feat-amount", "feature_set"], { feature_set_id: "fs-1", version_id: "v-1", version: 1 });
      if (section === "scenario") applied(["scenario", "rule-amount", "rule-destination"], { scenario_id: "sc-1", iteration_id: "it-1", editor_path: "/detection/sc-1/edit?iterationId=it-1" });
      return route.fulfill({ json: { section, items: [] } });
    }
    return route.fulfill({ status: 404, json: { error: { message: "Unknown fixture route" } } });
  });
  await page.route("**/api/ingestion/tenants/*/{profiles,seen-value-sets}", async (route) => {
    const request = route.request();
    const p = new URL(request.url()).pathname.split("/api/ingestion/")[1];
    calls.push({ method: request.method(), path: "ingestion:" + p.split("/").pop(), body: request.postDataJSON(), key: request.headers()["idempotency-key"] });
    return route.fulfill({ status: 201, json: { definitions: [] } });
  });
  return { calls, items };
}

async function signIn(page: Page, session = "fixture-admin") {
  await page.context().addCookies([{ name: "case_test_session", value: session, domain: "127.0.0.1", path: "/" }]);
}
const setupPage = `/ai-assist/runs/${run}/proposals/${setupId}`;
const allAccepted = ["def-amount", "feat-amount", "scenario", "rule-amount"].map((item_id) => ({ item_id, status: "accepted", version: 1 }));

test.beforeEach(async ({ request }) => {
  await request.get("http://127.0.0.1:3199/reset");
});

test("suggest a setup queues a setup request with the description", async ({ page }) => {
  await signIn(page);
  const { calls } = await mock(page);
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Suggest a setup" }).click();
  const dialog = page.getByRole("dialog", { name: "Suggest a setup" });
  await expect(dialog.getByText(/Data sent to the configured model provider/)).toBeVisible();
  await expect(dialog.getByText(/checked for syntax and type-correctness only/)).toBeVisible();
  await dialog.getByLabel("Business description").fill("Merchant wallet API with card top-ups");
  await expect(dialog.getByText("37 / 4000 characters")).toBeVisible();
  await dialog.getByRole("button", { name: "Queue setup suggestion" }).click();
  await expect(dialog).toHaveCount(0);
  const post = calls.find((c) => c.path === "run-requests");
  expect(post?.body).toEqual({ mode: "setup", description: "Merchant wallet API with card top-ups" });
  expect(post?.key).toMatch(/^[0-9a-f-]{36}$/);
  await expect(page.getByRole("table", { name: "Manual review requests" })).toContainText("Tenant setup suggestion");
  await expect(page.getByText(/Setup suggestion queued/)).toBeVisible();
});

test("setup proposal is grouped with reasons, dependencies and the honest notice", async ({ page }) => {
  await signIn(page);
  await mock(page);
  await page.goto(setupPage);
  for (const heading of ["Definitions", "Model features", "Rules", "Apply accepted items"])
    await expect(page.getByRole("heading", { name: heading, exact: true })).toBeVisible();
  await expect(page.getByRole("note").filter({ hasText: "These are suggestions from a language model. They were checked for syntax and type-correctness only, not for effectiveness. Nothing is published, bound to an alias, or trained by the assistant." })).toBeVisible();
  await expect(page.getByText("Typical amount per API key, so unusual amounts stand out.")).toBeVisible();
  await expect(page.getByText("Targets: Payouts to a new mule account")).toBeVisible();
  await expect(page.getByTestId("dependency-chip").first()).toContainText("Profile wa_key_amount · proposed · pending");
  await expect(page.getByTestId("proposal-generator")).toHaveText("Generated by OpenRouter · example/model-1");
  await expect(page.getByRole("button", { name: "Approve and create draft" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Request revision" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Reject the whole suggestion" })).toBeVisible();
});

test("items dropped during validation are listed with their reasons and cannot be decided", async ({ page }) => {
  await signIn(page);
  const scenario = { ...content.scenario, rules: [{ ...content.scenario.rules[0], formula_text: "gte(z_score(value: $amount, profile: 'wa_key_amount'), 4)" }] };
  const partial = {
    ...content,
    response_schema_version: 2,
    scenario,
    limitations: [...content.limitations, "Dropped during validation: 2 item(s) (rule-velocity, rule-burst) are not part of this suggestion; dropped_items lists each one with its reasons."],
    dropped_items: [
      { item_id: "rule-velocity", section: "rule", cause: "invalid", name: "Key velocity", reasons: ["local/invalid_expression: formula: expected ',' or ')' in the arguments of agg( opened at character 5; found the end of the text (character 88, line 1 column 88); near: ...within('created_at', 'PT1H')<HERE>"] },
      { item_id: "rule-burst", section: "rule", cause: "dependency", name: "Burst to new destinations", reasons: ["depends on dropped seen_value_set wa_new_set (def-new-set)"] },
    ],
  };
  await mock(page, { content: partial });
  await page.goto(setupPage);
  await expect(page.getByRole("heading", { name: "Dropped during validation", exact: true })).toBeVisible();
  const dropped = page.getByTestId("dropped-items");
  await expect(dropped.getByRole("listitem", { name: "Dropped rule-velocity" })).toContainText("Rule Key velocity · rule-velocity");
  await expect(dropped.getByRole("listitem", { name: "Dropped rule-velocity" })).toContainText("still invalid after the last correction attempt");
  await expect(dropped.getByRole("listitem", { name: "Dropped rule-velocity" })).toContainText("found the end of the text");
  await expect(dropped.getByRole("listitem", { name: "Dropped rule-burst" })).toContainText("depends on a dropped item");
  await expect(dropped.getByRole("listitem", { name: "Dropped rule-burst" })).toContainText("depends on dropped seen_value_set wa_new_set (def-new-set)");
  await expect(page.getByText(/Dropped during validation: 2 item\(s\)/)).toBeVisible();
  // Dropped items are not reviewable items: no accept/reject controls exist for them.
  await expect(page.getByRole("article", { name: "Key velocity" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: /Key velocity/ })).toHaveCount(0);
  await expect(page.getByTestId("model-expression")).toHaveText("As written by the model: gte(z_score(value: $amount, profile: 'wa_key_amount'), 4)");
});

test("without dropped items there is no dropped list", async ({ page }) => {
  await signIn(page);
  await mock(page);
  await page.goto(setupPage);
  await expect(page.getByRole("heading", { name: "Rules", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Dropped during validation" })).toHaveCount(0);
  await expect(page.getByTestId("model-expression")).toHaveCount(0);
});

test("accepting and rejecting items; a rule on a rejected definition cannot be accepted", async ({ page }) => {
  await signIn(page);
  const { calls } = await mock(page);
  await page.goto(setupPage);
  await page.getByRole("button", { name: "Accept definition wa_key_amount" }).click();
  await expect.poll(() => calls.filter((c) => c.path.includes("/setup-items/")).length).toBe(1);
  const accept = calls.find((c) => c.path.endsWith("def-amount/decision"))!;
  expect(accept.body).toEqual({ revision: 1, decision: "accept", expected_version: 0 });
  expect(accept.key).toMatch(/^[0-9a-f-]{36}$/);
  await page.getByRole("button", { name: "Reject definition wa_key_destinations" }).click();
  const dialog = page.getByRole("dialog", { name: "Reject definition wa_key_destinations" });
  await expect(dialog.getByRole("button", { name: "Reject item" })).toBeDisabled();
  await dialog.getByLabel("Rejection reason").fill("We do not store destination accounts");
  await dialog.getByRole("button", { name: "Reject item" }).click();
  await expect(dialog).toHaveCount(0);
  expect(calls.find((c) => c.path.endsWith("def-device/decision"))!.body).toEqual({ revision: 1, decision: "reject", expected_version: 0, reason: "We do not store destination accounts" });
  const rule = page.getByRole("article", { name: "New payout destination" });
  await expect(rule.getByText(/Depends on rejected or missing proposed definitions \(wa_key_destinations\)/)).toBeVisible();
  await expect(rule.getByRole("button", { name: "Accept rule New payout destination" })).toBeDisabled();
  await expect(page.getByRole("article", { name: "Unusual amount for key" }).getByTestId("dependency-chip")).toContainText("proposed · accepted");
});

test("apply runs definitions through ingestion, then feature set and scenario in order", async ({ page }) => {
  await signIn(page);
  const { calls } = await mock(page, { items: allAccepted });
  await page.goto(setupPage);
  await page.getByRole("button", { name: "Create accepted definitions" }).click();
  await expect(page.getByRole("list", { name: "Ingestion results" })).toContainText("wa_key_amount: created");
  await page.getByRole("button", { name: "Create the feature set version" }).click();
  await expect(page.getByRole("link", { name: "Open the created feature set" })).toHaveAttribute("href", "/models/feature-sets/fs-1");
  await page.getByRole("button", { name: "Create the scenario draft" }).click();
  await expect(page.getByRole("link", { name: "Open the created scenario draft" })).toHaveAttribute("href", "/detection/sc-1/edit?iterationId=it-1");
  const writes = calls.filter((c) => c.method === "POST");
  expect(writes.map((c) => c.path)).toEqual(["ingestion:profiles", `proposals/${setupId}/setup-apply`, `proposals/${setupId}/setup-apply`, `proposals/${setupId}/setup-apply`]);
  expect(writes[0].key).toBe(`ai-setup:${setupId}:1:def-amount`);
  expect(writes[0].body).toEqual({ name: "wa_key_amount", table_name: "wallet_transactions", entity_field: "api_key_id", time_field: "created_at", value_field: "amount", value_window_days: 30, min_samples: 20 });
  expect(writes.slice(1).map((c) => (c.body as { section: string }).section)).toEqual(["definitions", "feature_set", "scenario"]);
  expect(writes.slice(1).every((c) => /^[0-9a-f-]{36}$/.test(c.key ?? ""))).toBe(true);
});

test("a definition that is still being built is explained and can be retried", async ({ page }) => {
  await signIn(page);
  await mock(page, {
    items: allAccepted.map((i) => (i.item_id === "def-amount" ? { ...i, status: "applied", applied: { definition_id: "d1", status: "backfilling" } } : i)),
    applyErrors: { feature_set: { status: 409, json: { error: { code: "dependencies_not_ready", message: "A statistical definition is not ready.", details: [{ name: "wa_key_amount", status: "backfilling", message: "profile is still being built" }] } } } },
  });
  await page.goto(setupPage);
  await page.getByRole("button", { name: "Create the feature set version" }).click();
  const alert = page.getByRole("alert").filter({ hasText: "A statistical definition is not ready." });
  await expect(alert).toContainText("Apply this step again once its status is ready");
  await expect(alert).toContainText("wa_key_amount: profile is still being built (status backfilling)");
  await expect(page.getByRole("button", { name: "Create the feature set version" })).toBeEnabled();
});

test("controls follow permissions", async ({ page }) => {
  await signIn(page, "fixture-ai-reader");
  await mock(page, { items: allAccepted });
  await page.goto("/ai-assist");
  await expect(page.getByRole("heading", { name: "Run history" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Suggest a setup" })).toHaveCount(0);
  await expect(page.getByText("Only an administrator with the clients:approve-sensitive permission can enable or disable AI Assist for this tenant.")).toBeVisible();
  await page.goto(setupPage);
  await expect(page.getByRole("heading", { name: "Definitions", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Accept / })).toHaveCount(0);
  await expect(page.getByText("Applying requires the adaptation:approve permission.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Create accepted definitions" })).toBeDisabled();
  await expect(page.getByText("Requires the scenarios:write permission to create scenario drafts.")).toBeVisible();
  await page.context().clearCookies();
  await signIn(page, "fixture-ai-reviewer");
  await page.goto(setupPage);
  await expect(page.getByRole("button", { name: "Accept definition wa_key_destinations" })).toBeEnabled();
  await expect(page.getByRole("button", { name: "Create the scenario draft" })).toBeDisabled();
});

test("model-call kill switch is changed with a reason and the expected version", async ({ page }) => {
  await signIn(page);
  const { calls } = await mock(page);
  await page.goto("/ai-assist");
  const card = page.getByRole("region", { name: "Model calls for this tenant" });
  await expect(card).toContainText("Enabled");
  await expect(card.getByTestId("model-calls-provider")).toContainText("OpenRouter · example/model-1");
  await card.getByRole("button", { name: "Disable AI Assist for this tenant…" }).click();
  const dialog = page.getByRole("dialog", { name: "Disable AI Assist for this tenant" });
  await dialog.getByLabel("Reason for the change").fill("Pending data-processing review");
  await dialog.getByRole("button", { name: "Disable AI Assist", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(card.getByTestId("model-calls-state")).toContainText("AI Assist is off for this tenant.");
  await expect(card.getByTestId("model-calls-latest")).toContainText("Disabled by You");
  expect(calls.find((c) => c.path === "settings")!.body).toEqual({ model_calls_enabled: false, reason: "Pending data-processing review", expected_version: 3 });
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeDisabled();
});

const neverEnabled: Partial<SettingsState> = { model_calls_enabled: false, explicit: false, version: 0 };

test("disabled by default: buttons explain why and an administrator enables AI Assist naming the provider", async ({ page }) => {
  await signIn(page);
  const { calls } = await mock(page, { settings: neverEnabled });
  await page.goto("/ai-assist");
  const card = page.getByRole("region", { name: "Model calls for this tenant" });
  await expect(card).toContainText("Disabled");
  await expect(card.getByTestId("model-calls-state")).toContainText("AI Assist is off for this tenant (it has never been enabled).");
  await expect(card.getByTestId("model-calls-latest")).toHaveText("Nobody has enabled or disabled AI Assist for this tenant yet.");
  for (const name of ["Run review", "Suggest a setup"]) {
    const button = page.getByRole("button", { name, exact: true });
    await expect(button).toBeDisabled();
    await expect(button).toHaveAccessibleDescription(/AI Assist model calls are off for this tenant\. An administrator must enable AI Assist/);
  }
  await card.getByRole("button", { name: "Enable AI Assist for this tenant…" }).click();
  const dialog = page.getByRole("dialog", { name: "Enable AI Assist for this tenant" });
  await expect(dialog.getByTestId("enable-destination")).toHaveText("Enabling AI Assist sends this tenant's data to OpenRouter using the model example/model-1.");
  const enable = dialog.getByRole("button", { name: "Enable AI Assist", exact: true });
  await expect(enable).toBeDisabled();
  await dialog.getByLabel("Reason for the change").fill("DPA signed with the provider");
  await dialog.getByRole("checkbox", { name: "I approve sending this tenant's data to OpenRouter · example/model-1." }).check();
  await enable.click();
  await expect(dialog).toHaveCount(0);
  expect(calls.find((c) => c.path === "settings")!.body).toEqual({ model_calls_enabled: true, reason: "DPA signed with the provider", expected_version: 0 });
  await expect(card).toContainText("Enabled");
  await expect(card.getByTestId("model-calls-latest")).toContainText("Enabled by You");
  await card.getByText("Recent changes (1)").click();
  await expect(card.getByRole("list", { name: "AI Assist change history" })).toContainText("DPA signed with the provider");
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeEnabled();
  await expect(page.getByRole("button", { name: "Suggest a setup", exact: true })).toBeEnabled();
});

test("enabling without a reported provider says so before data is sent", async ({ page }) => {
  await signIn(page);
  await mock(page, { settings: { ...neverEnabled, deployment: null } });
  await page.goto("/ai-assist");
  const card = page.getByRole("region", { name: "Model calls for this tenant" });
  await expect(card.getByTestId("model-calls-provider")).toHaveText("No AI Assist worker has reported its model provider yet.");
  await card.getByRole("button", { name: "Enable AI Assist for this tenant…" }).click();
  const dialog = page.getByRole("dialog", { name: "Enable AI Assist for this tenant" });
  await expect(dialog.getByTestId("enable-destination")).toContainText("No AI Assist worker has reported its model provider yet");
  await dialog.getByRole("checkbox", { name: /model provider this deployment is configured with, which has not reported yet/ }).check();
  await dialog.getByRole("button", { name: "Enable AI Assist", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(card).toContainText("Enabled");
});

test("without the administrator capability there is no enable control", async ({ page }) => {
  await signIn(page, "fixture-ai-operator");
  await mock(page, {
    settings: { ...neverEnabled, explicit: true, version: 2, updated_by: "former", updated_at: "2026-11-30T08:00:00Z" },
    events: [
      { id: "e2", model_calls_enabled: false, previous_enabled: true, reason: "Contract ended", actor_id: "former", actor_name: "Former member", version: 2, occurred_at: "2026-11-30T08:00:00Z" },
      { id: "e1", model_calls_enabled: true, previous_enabled: null, reason: "Kept enabled when AI Assist became opt-in: the tenant had already used AI Assist.", actor_id: "migration:000056", actor_name: null, version: 1, occurred_at: "2026-11-01T08:00:00Z" },
    ],
  });
  await page.goto("/ai-assist");
  const card = page.getByRole("region", { name: "Model calls for this tenant" });
  await expect(card.getByTestId("model-calls-latest")).toContainText("Disabled by Former member");
  await card.getByText("Recent changes (2)").click();
  await expect(card.getByRole("list", { name: "AI Assist change history" })).toContainText("the upgrade that made AI Assist opt-in");
  await expect(card.getByRole("button", { name: /Enable AI Assist/ })).toHaveCount(0);
  await expect(card).toContainText("Only an administrator with the clients:approve-sensitive permission can enable or disable AI Assist for this tenant.");
  await expect(page.getByRole("button", { name: "Run review", exact: true })).toBeDisabled();
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(page.getByTestId("model-calls-banner")).toContainText("AI Assist is off for this tenant.");
});

test("a 409 model_calls_disabled from the server is explained", async ({ page }) => {
  await signIn(page);
  await mock(page, { refuseRequests: true });
  await page.goto("/ai-assist");
  await page.getByRole("button", { name: "Suggest a setup" }).click();
  const setup = page.getByRole("dialog", { name: "Suggest a setup" });
  await setup.getByRole("button", { name: "Queue setup suggestion" }).click();
  await expect(setup.getByTestId("model-calls-disabled-error")).toContainText("The request was refused and nothing was sent to a model provider.");
  await expect(setup.getByRole("button", { name: "Retry" })).toHaveCount(0);
  await setup.getByRole("button", { name: "Cancel" }).click();
  await page.getByRole("button", { name: "Run review", exact: true }).click();
  const review = page.getByRole("dialog", { name: "Run a manual review" });
  await review.getByRole("button", { name: "Queue review", exact: true }).click();
  await expect(review.getByTestId("model-calls-disabled-error")).toContainText("an administrator must enable AI Assist for this tenant");
});

test("generator is shown on attempts and legacy proposals keep their controls", async ({ page }) => {
  await signIn(page);
  await mock(page);
  await page.goto(`/ai-assist/runs/${run}/proposals/${legacyId}`);
  await expect(page.getByTestId("proposal-generator")).toHaveText("Generator: not recorded");
  await expect(page.getByRole("button", { name: "Approve and create draft" })).toBeVisible();
  await page.goto(`/ai-assist/runs/${run}`);
  await expect(page.getByRole("heading", { level: 1 })).toContainText("setup suggestion");
  await page.getByText("Progress timeline and technical details").click();
  const attempts = page.getByTestId("attempt-generator");
  await expect(attempts.first()).toHaveText("OpenRouter · example/model-1 · 4.2 s · 1200 input / 800 output tokens · reported cost 0.0123 USD · 1 retry");
  await expect(page.getByText("Provider: not recorded")).toBeVisible();
});
