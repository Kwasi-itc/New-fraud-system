package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratepostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// All tests in this file require DECISION_ENGINE_TEST_DATABASE_URL and run in
// a freshly created disposable database (see riskIntegrationPool).

func execOrFatal(t *testing.T, pool *pgxpool.Pool, stmt string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), stmt, args...); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// seedExclusionDecision inserts the core rows a decision needs and returns the
// decision id.
func seedExclusionDecision(t *testing.T, pool *pgxpool.Pool, tenant, outcome, objectID string) (decisionID, scenarioID string) {
	t.Helper()
	scenarioID, iteration := uuid.NewString(), uuid.NewString()
	decisionID = uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES($1,'Exclusions',$2,'active',now(),now()) ON CONFLICT DO NOTHING`, tenant, "excl_"+strings.ReplaceAll(tenant, "-", ""))
	execOrFatal(t, pool, `INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES($1,$2,$3,'transactions',now(),now())`, scenarioID, tenant, "Exclusions "+scenarioID)
	execOrFatal(t, pool, `INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES($1,$2,$3,1,'live',now())`, iteration, scenarioID, tenant)
	execOrFatal(t, pool, `INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at) VALUES($1,$2,$3,$4,$5,'transactions',$6,now())`, decisionID, tenant, scenarioID, iteration, objectID, outcome)
	return decisionID, scenarioID
}

func manualExclusion(tenant, objectID string, at time.Time) training.Exclusion {
	return training.Exclusion{
		ID: uuid.NewString(), TenantID: tenant, Scope: training.ScopeRecord, ObjectType: "transactions", ObjectID: objectID,
		Source: training.SourceManual, SourceRef: uuid.NewString(), ReasonCode: "confirmed_fraud", Note: "analyst note",
		ActorID: "analyst-1", RequestHash: "hash-1", ExcludedAt: at,
	}
}

func decisionExclusion(tenant, objectID string, at time.Time) training.Exclusion {
	decisionID := uuid.NewString()
	return training.Exclusion{
		ID: uuid.NewString(), TenantID: tenant, Scope: training.ScopeRecord, ObjectType: "transactions", ObjectID: objectID,
		Source: training.SourceDecisionOutcome, SourceRef: decisionID, DecisionID: decisionID, ReasonCode: training.ReasonDecisionDecline, ExcludedAt: at,
	}
}

type feedRow struct {
	id     string
	seq    int64
	active bool
}

// readFeed is the consumer contract: rows with change_seq > cursor, ascending.
func readFeed(ctx context.Context, pool *pgxpool.Pool, cursor int64, limit int) ([]feedRow, error) {
	rows, err := pool.Query(ctx, `SELECT exclusion_id::text, change_seq, active FROM core.training_exclusions_v1 WHERE change_seq > $1 ORDER BY change_seq LIMIT $2`, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []feedRow
	for rows.Next() {
		var r feedRow
		if err := rows.Scan(&r.id, &r.seq, &r.active); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func TestIntegrationTrainingExclusionFeedNeverSkipsALateCommit(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	sequencer := storepostgres.NewTrainingExclusionSequencer(pool)

	// Transaction A writes first but commits last.
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback(ctx)
	early := decisionExclusion(tenant, "txn-early", base)
	if n, err := storepostgres.NewTrainingExclusionRepository(txA).CreateMany(ctx, []training.Exclusion{early}); err != nil || n != 1 {
		t.Fatalf("A insert = %d, %v", n, err)
	}
	late := decisionExclusion(tenant, "txn-late", base)
	if n, err := storepostgres.NewTrainingExclusionRepository(pool).CreateMany(ctx, []training.Exclusion{late}); err != nil || n != 1 {
		t.Fatalf("B insert = %d, %v", n, err)
	}

	assigned, acquired, err := sequencer.AssignChangeSequence(ctx, 100)
	if err != nil || !acquired || assigned != 1 {
		t.Fatalf("first sequencing = %d %v %v (only B is committed)", assigned, acquired, err)
	}
	feed, err := readFeed(ctx, pool, 0, 100)
	if err != nil || len(feed) != 1 || feed[0].id != late.ID {
		t.Fatalf("feed after B = %#v, %v", feed, err)
	}
	cursor := feed[0].seq

	if err := txA.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// A committed after the consumer advanced past B. Because writers never
	// draw numbers, A is still pending and receives a number above the cursor.
	if assigned, _, err := sequencer.AssignChangeSequence(ctx, 100); err != nil || assigned != 1 {
		t.Fatalf("second sequencing = %d, %v", assigned, err)
	}
	feed, err = readFeed(ctx, pool, cursor, 100)
	if err != nil || len(feed) != 1 || feed[0].id != early.ID || feed[0].seq <= cursor {
		t.Fatalf("late commit missed by cursor %d: %#v, %v", cursor, feed, err)
	}

	// A sequencer whose transaction is still open holds the lock; another
	// sequencer does nothing rather than drawing numbers that could commit
	// out of order.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := storepostgres.NewTrainingExclusionRepository(pool).CreateMany(ctx, []training.Exclusion{decisionExclusion(tenant, "txn-3", base)}); err != nil {
		t.Fatal(err)
	}
	var held int
	if err := holder.QueryRow(ctx, `SELECT core.assign_training_exclusion_sequence(1)`).Scan(&held); err != nil || held != 1 {
		t.Fatalf("holder sequenced %d, %v", held, err)
	}
	if assigned, acquired, err := sequencer.AssignChangeSequence(ctx, 100); err != nil || acquired || assigned != 0 {
		t.Fatalf("contended sequencer = %d %v %v", assigned, acquired, err)
	}
	if feed, _ := readFeed(ctx, pool, cursor, 100); len(feed) != 1 {
		t.Fatalf("uncommitted sequencer numbers visible: %#v", feed)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// The rolled-back assignment leaves the row pending; it is sequenced again.
	if assigned, _, err := sequencer.AssignChangeSequence(ctx, 100); err != nil || assigned != 1 {
		t.Fatalf("after holder rollback = %d, %v", assigned, err)
	}
}

// TestIntegrationTrainingExclusionFeedConcurrency runs writers that commit out
// of order (and sometimes roll back), two competing sequencers and a cursor
// consumer at the same time. The consumer must see every committed row exactly
// once, in strictly increasing change_seq order, and never a rolled-back row.
func TestIntegrationTrainingExclusionFeedConcurrency(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tenants := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	sequencer := storepostgres.NewTrainingExclusionSequencer(pool)

	const writers, txPerWriter = 8, 25
	var committed, rolledBack sync.Map
	var writersDone atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < txPerWriter; i++ {
				tenant := tenants[rng.Intn(len(tenants))]
				items := make([]training.Exclusion, 1+rng.Intn(3))
				for j := range items {
					items[j] = decisionExclusion(tenant, fmt.Sprintf("w%d-%d-%d", w, i, j), base)
				}
				tx, err := pool.Begin(ctx)
				if err != nil {
					errs <- err
					return
				}
				if _, err := storepostgres.NewTrainingExclusionRepository(tx).CreateMany(ctx, items); err != nil {
					_ = tx.Rollback(ctx)
					errs <- err
					return
				}
				// Hold the transaction open for a random time so commits land
				// out of insertion order and interleave with sequencer runs.
				time.Sleep(time.Duration(rng.Intn(4000)) * time.Microsecond)
				if rng.Intn(10) == 0 {
					_ = tx.Rollback(ctx)
					for _, item := range items {
						rolledBack.Store(item.ID, true)
					}
					continue
				}
				if err := tx.Commit(ctx); err != nil {
					errs <- err
					return
				}
				for _, item := range items {
					committed.Store(item.ID, true)
				}
			}
		}(w)
	}
	var seqWG sync.WaitGroup
	for s := 0; s < 2; s++ {
		seqWG.Add(1)
		go func() {
			defer seqWG.Done()
			for !writersDone.Load() {
				if _, _, err := sequencer.AssignChangeSequence(ctx, 7); err != nil {
					errs <- err
					return
				}
				time.Sleep(500 * time.Microsecond)
			}
		}()
	}
	seen := map[string]int64{}
	var cursor int64
	var consumerErr error
	consume := func() int {
		feed, err := readFeed(ctx, pool, cursor, 50)
		if err != nil {
			consumerErr = err
			return 0
		}
		for _, row := range feed {
			if row.seq <= cursor {
				consumerErr = fmt.Errorf("change_seq %d not above cursor %d", row.seq, cursor)
				return 0
			}
			if prev, dup := seen[row.id]; dup {
				consumerErr = fmt.Errorf("row %s delivered twice (%d, %d)", row.id, prev, row.seq)
				return 0
			}
			seen[row.id] = row.seq
			cursor = row.seq
		}
		return len(feed)
	}
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		for !writersDone.Load() && consumerErr == nil {
			consume()
			time.Sleep(300 * time.Microsecond)
		}
	}()
	wg.Wait()
	writersDone.Store(true)
	seqWG.Wait()
	<-consumerDone
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if consumerErr != nil {
		t.Fatal(consumerErr)
	}
	// Drain: sequence whatever is pending, then read to the end.
	for {
		assigned, acquired, err := sequencer.AssignChangeSequence(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if acquired && assigned == 0 {
			break
		}
	}
	for consume() > 0 {
	}
	if consumerErr != nil {
		t.Fatal(consumerErr)
	}
	want := 0
	committed.Range(func(key, _ any) bool {
		want++
		if _, ok := seen[key.(string)]; !ok {
			t.Errorf("committed row %s never delivered to the cursor consumer", key)
		}
		return true
	})
	rolledBack.Range(func(key, _ any) bool {
		if _, ok := seen[key.(string)]; ok {
			t.Errorf("rolled-back row %s delivered", key)
		}
		return true
	})
	if len(seen) != want || want == 0 {
		t.Fatalf("delivered %d rows, committed %d", len(seen), want)
	}
	var pending int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions WHERE change_seq IS NULL`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after drain = %d, %v", pending, err)
	}
	t.Logf("delivered %d committed rows exactly once; %d rolled back", want, func() int {
		n := 0
		rolledBack.Range(func(_, _ any) bool { n++; return true })
		return n
	}())
}

