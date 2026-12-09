package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/dashboard"
)

// DashboardStore owns the live dashboard's decision rollup (migration
// 000058, README "Live dashboard").
type DashboardStore struct {
	db *pgxpool.Pool
}

// NewDashboardStore returns the dashboard store.
func NewDashboardStore(db *pgxpool.Pool) DashboardStore { return DashboardStore{db: db} }

// DashboardDrainSQL claims up to $1 committed decisions from the feed and
// folds them into the per-minute counts, in one statement:
//
//   - claimed: up to $1 feed rows in primary-key order, locked FOR UPDATE
//     SKIP LOCKED (a concurrent drain takes other rows) and deleted by
//     ctid (a TID scan; the rows are locked, so their ctid is stable),
//     returned with their
//     minute (date_bin from the Unix epoch, so independent of the session
//     time zone);
//   - outcomes, hits, anomaly: one upsert per key, in key order (concurrent
//     drains lock shared keys in the same order). Rule hits read the claimed
//     decisions' rule executions by rule_executions_decision_idx and the rule
//     by primary key; anomaly bins read the decision by primary key. Both are
//     committed: a feed row is visible only once its decision's transaction
//     committed.
//
// It returns the number of decisions claimed.
const DashboardDrainSQL = `WITH claimed AS (
	DELETE FROM core.dashboard_decision_feed f
	WHERE f.ctid = ANY(ARRAY(
		SELECT ctid FROM core.dashboard_decision_feed ORDER BY decision_id LIMIT $1 FOR UPDATE SKIP LOCKED))
	RETURNING f.decision_id, f.tenant_id, f.scenario_id, f.outcome,
		date_bin(interval '1 minute', f.created_at, TIMESTAMPTZ '1970-01-01 00:00:00+00') AS bucket_start
), outcomes AS (
	INSERT INTO core.dashboard_decision_minutes AS m (tenant_id, bucket_start, outcome, decisions)
	SELECT c.tenant_id, c.bucket_start, c.outcome, count(*) FROM claimed c
	GROUP BY c.tenant_id, c.bucket_start, c.outcome
	ORDER BY c.tenant_id, c.bucket_start, c.outcome
	ON CONFLICT (tenant_id, bucket_start, outcome) DO UPDATE SET decisions = m.decisions + EXCLUDED.decisions
	RETURNING 1
), hits AS (
	INSERT INTO core.dashboard_rule_hit_minutes AS h (tenant_id, bucket_start, scenario_id, rule_key, rule_name, hits)
	SELECT c.tenant_id, c.bucket_start, c.scenario_id, coalesce(nullif(r.stable_rule_id, ''), re.rule_id::text), max(re.rule_name), count(*)
	FROM claimed c
	JOIN core.rule_executions re ON re.decision_id = c.decision_id AND re.outcome = 'hit'
	LEFT JOIN core.rules r ON r.id = re.rule_id AND r.tenant_id = c.tenant_id
	GROUP BY 1, 2, 3, 4
	ORDER BY 1, 2, 3, 4
	ON CONFLICT (tenant_id, bucket_start, scenario_id, rule_key) DO UPDATE SET hits = h.hits + EXCLUDED.hits, rule_name = EXCLUDED.rule_name
	RETURNING 1
), anomaly AS (
	INSERT INTO core.dashboard_anomaly_minutes AS a (tenant_id, bucket_start, bin, decisions)
	SELECT c.tenant_id, c.bucket_start, least(9, greatest(0, floor(s.score / 10)))::smallint, count(*)
	FROM claimed c
	JOIN core.decisions d ON d.id = c.decision_id AND d.tenant_id = c.tenant_id
	CROSS JOIN LATERAL (
		SELECT max((m->>'score')::float8) AS score
		FROM jsonb_array_elements(CASE WHEN jsonb_typeof(d.anomaly_lineage->'models') = 'array' THEN d.anomaly_lineage->'models' ELSE '[]'::jsonb END) m
		WHERE jsonb_typeof(m->'score') = 'number') s
	WHERE d.anomaly_lineage IS NOT NULL AND s.score IS NOT NULL
	GROUP BY 1, 2, 3
	ORDER BY 1, 2, 3
	ON CONFLICT (tenant_id, bucket_start, bin) DO UPDATE SET decisions = a.decisions + EXCLUDED.decisions
	RETURNING 1
)
SELECT (SELECT count(*) FROM claimed)::int`

// DrainDecisionFeed folds at most batch decisions in one short transaction.
// When the batch was not full (the feed is drained), it records the
// transaction start as drained_through: every decision committed before it
// was visible to the claim (apart from rows a concurrent drain had locked,
// which that drain folds). It returns the decisions folded.
func (s DashboardStore) DrainDecisionFeed(ctx context.Context, batch int) (int, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var n int
	if err := tx.QueryRow(ctx, DashboardDrainSQL, batch).Scan(&n); err != nil {
		return 0, err
	}
	if n < batch {
		if _, err := tx.Exec(ctx, `UPDATE core.dashboard_rollup_state
			SET drained_through = greatest(coalesce(drained_through, '-infinity'::timestamptz), now()), updated_at = now()
			WHERE singleton`); err != nil {
			return 0, err
		}
	}
	return n, tx.Commit(ctx)
}

// DashboardPruneSQL lists the retention statements, each bounded by $2 rows
// through its bucket_start index.
var DashboardPruneSQL = []string{
	`DELETE FROM core.dashboard_decision_minutes WHERE ctid = ANY(ARRAY(
		SELECT ctid FROM core.dashboard_decision_minutes WHERE bucket_start < $1 LIMIT $2))`,
	`DELETE FROM core.dashboard_rule_hit_minutes WHERE ctid = ANY(ARRAY(
		SELECT ctid FROM core.dashboard_rule_hit_minutes WHERE bucket_start < $1 LIMIT $2))`,
	`DELETE FROM core.dashboard_anomaly_minutes WHERE ctid = ANY(ARRAY(
		SELECT ctid FROM core.dashboard_anomaly_minutes WHERE bucket_start < $1 LIMIT $2))`,
}

