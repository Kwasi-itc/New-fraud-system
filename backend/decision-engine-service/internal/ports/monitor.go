package ports

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
)

// MonitorRangeCell is a source cell aggregated over one of the requested
// ranges (Range indexes the request's ranges).
type MonitorRangeCell struct {
	Range int
	Cell  monitor.Cell
}

// MonitorSourceReader reads monitor metric sources. Rollup reads go through
// ingestion's documented views (core_ingestion.rollup_definitions_v1,
// rollup_buckets_v1, rollup_pending_deltas_v1); decision counts through the
// engine's own core.monitor_decision_counts.
type MonitorSourceReader interface {
	// RollupDefinition and ListRollupDefinitions return
	// ErrMonitorAllActivityUnavailable when the view has no
	// all_activity_from (ingestion 000016 not applied).
	RollupDefinition(ctx context.Context, tenantID, definitionID string) (monitor.RollupDefinition, bool, error)
	ListRollupDefinitions(ctx context.Context, tenantID string, limit int) ([]monitor.RollupDefinition, error)
	// RollupPendingBefore reports whether a captured delta of the definition
	// with event_time before end is not yet folded into buckets.
	RollupPendingBefore(ctx context.Context, tenantID, definitionID string, end time.Time) (bool, error)
	// RollupGroups lists the definition's group values at a resolution in
	// order, after `after`, at most limit (keyset).
	RollupGroups(ctx context.Context, tenantID, definitionID string, resolution int32, after string, limit int) ([]string, error)
	// RollupCells aggregates the buckets of the given groups per range,
	// group and partition, counting the population's records
	// (monitor.PopulationAllActivity: the all_* columns;
	// monitor.PopulationBaselineEligible: rows/value_*).
	// ErrMonitorAllActivityUnavailable: all_activity was asked for and the
	// view has no all_* columns (ingestion 000016 not applied).
	RollupCells(ctx context.Context, tenantID, definitionID, population string, resolution int32, groups []string,
		ranges []monitor.TimeRange) ([]MonitorRangeCell, error)
	// RollupChanges reads the definition's bucket changes at a resolution
	// with last_changed_at in (after, now() - margin] (database time), at
	// most limit in last_changed_at order, and reports the earliest changed
	// bucket_start in [from, to) among them. ErrMonitorRollupChangesUnavailable: the
	// ingestion view has no last_changed_at (ingestion 000010 not applied).
	RollupChanges(ctx context.Context, tenantID, definitionID string, resolution int32, after time.Time, margin time.Duration,
		from, to time.Time, limit int) (MonitorRollupChanges, error)
	DecisionCoverage(ctx context.Context, tenantID string) (monitor.DecisionCoverage, bool, error)
	// DecisionCells aggregates decision counts per range, scenario and outcome.
	DecisionCells(ctx context.Context, tenantID string, ranges []monitor.TimeRange) ([]MonitorRangeCell, error)
}

// MonitorPage is a keyset page request.
type MonitorPage struct {
	Limit int
	After string
}

// MonitorWithState is a monitor and its evaluation state.
type MonitorWithState struct {
	Monitor monitor.Monitor
	State   monitor.State
}

// MonitorSignalFilter filters signal listings.
type MonitorSignalFilter struct {
	MonitorID string
	State     string
	Kind      string
	// ByUpdated orders by updated_at (the tenant-wide listing, also when
	// filtered by monitor) instead of opened_at (a monitor's own listing).
	ByUpdated bool
}

// MonitorOpenCounts is a monitor's number of open signals by kind.
type MonitorOpenCounts struct {
	Detection   int
	Operational int
}

// MonitorInbox is what monitor authoring needs to know about a case-manager
// inbox (case-manager README "Monitor signals on cases": the read workflow
// authoring already performs).
type MonitorInbox struct {
	Found  bool
	Active bool
	// Member: the actor is a member of the inbox (inbox_users).
	Member bool
}

// MonitorInboxReader validates a case route at save time.
type MonitorInboxReader interface {
	Inbox(ctx context.Context, tenantID, inboxID, userID string) (MonitorInbox, error)
}

// MonitorSignalAsOf is a signal reconstructed as of a time: the state at
// that time and the observations whose window ended by then.
type MonitorSignalAsOf struct {
	Signal                monitor.Signal
	Observations          []monitor.Observation
	ObservationsTruncated bool
}

// MonitorRevisionPointer moves a monitor's late-data revision cursor.
type MonitorRevisionPointer struct {
	RollupChangesSeen  time.Time
	ReviseFrom         *time.Time
	DecisionChangeSeen int64
}

