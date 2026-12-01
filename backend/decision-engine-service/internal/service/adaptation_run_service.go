package service

import (
	"context"
	"encoding/json"
	"errors"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"time"
)

// Request queues intent only. The Python service owns execution and checkpoint rules.
type AdaptationRunService struct{ Tx ports.TransactionManager }

func (s AdaptationRunService) Request(ctx context.Context, tenant, key string, command a.RunRequestCommand) (json.RawMessage, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenant || !p.Can("adaptation:read") || !p.Can("adaptation:run") {
		return nil, auth.Forbidden()
	}
	if id, err := uuid.Parse(key); err != nil || id == uuid.Nil {
		return nil, a.Invalid("Idempotency-Key must be a nonzero UUID.")
	}
	if err := command.Validate(time.Now()); err != nil {
		return nil, err
	}
	var out json.RawMessage
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		for _, capability := range []string{"adaptation:read", "adaptation:run"} {
			if err := auth.CheckCapability(ctx, tx, p, capability, true); err != nil {
				return err
			}
		}
		// This short owner transaction shares the tenant worker's lock order. It
		// never holds a database lock while making a network/model call.
		if _, err := tx.Exec(ctx, `INSERT INTO core.adaptation_state(tenant_id) VALUES($1) ON CONFLICT DO NOTHING`, tenant); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM core.adaptation_state WHERE tenant_id=$1 FOR UPDATE`, tenant); err != nil {
			return err
		}
		read := func() error {
			return tx.QueryRow(ctx, `SELECT to_jsonb(q)-'tenant_id'-'idempotency_key' FROM core.adaptation_run_requests q WHERE tenant_id=$1 AND requested_by=$2 AND idempotency_key=$3::uuid`, tenant, p.Subject, key).Scan(&out)
		}
		if err := read(); err == nil {
			var existing a.RunRequestCommand
			if err := json.Unmarshal(out, &existing); err != nil {
				return err
			}
			if !command.Equal(existing) {
				return &a.Error{Status: 409, Code: "idempotency_conflict", Message: "This idempotency key was used for a different review range."}
			}
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO core.adaptation_run_requests(tenant_id,id,requested_by,idempotency_key,window_start,window_end) VALUES($1,$2,$3,$4::uuid,$5,$6) ON CONFLICT DO NOTHING RETURNING id::text`, tenant, uuid.NewString(), p.Subject, key, command.WindowStart, command.WindowEnd).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return &a.Error{Status: 409, Code: "run_already_requested", Message: "A manual review is already queued or running for this tenant."}
		}
		if err != nil {
			return err
		}
		// PostgreSQL delivers the wake-up only after this queue transaction
		// commits. The durable row remains authoritative if a worker is offline.
		if _, err := tx.Exec(ctx, `SELECT pg_notify('adaptation_review_requests','')`); err != nil {
			return err
		}
		return read()
	})
	return out, err
}
