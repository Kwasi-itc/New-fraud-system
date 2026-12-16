import unittest

from db_campaign import report, top_statements, wait_query


class DatabaseCampaignTests(unittest.TestCase):
    def test_delta_and_reset(self):
        first = dict(id='99', label='rule writes', ms=200, calls=25, rows=325, reads=1, hits=60)
        second = dict(first, ms=205, calls=26, rows=338, hits=80)
        start = dict(reset='a', evictions=1, statements=[first])
        end = dict(start, statements=[second])
        delta, = top_statements(start, end)['top_by_execution_ms']
        self.assertEqual((delta['calls'], delta['rows'], delta['ms']), (1, 13, 5))
        self.assertTrue(top_statements(start, dict(end, reset='b'))['unavailable'])
        self.assertTrue(top_statements(start, dict(end, evictions=2))['unavailable'])
        self.assertTrue(top_statements(end, start)['unavailable'])

    def test_samples_are_scoped_to_application_queues(self):
        self.assertIn('case_queue', wait_query(['decision_queue', 'case_queue']))
        for schemas in [[], ['public'], ['decision_queue', 'unknown']]:
            with self.assertRaises(ValueError):
                wait_query(schemas)

    def test_replica_windows_and_missing_evidence(self):
        start, end = '2026-12-16T09:00:00Z', '2026-12-16T09:00:10.000Z'
        step = dict(started_at=start, ended_at=end, ok_requests=50, error_requests=0, achieved_rps=5,
                    latencies_ms={'decide': {'p95': 76}, 'e2e': {'p95': 90}})
        op = dict(count=4, errors=0, total_us=300)
        row = dict(window_start=start, window_end=end, pool_counter_deltas=dict(empty_acquires=2, empty_wait_us=3000),
                   connection_paths={'raw_aggregate': {}, 'decision_persistence': {}},
                   operations={'risk_signal_exists': op, 'rollup_aggregate': op})
        outside = dict(row, window_end='2026-12-16T09:00:10.000000001Z')
        samples = [dict(sample_at=end, sessions=[], queues=[dict(owner='decision_queue', queue='outbox',
                                                               due=3, oldest_s=2.4)])]
        stats = dict(reset='a', evictions=0, statements=[])
        data = report(step, {'a': [row, outside], 'b': [row]}, samples, stats, stats, True)
        self.assertEqual(data['gaps'], [])
        self.assertEqual(data['replicas']['a']['mean_wait_when_empty_ms'], 1.5)
        self.assertEqual(data['operations']['rollup_aggregate']['count'], 8)
        self.assertEqual(data['queues']['decision_queue.outbox']['peak_age_s'], 2.4)
        gaps = report(step, {'a': [outside]}, [], stats, dict(unavailable=True), True)['gaps']
        for label in ['timing window', 'wait samples', 'pg_stat_statements', 'rollup_aggregate']:
            self.assertTrue(any(label in gap for gap in gaps))


if __name__ == '__main__':
    unittest.main()
