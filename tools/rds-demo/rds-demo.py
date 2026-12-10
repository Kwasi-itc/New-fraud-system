#!/usr/bin/env python3
"""Read-only counterparts to the local demo's PostgreSQL status checks."""

import argparse
from contextlib import contextmanager
import getpass
import json
import math
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import time
import uuid
from urllib.parse import parse_qsl, unquote, urlsplit

PENDING = """EXISTS (
    SELECT 1 FROM core_ingestion.rollup_pending_deltas_v1
    WHERE tenant_id = :'tenant_id'::uuid
)"""
STATUS = f"""SELECT json_build_object(
    'last_decision_at', (SELECT created_at FROM core.decisions
        WHERE tenant_id = :'tenant_id'::uuid ORDER BY created_at DESC LIMIT 1),
    'pending_rollup_deltas', {PENDING}
);"""


class CheckError(Exception):
    pass


def positive_seconds(value):
    number = float(value)
    if not math.isfinite(number) or number <= 0:
        raise argparse.ArgumentTypeError('must be a finite positive duration')
    return number


def load_deployment_url(parser: argparse.ArgumentParser, args: argparse.Namespace) -> None:
    try:
        file = args.database_url_file
        if not file.is_file() or file.stat().st_mode & 0o077:
            parser.error('--database-url-file must be a regular owner-only file')
        dsn = file.read_text(encoding='utf-8').removesuffix('\n')
        uri = urlsplit(dsn)
        query = parse_qsl(uri.query, strict_parsing=True, errors='strict')
        options = dict(query)
        if (uri.scheme not in {'postgres', 'postgresql'} or uri.fragment or any(c.isspace() for c in dsn)
                or re.search(r'%(?![a-fA-F0-9]{2})', dsn) or len(options) != len(query)
                or set(options) - {'sslmode', 'sslrootcert', 'connect_timeout', 'pool_min_conns', 'pool_max_conns'}
                or options.get('sslmode', 'verify-full') != 'verify-full' or not options.get('sslrootcert')):
            raise ValueError
        args.host, args.port = uri.hostname or '', 5432 if uri.port is None else uri.port
        args.database = unquote(uri.path.removeprefix('/'), errors='strict')
        args.user = unquote(uri.username or '', errors='strict')
        args.password = unquote(uri.password or '', errors='strict')
        if not all(re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]{0,62}', value) for value in (args.user, args.database)):
            raise ValueError
        args.ssl_root_cert = Path(options['sslrootcert'])
        args.pgpass_file, args.prompt_password = None, False
    except (OSError, ValueError):
        parser.error('use a valid owner-only RDS database URL with a CA bundle and verified TLS')
    try:
        target = args.target_file.read_text(encoding='utf-8').strip()
    except (OSError, UnicodeError):
        parser.error('could not read the deployment RDS target; use an existing RDS deployment')
    if target != f'{args.host}:{args.port}/{args.database}':
        parser.error('database URL does not match the deployment RDS target')


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='command', required=True)
    for name, description in [('status', 'Show last decision and pending rollup state'),
                              ('wait-rollups', 'Wait until the tenant has no pending rollup deltas')]:
        command = sub.add_parser(name, help=description)
        command.add_argument('--host', required=True, help='RDS endpoint hostname, without a scheme or port')
        command.add_argument('--port', type=int, default=5432)
        command.add_argument('--database', required=True)
        command.add_argument('--user', required=True)
        command.add_argument('--tenant-id', required=True)
        command.add_argument('--ssl-root-cert', required=True, type=Path, help='CA bundle for TLS verify-full')
        auth = command.add_mutually_exclusive_group(required=True)
        auth.add_argument('--pgpass-file', type=Path, help='libpq password file with owner-only permissions')
        auth.add_argument('--prompt-password', action='store_true')
        auth.add_argument('--password', help='DB password or token; visible in command arguments, avoid on shared hosts')
        if name == 'wait-rollups':
            command.add_argument('--timeout', type=positive_seconds, default=120.)
            command.add_argument('--interval', type=positive_seconds, default=2.)
    backlog = sub.add_parser('rollup-backlog', help='Check one tenant on the recorded EC2 RDS target')
    backlog.add_argument('--database-url-file', required=True, type=Path)
    backlog.add_argument('--target-file', required=True, type=Path)
    backlog.add_argument('--tenant-id', required=True)
    args = parser.parse_args(argv)
    if args.command == 'rollup-backlog':
        load_deployment_url(parser, args)
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9.-]{0,252}', args.host) or not 1 <= args.port <= 65535:
        parser.error('provide a single hostname and a port from 1 to 65535')
    try:
        args.tenant_id = str(uuid.UUID(args.tenant_id))
    except ValueError:
        parser.error('--tenant-id must be a UUID')
    for value in (args.database, args.user, args.password):
        if value is not None and (not value or any(char in value for char in '\r\n\0')):
            parser.error('database, user and password must be nonempty single-line values')
    if not args.ssl_root_cert.is_file():
        parser.error('--ssl-root-cert must point to a CA bundle file')
    if args.prompt_password and not sys.stdin.isatty():
        parser.error('--prompt-password requires an interactive terminal')
    if args.pgpass_file is not None:
        try:
            mode = args.pgpass_file.stat().st_mode
        except OSError:
            parser.error('--pgpass-file could not be read')
        if not stat.S_ISREG(mode) or mode & 0o077:
            parser.error('--pgpass-file must be a regular file with owner-only permissions (chmod 600)')
    return args


