package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Replays and dry runs run asynchronously (README "Monitors", "Replay and
// dry run"). Submission validates the request, fixes the windows to evaluate
// and inserts a job row and a River job (monitor_replay) in one transaction.
// The runner evaluates windows in order and checkpoints its progress
// (windows, events and the simulator state) every CheckpointWindows windows,
// so a retried or taken-over run resumes where the last one stopped, and a
// cancellation is honoured at the next checkpoint.

// MonitorReplayConfig holds the replay job settings (MONITOR_REPLAY_*).
type MonitorReplayConfig struct {
	// MaxActivePerTenant bounds queued + running jobs per tenant; further
	// submissions are refused with 429 replay_limit.
	MaxActivePerTenant int
	// MaxRunningPerTenant bounds concurrently running jobs per tenant; other
	// jobs of the tenant wait (River snooze).
	MaxRunningPerTenant int
	// Retention keeps a finished job (status, windows, events) this long.
	Retention time.Duration
	// Lease is how long a run owns a job without checkpointing.
	Lease time.Duration
	// CheckpointWindows is the number of windows between checkpoints.
	CheckpointWindows int
	// MaxAttempts is River's attempt limit for a job; the last failed
	// attempt marks the job failed.
	MaxAttempts int
}

// DefaultMonitorReplayConfig returns the documented defaults.
func DefaultMonitorReplayConfig() MonitorReplayConfig {
	return MonitorReplayConfig{MaxActivePerTenant: 4, MaxRunningPerTenant: 1, Retention: 24 * time.Hour, Lease: 2 * time.Minute,
		CheckpointWindows: 24, MaxAttempts: 3}
}

// MonitorReplayEnqueuer inserts the River job for a replay job inside the
// submitting transaction (riverjobs implements it).
type MonitorReplayEnqueuer interface {
	EnqueueReplayTx(ctx context.Context, tx pgx.Tx, tenantID, jobID string) error
}

// MaxReplayIdempotencyKey is the longest accepted Idempotency-Key.
const MaxReplayIdempotencyKey = 128

// MonitorReplayCommand replays a spec over past windows ending in (From, To].
type MonitorReplayCommand struct {
	Spec *monitor.Spec `json:"spec,omitempty"`
	From time.Time     `json:"from"`
	To   time.Time     `json:"to"`
}

// MonitorReplayProgress is a job's progress.
type MonitorReplayProgress struct {
	WindowsTotal int `json:"windows_total"`
	WindowsDone  int `json:"windows_done"`
	EventsTotal  int `json:"events_total"`
}

// MonitorReplayError is a failed job's error.
type MonitorReplayError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// MonitorReplayJobView is the API representation of a replay job.
type MonitorReplayJobView struct {
	ID              string                 `json:"id"`
	TenantID        string                 `json:"tenant_id"`
	Kind            string                 `json:"kind"`
	MonitorID       *string                `json:"monitor_id"`
	MonitorVersion  *int64                 `json:"monitor_version"`
	ProposedSpec    bool                   `json:"proposed_spec"`
	Status          string                 `json:"status"`
	RequestedBy     string                 `json:"requested_by"`
	Spec            monitor.Spec           `json:"spec"`
	From            time.Time              `json:"from"`
	To              time.Time              `json:"to"`
	FirstWindowEnd  time.Time              `json:"first_window_end"`
	LastWindowEnd   time.Time              `json:"last_window_end"`
	Progress        MonitorReplayProgress  `json:"progress"`
	Result          *monitor.ReplaySummary `json:"result"`
	Error           *MonitorReplayError    `json:"error"`
	CancelRequested bool                   `json:"cancel_requested"`
	Attempts        int                    `json:"attempts"`
	CreatedAt       time.Time              `json:"created_at"`
	StartedAt       *time.Time             `json:"started_at"`
	UpdatedAt       time.Time              `json:"updated_at"`
	FinishedAt      *time.Time             `json:"finished_at"`
	ExpiresAt       time.Time              `json:"expires_at"`
	Links           map[string]string      `json:"links"`
}

func replayJobView(j monitor.ReplayJob) MonitorReplayJobView {
	base := "/v1/tenants/" + j.TenantID + "/monitor-replays/" + j.ID
	v := MonitorReplayJobView{ID: j.ID, TenantID: j.TenantID, Kind: j.Kind, MonitorID: j.MonitorID, MonitorVersion: j.MonitorVersion,
		ProposedSpec: j.ProposedSpec, Status: j.Status, RequestedBy: j.RequestedBy, Spec: j.Spec, From: j.From, To: j.To,
		FirstWindowEnd: j.FirstWindowEnd, LastWindowEnd: j.LastWindowEnd,
		Progress: MonitorReplayProgress{WindowsTotal: j.WindowsTotal, WindowsDone: j.WindowsDone, EventsTotal: j.EventsTotal},
		Result:   j.Result, CancelRequested: j.CancelRequested, Attempts: j.Attempts, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt,
		UpdatedAt: j.UpdatedAt, FinishedAt: j.FinishedAt, ExpiresAt: j.ExpiresAt,
		Links: map[string]string{"self": base, "events": base + "/events", "windows": base + "/windows", "cancel": base + "/cancel"}}
	if j.ErrorCode != "" {
		v.Error = &MonitorReplayError{Code: j.ErrorCode, Message: j.ErrorMessage}
	}
	return v
}

// replayNeedsWrite: dry runs and replays of a proposed spec evaluate an
// unsaved definition and need monitors:write; replaying a saved monitor's
// own spec needs monitors:read. Reading or cancelling a job needs the
// capability its submission needed.
func replayNeedsWrite(kind string, proposed bool) bool {
	return kind == monitor.ReplayKindDryRun || proposed
}

func (s MonitorService) replayConfig() MonitorReplayConfig {
	c := s.ReplayConfig
	d := DefaultMonitorReplayConfig()
	if c.MaxActivePerTenant <= 0 {
		c.MaxActivePerTenant = d.MaxActivePerTenant
	}
	if c.Retention <= 0 {
		c.Retention = d.Retention
	}
	return c
}

func validateIdempotencyKey(key string) error {
	if key == "" {
		return nil
	}
	if len(key) > MaxReplayIdempotencyKey {
		return monitor.InvalidField("Idempotency-Key", monitor.FieldTooLarge, "Idempotency-Key must be at most %d bytes", MaxReplayIdempotencyKey)
	}
	for _, r := range key {
		if r < 0x21 || r > 0x7e {
			return monitor.InvalidField("Idempotency-Key", monitor.FieldInvalid, "Idempotency-Key must be printable ASCII without spaces")
		}
	}
	return nil
}

// SubmitDryRun queues a dry run of an unsaved spec. created is false when
// the idempotency key matched an earlier identical submission.
func (s MonitorService) SubmitDryRun(ctx context.Context, tenantID string, cmd MonitorReplayCommand, idempotencyKey string) (MonitorReplayJobView, bool, error) {
	p, err := s.human(ctx, tenantID, true)
	if err != nil {
		return MonitorReplayJobView{}, false, err
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return MonitorReplayJobView{}, false, err
	}
	if cmd.Spec == nil {
		return MonitorReplayJobView{}, false, monitor.InvalidField("spec", monitor.FieldRequired, "spec is required")
	}
	spec := *cmd.Spec
	// An unsaved spec takes the create default (all_activity).
	if err := s.prepareSpec(ctx, tenantID, &spec, monitor.PopulationAllActivity); err != nil {
		return MonitorReplayJobView{}, false, monitor.WithPathPrefix(err, "spec")
	}
	m := monitor.Monitor{TenantID: tenantID, Name: "dry_run", Severity: "medium", Spec: spec}
	job := monitor.ReplayJob{Kind: monitor.ReplayKindDryRun, ProposedSpec: true}
	return s.submitReplay(ctx, p, m, job, cmd, idempotencyKey)
}

// SubmitReplay queues a replay of a saved monitor's spec (or, with spec set,
// a proposed change to it). Windows the stored history records as breached
// are excluded from change-point baselines, as the engine does.
func (s MonitorService) SubmitReplay(ctx context.Context, tenantID, monitorID string, cmd MonitorReplayCommand,
	idempotencyKey string) (MonitorReplayJobView, bool, error) {
	p, err := s.human(ctx, tenantID, cmd.Spec != nil)
	if err != nil {
		return MonitorReplayJobView{}, false, err
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return MonitorReplayJobView{}, false, err
	}
	if err := requireMonitorUUID(monitorID, "monitor id"); err != nil {
		return MonitorReplayJobView{}, false, err
	}
	w, err := s.Store.Get(ctx, tenantID, monitorID)
	if err != nil {
		return MonitorReplayJobView{}, false, err
	}
	m := w.Monitor
	if cmd.Spec != nil {
		spec := *cmd.Spec
		// A proposed change previews what an update would save, so an
		// omitted population keeps the saved monitor's (as Update does).
		population := monitor.PopulationAllActivity
		if m.Spec.Source.Type == monitor.SourceRollup {
			population = m.Spec.Population()
		}
		if err := s.prepareSpec(ctx, tenantID, &spec, population); err != nil {
			return MonitorReplayJobView{}, false, monitor.WithPathPrefix(err, "spec")
		}
		m.Spec = spec
	}
	id, version := m.ID, m.Version
	job := monitor.ReplayJob{Kind: monitor.ReplayKindReplay, MonitorID: &id, MonitorVersion: &version, ProposedSpec: cmd.Spec != nil}
	return s.submitReplay(ctx, p, m, job, cmd, idempotencyKey)
}

// replayWindows fixes the window ends a replay evaluates and checks the
// size limits.
func replayWindows(spec monitor.Spec, from, to, now time.Time) (time.Time, time.Time, int, error) {
	step := spec.Window.Step()
	if from.IsZero() {
		return time.Time{}, time.Time{}, 0, monitor.InvalidField("from", monitor.FieldRequired, "from is required")
	}
	if to.IsZero() {
		return time.Time{}, time.Time{}, 0, monitor.InvalidField("to", monitor.FieldRequired, "to is required")
	}
	if !to.After(from) {
		return time.Time{}, time.Time{}, 0, monitor.InvalidField("to", monitor.FieldInvalid, "to must be after from")
	}
	first := spec.Window.AlignEnd(from.UTC()).Add(step)
	last := spec.Window.AlignEnd(to.UTC())
	if latest := spec.Window.AlignEnd(now.Add(-spec.Window.Settle())); last.After(latest) {
		last = latest
	}
	if last.Before(first) {
		return time.Time{}, time.Time{}, 0, monitor.InvalidField("to", monitor.FieldInvalid, "no complete window ends in (from, to]")
	}
	windows := int(last.Sub(first)/step) + 1
	if windows > MaxReplayWindows {
		return time.Time{}, time.Time{}, 0, monitor.InvalidField("from", monitor.FieldOutOfRange,
			"a replay may cover at most %d windows (this one covers %d); shorten the range", MaxReplayWindows, windows)
	}
	if windows*spec.MaxGroups > MaxReplaySeriesWindows {
		return time.Time{}, time.Time{}, 0, monitor.InvalidField("from", monitor.FieldOutOfRange,
			"windows × max_groups must be at most %d (is %d); shorten the range or lower max_groups", MaxReplaySeriesWindows, windows*spec.MaxGroups)
	}
	return first, last, windows, nil
}

func replayRequestHash(kind, monitorID string, proposed bool, spec monitor.Spec, from, to time.Time) (string, error) {
	raw, err := json.Marshal(struct {
		Kind      string       `json:"kind"`
		MonitorID string       `json:"monitor_id"`
		Proposed  bool         `json:"proposed"`
		Spec      monitor.Spec `json:"spec"`
		From      string       `json:"from"`
		To        string       `json:"to"`
	}{kind, monitorID, proposed, spec, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s MonitorService) submitReplay(ctx context.Context, p auth.Principal, m monitor.Monitor, job monitor.ReplayJob, cmd MonitorReplayCommand,
	idempotencyKey string) (MonitorReplayJobView, bool, error) {
	if s.Replays == nil {
		return MonitorReplayJobView{}, false, errors.New("monitor replay enqueuer is not configured")
	}
	now := s.Clock.Now().UTC()
	first, last, windows, err := replayWindows(m.Spec, cmd.From, cmd.To, now)
	if err != nil {
		return MonitorReplayJobView{}, false, err
	}
	monitorID := ""
	if job.MonitorID != nil {
		monitorID = *job.MonitorID
	}
	hash, err := replayRequestHash(job.Kind, monitorID, job.ProposedSpec, m.Spec, cmd.From, cmd.To)
	if err != nil {
		return MonitorReplayJobView{}, false, err
	}
	cfg := s.replayConfig()
	job.TenantID, job.ID, job.Status, job.RequestedBy, job.RequestHash = m.TenantID, s.IDs.New().String(), monitor.ReplayQueued, p.Subject, hash
	job.Spec, job.From, job.To, job.FirstWindowEnd, job.LastWindowEnd, job.WindowsTotal = m.Spec, cmd.From.UTC(), cmd.To.UTC(), first, last, windows
	job.CreatedAt, job.UpdatedAt = now, now
	// A queued job that never runs still expires (and is then pruned only
	// once finished; see monitor_retention).
	job.ExpiresAt = now.Add(cfg.Retention)
	if idempotencyKey != "" {
		key := idempotencyKey
		job.IdempotencyKey = &key
	}
	out := job
	created := true
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if err := tx.LockReplayTenant(ctx, m.TenantID); err != nil {
			return err
		}
		if idempotencyKey != "" {
			existing, err := tx.ReplayJobByKey(ctx, m.TenantID, p.Subject, idempotencyKey)
			if err != nil {
				return err
			}
			if existing != nil {
				if existing.RequestHash != hash {
					s.Metrics.replaySubmitted(replaySubmissionIdempotencyConflict)
					return monitor.Conflict("idempotency_conflict", "Idempotency-Key was already used for a different replay request")
				}
				out, created = *existing, false
				return nil
			}
		}
		active, err := tx.CountActiveReplays(ctx, m.TenantID)
		if err != nil {
			return err
		}
		if active >= cfg.MaxActivePerTenant {
			s.Metrics.replaySubmitted(replaySubmissionLimitRejected)
			return monitor.Conflict("replay_limit", "a tenant may have at most %d queued or running replays; wait for one to finish or cancel one",
				cfg.MaxActivePerTenant)
		}
		if err := tx.InsertReplayJob(ctx, job); err != nil {
			return err
		}
		return s.Replays.EnqueueReplayTx(ctx, store.RawTx(), m.TenantID, job.ID)
	})
	if err != nil {
		return MonitorReplayJobView{}, false, err
	}
	if created {
		s.Metrics.replaySubmitted(replaySubmissionQueued)
	} else {
		s.Metrics.replaySubmitted(replaySubmissionIdempotentRepeat)
	}
	return replayJobView(out), created, nil
}

// replayJobFor loads a job and checks the caller may see it.
func (s MonitorService) replayJobFor(ctx context.Context, tenantID, jobID string) (monitor.ReplayJob, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return monitor.ReplayJob{}, err
	}
	if err := requireMonitorUUID(jobID, "replay job id"); err != nil {
		return monitor.ReplayJob{}, err
	}
	j, err := s.Store.GetReplayJob(ctx, tenantID, jobID)
	if err != nil {
		return monitor.ReplayJob{}, err
	}
	if replayNeedsWrite(j.Kind, j.ProposedSpec) {
		if _, err := s.human(ctx, tenantID, true); err != nil {
			return monitor.ReplayJob{}, err
		}
	}
	return j, nil
}

