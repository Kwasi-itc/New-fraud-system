BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
-- Monitor case reads (decision-engine monitor hardening; README "Monitor
-- signals on cases").
--
-- 1. case_monitor_signals_case_created_idx: stable keyset pagination of a
--    case's attached monitor signals (GET .../links/monitor_signals, newest
--    attachment first). case_monitor_signals_case_updated_idx: the "latest
--    signal" summary on the case queue and overview (one descent per case,
--    LIMIT 1) and its capped counts (INCLUDE (state): index-only scans of at
--    most 101 entries per case, whatever the case's history). The primary key (tenant_id, case_id, signal_id) orders by
--    neither. Rows change once per delivered event (low volume), so the
--    second index costs little on the intake path.
-- 2. authorize_case_access_v1 learns owner 'monitor': a case reader may read
--    a decision-engine monitor signal (GET /v1/tenants/{tenantId}/cases/
--    {caseId}/evidence/monitor-signals/{signalId}) only while the signal is
--    attached to that case. The body is otherwise identical to 000015.
--
-- The table is small relative to cases and the build is short; it runs in
-- the migration transaction (no CONCURRENTLY), bounded by lock_timeout.
CREATE INDEX IF NOT EXISTS case_monitor_signals_case_created_idx
 ON case_manager.case_monitor_signals (tenant_id, case_id, created_at DESC, signal_id DESC);
CREATE INDEX IF NOT EXISTS case_monitor_signals_case_updated_idx
 ON case_manager.case_monitor_signals (tenant_id, case_id, updated_at DESC, signal_id DESC) INCLUDE (state);
CREATE OR REPLACE FUNCTION case_manager.authorize_case_access_v1(
 tenant uuid, case_ref uuid, actor text, owner_name text, resource_ref text,
 sid uuid, expected_version bigint, take_locks boolean, read_admin boolean DEFAULT false, capability text DEFAULT 'cases:review')
RETURNS TABLE(allowed boolean,case_status text,inbox_status text)
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE inbox uuid; administrator boolean; linked boolean;
BEGIN
 allowed:=false;case_status:='';inbox_status:='';
 IF take_locks THEN
 IF NOT identity.authorize_capability_v1(actor,tenant,sid,expected_version,capability,true) THEN RETURN NEXT;RETURN;END IF;
 administrator:=identity.authorize_capability_v1(actor,tenant,sid,expected_version,'cases:access-all',true);
 ELSE administrator:=read_admin; END IF;
 IF take_locks THEN
  SELECT c.inbox_id,c.status INTO inbox,case_status FROM case_manager.cases c WHERE c.tenant_id=tenant AND c.id=case_ref FOR UPDATE;
  IF NOT FOUND THEN case_status:='';RETURN NEXT;RETURN;END IF;
  SELECT i.status INTO inbox_status FROM case_manager.inboxes i WHERE i.tenant_id=tenant AND i.id=inbox FOR SHARE;
 ELSE
  SELECT c.inbox_id,c.status INTO inbox,case_status FROM case_manager.cases c WHERE c.tenant_id=tenant AND c.id=case_ref;
  IF NOT FOUND THEN case_status:='';RETURN NEXT;RETURN;END IF;
  SELECT i.status INTO inbox_status FROM case_manager.inboxes i WHERE i.tenant_id=tenant AND i.id=inbox;
 END IF;
 IF NOT administrator AND NOT EXISTS(SELECT 1 FROM case_manager.inbox_users u WHERE u.tenant_id=tenant AND u.inbox_id=inbox AND u.user_id=actor) THEN RETURN NEXT;RETURN;END IF;
 IF owner_name='core' THEN
  SELECT EXISTS(SELECT 1 FROM case_manager.case_decisions l WHERE l.tenant_id=tenant AND l.case_id=case_ref AND l.decision_id::text=resource_ref) INTO linked;
 ELSIF owner_name='screening' THEN
  SELECT EXISTS(SELECT 1 FROM case_manager.case_screenings l JOIN screening.screening_matches m
   ON m.tenant_id=l.tenant_id AND m.screening_id=l.screening_id AND m.id=l.match_id
   WHERE l.tenant_id=tenant AND l.case_id=case_ref AND l.match_id=resource_ref) INTO linked;
 ELSIF owner_name='screening-evidence' THEN
 SELECT EXISTS(SELECT 1 FROM case_manager.case_screenings l WHERE l.tenant_id=tenant AND l.case_id=case_ref AND l.screening_id::text=resource_ref) INTO linked;
 ELSIF owner_name='monitor' THEN
 SELECT EXISTS(SELECT 1 FROM case_manager.case_monitor_signals l WHERE l.tenant_id=tenant AND l.case_id=case_ref AND l.signal_id::text=resource_ref) INTO linked;
 ELSE linked:=false;
 END IF;
 allowed:=coalesce(linked,false);RETURN NEXT;
END $$;
REVOKE ALL ON FUNCTION case_manager.authorize_case_access_v1(uuid,uuid,text,text,text,uuid,bigint,boolean,boolean,text) FROM PUBLIC;
COMMIT;
