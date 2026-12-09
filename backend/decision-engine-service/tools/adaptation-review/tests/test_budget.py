from copy import deepcopy
import unittest

from adaptation_review.budget import PRIORITY_ORDER, BundleTooLarge, fit_bundle
from adaptation_review.evidence import evidence_index
from adaptation_review.schema import canonical
from adaptation_review.scoring import DEFAULT_SCORING_POLICY

OUTCOMES = ("approve", "review", "block_and_review", "decline")


def large_bundle(decisions_per_outcome=30, rules=20, signal_bytes=20000):
    """A synthetic tenant: full decision samples, many rules per decision and
    oversized JSON payloads, shaped like Store.collect output."""
    decisions, executions = [], []
    for outcome in OUTCOMES:
        for n in range(decisions_per_outcome):
            identifier = f"{outcome}-{n:03d}"
            decisions.append({"id": identifier, "evidence_id": "decision:" + identifier, "object_id": "txn-" + identifier,
                              "object_type": "transactions", "outcome": outcome, "scenario_id": "s1",
                              "scenario_iteration_id": "it-" + outcome, "fields": {"amount": n, "currency": "USD"}})
            for rule in range(rules):
                executions.append({"id": f"{identifier}-r{rule:02d}", "decision_id": identifier, "rule_id": f"rule-{rule}",
                                   "rule_name": f"Rule {rule} with a descriptive name", "outcome": "hit" if rule < 2 else "no_hit",
                                   "score_modifier": rule, "skip_reason": ""})
    executions.sort(key=lambda row: (row["decision_id"], row["id"]))
    bundle = {
        "contract_version": 4, "tenant_id": "tenant", "run_id": "run", "window": {"from": "a", "to": "b"},
        "contract": {"model": {"Tables": {}}, "rule_functions": [{"name": "f" * 200}] * 20},
        "scoring_policy": dict(DEFAULT_SCORING_POLICY),
        "revision_requests": [{"feedback_id": "fb-requested", "proposal_id": "p-old", "revision": 1, "content": {"title": "old"}}],
        "active_scenarios": [{"id": "s1", "live_iteration_id": "it-decline"}],
        "active_rules": [{"id": "rule-0", "iteration_id": "it-decline", "formula": {}}],
        "historical_iterations": [{"id": "it-" + outcome} for outcome in OUTCOMES],
        "historical_rules": [{"id": f"h-{outcome}", "iteration_id": "it-" + outcome} for outcome in OUTCOMES],
        "decisions": decisions, "rule_executions": executions,
        "ingestion_examples": [{"id": f"ing-{n:03d}", "evidence_id": f"ingestion:ing-{n:03d}", "object_type": "transactions",
                                "fields": {"amount": n}} for n in range(120)],
        "investigator_reviews": [{"id": f"rv-{n}", "status": "approve", "findings": "x" * 300} for n in range(40)],
        "monitor_signals": [{"id": f"sig-{n}", "evidence_id": f"monitor_signal:sig-{n}", "evidence": {"detail": "y" * signal_bytes}} for n in range(5)],
        "feedback": [{"id": "fb-requested", "proposal_id": "p-old", "revision": 1, "action": "request_revision"}]
                    + [{"id": f"fb-{n}", "proposal_id": f"p-{n}", "revision": 1, "action": "reject"} for n in range(40)],
        "feedback_proposals": [{"proposal_id": f"p-{n}", "revision": 1, "content": {"title": "z" * 500}} for n in range(40)],
        "prior_proposals": [{"id": f"prior-{n}", "status": "pending", "revision": 1, "content": {"definition": "w" * 6000}} for n in range(10)],
        "statistics": {"groups": [{"period": "baseline" if n % 2 else "analysis", "source": "decisions", "count": n,
                                   "evidence_id": f"statistic:{n}"} for n in range(200)],
                       "hourly_totals": [{"source": "decisions", "hour": str(n), "count": n} for n in range(24)]},
        "coverage": {"limitations": ["collector limitation"], "history_truncated": {}},
    }
    evidence_index(bundle, annotate=True)   # as Store.collect leaves rows
    return bundle


