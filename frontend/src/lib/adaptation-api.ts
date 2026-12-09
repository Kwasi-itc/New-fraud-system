import { DecisionEngineApiError, decisionEngineFetch, type JSONValue } from "./decision-engine-api";

export type AssistRun = {
  id: string;
  created_at: string;
  updated_at: string;
  window_start: string;
  window_end: string;
  status: string;
  trigger_source?: "manual" | "scheduled" | "cli" | "legacy";
  /** "setup" runs suggest a tenant setup; absent on runs before the setup assistant. */
  mode?: "review" | "setup";
  request_id?: string;
  requested_by?: string;
  requested_by_name?: string;
  stage?: string;
  stage_updated_at?: string;
  failure_code?: string;
  events_compacted?: boolean;
  observation_count: number;
  proposal_count: number;
  projection_version: number;
  summary?: string;
  schema_version?: number;
  /** Version of the model's answer (5: compact expression text; 4: AST JSON strings). */
  response_schema_version?: number;
  /** Review items the worker removed during validation; they are not part of the run's results. */
  dropped_items?: ReviewDroppedItem[];
  coverage?: {
    available_history_hours: number;
    expected_history_hours: number;
    limitations: string[];
    history_truncated?: Record<string, boolean>;
  };
  window?: { from: string; to: string; collection_from: string };
  sample_counts?: Record<string, number>;
  statistics?: JSONValue;
  limitations?: string[];
};
export type Entity = { entity_type: string; id: string; source_field?: string; evidence_ids?: string[]; display_name?: string };
export type Observation = {
  run_id: string;
  observation_id: string;
  created_at: string;
  title: string;
  category: string;
  confidence: string;
  analysis_preview?: string;
  details?: string;
  analysis?: string;
  why_suspicious?: string;
  relevant_entities?: Entity[];
  evidence_count?: number;
  alternative_explanations?: string[];
  limitations?: string[];
  recommended_action?: string;
  related_proposals?: { proposal_id: string; duplicate: boolean }[];
};
export type Evidence = {
  evidence_id: string;
  explanation: string;
  display?: Record<string, JSONValue>;
  source_type?: string;
  transaction_id?: string;
  object_type?: string;
  source?: {
    name?: string;
    scenario_id?: string;
    iteration_id?: string;
    rule_id?: string;
    decision_id?: string;
  };
  record?: Record<string, JSONValue>;
};
export type Justification = {
  rationale: string;
  relative_weight_explanation?: string;
  standalone_outcome?: string;
  calibration_status?: string;
  limitations?: string[];
};
export type ProposedRule = {
  name: string;
  description: string;
  stable_rule_id: string;
  formula_json: string;
  score_modifier: number;
  score_justification: Justification;
};
export type AssistProposal = {
  id: string;
  run_id: string;
  created_at: string;
  status: string;
  title: string;
  kind: string;
  object_type: string;
  scenario_id?: string;
  baseline_iteration_id?: string;
  baseline_version?: number;
  source_run_created_at?: string;
  supporting_observations?: { id: string; title: string }[];
  review_version: number;
  revision?: number;
  baseline_current?: boolean;
  comparison?: {
    trigger_changed?: boolean;
    rules: {
      index: number;
      change: string;
      before_score: number | null;
      after_score: number;
    }[];
    thresholds: { name: string; before: number | null; after: number }[];
  };
  draft?: {
    scenario_id: string;
    iteration_id: string;
    editor_path: string;
    available?: boolean;
    status?: string;
  };
  baseline?: {
    scenario?: Record<string, JSONValue>;
    rules?: Record<string, JSONValue>[];
  };
  lineage?: {
    proposal_id: string;
    parent_proposal_id: string;
    feedback_id: string;
  }[];
  validation?: Record<string, JSONValue>;
  /** Provider and model that produced the latest revision; null when not recorded. */
  generator?: { provider?: string; model?: string } | null;
  /** Present on `tenant_setup` proposals. */
  setup?: {
    items: SetupItemState[];
    scenario_draft?: {
      scenario_id: string;
      iteration_id: string;
      editor_path?: string;
      status?: string;
      available?: boolean;
    } | null;
  };
  content?: {
    rationale: string;
    expected_impact: string;
    limitations: string[];
    validation_plan: string[];
    observation_ids: string[];
    feedback_response: string;
    definition: {
      trigger_formula_json: string;
      score_review_threshold: number;
      score_block_and_review_threshold: number;
      score_decline_threshold: number;
      rules: ProposedRule[];
      outcome_justifications: Record<
        string,
        Justification & { operational_effect: string }
      >;
      scoring_calibration: { status: string; limitations: string[] };
      outcome_examples: {
        matched_rule_indexes: number[];
        total_score: number;
        expected_outcome: string;
        explanation: string;
      }[];
    };
  };
};
export type AssistFeedback = {
  id: string;
  actor_id: string;
  actor_id_name?: string;
  action: string;
  reason_code: string;
  explanation: string;
  created_at: string;
  revision: number;
  revision_outcome?: string;
  revision_explanation?: string;
  updated_proposal_id?: string;
};
export type AssistEvent = {
  sequence: number;
  created_at: string;
  event: string;
  metadata: Record<string, JSONValue>;
};
/** What produced a model response: recorded per attempt; null before provider tracking. */
export type AttemptGenerator = {
  provider?: string;
  model?: string;
  latency_ms?: number;
  retries?: number;
  usage?: Record<string, JSONValue>;
};
export type AssistAttempt = {
  attempt: number;
  created_at: string;
  validation: Record<string, JSONValue>;
  generator?: AttemptGenerator | null;
};
export type Page<T> = {
  pagination: { has_more: boolean; next_cursor?: string };
} & Record<string, T[] | { has_more: boolean; next_cursor?: string }>;
export type AssistSummary = {
  from: string;
  to: string;
  pending_proposals: number;
  observation_count: number;
  unprojected_runs: number;
  checkpoint?: string;
  latest_run?: AssistRun;
  latest_completed?: AssistRun;
};
export type AssistRunRequest = {
  id: string;
  status: "queued" | "running" | "completed" | "failed";
  requested_by: string;
  requested_by_name?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  run_id?: string;
  failure_code?: string;
  window_start?: string | null;
  window_end?: string | null;
  mode?: "review" | "setup";
  has_description?: boolean;
};
export type RunReviewCommand = {
  window_start?: string;
  window_end?: string;
  mode?: "review" | "setup";
  /** Setup only: optional business description (at most 4000 bytes). */
  description?: string;
};