// MonitorRevisionCommit is everything one late-data revision of a window
// changes. It is applied in one transaction fenced by the lease token and
// spec version (the watermark does not move). Revision is nil when the
// window was not re-evaluated (only the pointer moves).
type MonitorRevisionCommit struct {
	TenantID      string
	MonitorID     string
	LeaseToken    string
	SpecVersion   int64
	WindowEnd     time.Time
	Revision      *monitor.Revision
	InsertSignals []monitor.Signal
	UpdateSignals []monitor.Signal
	// Observations are upserted by (window_start, group).
	Observations []monitor.Observation
	Deliveries   []monitor.Delivery
	Pointer      MonitorRevisionPointer
	LeaseUntil   time.Time
}

// MonitorDecisionChanges summarises late decision folds after a sequence.
// MonitorRuntimeGauges are database-wide monitor gauges (all tenants) for
// GET /v1/admin/runtime-metrics. Counts stop at the reader's limit.
type MonitorRuntimeGauges struct {
	MonitorsOverdue          int
	OldestDueAgeSeconds      float64
	DeliveriesPending        int
	OldestPendingAgeSeconds  float64
	DeliveriesFailed24h      int
	ReplayJobsQueued         int
	ReplayJobsRunning        int
	DecisionFeedBacklog      int
	DecisionCountsMaxLagSecs float64
	// PendingByClass: pending deliveries by the class of their latest
	// failed attempt; FailedByClass: failed, not superseded deliveries
	// (outstanding) by class. Each read stops at the limit.
	PendingByClass MonitorDeliveryClassCounts
	FailedByClass  MonitorDeliveryClassCounts
}

// MonitorGaugeReader reads MonitorRuntimeGauges.
type MonitorGaugeReader interface {
	RuntimeGauges(ctx context.Context, overdueAfter time.Duration, limit int) (MonitorRuntimeGauges, error)
}

// ErrMonitorCaseManagerUnavailable reports that case-manager's inbox tables
// (case_manager.inboxes, inbox_users) are not present in the shared
// database, so a monitor's case route cannot be validated (case-manager
// migrations have not run).
var ErrMonitorCaseManagerUnavailable = errors.New("case-manager inbox read contract is unavailable (case-manager migrations not applied)")

// ErrMonitorRollupChangesUnavailable reports that ingestion's rollup read
// contract does not expose last_changed_at yet.
var ErrMonitorRollupChangesUnavailable = errors.New("rollup_buckets_v1.last_changed_at is unavailable (ingestion migration 000010)")

// ErrMonitorAllActivityUnavailable reports that ingestion's rollup read
// contract does not expose the all-activity columns yet
// (rollup_definitions_v1.all_activity_from, rollup_buckets_v1.all_*). Rollup
// monitors cannot be evaluated or saved until it does; nothing is read as
// zero.
var ErrMonitorAllActivityUnavailable = errors.New("rollup all-activity read contract is unavailable " +
	"(rollup_definitions_v1.all_activity_from / rollup_buckets_v1.all_*: apply ingestion migration 000016)")

// MonitorRollupChanges is one poll of rollup bucket changes.
type MonitorRollupChanges struct {
	// Through is the new consumed bound (database time): now() - margin, or
	// less when the limit was reached.
	Through time.Time
	Scanned int
	// More: the limit was reached and further changes may be pending.
	More bool
	// Overflow: one writing transaction changed more buckets than the limit
	// (a rebuild); the earliest change in range is unknown, so the caller
	// revises every window it may touch.
	Overflow bool
	// EarliestBucket is the earliest changed bucket_start in [from, to)
	// among the changes read.
	EarliestBucket *time.Time
}

type MonitorDecisionChanges struct {
	MaxSeq     int64
	BucketFrom *time.Time
}

// MonitorReplayClaim is the outcome of claiming a replay job for a run.
type MonitorReplayClaim struct {
	Job monitor.ReplayJob
	// Claimed: the caller holds the job's lease and runs it.
	Claimed bool
	// RetryAt is set when the job must wait (another job of the tenant is
	// running, or a previous attempt still holds an unexpired lease).
	RetryAt *time.Time
}

// MonitorReplayCheckpoint persists a running job's progress, fenced by the
// lease token.
type MonitorReplayCheckpoint struct {
	TenantID    string
	JobID       string
	LeaseToken  string
	Windows     []monitor.ReplayWindow
	Events      []monitor.ReplayEvent
	WindowsDone int
	EventsTotal int
	Checkpoint  []byte
	LeaseUntil  time.Time
	At          time.Time
	// Finish, when set, ends the job in this state (succeeded, failed or
	// cancelled) with Result or the error.
	Finish       string
	Result       *monitor.ReplaySummary
	ErrorCode    string
	ErrorMessage string
	ExpiresAt    time.Time
}

