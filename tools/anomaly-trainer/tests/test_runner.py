"""Protocol decisions of a job, with a fake API and a fake vector store.

The real-API behaviour of the same paths is in test_e2e.py; these cover
responses the real engine does not produce on demand (identical-bytes
replay, 413, transport failure, a conflicting id) and every protocol code.
"""
import io
import json
from pathlib import Path
import uuid

import numpy as np
import pytest

from anomaly_trainer import runner, store
from anomaly_trainer.api import ApiError, LeaseLost, RequestFinished, Response, TransportError
from anomaly_trainer.logging import EventLog

CLAIM = json.loads((Path(__file__).resolve().parents[3] /
                    "backend/decision-engine-service/internal/httpapi/handlers/testdata/training_claim_response.json").read_text())
TENANT = "3f1b9a52-6c4d-4e8f-9a0b-1c2d3e4f5a6b"


REQUEST = CLAIM["training_request"]["id"]
TOKEN = CLAIM["training_request"]["lease_token"]


class FakeClient:
    def __init__(self, submit=None, submissions=None, complete=None):
        self.calls = []
        self._submit = submit or (lambda: Response(201, {"created": True, "accepted": True, "model": {"status": "shadow"}}))
        self.submissions = submissions or {}
        self._complete = complete

    def heartbeat(self, *args):
        self.calls.append(("heartbeat",))
        return {}

    def submit(self, tenant, submission, version, request, lease_token, raw, checksum):
        self.calls.append(("submit", submission, lease_token))
        return self._submit()

    def get_submission(self, tenant, submission):
        self.calls.append(("get_submission", submission))
        return self.submissions.get(submission)

    def complete(self, tenant, request_id, payload):
        self.calls.append(("complete", payload))
        if self._complete:
            self._complete(payload)
        return {}


@pytest.fixture
def fake_store(monkeypatch):
    class Conn:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

    rows = {"n": 1500, "excluded": 30}

    def read_vectors(conn, tenant, version, start, end, batch_rows, on_batch, should_stop=None):
        rng = np.random.default_rng(0)
        n = rows["n"]
        values = np.column_stack([rng.lognormal(3, 1, n), rng.integers(0, 24, n).astype(float), rng.integers(0, 3, n).astype(float)])
        on_batch([uuid.UUID(int=i + 1) for i in range(n)], values, np.zeros(n, bool))
        return store.ReadStats(rows_seen=n + rows["excluded"], rows_excluded=rows["excluded"], rows_usable=n, batches=1)

    monkeypatch.setattr(store, "connect", lambda *a, **k: Conn())
    monkeypatch.setattr(store, "verify_version", lambda *a, **k: None)
    monkeypatch.setattr(store, "read_vectors", read_vectors)
    return rows


def job(client, attempt=1, **kwargs):
    claim = json.loads(json.dumps(CLAIM))
    claim["training_request"]["parameters"]["algorithm"]["n_estimators"] = 20
    claim["training_request"]["attempts"] = attempt
    return runner.Job(client, "postgresql://unused", TENANT, claim, runner.JobSettings(), EventLog(io.StringIO()), **kwargs)


def completions(client):
    return [c[1] for c in client.calls if c[0] == "complete"]


def test_submission_id_is_deterministic_per_tenant_request_and_attempt():
    a = runner.submission_id(TENANT, REQUEST, 1)
    assert a == runner.submission_id(TENANT, REQUEST, 1)  # a retry within the attempt replays
    assert a != runner.submission_id(TENANT, REQUEST, 2)  # a new attempt can submit afresh
    assert a != runner.submission_id(str(uuid.uuid4()), REQUEST, 1)
    assert a != runner.submission_id(TENANT, str(uuid.uuid4()), 1)
    assert uuid.UUID(a).version == 5
    with pytest.raises(ValueError):
        runner.submission_id(TENANT, REQUEST, 0)


