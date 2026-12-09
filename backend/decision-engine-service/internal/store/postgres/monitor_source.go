package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// MonitorSourceReader reads monitor metric sources: ingestion's rollup read
// contract (core_ingestion.rollup_definitions_v1, rollup_buckets_v1 and
// rollup_pending_deltas_v1, ingestion migration 000009; last_changed_at,
// 000010; all_activity_from and all_*, 000016) and the engine's own
// decision counts. Every query is tenant-qualified and bounded by its inputs;
// the plans are pinned by TestIntegrationMonitorQueryPlans
// (documentation/monitor-query-plans.txt).
type MonitorSourceReader struct {
	db *pgxpool.Pool
}

// NewMonitorSourceReader returns the reader.
func NewMonitorSourceReader(db *pgxpool.Pool) MonitorSourceReader { return MonitorSourceReader{db: db} }

// MonitorRollupDefinitionSQL reads one definition (primary-key probe of
// rollup_definitions; pinned plan). all_activity_from is appended by
// ingestion 000016.
const MonitorRollupDefinitionSQL = `SELECT ` + rollupDefinitionColumns + ` FROM core_ingestion.rollup_definitions_v1
	WHERE tenant_id = $1 AND definition_id = $2`

const rollupDefinitionColumns = `tenant_id::text, definition_id::text, definition_status, purpose, table_name, group_field, partition_field,
	time_field, value_field, value_type, profile_name, profile_scope, created_at, all_activity_from`

func scanRollupDefinition(row pgx.Row) (monitor.RollupDefinition, error) {
	var d monitor.RollupDefinition
	err := row.Scan(&d.TenantID, &d.ID, &d.Status, &d.Purpose, &d.TableName, &d.GroupField, &d.PartitionField, &d.TimeField, &d.ValueField,
		&d.ValueType, &d.ProfileName, &d.ProfileScope, &d.CreatedAt, &d.AllActivityFrom)
	return d, allActivityErr(err)
}

// allActivityErr maps an undefined-column error (SQLSTATE 42703: the view
// lacks ingestion 000016's all_activity_from or all_* columns) to
// ports.ErrMonitorAllActivityUnavailable, so callers fail with a clear
// reason instead of a generic database error, and never read zeros.
func allActivityErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42703" {
		return fmt.Errorf("%w: %s", ports.ErrMonitorAllActivityUnavailable, pgErr.Message)
	}
	return err
}

