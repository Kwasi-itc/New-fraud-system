"""Isolation Forest training (Liu, Ting and Zhou 2008), self-contained in numpy.

Why not scikit-learn: its trees are fitted on float32 copies of the data
(thresholds and splits are float32 decisions), its tree internals
(``tree_``, ``estimators_features_``) are private API that changes between
releases, and it adds scipy/joblib to the image. This implementation grows
the trees in float64 with the same algorithm and hyper-parameter meanings as
scikit-learn's IsolationForest, and writes them directly as tree_ensemble v1
arrays, so the exported model is exactly the model that was trained.

Algorithm per tree, matching scikit-learn's ExtraTreeRegressor as used by
IsolationForest:

- subsample psi = min(max_samples, n) rows, without replacement unless
  bootstrap (then with replacement);
- the tree may split on max(1, int(max_features * n_inputs)) inputs, drawn
  without replacement per tree (all inputs when max_features = 1);
- a node becomes a leaf when it holds one sample, reaches the height limit
  ceil(log2(psi)), or every allowed input is constant on its samples;
- otherwise an allowed input with spread is chosen uniformly at random
  (inputs are tried in random order, constant ones skipped) and the
  threshold is uniform in [min, max) of that input on the node's samples;
  x <= threshold goes left;
- a leaf records its sample count n and leaf_value = c(n).

Determinism: every random draw comes from one numpy PCG64 generator seeded
from the request's seed, so the same rows, parameters, seed and numpy
version produce the same trees bit for bit.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import math

import numpy as np

EULER_GAMMA = 0.5772156649015329


def average_path_length(n: int) -> float:
    """c(n), exactly as the Go scorer's AveragePathLength."""
    if n <= 1:
        return 0.0
    if n == 2:
        return 1.0
    nf = float(n)
    return 2.0 * (math.log(nf - 1.0) + EULER_GAMMA) - 2.0 * (nf - 1.0) / nf


@dataclass(frozen=True)
class ForestParameters:
    n_estimators: int
    max_samples: int
    max_features: float
    bootstrap: bool

    def validate(self, max_trees: int = 1000) -> None:
        if type(self.n_estimators) is not int or not 1 <= self.n_estimators <= max_trees:
            raise ValueError(f"n_estimators must be 1 to {max_trees}")
        if type(self.max_samples) is not int or not 2 <= self.max_samples <= 4096:
            raise ValueError("max_samples must be 2 to 4096")
        if not (isinstance(self.max_features, (int, float)) and not isinstance(self.max_features, bool)
                and 0 < float(self.max_features) <= 1):
            raise ValueError("max_features must be in (0, 1]")
        if not isinstance(self.bootstrap, bool):
            raise ValueError("bootstrap must be a boolean")


@dataclass
class Tree:
    feature: list[int] = field(default_factory=list)
    threshold: list[float] = field(default_factory=list)
    left: list[int] = field(default_factory=list)
    right: list[int] = field(default_factory=list)
    leaf_value: list[float] = field(default_factory=list)
    samples: list[int] = field(default_factory=list)

    @property
    def n_nodes(self) -> int:
        return len(self.feature)

    def depth(self) -> int:
        deepest, stack = 0, [(0, 0)]
        while stack:
            node, d = stack.pop()
            deepest = max(deepest, d)
            if self.feature[node] >= 0:
                stack.append((self.left[node], d + 1))
                stack.append((self.right[node], d + 1))
        return deepest

    def as_artifact(self) -> dict:
        return {"feature": self.feature, "threshold": self.threshold, "left": self.left, "right": self.right,
                "leaf_value": self.leaf_value, "samples": self.samples}


@dataclass(frozen=True)
class Forest:
    trees: list[Tree]
    sample_size: int
    max_depth: int
    features_per_tree: int

    @property
    def normalizer(self) -> float:
        return average_path_length(self.sample_size)

    @property
    def n_nodes(self) -> int:
        return sum(t.n_nodes for t in self.trees)


class NodeLimitExceeded(ValueError):
    """Growing the forest would exceed the artifact's node limits."""


