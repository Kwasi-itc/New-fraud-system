"""End to end: real PostgreSQL (every service's migrations), the real
decision-engine API binary, the trainer reading through a read-only role
with SELECT on exactly the three v1 views.

Requires ANOMALY_TRAINER_TEST_DATABASE_URL: an admin DSN of a disposable
PostgreSQL server (a database named anomaly_trainer_test_<random> is created
and dropped). The server binary is built from backend/decision-engine-service
unless DECISION_ENGINE_SERVER_BINARY names one. Fixture rows are inserted
into the disposable database directly, as the Go integration tests do.
"""
from __future__ import annotations

import dataclasses
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import hashlib
import io
import json
import threading
import time
import uuid

import pytest

from anomaly_trainer import artifact as artifacts
from anomaly_trainer import runner, store
from anomaly_trainer.api import ApiError, DecisionEngineClient, LeaseLost
from anomaly_trainer.auth import ServiceSigner
from anomaly_trainer.config import Environment, ServiceConfig
from anomaly_trainer.features import parse_version
from anomaly_trainer.logging import EventLog
from anomaly_trainer.runner import Job, JobSettings, submission_id
from anomaly_trainer.service import TrainerService, healthy

import e2e_support as support

pytestmark = pytest.mark.skipif(not support.admin_dsn(), reason="ANOMALY_TRAINER_TEST_DATABASE_URL not set")

CLAIM_FIXTURE = support.BACKEND / "decision-engine-service/internal/httpapi/handlers/testdata/training_claim_response.json"
FEATURES = json.loads(CLAIM_FIXTURE.read_text())["feature_set_version"]["features"]
INPUT_NAMES = ["amount", "amount__missing", "hour_of_day", "channel"]
TRAINER_KID = "test-anomaly-trainer"


class SimulatedCrash(BaseException):
    """Escapes the job like a process crash: nothing after it runs."""


@pytest.fixture(scope="module")
def stack():
    db = support.SharedDatabase(support.admin_dsn())
    work = support.tempdir()
    try:
        trainer_key = support.write_key(work / "anomaly-trainer.pem")
        binary = support.build_server(work / "decision-engine-server")
        api = support.DecisionEngineAPI(binary, db.dsn, work, trainer_key, TRAINER_KID)
        try:
            ro_dsn = db.create_read_only_role()
            env = Environment(database_url=ro_dsn, decision_engine_url=api.url, service_id="anomaly-trainer",
                              signing_key_file=str(work / "anomaly-trainer.pem"), signing_key_id=TRAINER_KID)
            signer = ServiceSigner.from_file(env.signing_key_file, TRAINER_KID, "anomaly-trainer")
            client = DecisionEngineClient(api.url, signer, timeout=10, retries=1, backoff=0.1)
            yield {"db": db, "api": api, "env": env, "client": client, "work": work, "signer": signer,
                   "binary": binary, "trainer_key": trainer_key}
        finally:
            api.stop()
    finally:
        db.drop()
        db.drop_roles()
        support.cleanup(work)


def admin(stack):
    import psycopg
    return psycopg.connect(stack["db"].dsn, autocommit=True)


