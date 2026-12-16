"""Read-only SQL and per-run summaries for local and EC2 Wallet load tests."""
import json
import re
import sys
from collections import Counter
from datetime import datetime
from pathlib import Path

# Keep results comparable across processes. No query text, parameters, job
# arguments, user IDs or connection strings leave the database.
RIVER_SCHEMAS = """SELECT schemaname FROM pg_tables WHERE tablename='river_job'
 AND schemaname IN ('case_queue','decision_queue','screening_queue','ingestion_queue','data_model_queue')
 ORDER BY 1"""


def wait_query(schemas):
    if 'decision_queue' not in schemas or not set(schemas) <= {
            'case_queue', 'decision_queue', 'ingestion_queue', 'screening_queue', 'data_model_queue'}:
        raise ValueError("Expected application River schemas including decision_queue")
    queues = " UNION ALL ".join(f"""
        SELECT '{schema}' AS owner, queue, count(*) AS due,
               round(extract(epoch FROM now()-min(scheduled_at))::numeric, 3) AS oldest_s
          FROM "{schema}".river_job
         WHERE state IN ('available','scheduled','retryable') AND scheduled_at <= now()
         GROUP BY queue""" for schema in sorted(set(schemas)))
    return f"""SELECT jsonb_build_object('sample_at', clock_timestamp(),
        'queues', (SELECT COALESCE(jsonb_agg(q), '[]'::jsonb) FROM ({queues}) q),
        'sessions', COALESCE(jsonb_agg(w), '[]'::jsonb))
      FROM (SELECT CASE WHEN application_name='fraud-decision-api-timing'
                        THEN 'decision_api' ELSE 'other_or_hidden' END AS client,
                   state, wait_event_type, wait_event, count(*) AS sessions,
                   count(*) FILTER (WHERE wait_event_type = 'Lock' AND cardinality(pg_blocking_pids(pid)) > 0) AS blocked
              FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
             GROUP BY 1,2,3,4) w"""


STATS_SCHEMA = """SELECT quote_ident(n.nspname) FROM pg_extension e JOIN pg_namespace n
 ON n.oid=e.extnamespace WHERE e.extname='pg_stat_statements'"""


def statements_query(schema):
    if not re.fullmatch(r'[a-z_][a-z0-9_]*', schema):
        raise ValueError("Expected pg_stat_statements in a named schema")
    return f"""SELECT json_build_object('reset', stats_reset, 'evictions', dealloc,
       'statements', (SELECT COALESCE(json_agg(s),'[]'::json) FROM (
        SELECT queryid::text AS id, sum(calls) AS calls, sum(total_exec_time) AS ms,
               sum(shared_blks_hit) AS hits, sum(shared_blks_read) AS reads, sum(rows) AS rows,
               CASE WHEN query ILIKE '%core.rule_executions%' AND query ILIKE '%insert into%' THEN 'rule writes'
                    WHEN query ILIKE '%core_ingestion.rollup_buckets%' THEN 'rollup buckets'
                    WHEN query ILIKE '%core.risk_signals%' THEN 'risk signals'
                    WHEN query ILIKE '%wallet_transactions%' THEN 'wallet'
                    WHEN query ILIKE '%river_job%' THEN 'queue'
                    WHEN query ILIKE '%profile%' THEN 'profiles'
                    WHEN query ILIKE '%core.decisions%' THEN 'decisions'
                    ELSE 'other' END AS label
        FROM {schema}.pg_stat_statements
        WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
          AND queryid IS NOT NULL AND toplevel AND query NOT ILIKE '%pg_stat%'
        GROUP BY queryid, label) s))
        FROM {schema}.pg_stat_statements_info"""


def top_statements(before, after):
    if before.get('unavailable') or after.get('unavailable'):
        return {"unavailable": True}
    if (before['reset'], before['evictions']) != (after['reset'], after['evictions']):
        return {"unavailable": True, "reason": "statement statistics reset or evicted during run"}
    previous = {(s['id'], s['label']): s for s in before['statements']}
    changes = []
    for row in after['statements']:
        old = previous.get((row['id'], row['label']), {})
        delta = {k: row[k] - old.get(k, 0) for k in ('ms', 'calls', 'hits', 'reads', 'rows')}
        if min(delta.values()) < 0:
            return {"unavailable": True, "reason": "statement counters decreased"}
        if delta['calls']:
            changes.append(dict(delta, id=row['id'], label=row['label']))
    return {'top_by_execution_ms': sorted(changes, key=lambda s: -s['ms'])[:20]}


def utc(value):
    # Compare nanoseconds without rounding a timing window across a step edge.
    stamp = re.fullmatch(r'(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(?:Z|\+00:00)', value)
    if not stamp:
        raise ValueError('Expected a UTC timestamp')
    return datetime.fromisoformat(stamp[1]), int((stamp[2] or '').ljust(9, '0'))


