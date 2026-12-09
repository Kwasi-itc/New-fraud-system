#!/usr/bin/env python3
"""Run one tenant's adaptation review, manually or from a host scheduler."""
from __future__ import annotations

import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from uuid import UUID

ROOT = Path(__file__).resolve().parent
ENVIRONMENT_KEYS = {
    'DATABASE_URL', 'DATA_MODEL_SERVICE_URL', 'PLATFORM_AUTH_SERVICE_ID',
    'PLATFORM_AUTH_SIGNING_KEY_FILE', 'PLATFORM_AUTH_SIGNING_KEY_ID',
    'CODEX_API_KEY', 'AGGREGATE_PUSHDOWN_MODE', 'AGGREGATE_PUSHDOWN_AGGREGATES',
    # Model providers (docs/AI_ASSIST_MODEL_PROVIDERS.md). Prefer
    # openrouter.api_key_file and instance/task roles over inline secrets.
    'OPENROUTER_API_KEY', 'AWS_REGION', 'AWS_DEFAULT_REGION', 'AWS_PROFILE', 'AWS_CONFIG_FILE',
    'AWS_SHARED_CREDENTIALS_FILE', 'AWS_ACCESS_KEY_ID', 'AWS_SECRET_ACCESS_KEY', 'AWS_SESSION_TOKEN',
    'AWS_ROLE_ARN', 'AWS_WEB_IDENTITY_TOKEN_FILE', 'AWS_ROLE_SESSION_NAME',
}
REQUIRED_ENVIRONMENT = (
    'DATABASE_URL', 'DATA_MODEL_SERVICE_URL', 'PLATFORM_AUTH_SERVICE_ID',
    'PLATFORM_AUTH_SIGNING_KEY_FILE', 'PLATFORM_AUTH_SIGNING_KEY_ID',
)


class SetupError(Exception):
    """Safe operator-facing error; never include environment values."""


def tenant_id(value):
    try:
        tenant = UUID(value)
    except ValueError as error:
        raise argparse.ArgumentTypeError('tenant_id must be a UUID') from error
    if not tenant.int:
        raise argparse.ArgumentTypeError('tenant_id must be a nonzero UUID')
    return str(tenant)


def start_hour(value):
    try:
        stamp = datetime.fromisoformat(value)
    except ValueError as error:
        raise argparse.ArgumentTypeError('start-at must be an ISO timestamp with timezone') from error
    if stamp.tzinfo is None:
        raise argparse.ArgumentTypeError('start-at requires an explicit timezone')
    stamp = stamp.astimezone(timezone.utc)
    if stamp.minute or stamp.second or stamp.microsecond:
        raise argparse.ArgumentTypeError('start-at must identify an exact UTC hour')
    return stamp.isoformat()


def load_environment(path, inherited):
    environment = dict(inherited)
    if path is not None:
        if not path.is_file():
            raise SetupError('Environment JSON file does not exist.')
        try:
            values = json.loads(path.read_text(encoding='utf-8-sig'))
        except (ValueError, OSError) as error:
            raise SetupError('Environment file must be readable UTF-8 JSON.') from error
        if not isinstance(values, dict) or any(
            key not in ENVIRONMENT_KEYS or not isinstance(value, str) or '\x00' in value
            for key, value in values.items()
        ):
            raise SetupError('Environment JSON must contain supported variable names and string values only.')
        # An explicitly selected deployment file overrides ambient service values.
        environment.update(values)
    environment.setdefault('PLATFORM_AUTH_SERVICE_ID', 'adaptation-review')
    missing = [key for key in REQUIRED_ENVIRONMENT if not environment.get(key, '').strip()]
    if missing:
        raise SetupError('Missing environment variables: ' + ', '.join(missing))
    if not Path(environment['PLATFORM_AUTH_SIGNING_KEY_FILE']).is_absolute():
        raise SetupError('PLATFORM_AUTH_SIGNING_KEY_FILE must be an absolute path.')
    if not Path(environment['PLATFORM_AUTH_SIGNING_KEY_FILE']).is_file():
        raise SetupError('The configured platform signing-key file does not exist.')
    return environment


