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
            for service, version in (("decision-engine-service", "000028_ai_assist"), ("decision-engine-service", "000027_adaptation_review"), ("ingestion-service", "000004_adaptation_audit_window")):
                directory = backend / service / "internal/migrations/metadata"
                cls.db.execute((directory / (version + ".down.sql")).read_text(encoding="utf-8"))
            for service, version in (("ingestion-service", "000004_adaptation_audit_window"), ("decision-engine-service", "000027_adaptation_review"), ("decision-engine-service", "000028_ai_assist")):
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

    def store(self, tenant=None):
        value = Store(self.dsn, self.config, tenant or self.tenant)
        self.stores.append(value)
        return value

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
        first.finish(data, [{"valid": True}])
        self.db.execute("UPDATE core.adaptation_state SET last_completed_end=last_completed_end-interval '1 hour' WHERE tenant_id=%s", (self.tenant,))
        first.claim()
        first.finish(data, [{"valid": True}])
        self.assertEqual(self.db.execute("SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=%s", (self.tenant,)).fetchone()[0], 1)

    def test_ai_assist_projection_progress_and_revision_outcome(self):
        from test_review import response, bundle
        from adaptation_review.evidence import materialize_response
        from adaptation_review.schema import candidates
        first=self.store();first.claim()
        first.progress('codex.request',{'attempt':1,'prompt':'private-prompt-must-not-leak','artifacts':'private-path'})
        value=materialize_response(response(),bundle(),1048576)
        first.finish(value,[{'valid':True}])
        content=self.db.execute('SELECT content FROM core.adaptation_observations WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(content['analysis'],value['observations'][0]['analysis'])
        record=self.db.execute('SELECT record FROM core.adaptation_observation_evidence WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(record['request_body']['fields']['amount'],9000)
        event=self.db.execute('SELECT metadata FROM core.adaptation_run_events WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
        self.assertEqual(event,{'attempt':1})
        proposal=self.db.execute('SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s',(self.tenant,)).fetchone()[0]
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
