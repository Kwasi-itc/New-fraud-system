package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Case-delivery recovery (README "Monitors", "Case delivery"): supersession,
// re-drive and the case_delivery_failed self-resolution. Plans are pinned in
// documentation/monitor-query-plans.txt (TestIntegrationMonitorQueryPlans).

// monitorDeliveryAttention is the predicate of the partial index
// monitor_case_deliveries_attention_idx (migration 000054): a failed attempt
// and not delivered or superseded.
const monitorDeliveryAttention = `failure_class IS NOT NULL AND status <> 'delivered' AND superseded_at IS NULL`

// MonitorLockEarlierOutstandingSQL locks a signal's earlier rows that a
// delivered event supersedes: failed and not superseded, or pending and not
// leased. Sequence order (the unique key (tenant_id, signal_id, sequence)).
const MonitorLockEarlierOutstandingSQL = `SELECT id::text FROM core.monitor_case_deliveries
	WHERE tenant_id = $1 AND signal_id = $2 AND sequence < $3 AND superseded_at IS NULL
	  AND (status = 'failed' OR (status = 'pending' AND (lease_until IS NULL OR lease_until < $4)))
	ORDER BY sequence FOR UPDATE`

// MonitorSupersedeDeliveriesSQL marks locked rows superseded (status failed
// with superseded_at). An earlier failure's last_error is kept.
const MonitorSupersedeDeliveriesSQL = `UPDATE core.monitor_case_deliveries SET status = 'failed', superseded_at = $3, lease_until = NULL,
		last_error = CASE WHEN last_error = '' THEN left($4, 2000) ELSE last_error END
	WHERE tenant_id = $1 AND id = ANY($2::uuid[])`

