"""Decision-engine trainer API client (claim, heartbeat, submit, complete).

Routes and error codes: backend/decision-engine-service/internal/httpapi/
openapi.yaml, paths under /internal/anomaly/. Every call carries a fresh
service token (60 s lifetime) for the path tenant.

Retries: heartbeat, submit, complete and the submission status read are
idempotent on the server (lease token, submission id, same outcome), so
transport failures and 502/503/504 are retried with bounded backoff. Claim is not retried after the
request may have reached the server, because a lost claim response leaves a
lease nobody holds; it simply expires and the request returns to pending.
"""
from __future__ import annotations

from dataclasses import dataclass
import http.client
import json
import socket
import ssl
import time
from urllib.parse import quote, urlsplit
import uuid

from .auth import DECISION_ENGINE_AUDIENCE, ServiceSigner

CAPABILITY = "anomaly-models:submit"
MAX_RESPONSE_BYTES = 4 << 20
RETRYABLE_STATUS = {502, 503, 504}


# Trainer-protocol 409 codes (decision-engine README, "Trainer protocol").
LEASE_LOST = "lease_lost"
TRAINING_REQUEST_FINISHED = "training_request_finished"
SUBMISSION_CONFLICT = "submission_conflict"
TRAINING_REQUEST_HAS_MODEL = "training_request_has_model"
SUBMISSION_NOT_FOUND = "submission_not_found"
SUBMISSION_REJECTED = "submission_rejected"


class ApiError(Exception):
    def __init__(self, status: int, code: str, message: str, submission: dict | None = None):
        super().__init__(f"{status} {code}: {message}")
        self.status, self.code, self.message = status, code, message
        # The stored submission a submission_conflict / training_request_has_model
        # names (accepted, status, checksum, training_request_id).
        self.submission = submission


class LeaseLost(ApiError):
    """409 lease_lost: the lease token no longer holds the request; stop
    training, do not submit, do not complete."""


class RequestFinished(ApiError):
    """409 training_request_finished: this lease already ended with a
    completion; there is nothing left to do."""


class TransportError(Exception):
    """The request may or may not have reached the server."""


@dataclass(frozen=True)
class Response:
    status: int
    body: dict | None


def _uuid(value: str) -> str:
    return str(uuid.UUID(value))


