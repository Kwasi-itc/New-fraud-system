package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// Approximate backfill (plan section 3.8, first model): a new feature set
// version has no logged vectors from before it was created, so its first
// model would wait a full training window. The backfill replays the
// version's features over historical decisions so a first, approximate
// model can be trained earlier.
//
// It is implemented only where it is correct:
//
//   - every feature must be replayable: a pure function of the trigger
//     record's own fields and the evaluation time (asteval.FeatureNotReplayable).
//     A feature reading mutable state (lists, tags, risk signals, profiles,
//     seen values, aggregates, GeoIP files, related records) would see
//     today's state, not the state at decision time (look-ahead), so such a
//     version is refused;
//   - the inputs are the request fields stored on each decision
//     (core.decisions.request_body.fields) and its created_at as the
//     evaluation time; only decisions whose data-model revision the version
//     is bound to are replayed;
//   - one vector per request: decisions of one multi-scenario request (same
//     object id and fields within backfillDedupeWindow) are logged once.
//
// Rows are written with backfilled = true and models trained on a window
// containing them are marked approximate. The runner is resumable (keyset
// cursor on (created_at, id) stored after each batch) and bounded (batch
// size, batches per run). It never runs on the decision path.

const backfillDedupeWindow = 5 * time.Second

// Backfill skip reasons (rows_skipped keys).
const (
	backfillSkipNoFields        = "no_fields"
	backfillSkipRevisionUnbound = "revision_not_bound"
	backfillSkipDuplicate       = "duplicate_request"
	backfillSkipFeatureError    = "feature_error"
)

func (s AnomalyRegistryService) retentionDays() int {
	if s.FeatureLogRetentionDays > 0 {
		return s.FeatureLogRetentionDays
	}
	return defaultRetentionDay
}

// CreateBackfill queues the approximate backfill of an active version. The
// window ends when the version was created (live logging covers the rest)
// and starts training.window_days earlier, but not before the feature-log
// retention (older partitions would be dropped again).
func (s AnomalyRegistryService) CreateBackfill(ctx context.Context, tenantID, versionID string) (anomaly.Backfill, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return anomaly.Backfill{}, err
	}
	if err := requireUUID(versionID, "feature set version id"); err != nil {
		return anomaly.Backfill{}, err
	}
	version, err := s.Queries.GetFeatureSetVersion(ctx, tenantID, versionID)
	if err != nil {
		return anomaly.Backfill{}, err
	}
	if !anomaly.FeatureSetStatusActive(version.Status) {
		return anomaly.Backfill{}, anomaly.Conflict("the version is %s; only a collecting or serving version is backfilled", version.Status)
	}
	var blocked []string
	for _, f := range version.Features {
		if fns := asteval.FeatureNotReplayable(f.Expression); len(fns) > 0 {
			blocked = append(blocked, fmt.Sprintf("%s (%s)", f.Name, strings.Join(fns, ", ")))
		}
	}
	if len(blocked) > 0 {
		return anomaly.Backfill{}, anomaly.Invalid("the version cannot be backfilled without look-ahead: features %s read state that may have changed since the decision", strings.Join(blocked, "; "))
	}
	settings, err := s.effectiveSettings(ctx, tenantID, version.FeatureSetID)
	if err != nil {
		return anomaly.Backfill{}, err
	}
	now := s.Clock.Now().UTC()
	end := version.CreatedAt.UTC().Truncate(time.Microsecond)
	start := end.Add(-time.Duration(settings.Training.WindowDays) * 24 * time.Hour)
	// Partitions are dropped whole once older than the retention; the first
	// kept day starts retention-1 days before today.
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if floor := today.AddDate(0, 0, -(s.retentionDays() - 1)); start.Before(floor) {
		start = floor
	}
	if !start.Before(end) {
		return anomaly.Backfill{}, anomaly.Invalid("nothing to backfill: the version was created before the feature-log retention window")
	}
	b := anomaly.Backfill{TenantID: tenantID, ID: s.IDs.New().String(), FeatureSetVersionID: versionID, Status: anomaly.BackfillPending,
		WindowStart: start, WindowEnd: end, RowsSkipped: map[string]int64{}, RequestedAt: now, RequestedBy: p.Subject, UpdatedAt: now}
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		return s.Store.InTx(store.RawTx()).InsertBackfill(ctx, b)
	})
	if err != nil {
		return anomaly.Backfill{}, err
	}
	return b, nil
}

