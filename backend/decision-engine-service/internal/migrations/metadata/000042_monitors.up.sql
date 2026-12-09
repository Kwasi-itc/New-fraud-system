-- Monitors (STATISTICAL_INTELLIGENCE_PLAN.md section 3.9 and 4.4, Phase 6).
-- Decision-engine owned. A monitor is data: a metric source (ingestion rollup
-- buckets read through core_ingestion.rollup_*_v1, or the decision counts kept
-- here), a grouping, a window and schedule, and a threshold or change-point
-- test. A firing monitor opens a detection signal; signals reach case-manager
-- through the monitor-signal intake contract (outbox below).
--
--   * monitors: the authored definition (spec JSONB validated by the service),
--     optimistic concurrency through version;
--   * monitor_states: evaluation state per monitor, separate from the
--     definition so authoring and evaluation do not contend for one row. The
--     watermark (last evaluated window end) and a lease (token, expiry) make
--     each window evaluated once and forbid two concurrent evaluations of one
--     monitor;
--   * monitor_evaluations: one row per evaluated (or skipped) window; the
--     primary key on (monitor, window_end) is a second, structural guard
--     against evaluating a window twice;
--   * monitor_group_states: consecutive-breach streaks per group (only groups
--     with a streak have a row);
--   * monitor_signals: detection signals (one open per monitor and group) and
--     operational signals (one open per monitor and code);
--   * monitor_signal_observations: the windows a group breached (fired
--     windows are excluded from later change-point baselines) and every
--     window evaluated while a signal was open (its evidence trail);
--   * monitor_case_deliveries: outbox of signal events for case-manager;
--   * monitor_decision_count_cursors / monitor_decision_counts: incremental
--     15-minute decision counts per tenant, scenario and outcome, maintained
--     off the decision path by a periodic job reading core.decisions once.
--
-- All tables are new and empty, so their indexes are built inside this
-- transaction. lock_timeout bounds the catalog locks.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

CREATE TABLE core.monitors (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  name TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9_]{0,62}$'),
  description TEXT NOT NULL DEFAULT '' CHECK (octet_length(description) <= 2000),
  status TEXT NOT NULL CHECK (status IN ('enabled', 'disabled', 'archived')),
  kind TEXT NOT NULL CHECK (kind IN ('threshold', 'change_point')),
  severity TEXT NOT NULL CHECK (severity IN ('low', 'medium', 'high', 'critical')),
  source_type TEXT NOT NULL CHECK (source_type IN ('rollup', 'decision_counts')),
  rollup_definition_id UUID NULL,
  spec JSONB NOT NULL CHECK (jsonb_typeof(spec) = 'object' AND octet_length(spec::text) <= 65536),
  version BIGINT NOT NULL CHECK (version >= 1),
  created_at TIMESTAMPTZ NOT NULL,
  created_by TEXT NOT NULL CHECK (octet_length(created_by) BETWEEN 1 AND 256),
  updated_at TIMESTAMPTZ NOT NULL,
  updated_by TEXT NOT NULL CHECK (octet_length(updated_by) BETWEEN 1 AND 256),
  archived_at TIMESTAMPTZ NULL,
  PRIMARY KEY (tenant_id, id),
  CHECK ((source_type = 'rollup') = (rollup_definition_id IS NOT NULL)),
  CHECK ((status = 'archived') = (archived_at IS NOT NULL))
);

-- A name is unique among a tenant's live monitors; archiving frees it.
CREATE UNIQUE INDEX monitors_live_name_key ON core.monitors (tenant_id, name) WHERE status <> 'archived';
-- Listing: keyset on (name, id) per tenant.
CREATE INDEX monitors_list_idx ON core.monitors (tenant_id, name, id);

