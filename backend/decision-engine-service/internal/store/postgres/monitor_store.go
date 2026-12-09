package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// ErrMonitorLeaseLost is returned when a window commit or run end no longer
// holds the monitor's lease (another worker reclaimed it), the watermark
// moved, the definition changed or the monitor was disabled. The caller
// stops; nothing was written.
var ErrMonitorLeaseLost = errors.New("monitor evaluation lease lost")

// MonitorStore implements ports.MonitorStore on the shared database.
type MonitorStore struct {
	db *pgxpool.Pool
}

// NewMonitorStore returns the monitor store.
func NewMonitorStore(db *pgxpool.Pool) MonitorStore { return MonitorStore{db: db} }

const monitorMaxPage = 200

const monitorColumns = `m.tenant_id::text, m.id::text, m.name, m.description, m.status, m.severity, m.spec, m.version,
	m.created_at, m.created_by, m.updated_at, m.updated_by, m.archived_at`

const monitorStateColumns = `s.enabled, s.spec_version, s.watermark, s.next_due_at, COALESCE(s.lease_token::text, ''), s.lease_until,
	s.consecutive_failures, s.last_error, s.last_attempt_at, s.last_success_at, s.waiting_reason, s.waiting_since, s.rollup_changes_seen, s.revise_from,
	s.decision_change_seen`

func scanMonitorWithState(row pgx.Row) (ports.MonitorWithState, error) {
	var out ports.MonitorWithState
	m, s := &out.Monitor, &out.State
	var spec []byte
	if err := row.Scan(&m.TenantID, &m.ID, &m.Name, &m.Description, &m.Status, &m.Severity, &spec, &m.Version,
		&m.CreatedAt, &m.CreatedBy, &m.UpdatedAt, &m.UpdatedBy, &m.ArchivedAt,
		&s.Enabled, &s.SpecVersion, &s.Watermark, &s.NextDueAt, &s.LeaseToken, &s.LeaseUntil,
		&s.ConsecutiveFailures, &s.LastError, &s.LastAttemptAt, &s.LastSuccessAt, &s.WaitingReason, &s.WaitingSince, &s.RollupChangesSeen, &s.ReviseFrom,
		&s.DecisionChangeSeen); err != nil {
		return out, err
	}
	if err := json.Unmarshal(spec, &m.Spec); err != nil {
		return out, fmt.Errorf("decode monitor spec: %w", err)
	}
	s.TenantID, s.MonitorID = m.TenantID, m.ID
	return out, nil
}

func encodeMonitorCursor(parts ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, "\x1f")))
}

func decodeMonitorCursor(raw string, n int) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, monitor.Invalid("cursor is malformed")
	}
	parts := strings.Split(string(b), "\x1f")
	if len(parts) != n {
		return nil, monitor.Invalid("cursor is malformed")
	}
	return parts, nil
}

func monitorPageLimit(p ports.MonitorPage) int {
	if p.Limit <= 0 || p.Limit > monitorMaxPage {
		return 50
	}
	return p.Limit
}

// --- read side ---------------------------------------------------------------

func (r MonitorStore) Get(ctx context.Context, tenantID, monitorID string) (ports.MonitorWithState, error) {
	out, err := scanMonitorWithState(r.db.QueryRow(ctx, `SELECT `+monitorColumns+`, `+monitorStateColumns+`
		FROM core.monitors m JOIN core.monitor_states s ON s.tenant_id = m.tenant_id AND s.monitor_id = m.id
		WHERE m.tenant_id = $1 AND m.id = $2`, tenantID, monitorID))
	if errors.Is(err, pgx.ErrNoRows) {
		return out, monitor.NotFound("monitor not found")
	}
	return out, err
}

