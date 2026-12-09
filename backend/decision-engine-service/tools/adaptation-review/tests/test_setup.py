"""Tenant setup assistant: per-item validation, the item correction loop,
partial acceptance, truncation handling and local checks with a fake model
provider and fake contracts (no network, no database)."""
from copy import deepcopy
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from adaptation_review.config import Config
from adaptation_review.providers.base import MalformedOutput, TruncatedOutput
from adaptation_review.runner import ValidationExhausted
from adaptation_review.scoring import DEFAULT_SCORING_POLICY
from adaptation_review.setup_collect import data_model
from adaptation_review.setup_runner import ModelCallsDisabledDuringRun, check_helper_names, run_setup
from adaptation_review.setup_schema import (CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME, DEFAULT_CAPS, REDUCED_CAPS, SCHEMA_NAME,
                                            SETUP_RESPONSE_SCHEMA, decode_full, local_errors, merge_correction, setup_fingerprint)

LIVE = json.loads((Path(__file__).with_name("fixtures") / "live_setup_expressions.json").read_text(encoding="utf-8"))


def ref(name):
    return {"function": "field_ref", "named_children": {"field": {"constant": name}}}


def z(profile):
    return {"function": "z_score", "named_children": {"value": ref("amount"), "profile": {"constant": profile}}}


def gte(left, right):
    return {"function": "gte", "children": [left, {"constant": right}]}


def definition(item_id="def-acct-amount", name="acct_amount", value_field="amount"):
    return {"item_id": item_id, "kind": "profile", "name": name, "table_name": "payments",
            "entity_field": "account_id", "time_field": "created_at", "value_field": value_field,
            "partition_field": None, "segment_field": None, "value_window_days": None, "min_samples": None,
            "cardinality_cap": None, "retention_days": None, "reason": "Per-account amount baseline",
            "fraud_pattern": "account takeover"}


def suggestion():
    """A valid tenant_setup_v1 response (canonical AST JSON strings)."""
    return {
        "schema_version": 1, "summary": "Starter setup", "limitations": ["No history"],
        "definitions": [definition()],
        "feature_set": {"item_id": "feature_set", "name": "payments_setup", "object_type": "payments",
                        "description": "Starter features", "reason": "Inputs for an anomaly model",
                        "features": [
                            {"item_id": "feat-amount", "name": "amount", "kind": "numeric", "expression_json": json.dumps(ref("amount")),
                             "categories": [], "impute": 0, "missing_indicator": False, "reason": "Transaction size"},
                            {"item_id": "feat-amount-z", "name": "amount_z", "kind": "numeric", "expression_json": json.dumps(z("acct_amount")),
                             "categories": [], "impute": 0, "missing_indicator": True, "reason": "Unusual amount for the account"}]},
        "scenario": {"item_id": "scenario", "title": "Starter payments", "object_type": "payments", "description": "Starter",
                     "trigger_formula_json": '{"constant":true}', "score_review_threshold": 20,
                     "score_block_and_review_threshold": 50, "score_decline_threshold": 80,
                     "threshold_reason": "Two strong signals reach block",
                     "rules": [{"item_id": "rule-high-amount", "name": "High amount", "description": "", "formula_json": json.dumps(gte(ref("amount"), 5000)),
                                "score_modifier": 20, "reason": "Large payments", "fraud_pattern": "cash-out"},
                               {"item_id": "rule-z", "name": "Unusual amount", "description": "", "formula_json": json.dumps(gte(z("acct_amount"), 4)),
                                "score_modifier": 30, "reason": "Far above the account's own baseline", "fraud_pattern": "account takeover"}]},
    }


def suggestion_v2():
    """The same suggestion as a tenant_setup_v2 response (compact text)."""
    value = suggestion()
    value["schema_version"] = 2
    texts = {"feat-amount": "$amount", "feat-amount-z": "z_score(value: $amount, profile: 'acct_amount')",
             "rule-high-amount": "gte($amount, 5000)", "rule-z": "gte(z_score(value: $amount, profile: 'acct_amount'), 4)"}
    for feature in value["feature_set"]["features"]:
        del feature["expression_json"]
        feature["expression"] = texts[feature["item_id"]]
    scenario = value["scenario"]
    del scenario["trigger_formula_json"]
    scenario["trigger_formula"] = "true"
    for rule in scenario["rules"]:
        del rule["formula_json"]
        rule["formula"] = texts[rule["item_id"]]
    return value


