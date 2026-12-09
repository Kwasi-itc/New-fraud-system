"""Ingestion batch client: POST /v1/tenants/{tenantId}/ingest/{objectType}/batch.

Contract (backend/ingestion-service/internal/httpapi/openapi.yaml and the
batch handler): body is a JSON array of 1-500 records; 200 returns
`{"results": [IngestResult]}` in request order; 422 returns
`ValidationFailureEnvelope` and writes nothing (the batch is all-or-nothing);
409 is `idempotency_key_reused` or `tenant_not_writable`; 429
`write_path_overloaded` when the write-concurrency limit is reached; 502/504 on
dependency failure or timeout. Auth is a bearer token with capability
`ingest:write`.

Retries: 408, 429, 500, 502, 503, 504 and transport errors, with exponential
backoff and jitter, honouring Retry-After (seconds or HTTP date). Every attempt
of one batch carries the same Idempotency-Key, so a retry after a lost response
is replayed by ingestion rather than written twice.
"""
from __future__ import annotations

from dataclasses import dataclass, field
from email.utils import parsedate_to_datetime
from datetime import datetime, timezone
import json
import random
import threading
import time
from typing import Any, Callable
import urllib.error
import urllib.parse
import urllib.request

from .auth import TokenSource

MAX_BATCH_SIZE = 500
RETRYABLE_STATUS = frozenset({408, 429, 500, 502, 503, 504})
USER_AGENT = "incident-log-loader/1.0"


class FatalIngestError(RuntimeError):
    """A response that retrying cannot fix; the run stops at its last checkpoint."""

    def __init__(self, message: str, status: int | None = None, code: str | None = None) -> None:
        super().__init__(message)
        self.status = status
        self.code = code


class RetriesExhausted(RuntimeError):
    pass


@dataclass
class BatchOutcome:
    status: int
    results: list[dict[str, Any]] = field(default_factory=list)
    validation_errors: list[dict[str, Any]] = field(default_factory=list)


@dataclass
class RetryPolicy:
    max_attempts: int = 8
    base_delay: float = 0.5
    max_delay: float = 30.0
    max_retry_after: float = 300.0

    def delay(self, attempt: int, retry_after: float | None, rng: random.Random) -> float:
        if retry_after is not None:
            return min(max(retry_after, 0.0), self.max_retry_after)
        ceiling = min(self.max_delay, self.base_delay * (2 ** (attempt - 1)))
        return rng.uniform(ceiling / 2, ceiling)


class TokenBucket:
    """Allows `rate` units per second with bursts up to `capacity`; acquire() blocks."""

    def __init__(self, rate: float, capacity: float | None = None, clock: Callable[[], float] = time.monotonic,
                 sleep: Callable[[float], None] = time.sleep) -> None:
        if rate <= 0:
            raise ValueError("rate must be positive")
        self.rate = rate
        self.capacity = capacity if capacity is not None else max(rate, 1.0)
        self._tokens = self.capacity
        self._clock = clock
        self._sleep = sleep
        self._last = clock()
        self._lock = threading.Lock()

    def acquire(self, amount: float = 1.0) -> float:
        """Take `amount` units (more than capacity is allowed and waits proportionally); returns time waited."""
        waited = 0.0
        with self._lock:
            now = self._clock()
            self._tokens = min(self.capacity, self._tokens + (now - self._last) * self.rate)
            self._last = now
            self._tokens -= amount
            if self._tokens < 0:
                waited = -self._tokens / self.rate
                self._sleep(waited)
                self._last = self._clock()
                self._tokens = 0.0
        return waited


def parse_retry_after(value: str | None, now: Callable[[], datetime] = lambda: datetime.now(timezone.utc)) -> float | None:
    if value is None:
        return None
    value = value.strip()
    if not value:
        return None
    if value.isdigit():
        return float(value)
    try:
        moment = parsedate_to_datetime(value)
    except (TypeError, ValueError):
        return None
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    return max(0.0, (moment - now()).total_seconds())


