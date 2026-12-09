"""Unit tests for the Phase 3 harness extensions (statistical fixtures, multi-slot variants, stored
evaluation, worker-backlog measurement). No stack needed."""

from __future__ import annotations

import asyncio
import contextlib
import io
import json
import sys
import time
import unittest
from collections import Counter
from datetime import datetime, timedelta, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HERE))

import bench_core  # noqa: E402
import run_bench  # noqa: E402
import scenario_a  # noqa: E402
import statistical  # noqa: E402

VARIANTS = HERE / "variants"
URL = "postgres://u:p@127.0.0.1:1/si_bench_disposable"


def _never(i: int) -> dict:
    return scenario_a.fn("eq", scenario_a.field_ref("route"), scenario_a.const(f"never_{i}"))


class ExtendedTrafficTests(unittest.TestCase):
    def test_default_traffic_is_unchanged_by_the_option(self) -> None:
        now = datetime(2026, 12, 3, tzinfo=timezone.utc)
        plain = list(scenario_a.TrafficModel(seed=7, keys=40).history("r", 50, now, timedelta(days=1)))
        self.assertEqual({k for row in plain for k in row} - {"object_id"}, {f["name"] for f in scenario_a.API_REQUEST_FIELDS})
        self.assertEqual(scenario_a.api_request_fields(False), scenario_a.API_REQUEST_FIELDS)

    def test_extended_traffic_has_positive_per_key_sizes(self) -> None:
        now = datetime(2026, 12, 3, tzinfo=timezone.utc)
        model = scenario_a.TrafficModel(seed=7, keys=40, extended_fields=True)
        rows = list(model.history("r", 2000, now, timedelta(days=1)))
        names = {f["name"] for f in scenario_a.api_request_fields(True)}
        self.assertIn("response_bytes", names)
        for row in rows:
            self.assertEqual(set(row) - {"object_id"}, names)
            self.assertGreater(row["response_bytes"], 0)
        again = list(scenario_a.TrafficModel(seed=7, keys=40, extended_fields=True).history("r", 2000, now, timedelta(days=1)))
        self.assertEqual(rows, again)
        # Keys have distinct typical sizes, so a profile per key is meaningful.
        self.assertNotEqual(model.typical_response_bytes(0), model.typical_response_bytes(1))


