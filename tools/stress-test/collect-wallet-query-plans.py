#!/usr/bin/env python3
"""Private EC2 report: Wallet indexes, plans and opt-in latency curves."""
import argparse
from collections import defaultdict
from datetime import datetime, timedelta, timezone
import importlib.util
import json
from pathlib import Path
import re
import statistics
import subprocess
import tempfile
import time
from uuid import UUID

HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location('ec2_evidence', HERE / 'collect-ec2-evidence.py')
if SPEC is None or SPEC.loader is None:
    raise RuntimeError('cannot load the EC2 evidence connection helper')
EVIDENCE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(EVIDENCE)

# name, grouping column, result expression, extra predicates, minutes (last = production window)
SHAPES = (
    ('key_count', 'key_id', 'count(object_id)', '', (15, 30, 60)),
    ('merchant_count', 'merchant_id', 'count(object_id)', '', (1440, 10080, 20160)),
    ('distinct_key_by_ip', 'source_ip', 'count(DISTINCT key_id)', '', (15, 30, 60)),
    ('merchant_payout_sum', 'merchant_id', 'coalesce(sum(amount), 0)::double precision', " AND txn_type = 'payout'", (15, 30, 60)),
    ('trivial_debit_count', 'key_id', 'count(object_id)', ' AND amount <= 1', (5, 15, 30)),
)
PLAN_FIELDS = ('Node Type', 'Relation Name', 'Index Name', 'Scan Direction', 'Strategy', 'Plan Rows',
               'Actual Rows', 'Actual Loops', 'Actual Total Time', 'Rows Removed by Filter',
               'Rows Removed by Index Recheck', 'Heap Fetches', 'Shared Hit Blocks', 'Shared Read Blocks',
               'Temp Read Blocks', 'Temp Written Blocks', 'I/O Read Time', 'I/O Write Time', 'Sort Method')


def literal(value):
    return "'" + str(value).replace("'", "''") + "'"


def stamp(value):
    return literal(value.isoformat()) + '::timestamptz'


def plan_tree(node):
    result = {k: node[k] for k in PLAN_FIELDS if k in node}
    result['predicates_present'] = [k for k in ('Index Cond', 'Filter', 'Recheck Cond') if k in node]
    if node.get('Plans'):
        result['Plans'] = [plan_tree(child) for child in node['Plans']]
    return result


class ProbeError(Exception):
    pass


class SQL:
    def __init__(self, env, deadline):
        self.env = env
        self.deadline = deadline

    def run(self, statements, timeout_ms):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise ProbeError('overall time budget exhausted')
        script = ("\\set VERBOSITY verbose\nSET standard_conforming_strings = on;\n"
                  "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\n"
                  f"SET LOCAL statement_timeout = '{timeout_ms}ms';\n" + statements + '\nROLLBACK;\n')
        try:
            proc = subprocess.run(['psql', '-XqAtw', '-v', 'ON_ERROR_STOP=1'], env=self.env, input=script,
                                  text=True, capture_output=True, timeout=min(12, remaining))
        except subprocess.TimeoutExpired:
            raise ProbeError('client deadline exceeded') from None
        if proc.returncode:
            code = re.search(r'(?:ERROR|FATAL):\s+([A-Z0-9]{5}):', proc.stderr)
            raise ProbeError('PostgreSQL SQLSTATE ' + code[1] if code else 'psql failed (diagnostics withheld)')
        decoder, values, rest = json.JSONDecoder(), [], proc.stdout.strip()
        while rest:
            try:
                value, end = decoder.raw_decode(rest)
            except ValueError:
                raise ProbeError('unexpected response format') from None
            values.append(value)
            rest = rest[end:].lstrip()
        return values

    def json(self, query, timeout_ms=4000):
        [row] = self.run(query + ';', timeout_ms)
        return row