class DecisionEngineClient:
    def __init__(self, base_url: str, signer: ServiceSigner, *, timeout: float = 30.0, retries: int = 4,
                 backoff: float = 1.0, audience: str = DECISION_ENGINE_AUDIENCE, sleep=time.sleep):
        parts = urlsplit(base_url)
        if parts.scheme not in ("http", "https") or not parts.hostname or parts.query or parts.fragment or parts.username:
            raise ValueError("DECISION_ENGINE_URL must be an http(s) URL without credentials, query or fragment")
        self._scheme, self._host, self._port = parts.scheme, parts.hostname, parts.port
        self._prefix = parts.path.rstrip("/")
        self._signer, self._timeout, self._retries, self._backoff = signer, timeout, retries, backoff
        self._audience, self._sleep = audience, sleep

    def _connection(self) -> http.client.HTTPConnection:
        if self._scheme == "https":
            return http.client.HTTPSConnection(self._host, self._port, timeout=self._timeout,
                                               context=ssl.create_default_context())
        return http.client.HTTPConnection(self._host, self._port, timeout=self._timeout)

    def _once(self, method: str, tenant: str, path: str, body: bytes | None, headers: dict) -> Response:
        token = self._signer.sign(tenant, self._audience, [CAPABILITY])
        all_headers = {"Authorization": "Bearer " + token, "Accept": "application/json", **headers}
        if body is not None:
            all_headers.setdefault("Content-Type", "application/json")
        connection = self._connection()
        try:
            connection.request(method, self._prefix + path, body=body, headers=all_headers)
            response = connection.getresponse()
            data = response.read(MAX_RESPONSE_BYTES + 1)
        except (OSError, http.client.HTTPException, socket.timeout) as error:
            raise TransportError(type(error).__name__) from None
        finally:
            connection.close()
        if len(data) > MAX_RESPONSE_BYTES:
            raise TransportError("response too large")
        parsed = None
        if data:
            try:
                parsed = json.loads(data)
            except ValueError:
                parsed = None
        return Response(response.status, parsed if isinstance(parsed, dict) else None)

    def _call(self, method: str, tenant: str, path: str, body: bytes | None = None, headers: dict | None = None,
              *, retry: bool) -> Response:
        attempt = 0
        while True:
            try:
                response = self._once(method, tenant, path, body, headers or {})
            except TransportError:
                if not retry or attempt >= self._retries:
                    raise
            else:
                if not (retry and response.status in RETRYABLE_STATUS and attempt < self._retries):
                    return response
            self._sleep(min(30.0, self._backoff * (2 ** attempt)))
            attempt += 1

    @staticmethod
    def _error(response: Response) -> ApiError:
        error = (response.body or {}).get("error") if response.body else None
        code = message = ""
        if isinstance(error, dict):
            code, message = str(error.get("code", "")), str(error.get("message", ""))[:500]
        submission = error.get("submission") if isinstance(error, dict) else None
        submission = submission if isinstance(submission, dict) else None
        if response.status == 409 and code == LEASE_LOST:
            return LeaseLost(response.status, code, message)
        if response.status == 409 and code == TRAINING_REQUEST_FINISHED:
            return RequestFinished(response.status, code, message)
        return ApiError(response.status, code or "http_" + str(response.status), message, submission)

    def _base(self, tenant: str) -> str:
        return "/internal/anomaly/tenants/" + quote(_uuid(tenant))

    def claim(self, tenant: str, worker_id: str, lease_seconds: int | None = None) -> dict | None:
        payload = {"worker_id": worker_id}
        if lease_seconds is not None:
            payload["lease_seconds"] = lease_seconds
        response = self._call("POST", tenant, self._base(tenant) + "/training-requests/claim",
                              json.dumps(payload).encode(), retry=False)
        if response.status == 204:
            return None
        if response.status == 200 and response.body and "training_request" in response.body:
            return response.body
        raise self._error(response)

    def heartbeat(self, tenant: str, request_id: str, lease_token: str, lease_seconds: int | None = None) -> dict:
        payload = {"lease_token": lease_token}
        if lease_seconds is not None:
            payload["lease_seconds"] = lease_seconds
        response = self._call("POST", tenant, self._base(tenant) + f"/training-requests/{_uuid(request_id)}/heartbeat",
                              json.dumps(payload).encode(), retry=True)
        if response.status == 200 and response.body:
            return response.body["training_request"]
        raise self._error(response)

    def submit(self, tenant: str, submission_id: str, version_id: str, request_id: str, lease_token: str,
               artifact: bytes, checksum: str) -> Response:
        """PUT the artifact under the claim's lease (Anomaly-Lease-Token; the
        engine refuses it with lease_lost unless the token holds the request
        now). Returns 200/201 responses; raises ApiError otherwise. The token
        is a credential: it is sent in a header and never logged."""
        headers = {"Anomaly-Artifact-Checksum": checksum, "Anomaly-Feature-Set-Version-Id": _uuid(version_id),
                   "Anomaly-Training-Request-Id": _uuid(request_id), "Anomaly-Lease-Token": _uuid(lease_token),
                   "Content-Type": "application/json"}
        response = self._call("PUT", tenant, self._base(tenant) + f"/models/{_uuid(submission_id)}", artifact, headers,
                              retry=True)
        if response.status in (200, 201) and response.body:
            return response
        raise self._error(response)

    def get_submission(self, tenant: str, submission_id: str) -> dict | None:
        """The engine's view of a submission (accepted, status, checksum,
        training_request_id), or None when the tenant has none with the id."""
        response = self._call("GET", tenant, self._base(tenant) + f"/models/{_uuid(submission_id)}", retry=True)
        if response.status == 404:
            return None
        if response.status == 200 and response.body and isinstance(response.body.get("submission"), dict):
            return response.body["submission"]
        raise self._error(response)

    def complete(self, tenant: str, request_id: str, payload: dict) -> dict:
        response = self._call("POST", tenant, self._base(tenant) + f"/training-requests/{_uuid(request_id)}/complete",
                              json.dumps(payload).encode(), retry=True)
        if response.status == 200 and response.body:
            return response.body["training_request"]
        raise self._error(response)