def seed(stack, *, rows=1500, excluded=0, null_amount=0, min_rows=1000, max_rows=500_000, approximate=False,
         backfilled=0, alias=True, n_estimators=50, notify=False, outlier_excluded=True) -> dict:
    """A tenant with a serving feature set version, an alias training from it,
    logged vectors and one pending training request."""
    tenant, fs, version, alias_id, request = (str(uuid.uuid4()) for _ in range(5))
    now = datetime.now(timezone.utc)
    content_hash = "sha256:" + hashlib.sha256(json.dumps(FEATURES, sort_keys=True).encode()).hexdigest()
    parameters = {"window_days": 2, "min_rows": min_rows, "max_rows": max_rows, "lease_seconds": 900,
                  "algorithm": {"family": "isolation_forest", "n_estimators": n_estimators, "max_samples": 256,
                                "max_features": 1, "bootstrap": False, "random_seed": None,
                                "calibration_points": 101, "parity_vectors": 64}}
    import numpy as np
    rng = np.random.default_rng(int(uuid.UUID(tenant).int % 2**32))
    log_rows, exclusions = [], []
    excluded_ids = set()
    for i in range(rows):
        decision = str(uuid.uuid4())
        object_id = f"txn-{i}"
        at = now - timedelta(hours=20) + timedelta(seconds=i * (19 * 3600) / max(rows, 1))
        amount = float(rng.lognormal(3, 0.5))
        if i < excluded:
            # Excluded rows carry an impossible marker value: if any were
            # used, the model's training data would contain it.
            amount = 9.99e9 if outlier_excluded else amount
            exclusions.append((tenant, str(uuid.uuid4()), object_id, decision, now))
            excluded_ids.add(decision)
        values = [None if excluded <= i < excluded + null_amount else amount, float(rng.integers(0, 24)),
                  float(rng.integers(0, 3))]
        log_rows.append((tenant, version, at, decision, object_id, values, i >= rows - backfilled))
    with admin(stack) as conn:
        conn.execute("INSERT INTO core.tenants(id,name,schema_name,status,created_at,updated_at) "
                     "VALUES (%s,'Trainer E2E',%s,'active',now(),now())", (tenant, "t_" + tenant[:8]))
        conn.execute("INSERT INTO core.anomaly_feature_sets(tenant_id,id,name,object_type,latest_version,created_at,created_by) "
                     "VALUES (%s,%s,'payments','transactions',1,now(),'fixture')", (tenant, fs))
        conn.execute("INSERT INTO core.anomaly_feature_set_versions(tenant_id,id,feature_set_id,version,object_type,model_revision,"
                     "features,input_names,content_hash,status,status_changed_at,status_changed_by,created_at,created_by) "
                     "VALUES (%s,%s,%s,1,'transactions','rev-1',%s,%s,%s,'serving',now(),'fixture',now(),'fixture')",
                     (tenant, version, fs, json.dumps(FEATURES), INPUT_NAMES, content_hash))
        conn.execute("INSERT INTO core.anomaly_feature_set_bindings(tenant_id,feature_set_version_id,model_revision,source,"
                     "validated_at,validated_by) VALUES (%s,%s,'rev-1','authored',now(),'fixture')", (tenant, version))
        if alias:
            conn.execute("INSERT INTO core.anomaly_aliases(tenant_id,id,name,object_type,revision,created_at,created_by,"
                         "updated_at,feature_set_id) VALUES (%s,%s,'payments_anomaly','transactions',1,now(),'fixture',now(),%s)",
                         (tenant, alias_id, fs))
        with conn.cursor() as cur:
            cur.executemany("INSERT INTO core.anomaly_feature_log(tenant_id,feature_set_version_id,evaluated_at,decision_id,"
                            "object_type,object_id,model_revision,feature_values,backfilled) "
                            "VALUES (%s,%s,%s,%s,'transactions',%s,'rev-1',%s,%s)", log_rows)
            cur.executemany("INSERT INTO core.training_exclusions(tenant_id,id,scope,object_type,object_id,source,source_ref,"
                            "reason_code,decision_id,excluded_at) VALUES (%s,%s,'record','transactions',%s,'decision_outcome',%s,"
                            "'declined',%s,%s)", [(t, i, o, d, d, at) for t, i, o, d, at in exclusions])
        conn.execute("INSERT INTO core.anomaly_training_requests(tenant_id,id,feature_set_version_id,status,window_start,"
                     "window_end,requested_at,alias_id,parameters,first_model,approximate,max_attempts) "
                     "VALUES (%s,%s,%s,'pending',%s,%s,%s,%s,%s,true,%s,3)",
                     (tenant, request, version, now - timedelta(days=2), now, now, alias_id if alias else None,
                      json.dumps(parameters), approximate))
        if notify:
            conn.execute("SELECT pg_notify('anomaly_training_requests', %s)", (tenant,))
    return {"tenant": tenant, "version": version, "alias": alias_id, "request": request, "excluded": excluded_ids,
            "rows": rows, "content_hash": content_hash}


def request_row(stack, s):
    with admin(stack) as conn:
        conn.row_factory = __import__("psycopg").rows.dict_row
        return conn.execute("SELECT * FROM core.anomaly_training_requests WHERE tenant_id=%s AND id=%s",
                            (s["tenant"], s["request"])).fetchone()


def models(stack, s):
    with admin(stack) as conn:
        conn.row_factory = __import__("psycopg").rows.dict_row
        return conn.execute("SELECT id, status, shadow_alias_id, submission_id, training_request_id, submitted_by, "
                            "approximate, artifact, parity_result FROM core.anomaly_models WHERE tenant_id=%s "
                            "ORDER BY submitted_at", (s["tenant"],)).fetchall()


