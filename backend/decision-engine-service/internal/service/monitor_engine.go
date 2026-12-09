package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// MonitorEvaluationEnqueuer inserts one evaluation job per claim inside the
// claiming transaction (riverjobs implements it with InsertManyTx).
type MonitorEvaluationEnqueuer interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, claims []ports.MonitorClaim) error
}

// MonitorEngineConfig holds the engine's settings (MONITOR_* variables).
type MonitorEngineConfig struct {
	ScheduleBatch    int
	Lease            time.Duration
	MaxWindowsPerRun int
	// Windows whose end is older than MaxCatchUp are skipped after downtime
	// (recorded as skipped_gap with a windows_skipped signal).
	MaxCatchUp time.Duration
	// A source that keeps a window unsettled for longer than SourceWaitAlert
	// raises a source_not_settled (or source_unavailable) signal.
	SourceWaitAlert time.Duration
	RecheckInterval time.Duration

	DecisionCountLag        time.Duration
	DecisionCountBatch      int
	DecisionCountMaxBatches int
	DecisionCountBackfill   time.Duration

	DeliveryBatch int
	DeliveryLease time.Duration
	// DeliveryMaxAttempts bounds consecutive transient failures
	// (MONITOR_DELIVERY_MAX_ATTEMPTS).
	DeliveryMaxAttempts int
	// DeliveryConfigRetryWindow bounds automatic retries after
	// configuration failures, from the first failure of the streak
	// (MONITOR_DELIVERY_CONFIG_RETRY_WINDOW).
	DeliveryConfigRetryWindow time.Duration

	EvaluationRetention    time.Duration
	ObservationRetention   time.Duration
	DeliveryRetention      time.Duration
	DecisionCountRetention time.Duration
	PruneBatch             int

	// LateGrace is the late-data horizon: evaluated windows ending within
	// LateGrace of now are revised when ingestion changes their rollup
	// buckets or late decisions are folded into them (MONITOR_LATE_GRACE).
	LateGrace time.Duration
	// RollupChangeMargin: rollup bucket changes are consumed once older than
	// this (database time), covering apply transactions that commit after
	// a later-starting one (MONITOR_ROLLUP_CHANGE_MARGIN).
	RollupChangeMargin time.Duration
	// MaxRevisionsPerRun bounds the windows one run re-reads, after its due
	// windows (MONITOR_MAX_REVISIONS_PER_RUN).
	MaxRevisionsPerRun int

	// Replay jobs (MONITOR_REPLAY_*).
	Replay MonitorReplayConfig
}

// DefaultMonitorEngineConfig returns the documented defaults.
func DefaultMonitorEngineConfig() MonitorEngineConfig {
	return MonitorEngineConfig{
		ScheduleBatch: 200, Lease: 10 * time.Minute, MaxWindowsPerRun: 12, MaxCatchUp: 24 * time.Hour,
		SourceWaitAlert: 30 * time.Minute, RecheckInterval: time.Minute,
		DecisionCountLag: 5 * time.Minute, DecisionCountBatch: 5000, DecisionCountMaxBatches: 20, DecisionCountBackfill: 14 * 24 * time.Hour,
		DeliveryBatch: 50, DeliveryLease: 2 * time.Minute, DeliveryMaxAttempts: 20, DeliveryConfigRetryWindow: DefaultMonitorDeliveryConfigRetryWindow,
		EvaluationRetention: 90 * 24 * time.Hour, ObservationRetention: 100 * 24 * time.Hour, DeliveryRetention: 30 * 24 * time.Hour,
		DecisionCountRetention: 100 * 24 * time.Hour, PruneBatch: 5000,
		LateGrace: 2 * time.Hour, RollupChangeMargin: time.Minute, MaxRevisionsPerRun: 4,
		Replay: DefaultMonitorReplayConfig(),
	}
}

// MonitorEngine runs scheduled monitor evaluation, decision-count
// aggregation, case delivery and retention.
type MonitorEngine struct {
	Store     ports.MonitorStore
	Evaluator MonitorWindowEvaluator
	IDs       ports.IDGenerator
	Clock     ports.Clock
	Intake    ports.MonitorCaseIntake
	Config    MonitorEngineConfig
	Logger    *slog.Logger
}

