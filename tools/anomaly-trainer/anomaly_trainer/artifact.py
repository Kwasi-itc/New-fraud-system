"""tree_ensemble v1 artifact: calibration, parity vectors, limits, export.

Schema: backend/decision-engine-service/internal/domain/anomaly/schema/
tree_ensemble_v1.schema.json. validate() repeats the engine's structural
checks (internal/domain/anomaly/artifact.go, Validate) so a malformed or
oversized artifact fails here, with a precise reason, before submission.
"""
from __future__ import annotations

from dataclasses import dataclass
import hashlib
import json
import math

import numpy as np

from .features import FeatureSetVersion
from .forest import Forest, average_path_length
from .scoring import ReferenceScorer

FORMAT = "tree_ensemble"
FORMAT_VERSION = 1
FAMILY = "isolation_forest"
OBJECTIVE = "isolation_path_length"
CALIBRATION_METHOD = "piecewise_linear"

# Declared parity tolerances. The engine allows at most 1e-6 (raw) and 0.01
# (score). Python and Go compute every operation identically except the
# final power of two (Go math.Exp2 vs C pow, within an ulp); the calibration
# keeps consecutive raw points at least CALIBRATION_MIN_GAP apart, which
# bounds the score slope, so these tolerances leave a wide margin while still
# catching any traversal or calibration difference.
PARITY_RAW_TOLERANCE = 1e-10
PARITY_SCORE_TOLERANCE = 1e-4
CALIBRATION_MIN_GAP = 1e-9

# Optional "explanation" section: per-input training distribution summaries
# the engine uses to phrase per-decision explanations
# (internal/domain/anomaly/explanation.go). The engine accepts any grid within
# its rules; this is the grid the trainer (and Go's anomalytest.Distributions)
# writes.
EXPLANATION_METHOD = "marginal_distribution.v1"
QUANTILE_GRID = (0.0, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.975, 0.99, 0.995, 0.999, 1.0)
MAX_EXPLANATION_QUANTILES = 101
MAX_EXPLANATION_FREQUENCIES = 64
FREQUENCY_SUM_TOLERANCE = 1e-6


@dataclass(frozen=True)
class Limits:
    """The engine's load-time limits (anomaly.DefaultLimits)."""
    max_bytes: int = 16 << 20
    max_trees: int = 1000
    max_depth: int = 32
    max_inputs: int = 128
    max_nodes_per_tree: int = 8191
    max_total_nodes: int = 1_000_000
    max_parity_vectors: int = 1000
    max_calibration: int = 1001
    max_raw_tolerance: float = 1e-6
    max_score_tolerance: float = 0.01


class ArtifactError(ValueError):
    """The artifact would be refused by the engine."""

    def __init__(self, message: str, reason: str = "artifact_invalid"):
        super().__init__(message)
        self.reason = reason


def calibration_points(raws: np.ndarray, n_points: int) -> list[list[float]]:
    """Piecewise-linear map raw -> 0..100: score = percentile rank of raw among
    the training rows (the reference trainer's convention in the schema).

    n_points quantiles q = k/(n_points-1) give points (raw at rank
    round(q*(n-1)), 100*q). Points whose raw is within CALIBRATION_MIN_GAP of
    the previous point are merged into it (keeping the higher score), so raw
    is strictly increasing and the slope is bounded. Raws below the first
    point score 0, above the last 100 (the scorer clamps).
    """
    if n_points < 2:
        raise ValueError("calibration needs at least 2 points")
    ordered = np.sort(np.asarray(raws, dtype=np.float64))
    n = len(ordered)
    if n == 0:
        raise ValueError("calibration needs scored rows")
    points: list[list[float]] = []
    for step in range(n_points):
        q = step / (n_points - 1)
        raw = float(ordered[int(math.floor(q * (n - 1) + 0.5))])
        score = 100.0 * q
        if points and raw <= points[-1][0] + CALIBRATION_MIN_GAP:
            points[-1][1] = score
            continue
        points.append([raw, score])
    if len(points) == 1:
        # Every training row has (nearly) the same raw score: anything below
        # it ranks 0, it and anything above rank 100.
        raw = points[0][0]
        below = max(0.0, raw - CALIBRATION_MIN_GAP * 2)
        if below >= raw:
            points = [[raw, 0.0], [min(1.0, raw + CALIBRATION_MIN_GAP * 2), 100.0]]
        else:
            points = [[below, 0.0], [raw, 100.0]]
    return points