// GetReplayJob returns a job's status, progress and result.
func (s MonitorService) GetReplayJob(ctx context.Context, tenantID, jobID string) (MonitorReplayJobView, error) {
	j, err := s.replayJobFor(ctx, tenantID, jobID)
	if err != nil {
		return MonitorReplayJobView{}, err
	}
	return replayJobView(j), nil
}

// ListReplayJobs lists the tenant's jobs newest first (optionally one
// monitor's). Jobs the caller may not read (dry runs and proposed-spec
// replays without monitors:write) are left out.
func (s MonitorService) ListReplayJobs(ctx context.Context, tenantID, monitorID string, page ports.MonitorPage) ([]MonitorReplayJobView, string, error) {
	p, err := s.human(ctx, tenantID, false)
	if err != nil {
		return nil, "", err
	}
	if monitorID != "" {
		if err := requireMonitorUUIDField(monitorID, "monitor_id"); err != nil {
			return nil, "", err
		}
	}
	canWrite := p.Can(pick(s.WriteCapability, CapabilityMonitorsWrite))
	items, next, err := s.Store.ListReplayJobs(ctx, tenantID, monitorID, page)
	if err != nil {
		return nil, "", err
	}
	out := make([]MonitorReplayJobView, 0, len(items))
	for _, j := range items {
		if replayNeedsWrite(j.Kind, j.ProposedSpec) && !canWrite {
			continue
		}
		out = append(out, replayJobView(j))
	}
	return out, next, nil
}

