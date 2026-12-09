package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
)

// All tests in this file require DECISION_ENGINE_TEST_DATABASE_URL and run in
// a freshly created disposable database (see riskIntegrationPool). They drive
// the real store, source reader (ingestion's _v1 views), service and engine;
// River is replaced by direct calls to the same entry points its workers use.

type monitorClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *monitorClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *monitorClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

type enqueueFunc func(ctx context.Context, tx pgx.Tx, claims []ports.MonitorClaim) error

func (f enqueueFunc) EnqueueTx(ctx context.Context, tx pgx.Tx, claims []ports.MonitorClaim) error {
	return f(ctx, tx, claims)
}

type fakeMonitorIntake struct {
	mu       sync.Mutex
	payloads []MonitorDeliveryPayload
	err      error
	caseID   string
}

func (f *fakeMonitorIntake) DeliverMonitorSignal(_ context.Context, tenantID string, payload []byte) (ports.MonitorCaseIntakeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return ports.MonitorCaseIntakeResult{}, f.err
	}
	var p MonitorDeliveryPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureRejected, Message: err.Error()}
	}
	if p.TenantID != tenantID {
		return ports.MonitorCaseIntakeResult{}, &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureRejected, Message: "tenant mismatch"}
	}
	f.payloads = append(f.payloads, p)
	return ports.MonitorCaseIntakeResult{CaseID: f.caseID}, nil
}

func (f *fakeMonitorIntake) received() []MonitorDeliveryPayload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]MonitorDeliveryPayload(nil), f.payloads...)
}

// failingMonitorSource fails every bucket read of one definition (per-monitor
// failure isolation).
type failingMonitorSource struct {
	ports.MonitorSourceReader
	definitionID string
}

func (f failingMonitorSource) RollupGroups(ctx context.Context, tenantID, definitionID string, resolution int32, after string, limit int) ([]string, error) {
	if definitionID == f.definitionID {
		return nil, errors.New("simulated source failure")
	}
	return f.MonitorSourceReader.RollupGroups(ctx, tenantID, definitionID, resolution, after, limit)
}

type monitorEnv struct {
	pool    *pgxpool.Pool
	clock   *monitorClock
	store   storepostgres.MonitorStore
	source  storepostgres.MonitorSourceReader
	svc     MonitorService
	engine  MonitorEngine
	intake  *fakeMonitorIntake
	replays *recordingReplayEnqueuer
	runner  MonitorReplayRunner
}

// recordingReplayEnqueuer stands in for River: it records the submitted
// job ids (inside the submitting transaction) for the test to run.
type recordingReplayEnqueuer struct {
	mu   sync.Mutex
	jobs []string
	err  error
}

func (r *recordingReplayEnqueuer) EnqueueReplayTx(_ context.Context, _ pgx.Tx, _ string, jobID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.jobs = append(r.jobs, jobID)
	return nil
}

// replayOutcome is a finished replay job with all its windows and events.
type replayOutcome struct {
	monitor.ReplaySummary
	Job     MonitorReplayJobView
	Windows []monitor.ReplayWindow
	Events  []monitor.ReplayEvent
}

// runReplayJob runs a submitted job to completion through the runner (as
// the River worker does) and reads its pages.
func (e *monitorEnv) runReplayJob(ctx context.Context, tenant string, job MonitorReplayJobView) (replayOutcome, error) {
	for attempt := 1; attempt <= 3; attempt++ {
		retry, err := e.runner.Run(context.Background(), tenant, job.ID, attempt, 3)
		if err != nil {
			return replayOutcome{}, err
		}
		if retry == nil {
			break
		}
	}
	got, err := e.svc.GetReplayJob(ctx, tenant, job.ID)
	if err != nil {
		return replayOutcome{}, err
	}
	if got.Status != monitor.ReplaySucceeded || got.Result == nil {
		return replayOutcome{}, fmt.Errorf("replay job ended %s: %+v", got.Status, got.Error)
	}
	out := replayOutcome{ReplaySummary: *got.Result, Job: got}
	for page := (ports.MonitorPage{Limit: 200}); ; {
		items, next, err := e.svc.ListReplayWindows(ctx, tenant, job.ID, page)
		if err != nil {
			return replayOutcome{}, err
		}
		out.Windows = append(out.Windows, items...)
		if next == "" {
			break
		}
		page.After = next
	}
	for page := (ports.MonitorPage{Limit: 200}); ; {
		items, next, err := e.svc.ListReplayEvents(ctx, tenant, job.ID, page)
		if err != nil {
			return replayOutcome{}, err
		}
		out.Events = append(out.Events, items...)
		if next == "" {
			break
		}
		page.After = next
	}
	return out, nil
}

// replay submits and runs a replay of a saved monitor.
func (e *monitorEnv) replay(ctx context.Context, tenant, monitorID string, cmd MonitorReplayCommand) (replayOutcome, error) {
	job, _, err := e.svc.SubmitReplay(ctx, tenant, monitorID, cmd, "")
	if err != nil {
		return replayOutcome{}, err
	}
	return e.runReplayJob(ctx, tenant, job)
}

// dryRun submits and runs a dry run.
func (e *monitorEnv) dryRun(ctx context.Context, tenant string, cmd MonitorReplayCommand) (replayOutcome, error) {
	job, _, err := e.svc.SubmitDryRun(ctx, tenant, cmd, "")
	if err != nil {
		return replayOutcome{}, err
	}
	return e.runReplayJob(ctx, tenant, job)
}

func newMonitorEnv(t *testing.T, start time.Time) *monitorEnv {
	t.Helper()
	pool, _ := riskIntegrationPool(t)
	return newMonitorEnvOn(pool, start)
}

