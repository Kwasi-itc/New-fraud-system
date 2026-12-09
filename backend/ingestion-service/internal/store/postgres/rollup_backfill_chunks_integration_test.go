package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

var errInjectedInterrupt = errors.New("injected interruption")

// seedChunkedTable inserts n records over the last 100 days with groups,
// partitions, some NULL groups and NULL amounts.
func seedChunkedTable(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel, n int, now time.Time) {
	t.Helper()
	execOrFatalPool(t, pool, fmt.Sprintf(`
		INSERT INTO %s (id, object_id, merchant_id, amount, kind, created_at, updated_at)
		SELECT gen_random_uuid(), 'rec-' || lpad(g::text, 6, '0'),
			CASE WHEN g %% 97 = 0 THEN NULL ELSE 'm' || (g %% 23) END,
			CASE WHEN g %% 13 = 0 THEN NULL ELSE (g * 7919) %% 100000 END,
			CASE WHEN g %% 3 = 0 THEN 'card' ELSE 'wire' END,
			$1::timestamptz - make_interval(mins => (g * 37) %% 144000), now()
		FROM generate_series(1, $2::int) g`, sanitizeIdentifier(model.SchemaName, "transactions")), now, n)
}

func execOrFatalPool(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

func newChunkedDefinition(t *testing.T, pool *pgxpool.Pool, model ingestion.PublishedDataModel, purpose ingestion.RollupPurpose) ingestion.RollupDefinition {
	t.Helper()
	def, err := NewRollupRepository(pool).UpsertDefinition(context.Background(), ingestion.RollupDefinition{
		TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions", GroupField: "merchant_id", TimeField: "created_at",
		ValueField: "amount", ValueType: ingestion.RollupValueTypeInt, PartitionField: "kind", Purpose: purpose,
		ModelVersion: model.RevisionID, Status: ingestion.RollupStatusCapturing,
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

// rollupContents returns every bucket (exclusion-adjusted and excluded
// columns) and histogram bin of a definition as normalized text, for exact
// comparison.
func rollupContents(t *testing.T, pool *pgxpool.Pool, tenant, defID string) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT 'b|' || resolution || '|' || group_value || '|' || partition_value || '|' || bucket_start::text,
			rows || '|' || value_count || '|' || trim_scale(value_sum)::text || '|' || trim_scale(value_sum_sq)::text || '|x|' ||
				excluded_rows || '|' || excluded_value_count || '|' || trim_scale(excluded_value_sum)::text || '|' ||
				trim_scale(excluded_value_sum_sq)::text
		FROM core_ingestion.rollup_buckets WHERE tenant_id = $1 AND definition_id = $2
			AND (rows <> 0 OR value_count <> 0 OR excluded_rows <> 0 OR excluded_value_count <> 0)
		UNION ALL
		SELECT 'h|' || group_value || '|' || partition_value || '|' || bucket_start::text || '|' || bin, count::text
		FROM core_ingestion.rollup_histograms WHERE tenant_id = $1 AND definition_id = $2 AND count <> 0`, tenant, defID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func diffContents(got, want map[string]string) string {
	var diffs []string
	for k, v := range want {
		if got[k] != v {
			diffs = append(diffs, fmt.Sprintf("%s: got %q want %q", k, got[k], v))
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			diffs = append(diffs, fmt.Sprintf("%s: got %q, not in rebuild", k, v))
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 10 {
		diffs = append(diffs[:10], fmt.Sprintf("... %d more", len(diffs)-10))
	}
	return strings.Join(diffs, "\n")
}

// seedTrainingCovers records one applied record-scope exclusion state for the
// tenant and covers the given records with it, as the training exclusion
// consumer would (without retracting anything: callers seed covers before
// the definition's first backfill, or test the reconciliation that follows).
func seedTrainingCovers(t *testing.T, pool *pgxpool.Pool, tenant string, objectIDs []string) {
	t.Helper()
	exclusionID := uuid.New()
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.training_exclusion_state
		(tenant_id, exclusion_id, scope, object_type, object_id, state, applied_change_seq, last_change_seq)
		VALUES ($1, $2, 'record', 'transactions', 'seed', 'applied', 0, 0)`, tenant, exclusionID)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
		SELECT $1, 'transactions', o, $2 FROM unnest($3::text[]) o ON CONFLICT DO NOTHING`, tenant, exclusionID, objectIDs)
}

func pendingDeltas(t *testing.T, pool *pgxpool.Pool, tenant, defID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1 AND definition_id = $2`,
		tenant, defID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// liveRecord is a record written through the ingest path (deltas captured).
func liveRecord(id, merchant string, amount int64, at time.Time) map[string]any {
	return map[string]any{"object_id": id, "merchant_id": merchant, "amount": amount, "kind": "card", "created_at": at}
}

// TestRollupBackfillChunkedResumeParity: a chunked backfill interrupted
// after some chunks (and once inside a chunk, before its commit) resumes from
// its cursor, while live ingest creates and updates records on both sides of
// the cursor before, between and concurrently with the remaining chunks.
// After the run and the applier, buckets and histograms equal, exactly, a
// from-scratch rebuild of the same table at the same reference time: no
// delta is counted twice or lost. Progress is reported on the definition,
// another tenant's definition is untouched, and both an aggregate-purpose
// and a profile-purpose (histogram, exclusion-scoped capture) definition
// are covered. Some records (including updated ones) are covered by training
// exclusions, so the profile definition's excluded columns (all-activity
// complement, migration 000016) are compared too.
func TestRollupBackfillChunkedResumeParity(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	tm := NewTransactionManager(pool)
	now := time.Now().UTC().Truncate(time.Minute)
	seedChunkedTable(t, pool, model, 12000, now)
	execOrFatalPool(t, pool, `ANALYZE `+sanitizeIdentifier(model.SchemaName, "transactions"))

	// Another tenant with a ready definition and pending deltas.
	_, otherModel := setupStatisticalDB(t)
	otherTM := NewTransactionManager(pool)
	seedChunkedTable(t, pool, otherModel, 500, now)
	otherDef := newChunkedDefinition(t, pool, otherModel, ingestion.RollupPurposeAggregate)
	if err := RunRollupBackfill(ctx, pool, otherTM.RollupCache(), otherModel, otherModel.TenantID.String(), otherDef.ID, 0, now); err != nil {
		t.Fatal(err)
	}
	otherTM.RollupCache().InvalidateAll()
	ingestTM(t, otherTM, otherModel, ingestion.ModeCreate, liveRecord("other-live", "m1", 5, now.Add(-time.Hour)), now)
	otherBefore := rollupContents(t, pool, otherModel.TenantID.String(), otherDef.ID)
	otherPending := pendingDeltas(t, pool, otherModel.TenantID.String(), otherDef.ID)
	if otherPending == 0 {
		t.Fatal("other tenant has no pending delta")
	}

	// Training exclusion covers: every 7th seeded record, and records the
	// live and concurrent writes below update (on both sides of the cursor),
	// so ingest writes flagged (excluded) deltas during the run. Aggregate
	// definitions ignore covers; the profile definition's covered records go
	// to the excluded columns, by the chunks and by the applier alike.
	var covered []string
	for g := 7; g <= 12000; g += 7 {
		covered = append(covered, fmt.Sprintf("rec-%06d", g))
	}
	for seq := 1; seq <= 12; seq += 2 {
		covered = append(covered, fmt.Sprintf("rec-%06d", 10+seq), fmt.Sprintf("rec-%06d", 11000+seq))
	}
	for i := 0; i < 3000; i += 5 {
		covered = append(covered, fmt.Sprintf("rec-%06d", 6000+i))
	}
	seedTrainingCovers(t, pool, tenant, covered)

	for _, purpose := range []ingestion.RollupPurpose{ingestion.RollupPurposeAggregate, ingestion.RollupPurposeProfile} {
		t.Run(string(purpose), func(t *testing.T) {
			def := newChunkedDefinition(t, pool, model, purpose)
			seq := 0
			live := func(label string) {
				// Creates below and above any cursor, and updates of seeded
				// records (group, amount and time change) on both sides.
				seq++
				tm.RollupCache().InvalidateAll()
				ingestTM(t, tm, model, ingestion.ModeCreate, liveRecord(fmt.Sprintf("rec-000%03d-%s-%s", seq, label, purpose), "m-live", int64(seq), now.Add(-time.Duration(seq)*time.Hour)), now)
				ingestTM(t, tm, model, ingestion.ModeCreate, liveRecord(fmt.Sprintf("zzz-%03d-%s-%s", seq, label, purpose), "m-live", int64(seq*3), now.Add(-time.Duration(seq)*time.Minute)), now)
				for _, id := range []string{fmt.Sprintf("rec-%06d", 10+seq), fmt.Sprintf("rec-%06d", 11000+seq)} {
					ingestTM(t, tm, model, ingestion.ModeCreate, liveRecord(id, fmt.Sprintf("m-moved-%d", seq%2), int64(1000+seq), now.Add(-time.Duration(seq)*24*time.Hour)), now)
				}
			}

			// Run 1: interrupted after the fourth committed chunk.
			opts := RollupBackfillOptions{ChunkRows: 1000, Now: now, afterChunk: func(chunk int) error {
				if chunk == 2 {
					live("between")
				}
				if chunk == 4 {
					return errInjectedInterrupt
				}
				return nil
			}}
			res, err := ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, opts)
			if !errors.Is(err, errInjectedInterrupt) || !res.Started || res.Chunks != 4 {
				t.Fatalf("run 1 = %+v, %v", res, err)
			}
			got, err := NewRollupRepository(pool).GetDefinitionWithProgress(ctx, tenant, def.ID)
			if err != nil || got.Status != ingestion.RollupStatusBackfilling || got.Backfill == nil || got.Backfill.Chunks != 4 ||
				got.Backfill.RowsScanned != 4000 || got.Backfill.CompletedAt != nil || got.Backfill.RowsEstimate == nil {
				t.Fatalf("progress after interruption = %+v %+v, %v", got.Status, got.Backfill, err)
			}
			runID := got.Backfill.RunID
			live("after-interrupt")

			// A chunk that fails before its commit leaves nothing behind.
			before := rollupContents(t, pool, tenant, def.ID)
			opts = RollupBackfillOptions{ChunkRows: 1000, Now: now, beforeChunkCommit: func() error { return errInjectedInterrupt }}
			if _, err := ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, opts); !errors.Is(err, errInjectedInterrupt) {
				t.Fatalf("failing chunk = %v", err)
			}
			if d := diffContents(rollupContents(t, pool, tenant, def.ID), before); d != "" {
				t.Fatalf("rolled-back chunk changed buckets:\n%s", d)
			}
			if got, _ := NewRollupRepository(pool).GetDefinitionWithProgress(ctx, tenant, def.ID); got.Backfill.Chunks != 4 || got.Backfill.RunID != runID {
				t.Fatalf("rolled-back chunk changed progress: %+v", got.Backfill)
			}

			// Run 2: resumes the same run, bounded by MaxDuration (one chunk),
			// with concurrent ingest.
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var concurrentErr error
			concurrentWrites := 0
			wg.Add(1)
			go func() {
				defer wg.Done()
				concurrentTM := NewTransactionManager(pool)
				write := func(rec map[string]any) error {
					concurrentTM.RollupCache().InvalidateAll()
					return concurrentTM.Run(ctx, func(s ports.MutationStore) error {
						_, err := s.TenantWriter().UpsertRecord(ctx, model, "transactions", rec, ingestion.ModeCreate, now)
						return err
					})
				}
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					if err := write(liveRecord(fmt.Sprintf("rec-0%05d-conc-%s", i, purpose), "m-conc", int64(i), now.Add(-time.Duration(i)*time.Minute))); err != nil {
						concurrentErr = err
						return
					}
					if err := write(liveRecord(fmt.Sprintf("rec-%06d", 6000+i%3000), "m-conc-moved", int64(i), now.Add(-time.Duration(i)*time.Hour))); err != nil {
						concurrentErr = err
						return
					}
					concurrentWrites += 2
				}
			}()
			res, err = ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 1000, Now: now, MaxDuration: time.Nanosecond})
			if err != nil || res.Started || res.Done || res.Chunks != 1 {
				t.Fatalf("bounded resume = %+v, %v", res, err)
			}
			res, err = ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 1000, Now: now,
				afterChunk: func(int) error { live("during"); return nil }})
			close(stop)
			wg.Wait()
			if concurrentErr != nil {
				t.Fatalf("concurrent ingest: %v", concurrentErr)
			}
			t.Logf("concurrent ingest wrote %d records during the resumed run", concurrentWrites)
			if err != nil || res.Started || !res.Done {
				t.Fatalf("final resume = %+v, %v", res, err)
			}
			got, err = NewRollupRepository(pool).GetDefinitionWithProgress(ctx, tenant, def.ID)
			if err != nil || got.Status != ingestion.RollupStatusReady || got.Backfill == nil || got.Backfill.RunID != runID ||
				got.Backfill.CompletedAt == nil || got.Backfill.RowsScanned < 12000 {
				t.Fatalf("progress after completion = %+v %+v, %v", got.Status, got.Backfill, err)
			}
			var chunks int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.rollup_backfill_chunks WHERE tenant_id = $1 AND definition_id = $2`, tenant, def.ID).Scan(&chunks); err != nil || chunks != 0 {
				t.Fatalf("chunk rows left = %d, %v", chunks, err)
			}
			drainAll(t, pool, tenant, def.ID, now)
			chunked := rollupContents(t, pool, tenant, def.ID)
			if purpose == ingestion.RollupPurposeAggregate {
				assertRollupMatchesTable(t, pool, model, def.ID)
			}

			// From-scratch rebuild of the same table at the same reference
			// time, in one chunk and without concurrent ingest.
			if err := runRollupBackfillOnce(ctx, pool, tm.RollupCache(), model, tenant, def.ID, now); err != nil {
				t.Fatal(err)
			}
			drainAll(t, pool, tenant, def.ID, now)
			rebuilt := rollupContents(t, pool, tenant, def.ID)
			if len(rebuilt) == 0 {
				t.Fatal("rebuild produced nothing")
			}
			if purpose == ingestion.RollupPurposeProfile && !strings.Contains(strings.Join(keysOf(rebuilt), ","), "h|") {
				t.Fatal("profile rebuild has no histogram bins")
			}
			var excludedRows int64
			if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(excluded_rows), 0)::bigint FROM core_ingestion.rollup_buckets
				WHERE tenant_id = $1 AND definition_id = $2 AND resolution = 86400`, tenant, def.ID).Scan(&excludedRows); err != nil {
				t.Fatal(err)
			}
			if (purpose == ingestion.RollupPurposeProfile) != (excludedRows > 0) {
				t.Fatalf("%s rebuild: excluded rows = %d", purpose, excludedRows)
			}
			if d := diffContents(chunked, rebuilt); d != "" {
				t.Fatalf("chunked, resumed backfill differs from a from-scratch rebuild:\n%s", d)
			}
		})
	}

	// The other tenant's definition, buckets and pending deltas are untouched.
	if d := diffContents(rollupContents(t, pool, otherModel.TenantID.String(), otherDef.ID), otherBefore); d != "" {
		t.Fatalf("other tenant's buckets changed:\n%s", d)
	}
	if n := pendingDeltas(t, pool, otherModel.TenantID.String(), otherDef.ID); n != otherPending {
		t.Fatalf("other tenant's pending deltas = %d, want %d", n, otherPending)
	}
}