def run_service(stack, **settings):
    log_stream = io.StringIO()
    config = ServiceConfig(state_directory=str(stack["work"] / ("state-" + uuid.uuid4().hex)), poll_seconds=1, **settings)
    service = TrainerService(stack["env"], config, stack["client"], EventLog(log_stream))
    service.run(once=True)
    return service, log_stream.getvalue()


def test_trains_submits_shadow_and_completes(stack):
    s = seed(stack, rows=1500, excluded=200, null_amount=40)
    service, logs = run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "completed", logs
    assert row["rows_used"] == 1300 and row["rows_excluded"] == 200
    [model] = models(stack, s)
    assert row["result_model_id"] == model["id"]
    assert model["status"] == "shadow" and str(model["shadow_alias_id"]) == s["alias"]
    assert str(model["training_request_id"]) == s["request"] and model["submitted_by"] == "anomaly-trainer"
    assert str(model["submission_id"]) == submission_id(s["tenant"], s["request"], 1)
    assert model["parity_result"]["passed"] is True  # the Go engine reproduced every parity vector
    artifact = json.loads(bytes(model["artifact"]))
    training = artifact["training"]
    assert training["rows_used"] == 1300 and training["rows_excluded"] == 200 and training["approximate"] is False
    assert training["training_request_id"] == s["request"]
    assert artifact["feature_set"]["inputs"][0] == {"name": "amount", "impute": 0.0, "allow_missing": True}
    # The excluded rows' marker amount (9.99e9) never reached training: every
    # split threshold on amount lies inside the usable rows' range.
    amount_thresholds = [t["threshold"][i] for t in artifact["trees"] for i, f in enumerate(t["feature"]) if f == 0]
    assert amount_thresholds and max(amount_thresholds) < 1e6
    # No feature values in the logs.
    assert "9990000000" not in logs and "9.99e" not in logs
    assert healthy(service.config) is False  # stopped after --once
    status = json.loads((service.status_path).read_text())
    assert status["status"] == "stopped"


def test_excluded_rows_are_never_offered(stack):
    s = seed(stack, rows=300, excluded=60)
    version = parse_version({"id": s["version"], "content_hash": s["content_hash"], "features": FEATURES,
                             "input_names": INPUT_NAMES})
    seen: list = []
    with store.connect(stack["env"].database_url, sql_timeout_seconds=30) as conn:
        store.verify_version(conn, s["tenant"], version)
        stats = store.read_vectors(conn, s["tenant"], version, datetime.now(timezone.utc) - timedelta(days=2),
                                   datetime.now(timezone.utc), 100, lambda ids, values, bf: seen.extend(map(str, ids)))
    assert stats.rows_seen == 300 and stats.rows_excluded == 60 and stats.rows_usable == 240 and stats.batches == 3
    assert len(seen) == 240 and not (set(seen) & s["excluded"])


def test_below_minimum_after_exclusions_is_skipped(stack):
    s = seed(stack, rows=1100, excluded=200, min_rows=1000)
    _, logs = run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "skipped" and row["outcome_code"] == "below_minimum_rows", logs
    assert row["rows_excluded"] == 200 and row["rows_used"] == 0
    assert "900 usable rows" in row["outcome_detail"]
    assert models(stack, s) == []


def test_sampling_caps_rows_deterministically(stack):
    s = seed(stack, rows=1600, min_rows=100, max_rows=1000)
    run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "completed" and row["rows_used"] == 1000
    data = json.loads(bytes(models(stack, s)[0]["artifact"]))["training"]["parameters"]["data"]
    assert data["sampled"] is True and data["rows_available"] == 1600


def test_approximate_request_produces_approximate_model(stack):
    s = seed(stack, rows=1200, backfilled=600, approximate=True)
    run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "completed"
    [model] = models(stack, s)
    assert model["approximate"] is True
    assert json.loads(bytes(model["artifact"]))["training"]["approximate"] is True


def _claim(stack, s, worker, lease=None):
    claim = stack["client"].claim(s["tenant"], worker, lease)
    assert claim and claim["training_request"]["id"] == s["request"]
    return claim


