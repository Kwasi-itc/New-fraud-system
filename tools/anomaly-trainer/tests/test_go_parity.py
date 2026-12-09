"""Cross-language parity: Python-trained artifacts scored by the Go scorer.

Uses the Go test hook TestExternalArtifactScores
(backend/decision-engine-service/internal/domain/anomaly/external_artifact_test.go):
the engine's own LoadArtifact (validation, compile, the artifact's parity
vectors) followed by Model.Score on extra vectors. Requires the go toolchain.
"""
import json
import math
import os
from pathlib import Path
import shutil
import subprocess

import numpy as np
import pytest

from anomaly_trainer import artifact as artifacts
from anomaly_trainer.features import parse_version
from anomaly_trainer.scoring import MissingPolicyError, ReferenceScorer
from anomaly_trainer.training import build_artifact, parse_request

ENGINE = Path(__file__).resolve().parents[3] / "backend" / "decision-engine-service"
CLAIM = json.loads((ENGINE / "internal/httpapi/handlers/testdata/training_claim_response.json").read_text())

pytestmark = pytest.mark.skipif(shutil.which("go") is None, reason="go toolchain not available")


def go_scores(tmp_path: Path, raw: bytes, vectors: list) -> list | str:
    artifact, inputs, out = tmp_path / "artifact.json", tmp_path / "vectors.json", tmp_path / "scores.json"
    artifact.write_bytes(raw)
    inputs.write_text(json.dumps(vectors))
    env = dict(os.environ, ANOMALY_EXTERNAL_ARTIFACT=str(artifact), ANOMALY_EXTERNAL_VECTORS=str(inputs),
               ANOMALY_EXTERNAL_SCORES=str(out))
    run = subprocess.run(["go", "test", "-count=1", "-run", "^TestExternalArtifactScores$", "./internal/domain/anomaly/"],
                         cwd=ENGINE, env=env, capture_output=True, text=True, timeout=600)
    if run.returncode != 0:
        return run.stdout + run.stderr
    return json.loads(out.read_text())


def dataset(kind: str, n: int, rng) -> np.ndarray:
    if kind == "payments":
        values = np.column_stack([rng.lognormal(4, 1.2, n), rng.integers(0, 24, n).astype(float),
                                  rng.integers(0, 3, n).astype(float)])
        values[rng.random(n) < 0.05, 0] = np.nan
        values[rng.random(n) < 0.02, 1] = np.nan
        values[: n // 50, 0] *= 1000  # a heavy tail
        return values
    if kind == "extreme":
        values = np.column_stack([rng.choice([-1e300, -1.0, 0.0, 1e-300, 1.0, 1e300], n),
                                  rng.normal(0, 1e-9, n), rng.integers(0, 2, n).astype(float)])
        return values
    raise ValueError(kind)


CASES = [
    ("payments", {}),
    ("payments", {"max_features": 0.5, "bootstrap": True, "n_estimators": 120, "max_samples": 512}),
    ("extreme", {"n_estimators": 60, "max_samples": 128}),
]


@pytest.mark.parametrize("kind,algorithm", CASES)
def test_go_scorer_reproduces_python(tmp_path, kind, algorithm):
    rng = np.random.default_rng(len(kind) * 7 + len(algorithm))
    values = dataset(kind, 5000, rng)
    request_doc = json.loads(json.dumps(CLAIM["training_request"]))
    request_doc["parameters"]["algorithm"].update(algorithm, parity_vectors=200)
    version = parse_version(CLAIM["feature_set_version"])
    trained = build_artifact(version, parse_request(request_doc), values, np.zeros(len(values), bool),
                             rows_available=len(values), rows_excluded=0, sampled=False, seed=1234,
                             limits=artifacts.Limits())
    document = json.loads(trained.raw)
    scorer = ReferenceScorer(document)
    # Extra vectors beyond the embedded parity set: random training rows,
    # every split threshold of the first tree, out-of-range values, missing.
    extra: list = [v["inputs"] for v in document["parity"]["vectors"]]
    for i in rng.integers(0, len(values), 500):
        row = values[i]
        extra.append([None if not math.isfinite(row[0]) else float(row[0]), 1.0 if not math.isfinite(row[0]) else 0.0,
                      None if not math.isfinite(row[1]) else float(row[1]), float(row[2])])
    tree = document["trees"][0]
    for f, thr in zip(tree["feature"], tree["threshold"]):
        if f >= 0:
            base = list(extra[0])
            base[f] = thr
            extra.append(base)
    extra.append([1e308, 0.0, -1e308, 99.0])
    extra.append([1.0, 0.0, 3.0, None])  # channel was never missing: both sides refuse
    extra.append([None, 1.0, None, None])
    expected = []
    for v in extra:
        try:
            expected.append(scorer.score(v))
        except MissingPolicyError as error:
            expected.append(error.reason)
    got = go_scores(tmp_path, trained.raw, extra)
    assert not isinstance(got, str), got
    raw_diff = score_diff = 0.0
    compared = refused = 0
    for want, have in zip(expected, got):
        if isinstance(want, str):
            assert want in have.get("error", ""), (want, have)
            refused += 1
            continue
        assert "error" not in have, have
        assert have["mean_path_length"] == want.mean_path_length  # bit-identical traversal and sum
        raw_diff = max(raw_diff, abs(have["raw"] - want.raw))
        score_diff = max(score_diff, abs(have["score"] - want.score))
        compared += 1
    assert refused >= 2
    print(f"\n{kind} {algorithm}: {compared} vectors compared ({refused} refused identically), "
          f"max |raw diff| {raw_diff:.3g}, max |score diff| {score_diff:.3g}")
    assert raw_diff <= artifacts.PARITY_RAW_TOLERANCE and score_diff <= artifacts.PARITY_SCORE_TOLERANCE
    assert raw_diff <= 1e-15  # in practice within an ulp


def test_go_refuses_a_tampered_python_artifact(tmp_path):
    rng = np.random.default_rng(5)
    values = dataset("payments", 3000, rng)
    version = parse_version(CLAIM["feature_set_version"])
    trained = build_artifact(version, parse_request(CLAIM["training_request"]), values, np.zeros(len(values), bool),
                             rows_available=len(values), rows_excluded=0, sampled=False, seed=7,
                             limits=artifacts.Limits())
    document = json.loads(trained.raw)
    for tree in document["trees"]:  # move every root split: outputs change, parity must fail
        if tree["feature"][0] >= 0:
            tree["threshold"][0] = -1e300
    got = go_scores(tmp_path, artifacts.serialize(document), [])
    assert isinstance(got, str) and "engine refuses the artifact" in got and "parity vector" in got
