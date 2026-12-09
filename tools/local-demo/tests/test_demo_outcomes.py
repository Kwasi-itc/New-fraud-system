"""Unit tests of `demo.sh outcomes` (demo_outcomes.py) against a fake of the BFF case and decision routes (no network).

Run from the repository root:
    python3 -B -m unittest discover -s tools/local-demo/tests -v
"""

from __future__ import annotations

import copy
import sys
import unittest
import urllib.parse
import uuid
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import demo_outcomes as outcomes  # noqa: E402
import demo_traffic as traffic  # noqa: E402
from demo_http import DemoError, HttpError, TransportError  # noqa: E402

NOW = datetime(2026, 12, 8, 12, 0, tzinfo=timezone.utc)
TENANT = "t1"


def case_id(n: int) -> str:
    return str(uuid.uuid5(uuid.NAMESPACE_URL, f"case-{n}"))


class FakeBff:
    """Case queue, case detail, decision detail and close, with case-manager's close rules."""

    def __init__(self, slug: str) -> None:
        self.slug = slug
        self.cases: dict[str, dict[str, Any]] = {}
        self.decisions: dict[str, dict[str, Any]] = {}
        self.calls: list[tuple[str, str, Any]] = []
        self.order: list[str] = []

    def add_case(self, cid: str, records: list[dict[str, Any]], status: str = "pending", kind: str = "decision") -> None:
        links = []
        for record in records:
            did = str(uuid.uuid4())
            self.decisions[did] = {"decision": {"id": did, "request_body": {"object_id": record["object_id"],
                                                                            "fields": {k: v for k, v in record.items() if k != "object_id"}}},
                                   "rule_executions": []}
            links.append({"decision_id": did, "object_id": record["object_id"]})
        self.cases[cid] = {"id": cid, "status": status, "outcome": "unset", "type": kind, "decisions": links}
        self.order.insert(0, cid)  # newest first

    def call(self, method: str, path: str, body: Any = None, expected: Any = (200, 201)) -> Any:
        self.calls.append((method, path, copy.deepcopy(body)))
        parsed = urllib.parse.urlsplit(path)
        base = f"/api/cases/tenants/{TENANT}/cases/"
        if method == "GET" and parsed.path == f"/api/cases/tenants/{TENANT}/case-queue":
            query = urllib.parse.parse_qs(parsed.query)
            statuses, limit = set(query["status"]), int(query["limit"][0])
            matching = [cid for cid in self.order if self.cases[cid]["status"] in statuses]
            start = int(query.get("cursor", ["0"])[0])
            page = matching[start:start + limit]
            more = start + limit < len(matching)
            return {"cases": [{k: v for k, v in self.cases[cid].items() if k != "decisions"} for cid in page],
                    "counts": {}, "next_cursor": str(start + limit) if more else ""}
        if method == "GET" and parsed.path.startswith(base):
            cid = parsed.path[len(base):]
            if cid not in self.cases:
                raise HttpError(method, path, 404, '{"error":"not found","code":"not_found"}')
            return {"case": copy.deepcopy(self.cases[cid])}
        if method == "GET" and parsed.path.startswith(f"/api/decisions/tenants/{TENANT}/decisions/"):
            did = parsed.path.rsplit("/", 1)[1]
            if did not in self.decisions:
                raise HttpError(method, path, 404, '{"error":{"code":"not_found"}}')
            return copy.deepcopy(self.decisions[did])
        if method == "POST" and parsed.path.startswith(base) and parsed.path.endswith("/close"):
            cid = parsed.path[len(base):-len("/close")]
            if body.get("outcome") in (None, "", "unset") or not str(body.get("comment", "")).strip():
                raise HttpError(method, path, 400, '{"error":"a closing outcome is required","code":"validation_error"}')
            case = self.cases[cid]
            if case["status"] == "closed":
                raise HttpError(method, path, 409, '{"error":"conflict","code":"conflict"}')
            case.update(status="closed", outcome=body["outcome"])
            return {"case": copy.deepcopy(case)}
        raise AssertionError(f"unexpected call {method} {path}")

    def closes(self) -> list[str]:
        return [path for method, path, _ in self.calls if method == "POST"]


