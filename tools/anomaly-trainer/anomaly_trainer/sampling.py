"""Deterministic bounded sampling of usable vectors ("bottom-k by hash").

When a window holds more usable vectors than parameters.max_rows, the trainer
keeps the max_rows vectors with the smallest priority, where

    priority(decision_id) = mix64(mix64(hi64(decision_id) XOR seed) XOR lo64(decision_id))

and mix64 is the SplitMix64 finaliser. Properties:

- each vector's inclusion depends only on its decision id and the seed, not
  on read order or batch boundaries, so a retry that reads the same rows
  keeps the same sample (and a few added or removed rows change it only at
  the margin);
- it is a uniform random sample without replacement over the usable rows
  (priorities are a pseudo-random permutation of decision ids);
- memory is bounded by max_rows vectors plus one read batch.

The kept rows are returned ordered by priority, so the training matrix does
not depend on read order either.
"""
from __future__ import annotations

import numpy as np

_GOLDEN = np.uint64(0x9E3779B97F4A7C15)
_M1 = np.uint64(0xBF58476D1CE4E5B9)
_M2 = np.uint64(0x94D049BB133111EB)
_MASK64 = (1 << 64) - 1


def mix64(x: np.ndarray) -> np.ndarray:
    """SplitMix64 on a uint64 array (wrapping arithmetic)."""
    with np.errstate(over="ignore"):
        z = x + _GOLDEN
        z = (z ^ (z >> np.uint64(30))) * _M1
        z = (z ^ (z >> np.uint64(27))) * _M2
        return z ^ (z >> np.uint64(31))


def priorities(decision_ids: list, seed: int) -> np.ndarray:
    """uint64 priority per decision id (uuid.UUID or 16 raw bytes)."""
    n = len(decision_ids)
    hi = np.empty(n, dtype=np.uint64)
    lo = np.empty(n, dtype=np.uint64)
    for i, d in enumerate(decision_ids):
        value = d.int if hasattr(d, "int") else int.from_bytes(d, "big")
        hi[i] = value >> 64
        lo[i] = value & _MASK64
    return mix64(mix64(hi ^ np.uint64(seed & _MASK64)) ^ lo)


class BottomKSampler:
    """Keeps the capacity rows with the smallest priority."""

    def __init__(self, capacity: int, width: int):
        if capacity < 1 or width < 1:
            raise ValueError("capacity and width must be positive")
        self.capacity, self.width = capacity, width
        # Storage grows geometrically up to capacity, so a small window does
        # not reserve max_rows vectors.
        initial = min(capacity, 65536)
        self.values = np.empty((initial, width), dtype=np.float64)
        self.priority = np.empty(initial, dtype=np.uint64)
        self.backfilled = np.zeros(initial, dtype=bool)
        self.filled = 0
        self.offered = 0
        self._threshold: np.uint64 | None = None  # largest kept priority once full

    @property
    def nbytes(self) -> int:
        return self.values.nbytes + self.priority.nbytes + self.backfilled.nbytes

    def _reserve(self, size: int) -> None:
        if size <= len(self.priority):
            return
        grown = min(self.capacity, max(size, 2 * len(self.priority)))
        values = np.empty((grown, self.width), dtype=np.float64)
        values[:self.filled] = self.values[:self.filled]
        priority = np.empty(grown, dtype=np.uint64)
        priority[:self.filled] = self.priority[:self.filled]
        backfilled = np.zeros(grown, dtype=bool)
        backfilled[:self.filled] = self.backfilled[:self.filled]
        self.values, self.priority, self.backfilled = values, priority, backfilled

    def offer(self, priority: np.ndarray, values: np.ndarray, backfilled: np.ndarray) -> None:
        m = len(priority)
        if m == 0:
            return
        if values.shape != (m, self.width):
            raise ValueError("batch values have the wrong shape")
        self.offered += m
        if self._threshold is not None:
            keep = priority < self._threshold
            if not keep.any():
                return
            priority, values, backfilled = priority[keep], values[keep], backfilled[keep]
            m = len(priority)
        room = self.capacity - self.filled
        if m <= room:
            end = self.filled + m
            self._reserve(end)
            self.values[self.filled:end] = values
            self.priority[self.filled:end] = priority
            self.backfilled[self.filled:end] = backfilled
            self.filled = end
            if self.filled == self.capacity:
                self._threshold = self.priority[:self.filled].max()
            return
        self._reserve(self.capacity)
        combined = np.concatenate([self.priority[:self.filled], priority])
        chosen = np.argpartition(combined, self.capacity - 1)[:self.capacity]
        old = chosen[chosen < self.filled]
        new = chosen[chosen >= self.filled] - self.filled
        keep_old = np.zeros(self.filled, dtype=bool)
        keep_old[old] = True
        free = np.concatenate([np.flatnonzero(~keep_old), np.arange(self.filled, self.capacity)])
        slots = free[:len(new)]
        self.values[slots] = values[new]
        self.priority[slots] = priority[new]
        self.backfilled[slots] = backfilled[new]
        self.filled = self.capacity
        self._threshold = self.priority[:self.filled].max()

    def result(self) -> tuple[np.ndarray, np.ndarray, np.ndarray]:
        """(values, backfilled, priority) of the kept rows, by ascending priority.

        Hands the storage over: the sampler is empty afterwards, so the
        reordered copy never coexists with the sampler's buffer for long.
        """
        order = np.argsort(self.priority[:self.filled], kind="stable")
        priority, backfilled = self.priority[order], self.backfilled[order]
        values = self.values[:self.filled]
        self.values = self.priority = self.backfilled = None
        values = values[order]
        return values, backfilled, priority

    @property
    def sampled(self) -> bool:
        return self.offered > self.capacity
