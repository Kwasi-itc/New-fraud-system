import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'rds-demo.py'
TENANT = '665f347f-43d8-4118-9c80-919e1349f937'


class RdsDemoTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.ca = self.root / 'ca.pem'
        self.ca.touch()
        self.passfile = self.root / 'pgpass'
        self.passfile.touch(mode=0o600)
        self.psql = self.root / 'psql'
        self.psql.write_text(f'#!{sys.executable}\n' + '''import json, os, pathlib, sys
sql = sys.stdin.read()
seen = pathlib.Path(os.environ['TEST_CAPTURE'])
previous = json.loads(seen.read_text()) if seen.exists() else []
pg = {k:v for k,v in os.environ.items() if k.startswith('PG')}
assert pg['PGSSLMODE'] == 'verify-full'
assert 'PGSERVICE' not in pg and 'PGPASSWORD' not in pg
assert '-X' in sys.argv and '-w' in sys.argv
assert 'BEGIN READ ONLY' in sql
assert 'secret:with\\\\special' not in str(sys.argv)
content = pathlib.Path(pg['PGPASSFILE']).read_text()
previous.append({'args': sys.argv[1:], 'sql': sql, 'pg': pg, 'passfile': content})
seen.write_text(json.dumps(previous))
if os.environ.get('TEST_FAIL'):
    print('private diagnostic secret', file=sys.stderr)
    sys.exit(1)
if 'last_decision_at' in sql:
    print('{"last_decision_at":null,"pending_rollup_deltas":true}')
elif os.environ.get('TEST_BUSY') or len(previous) == 1:
    print('true')
else:
    print('false')
''')
        self.psql.chmod(0o700)
        self.capture = self.root / 'capture.json'

    def run_cli(self, command, *args, auth=None, **extra_env):
        env = dict(os.environ, PATH=f'{self.root}:{os.environ["PATH"]}', TEST_CAPTURE=str(self.capture),
                   PGSERVICE='wrong-target', PGPASSWORD='wrong-password', **extra_env)
        arguments = [sys.executable, str(SCRIPT), command, '--host', 'db.example.test',
                     '--database', 'fraud', '--user', 'reporter', '--ssl-root-cert', str(self.ca),
                     '--tenant-id', TENANT, *(auth if auth is not None else ['--pgpass-file', str(self.passfile)]), *args]
        return subprocess.run(arguments, capture_output=True, text=True, env=env, timeout=8)

    def test_status_connects_directly_with_verified_tls(self):
        result = self.run_cli('status')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(json.loads(result.stdout)['pending_rollup_deltas'])
        call = json.loads(self.capture.read_text())[0]
        self.assertEqual(call['pg']['PGHOST'], 'db.example.test')
        self.assertIn('core.decisions', call['sql'])
        self.assertIn('core_ingestion.rollup_pending_deltas_v1', call['sql'])
        self.assertIn(f'tenant_id={TENANT}', call['args'])

    def test_password_flag_escapes_special_characters_in_temporary_passfile(self):
        result = self.run_cli('status', auth=['--password', 'secret:with\\special'])
        self.assertEqual(result.returncode, 0, result.stderr)
        call = json.loads(self.capture.read_text())[0]
        self.assertIn(r'secret\:with\\special', call['passfile'])
        self.assertFalse(Path(call['pg']['PGPASSFILE']).exists())
        self.assertNotIn('secret', result.stdout + result.stderr)

    def test_wait_rollups_polls_until_empty(self):
        result = self.run_cli('wait-rollups', '--timeout', '4', '--interval', '0.1')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(json.loads(result.stdout)['pending_rollup_deltas'])
        self.assertEqual(len(json.loads(self.capture.read_text())), 2)

    def test_wait_rollups_times_out_if_pending(self):
        result = self.run_cli('wait-rollups', '--timeout', '1', '--interval', '0.1', TEST_BUSY='1')
        self.assertEqual(result.returncode, 2)
        self.assertIn('pending', result.stderr)

    def test_psql_error_is_not_echoed(self):
        result = self.run_cli('status', TEST_FAIL='1')
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('private diagnostic', result.stderr)

    def test_invalid_tenant_never_connects(self):
        result = self.run_cli('status', '--tenant-id', "' OR true --")
        self.assertEqual(result.returncode, 2)
        self.assertFalse(self.capture.exists())

    def test_insecure_passfile_never_connects(self):
        self.passfile.chmod(0o644)
        result = self.run_cli('status')
        self.assertEqual(result.returncode, 2)
        self.assertFalse(self.capture.exists())

    def test_rollup_backlog_accepts_private_url_and_checks_deployment_target(self):
        url_file = self.root / 'database.url'
        url_file.write_text(f'postgresql://reporter:a%3Ab@db.example.test/fraud?sslmode=verify-full&sslrootcert={self.ca}\n')
        url_file.chmod(0o600)
        target = self.root / 'rds-target'
        target.write_text('other.example.test:5432/fraud\n')
        cmd = [sys.executable, str(SCRIPT), 'rollup-backlog', '--database-url-file', str(url_file),
               '--target-file', str(target), '--tenant-id', TENANT]
        env = dict(os.environ, PATH=f'{self.root}:{os.environ["PATH"]}', TEST_CAPTURE=str(self.capture))
        result = subprocess.run(cmd, capture_output=True, text=True, env=env, timeout=8)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('does not match the deployment RDS target', result.stderr)
        self.assertFalse(self.capture.exists())
        target.write_text('db.example.test:5432/fraud\n')
        result = subprocess.run(cmd, capture_output=True, text=True, env=env, timeout=8)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(json.loads(result.stdout)['pending_rollup_deltas'])
        call = json.loads(self.capture.read_text())[0]
        self.assertIn('EXISTS', call['sql'])
        self.assertNotIn('core.decisions', call['sql'])
        self.assertIn(r'a\:b', call['passfile'])
