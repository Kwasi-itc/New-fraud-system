package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ruleperf"
)

// foldRuleHourly folds the tenant's rule executions of decisions created in
// [$2, $3) into hourly buckets (decisions_tenant_created_idx, then
// rule_executions_decision_idx per decision).
const foldRuleHourly = `INSERT INTO core.rule_performance_hourly
  (tenant_id, scenario_id, rule_id, bucket_start, executions, hits, skipped, snoozed,
   hit_approve, hit_review, hit_block_and_review, hit_decline)
SELECT d.tenant_id, d.scenario_id, re.rule_id, date_trunc('hour', d.created_at), count(*),
  count(*) FILTER (WHERE re.outcome = 'hit'),
  count(*) FILTER (WHERE re.outcome = 'skipped'),
  count(*) FILTER (WHERE re.outcome = 'snoozed'),
  count(*) FILTER (WHERE re.outcome = 'hit' AND d.outcome = 'approve'),
  count(*) FILTER (WHERE re.outcome = 'hit' AND d.outcome = 'review'),
  count(*) FILTER (WHERE re.outcome = 'hit' AND d.outcome = 'block_and_review'),
  count(*) FILTER (WHERE re.outcome = 'hit' AND d.outcome = 'decline')
FROM core.decisions d JOIN core.rule_executions re ON re.decision_id = d.id
WHERE d.tenant_id = $1 AND d.created_at >= $2 AND d.created_at < $3
GROUP BY d.tenant_id, d.scenario_id, re.rule_id, date_trunc('hour', d.created_at)
ON CONFLICT (tenant_id, scenario_id, rule_id, bucket_start) DO UPDATE SET
  executions = EXCLUDED.executions, hits = EXCLUDED.hits, skipped = EXCLUDED.skipped, snoozed = EXCLUDED.snoozed,
  hit_approve = EXCLUDED.hit_approve, hit_review = EXCLUDED.hit_review,
  hit_block_and_review = EXCLUDED.hit_block_and_review, hit_decline = EXCLUDED.hit_decline`

// foldAnomalyHourly folds the anomaly_score aliases of the same decisions'
// lineage into hourly alias/score-band buckets.
const foldAnomalyHourly = `INSERT INTO core.rule_performance_anomaly_hourly
  (tenant_id, scenario_id, alias, band, bucket_start, decisions, approve, review, block_and_review, decline)
SELECT d.tenant_id, d.scenario_id, m.alias, core.rule_performance_score_band(m.score), date_trunc('hour', d.created_at), count(*),
  count(*) FILTER (WHERE d.outcome = 'approve'),
  count(*) FILTER (WHERE d.outcome = 'review'),
  count(*) FILTER (WHERE d.outcome = 'block_and_review'),
  count(*) FILTER (WHERE d.outcome = 'decline')
FROM core.decisions d
CROSS JOIN LATERAL (
  SELECT e->>'alias' AS alias, CASE WHEN jsonb_typeof(e->'score') = 'number' THEN (e->>'score')::numeric END AS score
  FROM jsonb_array_elements(d.anomaly_lineage->'models') e
  WHERE coalesce(e->>'alias', '') <> '' AND octet_length(e->>'alias') <= 200) m
WHERE d.tenant_id = $1 AND d.created_at >= $2 AND d.created_at < $3
  AND jsonb_typeof(d.anomaly_lineage->'models') = 'array'
GROUP BY d.tenant_id, d.scenario_id, m.alias, core.rule_performance_score_band(m.score), date_trunc('hour', d.created_at)
ON CONFLICT (tenant_id, scenario_id, alias, band, bucket_start) DO UPDATE SET
  decisions = EXCLUDED.decisions, approve = EXCLUDED.approve, review = EXCLUDED.review,
  block_and_review = EXCLUDED.block_and_review, decline = EXCLUDED.decline`

// RulePerformanceFoldStatements returns the fold statements ($1 tenant, $2
// from, $3 to) for query plan recording.
func RulePerformanceFoldStatements() []string { return []string{foldRuleHourly, foldAnomalyHourly} }

// RulePerformanceStore maintains and reads the rule performance read models of
// migration 000059 (README "Rule performance"): hourly rule execution and
// anomaly band rollups folded by the rule_performance_rollup job, and case
// decision facts written by the case training-state receiver.
type RulePerformanceStore struct {
	DB       *pgxpool.Pool
	snapshot pgx.Tx
}

func (s RulePerformanceStore) reads() queryable {
	if s.snapshot != nil {
		return s.snapshot
	}
	return s.DB
}

// rulePerformanceFoldTimeout bounds one hour's fold transaction.
const rulePerformanceFoldTimeout = "60s"