func (e MonitorEngine) logger() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}

// ScheduleDue leases due monitors and enqueues one evaluation job each, in
// one transaction (River periodic job monitor_schedule).
func (e MonitorEngine) ScheduleDue(ctx context.Context, enq MonitorEvaluationEnqueuer) (int, error) {
	if enq == nil {
		return 0, errors.New("monitor evaluation enqueuer is not configured")
	}
	claims, err := e.Store.ClaimDue(ctx, e.Clock.Now().UTC(), e.Config.Lease, e.Config.ScheduleBatch, enq.EnqueueTx)
	return len(claims), err
}

// RunMonitor evaluates a leased monitor's due windows in order (River job
// monitor_evaluate). Each window commits in its own transaction fenced by
// the lease; a failure ends the run with a back-off and never affects other
// monitors.
func (e MonitorEngine) RunMonitor(ctx context.Context, claim ports.MonitorClaim) (runErr error) {
	loaded, ok, err := e.Store.LoadLeased(ctx, claim)
	if err != nil {
		return err
	}
	if !ok {
		return nil // the lease was lost or the monitor disabled
	}
	run := monitorRun{engine: e, claim: claim, m: loaded.Monitor, state: loaded.State}
	end := ports.MonitorRunEnd{TenantID: claim.TenantID, MonitorID: claim.MonitorID, LeaseToken: claim.LeaseToken}
	defer func() {
		if p := recover(); p != nil {
			runErr = fmt.Errorf("monitor evaluation panicked: %v", p)
		}
		now := e.Clock.Now().UTC()
		end.At = now
		if runErr != nil {
			if errors.Is(runErr, storepostgres.ErrMonitorLeaseLost) {
				runErr = nil
				return
			}
			failures := loaded.State.ConsecutiveFailures + 1
			backoff := time.Duration(math.Min(float64(time.Hour), float64(time.Minute)*math.Pow(2, float64(min(failures-1, 6)))))
			end.Failed, end.LastError, end.NextDueAt = true, runErr.Error(), now.Add(backoff)
			if failures >= 3 {
				_ = e.Store.RaiseOperational(ctx, run.operational(monitor.SignalCodeEvaluationFailing, now, map[string]any{
					"consecutive_failures": failures, "last_error": runErr.Error()}))
			}
			e.logger().Warn("monitor evaluation failed", "tenant_id", claim.TenantID, "monitor_id", claim.MonitorID, "error", runErr)
		}
		if err := e.Store.EndRun(ctx, end); err != nil && !errors.Is(err, storepostgres.ErrMonitorLeaseLost) {
			e.logger().Warn("monitor run end failed", "tenant_id", claim.TenantID, "monitor_id", claim.MonitorID, "error", err)
		}
	}()
	next, waiting, err := run.evaluateDue(ctx)
	if err != nil {
		return err
	}
	// Late-data re-reads run after the due windows, at lower priority: a
	// run that hit its window bound skips them until it has caught up.
	if !next.After(e.Clock.Now().UTC()) && waiting == "" {
		end.NextDueAt, end.WaitingReason = next, waiting
		return nil
	}
	revise, err := run.reviseDue(ctx)
	if err != nil {
		return err
	}
	if !revise.IsZero() && revise.Before(next) {
		next = revise
	}
	end.NextDueAt, end.WaitingReason = next, waiting
	return nil
}

type monitorRun struct {
	engine  MonitorEngine
	claim   ports.MonitorClaim
	m       monitor.Monitor
	state   monitor.State
	def     *monitor.RollupDefinition
	streaks map[string]int
	open    map[string]monitor.Signal
}

func (r *monitorRun) operational(code string, now time.Time, detail map[string]any) monitor.Signal {
	raw, _ := json.Marshal(detail)
	return monitor.Signal{TenantID: r.m.TenantID, ID: r.engine.IDs.New().String(), MonitorID: r.m.ID, Kind: monitor.SignalKindOperational,
		Code: code, State: monitor.SignalStateOpen, Severity: r.m.Severity, SpecVersion: r.m.Version, Detail: raw, OpenedAt: now, UpdatedAt: now}
}

