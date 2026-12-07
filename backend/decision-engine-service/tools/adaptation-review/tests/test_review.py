from copy import deepcopy
from dataclasses import replace
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from adaptation_review.config import Config, window, cutoff, manual_cutoff
from adaptation_review.process import codex_environment, run_process, ProcessFailure
from adaptation_review.runner import run_review, ValidationExhausted
from adaptation_review.schema import ast, candidates, fingerprint
from adaptation_review.store import history_statistics
from adaptation_review.logging import EventLog
from adaptation_review.scoring import DEFAULT_SCORING_POLICY


def response():
    boundary = lambda action: {"rationale": "Provisional boundary for " + action, "evidence_ids": ["decision:one"], "operational_effect": "Review requires 25; stronger actions remain above this single rule's score"}
    return {"schema_version": 4, "revision_responses": [], "summary": "Review", "limitations": [], "observations": [{
        "observation_id": "obs-one", "title": "Observed amount", "category": "suspicious_pattern",
        "details": "A sampled transaction needs investigation", "why_suspicious": "A hypothesis requiring representative review",
        "analysis": "The recorded amount warrants contextual review; a single amount does not establish fraud.",
        "confidence": "low", "relevant_entities": [{"entity_type": "transaction", "id": "txn-one", "source_field": "object_id", "evidence_ids": ["decision:one"]}],
        "evidence": [{"evidence_id": "decision:one", "explanation": "The sampled transaction contains the quoted amount"}],
        "facts": [{"evidence_id": "decision:one", "field_path": "fields.amount", "value_json": "9000"}],
        "alternative_explanations": ["Legitimate transfer"], "limitations": ["Sample only"], "recommended_action": "Investigate the hypothesis",
    }], "proposals": [{
        "kind": "new_scenario", "title": "Amount", "object_type": "transactions", "scenario_id": None,
        "baseline_iteration_id": None, "rationale": "Observed behavior", "evidence_ids": ["decision:one"],
        "observation_ids": ["obs-one"], "prior_feedback_ids": [], "feedback_response": "", "expected_impact": "Requires testing",
        "limitations": ["No backtest"], "validation_plan": ["Evaluate ordinary activity"],
        "definition": {"trigger_formula_json": '{"constant":true}', "score_review_threshold": 25,
                       "score_block_and_review_threshold": 50, "score_decline_threshold": 75,
                       "outcome_justifications": {action: boundary(action) for action in ("approve", "review", "block_and_review", "decline")},
                       "scoring_calibration": {"status": "provisional", "reference_scenario_ids": [], "limitations": ["No labeled calibration data"]},
                       "outcome_examples": [{"matched_rule_indexes": [], "total_score": 0, "expected_outcome": "approve", "explanation": "No signal"},
                                            {"matched_rule_indexes": [0], "total_score": 25, "expected_outcome": "review", "explanation": "One provisional signal reaches review only"}],
                       "rules": [{"name": "Amount", "description": "Example", "stable_rule_id": "", "formula_json": '{"constant":true}', "score_modifier": 25,
                                  "score_justification": {"rationale": "A provisional review signal", "evidence_ids": ["decision:one"], "reference_rule_ids": [],
                                      "relative_weight_explanation": "25 reaches review but cannot block or decline alone", "standalone_outcome": "review", "calibration_status": "provisional", "limitations": ["Not empirically calibrated"]}}]},
    }]}


def bundle():
    return {"evidence_ids": ["decision:one"], "feedback": [], "active_scenarios": [], "active_rules": [],
            "scoring_policy": dict(DEFAULT_SCORING_POLICY),
            "decisions": [{"id": "one", "evidence_id": "decision:one", "object_id": "txn-one", "object_type": "transactions", "fields": {"amount": 9000, "currency": "USD"}}]}


def observation_output(value=None):
    value = response() if value is None else value
    return {key: deepcopy(value[key]) for key in ("schema_version", "summary", "limitations", "observations")}


def proposal_output(value=None):
    value = response() if value is None else value
    return {**{key: deepcopy(value[key]) for key in ("schema_version", "summary", "limitations", "revision_responses", "proposals")},
            "observation_actions": [{"observation_id": row["observation_id"], "recommended_action": row["recommended_action"]}
                                    for row in value["observations"]]}


def configuration(root):
    return Config([sys.executable], [sys.executable], str(root / "codex"), str(root / "runs"))


