"""Unit tests of `demo.sh retrain` (demo_retrain.py) against a scripted fake of the BFF routes (no network).

Run from the repository root:
    python3 -B -m unittest discover -s tools/local-demo/tests -v
"""

from __future__ import annotations

import copy
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import demo_retrain as retrain  # noqa: E402
from demo_http import DemoError  # noqa: E402

T0 = datetime(2026, 12, 8, 12, 0, tzinfo=timezone.utc)
BASE = "/api/decisions/tenants/t1/anomaly"
SEED_OVERRIDES = {"training": {"window_days": 7, "min_rows": 1200}, "schedule": {"interval_hours": 24},
                  "shadow": {"min_samples": 50, "min_hours": 0, "max_hours": 24, "max_gate_sample": 2000}}


def iso(dt: datetime) -> str:
    return dt.isoformat().replace("+00:00", "Z")


class FakeEngine:
    """The routes the retrain uses, with state a test moves between polls."""

    def __init__(self) -> None:
        self.alias = {"id": "a1", "name": "wa_txn_anomaly", "active_model_id": "m-old", "revision": 3}
        self.settings = {"overrides": copy.deepcopy(SEED_OVERRIDES), "revision": 2}
        self.candidates: list[dict[str, Any]] = []
        self.requests: list[dict[str, Any]] = []
        self.calls: list[tuple[str, str, Any]] = []

    def call(self, method: str, path: str, body: Any = None, expected: Any = (200, 201)) -> Any:
        self.calls.append((method, path, copy.deepcopy(body)))
        if path == f"{BASE}/aliases/wa_txn_anomaly" and method == "GET":
            return {"alias": dict(self.alias)}
        if path == f"{BASE}/training-settings":
            if method == "GET":
                return {"training_settings": copy.deepcopy(self.settings)}
            if body["expected_revision"] != self.settings["revision"]:
                raise AssertionError("stale expected_revision")
            self.settings = {"overrides": copy.deepcopy(body["overrides"]), "revision": self.settings["revision"] + 1}
            return {"training_settings": copy.deepcopy(self.settings)}
        if path == f"{BASE}/aliases/wa_txn_anomaly/candidates":
            return {"candidates": copy.deepcopy(self.candidates), "next_cursor": None}
        if path == f"{BASE}/feature-set-versions/v1/training-requests":
            return {"training_requests": copy.deepcopy(self.requests), "next_cursor": None}
        if path.startswith(f"{BASE}/approvals/") and path.endswith("/approve"):
            if body.get("expected_revision") != self.alias["revision"]:
                raise AssertionError("approve without the alias revision")
            model = next(c["model_id"] for c in self.candidates if c.get("approval_id") in path)
            self.alias = dict(self.alias, active_model_id=model, revision=self.alias["revision"] + 1)
            return {"alias": self.alias}
        raise AssertionError(f"unexpected call {method} {path}")


def target() -> retrain.Target:
    return retrain.Target(slug="wallet-api", tenant_id="t1", alias="wa_txn_anomaly", version_id="v1", started_at=T0)


class OverridesTest(unittest.TestCase):
    def test_sets_the_two_retrain_settings_and_keeps_the_rest(self) -> None:
        out = retrain.retrain_overrides(SEED_OVERRIDES)
        self.assertEqual(out["schedule"], {"interval_hours": 1})
        self.assertEqual(out["gate"], {"min_rank_correlation": 1.0})
        self.assertNotIn("promotion", out)
        self.assertEqual(out["shadow"], SEED_OVERRIDES["shadow"])
        self.assertEqual(SEED_OVERRIDES["schedule"], {"interval_hours": 24}, "input must not be modified")
        self.assertEqual(retrain.retrain_overrides(None)["schedule"], {"interval_hours": 1})

    def test_parse_time_accepts_nanoseconds(self) -> None:
        self.assertEqual(retrain.parse_time("2026-12-08T12:00:01.123456789Z"),
                         datetime(2026, 12, 8, 12, 0, 1, 123456, tzinfo=timezone.utc))
        self.assertIsNone(retrain.parse_time("not a time"))