def size(value):
    return len(canonical(value).encode())


class BudgetTests(unittest.TestCase):
    def assert_intact(self, bundle):
        decisions = {row["id"] for row in bundle["decisions"]}
        self.assertTrue(all(row["decision_id"] in decisions for row in bundle["rule_executions"]))
        self.assertEqual({row["id"] for row in bundle["historical_iterations"]}, {row["scenario_iteration_id"] for row in bundle["decisions"]})
        self.assertTrue({row["iteration_id"] for row in bundle["historical_rules"]} <= {row["id"] for row in bundle["historical_iterations"]})
        referenced = {(row["proposal_id"], row["revision"]) for row in bundle["feedback"]}
        self.assertTrue(all((row["proposal_id"], row["revision"]) in referenced for row in bundle["feedback_proposals"]))
        self.assertEqual(bundle["evidence_ids"], sorted(evidence_index(bundle)))
        # Requested revisions must still be answerable.
        self.assertIn("fb-requested", {row["id"] for row in bundle["feedback"]})

    def test_bundle_within_budget_is_unchanged_apart_from_the_budget_note(self):
        source = large_bundle(decisions_per_outcome=2, rules=2, signal_bytes=10)
        fitted, note = fit_bundle(deepcopy(source), 10_000_000)
        self.assertFalse(note["trimmed"])
        self.assertEqual((note["sections"], note["payloads_omitted"]), ([], []))
        self.assertEqual(fitted["decisions"], source["decisions"])
        self.assertEqual(fitted["coverage"]["limitations"], ["collector limitation"])
        self.assertEqual(fitted["coverage"]["budget"]["priority_order"], PRIORITY_ORDER)

    def test_large_bundle_is_trimmed_lowest_priority_first_and_deterministically(self):
        source = large_bundle()
        collected = size(source)
        for budget in (collected - 50_000, 250_000, 120_000, 60_000, 40_000):
            with self.subTest(budget=budget):
                fitted, note = fit_bundle(deepcopy(source), budget)
                again, _ = fit_bundle(deepcopy(source), budget)
                self.assertLessEqual(size(fitted), budget)
                self.assertEqual(canonical(fitted), canonical(again))
                self.assertTrue(note["trimmed"])
                self.assertEqual(fitted["coverage"]["budget"], note)
                self.assertIn("coverage.budget", fitted["coverage"]["limitations"][-1])
                self.assert_intact(fitted)
                trimmed = {row["section"]: row for row in note["sections"]}
                self.assertIn("rule_executions", trimmed)
                # Mandatory content survives every budget.
                for name in ("contract", "revision_requests", "active_scenarios", "active_rules", "scoring_policy", "window"):
                    self.assertEqual(fitted[name], source[name])
                self.assertEqual(fitted["statistics"]["hourly_totals"], source["statistics"]["hourly_totals"])
                # Lower-priority sections are reduced before higher-priority ones.
                if "decisions" in trimmed:
                    self.assertIn("ingestion_examples", trimmed)
                    self.assertTrue(note["payloads_omitted"])
                    self.assertLessEqual(len(fitted["rule_executions"]), sum(row["outcome"] == "hit" for row in source["rule_executions"]))

    def test_first_reduction_keeps_matched_rule_results_and_every_decision(self):
        source = large_bundle()
        fitted, note = fit_bundle(deepcopy(source), size(source) - 50_000)
        self.assertEqual([row["section"] for row in note["sections"]], ["rule_executions"])
        self.assertEqual(fitted["decisions"], source["decisions"])
        hits = [row for row in source["rule_executions"] if row["outcome"] == "hit"]
        self.assertTrue(all(row in fitted["rule_executions"] for row in hits))
        self.assertEqual(fitted["rule_executions"], sorted(fitted["rule_executions"], key=lambda row: (row["decision_id"], row["id"])))

    def test_decisions_are_trimmed_round_robin_with_higher_risk_outcomes_first(self):
        source = large_bundle(signal_bytes=10)
        fitted, note = fit_bundle(deepcopy(source), 45_000)
        kept = [row["outcome"] for row in fitted["decisions"]]
        counts = {outcome: kept.count(outcome) for outcome in OUTCOMES}
        self.assertLessEqual(max(counts.values()) - min(counts.values()), 1)
        if len(set(counts.values())) > 1:
            self.assertGreaterEqual(counts["decline"], counts["approve"])

    def test_oversized_payloads_are_replaced_by_a_marker(self):
        source = large_bundle()
        fitted, note = fit_bundle(deepcopy(source), 120_000)
        omitted = {row["section"]: row for row in note["payloads_omitted"]}
        self.assertEqual(omitted["monitor_signals"]["rows"], len(fitted["monitor_signals"]))
        self.assertEqual(fitted["monitor_signals"][0]["evidence"]["omitted"], True)
        self.assertEqual(fitted["monitor_signals"][0]["id"], source["monitor_signals"][0]["id"])
        self.assertIn("monitor_signal:sig-0", fitted["evidence_ids"])

    def test_rule_outcomes_lose_only_their_tail_before_examples_and_history_are_emptied(self):
        from adaptation_review.rule_outcomes import case_outcomes
        source = large_bundle(signal_bytes=10)
        cases = case_outcomes({"cases": 30, "open": 5, "confirmed_risk": 18, "false_positive": 6, "valuable_alert": 1, "decisions_in_cases": 40})
        # Collector order: most resolved cases first.
        source["rule_outcomes"] = {
            "window": {"from": "a", "to": "b"}, "counting": {"min_resolved_for_precision": 20},
            "rules": [{"evidence_id": f"rule_outcome:s1:rule-{n}", "scenario_id": "s1", "rule_id": f"rule-{n}", "rule_name": "Rule " * 20,
                       "executions": 100, "hits": 10, "cases": cases} for n in range(60)],
            "anomaly_bands": [{"evidence_id": f"anomaly_outcome:s1:alias-{n}:90_100", "scenario_id": "s1", "alias": f"alias-{n}",
                               "band": "90_100", "cases": cases} for n in range(40)],
            "scenarios": [{"evidence_id": "scenario_outcome:s1", "scenario_id": "s1", "cases": cases}],
        }
        self.assertEqual(cases["precision"], 0.75)
        outcomes_bytes = size(source["rule_outcomes"])
        # A budget that needs history trimmed but not emptied keeps every rule outcome.
        fitted, note = fit_bundle(deepcopy(source), 60_000 + outcomes_bytes)
        self.assertEqual(fitted["rule_outcomes"], source["rule_outcomes"])
        self.assertNotIn("rule_outcomes.rules", {row["section"] for row in note["sections"]})
        # A tight budget trims bands before rules, and keeps the best-ranked rows.
        fitted, note = fit_bundle(deepcopy(source), 25_000)
        trimmed = {row["section"]: row for row in note["sections"]}
        self.assertIn("rule_outcomes.anomaly_bands", trimmed)
        kept = fitted["rule_outcomes"]["rules"]
        self.assertGreaterEqual(len(kept), 20)
        self.assertEqual(kept, source["rule_outcomes"]["rules"][:len(kept)])
        self.assertEqual(fitted["rule_outcomes"]["window"], source["rule_outcomes"]["window"])
        self.assertEqual(fitted["rule_outcomes"]["scenarios"], source["rule_outcomes"]["scenarios"])
        self.assertIn("rule_outcome:s1:rule-0", fitted["evidence_ids"])
        self.assertNotIn(f"rule_outcome:s1:rule-{len(kept)}", fitted["evidence_ids"])
        self.assertEqual(fitted["evidence_ids"], sorted(evidence_index(fitted)))

    def test_fails_clearly_when_mandatory_content_cannot_fit(self):
        source = large_bundle()
        mandatory = size({key: source[key] for key in ("contract", "revision_requests")})
        with self.assertRaises(BundleTooLarge) as raised:
            fit_bundle(deepcopy(source), mandatory)
        self.assertIn("mandatory content", str(raised.exception))


if __name__ == "__main__":
    unittest.main()
