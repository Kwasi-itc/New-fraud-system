"""Validate the local demo's merged Compose model without starting containers."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
FILES = ('docker-compose.yml', 'docker-compose.gateway.yml', 'docker-compose.anomaly-trainer.yml',
         'tools/local-demo/compose.demo.yml')


@unittest.skipUnless(os.environ.get('DEMO_COMPOSE_TESTS') == 'true', 'requires Docker Compose')
class DemoComposeTest(unittest.TestCase):
    def model(self, **overrides):
        env = {k: v for k, v in os.environ.items() if k in (
            'PATH', 'Path', 'HOME', 'USERPROFILE', 'SYSTEMROOT', 'SystemRoot', 'APPDATA', 'LOCALAPPDATA',
            'TEMP', 'TMP', 'DOCKER_CONFIG')}
        env.update(overrides)
        with tempfile.TemporaryDirectory() as tmp:
            fixture = Path(tmp) / 'compose.env'
            fixture.write_text('COMPOSE_PROFILES=anomaly-trainer\n'
                               'ENABLE_ROLLUP_AGGREGATES=true\n'
                               'ANOMALY_TRAINER_DATABASE_URL=postgres://test@postgres/fraud\n')
            cmd = ['docker', 'compose', '--env-file', str(fixture), '-p', 'demo-config-test']
            for file in FILES:
                cmd.extend(['-f', file])
            cmd.extend(['config', '--no-env-resolution', '--format', 'json'])
            model = json.loads(subprocess.check_output(cmd, env=env, cwd=ROOT))
        return {k: v.get('environment', {}) for k, v in model['services'].items()}

    def test_direct_rollup_reads_for_api_and_worker(self):
        model = self.model()
        self.assertTrue({"auth-service", "auth-migrate", "keycloak"}.isdisjoint(model))
        for service in ('ingestion-service', 'ingestion-worker', 'decision-engine-service', 'decision-engine-worker'):
            self.assertEqual(model[service]['ENABLE_ROLLUP_AGGREGATES'], 'true')
        for service in ('decision-engine-service', 'decision-engine-worker'):
            self.assertEqual(model[service]['TENANT_DATA_READ_MODE'], 'direct_db')
            self.assertEqual(model[service]['ROLLUP_SHADOW_MODE'], 'false')
        self.assertEqual(model['decision-engine-service']['DECISION_DB_TIMING'], 'false')
        ingestion = model['ingestion-worker']
        self.assertGreaterEqual(int(ingestion['WORKER_DATABASE_MAX_CONNS']),
                                3 + int(ingestion['ROLLUP_QUEUE_WORKERS']) + int(ingestion['ROLLUP_APPLY_QUEUE_WORKERS']))
        worker = model['decision-engine-worker']
        self.assertLessEqual(int(worker['WORKER_ACTIVE_JOB_LIMIT']), int(worker['DATABASE_MAX_CONNS']) - 2)

    def test_raw_read_override_and_timing(self):
        model = self.model(DECISION_ENABLE_ROLLUP_AGGREGATES='false', DECISION_DB_TIMING='true')
        self.assertEqual(model['decision-engine-service']['DECISION_DB_TIMING'], 'true')
        self.assertEqual(model['decision-engine-service']['ENABLE_ROLLUP_AGGREGATES'], 'false')
        self.assertEqual(model['decision-engine-worker']['ENABLE_ROLLUP_AGGREGATES'], 'false')
        self.assertEqual(model['ingestion-worker']['ENABLE_ROLLUP_AGGREGATES'], 'true')
