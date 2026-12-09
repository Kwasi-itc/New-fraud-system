-- Carried risk state (STATISTICAL_INTELLIGENCE_PLAN.md section 4.1).
-- Decision-engine owned. Rows are inserted by the set_risk_signal workflow
-- action inside the decision persist transaction. The table is new, so its
-- indexes are built here in the same transaction; the index on the existing
-- core.custom_list_entries table is built CONCURRENTLY in migration 000035.
CREATE TABLE core.risk_signals (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  subject_type TEXT NOT NULL,
  subject_value TEXT NOT NULL,
  signal_name TEXT NOT NULL,
  weight INTEGER NOT NULL,
  source_decision_id UUID NOT NULL,
  source_workflow_action_id UUID NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT risk_signals_subject_type_check CHECK (subject_type ~ '^[a-z][a-z0-9_]{0,63}$'),
  CONSTRAINT risk_signals_signal_name_check CHECK (signal_name ~ '^[a-z0-9][a-z0-9_.:-]{0,99}$'),
  CONSTRAINT risk_signals_subject_value_check CHECK (octet_length(subject_value) BETWEEN 1 AND 512),
  CONSTRAINT risk_signals_weight_check CHECK (weight <> 0 AND weight BETWEEN -1000 AND 1000),
  CONSTRAINT risk_signals_expiry_check CHECK (expires_at > created_at)
);

-- Idempotency: one signal per decision and workflow action. Replaying the
-- same decision persistence inserts nothing new (ON CONFLICT DO NOTHING).
CREATE UNIQUE INDEX risk_signals_source_uidx
  ON core.risk_signals (tenant_id, source_decision_id, source_workflow_action_id);

-- Decision-time read: unexpired signals for one subject. INCLUDE lets the
-- grouped read run as an index-only scan once the visibility map is current.
CREATE INDEX risk_signals_subject_expiry_idx
  ON core.risk_signals (tenant_id, subject_type, subject_value, expires_at)
  INCLUDE (signal_name, weight);

-- Global bounded prune by expiry.
CREATE INDEX risk_signals_expiry_idx
  ON core.risk_signals (expires_at);

-- Optional expiry for custom list entries. Nullable without a default, so this
-- is a catalog-only change that does not rewrite the table.
ALTER TABLE core.custom_list_entries
  ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ NULL;
