DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM core.adaptation_run_requests) THEN
  RAISE EXCEPTION 'Preserve manual review request history before rollback';
 END IF;
END $$;
DROP INDEX core.adaptation_runs_trigger_idx;
ALTER TABLE core.adaptation_runs DROP CONSTRAINT adaptation_run_request_fk, DROP CONSTRAINT adaptation_run_trigger_request_check, DROP COLUMN request_id, DROP COLUMN trigger_source;
DROP TABLE core.adaptation_run_requests;
