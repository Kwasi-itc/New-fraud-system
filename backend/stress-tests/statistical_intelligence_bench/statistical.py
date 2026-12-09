"""Fixtures for the statistical rule functions (Phase 3 measurements).

Everything is created through the services' public APIs, as a tenant would:

  profile        POST ingestion /profiles: `si_bench_key_bytes`, entity `key_id`, time `requested_at`,
                 value `response_bytes` (needs `--extended-fields`). Becomes `ready` after the rollup
                 worker's backfill; rows appear after the profile refresh job runs.
  seen_set       POST ingestion /seen-value-sets: `si_bench_key_ips`, entity `key_id`, value `client_ip`.
                 Created before history is seeded so sightings of the history are recorded.
  risk_signals   A seeder scenario with a structured workflow rule (condition `always`, two
                 `set_risk_signal` actions). Evaluating one synthetic request on it writes one `ip`
                 signal and one `api_key` signal, inside the decision transaction. The engine offers no
                 other way to create risk signals.

Request bodies and subject selection are pure functions so they can be unit tested. Readiness is
observed with read-only SQL on the definition and row views (db.BenchDatabase).
"""

from __future__ import annotations

import asyncio
import time
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Any, Awaitable, Callable

from scenario_a import TrafficModel, true_node

PROFILE_NAME = "si_bench_key_bytes"
SEEN_SET_NAME = "si_bench_key_ips"
IP_SIGNAL = {"subject_type": "ip", "subject_field": "client_ip", "signal": "si_bench_declined", "weight": 40}
KEY_SIGNAL = {"subject_type": "api_key", "subject_field": "key_id", "signal": "si_bench_reported", "weight": 10}
RISK_SIGNAL_TTL_SECONDS = 7 * 24 * 3600


def profile_request(table: str, min_samples: int) -> dict[str, Any]:
    return {
        "name": PROFILE_NAME,
        "table_name": table,
        "entity_field": "key_id",
        "time_field": "requested_at",
        "value_field": "response_bytes",
        "value_window_days": 90,
        "hourly_window_days": 30,
        "min_samples": min_samples,
    }


def seen_set_request(table: str) -> dict[str, Any]:
    return {"name": SEEN_SET_NAME, "table_name": table, "entity_field": "key_id", "value_field": "client_ip"}


def risk_signal_actions() -> list[dict[str, Any]]:
    return [
        {"action_type": "set_risk_signal", "action_config": {**spec, "ttl_seconds": RISK_SIGNAL_TTL_SECONDS}}
        for spec in (IP_SIGNAL, KEY_SIGNAL)
    ]


def risk_signal_subject_indices(keys: int, subjects: int) -> list[int]:
    """Key indices whose home IP and key receive signals: spread evenly over the popularity ranks.

    Evenly spaced ranks give roughly the same share of hot and cold keys a signal, so live traffic
    (Zipf over ranks) meets both signalled and clean subjects.
    """
    if subjects <= 0:
        return []
    if subjects >= keys:
        return list(range(keys))
    stride = keys / subjects
    return sorted({min(keys - 1, int(index * stride)) for index in range(subjects)})


def seeder_rows(traffic: TrafficModel, run_id: str, indices: list[int]) -> list[dict[str, Any]]:
    """One synthetic request per subject: the key and its first home IP, so live traffic reads them."""
    rows = []
    for index in indices:
        row = traffic.record(f"sig_{run_id}_{index}", datetime.now(timezone.utc))
        row["key_id"] = traffic.key_id(index)
        row["merchant_id"] = traffic.merchant_id(index)
        row["client_ip"] = traffic.home_ip(index, 0)
        rows.append(row)
    return rows


def statistical_explain_literals(profile_definition_id: str | None, set_definition_id: str | None) -> dict[str, str]:
    literals = {}
    if profile_definition_id:
        literals["profile_definition_id"] = f"'{profile_definition_id}'::uuid"
    if set_definition_id:
        literals["set_definition_id"] = f"'{set_definition_id}'::uuid"
    return literals


@dataclass
class FixtureReport:
    """What was created and how long it took; recorded in the results document."""

    profile: dict[str, Any] | None = None
    seen_set: dict[str, Any] | None = None
    risk_signals: dict[str, Any] | None = None
    readiness: dict[str, Any] | None = None

    def to_dict(self) -> dict[str, Any]:
        return {k: v for k, v in self.__dict__.items() if v is not None}


async def create_definitions(api: Any, profile: bool, seen_set: bool, min_samples: int) -> dict[str, Any]:
    created: dict[str, Any] = {}
    if profile:
        payload = await api.create_profile(profile_request(api.object_type, min_samples))
        created["profile"] = {"request": profile_request(api.object_type, min_samples),
                              "definitions": [{"definition_id": d["profile"]["definition_id"], "scope": d["profile"]["scope"],
                                               "status": d.get("rollup", {}).get("status")}
                                              for d in payload["definitions"]]}
    if seen_set:
        payload = await api.create_seen_value_set(seen_set_request(api.object_type))
        created["seen_set"] = {"request": seen_set_request(api.object_type), "definition_id": payload.get("id"),
                               "coverage_start_at": payload.get("coverage_start_at")}
    return created


