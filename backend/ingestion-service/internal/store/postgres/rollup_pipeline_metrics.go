package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pipeline metrics read from the database, so they are the same whichever
// API replica serves them and include work done by every worker process
// (the process-local counters in RollupMetrics only cover the serving
// process, which is not the worker).
//
// Every count is bounded: a backlog is counted up to PipelineCountCap rows
// (an index-only scan of at most that many entries) and reported as capped
// beyond it, so a scrape never scans an arbitrarily large backlog.

// PipelineCountCap bounds each backlog count.
const PipelineCountCap = 10000

// maxPipelineDefinitions bounds the per-definition list (oldest first).
const maxPipelineDefinitions = 100

// RollupDefinitionBacklog is one definition's pending delta backlog.
type RollupDefinitionBacklog struct {
	TenantID      string `json:"tenant_id"`
	DefinitionID  string `json:"definition_id"`
	Status        string `json:"status"`
	PendingDeltas int64  `json:"pending_deltas"`
	// PendingDeltasCapped is true when the backlog is at least
	// PipelineCountCap (PendingDeltas is then the cap).
	PendingDeltasCapped bool `json:"pending_deltas_capped"`
	// OldestCapturedAt is the capture time of the definition's oldest
	// pending delta (lowest id); OldestAgeSeconds its age at read time.
	OldestCapturedAt time.Time `json:"oldest_captured_at"`
	OldestAgeSeconds float64   `json:"oldest_age_seconds"`
}

// RollupPipelineMetrics is the database-backed pipeline snapshot.
type RollupPipelineMetrics struct {
	// Definitions with pending deltas, oldest backlog first, at most 100.
	PendingByDefinition []RollupDefinitionBacklog `json:"pending_by_definition"`
	// OldestPendingAgeSeconds is the largest OldestAgeSeconds (0 when idle).
	OldestPendingAgeSeconds float64 `json:"oldest_pending_age_seconds"`
	// Dirty profile entities awaiting the refresh, bounded like the deltas.
	ProfileDirtyEntities       int64 `json:"profile_dirty_entities"`
	ProfileDirtyEntitiesCapped bool  `json:"profile_dirty_entities_capped"`
	// Urgent dirty entities (training exclusion changes) awaiting the urgent
	// refresh.
	ProfileUrgentDirtyEntities int64 `json:"profile_urgent_dirty_entities"`
	// Seen-value sets by record marker backfill state.
	SeenMarkerBackfillByState map[string]int `json:"seen_marker_backfill_by_state"`
}

const rollupBacklogSQL = `
	SELECT d.tenant_id::text, d.id::text, d.status, c.n, o.captured_at,
		EXTRACT(EPOCH FROM (now() - o.captured_at))::float8
	FROM core_ingestion.rollup_definitions d
	CROSS JOIN LATERAL (
		SELECT x.captured_at FROM core_ingestion.rollup_deltas x
		WHERE x.tenant_id = d.tenant_id AND x.definition_id = d.id
		ORDER BY x.id LIMIT 1
	) o
	CROSS JOIN LATERAL (
		SELECT count(*) AS n FROM (
			SELECT 1 FROM core_ingestion.rollup_deltas x
			WHERE x.tenant_id = d.tenant_id AND x.definition_id = d.id
			-- ORDER BY keeps the count on idx_rollup_deltas_drain; without it
			-- the planner may bet on a LIMITed Seq Scan of the whole table.
			ORDER BY x.id
			LIMIT $1
		) b
	) c
	WHERE d.status <> 'disabled'
	ORDER BY o.captured_at
	LIMIT $2`

// jit is off because the disabled plan types' cost penalty would otherwise
// push the estimate past jit_above_cost and spend ~100 ms compiling.
const rollupBacklogPlannerSettings = `SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; SET LOCAL jit = off`

const profileDirtySQL = `
	SELECT
		(SELECT count(*) FROM (SELECT 1 FROM core_ingestion.profile_dirty_entities LIMIT $1) a),
		(SELECT count(*) FROM (SELECT 1 FROM core_ingestion.profile_dirty_entities WHERE urgent LIMIT $1) u)`

// ReadRollupPipelineMetrics reads the pipeline snapshot: per definition, one
// probe for the oldest delta and one bounded count over
// idx_rollup_deltas_drain (TestRollupPipelineMetrics pins the plan).
func ReadRollupPipelineMetrics(ctx context.Context, pool *pgxpool.Pool) (RollupPipelineMetrics, error) {
	out := RollupPipelineMetrics{PendingByDefinition: []RollupDefinitionBacklog{}, SeenMarkerBackfillByState: map[string]int{}}
	// The bounded counts must walk idx_rollup_deltas_drain in id order and
	// stop at the cap. Depending on its estimates the planner otherwise picks
	// a LIMITed Seq Scan (unbounded for a small backlog in a large table) or
	// a Bitmap Heap Scan plus Sort (reads the whole backlog). The settings
	// are local to this read-only transaction.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, rollupBacklogPlannerSettings); err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, rollupBacklogSQL, PipelineCountCap, maxPipelineDefinitions)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var b RollupDefinitionBacklog
		if err := rows.Scan(&b.TenantID, &b.DefinitionID, &b.Status, &b.PendingDeltas, &b.OldestCapturedAt, &b.OldestAgeSeconds); err != nil {
			rows.Close()
			return out, err
		}
		b.PendingDeltasCapped = b.PendingDeltas >= PipelineCountCap
		if b.OldestAgeSeconds > out.OldestPendingAgeSeconds {
			out.OldestPendingAgeSeconds = b.OldestAgeSeconds
		}
		out.PendingByDefinition = append(out.PendingByDefinition, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	if err := pool.QueryRow(ctx, profileDirtySQL, PipelineCountCap).Scan(&out.ProfileDirtyEntities, &out.ProfileUrgentDirtyEntities); err != nil {
		return out, err
	}
	out.ProfileDirtyEntitiesCapped = out.ProfileDirtyEntities >= PipelineCountCap
	rows, err = pool.Query(ctx, `SELECT marker_backfill_state, count(*)::int FROM core_ingestion.seen_value_definitions GROUP BY 1`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return out, err
		}
		out.SeenMarkerBackfillByState[state] = n
	}
	return out, rows.Err()
}
