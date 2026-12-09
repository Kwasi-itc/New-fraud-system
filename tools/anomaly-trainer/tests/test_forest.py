import math

import numpy as np
import pytest

from anomaly_trainer.artifact import CALIBRATION_MIN_GAP, calibration_points
from anomaly_trainer.forest import ForestParameters, NodeLimitExceeded, average_path_length, train
from anomaly_trainer.scoring import calibrate, path_lengths, raw_scores

P = ForestParameters(n_estimators=30, max_samples=64, max_features=1.0, bootstrap=False)


def data(n=2000, dim=3, seed=0):
    return np.random.default_rng(seed).normal(size=(n, dim))


def test_average_path_length_matches_definition():
    assert average_path_length(0) == 0 and average_path_length(1) == 0 and average_path_length(2) == 1
    assert average_path_length(256) == pytest.approx(2 * (math.log(255) + 0.5772156649015329) - 2 * 255 / 256)


def test_training_is_deterministic_and_seed_sensitive():
    x = data()
    a, b, c = train(x, P, 7), train(x, P, 7), train(x, P, 8)
    assert [t.as_artifact() for t in a.trees] == [t.as_artifact() for t in b.trees]
    assert [t.as_artifact() for t in a.trees] != [t.as_artifact() for t in c.trees]


def test_tree_structure_follows_isolation_forest_rules():
    x = data()
    forest = train(x, P, 1)
    assert forest.sample_size == 64 and forest.max_depth == 6
    for tree in forest.trees:
        assert tree.depth() <= 6
        leaves = [i for i, f in enumerate(tree.feature) if f < 0]
        assert sum(tree.samples[i] for i in leaves) == 64
        for i in range(tree.n_nodes):
            if tree.feature[i] < 0:
                assert tree.leaf_value[i] == average_path_length(tree.samples[i]) and tree.left[i] == tree.right[i] == -1
            else:
                assert tree.samples[i] == 0 and tree.leaf_value[i] == 0.0


def test_sample_size_is_capped_by_rows_and_bootstrap_allowed():
    forest = train(data(n=40), ForestParameters(5, 256, 1.0, True), 3)
    assert forest.sample_size == 40 and forest.max_depth == 6


def test_max_features_restricts_split_inputs_per_tree():
    forest = train(data(dim=10), ForestParameters(20, 64, 0.3, False), 4)
    assert forest.features_per_tree == 3
    for tree in forest.trees:
        assert len({f for f in tree.feature if f >= 0}) <= 3


def test_constant_inputs_make_a_single_leaf():
    forest = train(np.ones((100, 2)), ForestParameters(3, 32, 1.0, False), 0)
    assert all(t.n_nodes == 1 and t.samples == [32] for t in forest.trees)


def test_float64_resolution_and_extreme_values():
    # Values that differ only beyond float32 precision still split (sklearn
    # would round them to the same float32), and the full float range works.
    tiny = np.array([[1.0], [1.0 + 1e-12], [1.0 + 2e-12], [1.0 + 3e-12]] * 8)
    forest = train(tiny, ForestParameters(5, 32, 1.0, False), 0)
    assert any(t.n_nodes > 1 for t in forest.trees)
    huge = np.array([[-1.7e308], [1.7e308], [0.0], [5.0]] * 8)
    forest = train(huge, ForestParameters(5, 32, 1.0, False), 0)
    for t in forest.trees:
        assert all(math.isfinite(v) for v in t.threshold)


def test_node_limits_are_enforced():
    with pytest.raises(NodeLimitExceeded):
        train(data(), P, 0, max_total_nodes=50)


def test_training_refuses_missing_values():
    x = data()
    x[0, 0] = np.nan
    with pytest.raises(ValueError):
        train(x, P, 0)


def test_outliers_score_higher():
    x = data()
    forest = train(x, ForestParameters(100, 256, 1.0, False), 2)
    raws = raw_scores(forest.trees, forest.normalizer, np.vstack([x[:100], np.full((1, 3), 8.0)]))
    assert raws[-1] > np.percentile(raws[:100], 99)


def test_calibration_is_percentile_rank_and_monotone():
    raws = np.random.default_rng(0).uniform(0.3, 0.8, size=10_000)
    points = calibration_points(raws, 101)
    assert len(points) == 101
    assert points[0][1] == 0 and points[-1][1] == 100
    assert all(b[0] - a[0] > CALIBRATION_MIN_GAP and b[1] >= a[1] for a, b in zip(points, points[1:]))
    xs, ys = [p[0] for p in points], [p[1] for p in points]
    assert calibrate(xs, ys, float(np.median(raws))) == pytest.approx(50, abs=0.5)
    assert calibrate(xs, ys, 0.0) == 0 and calibrate(xs, ys, 1.0) == 100


def test_calibration_merges_ties_and_handles_constant_scores():
    raws = np.concatenate([np.full(900, 0.5), np.linspace(0.6, 0.7, 100)])
    points = calibration_points(raws, 101)
    assert points[0] == [0.5, 90.0]  # the tied mass ranks at its highest percentile (q = 0.90 still hits it)
    assert len(points) <= 101 and points[-1][1] == 100
    single = calibration_points(np.full(50, 0.42), 101)
    assert len(single) == 2 and single[1] == [0.42, 100.0] and single[0][0] < 0.42 and single[0][1] == 0


def test_vectorised_path_length_equals_scalar_order():
    from anomaly_trainer.scoring import ReferenceScorer
    x = data(n=200)
    forest = train(x, P, 5)
    doc = {"feature_set": {"inputs": [{"name": f"x{i}", "impute": 0.0, "allow_missing": False} for i in range(3)]},
           "missing": {"max_missing_inputs": 0},
           "isolation_forest": {"average_path_length_normalizer": forest.normalizer},
           "trees": [t.as_artifact() for t in forest.trees], "calibration": {"points": [[0, 0], [1, 100]]}}
    scorer = ReferenceScorer(doc)
    means = path_lengths(forest.trees, x)
    for i in range(200):
        assert scorer.score(x[i].tolist()).mean_path_length == means[i]  # bit-identical