class StepTest(unittest.TestCase):
    def setUp(self) -> None:
        self.engine = FakeEngine()
        self.target = target()
        self.target.start_model_id = "m-old"

    def test_reports_when_the_scheduler_may_raise_the_next_request(self) -> None:
        self.engine.requests = [{"id": "r-old", "status": "completed", "requested_at": iso(T0 - timedelta(minutes=20))}]
        done, message = retrain.step(self.engine, self.target, T0)
        self.assertFalse(done)
        self.assertIn("raises the next one after 2026-12-08T12:40:00", message)

    def test_follows_the_new_request(self) -> None:
        self.engine.requests = [{"id": "r-old", "status": "completed", "requested_at": iso(T0 - timedelta(hours=30))},
                                {"id": "r-new-123", "status": "claimed", "requested_at": iso(T0 + timedelta(minutes=1))}]
        done, message = retrain.step(self.engine, self.target, T0 + timedelta(minutes=2))
        self.assertFalse(done)
        self.assertIn("training request r-new-12 claimed", message)

    def test_failed_request_after_start_stops_the_run(self) -> None:
        self.engine.requests = [{"id": "r-new", "status": "skipped", "requested_at": iso(T0 + timedelta(minutes=1)),
                                 "outcome_code": "below_minimum_rows"}]
        with self.assertRaisesRegex(DemoError, "below_minimum_rows"):
            retrain.step(self.engine, self.target, T0 + timedelta(minutes=2))

    def run_request(self, model: str) -> None:
        self.engine.requests.append({"id": f"r-{model}", "status": "completed", "result_model_id": model,
                                     "requested_at": iso(T0 + timedelta(seconds=5))})

    def test_shadowing_candidate_waits_for_live_traffic(self) -> None:
        self.run_request("m-new")
        self.engine.candidates = [{"model_id": "m-new", "status": "shadowing", "shadow_started_at": iso(T0)}]
        done, message = retrain.step(self.engine, self.target, T0)
        self.assertFalse(done)
        self.assertIn("demo.sh live", message)

    def test_retired_candidate_from_this_run_stops_the_run(self) -> None:
        self.run_request("m-new")
        self.engine.candidates = [{"model_id": "m-new", "status": "not_material", "outcome_reason": "not_material",
                                   "shadow_started_at": iso(T0 + timedelta(minutes=5))}]
        with self.assertRaisesRegex(DemoError, "ended not_material"):
            retrain.step(self.engine, self.target, T0 + timedelta(minutes=9))

    def test_old_retired_candidates_are_ignored(self) -> None:
        self.engine.candidates = [{"model_id": "m-older", "status": "not_material", "shadow_started_at": iso(T0 - timedelta(days=2))}]
        done, _ = retrain.step(self.engine, self.target, T0)
        self.assertFalse(done)

    def test_approves_once_with_the_alias_revision_then_finishes(self) -> None:
        self.run_request("m-new")
        self.engine.candidates = [{"model_id": "m-new", "status": "approval_requested", "approval_id": "ap1",
                                   "outcome_reason": "stale_active", "shadow_started_at": iso(T0)}]
        done, message = retrain.step(self.engine, self.target, T0)
        self.assertFalse(done)
        self.assertIn("approved at alias revision 3", message)
        approve = [c for c in self.engine.calls if c[1].endswith("/approve")]
        self.assertEqual(approve[0][2]["expected_revision"], 3)
        done, message = retrain.step(self.engine, self.target, T0)
        self.assertTrue(done)
        self.assertEqual(self.target.new_model_id, "m-new")
        self.assertEqual(len([c for c in self.engine.calls if c[1].endswith("/approve")]), 1)

    def test_older_candidate_awaiting_approval_is_reported_not_approved(self) -> None:
        # A candidate trained before this run (for example by the trainer before it was rebuilt) reached
        # approval_requested: the run must not approve it, only report it, and keep waiting for its own.
        self.engine.requests = [{"id": "r-before", "status": "completed", "result_model_id": "m-stale-trainer",
                                 "requested_at": iso(T0 - timedelta(hours=2))}]
        self.engine.candidates = [{"model_id": "m-stale-trainer", "status": "approval_requested", "approval_id": "ap0",
                                   "outcome_reason": "material_difference", "shadow_started_at": iso(T0 - timedelta(hours=2))}]
        done, message = retrain.step(self.engine, self.target, T0 + timedelta(minutes=1))
        self.assertFalse(done)
        self.assertIn("not approving m-stale-trainer (approval_requested)", message)
        self.assertFalse([c for c in self.engine.calls if c[1].endswith("/approve")])
        self.assertEqual(self.engine.alias["active_model_id"], "m-old")
        # The run's own request and candidate arrive: only that one is approved.
        self.run_request("m-new")
        self.engine.candidates.append({"model_id": "m-new", "status": "approval_requested", "approval_id": "ap1",
                                       "outcome_reason": "material_difference", "shadow_started_at": iso(T0 + timedelta(minutes=5))})
        retrain.step(self.engine, self.target, T0 + timedelta(minutes=10))
        approvals = [c[1] for c in self.engine.calls if c[1].endswith("/approve")]
        self.assertEqual(approvals, [f"{BASE}/approvals/ap1/approve"])
        self.assertEqual(self.engine.alias["active_model_id"], "m-new")

    def test_candidate_without_a_run_request_is_never_failed_on(self) -> None:
        # An older candidate retired by the gate is not this run's failure.
        self.engine.candidates = [{"model_id": "m-x", "status": "not_material", "shadow_started_at": iso(T0 + timedelta(minutes=1))}]
        done, _ = retrain.step(self.engine, self.target, T0 + timedelta(minutes=2))
        self.assertFalse(done)