// ListReplayWindows pages a job's evaluated windows.
func (s MonitorService) ListReplayWindows(ctx context.Context, tenantID, jobID string, page ports.MonitorPage) ([]monitor.ReplayWindow, string, error) {
	if _, err := s.replayJobFor(ctx, tenantID, jobID); err != nil {
		return nil, "", err
	}
	return s.Store.ListReplayWindows(ctx, tenantID, jobID, page)
}

// ListReplayEvents pages a job's signal events.
func (s MonitorService) ListReplayEvents(ctx context.Context, tenantID, jobID string, page ports.MonitorPage) ([]monitor.ReplayEvent, string, error) {
	if _, err := s.replayJobFor(ctx, tenantID, jobID); err != nil {
		return nil, "", err
	}
	return s.Store.ListReplayEvents(ctx, tenantID, jobID, page)
}

// CancelReplayJob cancels a queued job at once and asks a running job to
// stop at its next checkpoint (status stays running with cancel_requested
// until then). Cancelling a finished job returns it unchanged.
func (s MonitorService) CancelReplayJob(ctx context.Context, tenantID, jobID string) (MonitorReplayJobView, error) {
	if _, err := s.replayJobFor(ctx, tenantID, jobID); err != nil {
		return MonitorReplayJobView{}, err
	}
	now := s.Clock.Now().UTC()
	j, err := s.Store.CancelReplayJob(ctx, tenantID, jobID, now, now.Add(s.replayConfig().Retention))
	if err != nil {
		return MonitorReplayJobView{}, err
	}
	s.Metrics.replayCancelled()
	return replayJobView(j), nil
}

