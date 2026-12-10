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
from unittest.mock import Mock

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
