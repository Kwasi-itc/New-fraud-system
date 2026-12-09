"""The fake ingestion service answers with the shapes of the real ingestion OpenAPI document.

Reads backend/ingestion-service/internal/httpapi/openapi.yaml, checks the batch
route and its documented statuses, and validates every response body the fake
produced in an end-to-end run against the documented component schemas.
"""
import json
from pathlib import Path
import urllib.error
import urllib.request

import jsonschema
import pytest
import yaml

from conftest import ROOT
from test_integration import PERIOD, run

OPENAPI = ROOT.parents[1] / "backend" / "ingestion-service" / "internal" / "httpapi" / "openapi.yaml"
BATCH_PATH = "/v1/tenants/{tenantId}/ingest/{objectType}/batch"


@pytest.fixture(scope="module")
def spec():
    if not OPENAPI.exists():
        pytest.skip("ingestion OpenAPI document not found (tool copied out of the repository)")
    return yaml.safe_load(Path(OPENAPI).read_text("utf-8"))


def resolve(node, spec):
    if isinstance(node, dict):
        if "$ref" in node:
            target = spec
            for part in node["$ref"].lstrip("#/").split("/"):
                target = target[part]
            return resolve(target, spec)
        return {k: resolve(v, spec) for k, v in node.items()}
    if isinstance(node, list):
        return [resolve(v, spec) for v in node]
    return node


def response_schema(spec, status):
    operation = spec["paths"][BATCH_PATH]["post"]
    response = resolve(operation["responses"][str(status)], spec)
    return response["content"]["application/json"]["schema"]


def test_batch_route_documents_the_statuses_the_loader_handles(spec):
    operation = spec["paths"][BATCH_PATH]["post"]
    assert {"200", "400", "409", "422"} <= set(operation["responses"])
    body = resolve(operation["requestBody"], spec)["content"]["application/json"]["schema"]
    assert body["type"] == "array" and body["items"]["type"] == "object"
    result = resolve(spec["components"]["schemas"]["IngestResult"], spec)
    assert set(result["required"]) == {"object_id", "action", "revision_id"}
    assert result["properties"]["action"]["enum"] == ["created", "updated"]


def test_fake_responses_match_openapi(spec, fake, key_dir, tmp_path):
    fake.tables["api_requests"] = {**fake.tables["api_requests"],
                                   "route": {"type": "string", "nullable": False, "enum": ["/v2/collections/debit"]}}
    run(fake, key_dir, tmp_path, *PERIOD, "--batch-size", "3")
    # A reused key with a different payload (409) and a malformed body (400), straight at the fake.
    fake.idempotency[f"{fake.tenant_id}:fixed"] = ("other-hash", [])
    valid = {"object_id": "x", "request_id": "x", "key_id": "k", "merchant_id": "merchant-a", "client_ip": "p_x",
             "user_agent": "-", "route": "/v2/collections/debit", "http_method": "POST", "response_status": 200,
             "auth_result": "success", "environment": "test", "requested_at": "2026-11-27T00:00:00Z"}
    url = f"{fake.base_url}/v1/tenants/{fake.tenant_id}/ingest/api_requests/batch"
    for data, headers in ((b"{}", {}), (json.dumps([valid]).encode(), {"Idempotency-Key": "fixed"})):
        request = urllib.request.Request(url, data=data, method="POST", headers={
            "Authorization": "Bearer static-test-token", "Content-Type": "application/json", **headers})
        try:
            urllib.request.urlopen(request, timeout=5).read()
        except urllib.error.HTTPError:
            pass
    statuses = {status for status, _ in fake.responses}
    assert {200, 400, 409, 422} <= statuses
    checked = 0
    for status, body in fake.responses:
        if status in (200, 400, 409, 422):
            jsonschema.validate(body, response_schema(spec, status))
            checked += 1
    assert checked == len([s for s, _ in fake.responses if s in (200, 400, 409, 422)]) and checked >= 3