class VariantTests(unittest.TestCase):
    def test_single_slot_keeps_phase0_rule_set(self) -> None:
        variant = scenario_a.load_variant(run_bench.DEFAULT_VARIANT)
        old = scenario_a.scenario_a_rules("t", variant.baseline_formula, variant.slot_name, variant.slot_score)
        self.assertEqual(scenario_a.rule_set_fingerprint_payload(old),
                         scenario_a.rule_set_fingerprint_payload(variant.rules("t", "baseline")))
        self.assertEqual(old[-1].stable_id, "bench_slot")

    def test_multi_slot_rules_and_object_type_substitution(self) -> None:
        aggregate = scenario_a.aggregator("${object_type}", "request_id", "COUNT")
        variant = scenario_a.parse_variant({
            "name": "multi",
            "slot_rules": [
                {"name": "one", "baseline_formula": _never(1), "candidate_formula": scenario_a.fn("gte", aggregate, scenario_a.const(1))},
                {"name": "two", "baseline_formula": _never(2), "candidate_formula": scenario_a.fn("eq", scenario_a.const(1), scenario_a.const(1))},
            ],
        })
        rules = variant.rules("api_requests_abc", "candidate")
        self.assertEqual([r.stable_id for r in rules[-2:]], ["bench_slot_1", "bench_slot_2"])
        self.assertIn("api_requests_abc", json.dumps(rules[-2].formula))
        self.assertNotIn("${object_type}", json.dumps(rules[-2].formula))
        self.assertEqual(len(variant.rules("x", "baseline")), len(rules))

    def test_variant_refusals(self) -> None:
        novel = scenario_a.fn("is_novel", set=scenario_a.const("s"), value=scenario_a.field_ref("client_ip"),
                              lookback=scenario_a.const("P30D"))
        score = scenario_a.fn("gte", scenario_a.fn("risk_signal_score", subject_type=scenario_a.const("ip"),
                                                   value=scenario_a.field_ref("client_ip")), scenario_a.const(1))
        slot = {"name": "a", "baseline_formula": _never(1), "candidate_formula": score}
        cases = {
            "both slot keys": {"name": "x", "slot_rule": slot, "slot_rules": [slot]},
            "no slot": {"name": "x"},
            "duplicate names": {"name": "x", "slot_rules": [slot, slot], "requires": ["risk_signals"]},
            "bad mode": {"name": "x", "slot_rule": slot, "requires": ["risk_signals"], "evaluation_mode": "batch"},
            "unknown fixture": {"name": "x", "slot_rule": slot, "requires": ["risk_signals", "graph"]},
            "missing fixture": {"name": "x", "slot_rule": slot},
            "is_novel without set": {"name": "x",
                                     "slot_rule": {"name": "n", "baseline_formula": _never(1), "candidate_formula": novel}},
        }
        for label, payload in cases.items():
            with self.subTest(label), self.assertRaises(scenario_a.VariantError):
                scenario_a.parse_variant(payload)
        # is_novel answers on the inline path since 645eac4 (record marker or decision time).
        for mode in scenario_a.EVALUATION_MODES:
            ok = scenario_a.parse_variant({"name": "x", "requires": ["seen_set"], "evaluation_mode": mode,
                                           "slot_rule": {"name": "n", "baseline_formula": _never(1), "candidate_formula": novel}})
            self.assertEqual(ok.evaluation_mode, mode)

    def test_shipped_phase3_variants_reference_the_fixtures(self) -> None:
        names = {statistical.PROFILE_NAME, statistical.SEEN_SET_NAME, statistical.IP_SIGNAL["signal"], statistical.KEY_SIGNAL["signal"]}
        files = sorted(VARIANTS.glob("phase3_*.json"))
        self.assertGreaterEqual(len(files), 6)
        for path in files:
            with self.subTest(path.name):
                variant = scenario_a.load_variant(path)
                text = json.dumps([slot.candidate_formula for slot in variant.slots])
                constants = set(_constants(json.loads(text)))
                used = set().union(*(scenario_a.functions_in(s.candidate_formula) for s in variant.slots))
                self.assertTrue(used & set(scenario_a.FUNCTION_FIXTURES), "candidate must call a statistical function")
                self.assertTrue(constants & names or "has_risk_signal" not in used)
                for function in used & {"z_score", "percentile_rank", "ratio_to_baseline"}:
                    self.assertIn(statistical.PROFILE_NAME, constants, function)
                if "is_novel" in used:
                    self.assertIn(statistical.SEEN_SET_NAME, constants)
        modes = {scenario_a.load_variant(p).name: scenario_a.load_variant(p).evaluation_mode for p in files}
        # Both is_novel sequencing cases are measured.
        self.assertEqual(modes["phase3_is_novel"], "inline")
        self.assertEqual(modes["phase3_is_novel_ingested_first"], "ingest_then_inline")


def _constants(node):
    if isinstance(node, dict):
        if "constant" in node:
            yield node["constant"]
        for value in node.values():
            yield from _constants(value)
    elif isinstance(node, list):
        for value in node:
            yield from _constants(value)


class FixtureLogicTests(unittest.TestCase):
    def test_subject_indices(self) -> None:
        self.assertEqual(statistical.risk_signal_subject_indices(10, 0), [])
        self.assertEqual(statistical.risk_signal_subject_indices(10, 20), list(range(10)))
        picked = statistical.risk_signal_subject_indices(5000, 1000)
        self.assertEqual(len(picked), 1000)
        self.assertEqual(picked[0], 0)
        self.assertLess(max(picked), 5000)
        self.assertGreater(max(picked), 4000)  # spread over cold keys too, not just the hot head

    def test_seeder_rows_target_the_subjects(self) -> None:
        traffic = scenario_a.TrafficModel(seed=1, keys=100)
        rows = statistical.seeder_rows(traffic, "run", [3, 50])
        self.assertEqual([r["key_id"] for r in rows], [traffic.key_id(3), traffic.key_id(50)])
        self.assertEqual([r["client_ip"] for r in rows], [traffic.home_ip(3, 0), traffic.home_ip(50, 0)])
        self.assertEqual(len({r["object_id"] for r in rows}), 2)

    def test_requests(self) -> None:
        profile = statistical.profile_request("t", 30)
        self.assertEqual((profile["entity_field"], profile["value_field"], profile["time_field"]), ("key_id", "response_bytes", "requested_at"))
        actions = statistical.risk_signal_actions()
        self.assertEqual({a["action_type"] for a in actions}, {"set_risk_signal"})
        self.assertEqual({a["action_config"]["subject_type"] for a in actions}, {"ip", "api_key"})

    def test_wait_until_times_out_without_claiming_success(self) -> None:
        async def never_done():
            return False, {"rows": 0}

        result = asyncio.run(statistical.wait_until(never_done, 0.05, 0.01))
        self.assertFalse(result["done"])
        self.assertEqual(result["observed"], {"rows": 0})


