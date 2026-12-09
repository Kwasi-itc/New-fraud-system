-- Every ingestion replica must run a binary from before 000017 first: newer
-- binaries call this function for every transaction that creates records in
-- a profiled or seen-value table. Older binaries use
-- training_exclusion_capture_periods, which 000017 kept.
DROP FUNCTION IF EXISTS core_ingestion.training_exclusion_cover_created(uuid, text, text, text, text[]);