def choose_python(explicit, root=ROOT):
    if explicit:
        resolved = shutil.which(explicit)
        if resolved is None:
            candidate = Path(os.path.abspath(explicit))
            if not candidate.is_file():
                raise SetupError('The selected Python executable does not exist.')
            return str(candidate)
        return os.path.abspath(resolved)
    venv = root / '.venv' / ('Scripts/python.exe' if os.name == 'nt' else 'bin/python')
    return str(venv if venv.is_file() else Path(os.path.abspath(sys.executable)))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('tenant_id', type=tenant_id, nargs='?', help='tenant UUID whose eligible hourly windows should be reviewed')
    parser.add_argument('--service', action='store_true', help='run the managed scheduler for all due active tenants')
    parser.add_argument('--service-config', type=Path, help='scheduler JSON; defaults to ADAPTATION_SERVICE_CONFIG or adjacent service.local.json when present')
    parser.add_argument('--once', action='store_true', help='with --service, run one bounded sweep and exit')
    parser.add_argument('--config', type=Path, help='worker JSON; defaults to ADAPTATION_CONFIG or adjacent config.local.json')
    parser.add_argument('--env-file', type=Path, help='JSON environment values; defaults to ADAPTATION_ENV_FILE or adjacent env.local.json when present')
    parser.add_argument('--python', help='Python executable; defaults to adjacent .venv or the interpreter running this script')
    parser.add_argument('--collect-only', action='store_true', help='collect evidence without model calls or review-checkpoint advancement')
    parser.add_argument('--start-at', type=start_hour, help='initial UTC hour, used only before the first completed checkpoint')
    parser.add_argument('--check', action='store_true', help='check local setup without database/model-service/model-provider calls')
    args = parser.parse_args(argv)
    if args.service == bool(args.tenant_id):
        parser.error('provide a tenant UUID or --service')
    if not args.service and (args.service_config or args.once):
        parser.error('--service-config and --once require --service')
    if args.service and args.start_at:
        parser.error('--start-at is reserved for deliberate single-tenant history collection')
    try:
        config_path = (args.config or Path(os.environ.get('ADAPTATION_CONFIG') or ROOT / 'config.local.json')).resolve()
        if not config_path.is_file():
            raise SetupError('Worker config is missing. Copy config.example.json to config.local.json and configure the runtime paths.')
        from adaptation_review.config import Config
        try:
            config = Config.load(config_path)
        except (ValueError, TypeError, OSError) as error:
            raise SetupError('Worker config is invalid; check its JSON, required settings, absolute paths and budgets.') from error
        service_path, service_settings = None, None
        if args.service:
            from adaptation_review.service import ServiceConfig
            service_path = args.service_config
            if service_path is None and os.environ.get('ADAPTATION_SERVICE_CONFIG'):
                service_path = Path(os.environ['ADAPTATION_SERVICE_CONFIG'])
            if service_path is None and (ROOT / 'service.local.json').is_file():
                service_path = ROOT / 'service.local.json'
            try:
                service_path = service_path.resolve() if service_path else None
                service_settings = ServiceConfig.load(service_path)
            except (ValueError, TypeError, OSError) as error:
                raise SetupError('Scheduler config is invalid; check service.example.json for supported settings.') from error
        env_path = args.env_file
        if env_path is None and os.environ.get('ADAPTATION_ENV_FILE'):
            env_path = Path(os.environ['ADAPTATION_ENV_FILE'])
        if env_path is None and (ROOT / 'env.local.json').is_file():
            env_path = ROOT / 'env.local.json'
        environment = load_environment(env_path.resolve() if env_path is not None else None, os.environ)
        commands = [('contract_command', config.contract_command)]
        uses_codex = not args.collect_only and config.provider == 'codex_cli'
        if uses_codex:
            commands.append(('codex_command', config.codex_command))
        for name, command in commands:
            if not Path(command[0]).is_file() or (os.name != 'nt' and not os.access(command[0], os.X_OK)):
                raise SetupError(name + ' does not identify an executable file.')
        if uses_codex and not Path(config.codex_home).is_dir():
            raise SetupError('The configured codex_home directory does not exist; provision automation authentication there.')
        executable = choose_python(args.python)
        # Capture diagnostics so interpreter startup cannot print environment values.
        dependencies = subprocess.run(
            [executable, '-c', 'import sys; assert sys.version_info >= (3,11); import psycopg, jsonschema' + ('; import psutil' if args.service else '')
             + ('; import boto3' if config.provider == 'bedrock' and not args.collect_only else '')],
            cwd=ROOT, env=environment, stdin=subprocess.DEVNULL, capture_output=True, timeout=20, check=False,
        )
        if dependencies.returncode:
            raise SetupError('Selected Python needs version 3.11+ and requirements.txt installed'
                             + (' plus requirements-bedrock.txt for provider bedrock' if config.provider == 'bedrock' else '')
                             + '; choose --python or provision the adjacent .venv.')
        command = [executable, '-u', '-m', 'adaptation_review.service' if args.service else 'adaptation_review', '--config', str(config_path)]
        if args.service:
            if service_path:
                command.extend(['--service-config', str(service_path)])
            if args.once:
                command.append('--once')
        else:
            command.extend(['--tenant', args.tenant_id])
        if args.collect_only:
            command.append('--collect-only')
        if args.start_at:
            command.extend(['--start-at', args.start_at])
        if args.check:
            result = {'status': 'ready', 'tenant_id': args.tenant_id, 'mode': 'service' if args.service else 'collect_only' if args.collect_only else 'review',
                      'config': str(config_path), 'python': executable, 'artifact_directory': config.artifact_directory}
            if service_settings:
                from dataclasses import asdict
                result['schedule'] = asdict(service_settings)
            print(json.dumps(result))
            return 0
        # Keep the worker's status JSON, structured progress and exit code intact.
        if args.service and os.name != 'nt':
            # A managed service must receive the supervisor's signals directly.
            os.chdir(ROOT)
            os.execve(executable, command, environment)
        return subprocess.run(command, cwd=ROOT, env=environment, stdin=subprocess.DEVNULL, check=False).returncode
    except SetupError as error:
        print(json.dumps({'status': 'setup_failed', 'message': str(error)}), file=sys.stderr)
        return 1
    except (OSError, subprocess.SubprocessError):
        print(json.dumps({'status': 'launcher_failed', 'message': 'Could not start the configured Python runtime; check the executable and local permissions.'}), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130


if __name__ == '__main__':
    sys.exit(main())