class EvaluationSummaryTests(unittest.TestCase):
    def test_rule_evaluation_summary(self) -> None:
        outcomes = Counter({"Rule: a:hit": 2, "Rule: a:no_hit": 5, "Rule: a:skipped": 3, "Other:hit": 9})
        summary = bench_core.rule_evaluation_summary(outcomes, ["Rule: a", "Missing"])
        self.assertEqual(summary["Rule: a"]["decisions"], 10)
        self.assertEqual(summary["Rule: a"]["evaluated"], 7)
        self.assertEqual(summary["Rule: a"]["evaluated_fraction"], 0.7)
        self.assertIsNone(summary["Missing"]["evaluated_fraction"])
        self.assertNotIn("function_results", summary["Rule: a"])

    def test_skipped_executions_are_broken_down_by_stored_null_reason(self) -> None:
        # Evaluation semantics v3: z_score(...) >= 3 with too little history is null, so the rule is
        # recorded skipped and the stored null_reason says why.
        import api

        outcomes = Counter({"Z:no_hit": 4, "Z:hit": 2, "Z:skipped": 4})
        evidence = {api.skipped_evidence_key("Z", "z_score:insufficient_history"): 3,
                    api.skipped_evidence_key("Z", "z_score:no_profile_row"): 1,
                    api.skipped_evidence_key("Other", "is_novel:coverage_too_short"): 1,
                    "null_reason=insufficient_history": 3}
        summary = bench_core.rule_evaluation_summary(outcomes, ["Z"], evidence)
        self.assertEqual(summary["Z"]["evaluated_fraction"], 0.6)
        self.assertEqual(summary["Z"]["skipped_fraction"], 0.4)
        self.assertEqual(summary["Z"]["skipped_null_reasons"], {"z_score:insufficient_history": 3, "z_score:no_profile_row": 1})
        self.assertNotIn("function_results", summary["Z"])

    def test_legacy_result_evidence_is_still_summarised(self) -> None:
        # Result files written before v3 carry result[...] keys; re-summarising them keeps working.
        outcomes = Counter({"Z:no_hit": 8, "Z:hit": 2})
        evidence = {"result[Z|z_score]=value": 6, "result[Z|z_score]=null": 4, "result[Other|is_novel]=value": 1,
                    "null_reason=insufficient_history": 4}
        summary = bench_core.rule_evaluation_summary(outcomes, ["Z"], evidence)
        self.assertEqual(summary["Z"]["evaluated_fraction"], 1.0)
        self.assertEqual(summary["Z"]["function_results"], {"z_score": {"value": 6, "null": 4, "value_fraction": 0.6}})
        self.assertNotIn("skipped_null_reasons", summary["Z"])

    def test_markdown_renders_variant_compare_and_backlog(self) -> None:
        cmp = bench_core.comparison_to_dict(bench_core.compare_arms([1.0] * 600, [1.5] * 600, 5.0))
        doc = {
            "run_label": "t",
            "workloads": {
                "variant_compare": {"variants": [{"variant": {"name": "v1"}, "evaluation_mode": "stored", "levels": [
                    {"concurrency": 1, "comparison": cmp,
                     "slot_rule_evaluation": {"candidate": {"Slot": {"evaluated_fraction": 0.9, "function_results": {
                         "z_score": {"value": 3, "null": 7, "value_fraction": 0.3}}}}},
                     "evidence": {"candidate": {"result[Slot|z_score]=null": 7, "null_reason=insufficient_history": 7}}}]}]},
                "batch_ingest": {"levels": [{"concurrency": 1, "batch_size": 5, "rows_accepted": 5, "errors": {"total": 0},
                                             "rows_per_s": 1.0, "batch_latency_ms": bench_core.LatencySummary.from_samples([1.0]).__dict__,
                                             "worker_backlog": {"initial": {"rollup_deltas": 3}, "drained": True, "drain_seconds": 2.0}}]},
            },
        }
        text = bench_core.render_markdown_summary(doc)
        self.assertIn("v1", text)
        self.assertIn("Slot: 0.90, z_score valued 0.30", text)  # legacy (pre-v3) result file
        self.assertIn("null_reason=insufficient_history", text)
        self.assertNotIn("result[Slot", text)
        self.assertIn("Seconds to drain", text)


