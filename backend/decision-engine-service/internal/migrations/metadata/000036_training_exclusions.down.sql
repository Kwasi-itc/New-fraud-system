BEGIN;
SET LOCAL lock_timeout = '5s';
DROP VIEW IF EXISTS core.training_exclusions_v1;
DROP FUNCTION IF EXISTS core.assign_training_exclusion_sequence(integer);
DROP TABLE IF EXISTS core.training_exclusions;
DROP FUNCTION IF EXISTS core.guard_training_exclusion();
DROP SEQUENCE IF EXISTS core.training_exclusion_change_seq;
COMMIT;
