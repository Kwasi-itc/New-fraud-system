package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Capabilities of the monitor API. They must be registered in the shared
// platform-auth catalog before the routes are served; see
// MonitorCapabilitiesRegistered.
const (
	// Read monitors, evaluations, signals and sources.
	CapabilityMonitorsRead = "monitors:read"
	// Author, enable, disable and archive monitors; run replays.
	CapabilityMonitorsWrite = "monitors:write"
)

// MonitorCapabilitiesRegistered reports whether the shared catalog knows the
// monitor capabilities (routes are served only when it does).
func MonitorCapabilitiesRegistered() bool {
	for _, c := range []string{CapabilityMonitorsRead, CapabilityMonitorsWrite} {
		if _, ok := auth.LookupCapability(c); !ok {
			return false
		}
	}
	return true
}

// Monitor API limits.
const (
	MaxMonitorsPerTenant   = 500
	MaxMonitorDescription  = 2000
	MaxReplayWindows       = 1000
	MaxReplaySeriesWindows = 500000
	// MaxReplayEvents bounds the events a replay job stores (paginated);
	// further events are counted in result.events_truncated.
	MaxReplayEvents          = 10000
	monitorSignalObservLimit = 200
	monitorSignalDeliveryLim = 100
	monitorSourceListLimit   = 500
)

// MonitorService implements the monitor authoring, read and replay API.
type MonitorService struct {
	Tx        ports.TransactionManager
	Store     ports.MonitorStore
	Source    ports.MonitorSourceReader
	IDs       ports.IDGenerator
	Clock     ports.Clock
	Evaluator MonitorWindowEvaluator
	// DecisionCountBackfill is how far back the decision-count aggregator
	// starts for a tenant's first decision_counts monitor.
	DecisionCountBackfill time.Duration
	// DecisionCountLag is the aggregator's lag (MONITOR_DECISION_COUNT_LAG):
	// a new cursor's commit-visibility feed starts that far ahead, so the
	// keyset backfill and the feed never both count a decision.
	DecisionCountLag time.Duration
	// Inboxes validates case routes at save time (nil: not validated, which
	// only tests use).
	Inboxes ports.MonitorInboxReader
	// Replays enqueues replay jobs; ReplayConfig limits them.
	Replays      MonitorReplayEnqueuer
	ReplayConfig MonitorReplayConfig
	// Metrics counts replay submissions (runtime-metrics "monitors"; nil: none).
	Metrics *MonitorMetrics
	// Capability overrides for tests (registered substitutes).
	ReadCapability  string
	WriteCapability string
}

func (s MonitorService) human(ctx context.Context, tenantID string, write bool) (auth.Principal, error) {
	c := pick(s.ReadCapability, CapabilityMonitorsRead)
	if write {
		c = pick(s.WriteCapability, CapabilityMonitorsWrite)
	}
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenantID || !p.Can(c) {
		return auth.Principal{}, auth.Forbidden()
	}
	return p, nil
}

func requireMonitorUUID(value, field string) error {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || id.String() != value {
		return monitor.Invalid("%s must be a nonzero lowercase UUID", field)
	}
	return nil
}

// requireMonitorUUIDField is requireMonitorUUID for a query or body field
// (the error carries the field path).
func requireMonitorUUIDField(value, path string) error {
	if err := requireMonitorUUID(value, path); err != nil {
		return monitor.InvalidField(path, monitor.FieldInvalid, "%s must be a nonzero lowercase UUID", path)
	}
	return nil
}

// MonitorView is a monitor with its evaluation state. OpenSignals and
// OpenOperationalSignals count its open detection and operational signals
// (list and detail reads; zero in authoring responses' fresh state).
type MonitorView struct {
	monitor.Monitor
	Enabled                bool          `json:"enabled"`
	State                  monitor.State `json:"state"`
	OpenSignals            int           `json:"open_signals"`
	OpenOperationalSignals int           `json:"open_operational_signals"`
}

func monitorView(w ports.MonitorWithState) MonitorView {
	return MonitorView{Monitor: w.Monitor, Enabled: w.State.Enabled, State: w.State}
}

