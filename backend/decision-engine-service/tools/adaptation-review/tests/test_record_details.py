from copy import deepcopy
import json
import unittest

from jsonschema import Draft202012Validator, ValidationError

from adaptation_review.evidence import materialize_response, transaction_coverage
from adaptation_review.schema import candidates, PUBLISHED_RESPONSE_SCHEMA, RESPONSE_SCHEMA
from test_review import response, bundle


class RecordDetailsTests(unittest.TestCase):
    def test_sample_coverage_reports_exported_values_not_model_fields_or_unique_objects(self):
        decisions = [
            {"object_type": "transactions", "object_id": "same", "fields": {"amount": 0, "currency": None}},
            {"object_type": "transactions", "object_id": "same", "fields": {}},
        ]
        ingestions = [
            {"object_type": "transactions", "object_id": "same", "fields": {"date": "2026-12-01"}},
            {"object_type": "accounts", "fields": {}},
        ]
        original = deepcopy(decisions)
        counts = transaction_coverage(decisions, ingestions, {
            "transactions": ["currency", "date", "amount", "customer_id"], "accounts": ["account_id"],
        })
        self.assertEqual([s["object_type"] for s in counts], ["accounts", "transactions"])
        self.assertEqual(counts[0]["fields_available"], [])
        sample = counts[1]
        self.assertEqual(sample["decision_samples"], 2)
        self.assertEqual(sample["decision_samples_with_fields"], 1)
        self.assertEqual(sample["ingestion_samples_with_fields"], 1)
        self.assertEqual(sample["fields_available"], ["amount", "currency", "date"])
        self.assertIn("customer_id", sample["fields_allowed"])
        self.assertEqual(decisions, original)
        self.assertEqual(transaction_coverage([], [], {"transactions": ["amount"]}), [])
        json.dumps(counts)  # Saved metadata must contain no sets or source values.

    def test_decision_details_include_exported_body_and_historical_evaluation(self):
        value, evidence = response(), bundle()
        evidence["decisions"][0].update(model_revision="model-old", outcome="approve", score=0,
                                        created_at="2026-11-30T12:00:00Z", scenario_id="scenario", scenario_iteration_id="old-iteration",
                                        raw_request_body={"private_note": "must-not-copy-unexported-source"})
        evidence["active_scenarios"] = [{"id": "scenario", "live_iteration_id": "new-iteration", "score_review_threshold": 50}]
        evidence["historical_iterations"] = [{"id": "old-iteration", "scenario_id": "scenario", "score_review_threshold": 100,
                                            "score_block_and_review_threshold": 150, "score_decline_threshold": 200}]
        evidence["rule_executions"] = [{"id": "execution-one", "decision_id": "one", "rule_id": "rule-one",
                                        "rule_name": "Amount above 10000", "outcome": "no_hit", "score_modifier": 0,
                                        "evaluation": {"return_value": "unexported-evaluation-value"}}]
        candidates(value, evidence)
        published = materialize_response(value, evidence, 1048576)
        record = published["observations"][0]["evidence"][0]["record"]
        self.assertEqual(record["request_body"]["fields"], {"amount": 9000, "currency": "USD"})
        self.assertEqual(record["request_body"]["model_revision"], "model-old")
        self.assertEqual(record["evaluation"]["outcome"], "approve")
        self.assertEqual(record["evaluation"]["score_thresholds"]["score_review_threshold"], 100)
        self.assertEqual(record["evaluation"]["rule_executions"][0]["outcome"], "no_hit")
        self.assertNotIn("must-not-copy-unexported-source", json.dumps(published))
        self.assertNotIn("unexported-evaluation-value", json.dumps(published))
        self.assertNotIn("record", value["observations"][0]["evidence"][0])
        Draft202012Validator(PUBLISHED_RESPONSE_SCHEMA).validate(published)

    def test_model_cannot_author_its_own_record_snapshot(self):
        value = response()
        value["observations"][0]["evidence"][0]["record"] = {"request_body": {"amount": 999999}}
        with self.assertRaises(ValidationError):
            Draft202012Validator(RESPONSE_SCHEMA).validate(value)

    def test_ingestion_snapshot_is_partial_and_has_no_invented_evaluation(self):
        value = json.loads(json.dumps(response()).replace("decision:one", "ingestion:audit-one"))
        evidence = bundle()
        evidence["decisions"] = []
        evidence["evidence_ids"] = ["ingestion:audit-one"]
        evidence["ingestion_examples"] = [{"id": "audit-one", "evidence_id": "ingestion:audit-one", "object_id": "txn-one",
                                           "object_type": "transactions", "fields": {"amount": 9000, "currency": "USD"},
                                           "mode": "patch", "revision_id": "model-two", "created_at": "2026-11-30T12:00:00Z"}]
        candidates(value, evidence)
        record = materialize_response(value, evidence, 1048576)["observations"][0]["evidence"][0]["record"]
        self.assertEqual(record["request_body"], {"amount": 9000, "currency": "USD"})
        self.assertEqual(record["mode"], "patch")
        self.assertIsNone(record["evaluation"])
        self.assertIn("partial", record["request_body_scope"])

    def test_omitted_payload_is_explicit(self):
        evidence = bundle()
        evidence["decisions"][0].update(fields={}, payload_omitted=True, request_body_available=False)
        record = materialize_response(response(), evidence, 1048576)["observations"][0]["evidence"][0]["record"]
        self.assertTrue(record["payload_omitted"])
        self.assertFalse(record["request_body_available"])
        self.assertEqual(record["request_body"]["fields"], {})
        self.assertIsNone(record["request_body"]["model_revision"])

    def test_published_size_budget_fails_explicitly(self):
        with self.assertRaisesRegex(ValueError, "max_published_bytes"):
            materialize_response(response(), bundle(), 100)
        raw_bytes = len(json.dumps(response(), separators=(",", ":"), ensure_ascii=False).encode())
        with self.assertRaisesRegex(ValueError, "max_published_bytes"):
            materialize_response(response(), bundle(), raw_bytes + 10)

    def test_observation_id_cannot_break_detail_routes(self):
        value = response()
        value['observations'][0]['observation_id'] = 'customer/path?override'
        with self.assertRaisesRegex(ValueError, 'URL-safe slug'):
            candidates(value, bundle())

    def test_reader_facing_analysis_is_required(self):
        value = response()
        value["observations"][0]["analysis"] = " "
        with self.assertRaisesRegex(ValueError, "analysis"):
            candidates(value, bundle())


if __name__ == "__main__": unittest.main()
