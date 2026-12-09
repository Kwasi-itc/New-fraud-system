"""Load drivers for the four workloads.

(a) decision_path   closed loop at fixed concurrency levels (e.g. 1, 50, 200)
(b) batch_ingest    batch ingest throughput in rows/second
(c) request_level   open loop at a target request rate: ingest the API request, then decide
(d) tier1_compare   same closed-loop decision workload against a baseline and a candidate
                    rule variant, interleaved ABBA, reporting the latency delta
"""

from __future__ import annotations

import asyncio
import time
from collections import Counter
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, Awaitable, Callable

from api import ApiError, BenchApi, EvaluationOutcome
from bench_core import (
    ErrorTally,
    LatencySummary,
    arrival_offsets,
    budget_verdict,
    compare_arms,
    comparison_to_dict,
    interleaved_schedule,
    paired_round_deltas,
    rule_evaluation_summary,
)
from scenario_a import TrafficModel


@dataclass
class RowFactory:
    """Produces unique live API-request rows stamped with the current time."""

    traffic: TrafficModel
    run_id: str
    prefix: str
    _sequence: int = 0

    def next(self) -> dict[str, Any]:
        self._sequence += 1
        return self.traffic.record(f"{self.prefix}_{self.run_id}_{self._sequence}", datetime.now(timezone.utc))


@dataclass
class Samples:
    latencies_ms: list[float] = field(default_factory=list)
    errors: ErrorTally = field(default_factory=ErrorTally)
    rule_outcomes: Counter = field(default_factory=Counter)
    decision_outcomes: Counter = field(default_factory=Counter)
    evidence: Counter = field(default_factory=Counter)

    def record_outcome(self, outcome: EvaluationOutcome) -> None:
        for rule, result in outcome.rule_outcomes.items():
            self.rule_outcomes[f"{rule}:{result}"] += 1
        for key, count in outcome.evidence.items():
            self.evidence[key] += count
        if outcome.decision_outcome:
            self.decision_outcomes[outcome.decision_outcome] += 1


def _cpu_snapshot() -> tuple[float, float]:
    return time.perf_counter(), time.process_time()


def _cpu_pct(start: tuple[float, float]) -> float:
    wall = time.perf_counter() - start[0]
    return round(100.0 * (time.process_time() - start[1]) / wall, 1) if wall > 0 else 0.0


async def closed_loop(
    operation: Callable[[], Awaitable[EvaluationOutcome | None]],
    concurrency: int,
    duration_s: float,
    warmup_s: float,
) -> tuple[Samples, float]:
    """Each worker issues its next request when the previous one completes.

    Requests that start during the warmup are executed but not recorded.
    Returns the samples and the measured wall time.
    """
    samples = Samples()
    start = time.perf_counter()
    measure_from = start + warmup_s
    stop_at = measure_from + duration_s

    async def worker() -> None:
        while True:
            began = time.perf_counter()
            if began >= stop_at:
                return
            try:
                outcome = await operation()
            except ApiError as exc:
                if began >= measure_from:
                    samples.errors.add(exc.category, str(exc))
                continue
            if began >= measure_from:
                wall_ms = (time.perf_counter() - began) * 1000.0
                timed_ms = outcome.elapsed_ms if outcome is not None and outcome.elapsed_ms is not None else wall_ms
                samples.latencies_ms.append(timed_ms)
                if outcome is not None:
                    samples.record_outcome(outcome)

    await asyncio.gather(*(worker() for _ in range(concurrency)))
    measured = max(time.perf_counter() - measure_from, 1e-9)
    return samples, measured


def _level_result(concurrency: int, samples: Samples, measured_s: float, cpu_pct: float) -> dict[str, Any]:
    return {
        "concurrency": concurrency,
        "measured_seconds": round(measured_s, 3),
        "successes": len(samples.latencies_ms),
        "errors": samples.errors.to_dict(),
        "throughput_per_s": round(len(samples.latencies_ms) / measured_s, 2),
        "latency_ms": LatencySummary.from_samples(samples.latencies_ms).__dict__,
        "rule_outcomes": dict(sorted(samples.rule_outcomes.items())),
        "decision_outcomes": dict(sorted(samples.decision_outcomes.items())),
        "client_cpu_pct": cpu_pct,
    }


