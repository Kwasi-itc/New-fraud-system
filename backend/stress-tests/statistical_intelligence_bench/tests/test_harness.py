"""Unit tests for the harness's own logic. Run:

    python3 -m unittest discover -s backend/stress-tests/statistical_intelligence_bench/tests -t backend/stress-tests/statistical_intelligence_bench
"""

from __future__ import annotations

import ast
import contextlib
import io
import json
import random
import re
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HERE))

import bench_core  # noqa: E402
import run_bench  # noqa: E402
import scenario_a  # noqa: E402

DISPOSABLE = "postgres://postgres:test@127.0.0.1:55433/si_phase0_disposable?sslmode=disable"


class DisposableGuardTests(unittest.TestCase):
    def test_markers_match_existing_harness(self) -> None:
        # Parse rather than import: the sibling script is not a package module.
        path = HERE.parent / "high_load_aggregates" / "run_benchmark.py"
        tree = ast.parse(path.read_text(encoding="utf-8"))
        markers = next(
            ast.literal_eval(node.value)
            for node in tree.body
            if isinstance(node, ast.Assign) and any(getattr(t, "id", None) == "DISPOSABLE_MARKERS" for t in node.targets)
        )
        self.assertEqual(tuple(markers), bench_core.DISPOSABLE_MARKERS)

    def test_accepts_marker_tokens(self) -> None:
        for name in ("si_phase0_disposable", "bench", "fraud-test", "tmp_42", "high_load_aggregates_disposable"):
            with self.subTest(name=name):
                self.assertEqual(bench_core.assert_disposable_database(f"postgresql://u:p@h:5432/{name}"), name)

    def test_refuses_application_and_lookalike_names(self) -> None:
        for url in (
            "postgres://fraud:fraud@localhost:5432/fraud?sslmode=disable",  # the compose application database
            "postgres://test:test@localhost:5432/fraud",  # marker only in credentials
            "postgres://u:p@bench-host:5432/fraud",  # marker only in host
            "postgres://u:p@h:5432/latest",  # substring, not a token
            "postgres://u:p@h:5432/contest_db",
            "postgres://u:p@h:5432/",
            "host=localhost dbname=fraud_test",  # key=value DSN rejected
            "mysql://u:p@h/fraud_test",
            "",
        ):
            with self.subTest(url=url):
                with self.assertRaises(bench_core.DisposableTargetError):
                    bench_core.assert_disposable_database(url)

    def test_connected_database_must_match(self) -> None:
        bench_core.assert_connected_database_matches("si_bench", "si_bench\n")
        with self.assertRaises(bench_core.DisposableTargetError):
            bench_core.assert_connected_database_matches("si_bench", "fraud")

    def test_binding_preflight(self) -> None:
        self.assertEqual(bench_core.binding_preflight_verdict(["A"], ["a"]), "match")
        self.assertEqual(bench_core.binding_preflight_verdict([], []), "empty_ambiguous")
        self.assertEqual(bench_core.binding_preflight_verdict(["a", "b"], ["a"]), "mismatch")
        self.assertEqual(bench_core.binding_preflight_verdict(["a"], []), "mismatch")


