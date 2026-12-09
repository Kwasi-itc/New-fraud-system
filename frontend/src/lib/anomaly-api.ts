import { decisionEngineFetch, type JSONValue } from "@/lib/decision-engine-api";

// Client for the decision engine's anomaly model registry
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, tag
// "Anomaly Models"). Every route is tenant scoped and reached through the
// same-origin decisions proxy; the engine enforces the anomaly-models
// capabilities on the caller's own token.

export type AnomalyFeatureKind = "numeric" | "boolean" | "categorical";
export type AnomalyFeatureSetStatus = "collecting" | "serving" | "disabled";

export type AnomalyFeature = {
  name: string;
  kind: AnomalyFeatureKind;
  /** Rule-language AST node, the same shape as rule formulas. */
  expression: JSONValue;
  categories?: string[];
  null_policy?: { impute?: number; missing_indicator?: boolean };
};

export type AnomalyFeatureSet = {
  id: string;
  name: string;
  object_type: string;
  description?: string;
  latest_version: number;
  created_at: string;
  created_by: string;
  /** Additive: metadata revision (1 as created), the expected_revision of an update. Absent from an older engine. */
  revision?: number;
  /** Additive: last name/description update; null when never updated. */
  updated_at?: string | null;
  /** Additive: subject of the last update; absent when never updated. */
  updated_by?: string;
};

/** PATCH feature-sets/{id} (AnomalyUpdateFeatureSetCommand): an omitted field is unchanged; an empty description clears it. */
export type UpdateFeatureSetCommand = {
  expected_revision: number;
  name?: string;
  description?: string;
  reason?: string;
};

/** One append-only name/description update of a feature set (AnomalyFeatureSetEvent). */
export type AnomalyFeatureSetEvent = {
  revision: number;
  action: "metadata_updated";
  previous_name: string;
  name: string;
  previous_description?: string;
  description?: string;
  actor_type: "user";
  actor_id: string;
  reason?: string;
  created_at: string;
};

export type AnomalyBinding = {
  model_revision: string;
  source: "authored" | "revalidated";
  validated_at: string;
  validated_by: string;
};

export type AnomalyFeatureSetVersion = {
  id: string;
  feature_set_id: string;
  feature_set_name: string;
  version: number;
  object_type: string;
  model_revision: string;
  features: AnomalyFeature[];
  input_names: string[];
  content_hash: string;
  /** Additive: the version's own description, authored with it (immutable, not part of content_hash). */
  description?: string;
  status: AnomalyFeatureSetStatus;
  status_reason?: string;
  status_changed_at: string;
  status_changed_by: string;
  bindings: AnomalyBinding[];
  created_at: string;
  created_by: string;
};

export type CreateFeatureSetVersionCommand = {
  name: string;
  object_type: string;
  description?: string;
  features: AnomalyFeature[];
  status?: "collecting" | "serving";
};

export type AnomalyModelStatus = "trained" | "shadow" | "active" | "retired" | "rejected";

export type AnomalyModel = {
  id: string;
  feature_set_version_id: string;
  family: string;
  format: string;
  artifact_bytes: number;
  checksum: string;
  submission_id: string;
  training_request_id?: string;
  training_metadata: Record<string, JSONValue>;
  num_trees: number;
  num_inputs: number;
  num_nodes: number;
  parity_vectors: number;
  parity_result: Record<string, JSONValue>;
  status: AnomalyModelStatus;
  status_reason?: string;
  shadow_alias_id?: string;
  approximate: boolean;
  submitted_at: string;
  submitted_by: string;
  status_changed_at: string;
  status_changed_by: string;
  /** Additive: shadowing while in shadow; not_shadowing for an accepted model stored trained without entering shadow. */
  shadow_state?: AnomalyShadowState;
  shadow_state_reason?: AnomalyShadowStateReason;
};

