import { decisionEngineFetch, type JSONValue } from "./decision-engine-api";

export type AssistRun = {
  id: string;
  created_at: string;
  updated_at: string;
  window_start: string;
  window_end: string;
  status: string;
  trigger_source?: "manual" | "scheduled" | "cli" | "legacy";
  request_id?: string;
  requested_by?: string;
  stage?: string;
  stage_updated_at?: string;
  failure_code?: string;
  events_compacted?: boolean;
  observation_count: number;
  proposal_count: number;
  projection_version: number;
  summary?: string;
  schema_version?: number;
  coverage?: {
    available_history_hours: number;
    expected_history_hours: number;
    limitations: string[];
    history_truncated?: Record<string, boolean>;
    transaction_samples?: {
      object_type: string;
      decision_samples: number;
      ingestion_samples: number;
      decision_samples_with_fields: number;
      ingestion_samples_with_fields: number;
      fields_available: string[];
      fields_allowed: string[];
    }[];
  };
  window?: { from: string; to: string; collection_from: string };
  sample_counts?: Record<string, number>;
  statistics?: JSONValue;
  limitations?: string[];
};
export type Entity = { entity_type: string; id: string; source_field?: string };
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
export type AssistAttempt = {
  attempt: number;
  created_at: string;
  validation: Record<string, JSONValue>;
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
  created_at: string;
  started_at?: string;
  finished_at?: string;
  run_id?: string;
  failure_code?: string;
  window_start?: string | null;
  window_end?: string | null;
};
export type RunReviewCommand = { window_start?: string; window_end?: string };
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
