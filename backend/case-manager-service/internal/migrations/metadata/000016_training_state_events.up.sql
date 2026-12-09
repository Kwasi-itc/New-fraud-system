BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
-- Training-state events tell the decision engine which decisions are linked to
-- a case and how that case was resolved (TRAINING_STATE_CONTRACT.md). Rows are
-- written by triggers in the same transaction as the case/link mutation and its
-- audit event, so every current and future code path emits them atomically.
--
-- Ordering: every event for one decision is written by a transaction holding a
-- lock on that decision's current case row (FOR SHARE from the link trigger,
-- FOR NO KEY UPDATE from the lifecycle UPDATE). nextval() runs while that lock
-- is held, so a later transaction for the same decision always draws a larger
-- value. CACHE 1 is required: per-session caches would break this ordering.
CREATE SEQUENCE IF NOT EXISTS case_manager.training_state_event_seq AS bigint CACHE 1 NO CYCLE;

-- No foreign keys to cases/case_decisions: this is a delivery log that must
-- outlive its source rows. Tenant/case/decision are copied from the triggering
-- row in the same statement, so tenant consistency holds by construction.
CREATE TABLE IF NOT EXISTS case_manager.training_state_events (
 id uuid PRIMARY KEY,
 tenant_id uuid NOT NULL,
 case_id uuid NOT NULL,
 decision_id uuid NOT NULL,
 sequence bigint NOT NULL,
 event text NOT NULL,
 case_status text NULL,
 outcome text NULL,
 occurred_at timestamptz NOT NULL,
 status text NOT NULL DEFAULT 'pending',
 attempts integer NOT NULL DEFAULT 0,
 next_attempt_at timestamptz NOT NULL DEFAULT now(),
 lease_token uuid NULL,
 lease_until timestamptz NULL,
 delivered_at timestamptz NULL,
 last_error text NULL,
 last_http_status integer NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 CONSTRAINT training_state_events_event_check CHECK (event IN ('linked','unlinked','closed','reopened')),
 CONSTRAINT training_state_events_status_check CHECK (status IN ('pending','delivering','delivered','failed')),
 -- Outcome values are deliberately not restricted here: cases.outcome owns that
 -- domain, and a new outcome must never make closing a case fail.
 CONSTRAINT training_state_events_snapshot_check CHECK (
  (event = 'unlinked' AND case_status IS NULL AND outcome IS NULL)
  OR (event IN ('linked','reopened') AND case_status = 'open' AND outcome IS NULL)
  OR (event IN ('linked','closed') AND case_status = 'closed' AND outcome IS NOT NULL))
);
-- Ready-to-claim scan for the delivery lane.
CREATE INDEX IF NOT EXISTS training_state_events_ready_idx
 ON case_manager.training_state_events (next_attempt_at, sequence) WHERE status IN ('pending','delivering');
-- Per-decision head-of-line check, backfill de-duplication and operator lookup.
CREATE INDEX IF NOT EXISTS training_state_events_decision_idx
 ON case_manager.training_state_events (tenant_id, decision_id, sequence);
-- Tenant-scoped operator listing (cmd/outbox -lane training-state).
CREATE INDEX IF NOT EXISTS training_state_events_tenant_status_idx
 ON case_manager.training_state_events (tenant_id, status, sequence);

