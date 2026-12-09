"""Review mode: schema_version 5 (compact expressions), per-item correction,
partial acceptance, truncation retries, the replay provider's per-schema
files, the demo's canned review and the Codex CLI path.

No model is called: answers are scripted (FakeProcesses), canned (replay) or
written by a fake codex executable.
"""
from copy import deepcopy
import json
from pathlib import Path
import sys
import tempfile
import unittest

from adaptation_review.config import Config
from adaptation_review.model_items import ast_json
from adaptation_review.process import Processes
from adaptation_review.providers import GenerationRequest, ProviderConfigurationError
from adaptation_review.providers.base import TruncatedOutput
from adaptation_review.providers.replay import ReplayProvider
from adaptation_review.providers.settings import ReplaySettings
from adaptation_review.review_schema import (CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME, DEFAULT_CAPS, RESPONSE_SCHEMA_V5, SCHEMA_NAME,
                                             normalise, remove_items, validate_items)
from adaptation_review.runner import run_review, ValidationExhausted
from adaptation_review.schema import RESPONSE_SCHEMA, fingerprint
from test_review import FakeProcesses, FakeStore, bundle, configuration, correction, response, v5

LOCAL_DEMO = Path(__file__).resolve().parents[5] / "tools" / "local-demo"
POLICY_EVIDENCE = "scoring_policy:reviewer-guardrails-v1"


def two_proposals(second_formula="and(true, false"):
    """A version-5 response with two proposals; the second rule formula is set by the caller."""
    value = v5(response())
    second = deepcopy(value["proposals"][0])
    second["title"] = "Second"
    second["definition"]["rules"][0]["formula"] = second_formula
    value["proposals"].append(second)
    return value


def broken(proposal):
    out = deepcopy(proposal)
    out["definition"]["rules"][0]["formula"] = "and(true, false"
    return out


class ScriptedProcesses(FakeProcesses):
    """FakeProcesses whose scripted outputs may be exceptions; records the instructions."""

    def __init__(self, root, outputs, verdicts=None):
        super().__init__(root, outputs, verdicts or [True] * 20)
        self.instructions = []

    def generate(self, *, instructions, **kwargs):
        self.instructions.append(instructions)
        value = super().generate(instructions=instructions, **kwargs)
        if isinstance(value, Exception):
            raise value
        return value


def run(outputs, store=None, verdicts=None):
    directory = tempfile.TemporaryDirectory()
    root = Path(directory.name)
    store = store or FakeStore()
    processes = ScriptedProcesses(root, [o if isinstance(o, (str, Exception)) else json.dumps(o) for o in outputs], verdicts)
    try:
        return run_review(store, processes, configuration(root)), store, processes
    finally:
        directory.cleanup()