func (r MonitorStore) List(ctx context.Context, tenantID string, includeArchived bool, page ports.MonitorPage) ([]ports.MonitorWithState, string, error) {
	limit := monitorPageLimit(page)
	cur, err := decodeMonitorCursor(page.After, 2)
	if err != nil {
		return nil, "", err
	}
	afterName, afterID := "", "00000000-0000-0000-0000-000000000000"
	if cur != nil {
		afterName, afterID = cur[0], cur[1]
	}
	rows, err := r.db.Query(ctx, `SELECT `+monitorColumns+`, `+monitorStateColumns+`
		FROM core.monitors m JOIN core.monitor_states s ON s.tenant_id = m.tenant_id AND s.monitor_id = m.id
		WHERE m.tenant_id = $1 AND ($2 OR m.status <> 'archived') AND (m.name, m.id) > ($3, $4::uuid)
		ORDER BY m.name, m.id LIMIT $5`, tenantID, includeArchived, afterName, afterID, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []ports.MonitorWithState
	for rows.Next() {
		item, err := scanMonitorWithState(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1].Monitor
		next = encodeMonitorCursor(last.Name, last.ID)
	}
	return out, next, nil
}

func (r MonitorStore) ListEvaluations(ctx context.Context, tenantID, monitorID string, page ports.MonitorPage) ([]monitor.Evaluation, string, error) {
	limit := monitorPageLimit(page)
	cur, err := decodeMonitorCursor(page.After, 1)
	if err != nil {
		return nil, "", err
	}
	before := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	if cur != nil {
		t, err := time.Parse(time.RFC3339Nano, cur[0])
		if err != nil {
			return nil, "", monitor.Invalid("cursor is malformed")
		}
		before = t
	}
	rows, err := r.db.Query(ctx, MonitorEvaluationsSQL, tenantID, monitorID, before, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []monitor.Evaluation
	for rows.Next() {
		e, err := scanMonitorEvaluation(rows)
		if err != nil {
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
		next = encodeMonitorCursor(out[len(out)-1].WindowEnd.UTC().Format(time.RFC3339Nano))
	}
	return out, next, nil
}

// MonitorEvaluationsSQL lists a monitor's evaluations, newest first, with
// their late-data revision (pinned plan: both primary keys; the revision is
// one primary-key probe per returned row).
const MonitorEvaluationsSQL = `SELECT e.monitor_id::text, e.window_start, e.window_end, e.spec_version, e.outcome, e.groups_evaluated, e.groups_breached,
		e.groups_truncated, e.signals_opened, e.signals_updated, e.signals_resolved, e.duration_ms, e.evaluated_at,
		r.reason, r.revisions, r.groups_evaluated, r.groups_breached, r.groups_changed, r.signals_opened, r.signals_updated, r.signals_resolved, r.revised_at
	FROM core.monitor_evaluations e
	LEFT JOIN core.monitor_evaluation_revisions r ON r.tenant_id = e.tenant_id AND r.monitor_id = e.monitor_id AND r.window_end = e.window_end
	WHERE e.tenant_id = $1 AND e.monitor_id = $2 AND e.window_end < $3
	ORDER BY e.window_end DESC LIMIT $4`

func scanMonitorEvaluation(row pgx.Row) (monitor.Evaluation, error) {
	var e monitor.Evaluation
	var reason *string
	var revisions, rEvaluated, rBreached, rChanged, rOpened, rUpdated, rResolved *int
	var revisedAt *time.Time
	if err := row.Scan(&e.MonitorID, &e.WindowStart, &e.WindowEnd, &e.SpecVersion, &e.Outcome, &e.GroupsEvaluated, &e.GroupsBreached,
		&e.GroupsTruncated, &e.SignalsOpened, &e.SignalsUpdated, &e.SignalsResolved, &e.DurationMS, &e.EvaluatedAt,
		&reason, &revisions, &rEvaluated, &rBreached, &rChanged, &rOpened, &rUpdated, &rResolved, &revisedAt); err != nil {
		return e, err
	}
	if reason != nil {
		e.Revision = &monitor.Revision{Reason: *reason, Revisions: *revisions, GroupsEvaluated: *rEvaluated, GroupsBreached: *rBreached,
			GroupsChanged: *rChanged, SignalsOpened: *rOpened, SignalsUpdated: *rUpdated, SignalsResolved: *rResolved, RevisedAt: *revisedAt}
	}
	return e, nil
}

const monitorSignalColumns = `s.tenant_id::text, s.id::text, s.monitor_id::text, m.name, s.kind, s.code, s.group_key, s.state, s.severity, s.spec_version,
	s.first_window_start, s.first_window_end, s.last_window_end, s.last_breach_window_end, s.windows_breached, s.normal_streak,
	s.observed, s.expected, s.statistic, s.threshold, s.peak_observed, s.detail, s.case_id::text, s.delivery_sequence,
	s.last_update_delivered_at, s.opened_at, s.updated_at, s.resolved_at, s.resolution`

const monitorSignalFrom = ` FROM core.monitor_signals s JOIN core.monitors m ON m.tenant_id = s.tenant_id AND m.id = s.monitor_id`

func scanMonitorSignal(row pgx.Row) (monitor.Signal, error) {
	var s monitor.Signal
	var detail []byte
	err := row.Scan(&s.TenantID, &s.ID, &s.MonitorID, &s.MonitorName, &s.Kind, &s.Code, &s.GroupKey, &s.State, &s.Severity, &s.SpecVersion,
		&s.FirstWindowStart, &s.FirstWindowEnd, &s.LastWindowEnd, &s.LastBreachWindowEnd, &s.WindowsBreached, &s.NormalStreak,
		&s.Observed, &s.Expected, &s.Statistic, &s.Threshold, &s.PeakObserved, &detail, &s.CaseID, &s.DeliverySequence,
		&s.LastUpdateDeliveredAt, &s.OpenedAt, &s.UpdatedAt, &s.ResolvedAt, &s.Resolution)
	s.Detail = detail
	return s, err
}

// MonitorTenantSignalsSQL lists a tenant's signals, most recently updated
// first (keyset; pinned plan: monitor_signals_recent_idx). The monitor name
// is a primary-key lookup per returned row, so the plan does not depend on
// how many monitors exist. The column order matches monitorSignalColumns.
const MonitorTenantSignalsSQL = `SELECT s.tenant_id::text, s.id::text, s.monitor_id::text,
		(SELECT m.name FROM core.monitors m WHERE m.tenant_id = s.tenant_id AND m.id = s.monitor_id), s.kind, s.code, s.group_key, s.state,
		s.severity, s.spec_version, s.first_window_start, s.first_window_end, s.last_window_end, s.last_breach_window_end, s.windows_breached,
		s.normal_streak, s.observed, s.expected, s.statistic, s.threshold, s.peak_observed, s.detail, s.case_id::text, s.delivery_sequence,
		s.last_update_delivered_at, s.opened_at, s.updated_at, s.resolved_at, s.resolution
	FROM core.monitor_signals s
	WHERE s.tenant_id = $1 AND ($2 = '' OR s.state = $2) AND ($3 = '' OR s.kind = $3) AND (s.updated_at, s.id) < ($4, $5::uuid)
	ORDER BY s.updated_at DESC, s.id DESC LIMIT $6`

// MonitorTenantSignalsByMonitorSQL is the tenant-wide listing filtered by
// monitor: most recently updated first within one monitor (pinned plan:
// monitor_signals_monitor_recent_idx).
const MonitorTenantSignalsByMonitorSQL = `SELECT s.tenant_id::text, s.id::text, s.monitor_id::text,
		(SELECT m.name FROM core.monitors m WHERE m.tenant_id = s.tenant_id AND m.id = s.monitor_id), s.kind, s.code, s.group_key, s.state,
		s.severity, s.spec_version, s.first_window_start, s.first_window_end, s.last_window_end, s.last_breach_window_end, s.windows_breached,
		s.normal_streak, s.observed, s.expected, s.statistic, s.threshold, s.peak_observed, s.detail, s.case_id::text, s.delivery_sequence,
		s.last_update_delivered_at, s.opened_at, s.updated_at, s.resolved_at, s.resolution
	FROM core.monitor_signals s
	WHERE s.tenant_id = $1 AND s.monitor_id = $2 AND ($3 = '' OR s.state = $3) AND ($4 = '' OR s.kind = $4) AND (s.updated_at, s.id) < ($5, $6::uuid)
	ORDER BY s.updated_at DESC, s.id DESC LIMIT $7`

func (r MonitorStore) ListSignals(ctx context.Context, tenantID string, f ports.MonitorSignalFilter, page ports.MonitorPage) ([]monitor.Signal, string, error) {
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
		before, beforeID = t, cur[1]
	}
	var rows pgx.Rows
	switch {
	case f.MonitorID != "" && f.ByUpdated:
		rows, err = r.db.Query(ctx, MonitorTenantSignalsByMonitorSQL, tenantID, f.MonitorID, f.State, f.Kind, before, beforeID, limit+1)
	case f.MonitorID != "":
		rows, err = r.db.Query(ctx, `SELECT `+monitorSignalColumns+monitorSignalFrom+`
			WHERE s.tenant_id = $1 AND s.monitor_id = $2 AND ($3 = '' OR s.state = $3) AND ($4 = '' OR s.kind = $4)
			  AND (s.opened_at, s.id) < ($5, $6::uuid)
			ORDER BY s.opened_at DESC, s.id DESC LIMIT $7`, tenantID, f.MonitorID, f.State, f.Kind, before, beforeID, limit+1)
	default:
		rows, err = r.db.Query(ctx, MonitorTenantSignalsSQL, tenantID, f.State, f.Kind, before, beforeID, limit+1)
	}
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []monitor.Signal
	for rows.Next() {
		s, err := scanMonitorSignal(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		at := last.UpdatedAt
		if f.MonitorID != "" && !f.ByUpdated {
			at = last.OpenedAt
		}
		next = encodeMonitorCursor(at.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return out, next, nil
}

func (r MonitorStore) GetSignal(ctx context.Context, tenantID, signalID string) (monitor.Signal, error) {
	s, err := scanMonitorSignal(r.db.QueryRow(ctx, `SELECT `+monitorSignalColumns+monitorSignalFrom+` WHERE s.tenant_id = $1 AND s.id = $2`, tenantID, signalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, monitor.NotFound("signal not found")
	}
	return s, err
}

func (r MonitorStore) ListObservations(ctx context.Context, tenantID, signalID string, limit int) ([]monitor.Observation, error) {
	rows, err := r.db.Query(ctx, `SELECT `+monitorObservationColumns+`
		FROM core.monitor_signal_observations WHERE tenant_id = $1 AND signal_id = $2
		ORDER BY window_start DESC LIMIT $3`, tenantID, signalID, limit)
	if err != nil {
		return nil, err
	}
	return scanObservations(rows)
}

func (r MonitorStore) ListDeliveries(ctx context.Context, tenantID, signalID string, limit int) ([]monitor.Delivery, error) {
	rows, err := r.db.Query(ctx, `SELECT `+monitorDeliveryColumns+` FROM core.monitor_case_deliveries
		WHERE tenant_id = $1 AND signal_id = $2 ORDER BY sequence LIMIT $3`, tenantID, signalID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []monitor.Delivery
	for rows.Next() {
		d, err := scanMonitorDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

const monitorDeliveryColumns = `tenant_id::text, id::text, signal_id::text, monitor_id::text, sequence, event, payload, status, attempts,
	available_at, last_error, case_id::text, created_at, delivered_at, COALESCE(failure_class, ''), class_failures, failing_since,
	superseded_at, redrive_count, redriven_at, COALESCE(redriven_by, '')`

func scanMonitorDelivery(row pgx.Row) (monitor.Delivery, error) {
	var d monitor.Delivery
	var payload []byte
	err := row.Scan(&d.TenantID, &d.ID, &d.SignalID, &d.MonitorID, &d.Sequence, &d.Event, &payload, &d.Status, &d.Attempts,
		&d.AvailableAt, &d.LastError, &d.CaseID, &d.CreatedAt, &d.DeliveredAt, &d.FailureClass, &d.ClassFailures, &d.FailingSince,
		&d.SupersededAt, &d.RedriveCount, &d.RedrivenAt, &d.RedrivenBy)
	d.Payload = payload
	return d, err
}

// --- authoring (inside the caller's transaction) -------------------------------

func (r MonitorStore) InTx(tx pgx.Tx) ports.MonitorStoreTx { return monitorStoreTx{q: tx} }

type monitorStoreTx struct{ q queryable }

// LockTenant serialises monitor creation per tenant (count cap and name
// check); different tenants proceed independently.
func (t monitorStoreTx) LockTenant(ctx context.Context, tenantID string) error {
	_, err := t.q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('core.monitors:' || $1::text, 0))`, tenantID)
	return err
}

func (t monitorStoreTx) CountLive(ctx context.Context, tenantID string) (int, error) {
	var n int
	err := t.q.QueryRow(ctx, `SELECT count(*) FROM core.monitors WHERE tenant_id = $1 AND status <> 'archived'`, tenantID).Scan(&n)
	return n, err
}

func (t monitorStoreTx) NameTaken(ctx context.Context, tenantID, name, exceptID string) (bool, error) {
	var taken bool
	err := t.q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.monitors WHERE tenant_id = $1 AND name = $2 AND status <> 'archived'
		AND id::text <> $3)`, tenantID, name, exceptID).Scan(&taken)
	return taken, err
}

func (t monitorStoreTx) InsertMonitor(ctx context.Context, m monitor.Monitor, s monitor.State) error {
	spec, err := json.Marshal(m.Spec)
	if err != nil {
		return err
	}
	var def any
	if m.Spec.Source.Type == monitor.SourceRollup {
		def = m.Spec.Source.RollupDefinitionID
	}
	if _, err := t.q.Exec(ctx, `INSERT INTO core.monitors (tenant_id, id, name, description, status, kind, severity, source_type,
			rollup_definition_id, spec, version, created_at, created_by, updated_at, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		m.TenantID, m.ID, m.Name, m.Description, m.Status, m.Spec.Kind, m.Severity, m.Spec.Source.Type, def, spec, m.Version,
		m.CreatedAt, m.CreatedBy, m.UpdatedAt, m.UpdatedBy); err != nil {
		return err
	}
	_, err = t.q.Exec(ctx, `INSERT INTO core.monitor_states (tenant_id, monitor_id, enabled, spec_version, watermark, next_due_at,
			decision_change_seen)
		VALUES ($1, $2, $3, $4, $5, $6, COALESCE((SELECT change_seq FROM core.monitor_decision_count_cursors WHERE tenant_id = $1), 0))`,
		m.TenantID, m.ID, s.Enabled, s.SpecVersion, s.Watermark, s.NextDueAt)
	return err
}

// GetForUpdate locks the monitor row, then its state row (the authoring lock
// order; the engine locks only the state row, then signals).
func (t monitorStoreTx) GetForUpdate(ctx context.Context, tenantID, monitorID string) (monitor.Monitor, monitor.State, error) {
	var lockedID string
	if err := t.q.QueryRow(ctx, `SELECT id::text FROM core.monitors WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, monitorID).Scan(&lockedID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return monitor.Monitor{}, monitor.State{}, monitor.NotFound("monitor not found")
		}
		return monitor.Monitor{}, monitor.State{}, err
	}
	out, err := scanMonitorWithState(t.q.QueryRow(ctx, `SELECT `+monitorColumns+`, `+monitorStateColumns+`
		FROM core.monitors m JOIN core.monitor_states s ON s.tenant_id = m.tenant_id AND s.monitor_id = m.id
		WHERE m.tenant_id = $1 AND m.id = $2 FOR UPDATE OF s`, tenantID, monitorID))
	return out.Monitor, out.State, err
}

func (t monitorStoreTx) UpdateMonitor(ctx context.Context, m monitor.Monitor) error {
	spec, err := json.Marshal(m.Spec)
	if err != nil {
		return err
	}
	var def any
	if m.Spec.Source.Type == monitor.SourceRollup {
		def = m.Spec.Source.RollupDefinitionID
	}
	_, err = t.q.Exec(ctx, `UPDATE core.monitors SET name = $3, description = $4, status = $5, kind = $6, severity = $7, source_type = $8,
			rollup_definition_id = $9, spec = $10, version = $11, updated_at = $12, updated_by = $13, archived_at = $14
		WHERE tenant_id = $1 AND id = $2`,
		m.TenantID, m.ID, m.Name, m.Description, m.Status, m.Spec.Kind, m.Severity, m.Spec.Source.Type, def, spec, m.Version,
		m.UpdatedAt, m.UpdatedBy, m.ArchivedAt)
	return err
}

// UpdateState rewrites the evaluation state after an authoring change. The
// late-data cursors restart now: windows evaluated under an earlier spec
// version are never revised.
func (t monitorStoreTx) UpdateState(ctx context.Context, s monitor.State) error {
	_, err := t.q.Exec(ctx, `UPDATE core.monitor_states SET enabled = $3, spec_version = $4, watermark = $5, next_due_at = $6,
			waiting_reason = '', waiting_since = NULL, lease_token = NULL, lease_until = NULL, consecutive_failures = 0, last_error = '',
			rollup_changes_seen = now(), revise_from = NULL,
			decision_change_seen = COALESCE((SELECT change_seq FROM core.monitor_decision_count_cursors WHERE tenant_id = $1), 0)
		WHERE tenant_id = $1 AND monitor_id = $2`, s.TenantID, s.MonitorID, s.Enabled, s.SpecVersion, s.Watermark, s.NextDueAt)
	return err
}

func (t monitorStoreTx) ResetStreaks(ctx context.Context, tenantID, monitorID string) error {
	_, err := t.q.Exec(ctx, `DELETE FROM core.monitor_group_states WHERE tenant_id = $1 AND monitor_id = $2`, tenantID, monitorID)
	return err
}

func (t monitorStoreTx) OpenSignalsForUpdate(ctx context.Context, tenantID, monitorID string) ([]monitor.Signal, error) {
	rows, err := t.q.Query(ctx, `SELECT `+monitorSignalColumns+monitorSignalFrom+`
		WHERE s.tenant_id = $1 AND s.monitor_id = $2 AND s.state = 'open' ORDER BY s.id FOR UPDATE OF s`, tenantID, monitorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []monitor.Signal
	for rows.Next() {
		s, err := scanMonitorSignal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (t monitorStoreTx) ResolveSignals(ctx context.Context, signals []monitor.Signal) error {
	for _, s := range sortSignals(signals) {
		if _, err := t.q.Exec(ctx, `UPDATE core.monitor_signals SET state = 'resolved', resolved_at = $3, resolution = $4, updated_at = $3,
				delivery_sequence = $5
			WHERE tenant_id = $1 AND id = $2 AND state = 'open'`, s.TenantID, s.ID, s.ResolvedAt, s.Resolution, s.DeliverySequence); err != nil {
			return err
		}
	}
	return nil
}

func (t monitorStoreTx) InsertDeliveries(ctx context.Context, deliveries []monitor.Delivery) error {
	for _, d := range deliveries {
		if _, err := t.q.Exec(ctx, insertMonitorDeliverySQL, deliveryArgs(d)...); err != nil {
			return err
		}
	}
	return nil
}

func (t monitorStoreTx) EnsureDecisionCursor(ctx context.Context, tenantID string, coverageStart, feedFrom, now time.Time) error {
	_, err := t.q.Exec(ctx, `INSERT INTO core.monitor_decision_count_cursors
			(tenant_id, coverage_start, complete_through, position_created_at, position_id, updated_at, feed_from)
		VALUES ($1, $2, $2, $2, '00000000-0000-0000-0000-000000000000', $3, $4) ON CONFLICT (tenant_id) DO NOTHING`, tenantID, coverageStart, now, feedFrom)
	return err
}

const insertMonitorDeliverySQL = `INSERT INTO core.monitor_case_deliveries (tenant_id, id, signal_id, monitor_id, sequence, event, payload, status,
		attempts, available_at, created_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', 0, $8, $9)`

func deliveryArgs(d monitor.Delivery) []any {
	return []any{d.TenantID, d.ID, d.SignalID, d.MonitorID, d.Sequence, d.Event, []byte(d.Payload), d.AvailableAt, d.CreatedAt}
}

func sortSignals(in []monitor.Signal) []monitor.Signal {
	out := append([]monitor.Signal(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// MonitorClaimDueSQL leases due monitors (pinned plan: monitor_states_due_idx).
// The locked rows are updated by ctid (a TID scan, whatever the table size);
// a locked row's ctid cannot change before the update.
const MonitorClaimDueSQL = `UPDATE core.monitor_states s SET lease_token = gen_random_uuid(), lease_until = $1 + make_interval(secs => $3),
			next_due_at = $1 + make_interval(secs => $3), last_attempt_at = $1
		WHERE s.ctid = ANY (ARRAY(
			SELECT ctid FROM core.monitor_states
			WHERE enabled AND next_due_at <= $1 AND (lease_until IS NULL OR lease_until < $1)
			ORDER BY next_due_at LIMIT $2 FOR UPDATE SKIP LOCKED))
		RETURNING s.tenant_id::text, s.monitor_id::text, s.lease_token::text`

// MonitorBreachedWindowsSQL reads the breached windows excluded from
// change-point baselines (pinned plan: the observations primary key).
const MonitorBreachedWindowsSQL = `SELECT group_key, window_start FROM core.monitor_signal_observations
		WHERE tenant_id = $1 AND monitor_id = $2 AND window_start >= $3 AND window_start < $4 AND breached`

// MonitorClaimDeliveriesSQL leases due case deliveries in signal order
// (pinned plan: monitor_case_deliveries_due_idx).
const MonitorClaimDeliveriesSQL = `WITH due AS (
			SELECT d.tenant_id, d.id FROM core.monitor_case_deliveries d
			WHERE d.status = 'pending' AND d.available_at <= $1 AND (d.lease_until IS NULL OR d.lease_until < $1)
			  AND NOT EXISTS (SELECT 1 FROM core.monitor_case_deliveries p
			                  WHERE p.tenant_id = d.tenant_id AND p.signal_id = d.signal_id AND p.sequence < d.sequence AND p.status = 'pending')
			ORDER BY d.available_at, d.tenant_id, d.id LIMIT $2 FOR UPDATE SKIP LOCKED)
		UPDATE core.monitor_case_deliveries x SET lease_until = $1 + make_interval(secs => $3), attempts = x.attempts + 1
		FROM due WHERE x.tenant_id = due.tenant_id AND x.id = due.id
		RETURNING x.tenant_id::text, x.id::text, x.signal_id::text, x.monitor_id::text, x.sequence, x.event, x.payload, x.status, x.attempts,
			x.available_at, x.last_error, x.case_id::text, x.created_at, x.delivered_at, COALESCE(x.failure_class, ''), x.class_failures,
			x.failing_since, x.superseded_at, x.redrive_count, x.redriven_at, COALESCE(x.redriven_by, '')`

// --- engine ------------------------------------------------------------------

// ClaimDue leases up to limit due monitors and hands the claims to enqueue
// in the same transaction (the evaluation jobs are inserted atomically with
// the lease). Leased rows move next_due_at past the lease, so the due scan
// does not revisit them.
func (r MonitorStore) ClaimDue(ctx context.Context, now time.Time, lease time.Duration, limit int,
	enqueue func(ctx context.Context, tx pgx.Tx, claims []ports.MonitorClaim) error) ([]ports.MonitorClaim, error) {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	rows, err := tx.Query(ctx, MonitorClaimDueSQL, now, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	var claims []ports.MonitorClaim
	for rows.Next() {
		var c ports.MonitorClaim
		if err := rows.Scan(&c.TenantID, &c.MonitorID, &c.LeaseToken); err != nil {
			rows.Close()
			return nil, err
		}
		claims = append(claims, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(claims) == 0 {
		return nil, tx.Commit(ctx)
	}
	if err := enqueue(ctx, tx, claims); err != nil {
		return nil, err
	}
	return claims, tx.Commit(ctx)
}

func (r MonitorStore) LoadLeased(ctx context.Context, c ports.MonitorClaim) (ports.MonitorWithState, bool, error) {
	out, err := scanMonitorWithState(r.db.QueryRow(ctx, `SELECT `+monitorColumns+`, `+monitorStateColumns+`
		FROM core.monitors m JOIN core.monitor_states s ON s.tenant_id = m.tenant_id AND s.monitor_id = m.id
		WHERE m.tenant_id = $1 AND m.id = $2 AND s.lease_token = $3::uuid AND s.enabled`, c.TenantID, c.MonitorID, c.LeaseToken))
	if errors.Is(err, pgx.ErrNoRows) {
		return out, false, nil
	}
	return out, err == nil, err
}

func (r MonitorStore) Streaks(ctx context.Context, tenantID, monitorID string) (map[string]int, error) {
	rows, err := r.db.Query(ctx, `SELECT group_key, breach_streak FROM core.monitor_group_states WHERE tenant_id = $1 AND monitor_id = $2`, tenantID, monitorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var g string
		var n int
		if err := rows.Scan(&g, &n); err != nil {
			return nil, err
		}
		out[g] = n
	}
	return out, rows.Err()
}

func (r MonitorStore) OpenSignals(ctx context.Context, tenantID, monitorID string) ([]monitor.Signal, error) {
	rows, err := r.db.Query(ctx, `SELECT `+monitorSignalColumns+monitorSignalFrom+`
		WHERE s.tenant_id = $1 AND s.monitor_id = $2 AND s.state = 'open'`, tenantID, monitorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []monitor.Signal
	for rows.Next() {
		s, err := scanMonitorSignal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// BreachedWindows returns, per group, the start times (Unix nanoseconds) of
// windows that breached in [from, to): they are left out of change-point
// baselines.
func (r MonitorStore) BreachedWindows(ctx context.Context, tenantID, monitorID string, from, to time.Time) (map[string]map[int64]bool, error) {
	rows, err := r.db.Query(ctx, MonitorBreachedWindowsSQL, tenantID, monitorID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[int64]bool{}
	for rows.Next() {
		var g string
		var start time.Time
		if err := rows.Scan(&g, &start); err != nil {
			return nil, err
		}
		if out[g] == nil {
			out[g] = map[int64]bool{}
		}
		out[g][start.UnixNano()] = true
	}
	return out, rows.Err()
}

// CommitWindow applies one evaluated window atomically: the state row is
// locked first and fenced (lease token, watermark, spec version, enabled),
// then group streaks (sorted keys), signals (sorted ids), observations and
// deliveries are written and the watermark advances. Any failure rolls the
// whole window back.
func (r MonitorStore) CommitWindow(ctx context.Context, c ports.MonitorWindowCommit) error {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var watermark time.Time
	var token string
	var specVersion int64
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT watermark, COALESCE(lease_token::text, ''), spec_version, enabled FROM core.monitor_states
		WHERE tenant_id = $1 AND monitor_id = $2 FOR UPDATE`, c.TenantID, c.MonitorID).Scan(&watermark, &token, &specVersion, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrMonitorLeaseLost
	}
	if err != nil {
		return err
	}
	if token != c.LeaseToken || !watermark.Equal(c.ExpectedWatermark) || specVersion != c.SpecVersion || !enabled {
		return ErrMonitorLeaseLost
	}
	batch := &pgx.Batch{}
	e := c.Evaluation
	batch.Queue(`INSERT INTO core.monitor_evaluations (tenant_id, monitor_id, window_end, window_start, spec_version, outcome, groups_evaluated,
			groups_breached, groups_truncated, signals_opened, signals_updated, signals_resolved, duration_ms, evaluated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		c.TenantID, c.MonitorID, e.WindowEnd, e.WindowStart, e.SpecVersion, e.Outcome, e.GroupsEvaluated, e.GroupsBreached, e.GroupsTruncated,
		e.SignalsOpened, e.SignalsUpdated, e.SignalsResolved, e.DurationMS, e.EvaluatedAt)
	groups := make([]string, 0, len(c.Streaks))
	for g := range c.Streaks {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		if n := c.Streaks[g]; n > 0 {
			batch.Queue(`INSERT INTO core.monitor_group_states (tenant_id, monitor_id, group_key, breach_streak, last_window_end)
				VALUES ($1, $2, $3, $4, $5) ON CONFLICT (tenant_id, monitor_id, group_key)
				DO UPDATE SET breach_streak = EXCLUDED.breach_streak, last_window_end = EXCLUDED.last_window_end`,
				c.TenantID, c.MonitorID, g, n, e.WindowEnd)
		} else {
			batch.Queue(`DELETE FROM core.monitor_group_states WHERE tenant_id = $1 AND monitor_id = $2 AND group_key = $3`, c.TenantID, c.MonitorID, g)
		}
	}
	for _, s := range sortSignals(c.InsertSignals) {
		batch.Queue(insertMonitorSignalSQL, signalArgs(s)...)
	}
	for _, s := range sortSignals(c.UpdateSignals) {
		batch.Queue(`UPDATE core.monitor_signals SET state = $3, last_window_end = $4, last_breach_window_end = $5, windows_breached = $6,
				normal_streak = $7, observed = $8, expected = $9, statistic = $10, threshold = $11, peak_observed = $12, detail = $13,
				delivery_sequence = $14, last_update_delivered_at = $15, updated_at = $16, resolved_at = $17, resolution = $18
			WHERE tenant_id = $1 AND id = $2 AND state = 'open'`,
			s.TenantID, s.ID, s.State, s.LastWindowEnd, s.LastBreachWindowEnd, s.WindowsBreached, s.NormalStreak, s.Observed, s.Expected,
			s.Statistic, s.Threshold, s.PeakObserved, jsonObject(s.Detail), s.DeliverySequence, s.LastUpdateDeliveredAt, s.UpdatedAt,
			s.ResolvedAt, s.Resolution)
	}
	for _, o := range c.Observations {
		batch.Queue(`INSERT INTO core.monitor_signal_observations (tenant_id, monitor_id, group_key, window_start, window_end, signal_id,
				breached, observed, expected, statistic, threshold, baseline_points, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			c.TenantID, c.MonitorID, o.GroupKey, o.WindowStart, o.WindowEnd, o.SignalID, o.Breached, o.Observed, o.Expected, o.Statistic,
			o.Threshold, o.BaselinePoints, o.RecordedAt)
	}
	for _, d := range c.Deliveries {
		batch.Queue(insertMonitorDeliverySQL, deliveryArgs(d)...)
	}
	batch.Queue(`UPDATE core.monitor_states SET watermark = $3, lease_until = $4, waiting_reason = '', waiting_since = NULL,
			consecutive_failures = 0, last_error = '', last_success_at = $5
		WHERE tenant_id = $1 AND monitor_id = $2`, c.TenantID, c.MonitorID, c.NewWatermark, c.LeaseUntil, e.EvaluatedAt)
	results := tx.SendBatch(ctx, batch)
	for i := 0; i < batch.Len(); i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	if err := results.Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const insertMonitorSignalSQL = `INSERT INTO core.monitor_signals (tenant_id, id, monitor_id, kind, code, group_key, state, severity, spec_version,
		first_window_start, first_window_end, last_window_end, last_breach_window_end, windows_breached, normal_streak, observed, expected,
		statistic, threshold, peak_observed, detail, delivery_sequence, last_update_delivered_at, opened_at, updated_at, resolved_at, resolution)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27)`

func signalArgs(s monitor.Signal) []any {
	return []any{s.TenantID, s.ID, s.MonitorID, s.Kind, s.Code, s.GroupKey, s.State, s.Severity, s.SpecVersion,
		s.FirstWindowStart, s.FirstWindowEnd, s.LastWindowEnd, s.LastBreachWindowEnd, s.WindowsBreached, s.NormalStreak, s.Observed, s.Expected,
		s.Statistic, s.Threshold, s.PeakObserved, jsonObject(s.Detail), s.DeliverySequence, s.LastUpdateDeliveredAt, s.OpenedAt, s.UpdatedAt,
		s.ResolvedAt, s.Resolution}
}

func jsonObject(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte(`{}`)
	}
	return raw
}

// EndRun releases the lease (fenced by the token) and schedules the next run.
func (r MonitorStore) EndRun(ctx context.Context, e ports.MonitorRunEnd) error {
	tag, err := r.db.Exec(ctx, `UPDATE core.monitor_states SET lease_token = NULL, lease_until = NULL, next_due_at = $4,
			consecutive_failures = CASE WHEN $5 THEN consecutive_failures + 1 ELSE consecutive_failures END,
			last_error = CASE WHEN $5 THEN left($6, 2000) ELSE last_error END,
			waiting_since = CASE WHEN $7 = '' THEN NULL WHEN waiting_reason = $7 THEN waiting_since ELSE $8 END,
			waiting_reason = $7
		WHERE tenant_id = $1 AND monitor_id = $2 AND lease_token = $3::uuid`,
		e.TenantID, e.MonitorID, e.LeaseToken, e.NextDueAt, e.Failed, e.LastError, e.WaitingReason, e.At)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrMonitorLeaseLost
	}
	return nil
}

// RaiseOperational opens an operational signal or refreshes the open one.
func (r MonitorStore) RaiseOperational(ctx context.Context, s monitor.Signal) error {
	_, err := r.db.Exec(ctx, insertMonitorSignalSQL+`
		ON CONFLICT (tenant_id, monitor_id, kind, code, group_key) WHERE state = 'open'
		DO UPDATE SET updated_at = EXCLUDED.updated_at, detail = EXCLUDED.detail, last_window_end = EXCLUDED.last_window_end`, signalArgs(s)...)
	return err
}

func (r MonitorStore) ResolveOperational(ctx context.Context, tenantID, monitorID, code string, at time.Time) error {
	_, err := r.db.Exec(ctx, `UPDATE core.monitor_signals SET state = 'resolved', resolved_at = $4, resolution = 'condition_cleared', updated_at = $4
		WHERE tenant_id = $1 AND monitor_id = $2 AND kind = 'operational' AND code = $3 AND state = 'open'`, tenantID, monitorID, code, at)
	return err
}

// --- decision counts -----------------------------------------------------------

func (r MonitorStore) DecisionCountTenants(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := r.db.Query(ctx, `SELECT tenant_id::text FROM core.monitor_decision_count_cursors WHERE tenant_id::text > $1
		ORDER BY tenant_id::text LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MonitorDecisionCountBatchSQL is the aggregator's keyset backfill read of
// core.decisions created before the cursor's feed_from (pinned by the
// monitor query plan test).
const MonitorDecisionCountBatchSQL = `SELECT id::text, created_at, scenario_id::text, outcome FROM core.decisions
	WHERE tenant_id = $1 AND (created_at, id) > ($2, $3::uuid) AND created_at < $4
	ORDER BY created_at, id LIMIT $5`

// --- case delivery outbox --------------------------------------------------------

// ClaimDeliveries leases due pending deliveries across tenants. A delivery is
// due only when no earlier delivery of the same signal is still pending, so
// a signal's events reach case-manager in order. The claim commits before
// any network call; completion is fenced by the attempt number.
func (r MonitorStore) ClaimDeliveries(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]monitor.Delivery, error) {
	rows, err := r.db.Query(ctx, MonitorClaimDeliveriesSQL, now, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []monitor.Delivery
	for rows.Next() {
		d, err := scanMonitorDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CompleteDelivery records a delivery attempt's result, fenced by the attempt
// number taken at claim time. A delivered event links the signal to the case
// and supersedes the signal's earlier rows that are failed or pending and not
// leased (the case now holds newer state; re-sending them would be stale).
// The earlier rows are locked first, in sequence order, then the delivered
// row: the same order the re-drive takes (signal, sequence), so the two
// cannot deadlock. A failed attempt records its class and streak.
func (r MonitorStore) CompleteDelivery(ctx context.Context, d monitor.Delivery, res ports.MonitorDeliveryResult) error {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var tag interface{ RowsAffected() int64 }
	switch {
	case res.Delivered:
		var earlier []string
		if earlier, err = lockEarlierOutstanding(ctx, tx, d, res.CompletedAt); err != nil {
			return err
		}
		var caseID any
		if res.CaseID != "" {
			caseID = res.CaseID
		}
		tag, err = tx.Exec(ctx, `UPDATE core.monitor_case_deliveries SET status = 'delivered', case_id = $4, delivered_at = $5, lease_until = NULL,
				last_error = '', failure_class = NULL, class_failures = 0, failing_since = NULL
			WHERE tenant_id = $1 AND id = $2 AND attempts = $3 AND status = 'pending'`, d.TenantID, d.ID, d.Attempts, caseID, res.CompletedAt)
		if err == nil && tag.RowsAffected() == 1 && res.CaseID != "" {
			_, err = tx.Exec(ctx, `UPDATE core.monitor_signals SET case_id = $3 WHERE tenant_id = $1 AND id = $2 AND case_id IS DISTINCT FROM $3::uuid`,
				d.TenantID, d.SignalID, res.CaseID)
		}
		if err == nil && tag.RowsAffected() == 1 && len(earlier) > 0 {
			_, err = tx.Exec(ctx, MonitorSupersedeDeliveriesSQL, d.TenantID, earlier, res.CompletedAt,
				fmt.Sprintf("superseded: sequence %d of the signal was delivered", d.Sequence))
		}
	case res.Failed:
		tag, err = tx.Exec(ctx, `UPDATE core.monitor_case_deliveries SET status = 'failed', lease_until = NULL, last_error = left($4, 2000),
				failure_class = $5, class_failures = $6, failing_since = $7
			WHERE tenant_id = $1 AND id = $2 AND attempts = $3 AND status = 'pending'`, d.TenantID, d.ID, d.Attempts, res.Error,
			failureClassArg(res.Class), res.ClassFailures, failingSinceArg(res.FailingSince))
	default:
		tag, err = tx.Exec(ctx, `UPDATE core.monitor_case_deliveries SET available_at = $4, lease_until = NULL, last_error = left($5, 2000),
				failure_class = $6, class_failures = $7, failing_since = $8
			WHERE tenant_id = $1 AND id = $2 AND attempts = $3 AND status = 'pending'`, d.TenantID, d.ID, d.Attempts, res.RetryAt, res.Error,
			failureClassArg(res.Class), res.ClassFailures, failingSinceArg(res.FailingSince))
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// A later claim took the row over (the lease expired); its result wins.
		return nil
	}
	return tx.Commit(ctx)
}

func failureClassArg(class string) any {
	if class == "" {
		return monitor.DeliveryFailureTransient
	}
	return class
}

func failingSinceArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// --- retention ---------------------------------------------------------------

// Prune deletes expired evaluations (with their revisions), observations,
// finished deliveries, late-decision change records, expired replay jobs
// (with their windows and events) and decision counts in bounded batches.
// It returns the rows deleted.
func (r MonitorStore) Prune(ctx context.Context, c ports.MonitorRetention, batch int) (int, error) {
	total := 0
	for _, stmt := range []struct {
		sql string
		arg time.Time
	}{
		{`DELETE FROM core.monitor_evaluations WHERE ctid IN (SELECT ctid FROM core.monitor_evaluations WHERE evaluated_at < $1 LIMIT $2)`, c.EvaluationsBefore},
		{`DELETE FROM core.monitor_signal_observations WHERE ctid IN (SELECT ctid FROM core.monitor_signal_observations WHERE recorded_at < $1 LIMIT $2)`, c.ObservationsBefore},
		{`DELETE FROM core.monitor_case_deliveries WHERE ctid IN (SELECT ctid FROM core.monitor_case_deliveries WHERE status <> 'pending' AND created_at < $1 LIMIT $2)`, c.DeliveriesBefore},
		{`DELETE FROM core.monitor_decision_count_changes WHERE ctid IN (SELECT ctid FROM core.monitor_decision_count_changes WHERE recorded_at < $1 LIMIT $2)`, c.DecisionChangesBefore},
		{`DELETE FROM core.monitor_replay_jobs WHERE ctid IN (SELECT ctid FROM core.monitor_replay_jobs WHERE expires_at < $1 AND status IN ('succeeded', 'failed', 'cancelled') LIMIT $2)`, c.ReplayJobsExpiredAt},
	} {
		if stmt.arg.IsZero() {
			continue
		}
		tag, err := r.db.Exec(ctx, stmt.sql, stmt.arg, batch)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
	}
	tenants, err := r.DecisionCountTenants(ctx, "", 10000)
	if err != nil {
		return total, err
	}
	for _, tenant := range tenants {
		tag, err := r.db.Exec(ctx, `DELETE FROM core.monitor_decision_counts WHERE tenant_id = $1 AND bucket_start < $2`, tenant, c.DecisionCountsBefore)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}
