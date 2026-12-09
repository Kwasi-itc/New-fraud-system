"""Python-side contract tests for the artifact format and the claim response
(plan section 7: contract tests run from both the Go and Python sides)."""
import json
from pathlib import Path

import jsonschema
import numpy as np
import pytest

from anomaly_trainer import artifact as artifacts
from anomaly_trainer.features import parse_version
from anomaly_trainer.scoring import ReferenceScorer
from anomaly_trainer.training import ParameterError, build_artifact, parse_parameters, parse_request

ENGINE = Path(__file__).resolve().parents[3] / "backend" / "decision-engine-service"
SCHEMA = json.loads((ENGINE / "internal/domain/anomaly/schema/tree_ensemble_v1.schema.json").read_text())
GO_FIXTURE = json.loads((ENGINE / "internal/domain/anomaly/testdata/isolation_forest_fixture.json").read_text())
CLAIM = json.loads((ENGINE / "internal/httpapi/handlers/testdata/training_claim_response.json").read_text())


def validator():
    return jsonschema.Draft202012Validator(SCHEMA, format_checker=jsonschema.FormatChecker())


def trained(n=3000, seed=0, **algorithm):
    rng = np.random.default_rng(seed)
    values = np.column_stack([rng.lognormal(3, 1, n), rng.integers(0, 24, n).astype(float),
                              rng.integers(0, 3, n).astype(float)])
    values[rng.random(n) < 0.03, 0] = np.nan
    request_doc = json.loads(json.dumps(CLAIM["training_request"]))
    request_doc["parameters"]["algorithm"].update(algorithm)
    return build_artifact(parse_version(CLAIM["feature_set_version"]), parse_request(request_doc), values,
                          np.zeros(n, bool), rows_available=n, rows_excluded=5, sampled=False, seed=99,
                          limits=artifacts.Limits())


def test_generated_artifact_validates_against_the_go_schema():
    for params in ({}, {"max_features": 0.5, "bootstrap": True, "n_estimators": 17, "calibration_points": 2,
                        "parity_vectors": 1}):
        t = trained(**params)
        document = json.loads(t.raw)
        validator().validate(document)
        assert t.checksum == artifacts.checksum(t.raw)
        assert document["training"]["trainer"] == "anomaly-trainer"
        assert len(document["parity"]["vectors"]) == CLAIM["training_request"]["parameters"]["algorithm"]["parity_vectors"] \
            if not params else len(document["parity"]["vectors"]) == 1


def test_artifact_bytes_are_deterministic_for_the_same_inputs():
    a, b = trained(seed=3), trained(seed=3)
    da, db = json.loads(a.raw), json.loads(b.raw)
    da["training"].pop("trained_at"), db["training"].pop("trained_at")
    assert da == db


def test_go_fixture_validates_and_scores_identically():
    validator().validate(GO_FIXTURE)
    artifacts.validate(GO_FIXTURE, len(json.dumps(GO_FIXTURE)))
    scorer = ReferenceScorer(GO_FIXTURE)
    tolerance = GO_FIXTURE["parity"]["tolerance"]
    worst = 0.0
    for v in GO_FIXTURE["parity"]["vectors"]:
        result = scorer.score(v["inputs"])
        worst = max(worst, abs(result.raw - v["raw"]))
        assert abs(result.raw - v["raw"]) <= tolerance["raw"]
        assert abs(result.score - v["score"]) <= tolerance["score"]
    assert worst <= 1e-15


def test_tampered_artifact_is_refused_by_the_python_validator():
    document = json.loads(trained().raw)
    tree = document["trees"][0]
    node = next(i for i, f in enumerate(tree["feature"]) if f >= 0)
    tree["threshold"][node] += 1e6
    with pytest.raises(artifacts.ArtifactError):
        artifacts.validate(document, 1000)
    document = json.loads(trained().raw)
    document["trees"][0]["leaf_value"][-1] += 0.5
    with pytest.raises(artifacts.ArtifactError):
        artifacts.validate(document, 1000)


def test_limits_refuse_oversized_artifacts():
    t = trained()
    with pytest.raises(artifacts.ArtifactError) as error:
        artifacts.validate(json.loads(t.raw), len(t.raw), artifacts.Limits(max_bytes=1000))
    assert error.value.reason == "artifact_limits_exceeded"


def test_claim_fixture_parses():
    request = parse_request(CLAIM["training_request"])
    version = parse_version(CLAIM["feature_set_version"])
    assert request.feature_set_version_id == version.id
    assert version.input_names == CLAIM["feature_set_version"]["input_names"]
    assert request.parameters.algorithm.forest.n_estimators == 200 and request.parameters.algorithm.random_seed is None
    assert request.lease_token == CLAIM["training_request"]["lease_token"]


@pytest.mark.parametrize("change", [
    {"algorithm": {"family": "random_forest"}},
    {"algorithm": {"n_estimators": 0}},
    {"algorithm": {"max_samples": 5000}},
    {"algorithm": {"max_features": 0}},
    {"algorithm": {"calibration_points": 1}},
    {"algorithm": {"parity_vectors": 1001}},
    {"algorithm": {"contamination": 0.1}},
    {"min_rows": 5},
    {"max_rows": 10},
    {"unknown": 1},
])
def test_parameters_are_validated_not_ignored(change):
    document = json.loads(json.dumps(CLAIM["training_request"]["parameters"]))
    for key, value in change.items():
        if key == "algorithm":
            document["algorithm"].update(value)
        else:
            document[key] = value
    with pytest.raises(ParameterError):
        parse_parameters(document)
