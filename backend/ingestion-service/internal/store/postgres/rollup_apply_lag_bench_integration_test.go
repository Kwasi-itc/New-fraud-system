package postgres

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/ports"
)

// TestRollupApplyLagUnderIngestLoad reproduces the Phase 3 benchmark finding
// "the rollup worker lags under ingest load" at a modest local size and
// reports where the apply time goes. Opt-in: INGESTION_ROLLUP_LAG_BENCH=1.
//
// Settings (environment):
//   - ROLLUP_LAG_BENCH_MODE: "legacy" (the pre-fix pass: up to 20 batches of
//     5000 per definition per tick, every drain restarting at the lowest id)
//     or "current" (RunRollupApplyPass). Default "current".
//   - ROLLUP_LAG_BENCH_CONCURRENCY (default 16), ROLLUP_LAG_BENCH_BATCHES per
//     sender (default 12), ROLLUP_LAG_BENCH_BATCH_SIZE (default 500),
//     ROLLUP_LAG_BENCH_TICK (default 15s, the production apply interval).
//
// The default size writes 96,000 records (about 60 MB including deltas,
// buckets and seen values).
func TestRollupApplyLagUnderIngestLoad(t *testing.T) {
	if os.Getenv("INGESTION_ROLLUP_LAG_BENCH") != "1" {
		t.Skip("set INGESTION_ROLLUP_LAG_BENCH=1 to measure rollup apply lag under ingest load")
	}
	envInt := func(name string, def int) int {
		if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
			return v
		}
		return def
	}
	mode := os.Getenv("ROLLUP_LAG_BENCH_MODE")
	if mode == "" {
		mode = "current"
	}
	concurrency := envInt("ROLLUP_LAG_BENCH_CONCURRENCY", 16)
	batches := envInt("ROLLUP_LAG_BENCH_BATCHES", 12)
	batchSize := envInt("ROLLUP_LAG_BENCH_BATCH_SIZE", 500)
	tick := 15 * time.Second
	if v, err := time.ParseDuration(os.Getenv("ROLLUP_LAG_BENCH_TICK")); err == nil && v > 0 {
		tick = v
	}

	ctx := context.Background()
	pool, model := setupStatisticalDB(t)
	big, err := pgxpool.ParseConfig(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	big.MaxConns = int32(concurrency + 8)
	loadPool, err := pgxpool.NewWithConfig(ctx, big)
	if err != nil {
		t.Fatal(err)
	}
	defer loadPool.Close()
	tm := NewTransactionManager(loadPool)
	now := time.Now().UTC()

	created, err := NewProfileRepository(pool).CreateProfile(ctx, CreateProfileInput{
		Settings: ingestion.ProfileDefinition{Name: "lag_bench_" + strings.ReplaceAll(uuid.NewString()[:8], "-", ""),
			ValueWindowDays: 30, HourlyWindowDays: 7, CapQuantile: 0.999, MinSamples: 30},
		Entity: ingestion.RollupDefinition{
			TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: "merchant_id", TimeField: "created_at", ValueField: "float_amount",
			ValueType: ingestion.RollupValueTypeFloat, ModelVersion: model.RevisionID,
		},
		MaxPerTable: 4, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	def := created[0].Rollup
	if err := RunRollupBackfill(ctx, pool, tm.RollupCache(), model, model.TenantID.String(), def.ID, 20*time.Millisecond, now); err != nil {
		t.Fatal(err)
	}
	createSeenSet(t, pool, model, 1000, 400)
	tm.RollupCache().InvalidateAll()
	tm.SeenValueCache().InvalidateAll()

	var applied atomic.Int64
	var batchDur []time.Duration
	var batchMu sync.Mutex
	stopApply := make(chan struct{})
	applyDone := make(chan struct{})
	legacyDrain := func() (int, error) {
		total := 0
		for i := 0; i < 20; i++ {
			started := time.Now()
			n, err := ApplyRollupDeltaBatch(ctx, pool, model.TenantID.String(), def.ID, DefaultRollupApplierBatchSize, time.Now().UTC())
			if err != nil {
				return total, err
			}
			batchMu.Lock()
			batchDur = append(batchDur, time.Since(started))
			batchMu.Unlock()
			total += n
			if n < DefaultRollupApplierBatchSize {
				break
			}
		}
		return total, nil
	}
	runPass := func() (int, error) {
		if mode == "legacy" {
			return legacyDrain()
		}
		stats, err := RunRollupApplyPass(ctx, pool, RollupApplyPassOptions{
			OnBatch: func(_ string, n int, d time.Duration) {
				applied.Add(int64(n))
				batchMu.Lock()
				batchDur = append(batchDur, d)
				batchMu.Unlock()
			},
		})
		return int(stats.Deltas), err
	}
	go func() {
		defer close(applyDone)
		timer := time.NewTimer(0)
		for {
			select {
			case <-stopApply:
				return
			case <-timer.C:
			}
			n, err := runPass()
			if err != nil {
				t.Errorf("apply pass: %v", err)
				return
			}
			if mode == "legacy" {
				applied.Add(int64(n))
			}
			timer.Reset(tick)
		}
	}()

	rng := rand.New(rand.NewSource(7))
	var rngMu sync.Mutex
	record := func(sender, b, i int) map[string]any {
		rngMu.Lock()
		defer rngMu.Unlock()
		return map[string]any{
			"object_id":    fmt.Sprintf("lag-%d-%d-%d", sender, b, i),
			"merchant_id":  fmt.Sprintf("k-%d", rng.Intn(5000)),
			"card_id":      fmt.Sprintf("ip-%d", rng.Intn(3)),
			"float_amount": float64(rng.Intn(100000)) / 100,
			"created_at":   now.Add(-time.Duration(rng.Int63n(int64(7 * 24 * time.Hour)))).Truncate(time.Second),
		}
	}
	var ingestDur []time.Duration
	var ingestMu sync.Mutex
	started := time.Now()
	var wg sync.WaitGroup
	for s := 0; s < concurrency; s++ {
		wg.Add(1)
		go func(sender int) {
			defer wg.Done()
			for b := 0; b < batches; b++ {
				recs := make([]map[string]any, batchSize)
				for i := range recs {
					recs[i] = record(sender, b, i)
				}
				bs := time.Now()
				err := tm.Run(ctx, func(st ports.MutationStore) error {
					for _, rec := range recs {
						if _, err := st.TenantWriter().UpsertRecord(ctx, model, "transactions", rec, ingestion.ModeCreate, time.Now().UTC()); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					t.Errorf("ingest: %v", err)
					return
				}
				ingestMu.Lock()
				ingestDur = append(ingestDur, time.Since(bs))
				ingestMu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	ingestElapsed := time.Since(started)
	pending := func() int64 {
		var n int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = $1 AND definition_id = $2`,
			model.TenantID.String(), def.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	atEnd := pending()
	appliedAtEnd := applied.Load()
	var plan string
	if rows, err := pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF)
		SELECT id FROM core_ingestion.rollup_deltas
		WHERE tenant_id = $1 AND definition_id = $2
		ORDER BY id LIMIT 5000`, model.TenantID.String(), def.ID); err == nil {
		var lines []string
		for rows.Next() {
			var l string
			_ = rows.Scan(&l)
			lines = append(lines, l)
		}
		rows.Close()
		plan = strings.Join(lines, "\n")
	}
	drainStart := time.Now()
	for pending() > 0 {
		if time.Since(drainStart) > 10*time.Minute {
			t.Fatal("backlog did not drain within 10 minutes")
		}
		time.Sleep(200 * time.Millisecond)
	}
	drain := time.Since(drainStart)
	close(stopApply)
	<-applyDone

	pct := func(d []time.Duration, q float64) time.Duration {
		if len(d) == 0 {
			return 0
		}
		s := append([]time.Duration(nil), d...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[int(q*float64(len(s)-1))]
	}
	total := concurrency * batches * batchSize
	t.Logf("mode=%s tick=%v senders=%d records=%d ingest=%v (%.0f rows/s, batch p50 %v p99 %v)",
		mode, tick, concurrency, total, ingestElapsed.Round(time.Millisecond), float64(total)/ingestElapsed.Seconds(),
		pct(ingestDur, 0.5).Round(time.Millisecond), pct(ingestDur, 0.99).Round(time.Millisecond))
	t.Logf("at ingest end: pending=%d applied=%d; drain after end %v; apply batches=%d p50 %v p90 %v max %v",
		atEnd, appliedAtEnd, drain.Round(time.Millisecond), len(batchDur),
		pct(batchDur, 0.5).Round(time.Millisecond), pct(batchDur, 0.9).Round(time.Millisecond), pct(batchDur, 1).Round(time.Millisecond))
	t.Logf("drain probe plan at ingest end:\n%s", plan)
}