def _expire(stack, s):
    with admin(stack) as conn:
        conn.execute("UPDATE core.anomaly_training_requests SET claim_expires_at = now() - interval '1 second' "
                     "WHERE tenant_id=%s AND id=%s", (s["tenant"], s["request"]))


def test_competing_trainers_claim_through_separate_apis_and_recover(stack):
    s = seed(stack, rows=1200)
    replica_dir = stack["work"] / "replica"
    replica_dir.mkdir()
    replica = support.DecisionEngineAPI(stack["binary"], stack["db"].dsn, replica_dir,
                                        stack["trainer_key"], TRAINER_KID)
    try:
        clients = [stack["client"], DecisionEngineClient(replica.url, stack["signer"], timeout=10)]
        names = ["trainer-a", "trainer-b"]
        ready = threading.Barrier(2)

        def claim(index):
            ready.wait(timeout=5)
            return clients[index].claim(s["tenant"], names[index], 60)

        with ThreadPoolExecutor(max_workers=2) as pool:
            claims = list(pool.map(claim, range(2)))
        assert sum(value is not None for value in claims) == 1
        survivor = claims.index(None)
        assert request_row(stack, s)["claimed_by"] == names[1 - survivor]

        _expire(stack, s)
        recovered = clients[survivor].claim(s["tenant"], names[survivor], 60)
        assert recovered and recovered["training_request"]["id"] == s["request"]
        Job(clients[survivor], stack["env"].database_url, s["tenant"], recovered,
            JobSettings(lease_seconds=60), EventLog(io.StringIO())).run()
        row = request_row(stack, s)
        assert row["status"] == "completed" and row["attempts"] == 2
        assert [model["id"] for model in models(stack, s)] == [row["result_model_id"]]
    finally:
        replica.stop()


def test_lease_loss_stops_without_submitting(stack):
    s = seed(stack, rows=1200)
    stale = _claim(stack, s, "trainer-a", lease=60)  # heartbeat every 20 s
    _expire(stack, s)
    fresh = _claim(stack, s, "trainer-b")  # reclaims: trainer-a's token no longer holds it
    assert fresh["training_request"]["lease_token"] != stale["training_request"]["lease_token"]
    job_ref = {}

    def wait_for_heartbeat(stage):
        if stage == "before_submit":
            assert job_ref["job"].heartbeat.lost.wait(40), "heartbeat did not report lease_lost"

    job = Job(stack["client"], stack["env"].database_url, s["tenant"], stale, JobSettings(lease_seconds=60),
              EventLog(io.StringIO()), fault=wait_for_heartbeat)
    job_ref["job"] = job
    result = job.run()
    assert result.outcome == "abandoned" and result.reason == "lease_lost"
    assert models(stack, s) == []
    row = request_row(stack, s)
    assert row["status"] == "claimed" and row["claimed_by"] == "trainer-b"


def test_crash_after_submit_then_retry_recovers_the_model(stack):
    s = seed(stack, rows=1200)
    claim = _claim(stack, s, "trainer-crashing")

    def crash(stage):
        if stage == "after_submit":
            raise SimulatedCrash()

    with pytest.raises(SimulatedCrash):
        Job(stack["client"], stack["env"].database_url, s["tenant"], claim, JobSettings(), EventLog(io.StringIO()),
            fault=crash).run()
    [first] = models(stack, s)
    assert first["status"] == "shadow"
    assert request_row(stack, s)["status"] == "claimed"
    _expire(stack, s)  # the crashed trainer's lease runs out
    _, logs = run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "completed" and row["attempts"] == 2, logs
    assert [m["id"] for m in models(stack, s)] == [first["id"]]  # no second model, no retraining
    assert row["result_model_id"] == first["id"]
    assert "training.recovered_submission" in logs and "training.trained" not in logs


def _parity_failing(monkeypatch):
    """Make the job's artifact fail the engine's parity check: the first
    parity vector's expected score is moved by 5 points (tolerance 0.01)."""
    original = runner.build_artifact

    def tampered(*args, **kwargs):
        trained = original(*args, **kwargs)
        document = json.loads(trained.raw)
        vector = document["parity"]["vectors"][0]
        vector["score"] = vector["score"] - 5 if vector["score"] > 50 else vector["score"] + 5
        raw = artifacts.serialize(document)
        return dataclasses.replace(trained, document=document, raw=raw, checksum=artifacts.checksum(raw))

    monkeypatch.setattr(runner, "build_artifact", tampered)


