"""Managed, bounded scheduler for all active tenants in the shared database."""
from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor, wait, FIRST_COMPLETED
from dataclasses import asdict, dataclass, fields
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import threading
import time
from uuid import uuid4

from .config import Config, cutoff
from .logging import EventLog
from .reporting import write_json
from .manual_queue import DispatchCapacity, listen_for_requests, reserve_request

ROOT = Path(__file__).resolve().parent.parent
ZERO_UUID = "00000000-0000-0000-0000-000000000000"
DUE_TENANTS_SQL = """
    SELECT t.id::text FROM core.tenants t
    LEFT JOIN core.adaptation_state s ON s.tenant_id=t.id
    WHERE t.id>%s::uuid AND t.status='active'
      AND (s.last_completed_end IS NULL OR s.last_completed_end<%s)
      AND (s.lease_until IS NULL OR s.lease_until<clock_timestamp())
    ORDER BY t.id LIMIT %s
"""


@dataclass(frozen=True)
class ServiceConfig:
    schedule_interval_minutes: int = 60
    max_concurrent_tenants: int = 1
    tenant_page_size: int = 100
    poll_seconds: int = 5
    retry_seconds: int = 60
    tenant_timeout_seconds: int = 3600
    shutdown_grace_seconds: int = 30

    @classmethod
    def load(cls, path=None):
        value = json.loads(Path(path).read_text(encoding="utf-8-sig")) if path else {}
        if not isinstance(value, dict) or set(value) - {field.name for field in fields(cls)}:
            raise ValueError("unknown or invalid service settings")
        result = cls(**value)
        limits = {"schedule_interval_minutes": (1, 1440), "max_concurrent_tenants": (1, 10),
                  "tenant_page_size": (1, 1000), "poll_seconds": (1, 30), "retry_seconds": (5, 3600),
                  "tenant_timeout_seconds": (1, 86400), "shutdown_grace_seconds": (1, 300)}
        for name, (minimum, maximum) in limits.items():
            if type(getattr(result, name)) is not int or not minimum <= getattr(result, name) <= maximum:
                raise ValueError("invalid service setting: " + name)
        return result