class CliRefusalTests(unittest.TestCase):
    def _run(self, argv: list[str]) -> SystemExit:
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit) as caught:
                run_bench.main(argv)
        return caught.exception

    def test_run_refuses_before_any_io(self) -> None:
        with mock.patch.object(run_bench, "execute_run") as execute, mock.patch("subprocess.run") as subproc:
            exc = self._run(["run", "--database-url", "postgres://fraud:fraud@localhost:5432/fraud"])
        self.assertIn("REFUSING TO RUN", str(exc))
        execute.assert_not_called()
        subproc.assert_not_called()

    def test_run_refuses_missing_url(self) -> None:
        with mock.patch.dict("os.environ", {}, clear=False):
            exc = self._run(["run", "--database-url", ""])
        self.assertIn("REFUSING TO RUN", str(exc))

    def test_check_target(self) -> None:
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(run_bench.main(["check-target", "--database-url", DISPOSABLE]), 0)
        self.assertIn("si_phase0_disposable", out.getvalue())
        self._run(["check-target", "--database-url", "postgres://u:p@h/fraud"])

    def test_argument_validation(self) -> None:
        parser = run_bench.build_parser()
        good = parser.parse_args(["run", "--database-url", DISPOSABLE])
        parsed = run_bench.validate_run_args(good)
        self.assertEqual(parsed["decision_levels"], [1, 50, 200])
        self.assertEqual(parsed["workloads"], list(run_bench.WORKLOADS))
        self.assertEqual(parsed["variant"].name, "tier1_placeholder_ip_flag")
        for bad in (
            ["--decision-concurrency", "1,0"],
            ["--decision-concurrency", "x"],
            ["--workloads", "decision_path,nope"],
            ["--duration", "0"],
            ["--budget-ms", "-1"],
            ["--feature-flag", "noequals"],
            ["--label", "bad label"],
        ):
            with self.subTest(bad=bad):
                with self.assertRaises(SystemExit):
                    run_bench.validate_run_args(parser.parse_args(["run", "--database-url", DISPOSABLE, *bad]))

    def test_feature_flags(self) -> None:
        self.assertEqual(bench_core.parse_feature_flags(["ENABLE_X=true", "Y=0"]), {"ENABLE_X": "true", "Y": "0"})


class StatisticsTests(unittest.TestCase):
    def test_percentile_matches_linear_interpolation(self) -> None:
        values = [float(v) for v in range(1, 101)]
        self.assertEqual(bench_core.percentile(values, 0), 1.0)
        self.assertEqual(bench_core.percentile(values, 100), 100.0)
        self.assertAlmostEqual(bench_core.percentile(values, 50), 50.5)
        self.assertAlmostEqual(bench_core.percentile(values, 99), 99.01)
        self.assertIsNone(bench_core.percentile([], 50))
        self.assertEqual(bench_core.percentile([7.0], 99), 7.0)
        with self.assertRaises(ValueError):
            bench_core.percentile(values, 101)

    def test_latency_summary(self) -> None:
        summary = bench_core.LatencySummary.from_samples([3.0, 1.0, 2.0])
        self.assertEqual((summary.count, summary.min_ms, summary.p50_ms, summary.max_ms), (3, 1.0, 2.0, 3.0))
        self.assertEqual(bench_core.LatencySummary.from_samples([]).count, 0)

    def test_quantile_interval_contains_true_quantile(self) -> None:
        rng = random.Random(7)
        misses = 0
        for _ in range(200):
            sample = sorted(rng.expovariate(1.0) for _ in range(2000))
            lo, hi = bench_core.quantile_confidence_interval(sample, 0.99, 0.95)
            true_p99 = -__import__("math").log(0.01)
            misses += not (lo <= true_p99 <= hi)
        self.assertLess(misses, 25)  # nominal 5% miss rate, generous bound

    def test_quantile_interval_insufficient(self) -> None:
        self.assertIsNone(bench_core.quantile_confidence_interval(list(range(100)), 0.99))

    def test_compare_verdicts(self) -> None:
        rng = random.Random(1)
        base = [10 + rng.random() for _ in range(5000)]
        same = [10 + rng.random() for _ in range(5000)]
        slow = [30 + rng.random() for _ in range(5000)]
        self.assertEqual(bench_core.compare_arms(base, same, 5.0).verdict, "within_budget")
        self.assertEqual(bench_core.compare_arms(base, slow, 5.0).verdict, "exceeds_budget")
        self.assertEqual(bench_core.compare_arms(base[:100], same[:100], 5.0).verdict, "insufficient_samples")
        wide = [10 + rng.random() * 20 for _ in range(1000)]
        self.assertEqual(bench_core.compare_arms(wide, [v + 5 for v in wide], 5.0).verdict, "inconclusive")
        cmp = bench_core.comparison_to_dict(bench_core.compare_arms(base, slow, 5.0))
        self.assertAlmostEqual(cmp["delta_p50_ms"], 20.0, delta=0.2)
        self.assertEqual(cmp["budget_status"], "default_not_agreed")

    def test_schedules(self) -> None:
        self.assertEqual(bench_core.interleaved_schedule(1), ["baseline", "candidate", "candidate", "baseline"])
        self.assertEqual(len(bench_core.arrival_offsets(50, 2)), 100)
        self.assertAlmostEqual(bench_core.arrival_offsets(4, 1)[3], 0.75)
        with self.assertRaises(ValueError):
            bench_core.arrival_offsets(0, 1)

    def test_explain_summary(self) -> None:
        payload = {"Plan": {"Node Type": "Aggregate", "Shared Hit Blocks": 5, "Shared Read Blocks": 1, "Actual Rows": 1,
                            "Plans": [{"Node Type": "Index Only Scan", "Index Name": "ix", "Heap Fetches": 3}]},
                   "Execution Time": 0.1234, "Planning Time": 0.05}
        summary = bench_core.summarize_explain_plan(payload)
        self.assertEqual(summary["node_types"], ["Aggregate", "Index Only Scan"])
        self.assertEqual(summary["index_names"], ["ix"])
        self.assertEqual((summary["heap_fetches"], summary["shared_hit_blocks"]), (3, 5))


