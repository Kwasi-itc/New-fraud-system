"""Exports must describe the committed response and retain UI lookup identities."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from adaptation_review.reporting import write_json
from adaptation_review.runner import run_review, ValidationExhausted
from test_review import FakeProcesses, FakeStore, bundle, configuration, response, proposal_output


class ReportingStore(FakeStore):
    def finish(self, response, validation, collected=False):
        super().finish(response, validation, collected)
        self.completion_status = "collected" if collected else "completed"
        return {"checkpoint_advanced": not collected, "proposals_inserted": len(response.get("proposals", [])),
                "duplicates_suppressed": 0,
                "proposal_occurrences": [{"position": index, "proposal_id": "saved-proposal-" + str(index),
                                          "revision": 1, "duplicate": False, "observation_ids": row["observation_ids"]}
                                         for index, row in enumerate(response.get("proposals", []))]}


class ReportingTests(unittest.TestCase):
    def read(self, path):
        return json.loads(Path(path).read_text(encoding="utf-8"))

    def test_report_matches_committed_response_evidence_and_ui_identities(self):
        with tempfile.TemporaryDirectory(prefix="review report ") as directory:
            root, store = Path(directory), ReportingStore()
            value = response()
            value["summary"] = "Review café transfers"
            with patch.dict(os.environ, {"DATABASE_URL": "secret-database-url", "CODEX_API_KEY": "secret-api-key"}):
                result = run_review(store, FakeProcesses(root, [json.dumps(proposal_output(value))]), configuration(root))
            report = self.read(result["files"]["report"])
            saved_response, validations, _ = store.finished[0]
            self.assertEqual(report["output"], saved_response)
            self.assertEqual(report["validation"]["results"], validations)
            self.assertEqual(report["input"], bundle())
            self.assertEqual(report["run_summary"], result)
            self.assertEqual(report["status"], "completed")
            self.assertEqual(report["tenant_id"], store.tenant)
            self.assertEqual(report["run_id"], store.run_id)
            self.assertEqual(report["ui_comparison"]["observations"], [{"run_id": store.run_id, "observation_id": "obs-one"}])
            self.assertEqual(report["ui_comparison"]["proposal_occurrences"], result["proposal_occurrences"])
            self.assertEqual(self.read(result["files"]["evidence"]), report["input"])
            self.assertEqual(self.read(result["files"]["observations"]), saved_response["observations"])
            self.assertEqual(self.read(result["files"]["proposals"]), saved_response["proposals"])
            self.assertEqual(self.read(root / "result.json"), result)
            self.assertEqual(saved_response["observations"][0]["evidence"][0]["record"]["request_body"]["fields"]["amount"], 9000)
            for path in result["files"].values():
                text = Path(path).read_text(encoding="utf-8")
                self.assertTrue(Path(path).is_absolute())
                self.assertIn("\n  ", text)
                self.assertNotIn("secret-database-url", text)
                self.assertNotIn("secret-api-key", text)

    def test_corrected_output_is_exported_only_after_final_validation(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), ReportingStore()
            corrected = response()
            corrected["summary"] = "Corrected response"
            processes = FakeProcesses(root, [json.dumps(proposal_output()), json.dumps(proposal_output(corrected))], [False, True])
            result = run_review(store, processes, configuration(root))
            report = self.read(result["files"]["report"])
            self.assertEqual(report["output"]["summary"], "Corrected response")
            self.assertEqual(report["run_summary"]["attempts"], 3)
            self.assertTrue(report["validation"]["valid"])

    def test_invalid_or_uncommitted_run_never_gets_completed_export(self):
        for failure in ("validation", "persistence"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory:
                root, store = Path(directory), ReportingStore()
                if failure == "validation":
                    processes = FakeProcesses(root, ["invalid JSON"] * 3)
                    error = ValidationExhausted
                else:
                    processes = FakeProcesses(root, [json.dumps(proposal_output())])
                    store.finish = lambda *args, **kwargs: (_ for _ in ()).throw(RuntimeError("rollback"))
                    error = RuntimeError
                with self.assertRaises(error):
                    run_review(store, processes, configuration(root))
                self.assertFalse((root / "review-report.json").exists())
                self.assertFalse((root / "proposals.pretty.json").exists())

    def test_collection_report_has_exact_saved_result_and_no_generated_findings(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), ReportingStore()
            processes = FakeProcesses(root, [])
            result = run_review(store, processes, configuration(root), collect_only=True)
            report = self.read(result["files"]["report"])
            self.assertEqual(report["status"], "collected")
            self.assertEqual(report["output"], store.finished[0][0])
            self.assertIsNone(report["validation"])
            self.assertFalse(report["run_summary"]["checkpoint_advanced"])
            self.assertEqual(self.read(result["files"]["observations"]), [])
            self.assertEqual(self.read(result["files"]["proposals"]), [])
            self.assertEqual(processes.corrections, [])

    def test_observations_without_proposals_are_still_exported(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), ReportingStore()
            value = response()
            value["proposals"] = []
            result = run_review(store, FakeProcesses(root, [json.dumps(proposal_output(value))]), configuration(root))
            report = self.read(result["files"]["report"])
            self.assertEqual(len(report["output"]["observations"]), 1)
            self.assertEqual(report["output"]["proposals"], [])
            self.assertEqual(report["ui_comparison"]["proposal_occurrences"], [])

    def test_separate_tenant_and_catchup_runs_preserve_each_report(self):
        with tempfile.TemporaryDirectory() as directory:
            exported = []
            for tenant, run in (("tenant-one", "run-one"), ("tenant-one", "run-two"), ("tenant-two", "run-one")):
                store = ReportingStore()
                store.tenant, store.run_id = tenant, run
                root = Path(directory) / tenant / run
                root.mkdir(parents=True)
                result = run_review(store, FakeProcesses(root, [json.dumps(proposal_output())]), configuration(root))
                exported.append((tenant, run, result["files"]["report"]))
            self.assertEqual(len({row[2] for row in exported}), 3)
            for tenant, run, file in exported:
                report = self.read(file)
                self.assertEqual((report["tenant_id"], report["run_id"]), (tenant, run))

    def test_failed_atomic_write_preserves_previous_file_and_removes_temporary_file(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "review-report.json"
            write_json(path, {"status": "previous"})
            with patch("adaptation_review.reporting.os.replace", side_effect=OSError("disk error")):
                with self.assertRaises(OSError):
                    write_json(path, {"status": "new"})
            self.assertEqual(self.read(path), {"status": "previous"})
            self.assertEqual(list(Path(directory).iterdir()), [path])
            if os.name != "nt":
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_export_failure_after_commit_is_not_silently_ignored(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), ReportingStore()
            with patch("adaptation_review.runner.export_review", side_effect=OSError("disk error")):
                with self.assertRaises(OSError):
                    run_review(store, FakeProcesses(root, [json.dumps(proposal_output())]), configuration(root))
            self.assertEqual(store.completion_status, "completed")
            self.assertEqual(len(store.finished), 1)
            self.assertFalse((root / "review-report.json").exists())


if __name__ == "__main__":
    unittest.main()
