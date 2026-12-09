package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// recordingBackfillEnqueuer stands in for River's InsertTx: it proves the
// job insert runs in the creating transaction and can fail it.
type recordingBackfillEnqueuer struct {
	mu   sync.Mutex
	jobs []string
	fail bool
}

func (e *recordingBackfillEnqueuer) EnqueueBackfillTx(ctx context.Context, tx pgx.Tx, tenantID, backfillID string) error {
	var visible bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.training_exclusion_backfills WHERE tenant_id = $1 AND id = $2)`, tenantID, backfillID).Scan(&visible); err != nil || !visible {
		return errors.New("backfill row is not visible in the enqueuing transaction")
	}
	if e.fail {
		return errors.New("enqueue failed")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.jobs = append(e.jobs, backfillID)
	return nil
}

// failingBackfillStore fails the decision read, to exercise failure records.
type failingBackfillStore struct{ TrainingExclusionBackfillStore }

func (failingBackfillStore) NextDecisions(context.Context, string, decision.Outcome, time.Time, *time.Time, string, int) ([]decision.Decision, error) {
	return nil, errors.New("decision read failed")
}

func installFixtureIdentity(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	execOrFatal(t, pool, `CREATE SCHEMA IF NOT EXISTS identity; CREATE TABLE IF NOT EXISTS identity.fixture_authority(allowed boolean);
		INSERT INTO identity.fixture_authority SELECT true WHERE NOT EXISTS (SELECT 1 FROM identity.fixture_authority);
		CREATE OR REPLACE FUNCTION identity.authorize_capability_v1(text,uuid,uuid,bigint,text,boolean) RETURNS boolean LANGUAGE sql AS 'SELECT allowed FROM identity.fixture_authority'`)
}

// seedBackfillDecisions inserts n decisions of outcome for tenant, one
// second apart ending at end, and returns their ids (oldest first).
func seedBackfillDecisions(t *testing.T, pool *pgxpool.Pool, tenant, scenarioID, iterationID, outcome string, n int, end time.Time) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, created_at)
		SELECT gen_random_uuid(), $1, $2, $3, $4 || '-' || g, 'transactions', $4, $5::timestamptz - make_interval(secs => $6 - g)
		FROM generate_series(1, $6::int) g RETURNING id`, tenant, scenarioID, iterationID, outcome, end, n)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func seedBackfillScenario(t *testing.T, pool *pgxpool.Pool, tenant string) (string, string) {
	t.Helper()
	scenarioID, iterationID := uuid.NewString(), uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,'Backfill','transactions',now(),now())`, scenarioID, tenant)
	execOrFatal(t, pool, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iterationID, scenarioID, tenant)
	return scenarioID, iterationID
}

func countDecisionExclusions(t *testing.T, pool *pgxpool.Pool, tenant string) (total, pending int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE change_seq IS NULL) FROM core.training_exclusions
		WHERE tenant_id = $1 AND source = 'decision_outcome'`, tenant).Scan(&total, &pending); err != nil {
		t.Fatal(err)
	}
	return total, pending
}

