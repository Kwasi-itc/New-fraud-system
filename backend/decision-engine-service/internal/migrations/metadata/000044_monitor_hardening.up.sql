-- Monitor hardening (STATISTICAL_INTELLIGENCE_PLAN.md section 3.9,
-- implementation notes; README "Monitors"). Decision-engine owned; additive
-- to 000042.
--
--   * Late data. monitor_states gains rollup_changes_seen (the
--     core_ingestion.rollup_buckets_v1.last_changed_at horizon consumed;
--     ingestion 000010 must be applied before rollup revisions can run, and
--     the engine skips them until it is), the decision-count change cursor
--     and revise_from (the earliest window end still to revise).
--     monitor_evaluation_revisions records the re-evaluations of a window
--     that changed breaches (one row per window, counting revisions).
--   * Decision counts by commit visibility. A statement-level AFTER INSERT
--     trigger on core.decisions copies each decision of a tenant that has a
--     decision-count cursor into monitor_decision_count_feed. Feed rows
--     become visible exactly when the decision commits, so the aggregator
--     (which DELETEs ... RETURNING them under the tenant's cursor lock)
--     counts every committed decision exactly once, however late it
--     commits. Decisions created before the cursor's feed_from are counted by
--     the original created_at keyset backfill; feed_from is set lag ahead of
--     the cursor's creation so no decision is in both or neither path (README
--     "Decision counts"). A fold of a decision into a bucket already
--     reported complete is recorded in monitor_decision_count_changes, which
--     monitors consume to revise affected windows.
--   * Replay jobs. Replays and dry runs run asynchronously in River
--     (monitor_replay). Jobs, their windows and events are kept until
--     expires_at and pruned by monitor_retention.
--   * Reads. An index for the tenant-wide signal list filtered by monitor.
--
-- The new tables are empty, so their indexes are built in this transaction.
-- CREATE TRIGGER on core.decisions takes a SHARE ROW EXCLUSIVE lock (it
-- blocks decision inserts only while the DDL runs); CREATE INDEX on
-- core.monitor_signals blocks signal writes while it builds, which is short
-- for the expected table size. lock_timeout bounds the waits.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

-- Late data -------------------------------------------------------------------

ALTER TABLE core.monitor_states
  -- Rollup monitors: bucket changes with last_changed_at at or before it
  -- have been consumed (database time; README "Late data").
  ADD COLUMN rollup_changes_seen TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- Decision-count monitors: the highest monitor_decision_count_changes.seq
  -- consumed, and the earliest window end still to revise (NULL: none).
  ADD COLUMN decision_change_seen BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN revise_from TIMESTAMPTZ NULL;
-- Existing monitors consume bucket changes from this migration on.

CREATE TABLE core.monitor_evaluation_revisions (
  tenant_id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  reason TEXT NOT NULL CHECK (reason IN ('late_rollup_data', 'late_decisions')),
  revisions INTEGER NOT NULL CHECK (revisions >= 1),
  groups_evaluated INTEGER NOT NULL DEFAULT 0,
  groups_breached INTEGER NOT NULL DEFAULT 0,
  groups_changed INTEGER NOT NULL DEFAULT 0,
  signals_opened INTEGER NOT NULL DEFAULT 0,
  signals_updated INTEGER NOT NULL DEFAULT 0,
  signals_resolved INTEGER NOT NULL DEFAULT 0,
  revised_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, monitor_id, window_end),
  -- Pruned with its evaluation.
  FOREIGN KEY (tenant_id, monitor_id, window_end) REFERENCES core.monitor_evaluations (tenant_id, monitor_id, window_end) ON DELETE CASCADE
);

-- A revised observation keeps the values first evaluated (original_*; NULL
-- breached when the re-read recorded a group that had no observation), so
-- case evidence read "as of" a time before the revision shows what was known
-- then. Nullable columns without defaults: a catalog-only change.
ALTER TABLE core.monitor_signal_observations
  ADD COLUMN revised_at TIMESTAMPTZ NULL,
  ADD COLUMN original_breached BOOLEAN NULL,
  ADD COLUMN original_observed DOUBLE PRECISION NULL,
  ADD COLUMN original_expected DOUBLE PRECISION NULL,
  ADD COLUMN original_statistic DOUBLE PRECISION NULL,
  ADD COLUMN original_threshold DOUBLE PRECISION NULL;

