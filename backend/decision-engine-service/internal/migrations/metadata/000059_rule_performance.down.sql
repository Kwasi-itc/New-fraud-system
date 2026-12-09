-- Drops the rule performance read models. They are derived data: the hourly
-- counts are rebuilt by the rollup job (from RULE_PERFORMANCE_BACKFILL_DAYS
-- back) and the case decision facts by re-applying 000059 (backfill from
-- core.case_training_states). No source table is touched.
BEGIN;
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS core.case_decision_facts;
DROP TABLE IF EXISTS core.rule_performance_anomaly_hourly;
DROP TABLE IF EXISTS core.rule_performance_hourly;
DROP TABLE IF EXISTS core.rule_performance_rollup_state;
DROP FUNCTION IF EXISTS core.rule_performance_score_band(numeric);

COMMIT;
