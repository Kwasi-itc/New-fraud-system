"""Optional integration tests; always create/drop a uniquely named database.

Only ADAPTATION_TEST_DATABASE_URL is read, never application DATABASE_URL.
"""
from datetime import datetime, timedelta, timezone
import os
from pathlib import Path
import tempfile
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
            for service, version in (("decision-engine-service", "000033_adaptation_minute_ranges"),("decision-engine-service", "000030_adaptation_review_range"),("decision-engine-service", "000029_adaptation_manual_runs"),("decision-engine-service", "000028_ai_assist"), ("decision-engine-service", "000027_adaptation_review"), ("ingestion-service", "000004_adaptation_audit_window")):
                directory = backend / service / "internal/migrations/metadata"
                cls.db.execute((directory / (version + ".down.sql")).read_text(encoding="utf-8"))
            for service, version in (("ingestion-service", "000004_adaptation_audit_window"), ("decision-engine-service", "000027_adaptation_review"), ("decision-engine-service", "000028_ai_assist"),("decision-engine-service", "000029_adaptation_manual_runs"),("decision-engine-service", "000030_adaptation_review_range"),("decision-engine-service", "000033_adaptation_minute_ranges")):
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
        self.directory = tempfile.TemporaryDirectory()
        self.config = Config(["/test/helper"], ["/test/codex"], self.directory.name, self.directory.name,
                             evidence_fields={"transactions": ["amount", "currency"]})
        self.stores = []

    def tearDown(self):
        for store in self.stores: store.close()
        self.directory.cleanup()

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
        requested_end=checkpoint-timedelta(minutes=30)
        requested_start=requested_end-timedelta(minutes=20)
        request=self.manual_request(created=checkpoint+timedelta(minutes=10),start=requested_start,end=requested_end)
        root=Path(self.directory.name)
        contract=root/'fixture_contract.py'
        contract.write_text('import json; print(json.dumps({"model":{"RevisionID":"fixture","Tables":{}},"aggregate_policy":{"mode":"enabled"},"rule_functions":[],"validations":[]}))',encoding='utf-8')
        codex=root/'fixture_codex.py'
        codex.write_text('''import json,os,sys
from pathlib import Path
assert 'DATABASE_URL' not in os.environ
sys.stdin.read()
schema=json.loads(Path(sys.argv[sys.argv.index('--output-schema')+1]).read_text(encoding='utf-8'))
value={'schema_version':4,'summary':'Fixture manual review','limitations':['Test fixture, no model call']}
if 'observations' in schema['properties']:
    value['observations']=[]
else:
    value.update(revision_responses=[],proposals=[],observation_actions=[])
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
        self.assertEqual(report['input']['window']['to'],requested_end.isoformat())
        self.assertEqual(report['input']['statistics']['requested_window']['from'],requested_start.isoformat())
        self.assertEqual(report['run_summary']['agent_attempts'],{'observations':1,'proposals':1})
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
        for start,stop in ((None,end),(end,None),(end,end),(end,end-timedelta(hours=1)),(end-timedelta(hours=25),end),(end-timedelta(seconds=30),end)):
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

    def test_minute_range_samples_and_statistics_exclude_outside_events_and_other_tenants(self):
        from adaptation_review.evidence import evidence_index
        end=cutoff(datetime.now(timezone.utc),5)-timedelta(minutes=30)
        start=end-timedelta(minutes=20)
        scenario,iteration,rule=str(uuid4()),str(uuid4()),str(uuid4())
        self.db.execute("INSERT INTO core.scenarios(id,tenant_id,name,trigger_object_type,created_at,updated_at) VALUES(%s,%s,'minute range','transactions',now(),now())",(scenario,self.tenant))
        self.db.execute("INSERT INTO core.scenario_iterations(id,scenario_id,tenant_id,version,status,created_at) VALUES(%s,%s,%s,1,'committed',now())",(iteration,scenario,self.tenant))
        self.db.execute("INSERT INTO core.rules(id,iteration_id,tenant_id,name,created_at,updated_at) VALUES(%s,%s,%s,'minute rule',now(),now())",(rule,iteration,self.tenant))
        for stamp,amount in ((start-timedelta(seconds=1),999),(start,10),
                             (end-timedelta(microseconds=1),20),(end,999),(end+timedelta(minutes=1),999)):
            self.audit(self.tenant,stamp,amount)
            decision=str(uuid4())
            self.db.execute("INSERT INTO core.decisions(id,tenant_id,scenario_id,scenario_iteration_id,object_id,object_type,outcome,created_at) VALUES(%s,%s,%s,%s,%s,'transactions','approve',%s)",(decision,self.tenant,scenario,iteration,decision,stamp))
            self.db.execute("INSERT INTO core.rule_executions(id,decision_id,rule_id,rule_name,outcome,created_at) VALUES(%s,%s,%s,'minute rule','no_hit',%s)",(str(uuid4()),decision,rule,stamp))
        self.audit(self.other,start,999)
        hour=end.replace(minute=0)
        self.db.execute("INSERT INTO core.adaptation_hourly_summaries(tenant_id,source,hour,summary) VALUES(%s,'ingestion',%s,'[{\"record_kind\":\"events\",\"object_type\":\"transactions\",\"count\":99999}]')",(self.tenant,hour))
        request=self.manual_request(start=start,end=end)
        manual=self.store(request_id=request)
        self.assertEqual(manual.claim(),(start,end))
        evidence=manual.collect({})
        self.assertEqual(sorted(row['fields']['amount'] for row in evidence['ingestion_examples']),[10,20])
        requested=evidence['statistics']['requested_window']
        self.assertEqual(requested['totals']['ingestion'],2)
        self.assertEqual(requested['totals']['decisions'],2)
        self.assertEqual(requested['totals']['rules'],2)
        self.assertEqual(len(evidence['decisions']),2)
        self.assertEqual(len(evidence['rule_executions']),2)
        numbers=[row for row in requested['groups'] if row.get('record_kind')=='numeric_observations']
        self.assertEqual(numbers[0]['numeric_sum'],'30')
        self.assertEqual(numbers[0]['count'],2)
        self.assertIn(numbers[0]['evidence_id'],evidence_index(evidence))
        self.assertTrue(all(datetime.fromisoformat(row['hour'])<hour for row in evidence['statistics']['hourly_totals']))
        self.assertEqual(evidence['coverage']['history_to'],hour.isoformat())
        self.assertEqual(evidence['window']['samples_from'],start.isoformat())
        cached=self.db.execute("SELECT hour,summary FROM core.adaptation_hourly_summaries WHERE tenant_id=%s",(self.tenant,)).fetchall()
        self.assertTrue(all(stamp.minute==0 for stamp,_ in cached))
        self.assertEqual([summary[0]['count'] for stamp,summary in cached if stamp==hour],[99999])
        manual.finish({'proposals':[]},[])
        self.assertIsNone(self.db.execute('SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=%s',(self.tenant,)).fetchone()[0])
        down=Path(__file__).resolve().parents[3]/'internal/migrations/metadata/000033_adaptation_minute_ranges.down.sql'
        import psycopg
        with self.assertRaisesRegex(psycopg.Error,'Preserve minute-precision'):
            self.db.execute(down.read_text(encoding='utf-8'))

    def test_recent_minute_range_is_ready_without_waiting_for_an_hour_boundary(self):
        from adaptation_review.manual_queue import reserve_request
        from adaptation_review.config import manual_cutoff
        from dataclasses import replace
        end=manual_cutoff(datetime.now(timezone.utc),0)
        # This end is after the hourly cutoff except at the exact hour; keep the
        # fixture a minute earlier in that case while remaining ready.
        if end.minute==0:end-=timedelta(minutes=1)
        start=end-timedelta(minutes=20)
        request=self.manual_request(start=start,end=end)
        # The dispatcher is global; earlier cases intentionally retain queued
        # audit rows. Keep those fixtures out of this readiness assertion.
        self.db.execute("UPDATE core.adaptation_run_requests SET available_at=clock_timestamp()+interval '1 day' WHERE tenant_id<>%s AND status IN ('queued','running')",(self.tenant,))
        self.assertEqual(reserve_request(self.dsn,30,0)['request_id'],request)
        ready=Store(self.dsn,replace(self.config,ingestion_delay_minutes=0),self.tenant,request_id=request)
        self.stores.append(ready)
        self.assertEqual(ready.claim(),(start,end))
        ready.finish({'proposals':[]},[])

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
        try:
            self.db.execute('ANALYZE core.tenants')
            plan = self.db.execute('EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) ' + DUE_TENANTS_SQL,
                                   (ZERO_UUID, datetime.now(timezone.utc), 100)).fetchone()[0][0]
            self.assertEqual(plan['Plan']['Actual Rows'], 100)
            self.assertIn('tenants_pkey', json.dumps(plan))
            print('Representative 10,000-tenant discovery page execution (ms):', plan['Execution Time'])
        finally:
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
        samples = evidence["coverage"]["transaction_samples"]
        self.assertEqual(len(samples), 1)
        self.assertEqual(samples[0]["ingestion_samples"], 1)
        self.assertEqual(samples[0]["ingestion_samples_with_fields"], 1)
        self.assertEqual(samples[0]["fields_available"], ["amount", "currency"])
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


if __name__ == "__main__": unittest.main()