// evaluateDue evaluates windows until none is due, the source is not
// settled, or the per-run bound is reached. It returns when to run next and
// why the next window waits (” when it is simply not due yet).
func (r *monitorRun) evaluateDue(ctx context.Context) (time.Time, string, error) {
	e := r.engine
	spec := r.m.Spec
	step := spec.Window.Step()
	watermark := r.state.Watermark
	for windows := 0; windows < e.Config.MaxWindowsPerRun; windows++ {
		now := e.Clock.Now().UTC()
		end := watermark.Add(step)
		if due := end.Add(spec.Window.Settle()); now.Before(due) {
			return due, "", nil
		}
		if now.Sub(end) > e.Config.MaxCatchUp {
			newest := spec.Window.AlignEnd(now.Add(-spec.Window.Settle()))
			jumpTo := newest.Add(-step)
			if jumpTo.After(watermark) {
				if err := r.commitSkip(ctx, watermark, jumpTo, monitor.OutcomeSkippedGap, now); err != nil {
					return time.Time{}, "", err
				}
				_ = e.Store.RaiseOperational(ctx, r.operational(monitor.SignalCodeWindowsSkipped, now, map[string]any{
					"skipped_from": watermark, "skipped_to": jumpTo, "max_catch_up": e.Config.MaxCatchUp.String()}))
				watermark = jumpTo
				continue
			}
		}
		reason, err := r.sourceWait(ctx, end)
		if err != nil {
			return time.Time{}, "", err
		}
		if reason != "" {
			if r.state.WaitingSince != nil && r.state.WaitingReason == reason && now.Sub(*r.state.WaitingSince) >= e.Config.SourceWaitAlert {
				code := monitor.SignalCodeSourceNotSettled
				if reason == monitor.SignalCodeSourceUnavailable {
					code = monitor.SignalCodeSourceUnavailable
				}
				_ = e.Store.RaiseOperational(ctx, r.operational(code, now, map[string]any{"waiting_for_window_end": end, "reason": reason,
					"waiting_since": r.state.WaitingSince}))
			}
			return now.Add(e.Config.RecheckInterval), reason, nil
		}
		window := spec.Bounds(end)
		if err := r.evaluateWindow(ctx, window, now); err != nil {
			return time.Time{}, "", err
		}
		if windows == 0 {
			for _, code := range []string{monitor.SignalCodeSourceNotSettled, monitor.SignalCodeSourceUnavailable, monitor.SignalCodeEvaluationFailing} {
				_ = e.Store.ResolveOperational(ctx, r.m.TenantID, r.m.ID, code, now)
			}
		}
		watermark = end
	}
	// The per-run bound was reached: continue promptly.
	return e.Clock.Now().UTC(), "", nil
}

// sourceWait returns why the window ending at end cannot be evaluated yet
// (” when it can).
func (r *monitorRun) sourceWait(ctx context.Context, end time.Time) (string, error) {
	e := r.engine
	spec := r.m.Spec
	tenant := r.m.TenantID
	if spec.Source.Type == monitor.SourceDecisionCounts {
		cov, ok, err := e.Evaluator.Source.DecisionCoverage(ctx, tenant)
		if err != nil {
			return "", err
		}
		if !ok {
			return monitor.SignalCodeSourceUnavailable, nil
		}
		if cov.CompleteThrough.Before(end) {
			return "decision_counts_not_settled", nil
		}
		return "", nil
	}
	if r.def == nil {
		def, ok, err := e.Evaluator.Source.RollupDefinition(ctx, tenant, spec.Source.RollupDefinitionID)
		if err != nil {
			return "", err
		}
		if !ok {
			return monitor.SignalCodeSourceUnavailable, nil
		}
		r.def = &def
	}
	if r.def.Status != "ready" {
		return "source_not_ready", nil
	}
	pending, err := e.Evaluator.Source.RollupPendingBefore(ctx, tenant, spec.Source.RollupDefinitionID, end)
	if err != nil {
		return "", err
	}
	if pending {
		return "source_not_settled", nil
	}
	return "", nil
}

