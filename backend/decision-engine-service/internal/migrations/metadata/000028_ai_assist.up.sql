-- Additive decision-owned projections. Frozen run results remain the audit source.
ALTER TABLE core.adaptation_runs ADD COLUMN projection_version integer NOT NULL DEFAULT 0,
 ADD COLUMN observation_count integer NOT NULL DEFAULT 0, ADD COLUMN proposal_count integer NOT NULL DEFAULT 0,
 ADD COLUMN stage text, ADD COLUMN stage_updated_at timestamptz, ADD COLUMN safe_failure_code text,
 ADD COLUMN events_compacted boolean NOT NULL DEFAULT false;
ALTER TABLE core.adaptation_proposals ADD COLUMN title text NOT NULL DEFAULT '',
 ADD COLUMN kind text NOT NULL DEFAULT '', ADD COLUMN object_type text NOT NULL DEFAULT '',
 ADD COLUMN scenario_id uuid, ADD COLUMN baseline_iteration_id uuid,
 ADD COLUMN review_version integer NOT NULL DEFAULT 0;
CREATE INDEX adaptation_runs_status_idx ON core.adaptation_runs(tenant_id,status,created_at DESC,id DESC);
CREATE INDEX adaptation_proposals_status_idx ON core.adaptation_proposals(tenant_id,status,created_at DESC,id DESC);
CREATE TABLE core.adaptation_observations (
 tenant_id uuid NOT NULL, run_id uuid NOT NULL, observation_id text NOT NULL,
 created_at timestamptz NOT NULL, category text NOT NULL, confidence text NOT NULL,
 title text NOT NULL, content jsonb NOT NULL,
 PRIMARY KEY(tenant_id,run_id,observation_id),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id)
);
CREATE INDEX adaptation_observations_page_idx ON core.adaptation_observations(tenant_id,created_at DESC,run_id DESC,observation_id DESC);
CREATE INDEX adaptation_observations_category_idx ON core.adaptation_observations(tenant_id,category,created_at DESC,run_id DESC,observation_id DESC);
CREATE TABLE core.adaptation_observation_evidence (
 tenant_id uuid NOT NULL, run_id uuid NOT NULL, observation_id text NOT NULL,
 evidence_id text NOT NULL, explanation text NOT NULL, record jsonb,
 object_type text GENERATED ALWAYS AS (record->>'object_type') STORED,
 PRIMARY KEY(tenant_id,run_id,observation_id,evidence_id),
 FOREIGN KEY(tenant_id,run_id,observation_id) REFERENCES core.adaptation_observations(tenant_id,run_id,observation_id)
);
CREATE INDEX adaptation_evidence_object_idx ON core.adaptation_observation_evidence(tenant_id,object_type,run_id,observation_id);
CREATE TABLE core.adaptation_observation_entities (
 tenant_id uuid NOT NULL, run_id uuid NOT NULL, observation_id text NOT NULL,
 entity_type text NOT NULL, entity_id text NOT NULL,
 PRIMARY KEY(tenant_id,run_id,observation_id,entity_type,entity_id),
 FOREIGN KEY(tenant_id,run_id,observation_id) REFERENCES core.adaptation_observations(tenant_id,run_id,observation_id)
);
CREATE INDEX adaptation_entities_lookup_idx ON core.adaptation_observation_entities(tenant_id,entity_type,entity_id,run_id,observation_id);
CREATE TABLE core.adaptation_run_proposals (
 tenant_id uuid NOT NULL, run_id uuid NOT NULL, position integer NOT NULL,
 proposal_id uuid NOT NULL, revision integer NOT NULL, duplicate boolean NOT NULL,
 observation_ids jsonb NOT NULL DEFAULT '[]',
 PRIMARY KEY(tenant_id,run_id,position),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id),
 FOREIGN KEY(tenant_id,proposal_id,revision) REFERENCES core.adaptation_proposal_revisions(tenant_id,proposal_id,revision)
);
CREATE INDEX adaptation_occurrences_proposal_idx ON core.adaptation_run_proposals(tenant_id,proposal_id,run_id);
CREATE TABLE core.adaptation_run_events (
 tenant_id uuid NOT NULL, run_id uuid NOT NULL, sequence bigint GENERATED ALWAYS AS IDENTITY,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(), event text NOT NULL, metadata jsonb NOT NULL DEFAULT '{}',
 PRIMARY KEY(tenant_id,run_id,sequence),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id),
 CHECK(octet_length(metadata::text)<=4096)
);
CREATE TABLE core.adaptation_command_receipts (
 tenant_id uuid NOT NULL, proposal_id uuid NOT NULL, actor_id text NOT NULL, operation_id uuid NOT NULL,
 request_hash text NOT NULL, response jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,actor_id,operation_id),
 FOREIGN KEY(tenant_id,proposal_id) REFERENCES core.adaptation_proposals(tenant_id,id)
);
CREATE TABLE core.adaptation_draft_materializations (
 tenant_id uuid NOT NULL, proposal_id uuid NOT NULL, revision integer NOT NULL,
 scenario_id uuid NOT NULL, iteration_id uuid NOT NULL, actor_id text NOT NULL,
 model_revision text NOT NULL, validation jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,proposal_id,revision),
 FOREIGN KEY(tenant_id,proposal_id,revision) REFERENCES core.adaptation_proposal_revisions(tenant_id,proposal_id,revision)
);
-- Owner tables use global UUIDs; triggers additionally verify tenant and parent identity.
CREATE FUNCTION core.guard_adaptation_materialization() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM core.scenarios s JOIN core.scenario_iterations i ON i.scenario_id=s.id AND i.tenant_id=s.tenant_id
  WHERE s.tenant_id=NEW.tenant_id AND s.id=NEW.scenario_id AND i.id=NEW.iteration_id) THEN
  RAISE EXCEPTION 'Invalid tenant scenario materialization' USING ERRCODE='23503';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER adaptation_materialization_tenant BEFORE INSERT ON core.adaptation_draft_materializations
 FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_materialization();