def evaluation_operation(api: BenchApi, scenario_id: str, rows: RowFactory, mode: str) -> Callable[[], Awaitable[EvaluationOutcome]]:
    """One decision request in the given evaluation mode (see scenario_a.EVALUATION_MODES).

    In the modes that ingest first, the ingest is not timed: the outcome carries the evaluate latency.
    """
    if mode == "inline":
        return lambda: api.evaluate(scenario_id, rows.next())
    if mode not in ("stored", "ingest_then_inline"):
        raise ValueError(f"unknown evaluation mode {mode}")

    async def ingest_first() -> EvaluationOutcome:
        row = rows.next()
        await api.ingest_one(row)
        began = time.perf_counter()
        if mode == "stored":
            outcome = await api.evaluate_stored(scenario_id, row["object_id"])
        else:
            outcome = await api.evaluate(scenario_id, row)
        outcome.elapsed_ms = (time.perf_counter() - began) * 1000.0
        return outcome

    return ingest_first


async def run_decision_path(api: BenchApi, scenario_id: str, rows: RowFactory, levels: list[int],
                            duration_s: float, warmup_s: float, keep_samples: bool) -> dict[str, Any]:
    results = []
    for concurrency in levels:
        print(f"[decision_path] concurrency={concurrency} warmup={warmup_s}s duration={duration_s}s", flush=True)
        cpu = _cpu_snapshot()
        samples, measured = await closed_loop(lambda: api.evaluate(scenario_id, rows.next()), concurrency, duration_s, warmup_s)
        level = _level_result(concurrency, samples, measured, _cpu_pct(cpu))
        if keep_samples:
            level["samples_ms"] = [round(value, 3) for value in samples.latencies_ms]
        results.append(level)
    return {
        "system_under_test": "POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/evaluate (scenario-A rule set, baseline slot)",
        "load_model": "closed loop; payload-only evaluation of new API-request rows against seeded history",
        "levels": results,
    }


BacklogProbe = Callable[[], Awaitable[dict[str, int]]]


async def drain_backlog(probe: BacklogProbe, timeout_s: float, interval_s: float = 1.0) -> dict[str, Any]:
    """Poll an asynchronous-work backlog (e.g. rollup deltas, dirty profile entities) until it is empty.

    Returns the backlog first observed, the time until every counter reached zero (None if it did not
    within the timeout) and the samples seen.
    """
    started = time.perf_counter()
    first = await probe()
    observed = [{"t_s": 0.0, **first}]
    current = first
    while any(current.values()):
        elapsed = time.perf_counter() - started
        if elapsed >= timeout_s:
            return {"initial": first, "drained": False, "drain_seconds": None, "timeout_s": timeout_s,
                    "last": current, "samples": observed}
        await asyncio.sleep(interval_s)
        current = await probe()
        observed.append({"t_s": round(time.perf_counter() - started, 1), **current})
    return {"initial": first, "drained": True, "drain_seconds": round(time.perf_counter() - started, 1),
            "timeout_s": timeout_s, "last": current, "samples": observed[-60:]}


async def run_batch_ingest(api: BenchApi, rows: RowFactory, levels: list[int], batches: int, batch_size: int,
                           backlog_probe: BacklogProbe | None = None, backlog_timeout_s: float = 300.0) -> dict[str, Any]:
    results = []
    for concurrency in levels:
        print(f"[batch_ingest] concurrency={concurrency} batches={batches} batch_size={batch_size}", flush=True)
        prepared = [[rows.next() for _ in range(batch_size)] for _ in range(batches)]
        queue: asyncio.Queue[list[dict[str, Any]]] = asyncio.Queue()
        for batch in prepared:
            queue.put_nowait(batch)
        latencies: list[float] = []
        errors = ErrorTally()
        accepted = 0

        async def worker() -> None:
            nonlocal accepted
            while True:
                try:
                    batch = queue.get_nowait()
                except asyncio.QueueEmpty:
                    return
                began = time.perf_counter()
                try:
                    # Await first: `accepted += await ...` reads `accepted` before suspending
                    # and loses concurrent senders' updates.
                    batch_accepted = await api.ingest_batch(batch)
                except ApiError as exc:
                    errors.add(exc.category, str(exc))
                    continue
                accepted += batch_accepted
                latencies.append((time.perf_counter() - began) * 1000.0)

        cpu = _cpu_snapshot()
        started = time.perf_counter()
        await asyncio.gather(*(worker() for _ in range(concurrency)))
        elapsed = time.perf_counter() - started
        level: dict[str, Any] = {
            "concurrency": concurrency,
            "batch_size": batch_size,
            "batches": batches,
            "rows_attempted": batches * batch_size,
            "rows_accepted": accepted,
            "errors": errors.to_dict(),
            "elapsed_seconds": round(elapsed, 3),
            "rows_per_s": round(accepted / elapsed, 1) if elapsed > 0 else None,
            "batch_latency_ms": LatencySummary.from_samples(latencies).__dict__,
            "client_cpu_pct": _cpu_pct(cpu),
        }
        if backlog_probe is not None:
            # Measured after the level and before the next one starts, so a level never runs against
            # the previous level's background work.
            print(f"[batch_ingest] concurrency={concurrency} waiting for the worker backlog to drain", flush=True)
            level["worker_backlog"] = await drain_backlog(backlog_probe, backlog_timeout_s)
        results.append(level)
    return {
        "system_under_test": "POST /v1/tenants/{tenantId}/ingest/{objectType}/batch",
        "load_model": "fixed number of pre-built batches drained by N concurrent senders",
        "levels": results,
    }


