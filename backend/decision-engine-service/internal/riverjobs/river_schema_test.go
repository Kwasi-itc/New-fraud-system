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

const riverTestDatabaseEnv = "DECISION_ENGINE_TEST_DATABASE_URL"

// Regression: with every service on the default River schema, whichever
// worker won the single leader election enqueued only its own periodic jobs,
// so risk_state_prune and training_exclusion_sequence never ran while another
// service's worker led. Another service's worker now leads the legacy schema
// and a third schema; decision-engine must still lead its own schema and
// enqueue both periodic jobs there.
func TestPeriodicJobsAreEnqueuedWhileOtherServicesLeadTheirSchemas(t *testing.T) {
	db := riverTestDatabase(t)
	ctx := context.Background()
	startForeignLeader(t, db, "")
	startForeignLeader(t, db, "foreign_service_queue")
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	workers := river.NewWorkers()
	// Zero-value workers: their queues are deliberately not fetched, so the
	// periodic jobs stay queued for inspection and no worker runs.
	river.AddWorker(workers, &RiskStatePruneWorker{})
	river.AddWorker(workers, &TrainingExclusionSequenceWorker{})
	startServiceClient(t, db, &river.Config{
		ID: "decision-worker-under-test", Workers: workers,
		PeriodicJobs: []*river.PeriodicJob{
			NewRiskStatePrunePeriodicJob(time.Hour, "risk_state_prune"),
			NewTrainingExclusionSequencePeriodicJob(time.Hour, "training_exclusion_sequence"),
		},
		Queues: map[string]river.QueueConfig{"decision_test_unfetched": {MaxWorkers: 1}},
	})
	want := []string{RiskStatePruneArgs{}.Kind(), TrainingExclusionSequenceArgs{}.Kind()}
	waitForRiver(t, "decision periodic jobs in "+Schema, func() (bool, error) {
		var kinds int
		err := db.QueryRow(ctx, "SELECT count(DISTINCT kind) FROM "+riverTable(Schema, "river_job")+" WHERE kind = ANY($1)", want).Scan(&kinds)
		return kinds == len(want), err
	})
	if n := countJobs(t, db, "", "kind = ANY($1)", OwnedJobKinds()); n != 0 {
		t.Fatalf("%d decision jobs written to the legacy schema", n)
	}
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
	scheduled := NewRiverScheduledExecutionEnqueuer(client, 3, ScheduledExecutionQueueName)
	outbox := NewRiverOutboxEventEnqueuer(client, 1, OutboxEventQueueName)
	enqueueBoth := func(tx pgx.Tx) error {
		if err := scheduled.EnqueueTx(ctx, tx, uuid.NewString(), nil); err != nil {
			return err
		}
		return outbox.EnqueueTx(ctx, tx, uuid.NewString(), uuid.NewString(), nil)
	}
	errRollback := errors.New("business failure")
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := enqueueBoth(tx); err != nil {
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
	if err := pgx.BeginFunc(ctx, db, enqueueBoth); err != nil {
		t.Fatal(err)
	}
	if n := countJobs(t, db, Schema, "kind = ANY($1)", []string{ScheduledExecutionArgs{}.Kind(), OutboxEventArgs{}.Kind()}); n != 2 {
		t.Fatalf("committed jobs in %s = %d, want 2", Schema, n)
	}
	if n := countRelations(t, db, "public", "river_job"); n != 0 {
		t.Fatal("insert-only client created or used legacy River tables")
	}
}
