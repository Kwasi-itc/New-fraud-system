package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// AnomalyRuntimeConfig tunes the in-memory registry.
type AnomalyRuntimeConfig struct {
	// PollInterval bounds how stale a snapshot can be after a registry change
	// made by another process (same-process changes invalidate at once).
	PollInterval time.Duration
	// HorizonRefresh is how often the feature-log partition horizon is
	// re-read.
	HorizonRefresh time.Duration
	// LoadTimeout bounds a snapshot load.
	LoadTimeout time.Duration
	// RetryAfter is the minimum wait before a failed load is retried.
	RetryAfter time.Duration
	// SignalBuffer is the capacity of the asynchronous signal queue.
	SignalBuffer int
	// SignalThrottle is the minimum interval between two writes of the same
	// signal key from this process.
	SignalThrottle time.Duration
	Limits         anomaly.Limits
	// ShadowBuffer is the capacity (rows) of the asynchronous shadow-score
	// queue; a full queue drops rows (counted, signalled).
	ShadowBuffer int
	// ShadowFlushInterval is the longest a queued shadow row waits before
	// its batch is written.
	ShadowFlushInterval time.Duration
}

func (c AnomalyRuntimeConfig) withDefaults() AnomalyRuntimeConfig {
	if c.PollInterval <= 0 {
		c.PollInterval = 5 * time.Second
	}
	if c.HorizonRefresh <= 0 {
		c.HorizonRefresh = time.Minute
	}
	if c.LoadTimeout <= 0 {
		c.LoadTimeout = 2 * time.Second
	}
	if c.RetryAfter <= 0 {
		c.RetryAfter = 5 * time.Second
	}
	if c.SignalBuffer <= 0 {
		c.SignalBuffer = 1024
	}
	if c.SignalThrottle <= 0 {
		c.SignalThrottle = time.Minute
	}
	if c.Limits.MaxBytes == 0 {
		c.Limits = anomaly.DefaultLimits()
	}
	if c.ShadowBuffer <= 0 {
		c.ShadowBuffer = 8192
	}
	if c.ShadowFlushInterval <= 0 {
		c.ShadowFlushInterval = 250 * time.Millisecond
	}
	return c
}

// AnomalyRuntime owns the per-process, in-memory view of the anomaly
// registry used on the decision path (plan section 3.7):
//
//   - one immutable TenantSnapshot per tenant, loaded on the tenant's first
//     decision (one bounded read) and replaced in the background when the
//     tenant's registry generation changes (polled every PollInterval) or at
//     once when this process changed the registry; decisions read memory only;
//   - compiled models, reused across snapshot reloads (models are immutable);
//     every model is checksum-verified, parsed, validated against its
//     feature set version and parity-checked before it may score;
//   - the feature-log partition horizon;
//   - an asynchronous, bounded, deduplicated signal queue and the fail-safe
//     that disables a feature set version a data-model change invalidated.
type AnomalyRuntime struct {
	reader  ports.AnomalyRegistryReader
	signals ports.AnomalySignalWriter
	cfg     AnomalyRuntimeConfig
	now     func() time.Time

	// failsafe revalidates versions after a data-model revision change.
	failsafe func(ctx context.Context, tenantID, versionID, revision string)

	mu      sync.Mutex
	tenants map[string]*anomalyTenant
	group   singleflight.Group

	horizon       atomic.Int64 // unix nanos, 0 = unknown
	horizonLoaded atomic.Int64 // unix nanos of last refresh

	signalCh       chan anomaly.SignalEvent
	signalMu       sync.Mutex
	signalLast     map[string]time.Time
	signalsDropped atomic.Uint64
	loadFailures   atomic.Uint64

	// Shadow scoring (Phase 5): rows are queued after the decision committed
	// and written by shadowLoop in batches; nothing on the decision path
	// waits for the database.
	shadowWriter        ports.AnomalyShadowScoreWriter
	shadowCh            chan anomaly.ShadowScore
	shadowHorizon       atomic.Int64 // unix nanos, 0 = unknown
	shadowQueued        atomic.Uint64
	shadowWritten       atomic.Uint64
	shadowDropped       atomic.Uint64
	shadowWriteFailures atomic.Uint64

	// metrics are the process counters behind Metrics (runtime-metrics
	// endpoint).
	metrics *anomalyMetrics
	// approvals reads the open-approval gauge (optional).
	approvals ports.AnomalyApprovalCounter

	stopOnce sync.Once
	stop     chan struct{}
	done     sync.WaitGroup
}

type anomalyTenant struct {
	snapshot  atomic.Pointer[anomaly.TenantSnapshot]
	failedAt  atomic.Int64
	lastError atomic.Pointer[string]
}

// NewAnomalyRuntime builds the runtime; call Start to run the poller and
// signal writer.
func NewAnomalyRuntime(reader ports.AnomalyRegistryReader, signals ports.AnomalySignalWriter, cfg AnomalyRuntimeConfig, now func() time.Time) *AnomalyRuntime {
	cfg = cfg.withDefaults()
	if now == nil {
		now = time.Now
	}
	return &AnomalyRuntime{
		reader:     reader,
		signals:    signals,
		cfg:        cfg,
		now:        now,
		tenants:    map[string]*anomalyTenant{},
		signalCh:   make(chan anomaly.SignalEvent, cfg.SignalBuffer),
		signalLast: map[string]time.Time{},
		shadowCh:   make(chan anomaly.ShadowScore, cfg.ShadowBuffer),
		stop:       make(chan struct{}),
		metrics:    newAnomalyMetrics(),
	}
}

// SetApprovalCounter enables the open_approvals gauge, read at most once per
// HorizonRefresh with the partition horizon. Call before Start.
func (r *AnomalyRuntime) SetApprovalCounter(c ports.AnomalyApprovalCounter) {
	r.approvals = c
}

// SetShadowWriter enables shadow scoring: candidates in shadow are scored on
// every decision of their object type and the scores are written
// asynchronously. Without a writer, shadows are not scored. Call before
// Start.
func (r *AnomalyRuntime) SetShadowWriter(w ports.AnomalyShadowScoreWriter) {
	r.shadowWriter = w
}

func (r *AnomalyRuntime) shadowEnabled() bool { return r != nil && r.shadowWriter != nil }

