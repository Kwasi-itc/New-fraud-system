package monitor

import (
	"encoding/json"
	"time"
)

// Replay job kinds and states. A replay (saved monitor, with its spec or a
// proposed one) or dry run (unsaved spec) runs asynchronously; the job keeps
// its progress, windows and events until ExpiresAt.
const (
	ReplayKindReplay = "replay"
	ReplayKindDryRun = "dry_run"

	ReplayQueued    = "queued"
	ReplayRunning   = "running"
	ReplaySucceeded = "succeeded"
	ReplayFailed    = "failed"
	ReplayCancelled = "cancelled"
)

// ReplayTerminal reports whether a job state is final.
func ReplayTerminal(status string) bool {
	return status == ReplaySucceeded || status == ReplayFailed || status == ReplayCancelled
}

// ReplayJob is a stored replay or dry-run job.
type ReplayJob struct {
	TenantID        string
	ID              string
	Kind            string
	MonitorID       *string
	MonitorVersion  *int64
	ProposedSpec    bool
	Status          string
	RequestedBy     string
	IdempotencyKey  *string
	RequestHash     string
	Spec            Spec
	From            time.Time
	To              time.Time
	FirstWindowEnd  time.Time
	LastWindowEnd   time.Time
	WindowsTotal    int
	WindowsDone     int
	EventsTotal     int
	Checkpoint      json.RawMessage
	Result          *ReplaySummary
	ErrorCode       string
	ErrorMessage    string
	CancelRequested bool
	LeaseToken      string
	LeaseUntil      *time.Time
	Attempts        int
	CreatedAt       time.Time
	StartedAt       *time.Time
	UpdatedAt       time.Time
	FinishedAt      *time.Time
	ExpiresAt       time.Time
}

// ReplaySummary is a finished job's result (windows and events are read
// separately, paginated).
type ReplaySummary struct {
	SignalsOpened   int      `json:"signals_opened"`
	SignalsUpdated  int      `json:"signals_updated"`
	SignalsResolved int      `json:"signals_resolved"`
	OpenAtEnd       []string `json:"open_at_end"`
	EventsTruncated bool     `json:"events_truncated"`
	// WindowsPopulationUnavailable counts windows recorded as
	// skipped_population_unavailable (all_activity before the definition's
	// all_activity_from).
	WindowsPopulationUnavailable int      `json:"windows_population_unavailable"`
	Notes                        []string `json:"notes"`
}

// ReplayWindow summarises one replayed window.
type ReplayWindow struct {
	WindowStart     time.Time `json:"window_start"`
	WindowEnd       time.Time `json:"window_end"`
	Outcome         string    `json:"outcome"`
	GroupsEvaluated int       `json:"groups_evaluated"`
	GroupsBreached  int       `json:"groups_breached"`
	GroupsTruncated bool      `json:"groups_truncated"`
}

// ReplayEvent is a signal transition the engine would have made.
type ReplayEvent struct {
	Seq         int       `json:"seq"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	GroupKey    string    `json:"group_key"`
	Action      string    `json:"action"`
	// CaseDelivery: the engine would have sent this event to case-manager.
	CaseDelivery bool     `json:"case_delivery"`
	Observed     *float64 `json:"observed"`
	Expected     *float64 `json:"expected"`
	Statistic    *float64 `json:"statistic"`
	Threshold    *float64 `json:"threshold"`
	Summary      string   `json:"summary"`
}
