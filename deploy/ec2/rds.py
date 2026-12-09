#!/usr/bin/env python3
"""Run the existing EC2 deployment against an external PostgreSQL database."""

import argparse
import getpass
import os
from pathlib import Path
import re
import sys
from urllib.parse import quote, urlencode

CA_IN_CONTAINER = '/run/secrets/rds-ca.pem'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['check', 'up', 'verify', 'status', 'stop'])
    parser.add_argument('--host', required=True)
    parser.add_argument('--port', type=int, default=5432)
    parser.add_argument('--database', required=True)
    parser.add_argument('--user', required=True, help='Application database/migration role')
    parser.add_argument('--keycloak-user', required=True, help='Separate owner of the keycloak schema')
    parser.add_argument('--trainer-user', help='Optional read-only anomaly trainer role')
    for flag in ['password', 'keycloak-password', 'trainer-password']:
        group = parser.add_mutually_exclusive_group()
        group.add_argument('--' + flag, help='Password in argv; prefer the password-file flag')
        group.add_argument('--' + flag + '-file', type=Path, help='Owner-only file with one password')
    parser.add_argument('--ca-file', required=True, type=Path)
    parser.add_argument('--confirm-rds-backup', action='store_true', help='Confirm a recoverable RDS backup exists before migrating')
    parser.add_argument('--skip-build', action='store_true')
    args = parser.parse_args()
    if args.action == 'up' and not args.confirm_rds_backup:
        parser.error('up requires --confirm-rds-backup')
    if args.action != 'up' and (args.confirm_rds_backup or args.skip_build):
        parser.error('backup confirmation and --skip-build are only for up')
    labels = args.host.split('.')
    if len(args.host) > 253 or len(labels) < 2 or args.host.endswith('.localhost') or all(x.isdigit() for x in labels) or not all(re.fullmatch(r'[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?', x) for x in labels):
        parser.error('--host must be a DNS endpoint without a scheme or port')
    if not 1 <= args.port <= 65535:
        parser.error('--port must be between 1 and 65535')
    for identifier in (args.database, args.user, args.keycloak_user, args.trainer_user):
        if identifier is not None and not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]{0,62}', identifier):
            parser.error('use simple PostgreSQL database and role names (letters, numbers, underscores or hyphens)')
    roles = [args.user, args.keycloak_user] + ([args.trainer_user] if args.trainer_user else [])
    if len(set(roles)) != len(roles):
        parser.error('application, Keycloak and trainer roles must be distinct')
    if not args.ca_file.is_file():
        parser.error('--ca-file must point to a readable CA bundle')
    if not args.trainer_user and (args.trainer_password or args.trainer_password_file):
        parser.error('trainer credentials require --trainer-user')

    def password(name):
        value = getattr(args, name)
        file = getattr(args, name + '_file')
        if file is not None:
            try:
                if not file.is_file() or file.stat().st_mode & 0o077:
                    parser.error('password files must be regular files with owner-only permissions')
                value = file.read_text(encoding='utf-8').removesuffix('\n')
            except (OSError, UnicodeError):
                parser.error('could not read a password file')
        if value is None and sys.stdin.isatty():
            value = getpass.getpass(name.replace('_', ' ').capitalize() + ': ')
        if not value or any(ch in value for ch in '\r\n\x00'):
            parser.error('--' + name.replace('_', '-') + '-file or a nonempty single-line password is required')
        return value

    app_password = password('password')
    keycloak_password = password('keycloak_password')
    address = f'{args.host.lower()}:{args.port}/{args.database}'

    def db_url(user, secret, **pool):
        query = urlencode(dict(sslmode='verify-full', sslrootcert=CA_IN_CONTAINER, connect_timeout='8', **pool))
        return f'postgres://{quote(user, safe="")}:{quote(secret, safe="")}@{address}?{query}'

    env = dict(os.environ)
    env.update(FRAUD_RDS_MODE='1', FRAUD_RDS_HOST=args.host.lower(), FRAUD_RDS_PORT=str(args.port),
               FRAUD_RDS_DATABASE=args.database, FRAUD_RDS_USER=args.user, FRAUD_RDS_PASSWORD=app_password,
               FRAUD_RDS_KEYCLOAK_USER=args.keycloak_user, FRAUD_RDS_KEYCLOAK_PASSWORD=keycloak_password,
               FRAUD_RDS_CA_FILE=str(args.ca_file.resolve()),
               FRAUD_RDS_KEYCLOAK_JDBC_URL=f'jdbc:postgresql://{address}?sslmode=verify-full&sslrootcert={CA_IN_CONTAINER}',
               FRAUD_RDS_CONFIRMED_BACKUP='1' if args.confirm_rds_backup else '0',
               EC2_DATABASE_URL=db_url(args.user, app_password, pool_max_conns='4', pool_min_conns='0'))
    env.pop('ANOMALY_TRAINER_DATABASE_URL', None)
    env['FRAUD_RDS_TRAINER'] = '1' if args.trainer_user else '0'
    if args.trainer_user:
        env['ANOMALY_TRAINER_DATABASE_URL'] = db_url(args.trainer_user, password('trainer_password'))
    runner = str(Path(__file__).with_name('run.sh').resolve())
    os.execvpe('bash', ['bash', runner, args.action, *(['--skip-build'] if args.skip_build else [])], env)


if __name__ == '__main__':
    main()