def test_parity_rejection_fails_the_request(stack, monkeypatch):
    s = seed(stack, rows=1100)
    _parity_failing(monkeypatch)
    _, logs = run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "failed" and row["outcome_code"] == "artifact_parity_rejected", logs
    assert row["result_model_id"] is None
    [model] = models(stack, s)
    assert model["status"] == "rejected" and model["parity_result"]["passed"] is False


def test_rejected_submission_then_crash_retry_submits_afresh(stack, monkeypatch):
    """Defect 2: attempt 1 stored a parity-rejected model and crashed before
    completing. Attempt 2 must not adopt it (the engine refuses succeeded with
    a rejected submission); it submits a fresh artifact under its own id."""
    s = seed(stack, rows=1200)
    claim = _claim(stack, s, "trainer-crashing")
    _parity_failing(monkeypatch)

    def crash(stage):
        if stage == "after_submit":
            raise SimulatedCrash()

    with pytest.raises(SimulatedCrash):
        Job(stack["client"], stack["env"].database_url, s["tenant"], claim, JobSettings(), EventLog(io.StringIO()),
            fault=crash).run()
    [rejected] = models(stack, s)
    assert rejected["status"] == "rejected"
    rejected_id = str(rejected["submission_id"])
    assert rejected_id == submission_id(s["tenant"], s["request"], 1)
    token = claim["training_request"]["lease_token"]
    # The engine refuses to complete the request with the rejected model.
    with pytest.raises(ApiError) as error:
        stack["client"].complete(s["tenant"], s["request"], {"lease_token": token, "outcome": "succeeded",
                                                             "submission_id": rejected_id})
    assert error.value.status == 409 and error.value.code == "submission_rejected"
    status = stack["client"].get_submission(s["tenant"], rejected_id)
    assert status["accepted"] is False and status["status"] == "rejected" and status["training_request_id"] == s["request"]

    monkeypatch.undo()  # attempt 2 trains a valid artifact
    _expire(stack, s)
    _, logs = run_service(stack)
    row = request_row(stack, s)
    assert row["status"] == "completed" and row["attempts"] == 2, logs
    stored = models(stack, s)
    assert [m["status"] for m in stored] == ["rejected", "shadow"]
    assert row["result_model_id"] == stored[1]["id"]
    assert str(stored[1]["submission_id"]) == submission_id(s["tenant"], s["request"], 2)
    assert "training.earlier_submission_rejected" in logs


def test_stale_lease_submission_is_fenced_by_the_engine(stack):
    """Defect 1: trainer A's lease expires and trainer B reclaims the request
    while A is about to submit (A's heartbeat has not noticed yet). A's
    submission carries its stale lease token: the engine refuses it with
    lease_lost and stores nothing."""
    s = seed(stack, rows=1200)
    stale = _claim(stack, s, "trainer-a", lease=600)  # heartbeat every 200 s: it will not run during the job
    fresh = {}

    def reclaim_before_submit(stage):
        if stage == "before_submit":
            _expire(stack, s)
            fresh["claim"] = _claim(stack, s, "trainer-b")

    log = io.StringIO()
    result = Job(stack["client"], stack["env"].database_url, s["tenant"], stale, JobSettings(), EventLog(log),
                 fault=reclaim_before_submit).run()
    assert result.outcome == "abandoned" and result.reason == "lease_lost", log.getvalue()
    assert '"stage": "submit"' in log.getvalue() or '"stage":"submit"' in log.getvalue()
    assert models(stack, s) == []
    row = request_row(stack, s)
    assert row["status"] == "claimed" and row["claimed_by"] == "trainer-b" and row["attempts"] == 2
    # The same refusal through the client directly, and the token never
    # appears in the trainer's log.
    with pytest.raises(LeaseLost):
        stack["client"].submit(s["tenant"], str(uuid.uuid4()), s["version"], s["request"],
                               stale["training_request"]["lease_token"], b"{}", "sha256:" + hashlib.sha256(b"{}").hexdigest())
    assert stale["training_request"]["lease_token"] not in log.getvalue()
    assert fresh["claim"]["training_request"]["lease_token"] not in log.getvalue()


