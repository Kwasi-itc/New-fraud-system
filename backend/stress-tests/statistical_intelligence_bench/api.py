"""HTTP client for the data-model, ingestion and decision-engine services.

Uses the same public endpoints and request shapes as the existing stress
harnesses (decision_throughput_limit.py, demo_full_fraud_scenario_catalog.py).
"""

from __future__ import annotations

import asyncio
import re
import shlex
import subprocess
import time
import uuid
from dataclasses import dataclass, field
from typing import Any, Callable, Iterable

import httpx

from scenario_a import (
    BLOCKED_IPS_LIST,
    COMPROMISED_KEYS_LIST,
    OBJECT_TYPE_PREFIX,
    REVOKED_KEYS_LIST,
    RuleSpec,
    SeedCall,
    api_request_fields,
    substitute,
    true_node,
)


class ApiError(RuntimeError):
    def __init__(self, category: str, message: str) -> None:
        super().__init__(message)
        self.category = category


@dataclass
class ServiceUrls:
    data_model: str
    ingestion: str
    decision_engine: str


@dataclass
class EvaluationOutcome:
    rule_outcomes: dict[str, str] = field(default_factory=dict)
    decision_outcome: str | None = None
    # Set when only part of an operation is the measured latency (stored mode times evaluate, not
    # the ingest that precedes it). None means the whole operation is timed by the caller.
    elapsed_ms: float | None = None
    # "<detail key>=<value>" -> count for the evidence details listed in EVIDENCE_DETAIL_KEYS.
    evidence: dict[str, int] = field(default_factory=dict)


# Evidence details worth counting per decision: which Te source is_novel used, and why a function
# answered null. They prove which code path a measurement exercised. Under evaluation semantics v3
# operators with a null operand also record null_reason=null_operand, so those are counted as well.
EVIDENCE_DETAIL_KEYS = ("trigger_time_source", "null_reason")

# Evidence keys "skipped[<rule name>]=<cause>" count the skipped executions of each rule by the
# null_reason the engine stored for them. Under evaluation semantics v3 (every new draft; see the
# decision-engine README "Rule evaluation semantics") a comparison with a null operand is null, so a
# statistical rule on missing history is recorded `skipped`, with the evaluated part of the tree and
# `details.null_reason` on the null nodes. <cause> is "<function>:<null_reason>" for each node whose
# own reason is not `null_operand` (the origin of the null), sorted and joined with "+"; if the tree
# has none, the "(<function> <reason>)" suffix of `skip_reason`; otherwise "unattributed".
SKIPPED_EVIDENCE_PREFIX = "skipped["
UNATTRIBUTED_SKIP = "unattributed"

# Written by harness versions before evaluation-semantics v3 (under v1/v2 a comparison with a null
# operand answered false, so the harness counted each statistical call's return_value instead). No
# longer produced; bench_core still reads these keys from old result files.
LEGACY_RESULT_EVIDENCE_PREFIX = "result["

_SKIP_REASON_CAUSE = re.compile(r"\((?P<function>[A-Za-z_][A-Za-z0-9_]*) (?P<reason>[a-z_][a-z0-9_]*)\)\s*$")


def skipped_evidence_key(rule_name: str, cause: str) -> str:
    return f"{SKIPPED_EVIDENCE_PREFIX}{rule_name}]={cause}"


def skip_cause(execution: dict[str, Any]) -> str:
    """The stored origin of a skipped execution's null (see SKIPPED_EVIDENCE_PREFIX)."""
    causes: set[str] = set()
    stack: list[Any] = [execution.get("evaluation")]
    while stack:
        node = stack.pop()
        if isinstance(node, dict):
            details = node.get("details")
            reason = details.get("null_reason") if isinstance(details, dict) else None
            if isinstance(reason, str) and reason and reason != "null_operand":
                causes.add(f"{node.get('function') or '?'}:{reason}")
            stack.extend(value for value in node.values() if isinstance(value, (dict, list)))
        elif isinstance(node, list):
            stack.extend(node)
    if causes:
        return "+".join(sorted(causes))
    match = _SKIP_REASON_CAUSE.search(str(execution.get("skip_reason") or ""))
    if match:
        return f"{match['function']}:{match['reason']}"
    return UNATTRIBUTED_SKIP


