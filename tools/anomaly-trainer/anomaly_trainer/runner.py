"""One training request, from claim to completion.

Protocol (decision-engine README, "Trainer protocol"):

1. The request was claimed (attempt n, with a lease token); a heartbeat
   thread extends the lease every lease_seconds / 3 until the job ends. A
   409 lease_lost from any call sets the lost flag: the job stops at its next
   checkpoint, never submits, and never completes (the request already
   belongs to someone else). The engine treats an expired lease as lost even
   before a reclaim, and fences the submission itself with the lease token,
   so a lost lease cannot land a model whatever this process believes.
2. Recovery: attempts before n may have stored a submission (a crash between
   submit and complete). Their ids are known (below); each is read back. An
   accepted one is the request's result: complete succeeded with it, without
   training. A rejected one does not count and is ignored.
3. Read usable vectors (NOT excluded) in keyset batches into a bounded,
   deterministic sample; count exclusions.
4. Fewer usable rows than min_rows: complete skipped / below_minimum_rows.
5. Train, calibrate, build parity vectors, validate against the engine's
   limits, submit under this attempt's submission id with the lease token.
6. Complete succeeded with the submission id if the engine accepted it;
   failed / artifact_parity_rejected if it stored it as rejected.

Submission ids: uuid5(tenant, request id, attempt). A retry within an
attempt (transport failure) sends the same bytes under the same id: an
idempotent 200 replay. A later attempt has its own id, so it can submit a
fresh artifact when an earlier attempt's was rejected. The engine keeps at
most one accepted model per request: if one appears anyway (409
training_request_has_model), its submission is completed as the result.
"""
from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime
import threading
import time
import uuid

from . import SERVICE_NAME
from . import artifact as artifacts
from .api import (SUBMISSION_CONFLICT, TRAINING_REQUEST_HAS_MODEL, ApiError, DecisionEngineClient, LeaseLost,
                  RequestFinished, TransportError)
from .features import ContractError, parse_version
from .forest import NodeLimitExceeded
from .logging import EventLog
from .sampling import BottomKSampler, priorities
from .training import ParameterError, base_seed, build_artifact, parse_request, stream_seed
from . import store

SUBMISSION_NAMESPACE = uuid.UUID("5d0c6f0e-2b7a-4f53-9a3e-6b1f8c2d4e71")


def submission_id(tenant: str, request_id: str, attempt: int) -> str:
    """Deterministic per tenant, training request and attempt (the claim's
    attempts counter, 1-based): stable across retries within an attempt,
    distinct between attempts."""
    if attempt < 1:
        raise ValueError("attempt must be at least 1")
    return str(uuid.uuid5(SUBMISSION_NAMESPACE,
                          f"{SERVICE_NAME}:{uuid.UUID(tenant)}:{uuid.UUID(request_id)}:{int(attempt)}"))


class Abandon(Exception):
    """Stop without completing (lease lost, shutdown, or the engine unreachable)."""

    def __init__(self, reason: str):
        super().__init__(reason)
        self.reason = reason


@dataclass(frozen=True)
class JobSettings:
    batch_rows: int = 5000
    sql_timeout_seconds: int = 60
    lease_seconds: int | None = None
    limits: artifacts.Limits = artifacts.Limits()


@dataclass
class JobResult:
    outcome: str  # succeeded | skipped | failed | abandoned
    reason: str = ""
    submission_id: str = ""
    rows_used: int = 0
    rows_excluded: int = 0


class Heartbeat:
    def __init__(self, client: DecisionEngineClient, tenant: str, request_id: str, token: str, lease_seconds: int,
                 log: EventLog, requested_lease: int | None):
        self.client, self.tenant, self.request_id, self.token = client, tenant, request_id, token
        self.interval = max(1.0, lease_seconds / 3.0)
        self.requested_lease = requested_lease
        self.log = log
        self.lost = threading.Event()
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, name="anomaly-heartbeat", daemon=True)

    def start(self):
        self._thread.start()

    def stop(self):
        self._stop.set()
        self._thread.join(timeout=60)

    def _run(self):
        wait = self.interval
        while not self._stop.wait(wait):
            try:
                self.client.heartbeat(self.tenant, self.request_id, self.token, self.requested_lease)
                wait = self.interval
                self.log.emit("training.heartbeat", training_request_id=self.request_id)
            except LeaseLost:
                self.log.emit("training.lease_lost", training_request_id=self.request_id)
                self.lost.set()
                return
            except RequestFinished:
                # This lease already completed (a heartbeat racing the job's
                # own completion): nothing left to extend.
                self.log.emit("training.heartbeat_after_finish", training_request_id=self.request_id)
                self.lost.set()
                return
            except (ApiError, TransportError) as error:
                # Retried sooner than the regular interval while the lease is
                # still valid; once lease_expires_at passes the engine answers
                # lease_lost (an expired lease cannot be revived).
                wait = max(1.0, self.interval / 4)
                self.log.emit("training.heartbeat_failed", training_request_id=self.request_id,
                              error_type=type(error).__name__, status=getattr(error, "status", None))


