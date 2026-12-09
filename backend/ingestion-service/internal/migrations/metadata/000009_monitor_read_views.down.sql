-- Restores the 000008 state. Decision-engine monitors read these views:
-- roll back decision-engine migration 000042 (or stop its monitor jobs) first.
DROP VIEW IF EXISTS core_ingestion.rollup_pending_deltas_v1;
DROP VIEW IF EXISTS core_ingestion.rollup_buckets_v1;
DROP VIEW IF EXISTS core_ingestion.rollup_definitions_v1;