def _collect_rule_outcomes(payload: Any, sink: dict[str, str], evidence: dict[str, int] | None = None) -> str | None:
    """Walk an evaluation envelope and collect rule_name -> outcome; return the decision outcome.

    When `evidence` is given, every `details` object's EVIDENCE_DETAIL_KEYS values are counted too,
    and so is each skipped execution's stored null cause under its rule's name.
    """
    decision_outcome = None
    stack = [payload]
    while stack:
        node = stack.pop()
        if isinstance(node, dict):
            details = node.get("details")
            if evidence is not None and isinstance(details, dict):
                for key in EVIDENCE_DETAIL_KEYS:
                    if key in details and details[key] is not None:
                        label = f"{key}={details[key]}"
                        evidence[label] = evidence.get(label, 0) + 1
            for item in node.get("rule_executions", []) or []:
                if isinstance(item, dict) and "rule_name" in item:
                    sink[str(item["rule_name"])] = str(item.get("outcome"))
                    if evidence is not None and item.get("outcome") == "skipped":
                        label = skipped_evidence_key(str(item["rule_name"]), skip_cause(item))
                        evidence[label] = evidence.get(label, 0) + 1
            decision = node.get("decision")
            if isinstance(decision, dict) and decision.get("outcome") and decision_outcome is None:
                decision_outcome = str(decision["outcome"])
            stack.extend(value for value in node.values() if isinstance(value, (dict, list)))
        elif isinstance(node, list):
            stack.extend(node)
    return decision_outcome


def _first_id(payload: Any) -> str:
    """The id of a created resource, whether returned bare or under a single wrapper key."""
    if isinstance(payload, dict):
        if isinstance(payload.get("id"), str):
            return payload["id"]
        wrapped = [value for value in payload.values() if isinstance(value, dict) and isinstance(value.get("id"), str)]
        if len(wrapped) == 1:
            return wrapped[0]["id"]
    raise ApiError("unexpected_response", f"cannot find the created resource id in {str(payload)[:300]}")


class TokenProvider:
    """Supplies bearer tokens by principal kind.

    Kinds: "admin" (control-plane service token, tenantless), "admin_tenant" (same identity bound to the
    tenant, for /tenants/{id}/provision), "human" (tenant user; needed by authoring routes) and "client"
    (tenant API client; used on the measured hot path, as merchant integrations would).

    With a static token every kind gets the same token. With a token command, `<command> KIND TENANT`
    is run and its stdout cached; human/service tokens live 60 s, so they are refreshed after 40 s.
    """

    REFRESH_S = {"admin": 40.0, "admin_tenant": 40.0, "human": 40.0, "client": 50 * 60.0}

    def __init__(self, static_token: str | None, token_command: str | None, setup_command: str | None) -> None:
        if static_token and token_command:
            raise ValueError("use either a static token or a token command, not both")
        self.static_token = static_token
        self.token_command = shlex.split(token_command) if token_command else None
        self.setup_command = shlex.split(setup_command) if setup_command else None
        self._cache: dict[tuple[str, str], tuple[str, float]] = {}
        self._lock = asyncio.Lock()

    @property
    def mode(self) -> str:
        return "token_command" if self.token_command else ("static_token" if self.static_token else "none")

    async def headers(self, kind: str, tenant: str) -> dict[str, str]:
        if self.static_token:
            return {"Authorization": f"Bearer {self.static_token}"}
        if not self.token_command:
            return {}
        cache_tenant = "-" if kind == "admin" else tenant
        key = (kind, cache_tenant)
        cached = self._cache.get(key)
        if cached and time.monotonic() - cached[1] < self.REFRESH_S[kind]:
            return {"Authorization": f"Bearer {cached[0]}"}
        async with self._lock:
            cached = self._cache.get(key)
            if cached and time.monotonic() - cached[1] < self.REFRESH_S[kind]:
                return {"Authorization": f"Bearer {cached[0]}"}
            command_kind = "admin" if kind == "admin_tenant" else kind
            token = (await asyncio.to_thread(self._run, [*self.token_command, command_kind, cache_tenant])).strip()
            if not token:
                raise ApiError("token_command", f"token command returned nothing for {kind}")
            self._cache[key] = (token, time.monotonic())
            return {"Authorization": f"Bearer {token}"}

    async def setup_tenant(self, tenant: str) -> None:
        if self.setup_command:
            await asyncio.to_thread(self._run, [*self.setup_command, tenant])

    @staticmethod
    def _run(argv: list[str]) -> str:
        result = subprocess.run(argv, capture_output=True, text=True, timeout=60, check=False)
        if result.returncode != 0:
            raise ApiError("token_command", f"{argv[0]} failed ({result.returncode}): {result.stderr.strip()[:500]}")
        return result.stdout