// newMonitorEnvOn builds the environment on an already migrated disposable
// database.
func newMonitorEnvOn(pool *pgxpool.Pool, start time.Time) *monitorEnv {
	clock := &monitorClock{now: start.UTC()}
	store := storepostgres.NewMonitorStore(pool)
	source := storepostgres.NewMonitorSourceReader(pool)
	evaluator := MonitorWindowEvaluator{Source: source}
	intake := &fakeMonitorIntake{caseID: uuid.NewString()}
	replays := &recordingReplayEnqueuer{}
	return &monitorEnv{pool: pool, clock: clock, store: store, source: source, intake: intake, replays: replays,
		runner: MonitorReplayRunner{Store: store, Evaluator: evaluator, Clock: clock, Config: DefaultMonitorReplayConfig(),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		svc: MonitorService{Tx: storepostgres.NewTransactionManager(pool), Store: store, Source: source, IDs: uuidGeneratorForTest{},
			Clock: clock, Evaluator: evaluator, Replays: replays, Metrics: NewMonitorMetrics(store)},
		engine: MonitorEngine{Store: store, Evaluator: evaluator, IDs: uuidGeneratorForTest{}, Clock: clock, Intake: intake,
			Config: DefaultMonitorEngineConfig(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
}

func monitorAuthor(tenant string) context.Context {
	return humanCtx(tenant, "analyst-1", CapabilityMonitorsRead, CapabilityMonitorsWrite)
}

func monitorCode(err error) string {
	if me, ok := IsMonitorError(err); ok {
		return me.Code
	}
	return ""
}

func (e *monitorEnv) seedDef(t *testing.T, tenant, id, table, groupField, partitionField, purpose string) string {
	t.Helper()
	if id == "" {
		id = uuid.NewString()
	}
	execOrFatal(t, e.pool, `INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field,
		value_type, model_version, status, purpose, partition_field) VALUES ($1, $2, $3, $4, 'created_at', 'amount', 'float', 'v1', 'ready', $5, $6)`,
		tenant, id, table, groupField, purpose, partitionField)
	return id
}

type monitorBucketKey struct {
	res       int32
	group     string
	partition string
	start     int64
}

// monitorBuckets accumulates rollup bucket rows (as ingestion would fold them).
type monitorBuckets map[monitorBucketKey]int64

func (b monitorBuckets) add(res int32, group, partition string, at time.Time, n int64) {
	start := at.UTC().Truncate(time.Duration(res) * time.Second)
	b[monitorBucketKey{res, group, partition, start.UnixNano()}] += n
}

// event adds n records at the 15-minute, hourly and daily resolutions.
func (b monitorBuckets) event(group, partition string, at time.Time, n int64) {
	for _, res := range []int32{monitor.Resolution15m, monitor.Resolution1h, monitor.Resolution1d} {
		b.add(res, group, partition, at, n)
	}
}

func (e *monitorEnv) seedBuckets(t *testing.T, tenant, def string, b monitorBuckets) {
	t.Helper()
	rows := make([][]any, 0, len(b))
	for k, n := range b {
		rows = append(rows, []any{uuid.MustParse(tenant), uuid.MustParse(def), k.res, k.group, time.Unix(0, k.start).UTC(), k.partition, n, n, n * 10})
	}
	if _, err := e.pool.CopyFrom(context.Background(), pgx.Identifier{"core_ingestion", "rollup_buckets"},
		[]string{"tenant_id", "definition_id", "resolution", "group_value", "bucket_start", "partition_value", "rows", "value_count", "value_sum"},
		pgx.CopyFromRows(rows)); err != nil {
		t.Fatalf("seed buckets: %v", err)
	}
}

// runDue drives the engine as the River jobs would: schedule (lease) due
// monitors, then run each claimed evaluation, until nothing is due.
func runMonitorsDue(ctx context.Context, engine MonitorEngine) (int, []error) {
	total := 0
	var errs []error
	for i := 0; i < 1000; i++ {
		var claims []ports.MonitorClaim
		n, err := engine.ScheduleDue(ctx, enqueueFunc(func(_ context.Context, _ pgx.Tx, c []ports.MonitorClaim) error {
			claims = append(claims, c...)
			return nil
		}))
		if err != nil {
			return total, append(errs, err)
		}
		if n == 0 {
			return total, errs
		}
		for _, c := range claims {
			if err := engine.RunMonitor(ctx, c); err != nil {
				errs = append(errs, err)
			}
		}
		total += n
	}
	return total, append(errs, errors.New("monitors never settled"))
}

func (e *monitorEnv) runDue(t *testing.T) int {
	t.Helper()
	n, errs := runMonitorsDue(context.Background(), e.engine)
	if len(errs) > 0 {
		t.Fatalf("run due monitors: %v", errs)
	}
	return n
}

func (e *monitorEnv) evaluations(t *testing.T, tenant, monitorID string) []monitor.Evaluation {
	t.Helper()
	items, _, err := e.store.ListEvaluations(context.Background(), tenant, monitorID, ports.MonitorPage{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].WindowEnd.Before(items[j].WindowEnd) })
	return items
}

func (e *monitorEnv) signals(t *testing.T, tenant, monitorID, kind string) []monitor.Signal {
	t.Helper()
	items, _, err := e.store.ListSignals(context.Background(), tenant, ports.MonitorSignalFilter{MonitorID: monitorID, Kind: kind}, ports.MonitorPage{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func (e *monitorEnv) openOperational(t *testing.T, tenant, monitorID, code string) bool {
	t.Helper()
	for _, s := range e.signals(t, tenant, monitorID, monitor.SignalKindOperational) {
		if s.Code == code && s.State == monitor.SignalStateOpen {
			return true
		}
	}
	return false
}

func (e *monitorEnv) state(t *testing.T, tenant, monitorID string) monitor.State {
	t.Helper()
	w, err := e.store.Get(context.Background(), tenant, monitorID)
	if err != nil {
		t.Fatal(err)
	}
	return w.State
}

func (e *monitorEnv) deliverAll(t *testing.T) {
	t.Helper()
	for i := 0; i < 50; i++ {
		n, err := e.engine.DeliverCaseSignals(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	t.Fatal("deliveries never drained")
}

func countMonitorRows(t *testing.T, pool *pgxpool.Pool, stmt string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), stmt, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	return n
}

func replayEvents(res replayOutcome) []string {
	out := make([]string, 0, len(res.Events))
	for _, e := range res.Events {
		out = append(out, fmt.Sprintf("%s %s %s", e.Action, e.GroupKey, e.WindowEnd.UTC().Format("01-02T15:04")))
	}
	return out
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func countSpec(def string, op string, value float64) monitor.Spec {
	return monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceRollup, RollupDefinitionID: def},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, Window: monitor.Window{Minutes: 60, StepMinutes: 60},
		Threshold: &monitor.ThresholdTest{Operator: op, Value: value}}
}

// --- change point --------------------------------------------------------------

func TestIntegrationMonitorChangePointShiftFiresOnceUpdatesAndResolves(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC) // Monday
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "card_payments", "merchant_id", "", "aggregate")

	// Nine weeks of hourly counts with a weekly season (Friday 18:00-21:00 is
	// ten times busier) and small week-to-week noise; merchant_a shifts from
	// about 20 to 150 per hour for the four hours starting t0+1h.
	b := monitorBuckets{}
	for h := t0.Add(-9 * monitor.Week); h.Before(t0.Add(12 * time.Hour)); h = h.Add(time.Hour) {
		week := int64(t0.Sub(h) / monitor.Week)
		for _, g := range []string{"merchant_a", "merchant_b"} {
			n := 20 + week%3
			if h.Weekday() == time.Friday && h.Hour() >= 18 && h.Hour() < 21 {
				n = 200 + 4*(week%3)
			}
			if g == "merchant_a" && !h.Before(t0.Add(time.Hour)) && h.Before(t0.Add(5*time.Hour)) {
				n = 150
			}
			b.add(monitor.Resolution1h, g, "", h, n)
		}
	}
	env.seedBuckets(t, tenant, def, b)

	inbox := uuid.NewString()
	spec := monitor.Spec{Kind: monitor.KindChangePoint, Source: monitor.Source{Type: monitor.SourceRollup, RollupDefinitionID: def},
		Metric:       monitor.Metric{Aggregate: monitor.AggregateCount},
		ChangePoint:  &monitor.ChangePointTest{BaselineWeeks: 8, ZThreshold: 4, Direction: monitor.DirectionUp},
		Confirmation: monitor.Confirmation{ConsecutiveWindows: 2, ResolveAfterWindows: 3, UpdateCooldownMinutes: 120},
		Case:         &monitor.CaseRouting{InboxID: inbox}}
	created, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "merchant_volume_shift", Severity: "high", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if !created.State.Watermark.Equal(t0) || !created.State.NextDueAt.Equal(t0.Add(time.Hour+5*time.Minute)) {
		t.Fatalf("start state = %+v", created.State)
	}
	id := created.ID

	// Settle delay: nothing is evaluated before window end + settle.
	env.clock.Set(t0.Add(time.Hour + 4*time.Minute))
	if n := env.runDue(t); n != 0 || len(env.evaluations(t, tenant, id)) != 0 {
		t.Fatalf("evaluated before settle: runs %d", n)
	}
	for h := 1; h <= 10; h++ {
		env.clock.Set(t0.Add(time.Duration(h)*time.Hour + 5*time.Minute))
		env.runDue(t)
	}
	evals := env.evaluations(t, tenant, id)
	if len(evals) != 10 {
		t.Fatalf("evaluations = %d, want 10 (one per window)", len(evals))
	}
	for i, e := range evals {
		if !e.WindowEnd.Equal(t0.Add(time.Duration(i+1)*time.Hour)) || e.Outcome != monitor.OutcomeEvaluated || e.GroupsEvaluated != 2 {
			t.Fatalf("evaluation %d = %+v", i, e)
		}
	}
	if evals[1].GroupsBreached != 1 || evals[1].SignalsOpened != 0 || evals[2].SignalsOpened != 1 || evals[7].SignalsResolved != 1 {
		t.Fatalf("streak/open/resolve windows wrong: %+v", evals)
	}

	detections := env.signals(t, tenant, id, monitor.SignalKindDetection)
	if len(detections) != 1 {
		t.Fatalf("detection signals = %d, want exactly one", len(detections))
	}
	sig := detections[0]
	if sig.GroupKey != "merchant_a" || sig.State != monitor.SignalStateResolved || sig.Resolution != monitor.ResolutionReturnedToNormal ||
		sig.WindowsBreached != 3 || !sig.FirstWindowEnd.Equal(t0.Add(3*time.Hour)) || !sig.LastBreachWindowEnd.Equal(t0.Add(5*time.Hour)) ||
		*sig.PeakObserved != 150 {
		t.Fatalf("signal = %+v", sig)
	}
	detail, err := env.svc.GetSignal(monitorAuthor(tenant), tenant, sig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Observations) != 6 { // open, 2 updates, 3 normal (the last resolves)
		t.Fatalf("observations = %d", len(detail.Observations))
	}
	breached, err := env.store.BreachedWindows(ctx, tenant, id, t0, t0.Add(12*time.Hour))
	if err != nil || len(breached["merchant_a"]) != 4 || len(breached["merchant_b"]) != 0 {
		t.Fatalf("breached windows recorded for baseline exclusion = %v, %v", breached, err)
	}

	// Outbox: opened, one update (the cool-down of 120 minutes skips t0+4h),
	// resolved; delivered in sequence order, one at a time per signal.
	if len(detail.Deliveries) != 3 {
		t.Fatalf("deliveries = %+v", detail.Deliveries)
	}
	env.deliverAll(t)
	got := env.intake.received()
	if len(got) != 3 || got[0].Event != monitor.DeliveryOpened || got[1].Event != monitor.DeliveryUpdated || got[2].Event != monitor.DeliveryResolved ||
		got[0].Sequence != 1 || got[1].Sequence != 2 || got[2].Sequence != 3 {
		t.Fatalf("intake received %+v", got)
	}
	if got[0].Case.InboxID != inbox || got[0].Case.Title != "Monitor merchant_volume_shift: merchant_a" || got[0].Evidence.Test != "robust_z_same_hour_of_week" ||
		*got[0].Evidence.Observed != 150 || got[0].Signal.GroupField != "merchant_id" || !got[1].Evidence.WindowEnd.Equal(t0.Add(5*time.Hour)) {
		t.Fatalf("opened payload = %+v", got[0])
	}
	sig, err = env.store.GetSignal(ctx, tenant, sig.ID)
	if err != nil || sig.CaseID == nil || *sig.CaseID != env.intake.caseID {
		t.Fatalf("signal case link = %v, %v", sig.CaseID, err)
	}
	if n, _ := env.engine.DeliverCaseSignals(ctx); n != 0 || len(env.intake.received()) != 3 {
		t.Fatal("delivered twice")
	}

	t.Run("replay reproduces the engine", func(t *testing.T) {
		res, err := env.replay(monitorAuthor(tenant), tenant, id, MonitorReplayCommand{From: t0, To: t0.Add(10 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"open merchant_a 11-30T09:00", "update merchant_a 11-30T10:00", "update merchant_a 11-30T11:00", "resolve merchant_a 11-30T14:00"}
		if !sameStrings(replayEvents(res), want) || res.SignalsOpened != 1 || res.SignalsUpdated != 2 || res.SignalsResolved != 1 {
			t.Fatalf("replay events = %v", replayEvents(res))
		}
		if res.Events[0].CaseDelivery != true || res.Events[1].CaseDelivery != false || res.Events[2].CaseDelivery != true {
			t.Fatalf("replay case deliveries = %+v", res.Events)
		}
	})

	t.Run("seasonal good period does not fire", func(t *testing.T) {
		res, err := env.replay(monitorAuthor(tenant), tenant, id, MonitorReplayCommand{
			From: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 28, 6, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Windows) != 18 || len(res.Events) != 0 || res.SignalsOpened != 0 {
			t.Fatalf("seasonal replay = %d windows, events %v", len(res.Windows), replayEvents(res))
		}
		// The Friday-evening value is ten times the weekly norm but matches its
		// own hour of the week.
		w := monitor.TimeRange{Start: time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 27, 19, 0, 0, 0, time.UTC)}
		report, err := env.svc.Evaluator.Evaluate(ctx, tenant, created.Spec, w, env.clock.Now(), nil, MonitorSourceBounds{})
		if err != nil {
			t.Fatal(err)
		}
		r := report.Series[0].Result
		if *r.Value < 200 || *r.Expected < 200 || r.Breached || r.BaselinePoints != 8 {
			t.Fatalf("Friday evening result = value %v expected %v breached %v points %d", *r.Value, *r.Expected, r.Breached, r.BaselinePoints)
		}
	})
}

func TestIntegrationMonitorChangePointExcludesFiredWindowsFromBaseline(t *testing.T) {
	now := time.Date(2026, 11, 30, 13, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, now)
	ctx := context.Background()
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "logins", "account_id", "", "aggregate")
	window := monitor.TimeRange{Start: time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	// A persistent attack that fired in five of the last eight weeks at this
	// hour must not become the baseline.
	b := monitorBuckets{}
	b.add(monitor.Resolution1h, "acct", "", window.Start, 150)
	attacked := map[int64]bool{}
	for k := 1; k <= 8; k++ {
		at := window.Start.Add(-time.Duration(k) * monitor.Week)
		n := int64(20)
		if k <= 5 {
			n = 150
			attacked[at.UnixNano()] = true
		}
		b.add(monitor.Resolution1h, "acct", "", at, n)
	}
	env.seedBuckets(t, tenant, def, b)
	spec := monitor.Spec{Kind: monitor.KindChangePoint, Source: monitor.Source{Type: monitor.SourceRollup, RollupDefinitionID: def},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, ChangePoint: &monitor.ChangePointTest{BaselineWeeks: 8, MinBaselinePoints: 3}}
	spec.Normalize()
	spec.DefaultPopulation(monitor.PopulationAllActivity)
	if err := spec.Validate(monitor.SourceInfo{Found: true}); err != nil {
		t.Fatal(err)
	}
	without, err := env.svc.Evaluator.Evaluate(ctx, tenant, spec, window, now, nil, MonitorSourceBounds{})
	if err != nil {
		t.Fatal(err)
	}
	if r := without.Series[0].Result; r.Breached || r.BaselinePoints != 8 || *r.Expected != 150 {
		t.Fatalf("without exclusion = %+v", r)
	}
	with, err := env.svc.Evaluator.Evaluate(ctx, tenant, spec, window, now, func(group string, start time.Time) bool {
		return group == "acct" && attacked[start.UnixNano()]
	}, MonitorSourceBounds{})
	if err != nil {
		t.Fatal(err)
	}
	if r := with.Series[0].Result; !r.Breached || r.BaselinePoints != 3 || *r.Expected != 20 {
		t.Fatalf("with exclusion = %+v", r)
	}
}

// --- schedule, settle, late data, catch-up and failures ---------------------------

func TestIntegrationMonitorSettleLateDataCatchUpAndIsolation(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	broken := env.seedDef(t, tenant, "", "refunds", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for h := t0.Add(-24 * time.Hour); h.Before(t0.Add(72 * time.Hour)); h = h.Add(time.Hour) {
		b.add(monitor.Resolution1h, "g1", "", h, 5)
		b.add(monitor.Resolution1h, "g2", "", h, 7)
	}
	env.seedBuckets(t, tenant, def, b)
	env.seedBuckets(t, tenant, broken, b)
	m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "transfer_volume", Spec: countSpec(def, ">", 1000)})
	if err != nil {
		t.Fatal(err)
	}
	failing, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "refund_volume", Spec: countSpec(broken, ">", 1000)})
	if err != nil {
		t.Fatal(err)
	}
	env.engine.Evaluator.Source = failingMonitorSource{MonitorSourceReader: env.source, definitionID: broken}

	// Late data: a captured delta before the window end keeps the window
	// open; no evaluation and no firing on an incomplete bucket.
	execOrFatal(t, env.pool, `INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, event_time, d_rows, d_value_count, d_value_sum)
		VALUES ($1, $2, 'g1', $3, 1, 1, 10)`, tenant, def, t0.Add(30*time.Minute))
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	runMonitorsDue(ctx, env.engine)
	if n := len(env.evaluations(t, tenant, m.ID)); n != 0 {
		t.Fatalf("evaluated with pending deltas: %d", n)
	}
	st := env.state(t, tenant, m.ID)
	if st.WaitingReason != "source_not_settled" || st.WaitingSince == nil || !st.Watermark.Equal(t0) || !st.NextDueAt.Equal(t0.Add(time.Hour+6*time.Minute)) {
		t.Fatalf("waiting state = %+v", st)
	}
	env.clock.Set(t0.Add(time.Hour + 40*time.Minute))
	runMonitorsDue(ctx, env.engine)
	if !env.openOperational(t, tenant, m.ID, monitor.SignalCodeSourceNotSettled) {
		t.Fatal("no source_not_settled signal after the wait alert")
	}
	execOrFatal(t, env.pool, `DELETE FROM core_ingestion.rollup_deltas WHERE tenant_id = $1`, tenant)
	env.clock.Set(t0.Add(time.Hour + 42*time.Minute))
	runMonitorsDue(ctx, env.engine)
	if n := len(env.evaluations(t, tenant, m.ID)); n != 1 {
		t.Fatalf("evaluations after the delta folded = %d", n)
	}
	if env.openOperational(t, tenant, m.ID, monitor.SignalCodeSourceNotSettled) {
		t.Fatal("source_not_settled still open after the window evaluated")
	}

	// Per-monitor isolation: the broken monitor backs off and raises
	// evaluation_failing after three failures; the healthy one is unaffected.
	fst := env.state(t, tenant, failing.ID)
	if fst.ConsecutiveFailures < 1 || fst.LastError == "" || len(env.evaluations(t, tenant, failing.ID)) != 0 {
		t.Fatalf("failing monitor state = %+v", fst)
	}
	for i := 0; i < 4; i++ {
		env.clock.Set(env.clock.Now().Add(time.Hour))
		runMonitorsDue(ctx, env.engine)
	}
	if fst = env.state(t, tenant, failing.ID); fst.ConsecutiveFailures < 3 || !env.openOperational(t, tenant, failing.ID, monitor.SignalCodeEvaluationFailing) {
		t.Fatalf("failing monitor after retries = %+v", fst)
	}
	if fst.LeaseToken != "" || !fst.NextDueAt.After(env.clock.Now()) {
		t.Fatalf("failed run did not release the lease with a back-off: %+v", fst)
	}
	healthy := len(env.evaluations(t, tenant, m.ID))
	if healthy != 5 { // windows t0+1h..t0+5h
		t.Fatalf("healthy monitor evaluations = %d", healthy)
	}

	// Bounded, resumable catch-up: one run evaluates at most
	// MaxWindowsPerRun windows and asks to continue immediately.
	env.engine.Config.MaxWindowsPerRun = 4
	env.clock.Set(t0.Add(16*time.Hour + 5*time.Minute))
	var claims []ports.MonitorClaim
	if _, err := env.engine.ScheduleDue(ctx, enqueueFunc(func(_ context.Context, _ pgx.Tx, c []ports.MonitorClaim) error {
		claims = append(claims, c...)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	for _, c := range claims {
		if c.MonitorID == m.ID {
			if err := env.engine.RunMonitor(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := len(env.evaluations(t, tenant, m.ID)); n != healthy+4 {
		t.Fatalf("one bounded run evaluated %d windows", n-healthy)
	}
	if st := env.state(t, tenant, m.ID); !st.NextDueAt.Equal(env.clock.Now()) || st.LeaseToken != "" {
		t.Fatalf("bounded run state = %+v", st)
	}
	runMonitorsDue(ctx, env.engine)
	if n := len(env.evaluations(t, tenant, m.ID)); n != 16 {
		t.Fatalf("after catch-up evaluations = %d, want 16", n)
	}

	// Downtime longer than MaxCatchUp: the gap is recorded as skipped_gap
	// with a windows_skipped signal and evaluation resumes at the newest window.
	env.clock.Set(t0.Add(16*time.Hour + 30*time.Hour + 5*time.Minute))
	runMonitorsDue(ctx, env.engine)
	evals := env.evaluations(t, tenant, m.ID)
	if len(evals) != 18 {
		t.Fatalf("after downtime evaluations = %d", len(evals))
	}
	gap, last := evals[16], evals[17]
	if gap.Outcome != monitor.OutcomeSkippedGap || !gap.WindowStart.Equal(t0.Add(16*time.Hour)) || !gap.WindowEnd.Equal(t0.Add(45*time.Hour)) ||
		last.Outcome != monitor.OutcomeEvaluated || !last.WindowEnd.Equal(t0.Add(46*time.Hour)) {
		t.Fatalf("gap %+v last %+v", gap, last)
	}
	if !env.openOperational(t, tenant, m.ID, monitor.SignalCodeWindowsSkipped) {
		t.Fatal("no windows_skipped signal")
	}
}

// --- concurrency and atomicity ---------------------------------------------------

func TestIntegrationMonitorTwoWorkersLeaseFenceAndRollback(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	for h := t0; h.Before(t0.Add(12 * time.Hour)); h = h.Add(time.Hour) {
		for g := 0; g < 20; g++ {
			b.add(monitor.Resolution1h, fmt.Sprintf("m%02d", g), "", h, int64(10+g))
		}
	}
	env.seedBuckets(t, tenant, def, b)
	var ids []string
	for i := 0; i < 6; i++ {
		m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: fmt.Sprintf("volume_%d", i), Spec: countSpec(def, ">=", 25)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}

	// Two workers schedule and evaluate concurrently: each window of each
	// monitor is evaluated exactly once and every breach opens one signal.
	env.clock.Set(t0.Add(6*time.Hour + 5*time.Minute))
	var wg sync.WaitGroup
	errs := make([][]error, 2)
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			_, errs[w] = runMonitorsDue(ctx, env.engine)
		}(w)
	}
	wg.Wait()
	if len(errs[0])+len(errs[1]) > 0 {
		t.Fatalf("worker errors: %v %v", errs[0], errs[1])
	}
	for _, id := range ids {
		evals := env.evaluations(t, tenant, id)
		if len(evals) != 6 {
			t.Fatalf("monitor %s evaluations = %d, want 6", id, len(evals))
		}
		if n := len(env.signals(t, tenant, id, monitor.SignalKindDetection)); n != 5 { // m15..m19 reach 25
			t.Fatalf("monitor %s detection signals = %d", id, n)
		}
	}

	// The same claim run twice at once (a River retry racing the original):
	// the watermark fence lets exactly one commit each window.
	env.clock.Set(t0.Add(7*time.Hour + 5*time.Minute))
	var claims []ports.MonitorClaim
	if _, err := env.engine.ScheduleDue(ctx, enqueueFunc(func(_ context.Context, _ pgx.Tx, c []ports.MonitorClaim) error {
		claims = append(claims, c...)
		return nil
	})); err != nil || len(claims) != len(ids) {
		t.Fatalf("claims = %d, %v", len(claims), err)
	}
	runErrs := make(chan error, 2*len(claims))
	for _, c := range claims {
		for k := 0; k < 2; k++ {
			wg.Add(1)
			go func(c ports.MonitorClaim) {
				defer wg.Done()
				runErrs <- env.engine.RunMonitor(ctx, c)
			}(c)
		}
	}
	wg.Wait()
	close(runErrs)
	for err := range runErrs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids {
		if n := len(env.evaluations(t, tenant, id)); n != 7 {
			t.Fatalf("duplicate run evaluated %d windows", n)
		}
		if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_signals WHERE tenant_id = $1 AND monitor_id = $2 AND kind = 'detection'`, tenant, id); n != 5 {
			t.Fatalf("duplicate run created signals: %d", n)
		}
	}

	// A stale lease token does nothing.
	env.clock.Set(t0.Add(8*time.Hour + 5*time.Minute))
	if err := env.engine.RunMonitor(ctx, ports.MonitorClaim{TenantID: tenant, MonitorID: ids[0], LeaseToken: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if n := len(env.evaluations(t, tenant, ids[0])); n != 7 {
		t.Fatalf("stale lease evaluated: %d", n)
	}

	// Rollback: a window whose outbox row fails rolls back the evaluation,
	// the signal and the watermark together.
	claims = nil
	if _, err := env.engine.ScheduleDue(ctx, enqueueFunc(func(_ context.Context, _ pgx.Tx, c []ports.MonitorClaim) error {
		claims = append(claims, c...)
		return nil
	})); err != nil || len(claims) == 0 {
		t.Fatalf("claims = %d, %v", len(claims), err)
	}
	c := claims[0]
	st := env.state(t, tenant, c.MonitorID)
	end := st.Watermark.Add(time.Hour)
	start := st.Watermark
	sig := monitor.Signal{TenantID: tenant, ID: uuid.NewString(), MonitorID: c.MonitorID, Kind: monitor.SignalKindDetection, Code: monitor.SignalCodeFired,
		GroupKey: "rollback_group", State: monitor.SignalStateOpen, Severity: "medium", SpecVersion: 1, FirstWindowStart: &start, FirstWindowEnd: &end,
		LastWindowEnd: &end, WindowsBreached: 1, DeliverySequence: 1, OpenedAt: env.clock.Now(), UpdatedAt: env.clock.Now()}
	commit := ports.MonitorWindowCommit{TenantID: tenant, MonitorID: c.MonitorID, LeaseToken: c.LeaseToken, SpecVersion: 1,
		ExpectedWatermark: st.Watermark, NewWatermark: end, LeaseUntil: env.clock.Now().Add(10 * time.Minute),
		Evaluation: monitor.Evaluation{WindowStart: start, WindowEnd: end, SpecVersion: 1, Outcome: monitor.OutcomeEvaluated, SignalsOpened: 1,
			EvaluatedAt: env.clock.Now()},
		Streaks: map[string]int{"rollback_group": 1}, InsertSignals: []monitor.Signal{sig},
		Deliveries: []monitor.Delivery{{TenantID: tenant, ID: uuid.NewString(), SignalID: sig.ID, MonitorID: c.MonitorID, Sequence: 1, Event: "bogus",
			Payload: json.RawMessage(`{}`), AvailableAt: env.clock.Now(), CreatedAt: env.clock.Now()}}}
	before := len(env.evaluations(t, tenant, c.MonitorID))
	if err := env.store.CommitWindow(ctx, commit); err == nil {
		t.Fatal("commit with an invalid outbox row succeeded")
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_signals WHERE tenant_id = $1 AND id = $2`, tenant, sig.ID); n != 0 {
		t.Fatal("signal survived the rolled-back window")
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_group_states WHERE tenant_id = $1 AND group_key = 'rollback_group'`, tenant); n != 0 {
		t.Fatal("streak survived the rolled-back window")
	}
	if len(env.evaluations(t, tenant, c.MonitorID)) != before || !env.state(t, tenant, c.MonitorID).Watermark.Equal(st.Watermark) {
		t.Fatal("evaluation or watermark survived the rolled-back window")
	}
	commit.Deliveries[0].Event = monitor.DeliveryOpened
	if err := env.store.CommitWindow(ctx, commit); err != nil {
		t.Fatal(err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND signal_id = $2`, tenant, sig.ID); n != 1 {
		t.Fatalf("signal without its outbox row: %d", n)
	}
	// Exactly once: the same window cannot commit twice.
	if err := env.store.CommitWindow(ctx, commit); !errors.Is(err, storepostgres.ErrMonitorLeaseLost) {
		t.Fatalf("second commit of a window = %v", err)
	}
}

// --- tenants, group cap and case delivery failures -------------------------------

func TestIntegrationMonitorTenantIsolationGroupCapAndDeliveryFailures(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenantA, tenantB := uuid.NewString(), uuid.NewString()
	// The same definition id in both tenants (ids are unique per tenant).
	def := uuid.NewString()
	env.seedDef(t, tenantA, def, "transfers", "merchant_id", "", "aggregate")
	env.seedDef(t, tenantB, def, "transfers", "merchant_id", "", "aggregate")
	a, bb := monitorBuckets{}, monitorBuckets{}
	for _, g := range []string{"a1", "a2", "a3"} {
		a.add(monitor.Resolution1h, g, "", t0, 50)
	}
	bb.add(monitor.Resolution1h, "b1", "", t0, 5)
	env.seedBuckets(t, tenantA, def, a)
	env.seedBuckets(t, tenantB, def, bb)

	inbox := uuid.NewString()
	specA := countSpec(def, ">=", 10)
	specA.MaxGroups = 2
	specA.Case = &monitor.CaseRouting{InboxID: inbox, TitleTemplate: "{severity}: {monitor_name} on {group}"}
	ma, err := env.svc.Create(monitorAuthor(tenantA), tenantA, MonitorCommand{Name: "volume", Severity: "high", Spec: specA})
	if err != nil {
		t.Fatal(err)
	}
	specB := countSpec(def, ">=", 10)
	specB.Case = &monitor.CaseRouting{InboxID: inbox}
	mb, err := env.svc.Create(monitorAuthor(tenantB), tenantB, MonitorCommand{Name: "volume", Spec: specB})
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)

	evA := env.evaluations(t, tenantA, ma.ID)
	if len(evA) != 1 || evA[0].GroupsEvaluated != 2 || !evA[0].GroupsTruncated || evA[0].SignalsOpened != 2 {
		t.Fatalf("tenant A evaluation = %+v", evA)
	}
	if !env.openOperational(t, tenantA, ma.ID, monitor.SignalCodeGroupCapExceeded) {
		t.Fatal("group cap did not raise a signal")
	}
	groups := []string{}
	for _, s := range env.signals(t, tenantA, ma.ID, monitor.SignalKindDetection) {
		groups = append(groups, s.GroupKey)
	}
	sort.Strings(groups)
	if !sameStrings(groups, []string{"a1", "a2"}) {
		t.Fatalf("tenant A signals = %v", groups)
	}
	evB := env.evaluations(t, tenantB, mb.ID)
	if len(evB) != 1 || evB[0].GroupsEvaluated != 1 || evB[0].GroupsBreached != 0 {
		t.Fatalf("tenant B saw tenant A's buckets: %+v", evB)
	}
	if sigs, _, err := env.svc.ListSignals(monitorAuthor(tenantB), tenantB, ports.MonitorSignalFilter{}, ports.MonitorPage{}); err != nil || len(sigs) != 0 {
		t.Fatalf("tenant B signals = %v, %v", sigs, err)
	}

	// Cross-tenant access.
	if _, err := env.svc.Get(monitorAuthor(tenantB), tenantB, ma.ID); monitorCode(err) != "not_found" {
		t.Fatalf("cross-tenant get = %v", err)
	}
	if _, err := env.svc.Get(monitorAuthor(tenantB), tenantA, ma.ID); !isForbidden(err) {
		t.Fatalf("principal of another tenant = %v", err)
	}
	sigA := env.signals(t, tenantA, ma.ID, monitor.SignalKindDetection)[0]
	if _, err := env.svc.GetSignal(monitorAuthor(tenantB), tenantB, sigA.ID); monitorCode(err) != "not_found" {
		t.Fatalf("cross-tenant signal = %v", err)
	}

	// Delivery: a transient failure retries with back-off; a permanent one
	// fails the row and raises case_delivery_failed.
	env.intake.mu.Lock()
	env.intake.err = &ports.MonitorCaseIntakeError{Message: "case-manager unavailable"}
	env.intake.mu.Unlock()
	if n, err := env.engine.DeliverCaseSignals(ctx); err != nil || n != 0 {
		t.Fatalf("transient delivery = %d, %v", n, err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND status = 'pending'
		AND attempts = 1 AND available_at > $2 AND last_error <> ''`, tenantA, env.clock.Now()); n != 2 {
		t.Fatalf("retried deliveries = %d", n)
	}
	env.intake.mu.Lock()
	env.intake.err = &ports.MonitorCaseIntakeError{Class: monitor.DeliveryFailureRejected, Message: "inbox not found"}
	env.intake.mu.Unlock()
	env.clock.Set(env.clock.Now().Add(time.Hour))
	if _, err := env.engine.DeliverCaseSignals(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND status = 'failed'`, tenantA); n != 2 {
		t.Fatalf("failed deliveries = %d", n)
	}
	if !env.openOperational(t, tenantA, ma.ID, monitor.SignalCodeCaseDeliveryFailed) {
		t.Fatal("no case_delivery_failed signal")
	}
	env.intake.mu.Lock()
	env.intake.err = nil
	env.intake.mu.Unlock()
	if n, _ := env.engine.DeliverCaseSignals(ctx); n != 0 {
		t.Fatal("a failed delivery was retried")
	}
}

// --- authoring -----------------------------------------------------------------

func TestIntegrationMonitorAuthoringLifecycle(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
	b := monitorBuckets{}
	b.add(monitor.Resolution1h, "m1", "", t0, 50)
	env.seedBuckets(t, tenant, def, b)
	spec := countSpec(def, ">=", 10)
	spec.Case = &monitor.CaseRouting{InboxID: uuid.NewString()}

	reader := humanCtx(tenant, "viewer", CapabilityMonitorsRead)
	if _, err := env.svc.Create(reader, tenant, MonitorCommand{Name: "volume", Spec: spec}); !isForbidden(err) {
		t.Fatalf("create without monitors:write = %v", err)
	}
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "Bad Name", Spec: spec}); monitorCode(err) != "invalid_request" {
		t.Fatalf("bad name = %v", err)
	}
	unknown := countSpec(uuid.NewString(), ">=", 10)
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "unknown_source", Spec: unknown}); monitorCode(err) != "invalid_request" {
		t.Fatalf("unknown definition = %v", err)
	}
	m, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "volume", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if m.Spec.Confirmation.ResolveAfterWindows != monitor.DefaultResolveAfter || m.Spec.Window.SettleSeconds != monitor.DefaultSettle || m.Version != 1 {
		t.Fatalf("defaults not filled: %+v", m.Spec)
	}
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "volume", Spec: spec}); monitorCode(err) != "name_taken" {
		t.Fatalf("duplicate name = %v", err)
	}
	if list, _, err := env.svc.List(reader, tenant, false, ports.MonitorPage{}); err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}

	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	env.deliverAll(t)
	open := env.signals(t, tenant, m.ID, monitor.SignalKindDetection)
	if len(open) != 1 || open[0].State != monitor.SignalStateOpen {
		t.Fatalf("signals = %+v", open)
	}

	// Update: version check, then a changed spec resolves the open signal
	// (monitor_changed), queues the resolved event for its case and resets
	// streaks; the watermark is kept.
	changed := spec
	changed.Threshold = &monitor.ThresholdTest{Operator: ">=", Value: 1000}
	if _, err := env.svc.Update(monitorAuthor(tenant), tenant, m.ID, MonitorCommand{Name: "volume", Spec: changed, ExpectedVersion: 7}); monitorCode(err) != "version_conflict" {
		t.Fatalf("stale version = %v", err)
	}
	updated, err := env.svc.Update(monitorAuthor(tenant), tenant, m.ID, MonitorCommand{Name: "volume", Spec: changed, ExpectedVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 || updated.State.SpecVersion != 2 || !updated.State.Watermark.Equal(t0.Add(time.Hour)) {
		t.Fatalf("updated = %+v", updated)
	}
	sig, err := env.store.GetSignal(ctx, tenant, open[0].ID)
	if err != nil || sig.State != monitor.SignalStateResolved || sig.Resolution != monitor.ResolutionMonitorChanged {
		t.Fatalf("signal after spec change = %+v, %v", sig, err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*) FROM core.monitor_group_states WHERE tenant_id = $1 AND monitor_id = $2`, tenant, m.ID); n != 0 {
		t.Fatal("streaks survived the spec change")
	}
	env.deliverAll(t)
	got := env.intake.received()
	if len(got) != 2 || got[1].Event != monitor.DeliveryResolved || got[1].Signal.Resolution != monitor.ResolutionMonitorChanged || got[1].Sequence != 2 {
		t.Fatalf("intake = %+v", got)
	}
	// A description-only change does not touch signals.
	if v, err := env.svc.Update(monitorAuthor(tenant), tenant, m.ID, MonitorCommand{Name: "volume", Description: "notes", Spec: changed, ExpectedVersion: 2}); err != nil || v.Version != 3 {
		t.Fatalf("description update = %+v, %v", v, err)
	}

	// Disable, enable (restarts at the current window), archive.
	env.clock.Set(t0.Add(5*time.Hour + 20*time.Minute))
	disabled, err := env.svc.Disable(monitorAuthor(tenant), tenant, m.ID, MonitorStatusCommand{ExpectedVersion: 3})
	if err != nil || disabled.Enabled || disabled.Status != monitor.StatusDisabled {
		t.Fatalf("disable = %+v, %v", disabled, err)
	}
	if n := env.runDue(t); n != 0 {
		t.Fatal("a disabled monitor was scheduled")
	}
	enabled, err := env.svc.Enable(monitorAuthor(tenant), tenant, m.ID, MonitorStatusCommand{ExpectedVersion: 4})
	if err != nil || !enabled.Enabled || !enabled.State.Watermark.Equal(t0.Add(5*time.Hour)) {
		t.Fatalf("enable = %+v, %v", enabled, err)
	}
	archived, err := env.svc.Archive(monitorAuthor(tenant), tenant, m.ID, MonitorStatusCommand{ExpectedVersion: 5})
	if err != nil || archived.Status != monitor.StatusArchived || archived.ArchivedAt == nil || archived.Enabled {
		t.Fatalf("archive = %+v, %v", archived, err)
	}
	if _, err := env.svc.Update(monitorAuthor(tenant), tenant, m.ID, MonitorCommand{Name: "volume", Spec: changed, ExpectedVersion: 6}); monitorCode(err) != "monitor_archived" {
		t.Fatalf("update archived = %v", err)
	}
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "volume", Spec: spec}); err != nil {
		t.Fatalf("archiving did not free the name: %v", err)
	}
	if list, _, _ := env.svc.List(reader, tenant, true, ports.MonitorPage{}); len(list) != 2 {
		t.Fatalf("list with archived = %d", len(list))
	}

	// Replay bounds.
	if _, err := env.dryRun(monitorAuthor(tenant), tenant, MonitorReplayCommand{From: t0, To: t0.Add(time.Hour)}); monitorCode(err) != "invalid_request" {
		t.Fatalf("dry run without spec = %v", err)
	}
	wide := spec
	wide.Window = monitor.Window{Minutes: 15, StepMinutes: 15}
	if _, err := env.dryRun(monitorAuthor(tenant), tenant, MonitorReplayCommand{Spec: &wide, From: t0.Add(-20 * 24 * time.Hour), To: t0}); monitorCode(err) != "invalid_request" {
		t.Fatalf("over-long replay = %v", err)
	}
	if _, err := env.dryRun(reader, tenant, MonitorReplayCommand{Spec: &spec, From: t0, To: t0.Add(time.Hour)}); !isForbidden(err) {
		t.Fatalf("dry run without monitors:write = %v", err)
	}
	sources, err := env.svc.Sources(reader, tenant)
	if err != nil || len(sources.Rollups) != 1 || sources.Rollups[0].ID != def || sources.DecisionCounts != nil {
		t.Fatalf("sources = %+v, %v", sources, err)
	}
}

// --- decision counts -----------------------------------------------------------

func TestIntegrationMonitorDecisionCounts(t *testing.T) {
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, now)
	ctx := context.Background()
	tenant := uuid.NewString()
	scenario, iteration := uuid.NewString(), uuid.NewString()
	execOrFatal(t, env.pool, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Monitors',$2,'active',now(),now())`,
		tenant, "mon_"+strings.ReplaceAll(tenant, "-", ""))
	execOrFatal(t, env.pool, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Payouts','transactions',now(),now())`, scenario, tenant)
	execOrFatal(t, env.pool, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iteration, scenario, tenant)
	// 00:00-06:00: 10 approvals and 2 declines per 15 minutes; 40 declines in 03:00-03:15.
	execOrFatal(t, env.pool, `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at)
		SELECT gen_random_uuid(), $1, $2, $3, 'o' || b || '_' || i, 'transactions', CASE WHEN i < 10 THEN 'approve' ELSE 'decline' END,
		       $4::timestamptz + make_interval(mins => 15 * b) + make_interval(secs => i)
		FROM generate_series(0, 23) b,
		     LATERAL generate_series(0, CASE WHEN b = 12 THEN 49 ELSE 11 END) i`, tenant, scenario, iteration, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))

	spec := monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceDecisionCounts}, GroupBy: monitor.GroupByScenario,
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount, Filter: &monitor.Filter{Outcomes: []string{"decline"}}},
		Window: monitor.Window{Minutes: 15, StepMinutes: 15}, Threshold: &monitor.ThresholdTest{Operator: ">=", Value: 20}}
	if _, err := env.svc.Create(monitorAuthor(tenant), tenant, MonitorCommand{Name: "decline_burst", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	env.engine.Config.DecisionCountBatch = 50
	n, err := env.engine.AggregateDecisionCounts(ctx)
	if err != nil || n != 23*12+50 {
		t.Fatalf("aggregated %d decisions, %v", n, err)
	}
	if again, err := env.engine.AggregateDecisionCounts(ctx); err != nil || again != 0 {
		t.Fatalf("second pass folded %d, %v", again, err)
	}
	if total := countMonitorRows(t, env.pool, `SELECT COALESCE(SUM(decisions), 0)::int FROM core.monitor_decision_counts WHERE tenant_id = $1`, tenant); total != 23*12+50 {
		t.Fatalf("counted %d", total)
	}
	cov, ok, err := env.source.DecisionCoverage(ctx, tenant)
	if err != nil || !ok || !cov.CompleteThrough.Equal(now.Add(-5*time.Minute)) {
		t.Fatalf("coverage = %+v, %v, %v", cov, ok, err)
	}
	res, err := env.dryRun(monitorAuthor(tenant), tenant, MonitorReplayCommand{Spec: &spec,
		From: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"open " + scenario + " 12-02T03:15", "resolve " + scenario + " 12-02T04:00"}; !sameStrings(replayEvents(res), want) {
		t.Fatalf("decision-count replay = %v", replayEvents(res))
	}
}

// --- catalogue rules -------------------------------------------------------------

// loadMonitorFixture reads a catalogue monitor (testdata/monitors, also the
// README examples) and points it at a rollup definition.
func loadMonitorFixture(t *testing.T, file, definitionID string) MonitorCommand {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "monitors", file))
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), "ROLLUP_DEFINITION_ID", definitionID))
	var cmd MonitorCommand
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cmd); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return cmd
}