class FakeStore:
    tenant, run_id = "tenant-one", "run-one"
    def __init__(self):
        self.attempts, self.finished = [], []
    def collect(self, contract): return bundle()
    def attempt(self, number, response, validation): self.attempts.append((number, deepcopy(response), validation))
    def finish(self, response, validation, collected=False): self.finished.append((response, validation, collected))


class FakeProcesses:
    def __init__(self, root, outputs, verdicts=None, observation_outputs=None):
        self.root, self.outputs, self.verdicts = root, iter(outputs), iter(verdicts or [True])
        self.corrections = []
        self.observation_outputs = iter(observation_outputs if observation_outputs is not None else [json.dumps(observation_output())])
        self.calls = []
        self.model = {"RevisionID": "rev-one", "Tables": {}}
    def contract(self, tenant, candidates=None):
        results = [] if not candidates else [{"valid": next(self.verdicts), "errors": ["example error"]} for _ in candidates]
        return {"model": self.model, "aggregate_policy": {"mode": "enabled"}, "validations": results}
    def codex(self, evidence, correction, attempt, *, agent, observations=None):
        self.corrections.append(correction)
        self.calls.append({"agent": agent, "attempt": attempt, "observations": deepcopy(observations), "evidence": deepcopy(evidence)})
        return next(self.observation_outputs if agent == "observations" else self.outputs)