CREATE TABLE core.monitor_states (
  tenant_id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  enabled BOOLEAN NOT NULL,
  spec_version BIGINT NOT NULL,
  -- End of the last evaluated (or deliberately skipped) window. Windows are
  -- evaluated in order; the next window ends at watermark + step.
  watermark TIMESTAMPTZ NOT NULL,
  next_due_at TIMESTAMPTZ NOT NULL,
  lease_token UUID NULL,
  lease_until TIMESTAMPTZ NULL,
  consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
  last_error TEXT NOT NULL DEFAULT '' CHECK (octet_length(last_error) <= 2000),
  last_attempt_at TIMESTAMPTZ NULL,
  last_success_at TIMESTAMPTZ NULL,
  -- Why the next window is not evaluated yet ('' when nothing is waiting):
  -- source_not_ready, source_not_settled, decision_counts_not_settled.
  waiting_reason TEXT NOT NULL DEFAULT '' CHECK (octet_length(waiting_reason) <= 64),
  waiting_since TIMESTAMPTZ NULL,
  PRIMARY KEY (tenant_id, monitor_id),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id),
  CHECK ((lease_token IS NULL) = (lease_until IS NULL))
);

-- The scheduler's due scan across tenants: enabled monitors in next_due_at
-- order (leased rows are filtered by lease_until).
CREATE INDEX monitor_states_due_idx ON core.monitor_states (next_due_at, tenant_id, monitor_id) WHERE enabled;

CREATE TABLE core.monitor_evaluations (
  tenant_id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  window_start TIMESTAMPTZ NOT NULL,
  spec_version BIGINT NOT NULL,
  -- evaluated: the window was evaluated; suppressed: evaluated inside a
  -- suppression window (no signal changes); skipped_gap: the watermark jumped
  -- over windows older than the catch-up bound; skipped_retention: the
  -- source no longer holds the window's buckets.
  outcome TEXT NOT NULL CHECK (outcome IN ('evaluated', 'suppressed', 'skipped_gap', 'skipped_retention')),
  groups_evaluated INTEGER NOT NULL DEFAULT 0,
  groups_breached INTEGER NOT NULL DEFAULT 0,
  groups_truncated BOOLEAN NOT NULL DEFAULT false,
  signals_opened INTEGER NOT NULL DEFAULT 0,
  signals_updated INTEGER NOT NULL DEFAULT 0,
  signals_resolved INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  evaluated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, monitor_id, window_end),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id),
  CHECK (window_start < window_end)
);
-- Retention prune by evaluated_at.
CREATE INDEX monitor_evaluations_retention_idx ON core.monitor_evaluations (evaluated_at);

CREATE TABLE core.monitor_group_states (
  tenant_id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  group_key TEXT NOT NULL CHECK (octet_length(group_key) <= 512),
  breach_streak INTEGER NOT NULL CHECK (breach_streak >= 1),
  last_window_end TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, monitor_id, group_key),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id)
);

CREATE TABLE core.monitor_signals (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('detection', 'operational')),
  -- detection: 'fired'. operational: group_cap_exceeded, source_unavailable,
  -- source_not_settled, evaluation_failing, case_delivery_failed,
  -- windows_skipped.
  code TEXT NOT NULL CHECK (code ~ '^[a-z][a-z0-9_]{0,63}$'),
  group_key TEXT NOT NULL DEFAULT '' CHECK (octet_length(group_key) <= 512),
  state TEXT NOT NULL CHECK (state IN ('open', 'resolved')),
  severity TEXT NOT NULL CHECK (severity IN ('low', 'medium', 'high', 'critical')),
  spec_version BIGINT NOT NULL,
  first_window_start TIMESTAMPTZ NULL,
  first_window_end TIMESTAMPTZ NULL,
  last_window_end TIMESTAMPTZ NULL,
  last_breach_window_end TIMESTAMPTZ NULL,
  windows_breached INTEGER NOT NULL DEFAULT 0,
  normal_streak INTEGER NOT NULL DEFAULT 0,
  observed DOUBLE PRECISION NULL,
  expected DOUBLE PRECISION NULL,
  statistic DOUBLE PRECISION NULL,
  threshold DOUBLE PRECISION NULL,
  peak_observed DOUBLE PRECISION NULL,
  detail JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(detail) = 'object'),
  case_id UUID NULL,
  delivery_sequence INTEGER NOT NULL DEFAULT 0,
  last_update_delivered_at TIMESTAMPTZ NULL,
  opened_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  resolved_at TIMESTAMPTZ NULL,
  resolution TEXT NOT NULL DEFAULT '' CHECK (octet_length(resolution) <= 64),
  PRIMARY KEY (tenant_id, id),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id),
  CHECK ((state = 'resolved') = (resolved_at IS NOT NULL))
);