async def run_request_level(api: BenchApi, scenario_id: str, rows: RowFactory, rates: list[float], duration_s: float,
                            warmup_s: float, max_in_flight: int) -> dict[str, Any]:
    """Open loop: for each simulated API request, ingest the row, then evaluate it.

    A request whose slot arrives while `max_in_flight` requests are outstanding is
    dropped and counted, so overload shows up as drops instead of silently lowering
    the offered rate.
    """
    results = []
    for rate in rates:
        print(f"[request_level] target={rate}/s warmup={warmup_s}s duration={duration_s}s max_in_flight={max_in_flight}", flush=True)
        if warmup_s > 0:
            await _open_loop(api, scenario_id, rows, rate, warmup_s, max_in_flight)
        cpu = _cpu_snapshot()
        level = await _open_loop(api, scenario_id, rows, rate, duration_s, max_in_flight)
        level["client_cpu_pct"] = _cpu_pct(cpu)
        results.append(level)
    return {
        "system_under_test": "POST ingest/{objectType} then POST scenarios/{scenarioId}/evaluate, per simulated API request",
        "load_model": "open loop, constant arrival rate; the real peak API request rate is not yet known (plan §9 q1)",
        "levels": results,
    }


async def _open_loop(api: BenchApi, scenario_id: str, rows: RowFactory, rate: float, duration_s: float, max_in_flight: int) -> dict[str, Any]:
    ingest_ms: list[float] = []
    decision_ms: list[float] = []
    e2e_ms: list[float] = []
    start_lag_ms: list[float] = []
    errors = ErrorTally()
    ingest_status: Counter = Counter()
    outcomes = Samples()
    in_flight: set[asyncio.Task[None]] = set()
    dropped = 0
    attempted = 0

    async def one(scheduled: float) -> None:
        began = time.perf_counter()
        start_lag_ms.append((began - scheduled) * 1000.0)
        row = rows.next()
        try:
            status = await api.ingest_one(row)
            ingest_status[str(status)] += 1
            after_ingest = time.perf_counter()
            outcome = await api.evaluate(scenario_id, row)
        except ApiError as exc:
            errors.add(exc.category, str(exc))
            return
        done = time.perf_counter()
        ingest_ms.append((after_ingest - began) * 1000.0)
        decision_ms.append((done - after_ingest) * 1000.0)
        e2e_ms.append((done - began) * 1000.0)
        outcomes.record_outcome(outcome)

    started = time.perf_counter()
    for offset in arrival_offsets(rate, duration_s):
        target = started + offset
        delay = target - time.perf_counter()
        if delay > 0:
            await asyncio.sleep(delay)
        in_flight = {task for task in in_flight if not task.done()}
        attempted += 1
        if len(in_flight) >= max_in_flight:
            dropped += 1
            continue
        in_flight.add(asyncio.create_task(one(target)))
    if in_flight:
        await asyncio.gather(*in_flight)
    elapsed = time.perf_counter() - started
    return {
        "target_rate_per_s": rate,
        "duration_seconds": duration_s,
        "elapsed_seconds_including_drain": round(elapsed, 3),
        "attempted": attempted,
        "successes": len(decision_ms),
        "dropped": dropped,
        "errors": errors.to_dict(),
        "ingest_status_counts": dict(ingest_status),
        "achieved_decisions_per_s": round(len(decision_ms) / duration_s, 2),
        "ingest_latency_ms": LatencySummary.from_samples(ingest_ms).__dict__,
        "decision_latency_ms": LatencySummary.from_samples(decision_ms).__dict__,
        "end_to_end_latency_ms": LatencySummary.from_samples(e2e_ms).__dict__,
        "client_start_lag_ms": LatencySummary.from_samples(start_lag_ms).__dict__,
        "rule_outcomes": dict(sorted(outcomes.rule_outcomes.items())),
        "decision_outcomes": dict(sorted(outcomes.decision_outcomes.items())),
    }


