package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/jackc/pgx/v5"
)

// SettingsChangeCapability authorizes turning AI Assist model calls on or off
// for a tenant. Enabling sends tenant evidence to an external model provider,
// so it uses the existing administrator capability for approving sensitive
// data access by an external party (held by Tenant Administrators and the
// tenant-scoped Platform Administrator), not the AI Assist reviewer or run
// capabilities.
const SettingsChangeCapability = "clients:approve-sensitive"

// ModelCallsDisabledMessage explains why a model-calling request was refused.
const ModelCallsDisabledMessage = "AI Assist model calls are off for this tenant. An administrator must enable AI Assist for this tenant before its data is sent to a model provider."

// ModelCallsDisabled is returned by every model-calling entry point while the
// tenant has no settings row or its row says model calls are disabled.
func ModelCallsDisabled() error {
	return &a.Error{Status: 409, Code: "model_calls_disabled", Message: ModelCallsDisabledMessage}
}

// modelCallsEnabled reports the tenant's opt-in. No row means disabled.
func modelCallsEnabled(ctx context.Context, tx pgx.Tx, tenant string) (bool, error) {
	var enabled bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core.adaptation_tenant_settings WHERE tenant_id=$1 AND model_calls_enabled)`, tenant).Scan(&enabled)
	return enabled, err
}

// AdaptationSettingsService reads and changes the per-tenant opt-in for model
// calls (data egress to the configured model provider). Model calls are off
// until an authorised administrator explicitly enables them.
type AdaptationSettingsService struct{ Tx ports.TransactionManager }

// SettingsCommand changes the opt-in with optimistic concurrency;
// expected_version 0 creates the tenant's first settings row.
type SettingsCommand struct {
	ModelCallsEnabled *bool  `json:"model_calls_enabled"`
	Reason            string `json:"reason"`
	ExpectedVersion   *int   `json:"expected_version"`
}

// actorNameSQL resolves a membership-scoped display name for an actor column
// through the identity read contract (identity.memberships + identity.users).
// Non-UUID actors (for example migration:000056) and non-members get NULL.
func actorNameSQL(column string) string {
	return `(SELECT CASE WHEN m.active AND u.active THEN u.display_name ELSE 'Former member' END
 FROM identity.memberships m JOIN identity.users u ON u.id=m.user_id
 WHERE m.tenant_id=$1 AND ` + column + ` ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' AND m.user_id=` + column + `::uuid)`
}

var settingsProjection = `SELECT jsonb_build_object('model_calls_enabled',coalesce(s.model_calls_enabled,false),'explicit',s.tenant_id IS NOT NULL,
 'reason',s.reason,'updated_by',s.updated_by,'updated_by_name',` + actorNameSQL("s.updated_by") + `,'updated_at',s.updated_at,'version',coalesce(s.version,0),
 'deployment',(SELECT jsonb_build_object('provider',d.provider,'model',d.model,'scheduled_reviews_enabled',d.scheduled_reviews_enabled,'reported_at',d.reported_at)
   FROM core.adaptation_deployment_info d WHERE d.id=1))
 FROM (SELECT 1) one LEFT JOIN core.adaptation_tenant_settings s ON s.tenant_id=$1`

// Get returns the tenant's settings. Without a row model calls are disabled
// at version 0 and explicit is false. deployment is the provider and model the
// AI Assist worker last reported, or null when no worker has reported yet.
func (s AdaptationSettingsService) Get(ctx context.Context, tenant string) (json.RawMessage, error) {
	p, err := setupPrincipal(ctx, tenant, "adaptation:read")
	if err != nil {
		return nil, err
	}
	var out json.RawMessage
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, p, "adaptation:read"); e != nil {
			return e
		}
		return tx.QueryRow(ctx, settingsProjection, tenant).Scan(&out)
	})
	return out, err
}

func settingsVersionConflict() error {
	return a.Conflict("AI Assist settings were changed by someone else. Refresh and try again.")
}