// withOpenCounts fills the open-signal counts of a page of monitors with one
// bounded read.
func (s MonitorService) withOpenCounts(ctx context.Context, tenantID string, views []MonitorView) error {
	if len(views) == 0 {
		return nil
	}
	ids := make([]string, len(views))
	for i, v := range views {
		ids[i] = v.ID
	}
	counts, err := s.Store.OpenSignalCounts(ctx, tenantID, ids)
	if err != nil {
		return err
	}
	for i := range views {
		c := counts[views[i].ID]
		views[i].OpenSignals, views[i].OpenOperationalSignals = c.Detection, c.Operational
	}
	return nil
}

// MonitorCommand authors a monitor (create, or full replacement on update).
type MonitorCommand struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Severity    string       `json:"severity"`
	Spec        monitor.Spec `json:"spec"`
	// Enabled starts the monitor on create (default true).
	Enabled *bool `json:"enabled,omitempty"`
	// ExpectedVersion is required on update.
	ExpectedVersion int64 `json:"expected_version,omitempty"`
}

// prepareSpec normalises and validates a spec against its source. An
// omitted rollup population becomes defaultPopulation (create and dry run:
// all_activity; update: the stored monitor's). Field paths in its errors are
// relative to the spec.
func (s MonitorService) prepareSpec(ctx context.Context, tenantID string, spec *monitor.Spec, defaultPopulation string) error {
	spec.Normalize()
	spec.DefaultPopulation(defaultPopulation)
	info := monitor.SourceInfo{}
	if spec.Source.Type == monitor.SourceRollup {
		if id, err := uuid.Parse(spec.Source.RollupDefinitionID); err != nil || id == uuid.Nil || id.String() != spec.Source.RollupDefinitionID {
			return monitor.InvalidField("source.rollup_definition_id", monitor.FieldInvalid, "source.rollup_definition_id must be a nonzero lowercase UUID")
		}
		def, ok, err := s.Source.RollupDefinition(ctx, tenantID, spec.Source.RollupDefinitionID)
		if err != nil {
			return err
		}
		if ok {
			info = def.Info()
		}
	}
	return spec.Validate(info)
}

// prepareAuthoredSpec validates a spec being saved: the spec itself, then
// its case route against case-manager's inboxes (the inbox exists in the
// tenant, is active, and the author is a member or may access all cases).
// Deletion or deactivation after save is still handled at delivery.
func (s MonitorService) prepareAuthoredSpec(ctx context.Context, p auth.Principal, tenantID string, spec *monitor.Spec, defaultPopulation string) error {
	if err := s.prepareSpec(ctx, tenantID, spec, defaultPopulation); err != nil {
		return monitor.WithPathPrefix(err, "spec")
	}
	if spec.Case == nil || s.Inboxes == nil {
		return nil
	}
	inbox, err := s.Inboxes.Inbox(ctx, tenantID, spec.Case.InboxID, p.Subject)
	if err != nil {
		return err
	}
	const path = "spec.case.inbox_id"
	switch {
	case !inbox.Found:
		return monitor.InvalidField(path, monitor.FieldNotFound, "case.inbox_id does not name an inbox of this tenant")
	case !inbox.Active:
		return monitor.InvalidField(path, monitor.FieldInactive, "case.inbox_id names an inbox that is not active")
	case !inbox.Member && !p.Can("cases:access-all"):
		return monitor.InvalidField(path, monitor.FieldForbidden, "you are not a member of the inbox named by case.inbox_id")
	}
	return nil
}

func validateMonitorFields(cmd *MonitorCommand) error {
	cmd.Name = strings.TrimSpace(cmd.Name)
	if cmd.Name == "" {
		return monitor.InvalidField("name", monitor.FieldRequired, "name is required")
	}
	if !monitor.ValidName(cmd.Name) {
		return monitor.InvalidField("name", monitor.FieldInvalid, "name must match ^[a-z][a-z0-9_]{0,62}$")
	}
	if len(cmd.Description) > MaxMonitorDescription {
		return monitor.InvalidField("description", monitor.FieldTooLarge, "description must be at most %d bytes", MaxMonitorDescription)
	}
	if cmd.Severity == "" {
		cmd.Severity = "medium"
	}
	if !monitor.ValidSeverity(cmd.Severity) {
		return monitor.InvalidField("severity", monitor.FieldInvalid, "severity must be low, medium, high or critical")
	}
	return nil
}