func (r *monitorRun) commitSkip(ctx context.Context, from, to time.Time, outcome string, now time.Time) error {
	err := r.engine.Store.CommitWindow(ctx, ports.MonitorWindowCommit{
		TenantID: r.m.TenantID, MonitorID: r.m.ID, LeaseToken: r.claim.LeaseToken, SpecVersion: r.m.Version,
		ExpectedWatermark: from, NewWatermark: to, LeaseUntil: now.Add(r.engine.Config.Lease),
		Evaluation: monitor.Evaluation{WindowStart: from, WindowEnd: to, SpecVersion: r.m.Version, Outcome: outcome, EvaluatedAt: now},
	})
	if err == nil {
		r.state.Watermark = to
	}
	return err
}

func (r *monitorRun) loadSeriesState(ctx context.Context) error {
	if r.streaks != nil {
		return nil
	}
	streaks, err := r.engine.Store.Streaks(ctx, r.m.TenantID, r.m.ID)
	if err != nil {
		return err
	}
	signals, err := r.engine.Store.OpenSignals(ctx, r.m.TenantID, r.m.ID)
	if err != nil {
		return err
	}
	r.streaks = streaks
	r.open = map[string]monitor.Signal{}
	for _, s := range signals {
		if s.Kind == monitor.SignalKindDetection {
			r.open[s.GroupKey] = s
		}
	}
	return nil
}

func (r *monitorRun) evaluateWindow(ctx context.Context, window monitor.TimeRange, now time.Time) error {
	e := r.engine
	spec := r.m.Spec
	started := time.Now()
	if err := r.loadSeriesState(ctx); err != nil {
		return err
	}
	var breached BreachedFn
	if spec.ChangePoint != nil {
		from := window.Start.Add(-time.Duration(spec.ChangePoint.BaselineWeeks) * monitor.Week)
		set, err := e.Store.BreachedWindows(ctx, r.m.TenantID, r.m.ID, from, window.Start)
		if err != nil {
			return err
		}
		breached = func(group string, start time.Time) bool { return set[group][start.UnixNano()] }
	}
	bounds, err := r.sourceBounds(ctx)
	if err != nil {
		return err
	}
	report, err := e.Evaluator.Evaluate(ctx, r.m.TenantID, spec, window, now, breached, bounds)
	if err != nil {
		return err
	}
	commit := ports.MonitorWindowCommit{
		TenantID: r.m.TenantID, MonitorID: r.m.ID, LeaseToken: r.claim.LeaseToken, SpecVersion: r.m.Version,
		ExpectedWatermark: r.state.Watermark, NewWatermark: window.End, LeaseUntil: now.Add(e.Config.Lease),
		Evaluation: monitor.Evaluation{WindowStart: window.Start, WindowEnd: window.End, SpecVersion: r.m.Version, Outcome: monitor.OutcomeEvaluated,
			GroupsEvaluated: report.GroupsEvaluated, GroupsTruncated: report.Truncated, EvaluatedAt: now},
		Streaks: map[string]int{},
	}
	newStreaks := map[string]int{}
	newOpen := map[string]monitor.Signal{}
	switch {
	case report.Unavailable == MonitorUnavailableRetention:
		commit.Evaluation.Outcome = monitor.OutcomeSkippedRetention
	case report.Unavailable == MonitorUnavailablePopulation:
		// Recorded and passed, never evaluated as zero; streaks and open
		// signals are left as they are (README "Populations").
		commit.Evaluation.Outcome = monitor.OutcomeSkippedPopulation
	case report.Unavailable != "":
		return fmt.Errorf("window %s..%s is outside the decision-count coverage", window.Start.Format(time.RFC3339), window.End.Format(time.RFC3339))
	case spec.Suppressed(window):
		commit.Evaluation.Outcome = monitor.OutcomeSuppressed
		for _, s := range report.Series {
			if s.Result.Breached {
				commit.Evaluation.GroupsBreached++
			}
		}
	default:
		tr := monitorTransitions{spec: spec, m: r.m, def: r.def, window: window, now: now, ids: e.IDs}
		tr.apply(report.Series, r.streaks, r.open, &commit, newStreaks, newOpen)
	}
	commit.Evaluation.DurationMS = int(time.Since(started).Milliseconds())
	if err := e.Store.CommitWindow(ctx, commit); err != nil {
		return err
	}
	r.state.Watermark = window.End
	for g, n := range newStreaks {
		if n > 0 {
			r.streaks[g] = n
		} else {
			delete(r.streaks, g)
		}
	}
	for g, s := range newOpen {
		if s.State == monitor.SignalStateOpen {
			r.open[g] = s
		} else {
			delete(r.open, g)
		}
	}
	if report.Truncated {
		_ = e.Store.RaiseOperational(ctx, r.operational(monitor.SignalCodeGroupCapExceeded, now, map[string]any{
			"max_groups": spec.MaxGroups, "window_end": window.End}))
	} else {
		_ = e.Store.ResolveOperational(ctx, r.m.TenantID, r.m.ID, monitor.SignalCodeGroupCapExceeded, now)
	}
	return nil
}

