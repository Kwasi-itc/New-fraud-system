#!/usr/bin/env python3
"""Read-only evidence for the four December 14 EC2 benchmark runs."""
import argparse
from collections import Counter, defaultdict
from datetime import datetime, timedelta, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
from urllib.parse import parse_qs, unquote, urlsplit

RUNS = ('20261214-105422', '20261214-111626', '20261214-113840', '20261214-120053')
SERVICES = ('decision-engine-service', 'decision-engine-worker', 'ingestion-service', 'ingestion-worker', 'api-gateway')
FLAGS = ('ENABLE_ROLLUP_AGGREGATES', 'TENANT_DATA_READ_MODE', 'ROLLUP_SHADOW_MODE', 'DECISION_DB_TIMING',
         'AGGREGATE_PUSHDOWN_MODE', 'AGGREGATE_SQL_STATEMENT_TIMEOUT', 'AGGREGATE_REMOTE_CONCURRENCY_LIMIT',
         'RULE_EVALUATION_CONCURRENCY', 'SCENARIO_EVALUATION_CONCURRENCY', 'DATABASE_MAX_CONNS',
         'PROFILE_REFRESH_INTERVAL', 'LOG_LEVEL')
TIMINGS = ('total_us', 'rules_eval_us', 'trigger_eval_us', 'inline_screening_us', 'scenario_get_us',
           'iteration_get_us', 'rules_list_us', 'db_pool_empty_acquire_wait_delta_us',
           'db_pool_acquire_duration_delta_us', 'db_pool_canceled_acquire_count_delta')
EVENTS = ('aggregate_path_overloaded', 'aggregate_pushdown_overloaded', 'context canceled',
          'statement timeout', 'rollup_backfill_pass', 'profile refresh finished', 'aggregate pushdown remote call failed')
WALLET_TENANT = '898c9e96-407e-4db1-8ae1-98ec846bfd0c'


def command(args, *, merge_logs=False, **kwargs):
    try:
        p = subprocess.run(args, stdout=subprocess.PIPE,
                           stderr=subprocess.STDOUT if merge_logs else subprocess.PIPE,
                           text=True, errors='replace', timeout=25, **kwargs)
        # Never print raw output from these probes unless it is a fixed, safe projection.
        return p.returncode, p.stdout
    except (OSError, subprocess.TimeoutExpired):
        return -1, ''


def shell_env(path):
    result = {}
    for line in path.read_text().splitlines():
        key, sep, value = line.partition('=')
        if sep and key.strip() in ('EC2_DATABASE_URL', 'EC2_MIGRATION_DATABASE_URL', 'FRAUD_RDS_CA_FILE'):
            words = shlex.split(value, comments=True)
            if len(words) == 1:
                result[key.strip()] = words[0]
    return result


def runtime():
    containers = {}
    for service in SERVICES:
        rc, out = command(['docker', 'compose', '-p', 'fraud-ec2', 'ps', '-a', '-q', service])
        if rc or not out.strip():
            rc, out = command(['docker', 'ps', '-aq', '--filter', 'label=com.docker.compose.project=fraud-ec2',
                               '--filter', f'label=com.docker.compose.service={service}'])
        containers[service] = []
        for cid in out.split() if rc == 0 else []:
            fmt = '{{json .State}}\n{{.RestartCount}}\n{{.HostConfig.LogConfig.Type}}\n{{.Image}}'
            status, state = command(['docker', 'inspect', '-f', fmt, cid])
            template = '{{range .Config.Env}}{{if or ' + ' '.join(f'(eq (index (split . "=") 0) "{k}")' for k in FLAGS) + '}}{{println .}}{{end}}{{end}}'
            flag_rc, flags = command(['docker', 'inspect', '-f', template, cid])
            if status:
                continue
            raw, restarts, driver, image = state.strip().split('\n')
            info = json.loads(raw)
            containers[service].append((cid, info))
            print(service, cid[:12], info['Status'], 'started', info['StartedAt'], 'restarts', restarts, 'driver', driver, 'image', image)
            if service != 'api-gateway':
                values = dict(line.split('=', 1) for line in flags.splitlines() if '=' in line)
                print(' ', {k: (values.get(k, '<unset>') if flag_rc == 0 else '<inspect failed>') for k in FLAGS})
    return containers


def iso(t):
    return t.isoformat(timespec='milliseconds').replace('+00:00', 'Z')


