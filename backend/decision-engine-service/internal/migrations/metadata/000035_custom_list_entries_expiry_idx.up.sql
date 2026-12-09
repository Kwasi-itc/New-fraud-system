-- Separate single-statement file so the build runs CONCURRENTLY outside a
-- transaction (same lifecycle as migrations 000031-000033). Partial: only
-- entries that carry an expiry are indexed, for the bounded prune job.
CREATE INDEX CONCURRENTLY IF NOT EXISTS custom_list_entries_expiry_idx ON core.custom_list_entries (expires_at) WHERE expires_at IS NOT NULL;