class ScenarioTests(unittest.TestCase):
    def test_rule_set_shape(self) -> None:
        variant = scenario_a.load_variant(run_bench.DEFAULT_VARIANT)
        rules = scenario_a.scenario_a_rules("api_requests_x", variant.baseline_formula, variant.slot_name, variant.slot_score)
        self.assertEqual(len({r.stable_id for r in rules}), len(rules))
        a3 = next(r for r in rules if r.stable_id == "bench_a3_one_source_many_keys")
        self.assertEqual(a3.formula["children"][0]["named_children"]["aggregator"]["constant"], "COUNT_DISTINCT")
        candidate = scenario_a.scenario_a_rules("t", variant.candidate_formula, variant.slot_name, variant.slot_score)
        self.assertNotEqual(scenario_a.rule_set_fingerprint_payload(rules), scenario_a.rule_set_fingerprint_payload(candidate))
        self.assertEqual([r.stable_id for r in rules], [r.stable_id for r in candidate])

    def test_variant_validation(self) -> None:
        base = json.loads(run_bench.DEFAULT_VARIANT.read_text())
        broken = json.loads(json.dumps(base))
        broken["slot_rule"]["candidate_formula"] = broken["slot_rule"]["baseline_formula"]
        with self.assertRaises(scenario_a.VariantError):
            scenario_a.parse_variant(broken)
        for sql in ("DELETE FROM core.ip_flags", "SELECT 1; DROP TABLE x"):
            bad = json.loads(json.dumps(base))
            bad["explain_queries"] = [{"name": "x", "sql": sql}]
            with self.subTest(sql=sql), self.assertRaises(scenario_a.VariantError):
                scenario_a.parse_variant(bad)
        bad_path = json.loads(json.dumps(base))
        bad_path["seed_calls"][0]["path"] = "/v1/tenants"
        with self.assertRaises(scenario_a.VariantError):
            scenario_a.parse_variant(bad_path)

    def test_substitute(self) -> None:
        self.assertEqual(scenario_a.substitute({"a": ["${x}-${x}"]}, {"x": "1"}), {"a": ["1-1"]})
        with self.assertRaises(scenario_a.VariantError):
            scenario_a.substitute("${missing}", {})

    def test_traffic_deterministic_and_windowed(self) -> None:
        now = datetime(2026, 12, 3, tzinfo=timezone.utc)
        rows_a = list(scenario_a.TrafficModel(seed=1, keys=50).history("r", 300, now, timedelta(days=30)))
        rows_b = list(scenario_a.TrafficModel(seed=1, keys=50).history("r", 300, now, timedelta(days=30)))
        self.assertEqual(rows_a, rows_b)
        self.assertEqual(len({row["object_id"] for row in rows_a}), 300)
        for row in rows_a:
            at = datetime.fromisoformat(row["requested_at"].replace("Z", "+00:00"))
            self.assertTrue(now - timedelta(days=30) <= at <= now - timedelta(seconds=60))
            self.assertEqual(set(row) - {"object_id"}, {f["name"] for f in scenario_a.API_REQUEST_FIELDS})
        counts: dict[str, int] = {}
        for row in rows_a:
            counts[row["key_id"]] = counts.get(row["key_id"], 0) + 1
        self.assertGreater(max(counts.values()), 300 / 50 * 3)  # Zipf: a hot key exists

    def test_markdown_renders(self) -> None:
        cmp = bench_core.comparison_to_dict(bench_core.compare_arms([1.0] * 600, [2.0] * 600, 5.0))
        level_lat = bench_core.LatencySummary.from_samples([1.0, 2.0]).__dict__
        doc = {
            "run_label": "t", "budget": {"added_p99_ms": 5.0, "status": "default_not_agreed"},
            "workloads": {
                "decision_path": {"levels": [{"concurrency": 1, "successes": 2, "errors": {"total": 0}, "throughput_per_s": 1.0,
                                               "latency_ms": level_lat, "client_cpu_pct": 1.0}]},
                "tier1_compare": {"variant": {"name": "v"}, "levels": [{"concurrency": 1, "comparison": cmp}]},
            },
            "explains": [{"phase": "p", "name": "q", "sample": "s", "error": "boom"}],
        }
        text = bench_core.render_markdown_summary(doc)
        self.assertIn("within_budget", text)
        self.assertIn("boom", text)

    def test_compare_result_files_refuses_mismatch(self) -> None:
        level = {"concurrency": 1, "samples_ms": [1.0] * 600, "errors": {"total": 0}, "throughput_per_s": 1.0}
        a = {"run_label": "off", "comparable_config_fingerprint": "x", "workloads": {"decision_path": {"levels": [level]}}}
        b = {"run_label": "on", "comparable_config_fingerprint": "y", "workloads": {"decision_path": {"levels": [level]}}}
        with self.assertRaises(SystemExit):
            run_bench.compare_result_files(a, b, "decision_path", 5.0, "x", False)
        out = run_bench.compare_result_files(a, b, "decision_path", 5.0, "x", True)
        self.assertEqual(out["workloads"]["tier1_compare"]["levels"][0]["comparison"]["verdict"], "within_budget")
        with tempfile.TemporaryDirectory() as tmp:
            json_path, md_path = run_bench.write_results(out, Path(tmp), "cmp")
            self.assertTrue(json_path.exists() and md_path.exists())


