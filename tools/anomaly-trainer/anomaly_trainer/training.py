"""From a claimed training request and its usable vectors to artifact bytes."""
from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timezone
import hashlib
import json
import platform
import time

import numpy as np

from . import SERVICE_NAME, __version__
from . import artifact as artifacts
from .features import FeatureSetVersion, expand
from .forest import ForestParameters, train
from .scoring import raw_scores

ALGORITHM_KEYS = {"family", "n_estimators", "max_samples", "max_features", "bootstrap", "random_seed",
                  "calibration_points", "parity_vectors"}
PARAMETER_KEYS = {"window_days", "min_rows", "max_rows", "algorithm", "lease_seconds"}
PARITY_POOL_ROWS = 10_000
SAMPLING_METHOD = "bottom_k_splitmix64_v1"


class ParameterError(ValueError):
    """The request's frozen parameters cannot be honoured."""


@dataclass(frozen=True)
class Algorithm:
    forest: ForestParameters
    random_seed: int | None
    calibration_points: int
    parity_vectors: int


@dataclass(frozen=True)
class Parameters:
    window_days: int | None
    min_rows: int
    max_rows: int
    lease_seconds: int | None
    algorithm: Algorithm
    document: dict


@dataclass(frozen=True)
class TrainingRequest:
    id: str
    feature_set_version_id: str
    window_start: str
    window_end: str
    parameters: Parameters
    approximate: bool
    first_model: bool
    attempts: int
    lease_token: str


def _int(value, name: str, lo: int, hi: int) -> int:
    if type(value) is not int or not lo <= value <= hi:
        raise ParameterError(f"{name} must be an integer from {lo} to {hi}")
    return value


def parse_parameters(document: dict) -> Parameters:
    """Validate parameters with the engine's ranges (anomaly.TrainingSettings.Validate).

    Unknown keys are refused rather than ignored: a hyper-parameter the
    trainer does not understand would silently change what was trained.
    """
    if not isinstance(document, dict):
        raise ParameterError("parameters must be an object")
    unknown = set(document) - PARAMETER_KEYS
    if unknown:
        raise ParameterError(f"unsupported parameters: {sorted(unknown)}")
    algorithm = document.get("algorithm")
    if not isinstance(algorithm, dict):
        raise ParameterError("parameters.algorithm must be an object")
    unknown = set(algorithm) - ALGORITHM_KEYS
    if unknown:
        raise ParameterError(f"unsupported algorithm parameters: {sorted(unknown)}")
    if algorithm.get("family") != "isolation_forest":
        raise ParameterError("algorithm.family must be isolation_forest")
    min_rows = _int(document.get("min_rows"), "min_rows", 16, 100_000_000)
    max_rows = _int(document.get("max_rows"), "max_rows", min_rows, 100_000_000)
    window_days = document.get("window_days")
    if window_days is not None:
        _int(window_days, "window_days", 1, 3650)
    lease = document.get("lease_seconds")
    if lease is not None:
        _int(lease, "lease_seconds", 60, 86_400)
    max_features = algorithm.get("max_features")
    if isinstance(max_features, bool) or not isinstance(max_features, (int, float)):
        raise ParameterError("algorithm.max_features must be a number in (0, 1]")
    forest = ForestParameters(
        n_estimators=_int(algorithm.get("n_estimators"), "algorithm.n_estimators", 1, 1000),
        max_samples=_int(algorithm.get("max_samples"), "algorithm.max_samples", 2, 4096),
        max_features=float(max_features),
        bootstrap=algorithm.get("bootstrap", False))
    try:
        forest.validate()
    except ValueError as error:
        raise ParameterError(f"algorithm: {error}") from None
    seed = algorithm.get("random_seed")
    if seed is not None and (type(seed) is not int or not -(1 << 63) <= seed < (1 << 63)):
        raise ParameterError("algorithm.random_seed must be a 64-bit integer or null")
    return Parameters(window_days=window_days, min_rows=min_rows, max_rows=max_rows, lease_seconds=lease,
                      algorithm=Algorithm(forest=forest, random_seed=seed,
                                          calibration_points=_int(algorithm.get("calibration_points"),
                                                                  "algorithm.calibration_points", 2, 1001),
                                          parity_vectors=_int(algorithm.get("parity_vectors"),
                                                              "algorithm.parity_vectors", 1, 1000)),
                      document=document)


def parse_request(document: dict) -> TrainingRequest:
    if not isinstance(document, dict):
        raise ParameterError("training_request must be an object")
    for key in ("id", "feature_set_version_id", "window_start", "window_end", "lease_token"):
        if not isinstance(document.get(key), str) or not document[key]:
            raise ParameterError(f"training_request.{key} is required")
    return TrainingRequest(id=document["id"], feature_set_version_id=document["feature_set_version_id"],
                           window_start=document["window_start"], window_end=document["window_end"],
                           parameters=parse_parameters(document.get("parameters")),
                           approximate=bool(document.get("approximate", False)),
                           first_model=bool(document.get("first_model", False)),
                           attempts=int(document.get("attempts") or 0), lease_token=document["lease_token"])