export type AnomalyShadowState = "shadowing" | "not_shadowing";
export type AnomalyShadowStateReason = "no_alias_trains_feature_set" | "alias_object_type_mismatch" | "feature_set_version_not_active" | "not_recorded";

export type AnomalyAlias = {
  id: string;
  name: string;
  object_type: string;
  description?: string;
  active_model_id: string | null;
  feature_set_id: string | null;
  revision: number;
  created_at: string;
  created_by: string;
  updated_at: string;
};

export type AnomalyAliasEvent = {
  id: string;
  revision: number;
  action: "create" | "activate" | "rollback" | "deactivate";
  from_model_id?: string;
  to_model_id?: string;
  approval_id?: string;
  actor_type: "user" | "service" | "system";
  actor_id: string;
  reason?: string;
  created_at: string;
};

export type AnomalyApprovalReason = "material_difference" | "stale_active" | "manual" | "first_model" | "replaces_approximate";
export type AnomalyRejectReason = "scores_implausible" | "alert_rate_unacceptable" | "insufficient_evidence" | "data_quality" | "other";

export type AnomalyApproval = {
  id: string;
  alias_id: string;
  model_id: string;
  previous_model_id?: string;
  reason: AnomalyApprovalReason;
  status: "requested" | "approved" | "rejected" | "superseded";
  requested_at: string;
  requested_by: string;
  decided_at?: string;
  decided_by?: string;
  decision_note?: string;
  decision_reason?: AnomalyRejectReason | "superseded";
  comparison?: AnomalyComparison;
  /** Additive (inbox, alias and single reads): the alias and the candidate's feature set version. */
  alias_name?: string;
  object_type?: string;
  feature_set_id?: string;
  feature_set_name?: string;
  feature_set_version_id?: string;
  feature_set_version?: number;
};

export type AnomalyThreshold = {
  source?: "live_rule" | "configured";
  rule_id?: string;
  rule_name?: string;
  scenario_id?: string;
  operator?: "gt" | "gte" | "lt" | "lte";
  value?: number;
  active_alert_rate?: number | null;
  candidate_alert_rate?: number;
  abs_change?: number | null;
  rel_change?: number | null;
  relative_tested?: boolean;
  tripped?: boolean;
};

export type AnomalyGateTest = {
  name?: "rank_correlation" | "top_overlap" | "alert_rate_change";
  value?: number | null;
  limit?: number;
  tripped?: boolean;
  note?: string;
};

export type AnomalyComparison = {
  format_version: 1;
  computed_at: string;
  alias_id: string;
  candidate_model_id: string;
  active_model_id?: string;
  first_model: boolean;
  candidate_approximate?: boolean;
  active_approximate?: boolean;
  active_age_hours?: number | null;
  stale_model_age_hours?: number;
  active_stale?: boolean;
  shadow_started_at?: string;
  shadow_hours?: number;
  sample: {
    rows_read?: number;
    used?: number;
    excluded?: number;
    log_missing?: number;
    candidate_null?: number;
    active_null?: number;
    other_active_model?: number;
    max_rows?: number;
    truncated?: boolean;
  };
  sufficient_sample: boolean;
  shadow_settings?: Record<string, JSONValue>;
  gate_settings?: Record<string, JSONValue>;
  rank_correlation?: number | null;
  top_fraction?: number;
  top_k?: number;
  top_overlap?: number | null;
  mean_abs_difference?: number | null;
  threshold_source: "live_rule" | "configured";
  threshold_note?: string;
  thresholds: AnomalyThreshold[];
  tests: AnomalyGateTest[];
  histograms: { bin_width?: number; active?: number[]; candidate?: number[] };
  active_quantiles?: { p50?: number; p90?: number; p99?: number };
  candidate_quantiles?: { p50?: number; p90?: number; p99?: number };
  material: boolean;
  outcome: "approval_requested" | "not_material" | "inconclusive";
  approval_reason?: "material_difference" | "stale_active" | "first_model" | "replaces_approximate";
  reasons: string[];
};

