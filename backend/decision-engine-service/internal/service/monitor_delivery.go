package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/monitor"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Case delivery (README "Monitors", "Case delivery"). Failures are
// classified (monitor.DeliveryFailure*) and retried on a schedule per class:
//
//   - transient: 10 s, doubling, at most 30 minutes apart; failed after
//     DeliveryMaxAttempts consecutive transient failures;
//   - configuration: MonitorDeliveryConfigSchedule (1 m up to 6 h apart)
//     until DeliveryConfigRetryWindow (72 h) after the streak's first
//     failure, so a fixed configuration heals by itself;
//   - rejected: failed at once.
//
// Whatever the class, automatic retries stop MonitorDeliveryMaxRetryAge
// after the row was created or last re-driven. Failed rows (and pending rows
// in a back-off) can be re-driven by a human (MonitorService.Redrive*).

// DefaultMonitorDeliveryConfigRetryWindow is the default
// MONITOR_DELIVERY_CONFIG_RETRY_WINDOW.
const DefaultMonitorDeliveryConfigRetryWindow = 72 * time.Hour

// MonitorDeliveryMaxRetryAge stops automatic retries of a row this long
// after it was created or last re-driven, whatever its failure classes.
const MonitorDeliveryMaxRetryAge = 7 * 24 * time.Hour

// MonitorDeliveryConfigSchedule is the delay before the n-th retry after
// consecutive configuration failures (the last entry repeats).
var MonitorDeliveryConfigSchedule = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour,
	2 * time.Hour, 4 * time.Hour, 6 * time.Hour}

const (
	monitorTransientBackoffBase time.Duration = 10 * time.Second
	monitorTransientBackoffMax  time.Duration = 30 * time.Minute
)

// Re-drive limits.
const (
	// MonitorSignalRedriveLimit bounds the deliveries one signal re-drive
	// considers (a signal's attention set is far smaller in practice).
	MonitorSignalRedriveLimit = 100
	// MonitorRedriveMaxLimit bounds a monitor-wide re-drive (the default);
	// requests may ask for less.
	MonitorRedriveMaxLimit = 200
)

// DeliverCaseSignals claims due outbox rows and posts them to case-manager
// (River periodic job monitor_case_delivery). The claim commits before the
// network call; no database lock is held while posting. A configuration
// failure or a failed row opens (or refreshes) the monitor's
// case_delivery_failed signal; after the batch, each monitor that had a
// delivery succeed resolves that signal if nothing needs attention any more.
func (e MonitorEngine) DeliverCaseSignals(ctx context.Context) (int, error) {
	now := e.Clock.Now().UTC()
	claimed, err := e.Store.ClaimDeliveries(ctx, now, e.Config.DeliveryLease, e.Config.DeliveryBatch)
	if err != nil {
		return 0, err
	}
	type monitorKey struct{ tenant, monitor string }
	succeeded := map[monitorKey]bool{}
	var order []monitorKey
	delivered := 0
	for _, d := range claimed {
		res := e.deliver(ctx, d)
		if err := e.Store.CompleteDelivery(ctx, d, res); err != nil {
			return delivered, err
		}
		if res.Delivered {
			delivered++
			k := monitorKey{d.TenantID, d.MonitorID}
			if !succeeded[k] {
				succeeded[k] = true
				order = append(order, k)
			}
			continue
		}
		if res.Failed || res.Class == monitor.DeliveryFailureConfiguration {
			e.raiseDeliveryFailed(ctx, d, res)
		}
	}
	for _, k := range order {
		if _, err := e.Store.ResolveCaseDeliveryFailed(ctx, k.tenant, k.monitor, e.Clock.Now().UTC()); err != nil {
			// The next successful delivery of the monitor retries the check.
			e.logger().Warn("resolve case_delivery_failed signal", "tenant_id", k.tenant, "monitor_id", k.monitor, "error", err)
		}
	}
	return delivered, nil
}

func (e MonitorEngine) raiseDeliveryFailed(ctx context.Context, d monitor.Delivery, res ports.MonitorDeliveryResult) {
	at := e.Clock.Now().UTC()
	sig := monitor.Signal{TenantID: d.TenantID, ID: e.IDs.New().String(), MonitorID: d.MonitorID, Kind: monitor.SignalKindOperational,
		Code: monitor.SignalCodeCaseDeliveryFailed, State: monitor.SignalStateOpen, Severity: "high", OpenedAt: at, UpdatedAt: at}
	detail := map[string]any{"delivery_id": d.ID, "signal_id": d.SignalID, "event": d.Event, "sequence": d.Sequence, "error": res.Error,
		"failure_class": res.Class, "retrying": !res.Failed}
	if !res.Failed {
		detail["next_attempt_at"] = res.RetryAt
	}
	sig.Detail, _ = json.Marshal(detail)
	if err := e.Store.RaiseOperational(ctx, sig); err != nil {
		e.logger().Warn("raise case_delivery_failed signal", "tenant_id", d.TenantID, "monitor_id", d.MonitorID, "error", err)
	}
}