def test_tenant_isolation_and_token_tenant(stack):
    a, b = seed(stack, rows=1100), seed(stack, rows=1100)
    run_service(stack, max_concurrent_jobs=2)
    for s in (a, b):
        row = request_row(stack, s)
        assert row["status"] == "completed"
        [m] = models(stack, s)
        assert json.loads(bytes(m["artifact"]))["feature_set"]["version_id"] == s["version"]
    # A token for tenant a is refused on tenant b's path (path tenant = token tenant).
    import http.client
    token = stack["signer"].sign(a["tenant"], "urn:fraud:decision-engine-service", ["anomaly-models:submit"])
    conn = http.client.HTTPConnection("127.0.0.1", stack["api"].port, timeout=5)
    conn.request("POST", f"/internal/anomaly/tenants/{b['tenant']}/training-requests/claim",
                 body=json.dumps({"worker_id": "x"}), headers={"Authorization": "Bearer " + token,
                                                               "Content-Type": "application/json"})
    assert conn.getresponse().status == 403


def test_notification_wakes_the_service(stack):
    config = ServiceConfig(state_directory=str(stack["work"] / ("state-" + uuid.uuid4().hex)), poll_seconds=120)
    service = TrainerService(stack["env"], config, stack["client"], EventLog(io.StringIO()))
    thread = threading.Thread(target=service.run, daemon=True)
    thread.start()
    try:
        deadline = time.monotonic() + 20
        while "service.listening" not in service.log.stream.getvalue() and time.monotonic() < deadline:
            time.sleep(0.1)
        time.sleep(1.5)  # let the first (empty) discovery pass go to sleep for poll_seconds
        assert healthy(config)
        s = seed(stack, rows=1100, notify=True)
        while request_row(stack, s)["status"] != "completed" and time.monotonic() < deadline + 30:
            time.sleep(0.2)
        assert request_row(stack, s)["status"] == "completed"
    finally:
        service.stop.set()
        service.wake.set()
        thread.join(30)


def test_read_only_role_cannot_write(stack):
    import psycopg
    with psycopg.connect(stack["env"].database_url, autocommit=True) as conn:
        with pytest.raises(psycopg.Error):
            conn.execute("UPDATE core.anomaly_training_requests SET status='cancelled'")
        with pytest.raises(psycopg.errors.InsufficientPrivilege):
            conn.execute("SELECT 1 FROM core.anomaly_training_requests LIMIT 1")


def test_batch_query_uses_the_pinned_plan(stack):
    s = seed(stack, rows=1200)
    now = datetime.now(timezone.utc)
    with store.connect(stack["env"].database_url, sql_timeout_seconds=30) as conn:
        plan = "\n".join(r[0] for r in conn.execute(
            "EXPLAIN (COSTS OFF) " + store.BATCH_SQL,
            (s["tenant"], s["version"], now - timedelta(days=2), now, now - timedelta(days=2), uuid.UUID(int=0), 5000)))
    print("\ntrainer batch plan (2-day window):\n" + plan)
    assert "Limit" in plan and "anomaly_feature_log_p" in plan and "_pkey" in plan
    assert "Seq Scan on anomaly_feature_log" not in plan
    assert "training_exclusions_record_idx" in plan
    # The decisions join is not asserted: this fixture has no decision rows,
    # so the planner materialises an empty tenant scan; with decisions present
    # (documentation/anomaly-query-plans.txt) it probes decisions_pkey per row.


def test_submission_errors_are_reported(stack):
    """A malformed artifact submitted by hand: the engine's 400, mapped by the client."""
    s = seed(stack, rows=1100)
    claim = _claim(stack, s, "trainer-direct")
    token = claim["training_request"]["lease_token"]
    with pytest.raises(ApiError) as error:
        stack["client"].submit(s["tenant"], str(uuid.uuid4()), s["version"], s["request"], token, b'{"format":1}',
                               "sha256:" + hashlib.sha256(b'{"format":1}').hexdigest())
    assert error.value.status == 400
    with pytest.raises(ApiError) as error:
        stack["client"].submit(s["tenant"], str(uuid.uuid4()), s["version"], s["request"], token, b'{}',
                               "sha256:" + "0" * 64)
    assert error.value.status == 422
    assert stack["client"].get_submission(s["tenant"], str(uuid.uuid4())) is None
    stack["client"].complete(s["tenant"], s["request"], {"lease_token": claim["training_request"]["lease_token"],
                                                         "outcome": "failed", "reason_code": "trainer_error"})
