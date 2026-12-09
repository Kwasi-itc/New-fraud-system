"""Request-level "api_request" model, traffic generator and scenario-A style rule set.

The rule set resembles scenario A ("API key misuse") of the 28-30 Nov 2026
incident catalogue, restricted to functions the engine supports today:

  A3  distinct key IDs per source IP in 24 h            (aggregator, tier 3)
  A8  invalid-credential responses per IP in 10 min     (aggregator, tier 3)
  A9  key on the compromised-keys list                  (list membership, tier 1)
  A4  key on the revoked-keys list                      (list membership, tier 1)
  --  source IP on the blocked-IP list                  (list membership, tier 1)
  A7  trivial all-zeros key                             (payload only, tier 0)
  slot  one rule whose formula differs between the baseline and candidate
        variants; this is where Phase 1/3 plug in their new tier-1 reads.

All construction here is pure (no I/O) so it can be unit tested.
"""

from __future__ import annotations

import bisect
import copy
import json
import random
import re
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Iterator

OBJECT_TYPE_PREFIX = "api_requests"
COMPROMISED_KEYS_LIST = "bench_compromised_keys"
REVOKED_KEYS_LIST = "bench_revoked_keys"
BLOCKED_IPS_LIST = "bench_blocked_ips"
FAKE_KEY = "00000000000"

API_REQUEST_FIELDS: list[dict[str, Any]] = [
    {"name": "request_id", "data_type": "string", "nullable": False, "is_unique": True},
    {"name": "key_id", "data_type": "string", "nullable": False},
    {"name": "merchant_id", "data_type": "string", "nullable": False},
    {"name": "client_ip", "data_type": "string", "nullable": False},
    {"name": "user_agent", "data_type": "string", "nullable": False},
    {"name": "route", "data_type": "string", "nullable": False},
    {"name": "http_method", "data_type": "string", "nullable": False},
    {"name": "response_status", "data_type": "int", "nullable": False},
    {"name": "auth_result", "data_type": "string", "nullable": False},
    {"name": "environment", "data_type": "string", "nullable": False},
    {"name": "requested_at", "data_type": "timestamp", "nullable": False},
]

# Optional numeric field for statistical-function runs (`--extended-fields`). The Phase 0
# table does not have it, so Phase 0 workloads stay comparable when the option is off.
RESPONSE_BYTES_FIELD: dict[str, Any] = {"name": "response_bytes", "data_type": "int", "nullable": False}


def api_request_fields(extended: bool) -> list[dict[str, Any]]:
    """Field specs of the api_requests table; `extended` adds the numeric `response_bytes`."""
    return [*API_REQUEST_FIELDS, RESPONSE_BYTES_FIELD] if extended else list(API_REQUEST_FIELDS)

ROUTES = [
    "/v2/collections/debit",
    "/v2/payouts/credit",
    "/v2/transactions/status",
    "/v2/accounts/balance",
    "/v2/accounts/name-enquiry",
]
USER_AGENTS = ["yourAppName/1.0", "okhttp/4.12.0", "Java/17.0.9", "curl/8.4.0", "python-requests/2.31.0"]


# --- AST builders (same node shapes as the existing stress harnesses) -------------------------


def field_ref(name: str) -> dict[str, Any]:
    return {"function": "field_ref", "named_children": {"field": {"constant": name}}}


def const(value: Any) -> dict[str, Any]:
    return {"constant": value}


def fn(name: str, *children: dict[str, Any], **named: dict[str, Any]) -> dict[str, Any]:
    node: dict[str, Any] = {"function": name}
    if children:
        node["children"] = list(children)
    if named:
        node["named_children"] = named
    return node


def list_node(*children: dict[str, Any]) -> dict[str, Any]:
    return fn("List", *children)


def filter_node(table: str, field_name: str, operator: str, value: dict[str, Any]) -> dict[str, Any]:
    return fn("Filter", tableName=const(table), fieldName=const(field_name), operator=const(operator), value=value)


def time_add(timestamp: dict[str, Any], duration: str, sign: str = "-") -> dict[str, Any]:
    return fn("TimeAdd", timestampField=timestamp, duration=const(duration), sign=const(sign))


