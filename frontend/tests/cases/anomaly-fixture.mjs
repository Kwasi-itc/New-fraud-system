// Browser contract fixture for the decision engine's anomaly model registry
// (backend/decision-engine-service/internal/httpapi/openapi.yaml, tag
// "Anomaly Models"). It mirrors the documented capabilities, optimistic
// concurrency (expected_revision -> 409), state transitions and error body
// {"error": {"code", "message"}}; it is not an implementation of the engine.
import { createHash, randomUUID } from "node:crypto";

const tenant = "11111111-1111-4111-8111-111111111111";
export const anomalyIds = {
  featureSet: "a1000000-0000-4000-8000-000000000001",
  version1: "a2000000-0000-4000-8000-000000000001",
  version2: "a2000000-0000-4000-8000-000000000002",
  alias: "a3000000-0000-4000-8000-000000000001",
  emptyAlias: "a3000000-0000-4000-8000-000000000002",
  loginsAlias: "a3000000-0000-4000-8000-000000000003",
  previousModel: "a4000000-0000-4000-8000-000000000000",
  activeModel: "a4000000-0000-4000-8000-000000000001",
  candidate: "a4000000-0000-4000-8000-000000000002",
  shadowing: "a4000000-0000-4000-8000-000000000003",
  // Accepted but stored trained without entering shadow (shadow_state not_shadowing).
  notShadowing: "a4000000-0000-4000-8000-000000000004",
  approval: "a5000000-0000-4000-8000-000000000001",
  disagreementDecision: "44444444-4444-4444-8444-444444444444",
};
const I = anomalyIds;
const DEFAULTS = {
  schedule: { interval_hours: 12 },
  training: { window_days: 60, min_rows: 1000, max_rows: 500000, lease_seconds: 900, max_attempts: 3 },
  algorithm: { family: "isolation_forest", n_estimators: 200, max_samples: 256, max_features: 1, bootstrap: false, random_seed: null, calibration_points: 101, parity_vectors: 64 },
  shadow: { min_samples: 1000, min_hours: 24, max_hours: 168, max_gate_sample: 20000 },
  gate: { min_rank_correlation: 0.9, top_fraction: 0.05, min_top_overlap: 0.7, max_alert_rate_abs_change: 0.01, max_alert_rate_rel_change: 0.5, fallback_score_cutoffs: [90, 95, 99] },
  promotion: { stale_model_age_hours: 168 },
};
const RANGES = { "schedule.interval_hours": [1, 720], "training.window_days": [1, 3650], "training.min_rows": [16, 100000000], "training.max_attempts": [1, 10], "shadow.min_samples": [50, 1000000], "shadow.max_hours": [1, 2160], "gate.min_rank_correlation": [0, 1], "promotion.stale_model_age_hours": [1, 8760] };
// Functions whose result depends on state that may have changed since a decision (README "Approximate backfill").
const NOT_REPLAYABLE = ["Aggregator", "CustomListAccess", "in_custom_list", "record_tag", "IPFlag", "risk_signal_score", "has_risk_signal", "profile_stat", "z_score", "percentile_rank", "ratio_to_baseline", "is_novel", "time_of_day_rarity", "IPGeoCountry", "field_ref"];
const DENIED_FEATURE_FUNCTIONS = ["anomaly_score", "past_decision_count", "related_count", "related_records", "related_field", "database_access", "ScoreComputation", "Switch"];

let state;
const now = () => new Date().toISOString();
const clone = value => JSON.parse(JSON.stringify(value));
const payload = field => ({ function: "Payload", children: [{ constant: field }] });
const contentHash = (objectType, features) => `sha256:${createHash("sha256").update(JSON.stringify({ object_type: objectType, features })).digest("hex")}`;

function model(id, status, extra = {}) {
  return { id, feature_set_version_id: I.version2, family: "isolation_forest", format: "tree_ensemble.v1", artifact_bytes: 182340, checksum: `sha256:${id.replace(/-/g, "").padEnd(64, "0").slice(0, 64)}`, submission_id: randomUUID(), training_metadata: { rows: 48210, trainer_version: "0.1.0" }, num_trees: 200, num_inputs: 3, num_nodes: 24510, parity_vectors: 64, parity_result: { passed: true }, status, approximate: false, submitted_at: "2026-11-20T10:00:00Z", submitted_by: "anomaly-trainer", status_changed_at: "2026-11-20T10:00:00Z", status_changed_by: "system:anomaly-gate", ...extra };
}

function comparison() {
  return {
    format_version: 1, computed_at: "2026-12-02T08:00:00Z", alias_id: I.alias, candidate_model_id: I.candidate, active_model_id: I.activeModel,
    first_model: false, candidate_approximate: false, active_approximate: true, active_age_hours: 310.5, stale_model_age_hours: 168, active_stale: true,
    shadow_started_at: "2026-11-30T08:00:00Z", shadow_hours: 48,
    sample: { rows_read: 5200, used: 5000, excluded: 120, log_missing: 30, candidate_null: 20, active_null: 25, other_active_model: 5, max_rows: 20000, truncated: false },
    sufficient_sample: true, rank_correlation: 0.82, top_fraction: 0.05, top_k: 250, top_overlap: 0.64, mean_abs_difference: 4.2,
    threshold_source: "live_rule", threshold_note: "1 non-constant use not counted.",
    thresholds: [
      { source: "live_rule", rule_id: "rule-1", rule_name: "Unusual payment", scenario_id: "88888888-8888-4888-8888-888888888888", operator: "gte", value: 90, active_alert_rate: 0.021, candidate_alert_rate: 0.038, abs_change: 0.017, rel_change: 0.81, relative_tested: true, tripped: true },
      { source: "live_rule", rule_id: "rule-2", rule_name: "Extreme payment", scenario_id: "88888888-8888-4888-8888-888888888888", operator: "gt", value: 97, active_alert_rate: 0.004, candidate_alert_rate: 0.005, abs_change: 0.001, rel_change: 0.25, relative_tested: false, tripped: false },
    ],
    tests: [
      { name: "rank_correlation", value: 0.82, limit: 0.9, tripped: true },
      { name: "top_overlap", value: 0.64, limit: 0.7, tripped: true },
      { name: "alert_rate_change", value: 0.017, limit: 0.01, tripped: true, note: "score >= 90 (Unusual payment)" },
    ],
    histograms: { bin_width: 5, active: [900, 820, 700, 610, 520, 400, 300, 220, 150, 100, 80, 60, 45, 30, 25, 15, 10, 8, 4, 3], candidate: [700, 760, 720, 650, 560, 450, 350, 260, 190, 130, 95, 70, 55, 40, 32, 22, 15, 12, 9, 7] },
    active_quantiles: { p50: 18.5, p90: 52.1, p99: 88.4 }, candidate_quantiles: { p50: 22.3, p90: 60.8, p99: 93.2 },
    material: true, outcome: "approval_requested", approval_reason: "material_difference",
    reasons: ["rank correlation 0.82 below 0.90", "top overlap 0.64 below 0.70", "alert rate at score >= 90 changed by 1.7 points"],
  };
}

