-- Restores the 000007 state. Consumers that read
-- entity_seen_value_records_v1 (decision engine is_novel) must be rolled back
-- first.
DROP VIEW IF EXISTS core_ingestion.entity_seen_value_records_v1;
DROP TABLE IF EXISTS core_ingestion.entity_seen_value_records;