// SetFailsafe installs the data-model change handler (see
// AnomalyRegistryService.RevalidateAfterRevisionChange).
func (r *AnomalyRuntime) SetFailsafe(fn func(ctx context.Context, tenantID, versionID, revision string)) {
	r.failsafe = fn
}

// Start runs the generation poller, the signal writer and the shadow-score
// writer until Close.
func (r *AnomalyRuntime) Start() {
	r.done.Add(3)
	go r.pollLoop()
	go r.signalLoop()
	go r.shadowLoop()
}

// Close stops the background goroutines and flushes queued signals and
// shadow scores.
func (r *AnomalyRuntime) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
	r.done.Wait()
}

// AnomalyRuntimeMetrics are process counters for operators (cumulative
// since the process started; never labelled by tenant).
type AnomalyRuntimeMetrics struct {
	Tenants             int    `json:"tenants"`
	LoadFailures        uint64 `json:"load_failures"`
	SignalsDropped      uint64 `json:"signals_dropped"`
	ShadowQueued        uint64 `json:"shadow_scores_queued"`
	ShadowWritten       uint64 `json:"shadow_scores_written"`
	ShadowDropped       uint64 `json:"shadow_scores_dropped"`
	ShadowWriteFailures uint64 `json:"shadow_score_write_failures"`

	// SnapshotLoads counts successful registry snapshot loads (first use and
	// reloads); SnapshotMaxAgeSeconds is the age of the oldest loaded tenant
	// snapshot (a snapshot is replaced only when its generation changes, so a
	// large age is normal for a quiet tenant; staleness is bounded by the
	// poll interval, see generation polling).
	SnapshotLoads         uint64  `json:"snapshot_loads"`
	SnapshotMaxAgeSeconds float64 `json:"snapshot_max_age_seconds"`
	// Scores counts anomaly_score resolutions: "scored" or the null reason.
	Scores       map[string]uint64        `json:"scores"`
	ScoreLatency LatencyHistogramSnapshot `json:"score_latency"`
	// Feature log rows: written (committed with their decision), failed
	// (insert rolled back, decision committed), skipped (not logged, by
	// not_logged_reason).
	FeatureLogRowsWritten uint64            `json:"feature_log_rows_written"`
	FeatureLogRowsFailed  uint64            `json:"feature_log_rows_failed"`
	FeatureLogRowsSkipped map[string]uint64 `json:"feature_log_rows_skipped"`
	// ShadowDroppedByReason splits shadow_scores_dropped.
	ShadowDroppedByReason map[string]uint64 `json:"shadow_scores_dropped_by_reason"`
	// Queue depths now (bounded channels).
	ShadowQueueDepth    int `json:"shadow_queue_depth"`
	ShadowQueueCapacity int `json:"shadow_queue_capacity"`
	SignalQueueDepth    int `json:"signal_queue_depth"`
	// ParityRefusals by stage: load (a stored model refused when loading)
	// or submission (a submitted artifact stored rejected).
	ParityRefusals map[string]uint64      `json:"parity_refusals"`
	Training       AnomalyTrainingMetrics `json:"training"`
}

func (r *AnomalyRuntime) Metrics() AnomalyRuntimeMetrics {
	r.mu.Lock()
	n := len(r.tenants)
	var oldest time.Time
	for _, t := range r.tenants {
		if s := t.snapshot.Load(); s != nil && (oldest.IsZero() || s.LoadedAt.Before(oldest)) {
			oldest = s.LoadedAt
		}
	}
	r.mu.Unlock()
	m := r.metrics
	out := AnomalyRuntimeMetrics{Tenants: n, LoadFailures: r.loadFailures.Load(), SignalsDropped: r.signalsDropped.Load(),
		ShadowQueued: r.shadowQueued.Load(), ShadowWritten: r.shadowWritten.Load(), ShadowDropped: r.shadowDropped.Load(),
		ShadowWriteFailures: r.shadowWriteFailures.Load(),
		SnapshotLoads:       m.snapshotLoads.Load(), Scores: m.scores.snapshot(), ScoreLatency: m.scoreLatency.snapshot(),
		FeatureLogRowsWritten: m.featureLogWritten.Load(), FeatureLogRowsFailed: m.featureLogFailed.Load(),
		FeatureLogRowsSkipped: m.featureLogSkipped.snapshot(), ShadowDroppedByReason: m.shadowDropped.snapshot(),
		ShadowQueueDepth: len(r.shadowCh), ShadowQueueCapacity: cap(r.shadowCh), SignalQueueDepth: len(r.signalCh),
		ParityRefusals: m.parityRefusals.snapshot(),
		Training: AnomalyTrainingMetrics{Scheduled: m.trainingScheduled.snapshot(), Completed: m.trainingCompleted.snapshot(),
			LeaseReclaims: m.leaseReclaims.snapshot(), GateOutcomes: m.gateOutcomes.snapshot(), ModelsNotShadowing: m.modelsNotShadow.snapshot()},
	}
	if !oldest.IsZero() {
		out.SnapshotMaxAgeSeconds = r.now().Sub(oldest).Seconds()
	}
	if v := m.openApprovals.Load(); v >= 0 {
		at := time.Unix(0, m.openApprovalsAt.Load()).UTC()
		out.Training.OpenApprovals, out.Training.OpenApprovalsReadAt = &v, &at
	}
	return out
}

// countTraining records a training-protocol event in this process's
// counters (no-op on a nil runtime: services built without one).
func (r *AnomalyRuntime) countTraining(kind, label string, n uint64) {
	if r == nil {
		return
	}
	switch kind {
	case "scheduled":
		r.metrics.trainingScheduled.add(label, n)
	case "completed":
		r.metrics.trainingCompleted.add(label, n)
	case "reclaim":
		r.metrics.leaseReclaims.add(label, n)
	case "gate":
		r.metrics.gateOutcomes.add(label, n)
	case "not_shadowing":
		r.metrics.modelsNotShadow.add(label, n)
	case "parity":
		r.metrics.parityRefusals.add(label, n)
	}
}

func (r *AnomalyRuntime) tenant(tenantID string) *anomalyTenant {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tenants[tenantID]
	if !ok {
		t = &anomalyTenant{}
		r.tenants[tenantID] = t
	}
	return t
}