def quiet(_: str) -> None:
    pass


def wallet_normal(n: int) -> list[dict[str, Any]]:
    generator = traffic.WalletGenerator(seed=n)
    rows = []
    while len(rows) < n:
        row = generator.transaction(NOW)
        if row:
            rows.append(row)
    return rows


def disbursement_normal(n: int) -> list[dict[str, Any]]:
    generator = traffic.DisbursementGenerator(seed=n)
    rows: list[dict[str, Any]] = []
    while len(rows) < n:
        rows.extend(generator.batch(generator.rng.choice(generator.clients), NOW))
    return rows[:n]


def attack_records(name: str) -> list[tuple[str, dict[str, Any]]]:
    steps = traffic.attack_steps(name, traffic.WalletGenerator(seed=5), traffic.DisbursementGenerator(seed=6), NOW)
    return [(step.tenant, step.record) for step in steps]


class AttackMarkerTests(unittest.TestCase):
    def test_every_generated_attack_decision_is_recognised(self):
        for name in traffic.ATTACKS:
            for tenant, record in attack_records(name):
                with self.subTest(attack=name, record=record["object_id"]):
                    self.assertIsNotNone(outcomes.attack_kind(tenant, record))

    def test_normal_generated_traffic_is_never_an_attack(self):
        for record in wallet_normal(3000):
            self.assertIsNone(outcomes.attack_kind("wallet-api", record), record)
        for record in disbursement_normal(3000):
            self.assertIsNone(outcomes.attack_kind("disbursements", record), record)

    def test_dormant_merchant_comes_from_the_population(self):
        self.assertEqual(outcomes.DORMANT_MERCHANTS, {m.merchant_id for m in traffic.wallet_population() if m.dormant})
        self.assertTrue(outcomes.DORMANT_MERCHANTS)

    def test_unknown_tenant_is_an_error(self):
        with self.assertRaises(DemoError):
            outcomes.attack_kind("other", {})


class SamplingTests(unittest.TestCase):
    def test_shares_are_deterministic_and_close_to_the_targets(self):
        ids = [case_id(n) for n in range(4000)]
        self.assertEqual([outcomes.share(c) for c in ids], [outcomes.share(c) for c in ids])
        confirmed = sum(outcomes.planned_outcome(c, "attacker-ip") == "confirmed_risk" for c in ids) / len(ids)
        valuable = sum(outcomes.planned_outcome(c, "attacker-ip") == "valuable_alert" for c in ids) / len(ids)
        false_positive = sum(outcomes.planned_outcome(c, None) == "false_positive" for c in ids) / len(ids)
        self.assertAlmostEqual(confirmed, 0.85, delta=0.03)
        self.assertAlmostEqual(confirmed + valuable, 1.0)
        self.assertAlmostEqual(false_positive, 0.30, delta=0.03)
        self.assertTrue(all(outcomes.planned_outcome(c, None) in (None, "false_positive") for c in ids))