// --- runner ----------------------------------------------------------------------

// MonitorReplayRunner runs replay jobs (River job monitor_replay).
type MonitorReplayRunner struct {
	Store     ports.MonitorStore
	Evaluator MonitorWindowEvaluator
	Clock     ports.Clock
	Config    MonitorReplayConfig
	Logger    *slog.Logger
}

func (r MonitorReplayRunner) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// replaySimState is the simulator state saved at a checkpoint.
type replaySimState struct {
	Streaks map[string]int `json:"streaks"`
	Open    map[string]struct {
		NormalStreak           int        `json:"normal_streak"`
		LastDeliveredWindowEnd *time.Time `json:"last_delivered_window_end"`
	} `json:"open"`
	// Simulated breached window starts (Unix ns) per group, kept for the
	// change-point baseline span only.
	Simulated       map[string][]int64 `json:"simulated"`
	SignalsOpened   int                `json:"signals_opened"`
	SignalsUpdated  int                `json:"signals_updated"`
	SignalsResolved int                `json:"signals_resolved"`
	EventsTruncated bool               `json:"events_truncated"`
	// WindowsPopulationUnavailable: windows skipped so far because the
	// all-activity totals were incomplete.
	WindowsPopulationUnavailable int `json:"windows_population_unavailable"`
}

