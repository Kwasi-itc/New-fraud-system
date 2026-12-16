"""Run parity SQL against a fresh database on a disposable local PostgreSQL server."""
import importlib.util
import os
from pathlib import Path
import subprocess
import time
from datetime import datetime
from types import SimpleNamespace
import unittest
from uuid import uuid4

spec = importlib.util.spec_from_file_location('wallet_plans', Path(__file__).with_name('collect-wallet-query-plans.py'))
plans = importlib.util.module_from_spec(spec)
spec.loader.exec_module(plans)

TENANT = '11111111-1111-4111-8111-111111111111'
MATCH = '22222222-2222-4222-8222-222222222222'
MISMATCH = '33333333-3333-4333-8333-333333333333'
EMPTY = '44444444-4444-4444-8444-444444444444'


@unittest.skipUnless(os.environ.get('WALLET_PARITY_TEST_SOCKET'), 'set WALLET_PARITY_TEST_SOCKET for a disposable PostgreSQL instance')
class WalletParitySQLTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        socket = Path(os.environ['WALLET_PARITY_TEST_SOCKET'])
        if not socket.is_absolute() or not socket.is_dir():
            raise ValueError('WALLET_PARITY_TEST_SOCKET must point to a Unix socket directory')
        db = f'wallet_parity_{uuid4().hex}'
        env = {k: v for k, v in os.environ.items() if not k.startswith('PG')}
        env.update(PGHOST=str(socket), PGPORT=os.getenv('WALLET_PARITY_TEST_PORT', '5432'), PGUSER='postgres')
        subprocess.run(['createdb', '-w', db], env=env, check=True)
        cls.addClassCleanup(subprocess.run, ['dropdb', '-w', db], env=env, check=True)
        cls.env = dict(env, PGDATABASE=db)
        subprocess.run(['psql', '-XqAw', '-v', 'ON_ERROR_STOP=1'], env=cls.env, check=True, text=True, input=f"""
            CREATE SCHEMA core_ingestion;
            CREATE TABLE core_ingestion.rollup_buckets (
                tenant_id uuid, definition_id uuid, resolution integer, group_value text,
                bucket_start timestamptz, value_count bigint,
                PRIMARY KEY (tenant_id, definition_id, resolution, group_value, bucket_start)
            );
            CREATE TABLE core_ingestion.rollup_deltas (
                tenant_id uuid, definition_id uuid, group_value text,
                event_time timestamptz, d_value_count bigint, xid xid8
            );
            CREATE TABLE wallet_transactions (merchant_id text, object_id text, created_at timestamptz);
            INSERT INTO wallet_transactions VALUES
                ('merchant-b', 'left-edge', '2026-12-16 09:40+00'),
                ('merchant-b', 'bucket', '2026-12-16 09:50+00'),
                ('merchant-b', 'right-edge', '2026-12-16 10:02+00'),
                ('merchant-a', 'recent-unbucketed', '2026-12-16 10:50+00');
            INSERT INTO core_ingestion.rollup_buckets VALUES
                ('{TENANT}', '{MATCH}', 900, 'merchant-b', '2026-12-16 09:45+00', 1),
                ('{TENANT}', '{MISMATCH}', 900, 'merchant-b', '2026-12-16 09:45+00', 2);
        """)

    def probe(self, definition):
        args = SimpleNamespace(merchant_parity_only=True, measure=True, repeats=1, timeout_ms=500)
        definition = dict(id=definition, group_field='merchant_id', time_field='created_at', value_field='object_id',
                          purpose='aggregate', partition_field='', status='ready', model_version='fixture', snapshot=None)
        values = {'merchant_id': [('sample-1', 'merchant-a', 100), ('sample-2', 'merchant-b', 10)]}
        sql = plans.SQL(self.env, time.monotonic() + 20)
        return list(plans.rollup_probe(sql, 'wallet_transactions', TENANT, datetime.fromisoformat('2026-12-16T10:50:00+00:00'),
                                      values, [definition], args))[-1]

    def test_selects_an_older_bucket_from_another_candidate(self):
        record = self.probe(MATCH)
        self.assertEqual(record['sample'], 'sample-2')
        self.assertIs(record['same_result'], True)
        self.assertEqual(record['bucket_rows'], 1)
        self.assertEqual(record['raw_edge_rows'], 2)
        self.assertNotIn('merchant-b', str(record))

    def test_populated_mismatch_is_not_treated_as_parity(self):
        record = self.probe(MISMATCH)
        self.assertEqual(record['bucket_rows'], 1)
        self.assertIs(record['same_result'], False)

    def test_no_usable_bucket_is_reported_explicitly(self):
        self.assertIn('no populated', self.probe(EMPTY)['status'])


if __name__ == '__main__':
    unittest.main()
