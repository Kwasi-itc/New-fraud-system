"""The load loop: read -> map -> filter -> batch -> send -> checkpoint.

One sender, input order, bounded memory (one batch of records plus the reader's
current record). Counters are kept so that the checkpoint written after a batch
describes exactly the records before its position; see checkpoint.py.
"""
from __future__ import annotations

from collections import Counter
from dataclasses import dataclass, field
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import sys
import time
from typing import Any, Callable, TextIO

from . import checkpoint as cp
from .client import FatalIngestError, IngestionClient, MAX_BATCH_SIZE, RetriesExhausted
from .mapping import Mapping, RowRejected, TransformedRow, format_rfc3339_utc
from .readers import read_records

SAMPLE_LIMIT = 25
# Validation errors that concern the request, not a record: isolating rows cannot help.
REQUEST_LEVEL_CODES = frozenset({"unknown_object_type", "batch_too_large", "empty_batch"})


@dataclass
class LoaderOptions:
    inputs: list[Path]
    tenant_id: str
    batch_size: int = MAX_BATCH_SIZE
    period_from: datetime | None = None
    period_to: datetime | None = None
    dry_run: bool = False
    checkpoint_path: Path | None = None
    restart: bool = False
    ingestion_url: str = ""
    key_fingerprint: str | None = None
    show_records: int = 0
    progress_every: int = 20


@dataclass
class Report:
    mode: str
    object_type: str
    status: str = "running"
    rows_read: int = 0
    rows_valid: int = 0
    rows_sent: int = 0
    created: int = 0
    updated: int = 0
    replayed: int = 0
    skipped_outside_period: int = 0
    duplicate_object_ids: int = 0
    batches_sent: int = 0
    rejected_local: Counter = field(default_factory=Counter)
    rejected_server: Counter = field(default_factory=Counter)
    retries: Counter = field(default_factory=Counter)
    event_time_min: str | None = None
    event_time_max: str | None = None
    samples: list[dict[str, Any]] = field(default_factory=list)
    resumed_from: dict[str, Any] | None = None
    error: str | None = None
    elapsed_seconds: float = 0.0

    @property
    def rows_rejected(self) -> int:
        return sum(self.rejected_local.values()) + sum(self.rejected_server.values())

    def counters(self) -> dict[str, Any]:
        """The cumulative part stored in checkpoints (restored on resume)."""
        return {
            "rows_read": self.rows_read, "rows_valid": self.rows_valid, "rows_sent": self.rows_sent,
            "created": self.created, "updated": self.updated, "replayed": self.replayed,
            "skipped_outside_period": self.skipped_outside_period,
            "duplicate_object_ids": self.duplicate_object_ids, "batches_sent": self.batches_sent,
            "rejected_local": dict(self.rejected_local), "rejected_server": dict(self.rejected_server),
            "retries": dict(self.retries), "event_time_min": self.event_time_min,
            "event_time_max": self.event_time_max, "samples": list(self.samples),
        }

    def restore(self, counters: dict[str, Any]) -> None:
        for name in ("rows_read", "rows_valid", "rows_sent", "created", "updated", "replayed",
                     "skipped_outside_period", "duplicate_object_ids", "batches_sent"):
            setattr(self, name, int(counters.get(name, 0)))
        for name in ("rejected_local", "rejected_server", "retries"):
            setattr(self, name, Counter(counters.get(name) or {}))
        self.event_time_min = counters.get("event_time_min")
        self.event_time_max = counters.get("event_time_max")
        self.samples = list(counters.get("samples") or [])

    def to_json(self) -> dict[str, Any]:
        document = {"mode": self.mode, "object_type": self.object_type, "status": self.status,
                    "rows_rejected": self.rows_rejected, **self.counters(),
                    "resumed_from": self.resumed_from, "error": self.error,
                    "elapsed_seconds": round(self.elapsed_seconds, 3)}
        return document

    def note_event_time(self, moment: datetime | None) -> None:
        if moment is None:
            return
        text = format_rfc3339_utc(moment)
        if self.event_time_min is None or moment < _parse(self.event_time_min):
            self.event_time_min = text
        if self.event_time_max is None or moment > _parse(self.event_time_max):
            self.event_time_max = text

    def sample(self, file_name: str, record: int, reason: str) -> None:
        if len(self.samples) < SAMPLE_LIMIT:
            self.samples.append({"file": file_name, "record": record, "reason": reason})


def _parse(text: str) -> datetime:
    from .mapping import parse_rfc3339_utc
    return parse_rfc3339_utc(text)


