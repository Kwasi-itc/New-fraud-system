import type { Page, Route } from "@playwright/test";

// Explanation shapes recorded by the decision engine (anomaly_score evidence
// details "explanation" and anomaly_lineage.models[].explanation; OpenAPI
// AnomalyExplanation). Used by anomaly-explanation.spec.ts only.

export const tenant = "11111111-1111-4111-8111-111111111111";
export const decision = "44444444-4444-4444-8444-444444444444";
export const activeModel = "a4000000-0000-4000-8000-000000000001";
export const candidateModel = "a4000000-0000-4000-8000-000000000002";
const scenario = "88888888-8888-4888-8888-888888888888";
const featureSetVersion = "a2000000-0000-4000-8000-000000000002";

export const available = {
  status: "available",
  message: "These inputs contributed most to the anomaly score. They describe what was unusual about this decision compared with the training data, not what caused it.",
  method: "path_shortening.v1+marginal_distribution.v1",
  features: [
    { feature: "amount", kind: "numeric", weight: 0.71, share: 0.55, contribution: 1.83, value: 98000, code: "above_training_range",
      facts: { training_rank: 1, training_median: 120, training_min: 1, training_max: 4200, ratio_to_median: 816.67 },
      expression: { function: "payload", field: "amount" },
      statement: "amount was 98,000, above every training value (highest 4,200), 816.67× the training median." },
    { feature: "channel", kind: "categorical", weight: 0.24, share: 0.3, contribution: 0.9, value: 3, other_category: true, code: "unseen_value",
      facts: { training_share: 0 }, expression: { function: "payload", field: "channel" },
      statement: "channel was a value outside its declared categories, a value not seen in the training data." },
    { feature: "hour_rarity", kind: "numeric", weight: 0.004, share: 0.15, contribution: 0.4, value: 0.993, code: "high_in_training",
      facts: { training_rank: 0.995 }, expression: { function: "time_of_day_rarity", profile: "merchant_amount" },
      statement: "hour_rarity (time-of-day rarity for profile “merchant_amount”) was 0.99 (hours of the week this quiet hold 0.7% of the profile's activity), higher than 99.5% of training decisions (median 0.4)." },
  ],
};

export const unavailable = {
  status: "unavailable", reason: "model_version_without_explanation_data",
  message: "Explanation unavailable for this model version: it was trained before explanations were recorded. Retrain the model to get reasons.",
};

export const nothingStoodOut = {
  status: "nothing_stood_out", method: "path_shortening.v1+marginal_distribution.v1",
  message: "No input both shortened the isolation paths and took an unusual value: the model found nothing that stood out in this decision.",
};

const constant = (value: string | number) => ({ constant: value, return_value: value });

function scoreNode(alias: string, score: number, explanation: object) {
  return {
    function: "anomaly_score", return_value: score, named_children: { alias: constant(alias) },
    details: {
      alias, alias_revision: 3, model_id: activeModel, model_checksum: "sha256:abc123", feature_set_version_id: featureSetVersion, feature_set_version: 2,
      score, raw_score: 0.71, mean_path_length: 4.2, missing_inputs: 0,
      top_features: [{ input: "amount", value: 98000, share: 0.55 }, { input: "channel", value: 3, share: 0.3 }],
      explanation,
    },
  };
}

const execution = (id: string, name: string, node: object) => ({
  id, decision_id: decision, rule_id: id, rule_name: name, outcome: "hit", score_modifier: 30, created_at: "2026-12-01T12:00:00Z",
  evaluation: { function: "gte", return_value: true, children: [node, constant(90)] },
});

/** GET /decisions/{id} with an explained active model and three anomaly rules (one per explanation state). */
export function decisionDetail(lineageExplanation: object = available) {
  return {
    decision: {
      id: decision, tenant_id: tenant, scenario_id: scenario, scenario_iteration_id: "iteration-1", object_id: "payment-1", object_type: "transactions",
      outcome: "review", score: 30, triggered: true, created_at: "2026-12-01T12:00:00Z", request_body: { fields: { amount: 98000 } },
      anomaly_lineage: {
        feature_sets: [{ feature_set_version_id: featureSetVersion, feature_set_id: "a1000000-0000-4000-8000-000000000001", version: 2, status: "serving", model_revision: "rev-7", content_hash: "sha256:def456", log_decision_id: decision, evaluated_at: "2026-12-01T12:00:00Z" }],
        models: [{ alias: "payments_anomaly", alias_revision: 3, model_id: activeModel, model_checksum: "sha256:abc123", feature_set_version_id: featureSetVersion, score: 97.2, explanation: lineageExplanation }],
      },
    },
    rule_executions: [
      execution("rule-explained", "Unusual payment", scoreNode("payments_anomaly", 97.2, available)),
      execution("rule-old-model", "Old model check", scoreNode("legacy_anomaly", 91, unavailable)),
      execution("rule-quiet", "Quiet model check", scoreNode("quiet_anomaly", 92, nothingStoodOut)),
    ],
  };
}

/** Serves the decision detail through the browser's BFF path; other requests continue to the fixture server. */
export async function routeExplainedDecision(page: Page, body: object = decisionDetail(), extra?: (route: Route, path: string) => Promise<boolean>) {
  await page.route("**/api/decisions/tenants/**", async route => {
    const path = new URL(route.request().url()).pathname;
    if (route.request().method() === "GET" && path.endsWith(`/decisions/${decision}`)) return route.fulfill({ json: body });
    if (extra && await extra(route, path)) return;
    return route.fallback();
  });
}

export const decisionPageRoutes = async (route: Route, path: string) => {
  if (path.endsWith(`/scenarios/${scenario}`)) { await route.fulfill({ json: { scenario: { id: scenario, name: "Payment checks" } } }); return true; }
  if (path.endsWith("/iterations")) { await route.fulfill({ json: { iterations: [{ id: "iteration-1", version: 1, evaluation_semantics: "v3", score_review_threshold: 40, score_block_and_review_threshold: 70, score_decline_threshold: 90 }] } }); return true; }
  if (path.endsWith("/rules")) { await route.fulfill({ json: { rules: [] } }); return true; }
  if (path.includes("/workflow") || path.includes("scoring")) { await route.fulfill({ json: { workflow_executions: [], scoring_requests: [] } }); return true; }
  return false;
};
