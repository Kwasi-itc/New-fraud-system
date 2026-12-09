"""A fake ingestion service (and token endpoint) for integration tests.

Faithful to backend/ingestion-service for the parts the loader uses:

- route `POST /v1/tenants/{tenantId}/ingest/{objectType}/batch`
  (internal/httpapi/router.go, capability ingest:write via bearer token);
- 400 `invalid tenantId` / body not a JSON array (handlers/ingest.go batchIngest);
- 422 `validation_failed` with `validation_errors` stamped with object_id, nothing
  written when any record fails; `empty_batch`, `batch_too_large` (> 500),
  `duplicate_object_id`, `unknown_field`, `missing_required`, `invalid_value`,
  `managed_field`, `unknown_object_type` (service/ingest_service.go BatchIngest,
  domain/ingestion/validation.go);
- Idempotency-Key: same key + same request hash replays the stored results with
  `replayed: true`; same key + other payload is 409 `idempotency_key_reused`;
- upsert by object_id: `created` then `updated` (store/postgres/tenant_data_writer.go);
- error envelopes `{"error": {code, message, category, request_id}}`
  (handlers/error_response.go); responses are checked against openapi.yaml in
  test_contract.py.

Fault injection: `script` is a list of responses served before normal handling;
an item `{"status": 503, "headers": {...}, "body": {...}}` is returned as is, and
`{"drop_after_commit": True}` processes the request normally, then closes the
connection without answering (a lost response).
"""
from __future__ import annotations

import base64
from datetime import datetime
import hashlib
import ipaddress
import json
import re
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any
import urllib.parse
import uuid

from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding

BATCH_RE = re.compile(r"^/v1/tenants/([^/]+)/ingest/([^/]+)/batch$")
RFC3339_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$")
MANAGED_FIELDS = ("id", "updated_at")

API_REQUESTS_SCHEMA: dict[str, dict[str, Any]] = {
    "request_id": {"type": "string", "nullable": False},
    "key_id": {"type": "string", "nullable": False},
    "merchant_id": {"type": "string", "nullable": False},
    "client_ip": {"type": "string", "nullable": False},
    "user_agent": {"type": "string", "nullable": False},
    "route": {"type": "string", "nullable": False},
    "http_method": {"type": "string", "nullable": False},
    "response_status": {"type": "int", "nullable": False},
    "auth_result": {"type": "string", "nullable": False},
    "environment": {"type": "string", "nullable": False},
    "requested_at": {"type": "timestamp", "nullable": False},
}


def _b64decode(text: str) -> bytes:
    return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))


class _Server(ThreadingHTTPServer):
    daemon_threads = True

    def server_bind(self):
        # HTTPServer.server_bind resolves the host name with socket.getfqdn, a reverse DNS lookup
        # that can stall for half a minute on some machines; the fake does not need the name.
        import socketserver
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[:2]


