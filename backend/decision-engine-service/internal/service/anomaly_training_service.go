package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Phase 5 (STATISTICAL_INTELLIGENCE_PLAN.md section 3.8): training settings,
// the training schedule, and the trainer's claim / heartbeat / complete
// protocol. None of it runs on the decision path.

// CapabilityDecisionsRead guards decision identifiers in the reviewer
// comparison (the disagreement sample names decisions and records).
const CapabilityDecisionsRead = "decisions:read"

// Bounds of the scheduler and the trainer protocol.
const (
	scheduleAliasPage   = 200
	reclaimBatch        = 200
	maxWorkerIDBytes    = 200
	maxOutcomeDetail    = 2000
	minLeaseSeconds     = 60
	maxLeaseSeconds     = 86_400
	defaultRetentionDay = 90
)

var reasonCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// --- settings ----------------------------------------------------------------

// effectiveSettings resolves defaults, then the tenant override, then the
// feature set override (featureSetID "" stops at the tenant level).
func (s AnomalyRegistryService) effectiveSettings(ctx context.Context, tenantID, featureSetID string) (anomaly.TrainingSettings, error) {
	settings := anomaly.DefaultTrainingSettings()
	scopes := []string{""}
	if featureSetID != "" {
		scopes = append(scopes, featureSetID)
	}
	for _, scope := range scopes {
		rec, found, err := s.Queries.GetSettings(ctx, tenantID, scope)
		if err != nil {
			return settings, err
		}
		if found {
			if settings, err = settings.ApplyOverrides(rec.Settings); err != nil {
				return settings, err
			}
		}
	}
	return settings, settings.Validate(s.limits())
}

// TrainingSettingsView is one scope's stored override and the settings in
// effect there.
type TrainingSettingsView struct {
	Scope        string                   `json:"scope"`
	FeatureSetID string                   `json:"feature_set_id,omitempty"`
	Overrides    json.RawMessage          `json:"overrides"`
	Revision     int64                    `json:"revision"`
	UpdatedAt    *time.Time               `json:"updated_at,omitempty"`
	UpdatedBy    string                   `json:"updated_by,omitempty"`
	Effective    anomaly.TrainingSettings `json:"effective"`
	Defaults     anomaly.TrainingSettings `json:"defaults"`
	// EffectiveError explains why the effective settings are invalid (a
	// tenant override made a feature-set override out of range); the
	// scheduler skips the scope until it is fixed.
	EffectiveError string `json:"effective_error,omitempty"`
}

// GetTrainingSettings returns the tenant scope (featureSetID "") or a
// feature set's scope.
func (s AnomalyRegistryService) GetTrainingSettings(ctx context.Context, tenantID, featureSetID string) (TrainingSettingsView, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return TrainingSettingsView{}, err
	}
	if featureSetID != "" {
		if err := requireUUID(featureSetID, "feature set id"); err != nil {
			return TrainingSettingsView{}, err
		}
		if _, err := s.Queries.GetFeatureSet(ctx, tenantID, featureSetID); err != nil {
			return TrainingSettingsView{}, err
		}
	}
	return s.settingsView(ctx, tenantID, featureSetID)
}

func (s AnomalyRegistryService) settingsView(ctx context.Context, tenantID, featureSetID string) (TrainingSettingsView, error) {
	view := TrainingSettingsView{Scope: "tenant", FeatureSetID: featureSetID, Overrides: json.RawMessage(`{}`), Defaults: anomaly.DefaultTrainingSettings()}
	if featureSetID != "" {
		view.Scope = "feature_set"
	}
	rec, found, err := s.Queries.GetSettings(ctx, tenantID, featureSetID)
	if err != nil {
		return view, err
	}
	if found {
		view.Overrides, view.Revision, view.UpdatedBy = rec.Settings, rec.Revision, rec.UpdatedBy
		at := rec.UpdatedAt
		view.UpdatedAt = &at
	}
	effective, err := s.effectiveSettings(ctx, tenantID, featureSetID)
	var domainErr *anomaly.Error
	switch {
	case errors.As(err, &domainErr):
		view.EffectiveError = domainErr.Message
	case err != nil:
		return view, err
	}
	view.Effective = effective
	return view, nil
}

// PutTrainingSettingsCommand replaces a scope's override document.
// ExpectedRevision is the revision read (0 when the scope had no override).
type PutTrainingSettingsCommand struct {
	Overrides        json.RawMessage `json:"overrides"`
	ExpectedRevision *int64          `json:"expected_revision"`
}