def _parse_time(value: str) -> datetime:
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


class Job:
    def __init__(self, client: DecisionEngineClient, dsn: str, tenant: str, claim: dict, settings: JobSettings,
                 log: EventLog, stop: threading.Event | None = None, fault=None):
        self.client, self.dsn, self.tenant, self.claim, self.settings, self.log = client, dsn, tenant, claim, settings, log
        self.stop = stop or threading.Event()
        # Test hook: fault(stage) may raise to simulate a crash at a stage.
        self.fault = fault or (lambda stage: None)
        self.heartbeat: Heartbeat | None = None

    def _check(self):
        if self.heartbeat is not None and self.heartbeat.lost.is_set():
            raise Abandon("lease_lost")
        if self.stop.is_set():
            raise Abandon("shutdown")

    def run(self) -> JobResult:
        request_doc = self.claim.get("training_request") or {}
        request_id = str(request_doc.get("id", ""))
        token = str(request_doc.get("lease_token", ""))
        started = time.monotonic()
        lease = self.settings.lease_seconds or (request_doc.get("parameters") or {}).get("lease_seconds") or 900
        self.heartbeat = Heartbeat(self.client, self.tenant, request_id, token, int(lease), self.log,
                                   self.settings.lease_seconds)
        self.heartbeat.start()
        try:
            result = self._run(request_doc, request_id, token)
        except Abandon as error:
            result = JobResult("abandoned", error.reason)
        except Exception as error:  # noqa: BLE001 - every failure is reported, never swallowed
            result = self._unexpected(request_id, token, error)
        finally:
            self.heartbeat.stop()
        self.log.emit("training.finished", training_request_id=request_id, outcome=result.outcome, reason=result.reason,
                      rows_used=result.rows_used, rows_excluded=result.rows_excluded,
                      elapsed_ms=round((time.monotonic() - started) * 1000))
        return result

    def _complete(self, request_id: str, token: str, outcome: str, *, reason: str = "", detail: str = "",
                  submission: str = "", rows_used: int | None = None, rows_excluded: int | None = None) -> JobResult:
        payload: dict = {"lease_token": token, "outcome": outcome}
        if submission:
            payload["submission_id"] = submission
        if reason:
            payload["reason_code"] = reason
        if detail:
            payload["detail"] = detail[:2000]
        if rows_used is not None:
            payload["rows_used"] = rows_used
        if rows_excluded is not None:
            payload["rows_excluded"] = rows_excluded
        try:
            self.client.complete(self.tenant, request_id, payload)
        except LeaseLost:
            raise Abandon("lease_lost") from None
        except RequestFinished:
            raise Abandon("request_finished") from None
        except TransportError:
            raise Abandon("engine_unreachable") from None
        except ApiError as error:
            accepted = self._accepted_submission_of(error, request_id)
            if outcome != "succeeded" and accepted:
                # An earlier attempt's accepted model is stored: the request's
                # only consistent outcome is succeeded with it.
                self.log.emit("training.request_has_model", training_request_id=request_id, submission_id=accepted)
                return self._complete(request_id, token, "succeeded", submission=accepted)
            raise
        return JobResult(outcome, reason, submission, rows_used or 0, rows_excluded or 0)

    @staticmethod
    def _accepted_submission_of(error: ApiError, request_id: str) -> str:
        """The submission id a training_request_has_model refusal names, if it
        is an accepted submission of this request; else ""."""
        sub = error.submission or {}
        if (error.status == 409 and error.code == TRAINING_REQUEST_HAS_MODEL and sub.get("accepted") is True
                and sub.get("training_request_id") == request_id and isinstance(sub.get("submission_id"), str)):
            return sub["submission_id"]
        return ""

    def _recover(self, request_id: str, token: str, attempt: int) -> JobResult | None:
        """Read back the submissions of earlier attempts (a crash between
        submit and complete). An accepted one completes the request; rejected
        ones are ignored (this attempt submits afresh under its own id)."""
        for earlier in range(1, attempt):
            sid = submission_id(self.tenant, request_id, earlier)
            try:
                status = self.client.get_submission(self.tenant, sid)
            except TransportError:
                raise Abandon("engine_unreachable") from None
            if status is None:
                continue
            if status.get("training_request_id") != request_id:
                # Not this request's (cannot happen with uuid5 ids); never adopt it.
                continue
            if status.get("accepted") is True:
                self.log.emit("training.recovered_submission", training_request_id=request_id, submission_id=sid,
                              attempt=earlier, model_status=status.get("status"))
                self._check()
                return self._complete(request_id, token, "succeeded", submission=sid)
            self.log.emit("training.earlier_submission_rejected", training_request_id=request_id, submission_id=sid,
                          attempt=earlier)
        return None

    def _fail(self, request_id, token, reason, detail, **counts) -> JobResult:
        self.log.emit("training.failed", training_request_id=request_id, reason=reason)
        return self._complete(request_id, token, "failed", reason=reason, detail=detail, **counts)

    def _run(self, request_doc: dict, request_id: str, token: str) -> JobResult:
        try:
            request = parse_request(request_doc)
            version = parse_version(self.claim.get("feature_set_version"))
            if version.id != request.feature_set_version_id:
                raise ContractError("the claimed version is not the request's version")
        except ParameterError as error:
            return self._fail(request_id, token, "invalid_parameters", str(error))
        except ContractError as error:
            return self._fail(request_id, token, "feature_set_contract_mismatch", str(error))
        if request.attempts > 1:
            recovered = self._recover(request_id, token, request.attempts)
            if recovered is not None:
                return recovered
        params = request.parameters
        seed = base_seed(request)
        self.log.emit("training.started", training_request_id=request.id, feature_set_version_id=version.id,
                      attempt=request.attempts, approximate=request.approximate, inputs=version.n_inputs,
                      max_rows=params.max_rows, min_rows=params.min_rows)
        sampler = BottomKSampler(params.max_rows, version.n_features)
        sample_key = stream_seed(seed, "sample")
        try:
            with store.connect(self.dsn, sql_timeout_seconds=self.settings.sql_timeout_seconds) as conn:
                store.verify_version(conn, self.tenant, version)
                read_started = time.monotonic()
                stats = store.read_vectors(
                    conn, self.tenant, version, _parse_time(request.window_start), _parse_time(request.window_end),
                    self.settings.batch_rows,
                    lambda ids, values, backfilled: sampler.offer(priorities(ids, sample_key), values, backfilled),
                    should_stop=self._stopping)
        except ContractError as error:
            return self._fail(request_id, token, "feature_set_contract_mismatch", str(error))
        except InterruptedError:
            self._check()
            raise
        self._check()
        self.log.emit("training.read", training_request_id=request.id, rows_seen=stats.rows_seen,
                      rows_excluded=stats.rows_excluded, rows_usable=stats.rows_usable, batches=stats.batches,
                      sampled=sampler.sampled, sample_bytes=sampler.nbytes,
                      elapsed_ms=round((time.monotonic() - read_started) * 1000))
        if stats.rows_usable < params.min_rows:
            return self._complete(request_id, token, "skipped", reason="below_minimum_rows",
                                  detail=f"{stats.rows_usable} usable rows after excluding {stats.rows_excluded}; "
                                         f"min_rows is {params.min_rows}",
                                  rows_used=0, rows_excluded=stats.rows_excluded)
        values, backfilled, _ = sampler.result()
        try:
            trained = build_artifact(version, request, values, backfilled, rows_available=stats.rows_usable,
                                     rows_excluded=stats.rows_excluded, sampled=sampler.sampled, seed=seed,
                                     limits=self.settings.limits, should_stop=self._stopping)
        except InterruptedError:
            self._check()
            raise
        except (NodeLimitExceeded,) as error:
            return self._fail(request_id, token, "artifact_limits_exceeded", str(error),
                              rows_used=0, rows_excluded=stats.rows_excluded)
        except artifacts.ArtifactError as error:
            return self._fail(request_id, token, error.reason, str(error), rows_used=0,
                              rows_excluded=stats.rows_excluded)
        del values
        self.log.emit("training.trained", training_request_id=request.id, rows_used=trained.rows_used,
                      trees=len(trained.document["trees"]), artifact_bytes=len(trained.raw),
                      parity_vectors=len(trained.document["parity"]["vectors"]),
                      approximate=trained.document["training"]["approximate"],
                      elapsed_ms=round(trained.train_seconds * 1000))
        self.fault("before_submit")
        self._check()  # never submit after losing the lease or on shutdown
        submission = submission_id(self.tenant, request.id, max(1, request.attempts))
        counts = {"rows_used": trained.rows_used, "rows_excluded": stats.rows_excluded}
        try:
            response = self.client.submit(self.tenant, submission, version.id, request.id, token, trained.raw,
                                          trained.checksum)
        except TransportError:
            raise Abandon("engine_unreachable") from None
        except LeaseLost:
            self.log.emit("training.lease_lost", training_request_id=request_id, stage="submit")
            raise Abandon("lease_lost") from None
        except RequestFinished:
            raise Abandon("request_finished") from None
        except ApiError as error:
            return self._submission_error(request_id, token, submission, error, counts)
        body = response.body or {}
        self.log.emit("training.submitted", training_request_id=request.id, submission_id=submission,
                      created=body.get("created"), accepted=body.get("accepted"),
                      model_status=(body.get("model") or {}).get("status"))
        self.fault("after_submit")
        if body.get("accepted") is not True:
            return self._fail(request_id, token, "artifact_parity_rejected",
                              "the engine stored the model as rejected: its parity check failed", **counts)
        return self._complete(request_id, token, "succeeded", submission=submission, **counts)

    def _submission_error(self, request_id, token, submission, error: ApiError, counts) -> JobResult:
        accepted = self._accepted_submission_of(error, request_id)
        if accepted:
            # Another attempt's accepted model is the request's result.
            self.log.emit("training.request_has_model", training_request_id=request_id, submission_id=accepted)
            return self._complete(request_id, token, "succeeded", submission=accepted)
        if error.status == 409 and error.code == SUBMISSION_CONFLICT:
            # This attempt's id is stored with other bytes: never produced by
            # this trainer (one artifact per attempt, identical on retry).
            sub = error.submission or {}
            self.log.emit("training.submission_conflict", training_request_id=request_id, submission_id=submission,
                          stored_accepted=sub.get("accepted"), stored_status=sub.get("status"))
            return self._fail(request_id, token, "submission_conflict", error.message, **counts)
        reasons = {413: "artifact_too_large", 422: "checksum_mismatch", 400: "artifact_rejected", 404: "not_found"}
        if error.status in reasons:
            return self._fail(request_id, token, reasons[error.status], f"{error.code}: {error.message}", **counts)
        # 401/403 (identity or key-ring misconfiguration) and anything else:
        # completing would fail the same way. Abandon; the lease expires and
        # the request is retried up to max_attempts.
        self.log.emit("training.submission_error", training_request_id=request_id, status=error.status, code=error.code)
        raise Abandon("submission_error")

    def _unexpected(self, request_id: str, token: str, error: Exception) -> JobResult:
        """Database outages abandon the attempt (the lease expires and the
        request is retried up to max_attempts); any other error is a trainer
        failure and is completed as failed so it is visible (signal
        training_request_failed)."""
        import psycopg
        if isinstance(error, psycopg.OperationalError):
            self.log.emit("training.database_unavailable", training_request_id=request_id, error_type=type(error).__name__)
            return JobResult("abandoned", "database_unavailable")
        self.log.emit("training.error", training_request_id=request_id, error_type=type(error).__name__)
        try:
            return self._complete(request_id, token, "failed", reason="trainer_error", detail=type(error).__name__)
        except Abandon as abandon:
            return JobResult("abandoned", abandon.reason)
        except ApiError as api_error:
            self.log.emit("training.complete_failed", training_request_id=request_id, status=api_error.status,
                          code=api_error.code)
            return JobResult("abandoned", "complete_failed")

    def _stopping(self) -> bool:
        return self.stop.is_set() or (self.heartbeat is not None and self.heartbeat.lost.is_set())