// rulePerformanceReadWorkMem is the per-request work_mem of the case outcome
// read (one connection per request; budget it with the API pool size).
const rulePerformanceReadWorkMem = "32MB"

// RollupTenants lists tenants that have decisions, with a recursive skip scan
// of decisions_tenant_created_idx (one index descent per tenant).
func (s RulePerformanceStore) RollupTenants(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `WITH RECURSIVE t AS (
  (SELECT tenant_id FROM core.decisions ORDER BY tenant_id LIMIT 1)
  UNION ALL
  SELECT (SELECT d.tenant_id FROM core.decisions d WHERE d.tenant_id > t.tenant_id ORDER BY d.tenant_id LIMIT 1)
  FROM t WHERE t.tenant_id IS NOT NULL)
SELECT tenant_id::text FROM t WHERE tenant_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// RollupState returns the tenant's rollup coverage (ok=false before its first
// fold).
func (s RulePerformanceStore) RollupState(ctx context.Context, tenantID string) (ruleperf.RollupState, bool, error) {
	var st ruleperf.RollupState
	err := s.reads().QueryRow(ctx, `SELECT covered_from, rolled_up_to FROM core.rule_performance_rollup_state WHERE tenant_id = $1`,
		tenantID).Scan(&st.CoveredFrom, &st.RolledUpTo)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, false, nil
	}
	return st, err == nil, err
}

// InitRollupState creates the tenant's state at start (an hour boundary) when
// it has none. It returns the stored state.
func (s RulePerformanceStore) InitRollupState(ctx context.Context, tenantID string, start, now time.Time) (ruleperf.RollupState, error) {
	if _, err := s.DB.Exec(ctx, `INSERT INTO core.rule_performance_rollup_state (tenant_id, covered_from, rolled_up_to, updated_at)
VALUES ($1, $2, $2, $3) ON CONFLICT (tenant_id) DO NOTHING`, tenantID, start, now); err != nil {
		return ruleperf.RollupState{}, err
	}
	st, _, err := s.RollupState(ctx, tenantID)
	return st, err
}

// NextDecisionAt returns the creation time of the tenant's first decision in
// [from, to), or ok=false when there is none (one index probe).
func (s RulePerformanceStore) NextDecisionAt(ctx context.Context, tenantID string, from, to time.Time) (time.Time, bool, error) {
	var at *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT min(created_at) FROM core.decisions WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3`,
		tenantID, from, to).Scan(&at); err != nil {
		return time.Time{}, false, err
	}
	if at == nil {
		return time.Time{}, false, nil
	}
	return *at, true, nil
}

// FoldHours folds the tenant's decisions created in [from, to) into hourly
// buckets and advances the watermark from `from` to `to` in one short
// transaction. from and to are hour boundaries; [from, to) is either one hour
// or a range known to contain no decision except in its last hour (skipping
// empty hours). It returns false, changing nothing, when the watermark is no
// longer `from` (another run advanced it): the state row lock serializes
// concurrent runs for a tenant.
func (s RulePerformanceStore) FoldHours(ctx context.Context, tenantID string, from, to, now time.Time) (bool, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout = '`+rulePerformanceFoldTimeout+`'`); err != nil {
		return false, err
	}
	var watermark time.Time
	err = tx.QueryRow(ctx, `SELECT rolled_up_to FROM core.rule_performance_rollup_state WHERE tenant_id = $1 FOR UPDATE`, tenantID).Scan(&watermark)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !watermark.Equal(from) {
		return false, nil
	}
	// Buckets are keyed by the hour of the decision's creation time. A
	// re-fold (never expected: the watermark moves in this transaction)
	// replaces rather than adds.
	if _, err = tx.Exec(ctx, foldRuleHourly,
		tenantID, from, to); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, foldAnomalyHourly,
		tenantID, from, to); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE core.rule_performance_rollup_state SET rolled_up_to = $2, updated_at = $3 WHERE tenant_id = $1`,
		tenantID, to, now); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// PruneBefore deletes up to limit of the tenant's buckets that start before
// cutoff from each rollup table and returns how many rows were deleted.
func (s RulePerformanceStore) PruneBefore(ctx context.Context, tenantID string, cutoff time.Time, limit int) (int64, error) {
	var total int64
	for _, stmt := range []string{
		`DELETE FROM core.rule_performance_hourly WHERE ctid IN (
  SELECT ctid FROM core.rule_performance_hourly WHERE tenant_id = $1 AND bucket_start < $2 LIMIT $3)`,
		`DELETE FROM core.rule_performance_anomaly_hourly WHERE ctid IN (
  SELECT ctid FROM core.rule_performance_anomaly_hourly WHERE tenant_id = $1 AND bucket_start < $2 LIMIT $3)`,
	} {
		tag, err := s.DB.Exec(ctx, stmt, tenantID, cutoff, limit)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
	}
	if total > 0 {
		// Coverage starts no earlier than the oldest bucket still kept.
		if _, err := s.DB.Exec(ctx, `UPDATE core.rule_performance_rollup_state SET covered_from = $2
WHERE tenant_id = $1 AND covered_from < $2 AND rolled_up_to >= $2`, tenantID, cutoff); err != nil {
			return total, err
		}
	}
	return total, nil
}