export type AnomalyCandidateEvaluation = {
  model_id: string;
  alias_id: string;
  feature_set_version_id: string;
  status: "shadowing" | "approval_requested" | "not_material" | "inconclusive" | "superseded" | "approved" | "rejected" | "withdrawn";
  shadow_started_at: string;
  evaluated_at: string | null;
  outcome_reason: string | null;
  approval_id: string | null;
  compared_model_id: string | null;
  sample_size: number | null;
  updated_at: string;
};

export type AnomalyDisagreement = {
  decision_id: string;
  evaluated_at: string;
  object_id: string;
  active_score: number;
  candidate_score: number;
  difference: number;
};

export type AnomalySignal = {
  id: string;
  kind: string;
  subject_type: "feature_set_version" | "model" | "alias" | "feature_log";
  subject_id: string;
  model_revision?: string;
  detail: Record<string, JSONValue>;
  first_seen_at: string;
  last_seen_at: string;
  occurrences: number;
  resolved_at?: string;
  resolved_by?: string;
};

export type AnomalyTrainingSettings = {
  schedule?: { interval_hours?: number };
  training?: { window_days?: number; min_rows?: number; max_rows?: number; lease_seconds?: number; max_attempts?: number };
  algorithm?: {
    family?: string;
    n_estimators?: number;
    max_samples?: number;
    max_features?: number;
    bootstrap?: boolean;
    random_seed?: number | null;
    calibration_points?: number;
    parity_vectors?: number;
  };
  shadow?: { min_samples?: number; min_hours?: number; max_hours?: number; max_gate_sample?: number };
  gate?: {
    min_rank_correlation?: number;
    top_fraction?: number;
    min_top_overlap?: number;
    max_alert_rate_abs_change?: number;
    max_alert_rate_rel_change?: number;
    fallback_score_cutoffs?: number[];
  };
  promotion?: { stale_model_age_hours?: number };
};

export type AnomalyTrainingSettingsView = {
  scope: "tenant" | "feature_set";
  feature_set_id?: string;
  overrides: Record<string, JSONValue>;
  revision: number;
  updated_at?: string;
  updated_by?: string;
  effective: AnomalyTrainingSettings;
  defaults: AnomalyTrainingSettings;
  effective_error?: string;
};

export type AnomalyTrainingRequest = {
  id: string;
  feature_set_version_id: string;
  alias_id: string | null;
  status: "pending" | "claimed" | "completed" | "skipped" | "failed" | "cancelled";
  window_start: string;
  window_end: string;
  requested_at: string;
  requested_by: string;
  parameters: { window_days: number; min_rows: number; max_rows: number; algorithm: Record<string, JSONValue>; lease_seconds: number };
  first_model: boolean;
  approximate: boolean;
  attempts: number;
  max_attempts: number;
  claimed_at: string | null;
  claimed_by: string | null;
  lease_expires_at: string | null;
  heartbeat_at: string | null;
  finished_at: string | null;
  result_model_id: string | null;
  outcome_code: string | null;
  outcome_detail: string | null;
  rows_used: number | null;
  rows_excluded: number | null;
  /** Additive, human reads only: whether the accepted result model entered shadow. */
  shadow_state?: AnomalyShadowState;
  shadow_state_reason?: AnomalyShadowStateReason;
};

/** 409 body of a training-settings PUT (AnomalyTrainingSettingsConflictError). */
export type AnomalyTrainingSettingsConflict = {
  scope: "tenant" | "feature_set";
  feature_set_id?: string;
  feature_set_name?: string;
  keys: string[];
  message: string;
};

