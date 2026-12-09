-- Restores the 000012 state. Ingestion binaries that accept Idempotency-Key
-- on profile and seen-value set creation must be rolled back first; stored
-- keys are discarded (a retry after the rollback is a plain create).
DROP TABLE IF EXISTS core_ingestion.definition_create_idempotency;