def report(step, traces, samples, before, after, require_rollups=False):
    start, end = utc(step['started_at']), utc(step['ended_at'])
    result = dict(started_at=step['started_at'], ended_at=step['ended_at'],
                  requests=step['ok_requests'], errors=step['error_requests'], tps=step['achieved_rps'],
                  decision_p95_ms=step['latencies_ms']['decide']['p95'], e2e_p95_ms=step['latencies_ms']['e2e']['p95'],
                  sql=top_statements(before, after), replicas={}, queues={}, operations={})
    paths = set()
    gaps = []
    if before.get('endpoint_sha256') != after.get('endpoint_sha256'):
        gaps.append('database endpoint changed during run')
    result['endpoint_sha256'] = before.get('endpoint_sha256')
    for replica, rows in traces.items():
        windows = empty = wait = 0
        for row in rows:
            if not (start <= utc(row['window_start']) and utc(row['window_end']) <= end):
                continue
            windows += 1
            counters = row['pool_counter_deltas']
            empty += counters['empty_acquires']
            wait += counters['empty_wait_us']
            paths.update(row.get('connection_paths') or {})
            for label, op in (row.get('operations') or {}).items():
                totals = result['operations'].setdefault(label, Counter())
                totals.update({k: op[k] for k in ('count', 'errors', 'total_us')})
        if not windows:
            gaps.append(f'no complete database timing window for {replica}')
        result['replicas'][replica] = dict(windows=windows, empty_acquires=empty, pool_wait_ms=wait/1000,
                                           mean_wait_when_empty_ms=wait/empty/1000 if empty else None)
    if not traces:
        gaps.append('no decision API traces')
    for path in sorted({'decision_persistence', 'raw_aggregate'} - paths):
        gaps.append(f'missing connection path {path}')
    if require_rollups:
        for label in ('risk_signal_exists', 'rollup_aggregate'):
            op = result['operations'].get(label, Counter())
            if op['count'] <= op['errors']:
                gaps.append(f'no successful {label} operations')
    waits = Counter()
    in_window = 0
    for sample in samples:
        if not start <= utc(sample['sample_at']) <= end:
            continue
        in_window += 1
        for queue in sample['queues']:
            key = queue['owner'] + '.' + queue['queue']
            peak = result['queues'].setdefault(key, dict(peak_due=0, peak_age_s=0))
            peak['peak_due'] = max(peak['peak_due'], queue['due'])
            peak['peak_age_s'] = max(peak['peak_age_s'], queue['oldest_s'])
        for session in sample['sessions']:
            if session['state'] == 'active' and session['wait_event_type']:
                waits[f"{session['client']}.{session['wait_event_type']}.{session['wait_event']}"] += session['sessions']
    if not in_window:
        gaps.append('no in-window queue or wait samples')
    if result['sql'].get('unavailable'):
        gaps.append(result['sql'].get('reason', 'pg_stat_statements unavailable'))
    result.update(samples=in_window, active_wait_observations=waits, gaps=gaps)
    return result


def summarize(directory, phase1=False):
    step_file, = directory.glob('*/step-*w.json')
    step = json.loads(step_file.read_text())
    traces = {p.stem: [json.loads(line) for line in p.read_text().splitlines()]
              for p in directory.glob('decision-db-*.jsonl')}
    samples = [json.loads(line) for line in (directory/'pg-waits.txt').read_text().splitlines()
               if line.startswith('{') and '"sample_at"' in line]
    before, after = (json.loads((directory/f'{name}.json').read_text()) for name in ('before', 'after'))
    data = report(step, traces, samples, before, after, phase1)
    data['last_sample_due'] = samples[-1]['queues'] if samples else None
    (directory/'database-summary.json').write_text(json.dumps(data, indent=2) + '\n')
    return data


if __name__ == '__main__':
    root, run = Path(sys.argv[1]), int(sys.argv[2])
    result = summarize(root/f'run-{run}', sys.argv[3] == '--phase1')
    arm = sys.argv[4] if len(sys.argv) > 4 else ''
    if sys.argv[3]:
        operations = {name: result['operations'].get(name, dict(count=0, errors=0, total_us=0))
                      for name in ('risk_signal_exists', 'risk_signal_read', 'rollup_aggregate', 'wallet_count_merchant')}
        (root/f'run-{run}'/'phase1-operation-evidence.json').write_text(json.dumps(operations, indent=2) + '\n')
    if arm:
        if arm not in ('raw', 'rollup') or sys.argv[3] != '--merchant-payouts':
            raise SystemExit('invalid merchant comparison arm')
        required, unexpected = ('wallet_count_merchant', 'rollup_aggregate') if arm == 'raw' else ('rollup_aggregate', 'wallet_count_merchant')
        if operations[required]['count'] <= operations[required]['errors'] or operations[unexpected]['count']:
            print(f'Invalid {arm} sample: expected successful {required} and zero {unexpected} calls.', file=sys.stderr)
            print('wrong-query-path')
            sys.exit(0)  # The shell archives the evidence before returning failure.
    first = json.loads((root/'run-1/database-summary.json').read_text())
    for gap in result['gaps']:
        print(f'Incomplete evidence: {gap}', file=sys.stderr)
    if result['errors'] or result['e2e_p95_ms'] >= 5000:
        print('unsafe')
    elif result['gaps']:
        print('incomplete')
    elif run >= 2 and result['tps'] <= first['tps'] * .85:
        print('drop')
    else:
        print('continue')
