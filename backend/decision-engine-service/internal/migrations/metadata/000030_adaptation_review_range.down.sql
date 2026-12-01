DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM core.adaptation_run_requests WHERE window_start IS NOT NULL) THEN
  RAISE EXCEPTION 'Preserve requested review ranges before rollback';
 END IF;
END $$;
ALTER TABLE core.adaptation_run_requests
 DROP CONSTRAINT adaptation_request_window_check,
 DROP COLUMN window_start,
 DROP COLUMN window_end;
