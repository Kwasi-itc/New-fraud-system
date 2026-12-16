"""Exercise the merchant A/B campaign wiring with fixture subprocesses; no network."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('run-ec2-db-campaign.sh').resolve()
ORIGIN = 'http://203.0.113.1:8088'


class MerchantCampaignTest(unittest.TestCase):
    def run_arm(self, arm, enabled, operations):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            state = root / '.local/demo-seed-fraud-ec2/state.json'
            state.parent.mkdir(parents=True)
            state.write_text(json.dumps({'target': {'origin': ORIGIN}, 'tenants': {'wallet-api': 'fixture'}}))
            bin_dir = root / 'bin'
            bin_dir.mkdir()

            def stub(name, body):
                path = bin_dir / name
                path.write_text('#!/bin/sh\n' + body)
                path.chmod(0o700)

            stub('psql', 'exit 99\n')
            stub('docker', '''case "$1:$3" in
ps:*) echo api ;;
inspect:*) printf '%s\\n' DECISION_DB_TIMING=true TENANT_DATA_READ_MODE=direct_db DATABASE_MAX_CONNS=4 "ENABLE_ROLLUP_AGGREGATES=$ENABLED" ROLLUP_SHADOW_MODE=false ;;
logs:*) printf '%s\\n' "$TRACE" ;;
*) exit 99 ;;
esac
''')
            stub('python3', '''case "$1:$2" in
*wallet_rollup.py:*) echo ready ;;
*collect-wallet-query-plans.py:*) echo '{}' > "$HOME/parity.json"; echo "Report: $HOME/parity.json" ;;
*collect-ec2-evidence.py:--snapshot-only) echo '{"reset":null,"evictions":0,"statements":[]}' > "$4" ;;
*collect-ec2-evidence.py:--sample-seconds) i=0; while [ "$i" -lt 45 ]; do echo '{"sample_at":"2026-01-01T00:00:04Z","queues":[],"sessions":[]}'; i=$((i+1)); done ;;
*) exec "$REAL_PYTHON" "$@" ;;
esac
''')
            stub('node', '''[ "$#" -eq 13 ] && [ "${11}" = --merchant-payouts ] || exit 99
while [ "$1" != --out ]; do shift; done
mkdir "$2/fixture"
printf '%s\\n' "$STEP" > "$2/fixture/step-8w.json"
''')
            trace = {
                'msg': 'decision_db_timing',
                'window_start': '2026-01-01T00:00:01.123456789Z',
                'window_end': '2026-01-01T00:00:06.123456789Z',
                'connection_paths': {'raw_aggregate': {}, 'decision_persistence': {}},
                'pool_counter_deltas': {'empty_acquires': 0, 'empty_wait_us': 0},
                'operations': {label: {'count': 10, 'errors': 0, 'total_us': 500} for label in operations},
            }
            step = {
                'started_at': '2026-01-01T00:00:00.000Z', 'ended_at': '2026-01-01T00:02:00.000Z',
                'ok_requests': 10, 'error_requests': 0, 'achieved_rps': 10, 'latencies_ms': {'e2e': {'p95': 30}, 'decide': {'p95': 20}},
            }
            env = dict(os.environ, HOME=tmp, PATH=f'{bin_dir}:{os.environ["PATH"]}', REAL_PYTHON=sys.executable,
                       ENABLED=enabled, TRACE=json.dumps(trace, separators=(',', ':')), STEP=json.dumps(step))
            result = subprocess.run(['bash', str(SCRIPT), ORIGIN, '172.31.0.1', '--confirm-demo', '--merchant-payouts', arm],
                                    cwd=root, env=env, capture_output=True, text=True, timeout=20)
            archives = list(root.glob('*.tar.gz'))
            if not archives:
                return result, None
            self.assertEqual(len(archives), 1)
            with tarfile.open(archives[0]) as tar:
                evidence, = (m for m in tar.getmembers() if m.name.endswith('/phase1-operation-evidence.json'))
                self.assertTrue(evidence.name.endswith('/run-1/phase1-operation-evidence.json'))
                return result, json.load(tar.extractfile(evidence))

    def test_each_arm_reaches_its_expected_sql_path(self):
        for arm, enabled, label in [('raw', 'false', 'wallet_count_merchant'), ('rollup', 'true', 'rollup_aggregate')]:
            with self.subTest(arm=arm):
                result, evidence = self.run_arm(arm, enabled, [label])
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(evidence[label]['count'], 10)

    def test_rollup_fallback_invalidates_measurement_but_keeps_evidence(self):
        result, evidence = self.run_arm('rollup', 'true', ['rollup_aggregate', 'wallet_count_merchant'])
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn('wrong-query-path', result.stdout)
        self.assertEqual(evidence['wallet_count_merchant']['count'], 10)

    def test_wrong_live_setting_stops_before_load(self):
        result, evidence = self.run_arm('raw', 'true', ['rollup_aggregate'])
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn('DECISION_ENABLE_ROLLUP_AGGREGATES=false', result.stderr)
        self.assertNotIn('Run 1', result.stdout)
        self.assertIsNone(evidence)


if __name__ == '__main__':
    unittest.main()
