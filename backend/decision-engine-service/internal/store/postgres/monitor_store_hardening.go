package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// This file holds the monitor store's late-data, read-model and replay-job
// methods (migration 000044; README "Monitors").

// --- reads -------------------------------------------------------------------

// MonitorOpenSignalCountsSQL counts open signals per monitor and kind for a
// page of monitors (pinned plan: the partial unique index
// monitor_signals_open_key, which holds only open signals).
const MonitorOpenSignalCountsSQL = `SELECT monitor_id::text, kind, count(*)::int FROM core.monitor_signals
	WHERE tenant_id = $1 AND monitor_id = ANY($2::uuid[]) AND state = 'open'
	GROUP BY monitor_id, kind`

// MonitorOpenSignalSummarySQL counts a tenant's open signals per kind,
// each kind reading at most $2 entries of the partial index
// monitor_signals_open_kind_idx (pinned plan: two bounded index-only scans,
// migration 000048).
const MonitorOpenSignalSummarySQL = `SELECT
	(SELECT count(*) FROM (SELECT 1 FROM core.monitor_signals WHERE tenant_id = $1 AND kind = 'detection' AND state = 'open' LIMIT $2) d)::int,
	(SELECT count(*) FROM (SELECT 1 FROM core.monitor_signals WHERE tenant_id = $1 AND kind = 'operational' AND state = 'open' LIMIT $2) o)::int`

// OpenSignalSummary implements ports.MonitorStore.
func (r MonitorStore) OpenSignalSummary(ctx context.Context, tenantID string, cap int) (ports.MonitorOpenSummary, error) {
	out := ports.MonitorOpenSummary{Cap: cap}
	if err := r.db.QueryRow(ctx, MonitorOpenSignalSummarySQL, tenantID, cap+1).Scan(&out.OpenDetection, &out.OpenOperational); err != nil {
		return out, err
	}
	if out.OpenDetection > cap {
		out.OpenDetection, out.Capped = cap, true
	}
	if out.OpenOperational > cap {
		out.OpenOperational, out.Capped = cap, true
	}
	return out, nil
}

