-- Ingestion-owned index for bounded, cross-object-type hourly review reads.
CREATE INDEX ingestion_audit_tenant_created_id_idx
 ON core_ingestion.ingestion_audit(tenant_id,created_at,id);