class ResponseVersionTests(unittest.TestCase):
    def test_v5_compact_expressions_are_stored_as_canonical_ast_with_text(self):
        result, store, processes = run([v5(response())])
        self.assertEqual(processes.schema_names, [SCHEMA_NAME])
        self.assertEqual(result["response_schema_version"], 5)
        stored = store.finished[0][0]
        self.assertEqual((stored["schema_version"], stored["response_schema_version"], stored["dropped_items"]), (4, 5, []))
        definition = stored["proposals"][0]["definition"]
        self.assertEqual(definition["trigger_formula_json"], ast_json({"constant": True}))
        self.assertEqual(definition["trigger_formula_text"], "true")
        self.assertEqual(definition["rules"][0]["formula_json"], ast_json({"constant": True}))
        self.assertEqual(definition["rules"][0]["formula_text"], "true")
        self.assertNotIn("formula", definition["rules"][0])

    def test_v4_answer_is_still_accepted_and_fingerprints_match_v5(self):
        _, v4_store, _ = run([response()])
        _, v5_store, _ = run([v5(response())])
        v4_stored, v5_stored = v4_store.finished[0][0], v5_store.finished[0][0]
        self.assertEqual(v4_stored["response_schema_version"], 4)
        v4_definition = v4_stored["proposals"][0]["definition"]
        self.assertEqual(v4_definition["trigger_formula_json"], '{"constant":true}')   # kept verbatim
        self.assertNotIn("trigger_formula_text", v4_definition)
        self.assertEqual(fingerprint(v4_stored["proposals"][0]), fingerprint(v5_stored["proposals"][0]))
        # Version 4 strings with whitespace still fingerprint like the compact text.
        spaced = response()
        spaced["proposals"][0]["definition"]["rules"][0]["formula_json"] = '{ "constant" : true }'
        _, spaced_store, _ = run([spaced])
        self.assertEqual(fingerprint(spaced_store.finished[0][0]["proposals"][0]), fingerprint(v5_stored["proposals"][0]))

    def test_v4_published_schema_is_unchanged_and_v5_uses_text_keys(self):
        rule = RESPONSE_SCHEMA["properties"]["proposals"]["items"]["properties"]["definition"]["properties"]["rules"]["items"]
        self.assertIn("formula_json", rule["properties"])
        definition = RESPONSE_SCHEMA_V5["properties"]["proposals"]["items"]["properties"]["definition"]
        self.assertIn("trigger_formula", definition["properties"])
        self.assertIn("formula", definition["properties"]["rules"]["items"]["properties"])
        self.assertEqual(RESPONSE_SCHEMA_V5["properties"]["schema_version"]["enum"], [5])

    def test_schemas_are_strict_for_structured_output_providers(self):
        def walk(node, path):
            if isinstance(node, dict):
                if node.get("type") == "object" and "properties" in node:
                    self.assertIs(node.get("additionalProperties"), False, path)
                    self.assertEqual(sorted(node.get("required", [])), sorted(node["properties"]), path)
                for key, child in node.items():
                    walk(child, path + "/" + key)
            elif isinstance(node, list):
                for position, child in enumerate(node):
                    walk(child, f"{path}/{position}")
        walk(RESPONSE_SCHEMA_V5, SCHEMA_NAME)
        walk(CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME)