def next_sweep(now, interval_minutes, delay_minutes):
    """Next UTC cadence boundary plus the ingestion delay, strictly after now."""
    interval = interval_minutes * 60
    delay = delay_minutes * 60
    stamp = ((now.timestamp() - delay) // interval + 1) * interval + delay
    return datetime.fromtimestamp(stamp, timezone.utc)


def due_tenants(dsn, config, service_config):
    """Keyset pages, autocommit reads, one connection; no transaction spans a job.

    The decision-owned scheduler reads data-model-owned tenant identity/status
    only. It never mutates the tenant catalog. Checkpoints/leases remain owned
    by the existing tenant worker, including when multiple schedulers race.
    """
    import psycopg
    with psycopg.connect(dsn, autocommit=True, connect_timeout=5,
                         application_name="fraud-adaptation-scheduler",
                         options=f"-c statement_timeout={config.sql_timeout_seconds * 1000} -c timezone=UTC") as conn:
        now = conn.execute("SELECT clock_timestamp()").fetchone()[0]
        eligible_end = cutoff(now, config.ingestion_delay_minutes)
        after = ZERO_UUID
        while True:
            rows = conn.execute(DUE_TENANTS_SQL, (after, eligible_end, service_config.tenant_page_size)).fetchall()
            if not rows:
                break
            after = rows[-1][0]
            yield from (row[0] for row in rows)


def service_directory(config):
    return Path(config.artifact_directory) / "services" / socket.gethostname()


class Scheduler:
    def __init__(self, config_path, service_config, stop=None, collect_only=False):
        self.config_path = Path(config_path).resolve()
        self.config = Config.load(self.config_path)
        self.settings = service_config
        self.stop = stop or threading.Event()
        self.collect_only = collect_only
        self.directory = service_directory(self.config)
        self.directory.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.log = EventLog(self.directory / "events.jsonl", None)
        self.active = {}
        self.lock = threading.Lock()
        self.cycle_id = None
        self.last_cycle = None
        self.degraded = False
        self.manual_error = False
        self.capacity = DispatchCapacity(self.settings.max_concurrent_tenants)
        self.recheck_due = threading.Event()

    def heartbeat(self, status, **extra):
        with self.lock:
            active = sorted({row['tenant_id'] for row in self.active.values()})
        if active and status=='idle':status='running'
        write_json(self.directory / "status.json", {
            "status": "degraded" if self.manual_error and status in ('running','idle') else status, "heartbeat_at": datetime.now(timezone.utc).isoformat(),
            "cycle_id": self.cycle_id, "active_tenants": active,
            "settings": asdict(self.settings), "last_cycle": self.last_cycle, **extra,
        })

    def run_tenant(self, tenant, request_id=None):
        with self.capacity.slot(self.stop) as acquired:
            if not acquired: return {"tenant_id":tenant,"status":"cancelled"}
            return self._run_tenant(tenant,request_id)

    def _run_tenant(self, tenant, request_id=None):
        command = [sys.executable, "-u", "-m", "adaptation_review", "--config", str(self.config_path), "--tenant", tenant]
        if request_id:
            command.extend(['--request-id',request_id])
        else:
            command.extend(['--trigger-source','scheduled'])
        if self.collect_only:
            command.append("--collect-only")
        started = time.monotonic()
        process = None
        job_id = request_id or str(uuid4())
        try:
            if self.stop.is_set():
                return {"tenant_id": tenant, "status": "cancelled"}
            kwargs = {"creationflags": subprocess.CREATE_NEW_PROCESS_GROUP} if os.name == "nt" else {"start_new_session": True}
            process = subprocess.Popen(command, cwd=ROOT, stdin=subprocess.DEVNULL, **kwargs)
            with self.lock:
                self.active[job_id] = {'process':process,'tenant_id':tenant,'request_id':request_id}
            reason = None
            while process.poll() is None:
                if self.stop.is_set():
                    reason = "cancelled"
                    break
                if time.monotonic() - started >= self.settings.tenant_timeout_seconds:
                    reason = "timed_out"
                    break
                time.sleep(0.1)
            if reason:
                self.terminate(process)
            code = process.wait()
            status = reason or ("succeeded" if code == 0 else "busy" if code == 2 else "failed")
            return {"tenant_id": tenant, "status": status, "exit_code": code}
        except Exception as error:
            if process is not None and process.poll() is None:
                self.terminate(process)
            return {"tenant_id": tenant, "status": "failed", "error_type": type(error).__name__}
        finally:
            with self.lock:
                self.active.pop(job_id, None)

    def dispatch_manual(self):
        # Reserve only after capacity is available, so queued requests cannot
        # expire their startup reservations while waiting for scheduled work.
        with self.capacity.slot(self.stop) as acquired:
            if not acquired: return None
            request=reserve_request(os.environ['DATABASE_URL'],self.config.sql_timeout_seconds,self.config.ingestion_delay_minutes)
            if request is None: return None
            result=self._run_tenant(request['tenant_id'],request['request_id'])
            # A scheduled sweep may have skipped this tenant while its manual
            # lease was held. Recheck due checkpoints without moving the timer.
            self.recheck_due.set()
            self.log.emit('scheduler.manual_request.finished',request_id=request['request_id'],**result)
            directory=self.directory/'requests'
            directory.mkdir(exist_ok=True,mode=0o700)
            write_json(directory/(request['request_id']+'.json'),{**request,**result})
            return result

    def manual_loop(self):
        listener = None
        try:
            while not self.stop.is_set():
                if listener is None:
                    try:
                        listener = listen_for_requests(os.environ['DATABASE_URL'], self.config.sql_timeout_seconds)
                    except Exception as error:
                        # Notification failure must not disable durable polling.
                        self.log.emit('scheduler.manual_listener.unavailable',error_type=type(error).__name__)
                try:
                    result = self.dispatch_manual()
                    self.manual_error = False
                except Exception as error:
                    self.manual_error = True
                    self.log.emit('scheduler.manual_dispatch.failed',error_type=type(error).__name__)
                    self.stop.wait(self.settings.poll_seconds)
                    continue
                if result is not None:
                    # Drain ready requests without sleeping between jobs.
                    continue
                if listener is None:
                    self.stop.wait(self.settings.poll_seconds)
                    continue
                try:
                    for _ in listener.notifies(timeout=self.settings.poll_seconds, stop_after=1):
                        self.log.emit('scheduler.manual_request.woken')
                except Exception as error:
                    self.log.emit('scheduler.manual_listener.disconnected',error_type=type(error).__name__)
                    listener.close()
                    listener = None
                    self.stop.wait(self.settings.poll_seconds)
        finally:
            if listener is not None:
                listener.close()

    def terminate(self, process):
        import psutil
        try:
            descendants = psutil.Process(process.pid).children(recursive=True)
        except psutil.NoSuchProcess:
            descendants = []
        # The worker handles SIGTERM as an interruption and kills its own Codex
        # child in run_process's finally block before releasing its tenant lease.
        if os.name == "nt":
            try:
                process.send_signal(signal.CTRL_BREAK_EVENT)
            except OSError:
                pass
        else:
            try:
                process.terminate()
            except ProcessLookupError:
                pass
        try:
            process.wait(timeout=self.settings.shutdown_grace_seconds)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
        finally:
            # Codex starts its own session. Kill remaining descendants even if
            # the parent exited before its cleanup ran (notably on Windows).
            for child in descendants:
                try:
                    child.kill()
                except psutil.NoSuchProcess:
                    pass
            psutil.wait_procs(descendants, timeout=5)

    def sweep(self, tenants=None):
        self.cycle_id = str(uuid4())
        cycle = self.directory / "cycles" / self.cycle_id
        cycle.mkdir(parents=True, mode=0o700)
        totals = {name: 0 for name in ("dispatched", "succeeded", "busy", "failed", "timed_out", "cancelled")}
        self.log.emit("scheduler.cycle.started", cycle_id=self.cycle_id)
        source = iter(tenants if tenants is not None else due_tenants(os.environ["DATABASE_URL"], self.config, self.settings))
        exhausted = False
        discovery_error = None
        try:
            with ThreadPoolExecutor(max_workers=self.settings.max_concurrent_tenants) as pool:
                try:
                    pending = set()
                    while pending or not exhausted:
                        while not exhausted and not self.stop.is_set() and len(pending) < self.settings.max_concurrent_tenants:
                            try:
                                tenant = next(source)
                            except StopIteration:
                                exhausted = True
                                break
                            except Exception as error:
                                discovery_error = error
                                exhausted = True
                                break
                            pending.add(pool.submit(self.run_tenant, tenant))
                            totals["dispatched"] += 1
                        if self.stop.is_set():
                            exhausted = True
                        self.heartbeat("stopping" if self.stop.is_set() else "degraded" if discovery_error else "running")
                        if not pending:
                            break
                        completed, pending = wait(pending, timeout=self.settings.poll_seconds, return_when=FIRST_COMPLETED)
                        for future in completed:
                            result = future.result()
                            totals[result["status"]] += 1
                            with (cycle / "tenants.jsonl").open("a", encoding="utf-8") as file:
                                file.write(json.dumps(result) + "\n")
                            self.log.emit("scheduler.tenant.finished", cycle_id=self.cycle_id, **result)
                except BaseException:
                    self.stop.set()
                    raise
        finally:
            close = getattr(source, "close", None)
            if close:
                close()
            self.last_cycle = {"cycle_id": self.cycle_id, "status": "failed" if discovery_error else "cancelled" if self.stop.is_set() else "completed", **totals}
            write_json(cycle / "result.json", self.last_cycle)
        if discovery_error:
            raise discovery_error
        self.log.emit("scheduler.cycle.completed", **self.last_cycle)
        return totals

    def run(self, once=False):
        thread=None
        exit_code=1
        if not once and not self.collect_only:
            thread=threading.Thread(target=self.manual_loop,name='adaptation-manual-dispatch')
            thread.start()
        try:
            exit_code=self._run(once)
            return exit_code
        finally:
            self.stop.set()
            if thread: thread.join()
            self.heartbeat('stopped' if exit_code==0 else 'degraded')

    def _run(self, once=False):
        next_at = datetime.now(timezone.utc)  # restart catches up immediately
        self.log.emit("scheduler.started", settings=asdict(self.settings), collect_only=self.collect_only)
        while not self.stop.is_set():
            now = datetime.now(timezone.utc)
            scheduled_due = now >= next_at
            if scheduled_due or self.recheck_due.is_set():
                self.recheck_due.clear()
                try:
                    totals = self.sweep()
                except Exception as error:
                    self.degraded = True
                    self.log.emit("scheduler.cycle.failed", error_type=type(error).__name__)
                    self.heartbeat("degraded", error_type=type(error).__name__)
                    if once or self.stop.is_set():
                        return 1
                    next_at = datetime.now(timezone.utc) + timedelta(seconds=self.settings.retry_seconds)
                else:
                    self.degraded = False
                    if once:
                        if not self.collect_only:
                            manual=self.dispatch_manual()
                            if manual and manual['status'] in ('failed','timed_out','cancelled'):
                                return 1
                        return int(bool(totals["failed"] or totals["timed_out"] or totals["cancelled"]))
                    if scheduled_due:
                        next_at = next_sweep(datetime.now(timezone.utc), self.settings.schedule_interval_minutes,
                                             self.config.ingestion_delay_minutes)
                    self.heartbeat("idle", next_sweep_at=next_at.isoformat())
            else:
                self.heartbeat("degraded" if self.degraded else "idle", next_sweep_at=next_at.isoformat())
            self.stop.wait(self.settings.poll_seconds)
        self.log.emit("scheduler.stopped")
        return 0


def healthy(config):
    try:
        value = json.loads((service_directory(config) / "status.json").read_text(encoding="utf-8"))
        age = (datetime.now(timezone.utc) - datetime.fromisoformat(value["heartbeat_at"])).total_seconds()
        return value["status"] in ("idle", "running") and 0 <= age <= max(90, config.sql_timeout_seconds * 2)
    except (OSError, ValueError, KeyError, TypeError):
        return False


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True, type=Path)
    parser.add_argument("--service-config", type=Path)
    parser.add_argument("--once", action="store_true")
    parser.add_argument("--collect-only", action="store_true")
    parser.add_argument("--healthcheck", action="store_true")
    args = parser.parse_args(argv)
    try:
        config = Config.load(args.config)
        if args.healthcheck:
            return 0 if healthy(config) else 1
        scheduler = Scheduler(args.config, ServiceConfig.load(args.service_config), collect_only=args.collect_only)
        for name in (signal.SIGINT, signal.SIGTERM):
            signal.signal(name, lambda signum, frame: scheduler.stop.set())
        if hasattr(signal, "SIGBREAK"):
            signal.signal(signal.SIGBREAK, lambda signum, frame: scheduler.stop.set())
        return scheduler.run(args.once)
    except Exception as error:
        print(json.dumps({"status": "service_failed", "error_type": type(error).__name__}), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