async def run_tier1_compare(api: BenchApi, baseline_scenario: str, candidate_scenario: str, rows: RowFactory,
                            levels: list[int], rounds: int, block_s: float, block_warmup_s: float,
                            budget_ms: float, budget_status: str, variant_info: dict[str, Any], keep_samples: bool,
                            evaluation_mode: str = "inline", slot_rule_names: list[str] | None = None) -> dict[str, Any]:
    """Run the same closed-loop workload against both arms in ABBA blocks and report the delta."""
    results = []
    for concurrency in levels:
        arms = {"baseline": Samples(), "candidate": Samples()}
        block_log = []
        for arm in interleaved_schedule(rounds):
            scenario = baseline_scenario if arm == "baseline" else candidate_scenario
            print(f"[tier1_compare] concurrency={concurrency} arm={arm} block={block_s}s", flush=True)
            operation = evaluation_operation(api, scenario, rows, evaluation_mode)
            samples, measured = await closed_loop(operation, concurrency, block_s, block_warmup_s)
            arms[arm].latencies_ms.extend(samples.latencies_ms)
            arms[arm].errors.merge(samples.errors)
            arms[arm].rule_outcomes.update(samples.rule_outcomes)
            arms[arm].evidence.update(samples.evidence)
            block_log.append({"arm": arm, "successes": len(samples.latencies_ms), "errors": samples.errors.total,
                              "p99_ms": LatencySummary.from_samples(samples.latencies_ms).p99_ms, "seconds": round(measured, 2)})
        comparison = compare_arms(arms["baseline"].latencies_ms, arms["candidate"].latencies_ms, budget_ms,
                                  "baseline", f"candidate:{variant_info.get('name')}", budget_status)
        level = {
            "concurrency": concurrency,
            "comparison": comparison_to_dict(comparison),
            "errors": {arm: data.errors.to_dict() for arm, data in arms.items()},
            "rule_outcomes": {arm: dict(sorted(data.rule_outcomes.items())) for arm, data in arms.items()},
            "blocks": block_log,
        }
        # Pooled intervals understate block-to-block noise; the paired rounds and the Phase 3 verdict
        # rule (bench_core.budget_verdict) are recorded beside the harness verdict.
        level["paired_round_delta_p99_ms"] = paired_round_deltas(block_log)
        level["budget_verdict"] = budget_verdict(comparison.verdict, level["paired_round_delta_p99_ms"], budget_ms)
        # Selected evidence detail values (e.g. is_novel trigger_time_source), counted over decisions.
        level["evidence"] = {arm: dict(sorted(data.evidence.items())) for arm, data in arms.items()}
        if slot_rule_names:
            # Fraction of decisions in which each slot rule evaluated rather than being skipped on a
            # null (evaluation semantics v3), and the stored null_reason of the skipped ones.
            level["slot_rule_evaluation"] = {arm: rule_evaluation_summary(data.rule_outcomes, slot_rule_names, data.evidence)
                                             for arm, data in arms.items()}
        if keep_samples:
            level["samples_ms"] = {arm: [round(v, 3) for v in data.latencies_ms] for arm, data in arms.items()}
        results.append(level)
    return {
        "system_under_test": "POST scenarios/{scenarioId}/evaluate; baseline and candidate scenarios differ only in the slot rule(s)",
        "load_model": f"closed loop, ABBA-interleaved blocks x{rounds} rounds, {block_s}s per block",
        "evaluation_mode": evaluation_mode,
        "variant": variant_info,
        "levels": results,
    }
