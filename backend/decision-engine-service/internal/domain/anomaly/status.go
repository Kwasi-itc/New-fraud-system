package anomaly

// Feature set version states.
//
//	collecting: evaluated and logged for every decision on the object type
//	            (training data), never scored.
//	serving:    evaluated, logged, and usable by models bound to it.
//	disabled:   neither evaluated nor logged; models bound to it answer null.
//
// collecting <-> serving; either -> disabled (by a person, or by the engine's
// fail-safe when the tenant model invalidates a feature); disabled ->
// collecting by a person only after the version is valid for the current
// tenant-model revision.
const (
	FeatureSetStatusCollecting = "collecting"
	FeatureSetStatusServing    = "serving"
	FeatureSetStatusDisabled   = "disabled"
)

// FeatureSetStatusActive reports whether the engine evaluates the version.
func FeatureSetStatusActive(status string) bool {
	return status == FeatureSetStatusCollecting || status == FeatureSetStatusServing
}

// CanTransitionFeatureSet reports whether a person may move a version from
// one state to another.
func CanTransitionFeatureSet(from, to string) bool {
	switch from {
	case FeatureSetStatusCollecting:
		return to == FeatureSetStatusServing || to == FeatureSetStatusDisabled
	case FeatureSetStatusServing:
		return to == FeatureSetStatusCollecting || to == FeatureSetStatusDisabled
	case FeatureSetStatusDisabled:
		return to == FeatureSetStatusCollecting
	default:
		return false
	}
}

// Model artifact states (plan section 3.7.4).
//
//	trained:  accepted (checksum, format and parity verified), not scoring.
//	shadow:   candidate for an alias; scores alongside without affecting
//	          decisions (shadow scoring is Phase 5).
//	active:   the model an alias points to.
//	retired:  was active or shadow; kept for audit and rollback.
//	rejected: refused (failed parity on submission, or rejected by a
//	          reviewer); never loaded.
const (
	ModelStatusTrained  = "trained"
	ModelStatusShadow   = "shadow"
	ModelStatusActive   = "active"
	ModelStatusRetired  = "retired"
	ModelStatusRejected = "rejected"
)

// CanTransitionModel reports whether a model may move between states. Moves
// into and out of active happen only together with an alias pointer change.
func CanTransitionModel(from, to string) bool {
	switch from {
	case ModelStatusTrained:
		return to == ModelStatusShadow || to == ModelStatusActive || to == ModelStatusRejected || to == ModelStatusRetired
	case ModelStatusShadow:
		return to == ModelStatusActive || to == ModelStatusRejected || to == ModelStatusRetired
	case ModelStatusActive:
		return to == ModelStatusRetired
	case ModelStatusRetired:
		// Rollback re-activates a previously active model.
		return to == ModelStatusActive
	default:
		return false
	}
}

// Alias pointer change actions, recorded in the alias history.
const (
	AliasActionCreate     = "create"
	AliasActionActivate   = "activate"
	AliasActionRollback   = "rollback"
	AliasActionDeactivate = "deactivate"
)

// Promotion approval states. Phase 5 raises requests (material difference or
// stale active model); Phase 4 records a direct human approval when a person
// activates or rolls back an alias.
const (
	ApprovalStatusRequested  = "requested"
	ApprovalStatusApproved   = "approved"
	ApprovalStatusRejected   = "rejected"
	ApprovalStatusSuperseded = "superseded"
)

// Approval request reasons.
const (
	ApprovalReasonMaterialDifference = "material_difference"
	ApprovalReasonStaleActive        = "stale_active"
	ApprovalReasonManual             = "manual"
)

// Training request states (driven by Phase 5).
//
//	pending -> claimed -> completed | skipped | failed
//	pending -> cancelled
//	claimed -> pending (claim expired; retried)
const (
	TrainingRequestPending   = "pending"
	TrainingRequestClaimed   = "claimed"
	TrainingRequestCompleted = "completed"
	TrainingRequestSkipped   = "skipped"
	TrainingRequestFailed    = "failed"
	TrainingRequestCancelled = "cancelled"
)

// CanTransitionTrainingRequest mirrors the database guard.
func CanTransitionTrainingRequest(from, to string) bool {
	switch from {
	case TrainingRequestPending:
		return to == TrainingRequestClaimed || to == TrainingRequestCancelled
	case TrainingRequestClaimed:
		return to == TrainingRequestCompleted || to == TrainingRequestSkipped || to == TrainingRequestFailed || to == TrainingRequestPending
	default:
		return false
	}
}

// Operator-visible signal kinds (core.anomaly_signals).
const (
	SignalFeatureSetRevisionChanged = "feature_set_revision_changed"
	SignalFeatureSetDisabled        = "feature_set_disabled_by_failsafe"
	SignalArtifactParityFailed      = "artifact_parity_failed"
	SignalArtifactLoadFailed        = "artifact_load_failed"
	SignalAliasWithoutActiveModel   = "alias_without_active_model"
	SignalFeatureLogHorizon         = "feature_log_partition_missing"
	SignalFeatureEvaluationFailed   = "feature_evaluation_failed"
	// SignalFeatureLogWriteFailed: a decision committed without its feature
	// vector because the feature-log insert failed (subject: the feature set
	// version). The decision's lineage says not_logged_reason
	// feature_log_write_failed.
	SignalFeatureLogWriteFailed = "feature_log_write_failed"
	// SignalModelNotShadowing: a training request's accepted model was
	// stored without entering shadow (no alias trains its feature set, or
	// its version was not active when it arrived), so the gate will never
	// judge it (subject: the model).
	SignalModelNotShadowing = "model_not_shadowing"
)

// NotLoggedFeatureLogWriteFailed is the lineage not_logged_reason of a
// vector whose feature-log insert failed and was rolled back.
const NotLoggedFeatureLogWriteFailed = "feature_log_write_failed"

// Null reasons of anomaly_score, recorded in evidence details.
const (
	NullReasonAliasNotFound          = "alias_not_found"
	NullReasonAliasObjectType        = "alias_object_type_mismatch"
	NullReasonNoActiveModel          = "no_active_model"
	NullReasonModelUnavailable       = "model_unavailable"
	NullReasonParityFailed           = "artifact_parity_failed"
	NullReasonFeatureSetNotServing   = "feature_set_not_serving"
	NullReasonFeatureSetDisabled     = "feature_set_disabled"
	NullReasonRevisionChanged        = "data_model_revision_changed"
	NullReasonFeatureEvaluationError = "feature_evaluation_failed"
	NullReasonTooManyMissing         = "too_many_missing_features"
	NullReasonMissingNotTolerated    = "missing_feature_not_tolerated"
	NullReasonRegistryUnavailable    = "registry_unavailable"
)
