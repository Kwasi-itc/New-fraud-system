"""Unit tests for the harness tidy: v3 skipped-execution accounting, fingerprint version 2, run
profiles, the Phase 3 verdict rule and the matrix command. No stack needed."""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HERE))

import api  # noqa: E402
import bench_core  # noqa: E402
import matrix  # noqa: E402
import run_bench  # noqa: E402
import scenario_a  # noqa: E402

VARIANTS = HERE / "variants"
RESULTS = HERE / "results" / "phase3"
URL = "postgres://u:p@127.0.0.1:1/si_bench_disposable"


def run_args(*extra: str, profile: str = "laptop") -> argparse.Namespace:
    return run_bench.build_parser(profile).parse_args(["run", "--database-url", URL, *extra])


def load(name: str) -> dict:
    return json.loads((RESULTS / name).read_text(encoding="utf-8"))


class SkipCauseTests(unittest.TestCase):
    def test_origin_of_the_null_is_the_function_reason_not_null_operand(self) -> None:
        execution = {"outcome": "skipped", "evaluation": {
            "function": "and", "details": {"null_reason": "null_operand"}, "children": [
                {"function": "gte", "details": {"null_reason": "null_operand"}, "children": [
                    {"function": "z_score", "details": {"null_reason": "insufficient_history"}}, {"constant": 3}]},
                {"function": "eq", "details": {"null_reason": "null_operand"}, "children": [
                    {"function": "is_novel", "details": {"null_reason": "coverage_too_short"}}, {"constant": True}]}]}}
        self.assertEqual(api.skip_cause(execution), "is_novel:coverage_too_short+z_score:insufficient_history")

    def test_falls_back_to_the_skip_reason_suffix_then_unattributed(self) -> None:
        self.assertEqual(api.skip_cause({"skip_reason": "gte left operand is null (z_score insufficient_history)"}),
                         "z_score:insufficient_history")
        self.assertEqual(api.skip_cause({"skip_reason": "add right operand is null", "evaluation": None}), api.UNATTRIBUTED_SKIP)
        self.assertEqual(api.skip_cause({}), api.UNATTRIBUTED_SKIP)

    def test_only_skipped_executions_produce_rule_evidence(self) -> None:
        payload = {"rule_executions": [
            {"rule_name": "A", "outcome": "no_hit", "evaluation": {"function": "z_score", "details": {"null_reason": "x"}}},
            {"rule_name": "A", "outcome": "skipped", "skip_reason": "gte left operand is null (ratio_to_baseline no_profile_row)"},
        ]}
        evidence: dict = {}
        api._collect_rule_outcomes(payload, {}, evidence)
        self.assertEqual(evidence.get("skipped[A]=ratio_to_baseline:no_profile_row"), 1)
        self.assertFalse(any(key.startswith(api.LEGACY_RESULT_EVIDENCE_PREFIX) for key in evidence))

    def test_rule_names_with_brackets_round_trip(self) -> None:
        key = api.skipped_evidence_key("Rule [a]", "z_score:insufficient_history")
        self.assertTrue(bench_core.is_rule_evidence_key(key))
        summary = bench_core.rule_evaluation_summary({"Rule [a]:skipped": 1}, ["Rule [a]"], {key: 1})
        self.assertEqual(summary["Rule [a]"]["skipped_null_reasons"], {"z_score:insufficient_history": 1})


