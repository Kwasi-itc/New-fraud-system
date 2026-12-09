-- Separate single-statement file so the build runs CONCURRENTLY outside a
-- transaction (core.monitor_signals is populated). Serves the open-signal
-- summary for navigation (GET /monitor-signals/summary; README "Monitors",
-- open-signal summary): per kind, an index-only scan of at most cap+1 open
-- signals of one tenant. Partial: only open signals are indexed.
CREATE INDEX CONCURRENTLY IF NOT EXISTS monitor_signals_open_kind_idx ON core.monitor_signals (tenant_id, kind) WHERE state = 'open';
