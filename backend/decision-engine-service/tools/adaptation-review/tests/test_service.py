from dataclasses import replace
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import MagicMock, patch

import psutil
from adaptation_review.service import Scheduler, ServiceConfig, healthy, main, next_sweep, provider_model, scheduled_reviews
from adaptation_review.reporting import write_json


class ServiceTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(prefix="scheduler test ")
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.config = self.root / "config.json"
        self.config.write_text(json.dumps({"contract_command": [sys.executable], "codex_command": [sys.executable],
                                          "codex_home": str(self.root), "artifact_directory": str(self.root / "artifacts")}), encoding="utf-8")

    def scheduler(self, **settings):
        scheduler = Scheduler(self.config, replace(ServiceConfig(), **settings))
        scheduler.log.echo = False
        return scheduler

    def test_schedule_aligns_to_utc_cadence_and_ingestion_delay(self):
        now = datetime(2026, 12, 1, 12, 3, tzinfo=timezone.utc)
        self.assertEqual(next_sweep(now, 60, 5), now.replace(minute=5))
        self.assertEqual(next_sweep(now.replace(minute=5), 60, 5), now.replace(hour=13, minute=5))
        self.assertEqual(next_sweep(now.replace(minute=5), 120, 5), now.replace(hour=14, minute=5))
        self.assertEqual(next_sweep(now.replace(minute=5), 15, 5), now.replace(minute=20))

    def test_manual_notifications_drain_ready_work_and_close_listener(self):
        scheduler=self.scheduler()
        listener=MagicMock()
        def notification(**kwargs):
            scheduler.stop.set()
            return iter(())
        listener.notifies.side_effect=notification
        with patch.dict(os.environ,{'DATABASE_URL':'fixture'}), patch('adaptation_review.service.listen_for_requests',return_value=listener), patch.object(scheduler,'dispatch_manual',side_effect=[{'status':'succeeded'},None]) as dispatch:
            scheduler.manual_loop()
        self.assertEqual(dispatch.call_count,2)
        listener.notifies.assert_called_once_with(timeout=scheduler.settings.poll_seconds,stop_after=1)
        listener.close.assert_called_once()
        self.assertFalse(scheduler.manual_error)

    def test_manual_listener_failure_keeps_durable_polling_available(self):
        scheduler=self.scheduler()
        def waiting(seconds):scheduler.stop.set()
        with patch.dict(os.environ,{'DATABASE_URL':'fixture'}), patch('adaptation_review.service.listen_for_requests',side_effect=OSError('private connection details')), patch.object(scheduler,'dispatch_manual',return_value=None) as dispatch, patch.object(scheduler.stop,'wait',side_effect=waiting):
            scheduler.manual_loop()
        dispatch.assert_called_once()
        self.assertFalse(scheduler.manual_error)
        self.assertNotIn('private connection details',(scheduler.directory/'events.jsonl').read_text())

    def test_configuration_rejects_unsafe_budgets_and_unknown_keys(self):
        self.assertEqual(ServiceConfig.load().max_concurrent_tenants, 1)
        file = self.root / "service.json"
        file.write_text(json.dumps({"max_concurrent_tenants":10}),encoding='utf-8')
        self.assertEqual(ServiceConfig.load(file).max_concurrent_tenants,10)
        for value in ({"max_concurrent_tenants": 0}, {"max_concurrent_tenants": 11}, {"tenant_page_size": True},
                      {"poll_seconds": 99}, {"tenant_timeout_seconds": -1}, {"unknown": 1}, [],
                      {"scheduled_reviews_enabled": "false"}, {"scheduled_reviews_enabled": 0}, {"scheduled_reviews_enabled": None}):
            file.write_text(json.dumps(value), encoding="utf-8")
            with self.subTest(value=value), self.assertRaises(ValueError):
                ServiceConfig.load(file)

    def test_queue_only_service_never_sweeps_but_keeps_serving_requests(self):
        scheduler = self.scheduler(scheduled_reviews_enabled=False, poll_seconds=1)
        served = threading.Event()

        def manual_loop():
            served.set()
            scheduler.stop.wait(5)

        def waiting(seconds):
            if served.is_set():
                scheduler.stop.set()
            return scheduler.stop.is_set()

        with patch.object(scheduler, "sweep") as sweep, patch.object(scheduler, "manual_loop", side_effect=manual_loop), \
                patch.object(scheduler.stop, "wait", side_effect=waiting):
            self.assertEqual(scheduler.run(), 0)
        sweep.assert_not_called()
        self.assertTrue(served.is_set())
        status = json.loads((scheduler.directory / "status.json").read_text(encoding="utf-8"))
        self.assertEqual(status["status"], "stopped")
        self.assertFalse(status["settings"]["scheduled_reviews_enabled"])

    def provider_config(self, provider):
        settings = {"codex_cli": {"codex_command": [sys.executable], "codex_home": str(self.root)},
                    "bedrock": {"provider": "bedrock", "bedrock": {"model_id": "vendor.model-b", "region": "eu-west-1"}},
                    "openrouter": {"provider": "openrouter", "openrouter": {"model": "vendor/model-a"}},
                    "replay": {"provider": "replay", "replay": {"responses": [str(self.config)]}},
                    "absent": {"codex_command": [sys.executable], "codex_home": str(self.root)}}[provider]
        if provider == "codex_cli":
            settings = {**settings, "provider": "codex_cli"}
        self.config.write_text(json.dumps({"contract_command": [sys.executable], "artifact_directory": str(self.root / "artifacts"), **settings}), encoding="utf-8")

    def test_scheduled_reviews_default_follows_the_provider_and_explicit_values_win(self):
        expected = {"codex_cli": (True, "codex_cli", ""), "absent": (True, "codex_cli", ""),
                    "bedrock": (False, "bedrock", "vendor.model-b"), "openrouter": (False, "openrouter", "vendor/model-a"),
                    "replay": (False, "replay", "replay")}
        for provider, (enabled, name, model) in expected.items():
            with self.subTest(provider=provider):
                self.provider_config(provider)
                scheduler = self.scheduler()
                self.assertEqual((scheduler.scheduled.enabled, scheduler.scheduled.source, scheduler.scheduled.provider), (enabled, "provider_default", name))
                self.assertEqual(scheduler.sweeps_enabled, enabled)
                self.assertEqual(provider_model(scheduler.config), model)
                for explicit in (True, False):
                    value = scheduled_reviews(ServiceConfig(scheduled_reviews_enabled=explicit), name)
                    self.assertEqual((value.enabled, value.source), (explicit, "explicit"))

    def test_effective_scheduled_reviews_are_logged_and_in_status(self):
        self.provider_config("openrouter")
        scheduler = self.scheduler(poll_seconds=1)
        def waiting(seconds):
            scheduler.stop.set()
            return True
        with patch.object(scheduler, "sweep") as sweep, patch.object(scheduler, "manual_loop"), \
                patch.object(scheduler.stop, "wait", side_effect=waiting):
            self.assertEqual(scheduler.run(), 0)
        sweep.assert_not_called()                               # provider default: queue only
        status = json.loads((scheduler.directory / "status.json").read_text(encoding="utf-8"))
        self.assertIsNone(status["settings"]["scheduled_reviews_enabled"])
        self.assertEqual(status["scheduled_reviews"], {"enabled": False, "source": "provider_default", "provider": "openrouter"})
        started = [json.loads(line) for line in (scheduler.directory / "events.jsonl").read_text(encoding="utf-8").splitlines()
                   if json.loads(line)["event"] == "scheduler.started"]
        self.assertEqual((started[0]["scheduled_reviews_enabled"], started[0]["scheduled_reviews_source"], started[0]["provider"]),
                         (False, "provider_default", "openrouter"))

    def test_collect_only_is_blocked_only_by_an_explicit_false(self):
        self.provider_config("bedrock")
        collector = Scheduler(self.config, ServiceConfig(), collect_only=True)
        self.assertFalse(collector.scheduled.enabled)            # model-calling default stays off
        self.assertTrue(collector.sweeps_enabled)                # collection makes no model calls
        self.assertFalse(Scheduler(self.config, ServiceConfig(scheduled_reviews_enabled=False), collect_only=True).sweeps_enabled)
        service = self.root / "service.json"
        service.write_text(json.dumps({"scheduled_reviews_enabled": False}), encoding="utf-8")
        with patch("adaptation_review.service.Scheduler.run", return_value=0) as run, patch("sys.stderr"):
            self.assertEqual(main(["--config", str(self.config), "--service-config", str(service), "--collect-only"]), 1)
            run.assert_not_called()
            service.write_text("{}", encoding="utf-8")
            self.assertEqual(main(["--config", str(self.config), "--service-config", str(service), "--collect-only"]), 0)
            run.assert_called_once_with(False)

    def test_queue_only_service_still_sweeps_once_when_asked(self):
        scheduler = self.scheduler(scheduled_reviews_enabled=False)
        with patch.object(scheduler, "sweep", return_value={"failed": 0, "timed_out": 0, "cancelled": 0}) as sweep, \
                patch.object(scheduler, "dispatch_manual", return_value=None):
            self.assertEqual(scheduler.run(once=True), 0)
        sweep.assert_called_once()

    def test_dispatch_bounds_concurrency_and_read_ahead_and_isolates_failures(self):
        scheduler = self.scheduler(max_concurrent_tenants=2, poll_seconds=1)
        lock = threading.Lock()
        counts = {"started": 0, "completed": 0, "produced": 0, "maximum": 0}
        def tenants():
            for index in range(8):
                with lock:
                    counts["produced"] += 1
                    self.assertLessEqual(counts["produced"] - counts["completed"], 2)
                yield str(index)
        def job(tenant):
            with lock:
                counts["started"] += 1
                counts["maximum"] = max(counts["maximum"], counts["started"] - counts["completed"])
            time.sleep(0.02)
            with lock:
                counts["completed"] += 1
            return {"tenant_id": tenant, "status": "failed" if tenant == "1" else "busy" if tenant == "2" else "succeeded"}
        scheduler.run_tenant = job
        totals = scheduler.sweep(tenants())
        self.assertEqual(totals["dispatched"], 8)
        self.assertEqual((totals["succeeded"], totals["failed"], totals["busy"]), (6, 1, 1))
        self.assertEqual(counts["maximum"], 2)
        outcomes = [json.loads(line) for line in (scheduler.directory / "cycles" / scheduler.cycle_id / "tenants.jsonl").read_text().splitlines()]
        self.assertEqual({row["tenant_id"] for row in outcomes}, {str(index) for index in range(8)})

    def test_discovery_failure_drains_active_jobs_and_keeps_diagnostics_secret_safe(self):
        scheduler = self.scheduler(max_concurrent_tenants=2, poll_seconds=1)
        def tenants(*args):
            yield "first"
            raise RuntimeError("secret database password")
        scheduler.run_tenant = lambda tenant: {"tenant_id": tenant, "status": "succeeded"}
        with patch.dict(os.environ, {"DATABASE_URL": "fixture"}), patch("adaptation_review.service.due_tenants", tenants):
            self.assertEqual(scheduler.run(once=True), 1)
        self.assertEqual(scheduler.last_cycle["succeeded"], 1)
        self.assertEqual(scheduler.last_cycle["status"], "failed")
        status = json.loads((scheduler.directory / "status.json").read_text())
        self.assertEqual(status["status"], "degraded")
        self.assertFalse(healthy(scheduler.config))
        self.assertNotIn("secret database password", (scheduler.directory / "events.jsonl").read_text())

    def test_ten_slots_are_shared_by_scheduled_and_manual_jobs(self):
        from concurrent.futures import ThreadPoolExecutor
        scheduler=self.scheduler(max_concurrent_tenants=10)
        full,release=threading.Event(),threading.Event()
        lock=threading.Lock()
        counts={'active':0,'peak':0}
        def worker(tenant,request_id=None):
            with lock:
                counts['active']+=1
                counts['peak']=max(counts['peak'],counts['active'])
                if counts['active']==10:full.set()
            try:
                if not release.wait(5):raise RuntimeError('test dispatch release timed out')
                return {'tenant_id':tenant,'status':'succeeded','exit_code':0}
            finally:
                with lock:counts['active']-=1
        with patch.dict(os.environ,{'DATABASE_URL':'fixture'}),patch('adaptation_review.service.reserve_request',return_value={'tenant_id':'manual-tenant','request_id':'manual-request'}),patch.object(scheduler,'_run_tenant',side_effect=worker),ThreadPoolExecutor(max_workers=11) as pool:
            pending=[pool.submit(scheduler.run_tenant,'scheduled-'+str(index)) for index in range(9)]
            pending.append(pool.submit(scheduler.dispatch_manual))
            try:
                self.assertTrue(full.wait(3),'ten review slots were not occupied')
                extra=pool.submit(scheduler.run_tenant,'overflow')
                deadline=time.monotonic()+2
                while not scheduler.capacity.waiters and time.monotonic()<deadline:time.sleep(.01)
                self.assertEqual(scheduler.capacity.active,10)
                self.assertFalse(extra.done())
            finally:release.set()
            results=[future.result(timeout=3) for future in pending]+[extra.result(timeout=3)]
        self.assertTrue(all(row['status']=='succeeded' for row in results))
        self.assertEqual(counts['peak'],10)
        self.assertEqual(scheduler.capacity.active,0)

    def test_database_failure_stays_degraded_between_retries(self):
        scheduler = self.scheduler()
        scheduler.collect_only = True
        statuses = []
        def heartbeat(status, **kwargs):
            statuses.append(status)
        scheduler.heartbeat = heartbeat
        scheduler.sweep = MagicMock(side_effect=RuntimeError("offline"))
        waits = []
        def waiting(seconds):
            waits.append(seconds)
            if len(waits) == 2:
                scheduler.stop.set()
        scheduler.stop.wait = waiting
        self.assertEqual(scheduler.run(), 0)
        self.assertEqual(scheduler.sweep.call_count, 1)
        self.assertEqual(statuses, ["degraded", "degraded", "stopped"])

    def test_manual_completion_rechecks_due_work_without_resetting_schedule(self):
        scheduler=self.scheduler()
        scheduler.collect_only=True
        calls=[]
        def sweep():
            calls.append(True)
            if len(calls)==1:scheduler.recheck_due.set()
            else:scheduler.stop.set()
            return {'failed':0,'timed_out':0,'cancelled':0}
        scheduler.sweep=sweep
        scheduler.stop.wait=lambda seconds:None
        future=datetime.now(timezone.utc)+timedelta(hours=1)
        with patch('adaptation_review.service.next_sweep',return_value=future) as timer:
            self.assertEqual(scheduler.run(),0)
        self.assertEqual(len(calls),2)
        timer.assert_called_once()

    def test_stop_never_consumes_or_dispatches_more_tenants(self):
        scheduler = self.scheduler()
        scheduler.stop.set()
        def tenants():
            self.fail("shutdown must stop discovery")
            yield "never"
        self.assertEqual(scheduler.sweep(tenants())["dispatched"], 0)

    def test_process_command_keeps_tenant_separate_and_classifies_exit_codes(self):
        scheduler = self.scheduler()
        for code, status in ((0, "succeeded"), (1, "failed"), (2, "busy")):
            child = MagicMock()
            child.poll.return_value = code
            child.wait.return_value = code
            with patch("adaptation_review.service.subprocess.Popen", return_value=child) as start:
                result = scheduler.run_tenant("tenant-a")
            self.assertEqual(result["status"], status)
            command = start.call_args.args[0]
            self.assertEqual(command[command.index("--tenant") + 1], "tenant-a")
            self.assertNotIn("shell", start.call_args.kwargs)
            self.assertEqual(scheduler.active, {})

    def test_tenant_deadline_terminates_job_and_records_timeout(self):
        scheduler = self.scheduler(tenant_timeout_seconds=1)
        child = MagicMock()
        child.poll.return_value = None
        child.wait.return_value = 1
        with patch("adaptation_review.service.subprocess.Popen", return_value=child), \
             patch("adaptation_review.service.time.monotonic", side_effect=[0, 2]), \
             patch.object(scheduler, "terminate") as terminate:
            result = scheduler.run_tenant("tenant-a")
        self.assertEqual(result["status"], "timed_out")
        terminate.assert_called_once_with(child)
        self.assertEqual(scheduler.active, {})

    def test_health_requires_fresh_normal_status(self):
        scheduler = self.scheduler()
        self.assertFalse(healthy(scheduler.config))
        scheduler.heartbeat("idle")
        self.assertTrue(healthy(scheduler.config))
        scheduler.heartbeat("degraded")
        self.assertFalse(healthy(scheduler.config))
        write_json(scheduler.directory / "status.json", {"status": "running", "heartbeat_at": (datetime.now(timezone.utc) - timedelta(minutes=5)).isoformat()})
        self.assertFalse(healthy(scheduler.config))

    def test_manual_activity_is_not_reported_as_an_idle_service(self):
        scheduler=self.scheduler()
        scheduler.active['request']={'tenant_id':'tenant-a','request_id':'request'}
        scheduler.heartbeat('idle')
        value=json.loads((scheduler.directory/'status.json').read_text())
        self.assertEqual(value['status'],'running')
        self.assertEqual(value['active_tenants'],['tenant-a'])

    def test_termination_cleans_a_descendant_in_a_separate_session(self):
        scheduler = self.scheduler(shutdown_grace_seconds=1)
        pid_file = self.root / "descendant.pid"
        program = "import subprocess,sys,time; from pathlib import Path; p=subprocess.Popen([sys.executable,'-c','import time; time.sleep(120)'],start_new_session=True); Path(sys.argv[1]).write_text(str(p.pid)); time.sleep(120)"
        kwargs = {"creationflags": subprocess.CREATE_NEW_PROCESS_GROUP | subprocess.CREATE_NO_WINDOW} if os.name == "nt" else {"start_new_session": True}
        child = subprocess.Popen([sys.executable, "-c", program, str(pid_file)], **kwargs)
        descendant = None
        try:
            deadline = time.monotonic() + 5
            while not pid_file.exists() and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertTrue(pid_file.exists())
            descendant = psutil.Process(int(pid_file.read_text()))
            scheduler.terminate(child)
            self.assertIsNotNone(child.poll())
            self.assertTrue(not descendant.is_running() or descendant.status() == psutil.STATUS_ZOMBIE)
        finally:
            if child.poll() is None:
                child.kill()
            child.wait()
            if descendant is not None and descendant.is_running():
                try:
                    descendant.kill()
                except psutil.NoSuchProcess:
                    pass


if __name__ == "__main__":
    unittest.main()