func (r MonitorStore) OpenSignalCounts(ctx context.Context, tenantID string, monitorIDs []string) (map[string]ports.MonitorOpenCounts, error) {
	out := make(map[string]ports.MonitorOpenCounts, len(monitorIDs))
	if len(monitorIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(ctx, MonitorOpenSignalCountsSQL, tenantID, monitorIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind string
		var n int
		if err := rows.Scan(&id, &kind, &n); err != nil {
			return nil, err
		}
		c := out[id]
		if kind == monitor.SignalKindOperational {
			c.Operational += n
		} else {
			c.Detection += n
		}
		out[id] = c
	}
	return out, rows.Err()
}

// MonitorSignalObservationsAsOfSQL reads a signal's observations whose
// window ended by as_of, newest first, as known at as_of: a revision after
// as_of shows the original values with no revised_at or original_* (pinned
// plan:
// monitor_signal_observations_signal_idx).
const MonitorSignalObservationsAsOfSQL = `SELECT group_key, window_start, window_end, signal_id::text,
		CASE WHEN revised_at > $3 THEN original_breached ELSE breached END,
		CASE WHEN revised_at > $3 THEN original_observed ELSE observed END,
		CASE WHEN revised_at > $3 THEN original_expected ELSE expected END,
		CASE WHEN revised_at > $3 THEN original_statistic ELSE statistic END,
		CASE WHEN revised_at > $3 THEN original_threshold ELSE threshold END,
		baseline_points, recorded_at, CASE WHEN revised_at > $3 THEN NULL ELSE revised_at END,
		CASE WHEN revised_at > $3 THEN NULL ELSE original_breached END,
		CASE WHEN revised_at > $3 THEN NULL ELSE original_observed END,
		CASE WHEN revised_at > $3 THEN NULL ELSE original_expected END,
		CASE WHEN revised_at > $3 THEN NULL ELSE original_statistic END,
		CASE WHEN revised_at > $3 THEN NULL ELSE original_threshold END
	FROM core.monitor_signal_observations
	WHERE tenant_id = $1 AND signal_id = $2 AND window_end <= $3 AND (revised_at IS NULL OR revised_at <= $3 OR original_breached IS NOT NULL)
	ORDER BY window_start DESC LIMIT $4`

// MonitorSignalBreachesAsOfSQL aggregates a signal's breached observations
// up to as_of, as they were known then (same index; bounded by the signal's
// lifetime within the observation retention).
const MonitorSignalBreachesAsOfSQL = `SELECT count(*)::int, max(v.observed), max(v.window_end)
	FROM core.monitor_signal_observations o
	CROSS JOIN LATERAL (SELECT CASE WHEN o.revised_at > $3 THEN o.original_breached ELSE o.breached END AS breached,
		CASE WHEN o.revised_at > $3 THEN o.original_observed ELSE o.observed END AS observed, o.window_end) v
	WHERE o.tenant_id = $1 AND o.signal_id = $2 AND o.window_end <= $3 AND v.breached`

// SignalAsOf reconstructs a signal as of a time. A signal resolved by then is
// returned as stored (a resolved signal no longer changes). Otherwise it is
// reported open, with the latest observation up to asOf as its current
// values and the breached observations up to asOf as its breach count and
// peak. A signal opened after asOf is not found.
func (r MonitorStore) SignalAsOf(ctx context.Context, tenantID, signalID string, asOf time.Time, limit int) (ports.MonitorSignalAsOf, error) {
	var out ports.MonitorSignalAsOf
	s, err := r.GetSignal(ctx, tenantID, signalID)
	if err != nil {
		return out, err
	}
	if s.OpenedAt.After(asOf) {
		return out, monitor.NotFound("signal not found")
	}
	rows, err := r.db.Query(ctx, MonitorSignalObservationsAsOfSQL, tenantID, signalID, asOf, limit+1)
	if err != nil {
		return out, err
	}
	obs, err := scanObservations(rows)
	if err != nil {
		return out, err
	}
	if len(obs) > limit {
		obs, out.ObservationsTruncated = obs[:limit], true
	}
	out.Observations = obs
	if s.ResolvedAt == nil || s.ResolvedAt.After(asOf) {
		s.State, s.ResolvedAt, s.Resolution = monitor.SignalStateOpen, nil, ""
		var breached int
		var peak *float64
		var lastBreach *time.Time
		if err := r.db.QueryRow(ctx, MonitorSignalBreachesAsOfSQL, tenantID, signalID, asOf).Scan(&breached, &peak, &lastBreach); err != nil {
			return out, err
		}
		if s.Kind != monitor.SignalKindOperational {
			s.WindowsBreached, s.PeakObserved, s.LastBreachWindowEnd = breached, peak, lastBreach
		}
		if len(obs) > 0 {
			latest := obs[0]
			end := latest.WindowEnd
			s.LastWindowEnd, s.Observed, s.Expected, s.Statistic, s.Threshold = &end, latest.Observed, latest.Expected, latest.Statistic, latest.Threshold
			normal := 0
			for _, o := range obs {
				if o.Breached {
					break
				}
				normal++
			}
			s.NormalStreak = normal
		}
		if s.UpdatedAt.After(asOf) {
			s.UpdatedAt = asOf
		}
	}
	out.Signal = s
	return out, nil
}

// scanObservations scans observation rows (monitorObservationColumns order).
func scanObservations(rows pgx.Rows) ([]monitor.Observation, error) {
	defer rows.Close()
	var out []monitor.Observation
	for rows.Next() {
		var o monitor.Observation
		if err := rows.Scan(&o.GroupKey, &o.WindowStart, &o.WindowEnd, &o.SignalID, &o.Breached, &o.Observed, &o.Expected, &o.Statistic,
			&o.Threshold, &o.BaselinePoints, &o.RecordedAt, &o.RevisedAt, &o.OriginalBreached, &o.OriginalObserved, &o.OriginalExpected,
			&o.OriginalStatistic, &o.OriginalThreshold); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// monitorObservationColumns is the observation projection scanObservations
// reads.
const monitorObservationColumns = `group_key, window_start, window_end, signal_id::text, breached, observed, expected, statistic, threshold,
	baseline_points, recorded_at, revised_at, original_breached, original_observed, original_expected, original_statistic,
	original_threshold`

// --- late data -----------------------------------------------------------------

func (r MonitorStore) Evaluation(ctx context.Context, tenantID, monitorID string, windowEnd time.Time) (monitor.Evaluation, bool, error) {
	e, err := scanMonitorEvaluation(r.db.QueryRow(ctx, `SELECT e.monitor_id::text, e.window_start, e.window_end, e.spec_version, e.outcome,
			e.groups_evaluated, e.groups_breached, e.groups_truncated, e.signals_opened, e.signals_updated, e.signals_resolved, e.duration_ms,
			e.evaluated_at, r.reason, r.revisions, r.groups_evaluated, r.groups_breached, r.groups_changed, r.signals_opened, r.signals_updated,
			r.signals_resolved, r.revised_at
		FROM core.monitor_evaluations e
		LEFT JOIN core.monitor_evaluation_revisions r ON r.tenant_id = e.tenant_id AND r.monitor_id = e.monitor_id AND r.window_end = e.window_end
		WHERE e.tenant_id = $1 AND e.monitor_id = $2 AND e.window_end = $3`, tenantID, monitorID, windowEnd))
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, nil
	}
	return e, err == nil, err
}

// WindowObservations returns a window's observations by group (primary-key
// prefix probe).
func (r MonitorStore) WindowObservations(ctx context.Context, tenantID, monitorID string, windowStart time.Time) (map[string]monitor.Observation, error) {
	rows, err := r.db.Query(ctx, `SELECT `+monitorObservationColumns+`
		FROM core.monitor_signal_observations WHERE tenant_id = $1 AND monitor_id = $2 AND window_start = $3`, tenantID, monitorID, windowStart)
	if err != nil {
		return nil, err
	}
	obs, err := scanObservations(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]monitor.Observation, len(obs))
	for _, o := range obs {
		out[o.GroupKey] = o
	}
	return out, nil
}

// EvaluatedWindowEnds lists evaluated windows in (from, to] (primary-key
// range).
func (r MonitorStore) EvaluatedWindowEnds(ctx context.Context, tenantID, monitorID string, from, to time.Time) ([]time.Time, error) {
	rows, err := r.db.Query(ctx, `SELECT window_end FROM core.monitor_evaluations
		WHERE tenant_id = $1 AND monitor_id = $2 AND window_end > $3 AND window_end <= $4 AND outcome = 'evaluated'
		ORDER BY window_end`, tenantID, monitorID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var t time.Time
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MonitorDecisionChangesSQL summarises the late-decision change log after a
// sequence (primary-key range).
const MonitorDecisionChangesSQL = `SELECT COALESCE(max(seq), 0), min(bucket_from) FROM core.monitor_decision_count_changes
	WHERE tenant_id = $1 AND seq > $2`

func (r MonitorStore) DecisionChanges(ctx context.Context, tenantID string, afterSeq int64) (ports.MonitorDecisionChanges, error) {
	var out ports.MonitorDecisionChanges
	err := r.db.QueryRow(ctx, MonitorDecisionChangesSQL, tenantID, afterSeq).Scan(&out.MaxSeq, &out.BucketFrom)
	return out, err
}

const updateMonitorSignalSQL = `UPDATE core.monitor_signals SET state = $3, last_window_end = $4, last_breach_window_end = $5, windows_breached = $6,
		normal_streak = $7, observed = $8, expected = $9, statistic = $10, threshold = $11, peak_observed = $12, detail = $13,
		delivery_sequence = $14, last_update_delivered_at = $15, updated_at = $16, resolved_at = $17, resolution = $18
	WHERE tenant_id = $1 AND id = $2 AND state = 'open'`

func updateSignalArgs(s monitor.Signal) []any {
	return []any{s.TenantID, s.ID, s.State, s.LastWindowEnd, s.LastBreachWindowEnd, s.WindowsBreached, s.NormalStreak, s.Observed, s.Expected,
		s.Statistic, s.Threshold, s.PeakObserved, jsonObject(s.Detail), s.DeliverySequence, s.LastUpdateDeliveredAt, s.UpdatedAt,
		s.ResolvedAt, s.Resolution}
}

// CommitRevision applies one late-data revision atomically. Lock order as
// CommitWindow: the state row first (fenced by lease token, spec version and
// enabled; the watermark is not checked because it does not move), then
// signals by id. Observations are upserted; the revision row counts repeated
// revisions of the same window.
func (r MonitorStore) CommitRevision(ctx context.Context, c ports.MonitorRevisionCommit) error {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var token string
	var specVersion int64
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(lease_token::text, ''), spec_version, enabled FROM core.monitor_states
		WHERE tenant_id = $1 AND monitor_id = $2 FOR UPDATE`, c.TenantID, c.MonitorID).Scan(&token, &specVersion, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrMonitorLeaseLost
	}
	if err != nil {
		return err
	}
	if token != c.LeaseToken || specVersion != c.SpecVersion || !enabled {
		return ErrMonitorLeaseLost
	}
	batch := &pgx.Batch{}
	if v := c.Revision; v != nil {
		batch.Queue(`INSERT INTO core.monitor_evaluation_revisions (tenant_id, monitor_id, window_end, reason, revisions, groups_evaluated,
				groups_breached, groups_changed, signals_opened, signals_updated, signals_resolved, revised_at)
			VALUES ($1, $2, $3, $4, 1, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (tenant_id, monitor_id, window_end) DO UPDATE SET reason = EXCLUDED.reason,
				revisions = core.monitor_evaluation_revisions.revisions + 1, groups_evaluated = EXCLUDED.groups_evaluated,
				groups_breached = EXCLUDED.groups_breached, groups_changed = core.monitor_evaluation_revisions.groups_changed + EXCLUDED.groups_changed,
				signals_opened = core.monitor_evaluation_revisions.signals_opened + EXCLUDED.signals_opened,
				signals_updated = core.monitor_evaluation_revisions.signals_updated + EXCLUDED.signals_updated,
				signals_resolved = core.monitor_evaluation_revisions.signals_resolved + EXCLUDED.signals_resolved,
				revised_at = EXCLUDED.revised_at`,
			c.TenantID, c.MonitorID, c.WindowEnd, v.Reason, v.GroupsEvaluated, v.GroupsBreached, v.GroupsChanged, v.SignalsOpened,
			v.SignalsUpdated, v.SignalsResolved, v.RevisedAt)
	}
	for _, s := range sortSignals(c.InsertSignals) {
		batch.Queue(insertMonitorSignalSQL, signalArgs(s)...)
	}
	for _, s := range sortSignals(c.UpdateSignals) {
		batch.Queue(updateMonitorSignalSQL, updateSignalArgs(s)...)
	}
	for _, o := range c.Observations {
		// A new row (no observation was recorded for the group) has no
		// original values; an existing row keeps the values first evaluated.
		batch.Queue(`INSERT INTO core.monitor_signal_observations AS x (tenant_id, monitor_id, group_key, window_start, window_end, signal_id,
				breached, observed, expected, statistic, threshold, baseline_points, recorded_at, revised_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13)
			ON CONFLICT (tenant_id, monitor_id, window_start, group_key) DO UPDATE SET
				original_breached = CASE WHEN x.revised_at IS NULL THEN x.breached ELSE x.original_breached END,
				original_observed = CASE WHEN x.revised_at IS NULL THEN x.observed ELSE x.original_observed END,
				original_expected = CASE WHEN x.revised_at IS NULL THEN x.expected ELSE x.original_expected END,
				original_statistic = CASE WHEN x.revised_at IS NULL THEN x.statistic ELSE x.original_statistic END,
				original_threshold = CASE WHEN x.revised_at IS NULL THEN x.threshold ELSE x.original_threshold END,
				window_end = EXCLUDED.window_end, signal_id = EXCLUDED.signal_id, breached = EXCLUDED.breached, observed = EXCLUDED.observed,
				expected = EXCLUDED.expected, statistic = EXCLUDED.statistic, threshold = EXCLUDED.threshold,
				baseline_points = EXCLUDED.baseline_points, revised_at = EXCLUDED.revised_at`,
			c.TenantID, c.MonitorID, o.GroupKey, o.WindowStart, o.WindowEnd, o.SignalID, o.Breached, o.Observed, o.Expected, o.Statistic,
			o.Threshold, o.BaselinePoints, o.RecordedAt)
	}
	for _, d := range c.Deliveries {
		batch.Queue(insertMonitorDeliverySQL, deliveryArgs(d)...)
	}
	batch.Queue(`UPDATE core.monitor_states SET rollup_changes_seen = $3, revise_from = $4, decision_change_seen = $5, lease_until = $6
		WHERE tenant_id = $1 AND monitor_id = $2`, c.TenantID, c.MonitorID, c.Pointer.RollupChangesSeen, c.Pointer.ReviseFrom,
		c.Pointer.DecisionChangeSeen, c.LeaseUntil)
	if err := execBatch(ctx, tx, batch); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func execBatch(ctx context.Context, tx pgx.Tx, batch *pgx.Batch) error {
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

// --- decision counts -----------------------------------------------------------

// MonitorDecisionCountFeedSQL drains a batch of the tenant's committed
// decisions from the feed (pinned plan: the feed primary key).
const MonitorDecisionCountFeedSQL = `DELETE FROM core.monitor_decision_count_feed f
	WHERE f.tenant_id = $1 AND f.decision_id IN (
		SELECT decision_id FROM core.monitor_decision_count_feed WHERE tenant_id = $1 ORDER BY decision_id LIMIT $2)
	RETURNING f.created_at, f.scenario_id::text, f.outcome`

type decisionCountKey struct {
	bucket   time.Time
	scenario string
	outcome  string
}

// AggregateDecisionCounts folds the next batch of a tenant's decisions into
// the 15-minute counts, in one short transaction holding the tenant's cursor
// row (SKIP LOCKED: a concurrent aggregator skips the tenant).
//
// Decisions created before the cursor's feed_from are read once from
// core.decisions with the created_at keyset (decisions_tenant_created_idx),
// bounded by upper = now - lag. Decisions created at or after feed_from are
// copied into core.monitor_decision_count_feed by the capture trigger in
// their own transaction, so they become visible exactly when they commit; the
// aggregator deletes and folds them, so each is counted once however late it
// commits. A decision folded into a bucket before complete_through (a bucket
// monitors may already have evaluated) is recorded in
// monitor_decision_count_changes for monitors to revise.
//
// complete_through advances to upper once the keyset has passed feed_from
// and the feed is drained; it returns the decisions folded and whether the
// tenant is caught up.
func (r MonitorStore) AggregateDecisionCounts(ctx context.Context, tenantID string, upper time.Time, batchSize int, now time.Time) (int, bool, error) {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var posAt, completeThrough, feedFrom time.Time
	var posID string
	var changeSeq int64
	err = tx.QueryRow(ctx, `SELECT position_created_at, position_id::text, complete_through, feed_from, change_seq
		FROM core.monitor_decision_count_cursors WHERE tenant_id = $1 FOR UPDATE SKIP LOCKED`, tenantID).
		Scan(&posAt, &posID, &completeThrough, &feedFrom, &changeSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	counts := map[decisionCountKey]int64{}
	n := 0
	backfillDone := !posAt.Before(feedFrom)
	keysetUpper := upper
	if feedFrom.Before(keysetUpper) {
		keysetUpper = feedFrom
	}
	backfillCaughtUp := true
	if !backfillDone && posAt.Before(keysetUpper) {
		rows, err := tx.Query(ctx, MonitorDecisionCountBatchSQL, tenantID, posAt, posID, keysetUpper, batchSize)
		if err != nil {
			return 0, false, err
		}
		read := 0
		for rows.Next() {
			var id, scenario, outcome string
			var at time.Time
			if err := rows.Scan(&id, &at, &scenario, &outcome); err != nil {
				rows.Close()
				return 0, false, err
			}
			counts[decisionCountKey{at.UTC().Truncate(15 * time.Minute), scenario, outcome}]++
			posAt, posID = at, id
			read++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, false, err
		}
		n += read
		if read < batchSize {
			// Everything before keysetUpper is read: the keyset position
			// moves to it (with the nil id, so a later read starts there).
			posAt, posID = keysetUpper, "00000000-0000-0000-0000-000000000000"
		} else {
			backfillCaughtUp = false
		}
		backfillDone = !posAt.Before(feedFrom)
	}
	feedDrained := true
	var lateFrom, lateTo time.Time
	late := 0
	if remaining := batchSize - n; remaining > 0 {
		rows, err := tx.Query(ctx, MonitorDecisionCountFeedSQL, tenantID, remaining)
		if err != nil {
			return 0, false, err
		}
		read := 0
		for rows.Next() {
			var scenario, outcome string
			var at time.Time
			if err := rows.Scan(&at, &scenario, &outcome); err != nil {
				rows.Close()
				return 0, false, err
			}
			bucket := at.UTC().Truncate(15 * time.Minute)
			counts[decisionCountKey{bucket, scenario, outcome}]++
			if at.Before(completeThrough) {
				if late == 0 || bucket.Before(lateFrom) {
					lateFrom = bucket
				}
				if end := bucket.Add(15 * time.Minute); late == 0 || end.After(lateTo) {
					lateTo = end
				}
				late++
			}
			read++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, false, err
		}
		n += read
		feedDrained = read < remaining
	} else {
		feedDrained = false
	}
	newComplete := completeThrough
	switch {
	case backfillDone && feedDrained:
		if upper.After(newComplete) {
			newComplete = upper
		}
	case !backfillDone && posAt.After(newComplete):
		newComplete = posAt
	}
	batch := &pgx.Batch{}
	for _, k := range sortedDecisionCountKeys(counts) {
		batch.Queue(`INSERT INTO core.monitor_decision_counts (tenant_id, bucket_start, scenario_id, outcome, decisions)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (tenant_id, bucket_start, scenario_id, outcome)
			DO UPDATE SET decisions = core.monitor_decision_counts.decisions + EXCLUDED.decisions`, tenantID, k.bucket, k.scenario, k.outcome, counts[k])
	}
	if late > 0 {
		changeSeq++
		batch.Queue(`INSERT INTO core.monitor_decision_count_changes (tenant_id, seq, bucket_from, bucket_to, decisions, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, tenantID, changeSeq, lateFrom, lateTo, late, now)
		// Make the tenant's decision-count monitors due so they consume
		// the change promptly. Lock order cursor -> states; the engine never
		// locks the cursor, and authoring only reads it.
		batch.Queue(`UPDATE core.monitor_states s SET next_due_at = $2
			FROM core.monitors m
			WHERE s.tenant_id = $1 AND m.tenant_id = s.tenant_id AND m.id = s.monitor_id AND m.source_type = 'decision_counts'
			  AND s.enabled AND s.next_due_at > $2`, tenantID, now)
	}
	batch.Queue(`UPDATE core.monitor_decision_count_cursors SET position_created_at = $2, position_id = $3, complete_through = $4, updated_at = $5,
			change_seq = $6
		WHERE tenant_id = $1`, tenantID, posAt, posID, newComplete, now, changeSeq)
	if err := execBatch(ctx, tx, batch); err != nil {
		return 0, false, err
	}
	return n, backfillCaughtUp && backfillDone && feedDrained, tx.Commit(ctx)
}

func sortedDecisionCountKeys(counts map[decisionCountKey]int64) []decisionCountKey {
	keys := make([]decisionCountKey, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sortDecisionCountKeys(keys)
	return keys
}

func sortDecisionCountKeys(keys []decisionCountKey) {
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if !a.bucket.Equal(b.bucket) {
			return a.bucket.Before(b.bucket)
		}
		if a.scenario != b.scenario {
			return a.scenario < b.scenario
		}
		return a.outcome < b.outcome
	})
}

// --- replay jobs -----------------------------------------------------------------

const monitorReplayJobColumns = `tenant_id::text, id::text, kind, monitor_id::text, monitor_version, proposed_spec, status, requested_by,
	idempotency_key, request_hash, spec, range_from, range_to, first_window_end, last_window_end, windows_total, windows_done, events_total,
	checkpoint, result, error_code, error_message, cancel_requested, COALESCE(lease_token::text, ''), lease_until, attempts, created_at,
	started_at, updated_at, finished_at, expires_at`

func scanReplayJob(row pgx.Row) (monitor.ReplayJob, error) {
	var j monitor.ReplayJob
	var spec, checkpoint, result []byte
	if err := row.Scan(&j.TenantID, &j.ID, &j.Kind, &j.MonitorID, &j.MonitorVersion, &j.ProposedSpec, &j.Status, &j.RequestedBy,
		&j.IdempotencyKey, &j.RequestHash, &spec, &j.From, &j.To, &j.FirstWindowEnd, &j.LastWindowEnd, &j.WindowsTotal, &j.WindowsDone,
		&j.EventsTotal, &checkpoint, &result, &j.ErrorCode, &j.ErrorMessage, &j.CancelRequested, &j.LeaseToken, &j.LeaseUntil, &j.Attempts,
		&j.CreatedAt, &j.StartedAt, &j.UpdatedAt, &j.FinishedAt, &j.ExpiresAt); err != nil {
		return j, err
	}
	if err := json.Unmarshal(spec, &j.Spec); err != nil {
		return j, fmt.Errorf("decode replay spec: %w", err)
	}
	if len(checkpoint) > 0 {
		j.Checkpoint = checkpoint
	}
	if len(result) > 0 {
		j.Result = &monitor.ReplaySummary{}
		if err := json.Unmarshal(result, j.Result); err != nil {
			return j, fmt.Errorf("decode replay result: %w", err)
		}
	}
	return j, nil
}

// LockReplayTenant serialises replay submission per tenant (idempotency
// check and active-job limit).
func (t monitorStoreTx) LockReplayTenant(ctx context.Context, tenantID string) error {
	_, err := t.q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('core.monitor_replay_jobs:' || $1::text, 0))`, tenantID)
	return err
}

func (t monitorStoreTx) ReplayJobByKey(ctx context.Context, tenantID, requestedBy, key string) (*monitor.ReplayJob, error) {
	j, err := scanReplayJob(t.q.QueryRow(ctx, `SELECT `+monitorReplayJobColumns+` FROM core.monitor_replay_jobs
		WHERE tenant_id = $1 AND requested_by = $2 AND idempotency_key = $3`, tenantID, requestedBy, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// CountActiveReplays counts queued and running jobs (partial index
// monitor_replay_jobs_active_idx).
func (t monitorStoreTx) CountActiveReplays(ctx context.Context, tenantID string) (int, error) {
	var n int
	err := t.q.QueryRow(ctx, `SELECT count(*)::int FROM core.monitor_replay_jobs WHERE tenant_id = $1 AND status IN ('queued', 'running')`,
		tenantID).Scan(&n)
	return n, err
}

func (t monitorStoreTx) InsertReplayJob(ctx context.Context, j monitor.ReplayJob) error {
	spec, err := json.Marshal(j.Spec)
	if err != nil {
		return err
	}
	_, err = t.q.Exec(ctx, `INSERT INTO core.monitor_replay_jobs (tenant_id, id, kind, monitor_id, monitor_version, proposed_spec, status,
			requested_by, idempotency_key, request_hash, spec, range_from, range_to, first_window_end, last_window_end, windows_total,
			created_at, updated_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17, $18)`,
		j.TenantID, j.ID, j.Kind, j.MonitorID, j.MonitorVersion, j.ProposedSpec, j.Status, j.RequestedBy, j.IdempotencyKey, j.RequestHash,
		spec, j.From, j.To, j.FirstWindowEnd, j.LastWindowEnd, j.WindowsTotal, j.CreatedAt, j.ExpiresAt)
	return err
}

func (r MonitorStore) GetReplayJob(ctx context.Context, tenantID, jobID string) (monitor.ReplayJob, error) {
	j, err := scanReplayJob(r.db.QueryRow(ctx, `SELECT `+monitorReplayJobColumns+` FROM core.monitor_replay_jobs WHERE tenant_id = $1 AND id = $2`,
		tenantID, jobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return j, monitor.NotFound("replay job not found")
	}
	return j, err
}

// ListReplayJobs lists a tenant's jobs newest first (monitor_replay_jobs_list_idx;
// the optional monitor filter is applied to that range: jobs are kept only
// until they expire).
func (r MonitorStore) ListReplayJobs(ctx context.Context, tenantID, monitorID string, page ports.MonitorPage) ([]monitor.ReplayJob, string, error) {
	limit := monitorPageLimit(page)
	cur, err := decodeMonitorCursor(page.After, 2)
	if err != nil {
		return nil, "", err
	}
	before, beforeID := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), "ffffffff-ffff-ffff-ffff-ffffffffffff"
	if cur != nil {
		t, err := time.Parse(time.RFC3339Nano, cur[0])
		if err != nil {
			return nil, "", monitor.Invalid("cursor is malformed")
		}
		if _, err := uuid.Parse(cur[1]); err != nil {
			return nil, "", monitor.Invalid("cursor is malformed")
		}
		before, beforeID = t, cur[1]
	}
	rows, err := r.db.Query(ctx, `SELECT `+monitorReplayJobColumns+` FROM core.monitor_replay_jobs
		WHERE tenant_id = $1 AND ($2 = '' OR monitor_id::text = $2) AND (created_at, id) < ($3, $4::uuid)
		ORDER BY created_at DESC, id DESC LIMIT $5`, tenantID, monitorID, before, beforeID, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []monitor.ReplayJob
	for rows.Next() {
		j, err := scanReplayJob(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = encodeMonitorCursor(last.CreatedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return out, next, nil
}

// ListReplayWindows pages a job's windows in window order (primary key).
func (r MonitorStore) ListReplayWindows(ctx context.Context, tenantID, jobID string, page ports.MonitorPage) ([]monitor.ReplayWindow, string, error) {
	limit := monitorPageLimit(page)
	cur, err := decodeMonitorCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	after := time.Time{}
	if cur != nil {
		if after, err = time.Parse(time.RFC3339Nano, cur[0]); err != nil {
			return nil, "", monitor.Invalid("cursor is malformed")
		}
	}
	rows, err := r.db.Query(ctx, `SELECT window_start, window_end, outcome, groups_evaluated, groups_breached, groups_truncated
		FROM core.monitor_replay_windows WHERE tenant_id = $1 AND job_id = $2 AND window_end > $3
		ORDER BY window_end LIMIT $4`, tenantID, jobID, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []monitor.ReplayWindow{}
	for rows.Next() {
		var w monitor.ReplayWindow
		if err := rows.Scan(&w.WindowStart, &w.WindowEnd, &w.Outcome, &w.GroupsEvaluated, &w.GroupsBreached, &w.GroupsTruncated); err != nil {
			return nil, "", err
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeMonitorCursor(out[len(out)-1].WindowEnd.UTC().Format(time.RFC3339Nano))
	}
	return out, next, nil
}

// ListReplayEvents pages a job's events in order (primary key).
func (r MonitorStore) ListReplayEvents(ctx context.Context, tenantID, jobID string, page ports.MonitorPage) ([]monitor.ReplayEvent, string, error) {
	limit := monitorPageLimit(page)
	cur, err := decodeMonitorCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	after := 0
	if cur != nil {
		if after, err = strconv.Atoi(cur[0]); err != nil || after < 0 {
			return nil, "", monitor.Invalid("cursor is malformed")
		}
	}
	rows, err := r.db.Query(ctx, `SELECT seq, window_start, window_end, group_key, action, case_delivery, observed, expected, statistic, threshold,
			summary
		FROM core.monitor_replay_events WHERE tenant_id = $1 AND job_id = $2 AND seq > $3 ORDER BY seq LIMIT $4`, tenantID, jobID, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []monitor.ReplayEvent{}
	for rows.Next() {
		var e monitor.ReplayEvent
		if err := rows.Scan(&e.Seq, &e.WindowStart, &e.WindowEnd, &e.GroupKey, &e.Action, &e.CaseDelivery, &e.Observed, &e.Expected,
			&e.Statistic, &e.Threshold, &e.Summary); err != nil {
			return nil, "", err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeMonitorCursor(strconv.Itoa(out[len(out)-1].Seq))
	}
	return out, next, nil
}

// CancelReplayJob cancels a queued job at once; a running job is asked to
// stop at its next checkpoint. Finished jobs are returned unchanged.
func (r MonitorStore) CancelReplayJob(ctx context.Context, tenantID, jobID string, at, expiresAt time.Time) (monitor.ReplayJob, error) {
	j, err := scanReplayJob(r.db.QueryRow(ctx, `UPDATE core.monitor_replay_jobs SET
			cancel_requested = true, updated_at = $3,
			status = CASE WHEN status = 'queued' THEN 'cancelled' ELSE status END,
			finished_at = CASE WHEN status = 'queued' THEN $3 ELSE finished_at END,
			expires_at = CASE WHEN status = 'queued' THEN $4 ELSE expires_at END
		WHERE tenant_id = $1 AND id = $2 AND status IN ('queued', 'running')
		RETURNING `+monitorReplayJobColumns, tenantID, jobID, at, expiresAt))
	if errors.Is(err, pgx.ErrNoRows) {
		return r.GetReplayJob(ctx, tenantID, jobID)
	}
	return j, err
}

// ClaimReplayJob leases a job for a run. Under the tenant's replay lock it
// admits at most maxRunningPerTenant running jobs per tenant; a job whose
// previous run still holds an unexpired lease waits for it, an expired one is
// taken over (resuming from its checkpoint).
func (r MonitorStore) ClaimReplayJob(ctx context.Context, tenantID, jobID string, now time.Time, lease time.Duration,
	maxRunningPerTenant int) (ports.MonitorReplayClaim, error) {
	var out ports.MonitorReplayClaim
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := (monitorStoreTx{q: tx}).LockReplayTenant(ctx, tenantID); err != nil {
		return out, err
	}
	j, err := scanReplayJob(tx.QueryRow(ctx, `SELECT `+monitorReplayJobColumns+` FROM core.monitor_replay_jobs
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, jobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return out, monitor.NotFound("replay job not found")
	}
	if err != nil {
		return out, err
	}
	out.Job = j
	if monitor.ReplayTerminal(j.Status) {
		return out, tx.Commit(ctx)
	}
	if j.Status == monitor.ReplayRunning && j.LeaseUntil != nil && j.LeaseUntil.After(now) {
		retry := *j.LeaseUntil
		out.RetryAt = &retry
		return out, tx.Commit(ctx)
	}
	var running int
	if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM core.monitor_replay_jobs
		WHERE tenant_id = $1 AND status = 'running' AND id <> $2 AND lease_until > $3`, tenantID, jobID, now).Scan(&running); err != nil {
		return out, err
	}
	if running >= maxRunningPerTenant {
		retry := now.Add(5 * time.Second)
		out.RetryAt = &retry
		return out, tx.Commit(ctx)
	}
	j, err = scanReplayJob(tx.QueryRow(ctx, `UPDATE core.monitor_replay_jobs SET status = 'running', lease_token = gen_random_uuid(),
			lease_until = $3, attempts = attempts + 1, started_at = COALESCE(started_at, $4), updated_at = $4
		WHERE tenant_id = $1 AND id = $2 RETURNING `+monitorReplayJobColumns, tenantID, jobID, now.Add(lease), now))
	if err != nil {
		return out, err
	}
	out.Job, out.Claimed = j, true
	return out, tx.Commit(ctx)
}

// CheckpointReplayJob persists windows, events and simulator state after a
// run of windows, fenced by the lease token, and optionally finishes the job.
func (r MonitorStore) CheckpointReplayJob(ctx context.Context, c ports.MonitorReplayCheckpoint) (bool, error) {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var token, status string
	var cancel bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(lease_token::text, ''), status, cancel_requested FROM core.monitor_replay_jobs
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, c.TenantID, c.JobID).Scan(&token, &status, &cancel)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrMonitorLeaseLost
	}
	if err != nil {
		return false, err
	}
	if token != c.LeaseToken || status != monitor.ReplayRunning {
		return false, ErrMonitorLeaseLost
	}
	batch := &pgx.Batch{}
	for _, w := range c.Windows {
		batch.Queue(`INSERT INTO core.monitor_replay_windows (tenant_id, job_id, window_end, window_start, outcome, groups_evaluated,
				groups_breached, groups_truncated)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING`,
			c.TenantID, c.JobID, w.WindowEnd, w.WindowStart, w.Outcome, w.GroupsEvaluated, w.GroupsBreached, w.GroupsTruncated)
	}
	for _, e := range c.Events {
		batch.Queue(`INSERT INTO core.monitor_replay_events (tenant_id, job_id, seq, window_start, window_end, group_key, action, case_delivery,
				observed, expected, statistic, threshold, summary)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) ON CONFLICT DO NOTHING`,
			c.TenantID, c.JobID, e.Seq, e.WindowStart, e.WindowEnd, e.GroupKey, e.Action, e.CaseDelivery, e.Observed, e.Expected, e.Statistic,
			e.Threshold, e.Summary)
	}
	var checkpoint any
	if len(c.Checkpoint) > 0 {
		checkpoint = c.Checkpoint
	}
	if c.Finish == "" {
		batch.Queue(`UPDATE core.monitor_replay_jobs SET windows_done = $3, events_total = $4, checkpoint = $5, lease_until = $6, updated_at = $7
			WHERE tenant_id = $1 AND id = $2`, c.TenantID, c.JobID, c.WindowsDone, c.EventsTotal, checkpoint, c.LeaseUntil, c.At)
	} else {
		var result any
		if c.Result != nil {
			b, err := json.Marshal(c.Result)
			if err != nil {
				return false, err
			}
			result = b
		}
		batch.Queue(`UPDATE core.monitor_replay_jobs SET windows_done = $3, events_total = $4, checkpoint = NULL, status = $5, result = $6,
				error_code = $7, error_message = left($8, 2000), finished_at = $9, updated_at = $9, expires_at = $10, lease_token = NULL,
				lease_until = NULL
			WHERE tenant_id = $1 AND id = $2`, c.TenantID, c.JobID, c.WindowsDone, c.EventsTotal, c.Finish, result, c.ErrorCode, c.ErrorMessage,
			c.At, c.ExpiresAt)
	}
	if err := execBatch(ctx, tx, batch); err != nil {
		return false, err
	}
	return cancel, tx.Commit(ctx)
}

// ReleaseReplayJob returns a running job to the queue after a failed attempt
// (its checkpoint is kept; River retries it).
func (r MonitorStore) ReleaseReplayJob(ctx context.Context, tenantID, jobID, leaseToken, lastError string, at time.Time) error {
	tag, err := r.db.Exec(ctx, `UPDATE core.monitor_replay_jobs SET status = 'queued', lease_token = NULL, lease_until = NULL,
			error_message = left($4, 2000), updated_at = $5
		WHERE tenant_id = $1 AND id = $2 AND lease_token = $3::uuid AND status = 'running'`, tenantID, jobID, leaseToken, lastError, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrMonitorLeaseLost
	}
	return nil
}

// MonitorRuntimeGaugesSQL reads the database-wide monitor gauges of
// GET /v1/admin/runtime-metrics in one round trip. Every count is bounded by
// $2 and read from an index: overdue monitors and the oldest due time from
// monitor_states_due_idx, pending deliveries from
// monitor_case_deliveries_due_idx, failed deliveries of the last day from
// monitor_case_deliveries_retention_idx, active replay jobs from
// monitor_replay_jobs_active_idx and the feed backlog from its primary key.
// Decision-count cursors hold one row per tenant using decision counts.
// Pinned by TestIntegrationMonitorQueryPlans.
const MonitorRuntimeGaugesSQL = `SELECT
	(SELECT count(*)::int FROM (SELECT 1 FROM core.monitor_states
		WHERE enabled AND next_due_at < now() - make_interval(secs => $1::float8) ORDER BY next_due_at LIMIT $2) x),
	COALESCE((SELECT GREATEST(0, EXTRACT(EPOCH FROM now() - min(next_due_at)))::float8 FROM core.monitor_states WHERE enabled), 0),
	(SELECT count(*)::int FROM (SELECT 1 FROM core.monitor_case_deliveries WHERE status = 'pending' LIMIT $2) x),
	COALESCE((SELECT GREATEST(0, EXTRACT(EPOCH FROM now() - min(available_at)))::float8 FROM core.monitor_case_deliveries WHERE status = 'pending'), 0),
	(SELECT count(*)::int FROM (SELECT 1 FROM core.monitor_case_deliveries
		WHERE status = 'failed' AND status <> 'pending' AND created_at > now() - interval '1 day' LIMIT $2) x),
	(SELECT count(*)::int FROM core.monitor_replay_jobs WHERE status IN ('queued', 'running') AND status = 'queued'),
	(SELECT count(*)::int FROM core.monitor_replay_jobs WHERE status IN ('queued', 'running') AND status = 'running'),
	(SELECT count(*)::int FROM (SELECT 1 FROM core.monitor_decision_count_feed ORDER BY tenant_id, decision_id LIMIT $2) x),
	COALESCE((SELECT GREATEST(0, EXTRACT(EPOCH FROM now() - min(complete_through)))::float8 FROM core.monitor_decision_count_cursors), 0)`

func (r MonitorStore) RuntimeGauges(ctx context.Context, overdueAfter time.Duration, limit int) (ports.MonitorRuntimeGauges, error) {
	var g ports.MonitorRuntimeGauges
	err := r.db.QueryRow(ctx, MonitorRuntimeGaugesSQL, overdueAfter.Seconds(), limit).Scan(&g.MonitorsOverdue, &g.OldestDueAgeSeconds,
		&g.DeliveriesPending, &g.OldestPendingAgeSeconds, &g.DeliveriesFailed24h, &g.ReplayJobsQueued, &g.ReplayJobsRunning,
		&g.DecisionFeedBacklog, &g.DecisionCountsMaxLagSecs)
	if err != nil {
		return g, err
	}
	g.PendingByClass, g.FailedByClass, err = r.deliveryClassGauges(ctx, limit)
	return g, err
}