// Snapshot returns the tenant's snapshot, loading it on first use. It
// returns an error (and the caller answers null with registry_unavailable)
// when no snapshot could be loaded.
func (r *AnomalyRuntime) Snapshot(ctx context.Context, tenantID string) (*anomaly.TenantSnapshot, error) {
	t := r.tenant(tenantID)
	if s := t.snapshot.Load(); s != nil {
		return s, nil
	}
	if failed := t.failedAt.Load(); failed != 0 && r.now().Sub(time.Unix(0, failed)) < r.cfg.RetryAfter {
		msg := "registry load failed"
		if p := t.lastError.Load(); p != nil {
			msg = *p
		}
		return nil, errors.New(msg)
	}
	if err := r.reload(ctx, tenantID); err != nil {
		return nil, err
	}
	if s := t.snapshot.Load(); s != nil {
		return s, nil
	}
	return nil, errors.New("registry snapshot unavailable")
}

// Refresh reloads the tenant's snapshot now (same-process invalidation).
func (r *AnomalyRuntime) Refresh(ctx context.Context, tenantID string) error {
	return r.reload(ctx, tenantID)
}

func (r *AnomalyRuntime) reload(ctx context.Context, tenantID string) error {
	_, err, _ := r.group.Do(tenantID, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.LoadTimeout)
		defer cancel()
		return nil, r.load(loadCtx, tenantID)
	})
	return err
}

func (r *AnomalyRuntime) load(ctx context.Context, tenantID string) error {
	t := r.tenant(tenantID)
	previous := t.snapshot.Load()
	cached := map[string]*anomaly.LoadedModel{}
	cachedIDs := map[string]bool{}
	if previous != nil {
		for _, a := range previous.Aliases {
			for _, m := range append([]*anomaly.LoadedModel{a.Model}, a.Shadows...) {
				// Only successfully compiled models are reused; a refused
				// model is re-read so a fixed row can load.
				if m != nil && m.Compiled != nil {
					cached[m.Record.ID] = m
					cachedIDs[m.Record.ID] = true
				}
			}
		}
	}
	data, err := r.reader.LoadTenantRegistry(ctx, tenantID, cachedIDs)
	if err == nil {
		err = r.ensureHorizon(ctx)
	}
	if err != nil {
		r.loadFailures.Add(1)
		msg := "anomaly registry load failed: " + err.Error()
		t.lastError.Store(&msg)
		t.failedAt.Store(r.now().UnixNano())
		slog.Default().Warn("anomaly registry load failed", "tenant_id", tenantID, "error", err)
		return err
	}
	snap := r.buildSnapshot(tenantID, data, cached)
	t.snapshot.Store(snap)
	t.failedAt.Store(0)
	r.metrics.snapshotLoads.Add(1)
	return nil
}

func (r *AnomalyRuntime) buildSnapshot(tenantID string, data ports.AnomalyRegistryLoad, cached map[string]*anomaly.LoadedModel) *anomaly.TenantSnapshot {
	snap := &anomaly.TenantSnapshot{
		TenantID:          tenantID,
		Generation:        data.Generation,
		LoadedAt:          r.now(),
		Active:            map[string][]*anomaly.VersionEntry{},
		Versions:          map[string]*anomaly.VersionEntry{},
		Aliases:           map[string]*anomaly.AliasEntry{},
		FeatureLogHorizon: time.Unix(0, r.horizon.Load()).UTC(),
	}
	if r.horizon.Load() == 0 {
		snap.FeatureLogHorizon = time.Time{}
	}
	for _, v := range data.Versions {
		entry := &anomaly.VersionEntry{Version: v, Inputs: anomaly.Inputs(v.Features)}
		snap.Versions[v.ID] = entry
		if anomaly.FeatureSetStatusActive(v.Status) {
			snap.Active[v.ObjectType] = append(snap.Active[v.ObjectType], entry)
		}
	}
	for objectType := range snap.Active {
		list := snap.Active[objectType]
		sort.Slice(list, func(i, j int) bool {
			if list[i].Version.FeatureSetName != list[j].Version.FeatureSetName {
				return list[i].Version.FeatureSetName < list[j].Version.FeatureSetName
			}
			return list[i].Version.Version < list[j].Version.Version
		})
	}
	models := make(map[string]anomaly.ModelRecord, len(data.Models))
	for _, m := range data.Models {
		models[m.ID] = m
	}
	shadowsByAlias := map[string][]anomaly.ModelRecord{}
	for _, m := range data.Shadows {
		shadowsByAlias[m.ShadowAliasID] = append(shadowsByAlias[m.ShadowAliasID], m)
	}
	for _, a := range data.Aliases {
		entry := &anomaly.AliasEntry{Alias: a}
		shadows := shadowsByAlias[a.ID]
		if len(shadows) > anomaly.MaxShadowsPerAlias {
			// Rows arrive oldest first; keep the newest (the registry keeps
			// at most two by construction, this is a guard).
			shadows = shadows[len(shadows)-anomaly.MaxShadowsPerAlias:]
		}
		if r.shadowEnabled() {
			for _, rec := range shadows {
				if lm, ok := cached[rec.ID]; ok {
					entry.Shadows = append(entry.Shadows, lm)
				} else {
					entry.Shadows = append(entry.Shadows, r.prepareModel(tenantID, rec, snap.Versions[rec.FeatureSetVersionID]))
				}
			}
		}
		if a.ActiveModelID != "" {
			if lm, ok := cached[a.ActiveModelID]; ok {
				entry.Model = lm
			} else if rec, ok := models[a.ActiveModelID]; ok {
				entry.Model = r.prepareModel(tenantID, rec, snap.Versions[rec.FeatureSetVersionID])
			} else {
				entry.Model = anomaly.FailedModel(anomaly.ModelRecord{ID: a.ActiveModelID}, anomaly.NullReasonModelUnavailable, "active model row not readable")
			}
		}
		snap.Aliases[a.Name] = entry
	}
	return snap
}

