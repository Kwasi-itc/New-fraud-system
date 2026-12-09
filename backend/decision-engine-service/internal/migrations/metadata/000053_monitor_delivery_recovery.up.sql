-- Monitor case-delivery recovery (README "Monitors", "Case delivery").
-- Decision-engine owned; additive.
--
-- core.monitor_case_deliveries gains:
--   * failure_class: class of the latest failed attempt: transient (network,
--     408, 425, 429, 5xx), configuration (intake URL missing, signing
--     failure, redirect, 401, 403, 404, 405) or rejected (400, 409, 422 and
--     other 4xx). NULL until an attempt fails; cleared on delivery.
--   * class_failures / failing_since: consecutive failed attempts in that
--     class and when the streak began (the retry schedule's inputs).
--   * superseded_at: a failed row whose signal has since had a later event
--     delivered. The case already holds newer state, so the row is no longer
--     outstanding and cannot be re-driven.
--   * redrive_count / redriven_at / redriven_by: the latest re-drive
--     (POST .../deliveries/redrive), by a human principal's subject.
-- core.monitor_delivery_redrives is the append-only audit of re-drive
-- requests (who, when, scope, what was re-queued). New and empty, so its
-- index is built here.
--
-- Lock profile: ADD COLUMN with no default or a constant default is a
-- catalog-only change under a short ACCESS EXCLUSIVE lock (lock_timeout
-- bounds the wait). The CHECK constraints are added NOT VALID in the same
-- short transaction and validated in a second one, which scans under SHARE
-- UPDATE EXCLUSIVE and does not block reads or writes. The partial index the
-- new reads use is built CONCURRENTLY by 000054.
--
-- Backfill: rows already failed before this migration (the previous worker
-- failed 4xx answers other than 408/429 at once and others after the attempt
-- budget) get a failure_class derived from their last_error, and
-- superseded_at when a later event of the signal was delivered. This touches
-- failed rows only (row locks, one statement in its own transaction); the
-- scan is bounded by the delivery retention (MONITOR_DELIVERY_RETENTION).
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

ALTER TABLE core.monitor_case_deliveries
  ADD COLUMN IF NOT EXISTS failure_class TEXT,
  ADD COLUMN IF NOT EXISTS class_failures INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS failing_since TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS superseded_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS redrive_count INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS redriven_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS redriven_by TEXT;

ALTER TABLE core.monitor_case_deliveries
  DROP CONSTRAINT IF EXISTS monitor_case_deliveries_failure_class_check,
  ADD CONSTRAINT monitor_case_deliveries_failure_class_check
    CHECK (failure_class IS NULL OR failure_class IN ('transient', 'configuration', 'rejected')) NOT VALID,
  DROP CONSTRAINT IF EXISTS monitor_case_deliveries_recovery_check,
  ADD CONSTRAINT monitor_case_deliveries_recovery_check
    CHECK (class_failures >= 0 AND redrive_count >= 0 AND (redriven_by IS NULL OR octet_length(redriven_by) <= 256)
      AND (superseded_at IS NULL OR status = 'failed')) NOT VALID;

CREATE TABLE IF NOT EXISTS core.monitor_delivery_redrives (
  tenant_id UUID NOT NULL,
  id UUID NOT NULL,
  monitor_id UUID NOT NULL,
  -- Set for a single-signal re-drive, NULL for a monitor-wide one.
  signal_id UUID NULL,
  scope TEXT NOT NULL CHECK (scope IN ('signal', 'monitor')),
  requested_by TEXT NOT NULL CHECK (octet_length(requested_by) BETWEEN 1 AND 256),
  requested_at TIMESTAMPTZ NOT NULL,
  requeued INTEGER NOT NULL CHECK (requeued >= 0),
  skipped_superseded INTEGER NOT NULL CHECK (skipped_superseded >= 0),
  skipped_in_flight INTEGER NOT NULL CHECK (skipped_in_flight >= 0),
  truncated BOOLEAN NOT NULL,
  -- The re-queued deliveries (at most the request limit, 200).
  delivery_ids UUID[] NOT NULL CHECK (cardinality(delivery_ids) <= 200),
  PRIMARY KEY (tenant_id, id),
  FOREIGN KEY (tenant_id, monitor_id) REFERENCES core.monitors (tenant_id, id),
  CHECK ((scope = 'signal') = (signal_id IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS monitor_delivery_redrives_monitor_idx ON core.monitor_delivery_redrives (tenant_id, monitor_id, requested_at DESC);

COMMIT;

BEGIN;
SET LOCAL statement_timeout = '600s';
ALTER TABLE core.monitor_case_deliveries VALIDATE CONSTRAINT monitor_case_deliveries_failure_class_check;
ALTER TABLE core.monitor_case_deliveries VALIDATE CONSTRAINT monitor_case_deliveries_recovery_check;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '600s';
UPDATE core.monitor_case_deliveries d SET
  failure_class = CASE
    WHEN d.last_error ~ 'status (408|425|429|5[0-9][0-9])' OR d.last_error LIKE '%transport failed%' OR d.last_error LIKE '%unreadable body%'
      THEN 'transient'
    WHEN d.last_error ~ 'status (3[0-9][0-9]|401|403|404|405)' OR d.last_error LIKE '%not configured%' OR d.last_error LIKE 'sign monitor intake request%'
      THEN 'configuration'
    ELSE 'rejected' END,
  superseded_at = CASE WHEN EXISTS (SELECT 1 FROM core.monitor_case_deliveries l
      WHERE l.tenant_id = d.tenant_id AND l.signal_id = d.signal_id AND l.sequence > d.sequence AND l.status = 'delivered') THEN now() END
WHERE d.status = 'failed' AND d.failure_class IS NULL;
COMMIT;
