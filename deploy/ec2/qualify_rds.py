"""Collect read-only evidence for one RDS PostgreSQL Multi-AZ DB instance drill."""
import argparse
from datetime import datetime, timedelta, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import time

from rds import Parser, connection, read_private_url


# Use full aligned one-minute periods. Latency, IOPS and throughput are peaks
# of minute averages. They do not represent per-query tail latency.
METRICS = {
    "CPUUtilization": "Maximum", "FreeableMemory": "Minimum", "SwapUsage": "Maximum",
    "DatabaseConnections": "Maximum", "FreeStorageSpace": "Minimum",
    "ReadIOPS": "Average", "WriteIOPS": "Average", "ReadThroughput": "Average",
    "WriteThroughput": "Average", "ReadLatency": "Average", "WriteLatency": "Average",
    "DiskQueueDepth": "Average",
}


def utc(value):
    dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if dt.tzinfo is None:
        raise ValueError("timestamps must include a UTC offset")
    return dt.astimezone(timezone.utc)


def aws(args, *params):
    cmd = ["aws", "--region", args.region, "--profile", args.profile, "--output", "json",
           "--no-cli-pager", *params]
    return json.loads(subprocess.run(cmd, check=True, capture_output=True, timeout=60).stdout)


def instance(args, name, source=None):
    db, = aws(args, "rds", "describe-db-instances", "--db-instance-identifier", name)["DBInstances"]
    if (db["DBInstanceIdentifier"] != name or db["Engine"] != "postgres" or
            db["DBInstanceStatus"] != "available" or db.get("DBClusterIdentifier") or
            db.get("ReadReplicaSourceDBInstanceIdentifier") != source):
        raise ValueError(f"unexpected engine, status, cluster or replication source for {name}")
    if not source and (not db["MultiAZ"] or db["BackupRetentionPeriod"] < 1):
        raise ValueError("writer must be a Multi-AZ PostgreSQL instance with backups enabled")
    return db