// PutTrainingSettings validates and stores a scope's overrides. A partial
// document overrides only the keys it names; unknown keys and values out of
// range are refused (invalid_request) against the process defaults, and a
// document valid on its own that would make a combined scope invalid is
// refused with training_settings_conflict naming that scope and its keys:
//   - a feature-set write is validated against the tenant override it
//     applies on top of (read under the lock); a document valid against the
//     defaults but not on top of the tenant override is a conflict with
//     the tenant scope;
//   - a tenant write is combined with every feature-set override of the
//     tenant (a keyset scan in pages of settingsConflictPage).
//
// The tenant's settings writes are serialized by a transaction-scoped
// advisory lock taken first (then the scope's row), so the scopes a write
// is checked against cannot change before it commits. Rows stored before
// this check may still combine invalidly; reads report that as
// effective_error and the scheduler skips the scope.
func (s AnomalyRegistryService) PutTrainingSettings(ctx context.Context, tenantID, featureSetID string, cmd PutTrainingSettingsCommand) (TrainingSettingsView, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return TrainingSettingsView{}, err
	}
	if cmd.ExpectedRevision == nil {
		return TrainingSettingsView{}, anomaly.Invalid("expected_revision is required (0 when the scope has no override yet)")
	}
	if featureSetID != "" {
		if err := requireUUID(featureSetID, "feature set id"); err != nil {
			return TrainingSettingsView{}, err
		}
		if _, err := s.Queries.GetFeatureSet(ctx, tenantID, featureSetID); err != nil {
			return TrainingSettingsView{}, err
		}
	}
	limits := s.limits()
	defaults := anomaly.DefaultTrainingSettings()
	// A tenant document applies on top of the defaults; check it before the
	// transaction. A feature-set document is checked against its real base
	// inside it.
	var normalized json.RawMessage
	if featureSetID == "" {
		if normalized, err = anomaly.NormalizeOverrides(defaults, cmd.Overrides, limits); err != nil {
			return TrainingSettingsView{}, err
		}
	}
	now := s.Clock.Now().UTC()
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if err := tx.LockTrainingSettings(ctx, tenantID); err != nil {
			return err
		}
		if featureSetID == "" {
			if err := s.tenantSettingsConflicts(ctx, tx, tenantID, normalized, limits); err != nil {
				return err
			}
		} else {
			base := defaults
			tenantRec, found, err := tx.GetSettingsForUpdate(ctx, tenantID, "")
			if err != nil {
				return err
			}
			if found {
				if base, err = defaults.ApplyOverrides(tenantRec.Settings); err != nil {
					return err
				}
			}
			var invalid error
			if normalized, invalid = anomaly.NormalizeOverrides(base, cmd.Overrides, limits); invalid != nil {
				if !found {
					return invalid
				}
				// Valid on the defaults but not on the tenant override: the
				// tenant scope is what it conflicts with.
				if _, alone := anomaly.NormalizeOverrides(defaults, cmd.Overrides, limits); alone != nil {
					return invalid
				}
				combined, err := base.ApplyOverrides(cmd.Overrides)
				if err != nil {
					return err
				}
				return anomaly.SettingsConflicts([]anomaly.SettingsConflict{anomaly.NewSettingsConflict("tenant", "", "", combined.Violations(limits))}, false)
			}
		}
		current, found, err := tx.GetSettingsForUpdate(ctx, tenantID, featureSetID)
		if err != nil {
			return err
		}
		revision := int64(0)
		id := s.IDs.New().String()
		if found {
			revision, id = current.Revision, current.ID
		}
		if *cmd.ExpectedRevision != revision {
			return anomaly.Conflict("training settings revision is %d, not %d", revision, *cmd.ExpectedRevision)
		}
		return tx.UpsertSettings(ctx, anomaly.SettingsRecord{TenantID: tenantID, ID: id, FeatureSetID: featureSetID, Settings: normalized,
			Revision: revision + 1, UpdatedAt: now, UpdatedBy: p.Subject})
	})
	if err != nil {
		return TrainingSettingsView{}, err
	}
	return s.settingsView(ctx, tenantID, featureSetID)
}

// settingsConflictPage is the keyset page size of the tenant write's scan
// over feature-set overrides.
const settingsConflictPage = 200

