import type { AnomalyApprovalReason, AnomalyRejectReason, AnomalySignal } from "@/lib/anomaly-api";

// Plain-language wording for the anomaly registry. Unknown codes fall back to
// a readable form of the code so later backend values still display.

export const APPROVAL_REASONS: Record<AnomalyApprovalReason, { label: string; text: string }> = {
  material_difference: {
    label: "Material difference",
    text: "The candidate ranks or alerts differently enough from the active model that a person must decide.",
  },
  stale_active: {
    label: "Active model is stale",
    text: "The active model is older than the stale-model age, so a fresh candidate asks for approval even though it is not materially different.",
  },
  first_model: {
    label: "First model",
    text: "The alias has no active model. Approving makes this the first model that anomaly_score uses for this alias.",
  },
  replaces_approximate: {
    label: "Replaces an approximate model",
    text: "The active model was trained on backfilled (approximate) vectors and this candidate was not.",
  },
  manual: {
    label: "Manual",
    text: "Recorded by a person who activated or rolled back the alias directly.",
  },
};

export const REJECT_REASONS: Array<{ value: AnomalyRejectReason; label: string }> = [
  { value: "scores_implausible", label: "Scores are implausible" },
  { value: "alert_rate_unacceptable", label: "Alert rate is unacceptable" },
  { value: "insufficient_evidence", label: "Insufficient evidence" },
  { value: "data_quality", label: "Data quality concern" },
  { value: "other", label: "Other" },
];

export const GATE_TESTS: Record<string, { label: string; text: string; comparison: "below" | "above" }> = {
  rank_correlation: {
    label: "Rank correlation (Spearman)",
    text: "How similarly the two models order the same records. Below the limit (or undefined) is material.",
    comparison: "below",
  },
  top_overlap: {
    label: "Top-set overlap",
    text: "Share of each model's highest-scoring records that the other model also places at the top. Below the limit is material.",
    comparison: "below",
  },
  alert_rate_change: {
    label: "Alert-rate change",
    text: "Change in the share of records that cross each threshold. Above the limit at any threshold is material.",
    comparison: "above",
  },
};

/** Why anomaly_score answered null (decision engine internal/domain/anomaly/status.go). */
export const ANOMALY_NULL_REASONS: Record<string, string> = {
  alias_not_found: "No alias with this name exists for the tenant.",
  alias_object_type_mismatch: "The alias scores another object type than the trigger record.",
  no_active_model: "The alias has no active model yet. Rules using it are skipped until a model is approved.",
  model_unavailable: "The active model could not be loaded by the engine.",
  artifact_parity_failed: "The active model failed its parity check when loaded, so it is not used.",
  feature_set_not_serving: "The model's feature set version is not serving.",
  feature_set_disabled: "The model's feature set version is disabled.",
  data_model_revision_changed: "The data model changed and the feature set version is not yet bound to the new revision.",
  feature_evaluation_failed: "A feature expression failed to evaluate for this record.",
  too_many_missing_features: "More features were missing than the model tolerates.",
  missing_feature_not_tolerated: "A feature the model cannot do without was missing.",
  registry_unavailable: "The model registry could not be loaded; the engine retries shortly.",
};

export function anomalyNullReasonText(reason: string) {
  return ANOMALY_NULL_REASONS[reason] ?? `No score (${humanize(reason)}).`;
}

/**
 * What "contribution" means for an isolation forest score (decision engine
 * internal/domain/anomaly/scorer.go TopContributions). Shown wherever the top
 * features appear so the share is not read as a causal or additive breakdown.
 */
export const CONTRIBUTION_EXPLANATION =
  "Share of the path shortening: each split on this record's path credits the input it tested with how far it cut the record off from the training samples (fewer expected steps to isolate it). Shares are of the positive total. This shows which inputs the model used to set the record apart; it is not an additive breakdown of the score and not a cause. Decisions recorded before per-decision explanations existed used an earlier inverse-depth share.";