class EvidenceTests(unittest.TestCase):
    def test_evidence_details_are_counted(self) -> None:
        import api

        # v3 shape: the null z_score makes gte null (null_operand) and the rule skipped.
        payload = {"decision": {"outcome": "approve"}, "rule_executions": [
            {"rule_name": "Novel", "outcome": "hit", "evaluation": {"function": "is_novel", "return_value": True,
             "details": {"trigger_time_source": "decision_time", "null_reason": None}}},
            {"rule_name": "Z", "outcome": "skipped", "skip_reason": "gte left operand is null (z_score no_profile_row)",
             "evaluation": {"function": "gte", "details": {"null_reason": "null_operand", "null_operands": ["left operand"],
                                                           "operand_null_reasons": {"left operand": "no_profile_row"}},
                            "children": [{"function": "z_score", "details": {"null_reason": "no_profile_row"}},
                                         {"constant": 3, "return_value": 3}]}},
        ]}
        rules: dict = {}
        evidence: dict = {}
        self.assertEqual(api._collect_rule_outcomes(payload, rules, evidence), "approve")
        self.assertEqual(rules, {"Novel": "hit", "Z": "skipped"})
        self.assertEqual(evidence, {
            "trigger_time_source=decision_time": 1, "null_reason=no_profile_row": 1, "null_reason=null_operand": 1,
            "skipped[Z]=z_score:no_profile_row": 1,
        })


class AggregateTests(unittest.TestCase):
    def test_median_and_range_per_group(self) -> None:
        def run(label, p99, rows_per_s):
            return {"run_label": label, "comparable_config_fingerprint": "f", "workloads": {
                "decision_path": {"levels": [{"concurrency": 1, "throughput_per_s": 100.0, "errors": {"total": 0},
                                              "latency_ms": {"p50_ms": 5.0, "p95_ms": 7.0, "p99_ms": p99}}]},
                "batch_ingest": {"levels": [{"concurrency": 4, "rows_per_s": rows_per_s, "errors": {"total": 0}, "rows_accepted": 10,
                                             "batch_latency_ms": {"p50_ms": 1.0, "p99_ms": 2.0}}]}}}

        result = bench_core.aggregate_runs({"base": [run("a", 9.0, 10.0), run("b", 14.0, 30.0), run("c", 11.0, 20.0)],
                                            "head": [run("d", 12.0, 5.0)]})
        rows = {(r["workload"], r["level"], r["metric"]): r for r in result["aggregate"]["base"]["metrics"]}
        p99 = rows[("decision_path", 1, "p99_ms")]
        self.assertEqual((p99["median"], p99["min"], p99["max"], p99["runs"]), (11.0, 9.0, 14.0, 3))
        self.assertEqual(rows[("batch_ingest", 4, "rows_per_s")]["median"], 20.0)
        text = bench_core.render_aggregate_markdown(result)
        self.assertIn("11.00 [9.00 – 14.00], n=3", text)
        self.assertIn("12.00 [12.00 – 12.00], n=1", text)


