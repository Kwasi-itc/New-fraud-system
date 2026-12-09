"""The trainer service loop: discover, claim, train with bounded concurrency.

- Discovery reads core.anomaly_training_queue_v1 (tenants with claimable
  requests, oldest first, bounded page) and is woken early by
  LISTEN anomaly_training_requests (payload: tenant id); polling every
  poll_seconds keeps working when notifications are lost.
- Claims go through the API for one tenant at a time while a job slot is
  free (max_concurrent_jobs, default 1). A tenant whose claim returns 204 is
  skipped until the next pass.
- Each job runs in a worker thread (runner.Job) with its own heartbeat.
- SIGTERM/SIGINT: stop claiming; running jobs abandon at their next
  checkpoint without submitting (their leases expire and the requests are
  retried); a job that already submitted still completes.
- status.json in state_directory is rewritten every loop; --healthcheck
  reads it.

Database connections: one for discovery, one for LISTEN, and one per running
job while it reads vectors (default total 3).
"""
from __future__ import annotations

import argparse
from concurrent.futures import Future, ThreadPoolExecutor
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import signal
import socket
import sys
import tempfile
import threading
import time

from . import SERVICE_NAME, __version__
from . import artifact as artifacts
from . import store
from .api import ApiError, DecisionEngineClient, TransportError
from .auth import ServiceSigner
from .config import Environment, ServiceConfig
from .logging import EventLog
from .runner import Job, JobSettings

NOTIFY_CHANNEL = "anomaly_training_requests"


def worker_id() -> str:
    return f"{SERVICE_NAME}-{socket.gethostname()}-{os.getpid()}"[:200]