def rule_v2(item_id, formula, score=20, name=None):
    return {"item_id": item_id, "name": name or item_id, "description": "", "formula": formula, "score_modifier": score,
            "reason": "Reason", "fraud_pattern": "pattern"}


def feature_v2(item_id, expression, name=None):
    return {"item_id": item_id, "name": name or item_id.replace("-", "_"), "kind": "numeric", "expression": expression,
            "categories": [], "impute": 0, "missing_indicator": False, "reason": "Reason"}


def correction(**replacements):
    value = {"schema_version": 2, "definitions": [], "features": [], "rules": [], "feature_set": None, "scenario": None,
             "withdraw_item_ids": []}
    value.update(replacements)
    return value


def bundle():
    return {"window": {"from": "2026-12-01T00:00:00+00:00", "to": "2026-12-08T00:00:00+00:00"},
            "data_model": {"object_types": {"payments": {"fields": {}, "links": []}}},
            "existing": {"statistical_definitions": [{"kind": "profile", "name": "legacy", "status": "ready", "table_name": "payments",
                                                      "entity_field": "account_id", "value_field": "amount", "value_type": "float"}],
                         "feature_sets": [], "scenarios": []},
            "sample": {"payments": {"records_sampled": 0, "fields": {}, "allow_listed_fields": []}}, "business_description": None}


def profiles_in(node, found):
    if isinstance(node, dict):
        if node.get("function") in ("z_score", "percentile_rank", "profile_stat", "time_of_day_rarity", "ratio_to_baseline"):
            found.append(node["named_children"]["profile"]["constant"])
        for child in [*node.get("children", []), *node.get("named_children", {}).values()]:
            profiles_in(child, found)
    return found


class FakeProcesses:
    """Contracts that behave like the Go commands for the cases under test."""
    def __init__(self, root, outputs, model_revisions=None):
        self.root, self.outputs = Path(root), iter(outputs)
        self.revisions = iter(model_revisions or [])
        self.requests, self.corrections, self.definition_requests, self.calls = [], [], [], []
        self.last_generation = None

    def model(self):
        return {"RevisionID": next(self.revisions, "rev-1"), "Tables": {"payments": {}}}

    def contract_request(self, payload):
        self.requests.append(deepcopy(payload))
        known = {d["name"]: "existing" for d in payload["statistical_definitions"]["existing"]}
        known.update({d["name"]: "proposed" for d in payload["statistical_definitions"]["proposed"] if d["name"] not in known})

        def refs(node):
            return [{"kind": "profile", "name": n, "source": known.get(n, "missing"), "status": "ready" if n in known else ""} for n in profiles_in(node, [])]

        validations, references = [], []
        for candidate in payload["candidates"]:
            rules = []
            for rule in candidate["rules"]:
                errors = [f"z_score references profile {r['name']!r}, which is not defined for this tenant" for r in refs(rule["formula"]) if r["source"] == "missing"]
                rules.append({"valid": not errors, "errors": errors, "warnings": ["sample warning"] if not errors else []})
            trigger_errors = ["trigger must return a boolean"] if candidate["trigger_formula"] == {"constant": 7} else []
            validations.append({"valid": all(r["valid"] for r in rules) and not trigger_errors, "errors": [], "trigger_errors": trigger_errors, "rule_results": rules})
            references.append([refs(candidate["trigger_formula"])] + [refs(r["formula"]) for r in candidate["rules"]])
        features = []
        for feature_set in payload["feature_sets"]:
            details = [{"feature": f["name"], "code": "kind_mismatch", "message": "kind numeric needs a number expression, got string"}
                       for f in feature_set["features"] if f["expression"] == ref("channel")]
            details += [{"feature": f["name"], "code": "undefined_profile", "message": f"profile {r['name']!r} is not defined"}
                        for f in feature_set["features"] for r in refs(f["expression"]) if r["source"] == "missing"]
            features.append({"name": feature_set["name"], "valid": not details, "details": details,
                             "features": [{"name": f["name"], "references": refs(f["expression"])} for f in feature_set["features"]]})
        return {"model": self.model(), "aggregate_policy": {"mode": "enabled"}, "rule_functions": [{"name": "gte"}],
                "feature_functions": ["field_ref"], "name_constraints": {}, "validations": validations,
                "candidate_references": references, "feature_validations": features}

    def definition_contract(self, payload):
        self.definition_requests.append(deepcopy(payload))
        results = []
        for item in payload["definitions"]:
            bad = item["value_field"] == "nope"
            results.append({"valid": not bad, "errors": ["value_field must be int, float, or record lookup field"] if bad else [],
                            "value_type": "" if bad else "float"})
        return {"model_revision": "rev-1", "name_constraints": {"profile": {"pattern": "^[a-z][a-z0-9_]{0,62}$"}}, "results": results}

    def generate(self, *, instructions, bundle, schema, schema_name, correction, attempt, correction_footer=None):
        assert "tenant setup assistant" in instructions
        assert (schema, schema_name) in ((SETUP_RESPONSE_SCHEMA, SCHEMA_NAME), (CORRECTION_SCHEMA, CORRECTION_SCHEMA_NAME))
        self.corrections.append(correction)
        self.calls.append({"schema_name": schema_name, "instructions": instructions, "footer": correction_footer, "correction": correction})
        (self.root / f"attempt-{attempt}").mkdir(mode=0o700)
        self.last_generation = {"provider": "replay", "model": "fixture-model", "latency_ms": 5, "usage": {"input_tokens": 10}, "retries": 0}
        value = next(self.outputs)
        if isinstance(value, Exception):
            raise value
        return value if isinstance(value, str) else json.dumps(value)


