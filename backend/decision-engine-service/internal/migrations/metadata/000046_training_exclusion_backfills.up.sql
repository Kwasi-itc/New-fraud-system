-- Training-exclusion backfill (README "Training exclusions", backfill).
-- Decision-engine owned; additive.
--
-- A backfill records the decision_outcome exclusions of a tenant's decisions
-- created before it was requested (decisions persisted before migration
-- 000036, or while exclusion recording was off). It runs as the River job
-- training_exclusion_backfill and walks core.decisions per outcome
-- (block_and_review, then decline) in (created_at, id) keyset order over
-- decisions_tenant_outcome_created_idx. Each batch is one short
-- transaction that locks only this row, inserts through the same statement
-- as the decision transaction (change_seq NULL, keyed by decision id, ON
-- CONFLICT DO NOTHING) and advances the cursor. The sequencer publishes the
-- rows exactly as it publishes live exclusions.
--
-- At most one queued or running backfill per tenant
-- (training_exclusion_backfills_active_key). operation_id makes the start
-- request idempotent.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS core.training_exclusion_backfills (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  operation_id UUID NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed')),
  requested_by TEXT NOT NULL CHECK (octet_length(requested_by) BETWEEN 1 AND 256),
  -- Decisions created before upper_bound are covered; later decisions record
  -- their exclusion in their own transaction.
  upper_bound TIMESTAMPTZ NOT NULL,
  cursor_outcome TEXT NULL CHECK (cursor_outcome IS NULL OR cursor_outcome IN ('block_and_review', 'decline')),
  cursor_created_at TIMESTAMPTZ NULL,
  cursor_decision_id UUID NULL,
  scanned_count BIGINT NOT NULL DEFAULT 0 CHECK (scanned_count >= 0),
  inserted_count BIGINT NOT NULL DEFAULT 0 CHECK (inserted_count >= 0),
  batches INTEGER NOT NULL DEFAULT 0 CHECK (batches >= 0),
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  last_error TEXT NULL CHECK (last_error IS NULL OR octet_length(last_error) <= 2000),
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  started_at TIMESTAMPTZ NULL,
  completed_at TIMESTAMPTZ NULL,
  PRIMARY KEY (tenant_id, id),
  CONSTRAINT training_exclusion_backfills_operation_key UNIQUE (tenant_id, operation_id),
  CONSTRAINT training_exclusion_backfills_cursor_check CHECK (
    (cursor_created_at IS NULL) = (cursor_decision_id IS NULL)
    AND (cursor_created_at IS NULL OR cursor_outcome IS NOT NULL)
  ),
  CONSTRAINT training_exclusion_backfills_completed_check CHECK ((status = 'completed') = (completed_at IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS training_exclusion_backfills_active_key
  ON core.training_exclusion_backfills (tenant_id) WHERE status IN ('queued', 'running');

CREATE INDEX IF NOT EXISTS training_exclusion_backfills_recent_idx
  ON core.training_exclusion_backfills (tenant_id, created_at DESC, id DESC);

COMMIT;