// prepareModel verifies and compiles one artifact. A refusal is recorded on
// the loaded model (decisions answer null with its reason) and raised as a
// signal.
func (r *AnomalyRuntime) prepareModel(tenantID string, rec anomaly.ModelRecord, version *anomaly.VersionEntry) *anomaly.LoadedModel {
	fail := func(reason, kind, detail string) *anomaly.LoadedModel {
		r.Raise(anomaly.SignalEvent{TenantID: tenantID, Kind: kind, SubjectType: anomaly.SubjectModel, SubjectID: rec.ID,
			Detail: map[string]any{"reason": detail, "checksum": rec.Checksum}, At: r.now()})
		slog.Default().Warn("anomaly model refused", "tenant_id", tenantID, "model_id", rec.ID, "reason", detail)
		artifactless := rec
		artifactless.Artifact = nil
		return anomaly.FailedModel(artifactless, reason, detail)
	}
	if len(rec.Artifact) == 0 {
		return fail(anomaly.NullReasonModelUnavailable, anomaly.SignalArtifactLoadFailed, "artifact bytes missing")
	}
	if got := anomaly.Checksum(rec.Artifact); got != rec.Checksum {
		return fail(anomaly.NullReasonModelUnavailable, anomaly.SignalArtifactLoadFailed, "artifact checksum mismatch: stored "+rec.Checksum+", computed "+got)
	}
	if version == nil {
		return fail(anomaly.NullReasonModelUnavailable, anomaly.SignalArtifactLoadFailed, "feature set version "+rec.FeatureSetVersionID+" not readable")
	}
	a, compiled, err := anomaly.LoadArtifact(rec.Artifact, r.cfg.Limits)
	if err != nil {
		var parity *anomaly.ParityFailure
		if errors.As(err, &parity) {
			r.metrics.parityRefusals.add("load", 1)
			return fail(anomaly.NullReasonParityFailed, anomaly.SignalArtifactParityFailed, err.Error())
		}
		return fail(anomaly.NullReasonModelUnavailable, anomaly.SignalArtifactLoadFailed, err.Error())
	}
	if err := a.CheckInputsMatch(version.Version.ID, version.Version.ContentHash, version.Version.Features); err != nil {
		return fail(anomaly.NullReasonModelUnavailable, anomaly.SignalArtifactLoadFailed, err.Error())
	}
	rec.Artifact = nil // compiled; the bytes are not kept in memory
	lm := anomaly.NewLoadedModel(rec, compiled)
	lm.Explainer = anomaly.NewExplainer(a, compiled, version.Version.Features)
	return lm
}

func (r *AnomalyRuntime) ensureHorizon(ctx context.Context) error {
	last := r.horizonLoaded.Load()
	if last != 0 && r.now().Sub(time.Unix(0, last)) < r.cfg.HorizonRefresh {
		return nil
	}
	return r.refreshHorizon(ctx)
}

func (r *AnomalyRuntime) refreshHorizon(ctx context.Context) error {
	h, err := r.reader.FeatureLogHorizon(ctx)
	if err != nil {
		return err
	}
	if h.IsZero() {
		r.horizon.Store(0)
	} else {
		r.horizon.Store(h.UnixNano())
	}
	if r.shadowEnabled() {
		sh, err := r.reader.ShadowScoreHorizon(ctx)
		if err != nil {
			return err
		}
		if sh.IsZero() {
			r.shadowHorizon.Store(0)
		} else {
			r.shadowHorizon.Store(sh.UnixNano())
		}
	}
	r.horizonLoaded.Store(r.now().UnixNano())
	if r.approvals != nil {
		// A gauge for operators only: a failed read keeps the last value.
		if n, err := r.approvals.CountOpenApprovals(ctx); err != nil {
			slog.Default().Warn("anomaly open-approval count failed", "error", err)
		} else {
			r.metrics.openApprovals.Store(n)
			r.metrics.openApprovalsAt.Store(r.now().UnixNano())
		}
	}
	return nil
}

// Horizon is the cached exclusive end of the feature-log partitions.
func (r *AnomalyRuntime) Horizon() time.Time {
	h := r.horizon.Load()
	if h == 0 {
		return time.Time{}
	}
	return time.Unix(0, h).UTC()
}

func (r *AnomalyRuntime) pollLoop() {
	defer r.done.Done()
	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.PollOnce(context.Background())
		}
	}
}

// PollOnce checks every loaded tenant's generation and reloads the changed
// ones, and refreshes the horizon when due.
func (r *AnomalyRuntime) PollOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.LoadTimeout)
	defer cancel()
	if err := r.ensureHorizon(ctx); err != nil {
		slog.Default().Warn("anomaly feature-log horizon refresh failed", "error", err)
	}
	r.mu.Lock()
	ids := make([]string, 0, len(r.tenants))
	for id, t := range r.tenants {
		if t.snapshot.Load() != nil {
			ids = append(ids, id)
		}
	}
	r.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	gens, err := r.reader.RegistryGenerations(ctx, ids)
	if err != nil {
		slog.Default().Warn("anomaly registry generation poll failed", "error", err)
		return
	}
	for _, id := range ids {
		snap := r.tenant(id).snapshot.Load()
		if snap != nil && gens[id] != snap.Generation {
			_ = r.reload(ctx, id)
		}
	}
}

// Raise queues a signal without blocking; repeats of the same key within
// SignalThrottle are coalesced in memory, and a full queue drops (counted).
func (r *AnomalyRuntime) Raise(e anomaly.SignalEvent) {
	if e.At.IsZero() {
		e.At = r.now()
	}
	key := e.TenantID + "\x00" + e.Kind + "\x00" + e.SubjectID + "\x00" + e.ModelRevision
	r.signalMu.Lock()
	if last, ok := r.signalLast[key]; ok && e.At.Sub(last) < r.cfg.SignalThrottle {
		r.signalMu.Unlock()
		return
	}
	r.signalLast[key] = e.At
	if len(r.signalLast) > 10000 {
		for k, t := range r.signalLast {
			if e.At.Sub(t) >= r.cfg.SignalThrottle {
				delete(r.signalLast, k)
			}
		}
	}
	r.signalMu.Unlock()
	select {
	case r.signalCh <- e:
	default:
		r.signalsDropped.Add(1)
	}
}

func (r *AnomalyRuntime) signalLoop() {
	defer r.done.Done()
	for {
		select {
		case <-r.stop:
			r.drainSignals()
			return
		case e := <-r.signalCh:
			batch := []anomaly.SignalEvent{e}
		collect:
			for len(batch) < 100 {
				select {
				case e := <-r.signalCh:
					batch = append(batch, e)
				default:
					break collect
				}
			}
			r.writeSignals(batch)
		}
	}
}