// startState returns the state of a monitor that starts (or restarts)
// evaluating now: windows ending after now's aligned window are evaluated;
// history is the replay API's job.
func startState(m monitor.Monitor, now time.Time, enabled bool) monitor.State {
	w := m.Spec.Window
	watermark := w.AlignEnd(now)
	return monitor.State{TenantID: m.TenantID, MonitorID: m.ID, Enabled: enabled, SpecVersion: m.Version, Watermark: watermark,
		NextDueAt: watermark.Add(w.Step()).Add(w.Settle())}
}

// Create authors a monitor.
func (s MonitorService) Create(ctx context.Context, tenantID string, cmd MonitorCommand) (MonitorView, error) {
	p, err := s.human(ctx, tenantID, true)
	if err != nil {
		return MonitorView{}, err
	}
	if err := validateMonitorFields(&cmd); err != nil {
		return MonitorView{}, err
	}
	// Monitors are operational alarms: an omitted population counts all
	// activity, including records under training exclusion.
	if err := s.prepareAuthoredSpec(ctx, p, tenantID, &cmd.Spec, monitor.PopulationAllActivity); err != nil {
		return MonitorView{}, err
	}
	enabled := cmd.Enabled == nil || *cmd.Enabled
	now := s.Clock.Now().UTC()
	m := monitor.Monitor{TenantID: tenantID, ID: s.IDs.New().String(), Name: cmd.Name, Description: cmd.Description, Status: monitor.StatusEnabled,
		Severity: cmd.Severity, Spec: cmd.Spec, Version: 1, CreatedAt: now, CreatedBy: p.Subject, UpdatedAt: now, UpdatedBy: p.Subject}
	if !enabled {
		m.Status = monitor.StatusDisabled
	}
	state := startState(m, now, enabled)
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if err := tx.LockTenant(ctx, tenantID); err != nil {
			return err
		}
		n, err := tx.CountLive(ctx, tenantID)
		if err != nil {
			return err
		}
		if n >= MaxMonitorsPerTenant {
			return monitor.Conflict("monitor_limit", "a tenant may have at most %d monitors that are not archived", MaxMonitorsPerTenant)
		}
		taken, err := tx.NameTaken(ctx, tenantID, m.Name, "")
		if err != nil {
			return err
		}
		if taken {
			return monitor.Conflict("name_taken", "a monitor named %q already exists", m.Name)
		}
		if m.Spec.Source.Type == monitor.SourceDecisionCounts {
			if err := tx.EnsureDecisionCursor(ctx, tenantID, s.decisionCoverageStart(now), s.decisionFeedFrom(now), now); err != nil {
				return err
			}
		}
		return tx.InsertMonitor(ctx, m, state)
	})
	if err != nil {
		return MonitorView{}, err
	}
	return MonitorView{Monitor: m, Enabled: enabled, State: state}, nil
}

// decisionFeedFrom is where a new cursor's commit-visibility feed starts:
// lag ahead of now, so a decision created before it is read by the keyset
// backfill (which waits lag for its commit) and one created at or after it
// is captured by the trigger, which already sees the committed cursor (this
// assumes clock skew plus the cursor transaction's duration stay below lag).
func (s MonitorService) decisionFeedFrom(now time.Time) time.Time {
	lag := s.DecisionCountLag
	if lag <= 0 {
		lag = 5 * time.Minute
	}
	return now.Add(lag)
}

func (s MonitorService) decisionCoverageStart(now time.Time) time.Time {
	backfill := s.DecisionCountBackfill
	if backfill <= 0 {
		backfill = 14 * 24 * time.Hour
	}
	return now.Add(-backfill).Truncate(monitor.BucketMinutes * time.Minute)
}