func TestIntegrationTrainingExclusionReversalReentersFeedAndGuards(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	repo := storepostgres.NewTrainingExclusionRepository(pool)
	sequencer := storepostgres.NewTrainingExclusionSequencer(pool)

	manual, created, err := repo.Create(ctx, manualExclusion(tenant, "txn-1", base))
	if err != nil || !created || manual.ChangeSeq != nil || !manual.Active() {
		t.Fatalf("create = %#v %v %v", manual, created, err)
	}
	system := decisionExclusion(tenant, "txn-2", base)
	if _, err := repo.CreateMany(ctx, []training.Exclusion{system}); err != nil {
		t.Fatal(err)
	}
	if n, _, err := sequencer.AssignChangeSequence(ctx, 100); err != nil || n != 2 {
		t.Fatalf("sequenced %d, %v", n, err)
	}
	first, _ := repo.Get(ctx, tenant, manual.ID)
	if first.ChangeSeq == nil {
		t.Fatal("manual exclusion not sequenced")
	}
	cursor := *first.ChangeSeq

	reversed, err := repo.Reverse(ctx, tenant, manual.ID, "analyst-2", "false positive", uuid.NewString(), base.Add(time.Hour))
	if err != nil || reversed.Active() || reversed.ChangeSeq != nil || reversed.ReversedBy != "analyst-2" {
		t.Fatalf("reverse = %#v, %v", reversed, err)
	}
	if n, _, err := sequencer.AssignChangeSequence(ctx, 100); err != nil || n != 1 {
		t.Fatalf("reversal sequenced %d, %v", n, err)
	}
	feed, err := readFeed(ctx, pool, cursor, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range feed {
		if row.id == manual.ID {
			found = row.seq > cursor && !row.active
		}
	}
	if !found {
		t.Fatalf("reversal not visible to a cursor consumer past %d: %#v", cursor, feed)
	}
	if _, err := repo.Reverse(ctx, tenant, manual.ID, "analyst-3", "again", uuid.NewString(), base); err == nil {
		t.Fatal("second reversal accepted")
	}
	if _, err := repo.Reverse(ctx, tenant, system.ID, "analyst-3", "not allowed", uuid.NewString(), base); err == nil {
		t.Fatal("system-source exclusion reversed")
	}

	for name, stmt := range map[string]string{
		"immutable field":         `UPDATE core.training_exclusions SET object_id='other' WHERE tenant_id=$1 AND id=$2`,
		"delete":                  `DELETE FROM core.training_exclusions WHERE tenant_id=$1 AND id=$2`,
		"direct change_seq write": `UPDATE core.training_exclusions SET change_seq=change_seq+1000 WHERE tenant_id=$1 AND id=$2`,
		"reversal rewrite":        `UPDATE core.training_exclusions SET reversal_note='edited' WHERE tenant_id=$1 AND id=$2`,
	} {
		if _, err := pool.Exec(ctx, stmt, tenant, manual.ID); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE core.training_exclusions SET reversed_at=now(),reversed_by='x',reversal_note='x',reversal_operation_id=gen_random_uuid() WHERE tenant_id=$1 AND id=$2`, tenant, system.ID); err == nil {
		t.Error("database accepted reversal of a system-source exclusion")
	}
	pendingOnly := decisionExclusion(tenant, "txn-3", base)
	if _, err := repo.CreateMany(ctx, []training.Exclusion{pendingOnly}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE core.training_exclusions SET change_seq=999999 WHERE tenant_id=$1 AND id=$2`, tenant, pendingOnly.ID); err == nil {
		t.Error("change_seq assigned outside the sequencer")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO core.training_exclusions(tenant_id,id,scope,object_type,object_id,source,source_ref,reason_code,excluded_at,change_seq) VALUES($1,gen_random_uuid(),'record','transactions','x','decision_outcome',gen_random_uuid()::text,'decision_decline',now(),5)`, tenant); err == nil {
		t.Error("insert with a preassigned change_seq accepted")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO core.training_exclusions(tenant_id,id,scope,object_type,object_id,source,source_ref,reason_code,excluded_at) VALUES($1,gen_random_uuid(),'record','transactions','x','manual',gen_random_uuid()::text,'other',now())`, tenant); err == nil {
		t.Error("manual exclusion without actor, note and digest accepted")
	}
}

func TestIntegrationTrainingExclusionRepositoryIsolationReplayRollbackConcurrency(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	repo := storepostgres.NewTrainingExclusionRepository(pool)

	t.Run("idempotent replay", func(t *testing.T) {
		item := decisionExclusion(tenant, "txn-r", base)
		if n, err := repo.CreateMany(ctx, []training.Exclusion{item}); err != nil || n != 1 {
			t.Fatalf("first = %d, %v", n, err)
		}
		replay := item
		replay.ID = uuid.NewString() // a retried persist generates a new row id
		if n, err := repo.CreateMany(ctx, []training.Exclusion{replay}); err != nil || n != 0 {
			t.Fatalf("replay inserted %d, %v", n, err)
		}
		m := manualExclusion(tenant, "txn-m", base)
		first, created, err := repo.Create(ctx, m)
		if err != nil || !created {
			t.Fatal(err)
		}
		again := m
		again.ID = uuid.NewString()
		second, created, err := repo.Create(ctx, again)
		if err != nil || created || second.ID != first.ID {
			t.Fatalf("manual replay = %#v %v %v", second, created, err)
		}
	})

	t.Run("tenant isolation", func(t *testing.T) {
		mine, _, err := repo.Create(ctx, manualExclusion(tenant, "shared-object", base))
		if err != nil {
			t.Fatal(err)
		}
		theirs, _, err := repo.Create(ctx, manualExclusion(other, "shared-object", base))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Get(ctx, other, mine.ID); err == nil {
			t.Fatal("cross-tenant get")
		}
		if _, err := repo.Reverse(ctx, other, mine.ID, "x", "x", uuid.NewString(), base); err == nil {
			t.Fatal("cross-tenant reverse")
		}
		page, err := repo.List(ctx, other, training.ListFilter{ObjectType: "transactions", ObjectID: "shared-object"})
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != theirs.ID {
			t.Fatalf("other tenant list = %#v, %v", page, err)
		}
		if mineNow, _ := repo.Get(ctx, tenant, mine.ID); !mineNow.Active() {
			t.Fatal("cross-tenant reverse changed the row")
		}
	})

	t.Run("rollback", func(t *testing.T) {
		injected := errors.New("later decision write failed")
		item := decisionExclusion(tenant, "rollback-object", base)
		err := storepostgres.NewTransactionManager(pool).Run(ctx, func(store ports.MutationStore) error {
			if _, err := store.TrainingExclusions().CreateMany(ctx, []training.Exclusion{item}); err != nil {
				return err
			}
			return injected
		})
		if !errors.Is(err, injected) {
			t.Fatalf("Run = %v", err)
		}
		page, err := repo.List(ctx, tenant, training.ListFilter{ObjectType: "transactions", ObjectID: "rollback-object"})
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("exclusion survived rollback: %#v %v", page, err)
		}
	})

	t.Run("concurrent writers for one key", func(t *testing.T) {
		item := decisionExclusion(tenant, "contended", base)
		manual := manualExclusion(tenant, "contended-manual", base)
		const n = 16
		var wg sync.WaitGroup
		inserted := make(chan int, n)
		ids := make(chan string, n)
		errs := make(chan error, 2*n)
		for i := 0; i < n; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				copy := item
				copy.ID = uuid.NewString()
				c, err := repo.CreateMany(ctx, []training.Exclusion{copy})
				errs <- err
				inserted <- c
			}()
			go func() {
				defer wg.Done()
				copy := manual
				copy.ID = uuid.NewString()
				stored, _, err := repo.Create(ctx, copy)
				errs <- err
				ids <- stored.ID
			}()
		}
		wg.Wait()
		close(inserted)
		close(ids)
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		total := 0
		for c := range inserted {
			total += c
		}
		distinct := map[string]bool{}
		for id := range ids {
			distinct[id] = true
		}
		if total != 1 || len(distinct) != 1 {
			t.Fatalf("concurrent idempotent inserts: %d rows, %d distinct manual ids", total, len(distinct))
		}
	})

	t.Run("keyset pagination", func(t *testing.T) {
		pageTenant := uuid.NewString()
		for i := 0; i < 5; i++ {
			if _, _, err := repo.Create(ctx, manualExclusion(pageTenant, fmt.Sprintf("p-%d", i), base.Add(time.Duration(i%2)*time.Minute))); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		filter := training.ListFilter{Limit: 2}
		for pages := 0; pages < 5; pages++ {
			page, err := repo.List(ctx, pageTenant, filter)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Items {
				got = append(got, item.ID)
			}
			if page.NextCursor == nil {
				break
			}
			filter.Cursor = page.NextCursor
		}
		sorted := append([]string(nil), got...)
		sort.Strings(sorted)
		for i := 1; i < len(sorted); i++ {
			if sorted[i] == sorted[i-1] {
				t.Fatalf("duplicate across pages: %v", got)
			}
		}
		if len(got) != 5 {
			t.Fatalf("paged %d rows, want 5", len(got))
		}
	})
}