def _interpolate(lo: float, hi: float, frac: float) -> float:
    """lo + (hi - lo) * frac, falling back to the weighted form when the span
    overflows (values of opposite sign near the float range)."""
    if frac == 0.0:
        return lo
    v = lo + (hi - lo) * frac
    if not math.isfinite(v):
        v = lo * (1.0 - frac) + hi * frac
    return v


def input_distribution(name: str, column: np.ndarray, present: np.ndarray) -> dict:
    """Summary of one input over the training rows: quantiles on QUANTILE_GRID
    (linear interpolation between order statistics, numpy's default method,
    made non-decreasing) over the present values, and exact value frequencies
    when there are at most MAX_EXPLANATION_FREQUENCIES distinct present
    values (shares = count / present rows, values ascending)."""
    n_all = int(column.shape[0])
    values = np.sort(np.asarray(column, dtype=np.float64)[present])
    n = int(values.shape[0])
    entry: dict = {"name": name, "rows": n, "missing_share": float(n_all - n) / n_all if n_all else 0.0,
                   "quantiles": []}
    if n == 0:
        return entry
    last = -math.inf
    for p in QUANTILE_GRID:
        pos = p * (n - 1)
        lo = int(math.floor(pos))
        hi = min(lo + 1, n - 1)
        v = _interpolate(float(values[lo]), float(values[hi]), pos - lo)
        if v < last:
            v = last
        last = v
        entry["quantiles"].append([p, v])
    # values is sorted: distinct values start where it changes.
    starts = np.flatnonzero(np.concatenate(([True], values[1:] != values[:-1])))
    if len(starts) <= MAX_EXPLANATION_FREQUENCIES:
        counts = np.diff(np.append(starts, n))
        entry["frequencies"] = [[float(values[i]), int(c) / n] for i, c in zip(starts, counts)]
    return entry


def explanation_section(names: list[str], x: np.ndarray, missing: np.ndarray) -> dict:
    """The artifact's "explanation" section for model inputs x (n, n_inputs)
    with the missing mask from features.expand (indicator inputs are never
    missing, so they are summarised over every row)."""
    return {"method": EXPLANATION_METHOD,
            "inputs": [input_distribution(name, x[:, j], ~missing[:, j]) for j, name in enumerate(names)]}


