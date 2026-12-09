"""The artifact's optional "explanation" section: per-input training
distribution summaries (internal/domain/anomaly/explanation.go)."""
import copy
import json
from pathlib import Path

import numpy as np
import pytest

from anomaly_trainer import artifact as artifacts
from anomaly_trainer.features import expand, parse_version
from anomaly_trainer.training import build_artifact, parse_request

ENGINE = Path(__file__).resolve().parents[3] / "backend" / "decision-engine-service"
CLAIM = json.loads((ENGINE / "internal/httpapi/handlers/testdata/training_claim_response.json").read_text())


def version_doc():
    return {"id": "v1", "content_hash": "sha256:" + "ab" * 32, "object_type": "txn", "version": 1,
            "features": [{"name": "amount", "kind": "numeric", "null_policy": {"impute": 0, "missing_indicator": True}},
                         {"name": "channel", "kind": "categorical", "categories": ["a", "b"]}],
            "input_names": ["amount", "amount__missing", "channel"]}


def test_hand_example_quantiles_frequencies_missing_share_and_indicators():
    version = parse_version(version_doc())
    values = np.array([[1.0, 0.0], [2.0, 0.0], [np.nan, 1.0], [4.0, 0.0], [3.0, 2.0]])
    x, missing = expand(version, values)
    section = artifacts.explanation_section(version.input_names, x, missing)
    assert section["method"] == "marginal_distribution.v1"
    amount, indicator, channel = section["inputs"]
    assert [d["name"] for d in section["inputs"]] == ["amount", "amount__missing", "channel"]
    # amount: present 1, 2, 3, 4 (the NaN row is missing, not the impute 0).
    assert amount["rows"] == 4 and amount["missing_share"] == 0.2
    q = dict((p, v) for p, v in amount["quantiles"])
    assert [p for p, _ in amount["quantiles"]] == list(artifacts.QUANTILE_GRID)
    assert q[0.0] == 1.0 and q[1.0] == 4.0 and q[0.5] == 2.5 and q[0.25] == 1.75  # numpy linear interpolation
    for p, v in amount["quantiles"]:
        assert v == pytest.approx(float(np.quantile([1.0, 2.0, 3.0, 4.0], p)), abs=1e-12)
    assert amount["frequencies"] == [[1.0, 0.25], [2.0, 0.25], [3.0, 0.25], [4.0, 0.25]]
    # The indicator is never missing: summarised over all five rows.
    assert indicator["rows"] == 5 and indicator["missing_share"] == 0.0
    assert indicator["frequencies"] == [[0.0, 0.8], [1.0, 0.2]]
    assert channel["frequencies"] == [[0.0, 0.6], [1.0, 0.2], [2.0, 0.2]]
    artifacts.validate_explanation(section, version.input_names)


def test_no_frequencies_above_the_distinct_limit_and_empty_when_never_present():
    many = np.arange(artifacts.MAX_EXPLANATION_FREQUENCIES + 1, dtype=float)
    d = artifacts.input_distribution("x", many, np.ones(len(many), bool))
    assert "frequencies" not in d and d["quantiles"][0] == [0.0, 0.0] and d["quantiles"][-1] == [1.0, 64.0]
    exactly = np.arange(artifacts.MAX_EXPLANATION_FREQUENCIES, dtype=float)
    assert len(artifacts.input_distribution("x", exactly, np.ones(len(exactly), bool))["frequencies"]) == 64
    never = artifacts.input_distribution("x", np.zeros(3), np.zeros(3, bool))
    assert never == {"name": "x", "rows": 0, "missing_share": 1.0, "quantiles": []}


def test_quantiles_stay_finite_and_non_decreasing_at_the_float_range():
    column = np.array([-1e308, -1e308, 1e308, 1e308, 0.0])
    d = artifacts.input_distribution("x", column, np.ones(5, bool))
    values = [v for _, v in d["quantiles"]]
    assert all(np.isfinite(values)) and values == sorted(values)
    artifacts.validate_explanation({"method": artifacts.EXPLANATION_METHOD, "inputs": [d]}, ["x"])


