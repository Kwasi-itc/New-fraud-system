"""Unit tests of the demo's is_novel lookback choice and rollout plan (pure functions).

Run from the repository root:
    python3 -B -m unittest discover -s tools/local-demo/tests -v
"""

from __future__ import annotations

import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import demo_novelty as novelty  # noqa: E402
import demo_specs as specs  # noqa: E402

NOW = datetime(2026, 12, 7, 17, 10, tzinfo=timezone.utc)


def live_rules(lookback: str) -> list[dict]:
    """The disbursements scenario's rules as the rules API returns them."""
    spec = next(t for t in specs.tenants(lookback) if t.slug == "disbursements")
    return [{"id": f"r{i}", "display_order": i, "name": r.name, "description": r.description, "formula": r.formula,
             "score_modifier": r.score, "rule_group": r.group, "stable_rule_id": r.stable_id}
            for i, r in enumerate(spec.rules, start=1)]


class LookbackChoiceTest(unittest.TestCase):
    def test_grows_with_the_youngest_coverage(self) -> None:
        older, younger = NOW - timedelta(hours=9), NOW - timedelta(hours=8, minutes=34)
        self.assertEqual(novelty.longest_valid_lookback([older, younger], [90, 90], NOW), "8h")
        self.assertEqual(novelty.longest_valid_lookback([NOW - timedelta(days=3, hours=5)], [90], NOW), "72h")

    def test_minimum_right_after_seed(self) -> None:
        self.assertEqual(novelty.longest_valid_lookback([NOW - timedelta(minutes=2)], [90], NOW), "15m")
        self.assertEqual(novelty.longest_valid_lookback([], [], NOW), "15m")

    def test_capped_by_retention(self) -> None:
        self.assertEqual(novelty.longest_valid_lookback([NOW - timedelta(days=200)], [90, 30], NOW), "720h")


class RolloutPlanTest(unittest.TestCase):
    def test_same_lookback_plans_nothing(self) -> None:
        self.assertEqual(novelty.plan_lookback_rollout(live_rules("8h"), "8h"), [])

    def test_only_the_lookback_constants_change(self) -> None:
        rules = live_rules("15m")
        changes = novelty.plan_lookback_rollout(rules, "8h")
        novel_rules = [r for r in rules if "is_novel" in repr(r["formula"])]
        self.assertEqual([c.rule["id"] for c in changes], [r["id"] for r in novel_rules])
        self.assertEqual(len(changes), 2)
        target = {r.name: r for r in next(t for t in specs.tenants("8h") if t.slug == "disbursements").rules}
        for change in changes:
            self.assertEqual(change.formula, target[change.rule["name"]].formula)
            self.assertEqual(change.description, target[change.rule["name"]].description)
            self.assertEqual(novelty.lookbacks(change.formula), {"8h"})
            # The rule as stored is untouched (the plan works on copies).
            self.assertEqual(novelty.lookbacks(change.rule["formula"]), {"15m"})
        # Applying the plan gives rules that plan nothing more (idempotent).
        applied = [dict(r) for r in rules]
        for change in changes:
            row = next(r for r in applied if r["id"] == change.rule["id"])
            row["formula"], row["description"] = change.formula, change.description
        self.assertEqual(novelty.plan_lookback_rollout(applied, "8h"), [])
        self.assertTrue(novelty.same_rules_except_lookback(applied, rules, "8h"))
        self.assertFalse(novelty.same_rules_except_lookback(applied, rules, "24h"))
        self.assertFalse(novelty.same_rules_except_lookback(applied[:-1], rules, "8h"))

    def test_wallet_rule_with_two_novelty_calls(self) -> None:
        spec = next(t for t in specs.tenants("15m") if t.slug == "wallet-api")
        rule = next(r for r in spec.rules if "is_novel" in repr(r.formula))
        changed = novelty.with_lookback(rule.formula, "48h")
        self.assertEqual(novelty.lookbacks(changed), {"48h"})
        self.assertEqual(changed, next(r for r in specs.tenants("48h")[0].rules if r.name == rule.name).formula)


if __name__ == "__main__":
    unittest.main()
