package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// CapabilityTrainingExclusionsCaseEvents authorizes case-manager's
// training-state callback. It is service-only and granted to
// case-manager-service and case-manager-worker (platform-auth services.json).
const CapabilityTrainingExclusionsCaseEvents = "training-exclusions:case-events"

// ErrCaseTrainingStateUnavailable wraps failures that a later retry can
// overcome (connection loss, lock or statement timeout, serialization
// failure, overload). The handler returns 503 so the sender backs off without
// consuming the attempts of its whole batch.
var ErrCaseTrainingStateUnavailable = errors.New("case training state temporarily unavailable")

// CaseTrainingStateService receives case-manager training-state events and
// maintains open_case training exclusions (TRAINING_STATE_CONTRACT.md).
type CaseTrainingStateService struct {
	Store ports.CaseTrainingStateStore
	IDs   ports.IDGenerator
	Clock ports.Clock
}

// Apply validates and applies one event. idempotencyKey is the request's
// Idempotency-Key header (optional; when present it must equal event_id).
// Stale and duplicate events return Applied=false and no error.
func (s CaseTrainingStateService) Apply(ctx context.Context, event training.CaseTrainingEvent, idempotencyKey string) (training.CaseTrainingResult, error) {
	if err := event.Validate(); err != nil {
		return training.CaseTrainingResult{}, err
	}
	event = event.Normalize()
	if idempotencyKey != "" {
		key, err := uuid.Parse(strings.TrimSpace(idempotencyKey))
		if err != nil || key.String() != event.EventID {
			return training.CaseTrainingResult{}, training.Invalid("Idempotency-Key must equal event_id.")
		}
	}
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsService() || p.TenantID.String() != event.TenantID || !p.Can(CapabilityTrainingExclusionsCaseEvents) {
		return training.CaseTrainingResult{}, auth.Forbidden()
	}
	if s.Store == nil || s.IDs == nil || s.Clock == nil {
		return training.CaseTrainingResult{}, fmt.Errorf("case training state storage is not configured")
	}
	result, err := s.Store.Apply(ctx, event, p.Subject, func() string { return s.IDs.New().String() }, s.Clock.Now())
	if err != nil {
		if transientStoreError(ctx, err) {
			return training.CaseTrainingResult{}, fmt.Errorf("%w: %v", ErrCaseTrainingStateUnavailable, err)
		}
		return training.CaseTrainingResult{}, err
	}
	fields := []any{"tenant_id", event.TenantID, "decision_id", event.DecisionID, "case_id", event.CaseID, "event_id", event.EventID,
		"sequence", event.Sequence, "case_event", event.Event, "sender", p.Subject}
	switch {
	case !result.Applied:
		slog.Default().Debug("case training state ignored: not newer than the stored state", append(fields, "event", "case_training_state.stale")...)
	case !result.DecisionFound:
		// The contract says case-manager validated the decision, and decisions
		// are persisted before they can be linked, so this indicates a deleted
		// decision or a cross-service defect. The state is kept; nothing else
		// can be applied. Count with:
		// SELECT count(*) FROM core.case_training_states WHERE NOT decision_found
		slog.Default().Warn("case training state recorded for an unknown decision; no exclusion written",
			append(fields, "event", "case_training_state.decision_not_found", "effect", result.Effect, "change", result.Change, "exclusion_id", result.ExclusionID)...)
	default:
		slog.Default().Info("case training state applied",
			append(fields, "event", "case_training_state.applied", "effect", result.Effect, "change", result.Change, "exclusion_id", result.ExclusionID)...)
	}
	return result, nil
}

// transientStoreError reports database failures a retry can overcome.
func transientStoreError(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case strings.HasPrefix(pgErr.Code, "08"), // connection exception
			strings.HasPrefix(pgErr.Code, "53"),                                 // insufficient resources
			pgErr.Code == "40001",                                               // serialization_failure
			pgErr.Code == "40P01",                                               // deadlock_detected
			pgErr.Code == "55P03",                                               // lock_not_available (lock_timeout)
			pgErr.Code == "57014",                                               // query_canceled (statement_timeout)
			pgErr.Code == "57P01", pgErr.Code == "57P02", pgErr.Code == "57P03": // shutdown, cannot connect now
			return true
		}
		return false
	}
	var connectErr *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connectErr) || errors.As(err, &netErr) || pgconn.SafeToRetry(err) || pgconn.Timeout(err)
}