export type AnomalyBackfill = {
  id: string;
  feature_set_version_id: string;
  status: "pending" | "running" | "completed" | "failed" | "cancelled";
  window_start: string;
  window_end: string;
  cursor_created_at: string | null;
  decisions_scanned: number;
  rows_written: number;
  rows_skipped: Record<string, number>;
  requested_at: string;
  requested_by: string;
  started_at: string | null;
  finished_at: string | null;
  error: string | null;
  updated_at: string;
};

export type AnomalyAliasChangeResult = { alias: AnomalyAlias; event: AnomalyAliasEvent; approval?: AnomalyApproval };

type Page<K extends string, T> = { [key in K]: T[] } & { next_cursor: string | null };

const base = (tenantId: string) => `/v1/tenants/${tenantId}/anomaly`;
const seg = encodeURIComponent;

function pageQuery(options?: { limit?: number; cursor?: string | null; open?: boolean }) {
  const params = new URLSearchParams();
  if (options?.limit != null) params.set("limit", String(options.limit));
  if (options?.cursor) params.set("cursor", options.cursor);
  if (options?.open != null) params.set("open", String(options.open));
  const query = params.toString();
  return query ? `?${query}` : "";
}

const post = (body?: unknown): RequestInit => ({ method: "POST", body: body === undefined ? undefined : JSON.stringify(body) });

/** Aliases per tenant are capped at 200, so one page at the maximum limit lists them all. */
export const ANOMALY_MAX_PAGE = 200;