// sourceBounds returns the source bounds of the window being evaluated: the
// tenant's decision-count coverage, or the rollup definition's all-activity
// marker as read for this run (sourceWait or reviseWindow loaded r.def).
func (r *monitorRun) sourceBounds(ctx context.Context) (MonitorSourceBounds, error) {
	if r.m.Spec.Source.Type != monitor.SourceDecisionCounts {
		return MonitorRollupBounds(r.def), nil
	}
	cov, ok, err := r.engine.Evaluator.Source.DecisionCoverage(ctx, r.m.TenantID)
	if err != nil || !ok {
		return MonitorSourceBounds{}, err
	}
	return MonitorSourceBounds{Coverage: &cov}, nil
}

// monitorTransitions turns one window's series results into signal changes.
// The replay API uses the same code on in-memory state.
type monitorTransitions struct {
	spec   monitor.Spec
	m      monitor.Monitor
	def    *monitor.RollupDefinition
	window monitor.TimeRange
	now    time.Time
	ids    ports.IDGenerator
}

func (t monitorTransitions) groupField() string {
	switch {
	case t.spec.GroupBy == monitor.GroupByScenario:
		return "scenario_id"
	case t.spec.GroupBy == monitor.GroupByGroup && t.def != nil:
		return t.def.GroupField
	}
	return ""
}

// apply computes every series' step and fills the commit. newStreaks and
// newOpen receive the changed in-memory state.
func (t monitorTransitions) apply(series []MonitorSeries, streaks map[string]int, open map[string]monitor.Signal,
	c *ports.MonitorWindowCommit, newStreaks map[string]int, newOpen map[string]monitor.Signal) {
	end := t.window.End
	seen := map[string]bool{}
	for _, s := range series {
		seen[s.Group] = true
		res := s.Result
		if res.Breached {
			c.Evaluation.GroupsBreached++
		}
		streak := streaks[s.Group]
		sig, isOpen := open[s.Group]
		var os *monitor.OpenSignal
		if isOpen {
			os = &monitor.OpenSignal{NormalStreak: sig.NormalStreak, LastDeliveredWindowEnd: sig.LastUpdateDeliveredAt}
		}
		step := t.spec.Advance(res, streak, os, end)
		if step.Streak != streak {
			c.Streaks[s.Group] = step.Streak
			newStreaks[s.Group] = step.Streak
		}
		var signalID *string
		switch step.Action {
		case monitor.ActionOpen:
			sig = t.newSignal(s.Group, res)
			c.Evaluation.SignalsOpened++
			if t.spec.Case != nil {
				sig.DeliverySequence = 1
				sig.LastUpdateDeliveredAt = &end
				c.Deliveries = append(c.Deliveries, t.delivery(sig, monitor.DeliveryOpened, res))
			}
			c.InsertSignals = append(c.InsertSignals, sig)
			newOpen[s.Group] = sig
		case monitor.ActionUpdate:
			t.record(&sig, res)
			sig.WindowsBreached++
			sig.LastBreachWindowEnd = &end
			sig.NormalStreak = 0
			c.Evaluation.SignalsUpdated++
			if step.Deliver && t.spec.Case != nil {
				sig.DeliverySequence++
				sig.LastUpdateDeliveredAt = &end
				c.Deliveries = append(c.Deliveries, t.delivery(sig, monitor.DeliveryUpdated, res))
			}
			c.UpdateSignals = append(c.UpdateSignals, sig)
			newOpen[s.Group] = sig
		case monitor.ActionNormal:
			t.record(&sig, res)
			sig.NormalStreak = step.NormalStreak
			c.UpdateSignals = append(c.UpdateSignals, sig)
			newOpen[s.Group] = sig
		case monitor.ActionResolve:
			t.record(&sig, res)
			sig.NormalStreak = step.NormalStreak
			sig.State = monitor.SignalStateResolved
			resolvedAt := t.now
			sig.ResolvedAt = &resolvedAt
			sig.Resolution = monitor.ResolutionReturnedToNormal
			c.Evaluation.SignalsResolved++
			if t.spec.Case != nil {
				sig.DeliverySequence++
				c.Deliveries = append(c.Deliveries, t.delivery(sig, monitor.DeliveryResolved, res))
			}
			c.UpdateSignals = append(c.UpdateSignals, sig)
			newOpen[s.Group] = sig
		}
		if step.Action != monitor.ActionNone && sig.ID != "" {
			id := sig.ID
			signalID = &id
		}
		if step.Observe {
			c.Observations = append(c.Observations, t.observation(s.Group, res, signalID))
		}
	}
	// A breach streak of a group that is no longer evaluated (beyond the
	// group cap, or absent from the source) is left untouched.
	_ = seen
}