func (s AnomalyRegistryService) GetBackfill(ctx context.Context, tenantID, id string) (anomaly.Backfill, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.Backfill{}, err
	}
	if err := requireUUID(id, "backfill id"); err != nil {
		return anomaly.Backfill{}, err
	}
	return s.Queries.GetBackfill(ctx, tenantID, id)
}

func (s AnomalyRegistryService) ListBackfills(ctx context.Context, tenantID, versionID string, page ports.AnomalyPage) ([]anomaly.Backfill, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if err := requireUUID(versionID, "feature set version id"); err != nil {
		return nil, "", err
	}
	return s.Queries.ListBackfills(ctx, tenantID, versionID, page)
}

// BackfillReport summarises one runner invocation.
type BackfillReport struct {
	BackfillID string `json:"backfill_id,omitempty"`
	Batches    int    `json:"batches"`
	Scanned    int64  `json:"scanned"`
	Written    int64  `json:"written"`
	Status     string `json:"status,omitempty"`
}

// RunBackfill advances the oldest queued backfill by at most maxBatches
// batches of batchSize decisions (River job anomaly_feature_backfill). Each
// batch reads decisions without a transaction, replays the features in
// memory, then writes the rows and the cursor in one short transaction
// that holds the backfill row with SKIP LOCKED (a concurrent runner simply
// stops) and re-checks the cursor.
func (s AnomalyRegistryService) RunBackfill(ctx context.Context, batchSize, maxBatches int) (BackfillReport, error) {
	var report BackfillReport
	if s.Promotion == nil || s.Partitions == nil {
		return report, errors.New("anomaly backfill is not configured")
	}
	b, found, err := s.Promotion.NextBackfill(ctx)
	if err != nil || !found {
		return report, err
	}
	report.BackfillID = b.ID
	version, err := s.Queries.GetFeatureSetVersion(ctx, b.TenantID, b.FeatureSetVersionID)
	if err != nil {
		return report, err
	}
	if !anomaly.FeatureSetStatusActive(version.Status) {
		return report, s.finishBackfill(ctx, b, anomaly.BackfillFailed, "the version became "+version.Status+"; backfill stopped")
	}
	if b.Status == anomaly.BackfillPending {
		if _, err := s.Partitions.EnsureFeatureLogPartitionRange(ctx, b.WindowStart, b.WindowEnd); err != nil {
			return report, fmt.Errorf("create backfill partitions: %w", err)
		}
		started := false
		now := s.Clock.Now().UTC()
		err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
			tx := s.Store.InTx(store.RawTx())
			cur, ok, err := tx.GetBackfillForUpdate(ctx, b.TenantID, b.ID, true)
			if err != nil || !ok || cur.Status != anomaly.BackfillPending {
				return err
			}
			cur.Status, cur.StartedAt, cur.UpdatedAt = anomaly.BackfillRunning, &now, now
			started = true
			b = cur
			return tx.UpdateBackfill(ctx, cur)
		})
		if err != nil || !started {
			return report, err
		}
	}
	model, err := s.tenantModel(ctx, b.TenantID)
	if err != nil {
		return report, err
	}
	dedupe := map[string]time.Time{}
	for report.Batches < maxBatches {
		// The initial position (window_start, nil uuid) precedes every
		// decision created at or after window_start.
		cursorAt, cursorID := b.WindowStart, ""
		if b.CursorCreatedAt != nil {
			cursorAt, cursorID = *b.CursorCreatedAt, b.CursorDecisionID
		}
		decisions, err := s.Promotion.BackfillDecisions(ctx, b.TenantID, cursorAt, cursorID, b.WindowEnd, batchSize)
		if err != nil {
			return report, err
		}
		rows, skipped, scanned := s.replayBackfillBatch(ctx, version, &model, decisions, dedupe)
		now := s.Clock.Now().UTC()
		advanced := false
		err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
			tx := s.Store.InTx(store.RawTx())
			cur, ok, err := tx.GetBackfillForUpdate(ctx, b.TenantID, b.ID, true)
			if err != nil || !ok || cur.Status != anomaly.BackfillRunning || cur.CursorDecisionID != b.CursorDecisionID {
				return err // another runner holds or advanced it: stop
			}
			written, err := tx.WriteBackfillRows(ctx, rows)
			if err != nil {
				return err
			}
			cur.DecisionsScanned += scanned
			cur.RowsWritten += written
			for k, v := range skipped {
				cur.RowsSkipped[k] += v
			}
			if len(decisions) > 0 {
				last := decisions[len(decisions)-1]
				at := last.CreatedAt
				cur.CursorCreatedAt, cur.CursorDecisionID = &at, last.ID
			}
			if len(decisions) < batchSize {
				cur.Status, cur.FinishedAt = anomaly.BackfillCompleted, &now
			}
			cur.UpdatedAt = now
			if err := tx.UpdateBackfill(ctx, cur); err != nil {
				return err
			}
			report.Written += written
			b, advanced = cur, true
			return nil
		})
		if err != nil {
			return report, err
		}
		if !advanced {
			break
		}
		report.Batches++
		report.Scanned += scanned
		if b.Status != anomaly.BackfillRunning {
			slog.Default().Info("anomaly feature backfill completed", "tenant_id", b.TenantID, "backfill_id", b.ID,
				"rows_written", b.RowsWritten, "decisions_scanned", b.DecisionsScanned, "rows_skipped", b.RowsSkipped)
			break
		}
	}
	report.Status = b.Status
	return report, nil
}

