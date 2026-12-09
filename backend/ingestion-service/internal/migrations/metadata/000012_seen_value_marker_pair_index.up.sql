-- Separate single-statement file so the build runs CONCURRENTLY, outside a
-- transaction, and never blocks ingest writes to entity_seen_value_records.
-- It serves "does a record whose training exclusion status is X hold the
-- pair (entity, value) with a sighting in [from, to)" for one set (the
-- decision engine's exclusion-aware is_novel probe, see the ingestion README
-- "Training exclusions and seen-value sets"). If a build is interrupted it
-- leaves an INVALID index that IF NOT EXISTS would skip: drop it with
-- DROP INDEX CONCURRENTLY core_ingestion.entity_seen_value_records_pair_idx
-- and re-run the migration.
CREATE INDEX CONCURRENTLY IF NOT EXISTS entity_seen_value_records_pair_idx ON core_ingestion.entity_seen_value_records (tenant_id, definition_id, entity_value, seen_value, sighted_at);