// tenantSettingsConflicts combines a tenant override with each of the
// tenant's feature-set overrides (keyset pages, under the settings lock)
// and refuses the write if any combination is out of range. A feature-set
// row that is invalid even without the new tenant override (stored before
// this check) does not block the write: only conflicts the write would
// introduce are refused.
func (s AnomalyRegistryService) tenantSettingsConflicts(ctx context.Context, tx ports.AnomalyRegistryTx, tenantID string, tenantOverrides []byte, limits anomaly.Limits) error {
	defaults := anomaly.DefaultTrainingSettings()
	base, err := defaults.ApplyOverrides(tenantOverrides)
	if err != nil {
		return err
	}
	var previous *anomaly.TrainingSettings
	if rec, found, err := tx.GetSettingsForUpdate(ctx, tenantID, ""); err != nil {
		return err
	} else if found {
		prev, err := defaults.ApplyOverrides(rec.Settings)
		if err != nil {
			return err
		}
		previous = &prev
	}
	var conflicts []anomaly.SettingsConflict
	after := ""
	for {
		page, err := tx.ListFeatureSetSettings(ctx, tenantID, after, settingsConflictPage)
		if err != nil {
			return err
		}
		for _, fs := range page {
			combined, err := base.ApplyOverrides(fs.Settings)
			if err != nil {
				return err
			}
			v := combined.Violations(limits)
			if len(v) == 0 {
				continue
			}
			if previous != nil {
				// Already invalid under the current tenant override: not
				// introduced by this write (reported as effective_error).
				if before, err := previous.ApplyOverrides(fs.Settings); err == nil && len(before.Violations(limits)) > 0 {
					continue
				}
			}
			if len(conflicts) == anomaly.MaxReportedSettingsConflicts {
				return anomaly.SettingsConflicts(conflicts, true)
			}
			conflicts = append(conflicts, anomaly.NewSettingsConflict("feature_set", fs.FeatureSetID, fs.FeatureSetName, v))
		}
		if len(page) < settingsConflictPage {
			break
		}
		after = page[len(page)-1].FeatureSetID
	}
	if len(conflicts) > 0 {
		return anomaly.SettingsConflicts(conflicts, false)
	}
	return nil
}

// --- alias training source -----------------------------------------------------

// AliasTrainingSourceCommand binds an alias to the feature set its
// candidates are trained on (null unbinds: no training is scheduled).
type AliasTrainingSourceCommand struct {
	FeatureSetID     *string `json:"feature_set_id"`
	ExpectedRevision *int64  `json:"expected_revision,omitempty"`
}

// SetAliasTrainingSource changes the alias's training source. A feature set
// feeds at most one alias, and must score the alias's object type.
func (s AnomalyRegistryService) SetAliasTrainingSource(ctx context.Context, tenantID, aliasName string, cmd AliasTrainingSourceCommand) (anomaly.Alias, error) {
	if _, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite)); err != nil {
		return anomaly.Alias{}, err
	}
	featureSetID := ""
	if cmd.FeatureSetID != nil {
		featureSetID = *cmd.FeatureSetID
		if err := requireUUID(featureSetID, "feature_set_id"); err != nil {
			return anomaly.Alias{}, err
		}
	}
	var set anomaly.FeatureSet
	if featureSetID != "" {
		var err error
		if set, err = s.Queries.GetFeatureSet(ctx, tenantID, featureSetID); err != nil {
			return anomaly.Alias{}, err
		}
	}
	now := s.Clock.Now().UTC()
	var out anomaly.Alias
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		alias, found, err := tx.GetAliasByNameForUpdate(ctx, tenantID, aliasName)
		if err != nil {
			return err
		}
		if !found {
			return anomaly.NotFound("alias not found")
		}
		if cmd.ExpectedRevision != nil && *cmd.ExpectedRevision != alias.Revision {
			return anomaly.Conflict("alias revision is %d, not %d", alias.Revision, *cmd.ExpectedRevision)
		}
		if featureSetID != "" {
			if set.ObjectType != alias.ObjectType {
				return anomaly.Invalid("feature set %q scores %q records but the alias is for %q", set.Name, set.ObjectType, alias.ObjectType)
			}
			if other, taken, err := tx.GetAliasByFeatureSetForUpdate(ctx, tenantID, featureSetID); err != nil {
				return err
			} else if taken && other.ID != alias.ID {
				return anomaly.Conflict("feature set %q already trains alias %q", set.Name, other.Name)
			}
		}
		if err := tx.SetAliasTrainingSource(ctx, tenantID, alias.ID, featureSetID, now); err != nil {
			return err
		}
		alias.FeatureSetID, alias.UpdatedAt = featureSetID, now
		out = alias
		return nil
	})
	if err != nil {
		return anomaly.Alias{}, err
	}
	s.refresh(ctx, tenantID)
	return out, nil
}