function version(id, number, status, features) {
  return { id, feature_set_id: I.featureSet, feature_set_name: "payment_features", version: number, object_type: "transactions", model_revision: "rev-7", features, input_names: features.flatMap(f => f.null_policy?.missing_indicator ? [f.name, `${f.name}__missing`] : [f.name]), content_hash: contentHash("transactions", features), status, status_changed_at: "2026-11-01T00:00:00Z", status_changed_by: "admin", bindings: [{ model_revision: "rev-7", source: "authored", validated_at: "2026-11-01T00:00:00Z", validated_by: "admin" }], created_at: "2026-11-01T00:00:00Z", created_by: "admin" };
}

export function resetAnomaly() {
  const v2Features = [
    { name: "amount", kind: "numeric", expression: payload("amount"), null_policy: { impute: 0, missing_indicator: true } },
    { name: "channel", kind: "categorical", expression: payload("channel"), categories: ["web", "mobile", "pos"] },
  ];
  state = {
    movedAlias: false,
    featureSets: [{ id: I.featureSet, name: "payment_features", object_type: "transactions", description: "Payment amount and channel", latest_version: 2, created_at: "2026-10-01T00:00:00Z", created_by: "admin", revision: 1, updated_at: null }],
    // Feature set metadata history (AnomalyFeatureSetEvent), newest revision first.
    featureSetEvents: new Map([[I.featureSet, []]]),
    versions: [
      { ...version(I.version2, 2, "serving", v2Features), description: "Adds the payment channel" },
      version(I.version1, 1, "disabled", [{ name: "amount", kind: "numeric", expression: payload("amount") }]),
    ],
    aliases: [
      { id: I.alias, name: "payments_anomaly", object_type: "transactions", description: "Unusual payments", active_model_id: I.activeModel, feature_set_id: I.featureSet, revision: 3, created_at: "2026-10-01T00:00:00Z", created_by: "admin", updated_at: "2026-11-20T00:00:00Z" },
      { id: I.emptyAlias, name: "new_payments", object_type: "transactions", description: "", active_model_id: null, feature_set_id: null, revision: 1, created_at: "2026-11-01T00:00:00Z", created_by: "admin", updated_at: "2026-11-01T00:00:00Z" },
      { id: I.loginsAlias, name: "logins_anomaly", object_type: "logins", description: "", active_model_id: null, feature_set_id: null, revision: 1, created_at: "2026-11-01T00:00:00Z", created_by: "admin", updated_at: "2026-11-01T00:00:00Z" },
    ],
    models: new Map([
      [I.previousModel, model(I.previousModel, "retired")],
      [I.activeModel, model(I.activeModel, "active", { approximate: true })],
      [I.candidate, model(I.candidate, "shadow", { shadow_alias_id: I.alias, shadow_state: "shadowing" })],
      [I.shadowing, model(I.shadowing, "shadow", { shadow_alias_id: I.alias, shadow_state: "shadowing" })],
      [I.notShadowing, model(I.notShadowing, "trained", { submitted_at: "2026-12-03T06:00:00Z", status_changed_at: "2026-12-03T06:00:00Z", status_changed_by: "anomaly-trainer", shadow_state: "not_shadowing", shadow_state_reason: "feature_set_version_not_active" })],
    ]),
    events: new Map([[I.alias, [
      { id: randomUUID(), revision: 3, action: "activate", from_model_id: I.previousModel, to_model_id: I.activeModel, approval_id: randomUUID(), actor_type: "user", actor_id: "reviewer-1", reason: "Replaces the first model", created_at: "2026-11-20T00:00:00Z" },
      { id: randomUUID(), revision: 2, action: "activate", to_model_id: I.previousModel, approval_id: randomUUID(), actor_type: "user", actor_id: "reviewer-1", reason: "First model", created_at: "2026-11-10T00:00:00Z" },
      { id: randomUUID(), revision: 1, action: "create", actor_type: "user", actor_id: "admin", created_at: "2026-10-01T00:00:00Z" },
    ]], [I.emptyAlias, [{ id: randomUUID(), revision: 1, action: "create", actor_type: "user", actor_id: "admin", created_at: "2026-11-01T00:00:00Z" }]], [I.loginsAlias, []]]),
    approvals: [
      { id: I.approval, alias_id: I.alias, model_id: I.candidate, previous_model_id: I.activeModel, reason: "material_difference", status: "requested", requested_at: "2026-12-02T08:00:00Z", requested_by: "system:anomaly-gate", comparison: comparison() },
      { id: "a5000000-0000-4000-8000-000000000000", alias_id: I.alias, model_id: I.activeModel, previous_model_id: I.previousModel, reason: "stale_active", status: "approved", requested_at: "2026-11-19T02:00:00Z", requested_by: "system:anomaly-gate", decided_at: "2026-11-20T00:00:00Z", decided_by: "reviewer-1", decision_note: "Replaces the first model" },
    ],
    candidates: [
      { model_id: I.shadowing, alias_id: I.alias, feature_set_version_id: I.version2, status: "shadowing", shadow_started_at: "2026-12-02T09:00:00Z", evaluated_at: null, outcome_reason: null, approval_id: null, compared_model_id: null, sample_size: null, updated_at: "2026-12-02T09:00:00Z" },
      { model_id: I.candidate, alias_id: I.alias, feature_set_version_id: I.version2, status: "approval_requested", shadow_started_at: "2026-11-30T08:00:00Z", evaluated_at: "2026-12-02T08:00:00Z", outcome_reason: "material_difference", approval_id: I.approval, compared_model_id: I.activeModel, sample_size: 5000, updated_at: "2026-12-02T08:00:00Z" },
    ],
    disagreements: new Map([[I.candidate, [
      { decision_id: I.disagreementDecision, evaluated_at: "2026-12-01T12:00:00Z", object_id: "payment-981", active_score: 12.5, candidate_score: 91.0, difference: 78.5 },
      { decision_id: "45454545-4545-4545-8545-454545454545", evaluated_at: "2026-12-01T13:00:00Z", object_id: "payment-982", active_score: 88.0, candidate_score: 30.0, difference: -58.0 },
    ]]]),
    settings: new Map([["tenant", { overrides: {}, revision: 0 }], [I.featureSet, { overrides: {}, revision: 0 }]]),
    trainingRequests: new Map([[I.version2, [
      { id: randomUUID(), feature_set_version_id: I.version2, alias_id: I.alias, status: "completed", window_start: "2026-10-04T00:00:00Z", window_end: "2026-12-03T00:00:00Z", requested_at: "2026-12-03T00:00:00Z", requested_by: "system:anomaly-scheduler", parameters: { window_days: 60, min_rows: 1000, max_rows: 500000, algorithm: DEFAULTS.algorithm, lease_seconds: 900 }, first_model: false, approximate: false, attempts: 1, max_attempts: 3, claimed_at: "2026-12-03T00:01:00Z", claimed_by: "trainer-1", lease_expires_at: null, heartbeat_at: null, finished_at: "2026-12-03T06:00:00Z", result_model_id: I.notShadowing, outcome_code: null, outcome_detail: null, rows_used: 51002, rows_excluded: 280, shadow_state: "not_shadowing", shadow_state_reason: "feature_set_version_not_active" },
      { id: randomUUID(), feature_set_version_id: I.version2, alias_id: I.alias, status: "skipped", window_start: "2026-10-03T00:00:00Z", window_end: "2026-12-02T00:00:00Z", requested_at: "2026-12-02T00:00:00Z", requested_by: "system:anomaly-scheduler", parameters: { window_days: 60, min_rows: 1000, max_rows: 500000, algorithm: DEFAULTS.algorithm, lease_seconds: 900 }, first_model: false, approximate: false, attempts: 1, max_attempts: 3, claimed_at: "2026-12-02T00:01:00Z", claimed_by: "trainer-1", lease_expires_at: null, heartbeat_at: null, finished_at: "2026-12-02T00:05:00Z", result_model_id: null, outcome_code: "below_minimum_rows", outcome_detail: "812 rows after exclusions", rows_used: 812, rows_excluded: 40 },
      { id: randomUUID(), feature_set_version_id: I.version2, alias_id: I.alias, status: "completed", window_start: "2026-09-20T00:00:00Z", window_end: "2026-11-19T00:00:00Z", requested_at: "2026-11-19T00:00:00Z", requested_by: "system:anomaly-scheduler", parameters: { window_days: 60, min_rows: 1000, max_rows: 500000, algorithm: DEFAULTS.algorithm, lease_seconds: 900 }, first_model: false, approximate: true, attempts: 1, max_attempts: 3, claimed_at: "2026-11-19T00:01:00Z", claimed_by: "trainer-1", lease_expires_at: null, heartbeat_at: null, finished_at: "2026-11-19T01:00:00Z", result_model_id: I.activeModel, outcome_code: null, outcome_detail: null, rows_used: 48210, rows_excluded: 310 },
    ]]]),
    backfills: new Map(),
    signals: [
      { id: randomUUID(), kind: "model_approval_pending", subject_type: "alias", subject_id: I.alias, detail: {}, first_seen_at: "2026-12-02T08:00:00Z", last_seen_at: "2026-12-02T08:00:00Z", occurrences: 1 },
      { id: randomUUID(), kind: "feature_set_revision_changed", subject_type: "feature_set_version", subject_id: I.version2, model_revision: "rev-8", detail: { message: "revision rev-8 is not bound" }, first_seen_at: "2026-12-02T07:00:00Z", last_seen_at: "2026-12-02T07:30:00Z", occurrences: 14 },
      { id: randomUUID(), kind: "model_not_shadowing", subject_type: "model", subject_id: I.notShadowing, detail: { reason: "feature_set_version_not_active" }, first_seen_at: "2026-12-03T06:00:00Z", last_seen_at: "2026-12-03T06:00:00Z", occurrences: 1 },
      { id: randomUUID(), kind: "feature_log_write_failed", subject_type: "feature_set_version", subject_id: I.version2, model_revision: "rev-7", detail: { message: "insert into anomaly_feature_log: deadlock detected" }, first_seen_at: "2026-12-03T05:00:00Z", last_seen_at: "2026-12-03T05:10:00Z", occurrences: 3 },
    ],
  };
}
resetAnomaly();

