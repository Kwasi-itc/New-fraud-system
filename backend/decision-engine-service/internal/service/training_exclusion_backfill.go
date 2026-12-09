package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// TrainingExclusionBackfillStore is the storage of backfill progress and the
// decision read it walks (storepostgres.TrainingExclusionBackfillStore).
type TrainingExclusionBackfillStore interface {
	Insert(ctx context.Context, b training.Backfill) (training.Backfill, bool, error)
	Get(ctx context.Context, tenantID, id string) (training.Backfill, error)
	LockForRun(ctx context.Context, tenantID, id string) (training.Backfill, error)
	List(ctx context.Context, tenantID string, limit int) ([]training.Backfill, error)
	Save(ctx context.Context, b training.Backfill) error
	NextDecisions(ctx context.Context, tenantID string, outcome decision.Outcome, upper time.Time, afterCreatedAt *time.Time, afterID string, limit int) ([]decision.Decision, error)
}

// TrainingExclusionBackfillEnqueuer inserts the River job for a backfill in
// the transaction that creates it (riverjobs implements it).
type TrainingExclusionBackfillEnqueuer interface {
	EnqueueBackfillTx(ctx context.Context, tx pgx.Tx, tenantID, backfillID string) error
}

// ActiveBackfillError reports the tenant's queued or running backfill.
type ActiveBackfillError struct{ Active training.Backfill }

func (e *ActiveBackfillError) Error() string {
	return "a training exclusion backfill is already active for the tenant"
}

// Backfill defaults: a batch is one short transaction; an attempt runs at
// most MaxBatchesPerRun batches and then yields (the River job is snoozed
// and resumes from the stored cursor).
const (
	DefaultTrainingBackfillBatchSize        = 500
	DefaultTrainingBackfillMaxBatchesPerRun = 40
	MaxTrainingBackfillBatchSize            = 5000
)

// TrainingExclusionBackfillService starts, reports and runs per-tenant
// training-exclusion backfills (README "Training exclusions").
type TrainingExclusionBackfillService struct {
	Tx       ports.TransactionManager
	Reader   TrainingExclusionBackfillStore
	StoreFor func(tx pgx.Tx) TrainingExclusionBackfillStore
	Enqueuer TrainingExclusionBackfillEnqueuer
	IDs      ports.IDGenerator
	Clock    ports.Clock
	// BatchSize and MaxBatchesPerRun default to the constants above.
	BatchSize        int
	MaxBatchesPerRun int
	// WriteCapability and ReadCapability default to the dedicated
	// training-exclusion capabilities.
	WriteCapability string
	ReadCapability  string
}

func (s TrainingExclusionBackfillService) capability(write bool) string {
	if write {
		if s.WriteCapability != "" {
			return s.WriteCapability
		}
		return CapabilityTrainingExclusionsWrite
	}
	if s.ReadCapability != "" {
		return s.ReadCapability
	}
	return CapabilityTrainingExclusionsRead
}

func (s TrainingExclusionBackfillService) principal(ctx context.Context, tenantID string, write bool) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenantID || !p.Can(s.capability(write)) {
		return auth.Principal{}, auth.Forbidden()
	}
	return p, nil
}

