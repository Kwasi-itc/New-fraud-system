-- Decision-engine-owned worker state in the existing shared database.
CREATE TABLE core.adaptation_state (
 tenant_id uuid PRIMARY KEY REFERENCES core.tenants(id),
 last_completed_end timestamptz,
 lease_token uuid,
 lease_until timestamptz,
 CHECK ((lease_token IS NULL) = (lease_until IS NULL))
);
CREATE TABLE core.adaptation_runs (
 tenant_id uuid NOT NULL REFERENCES core.tenants(id), id uuid NOT NULL,
 window_start timestamptz NOT NULL, window_end timestamptz NOT NULL,
 status text NOT NULL CHECK(status IN ('running','collected','completed','failed','validation_failed')),
 evidence jsonb, result jsonb, error text,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,id), CHECK(window_end > window_start)
);
CREATE INDEX adaptation_runs_queue_idx ON core.adaptation_runs(tenant_id,created_at DESC,id);
CREATE TABLE core.adaptation_attempts (
 tenant_id uuid NOT NULL, run_id uuid NOT NULL, attempt integer NOT NULL CHECK(attempt > 0),
 response jsonb NOT NULL, validation jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,run_id,attempt),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id)
);
CREATE TABLE core.adaptation_hourly_summaries (
 tenant_id uuid NOT NULL REFERENCES core.tenants(id),
 source text NOT NULL CHECK(source IN ('ingestion','decisions','rules','investigator_reviews')),
 hour timestamptz NOT NULL, summary jsonb NOT NULL,
 computed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,source,hour)
);
CREATE TABLE core.adaptation_proposals (
 tenant_id uuid NOT NULL, id uuid NOT NULL, run_id uuid NOT NULL,
 fingerprint text NOT NULL CHECK(length(fingerprint)=64),
 status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected','revision_requested')),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,id), UNIQUE(tenant_id,fingerprint),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id)
);
CREATE INDEX adaptation_proposals_queue_idx ON core.adaptation_proposals(tenant_id,created_at DESC,id);
CREATE TABLE core.adaptation_proposal_revisions (
 tenant_id uuid NOT NULL, proposal_id uuid NOT NULL, revision integer NOT NULL CHECK(revision > 0),
 content jsonb NOT NULL, validation jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,proposal_id,revision),
 FOREIGN KEY(tenant_id,proposal_id) REFERENCES core.adaptation_proposals(tenant_id,id)
);
CREATE TABLE core.adaptation_feedback (
 tenant_id uuid NOT NULL, id uuid NOT NULL, proposal_id uuid NOT NULL, revision integer NOT NULL,
 actor_id text NOT NULL CHECK(length(btrim(actor_id))>0),
 action text NOT NULL CHECK(action IN ('approve','reject','request_revision')),
 reason_code text NOT NULL, explanation text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,id),
 FOREIGN KEY(tenant_id,proposal_id,revision) REFERENCES core.adaptation_proposal_revisions(tenant_id,proposal_id,revision),
 CHECK(action='approve' OR (length(btrim(reason_code))>0 AND length(btrim(explanation))>0)),
 CHECK(octet_length(explanation)<=10000)
);
CREATE INDEX adaptation_feedback_window_idx ON core.adaptation_feedback(tenant_id,created_at,id);
CREATE INDEX investigator_reviews_adaptation_window_idx ON core.investigator_reviews(tenant_id,created_at,event_id);
CREATE FUNCTION core.guard_adaptation_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'Adaptation history is immutable'; END $$;
CREATE TRIGGER immutable_adaptation_feedback BEFORE UPDATE OR DELETE ON core.adaptation_feedback
 FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
CREATE TRIGGER immutable_adaptation_revision BEFORE UPDATE OR DELETE ON core.adaptation_proposal_revisions
 FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
CREATE TRIGGER immutable_adaptation_attempt BEFORE UPDATE OR DELETE ON core.adaptation_attempts
 FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
