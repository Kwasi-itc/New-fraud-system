"""Missing values: the engine imputes before traversal (no default direction
in v1), indicators carry the missingness, allow_missing and
max_missing_inputs gate what the engine will score."""
import json
from pathlib import Path

import numpy as np
import pytest

from anomaly_trainer import artifact as artifacts
from anomaly_trainer.features import ContractError, expand, parse_version
from anomaly_trainer.scoring import MissingPolicyError, ReferenceScorer
from anomaly_trainer.training import build_artifact, parse_request

CLAIM = json.loads((Path(__file__).resolve().parents[3] /
                    "backend/decision-engine-service/internal/httpapi/handlers/testdata/training_claim_response.json").read_text())


def version():
    return parse_version(CLAIM["feature_set_version"])


def test_expand_imputes_and_sets_indicators():
    v = version()
    values = np.array([[5.0, 3.0, 1.0], [np.nan, np.nan, 2.0], [np.inf, 7.0, 0.0]])
    x, missing = expand(v, values)
    # inputs: amount, amount__missing, hour_of_day (impute 12), channel
    assert x.tolist() == [[5.0, 0.0, 3.0, 1.0], [0.0, 1.0, 12.0, 2.0], [0.0, 1.0, 7.0, 0.0]]
    assert missing.tolist() == [[False] * 4, [True, False, True, False], [True, False, False, False]]


def test_expand_refuses_wrong_width():
    with pytest.raises(ContractError):
        expand(version(), np.zeros((2, 2)))


def test_version_must_match_input_names():
    doc = dict(CLAIM["feature_set_version"], input_names=["amount", "hour_of_day", "channel"])
    with pytest.raises(ContractError):
        parse_version(doc)


def _trained(values):
    v = version()
    r = parse_request(CLAIM["training_request"])
    return build_artifact(v, r, values, np.zeros(len(values), bool), rows_available=len(values), rows_excluded=0,
                          sampled=False, seed=11, limits=artifacts.Limits())


def test_allow_missing_and_max_missing_follow_training_data():
    rng = np.random.default_rng(0)
    values = np.column_stack([rng.lognormal(3, 1, 3000), rng.integers(0, 24, 3000).astype(float),
                              rng.integers(0, 3, 3000).astype(float)])
    values[:100, 0] = np.nan          # amount missing alone
    values[100:110, [0, 1]] = np.nan  # amount and hour missing together
    doc = _trained(values).document
    inputs = doc["feature_set"]["inputs"]
    assert [i["allow_missing"] for i in inputs] == [True, False, True, False]
    assert [i["impute"] for i in inputs] == [0.0, 0.0, 12.0, 0.0]
    assert doc["missing"]["max_missing_inputs"] == 2
    vectors = doc["parity"]["vectors"]
    assert any(v["inputs"][0] is None for v in vectors), "parity vectors must exercise missing inputs"
    for v in vectors:  # indicator consistent with its feature in every missing case
        if v["inputs"][0] is None:
            assert v["inputs"][1] == 1.0
    scorer = ReferenceScorer(doc)
    # Imputation: a missing amount scores exactly like amount = impute with the indicator set.
    assert scorer.score([None, 1.0, 5.0, 1.0]).raw == scorer.score([0.0, 1.0, 5.0, 1.0]).raw
    with pytest.raises(MissingPolicyError) as refused:
        scorer.score([1.0, 0.0, 5.0, None])  # channel never missing in training
    assert refused.value.reason == "missing_feature_not_tolerated"


def test_no_missing_in_training_tolerates_none():
    rng = np.random.default_rng(1)
    values = np.column_stack([rng.lognormal(3, 1, 2000), rng.integers(0, 24, 2000).astype(float),
                              rng.integers(0, 3, 2000).astype(float)])
    doc = _trained(values).document
    assert doc["missing"]["max_missing_inputs"] == 0
    assert not any(i["allow_missing"] for i in doc["feature_set"]["inputs"])
    with pytest.raises(MissingPolicyError) as refused:
        ReferenceScorer(doc).score([None, 1.0, 5.0, 1.0])
    assert refused.value.reason == "missing_feature_not_tolerated"
    assert all(None not in v["inputs"] for v in doc["parity"]["vectors"])


def test_too_many_missing_is_refused():
    rng = np.random.default_rng(2)
    values = np.column_stack([rng.lognormal(3, 1, 2000), rng.integers(0, 24, 2000).astype(float),
                              rng.integers(0, 3, 2000).astype(float)])
    values[:50, 0] = np.nan
    values[50:100, 1] = np.nan  # each alone, never together
    doc = _trained(values).document
    assert doc["missing"]["max_missing_inputs"] == 1
    with pytest.raises(MissingPolicyError) as refused:
        ReferenceScorer(doc).score([None, 1.0, None, 1.0])
    assert refused.value.reason == "too_many_missing_features"
