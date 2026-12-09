-- Rolling back restores "no row means enabled". Human opt-in decisions are
-- audit records, so rollback refuses while any exist.
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM core.adaptation_tenant_setting_events WHERE actor_id <> 'migration:000056') THEN
  RAISE EXCEPTION 'Preserve AI Assist opt-in audit records before rollback';
 END IF;
END $$;
DROP TABLE core.adaptation_deployment_info;
ALTER TABLE core.adaptation_tenant_settings ALTER COLUMN model_calls_enabled SET DEFAULT true;
-- Rows the backfill created and nobody changed are equivalent to no row
-- under the old semantics.
DELETE FROM core.adaptation_tenant_settings WHERE updated_by = 'migration:000056' AND version = 1;
DROP TABLE core.adaptation_tenant_setting_events;