func TestIntegrationMonitorCatalogueRulesReplay27To30November(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, now)
	tenant := uuid.NewString()
	from, to := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC) }

	// Payouts per merchant, partitioned by failure reason.
	payouts := env.seedDef(t, tenant, "", "payouts", "merchant_id", "failure_reason", "profile")
	p := monitorBuckets{}
	merchants := []string{"merchant-a", "merchant-b", "merchant-c", "merchant-d", "merchant-e", "merchant-f"}
	for ts := from; ts.Before(to); ts = ts.Add(15 * time.Minute) {
		for _, m := range merchants {
			p.event(m, "", ts, 5)
		}
		if ts.Minute() == 0 && ts.Hour()%6 == 0 {
			p.event("merchant-b", "insufficient_funds", ts, 1) // background: one merchant, one failure
		}
	}
	for _, ts := range []time.Time{at(29, 15, 53), at(29, 16, 5), at(29, 16, 20)} { // shared provider OVA drained
		p.event("merchant-e", "insufficient_funds", ts, 50)
		for _, m := range []string{"merchant-a", "merchant-b", "merchant-c", "merchant-d"} {
			p.event(m, "insufficient_funds", ts, 1)
		}
	}
	for m, n := range map[string]int64{"merchant-a": 5, "merchant-b": 1, "merchant-c": 1, "merchant-d": 1} { // 30 Nov 00:13
		p.event(m, "insufficient_funds", at(30, 0, 13), n)
	}
	for ts := at(29, 10, 20); ts.Before(at(29, 14, 0)); ts = ts.Add(15 * time.Minute) { // Merchant F into an empty float
		p.event("merchant-f", "insufficient_funds", ts, 87)
	}
	env.seedBuckets(t, tenant, payouts, p)

	// API requests per merchant, partitioned by client (user agent).
	api := env.seedDef(t, tenant, "", "api_requests", "merchant_id", "user_agent", "profile")
	a := monitorBuckets{}
	for d := at(1, 0, 0); d.Before(at(27, 0, 0)); d = d.Add(24 * time.Hour) {
		a.add(monitor.Resolution1d, "merchant-g", "merchant-sdk/1.0", d, 960)
		a.add(monitor.Resolution1d, "merchant-h", "okhttp/4.12", d, 480)
	}
	for ts := from; ts.Before(to); ts = ts.Add(time.Hour) {
		a.event("merchant-g", "merchant-sdk/1.0", ts, 40)
		a.event("merchant-h", "okhttp/4.12", ts, 20)
	}
	a.event("merchant-g", "curl/8.4.0", at(28, 8, 10), 5)   // 11%: below 20%
	a.event("merchant-g", "curl/8.4.0", at(29, 19, 40), 30) // 43%: F2
	env.seedBuckets(t, tenant, api, a)

	// Cloud audit events per account, partitioned by event name.
	iam := env.seedDef(t, tenant, "", "cloud_audit_events", "account_id", "event_name", "profile")
	c := monitorBuckets{}
	for ts := from; ts.Before(to); ts = ts.Add(time.Hour) {
		for i := 1; i <= 9; i++ {
			c.event(fmt.Sprintf("acct-%02d", i), "ConsoleLogin", ts, 3)
		}
	}
	c.event("acct-01", "PutRolePolicy", at(28, 23, 5), 2) // inside the declared change window
	for i := 1; i <= 7; i++ {                             // 30 Nov 09:38-09:39, seven accounts
		c.event(fmt.Sprintf("acct-%02d", i), "AttachRolePolicy", at(30, 9, 38), int64(1+i%2))
	}
	env.seedBuckets(t, tenant, iam, c)

	cases := []struct {
		file string
		def  string
		want []string
		// skipUpdates leaves update events out of want; updatesCounted is then their number.
		skipUpdates    bool
		updatesCounted int
	}{
		{"f2_client_mix_change.json", api, []string{"open merchant-g 11-29T20:00", "resolve merchant-g 11-29T21:00"}, false, 0},
		{"h2_failures_spread_across_merchants.json", payouts, []string{
			"open  11-29T16:00", "update  11-29T16:15", "update  11-29T16:30", "resolve  11-29T17:30",
			"open  11-30T00:15", "resolve  11-30T01:15"}, false, 0},
		{"h4_retrying_into_empty_float.json", payouts, []string{
			"open merchant-f 11-29T10:30", "resolve merchant-f 11-29T15:45", "open merchant-e 11-29T16:00", "resolve merchant-e 11-29T18:15"},
			true, 17 + 5}, // updates: merchant-f 10:45-14:45, merchant-e 16:15-17:15
		{"g8_iam_sso_change.json", iam, func() []string {
			var out []string
			for i := 1; i <= 7; i++ {
				out = append(out, fmt.Sprintf("open acct-%02d 11-30T09:45", i))
			}
			for i := 1; i <= 7; i++ {
				out = append(out, fmt.Sprintf("resolve acct-%02d 11-30T10:00", i))
			}
			return out
		}(), false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			cmd := loadMonitorFixture(t, tc.file, tc.def)
			m, err := env.svc.Create(monitorAuthor(tenant), tenant, cmd)
			if err != nil {
				t.Fatal(err)
			}
			res, err := env.replay(monitorAuthor(tenant), tenant, m.ID, MonitorReplayCommand{From: from, To: to})
			if err != nil {
				t.Fatal(err)
			}
			got := replayEvents(res)
			if tc.skipUpdates {
				if res.SignalsUpdated != tc.updatesCounted {
					t.Fatalf("updates = %d, want %d", res.SignalsUpdated, tc.updatesCounted)
				}
				kept := got[:0]
				for _, e := range got {
					if !strings.HasPrefix(e, "update ") {
						kept = append(kept, e)
					}
				}
				got = kept
			}
			if !sameStrings(got, tc.want) || len(res.OpenAtEnd) != 0 {
				t.Fatalf("events =\n%s\nwant\n%s\nopen at end %v", strings.Join(got, "\n"), strings.Join(tc.want, "\n"), res.OpenAtEnd)
			}
			if tc.file == "g8_iam_sso_change.json" {
				for _, w := range res.Windows {
					if w.WindowEnd.Equal(at(28, 23, 15)) && (w.Outcome != monitor.OutcomeSuppressed || w.GroupsBreached != 1) {
						t.Fatalf("change-window evaluation = %+v", w)
					}
				}
			}
		})
	}
}
