from __future__ import annotations

import argparse
from datetime import datetime
import json
import os
import signal
from pathlib import Path
import sys
import traceback
from uuid import UUID, uuid4

from .config import Config
from .process import Processes
from .runner import run_review, ValidationExhausted
from .store import Busy, InactiveTenant, ModelCallsDisabled, ModelCallsDisabledDuringRun, Store
from .setup_runner import run_setup
from .logging import EventLog, stage
from .providers.base import ProviderError, redact


def interrupted(signum, frame):
    raise KeyboardInterrupt()


def main():
    signal.signal(signal.SIGTERM, interrupted)
    if hasattr(signal, 'SIGBREAK'):
        signal.signal(signal.SIGBREAK, interrupted)
    parser = argparse.ArgumentParser(description="Hourly draft-proposal reviewer; never publishes scenarios")
    parser.add_argument("--config", required=True, type=Path)
    parser.add_argument("--tenant", type=UUID, help="tenant to review (required except with --check-provider)")
    parser.add_argument("--check-provider", action="store_true", help="verify model-provider credentials and model access with one minimal call, then exit")
    parser.add_argument("--trigger-source",choices=("cli","scheduled"),default="cli")
    parser.add_argument("--request-id",type=UUID,help="persisted manual request to execute without advancing the schedule checkpoint")
    parser.add_argument("--collect-only", action="store_true", help="export evidence without model calls or advancing the review checkpoint")
    parser.add_argument("--start-at", type=datetime.fromisoformat, help="initial UTC hour, used only before the first completed checkpoint")
    args = parser.parse_args()
    if args.check_provider:
        from .providers.check import check_provider
        return check_provider(args.config)
    if args.tenant is None:
        parser.error("--tenant is required")
    if args.request_id and (args.collect_only or args.start_at or not args.request_id.int):
        parser.error('manual requests cannot use collection-only or start-at overrides')
    store, log, run_directory, invocation_directory = None, None, None, None
    results = []
    try:
        config = Config.load(args.config)
        if args.tenant.int == 0:
            raise ValueError("tenant UUID must be nonzero")
        if args.start_at and (args.start_at.tzinfo is None or args.start_at.minute or args.start_at.second or args.start_at.microsecond):
            raise ValueError("start-at must be an exact hour with an explicit timezone")
        root = Path(config.artifact_directory).resolve() / str(args.tenant)
        root.mkdir(parents=True, exist_ok=True, mode=0o700)
        invocation_directory = root / "invocations" / str(uuid4())
        invocation_directory.mkdir(parents=True, mode=0o700)
        log = EventLog(invocation_directory / "events.jsonl", str(args.tenant))
        log.emit("invocation.started", collect_only=args.collect_only, start_at=args.start_at.isoformat() if args.start_at else None,
                 trigger_source="manual" if args.request_id else args.trigger_source,request_id=str(args.request_id) if args.request_id else None,
                 config_path=str(args.config.resolve()), artifacts=str(invocation_directory), max_attempts=config.max_attempts,
                 response_schema_version=5, scoring_policy=config.scoring_policy,
                 max_catchup_windows=config.max_catchup_windows, sample_limit=config.sample_limit,
                 evidence_fields=config.evidence_fields, sql_timeout_seconds=config.sql_timeout_seconds)
        dsn = os.environ.get("DATABASE_URL")
        if not dsn:
            raise ValueError("DATABASE_URL is required")
        with stage(log, "database_connection"):
            store = Store(dsn, config, str(args.tenant), log=log,trigger_source=args.trigger_source,request_id=str(args.request_id) if args.request_id else None)
        log.observer = store.progress
        store.allow_without_model = args.collect_only
        for _ in range(1 if args.collect_only or args.request_id else config.max_catchup_windows):
            log.bind_run(None, None)
            run_directory = None
            if store.claim(args.start_at) is None:
                log.emit("invocation.up_to_date")
                print(json.dumps({"status": "up_to_date"}))
                (invocation_directory / "result.json").write_text(json.dumps({"status": "up_to_date", "runs": results}, indent=2), encoding="utf-8")
                return 0
            run_directory = root / store.run_id
            run_directory.mkdir(mode=0o700)
            log.bind_run(store.run_id, run_directory)
            log.emit("review.started", window_start=store.start.isoformat(), window_end=store.end.isoformat(), artifacts=str(run_directory), mode=store.mode)
            processes = Processes(config, run_directory, store.renew, log=log)
            if store.mode == "setup":
                # Tenant setup assistant (docs/AI_ASSIST_TENANT_SETUP.md).
                result = run_setup(store, processes, config, log=log)
            else:
                result = run_review(store, processes, config, args.collect_only, log=log)
            results.append(result)
            print(json.dumps(result), flush=True)
            store.run_id = None
        log.emit("invocation.completed", runs_completed=len(results))
        (invocation_directory / "result.json").write_text(json.dumps({"status": "completed", "runs": results}, indent=2), encoding="utf-8")
        return 0
    except ModelCallsDisabled:
        # Opt-in: model calls are not enabled for the tenant (no settings row
        # or model_calls_enabled=false). Nothing was claimed or sent; a manual
        # or setup request was marked failed (model_calls_disabled) in claim.
        if log: log.emit("invocation.skipped_model_calls_disabled", error_code=ModelCallsDisabled.code)
        summary = {"status": "skipped_model_calls_disabled", "error_code": ModelCallsDisabled.code, "tenant_id": str(args.tenant)}
        if invocation_directory:
            (invocation_directory / "result.json").write_text(json.dumps(summary, indent=2), encoding="utf-8")
        print(json.dumps(summary))
        return 0
    except InactiveTenant:
        if log: log.emit("invocation.skipped_inactive")
        print(json.dumps({"status": "skipped_inactive", "tenant_id": str(args.tenant)}))
        return 0
    except Busy:
        if log: log.emit("invocation.busy")
        print(json.dumps({"status": "busy", "message": "tenant lease unavailable or lost"}), file=sys.stderr)
        return 2
    except (Exception, KeyboardInterrupt) as error:
        completion_status = getattr(store, "completion_status", None) if store else None
        checkpoint_advanced = bool(getattr(store,"checkpoint_advanced",False)) if store else False
        if log:
            log.emit("invocation.failed", error_type=type(error).__name__, error_code=getattr(error, "code", None) if isinstance(error, ProviderError) else None, checkpoint_advanced=checkpoint_advanced, database_run_status=completion_status)
        failure_directory = run_directory or invocation_directory
        if failure_directory:
            (failure_directory / "failure.txt").write_text("".join(traceback.format_exception(error)), encoding="utf-8")
            (failure_directory / "result.json").write_text(json.dumps({"status": "failed", "error_type": type(error).__name__, "checkpoint_advanced": checkpoint_advanced, "database_run_status": completion_status}, indent=2), encoding="utf-8")
        if store is not None and store.run_id is not None and completion_status is None:
            try:
                store.fail(redact(str(error), []), invalid=isinstance(error, ValidationExhausted),
                           code=error.code if isinstance(error, (ProviderError, ModelCallsDisabledDuringRun)) else None)
            except Exception:
                if log: log.emit("failure_persistence.failed")
                print("Could not persist failure; run will be recovered after lease expiry", file=sys.stderr)
        # Do not print exception messages that might contain connection strings,
        # generated payloads, or service diagnostics to shared scheduler logs.
        print(json.dumps({"status": "failed", "error_type": type(error).__name__, "message": "Review failed; inspect restricted run artifacts and database run state"}), file=sys.stderr)
        return 1
    finally:
        if store is not None:
            store.close()


if __name__ == "__main__":
    sys.exit(main())