func (s AnomalyRegistryService) finishBackfill(ctx context.Context, b anomaly.Backfill, status, message string) error {
	now := s.Clock.Now().UTC()
	return s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		cur, ok, err := tx.GetBackfillForUpdate(ctx, b.TenantID, b.ID, true)
		if err != nil || !ok || (cur.Status != anomaly.BackfillPending && cur.Status != anomaly.BackfillRunning) {
			return err
		}
		cur.Status, cur.FinishedAt, cur.Error, cur.UpdatedAt = status, &now, message, now
		return tx.UpdateBackfill(ctx, cur)
	})
}

// replayBackfillBatch evaluates the version's features over one batch of
// decisions. scanned counts the decisions of the version's object type.
func (s AnomalyRegistryService) replayBackfillBatch(ctx context.Context, version anomaly.FeatureSetVersion, model *ports.TenantModel,
	decisions []ports.AnomalyBackfillDecision, dedupe map[string]time.Time) ([]anomaly.LogRow, map[string]int64, int64) {
	skipped := map[string]int64{}
	var rows []anomaly.LogRow
	var scanned int64
	for _, d := range decisions {
		if d.ObjectType != version.ObjectType {
			continue
		}
		scanned++
		if !d.HasFields {
			skipped[backfillSkipNoFields]++
			continue
		}
		if !version.BoundTo(d.ModelRevision) {
			skipped[backfillSkipRevisionUnbound]++
			continue
		}
		key := d.ObjectID + "\x00" + canonicalFields(d.Fields)
		if last, ok := dedupe[key]; ok && d.CreatedAt.Sub(last) < backfillDedupeWindow {
			skipped[backfillSkipDuplicate]++
			continue
		}
		dedupe[key] = d.CreatedAt
		rt := asteval.Runtime{TenantID: version.TenantID, ObjectID: d.ObjectID, ObjectType: d.ObjectType, Fields: d.Fields,
			Now: d.CreatedAt, Model: model}
		values := make([]*float64, len(version.Features))
		failed := false
		for i, f := range version.Features {
			raw, err := asteval.EvaluateFeature(ctx, f.Expression, rt)
			var encoded float64
			var missing bool
			if err == nil {
				encoded, missing, err = anomaly.EncodeValue(f, raw)
			}
			if err != nil {
				failed = true
				break
			}
			if !missing {
				v := encoded
				values[i] = &v
			}
		}
		if failed {
			skipped[backfillSkipFeatureError]++
			continue
		}
		rows = append(rows, anomaly.LogRow{TenantID: version.TenantID, FeatureSetVersionID: version.ID, EvaluatedAt: d.CreatedAt,
			DecisionID: d.ID, ObjectType: d.ObjectType, ObjectID: d.ObjectID, ModelRevision: d.ModelRevision, Values: values})
	}
	// Bound the dedupe memory to the window.
	if len(decisions) > 0 {
		horizon := decisions[len(decisions)-1].CreatedAt.Add(-backfillDedupeWindow)
		for k, at := range dedupe {
			if at.Before(horizon) {
				delete(dedupe, k)
			}
		}
	}
	return rows, skipped, scanned
}

// canonicalFields is a stable encoding of request fields (json.Marshal
// sorts map keys).
func canonicalFields(fields map[string]any) string {
	raw, err := json.Marshal(fields)
	if err != nil {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return strings.Join(keys, ",")
	}
	return string(raw)
}