def metadata(table):
    return f"""SELECT json_build_object(
      'server_version', current_setting('server_version'), 'track_io_timing', current_setting('track_io_timing'),
      'settings', (SELECT json_object_agg(name, setting || coalesce(unit,'')) FROM pg_settings
        WHERE name IN ('work_mem','effective_cache_size','random_page_cost','jit','max_parallel_workers_per_gather')),
      'relations', (SELECT json_agg(row_to_json(r)) FROM (
        SELECT relname, n_live_tup, n_dead_tup, last_analyze, last_autoanalyze, last_autovacuum,
               pg_relation_size(relid) AS heap_bytes, pg_indexes_size(relid) AS index_bytes
        FROM pg_stat_user_tables WHERE relid IN (to_regclass({literal(table)}), 'core.risk_signals'::regclass,
          'core_ingestion.rollup_buckets'::regclass, 'core_ingestion.rollup_deltas'::regclass)) r),
      'indexes', (SELECT json_agg(row_to_json(i)) FROM (
        SELECT t.relname AS relation, c.relname AS index, am.amname AS method, x.indisvalid, x.indisready,
               x.indisunique, x.indpred IS NOT NULL AS partial, x.indexprs IS NOT NULL AS has_expression,
               ARRAY(SELECT coalesce(a.attname::text, '<expression>') FROM unnest(x.indkey) WITH ORDINALITY k(att, pos)
                 LEFT JOIN pg_attribute a ON a.attrelid=x.indrelid AND a.attnum=k.att
                 WHERE k.pos <= x.indnkeyatts ORDER BY k.pos) AS key_columns,
               ARRAY(SELECT a.attname FROM unnest(x.indkey) WITH ORDINALITY k(att, pos)
                 JOIN pg_attribute a ON a.attrelid=x.indrelid AND a.attnum=k.att WHERE k.pos > x.indnkeyatts ORDER BY k.pos) AS include_columns,
               s.idx_scan, pg_relation_size(c.oid) AS bytes
        FROM pg_index x JOIN pg_class c ON c.oid=x.indexrelid JOIN pg_class t ON t.oid=x.indrelid
        JOIN pg_am am ON am.oid=c.relam LEFT JOIN pg_stat_user_indexes s ON s.indexrelid=x.indexrelid
        WHERE x.indrelid IN (to_regclass({literal(table)}), 'core.risk_signals'::regclass,
          'core_ingestion.rollup_buckets'::regclass, 'core_ingestion.rollup_deltas'::regclass)
        ORDER BY t.relname,c.relname LIMIT 150) i))"""


def candidates(sql, table, end, field):
    # Rank only a bounded recent sample, not every distinct subject in the table.
    counts = sql.json(f"""WITH recent AS MATERIALIZED (
        SELECT {field}::text AS v FROM {table}
        WHERE created_at >= {stamp(end-timedelta(hours=4))} AND created_at <= {stamp(end)}
        ORDER BY created_at DESC LIMIT 5000), groups AS (
        SELECT v, count(*) AS n FROM recent WHERE v IS NOT NULL GROUP BY v), ranked AS (
        SELECT v,n,row_number() OVER (ORDER BY n DESC,v) AS r,count(*) OVER () AS size FROM groups)
        SELECT coalesce(json_agg(json_build_array(v,n) ORDER BY r),'[]'::json)
        FROM ranked WHERE r IN (1,(size+1)/2,size)""")
    return [(f'sample-{i}', key, frequency) for i, (key, frequency) in enumerate(counts, 1)]


def explain(query, measure):
    return 'EXPLAIN (' + ('ANALYZE, BUFFERS, TIMING OFF, ' if measure else '') + 'FORMAT JSON) ' + query


