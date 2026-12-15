"""Optional integration tests; always create/drop a uniquely named database.

Only ADAPTATION_TEST_DATABASE_URL is read, never application DATABASE_URL.
"""
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import tempfile
import threading
import unittest
from uuid import uuid4

from adaptation_review.config import Config, cutoff
from adaptation_review.store import Store, Busy


@unittest.skipUnless(os.environ.get("ADAPTATION_TEST_DATABASE_URL"), "isolated PostgreSQL test URL not supplied")
class PostgresTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        import psycopg
        from psycopg import sql
        from psycopg.conninfo import conninfo_to_dict, make_conninfo
        cls.admin = psycopg.connect(os.environ["ADAPTATION_TEST_DATABASE_URL"], autocommit=True)
        cls.database = "adaptation_test_" + uuid4().hex
        cls.admin.execute(sql.SQL("CREATE DATABASE {}").format(sql.Identifier(cls.database)))
        options = conninfo_to_dict(os.environ["ADAPTATION_TEST_DATABASE_URL"])
        options["dbname"] = cls.database
        cls.dsn = make_conninfo(**options)
        cls.db = psycopg.connect(cls.dsn, autocommit=True)
        backend = Path(__file__).resolve().parents[4]
        try:
            for service in ("data-model-service", "ingestion-service", "decision-engine-service"):
                for migration in sorted((backend / service / "internal/migrations/metadata").glob("*.up.sql")):
                    cls.db.execute(migration.read_text(encoding="utf-8"))
            # Exercise clean owner rollback/reapply before inserting any data.
            for service, version in (("decision-engine-service", "000056_adaptation_model_calls_opt_in"),("decision-engine-service", "000055_adaptation_setup_assistant"),("decision-engine-service", "000030_adaptation_review_range"),("decision-engine-service", "000029_adaptation_manual_runs"),("decision-engine-service", "000028_ai_assist"), ("decision-engine-service", "000027_adaptation_review"), ("ingestion-service", "000004_adaptation_audit_window")):
                directory = backend / service / "internal/migrations/metadata"
                cls.db.execute((directory / (version + ".down.sql")).read_text(encoding="utf-8"))
            for service, version in (("ingestion-service", "000004_adaptation_audit_window"), ("decision-engine-service", "000027_adaptation_review"), ("decision-engine-service", "000028_ai_assist"),("decision-engine-service", "000029_adaptation_manual_runs"),("decision-engine-service", "000030_adaptation_review_range"),("decision-engine-service", "000055_adaptation_setup_assistant"),("decision-engine-service", "000056_adaptation_model_calls_opt_in")):
                cls.db.execute((backend / service / "internal/migrations/metadata" / (version + ".up.sql")).read_text(encoding="utf-8"))
        except Exception:
            cls.tearDownClass()
            raise

    @classmethod
    def tearDownClass(cls):
        from psycopg import sql
        cls.db.close()
        cls.admin.execute(sql.SQL("DROP DATABASE {} WITH (FORCE)").format(sql.Identifier(cls.database)))
        cls.admin.close()

    def setUp(self):
        self.tenant, self.other = str(uuid4()), str(uuid4())
        for tenant in (self.tenant, self.other):
            self.db.execute("INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) VALUES(%s,'test',%s,'active',now(),now())", (tenant, "test_" + tenant.replace("-", "")))
            # AI Assist is opt-in (migration 000056): fixture tenants have opted in.
            self.model_calls(tenant, True)
        self.directory = tempfile.TemporaryDirectory()
        self.config = Config(["/test/helper"], ["/test/codex"], self.directory.name, self.directory.name,
                             evidence_fields={"transactions": ["amount", "currency"]})
        self.stores = []

    def tearDown(self):
        for store in self.stores: store.close()
        self.directory.cleanup()

    def model_calls(self, tenant, enabled):
        self.db.execute("""INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,updated_by) VALUES(%s,%s,'fixture-admin')
            ON CONFLICT(tenant_id) DO UPDATE SET model_calls_enabled=excluded.model_calls_enabled""", (tenant, enabled))

    def store(self, tenant=None, **kwargs):
        value = Store(self.dsn, self.config, tenant or self.tenant, **kwargs)
        self.stores.append(value)
        return value

    def manual_request(self, tenant=None, created=None, start=None, end=None):
        request=str(uuid4())
        self.db.execute("INSERT INTO core.adaptation_run_requests(tenant_id,id,requested_by,idempotency_key,created_at,window_start,window_end) VALUES(%s,%s,'fixture-user',%s,coalesce(%s,clock_timestamp()),%s,%s)",(tenant or self.tenant,request,str(uuid4()),created,start,end))
        return request

    def test_manual_dispatch_executes_queued_review_and_exports_its_identity(self):
        import json
        import subprocess
        import sys
        from dataclasses import asdict, replace
        from unittest.mock import patch
        from adaptation_review.service import Scheduler, ServiceConfig
        scheduled=self.store(trigger_source='scheduled');scheduled.claim();scheduled.finish({'proposals':[]},[])
        checkpoint=scheduled.end
        requested_start=checkpoint-timedelta(hours=6)
        request=self.manual_request(created=checkpoint+timedelta(minutes=10),start=requested_start,end=checkpoint)
        root=Path(self.directory.name)
        contract=root/'fixture_contract.py'
        contract.write_text('import json; print(json.dumps({"model":{"RevisionID":"fixture","Tables":{}},"aggregate_policy":{"mode":"enabled"},"rule_functions":[],"validations":[]}))',encoding='utf-8')
        codex=root/'fixture_codex.py'
        codex.write_text('''import json,os,sys
from pathlib import Path
assert 'DATABASE_URL' not in os.environ
sys.stdin.read()
value={'schema_version':4,'revision_responses':[],'summary':'Fixture manual review','limitations':['Test fixture, no model call'],'observations':[],'proposals':[]}
Path(sys.argv[sys.argv.index('--output-last-message')+1]).write_text(json.dumps(value),encoding='utf-8')
print(json.dumps({'type':'turn.completed','usage':{'input_tokens':0,'output_tokens':0}}))
''',encoding='utf-8')
        config=replace(self.config,contract_command=[sys.executable,str(contract)],codex_command=[sys.executable,str(codex)])
        file=root/'manual-config.json';file.write_text(json.dumps(asdict(config)),encoding='utf-8')
        scheduler=Scheduler(file,ServiceConfig(poll_seconds=1));scheduler.log.echo=False
        popen=subprocess.Popen
        def quiet_worker(*args,**kwargs):return popen(*args,**kwargs,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        with patch.dict(os.environ,{'DATABASE_URL':self.dsn}),patch('adaptation_review.service.subprocess.Popen',quiet_worker):
            result=scheduler.dispatch_manual()
        self.assertEqual(result['status'],'succeeded')
        self.assertTrue(scheduler.recheck_due.is_set())
        status,run_id=self.db.execute('SELECT status,run_id::text FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone()
        self.assertEqual(status,'completed')
        report=json.loads((root/self.tenant/run_id/'review-report.json').read_text(encoding='utf-8'))
        self.assertEqual(report['trigger_source'],'manual')
        self.assertEqual(report['request_id'],request)
        self.assertEqual(report['input']['window']['from'],requested_start.isoformat())
        self.assertEqual(report['input']['window']['to'],checkpoint.isoformat())
        self.assertFalse(report['run_summary']['checkpoint_advanced'])
        self.assertEqual(self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s',(self.tenant,)).fetchone()[0],checkpoint)

    def test_explicit_range_waits_for_ingestion_without_consuming_startup_retries(self):
        from adaptation_review.manual_queue import reserve_request
        # Force a deterministic not-ready range independent of the test minute.
        end=datetime.now(timezone.utc).replace(minute=0,second=0,microsecond=0)
        start=end-timedelta(hours=1)
        request=self.manual_request(start=start,end=end)
        self.assertIsNone(reserve_request(self.dsn,30,ingestion_delay_minutes=1440))
        self.assertEqual(self.db.execute('SELECT status,dispatch_attempts FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone(),('queued',0))
        from dataclasses import replace
        delayed=Store(self.dsn,replace(self.config,ingestion_delay_minutes=1440),self.tenant,request_id=request)
        self.stores.append(delayed)
        self.assertIsNone(delayed.claim())
        self.assertEqual(self.db.execute('SELECT count(*) FROM core.adaptation_runs WHERE tenant_id=%s',(self.tenant,)).fetchone()[0],0)
        self.assertEqual(reserve_request(self.dsn,30,ingestion_delay_minutes=0)['request_id'],request)
        ready=Store(self.dsn,replace(self.config,ingestion_delay_minutes=0),self.tenant,request_id=request)
        self.stores.append(ready)
        self.assertEqual(ready.claim(),(start,end))
        ready.finish({'proposals':[]},[])

    def test_two_dispatchers_reserve_one_manual_request(self):
        from adaptation_review.manual_queue import reserve_request

        request = self.manual_request()
        ready = threading.Barrier(2)

        def reserve():
            ready.wait(timeout=5)
            return reserve_request(self.dsn, 30)

        # Other cases in this disposable database may leave unrelated requests due.
        with self.db.transaction():
            self.db.execute('SELECT id FROM core.adaptation_run_requests WHERE id <> %s FOR UPDATE', (request,)).fetchall()
            with ThreadPoolExecutor(max_workers=2) as pool:
                attempts = [pool.submit(reserve) for _ in range(2)]
                reservations = [value for attempt in attempts if (value := attempt.result()) is not None]
        self.assertEqual(reservations, [{'request_id': request, 'tenant_id': self.tenant}])
        self.assertEqual(self.db.execute('SELECT dispatch_attempts FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',
                                         (self.tenant, request)).fetchone()[0], 1)
        reviewer = self.store(request_id=request)
        self.assertIsNotNone(reviewer.claim())
        reviewer.finish({'proposals': []}, [])
        self.assertIsNone(self.store(request_id=request).claim())

    def test_historical_manual_range_includes_later_feedback_available_at_request_time(self):
        from test_review import response
        scheduled=self.store();scheduled.claim();scheduled.finish(response(),[{'valid':True}])
        proposal=self.db.execute('SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        feedback=str(uuid4())
        stamp=datetime.now(timezone.utc)-timedelta(seconds=1)
        self.db.execute("INSERT INTO core.adaptation_feedback(tenant_id,id,proposal_id,revision,actor_id,action,reason_code,explanation,created_at) VALUES(%s,%s,%s,1,'reviewer','reject','legitimate_behavior','Exclude legitimate payroll batches',%s)",(self.tenant,feedback,proposal,stamp))
        end=scheduled.end-timedelta(days=2)
        request=self.manual_request(start=end-timedelta(hours=6),end=end)
        manual=self.store(request_id=request);manual.claim()
        evidence=manual.collect({})
        self.assertEqual(evidence['feedback'][0]['id'],feedback)
        self.assertEqual(evidence['feedback'][0]['explanation'],'Exclude legitimate payroll batches')
        self.assertGreater(datetime.fromisoformat(evidence['window']['feedback_as_of']),end)
        manual.finish({'proposals':[]},[])

    def test_requested_range_constraints_and_rollback_preserve_audit(self):
        import psycopg
        end=cutoff(datetime.now(timezone.utc),5)
        for start,stop in ((None,end),(end,None),(end,end),(end,end-timedelta(hours=1)),(end-timedelta(hours=25),end),(end-timedelta(minutes=30),end)):
            with self.assertRaises(psycopg.Error):
                self.manual_request(start=start,end=stop)
        request=self.manual_request(start=end-timedelta(hours=24),end=end)
        manual=self.store(request_id=request)
        self.assertEqual(manual.claim(),(end-timedelta(hours=24),end))
        manual.finish({'proposals':[]},[])
        down=Path(__file__).resolve().parents[3]/'internal/migrations/metadata/000030_adaptation_review_range.down.sql'
        with self.assertRaisesRegex(psycopg.Error,'Preserve requested review ranges'):
            self.db.execute(down.read_text(encoding='utf-8'))
        self.assertEqual(self.db.execute('SELECT window_end FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone()[0],end)

    def test_manual_rerun_is_auditable_and_preserves_current_schedule_checkpoint(self):
        scheduled=self.store(trigger_source='scheduled');scheduled.claim()
        scheduled.finish({'proposals':[]},[])
        checkpoint=scheduled.end
        request=self.manual_request(created=checkpoint+timedelta(minutes=10))
        manual=self.store(request_id=request)
        self.assertEqual(manual.claim(),(checkpoint-timedelta(hours=1),checkpoint))
        result=manual.finish({'proposals':[]},[])
        self.assertFalse(result['checkpoint_advanced'])
        self.assertEqual(result['trigger_source'],'manual')
        self.assertEqual(result['request_id'],request)
        row=self.db.execute('SELECT status,run_id::text FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone()
        self.assertEqual(row,('completed',manual.run_id))
        self.assertEqual(self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s',(self.tenant,)).fetchone()[0],checkpoint)
        self.assertIsNone(self.store(request_id=request).claim())
        self.assertIsNone(self.store(trigger_source='scheduled').claim())
        self.assertEqual(self.db.execute('SELECT trigger_source,request_id::text FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s',(self.tenant,manual.run_id)).fetchone(),('manual',request))
        import psycopg
        down=Path(__file__).resolve().parents[3]/'internal/migrations/metadata/000029_adaptation_manual_runs.down.sql'
        with self.assertRaisesRegex(psycopg.Error,'Preserve manual review request history'):
            self.db.execute(down.read_text(encoding='utf-8'))
        self.assertEqual(self.db.execute('SELECT status FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone()[0],'completed')

    def test_manual_request_waits_for_automatic_lease_without_changing_queue(self):
        scheduled=self.store(trigger_source='scheduled');scheduled.claim()
        request=self.manual_request()
        manual=self.store(request_id=request)
        with self.assertRaises(Busy):manual.claim()
        self.assertEqual(self.db.execute('SELECT status FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone()[0],'queued')
        scheduled.finish({'proposals':[]},[])
        self.assertIsNotNone(manual.claim())
        manual.finish({'proposals':[]},[])

    def test_manual_snapshot_does_not_skip_an_existing_automatic_backlog(self):
        scheduled=self.store();scheduled.claim();scheduled.finish({'proposals':[]},[])
        previous=scheduled.end-timedelta(hours=5)
        self.db.execute('UPDATE core.adaptation_state SET last_completed_end=%s WHERE tenant_id=%s',(previous,self.tenant))
        request=self.manual_request(created=scheduled.end+timedelta(minutes=10))
        manual=self.store(request_id=request);manual.claim();manual.finish({'proposals':[]},[])
        next_run=self.store(trigger_source='scheduled')
        self.assertEqual(next_run.claim(),(previous,previous+timedelta(hours=1)))
        next_run.fail('fixture cleanup')

    def test_manual_failure_and_expired_worker_recovery_are_terminal_and_checkpoint_safe(self):
        from adaptation_review.manual_queue import reserve_request
        request=self.manual_request()
        manual=self.store(request_id=request);manual.claim();manual.fail('fixture failure')
        self.assertEqual(self.db.execute('SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone(),('failed','runtime_failure'))
        retry=self.manual_request()
        crashed=self.store(request_id=retry);crashed.claim()
        self.db.execute("UPDATE core.adaptation_state SET lease_until=clock_timestamp()-interval '1 second' WHERE tenant_id=%s",(self.tenant,))
        self.assertEqual(reserve_request(self.dsn,30)['request_id'],retry)
        self.assertIsNone(self.store(request_id=retry).claim())
        self.assertEqual(self.db.execute('SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,retry)).fetchone(),('failed','lease_expired'))
        self.assertIsNone(self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s',(self.tenant,)).fetchone()[0])

    def test_manual_reservation_retries_are_bounded_and_tenant_scoped(self):
        from adaptation_review.manual_queue import reserve_request
        request=self.manual_request()
        for _ in range(3):
            self.assertEqual(reserve_request(self.dsn,30)['request_id'],request)
            self.db.execute("UPDATE core.adaptation_run_requests SET available_at=clock_timestamp()-interval '1 second' WHERE tenant_id=%s AND id=%s",(self.tenant,request))
        self.assertIsNone(reserve_request(self.dsn,30))
        self.assertEqual(self.db.execute('SELECT status,failure_code,dispatch_attempts FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.tenant,request)).fetchone(),('failed','worker_start_failed',3))
        foreign=self.manual_request(tenant=self.other)
        self.assertIsNone(self.store(request_id=foreign).claim())
        self.assertEqual(self.db.execute('SELECT status FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s',(self.other,foreign)).fetchone()[0],'queued')

    def test_manual_notification_wakes_an_idle_dispatcher_before_the_poll_interval(self):
        import threading
        from unittest.mock import patch
        from adaptation_review.service import Scheduler,ServiceConfig
        from dataclasses import asdict
        import json
        file=Path(self.directory.name)/'config.json'
        file.write_text(json.dumps(asdict(self.config)),encoding='utf-8')
        scheduler=Scheduler(file,ServiceConfig(poll_seconds=30));scheduler.log.echo=False
        idle,started=threading.Event(),threading.Event()
        original=scheduler.dispatch_manual
        request=None
        def dispatch():
            result=original()
            if result is None:idle.set()
            return result
        def worker(tenant,request_id=None):
            self.assertEqual((tenant,request_id),(self.tenant,request))
            started.set();scheduler.stop.set()
            return {'tenant_id':tenant,'status':'succeeded','exit_code':0}
        with patch.dict(os.environ,{'DATABASE_URL':self.dsn}),patch.object(scheduler,'dispatch_manual',side_effect=dispatch),patch.object(scheduler,'_run_tenant',side_effect=worker):
            thread=threading.Thread(target=scheduler.manual_loop,daemon=True);thread.start()
            try:
                self.assertTrue(idle.wait(5),'dispatcher did not reach idle listener')
                request=self.manual_request()
                self.db.execute("SELECT pg_notify('adaptation_review_requests','')")
                self.assertTrue(started.wait(3),'notification did not wake the dispatcher before its 30-second fallback poll')
            finally:
                scheduler.stop.set()
                self.db.execute("SELECT pg_notify('adaptation_review_requests','')")
                thread.join(5)
                if request:self.db.execute("UPDATE core.adaptation_run_requests SET status='failed',finished_at=clock_timestamp(),failure_code='fixture_cleanup' WHERE tenant_id=%s AND id=%s",(self.tenant,request))
        self.assertFalse(thread.is_alive())

    def test_scheduler_discovers_only_due_active_unleased_tenants_with_keyset_pages(self):
        from adaptation_review.service import ServiceConfig, due_tenants
        settings = ServiceConfig(tenant_page_size=1)
        initial = list(due_tenants(self.dsn, self.config, settings))
        self.assertIn(self.tenant, initial)
        self.assertIn(self.other, initial)
        self.assertEqual(initial, sorted(set(initial)))
        # Opt-in: without a settings row a tenant is excluded from model-calling
        # sweeps and still eligible for collection-only sweeps.
        self.db.execute("DELETE FROM core.adaptation_tenant_settings WHERE tenant_id=%s", (self.tenant,))
        self.assertNotIn(self.tenant, list(due_tenants(self.dsn, self.config, settings)))
        self.assertIn(self.tenant, list(due_tenants(self.dsn, self.config, settings, collect_only=True)))
        # Model calls disabled: excluded from hourly reviews, still eligible for collection-only runs.
        self.model_calls(self.tenant, False)
        self.assertNotIn(self.tenant, list(due_tenants(self.dsn, self.config, settings)))
        self.assertIn(self.tenant, list(due_tenants(self.dsn, self.config, settings, collect_only=True)))
        self.assertIn(self.other, list(due_tenants(self.dsn, self.config, settings)))
        self.model_calls(self.tenant, True)
        first = self.store()
        first.claim()
        first.finish({'proposals': []}, [])
        second = self.store(self.other)
        second.claim()
        eligible = list(due_tenants(self.dsn, self.config, settings))
        self.assertNotIn(self.tenant, eligible)
        self.assertNotIn(self.other, eligible)
        self.db.execute("UPDATE core.adaptation_state SET lease_until=clock_timestamp()-interval '1 second' WHERE tenant_id=%s", (self.other,))
        self.assertIn(self.other, list(due_tenants(self.dsn, self.config, settings)))
        self.db.execute("UPDATE core.tenants SET status='suspended' WHERE id=%s", (self.other,))
        self.assertNotIn(self.other, list(due_tenants(self.dsn, self.config, settings)))

    def test_worker_rechecks_tenant_status_before_creating_state(self):
        from adaptation_review.store import InactiveTenant
        self.db.execute("UPDATE core.tenants SET status='suspended' WHERE id=%s", (self.tenant,))
        first = self.store()
        with self.assertRaises(InactiveTenant):
            first.claim()
        self.assertEqual(self.db.execute('SELECT count(*) FROM core.adaptation_state WHERE tenant_id=%s', (self.tenant,)).fetchone()[0], 0)

    def test_scheduler_runs_real_collection_workers_and_exports_each_tenant(self):
        import json
        import subprocess
        import sys
        from dataclasses import asdict, replace
        from unittest.mock import patch
        from adaptation_review.service import Scheduler, ServiceConfig
        root = Path(self.directory.name)
        helper = root / 'fixture_contract.py'
        helper.write_text('import json; print(json.dumps({"model":{"RevisionID":"fixture","Tables":{}},"aggregate_policy":{"mode":"enabled"},"rule_functions":[]}))', encoding='utf-8')
        config = replace(self.config, contract_command=[sys.executable, str(helper)], codex_command=[sys.executable])
        file = root / 'config.json'
        file.write_text(json.dumps(asdict(config)), encoding='utf-8')
        scheduler = Scheduler(file, ServiceConfig(max_concurrent_tenants=2, poll_seconds=1), collect_only=True)
        scheduler.log.echo = False
        popen = subprocess.Popen
        def quiet_worker(*args, **kwargs):
            return popen(*args, **kwargs, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        with patch.dict(os.environ, {'DATABASE_URL': self.dsn}), patch('adaptation_review.service.subprocess.Popen', quiet_worker):
            totals = scheduler.sweep([self.tenant, self.other])
        self.assertEqual(totals['succeeded'], 2)
        for tenant in (self.tenant, self.other):
            reports = list((root / tenant).glob('*/review-report.json'))
            self.assertEqual(len(reports), 1)
            report = json.loads(reports[0].read_text(encoding='utf-8'))
            self.assertEqual(report['tenant_id'], tenant)
            self.assertEqual(report['status'], 'collected')
            self.assertFalse(report['run_summary']['checkpoint_advanced'])
            self.assertIsNone(self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s', (tenant,)).fetchone()[0])

    def test_scheduler_tenant_page_uses_indexes_with_10000_tenants(self):
        import json
        from adaptation_review.service import DUE_TENANTS_SQL, ZERO_UUID
        marker = 'scheduler-load-' + self.tenant
        self.db.execute("""
            INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at)
            SELECT md5(%s||n::text)::uuid,%s,'load_'||md5(%s||n::text),'active',now(),now()
            FROM generate_series(1,10000) n
        """, (marker, marker, marker))
        self.db.execute("""INSERT INTO core.adaptation_tenant_settings(tenant_id,model_calls_enabled,updated_by)
            SELECT id,n%%10<>0,'fixture-admin' FROM (SELECT id,row_number() OVER (ORDER BY id) n FROM core.tenants WHERE name=%s) t""", (marker,))
        try:
            self.db.execute('ANALYZE core.tenants'); self.db.execute('ANALYZE core.adaptation_tenant_settings')
            plan = self.db.execute('EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) ' + DUE_TENANTS_SQL,
                                   (ZERO_UUID, datetime.now(timezone.utc), False, 100)).fetchone()[0][0]
            self.assertEqual(plan['Plan']['Actual Rows'], 100)
            self.assertIn('tenants_pkey', json.dumps(plan))
            print('Representative 10,000-tenant discovery page execution (ms):', plan['Execution Time'])
        finally:
            self.db.execute('DELETE FROM core.adaptation_tenant_settings WHERE tenant_id IN (SELECT id FROM core.tenants WHERE name=%s)', (marker,))
            self.db.execute('DELETE FROM core.tenants WHERE name=%s', (marker,))
            self.db.execute('VACUUM ANALYZE core.tenants')

    def audit(self, tenant, stamp, amount=100):
        from psycopg.types.json import Jsonb
        self.db.execute("INSERT INTO core_ingestion.ingestion_audit(id,tenant_id,object_type,object_id,mode,revision_id,status,payload,created_at) VALUES(%s,%s,'transactions',%s,'upsert','rev','succeeded',%s,%s)",
                        (str(uuid4()), tenant, str(uuid4()), Jsonb({"amount": amount, "currency": "USD", "private_token": "must-not-leak"}), stamp))

    def test_lease_tenant_isolation_overlap_and_collect_only(self):
        first = self.store()
        start, end = first.claim()
        second = self.store()
        with self.assertRaises(Busy): second.claim()
        stamp = start + timedelta(minutes=10)
        self.audit(self.tenant, stamp)
        self.audit(self.other, stamp, 999999)
        evidence = first.collect({"model": {"RevisionID": "rev"}})
        self.assertEqual(len(evidence["ingestion_examples"]), 1)
        self.assertNotIn("private_token", evidence["ingestion_examples"][0]["fields"])
        from adaptation_review.evidence import materialize_response
        source = evidence["ingestion_examples"][0]
        published = materialize_response({"observations": [{"evidence": [{"evidence_id": source["evidence_id"], "explanation": "Inspect this exported transaction"}]}]}, evidence, self.config.max_published_bytes)
        self.assertEqual(published["observations"][0]["evidence"][0]["record"]["request_body"]["amount"], 100)
        self.assertNotIn("must-not-leak", str(published))
        self.assertEqual(evidence["statistics"]["groups"][0]["count"], 1)
        first.finish({"proposals": []}, [], collected=True)
        self.assertIsNone(self.db.execute("SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s", (self.tenant,)).fetchone()[0])
        second.claim()
        again = second.collect({})
        counts = [r["count"] for r in again["statistics"]["groups"] if r.get("record_kind") == "events"]
        self.assertEqual(counts, [1])
        second.finish({"proposals": []}, [])
        self.assertEqual(self.db.execute("SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], end)
        self.assertIsNone(second.claim())

    def test_expired_lease_cannot_commit_and_failure_retains_checkpoint(self):
        first = self.store()
        first.claim()
        self.db.execute("UPDATE core.adaptation_state SET lease_until=clock_timestamp()-interval '1 second' WHERE tenant_id=%s", (self.tenant,))
        second = self.store()
        second.claim()
        with self.assertRaises(Busy): first.finish({"proposals": []}, [])
        second.fail("test failure")
        self.assertIsNone(self.db.execute("SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s", (self.tenant,)).fetchone()[0])
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_runs WHERE tenant_id=%s AND status='failed'", (self.tenant,)).fetchone()[0], 2)

    def test_complete_rolls_back_when_any_proposal_baseline_is_stale(self):
        from test_review import response
        value = self.store()
        value.claim()
        proposal = response()["proposals"][0]
        proposal.update(kind="revise_scenario", scenario_id=str(uuid4()), baseline_iteration_id=str(uuid4()))
        with self.assertRaisesRegex(ValueError, "baseline changed"):
            value.finish({"proposals": [proposal]}, [{"valid": True}])
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], 0)
        self.assertIsNone(self.db.execute("SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s", (self.tenant,)).fetchone()[0])
        value.fail("stale")

    def test_proposal_deduplication_and_immutable_attempts(self):
        import psycopg
        from test_review import response
        first = self.store()
        first.claim()
        data = response()
        first.attempt(1, data, {"valid": True})
        with self.assertRaises(psycopg.Error):
            self.db.execute("UPDATE core.adaptation_attempts SET response='{}' WHERE tenant_id=%s", (self.tenant,))
        inserted = first.finish(data, [{"valid": True}])
        saved = self.db.execute("SELECT proposal_id::text,revision,duplicate,observation_ids,position FROM core.adaptation_run_proposals WHERE tenant_id=%s AND run_id=%s", (self.tenant, first.run_id)).fetchone()
        occurrence = inserted["proposal_occurrences"][0]
        self.assertEqual(occurrence, dict(zip(("proposal_id", "revision", "duplicate", "observation_ids", "position"), saved)))
        self.assertFalse(occurrence["duplicate"])
        self.db.execute("UPDATE core.adaptation_state SET last_completed_end=last_completed_end-interval '1 hour' WHERE tenant_id=%s", (self.tenant,))
        first.claim()
        duplicate = first.finish(data, [{"valid": True}])
        self.assertTrue(duplicate["proposal_occurrences"][0]["duplicate"])
        self.assertEqual(duplicate["proposal_occurrences"][0]["proposal_id"], occurrence["proposal_id"])
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], 1)

    def test_ai_assist_projection_progress_and_revision_outcome(self):
        import json
        from test_review import response, bundle
        from adaptation_review.evidence import materialize_response
        from adaptation_review.reporting import export_review
        from adaptation_review.schema import candidates
        first=self.store();first.claim()
        first.progress('codex.request',{'attempt':1,'prompt':'private-prompt-must-not-leak','artifacts':'private-path'})
        first.progress('process.progress',{'elapsed_seconds':10})
        self.assertEqual(self.db.execute('SELECT stage FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s',(self.tenant,first.run_id)).fetchone()[0],'codex.request')
        value=materialize_response(response(),bundle(),1048576)
        stored = first.finish(value,[{'valid':True}])
        exported = export_review(Path(self.directory.name), self.tenant, first.run_id, bundle(), value,
                                 {'valid': True, 'results': [{'valid': True}]},
                                 {'status': 'completed', 'run_id': first.run_id, **stored})
        report = json.loads(Path(exported['files']['report']).read_text(encoding='utf-8'))
        saved_result = self.db.execute('SELECT result FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s', (self.tenant, first.run_id)).fetchone()[0]
        self.assertEqual(report['output'], saved_result)
        content=self.db.execute('SELECT content FROM core.adaptation_observations WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(content['analysis'],value['observations'][0]['analysis'])
        record=self.db.execute('SELECT record FROM core.adaptation_observation_evidence WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(record['request_body']['fields']['amount'],9000)
        exported_observation = report['output']['observations'][0]
        self.assertEqual({key: item for key, item in exported_observation.items() if key != 'evidence'}, content)
        self.assertEqual(exported_observation['evidence'][0]['record'], record)
        event=self.db.execute('SELECT metadata FROM core.adaptation_run_events WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(event,{'attempt':1})
        proposal=self.db.execute('SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(report['ui_comparison']['proposal_occurrences'][0]['proposal_id'], str(proposal))
        feedback=str(uuid4())
        self.db.execute("INSERT INTO core.adaptation_feedback(tenant_id,id,proposal_id,revision,actor_id,action,reason_code,explanation,created_at) VALUES(%s,%s,%s,1,'fixture-user','request_revision','false_positive_risk','Consider payroll exceptions',%s)",(self.tenant,feedback,proposal,first.end-timedelta(minutes=1)))
        self.db.execute("UPDATE core.adaptation_proposals SET status='revision_requested' WHERE tenant_id=%s",(self.tenant,))
        self.db.execute("UPDATE core.adaptation_state SET last_completed_end=last_completed_end-interval '1 hour' WHERE tenant_id=%s",(self.tenant,))
        second=self.store();second.claim();evidence=second.collect({})
        self.assertEqual(evidence['revision_requests'][0]['feedback_id'],feedback)
        result={'schema_version':4,'summary':'No justified change','limitations':[],'observations':[],'proposals':[],
                'revision_responses':[{'feedback_id':feedback,'proposal_index':None,'explanation':'Missing evidence to safely exclude this population'}]}
        candidates(result,evidence)
        second.finish(result,[])
        self.assertEqual(self.db.execute('SELECT outcome FROM core.adaptation_revision_outcomes WHERE tenant_id=%s AND feedback_id=%s',(self.tenant,feedback)).fetchone()[0],'no_change')
        import psycopg
        down = Path(__file__).resolve().parents[3] / 'internal/migrations/metadata/000028_ai_assist.down.sql'
        with self.assertRaisesRegex(psycopg.Error, 'Preserve AI Assist audit records'):
            self.db.execute(down.read_text(encoding='utf-8'))


    def test_bounded_backfill_resumes_and_preserves_frozen_evidence(self):
        from test_review import response, bundle
        from adaptation_review.evidence import materialize_response
        from adaptation_review.backfill import backfill
        first = self.store()
        first.claim()
        value = materialize_response(response(), bundle(), 1048576)
        first.finish(value, [{'valid': True}])
        # Model a pre-projection historical result without changing its audit body.
        self.db.execute('DELETE FROM core.adaptation_observation_entities WHERE tenant_id=%s', (self.tenant,))
        self.db.execute('DELETE FROM core.adaptation_observation_evidence WHERE tenant_id=%s', (self.tenant,))
        self.db.execute('DELETE FROM core.adaptation_observations WHERE tenant_id=%s', (self.tenant,))
        self.db.execute('DELETE FROM core.adaptation_run_proposals WHERE tenant_id=%s', (self.tenant,))
        self.db.execute('UPDATE core.adaptation_runs SET projection_version=0 WHERE tenant_id=%s', (self.tenant,))
        checkpoint = self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s', (self.tenant,)).fetchone()[0]
        restored = backfill(self.db, self.tenant, 1)
        self.assertEqual(restored['runs_projected'], 1)
        self.assertEqual(restored['legacy_occurrences_unresolved'], 0)
        self.assertEqual(backfill(self.db, self.tenant, 1)['runs_projected'], 0)
        record = self.db.execute('SELECT record FROM core.adaptation_observation_evidence WHERE tenant_id=%s', (self.tenant,)).fetchone()[0]
        self.assertEqual(record['request_body']['fields']['amount'], 9000)
        self.assertEqual(self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s', (self.tenant,)).fetchone()[0], checkpoint)
        self.assertEqual(self.db.execute('SELECT count(*) FROM core.adaptation_run_proposals WHERE tenant_id=%s', (self.tenant,)).fetchone()[0], 1)

    def test_followup_proposal_preserves_lineage_and_exact_feedback(self):
        from test_review import response, bundle
        from adaptation_review.evidence import materialize_response
        first = self.store()
        first.claim()
        first.finish(materialize_response(response(), bundle(), 1048576), [{'valid': True}])
        parent = self.db.execute('SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s', (self.tenant,)).fetchone()[0]
        feedback = str(uuid4())
        self.db.execute("INSERT INTO core.adaptation_feedback(tenant_id,id,proposal_id,revision,actor_id,action,reason_code,explanation,created_at) VALUES(%s,%s,%s,1,'fixture-user','request_revision','false_positive_risk','Use a narrower condition',%s)", (self.tenant, feedback, parent, first.end-timedelta(minutes=1)))
        self.db.execute("UPDATE core.adaptation_proposals SET status='revision_requested' WHERE tenant_id=%s", (self.tenant,))
        self.db.execute("UPDATE core.adaptation_state SET last_completed_end=last_completed_end-interval '1 hour' WHERE tenant_id=%s", (self.tenant,))
        second = self.store()
        second.claim()
        evidence = second.collect({})
        value = response()
        value['proposals'][0]['definition']['rules'][0]['formula_json'] = '{"constant":false}'
        value['proposals'][0]['prior_feedback_ids'] = [feedback]
        value['proposals'][0]['feedback_response'] = 'Narrowed the condition for this review.'
        value['revision_responses'] = [{'feedback_id': feedback, 'proposal_index': 0, 'explanation': 'Changed the executable condition.'}]
        second.finish(value, [{'valid': True}])
        lineage = self.db.execute('SELECT parent_proposal_id,proposal_id FROM core.adaptation_proposal_lineage WHERE tenant_id=%s AND feedback_id=%s', (self.tenant, feedback)).fetchone()
        self.assertEqual(str(lineage[0]), str(parent))
        self.assertNotEqual(str(lineage[1]), str(parent))
        self.assertEqual(self.db.execute('SELECT outcome FROM core.adaptation_revision_outcomes WHERE tenant_id=%s AND feedback_id=%s', (self.tenant, feedback)).fetchone()[0], 'new_proposal')
        self.assertEqual(evidence['revision_requests'][0]['content']['definition']['rules'][0]['formula_json'], response()['proposals'][0]['definition']['rules'][0]['formula_json'])

    def test_progress_budget_is_explicit_and_expired_worker_cannot_write(self):
        value = self.store()
        value.claim()
        self.db.execute("INSERT INTO core.adaptation_run_events(tenant_id,run_id,event) SELECT %s,%s,'fixture.stage' FROM generate_series(1,512)", (self.tenant, value.run_id))
        value.progress('validation.verdict', {'valid': True})
        self.assertTrue(self.db.execute('SELECT events_compacted FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s', (self.tenant, value.run_id)).fetchone()[0])
        self.assertEqual(self.db.execute('SELECT count(*) FROM core.adaptation_run_events WHERE tenant_id=%s AND run_id=%s', (self.tenant, value.run_id)).fetchone()[0], 512)
        self.db.execute("UPDATE core.adaptation_state SET lease_until=clock_timestamp()-interval '1 second' WHERE tenant_id=%s", (self.tenant,))
        with self.assertRaises(Busy):
            value.progress('backend_validation.started', {})

    def test_200k_daily_ingestions_have_bounded_evidence(self):
        value = self.store()
        start, end = value.claim()
        self.db.execute("""
            INSERT INTO core_ingestion.ingestion_audit(id,tenant_id,object_type,object_id,mode,revision_id,status,payload,created_at)
            SELECT gen_random_uuid(),%s,'transactions','txn_'||n,'upsert','rev','succeeded',
                jsonb_build_object('amount',n%%1000,'currency','USD','private_token','secret'),
                %s::timestamptz-interval '24 hours'+n*interval '24 hours'/200000
            FROM generate_series(0,199999) n
        """, (self.tenant, end))
        self.db.execute("ANALYZE core_ingestion.ingestion_audit")
        evidence = value.collect({})
        events = [r for r in evidence["statistics"]["groups"] if r.get("record_kind") == "events"]
        self.assertEqual(sum(r["count"] for r in events), 25000)
        self.assertLessEqual(len(evidence["ingestion_examples"]), self.config.sample_limit)
        self.assertLess(len(str(evidence).encode()), self.config.max_bundle_bytes)
        plan = self.db.execute("EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) SELECT count(*) FROM core_ingestion.ingestion_audit WHERE tenant_id=%s AND created_at>=%s AND created_at<%s", (self.tenant, start, end)).fetchone()[0]
        self.assertGreater(plan[0]["Plan"]["Actual Rows"], 0)
        print("Representative ingestion-window query execution (ms):", plan[0]["Execution Time"])
        value.finish({"proposals": []}, [])

    def test_feedback_and_late_reviews_keep_their_original_context(self):
        from test_review import response
        first = self.store()
        start, end = first.claim()
        first.finish(response(), [{"valid": True}])
        proposal_id = self.db.execute("SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s", (self.tenant,)).fetchone()[0]
        self.db.execute("""
            INSERT INTO core.adaptation_feedback(tenant_id,id,proposal_id,revision,actor_id,action,reason_code,explanation,created_at)
            VALUES(%s,%s,%s,1,'reviewer','reject','legitimate_behavior','Payroll transfers',%s)
        """, (self.tenant, str(uuid4()), proposal_id, end - timedelta(minutes=10)))
        scenario, iteration, decision = str(uuid4()), str(uuid4()), str(uuid4())
        self.db.execute("INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES(%s,%s,'old','transactions',now(),now())", (scenario, self.tenant))
        self.db.execute("INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES(%s,%s,%s,1,'committed',now())", (iteration, scenario, self.tenant))
        self.db.execute("""
            INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at)
            VALUES(%s,%s,%s,%s,'old-transaction','transactions','review',%s)
        """, (decision, self.tenant, scenario, iteration, start - timedelta(days=3)))
        self.db.execute("""
            INSERT INTO core.investigator_reviews(tenant_id,operation_id,case_id,resource_id,actor_id,previous_status,status,findings,payload_hash,result,created_at)
            VALUES(%s,%s,%s,%s,'reviewer','pending','approve','Legitimate payroll','test','{}',%s)
        """, (self.tenant, str(uuid4()), str(uuid4()), decision, end - timedelta(minutes=5)))
        self.db.execute("UPDATE core.adaptation_state SET last_completed_end=last_completed_end-interval '1 hour' WHERE tenant_id=%s", (self.tenant,))
        first.claim()
        evidence = first.collect({})
        self.assertEqual(evidence["feedback"][0]["explanation"], "Payroll transfers")
        self.assertEqual(evidence["prior_proposals"][0]["id"], str(proposal_id))
        self.assertEqual(evidence["investigator_reviews"][0]["resource_id"], decision)
        self.assertEqual(evidence["decisions"], [])
        first.finish({"proposals": []}, [])


    def test_monitor_signals_are_bounded_tenant_scoped_evidence(self):
        first = self.store()
        start, end = first.claim()
        def monitor(tenant):
            monitor_id = str(uuid4())
            self.db.execute("""
                INSERT INTO core.monitors(tenant_id,id,name,status,kind,severity,source_type,spec,version,created_at,created_by,updated_at,updated_by)
                VALUES(%s,%s,'h4_payouts','enabled','threshold','high','decision_counts','{}',1,now(),'author',now(),'author')
            """, (tenant, monitor_id))
            return monitor_id
        def signal(tenant, monitor_id, kind, updated):
            signal_id = str(uuid4())
            self.db.execute("""
                INSERT INTO core.monitor_signals(tenant_id,id,monitor_id,kind,code,group_key,state,severity,spec_version,windows_breached,
                    normal_streak,observed,threshold,detail,delivery_sequence,opened_at,updated_at)
                VALUES(%s,%s,%s,%s,%s,'merchant-7','open','high',1,1,0,25,20,%s,1,%s,%s)
            """, (tenant, signal_id, monitor_id, kind, "fired" if kind == "detection" else "group_cap_exceeded",
                  '{"summary":"merchant_id=merchant-7 count: observed 25, threshold >= 20"}', updated - timedelta(minutes=30), updated))
            return signal_id
        mine = monitor(self.tenant)
        detection = signal(self.tenant, mine, "detection", end - timedelta(minutes=10))
        signal(self.tenant, mine, "operational", end - timedelta(minutes=10))
        signal(self.other, monitor(self.other), "detection", end - timedelta(minutes=10))
        evidence = first.collect({})
        self.assertEqual([row["id"] for row in evidence["monitor_signals"]], [detection])
        row = evidence["monitor_signals"][0]
        self.assertEqual(row["evidence_id"], "monitor_signal:" + detection)
        self.assertEqual(row["monitor_name"], "h4_payouts")
        self.assertIn("monitor_signal:" + detection, evidence["evidence_ids"])
        self.assertFalse(evidence["coverage"]["history_truncated"]["monitor_signals"])
        first.finish({"proposals": []}, [])


    def test_monitor_signals_are_reconstructed_as_of_the_window_end(self):
        first = self.store()
        start, end = first.claim()
        monitor_id = str(uuid4())
        self.db.execute("""
            INSERT INTO core.monitors(tenant_id,id,name,status,kind,severity,source_type,spec,version,created_at,created_by,updated_at,updated_by)
            VALUES(%s,%s,'h4_payouts','enabled','threshold','high','decision_counts','{}',1,now(),'author',now(),'author')
        """, (self.tenant, monitor_id))
        def signal(opened, updated, resolved, breached, observed, peak):
            signal_id = str(uuid4())
            self.db.execute("""
                INSERT INTO core.monitor_signals(tenant_id,id,monitor_id,kind,code,group_key,state,severity,spec_version,windows_breached,
                    normal_streak,observed,threshold,peak_observed,detail,delivery_sequence,opened_at,updated_at,resolved_at,resolution)
                VALUES(%s,%s,%s,'detection','fired','merchant-7',%s,'high',1,%s,0,%s,20,%s,'{"summary":"latest"}',1,%s,%s,%s,%s)
            """, (self.tenant, signal_id, monitor_id, "resolved" if resolved else "open", breached, observed, peak, opened, updated, resolved,
                  "revised_not_breached" if resolved else ""))
            return signal_id
        def observation(signal_id, window_end, breached, observed, revised_at=None, original_breached=None, original_observed=None):
            self.db.execute("""
                INSERT INTO core.monitor_signal_observations(tenant_id,monitor_id,group_key,window_start,window_end,signal_id,breached,observed,
                    threshold,recorded_at,revised_at,original_breached,original_observed,original_threshold)
                VALUES(%s,%s,'merchant-7',%s,%s,%s,%s,%s,20,%s,%s,%s,%s,%s)
            """, (self.tenant, monitor_id, window_end - timedelta(hours=1), window_end, signal_id, breached, observed, window_end,
                  revised_at, original_breached, original_observed, 20 if revised_at else None))
        # Open at the window end, resolved after it: two windows breached by
        # then, the second withdrawn by a revision after the end, and a later
        # window the review must not see.
        later = signal(end - timedelta(hours=3), end + timedelta(hours=2), end + timedelta(hours=2), 0, 4, 99)
        observation(later, end - timedelta(hours=2), True, 25)
        observation(later, end - timedelta(hours=1), False, 4, revised_at=end + timedelta(hours=2), original_breached=True, original_observed=30)
        observation(later, end + timedelta(hours=1), True, 99)
        # Resolved before the window end: shown as stored.
        done = signal(end - timedelta(hours=2), end - timedelta(minutes=30), end - timedelta(minutes=30), 1, 21, 21)
        observation(done, end - timedelta(minutes=90), True, 21)
        evidence = first.collect({})
        rows = {row["id"]: row for row in evidence["monitor_signals"]}
        open_row = rows[later]
        self.assertEqual(open_row["state"], "open")
        self.assertIsNone(open_row["resolved_at"])
        self.assertIsNone(open_row["resolution"])
        self.assertEqual(open_row["windows_breached"], 2)
        self.assertEqual(open_row["peak_observed"], 30)
        self.assertEqual(open_row["observed"], 30)
        self.assertEqual(open_row["last_window_end"], (end - timedelta(hours=1)).isoformat())
        self.assertEqual(open_row["last_breach_window_end"], (end - timedelta(hours=1)).isoformat())
        self.assertEqual(open_row["updated_at"], end.isoformat())
        self.assertEqual(open_row["as_of"], end.isoformat())
        self.assertEqual(open_row["summary"], "latest")
        done_row = rows[done]
        self.assertEqual(done_row["state"], "resolved")
        self.assertEqual(done_row["resolution"], "revised_not_breached")
        self.assertEqual(done_row["windows_breached"], 1)
        self.assertEqual(done_row["observed"], 21)
        first.finish({"proposals": []}, [])

    # Tenant setup assistant -------------------------------------------------

    def setup_request(self, tenant=None, description="Card payments marketplace"):
        request = str(uuid4())
        self.db.execute("INSERT INTO core.adaptation_run_requests(tenant_id,id,requested_by,idempotency_key,mode,setup_description) VALUES(%s,%s,'fixture-user',%s,'setup',%s)",
                        (tenant or self.tenant, request, str(uuid4()), description))
        return request

    def seen_value_set(self, tenant, name):
        self.db.execute("""INSERT INTO core_ingestion.seen_value_definitions(tenant_id,id,name,table_name,entity_field,value_field,cardinality_cap,retention_days,model_version,status,coverage_start_at)
            VALUES(%s,%s,%s,'transactions','account_id','device_id',1000,365,'rev','active',now())""", (tenant, str(uuid4()), name))

    def setup_processes(self, outputs):
        from test_setup import FakeProcesses
        class Processes(FakeProcesses):
            def model(self):
                fields = {"amount": {"Type": "float"}, "currency": {"Type": "string"}, "private_token": {"Type": "string"}, "account_id": {"Type": "string"}}
                return {"RevisionID": "rev-1", "Tables": {"payments": {"Fields": fields}, "transactions": {"Fields": fields}}}
        root = Path(self.directory.name) / str(uuid4())
        root.mkdir()
        return Processes(root, outputs)

    def test_setup_request_runs_as_setup_and_stores_one_pending_suggestion(self):
        from test_setup import suggestion
        from adaptation_review.setup_runner import run_setup
        request = self.setup_request()
        self.seen_value_set(self.tenant, "acct_devices")
        self.seen_value_set(self.other, "other_tenant_set")
        value = self.store(request_id=request, trigger_source="manual")
        start, end = value.claim()
        self.assertEqual((value.mode, value.setup_description, end - start), ("setup", "Card payments marketplace", timedelta(days=self.config.setup_sample_days)))
        self.assertEqual(self.db.execute("SELECT mode,status FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s", (self.tenant, value.run_id)).fetchone(), ("setup", "running"))
        self.audit(self.tenant, start + timedelta(days=1), 120)
        self.audit(self.tenant, start + timedelta(days=2), 80)
        self.audit(self.other, start + timedelta(days=1), 999999)
        self.audit(self.tenant, start - timedelta(days=1), 777777)    # outside the sample window
        processes = self.setup_processes([suggestion()])
        result = run_setup(value, processes, self.config)
        self.assertEqual((result["status"], result["attempts"], result["duplicate"], result["checkpoint_advanced"]), ("completed", 1, False, False))
        evidence = self.db.execute("SELECT evidence FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s", (self.tenant, value.run_id)).fetchone()[0]
        sample = evidence["sample"]["transactions"]
        self.assertEqual(sample["records_sampled"], 2)
        self.assertEqual(sample["fields"]["amount"]["numeric"]["max"], "120")
        self.assertNotIn("numeric", sample["fields"]["private_token"])
        self.assertNotIn("must-not-leak", str(evidence))
        self.assertNotIn("999999", str(evidence))
        self.assertNotIn("777777", str(evidence))
        self.assertEqual([d["name"] for d in evidence["existing"]["statistical_definitions"]], ["acct_devices"])
        self.assertEqual(evidence["business_description"], "Card payments marketplace")
        self.assertEqual(processes.requests[-1]["statistical_definitions"]["existing"][0]["name"], "acct_devices")
        content, validation, provider, model = self.db.execute("""SELECT r.content,r.validation,r.generator_provider,r.generator_model
            FROM core.adaptation_proposal_revisions r WHERE r.tenant_id=%s AND r.proposal_id=%s""", (self.tenant, result["proposal_id"])).fetchone()
        self.assertEqual((content["kind"], provider, model), ("tenant_setup", "replay", "fixture-model"))
        self.assertTrue(validation["valid"])
        self.assertEqual(content["scenario"]["rules"][1]["depends_on"][0]["item_id"], "def-acct-amount")
        attempt = self.db.execute("SELECT generator FROM core.adaptation_attempts WHERE tenant_id=%s AND run_id=%s", (self.tenant, value.run_id)).fetchone()[0]
        self.assertEqual(attempt["model"], "fixture-model")
        run = self.db.execute("SELECT status,result FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s", (self.tenant, value.run_id)).fetchone()
        self.assertEqual((run[0], run[1]["mode"], len(run[1]["proposals"])), ("completed", "setup", 1))
        self.assertEqual(self.db.execute("SELECT status FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s", (self.tenant, request)).fetchone()[0], "completed")
        state = self.db.execute("SELECT last_completed_end,lease_token FROM core.adaptation_state WHERE tenant_id=%s", (self.tenant,)).fetchone()
        self.assertEqual(state, (None, None))   # checkpoint untouched, lease released
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=%s", (self.other,)).fetchone()[0], 0)
        # The same suggestion from a second request is recorded as a duplicate occurrence.
        again = self.store(request_id=self.setup_request(), trigger_source="manual")
        again.claim()
        duplicate = run_setup(again, self.setup_processes([suggestion()]), self.config)
        self.assertEqual((duplicate["duplicate"], duplicate["proposal_id"]), (True, result["proposal_id"]))

    def test_setup_partial_v2_suggestion_stores_dropped_items_and_progress(self):
        from test_setup import correction, rule_v2, suggestion_v2
        from adaptation_review.setup_runner import run_setup
        value = self.store(request_id=self.setup_request(), trigger_source="manual")
        value.claim()

        class Progress:
            def emit(self, event, **fields):
                value.progress(event, fields)
        first = suggestion_v2()
        first["scenario"]["rules"].append(rule_v2("rule-broken", "gte($amount 1)"))
        fix = correction(rules=[rule_v2("rule-broken", "gte($amount, ")])
        result = run_setup(value, self.setup_processes([first, fix, fix]), self.config, log=Progress())
        self.assertEqual((result["status"], result["attempts"], result["rules"], result["dropped"]), ("completed", 3, 2, 1))
        content, validation = self.db.execute("SELECT content,validation FROM core.adaptation_proposal_revisions WHERE tenant_id=%s AND proposal_id=%s",
                                              (self.tenant, result["proposal_id"])).fetchone()
        self.assertEqual((content["schema_version"], content["response_schema_version"]), (1, 2))
        self.assertEqual([(d["item_id"], d["section"], d["cause"]) for d in content["dropped_items"]], [("rule-broken", "rule", "invalid")])
        self.assertIn("<HERE>", content["dropped_items"][0]["reasons"][0])
        self.assertEqual(validation["dropped_items"], content["dropped_items"])
        self.assertEqual(content["scenario"]["rules"][0]["formula_text"], "gte($amount, 5000)")
        self.assertEqual(json.loads(content["scenario"]["rules"][0]["formula_json"])["function"], "gte")
        kinds = [r[0] for r in self.db.execute("""SELECT validation->>'attempt_kind' FROM core.adaptation_attempts
            WHERE tenant_id=%s AND run_id=%s ORDER BY attempt""", (self.tenant, value.run_id)).fetchall()]
        self.assertEqual(kinds, ["full", "correction", "correction"])
        events = self.db.execute("""SELECT event,metadata FROM core.adaptation_run_events WHERE tenant_id=%s AND run_id=%s
            AND event IN ('setup.attempt.started','validation.verdict','setup.items_dropped') ORDER BY sequence""", (self.tenant, value.run_id)).fetchall()
        started = [m for e, m in events if e == "setup.attempt.started"]
        self.assertEqual([(m["attempt"], m["attempt_kind"], m["items_requested"]) for m in started], [(1, "full", 24), (2, "correction", 1), (3, "correction", 1)])
        verdicts = [m for e, m in events if e == "validation.verdict"]
        self.assertEqual([(m["items_valid"], m["items_failing"], m["rules"]) for m in verdicts], [(7, 1, 3)] * 3)
        self.assertIn(("setup.items_dropped", {"items_dropped": 1, "definitions": 1, "features": 2, "rules": 2}), [(e, m) for e, m in events])

    def test_setup_kill_switch_fails_requests_and_is_rechecked_during_the_run(self):
        from test_setup import suggestion
        from adaptation_review.setup_runner import ModelCallsDisabledDuringRun, run_setup
        from adaptation_review.store import ModelCallsDisabled
        self.model_calls(self.tenant, False)
        request = self.setup_request()
        with self.assertRaises(ModelCallsDisabled):
            self.store(request_id=request, trigger_source="manual").claim()
        self.assertEqual(self.db.execute("SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s", (self.tenant, request)).fetchone(), ("failed", "model_calls_disabled"))
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_runs WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], 0)
        collect_only = self.store()
        collect_only.allow_without_model = True        # sends nothing to a provider
        self.assertIsNotNone(collect_only.claim())
        collect_only.fail("released")
        # The switch is per tenant: the other tenant still runs, until its own switch is turned off mid-run.
        other_request = self.setup_request(self.other)
        other = self.store(self.other, request_id=other_request, trigger_source="manual")
        other.claim()
        self.model_calls(self.other, False)
        processes = self.setup_processes([suggestion()])
        with self.assertRaises(ModelCallsDisabledDuringRun):
            run_setup(other, processes, self.config)
        self.assertEqual(processes.corrections, [])
        other.fail("model calls were disabled", code=ModelCallsDisabledDuringRun.code)
        self.assertEqual(self.db.execute("SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s", (self.other, other_request)).fetchone(), ("failed", "model_calls_disabled"))
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=%s", (self.other,)).fetchone()[0], 0)


    def test_opt_in_without_a_settings_row_refuses_model_calls_and_allows_collection(self):
        from adaptation_review.store import ModelCallsDisabled
        self.db.execute("DELETE FROM core.adaptation_tenant_settings WHERE tenant_id=%s", (self.tenant,))
        for kwargs in ({"trigger_source": "scheduled"}, {}):
            with self.subTest(**kwargs), self.assertRaises(ModelCallsDisabled):
                self.store(**kwargs).claim()
        request = self.manual_request()
        with self.assertRaises(ModelCallsDisabled):
            self.store(request_id=request).claim()
        self.assertEqual(self.db.execute("SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s", (self.tenant, request)).fetchone(), ("failed", "model_calls_disabled"))
        setup = self.setup_request()
        with self.assertRaises(ModelCallsDisabled):
            self.store(request_id=setup, trigger_source="manual").claim()
        self.assertEqual(self.db.execute("SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s", (self.tenant, setup)).fetchone(), ("failed", "model_calls_disabled"))
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_runs WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], 0)
        collect_only = self.store()
        collect_only.allow_without_model = True       # sends nothing to a provider
        self.assertIsNotNone(collect_only.claim())
        self.assertFalse(collect_only.model_calls_allowed())
        collect_only.finish({"summary": "collected", "proposals": []}, [], collected=True)
        # The other tenant opted in and is unaffected.
        self.assertIsNotNone(self.store(self.other).claim())

    def test_review_v4_and_v5_answers_store_the_same_proposal_and_dropped_items(self):
        """A version-4 answer and a version-5 answer (compact text) of the same
        proposal are one proposal (fingerprint dedup); the v5 run also drops a
        proposal that never became valid and lists it on the run result and on
        the stored proposal's validation."""
        from copy import deepcopy
        from adaptation_review.runner import run_review
        from test_review import FakeProcesses, bundle, configuration, correction, response, v5

        class Store:  # the real store, with the fixture evidence bundle
            def __init__(self, real): self.real, self.tenant, self.run_id = real, real.tenant, real.run_id
            def model_calls_allowed(self): return self.real.model_calls_allowed()
            def collect(self, contract): return bundle()
            def attempt(self, *args, **kwargs): return self.real.attempt(*args, **kwargs)
            def finish(self, *args, **kwargs): return self.real.finish(*args, **kwargs)

        def review(outputs):
            real = self.store()
            real.claim()
            root = Path(self.directory.name) / str(uuid4())
            root.mkdir()
            result = run_review(Store(real), FakeProcesses(root, [json.dumps(o) for o in outputs], [True] * 10), configuration(root))
            self.db.execute("UPDATE core.adaptation_state SET last_completed_end=last_completed_end-interval '1 hour' WHERE tenant_id=%s", (self.tenant,))
            return real.run_id, result

        first_run, first = review([response()])
        self.assertFalse(first["proposal_occurrences"][0]["duplicate"])
        answer = v5(response())
        bad = deepcopy(answer["proposals"][0])
        bad["title"] = "Never valid"
        bad["definition"]["rules"][0]["formula"] = "and(true"
        answer["proposals"].append(bad)
        second_run, second = review([answer, correction(proposals=[(1, bad)]), correction(proposals=[(1, bad)])])
        self.assertEqual((second["attempts"], second["dropped"], second["response_schema_version"]), (3, 1, 5))
        self.assertTrue(second["proposal_occurrences"][0]["duplicate"])
        self.assertEqual(second["proposal_occurrences"][0]["proposal_id"], first["proposal_occurrences"][0]["proposal_id"])
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], 1)
        stored = dict(self.db.execute("SELECT id::text,result FROM core.adaptation_runs WHERE tenant_id=%s AND id IN (%s,%s)",
                                      (self.tenant, first_run, second_run)).fetchall())
        self.assertEqual((stored[first_run]["response_schema_version"], stored[first_run]["dropped_items"]), (4, []))
        self.assertEqual(stored[second_run]["schema_version"], 4)
        self.assertEqual([(d["item_id"], d["cause"], d["name"]) for d in stored[second_run]["dropped_items"]], [("proposal-1", "invalid", "Never valid")])
        rule = stored[second_run]["proposals"][0]["definition"]["rules"][0]
        self.assertEqual((rule["formula_json"], rule["formula_text"]), ('{"constant":true}', "true"))
        attempts = self.db.execute("SELECT attempt,validation->>'attempt_kind',(validation->>'valid')::boolean FROM core.adaptation_attempts WHERE tenant_id=%s AND run_id=%s ORDER BY attempt",
                                   (self.tenant, second_run)).fetchall()
        self.assertEqual(attempts, [(1, "full", False), (2, "correction", False), (3, "correction", False)])

    def test_review_rechecks_opt_in_before_each_model_call(self):
        from adaptation_review.runner import run_review
        from adaptation_review.store import ModelCallsDisabledDuringRun
        class Processes:
            def __init__(self, root): self.root, self.calls = root, 0
            def contract(self, tenant, candidates=None):
                return {"model": {"RevisionID": "rev", "Tables": {}}, "aggregate_policy": {"mode": "enabled"}, "rule_functions": [], "validations": []}
            def generate(self, **kwargs): self.calls += 1; raise AssertionError("no model call may happen")
        request = self.manual_request()
        value = self.store(request_id=request)
        value.claim()
        self.model_calls(self.tenant, False)     # switched off after the claim
        root = Path(self.directory.name) / str(uuid4()); root.mkdir()
        processes = Processes(root)
        with self.assertRaises(ModelCallsDisabledDuringRun) as raised:
            run_review(value, processes, self.config)
        self.assertEqual(processes.calls, 0)
        value.fail(str(raised.exception), code=raised.exception.code)
        self.assertEqual(self.db.execute("SELECT status,safe_failure_code FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s", (self.tenant, value.run_id)).fetchone(), ("failed", "model_calls_disabled"))
        self.assertEqual(self.db.execute("SELECT status,failure_code FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s", (self.tenant, request)).fetchone(), ("failed", "model_calls_disabled"))

    def test_service_start_reports_deployment_info_and_fails_without_it(self):
        import json
        from dataclasses import asdict, replace
        from unittest.mock import patch
        from adaptation_review import service
        root = Path(self.directory.name)
        config = root / "deployment-config.json"
        settings = root / "deployment-service.json"
        def start(provider_settings, service_settings):
            config.write_text(json.dumps({"contract_command": ["/test/helper"], "artifact_directory": str(root / "artifacts"), **provider_settings}), encoding="utf-8")
            settings.write_text(json.dumps(service_settings), encoding="utf-8")
            with patch.dict(os.environ, {"DATABASE_URL": self.dsn}), patch.object(service.Scheduler, "run", return_value=0) as run:
                code = service.main(["--config", str(config), "--service-config", str(settings)])
            return code, run.call_count
        row = lambda: self.db.execute("SELECT provider,model,scheduled_reviews_enabled FROM core.adaptation_deployment_info").fetchall()
        self.assertEqual(start({"provider": "openrouter", "openrouter": {"model": "vendor/model-a"}}, {}), (0, 1))
        self.assertEqual(row(), [("openrouter", "vendor/model-a", False)])       # provider default
        self.assertEqual(start({"provider": "bedrock", "bedrock": {"model_id": "vendor.model-b", "region": "eu-west-1"}}, {"scheduled_reviews_enabled": True}), (0, 1))
        self.assertEqual(row(), [("bedrock", "vendor.model-b", True)])           # explicit wins, singleton replaced
        self.assertEqual(start({"codex_command": ["/test/codex"], "codex_home": str(root)}, {}), (0, 1))
        self.assertEqual(row(), [("codex_cli", "", True)])
        # Collection-only schedulers make no model calls and leave the report alone.
        with patch.dict(os.environ, {"DATABASE_URL": self.dsn}), patch.object(service.Scheduler, "run", return_value=0):
            config.write_text(json.dumps({"contract_command": ["/test/helper"], "artifact_directory": str(root / "artifacts"), "provider": "replay", "replay": {"responses": [str(config)]}}), encoding="utf-8")
            self.assertEqual(service.main(["--config", str(config), "--collect-only"]), 0)
        self.assertEqual(row(), [("codex_cli", "", True)])
        # Without migration 000056 the service refuses to start and says why.
        self.db.execute("ALTER TABLE core.adaptation_deployment_info RENAME TO adaptation_deployment_info_hidden")
        try:
            self.assertEqual(start({"codex_command": ["/test/codex"], "codex_home": str(root)}, {}), (1, 0))
        finally:
            self.db.execute("ALTER TABLE core.adaptation_deployment_info_hidden RENAME TO adaptation_deployment_info")
        events = [json.loads(line) for line in (service.service_directory(Config.load(config)) / "events.jsonl").read_text(encoding="utf-8").splitlines()]
        failed = [event for event in events if event["event"] == "scheduler.deployment_info.failed"]
        self.assertEqual(len(failed), 1)
        self.assertIn("migration 000056", failed[0]["message"])

    def outcome_scenario(self, tenant, rule_names):
        """A scenario whose live iteration has the named rules; returns (scenario, {name: rule_id})."""
        scenario, iteration = str(uuid4()), str(uuid4())
        self.db.execute("INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES(%s,%s,'payments','transactions',now(),now())", (scenario, tenant))
        self.db.execute("INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES(%s,%s,%s,1,'committed',now())", (iteration, scenario, tenant))
        self.db.execute("UPDATE core.scenarios SET live_iteration_id=%s WHERE id=%s", (iteration, scenario))
        rules = {}
        for order, name in enumerate(rule_names):
            rules[name] = str(uuid4())
            self.db.execute("""INSERT INTO core.rules(id,iteration_id,tenant_id,display_order,name,formula,score_modifier,created_at,updated_at)
                VALUES(%s,%s,%s,%s,%s,'{"constant":true}',10,now(),now())""", (rules[name], iteration, tenant, order, name))
        return scenario, rules

    def case_fact(self, tenant, scenario, created, rules, case_id, status, outcome, updated, scores=None, sequence=1):
        """One case-linked decision as the training-state receiver records it (decision-engine rule_performance migration)."""
        decision = str(uuid4())
        self.db.execute("""INSERT INTO core.case_decision_facts(tenant_id,decision_id,scenario_id,decision_created_at,decision_outcome,hit_rule_ids,anomaly_scores,recorded_at)
            VALUES(%s,%s,%s,%s,'review',%s::uuid[],%s,now())""", (tenant, decision, scenario, created, sorted(rules), json.dumps(scores) if scores is not None else None))
        self.db.execute("""INSERT INTO core.case_training_states(tenant_id,decision_id,last_sequence,last_event_id,case_id,event,case_status,outcome,occurred_at,exclusion_effect,decision_found,updated_at)
            VALUES(%s,%s,%s,%s,%s,'case_updated',%s,%s,%s,'none',true,%s)""", (tenant, decision, sequence, str(uuid4()), case_id, status, outcome, updated, updated))
        return decision

    def hourly(self, tenant, scenario, rule, bucket, executions, hits, review=0, decline=0):
        self.db.execute("""INSERT INTO core.rule_performance_hourly(tenant_id,scenario_id,rule_id,bucket_start,executions,hits,skipped,snoozed,hit_approve,hit_review,hit_block_and_review,hit_decline)
            VALUES(%s,%s,%s,%s,%s,%s,0,0,0,%s,0,%s)""", (tenant, scenario, rule, bucket, executions, hits, review, decline))

    def test_rule_outcomes_apply_the_case_counting_rule_per_tenant(self):
        value = self.store()
        start, end = value.claim()
        analysis_start = end - timedelta(days=self.config.analysis_days)
        scenario, rules = self.outcome_scenario(self.tenant, ["High amount", "New beneficiary", "Velocity"])
        high, beneficiary, velocity = rules["High amount"], rules["New beneficiary"], rules["Velocity"]
        self.db.execute("INSERT INTO core.rule_performance_rollup_state(tenant_id,covered_from,rolled_up_to,updated_at) VALUES(%s,%s,%s,now())",
                        (self.tenant, end - timedelta(days=30), end))
        inside = end - timedelta(hours=5)
        # Execution counts: two buckets in the window, one before it and one at
        # the window end (both excluded).
        self.hourly(self.tenant, scenario, high, inside, 60, 6, review=4, decline=2)
        self.hourly(self.tenant, scenario, high, inside - timedelta(hours=1), 40, 4, review=4)
        self.hourly(self.tenant, scenario, high, analysis_start - timedelta(hours=1), 1000, 900, review=900)
        self.hourly(self.tenant, scenario, high, end, 1000, 900, review=900)
        self.hourly(self.tenant, scenario, beneficiary, inside, 100, 2, review=2)
        # Case A: two decisions; the newest state (closed confirmed_risk) wins.
        # High amount hit both decisions, New beneficiary one: each counts the case once.
        case_a = str(uuid4())
        self.case_fact(self.tenant, scenario, inside, [high, beneficiary], case_a, "open", None, end - timedelta(hours=3), {"payments_iforest": 95})
        self.case_fact(self.tenant, scenario, inside + timedelta(minutes=5), [high], case_a, "closed", "confirmed_risk", end - timedelta(hours=1), {"payments_iforest": 91.5}, sequence=2)
        # Case B: false positive on New beneficiary only, no anomaly score.
        self.case_fact(self.tenant, scenario, inside, [beneficiary], str(uuid4()), "closed", "false_positive", end - timedelta(hours=1), {"payments_iforest": None})
        # Case C: still open.
        self.case_fact(self.tenant, scenario, inside, [high], str(uuid4()), "open", None, end - timedelta(hours=1))
        # Excluded: before the analysis window, after the rollup watermark, unlinked from its case.
        self.case_fact(self.tenant, scenario, analysis_start - timedelta(minutes=1), [high], str(uuid4()), "closed", "false_positive", end - timedelta(hours=1))
        self.case_fact(self.tenant, scenario, end + timedelta(minutes=1), [high], str(uuid4()), "closed", "false_positive", end)
        self.case_fact(self.tenant, scenario, inside, [high], str(uuid4()), None, None, end - timedelta(hours=1))
        # Velocity: 20 resolved cases (15 confirmed_risk, 5 false_positive) and a valuable alert.
        for n in range(21):
            outcome = "confirmed_risk" if n < 15 else "false_positive" if n < 20 else "valuable_alert"
            self.case_fact(self.tenant, scenario, inside, [velocity], str(uuid4()), "closed", outcome, end - timedelta(hours=1))
        # Another tenant's rows never appear.
        other_scenario, other_rules = self.outcome_scenario(self.other, ["Other rule"])
        self.db.execute("INSERT INTO core.rule_performance_rollup_state(tenant_id,covered_from,rolled_up_to,updated_at) VALUES(%s,%s,%s,now())",
                        (self.other, end - timedelta(days=30), end))
        self.hourly(self.other, other_scenario, other_rules["Other rule"], inside, 10, 10, review=10)
        self.case_fact(self.other, other_scenario, inside, [other_rules["Other rule"]], case_a, "closed", "false_positive", end)

        evidence = value.collect({})
        section = evidence["rule_outcomes"]
        self.assertEqual(section["window"]["from"], analysis_start.isoformat())
        self.assertEqual(section["window"]["to"], end.isoformat())
        self.assertTrue(section["window"]["complete"])
        self.assertEqual(section["counting"]["min_resolved_for_precision"], 20)
        by_rule = {row["rule_id"]: row for row in section["rules"]}
        self.assertEqual(set(by_rule), {high, beneficiary, velocity})
        # Most resolved cases first.
        self.assertEqual(section["rules"][0]["rule_id"], velocity)
        row = by_rule[high]
        self.assertEqual(row["evidence_id"], f"rule_outcome:{scenario}:{high}")
        self.assertEqual((row["rule_name"], row["live"], row["scenario_id"]), ("High amount", True, scenario))
        self.assertEqual((row["executions"], row["hits"]), (100, 10))
        self.assertEqual(row["hit_decisions"], {"approve": 0, "review": 8, "block_and_review": 0, "decline": 2})
        self.assertEqual(row["cases"], {"decisions_in_cases": 3, "cases": 2, "open": 1, "closed": 1, "confirmed_risk": 1, "false_positive": 0,
                                        "valuable_alert": 0, "closed_without_outcome": 0, "resolved": 1, "precision": None,
                                        "precision_status": "insufficient_sample"})
        cases = by_rule[beneficiary]["cases"]
        self.assertEqual((cases["decisions_in_cases"], cases["cases"], cases["confirmed_risk"], cases["false_positive"]), (2, 2, 1, 1))
        self.assertIsNone(cases["precision"])
        # Velocity has no execution buckets: counts are zero, cases come from facts.
        row = by_rule[velocity]
        self.assertEqual((row["executions"], row["hits"]), (0, 0))
        self.assertEqual((row["cases"]["resolved"], row["cases"]["valuable_alert"], row["cases"]["precision"], row["cases"]["precision_status"]),
                         (20, 1, 0.75, "ok"))
        bands = {(row["alias"], row["band"]): row for row in section["anomaly_bands"]}
        self.assertEqual(set(bands), {("payments_iforest", "90_100"), ("payments_iforest", "no_score")})
        self.assertEqual((bands[("payments_iforest", "90_100")]["cases"]["cases"], bands[("payments_iforest", "90_100")]["cases"]["decisions_in_cases"]), (1, 2))
        self.assertEqual(bands[("payments_iforest", "no_score")]["cases"]["false_positive"], 1)
        self.assertEqual(bands[("payments_iforest", "90_100")]["evidence_id"], f"anomaly_outcome:{scenario}:payments_iforest:90_100")
        [totals] = section["scenarios"]
        self.assertEqual(totals["evidence_id"], "scenario_outcome:" + scenario)
        self.assertEqual((totals["cases"]["cases"], totals["cases"]["confirmed_risk"], totals["cases"]["false_positive"], totals["cases"]["open"]), (24, 16, 6, 1))
        self.assertEqual(totals["cases"]["precision"], round(16 / 22, 4))
        for row in section["rules"] + section["anomaly_bands"] + section["scenarios"]:
            self.assertIn(row["evidence_id"], evidence["evidence_ids"])
        self.assertFalse(evidence["coverage"]["history_truncated"]["rule_outcomes"])
        self.assertTrue(any("investigator labels" in line for line in evidence["coverage"]["limitations"]))
        self.assertNotIn(other_scenario, json.dumps(section))
        value.finish({"proposals": []}, [])

    def test_rule_outcomes_stop_at_the_rollup_watermark_and_are_empty_before_it(self):
        from dataclasses import replace
        value = self.store()
        start, end = value.claim()
        scenario, rules = self.outcome_scenario(self.tenant, ["High amount", "Velocity"])
        inside = end - timedelta(hours=5)
        self.hourly(self.tenant, scenario, rules["High amount"], inside, 10, 1, review=1)
        self.case_fact(self.tenant, scenario, inside, [rules["High amount"]], str(uuid4()), "closed", "confirmed_risk", end)
        self.case_fact(self.tenant, scenario, end - timedelta(minutes=30), [rules["Velocity"]], str(uuid4()), "closed", "confirmed_risk", end)
        # No rollup yet: nothing is counted, and the window says why.
        section = value.collect({})["rule_outcomes"]
        self.assertEqual((section["window"]["status"], section["window"]["complete"]), ("rollup_not_started", False))
        self.assertEqual((section["rules"], section["anomaly_bands"], section["scenarios"]), ([], [], []))
        # Watermark two hours before the review end: later decisions are not counted.
        watermark = end - timedelta(hours=2)
        self.db.execute("INSERT INTO core.rule_performance_rollup_state(tenant_id,covered_from,rolled_up_to,updated_at) VALUES(%s,%s,%s,now())",
                        (self.tenant, end - timedelta(days=1), watermark))
        section = value.collect({})["rule_outcomes"]
        self.assertEqual((section["window"]["to"], section["window"]["status"], section["window"]["complete"]), (watermark.isoformat(), "ok", False))
        self.assertEqual([row["rule_id"] for row in section["rules"]], [rules["High amount"]])
        # rule_outcome_limit bounds the exported rows and records truncation.
        self.case_fact(self.tenant, scenario, inside, [rules["Velocity"]], str(uuid4()), "closed", "false_positive", end)
        value.finish({"proposals": []}, [], collected=True)
        self.config = replace(self.config, rule_outcome_limit=1)
        limited = self.store()
        self.assertEqual(limited.claim(), (start, end))
        evidence = limited.collect({})
        self.assertEqual([row["rule_id"] for row in evidence["rule_outcomes"]["rules"]], [rules["High amount"]])
        self.assertTrue(evidence["coverage"]["history_truncated"]["rule_outcomes"])
        limited.finish({"proposals": []}, [])

    def large_tenant(self, start, end, rules=30, per_outcome=30):
        """A scenario with many rules and full decision samples: sampled
        decisions x rules exceeds metadata_limit and the byte budget."""
        scenario, iteration = str(uuid4()), str(uuid4())
        self.db.execute("INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES(%s,%s,'large','transactions',now(),now())", (scenario, self.tenant))
        self.db.execute("INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES(%s,%s,%s,1,'committed',now())", (iteration, scenario, self.tenant))
        self.db.execute("UPDATE core.scenarios SET live_iteration_id=%s WHERE id=%s", (iteration, scenario))
        self.db.execute("""INSERT INTO core.rules(id,iteration_id,tenant_id,display_order,name,formula,score_modifier,created_at,updated_at)
            SELECT gen_random_uuid(),%s,%s,n,'Rule number '||n||' with a descriptive name','{"constant":true}',n,now(),now() FROM generate_series(1,%s) n""", (iteration, self.tenant, rules))
        self.db.execute("""INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,score,created_at,request_body)
            SELECT gen_random_uuid(),%s,%s,%s,'txn-'||o||'-'||n,'transactions',o,n,%s::timestamptz-n*interval '1 second',
                jsonb_build_object('fields',jsonb_build_object('amount',n,'currency','USD','private_token','must-not-leak'),'model_revision','rev')
            FROM unnest(ARRAY['approve','review','block_and_review','decline']) o CROSS JOIN generate_series(1,%s) n""",
                        (self.tenant, scenario, iteration, end - timedelta(minutes=1), per_outcome))
        self.db.execute("""INSERT INTO core.rule_executions(id,decision_id,rule_id,rule_name,outcome,score_modifier,created_at)
            SELECT gen_random_uuid(),d.id,r.id,r.name,CASE WHEN r.display_order<=3 THEN 'hit' ELSE 'no_hit' END,r.score_modifier,d.created_at
            FROM core.decisions d JOIN core.rules r ON r.iteration_id=d.scenario_iteration_id WHERE d.tenant_id=%s""", (self.tenant,))
        for n in range(120):
            self.audit(self.tenant, start + timedelta(seconds=n), n)

    def test_large_tenant_evidence_is_trimmed_deterministically_within_the_budget(self):
        from dataclasses import replace
        from adaptation_review.evidence import evidence_index
        from adaptation_review.schema import canonical
        self.config = replace(self.config, max_bundle_bytes=200000)
        value = self.store()
        start, end = value.claim()
        self.large_tenant(start, end)
        bundle = value.collect({"model": {"RevisionID": "rev", "Tables": {}}, "rule_functions": []})
        self.assertLessEqual(len(canonical(bundle).encode()), 200000)
        budget = bundle["coverage"]["budget"]
        self.assertTrue(budget["trimmed"])
        self.assertGreater(budget["collected_bytes"], 200000)
        self.assertEqual(budget["sections"][0]["section"], "rule_executions")
        self.assertEqual(budget["sections"][0]["collected"], self.config.metadata_limit)   # read truncated, recorded
        self.assertTrue(bundle["coverage"]["history_truncated"]["rule_executions"])
        self.assertTrue(any("coverage.budget" in line for line in bundle["coverage"]["limitations"]))
        # References stay intact after trimming.
        decisions = {row["id"] for row in bundle["decisions"]}
        self.assertTrue(bundle["rule_executions"])
        self.assertTrue(all(row["decision_id"] in decisions for row in bundle["rule_executions"]))
        self.assertEqual(bundle["evidence_ids"], sorted(evidence_index(bundle)))
        self.assertTrue({row["scenario_iteration_id"] for row in bundle["decisions"]} <= {row["id"] for row in bundle["historical_iterations"]})
        # Matched results are kept before any no_hit result.
        if any(row["outcome"] == "no_hit" for row in bundle["rule_executions"]):
            hits = self.db.execute("SELECT count(*) FROM core.rule_executions WHERE decision_id=ANY(%s::uuid[]) AND outcome='hit'", (list(decisions),)).fetchone()[0]
            self.assertEqual(sum(row["outcome"] == "hit" for row in bundle["rule_executions"]), hits)
        self.assertNotIn("must-not-leak", canonical(bundle))
        # Same input, same output; the stored run evidence is the trimmed bundle.
        self.assertEqual(canonical(value.collect({"model": {"RevisionID": "rev", "Tables": {}}, "rule_functions": []})), canonical(bundle))
        stored = self.db.execute("SELECT evidence FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s", (self.tenant, value.run_id)).fetchone()[0]
        self.assertEqual(stored["coverage"]["budget"], budget)
        value.finish({"summary": "collected", "proposals": []}, [], collected=True)

    def test_evidence_fails_clearly_only_when_mandatory_content_cannot_fit(self):
        from dataclasses import replace
        from adaptation_review.budget import BundleTooLarge
        self.config = replace(self.config, max_bundle_bytes=3000)
        value = self.store()
        start, end = value.claim()
        self.large_tenant(start, end, rules=5, per_outcome=5)
        with self.assertRaises(BundleTooLarge) as raised:
            value.collect({"model": {"RevisionID": "rev", "Tables": {}}, "rule_functions": [], "padding": "x" * 4000})
        self.assertIn("mandatory content", str(raised.exception))
        self.assertIn("raise max_bundle_bytes", str(raised.exception))
        self.assertIsNone(self.db.execute("SELECT evidence FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s", (self.tenant, value.run_id)).fetchone()[0])
        value.fail("evidence too large")

if __name__ == "__main__": unittest.main()