def parity_inputs(x_raw_inputs: list[list[float | None]], forest: Forest, inputs_allow_missing: list[bool],
                  indicator_of: dict[int, int], max_missing: int, count: int, rng: np.random.Generator,
                  value_range: tuple[np.ndarray, np.ndarray]) -> list[list[float | None]]:
    """Choose count parity input vectors, in a fixed order of kinds:

    training rows (as logged, with their missing inputs), the same rows with
    one split input set exactly to a split threshold and just above it,
    missing inputs (up to max_missing, only inputs allowed to be missing, the
    indicator set accordingly), values far outside the training range, and
    signed zero. All values are finite (the format forbids NaN/Inf).
    """
    n_inputs = len(inputs_allow_missing)
    lo, hi = value_range
    allowed_missing = [j for j in range(n_inputs) if inputs_allow_missing[j]]
    out: list[list[float | None]] = []
    kinds = ["row", "threshold", "above_threshold", "missing", "extreme", "row", "negative_zero", "row"]
    k = 0
    while len(out) < count:
        kind = kinds[k % len(kinds)]
        k += 1
        base = list(x_raw_inputs[int(rng.integers(len(x_raw_inputs)))])
        if kind == "row":
            out.append(base)
            continue
        if kind in ("threshold", "above_threshold"):
            tree = forest.trees[int(rng.integers(len(forest.trees)))]
            internal = [i for i, f in enumerate(tree.feature) if f >= 0]
            if not internal:
                out.append(base)
                continue
            node = internal[int(rng.integers(len(internal)))]
            f, thr = tree.feature[node], tree.threshold[node]
            if base[f] is not None:  # keep a missing input missing
                base[f] = thr if kind == "threshold" else math.nextafter(thr, math.inf)
            out.append(base)
            continue
        if kind == "missing":
            room = max_missing - sum(1 for value in base if value is None)
            candidates = [j for j in allowed_missing if base[j] is not None]
            if candidates and room > 0:
                chosen = rng.permutation(candidates)[:room]
                for j in chosen:
                    base[int(j)] = None
                    if int(j) in indicator_of:
                        base[indicator_of[int(j)]] = 1.0
            out.append(base)
            continue
        if kind == "extreme":
            j = int(rng.integers(n_inputs))
            if base[j] is not None:
                span = max(1.0, float(hi[j] - lo[j]))
                base[j] = float(hi[j]) + 1000.0 * span if rng.random() < 0.5 else float(lo[j]) - 1000.0 * span
                if not math.isfinite(base[j]):
                    base[j] = float(hi[j])
            out.append(base)
            continue
        if kind == "negative_zero":
            j = int(rng.integers(n_inputs))
            if base[j] is not None:
                base[j] = -0.0
            out.append(base)
    return out


def build(version: FeatureSetVersion, forest: Forest, *, allow_missing: list[bool], max_missing_inputs: int,
          calibration: list[list[float]], parity_vectors: list[list[float | None]], training: dict,
          explanation: dict | None = None) -> dict:
    """Assemble the artifact document; parity outputs come from the reference scorer."""
    document = {
        "format": FORMAT,
        "format_version": FORMAT_VERSION,
        "model": {"family": FAMILY, "objective": OBJECTIVE},
        "feature_set": {
            "version_id": version.id,
            "hash": version.content_hash,
            "inputs": [{"name": spec.name, "impute": spec.impute, "allow_missing": bool(allow_missing[j]) and not spec.indicator}
                       for j, spec in enumerate(version.inputs)],
        },
        "isolation_forest": {"sample_size": forest.sample_size,
                             "average_path_length_normalizer": average_path_length(forest.sample_size)},
        "trees": [t.as_artifact() for t in forest.trees],
        "missing": {"max_missing_inputs": int(max_missing_inputs)},
        "calibration": {"method": CALIBRATION_METHOD, "points": calibration},
        "parity": {"tolerance": {"raw": PARITY_RAW_TOLERANCE, "score": PARITY_SCORE_TOLERANCE}, "vectors": []},
        "training": training,
    }
    scorer = ReferenceScorer(document)
    vectors = []
    for inputs in parity_vectors:
        result = scorer.score(inputs)
        vectors.append({"inputs": inputs, "raw": result.raw, "score": result.score})
    document["parity"]["vectors"] = vectors
    if explanation is not None:
        document["explanation"] = explanation
    return document


def serialize(document: dict) -> bytes:
    """Compact, deterministic JSON (shortest round-trip float repr, no NaN)."""
    return json.dumps(document, separators=(",", ":"), allow_nan=False, ensure_ascii=True).encode("ascii")


def checksum(raw: bytes) -> str:
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def _finite(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)


