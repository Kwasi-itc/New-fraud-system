CREATE TABLE core.adaptation_run_requests (
 tenant_id uuid NOT NULL REFERENCES core.tenants(id), id uuid NOT NULL,
 requested_by text NOT NULL CHECK(length(requested_by)>0), idempotency_key uuid NOT NULL,
 status text NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','running','completed','failed')),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(), started_at timestamptz, finished_at timestamptz,
 available_at timestamptz NOT NULL DEFAULT clock_timestamp(), dispatch_attempts integer NOT NULL DEFAULT 0 CHECK(dispatch_attempts>=0),
 run_id uuid, failure_code text,
 PRIMARY KEY(tenant_id,id), UNIQUE(tenant_id,requested_by,idempotency_key),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id),
 CHECK(status NOT IN ('running','completed') OR (run_id IS NOT NULL AND started_at IS NOT NULL)),
 CHECK((status IN ('completed','failed'))=(finished_at IS NOT NULL))
);
CREATE UNIQUE INDEX adaptation_request_active_tenant_idx ON core.adaptation_run_requests(tenant_id)
 WHERE status IN ('queued','running');
CREATE INDEX adaptation_request_dispatch_idx ON core.adaptation_run_requests(available_at,created_at,id)
 WHERE status IN ('queued','running');
CREATE INDEX adaptation_request_page_idx ON core.adaptation_run_requests(tenant_id,created_at DESC,id DESC);
ALTER TABLE core.adaptation_runs ADD COLUMN trigger_source text NOT NULL DEFAULT 'legacy'
 CHECK(trigger_source IN ('legacy','cli','scheduled','manual')),
 ADD COLUMN request_id uuid,
 ADD CONSTRAINT adaptation_run_trigger_request_check CHECK((trigger_source='manual')=(request_id IS NOT NULL)),
 ADD CONSTRAINT adaptation_run_request_fk FOREIGN KEY(tenant_id,request_id) REFERENCES core.adaptation_run_requests(tenant_id,id);
CREATE INDEX adaptation_runs_trigger_idx ON core.adaptation_runs(tenant_id,trigger_source,created_at DESC,id DESC);
