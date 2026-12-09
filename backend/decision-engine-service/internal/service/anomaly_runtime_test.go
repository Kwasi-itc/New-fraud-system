package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly/anomalytest"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// fakeRegistry serves one tenant's registry from memory.
type fakeRegistry struct {
	mu      sync.Mutex
	load    ports.AnomalyRegistryLoad
	err     error
	calls   int
	cached  map[string]bool
	signals []anomaly.SignalEvent
}

func (f *fakeRegistry) LoadTenantRegistry(_ context.Context, _ string, cached map[string]bool) (ports.AnomalyRegistryLoad, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.cached = cached
	if f.err != nil {
		return ports.AnomalyRegistryLoad{}, f.err
	}
	out := f.load
	out.Models = nil
	for _, m := range f.load.Models {
		if cached[m.ID] {
			m.Artifact = nil
		}
		out.Models = append(out.Models, m)
	}
	return out, nil
}

func (f *fakeRegistry) RegistryGenerations(context.Context, []string) (map[string]int64, error) {
	return nil, nil
}

func (f *fakeRegistry) FeatureLogHorizon(context.Context) (time.Time, error) {
	return time.Now().Add(24 * time.Hour), nil
}

func (f *fakeRegistry) ShadowScoreHorizon(context.Context) (time.Time, error) {
	return time.Now().Add(24 * time.Hour), nil
}

func (f *fakeRegistry) UpsertSignals(_ context.Context, events []anomaly.SignalEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signals = append(f.signals, events...)
	return nil
}

func runtimeFixture(t *testing.T, mutate func(*anomaly.Artifact)) (*fakeRegistry, anomaly.ModelRecord) {
	t.Helper()
	features := paymentsFeatures()
	hash, err := anomaly.ContentHash("transactions", features)
	if err != nil {
		t.Fatal(err)
	}
	version := anomaly.FeatureSetVersion{TenantID: "t1", ID: "v1", FeatureSetName: "payments", Version: 1, ObjectType: "transactions",
		Features: features, ContentHash: hash, Status: anomaly.FeatureSetStatusServing,
		Bindings: []anomaly.Binding{{ModelRevision: "rev-1"}}}
	raw, a := anomalytest.Build("v1", hash, anomaly.Inputs(features), anomalytest.GaussianRows(100, 4, 5), anomalytest.Options{Trees: 12, SampleSize: 32, Seed: 9})
	if mutate != nil {
		mutate(&a)
		if raw, err = json.Marshal(a); err != nil {
			t.Fatal(err)
		}
	}
	model := anomaly.ModelRecord{TenantID: "t1", ID: "m1", FeatureSetVersionID: "v1", Artifact: raw, Checksum: anomaly.Checksum(raw), Status: anomaly.ModelStatusActive}
	reg := &fakeRegistry{load: ports.AnomalyRegistryLoad{Generation: 1, Versions: []anomaly.FeatureSetVersion{version},
		Aliases: []anomaly.Alias{{TenantID: "t1", ID: "a1", Name: "payments_anomaly", ObjectType: "transactions", ActiveModelID: "m1", Revision: 2}},
		Models:  []anomaly.ModelRecord{model}}}
	return reg, model
}