def idempotency_key(tenant_id: str, object_type: str, records: list[dict[str, Any]]) -> str:
    body = json.dumps(records, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    digest = hashlib.sha256(f"{tenant_id}\x00{object_type}\x00{body}".encode("utf-8")).hexdigest()
    return f"incident-log-loader:{digest[:48]}"


@dataclass
class _Pending:
    row: TransformedRow
    file_name: str
    record: int


class Loader:
    def __init__(self, mapping: Mapping, options: LoaderOptions, client: IngestionClient | None,
                 log: TextIO | None = None, out: TextIO | None = None,
                 clock: Callable[[], float] = time.monotonic) -> None:
        if not options.dry_run and client is None:
            raise ValueError("a client is required unless dry_run")
        if not 1 <= options.batch_size <= MAX_BATCH_SIZE:
            raise ValueError(f"--batch-size must be 1-{MAX_BATCH_SIZE}")
        if (options.period_from or options.period_to) and mapping.event_time_field is None:
            raise ValueError("--from/--to need event_time_field in the mapping")
        if options.period_from and options.period_to and options.period_from >= options.period_to:
            raise ValueError("--from must be before --to")
        self.mapping = mapping
        self.options = options
        self.client = client
        self.log = log if log is not None else sys.stderr
        self.out = out if out is not None else sys.stdout
        self.clock = clock
        self.report = Report(mode="dry_run" if options.dry_run else "load", object_type=mapping.object_type)
        self._batch: list[_Pending] = []
        self._batch_ids: set[str] = set()
        self._checkpoint: cp.Checkpoint | None = None
        self._shown = 0
        self._flushes = 0

    # --- identity -------------------------------------------------------------------------------

    def identity(self) -> dict[str, Any]:
        o = self.options
        return {
            "mapping_sha256": self.mapping.sha256, "object_type": self.mapping.object_type,
            "tenant_id": o.tenant_id, "ingestion_url": o.ingestion_url.rstrip("/"),
            "inputs": [cp.file_identity(path) for path in o.inputs],
            "period_from": format_rfc3339_utc(o.period_from) if o.period_from else None,
            "period_to": format_rfc3339_utc(o.period_to) if o.period_to else None,
            "pseudonym_key_fingerprint": o.key_fingerprint,
        }

    # --- main loop ------------------------------------------------------------------------------

    def run(self) -> Report:
        started = self.clock()
        start_file, skip_records = 0, 0
        if not self.options.dry_run and self.options.checkpoint_path is not None:
            identity = self.identity()
            existing = None if self.options.restart else cp.load(self.options.checkpoint_path, identity)
            if existing is not None:
                self.report.restore(existing.counters)
                self.report.resumed_from = {"file_index": existing.file_index, "records_done": existing.records_done}
                if existing.completed:
                    self.report.status = "already_completed"
                    self.report.elapsed_seconds = self.clock() - started
                    self._say("checkpoint says this run already completed; nothing to send "
                              "(pass --restart to send everything again)")
                    return self.report
                start_file, skip_records = existing.file_index, existing.records_done
                self._checkpoint = existing
            else:
                self._checkpoint = cp.Checkpoint(identity=identity)
        try:
            for index in range(start_file, len(self.options.inputs)):
                self._load_file(index, skip_records if index == start_file else 0)
            self.report.status = "completed"
            if self._checkpoint is not None:
                self._checkpoint.completed = True
                self._save_checkpoint(len(self.options.inputs), 0)
        except (FatalIngestError, RetriesExhausted) as error:
            self.report.status = "aborted"
            self.report.error = str(error)
            self._say(f"stopped: {error}; the checkpoint keeps the last acknowledged position")
        finally:
            self.report.elapsed_seconds = self.clock() - started
        return self.report

    def _load_file(self, index: int, skip: int) -> None:
        path = self.options.inputs[index]
        name = path.name
        last = 0
        for number, raw in read_records(path, self.mapping.input):
            last = number
            if number <= skip:
                continue
            outcome = self._evaluate(raw, name, number)
            if isinstance(outcome, TransformedRow):
                if outcome.object_id in self._batch_ids:
                    # A repeated object_id inside one request is rejected by ingestion; send the
                    # earlier rows first so the repeat becomes an upsert (last write wins), the
                    # same result as with any other batching.
                    self.report.duplicate_object_ids += 1
                    self._flush(index, number - 1)
                self.report.rows_read += 1
                self.report.rows_valid += 1
                self._batch.append(_Pending(outcome, name, number))
                self._batch_ids.add(outcome.object_id)
                if len(self._batch) >= self.options.batch_size:
                    self._flush(index, number)
            else:
                self.report.rows_read += 1
                kind, reason = outcome
                if kind == "skip":
                    self.report.skipped_outside_period += 1
                else:
                    self.report.rejected_local[reason] += 1
                    self.report.sample(name, number, reason)
        self._flush(index, max(last, skip))
        if self._checkpoint is not None:
            self._save_checkpoint(index + 1, 0)

    def _evaluate(self, raw: Any, name: str, number: int):
        if isinstance(raw, RowRejected):
            return ("reject", raw.code)
        try:
            row = self.mapping.transform(raw, source_position=f"{name}:{number}")
        except RowRejected as rejection:
            return ("reject", rejection.code)
        if self.mapping.event_time_field is not None and (self.options.period_from or self.options.period_to):
            if row.event_time is None:
                return ("reject", f"missing_event_time:{self.mapping.event_time_field}")
            if self.options.period_from and row.event_time < self.options.period_from:
                return ("skip", "outside_period")
            if self.options.period_to and row.event_time >= self.options.period_to:
                return ("skip", "outside_period")
        return row

    # --- sending --------------------------------------------------------------------------------

    def _flush(self, file_index: int, position: int) -> None:
        batch, self._batch, self._batch_ids = self._batch, [], set()
        if batch:
            if self.options.dry_run:
                for pending in batch:
                    self.report.note_event_time(pending.row.event_time)
                    self._show(pending.row.record)
            else:
                self._send(batch)
                self._flushes += 1
                if self._flushes % self.options.progress_every == 0:
                    self._say(f"progress: {self.report.rows_sent} sent, {self.report.rows_rejected} rejected, "
                              f"{self.report.rows_read} read")
        if self._checkpoint is not None and (batch or position > 0):
            self._save_checkpoint(file_index, position)

    def _send(self, batch: list[_Pending]) -> None:
        assert self.client is not None
        queue: list[list[_Pending]] = [batch]
        while queue:
            chunk = queue.pop(0)
            records = [pending.row.record for pending in chunk]
            key = idempotency_key(self.options.tenant_id, self.mapping.object_type, records)
            outcome = self.client.post_batch(records, key)
            if outcome.status == 200:
                self._acknowledge(chunk, outcome.results)
                continue
            # 422: nothing was written. Drop the rows ingestion names and resend the rest; when it
            # names none, bisect to isolate the bad rows.
            by_id: dict[str, str] = {}
            for error in outcome.validation_errors:
                code = str(error.get("code") or "validation_failed")
                if code in REQUEST_LEVEL_CODES:
                    raise FatalIngestError(f"ingestion rejected the request: {code} "
                                           f"(field {error.get('field')})", 422, code)
                object_id = error.get("object_id")
                if isinstance(object_id, str) and object_id and object_id not in by_id:
                    by_id[object_id] = f"{code}:{error.get('field') or '-'}"
            bad = [p for p in chunk if p.row.object_id in by_id]
            if bad:
                for pending in bad:
                    reason = by_id[pending.row.object_id]
                    self.report.rejected_server[reason] += 1
                    self.report.sample(pending.file_name, pending.record, f"server:{reason}")
                rest = [p for p in chunk if p.row.object_id not in by_id]
                if rest:
                    queue.insert(0, rest)
            elif len(chunk) == 1:
                first = outcome.validation_errors[0] if outcome.validation_errors else {}
                reason = f"{first.get('code') or 'validation_failed'}:{first.get('field') or '-'}"
                self.report.rejected_server[reason] += 1
                self.report.sample(chunk[0].file_name, chunk[0].record, f"server:{reason}")
            else:
                middle = len(chunk) // 2
                queue[0:0] = [chunk[:middle], chunk[middle:]]

    def _acknowledge(self, chunk: list[_Pending], results: list[dict[str, Any]]) -> None:
        sent_ids = [p.row.object_id for p in chunk]
        result_ids = [r.get("object_id") for r in results]
        if sorted(sent_ids) != sorted(str(i) for i in result_ids):
            raise FatalIngestError("200 response names different object_ids than were sent (contract mismatch)", 200)
        self.report.batches_sent += 1
        self.report.rows_sent += len(chunk)
        for result in results:
            # A replayed result repeats the stored action of the earlier write; this run wrote nothing.
            if result.get("replayed"):
                self.report.replayed += 1
            elif result.get("action") == "created":
                self.report.created += 1
            elif result.get("action") == "updated":
                self.report.updated += 1
        for pending in chunk:
            self.report.note_event_time(pending.row.event_time)

    # --- helpers --------------------------------------------------------------------------------

    def record_retry(self, reason: str, delay: float) -> None:
        self.report.retries[reason] += 1
        self._say(f"retrying batch in {delay:.1f}s ({reason})")

    def _save_checkpoint(self, file_index: int, records_done: int) -> None:
        assert self._checkpoint is not None and self.options.checkpoint_path is not None
        self._checkpoint.file_index = file_index
        self._checkpoint.records_done = records_done
        self._checkpoint.counters = self.report.counters()
        cp.save(self.options.checkpoint_path, self._checkpoint)

    def _show(self, record: dict[str, Any]) -> None:
        if self._shown < self.options.show_records:
            self._shown += 1
            self.out.write(json.dumps(record, sort_keys=True, ensure_ascii=False) + "\n")

    def _say(self, message: str) -> None:
        stamp = datetime.now(timezone.utc).strftime("%H:%M:%SZ")
        self.log.write(f"[{stamp}] {message}\n")
        self.log.flush()
