-- Idempotent creation of profiles and seen-value sets (Idempotency-Key).
--
-- One row per (tenant, endpoint scope, key). request_hash is the SHA-256 of
-- the canonical request; response is the 201 body returned to the first
-- request, replayed with 200 to an identical retry. Rows are pruned after
-- DEFINITION_IDEMPOTENCY_RETENTION (default 7 days) by the
-- definition_idempotency_prune job, in bounded batches using
-- definition_create_idempotency_created_idx.
--
-- Separate from core_ingestion.idempotency_keys (record ingest), which keeps
-- its existing unbounded retention and key space.
--
-- Additive and ingestion-owned; re-runnable (store integration tests apply
-- the files directly). The table is new, so no lock affects existing writes.
CREATE TABLE IF NOT EXISTS core_ingestion.definition_create_idempotency (
  tenant_id UUID NOT NULL,
  scope TEXT NOT NULL,
  key TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  response JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, scope, key),
  CONSTRAINT definition_create_idempotency_scope_check CHECK (scope IN ('profile', 'seen_value_set')),
  CONSTRAINT definition_create_idempotency_key_check CHECK (length(key) BETWEEN 1 AND 255)
);

CREATE INDEX IF NOT EXISTS definition_create_idempotency_created_idx
  ON core_ingestion.definition_create_idempotency (created_at);
