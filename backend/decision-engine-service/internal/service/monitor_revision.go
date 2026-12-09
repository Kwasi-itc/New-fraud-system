package service

import (
	"context"
	"errors"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Late data (README "Monitors", "Late data").
//
// Both sources record which evaluated windows changed after evaluation, and
// the monitor re-evaluates them (revise_from is the persisted lower bound of
// the windows still to revise; windows ending after it, through the
// watermark, are revised in order, at most MaxRevisionsPerRun per run).
// Only windows ending within LateGrace of now are revised.
//
// Rollup monitors poll ingestion's bucket change index
// (rollup_buckets_v1.last_changed_at, ingestion 000010) at each run for
// changes in (rollup_changes_seen, now() - RollupChangeMargin]; the margin
// covers apply transactions that started earlier but committed later, so
// each change is consumed once. A poll reads at most
// MonitorRollupChangeLimit changes and continues at the next run (made due
// at once); one transaction above the limit (a rebuild rewrites every
// bucket) revises every window in the horizon.
//
// Decision-count monitors: the aggregator records every fold of a decision
// into a bucket already reported complete in
// core.monitor_decision_count_changes and makes the tenant's decision-count
// monitors due; the monitor consumes that log (decision_change_seen).
//
// A re-read compares each group's breach with what was recorded for the
// window and changes signals accordingly (opening, updating or resolving
// them; case deliveries go through the same outbox, so case-manager updates
// the signal's existing case). A window whose breaches changed gets a
// monitor_evaluation_revisions row. Breach streaks (monitor_group_states)
// are not rewritten: the consecutive-window rule is re-checked from the
// recorded observations instead.

// MonitorRollupChangeLimit bounds one poll of rollup bucket changes.
const MonitorRollupChangeLimit = 10000

// reviseDue runs the late-data revisions due for this monitor, after its due
// windows. It returns the earliest time a further revision is due (zero when
// none is known).
func (r *monitorRun) reviseDue(ctx context.Context) (time.Time, error) {
	e := r.engine
	if e.Config.LateGrace <= 0 || e.Config.MaxRevisionsPerRun <= 0 {
		return time.Time{}, nil
	}
	pointer := ports.MonitorRevisionPointer{RollupChangesSeen: r.state.RollupChangesSeen, ReviseFrom: r.state.ReviseFrom,
		DecisionChangeSeen: r.state.DecisionChangeSeen}
	reason := monitor.RevisionLateRollupData
	var err error
	more := false
	if r.m.Spec.Source.Type == monitor.SourceDecisionCounts {
		reason = monitor.RevisionLateDecisions
		pointer, err = r.pollDecisionChanges(ctx, pointer)
	} else {
		var ok bool
		pointer, ok, more, err = r.pollRollupChanges(ctx, pointer)
		if err == nil && !ok {
			return time.Time{}, nil
		}
	}
	if err != nil {
		return time.Time{}, err
	}
	next, err := r.reviseFrom(ctx, pointer, reason)
	if err == nil && more {
		next = e.Clock.Now().UTC()
	}
	return next, err
}

// pollRollupChanges consumes the definition's bucket changes. ok is false
// when ingestion does not expose them yet (revisions are skipped); more when
// further changes may be pending.
func (r *monitorRun) pollRollupChanges(ctx context.Context, p ports.MonitorRevisionPointer) (ports.MonitorRevisionPointer, bool, bool, error) {
	e := r.engine
	spec := r.m.Spec
	now := e.Clock.Now().UTC()
	// Buckets that can affect a window ending within the horizon and already
	// evaluated (a bucket of a later window is read when it is evaluated).
	from := now.Add(-e.Config.LateGrace - spec.Window.Length())
	to := r.state.Watermark
	if !to.After(from) {
		from = to
	}
	ch, err := e.Evaluator.Source.RollupChanges(ctx, r.m.TenantID, spec.Source.RollupDefinitionID, spec.Resolution(), p.RollupChangesSeen,
		e.Config.RollupChangeMargin, from, to, MonitorRollupChangeLimit)
	if errors.Is(err, ports.ErrMonitorRollupChangesUnavailable) {
		e.logger().Warn("monitor late-data revisions skipped", "monitor_id", r.m.ID, "error", err)
		return p, false, false, nil
	}
	if err != nil {
		return p, false, false, err
	}
	earliest := ch.EarliestBucket
	if ch.Overflow && to.After(from) {
		earliest = &from
	}
	if earliest != nil && (p.ReviseFrom == nil || earliest.Before(*p.ReviseFrom)) {
		// Windows ending after the bucket's start contain it.
		b := *earliest
		p.ReviseFrom = &b
	}
	// An empty poll leaves the bound (no state write; the next poll reads
	// the same, still empty, range up to its own horizon).
	if ch.Scanned > 0 && ch.Through.After(p.RollupChangesSeen) {
		p.RollupChangesSeen = ch.Through
	}
	return p, true, ch.More, nil
}

// pollDecisionChanges consumes the tenant's late-decision change log.
func (r *monitorRun) pollDecisionChanges(ctx context.Context, p ports.MonitorRevisionPointer) (ports.MonitorRevisionPointer, error) {
	changes, err := r.engine.Store.DecisionChanges(ctx, r.m.TenantID, p.DecisionChangeSeen)
	if err != nil {
		return p, err
	}
	if changes.MaxSeq > p.DecisionChangeSeen {
		p.DecisionChangeSeen = changes.MaxSeq
		if changes.BucketFrom != nil && (p.ReviseFrom == nil || changes.BucketFrom.Before(*p.ReviseFrom)) {
			b := *changes.BucketFrom
			p.ReviseFrom = &b
		}
	}
	return p, nil
}

// reviseFrom revises the evaluated windows ending after pointer.ReviseFrom
// (and within LateGrace of now), persisting the consumed change positions
// with the first revision (or alone when nothing is to revise).
func (r *monitorRun) reviseFrom(ctx context.Context, pointer ports.MonitorRevisionPointer, reason string) (time.Time, error) {
	e := r.engine
	now := e.Clock.Now().UTC()
	if pointer.ReviseFrom == nil {
		if !samePointer(pointer, r.state) {
			return time.Time{}, r.commitRevision(ctx, ports.MonitorRevisionCommit{WindowEnd: r.state.Watermark, Pointer: pointer}, now)
		}
		return time.Time{}, nil
	}
	lower := *pointer.ReviseFrom
	if oldest := now.Add(-e.Config.LateGrace); lower.Before(oldest) {
		lower = oldest
	}
	ends, err := e.Store.EvaluatedWindowEnds(ctx, r.m.TenantID, r.m.ID, lower, r.state.Watermark)
	if err != nil {
		return time.Time{}, err
	}
	pointer.ReviseFrom = nil
	for i, end := range ends {
		if i >= e.Config.MaxRevisionsPerRun {
			// More windows are due: run again promptly.
			return now, nil
		}
		p := pointer
		if i < len(ends)-1 {
			done := end
			p.ReviseFrom = &done
		}
		if err := r.reviseWindow(ctx, end, reason, p); err != nil {
			return time.Time{}, err
		}
	}
	if len(ends) == 0 {
		return time.Time{}, r.commitRevision(ctx, ports.MonitorRevisionCommit{WindowEnd: r.state.Watermark, Pointer: pointer}, now)
	}
	return time.Time{}, nil
}

// samePointer reports whether p equals the persisted revision state.
func samePointer(p ports.MonitorRevisionPointer, s monitor.State) bool {
	if !p.RollupChangesSeen.Equal(s.RollupChangesSeen) || p.DecisionChangeSeen != s.DecisionChangeSeen {
		return false
	}
	if (p.ReviseFrom == nil) != (s.ReviseFrom == nil) {
		return false
	}
	return p.ReviseFrom == nil || p.ReviseFrom.Equal(*s.ReviseFrom)
}

func (r *monitorRun) commitRevision(ctx context.Context, c ports.MonitorRevisionCommit, now time.Time) error {
	c.TenantID, c.MonitorID, c.LeaseToken, c.SpecVersion = r.m.TenantID, r.m.ID, r.claim.LeaseToken, r.m.Version
	c.LeaseUntil = now.Add(r.engine.Config.Lease)
	if err := r.engine.Store.CommitRevision(ctx, c); err != nil {
		return err
	}
	r.state.RollupChangesSeen, r.state.ReviseFrom, r.state.DecisionChangeSeen = c.Pointer.RollupChangesSeen, c.Pointer.ReviseFrom, c.Pointer.DecisionChangeSeen
	for _, s := range c.InsertSignals {
		if s.State == monitor.SignalStateOpen {
			r.open[s.GroupKey] = s
		}
	}
	for _, s := range c.UpdateSignals {
		if s.State == monitor.SignalStateOpen {
			r.open[s.GroupKey] = s
		} else {
			delete(r.open, s.GroupKey)
		}
	}
	return nil
}

// reviseWindow re-evaluates one already evaluated window and applies the
// breach changes, moving the revision pointer in the same transaction.
func (r *monitorRun) reviseWindow(ctx context.Context, end time.Time, reason string, pointer ports.MonitorRevisionPointer) error {
	e := r.engine
	spec := r.m.Spec
	now := e.Clock.Now().UTC()
	commit := ports.MonitorRevisionCommit{WindowEnd: end, Pointer: pointer}
	if err := r.loadSeriesState(ctx); err != nil {
		return err
	}
	if spec.Source.Type == monitor.SourceRollup && r.def == nil {
		def, ok, err := e.Evaluator.Source.RollupDefinition(ctx, r.m.TenantID, spec.Source.RollupDefinitionID)
		if err != nil {
			return err
		}
		if !ok {
			// The definition is gone: nothing can be re-read.
			return r.commitRevision(ctx, commit, now)
		}
		r.def = &def
	}
	window := spec.Bounds(end)
	if spec.Suppressed(window) {
		return r.commitRevision(ctx, commit, now)
	}
	var breachedFn BreachedFn
	if spec.ChangePoint != nil {
		from := window.Start.Add(-time.Duration(spec.ChangePoint.BaselineWeeks) * monitor.Week)
		set, err := e.Store.BreachedWindows(ctx, r.m.TenantID, r.m.ID, from, window.Start)
		if err != nil {
			return err
		}
		breachedFn = func(group string, start time.Time) bool { return set[group][start.UnixNano()] }
	}
	bounds, err := r.sourceBounds(ctx)
	if err != nil {
		return err
	}
	// The re-read uses the monitor's own population and the definition's
	// current all-activity marker.
	report, err := e.Evaluator.Evaluate(ctx, r.m.TenantID, spec, window, now, breachedFn, bounds)
	if err != nil {
		return err
	}
	if report.Unavailable != "" {
		// Retention, coverage, or (population all_activity) a window that
		// now starts before an advanced all_activity_from: the stored
		// evaluation and observations stay as first recorded; only the
		// pointer moves. A marker advance never turns an evaluated window
		// into zeros.
		return r.commitRevision(ctx, commit, now)
	}
	stored, err := e.Store.WindowObservations(ctx, r.m.TenantID, r.m.ID, window.Start)
	if err != nil {
		return err
	}
	rev := monitor.Revision{Reason: reason, GroupsEvaluated: report.GroupsEvaluated, RevisedAt: now}
	tr := monitorTransitions{spec: spec, m: r.m, def: r.def, window: window, now: now, ids: e.IDs}
	for _, ser := range report.Series {
		res := ser.Result
		nowBreached := res.Evaluable && res.Breached
		if nowBreached {
			rev.GroupsBreached++
		}
		old, had := stored[ser.Group]
		wasBreached := had && old.Breached
		if nowBreached == wasBreached || !res.Evaluable {
			continue
		}
		rev.GroupsChanged++
		if nowBreached {
			if err := r.reviseBreached(ctx, tr, ser.Group, res, &commit, &rev); err != nil {
				return err
			}
			continue
		}
		r.reviseCleared(tr, ser.Group, res, old, &commit, &rev)
	}
	if rev.GroupsChanged > 0 {
		commit.Revision = &rev
	}
	return r.commitRevision(ctx, commit, now)
}

// reviseBreached handles a group that breached in the re-read but not when
// the window was evaluated.
func (r *monitorRun) reviseBreached(ctx context.Context, tr monitorTransitions, group string, res monitor.Result, c *ports.MonitorRevisionCommit,
	rev *monitor.Revision) error {
	spec := r.m.Spec
	end := tr.window.End
	if sig, ok := r.open[group]; ok {
		sig.WindowsBreached++
		if sig.LastBreachWindowEnd == nil || end.After(*sig.LastBreachWindowEnd) {
			e := end
			sig.LastBreachWindowEnd = &e
		}
		if res.Value != nil && (sig.PeakObserved == nil || *res.Value > *sig.PeakObserved) {
			v := *res.Value
			sig.PeakObserved = &v
		}
		sig.UpdatedAt = tr.now
		if spec.Case != nil && sig.DeliverySequence > 0 {
			sig.DeliverySequence++
			c.Deliveries = append(c.Deliveries, tr.delivery(sig, monitor.DeliveryUpdated, res))
		}
		c.UpdateSignals = append(c.UpdateSignals, sig)
		id := sig.ID
		c.Observations = append(c.Observations, tr.observation(group, res, &id))
		rev.SignalsUpdated++
		return nil
	}
	// No open signal: does the consecutive-window rule now hold for a run
	// of recorded breaches through this window?
	step := spec.Window.Step()
	k := spec.Confirmation.ConsecutiveWindows
	before, after := 0, 0
	// Recorded breaches of the group from k-1 windows before this one to
	// the latest evaluated window (one primary-key range read).
	lookFrom := tr.window.Start.Add(-time.Duration(k-1) * step)
	lookTo := r.state.Watermark.Add(-spec.Window.Length()).Add(step)
	set, err := r.engine.Store.BreachedWindows(ctx, r.m.TenantID, r.m.ID, lookFrom, lookTo)
	if err != nil {
		return err
	}
	for t := tr.window.Start.Add(-step); !t.Before(lookFrom) && set[group][t.UnixNano()]; t = t.Add(-step) {
		before++
	}
	for t := tr.window.Start.Add(step); t.Before(lookTo) && set[group][t.UnixNano()]; t = t.Add(step) {
		after++
	}
	run := before + 1 + after
	if run < k {
		c.Observations = append(c.Observations, tr.observation(group, res, nil))
		return nil
	}
	sig := tr.newSignal(group, res)
	firstStart := tr.window.Start.Add(-time.Duration(before) * step)
	firstEnd := end.Add(-time.Duration(before) * step)
	lastBreach := end.Add(time.Duration(after) * step)
	sig.FirstWindowStart, sig.FirstWindowEnd, sig.LastBreachWindowEnd, sig.WindowsBreached = &firstStart, &firstEnd, &lastBreach, run
	if lastBreach.After(end) {
		lb := lastBreach
		sig.LastWindowEnd = &lb
	}
	rev.SignalsOpened++
	if spec.Case != nil {
		sig.DeliverySequence = 1
		delivered := end
		sig.LastUpdateDeliveredAt = &delivered
		c.Deliveries = append(c.Deliveries, tr.delivery(sig, monitor.DeliveryOpened, res))
	}
	// Windows evaluated after the run count as normal windows for the new
	// signal (an approximation: the engine records no per-group row for a
	// normal window without an open signal).
	normals, err := r.engine.Store.EvaluatedWindowEnds(ctx, r.m.TenantID, r.m.ID, lastBreach, r.state.Watermark)
	if err != nil {
		return err
	}
	sig.NormalStreak = len(normals)
	if len(normals) > 0 {
		last := normals[len(normals)-1]
		sig.LastWindowEnd = &last
	}
	if sig.NormalStreak >= spec.Confirmation.ResolveAfterWindows {
		at := tr.now
		sig.State, sig.ResolvedAt, sig.Resolution = monitor.SignalStateResolved, &at, monitor.ResolutionReturnedToNormal
		rev.SignalsResolved++
		if spec.Case != nil {
			sig.DeliverySequence++
			c.Deliveries = append(c.Deliveries, tr.delivery(sig, monitor.DeliveryResolved, res))
		}
	}
	c.InsertSignals = append(c.InsertSignals, sig)
	id := sig.ID
	c.Observations = append(c.Observations, tr.observation(group, res, &id))
	return nil
}

// reviseCleared handles a group that breached when the window was evaluated
// but not in the re-read.
func (r *monitorRun) reviseCleared(tr monitorTransitions, group string, res monitor.Result, old monitor.Observation, c *ports.MonitorRevisionCommit,
	rev *monitor.Revision) {
	spec := r.m.Spec
	c.Observations = append(c.Observations, tr.observation(group, res, old.SignalID))
	sig, ok := r.open[group]
	if !ok || old.SignalID == nil || *old.SignalID != sig.ID {
		return
	}
	if sig.WindowsBreached > 0 {
		sig.WindowsBreached--
	}
	sig.UpdatedAt = tr.now
	event := monitor.DeliveryUpdated
	if sig.WindowsBreached == 0 {
		at := tr.now
		sig.State, sig.ResolvedAt, sig.Resolution = monitor.SignalStateResolved, &at, monitor.ResolutionRevisedNotBreached
		event = monitor.DeliveryResolved
		rev.SignalsResolved++
	} else {
		rev.SignalsUpdated++
	}
	if spec.Case != nil && sig.DeliverySequence > 0 {
		sig.DeliverySequence++
		c.Deliveries = append(c.Deliveries, tr.delivery(sig, event, res))
	}
	c.UpdateSignals = append(c.UpdateSignals, sig)
}
