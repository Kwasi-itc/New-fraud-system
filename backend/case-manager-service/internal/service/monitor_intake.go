package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/access"
	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/ports"
)

// MonitorSignalInput is the monitor-signal intake contract, version 1
// (INTAKE_CONTRACT.md, "Monitor signals"). The decision engine sends one
// event per delivery id; retries carry the identical body.
type MonitorSignalInput struct {
	Version    int                  `json:"version"`
	DeliveryID uuid.UUID            `json:"delivery_id"`
	TenantID   uuid.UUID            `json:"tenant_id"`
	Event      string               `json:"event"`
	Sequence   int                  `json:"sequence"`
	Monitor    MonitorSignalMonitor `json:"monitor"`
	Signal     MonitorSignalState   `json:"signal"`
	Evidence   json.RawMessage      `json:"evidence"`
	Case       MonitorSignalCase    `json:"case"`
	Links      map[string]string    `json:"links"`
}

// MonitorSignalMonitor identifies the monitor.
type MonitorSignalMonitor struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Version  int64     `json:"version"`
	Severity string    `json:"severity"`
}

// MonitorSignalState is the signal's state at the event.
type MonitorSignalState struct {
	ID               uuid.UUID  `json:"id"`
	State            string     `json:"state"`
	GroupKey         string     `json:"group_key"`
	GroupField       string     `json:"group_field"`
	OpenedAt         time.Time  `json:"opened_at"`
	FirstWindowStart *time.Time `json:"first_window_start"`
	LastWindowEnd    *time.Time `json:"last_window_end"`
	WindowsBreached  int        `json:"windows_breached"`
	PeakObserved     *float64   `json:"peak_observed"`
	ResolvedAt       *time.Time `json:"resolved_at"`
	Resolution       string     `json:"resolution"`
}

// MonitorSignalCase routes a new case.
type MonitorSignalCase struct {
	InboxID uuid.UUID `json:"inbox_id"`
	Title   string    `json:"title"`
}

// MonitorSignalResult is the intake answer.
type MonitorSignalResult struct {
	CaseID  *uuid.UUID `json:"case_id"`
	Created bool       `json:"created"`
}

const maxMonitorEvidence = 32 << 10

func (in MonitorSignalInput) validate() error {
	if in.Version != 1 {
		return casepkg.Invalid("unsupported monitor signal version")
	}
	if err := requireIDs(in.TenantID, in.DeliveryID, in.Monitor.ID, in.Signal.ID); err != nil {
		return err
	}
	switch in.Event {
	case "opened", "updated":
		if in.Signal.State != "open" {
			return casepkg.Invalid("opened and updated events carry an open signal")
		}
		if err := requireIDs(in.Case.InboxID); err != nil {
			return err
		}
		title := strings.TrimSpace(in.Case.Title)
		if title == "" || len(title) > 500 || !utf8.ValidString(title) {
			return casepkg.Invalid("case.title must be 1 to 500 bytes of text")
		}
	case "resolved":
		if in.Signal.State != "resolved" {
			return casepkg.Invalid("resolved events carry a resolved signal")
		}
	default:
		return casepkg.Invalid("event must be opened, updated or resolved")
	}
	if in.Sequence < 1 {
		return casepkg.Invalid("sequence must be at least 1")
	}
	if in.Event == "opened" && in.Sequence != 1 {
		return casepkg.Invalid("an opened event has sequence 1")
	}
	name := strings.TrimSpace(in.Monitor.Name)
	if name == "" || len(name) > 200 {
		return casepkg.Invalid("monitor.name must be 1 to 200 bytes")
	}
	if len(in.Signal.GroupKey) > 1024 || !utf8.ValidString(in.Signal.GroupKey) || len(in.Signal.GroupField) > 200 {
		return casepkg.Invalid("signal.group_key must be at most 1024 bytes of text")
	}
	if len(in.Monitor.Severity) > 32 || len(in.Signal.Resolution) > 64 {
		return casepkg.Invalid("monitor.severity or signal.resolution is too long")
	}
	if in.Signal.OpenedAt.IsZero() {
		return casepkg.Invalid("signal.opened_at is required")
	}
	if len(in.Evidence) == 0 || len(in.Evidence) > maxMonitorEvidence || !json.Valid(in.Evidence) || in.Evidence[0] != '{' {
		return casepkg.Invalid("evidence must be a JSON object of at most 32 KiB")
	}
	return nil
}