// ScenarioExists reports whether the scenario belongs to the tenant, and its
// live iteration id ("" when none).
func (s RulePerformanceStore) ScenarioExists(ctx context.Context, tenantID, scenarioID string) (bool, string, error) {
	var live *string
	err := s.reads().QueryRow(ctx, `SELECT live_iteration_id::text FROM core.scenarios WHERE tenant_id = $1 AND id = $2`, tenantID, scenarioID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if live == nil {
		return true, "", nil
	}
	return true, *live, nil
}

// RuleCounts sums the scenario's hourly rule buckets in [from, to); ruleID ""
// means every rule. Reads the primary key range (tenant, scenario[, rule]).
func (s RulePerformanceStore) RuleCounts(ctx context.Context, tenantID, scenarioID, ruleID string, from, to time.Time) ([]ruleperf.RuleCounts, error) {
	rows, err := s.reads().Query(ctx, `SELECT rule_id::text, sum(executions)::bigint, sum(hits)::bigint, sum(skipped)::bigint, sum(snoozed)::bigint,
  sum(hit_approve)::bigint, sum(hit_review)::bigint, sum(hit_block_and_review)::bigint, sum(hit_decline)::bigint
FROM core.rule_performance_hourly
WHERE tenant_id = $1 AND scenario_id = $2 AND ($3::uuid IS NULL OR rule_id = $3::uuid) AND bucket_start >= $4 AND bucket_start < $5
GROUP BY rule_id ORDER BY rule_id`, tenantID, scenarioID, nullableEmptyString(ruleID), from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ruleperf.RuleCounts, error) {
		var c ruleperf.RuleCounts
		err := row.Scan(&c.RuleID, &c.Executions, &c.Hits, &c.Skipped, &c.Snoozed, &c.Approve, &c.Review, &c.BlockAndReview, &c.Decline)
		return c, err
	})
}

// RuleDaily returns one rule's executions and hits per UTC day in [from, to).
func (s RulePerformanceStore) RuleDaily(ctx context.Context, tenantID, scenarioID, ruleID string, from, to time.Time) ([]ruleperf.DailyCounts, error) {
	rows, err := s.reads().Query(ctx, `SELECT date_trunc('day', bucket_start AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS day,
  sum(executions)::bigint, sum(hits)::bigint
FROM core.rule_performance_hourly
WHERE tenant_id = $1 AND scenario_id = $2 AND rule_id = $3 AND bucket_start >= $4 AND bucket_start < $5
GROUP BY 1 ORDER BY 1`, tenantID, scenarioID, ruleID, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ruleperf.DailyCounts, error) {
		var d ruleperf.DailyCounts
		err := row.Scan(&d.Day, &d.Executions, &d.Hits)
		return d, err
	})
}

// AnomalyCounts sums the scenario's hourly anomaly band buckets in [from, to).
func (s RulePerformanceStore) AnomalyCounts(ctx context.Context, tenantID, scenarioID string, from, to time.Time) ([]ruleperf.AnomalyCounts, error) {
	rows, err := s.reads().Query(ctx, `SELECT alias, band, sum(decisions)::bigint, sum(approve)::bigint, sum(review)::bigint,
  sum(block_and_review)::bigint, sum(decline)::bigint
FROM core.rule_performance_anomaly_hourly
WHERE tenant_id = $1 AND scenario_id = $2 AND bucket_start >= $3 AND bucket_start < $4
GROUP BY alias, band ORDER BY alias, band`, tenantID, scenarioID, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ruleperf.AnomalyCounts, error) {
		var c ruleperf.AnomalyCounts
		err := row.Scan(&c.Alias, &c.Band, &c.Executions, &c.Approve, &c.Review, &c.BlockAndReview, &c.Decline)
		return c, err
	})
}

