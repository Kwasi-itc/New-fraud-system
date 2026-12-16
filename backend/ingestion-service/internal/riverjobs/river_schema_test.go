package riverjobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

const riverTestDatabaseEnv = "INGESTION_TEST_DATABASE_URL"

// Regression: with every service on the default River schema, whichever
// worker won the single leader election enqueued only its own periodic jobs,
// so ingestion's rollup apply/backfill/profile refresh/training-exclusion jobs
// never ran while another service's worker led. Another service's worker now
// leads the legacy schema and a third schema; ingestion must still lead its
// own schema and enqueue every periodic job there.
func TestPeriodicJobsAreEnqueuedWhileOtherServicesLeadTheirSchemas(t *testing.T) {
	db := riverTestDatabase(t)
	ctx := context.Background()
	startForeignLeader(t, db, "")
	startForeignLeader(t, db, "foreign_service_queue")
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	workers := river.NewWorkers()
	// Zero-value workers: the rollup queue is deliberately not fetched, so the
	// periodic jobs stay queued for inspection and no worker runs.
	river.AddWorker(workers, &RollupApplyWorker{})
	river.AddWorker(workers, &RollupApplyPassWorker{})
	river.AddWorker(workers, &RollupBackfillPassWorker{})
	river.AddWorker(workers, &RollupReconcileWorker{})
	river.AddWorker(workers, &RollupRetentionWorker{})
	river.AddWorker(workers, &ProfileRefreshWorker{})
	river.AddWorker(workers, &TrainingExclusionConsumeWorker{})
	river.AddWorker(workers, &ProfileUrgentRefreshWorker{})
	river.AddWorker(workers, &SeenValueMarkerBackfillWorker{})
	periodic := RollupPeriodicJobs(RollupQueues{Maintenance: RollupQueueName, Apply: RollupApplyQueueName}, StatisticalJobSchedule{
		ApplyInterval: time.Hour, BackfillScanInterval: time.Hour, ReconcileInterval: time.Hour,
		RetentionInterval: time.Hour, ProfileRefresh: time.Hour, TrainingExclusions: time.Hour,
		UrgentProfileRefresh: time.Hour, MarkerBackfill: time.Hour,
	})
	startServiceClient(t, db, &river.Config{
		ID: "ingestion-worker-under-test", Workers: workers, PeriodicJobs: periodic,
		Queues: map[string]river.QueueConfig{"ingestion_test_unfetched": {MaxWorkers: 1}},
	})

	want := []string{RollupApplyPassArgs{}.Kind(), RollupBackfillPassArgs{}.Kind(), RollupReconcileArgs{}.Kind(), RollupRetentionArgs{}.Kind(), ProfileRefreshArgs{}.Kind(),
		ProfileUrgentRefreshArgs{}.Kind(), TrainingExclusionConsumeArgs{}.Kind(), SeenValueMarkerBackfillArgs{}.Kind()}
	if len(periodic) != len(want) {
		t.Fatalf("periodic jobs = %d, want %d", len(periodic), len(want))
	}
	waitForRiver(t, "ingestion periodic jobs in "+Schema, func() (bool, error) {
		var kinds int
		err := db.QueryRow(ctx, "SELECT count(DISTINCT kind) FROM "+riverTable(Schema, "river_job")+" WHERE kind = ANY($1)", want).Scan(&kinds)
		return kinds == len(want), err
	})
	if n := countJobs(t, db, "", "kind = ANY($1)", OwnedJobKinds()); n != 0 {
		t.Fatalf("%d ingestion jobs written to the legacy schema", n)
	}
	// The foreign leaders keep running their own periodic jobs.
	for _, schema := range []string{"", "foreign_service_queue"} {
		waitForRiver(t, "foreign periodic job in "+schema, func() (bool, error) {
			return countJobs(t, db, schema, "kind = 'foreign_service_periodic'") == 1, nil
		})
	}
}

// The API's insert-only client and the business transaction share one
// transaction: the job exists in Schema exactly when the transaction commits.
func TestEnqueueTxIsAtomicWithTheBusinessTransaction(t *testing.T) {
	db := riverTestDatabase(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	uploads := NewRiverUploadLogEnqueuer(client, 3, UploadLogQueueName)
	deferred := NewRiverDeferredIngestEnqueuer(client, 3, DeferredIngestQueueName)
	rolledBack, committed := uuid.New(), uuid.New()
	errRollback := errors.New("business failure")
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := uploads.EnqueueTx(ctx, tx, rolledBack, nil); err != nil {
			return err
		}
		if err := deferred.EnqueueTx(ctx, tx, rolledBack, nil); err != nil {
			return err
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("rollback transaction: %v", err)
	}
	if n := countJobs(t, db, Schema, "true"); n != 0 {
		t.Fatalf("rolled-back transaction left %d jobs", n)
	}
	if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := uploads.EnqueueTx(ctx, tx, committed, nil); err != nil {
			return err
		}
		return deferred.EnqueueTx(ctx, tx, committed, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if n := countJobs(t, db, Schema, "kind = ANY($1) AND queue = ANY($2)", []string{UploadLogArgs{}.Kind(), DeferredIngestArgs{}.Kind()}, []string{UploadLogQueueName, DeferredIngestQueueName}); n != 2 {
		t.Fatalf("committed jobs in %s = %d, want 2", Schema, n)
	}
	if n := countRelations(t, db, "public", "river_job"); n != 0 {
		t.Fatal("insert-only client created or used legacy River tables")
	}
}

func TestTrainingExclusionTicksShareOneOutstandingJob(t *testing.T) {
	db := riverTestDatabase(t)
	ctx := t.Context()
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	insert := func() int64 {
		t.Helper()
		client, err := NewClient(db, &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		args := TrainingExclusionConsumeArgs{}
		opts := periodicUnique(args, time.Second)
		if opts.ByPeriod != 0 {
			t.Fatal("a time window would allow another job while one is running")
		}
		result, err := client.Insert(ctx, args, &river.InsertOpts{Queue: RollupQueueName, UniqueOpts: opts})
		if err != nil {
			t.Fatal(err)
		}
		return result.Job.ID
	}
	id := insert()
	if insert() != id {
		t.Fatal("another client stacked a second available consumer")
	}
	setState := func(state string) {
		t.Helper()
		_, err := db.Exec(ctx, "UPDATE "+riverTable(Schema, "river_job")+
			" SET state=$2::text::"+riverTable(Schema, "river_job_state")+
			" , finalized_at=CASE WHEN $2::text='completed' THEN now() END WHERE id=$1", id, state)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []string{"running", "retryable", "scheduled"} {
		setState(state)
		if insert() != id {
			t.Fatalf("stacked another worker during %s", state)
		}
	}
	setState("completed")
	if insert() == id {
		t.Fatal("completion suppressed the next cursor pass")
	}
}