class FakeIngestion:
    def __init__(self, tenant_id: str, tables: dict[str, dict[str, dict[str, Any]]] | None = None,
                 client_id: str | None = None, client_public_key=None) -> None:
        self.tenant_id = tenant_id
        self.tables = tables or {"api_requests": API_REQUESTS_SCHEMA}
        self.records: dict[tuple[str, str], dict[str, Any]] = {}
        self.idempotency: dict[str, tuple[str, list[dict[str, Any]]]] = {}
        self.tokens: set[str] = {"static-test-token"}
        self.client_id = client_id
        self.client_public_key = client_public_key
        self.script: list[dict[str, Any]] = []
        self.requests: list[dict[str, Any]] = []
        self.responses: list[tuple[int, Any]] = []
        self.token_requests: list[dict[str, str]] = []
        self.writes = 0
        self.lock = threading.Lock()
        self._server: _Server | None = None
        self._thread: threading.Thread | None = None

    # --- lifecycle ------------------------------------------------------------------------------

    def start(self) -> str:
        fake = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):  # silence
                pass

            def do_POST(self):  # noqa: N802
                fake._handle(self)

        self._server = _Server(("127.0.0.1", 0), Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()
        return f"http://127.0.0.1:{self._server.server_address[1]}"

    def stop(self) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()

    # --- handling -------------------------------------------------------------------------------

    def _handle(self, h: BaseHTTPRequestHandler) -> None:
        length = int(h.headers.get("Content-Length") or 0)
        raw = h.rfile.read(length) if length else b""
        path = urllib.parse.urlsplit(h.path).path
        if path == "/oauth/token":
            status, body = self._token(raw, h.headers.get("Content-Type", ""))
            self._reply(h, status, body)
            return
        with self.lock:
            self.requests.append({"path": path, "headers": dict(h.headers), "body": raw})
            scripted = self.script.pop(0) if self.script else None
        if scripted is not None and not scripted.get("drop_after_commit"):
            self._reply(h, scripted["status"], scripted.get("body"), scripted.get("headers"))
            return
        status, body = self._batch(path, h.headers, raw)
        if scripted is not None and scripted.get("drop_after_commit"):
            h.close_connection = True
            h.wfile.flush()
            h.connection.shutdown(2)
            return
        self._reply(h, status, body)

    def _reply(self, h: BaseHTTPRequestHandler, status: int, body: Any, headers: dict[str, str] | None = None) -> None:
        payload = b"" if body is None else json.dumps(body).encode()
        with self.lock:
            self.responses.append((status, body))
        h.send_response(status)
        h.send_header("Content-Type", "application/json; charset=utf-8")
        h.send_header("Content-Length", str(len(payload)))
        for name, value in (headers or {}).items():
            h.send_header(name, value)
        h.end_headers()
        h.wfile.write(payload)

    @staticmethod
    def _error(status: int, code: str, message: str, category: str, details: str | None = None) -> tuple[int, Any]:
        body: dict[str, Any] = {"error": {"code": code, "message": message, "category": category,
                                          "request_id": str(uuid.uuid4())}}
        if details:
            body["error"]["details"] = details
        return status, body

    def _batch(self, path: str, headers, raw: bytes) -> tuple[int, Any]:
        match = BATCH_RE.match(path)
        if not match:
            return self._error(404, "not_found", "route not found", "not_found")
        auth = headers.get("Authorization", "")
        if not auth.startswith("Bearer ") or auth[7:] not in self.tokens:
            return self._error(401, "unauthorized", "authentication required", "unauthorized")
        tenant_raw, object_type = match.group(1), urllib.parse.unquote(match.group(2))
        try:
            tenant = str(uuid.UUID(tenant_raw))
        except ValueError:
            return self._error(400, "bad_request", "invalid tenantId", "bad_request")
        try:
            records = json.loads(raw.decode())
        except (UnicodeDecodeError, json.JSONDecodeError):
            records = None
        if not isinstance(records, list) or not all(isinstance(r, dict) for r in records):
            return self._error(400, "bad_request", "request body must be a JSON array of records", "bad_request")
        table = self.tables.get(object_type)
        if tenant != self.tenant_id or table is None:
            return self._validation([{"field": "object_type", "code": "unknown_object_type",
                                      "message": f"object type {object_type} is not available for ingestion"}])
        if not records:
            return self._validation([{"field": "records", "code": "empty_batch",
                                      "message": "batch request must contain at least one record"}])
        if len(records) > 500:
            return self._validation([{"field": "records", "code": "batch_too_large",
                                      "message": "batch request exceeds the maximum supported size of 500 records"}])
        errors: list[dict[str, Any]] = []
        seen: set[str] = set()
        normalized_all = []
        for record in records:
            normalized, object_id, record_errors = self._validate(table, record)
            if record_errors:
                for error in record_errors:
                    if object_id:
                        error["object_id"] = object_id
                errors.extend(record_errors)
                continue
            if object_id in seen:
                errors.append({"object_id": object_id, "field": "object_id", "code": "duplicate_object_id",
                               "message": f"object_id {object_id} appears more than once in the batch"})
                continue
            seen.add(object_id)
            normalized_all.append((object_id, normalized))
        if errors:
            return self._validation(errors)
        request_hash = hashlib.sha256(json.dumps(records, sort_keys=True).encode()).hexdigest()
        key = headers.get("Idempotency-Key")
        with self.lock:
            if key:
                existing = self.idempotency.get(f"{tenant}:{key}")
                if existing is not None:
                    if existing[0] != request_hash:
                        return self._error(409, "idempotency_key_reused",
                                           "idempotency key was reused with a different payload",
                                           "idempotency_conflict")
                    return 200, {"results": [{**r, "replayed": True} for r in existing[1]]}
            results = []
            for object_id, normalized in normalized_all:
                store_key = (object_type, object_id)
                action = "updated" if store_key in self.records else "created"
                self.records[store_key] = normalized
                self.writes += 1
                results.append({"object_id": object_id, "action": action, "revision_id": "rev-1", "replayed": False})
            if key:
                self.idempotency[f"{tenant}:{key}"] = (request_hash, results)
        return 200, {"results": results}

    def _validation(self, errors: list[dict[str, Any]]) -> tuple[int, Any]:
        return 422, {"error": {"code": "validation_failed", "message": "batch validation failed",
                               "category": "validation_failed", "request_id": str(uuid.uuid4())},
                     "validation_errors": errors}

    @staticmethod
    def _validate(table: dict[str, dict[str, Any]], record: dict[str, Any]):
        errors: list[dict[str, Any]] = []
        normalized: dict[str, Any] = {}
        for name, value in record.items():
            if name == "object_id":
                continue
            if name in MANAGED_FIELDS:
                errors.append({"field": name, "code": "managed_field", "message": f"field {name} is managed"})
                continue
            spec = table.get(name)
            if spec is None:
                errors.append({"field": name, "code": "unknown_field", "message": f"field {name} is not defined"})
                continue
            ok, coerced = FakeIngestion._value_ok(spec, value)
            if not ok:
                errors.append({"field": name, "code": "invalid_value", "message": f"field {name} is invalid"})
                continue
            normalized[name] = coerced
        object_id = record.get("object_id")
        if "object_id" not in record:
            errors.append({"field": "object_id", "code": "missing_required", "message": "object_id is required"})
            object_id = ""
        elif not isinstance(object_id, str) or not object_id.strip():
            errors.append({"field": "object_id", "code": "invalid_value", "message": "object_id must be a non-empty string"})
            object_id = ""
        else:
            object_id = object_id.strip()
        for name, spec in table.items():
            if name not in normalized and not any(e["field"] == name for e in errors):
                if not spec["nullable"]:
                    errors.append({"field": name, "code": "missing_required",
                                   "message": f"field {name} is required for full writes"})
        return normalized, object_id, errors

    @staticmethod
    def _value_ok(spec: dict[str, Any], value: Any) -> tuple[bool, Any]:
        if value is None:
            return spec["nullable"], None
        kind = spec["type"]
        if "enum" in spec and value not in spec["enum"]:
            return False, None
        if kind == "string":
            return isinstance(value, str), value
        if kind == "int":
            return isinstance(value, int) and not isinstance(value, bool), value
        if kind == "float":
            return isinstance(value, (int, float)) and not isinstance(value, bool), value
        if kind == "bool":
            if isinstance(value, bool):
                return True, value
            if isinstance(value, str) and value.strip().lower() in ("true", "false"):
                return True, value.strip().lower() == "true"
            return False, None
        if kind == "timestamp":
            if not isinstance(value, str) or not RFC3339_RE.match(value):
                return False, None
            return True, datetime.fromisoformat(value.replace("Z", "+00:00"))
        if kind == "ip_address":
            try:
                ipaddress.ip_address(str(value).strip())
            except ValueError:
                return False, None
            return isinstance(value, str), value.strip()
        return False, None

    # --- token endpoint -------------------------------------------------------------------------

    def _token(self, raw: bytes, content_type: str) -> tuple[int, Any]:
        if not content_type.startswith("application/x-www-form-urlencoded"):
            return 400, {"error": "invalid_request"}
        form = dict(urllib.parse.parse_qsl(raw.decode()))
        self.token_requests.append(form)
        if form.get("grant_type") != "client_credentials" or \
                form.get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" or \
                form.get("audience") != "urn:fraud:system" or "ingest:write" not in form.get("scope", "").split():
            return 400, {"error": "invalid_request"}
        try:
            header_b64, claims_b64, signature_b64 = form["client_assertion"].split(".")
            header = json.loads(_b64decode(header_b64))
            claims = json.loads(_b64decode(claims_b64))
            self.client_public_key.verify(_b64decode(signature_b64), f"{header_b64}.{claims_b64}".encode(),
                                          padding.PKCS1v15(), hashes.SHA256())
        except Exception:  # noqa: BLE001 - any failure is an invalid client in this fake
            return 401, {"error": "invalid_client"}
        if header.get("alg") != "RS256" or claims.get("iss") != self.client_id or claims.get("sub") != self.client_id \
                or form.get("client_id") != self.client_id or claims.get("exp", 0) - claims.get("iat", 0) > 60:
            return 401, {"error": "invalid_client"}
        token = f"client-token-{uuid.uuid4()}"
        self.tokens.add(token)
        return 200, {"access_token": token, "token_type": "Bearer", "expires_in": 300}