class RunTest(unittest.TestCase):
    def run_with(self, engine: FakeEngine, script: list, timeout: float = 100, keep: bool = False) -> tuple[dict, list[str]]:
        """script[i] mutates the engine before poll i+1."""
        logs: list[str] = []
        ticks = {"n": 0}

        def sleep(_: float) -> None:
            if ticks["n"] < len(script):
                script[ticks["n"]](engine)
            ticks["n"] += 1

        result = retrain.run({"wallet-api": engine}, [target()], timeout, logs.append, keep_settings=keep, sleep=sleep,
                             clock=lambda: float(ticks["n"] * 10), now=lambda: T0 + timedelta(seconds=ticks["n"] * 10))
        return result, logs

    def test_full_flow_restores_settings(self) -> None:
        engine = FakeEngine()
        steps = [
            lambda e: e.requests.append({"id": "r1", "status": "claimed", "requested_at": iso(T0 + timedelta(seconds=5))}),
            lambda e: e.requests[0].update(status="completed", result_model_id="m-new"),
            lambda e: e.candidates.append({"model_id": "m-new", "status": "shadowing", "shadow_started_at": iso(T0 + timedelta(seconds=15))}),
            lambda e: e.candidates[0].update(status="approval_requested", approval_id="ap1", outcome_reason="material_difference"),
        ]
        result, logs = self.run_with(engine, steps)
        self.assertEqual(result, {"wallet-api": "m-new"})
        puts = [c[2]["overrides"] for c in engine.calls if c[0] == "PUT"]
        self.assertEqual(puts[0], retrain.retrain_overrides(SEED_OVERRIDES))
        self.assertEqual(puts[-1], SEED_OVERRIDES)
        self.assertEqual(engine.settings["overrides"], SEED_OVERRIDES)
        self.assertTrue(any("training settings restored" in line for line in logs))

    def test_refuses_without_an_active_model_and_changes_nothing(self) -> None:
        engine = FakeEngine()
        engine.alias["active_model_id"] = None
        with self.assertRaisesRegex(DemoError, "demo.sh train"):
            self.run_with(engine, [])
        self.assertFalse([c for c in engine.calls if c[0] != "GET"])

    def test_timeout_still_restores_settings(self) -> None:
        engine = FakeEngine()
        with self.assertRaisesRegex(DemoError, "no new model active"):
            self.run_with(engine, [], timeout=25)
        self.assertEqual(engine.settings["overrides"], SEED_OVERRIDES)

    def test_settings_edited_during_the_run_are_left_alone(self) -> None:
        engine = FakeEngine()
        edited = {"schedule": {"interval_hours": 6}}

        def edit(e: FakeEngine) -> None:
            e.settings = {"overrides": edited, "revision": e.settings["revision"] + 1}

        with self.assertRaises(DemoError):
            self.run_with(engine, [edit], timeout=15)
        self.assertEqual(engine.settings["overrides"], edited)

    def test_keep_settings(self) -> None:
        engine = FakeEngine()
        with self.assertRaises(DemoError):
            self.run_with(engine, [], timeout=15, keep=True)
        self.assertEqual(engine.settings["overrides"], retrain.retrain_overrides(SEED_OVERRIDES))


if __name__ == "__main__":
    unittest.main()