// TestIntegrationTrainingExclusionBackfill covers the backfill end to end
// against the real tables: start (authority, idempotent replay, one active
// per tenant, enqueue in the same transaction and its rollback), keyset
// progress across attempts, idempotency against live exclusions, the
// sequencer publishing backfilled rows, tenant isolation, concurrent
// runners and failure records.
func TestIntegrationTrainingExclusionBackfill(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	installFixtureIdentity(t, pool)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	scenarioID, iterationID := seedBackfillScenario(t, pool, tenant.String())
	declines := seedBackfillDecisions(t, pool, tenant.String(), scenarioID, iterationID, "decline", 7, now.Add(-time.Hour))
	seedBackfillDecisions(t, pool, tenant.String(), scenarioID, iterationID, "block_and_review", 5, now.Add(-time.Hour))
	seedBackfillDecisions(t, pool, tenant.String(), scenarioID, iterationID, "approve", 6, now.Add(-time.Hour))
	// After the upper bound: recorded by its own decision transaction.
	seedBackfillDecisions(t, pool, tenant.String(), scenarioID, iterationID, "decline", 1, now.Add(time.Minute))
	otherScenario, otherIteration := seedBackfillScenario(t, pool, other.String())
	seedBackfillDecisions(t, pool, other.String(), otherScenario, otherIteration, "decline", 3, now.Add(-time.Hour))

	// One decline already has its live exclusion (decision transaction; its
	// fixture fields are synthetic, so the field check below skips it).
	live, ok := training.ForDecisionOutcome(decision.Decision{ID: declines[2], TenantID: tenant.String(), ObjectType: "transactions",
		ObjectID: "decline-3", Outcome: decision.OutcomeDecline, CreatedAt: now.Add(-time.Hour)}, uuid.NewString(), now.Add(-time.Hour))
	if !ok {
		t.Fatal("decline records no exclusion")
	}
	if _, err := storepostgres.NewTrainingExclusionRepository(pool).CreateMany(ctx, []training.Exclusion{live}); err != nil {
		t.Fatal(err)
	}

	const readCap, writeCap = "lists:read", "lists:write"
	principal := func(tenantID uuid.UUID, subject string, caps ...string) context.Context {
		m := map[string]bool{}
		for _, c := range caps {
			m[c] = true
		}
		return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalUser, Subject: subject, TenantID: tenantID, SessionID: uuid.New(), AuthzVersion: 1, Capabilities: m})
	}
	enqueuer := &recordingBackfillEnqueuer{}
	svc := TrainingExclusionBackfillService{
		Tx: storepostgres.NewTransactionManager(pool), Reader: storepostgres.NewTrainingExclusionBackfillStore(pool),
		StoreFor: func(tx pgx.Tx) TrainingExclusionBackfillStore {
			return storepostgres.NewTrainingExclusionBackfillStore(tx)
		},
		Enqueuer: enqueuer, IDs: uuidGeneratorForTest{}, Clock: fixedClock{now: now},
		BatchSize: 3, MaxBatchesPerRun: 2, ReadCapability: readCap, WriteCapability: writeCap,
	}
	admin := principal(tenant, "admin-1", readCap, writeCap)

	if _, _, err := svc.Start(principal(tenant, "reader", readCap), tenant.String(), training.BackfillCommand{OperationID: uuid.NewString()}); !isForbidden(err) {
		t.Fatalf("start without write capability: %v", err)
	}
	if _, _, err := svc.Start(admin, other.String(), training.BackfillCommand{OperationID: uuid.NewString()}); !isForbidden(err) {
		t.Fatalf("start for another tenant: %v", err)
	}
	if _, _, err := svc.Start(admin, tenant.String(), training.BackfillCommand{OperationID: "nope"}); !isTrainingError(err, 400) {
		t.Fatalf("bad operation id: %v", err)
	}
	// Enqueue failure rolls the backfill back.
	failing := svc
	failing.Enqueuer = &recordingBackfillEnqueuer{fail: true}
	if _, _, err := failing.Start(admin, tenant.String(), training.BackfillCommand{OperationID: uuid.NewString()}); err == nil {
		t.Fatal("start succeeded although the job could not be enqueued")
	}
	if items, err := svc.List(admin, tenant.String()); err != nil || len(items) != 0 {
		t.Fatalf("backfill survived the failed enqueue: %#v %v", items, err)
	}

	op := uuid.NewString()
	started, created, err := svc.Start(admin, tenant.String(), training.BackfillCommand{OperationID: op})
	if err != nil || !created || started.Status != training.BackfillQueued || !started.UpperBound.Equal(now) || len(enqueuer.jobs) != 1 {
		t.Fatalf("start = %#v %v %v jobs %v", started, created, err, enqueuer.jobs)
	}
	if replay, created, err := svc.Start(admin, tenant.String(), training.BackfillCommand{OperationID: op}); err != nil || created || replay.ID != started.ID || len(enqueuer.jobs) != 1 {
		t.Fatalf("replay = %#v %v %v", replay, created, err)
	}
	if _, _, err := svc.Start(principal(tenant, "admin-2", writeCap), tenant.String(), training.BackfillCommand{OperationID: op}); !isTrainingError(err, 409) {
		t.Fatalf("operation reuse by another actor: %v", err)
	}
	var active *ActiveBackfillError
	if _, _, err := svc.Start(admin, tenant.String(), training.BackfillCommand{OperationID: uuid.NewString()}); !errors.As(err, &active) || active.Active.ID != started.ID {
		t.Fatalf("second active backfill: %v", err)
	}

	// First attempt: two batches of three over block_and_review (3, then a
	// short 2 that moves the cursor to decline), then it yields.
	done, err := svc.Run(ctx, tenant.String(), started.ID, 1, 10)
	if err != nil || done {
		t.Fatalf("first attempt done=%v err=%v", done, err)
	}
	progress, err := svc.Get(admin, tenant.String(), started.ID)
	if err != nil || progress.Status != training.BackfillRunning || progress.ScannedCount != 5 || progress.Batches != 2 || progress.StartedAt == nil ||
		progress.CursorOutcome != "decline" || progress.CursorCreatedAt != nil {
		t.Fatalf("progress after one attempt: %#v %v", progress, err)
	}
	// Second attempt: decline keyset, cursor inside the phase.
	if done, err = svc.Run(ctx, tenant.String(), started.ID, 1, 10); err != nil || done {
		t.Fatalf("second attempt done=%v err=%v", done, err)
	}
	if progress, _ = svc.Get(admin, tenant.String(), started.ID); progress.ScannedCount != 11 || progress.CursorOutcome != "decline" || progress.CursorCreatedAt == nil {
		t.Fatalf("progress after two attempts: %#v", progress)
	}
	for !done {
		if done, err = svc.Run(ctx, tenant.String(), started.ID, 1, 10); err != nil {
			t.Fatal(err)
		}
	}
	final, err := svc.Get(admin, tenant.String(), started.ID)
	if err != nil || final.Status != training.BackfillCompleted || final.CompletedAt == nil || final.ScannedCount != 12 || final.InsertedCount != 11 {
		t.Fatalf("final = %#v %v", final, err)
	}
	total, pending := countDecisionExclusions(t, pool, tenant.String())
	if total != 12 || pending != 12 {
		t.Fatalf("exclusions total %d pending %d, want 12 pending (sequencer publishes them)", total, pending)
	}
	var wrong int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions e JOIN core.decisions d ON d.tenant_id = e.tenant_id AND d.id = e.decision_id
		WHERE e.tenant_id = $1 AND e.id <> $2 AND (e.source_ref <> d.id::text OR e.object_id <> d.object_id OR e.excluded_at <> d.created_at
		  OR e.reason_code <> CASE d.outcome WHEN 'decline' THEN 'decision_decline' ELSE 'decision_block_and_review' END)`, tenant, live.ID).Scan(&wrong); err != nil || wrong != 0 {
		t.Fatalf("exclusions differ from the decision transaction's: %d %v", wrong, err)
	}
	if total, _ := countDecisionExclusions(t, pool, other.String()); total != 0 {
		t.Fatalf("other tenant got %d exclusions", total)
	}
	// The sequencer publishes backfilled rows like live ones.
	seq := NewTrainingExclusionSequenceService(storepostgres.NewTrainingExclusionSequencer(pool), 100, 10)
	if _, err := seq.SequencePending(ctx); err != nil {
		t.Fatal(err)
	}
	if _, pending := countDecisionExclusions(t, pool, tenant.String()); pending != 0 {
		t.Fatalf("%d backfilled exclusions not sequenced", pending)
	}
	// A completed backfill is a no-op; a new one is allowed and idempotent.
	if done, err := svc.Run(ctx, tenant.String(), started.ID, 1, 10); err != nil || !done {
		t.Fatalf("rerun of a completed backfill: %v %v", done, err)
	}
	again, _, err := svc.Start(admin, tenant.String(), training.BackfillCommand{OperationID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	for done = false; !done; {
		if done, err = svc.Run(ctx, tenant.String(), again.ID, 1, 10); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := svc.Get(admin, tenant.String(), again.ID); b.ScannedCount != 12 || b.InsertedCount != 0 {
		t.Fatalf("second backfill %#v", b)
	}
	if _, err := svc.Get(principal(other, "admin-1", readCap), other.String(), started.ID); !isTrainingError(err, 404) {
		t.Fatalf("cross-tenant get: %v", err)
	}

	// Concurrent runners of one backfill: batches serialize on the row lock
	// and every decision is scanned exactly once.
	seedBackfillDecisions(t, pool, other.String(), otherScenario, otherIteration, "block_and_review", 40, now.Add(-time.Hour))
	otherAdmin := principal(other, "admin-9", readCap, writeCap)
	concurrent, _, err := svc.Start(otherAdmin, other.String(), training.BackfillCommand{OperationID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				done, err := svc.Run(ctx, other.String(), concurrent.ID, 1, 10)
				if err != nil || done {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := svc.Get(otherAdmin, other.String(), concurrent.ID); b.Status != training.BackfillCompleted || b.ScannedCount != 43 || b.InsertedCount != 43 {
		t.Fatalf("concurrent runners %#v", b)
	}

	// Failures are recorded; the last allowed attempt marks the backfill
	// failed, and a failed backfill frees the tenant's active slot.
	third := uuid.New()
	thirdScenario, thirdIteration := seedBackfillScenario(t, pool, third.String())
	seedBackfillDecisions(t, pool, third.String(), thirdScenario, thirdIteration, "decline", 2, now.Add(-time.Hour))
	thirdAdmin := principal(third, "admin-3", readCap, writeCap)
	broken, _, err := svc.Start(thirdAdmin, third.String(), training.BackfillCommand{OperationID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	faulty := svc
	faulty.StoreFor = func(tx pgx.Tx) TrainingExclusionBackfillStore {
		return failingBackfillStore{storepostgres.NewTrainingExclusionBackfillStore(tx)}
	}
	if _, err := faulty.Run(ctx, third.String(), broken.ID, 1, 2); err == nil {
		t.Fatal("failing run returned no error")
	}
	if b, _ := svc.Get(thirdAdmin, third.String(), broken.ID); b.Status != training.BackfillRunning && b.Status != training.BackfillQueued || b.Attempts != 1 || !strings.Contains(b.LastError, "decision read failed") {
		t.Fatalf("after a failed attempt: %#v", b)
	}
	if _, err := faulty.Run(ctx, third.String(), broken.ID, 2, 2); err == nil {
		t.Fatal("final failing run returned no error")
	}
	if b, _ := svc.Get(thirdAdmin, third.String(), broken.ID); b.Status != training.BackfillFailed || b.Attempts != 2 {
		t.Fatalf("after the final attempt: %#v", b)
	}
	if _, created, err := svc.Start(thirdAdmin, third.String(), training.BackfillCommand{OperationID: uuid.NewString()}); err != nil || !created {
		t.Fatalf("restart after failure: %v %v", created, err)
	}
	// Revoked authority cannot start a backfill.
	execOrFatal(t, pool, `UPDATE identity.fixture_authority SET allowed = false`)
	if _, _, err := svc.Start(admin, tenant.String(), training.BackfillCommand{OperationID: uuid.NewString()}); !isForbidden(err) {
		t.Fatalf("revoked authority: %v", err)
	}
}

// TestIntegrationTrainingExclusionBackfillPlanAndDecisionPathImpact pins
// the backfill's decision read and measures the decision transaction's
// exclusion insert with and without a backfill running.
func TestIntegrationTrainingExclusionBackfillPlanAndDecisionPathImpact(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	scenarioID, iterationID := seedBackfillScenario(t, pool, tenant)
	// 60k decisions for the tenant (12k decline, 6k block_and_review, the
	// rest approve) and 60k for 19 other tenants.
	execOrFatal(t, pool, `
		INSERT INTO core.decisions (id, tenant_id, scenario_id, scenario_iteration_id, object_id, object_type, outcome, created_at)
		SELECT gen_random_uuid(), CASE WHEN g % 2 = 0 THEN $1::uuid ELSE ('00000000-0000-4000-8000-' || lpad((g % 19)::text, 12, '0'))::uuid END,
		       $2, $3, 'txn-' || g, 'transactions',
		       CASE WHEN g % 20 IN (0, 2) THEN 'decline' WHEN g % 20 = 4 THEN 'block_and_review' ELSE 'approve' END,
		       $4::timestamptz - make_interval(secs => g)
		FROM generate_series(1, 120000) g`, tenant, scenarioID, iterationID, now)
	execOrFatal(t, pool, `ANALYZE core.decisions`)

	rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+storepostgres.BackfillDecisionsSQLForTests,
		tenant, "decline", now, now.Add(-24*time.Hour), uuid.NewString(), 500)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	t.Logf("backfill decision read plan:\n%s", plan)
	if !strings.Contains(plan, "decisions_tenant_outcome_created_idx") || strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "Sort") {
		t.Fatalf("backfill decision read is not a keyset range of decisions_tenant_outcome_created_idx")
	}

	installFixtureIdentity(t, pool)
	svc := TrainingExclusionBackfillService{
		Tx: storepostgres.NewTransactionManager(pool), Reader: storepostgres.NewTrainingExclusionBackfillStore(pool),
		StoreFor: func(tx pgx.Tx) TrainingExclusionBackfillStore {
			return storepostgres.NewTrainingExclusionBackfillStore(tx)
		},
		Enqueuer: &recordingBackfillEnqueuer{}, IDs: uuidGeneratorForTest{}, Clock: fixedClock{now: now},
		BatchSize: DefaultTrainingBackfillBatchSize, MaxBatchesPerRun: 1000, ReadCapability: "lists:read", WriteCapability: "lists:write",
	}
	admin := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalUser, Subject: "admin", TenantID: uuid.MustParse(tenant), SessionID: uuid.New(),
		AuthzVersion: 1, Capabilities: map[string]bool{"lists:read": true, "lists:write": true}})

	// The decision transaction's exclusion write: one CreateMany row in a
	// short transaction, as decision_service does.
	repoTx := storepostgres.NewTransactionManager(pool)
	measure := func(n int) []time.Duration {
		out := make([]time.Duration, 0, n)
		for i := 0; i < n; i++ {
			decisionID := uuid.NewString()
			item, _ := training.ForDecisionOutcome(decision.Decision{ID: decisionID, TenantID: tenant, ObjectType: "transactions", ObjectID: "live-" + decisionID,
				Outcome: decision.OutcomeDecline, CreatedAt: time.Now().UTC()}, uuid.NewString(), time.Now().UTC())
			start := time.Now()
			if err := repoTx.Run(ctx, func(store ports.MutationStore) error {
				_, err := store.TrainingExclusions().CreateMany(ctx, []training.Exclusion{item})
				return err
			}); err != nil {
				t.Error(err)
			}
			out = append(out, time.Since(start))
		}
		sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
		return out
	}
	quantiles := func(d []time.Duration) (time.Duration, time.Duration) { return d[len(d)/2], d[len(d)*99/100] }
	baseP50, baseP99 := quantiles(measure(400))

	backfill, _, err := svc.Start(admin, tenant, training.BackfillCommand{OperationID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	var backfillDuration time.Duration
	doneCh := make(chan error, 1)
	go func() {
		start := time.Now()
		for {
			done, err := svc.Run(ctx, tenant, backfill.ID, 1, 10)
			if err != nil || done {
				backfillDuration = time.Since(start)
				doneCh <- err
				return
			}
		}
	}()
	var during []time.Duration
	for {
		during = append(during, measure(50)...)
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatal(err)
			}
			sort.Slice(during, func(i, j int) bool { return during[i] < during[j] })
			p50, p99 := quantiles(during)
			b, _ := svc.Get(admin, tenant, backfill.ID)
			batchAvg := backfillDuration / time.Duration(max(1, b.Batches))
			t.Logf("decision-path exclusion insert: alone p50 %s p99 %s; during backfill p50 %s p99 %s (%d samples)", baseP50, baseP99, p50, p99, len(during))
			t.Logf("backfill: scanned %d, inserted %d, %d batches of %d in %s (avg %s per batch transaction, no pause)",
				b.ScannedCount, b.InsertedCount, b.Batches, DefaultTrainingBackfillBatchSize, backfillDuration, batchAvg)
			if b.Status != training.BackfillCompleted || b.ScannedCount != 18000 {
				t.Fatalf("backfill %#v", b)
			}
			if p99 > 50*time.Millisecond {
				t.Fatalf("decision-path exclusion insert p99 %s during a backfill", p99)
			}
			return
		default:
		}
	}
}
