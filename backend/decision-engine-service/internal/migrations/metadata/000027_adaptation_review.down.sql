-- Rollback must not silently discard evidence or human feedback.
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM core.adaptation_runs) OR EXISTS(SELECT 1 FROM core.adaptation_state) THEN
  RAISE EXCEPTION 'Export and explicitly clear adaptation state/history before rollback';
 END IF;
END $$;
DROP TABLE core.adaptation_feedback;
DROP TABLE core.adaptation_proposal_revisions;
DROP TABLE core.adaptation_proposals;
DROP TABLE core.adaptation_attempts;
DROP TABLE core.adaptation_hourly_summaries;
DROP TABLE core.adaptation_runs;
DROP TABLE core.adaptation_state;
DROP FUNCTION core.guard_adaptation_history();
DROP INDEX core.investigator_reviews_adaptation_window_idx;