class OldResultFilesStayReadableTests(unittest.TestCase):
    def test_every_recorded_result_file_renders(self) -> None:
        for path in sorted(RESULTS.glob("2026*.json")):
            with self.subTest(path.name):
                bench_core.render_markdown_summary(json.loads(path.read_text(encoding="utf-8")))

    def test_resummarising_a_pre_v3_level_reproduces_its_function_results(self) -> None:
        level = load("20261203T120927Z-phase3_profile_zscore_percentile_c1.json")["workloads"]["tier1_compare"]["levels"][0]
        names = list(level["slot_rule_evaluation"]["candidate"])
        again = bench_core.rule_evaluation_summary(level["rule_outcomes"]["candidate"], names, level["evidence"]["candidate"])
        for name in names:
            stored = level["slot_rule_evaluation"]["candidate"][name]
            self.assertEqual(again[name]["function_results"], stored["function_results"])
            self.assertEqual(again[name]["evaluated_fraction"], stored["evaluated_fraction"])

    def test_aggregate_of_recorded_runs_gives_the_summary_verdicts(self) -> None:
        # results/phase3/SUMMARY.md "Item 2 verdicts": (a) c=1 met, (b) c=1 met (paired -4.7, -0.4),
        # (d) c=50 not met, (e) c=1 not determinable.
        groups = {name: [load(file)] for name, file in {
            "a1": "20261203T120651Z-phase3_risk_signals_c1.json",
            "b1": "20261203T120927Z-phase3_profile_zscore_percentile_c1.json",
            "d50": "20261203T123715Z-phase3_ratio_to_baseline_c50.json",
            "e1": "20261203T122300Z-phase3_combined_c1.json",
        }.items()}
        result = bench_core.aggregate_runs(groups)["aggregate"]
        combined = {group: result[group]["verdicts"][0]["combined"] for group in groups}
        self.assertEqual(combined, {"a1": "met", "b1": "met", "d50": "not_met", "e1": "not_determinable"})
        rows = {(r["workload"], r["metric"]): r for r in result["b1"]["metrics"]}
        self.assertEqual(rows[("tier1_compare:phase3_profile_zscore_percentile", "paired_round_delta_p99_max_ms")]["median"], -0.414)
        self.assertEqual(rows[("tier1_compare:phase3_profile_zscore_percentile", "candidate_slot_min_evaluated_fraction")]["median"], 1.0)
        self.assertIn("Budget verdicts", bench_core.render_aggregate_markdown({"aggregate": result}))

    def test_recorded_fingerprints_are_kept_and_warned_about_as_version_1(self) -> None:
        docs = [load("20261203T082931Z-item1_base_r1.json"), load("20261203T084022Z-item1_base_r4.json")]
        self.assertEqual(docs[0]["comparable_config_fingerprint"], "18eae50d71eb50f4")
        self.assertEqual({bench_core.fingerprint_version(doc) for doc in docs}, {1})
        (warning,) = bench_core.fingerprint_warnings("base", docs)
        self.assertIn("before fingerprint version 2", warning)


class VerdictRuleTests(unittest.TestCase):
    def test_paired_rounds(self) -> None:
        blocks = [{"arm": "baseline", "p99_ms": 10.0}, {"arm": "candidate", "p99_ms": 13.0},
                  {"arm": "candidate", "p99_ms": 15.0}, {"arm": "baseline", "p99_ms": 12.0},
                  {"arm": "baseline", "p99_ms": 10.0}, {"arm": "candidate", "p99_ms": None},
                  {"arm": "candidate", "p99_ms": 9.0}, {"arm": "baseline", "p99_ms": 10.0},
                  {"arm": "baseline", "p99_ms": 1.0}]  # an incomplete trailing round is ignored
        self.assertEqual(bench_core.paired_round_deltas(blocks), [3.0, None])

    def test_budget_verdict(self) -> None:
        self.assertEqual(bench_core.budget_verdict("within_budget", [1.0, 4.9], 5.0), "met")
        self.assertEqual(bench_core.budget_verdict("within_budget", [1.0, 5.1], 5.0), "not_determinable")
        self.assertEqual(bench_core.budget_verdict("within_budget", [1.0, None], 5.0), "not_determinable")
        self.assertEqual(bench_core.budget_verdict("within_budget", [], 5.0), "not_determinable")
        self.assertEqual(bench_core.budget_verdict("exceeds_budget", [0.0], 5.0), "not_met")
        self.assertEqual(bench_core.budget_verdict("inconclusive", [0.0], 5.0), "not_determinable")
        self.assertEqual(bench_core.combined_budget_verdict(["met"] * 3), "met")
        self.assertEqual(bench_core.combined_budget_verdict(["not_met"] * 3), "not_met")
        self.assertEqual(bench_core.combined_budget_verdict(["met", "met", "not_determinable"]), "not_determinable")
        self.assertEqual(bench_core.combined_budget_verdict([]), "not_determinable")