def validate(document: dict, raw_size: int, limits: Limits = Limits()) -> None:
    """The engine's structural checks, plus re-scoring the parity vectors."""
    def fail(message: str, reason: str = "artifact_invalid"):
        raise ArtifactError(message, reason)

    if raw_size > limits.max_bytes:
        fail(f"artifact is {raw_size} bytes; the engine accepts at most {limits.max_bytes}", "artifact_limits_exceeded")
    inputs = document["feature_set"]["inputs"]
    n_inputs = len(inputs)
    if not 1 <= n_inputs <= limits.max_inputs:
        fail(f"artifact must declare 1 to {limits.max_inputs} inputs", "artifact_limits_exceeded")
    for i, spec in enumerate(inputs):
        if not spec["name"] or not _finite(spec["impute"]):
            fail(f"input {i} needs a name and a finite impute value")
    if not 0 <= document["missing"]["max_missing_inputs"] <= n_inputs:
        fail("missing.max_missing_inputs must be between 0 and the number of inputs")
    psi = document["isolation_forest"]["sample_size"]
    if psi < 2:
        fail("isolation_forest.sample_size must be at least 2")
    want = average_path_length(psi)
    if abs(document["isolation_forest"]["average_path_length_normalizer"] - want) > 1e-9 * max(1.0, want):
        fail("normalizer must be c(sample_size)")
    trees = document["trees"]
    if not 1 <= len(trees) <= limits.max_trees:
        fail(f"artifact must contain 1 to {limits.max_trees} trees", "artifact_limits_exceeded")
    total = 0
    for t, tree in enumerate(trees):
        n = len(tree["feature"])
        if not 1 <= n <= limits.max_nodes_per_tree:
            fail(f"tree {t} must have 1 to {limits.max_nodes_per_tree} nodes", "artifact_limits_exceeded")
        if any(len(tree[k]) != n for k in ("threshold", "left", "right", "leaf_value", "samples")):
            fail(f"tree {t}: parallel arrays differ in length")
        reached = [False] * n
        stack = [(0, 0)]
        visited = 0
        while stack:
            node, depth = stack.pop()
            if reached[node]:
                fail(f"tree {t}: node {node} is reachable twice")
            reached[node] = True
            visited += 1
            if depth > limits.max_depth:
                fail(f"tree {t} is deeper than {limits.max_depth}", "artifact_limits_exceeded")
            f = tree["feature"][node]
            if f == -1:
                if tree["left"][node] != -1 or tree["right"][node] != -1:
                    fail(f"tree {t}: leaf {node} must have no children")
                samples = tree["samples"][node]
                if not 1 <= samples <= psi:
                    fail(f"tree {t}: leaf {node} samples out of range")
                c = average_path_length(samples)
                if abs(tree["leaf_value"][node] - c) > 1e-9 * max(1.0, c):
                    fail(f"tree {t}: leaf {node} leaf_value must be c(samples)")
                continue
            if not 0 <= f < n_inputs:
                fail(f"tree {t}: node {node} splits on an unknown input")
            if not _finite(tree["threshold"][node]):
                fail(f"tree {t}: node {node} has a non-finite threshold")
            left, right = tree["left"][node], tree["right"][node]
            if not (0 < left < n and 0 < right < n and left != right):
                fail(f"tree {t}: node {node} has invalid children")
            stack.append((left, depth + 1))
            stack.append((right, depth + 1))
        if visited != n:
            fail(f"tree {t}: {n - visited} nodes are unreachable")
        total += n
        if total > limits.max_total_nodes:
            fail(f"artifact has more than {limits.max_total_nodes} nodes", "artifact_limits_exceeded")
    points = document["calibration"]["points"]
    if not 2 <= len(points) <= limits.max_calibration:
        fail(f"calibration needs 2 to {limits.max_calibration} points")
    for i, (raw, score) in enumerate(points):
        if not (_finite(raw) and _finite(score) and 0 <= raw <= 1 and 0 <= score <= 100):
            fail(f"calibration point {i} out of range")
        if i and (raw <= points[i - 1][0] or score < points[i - 1][1]):
            fail("calibration raw must increase strictly and score must not decrease")
    tolerance = document["parity"]["tolerance"]
    if not (0 <= tolerance["raw"] <= limits.max_raw_tolerance and 0 <= tolerance["score"] <= limits.max_score_tolerance):
        fail("parity tolerance too loose")
    vectors = document["parity"]["vectors"]
    if not 1 <= len(vectors) <= limits.max_parity_vectors:
        fail(f"artifact must carry 1 to {limits.max_parity_vectors} parity vectors")
    scorer = ReferenceScorer(document)
    for i, v in enumerate(vectors):
        if len(v["inputs"]) != n_inputs or any(x is not None and not _finite(x) for x in v["inputs"]):
            fail(f"parity vector {i} is malformed")
        result = scorer.score(v["inputs"])  # raises MissingPolicyError for a vector the engine would refuse
        if abs(result.raw - v["raw"]) > tolerance["raw"] or abs(result.score - v["score"]) > tolerance["score"]:
            fail(f"parity vector {i} does not reproduce")
    if "explanation" in document:
        validate_explanation(document["explanation"], [spec["name"] for spec in inputs])


