package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/observability"
	store "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/store/postgres"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

// Training-state callback contract (TRAINING_STATE_CONTRACT.md).
const (
	TrainingStateQueue         = "case_training_state"
	TrainingStatePath          = "/internal/case-training-state"
	TrainingStateAudience      = "urn:fraud:decision-engine-service"
	TrainingStateCapability    = "training-exclusions:case-events"
	TrainingStateSchemaVersion = 1
	DefaultTrainingStateBatch  = 20
)

// TrainingStatePayload is the exact request body sent to the decision engine.
type TrainingStatePayload struct {
	SchemaVersion int       `json:"schema_version"`
	EventID       uuid.UUID `json:"event_id"`
	TenantID      uuid.UUID `json:"tenant_id"`
	CaseID        uuid.UUID `json:"case_id"`
	DecisionID    uuid.UUID `json:"decision_id"`
	Sequence      int64     `json:"sequence"`
	Event         string    `json:"event"`
	CaseStatus    *string   `json:"case_status"`
	Outcome       *string   `json:"outcome"`
	OccurredAt    time.Time `json:"occurred_at"`
}

func NewTrainingStatePayload(e store.TrainingStateEvent) TrainingStatePayload {
	return TrainingStatePayload{SchemaVersion: TrainingStateSchemaVersion, EventID: e.ID, TenantID: e.TenantID, CaseID: e.CaseID, DecisionID: e.DecisionID,
		Sequence: e.Sequence, Event: e.Event, CaseStatus: e.CaseStatus, Outcome: e.Outcome, OccurredAt: e.OccurredAt.UTC()}
}

// TrainingStateDeliverer is the dedicated lane delivering training-state events
// to the decision engine with a signed service token. It never holds database
// locks across the network call: rows are leased by a committed claim and
// settled by token-fenced single-row updates.
type TrainingStateDeliverer struct {
	Store   store.TrainingStateStore
	BaseURL string // empty disables delivery; events remain pending
	Signer  *platformauth.Signer
	Client  *http.Client
	Timeout time.Duration
	Batch   int
	Limit   int // maximum events attempted per run
	Logger  *slog.Logger
}

func (d *TrainingStateDeliverer) Enabled() bool { return d != nil && d.BaseURL != "" }

func (d *TrainingStateDeliverer) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// ValidateTrainingStateURL accepts an absolute HTTP(S) base URL without
// credentials, query or fragment. Empty means disabled.
func ValidateTrainingStateURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return fmt.Errorf("TRAINING_STATE_DECISION_ENGINE_URL must be an absolute HTTP(S) base URL without credentials, query or fragment")
	}
	return nil
}

func (d *TrainingStateDeliverer) validate() error {
	if err := ValidateTrainingStateURL(d.BaseURL); err != nil {
		return err
	}
	if d.Batch < 1 || d.Batch > store.TrainingStateMaxBatch {
		return fmt.Errorf("training-state batch must be 1..%d", store.TrainingStateMaxBatch)
	}
	if d.Limit < 1 || d.Limit > 1000 {
		return fmt.Errorf("training-state run limit must be 1..1000")
	}
	if d.Timeout <= 0 || d.Timeout > time.Minute {
		return fmt.Errorf("training-state HTTP timeout must be within (0, 1m]")
	}
	if d.Enabled() && d.Signer == nil {
		return fmt.Errorf("training-state delivery requires a service signer")
	}
	return nil
}

// lease covers sequential delivery of a whole batch plus settlement margin, so
// a healthy worker never loses its claim mid-batch; a crashed worker's events
// become reclaimable once it expires.
func (d *TrainingStateDeliverer) lease() time.Duration {
	return time.Duration(d.Batch)*d.Timeout + 30*time.Second
}

type trainingStateResult struct {
	status  int
	failure string
	// stopRun: the receiver is unreachable/overloaded or this process cannot
	// sign requests; stop the run and keep the remaining events' attempts.
	stopRun bool
}

