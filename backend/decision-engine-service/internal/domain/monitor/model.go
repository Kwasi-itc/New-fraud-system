package monitor

import (
	"encoding/json"
	"time"
)

// Monitor is a stored monitor definition.
type Monitor struct {
	TenantID    string     `json:"tenant_id"`
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Status      string     `json:"status"`
	Severity    string     `json:"severity"`
	Spec        Spec       `json:"spec"`
	Version     int64      `json:"version"`
	CreatedAt   time.Time  `json:"created_at"`
	CreatedBy   string     `json:"created_by"`
	UpdatedAt   time.Time  `json:"updated_at"`
	UpdatedBy   string     `json:"updated_by"`
	ArchivedAt  *time.Time `json:"archived_at,omitempty"`
}

// State is a monitor's evaluation state.
type State struct {
	TenantID            string     `json:"-"`
	MonitorID           string     `json:"-"`
	Enabled             bool       `json:"enabled"`
	SpecVersion         int64      `json:"spec_version"`
	Watermark           time.Time  `json:"watermark"`
	NextDueAt           time.Time  `json:"next_due_at"`
	LeaseToken          string     `json:"-"`
	LeaseUntil          *time.Time `json:"lease_until,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastError           string     `json:"last_error"`
	LastAttemptAt       *time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	WaitingReason       string     `json:"waiting_reason"`
	WaitingSince        *time.Time `json:"waiting_since,omitempty"`
	// RollupChangesSeen: rollup bucket changes with last_changed_at at or
	// before it (database time) have been consumed (README "Late data").
	RollupChangesSeen time.Time `json:"rollup_changes_seen"`
	// ReviseFrom: evaluated windows ending after it are queued for a
	// late-data revision.
	ReviseFrom         *time.Time `json:"revise_from,omitempty"`
	DecisionChangeSeen int64      `json:"-"`
}

// Evaluation outcomes.
const (
	OutcomeEvaluated        = "evaluated"
	OutcomeSuppressed       = "suppressed"
	OutcomeSkippedGap       = "skipped_gap"
	OutcomeSkippedRetention = "skipped_retention"
	// OutcomeSkippedPopulation: an all_activity monitor's window starts
	// before the definition's all_activity_from, so the all-activity totals
	// of its buckets are incomplete (decision-engine migration 000052).
	OutcomeSkippedPopulation = "skipped_population_unavailable"
)

// Evaluation is one evaluated (or skipped) window.
type Evaluation struct {
	MonitorID       string    `json:"monitor_id"`
	WindowStart     time.Time `json:"window_start"`
	WindowEnd       time.Time `json:"window_end"`
	SpecVersion     int64     `json:"spec_version"`
	Outcome         string    `json:"outcome"`
	GroupsEvaluated int       `json:"groups_evaluated"`
	GroupsBreached  int       `json:"groups_breached"`
	GroupsTruncated bool      `json:"groups_truncated"`
	SignalsOpened   int       `json:"signals_opened"`
	SignalsUpdated  int       `json:"signals_updated"`
	SignalsResolved int       `json:"signals_resolved"`
	DurationMS      int       `json:"duration_ms"`
	EvaluatedAt     time.Time `json:"evaluated_at"`
	// Revision is the window's late-data re-evaluation, if any.
	Revision *Revision `json:"revision,omitempty"`
}

// Revision reasons.
const (
	// RevisionLateRollupData: ingestion changed rollup buckets of the window
	// after it was evaluated (rollup_buckets_v1.last_changed_at).
	RevisionLateRollupData = "late_rollup_data"
	// RevisionLateDecisions: decisions committed after the window was
	// evaluated were folded into its buckets (decision_counts sources).
	RevisionLateDecisions = "late_decisions"
)

// Revision records the late-data re-evaluation of an evaluated window. One
// row per window; Revisions counts re-evaluations (decision-count windows
// can be revised again when more late decisions arrive).
type Revision struct {
	Reason          string    `json:"reason"`
	Revisions       int       `json:"revisions"`
	GroupsEvaluated int       `json:"groups_evaluated"`
	GroupsBreached  int       `json:"groups_breached"`
	GroupsChanged   int       `json:"groups_changed"`
	SignalsOpened   int       `json:"signals_opened"`
	SignalsUpdated  int       `json:"signals_updated"`
	SignalsResolved int       `json:"signals_resolved"`
	RevisedAt       time.Time `json:"revised_at"`
}

// Signal kinds and codes.
const (
	SignalKindDetection   = "detection"
	SignalKindOperational = "operational"

	SignalCodeFired              = "fired"
	SignalCodeGroupCapExceeded   = "group_cap_exceeded"
	SignalCodeSourceUnavailable  = "source_unavailable"
	SignalCodeSourceNotSettled   = "source_not_settled"
	SignalCodeEvaluationFailing  = "evaluation_failing"
	SignalCodeCaseDeliveryFailed = "case_delivery_failed"
	SignalCodeWindowsSkipped     = "windows_skipped"

	SignalStateOpen     = "open"
	SignalStateResolved = "resolved"
)

// Signal resolutions.
const (
	ResolutionReturnedToNormal = "returned_to_normal"
	ResolutionMonitorDisabled  = "monitor_disabled"
	ResolutionMonitorArchived  = "monitor_archived"
	ResolutionConditionCleared = "condition_cleared"
	ResolutionMonitorChanged   = "monitor_changed"
	// ResolutionRevisedNotBreached: a late-data revision found that the
	// signal's only breaching window(s) no longer breach.
	ResolutionRevisedNotBreached = "revised_not_breached"
)

// Signal is a detection or operational signal.
type Signal struct {
	TenantID              string          `json:"tenant_id"`
	ID                    string          `json:"id"`
	MonitorID             string          `json:"monitor_id"`
	MonitorName           string          `json:"monitor_name,omitempty"`
	Kind                  string          `json:"kind"`
	Code                  string          `json:"code"`
	GroupKey              string          `json:"group_key"`
	State                 string          `json:"state"`
	Severity              string          `json:"severity"`
	SpecVersion           int64           `json:"spec_version"`
	FirstWindowStart      *time.Time      `json:"first_window_start,omitempty"`
	FirstWindowEnd        *time.Time      `json:"first_window_end,omitempty"`
	LastWindowEnd         *time.Time      `json:"last_window_end,omitempty"`
	LastBreachWindowEnd   *time.Time      `json:"last_breach_window_end,omitempty"`
	WindowsBreached       int             `json:"windows_breached"`
	NormalStreak          int             `json:"normal_streak"`
	Observed              *float64        `json:"observed,omitempty"`
	Expected              *float64        `json:"expected,omitempty"`
	Statistic             *float64        `json:"statistic,omitempty"`
	Threshold             *float64        `json:"threshold,omitempty"`
	PeakObserved          *float64        `json:"peak_observed,omitempty"`
	Detail                json.RawMessage `json:"detail"`
	CaseID                *string         `json:"case_id,omitempty"`
	DeliverySequence      int             `json:"delivery_sequence"`
	LastUpdateDeliveredAt *time.Time      `json:"last_update_delivered_window_end,omitempty"`
	OpenedAt              time.Time       `json:"opened_at"`
	UpdatedAt             time.Time       `json:"updated_at"`
	ResolvedAt            *time.Time      `json:"resolved_at,omitempty"`
	Resolution            string          `json:"resolution,omitempty"`
}

// Observation is one recorded window of a series.
type Observation struct {
	GroupKey       string    `json:"group_key"`
	WindowStart    time.Time `json:"window_start"`
	WindowEnd      time.Time `json:"window_end"`
	SignalID       *string   `json:"signal_id,omitempty"`
	Breached       bool      `json:"breached"`
	Observed       *float64  `json:"observed,omitempty"`
	Expected       *float64  `json:"expected,omitempty"`
	Statistic      *float64  `json:"statistic,omitempty"`
	Threshold      *float64  `json:"threshold,omitempty"`
	BaselinePoints *int      `json:"baseline_points,omitempty"`
	RecordedAt     time.Time `json:"recorded_at"`
	// RevisedAt is set when a late-data re-read changed the window's
	// breach (the values shown are the revised ones).
	RevisedAt *time.Time `json:"revised_at,omitempty"`
	// Original* are the values first evaluated for a revised window
	// (present only with RevisedAt). OriginalBreached absent on a revised
	// window means the window had no observation for the group before the
	// re-read recorded one.
	OriginalBreached  *bool    `json:"original_breached,omitempty"`
	OriginalObserved  *float64 `json:"original_observed,omitempty"`
	OriginalExpected  *float64 `json:"original_expected,omitempty"`
	OriginalStatistic *float64 `json:"original_statistic,omitempty"`
	OriginalThreshold *float64 `json:"original_threshold,omitempty"`
}

// Delivery events and states.
const (
	DeliveryOpened   = "opened"
	DeliveryUpdated  = "updated"
	DeliveryResolved = "resolved"

	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
)

// Delivery failure classes (README "Monitors", "Case delivery").
const (
	// DeliveryFailureTransient: network error, 408, 425, 429 or 5xx;
	// retried with back-off.
	DeliveryFailureTransient = "transient"
	// DeliveryFailureConfiguration: the intake URL is missing, signing
	// failed, the intake redirected or answered 401, 403, 404 or 405;
	// retried on a slower schedule so a fixed configuration heals by itself.
	DeliveryFailureConfiguration = "configuration"
	// DeliveryFailureRejected: case-manager rejected the event (400, 409,
	// 422 and other 4xx); failed at once, re-drivable.
	DeliveryFailureRejected = "rejected"
)

// Delivery is one case-manager outbox row.
type Delivery struct {
	TenantID    string          `json:"tenant_id"`
	ID          string          `json:"id"`
	SignalID    string          `json:"signal_id"`
	MonitorID   string          `json:"monitor_id"`
	Sequence    int             `json:"sequence"`
	Event       string          `json:"event"`
	Payload     json.RawMessage `json:"payload"`
	Status      string          `json:"status"`
	Attempts    int             `json:"attempts"`
	AvailableAt time.Time       `json:"available_at"`
	LastError   string          `json:"last_error"`
	CaseID      *string         `json:"case_id,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	DeliveredAt *time.Time      `json:"delivered_at,omitempty"`
	// FailureClass is the class of the latest failed attempt (empty when
	// no attempt failed or the row was delivered).
	FailureClass string `json:"failure_class,omitempty"`
	// ClassFailures counts consecutive failed attempts in FailureClass,
	// since FailingSince.
	ClassFailures int        `json:"class_failures"`
	FailingSince  *time.Time `json:"failing_since,omitempty"`
	// SupersededAt: a later event of the signal was delivered after this
	// row failed; the row is no longer outstanding.
	SupersededAt *time.Time `json:"superseded_at,omitempty"`
	RedriveCount int        `json:"redrive_count"`
	RedrivenAt   *time.Time `json:"redriven_at,omitempty"`
	RedrivenBy   string     `json:"redriven_by,omitempty"`
}