def validate_explanation(section, names: list[str]) -> None:
    """The engine's checks of the optional explanation section
    (ArtifactExplanation.validate in internal/domain/anomaly/explanation.go)."""
    def fail(message: str):
        raise ArtifactError(message)

    if not isinstance(section, dict) or section.get("method") != EXPLANATION_METHOD:
        fail(f"explanation.method must be {EXPLANATION_METHOD!r}")
    entries = section.get("inputs")
    if not isinstance(entries, list) or len(entries) != len(names):
        fail("explanation must describe every input in order")
    for i, d in enumerate(entries):
        if not isinstance(d, dict) or d.get("name") != names[i]:
            fail(f"explanation input {i} does not name artifact input {names[i]!r}")
        name, rows, share = names[i], d.get("rows"), d.get("missing_share")
        if type(rows) is not int or rows < 0 or not _finite(share) or not 0 <= share <= 1:
            fail(f"explanation input {name!r} needs rows >= 0 and missing_share in [0,1]")
        quantiles, frequencies = d.get("quantiles"), d.get("frequencies")
        if not isinstance(quantiles, list) or (frequencies is not None and not isinstance(frequencies, list)):
            fail(f"explanation input {name!r} quantiles and frequencies must be lists")
        frequencies = frequencies or []
        if rows == 0:
            if quantiles or frequencies:
                fail(f"explanation input {name!r} has no present rows and must carry no quantiles or frequencies")
            continue
        if not 2 <= len(quantiles) <= MAX_EXPLANATION_QUANTILES:
            fail(f"explanation input {name!r} needs 2 to {MAX_EXPLANATION_QUANTILES} quantile points")
        for j, point in enumerate(quantiles):
            if not (isinstance(point, list) and len(point) == 2 and _finite(point[0]) and _finite(point[1])):
                fail(f"explanation input {name!r} has a non-finite quantile point")
            if j and (point[0] <= quantiles[j - 1][0] or point[1] < quantiles[j - 1][1]):
                fail(f"explanation input {name!r} quantiles must have strictly increasing p and non-decreasing values")
        if quantiles[0][0] != 0 or quantiles[-1][0] != 1:
            fail(f"explanation input {name!r} quantiles must start at p=0 and end at p=1")
        if len(frequencies) > MAX_EXPLANATION_FREQUENCIES:
            fail(f"explanation input {name!r} lists more than {MAX_EXPLANATION_FREQUENCIES} frequencies")
        total = 0.0
        for j, item in enumerate(frequencies):
            if not (isinstance(item, list) and len(item) == 2 and _finite(item[0]) and _finite(item[1])
                    and 0 < item[1] <= 1):
                fail(f"explanation input {name!r} frequencies need finite values and shares in (0,1]")
            if j and item[0] <= frequencies[j - 1][0]:
                fail(f"explanation input {name!r} frequency values must be strictly increasing")
            total += item[1]
        if frequencies and abs(total - 1) > FREQUENCY_SUM_TOLERANCE:
            fail(f"explanation input {name!r} frequency shares must sum to 1")