// drainSignals writes queued signals. Writing a revision-change signal runs
// the fail-safe, which can queue one follow-up signal (a disabled version),
// so it drains again; follow-ups never trigger the fail-safe, so a few
// rounds always suffice.
func (r *AnomalyRuntime) drainSignals() {
	for round := 0; round < 4; round++ {
		var batch []anomaly.SignalEvent
	collect:
		for {
			select {
			case e := <-r.signalCh:
				batch = append(batch, e)
			default:
				break collect
			}
		}
		if len(batch) == 0 {
			return
		}
		r.writeSignals(batch)
	}
}

// FlushSignals writes every queued signal now (tests and shutdown).
func (r *AnomalyRuntime) FlushSignals() { r.drainSignals() }

func (r *AnomalyRuntime) writeSignals(batch []anomaly.SignalEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r.signals != nil {
		if err := r.signals.UpsertSignals(ctx, batch); err != nil {
			slog.Default().Warn("anomaly signal write failed", "count", len(batch), "error", err)
		}
	}
	for _, e := range batch {
		if e.Kind == anomaly.SignalFeatureSetRevisionChanged && r.failsafe != nil {
			r.failsafe(ctx, e.TenantID, e.SubjectID, e.ModelRevision)
		}
	}
}

// --- per-request state ----------------------------------------------------

// anomalyRequest is shared by every scenario of one decision request. It
// evaluates each feature set version's vector at most once, scores each
// alias at most once, and hands the vectors to the first decision persisted
// in the request (one logged vector per request and version).
type anomalyRequest struct {
	rt          *AnomalyRuntime
	snap        *anomaly.TenantSnapshot
	snapErr     error
	tenantID    string
	objectType  string
	objectID    string
	revision    string
	evaluatedAt time.Time

	mu       sync.Mutex
	vectors  map[string]*anomalyVector
	outcomes map[string]*anomalyAliasOutcome
	carrier  string
	// logFailed holds the versions whose feature-log insert failed on the
	// carrier (rolled back to its savepoint): later decisions of the request
	// record the failure instead of referencing the carrier's missing row.
	logFailed map[string]bool
	// logged counts the rows the carrier wrote, reported once the decision
	// transaction committed.
	logged int

	// Shadow scoring: computed once per request before the decision
	// transaction, attached to the carrier decision in claim, and queued
	// for the asynchronous writer only after the transaction committed.
	shadowOnce    sync.Once
	shadowResults []shadowResult
	shadowRows    []anomaly.ShadowScore
}

// shadowResult is one candidate's score on this request, next to the
// alias's active model score on the same vector inputs.
type shadowResult struct {
	aliasID          string
	modelID          string
	versionID        string
	score            *float64
	raw              *float64
	nullReason       string
	activeModelID    string
	activeVersionID  string
	activeScore      *float64
	activeNullReason string
}

type anomalyVector struct {
	once    sync.Once
	entry   *anomaly.VersionEntry
	values  []*float64 // per feature (logged)
	inputs  []float64  // per model input
	missing []bool
	reason  string // non-empty when the vector is unusable
	detail  string
}

type anomalyAliasOutcome struct {
	once    sync.Once
	outcome anomalyOutcome
}

type anomalyOutcome struct {
	score   *float64
	details map[string]any
	lineage anomaly.LineageModel
}

func (r *AnomalyRuntime) newRequest(ctx context.Context, tenantID, objectType, objectID, revision string, evaluatedAt time.Time) *anomalyRequest {
	req := &anomalyRequest{
		rt: r, tenantID: tenantID, objectType: objectType, objectID: objectID, revision: revision,
		evaluatedAt: evaluatedAt.UTC(), vectors: map[string]*anomalyVector{}, outcomes: map[string]*anomalyAliasOutcome{},
	}
	req.snap, req.snapErr = r.Snapshot(ctx, tenantID)
	return req
}

// relevant reports whether the request has anything to evaluate or log.
func (q *anomalyRequest) relevant() bool {
	return q != nil && (q.snapErr != nil || len(q.snap.Active[q.objectType]) > 0)
}

func (q *anomalyRequest) vector(ctx context.Context, entry *anomaly.VersionEntry, rt asteval.Runtime) *anomalyVector {
	q.mu.Lock()
	v, ok := q.vectors[entry.Version.ID]
	if !ok {
		v = &anomalyVector{entry: entry}
		q.vectors[entry.Version.ID] = v
	}
	q.mu.Unlock()
	v.once.Do(func() { q.evaluateVector(ctx, v, rt) })
	return v
}

func (q *anomalyRequest) evaluateVector(ctx context.Context, v *anomalyVector, rt asteval.Runtime) {
	version := v.entry.Version
	if !version.BoundTo(q.revision) {
		v.reason = anomaly.NullReasonRevisionChanged
		v.detail = fmt.Sprintf("feature set version is not validated for data model revision %q", q.revision)
		q.rt.Raise(anomaly.SignalEvent{TenantID: q.tenantID, Kind: anomaly.SignalFeatureSetRevisionChanged,
			SubjectType: anomaly.SubjectFeatureSetVersion, SubjectID: version.ID, ModelRevision: q.revision,
			Detail: map[string]any{"feature_set": version.FeatureSetName, "version": version.Version, "bound_revisions": boundRevisions(version)}})
		return
	}
	features := version.Features
	values := make([]*float64, len(features))
	encoded := make([]float64, len(features))
	featureMissing := make([]bool, len(features))
	for i, f := range features {
		raw, err := asteval.EvaluateFeature(ctx, f.Expression, rt)
		if err == nil {
			var missing bool
			encoded[i], missing, err = anomaly.EncodeValue(f, raw)
			featureMissing[i] = missing
		}
		if err != nil {
			v.reason = anomaly.NullReasonFeatureEvaluationError
			v.detail = fmt.Sprintf("feature %q: %v", f.Name, err)
			if ctx.Err() == nil {
				q.rt.Raise(anomaly.SignalEvent{TenantID: q.tenantID, Kind: anomaly.SignalFeatureEvaluationFailed,
					SubjectType: anomaly.SubjectFeatureSetVersion, SubjectID: version.ID, ModelRevision: q.revision,
					Detail: map[string]any{"feature": f.Name, "error": err.Error()}})
			}
			return
		}
		if !featureMissing[i] {
			x := encoded[i]
			values[i] = &x
		}
	}
	inputs := v.entry.Inputs
	v.inputs = make([]float64, len(inputs))
	v.missing = make([]bool, len(inputs))
	for j, in := range inputs {
		switch {
		case in.Indicator:
			if featureMissing[in.Feature] {
				v.inputs[j] = 1
			}
		case featureMissing[in.Feature]:
			v.missing[j] = true
		default:
			v.inputs[j] = encoded[in.Feature]
		}
	}
	v.values = values
}