// replaySim evaluates windows in memory as the engine would.
type replaySim struct {
	spec      monitor.Spec
	m         monitor.Monitor
	def       *monitor.RollupDefinition
	coverage  *monitor.DecisionCoverage
	stored    map[string]map[int64]bool
	streaks   map[string]int
	open      map[string]*monitor.OpenSignal
	simulated map[string]map[int64]bool
	summary   monitor.ReplaySummary
	events    int
}

func (sim *replaySim) restore(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	var st replaySimState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("decode replay checkpoint: %w", err)
	}
	for g, n := range st.Streaks {
		sim.streaks[g] = n
	}
	for g, o := range st.Open {
		sim.open[g] = &monitor.OpenSignal{NormalStreak: o.NormalStreak, LastDeliveredWindowEnd: o.LastDeliveredWindowEnd}
	}
	for g, starts := range st.Simulated {
		sim.simulated[g] = map[int64]bool{}
		for _, k := range starts {
			sim.simulated[g][k] = true
		}
	}
	sim.summary.SignalsOpened, sim.summary.SignalsUpdated, sim.summary.SignalsResolved = st.SignalsOpened, st.SignalsUpdated, st.SignalsResolved
	sim.summary.EventsTruncated = st.EventsTruncated
	sim.summary.WindowsPopulationUnavailable = st.WindowsPopulationUnavailable
	return nil
}

// checkpoint serialises the state; simulated breaches older than keepFrom
// (outside every later window's change-point baseline) are dropped.
func (sim *replaySim) checkpoint(keepFrom time.Time) ([]byte, error) {
	st := replaySimState{Streaks: sim.streaks, Open: map[string]struct {
		NormalStreak           int        `json:"normal_streak"`
		LastDeliveredWindowEnd *time.Time `json:"last_delivered_window_end"`
	}{}, Simulated: map[string][]int64{}, SignalsOpened: sim.summary.SignalsOpened, SignalsUpdated: sim.summary.SignalsUpdated,
		SignalsResolved: sim.summary.SignalsResolved, EventsTruncated: sim.summary.EventsTruncated,
		WindowsPopulationUnavailable: sim.summary.WindowsPopulationUnavailable}
	for g, o := range sim.open {
		st.Open[g] = struct {
			NormalStreak           int        `json:"normal_streak"`
			LastDeliveredWindowEnd *time.Time `json:"last_delivered_window_end"`
		}{o.NormalStreak, o.LastDeliveredWindowEnd}
	}
	limit := keepFrom.UnixNano()
	for g, set := range sim.simulated {
		for k := range set {
			if sim.spec.ChangePoint != nil && k >= limit {
				st.Simulated[g] = append(st.Simulated[g], k)
			}
		}
	}
	return json.Marshal(st)
}

