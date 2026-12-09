package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/ports"
)

// MonitorSignalRepository implements ports.MonitorSignalRepository over the
// tables of migration 000017. Every statement is tenant-qualified and reads
// by primary key or a tenant-leading index.
type MonitorSignalRepository struct{ db queryable }

func (r MonitorSignalRepository) Receipt(ctx context.Context, tenant, delivery uuid.UUID) (*ports.MonitorReceipt, error) {
	item := ports.MonitorReceipt{TenantID: tenant, DeliveryID: delivery}
	err := r.db.QueryRow(ctx, `SELECT signal_id, sequence, event, payload_hash, case_id, created, received_at
 FROM case_manager.monitor_signal_receipts WHERE tenant_id=$1 AND delivery_id=$2`, tenant, delivery).
		Scan(&item.SignalID, &item.Sequence, &item.Event, &item.PayloadHash, &item.CaseID, &item.Created, &item.ReceivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &item, err
}

func (r MonitorSignalRepository) CreateReceipt(ctx context.Context, item ports.MonitorReceipt) error {
	_, err := r.db.Exec(ctx, `INSERT INTO case_manager.monitor_signal_receipts
 (tenant_id, delivery_id, signal_id, sequence, event, payload_hash, case_id, created, received_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		item.TenantID, item.DeliveryID, item.SignalID, item.Sequence, item.Event, item.PayloadHash, item.CaseID, item.Created, item.ReceivedAt)
	return err
}

func (r MonitorSignalRepository) Route(ctx context.Context, tenant, monitor uuid.UUID, group string) (*uuid.UUID, error) {
	var id uuid.UUID
	err := r.db.QueryRow(ctx, `SELECT case_id FROM case_manager.monitor_case_routes WHERE tenant_id=$1 AND monitor_id=$2 AND group_key=$3`,
		tenant, monitor, group).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &id, err
}

func (r MonitorSignalRepository) SetRoute(ctx context.Context, tenant, monitor uuid.UUID, group string, caseID uuid.UUID, at time.Time) error {
	_, err := r.db.Exec(ctx, `INSERT INTO case_manager.monitor_case_routes (tenant_id, monitor_id, group_key, case_id, updated_at)
 VALUES ($1,$2,$3,$4,$5) ON CONFLICT (tenant_id, monitor_id, group_key) DO UPDATE SET case_id=EXCLUDED.case_id, updated_at=EXCLUDED.updated_at`,
		tenant, monitor, group, caseID, at)
	return err
}

const monitorSignalColumns = `tenant_id, case_id, signal_id, monitor_id, monitor_name, group_key, group_field, severity, state, resolution,
 last_sequence, last_event, summary, evidence, first_window_start, last_window_end, windows_breached, opened_at, resolved_at, created_at, updated_at`

func scanMonitorSignal(row pgx.Row) (casepkg.MonitorSignal, error) {
	var m casepkg.MonitorSignal
	var evidence []byte
	err := row.Scan(&m.TenantID, &m.CaseID, &m.SignalID, &m.MonitorID, &m.MonitorName, &m.GroupKey, &m.GroupField, &m.Severity, &m.State,
		&m.Resolution, &m.LastSequence, &m.LastEvent, &m.Summary, &evidence, &m.FirstWindowStart, &m.LastWindowEnd, &m.WindowsBreached,
		&m.OpenedAt, &m.ResolvedAt, &m.CreatedAt, &m.UpdatedAt)
	m.Evidence = evidence
	return m, err
}

func (r MonitorSignalRepository) Attachment(ctx context.Context, tenant, caseID, signal uuid.UUID) (*casepkg.MonitorSignal, error) {
	m, err := scanMonitorSignal(r.db.QueryRow(ctx, `SELECT `+monitorSignalColumns+` FROM case_manager.case_monitor_signals
 WHERE tenant_id=$1 AND case_id=$2 AND signal_id=$3 FOR UPDATE`, tenant, caseID, signal))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

func (r MonitorSignalRepository) LatestCase(ctx context.Context, tenant, signal uuid.UUID) (*uuid.UUID, error) {
	var id uuid.UUID
	err := r.db.QueryRow(ctx, `SELECT case_id FROM case_manager.case_monitor_signals WHERE tenant_id=$1 AND signal_id=$2
 ORDER BY created_at DESC LIMIT 1`, tenant, signal).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &id, err
}

func (r MonitorSignalRepository) Upsert(ctx context.Context, m casepkg.MonitorSignal) error {
	_, err := r.db.Exec(ctx, `INSERT INTO case_manager.case_monitor_signals (`+monitorSignalColumns+`)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
 ON CONFLICT (tenant_id, case_id, signal_id) DO UPDATE SET monitor_name=EXCLUDED.monitor_name, severity=EXCLUDED.severity,
  state=EXCLUDED.state, resolution=EXCLUDED.resolution, last_sequence=EXCLUDED.last_sequence, last_event=EXCLUDED.last_event,
  summary=EXCLUDED.summary, evidence=EXCLUDED.evidence, last_window_end=EXCLUDED.last_window_end,
  windows_breached=EXCLUDED.windows_breached, resolved_at=EXCLUDED.resolved_at, updated_at=EXCLUDED.updated_at`,
		m.TenantID, m.CaseID, m.SignalID, m.MonitorID, m.MonitorName, m.GroupKey, m.GroupField, m.Severity, m.State, m.Resolution,
		m.LastSequence, m.LastEvent, m.Summary, []byte(m.Evidence), m.FirstWindowStart, m.LastWindowEnd, m.WindowsBreached, m.OpenedAt,
		m.ResolvedAt, m.CreatedAt, m.UpdatedAt)
	return err
}

func (r MonitorSignalRepository) ListByCase(ctx context.Context, tenant, caseID uuid.UUID, limit int) ([]casepkg.MonitorSignal, error) {
	rows, err := r.db.Query(ctx, `SELECT `+monitorSignalColumns+` FROM case_manager.case_monitor_signals
 WHERE tenant_id=$1 AND case_id=$2 ORDER BY created_at DESC, signal_id LIMIT $3`, tenant, caseID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []casepkg.MonitorSignal
	for rows.Next() {
		m, err := scanMonitorSignal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MonitorSignalPageSQL is a case's attached monitor signals, newest attachment
// first, keyset on (created_at, signal_id). Pinned plan:
// case_monitor_signals_case_created_idx (migration 000018), see
// documentation/monitor-query-plans.txt.
const MonitorSignalPageSQL = `SELECT ` + monitorSignalColumns + ` FROM case_manager.case_monitor_signals
 WHERE tenant_id=$1 AND case_id=$2 AND (created_at, signal_id) < ($3, $4)
 ORDER BY created_at DESC, signal_id DESC LIMIT $5`

// Page lists a case's attached signals (links kind monitor_signals).
func (r MonitorSignalRepository) Page(ctx context.Context, tenant, caseID uuid.UUID, before *casepkg.Cursor, limit int) (casepkg.LinkPage, error) {
	result := casepkg.LinkPage{Items: []json.RawMessage{}}
	at, id := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), uuid.Max
	if before != nil {
		at, id = before.At, before.ID
	}
	rows, err := r.db.Query(ctx, MonitorSignalPageSQL, tenant, caseID, at, id, limit+1)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	items, err := collectRows(rows, scanMonitorSignal)
	if err != nil {
		return result, err
	}
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		result.NextCursor = casepkg.Cursor{ID: last.SignalID, At: last.CreatedAt}.Encode()
	}
	for _, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, raw)
	}
	return result, nil
}

// MonitorSummariesSQL returns, for each listed case, its most recently updated
// attached signal and its attachment counts (total over at most
// MonitorSummaryCountCap+1 rows, to detect the cap; open over the
// MonitorSummaryCountCap most recently updated): two descents of
// case_monitor_signals_case_updated_idx (migration 000018) per case, bounded
// by the cap; one statement for a whole queue page. Pinned plan in
// documentation/monitor-query-plans.txt.
const MonitorSummariesSQL = `SELECT c.case_id, s.signal_id, s.monitor_id, s.monitor_name, s.group_field, s.group_key, s.severity, s.state,
  s.resolution, s.last_event, s.first_window_start, s.last_window_end, s.windows_breached,
  CASE WHEN jsonb_typeof(s.evidence->'observed')='number' THEN (s.evidence->>'observed')::float8 END,
  CASE WHEN jsonb_typeof(s.evidence->'expected')='number' THEN (s.evidence->>'expected')::float8 END,
  CASE WHEN jsonb_typeof(s.evidence->'threshold')='number' THEN (s.evidence->>'threshold')::float8 END,
  s.summary, s.updated_at, n.total, o.open
 FROM unnest($2::uuid[]) AS c(case_id)
 JOIN LATERAL (SELECT x.* FROM case_manager.case_monitor_signals x WHERE x.tenant_id=$1 AND x.case_id=c.case_id
   ORDER BY x.updated_at DESC, x.signal_id DESC LIMIT 1) s ON true
 CROSS JOIN LATERAL (SELECT count(*)::int AS total FROM (SELECT 1 FROM case_manager.case_monitor_signals x
   WHERE x.tenant_id=$1 AND x.case_id=c.case_id ORDER BY x.updated_at DESC, x.signal_id DESC LIMIT $3) y) n
 CROSS JOIN LATERAL (SELECT count(*) FILTER (WHERE y.state='open')::int AS open FROM (SELECT x.state FROM case_manager.case_monitor_signals x
   WHERE x.tenant_id=$1 AND x.case_id=c.case_id ORDER BY x.updated_at DESC, x.signal_id DESC LIMIT $3-1) y) o`

// Summaries reads the monitor summaries of the given cases in one statement.
func (r MonitorSignalRepository) Summaries(ctx context.Context, tenant uuid.UUID, caseIDs []uuid.UUID) (map[uuid.UUID]casepkg.MonitorSummary, error) {
	out := map[uuid.UUID]casepkg.MonitorSummary{}
	if len(caseIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(ctx, MonitorSummariesSQL, tenant, caseIDs, casepkg.MonitorSummaryCountCap+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var caseID uuid.UUID
		var m casepkg.MonitorSummary
		var total, open int
		if err := rows.Scan(&caseID, &m.SignalID, &m.MonitorID, &m.MonitorName, &m.GroupField, &m.GroupKey, &m.Severity, &m.State,
			&m.Resolution, &m.LastEvent, &m.FirstWindowStart, &m.LastWindowEnd, &m.WindowsBreached, &m.Observed, &m.Expected, &m.Threshold,
			&m.Summary, &m.UpdatedAt, &total, &open); err != nil {
			return nil, err
		}
		m.SignalsCapped = total > casepkg.MonitorSummaryCountCap
		m.Signals = min(total, casepkg.MonitorSummaryCountCap)
		m.OpenSignals = open
		out[caseID] = m
	}
	return out, rows.Err()
}