def test_success_and_identical_replay(fake_store):
    for status in (201, 200):  # 200: a transport retry of this attempt's PUT landed twice
        client = FakeClient(lambda: Response(status, {"created": status == 201, "accepted": True, "model": {}}))
        result = job(client).run()
        assert result.outcome == "succeeded"
        [payload] = completions(client)
        assert payload["outcome"] == "succeeded" and payload["rows_used"] == 1500 and payload["rows_excluded"] == 30
        assert payload["submission_id"] == runner.submission_id(TENANT, REQUEST, 1)
        [submit] = [c for c in client.calls if c[0] == "submit"]
        assert submit[2] == TOKEN  # the submission carries the lease token
        assert not [c for c in client.calls if c[0] == "get_submission"]  # attempt 1 has nothing to recover


def test_parity_rejection_completes_failed(fake_store):
    client = FakeClient(lambda: Response(201, {"created": True, "accepted": False, "model": {"status": "rejected"}}))
    result = job(client).run()
    assert result.outcome == "failed" and completions(client)[0]["reason_code"] == "artifact_parity_rejected"


@pytest.mark.parametrize("status,code,reason", [(413, "artifact_too_large", "artifact_too_large"),
                                                (400, "invalid_request", "artifact_rejected"),
                                                (422, "checksum_mismatch", "checksum_mismatch")])
def test_submission_errors_complete_failed(fake_store, status, code, reason):
    def submit():
        raise ApiError(status, code, "x")
    client = FakeClient(submit)
    assert job(client).run().outcome == "failed"
    assert completions(client)[0]["reason_code"] == reason


def test_transport_failure_and_auth_errors_abandon(fake_store):
    def unreachable():
        raise TransportError("ConnectionRefusedError")

    def forbidden():
        raise ApiError(403, "authorization_denied", "tenant mismatch")
    for submit, reason in ((unreachable, "engine_unreachable"), (forbidden, "submission_error")):
        client = FakeClient(submit)
        result = job(client).run()
        assert result.outcome == "abandoned" and result.reason == reason and completions(client) == []


def test_lease_lost_on_submit_abandons_without_completing(fake_store):
    def submit():
        raise LeaseLost(409, "lease_lost", "reclaimed")
    client = FakeClient(submit)
    result = job(client).run()
    assert result.outcome == "abandoned" and result.reason == "lease_lost" and completions(client) == []


def test_request_finished_on_submit_abandons(fake_store):
    def submit():
        raise RequestFinished(409, "training_request_finished", "done")
    client = FakeClient(submit)
    result = job(client).run()
    assert result.outcome == "abandoned" and result.reason == "request_finished" and completions(client) == []


def has_model(sub_id, request=REQUEST, accepted=True):
    return ApiError(409, "training_request_has_model", "has a model", {"submission_id": sub_id, "accepted": accepted,
                                                                       "training_request_id": request,
                                                                       "status": "shadow"})


def test_request_has_model_on_submit_completes_with_it(fake_store):
    earlier = runner.submission_id(TENANT, REQUEST, 1)

    def submit():
        raise has_model(earlier)
    client = FakeClient(submit)
    result = job(client, attempt=2).run()
    assert result.outcome == "succeeded"
    [payload] = completions(client)
    assert payload["outcome"] == "succeeded" and payload["submission_id"] == earlier


def test_submission_conflict_completes_failed(fake_store):
    def submit():
        raise ApiError(409, "submission_conflict", "other bytes", {"submission_id": "x", "accepted": False})
    client = FakeClient(submit)
    assert job(client).run().outcome == "failed"
    assert completions(client)[0]["reason_code"] == "submission_conflict"


def test_recovery_completes_with_an_earlier_accepted_submission(fake_store):
    earlier = runner.submission_id(TENANT, REQUEST, 1)
    client = FakeClient(submissions={earlier: {"submission_id": earlier, "accepted": True, "status": "shadow",
                                               "training_request_id": REQUEST}})
    result = job(client, attempt=2).run()
    assert result.outcome == "succeeded"
    assert not [c for c in client.calls if c[0] == "submit"]  # no retraining
    [payload] = completions(client)
    assert payload["submission_id"] == earlier


