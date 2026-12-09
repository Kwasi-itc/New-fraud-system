"""Client unit tests with a scripted opener: retries, Retry-After, auth refresh, fatal statuses, rate limits."""
from datetime import datetime, timedelta, timezone
from email.message import Message
from email.utils import format_datetime
import io
import json
import random
import urllib.error

import pytest

from conftest import TENANT
from incident_log_loader.auth import TokenSource
from incident_log_loader.client import (
    FatalIngestError, IngestionClient, RetriesExhausted, RetryPolicy, TokenBucket, parse_retry_after)


class Tokens(TokenSource):
    def __init__(self):
        self.issued = 0

    def token(self):
        return f"t{self.issued}"

    def invalidate(self):
        self.issued += 1

    @property
    def refreshable(self):
        return True


class Response:
    def __init__(self, status, body):
        self.status, self._body = status, json.dumps(body).encode()

    def read(self):
        return self._body

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


def http_error(status, body=None, headers=None):
    message = Message()
    for name, value in (headers or {}).items():
        message[name] = value
    return urllib.error.HTTPError("http://x", status, "err", message, io.BytesIO(json.dumps(body or {}).encode()))


class Opener:
    def __init__(self, script):
        self.script = list(script)
        self.requests = []

    def __call__(self, request, timeout):
        self.requests.append(request)
        item = self.script.pop(0)
        if isinstance(item, BaseException):
            raise item
        return item


def ok(records):
    return Response(200, {"results": [{"object_id": r["object_id"], "action": "created", "revision_id": "r"}
                                      for r in records]})


RECORDS = [{"object_id": "a"}, {"object_id": "b"}]


def make(script, max_attempts=5, tokens=None):
    sleeps = []
    retries = []
    opener = Opener(script)
    client = IngestionClient("http://ingestion.test/services/ingestion/", TENANT, "api_requests", tokens or Tokens(),
                             retry=RetryPolicy(max_attempts=max_attempts, base_delay=0.5, max_delay=4.0),
                             sleep=sleeps.append, rng=random.Random(1), opener=opener,
                             on_retry=lambda reason, delay: retries.append(reason))
    return client, opener, sleeps, retries


def test_url_headers_and_success():
    client, opener, sleeps, _ = make([ok(RECORDS)])
    outcome = client.post_batch(RECORDS, "key-1")
    request = opener.requests[0]
    assert request.full_url == f"http://ingestion.test/services/ingestion/v1/tenants/{TENANT}/ingest/api_requests/batch"
    assert request.get_header("Authorization") == "Bearer t0" and request.get_header("Idempotency-key") == "key-1"
    assert json.loads(request.data) == RECORDS and outcome.status == 200 and not sleeps


def test_retries_429_and_5xx_with_backoff_and_retry_after():
    client, opener, sleeps, retries = make([
        http_error(429, {"error": {"code": "write_path_overloaded", "message": "x"}}, {"Retry-After": "7"}),
        http_error(503), http_error(502), urllib.error.URLError(ConnectionRefusedError()), ok(RECORDS)])
    assert client.post_batch(RECORDS, "k").status == 200
    assert sleeps[0] == 7.0
    # Exponential with equal jitter: attempt n waits within [c/2, c], c = min(4, 0.5 * 2^(n-1)).
    assert 0.5 <= sleeps[1] <= 1.0 and 1.0 <= sleeps[2] <= 2.0 and 2.0 <= sleeps[3] <= 4.0
    assert retries == ["http_429", "http_503", "http_502", "transport_ConnectionRefusedError"]
    assert {r.get_header("Idempotency-key") for r in opener.requests} == {"k"}


def test_retries_exhausted():
    client, _, sleeps, _ = make([http_error(500)] * 3, max_attempts=3)
    with pytest.raises(RetriesExhausted, match="3 attempts"):
        client.post_batch(RECORDS, "k")
    assert len(sleeps) == 2


def test_401_refreshes_the_token_once():
    tokens = Tokens()
    client, opener, _, _ = make([http_error(401), ok(RECORDS)], tokens=tokens)
    assert client.post_batch(RECORDS, "k").status == 200
    assert [r.get_header("Authorization") for r in opener.requests] == ["Bearer t0", "Bearer t1"]
    client, _, _, _ = make([http_error(401), http_error(401)])
    with pytest.raises(FatalIngestError) as caught:
        client.post_batch(RECORDS, "k")
    assert caught.value.status == 401


@pytest.mark.parametrize("status,code", [(409, "tenant_not_writable"), (409, "idempotency_key_reused"),
                                         (400, "bad_request"), (403, "forbidden"), (404, "not_found")])
def test_fatal_statuses(status, code):
    client, _, sleeps, _ = make([http_error(status, {"error": {"code": code, "message": "m"}})])
    with pytest.raises(FatalIngestError) as caught:
        client.post_batch(RECORDS, "k")
    assert caught.value.code == code and not sleeps


def test_422_returns_validation_errors_and_bad_contracts_are_fatal():
    errors = [{"object_id": "a", "field": "n", "code": "invalid_value", "message": "m"}]
    client, _, _, _ = make([http_error(422, {"error": {"code": "validation_failed", "message": "m"},
                                             "validation_errors": errors})])
    assert client.post_batch(RECORDS, "k").validation_errors == errors
    client, _, _, _ = make([http_error(422, {"error": {"code": "x", "message": "m"}})])
    with pytest.raises(FatalIngestError):
        client.post_batch(RECORDS, "k")
    client, _, _, _ = make([Response(200, {"results": []})])
    with pytest.raises(FatalIngestError, match="contract"):
        client.post_batch(RECORDS, "k")


def test_batch_size_and_url_validation():
    client, _, _, _ = make([])
    with pytest.raises(ValueError):
        client.post_batch([], "k")
    with pytest.raises(ValueError):
        client.post_batch([{"object_id": str(i)} for i in range(501)], "k")
    with pytest.raises(ValueError):
        IngestionClient("ftp://x", TENANT, "t", Tokens())


def test_parse_retry_after():
    now = datetime(2026, 12, 1, tzinfo=timezone.utc)
    assert parse_retry_after("12") == 12.0
    assert parse_retry_after(format_datetime(now + timedelta(seconds=30), usegmt=True), now=lambda: now) == 30.0
    assert parse_retry_after("garbage") is None and parse_retry_after(None) is None


def test_token_bucket_paces_requests_and_rows():
    clock = [0.0]
    waits = []

    def sleep(seconds):
        waits.append(seconds)
        clock[0] += seconds
    bucket = TokenBucket(rate=10, capacity=10, clock=lambda: clock[0], sleep=sleep)
    for _ in range(10):
        bucket.acquire()
    assert waits == []
    bucket.acquire(5)
    assert waits == [pytest.approx(0.5)]
    clock[0] += 1.0
    bucket.acquire(10)
    assert len(waits) == 1
    rows = TokenBucket(rate=100, capacity=500, clock=lambda: clock[0], sleep=sleep)
    rows.acquire(500)
    rows.acquire(500)
    assert waits[-1] == pytest.approx(5.0)
