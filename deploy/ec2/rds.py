#!/usr/bin/env python3
"""Run the existing EC2 deployment against an external PostgreSQL database."""

import argparse
import json
import os
from pathlib import Path
import re
import sys
from typing import NoReturn
from urllib.parse import parse_qsl, quote, unquote, urlencode, urlsplit

CA_IN_CONTAINER = '/run/secrets/rds-ca.pem'
KEYCLOAK_ROLE = 'fraud_keycloak'
ALLOWED_SETTINGS = {'sslmode', 'sslrootcert', 'connect_timeout', 'pool_max_conns', 'pool_min_conns'}


class Parser(argparse.ArgumentParser):
    def error(self, message: str) -> NoReturn:
        super().error(re.sub(r'postgres(?:ql)?://\S+', '[redacted database URL]', message, flags=re.I))


def read_private_url(parser: Parser, file: Path) -> str:
    try:
        if not file.is_file() or file.stat().st_mode & 0o077:
            parser.error('database URL files must be regular files with owner-only permissions')
        return file.read_text(encoding='utf-8').removesuffix('\n')
    except (OSError, UnicodeError):
        parser.error('could not read the database URL file')


def connection(parser: Parser, dsn: str, *, require_ca: bool):
    try:
        if any(c.isspace() or ord(c) < 32 for c in dsn) or re.search(r'%(?![0-9a-fA-F]{2})', dsn):
            raise ValueError
        uri = urlsplit(dsn)
        settings_list = parse_qsl(uri.query, strict_parsing=True, keep_blank_values=True, errors='strict')
        settings = dict(settings_list)
        host = uri.hostname or ''
        port = 5432 if uri.port is None else uri.port
        user = unquote(uri.username or '', errors='strict')
        password = unquote(uri.password or '', errors='strict')
        database = unquote(uri.path.removeprefix('/'), errors='strict')
        if uri.scheme not in {'postgres', 'postgresql'} or uri.fragment or not 1 <= port <= 65535:
            raise ValueError
        if len(settings) != len(settings_list) or set(settings) - ALLOWED_SETTINGS:
            parser.error('database URL parameters must be unique and limited to TLS, connect_timeout and pool sizing')
    except (ValueError, UnicodeError):
        parser.error('supply a valid PostgreSQL URI')
    labels = host.split('.')
    if len(host) > 253 or len(labels) < 2 or host.endswith('.localhost') or all(x.isdigit() for x in labels) or not all(re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', x) for x in labels):
        parser.error('the database URL must use a single DNS endpoint')
    if not all(re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]{0,62}', x) for x in (user, database)) or not password or any(c in password for c in '\r\n\0'):
        parser.error('the database URL must specify a database, role and nonempty password')
    if settings.pop('sslmode', 'verify-full') != 'verify-full':
        parser.error('only sslmode=verify-full is allowed')
    ca = settings.pop('sslrootcert', '')
    if require_ca and (not ca or any(c in ca for c in '\r\n\0') or not Path(ca).is_file()):
        parser.error('the database URL must include sslrootcert pointing to a readable CA bundle on the Docker host')
    for key, value in settings.items():
        if not value.isascii() or not value.isdecimal() or len(value) > 6:
            parser.error(f'{key} must be a nonnegative integer')
    if user == KEYCLOAK_ROLE:
        parser.error('use a separate application or trainer role, not the managed Keycloak role')
    return host, port, database, user, password, ca, settings


def main():
    parser = Parser(description=__doc__)
    parser.add_argument('action', choices=['check', 'up', 'verify', 'status', 'stop', 'auth-admin'])
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument('--database-url', help='PostgreSQL URI with sslrootcert; may expose its password in argv')
    source.add_argument('--database-url-file', type=Path, help='Owner-only file containing the PostgreSQL URI')
    parser.add_argument('--reporting-database-url-file', type=Path, help='Read-only URI on the physical reporting replica')
    parser.add_argument('--reporting-connection-budget', type=int, help='Total usable reader connections allocated to Decision APIs')
    parser.add_argument('--trainer-database-url-file', type=Path, help='Optional read-only trainer URI on the same database')
    parser.add_argument('--with-mailpit', action='store_true', help='Enable loopback-only test email capture')
    parser.add_argument('--ai-assist-config-dir', type=Path, help='Enable AI Assist with this directory’s config.json and service.json')
    parser.add_argument('--skip-build', action='store_true')
    parser.add_argument('--auth-v9-cutover', action='store_true', help='Allow the one-time legacy Auth interruption')
    argv = sys.argv[1:]
    admin_args = []
    if '--' in argv:
        boundary = argv.index('--')
        argv, admin_args = argv[:boundary], argv[boundary + 1:]
    args = parser.parse_args(argv)
    if bool(admin_args) != (args.action == 'auth-admin'):
        parser.error('auth-admin requires its arguments after --; other commands do not accept them')
    if args.action != 'up' and args.skip_build:
        parser.error('--skip-build is only for up')
    if args.action != 'up' and args.auth_v9_cutover:
        parser.error('--auth-v9-cutover is only for up')

    dsn = args.database_url if args.database_url is not None else read_private_url(parser, args.database_url_file)
    host, port, database, user, password, ca, settings = connection(parser, dsn, require_ca=True)
    address = f'{host}:{port}/{database}'

    def db_url(role, secret, params, endpoint=address):
        query = urlencode({'connect_timeout': '8', **params, 'sslmode': 'verify-full', 'sslrootcert': CA_IN_CONTAINER})
        return f'postgres://{quote(role, safe="")}:{quote(secret, safe="")}@{endpoint}?{query}'

    env = dict(os.environ)
    env.update(FRAUD_RDS_MODE='1', FRAUD_RDS_HOST=host, FRAUD_RDS_PORT=str(port), FRAUD_RDS_DATABASE=database,
               FRAUD_RDS_USER=user, FRAUD_RDS_PASSWORD=password, FRAUD_RDS_CA_FILE=str(Path(ca).resolve()),
               FRAUD_RDS_KEYCLOAK_JDBC_URL=f'jdbc:postgresql://{address}?sslmode=verify-full&sslrootcert={CA_IN_CONTAINER}',
               EC2_DATABASE_URL=db_url(user, password, {'pool_max_conns': '4', 'pool_min_conns': '0', **settings}),
               EC2_MIGRATION_DATABASE_URL=db_url(user, password, {key: value for key, value in settings.items()
                                                                if not key.startswith('pool_')}))
    env.pop('ANOMALY_TRAINER_DATABASE_URL', None)
    env.update(FRAUD_REPORTING_URL='', FRAUD_REPORTING_MAX_CONNS='2')
    env.pop('EC2_REPORTING_CONNECTION_BUDGET', None)
    if args.reporting_database_url_file:
        if not args.reporting_connection_budget or args.reporting_connection_budget < 1:
            parser.error('specify a positive --reporting-connection-budget for the reader')
        reader = connection(parser, read_private_url(parser, args.reporting_database_url_file), require_ca=False)
        if (reader[0] == host or reader[2] != database or reader[3] == user or
                (reader[5] and Path(reader[5]).resolve() != Path(ca).resolve())):
            parser.error('reporting requires a distinct endpoint and role with the same database and CA')
        pool_limit = int(reader[6].get('pool_max_conns', '2'))
        if not pool_limit or set(reader[6]) - {'pool_max_conns'}:
            parser.error('only a positive pool_max_conns and TLS options are supported on the reader')
        env.update(FRAUD_REPORTING_URL=db_url(reader[3], reader[4], {}, f'{reader[0]}:{reader[1]}/{database}'),
                   FRAUD_REPORTING_MAX_CONNS=str(pool_limit),
                   EC2_REPORTING_CONNECTION_BUDGET=str(args.reporting_connection_budget))
    elif args.reporting_connection_budget is not None:
        parser.error('--reporting-connection-budget requires --reporting-database-url-file')
    env['FRAUD_RDS_TRAINER'] = '1' if args.trainer_database_url_file else '0'
    if args.trainer_database_url_file:
        trainer = connection(parser, read_private_url(parser, args.trainer_database_url_file), require_ca=False)
        if args.reporting_database_url_file and reader[3] == trainer[3]:
            parser.error('use distinct trainer and reporting roles')
        if trainer[:3] != (host, port, database) or trainer[3] == user or trainer[5] and Path(trainer[5]).resolve() != Path(ca).resolve():
            parser.error('the trainer must use the same database and CA with a distinct read-only role')
        env['ANOMALY_TRAINER_DATABASE_URL'] = db_url(trainer[3], trainer[4], trainer[6])
    env['FRAUD_RDS_MAILPIT'] = '1' if args.with_mailpit else '0'
    env['FRAUD_RDS_AI_ASSIST'] = '1' if args.ai_assist_config_dir else '0'
    if args.ai_assist_config_dir:
        directory = args.ai_assist_config_dir.resolve()
        if any(c in str(directory) for c in ':\r\n'):
            parser.error('AI Assist configuration path cannot contain colons or newlines')
        for name in ('config.json', 'service.json'):
            file = directory / name
            try:
                if file.is_symlink() or not file.is_file() or not isinstance(json.loads(file.read_text(encoding='utf-8')), dict):
                    raise ValueError
            except (OSError, ValueError):
                parser.error(f'AI Assist requires a regular {name} containing a JSON object')
        env['ADAPTATION_DEPLOYMENT_DIRECTORY'] = str(directory)
        env['ADAPTATION_PROVIDER_ENV_FILE'] = str(directory / 'provider.env')
        env['ADAPTATION_DATABASE_URL'] = env['EC2_MIGRATION_DATABASE_URL']
    runner = str(Path(__file__).with_name('run.sh').resolve())
    up_args = []
    if args.skip_build:
        up_args.append('--skip-build')
    if args.auth_v9_cutover:
        up_args.append('--auth-v9-cutover')
    os.execvpe('bash', ['bash', runner, args.action, *up_args, *admin_args], env)


if __name__ == '__main__':
    main()