def sample(args, name, start, end, reader=False):
    metrics = dict(METRICS)
    if reader:
        metrics["ReplicaLag"] = "Maximum"
    queries = []
    for metric, stat in metrics.items():
        definition = dict(Namespace="AWS/RDS", MetricName=metric,
                          Dimensions=[dict(Name="DBInstanceIdentifier", Value=name)])
        queries.append(dict(Id="m" + metric, MetricStat=dict(Metric=definition, Stat=stat, Period=60)))
    data = aws(args, "cloudwatch", "get-metric-data", "--metric-data-queries", json.dumps(queries),
               "--start-time", start.isoformat(), "--end-time", end.isoformat())
    expected = {start + timedelta(minutes=i) for i in range((end-start)//timedelta(minutes=1))}
    values = {}
    for series in data["MetricDataResults"]:
        key = series["Id"][1:]
        points = series["Values"]
        if (key not in metrics or key in values or series["StatusCode"] != "Complete" or
                len(points) != len(expected) or {utc(t) for t in series["Timestamps"]} != expected or
                not all(math.isfinite(v) and v >= 0 for v in points)):
            raise ValueError(f"incomplete or invalid {key} metrics for {name}")
        values[key] = (min if metrics[key] == "Minimum" else max)(points)
    if data.get("Messages") or values.keys() != metrics.keys():
        raise ValueError(f"missing CloudWatch measurements for {name}")
    return values


def size(args):
    summary = json.loads(args.summary.read_text(encoding="utf8"))
    begin, finish = utc(summary["started_at"]), utc(summary["ended_at"])
    first = begin.replace(second=0, microsecond=0)
    if first < begin:
        first += timedelta(minutes=1)
    last = finish.replace(second=0, microsecond=0)
    if last-first < timedelta(minutes=args.min_minutes) or last-first > timedelta(hours=24):
        raise ValueError("need the requested number of complete minutes and at most 24 hours")
    if (summary["gaps"] or summary["samples"] < (finish-begin).total_seconds()/3 or
            not summary["replicas"] or not isinstance(summary["queues"], dict) or
            not isinstance(summary["last_sample_due"], list) or not summary["requests"]):
        raise ValueError("incomplete campaign evidence")
    writer = instance(args, args.writer)
    endpoint = "{Address}:{Port}".format(**writer["Endpoint"])
    if summary.get("endpoint_sha256") != hashlib.sha256(endpoint.encode()).hexdigest():
        raise ValueError("campaign evidence must come from this exact writer endpoint")
    instances = [writer]
    if args.reader:
        instances.append(instance(args, args.reader, args.writer))
    checks = {}
    observed = {}

    def check(key, actual, limit, minimum=False):
        if not math.isfinite(actual) or actual < 0:
            raise ValueError(f"invalid {key} measurement")
        observed[key] = actual
        checks[key] = dict(limit=limit, direction="min" if minimum else "max",
                           passed=actual >= limit if minimum else actual <= limit)

    check("errors", summary["errors"], 0)
    check("tps", summary["tps"], args.target_tps, True)
    check("decision_p95_ms", summary["decision_p95_ms"], args.max_decision_ms)
    check("e2e_p95_ms", summary["e2e_p95_ms"], args.max_e2e_ms)
    check("peak_queue_age_s", max((q["peak_age_s"] for q in summary["queues"].values()), default=0), args.max_queue_s)
    check("last_due", sum(q["due"] for q in summary["last_sample_due"]), 0)
    check("worst_mean_pool_wait_when_empty_ms",
          max(r["pool_wait_ms"]/r["empty_acquires"] if r["empty_acquires"] else 0
              for r in summary["replicas"].values()), args.max_pool_wait_ms)
    evidence = {}
    for db in instances:
        name = db["DBInstanceIdentifier"]
        is_reader = name != args.writer
        metrics = sample(args, name, first, last, is_reader)
        details = ("DBInstanceClass", "EngineVersion", "MultiAZ", "AvailabilityZone", "StorageType",
                   "AllocatedStorage", "Iops", "StorageThroughput", "BackupRetentionPeriod", "DbiResourceId")
        evidence[name] = dict(configuration={k: db[k] for k in details if k in db}, metrics=metrics)
        check(name + ".cpu_percent", metrics["CPUUtilization"], args.max_cpu)
        check(name + ".free_memory_mib", metrics["FreeableMemory"]/2**20, args.min_memory_mib, True)
        check(name + ".free_storage_gib", metrics["FreeStorageSpace"]/2**30, args.min_storage_gib, True)
        check(name + ".connections", metrics["DatabaseConnections"],
              args.reader_connections if is_reader else args.writer_connections)
        if is_reader:
            check(name + ".lag_seconds", metrics["ReplicaLag"], args.max_lag_s)
    return dict(bounds_met=all(c["passed"] for c in checks.values()), region=args.region,
                cloudwatch_start=first.isoformat(), cloudwatch_end=last.isoformat(), instances=evidence,
                campaign=str(args.summary), observed=observed, checks=checks)


def probe(params):
    # Explicit command arguments override ambient PGHOST/PGSERVICE. Start a
    # writable transaction and roll it back without touching application data.
    host, port, db, user, password, ca, _ = params
    env = {k: v for k, v in os.environ.items() if not k.startswith("PG")}
    env.update(PGPASSWORD=password, PGSSLMODE="verify-full", PGSSLROOTCERT=ca, PGCONNECT_TIMEOUT="2")
    try:
        result = subprocess.run(["psql", "-XqAtw", "-v", "ON_ERROR_STOP=1", "-h", host, "-p", str(port),
                                 "-d", db, "-U", user, "-c", "BEGIN READ WRITE; "
                                 "SELECT inet_server_addr() WHERE NOT pg_is_in_recovery(); ROLLBACK;"],
                                env=env, text=True, capture_output=True, timeout=4)
    except subprocess.TimeoutExpired:
        return None
    return result.stdout.strip() if result.returncode == 0 else None


def watch(args, parser):
    db = instance(args, args.writer)
    params = connection(parser, read_private_url(parser, args.database_url_file), require_ca=True)
    if params[:2] != (db["Endpoint"]["Address"], db["Endpoint"]["Port"]):
        raise ValueError("the URI must use the exact writer endpoint and port")
    old = probe(params)
    if not old:
        raise ValueError("no writable baseline connection")
    print("Baseline established. Waiting for an independently initiated staging failover.", file=sys.stderr, flush=True)
    start = previous = time.monotonic()
    failures = 0
    while time.monotonic()-start < args.timeout_s:
        time.sleep(1)
        current = probe(params)
        now = time.monotonic()
        if not current:
            failures += 1
        elif current == old:
            previous = now
        else:
            gap = now-previous
            while time.monotonic()-start < args.timeout_s:
                status, = aws(args, "rds", "describe-db-instances",
                               "--db-instance-identifier", args.writer)["DBInstances"]
                if (status["DBInstanceStatus"] == "available" and status["MultiAZ"] and
                        status["DbiResourceId"] == db["DbiResourceId"] and
                        status["AvailabilityZone"] != db["AvailabilityZone"] and probe(params) == current):
                    return dict(bounds_met=gap <= args.max_gap_s, writer=args.writer, failed_probes=failures,
                                before_zone=db["AvailabilityZone"], after_zone=status["AvailabilityZone"],
                                writer_probe_gap_s=round(gap, 3), max_gap_s=args.max_gap_s)
                time.sleep(5)
            break
    raise ValueError("no confirmed AZ change with writable recovery before timeout")


def positive(value):
    n = float(value)
    if not math.isfinite(n) or n <= 0:
        raise argparse.ArgumentTypeError("expected positive value")
    return n


def main():
    parser = Parser(description=__doc__)
    parser.add_argument("--profile", required=True)
    parser.add_argument("--region", required=True)
    parser.add_argument("--writer", required=True)
    sub = parser.add_subparsers(dest="command", required=True)
    sizing = sub.add_parser("size")
    sizing.add_argument("--summary", required=True, type=Path)
    sizing.add_argument("--reader")
    sizing.add_argument("--reader-connections", type=positive)
    sizing.add_argument("--max-lag-s", type=positive)
    for key in ("target-tps", "max-decision-ms", "max-e2e-ms", "max-queue-s", "max-pool-wait-ms",
                "writer-connections", "max-cpu", "min-memory-mib", "min-storage-gib", "min-minutes"):
        sizing.add_argument("--" + key, required=True, type=positive)
    watcher = sub.add_parser("watch")
    watcher.add_argument("--database-url-file", required=True, type=Path)
    watcher.add_argument("--max-gap-s", required=True, type=positive)
    watcher.add_argument("--timeout-s", default=900, type=positive)
    args = parser.parse_args()
    if args.command == "size":
        if (args.reader and (not args.reader_connections or not args.max_lag_s)) or args.max_cpu > 100:
            parser.error("supply reader connection and lag bounds for --reader and a CPU limit at most 100")
        report = size(args)
    else:
        report = watch(args, parser)
    print(json.dumps(report, indent=2))
    return 0 if report["bounds_met"] else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, KeyError, TypeError, OverflowError, subprocess.SubprocessError) as exc:
        sys.exit(f"Evidence unavailable ({type(exc).__name__}): {exc}" if type(exc) is ValueError
                 else f"Evidence unavailable ({type(exc).__name__}). Check inputs, CLI access and complete data.")