class CorrectionTests(unittest.TestCase):
    def test_expression_error_names_position_and_only_the_failing_proposal_is_resent(self):
        first = two_proposals()
        fixed = deepcopy(first["proposals"][1])
        fixed["definition"]["rules"][0]["formula"] = "and(true, false)"
        result, store, processes = run([first, correction(proposals=[(1, fixed)])])
        self.assertEqual(processes.schema_names, [SCHEMA_NAME, CORRECTION_SCHEMA_NAME])
        sent = processes.corrections[1]
        self.assertEqual(sent["task"], "replace_failing_items")
        self.assertEqual(sent["replaceable_item_ids"], ["proposal-1"])
        self.assertEqual([item["item_id"] for item in sent["failing_items"]], ["proposal-1"])
        message = sent["failing_items"][0]["errors"][0]["message"]
        self.assertIn("definition.rules[0].formula", message)
        self.assertRegex(message, r"character \d+")
        self.assertIn("and(true, false", message)
        self.assertIn("proposal-0", [item["item_id"] for item in sent["kept_items"]])
        self.assertIn(CORRECTION_SCHEMA_NAME, processes.footers[1])
        self.assertIsNone(processes.footers[0])
        self.assertEqual((result["attempts"], result["proposals_returned"], result["dropped"]), (2, 2, 0))
        stored = store.finished[0][0]
        self.assertEqual(stored["proposals"][1]["definition"]["rules"][0]["formula_text"], "and(true, false)")
        self.assertEqual([a[2]["attempt_kind"] for a in store.attempts], ["full", "correction"])

    def test_items_still_failing_after_the_last_attempt_are_dropped_and_listed(self):
        first = two_proposals()
        still = deepcopy(first["proposals"][1])
        result, store, _ = run([first, correction(proposals=[(1, still)]), correction(proposals=[(1, still)])])
        self.assertEqual((result["attempts"], result["proposals_returned"], result["dropped"]), (3, 1, 1))
        stored, results, _ = store.finished[0]
        self.assertEqual([p["title"] for p in stored["proposals"]], ["Amount"])
        dropped = stored["dropped_items"]
        self.assertEqual([(d["item_id"], d["section"], d["cause"], d["name"]) for d in dropped], [("proposal-1", "proposal", "invalid", "Second")])
        self.assertTrue(any("expected" in reason for reason in dropped[0]["reasons"]))
        self.assertTrue(stored["limitations"][-1].startswith("Dropped during validation: 1 item(s) (proposal-1 (Second))"))
        self.assertEqual(results[0]["run_dropped_items"], dropped)

    def test_proposal_citing_a_dropped_observation_is_dropped_as_a_dependency(self):
        value = v5(response())
        other = deepcopy(value["observations"][0])
        other.update(observation_id="obs-two", title="Unsupported")
        other["evidence"][0]["evidence_id"] = "decision:missing"
        value["observations"].append(other)
        value["proposals"][0]["observation_ids"] = ["obs-two"]
        result, store, _ = run([value, correction(observations=[(1, other)]), correction(observations=[(1, other)])])
        stored = store.finished[0][0]
        self.assertEqual((result["proposals_returned"], result["observations_returned"]), (0, 1))
        causes = {d["item_id"]: d["cause"] for d in stored["dropped_items"]}
        self.assertEqual(causes, {"observation-1": "invalid", "proposal-0": "dependency"})

    def test_withdrawn_proposal_is_dropped_without_another_attempt(self):
        result, store, _ = run([two_proposals(), correction(withdraw_proposals=[1])])
        self.assertEqual((result["attempts"], result["proposals_returned"]), (2, 1))
        self.assertEqual([(d["item_id"], d["cause"]) for d in store.finished[0][0]["dropped_items"]], [("proposal-1", "withdrawn")])

    def test_unrequested_replacements_are_ignored_with_a_note(self):
        first = two_proposals()
        fixed = deepcopy(first["proposals"][1])
        fixed["definition"]["rules"][0]["formula"] = "true"
        replaced_valid = broken(first["proposals"][0])
        _, store, _ = run([first, correction(proposals=[(0, replaced_valid), (1, fixed)])])
        self.assertEqual(store.finished[0][0]["proposals"][0]["definition"]["rules"][0]["formula_text"], "true")
        self.assertIn("ignored a proposal replacement for index 0: it was not requested", store.attempts[1][2]["notes"])

    def test_nothing_valid_left_raises_and_never_finishes(self):
        value = v5(response())
        value["observations"][0]["evidence"][0]["evidence_id"] = "decision:missing"
        value["proposals"][0] = broken(value["proposals"][0])
        store = FakeStore()
        with self.assertRaises(ValidationExhausted):
            run([value, correction(), correction()], store=store)
        self.assertEqual(store.finished, [])
        self.assertEqual(len(store.attempts), 3)

    def test_unparseable_response_asks_for_the_full_response_again(self):
        result, store, processes = run(['{"schema_version": 5, "summary": "x",', v5(response())])
        self.assertEqual(processes.schema_names, [SCHEMA_NAME, SCHEMA_NAME])
        retry = processes.corrections[1]
        self.assertEqual(retry["task"], "full_response_again")
        self.assertIn("near:", retry["previous_errors"][0]["message"])
        self.assertEqual(result["attempts"], 2)
        self.assertEqual(store.attempts[0][1], {"unparseable_response": '{"schema_version": 5, "summary": "x",'})

    def test_too_many_new_rules_is_an_item_error(self):
        value = normalise(v5(response()), 5)
        rule = value["proposals"][0]["definition"]["rules"][0]
        value["proposals"][0]["definition"]["rules"] = [dict(rule, name=f"Rule {i}") for i in range(DEFAULT_CAPS["new_rules"] + 1)]
        validation, _ = validate_items(value, bundle(), DEFAULT_CAPS, lambda candidates: [{"valid": True}] * len(candidates))
        self.assertEqual([(e["item_id"], e["code"]) for e in validation["errors"]], [("proposal-0", "too_many_rules")])
        self.assertEqual(validation["items"]["observation-0"]["status"], "valid")

    def test_removing_a_proposal_remaps_revision_responses_and_reopens_its_request(self):
        value = normalise(two_proposals("true"), 5)
        value["revision_responses"] = [{"feedback_id": "f-first", "proposal_index": 0, "explanation": "addressed"},
                                       {"feedback_id": "f-second", "proposal_index": 1, "explanation": "addressed"},
                                       {"feedback_id": "f-none", "proposal_index": None, "explanation": "no change"}]
        out, cascade, opened = remove_items(value, {"proposal-0"})
        self.assertEqual([p["title"] for p in out["proposals"]], ["Second"])
        self.assertEqual([(r["feedback_id"], r["proposal_index"]) for r in out["revision_responses"]], [("f-second", 0), ("f-none", None)])
        self.assertEqual(opened, {"f-first"})
        self.assertEqual([(d["item_id"], d["cause"]) for d in cascade], [("revision_responses", "dependency")])