// Start creates the tenant's backfill and enqueues its job in one
// transaction. A replay of the operation id returns the stored backfill with
// created=false; another active backfill fails with *ActiveBackfillError.
func (s TrainingExclusionBackfillService) Start(ctx context.Context, tenantID string, cmd training.BackfillCommand) (training.Backfill, bool, error) {
	p, err := s.principal(ctx, tenantID, true)
	if err != nil {
		return training.Backfill{}, false, err
	}
	if err := parseOperationID(cmd.OperationID); err != nil {
		return training.Backfill{}, false, err
	}
	if s.Tx == nil || s.StoreFor == nil || s.Enqueuer == nil {
		return training.Backfill{}, false, fmt.Errorf("training exclusion backfill is not configured")
	}
	now := s.Clock.Now()
	item := training.Backfill{TenantID: tenantID, ID: s.IDs.New().String(), OperationID: cmd.OperationID, RequestedBy: p.Subject,
		UpperBound: now, CreatedAt: now}
	var stored training.Backfill
	var created bool
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		if err := auth.CheckCapability(ctx, store.RawTx(), p, s.capability(true), true); err != nil {
			return err
		}
		var err error
		stored, created, err = s.StoreFor(store.RawTx()).Insert(ctx, item)
		if err != nil {
			return err
		}
		if !created {
			if stored.RequestedBy != p.Subject {
				return training.Conflict("operation_id was already used by another actor.")
			}
			return nil
		}
		return s.Enqueuer.EnqueueBackfillTx(ctx, store.RawTx(), tenantID, stored.ID)
	})
	var active interface{ ActiveBackfill() training.Backfill }
	if errors.As(err, &active) {
		return training.Backfill{}, false, &ActiveBackfillError{Active: active.ActiveBackfill()}
	}
	if err != nil {
		return training.Backfill{}, false, err
	}
	if created {
		slog.Default().Info("training_exclusion_backfill_started", "tenant_id", tenantID, "backfill_id", stored.ID,
			"actor_id", p.Subject, "upper_bound", stored.UpperBound)
	}
	return stored, created, nil
}

func (s TrainingExclusionBackfillService) Get(ctx context.Context, tenantID, id string) (training.Backfill, error) {
	if _, err := s.principal(ctx, tenantID, false); err != nil {
		return training.Backfill{}, err
	}
	if err := requireBackfillID(id); err != nil {
		return training.Backfill{}, err
	}
	if s.Reader == nil {
		return training.Backfill{}, fmt.Errorf("training exclusion backfill is not configured")
	}
	return s.Reader.Get(ctx, tenantID, id)
}

func (s TrainingExclusionBackfillService) List(ctx context.Context, tenantID string) ([]training.Backfill, error) {
	if _, err := s.principal(ctx, tenantID, false); err != nil {
		return nil, err
	}
	if s.Reader == nil {
		return nil, fmt.Errorf("training exclusion backfill is not configured")
	}
	return s.Reader.List(ctx, tenantID, training.MaxBackfillList)
}

func requireBackfillID(id string) error {
	if err := parseOperationID(id); err != nil {
		return training.Invalid("Invalid backfill id.")
	}
	return nil
}

// Run advances one backfill by at most MaxBatchesPerRun batches. It returns
// done=true when the backfill is finished (or was already). Each batch is one
// transaction: lock the backfill row, read the next decisions by keyset,
// insert their decision_outcome exclusions through the decision
// transaction's statement, advance the cursor. A failed attempt records its
// error; the last allowed attempt marks the backfill failed.
func (s TrainingExclusionBackfillService) Run(ctx context.Context, tenantID, id string, attempt, maxAttempts int) (bool, error) {
	if s.Tx == nil || s.StoreFor == nil {
		return false, fmt.Errorf("training exclusion backfill is not configured")
	}
	batchSize := s.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultTrainingBackfillBatchSize
	}
	if batchSize > MaxTrainingBackfillBatchSize {
		batchSize = MaxTrainingBackfillBatchSize
	}
	maxBatches := s.MaxBatchesPerRun
	if maxBatches <= 0 {
		maxBatches = DefaultTrainingBackfillMaxBatchesPerRun
	}
	for i := 0; i < maxBatches; i++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		done, err := s.runBatch(ctx, tenantID, id, batchSize)
		if err != nil {
			s.recordFailure(ctx, tenantID, id, err, attempt >= maxAttempts)
			return false, err
		}
		if done {
			return true, nil
		}
	}
	return false, nil
}