func (sim *replaySim) breached(group string, start time.Time) bool {
	k := start.UnixNano()
	return sim.simulated[group][k] || sim.stored[group][k]
}

// step evaluates one window and returns its summary and events (seq numbers
// continue from the events produced so far; events past MaxReplayEvents are
// counted as truncated, not kept).
func (sim *replaySim) step(ctx context.Context, ev MonitorWindowEvaluator, end, now time.Time) (monitor.ReplayWindow, []monitor.ReplayEvent, error) {
	spec := sim.spec
	window := spec.Bounds(end)
	bounds := MonitorSourceBounds{Coverage: sim.coverage}
	if spec.Source.Type == monitor.SourceRollup {
		bounds = MonitorRollupBounds(sim.def)
	}
	report, err := ev.Evaluate(ctx, sim.m.TenantID, spec, window, now, sim.breached, bounds)
	if err != nil {
		return monitor.ReplayWindow{}, nil, err
	}
	rw := monitor.ReplayWindow{WindowStart: window.Start, WindowEnd: window.End, Outcome: monitor.OutcomeEvaluated,
		GroupsEvaluated: report.GroupsEvaluated, GroupsTruncated: report.Truncated}
	var events []monitor.ReplayEvent
	switch {
	case report.Unavailable == MonitorUnavailableRetention:
		rw.Outcome = monitor.OutcomeSkippedRetention
	case report.Unavailable == MonitorUnavailablePopulation:
		rw.Outcome = monitor.OutcomeSkippedPopulation
		sim.summary.WindowsPopulationUnavailable++
	case report.Unavailable != "":
		rw.Outcome = report.Unavailable
	default:
		suppressed := spec.Suppressed(window)
		if suppressed {
			rw.Outcome = monitor.OutcomeSuppressed
		}
		tr := monitorTransitions{spec: spec, m: sim.m, def: sim.def, window: window, now: now, ids: replayIDs{}}
		for _, ser := range report.Series {
			r := ser.Result
			if r.Breached {
				rw.GroupsBreached++
			}
			if suppressed {
				continue
			}
			if r.Breached {
				if sim.simulated[ser.Group] == nil {
					sim.simulated[ser.Group] = map[int64]bool{}
				}
				sim.simulated[ser.Group][window.Start.UnixNano()] = true
			}
			st := spec.Advance(r, sim.streaks[ser.Group], sim.open[ser.Group], end)
			if st.Streak > 0 {
				sim.streaks[ser.Group] = st.Streak
			} else {
				delete(sim.streaks, ser.Group)
			}
			e := end
			switch st.Action {
			case monitor.ActionOpen:
				sim.open[ser.Group] = &monitor.OpenSignal{LastDeliveredWindowEnd: &e}
				sim.summary.SignalsOpened++
			case monitor.ActionUpdate:
				o := sim.open[ser.Group]
				o.NormalStreak = 0
				if st.Deliver {
					o.LastDeliveredWindowEnd = &e
				}
				sim.summary.SignalsUpdated++
			case monitor.ActionNormal:
				sim.open[ser.Group].NormalStreak = st.NormalStreak
			case monitor.ActionResolve:
				delete(sim.open, ser.Group)
				sim.summary.SignalsResolved++
			}
			if st.Action == monitor.ActionNone || st.Action == monitor.ActionNormal {
				continue
			}
			if sim.events >= MaxReplayEvents {
				sim.summary.EventsTruncated = true
				continue
			}
			sim.events++
			evd := tr.evidence(ser.Group, r)
			events = append(events, monitor.ReplayEvent{Seq: sim.events, WindowStart: window.Start, WindowEnd: window.End, GroupKey: ser.Group,
				Action: st.Action, CaseDelivery: st.Deliver && spec.Case != nil, Observed: r.Value, Expected: r.Expected,
				Statistic: r.Statistic, Threshold: r.Threshold, Summary: evd.Summary})
		}
	}
	return rw, events, nil
}