// --- schedule ------------------------------------------------------------------

// TrainingScheduleReport summarises one scheduler run.
type TrainingScheduleReport struct {
	AliasesScanned   int            `json:"aliases_scanned"`
	RequestsInserted int            `json:"requests_inserted"`
	LeasesReclaimed  int            `json:"leases_reclaimed"`
	LeasesFailed     int            `json:"leases_failed"`
	Failed           int            `json:"failed"`
	Skipped          map[string]int `json:"skipped"`
}

// RunTrainingSchedule is the periodic scheduler (River job
// anomaly_training_schedule). It first returns expired leases to pending
// (or fails them when their attempts are used up), then walks every alias
// with a training source and inserts a request for the newest active
// version of the source when:
//
//   - no candidate of the alias is still in shadow (a new candidate would
//     supersede it before the gate could judge it);
//   - the version's latest request is finished and at least
//     schedule.interval_hours old (pending/claimed requests block, and the
//     database allows at most one active request per tenant and version);
//   - the version logged at least training.min_rows vectors in the window
//     (a bounded count; the trainer re-checks after training exclusions and
//     completes "skipped" with below_minimum_rows).
//
// Each insert is its own short transaction; nothing is held across tenants.
func (s AnomalyRegistryService) RunTrainingSchedule(ctx context.Context) (TrainingScheduleReport, error) {
	report := TrainingScheduleReport{Skipped: map[string]int{}}
	if s.Promotion == nil {
		return report, errors.New("anomaly promotion reads are not configured")
	}
	now := s.Clock.Now().UTC()
	for {
		var changed []anomaly.TrainingRequest
		err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
			var err error
			changed, err = s.Store.InTx(store.RawTx()).ReclaimExpiredLeases(ctx, "", reclaimBatch)
			return err
		})
		if err != nil {
			return report, err
		}
		s.noteReclaimed(changed, &report)
		if len(changed) < reclaimBatch {
			break
		}
	}
	afterTenant, afterSet := "", ""
	var firstErr error
	for {
		aliases, err := s.Promotion.ListScheduleAliases(ctx, afterTenant, afterSet, scheduleAliasPage)
		if err != nil {
			return report, err
		}
		for _, alias := range aliases {
			report.AliasesScanned++
			reason, err := s.scheduleAlias(ctx, alias, now)
			if err != nil {
				// One alias's failure must not starve the others; the job
				// reports the first error and River retries it.
				report.Failed++
				slog.Default().Error("anomaly training schedule failed for alias", "tenant_id", alias.TenantID, "alias_id", alias.ID, "error", err)
				if firstErr == nil {
					firstErr = fmt.Errorf("schedule alias %s of tenant %s: %w", alias.ID, alias.TenantID, err)
				}
				continue
			}
			if reason == "" {
				report.RequestsInserted++
				s.Runtime.countTraining("scheduled", "inserted", 1)
			} else {
				report.Skipped[reason]++
				s.Runtime.countTraining("scheduled", reason, 1)
			}
		}
		if len(aliases) < scheduleAliasPage {
			return report, firstErr
		}
		last := aliases[len(aliases)-1]
		afterTenant, afterSet = last.TenantID, last.FeatureSetID
	}
}

func (s AnomalyRegistryService) noteReclaimed(changed []anomaly.TrainingRequest, report *TrainingScheduleReport) {
	for _, r := range changed {
		if r.Status == anomaly.TrainingRequestFailed {
			report.LeasesFailed++
			s.Runtime.countTraining("reclaim", "failed_lease_expired", 1)
			s.raise(anomaly.SignalEvent{TenantID: r.TenantID, Kind: anomaly.SignalTrainingRequestFailed, SubjectType: anomaly.SubjectFeatureSetVersion,
				SubjectID: r.FeatureSetVersionID, Detail: map[string]any{"training_request_id": r.ID, "reason": anomaly.TrainingReasonLeaseExpired,
					"attempts": r.Attempts}})
		} else {
			report.LeasesReclaimed++
			s.Runtime.countTraining("reclaim", "returned_to_pending", 1)
		}
	}
}

// raise queues a signal through the runtime's asynchronous writer (no-op
// without a runtime).
func (s AnomalyRegistryService) raise(e anomaly.SignalEvent) {
	if s.Runtime != nil {
		s.Runtime.Raise(e)
	}
}