const fail = (send, status, code, message) => send(status, { error: { code, message } });
function page(items, url, key) {
  const limit = Math.min(Math.max(Number(url.searchParams.get("limit") ?? 50) || 50, 1), 200);
  const offset = Number(url.searchParams.get("cursor") ?? 0) || 0;
  const slice = items.slice(offset, offset + limit);
  return { [key]: slice, next_cursor: offset + limit < items.length ? String(offset + limit) : null };
}
function merge(base, over) {
  const out = clone(base);
  for (const [key, value] of Object.entries(over ?? {})) out[key] = value && typeof value === "object" && !Array.isArray(value) ? { ...(out[key] ?? {}), ...value } : value;
  return out;
}
/** Every range violation of an effective settings document: [{keys, message}]. */
function settingsViolations(effective) {
  const out = [];
  for (const [path, [min, max]] of Object.entries(RANGES)) {
    const [group, key] = path.split(".");
    const value = effective[group]?.[key];
    if (typeof value === "number" && (value < min || value > max)) out.push({ keys: [path], message: `${path} must be between ${min} and ${max}` });
  }
  if (effective.training.max_rows < effective.training.min_rows) out.push({ keys: ["training.max_rows", "training.min_rows"], message: "training.max_rows must be at least training.min_rows" });
  if (effective.shadow.max_hours < effective.shadow.min_hours) out.push({ keys: ["shadow.max_hours", "shadow.min_hours"], message: "shadow.max_hours must be at least shadow.min_hours" });
  return out;
}
function settingsError(effective) { return settingsViolations(effective)[0]?.message; }
const CONFLICT_LIST_LIMIT = 20;
function settingsConflict(conflicts) {
  return { error: { code: "training_settings_conflict", message: "the overrides are valid on their own but out of range combined with another scope", conflicts: conflicts.slice(0, CONFLICT_LIST_LIMIT), conflicts_truncated: conflicts.length > CONFLICT_LIST_LIMIT } };
}
function settingsView(scope) {
  const tenantStored = state.settings.get("tenant");
  const stored = state.settings.get(scope);
  const tenantEffective = merge(DEFAULTS, tenantStored.overrides);
  const effective = scope === "tenant" ? tenantEffective : merge(tenantEffective, stored.overrides);
  return { training_settings: { scope: scope === "tenant" ? "tenant" : "feature_set", ...(scope === "tenant" ? {} : { feature_set_id: scope }), overrides: stored.overrides, revision: stored.revision, ...(stored.updated_at ? { updated_at: stored.updated_at, updated_by: stored.updated_by } : {}), effective, defaults: DEFAULTS, ...(settingsError(effective) ? { effective_error: settingsError(effective) } : {}) } };
}
function functionsIn(node, out = []) {
  if (!node || typeof node !== "object") return out;
  if (typeof node.function === "string") out.push(node.function);
  for (const child of node.children ?? []) functionsIn(child, out);
  for (const child of Object.values(node.named_children ?? {})) functionsIn(child, out);
  return out;
}
/** Approval reads carry the additive alias and feature-set fields; list routes omit the stored gate comparison. */
function approvalView(approval) {
  const alias = state.aliases.find(item => item.id === approval.alias_id);
  const candidate = state.models.get(approval.model_id);
  const candidateVersion = candidate && state.versions.find(item => item.id === candidate.feature_set_version_id);
  return { ...approval, alias_name: alias?.name, object_type: alias?.object_type, ...(candidateVersion ? { feature_set_id: candidateVersion.feature_set_id, feature_set_name: candidateVersion.feature_set_name, feature_set_version_id: candidateVersion.id, feature_set_version: candidateVersion.version } : {}) };
}
const withoutComparison = approval => Object.fromEntries(Object.entries(approvalView(approval)).filter(([key]) => key !== "comparison"));
const aliasByName = name => state.aliases.find(alias => alias.name === name);
const aliasById = id => state.aliases.find(alias => alias.id === id);
function pushEvent(alias, event) { state.events.set(alias.id, [{ id: randomUUID(), revision: alias.revision, actor_type: "user", created_at: now(), ...event }, ...(state.events.get(alias.id) ?? [])]); }
/** AnomalyRegistryService.UpdateFeatureSet after its checks: bumps the revision, renames the versions' feature_set_name and appends one event. */
function updateFeatureSetMetadata(set, next, actor, reason) {
  const event = { revision: set.revision + 1, action: "metadata_updated", previous_name: set.name, name: next.name ?? set.name, actor_type: "user", actor_id: actor, created_at: now() };
  if (set.description) event.previous_description = set.description;
  const description = next.description ?? set.description ?? "";
  if (description) event.description = description;
  if (reason) event.reason = reason;
  Object.assign(set, { name: event.name, description, revision: event.revision, updated_at: event.created_at, updated_by: actor });
  for (const item of state.versions.filter(version => version.feature_set_id === set.id)) item.feature_set_name = set.name;
  state.featureSetEvents.set(set.id, [event, ...(state.featureSetEvents.get(set.id) ?? [])]);
}
function resolveSignals(predicate) { state.signals = state.signals.filter(signal => !predicate(signal)); }