func (s TrainingExclusionBackfillService) runBatch(ctx context.Context, tenantID, id string, batchSize int) (bool, error) {
	done := false
	var progress training.Backfill
	var inserted int
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		backfills := s.StoreFor(store.RawTx())
		b, err := backfills.LockForRun(ctx, tenantID, id)
		if err != nil {
			return err
		}
		if b.Finished() {
			done = true
			return nil
		}
		now := s.Clock.Now()
		if b.Status == training.BackfillQueued {
			b.Status, b.StartedAt = training.BackfillRunning, &now
		}
		outcome, ok := backfillPhase(b.CursorOutcome)
		if !ok {
			return fmt.Errorf("backfill %s has unknown cursor outcome %q", b.ID, b.CursorOutcome)
		}
		var after *time.Time
		if b.CursorOutcome == string(outcome) {
			after = b.CursorCreatedAt
		}
		decisions, err := backfills.NextDecisions(ctx, tenantID, outcome, b.UpperBound, after, b.CursorDecisionID, batchSize)
		if err != nil {
			return err
		}
		exclusions := make([]training.Exclusion, 0, len(decisions))
		for _, d := range decisions {
			// The decision transaction's builder: same reason codes, source,
			// idempotency key (decision id) and excluded_at.
			if exclusion, ok := training.ForDecisionOutcome(d, s.IDs.New().String(), d.CreatedAt); ok {
				exclusions = append(exclusions, exclusion)
			}
		}
		if len(exclusions) > 0 {
			if inserted, err = store.TrainingExclusions().CreateMany(ctx, exclusions); err != nil {
				return err
			}
		}
		b.ScannedCount += int64(len(decisions))
		b.InsertedCount += int64(inserted)
		b.Batches++
		b.LastError = ""
		b.UpdatedAt = now
		if len(decisions) > 0 {
			last := decisions[len(decisions)-1]
			createdAt := last.CreatedAt
			b.CursorOutcome, b.CursorCreatedAt, b.CursorDecisionID = string(outcome), &createdAt, last.ID
		}
		if len(decisions) < batchSize {
			if next, ok := nextBackfillPhase(outcome); ok {
				b.CursorOutcome, b.CursorCreatedAt, b.CursorDecisionID = string(next), nil, ""
			} else {
				b.Status, b.CompletedAt, done = training.BackfillCompleted, &now, true
			}
		}
		progress = b
		return backfills.Save(ctx, b)
	})
	if err != nil {
		return false, err
	}
	if done && progress.Status == training.BackfillCompleted {
		slog.Default().Info("training_exclusion_backfill_completed", "tenant_id", tenantID, "backfill_id", id,
			"scanned", progress.ScannedCount, "inserted", progress.InsertedCount, "batches", progress.Batches)
	}
	return done, nil
}

// backfillPhase returns the outcome a cursor is in ("" is the first).
func backfillPhase(cursorOutcome string) (decision.Outcome, bool) {
	if cursorOutcome == "" {
		return training.BackfillOutcomes[0], true
	}
	for _, outcome := range training.BackfillOutcomes {
		if string(outcome) == cursorOutcome {
			return outcome, true
		}
	}
	return "", false
}

func nextBackfillPhase(outcome decision.Outcome) (decision.Outcome, bool) {
	for i, candidate := range training.BackfillOutcomes {
		if candidate == outcome && i+1 < len(training.BackfillOutcomes) {
			return training.BackfillOutcomes[i+1], true
		}
	}
	return "", false
}

// recordFailure stores the attempt's error in its own short transaction.
func (s TrainingExclusionBackfillService) recordFailure(ctx context.Context, tenantID, id string, cause error, final bool) {
	if errors.Is(cause, context.Canceled) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		backfills := s.StoreFor(store.RawTx())
		b, err := backfills.LockForRun(ctx, tenantID, id)
		if err != nil || b.Finished() {
			return err
		}
		b.Attempts++
		b.LastError = cause.Error()
		b.UpdatedAt = s.Clock.Now()
		if final {
			b.Status = training.BackfillFailed
		}
		return backfills.Save(ctx, b)
	})
	slog.Default().Warn("training_exclusion_backfill_failed", "tenant_id", tenantID, "backfill_id", id, "error", cause,
		"final", final, "record_error", err)
}
