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
	command = command.Normalize()
	var description *string
	if command.Description != "" {
		description = &command.Description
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
		// The description is untrusted model input; it is never echoed back.
		var existingDescription *string
		read := func() error {
			return tx.QueryRow(ctx, `SELECT to_jsonb(q)-'tenant_id'-'idempotency_key'-'setup_description'||jsonb_build_object('has_description',q.setup_description IS NOT NULL),q.setup_description FROM core.adaptation_run_requests q WHERE tenant_id=$1 AND requested_by=$2 AND idempotency_key=$3::uuid`, tenant, p.Subject, key).Scan(&out, &existingDescription)
		}
		if err := read(); err == nil {
			var existing a.RunRequestCommand
			if err := json.Unmarshal(out, &existing); err != nil {
				return err
			}
			if existingDescription != nil {
				existing.Description = *existingDescription
			}
			if !command.Equal(existing) {
				return &a.Error{Status: 409, Code: "idempotency_conflict", Message: "This idempotency key was used for a different review range."}
			}
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Opt-in: no model work is queued unless an explicit settings row
		// enables model calls for the tenant. The worker re-checks before any
		// egress.
		enabled, err := modelCallsEnabled(ctx, tx, tenant)
		if err != nil {
			return err
		}
		if !enabled {
			return ModelCallsDisabled()
		}
		var id string
		err = tx.QueryRow(ctx, `INSERT INTO core.adaptation_run_requests(tenant_id,id,requested_by,idempotency_key,window_start,window_end,mode,setup_description) VALUES($1,$2,$3,$4::uuid,$5,$6,$7,$8) ON CONFLICT DO NOTHING RETURNING id::text`, tenant, uuid.NewString(), p.Subject, key, command.WindowStart, command.WindowEnd, command.Mode, description).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return &a.Error{Status: 409, Code: "run_already_requested", Message: "A manual review or setup suggestion is already queued or running for this tenant."}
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