// Update replaces a monitor's name, description, severity and spec. A spec
// change resets breach streaks and resolves open detection signals
// (resolution monitor_changed); evaluation continues from the watermark.
func (s MonitorService) Update(ctx context.Context, tenantID, monitorID string, cmd MonitorCommand) (MonitorView, error) {
	p, err := s.human(ctx, tenantID, true)
	if err != nil {
		return MonitorView{}, err
	}
	if err := requireMonitorUUID(monitorID, "monitor id"); err != nil {
		return MonitorView{}, err
	}
	if cmd.ExpectedVersion < 1 {
		return MonitorView{}, monitor.InvalidField("expected_version", monitor.FieldRequired, "expected_version is required")
	}
	if err := validateMonitorFields(&cmd); err != nil {
		return MonitorView{}, err
	}
	defaultPopulation, err := s.storedPopulation(ctx, tenantID, monitorID, cmd)
	if err != nil {
		return MonitorView{}, err
	}
	if err := s.prepareAuthoredSpec(ctx, p, tenantID, &cmd.Spec, defaultPopulation); err != nil {
		return MonitorView{}, err
	}
	newSpec, err := json.Marshal(cmd.Spec)
	if err != nil {
		return MonitorView{}, err
	}
	now := s.Clock.Now().UTC()
	var out MonitorView
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		m, state, err := tx.GetForUpdate(ctx, tenantID, monitorID)
		if err != nil {
			return err
		}
		if m.Status == monitor.StatusArchived {
			return monitor.Conflict("monitor_archived", "an archived monitor cannot be changed")
		}
		if m.Version != cmd.ExpectedVersion {
			return monitor.Conflict("version_conflict", "monitor is at version %d, not %d", m.Version, cmd.ExpectedVersion)
		}
		if m.Name != cmd.Name {
			taken, err := tx.NameTaken(ctx, tenantID, cmd.Name, m.ID)
			if err != nil {
				return err
			}
			if taken {
				return monitor.Conflict("name_taken", "a monitor named %q already exists", cmd.Name)
			}
		}
		oldSpec, err := json.Marshal(m.Spec)
		if err != nil {
			return err
		}
		specChanged := !bytes.Equal(oldSpec, newSpec)
		old := m
		m.Name, m.Description, m.Severity, m.Spec = cmd.Name, cmd.Description, cmd.Severity, cmd.Spec
		m.Version++
		m.UpdatedAt, m.UpdatedBy = now, p.Subject
		if err := tx.UpdateMonitor(ctx, m); err != nil {
			return err
		}
		state.SpecVersion = m.Version
		if specChanged {
			if err := s.resolveOpen(ctx, tx, old, monitor.ResolutionMonitorChanged, true, now); err != nil {
				return err
			}
			if err := tx.ResetStreaks(ctx, tenantID, monitorID); err != nil {
				return err
			}
			if old.Spec.Window.StepMinutes != m.Spec.Window.StepMinutes {
				// Re-align to the new step grid.
				state.Watermark = m.Spec.Window.AlignEnd(state.Watermark)
			}
			if m.Spec.Source.Type == monitor.SourceDecisionCounts {
				if err := tx.EnsureDecisionCursor(ctx, tenantID, s.decisionCoverageStart(now), s.decisionFeedFrom(now), now); err != nil {
					return err
				}
			}
		}
		state.NextDueAt = now
		if err := tx.UpdateState(ctx, state); err != nil {
			return err
		}
		out = MonitorView{Monitor: m, Enabled: state.Enabled, State: state}
		return nil
	})
	return out, err
}