class BenchApi:
    def __init__(self, urls: ServiceUrls, tokens: TokenProvider, timeout_s: float, max_connections: int) -> None:
        headers: dict[str, str] = {}
        self.tokens = tokens
        limits = httpx.Limits(max_connections=max_connections, max_keepalive_connections=max_connections)
        timeout = httpx.Timeout(timeout_s)
        self.urls = urls
        self.data_model = httpx.AsyncClient(base_url=urls.data_model, headers=headers, timeout=timeout, limits=limits)
        self.ingestion = httpx.AsyncClient(base_url=urls.ingestion, headers=headers, timeout=timeout, limits=limits)
        self.decision_engine = httpx.AsyncClient(base_url=urls.decision_engine, headers=headers, timeout=timeout, limits=limits)
        self.tenant_id = ""
        self.object_type = ""
        self.table_id = ""
        # scenario id -> `evaluation_semantics` of the published iteration (None when the response
        # did not carry it). Skipped counts mean "null on missing data" only under v3.
        self.evaluation_semantics: dict[str, str | None] = {}

    async def close(self) -> None:
        await asyncio.gather(self.data_model.aclose(), self.ingestion.aclose(), self.decision_engine.aclose())

    def client(self, service: str) -> httpx.AsyncClient:
        return {"data_model": self.data_model, "ingestion": self.ingestion, "decision_engine": self.decision_engine}[service]

    async def request(self, client: httpx.AsyncClient, method: str, path: str, expected: Iterable[int],
                      auth: str = "human", **kwargs: Any) -> Any:
        kwargs["headers"] = await self.tokens.headers(auth, self.tenant_id)
        try:
            response = await client.request(method, path, **kwargs)
        except httpx.TimeoutException as exc:
            raise ApiError("timeout", f"{method} {path}: {exc!r}") from exc
        except httpx.HTTPError as exc:
            raise ApiError(f"transport_{type(exc).__name__}", f"{method} {path}: {exc!r}") from exc
        if response.status_code not in set(expected):
            raise ApiError(f"http_{response.status_code}", f"{method} {path} -> {response.status_code}: {response.text[:800]}")
        return response.json() if response.content else {}

    # --- readiness and binding -------------------------------------------------------------

    async def wait_ready(self, timeout_s: float = 60.0) -> None:
        for name, client in (("data-model", self.data_model), ("ingestion", self.ingestion), ("decision-engine", self.decision_engine)):
            deadline = time.monotonic() + timeout_s
            last = "no response"
            while True:
                try:
                    response = await client.get("/readyz")
                    if response.status_code == 200:
                        break
                    last = f"status {response.status_code}"
                except httpx.HTTPError as exc:
                    last = repr(exc)
                if time.monotonic() > deadline:
                    raise ApiError("not_ready", f"{name} not ready at {client.base_url}: {last}")
                await asyncio.sleep(0.5)

    async def list_tenant_ids(self) -> list[str]:
        payload = await self.request(self.data_model, "GET", "/v1/tenants", {200}, auth="admin")
        return [str(item["id"]) for item in payload.get("tenants", [])]

    # --- bootstrap ---------------------------------------------------------------------------

    async def create_tenant(self, label: str) -> str:
        tenant = (await self.request(self.data_model, "POST", "/v1/tenants", {201}, auth="admin",
                                     json={"name": f"si_bench_{label}", "external_key": f"si-bench-{label}-{uuid.uuid4().hex[:8]}"}))["tenant"]
        self.tenant_id = tenant["id"]
        await self.request(self.data_model, "POST", f"/v1/tenants/{self.tenant_id}/provision", {200, 409}, auth="admin_tenant")
        await self.tokens.setup_tenant(self.tenant_id)
        return self.tenant_id

    async def create_api_request_table(self, extended_fields: bool = False) -> str:
        table = (await self.request(self.data_model, "POST", f"/v1/tenants/{self.tenant_id}/tables", {201}, json={
            "name": f"{OBJECT_TYPE_PREFIX}_{uuid.uuid4().hex[:8]}",
            "description": "Statistical-intelligence benchmark: one row per merchant API request",
            "alias": "API Requests",
            "semantic_type": "entity",
        }))["table"]
        self.table_id = table["id"]
        self.object_type = table["name"]
        for spec in api_request_fields(extended_fields):
            await self.request(self.data_model, "POST", f"/v1/tables/{self.table_id}/fields", {201}, json=spec)
        return self.object_type

    async def create_custom_list(self, name: str, kind: str, values: list[str], concurrency: int = 16) -> None:
        created = (await self.request(self.decision_engine, "POST", f"/v1/tenants/{self.tenant_id}/platform/custom-lists", {201},
                                      json={"name": name, "description": "statistical-intelligence benchmark list", "kind": kind}))["custom_list"]
        path = f"/v1/tenants/{self.tenant_id}/platform/custom-lists/{created['id']}/entries"
        semaphore = asyncio.Semaphore(concurrency)

        async def add(value: str) -> None:
            async with semaphore:
                await self.request(self.decision_engine, "POST", path, {201}, json={"value": value})

        await asyncio.gather(*(add(value) for value in values))

    async def seed_lists(self, compromised: list[str], revoked: list[str], blocked_ips: list[str]) -> None:
        await self.create_custom_list(COMPROMISED_KEYS_LIST, "string", compromised)
        await self.create_custom_list(REVOKED_KEYS_LIST, "string", revoked)
        await self.create_custom_list(BLOCKED_IPS_LIST, "ip", blocked_ips)

    async def run_seed_calls(self, calls: tuple[SeedCall, ...], context_for: Callable[[int], dict[str, str]],
                             concurrency: int = 16) -> int:
        """Execute variant seed calls; ${...} placeholders come from context_for(index)."""
        semaphore = asyncio.Semaphore(concurrency)
        done = 0

        async def one(call: SeedCall, index: int) -> None:
            nonlocal done
            local = context_for(index)
            async with semaphore:
                await self.request(self.client(call.service), call.method, substitute(call.path, local), call.expected_status,
                                   json=substitute(call.body, local))
            done += 1

        for call in calls:
            await asyncio.gather(*(one(call, index) for index in range(call.repeat)))
        return done

    async def publish_scenario(self, name: str, rules: list[RuleSpec]) -> str:
        tenant = self.tenant_id
        scenario = (await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios", {201},
                                       json={"name": name, "trigger_object_type": self.object_type}))["scenario"]
        sid = scenario["id"]
        iteration = (await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios/{sid}/iterations", {201}))["iteration"]
        iid = iteration["id"]
        semantics = iteration.get("evaluation_semantics")
        self.evaluation_semantics[sid] = str(semantics) if semantics else None
        base = f"/v1/tenants/{tenant}/scenarios/{sid}/iterations/{iid}"
        await self.request(self.decision_engine, "PUT", base, {200}, json={
            "trigger_formula": true_node(),
            "score_review_threshold": 30,
            "score_block_and_review_threshold": 60,
            "score_decline_threshold": 100,
            "schedule": "",
        })
        for order, rule in enumerate(rules, start=1):
            await self.request(self.decision_engine, "POST", f"{base}/rules", {201}, json={
                "display_order": order,
                "name": rule.name,
                "description": rule.description,
                "formula": rule.formula,
                "score_modifier": rule.score,
                "rule_group": "si_bench_scenario_a",
                "stable_rule_id": rule.stable_id,
            })
        validation = await self.request(self.decision_engine, "POST", f"{base}/validate", {200})
        if validation.get("validation", {}).get("valid") is not True:
            raise ApiError("validation_failed", f"scenario '{name}' failed validation: {validation}")
        await self.request(self.decision_engine, "POST", f"{base}/commit", {200})
        await self._prepare_publication(sid, iid)
        await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios/{sid}/publications", {200},
                           json={"action": "publish", "iteration_id": iid})
        return sid

    async def publish_seeder_scenario(self, name: str, trigger: dict[str, Any], actions: list[dict[str, Any]]) -> str:
        """Publish a scenario with one always-true rule and one structured workflow rule carrying `actions`.

        Used to write risk signals: the engine writes `set_risk_signal` rows only from workflow actions
        inside the decision transaction.
        """
        tenant = self.tenant_id
        scenario = (await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios", {201},
                                       json={"name": name, "trigger_object_type": self.object_type}))["scenario"]
        sid = scenario["id"]
        rule = await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios/{sid}/workflow-rules", {201},
                                  json={"name": f"{name}_signals", "fallthrough": True})
        rule_id = _first_id(rule)
        base = f"/v1/tenants/{tenant}/scenarios/{sid}/workflow-rules/{rule_id}"
        await self.request(self.decision_engine, "POST", f"{base}/conditions", {201}, json={"function": "always", "params": None})
        for action in actions:
            await self.request(self.decision_engine, "POST", f"{base}/actions", {201}, json=action)
        iteration = (await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios/{sid}/iterations", {201}))["iteration"]
        iid = iteration["id"]
        it_base = f"/v1/tenants/{tenant}/scenarios/{sid}/iterations/{iid}"
        await self.request(self.decision_engine, "PUT", it_base, {200}, json={
            "trigger_formula": trigger, "score_review_threshold": 30, "score_block_and_review_threshold": 60,
            "score_decline_threshold": 100, "schedule": ""})
        await self.request(self.decision_engine, "POST", f"{it_base}/rules", {201}, json={
            "display_order": 1, "name": "Seeder always", "description": "Always true; the workflow writes the signals.",
            "formula": trigger, "score_modifier": 1, "rule_group": "si_bench_seeder", "stable_rule_id": "si_bench_seeder_always"})
        validation = await self.request(self.decision_engine, "POST", f"{it_base}/validate", {200})
        if validation.get("validation", {}).get("valid") is not True:
            raise ApiError("validation_failed", f"seeder scenario '{name}' failed validation: {validation}")
        await self.request(self.decision_engine, "POST", f"{it_base}/commit", {200})
        await self._prepare_publication(sid, iid)
        await self.request(self.decision_engine, "POST", f"/v1/tenants/{tenant}/scenarios/{sid}/publications", {200},
                           json={"action": "publish", "iteration_id": iid})
        return sid

    async def create_profile(self, body: dict[str, Any]) -> Any:
        return await self.request(self.ingestion, "POST", f"/v1/tenants/{self.tenant_id}/profiles", {201}, json=body)

    async def create_seen_value_set(self, body: dict[str, Any]) -> Any:
        return await self.request(self.ingestion, "POST", f"/v1/tenants/{self.tenant_id}/seen-value-sets", {201}, json=body)

    async def _prepare_publication(self, scenario_id: str, iteration_id: str, timeout_s: float = 600.0) -> None:
        path = f"/v1/tenants/{self.tenant_id}/scenarios/{scenario_id}/publications/preparation"

        async def status() -> dict[str, Any]:
            payload = await self.request(self.decision_engine, "GET", path, {200}, params={"iteration_id": iteration_id})
            return payload.get("preparation", payload)

        current = await status()
        if current.get("preparation_finished") is True and current.get("preparation_required") is not True:
            return
        await self.request(self.decision_engine, "POST", path, {202}, json={"iteration_id": iteration_id})
        deadline = time.monotonic() + timeout_s
        while time.monotonic() < deadline:
            current = await status()
            if current.get("preparation_finished") is True and current.get("preparation_required") is not True:
                return
            await asyncio.sleep(1.0)
        raise ApiError("preparation_timeout", f"publication preparation for {scenario_id} did not finish in {timeout_s}s "
                                              "(is the data-model index worker running?)")

    # --- hot path operations -------------------------------------------------------------------

    async def ingest_batch(self, rows: list[dict[str, Any]]) -> int:
        payload = await self.request(self.ingestion, "POST", f"/v1/tenants/{self.tenant_id}/ingest/{self.object_type}/batch", {200},
                                     auth="client", json=rows)
        accepted = len(payload.get("results", []))
        if accepted != len(rows):
            raise ApiError("partial_batch", f"batch returned {accepted} results for {len(rows)} rows")
        return accepted

    async def ingest_one(self, row: dict[str, Any]) -> int:
        response = await self._raw(self.ingestion, "POST", f"/v1/tenants/{self.tenant_id}/ingest/{self.object_type}",
                                   json=row, headers=await self.tokens.headers("client", self.tenant_id))
        if response.status_code not in (200, 202):
            raise ApiError(f"http_{response.status_code}", f"ingest -> {response.status_code}: {response.text[:500]}")
        return response.status_code

    async def evaluate(self, scenario_id: str, row: dict[str, Any]) -> EvaluationOutcome:
        payload = await self.request(self.decision_engine, "POST", f"/v1/tenants/{self.tenant_id}/scenarios/{scenario_id}/evaluate", {200},
                                     auth="client", json={"object_id": row["object_id"], "object_type": self.object_type, "fields": row})
        outcome = EvaluationOutcome()
        outcome.decision_outcome = _collect_rule_outcomes(payload, outcome.rule_outcomes, outcome.evidence)
        return outcome

    async def evaluate_stored(self, scenario_id: str, object_id: str) -> EvaluationOutcome:
        """Evaluate a record already ingested: no `fields`, so the engine reads the stored row."""
        payload = await self.request(self.decision_engine, "POST", f"/v1/tenants/{self.tenant_id}/scenarios/{scenario_id}/evaluate", {200},
                                     auth="client", json={"object_id": object_id, "object_type": self.object_type})
        outcome = EvaluationOutcome()
        outcome.decision_outcome = _collect_rule_outcomes(payload, outcome.rule_outcomes, outcome.evidence)
        return outcome

    async def runtime_metrics(self) -> Any:
        return await self.request(self.decision_engine, "GET", "/v1/admin/runtime-metrics", {200})

    async def _raw(self, client: httpx.AsyncClient, method: str, path: str, **kwargs: Any) -> httpx.Response:
        try:
            return await client.request(method, path, **kwargs)
        except httpx.TimeoutException as exc:
            raise ApiError("timeout", f"{method} {path}: {exc!r}") from exc
        except httpx.HTTPError as exc:
            raise ApiError(f"transport_{type(exc).__name__}", f"{method} {path}: {exc!r}") from exc