-- One open signal per monitor, kind, code and group.
CREATE UNIQUE INDEX monitor_signals_open_key ON core.monitor_signals (tenant_id, monitor_id, kind, code, group_key) WHERE state = 'open';
-- Per-monitor listing (most recent first).
CREATE INDEX monitor_signals_monitor_idx ON core.monitor_signals (tenant_id, monitor_id, opened_at DESC, id DESC);
-- Tenant-wide listing and the AI Assist evidence read (most recent first).
CREATE INDEX monitor_signals_recent_idx ON core.monitor_signals (tenant_id, updated_at DESC, id DESC);

CREATE TABLE core.monitor_signal_observations (
  tenant_id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  group_key TEXT NOT NULL,
  window_start TIMESTAMPTZ NOT NULL,
  window_end TIMESTAMPTZ NOT NULL,
  signal_id UUID NULL,
  breached BOOLEAN NOT NULL,
  observed DOUBLE PRECISION NULL,
  expected DOUBLE PRECISION NULL,
  statistic DOUBLE PRECISION NULL,
  threshold DOUBLE PRECISION NULL,
  baseline_points INTEGER NULL,
  recorded_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, monitor_id, window_start, group_key),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id)
);
-- The signal's evidence trail.
CREATE INDEX monitor_signal_observations_signal_idx ON core.monitor_signal_observations (tenant_id, signal_id, window_start) WHERE signal_id IS NOT NULL;
-- Retention prune.
CREATE INDEX monitor_signal_observations_retention_idx ON core.monitor_signal_observations (recorded_at);

CREATE TABLE core.monitor_case_deliveries (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  signal_id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  sequence INTEGER NOT NULL CHECK (sequence >= 1),
  event TEXT NOT NULL CHECK (event IN ('opened', 'updated', 'resolved')),
  payload JSONB NOT NULL CHECK (jsonb_typeof(payload) = 'object'),
  status TEXT NOT NULL CHECK (status IN ('pending', 'delivered', 'failed')),
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  available_at TIMESTAMPTZ NOT NULL,
  lease_until TIMESTAMPTZ NULL,
  last_error TEXT NOT NULL DEFAULT '' CHECK (octet_length(last_error) <= 2000),
  case_id UUID NULL,
  created_at TIMESTAMPTZ NOT NULL,
  delivered_at TIMESTAMPTZ NULL,
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, signal_id, sequence),
  FOREIGN KEY (tenant_id, signal_id) REFERENCES core.monitor_signals (tenant_id, id)
);
-- The delivery poller's scan of due rows across tenants.
CREATE INDEX monitor_case_deliveries_due_idx ON core.monitor_case_deliveries (available_at, tenant_id, id) WHERE status = 'pending';
-- Retention prune of finished rows.
CREATE INDEX monitor_case_deliveries_retention_idx ON core.monitor_case_deliveries (created_at) WHERE status <> 'pending';

CREATE TABLE core.monitor_decision_count_cursors (
  tenant_id UUID NOT NULL PRIMARY KEY,
  -- Counts are complete for decisions created in [coverage_start, complete_through).
  coverage_start TIMESTAMPTZ NOT NULL,
  complete_through TIMESTAMPTZ NOT NULL,
  -- Keyset position of the last decision folded in.
  position_created_at TIMESTAMPTZ NOT NULL,
  position_id UUID NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  CHECK (complete_through >= coverage_start)
);

CREATE TABLE core.monitor_decision_counts (
  tenant_id UUID NOT NULL,
  bucket_start TIMESTAMPTZ NOT NULL,
  scenario_id UUID NOT NULL,
  outcome TEXT NOT NULL,
  decisions BIGINT NOT NULL CHECK (decisions >= 0),
  PRIMARY KEY (tenant_id, bucket_start, scenario_id, outcome)
);

COMMIT;