// scheduleAlias returns "" when it inserted a request, else the skip reason.
func (s AnomalyRegistryService) scheduleAlias(ctx context.Context, alias anomaly.Alias, now time.Time) (string, error) {
	settings, err := s.effectiveSettings(ctx, alias.TenantID, alias.FeatureSetID)
	var domainErr *anomaly.Error
	if errors.As(err, &domainErr) {
		s.raise(anomaly.SignalEvent{TenantID: alias.TenantID, Kind: anomaly.SignalTrainingSettings, SubjectType: anomaly.SubjectAlias,
			SubjectID: alias.ID, Detail: map[string]any{"feature_set_id": alias.FeatureSetID, "error": domainErr.Message}})
		return "settings_invalid", nil
	}
	if err != nil {
		return "", err
	}
	shadowing, err := s.Promotion.HasShadowingCandidate(ctx, alias.TenantID, alias.ID)
	if err != nil {
		return "", err
	}
	if shadowing {
		return "candidate_in_shadow", nil
	}
	versions, err := s.Promotion.ActiveVersionsOfSet(ctx, alias.TenantID, alias.FeatureSetID)
	if err != nil {
		return "", err
	}
	if len(versions) == 0 {
		return "no_active_version", nil
	}
	version := versions[0] // newest first
	if version.ObjectType != alias.ObjectType {
		return "object_type_mismatch", nil
	}
	latest, found, err := s.Promotion.LatestTrainingRequest(ctx, alias.TenantID, version.ID)
	if err != nil {
		return "", err
	}
	if found {
		if latest.Status == anomaly.TrainingRequestPending || latest.Status == anomaly.TrainingRequestClaimed {
			return "request_active", nil
		}
		if now.Sub(latest.RequestedAt) < time.Duration(settings.Schedule.IntervalHours)*time.Hour {
			return "interval_not_elapsed", nil
		}
	}
	windowEnd := now.Truncate(time.Microsecond)
	windowStart := windowEnd.Add(-time.Duration(settings.Training.WindowDays) * 24 * time.Hour)
	rows, err := s.Promotion.CountLoggedRows(ctx, alias.TenantID, version.ID, windowStart, windowEnd, settings.Training.MinRows)
	if err != nil {
		return "", err
	}
	if rows < settings.Training.MinRows {
		return "below_minimum_rows", nil
	}
	approximate, err := s.Promotion.BackfillCovers(ctx, alias.TenantID, version.ID, windowStart, windowEnd)
	if err != nil {
		return "", err
	}
	params, err := json.Marshal(anomaly.TrainingParameters{WindowDays: settings.Training.WindowDays, MinRows: settings.Training.MinRows,
		MaxRows: settings.Training.MaxRows, Algorithm: settings.Algorithm, LeaseSeconds: settings.Training.LeaseSeconds})
	if err != nil {
		return "", err
	}
	req := anomaly.TrainingRequest{TenantID: alias.TenantID, ID: s.IDs.New().String(), FeatureSetVersionID: version.ID, AliasID: alias.ID,
		WindowStart: windowStart, WindowEnd: windowEnd, RequestedAt: now, RequestedBy: anomaly.SchedulerActor, Parameters: params,
		FirstModel: alias.ActiveModelID == "", Approximate: approximate, MaxAttempts: settings.Training.MaxAttempts}
	inserted := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		var err error
		inserted, err = s.Store.InTx(store.RawTx()).InsertTrainingRequest(ctx, req)
		return err
	})
	if err != nil {
		return "", err
	}
	if !inserted {
		return "request_active", nil
	}
	slog.Default().Info("anomaly training request scheduled", "tenant_id", alias.TenantID, "alias", alias.Name,
		"feature_set_version_id", version.ID, "training_request_id", req.ID, "first_model", req.FirstModel, "approximate", req.Approximate)
	return "", nil
}

// --- trainer protocol -------------------------------------------------------------

// TrainingAssignment is a claimed request with what the trainer needs to
// read the feature log: the version's content hash and features.
type TrainingAssignment struct {
	Request anomaly.TrainingRequest
	Version anomaly.FeatureSetVersion
}

// ClaimTrainingCommand claims the tenant's oldest pending request.
type ClaimTrainingCommand struct {
	WorkerID     string `json:"worker_id"`
	LeaseSeconds int    `json:"lease_seconds,omitempty"`
}

func validLease(seconds int) error {
	if seconds != 0 && (seconds < minLeaseSeconds || seconds > maxLeaseSeconds) {
		return anomaly.Invalid("lease_seconds must be %d to %d", minLeaseSeconds, maxLeaseSeconds)
	}
	return nil
}

