-- One-statement training exclusion check for records created by an ingest
-- transaction.
--
-- Before this migration the ingest path made up to three round trips per
-- (tenant, table) with created records: training_exclusion_capture_periods
-- (shared per-table advisory lock, then a fresh read of the table's active
-- period exclusions), a Go-built query matching the created rows against the
-- returned periods, and an insert of the matching covers. Each round trip
-- had to finish before the next could be sent, and the rollup delta insert
-- had to wait for all of them because its cover probe must see the new
-- covers. training_exclusion_cover_created does the same work in one call,
-- so the ingest transaction can send it, the delta insert and the seen-value
-- upsert in one pipeline: statements of a pipeline run in order, and each
-- one takes its own snapshot, so the delta insert sees the covers.
--
-- Semantics are those of the three statements it replaces:
--   * the shared lock on training_exclusion_table_lock_key orders "a record
--     is created" against consumer decisions that depend on a record not
--     existing yet; it is taken after the tenant writes (the function is
--     called at the end of the transaction), never while waiting for a row
--     lock;
--   * VOLATILE: every statement in the body takes a new READ COMMITTED
--     snapshot after the lock is granted, so it sees every period whose start
--     committed before this transaction could proceed;
--   * the predicate is the one the consumer's expansion uses
--     (periodEntityPredicate / periodTimePredicate in
--     training_exclusion_capture.go): entity column compared as text to
--     entity_value, period_start <= time column < period_end.
--     TestTrainingExclusionCoverFunctionMatchesExpansion pins the two
--     definitions to the same result across column types;
--   * covers are inserted in primary-key order, ON CONFLICT DO NOTHING.
--
-- A table without active period exclusions costs the lock and one probe of
-- training_exclusion_state_capture_idx; the dynamic statement is built and
-- planned only for tables with active periods, once per (entity field, time
-- field) pair.
--
-- Identifiers come from the caller (schema, lookup field) and from
-- training_exclusion_state (entity and time fields, validated against the
-- tenant table by the consumer before a period becomes active); all are
-- quoted with %I. Values are bound with USING.
--
-- training_exclusion_capture_periods is kept: ingestion binaries from before
-- this migration call it during a rolling deployment. Additive; no table is
-- touched, so the only lock is the catalog row of the new function.
CREATE OR REPLACE FUNCTION core_ingestion.training_exclusion_cover_created(
  p_tenant_id uuid,
  p_object_type text,
  p_schema text,
  p_lookup_field text,
  p_object_ids text[]
)
RETURNS integer
LANGUAGE plpgsql VOLATILE
AS $$
DECLARE
  pair record;
  covered integer := 0;
  n integer;
BEGIN
  PERFORM pg_advisory_xact_lock_shared(core_ingestion.training_exclusion_table_lock_key(p_tenant_id, p_object_type));
  FOR pair IN
    SELECT DISTINCT s.entity_field, s.time_field
    FROM core_ingestion.training_exclusion_state s
    WHERE s.tenant_id = p_tenant_id
      AND s.object_type = p_object_type
      AND s.scope = 'entity_period'
      AND s.state IN ('expanding', 'applied')
    ORDER BY s.entity_field, s.time_field
  LOOP
    EXECUTE format(
      'INSERT INTO core_ingestion.training_excluded_records (tenant_id, object_type, object_id, exclusion_id)
       SELECT $1, $2, r.%1$I::text, s.exclusion_id
       FROM %2$I.%3$I r
       JOIN core_ingestion.training_exclusion_state s
         ON s.tenant_id = $1 AND s.object_type = $2 AND s.scope = ''entity_period''
        AND s.state IN (''expanding'', ''applied'')
        AND s.entity_field = $4 AND s.time_field = $5
        AND r.%4$I::text = s.entity_value
        AND r.%5$I >= s.period_start AND r.%5$I < s.period_end
       WHERE r.%1$I = ANY ($3)
       ORDER BY 3, 4
       ON CONFLICT (tenant_id, object_type, object_id, exclusion_id) DO NOTHING',
      p_lookup_field, p_schema, p_object_type, pair.entity_field, pair.time_field)
    USING p_tenant_id, p_object_type, p_object_ids, pair.entity_field, pair.time_field;
    GET DIAGNOSTICS n = ROW_COUNT;
    covered := covered + n;
  END LOOP;
  RETURN covered;
END $$;