// TestIntegrationTrainingExclusionsV1Contract pins the read contract consumed
// by ingestion and the trainer: column names, order and types, and the
// semantics of both scopes.
func TestIntegrationTrainingExclusionsV1Contract(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	rows, err := pool.Query(ctx, `SELECT column_name, data_type FROM information_schema.columns WHERE table_schema='core' AND table_name='training_exclusions_v1' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			t.Fatal(err)
		}
		got = append(got, name+" "+kind)
	}
	rows.Close()
	want := []string{
		"tenant_id uuid", "exclusion_id uuid", "change_seq bigint", "scope text", "object_type text", "object_id text",
		"entity_field text", "entity_value text", "time_field text",
		"period_start timestamp with time zone", "period_end timestamp with time zone",
		"source text", "reason_code text", "decision_id uuid",
		"excluded_at timestamp with time zone", "reversed_at timestamp with time zone", "active boolean",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("core.training_exclusions_v1 columns changed:\n got %v\nwant %v", got, want)
	}

	tenant := uuid.NewString()
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	end := start.Add(72 * time.Hour)
	repo := storepostgres.NewTrainingExclusionRepository(pool)
	period := training.Exclusion{
		ID: uuid.NewString(), TenantID: tenant, Scope: training.ScopeEntityPeriod, ObjectType: "transactions",
		EntityField: "account_id", EntityValue: "acc-42", TimeField: "created_at", PeriodStart: &start, PeriodEnd: &end,
		Source: training.SourceAccountPeriod, SourceRef: uuid.NewString(), ReasonCode: "account_takeover",
		Note: "ATO confirmed in case", ActorID: "analyst-1", RequestHash: "h", ExcludedAt: end,
	}
	if _, _, err := repo.Create(ctx, period); err != nil {
		t.Fatal(err)
	}
	record := decisionExclusion(tenant, "txn-9", end)
	if _, err := repo.CreateMany(ctx, []training.Exclusion{record}); err != nil {
		t.Fatal(err)
	}
	var (
		scope, objectType, entityField, entityValue, timeField, source, reason string
		objectID                                                               *string
		periodStart, periodEnd                                                 *time.Time
		active                                                                 bool
		seq                                                                    *int64
	)
	if err := pool.QueryRow(ctx, `SELECT scope, object_type, object_id, entity_field, entity_value, time_field, period_start, period_end, source, reason_code, active, change_seq FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND exclusion_id=$2`, tenant, period.ID).
		Scan(&scope, &objectType, &objectID, &entityField, &entityValue, &timeField, &periodStart, &periodEnd, &source, &reason, &active, &seq); err != nil {
		t.Fatal(err)
	}
	if scope != "entity_period" || objectID != nil || entityField != "account_id" || entityValue != "acc-42" || timeField != "created_at" ||
		!periodStart.Equal(start) || !periodEnd.Equal(end) || source != "account_period" || reason != "account_takeover" || !active || seq != nil {
		t.Fatalf("entity-period row = %s %v %s %s %s %v %v %s %s %v %v", scope, objectID, entityField, entityValue, timeField, periodStart, periodEnd, source, reason, active, seq)
	}
	// The trainer's record anti-join reads only active record rows for the
	// tenant; the entity-period row is expanded separately.
	var excluded int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND scope='record' AND active AND object_type='transactions' AND object_id='txn-9'`, tenant).Scan(&excluded); err != nil || excluded != 1 {
		t.Fatalf("record anti-join count = %d, %v", excluded, err)
	}
	// The view does not expose analyst notes or identities.
	var exposed int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema='core' AND table_name='training_exclusions_v1' AND column_name IN ('note','actor_id','reversed_by','reversal_note','request_hash')`).Scan(&exposed); err != nil || exposed != 0 {
		t.Fatalf("view exposes audit fields: %d %v", exposed, err)
	}
}

// TestIntegrationTrainingExclusionMigrationRollback applies 000037 and 000036
// down and up again on a populated disposable database.
func TestIntegrationTrainingExclusionMigrationRollback(t *testing.T) {
	pool, databaseURL := riskIntegrationPool(t)
	ctx := context.Background()
	_, fileName, _, _ := runtime.Caller(0)
	migrationsPath := "file://" + filepath.ToSlash(filepath.Join(filepath.Dir(fileName), "..", "migrations", "metadata"))
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	driver, err := migratepostgres.WithInstance(db, &migratepostgres.Config{MigrationsTable: "schema_migrations_decision_engine"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithDatabaseInstance(migrationsPath, "postgres", driver)
	if err != nil {
		t.Fatal(err)
	}
	version, _, err := m.Version()
	if err != nil || version < 37 {
		t.Fatalf("version = %d, %v", version, err)
	}
	if _, err := storepostgres.NewTrainingExclusionRepository(pool).CreateMany(ctx, []training.Exclusion{decisionExclusion(uuid.NewString(), "x", time.Now().UTC())}); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(-(int(version) - 35)); err != nil {
		t.Fatalf("down to 000035: %v", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('core.training_exclusions') IS NOT NULL OR to_regclass('core.training_exclusions_v1') IS NOT NULL OR to_regclass('core.training_exclusion_change_seq') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("down migration left training exclusion objects: %v %v", exists, err)
	}
	var body string
	if err := pool.QueryRow(ctx, `SELECT prosrc FROM pg_proc WHERE oid='core.reconcile_screening_source(uuid,uuid,uuid,uuid)'::regprocedure`).Scan(&body); err != nil || strings.Contains(body, "training_exclusions") {
		t.Fatalf("000037 down did not restore the 000019 projection function: %v", err)
	}
	if err := m.Up(); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT prosrc FROM pg_proc WHERE oid='core.reconcile_screening_source(uuid,uuid,uuid,uuid)'::regprocedure`).Scan(&body); err != nil || !strings.Contains(body, "training_exclusions") {
		t.Fatalf("000037 up did not install the exclusion write: %v", err)
	}
}