// ClaimTrainingRequest leases the tenant's oldest pending training request
// to the calling trainer (FOR UPDATE SKIP LOCKED, so concurrent trainers
// never claim the same request). Expired leases of the tenant are reclaimed
// first. found is false when nothing is pending. The lock is released at
// commit: the trainer works without holding any database lock and proves
// ownership with the returned lease token.
func (s AnomalyRegistryService) ClaimTrainingRequest(ctx context.Context, tenantID string, cmd ClaimTrainingCommand) (TrainingAssignment, bool, error) {
	if _, err := s.service(ctx, tenantID); err != nil {
		return TrainingAssignment{}, false, err
	}
	cmd.WorkerID = strings.TrimSpace(cmd.WorkerID)
	if cmd.WorkerID == "" || len(cmd.WorkerID) > maxWorkerIDBytes {
		return TrainingAssignment{}, false, anomaly.Invalid("worker_id is required (at most %d bytes)", maxWorkerIDBytes)
	}
	if err := validLease(cmd.LeaseSeconds); err != nil {
		return TrainingAssignment{}, false, err
	}
	var claimed anomaly.TrainingRequest
	var found bool
	var changed []anomaly.TrainingRequest
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		var err error
		if changed, err = tx.ReclaimExpiredLeases(ctx, tenantID, reclaimBatch); err != nil {
			return err
		}
		claimed, found, err = tx.ClaimNextTrainingRequest(ctx, tenantID, cmd.WorkerID, s.IDs.New().String(), cmd.LeaseSeconds)
		return err
	})
	if err != nil {
		return TrainingAssignment{}, false, err
	}
	s.noteReclaimed(changed, &TrainingScheduleReport{})
	if !found {
		return TrainingAssignment{}, false, nil
	}
	version, err := s.Queries.GetFeatureSetVersion(ctx, tenantID, claimed.FeatureSetVersionID)
	if err != nil {
		return TrainingAssignment{}, false, err
	}
	return TrainingAssignment{Request: claimed, Version: version}, true, nil
}

// HeartbeatCommand extends a lease.
type HeartbeatCommand struct {
	LeaseToken   string `json:"lease_token"`
	LeaseSeconds int    `json:"lease_seconds,omitempty"`
}

func leaseLost(format string, args ...any) error {
	return &anomaly.Error{Code: anomaly.CodeLeaseLost, Message: fmt.Sprintf(format, args...)}
}

func requestFinished(r anomaly.TrainingRequest) error {
	return &anomaly.Error{Code: anomaly.CodeTrainingRequestFinished,
		Message: fmt.Sprintf("the training request already finished as %s; this lease is over", r.Status)}
}

// Lease rules (one definition for heartbeat, submit and complete). A lease
// token holds a training request while, under the request's row lock:
//
//   - the request's claim_token equals the token (claim issues a new token
//     per attempt; reclaim clears it, whether the request returns to pending
//     or is failed with lease_expired);
//   - the request is claimed; and
//   - now (the database clock, like every lease time) is before
//     claim_expires_at. An expired lease is lost even before
//     a reclaim runs: the queue view already offers the request to other
//     trainers, so nothing the old holder sends may land.
//
// A token that matches a request its own complete finished is not lost but
// over: training_request_finished (only an identical complete replays).
// Otherwise the answer is lease_lost.
func leaseHeld(r anomaly.TrainingRequest, token string, now time.Time) error {
	if r.ClaimToken == "" || subtle.ConstantTimeCompare([]byte(r.ClaimToken), []byte(token)) != 1 {
		return leaseLost("the lease token does not hold this training request (it was reclaimed, claimed again, failed by the engine, or never held with this token)")
	}
	switch r.Status {
	case anomaly.TrainingRequestClaimed:
	case anomaly.TrainingRequestCompleted, anomaly.TrainingRequestSkipped, anomaly.TrainingRequestFailed:
		return requestFinished(r)
	default:
		return leaseLost("the training request is %s; the lease is over", r.Status)
	}
	if r.ClaimExpiresAt == nil || !now.Before(*r.ClaimExpiresAt) {
		return leaseLost("the lease expired; the request may be reclaimed by another trainer")
	}
	return nil
}