func (r MonitorSourceReader) RollupDefinition(ctx context.Context, tenantID, definitionID string) (monitor.RollupDefinition, bool, error) {
	d, err := scanRollupDefinition(r.db.QueryRow(ctx, MonitorRollupDefinitionSQL, tenantID, definitionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

func (r MonitorSourceReader) ListRollupDefinitions(ctx context.Context, tenantID string, limit int) ([]monitor.RollupDefinition, error) {
	rows, err := r.db.Query(ctx, `SELECT `+rollupDefinitionColumns+` FROM core_ingestion.rollup_definitions_v1
		WHERE tenant_id = $1 ORDER BY table_name, group_field, definition_id LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, allActivityErr(err)
	}
	defer rows.Close()
	var out []monitor.RollupDefinition
	for rows.Next() {
		d, err := scanRollupDefinition(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, allActivityErr(rows.Err())
}

// MonitorRollupChangesSQL polls a definition's bucket changes since a
// horizon (ingestion 000010 last_changed_at, README "monitor read views"):
// one bounded range of rollup_buckets_changed_idx. last_changed_at is the
// writing transaction's start time, so only changes older than now() -
// margin are consumed; a transaction that started before that has committed
// (apply transactions are well under the margin), so each change is seen
// without de-duplication. A poll that reaches the limit consumes through
// the last complete timestamp (rows sharing the last timestamp are re-read
// by the next poll; a single transaction above the limit is consumed whole
// and reported, so the caller revises every window it may touch).
const MonitorRollupChangesSQL = `WITH h AS (SELECT now() - make_interval(secs => $5::float8) AS horizon),
c AS (
	SELECT b.bucket_start, b.last_changed_at FROM core_ingestion.rollup_buckets_v1 b
	WHERE b.tenant_id = $1 AND b.definition_id = $2 AND b.resolution = $3
	  AND b.last_changed_at > $4 AND b.last_changed_at <= (SELECT horizon FROM h)
	ORDER BY b.last_changed_at LIMIT $8
)
SELECT (SELECT horizon FROM h), count(*)::int, min(c.bucket_start) FILTER (WHERE c.bucket_start >= $6 AND c.bucket_start < $7),
	min(c.last_changed_at), max(c.last_changed_at) FROM c`

func (r MonitorSourceReader) RollupChanges(ctx context.Context, tenantID, definitionID string, resolution int32, after time.Time,
	margin time.Duration, from, to time.Time, limit int) (ports.MonitorRollupChanges, error) {
	var out ports.MonitorRollupChanges
	var horizon time.Time
	var first, last *time.Time
	err := r.db.QueryRow(ctx, MonitorRollupChangesSQL, tenantID, definitionID, resolution, after, margin.Seconds(), from, to, limit).
		Scan(&horizon, &out.Scanned, &out.EarliestBucket, &first, &last)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42703" {
		return ports.MonitorRollupChanges{}, ports.ErrMonitorRollupChangesUnavailable
	}
	if err != nil {
		return out, err
	}
	out.Through = horizon
	if out.Scanned >= limit && first != nil && last != nil {
		out.More = true
		if first.Equal(*last) {
			// One transaction above the limit: consumed whole.
			out.Through, out.Overflow = *last, true
		} else {
			// Re-read the rows sharing the last timestamp next time
			// (timestamptz has microsecond precision).
			out.Through = last.Add(-time.Microsecond)
		}
	}
	return out, nil
}

// MonitorPendingDeltasSQL is the settle check (pinned plan).
const MonitorPendingDeltasSQL = `SELECT EXISTS (SELECT 1 FROM core_ingestion.rollup_pending_deltas_v1
	WHERE tenant_id = $1 AND definition_id = $2 AND event_time < $3)`

func (r MonitorSourceReader) RollupPendingBefore(ctx context.Context, tenantID, definitionID string, end time.Time) (bool, error) {
	var pending bool
	err := r.db.QueryRow(ctx, MonitorPendingDeltasSQL, tenantID, definitionID, end).Scan(&pending)
	return pending, err
}

// MonitorRollupGroupsSQL enumerates a definition's group values in order
// with a recursive "skip scan": one primary-key descent per distinct group
// (rollup_buckets has no index on bucket_start alone, and a range scan over
// every bucket of the definition would read the whole retention).
const MonitorRollupGroupsSQL = `WITH RECURSIVE g(group_value) AS (
	(SELECT b.group_value FROM core_ingestion.rollup_buckets_v1 b
	 WHERE b.tenant_id = $1 AND b.definition_id = $2 AND b.resolution = $3 AND b.group_value > $4
	 ORDER BY b.group_value LIMIT 1)
	UNION ALL
	SELECT (SELECT b.group_value FROM core_ingestion.rollup_buckets_v1 b
	        WHERE b.tenant_id = $1 AND b.definition_id = $2 AND b.resolution = $3 AND b.group_value > g.group_value
	        ORDER BY b.group_value LIMIT 1)
	FROM g WHERE g.group_value IS NOT NULL
)
SELECT group_value FROM g WHERE group_value IS NOT NULL LIMIT $5`

func (r MonitorSourceReader) RollupGroups(ctx context.Context, tenantID, definitionID string, resolution int32, after string, limit int) ([]string, error) {
	rows, err := r.db.Query(ctx, MonitorRollupGroupsSQL, tenantID, definitionID, resolution, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// MonitorRollupCellsSQL reads the buckets of a batch of groups for a set of
// ranges, population baseline_eligible (rows/value_*: exclusion-adjusted
// for profile rollups): one primary-key range probe per (group, range). The
// per-probe aggregate keeps the LATERAL subquery from being flattened into a
// join over every bucket of the definition (which the planner otherwise
// prefers, as TestIntegrationMonitorQueryPlans showed: a parallel sequential
// scan).
const MonitorRollupCellsSQL = `SELECT r.idx, g.group_value, b.partition_value, b.rows, b.value_count, b.value_sum
FROM unnest($4::text[]) AS g(group_value)
CROSS JOIN unnest($5::timestamptz[], $6::timestamptz[]) WITH ORDINALITY AS r(lo, hi, idx)
JOIN LATERAL (
	SELECT x.partition_value, SUM(x.rows)::bigint AS rows, SUM(x.value_count)::bigint AS value_count,
		COALESCE(SUM(x.value_sum), 0)::float8 AS value_sum
	FROM core_ingestion.rollup_buckets_v1 x
	WHERE x.tenant_id = $1 AND x.definition_id = $2 AND x.resolution = $3
	  AND x.group_value = g.group_value AND x.bucket_start >= r.lo AND x.bucket_start < r.hi
	GROUP BY x.partition_value
) b ON true`

// MonitorRollupAllActivityCellsSQL is MonitorRollupCellsSQL for population
// all_activity: the same probes over rollup_buckets_v1.all_* (ingestion
// 000016: the adjusted columns plus the contribution of records under
// training exclusion; equal to the adjusted columns for aggregate rollups).
// The caller checks the definition's all_activity_from before reading.
const MonitorRollupAllActivityCellsSQL = `SELECT r.idx, g.group_value, b.partition_value, b.rows, b.value_count, b.value_sum
FROM unnest($4::text[]) AS g(group_value)
CROSS JOIN unnest($5::timestamptz[], $6::timestamptz[]) WITH ORDINALITY AS r(lo, hi, idx)
JOIN LATERAL (
	SELECT x.partition_value, SUM(x.all_rows)::bigint AS rows, SUM(x.all_value_count)::bigint AS value_count,
		COALESCE(SUM(x.all_value_sum), 0)::float8 AS value_sum
	FROM core_ingestion.rollup_buckets_v1 x
	WHERE x.tenant_id = $1 AND x.definition_id = $2 AND x.resolution = $3
	  AND x.group_value = g.group_value AND x.bucket_start >= r.lo AND x.bucket_start < r.hi
	GROUP BY x.partition_value
) b ON true`

func (r MonitorSourceReader) RollupCells(ctx context.Context, tenantID, definitionID, population string, resolution int32, groups []string,
	ranges []monitor.TimeRange) ([]ports.MonitorRangeCell, error) {
	var query string
	switch population {
	case monitor.PopulationAllActivity:
		query = MonitorRollupAllActivityCellsSQL
	case monitor.PopulationBaselineEligible:
		query = MonitorRollupCellsSQL
	default:
		return nil, fmt.Errorf("unknown rollup population %q", population)
	}
	if len(groups) == 0 || len(ranges) == 0 {
		return nil, nil
	}
	lo, hi := rangeArrays(ranges)
	rows, err := r.db.Query(ctx, query, tenantID, definitionID, resolution, groups, lo, hi)
	if err != nil {
		return nil, allActivityErr(err)
	}
	defer rows.Close()
	var out []ports.MonitorRangeCell
	for rows.Next() {
		var idx int64
		var c monitor.Cell
		if err := rows.Scan(&idx, &c.Group, &c.Partition, &c.Rows, &c.ValueCount, &c.ValueSum); err != nil {
			return nil, err
		}
		out = append(out, ports.MonitorRangeCell{Range: int(idx - 1), Cell: c})
	}
	return out, allActivityErr(rows.Err())
}

func (r MonitorSourceReader) DecisionCoverage(ctx context.Context, tenantID string) (monitor.DecisionCoverage, bool, error) {
	var c monitor.DecisionCoverage
	err := r.db.QueryRow(ctx, `SELECT coverage_start, complete_through FROM core.monitor_decision_count_cursors WHERE tenant_id = $1`,
		tenantID).Scan(&c.CoverageStart, &c.CompleteThrough)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// MonitorDecisionCellsSQL reads the decision counts for a set of ranges: one
// primary-key range probe per range.
const MonitorDecisionCellsSQL = `SELECT r.idx, c.scenario_id::text, c.outcome, SUM(c.decisions)::bigint
FROM unnest($2::timestamptz[], $3::timestamptz[]) WITH ORDINALITY AS r(lo, hi, idx)
JOIN core.monitor_decision_counts c ON c.tenant_id = $1 AND c.bucket_start >= r.lo AND c.bucket_start < r.hi
GROUP BY r.idx, c.scenario_id, c.outcome`

func (r MonitorSourceReader) DecisionCells(ctx context.Context, tenantID string, ranges []monitor.TimeRange) ([]ports.MonitorRangeCell, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	lo, hi := rangeArrays(ranges)
	rows, err := r.db.Query(ctx, MonitorDecisionCellsSQL, tenantID, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.MonitorRangeCell
	for rows.Next() {
		var idx int64
		var c monitor.Cell
		if err := rows.Scan(&idx, &c.Scenario, &c.Partition, &c.Rows); err != nil {
			return nil, err
		}
		out = append(out, ports.MonitorRangeCell{Range: int(idx - 1), Cell: c})
	}
	return out, rows.Err()
}

func rangeArrays(ranges []monitor.TimeRange) ([]time.Time, []time.Time) {
	lo := make([]time.Time, len(ranges))
	hi := make([]time.Time, len(ranges))
	for i, r := range ranges {
		lo[i], hi[i] = r.Start.UTC(), r.End.UTC()
	}
	return lo, hi
}