class FakeStore:
    tenant, run_id, request_id, trigger_source = "tenant-one", "run-one", "request-one", "manual"

    def __init__(self, allowed=True):
        self.attempts, self.allowed = [], allowed

    def model_calls_allowed(self):
        return self.allowed

    def attempt(self, number, response, validation, generator=None):
        self.attempts.append((number, deepcopy(response), validation, generator))


class Events:
    def __init__(self):
        self.events = []

    def emit(self, event, **fields):
        self.events.append((event, fields))


def configuration(root, attempts=3):
    return Config([sys.executable], [sys.executable], str(root), str(root), definition_contract_command=[sys.executable], max_attempts=attempts)


class SetupRunnerTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name)
        self.finished = []
        patches = [patch("adaptation_review.setup_runner.collect_setup", lambda store, contract, names: bundle()),
                   patch("adaptation_review.setup_runner.finish_setup", self.finish)]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)

    def tearDown(self):
        self.directory.cleanup()

    def finish(self, store, content, validation, generator):
        self.finished.append((content, validation, generator))
        return {"proposal_id": "p-1", "duplicate": False, "checkpoint_advanced": False}

    def run_with(self, outputs, attempts=3, store=None, log=None):
        processes = FakeProcesses(self.root / f"run-{len(list(self.root.iterdir()))}", outputs)
        processes.root.mkdir()
        return run_setup(store or FakeStore(), processes, configuration(self.root, attempts), log=log), processes

    def test_v2_compact_response_is_stored_in_the_stored_format(self):
        result, processes = self.run_with([suggestion_v2()])
        self.assertEqual((result["status"], result["attempts"], result["dropped"]), ("completed", 1, 0))
        content, validation, generator = self.finished[0]
        self.assertTrue(validation["valid"])
        self.assertEqual((content["schema_version"], content["response_schema_version"]), (1, 2))
        feature = content["feature_set"]["features"][1]
        self.assertEqual(json.loads(feature["expression_json"]), z("acct_amount"))
        self.assertEqual(feature["expression_text"], "z_score(value: $amount, profile: 'acct_amount')")
        self.assertNotIn("expression", feature)
        scenario = content["scenario"]
        self.assertEqual((json.loads(scenario["trigger_formula_json"]), scenario["trigger_formula_text"]), ({"constant": True}, "true"))
        self.assertEqual(list(scenario)[:5], ["item_id", "title", "object_type", "description", "trigger_formula_json"])
        self.assertEqual(json.loads(scenario["rules"][1]["formula_json"]), gte(z("acct_amount"), 4))
        self.assertEqual(scenario["rules"][1]["depends_on"], [{"kind": "profile", "name": "acct_amount", "source": "proposed", "status": "ready", "item_id": "def-acct-amount"}])
        self.assertEqual(content["dropped_items"], [])
        self.assertEqual((content["kind"], content["title"], content["object_type"]), ("tenant_setup", "Tenant setup suggestion", "payments"))
        self.assertEqual(content["generator"], {"provider": "replay", "model": "fixture-model"})
        self.assertEqual(content["definitions"][0]["value_type"], "float")
        self.assertIn("syntax and type correctness only", content["notice"])
        self.assertEqual(processes.calls[0]["schema_name"], "tenant_setup_v2")
        self.assertIsNone(processes.calls[0]["correction"])

    def test_both_encodings_yield_identical_asts_and_fingerprints(self):
        self.run_with([suggestion()])
        self.run_with([suggestion_v2()])
        (v1, _, _), (v2, _, _) = self.finished
        self.assertEqual(setup_fingerprint(v1), setup_fingerprint(v2))
        for a, b in zip(v1["feature_set"]["features"], v2["feature_set"]["features"]):
            self.assertEqual(a["expression_json"], b["expression_json"])
        self.assertNotIn("expression_text", v1["feature_set"]["features"][0])
        self.assertEqual(v1["response_schema_version"], 1)

    def test_correction_requests_only_failing_items_and_merges_by_item_id(self):
        first = suggestion_v2()
        first["definitions"][0]["value_field"] = "nope"                                    # ingestion rejects
        first["scenario"]["rules"][0]["formula"] = "gte($amount 5000)"                     # parse error
        first["feature_set"]["features"][0]["expression"] = "$channel"                     # kind mismatch
        fix = correction(definitions=[definition()], rules=[rule_v2("rule-high-amount", "gte($amount, 5000)", name="High amount")],
                         features=[feature_v2("feat-amount", "$amount", name="amount")])
        store = FakeStore()
        result, processes = self.run_with([first, fix], store=store)
        self.assertEqual((result["attempts"], result["dropped"]), (2, 0))
        self.assertEqual([v["attempt_kind"] for _, _, v, _ in store.attempts], ["full", "correction"])
        self.assertEqual(store.attempts[1][1]["rules"][0]["item_id"], "rule-high-amount")     # the correction as returned
        context = processes.calls[1]["correction"]
        self.assertEqual(processes.calls[1]["schema_name"], CORRECTION_SCHEMA_NAME)
        self.assertIn("replaceable_item_ids", processes.calls[1]["footer"])
        failing = {item["item_id"]: item for item in context["failing_items"]}
        # The rule depending on the rejected definition and the z feature fail too (undefined profile).
        self.assertEqual(set(failing), {"def-acct-amount", "rule-high-amount", "feat-amount", "rule-z", "feat-amount-z"})
        parse = failing["rule-high-amount"]["errors"][0]
        self.assertEqual((parse["code"], parse["source"]), ("invalid_expression", "local"))
        self.assertIn("character 13", parse["message"])
        self.assertIn("gte($amount <HERE>5000)", parse["message"])
        self.assertEqual(failing["feat-amount"]["errors"][0]["source"], "feature_set_validation")
        self.assertEqual(failing["def-acct-amount"]["errors"][0]["source"], "ingestion_definition_validation")
        self.assertEqual(context["kept_definitions"], [])
        self.assertEqual({i["item_id"] for i in context["kept_items"]}, {"feature_set", "scenario"})
        # The parseable items were validated by the decision contract in the same attempt.
        self.assertEqual([r["name"] for r in processes.requests[1]["candidates"][0]["rules"]], ["Unusual amount"])
        content, validation, _ = self.finished[0]
        self.assertTrue(validation["valid"])
        self.assertEqual([r["item_id"] for r in content["scenario"]["rules"]], ["rule-high-amount", "rule-z"])
        self.assertEqual(content["scenario"]["rules"][1]["depends_on"][0]["item_id"], "def-acct-amount")
        self.assertEqual(content["definitions"][0]["value_field"], "amount")

    def test_unrequested_replacements_are_ignored_and_withdrawals_are_dropped(self):
        first = suggestion_v2()
        first["scenario"]["rules"][0]["formula"] = "gte($amount,, 1)"
        fix = correction(rules=[rule_v2("rule-z", "gte($amount, 1)")], withdraw_item_ids=["rule-high-amount", "feat-amount"])
        store = FakeStore()
        result, _ = self.run_with([first, fix], store=store)
        self.assertEqual((result["attempts"], result["dropped"], result["rules"]), (2, 1, 1))
        content, _, _ = self.finished[0]
        self.assertEqual(json.loads(content["scenario"]["rules"][0]["formula_json"]), gte(z("acct_amount"), 4))   # rule-z unchanged
        self.assertEqual(content["dropped_items"], [{"item_id": "rule-high-amount", "section": "rule", "cause": "withdrawn",
                                                     "reasons": ["withdrawn by the model during correction"], "name": "High amount"}])
        notes = store.attempts[1][2]["notes"]
        self.assertTrue(any("'rule-z'" in note and "not requested" in note for note in notes), notes)
        self.assertTrue(any("'feat-amount'" in note for note in notes), notes)

    def test_partial_acceptance_drops_failing_items_and_their_dependants(self):
        bad = suggestion_v2()
        bad["definitions"][0]["value_field"] = "nope"                 # never fixed
        bad["scenario"]["rules"][0]["formula"] = "gte($amount, 5000"  # never fixed
        log = Events()
        result, processes = self.run_with([bad, correction(), correction()], log=log)
        self.assertEqual((result["status"], result["attempts"], result["dropped"]), ("completed", 3, 5))
        content, validation, _ = self.finished[0]
        self.assertTrue(validation["valid"])
        dropped = {d["item_id"]: d for d in content["dropped_items"]}
        self.assertEqual(set(dropped), {"def-acct-amount", "rule-high-amount", "rule-z", "feat-amount-z", "scenario"})
        self.assertEqual(dropped["def-acct-amount"]["cause"], "invalid")
        self.assertIn("ingestion_definition_validation/invalid_definition", dropped["def-acct-amount"]["reasons"][0])
        self.assertIn("found the end of the text", dropped["rule-high-amount"]["reasons"][0])
        self.assertEqual(dropped["rule-z"]["cause"], "dependency")
        self.assertIn("depends on dropped profile acct_amount (def-acct-amount)", dropped["rule-z"]["reasons"][0])
        self.assertIn("depends on dropped profile acct_amount", dropped["feat-amount-z"]["reasons"][0])
        self.assertEqual(dropped["scenario"]["reasons"][0], "no valid rules remain")
        self.assertEqual(content["definitions"], [])
        self.assertIsNone(content["scenario"])
        self.assertEqual([f["item_id"] for f in content["feature_set"]["features"]], ["feat-amount"])
        self.assertTrue(content["limitations"][-1].startswith("Dropped during validation: 5 item(s)"))
        self.assertEqual(validation["dropped_items"], content["dropped_items"])
        # The remainder was re-validated without the dropped definition overlaid.
        self.assertEqual(processes.requests[-1]["statistical_definitions"]["proposed"], [])
        self.assertEqual(processes.requests[-1]["candidates"], [])
        events = [name for name, _ in log.events]
        self.assertIn("setup.items_dropped", events)
        self.assertEqual([f.get("attempt_kind") for name, f in log.events if name == "setup.attempt.started"], ["full", "correction", "correction"])

    def test_live_bracket_failures_are_reported_per_item_and_dropped_if_never_fixed(self):
        """Replays the real failing outputs (v1 AST JSON) on the fixture tenant:
        each failing item is reported with position and snippet; the valid
        items survive."""
        value = suggestion()
        failing = [item for item in LIVE["failing"] if item["attempt"] == 1]
        features = value["feature_set"]["features"]
        rules = value["scenario"]["rules"]
        for index, item in enumerate(i for i in failing if i["section"] == "feature"):
            features.append({"item_id": item["item_id"], "name": f"live_{index}", "kind": "numeric", "expression_json": item["expression_json"],
                             "categories": [], "impute": 0, "missing_indicator": False, "reason": "Live expression"})
        for item in (i for i in failing if i["section"] == "rule"):
            rules.append({"item_id": item["item_id"], "name": item["item_id"], "description": "", "formula_json": item["formula_json"],
                          "score_modifier": 20, "reason": "Live", "fraud_pattern": "live"})
        value["scenario"]["rules"] = rules[:8]
        result, processes = self.run_with([value, correction(), correction()])
        context = processes.calls[1]["correction"]
        reported = {item["item_id"]: item["errors"][0] for item in context["failing_items"]}
        expected = {i["item_id"] for i in failing if i["section"] == "feature"} | {i["item_id"] for i in failing if i["section"] == "rule"} & {r["item_id"] for r in rules[:8]}
        self.assertEqual(set(reported), expected)
        for item_id, finding in reported.items():
            self.assertEqual(finding["code"], "invalid_ast")
            self.assertIn("<HERE>", finding["message"])
            self.assertRegex(finding["message"], r"\(character \d+, line 1 column \d+\)")
        content, _, _ = self.finished[0]
        self.assertEqual({f["item_id"] for f in content["feature_set"]["features"]}, {"feat-amount", "feat-amount-z"})
        self.assertEqual({r["item_id"] for r in content["scenario"]["rules"]}, {"rule-high-amount", "rule-z"})
        self.assertEqual({d["item_id"] for d in content["dropped_items"]}, expected)

    def test_nothing_valid_remaining_fails_without_storing(self):
        bad = suggestion_v2()
        bad["definitions"] = []
        bad["feature_set"] = None
        bad["scenario"]["score_review_threshold"] = 90                # threshold order never fixed
        with self.assertRaises(ValidationExhausted):
            self.run_with([bad, correction(), correction()])
        self.assertEqual(self.finished, [])

    def test_truncated_full_response_is_retried_with_reduced_caps(self):
        many = suggestion_v2()
        many["scenario"]["rules"] = [rule_v2(f"rule-{n}", f"gte($amount, {n})") for n in range(1, 7)]
        log = Events()
        result, processes = self.run_with([TruncatedOutput("cut off at max_tokens", text='{"schema_version": 2, "summ'), many], log=log)
        self.assertEqual((result["attempts"], result["rules"], result["dropped"]), (2, REDUCED_CAPS["rules"], 2))
        retry = processes.calls[1]
        self.assertEqual(retry["schema_name"], SCHEMA_NAME)
        self.assertIn("OUTPUT BUDGET FOR THIS ATTEMPT", retry["instructions"])
        self.assertIn(f"at most {REDUCED_CAPS['definitions']} definitions, {REDUCED_CAPS['features']} features and {REDUCED_CAPS['rules']} rules", retry["instructions"])
        self.assertNotIn("OUTPUT BUDGET", processes.calls[0]["instructions"])
        self.assertEqual(retry["correction"]["task"], "full_response_again")
        self.assertEqual(retry["correction"]["previous_errors"][0]["code"], "output_truncated")
        self.assertNotIn("unparseable_response", json.dumps(retry["correction"]))
        content, _, _ = self.finished[0]
        self.assertEqual([d["item_id"] for d in content["dropped_items"]], ["rule-5", "rule-6"])
        self.assertEqual(content["dropped_items"][0]["cause"], "cap")
        started = [f for name, f in log.events if name == "setup.attempt.started"]
        self.assertEqual([(f["max_rules"], f["items_requested"]) for f in started],
                         [(DEFAULT_CAPS["rules"], sum(DEFAULT_CAPS.values())), (REDUCED_CAPS["rules"], sum(REDUCED_CAPS.values()))])

    def test_truncated_correction_keeps_valid_items_and_asks_for_fewer(self):
        first = suggestion_v2()
        first["scenario"]["rules"] = [rule_v2("rule-ok", "gte($amount, 1)")] + [rule_v2(f"rule-bad-{n}", "gte($amount") for n in range(4)]
        fix = correction(rules=[rule_v2("rule-bad-0", "gte($amount, 2)"), rule_v2("rule-bad-1", "gte($amount, 3)")])
        result, processes = self.run_with([first, TruncatedOutput("cut off", text="{"), fix], attempts=3)
        third = processes.calls[2]
        self.assertEqual(third["schema_name"], CORRECTION_SCHEMA_NAME)
        self.assertEqual([i["item_id"] for i in third["correction"]["failing_items"]], ["rule-bad-0", "rule-bad-1"])
        self.assertIn("only 2 item(s) are requested", third["footer"])
        self.assertEqual(third["correction"]["previous_attempt_errors"][0]["code"], "output_truncated")
        content, _, _ = self.finished[0]
        self.assertEqual([r["item_id"] for r in content["scenario"]["rules"]], ["rule-ok", "rule-bad-0", "rule-bad-1"])
        self.assertEqual(sorted(d["item_id"] for d in content["dropped_items"]), ["rule-bad-2", "rule-bad-3"])
        self.assertEqual(result["attempts"], 3)

    def test_item_schema_errors_fail_only_that_item(self):
        broken = suggestion_v2()
        del broken["scenario"]["rules"][0]["fraud_pattern"]
        broken["scenario"]["rules"][1]["item_id"] = "Bad Id"
        result, processes = self.run_with([broken, correction(rules=[rule_v2("rule-high-amount", "gte($amount, 5000)")])])
        context = processes.calls[1]["correction"]
        self.assertEqual([(i["item_id"], i["errors"][0]["code"]) for i in context["failing_items"]], [("rule-high-amount", "schema")])
        self.assertEqual(result["attempts"], 2)
        content, validation, _ = self.finished[0]
        self.assertEqual([r["item_id"] for r in content["scenario"]["rules"]], ["rule-high-amount", "rule-2"])
        self.assertTrue(any("replaced by 'rule-2'" in note for note in validation["notes"]))

    def test_unusable_output_is_retried_as_a_full_response(self):
        result, processes = self.run_with([MalformedOutput("no structured output", text="I cannot"), "not json", suggestion_v2()])
        self.assertEqual(result["attempts"], 3)
        self.assertEqual(processes.calls[1]["correction"]["previous_errors"][0]["code"], "malformed_output")
        unparseable = processes.calls[2]["correction"]["previous_errors"][0]
        self.assertEqual(unparseable["code"], "unparseable")
        self.assertIn("<HERE>", unparseable["message"])
        self.assertEqual([c["schema_name"] for c in processes.calls], [SCHEMA_NAME] * 3)

    def test_withdrawing_everything_fails_without_further_attempts(self):
        first = suggestion_v2()
        first["definitions"], first["feature_set"] = [], None
        first["scenario"]["rules"] = [rule_v2("rule-a", "gte($amount")]
        with self.assertRaisesRegex(ValidationExhausted, "no setup items remain"):
            self.run_with([first, correction(withdraw_item_ids=["rule-a"]), correction()])
        self.assertEqual(self.finished, [])

    def test_empty_suggestion_is_retried_as_a_full_response(self):
        empty = suggestion_v2()
        empty["definitions"], empty["feature_set"], empty["scenario"] = [], None, None
        result, processes = self.run_with([empty, suggestion_v2()])
        self.assertEqual(result["attempts"], 2)
        self.assertEqual(processes.calls[1]["correction"]["previous_errors"][0]["code"], "empty_suggestion")

    def test_wrong_schema_version_is_a_response_error(self):
        wrong = suggestion_v2()
        wrong["schema_version"] = 3
        with self.assertRaises(ValidationExhausted):
            self.run_with([wrong, wrong, wrong])

    def test_model_change_during_run_aborts(self):
        processes = FakeProcesses(self.root, [suggestion_v2()], model_revisions=["rev-1", "rev-2"])
        with self.assertRaisesRegex(ValueError, "changed during the setup run"):
            run_setup(FakeStore(), processes, configuration(self.root))

    def test_kill_switch_is_rechecked_before_each_model_call(self):
        processes = FakeProcesses(self.root, [suggestion_v2()])
        with self.assertRaises(ModelCallsDisabledDuringRun):
            run_setup(FakeStore(allowed=False), processes, configuration(self.root))
        self.assertEqual(processes.corrections, [])

    def test_zero_data_scenario_only_suggestion_is_valid(self):
        only = suggestion_v2()
        only["definitions"], only["feature_set"] = [], None
        only["scenario"]["rules"] = only["scenario"]["rules"][:1]
        result, processes = self.run_with([only])
        self.assertEqual((result["definitions"], result["features"], result["rules"]), (0, 0, 1))
        self.assertEqual([r["definitions"] for r in processes.definition_requests], [[]])     # the initial name-rules call only

    def test_helper_names_must_not_shadow_catalogue_functions(self):
        check_helper_names({"rule_functions": [{"name": "Aggregator"}], "feature_functions": ["filter"]})
        with self.assertRaisesRegex(ValueError, "reserved as compact-expression helpers"):
            check_helper_names({"rule_functions": [{"name": "Within"}]})