class FingerprintTests(unittest.TestCase):
    def setUp(self) -> None:
        self.variants = [scenario_a.load_variant(str(VARIANTS / "phase3_ratio_to_baseline.json"))]

    def config(self, *extra: str, workloads: tuple[str, ...] = ("decision_path", "tier1_compare", "batch_ingest")) -> dict:
        args = run_args("--extended-fields", "--profile", *extra)
        return run_bench.comparable_config(args, list(workloads), self.variants)

    def test_random_table_name_is_not_part_of_the_fingerprint(self) -> None:
        # Version 1 hashed the formulas with the run's table name: two runs never matched.
        old = [scenario_a.rule_set_fingerprint_payload(self.variants[0].rules(f"api_requests_{suffix}", "baseline"))
               for suffix in ("1a2b3c4d", "5e6f7a8b")]
        self.assertNotEqual(bench_core.fingerprint(old[0]), bench_core.fingerprint(old[1]))
        config = self.config()
        self.assertEqual(bench_core.fingerprint(config), bench_core.fingerprint(self.config()))
        text = json.dumps(config)
        self.assertNotIn("api_requests_", text)
        self.assertIn(run_bench.OBJECT_TYPE_PLACEHOLDER, text)
        self.assertEqual(config["fingerprint_version"], bench_core.FINGERPRINT_VERSION)

    def test_real_workload_changes_change_the_fingerprint(self) -> None:
        base = bench_core.fingerprint(self.config())
        for extra in (("--ingest-batches", "41"), ("--compare-concurrency", "1,50,200"), ("--duration", "31"),
                      ("--history-rows", "100001"), ("--measure-worker-backlog",), ("--background-tenants", "1"),
                      ("--compare-block", "16")):
            with self.subTest(extra):
                self.assertNotEqual(bench_core.fingerprint(self.config(*extra)), base)
        self.assertNotEqual(bench_core.fingerprint(self.config(workloads=("decision_path",))), base)
        other = [scenario_a.load_variant(str(VARIANTS / "phase3_ratio_to_baseline_isolated.json"))]
        args = run_args("--extended-fields", "--profile")
        self.assertNotEqual(bench_core.fingerprint(run_bench.comparable_config(args, ["decision_path", "tier1_compare", "batch_ingest"], other)), base)

    def test_feature_flags_and_build_labels_are_not_part_of_it(self) -> None:
        # compare/aggregate exist to compare exactly these.
        self.assertEqual(bench_core.fingerprint(self.config("--feature-flag", "X=1", "--service-build", "b")),
                         bench_core.fingerprint(self.config()))

    def test_group_warnings_by_version(self) -> None:
        v2 = {"comparable_config_fingerprint_version": 2}
        self.assertEqual(bench_core.fingerprint_warnings("g", [{**v2, "comparable_config_fingerprint": "a"}] * 3), [])
        (mixed,) = bench_core.fingerprint_warnings("g", [{"comparable_config_fingerprint": "a"},
                                                         {**v2, "comparable_config_fingerprint": "b"}])
        self.assertIn("mixes fingerprint versions [1, 2]", mixed)
        (real,) = bench_core.fingerprint_warnings("g", [{**v2, "comparable_config_fingerprint": "a"},
                                                        {**v2, "comparable_config_fingerprint": "b"}])
        self.assertEqual(real, "group g mixes comparable-config fingerprints ['a', 'b']")

    def test_compare_explains_version_1_mismatches(self) -> None:
        level = {"concurrency": 1, "samples_ms": [1.0] * 10, "errors": {"total": 0}, "throughput_per_s": 1.0}
        a = {"comparable_config_fingerprint": "x", "workloads": {"decision_path": {"levels": [level]}}}
        b = {"comparable_config_fingerprint": "y", "comparable_config_fingerprint_version": 2,
             "workloads": {"decision_path": {"levels": [level]}}}
        with self.assertRaises(SystemExit) as caught:
            run_bench.compare_result_files(a, b, "decision_path", 5.0, "s", False)
        self.assertIn("before fingerprint version 2", str(caught.exception))

    def test_semantics_warning(self) -> None:
        self.assertEqual(run_bench.semantics_warnings({"s1": "v3", "s2": "v3"}), [])
        (warning,) = run_bench.semantics_warnings({"s1": "v3", "s2": "v2", "s3": None})
        self.assertIn("['None', 'v2']", warning)