/** A statistical definition that a proposed feature or rule reads. */
export type SetupDependency = {
  kind: "profile" | "seen_value_set";
  name: string;
  source: "existing" | "proposed";
  item_id?: string | null;
  status?: string;
};
export type SetupDefinition = {
  item_id: string;
  kind: "profile" | "seen_value_set";
  name: string;
  table_name: string;
  entity_field: string;
  time_field: string | null;
  value_field: string;
  partition_field: string | null;
  segment_field: string | null;
  value_window_days: number | null;
  min_samples: number | null;
  cardinality_cap: number | null;
  retention_days: number | null;
  reason: string;
  fraud_pattern: string;
};
export type SetupFeature = {
  item_id: string;
  name: string;
  kind: "numeric" | "boolean" | "categorical";
  expression_json: string;
  /** The model-written compact expression (schema v2 responses); expression_json is authoritative. */
  expression_text?: string;
  categories: string[];
  impute: number;
  missing_indicator: boolean;
  reason: string;
  depends_on?: SetupDependency[];
};
export type SetupFeatureSet = {
  item_id: string;
  name: string;
  object_type: string;
  description: string;
  reason: string;
  features: SetupFeature[];
};
export type SetupRule = {
  item_id: string;
  name: string;
  description: string;
  formula_json: string;
  formula_text?: string;
  score_modifier: number;
  reason: string;
  fraud_pattern: string;
  depends_on?: SetupDependency[];
  /** Tenant custom lists the rule reads (rule-pack imports only). */
  lists?: string[];
};
export type SetupScenario = {
  item_id: string;
  title: string;
  object_type: string;
  description: string;
  trigger_formula_json: string;
  trigger_formula_text?: string;
  score_review_threshold: number;
  score_block_and_review_threshold: number;
  score_decline_threshold: number;
  threshold_reason: string;
  rules: SetupRule[];
  depends_on?: SetupDependency[];
};
/** An item the worker removed during validation: it is not part of the suggestion. */
export type SetupDroppedItem = {
  item_id: string | null;
  section: "definition" | "feature_set" | "feature" | "scenario" | "rule";
  /** invalid: still failing after the last attempt; dependency: depends on a dropped item;
   * cap: beyond the per-suggestion item cap; withdrawn: withdrawn by the model while correcting. */
  cause: "invalid" | "dependency" | "cap" | "withdrawn";
  reasons: string[];
  name?: string;
};
/** A review run item the worker removed during validation (see SetupDroppedItem for the causes). */
export type ReviewDroppedItem = {
  item_id: string | null;
  section: "proposal" | "observation" | "revision_responses";
  cause: SetupDroppedItem["cause"];
  reasons: string[];
  name?: string;
};
/** Stored content of a `tenant_setup` proposal. */
export type SetupContent = {
  schema_version?: number;
  response_schema_version?: number;
  dropped_items?: SetupDroppedItem[];
  title?: string;
  object_type?: string;
  summary?: string;
  limitations?: string[];
  definitions?: SetupDefinition[];
  feature_set?: SetupFeatureSet | null;
  scenario?: SetupScenario | null;
  /** Present when the suggestion was imported from a starter rule pack (no model call). */
  rule_pack?: SetupRulePack | null;
  notice?: string;
};
export type SetupRulePackRule = { rule_id: string; name: string; reason?: string; missing_roles?: string[] };
export type SetupRulePack = {
  pack_id: string;
  pack_version: number;
  title: string;
  object_type: string;
  roles: { role: string; label: string; field: string }[];
  parameters: Record<string, JSONValue>;
  lists: { name: string; description: string }[];
  unavailable_rules: SetupRulePackRule[];
  not_selected_rules: SetupRulePackRule[];
};
export type SetupItemStatus = "pending" | "accepted" | "rejected" | "applied";
export type SetupItemState = {
  item_id: string;
  section?: string;
  status: SetupItemStatus;
  actor_id?: string;
  actor_id_name?: string;
  reason?: string | null;
  applied?: Record<string, JSONValue> | null;
  version: number;
  updated_at?: string;
};
export type SetupDecisionCommand = {
  revision: number;
  decision: "accept" | "reject";
  reason?: string;
  expected_version: number;
};
export type SetupApplySection = "definitions" | "feature_set" | "scenario";
export type SetupApplyResult = Record<string, JSONValue>;
/** Provider and model the AI Assist worker last reported on start-up. */
export type AssistDeployment = {
  provider: string;
  /** Empty when the provider has no configured model id. */
  model: string;
  scheduled_reviews_enabled: boolean;
  reported_at: string;
};
/**
 * Per-tenant opt-in for model calls. Without a saved row (`explicit: false`)
 * model calls are off at version 0; no tenant data is sent to a provider.
 */
