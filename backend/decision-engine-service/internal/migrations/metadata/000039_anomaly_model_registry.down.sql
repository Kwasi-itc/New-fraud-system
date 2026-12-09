-- Rolling back would destroy feature definitions, logged training data,
-- model artifacts and their audit history. Refuse while any registry row
-- exists; an operator must decide explicitly (export, then drop by hand).
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM core.anomaly_feature_sets)
     OR EXISTS (SELECT 1 FROM core.anomaly_aliases)
     OR EXISTS (SELECT 1 FROM core.anomaly_models)
     OR EXISTS (SELECT 1 FROM core.anomaly_feature_log)
     OR EXISTS (SELECT 1 FROM core.decisions WHERE anomaly_lineage IS NOT NULL) THEN
    RAISE EXCEPTION 'anomaly registry data exists; 000039 cannot be rolled back without losing it';
  END IF;
END $$;

DROP VIEW core.anomaly_feature_log_v1;
DROP VIEW core.anomaly_feature_set_versions_v1;
DROP FUNCTION core.anomaly_period_covers(text, timestamptz, timestamptz);
ALTER TABLE core.decisions DROP COLUMN anomaly_lineage;
DROP VIEW core.anomaly_feature_log_partitions;
DROP TABLE core.anomaly_feature_log;
DROP FUNCTION core.anomaly_feature_log_partition_name(date);
DROP TABLE core.anomaly_signals;
DROP TABLE core.anomaly_alias_events;
DROP TABLE core.anomaly_promotion_approvals;
ALTER TABLE core.anomaly_models DROP CONSTRAINT anomaly_models_shadow_alias_fkey;
DROP TABLE core.anomaly_aliases;
ALTER TABLE core.anomaly_training_requests DROP CONSTRAINT anomaly_training_requests_result_fkey;
DROP TABLE core.anomaly_models;
DROP TABLE core.anomaly_training_requests;
DROP TABLE core.anomaly_feature_set_bindings;
DROP TABLE core.anomaly_feature_set_versions;
DROP TABLE core.anomaly_feature_sets;
DROP TABLE core.anomaly_registry_state;
DROP FUNCTION core.guard_anomaly_feature_set_version();
DROP FUNCTION core.guard_anomaly_append_only();
DROP FUNCTION core.guard_anomaly_model();
DROP FUNCTION core.guard_anomaly_promotion_approval();
DROP FUNCTION core.guard_anomaly_training_request();
COMMIT;