class RunProfileTests(unittest.TestCase):
    def test_laptop_profile_keeps_the_original_defaults(self) -> None:
        args = run_args()
        self.assertEqual((args.run_profile, args.duration, args.compare_concurrency, args.ingest_batches),
                         ("laptop", 30.0, "1,50", 40))

    def test_server_profile_and_explicit_overrides(self) -> None:
        args = run_args(profile="server")
        self.assertEqual((args.decision_concurrency, args.compare_concurrency, args.ingest_concurrency, args.duration),
                         ("1,50,200", "1,50,200", "1,4,50,200", 60.0))
        self.assertEqual(run_args("--duration", "5", profile="server").duration, 5.0)
        run_bench.validate_run_args(args)

    def test_profile_is_selected_from_argv_or_environment(self) -> None:
        self.assertEqual(run_bench.selected_run_profile(["run", "--run-profile", "server"]), "server")
        with mock.patch.dict(os.environ, {"SI_BENCH_RUN_PROFILE": "server"}):
            self.assertEqual(run_bench.selected_run_profile(["run"]), "server")
        with self.assertRaises(SystemExit):
            run_bench.selected_run_profile(["run", "--run-profile", "desktop"])

    def test_profiles_only_set_known_options(self) -> None:
        known = vars(run_args())
        for name, values in run_bench.RUN_PROFILES.items():
            self.assertEqual(set(values) - set(known), set(), name)


def plan(**overrides) -> matrix.MatrixPlan:
    options = dict(run_profile="server", repetitions=3, items=matrix.ITEMS, variants=matrix.PHASE3_VARIANTS,
                   variants_dir=VARIANTS, feature_flags=["ENABLE_ROLLUP_AGGREGATES=true"], service_build="b")
    options.update(overrides)
    return matrix.plan_matrix(**options)


