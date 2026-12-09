package riverjobs

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

const riverTestDatabaseEnv = "SCREENING_TEST_DATABASE_URL"

// Regression: on the shared default schema the screening worker could win the
// single River leader election, so no other service's periodic jobs ran, and a
// foreign leader's rescuer discarded stuck screening jobs it had no worker for.
// With other services leading the legacy schema and their own schema, the
// screening worker must lead its own schema (and run its maintenance there).
func TestWorkerLeadsItsOwnSchemaWhileOtherServicesLeadTheirs(t *testing.T) {
	db := riverTestDatabase(t)
	ctx := context.Background()
	startForeignLeader(t, db, "")
	startForeignLeader(t, db, "foreign_service_queue")
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, &ScreeningWorker{})
	river.AddWorker(workers, &MonitoredObjectWorker{})
	river.AddWorker(workers, &DatasetJobWorker{})
	startServiceClient(t, db, &river.Config{
		ID: "screening-worker-under-test", Workers: workers,
		Queues: map[string]river.QueueConfig{"screening_test_unfetched": {MaxWorkers: 1}},
	})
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
	screenings := NewRiverScreeningEnqueuer(client, IntakeMaxAttempts, ScreeningQueueName)
	datasets := NewRiverDatasetJobEnqueuer(client, 1, DatasetJobQueueName)
	monitored := NewRiverMonitoredObjectEnqueuer(client, IntakeMaxAttempts, MonitoredObjectQueueName)
	enqueueAll := func(tx pgx.Tx) error {
		tenant := uuid.NewString()
		if err := screenings.EnqueueTx(ctx, tx, tenant, uuid.NewString(), nil); err != nil {
			return err
		}
		if err := datasets.EnqueueTx(ctx, tx, tenant, uuid.NewString(), nil); err != nil {
			return err
		}
		return monitored.EnqueueTx(ctx, tx, tenant, uuid.NewString(), nil)
	}
	errRollback := errors.New("business failure")
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := enqueueAll(tx); err != nil {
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
	if err := pgx.BeginFunc(ctx, db, enqueueAll); err != nil {
		t.Fatal(err)
	}
	if n := countJobs(t, db, Schema, "kind = ANY($1)", OwnedJobKinds()); n != 3 {
		t.Fatalf("committed jobs in %s = %d, want 3", Schema, n)
	}
	if n := countRelations(t, db, "public", "river_job"); n != 0 {
		t.Fatal("insert-only client created or used legacy River tables")
	}
}
