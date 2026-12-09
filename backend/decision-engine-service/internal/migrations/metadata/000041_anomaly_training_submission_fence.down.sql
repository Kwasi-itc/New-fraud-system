-- Drops the one-accepted-model-per-training-request index. No data is lost;
-- the service keeps enforcing the rule under the training request row lock.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS core.anomaly_models_training_request_accepted_key;
COMMIT;