// Put enables or disables model calls. The settings row and one audit event
// are written in one short transaction under the settings row lock; the actor
// is the trusted principal. Disabling stops new manual and setup requests and
// the worker's scheduled and queued model calls for the tenant.
func (s AdaptationSettingsService) Put(ctx context.Context, tenant string, cmd SettingsCommand) (json.RawMessage, error) {
	cmd.Reason = strings.TrimSpace(cmd.Reason)
	if cmd.ModelCallsEnabled == nil || cmd.ExpectedVersion == nil || *cmd.ExpectedVersion < 0 {
		return nil, a.Invalid("model_calls_enabled and expected_version are required.")
	}
	if len(cmd.Reason) > 2000 {
		return nil, a.Invalid("A reason can be at most 2000 bytes.")
	}
	p, err := setupPrincipal(ctx, tenant, "adaptation:read", SettingsChangeCapability)
	if err != nil {
		return nil, err
	}
	var reason *string
	if cmd.Reason != "" {
		reason = &cmd.Reason
	}
	enabled := *cmd.ModelCallsEnabled
	var out json.RawMessage
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, p, "adaptation:read", SettingsChangeCapability); e != nil {
			return e
		}
		var previous *bool
		var version int
		if *cmd.ExpectedVersion == 0 {
			// A concurrent first write for the tenant loses on the primary key.
			e := tx.QueryRow(ctx, `INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,reason,updated_by) VALUES($1,$2,$3,$4)
 ON CONFLICT (tenant_id) DO NOTHING RETURNING version`, tenant, enabled, reason, p.Subject).Scan(&version)
			if errors.Is(e, pgx.ErrNoRows) {
				return settingsVersionConflict()
			}
			if e != nil {
				return e
			}
		} else {
			var old bool
			e := tx.QueryRow(ctx, `SELECT model_calls_enabled FROM core.adaptation_tenant_settings WHERE tenant_id=$1 AND version=$2 FOR UPDATE`, tenant, *cmd.ExpectedVersion).Scan(&old)
			if errors.Is(e, pgx.ErrNoRows) {
				return settingsVersionConflict()
			}
			if e != nil {
				return e
			}
			previous = &old
			if e = tx.QueryRow(ctx, `UPDATE core.adaptation_tenant_settings SET model_calls_enabled=$2,reason=$3,updated_by=$4,updated_at=clock_timestamp(),version=version+1
 WHERE tenant_id=$1 RETURNING version`, tenant, enabled, reason, p.Subject).Scan(&version); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(ctx, `INSERT INTO core.adaptation_tenant_setting_events(tenant_id,model_calls_enabled,previous_enabled,reason,actor_id,version) VALUES($1,$2,$3,$4,$5,$6)`,
			tenant, enabled, previous, reason, p.Subject, version); e != nil {
			return e
		}
		return tx.QueryRow(ctx, settingsProjection, tenant).Scan(&out)
	})
	return out, err
}

// settingEventsDefaultLimit is the page size when the caller sends no limit.
const settingEventsDefaultLimit = 20

// Events returns one keyset page of the tenant's opt-in audit events, newest
// first: {"events":[...],"pagination":{"next_cursor","has_more"}}. The scan
// uses the (tenant_id, occurred_at DESC, id DESC) index and reads limit+1 rows.
func (s AdaptationSettingsService) Events(ctx context.Context, tenant string, values url.Values) (json.RawMessage, error) {
	p, err := setupPrincipal(ctx, tenant, "adaptation:read")
	if err != nil {
		return nil, err
	}
	for key := range values {
		if key != "limit" && key != "cursor" {
			return nil, a.Invalid("Only limit and cursor are supported.")
		}
	}
	f, err := a.ParseFilter(tenant, "setting_events", values)
	if err != nil {
		return nil, err
	}
	if values.Get("limit") == "" {
		f.Limit = settingEventsDefaultLimit
	}
	var at *time.Time
	var id *string
	if f.Cursor != nil {
		at, id = &f.Cursor.At, &f.Cursor.ID
	}
	type event struct {
		ID         string
		OccurredAt time.Time
		Body       json.RawMessage
	}
	var items []event
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, p, "adaptation:read"); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, `SELECT e.id::text,e.occurred_at,jsonb_build_object('id',e.id,'model_calls_enabled',e.model_calls_enabled,'previous_enabled',e.previous_enabled,
 'reason',e.reason,'actor_id',e.actor_id,'actor_name',`+actorNameSQL("e.actor_id")+`,'version',e.version,'occurred_at',e.occurred_at)
 FROM core.adaptation_tenant_setting_events e
 WHERE e.tenant_id=$1 AND ($2::timestamptz IS NULL OR (e.occurred_at,e.id) < ($2::timestamptz,$3::uuid))
 ORDER BY e.occurred_at DESC,e.id DESC LIMIT $4`, tenant, at, id, f.Limit+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var item event
			if e = rows.Scan(&item.ID, &item.OccurredAt, &item.Body); e != nil {
				return e
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	page := struct {
		Events     []json.RawMessage `json:"events"`
		Pagination a.Pagination      `json:"pagination"`
	}{Events: []json.RawMessage{}}
	if len(items) > f.Limit {
		items = items[:f.Limit]
		last := items[len(items)-1]
		page.Pagination = a.Pagination{HasMore: true, NextCursor: a.EncodeCursor(a.Cursor{At: last.OccurredAt, ID: last.ID, Scope: a.Scope(tenant, "setting_events", values)})}
	}
	for _, item := range items {
		page.Events = append(page.Events, item.Body)
	}
	return json.Marshal(page)
}