const SIGNAL_TEXT: Record<string, string> = {
  model_approval_pending: "A candidate model is waiting for approval.",
  training_request_failed: "A training request failed.",
  training_settings_invalid: "The effective training settings are out of range, so training is skipped.",
  shadow_scores_dropped: "Shadow scores were dropped (queue full or past the shadow-score partitions); the gate sees fewer samples.",
  artifact_parity_failed: "A submitted or loaded model failed its parity check.",
  artifact_load_failed: "A model could not be loaded.",
  feature_set_revision_changed: "The data model changed; the feature set version must be re-bound before it is evaluated again.",
  data_model_revision_changed: "The data model changed; the feature set version must be re-bound before it is evaluated again.",
  feature_set_disabled_by_failsafe: "A feature no longer validates against the data model, so the version was disabled.",
  alias_without_active_model: "A rule calls an alias that has no active model.",
  feature_log_partition_missing: "The feature log has no partition for the current time, so vectors are not logged.",
  feature_evaluation_failed: "Feature evaluation failed on decisions.",
  feature_log_write_failed: "A decision's feature vector could not be written to the feature log. The decision itself was committed; the vector and its shadow scores are missing, so training and the gate see fewer rows.",
  model_not_shadowing: "An accepted model was stored as trained without entering shadow, so the gate cannot compare it with the active model.",
};

/** Why an accepted model is not in shadow (shadow_state_reason with shadow_state not_shadowing). */
export const SHADOW_STATE_REASONS: Record<string, string> = {
  no_alias_trains_feature_set: "No alias uses this model's feature set as its training source, so there was nothing to shadow.",
  alias_object_type_mismatch: "The alias that trains this feature set scores a different object type than the model.",
  feature_set_version_not_active: "The model's feature set version was no longer serving when the model was accepted.",
  not_recorded: "The model was stored before the engine recorded a reason.",
};

/** Plain-language shadow state of a model or training request; undefined when the read carries none. */
export function shadowStateText(state?: string, reason?: string): string | undefined {
  if (state === "shadowing") return "In shadow: it scores live traffic alongside the active model for comparison.";
  if (state === "not_shadowing") return `Not in shadow. ${reason ? SHADOW_STATE_REASONS[reason] ?? humanize(reason) : "No reason was given."}`;
  return undefined;
}

/** Why a decision's feature vector was not logged (anomaly_lineage feature_sets[].not_logged_reason). */
export const NOT_LOGGED_REASONS: Record<string, string> = {
  feature_log_write_failed: "the feature-log write failed and was rolled back; the decision itself was committed, and its shadow scores were dropped",
  feature_log_partition_missing: "the feature log had no partition for the decision's time",
};

export function signalText(kind: string) {
  return SIGNAL_TEXT[kind] ?? humanize(kind);
}

/** Signals about a feature set version whose data-model revision is no longer bound. */
export function isRevisionSignal(signal: Pick<AnomalySignal, "kind">) {
  return signal.kind === "feature_set_revision_changed" || signal.kind === "data_model_revision_changed";
}

export function humanize(code: string) {
  const text = code.replace(/_/g, " ").trim();
  return text ? text.charAt(0).toUpperCase() + text.slice(1) : code;
}

export function formatInstant(value: string | null | undefined) {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return `${new Intl.DateTimeFormat("en-GB", { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" }).format(date)} UTC`;
}

export function formatNumber(value: number | null | undefined, digits = 4) {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return new Intl.NumberFormat("en-GB", { maximumFractionDigits: digits }).format(value);
}

export function formatPercent(value: number | null | undefined, digits = 2) {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return `${new Intl.NumberFormat("en-GB", { maximumFractionDigits: digits }).format(value * 100)}%`;
}

export function shortId(id: string | null | undefined) {
  return id ? id.slice(0, 8) : "—";
}

export const OPERATOR_SYMBOLS: Record<string, string> = { gt: ">", gte: "≥", lt: "<", lte: "≤" };