// MonitorClaim is a leased monitor evaluation.
type MonitorClaim struct {
	TenantID   string
	MonitorID  string
	LeaseToken string
}

// MonitorWindowCommit is everything one evaluated window changes. It is
// applied in one transaction fenced by the lease token, the expected
// watermark and the spec version.
type MonitorWindowCommit struct {
	TenantID          string
	MonitorID         string
	LeaseToken        string
	SpecVersion       int64
	ExpectedWatermark time.Time
	NewWatermark      time.Time
	LeaseUntil        time.Time
	Evaluation        monitor.Evaluation
	// Streaks: > 0 upserts the group's breach streak, 0 deletes it.
	Streaks       map[string]int
	InsertSignals []monitor.Signal
	UpdateSignals []monitor.Signal
	Observations  []monitor.Observation
	Deliveries    []monitor.Delivery
}

// MonitorRunEnd releases a lease and schedules the next run.
type MonitorRunEnd struct {
	TenantID            string
	MonitorID           string
	LeaseToken          string
	NextDueAt           time.Time
	Failed              bool
	LastError           string
	WaitingReason       string
	At                  time.Time
	ConsecutiveFailures int
}

// MonitorDeliveryResult completes a claimed delivery. A failed attempt
// carries its class and streak (Class, ClassFailures, FailingSince); Failed
// ends automatic retries, otherwise the row is retried at RetryAt.
type MonitorDeliveryResult struct {
	Delivered     bool
	CaseID        string
	Failed        bool
	Class         string
	ClassFailures int
	FailingSince  time.Time
	Error         string
	RetryAt       time.Time
	CompletedAt   time.Time
}

// Re-drive scopes.
const (
	MonitorRedriveSignal  = "signal"
	MonitorRedriveMonitor = "monitor"
)

// MonitorRedriveRequest re-queues the deliveries of one signal (Scope
// signal, SignalID set) or of one monitor's signals (Scope monitor) that
// need attention: failed and not superseded, or pending in a failure
// back-off. At most Limit rows are considered.
type MonitorRedriveRequest struct {
	TenantID  string
	MonitorID string
	SignalID  string
	Scope     string
	Limit     int
	AuditID   string
	Actor     string
	At        time.Time
}

// MonitorRedrivenDelivery is one re-queued delivery.
type MonitorRedrivenDelivery struct {
	ID             string `json:"id"`
	SignalID       string `json:"signal_id"`
	Sequence       int    `json:"sequence"`
	Event          string `json:"event"`
	PreviousStatus string `json:"previous_status"`
	FailureClass   string `json:"failure_class"`
}

// MonitorRedriveResult is what a re-drive changed.
type MonitorRedriveResult struct {
	RedriveID   string                    `json:"redrive_id"`
	Scope       string                    `json:"scope"`
	MonitorID   string                    `json:"monitor_id"`
	SignalID    string                    `json:"signal_id,omitempty"`
	Requeued    int                       `json:"requeued"`
	Skipped     MonitorRedriveSkipped     `json:"skipped"`
	Limit       int                       `json:"limit"`
	Truncated   bool                      `json:"truncated"`
	Deliveries  []MonitorRedrivenDelivery `json:"deliveries"`
	RequestedAt time.Time                 `json:"requested_at"`
	RequestedBy string                    `json:"requested_by"`
}

// MonitorRedriveSkipped counts rows not re-queued: Superseded (a later event
// of the signal was delivered: re-sending would be stale) and InFlight (a
// later event of the signal is being posted now; retry shortly).
type MonitorRedriveSkipped struct {
	Superseded int `json:"superseded"`
	InFlight   int `json:"in_flight"`
}

// MonitorDeliveryClassCounts counts deliveries by failure class ("none":
// no failed attempt yet). Capped: the read stopped at the cap.
type MonitorDeliveryClassCounts struct {
	None          int  `json:"none"`
	Transient     int  `json:"transient"`
	Configuration int  `json:"configuration"`
	Rejected      int  `json:"rejected"`
	Capped        bool `json:"capped"`
}