def point(sql, label, query, details, args):
    result = {'shape': label, **details}
    try:
        [doc] = sql.run(explain(query, False) + ';', 1000)
        result['estimated_plan'] = plan_tree(doc[0]['Plan'])
    except ProbeError as err:
        return {**result, 'status': str(err)}
    if args.measure:
        trials = []
        for _ in range(args.repeats):
            try:
                [doc] = sql.run(explain(query, True) + ';', args.timeout_ms)
                trials.append({'execution_ms': doc[0]['Execution Time'], 'planning_ms': doc[0]['Planning Time'],
                               'plan': plan_tree(doc[0]['Plan'])})
            except ProbeError as err:
                trials.append({'status': str(err)})
                break
        result['trials'] = trials
        times = [x['execution_ms'] for x in trials if 'execution_ms' in x]
        if times:
            result['median_execution_ms'] = statistics.median(times)
    return result


def rollup_probe(sql, table, tenant, end, values, definitions, args):
    # Use 30 minutes, exercising 15-minute buckets and production-style raw edges.
    # Both result queries and the branch counts share one repeatable-read snapshot.
    parity_only = getattr(args, 'merchant_parity_only', False)
    for column in ('merchant_id',) if parity_only else ('key_id', 'merchant_id'):
        defs = [d for d in definitions if (d['group_field'], d['time_field'], d['value_field'], d['purpose'],
                d['partition_field'], d['status']) == (column, 'created_at', 'object_id', 'aggregate', '', 'ready')]
        if not defs or not values.get(column):
            yield {'group': column, 'status': 'no ready matching aggregate definition or no sample'}
            continue
        d = defs[0]
        name, value, _ = values[column][0]
        definition_scope = f'tenant_id={literal(tenant)}::uuid AND definition_id={literal(str(UUID(d["id"])))}::uuid'
        if parity_only:
            # Anchor on an existing bucket, not the newest transaction: the newest
            # records may all lie in the raw edges of a calendar-aligned window.
            # Each candidate uses the equality prefix of the bucket primary key.
            try:
                for name, value, _ in values[column]:
                    anchor = sql.json(f"""SELECT coalesce(to_json((
                        SELECT bucket_start FROM core_ingestion.rollup_buckets
                        WHERE {definition_scope} AND resolution=900 AND group_value={literal(value)}
                          AND bucket_start >= {stamp(end-timedelta(days=14))}
                          AND bucket_start <= {stamp(end-timedelta(minutes=22))}
                          AND value_count > 0
                        ORDER BY bucket_start DESC LIMIT 1)), 'null'::json)""", args.timeout_ms)
                    if anchor is not None:
                        finish = datetime.fromisoformat(anchor) + timedelta(minutes=22)
                        break
                else:
                    yield {'group': column, 'status': 'no populated 15-minute bucket found for sampled merchants'}
                    continue
            except ProbeError as err:
                yield {'group': column, 'status': f'bucket lookup: {err}'}
                continue
        else:
            finish = end.replace(minute=(end.minute//15)*15, second=0, microsecond=0) + timedelta(minutes=7)
            if finish > end:
                finish -= timedelta(minutes=15)
        start = finish - timedelta(minutes=30)
        left, right = start + timedelta(minutes=8), finish - timedelta(minutes=7)
        group = literal(value)
        scope = f'{definition_scope} AND group_value={group}'
        snap = 'NULL' if d['snapshot'] is None else literal(d['snapshot'])
        raw = f'SELECT count(object_id) FROM {table} WHERE {column}={group} AND created_at >= {stamp(start)} AND created_at <= {stamp(finish)}'
        branches = [
            f'SELECT value_count AS n FROM core_ingestion.rollup_buckets WHERE {scope} AND resolution=900 AND bucket_start >= {stamp(left)} AND bucket_start < {stamp(right)}',
            f'SELECT d_value_count AS n FROM core_ingestion.rollup_deltas WHERE {scope} AND event_time >= {stamp(left)} AND event_time < {stamp(right)} AND ({snap}::pg_snapshot IS NULL OR NOT pg_visible_in_snapshot(xid,{snap}::pg_snapshot))',
            f'SELECT CASE WHEN object_id IS NULL THEN 0 ELSE 1 END AS n FROM {table} WHERE {column}::text={group} AND ((created_at >= {stamp(start)} AND created_at < {stamp(left)}) OR (created_at >= {stamp(right)} AND created_at <= {stamp(finish)}))',
        ]
        rolled = 'WITH combined AS (' + ' UNION ALL '.join(branches) + ') SELECT coalesce(sum(n),0)::bigint FROM combined'
        record = {'group': column, 'sample': name, 'window_minutes': 30, 'model_version': d['model_version'],
                  'window_start': start.isoformat(), 'window_end': finish.isoformat(),
                  'note': '15-minute bucket parity probe; current model revision eligibility not asserted'}
        yield {**record, 'raw': point(sql, 'raw_count', raw, {}, args), 'rollup': point(sql, 'bucket_count', rolled, {}, args)}
        if args.measure:
            comparison = ','.join(f'(SELECT count(*) FROM ({b}) branch)' for b in branches)
            try:
                same, *counts = sql.json(f'SELECT json_build_array(({raw})=({rolled}),{comparison})', args.timeout_ms)
                yield {**record, 'same_result': same, 'bucket_rows': counts[0], 'pending_delta_rows': counts[1], 'raw_edge_rows': counts[2]}
            except ProbeError as err:
                yield {**record, 'status': str(err)}


def collect(sql, tenant, args, report):
    table = f'"tenant_{UUID(tenant).hex}".wallet_transactions'
    report['metadata'] = sql.json(metadata(table))
    end = datetime.fromisoformat(sql.json(f"SELECT to_json(to_char(coalesce(max(created_at),clock_timestamp()) AT TIME ZONE 'UTC', "
                                        f"'YYYY-MM-DD\"T\"HH24:MI:SS.US') || '+00:00') FROM {table}"))
    as_of = datetime.now(timezone.utc)
    report.update(wallet_as_of=end.isoformat(), risk_as_of=as_of.isoformat(), points=[], bucket_comparison=[], gaps=[])
    defs = []
    try:
        defs = sql.json(f"""SELECT coalesce(json_agg(row_to_json(d)),'[]'::json) FROM (
          SELECT id::text, purpose, partition_field, group_field, time_field, value_field, status, model_version,
                 updated_at, backfill_snapshot::text AS snapshot FROM core_ingestion.rollup_definitions
          WHERE tenant_id={literal(tenant)}::uuid AND table_name='wallet_transactions' LIMIT 50) d""")
        report['rollup_definitions'] = [{k:v for k,v in d.items() if k not in ('id','snapshot')} for d in defs]
    except ProbeError as err:
        report['gaps'].append({'rollup_definitions': str(err)})
    vals = {}
    for group in ('merchant_id',) if getattr(args, 'merchant_parity_only', False) else ('key_id', 'merchant_id', 'source_ip', 'customer_wallet'):
        try:
            vals[group] = candidates(sql, table, end, group)
        except ProbeError as err:
            report['gaps'].append({group: str(err)})
    if getattr(args, 'merchant_parity_only', False):
        checks = list(rollup_probe(sql, table, tenant, end, vals, defs, args))
        report['bucket_comparison'] = checks
        return any(c.get('group') == 'merchant_id' and c.get('same_result') is True and c.get('bucket_rows', 0) > 0
                   for c in checks)
    cases = []
    for name, group, expression, extra, windows in SHAPES:
        for sample, value, frequency in vals.get(group, []):
            for minutes in windows:
                where = f'{group}={literal(value)} AND created_at >= {stamp(end-timedelta(minutes=minutes))} AND created_at <= {stamp(end)}{extra}'
                cases.append((name, f'SELECT {expression} FROM {table} WHERE {where}',
                              {'sample': sample, 'recent_sample_frequency': frequency, 'minutes': minutes,
                               'production_window': minutes == windows[-1]}, table, where, name == 'distinct_key_by_ip'))
    for kind, group in (('api_key', 'key_id'), ('wallet', 'customer_wallet')):
        for sample, value, frequency in vals.get(group, []):
            relation = 'core.risk_signals'
            where = (f'tenant_id={literal(tenant)}::uuid AND subject_type={literal(kind)} AND subject_value={literal(value)}'
                     f' AND expires_at > {stamp(as_of)}')
            cases.append(('risk_'+kind, f'SELECT signal_name,sum(weight)::bigint,count(*)::bigint FROM {relation} WHERE {where}'
                          ' GROUP BY signal_name ORDER BY signal_name LIMIT 257',
                          {'sample': sample, 'recent_sample_frequency': frequency}, relation, where, False))
    # Collect plans/timings first; exact cardinality queries run afterward so they do not warm the measured points.
    for name, query, detail, _, _, _ in cases:
        if time.monotonic() >= sql.deadline:
            break
        report['points'].append(point(sql, name, query, detail, args))
    report['points_expected'] = len(cases)
    if len(report['points']) < len(cases):
        report['gaps'].append({'points': 'overall time budget exhausted'})
    if args.measure:
        for result, (_, _, _, relation, where, distinct) in zip(report['points'], cases):
            if time.monotonic() >= sql.deadline:
                break
            try:
                result['cardinality'] = sql.json('SELECT json_build_object(\'matched_rows\',count(*)'
                    + (",'distinct_keys',count(DISTINCT key_id)" if distinct else '') + f') FROM {relation} WHERE {where}', args.timeout_ms)
            except ProbeError as err:
                result['cardinality_status'] = str(err)
    report['bucket_comparison'].extend(rollup_probe(sql, table, tenant, end, vals, defs, args))
    return any('estimated_plan' in p for p in report['points']) and (not args.measure or
           any('median_execution_ms' in p for p in report['points']))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--measure', action='store_true', help='also execute bounded read-only EXPLAIN ANALYZE probes')
    parser.add_argument('--merchant-parity-only', action='store_true', help='require a populated matching merchant bucket and raw result parity')
    parser.add_argument('--repeats', type=int, choices=range(1, 6), default=3)
    parser.add_argument('--timeout-ms', type=int, choices=(250, 500, 1000, 2000), default=500)
    parser.add_argument('--budget-seconds', type=int, default=300, choices=(120, 300, 600))
    parser.add_argument('--compose-env', type=Path, default=Path('.local/ec2/compose.env'))
    parser.add_argument('--seed-state', type=Path, default=Path('.local/demo-seed-fraud-ec2/state.json'))
    args = parser.parse_args()
    if args.merchant_parity_only and not args.measure:
        parser.error('--merchant-parity-only requires --measure')
    try:
        wallet = json.loads(args.seed_state.read_text())['tenants']['wallet-api']
        tenant = str(UUID(wallet.get('tenant_id') or wallet['id']))
    except (OSError, ValueError, KeyError, TypeError):
        parser.error('expected a seeded Wallet API demo tenant in --seed-state')
    report = {'measure': args.measure, 'repeats': args.repeats, 'statement_timeout_ms': args.timeout_ms,
              'sample_policy': 'Top/middle/bottom observed frequencies in up to 5000 newest Wallet rows, not global traffic ranks',
              'timing_policy': 'Sequential client probes; PostgreSQL execution time excludes application pgx pool wait. Cache not reset. Cardinality collected after timings in separate snapshots.'}
    def probe(env):
        try:
            return collect(SQL(env, time.monotonic()+args.budget_seconds), tenant, args, report)
        except ProbeError as err:
            report['failure'] = str(err)
            return False
    with tempfile.NamedTemporaryFile(mode='w', prefix='fraud-wallet-plans.', suffix='.json', dir=Path.home(), delete=False) as out:
        print('Report:', out.name, flush=True)
        states = EVIDENCE.runtime()
        ok = EVIDENCE.database(states, args.compose_env, probe=probe, emit=lambda text: report.update(connection=text))
        json.dump(report, out, indent=2)
        out.write('\n')
    print('Plan points:', len(report.get('points', [])), 'of', report.get('points_expected', 0))
    raise SystemExit(0 if ok else 1)


if __name__ == '__main__':
    main()