class LocalCheckTests(unittest.TestCase):
    def test_local_checks(self):
        value, _, _ = decode_full(json.dumps(suggestion_v2()))
        value["scenario"]["rules"][0]["score_modifier"] = 3
        value["scenario"]["score_block_and_review_threshold"] = 20
        value["feature_set"]["object_type"] = "unknown"
        value["definitions"][0]["reason"] = " "
        value["feature_set"]["features"][0]["expression"] = "42"
        errors, parsed = local_errors(value, bundle(), DEFAULT_SCORING_POLICY)
        codes = {(e["item_id"], e["code"]) for e in errors}
        self.assertTrue({("rule-high-amount", "score_below_minimum"), ("scenario", "threshold_order"), ("feature_set", "unknown_object_type"),
                         ("def-acct-amount", "missing_reason"), ("feat-amount", "constant_expression")} <= codes, codes)
        self.assertIn("feat-amount-z", parsed)

    def test_item_ids_are_rekeyed_deterministically(self):
        value = suggestion_v2()
        value["scenario"]["rules"][1]["item_id"] = "rule-high-amount"
        value["feature_set"]["item_id"] = "features"
        response, errors, notes = decode_full(json.dumps(value))
        self.assertEqual(errors, [])
        self.assertEqual([r["item_id"] for r in response["scenario"]["rules"]], ["rule-high-amount", "rule-2"])
        self.assertEqual(response["feature_set"]["item_id"], "feature_set")
        self.assertEqual(len(notes), 2)

    def test_merge_replaces_in_place_and_keeps_header_items(self):
        response, _, _ = decode_full(json.dumps(suggestion_v2()))
        header = {k: v for k, v in response["scenario"].items() if k != "rules"}
        header.update(item_id="anything", score_review_threshold=25)
        merged, withdrawn, notes = merge_correction(response, correction(scenario=header, rules=[rule_v2("rule-z", "true")]),
                                                    {"scenario": "scenario", "rule-z": "rule"})
        self.assertEqual(merged["scenario"]["item_id"], "scenario")
        self.assertEqual(merged["scenario"]["score_review_threshold"], 25)
        self.assertEqual([r["item_id"] for r in merged["scenario"]["rules"]], ["rule-high-amount", "rule-z"])
        self.assertEqual(merged["scenario"]["rules"][1]["formula"], "true")
        self.assertEqual((withdrawn, notes), ([], []))
        self.assertEqual(response["scenario"]["score_review_threshold"], 20)        # input untouched

    def test_fingerprint_ignores_explanations(self):
        a, b = suggestion(), suggestion()
        for value in (a, b):
            for item in [*value["definitions"]]:
                item.update(depends_on=[], warnings=[], value_type="float")
        b["scenario"]["rules"][0]["reason"] = "Different words"
        b["definitions"][0]["item_id"] = "def-other"
        self.assertEqual(setup_fingerprint(a), setup_fingerprint(b))
        b["scenario"]["rules"][0]["score_modifier"] = 25
        self.assertNotEqual(setup_fingerprint(a), setup_fingerprint(b))

    def test_strict_mode_schema_shape(self):
        """Every object closed with every property required (OpenAI/OpenRouter
        strict mode, Bedrock/Anthropic structured outputs) and at most 16
        union-typed properties (Bedrock)."""
        for schema in (SETUP_RESPONSE_SCHEMA, CORRECTION_SCHEMA):
            unions = []

            def walk(node):
                if isinstance(node, dict):
                    if node.get("type") == "object":
                        self.assertIs(node.get("additionalProperties"), False)
                        self.assertEqual(sorted(node["required"]), sorted(node["properties"]))
                    if isinstance(node.get("type"), list) or "anyOf" in node:
                        unions.append(node)
                    for child in node.values():
                        walk(child)
                elif isinstance(node, list):
                    for child in node:
                        walk(child)
            walk(schema)
            self.assertLessEqual(len(unions), 16)

    def test_data_model_projection_omits_archived_metadata(self):
        model = {"RevisionID": "r", "RecordLookupField": "object_id", "Tables": {
            "payments": {"Fields": {"amount": {"Type": "float"}, "old": {"Type": "string", "Archived": True},
                                    "channel": {"Type": "string", "IsEnum": True, "EnumValues": ["web", "app"]}},
                         "LinksToSingle": {"account": {"ParentTableName": "accounts", "ParentFieldName": "id", "ChildFieldName": "account_id"}}},
            "legacy": {"Archived": True, "Fields": {}}}}
        projected = data_model(model)
        self.assertEqual(list(projected["object_types"]), ["payments"])
        self.assertEqual(sorted(projected["object_types"]["payments"]["fields"]), ["amount", "channel"])
        self.assertEqual(projected["object_types"]["payments"]["fields"]["channel"]["enum_values"], ["web", "app"])
        self.assertEqual(projected["object_types"]["payments"]["links"][0]["parent_table"], "accounts")


if __name__ == "__main__":
    unittest.main()
