"""Disposable local PostgreSQL failover, historical reader and direct transaction drill."""
import argparse
import json
from pathlib import Path
import re
import subprocess
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
POSTGRES = "postgres:16"
GO = "golang:1.27.4"
WORKLOAD = r"""
\set account random(1, 100000)
BEGIN;
UPDATE pgbench_accounts SET abalance = abalance + 1 WHERE aid = :account;
SELECT abalance FROM pgbench_accounts WHERE aid = :account;
INSERT INTO pgbench_history (aid, delta, mtime) VALUES (:account, 1, CURRENT_TIMESTAMP);
COMMIT;
"""


def docker(*args, stdin=None, timeout=90):
    result = subprocess.run(["docker", *args], input=stdin, capture_output=True, text=True,
                            encoding="utf-8", errors="replace", timeout=timeout)
    if 'go' in args and 'test' in args:
        result.stdout = '\n'.join(line for line in result.stdout.splitlines() if ' INFO ' not in line)
    if result.returncode:
        raise RuntimeError(result.stdout[-4000:] + result.stderr[-1500:])
    return result.stdout.strip()


class Lab:
    def __init__(self):
        self.name = "fraud-db-lab-" + uuid.uuid4().hex[:12]
        self.containers = {}

    def start(self, alias, *args):
        self.containers[alias] = docker(
            "run", "-d", "--rm", "--name", self.name + "-" + alias,
            "--network", self.name, "--network-alias", alias, "--label", "fraud.db.lab=" + self.name, *args)

    def sql(self, alias, statement):
        return docker("exec", "-i", self.containers[alias], "psql", "-XqAt", "-v", "ON_ERROR_STOP=1",
                      "-h", "127.0.0.1", "-p", "5432",
                      "-U", "postgres", "-d", "review", stdin=statement, timeout=10)

    def wait(self, alias, query="SELECT 1"):
        deadline = time.monotonic() + 60
        last = ""
        while time.monotonic() < deadline:
            try:
                last = self.sql(alias, query)
                if last == "1":
                    return
            except RuntimeError as err:
                last = str(err)
            time.sleep(.25)
        raise RuntimeError(f"{alias} not ready {last}\n" + docker("logs", "--tail", "10", self.containers[alias]))

    def initialize(self):
        # Trust authentication is confined to this random internal Docker network.
        self.start("writer", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=review", POSTGRES)
        self.wait("writer")
        docker("exec", self.containers["writer"], "sh", "-ec",
               'echo "host replication postgres all trust" >> "$PGDATA/pg_hba.conf"')
        self.sql("writer", "SELECT pg_reload_conf(); CREATE ROLE report_reader LOGIN;")
        for name in ("ha", "reader"):
            self.start(name, "--user", "postgres", "--entrypoint", "bash", POSTGRES, "-ec",
                       f'pg_basebackup -d "host=writer user=postgres application_name={name}" '
                       '-D /tmp/standby -X stream -R -c fast; exec postgres -D /tmp/standby')
            self.wait(name, "SELECT pg_is_in_recovery()::int")
        self.sql("writer", "ALTER SYSTEM SET synchronous_standby_names='ha'; SELECT pg_reload_conf();")
        self.wait("writer", """SELECT (count(*)=2 AND bool_or(application_name='ha' AND sync_state='sync')
          AND bool_or(application_name='reader' AND sync_state='async'))::int
          FROM pg_stat_replication WHERE state='streaming'""")
        print("Synchronous standby and asynchronous reader ready", flush=True)

    def integration(self):
        tests = ("TestReportingDockerLab", "TestIntegrationRuleExecutionBatch",
                 "TestIntegrationRulePerformanceRollupCountingRuleAndIsolation")
        args = ["run", "--rm", "--network", self.name, "--name", self.name + "-go", "--label", "fraud.db.lab=" + self.name,
                "--mount", f"type=bind,source={ROOT / 'backend'},target=/src,readonly",
                "-v", "fraud-go-build-cache:/root/.cache/go-build", "-v", "fraud-go-mod-cache:/go/pkg/mod",
                "-w", "/src/decision-engine-service", "-e", "GOTOOLCHAIN=local", "-e", "GOPROXY=off",
                "-e", "FRAUD_DB_LAB=isolated",
                "-e", "DECISION_ENGINE_TEST_DATABASE_URL=postgres://postgres@writer:5432/review?sslmode=disable",
                GO, "go", "test", "-count=1", "-timeout=4m", "-v", "./internal/service",
                "-run", "^(" + "|".join(tests) + ")$"]
        result = docker(*args, timeout=360)
        print(result, flush=True)
        for name in tests:
            if f"--- PASS: {name} " not in result:
                raise RuntimeError(f"missing test evidence for {name}")

    def benchmark(self, clients, transactions):
        writer = self.containers["writer"]
        docker("exec", writer, "pgbench", "-i", "-s", "1", "-U", "postgres", "review")
        docker("exec", "-i", writer, "sh", "-ec", "cat >/tmp/workload.sql", stdin=WORKLOAD)
        script = f"""
PGAPPNAME=db_lab_direct pgbench -h writer -p 5432 -n -U postgres -c {clients} -j 3 -t {transactions} -M extended \
 -f /tmp/workload.sql -l --log-prefix=/tmp/db_lab_direct review >/tmp/result &
pid=$!
while kill -0 "$pid" 2>/dev/null; do
  psql -XAt -U postgres -d review -c "SELECT count(*) FROM pg_stat_activity
    WHERE datname='review' AND application_name='db_lab_direct' AND backend_type='client backend'"
  sleep .1
done
wait "$pid"
cat /tmp/result
awk '{{print $3}}' /tmp/db_lab_direct.* | sort -n | awk 'NR=={(clients*transactions*95+99)//100} {{print "p95_us", $1}}'
"""
        output = docker("exec", writer, "sh", "-ec", script, timeout=180)
        total = clients * transactions
        committed = self.sql("writer", "SELECT count(*), (SELECT sum(abalance) FROM pgbench_accounts) FROM pgbench_history")
        if committed != f"{total}|{total}" or f"{total}/{total}" not in output:
            raise RuntimeError(f"commit mismatch {committed}\n{output[-800:]}")
        peak = max(int(x) for x in output.splitlines() if x.isdigit())
        if not 0 < peak <= clients:
            raise RuntimeError(f"unexpected sampled server connection count ({peak})")
        return {"clients": clients, "committed": total, "sampled_peak_backends": peak,
                "tps": round(float(re.search(r"tps = ([\d.]+)", output)[1]), 2),
                "p95_ms": int(re.search(r"p95_us (\d+)", output)[1]) / 1000}

    def failover(self):
        self.sql("writer", """CREATE TABLE public.qualification (id integer PRIMARY KEY);
                              INSERT INTO public.qualification SELECT generate_series(1, 100);""")
        start = time.monotonic()
        docker("stop", "-t", "10", self.containers["writer"])
        del self.containers["writer"]
        docker("exec", "-u", "postgres", self.containers["ha"], "pg_ctl", "-D", "/tmp/standby", "promote")
        self.wait("ha", "SELECT (NOT pg_is_in_recovery())::int")
        found = self.sql("ha", """INSERT INTO public.qualification VALUES (100), (101) ON CONFLICT DO NOTHING;
            SELECT count(*),min(id),max(id) FROM public.qualification""")
        if found != "101|1|101":
            raise RuntimeError("committed canary mismatch after promotion")
        return {"acknowledged": 100, "confirmed": 100, "new_write": True,
                "manual_stop_to_verified_write_s": round(time.monotonic() - start, 3)}

    def run(self, clients, transactions):
        docker("network", "create", "--internal", self.name)
        print(f"Isolated network {self.name}", flush=True)
        try:
            self.initialize()
            self.integration()
            report = {"database": self.sql("writer", "SHOW server_version"),
                      "direct": self.benchmark(clients, transactions),
                      "promotion": self.failover()}
            print(json.dumps(report, indent=2), flush=True)
        finally:
            # Collect only containers attached to our private network, including
            # a test runner interrupted by a timeout.
            ids = docker("ps", "-aq", "--filter", "network=" + self.name, "--filter", "label=fraud.db.lab=" + self.name).split()
            if ids:
                docker("rm", "-f", *ids)
            docker("network", "rm", self.name)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--clients", type=int, default=12)
    parser.add_argument("--transactions", type=int, default=500, help="Transactions per client")
    args = parser.parse_args()
    if not 3 <= args.clients <= 64 or not 100 <= args.transactions <= 10000:
        parser.error("use 3-64 clients and 100-10000 transactions per client")
    Lab().run(args.clients, args.transactions)
