package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultRollupApplyPassBudget bounds one apply pass. A pass that runs out of
// budget with work left reports Remaining; the next periodic pass continues.
// It is far below the apply worker's River timeout (see riverjobs).
const DefaultRollupApplyPassBudget = 2 * time.Minute

// RollupApplyPassOptions configure RunRollupApplyPass. Zero values take
// defaults.
type RollupApplyPassOptions struct {
	// BatchSize is the number of deltas claimed per transaction.
	BatchSize int
	// Budget bounds the pass's wall-clock time. No new batch starts after it.
	Budget time.Duration
	// Definitions restricts the pass to these (tenant, definition) pairs, in
	// this order. Nil means every 'ready' definition with pending deltas.
	Definitions []RollupDefinitionKey
	// OnBatch, when set, is called after each committed batch.
	OnBatch func(definitionID string, drained int, d time.Duration)
}

// RollupDefinitionKey identifies a rollup definition.
type RollupDefinitionKey struct {
	TenantID     string
	DefinitionID string
}

// RollupApplyPassStats summarizes one pass.
type RollupApplyPassStats struct {
	Definitions int
	Batches     int
	Deltas      int64
	// Busy counts definitions skipped because another applier held them.
	Busy int
	// Remaining is true when the budget ran out with deltas left.
	Remaining bool
	Duration  time.Duration
}

// RunRollupApplyPass applies pending deltas of every 'ready' rollup definition
// that has any, round-robin: each definition gets one batch per round, so a
// hot definition cannot starve the others, until every definition is drained
// or the budget is spent.
//
// Concurrency: each batch takes a transaction-level advisory lock on its
// definition with pg_try_advisory_xact_lock, so concurrent passes (several
// apply workers or replicas) partition the work by definition instead of
// contending on the same bucket rows; a definition held by another applier
// is skipped for the rest of the pass. Deltas are claimed FOR UPDATE SKIP
// LOCKED, so a pass never waits on ingest. Each batch is one short
// transaction holding one pooled connection.
//
// Within a pass, each definition's batches advance a keyset over the delta
// id (applyBatchOptions.afterID). A delta whose id is below the keyset but
// that commits later is applied by the next pass.
func RunRollupApplyPass(ctx context.Context, pool *pgxpool.Pool, opts RollupApplyPassOptions) (RollupApplyPassStats, error) {
	started := time.Now()
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultRollupApplierBatchSize
	}
	if opts.Budget <= 0 {
		opts.Budget = DefaultRollupApplyPassBudget
	}
	var stats RollupApplyPassStats
	defs := opts.Definitions
	if defs == nil {
		var err error
		if defs, err = listReadyDefinitionsWithPendingDeltas(ctx, pool); err != nil {
			return stats, err
		}
	}
	stats.Definitions = len(defs)
	type cursor struct {
		key     RollupDefinitionKey
		afterID int64
	}
	active := make([]cursor, len(defs))
	for i, d := range defs {
		active[i] = cursor{key: d}
	}
	var errs []error
	for len(active) > 0 {
		next := active[:0]
		for _, c := range active {
			if time.Since(started) >= opts.Budget {
				stats.Remaining = true
				stats.Duration = time.Since(started)
				return stats, errors.Join(errs...)
			}
			bs := time.Now()
			res, err := applyRollupDeltaBatch(ctx, pool, c.key.TenantID, c.key.DefinitionID, applyBatchOptions{
				batchSize: opts.BatchSize, afterID: c.afterID, tryLock: true, now: time.Now().UTC(),
			})
			if err != nil {
				if ctx.Err() != nil {
					return stats, ctx.Err()
				}
				// One failing definition does not stop the others.
				errs = append(errs, fmt.Errorf("apply %s/%s: %w", c.key.TenantID, c.key.DefinitionID, err))
				continue
			}
			if res.busy {
				stats.Busy++
				continue
			}
			if res.drained > 0 {
				stats.Batches++
				stats.Deltas += int64(res.drained)
				if opts.OnBatch != nil {
					opts.OnBatch(c.key.DefinitionID, res.drained, time.Since(bs))
				}
			}
			if res.drained == opts.BatchSize {
				c.afterID = res.maxID
				next = append(next, c)
			}
		}
		active = next
	}
	stats.Duration = time.Since(started)
	return stats, errors.Join(errs...)
}

// listReadyDefinitionsWithPendingDeltas returns the 'ready' definitions that
// have at least one pending delta: one probe of idx_rollup_deltas_drain per
// ready definition (TestRollupApplyPassQueryPlans).
func listReadyDefinitionsWithPendingDeltas(ctx context.Context, pool *pgxpool.Pool) ([]RollupDefinitionKey, error) {
	rows, err := pool.Query(ctx, readyDefinitionsWithPendingDeltasSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RollupDefinitionKey
	for rows.Next() {
		var k RollupDefinitionKey
		if err := rows.Scan(&k.TenantID, &k.DefinitionID); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

const readyDefinitionsWithPendingDeltasSQL = `
	SELECT d.tenant_id::text, d.id::text
	FROM core_ingestion.rollup_definitions d
	WHERE d.status = 'ready'
		AND EXISTS (
			SELECT 1 FROM core_ingestion.rollup_deltas x
			WHERE x.tenant_id = d.tenant_id AND x.definition_id = d.id
		)
	ORDER BY d.tenant_id, d.id`