def windows(root):
    for run in RUNS:
        path = root / run / 'step-8w.json'
        try:
            step = json.loads(path.read_text())
            if step['workers'] != 8:
                raise ValueError('wrong worker count')
            duration = timedelta(seconds=step['duration_seconds'])
            end = datetime.fromtimestamp(path.stat().st_mtime, timezone.utc)
            start = end - duration
            run_start = datetime.strptime(run, '%Y%m%d-%H%M%S').replace(tzinfo=timezone.utc)
            first = json.loads((path.parent / 'step-4w.json').read_text())
            # Original EC2 mtime: 4w duration, cooldown, 8w duration plus auth overhead.
            nominal = run_start + timedelta(seconds=first['duration_seconds'] + 3) + duration
            if abs((end - nominal).total_seconds()) > 45:
                print(run, 'skipping logs: step mtime does not look like original EC2 mtime:', iso(end))
                continue
            stages = step['server_latencies_ms']
            print(run, '8w inferred UTC:', iso(start), 'to', iso(end), 'TPS', step['achieved_rps'],
                  'p95 ms:', {k: stages[k]['p95'] for k in ('ingest_total', 'decide_queue', 'decide_eval', 'decide_persist')})
            yield start - timedelta(seconds=1), end + timedelta(seconds=1)
        except (OSError, ValueError, KeyError, TypeError):
            print(run, '8w evidence unavailable: missing or invalid benchmark files')


def summarize(log):
    counts = Counter()
    samples = defaultdict(list)
    for line in log.splitlines():
        parts = line.split(maxsplit=1)
        if len(parts) != 2:
            continue
        body = parts[1]
        for event in EVENTS:
            if event in body:
                counts[event] += 1
        gateway = re.search(r'\b(?:GET|POST) (\S+) (\d{3}) ([\d.]+)$', body)
        if gateway and gateway[1].endswith('/decisions/all'):
            counts['decisions/all HTTP ' + gateway[2]] += 1
            samples['gateway decisions/all ms'].append(float(gateway[3]) * 1000)
        if body.startswith('{'):
            try:
                row = json.loads(body)
            except ValueError:
                continue
            if row.get('msg') == 'decision evaluation timings' and row.get('tenant_id') == WALLET_TENANT:
                counts['Wallet API scenario timing records'] += 1
                for key in TIMINGS:
                    if type(row.get(key)) in (int, float):
                        samples[key].append(row[key])
    print('  log lines:', len(log.splitlines()), 'matched:', dict(counts))
    for key, vals in samples.items():
        vals.sort()
        print(' ', key, 'n=', len(vals), 'p50=', vals[math.ceil(.5 * len(vals)) - 1], 'p95=', vals[math.ceil(.95 * len(vals)) - 1])


