package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultProfileUrgentRefreshBudget bounds one urgent refresh run.
const DefaultProfileUrgentRefreshBudget = time.Minute

// ProfileUrgentRefreshStats summarizes one urgent refresh run.
type ProfileUrgentRefreshStats struct {
	// Applied is the apply pass over definitions with urgent pending deltas.
	Applied     RollupApplyPassStats
	Definitions int
	Recomputed  int
	Deleted     int
	Failed      int
	// Remaining is true when the budget ran out with urgent work left.
	Remaining bool
}

// RefreshUrgentProfiles brings profiles up to date for entities touched by
// urgent deltas (the training exclusion consumer's retractions and re-adds),
// without waiting for the hourly refresh:
//
//  1. definitions with urgent pending deltas are drained by an apply pass
//     (all of their pending deltas, since deltas apply in id order), which
//     marks the touched entities urgent in profile_dirty_entities;
//  2. urgent dirty entities of 'ready' profile definitions are recomputed by
//     the same code path as the hourly refresh, in batches of batchSize,
//     each one short read transaction and one short write transaction. A
//     recompute consumes the dirty mark it observed, so the hourly refresh
//     does not repeat the work, and a change made meanwhile keeps its mark.
//
// Both lookups use partial indexes on urgent rows (rollup_deltas_urgent_idx,
// profile_dirty_entities_urgent_idx), so a run with nothing urgent costs two
// index probes of empty indexes.
func RefreshUrgentProfiles(ctx context.Context, pool *pgxpool.Pool, now time.Time, batchSize int, budget time.Duration) (ProfileUrgentRefreshStats, error) {
	var stats ProfileUrgentRefreshStats
	started := time.Now()
	if batchSize <= 0 {
		batchSize = DefaultProfileRefreshBatchSize
	}
	if budget <= 0 {
		budget = DefaultProfileUrgentRefreshBudget
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	urgentDefs, err := scanDefinitionKeys(ctx, pool, `
		SELECT DISTINCT tenant_id::text, definition_id::text
		FROM core_ingestion.rollup_deltas
		WHERE urgent
		ORDER BY 1, 2`)
	if err != nil {
		return stats, err
	}
	if len(urgentDefs) > 0 {
		stats.Applied, err = RunRollupApplyPass(ctx, pool, RollupApplyPassOptions{Definitions: urgentDefs, Budget: budget})
		if err != nil {
			return stats, err
		}
		if stats.Applied.Remaining {
			stats.Remaining = true
			return stats, nil
		}
	}

	dirtyDefs, err := scanDefinitionKeys(ctx, pool, `
		SELECT DISTINCT tenant_id::text, definition_id::text
		FROM core_ingestion.profile_dirty_entities
		WHERE urgent
		ORDER BY 1, 2`)
	if err != nil || len(dirtyDefs) == 0 {
		return stats, err
	}
	repo := NewProfileRepository(pool)
	var refreshStats ProfileRefreshStats
	for _, key := range dirtyDefs {
		defs, err := repo.list(ctx, profileJoinSelect+` WHERE pd.tenant_id = $1 AND pd.definition_id = $2 AND rd.status = 'ready'`,
			key.TenantID, key.DefinitionID)
		if err != nil {
			return stats, err
		}
		if len(defs) == 0 {
			// Not ready (or not a profile): the hourly refresh or the next
			// backfill handles it; its marks stay.
			continue
		}
		stats.Definitions++
		d := defs[0]
		var afterGroup, afterPartition *string
		for {
			if time.Since(started) >= budget {
				stats.Remaining = true
				stats.Recomputed, stats.Deleted, stats.Failed = refreshStats.Recomputed, refreshStats.Deleted, refreshStats.Failed
				return stats, nil
			}
			targets, err := urgentDirtyTargets(ctx, pool, key, afterGroup, afterPartition, batchSize)
			if err != nil {
				return stats, err
			}
			if len(targets) == 0 {
				break
			}
			last := targets[len(targets)-1].key
			afterGroup, afterPartition = &last.groupValue, &last.partitionValue
			if err := recomputeProfileBatch(ctx, pool, d, targets, now, &refreshStats); err != nil {
				return stats, err
			}
			if len(targets) < batchSize {
				break
			}
		}
	}
	stats.Recomputed, stats.Deleted, stats.Failed = refreshStats.Recomputed, refreshStats.Deleted, refreshStats.Failed
	return stats, nil
}

func urgentDirtyTargets(ctx context.Context, pool *pgxpool.Pool, key RollupDefinitionKey, afterGroup, afterPartition *string, limit int) ([]profileTarget, error) {
	rows, err := pool.Query(ctx, `
		SELECT group_value, partition_value, mark
		FROM core_ingestion.profile_dirty_entities
		WHERE tenant_id = $1 AND definition_id = $2 AND urgent
			AND ($3::text IS NULL OR (group_value, partition_value) > ($3::text, $4::text))
		ORDER BY group_value, partition_value
		LIMIT $5`, key.TenantID, key.DefinitionID, afterGroup, afterPartition, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []profileTarget
	for rows.Next() {
		var t profileTarget
		var mark int64
		if err := rows.Scan(&t.key.groupValue, &t.key.partitionValue, &mark); err != nil {
			return nil, err
		}
		t.mark = &mark
		out = append(out, t)
	}
	return out, rows.Err()
}

func scanDefinitionKeys(ctx context.Context, pool *pgxpool.Pool, stmt string, args ...any) ([]RollupDefinitionKey, error) {
	rows, err := pool.Query(ctx, stmt, args...)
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