export const anomalyApi = {
  listFeatureSets: (tenantId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"feature_sets", AnomalyFeatureSet>>(`${base(tenantId)}/feature-sets${pageQuery(options)}`),
  getFeatureSet: (tenantId: string, featureSetId: string) =>
    decisionEngineFetch<{ feature_set: AnomalyFeatureSet }>(`${base(tenantId)}/feature-sets/${seg(featureSetId)}`),
  /** Renames a feature set or changes its description (anomaly-models:write); 409 on a stale revision or a name in use. */
  updateFeatureSet: (tenantId: string, featureSetId: string, command: UpdateFeatureSetCommand) =>
    decisionEngineFetch<{ feature_set: AnomalyFeatureSet }>(`${base(tenantId)}/feature-sets/${seg(featureSetId)}`, { method: "PATCH", body: JSON.stringify(command) }),
  /** Name/description history, newest revision first. */
  listFeatureSetEvents: (tenantId: string, featureSetId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"events", AnomalyFeatureSetEvent>>(`${base(tenantId)}/feature-sets/${seg(featureSetId)}/events${pageQuery(options)}`),
  listFeatureSetVersions: (tenantId: string, featureSetId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"feature_set_versions", AnomalyFeatureSetVersion>>(`${base(tenantId)}/feature-sets/${seg(featureSetId)}/versions${pageQuery(options)}`),
  createFeatureSetVersion: (tenantId: string, command: CreateFeatureSetVersionCommand) =>
    decisionEngineFetch<{ feature_set_version: AnomalyFeatureSetVersion; created: boolean }>(`${base(tenantId)}/feature-set-versions`, post(command)),
  getFeatureSetVersion: (tenantId: string, versionId: string) =>
    decisionEngineFetch<{ feature_set_version: AnomalyFeatureSetVersion }>(`${base(tenantId)}/feature-set-versions/${seg(versionId)}`),
  setFeatureSetVersionStatus: (tenantId: string, versionId: string, status: AnomalyFeatureSetStatus, reason?: string) =>
    decisionEngineFetch<{ feature_set_version: AnomalyFeatureSetVersion }>(
      `${base(tenantId)}/feature-set-versions/${seg(versionId)}/status`,
      post(reason ? { status, reason } : { status })
    ),
  bindFeatureSetVersion: (tenantId: string, versionId: string) =>
    decisionEngineFetch<{ feature_set_version: AnomalyFeatureSetVersion }>(`${base(tenantId)}/feature-set-versions/${seg(versionId)}/bindings`, post()),
  listVersionModels: (tenantId: string, versionId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"models", AnomalyModel>>(`${base(tenantId)}/feature-set-versions/${seg(versionId)}/models${pageQuery(options)}`),
  setModelStatus: (tenantId: string, modelId: string, body: { status: "rejected" | "retired"; note: string }) =>
    decisionEngineFetch<{ model: AnomalyModel }>(`${base(tenantId)}/models/${seg(modelId)}/status`, post(body)),
  getModel: (tenantId: string, modelId: string) =>
    decisionEngineFetch<{ model: AnomalyModel }>(`${base(tenantId)}/models/${seg(modelId)}`),

  listAliases: (tenantId: string) =>
    decisionEngineFetch<Page<"aliases", AnomalyAlias>>(`${base(tenantId)}/aliases${pageQuery({ limit: ANOMALY_MAX_PAGE })}`),
  createAlias: (tenantId: string, body: { name: string; object_type: string; description?: string; feature_set_id?: string }) =>
    decisionEngineFetch<{ alias: AnomalyAlias }>(`${base(tenantId)}/aliases`, post(body)),
  getAlias: (tenantId: string, aliasName: string) =>
    decisionEngineFetch<{ alias: AnomalyAlias }>(`${base(tenantId)}/aliases/${seg(aliasName)}`),
  listAliasEvents: (tenantId: string, aliasName: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"events", AnomalyAliasEvent>>(`${base(tenantId)}/aliases/${seg(aliasName)}/events${pageQuery(options)}`),
  rollbackAlias: (tenantId: string, aliasName: string, body: { note: string; expected_revision: number }) =>
    decisionEngineFetch<AnomalyAliasChangeResult>(`${base(tenantId)}/aliases/${seg(aliasName)}/rollback`, post(body)),
  activateAlias: (tenantId: string, aliasName: string, body: { model_id: string; note: string; expected_revision: number }) =>
    decisionEngineFetch<AnomalyAliasChangeResult>(`${base(tenantId)}/aliases/${seg(aliasName)}/activate`, post(body)),
  deactivateAlias: (tenantId: string, aliasName: string, body: { note: string; expected_revision: number }) =>
    decisionEngineFetch<AnomalyAliasChangeResult>(`${base(tenantId)}/aliases/${seg(aliasName)}/deactivate`, post(body)),
  setTrainingSource: (tenantId: string, aliasName: string, body: { feature_set_id: string | null; expected_revision: number }) =>
    decisionEngineFetch<{ alias: AnomalyAlias }>(`${base(tenantId)}/aliases/${seg(aliasName)}/training-source`, post(body)),
  listAliasCandidates: (tenantId: string, aliasName: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"candidates", AnomalyCandidateEvaluation>>(`${base(tenantId)}/aliases/${seg(aliasName)}/candidates${pageQuery(options)}`),
  listAliasApprovals: (tenantId: string, aliasName: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"approvals", AnomalyApproval>>(`${base(tenantId)}/aliases/${seg(aliasName)}/approvals${pageQuery(options)}`),

  listOpenApprovals: (tenantId: string) =>
    decisionEngineFetch<{ approvals: AnomalyApproval[] }>(`${base(tenantId)}/approvals`),
  getApproval: (tenantId: string, approvalId: string) =>
    decisionEngineFetch<{ approval: AnomalyApproval }>(`${base(tenantId)}/approvals/${seg(approvalId)}`),
  approve: (tenantId: string, approvalId: string, body: { note: string; expected_revision: number }) =>
    decisionEngineFetch<AnomalyAliasChangeResult>(`${base(tenantId)}/approvals/${seg(approvalId)}/approve`, post(body)),
  reject: (tenantId: string, approvalId: string, body: { reason_code: AnomalyRejectReason; note: string; expected_revision: number }) =>
    decisionEngineFetch<{ approval: AnomalyApproval }>(`${base(tenantId)}/approvals/${seg(approvalId)}/reject`, post(body)),
  getComparison: (tenantId: string, modelId: string) =>
    decisionEngineFetch<{ evaluation: AnomalyCandidateEvaluation; comparison: AnomalyComparison | null; provisional: boolean }>(
      `${base(tenantId)}/models/${seg(modelId)}/comparison`
    ),
  listDisagreements: (tenantId: string, modelId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"disagreements", AnomalyDisagreement>>(`${base(tenantId)}/models/${seg(modelId)}/comparison/disagreements${pageQuery(options)}`),

  getTenantTrainingSettings: (tenantId: string) =>
    decisionEngineFetch<{ training_settings: AnomalyTrainingSettingsView }>(`${base(tenantId)}/training-settings`),
  putTenantTrainingSettings: (tenantId: string, body: { overrides: Record<string, JSONValue>; expected_revision: number }) =>
    decisionEngineFetch<{ training_settings: AnomalyTrainingSettingsView }>(`${base(tenantId)}/training-settings`, { method: "PUT", body: JSON.stringify(body) }),
  getFeatureSetTrainingSettings: (tenantId: string, featureSetId: string) =>
    decisionEngineFetch<{ training_settings: AnomalyTrainingSettingsView }>(`${base(tenantId)}/feature-sets/${seg(featureSetId)}/training-settings`),
  putFeatureSetTrainingSettings: (tenantId: string, featureSetId: string, body: { overrides: Record<string, JSONValue>; expected_revision: number }) =>
    decisionEngineFetch<{ training_settings: AnomalyTrainingSettingsView }>(`${base(tenantId)}/feature-sets/${seg(featureSetId)}/training-settings`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),

  listVersionTrainingRequests: (tenantId: string, versionId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"training_requests", AnomalyTrainingRequest>>(`${base(tenantId)}/feature-set-versions/${seg(versionId)}/training-requests${pageQuery(options)}`),

  startBackfill: (tenantId: string, versionId: string) =>
    decisionEngineFetch<{ backfill: AnomalyBackfill }>(`${base(tenantId)}/feature-set-versions/${seg(versionId)}/backfills`, post({})),
  listBackfills: (tenantId: string, versionId: string, options?: { limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"backfills", AnomalyBackfill>>(`${base(tenantId)}/feature-set-versions/${seg(versionId)}/backfills${pageQuery(options)}`),

  listSignals: (tenantId: string, options?: { open?: boolean; limit?: number; cursor?: string | null }) =>
    decisionEngineFetch<Page<"signals", AnomalySignal>>(`${base(tenantId)}/signals${pageQuery(options)}`),
  resolveSignal: (tenantId: string, signalId: string) =>
    decisionEngineFetch<void>(`${base(tenantId)}/signals/${seg(signalId)}/resolve`, post()),
};

export const anomalyKeys = {
  all: (tenantId: string) => ["anomaly", tenantId] as const,
  aliases: (tenantId: string) => ["anomaly", tenantId, "aliases"] as const,
  alias: (tenantId: string, name: string) => ["anomaly", tenantId, "alias", name] as const,
  approvals: (tenantId: string) => ["anomaly", tenantId, "approvals"] as const,
  approval: (tenantId: string, id: string) => ["anomaly", tenantId, "approval", id] as const,
  featureSets: (tenantId: string) => ["anomaly", tenantId, "feature-sets"] as const,
  featureSet: (tenantId: string, id: string) => ["anomaly", tenantId, "feature-set", id] as const,
  signals: (tenantId: string) => ["anomaly", tenantId, "signals"] as const,
  model: (tenantId: string, id: string) => ["anomaly", tenantId, "model", id] as const,
  comparison: (tenantId: string, modelId: string) => ["anomaly", tenantId, "comparison", modelId] as const,
  settings: (tenantId: string, featureSetId?: string) => ["anomaly", tenantId, "settings", featureSetId ?? "tenant"] as const,
};