CREATE TRIGGER immutable_adaptation_materialization BEFORE UPDATE OR DELETE ON core.adaptation_draft_materializations FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
CREATE TRIGGER immutable_adaptation_command BEFORE UPDATE OR DELETE ON core.adaptation_command_receipts FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
CREATE TABLE core.adaptation_proposal_lineage (
 tenant_id uuid NOT NULL, proposal_id uuid NOT NULL, parent_proposal_id uuid NOT NULL, feedback_id uuid NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,feedback_id),
 FOREIGN KEY(tenant_id,proposal_id) REFERENCES core.adaptation_proposals(tenant_id,id),
 FOREIGN KEY(tenant_id,parent_proposal_id) REFERENCES core.adaptation_proposals(tenant_id,id),
 FOREIGN KEY(tenant_id,feedback_id) REFERENCES core.adaptation_feedback(tenant_id,id)
);
CREATE TABLE core.adaptation_revision_outcomes (
 tenant_id uuid NOT NULL, feedback_id uuid NOT NULL, run_id uuid NOT NULL,
 outcome text NOT NULL CHECK(outcome IN ('new_proposal','no_change','duplicate')),
 explanation text NOT NULL, proposal_id uuid,
 PRIMARY KEY(tenant_id,feedback_id),
 FOREIGN KEY(tenant_id,feedback_id) REFERENCES core.adaptation_feedback(tenant_id,id),
 FOREIGN KEY(tenant_id,run_id) REFERENCES core.adaptation_runs(tenant_id,id),
 FOREIGN KEY(tenant_id,proposal_id) REFERENCES core.adaptation_proposals(tenant_id,id)
);
CREATE TRIGGER immutable_adaptation_revision_outcome BEFORE UPDATE OR DELETE ON core.adaptation_revision_outcomes FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
CREATE TRIGGER immutable_adaptation_lineage BEFORE UPDATE OR DELETE ON core.adaptation_proposal_lineage FOR EACH ROW EXECUTE FUNCTION core.guard_adaptation_history();
CREATE FUNCTION core.project_adaptation_run(t uuid,r uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE run core.adaptation_runs; o jsonb; e jsonb; n jsonb;
BEGIN
 SELECT * INTO run FROM core.adaptation_runs WHERE tenant_id=t AND id=r FOR UPDATE;
 IF NOT FOUND OR run.status<>'completed' OR run.projection_version>=1 THEN RETURN; END IF;
 IF coalesce((run.result->>'schema_version')::integer,0)>=3 THEN
  FOR o IN SELECT value FROM jsonb_array_elements(coalesce(run.result->'observations','[]')) LOOP
   INSERT INTO core.adaptation_observations VALUES(t,r,o->>'observation_id',run.created_at,o->>'category',o->>'confidence',o->>'title',o-'evidence') ON CONFLICT DO NOTHING;
   FOR e IN SELECT value FROM jsonb_array_elements(coalesce(o->'evidence','[]')) LOOP
    INSERT INTO core.adaptation_observation_evidence(tenant_id,run_id,observation_id,evidence_id,explanation,record) VALUES(t,r,o->>'observation_id',e->>'evidence_id',e->>'explanation',e->'record') ON CONFLICT DO NOTHING;
   END LOOP;
   FOR n IN SELECT value FROM jsonb_array_elements(coalesce(o->'relevant_entities','[]')) LOOP
    INSERT INTO core.adaptation_observation_entities VALUES(t,r,o->>'observation_id',n->>'entity_type',n->>'id') ON CONFLICT DO NOTHING;
   END LOOP;
  END LOOP;
 END IF;
 UPDATE core.adaptation_runs SET projection_version=1,
  observation_count=jsonb_array_length(coalesce(result->'observations','[]')),
  proposal_count=jsonb_array_length(coalesce(result->'proposals','[]')) WHERE tenant_id=t AND id=r;
END $$;
CREATE FUNCTION core.project_adaptation_completion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.status='completed' AND NEW.projection_version=0 THEN PERFORM core.project_adaptation_run(NEW.tenant_id,NEW.id); END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER project_adaptation_completion AFTER UPDATE OF status,result ON core.adaptation_runs FOR EACH ROW EXECUTE FUNCTION core.project_adaptation_completion();
CREATE FUNCTION core.project_adaptation_proposal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE core.adaptation_proposals SET title=NEW.content->>'title',kind=NEW.content->>'kind',object_type=NEW.content->>'object_type',
 scenario_id=nullif(NEW.content->>'scenario_id','')::uuid,baseline_iteration_id=nullif(NEW.content->>'baseline_iteration_id','')::uuid
 WHERE tenant_id=NEW.tenant_id AND id=NEW.proposal_id;
 RETURN NEW;
END $$;
CREATE TRIGGER project_adaptation_proposal AFTER INSERT ON core.adaptation_proposal_revisions FOR EACH ROW EXECUTE FUNCTION core.project_adaptation_proposal();