// storedPopulation is the population an update keeps when its rollup spec
// omits one: the stored monitor's, so a client that predates the field never
// changes what a monitor counts by saving it. The stored monitor is read
// only when needed; its version must be the command's expected_version, and
// the transaction re-checks that version under the row lock, so the default
// comes from exactly the version being replaced. A stored decision_counts
// monitor that becomes a rollup monitor gets the create default.
func (s MonitorService) storedPopulation(ctx context.Context, tenantID, monitorID string, cmd MonitorCommand) (string, error) {
	if cmd.Spec.Source.Type != monitor.SourceRollup || cmd.Spec.Source.Population != "" {
		return monitor.PopulationAllActivity, nil // unused: no default is applied
	}
	w, err := s.Store.Get(ctx, tenantID, monitorID)
	if err != nil {
		return "", err
	}
	if w.Monitor.Version != cmd.ExpectedVersion {
		return "", monitor.Conflict("version_conflict", "monitor is at version %d, not %d", w.Monitor.Version, cmd.ExpectedVersion)
	}
	if w.Monitor.Spec.Source.Type != monitor.SourceRollup {
		return monitor.PopulationAllActivity, nil
	}
	return w.Monitor.Spec.Population(), nil
}

// resolveOpen resolves the monitor's open signals (detection only, or all)
// and queues a resolved case delivery for detection signals that were
// delivered.
func (s MonitorService) resolveOpen(ctx context.Context, tx ports.MonitorStoreTx, m monitor.Monitor, resolution string, detectionOnly bool,
	now time.Time) error {
	open, err := tx.OpenSignalsForUpdate(ctx, m.TenantID, m.ID)
	if err != nil {
		return err
	}
	var resolved []monitor.Signal
	var deliveries []monitor.Delivery
	for _, sig := range open {
		if detectionOnly && sig.Kind != monitor.SignalKindDetection {
			continue
		}
		at := now
		sig.State, sig.ResolvedAt, sig.Resolution = monitor.SignalStateResolved, &at, resolution
		if sig.Kind == monitor.SignalKindDetection && sig.DeliverySequence > 0 && m.Spec.Case != nil {
			sig.DeliverySequence++
			var ev MonitorEvidence
			if len(sig.Detail) > 0 {
				if err := json.Unmarshal(sig.Detail, &ev); err != nil {
					return err
				}
			}
			deliveries = append(deliveries, buildMonitorDelivery(m, sig, monitor.DeliveryResolved, ev, ev.GroupField, s.IDs.New().String(), now))
		}
		resolved = append(resolved, sig)
	}
	if err := tx.ResolveSignals(ctx, resolved); err != nil {
		return err
	}
	return tx.InsertDeliveries(ctx, deliveries)
}

// MonitorStatusCommand enables, disables or archives a monitor.
type MonitorStatusCommand struct {
	ExpectedVersion int64 `json:"expected_version"`
}

// Enable starts evaluating a disabled monitor from now (windows during the
// disabled period are not evaluated; use replay for them).
func (s MonitorService) Enable(ctx context.Context, tenantID, monitorID string, cmd MonitorStatusCommand) (MonitorView, error) {
	return s.setStatus(ctx, tenantID, monitorID, cmd, monitor.StatusEnabled)
}

// Disable stops evaluation and resolves open signals (monitor_disabled).
func (s MonitorService) Disable(ctx context.Context, tenantID, monitorID string, cmd MonitorStatusCommand) (MonitorView, error) {
	return s.setStatus(ctx, tenantID, monitorID, cmd, monitor.StatusDisabled)
}

// Archive stops evaluation for good, resolves open signals
// (monitor_archived) and frees the name. History is kept.
func (s MonitorService) Archive(ctx context.Context, tenantID, monitorID string, cmd MonitorStatusCommand) (MonitorView, error) {
	return s.setStatus(ctx, tenantID, monitorID, cmd, monitor.StatusArchived)
}

