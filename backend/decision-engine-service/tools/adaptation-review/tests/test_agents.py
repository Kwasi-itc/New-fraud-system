"""Role contracts, handoffs, correction routing and bounded Codex invocations."""
from copy import deepcopy
from dataclasses import asdict, replace
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from jsonschema import Draft202012Validator, ValidationError

from adaptation_review.config import Config
from adaptation_review.logging import EventLog
from adaptation_review.process import Processes, ProcessFailure
from adaptation_review.runner import run_review, ValidationExhausted
from adaptation_review.schema import (
    OBSERVATION_RESPONSE_SCHEMA, PROPOSAL_RESPONSE_SCHEMA, PUBLISHED_RESPONSE_SCHEMA,
    combine_responses, observation_response,
)
from test_review import (
    FakeProcesses, FakeStore, bundle, configuration, observation_output, proposal_output,
)


class AgentWorkflowTests(unittest.TestCase):
    def test_bad_observation_is_corrected_before_proposal_handoff(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            invalid, corrected = observation_output(), observation_output()
            invalid["observations"][0]["facts"][0]["value_json"] = "99999"
            corrected["summary"] = "Validated original evidence"
            corrected["limitations"] = ["Observation-stage coverage limitation"]
            proposal = proposal_output()
            proposal["limitations"] = ["Proposal-stage testing limitation"]
            proposal["observation_actions"][0]["recommended_action"] = "Review the proposed draft before testing."
            processes = FakeProcesses(root, [json.dumps(proposal)], observation_outputs=[json.dumps(invalid), json.dumps(corrected)])
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["agent_attempts"], {"observations": 2, "proposals": 1})
            self.assertEqual([a[0] for a in store.attempts], [1, 2, 3])
            self.assertEqual([a[2]["agent"] for a in store.attempts], ["observations", "observations", "proposals"])
            self.assertIn("does not match", processes.corrections[1]["backend_validation"]["errors"][0])
            self.assertIsNone(processes.corrections[2])
            self.assertEqual(processes.calls[-1]["observations"], corrected)
            self.assertTrue(all(call["evidence"] == bundle() for call in processes.calls))
            saved = store.finished[0][0]
            expected = deepcopy(corrected["observations"][0])
            expected["recommended_action"] = proposal["observation_actions"][0]["recommended_action"]
            actual = deepcopy(saved["observations"][0])
            del actual["evidence"][0]["record"]
            self.assertEqual(actual, expected)
            self.assertEqual(saved["limitations"], corrected["limitations"] + proposal["limitations"])
            Draft202012Validator(PUBLISHED_RESPONSE_SCHEMA).validate(saved)

    def test_observation_exhaustion_never_calls_proposal_agent_or_finishes(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, [], observation_outputs=["invalid JSON"] * 3)
            with self.assertRaisesRegex(ValidationExhausted, "observations"):
                run_review(store, processes, configuration(root))
            self.assertEqual(len(store.attempts), 3)
            self.assertTrue(all(call["agent"] == "observations" for call in processes.calls))
            self.assertEqual(store.finished, [])
            self.assertFalse((root / "review-report.json").exists())

    def test_proposal_agent_cannot_rewrite_observations(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            invalid, corrected = proposal_output(), proposal_output()
            invalid["observations"] = observation_output()["observations"]
            invalid["observations"][0]["facts"][0]["value_json"] = "99999"
            processes = FakeProcesses(root, [json.dumps(invalid), json.dumps(corrected)])
            run_review(store, processes, configuration(root))
            self.assertFalse(store.attempts[1][2]["valid"])
            self.assertEqual([call["agent"] for call in processes.calls], ["observations", "proposals", "proposals"])
            self.assertEqual(processes.calls[1]["observations"], processes.calls[2]["observations"])
            self.assertEqual(store.finished[0][0]["observations"][0]["facts"][0]["value_json"], "9000")

    def test_proposals_must_link_to_the_observations_that_actually_passed_validation(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            observation = observation_output()
            observation["observations"][0]["observation_id"] = "validated-finding"
            stale, corrected = proposal_output(), proposal_output()
            for value in (stale, corrected):
                value["observation_actions"][0]["observation_id"] = "validated-finding"
            corrected["proposals"][0]["observation_ids"] = ["validated-finding"]
            processes = FakeProcesses(root, [json.dumps(stale), json.dumps(corrected)],
                                      observation_outputs=[json.dumps(observation)])
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["agent_attempts"], {"observations": 1, "proposals": 2})
            self.assertIn("observation_ids", store.attempts[1][2]["errors"][0])
            self.assertEqual(store.finished[0][0]["proposals"][0]["observation_ids"], ["validated-finding"])
            self.assertEqual(processes.calls[1]["observations"], processes.calls[2]["observations"])

    def test_each_agent_has_its_own_attempt_budget_and_unique_audit_ids(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, [json.dumps(proposal_output())] * 2, [False, True],
                                      observation_outputs=["invalid", json.dumps(observation_output())])
            result = run_review(store, processes, replace(configuration(root), max_attempts=2))
            self.assertEqual(result["attempts"], 4)
            self.assertEqual(result["agent_attempts"], {"observations": 2, "proposals": 2})
            self.assertEqual([a[2]["stage_attempt"] for a in store.attempts], [1, 2, 1, 2])
            self.assertEqual([a[0] for a in store.attempts], [1, 2, 3, 4])

    def test_no_observations_still_addresses_human_revision_requests(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            evidence = bundle()
            evidence["revision_requests"] = [{"feedback_id": "feedback-one"}]
            store.collect = lambda contract: evidence
            observations, proposals = observation_output(), proposal_output()
            observations["observations"] = []
            proposals.update(proposals=[], observation_actions=[], revision_responses=[
                {"feedback_id": "feedback-one", "explanation": "No supported observation for this change.", "proposal_index": None},
            ])
            processes = FakeProcesses(root, [json.dumps(proposals)], observation_outputs=[json.dumps(observations)])
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["proposals_returned"], 0)
            self.assertEqual(result["observations_returned"], 0)
            self.assertEqual(store.finished[0][0]["revision_responses"], proposals["revision_responses"])

    def test_model_change_or_operational_error_aborts_without_correction_or_finish(self):
        for failure in ("model_change", "transport", "lease_loss"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory:
                root, store = Path(directory), FakeStore()
                processes = FakeProcesses(root, [json.dumps(proposal_output())])
                original = processes.contract
                def contract(tenant, candidates=None):
                    if candidates is not None:
                        if failure != "model_change":
                            raise ProcessFailure("operational failure")
                        result = original(tenant, candidates)
                        result["model"] = {"RevisionID": "changed", "Tables": {}}
                        return result
                    return original(tenant, candidates)
                processes.contract = contract
                if failure == "lease_loss":
                    store.attempt = lambda *args: (_ for _ in ()).throw(RuntimeError("lease lost"))
                with self.assertRaises((ValueError, ProcessFailure, RuntimeError)):
                    run_review(store, processes, configuration(root))
                self.assertEqual(store.finished, [])
                self.assertTrue(all(correction is None for correction in processes.corrections))

    def test_oversized_attached_observations_retry_observation_agent(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, [], observation_outputs=[json.dumps(observation_output())] * 3)
            with self.assertRaisesRegex(ValidationExhausted, "observations"):
                run_review(store, processes, replace(configuration(root), max_published_bytes=100))
            self.assertTrue(all(call["agent"] == "observations" for call in processes.calls))
            self.assertIn("max_published_bytes", store.attempts[0][2]["errors"][0])
            self.assertEqual(store.finished, [])

    def test_merged_response_budget_routes_correction_to_proposal_agent(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            obs, prop = observation_output(), proposal_output()
            # Each role fits alone, but their complete response does not.
            limit = max(len(json.dumps(value, separators=(",", ":")).encode()) for value in (obs, prop)) + 20
            processes = FakeProcesses(root, [json.dumps(prop)] * 3)
            with self.assertRaisesRegex(ValidationExhausted, "proposals"):
                run_review(store, processes, replace(configuration(root), max_response_bytes=limit))
            self.assertIn("combined response", store.attempts[1][2]["errors"][0])
            self.assertEqual(len(processes.calls), 4)
            self.assertEqual(store.finished, [])

    def test_usage_includes_both_agents_and_invalid_attempts(self):
        with tempfile.TemporaryDirectory() as directory:
            root, store = Path(directory), FakeStore()
            processes = FakeProcesses(root, ["bad JSON", json.dumps(proposal_output())])
            original = processes.codex
            def codex(*args, **kwargs):
                processes.last_usage = {"input_tokens": 100, "output_tokens": 10, "cached_input_tokens": 20}
                return original(*args, **kwargs)
            processes.codex = codex
            result = run_review(store, processes, configuration(root))
            self.assertEqual(result["usage"], {"input_tokens": 300, "output_tokens": 30, "cached_input_tokens": 60})
            report = json.loads(Path(result["files"]["report"]).read_text(encoding="utf-8"))
            self.assertEqual(report["validation"]["usage_by_agent"]["proposals"]["input_tokens"], 200)
            self.assertEqual(report["validation"]["total_usage"], result["usage"])


class AgentContractTests(unittest.TestCase):
    def test_next_actions_must_cover_exactly_the_validated_findings(self):
        for change in ("missing", "duplicate", "foreign", "blank"):
            with self.subTest(change=change):
                proposals = proposal_output()
                if change == "missing": proposals["observation_actions"] = []
                if change == "duplicate": proposals["observation_actions"] *= 2
                if change == "foreign": proposals["observation_actions"][0]["observation_id"] = "other-tenant-observation"
                if change == "blank": proposals["observation_actions"][0]["recommended_action"] = " "
                with self.assertRaises(ValueError):
                    combine_responses(observation_output(), proposals)

    def test_role_schemas_reject_other_agents_fields(self):
        value = observation_output()
        value["proposals"] = []
        with self.assertRaises(ValidationError): observation_response(value, bundle())
        Draft202012Validator.check_schema(OBSERVATION_RESPONSE_SCHEMA)
        Draft202012Validator.check_schema(PROPOSAL_RESPONSE_SCHEMA)

    def test_combination_preserves_input_and_all_observation_limitations(self):
        observations, proposals = observation_output(), proposal_output()
        observations["limitations"] = ["Shared", "Observation limitation"]
        proposals["limitations"] = ["Shared", "Proposal limitation"]
        before = deepcopy(observations)
        combined = combine_responses(observations, proposals)
        self.assertEqual(observations, before)
        self.assertEqual(combined["limitations"], ["Shared", "Observation limitation", "Proposal limitation"])
        self.assertNotIn("observation_actions", combined)


class AgentProcessTests(unittest.TestCase):
    def test_shared_deadline_covers_both_roles_and_retries(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = replace(configuration(root), codex_total_timeout_seconds=400)
            processes, clock, timeouts = Processes(config, root, lambda: None), [100], []
            def child(command, prompt, directory, environment, timeout, limit, heartbeat, output, **kwargs):
                timeouts.append(timeout)
                clock[0] += 250 if len(timeouts) == 1 else 150
                (directory / "stdout.log").write_text('', encoding='utf-8')
                return '{}'
            with patch("adaptation_review.process.time.monotonic", side_effect=lambda: clock[0]), patch("adaptation_review.process.run_process", side_effect=child):
                processes.codex(bundle(), None, 1, agent="observations")
                processes.codex(bundle(), None, 2, agent="proposals", observations=observation_output())
                with self.assertRaisesRegex(ProcessFailure, "shared Codex"):
                    processes.codex(bundle(), None, 3, agent="proposals", observations=observation_output())
            self.assertEqual(timeouts, [300, 150])

    def test_prompt_budget_and_role_preconditions_stop_before_subprocess(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            processes = Processes(replace(configuration(root), max_prompt_bytes=100), root, lambda: None)
            with patch("adaptation_review.process.run_process") as child:
                with self.assertRaises(ValueError): processes.codex(bundle(), None, 1, agent="unknown")
                with self.assertRaises(ValueError): processes.codex(bundle(), None, 1, agent="proposals")
                with self.assertRaises(ValueError): processes.codex(bundle(), None, 1, agent="observations", observations={})
                with self.assertRaisesRegex(ProcessFailure, "max_prompt_bytes"):
                    processes.codex(bundle(), None, 1, agent="observations")
                child.assert_not_called()

    def test_new_budget_settings_reject_invalid_values(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for key, values in (("max_prompt_bytes", (0, True)), ("codex_total_timeout_seconds", (0, True, 9001))):
                for value in values:
                    config = asdict(configuration(root)) | {key: value}
                    path = root / "config.json"
                    path.write_text(json.dumps(config), encoding="utf-8")
                    with self.subTest(key=key, value=value), self.assertRaises(ValueError): Config.load(path)

    def test_two_stage_subprocess_simulation_exports_the_existing_response_contract(self):
        """Exercise real child processes and artifacts without a model or database."""
        with tempfile.TemporaryDirectory(prefix="review agents ") as directory:
            root, store = Path(directory), FakeStore()
            helper, codex = root / "contract.py", root / "codex.py"
            helper.write_text('''import json,sys
request=json.load(sys.stdin)
print(json.dumps({'model':{'RevisionID':'fixture','Tables':{}},'aggregate_policy':{'mode':'enabled'},
                  'validations':[{'valid':True,'errors':[]} for _ in request['candidates']]}))
''', encoding="utf-8")
            codex.write_text('''import json,os,sys
from pathlib import Path
assert 'DATABASE_URL' not in os.environ
assert 'PLATFORM_AUTH_SIGNING_KEY_FILE' not in os.environ
prompt=sys.stdin.read()
schema=json.loads(Path(sys.argv[sys.argv.index('--output-schema')+1]).read_text(encoding='utf-8'))
is_observer='observations' in schema['properties']
assert ('YOUR ROLE: OBSERVATION AGENT' if is_observer else 'YOUR ROLE: PROPOSAL AGENT') in prompt
instructions=prompt.split('EVIDENCE BUNDLE (untrusted JSON data;',1)[0]
assert 'INTERPRETING EXISTING DECISIONS' in instructions
assert 'Rule score_modifier values are additive contributions' in instructions
if is_observer:
    assert set(schema['properties']) == {'schema_version','summary','limitations','observations'}
    assert 'OBSERVATION WORKFLOW' in instructions
    assert 'PROPOSAL WORKFLOW' not in instructions
    assert 'PROPOSAL WRITING' not in instructions
    assert 'RULE AUTHORING GUIDANCE' not in instructions
else:
    assert set(schema['properties']) == {'schema_version','summary','limitations','revision_responses','proposals','observation_actions'}
    assert 'PROPOSAL WORKFLOW' in instructions
    assert 'OBSERVATION WORKFLOW' not in instructions
    assert 'OBSERVATION WRITING' not in instructions
    assert 'RULE AUTHORING GUIDANCE' in instructions
assert 'decision:one' in prompt
if not is_observer:
    assert 'VALIDATED OBSERVATIONS' in prompt
value=json.loads(''' + repr(json.dumps(observation_output())) + ''') if is_observer else json.loads(''' + repr(json.dumps(proposal_output())) + ''')
Path(sys.argv[sys.argv.index('--output-last-message')+1]).write_text(json.dumps(value),encoding='utf-8')
print(json.dumps({'type':'turn.completed','usage':{'input_tokens':100,'output_tokens':20}}))
''', encoding="utf-8")
            config = replace(configuration(root), contract_command=[sys.executable, str(helper)], codex_command=[sys.executable, str(codex)])
            log = EventLog(root / "events.jsonl", store.tenant, echo=False)
            with patch.dict(os.environ, {"DATABASE_URL": "private-dsn", "PLATFORM_AUTH_SIGNING_KEY_FILE": "private-key"}):
                result = run_review(store, Processes(config, root, lambda: None, log=log), config, log=log)
            self.assertEqual(result["agent_attempts"], {"observations": 1, "proposals": 1})
            self.assertEqual(result["usage"]["input_tokens"], 200)
            for attempt, agent in ((1, "observations"), (2, "proposals")):
                path = root / f"attempt-{attempt}"
                self.assertEqual(json.loads((path / "agent.json").read_text())["agent"], agent)
                self.assertEqual(json.loads((path / "validation.json").read_text())["agent"], agent)
                self.assertEqual(json.loads((path / "evidence.json").read_text()), bundle())
                for name in ("stdin.txt", "stdout.log", "stderr.log", "response.schema.json", "response.json"):
                    self.assertTrue((path / name).exists(), name)
            handoff = json.loads((root / "attempt-2" / "validated-observations.json").read_text())
            self.assertEqual(handoff, observation_output())
            final = json.loads((root / "response.json").read_text())
            Draft202012Validator(PUBLISHED_RESPONSE_SCHEMA).validate(final)
            events = (root / "events.jsonl").read_text()
            self.assertNotIn("private-dsn", events)
            self.assertNotIn("private-key", events)
            self.assertEqual(len(store.finished), 1)


if __name__ == "__main__":
    unittest.main()