// MonitorStoreTx is the authoring side of the store inside a transaction.
type MonitorStoreTx interface {
	LockTenant(ctx context.Context, tenantID string) error
	CountLive(ctx context.Context, tenantID string) (int, error)
	NameTaken(ctx context.Context, tenantID, name, exceptID string) (bool, error)
	InsertMonitor(ctx context.Context, m monitor.Monitor, s monitor.State) error
	GetForUpdate(ctx context.Context, tenantID, monitorID string) (monitor.Monitor, monitor.State, error)
	UpdateMonitor(ctx context.Context, m monitor.Monitor) error
	UpdateState(ctx context.Context, s monitor.State) error
	ResetStreaks(ctx context.Context, tenantID, monitorID string) error
	OpenSignalsForUpdate(ctx context.Context, tenantID, monitorID string) ([]monitor.Signal, error)
	ResolveSignals(ctx context.Context, signals []monitor.Signal) error
	InsertDeliveries(ctx context.Context, deliveries []monitor.Delivery) error
	// EnsureDecisionCursor creates the tenant's decision-count cursor if it
	// has none: the keyset backfill counts decisions created in
	// [coverageStart, feedFrom), the commit-visibility feed those created
	// at or after feedFrom.
	EnsureDecisionCursor(ctx context.Context, tenantID string, coverageStart, feedFrom, now time.Time) error

	// Replay jobs (under a per-tenant lock taken by LockReplayTenant).
	LockReplayTenant(ctx context.Context, tenantID string) error
	ReplayJobByKey(ctx context.Context, tenantID, requestedBy, key string) (*monitor.ReplayJob, error)
	CountActiveReplays(ctx context.Context, tenantID string) (int, error)
	InsertReplayJob(ctx context.Context, job monitor.ReplayJob) error
}

// MonitorStore persists monitors, their evaluation state, signals and the
// case delivery outbox.
type MonitorStore interface {
	InTx(tx pgx.Tx) MonitorStoreTx

	Get(ctx context.Context, tenantID, monitorID string) (MonitorWithState, error)
	List(ctx context.Context, tenantID string, includeArchived bool, page MonitorPage) ([]MonitorWithState, string, error)
	ListEvaluations(ctx context.Context, tenantID, monitorID string, page MonitorPage) ([]monitor.Evaluation, string, error)
	ListSignals(ctx context.Context, tenantID string, filter MonitorSignalFilter, page MonitorPage) ([]monitor.Signal, string, error)
	GetSignal(ctx context.Context, tenantID, signalID string) (monitor.Signal, error)
	ListObservations(ctx context.Context, tenantID, signalID string, limit int) ([]monitor.Observation, error)
	ListDeliveries(ctx context.Context, tenantID, signalID string, limit int) ([]monitor.Delivery, error)
	// OpenSignalCounts counts open signals per monitor and kind for the
	// given monitors (one bounded, indexed read).
	OpenSignalCounts(ctx context.Context, tenantID string, monitorIDs []string) (map[string]MonitorOpenCounts, error)
	// OpenSignalSummary counts the tenant's open signals per kind, each
	// count reading at most cap+1 index entries (navigation badge).
	OpenSignalSummary(ctx context.Context, tenantID string, cap int) (MonitorOpenSummary, error)
	// SignalAsOf reconstructs a signal as of a time (observations whose
	// window ended by asOf, at most limit, newest first).
	SignalAsOf(ctx context.Context, tenantID, signalID string, asOf time.Time, limit int) (MonitorSignalAsOf, error)

	// Replay jobs.
	GetReplayJob(ctx context.Context, tenantID, jobID string) (monitor.ReplayJob, error)
	ListReplayJobs(ctx context.Context, tenantID, monitorID string, page MonitorPage) ([]monitor.ReplayJob, string, error)
	ListReplayWindows(ctx context.Context, tenantID, jobID string, page MonitorPage) ([]monitor.ReplayWindow, string, error)
	ListReplayEvents(ctx context.Context, tenantID, jobID string, page MonitorPage) ([]monitor.ReplayEvent, string, error)
	// CancelReplayJob cancels a queued job at once and asks a running one
	// to stop at its next checkpoint (a queued job expires at expiresAt). It
	// returns the job after the change.
	CancelReplayJob(ctx context.Context, tenantID, jobID string, at, expiresAt time.Time) (monitor.ReplayJob, error)
	ClaimReplayJob(ctx context.Context, tenantID, jobID string, now time.Time, lease time.Duration, maxRunningPerTenant int) (MonitorReplayClaim, error)
	// CheckpointReplayJob persists progress; it returns whether cancellation
	// was requested. ErrMonitorLeaseLost-like errors mean another run owns
	// the job.
	CheckpointReplayJob(ctx context.Context, c MonitorReplayCheckpoint) (cancelRequested bool, err error)
	// ReleaseReplayJob returns a running job to the queue after a failed
	// attempt (River retries it).
	ReleaseReplayJob(ctx context.Context, tenantID, jobID, leaseToken, lastError string, at time.Time) error

	// Engine.
	ClaimDue(ctx context.Context, now time.Time, lease time.Duration, limit int, enqueue func(ctx context.Context, tx pgx.Tx, claims []MonitorClaim) error) ([]MonitorClaim, error)
	LoadLeased(ctx context.Context, claim MonitorClaim) (MonitorWithState, bool, error)
	Streaks(ctx context.Context, tenantID, monitorID string) (map[string]int, error)
	OpenSignals(ctx context.Context, tenantID, monitorID string) ([]monitor.Signal, error)
	BreachedWindows(ctx context.Context, tenantID, monitorID string, from, to time.Time) (map[string]map[int64]bool, error)
	CommitWindow(ctx context.Context, c MonitorWindowCommit) error
	EndRun(ctx context.Context, e MonitorRunEnd) error
	RaiseOperational(ctx context.Context, s monitor.Signal) error
	ResolveOperational(ctx context.Context, tenantID, monitorID, code string, at time.Time) error

	// Late data.
	Evaluation(ctx context.Context, tenantID, monitorID string, windowEnd time.Time) (monitor.Evaluation, bool, error)
	// WindowObservations returns a window's observations by group.
	WindowObservations(ctx context.Context, tenantID, monitorID string, windowStart time.Time) (map[string]monitor.Observation, error)
	// EvaluatedWindowEnds lists the ends of windows in (from, to] whose
	// evaluation outcome is evaluated, in order.
	EvaluatedWindowEnds(ctx context.Context, tenantID, monitorID string, from, to time.Time) ([]time.Time, error)
	DecisionChanges(ctx context.Context, tenantID string, afterSeq int64) (MonitorDecisionChanges, error)
	CommitRevision(ctx context.Context, c MonitorRevisionCommit) error

	// Decision counts.
	DecisionCountTenants(ctx context.Context, after string, limit int) ([]string, error)
	AggregateDecisionCounts(ctx context.Context, tenantID string, upper time.Time, batch int, now time.Time) (int, bool, error)

	// Case delivery outbox.
	ClaimDeliveries(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]monitor.Delivery, error)
	CompleteDelivery(ctx context.Context, d monitor.Delivery, r MonitorDeliveryResult) error
	// RedriveDeliveries re-queues deliveries that need attention in one
	// short transaction and records the audit row.
	RedriveDeliveries(ctx context.Context, req MonitorRedriveRequest) (MonitorRedriveResult, error)
	// ResolveCaseDeliveryFailed resolves the monitor's open
	// case_delivery_failed signal when none of its deliveries is failed (and
	// not superseded) or pending after a configuration failure. It reports
	// whether a signal was resolved.
	ResolveCaseDeliveryFailed(ctx context.Context, tenantID, monitorID string, at time.Time) (bool, error)

	// Retention.
	Prune(ctx context.Context, cutoffs MonitorRetention, batch int) (int, error)
}