class TruncationAndCapTests(unittest.TestCase):
    def test_truncated_full_response_is_retried_with_reduced_caps(self):
        cut = TruncatedOutput("stopped at the output-token limit", text='{"schema_version": 5')
        result, store, processes = run([cut, two_proposals("true")])
        self.assertNotIn("OUTPUT BUDGET", processes.instructions[0])
        self.assertIn("at most 1 proposal(s), 6 observations and 6 new rules", processes.instructions[1])
        self.assertEqual(processes.corrections[1]["task"], "full_response_again")
        self.assertEqual(store.attempts[0][2]["errors"][0]["code"], "output_truncated")
        self.assertEqual((result["proposals_returned"], result["dropped"]), (1, 1))
        dropped = store.finished[0][0]["dropped_items"]
        self.assertEqual([(d["item_id"], d["cause"]) for d in dropped], [("proposal-1", "cap")])
        self.assertIn("exceeds the cap of 1 proposals per response", dropped[0]["reasons"][0])

    def test_default_caps_drop_extra_observations(self):
        value = v5(response())
        extra = []
        for i in range(DEFAULT_CAPS["observations"] + 1):
            observation = deepcopy(value["observations"][0])
            observation["observation_id"] = "obs-one" if i == 0 else f"obs-{i}"
            extra.append(observation)
        value["observations"] = extra
        result, store, _ = run([value])
        self.assertEqual((result["observations_returned"], result["dropped"]), (DEFAULT_CAPS["observations"], 1))
        self.assertEqual(store.finished[0][0]["dropped_items"][0]["item_id"], f"observation-{DEFAULT_CAPS['observations']}")

    def test_truncated_correction_halves_the_requested_items(self):
        first = two_proposals()
        first["proposals"][0] = broken(first["proposals"][0])
        fixed = deepcopy(first["proposals"][0])
        fixed["definition"]["rules"][0]["formula"] = "true"
        cut = TruncatedOutput("stopped at the output-token limit", text="{")
        result, store, processes = run([first, cut, correction(proposals=[(0, fixed)])])
        self.assertEqual(processes.corrections[1]["replaceable_item_ids"], ["proposal-0", "proposal-1"])
        self.assertEqual(processes.corrections[2]["replaceable_item_ids"], ["proposal-0"])
        self.assertIn("cut off at the output-token limit", processes.footers[2])
        self.assertEqual(processes.corrections[2]["previous_attempt_errors"][0]["code"], "output_truncated")
        self.assertEqual((result["proposals_returned"], result["dropped"]), (1, 1))
        self.assertEqual([(d["item_id"], d["cause"]) for d in store.finished[0][0]["dropped_items"]], [("proposal-1", "invalid")])


def request(directory, schema_name, attempt):
    return GenerationRequest(instructions="I", bundle={}, schema={}, schema_name=schema_name, correction=None, attempt=attempt,
                             directory=directory, max_response_bytes=1 << 20, timeout_seconds=30, heartbeat=lambda: None)