def _threshold(rng: np.random.Generator, lo: float, hi: float) -> float:
    u = float(rng.random())
    span = hi - lo
    if math.isfinite(span):
        thr = lo + u * span
    else:  # lo and hi of opposite sign near the float range: avoid overflow
        thr = lo * (1.0 - u) + hi * u
    # scikit-learn: a threshold that rounds up to the maximum becomes the
    # minimum, so both children are non-empty.
    if not (lo <= thr < hi):
        thr = lo
    return thr


def _grow(x: np.ndarray, rows: np.ndarray, allowed: np.ndarray, max_depth: int, rng: np.random.Generator,
          max_nodes: int) -> Tree:
    tree = Tree()

    def new_node(count: int) -> int:
        if tree.n_nodes >= max_nodes:
            raise NodeLimitExceeded(f"a tree would have more than {max_nodes} nodes")
        tree.feature.append(-1)
        tree.threshold.append(0.0)
        tree.left.append(-1)
        tree.right.append(-1)
        tree.leaf_value.append(average_path_length(count))
        tree.samples.append(count)
        return tree.n_nodes - 1

    # Depth-first, left subtree before right; node ids in pre-order. Each
    # stack entry is (node id, row indices, depth); the parent's child
    # pointer is set when the child is created.
    root = new_node(len(rows))
    stack = [(root, rows, 0)]
    while stack:
        node, members, depth = stack.pop()
        if len(members) <= 1 or depth >= max_depth:
            continue
        subset = x[members]
        split = None
        for f in rng.permutation(allowed):
            column = subset[:, f]
            lo, hi = float(column.min()), float(column.max())
            if hi <= lo:
                continue
            thr = _threshold(rng, lo, hi)
            goes_left = column <= thr
            split = (int(f), thr, members[goes_left], members[~goes_left])
            break
        if split is None:
            continue  # every allowed input is constant here: stays a leaf
        f, thr, left_rows, right_rows = split
        tree.feature[node], tree.threshold[node] = f, thr
        tree.leaf_value[node], tree.samples[node] = 0.0, 0
        left = new_node(len(left_rows))
        right = new_node(len(right_rows))
        tree.left[node], tree.right[node] = left, right
        # Push right first so the left subtree is expanded first.
        stack.append((right, right_rows, depth + 1))
        stack.append((left, left_rows, depth + 1))
    return tree


def train(x: np.ndarray, params: ForestParameters, seed: int, *, max_nodes_per_tree: int = 8191,
          max_total_nodes: int = 1_000_000, should_stop=None) -> Forest:
    """Grow an isolation forest on x (n, n_inputs) float64, all finite.

    should_stop, when given, is polled between trees; when it returns True
    training stops with InterruptedError.
    """
    params.validate()
    if x.ndim != 2 or x.shape[0] < 2 or x.shape[1] < 1:
        raise ValueError("training needs at least 2 rows and 1 input")
    if not np.isfinite(x).all():
        raise ValueError("training inputs must be finite (impute missing values first)")
    n, n_inputs = x.shape
    rng = np.random.Generator(np.random.PCG64(seed & ((1 << 64) - 1)))
    psi = min(params.max_samples, n)
    max_depth = int(math.ceil(math.log2(max(psi, 2))))
    per_tree = max(1, int(float(params.max_features) * n_inputs))
    trees: list[Tree] = []
    total = 0
    for _ in range(params.n_estimators):
        if should_stop is not None and should_stop():
            raise InterruptedError("training stopped")
        if per_tree == n_inputs:
            allowed = np.arange(n_inputs)
        else:
            allowed = np.sort(rng.choice(n_inputs, size=per_tree, replace=False))
        rows = rng.choice(n, size=psi, replace=params.bootstrap)
        tree = _grow(x, rows, allowed, max_depth, rng, max_nodes_per_tree)
        total += tree.n_nodes
        if total > max_total_nodes:
            raise NodeLimitExceeded(f"the forest would have more than {max_total_nodes} nodes")
        trees.append(tree)
    return Forest(trees=trees, sample_size=psi, max_depth=max_depth, features_per_tree=per_tree)