class IngestionClient:
    def __init__(self, base_url: str, tenant_id: str, object_type: str, tokens: TokenSource,
                 retry: RetryPolicy | None = None, timeout: float = 60.0,
                 request_limiter: TokenBucket | None = None, row_limiter: TokenBucket | None = None,
                 sleep: Callable[[float], None] = time.sleep, rng: random.Random | None = None,
                 opener=urllib.request.urlopen, on_retry: Callable[[str, float], None] | None = None) -> None:
        parsed = urllib.parse.urlsplit(base_url)
        if parsed.scheme not in ("http", "https") or not parsed.netloc or parsed.query or parsed.fragment:
            raise ValueError("--ingestion-url must be an http(s) base URL without query, e.g. "
                             "https://gateway.example/services/ingestion or http://127.0.0.1:8082")
        self.url = (f"{base_url.rstrip('/')}/v1/tenants/{urllib.parse.quote(tenant_id, safe='')}"
                    f"/ingest/{urllib.parse.quote(object_type, safe='')}/batch")
        self.tokens = tokens
        self.retry = retry or RetryPolicy()
        self.timeout = timeout
        self.request_limiter = request_limiter
        self.row_limiter = row_limiter
        self._sleep = sleep
        self._rng = rng or random.Random()
        self._opener = opener
        self._on_retry = on_retry

    def post_batch(self, records: list[dict[str, Any]], idempotency_key: str) -> BatchOutcome:
        if not 1 <= len(records) <= MAX_BATCH_SIZE:
            raise ValueError(f"a batch holds 1-{MAX_BATCH_SIZE} records")
        body = json.dumps(records, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
        reauthenticated = False
        attempt = 0
        while True:
            attempt += 1
            if self.request_limiter is not None:
                self.request_limiter.acquire(1)
            if self.row_limiter is not None:
                self.row_limiter.acquire(len(records))
            token = self.tokens.token()  # AuthError propagates: the run cannot continue
            request = urllib.request.Request(self.url, data=body, method="POST", headers={
                "Authorization": f"Bearer {token}", "Content-Type": "application/json",
                "Accept": "application/json", "Idempotency-Key": idempotency_key, "User-Agent": USER_AGENT})
            status: int
            payload: bytes
            retry_after: float | None = None
            try:
                with self._opener(request, timeout=self.timeout) as response:
                    status, payload = response.status, response.read()
            except urllib.error.HTTPError as error:
                status = error.code
                try:
                    payload = error.read()
                except OSError:
                    payload = b""
                retry_after = parse_retry_after(error.headers.get("Retry-After") if error.headers else None)
            except (urllib.error.URLError, TimeoutError, ConnectionError, OSError) as error:
                reason = f"transport_{type(getattr(error, 'reason', error)).__name__}"
                self._backoff_or_raise(attempt, reason, None)
                continue

            if status == 200:
                return BatchOutcome(status=200, results=self._results(payload, records))
            if status == 422:
                document = _json_or_none(payload)
                errors = document.get("validation_errors") if isinstance(document, dict) else None
                if not isinstance(errors, list):
                    raise FatalIngestError("422 without validation_errors (contract mismatch)", 422)
                return BatchOutcome(status=422, validation_errors=[e for e in errors if isinstance(e, dict)])
            if status == 401 and self.tokens.refreshable and not reauthenticated:
                reauthenticated = True
                self.tokens.invalidate()
                attempt -= 1
                continue
            if status in RETRYABLE_STATUS:
                self._backoff_or_raise(attempt, f"http_{status}", retry_after)
                continue
            code = _error_code(payload)
            raise FatalIngestError(f"ingestion answered HTTP {status}" + (f" ({code})" if code else ""), status, code)

    def _backoff_or_raise(self, attempt: int, reason: str, retry_after: float | None) -> None:
        if attempt >= self.retry.max_attempts:
            raise RetriesExhausted(f"batch failed after {attempt} attempts (last: {reason})")
        delay = self.retry.delay(attempt, retry_after, self._rng)
        if self._on_retry is not None:
            self._on_retry(reason, delay)
        self._sleep(delay)

    @staticmethod
    def _results(payload: bytes, records: list[dict[str, Any]]) -> list[dict[str, Any]]:
        document = _json_or_none(payload)
        results = document.get("results") if isinstance(document, dict) else None
        if not isinstance(results, list) or len(results) != len(records):
            raise FatalIngestError("200 response does not confirm every record (contract mismatch)", 200)
        return results


def _json_or_none(payload: bytes) -> Any:
    try:
        return json.loads(payload.decode("utf-8")) if payload else None
    except (UnicodeDecodeError, json.JSONDecodeError):
        return None


def _error_code(payload: bytes) -> str | None:
    document = _json_or_none(payload)
    if isinstance(document, dict) and isinstance(document.get("error"), dict):
        code = document["error"].get("code")
        return code if isinstance(code, str) else None
    return None