func (s MonitorService) setStatus(ctx context.Context, tenantID, monitorID string, cmd MonitorStatusCommand, status string) (MonitorView, error) {
	p, err := s.human(ctx, tenantID, true)
	if err != nil {
		return MonitorView{}, err
	}
	if err := requireMonitorUUID(monitorID, "monitor id"); err != nil {
		return MonitorView{}, err
	}
	if cmd.ExpectedVersion < 1 {
		return MonitorView{}, monitor.InvalidField("expected_version", monitor.FieldRequired, "expected_version is required")
	}
	now := s.Clock.Now().UTC()
	var out MonitorView
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		m, state, err := tx.GetForUpdate(ctx, tenantID, monitorID)
		if err != nil {
			return err
		}
		if m.Status == monitor.StatusArchived {
			return monitor.Conflict("monitor_archived", "an archived monitor cannot be changed")
		}
		if m.Version != cmd.ExpectedVersion {
			return monitor.Conflict("version_conflict", "monitor is at version %d, not %d", m.Version, cmd.ExpectedVersion)
		}
		if m.Status == status {
			out = MonitorView{Monitor: m, Enabled: state.Enabled, State: state}
			return nil
		}
		m.Status = status
		m.Version++
		m.UpdatedAt, m.UpdatedBy = now, p.Subject
		switch status {
		case monitor.StatusEnabled:
			if m.Spec.Source.Type == monitor.SourceDecisionCounts {
				if err := tx.EnsureDecisionCursor(ctx, tenantID, s.decisionCoverageStart(now), s.decisionFeedFrom(now), now); err != nil {
					return err
				}
			}
			if err := tx.ResetStreaks(ctx, tenantID, monitorID); err != nil {
				return err
			}
			state = startState(m, now, true)
		default:
			resolution := monitor.ResolutionMonitorDisabled
			if status == monitor.StatusArchived {
				resolution = monitor.ResolutionMonitorArchived
				at := now
				m.ArchivedAt = &at
			}
			if err := s.resolveOpen(ctx, tx, m, resolution, false, now); err != nil {
				return err
			}
			if err := tx.ResetStreaks(ctx, tenantID, monitorID); err != nil {
				return err
			}
			state.Enabled = false
			state.SpecVersion = m.Version
		}
		if err := tx.UpdateMonitor(ctx, m); err != nil {
			return err
		}
		state.TenantID, state.MonitorID = tenantID, monitorID
		if err := tx.UpdateState(ctx, state); err != nil {
			return err
		}
		out = MonitorView{Monitor: m, Enabled: state.Enabled, State: state}
		return nil
	})
	return out, err
}

// --- reads ---------------------------------------------------------------------

// Get returns a monitor.
func (s MonitorService) Get(ctx context.Context, tenantID, monitorID string) (MonitorView, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return MonitorView{}, err
	}
	if err := requireMonitorUUID(monitorID, "monitor id"); err != nil {
		return MonitorView{}, err
	}
	w, err := s.Store.Get(ctx, tenantID, monitorID)
	if err != nil {
		return MonitorView{}, err
	}
	out := []MonitorView{monitorView(w)}
	if err := s.withOpenCounts(ctx, tenantID, out); err != nil {
		return MonitorView{}, err
	}
	return out[0], nil
}

// List lists monitors by name (keyset).
func (s MonitorService) List(ctx context.Context, tenantID string, includeArchived bool, page ports.MonitorPage) ([]MonitorView, string, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return nil, "", err
	}
	items, next, err := s.Store.List(ctx, tenantID, includeArchived, page)
	if err != nil {
		return nil, "", err
	}
	out := make([]MonitorView, len(items))
	for i, w := range items {
		out[i] = monitorView(w)
	}
	if err := s.withOpenCounts(ctx, tenantID, out); err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// ListEvaluations lists a monitor's evaluated windows, newest first.
func (s MonitorService) ListEvaluations(ctx context.Context, tenantID, monitorID string, page ports.MonitorPage) ([]monitor.Evaluation, string, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return nil, "", err
	}
	if err := requireMonitorUUID(monitorID, "monitor id"); err != nil {
		return nil, "", err
	}
	if _, err := s.Store.Get(ctx, tenantID, monitorID); err != nil {
		return nil, "", err
	}
	return s.Store.ListEvaluations(ctx, tenantID, monitorID, page)
}

