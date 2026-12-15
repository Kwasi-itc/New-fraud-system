import unittest

from wallet_rollup import ensure_merchant_rollup, SHAPE


class MerchantRollupTest(unittest.TestCase):
    def test_only_creates_missing_aggregate_and_waits_for_readiness(self):
        profile = {**SHAPE, 'purpose': 'profile', 'status': 'ready'}
        aggregate = {**SHAPE, 'purpose': 'aggregate', 'status': 'ready'}
        for exists in (False, True):
            reads = iter([[profile, aggregate] if exists else [profile], [profile, aggregate]])
            writes = []
            result = ensure_merchant_rollup(lambda: next(reads), writes.append,
                                            lambda check: check())
            self.assertEqual(result, aggregate)
            self.assertEqual(writes, [] if exists else [SHAPE])

    def test_refuses_to_overwrite_disabled_rollup(self):
        disabled = {**SHAPE, 'purpose': 'aggregate', 'status': 'disabled'}
        with self.assertRaisesRegex(RuntimeError, 'disabled'):
            ensure_merchant_rollup(lambda: [disabled], lambda _: self.fail('must not write'),
                                   lambda _: self.fail('must not wait'))
