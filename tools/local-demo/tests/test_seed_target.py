import argparse
import base64
import http.server
import json
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.request
from pathlib import Path
from unittest.mock import Mock, patch

TOOLS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(TOOLS))
import demo_http
import demo


class SeedTargetTests(unittest.TestCase):
    def test_seed_exposes_deployment_options(self):
        result = subprocess.run(['bash', str(TOOLS / 'demo.sh'), 'seed', '--help'],
                                capture_output=True, text=True, check=True)
        for option in ('--origin', '--compose-project', '--identity-dir', '--demo-dir', '--connect-host', '--confirm-demo'):
            self.assertIn(option, result.stdout)

    def test_partial_remote_target_is_rejected_before_loading_local_configuration(self):
        result = subprocess.run(['bash', str(TOOLS / 'demo.sh'), 'seed', '--origin', 'http://203.0.113.1:8088'],
                                capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('requires --origin, --compose-project and --confirm-demo', result.stderr)

    def test_deployment_history_requires_an_explicit_workload_and_url_file(self):
        result = subprocess.run(['bash', str(TOOLS / 'demo.sh'), 'history', '--origin', 'https://demo.example.test',
                                 '--compose-project', 'fraud-ec2', '--confirm-demo'], capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('EC2 history requires explicit --days, --scale and --database-url-file', result.stderr)

    def test_deployment_rejects_existing_tenant_before_writes(self):
        with tempfile.TemporaryDirectory() as directory:
            admin = Mock(return_value={'tenants': [{'external_key': 'starter', 'id': 'existing'}]})
            cfg = Mock(spec=demo.Config)
            cfg.demo_dir = Path(directory)
            cfg.project = 'fraud-ec2'
            cfg.origin = 'https://example.test'
            cfg.tenants = []
            cfg.admin = admin
            with self.assertRaisesRegex(demo_http.DemoError, 'refusing to seed existing tenant starter'):
                demo.seed(cfg, argparse.Namespace())
            admin.assert_called_once_with('GET', '/v1/tenants')
            self.assertFalse((Path(directory) / 'state.json').exists())

    def test_history_rejects_foreign_seed_state_before_any_api_call(self):
        with tempfile.TemporaryDirectory() as directory:
            cfg = Mock(spec=demo.Config)
            cfg.demo_dir = Path(directory)
            cfg.project = 'fraud-ec2'
            cfg.origin = 'https://demo.example.test'
            (cfg.demo_dir / 'state.json').write_text(json.dumps({
                'seeded_at': '2026-01-01T00:00:00+00:00',
                'target': {'origin': 'https://other.example.test', 'project': cfg.project},
            }))
            with self.assertRaisesRegex(demo_http.DemoError, 'completed seed state for this EC2 origin'):
                demo.history(cfg, argparse.Namespace(database_url_file=Path('fixture.url')))
            cfg.admin.assert_not_called()

    def test_history_polls_rds_then_waits_for_entity_and_peer_profile_refresh(self):
        spec = next(s for s in demo.specs.tenants(demo.novelty.MIN_LOOKBACK) if s.slug == 'wallet-api')
        tenant = '665f347f-43d8-4118-9c80-919e1349f937'
        state = {'tenants': {spec.slug: {'tenant_id': tenant}}}
        cfg = Mock(spec=demo.Config)
        cfg.users.return_value = [('admin.wallet@demo.local', 'Admin', 'tenant_admin')]
        url = Path('fixture.url')
        profiles = [
            {'profile': {'name': p['name'], 'scope': scope, 'last_refreshed_at': '9999-01-01T00:00:00Z'},
             'rollup': {'status': 'ready'}}
            for p in spec.profiles
            for scope in (('entity', 'peer_group') if p.get('segment_field') else ('entity',))
        ]
        only_entity = [p for p in profiles if p['profile']['scope'] == 'entity']
        cfg.session.return_value.call.side_effect = [{'definitions': only_entity}, {'definitions': profiles}]
        with (patch.object(demo, 'rds_rollup_pending', side_effect=[True, False]) as pending,
              patch.object(demo, 'psql') as local,
              patch.object(demo.time, 'sleep')):
            demo.wait_profiles_refreshed(cfg, state, spec, url)
        self.assertEqual(pending.call_count, 2)
        pending.assert_called_with(url, tenant)
        self.assertEqual(cfg.session.return_value.call.call_count, 2)
        local.assert_not_called()

    def test_deployment_signer_uses_requested_identity(self):
        with tempfile.TemporaryDirectory() as directory:
            identity = Path(directory)
            (identity / 'platform-admin-cli.env').write_text('PLATFORM_AUTH_SIGNING_KEY_ID=deployment-test-key\n')
            subprocess.run(['node', '-e',
                            'const {privateKey} = require("node:crypto").generateKeyPairSync("rsa", {modulusLength:2048});'
                            'require("node:fs").writeFileSync(process.argv[1], privateKey.export({type:"pkcs8",format:"pem"}));',
                            str(identity / 'platform-admin-cli-private.pem')], check=True)
            for tenant in (None, '8d84eea9-9b2d-46cb-b2c2-4b2a2e1c6e31'):
                header, payload, signature = demo_http.admin_bearer(tenant, identity_dir=identity).split('.')
                self.assertEqual(json.loads(base64.urlsafe_b64decode(header + '==='))['kid'], 'deployment-test-key')
                claims = json.loads(base64.urlsafe_b64decode(payload + '==='))
                self.assertEqual(claims['tenant_id'], tenant or '00000000-0000-0000-0000-000000000000')
                self.assertEqual(claims['capabilities'], ['tenants:provision'])
                self.assertTrue(signature)

    def test_private_http_transport_preserves_public_host(self):
        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(200)
                self.end_headers()
                self.wfile.write(self.headers['Host'].encode())

            def log_message(self, format, *args):
                pass

        with http.server.HTTPServer(('127.0.0.1', 0), Handler) as server:
            worker = threading.Thread(target=server.serve_forever)
            worker.start()
            try:
                host = f'203.0.113.1:{server.server_port}'
                handler = demo_http.PrivateHttpConnection(f'http://{host}', '127.0.0.1')
                opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), handler)
                status, _, body = demo_http.raw_request(opener, 'GET', f'http://{host}/login')
                self.assertEqual((status, body), (200, host.encode()))
            finally:
                server.shutdown()
                worker.join()
