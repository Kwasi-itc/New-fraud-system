-- Trainer submission fence (decision-engine owned; builds on 000039/000040).
--
-- A training request has at most one accepted model: a submission whose
-- parity check passed on submission (parity_result.passed, immutable under
-- core.guard_anomaly_model). Parity-rejected submissions stay as audit rows
-- and do not count. The service checks this while holding the training
-- request row lock (every submission for a request serializes on it); the
-- index is the database backstop and serves the service's lookup of the
-- request's accepted model.
--
-- core.anomaly_models holds at most a few thousand rows per tenant, so the
-- index is built inside this transaction; lock_timeout bounds the SHARE lock
-- that blocks model inserts while it builds.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

CREATE UNIQUE INDEX anomaly_models_training_request_accepted_key
  ON core.anomaly_models (tenant_id, training_request_id)
  WHERE training_request_id IS NOT NULL AND (parity_result ->> 'passed') = 'true';

COMMENT ON INDEX core.anomaly_models_training_request_accepted_key IS
  'At most one accepted (parity-passed) model per training request; see decision-engine README, Trainer protocol.';

COMMIT;