class MatrixPlanTests(unittest.TestCase):
    def test_full_matrix_shape(self) -> None:
        p = plan()
        variants = len(matrix.PHASE3_VARIANTS)
        self.assertEqual(len(p.steps), 3 * 3 + 1 + 3 * variants)
        labels = [step.label for step in p.steps]
        self.assertEqual(len(labels), len(set(labels)))
        for step in p.steps:
            args = run_bench.build_parser("server").parse_args(["run", "--database-url", URL, *step.argv])
            run_bench.validate_run_args(args)  # every step is a valid `run`
            self.assertEqual(args.run_profile, "server")
            self.assertIn("ENABLE_ROLLUP_AGGREGATES=true", args.feature_flag)
        groups = {step.group for step in p.steps}
        self.assertEqual(groups, {None, "item1", "item3_with", "item3_without", *(f"item2_{v}" for v in matrix.PHASE3_VARIANTS)})
        for group in groups - {None}:
            self.assertEqual(sum(step.group == group for step in p.steps), 3, group)

    def test_item2_runs_reuse_one_setup_with_the_same_setup_arguments(self) -> None:
        steps = [step for step in plan(items=("item2",)).steps]
        setup, runs = steps[0], steps[1:]
        self.assertIn("--setup-only", setup.argv)
        parser = run_bench.build_parser("server")
        recorded = {name: getattr(parser.parse_args(["run", *setup.argv]), name) for name in run_bench.SETUP_ARGS}
        for step in runs:
            self.assertEqual(step.depends_on, setup.label)
            args = parser.parse_args(["run", *step.argv])
            run_bench.check_setup_compatible({"args": recorded}, args)
            self.assertEqual(len(args.variant), 1)
            self.assertEqual(args.compare_concurrency, "1,50,200")
        firsts = [runs[i * len(matrix.PHASE3_VARIANTS)].label for i in range(3)]
        self.assertEqual(firsts, ["p3_risk_signals_r1", "p3_profile_zscore_percentile_r2", "p3_is_novel_r3"])

    def test_item3_alternates_the_arm_order(self) -> None:
        labels = [step.label for step in plan(items=("item3",)).steps]
        self.assertEqual(labels, ["p3_ingest_without_r1", "p3_ingest_with_r1", "p3_ingest_with_r2",
                                  "p3_ingest_without_r2", "p3_ingest_without_r3", "p3_ingest_with_r3"])
        with_step = plan(items=("item3",)).steps[1]
        self.assertIn("--profile", with_step.argv)
        self.assertIn("--measure-worker-backlog", with_step.argv)

    def test_refusals(self) -> None:
        with self.assertRaises(ValueError):
            plan(repetitions=0)
        with self.assertRaises(ValueError):
            plan(items=("item9",))
        with self.assertRaises(ValueError):
            plan(variants=())

    def test_estimate_counts_measured_time_only(self) -> None:
        one = plan(items=("item1",), repetitions=1)
        # server: 3 decision levels x (60 + 10) + 2 request rates x (60 + 10)
        self.assertEqual(matrix.estimated_measured_seconds(one), 3 * 70 + 2 * 70)
        setup_only = plan(items=("item2",), repetitions=1, variants=("phase3_is_novel",))
        # 3 levels x 2 rounds x 4 blocks x (20 + 3)
        self.assertEqual(matrix.estimated_measured_seconds(setup_only), 3 * 2 * 4 * 23)

    def test_dry_run_prints_the_plan_without_io(self) -> None:
        out = io.StringIO()
        with contextlib.redirect_stdout(out), mock.patch.object(matrix.subprocess, "run", side_effect=AssertionError):
            self.assertEqual(run_bench.main(["matrix", "--dry-run", "--repetitions", "1", "--items", "item1"]), 0)
        self.assertIn("p3_item1_r1", out.getvalue())
        self.assertIn("1 steps", out.getvalue())


class MatrixPreflightTests(unittest.TestCase):
    ENV = {"SI_BENCH_DATABASE_URL": URL, "DATA_MODEL_URL": "http://dm", "INGESTION_URL": "http://in",
           "DECISION_ENGINE_URL": "http://de", "SI_BENCH_TOKEN_COMMAND": "fixture.sh token"}

    def test_ready(self) -> None:
        self.assertEqual(matrix.preflight(plan(), ["ENABLE_ROLLUP_AGGREGATES=true"], self.ENV), [])

    def test_problems(self) -> None:
        env = {**self.ENV, "SI_BENCH_DATABASE_URL": "postgres://u:p@h/fraud"}
        del env["DATA_MODEL_URL"], env["SI_BENCH_TOKEN_COMMAND"]
        problems = matrix.preflight(plan(repetitions=1), [], env)
        text = "\n".join(problems)
        for expected in ("DATA_MODEL_URL", "disposable marker", "SI_BENCH_TOKEN_COMMAND", "ENABLE_ROLLUP_AGGREGATES=true",
                         "--repetitions 1"):
            self.assertIn(expected, text)
        self.assertEqual(matrix.preflight(plan(items=("item1",), repetitions=1), [], self.ENV, allow_fewer_repetitions=True), [])

    def test_feature_flags_from_environment(self) -> None:
        with mock.patch.dict(os.environ, {"SI_BENCH_FEATURE_FLAGS": "ENABLE_ROLLUP_AGGREGATES=true, PROFILE_REFRESH_INTERVAL=30s"}):
            self.assertEqual(matrix.resolve_feature_flags(None), ["ENABLE_ROLLUP_AGGREGATES=true", "PROFILE_REFRESH_INTERVAL=30s"])
        self.assertEqual(matrix.resolve_feature_flags(["A=1"]), ["A=1"])