// HeartbeatTrainingRequest extends the caller's lease from now. It follows
// the lease rules above: an expired lease cannot be revived.
func (s AnomalyRegistryService) HeartbeatTrainingRequest(ctx context.Context, tenantID, requestID string, cmd HeartbeatCommand) (anomaly.TrainingRequest, error) {
	if _, err := s.service(ctx, tenantID); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	if err := requireUUID(requestID, "training request id"); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	if err := requireUUID(cmd.LeaseToken, "lease_token"); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	if err := validLease(cmd.LeaseSeconds); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	var out anomaly.TrainingRequest
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		// The database clock is read with the row locked, so the check and
		// the extension see the same lease and the clock that claimed it.
		r, now, err := tx.GetTrainingRequestForUpdate(ctx, tenantID, requestID)
		if err != nil {
			return err
		}
		if err := leaseHeld(r, cmd.LeaseToken, now); err != nil {
			return err
		}
		seconds := cmd.LeaseSeconds
		if seconds == 0 {
			seconds = requestLeaseSeconds(r)
		}
		until := now.Add(time.Duration(seconds) * time.Second)
		if err := tx.ExtendLease(ctx, tenantID, requestID, until, now); err != nil {
			return err
		}
		r.ClaimExpiresAt, r.HeartbeatAt = &until, &now
		out = r
		return nil
	})
	return out, err
}

func requestLeaseSeconds(r anomaly.TrainingRequest) int {
	var p anomaly.TrainingParameters
	if err := json.Unmarshal(r.Parameters, &p); err != nil || p.LeaseSeconds < minLeaseSeconds || p.LeaseSeconds > maxLeaseSeconds {
		return anomaly.DefaultTrainingSettings().Training.LeaseSeconds
	}
	return p.LeaseSeconds
}

// CompleteTrainingCommand finishes a claimed request.
type CompleteTrainingCommand struct {
	LeaseToken   string `json:"lease_token"`
	Outcome      string `json:"outcome"`
	SubmissionID string `json:"submission_id,omitempty"`
	ReasonCode   string `json:"reason_code,omitempty"`
	Detail       string `json:"detail,omitempty"`
	RowsUsed     *int64 `json:"rows_used,omitempty"`
	RowsExcluded *int64 `json:"rows_excluded,omitempty"`
}

var trainingOutcomeStatus = map[string]string{
	anomaly.TrainingOutcomeSucceeded: anomaly.TrainingRequestCompleted,
	anomaly.TrainingOutcomeSkipped:   anomaly.TrainingRequestSkipped,
	anomaly.TrainingOutcomeFailed:    anomaly.TrainingRequestFailed,
}

