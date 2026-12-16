"""Unit tests of `demo.sh dashboard-check` (demo_dashboard.py); no network.

Run from the repository root:
    python3 -B -m unittest discover -s tools/local-demo/tests -v
"""

from __future__ import annotations

import contextlib
import io
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import demo_dashboard as dashboard  # noqa: E402
from demo_http import DemoError, HttpError  # noqa: E402

NOW = datetime(2026, 12, 8, 12, 0, 30, tzinfo=timezone.utc)
TENANT = "11111111-1111-4111-8111-111111111111"


def iso(value: datetime) -> str:
    return value.isoformat().replace("+00:00", "Z")


def activity(total_per_bucket: int = 3, last_age: float | None = 20, lag: float = 10, buckets: int = 15) -> dict:
    rows = [{"start": iso(NOW - timedelta(minutes=15 - i)), "approve": total_per_bucket, "review": 0,
             "block_and_review": 0, "decline": 0, "total": total_per_bucket} for i in range(buckets)]
    total = total_per_bucket * buckets
    return {
        "window": "15m", "bucket_seconds": 60, "window_start": iso(NOW - timedelta(minutes=14)), "window_end": iso(NOW + timedelta(seconds=30)),
        "as_of": iso(NOW), "buckets": rows,
        "totals": {"approve": total, "review": 0, "block_and_review": 0, "decline": 0, "total": total},
        "top_rules": [{"scenario_id": "s", "scenario_name": "Wallet", "rule_key": "velocity", "rule_name": "Velocity", "hits": 7}],
        "top_rules_limit": 10,
        "anomaly_scores": {"bins": [], "scored_decisions": 4, "unscored_decisions": 1},
        "last_decision_at": None if last_age is None else iso(NOW - timedelta(seconds=last_age)),
        "coverage_from": iso(NOW - timedelta(days=1)),
        "drained_through": iso(NOW - timedelta(seconds=lag)),
        "latency_recorded": False,
    }


class FakeSession:
    def __init__(self, responses: dict[str, object]) -> None:
        self.responses = responses
        self.calls: list[tuple[str, str]] = []

    def call(self, method: str, path: str):
        self.calls.append((method, path))
        for suffix, response in self.responses.items():
            if path.endswith(suffix):
                if isinstance(response, int):
                    raise HttpError(method, path, response, "{}")
                return response
        raise AssertionError(f"unexpected call {path}")


def sections(**overrides) -> dict[str, object]:
    responses: dict[str, object] = {
        "decision-activity?window=15m": activity(),
        "/monitor-signals/summary": {"open_detection": 2, "open_operational": 1, "capped": False, "cap": 999},
        "/case-counts": {"open": 9, "unassigned": 4, "capped": False, "cap": 9999},
    }
    responses.update(overrides)
    return responses


class AssessActivityTest(unittest.TestCase):
    def test_recent_counted_and_drained_is_live(self):
        verdict = dashboard.assess_activity("wallet", activity(), NOW)
        self.assertTrue(verdict.live)
        self.assertEqual(verdict.problems, [])
        self.assertIn("last 15m: 45 decisions (approve=45, review=0, block_and_review=0, decline=0)", verdict.lines)

    def test_quiet_tenant_is_not_live_but_not_a_problem(self):
        verdict = dashboard.assess_activity("wallet", activity(last_age=600), NOW)
        self.assertFalse(verdict.live)
        self.assertEqual(verdict.problems, [])
        self.assertTrue(any("quiet" in line for line in verdict.lines))

    def test_no_decision_yet(self):
        verdict = dashboard.assess_activity("wallet", activity(total_per_bucket=0, last_age=None), NOW)
        self.assertFalse(verdict.live)
        self.assertEqual(verdict.problems, [])

    def test_rollup_behind_is_a_problem(self):
        verdict = dashboard.assess_activity("wallet", activity(lag=600), NOW)
        self.assertFalse(verdict.live)
        self.assertTrue(any("behind" in p for p in verdict.problems))

    def test_wrong_bucket_count_and_inconsistent_totals_are_problems(self):
        body = activity(buckets=14)
        verdict = dashboard.assess_activity("wallet", body, NOW)
        self.assertTrue(any("14 buckets, expected 15" in p for p in verdict.problems))
        body = activity()
        body["totals"]["total"] += 1
        self.assertTrue(any("differ" in p for p in dashboard.assess_activity("wallet", body, NOW).problems))

    def test_malformed_response(self):
        verdict = dashboard.assess_activity("wallet", {"window": "15m"}, NOW)
        self.assertTrue(verdict.problems[0].startswith("unexpected response shape"))


class ReadSectionsTest(unittest.TestCase):
    def test_reads_three_sections_read_only(self):
        session = FakeSession(sections())
        verdict = dashboard.read_sections("wallet", TENANT, session, lambda: NOW)
        self.assertTrue(verdict.live)
        self.assertEqual([method for method, _ in session.calls], ["GET", "GET", "GET"])
        self.assertEqual(session.calls[0][1], f"/api/decisions/tenants/{TENANT}/dashboard/decision-activity?window=15m")
        self.assertIn("open cases: 9 open, 4 unassigned", verdict.lines)
        self.assertIn("open monitor signals: 2 detection, 1 operational", verdict.lines)

    def test_missing_endpoint_names_the_rebuild(self):
        verdict = dashboard.read_sections("wallet", TENANT, FakeSession(sections(**{"decision-activity?window=15m": 404})), lambda: NOW)
        self.assertEqual(verdict.problems, ["decision activity: HTTP 404 (rebuild decision-engine migrate, api and worker)"])
        verdict = dashboard.read_sections("wallet", TENANT, FakeSession(sections(**{"/case-counts": 404})), lambda: NOW)
        self.assertEqual(verdict.problems, ["open cases: HTTP 404 (rebuild case-manager)"])


class CheckTest(unittest.TestCase):
    def _demo(self):
        return SimpleNamespace(ROLE_ADMIN="tenant_admin", load_state=lambda: {},
                               tenant_state=lambda state, slug: {"tenant_id": TENANT})

    def _cfg(self, session):
        spec = SimpleNamespace(slug="wallet")
        session.select_workspace = lambda: None
        return SimpleNamespace(tenants=[spec], users=lambda s: [("admin@example.test", "", "tenant_admin"), ("analyst@example.test", "", "case_investigator")],
                               session=lambda email: session)

    def test_problems_fail_the_command(self):
        session = FakeSession(sections(**{"/case-counts": 503}))
        with self.assertRaises(DemoError), contextlib.redirect_stdout(io.StringIO()):
            dashboard.check(self._cfg(session), self._demo())

    def test_live_tenant_passes(self):
        # check() uses the real clock, so the fixture's times are moved to now.
        now = datetime.now(timezone.utc)
        body = activity()
        body["as_of"] = iso(now)
        body["last_decision_at"] = iso(now - timedelta(seconds=5))
        body["drained_through"] = iso(now - timedelta(seconds=5))
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            dashboard.check(self._cfg(FakeSession(sections(**{"decision-activity?window=15m": body}))), self._demo())
        self.assertIn("wallet: LIVE", out.getvalue())


if __name__ == "__main__":
    unittest.main()