func (e MonitorEngine) deliver(ctx context.Context, d monitor.Delivery) ports.MonitorDeliveryResult {
	now := e.Clock.Now().UTC()
	if e.Intake == nil {
		return monitorDeliveryRetry(e.Config, d, monitor.DeliveryFailureConfiguration,
			"monitor case intake is not configured (MONITOR_CASE_INTAKE_URL)", now)
	}
	res, err := e.Intake.DeliverMonitorSignal(ctx, d.TenantID, d.Payload)
	if err == nil {
		return ports.MonitorDeliveryResult{Delivered: true, CaseID: res.CaseID, CompletedAt: e.Clock.Now().UTC()}
	}
	class := monitor.DeliveryFailureTransient
	var ie *ports.MonitorCaseIntakeError
	if errors.As(err, &ie) && ie.Class != "" {
		class = ie.Class
	}
	return monitorDeliveryRetry(e.Config, d, class, err.Error(), e.Clock.Now().UTC())
}

// monitorDeliveryRetry applies the retry schedule to a failed attempt of d
// (d.Attempts already counts it).
func monitorDeliveryRetry(cfg MonitorEngineConfig, d monitor.Delivery, class, msg string, now time.Time) ports.MonitorDeliveryResult {
	streak, since := 1, now
	if d.FailureClass == class && d.FailingSince != nil {
		streak, since = d.ClassFailures+1, d.FailingSince.UTC()
	}
	res := ports.MonitorDeliveryResult{Class: class, ClassFailures: streak, FailingSince: since, Error: msg, CompletedAt: now}
	base := d.CreatedAt
	if d.RedrivenAt != nil {
		base = *d.RedrivenAt
	}
	window := cfg.DeliveryConfigRetryWindow
	if window <= 0 {
		window = DefaultMonitorDeliveryConfigRetryWindow
	}
	var delay time.Duration
	switch class {
	case monitor.DeliveryFailureRejected:
		res.Failed = true
	case monitor.DeliveryFailureConfiguration:
		delay = MonitorDeliveryConfigSchedule[min(streak-1, len(MonitorDeliveryConfigSchedule)-1)]
		res.Failed = now.Sub(since) >= window
	default:
		delay = monitorTransientBackoffBase << min(streak-1, 10)
		if delay > monitorTransientBackoffMax {
			delay = monitorTransientBackoffMax
		}
		res.Failed = streak >= max(cfg.DeliveryMaxAttempts, 1)
	}
	if !res.Failed && now.Sub(base) >= MonitorDeliveryMaxRetryAge {
		res.Failed = true
	}
	if !res.Failed {
		res.RetryAt = now.Add(delay)
	}
	return res
}

// --- re-drive (API) ------------------------------------------------------------

// MonitorRedriveCommand is the optional body of a monitor-wide re-drive.
type MonitorRedriveCommand struct {
	// Limit caps the deliveries considered (1..MonitorRedriveMaxLimit,
	// default MonitorRedriveMaxLimit).
	Limit *int `json:"limit,omitempty"`
}

// RedriveSignalDeliveries re-queues a signal's deliveries that need
// attention (failed and not superseded, or pending in a failure back-off):
// they become due now with a fresh failure streak, keeping their delivery id
// and payload, so case-manager's receipt (tenant_id, delivery_id) answers a
// repeat of an event it already applied. Requires monitors:write.
func (s MonitorService) RedriveSignalDeliveries(ctx context.Context, tenantID, signalID string) (ports.MonitorRedriveResult, error) {
	p, err := s.human(ctx, tenantID, true)
	if err != nil {
		return ports.MonitorRedriveResult{}, err
	}
	if err := requireMonitorUUID(signalID, "signal id"); err != nil {
		return ports.MonitorRedriveResult{}, err
	}
	sig, err := s.Store.GetSignal(ctx, tenantID, signalID)
	if err != nil {
		return ports.MonitorRedriveResult{}, err
	}
	return s.Store.RedriveDeliveries(ctx, ports.MonitorRedriveRequest{TenantID: tenantID, MonitorID: sig.MonitorID, SignalID: signalID,
		Scope: ports.MonitorRedriveSignal, Limit: MonitorSignalRedriveLimit, AuditID: s.IDs.New().String(), Actor: p.Subject,
		At: s.Clock.Now().UTC()})
}

// RedriveMonitorDeliveries re-queues, oldest first, at most limit of the
// monitor's deliveries that need attention (see RedriveSignalDeliveries);
// truncated reports that more remain. Requires monitors:write.
func (s MonitorService) RedriveMonitorDeliveries(ctx context.Context, tenantID, monitorID string, cmd MonitorRedriveCommand) (ports.MonitorRedriveResult, error) {
	p, err := s.human(ctx, tenantID, true)
	if err != nil {
		return ports.MonitorRedriveResult{}, err
	}
	if err := requireMonitorUUID(monitorID, "monitor id"); err != nil {
		return ports.MonitorRedriveResult{}, err
	}
	limit := MonitorRedriveMaxLimit
	if cmd.Limit != nil {
		if *cmd.Limit < 1 || *cmd.Limit > MonitorRedriveMaxLimit {
			return ports.MonitorRedriveResult{}, monitor.InvalidField("limit", monitor.FieldOutOfRange, "limit must be between 1 and %d", MonitorRedriveMaxLimit)
		}
		limit = *cmd.Limit
	}
	if _, err := s.Store.Get(ctx, tenantID, monitorID); err != nil {
		return ports.MonitorRedriveResult{}, err
	}
	return s.Store.RedriveDeliveries(ctx, ports.MonitorRedriveRequest{TenantID: tenantID, MonitorID: monitorID, Scope: ports.MonitorRedriveMonitor,
		Limit: limit, AuditID: s.IDs.New().String(), Actor: p.Subject, At: s.Clock.Now().UTC()})
}
