package service

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
)

// Populations (README "Monitors", "Populations"; migration 000052). All tests
// in this file need DECISION_ENGINE_TEST_DATABASE_URL and run in a disposable
// database with the real ingestion migrations (000016 provides
// rollup_buckets_v1.all_* and rollup_definitions_v1.all_activity_from).

// setPopulations sets a definition's buckets of one group in [from, to): rows
// counted in the baseline (rows/value_*) and rows under training exclusion
// (excluded_*), as ingestion's applier would after folding them, stamping
// last_changed_at like the applier (ingestion 000010).
func setPopulations(t *testing.T, env *monitorEnv, tenant, def, group string, from, to time.Time, rows, excluded int64) {
	t.Helper()
	execOrFatal(t, env.pool, `UPDATE core_ingestion.rollup_buckets SET rows = $5::bigint, value_count = $5::bigint, value_sum = $5::bigint * 10,
			excluded_rows = $6::bigint, excluded_value_count = $6::bigint, excluded_value_sum = $6::bigint * 10, last_changed_at = now()
		WHERE tenant_id = $1 AND definition_id = $2 AND group_value = $3 AND bucket_start >= $4 AND bucket_start < $7`,
		tenant, def, group, from, rows, excluded, to)
}

func setAllActivityFrom(t *testing.T, env *monitorEnv, tenant, def string, at *time.Time) {
	t.Helper()
	execOrFatal(t, env.pool, `UPDATE core_ingestion.rollup_definitions SET all_activity_from = $3 WHERE tenant_id = $1 AND id = $2`, tenant, def, at)
}

func outcomesByEnd(evals []monitor.Evaluation) map[time.Time]string {
	out := map[time.Time]string{}
	for _, e := range evals {
		out[e.WindowEnd.UTC()] = e.Outcome
	}
	return out
}