func (t monitorTransitions) newSignal(group string, res monitor.Result) monitor.Signal {
	end := t.window.End
	start := t.window.Start
	sig := monitor.Signal{TenantID: t.m.TenantID, ID: t.ids.New().String(), MonitorID: t.m.ID, MonitorName: t.m.Name,
		Kind: monitor.SignalKindDetection, Code: monitor.SignalCodeFired, GroupKey: group, State: monitor.SignalStateOpen,
		Severity: t.m.Severity, SpecVersion: t.m.Version, FirstWindowStart: &start, FirstWindowEnd: &end, WindowsBreached: 1,
		LastBreachWindowEnd: &end, OpenedAt: t.now}
	t.record(&sig, res)
	return sig
}

// record copies the window's evidence onto the signal.
func (t monitorTransitions) record(sig *monitor.Signal, res monitor.Result) {
	end := t.window.End
	sig.LastWindowEnd = &end
	sig.Observed, sig.Expected, sig.Statistic, sig.Threshold = res.Value, res.Expected, res.Statistic, res.Threshold
	if res.Breached && res.Value != nil && (sig.PeakObserved == nil || *res.Value > *sig.PeakObserved) {
		v := *res.Value
		sig.PeakObserved = &v
	}
	sig.UpdatedAt = t.now
	sig.Detail, _ = json.Marshal(t.evidence(sig.GroupKey, res))
}

func (t monitorTransitions) observation(group string, res monitor.Result, signalID *string) monitor.Observation {
	o := monitor.Observation{GroupKey: group, WindowStart: t.window.Start, WindowEnd: t.window.End, SignalID: signalID, Breached: res.Breached,
		Observed: res.Value, Expected: res.Expected, Statistic: res.Statistic, Threshold: res.Threshold, RecordedAt: t.now}
	if t.spec.ChangePoint != nil {
		n := res.BaselinePoints
		o.BaselinePoints = &n
	}
	return o
}

