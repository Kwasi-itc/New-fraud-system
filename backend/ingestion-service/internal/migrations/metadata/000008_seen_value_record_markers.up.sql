-- Per-record seen-value markers: for each seen-value set and record, the
-- record's current (entity, value) pair and the ingestion time of the write
-- that gave the record that pair. The decision engine's is_novel reads the
-- marker to anchor "seen before this record" at the record's own sighting,
-- so the record's own contribution to entity_seen_values never makes its
-- value look seen, whether the decision is requested before or after the
-- record is ingested.
--
-- Written in the ingest transaction by the same statement as the sightings
-- (upsertSeenValuesTx): replaced on every sighting (record insert, or an
-- update that changes the pair) and deleted when an update gives the record a
-- NULL entity or value. Writes that leave the pair unchanged do not touch it.
-- Pruned by the retention worker together with the value rows, by
-- sighted_at < now - retention_days.
--
-- Additive and ingestion-owned; nothing here references another service's
-- objects. Statements are re-runnable because the store integration tests
-- apply migration files directly against a shared disposable database.
--
-- Lock note: a new table, index and view. The foreign key takes a brief
-- SHARE ROW EXCLUSIVE lock on seen_value_definitions (blocks definition
-- writes, not reads or ingestion) while the empty table is validated.

CREATE TABLE IF NOT EXISTS core_ingestion.entity_seen_value_records (
  tenant_id UUID NOT NULL,
  definition_id UUID NOT NULL,
  object_id TEXT NOT NULL,
  entity_value TEXT NOT NULL,
  seen_value TEXT NOT NULL,
  sighted_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, definition_id, object_id),
  FOREIGN KEY (tenant_id, definition_id)
    REFERENCES core_ingestion.seen_value_definitions (tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS entity_seen_value_records_retention_idx
  ON core_ingestion.entity_seen_value_records (tenant_id, definition_id, sighted_at);

-- Read contract (decision engine): one row per (set, record), looked up by
-- primary key. Columns are pinned by TestEntitySeenValueRecordsV1ViewContract.
CREATE OR REPLACE VIEW core_ingestion.entity_seen_value_records_v1 AS
SELECT
  r.tenant_id,
  d.name AS set_name,
  r.definition_id,
  d.status AS definition_status,
  r.object_id,
  r.entity_value,
  r.seen_value,
  r.sighted_at
FROM core_ingestion.entity_seen_value_records r
JOIN core_ingestion.seen_value_definitions d
  ON d.tenant_id = r.tenant_id AND d.id = r.definition_id;
