"""Reference scorer for tree_ensemble v1, mirroring the Go scorer.

The Go scorer (backend/decision-engine-service/internal/domain/anomaly/
scorer.go) is the authority. This module repeats its arithmetic in the same
order so the parity vectors the trainer embeds are what the engine computes:

- a missing input whose allow_missing is false refuses the vector
  (missing_feature_not_tolerated, first such input in order); more missing
  inputs than missing.max_missing_inputs refuses it (too_many_missing_features);
- missing inputs take their declared impute value before traversal;
- per tree, x[feature] <= threshold goes left; h = float(depth) + leaf_value;
  the tree sum is accumulated in tree order, mean = sum / n_trees;
- raw = 2^(-mean / average_path_length_normalizer);
- calibration: piecewise linear through [raw, score] points, clamped at both
  ends, the segment found by binary search (Go's sort.SearchFloat64s).

The only operation that is not reproduced bit for bit is the final power of
two (Go's math.Exp2 versus the C library's pow); they agree to within an ulp,
which the declared parity tolerance covers with orders of magnitude to spare.
"""
from __future__ import annotations

from bisect import bisect_left
from dataclasses import dataclass
import math

import numpy as np

NULL_REASON_MISSING_NOT_TOLERATED = "missing_feature_not_tolerated"
NULL_REASON_TOO_MANY_MISSING = "too_many_missing_features"


class MissingPolicyError(ValueError):
    def __init__(self, reason: str, detail: str):
        super().__init__(f"{reason}: {detail}")
        self.reason = reason


@dataclass(frozen=True)
class ScoreResult:
    raw: float
    score: float
    mean_path_length: float
    missing_inputs: int


class ReferenceScorer:
    """Scores vectors with an artifact document (the decoded JSON object)."""

    def __init__(self, artifact: dict):
        inputs = artifact["feature_set"]["inputs"]
        self.names = [i["name"] for i in inputs]
        self.impute = [float(i["impute"]) for i in inputs]
        self.allow_missing = [bool(i["allow_missing"]) for i in inputs]
        self.max_missing = int(artifact["missing"]["max_missing_inputs"])
        self.normalizer = float(artifact["isolation_forest"]["average_path_length_normalizer"])
        self.trees = [(t["feature"], t["threshold"], t["left"], t["right"], t["leaf_value"]) for t in artifact["trees"]]
        points = artifact["calibration"]["points"]
        self.calib_raw = [float(p[0]) for p in points]
        self.calib_score = [float(p[1]) for p in points]

    def score(self, values: list[float | None]) -> ScoreResult:
        if len(values) != len(self.names):
            raise ValueError(f"vector has {len(values)} values for {len(self.names)} inputs")
        x = [0.0] * len(values)
        n_missing = 0
        for i, v in enumerate(values):
            if v is None:
                if not self.allow_missing[i]:
                    raise MissingPolicyError(NULL_REASON_MISSING_NOT_TOLERATED, f"input {self.names[i]!r}")
                n_missing += 1
                x[i] = self.impute[i]
            else:
                x[i] = float(v)
        if n_missing > self.max_missing:
            raise MissingPolicyError(NULL_REASON_TOO_MANY_MISSING, f"{n_missing} inputs missing")
        total = 0.0
        for feature, threshold, left, right, leaf_value in self.trees:
            node, depth = 0, 0
            while feature[node] >= 0:
                node = left[node] if x[feature[node]] <= threshold[node] else right[node]
                depth += 1
            total += float(depth) + leaf_value[node]
        mean = total / float(len(self.trees))
        raw = math.pow(2.0, -mean / self.normalizer)
        return ScoreResult(raw=raw, score=self.calibrate(raw), mean_path_length=mean, missing_inputs=n_missing)

    def calibrate(self, raw: float) -> float:
        return calibrate(self.calib_raw, self.calib_score, raw)


def calibrate(calib_raw: list[float], calib_score: list[float], raw: float) -> float:
    n = len(calib_raw)
    if raw <= calib_raw[0]:
        return calib_score[0]
    if raw >= calib_raw[n - 1]:
        return calib_score[n - 1]
    i = bisect_left(calib_raw, raw)
    if calib_raw[i] == raw:
        return calib_score[i]
    x0, x1 = calib_raw[i - 1], calib_raw[i]
    y0, y1 = calib_score[i - 1], calib_score[i]
    return y0 + (y1 - y0) * (raw - x0) / (x1 - x0)


def path_lengths(trees, x: np.ndarray) -> np.ndarray:
    """Vectorised mean path length E[h(x)] for rows of x (already imputed).

    Each tree routes row-index sets node by node (one column gather and one
    comparison per node), so the work per tree is rows x depth. The per-row
    arithmetic is the scalar scorer's: h = float(depth) + leaf_value, then
    the running sum over trees in tree order, so every row's mean is
    bit-identical to ReferenceScorer. x is fastest in column-major order.
    trees: objects with feature/threshold/left/right/leaf_value lists.
    """
    n = x.shape[0]
    total = np.zeros(n, dtype=np.float64)
    count = 0
    every_row = np.arange(n)
    h = np.empty(n, dtype=np.float64)
    for tree in trees:
        feature, threshold, left, right, leaf_value = tree.feature, tree.threshold, tree.left, tree.right, tree.leaf_value
        stack = [(0, every_row, 0)]
        while stack:
            node, rows, depth = stack.pop()
            if feature[node] < 0:
                h[rows] = float(depth) + leaf_value[node]
                continue
            goes_left = x[rows, feature[node]] <= threshold[node]
            stack.append((left[node], rows[goes_left], depth + 1))
            stack.append((right[node], rows[~goes_left], depth + 1))
        total += h
        count += 1
    return total / float(count)


def raw_scores(trees, normalizer: float, x: np.ndarray) -> np.ndarray:
    """Vectorised raw scores (used for calibration, not for parity vectors)."""
    return np.power(2.0, -path_lengths(trees, x) / normalizer)