func loadedAliasModel(t *testing.T, rt *AnomalyRuntime) *anomaly.LoadedModel {
	t.Helper()
	snap, err := rt.Snapshot(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return snap.Aliases["payments_anomaly"].Model
}

func TestAnomalyRuntimeLoadsCompilesAndReusesModels(t *testing.T) {
	reg, _ := runtimeFixture(t, nil)
	rt := NewAnomalyRuntime(reg, reg, AnomalyRuntimeConfig{}, nil)
	m := loadedAliasModel(t, rt)
	if m.Compiled == nil || m.LoadReason != "" || m.Record.Artifact != nil {
		t.Fatalf("loaded model = %+v", m)
	}
	reg.load.Generation = 2
	if err := rt.Refresh(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !reg.cached["m1"] {
		t.Fatal("reload re-read the artifact of an already compiled model")
	}
	if again := loadedAliasModel(t, rt); again != m {
		t.Fatal("compiled model not reused across reloads")
	}
}

func TestAnomalyRuntimeRefusesModelsAtLoad(t *testing.T) {
	cases := map[string]struct {
		mutate func(*anomaly.Artifact)
		record func(*anomaly.ModelRecord)
		limits anomaly.Limits
		reason string
		signal string
	}{
		"parity tampered": {mutate: func(a *anomaly.Artifact) { a.Parity.Vectors[0].Score += 3 },
			reason: anomaly.NullReasonParityFailed, signal: anomaly.SignalArtifactParityFailed},
		"stored checksum differs": {record: func(m *anomaly.ModelRecord) { m.Checksum = anomaly.Checksum([]byte("x")) },
			reason: anomaly.NullReasonModelUnavailable, signal: anomaly.SignalArtifactLoadFailed},
		"limits tightened since submission": {limits: func() anomaly.Limits { l := anomaly.DefaultLimits(); l.MaxTrees = 4; return l }(),
			reason: anomaly.NullReasonModelUnavailable, signal: anomaly.SignalArtifactLoadFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reg, _ := runtimeFixture(t, tc.mutate)
			if tc.record != nil {
				tc.record(&reg.load.Models[0])
			}
			rt := NewAnomalyRuntime(reg, reg, AnomalyRuntimeConfig{Limits: tc.limits}, nil)
			m := loadedAliasModel(t, rt)
			if m.Compiled != nil || m.LoadReason != tc.reason || m.LoadError == "" {
				t.Fatalf("model = reason %q error %q compiled %v", m.LoadReason, m.LoadError, m.Compiled != nil)
			}
			rt.FlushSignals()
			if len(reg.signals) != 1 || reg.signals[0].Kind != tc.signal || reg.signals[0].SubjectID != "m1" {
				t.Fatalf("signals = %+v", reg.signals)
			}
		})
	}
}

func TestAnomalyRuntimeLoadFailureIsRetriedAfterBackoff(t *testing.T) {
	reg, _ := runtimeFixture(t, nil)
	reg.err = errors.New("database unavailable")
	now := time.Now()
	clock := func() time.Time { return now }
	rt := NewAnomalyRuntime(reg, reg, AnomalyRuntimeConfig{RetryAfter: time.Second}, clock)
	for i := 0; i < 3; i++ {
		if _, err := rt.Snapshot(context.Background(), "t1"); err == nil {
			t.Fatal("snapshot without a registry")
		}
	}
	if reg.calls != 1 || rt.Metrics().LoadFailures != 1 {
		t.Fatalf("failed loads hammered the database: %d calls", reg.calls)
	}
	reg.err = nil
	now = now.Add(2 * time.Second)
	if _, err := rt.Snapshot(context.Background(), "t1"); err != nil || reg.calls != 2 {
		t.Fatalf("retry after backoff: %v (%d calls)", err, reg.calls)
	}
}

func TestAnomalyRuntimeSignalsAreThrottledAndBounded(t *testing.T) {
	reg := &fakeRegistry{}
	now := time.Now()
	rt := NewAnomalyRuntime(reg, reg, AnomalyRuntimeConfig{SignalBuffer: 2, SignalThrottle: time.Minute}, func() time.Time { return now })
	e := anomaly.SignalEvent{TenantID: "t1", Kind: anomaly.SignalFeatureLogHorizon, SubjectType: anomaly.SubjectFeatureSetVersion, SubjectID: "v1"}
	for i := 0; i < 100; i++ {
		rt.Raise(e)
	}
	other := e
	other.SubjectID = "v2"
	rt.Raise(other)
	third := e
	third.SubjectID = "v3"
	rt.Raise(third) // queue holds two: dropped, counted
	if rt.Metrics().SignalsDropped != 1 {
		t.Fatalf("dropped = %d", rt.Metrics().SignalsDropped)
	}
	rt.FlushSignals()
	if len(reg.signals) != 2 {
		t.Fatalf("written = %+v", reg.signals)
	}
	now = now.Add(2 * time.Minute)
	rt.Raise(e)
	rt.FlushSignals()
	if len(reg.signals) != 3 {
		t.Fatalf("signal not re-raised after the throttle window: %d", len(reg.signals))
	}
}

// A loaded model carries an explainer bound to its feature set version. A
// model whose artifact has no distribution section keeps scoring and
// explains "unavailable for this model version"; one with the section
// explains in terms of its features.
func TestAnomalyRuntimeExplainsWithTheModelsSummaries(t *testing.T) {
	// Inputs: amount, amount__missing, hour_of_day, channel.
	vector := []float64{40, 0, 3, 2}
	missing := make([]bool, 4)

	reg, _ := runtimeFixture(t, nil)
	m := loadedAliasModel(t, NewAnomalyRuntime(reg, reg, AnomalyRuntimeConfig{}, nil))
	if m.Explainer == nil || m.Explainer.HasDistributions() {
		t.Fatalf("explainer = %+v", m.Explainer)
	}
	s := m.GetScratch()
	defer m.PutScratch(s)
	if _, err := m.Compiled.Score(vector, missing, s, true); err != nil {
		t.Fatal(err)
	}
	if got := m.Explain(s, missing); got.Status != anomaly.ExplanationUnavailable || got.Reason != anomaly.ExplanationReasonNoDistributions {
		t.Fatalf("explanation without summaries = %+v", got)
	}

	reg, _ = runtimeFixture(t, func(a *anomaly.Artifact) {
		a.Explanation = anomalytest.Distributions(a.FeatureSet.Inputs, anomalytest.GaussianRows(100, 4, 5), nil)
	})
	m = loadedAliasModel(t, NewAnomalyRuntime(reg, reg, AnomalyRuntimeConfig{}, nil))
	if m.Compiled == nil || m.Explainer == nil || !m.Explainer.HasDistributions() {
		t.Fatalf("model with summaries = %+v (load error %q)", m, m.LoadError)
	}
	s2 := m.GetScratch()
	defer m.PutScratch(s2)
	if _, err := m.Compiled.Score(vector, missing, s2, true); err != nil {
		t.Fatal(err)
	}
	got := m.Explain(s2, missing)
	if got.Status != anomaly.ExplanationAvailable || len(got.Features) == 0 || got.Features[0].Statement == "" {
		t.Fatalf("explanation with summaries = %+v", got)
	}
	names := map[string]bool{"amount": true, "hour_of_day": true, "channel": true}
	for _, f := range got.Features {
		if !names[f.Feature] {
			t.Fatalf("explanation names %q, not a feature of the version", f.Feature)
		}
	}
	// A model that failed to load explains nothing.
	if got := anomaly.FailedModel(anomaly.ModelRecord{ID: "x"}, anomaly.NullReasonModelUnavailable, "x").Explain(s2, missing); got.Status != anomaly.ExplanationUnavailable {
		t.Fatalf("failed model explanation = %+v", got)
	}
}