def aggregator(table: str, field_name: str, name: str, *filters: dict[str, Any]) -> dict[str, Any]:
    return fn("Aggregator", tableName=const(table), fieldName=const(field_name), aggregator=const(name), filters=list_node(*filters))


def true_node() -> dict[str, Any]:
    return fn("eq", const(1), const(1))


# --- Rule set -----------------------------------------------------------------------------------


@dataclass(frozen=True)
class RuleSpec:
    stable_id: str
    name: str
    description: str
    score: int
    formula: dict[str, Any]
    tier: int


def scenario_a_rules(object_type: str, slot_formula: dict[str, Any], slot_name: str, slot_score: int) -> list[RuleSpec]:
    """Scenario-A rules plus one variant slot (the Phase 0 shape)."""
    return scenario_a_rules_with_slots(object_type, [(slot_name, slot_score, slot_formula)])


def scenario_a_rules_with_slots(object_type: str, slots: list[tuple[str, int, dict[str, Any]]]) -> list[RuleSpec]:
    """Scenario-A rules plus one or more slot rules (name, score, formula).

    A single slot keeps the Phase 0 stable id `bench_slot`, so the rule-set fingerprint of
    Phase 0 runs is unchanged. `${object_type}` placeholders in slot formulas are replaced
    with the benchmark table name (statistical variants use it in Aggregator nodes).
    """
    if not slots:
        raise ValueError("at least one slot rule is required")
    fixed = _fixed_rules(object_type)
    if len(slots) == 1:
        name, score, formula = slots[0]
        return fixed + [RuleSpec("bench_slot", name, "Variant slot: baseline vs candidate formula.", score,
                                 render_formula(formula, object_type), -1)]
    return fixed + [
        RuleSpec(f"bench_slot_{index}", name, "Variant slot: baseline vs candidate formula.", score,
                 render_formula(formula, object_type), -1)
        for index, (name, score, formula) in enumerate(slots, start=1)
    ]


def render_formula(formula: dict[str, Any], object_type: str) -> dict[str, Any]:
    return substitute(formula, {"object_type": object_type})


def _fixed_rules(object_type: str) -> list[RuleSpec]:
    ip_eq = filter_node(object_type, "client_ip", "=", field_ref("client_ip"))
    last_24h = filter_node(object_type, "requested_at", ">=", time_add(field_ref("requested_at"), "P1D"))
    last_10m = filter_node(object_type, "requested_at", ">=", time_add(field_ref("requested_at"), "PT10M"))
    invalid = filter_node(object_type, "auth_result", "=", const("invalid"))
    return [
        RuleSpec(
            "bench_a3_one_source_many_keys",
            "A3 One source, many keys",
            "COUNT_DISTINCT of key_id from the same client_ip in the last 24 hours is at least 2.",
            100,
            fn("gte", aggregator(object_type, "key_id", "COUNT_DISTINCT", ip_eq, last_24h), const(2)),
            3,
        ),
        RuleSpec(
            "bench_a8_auth_failure_burst",
            "A8 Auth failure burst",
            "COUNT of invalid-credential requests from the same client_ip in the last 10 minutes is at least 5.",
            60,
            fn("gte", aggregator(object_type, "request_id", "COUNT", ip_eq, invalid, last_10m), const(5)),
            3,
        ),
        RuleSpec(
            "bench_a9_compromised_key",
            "A9 Known-compromised key",
            "key_id is on the compromised-keys list.",
            100,
            fn("in_custom_list", list=const(COMPROMISED_KEYS_LIST), value=field_ref("key_id")),
            1,
        ),
        RuleSpec(
            "bench_a4_revoked_key",
            "A4 Revoked key presented",
            "key_id is on the revoked-keys list.",
            40,
            fn("in_custom_list", list=const(REVOKED_KEYS_LIST), value=field_ref("key_id")),
            1,
        ),
        RuleSpec(
            "bench_blocked_ip",
            "Blocked or high-risk IP",
            "client_ip is on the blocked-IP list.",
            30,
            fn("in_custom_list", list=const(BLOCKED_IPS_LIST), value=field_ref("client_ip")),
            1,
        ),
        RuleSpec(
            "bench_a7_fake_key",
            "A7 Fake key",
            "key_id is a trivial all-zeros value.",
            100,
            fn("eq", field_ref("key_id"), const(FAKE_KEY)),
            0,
        ),
    ]


