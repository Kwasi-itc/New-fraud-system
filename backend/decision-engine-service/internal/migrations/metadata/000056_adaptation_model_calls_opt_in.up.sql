-- AI Assist model calls become opt-in per tenant (decision-engine owned).
-- A tenant's data is sent to a model provider only while an explicit
-- core.adaptation_tenant_settings row says model_calls_enabled = true;
-- no row means disabled.

-- Append-only audit of every opt-in/kill-switch change.
CREATE TABLE core.adaptation_tenant_setting_events (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id uuid NOT NULL REFERENCES core.tenants(id),
  model_calls_enabled boolean NOT NULL,
  -- NULL: the tenant had no settings row before this change.
  previous_enabled boolean,
  reason text CHECK (reason IS NULL OR octet_length(reason) <= 2000),
  actor_id text NOT NULL CHECK (length(btrim(actor_id)) > 0),
  -- The settings row version after the change.
  version integer NOT NULL CHECK (version > 0),
  occurred_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX adaptation_tenant_setting_events_page_idx
  ON core.adaptation_tenant_setting_events(tenant_id, occurred_at DESC, id DESC);
CREATE TRIGGER immutable_adaptation_tenant_setting_event BEFORE UPDATE OR DELETE ON core.adaptation_tenant_setting_events
  FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();

-- Tenants that already used AI Assist keep their behaviour: they get an
-- explicit enabled row and a matching audit event. Existing rows are left
-- unchanged; tenants with neither a row nor history become disabled.
WITH used AS (
  SELECT t.id FROM core.tenants t
  WHERE NOT EXISTS (SELECT 1 FROM core.adaptation_tenant_settings s WHERE s.tenant_id = t.id)
    AND (EXISTS (SELECT 1 FROM core.adaptation_runs r WHERE r.tenant_id = t.id)
      OR EXISTS (SELECT 1 FROM core.adaptation_run_requests q WHERE q.tenant_id = t.id)
      OR EXISTS (SELECT 1 FROM core.adaptation_proposals p WHERE p.tenant_id = t.id))
), kept AS (
  INSERT INTO core.adaptation_tenant_settings(tenant_id, model_calls_enabled, reason, updated_by)
  SELECT id, true, 'Kept enabled when AI Assist became opt-in: the tenant had already used AI Assist.', 'migration:000056' FROM used
  ON CONFLICT (tenant_id) DO NOTHING
  RETURNING tenant_id, reason, version, updated_at
)
INSERT INTO core.adaptation_tenant_setting_events(tenant_id, model_calls_enabled, previous_enabled, reason, actor_id, version, occurred_at)
SELECT tenant_id, true, NULL, reason, 'migration:000056', version, updated_at FROM kept;

ALTER TABLE core.adaptation_tenant_settings ALTER COLUMN model_calls_enabled SET DEFAULT false;

-- Singleton written by the AI Assist worker on start-up and read by the API,
-- so administrators see which provider and model would receive tenant data.
-- Holds no secrets, endpoints or account-bearing regions.
CREATE TABLE core.adaptation_deployment_info (
  id smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  provider text NOT NULL CHECK (provider IN ('codex_cli','bedrock','openrouter','replay')),
  -- '' when the provider has no configured model id.
  model text NOT NULL DEFAULT '',
  scheduled_reviews_enabled boolean NOT NULL,
  reported_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