class LocalPathRedactionTests(unittest.TestCase):
    """Result documents are committed: they must not carry home paths, user names or host names."""

    def _redactor(self) -> bench_core.LocalPathRedactor:
        return bench_core.LocalPathRedactor(
            repo_root="/Users/alice/src/fraud-detection", scratch_dirs=["/tmp", "/private/tmp", "/var/folders"],
            home="/Users/alice", user_names=["alice"], host_names=["alices-laptop.local", "alices-laptop"])

    def test_paths_and_names_are_replaced_and_structure_kept(self) -> None:
        doc = {
            "environment": {
                "command": ["/Users/alice/src/fraud-detection/backend/stress-tests/statistical_intelligence_bench/run_bench.py",
                            "run", "--output-dir", "/private/tmp/agent-501/-Users-alice-src/abc/scratchpad/runs/item2",
                            "--setup-file=/var/folders/hj/xyz/T/setup.json", "--variant", "/Users/alice/variants/x.json"],
                "note": "built on alices-laptop by alice; Alice's copy at /tmp",
                "cpu_count": 10, "platform": "macOS-26.6.2-arm64-arm-64bit-Mach-O",
            },
            "source": "/Users/alice/src/fraud-detection/backend/x.json",
            "untouched": "/home/bob/tmpdir and /Users/alice2/tmp and si_alice_bench",
            "numbers": [1, 2.5, None, True],
        }
        out = self._redactor().redact(doc)
        self.assertEqual(list(out), list(doc))
        self.assertEqual(list(out["environment"]), list(doc["environment"]))
        self.assertEqual(out["environment"]["command"], [
            "<repo>/backend/stress-tests/statistical_intelligence_bench/run_bench.py", "run", "--output-dir",
            "<scratch>/item2", "--setup-file=<scratch>/setup.json", "--variant", "<home>/variants/x.json"])
        self.assertEqual(out["environment"]["note"], "built on <host> by <user>; <user>'s copy at <scratch>")
        self.assertEqual(out["source"], "<repo>/backend/x.json")
        # Only whole path prefixes and whole names are replaced.
        self.assertEqual(out["untouched"], "/home/bob/tmpdir and /Users/alice2/tmp and si_alice_bench")
        self.assertEqual(out["numbers"], [1, 2.5, None, True])
        self.assertEqual(out["environment"]["cpu_count"], 10)

    def test_written_results_carry_no_local_identity(self) -> None:
        redactor = run_bench.local_path_redactor()
        users, hosts = run_bench._machine_names()
        home = str(Path.home())
        with tempfile.TemporaryDirectory() as tmp:
            args = run_bench.build_parser().parse_args(
                ["run", "--database-url", DISPOSABLE, "--output-dir", tmp,
                 "--variant", str(HERE / "variants" / "tier1_placeholder.json"),
                 "--service-build", f"built by {sorted(users)[0] if users else 'nobody'} in {tmp}"])
            with mock.patch.object(sys, "argv", [str(HERE / "run_bench.py"), "run", "--output-dir", tmp,
                                                 "--setup-file", str(Path(tmp) / "setup.json")]):
                env = run_bench.environment_description(args, {})
            variant = scenario_a.load_variant(HERE / "variants" / "tier1_placeholder.json")
            doc = {"run_label": "redaction", "environment": env, "workloads": {"tier1_compare": {
                "variant": {"name": variant.name, "source": variant.source_path}, "levels": []}}, "warnings": []}
            json_path, md_path = run_bench.write_results(doc, Path(tmp), "redaction", redactor)
            recorded = json.loads(json_path.read_text(encoding="utf-8"))
            written = json_path.read_text(encoding="utf-8") + md_path.read_text(encoding="utf-8")
        self.assertNotIn(home, written)
        self.assertNotIn("/Users/", written)
        self.assertNotIn("/private/tmp", written)
        self.assertNotIn(tmp, written)
        for name in users | hosts:
            if len(name) >= 3:
                self.assertNotRegex(written.lower(), r"(?<![a-z0-9_])" + re.escape(name.lower()) + r"(?![a-z0-9_])")
        self.assertEqual(recorded["environment"]["command"][0],
                         "<repo>/backend/stress-tests/statistical_intelligence_bench/run_bench.py")
        self.assertEqual(recorded["workloads"]["tier1_compare"]["variant"]["source"],
                         "<repo>/backend/stress-tests/statistical_intelligence_bench/variants/tier1_placeholder.json")
        # Reproducibility metadata is kept.
        for key in ("git_sha", "platform", "machine", "cpu_count", "python_version"):
            self.assertEqual(recorded["environment"][key], env[key])


class BatchIngestAccountingTests(unittest.TestCase):
    def test_concurrent_senders_count_every_accepted_row(self) -> None:
        import asyncio

        import workloads

        class FakeApi:
            async def ingest_batch(self, batch: list[dict]) -> int:
                await asyncio.sleep(0)
                return len(batch)

        rows = workloads.RowFactory(scenario_a.TrafficModel(seed=1, keys=20), "run", "live")
        result = asyncio.run(workloads.run_batch_ingest(FakeApi(), rows, [1, 4], batches=12, batch_size=5))
        for level in result["levels"]:
            self.assertEqual(level["rows_accepted"], 60, level["concurrency"])


if __name__ == "__main__":
    unittest.main()
