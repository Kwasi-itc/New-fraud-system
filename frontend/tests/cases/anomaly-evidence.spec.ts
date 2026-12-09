import { expect, test } from "@playwright/test";

const tenant = "11111111-1111-4111-8111-111111111111";
const decision = "44444444-4444-4444-8444-444444444444";
const scenario = "88888888-8888-4888-8888-888888888888";
const model = "a4000000-0000-4000-8000-000000000001";
const featureSetVersion = "a2000000-0000-4000-8000-000000000002";
const constant = (value: string | number | boolean) => ({ constant: value, return_value: value });
const payload = (field: string, value?: number) => ({ function: "Payload", ...(value === undefined ? {} : { return_value: value }), children: [constant(field)] });

// Evidence shapes recorded by the decision engine: anomaly_score details from
// internal/service/anomaly_runtime.go, v3 null operators from
// internal/runtime/ast_eval (null_reason "null_operand", null_operands,
// operand_null_reasons) and short-circuited nodes marked skipped: true.
const scored = {
  function: "anomaly_score", return_value: 93.4,
  named_children: { alias: constant("payments_anomaly") },
  details: {
    alias: "payments_anomaly", alias_revision: 3, model_id: model, model_checksum: "sha256:abc123", feature_set_version_id: featureSetVersion, feature_set_version: 2, feature_set_hash: "sha256:def456",
    score: 93.4, raw_score: 0.71, mean_path_length: 4.2, missing_inputs: 1,
    top_features: [{ input: "amount", value: 9500, share: 0.62, imputed: false }, { input: "channel", value: 3, share: 0.21, imputed: true }],
  },
};
const unscored = {
  function: "anomaly_score", return_value: null,
  named_children: { alias: constant("new_payments") },
  details: { alias: "new_payments", alias_revision: 1, null_reason: "no_active_model" },
};
const execution = (id: string, name: string, evaluation: object, outcome: string, extra: object = {}) => ({
  id, decision_id: decision, rule_id: id, rule_name: name, outcome, score_modifier: 30, evaluation, created_at: "2026-12-01T12:00:00Z", ...extra,
});

test.beforeEach(async ({ page, context, request }) => {
  await request.get("http://127.0.0.1:3199/reset");
  await context.addCookies([{ name: "case_test_session", value: "fixture-admin", domain: "127.0.0.1", path: "/" }]);
  await page.route("**/api/decisions/tenants/**", async route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith(`/decisions/${decision}`)) return route.fulfill({ json: {
      decision: { id: decision, tenant_id: tenant, scenario_id: scenario, scenario_iteration_id: "iteration-1", object_id: "payment-1", object_type: "transactions", outcome: "review", score: 30, triggered: true, created_at: "2026-12-01T12:00:00Z", request_body: { fields: { amount: 9500 } },
        anomaly_lineage: {
          feature_sets: [
            { feature_set_version_id: featureSetVersion, feature_set_id: "a1000000-0000-4000-8000-000000000001", version: 2, status: "serving", model_revision: "rev-7", content_hash: "sha256:def456", log_decision_id: decision, evaluated_at: "2026-12-01T12:00:00Z" },
            { feature_set_version_id: "a2000000-0000-4000-8000-000000000009", feature_set_id: "a1000000-0000-4000-8000-000000000002", version: 1, status: "serving", model_revision: "rev-7", content_hash: "sha256:fed987", evaluated_at: "2026-12-01T12:00:00Z", not_logged_reason: "feature_log_write_failed" },
          ],
          models: [
            { alias: "payments_anomaly", alias_revision: 3, model_id: model, model_checksum: "sha256:abc123", feature_set_version_id: featureSetVersion, score: 93.4 },
            { alias: "new_payments", alias_revision: 1, null_reason: "no_active_model" },
          ],
        } },
      rule_executions: [
        execution("rule-anomaly", "Unusual payment", { function: "gte", return_value: true, children: [scored, constant(90)] }, "hit"),
        execution("rule-new", "New model check", { function: "gte", details: { null_reason: "null_operand", null_operands: ["left operand"], operand_null_reasons: { "left operand": "no_active_model" } }, children: [unscored, constant(80)] }, "skipped", { skip_reason: "null result: anomaly_score has no active model" }),
        execution("rule-or", "Amount or country", {
          function: "or", return_value: true,
          children: [
            { function: "gt", return_value: true, children: [payload("amount", 9500), constant(1000)] },
            { function: "eq", skipped: true, children: [payload("country"), constant("GB")] },
          ],
        }, "hit"),
        execution("rule-missing", "Missing country", { function: "eq", details: { null_reason: "null_operand", null_operands: ["left operand"], operand_null_reasons: { "left operand": "missing_field" } }, children: [payload("country"), constant("GB")] }, "skipped", { skip_reason: "null result" }),
      ],
    } });
    if (path.endsWith(`/scenarios/${scenario}`)) return route.fulfill({ json: { scenario: { id: scenario, name: "Payment checks" } } });
    if (path.endsWith("/iterations")) return route.fulfill({ json: { iterations: [{ id: "iteration-1", version: 1, evaluation_semantics: "v3", score_review_threshold: 40, score_block_and_review_threshold: 70, score_decline_threshold: 90 }] } });
    if (path.endsWith("/rules")) return route.fulfill({ json: { rules: [] } });
    return route.fulfill({ json: { workflow_executions: [], scoring_requests: [] } });
  });
});