def rule_set_fingerprint_payload(rules: list[RuleSpec]) -> list[dict[str, Any]]:
    return [{"id": r.stable_id, "score": r.score, "formula": r.formula} for r in rules]


# --- Variants -----------------------------------------------------------------------------------

_PLACEHOLDER = re.compile(r"\$\{([a-z_]+)\}")


class VariantError(ValueError):
    pass


@dataclass(frozen=True)
class SeedCall:
    service: str
    method: str
    path: str
    body: Any
    repeat: int
    expected_status: tuple[int, ...]


@dataclass(frozen=True)
class ExplainQuery:
    name: str
    sql: str
    description: str = ""


@dataclass(frozen=True)
class SlotRule:
    name: str
    score: int
    baseline_formula: dict[str, Any]
    candidate_formula: dict[str, Any]


# How each decision of a comparison is requested:
#   inline              POST evaluate with the record's fields; the record is never ingested (Phase 0 shape).
#                       is_novel answers with Te = the decision time (`decision_time` evidence).
#   ingest_then_inline  POST ingest/{type} first (untimed), then POST evaluate with the same object_id and
#                       inline fields. is_novel finds the record's seen-value marker (`record_marker`).
#   stored              POST ingest/{type} first (untimed), then POST evaluate with no fields, so the engine
#                       reads the stored row. Only the evaluate call is timed in the last two modes.
EVALUATION_MODES = ("inline", "ingest_then_inline", "stored")
# Fixtures a variant can require; run_bench refuses to run a variant whose fixtures are not enabled.
FIXTURES = ("extended_fields", "profile", "seen_set", "risk_signals")
# Rule functions whose answers depend on fixture data (decision-engine README, "Statistical rule functions").
FUNCTION_FIXTURES = {
    "risk_signal_score": "risk_signals",
    "has_risk_signal": "risk_signals",
    "profile_stat": "profile",
    "z_score": "profile",
    "percentile_rank": "profile",
    "ratio_to_baseline": "profile",
    "time_of_day_rarity": "profile",
    "is_novel": "seen_set",
}


def functions_in(node: Any) -> set[str]:
    """Every function name used anywhere in an AST formula."""
    found: set[str] = set()
    stack = [node]
    while stack:
        item = stack.pop()
        if isinstance(item, dict):
            if isinstance(item.get("function"), str):
                found.add(item["function"])
            stack.extend(item.get("children", []) or [])
            stack.extend((item.get("named_children") or {}).values())
        elif isinstance(item, list):
            stack.extend(item)
    return found


@dataclass(frozen=True)
class Variant:
    name: str
    description: str
    slots: tuple[SlotRule, ...]
    seed_calls: tuple[SeedCall, ...] = ()
    explain_queries: tuple[ExplainQuery, ...] = ()
    evaluation_mode: str = "inline"
    requires: tuple[str, ...] = ()
    source_path: str | None = None
    raw: dict[str, Any] = field(default_factory=dict)

    # The first slot, for single-slot (Phase 0 shaped) variants.
    @property
    def slot_name(self) -> str:
        return self.slots[0].name

    @property
    def slot_score(self) -> int:
        return self.slots[0].score

    @property
    def baseline_formula(self) -> dict[str, Any]:
        return self.slots[0].baseline_formula

    @property
    def candidate_formula(self) -> dict[str, Any]:
        return self.slots[0].candidate_formula

    def rules(self, object_type: str, arm: str) -> list[RuleSpec]:
        if arm not in ("baseline", "candidate"):
            raise ValueError(f"unknown arm {arm}")
        return scenario_a_rules_with_slots(object_type, [
            (slot.name, slot.score, slot.baseline_formula if arm == "baseline" else slot.candidate_formula)
            for slot in self.slots
        ])


_ALLOWED_SERVICES = {"decision_engine", "ingestion", "data_model"}
_READ_ONLY_SQL = re.compile(r"^\s*(select|with)\b", re.IGNORECASE)