func boundRevisions(v anomaly.FeatureSetVersion) []string {
	out := make([]string, 0, len(v.Bindings))
	for _, b := range v.Bindings {
		out = append(out, b.ModelRevision)
	}
	return out
}

// collect evaluates every active version of the object type (logging
// needs them whether or not a rule scored).
func (q *anomalyRequest) collect(ctx context.Context, rt asteval.Runtime) {
	if q == nil || q.snap == nil {
		return
	}
	for _, entry := range q.snap.Active[q.objectType] {
		q.vector(ctx, entry, rt)
	}
}

func (q *anomalyRequest) score(ctx context.Context, alias string, rt asteval.Runtime) anomalyOutcome {
	q.mu.Lock()
	o, ok := q.outcomes[alias]
	if !ok {
		o = &anomalyAliasOutcome{}
		q.outcomes[alias] = o
	}
	q.mu.Unlock()
	o.once.Do(func() {
		o.outcome = q.resolve(ctx, alias, rt)
		label := "scored"
		if o.outcome.score == nil {
			label = o.outcome.lineage.NullReason
		}
		q.rt.metrics.scores.add(label, 1)
	})
	return o.outcome
}

func (q *anomalyRequest) resolve(ctx context.Context, alias string, rt asteval.Runtime) anomalyOutcome {
	out := anomalyOutcome{details: map[string]any{"alias": alias}, lineage: anomaly.LineageModel{Alias: alias}}
	null := func(reason, detail string) anomalyOutcome {
		out.details["null_reason"] = reason
		if detail != "" {
			out.details["null_detail"] = detail
		}
		out.lineage.NullReason = reason
		return out
	}
	if q.snap == nil {
		detail := ""
		if q.snapErr != nil {
			detail = q.snapErr.Error()
		}
		return null(anomaly.NullReasonRegistryUnavailable, detail)
	}
	entry, ok := q.snap.Aliases[alias]
	if !ok {
		return null(anomaly.NullReasonAliasNotFound, "")
	}
	out.details["alias_revision"] = entry.Alias.Revision
	out.lineage.AliasRevision = entry.Alias.Revision
	if entry.Alias.ObjectType != q.objectType {
		return null(anomaly.NullReasonAliasObjectType, fmt.Sprintf("alias scores %q records", entry.Alias.ObjectType))
	}
	if entry.Model == nil {
		return null(anomaly.NullReasonNoActiveModel, "")
	}
	m := entry.Model
	out.details["model_id"] = m.Record.ID
	out.details["model_checksum"] = m.Record.Checksum
	out.details["feature_set_version_id"] = m.Record.FeatureSetVersionID
	out.lineage.ModelID = m.Record.ID
	out.lineage.ModelChecksum = m.Record.Checksum
	out.lineage.FeatureSetVersionID = m.Record.FeatureSetVersionID
	if m.Compiled == nil {
		return null(m.LoadReason, m.LoadError)
	}
	version, ok := q.snap.Versions[m.Record.FeatureSetVersionID]
	if !ok {
		return null(anomaly.NullReasonModelUnavailable, "feature set version not in registry snapshot")
	}
	out.details["feature_set_version"] = version.Version.Version
	out.details["feature_set_hash"] = version.Version.ContentHash
	switch version.Version.Status {
	case anomaly.FeatureSetStatusServing:
	case anomaly.FeatureSetStatusDisabled:
		return null(anomaly.NullReasonFeatureSetDisabled, version.Version.StatusReason)
	default:
		return null(anomaly.NullReasonFeatureSetNotServing, "status "+version.Version.Status)
	}
	if version.Version.ObjectType != q.objectType {
		return null(anomaly.NullReasonAliasObjectType, "")
	}
	vec := q.vector(ctx, version, rt)
	if vec.reason != "" {
		return null(vec.reason, vec.detail)
	}
	scratch := m.GetScratch()
	defer m.PutScratch(scratch)
	started := time.Now()
	res, err := m.Compiled.Score(vec.inputs, vec.missing, scratch, true)
	q.rt.metrics.scoreLatency.observe(time.Since(started))
	if err != nil {
		var policy *anomaly.MissingPolicyError
		if errors.As(err, &policy) {
			return null(policy.Reason, policy.Error())
		}
		return null(anomaly.NullReasonModelUnavailable, err.Error())
	}
	score := res.Score
	out.score = &score
	out.details["score"] = score
	out.details["raw_score"] = res.Raw
	out.details["mean_path_length"] = res.MeanPathLength
	out.details["missing_inputs"] = res.MissingInputs
	out.details["top_features"] = m.Compiled.TopContributions(scratch, vec.missing, 5)
	// Explanations are rendered for every scored decision: the attribution
	// comes with the traversal and rendering costs about 10 µs (README,
	// "Explanations"). The same value goes to the evidence and the lineage.
	explanation := m.Explain(scratch, vec.missing)
	out.details["explanation"] = explanation
	out.lineage.Explanation = &explanation
	out.lineage.Score = &score
	return out
}