// runRollupBackfillOnce rebuilds a definition from scratch in a single chunk.
func runRollupBackfillOnce(ctx context.Context, pool *pgxpool.Pool, cache *RollupDefinitionCache, model ingestion.PublishedDataModel, tenant, defID string, now time.Time) error {
	_, err := runRollupBackfill(ctx, pool, cache, model, tenant, defID, RollupBackfillOptions{ChunkRows: 1_000_000, Now: now}, true)
	return err
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestRollupBackfillConcurrentExecutorsAndRestart: two executors advancing
// the same run at once (the advisory lock lost) never apply a chunk twice;
// a pending delta without a source record (an older ingestion binary) makes
// the run restart from scratch instead of risking a double count; a run
// superseded by a newer run stops.
func TestRollupBackfillConcurrentExecutorsAndRestart(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	tm := NewTransactionManager(pool)
	now := time.Now().UTC().Truncate(time.Minute)
	seedChunkedTable(t, pool, model, 6000, now)
	def := newChunkedDefinition(t, pool, model, ingestion.RollupPurposeAggregate)

	t.Run("concurrent executors", func(t *testing.T) {
		res, err := ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 300, Now: now, MaxDuration: time.Nanosecond})
		if err != nil || !res.Started || res.Done {
			t.Fatalf("start = %+v, %v", res, err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for {
					res, err := ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 300, Now: now})
					if errors.Is(err, ErrRollupBackfillBusy) {
						continue
					}
					if err != nil || res.Done || res.Chunks == 0 {
						errs[i] = err
						return
					}
				}
			}(i)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil && !errors.Is(err, ErrRollupBackfillSuperseded) {
				t.Fatalf("executor: %v", err)
			}
		}
		got, err := NewRollupRepository(pool).GetDefinitionWithProgress(ctx, tenant, def.ID)
		if err != nil || got.Status != ingestion.RollupStatusReady || got.Backfill.RowsScanned != 6000 {
			t.Fatalf("after concurrent executors = %+v %+v, %v", got.Status, got.Backfill, err)
		}
		assertRollupMatchesTable(t, pool, model, def.ID)
	})

	t.Run("unattributed delta restarts the run", func(t *testing.T) {
		tm.RollupCache().InvalidateAll()
		// A ready definition is left alone: rebuilding needs a reset.
		res, err := ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 1000, Now: now})
		if err != nil || res.Started || res.Chunks != 0 {
			t.Fatalf("continue on ready = %+v, %v", res, err)
		}
		if err := NewRollupRepository(pool).ResetDefinitionToCapturing(ctx, tenant, def.ID, uuid.New()); err != nil {
			t.Fatal(err)
		}
		_, err = ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 1000, Now: now,
			afterChunk: func(chunk int) error {
				if chunk == 1 {
					// What a pre-000014 binary writes: no source record.
					execOrFatalPool(t, pool, `INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, partition_value, event_time,
						d_rows, d_value_count, d_value_sum, d_value_sum_sq) VALUES ($1, $2, 'm1', 'card', $3, 1, 1, 5, 25)`, tenant, def.ID, now.Add(-time.Hour))
					execOrFatalPool(t, pool, fmt.Sprintf(`INSERT INTO %s (id, object_id, merchant_id, amount, kind, created_at, updated_at)
						VALUES (gen_random_uuid(), 'legacy-1', 'm1', 5, 'card', $1, now())`, sanitizeIdentifier(model.SchemaName, "transactions")), now.Add(-time.Hour))
				}
				return nil
			}})
		if !errors.Is(err, ErrRollupBackfillRestarted) {
			t.Fatalf("run with an unattributed delta = %v", err)
		}
		got, _ := NewRollupRepository(pool).GetDefinition(ctx, tenant, def.ID)
		if got.Status != ingestion.RollupStatusCapturing {
			t.Fatalf("status after restart = %s", got.Status)
		}
		// The next run starts from scratch, discards the delta (visible in its
		// S0, the record is in the table) and is exact.
		res, err = ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 1000, Now: now})
		if err != nil || !res.Started || !res.Done {
			t.Fatalf("restarted run = %+v, %v", res, err)
		}
		drainAll(t, pool, tenant, def.ID, now)
		assertRollupMatchesTable(t, pool, model, def.ID)
	})

	t.Run("superseded run stops", func(t *testing.T) {
		if err := NewRollupRepository(pool).ResetDefinitionToCapturing(ctx, tenant, def.ID, uuid.New()); err != nil {
			t.Fatal(err)
		}
		_, err := ContinueRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, RollupBackfillOptions{ChunkRows: 1000, Now: now,
			afterChunk: func(chunk int) error {
				if chunk == 2 {
					// A newer run starts (River rescue while this one is alive).
					return RunRollupBackfill(ctx, pool, tm.RollupCache(), model, tenant, def.ID, 0, now)
				}
				return nil
			}})
		if !errors.Is(err, ErrRollupBackfillSuperseded) && err != nil {
			t.Fatalf("overtaken run = %v", err)
		}
		if err == nil {
			// The hook's newer run finished; this run's next chunk must
			// have been fenced off, which surfaces as the error above.
			t.Fatal("overtaken run continued")
		}
		drainAll(t, pool, tenant, def.ID, now)
		assertRollupMatchesTable(t, pool, model, def.ID)
	})
}