def base_seed(request: TrainingRequest) -> int:
    """The request's random_seed, or one derived from the request id.

    Deriving it from the id makes every attempt of the same request use the
    same seed, so a retry reproduces the sample and the trees.
    """
    if request.parameters.algorithm.random_seed is not None:
        return request.parameters.algorithm.random_seed
    digest = hashlib.sha256(f"{SERVICE_NAME}:seed:{request.id}".encode()).digest()
    return int.from_bytes(digest[:8], "big") >> 1  # non-negative int64


def stream_seed(seed: int, label: str) -> int:
    """Independent 64-bit seeds for sampling, training and parity selection."""
    digest = hashlib.sha256(f"{seed & ((1 << 64) - 1)}:{label}".encode()).digest()
    return int.from_bytes(digest[:8], "big")


@dataclass(frozen=True)
class TrainedArtifact:
    document: dict
    raw: bytes
    checksum: str
    rows_used: int
    train_seconds: float


def build_artifact(version: FeatureSetVersion, request: TrainingRequest, values: np.ndarray, backfilled: np.ndarray, *,
                   rows_available: int, rows_excluded: int, sampled: bool, seed: int, limits: artifacts.Limits,
                   should_stop=None, now=None) -> TrainedArtifact:
    """Train on the kept vectors (n, n_features; NaN = missing) and export."""
    started = time.monotonic()
    params = request.parameters
    x, missing = expand(version, values)
    n = x.shape[0]
    allow_missing = missing.any(axis=0).tolist()
    max_missing = int(missing.sum(axis=1).max()) if n else 0
    forest = train(x, params.algorithm.forest, stream_seed(seed, "train"),
                   max_nodes_per_tree=limits.max_nodes_per_tree, max_total_nodes=limits.max_total_nodes,
                   should_stop=should_stop)
    raws = raw_scores(forest.trees, forest.normalizer, x)
    calibration = artifacts.calibration_points(raws, params.algorithm.calibration_points)
    pool = min(n, PARITY_POOL_ROWS)
    pool_inputs = [[None if missing[i, j] else float(x[i, j]) for j in range(x.shape[1])] for i in range(pool)]
    indicator_of = {}
    for j, spec in enumerate(version.inputs):
        if spec.indicator:
            indicator_of[j - 1] = j  # an indicator directly follows its feature's input
    parity_rng = np.random.Generator(np.random.PCG64(stream_seed(seed, "parity")))
    vectors = artifacts.parity_inputs(pool_inputs, forest, [bool(a) and not version.inputs[j].indicator
                                                            for j, a in enumerate(allow_missing)],
                                      indicator_of, max_missing, params.algorithm.parity_vectors, parity_rng,
                                      (x.min(axis=0), x.max(axis=0)))
    approximate = request.approximate or bool(backfilled.any())
    trained_at = (now or datetime.now(timezone.utc)).astimezone(timezone.utc)
    algorithm = params.algorithm
    training = {
        "trained_at": trained_at.strftime("%Y-%m-%dT%H:%M:%S.%fZ"),
        "trainer": SERVICE_NAME,
        "trainer_version": __version__,
        "training_request_id": request.id,
        "window_start": request.window_start,
        "window_end": request.window_end,
        "rows_used": int(n),
        "rows_excluded": int(rows_excluded),
        "random_seed": int(seed),
        "approximate": approximate,
        "parameters": {
            "algorithm": {"family": "isolation_forest", "n_estimators": algorithm.forest.n_estimators,
                          "max_samples": algorithm.forest.max_samples, "max_features": algorithm.forest.max_features,
                          "bootstrap": algorithm.forest.bootstrap, "random_seed": algorithm.random_seed,
                          "calibration_points": algorithm.calibration_points, "parity_vectors": algorithm.parity_vectors},
            "effective": {"sample_size": forest.sample_size, "max_depth": forest.max_depth,
                          "features_per_tree": forest.features_per_tree, "nodes": forest.n_nodes,
                          "calibration_points": len(calibration), "max_missing_inputs": max_missing},
            "data": {"rows_available": int(rows_available), "rows_used": int(n), "rows_excluded": int(rows_excluded),
                     "rows_backfilled": int(backfilled.sum()), "sampled": bool(sampled),
                     "sampling": SAMPLING_METHOD, "min_rows": params.min_rows, "max_rows": params.max_rows,
                     "window_days": params.window_days, "first_model": request.first_model,
                     "request_approximate": request.approximate},
            "feature_set_version": version.version,
            "implementation": "anomaly_trainer.forest (numpy, float64)",
            "library_versions": {"python": platform.python_version(), "numpy": np.__version__},
        },
    }
    document = artifacts.build(version, forest, allow_missing=allow_missing, max_missing_inputs=max_missing,
                               calibration=calibration, parity_vectors=vectors, training=training,
                               explanation=artifacts.explanation_section(version.input_names, x, missing))
    raw = artifacts.serialize(document)
    # Validate what will be sent: the bytes parsed back, as the engine reads them.
    artifacts.validate(json.loads(raw), len(raw), limits)
    return TrainedArtifact(document=document, raw=raw, checksum=artifacts.checksum(raw), rows_used=int(n),
                           train_seconds=time.monotonic() - started)
