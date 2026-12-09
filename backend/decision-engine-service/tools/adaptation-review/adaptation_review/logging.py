"""Structured metadata logs; payloads and detailed failures stay in artifacts."""
from contextlib import contextmanager
from datetime import datetime, timezone
import json
from pathlib import Path
import re
import sys
import time


class NullLog:
    def emit(self, event, **fields):
        pass


class EventLog:
    def __init__(self, path, tenant_id, echo=True):
        self.path, self.tenant_id, self.echo = Path(path), tenant_id, echo
        self.path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.run_id, self.run_path = None, None
        self.observer = None

    def bind_run(self, run_id, directory):
        self.run_id = run_id
        self.run_path = Path(directory) / "events.jsonl" if directory else None

    def emit(self, event, **fields):
        # Callers supply counts, paths, timings and verdicts, never raw SQL
        # parameters, exception messages, prompts or transaction bodies.
        safe = {key: "[REDACTED]" if re.search(r"password|secret|authorization|token$|database_url|dsn$|private_key", key, re.I) else value
                for key, value in fields.items()}
        record = {"timestamp": datetime.now(timezone.utc).isoformat(), "event": event,
                  "tenant_id": self.tenant_id, "run_id": self.run_id, **safe}
        line = json.dumps(record, ensure_ascii=False, allow_nan=False) + "\n"
        for path in (self.path, self.run_path):
            if path is not None:
                with path.open("a", encoding="utf-8") as file:
                    file.write(line)
        if self.echo:
            sys.stderr.write(line)
            sys.stderr.flush()
        if self.observer is not None and self.run_id:
            self.observer(event, fields)


@contextmanager
def stage(log, name, **metadata):
    started = time.monotonic()
    log.emit(name + ".started", **metadata)
    result = {}
    try:
        yield result
    except BaseException as error:
        log.emit(name + ".failed", error_type=type(error).__name__, elapsed_ms=round((time.monotonic()-started)*1000, 2), **metadata)
        raise
    else:
        log.emit(name + ".completed", elapsed_ms=round((time.monotonic()-started)*1000, 2), **metadata, **result)
