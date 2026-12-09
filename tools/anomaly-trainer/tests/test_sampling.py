import uuid

import numpy as np

from anomaly_trainer.sampling import BottomKSampler, mix64, priorities


def ids(n, seed=0):
    rng = np.random.default_rng(seed)
    return [uuid.UUID(bytes=rng.bytes(16)) for _ in range(n)]


def run(decisions, capacity, seed, batch):
    p = priorities(decisions, seed)
    values = np.arange(len(decisions), dtype=np.float64).reshape(-1, 1)
    sampler = BottomKSampler(capacity, 1)
    for start in range(0, len(decisions), batch):
        sampler.offer(p[start:start + batch], values[start:start + batch], np.zeros(min(batch, len(decisions) - start), bool))
    kept, _, prio = sampler.result()
    return kept[:, 0].astype(int).tolist(), prio


def test_mix64_known_values():
    # SplitMix64 reference: the first outputs of the generator seeded with 0
    # are mix64(0), mix64(golden), ... (state advances by the golden ratio).
    first = mix64(np.array([0], dtype=np.uint64))[0]
    assert int(first) == 0xE220A8397B1DCDAF


def test_bottom_k_equals_brute_force_and_ignores_batching_and_order():
    decisions = ids(5000)
    expected = sorted(range(5000), key=lambda i: int(priorities([decisions[i]], 42)[0]))[:700]
    for batch in (1, 7, 500, 5000):
        kept, prio = run(decisions, 700, 42, batch)
        assert kept == expected
        assert np.all(np.diff(prio.astype(np.float64)) >= 0)
    order = np.random.default_rng(3).permutation(5000)
    shuffled = [decisions[i] for i in order]
    kept, _ = run(shuffled, 700, 42, 333)
    assert sorted(order[k] for k in kept) == sorted(expected)


def test_seed_changes_sample_and_small_inputs_are_kept_whole():
    decisions = ids(3000, seed=1)
    a, _ = run(decisions, 500, 1, 250)
    b, _ = run(decisions, 500, 2, 250)
    assert set(a) != set(b)
    whole, _ = run(decisions[:400], 500, 1, 100)
    assert sorted(whole) == list(range(400))


def test_sample_is_roughly_uniform():
    decisions = ids(20000, seed=9)
    kept, _ = run(decisions, 2000, 7, 1000)
    # Kept indices spread evenly over the read order (no bias to early rows).
    counts = np.histogram(kept, bins=10, range=(0, 20000))[0]
    assert counts.min() > 150 and counts.max() < 250


def test_sampled_flag_and_backfilled_tracking():
    sampler = BottomKSampler(3, 2)
    p = np.array([5, 1, 9, 3], dtype=np.uint64)
    sampler.offer(p, np.arange(8, dtype=np.float64).reshape(4, 2), np.array([False, True, False, True]))
    values, backfilled, prio = sampler.result()
    assert sampler.sampled and prio.tolist() == [1, 3, 5]
    assert values[:, 0].tolist() == [2.0, 6.0, 0.0] and backfilled.tolist() == [True, True, False]