// CaseOutcomes applies the counting rule (package ruleperf) to the scenario's
// case-linked decisions created in [from, to), in one statement: facts by
// case_decision_facts_scenario_created_idx, current case state by the
// core.case_training_states primary key. A case's state is the newest state
// observed through any of its decisions; each case counts once per rule (or
// alias band) that hit at least one of its decisions in the window. ruleID ""
// means every rule; anomaly rows are returned only then.
func (s RulePerformanceStore) CaseOutcomes(ctx context.Context, tenantID, scenarioID, ruleID string, from, to time.Time) ([]ruleperf.CaseOutcomeRow, error) {
	// A read-only transaction only to scope work_mem: the (rule, case) pairs
	// of a busy scenario over 90 days are hundreds of thousands of rows, which
	// spill to disk at the 4MB default (README "Rule performance", plans).
	var tx pgx.Tx
	var err error
	if s.snapshot != nil {
		tx, err = s.snapshot.Begin(ctx)
	} else {
		tx, err = s.DB.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	}
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SET LOCAL work_mem = '`+rulePerformanceReadWorkMem+`'`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `WITH f AS (
  SELECT f.decision_id, f.hit_rule_ids, f.anomaly_scores, s.case_id, s.case_status, s.outcome, s.updated_at, s.last_sequence
  FROM core.case_decision_facts f
  JOIN core.case_training_states s ON s.tenant_id = f.tenant_id AND s.decision_id = f.decision_id
  WHERE f.tenant_id = $1 AND f.scenario_id = $2 AND f.decision_created_at >= $3 AND f.decision_created_at < $4
    AND s.case_status IS NOT NULL
    AND ($5::uuid IS NULL OR $5::uuid = ANY (f.hit_rule_ids))
), cs AS (
  SELECT DISTINCT ON (case_id) case_id, case_status, coalesce(outcome, '') AS outcome
  FROM f ORDER BY case_id, updated_at DESC, last_sequence DESC
), keyed AS (
  SELECT 'rule' AS kind, r.rule_id::text AS key, '' AS band, f.case_id
  FROM f CROSS JOIN LATERAL unnest(f.hit_rule_ids) AS r(rule_id)
  WHERE $5::uuid IS NULL OR r.rule_id = $5::uuid
  UNION ALL
  SELECT 'anomaly', a.key, core.rule_performance_score_band(
           CASE WHEN jsonb_typeof(a.value) = 'number' THEN (a.value #>> '{}')::numeric END), f.case_id
  FROM f CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(f.anomaly_scores) = 'object' THEN f.anomaly_scores ELSE '{}'::jsonb END) a
  WHERE $5::uuid IS NULL
  UNION ALL
  SELECT 'scenario', '', '', f.case_id FROM f WHERE $5::uuid IS NULL
), per_case AS (
  SELECT kind, key, band, case_id, count(*) AS decisions FROM keyed GROUP BY kind, key, band, case_id
)
SELECT p.kind, p.key, p.band, cs.case_status, cs.outcome, count(*)::bigint AS cases, sum(p.decisions)::bigint AS decisions
FROM per_case p JOIN cs ON cs.case_id = p.case_id
GROUP BY p.kind, p.key, p.band, cs.case_status, cs.outcome`, tenantID, scenarioID, from, to, nullableEmptyString(ruleID))
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ruleperf.CaseOutcomeRow, error) {
		var r ruleperf.CaseOutcomeRow
		err := row.Scan(&r.Kind, &r.Key, &r.Band, &r.Status, &r.Outcome, &r.Cases, &r.Decisions)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// RuleMetadata returns the scenario's rules among ruleIDs plus every rule of
// its live iteration (liveIterationID "" for none), bounded by limit.
func (s RulePerformanceStore) RuleMetadata(ctx context.Context, tenantID, scenarioID, liveIterationID string, ruleIDs []string, limit int) ([]ruleperf.RuleMeta, error) {
	rows, err := s.reads().Query(ctx, `SELECT r.id::text, r.name, r.iteration_id::text, i.version, r.stable_rule_id, r.display_order,
  ($3::uuid IS NOT NULL AND r.iteration_id = $3::uuid) AS live
FROM core.rules r JOIN core.scenario_iterations i ON i.id = r.iteration_id AND i.tenant_id = r.tenant_id
WHERE r.tenant_id = $1 AND i.scenario_id = $2 AND (r.id = ANY ($4::uuid[]) OR ($3::uuid IS NOT NULL AND r.iteration_id = $3::uuid))
ORDER BY live DESC, r.display_order, r.created_at, r.id
LIMIT $5`, tenantID, scenarioID, nullableEmptyString(liveIterationID), ruleIDs, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ruleperf.RuleMeta, error) {
		var m ruleperf.RuleMeta
		err := row.Scan(&m.RuleID, &m.Name, &m.IterationID, &m.IterationVersion, &m.StableRuleID, &m.DisplayOrder, &m.Live)
		return m, err
	})
}