def trained(seed=0):
    rng = np.random.default_rng(seed)
    n = 2000
    values = np.column_stack([rng.lognormal(3, 1, n), rng.integers(0, 24, n).astype(float),
                              rng.integers(0, 3, n).astype(float)])
    values[rng.random(n) < 0.03, 0] = np.nan
    return build_artifact(parse_version(CLAIM["feature_set_version"]), parse_request(CLAIM["training_request"]), values,
                          np.zeros(n, bool), rows_available=n, rows_excluded=0, sampled=False, seed=5,
                          limits=artifacts.Limits())


def test_trained_artifact_carries_a_valid_deterministic_section():
    a, b = trained(1), trained(1)
    doc = json.loads(a.raw)
    section = doc["explanation"]
    names = [spec["name"] for spec in doc["feature_set"]["inputs"]]
    assert [d["name"] for d in section["inputs"]] == names
    artifacts.validate(doc, len(a.raw))
    assert section == json.loads(b.raw)["explanation"]
    amount = section["inputs"][0]
    assert 0 < amount["missing_share"] < 0.1 and "frequencies" not in amount  # continuous
    hour = section["inputs"][2]
    assert len(hour["frequencies"]) == 24 and abs(sum(s for _, s in hour["frequencies"]) - 1) < 1e-9


def broken(mutate):
    doc = json.loads(trained(2).raw)
    mutate(doc["explanation"])
    return doc


CASES = {
    "method": lambda s: s.update(method="other"),
    "count": lambda s: s["inputs"].pop(),
    "order": lambda s: s["inputs"].reverse(),
    "rows_negative": lambda s: s["inputs"][0].update(rows=-1),
    "missing_share_range": lambda s: s["inputs"][0].update(missing_share=1.5),
    "too_few_quantiles": lambda s: s["inputs"][0].update(quantiles=[[0.0, 1.0]]),
    "too_many_quantiles": lambda s: s["inputs"][0].update(quantiles=[[i / 101, float(i)] for i in range(101)] + [[1.0, 200.0]]),
    "start_not_zero": lambda s: s["inputs"][0]["quantiles"].__setitem__(0, [0.0005, s["inputs"][0]["quantiles"][0][1]]),
    "end_not_one": lambda s: s["inputs"][0]["quantiles"].pop(),
    "p_not_increasing": lambda s: s["inputs"][0]["quantiles"].__setitem__(2, [0.001, s["inputs"][0]["quantiles"][2][1]]),
    "values_decreasing": lambda s: s["inputs"][0]["quantiles"].__setitem__(-1, [1.0, -1e9]),
    "non_finite": lambda s: s["inputs"][0]["quantiles"].__setitem__(-1, [1.0, float("inf")]),
    "rows_zero_with_quantiles": lambda s: s["inputs"][0].update(rows=0),
    "too_many_frequencies": lambda s: s["inputs"][2].update(frequencies=[[float(i), 1 / 65] for i in range(65)]),
    "frequency_order": lambda s: s["inputs"][2]["frequencies"].reverse(),
    "frequency_share_zero": lambda s: s["inputs"][2]["frequencies"][0].__setitem__(1, 0.0),
    "frequency_sum": lambda s: s["inputs"][2]["frequencies"][0].__setitem__(1, s["inputs"][2]["frequencies"][0][1] + 0.01),
}


@pytest.mark.parametrize("case", sorted(CASES))
def test_validate_refuses_a_malformed_section(case):
    doc = broken(CASES[case])
    with pytest.raises(artifacts.ArtifactError):
        artifacts.validate(doc, 1000)


def test_artifact_without_the_section_still_validates():
    doc = json.loads(trained(3).raw)
    del doc["explanation"]
    artifacts.validate(doc, 1000)


def test_worst_case_section_size_is_bounded():
    # 128 inputs, each with 17 quantiles and 64 frequencies of long floats.
    rng = np.random.default_rng(0)
    names = [f"f{i:03d}" for i in range(128)]
    x = np.empty((64 * 4, 128))
    for j in range(128):
        x[:, j] = np.repeat(rng.random(64) * 1e6 + 1 / 3, 4)
    raw = artifacts.serialize(artifacts.explanation_section(names, x, np.zeros_like(x, dtype=bool)))
    assert len(raw) < 400_000, len(raw)  # about 304 KB: under 2.5% of the 16 MiB limit
    print(f"\nworst-case explanation section: {len(raw)} bytes")
