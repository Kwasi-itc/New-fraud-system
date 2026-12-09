package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Training-state delivery limits. Attempts are counted at claim time so that a
// process crash during delivery still consumes an attempt.
const (
	TrainingStateMaxAttempts = 12
	trainingStateMaxBackoff  = time.Hour
	TrainingStateMaxBatch    = 100
	trainingStateMaxListRows = 100
	TrainingStateMaxReplay   = 1000
)

// ErrTrainingStateLeaseLost reports that an event's claim expired and was
// taken over (or settled) by another worker. It matches casepkg.ErrConflict.
var ErrTrainingStateLeaseLost = fmt.Errorf("training-state lease lost: %w", casepkg.ErrConflict)

// TrainingStateStore owns case_manager.training_state_events delivery state.
// Rows are created only by the database triggers of migration 000016. Every
// method uses short single-statement transactions; no lock is held while the
// worker performs network delivery (claim ownership is a lease token).
type TrainingStateStore struct{ DB *pgxpool.Pool }

// TrainingStateEvent is one claimed (case, decision) training-state change.
type TrainingStateEvent struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	CaseID     uuid.UUID
	DecisionID uuid.UUID
	Sequence   int64
	Event      string
	CaseStatus *string
	Outcome    *string
	OccurredAt time.Time
	Attempt    int
	Token      uuid.UUID
}

// TrainingStateBackoff returns the retry delay after the given failed attempt.
func TrainingStateBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 12 {
		attempt = 12
	}
	delay := time.Duration(1<<attempt) * time.Second
	if delay > trainingStateMaxBackoff {
		delay = trainingStateMaxBackoff
	}
	return delay
}