def database(containers, env_path, sample_seconds=0, *, probe=None, emit=print, statements=None):
    if not shutil.which('psql'):
        emit('Database checks skipped: host psql not installed')
        return False
    try:
        saved = shell_env(env_path)
    except (OSError, ValueError):
        saved = {}
    candidates = []
    for key in ('EC2_DATABASE_URL', 'EC2_MIGRATION_DATABASE_URL'):
        if saved.get(key):
            candidates.append(('compose.env', saved[key]))
    ids = [cid for cid, info in containers['decision-engine-service'] if info['Running']]
    ca = saved.get('FRAUD_RDS_CA_FILE')
    if ids:
        rc, out = command(['docker', 'inspect', '-f', '{{range .Mounts}}{{if eq .Destination "/run/secrets/rds-ca.pem"}}{{.Source}}{{end}}{{end}}', ids[0]])
        if rc == 0 and out.strip():
            ca = out.strip()
        rc, out = command(['docker', 'inspect', '-f', '{{range .Config.Env}}{{if eq (index (split . "=") 0) "DATABASE_URL"}}{{println .}}{{end}}{{end}}', ids[0]])
        if rc == 0 and out.startswith('DATABASE_URL='):
            candidates.append(('running decision-engine-service DATABASE_URL', out.strip().split('=', 1)[1]))
    for source, dsn in candidates:
        try:
            uri = urlsplit(dsn)
            options = parse_qs(uri.query)
            if (uri.scheme not in ('postgres', 'postgresql') or options.get('sslmode') != ['verify-full']
                    or not all((uri.hostname, uri.username, uri.password, uri.path.strip('/'))) or ',' in uri.hostname):
                continue
            root_cert = options.get('sslrootcert', [''])[0]
            if root_cert == '/run/secrets/rds-ca.pem' or not root_cert:
                root_cert = ca
            if not root_cert or not Path(root_cert).is_file():
                continue
            fields = [uri.hostname, str(uri.port or 5432), unquote(uri.path[1:]), unquote(uri.username), unquote(uri.password)]
            if any(any(c in field for c in '\r\n\0') for field in fields):
                continue
            with tempfile.TemporaryDirectory(prefix='fraud-evidence-') as tmp:
                pgpass = Path(tmp) / 'pgpass'
                pgpass.touch(mode=0o600)
                pgpass.write_text(':'.join(v.replace('\\', '\\\\').replace(':', '\\:') for v in fields) + '\n')
                env = {k: v for k, v in os.environ.items() if not k.startswith('PG')}
                env.update(PGHOST=fields[0], PGPORT=fields[1], PGDATABASE=fields[2], PGUSER=fields[3],
                           PGPASSFILE=str(pgpass), PGSSLMODE='verify-full', PGSSLROOTCERT=root_cert,
                           PGCONNECT_TIMEOUT='6', PGAPPNAME='fraud-readonly-evidence',
                           PGOPTIONS='-c default_transaction_read_only=on -c statement_timeout=4000 -c lock_timeout=1000 -c timezone=UTC')
                def sql(query):
                    return command(['psql', '-X', '-w', '-v', 'ON_ERROR_STOP=1', '-P', 'pager=off', '-c', query], env=env)
                rc, out = sql('SHOW transaction_read_only')
                if rc or 'on' not in out.split():
                    continue
                emit('Read-only, verify-full connection using ' + source)
                if probe is not None:
                    return probe(env)
                if statements or sample_seconds:
                    from db_campaign import RIVER_SCHEMAS, STATS_SCHEMA, statements_query, wait_query

                    def rows(query):
                        rc, result = command(['psql', '-XqAtw', '-v', 'ON_ERROR_STOP=1', '-c', query], env=env)
                        if rc:
                            raise SystemExit('Read-only monitoring query failed. Check the monitoring role and database.')
                        return result.strip()
                    if statements:
                        schema = rows(STATS_SCHEMA)
                        snapshot = json.loads(rows(statements_query(schema))) if schema else {'unavailable': True}
                        endpoint = f"{fields[0]}:{fields[1]}"
                        snapshot['endpoint_sha256'] = hashlib.sha256(endpoint.encode()).hexdigest()
                        statements.write_text(json.dumps(snapshot) + '\n')
                if sample_seconds:
                    sample = wait_query(rows(RIVER_SCHEMAS).splitlines())
                    sys.stdout.flush()
                    try:
                        p = subprocess.run(['psql', '-X', '-w', '-qAt', '-v', 'ON_ERROR_STOP=1', '-P', 'pager=off'],
                                           input=sample + '\n\\watch 2\n', text=True,
                                           stderr=subprocess.DEVNULL, env=env, timeout=sample_seconds)
                    except subprocess.TimeoutExpired:
                        print('Finished timed wait sampling')
                        return True
                    print(f'Wait sampler exited early (status {p.returncode})')
                    return False
                for label, query in QUERIES.items():
                    rc, out = sql(query)
                    print(label, '\n' + out.rstrip() if rc == 0 else 'unavailable (missing view/extension, permissions, connection or query timeout)')
                rc, schema = command(['psql', '-XAtw', '-c', "SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_stat_statements'"], env=env)
                if rc or not schema.strip():
                    print('pg_stat_statements not available in this database')
                else:
                    namespace = '"' + schema.strip().replace('"', '""') + '"'
                    for query in STATEMENTS:
                        rc, out = sql(query.replace('@schema@', namespace))
                        print(out.rstrip() if rc == 0 else 'pg_stat_statements data unavailable or not visible to this role')
                return True
        except (OSError, ValueError):
            continue
    emit('Database checks unavailable: no usable verify-full RDS connection from compose.env or live API; check host CA, psql access and Docker permissions.')
    return False