-- Decision counts by commit visibility ------------------------------------------

ALTER TABLE core.monitor_decision_count_cursors
  -- Decisions created at or after feed_from are counted through the feed;
  -- earlier ones by the keyset backfill (position_*).
  ADD COLUMN feed_from TIMESTAMPTZ NULL,
  -- Last monitor_decision_count_changes.seq issued for the tenant (assigned
  -- under the cursor row lock, so in commit order).
  ADD COLUMN change_seq BIGINT NOT NULL DEFAULT 0;
-- Existing cursors: the keyset continues to now() + 5 minutes (the default
-- MONITOR_DECISION_COUNT_LAG), then the feed takes over.
UPDATE core.monitor_decision_count_cursors SET feed_from = greatest(complete_through, now() + interval '5 minutes');
ALTER TABLE core.monitor_decision_count_cursors ALTER COLUMN feed_from SET NOT NULL;

CREATE TABLE core.monitor_decision_count_feed (
  tenant_id UUID NOT NULL,
  decision_id UUID NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  scenario_id UUID NOT NULL,
  outcome TEXT NOT NULL,
  PRIMARY KEY (tenant_id, decision_id)
);

CREATE TABLE core.monitor_decision_count_changes (
  tenant_id UUID NOT NULL,
  seq BIGINT NOT NULL CHECK (seq >= 1),
  -- Buckets [bucket_from, bucket_to) received late decisions.
  bucket_from TIMESTAMPTZ NOT NULL,
  bucket_to TIMESTAMPTZ NOT NULL,
  decisions INTEGER NOT NULL CHECK (decisions >= 1),
  recorded_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, seq),
  CHECK (bucket_from < bucket_to)
);
CREATE INDEX monitor_decision_count_changes_retention_idx ON core.monitor_decision_count_changes (recorded_at);

-- Statement-level: one INSERT ... SELECT per decision insert statement. It
-- reads the tenant's cursor row by primary key without locking it (the
-- aggregator's FOR UPDATE does not block it). Tenants without a
-- decision_counts monitor have no cursor and get no feed rows.
CREATE FUNCTION core.monitor_decision_count_capture() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO core.monitor_decision_count_feed (tenant_id, decision_id, created_at, scenario_id, outcome)
  SELECT n.tenant_id, n.id, n.created_at, n.scenario_id, n.outcome
  FROM new_decisions n
  JOIN core.monitor_decision_count_cursors c ON c.tenant_id = n.tenant_id
  WHERE n.created_at >= c.feed_from;
  RETURN NULL;
END $$;

CREATE TRIGGER monitor_decision_count_capture
  AFTER INSERT ON core.decisions
  REFERENCING NEW TABLE AS new_decisions
  FOR EACH STATEMENT EXECUTE FUNCTION core.monitor_decision_count_capture();

-- Replay jobs ---------------------------------------------------------------------

