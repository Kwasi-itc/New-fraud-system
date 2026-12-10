# RDS checks for demo and stress runs

These are the read-only replacements for the local demo's PostgreSQL checks. Run them from a workstation or runner with private network access to your RDS PostgreSQL endpoint. They use a host `psql` client (no Compose, Docker, demo state or local database). They do not deploy the platform, run migrations, seed tenants, or generate traffic.

## Status

```sh
python3 tools/rds-demo/rds-demo.py status \
  --host your-instance.region.rds.amazonaws.com --port 5432 \
  --database fraud --user fraud_test_observer --tenant-id "$TENANT_ID" \
  --ssl-root-cert /path/to/rds-ca-bundle.pem --pgpass-file /path/to/observer.pgpass
```

`status` returns JSON with the selected tenant's last decision timestamp (null if none) and whether it currently has any pending rollup deltas. `wait-rollups` takes the same flags plus `--timeout` and `--interval` in seconds, for example `--timeout 120 --interval 5`. It returns exit code 0 when the queue is observed empty, 2 on a wait timeout or invalid CLI usage, and 1 on a connection or query error. Stop traffic first if you want to measure draining. An empty delta queue is a point-in-time observation, not proof that a backfill, profile refresh, or monitor evaluation is finished.

## Credentials and permissions

- Supply an RDS CA bundle and the endpoint hostname that matches the server certificate. TLS uses `verify-full` and does not fall back to unverified connections. Use the writer endpoint when replication lag would skew a drain check.
- Prefer passing `--pgpass-file` (owner-only permissions, such as `chmod 600`) for automation, or `--prompt-password` for interactive use. A libpq password file contains `host:port:database:user:password`. The CLI also accepts `--password` as requested, but its value can be exposed in shell history and process listings. The script does not echo it or pass it on the `psql` command line.
- Use a dedicated read-only database role, not the RDS master or app writer. It needs `CONNECT` to the database, `USAGE` on `core` and `core_ingestion`, and `SELECT` on `core.decisions` and `core_ingestion.rollup_pending_deltas_v1`. The commands scope SQL to `--tenant-id`; that is a query filter, not authorization for the database role. Do not grant cross-tenant database access to tenant end users.
- All queries run inside read-only transactions with statement and lock timeouts. No deployment or secret files are changed.

This tool never writes to the database. The EC2 demo history command uses its
`rollup-backlog` check with a private URL file and the deployment's saved RDS target.
Use platform APIs for writes and keep seed, history replay, and attack simulation
off production tenants. Run synthetic workloads against an isolated test deployment.

Run the CLI tests with `python3 -m unittest discover -s tools/rds-demo/tests -v`.