def write_json_atomic(path: Path, value: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd, temporary = tempfile.mkstemp(dir=path.parent, prefix=".status-", suffix=".tmp")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(value, handle)
        os.replace(temporary, path)
    except BaseException:
        try:
            os.unlink(temporary)
        except OSError:
            pass
        raise


class TrainerService:
    def __init__(self, env: Environment, config: ServiceConfig, client: DecisionEngineClient, log: EventLog,
                 stop: threading.Event | None = None, job_factory=None):
        self.env, self.config, self.client, self.log = env, config, client, log
        self.stop = stop or threading.Event()
        self.wake = threading.Event()
        self.worker_id = worker_id()
        self.job_settings = JobSettings(batch_rows=config.batch_rows, sql_timeout_seconds=config.sql_timeout_seconds,
                                        lease_seconds=config.lease_seconds,
                                        limits=artifacts.Limits(max_bytes=config.max_artifact_bytes))
        self.job_factory = job_factory or (lambda tenant, claim: Job(self.client, self.env.database_url, tenant, claim,
                                                                     self.job_settings, self.log.bind(tenant_id=tenant),
                                                                     self.stop))
        self.active: dict[Future, dict] = {}
        self.lock = threading.Lock()
        self.status_path = Path(config.state_directory) / "status.json"
        self.degraded_reason: str | None = None
        self.results: list = []

    # -- status ---------------------------------------------------------------
    def write_status(self, status: str) -> None:
        with self.lock:
            active = list(self.active.values())
        if status == "idle" and active:
            status = "running"
        if self.degraded_reason and status in ("idle", "running"):
            status = "degraded"
        write_json_atomic(self.status_path, {
            "status": status, "heartbeat_at": datetime.now(timezone.utc).isoformat(), "worker_id": self.worker_id,
            "version": __version__, "active_jobs": active, "degraded_reason": self.degraded_reason,
            "settings": self.config.as_dict()})

    # -- notifications ----------------------------------------------------------
    def _listen(self) -> None:
        conn = None
        while not self.stop.is_set():
            try:
                if conn is None:
                    conn = store.connect(self.env.database_url, sql_timeout_seconds=self.config.sql_timeout_seconds,
                                         application_name=SERVICE_NAME + "-listen")
                    conn.execute("LISTEN " + NOTIFY_CHANNEL)
                    self.log.emit("service.listening", channel=NOTIFY_CHANNEL)
                for _ in conn.notifies(timeout=min(5, self.config.poll_seconds), stop_after=1):
                    self.wake.set()
            except Exception as error:  # noqa: BLE001 - polling continues without notifications
                self.log.emit("service.listen_failed", error_type=type(error).__name__)
                if conn is not None:
                    try:
                        conn.close()
                    except Exception:  # noqa: BLE001
                        pass
                    conn = None
                self.stop.wait(self.config.poll_seconds)
        if conn is not None:
            conn.close()

    # -- main loop --------------------------------------------------------------
    def _free_slots(self) -> int:
        with self.lock:
            return self.config.max_concurrent_jobs - len(self.active)

    def _job_done(self, future: Future) -> None:
        with self.lock:
            info = self.active.pop(future, {})
        try:
            result = future.result()
            self.results.append(result)
        except BaseException as error:  # a job must never take the service down silently
            self.log.emit("service.job_crashed", error_type=type(error).__name__, **info)
        self.wake.set()

    def _discover(self, conn_holder: list) -> list[str]:
        if conn_holder[0] is None:
            conn_holder[0] = store.connect(self.env.database_url, sql_timeout_seconds=self.config.sql_timeout_seconds,
                                           application_name=SERVICE_NAME + "-discovery")
        return store.discover_tenants(conn_holder[0], self.config.discovery_page_size)

    def _claim_pass(self, pool: ThreadPoolExecutor, conn_holder: list) -> int:
        """One discovery pass; returns the number of jobs started."""
        try:
            tenants = self._discover(conn_holder)
            if self.degraded_reason == "discovery_failed":
                self.degraded_reason = None
        except Exception as error:  # noqa: BLE001
            self.degraded_reason = "discovery_failed"
            self.log.emit("service.discovery_failed", error_type=type(error).__name__)
            if conn_holder[0] is not None:
                try:
                    conn_holder[0].close()
                except Exception:  # noqa: BLE001
                    pass
                conn_holder[0] = None
            return 0
        started = 0
        for tenant in tenants:
            if self.stop.is_set() or self._free_slots() <= 0:
                break
            try:
                claim = self.client.claim(tenant, self.worker_id, self.config.lease_seconds)
            except (ApiError, TransportError) as error:
                self.log.emit("service.claim_failed", tenant_id=tenant, error_type=type(error).__name__,
                              status=getattr(error, "status", None), code=getattr(error, "code", None))
                continue
            if claim is None:
                continue
            request = claim["training_request"]
            info = {"tenant_id": tenant, "training_request_id": request.get("id")}
            self.log.emit("service.claimed", attempt=request.get("attempts"), **info)
            job = self.job_factory(tenant, claim)
            with self.lock:
                future = pool.submit(job.run)
                self.active[future] = info
            future.add_done_callback(self._job_done)
            started += 1
        return started

    def run(self, once: bool = False) -> int:
        self.log.emit("service.started", worker_id=self.worker_id, version=__version__, settings=self.config.as_dict(),
                      once=once)
        listener = None
        if self.config.listen and not once:
            listener = threading.Thread(target=self._listen, name="anomaly-listen", daemon=True)
            listener.start()
        conn_holder = [None]
        pool = ThreadPoolExecutor(max_workers=self.config.max_concurrent_jobs, thread_name_prefix="anomaly-job")
        try:
            while not self.stop.is_set():
                self.write_status("idle")
                started = self._claim_pass(pool, conn_holder) if self._free_slots() > 0 else 0
                if once and started == 0:
                    with self.lock:
                        running = list(self.active)
                    if not running:
                        break
                if started and self._free_slots() > 0:
                    continue  # drain: more work may be claimable right away
                self.wake.wait(self.config.poll_seconds)
                self.wake.clear()
        finally:
            self.stop.set()
            self.write_status("stopping")
            deadline = time.monotonic() + self.config.shutdown_grace_seconds
            pool.shutdown(wait=False, cancel_futures=True)
            while True:
                with self.lock:
                    running = list(self.active)
                if not running or time.monotonic() > deadline:
                    break
                time.sleep(0.2)
            if conn_holder[0] is not None:
                conn_holder[0].close()
            if listener is not None:
                listener.join(timeout=10)
            self.write_status("stopped")
            self.log.emit("service.stopped", abandoned_jobs=len(running))
        return 0


def healthy(config: ServiceConfig) -> bool:
    try:
        value = json.loads((Path(config.state_directory) / "status.json").read_text(encoding="utf-8"))
        age = (datetime.now(timezone.utc) - datetime.fromisoformat(value["heartbeat_at"])).total_seconds()
        return value["status"] in ("idle", "running") and 0 <= age <= max(90, 3 * config.poll_seconds)
    except (OSError, ValueError, KeyError, TypeError):
        return False


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="Anomaly trainer service")
    parser.add_argument("--service-config", default=os.environ.get("ANOMALY_TRAINER_SERVICE_CONFIG"))
    parser.add_argument("--once", action="store_true", help="process claimable requests, then exit")
    parser.add_argument("--healthcheck", action="store_true")
    args = parser.parse_args(argv)
    log = EventLog()
    try:
        config = ServiceConfig.load(args.service_config)
        if args.healthcheck:
            return 0 if healthy(config) else 1
        env = Environment.load()
        signer = ServiceSigner.from_file(env.signing_key_file, env.signing_key_id, env.service_id)
        client = DecisionEngineClient(env.decision_engine_url, signer, timeout=config.http_timeout_seconds)
        service = TrainerService(env, config, client, log)
        for name in (signal.SIGINT, signal.SIGTERM):
            signal.signal(name, lambda signum, frame: (service.stop.set(), service.wake.set()))
        return service.run(once=args.once)
    except Exception as error:  # noqa: BLE001 - startup errors are reported by type, then exit non-zero
        log.emit("service.failed", error_type=type(error).__name__, message=str(error)[:300])
        return 1


if __name__ == "__main__":
    sys.exit(main())