/** Handles /v1/tenants/{tenant}/anomaly/...; returns true when the request was answered. */
export async function handleAnomaly(req, url, send, capabilitiesFor) {
  if (url.pathname === "/reset") { resetAnomaly(); return false; }
  if (url.pathname === "/fixture/anomaly/move-alias") {
    const alias = aliasByName("payments_anomaly"); alias.revision += 1; alias.updated_at = now();
    pushEvent(alias, { action: "activate", from_model_id: alias.active_model_id, to_model_id: alias.active_model_id, actor_id: "other-reviewer", reason: "Concurrent change" });
    send(204); return true;
  }
  if (url.pathname === "/fixture/anomaly/bump-settings") { bumpSettings(); send(204); return true; }
  // Stores feature-set overrides directly (as another administrator would): ?min_rows=N.
  if (url.pathname === "/fixture/anomaly/feature-set-settings") {
    const stored = state.settings.get(I.featureSet);
    state.settings.set(I.featureSet, { overrides: { training: { min_rows: Number(url.searchParams.get("min_rows") ?? 1000) } }, revision: stored.revision + 1, updated_at: now(), updated_by: "other-admin" });
    send(204); return true;
  }
  // Another administrator edits the feature set's description (a new revision): ?description=…
  if (url.pathname === "/fixture/anomaly/edit-feature-set") {
    const set = state.featureSets.find(item => item.id === I.featureSet);
    updateFeatureSetMetadata(set, { description: url.searchParams.get("description") ?? "Changed elsewhere" }, "other-admin", "");
    send(204); return true;
  }
  // Adds another feature set of the tenant: ?name=…
  if (url.pathname === "/fixture/anomaly/add-feature-set") {
    state.featureSets.push({ id: randomUUID(), name: url.searchParams.get("name") ?? "other_features", object_type: "transactions", description: "", latest_version: 0, created_at: now(), created_by: "admin", revision: 1, updated_at: null });
    send(204); return true;
  }
  const match = url.pathname.match(/^\/v1\/tenants\/([^/]+)\/anomaly\/(.+)$/);
  if (!match) return false;
  if (match[1] !== tenant) { fail(send, 403, "authorization_denied", "tenant mismatch"); return true; }
  const capabilities = capabilitiesFor((req.headers.authorization ?? "").replace(/^Bearer /, ""));
  const parts = match[2].split("/");
  let raw = ""; for await (const chunk of req) raw += chunk;
  let body = {};
  try { body = raw ? JSON.parse(raw) : {}; } catch { fail(send, 400, "invalid_request", "body is not JSON"); return true; }
  const method = req.method;
  const need = capability => { if (capabilities.includes(capability)) return false; fail(send, 403, "authorization_denied", `missing ${capability}`); return true; };
  const reply = (status, data) => { send(status, data); return true; };
  if (method === "GET" ? need("anomaly-models:read") : false) return true;

  // Aliases
  if (parts[0] === "aliases") {
    if (parts.length === 1 && method === "GET") return reply(200, page(state.aliases, url, "aliases"));
    if (parts.length === 1 && method === "POST") {
      if (need("anomaly-models:write")) return true;
      if (!/^[a-z][a-z0-9_]{0,62}$/.test(body.name ?? "") || !body.object_type) return reply(400, { error: { code: "invalid_request", message: "name and object_type are required" } });
      if (aliasByName(body.name)) return reply(409, { error: { code: "conflict", message: "alias name taken" } });
      const alias = { id: randomUUID(), name: body.name, object_type: body.object_type, description: body.description ?? "", active_model_id: null, feature_set_id: body.feature_set_id ?? null, revision: 1, created_at: now(), created_by: "admin", updated_at: now() };
      state.aliases.push(alias); state.events.set(alias.id, []); pushEvent(alias, { action: "create", actor_id: "admin" });
      return reply(201, { alias });
    }
    const alias = aliasByName(parts[1]);
    if (!alias) return reply(404, { error: { code: "not_found", message: "alias not found" } });
    if (parts.length === 2 && method === "GET") return reply(200, { alias });
    if (parts[2] === "events" && method === "GET") return reply(200, page(state.events.get(alias.id) ?? [], url, "events"));
    if (parts[2] === "candidates" && method === "GET") return reply(200, page(state.candidates.filter(item => item.alias_id === alias.id), url, "candidates"));
    if (parts[2] === "approvals" && method === "GET") return reply(200, page(state.approvals.filter(item => item.alias_id === alias.id).map(withoutComparison), url, "approvals"));
    if (parts[2] === "training-source" && method === "POST") {
      if (need("anomaly-models:write")) return true;
      if (!("feature_set_id" in body)) return reply(400, { error: { code: "invalid_request", message: "feature_set_id is required" } });
      if (body.expected_revision !== undefined && body.expected_revision !== alias.revision) return reply(409, { error: { code: "conflict", message: "alias revision moved" } });
      if (body.feature_set_id) {
        const set = state.featureSets.find(item => item.id === body.feature_set_id);
        if (!set) return reply(404, { error: { code: "not_found", message: "feature set not found" } });
        if (set.object_type !== alias.object_type) return reply(400, { error: { code: "invalid_request", message: "feature set scores another object type" } });
        if (state.aliases.some(other => other.id !== alias.id && other.feature_set_id === set.id)) return reply(409, { error: { code: "conflict", message: "feature set already feeds another alias" } });
      }
      alias.feature_set_id = body.feature_set_id; alias.updated_at = now();
      return reply(200, { alias });
    }
    if (["rollback", "activate", "deactivate"].includes(parts[2]) && method === "POST") {
      if (need("anomaly-models:approve")) return true;
      if (typeof body.note !== "string" || !body.note.trim() || body.note.length > 2000) return reply(400, { error: { code: "invalid_request", message: "note is required" } });
      if (body.expected_revision !== undefined && body.expected_revision !== alias.revision) return reply(409, { error: { code: "conflict", message: "alias revision moved" } });
      if (parts[2] === "activate") return reply(...activateAlias(alias, body));
      if (parts[2] === "deactivate") {
        if (!alias.active_model_id) return reply(409, { error: { code: "conflict", message: "the alias has no active model" } });
        const previous = alias.active_model_id;
        Object.assign(state.models.get(previous), { status: "retired", status_changed_at: now(), status_changed_by: "admin" });
        alias.active_model_id = null; alias.revision += 1; alias.updated_at = now();
        pushEvent(alias, { action: "deactivate", from_model_id: previous, actor_id: "admin", reason: body.note });
        return reply(200, { alias, event: state.events.get(alias.id)[0] });
      }
      const latest = (state.events.get(alias.id) ?? [])[0];
      const target = latest?.from_model_id && state.models.get(latest.from_model_id);
      if (!target || target.status !== "retired") return reply(409, { error: { code: "conflict", message: "nothing to roll back to" } });
      const previous = alias.active_model_id;
      if (previous) state.models.get(previous).status = "retired";
      target.status = "active"; alias.active_model_id = target.id; alias.revision += 1; alias.updated_at = now();
      const approval = { id: randomUUID(), alias_id: alias.id, model_id: target.id, previous_model_id: previous, reason: "manual", status: "approved", requested_at: now(), requested_by: "admin", decided_at: now(), decided_by: "admin", decision_note: body.note };
      state.approvals.unshift(approval);
      pushEvent(alias, { action: "rollback", from_model_id: previous, to_model_id: target.id, approval_id: approval.id, actor_id: "admin", reason: body.note });
      return reply(200, { alias, event: state.events.get(alias.id)[0], approval });
    }
  }

  // Approvals
  if (parts[0] === "approvals") {
    if (parts.length === 1 && method === "GET") return reply(200, { approvals: state.approvals.filter(item => item.status === "requested").map(withoutComparison) });
    const approval = state.approvals.find(item => item.id === parts[1]);
    if (!approval) return reply(404, { error: { code: "not_found", message: "approval not found" } });
    if (parts.length === 2 && method === "GET") return reply(200, { approval: approvalView(approval) });
    if ((parts[2] === "approve" || parts[2] === "reject") && method === "POST") {
      if (need("anomaly-models:approve")) return true;
      if ("model_id" in body) return reply(400, { error: { code: "invalid_request", message: "model_id is not accepted" } });
      if (typeof body.note !== "string" || !body.note.trim() || body.note.length > 2000) return reply(400, { error: { code: "invalid_request", message: "note is required" } });
      if (parts[2] === "reject" && !["scores_implausible", "alert_rate_unacceptable", "insufficient_evidence", "data_quality", "other"].includes(body.reason_code)) return reply(400, { error: { code: "invalid_request", message: "reason_code is required" } });
      const alias = aliasById(approval.alias_id);
      if (approval.status !== "requested") return reply(409, { error: { code: "conflict", message: "request is not open" } });
      if (body.expected_revision !== undefined && body.expected_revision !== alias.revision) return reply(409, { error: { code: "conflict", message: "alias revision moved" } });
      const candidate = state.models.get(approval.model_id);
      const evaluation = state.candidates.find(item => item.model_id === approval.model_id);
      approval.decided_at = now(); approval.decided_by = "admin"; approval.decision_note = body.note;
      resolveSignals(signal => signal.kind === "model_approval_pending" && signal.subject_id === alias.id);
      if (parts[2] === "reject") {
        approval.status = "rejected"; approval.decision_reason = body.reason_code; candidate.status = "rejected"; if (evaluation) evaluation.status = "rejected";
        return reply(200, { approval: approvalView(approval) });
      }
      const previous = alias.active_model_id;
      if (previous) state.models.get(previous).status = "retired";
      candidate.status = "active"; approval.status = "approved"; if (evaluation) evaluation.status = "approved";
      alias.active_model_id = candidate.id; alias.revision += 1; alias.updated_at = now();
      pushEvent(alias, { action: "activate", from_model_id: previous, to_model_id: candidate.id, approval_id: approval.id, actor_id: "admin", reason: body.note });
      return reply(200, { alias, event: state.events.get(alias.id)[0], approval: approvalView(approval) });
    }
  }

  // Models
  if (parts[0] === "models" && parts[1]) {
    const found = state.models.get(parts[1]);
    if (!found) return reply(404, { error: { code: "not_found", message: "model not found" } });
    if (parts.length === 2 && method === "GET") return reply(200, { model: found });
    if (parts[2] === "status" && parts.length === 3 && method === "POST") {
      if (need("anomaly-models:approve")) return true;
      const extra = Object.keys(body).find(key => !["status", "note"].includes(key));
      if (extra) return reply(400, { error: { code: "invalid_request", message: `unknown field ${extra}` } });
      if (!["rejected", "retired"].includes(body.status)) return reply(400, { error: { code: "invalid_request", message: "status must be rejected or retired" } });
      if (typeof body.note !== "string" || !body.note.trim() || body.note.length > 2000) return reply(400, { error: { code: "invalid_request", message: "note is required" } });
      const allowed = body.status === "rejected" ? ["trained", "shadow"] : ["trained", "shadow", "rejected"];
      if (!allowed.includes(found.status)) return reply(409, { error: { code: "conflict", message: found.status === "active" ? "the active model of an alias changes only through the alias routes" : `a ${found.status} model cannot become ${body.status}` } });
      Object.assign(found, { status: body.status, status_reason: body.note, status_changed_at: now(), status_changed_by: "admin" });
      delete found.shadow_state; delete found.shadow_state_reason;
      const evaluation = state.candidates.find(item => item.model_id === found.id);
      if (evaluation && evaluation.status === "shadowing") evaluation.status = body.status;
      for (const open of state.approvals.filter(item => item.model_id === found.id && item.status === "requested")) Object.assign(open, { status: "superseded", decision_reason: "superseded", decided_at: now(), decided_by: "admin" });
      return reply(200, { model: found });
    }
    const evaluation = state.candidates.find(item => item.model_id === found.id);
    if (parts[2] === "comparison" && parts.length === 3 && method === "GET") {
      if (!evaluation) return reply(404, { error: { code: "not_found", message: "model never entered shadow" } });
      if (evaluation.status === "shadowing") return reply(200, { evaluation, provisional: true, comparison: { ...comparison(), candidate_model_id: found.id, computed_at: now(), outcome: "inconclusive", approval_reason: undefined, material: false, reasons: [], sufficient_sample: false } });
      return reply(200, { evaluation, provisional: false, comparison: state.approvals.find(item => item.model_id === found.id)?.comparison ?? null });
    }
    if (parts[2] === "comparison" && parts[3] === "disagreements" && method === "GET") {
      if (need("decisions:read")) return true;
      if (!evaluation) return reply(404, { error: { code: "not_found", message: "model never entered shadow" } });
      return reply(200, page(state.disagreements.get(found.id) ?? [], url, "disagreements"));
    }
  }

  // Feature sets and versions
  if (parts[0] === "feature-sets") {
    if (parts.length === 1 && method === "GET") return reply(200, page(state.featureSets, url, "feature_sets"));
    const set = state.featureSets.find(item => item.id === parts[1]);
    if (!set) return reply(404, { error: { code: "not_found", message: "feature set not found" } });
    if (parts.length === 2 && method === "GET") return reply(200, { feature_set: set });
    if (parts.length === 2 && method === "PATCH") {
      if (need("anomaly-models:write")) return true;
      const extra = Object.keys(body).find(key => !["expected_revision", "name", "description", "reason"].includes(key));
      if (extra) return reply(400, { error: { code: "invalid_request", message: `unknown field ${extra}` } });
      if (!Number.isInteger(body.expected_revision) || body.expected_revision < 1) return reply(400, { error: { code: "invalid_request", message: "expected_revision is required" } });
      if (body.name === undefined && body.description === undefined) return reply(400, { error: { code: "invalid_request", message: "name or description is required" } });
      const name = body.name === undefined ? undefined : String(body.name).trim();
      if (name !== undefined && !/^[a-z][a-z0-9_]{0,62}$/.test(name)) return reply(400, { error: { code: "invalid_request", message: "name must match ^[a-z][a-z0-9_]{0,62}$" } });
      const description = body.description === undefined ? undefined : String(body.description).trim();
      if (description !== undefined && Buffer.byteLength(description) > 2000) return reply(400, { error: { code: "invalid_request", message: "description must be at most 2000 bytes" } });
      const reason = String(body.reason ?? "").trim();
      if (Buffer.byteLength(reason) > 2000) return reply(400, { error: { code: "invalid_request", message: "reason must be at most 2000 bytes" } });
      // Revision check first, as the engine does under the row lock.
      if (set.revision !== body.expected_revision) return reply(409, { error: { code: "conflict", message: `feature set revision is ${set.revision}, not ${body.expected_revision}` } });
      if ((name ?? set.name) === set.name && (description ?? set.description ?? "") === (set.description ?? "")) return reply(200, { feature_set: set });
      if (name !== undefined && name !== set.name && state.featureSets.some(item => item.id !== set.id && item.name === name)) return reply(409, { error: { code: "conflict", message: `feature set name "${name}" is already used` } });
      updateFeatureSetMetadata(set, { name, description }, "admin", reason);
      return reply(200, { feature_set: set });
    }
    if (parts[2] === "events" && parts.length === 3 && method === "GET") return reply(200, page(state.featureSetEvents.get(set.id) ?? [], url, "events"));
    if (parts[2] === "versions" && method === "GET") return reply(200, page(state.versions.filter(item => item.feature_set_id === set.id).sort((a, b) => b.version - a.version), url, "feature_set_versions"));
  }
  if (parts[0] === "feature-set-versions") {
    if (parts.length === 1 && method === "POST") {
      if (need("anomaly-models:write")) return true;
      if (!/^[a-z][a-z0-9_]{0,62}$/.test(body.name ?? "") || !body.object_type || !Array.isArray(body.features) || body.features.length < 1 || body.features.length > 64) return reply(400, { error: { code: "invalid_request", message: "name, object_type and 1..64 features are required" } });
      for (const feature of body.features) {
        const keys = Object.keys(feature).filter(key => !["name", "kind", "expression", "categories", "null_policy"].includes(key));
        if (keys.length) return reply(400, { error: { code: "invalid_request", message: `unknown feature field ${keys[0]}` } });
        if (!/^[a-z][a-z0-9_]{0,62}$/.test(feature.name ?? "") || !["numeric", "boolean", "categorical"].includes(feature.kind) || !feature.expression || typeof feature.expression !== "object") return reply(400, { error: { code: "invalid_request", message: `feature ${feature.name}: invalid definition` } });
        if ((feature.kind === "categorical") !== Array.isArray(feature.categories)) return reply(400, { error: { code: "invalid_request", message: `feature ${feature.name}: categories are required for categorical features only` } });
      }
      // AnomalyRegistryService.validateFeatures: one message per problem, joined into "feature set is invalid: …".
      const problems = body.features.flatMap(feature => {
        const denied = functionsIn(feature.expression).find(name => DENIED_FEATURE_FUNCTIONS.includes(name));
        return denied ? [`feature "${feature.name}": function ${denied} is not allowed in features`] : [];
      });
      if (problems.length) return reply(400, { error: { code: "invalid_request", message: `feature set is invalid: ${problems.join("; ")}` } });
      let set = state.featureSets.find(item => item.name === body.name);
      if (set && set.object_type !== body.object_type) return reply(409, { error: { code: "conflict", message: "name bound to another object type" } });
      const hash = contentHash(body.object_type, body.features);
      const identical = set && state.versions.find(item => item.feature_set_id === set.id && item.content_hash === hash);
      // Versions are immutable: an identical replay with another non-empty description is refused.
      if (identical && body.description && body.description !== (identical.description ?? "")) return reply(409, { error: { code: "conflict", message: `feature set "${body.name}" version ${identical.version} has identical content and a different description; versions are immutable (update the feature set description instead)` } });
      if (identical) return reply(200, { feature_set_version: identical, created: false });
      if (!set) { set = { id: randomUUID(), name: body.name, object_type: body.object_type, description: body.description ?? "", latest_version: 0, created_at: now(), created_by: "admin", revision: 1, updated_at: null }; state.featureSets.push(set); state.featureSetEvents.set(set.id, []); }
      set.latest_version += 1;
      const created = { ...version(randomUUID(), set.latest_version, body.status ?? "collecting", body.features), ...(body.description ? { description: body.description } : {}), feature_set_id: set.id, feature_set_name: set.name, object_type: body.object_type, model_revision: "rev-8", content_hash: hash, created_at: now(), status_changed_at: now(), bindings: [{ model_revision: "rev-8", source: "authored", validated_at: now(), validated_by: "admin" }] };
      state.versions.push(created);
      return reply(201, { feature_set_version: created, created: true });
    }
    const found = state.versions.find(item => item.id === parts[1]);
    if (!found) return reply(404, { error: { code: "not_found", message: "version not found" } });
    if (parts.length === 2 && method === "GET") return reply(200, { feature_set_version: found });
    if (parts[2] === "status" && method === "POST") {
      if (need("anomaly-models:write")) return true;
      if (!["collecting", "serving", "disabled"].includes(body.status)) return reply(400, { error: { code: "invalid_request", message: "invalid status" } });
      if (found.status === "disabled" && body.status !== "disabled" && !found.bindings.some(binding => binding.model_revision === "rev-8")) return reply(409, { error: { code: "conflict", message: "re-enabling requires a binding to the current data model revision" } });
      found.status = body.status; found.status_reason = body.reason; found.status_changed_at = now(); found.status_changed_by = "admin";
      return reply(200, { feature_set_version: found });
    }
    if (parts[2] === "bindings" && method === "POST") {
      if (need("anomaly-models:write")) return true;
      found.bindings.push({ model_revision: "rev-8", source: "revalidated", validated_at: now(), validated_by: "admin" });
      resolveSignals(signal => signal.subject_id === found.id && signal.kind === "feature_set_revision_changed");
      return reply(200, { feature_set_version: found });
    }
    if (parts[2] === "models" && method === "GET") return reply(200, page([...state.models.values()].filter(item => item.feature_set_version_id === found.id), url, "models"));
    if (parts[2] === "training-requests" && method === "GET") return reply(200, page(state.trainingRequests.get(found.id) ?? [], url, "training_requests"));
    if (parts[2] === "backfills" && method === "GET") return reply(200, page(state.backfills.get(found.id) ?? [], url, "backfills"));
    if (parts[2] === "backfills" && method === "POST") {
      if (need("anomaly-models:write")) return true;
      const blocking = [...new Set(found.features.flatMap(feature => functionsIn(feature.expression)).filter(name => NOT_REPLAYABLE.includes(name)))];
      if (blocking.length) return reply(400, { error: { code: "invalid_request", message: `features are not replayable: ${blocking.join(", ")}` } });
      if (found.status === "disabled") return reply(409, { error: { code: "conflict", message: "version not active" } });
      if ((state.backfills.get(found.id) ?? []).some(item => ["pending", "running"].includes(item.status))) return reply(409, { error: { code: "conflict", message: "a backfill is already pending or running" } });
      const backfill = { id: randomUUID(), feature_set_version_id: found.id, status: "pending", window_start: "2026-09-02T00:00:00Z", window_end: found.created_at, cursor_created_at: null, decisions_scanned: 0, rows_written: 0, rows_skipped: {}, requested_at: now(), requested_by: "admin", started_at: null, finished_at: null, error: null, updated_at: now() };
      state.backfills.set(found.id, [backfill, ...(state.backfills.get(found.id) ?? [])]);
      return reply(201, { backfill });
    }
  }

  // Training settings
  if (parts[0] === "training-settings" || (parts[0] === "feature-sets" && parts[2] === "training-settings")) {
    const scope = parts[0] === "training-settings" ? "tenant" : parts[1];
    if (!state.settings.has(scope)) return reply(404, { error: { code: "not_found", message: "feature set not found" } });
    if (method === "GET") return reply(200, settingsView(scope));
    if (method === "PUT") {
      if (need("anomaly-models:write")) return true;
      const stored = state.settings.get(scope);
      if (!body.overrides || typeof body.overrides !== "object" || typeof body.expected_revision !== "number") return reply(400, { error: { code: "invalid_request", message: "overrides and expected_revision are required" } });
      for (const [group, values] of Object.entries(body.overrides)) {
        if (!DEFAULTS[group] || typeof values !== "object") return reply(400, { error: { code: "invalid_request", message: `unknown setting ${group}` } });
        for (const key of Object.keys(values)) if (!(key in DEFAULTS[group])) return reply(400, { error: { code: "invalid_request", message: `unknown setting ${group}.${key}` } });
      }
      if (body.expected_revision !== stored.revision) return reply(409, { error: { code: "conflict", message: "training settings changed" } });
      // Out of range on its own (on the defaults) is 400.
      const alone = settingsError(merge(DEFAULTS, body.overrides));
      if (alone) return reply(400, { error: { code: "invalid_request", message: alone } });
      if (scope === "tenant") {
        // Valid alone but out of range combined with a feature set's overrides is 409 (unless that combination was already out of range).
        const previousTenant = merge(DEFAULTS, stored.overrides);
        const conflicts = [];
        for (const [setId, setStored] of state.settings) {
          if (setId === "tenant" || !Object.keys(setStored.overrides).length) continue;
          if (settingsViolations(merge(previousTenant, setStored.overrides)).length) continue;
          const violations = settingsViolations(merge(merge(DEFAULTS, body.overrides), setStored.overrides));
          if (violations.length) conflicts.push({ scope: "feature_set", feature_set_id: setId, feature_set_name: state.featureSets.find(item => item.id === setId)?.name, keys: [...new Set(violations.flatMap(item => item.keys))], message: violations.map(item => item.message).join("; ") });
        }
        if (conflicts.length) return reply(409, settingsConflict(conflicts));
      } else {
        const violations = settingsViolations(merge(merge(DEFAULTS, state.settings.get("tenant").overrides), body.overrides));
        if (violations.length) return reply(409, settingsConflict([{ scope: "tenant", keys: [...new Set(violations.flatMap(item => item.keys))], message: violations.map(item => item.message).join("; ") }]));
      }
      state.settings.set(scope, { overrides: body.overrides, revision: stored.revision + 1, updated_at: now(), updated_by: "admin" });
      return reply(200, settingsView(scope));
    }
  }

  // Signals
  if (parts[0] === "signals") {
    if (parts.length === 1 && method === "GET") return reply(200, page(state.signals, url, "signals"));
    if (parts[2] === "resolve" && method === "POST") {
      if (need("anomaly-models:write")) return true;
      const before = state.signals.length;
      resolveSignals(signal => signal.id === parts[1]);
      return before === state.signals.length ? reply(404, { error: { code: "not_found", message: "signal not found" } }) : reply(204);
    }
  }
  return reply(404, { error: { code: "not_found", message: "route not covered by the anomaly fixture" } });
}