// Deliver drains ready events in bounded batches until none remain, the run
// limit is reached, or the receiver reports itself unavailable.
func (d *TrainingStateDeliverer) Deliver(ctx context.Context) (result error) {
	started := time.Now()
	log := observability.LoggerOr(ctx, d.Logger)
	delivered, unsuccessful, released := 0, 0, 0
	defer func() {
		fields := []any{"event", "training_state.delivery.completed", "duration_ms", time.Since(started).Milliseconds(), "delivered", delivered, "unsuccessful", unsuccessful, "released", released, "enabled", d.Enabled()}
		if result != nil {
			log.Error("training-state delivery run failed", append(fields, observability.ErrorFields(result)...)...)
			return
		}
		level := slog.LevelDebug
		if delivered+unsuccessful > 0 {
			level = slog.LevelInfo
		}
		log.Log(ctx, level, "training-state delivery run completed", fields...)
	}()
	if !d.Enabled() {
		log.Debug("training-state delivery disabled; events remain pending", "event", "training_state.disabled")
		return nil
	}
	if err := d.validate(); err != nil {
		return err
	}
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: d.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	target := strings.TrimRight(d.BaseURL, "/") + TrainingStatePath
	for attempted := 0; attempted < d.Limit; {
		batch := min(d.Batch, d.Limit-attempted)
		events, err := d.Store.Claim(ctx, batch, d.lease())
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		for i, e := range events {
			if ctx.Err() != nil {
				released += len(events) - i
				return d.release(ctx, events[i:], ctx.Err())
			}
			attempted++
			eventLog := log.With("event_id", e.ID, "tenant_id", e.TenantID, "case_id", e.CaseID, "decision_id", e.DecisionID, "sequence", e.Sequence, "training_event", e.Event, "attempt", e.Attempt)
			eventLog.Debug("training-state event claimed", "event", "training_state.claimed")
			sendStarted := time.Now()
			outcome := d.send(ctx, client, target, e)
			if ctx.Err() != nil {
				// Stopping mid-request: the receiver may or may not have applied
				// the event. Release it (and the rest) for redelivery; the
				// receiver deduplicates by event_id.
				released += len(events) - i
				return d.release(ctx, events[i:], ctx.Err())
			}
			if outcome.failure == "" {
				if err := d.Store.Delivered(ctx, e, outcome.status); err != nil {
					if errors.Is(err, store.ErrTrainingStateLeaseLost) {
						eventLog.Warn("training-state lease lost after delivery; receiver deduplicates by event_id", "event", "training_state.lease_lost", "http_status", outcome.status)
						continue
					}
					eventLog.Error("training-state acknowledgement not persisted", append([]any{"event", "training_state.ack_failed", "http_status", outcome.status}, observability.ErrorFields(err)...)...)
					released += len(events) - i - 1
					return errors.Join(err, d.release(ctx, events[i+1:], nil))
				}
				delivered++
				eventLog.Info("training-state event delivered", "event", "training_state.delivered", "http_status", outcome.status, "duration_ms", time.Since(sendStarted).Milliseconds())
				continue
			}
			unsuccessful++
			terminal, err := d.Store.Failed(ctx, e, outcome.failure, outcome.status)
			if err != nil && !errors.Is(err, store.ErrTrainingStateLeaseLost) {
				released += len(events) - i - 1
				return errors.Join(err, d.release(ctx, events[i+1:], nil))
			}
			level, state := slog.LevelWarn, "pending"
			if terminal {
				level, state = slog.LevelError, "failed"
			}
			eventLog.Log(ctx, level, "training-state delivery unsuccessful", "event", "training_state.delivery_failed", "delivery_state", state, "http_status", outcome.status, "reason", outcome.failure,
				"duration_ms", time.Since(sendStarted).Milliseconds(), "retry_delay_seconds", store.TrainingStateBackoff(e.Attempt).Seconds(), "retry_scheduled", !terminal)
			if outcome.stopRun {
				released += len(events) - i - 1
				log.Warn("training-state delivery paused; remaining claimed events released without consuming attempts", "event", "training_state.delivery_paused", "reason", outcome.failure, "http_status", outcome.status, "released", len(events)-i-1)
				return d.release(ctx, events[i+1:], nil)
			}
		}
	}
	return nil
}

func (d *TrainingStateDeliverer) release(ctx context.Context, events []store.TrainingStateEvent, cause error) error {
	if len(events) == 0 {
		return cause
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := d.Store.Release(cleanup, events); err != nil {
		return errors.Join(cause, fmt.Errorf("release training-state claims: %w", err))
	}
	return cause
}

func (d *TrainingStateDeliverer) send(ctx context.Context, client *http.Client, target string, e store.TrainingStateEvent) trainingStateResult {
	body, err := json.Marshal(NewTrainingStatePayload(e))
	if err != nil {
		return trainingStateResult{failure: "payload encoding failed"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return trainingStateResult{failure: "request construction failed"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", e.ID.String())
	// A fresh short-lived token per request; the worker has no persisted human
	// origin, so the token's originator is the case-manager service itself.
	if err := platformauth.AuthorizeServiceRequest(req, e.TenantID, TrainingStateAudience, []string{TrainingStateCapability}, d.Signer); err != nil {
		return trainingStateResult{failure: "service token signing failed", stopRun: true}
	}
	response, err := client.Do(req)
	if err != nil {
		return trainingStateResult{failure: "delivery transport failed", stopRun: true}
	}
	_, readErr := io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	closeErr := response.Body.Close()
	status := response.StatusCode
	switch {
	case status >= 200 && status < 300:
		if readErr != nil || closeErr != nil {
			return trainingStateResult{status: status, failure: "delivery response incomplete"}
		}
		return trainingStateResult{status: status}
	case status == http.StatusTooManyRequests || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
		return trainingStateResult{status: status, failure: fmt.Sprintf("delivery HTTP %d", status), stopRun: true}
	default:
		return trainingStateResult{status: status, failure: fmt.Sprintf("delivery HTTP %d", status)}
	}
}

// TrainingStateWorker runs the lane as a River periodic job.
type TrainingStateArgs struct{}

func (TrainingStateArgs) Kind() string { return "case_training_state" }

type TrainingStateWorker struct {
	river.WorkerDefaults[TrainingStateArgs]
	Deliverer *TrainingStateDeliverer
}

func (w *TrainingStateWorker) Work(ctx context.Context, job *river.Job[TrainingStateArgs]) error {
	ctx = observability.WithLogger(ctx, w.Deliverer.logger().With("job_id", job.ID, "job_attempt", job.Attempt, "queue", TrainingStateQueue))
	return w.Deliverer.Deliver(ctx)
}