def substitute(value: Any, context: dict[str, str]) -> Any:
    """Replace ${name} placeholders in every string of a JSON value."""
    if isinstance(value, str):
        def repl(match: re.Match[str]) -> str:
            key = match.group(1)
            if key not in context:
                raise VariantError(f"unknown placeholder ${{{key}}}; known: {', '.join(sorted(context))}")
            return context[key]

        return _PLACEHOLDER.sub(repl, value)
    if isinstance(value, list):
        return [substitute(item, context) for item in value]
    if isinstance(value, dict):
        return {key: substitute(item, context) for key, item in value.items()}
    return value


def validate_read_only_sql(name: str, sql: str) -> None:
    """EXPLAIN ANALYZE executes the statement, so only single read-only statements are allowed.

    The runner additionally executes it inside a READ ONLY transaction that is rolled back.
    """
    stripped = sql.strip().rstrip(";")
    if not _READ_ONLY_SQL.match(stripped):
        raise VariantError(f"explain query '{name}' must start with SELECT or WITH")
    if ";" in stripped:
        raise VariantError(f"explain query '{name}' must be a single statement")


def _parse_slot(slot: Any, where: str) -> SlotRule:
    try:
        baseline = slot["baseline_formula"]
        candidate = slot["candidate_formula"]
    except (KeyError, TypeError) as exc:
        raise VariantError(f"{where} is missing required key: {exc}") from exc
    if not isinstance(baseline, dict) or not isinstance(candidate, dict):
        raise VariantError(f"{where} formulas must be AST objects")
    if baseline == candidate:
        raise VariantError(f"{where}: baseline and candidate formulas are identical; the comparison would measure nothing")
    score = int(slot.get("score", 1))
    if score <= 0:
        raise VariantError(f"{where}.score must be positive")
    return SlotRule(str(slot.get("name", "Variant slot")), score, baseline, candidate)


def parse_variant(payload: dict[str, Any], source_path: str | None = None) -> Variant:
    try:
        name = str(payload["name"])
    except (KeyError, TypeError) as exc:
        raise VariantError(f"variant is missing required key: {exc}") from exc
    if not re.fullmatch(r"[a-z0-9_]+", name):
        raise VariantError("variant name must be lower_snake_case")
    if ("slot_rule" in payload) == ("slot_rules" in payload):
        raise VariantError("variant must have exactly one of slot_rule or slot_rules")
    if "slot_rule" in payload:
        slots = [_parse_slot(payload["slot_rule"], "slot_rule")]
    else:
        raw_slots = payload["slot_rules"]
        if not isinstance(raw_slots, list) or not raw_slots or len(raw_slots) > 10:
            raise VariantError("slot_rules must be a list of 1 to 10 slot rules")
        slots = [_parse_slot(item, f"slot_rules[{index}]") for index, item in enumerate(raw_slots)]
        names = [slot.name for slot in slots]
        if len(set(names)) != len(names):
            raise VariantError("slot_rules names must be unique (rule outcomes are reported by name)")
    evaluation_mode = str(payload.get("evaluation_mode", "inline"))
    if evaluation_mode not in EVALUATION_MODES:
        raise VariantError(f"evaluation_mode must be one of {', '.join(EVALUATION_MODES)}")
    requires = tuple(str(item) for item in payload.get("requires", []))
    unknown = sorted(set(requires) - set(FIXTURES))
    if unknown:
        raise VariantError(f"requires: unknown fixtures {unknown}; known: {', '.join(FIXTURES)}")
    used = set().union(*(functions_in(slot.candidate_formula) | functions_in(slot.baseline_formula) for slot in slots))
    needed = sorted({fixture for function, fixture in FUNCTION_FIXTURES.items() if function in used} - set(requires))
    if needed:
        raise VariantError(f"the formulas call functions whose data comes from fixtures {needed}; add them to requires, "
                           "otherwise every such rule is skipped on a null operand and the comparison measures nothing")
    seeds: list[SeedCall] = []
    for index, item in enumerate(payload.get("seed_calls", [])):
        service = item.get("service")
        if service not in _ALLOWED_SERVICES:
            raise VariantError(f"seed_calls[{index}].service must be one of {sorted(_ALLOWED_SERVICES)}")
        method = str(item.get("method", "POST")).upper()
        if method not in {"POST", "PUT"}:
            raise VariantError(f"seed_calls[{index}].method must be POST or PUT")
        path = str(item.get("path", ""))
        if not path.startswith("/v1/tenants/${tenant_id}/"):
            raise VariantError(f"seed_calls[{index}].path must be tenant scoped and start with /v1/tenants/${{tenant_id}}/")
        repeat = int(item.get("repeat", 1))
        if repeat <= 0 or repeat > 100_000:
            raise VariantError(f"seed_calls[{index}].repeat must be in 1..100000")
        expected = tuple(int(code) for code in item.get("expected_status", [200, 201]))
        seeds.append(SeedCall(service, method, path, item.get("body"), repeat, expected))
    explains: list[ExplainQuery] = []
    for index, item in enumerate(payload.get("explain_queries", [])):
        query = ExplainQuery(str(item["name"]), str(item["sql"]), str(item.get("description", "")))
        validate_read_only_sql(query.name, query.sql)
        explains.append(query)
    return Variant(
        name=name,
        description=str(payload.get("description", "")),
        slots=tuple(slots),
        seed_calls=tuple(seeds),
        explain_queries=tuple(explains),
        evaluation_mode=evaluation_mode,
        requires=requires,
        source_path=source_path,
        raw=copy.deepcopy(payload),
    )