// A declined attack whose decisions open cases moves its records under
// training exclusion: a profile rollup's adjusted columns lose them. An
// all_activity monitor still sees them; a baseline_eligible one does not.
// Another tenant's excluded buckets (same definition id) are never counted.
func TestIntegrationMonitorPopulationCountsExcludedActivity(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "profile")
	env.seedDef(t, other, def, "transfers", "merchant_id", "", "profile")
	b := monitorBuckets{}
	for h := t0.Add(-time.Hour); h.Before(t0.Add(8 * time.Hour)); h = h.Add(time.Hour) {
		b.add(monitor.Resolution1h, "g1", "", h, 10)
	}
	env.seedBuckets(t, tenant, def, b)
	env.seedBuckets(t, other, def, b)
	// The other tenant: a huge excluded volume in every hour of the same
	// definition id and group.
	setPopulations(t, env, other, def, "g1", t0.Add(-time.Hour), t0.Add(8*time.Hour), 10, 1000)
	// The attack hour (t0+2h): 40 of 50 records are under exclusion.
	setPopulations(t, env, tenant, def, "g1", t0.Add(2*time.Hour), t0.Add(3*time.Hour), 10, 40)

	author := monitorAuthor(tenant)
	all, err := env.svc.Create(author, tenant, MonitorCommand{Name: "volume_all", Spec: countSpec(def, ">=", 30)})
	if err != nil {
		t.Fatal(err)
	}
	if all.Spec.Source.Population != monitor.PopulationAllActivity {
		t.Fatalf("create default population = %q", all.Spec.Source.Population)
	}
	baseSpec := countSpec(def, ">=", 30)
	baseSpec.Source.Population = monitor.PopulationBaselineEligible
	base, err := env.svc.Create(author, tenant, MonitorCommand{Name: "volume_baseline", Spec: baseSpec})
	if err != nil {
		t.Fatal(err)
	}
	if base.Spec.Source.Population != monitor.PopulationBaselineEligible {
		t.Fatalf("explicit population = %q", base.Spec.Source.Population)
	}
	// Decision counts take no population.
	dc := monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceDecisionCounts, Population: monitor.PopulationAllActivity},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, Window: monitor.Window{Minutes: 15}, Threshold: &monitor.ThresholdTest{Operator: ">", Value: 1}}
	if _, err := env.svc.Create(author, tenant, MonitorCommand{Name: "decisions_pop", Spec: dc}); err == nil {
		t.Fatal("population on decision_counts accepted")
	} else if me, ok := IsMonitorError(err); !ok || len(me.Fields) != 1 || me.Fields[0].Path != "spec.source.population" ||
		me.Fields[0].Code != monitor.FieldNotAllowed {
		t.Fatalf("decision_counts population error = %#v", err)
	}
	// The stored spec carries the explicit value.
	var stored string
	if err := env.pool.QueryRow(ctx, `SELECT spec -> 'source' ->> 'population' FROM core.monitors WHERE tenant_id = $1 AND id = $2`, tenant, all.ID).
		Scan(&stored); err != nil || stored != monitor.PopulationAllActivity {
		t.Fatalf("stored population = %q, %v", stored, err)
	}

	env.clock.Set(t0.Add(4*time.Hour + 5*time.Minute))
	env.runDue(t)
	for _, m := range []MonitorView{all, base} {
		evals := env.evaluations(t, tenant, m.ID)
		if len(evals) != 4 {
			t.Fatalf("%s evaluated %d windows", m.Name, len(evals))
		}
		for _, e := range evals {
			if e.Outcome != monitor.OutcomeEvaluated {
				t.Fatalf("%s window %s outcome %s", m.Name, e.WindowEnd, e.Outcome)
			}
		}
	}
	sigs := env.signals(t, tenant, all.ID, monitor.SignalKindDetection)
	if len(sigs) != 1 || sigs[0].PeakObserved == nil || *sigs[0].PeakObserved != 50 || !sigs[0].FirstWindowEnd.Equal(t0.Add(3*time.Hour)) {
		t.Fatalf("all_activity signals = %+v", sigs)
	}
	if n := len(env.signals(t, tenant, base.ID, monitor.SignalKindDetection)); n != 0 {
		t.Fatalf("baseline_eligible monitor fired %d signals on excluded activity", n)
	}
	// Exactly one breached window: the other tenant's excluded volume was
	// never read.
	for _, e := range env.evaluations(t, tenant, all.ID) {
		want := 0
		if e.WindowEnd.Equal(t0.Add(3 * time.Hour)) {
			want = 1
		}
		if e.GroupsBreached != want {
			t.Fatalf("window %s breached %d groups (tenant isolation)", e.WindowEnd, e.GroupsBreached)
		}
	}

	// The sources listing shows the marker (complete: null).
	sources, err := env.svc.Sources(author, tenant)
	if err != nil || len(sources.Rollups) != 1 || sources.Rollups[0].AllActivityFrom != nil {
		t.Fatalf("sources = %+v, %v", sources, err)
	}

	// An update from a client that predates population keeps the stored
	// value: the spec is unchanged, so the open signal stays open.
	cur, err := env.svc.Get(author, tenant, all.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacy := cur.Spec
	legacy.Source.Population = ""
	updated, err := env.svc.Update(author, tenant, all.ID, MonitorCommand{Name: cur.Name, Spec: legacy, ExpectedVersion: cur.Version})
	if err != nil || updated.Spec.Source.Population != monitor.PopulationAllActivity {
		t.Fatalf("update without population = %+v, %v", updated.Spec.Source, err)
	}
	if s := env.signals(t, tenant, all.ID, monitor.SignalKindDetection); len(s) != 1 || s[0].State != monitor.SignalStateOpen {
		t.Fatalf("unchanged spec resolved the signal: %+v", s)
	}
	// A stale expected_version with an omitted population is a conflict
	// (the default comes from exactly the version being replaced).
	if _, err := env.svc.Update(author, tenant, all.ID, MonitorCommand{Name: cur.Name, Spec: legacy, ExpectedVersion: cur.Version}); monitorCode(err) != "version_conflict" {
		t.Fatalf("stale update = %v", err)
	}
	// Changing the population changes what is measured: open signals resolve
	// (monitor_changed).
	switched := updated.Spec
	switched.Source.Population = monitor.PopulationBaselineEligible
	if _, err := env.svc.Update(author, tenant, all.ID, MonitorCommand{Name: cur.Name, Spec: switched, ExpectedVersion: updated.Version}); err != nil {
		t.Fatal(err)
	}
	if s := env.signals(t, tenant, all.ID, monitor.SignalKindDetection); len(s) != 1 || s[0].State != monitor.SignalStateResolved ||
		s[0].Resolution != monitor.ResolutionMonitorChanged {
		t.Fatalf("population change left signals = %+v", s)
	}
}