// MonitorRetention holds the retention cut-offs.
type MonitorRetention struct {
	EvaluationsBefore    time.Time
	ObservationsBefore   time.Time
	DeliveriesBefore     time.Time
	DecisionCountsBefore time.Time
	// DecisionChangesBefore prunes the late-decision change log.
	DecisionChangesBefore time.Time
	// ReplayJobsExpiredAt prunes finished replay jobs whose expires_at is
	// before it (with their windows and events).
	ReplayJobsExpiredAt time.Time
}

// MonitorCaseIntakeResult is case-manager's answer to a signal delivery.
type MonitorCaseIntakeResult struct {
	CaseID string
}

// MonitorCaseIntakeError is a delivery failure. Class is one of
// monitor.DeliveryFailureTransient, DeliveryFailureConfiguration or
// DeliveryFailureRejected (empty is treated as transient); Status is the
// HTTP status when case-manager answered (0 otherwise).
type MonitorCaseIntakeError struct {
	Class   string
	Status  int
	Message string
}

func (e *MonitorCaseIntakeError) Error() string { return e.Message }

// MonitorCaseIntake delivers signal events to case-manager's monitor-signal
// intake (POST /internal/v1/monitor-signals).
type MonitorCaseIntake interface {
	DeliverMonitorSignal(ctx context.Context, tenantID string, payload []byte) (MonitorCaseIntakeResult, error)
}

// MonitorOpenSummary is the tenant's open-signal count per kind. A count
// above the cap is reported as the cap with Capped set.
type MonitorOpenSummary struct {
	OpenDetection   int  `json:"open_detection"`
	OpenOperational int  `json:"open_operational"`
	Capped          bool `json:"capped"`
	Cap             int  `json:"cap"`
}