// scoreShadows scores every shadow candidate of the request's object type
// once per request, in memory (the vectors are the ones collect already
// evaluated; nothing is read from the database). The alias's active model
// is scored on the same request for the comparison. A failure here only
// loses the shadow row: it can never fail the decision.
func (q *anomalyRequest) scoreShadows(ctx context.Context, rt asteval.Runtime) {
	if q == nil || q.snap == nil || !q.rt.shadowEnabled() {
		return
	}
	q.shadowOnce.Do(func() {
		defer func() {
			if p := recover(); p != nil {
				q.shadowResults = nil
				slog.Default().Error("anomaly shadow scoring panicked; shadow rows dropped", "tenant_id", q.tenantID, "panic", p)
			}
		}()
		for _, entry := range q.snap.Aliases {
			if len(entry.Shadows) == 0 || entry.Alias.ObjectType != q.objectType {
				continue
			}
			active := q.score(ctx, entry.Alias.Name, rt)
			for _, m := range entry.Shadows {
				res := shadowResult{aliasID: entry.Alias.ID, modelID: m.Record.ID, versionID: m.Record.FeatureSetVersionID,
					activeModelID: active.lineage.ModelID, activeVersionID: active.lineage.FeatureSetVersionID,
					activeScore: active.score, activeNullReason: active.lineage.NullReason}
				q.mu.Lock()
				vec := q.vectors[m.Record.FeatureSetVersionID]
				q.mu.Unlock()
				switch {
				case vec == nil:
					// The candidate's version is not evaluated on this
					// request (not active): no logged vector, no row.
					continue
				case m.Compiled == nil:
					res.nullReason = m.LoadReason
				case vec.reason != "":
					res.nullReason = vec.reason
				default:
					scratch := m.GetScratch()
					out, err := m.Compiled.Score(vec.inputs, vec.missing, scratch, false)
					m.PutScratch(scratch)
					var policy *anomaly.MissingPolicyError
					switch {
					case errors.As(err, &policy):
						res.nullReason = policy.Reason
					case err != nil:
						res.nullReason = anomaly.NullReasonModelUnavailable
					default:
						score, raw := out.Score, out.Raw
						res.score, res.raw = &score, &raw
					}
				}
				q.shadowResults = append(q.shadowResults, res)
			}
		}
	})
}

// afterCommit runs once the carrier decision committed: it counts the
// feature-log rows that are now durable and queues the request's shadow rows
// for the asynchronous writer.
func (q *anomalyRequest) afterCommit() {
	if q == nil {
		return
	}
	q.mu.Lock()
	rows := q.shadowRows
	q.shadowRows = nil
	logged := q.logged
	q.logged = 0
	q.mu.Unlock()
	q.rt.metrics.featureLogWritten.Add(uint64(logged))
	q.rt.enqueueShadows(rows)
}

// logWriteFailed records that the carrier's feature-log insert failed and
// was rolled back to its savepoint (the decision proceeds). It rewrites the
// carrier's lineage (not_logged_reason feature_log_write_failed), makes the
// request's later decisions record the same, drops the shadow rows that
// would reference the missing vectors (the gate joins them), counts the
// rows and raises a throttled feature_log_write_failed signal per version.
func (q *anomalyRequest) logWriteFailed(rows []anomaly.LogRow, lineage *anomaly.Lineage, writeErr error) {
	if q == nil || len(rows) == 0 {
		return
	}
	q.mu.Lock()
	if q.logFailed == nil {
		q.logFailed = map[string]bool{}
	}
	for _, row := range rows {
		q.logFailed[row.FeatureSetVersionID] = true
	}
	q.logged = 0
	if lineage != nil {
		for i := range lineage.FeatureSets {
			if q.logFailed[lineage.FeatureSets[i].FeatureSetVersionID] {
				lineage.FeatureSets[i].LogDecisionID = ""
				lineage.FeatureSets[i].NotLoggedReason = anomaly.NotLoggedFeatureLogWriteFailed
			}
		}
	}
	kept := q.shadowRows[:0]
	dropped := 0
	for _, s := range q.shadowRows {
		if q.logFailed[s.FeatureSetVersionID] {
			dropped++
			continue
		}
		kept = append(kept, s)
	}
	q.shadowRows = kept
	q.mu.Unlock()

	m := q.rt.metrics
	m.featureLogFailed.Add(uint64(len(rows)))
	m.featureLogSkipped.add(anomaly.NotLoggedFeatureLogWriteFailed, uint64(len(rows)))
	if dropped > 0 {
		q.rt.shadowDropped.Add(uint64(dropped))
		m.shadowDropped.add(anomaly.NotLoggedFeatureLogWriteFailed, uint64(dropped))
	}
	detail := writeErr.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	for _, row := range rows {
		q.rt.Raise(anomaly.SignalEvent{TenantID: q.tenantID, Kind: anomaly.SignalFeatureLogWriteFailed,
			SubjectType: anomaly.SubjectFeatureSetVersion, SubjectID: row.FeatureSetVersionID, ModelRevision: q.revision,
			Detail: map[string]any{"decision_id": row.DecisionID, "evaluated_at": row.EvaluatedAt, "error": detail}})
	}
	slog.Default().Warn("anomaly feature-log insert failed; decision committed without its vectors",
		"tenant_id", q.tenantID, "decision_id", rows[0].DecisionID, "rows", len(rows), "error", writeErr)
}