CREATE OR REPLACE FUNCTION case_manager.emit_training_state_link() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE current_status text; current_outcome text;
BEGIN
 -- Lock every case touched by this link change in id order (the same order the
 -- transfer command uses) before drawing a sequence value. Callers normally
 -- hold FOR UPDATE already, which makes this a no-op.
 IF TG_OP = 'UPDATE' THEN
  PERFORM 1 FROM case_manager.cases c WHERE c.tenant_id = NEW.tenant_id AND c.id IN (OLD.case_id, NEW.case_id) ORDER BY c.id FOR SHARE;
 ELSIF TG_OP = 'DELETE' THEN
  PERFORM 1 FROM case_manager.cases c WHERE c.tenant_id = OLD.tenant_id AND c.id = OLD.case_id FOR SHARE;
 END IF;
 IF TG_OP IN ('UPDATE','DELETE') THEN
  INSERT INTO case_manager.training_state_events (id, tenant_id, case_id, decision_id, sequence, event, case_status, outcome, occurred_at)
  VALUES (gen_random_uuid(), OLD.tenant_id, OLD.case_id, OLD.decision_id, nextval('case_manager.training_state_event_seq'), 'unlinked', NULL, NULL, now());
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') THEN
  SELECT c.status, c.outcome INTO current_status, current_outcome
  FROM case_manager.cases c WHERE c.tenant_id = NEW.tenant_id AND c.id = NEW.case_id FOR SHARE;
  IF NOT FOUND THEN
   RAISE EXCEPTION 'training state: case % not found for tenant %', NEW.case_id, NEW.tenant_id USING ERRCODE = '23503';
  END IF;
  INSERT INTO case_manager.training_state_events (id, tenant_id, case_id, decision_id, sequence, event, case_status, outcome, occurred_at)
  VALUES (gen_random_uuid(), NEW.tenant_id, NEW.case_id, NEW.decision_id, nextval('case_manager.training_state_event_seq'), 'linked',
   CASE WHEN current_status = 'closed' THEN 'closed' ELSE 'open' END,
   CASE WHEN current_status = 'closed' THEN current_outcome END, now());
 END IF;
 RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION case_manager.emit_training_state_lifecycle() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE kind text;
BEGIN
 IF NEW.status = 'closed' AND (OLD.status <> 'closed' OR OLD.outcome IS DISTINCT FROM NEW.outcome) THEN
  kind := 'closed';
 ELSIF OLD.status = 'closed' AND NEW.status <> 'closed' THEN
  kind := 'reopened';
 ELSE
  RETURN NULL; -- pending <-> investigating keeps the case open: no training change.
 END IF;
 -- One set-based statement per case transition, using case_decisions_case_decision_idx.
 INSERT INTO case_manager.training_state_events (id, tenant_id, case_id, decision_id, sequence, event, case_status, outcome, occurred_at)
 SELECT gen_random_uuid(), d.tenant_id, d.case_id, d.decision_id, nextval('case_manager.training_state_event_seq'), kind,
  CASE WHEN kind = 'closed' THEN 'closed' ELSE 'open' END,
  CASE WHEN kind = 'closed' THEN NEW.outcome END, now()
 FROM case_manager.case_decisions d
 WHERE d.tenant_id = NEW.tenant_id AND d.case_id = NEW.id;
 RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS emit_training_state_link ON case_manager.case_decisions;
CREATE TRIGGER emit_training_state_link
 AFTER INSERT OR DELETE ON case_manager.case_decisions
 FOR EACH ROW EXECUTE FUNCTION case_manager.emit_training_state_link();
-- Transfers move a link between cases; rewriting other columns (for example
-- pivot_value in an ON CONFLICT upsert) is not a training-state change.
DROP TRIGGER IF EXISTS emit_training_state_transfer ON case_manager.case_decisions;
CREATE TRIGGER emit_training_state_transfer
 AFTER UPDATE OF case_id ON case_manager.case_decisions
 FOR EACH ROW WHEN (OLD.case_id IS DISTINCT FROM NEW.case_id)
 EXECUTE FUNCTION case_manager.emit_training_state_link();

DROP TRIGGER IF EXISTS emit_training_state_lifecycle ON case_manager.cases;
CREATE TRIGGER emit_training_state_lifecycle
 AFTER UPDATE OF status, outcome ON case_manager.cases
 FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status OR OLD.outcome IS DISTINCT FROM NEW.outcome)
 EXECUTE FUNCTION case_manager.emit_training_state_lifecycle();
COMMIT;
