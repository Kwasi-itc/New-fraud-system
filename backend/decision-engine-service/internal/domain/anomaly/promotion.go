package anomaly

import (
	"encoding/json"
	"time"
)

// TrainingRequest is one row of core.anomaly_training_requests (Phase 5
// columns included).
type TrainingRequest struct {
	TenantID            string
	ID                  string
	FeatureSetVersionID string
	AliasID             string
	Status              string
	WindowStart         time.Time
	WindowEnd           time.Time
	RequestedAt         time.Time
	RequestedBy         string
	Parameters          json.RawMessage
	FirstModel          bool
	Approximate         bool
	Attempts            int
	MaxAttempts         int
	ClaimedAt           *time.Time
	ClaimedBy           string
	ClaimToken          string
	ClaimExpiresAt      *time.Time
	HeartbeatAt         *time.Time
	FinishedAt          *time.Time
	ResultModelID       string
	OutcomeCode         string
	OutcomeDetail       string
	RowsUsed            *int64
	RowsExcluded        *int64
	// ResultShadowState and ResultShadowReason are the result model's
	// ModelRecord.ShadowState, filled by the people's reads only.
	ResultShadowState  string
	ResultShadowReason string
}

// TrainingParameters is stored on each request (parameters column): the
// resolved settings the trainer must use, frozen at request time.
type TrainingParameters struct {
	WindowDays int               `json:"window_days"`
	MinRows    int64             `json:"min_rows"`
	MaxRows    int64             `json:"max_rows"`
	Algorithm  AlgorithmSettings `json:"algorithm"`
	// LeaseSeconds is the default lease a claim gets.
	LeaseSeconds int `json:"lease_seconds"`
}

// Training request completion outcomes (trainer vocabulary) and the request
// status each maps to.
const (
	TrainingOutcomeSucceeded = "succeeded"
	TrainingOutcomeSkipped   = "skipped"
	TrainingOutcomeFailed    = "failed"
)

// Error codes of the trainer protocol (all HTTP 409). Each names one state,
// so the trainer never has to infer it from another call.
const (
	// CodeLeaseLost: the lease token does not hold the training request now
	// (never this token, reclaimed, claimed again, failed by the engine, or
	// the lease time has passed).
	CodeLeaseLost = "lease_lost"
	// CodeTrainingRequestFinished: the token's own lease ended with a
	// completion; only an identical complete replays.
	CodeTrainingRequestFinished = "training_request_finished"
	// CodeSubmissionConflict: the submission id is already stored for a
	// different artifact, feature set version or training request.
	CodeSubmissionConflict = "submission_conflict"
	// CodeTrainingRequestHasModel: an earlier attempt of the training request
	// already stored an accepted model; complete with that submission.
	CodeTrainingRequestHasModel = "training_request_has_model"
	// CodeSubmissionNotFound: complete succeeded names a submission that is
	// not stored for this training request.
	CodeSubmissionNotFound = "submission_not_found"
	// CodeSubmissionRejected: complete succeeded names a submission the
	// engine rejected (parity check failed on submission).
	CodeSubmissionRejected = "submission_rejected"
)

// Skip and failure reason codes the engine itself records.
const (
	TrainingReasonBelowMinimumRows = "below_minimum_rows"
	TrainingReasonLeaseExpired     = "lease_expired"
)

// Candidate evaluation states (core.anomaly_candidate_evaluations).
//
//	shadowing:          in shadow; the gate has not decided yet.
//	approval_requested: the gate (or the first-model / stale rule) asked a
//	                    reviewer; an approval row is open.
//	not_material:       not materially different from the active model, and
//	                    the active model is not stale: kept as a record, the
//	                    model is retired.
//	inconclusive:       the shadow period ended without enough usable scores
//	                    and no rule required approval: retired.
//	superseded:         a newer candidate replaced it.
//	approved / rejected: a reviewer decided.
//	withdrawn:          the model left shadow another way (a person retired,
//	                    rejected or activated a model outside the request).
const (
	CandidateShadowing         = "shadowing"
	CandidateApprovalRequested = "approval_requested"
	CandidateNotMaterial       = "not_material"
	CandidateInconclusive      = "inconclusive"
	CandidateSuperseded        = "superseded"
	CandidateApproved          = "approved"
	CandidateRejected          = "rejected"
	CandidateWithdrawn         = "withdrawn"
)

