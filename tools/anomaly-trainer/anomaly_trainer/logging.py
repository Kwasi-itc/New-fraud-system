"""Structured JSON-lines logs on stderr (one object per event).

Callers pass identifiers, counts, timings, outcomes and error types. Never
feature values, vectors, object ids, request bodies, tokens or exception
messages that could carry them. Keys that look like secrets are redacted as
in the adaptation-review worker.
"""
from __future__ import annotations

from datetime import datetime, timezone
import json
import re
import sys
import threading

_SECRET = re.compile(r"password|secret|authorization|token$|database_url|dsn$|private_key", re.I)


class EventLog:
    def __init__(self, stream=None, **context):
        self.stream = stream or sys.stderr
        self.context = context
        self._lock = threading.Lock()

    def bind(self, **context) -> "EventLog":
        child = EventLog(self.stream, **{**self.context, **context})
        child._lock = self._lock
        return child

    def emit(self, event: str, **fields) -> None:
        safe = {k: "[REDACTED]" if _SECRET.search(k) else v for k, v in {**self.context, **fields}.items()}
        record = {"timestamp": datetime.now(timezone.utc).isoformat(), "service": "anomaly-trainer", "event": event, **safe}
        line = json.dumps(record, ensure_ascii=False, default=str) + "\n"
        with self._lock:
            self.stream.write(line)
            self.stream.flush()