/**
 * POST aliases/{name}/activate: the target must be trained or shadow on a
 * serving version of the alias's object type. The open request for this model
 * is approved, or another open request superseded and a manual approval
 * recorded; the previous active model is retired. Returns [status, body].
 */
function activateAlias(alias, body) {
  const target = typeof body.model_id === "string" && state.models.get(body.model_id);
  if (!target) return [400, { error: { code: "invalid_request", message: "model_id must name a model of the tenant" } }];
  const targetVersion = state.versions.find(item => item.id === target.feature_set_version_id);
  if (!["trained", "shadow"].includes(target.status)) return [409, { error: { code: "conflict", message: `a ${target.status} model cannot be activated` } }];
  if (!targetVersion || targetVersion.status !== "serving" || targetVersion.object_type !== alias.object_type) return [409, { error: { code: "conflict", message: "the model's feature set version is not serving for the alias's object type" } }];
  const previous = alias.active_model_id;
  if (previous) Object.assign(state.models.get(previous), { status: "retired", status_changed_at: now(), status_changed_by: "admin" });
  Object.assign(target, { status: "active", status_changed_at: now(), status_changed_by: "admin" });
  delete target.shadow_state; delete target.shadow_state_reason;
  let approval = state.approvals.find(item => item.alias_id === alias.id && item.status === "requested" && item.model_id === target.id);
  for (const other of state.approvals.filter(item => item.alias_id === alias.id && item.status === "requested" && item !== approval)) Object.assign(other, { status: "superseded", decision_reason: "superseded", decided_at: now(), decided_by: "admin" });
  if (approval) Object.assign(approval, { status: "approved", decided_at: now(), decided_by: "admin", decision_note: body.note });
  else { approval = { id: randomUUID(), alias_id: alias.id, model_id: target.id, previous_model_id: previous ?? undefined, reason: "manual", status: "approved", requested_at: now(), requested_by: "admin", decided_at: now(), decided_by: "admin", decision_note: body.note }; state.approvals.unshift(approval); }
  resolveSignals(signal => signal.kind === "model_approval_pending" && signal.subject_id === alias.id);
  alias.active_model_id = target.id; alias.revision += 1; alias.updated_at = now();
  pushEvent(alias, { action: "activate", ...(previous ? { from_model_id: previous } : {}), to_model_id: target.id, approval_id: approval.id, actor_id: "admin", reason: body.note });
  return [200, { alias, event: state.events.get(alias.id)[0], approval: approvalView(approval) }];
}

/** Moves the tenant training-settings revision as another user would. */
function bumpSettings() {
  const stored = state.settings.get("tenant");
  state.settings.set("tenant", { overrides: { ...stored.overrides, schedule: { interval_hours: 24 } }, revision: stored.revision + 1, updated_at: now(), updated_by: "other-admin" });
}
