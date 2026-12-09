package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Monitor hardening tests (migration 000044): asynchronous replay jobs,
// late-data revisions, decision counts by commit visibility, open-signal
// counts, as-of case evidence and the migration's rollback. They need
// DECISION_ENGINE_TEST_DATABASE_URL (a disposable database per test).

// hookedMonitorSource runs a hook before each rollup cell read (failure
// injection and mid-run cancellation for replay jobs).
type hookedMonitorSource struct {
	ports.MonitorSourceReader
	mu    sync.Mutex
	calls int
	hook  func(call int) error
}

func (h *hookedMonitorSource) RollupCells(ctx context.Context, tenantID, definitionID, population string, resolution int32, groups []string,
	ranges []monitor.TimeRange) ([]ports.MonitorRangeCell, error) {
	h.mu.Lock()
	h.calls++
	call := h.calls
	hook := h.hook
	h.mu.Unlock()
	if hook != nil {
		if err := hook(call); err != nil {
			return nil, err
		}
	}
	return h.MonitorSourceReader.RollupCells(ctx, tenantID, definitionID, population, resolution, groups, ranges)
}

func monitorReader(tenant string) context.Context {
	return humanCtx(tenant, "viewer-1", CapabilityMonitorsRead)
}

func TestIntegrationMonitorReplayJobs(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0.Add(48*time.Hour))
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for h := t0; h.Before(t0.Add(48 * time.Hour)); h = h.Add(time.Hour) {
		n := int64(40)
		if h.Hour()%6 == 0 {
			n = 200
		}
		b.add(monitor.Resolution1h, "g1", "", h, n)
		b.add(monitor.Resolution1h, "g2", "", h, 30)
	}
	env.seedBuckets(t, tenant, def, b)
	spec := countSpec(def, ">", 100)
	spec.Confirmation = monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 2}
	saved, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "transfer_spikes", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	author := monitorAuthor(tenant)
	window := MonitorReplayCommand{Spec: &spec, From: t0, To: t0.Add(20 * time.Hour)}

	reference, err := env.dryRun(author, tenant, window)
	if err != nil {
		t.Fatal(err)
	}
	if len(reference.Windows) != 20 || reference.SignalsOpened == 0 || reference.Job.Progress.WindowsDone != 20 ||
		reference.Job.Progress.EventsTotal != len(reference.Events) {
		t.Fatalf("reference dry run = %d windows, %d opened, progress %+v", len(reference.Windows), reference.SignalsOpened, reference.Job.Progress)
	}

	t.Run("idempotency key", func(t *testing.T) {
		first, created, err := env.svc.SubmitDryRun(author, tenant, window, "submit-1")
		if err != nil || !created || first.Status != monitor.ReplayQueued {
			t.Fatalf("first submission = %+v, %v, %v", first, created, err)
		}
		again, created, err := env.svc.SubmitDryRun(author, tenant, window, "submit-1")
		if err != nil || created || again.ID != first.ID {
			t.Fatalf("repeated submission = %s, %v, %v (want %s)", again.ID, created, err, first.ID)
		}
		changed := window
		changed.To = window.To.Add(time.Hour)
		if _, _, err := env.svc.SubmitDryRun(author, tenant, changed, "submit-1"); monitorCode(err) != "idempotency_conflict" {
			t.Fatalf("different body under the same key = %v", err)
		}
		if _, _, err := env.svc.SubmitDryRun(author, tenant, window, strings.Repeat("k", 129)); monitorCode(err) != "invalid_request" {
			t.Fatalf("oversized key = %v", err)
		}
		if _, err := env.runReplayJob(author, tenant, first); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("active limit, cancel queued, running limit", func(t *testing.T) {
		var queued []MonitorReplayJobView
		for i := 0; i < 4; i++ {
			job, _, err := env.svc.SubmitReplay(author, tenant, saved.ID, MonitorReplayCommand{From: t0, To: t0.Add(time.Duration(5+i) * time.Hour)}, "")
			if err != nil {
				t.Fatal(err)
			}
			queued = append(queued, job)
		}
		if _, _, err := env.svc.SubmitDryRun(author, tenant, window, ""); monitorCode(err) != "replay_limit" {
			t.Fatalf("fifth active job = %v", err)
		}
		// The runtime-metrics gauges and counters see them.
		if g, err := env.store.RuntimeGauges(context.Background(), MonitorOverdueAfter, MonitorGaugeLimit); err != nil || g.ReplayJobsQueued != 4 {
			t.Fatalf("gauges = %+v, %v", g, err)
		}
		if s := env.svc.Metrics.Snapshot(context.Background()); s.ReplaySubmissions[replaySubmissionLimitRejected] != 1 ||
			s.ReplaySubmissions[replaySubmissionQueued] < 4 || s.ReplayJobsQueued != 4 {
			t.Fatalf("metrics section = %+v", s)
		}
		// Another tenant is not limited by this tenant's jobs.
		otherDef := env.seedDef(t, other, "", "transfers", "merchant_id", "", "aggregate")
		otherSpec := countSpec(otherDef, ">", 100)
		if _, _, err := env.svc.SubmitDryRun(monitorAuthor(other), other, MonitorReplayCommand{Spec: &otherSpec, From: t0, To: t0.Add(2 * time.Hour)}, ""); err != nil {
			t.Fatalf("other tenant limited: %v", err)
		}
		cancelled, err := env.svc.CancelReplayJob(author, tenant, queued[3].ID)
		if err != nil || cancelled.Status != monitor.ReplayCancelled || cancelled.FinishedAt == nil || !cancelled.CancelRequested {
			t.Fatalf("cancel queued = %+v, %v", cancelled, err)
		}
		if retry, err := env.runner.Run(ctx, tenant, queued[3].ID, 1, 3); err != nil || retry != nil {
			t.Fatalf("run of a cancelled job = %v, %v", retry, err)
		}
		// One job of the tenant runs at a time: hold a lease on the first
		// job and the second waits.
		claim, err := env.store.ClaimReplayJob(ctx, tenant, queued[0].ID, env.clock.Now(), time.Minute, 1)
		if err != nil || !claim.Claimed {
			t.Fatalf("claim = %+v, %v", claim, err)
		}
		retry, err := env.runner.Run(ctx, tenant, queued[1].ID, 1, 3)
		if err != nil || retry == nil {
			t.Fatalf("second running job not snoozed: %v, %v", retry, err)
		}
		// The held lease expires; a later run takes the job over.
		env.clock.Set(env.clock.Now().Add(2 * time.Minute))
		for _, job := range queued[:3] {
			if _, err := env.runReplayJob(author, tenant, job); err != nil {
				t.Fatalf("job %s: %v", job.ID, err)
			}
		}
	})

	t.Run("resume after a failed attempt", func(t *testing.T) {
		hooked := &hookedMonitorSource{MonitorSourceReader: env.source}
		failed := false
		hooked.hook = func(call int) error {
			if call == 12 && !failed {
				failed = true
				return errors.New("simulated source outage")
			}
			return nil
		}
		runner := env.runner
		runner.Evaluator = MonitorWindowEvaluator{Source: hooked}
		runner.Config.CheckpointWindows = 5
		job, _, err := env.svc.SubmitDryRun(author, tenant, window, "resume-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Run(ctx, tenant, job.ID, 1, 3); err == nil {
			t.Fatal("failed attempt returned no error")
		}
		mid, err := env.svc.GetReplayJob(author, tenant, job.ID)
		if err != nil || mid.Status != monitor.ReplayQueued || mid.Progress.WindowsDone != 10 || mid.Attempts != 1 {
			t.Fatalf("after the failed attempt = %+v, %v", mid, err)
		}
		if retry, err := runner.Run(ctx, tenant, job.ID, 2, 3); err != nil || retry != nil {
			t.Fatalf("second attempt = %v, %v", retry, err)
		}
		env2 := *env
		env2.runner = runner
		done, err := env2.runReplayJob(author, tenant, job)
		if err != nil {
			t.Fatal(err)
		}
		if len(done.Windows) != 20 || !sameStrings(replayEvents(done), replayEvents(reference)) || done.SignalsOpened != reference.SignalsOpened ||
			done.SignalsResolved != reference.SignalsResolved || !sameStrings(done.OpenAtEnd, reference.OpenAtEnd) || done.Job.Attempts != 2 {
			t.Fatalf("resumed run differs:\n%v\nwant\n%v", replayEvents(done), replayEvents(reference))
		}
	})

	t.Run("cancel while running", func(t *testing.T) {
		hooked := &hookedMonitorSource{MonitorSourceReader: env.source}
		runner := env.runner
		runner.Evaluator = MonitorWindowEvaluator{Source: hooked}
		runner.Config.CheckpointWindows = 5
		job, _, err := env.svc.SubmitDryRun(author, tenant, window, "cancel-1")
		if err != nil {
			t.Fatal(err)
		}
		hooked.hook = func(call int) error {
			if call == 7 {
				got, err := env.svc.CancelReplayJob(author, tenant, job.ID)
				if err != nil || got.Status != monitor.ReplayRunning || !got.CancelRequested {
					t.Errorf("cancel running = %+v, %v", got, err)
				}
			}
			return nil
		}
		if _, err := runner.Run(ctx, tenant, job.ID, 1, 3); err != nil {
			t.Fatal(err)
		}
		got, err := env.svc.GetReplayJob(author, tenant, job.ID)
		if err != nil || got.Status != monitor.ReplayCancelled || got.Progress.WindowsDone != 10 || got.Result != nil {
			t.Fatalf("cancelled job = %+v, %v", got, err)
		}
	})

	t.Run("last attempt marks the job failed", func(t *testing.T) {
		hooked := &hookedMonitorSource{MonitorSourceReader: env.source, hook: func(int) error { return errors.New("simulated source outage") }}
		runner := env.runner
		runner.Evaluator = MonitorWindowEvaluator{Source: hooked}
		job, _, err := env.svc.SubmitDryRun(author, tenant, window, "fail-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Run(ctx, tenant, job.ID, 3, 3); err != nil {
			t.Fatalf("last attempt returned %v", err)
		}
		got, err := env.svc.GetReplayJob(author, tenant, job.ID)
		if err != nil || got.Status != monitor.ReplayFailed || got.Error == nil || got.Error.Code != "replay_failed" || got.FinishedAt == nil {
			t.Fatalf("failed job = %+v, %v", got, err)
		}
	})

	t.Run("tenant isolation and capabilities", func(t *testing.T) {
		if _, err := env.svc.GetReplayJob(monitorAuthor(other), other, reference.Job.ID); monitorCode(err) != "not_found" {
			t.Fatalf("other tenant read = %v", err)
		}
		if _, err := env.svc.CancelReplayJob(monitorAuthor(other), other, reference.Job.ID); monitorCode(err) != "not_found" {
			t.Fatalf("other tenant cancel = %v", err)
		}
		if items, _, err := env.svc.ListReplayJobs(monitorAuthor(other), other, "", ports.MonitorPage{}); err != nil || len(items) != 1 {
			t.Fatalf("other tenant list = %d, %v", len(items), err)
		}
		reader := monitorReader(tenant)
		if _, err := env.svc.GetReplayJob(reader, tenant, reference.Job.ID); !isForbidden(err) {
			t.Fatalf("reader read a dry run: %v", err)
		}
		if _, _, err := env.svc.SubmitReplay(reader, tenant, saved.ID, MonitorReplayCommand{Spec: &spec, From: t0, To: t0.Add(2 * time.Hour)}, ""); !isForbidden(err) {
			t.Fatalf("reader replayed a proposed spec: %v", err)
		}
		if _, _, err := env.svc.SubmitDryRun(reader, tenant, window, ""); !isForbidden(err) {
			t.Fatalf("reader dry run: %v", err)
		}
		own, _, err := env.svc.SubmitReplay(reader, tenant, saved.ID, MonitorReplayCommand{From: t0, To: t0.Add(2 * time.Hour)}, "")
		if err != nil {
			t.Fatalf("reader replay of the saved spec: %v", err)
		}
		if _, err := env.runReplayJob(reader, tenant, own); err != nil {
			t.Fatal(err)
		}
		items, _, err := env.svc.ListReplayJobs(reader, tenant, "", ports.MonitorPage{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range items {
			if j.Kind != monitor.ReplayKindReplay || j.ProposedSpec {
				t.Fatalf("reader listed %s (proposed %v)", j.Kind, j.ProposedSpec)
			}
		}
		byMonitor, _, err := env.svc.ListReplayJobs(author, tenant, saved.ID, ports.MonitorPage{Limit: 200})
		if err != nil || len(byMonitor) != 5 {
			t.Fatalf("jobs of the monitor = %d, %v", len(byMonitor), err)
		}
	})

	t.Run("events and windows page", func(t *testing.T) {
		page, next, err := env.svc.ListReplayWindows(author, tenant, reference.Job.ID, ports.MonitorPage{Limit: 7})
		if err != nil || len(page) != 7 || next == "" {
			t.Fatalf("first window page = %d, %q, %v", len(page), next, err)
		}
		rest, next, err := env.svc.ListReplayWindows(author, tenant, reference.Job.ID, ports.MonitorPage{Limit: 200, After: next})
		if err != nil || len(rest) != 13 || next != "" || !rest[0].WindowEnd.After(page[6].WindowEnd) {
			t.Fatalf("second window page = %d, %q, %v", len(rest), next, err)
		}
	})

	t.Run("expired jobs are pruned with their rows", func(t *testing.T) {
		env.clock.Set(env.clock.Now().Add(25 * time.Hour))
		if _, err := env.engine.Prune(ctx); err != nil {
			t.Fatal(err)
		}
		if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_replay_jobs WHERE tenant_id = $1 AND status IN ('succeeded','failed','cancelled')`, tenant); n != 0 {
			t.Fatalf("%d finished jobs survived the prune", n)
		}
		if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_replay_events WHERE tenant_id = $1`, tenant); n != 0 {
			t.Fatalf("%d events survived the prune", n)
		}
	})
}

// --- late data ---------------------------------------------------------------------

func setBucketRows(t *testing.T, env *monitorEnv, tenant, def, group string, from, to time.Time, rows int64) {
	t.Helper()
	// The applier stamps last_changed_at with its transaction start (ingestion 000010).
	execOrFatal(t, env.pool, `UPDATE core_ingestion.rollup_buckets SET rows = $5::bigint, value_count = $5::bigint, value_sum = $5::bigint * 10,
			last_changed_at = now()
		WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3 AND bucket_start >= $4 AND bucket_start < $6`, tenant, def, group, from, rows, to)
}

func TestIntegrationMonitorLateRollupDataRevisesWindows(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	inbox := uuid.NewString()
	rising := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	falling := env.seedDef(t, tenant, "", "refunds", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for h := t0; h.Before(t0.Add(12 * time.Hour)); h = h.Add(time.Hour) {
		b.add(monitor.Resolution1h, "g1", "", h, 50)
	}
	env.seedBuckets(t, tenant, rising, b)
	b = monitorBuckets{}
	b.add(monitor.Resolution1h, "g2", "", t0, 150)
	for h := t0.Add(time.Hour); h.Before(t0.Add(12 * time.Hour)); h = h.Add(time.Hour) {
		b.add(monitor.Resolution1h, "g2", "", h, 20)
	}
	env.seedBuckets(t, tenant, falling, b)

	spec := countSpec(rising, ">", 100)
	spec.Confirmation = monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 3}
	spec.Case = &monitor.CaseRouting{InboxID: inbox}
	up, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "late_rise", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	down := countSpec(falling, ">", 100)
	down.Confirmation = monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 3}
	down.Case = &monitor.CaseRouting{InboxID: inbox}
	dn, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "late_correction", Spec: down})
	if err != nil {
		t.Fatal(err)
	}

	// Window (t0, t0+1h]: 50 for the rising monitor (normal), 150 for the
	// correction monitor (fires).
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	if n := len(env.signals(t, tenant, up.ID, monitor.SignalKindDetection)); n != 0 {
		t.Fatalf("rising monitor fired early: %d", n)
	}
	fired := env.signals(t, tenant, dn.ID, monitor.SignalKindDetection)
	if len(fired) != 1 || fired[0].State != monitor.SignalStateOpen {
		t.Fatalf("correction monitor signals = %+v", fired)
	}
	env.deliverAll(t)

	// Late data inside the horizon: the first hour of the rising definition
	// grows to 150; the correcting definition's first hour falls to 20.
	seenBefore := env.state(t, tenant, up.ID).RollupChangesSeen
	setBucketRows(t, env, tenant, rising, "g1", t0, t0.Add(time.Hour), 150)
	setBucketRows(t, env, tenant, falling, "g2", t0, t0.Add(time.Hour), 20)
	// Changes younger than the margin are not consumed yet (an earlier-
	// starting apply transaction could still commit).
	env.engine.Config.RollupChangeMargin = time.Hour
	env.engine.Config.LateGrace = 3 * time.Hour
	env.clock.Set(t0.Add(2*time.Hour + 5*time.Minute))
	env.runDue(t) // window t0+2h only
	if n := len(env.signals(t, tenant, up.ID, monitor.SignalKindDetection)); n != 0 {
		t.Fatal("change consumed inside the margin")
	}
	if st := env.state(t, tenant, up.ID); !st.RollupChangesSeen.Equal(seenBefore) || st.ReviseFrom != nil {
		t.Fatalf("pointer moved by an empty poll: %+v", st)
	}
	env.engine.Config.RollupChangeMargin = 0
	env.clock.Set(t0.Add(3*time.Hour + 5*time.Minute))
	env.runDue(t)

	// Rising: the re-read breaches, opens a signal whose normal streak
	// counts the two windows evaluated after it, and records a revision.
	sigs := env.signals(t, tenant, up.ID, monitor.SignalKindDetection)
	if len(sigs) != 1 || sigs[0].State != monitor.SignalStateOpen || sigs[0].NormalStreak != 2 || sigs[0].WindowsBreached != 1 ||
		!sigs[0].FirstWindowEnd.Equal(t0.Add(time.Hour)) {
		t.Fatalf("revised signal = %+v", sigs)
	}
	evals := env.evaluations(t, tenant, up.ID)
	first := evals[0]
	if first.Revision == nil || first.Revision.Reason != monitor.RevisionLateRollupData || first.Revision.GroupsChanged != 1 ||
		first.Revision.SignalsOpened != 1 || first.Revision.Revisions != 1 || first.GroupsBreached != 0 {
		t.Fatalf("first window revision = %+v (evaluation %+v)", first.Revision, first)
	}
	for _, e := range evals[1:] {
		if e.Revision != nil {
			t.Fatalf("window %s revised without a change: %+v", e.WindowEnd, e.Revision)
		}
	}
	st := env.state(t, tenant, up.ID)
	if !st.RollupChangesSeen.After(seenBefore) || st.ReviseFrom != nil {
		t.Fatalf("revision pointer after the revision = %+v", st)
	}
	// Correction: the breach is withdrawn and the signal resolves.
	corrected := env.signals(t, tenant, dn.ID, monitor.SignalKindDetection)
	if len(corrected) != 1 || corrected[0].State != monitor.SignalStateResolved || corrected[0].Resolution != monitor.ResolutionRevisedNotBreached ||
		corrected[0].WindowsBreached != 0 {
		t.Fatalf("corrected signal = %+v", corrected)
	}

	// Open counts and the tenant-wide listing filtered by monitor.
	view, err := env.svc.Get(monitorAuthor(tenant), tenant, up.ID)
	if err != nil || view.OpenSignals != 1 {
		t.Fatalf("open signals on get = %d, %v", view.OpenSignals, err)
	}
	list, _, err := env.svc.List(monitorAuthor(tenant), tenant, false, ports.MonitorPage{})
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
	for _, v := range list {
		want := 0
		if v.ID == up.ID {
			want = 1
		}
		if v.OpenSignals != want || v.OpenOperationalSignals != 0 {
			t.Fatalf("monitor %s open = %d/%d", v.Name, v.OpenSignals, v.OpenOperationalSignals)
		}
	}
	filtered, _, err := env.svc.ListSignals(monitorAuthor(tenant), tenant, ports.MonitorSignalFilter{MonitorID: dn.ID, ByUpdated: true}, ports.MonitorPage{})
	if err != nil || len(filtered) != 1 || filtered[0].MonitorID != dn.ID {
		t.Fatalf("tenant signals filtered by monitor = %+v, %v", filtered, err)
	}
	if _, _, err := env.svc.ListSignals(monitorAuthor(tenant), tenant, ports.MonitorSignalFilter{MonitorID: "nope", ByUpdated: true}, ports.MonitorPage{}); err == nil {
		t.Fatal("malformed monitor_id accepted")
	} else if me, ok := IsMonitorError(err); !ok || len(me.Fields) != 1 || me.Fields[0].Path != "monitor_id" {
		t.Fatalf("malformed monitor_id error = %+v", err)
	}

	// A change is consumed once: another run does not revise the window again.
	env.clock.Set(t0.Add(4*time.Hour + 5*time.Minute))
	env.runDue(t)
	if again := env.evaluations(t, tenant, up.ID)[0]; again.Revision == nil || again.Revision.Revisions != 1 {
		t.Fatalf("first window re-read twice: %+v", again.Revision)
	}
	// The live engine continues the revised signal: the third normal window
	// resolves it.
	sigs = env.signals(t, tenant, up.ID, monitor.SignalKindDetection)
	if len(sigs) != 1 || sigs[0].State != monitor.SignalStateResolved || sigs[0].Resolution != monitor.ResolutionReturnedToNormal {
		t.Fatalf("revised signal after live windows = %+v", sigs)
	}

	// Case deliveries: each signal's events reach case-manager in order on
	// one signal id (one case), never as a second opened event.
	env.deliverAll(t)
	events := map[string][]string{}
	for _, p := range env.intake.received() {
		events[p.Signal.ID] = append(events[p.Signal.ID], p.Event)
	}
	if got := events[sigs[0].ID]; !sameStrings(got, []string{monitor.DeliveryOpened, monitor.DeliveryResolved}) {
		t.Fatalf("rising deliveries = %v", got)
	}
	if got := events[corrected[0].ID]; !sameStrings(got, []string{monitor.DeliveryOpened, monitor.DeliveryResolved}) {
		t.Fatalf("correction deliveries = %v", got)
	}

	// Case evidence as of a time: before the correction the signal was open
	// with its breached window; after, resolved; before it opened, absent.
	openedAt := corrected[0].OpenedAt
	before, err := env.svc.SignalAsOfForCase(ctx, tenant, corrected[0].ID, openedAt.Add(time.Minute))
	if err != nil || before.Signal.State != monitor.SignalStateOpen || before.Signal.WindowsBreached != 1 || before.Signal.ResolvedAt != nil ||
		len(before.Observations) != 1 || !before.Observations[0].Breached {
		t.Fatalf("as of after opening = %+v, %v", before, err)
	}
	after, err := env.svc.SignalAsOfForCase(ctx, tenant, corrected[0].ID, env.clock.Now())
	if err != nil || after.Signal.State != monitor.SignalStateResolved || after.Signal.Resolution != monitor.ResolutionRevisedNotBreached {
		t.Fatalf("as of now = %+v, %v", after.Signal, err)
	}
	if n := len(after.Observations); n != 3 || after.Observations[n-1].Breached || after.Observations[n-1].RevisedAt == nil ||
		after.Observations[0].RevisedAt != nil {
		t.Fatalf("as of now observations = %+v", after.Observations)
	}
	// The pre-revision values are exposed with the revision: the corrected
	// window was first evaluated as breached. As of a time before the
	// revision, neither revised_at nor original_* is shown.
	if o := after.Observations[len(after.Observations)-1]; o.OriginalBreached == nil || !*o.OriginalBreached || o.OriginalObserved == nil ||
		o.OriginalThreshold == nil || (o.Observed != nil && *o.OriginalObserved == *o.Observed) {
		t.Fatalf("revised observation originals = %+v", o)
	}
	if o := before.Observations[0]; o.RevisedAt != nil || o.OriginalBreached != nil || o.OriginalObserved != nil {
		t.Fatalf("as of before the revision shows the revision: %+v", o)
	}
	if o := after.Observations[0]; o.OriginalBreached != nil || o.OriginalObserved != nil {
		t.Fatalf("unrevised observation has originals: %+v", o)
	}
	detail, err := env.svc.GetSignal(monitorAuthor(tenant), tenant, corrected[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if o := detail.Observations[len(detail.Observations)-1]; o.RevisedAt == nil || o.OriginalBreached == nil || !*o.OriginalBreached {
		t.Fatalf("signal detail revised observation = %+v", o)
	}
	// The rising signal: its revised (breached) window and the live normal
	// window that resolved it.
	live, err := env.svc.SignalAsOfForCase(ctx, tenant, sigs[0].ID, env.clock.Now())
	if err != nil || len(live.Observations) != 2 || !live.Observations[1].Breached {
		t.Fatalf("as of now for the live signal = %d observations, %v", len(live.Observations), err)
	}
	if _, err := env.svc.SignalAsOfForCase(ctx, tenant, corrected[0].ID, openedAt.Add(-time.Minute)); monitorCode(err) != "not_found" {
		t.Fatalf("as of before opening = %v", err)
	}
	if _, err := env.svc.SignalAsOfForCase(ctx, uuid.NewString(), corrected[0].ID, env.clock.Now()); monitorCode(err) != "not_found" {
		t.Fatalf("as of in another tenant = %v", err)
	}

	// A spec change restarts the change pointer now: windows evaluated under
	// the old version are never revised.
	seenBefore = env.state(t, tenant, up.ID).RollupChangesSeen
	cur, err := env.svc.Get(monitorAuthor(tenant), tenant, up.ID)
	if err != nil {
		t.Fatal(err)
	}
	changed := cur.Spec
	changed.Threshold = &monitor.ThresholdTest{Operator: ">", Value: 120}
	if _, err := env.svc.Update(monitorAuthor(tenant), tenant, up.ID, MonitorCommand{Name: cur.Name, Spec: changed, ExpectedVersion: cur.Version}); err != nil {
		t.Fatal(err)
	}
	if st := env.state(t, tenant, up.ID); st.RollupChangesSeen.Before(seenBefore) || st.ReviseFrom != nil {
		t.Fatalf("change pointer after a spec change = %+v", st)
	}
}

// unavailableChangesSource reports that ingestion exposes no
// last_changed_at (ingestion 000010 not applied).
type unavailableChangesSource struct{ ports.MonitorSourceReader }

func (unavailableChangesSource) RollupChanges(context.Context, string, string, int32, time.Time, time.Duration, time.Time, time.Time,
	int) (ports.MonitorRollupChanges, error) {
	return ports.MonitorRollupChanges{}, ports.ErrMonitorRollupChangesUnavailable
}

// The change poll is bounded: a limit reached across several transactions
// consumes through the last complete timestamp; one transaction above the
// limit is consumed whole and reported as an overflow. Without the ingestion
// column the engine evaluates as before and skips revisions.
func TestIntegrationMonitorRollupChangePoll(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	otherDef := env.seedDef(t, other, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for g := 0; g < 6; g++ {
		for h := t0; h.Before(t0.Add(4 * time.Hour)); h = h.Add(time.Hour) {
			b.add(monitor.Resolution1h, "g"+string(rune('a'+g)), "", h, 10)
		}
	}
	env.seedBuckets(t, tenant, def, b)
	env.seedBuckets(t, other, otherDef, b)
	var base time.Time
	if err := env.pool.QueryRow(ctx, `SELECT now() - interval '1 hour'`).Scan(&base); err != nil {
		t.Fatal(err)
	}
	stamp := func(tenant, def string, group string, at time.Time) {
		execOrFatal(t, env.pool, `UPDATE core_ingestion.rollup_buckets SET last_changed_at = $4 WHERE tenant_id = $1 AND definition_id = $2
			AND group_value = $3`, tenant, def, group, at)
	}
	// Six groups x four hourly buckets, every group's buckets in its own
	// transaction (distinct timestamps); the other tenant's changes are newer
	// and never read.
	for g := 0; g < 6; g++ {
		stamp(tenant, def, "g"+string(rune('a'+g)), base.Add(time.Duration(g)*time.Second))
		stamp(other, otherDef, "g"+string(rune('a'+g)), base.Add(time.Minute))
	}
	src := env.engine.Evaluator.Source
	all, err := src.RollupChanges(ctx, tenant, def, monitor.Resolution1h, base.Add(-time.Second), 0, t0, t0.Add(4*time.Hour), 1000)
	if err != nil || all.Scanned != 24 || all.More || all.Overflow || all.EarliestBucket == nil || !all.EarliestBucket.Equal(t0) {
		t.Fatalf("unbounded poll = %+v, %v", all, err)
	}
	// Ten rows: groups a, b (8 rows) and two of group c's four.
	part, err := src.RollupChanges(ctx, tenant, def, monitor.Resolution1h, base.Add(-time.Second), 0, t0.Add(2*time.Hour), t0.Add(4*time.Hour), 10)
	if err != nil || part.Scanned != 10 || !part.More || part.Overflow || !part.Through.Equal(base.Add(2*time.Second-time.Microsecond)) ||
		part.EarliestBucket == nil || !part.EarliestBucket.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("bounded poll = %+v, %v", part, err)
	}
	rest, err := src.RollupChanges(ctx, tenant, def, monitor.Resolution1h, part.Through, 0, t0, t0.Add(4*time.Hour), 1000)
	if err != nil || rest.Scanned != 16 || rest.More {
		t.Fatalf("next poll = %+v, %v (group c is re-read whole)", rest, err)
	}
	// One transaction above the limit (a rebuild).
	execOrFatal(t, env.pool, `UPDATE core_ingestion.rollup_buckets SET last_changed_at = $3 WHERE tenant_id = $1 AND definition_id = $2`,
		tenant, def, base.Add(10*time.Second))
	over, err := src.RollupChanges(ctx, tenant, def, monitor.Resolution1h, base.Add(9*time.Second), 0, t0, t0.Add(4*time.Hour), 10)
	if err != nil || !over.More || !over.Overflow || !over.Through.Equal(base.Add(10*time.Second)) {
		t.Fatalf("overflow poll = %+v, %v", over, err)
	}
	// The margin: changes newer than now() - margin are not read.
	if m, err := src.RollupChanges(ctx, tenant, def, monitor.Resolution1h, base.Add(9*time.Second), 2*time.Hour, t0, t0.Add(4*time.Hour), 10); err != nil ||
		m.Scanned != 0 {
		t.Fatalf("poll inside the margin = %+v, %v", m, err)
	}

	// Without ingestion's column the monitor evaluates and skips revisions.
	env.engine.Evaluator.Source = unavailableChangesSource{src}
	m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "no_change_feed", Spec: countSpec(def, ">", 100)})
	if err != nil {
		t.Fatal(err)
	}
	before := env.state(t, tenant, m.ID)
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	st := env.state(t, tenant, m.ID)
	if len(env.evaluations(t, tenant, m.ID)) != 1 || st.ConsecutiveFailures != 0 || !st.RollupChangesSeen.Equal(before.RollupChangesSeen) {
		t.Fatalf("run without the change feed: state %+v", st)
	}
}