// RollupDefinition is the monitor-relevant view of an ingestion rollup
// definition (core_ingestion.rollup_definitions_v1).
type RollupDefinition struct {
	TenantID       string    `json:"-"`
	ID             string    `json:"definition_id"`
	Status         string    `json:"definition_status"`
	Purpose        string    `json:"purpose"`
	TableName      string    `json:"table_name"`
	GroupField     string    `json:"group_field"`
	PartitionField string    `json:"partition_field"`
	TimeField      string    `json:"time_field"`
	ValueField     string    `json:"value_field"`
	ValueType      string    `json:"value_type"`
	ProfileName    string    `json:"profile_name"`
	ProfileScope   string    `json:"profile_scope"`
	CreatedAt      time.Time `json:"created_at"`
	// AllActivityFrom: the all-activity totals (population all_activity) are
	// complete for buckets starting at or after it; nil means every bucket
	// (ingestion 000016).
	AllActivityFrom *time.Time `json:"all_activity_from"`
}

// Numeric reports whether the definition's value field is numeric.
func (d RollupDefinition) Numeric() bool { return d.ValueType == "int" || d.ValueType == "float" }

// Info returns the validation facts for a spec.
func (d RollupDefinition) Info() SourceInfo {
	return SourceInfo{Found: true, Partitioned: d.PartitionField != "", NumericValue: d.Numeric()}
}

// DecisionCoverage is the decision-count aggregator's coverage for a tenant.
type DecisionCoverage struct {
	CoverageStart   time.Time `json:"coverage_start"`
	CompleteThrough time.Time `json:"complete_through"`
}