QUERIES = {
    'Current settings': "SELECT clock_timestamp() AS utc_now, current_setting('max_connections') AS max_connections, current_setting('track_io_timing') AS track_io_timing;",
    'Cumulative database counters (compare before/after; includes other clients)': """SELECT stats_reset, xact_commit, xact_rollback,
        blks_read, blks_hit, blk_read_time, blk_write_time, temp_files, temp_bytes, deadlocks
        FROM pg_stat_database WHERE datname=current_database()""",
    'Current sessions/waits (NULL can mean not visible)': """SELECT state, wait_event_type, wait_event, count(*) AS sessions,
        count(*) FILTER (WHERE cardinality(pg_blocking_pids(pid)) > 0) AS blocked
        FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
        GROUP BY 1,2,3 ORDER BY 4 DESC LIMIT 25""",
    'Current Wallet rollup definitions (readiness does not prove usage)': f"""SELECT purpose, partition_field, group_field, time_field, value_field, status, updated_at
        FROM core_ingestion.rollup_definitions WHERE tenant_id='{WALLET_TENANT}' AND table_name='wallet_transactions'
        ORDER BY group_field, value_field LIMIT 50""",
    'Wallet pending rollup work (existence only)': f"""SELECT EXISTS (SELECT 1 FROM core_ingestion.rollup_pending_deltas_v1
        WHERE tenant_id='{WALLET_TENANT}') AS pending_wallet_deltas""",
    'Current Wallet activity table estimates (not row counts at test time)': f"""SELECT n_live_tup, n_dead_tup, seq_scan, idx_scan, last_autoanalyze
        FROM pg_stat_user_tables WHERE schemaname='tenant_{WALLET_TENANT.replace('-', '')}' AND relname='wallet_transactions'""",
}
STATEMENTS = (
    'SELECT stats_reset, dealloc FROM @schema@.pg_stat_statements_info',
    """SELECT CASE WHEN query ILIKE '%rollup_buckets%' THEN 'rollup buckets (shared)'
         WHEN query ILIKE '%rollup_definitions%' THEN 'rollup definitions (shared)'
         ELSE 'raw wallet aggregate SQL' END AS kind, queryid, calls,
         round(mean_exec_time::numeric, 2) AS mean_ms, round(max_exec_time::numeric, 2) AS max_ms,
         round(total_exec_time::numeric, 2) AS total_ms, shared_blks_hit, shared_blks_read, temp_blks_written
         FROM @schema@.pg_stat_statements WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
           AND query ~* '^[[:space:]]*(with|select)[[:space:]]' AND query NOT ILIKE '%pg_stat_statements%'
           AND (query ILIKE '%rollup_buckets%' OR query ILIKE '%rollup_definitions%'
             OR (query ILIKE '%wallet_transactions%' AND query ~* '(count|sum|avg)[[:space:]]*\\('))
         ORDER BY total_exec_time DESC LIMIT 25""",
)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--runs', type=Path, default=Path('stress-tests/breaking-point'))
    parser.add_argument('--compose-env', type=Path, default=Path('.local/ec2/compose.env'))
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--snapshot-only', action='store_true')
    mode.add_argument('--sample-seconds', type=int, default=0)
    parser.add_argument('--statements', type=Path, help='save aggregate statement counters with --snapshot-only')
    args = parser.parse_args()
    if args.statements and not args.snapshot_only:
        parser.error('--statements requires --snapshot-only')
    if not 0 <= args.sample_seconds <= 900:
        parser.error('--sample-seconds must be between 0 and 900')
    print('LIVE FLAGS FIRST (decision-engine unset rollups defaults to false)')
    containers = runtime()
    if args.sample_seconds or args.snapshot_only:
        if not database(containers, args.compose_env, args.sample_seconds, statements=args.statements):
            raise SystemExit(1)
        return
    print('\nHISTORICAL LOGS (original step-file mtime minus recorded elapsed time; +/-1s padding)')
    print('Only retained containers are visible; gateway counts include other traffic on the same route.')
    print('Per-scenario pool counters are process-wide and may overlap across requests; do not sum them.')
    for start, end in windows(args.runs):
        for service, entries in containers.items():
            if not entries:
                print(service, 'no retained containers found (or Docker unavailable)')
            for cid, state in entries:
                started = datetime.fromisoformat(state['StartedAt'][:26].rstrip('Z') + '+00:00')
                rc, out = command(['docker', 'logs', '--timestamps', '--since', iso(start), '--until', iso(end), cid], merge_logs=True)
                print(service, cid[:12], '(latest start after window; older logs may be missing)' if started >= end else '')
                if rc or not out.strip():
                    print('  No retained logs or Docker access failed; not evidence of zero errors.')
                else:
                    summarize(out)
    print('\nLIVE CONTAINER RESOURCE SNAPSHOT (not historical)')
    ids = [cid for entries in containers.values() for cid, state in entries if state['Running']]
    if ids:
        rc, out = command(['docker', 'stats', '--no-stream', '--format', '{{.Name}} CPU={{.CPUPerc}} memory={{.MemUsage}}', *ids])
        print(out.rstrip() if rc == 0 and out.strip() else 'Docker stats unavailable')
    else:
        print('No running target containers found')
    print('\nLIVE RDS SNAPSHOT (not historical); pg_stat_statements is cumulative, not per benchmark')
    database(containers, args.compose_env)


if __name__ == '__main__':
    main()
