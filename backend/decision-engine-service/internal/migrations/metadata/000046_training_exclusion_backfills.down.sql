-- Reverts 000046. Exclusions already written by backfills are kept (they
-- are ordinary decision_outcome rows); only the progress records go.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
DROP TABLE IF EXISTS core.training_exclusion_backfills;
COMMIT;