// installScreeningOwnerAndFixtureIdentity applies the screening owner's real
// migrations and a fixture identity authority to a disposable database that
// already has the decision migrations. Only this disposable fixture
// substitutes the identity owner's contract.
func installScreeningOwnerAndFixtureIdentity(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", "screening-service", "internal", "migrations", "metadata", "*.up.sql"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("screening migrations: %v", err)
	}
	sort.Strings(paths)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	execOrFatal(t, pool, `CREATE SCHEMA identity;CREATE TABLE identity.fixture_authority(allowed boolean);INSERT INTO identity.fixture_authority VALUES(true);CREATE FUNCTION identity.authorize_capability_v1(text,uuid,uuid,bigint,text,boolean) RETURNS boolean LANGUAGE sql AS 'SELECT allowed FROM identity.fixture_authority'`)
}

func TestIntegrationScreeningConfirmedMatchWritesExclusion(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	installScreeningOwnerAndFixtureIdentity(t, pool)
	ctx := context.Background()
	tenant := uuid.NewString()
	decisionID, scenarioID := seedExclusionDecision(t, pool, tenant, "review", "customer-7")
	config, execution, source := uuid.NewString(), uuid.NewString(), uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.screening_configs(id,tenant_id,scenario_id,name,allowed_outcomes,provider,created_at,updated_at) VALUES($1,$2,$3,'Exclusion','{review}','test',now(),now())`, config, tenant, scenarioID)
	execOrFatal(t, pool, `INSERT INTO core.screening_executions(id,tenant_id,config_id,decision_id,scenario_id,status,request_json,created_at) VALUES($1,$2,$3,$4,$5,'pending',jsonb_build_object('idempotency_key',$1::uuid::text),now())`, execution, tenant, config, decisionID, scenarioID)
	execOrFatal(t, pool, `INSERT INTO screening.screenings(id,tenant_id,decision_id,scenario_id,screening_config_id,idempotency_key,provider,object_type,object_id,status,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,'test','customer','customer-7','awaiting_review',now(),now())`, source, tenant, decisionID, scenarioID, config, execution)
	screeningRepo := storepostgres.NewScreeningExecutionRepository(pool)
	count := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions WHERE tenant_id=$1 AND source='screening' AND source_ref=$2`, tenant, source).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := screeningRepo.ReconcileSource(ctx, tenant, source, decisionID, config); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("awaiting_review screening wrote an exclusion")
	}
	execOrFatal(t, pool, `UPDATE screening.screenings SET status='confirmed_hit',updated_at=now() WHERE id=$1`, source)
	// Projector path (source id only) and the legacy callback path both run the
	// same decision-owned function; replays are no-ops.
	execOrFatal(t, pool, `SELECT core.reconcile_screening_source($1,$2)`, tenant, source)
	if _, err := screeningRepo.ReconcileSource(ctx, tenant, source, decisionID, config); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatalf("confirmed hit exclusions = %d, want 1", count())
	}
	var objectType, objectID, reason, decisionRef string
	if err := pool.QueryRow(ctx, `SELECT object_type, object_id, reason_code, decision_id::text FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND source='screening'`, tenant).Scan(&objectType, &objectID, &reason, &decisionRef); err != nil {
		t.Fatal(err)
	}
	if objectType != "transactions" || objectID != "customer-7" || reason != training.ReasonScreeningConfirmedMatch || decisionRef != decisionID {
		t.Fatalf("screening exclusion = %s %s %s %s (the decision's trigger record)", objectType, objectID, reason, decisionRef)
	}
	// A later status change on the source never reverses the exclusion.
	execOrFatal(t, pool, `UPDATE screening.screenings SET status='archived',updated_at=now() WHERE id=$1`, source)
	execOrFatal(t, pool, `SELECT core.reconcile_screening_source($1,$2)`, tenant, source)
	var active bool
	if err := pool.QueryRow(ctx, `SELECT active FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND source='screening'`, tenant).Scan(&active); err != nil || !active {
		t.Fatalf("screening exclusion active = %v, %v", active, err)
	}
	// Rollback: the exclusion commits or rolls back with the projection.
	other := uuid.NewString()
	otherDecision, otherScenario := seedExclusionDecision(t, pool, tenant, "review", "customer-8")
	otherConfig, otherExecution := uuid.NewString(), uuid.NewString()
	execOrFatal(t, pool, `INSERT INTO core.screening_configs(id,tenant_id,scenario_id,name,allowed_outcomes,provider,created_at,updated_at) VALUES($1,$2,$3,'Exclusion','{review}','test',now(),now())`, otherConfig, tenant, otherScenario)
	execOrFatal(t, pool, `INSERT INTO core.screening_executions(id,tenant_id,config_id,decision_id,scenario_id,status,request_json,created_at) VALUES($1,$2,$3,$4,$5,'pending',jsonb_build_object('idempotency_key',$1::uuid::text),now())`, otherExecution, tenant, otherConfig, otherDecision, otherScenario)
	execOrFatal(t, pool, `INSERT INTO screening.screenings(id,tenant_id,decision_id,scenario_id,screening_config_id,idempotency_key,provider,object_type,object_id,status,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,'test','customer','customer-8','confirmed_hit',now(),now())`, other, tenant, otherDecision, otherScenario, otherConfig, otherExecution)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT core.reconcile_screening_source($1,$2)`, tenant, other); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.training_exclusions WHERE source_ref=$1`, other).Scan(&n); err != nil || n != 0 {
		t.Fatalf("exclusion survived projection rollback: %d %v", n, err)
	}
}