// Approval reasons added in Phase 5.
const (
	ApprovalReasonFirstModel          = "first_model"
	ApprovalReasonReplacesApproximate = "replaces_approximate"
)

// Rejection reason codes (anomaly_promotion_approvals.decision_reason).
var RejectionReasons = map[string]bool{
	"scores_implausible":      true,
	"alert_rate_unacceptable": true,
	"insufficient_evidence":   true,
	"data_quality":            true,
	"other":                   true,
}

// Phase 5 signal kinds.
const (
	SignalApprovalPending       = "model_approval_pending"
	SignalTrainingRequestFailed = "training_request_failed"
	SignalTrainingSettings      = "training_settings_invalid"
	SignalShadowScoresDropped   = "shadow_scores_dropped"
)

// System actors.
const (
	SchedulerActor = "system:anomaly-training-scheduler"
	GateActor      = "system:anomaly-gate"
	BackfillActor  = "system:anomaly-backfill"
)

// CandidateEvaluation is one candidate's shadow period and gate outcome.
type CandidateEvaluation struct {
	TenantID            string
	ModelID             string
	AliasID             string
	FeatureSetVersionID string
	Status              string
	ShadowStartedAt     time.Time
	EvaluatedAt         *time.Time
	OutcomeReason       string
	ApprovalID          string
	ComparedModelID     string
	SampleSize          *int
	Comparison          json.RawMessage
	Disagreements       json.RawMessage
	UpdatedAt           time.Time
}

// ShadowScore is one row of core.anomaly_shadow_scores. DecisionID is the
// decision whose feature-log row holds the vector.
type ShadowScore struct {
	TenantID                  string
	ModelID                   string
	EvaluatedAt               time.Time
	DecisionID                string
	AliasID                   string
	FeatureSetVersionID       string
	ObjectID                  string
	Score                     *float64
	RawScore                  *float64
	NullReason                string
	ActiveModelID             string
	ActiveFeatureSetVersionID string
	ActiveScore               *float64
	ActiveNullReason          string
}

// GateSample is one shadow score as the gate reads it.
type GateSample struct {
	DecisionID    string
	EvaluatedAt   time.Time
	ObjectID      string
	Score         *float64
	ActiveScore   *float64
	ActiveModelID string
	Excluded      bool
	LogMissing    bool
}

// Backfill states (core.anomaly_feature_backfills).
const (
	BackfillPending   = "pending"
	BackfillRunning   = "running"
	BackfillCompleted = "completed"
	BackfillFailed    = "failed"
	BackfillCancelled = "cancelled"
)

// Backfill is one approximate backfill run of a feature set version.
type Backfill struct {
	TenantID            string
	ID                  string
	FeatureSetVersionID string
	Status              string
	WindowStart         time.Time
	WindowEnd           time.Time
	CursorCreatedAt     *time.Time
	CursorDecisionID    string
	DecisionsScanned    int64
	RowsWritten         int64
	RowsSkipped         map[string]int64
	RequestedAt         time.Time
	RequestedBy         string
	StartedAt           *time.Time
	FinishedAt          *time.Time
	Error               string
	UpdatedAt           time.Time
}

// SettingsRecord is one stored override document.
type SettingsRecord struct {
	TenantID     string
	ID           string
	FeatureSetID string
	Settings     json.RawMessage
	Revision     int64
	UpdatedAt    time.Time
	UpdatedBy    string
}