CREATE TABLE core.monitor_replay_jobs (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  -- replay: a saved monitor (its spec or a proposed one); dry_run: an
  -- unsaved spec.
  kind TEXT NOT NULL CHECK (kind IN ('replay', 'dry_run')),
  monitor_id UUID NULL,
  monitor_version BIGINT NULL,
  proposed_spec BOOLEAN NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
  requested_by TEXT NOT NULL CHECK (octet_length(requested_by) BETWEEN 1 AND 256),
  idempotency_key TEXT NULL CHECK (idempotency_key IS NULL OR octet_length(idempotency_key) BETWEEN 1 AND 128),
  request_hash TEXT NOT NULL,
  spec JSONB NOT NULL CHECK (jsonb_typeof(spec) = 'object' AND octet_length(spec::text) <= 65536),
  range_from TIMESTAMPTZ NOT NULL,
  range_to TIMESTAMPTZ NOT NULL,
  -- The window ends evaluated, fixed at submission.
  first_window_end TIMESTAMPTZ NOT NULL,
  last_window_end TIMESTAMPTZ NOT NULL,
  windows_total INTEGER NOT NULL CHECK (windows_total >= 1),
  windows_done INTEGER NOT NULL DEFAULT 0 CHECK (windows_done >= 0),
  events_total INTEGER NOT NULL DEFAULT 0,
  -- Simulator state after windows_done windows (resume point).
  checkpoint JSONB NULL,
  result JSONB NULL,
  error_code TEXT NOT NULL DEFAULT '' CHECK (octet_length(error_code) <= 64),
  error_message TEXT NOT NULL DEFAULT '' CHECK (octet_length(error_message) <= 2000),
  cancel_requested BOOLEAN NOT NULL DEFAULT false,
  lease_token UUID NULL,
  lease_until TIMESTAMPTZ NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  created_at TIMESTAMPTZ NOT NULL,
  started_at TIMESTAMPTZ NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  finished_at TIMESTAMPTZ NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, id),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id),
  CHECK ((kind = 'replay') = (monitor_id IS NOT NULL)),
  CHECK ((lease_token IS NULL) = (lease_until IS NULL)),
  CHECK (first_window_end <= last_window_end),
  CHECK ((status IN ('succeeded', 'failed', 'cancelled')) = (finished_at IS NOT NULL))
);
-- Idempotent submission per requester.
CREATE UNIQUE INDEX monitor_replay_jobs_idempotency_key ON core.monitor_replay_jobs (tenant_id, requested_by, idempotency_key)
  WHERE idempotency_key IS NOT NULL;
-- Listing (newest first) and the per-tenant active-job limit.
CREATE INDEX monitor_replay_jobs_list_idx ON core.monitor_replay_jobs (tenant_id, created_at DESC, id DESC);
CREATE INDEX monitor_replay_jobs_active_idx ON core.monitor_replay_jobs (tenant_id, status) WHERE status IN ('queued', 'running');
-- TTL prune.
CREATE INDEX monitor_replay_jobs_expiry_idx ON core.monitor_replay_jobs (expires_at);

CREATE TABLE core.monitor_replay_windows (
  tenant_id UUID NOT NULL,
  job_id UUID NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  window_start TIMESTAMPTZ NOT NULL,
  outcome TEXT NOT NULL,
  groups_evaluated INTEGER NOT NULL,
  groups_breached INTEGER NOT NULL,
  groups_truncated BOOLEAN NOT NULL,
  PRIMARY KEY (tenant_id, job_id, window_end),
  FOREIGN KEY (tenant_id, job_id) REFERENCES core.monitor_replay_jobs (tenant_id, id) ON DELETE CASCADE
);

CREATE TABLE core.monitor_replay_events (
  tenant_id UUID NOT NULL,
  job_id UUID NOT NULL,
  seq INTEGER NOT NULL CHECK (seq >= 1),
  window_start TIMESTAMPTZ NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  group_key TEXT NOT NULL,
  action TEXT NOT NULL,
  case_delivery BOOLEAN NOT NULL,
  observed DOUBLE PRECISION NULL,
  expected DOUBLE PRECISION NULL,
  statistic DOUBLE PRECISION NULL,
  threshold DOUBLE PRECISION NULL,
  summary TEXT NOT NULL,
  PRIMARY KEY (tenant_id, job_id, seq),
  FOREIGN KEY (tenant_id, job_id) REFERENCES core.monitor_replay_jobs (tenant_id, id) ON DELETE CASCADE
);

-- Reads ---------------------------------------------------------------------------

-- GET /monitor-signals?monitor_id=: most recently updated first within one
-- monitor (keyset on updated_at, id).
CREATE INDEX monitor_signals_monitor_recent_idx ON core.monitor_signals (tenant_id, monitor_id, updated_at DESC, id DESC);

COMMIT;