func TestIntegrationMonitorLateDecisionsCountedOnceAndRevised(t *testing.T) {
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, now)
	ctx := context.Background()
	tenant := uuid.NewString()
	scenario, iteration := uuid.NewString(), uuid.NewString()
	execOrFatal(t, env.pool, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Monitors',$2,'active',now(),now())`,
		tenant, "mon_"+strings.ReplaceAll(tenant, "-", ""))
	execOrFatal(t, env.pool, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payouts','transactions',now(),now())`, scenario, tenant)
	execOrFatal(t, env.pool, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iteration, scenario, tenant)
	insertDecision := `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at)
		VALUES(gen_random_uuid(), $1, $2, $3, 'o-' || gen_random_uuid(), 'transactions', 'decline', $4)`
	// Backfill: two declines before the cursor exists.
	for i := 0; i < 2; i++ {
		execOrFatal(t, env.pool, insertDecision, tenant, scenario, iteration, now.Add(-10*time.Minute))
	}

	spec := monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceDecisionCounts}, GroupBy: monitor.GroupByNone,
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount, Filter: &monitor.Filter{Outcomes: []string{"decline"}}},
		Window: monitor.Window{Minutes: 15, StepMinutes: 15}, Threshold: &monitor.ThresholdTest{Operator: ">=", Value: 3},
		Confirmation: monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 2}}
	m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "decline_burst", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	var feedFrom time.Time
	if err := env.pool.QueryRow(ctx, `SELECT feed_from FROM core.monitor_decision_count_cursors WHERE tenant_id = $1`, tenant).Scan(&feedFrom); err != nil ||
		!feedFrom.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("feed_from = %s, %v", feedFrom, err)
	}
	// Two declines after feed_from, committed at once: captured by the trigger.
	for i := 0; i < 2; i++ {
		execOrFatal(t, env.pool, insertDecision, tenant, scenario, iteration, now.Add(10*time.Minute))
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_decision_count_feed WHERE tenant_id = $1`, tenant); n != 2 {
		t.Fatalf("feed rows = %d", n)
	}
	// A third decline is created at +12m in a transaction that commits only
	// after the aggregator has passed that time.
	slow, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Rollback(ctx) }()
	if _, err := slow.Exec(ctx, insertDecision, tenant, scenario, iteration, now.Add(12*time.Minute)); err != nil {
		t.Fatal(err)
	}

	env.clock.Set(now.Add(30 * time.Minute))
	aggCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	n, err := env.engine.AggregateDecisionCounts(aggCtx) // must not wait for the open transaction
	cancel()
	if err != nil || n != 4 {
		t.Fatalf("first aggregation = %d, %v", n, err)
	}
	cov, _, _ := env.source.DecisionCoverage(ctx, tenant)
	if !cov.CompleteThrough.Equal(now.Add(25 * time.Minute)) {
		t.Fatalf("complete_through = %s", cov.CompleteThrough)
	}
	env.runDue(t)
	evals := env.evaluations(t, tenant, m.ID)
	if len(evals) != 1 || !evals[0].WindowEnd.Equal(now.Add(15*time.Minute)) || evals[0].GroupsBreached != 0 {
		t.Fatalf("evaluations before the late commit = %+v", evals)
	}

	if err := slow.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := env.engine.AggregateDecisionCounts(ctx); err != nil || n != 1 {
		t.Fatalf("late aggregation = %d, %v", n, err)
	}
	if again, err := env.engine.AggregateDecisionCounts(ctx); err != nil || again != 0 {
		t.Fatalf("third aggregation = %d, %v", again, err)
	}
	if total := countMonitorRows(t, env.pool, `SELECT COALESCE(SUM(decisions), 0)::int FROM core.monitor_decision_counts WHERE tenant_id = $1`, tenant); total != 5 {
		t.Fatalf("counted %d decisions, want 5 (each exactly once)", total)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_decision_count_changes WHERE tenant_id = $1 AND seq = 1
		AND bucket_from = $2 AND bucket_to = $3 AND decisions = 1`, tenant, now, now.Add(15*time.Minute)); n != 1 {
		t.Fatal("late fold not recorded in the change log")
	}

	env.clock.Set(now.Add(31 * time.Minute))
	env.runDue(t)
	evals = env.evaluations(t, tenant, m.ID)
	if len(evals) != 1 || evals[0].Revision == nil || evals[0].Revision.Reason != monitor.RevisionLateDecisions || evals[0].Revision.SignalsOpened != 1 {
		t.Fatalf("late-decision revision = %+v", evals)
	}
	sigs := env.signals(t, tenant, m.ID, monitor.SignalKindDetection)
	if len(sigs) != 1 || sigs[0].State != monitor.SignalStateOpen || *sigs[0].Observed != 3 {
		t.Fatalf("signals after revision = %+v", sigs)
	}
	if st := env.state(t, tenant, m.ID); st.DecisionChangeSeen != 1 || st.ReviseFrom != nil {
		t.Fatalf("change cursor = %d, revise_from %v", st.DecisionChangeSeen, st.ReviseFrom)
	}

	// Concurrency: decisions committed by parallel transactions while the
	// aggregator runs are each counted once.
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := env.pool.Exec(ctx, insertDecision, tenant, scenario, iteration, now.Add(20*time.Minute)); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, err := env.engine.AggregateDecisionCounts(ctx); err != nil {
				errs <- err
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if _, err := env.engine.AggregateDecisionCounts(ctx); err != nil {
		t.Fatal(err)
	}
	if total := countMonitorRows(t, env.pool, `SELECT COALESCE(SUM(decisions), 0)::int FROM core.monitor_decision_counts WHERE tenant_id = $1`, tenant); total != 45 {
		t.Fatalf("counted %d decisions after the concurrent burst, want 45", total)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_decision_count_feed WHERE tenant_id = $1`, tenant); n != 0 {
		t.Fatalf("feed not drained: %d", n)
	}
	// Tenants without a decision_counts monitor get no feed rows.
	quiet := uuid.NewString()
	execOrFatal(t, env.pool, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Quiet',$2,'active',now(),now())`,
		quiet, "q_"+strings.ReplaceAll(quiet, "-", ""))
	qs, qi := uuid.NewString(), uuid.NewString()
	execOrFatal(t, env.pool, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payouts','transactions',now(),now())`, qs, quiet)
	execOrFatal(t, env.pool, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, qi, qs, quiet)
	execOrFatal(t, env.pool, insertDecision, quiet, qs, qi, now.Add(20*time.Minute))
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_decision_count_feed WHERE tenant_id = $1`, quiet); n != 0 {
		t.Fatalf("feed rows for a tenant without a cursor: %d", n)
	}
}

// TestIntegrationMonitorHardeningMigrationRollback reverts 000044 on a
// database holding monitor data and applies it again.
func TestIntegrationMonitorHardeningMigrationRollback(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "rollback_probe", Spec: countSpec(def, ">", 100)})
	if err != nil {
		t.Fatal(err)
	}
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "migrations", "metadata")
	apply := func(name string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		execOrFatal(t, env.pool, string(raw))
	}
	apply("000044_monitor_hardening.down.sql")
	for _, probe := range []string{
		`SELECT count(*)::int FROM pg_trigger WHERE tgname = 'monitor_decision_count_capture'`,
		`SELECT count(*)::int FROM information_schema.tables WHERE table_schema = 'core' AND table_name IN
			('monitor_replay_jobs','monitor_replay_windows','monitor_replay_events','monitor_decision_count_feed','monitor_decision_count_changes','monitor_evaluation_revisions')`,
		`SELECT count(*)::int FROM information_schema.columns WHERE table_schema = 'core' AND table_name = 'monitor_states' AND column_name = 'rollup_changes_seen'`,
	} {
		if n := countMonitorRows(t, env.pool, probe); n != 0 {
			t.Fatalf("after down: %s = %d", probe, n)
		}
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitors WHERE id = $1`, m.ID); n != 1 {
		t.Fatal("down migration lost a monitor")
	}
	apply("000044_monitor_hardening.up.sql")
	// Existing monitors consume rollup changes from the re-apply on.
	var seen, applied time.Time
	if err := env.pool.QueryRow(context.Background(), `SELECT rollup_changes_seen, now() FROM core.monitor_states WHERE monitor_id = $1`, m.ID).
		Scan(&seen, &applied); err != nil || seen.After(applied) || applied.Sub(seen) > time.Minute {
		t.Fatalf("rollup_changes_seen after re-apply = %s (now %s), %v", seen, applied, err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM pg_trigger WHERE tgname = 'monitor_decision_count_capture'`); n != 1 {
		t.Fatal("trigger missing after re-apply")
	}
}
