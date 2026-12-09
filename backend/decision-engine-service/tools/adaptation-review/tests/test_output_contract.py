from copy import deepcopy
import json
from pathlib import Path
import tempfile
import unittest

from jsonschema import ValidationError

from adaptation_review.config import Config
from adaptation_review.evidence import evidence_index
from adaptation_review.schema import candidates, fingerprint
from test_review import response, bundle


class OutputContractTests(unittest.TestCase):
    def test_formula_repair_can_preserve_scores_without_fraud_labels(self):
        value,evidence=response(),bundle()
        proposal=value['proposals'][0]
        proposal.update(kind='revise_scenario',scenario_id='scenario',baseline_iteration_id='iteration')
        definition=proposal['definition']
        old_formula={'function':'gt','children':[{'function':'field_ref','named_children':{'field':{'constant':'amount'}}},{'constant':1000}]}
        corrected=deepcopy(old_formula);corrected['children'][1]['constant']=10000
        evidence['active_scenarios']=[{'id':'scenario','live_iteration_id':'iteration','trigger_object_type':'transactions',**{key:definition[key] for key in ('score_review_threshold','score_block_and_review_threshold','score_decline_threshold')}}]
        evidence['active_rules']=[{'id':'rule','iteration_id':'iteration','stable_rule_id':'rule','score_modifier':25,'formula':old_formula}]
        rule=definition['rules'][0]
        rule.update(stable_rule_id='rule',formula_json=json.dumps(corrected))
        rule['score_justification'].update(calibration_status='aligned_with_existing_scale',reference_rule_ids=['rule'],rationale='Retain the existing 25 points while correcting the formula; outcome effects require testing.')
        definition['scoring_calibration'].update(status='unchanged_existing',reference_scenario_ids=['scenario'])
        self.assertFalse(evidence.get('investigator_reviews'))
        converted=candidates(value,evidence)
        self.assertEqual(converted[0]['rules'][0]['score_modifier'],25)
        self.assertEqual(converted[0]['score_review_threshold'],25)
        self.assertEqual(converted[0]['rules'][0]['formula'],corrected)

    def test_structured_observation_and_computed_scoring(self):
        analyses = []
        self.assertEqual(len(candidates(response(), bundle(), analyses)), 1)
        analysis = analyses[0]
        self.assertEqual(analysis["maximum_theoretical_score"], 25)
        self.assertEqual(analysis["no_rules_match"]["outcome"], "approve")
        self.assertEqual(analysis["rule_impacts"][0]["standalone_outcome"], "review")
        self.assertEqual(analysis["outcome_bands"]["review"], {"lower_inclusive": 25, "upper_exclusive": 50})

    def test_monitor_signal_evidence_resolves_and_quotes_exact_facts(self):
        evidence = bundle()
        evidence["monitor_signals"] = [{"id": "sig-1", "monitor_name": "h4_payout_insufficient_funds", "group_key": "merchant-7",
                                        "observed": 25, "threshold": 20, "state": "open",
                                        "evidence": {"summary": "merchant_id=merchant-7 count: observed 25, threshold >= 20"}}]
        index = evidence_index(evidence, annotate=True)
        self.assertIn("monitor_signal:sig-1", index)
        self.assertEqual(evidence["monitor_signals"][0]["evidence_id"], "monitor_signal:sig-1")
        value = response()
        observation = value["observations"][0]
        observation["evidence"].append({"evidence_id": "monitor_signal:sig-1", "explanation": "A payout-failure monitor fired for the merchant"})
        observation["facts"].append({"evidence_id": "monitor_signal:sig-1", "field_path": "observed", "value_json": "25"})
        self.assertEqual(len(candidates(value, evidence)), 1)
        observation["facts"][-1]["value_json"] = "26"
        with self.assertRaises(ValueError): candidates(value, evidence)

    def test_rule_outcome_evidence_resolves_and_quotes_investigator_counts(self):
        from adaptation_review.rule_outcomes import case_outcomes
        evidence = bundle()
        cases = case_outcomes({"cases": 30, "decisions_in_cases": 34, "open": 4, "confirmed_risk": 6, "false_positive": 18, "valuable_alert": 2})
        evidence["rule_outcomes"] = {"window": {}, "counting": {}, "anomaly_bands": [], "scenarios": [],
                                     "rules": [{"evidence_id": "rule_outcome:scenario:rule", "scenario_id": "scenario", "rule_id": "rule",
                                                "rule_name": "High amount", "executions": 900, "hits": 40, "cases": cases}]}
        self.assertEqual((cases["resolved"], cases["precision"], cases["precision_status"]), (24, 0.25, "ok"))
        index = evidence_index(evidence)
        self.assertIs(index["rule_outcome:scenario:rule"], evidence["rule_outcomes"]["rules"][0])
        value = response()
        observation = value["observations"][0]
        observation["evidence"].append({"evidence_id": "rule_outcome:scenario:rule", "explanation": "Investigators closed 18 of 24 resolved cases as false positives"})
        observation["facts"].append({"evidence_id": "rule_outcome:scenario:rule", "field_path": "cases.false_positive", "value_json": "18"})
        observation["facts"].append({"evidence_id": "rule_outcome:scenario:rule", "field_path": "cases.precision", "value_json": "0.25"})
        self.assertEqual(len(candidates(value, evidence)), 1)
        observation["facts"][-1]["value_json"] = "0.5"
        with self.assertRaises(ValueError): candidates(value, evidence)
        # Small samples withhold precision: quoting a value for it fails.
        self.assertEqual(case_outcomes({"cases": 5, "confirmed_risk": 4, "false_positive": 1})["precision_status"], "insufficient_sample")
        self.assertIsNone(case_outcomes({"cases": 5, "confirmed_risk": 4, "false_positive": 1})["precision"])
        self.assertEqual(case_outcomes({"cases": 3, "open": 3})["precision_status"], "no_resolved_cases")

    def test_flat_observations_are_rejected(self):
        value = response()
        value["observations"] = ["unstructured finding"]
        with self.assertRaises(ValidationError): candidates(value, bundle())

    def test_fabricated_entity_and_fact_values_are_rejected(self):
        for change in ("entity", "fact", "field"):
            value = response()
            observation = value["observations"][0]
            if change == "entity": observation["relevant_entities"][0]["id"] = "another-tenant-transaction"
            if change == "fact": observation["facts"][0]["value_json"] = "999999"
            if change == "field": observation["facts"][0]["field_path"] = "fields.private_field_not_exported"
            with self.subTest(change=change), self.assertRaises(ValueError): candidates(value, bundle())

    def test_fact_numeric_equivalence_preserves_string_and_boolean_types(self):
        value = response()
        value["observations"][0]["facts"][0]["value_json"] = "9000.0"
        self.assertEqual(len(candidates(value, bundle())), 1)
        for fact in ('"9000"', 'true', 'NaN'):
            value["observations"][0]["facts"][0]["value_json"] = fact
            with self.subTest(fact=fact), self.assertRaises(ValueError): candidates(value, bundle())

    def test_missing_observation_evidence_is_rejected_without_proposals(self):
        value = response()
        value["proposals"] = []
        value["observations"][0]["evidence"][0]["evidence_id"] = "decision:other-tenant"
        with self.assertRaisesRegex(ValueError, "missing evidence"): candidates(value, bundle())

    def test_proposal_must_link_to_a_real_observation(self):
        value = response()
        value["proposals"][0]["observation_ids"] = ["invented-observation"]
        with self.assertRaisesRegex(ValueError, "observation_ids"): candidates(value, bundle())

    def test_duplicate_observation_ids_are_rejected(self):
        value = response()
        value["observations"].append(deepcopy(value["observations"][0]))
        with self.assertRaisesRegex(ValueError, "duplicate observation"): candidates(value, bundle())

    def test_new_small_positive_scores_are_rejected(self):
        for score in (1, 2, 3, 9):
            value = response()
            value["proposals"][0]["definition"]["rules"][0]["score_modifier"] = score
            with self.subTest(score=score), self.assertRaisesRegex(ValueError, "rule score.*minimum"): candidates(value, bundle())

    def test_low_review_boundary_is_rejected(self):
        value = response()
        value["proposals"][0]["definition"]["score_review_threshold"] = 1
        with self.assertRaisesRegex(ValueError, "review threshold.*minimum"): candidates(value, bundle())

    def test_missing_score_and_boundary_justifications_are_rejected(self):
        for field in ("score", "decline"):
            value = response()
            definition = value["proposals"][0]["definition"]
            if field == "score": definition["rules"][0]["score_justification"]["relative_weight_explanation"] = "  "
            else: definition["outcome_justifications"]["decline"]["rationale"] = ""
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "explanation"): candidates(value, bundle())

    def test_unavailable_score_references_are_rejected(self):
        value = response()
        value["proposals"][0]["definition"]["rules"][0]["score_justification"]["reference_rule_ids"] = ["foreign-rule"]
        with self.assertRaisesRegex(ValueError, "unavailable rule"): candidates(value, bundle())

    def test_arithmetic_and_outcome_claims_are_checked(self):
        for change in ("sum", "outcome", "standalone", "duplicate_index"):
            value = response()
            definition = value["proposals"][0]["definition"]
            if change == "sum": definition["outcome_examples"][1]["total_score"] = 100
            if change == "outcome": definition["outcome_examples"][1]["expected_outcome"] = "decline"
            if change == "standalone": definition["rules"][0]["score_justification"]["standalone_outcome"] = "approve"
            if change == "duplicate_index": definition["outcome_examples"][1]["matched_rule_indexes"] = [0, 0]
            with self.subTest(change=change), self.assertRaises(ValueError): candidates(value, bundle())

    def test_unchanged_legacy_values_require_exact_baseline_preservation(self):
        value, evidence = response(), bundle()
        proposal = value["proposals"][0]
        proposal.update(kind="revise_scenario", scenario_id="scenario", baseline_iteration_id="iteration")
        definition = proposal["definition"]
        definition.update(score_review_threshold=1, score_block_and_review_threshold=10, score_decline_threshold=20)
        definition["scoring_calibration"]["status"] = "unchanged_existing"
        definition["rules"][0].update(stable_rule_id="rule", score_modifier=1)
        definition["rules"][0]["score_justification"]["calibration_status"] = "unchanged_existing"
        definition["outcome_examples"][1]["total_score"] = 1
        evidence["active_scenarios"] = [{"id": "scenario", "live_iteration_id": "iteration", "trigger_object_type": "transactions", "score_review_threshold": 1, "score_block_and_review_threshold": 10, "score_decline_threshold": 20}]
        evidence["active_rules"] = [{"id": "rule", "iteration_id": "iteration", "stable_rule_id": "rule", "score_modifier": 1, "formula": {"constant": True}}]
        self.assertEqual(len(candidates(value, evidence)), 1)
        definition["rules"][0]["formula_json"] = '{"constant":false}'
        with self.assertRaisesRegex(ValueError, "minimum"): candidates(value, evidence)

    def test_configurable_guardrails_are_enforced(self):
        evidence = bundle()
        evidence["scoring_policy"]["minimum_positive_rule_score"] = 30
        with self.assertRaisesRegex(ValueError, "minimum"): candidates(response(), evidence)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            value = {"contract_command": [str(root / "helper")], "codex_command": [str(root / "codex")],
                     "codex_home": str(root), "artifact_directory": str(root),
                     "scoring_policy": {"minimum_review_threshold": 50}}
            path = root / "config.json"
            path.write_text(json.dumps(value))
            self.assertEqual(Config.load(path).scoring_policy["minimum_review_threshold"], 50)
            value["scoring_policy"]["misspelled_setting"] = 3
            path.write_text(json.dumps(value))
            with self.assertRaisesRegex(ValueError, "scoring_policy"): Config.load(path)

    def test_metadata_citations_and_score_rationale_do_not_change_fingerprint(self):
        evidence = bundle()
        evidence["active_scenarios"] = [{"id": "scenario", "name": "Existing scenario"}]
        indexed = evidence_index(evidence, annotate=True)
        self.assertEqual(indexed["scenario:scenario"]["id"], "scenario")
        left = response()["proposals"][0]
        right = deepcopy(left)
        right["definition"]["rules"][0]["score_justification"]["rationale"] = "Clarified reasoning"
        self.assertEqual(fingerprint(left), fingerprint(right))


if __name__ == "__main__": unittest.main()