class RunTests(unittest.TestCase):
    def setUp(self) -> None:
        self.bff = FakeBff("wallet-api")
        self.attack_ids, self.normal_ids = [], []
        stolen = [record for _, record in attack_records("stolen-key")]
        for n in range(12):
            cid = case_id(n)
            # An attack case mixes a normal decision with attack decisions: any attack decision counts.
            self.bff.add_case(cid, wallet_normal(1) + stolen[n % 4:n % 4 + 2])
            self.attack_ids.append(cid)
        for n in range(12, 52):
            cid = case_id(n)
            self.bff.add_case(cid, wallet_normal(2))
            self.normal_ids.append(cid)
        self.bff.add_case(case_id(99), [], kind="monitor")
        self.bff.add_case(case_id(98), wallet_normal(1), status="closed")
        self.bff.cases[case_id(98)]["outcome"] = "false_positive"

    def target(self) -> outcomes.Target:
        return outcomes.Target("wallet-api", TENANT, reader=self.bff, closer=self.bff)

    def test_closes_attack_cases_mostly_confirmed_and_a_share_of_normal_cases(self):
        [result] = outcomes.run([self.target()], max_cases=60, scan_limit=300, log=quiet)
        expected_attack = {cid: outcomes.planned_outcome(cid, "attacker-ip") for cid in self.attack_ids}
        expected_normal = {cid: outcomes.planned_outcome(cid, None) for cid in self.normal_ids}
        for cid, outcome in {**expected_attack, **expected_normal}.items():
            case = self.bff.cases[cid]
            self.assertEqual(case["outcome"], outcome or "unset", cid)
            self.assertEqual(case["status"], "closed" if outcome else "pending")
        self.assertTrue(all(self.bff.cases[c]["status"] == "closed" for c in self.attack_ids))
        self.assertGreater(result.left_open, 0)
        self.assertEqual((result.attack_cases, result.normal_cases, result.skipped), (12, 40, 1))
        self.assertEqual(sum(result.closed.values()), 12 + sum(1 for o in expected_normal.values() if o))
        # The already closed case is untouched; every close carried findings.
        self.assertEqual(self.bff.cases[case_id(98)]["outcome"], "false_positive")
        self.assertTrue(all(body["comment"].strip() for method, _, body in self.bff.calls if method == "POST"))

    def test_rerun_closes_nothing_more_and_never_reopens(self):
        outcomes.run([self.target()], log=quiet)
        before = copy.deepcopy(self.bff.cases)
        closes = len(self.bff.closes())
        [result] = outcomes.run([self.target()], log=quiet)
        self.assertEqual(self.bff.cases, before)
        self.assertEqual(len(self.bff.closes()), closes)
        self.assertEqual(result.closed, {})
        self.assertFalse(any("/reopen" in path or method == "PATCH" for method, path, _ in self.bff.calls))

    def test_cap_splits_between_attack_and_false_positive_and_a_rerun_continues(self):
        planned_normal = [c for c in self.normal_ids if outcomes.planned_outcome(c, None)]
        [first] = outcomes.run([self.target()], max_cases=5, log=quiet)
        closed = {cid for cid, case in self.bff.cases.items() if case["status"] == "closed" and cid != case_id(98)}
        self.assertEqual(len(closed), 5)
        self.assertGreater(first.over_cap, 0)
        self.assertTrue(closed & set(self.attack_ids))
        self.assertTrue(closed & set(planned_normal), "a capped run must keep some false positives")
        # Same inputs, same choice: cap_plan over the same plans.
        attack_plan = [(c, outcomes.planned_outcome(c, "attacker-ip"), "attacker-ip") for c in self.attack_ids]
        normal_plan = [(c, "false_positive", None) for c in planned_normal]
        self.assertEqual(closed, {c for c, _, _ in outcomes.cap_plan(attack_plan, normal_plan, 5)})
        outcomes.run([self.target()], max_cases=5, log=quiet)
        self.assertEqual(sum(1 for c in self.bff.cases.values() if c["status"] == "closed"), 11)  # 10 + case 98

    def test_capped_large_attack_set_keeps_the_outcome_mix(self):
        attack = [(case_id(1000 + n), None, "self-approved-batch") for n in range(184)]
        attack = [(c, outcomes.planned_outcome(c, a), a) for c, _, a in attack]
        normal = [(case_id(5000 + n), "false_positive", None) for n in range(400)]
        normal = [item for item in normal if outcomes.planned_outcome(item[0], None)]
        kept = outcomes.cap_plan(attack, normal, 60)
        self.assertEqual(len(kept), 60)
        counts: dict[str, int] = {}
        for _, outcome, _ in kept:
            counts[outcome] = counts.get(outcome, 0) + 1
        self.assertGreater(counts.get("confirmed_risk", 0), 0)
        self.assertGreater(counts.get("valuable_alert", 0), 0)
        self.assertGreater(counts.get("false_positive", 0), 0)
        # Proportional split, and deterministic regardless of input order.
        self.assertAlmostEqual(counts["false_positive"], round(60 * len(normal) / (len(normal) + len(attack))), delta=1)
        self.assertEqual(kept, outcomes.cap_plan(list(reversed(attack)), list(reversed(normal)), 60))
        # Under the cap everything is kept; one group alone fills the cap.
        self.assertEqual(len(outcomes.cap_plan(attack[:3], normal[:2], 60)), 5)
        self.assertEqual(len(outcomes.cap_plan(attack, [], 60)), 60)
        self.assertEqual(len(outcomes.cap_plan(attack[:10], normal, 60)), 60)

    def test_dry_run_plans_without_closing(self):
        [result] = outcomes.run([self.target()], dry_run=True, log=quiet)
        self.assertEqual(self.bff.closes(), [])
        self.assertEqual(sum(result.planned.values()), 12 + sum(1 for c in self.normal_ids if outcomes.planned_outcome(c, None)))
        self.assertIn("would close", outcomes.describe(result, dry_run=True))

    def test_scan_limit_bounds_the_cases_read(self):
        [result] = outcomes.run([self.target()], scan_limit=10, log=quiet)
        detail_reads = [p for m, p, _ in self.bff.calls if m == "GET" and f"/cases/tenants/{TENANT}/cases/" in p]
        self.assertLessEqual(len(detail_reads), 10)
        self.assertTrue(result.scan_truncated)

    def test_a_case_closed_meanwhile_is_skipped(self):
        real = self.bff.call

        def racing(method: str, path: str, body: Any = None, expected: Any = (200, 201)) -> Any:
            if method == "POST":
                cid = path.split("/cases/")[-1][:-len("/close")]
                self.bff.cases[cid]["status"] = "closed"  # someone else closed it first
            return real(method, path, body, expected)

        target = outcomes.Target("wallet-api", TENANT, reader=self.bff, closer=type("Closer", (), {"call": staticmethod(racing)})())
        [result] = outcomes.run([target], log=quiet)
        self.assertEqual(result.closed, {})
        self.assertGreater(result.already_closed, 0)

    def test_transport_and_server_errors_stop_the_run(self):
        class Broken:
            def call(self, *args: Any, **kwargs: Any) -> Any:
                raise TransportError("GET /api/cases: connection refused")

        with self.assertRaises(TransportError):
            outcomes.run([outcomes.Target("wallet-api", TENANT, reader=Broken(), closer=Broken())], log=quiet)
        failing = FakeBff("wallet-api")
        failing.add_case(case_id(1), wallet_normal(1))

        def server_error(method: str, path: str, body: Any = None, expected: Any = (200, 201)) -> Any:
            if "/decisions/" in path:
                raise HttpError(method, path, 500, "internal")
            return FakeBff.call(failing, method, path, body, expected)

        target = outcomes.Target("wallet-api", TENANT, reader=type("R", (), {"call": staticmethod(server_error)})(), closer=failing)
        with self.assertRaises(HttpError):
            outcomes.run([target], log=quiet)

    def test_disbursement_attacks_close_as_attacks(self):
        bff = FakeBff("disbursements")
        drain = [record for _, record in attack_records("float-drain")]
        batch = [record for _, record in attack_records("oversized-batch")]
        bff.add_case(case_id(1), drain[:2])
        bff.add_case(case_id(2), batch[:1])
        bff.add_case(case_id(3), disbursement_normal(3))
        [result] = outcomes.run([outcomes.Target("disbursements", TENANT, reader=bff, closer=bff)], log=quiet)
        self.assertEqual((result.attack_cases, result.normal_cases), (2, 1))
        self.assertIn(bff.cases[case_id(1)]["outcome"], ("confirmed_risk", "valuable_alert"))
        self.assertIn(bff.cases[case_id(2)]["outcome"], ("confirmed_risk", "valuable_alert"))

    def test_invalid_bounds_are_rejected(self):
        with self.assertRaises(DemoError):
            outcomes.run([self.target()], max_cases=0, log=quiet)


if __name__ == "__main__":
    unittest.main()