func lockEarlierOutstanding(ctx context.Context, tx pgx.Tx, d monitor.Delivery, now time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, MonitorLockEarlierOutstandingSQL, d.TenantID, d.SignalID, d.Sequence, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// MonitorRedriveSignalCandidatesSQL lists a signal's deliveries that need
// attention: failed and not superseded, or pending in a failure back-off
// (not due yet and not leased; a row already due is left to the claim). At
// most $3, in sequence order.
const MonitorRedriveSignalCandidatesSQL = `SELECT id::text, signal_id::text FROM core.monitor_case_deliveries
	WHERE tenant_id = $1 AND signal_id = $2 AND ` + monitorDeliveryAttention + `
	  AND (status = 'failed' OR (available_at > $4 AND (lease_until IS NULL OR lease_until < $4)))
	ORDER BY sequence LIMIT $3`

// MonitorRedriveMonitorCandidatesSQL lists a monitor's deliveries that need
// attention, oldest first, at most $3 (monitor_case_deliveries_attention_idx).
const MonitorRedriveMonitorCandidatesSQL = `SELECT id::text, signal_id::text FROM core.monitor_case_deliveries
	WHERE tenant_id = $1 AND monitor_id = $2 AND ` + monitorDeliveryAttention + `
	  AND (status = 'failed' OR (available_at > $4 AND (lease_until IS NULL OR lease_until < $4)))
	ORDER BY created_at, id LIMIT $3`

// MonitorRedriveLockSQL locks the candidates and the not-leased pending rows
// of their signals in (signal, sequence) order, the order CompleteDelivery
// also follows. Locking the pending rows keeps the claim (SKIP LOCKED) from
// starting a later event of the signal before the re-queued earlier one is
// committed as pending.
const MonitorRedriveLockSQL = `SELECT id::text, signal_id::text, sequence, event, status, COALESCE(failure_class, ''), superseded_at IS NOT NULL,
		(lease_until IS NOT NULL AND lease_until >= $4) OR available_at <= $4
	FROM core.monitor_case_deliveries
	WHERE tenant_id = $1 AND (id = ANY($2::uuid[])
	   OR (signal_id = ANY($3::uuid[]) AND status = 'pending' AND (lease_until IS NULL OR lease_until < $4)))
	ORDER BY signal_id, sequence FOR UPDATE`

// MonitorRedriveSignalStateSQL reads, per signal, the latest delivered
// sequence and the latest sequence being posted now (pending and leased).
const MonitorRedriveSignalStateSQL = `SELECT signal_id::text, COALESCE(max(sequence) FILTER (WHERE status = 'delivered'), 0),
		COALESCE(max(sequence) FILTER (WHERE status = 'pending' AND lease_until >= $3), 0)
	FROM core.monitor_case_deliveries WHERE tenant_id = $1 AND signal_id = ANY($2::uuid[]) GROUP BY signal_id`

// MonitorRedriveRequeueSQL makes the re-driven rows due now with a fresh
// failure streak. attempts is kept (it fences completion); delivery id and
// payload never change, so case-manager's receipt answers a repeat.
const MonitorRedriveRequeueSQL = `UPDATE core.monitor_case_deliveries SET status = 'pending', available_at = $3, lease_until = NULL,
		class_failures = 0, failing_since = NULL, redrive_count = redrive_count + 1, redriven_at = $3, redriven_by = $4
	WHERE tenant_id = $1 AND id = ANY($2::uuid[])`

// MonitorResolveCaseDeliveryFailedSQL resolves the monitor's open
// case_delivery_failed signal when no delivery of the monitor is failed (not
// superseded) or pending after a configuration failure
// (monitor_signals_open_key and monitor_case_deliveries_attention_idx).
const MonitorResolveCaseDeliveryFailedSQL = `UPDATE core.monitor_signals SET state = 'resolved', resolved_at = $3, resolution = 'condition_cleared', updated_at = $3
	WHERE tenant_id = $1 AND monitor_id = $2 AND kind = 'operational' AND code = 'case_delivery_failed' AND group_key = '' AND state = 'open'
	  AND NOT EXISTS (SELECT 1 FROM core.monitor_case_deliveries d
	                  WHERE d.tenant_id = $1 AND d.monitor_id = $2 AND d.failure_class IS NOT NULL AND d.status <> 'delivered' AND d.superseded_at IS NULL
	                    AND (d.status = 'failed' OR d.failure_class = 'configuration'))`

type redriveCandidate struct {
	id, signalID, event, status, class string
	sequence                           int
	superseded                         bool
	// notWaiting: a pending row that is leased or already due (not in a
	// back-off): nothing to re-drive.
	notWaiting bool
}

// RedriveDeliveries re-queues deliveries that need attention, in one short
// transaction without any network call:
//
//  1. read at most Limit+1 candidates (unlocked);
//  2. lock the candidates and the not-leased pending rows of their signals in
//     (signal, sequence) order and re-check them;
//  3. per signal, a candidate below the latest delivered sequence is marked
//     superseded (re-sending it would be stale), one below a sequence being
//     posted now is skipped as in flight, the rest are made due now;
//  4. record the audit row (core.monitor_delivery_redrives).
//
// The claim delivers a signal's pending rows in sequence order, so re-queued
// rows reach case-manager in order.
func (r MonitorStore) RedriveDeliveries(ctx context.Context, req ports.MonitorRedriveRequest) (ports.MonitorRedriveResult, error) {
	out := ports.MonitorRedriveResult{RedriveID: req.AuditID, Scope: req.Scope, MonitorID: req.MonitorID, SignalID: req.SignalID, Limit: req.Limit,
		Deliveries: []ports.MonitorRedrivenDelivery{}, RequestedAt: req.At, RequestedBy: req.Actor}
	if req.Limit < 1 {
		return out, errors.New("re-drive limit must be positive")
	}
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var rows pgx.Rows
	switch req.Scope {
	case ports.MonitorRedriveSignal:
		rows, err = tx.Query(ctx, MonitorRedriveSignalCandidatesSQL, req.TenantID, req.SignalID, req.Limit+1, req.At)
	case ports.MonitorRedriveMonitor:
		rows, err = tx.Query(ctx, MonitorRedriveMonitorCandidatesSQL, req.TenantID, req.MonitorID, req.Limit+1, req.At)
	default:
		return out, fmt.Errorf("unknown re-drive scope %q", req.Scope)
	}
	if err != nil {
		return out, err
	}
	type idPair struct{ ID, SignalID string }
	pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[idPair])
	if err != nil {
		return out, err
	}
	if len(pairs) > req.Limit {
		pairs, out.Truncated = pairs[:req.Limit], true
	}
	candidateIDs := make([]string, 0, len(pairs))
	isCandidate := make(map[string]bool, len(pairs))
	signalSet := map[string]bool{}
	for _, p := range pairs {
		candidateIDs = append(candidateIDs, p.ID)
		isCandidate[p.ID] = true
		signalSet[p.SignalID] = true
	}
	signals := make([]string, 0, len(signalSet))
	for s := range signalSet {
		signals = append(signals, s)
	}
	sort.Strings(signals)

	var requeue, supersede []string
	if len(candidateIDs) > 0 {
		lockRows, err := tx.Query(ctx, MonitorRedriveLockSQL, req.TenantID, candidateIDs, signals, req.At)
		if err != nil {
			return out, err
		}
		var locked []redriveCandidate
		for lockRows.Next() {
			var c redriveCandidate
			if err := lockRows.Scan(&c.id, &c.signalID, &c.sequence, &c.event, &c.status, &c.class, &c.superseded, &c.notWaiting); err != nil {
				lockRows.Close()
				return out, err
			}
			if isCandidate[c.id] {
				locked = append(locked, c)
			}
		}
		lockRows.Close()
		if err := lockRows.Err(); err != nil {
			return out, err
		}
		stateRows, err := tx.Query(ctx, MonitorRedriveSignalStateSQL, req.TenantID, signals, req.At)
		if err != nil {
			return out, err
		}
		delivered, posting := map[string]int{}, map[string]int{}
		for stateRows.Next() {
			var sig string
			var d, p int
			if err := stateRows.Scan(&sig, &d, &p); err != nil {
				stateRows.Close()
				return out, err
			}
			delivered[sig], posting[sig] = d, p
		}
		stateRows.Close()
		if err := stateRows.Err(); err != nil {
			return out, err
		}
		for _, c := range locked {
			// Re-check under the lock: a concurrent completion or claim may
			// have changed the row since the candidate read.
			eligible := c.class != "" && !c.superseded &&
				(c.status == monitor.DeliveryFailed || (c.status == monitor.DeliveryPending && !c.notWaiting))
			switch {
			case !eligible:
				continue
			case delivered[c.signalID] > c.sequence:
				supersede = append(supersede, c.id)
				out.Skipped.Superseded++
			case posting[c.signalID] > c.sequence:
				out.Skipped.InFlight++
			default:
				requeue = append(requeue, c.id)
				out.Deliveries = append(out.Deliveries, ports.MonitorRedrivenDelivery{ID: c.id, SignalID: c.signalID, Sequence: c.sequence,
					Event: c.event, PreviousStatus: c.status, FailureClass: c.class})
			}
		}
	}
	if len(supersede) > 0 {
		if _, err := tx.Exec(ctx, MonitorSupersedeDeliveriesSQL, req.TenantID, supersede, req.At,
			"superseded: a later event of the signal was delivered"); err != nil {
			return out, err
		}
	}
	if len(requeue) > 0 {
		if _, err := tx.Exec(ctx, MonitorRedriveRequeueSQL, req.TenantID, requeue, req.At, req.Actor); err != nil {
			return out, err
		}
	}
	out.Requeued = len(requeue)
	var signalID any
	if req.Scope == ports.MonitorRedriveSignal {
		signalID = req.SignalID
	}
	if requeue == nil {
		requeue = []string{}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO core.monitor_delivery_redrives (tenant_id, id, monitor_id, signal_id, scope, requested_by, requested_at,
			requeued, skipped_superseded, skipped_in_flight, truncated, delivery_ids)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::uuid[])`, req.TenantID, req.AuditID, req.MonitorID, signalID, req.Scope, req.Actor,
		req.At, out.Requeued, out.Skipped.Superseded, out.Skipped.InFlight, out.Truncated, requeue); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

// ResolveCaseDeliveryFailed resolves the monitor's open case_delivery_failed
// signal when no delivery needs attention any more.
func (r MonitorStore) ResolveCaseDeliveryFailed(ctx context.Context, tenantID, monitorID string, at time.Time) (bool, error) {
	tag, err := r.db.Exec(ctx, MonitorResolveCaseDeliveryFailedSQL, tenantID, monitorID, at)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// MonitorDeliveryClassGaugesSQL counts pending deliveries
// (monitor_case_deliveries_due_idx) and outstanding failed deliveries
// (monitor_case_deliveries_attention_idx, index-only) by failure class; each
// side reads at most $1 rows.
const MonitorDeliveryClassGaugesSQL = `SELECT 'pending', COALESCE(p.failure_class, 'none'), count(*)::int
	FROM (SELECT failure_class FROM core.monitor_case_deliveries WHERE status = 'pending' LIMIT $1) p GROUP BY 2
	UNION ALL
	SELECT 'failed', f.failure_class, count(*)::int
	FROM (SELECT failure_class FROM core.monitor_case_deliveries WHERE ` + monitorDeliveryAttention + ` AND status = 'failed' LIMIT $1) f GROUP BY 2`

func (r MonitorStore) deliveryClassGauges(ctx context.Context, limit int) (pending, failed ports.MonitorDeliveryClassCounts, err error) {
	rows, err := r.db.Query(ctx, MonitorDeliveryClassGaugesSQL, limit)
	if err != nil {
		return pending, failed, err
	}
	defer rows.Close()
	for rows.Next() {
		var side, class string
		var n int
		if err := rows.Scan(&side, &class, &n); err != nil {
			return pending, failed, err
		}
		target := &pending
		if side == "failed" {
			target = &failed
		}
		switch class {
		case monitor.DeliveryFailureTransient:
			target.Transient += n
		case monitor.DeliveryFailureConfiguration:
			target.Configuration += n
		case monitor.DeliveryFailureRejected:
			target.Rejected += n
		default:
			target.None += n
		}
	}
	if err := rows.Err(); err != nil {
		return pending, failed, err
	}
	for _, c := range []*ports.MonitorDeliveryClassCounts{&pending, &failed} {
		c.Capped = c.None+c.Transient+c.Configuration+c.Rejected >= limit
	}
	return pending, failed, nil
}