type exclusionTestModel struct{ ports.DataModelReader }

func (exclusionTestModel) GetTenantModel(context.Context, string) (ports.TenantModel, error) {
	return ports.TenantModel{RevisionID: "fixture-v1", Tables: map[string]ports.TenantModelTable{
		"transactions": {Name: "transactions", Fields: map[string]ports.TenantModelField{
			"account_id": {Name: "account_id", Type: "string"},
			"created_at": {Name: "created_at", Type: "timestamp"},
			"amount":     {Name: "amount", Type: "float"},
		}},
		"archived_table": {Name: "archived_table", Archived: true},
	}}, nil
}

func TestIntegrationTrainingExclusionServiceAuthorityIdempotencyAndReverse(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	installScreeningOwnerAndFixtureIdentity(t, pool)
	tenant := uuid.New()
	// Substitute registered capabilities: the dedicated ones are not yet in the
	// shared catalog, and CheckCapability refuses unknown names.
	const readCap, writeCap = "lists:read", "lists:write"
	principal := func(subject string, caps ...string) context.Context {
		m := map[string]bool{}
		for _, c := range caps {
			m[c] = true
		}
		return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalUser, Subject: subject, TenantID: tenant, SessionID: uuid.New(), AuthzVersion: 1, Capabilities: m})
	}
	analyst := principal("analyst-1", readCap, writeCap)
	svc := TrainingExclusionService{
		Tx: storepostgres.NewTransactionManager(pool), Reader: storepostgres.NewTrainingExclusionRepository(pool),
		Model: exclusionTestModel{}, IDs: uuidGeneratorForTest{}, Clock: fixedClock{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)},
		ReadCapability: readCap, WriteCapability: writeCap,
	}
	op := uuid.NewString()
	cmd := training.RecordCommand{OperationID: op, ObjectType: "transactions", ObjectID: "txn-1", ReasonCode: "confirmed_fraud", Note: "Chargeback confirmed"}
	first, created, err := svc.ExcludeRecord(analyst, tenant.String(), cmd)
	if err != nil || !created || first.ActorID != "analyst-1" || first.RequestHash == "" || first.SourceRef != op {
		t.Fatalf("exclude = %#v %v %v", first, created, err)
	}
	cmd.Note = "  Chargeback confirmed  " // normalized: identical replay
	replay, created, err := svc.ExcludeRecord(analyst, tenant.String(), cmd)
	if err != nil || created || replay.ID != first.ID {
		t.Fatalf("replay = %#v %v %v", replay, created, err)
	}
	cmd.ObjectID = "txn-2"
	if _, _, err := svc.ExcludeRecord(analyst, tenant.String(), cmd); !isTrainingError(err, 409) {
		t.Fatalf("operation reuse with another body = %v", err)
	}
	cmd.ObjectID = "txn-1"
	if _, _, err := svc.ExcludeRecord(principal("analyst-2", writeCap), tenant.String(), cmd); !isTrainingError(err, 409) {
		t.Fatalf("operation reuse by another actor = %v", err)
	}
	for name, bad := range map[string]training.RecordCommand{
		"unknown table":  {OperationID: uuid.NewString(), ObjectType: "nope", ObjectID: "x", ReasonCode: "other", Note: "n"},
		"archived table": {OperationID: uuid.NewString(), ObjectType: "archived_table", ObjectID: "x", ReasonCode: "other", Note: "n"},
		"bad reason":     {OperationID: uuid.NewString(), ObjectType: "transactions", ObjectID: "x", ReasonCode: "account_takeover", Note: "n"},
		"no note":        {OperationID: uuid.NewString(), ObjectType: "transactions", ObjectID: "x", ReasonCode: "other"},
		"bad operation":  {OperationID: "not-a-uuid", ObjectType: "transactions", ObjectID: "x", ReasonCode: "other", Note: "n"},
	} {
		if _, _, err := svc.ExcludeRecord(analyst, tenant.String(), bad); !isTrainingError(err, 400) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := svc.ExcludeRecord(principal("analyst-1", readCap), tenant.String(), training.RecordCommand{OperationID: uuid.NewString(), ObjectType: "transactions", ObjectID: "x", ReasonCode: "other", Note: "n"}); !isForbidden(err) {
		t.Fatalf("token without write capability = %v", err)
	}
	if _, _, err := svc.ExcludeRecord(analyst, uuid.NewString(), cmd); !isForbidden(err) {
		t.Fatalf("tenant mismatch = %v", err)
	}

	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	period := training.AccountPeriodCommand{OperationID: uuid.NewString(), ObjectType: "transactions", EntityField: "account_id", EntityValue: "acc-1", TimeField: "created_at", PeriodStart: start, PeriodEnd: start.Add(48 * time.Hour), ReasonCode: "account_takeover", Note: "ATO confirmed", CaseID: uuid.NewString()}
	ato, created, err := svc.ExcludeAccountPeriod(analyst, tenant.String(), period)
	if err != nil || !created || ato.Scope != training.ScopeEntityPeriod || ato.EntityValue != "acc-1" || !ato.PeriodStart.Equal(start) || ato.CaseID != period.CaseID {
		t.Fatalf("account period = %#v %v %v", ato, created, err)
	}
	for name, mutate := range map[string]func(*training.AccountPeriodCommand){
		"unknown entity field": func(c *training.AccountPeriodCommand) { c.EntityField = "nope" },
		"non-timestamp field":  func(c *training.AccountPeriodCommand) { c.TimeField = "amount" },
		"inverted period":      func(c *training.AccountPeriodCommand) { c.PeriodEnd = c.PeriodStart.Add(-time.Hour) },
		"period too long":      func(c *training.AccountPeriodCommand) { c.PeriodEnd = c.PeriodStart.Add(400 * 24 * time.Hour) },
	} {
		bad := period
		bad.OperationID = uuid.NewString()
		mutate(&bad)
		if _, _, err := svc.ExcludeAccountPeriod(analyst, tenant.String(), bad); !isTrainingError(err, 400) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Current authority is re-checked inside the transaction: a revoked
	// session cannot write even though its token still lists the capability.
	execOrFatal(t, pool, `UPDATE identity.fixture_authority SET allowed=false`)
	revokedOp := uuid.NewString()
	if _, _, err := svc.ExcludeRecord(analyst, tenant.String(), training.RecordCommand{OperationID: revokedOp, ObjectType: "transactions", ObjectID: "txn-revoked", ReasonCode: "other", Note: "n"}); !isForbidden(err) {
		t.Fatalf("revoked authority = %v", err)
	}
	if _, _, err := svc.Reverse(analyst, tenant.String(), first.ID, training.ReverseCommand{OperationID: uuid.NewString(), Note: "n"}); !isForbidden(err) {
		t.Fatalf("revoked reverse = %v", err)
	}
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core.training_exclusions WHERE source_ref=$1`, revokedOp).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("revoked write committed: %d %v", leaked, err)
	}
	execOrFatal(t, pool, `UPDATE identity.fixture_authority SET allowed=true`)

	// Exclude then reverse, replay, and concurrent reversals.
	reverseOp := uuid.NewString()
	reversed, replayed, err := svc.Reverse(analyst, tenant.String(), first.ID, training.ReverseCommand{OperationID: reverseOp, Note: "False positive after review"})
	if err != nil || replayed || reversed.Active() || reversed.ReversalOperationID != reverseOp {
		t.Fatalf("reverse = %#v %v %v", reversed, replayed, err)
	}
	again, replayed, err := svc.Reverse(analyst, tenant.String(), first.ID, training.ReverseCommand{OperationID: reverseOp, Note: "False positive after review"})
	if err != nil || !replayed || again.ID != first.ID {
		t.Fatalf("reverse replay = %#v %v %v", again, replayed, err)
	}
	if _, _, err := svc.Reverse(analyst, tenant.String(), first.ID, training.ReverseCommand{OperationID: uuid.NewString(), Note: "other"}); !isTrainingError(err, 409) {
		t.Fatalf("second reversal = %v", err)
	}
	const racers = 8
	var wg sync.WaitGroup
	results := make(chan error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := svc.Reverse(analyst, tenant.String(), ato.ID, training.ReverseCommand{OperationID: uuid.NewString(), Note: "race"})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		switch {
		case err == nil:
			wins++
		case isTrainingError(err, 409):
		default:
			t.Fatalf("concurrent reverse: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent reversals succeeded %d times, want 1", wins)
	}

	// System-source exclusions are final.
	decisionID, _ := seedExclusionDecision(t, pool, tenant.String(), "decline", "txn-final")
	if _, err := storepostgres.NewTrainingExclusionRepository(pool).CreateMany(context.Background(), []training.Exclusion{{
		ID: uuid.NewString(), TenantID: tenant.String(), Scope: training.ScopeRecord, ObjectType: "transactions", ObjectID: "txn-final",
		Source: training.SourceDecisionOutcome, SourceRef: decisionID, DecisionID: decisionID, ReasonCode: training.ReasonDecisionDecline, ExcludedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	page, err := svc.List(analyst, tenant.String(), training.ListFilter{Source: training.SourceDecisionOutcome})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("list = %#v %v", page, err)
	}
	if _, _, err := svc.Reverse(analyst, tenant.String(), page.Items[0].ID, training.ReverseCommand{OperationID: uuid.NewString(), Note: "n"}); !isTrainingError(err, 409) {
		t.Fatalf("system-source reverse = %v", err)
	}
	if _, err := svc.List(principal("viewer", writeCap), tenant.String(), training.ListFilter{}); !isForbidden(err) {
		t.Fatalf("list without read capability = %v", err)
	}
}

type uuidGeneratorForTest struct{}

func (uuidGeneratorForTest) New() uuid.UUID { return uuid.New() }

func isTrainingError(err error, status int) bool {
	var e *training.Error
	return errors.As(err, &e) && e.Status == status
}

func isForbidden(err error) bool {
	var e *auth.Error
	return errors.As(err, &e) && e.Code == 403
}

func TestIntegrationInvestigatorReviewExclusionStatement(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	decisionID, _ := seedExclusionDecision(t, pool, tenant, "block_and_review", "txn-reviewed")
	op := uuid.NewString()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if n, err := storepostgres.RecordInvestigatorReviewExclusion(ctx, pool, tenant, decisionID, op, "investigator-1", uuid.NewString(), at); err != nil || n != 1 {
		t.Fatalf("review exclusion = %d, %v", n, err)
	}
	if n, err := storepostgres.RecordInvestigatorReviewExclusion(ctx, pool, tenant, decisionID, op, "investigator-1", uuid.NewString(), at); err != nil || n != 0 {
		t.Fatalf("replay = %d, %v", n, err)
	}
	if n, err := storepostgres.RecordInvestigatorReviewExclusion(ctx, pool, uuid.NewString(), decisionID, uuid.NewString(), "investigator-1", uuid.NewString(), at); err != nil || n != 0 {
		t.Fatalf("cross-tenant decision wrote %d, %v", n, err)
	}
	var objectID, actor, reason string
	if err := pool.QueryRow(ctx, `SELECT object_id, actor_id, reason_code FROM core.training_exclusions WHERE tenant_id=$1 AND source='investigator_review' AND source_ref=$2`, tenant, op).Scan(&objectID, &actor, &reason); err != nil {
		t.Fatal(err)
	}
	if objectID != "txn-reviewed" || actor != "investigator-1" || reason != training.ReasonInvestigatorDecline {
		t.Fatalf("review exclusion = %s %s %s", objectID, actor, reason)
	}
}

// TestIntegrationTrainingExclusionQueryPlans seeds a representative volume and
// records the plans of the consumer cursor read, the sequencer's pending scan
// and the trainer's record anti-join. It asserts index use; it is not a
// latency measurement.
func TestIntegrationTrainingExclusionQueryPlans(t *testing.T) {
	pool, _ := riskIntegrationPool(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	// 200k sequenced rows across ~50 tenants, plus 2k pending rows.
	execOrFatal(t, pool, `
INSERT INTO core.training_exclusions (tenant_id,id,scope,object_type,object_id,source,source_ref,reason_code,decision_id,excluded_at)
SELECT CASE WHEN g % 50 = 0 THEN $1::uuid ELSE ('00000000-0000-4000-8000-' || lpad((g % 50)::text, 12, '0'))::uuid END,
       gen_random_uuid(), 'record', 'transactions', 'txn-' || g, 'decision_outcome', gen_random_uuid()::text, 'decision_decline', NULL,
       now() - (g || ' seconds')::interval
FROM generate_series(1, 202000) AS g`, tenant)
	for {
		var n int
		if err := pool.QueryRow(ctx, `SELECT core.assign_training_exclusion_sequence(10000)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n < 10000 {
			break
		}
	}
	execOrFatal(t, pool, `
INSERT INTO core.training_exclusions (tenant_id,id,scope,object_type,object_id,source,source_ref,reason_code,excluded_at)
SELECT $1::uuid, gen_random_uuid(), 'record', 'transactions', 'pending-' || g, 'decision_outcome', gen_random_uuid()::text, 'decision_decline', now()
FROM generate_series(1, 2000) AS g`, tenant)
	execOrFatal(t, pool, `VACUUM ANALYZE core.training_exclusions`)
	explain := func(name, stmt string, args ...any) string {
		t.Helper()
		rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+stmt, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		plan := strings.Join(lines, "\n")
		t.Logf("%s plan (204k rows):\n%s", name, plan)
		return plan
	}
	if plan := explain("consumer cursor", `SELECT * FROM core.training_exclusions_v1 WHERE change_seq > 150000 ORDER BY change_seq LIMIT 1000`); !strings.Contains(plan, "training_exclusions_change_seq_key") {
		t.Fatal("cursor read does not use training_exclusions_change_seq_key")
	}
	if plan := explain("sequencer pending scan", `SELECT tenant_id, id FROM core.training_exclusions WHERE change_seq IS NULL LIMIT 1000 FOR UPDATE SKIP LOCKED`); !strings.Contains(plan, "training_exclusions_change_seq_key") || strings.Contains(plan, "Seq Scan") {
		t.Fatal("pending scan does not use training_exclusions_change_seq_key")
	}
	if plan := explain("trainer record lookup", `SELECT 1 FROM core.training_exclusions_v1 WHERE tenant_id=$1 AND scope='record' AND active AND object_type='transactions' AND object_id='txn-500'`, tenant); !strings.Contains(plan, "training_exclusions_record_idx") {
		t.Fatal("record lookup does not use training_exclusions_record_idx")
	}
}