async def seed_risk_signals(api: Any, traffic: TrafficModel, run_id: str, subjects: int, concurrency: int = 16) -> dict[str, Any]:
    """Publish the seeder scenario and evaluate one request per subject on it."""
    indices = risk_signal_subject_indices(traffic.keys, subjects)
    started = time.perf_counter()
    scenario_id = await api.publish_seeder_scenario(f"si_bench_risk_seeder_{run_id}", true_node(), risk_signal_actions())
    semaphore = asyncio.Semaphore(concurrency)

    async def one(row: dict[str, Any]) -> None:
        async with semaphore:
            await api.evaluate(scenario_id, row)

    await asyncio.gather(*(one(row) for row in seeder_rows(traffic, run_id, indices)))
    return {"seeder_scenario_id": scenario_id, "subjects": len(indices), "signals_per_subject": 2,
            "ttl_seconds": RISK_SIGNAL_TTL_SECONDS, "seconds": round(time.perf_counter() - started, 2)}


async def wait_until(probe: Callable[[], Awaitable[tuple[bool, dict[str, Any]]]], timeout_s: float,
                     interval_s: float = 2.0) -> dict[str, Any]:
    """Poll `probe` until it reports done; returns the last observation and the wait time.

    Never pretends success: on timeout the result carries `done: False` and the caller refuses
    or records it.
    """
    started = time.perf_counter()
    while True:
        done, observed = await probe()
        elapsed = time.perf_counter() - started
        if done or elapsed >= timeout_s:
            return {"done": done, "seconds": round(elapsed, 1), "observed": observed}
        await asyncio.sleep(interval_s)


def statistical_explain_queries(profile: bool, seen_set: bool, risk_signals: bool) -> list[Any]:
    """The decision engine's statistical reads (statistics_reader.go, risk_signal_repository.go) with literals.

    Placeholders: {tenant_id}, {key_id}, {ip}, {profile_definition_id}, {set_definition_id}.
    """
    from scenario_a import ExplainQuery

    queries = []
    if profile:
        queries.append(ExplainQuery(
            "stat_entity_profile_row",
            "SELECT definition_id, definition_status, sample_count, sufficient_history, value_mean, value_variance, "
            "value_p50, value_p95, value_p99, hourly_count_p99, computed_at FROM core_ingestion.entity_profiles_v1 "
            f"WHERE tenant_id = {{tenant_id}}::uuid AND profile_name = '{PROFILE_NAME}' AND profile_scope = 'entity' "
            "AND definition_id = {profile_definition_id} AND entity_value = {key_id} AND partition_value = ''",
            "StatisticsReader.EntityProfile: one primary-key read per (profile, entity) per decision.",
        ))
        queries.append(ExplainQuery(
            "stat_profile_definition",
            "SELECT definition_id, definition_status, entity_field, value_field, min_samples, last_refreshed_at "
            f"FROM core_ingestion.profile_definitions_v1 WHERE tenant_id = {{tenant_id}}::uuid AND profile_name = '{PROFILE_NAME}' "
            "AND profile_scope = 'entity'",
            "StatisticsReader.ProfileDefinition (cached per process for 10 s).",
        ))
    if seen_set:
        queries.append(ExplainQuery(
            "stat_seen_value_observation",
            "SELECT e.tenant_id IS NOT NULL, COALESCE(e.overflowed, false), v.tenant_id IS NOT NULL, v.first_seen_at, "
            "v.last_seen_at, v.previous_last_seen_at FROM (SELECT {tenant_id}::uuid AS tenant_id, "
            f"'{SEEN_SET_NAME}'::text AS set_name, {{set_definition_id}} AS definition_id, {{key_id}}::text AS entity_value) k "
            "LEFT JOIN core_ingestion.entity_seen_value_entities_v1 e ON e.tenant_id = k.tenant_id AND e.set_name = k.set_name "
            "AND e.definition_id = k.definition_id AND e.entity_value = k.entity_value "
            "LEFT JOIN core_ingestion.entity_seen_values_v1 v ON v.tenant_id = k.tenant_id AND v.set_name = k.set_name "
            "AND v.definition_id = k.definition_id AND v.entity_value = k.entity_value AND v.seen_value = {ip}",
            "StatisticsReader.SeenValueObservation: two primary-key probes in one statement.",
        ))
    if risk_signals:
        queries.append(ExplainQuery(
            "risk_signal_active_summary_ip",
            "SELECT signal_name, sum(weight)::bigint, count(*)::bigint FROM core.risk_signals WHERE tenant_id = {tenant_id}::uuid "
            "AND subject_type = 'ip' AND subject_value = {ip} AND expires_at > now() GROUP BY signal_name ORDER BY signal_name LIMIT 257",
            "RiskSignalRepository.ActiveSummary: one grouped read per subject per decision.",
        ))
    return queries
