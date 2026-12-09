DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM core.adaptation_setup_items) OR EXISTS(SELECT 1 FROM core.adaptation_setup_item_events)
   OR EXISTS(SELECT 1 FROM core.adaptation_tenant_settings)
   OR EXISTS(SELECT 1 FROM core.adaptation_run_requests WHERE mode = 'setup') OR EXISTS(SELECT 1 FROM core.adaptation_runs WHERE mode = 'setup')
   OR EXISTS(SELECT 1 FROM core.adaptation_attempts WHERE generator IS NOT NULL)
   OR EXISTS(SELECT 1 FROM core.adaptation_proposal_revisions WHERE generator_provider IS NOT NULL OR generator_model IS NOT NULL) THEN
  RAISE EXCEPTION 'Preserve AI Assist setup and provider audit records before rollback';
 END IF;
END $$;
DROP TABLE core.adaptation_setup_item_events, core.adaptation_setup_items, core.adaptation_tenant_settings;
ALTER TABLE core.adaptation_proposal_revisions DROP COLUMN generator_provider, DROP COLUMN generator_model;
ALTER TABLE core.adaptation_attempts DROP COLUMN generator;
ALTER TABLE core.adaptation_runs DROP COLUMN mode;
ALTER TABLE core.adaptation_run_requests DROP CONSTRAINT adaptation_request_setup_window_check,
  DROP CONSTRAINT adaptation_request_setup_check, DROP COLUMN setup_description, DROP COLUMN mode;