// Claim leases up to limit ready events. An event is ready only when every
// earlier event for the same (tenant, decision) has been delivered, so delivery
// order per decision (and therefore per case/decision pair) follows sequence
// even across retries, terminal failures and concurrent claimers: an earlier
// undelivered row blocks later rows whether or not it is currently locked.
// Expired leases (crashed or stopped workers) are reclaimable.
func (s TrainingStateStore) Claim(ctx context.Context, limit int, lease time.Duration) ([]TrainingStateEvent, error) {
	if limit < 1 || limit > TrainingStateMaxBatch {
		return nil, casepkg.Invalid(fmt.Sprintf("training-state claim batch must be 1..%d", TrainingStateMaxBatch))
	}
	if lease < time.Second {
		return nil, casepkg.Invalid("training-state lease must be at least one second")
	}
	token := uuid.New()
	rows, err := s.DB.Query(ctx, `WITH candidate AS (
 SELECT e.id FROM case_manager.training_state_events e
 WHERE e.status IN ('pending','delivering') AND e.next_attempt_at<=now()
 AND (e.lease_until IS NULL OR e.lease_until<=now())
 AND NOT EXISTS (SELECT 1 FROM case_manager.training_state_events p
  WHERE p.tenant_id=e.tenant_id AND p.decision_id=e.decision_id AND p.sequence<e.sequence AND p.status<>'delivered')
 ORDER BY e.next_attempt_at,e.sequence LIMIT $2 FOR UPDATE OF e SKIP LOCKED)
UPDATE case_manager.training_state_events e SET status='delivering',lease_token=$1,
 lease_until=now()+$3::double precision*interval '1 second',attempts=e.attempts+1
FROM candidate c WHERE e.id=c.id
RETURNING e.id,e.tenant_id,e.case_id,e.decision_id,e.sequence,e.event,e.case_status,e.outcome,e.occurred_at,e.attempts`,
		token, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrainingStateEvent
	for rows.Next() {
		e := TrainingStateEvent{Token: token}
		if err := rows.Scan(&e.ID, &e.TenantID, &e.CaseID, &e.DecisionID, &e.Sequence, &e.Event, &e.CaseStatus, &e.Outcome, &e.OccurredAt, &e.Attempt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// RETURNING order is unspecified; deliver oldest first.
	sort.Slice(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out, nil
}

// Delivered records success. ErrTrainingStateLeaseLost means the lease was lost (another
// worker reclaimed the event after expiry); the receiver is idempotent by
// event_id, so the duplicate delivery is harmless.
func (s TrainingStateStore) Delivered(ctx context.Context, e TrainingStateEvent, httpStatus int) error {
	return s.finish(ctx, e, "delivered", 0, "", httpStatus)
}

// Failed records an unsuccessful attempt: pending with exponential backoff, or
// terminal 'failed' once TrainingStateMaxAttempts is reached. A failed event
// blocks later events for its decision until it is replayed.
func (s TrainingStateStore) Failed(ctx context.Context, e TrainingStateEvent, reason string, httpStatus int) (terminal bool, err error) {
	if reason == "" {
		return false, casepkg.Invalid("failure reason is required")
	}
	terminal = e.Attempt >= TrainingStateMaxAttempts
	status := "pending"
	if terminal {
		status = "failed"
	}
	return terminal, s.finish(ctx, e, status, TrainingStateBackoff(e.Attempt), reason, httpStatus)
}

func (s TrainingStateStore) finish(ctx context.Context, e TrainingStateEvent, status string, delay time.Duration, reason string, httpStatus int) error {
	result, err := s.DB.Exec(ctx, `UPDATE case_manager.training_state_events SET status=$3,
 next_attempt_at=CASE WHEN $3='pending' THEN now()+$4::double precision*interval '1 second' ELSE next_attempt_at END,
 lease_token=NULL,lease_until=NULL,last_error=NULLIF($5,''),last_http_status=NULLIF($6,0),
 delivered_at=CASE WHEN $3='delivered' THEN now() ELSE NULL END
 WHERE id=$1 AND lease_token=$2 AND status='delivering'`, e.ID, e.Token, status, delay.Seconds(), reason, httpStatus)
	if err == nil && result.RowsAffected() != 1 {
		return ErrTrainingStateLeaseLost
	}
	return err
}

// Release returns claimed-but-unsent events without consuming their attempt,
// for example when the receiver is unavailable or the run is stopping.
func (s TrainingStateStore) Release(ctx context.Context, events []TrainingStateEvent) error {
	if len(events) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(events))
	for _, e := range events {
		if e.Token != events[0].Token {
			return casepkg.Invalid("released events must share one claim")
		}
		ids = append(ids, e.ID)
	}
	_, err := s.DB.Exec(ctx, `UPDATE case_manager.training_state_events SET status='pending',
 lease_token=NULL,lease_until=NULL,attempts=GREATEST(attempts-1,0)
 WHERE id=ANY($1) AND lease_token=$2 AND status='delivering'`, ids, events[0].Token)
	return err
}

// Replay re-queues one failed (or already delivered) event with its original
// identity and sequence. The receiver treats the replay idempotently.
func (s TrainingStateStore) Replay(ctx context.Context, tenant, id uuid.UUID) error {
	if tenant == uuid.Nil || id == uuid.Nil {
		return casepkg.Invalid("tenant and event IDs are required")
	}
	result, err := s.DB.Exec(ctx, `UPDATE case_manager.training_state_events SET status='pending',attempts=0,
 next_attempt_at=now(),last_error=NULL,last_http_status=NULL,delivered_at=NULL
 WHERE tenant_id=$1 AND id=$2 AND status IN ('failed','delivered')`, tenant, id)
	if err == nil && result.RowsAffected() != 1 {
		return casepkg.ErrConflict
	}
	return err
}

// ReplayFailed re-queues up to limit failed events for one tenant, oldest
// first, and returns how many were re-queued. Run again to continue.
func (s TrainingStateStore) ReplayFailed(ctx context.Context, tenant uuid.UUID, limit int) (int, error) {
	if tenant == uuid.Nil {
		return 0, casepkg.Invalid("tenant ID is required")
	}
	if limit < 1 || limit > TrainingStateMaxReplay {
		return 0, casepkg.Invalid(fmt.Sprintf("replay limit must be 1..%d", TrainingStateMaxReplay))
	}
	result, err := s.DB.Exec(ctx, `WITH failed AS (
 SELECT id FROM case_manager.training_state_events WHERE tenant_id=$1 AND status='failed'
 ORDER BY sequence LIMIT $2 FOR UPDATE SKIP LOCKED)
UPDATE case_manager.training_state_events e SET status='pending',attempts=0,next_attempt_at=now(),
 last_error=NULL,last_http_status=NULL FROM failed f WHERE e.id=f.id`, tenant, limit)
	if err != nil {
		return 0, err
	}
	return int(result.RowsAffected()), nil
}

// List returns delivery metadata (never payload-derived business data beyond
// identifiers) for one tenant and status, oldest first, bounded.
func (s TrainingStateStore) List(ctx context.Context, tenant uuid.UUID, status string) ([]json.RawMessage, error) {
	switch status {
	case "pending", "delivering", "delivered", "failed":
	default:
		return nil, casepkg.Invalid("invalid training-state status")
	}
	if tenant == uuid.Nil {
		return nil, casepkg.Invalid("tenant ID is required")
	}
	rows, err := s.DB.Query(ctx, `SELECT jsonb_build_object('id',id,'case_id',case_id,'decision_id',decision_id,'sequence',sequence,
 'event',event,'status',status,'attempts',attempts,'next_attempt_at',next_attempt_at,'lease_until',lease_until,
 'last_error',last_error,'last_http_status',last_http_status,'created_at',created_at,'delivered_at',delivered_at)
 FROM case_manager.training_state_events WHERE tenant_id=$1 AND status=$2 ORDER BY sequence LIMIT $3`, tenant, status, trainingStateMaxListRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var data json.RawMessage
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		out = append(out, data)
	}
	return out, rows.Err()
}

// Backfill emits one snapshot event for each existing link of up to limit
// cases (ordered by case id, after the given cursor) whose decision has never
// produced a training-state event. It is safe to rerun: decisions that already
// have events are skipped. Each batch is one short transaction holding FOR
// SHARE on its cases, which serializes it with lifecycle and link changes.
// It returns the last case id processed (the next cursor) and the number of
// events written; a nil cursor means no cases remain.
func (s TrainingStateStore) Backfill(ctx context.Context, tenant uuid.UUID, after uuid.UUID, limit int) (*uuid.UUID, int, error) {
	if tenant == uuid.Nil {
		return nil, 0, casepkg.Invalid("tenant ID is required")
	}
	if limit < 1 || limit > 500 {
		return nil, 0, casepkg.Invalid("backfill batch must be 1..500 cases")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	rows, err := tx.Query(ctx, `SELECT id FROM case_manager.cases WHERE tenant_id=$1 AND id>$2 ORDER BY id LIMIT $3 FOR SHARE`, tenant, after, limit)
	if err != nil {
		return nil, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, 0, err
	}
	if len(ids) == 0 {
		return nil, 0, tx.Commit(ctx)
	}
	result, err := tx.Exec(ctx, `INSERT INTO case_manager.training_state_events (id,tenant_id,case_id,decision_id,sequence,event,case_status,outcome,occurred_at)
SELECT gen_random_uuid(),d.tenant_id,d.case_id,d.decision_id,nextval('case_manager.training_state_event_seq'),
 CASE WHEN c.status='closed' THEN 'closed' ELSE 'linked' END,
 CASE WHEN c.status='closed' THEN 'closed' ELSE 'open' END,
 CASE WHEN c.status='closed' THEN c.outcome END, now()
FROM case_manager.cases c JOIN case_manager.case_decisions d ON d.tenant_id=c.tenant_id AND d.case_id=c.id
WHERE c.tenant_id=$1 AND c.id=ANY($2)
AND NOT EXISTS (SELECT 1 FROM case_manager.training_state_events e WHERE e.tenant_id=d.tenant_id AND e.decision_id=d.decision_id)`, tenant, ids)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	last := ids[len(ids)-1]
	return &last, int(result.RowsAffected()), nil
}
