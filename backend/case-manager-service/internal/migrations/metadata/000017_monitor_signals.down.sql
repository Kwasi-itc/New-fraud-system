BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
-- Refuses to roll back while monitor cases exist: never silently delete or
-- misclassify investigation records during downgrade (the constraint below
-- fails validation).
DROP TABLE IF EXISTS case_manager.monitor_signal_receipts;
DROP TABLE IF EXISTS case_manager.case_monitor_signals;
DROP TABLE IF EXISTS case_manager.monitor_case_routes;
ALTER TABLE case_manager.cases DROP CONSTRAINT cases_type_check;
ALTER TABLE case_manager.cases ADD CONSTRAINT cases_type_check
 CHECK (type IN ('decision', 'continuous_screening', 'manual_screening'));
COMMIT;
