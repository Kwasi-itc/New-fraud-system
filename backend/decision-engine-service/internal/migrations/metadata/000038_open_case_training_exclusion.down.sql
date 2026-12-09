-- Rolling back would have to delete open-case exclusions, which the guard
-- trigger forbids (rows are audit records) and which consumers may already
-- have applied. Refuse while any exist; an operator must decide explicitly.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM core.training_exclusions WHERE source = 'open_case') THEN
    RAISE EXCEPTION 'open_case training exclusions exist; 000038 cannot be rolled back without losing them';
  END IF;
END $$;

DROP TABLE core.case_training_states;
DROP INDEX core.training_exclusions_open_case_active_key;

ALTER TABLE core.training_exclusions
  DROP CONSTRAINT training_exclusions_open_case_check,
  DROP CONSTRAINT training_exclusions_reversible_check,
  ADD CONSTRAINT training_exclusions_reversible_check CHECK (reversed_at IS NULL OR source IN ('manual', 'account_period')),
  DROP CONSTRAINT training_exclusions_source_check,
  ADD CONSTRAINT training_exclusions_source_check CHECK (source IN ('decision_outcome', 'investigator_review', 'screening', 'manual', 'account_period'));

COMMENT ON VIEW core.training_exclusions_v1 IS
  'Training exclusions contract v1. Cursor on change_seq (> cursor, ascending); NULL change_seq means not yet sequenced. '
  'scope=record excludes (tenant_id, object_type, object_id); scope=entity_period excludes every record of object_type '
  'whose entity_field = entity_value and period_start <= time_field < period_end. A record is excluded while any active row covers it. '
  'Reversal is one-way and re-enters the feed with a new change_seq. See decision-engine-service README.';
COMMIT;
