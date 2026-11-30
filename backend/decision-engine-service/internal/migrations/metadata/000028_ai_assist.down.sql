DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM core.adaptation_command_receipts) OR EXISTS(SELECT 1 FROM core.adaptation_draft_materializations) OR EXISTS(SELECT 1 FROM core.adaptation_proposal_lineage) OR EXISTS(SELECT 1 FROM core.adaptation_revision_outcomes) THEN
  RAISE EXCEPTION 'Preserve AI Assist audit records before rollback';
 END IF;
END $$;
DROP TRIGGER project_adaptation_proposal ON core.adaptation_proposal_revisions;
DROP TRIGGER project_adaptation_completion ON core.adaptation_runs;
DROP FUNCTION core.project_adaptation_proposal(),core.project_adaptation_completion(),core.project_adaptation_run(uuid,uuid);
DROP TABLE core.adaptation_revision_outcomes,core.adaptation_proposal_lineage,core.adaptation_draft_materializations,core.adaptation_command_receipts,
 core.adaptation_run_events,core.adaptation_run_proposals,core.adaptation_observation_entities,
 core.adaptation_observation_evidence,core.adaptation_observations;
DROP FUNCTION core.guard_adaptation_materialization();
DROP INDEX core.adaptation_runs_status_idx,core.adaptation_proposals_status_idx;
ALTER TABLE core.adaptation_runs DROP COLUMN projection_version,DROP COLUMN observation_count,DROP COLUMN proposal_count,DROP COLUMN stage,DROP COLUMN stage_updated_at,DROP COLUMN safe_failure_code,DROP COLUMN events_compacted;
ALTER TABLE core.adaptation_proposals DROP COLUMN title,DROP COLUMN kind,DROP COLUMN object_type,DROP COLUMN scenario_id,DROP COLUMN baseline_iteration_id,DROP COLUMN review_version;