test("the decision shows which anomaly models and feature set versions it used", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  const lineage = page.getByRole("region", { name: "Anomaly model lineage" });
  const models = lineage.getByRole("table", { name: "Models used" });
  await expect(models.getByRole("link", { name: "payments_anomaly" })).toHaveAttribute("href", "/models/aliases/payments_anomaly");
  await expect(models).toContainText("93.4");
  await expect(models).toContainText(model);
  await expect(models).toContainText("No score");
  const sets = lineage.getByRole("list", { name: "Feature set versions evaluated" });
  await expect(sets).toContainText("Feature set version 2");
  // A vector whose feature-log write failed says why, in plain language.
  await expect(sets).toContainText("Vector not logged: the feature-log write failed and was rolled back; the decision itself was committed");
});

test("anomaly_score evidence names the model, score and top inputs with an honest attribution label", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /Unusual payment/ }).click();
  const details = page.getByRole("dialog", { name: "Rule execution" }).getByRole("region", { name: "Details for anomaly_score" });
  const summary = details.locator("dl[aria-label='Anomaly score summary']");
  await expect(summary).toContainText("payments_anomaly (revision 3)");
  await expect(summary).toContainText(model);
  await expect(summary).toContainText("version 2");
  await expect(summary).toContainText("93.4 of 100");
  const inputs = details.getByRole("table", { name: "Top contributing inputs" });
  await expect(inputs.getByRole("row", { name: /amount/ })).toContainText("62%");
  await expect(inputs.getByRole("row", { name: /channel/ })).toContainText("(missing, imputed)");
  await expect(details).toContainText("not an additive breakdown of the score and not a cause");
});

test("a null anomaly score is unknown (missing data), distinct from a non-match", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /New model check/ }).click();
  const dialog = page.getByRole("dialog", { name: "Rule execution" });
  await expect(dialog.getByTestId("rule-outcome")).toHaveText("Skipped: missing data");
  await expect(dialog).toContainText("Skip reason: null result: anomaly_score has no active model");
  await expect(dialog.getByText("Unknown (missing data)", { exact: true }).first()).toBeVisible();
  await expect(dialog.getByRole("region", { name: "Details for anomaly_score" }).getByRole("note", { name: "Why there is no anomaly score" })).toContainText("No score, so the comparison is unknown.");
  await expect(dialog.getByRole("region", { name: "Details for gte" }).getByRole("note", { name: "Missing data" })).toContainText("The left operand was missing");
});

test("a short-circuited node reads not evaluated while a missing operand reads unknown", async ({ page }) => {
  await page.goto(`/detection/decisions/${decision}?tenant=${tenant}`);
  await page.getByRole("button", { name: /Amount or country/ }).click();
  const dialog = page.getByRole("dialog", { name: "Rule execution" });
  await expect(dialog.getByText("Not evaluated", { exact: true })).toBeVisible();
  await expect(dialog.getByText("Unknown (missing data)", { exact: true })).toHaveCount(0);
  await expect(dialog.getByTestId("rule-outcome")).toHaveText("Hit");

  await dialog.getByRole("combobox").first().selectOption({ label: "Missing country · Skipped: missing data" });
  await expect(dialog.getByText("Not evaluated", { exact: true })).toHaveCount(0);
  await expect(dialog.getByText("Unknown (missing data)", { exact: true }).first()).toBeVisible();
  await expect(dialog.getByRole("note", { name: "Missing data" })).toContainText("The left operand was missing");
  await expect(dialog.getByTestId("rule-outcome")).toHaveText("Skipped: missing data");
});