// CompleteTrainingRequest records the trainer's outcome under the lease
// rules. "succeeded" requires submission_id to name a model submitted for
// this request that the engine accepted (parity passed):
// submission_not_found or submission_rejected otherwise. "skipped" and
// "failed" are refused with training_request_has_model when the request
// already has an accepted model. Once finished, a replay with the same token
// and the same outcome, reason and submission returns the finished request;
// anything else with that token is training_request_finished.
func (s AnomalyRegistryService) CompleteTrainingRequest(ctx context.Context, tenantID, requestID string, cmd CompleteTrainingCommand) (anomaly.TrainingRequest, error) {
	if _, err := s.service(ctx, tenantID); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	if err := requireUUID(requestID, "training request id"); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	if err := requireUUID(cmd.LeaseToken, "lease_token"); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	status, ok := trainingOutcomeStatus[cmd.Outcome]
	if !ok {
		return anomaly.TrainingRequest{}, anomaly.Invalid("outcome must be succeeded, skipped or failed")
	}
	cmd.Detail = strings.TrimSpace(cmd.Detail)
	if len(cmd.Detail) > maxOutcomeDetail {
		return anomaly.TrainingRequest{}, anomaly.Invalid("detail must be at most %d bytes", maxOutcomeDetail)
	}
	switch cmd.Outcome {
	case anomaly.TrainingOutcomeSucceeded:
		if err := requireUUID(cmd.SubmissionID, "submission_id"); err != nil {
			return anomaly.TrainingRequest{}, err
		}
		if cmd.ReasonCode != "" {
			return anomaly.TrainingRequest{}, anomaly.Invalid("reason_code is only accepted for skipped or failed")
		}
	default:
		if cmd.SubmissionID != "" {
			return anomaly.TrainingRequest{}, anomaly.Invalid("submission_id is only accepted for succeeded")
		}
		if !reasonCodePattern.MatchString(cmd.ReasonCode) {
			return anomaly.TrainingRequest{}, anomaly.Invalid("reason_code is required for %s and must match ^[a-z][a-z0-9_]{0,63}$", cmd.Outcome)
		}
	}
	for _, v := range []*int64{cmd.RowsUsed, cmd.RowsExcluded} {
		if v != nil && *v < 0 {
			return anomaly.TrainingRequest{}, anomaly.Invalid("rows_used and rows_excluded must not be negative")
		}
	}
	var out anomaly.TrainingRequest
	var failed, finished bool
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		// Locks: the training request row only (the submission is read, not
		// locked: its acceptance is immutable).
		r, now, err := tx.GetTrainingRequestForUpdate(ctx, tenantID, requestID)
		if err != nil {
			return err
		}
		modelID := ""
		if cmd.Outcome == anomaly.TrainingOutcomeSucceeded {
			m, found, err := tx.GetModelBySubmission(ctx, tenantID, cmd.SubmissionID)
			if err != nil {
				return err
			}
			if found && m.TrainingRequestID == requestID {
				modelID = m.ID
			}
			if held := leaseHeld(r, cmd.LeaseToken, now); held != nil {
				if isCode(held, anomaly.CodeTrainingRequestFinished) && r.Status == status && modelID == r.ResultModelID &&
					r.OutcomeCode == cmd.ReasonCode {
					out = r // idempotent replay
					return nil
				}
				return held
			}
			switch {
			case modelID == "":
				return &anomaly.Error{Code: anomaly.CodeSubmissionNotFound, Message: fmt.Sprintf(
					"submission %s is not stored for this training request; submit the artifact with Anomaly-Training-Request-Id first", cmd.SubmissionID)}
			case !m.Accepted():
				return &anomaly.Error{Code: anomaly.CodeSubmissionRejected, Message: fmt.Sprintf(
					"submission %s was rejected on submission (parity check failed); a rejected model cannot be a training result", cmd.SubmissionID)}
			}
		} else {
			if held := leaseHeld(r, cmd.LeaseToken, now); held != nil {
				if isCode(held, anomaly.CodeTrainingRequestFinished) && r.Status == status && r.ResultModelID == "" && r.OutcomeCode == cmd.ReasonCode {
					out = r // idempotent replay
					return nil
				}
				return held
			}
			// A request whose accepted model is stored (an earlier attempt
			// submitted it) can only succeed with it: the outcome must not
			// contradict a candidate already in shadow.
			accepted, found, err := tx.GetAcceptedModelOfTrainingRequest(ctx, tenantID, requestID)
			if err != nil {
				return err
			}
			if found {
				return submissionState(anomaly.CodeTrainingRequestHasModel, accepted,
					"training request %s has an accepted model (submission %s); complete succeeded with that submission", requestID, accepted.SubmissionID)
			}
		}
		r.Status, r.FinishedAt, r.ResultModelID, r.OutcomeCode, r.OutcomeDetail = status, &now, modelID, cmd.ReasonCode, cmd.Detail
		r.RowsUsed, r.RowsExcluded = cmd.RowsUsed, cmd.RowsExcluded
		if err := tx.FinishTrainingRequest(ctx, tenantID, r); err != nil {
			return err
		}
		finished = true
		if status == anomaly.TrainingRequestFailed {
			failed = true
			if err := tx.UpsertSignal(ctx, anomaly.SignalEvent{TenantID: tenantID, Kind: anomaly.SignalTrainingRequestFailed,
				SubjectType: anomaly.SubjectFeatureSetVersion, SubjectID: r.FeatureSetVersionID, At: now,
				Detail: map[string]any{"training_request_id": r.ID, "reason": cmd.ReasonCode, "detail": cmd.Detail}}); err != nil {
				return err
			}
		}
		out = r
		return nil
	})
	if err == nil && finished {
		s.Runtime.countTraining("completed", cmd.Outcome, 1) // replays are not counted
	}
	if err == nil && failed {
		slog.Default().Warn("anomaly training request failed", "tenant_id", tenantID, "training_request_id", requestID, "reason", cmd.ReasonCode)
	}
	return out, err
}

func isCode(err error, code string) bool {
	var e *anomaly.Error
	return errors.As(err, &e) && e.Code == code
}

// --- reads ------------------------------------------------------------------------

func (s AnomalyRegistryService) GetTrainingRequest(ctx context.Context, tenantID, id string) (anomaly.TrainingRequest, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	if err := requireUUID(id, "training request id"); err != nil {
		return anomaly.TrainingRequest{}, err
	}
	return s.Queries.GetTrainingRequest(ctx, tenantID, id)
}

func (s AnomalyRegistryService) ListTrainingRequests(ctx context.Context, tenantID, versionID string, page ports.AnomalyPage) ([]anomaly.TrainingRequest, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if err := requireUUID(versionID, "feature_set_version_id"); err != nil {
		return nil, "", err
	}
	return s.Queries.ListTrainingRequests(ctx, tenantID, versionID, page)
}