@contextmanager
def password_file(args):
    if args.pgpass_file is not None:
        yield args.pgpass_file.resolve()
        return
    password = getpass.getpass('Database password: ') if args.prompt_password else args.password
    if not password or any(char in password for char in '\r\n\0'):
        raise CheckError('Database password must be a nonempty single-line value.')
    fields = (args.host, str(args.port), args.database, args.user, password)
    with tempfile.NamedTemporaryFile(mode='w', encoding='utf-8', prefix='rds-demo-') as handle:
        handle.write(':'.join(part.replace('\\', '\\\\').replace(':', '\\:') for part in fields) + '\n')
        handle.flush()
        yield handle.name


def query(args, passfile, statement, timeout=12.):
    env = {key: value for key, value in os.environ.items() if not key.startswith('PG')}
    env.update(PGHOST=args.host, PGPORT=str(args.port), PGDATABASE=args.database, PGUSER=args.user,
               PGSSLMODE='verify-full', PGSSLROOTCERT=str(args.ssl_root_cert.resolve()),
               PGPASSFILE=str(passfile), PGCONNECT_TIMEOUT='5', PGAPPNAME='rds-demo-check',
               PGGSSENCMODE='disable')
    sql = f"BEGIN READ ONLY;\nSET LOCAL statement_timeout = '5s';\nSET LOCAL lock_timeout = '1s';\nSET LOCAL TIME ZONE 'UTC';\n{statement}\nCOMMIT;\n"
    try:
        result = subprocess.run(['psql', '-X', '-w', '-qAt', '-v', 'ON_ERROR_STOP=1',
                                 '-v', f'tenant_id={args.tenant_id}', '-f', '-'],
                                input=sql, env=env, text=True, capture_output=True, timeout=timeout)
    except FileNotFoundError:
        raise CheckError('Install the PostgreSQL psql client and add it to PATH.') from None
    except subprocess.TimeoutExpired:
        raise CheckError('Database check exceeded its time limit.') from None
    if result.returncode:
        raise CheckError('Database check failed; verify endpoint, CA, credentials, schema and SELECT grants.')
    try:
        return json.loads(result.stdout)
    except ValueError:
        raise CheckError('Database check returned an unexpected result.') from None


def main(argv=None):
    args = parse_args(argv)
    try:
        with password_file(args) as passfile:
            if args.command == 'status':
                result = query(args, passfile, STATUS)
                if not isinstance(result, dict) or type(result.get('pending_rollup_deltas')) is not bool:
                    raise CheckError('Database check returned an invalid status.')
            elif args.command == 'rollup-backlog':
                pending = query(args, passfile, f'SELECT ({PENDING})::text;')
                if type(pending) is not bool:
                    raise CheckError('Database check returned an invalid backlog state.')
                result = {'pending_rollup_deltas': pending}
            else:
                deadline = time.monotonic() + args.timeout
                pending = True
                while (remaining := deadline - time.monotonic()) > 0:
                    try:
                        pending = query(args, passfile, f'SELECT ({PENDING})::text;', min(remaining, 12.))
                    except CheckError:
                        if time.monotonic() >= deadline:
                            break
                        raise
                    if pending is False:
                        break
                    if pending is not True:
                        raise CheckError('Database check returned an invalid backlog state.')
                    time.sleep(max(0., min(args.interval, deadline - time.monotonic())))
                if pending is not False:
                    print('Timeout: rollup deltas may still be pending.', file=sys.stderr)
                    return 2
                result = {'pending_rollup_deltas': False}
        print(json.dumps({'tenant_id': args.tenant_id, **result}, sort_keys=True))
        return 0
    except (CheckError, OSError, EOFError) as exc:
        print(str(exc) if isinstance(exc, CheckError) else 'Could not read credentials or start the database client.', file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