def load_variant(path: str | Path) -> Variant:
    file_path = Path(path)
    try:
        payload = json.loads(file_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise VariantError(f"cannot read variant file {file_path}: {exc}") from exc
    return parse_variant(payload, str(file_path))


# --- Named SQL for EXPLAIN (mirrors the engine's direct-DB aggregate SQL shape) ------------------


def builtin_explain_queries() -> list[ExplainQuery]:
    """SQL shapes the engine issues for this rule set.

    Aggregates follow internal/store/postgres/tenant_data_reader.go (AggregateRecords);
    list membership follows platform_repository.go (Contains). Literal placeholders are
    filled by the runner with quoted values: {table}, {tenant_id}, {ip}, {key_id}, {since_24h},
    {since_10m}.
    """
    return [
        ExplainQuery(
            "a3_distinct_keys_per_ip_24h",
            'SELECT COUNT(DISTINCT "key_id") FROM {table} WHERE ("client_ip" = {ip}) AND ("requested_at" >= {since_24h})',
            "Scenario A3 aggregate.",
        ),
        ExplainQuery(
            "a8_invalid_auth_per_ip_10m",
            'SELECT COUNT("request_id") FROM {table} WHERE ("client_ip" = {ip}) AND ("auth_result" = \'invalid\') AND ("requested_at" >= {since_10m})',
            "Scenario A8 aggregate.",
        ),
        ExplainQuery(
            "list_membership_key",
            "SELECT EXISTS(SELECT 1 FROM core.custom_list_entries WHERE tenant_id = {tenant_id} AND list_name = '"
            + COMPROMISED_KEYS_LIST
            + "' AND value = {key_id})",
            "Tier-1 custom-list read (A9).",
        ),
    ]


# --- Traffic generator --------------------------------------------------------------------------


def iso_utc(value: datetime) -> str:
    return value.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


@dataclass
class TrafficModel:
    """Deterministic synthetic API-request traffic.

    Keys follow a Zipf-like popularity so a few keys (and their home IPs) are hot,
    which exercises aggregate cost on busy entities. Each key has two unique home
    IPs. A small fraction of requests comes from a shared attacker IP pool that
    presents several keys, which is what A3 detects.
    """

    seed: int
    keys: int
    attacker_ips: int = 20
    attack_fraction: float = 0.01
    invalid_auth_fraction: float = 0.02
    denied_fraction: float = 0.03
    zipf_exponent: float = 1.1
    # Adds `response_bytes` (see RESPONSE_BYTES_FIELD). Off by default so the random stream, and
    # therefore the Phase 0 traffic, is unchanged.
    extended_fields: bool = False
    _rng: random.Random = field(init=False, repr=False)
    _cumulative: list[float] = field(init=False, repr=False)

    def __post_init__(self) -> None:
        if self.keys <= 0:
            raise ValueError("keys must be positive")
        if not 0.0 <= self.attack_fraction <= 1.0:
            raise ValueError("attack_fraction must be within [0, 1]")
        self._rng = random.Random(self.seed)
        total = 0.0
        self._cumulative = []
        for rank in range(1, self.keys + 1):
            total += 1.0 / (rank ** self.zipf_exponent)
            self._cumulative.append(total)

    def key_id(self, index: int) -> str:
        return f"{71000000000 + index:011d}"

    def merchant_id(self, index: int) -> str:
        return f"merchant_{index:05d}"

    def home_ip(self, index: int, which: int) -> str:
        n = index * 2 + which
        return f"10.{(n >> 16) & 255}.{(n >> 8) & 255}.{n & 255}"

    def attacker_ip(self, index: int) -> str:
        return f"198.51.{index // 256}.{index % 256}"

    def pick_key(self) -> int:
        point = self._rng.random() * self._cumulative[-1]
        return min(bisect.bisect_left(self._cumulative, point), self.keys - 1)

    def record(self, object_id: str, at: datetime) -> dict[str, Any]:
        rng = self._rng
        key_index = self.pick_key()
        if self.attacker_ips > 0 and rng.random() < self.attack_fraction:
            client_ip = self.attacker_ip(rng.randrange(self.attacker_ips))
            user_agent = "curl/8.4.0"
        else:
            client_ip = self.home_ip(key_index, rng.randrange(2))
            user_agent = USER_AGENTS[key_index % 3]
        roll = rng.random()
        if roll < self.invalid_auth_fraction:
            auth_result, status = "invalid", 401
        elif roll < self.invalid_auth_fraction + self.denied_fraction:
            auth_result, status = "denied", 403
        else:
            auth_result, status = "ok", 200
        route = ROUTES[rng.randrange(len(ROUTES))]
        record = {
            "object_id": object_id,
            "request_id": object_id,
            "key_id": self.key_id(key_index),
            "merchant_id": self.merchant_id(key_index),
            "client_ip": client_ip,
            "user_agent": user_agent,
            "route": route,
            "http_method": "GET" if "status" in route or "balance" in route else "POST",
            "response_status": status,
            "auth_result": auth_result,
            "environment": "prod",
            "requested_at": iso_utc(at),
        }
        if self.extended_fields:
            record["response_bytes"] = self.response_bytes(key_index)
        return record

    def typical_response_bytes(self, key_index: int) -> int:
        """Per-key typical response size, so each key has its own baseline (200..5199 bytes)."""
        return 200 + (key_index * 7919) % 5000

    def response_bytes(self, key_index: int) -> int:
        """Log-normal spread around the key's typical size; about 0.5% of requests are 20x outliers."""
        size = self.typical_response_bytes(key_index) * self._rng.lognormvariate(0.0, 0.35)
        if self._rng.random() < 0.005:
            size *= 20
        return max(1, int(size))

    def history(self, run_id: str, rows: int, now: datetime, span: timedelta) -> Iterator[dict[str, Any]]:
        """Historic rows spread uniformly over [now - span, now - 1 minute]."""
        if rows < 0:
            raise ValueError("rows must be non-negative")
        span_seconds = max(span.total_seconds() - 60.0, 1.0)
        for index in range(rows):
            offset = 60.0 + self._rng.random() * span_seconds
            yield self.record(f"hist_{run_id}_{index}", now - timedelta(seconds=offset))

    def sample_entities(self, count: int) -> list[dict[str, str]]:
        """Representative (hot, median, cold) key/IP samples for EXPLAIN capture."""
        picks = sorted({0, self.keys // 2, self.keys - 1})[:count]
        samples = [{"label": f"key_rank_{index + 1}", "key_id": self.key_id(index), "ip": self.home_ip(index, 0)} for index in picks]
        if self.attacker_ips > 0:
            samples.append({"label": "attacker_ip", "key_id": self.key_id(0), "ip": self.attacker_ip(0)})
        return samples