// ListSignals lists signals: one monitor's (newest opened first) or the
// tenant's (most recently updated first).
func (s MonitorService) ListSignals(ctx context.Context, tenantID string, filter ports.MonitorSignalFilter, page ports.MonitorPage) ([]monitor.Signal, string, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return nil, "", err
	}
	if filter.MonitorID != "" {
		check := requireMonitorUUID(filter.MonitorID, "monitor id")
		if filter.ByUpdated {
			check = requireMonitorUUIDField(filter.MonitorID, "monitor_id")
		}
		if check != nil {
			return nil, "", check
		}
	}
	switch filter.State {
	case "", monitor.SignalStateOpen, monitor.SignalStateResolved:
	default:
		return nil, "", monitor.InvalidField("state", monitor.FieldInvalid, "state must be open or resolved")
	}
	switch filter.Kind {
	case "", monitor.SignalKindDetection, monitor.SignalKindOperational:
	default:
		return nil, "", monitor.InvalidField("kind", monitor.FieldInvalid, "kind must be detection or operational")
	}
	return s.Store.ListSignals(ctx, tenantID, filter, page)
}

// MonitorOpenSignalSummaryCap bounds each count of the open-signal summary:
// a navigation badge needs "N" or "more than N", never an exact large
// count, and the read stays a bounded index-only scan (at most cap+1 index
// entries per kind).
const MonitorOpenSignalSummaryCap = 999

// SignalSummary returns the tenant's open detection and operational signal
// counts for navigation, each capped at MonitorOpenSignalSummaryCap.
func (s MonitorService) SignalSummary(ctx context.Context, tenantID string) (ports.MonitorOpenSummary, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return ports.MonitorOpenSummary{}, err
	}
	return s.Store.OpenSignalSummary(ctx, tenantID, MonitorOpenSignalSummaryCap)
}

// MonitorSignalDetail is a signal with its recorded windows and case
// deliveries.
type MonitorSignalDetail struct {
	monitor.Signal
	Observations []monitor.Observation `json:"observations"`
	Deliveries   []MonitorDeliveryView `json:"deliveries"`
}

// MonitorDeliveryView is a case delivery without its payload.
// FailureClass is the class of the latest failed attempt (transient,
// configuration or rejected; absent when none failed or once delivered).
// NextAttemptAt is when a pending row is next tried. Redrivable: the row
// needs attention (failed and not superseded, or pending after a failure)
// and POST .../deliveries/redrive would re-queue it.
type MonitorDeliveryView struct {
	ID            string     `json:"id"`
	Sequence      int        `json:"sequence"`
	Event         string     `json:"event"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"last_error"`
	CaseID        *string    `json:"case_id,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	DeliveredAt   *time.Time `json:"delivered_at,omitempty"`
	FailureClass  string     `json:"failure_class,omitempty"`
	ClassFailures int        `json:"class_failures"`
	FailingSince  *time.Time `json:"failing_since,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	SupersededAt  *time.Time `json:"superseded_at,omitempty"`
	Redrivable    bool       `json:"redrivable"`
	RedriveCount  int        `json:"redrive_count"`
	RedrivenAt    *time.Time `json:"redriven_at,omitempty"`
	RedrivenBy    string     `json:"redriven_by,omitempty"`
}

func monitorDeliveryView(d monitor.Delivery) MonitorDeliveryView {
	v := MonitorDeliveryView{ID: d.ID, Sequence: d.Sequence, Event: d.Event, Status: d.Status, Attempts: d.Attempts,
		LastError: d.LastError, CaseID: d.CaseID, CreatedAt: d.CreatedAt, DeliveredAt: d.DeliveredAt, FailureClass: d.FailureClass,
		ClassFailures: d.ClassFailures, FailingSince: d.FailingSince, SupersededAt: d.SupersededAt, RedriveCount: d.RedriveCount,
		RedrivenAt: d.RedrivenAt, RedrivenBy: d.RedrivenBy}
	if d.Status == monitor.DeliveryPending {
		at := d.AvailableAt
		v.NextAttemptAt = &at
	}
	v.Redrivable = d.FailureClass != "" && d.Status != monitor.DeliveryDelivered && d.SupersededAt == nil
	return v
}