// MonitorEvidence is the evidence of one window for one series, stored on
// the signal (detail) and sent to case-manager.
type MonitorEvidence struct {
	Metric         string     `json:"metric"`
	Source         string     `json:"source"`
	GroupField     string     `json:"group_field"`
	GroupValue     string     `json:"group_value"`
	WindowStart    time.Time  `json:"window_start"`
	WindowEnd      time.Time  `json:"window_end"`
	Observed       *float64   `json:"observed"`
	Expected       *float64   `json:"expected"`
	Statistic      *float64   `json:"statistic"`
	Threshold      *float64   `json:"threshold"`
	Test           string     `json:"test"`
	Operator       string     `json:"operator,omitempty"`
	Direction      string     `json:"direction,omitempty"`
	BaselinePoints *int       `json:"baseline_points,omitempty"`
	BaselineWeeks  int        `json:"baseline_weeks,omitempty"`
	Numerator      float64    `json:"numerator"`
	Denominator    *float64   `json:"denominator,omitempty"`
	Breached       bool       `json:"breached"`
	Summary        string     `json:"summary"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
}

func (t monitorTransitions) evidence(group string, res monitor.Result) MonitorEvidence {
	ev := MonitorEvidence{Metric: t.spec.Metric.Aggregate, Source: t.spec.Source.Type, GroupField: t.groupField(), GroupValue: group,
		WindowStart: t.window.Start, WindowEnd: t.window.End, Observed: res.Value, Expected: res.Expected, Statistic: res.Statistic,
		Threshold: res.Threshold, Numerator: res.Numerator, Denominator: res.Denominator, Breached: res.Breached}
	if t.spec.Metric.Ratio != nil {
		ev.Metric += "_ratio"
	}
	if th := t.spec.Threshold; th != nil {
		ev.Test, ev.Operator = monitor.KindThreshold, th.Operator
	} else if cp := t.spec.ChangePoint; cp != nil {
		ev.Test, ev.Direction, ev.BaselineWeeks = "robust_z_same_hour_of_week", cp.Direction, cp.BaselineWeeks
		n := res.BaselinePoints
		ev.BaselinePoints = &n
	}
	ev.Summary = monitorSummary(ev)
	return ev
}

func monitorSummary(ev MonitorEvidence) string {
	who := "tenant-wide"
	if ev.GroupValue != "" {
		who = ev.GroupField + "=" + ev.GroupValue
		if ev.GroupField == "" {
			who = ev.GroupValue
		}
	}
	observed := "no value"
	if ev.Observed != nil {
		observed = fmt.Sprintf("%.4g", *ev.Observed)
	}
	switch {
	case ev.Test == monitor.KindThreshold && ev.Threshold != nil:
		return fmt.Sprintf("%s %s %s: observed %s, threshold %s %.4g", who, ev.Metric, windowLabel(ev), observed, ev.Operator, *ev.Threshold)
	case ev.Expected != nil && ev.Statistic != nil:
		return fmt.Sprintf("%s %s %s: observed %s, expected %.4g (same hour of week), robust z %.2f", who, ev.Metric, windowLabel(ev), observed,
			*ev.Expected, *ev.Statistic)
	}
	return fmt.Sprintf("%s %s %s: observed %s", who, ev.Metric, windowLabel(ev), observed)
}

func windowLabel(ev MonitorEvidence) string {
	return "in " + ev.WindowStart.UTC().Format("2006-01-02 15:04") + "–" + ev.WindowEnd.UTC().Format("15:04") + " UTC"
}

// MonitorDeliveryPayload is the monitor-signal intake contract (version 1),
// documented in case-manager-service INTAKE_CONTRACT.md.
type MonitorDeliveryPayload struct {
	Version    int                  `json:"version"`
	DeliveryID string               `json:"delivery_id"`
	TenantID   string               `json:"tenant_id"`
	Event      string               `json:"event"`
	Sequence   int                  `json:"sequence"`
	Monitor    MonitorPayloadRef    `json:"monitor"`
	Signal     MonitorPayloadSignal `json:"signal"`
	Evidence   MonitorEvidence      `json:"evidence"`
	Case       MonitorPayloadCase   `json:"case"`
	Links      map[string]string    `json:"links"`
}

// MonitorPayloadRef identifies the monitor.
type MonitorPayloadRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Version  int64  `json:"version"`
	Severity string `json:"severity"`
}

// MonitorPayloadSignal is the signal's state at the event.
type MonitorPayloadSignal struct {
	ID               string     `json:"id"`
	State            string     `json:"state"`
	GroupKey         string     `json:"group_key"`
	GroupField       string     `json:"group_field"`
	OpenedAt         time.Time  `json:"opened_at"`
	FirstWindowStart *time.Time `json:"first_window_start"`
	LastWindowEnd    *time.Time `json:"last_window_end"`
	WindowsBreached  int        `json:"windows_breached"`
	PeakObserved     *float64   `json:"peak_observed"`
	ResolvedAt       *time.Time `json:"resolved_at"`
	Resolution       string     `json:"resolution"`
}

// MonitorPayloadCase routes the case.
type MonitorPayloadCase struct {
	InboxID string `json:"inbox_id"`
	Title   string `json:"title"`
}

func (t monitorTransitions) delivery(sig monitor.Signal, event string, res monitor.Result) monitor.Delivery {
	ev := t.evidence(sig.GroupKey, res)
	return buildMonitorDelivery(t.m, sig, event, ev, t.groupField(), t.ids.New().String(), t.now)
}

func buildMonitorDelivery(m monitor.Monitor, sig monitor.Signal, event string, ev MonitorEvidence, groupField, id string, now time.Time) monitor.Delivery {
	ev.ResolvedAt = sig.ResolvedAt
	ev.Summary = monitorSummary(ev)
	start := ev.WindowStart
	if sig.FirstWindowStart != nil {
		start = *sig.FirstWindowStart
	}
	payload := MonitorDeliveryPayload{
		Version: 1, DeliveryID: id, TenantID: m.TenantID, Event: event, Sequence: sig.DeliverySequence,
		Monitor: MonitorPayloadRef{ID: m.ID, Name: m.Name, Kind: m.Spec.Kind, Version: m.Version, Severity: m.Severity},
		Signal: MonitorPayloadSignal{ID: sig.ID, State: sig.State, GroupKey: sig.GroupKey, GroupField: groupField, OpenedAt: sig.OpenedAt,
			FirstWindowStart: sig.FirstWindowStart, LastWindowEnd: sig.LastWindowEnd, WindowsBreached: sig.WindowsBreached,
			PeakObserved: sig.PeakObserved, ResolvedAt: sig.ResolvedAt, Resolution: sig.Resolution},
		Evidence: ev,
		Links: map[string]string{
			"signal":  "/v1/tenants/" + m.TenantID + "/monitor-signals/" + sig.ID,
			"monitor": "/v1/tenants/" + m.TenantID + "/monitors/" + m.ID,
		},
	}
	if m.Spec.Case != nil {
		payload.Case = MonitorPayloadCase{InboxID: m.Spec.Case.InboxID,
			Title: monitor.RenderTitle(m.Spec.Case.TitleTemplate, m.Name, sig.GroupKey, m.Severity, start, ev.WindowEnd)}
	}
	raw, _ := json.Marshal(payload)
	return monitor.Delivery{TenantID: m.TenantID, ID: id, SignalID: sig.ID, MonitorID: m.ID, Sequence: sig.DeliverySequence, Event: event,
		Payload: raw, Status: monitor.DeliveryPending, AvailableAt: now, CreatedAt: now}
}

// --- decision counts -----------------------------------------------------------

// AggregateDecisionCounts advances every tenant's decision-count cursor up
// to now - DecisionCountLag in bounded batches (River periodic job
// monitor_decision_counts). It returns the decisions folded.
func (e MonitorEngine) AggregateDecisionCounts(ctx context.Context) (int, error) {
	now := e.Clock.Now().UTC()
	upper := now.Add(-e.Config.DecisionCountLag)
	total := 0
	after := ""
	for {
		tenants, err := e.Store.DecisionCountTenants(ctx, after, 500)
		if err != nil {
			return total, err
		}
		for _, tenant := range tenants {
			for b := 0; b < e.Config.DecisionCountMaxBatches; b++ {
				n, caughtUp, err := e.Store.AggregateDecisionCounts(ctx, tenant, upper, e.Config.DecisionCountBatch, now)
				if err != nil {
					e.logger().Warn("decision count aggregation failed", "tenant_id", tenant, "error", err)
					break
				}
				total += n
				if caughtUp {
					break
				}
			}
		}
		if len(tenants) < 500 {
			return total, nil
		}
		after = tenants[len(tenants)-1]
	}
}

// --- case delivery: see monitor_delivery.go -----------------------------------

// --- retention -----------------------------------------------------------------

// Prune removes expired monitor history (River periodic job monitor_retention).
func (e MonitorEngine) Prune(ctx context.Context) (int, error) {
	now := e.Clock.Now().UTC()
	c := e.Config
	return e.Store.Prune(ctx, ports.MonitorRetention{
		EvaluationsBefore: now.Add(-c.EvaluationRetention), ObservationsBefore: now.Add(-c.ObservationRetention),
		DeliveriesBefore: now.Add(-c.DeliveryRetention), DecisionCountsBefore: now.Add(-c.DecisionCountRetention),
		// The change log is only consumed within LateGrace; a day of slack
		// covers stopped workers.
		DecisionChangesBefore: now.Add(-c.LateGrace - 24*time.Hour),
		ReplayJobsExpiredAt:   now,
	}, c.PruneBatch)
}

// sortedGroups returns map keys in order (deterministic commits and replays).
func sortedGroups[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
