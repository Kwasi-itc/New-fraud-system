-- Separate single-statement file so the build runs CONCURRENTLY outside a
-- transaction (core.monitor_case_deliveries is populated). Indexes the
-- deliveries that need attention: a failed attempt and not delivered or
-- superseded (README "Monitors", "Case delivery"). Serves the monitor-wide
-- re-drive, the case_delivery_failed self-resolution check and the
-- runtime-metrics class counts. Partial: delivered and superseded rows and
-- rows that never failed are not indexed. Requires 000053.
CREATE INDEX CONCURRENTLY IF NOT EXISTS monitor_case_deliveries_attention_idx ON core.monitor_case_deliveries (tenant_id, monitor_id, created_at, id) INCLUDE (status, failure_class) WHERE failure_class IS NOT NULL AND status <> 'delivered' AND superseded_at IS NULL;
