-- Reverts 000058: the capture trigger, the feed, the per-minute dashboard
-- counts and the rollup state are dropped. Nothing else reads them; the
-- dashboard decision activity API answers 503 until the migration is applied
-- again (counts then start at the new coverage_from).
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

DROP TRIGGER IF EXISTS dashboard_decision_capture ON core.decisions;
DROP FUNCTION IF EXISTS core.dashboard_decision_capture();
DROP TABLE IF EXISTS core.dashboard_rollup_state;
DROP TABLE IF EXISTS core.dashboard_anomaly_minutes;
DROP TABLE IF EXISTS core.dashboard_rule_hit_minutes;
DROP TABLE IF EXISTS core.dashboard_decision_minutes;
DROP TABLE IF EXISTS core.dashboard_decision_feed;

COMMIT;