export type AssistSettings = {
  model_calls_enabled: boolean;
  explicit?: boolean;
  reason?: string | null;
  updated_by?: string | null;
  updated_by_name?: string | null;
  updated_at?: string | null;
  version: number;
  /** null when no worker has reported its provider yet. */
  deployment?: AssistDeployment | null;
};
export type SettingsCommand = {
  model_calls_enabled: boolean;
  reason: string;
  expected_version: number;
};
/** One audited opt-in change, newest first from `settings/events`. */
export type AssistSettingEvent = {
  id: string;
  model_calls_enabled: boolean;
  /** null when the tenant had no settings row before the change. */
  previous_enabled: boolean | null;
  reason?: string | null;
  actor_id: string;
  actor_name?: string | null;
  version: number;
  occurred_at: string;
};
/** Capability that may enable or disable model calls for a tenant. */
export const MODEL_CALLS_CAPABILITY = "clients:approve-sensitive";
/** True for the 409 a model-calling request gets while model calls are off. */
export function isModelCallsDisabled(error: unknown) {
  return (
    error instanceof DecisionEngineApiError &&
    error.status === 409 &&
    error.body?.error?.code === "model_calls_disabled"
  );
}
export type ReviewCommand = {
  revision: number;
  expected_review_version: number;
  action?: "reject" | "request_revision";
  reason_code?: string;
  explanation?: string;
};
export type ReviewResult = {
  status: string;
  proposal_id: string;
  review_version: number;
  draft?: { editor_path: string };
};
function path(tenant: string, resource: string) {
  return `/v1/tenants/${encodeURIComponent(tenant)}/adaptation/${resource}`;
}
export const adaptationApi = {
  requestRun: (tenant: string, key: string, command: RunReviewCommand = {}) =>
    decisionEngineFetch<AssistRunRequest>(path(tenant, "run-requests"), {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify(command),
    }),
  setupDecision: (
    tenant: string,
    proposal: string,
    item: string,
    key: string,
    command: SetupDecisionCommand,
  ) =>
    decisionEngineFetch<SetupItemState>(
      path(
        tenant,
        `proposals/${encodeURIComponent(proposal)}/setup-items/${encodeURIComponent(item)}/decision`,
      ),
      {
        method: "POST",
        headers: { "Idempotency-Key": key },
        body: JSON.stringify(command),
      },
    ),
  setupApply: (
    tenant: string,
    proposal: string,
    key: string,
    command: { revision: number; section: SetupApplySection },
  ) =>
    decisionEngineFetch<SetupApplyResult>(
      path(tenant, `proposals/${encodeURIComponent(proposal)}/setup-apply`),
      {
        method: "POST",
        headers: { "Idempotency-Key": key },
        body: JSON.stringify(command),
      },
    ),
  updateSettings: (tenant: string, command: SettingsCommand) =>
    decisionEngineFetch<AssistSettings>(path(tenant, "settings"), {
      method: "PUT",
      body: JSON.stringify(command),
    }),
  get: <T>(tenant: string, resource: string, params?: URLSearchParams) =>
    decisionEngineFetch<T>(
      path(tenant, resource) + (params?.size ? `?${params}` : ""),
    ),
  review: (
    tenant: string,
    id: string,
    command: ReviewCommand,
    approve: boolean,
    key: string,
  ) =>
    decisionEngineFetch<ReviewResult>(
      path(
        tenant,
        `proposals/${encodeURIComponent(id)}/${approve ? "approve-draft" : "feedback"}`,
      ),
      {
        method: "POST",
        headers: { "Idempotency-Key": key },
        body: JSON.stringify(command),
      },
    ),
};