// claim returns the rows to log with decisionID and the decision's lineage.
// The first decision persisted in the request carries the vectors; later
// decisions of the same request reference it.
func (q *anomalyRequest) claim(decisionID string, aliases []string) ([]anomaly.LogRow, *anomaly.Lineage) {
	if q == nil {
		return nil, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	lineage := &anomaly.Lineage{}
	var rows []anomaly.LogRow
	first := q.carrier == ""
	if first {
		q.carrier = decisionID
	}
	horizon := time.Time{}
	if q.snap != nil {
		horizon = q.rt.Horizon()
	}
	logged := map[string]bool{}
	if q.snap != nil {
		for _, entry := range q.snap.Active[q.objectType] {
			v := q.vectors[entry.Version.ID]
			item := anomaly.LineageFeatureSet{
				FeatureSetVersionID: entry.Version.ID, FeatureSetID: entry.Version.FeatureSetID, Version: entry.Version.Version,
				ContentHash: entry.Version.ContentHash, Status: entry.Version.Status, ModelRevision: q.revision,
				EvaluatedAt: q.evaluatedAt.Format(time.RFC3339Nano),
			}
			switch {
			case v == nil:
				item.NotLoggedReason = "not_evaluated"
			case v.reason != "":
				item.NotLoggedReason = v.reason
			case q.logFailed[entry.Version.ID]:
				// The carrier's insert of this vector failed (rolled back).
				item.NotLoggedReason = anomaly.NotLoggedFeatureLogWriteFailed
			case horizon.IsZero() || !q.evaluatedAt.Before(horizon):
				item.NotLoggedReason = anomaly.SignalFeatureLogHorizon
				if first {
					q.rt.Raise(anomaly.SignalEvent{TenantID: q.tenantID, Kind: anomaly.SignalFeatureLogHorizon,
						SubjectType: anomaly.SubjectFeatureLog, SubjectID: "core.anomaly_feature_log",
						Detail: map[string]any{"evaluated_at": item.EvaluatedAt, "horizon": horizon}})
				}
			default:
				item.LogDecisionID = q.carrier
				logged[entry.Version.ID] = true
				if first {
					rows = append(rows, anomaly.LogRow{
						TenantID: q.tenantID, FeatureSetVersionID: entry.Version.ID, EvaluatedAt: q.evaluatedAt,
						DecisionID: decisionID, ObjectType: q.objectType, ObjectID: q.objectID, ModelRevision: q.revision,
						Values: v.values,
					})
				}
			}
			if first && item.NotLoggedReason != "" {
				q.rt.metrics.featureLogSkipped.add(item.NotLoggedReason, 1)
			}
			lineage.FeatureSets = append(lineage.FeatureSets, item)
		}
	}
	if first {
		q.logged = len(rows)
		// A shadow row references the carrier decision, whose feature-log
		// row holds the vector (the gate joins it for training exclusions).
		q.shadowRows = nil
		for _, s := range q.shadowResults {
			if !logged[s.versionID] {
				continue
			}
			q.shadowRows = append(q.shadowRows, anomaly.ShadowScore{
				TenantID: q.tenantID, ModelID: s.modelID, EvaluatedAt: q.evaluatedAt, DecisionID: decisionID, AliasID: s.aliasID,
				FeatureSetVersionID: s.versionID, ObjectID: q.objectID, Score: s.score, RawScore: s.raw, NullReason: s.nullReason,
				ActiveModelID: s.activeModelID, ActiveFeatureSetVersionID: s.activeVersionID, ActiveScore: s.activeScore,
				ActiveNullReason: s.activeNullReason,
			})
		}
	}
	for _, alias := range aliases {
		if o, ok := q.outcomes[alias]; ok {
			lineage.Models = append(lineage.Models, o.outcome.lineage)
		}
	}
	if len(lineage.FeatureSets) == 0 && len(lineage.Models) == 0 {
		return rows, nil
	}
	return rows, lineage
}

// anomalyScenario is the AnomalyScorer of one scenario: it records which
// aliases the scenario's rules used, for the decision's lineage.
type anomalyScenario struct {
	req  *anomalyRequest
	mu   sync.Mutex
	used map[string]bool
}

func (q *anomalyRequest) forScenario() *anomalyScenario {
	if q == nil {
		return nil
	}
	return &anomalyScenario{req: q, used: map[string]bool{}}
}

func (s *anomalyScenario) ScoreAlias(ctx context.Context, alias string, rt asteval.Runtime) (asteval.AnomalyOutcome, error) {
	if err := ctx.Err(); err != nil {
		return asteval.AnomalyOutcome{}, err
	}
	s.mu.Lock()
	s.used[alias] = true
	s.mu.Unlock()
	o := s.req.score(ctx, alias, rt)
	return asteval.AnomalyOutcome{Score: o.score, Details: o.details}, nil
}

func (s *anomalyScenario) aliases() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.used))
	for a := range s.used {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// --- shadow-score writer ----------------------------------------------------

// enqueueShadows hands committed shadow rows to the writer without
// blocking. Rows past the shadow-score partition horizon, and rows that do
// not fit the bounded queue, are dropped and counted (shadow_scores_dropped
// signal); the gate only needs a statistical sample, so losing rows delays
// it but never corrupts it.
func (r *AnomalyRuntime) enqueueShadows(rows []anomaly.ShadowScore) {
	if len(rows) == 0 || !r.shadowEnabled() {
		return
	}
	h := r.shadowHorizon.Load()
	for _, row := range rows {
		if h == 0 || !row.EvaluatedAt.Before(time.Unix(0, h)) {
			r.dropShadow(row, "partition_horizon")
			continue
		}
		select {
		case r.shadowCh <- row:
			r.shadowQueued.Add(1)
		default:
			r.dropShadow(row, "queue_full")
		}
	}
}

func (r *AnomalyRuntime) dropShadow(row anomaly.ShadowScore, reason string) {
	r.shadowDropped.Add(1)
	r.metrics.shadowDropped.add(reason, 1)
	r.Raise(anomaly.SignalEvent{TenantID: row.TenantID, Kind: anomaly.SignalShadowScoresDropped, SubjectType: anomaly.SubjectModel,
		SubjectID: row.ModelID, Detail: map[string]any{"reason": reason}})
}

const shadowWriteBatch = 500

func (r *AnomalyRuntime) shadowLoop() {
	defer r.done.Done()
	ticker := time.NewTicker(r.cfg.ShadowFlushInterval)
	defer ticker.Stop()
	batch := make([]anomaly.ShadowScore, 0, shadowWriteBatch)
	flush := func() {
		if len(batch) > 0 {
			r.writeShadows(batch)
			batch = batch[:0]
		}
	}
	for {
		select {
		case <-r.stop:
			for {
				select {
				case row := <-r.shadowCh:
					batch = append(batch, row)
					if len(batch) == shadowWriteBatch {
						flush()
					}
				default:
					flush()
					return
				}
			}
		case row := <-r.shadowCh:
			batch = append(batch, row)
			if len(batch) == shadowWriteBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// FlushShadows writes every queued shadow row now (tests).
func (r *AnomalyRuntime) FlushShadows() {
	var batch []anomaly.ShadowScore
	for {
		select {
		case row := <-r.shadowCh:
			batch = append(batch, row)
		default:
			for start := 0; start < len(batch); start += shadowWriteBatch {
				r.writeShadows(batch[start:min(start+shadowWriteBatch, len(batch))])
			}
			return
		}
	}
}

func (r *AnomalyRuntime) writeShadows(batch []anomaly.ShadowScore) {
	if r.shadowWriter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.shadowWriter.WriteShadowScores(ctx, batch); err != nil {
		r.shadowWriteFailures.Add(1)
		r.shadowDropped.Add(uint64(len(batch)))
		r.metrics.shadowDropped.add("write_failed", uint64(len(batch)))
		slog.Default().Warn("anomaly shadow-score write failed; rows dropped", "count", len(batch), "error", err)
		return
	}
	r.shadowWritten.Add(uint64(len(batch)))
}
