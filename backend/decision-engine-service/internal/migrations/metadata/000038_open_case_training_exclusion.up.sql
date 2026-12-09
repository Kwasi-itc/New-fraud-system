-- Open-case training exclusions (STATISTICAL_INTELLIGENCE_PLAN.md section 3.6),
-- fed by case-manager's training-state callback
-- (case-manager-service TRAINING_STATE_CONTRACT.md, POST /internal/case-training-state).
--
-- Row lifecycle. An open-case exclusion can be activated, reversed (case closed
-- as false positive, or decision unlinked) and activated again (case reopened,
-- or the decision linked to another case). Each activation is a NEW row, keyed
-- by source_ref = '<decision_id>:<sequence of the activating event>'. A row is
-- therefore active -> reversed at most once, exactly like manual and
-- account-period rows: the guard trigger from 000036 is unchanged (append-only,
-- immutable identity, final reversal, sequencer-only change_seq), and the
-- core.training_exclusions_v1 consumer contract keeps holding ("rows are state
-- keyed by exclusion_id; reversal is one-way"). A partial unique index keeps at
-- most one active open-case row per decision.
--
-- Locking: 000036, 000037 and this migration ship together; the table is new
-- and small when this runs. The relaxed check constraints are supersets of the
-- old ones, so their validation scan cannot fail on existing rows.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

ALTER TABLE core.training_exclusions
  DROP CONSTRAINT training_exclusions_source_check,
  ADD CONSTRAINT training_exclusions_source_check CHECK (
    source IN ('decision_outcome', 'investigator_review', 'screening', 'manual', 'account_period', 'open_case')),
  -- Reversible by an analyst (manual, account_period) or by the system from a
  -- case training-state event (open_case). Reversal stays one-way per row.
  DROP CONSTRAINT training_exclusions_reversible_check,
  ADD CONSTRAINT training_exclusions_reversible_check CHECK (
    reversed_at IS NULL OR source IN ('manual', 'account_period', 'open_case')),
  ADD CONSTRAINT training_exclusions_open_case_check CHECK (
    source <> 'open_case' OR (decision_id IS NOT NULL AND case_id IS NOT NULL));

CREATE UNIQUE INDEX training_exclusions_open_case_active_key
  ON core.training_exclusions (tenant_id, decision_id)
  WHERE source = 'open_case' AND reversed_at IS NULL;

-- Latest applied case training-state event per decision. Receiver-owned
-- ordering state: an event applies only when its sequence is larger than
-- last_sequence (conditional upsert), in the same transaction as the exclusion
-- change. Rows are kept for unknown decisions too (decision_found = false), so
-- the newest state is never lost.
CREATE TABLE core.case_training_states (
  tenant_id UUID NOT NULL,
  decision_id UUID NOT NULL,
  last_sequence BIGINT NOT NULL,
  last_event_id UUID NOT NULL,
  case_id UUID NOT NULL,
  event TEXT NOT NULL,
  case_status TEXT NULL,
  outcome TEXT NULL,
  occurred_at TIMESTAMPTZ NOT NULL,
  -- Effect the newest event requires: none, active or reversed.
  exclusion_effect TEXT NOT NULL,
  decision_found BOOLEAN NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, decision_id),
  CONSTRAINT case_training_states_sequence_check CHECK (last_sequence > 0),
  CONSTRAINT case_training_states_event_check CHECK (octet_length(event) BETWEEN 1 AND 32),
  CONSTRAINT case_training_states_status_check CHECK (
    (case_status IS NULL AND outcome IS NULL)
    OR (case_status = 'open' AND outcome IS NULL)
    OR (case_status = 'closed' AND outcome IS NOT NULL AND octet_length(outcome) BETWEEN 1 AND 64)),
  CONSTRAINT case_training_states_effect_check CHECK (exclusion_effect IN ('none', 'active', 'reversed'))
);

-- Operator query: states recorded for decisions that did not exist.
CREATE INDEX case_training_states_decision_missing_idx
  ON core.case_training_states (tenant_id, updated_at)
  WHERE NOT decision_found;

COMMENT ON TABLE core.case_training_states IS
  'Newest applied case-manager training-state event per decision (TRAINING_STATE_CONTRACT.md). Decision-engine owned.';

COMMENT ON VIEW core.training_exclusions_v1 IS
  'Training exclusions contract v1. Cursor on change_seq (> cursor, ascending); NULL change_seq means not yet sequenced. '
  'scope=record excludes (tenant_id, object_type, object_id); scope=entity_period excludes every record of object_type '
  'whose entity_field = entity_value and period_start <= time_field < period_end. A record is excluded while any active row covers it. '
  'Reversal is one-way per row and re-enters the feed with a new change_seq; a re-activated open_case exclusion is a new row. '
  'See decision-engine-service README.';
COMMIT;
