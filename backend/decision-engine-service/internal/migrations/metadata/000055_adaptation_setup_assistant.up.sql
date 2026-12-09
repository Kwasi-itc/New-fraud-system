-- AI Assist tenant setup assistant and model-provider tracking (decision-engine owned).
-- Additive: existing rows keep mode 'review' and NULL generator metadata
-- (recorded before provider tracking; those runs used the Codex CLI).
ALTER TABLE core.adaptation_run_requests
  ADD COLUMN mode text NOT NULL DEFAULT 'review' CHECK (mode IN ('review','setup')),
  ADD COLUMN setup_description text CHECK (setup_description IS NULL OR octet_length(setup_description) <= 4000),
  ADD CONSTRAINT adaptation_request_setup_check CHECK (mode = 'setup' OR setup_description IS NULL),
  ADD CONSTRAINT adaptation_request_setup_window_check CHECK (mode = 'review' OR window_start IS NULL);
ALTER TABLE core.adaptation_runs
  ADD COLUMN mode text NOT NULL DEFAULT 'review' CHECK (mode IN ('review','setup'));
-- Per attempt: {"provider","model","latency_ms","usage":{...},"retries":n}.
ALTER TABLE core.adaptation_attempts ADD COLUMN generator jsonb;
-- What produced each proposal revision; NULL means recorded before provider tracking.
ALTER TABLE core.adaptation_proposal_revisions ADD COLUMN generator_provider text, ADD COLUMN generator_model text;
-- Per-tenant kill switch for model calls (data egress). No row means enabled.
CREATE TABLE core.adaptation_tenant_settings (
  tenant_id uuid PRIMARY KEY REFERENCES core.tenants(id),
  model_calls_enabled boolean NOT NULL DEFAULT true,
  reason text CHECK (reason IS NULL OR octet_length(reason) <= 2000),
  updated_by text NOT NULL CHECK (length(btrim(updated_by)) > 0),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  version integer NOT NULL DEFAULT 1 CHECK (version > 0)
);
-- Current review state of one setup proposal item; a row exists after the first decision.
CREATE TABLE core.adaptation_setup_items (
  tenant_id uuid NOT NULL, proposal_id uuid NOT NULL, revision integer NOT NULL,
  item_id text NOT NULL CHECK (item_id ~ '^[a-z0-9_-]{1,64}$'),
  section text NOT NULL CHECK (section IN ('definition','feature_set','feature','scenario','rule')),
  status text NOT NULL CHECK (status IN ('accepted','rejected','applied')),
  actor_id text NOT NULL, reason text CHECK (reason IS NULL OR octet_length(reason) <= 2000),
  applied jsonb, version integer NOT NULL DEFAULT 1 CHECK (version > 0),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, proposal_id, revision, item_id),
  FOREIGN KEY (tenant_id, proposal_id, revision) REFERENCES core.adaptation_proposal_revisions(tenant_id, proposal_id, revision),
  CHECK (status <> 'applied' OR applied IS NOT NULL)
);
-- Append-only audit of item decisions and applications.
CREATE TABLE core.adaptation_setup_item_events (
  tenant_id uuid NOT NULL, proposal_id uuid NOT NULL, revision integer NOT NULL, item_id text NOT NULL,
  sequence bigint GENERATED ALWAYS AS IDENTITY,
  action text NOT NULL CHECK (action IN ('accept','reject','apply')),
  actor_id text NOT NULL, reason text, applied jsonb,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (tenant_id, proposal_id, revision, item_id, sequence),
  FOREIGN KEY (tenant_id, proposal_id, revision) REFERENCES core.adaptation_proposal_revisions(tenant_id, proposal_id, revision)
);
CREATE TRIGGER immutable_adaptation_setup_item_event BEFORE UPDATE OR DELETE ON core.adaptation_setup_item_events
  FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