// GetSignal returns a signal with its latest observations (at most 200) and
// deliveries (at most 100).
func (s MonitorService) GetSignal(ctx context.Context, tenantID, signalID string) (MonitorSignalDetail, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return MonitorSignalDetail{}, err
	}
	if err := requireMonitorUUID(signalID, "signal id"); err != nil {
		return MonitorSignalDetail{}, err
	}
	sig, err := s.Store.GetSignal(ctx, tenantID, signalID)
	if err != nil {
		return MonitorSignalDetail{}, err
	}
	obs, err := s.Store.ListObservations(ctx, tenantID, signalID, monitorSignalObservLimit)
	if err != nil {
		return MonitorSignalDetail{}, err
	}
	dels, err := s.Store.ListDeliveries(ctx, tenantID, signalID, monitorSignalDeliveryLim)
	if err != nil {
		return MonitorSignalDetail{}, err
	}
	out := MonitorSignalDetail{Signal: sig, Observations: obs, Deliveries: make([]MonitorDeliveryView, len(dels))}
	if out.Observations == nil {
		out.Observations = []monitor.Observation{}
	}
	for i, d := range dels {
		out.Deliveries[i] = monitorDeliveryView(d)
	}
	return out, nil
}

// MonitorSignalAsOf is a signal as it stood at a time (case evidence).
type MonitorSignalAsOf struct {
	AsOf                  time.Time             `json:"as_of"`
	Signal                monitor.Signal        `json:"signal"`
	Observations          []monitor.Observation `json:"observations"`
	ObservationsTruncated bool                  `json:"observations_truncated"`
}

// SignalAsOfForCase returns a signal as of asOf for case evidence. The
// caller has already authorised access to the case and its link to the
// signal (platformauth.CaseEvidence with owner "monitor"); the signal is
// read in the caller's tenant only.
func (s MonitorService) SignalAsOfForCase(ctx context.Context, tenantID, signalID string, asOf time.Time) (MonitorSignalAsOf, error) {
	if err := requireMonitorUUID(signalID, "signal id"); err != nil {
		return MonitorSignalAsOf{}, err
	}
	if asOf.IsZero() {
		asOf = s.Clock.Now().UTC()
	}
	got, err := s.Store.SignalAsOf(ctx, tenantID, signalID, asOf.UTC(), monitorSignalObservLimit)
	if err != nil {
		return MonitorSignalAsOf{}, err
	}
	out := MonitorSignalAsOf{AsOf: asOf.UTC(), Signal: got.Signal, Observations: got.Observations, ObservationsTruncated: got.ObservationsTruncated}
	if out.Observations == nil {
		out.Observations = []monitor.Observation{}
	}
	return out, nil
}

// MonitorSources lists what monitors can read.
type MonitorSources struct {
	Rollups        []monitor.RollupDefinition `json:"rollups"`
	DecisionCounts *monitor.DecisionCoverage  `json:"decision_counts"`
}

// Sources lists the tenant's rollup definitions (at most 500) and the
// decision-count coverage (null until a decision_counts monitor exists).
func (s MonitorService) Sources(ctx context.Context, tenantID string) (MonitorSources, error) {
	if _, err := s.human(ctx, tenantID, false); err != nil {
		return MonitorSources{}, err
	}
	defs, err := s.Source.ListRollupDefinitions(ctx, tenantID, monitorSourceListLimit)
	if err != nil {
		return MonitorSources{}, err
	}
	out := MonitorSources{Rollups: defs}
	if out.Rollups == nil {
		out.Rollups = []monitor.RollupDefinition{}
	}
	cov, ok, err := s.Source.DecisionCoverage(ctx, tenantID)
	if err != nil {
		return MonitorSources{}, err
	}
	if ok {
		out.DecisionCounts = &cov
	}
	return out, nil
}

// IsMonitorError reports whether err is a monitor validation or state error.
func IsMonitorError(err error) (*monitor.Error, bool) {
	var me *monitor.Error
	if errors.As(err, &me) {
		return me, true
	}
	return nil, false
}
