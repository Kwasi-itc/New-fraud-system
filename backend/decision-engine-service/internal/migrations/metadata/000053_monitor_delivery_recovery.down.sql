-- Reverts 000053. Drops the re-drive audit table and the recovery columns
-- (000054's index on them, if still present, is dropped with the columns;
-- revert 000054 first to drop it CONCURRENTLY). Rows keep their status:
-- pending rows are retried by the previous worker's schedule, failed rows
-- stay failed. Catalog-only under a short lock.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
DROP TABLE IF EXISTS core.monitor_delivery_redrives;
ALTER TABLE core.monitor_case_deliveries
  DROP CONSTRAINT IF EXISTS monitor_case_deliveries_failure_class_check,
  DROP CONSTRAINT IF EXISTS monitor_case_deliveries_recovery_check,
  DROP COLUMN IF EXISTS failure_class,
  DROP COLUMN IF EXISTS class_failures,
  DROP COLUMN IF EXISTS failing_since,
  DROP COLUMN IF EXISTS superseded_at,
  DROP COLUMN IF EXISTS redrive_count,
  DROP COLUMN IF EXISTS redriven_at,
  DROP COLUMN IF EXISTS redriven_by;
COMMIT;
