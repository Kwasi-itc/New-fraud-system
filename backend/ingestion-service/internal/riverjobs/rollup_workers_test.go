package riverjobs

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// allRollupWorkers returns a zero value of every statistical pipeline worker
// registered by cmd/worker.
func allRollupWorkers() []func(*river.Workers) error {
	return []func(*river.Workers) error{
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &RollupApplyWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &RollupApplyPassWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &RollupBackfillPassWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &RollupReconcileWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &RollupRetentionWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &ProfileRefreshWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &ProfileUrgentRefreshWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &TrainingExclusionConsumeWorker{}) },
		func(w *river.Workers) error { return river.AddWorkerSafely(w, &SeenValueMarkerBackfillWorker{}) },
	}
}

// The worker process registers these workers and periodic jobs together; a
// client must accept the configuration (every periodic kind has a worker and
// both queues are valid) without a database connection (pgxpool connects
// lazily; nothing is dialled).
func TestRollupWorkersAndPeriodicJobsFormValidClientConfig(t *testing.T) {
	workers := river.NewWorkers()
	for _, add := range allRollupWorkers() {
		if err := add(workers); err != nil {
			t.Fatalf("register worker: %v", err)
		}
	}
	jobs := RollupPeriodicJobs(RollupQueues{Maintenance: "rollups", Apply: "rollup_apply"}, StatisticalJobSchedule{
		ApplyInterval: 5 * time.Second, BackfillScanInterval: 30 * time.Second,
		ReconcileInterval: time.Hour, RetentionInterval: 24 * time.Hour, ProfileRefresh: time.Hour,
		UrgentProfileRefresh: 10 * time.Second, TrainingExclusions: 5 * time.Second, MarkerBackfill: time.Minute,
	})
	if len(jobs) != 8 {
		t.Fatalf("periodic jobs = %d, want 8 (apply, backfill, reconcile, retention, profile refresh, urgent refresh, training exclusions, marker backfill)", len(jobs))
	}
	pool, err := pgxpool.New(context.Background(), "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	client, err := NewClient(pool, &river.Config{
		Queues:       map[string]river.QueueConfig{"rollups": {MaxWorkers: 1}, "rollup_apply": {MaxWorkers: 1}},
		Workers:      workers,
		PeriodicJobs: jobs,
	})
	if err != nil {
		t.Fatalf("river client config rejected: %v", err)
	}
	_ = client
}

func TestRollupJobKindsAreDistinct(t *testing.T) {
	kinds := OwnedJobKinds()
	seen := map[string]bool{}
	for _, k := range kinds {
		if k == "" || seen[k] {
			t.Fatalf("duplicate or empty job kind %q", k)
		}
		seen[k] = true
	}
}

// TestWorkerTimeoutsBelowRescueThreshold fails if any ingestion worker could
// still be running when River's rescuer (RescueStuckJobsAfter, set on every
// client by NewClient) declares it stuck and starts it a second time.
func TestWorkerTimeoutsBelowRescueThreshold(t *testing.T) {
	registered := make([]string, 0, len(workerTimeouts))
	for kind := range workerTimeouts {
		registered = append(registered, kind)
	}
	owned := OwnedJobKinds()
	sort.Strings(registered)
	sort.Strings(owned)
	if !reflect.DeepEqual(registered, owned) {
		t.Fatalf("timeout registry kinds %v differ from owned job kinds %v", registered, owned)
	}
	for kind, d := range workerTimeouts {
		if d <= 0 {
			t.Errorf("%s: timeout %v must be positive (River's default would apply)", kind, d)
		}
		if d+rescueMargin > RescueStuckJobsAfter {
			t.Errorf("%s: timeout %v leaves less than %v before the rescue threshold %v", kind, d, rescueMargin, RescueStuckJobsAfter)
		}
	}
	// Each worker's Timeout method returns the registered value.
	got := map[string]time.Duration{
		UploadLogJobKind:                (&UploadLogWorker{}).Timeout(nil),
		DeferredIngestJobKind:           (&DeferredIngestWorker{}).Timeout(nil),
		RollupApplyJobKind:              (&RollupApplyWorker{}).Timeout(nil),
		RollupApplyPassJobKind:          (&RollupApplyPassWorker{}).Timeout(nil),
		RollupBackfillPassJobKind:       (&RollupBackfillPassWorker{}).Timeout(nil),
		RollupReconcileJobKind:          (&RollupReconcileWorker{}).Timeout(nil),
		RollupRetentionJobKind:          (&RollupRetentionWorker{}).Timeout(nil),
		ProfileRefreshJobKind:           (&ProfileRefreshWorker{}).Timeout(nil),
		ProfileUrgentRefreshJobKind:     (&ProfileUrgentRefreshWorker{}).Timeout(nil),
		TrainingExclusionConsumeJobKind: (&TrainingExclusionConsumeWorker{}).Timeout(nil),
		SeenValueMarkerBackfillJobKind:  (&SeenValueMarkerBackfillWorker{}).Timeout(nil),
	}
	if len(got) != len(workerTimeouts) {
		t.Fatalf("checked %d workers, registry has %d", len(got), len(workerTimeouts))
	}
	for kind, d := range got {
		if d != workerTimeouts[kind] {
			t.Errorf("%s: Timeout() = %v, registry %v", kind, d, workerTimeouts[kind])
		}
	}
	// The backfill pass budget plus one definition must fit the timeout.
	if rollupBackfillPassBudget >= workerTimeouts[RollupBackfillPassJobKind] {
		t.Errorf("backfill pass budget %v is not below its timeout", rollupBackfillPassBudget)
	}
}

// NewClient applies the rescue threshold to every client and rejects one
// below the longest worker timeout.
func TestNewClientSetsRescueThreshold(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	cfg := &river.Config{}
	if _, err := NewClient(pool, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.RescueStuckJobsAfter != RescueStuckJobsAfter {
		t.Fatalf("RescueStuckJobsAfter = %v, want %v", cfg.RescueStuckJobsAfter, RescueStuckJobsAfter)
	}
	if _, err := NewClient(pool, &river.Config{RescueStuckJobsAfter: time.Hour}); err == nil {
		t.Fatal("a rescue threshold equal to the longest worker timeout was accepted")
	}
}
