#!/usr/bin/env python3
"""Provision the missing exact merchant count for the already-seeded Wallet demo."""
import argparse
import json
from uuid import UUID

from demo import Config, DemoError, add_demo_target_options, demo_operation_lock, validate_demo_target, wait_for

SHAPE = dict(table_name='wallet_transactions', group_field='merchant_id', time_field='created_at', value_field='object_id')


def ensure_merchant_rollup(read, create, wait):
    def matching():
        rows = [d for d in read() if d.get('purpose') == 'aggregate' and not d.get('partition_field')
                and all(d.get(k) == v for k, v in SHAPE.items())]
        if len(rows) > 1:
            raise DemoError('multiple matching aggregate definitions')
        if rows and rows[0].get('status') == 'disabled':
            raise DemoError('matching aggregate rollup is disabled; inspect before rebuilding it')
        return rows[0] if rows else None

    current = matching()
    if current is None:
        create(SHAPE)

    def ready():
        row = matching()
        return row if row and row.get('status') == 'ready' else None

    result = wait(ready)
    if not result:
        raise DemoError('merchant aggregate rollup was not ready')
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    add_demo_target_options(parser)
    parser.add_argument('--wait-seconds', type=int, default=900, choices=(300, 900, 1800))
    args = parser.parse_args()
    if not args.compose_project or not args.confirm_demo:
        parser.error('requires explicit --origin, --compose-project and --confirm-demo')
    args.command = 'history'  # reuse the strict existing-state and rollup-worker checks
    validate_demo_target(parser, args)
    try:
        cfg = Config(args)
        spec = next(s for s in cfg.tenants if s.slug == 'wallet-api')
        with demo_operation_lock(cfg):
            state = json.loads((cfg.demo_dir / 'state.json').read_text())
            if state.get('target') != {'origin': cfg.origin, 'project': cfg.project} or not state.get('seeded_at'):
                raise DemoError('saved demo state does not match the requested deployment or seed did not finish')
            tenant = str(UUID(state['tenants']['wallet-api']['tenant_id']))
            session = cfg.session(cfg.users(spec)[0][0])
            session.select_workspace()
            endpoint = f'/api/ingestion/tenants/{tenant}/rollups'

            def read():
                response = session.call('GET', endpoint + '?table_name=wallet_transactions')
                definitions = response['definitions']
                if not isinstance(definitions, list):
                    raise DemoError('ingestion returned invalid rollup definitions')
                return definitions

            def wait(check):
                result = None

                def poll():
                    nonlocal result
                    result = check()
                    return result is not None

                wait_for('Wallet merchant aggregate rollup backfill', poll, args.wait_seconds, 5)
                return result

            definition = ensure_merchant_rollup(read, lambda shape: session.call('POST', endpoint, shape), wait)
        print(json.dumps({k: definition[k] for k in (*SHAPE, 'id', 'status', 'purpose', 'model_version')}))
    except (OSError, ValueError, KeyError, DemoError):
        parser.exit(1, 'Could not provision or verify the Wallet merchant rollup. Check demo access, existing rollup status, and ingestion worker logs.\n')


if __name__ == '__main__':
    main()
