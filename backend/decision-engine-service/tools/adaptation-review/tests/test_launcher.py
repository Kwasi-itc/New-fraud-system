"""Launcher contract checks; no application database or model is contacted."""
from contextlib import redirect_stderr, redirect_stdout
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
from uuid import uuid4

SPEC = importlib.util.spec_from_file_location('review_launcher', Path(__file__).resolve().parents[1] / 'run_review.py')
launcher = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(launcher)


class LauncherTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(prefix='adaptation launcher ')
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.tenant = str(uuid4())
        self.key = self.root / 'signer.pem'
        self.key.write_text('fixture; never read by launcher', encoding='utf-8')
        self.home = self.root / 'codex home'
        self.home.mkdir()
        self.config = self.root / 'review config.json'
        self.config.write_text(json.dumps({
            'contract_command': [sys.executable], 'codex_command': [sys.executable],
            'codex_home': str(self.home), 'artifact_directory': str(self.root / 'artifacts'),
        }), encoding='utf-8')
        self.environment = {
            'DATABASE_URL': 'postgresql://fixture:private-password@invalid.example/test',
            'DATA_MODEL_SERVICE_URL': 'http://invalid.example',
            'PLATFORM_AUTH_SIGNING_KEY_FILE': str(self.key),
            'PLATFORM_AUTH_SIGNING_KEY_ID': 'fixture-key',
        }

    def invoke(self, arguments, results=None):
        out, err = io.StringIO(), io.StringIO()
        with patch.dict(os.environ, self.environment, clear=True), patch.object(launcher.subprocess, 'run', side_effect=results or [subprocess.CompletedProcess([], 0)]) as run:
            with redirect_stdout(out), redirect_stderr(err):
                code = launcher.main([self.tenant, '--config', str(self.config), '--python', sys.executable, *arguments])
        self.assertNotIn('private-password', out.getvalue()+err.getvalue())
        return code, out.getvalue(), err.getvalue(), run

    def test_check_validates_setup_without_starting_worker(self):
        code, out, _, run = self.invoke(['--check'])
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['status'], 'ready')
        self.assertEqual(run.call_count, 1)
        self.assertEqual(run.call_args.args[0][1], '-c')
        self.assertFalse((self.root/'artifacts').exists())

    def test_job_preserves_tenant_modes_arguments_and_busy_exit(self):
        code, _, _, run = self.invoke(['--collect-only', '--start-at', '2026-11-30T12:00:00Z'],
                                     [subprocess.CompletedProcess([], 0), subprocess.CompletedProcess([], 2)])
        self.assertEqual(code, 2)
        args = run.call_args.args[0]
        self.assertEqual(args[args.index('--tenant')+1], self.tenant)
        self.assertIn('--collect-only', args)
        self.assertEqual(args[args.index('--start-at')+1], '2026-11-30T12:00:00+00:00')
        self.assertEqual(run.call_args.kwargs['cwd'], launcher.ROOT)
        self.assertEqual(run.call_args.kwargs['env']['PLATFORM_AUTH_SERVICE_ID'], 'adaptation-review')

    def test_selected_environment_file_overrides_ambient_destination(self):
        env = self.root/'deployment env.json'
        env.write_text(json.dumps({'DATABASE_URL': 'postgresql://selected.example/test'}), encoding='utf-8-sig')
        code, _, _, run = self.invoke(['--env-file', str(env), '--check'])
        self.assertEqual(code, 0)
        self.assertEqual(run.call_args.kwargs['env']['DATABASE_URL'], 'postgresql://selected.example/test')

    def test_missing_or_unsupported_environment_file_stops_before_subprocess(self):
        code, _, _, run = self.invoke(['--env-file', str(self.root/'missing.json')])
        self.assertEqual(code, 1)
        run.assert_not_called()
        bad = self.root/'bad.json'
        bad.write_text(json.dumps({'PATH': 'unexpected-path-override'}), encoding='utf-8')
        code, _, _, run = self.invoke(['--env-file', str(bad)])
        self.assertEqual(code, 1)
        run.assert_not_called()

    def test_missing_dependencies_never_starts_worker_or_prints_diagnostics(self):
        failed = subprocess.CompletedProcess([], 1, stdout=b'', stderr=b'private-password')
        code, _, err, run = self.invoke([], [failed])
        self.assertEqual(code, 1)
        self.assertIn('requirements.txt', err)
        self.assertEqual(run.call_count, 1)

    def test_collect_only_does_not_require_codex_installation(self):
        value = json.loads(self.config.read_text(encoding='utf-8'))
        value['codex_command'] = [str(self.root/'missing-codex')]
        value['codex_home'] = str(self.root/'missing-home')
        self.config.write_text(json.dumps(value), encoding='utf-8')
        self.assertEqual(self.invoke(['--collect-only', '--check'])[0], 0)
        self.assertEqual(self.invoke(['--check'])[0], 1)

    def test_http_providers_need_no_codex_and_bedrock_checks_boto3(self):
        for provider, settings in (('openrouter', {'model': 'vendor/model'}), ('bedrock', {'model_id': 'vendor.model-v1:0'})):
            self.config.write_text(json.dumps({'contract_command': [sys.executable], 'artifact_directory': str(self.root/'artifacts'),
                                               'provider': provider, provider: settings}), encoding='utf-8')
            env = self.root/'provider env.json'
            env.write_text(json.dumps({'OPENROUTER_API_KEY': 'fixture-key', 'AWS_REGION': 'us-east-1'}), encoding='utf-8')
            code, _, _, run = self.invoke(['--env-file', str(env), '--check'])
            self.assertEqual(code, 0, provider)
            self.assertEqual('import boto3' in run.call_args.args[0][2], provider == 'bedrock')
            failed = subprocess.CompletedProcess([], 1, stdout=b'', stderr=b'')
            if provider == 'bedrock':
                self.assertIn('requirements-bedrock.txt', self.invoke(['--check'], [failed])[2])

    def test_explicit_python_path_does_not_resolve_away_virtualenv_symlinks(self):
        selected = str(self.root/'virtualenv'/'bin'/'python')
        with patch.object(launcher.shutil, 'which', return_value=selected):
            self.assertEqual(launcher.choose_python(selected), selected)

    def test_service_check_has_schedule_and_does_not_start_scheduler(self):
        out = io.StringIO()
        with patch.dict(os.environ, self.environment, clear=True), \
             patch.object(launcher.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0)) as run, redirect_stdout(out):
            code = launcher.main(['--service', '--check', '--config', str(self.config), '--python', sys.executable])
        self.assertEqual(code, 0)
        self.assertEqual(run.call_count, 1)
        self.assertIn('import psutil', run.call_args.args[0][-1])
        value = json.loads(out.getvalue())
        self.assertEqual(value['mode'], 'service')
        self.assertEqual(value['schedule']['schedule_interval_minutes'], 60)
        self.assertEqual(value['schedule']['max_concurrent_tenants'], 1)

    def test_service_flags_do_not_allow_accidental_mass_history_bootstrap(self):
        for arguments in ([], ['--service', self.tenant], ['--once', self.tenant],
                          ['--service', '--start-at', '2026-12-01T00:00:00Z']):
            with self.subTest(arguments=arguments), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as raised:
                launcher.main(arguments)
            self.assertEqual(raised.exception.code, 2)

    def test_cli_is_usable_from_another_directory_and_rejects_invalid_tenant(self):
        script = str(launcher.ROOT/'run_review.py')
        result = subprocess.run([sys.executable, script, '--help'], cwd=self.root, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0)
        self.assertIn('tenant_id', result.stdout)
        result = subprocess.run([sys.executable, script, '00000000-0000-0000-0000-000000000000'], cwd=self.root, capture_output=True, text=True)
        self.assertEqual(result.returncode, 2)
        self.assertIn('nonzero UUID', result.stderr)


if __name__ == '__main__':
    unittest.main()