class ReviewTests(unittest.TestCase):
    def test_nonblocking_backend_warnings_are_saved_and_reported(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, [json.dumps(proposal_output())])
            original = processes.contract
            def contract(tenant, candidates=None):
                result = original(tenant, candidates)
                if candidates:
                    result["validations"][0]["warnings"] = ["review aggregate window"]
                return result
            processes.contract = contract
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["validation_warning_count"], 1)
            self.assertEqual(store.attempts[1][2]["warning_count"], 1)
            self.assertTrue(store.attempts[1][2]["valid"])

    def test_structured_logs_include_run_context_and_redact_secrets(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            log = EventLog(root / "invocation.jsonl", "tenant-one", echo=False)
            log.bind_run("run-one", root)
            log.emit("query.completed", row_count=12, database_url="secret-dsn", access_token="secret-token")
            for name in ("invocation.jsonl", "events.jsonl"):
                record = json.loads((root / name).read_text())
                self.assertEqual(record["run_id"], "run-one")
                self.assertEqual(record["row_count"], 12)
                self.assertEqual(record["database_url"], "[REDACTED]")
                self.assertEqual(record["access_token"], "[REDACTED]")
                self.assertIn("timestamp", record)

    def test_hour_windows_and_backlog(self):
        now = datetime(2026, 11, 30, 12, 5, tzinfo=timezone.utc)
        start, end = window(now, None, 5)
        self.assertEqual(start.hour, 11)
        self.assertEqual(end.hour, 12)
        earlier = start - timedelta(days=2)
        self.assertEqual(window(now, earlier, 5), (earlier, earlier + timedelta(hours=1)))
        self.assertIsNone(window(now, end, 5))

    def test_minute_readiness_is_separate_from_scheduled_hour_cutoff(self):
        now = datetime(2026, 12, 7, 12, 35, 45, tzinfo=timezone.utc)
        self.assertEqual(manual_cutoff(now, 5), datetime(2026, 12, 7, 12, 30, tzinfo=timezone.utc))
        self.assertEqual(cutoff(now, 5), datetime(2026, 12, 7, 12, 0, tzinfo=timezone.utc))
        self.assertEqual(manual_cutoff(now, 60), datetime(2026, 12, 7, 11, 35, tzinfo=timezone.utc))
        with self.assertRaises(ValueError): manual_cutoff(now.replace(tzinfo=None), 5)

    def test_ast_bounds_and_evidence_references(self):
        valid = response()
        self.assertEqual(len(candidates(valid, bundle())), 1)
        valid["proposals"][0]["evidence_ids"] = ["invented"]
        with self.assertRaisesRegex(ValueError, "missing evidence"): candidates(valid, bundle())
        with self.assertRaises(ValueError): ast('{"function":"gt","arbitrary":"ignored"}')
        value = {"constant": True}
        for _ in range(34): value = {"function": "not", "children": [value]}
        with self.assertRaisesRegex(ValueError, "depth/node"): ast(json.dumps(value))

    def test_revision_preserves_rule_identities_and_baseline(self):
        value, evidence = response(), bundle()
        proposal = value["proposals"][0]
        proposal.update(kind="revise_scenario", scenario_id="scenario", baseline_iteration_id="iteration")
        evidence["active_scenarios"] = [{"id": "scenario", "live_iteration_id": "iteration", "trigger_object_type": "transactions", "score_review_threshold": 25, "score_block_and_review_threshold": 50, "score_decline_threshold": 75}]
        evidence["active_rules"] = [{"id": "rule", "stable_rule_id": "", "iteration_id": "iteration", "score_modifier": 25, "formula": {"constant": True}}]
        with self.assertRaisesRegex(ValueError, "preserve"): candidates(value, evidence)
        proposal["definition"]["rules"][0]["stable_rule_id"] = "rule"
        self.assertEqual(len(candidates(value, evidence)), 1)
        proposal["baseline_iteration_id"] = "stale"
        with self.assertRaisesRegex(ValueError, "baseline"): candidates(value, evidence)

    def test_fingerprint_normalizes_ast_json_whitespace(self):
        a = response()["proposals"][0]
        b = deepcopy(a)
        b["definition"]["trigger_formula_json"] = '{ "constant" : true }'
        self.assertEqual(fingerprint(a), fingerprint(b))

    def test_backend_errors_are_sent_back_and_only_valid_response_finishes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            store = FakeStore()
            processes = FakeProcesses(root, [json.dumps(proposal_output()), json.dumps(proposal_output())], [False, True])
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["attempts"], 3)
            self.assertFalse(processes.corrections[2]["backend_validation"]["valid"])
            self.assertEqual([call["agent"] for call in processes.calls], ["observations", "proposals", "proposals"])
            self.assertEqual(len(store.finished), 1)
            self.assertEqual(len(store.attempts), 3)

    def test_exhaustion_never_advances_checkpoint(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, ["invalid JSON"] * 3)
            with self.assertRaises(ValidationExhausted): run_review(store, processes, configuration(root))
            self.assertEqual(len(store.attempts), 4)
            self.assertEqual(store.finished, [])

    def test_collect_only_does_not_call_codex(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, [])
            run_review(store, processes, configuration(root), collect_only=True)
            self.assertTrue(store.finished[0][2])
            self.assertEqual(processes.corrections, [])

    def test_zero_proposals_is_valid(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            value = response()
            value["proposals"] = []
            value["summary"] = "No new proposal is recommended: the sampled amount alone is not strong enough evidence for a new rule."
            processes = FakeProcesses(root, [json.dumps(proposal_output(value))])
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["proposals_returned"], 0)
            self.assertEqual(len(store.finished), 1)
            self.assertEqual(store.finished[0][0]["summary"], value["summary"])
            report = json.loads(Path(result["files"]["report"]).read_text(encoding="utf-8"))
            self.assertEqual(report["output"]["summary"], value["summary"])
            self.assertEqual(len(processes.corrections), 2)

    def test_codex_environment_excludes_application_credentials(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {"DATABASE_URL": "secret", "PLATFORM_AUTH_SIGNING_KEY_FILE": "secret.pem", "CODEX_API_KEY": "codex-only", "HOME": "personal"}):
            env = codex_environment(configuration(Path(directory)))
            self.assertNotIn("DATABASE_URL", env)
            self.assertNotIn("PLATFORM_AUTH_SIGNING_KEY_FILE", env)
            self.assertEqual(env["CODEX_API_KEY"], "codex-only")
            self.assertNotEqual(env["HOME"], "personal")

    def test_process_budget_and_timeout(self):
        for program, timeout, limit in [("print('x'*10000)", 5, 100), ("import time; time.sleep(20)", 0.2, 1000)]:
            with tempfile.TemporaryDirectory() as directory:
                with self.assertRaises(ProcessFailure):
                    run_process([sys.executable, "-c", program], "", directory, dict(os.environ), timeout, limit, lambda: None)

    def test_history_does_not_add_distinct_counts_or_numeric_samples_to_events(self):
        now = datetime(2026, 11, 30, tzinfo=timezone.utc)
        rows = [{"source": "ingestion", "hour": now.isoformat(), "summary": [
            {"record_kind": "events", "object_type": "transactions", "count": 10, "distinct_objects": 5},
            {"record_kind": "numeric_observations", "object_type": "transactions", "field": "amount", "count": 8, "numeric_sum": "100.10", "numeric_min": "1", "numeric_max": "50"},
        ]}]
        result = history_statistics(rows, now)
        self.assertEqual(result["hourly_totals"][0]["count"], 10)
        self.assertNotIn("distinct_objects", result["groups"][0])
        self.assertEqual(result["groups"][1]["numeric_sum"], "100.10")


if __name__ == "__main__": unittest.main()