// all_activity totals are complete only from the definition's
// all_activity_from: earlier windows are recorded as
// skipped_population_unavailable (never zero), earlier baseline points are
// missing, and an earlier unusual-partition lookback defines no usual set.
// Replays report the unavailable windows.
func TestIntegrationMonitorPopulationAvailabilityMarker(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	author := monitorAuthor(tenant)
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "profile")
	b := monitorBuckets{}
	for h := t0.Add(-10 * monitor.Week); h.Before(t0.Add(8 * time.Hour)); h = h.Add(time.Hour) {
		b.add(monitor.Resolution1h, "g1", "", h, 10)
	}
	env.seedBuckets(t, tenant, def, b)
	marker := t0.Add(2 * time.Hour)
	setAllActivityFrom(t, env, tenant, def, &marker)

	// "< 5": a window read as zero would breach.
	all, err := env.svc.Create(author, tenant, MonitorCommand{Name: "quiet_all", Spec: countSpec(def, "<", 5)})
	if err != nil {
		t.Fatal(err)
	}
	baseSpec := countSpec(def, "<", 5)
	baseSpec.Source.Population = monitor.PopulationBaselineEligible
	base, err := env.svc.Create(author, tenant, MonitorCommand{Name: "quiet_baseline", Spec: baseSpec})
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Set(t0.Add(4*time.Hour + 5*time.Minute))
	env.runDue(t)
	got := outcomesByEnd(env.evaluations(t, tenant, all.ID))
	want := map[time.Time]string{t0.Add(time.Hour): monitor.OutcomeSkippedPopulation, t0.Add(2 * time.Hour): monitor.OutcomeSkippedPopulation,
		t0.Add(3 * time.Hour): monitor.OutcomeEvaluated, t0.Add(4 * time.Hour): monitor.OutcomeEvaluated}
	if len(got) != len(want) {
		t.Fatalf("all_activity outcomes = %v", got)
	}
	for end, o := range want {
		if got[end] != o {
			t.Fatalf("all_activity window %s = %q, want %q (all %v)", end, got[end], o, got)
		}
	}
	for end, o := range outcomesByEnd(env.evaluations(t, tenant, base.ID)) {
		if o != monitor.OutcomeEvaluated {
			t.Fatalf("baseline_eligible window %s = %s (the marker bounds all_activity only)", end, o)
		}
	}
	for _, m := range []MonitorView{all, base} {
		if n := len(env.signals(t, tenant, m.ID, monitor.SignalKindDetection)); n != 0 {
			t.Fatalf("%s fired %d signals (a window read as zero?)", m.Name, n)
		}
	}
	if obs, err := env.store.WindowObservations(ctx, tenant, all.ID, t0); err != nil || len(obs) != 0 {
		t.Fatalf("skipped window observations = %v, %v", obs, err)
	}
	sources, err := env.svc.Sources(author, tenant)
	if err != nil || len(sources.Rollups) != 1 || sources.Rollups[0].AllActivityFrom == nil || !sources.Rollups[0].AllActivityFrom.Equal(marker) {
		t.Fatalf("sources = %+v, %v", sources, err)
	}

	// Replay and dry run: same rules, with the count in the result.
	res, err := env.replay(author, tenant, all.ID, MonitorReplayCommand{From: t0, To: t0.Add(4 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	skipped := 0
	for _, w := range res.Windows {
		if w.Outcome == monitor.OutcomeSkippedPopulation {
			skipped++
			if !w.WindowStart.Before(marker) {
				t.Fatalf("replay skipped window %s after the marker", w.WindowStart)
			}
		}
	}
	if skipped != 2 || res.WindowsPopulationUnavailable != 2 || len(res.Events) != 0 {
		t.Fatalf("replay windows = %+v, result %+v", res.Windows, res.ReplaySummary)
	}
	noted := false
	for _, n := range res.Notes {
		noted = noted || strings.Contains(n, "skipped_population_unavailable")
	}
	if !noted {
		t.Fatalf("replay notes = %v", res.Notes)
	}
	dry, err := env.dryRun(author, tenant, MonitorReplayCommand{Spec: ptrSpec(countSpec(def, "<", 5)), From: t0, To: t0.Add(4 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Job.Spec.Source.Population != monitor.PopulationAllActivity || dry.WindowsPopulationUnavailable != 2 {
		t.Fatalf("dry run population %q unavailable %d", dry.Job.Spec.Source.Population, dry.WindowsPopulationUnavailable)
	}
	baseRes, err := env.replay(author, tenant, base.ID, MonitorReplayCommand{From: t0, To: t0.Add(4 * time.Hour)})
	if err != nil || baseRes.WindowsPopulationUnavailable != 0 {
		t.Fatalf("baseline_eligible replay = %+v, %v", baseRes.ReplaySummary, err)
	}
	// A proposed change replays like an update would save it: the omitted
	// population is the saved monitor's.
	proposed, _, err := env.svc.SubmitReplay(author, tenant, base.ID, MonitorReplayCommand{Spec: ptrSpec(countSpec(def, "<", 6)), From: t0,
		To: t0.Add(4 * time.Hour)}, "")
	if err != nil || proposed.Spec.Source.Population != monitor.PopulationBaselineEligible {
		t.Fatalf("proposed replay population = %q, %v", proposed.Spec.Source.Population, err)
	}

	// Change point: baseline weeks starting before the marker are missing.
	window := monitor.TimeRange{Start: t0.Add(5 * time.Hour), End: t0.Add(6 * time.Hour)}
	cp := monitor.Spec{Kind: monitor.KindChangePoint, Source: monitor.Source{Type: monitor.SourceRollup, RollupDefinitionID: def},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, ChangePoint: &monitor.ChangePointTest{BaselineWeeks: 8}}
	cp.Normalize()
	cp.DefaultPopulation(monitor.PopulationAllActivity)
	if err := cp.Validate(monitor.SourceInfo{Found: true}); err != nil {
		t.Fatal(err)
	}
	cpMarker := window.Start.Add(-2*monitor.Week - 12*time.Hour) // weeks 1 and 2 complete
	evalCP := func(spec monitor.Spec, at *time.Time) monitor.Result {
		t.Helper()
		r, err := env.svc.Evaluator.Evaluate(ctx, tenant, spec, window, env.clock.Now(), nil, MonitorSourceBounds{AllActivityFrom: at})
		if err != nil || r.Unavailable != "" || len(r.Series) != 1 {
			t.Fatalf("change point report = %+v, %v", r, err)
		}
		return r.Series[0].Result
	}
	if r := evalCP(cp, nil); !r.Evaluable || r.BaselinePoints != 8 {
		t.Fatalf("complete baseline = %+v", r)
	}
	if r := evalCP(cp, &cpMarker); r.Evaluable || r.Reason != monitor.ReasonInsufficientBaseline || r.BaselinePoints != 2 {
		t.Fatalf("baseline before the marker = %+v", r)
	}
	cpBase := cp
	cpBase.Source.Population = monitor.PopulationBaselineEligible
	if r := evalCP(cpBase, &cpMarker); !r.Evaluable || r.BaselinePoints != 8 {
		t.Fatalf("baseline_eligible baseline = %+v", r)
	}

	// Unusual partitions: a lookback starting before the marker leaves no
	// usual set, per group and tenant-wide (not evaluable, never zero).
	clients := env.seedDef(t, tenant, "", "api_requests", "merchant_id", "user_agent", "profile")
	c := monitorBuckets{}
	for d := t0.AddDate(0, 0, -31); d.Before(t0); d = d.Add(24 * time.Hour) {
		c.add(monitor.Resolution1d, "m1", "app/1.0", d, 500)
	}
	c.add(monitor.Resolution1h, "m1", "app/1.0", window.Start, 20)
	c.add(monitor.Resolution1h, "m1", "curl/8", window.Start, 20)
	env.seedBuckets(t, tenant, clients, c)
	unusual := monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceRollup, RollupDefinitionID: clients},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount, Filter: &monitor.Filter{Partitions: &monitor.PartitionFilter{Unusual: &monitor.UnusualPartitions{}}}},
		Window: monitor.Window{Minutes: 60, StepMinutes: 60}, Threshold: &monitor.ThresholdTest{Operator: ">=", Value: 1}}
	unusual.Normalize()
	unusual.DefaultPopulation(monitor.PopulationAllActivity)
	lookbackMarker := t0.AddDate(0, 0, -10)
	for _, groupBy := range []string{monitor.GroupByGroup, monitor.GroupByNone} {
		spec := unusual
		spec.GroupBy = groupBy
		if err := spec.Validate(monitor.SourceInfo{Found: true, Partitioned: true}); err != nil {
			t.Fatal(err)
		}
		complete, err := env.svc.Evaluator.Evaluate(ctx, tenant, spec, window, env.clock.Now(), nil, MonitorSourceBounds{})
		if err != nil || len(complete.Series) != 1 || !complete.Series[0].Result.Evaluable || *complete.Series[0].Result.Value != 20 {
			t.Fatalf("%s: complete lookback = %+v, %v", groupBy, complete.Series, err)
		}
		cut, err := env.svc.Evaluator.Evaluate(ctx, tenant, spec, window, env.clock.Now(), nil, MonitorSourceBounds{AllActivityFrom: &lookbackMarker})
		if err != nil || len(cut.Series) != 1 || cut.Series[0].Result.Evaluable || cut.Series[0].Result.Value != nil ||
			cut.Series[0].Result.Reason != monitor.ReasonInsufficientPartitionBaseline {
			t.Fatalf("%s: lookback before the marker = %+v, %v", groupBy, cut.Series, err)
		}
	}
}

func ptrSpec(s monitor.Spec) *monitor.Spec { return &s }

// Late data and populations: an exclusion moving records between the
// populations leaves an all_activity monitor's value unchanged (no revision)
// and revises a baseline_eligible one. A marker advanced past an evaluated
// window never turns that window into zeros: its revision is skipped and the
// stored evaluation and observations stay as first recorded.
func TestIntegrationMonitorPopulationLateRevision(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	author := monitorAuthor(tenant)
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "profile")
	b := monitorBuckets{}
	for h := t0; h.Before(t0.Add(6 * time.Hour)); h = h.Add(time.Hour) {
		b.add(monitor.Resolution1h, "g1", "", h, 50)
	}
	env.seedBuckets(t, tenant, def, b)
	mk := func(name, population string) MonitorView {
		t.Helper()
		spec := countSpec(def, ">=", 40)
		spec.Source.Population = population
		spec.Confirmation = monitor.Confirmation{ConsecutiveWindows: 1, ResolveAfterWindows: 3}
		m, err := env.svc.Create(author, tenant, MonitorCommand{Name: name, Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	all, base := mk("late_all", monitor.PopulationAllActivity), mk("late_baseline", monitor.PopulationBaselineEligible)
	env.engine.Config.RollupChangeMargin = 0
	env.engine.Config.LateGrace = 3 * time.Hour

	env.clock.Set(t0.Add(time.Hour + 5*time.Minute))
	env.runDue(t)
	for _, m := range []MonitorView{all, base} {
		if s := env.signals(t, tenant, m.ID, monitor.SignalKindDetection); len(s) != 1 || s[0].State != monitor.SignalStateOpen {
			t.Fatalf("%s signals = %+v", m.Name, s)
		}
	}

	// A case opens on 20 of the first hour's 50 records: they move to the
	// excluded columns (all activity stays 50, the baseline falls to 30).
	setPopulations(t, env, tenant, def, "g1", t0, t0.Add(time.Hour), 30, 20)
	env.clock.Set(t0.Add(2*time.Hour + 5*time.Minute))
	env.runDue(t)
	// The run evaluates window t0+2h (both breach: an update of the open
	// signal) before it revises window t0+1h.
	allSigs := env.signals(t, tenant, all.ID, monitor.SignalKindDetection)
	if len(allSigs) != 1 || allSigs[0].State != monitor.SignalStateOpen || allSigs[0].WindowsBreached != 2 {
		t.Fatalf("all_activity signal after the exclusion = %+v", allSigs)
	}
	if e := env.evaluations(t, tenant, all.ID)[0]; e.Revision != nil {
		t.Fatalf("all_activity window revised by a move between populations: %+v", e.Revision)
	}
	if e := env.evaluations(t, tenant, base.ID)[0]; e.Revision == nil || e.Revision.GroupsChanged != 1 || e.Revision.SignalsUpdated != 1 {
		t.Fatalf("baseline_eligible revision = %+v", e.Revision)
	}
	if s := env.signals(t, tenant, base.ID, monitor.SignalKindDetection); len(s) != 1 || s[0].WindowsBreached != 1 {
		t.Fatalf("baseline_eligible signals = %+v", s)
	}

	// The marker advances past the second window's start (a reconcile
	// mismatch), and that window's bucket changes: its all_activity
	// revision is skipped, not read as zero.
	marker := t0.Add(90 * time.Minute)
	setAllActivityFrom(t, env, tenant, def, &marker)
	setPopulations(t, env, tenant, def, "g1", t0.Add(time.Hour), t0.Add(2*time.Hour), 0, 0)
	before, err := env.store.WindowObservations(ctx, tenant, all.ID, t0.Add(time.Hour))
	if err != nil || !before["g1"].Breached {
		t.Fatalf("observation before = %+v, %v", before, err)
	}
	env.clock.Set(t0.Add(3*time.Hour + 5*time.Minute))
	env.runDue(t)
	evals := env.evaluations(t, tenant, all.ID)
	byEnd := map[time.Time]monitor.Evaluation{}
	for _, e := range evals {
		byEnd[e.WindowEnd.UTC()] = e
	}
	if e := byEnd[t0.Add(2*time.Hour)]; e.Outcome != monitor.OutcomeEvaluated || e.GroupsBreached != 1 || e.Revision != nil {
		t.Fatalf("window before the advanced marker = %+v (revision %+v)", e, e.Revision)
	}
	after, err := env.store.WindowObservations(ctx, tenant, all.ID, t0.Add(time.Hour))
	if err != nil || !after["g1"].Breached || after["g1"].RevisedAt != nil || *after["g1"].Observed != 50 {
		t.Fatalf("observation after = %+v, %v", after, err)
	}
	if e := byEnd[t0.Add(3*time.Hour)]; e.Outcome != monitor.OutcomeEvaluated || e.GroupsBreached != 1 {
		t.Fatalf("window after the marker = %+v", e)
	}
	if s := env.signals(t, tenant, all.ID, monitor.SignalKindDetection); len(s) != 1 || s[0].State != monitor.SignalStateOpen || s[0].WindowsBreached != 3 {
		t.Fatalf("all_activity signal after the marker advance = %+v", s)
	}
	if st := env.state(t, tenant, all.ID); st.ReviseFrom != nil {
		t.Fatalf("revision pointer left pending: %+v", st)
	}
	// The baseline_eligible monitor is not bounded by the marker: the same
	// change revises its window.
	for _, e := range env.evaluations(t, tenant, base.ID) {
		if e.WindowEnd.Equal(t0.Add(2*time.Hour)) && e.Revision == nil {
			t.Fatalf("baseline_eligible window %s not revised", e.WindowEnd)
		}
	}
}

// Migration 000052 makes every stored rollup spec's population explicit
// (baseline_eligible, the columns monitors read before it) in monitors of
// every status and in replay jobs, extends the evaluation outcome CHECK, and
// reverts cleanly.
func TestIntegrationMonitorPopulationMigrationRollback(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env := newMonitorEnv(t, t0)
	ctx := context.Background()
	tenant := uuid.NewString()
	author := monitorAuthor(tenant)
	def := env.seedDef(t, tenant, "", "transfers", "merchant_id", "", "aggregate")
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
	create := func(name string, spec monitor.Spec) MonitorView {
		t.Helper()
		m, err := env.svc.Create(author, tenant, MonitorCommand{Name: name, Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	legacy := create("legacy_rollup", countSpec(def, ">", 100))
	archived := create("legacy_archived", countSpec(def, ">", 100))
	if _, err := env.svc.Archive(author, tenant, archived.ID, MonitorStatusCommand{ExpectedVersion: archived.Version}); err != nil {
		t.Fatal(err)
	}
	chosen := create("chosen_all", countSpec(def, ">", 100))
	decisions := create("decisions", monitor.Spec{Kind: monitor.KindThreshold, Source: monitor.Source{Type: monitor.SourceDecisionCounts},
		Metric: monitor.Metric{Aggregate: monitor.AggregateCount}, Window: monitor.Window{Minutes: 15}, Threshold: &monitor.ThresholdTest{Operator: ">", Value: 1}})
	job, _, err := env.svc.SubmitReplay(author, tenant, legacy.ID, MonitorReplayCommand{From: t0.Add(-4 * time.Hour), To: t0}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Monitors and jobs saved before 000052 have no population key.
	execOrFatal(t, env.pool, `UPDATE core.monitors SET spec = spec #- '{source,population}' WHERE tenant_id = $1 AND id = ANY($2::uuid[])`,
		tenant, []string{legacy.ID, archived.ID})
	execOrFatal(t, env.pool, `UPDATE core.monitor_replay_jobs SET spec = spec #- '{source,population}' WHERE tenant_id = $1 AND id = $2`, tenant, job.ID)
	population := func(table, id string) *string {
		t.Helper()
		var p *string
		if err := env.pool.QueryRow(ctx, `SELECT spec -> 'source' ->> 'population' FROM `+table+` WHERE tenant_id = $1 AND id = $2`, tenant, id).
			Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	is := func(p *string, want string) bool {
		if want == "" {
			return p == nil
		}
		return p != nil && *p == want
	}
	check := func(stage string, want map[string]string) {
		t.Helper()
		for id, w := range want {
			table := "core.monitors"
			if id == job.ID {
				table = "core.monitor_replay_jobs"
			}
			if got := population(table, id); !is(got, w) {
				t.Fatalf("%s: %s population = %v, want %q", stage, id, got, w)
			}
		}
	}
	// Re-applying the up on the test database (already at 000054) fills the
	// legacy rows only.
	apply("000052_monitor_population.up.sql")
	upWant := map[string]string{legacy.ID: monitor.PopulationBaselineEligible, archived.ID: monitor.PopulationBaselineEligible,
		chosen.ID: monitor.PopulationAllActivity, decisions.ID: "", job.ID: monitor.PopulationBaselineEligible}
	check("up", upWant)
	var version int64
	if err := env.pool.QueryRow(ctx, `SELECT version FROM core.monitors WHERE tenant_id = $1 AND id = $2`, tenant, legacy.ID).Scan(&version); err != nil ||
		version != legacy.Version {
		t.Fatalf("up changed the version: %d, %v", version, err)
	}
	got, err := env.svc.Get(author, tenant, legacy.ID)
	if err != nil || got.Spec.Source.Population != monitor.PopulationBaselineEligible {
		t.Fatalf("legacy monitor after up = %+v, %v", got.Spec.Source, err)
	}
	// The new outcome is accepted.
	insertSkipped := func() error {
		_, err := env.pool.Exec(ctx, `INSERT INTO core.monitor_evaluations (tenant_id, monitor_id, window_end, window_start, spec_version, outcome, evaluated_at)
			VALUES ($1, $2, $3, $4, 1, 'skipped_population_unavailable', $3)`, tenant, chosen.ID, t0.Add(-time.Hour), t0.Add(-2*time.Hour))
		return err
	}
	if err := insertSkipped(); err != nil {
		t.Fatal(err)
	}
	apply("000052_monitor_population.up.sql") // re-runnable
	check("up again", upWant)

	apply("000052_monitor_population.down.sql")
	check("down", map[string]string{legacy.ID: "", archived.ID: "", chosen.ID: monitor.PopulationAllActivity, decisions.ID: "", job.ID: ""})
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM core.monitor_evaluations WHERE outcome = 'skipped_population_unavailable'`); n != 0 {
		t.Fatalf("down kept %d skipped_population_unavailable evaluations", n)
	}
	if err := insertSkipped(); err == nil || !strings.Contains(err.Error(), "monitor_evaluations_outcome_check") {
		t.Fatalf("down did not restore the outcome CHECK: %v", err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM pg_constraint WHERE conname = 'monitor_evaluations_outcome_check' AND convalidated`); n != 1 {
		t.Fatal("restored CHECK not validated")
	}

	apply("000052_monitor_population.up.sql")
	check("up after down", upWant)
	if err := insertSkipped(); err != nil {
		t.Fatalf("outcome after re-apply: %v", err)
	}
	if n := countMonitorRows(t, env.pool, `SELECT count(*)::int FROM pg_constraint WHERE conname = 'monitor_evaluations_outcome_check' AND convalidated`); n != 1 {
		t.Fatal("CHECK not validated after re-apply")
	}
}