func (in MonitorSignalInput) summary() string {
	var ev struct {
		Summary string `json:"summary"`
	}
	_ = json.Unmarshal(in.Evidence, &ev)
	s := strings.TrimSpace(ev.Summary)
	for len(s) > 1000 {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

// ReceiveMonitorSignal applies one monitor-signal event:
//
//   - opened/updated attach the signal to the case routed for its (monitor,
//     group) while that case is not closed; otherwise a new monitor case is
//     created in case.inbox_id and the route moves to it. Exactly one case per
//     monitor and group is open at a time, and re-firing after a case was
//     closed opens a new case.
//   - resolved appends a note to the case the signal is attached to (even a
//     closed one) and never creates or closes a case.
//
// Deliveries are idempotent by delivery_id (a different body for a known id
// is 409); events older than the case's latest sequence for the signal are
// recorded but change nothing. Events are serialized per (monitor, group).
func (s CaseService) ReceiveMonitorSignal(ctx context.Context, in MonitorSignalInput) (MonitorSignalResult, error) {
	if err := access.Integration(ctx, in.TenantID); err != nil {
		return MonitorSignalResult{}, err
	}
	if err := in.validate(); err != nil {
		return MonitorSignalResult{}, err
	}
	data, err := json.Marshal(in)
	if err != nil {
		return MonitorSignalResult{}, err
	}
	digest := sha256.Sum256(data)
	hash := hex.EncodeToString(digest[:])
	return transact(ctx, s, func(tx CaseService) (MonitorSignalResult, error) {
		tenant := in.TenantID
		if err := tx.intake.Lock(ctx, tenant, "monitor", in.Monitor.ID.String()+"\x1f"+in.Signal.GroupKey); err != nil {
			return MonitorSignalResult{}, err
		}
		receipt, err := tx.monitors.Receipt(ctx, tenant, in.DeliveryID)
		if err != nil {
			return MonitorSignalResult{}, err
		}
		if receipt != nil {
			if receipt.PayloadHash != hash {
				return MonitorSignalResult{}, casepkg.ErrConflict
			}
			return MonitorSignalResult{CaseID: receipt.CaseID, Created: receipt.Created}, nil
		}
		var result MonitorSignalResult
		if in.Event == "resolved" {
			result, err = tx.resolveMonitorSignal(ctx, in)
		} else {
			result, err = tx.attachMonitorSignal(ctx, in)
		}
		if err != nil {
			return MonitorSignalResult{}, err
		}
		err = tx.monitors.CreateReceipt(ctx, ports.MonitorReceipt{TenantID: tenant, DeliveryID: in.DeliveryID, SignalID: in.Signal.ID,
			Sequence: in.Sequence, Event: in.Event, PayloadHash: hash, CaseID: result.CaseID, Created: result.Created, ReceivedAt: tx.clock.Now()})
		return result, err
	})
}

// attachMonitorSignal handles opened and updated events. The caller holds the
// (monitor, group) intake lock.
func (s CaseService) attachMonitorSignal(ctx context.Context, in MonitorSignalInput) (MonitorSignalResult, error) {
	tenant := in.TenantID
	now := s.clock.Now()
	var target *casepkg.Case
	routed, err := s.monitors.Route(ctx, tenant, in.Monitor.ID, in.Signal.GroupKey)
	if err != nil {
		return MonitorSignalResult{}, err
	}
	if routed != nil {
		item, err := s.caseForMutation(ctx, tenant, *routed, nil)
		if err != nil {
			return MonitorSignalResult{}, err
		}
		if item.Status != casepkg.StatusClosed {
			target = &item
		}
	}
	created := false
	if target == nil {
		item, err := s.createCase(ctx, CreateCaseInput{TenantID: tenant, InboxID: in.Case.InboxID, Name: strings.TrimSpace(in.Case.Title),
			Type: casepkg.TypeMonitor}, nil)
		if err != nil {
			return MonitorSignalResult{}, err
		}
		if err := s.monitors.SetRoute(ctx, tenant, in.Monitor.ID, in.Signal.GroupKey, item.ID, now); err != nil {
			return MonitorSignalResult{}, err
		}
		target, created = &item, true
	}
	changed, err := s.applyMonitorSignal(ctx, target.ID, in, now)
	if err != nil {
		return MonitorSignalResult{}, err
	}
	if changed {
		eventType := "monitor_signal_" + in.Event
		if _, err := s.events.Create(ctx, newEvent(s.ids.New(), tenant, target.ID, nil, eventType, in.summary(), in.Signal.ID.String(),
			"monitor_signal", in.Signal.State, "", now)); err != nil {
			return MonitorSignalResult{}, err
		}
	}
	id := target.ID
	return MonitorSignalResult{CaseID: &id, Created: created}, nil
}

// resolveMonitorSignal handles resolved events: it updates the signal on the
// case it is attached to and appends a note; the case lifecycle is left to
// investigators.
func (s CaseService) resolveMonitorSignal(ctx context.Context, in MonitorSignalInput) (MonitorSignalResult, error) {
	tenant := in.TenantID
	now := s.clock.Now()
	caseID, err := s.monitors.LatestCase(ctx, tenant, in.Signal.ID)
	if err != nil {
		return MonitorSignalResult{}, err
	}
	if caseID == nil {
		// The signal never reached a case (for example its opened delivery
		// failed permanently): there is nothing to note.
		return MonitorSignalResult{}, nil
	}
	// Lock the case row (closed cases included) before writing to it.
	if _, err := s.cases.Lock(ctx, tenant, *caseID); err != nil {
		return MonitorSignalResult{}, err
	}
	changed, err := s.applyMonitorSignal(ctx, *caseID, in, now)
	if err != nil {
		return MonitorSignalResult{}, err
	}
	if changed {
		note := in.summary()
		if in.Signal.Resolution != "" {
			note = strings.TrimSpace("Resolved (" + in.Signal.Resolution + "). " + note)
		}
		if _, err := s.events.Create(ctx, newEvent(s.ids.New(), tenant, *caseID, nil, "monitor_signal_resolved", note, in.Signal.ID.String(),
			"monitor_signal", "resolved", "open", now)); err != nil {
			return MonitorSignalResult{}, err
		}
	}
	return MonitorSignalResult{CaseID: caseID}, nil
}

// applyMonitorSignal stores the event's state on the case unless the case
// already holds a later event of the signal. It reports whether it changed.
func (s CaseService) applyMonitorSignal(ctx context.Context, caseID uuid.UUID, in MonitorSignalInput, now time.Time) (bool, error) {
	current, err := s.monitors.Attachment(ctx, in.TenantID, caseID, in.Signal.ID)
	if err != nil {
		return false, err
	}
	if current != nil && current.LastSequence >= in.Sequence {
		return false, nil
	}
	item := casepkg.MonitorSignal{TenantID: in.TenantID, CaseID: caseID, SignalID: in.Signal.ID, MonitorID: in.Monitor.ID,
		MonitorName: strings.TrimSpace(in.Monitor.Name), GroupKey: in.Signal.GroupKey, GroupField: in.Signal.GroupField,
		Severity: in.Monitor.Severity, State: in.Signal.State, Resolution: in.Signal.Resolution, LastSequence: in.Sequence,
		LastEvent: in.Event, Summary: in.summary(), Evidence: in.Evidence, FirstWindowStart: in.Signal.FirstWindowStart,
		LastWindowEnd: in.Signal.LastWindowEnd, WindowsBreached: in.Signal.WindowsBreached, OpenedAt: in.Signal.OpenedAt,
		ResolvedAt: in.Signal.ResolvedAt, CreatedAt: now, UpdatedAt: now}
	if current != nil {
		item.CreatedAt = current.CreatedAt
	}
	return true, s.monitors.Upsert(ctx, item)
}