// PruneMinutes deletes at most batch rows of each per-minute table whose
// minute starts before cutoff (each its own autocommit statement). It returns
// the rows deleted and whether any table still had a full batch.
func (s DashboardStore) PruneMinutes(ctx context.Context, cutoff time.Time, batch int) (int64, bool, error) {
	var total int64
	more := false
	for _, stmt := range DashboardPruneSQL {
		tag, err := s.db.Exec(ctx, stmt, cutoff, batch)
		if err != nil {
			return total, more, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() >= int64(batch) {
			more = true
		}
	}
	return total, more, nil
}

// Read statements of the decision activity. $1 tenant, $2 window start,
// $3 window end; each is a primary-key range scan on (tenant_id,
// bucket_start), at most 1,440 minutes per window.
const (
	DashboardBucketsSQL = `SELECT date_bin(make_interval(secs => $4), bucket_start, TIMESTAMPTZ '1970-01-01 00:00:00+00'), outcome, sum(decisions)::bigint
	FROM core.dashboard_decision_minutes
	WHERE tenant_id = $1 AND bucket_start >= $2 AND bucket_start < $3
	GROUP BY 1, 2`
	DashboardAnomalySQL = `SELECT bin, sum(decisions)::bigint
	FROM core.dashboard_anomaly_minutes
	WHERE tenant_id = $1 AND bucket_start >= $2 AND bucket_start < $3
	GROUP BY bin`
	// Hits are summed per rule (hash aggregate over the window's minutes);
	// for the top rules only, the name is read from the rule's latest minute
	// in the window (a backward primary-key scan from the window end, which
	// stops at the rule's most recent hit).
	DashboardTopRulesSQL = `SELECT t.scenario_id::text, coalesce(s.name, ''), t.rule_key, n.rule_name, t.hits
	FROM (
		SELECT scenario_id, rule_key, sum(hits)::bigint AS hits
		FROM core.dashboard_rule_hit_minutes
		WHERE tenant_id = $1 AND bucket_start >= $2 AND bucket_start < $3
		GROUP BY scenario_id, rule_key
		ORDER BY hits DESC, scenario_id, rule_key
		LIMIT $4) t
	CROSS JOIN LATERAL (
		SELECT x.rule_name FROM core.dashboard_rule_hit_minutes x
		WHERE x.tenant_id = $1 AND x.bucket_start >= $2 AND x.bucket_start < $3 AND x.scenario_id = t.scenario_id AND x.rule_key = t.rule_key
		ORDER BY x.bucket_start DESC LIMIT 1) n
	LEFT JOIN core.scenarios s ON s.id = t.scenario_id AND s.tenant_id = $1
	ORDER BY t.hits DESC, t.scenario_id, t.rule_key`
	// One backward probe of decisions_tenant_created_idx.
	DashboardLastDecisionSQL = `SELECT created_at FROM core.decisions WHERE tenant_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`
	DashboardStateSQL        = `SELECT coverage_from, drained_through FROM core.dashboard_rollup_state WHERE singleton`
)

// ErrDashboardRollupMissing is returned when the rollup state row is absent.
var ErrDashboardRollupMissing = errors.New("dashboard rollup state is missing")

// DecisionActivity reads one window in a read-only repeatable-read
// transaction (one snapshot for every section), as one batch, with a
// statement timeout as a hard cap.
func (s DashboardStore) DecisionActivity(ctx context.Context, tenantID string, start, end time.Time, bucket time.Duration, topRules int) (dashboard.Snapshot, error) {
	out := dashboard.Snapshot{Buckets: map[time.Time]map[string]int64{}}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
		return out, err
	}
	batch := &pgx.Batch{}
	batch.Queue(DashboardStateSQL)
	batch.Queue(DashboardLastDecisionSQL, tenantID)
	batch.Queue(DashboardBucketsSQL, tenantID, start, end, bucket.Seconds())
	batch.Queue(DashboardAnomalySQL, tenantID, start, end)
	batch.Queue(DashboardTopRulesSQL, tenantID, start, end, topRules)
	results := tx.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }()

	var drained *time.Time
	if err := results.QueryRow().Scan(&out.CoverageFrom, &drained); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrDashboardRollupMissing
		}
		return out, err
	}
	out.DrainedThrough = utcPtr(drained)
	var last time.Time
	switch err := results.QueryRow().Scan(&last); {
	case err == nil:
		last = last.UTC()
		out.LastDecisionAt = &last
	case !errors.Is(err, pgx.ErrNoRows):
		return out, err
	}
	rows, err := results.Query()
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var at time.Time
		var outcome string
		var n int64
		if err := rows.Scan(&at, &outcome, &n); err != nil {
			rows.Close()
			return out, err
		}
		at = at.UTC()
		if out.Buckets[at] == nil {
			out.Buckets[at] = map[string]int64{}
		}
		out.Buckets[at][outcome] += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = results.Query()
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var bin int16
		var n int64
		if err := rows.Scan(&bin, &n); err != nil {
			rows.Close()
			return out, err
		}
		if bin >= 0 && int(bin) < dashboard.AnomalyBinCount {
			out.AnomalyBins[bin] += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = results.Query()
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r dashboard.RuleHits
		if err := rows.Scan(&r.ScenarioID, &r.ScenarioName, &r.RuleKey, &r.RuleName, &r.Hits); err != nil {
			rows.Close()
			return out, err
		}
		out.TopRules = append(out.TopRules, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := results.Close(); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