class ReplayTests(unittest.TestCase):
    def test_files_are_chosen_by_schema_name_with_responses_as_fallback(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            paths = {}
            for name in ("review-1", "review-2", "fix-1", "fallback"):
                paths[name] = root / f"{name}.json"
                paths[name].write_text(json.dumps({"file": name}), encoding="utf-8")
            settings = ReplaySettings.parse({"model": "canned", "responses": [str(paths["fallback"])], "responses_by_schema": {
                SCHEMA_NAME: [str(paths["review-1"]), str(paths["review-2"])], CORRECTION_SCHEMA_NAME: [str(paths["fix-1"])]}})
            provider = ReplayProvider(settings)
            answer = lambda name, attempt: json.loads(provider.generate(request(root, name, attempt)).text)["file"]
            self.assertEqual([answer(SCHEMA_NAME, 1), answer(SCHEMA_NAME, 2), answer(SCHEMA_NAME, 3)], ["review-1", "review-2", "review-2"])
            self.assertEqual(answer(CORRECTION_SCHEMA_NAME, 2), "fix-1")
            self.assertEqual(answer("tenant_setup_v2", 1), "fallback")
            self.assertEqual(provider.generate(request(root, SCHEMA_NAME, 1)).details["schema_name"], SCHEMA_NAME)
            self.assertEqual(len(settings.all_files()), 4)

    def test_missing_schema_without_fallback_and_invalid_settings(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            path = root / "a.json"
            path.write_text("{}", encoding="utf-8")
            settings = ReplaySettings.parse({"responses_by_schema": {SCHEMA_NAME: [str(path)]}})
            with self.assertRaisesRegex(ProviderConfigurationError, "no response file for schema tenant_setup_v2"):
                ReplayProvider(settings).generate(request(root, "tenant_setup_v2", 1))
            for bad in ({}, {"responses_by_schema": {}}, {"responses_by_schema": {"bad name!": [str(path)]}},
                        {"responses_by_schema": {SCHEMA_NAME: ["relative.json"]}}, {"responses_by_schema": {SCHEMA_NAME: []}}):
                with self.assertRaises(ValueError, msg=bad):
                    ReplaySettings.parse(bad)


def demo_module():
    sys.path.insert(0, str(LOCAL_DEMO))
    try:
        import demo_ai_assist
        return demo_ai_assist
    finally:
        sys.path.remove(str(LOCAL_DEMO))


class ContractStubProcesses(Processes):
    """Real provider path (Processes.generate); the Go contract is stubbed as accepting everything."""

    def contract(self, tenant, candidates=None):
        results = [{"valid": True, "errors": []} for _ in candidates or []]
        return {"model": {"RevisionID": "rev-one", "Tables": {}}, "aggregate_policy": {"mode": "enabled"}, "rule_functions": [],
                "validations": results}


class PolicyStore(FakeStore):
    def collect(self, contract):
        value = bundle()
        value["evidence_ids"].append(POLICY_EVIDENCE)
        return value


class DemoReplayTests(unittest.TestCase):
    def test_canned_disbursement_review_is_corrected_on_attempt_two(self):
        first, fix = demo_module().disbursement_review_responses()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            review, fixed = root / "review-attempt-1.json", root / "review-attempt-2.json"
            review.write_text(json.dumps(first), encoding="utf-8")
            fixed.write_text(json.dumps(fix), encoding="utf-8")
            path = root / "config.json"
            path.write_text(json.dumps({"contract_command": [sys.executable], "artifact_directory": str(root / "runs"), "provider": "replay",
                                        "replay": {"model": "demo-canned-responses", "responses": [str(review)],
                                                   "responses_by_schema": {SCHEMA_NAME: [str(review)], CORRECTION_SCHEMA_NAME: [str(fixed)]}}}),
                            encoding="utf-8")
            config = Config.load(path)
            run_root = root / "run"
            run_root.mkdir()
            store = PolicyStore()
            result = run_review(store, ContractStubProcesses(config, run_root, lambda: None), config)
        self.assertEqual((result["attempts"], result["proposals_returned"], result["observations_returned"], result["dropped"]), (2, 2, 2, 0))
        first_validation = store.attempts[0][2]
        self.assertEqual([(e["item_id"], e["code"]) for e in first_validation["errors"]], [("proposal-1", "invalid_expression")])
        message = first_validation["errors"][0]["message"]
        self.assertIn("expected ',' or ')'", message)
        self.assertIn("near:", message)
        self.assertEqual(first_validation["items"]["proposal-0"]["status"], "valid")
        stored = store.finished[0][0]
        rule = stored["proposals"][1]["definition"]["rules"][0]
        self.assertTrue(rule["formula_text"].endswith("200000)"))
        self.assertEqual(json.loads(rule["formula_json"])["function"], "gte")
        self.assertEqual(stored["proposals"][0]["definition"]["rules"][0]["formula_text"], "and(eq($initiated_by, $approved_by), gte($amount, 5000))")


FAKE_CODEX = """import json, sys
args = sys.argv[1:]
schema = json.load(open(args[args.index('--output-schema') + 1]))
answers = json.load(open(ANSWERS))
open(args[args.index('--output-last-message') + 1], 'w').write(json.dumps(answers['full' if 'summary' in schema['properties'] else 'correction']))
log = json.load(open(LOG)) if __import__('os').path.exists(LOG) else []
log.append({'argv': args[:10], 'last': args[-1], 'keys': sorted(schema['properties'])})
json.dump(log, open(LOG, 'w'))
print(json.dumps({'type': 'turn.completed', 'usage': {'input_tokens': 5, 'output_tokens': 2}}))
"""


class CodexCliTests(unittest.TestCase):
    """Codex CLI receives the same v5 and correction schemas as the API providers;
    its invocation (flags, files, environment) is unchanged."""

    def run_codex(self, full, fix=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            answers, log = root / "answers.json", root / "codex-log.json"
            # The fake answers by schema: only the full response has a summary.
            keyed = {"full": full}
            if fix is not None:
                keyed["correction"] = fix
            answers.write_text(json.dumps(keyed), encoding="utf-8")
            script = root / "fake_codex.py"
            script.write_text(f"ANSWERS = {str(answers)!r}\nLOG = {str(log)!r}\n" + FAKE_CODEX, encoding="utf-8")
            config = Config([sys.executable], [sys.executable, str(script)], str(root / "home"), str(root / "runs"))
            run_root = root / "run"
            run_root.mkdir()
            store = FakeStore()
            result = run_review(store, ContractStubProcesses(config, run_root, lambda: None), config)
            calls = json.loads(log.read_text(encoding="utf-8"))
            schemas = [json.loads((run_root / f"attempt-{i}" / "response.schema.json").read_text()) for i in range(1, len(calls) + 1)]
        return result, store, calls, schemas

    def test_v5_and_correction_schemas_through_unchanged_invocation(self):
        self.assertIn("summary", RESPONSE_SCHEMA_V5["properties"])
        self.assertNotIn("summary", CORRECTION_SCHEMA["properties"])
        first = two_proposals()
        fixed = deepcopy(first["proposals"][1])
        fixed["definition"]["rules"][0]["formula"] = "true"
        result, store, calls, schemas = self.run_codex(first, correction(proposals=[(1, fixed)]))
        self.assertEqual(result["attempts"], 2)
        self.assertEqual(schemas, [json.loads(json.dumps(RESPONSE_SCHEMA_V5)), json.loads(json.dumps(CORRECTION_SCHEMA))])
        for call in calls:
            self.assertEqual(call["argv"], ["exec", "--sandbox", "read-only", "--ephemeral", "--ignore-user-config", "--ignore-rules",
                                            "--skip-git-repo-check", "--color", "never", "--json"])
            self.assertEqual(call["last"], "-")
        self.assertEqual(store.finished[0][0]["proposals"][1]["definition"]["rules"][0]["formula_text"], "true")

    def test_v4_answer_from_codex_is_still_accepted(self):
        result, store, _, _ = self.run_codex(response())
        self.assertEqual((result["attempts"], result["response_schema_version"]), (1, 4))
        self.assertEqual(store.finished[0][0]["proposals"][0]["definition"]["trigger_formula_json"], '{"constant":true}')


if __name__ == "__main__":
    unittest.main()