class WorkloadTests(unittest.TestCase):
    def test_stored_mode_times_only_the_evaluation(self) -> None:
        import workloads
        from api import EvaluationOutcome

        class FakeApi:
            def __init__(self) -> None:
                self.ingested: list[str] = []

            async def ingest_one(self, row):
                await asyncio.sleep(0.03)
                self.ingested.append(row["object_id"])
                return 200

            async def evaluate_stored(self, scenario_id, object_id):
                assert object_id == self.ingested[-1], "evaluated before ingest"
                return EvaluationOutcome(rule_outcomes={"Slot": "hit"})

            async def evaluate(self, scenario_id, row):
                assert row["object_id"] == self.ingested[-1], "evaluated before ingest"
                return EvaluationOutcome(rule_outcomes={"Slot": "hit"}, evidence={"trigger_time_source=record_marker": 1})

        api = FakeApi()
        rows = workloads.RowFactory(scenario_a.TrafficModel(seed=1, keys=10), "r", "live")
        inline_first, _ = asyncio.run(workloads.closed_loop(
            workloads.evaluation_operation(api, "s", rows, "ingest_then_inline"), 1, 0.2, 0.0))
        self.assertLess(max(inline_first.latencies_ms), 20.0)
        self.assertEqual(inline_first.evidence["trigger_time_source=record_marker"], len(inline_first.latencies_ms))
        samples, _ = asyncio.run(workloads.closed_loop(workloads.evaluation_operation(api, "s", rows, "stored"), 1, 0.2, 0.0))
        self.assertTrue(samples.latencies_ms)
        self.assertLess(max(samples.latencies_ms), 20.0)  # the 30 ms ingest is excluded
        self.assertEqual(samples.rule_outcomes["Slot:hit"], len(samples.latencies_ms))
        with self.assertRaises(ValueError):
            workloads.evaluation_operation(api, "s", rows, "batch")

    def test_drain_backlog(self) -> None:
        import workloads

        values = iter([{"rollup_deltas": 4, "profile_dirty_entities": 1}, {"rollup_deltas": 1, "profile_dirty_entities": 1},
                       {"rollup_deltas": 0, "profile_dirty_entities": 0}])

        async def probe():
            return next(values)

        result = asyncio.run(workloads.drain_backlog(probe, 5.0, 0.01))
        self.assertTrue(result["drained"])
        self.assertEqual(result["initial"]["rollup_deltas"], 4)

        async def stuck():
            return {"rollup_deltas": 1}

        started = time.perf_counter()
        result = asyncio.run(workloads.drain_backlog(stuck, 0.05, 0.01))
        self.assertFalse(result["drained"])
        self.assertIsNone(result["drain_seconds"])
        self.assertLess(time.perf_counter() - started, 1.0)


class CliTests(unittest.TestCase):
    def _parse(self, *extra: str):
        args = run_bench.build_parser().parse_args(["run", "--database-url", URL, *extra])
        with contextlib.redirect_stderr(io.StringIO()):
            return run_bench.validate_run_args(args)

    def test_variant_fixture_requirements_are_enforced(self) -> None:
        variant = str(VARIANTS / "phase3_profile_zscore_percentile.json")
        with self.assertRaises(SystemExit):
            self._parse("--variant", variant)
        with self.assertRaises(SystemExit):
            self._parse("--variant", variant, "--profile")  # profile without the numeric field
        parsed = self._parse("--variant", variant, "--extended-fields", "--profile")
        self.assertEqual(parsed["variant"].name, "phase3_profile_zscore_percentile")
        # Not comparing: fixtures are not required.
        self._parse("--variant", variant, "--workloads", "batch_ingest")

    def test_setup_file_round_trip_and_compatibility(self) -> None:
        import tempfile

        with self.assertRaises(SystemExit):
            self._parse("--setup-only")
        args = run_bench.build_parser().parse_args(["run", "--database-url", URL, "--extended-fields", "--profile"])
        state = {"tenant_id": "t", "args": {k: getattr(args, k) for k in run_bench.SETUP_ARGS}}
        with tempfile.TemporaryDirectory() as tmp:
            path = str(Path(tmp) / "setup.json")
            run_bench.save_setup(path, state)
            loaded = run_bench.load_setup(path)
        self.assertEqual(loaded["tenant_id"], "t")
        run_bench.check_setup_compatible(loaded, args)
        other = run_bench.build_parser().parse_args(["run", "--database-url", URL, "--extended-fields", "--profile", "--keys", "7"])
        with self.assertRaises(SystemExit):
            run_bench.check_setup_compatible(loaded, other)

    def test_multiple_variants(self) -> None:
        files = [str(p) for p in sorted(VARIANTS.glob("phase3_*.json"))]
        flags = ["--extended-fields", "--profile", "--seen-set", "--risk-signal-subjects", "10"]
        parsed = self._parse(*[x for f in files for x in ("--variant", f)], *flags)
        self.assertEqual(len(parsed["variants"]), len(files))
        with self.assertRaises(SystemExit):
            self._parse("--variant", files[0], "--variant", files[0], *flags)
        self.assertEqual(run_bench.enabled_fixtures(run_bench.build_parser().parse_args(["run", *flags])),
                         {"extended_fields", "profile", "seen_set", "risk_signals"})


if __name__ == "__main__":
    unittest.main()