def fake_result(item_label: str, rows_per_s: float) -> dict:
    return {"run_label": item_label, "comparable_config_fingerprint": "f", "comparable_config_fingerprint_version": 2,
            "workloads": {"batch_ingest": {"levels": [{"concurrency": 4, "rows_per_s": rows_per_s, "errors": {"total": 0},
                                                       "rows_accepted": 1, "batch_latency_ms": {"p50_ms": 1.0, "p99_ms": 2.0}}]}}}


class MatrixExecutionTests(unittest.TestCase):
    def test_failed_setup_skips_dependants_and_resume_reuses_results(self) -> None:
        p = plan(items=("item2", "item3"), repetitions=1, variants=("phase3_is_novel",))
        calls: list[str] = []

        def runner(fail_setup: bool):
            def run(step: matrix.Step, matrix_dir: Path) -> int:
                calls.append(step.label)
                if step.group is None:
                    if fail_setup:
                        return 1
                    (matrix_dir / "item2" / "setup.json").write_text("{}", encoding="utf-8")
                    return 0
                rows = 900.0 if step.group == "item3_with" else 1000.0
                (matrix_dir / step.output_dir / f"20990101T000000Z-{step.label}.json").write_text(
                    json.dumps(fake_result(step.label, rows)), encoding="utf-8")
                return 0
            return run

        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            first = matrix.execute_steps(p, directory, runner(fail_setup=True), resume=False)
            status = {item.label: item.status for item in first}
            self.assertEqual(status, {"p3_ingest_without_r1": "succeeded", "p3_ingest_with_r1": "succeeded",
                                      "p3_stat_setup": "failed", "p3_is_novel_r1": "skipped_dependency_failed"})
            calls.clear()
            second = matrix.execute_steps(p, directory, runner(fail_setup=False), resume=True)
            self.assertEqual(calls, ["p3_stat_setup", "p3_is_novel_r1"])
            self.assertEqual([item.status for item in second], ["reused", "reused", "succeeded", "succeeded"])
            groups = matrix.group_documents(p, second, directory)
            self.assertEqual(sorted(groups), ["item2_phase3_is_novel", "item3_with", "item3_without"])
            overhead = matrix.ingest_overhead(bench_core.aggregate_runs(groups)["aggregate"])
            self.assertEqual(overhead, [{"concurrency": 4, "rows_per_s_without": 1000.0, "rows_per_s_with": 900.0,
                                         "change_pct": -10.0}])
            summary = matrix.render_summary(p, second, "", overhead, [])
            self.assertIn("| 4 | 1000.0 | 900.0 | -10.0 % |", summary)

    def test_a_zero_exit_without_a_result_file_is_a_failure(self) -> None:
        p = plan(items=("item1",), repetitions=1)
        with tempfile.TemporaryDirectory() as tmp:
            (result,) = matrix.execute_steps(p, Path(tmp), lambda step, d: 0, resume=False)
        self.assertEqual(result.status, "failed")

    def test_child_processes_get_connection_settings_only_through_the_environment(self) -> None:
        p = plan(items=("item1",), repetitions=1)
        env = {"SI_BENCH_DATABASE_URL": URL}
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(matrix.subprocess, "run") as run:
            run.return_value.returncode = 0
            matrix.subprocess_step(env)(p.steps[0], Path(tmp))
        argv = run.call_args.args[0]
        self.assertNotIn(URL, " ".join(argv))
        self.assertIs(run.call_args.kwargs["env"], env)
        self.assertEqual(argv[-2:], ["--output-dir", "item1"])


class StackScriptTests(unittest.TestCase):
    def test_ingestion_worker_gets_the_rollup_apply_connection(self) -> None:
        script = (HERE / "start_stack.sh").read_text(encoding="utf-8")
        self.assertIn('WORKER_DATABASE_MAX_CONNS="${INGESTION_WORKER_DATABASE_MAX_CONNS:-5}"', script)
        self.assertIn("ROLLUP_APPLY_INTERVAL=5s", script)


if __name__ == "__main__":
    unittest.main()