// finalSummary is the job result after the last window.
func (sim *replaySim) finalSummary() monitor.ReplaySummary {
	res := sim.summary
	res.OpenAtEnd = sortedGroups(sim.open)
	res.Notes = append([]string(nil), sim.summary.Notes...)
	if n := res.WindowsPopulationUnavailable; n > 0 {
		from := "its all-activity marker"
		if sim.def != nil && sim.def.AllActivityFrom != nil {
			from = sim.def.AllActivityFrom.UTC().Format(time.RFC3339)
		}
		res.Notes = append(res.Notes, fmt.Sprintf("%d window(s) were not evaluated (skipped_population_unavailable): population all_activity "+
			"is complete only for buckets from %s for this rollup definition. Rebuilding the definition in ingestion completes its history; "+
			"population baseline_eligible reads those windows.", n, from))
	}
	return res
}

// replayIDs satisfies the transitions' ID generator; replay stores no
// signals.
type replayIDs struct{}

func (replayIDs) New() uuid.UUID { return uuid.Nil }

// Run executes (or resumes) a job. A non-nil snoozeUntil asks River to try
// again then (the tenant's running limit is reached, or an earlier run still
// holds the lease). attempt and maxAttempts are River's; the last failed
// attempt marks the job failed instead of returning the error.
func (r MonitorReplayRunner) Run(ctx context.Context, tenantID, jobID string, attempt, maxAttempts int) (snoozeUntil *time.Time, runErr error) {
	cfg := r.Config
	d := DefaultMonitorReplayConfig()
	if cfg.Lease <= 0 {
		cfg.Lease = d.Lease
	}
	if cfg.CheckpointWindows <= 0 {
		cfg.CheckpointWindows = d.CheckpointWindows
	}
	if cfg.MaxRunningPerTenant <= 0 {
		cfg.MaxRunningPerTenant = d.MaxRunningPerTenant
	}
	if cfg.Retention <= 0 {
		cfg.Retention = d.Retention
	}
	claim, err := r.Store.ClaimReplayJob(ctx, tenantID, jobID, r.Clock.Now().UTC(), cfg.Lease, cfg.MaxRunningPerTenant)
	if err != nil {
		var me *monitor.Error
		if errors.As(err, &me) && me.Code == "not_found" {
			return nil, nil // pruned
		}
		return nil, err
	}
	if !claim.Claimed {
		return claim.RetryAt, nil
	}
	job := claim.Job
	defer func() {
		if p := recover(); p != nil {
			runErr = fmt.Errorf("monitor replay panicked: %v", p)
		}
		if runErr == nil || errors.Is(runErr, storepostgres.ErrMonitorLeaseLost) {
			if runErr != nil {
				runErr = nil
			}
			return
		}
		now := r.Clock.Now().UTC()
		if attempt >= maxAttempts || ctx.Err() == nil && isPermanentReplayError(runErr) {
			_, err := r.Store.CheckpointReplayJob(context.WithoutCancel(ctx), ports.MonitorReplayCheckpoint{TenantID: tenantID, JobID: jobID,
				LeaseToken: job.LeaseToken, WindowsDone: job.WindowsDone, EventsTotal: job.EventsTotal, At: now, Finish: monitor.ReplayFailed,
				ErrorCode: "replay_failed", ErrorMessage: runErr.Error(), ExpiresAt: now.Add(cfg.Retention)})
			if err != nil && !errors.Is(err, storepostgres.ErrMonitorLeaseLost) {
				r.logger().Warn("mark monitor replay failed", "tenant_id", tenantID, "job_id", jobID, "error", err)
			}
			r.logger().Warn("monitor replay failed", "tenant_id", tenantID, "job_id", jobID, "error", runErr)
			runErr = nil
			return
		}
		if err := r.Store.ReleaseReplayJob(context.WithoutCancel(ctx), tenantID, jobID, job.LeaseToken, runErr.Error(), now); err != nil &&
			!errors.Is(err, storepostgres.ErrMonitorLeaseLost) {
			r.logger().Warn("release monitor replay", "tenant_id", tenantID, "job_id", jobID, "error", err)
		}
	}()
	return nil, r.run(ctx, &job, cfg)
}

func isPermanentReplayError(err error) bool {
	var me *monitor.Error
	return errors.As(err, &me)
}

func (r MonitorReplayRunner) finish(ctx context.Context, job *monitor.ReplayJob, status string, result *monitor.ReplaySummary,
	cfg MonitorReplayConfig, windows []monitor.ReplayWindow, events []monitor.ReplayEvent, windowsDone, eventsTotal int) error {
	now := r.Clock.Now().UTC()
	_, err := r.Store.CheckpointReplayJob(ctx, ports.MonitorReplayCheckpoint{TenantID: job.TenantID, JobID: job.ID, LeaseToken: job.LeaseToken,
		Windows: windows, Events: events, WindowsDone: windowsDone, EventsTotal: eventsTotal, At: now, Finish: status, Result: result,
		ExpiresAt: now.Add(cfg.Retention)})
	return err
}