def test_recovery_ignores_an_earlier_rejected_submission(fake_store):
    first, second = runner.submission_id(TENANT, REQUEST, 1), runner.submission_id(TENANT, REQUEST, 2)
    client = FakeClient(submissions={first: {"submission_id": first, "accepted": False, "status": "rejected",
                                             "training_request_id": REQUEST}})
    result = job(client, attempt=3).run()
    assert result.outcome == "succeeded"
    assert [c[1] for c in client.calls if c[0] == "get_submission"] == [first, second]
    [submit] = [c for c in client.calls if c[0] == "submit"]
    assert submit[1] == runner.submission_id(TENANT, REQUEST, 3)
    assert completions(client)[0]["submission_id"] == submit[1]


def test_recovery_never_adopts_another_requests_submission(fake_store):
    earlier = runner.submission_id(TENANT, REQUEST, 1)
    client = FakeClient(submissions={earlier: {"submission_id": earlier, "accepted": True,
                                               "training_request_id": str(uuid.uuid4())}})
    result = job(client, attempt=2).run()
    assert result.outcome == "succeeded"
    assert completions(client)[0]["submission_id"] == runner.submission_id(TENANT, REQUEST, 2)


def test_skip_refused_for_a_request_with_a_model_completes_succeeded(fake_store):
    fake_store["n"] = 900  # below min_rows: the job completes skipped first
    earlier = runner.submission_id(TENANT, REQUEST, 1)

    def complete(payload):
        if payload["outcome"] == "skipped":
            raise has_model(earlier)
    client = FakeClient(complete=complete)
    result = job(client).run()
    assert result.outcome == "succeeded" and result.submission_id == earlier
    assert [p["outcome"] for p in completions(client)] == ["skipped", "succeeded"]


def test_lease_lost_on_complete_abandons(fake_store):
    client = FakeClient()
    original = client.complete

    def complete(tenant, request_id, payload):
        original(tenant, request_id, payload)
        raise LeaseLost(409, "lease_lost", "reclaimed")
    client.complete = complete
    result = job(client).run()
    assert result.outcome == "abandoned" and result.reason == "lease_lost"


def test_shutdown_before_submit_does_not_submit(fake_store):
    import threading
    stop = threading.Event()
    client = FakeClient()
    result = job(client, stop=stop, fault=lambda stage: stop.set() if stage == "before_submit" else None).run()
    assert result.outcome == "abandoned" and result.reason == "shutdown"
    assert not [c for c in client.calls if c[0] in ("submit", "complete")]


def test_invalid_parameters_fail_without_reading(fake_store):
    claim = json.loads(json.dumps(CLAIM))
    claim["training_request"]["parameters"]["algorithm"]["family"] = "boosted_trees"
    client = FakeClient()
    result = runner.Job(client, "unused", TENANT, claim, runner.JobSettings(), EventLog(io.StringIO())).run()
    assert result.outcome == "failed" and completions(client)[0]["reason_code"] == "invalid_parameters"


def test_unexpected_error_completes_failed_without_leaking_values(fake_store, monkeypatch):
    def boom(*a, **k):
        raise RuntimeError("value 123.45 leaked?")
    monkeypatch.setattr(runner, "build_artifact", boom)
    client = FakeClient()
    log = io.StringIO()
    claim = json.loads(json.dumps(CLAIM))
    result = runner.Job(client, "unused", TENANT, claim, runner.JobSettings(), EventLog(log)).run()
    assert result.outcome == "failed"
    payload = completions(client)[0]
    assert payload["reason_code"] == "trainer_error" and payload["detail"] == "RuntimeError"
    assert "123.45" not in log.getvalue()


def test_below_minimum_skips(fake_store):
    fake_store["n"] = 900
    client = FakeClient()
    result = job(client).run()
    assert result.outcome == "skipped"
    payload = completions(client)[0]
    assert payload["reason_code"] == "below_minimum_rows" and payload["rows_used"] == 0 and payload["rows_excluded"] == 30
