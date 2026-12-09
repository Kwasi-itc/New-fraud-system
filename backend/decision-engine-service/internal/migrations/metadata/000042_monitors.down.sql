-- Rolling back would destroy monitor definitions, signals (and their links to
-- cases) and the case delivery outbox. Refuse while any monitor or decision
-- count cursor exists; an operator must decide explicitly (export, then drop
-- by hand).
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM core.monitors)
     OR EXISTS (SELECT 1 FROM core.monitor_decision_count_cursors) THEN
    RAISE EXCEPTION 'monitor data exists; 000042 cannot be rolled back without losing it';
  END IF;
END $$;

DROP TABLE core.monitor_decision_counts;
DROP TABLE core.monitor_decision_count_cursors;
DROP TABLE core.monitor_case_deliveries;
DROP TABLE core.monitor_signal_observations;
DROP TABLE core.monitor_signals;
DROP TABLE core.monitor_group_states;
DROP TABLE core.monitor_evaluations;
DROP TABLE core.monitor_states;
DROP TABLE core.monitors;

COMMIT;