func (r MonitorReplayRunner) run(ctx context.Context, job *monitor.ReplayJob, cfg MonitorReplayConfig) error {
	if job.CancelRequested {
		return r.finish(ctx, job, monitor.ReplayCancelled, nil, cfg, nil, nil, job.WindowsDone, job.EventsTotal)
	}
	spec := job.Spec
	m := monitor.Monitor{TenantID: job.TenantID, Name: "dry_run", Severity: "medium", Spec: spec}
	if job.MonitorID != nil {
		m.ID = *job.MonitorID
	}
	sim := &replaySim{spec: spec, m: m, streaks: map[string]int{}, open: map[string]*monitor.OpenSignal{}, simulated: map[string]map[int64]bool{},
		events: job.EventsTotal}
	sim.summary.Notes = []string{
		"Replay evaluates the windows as the engine would, but stores no signals and delivers nothing.",
		"Breached windows are excluded from change-point baselines as recorded history and as simulated by this replay.",
	}
	if err := sim.restore(job.Checkpoint); err != nil {
		return err
	}
	if spec.Source.Type == monitor.SourceDecisionCounts {
		cov, ok, err := r.Evaluator.Source.DecisionCoverage(ctx, job.TenantID)
		if err != nil {
			return err
		}
		if ok {
			sim.coverage = &cov
		} else {
			sim.summary.Notes = append(sim.summary.Notes,
				"Decision counts are not aggregated for this tenant yet (no decision_counts monitor exists); no window is evaluable.")
		}
	} else {
		d, ok, err := r.Evaluator.Source.RollupDefinition(ctx, job.TenantID, spec.Source.RollupDefinitionID)
		if err != nil {
			return err
		}
		if ok {
			sim.def = &d
		}
	}
	step := spec.Window.Step()
	baseline := time.Duration(0)
	if spec.ChangePoint != nil {
		baseline = time.Duration(spec.ChangePoint.BaselineWeeks) * monitor.Week
		if job.Kind == monitor.ReplayKindReplay && job.MonitorID != nil {
			firstStart := spec.Bounds(job.FirstWindowEnd).Start
			stored, err := r.Store.BreachedWindows(ctx, job.TenantID, *job.MonitorID, firstStart.Add(-baseline), firstStart)
			if err != nil {
				return err
			}
			sim.stored = stored
		}
	}
	windowsDone, eventsTotal := job.WindowsDone, job.EventsTotal
	var windows []monitor.ReplayWindow
	var events []monitor.ReplayEvent
	for i := windowsDone; i < job.WindowsTotal; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := job.FirstWindowEnd.Add(time.Duration(i) * step)
		rw, evs, err := sim.step(ctx, r.Evaluator, end, r.Clock.Now().UTC())
		if err != nil {
			return err
		}
		windows = append(windows, rw)
		events = append(events, evs...)
		done := i + 1
		if done == job.WindowsTotal {
			res := sim.finalSummary()
			return r.finish(ctx, job, monitor.ReplaySucceeded, &res, cfg, windows, events, done, eventsTotal+len(events))
		}
		if len(windows) < cfg.CheckpointWindows {
			continue
		}
		next := spec.Bounds(end.Add(step)).Start
		state, err := sim.checkpoint(next.Add(-baseline))
		if err != nil {
			return err
		}
		now := r.Clock.Now().UTC()
		cancel, err := r.Store.CheckpointReplayJob(ctx, ports.MonitorReplayCheckpoint{TenantID: job.TenantID, JobID: job.ID,
			LeaseToken: job.LeaseToken, Windows: windows, Events: events, WindowsDone: done, EventsTotal: eventsTotal + len(events),
			Checkpoint: state, LeaseUntil: now.Add(cfg.Lease), At: now})
		if err != nil {
			return err
		}
		windowsDone, eventsTotal = done, eventsTotal+len(events)
		job.WindowsDone, job.EventsTotal = windowsDone, eventsTotal
		windows, events = nil, nil
		if cancel {
			return r.finish(ctx, job, monitor.ReplayCancelled, nil, cfg, nil, nil, windowsDone, eventsTotal)
		}
	}
	// WindowsDone already equals WindowsTotal (a run after the final
	// checkpoint was lost): finish with the restored summary.
	res := sim.finalSummary()
	return r.finish(ctx, job, monitor.ReplaySucceeded, &res, cfg, nil, nil, windowsDone, eventsTotal)
}
