# PostgreSQL capacity and failover qualification

Keep a single logical database. The RDS design uses a [Multi-AZ PostgreSQL DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/Concepts.MultiAZSingleStandby.html) with a synchronous standby for recovery. A separate [physical read replica](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_PostgreSQL.Replication.ReadReplicas.Configuration.html) can serve historical reports. The deployment defaults to direct writer connections with the existing connection reserve. The tools do not create AWS resources or initiate a failover.

## Local evidence from 16 December 2026

Run `python -B deploy/ec2/qualify_local.py` at the repository root. The lab creates an internal Docker network with no published ports, a PostgreSQL 16 writer, a synchronous standby and an asynchronous reporting replica. Its databases and trust authentication are disposable. The lab removes its labelled containers and network on exit. It needs the cached PostgreSQL 16 and Go 1.27.4 images and populated `fraud-go-mod-cache` and `fraud-go-build-cache` Docker volumes for offline Go tests. See the constants in the script for the exact images.

Two local PostgreSQL 16.15 runs each used 12 clients connected directly to the writer. Each client ran 500 transactions against a fresh dataset of 100,000 accounts. Each transaction updated a random indexed account, read its balance and inserted one history row. The lab verified the history count and the total balance change.

Both runs committed all 6,000 transactions and peaked at 12 sampled connections. The first measured 970.60 database transactions per second at 15.665 ms p95. The repeat measured 714.49 at 27.312 ms p95. These short synthetic benchmarks on a shared development machine cannot predict Wallet throughput or determine an RDS instance size.

The Decision Engine integration tests use direct PostgreSQL connections to check foreign-key rejection, rollback, tenant isolation and committed rule-execution batches.

For recovery, the lab stopped the writer after 100 acknowledged inserts, promoted the synchronous standby and connected explicitly to it. All 100 rows survived, replaying an existing key added no duplicate, and a new row committed. From writer shutdown through verification, the drill took 3.473 seconds on the first run and 3.093 seconds on the repeat. This controlled promotion excludes automatic fault detection, endpoint changes, application retries, in-flight transactions and AWS recovery time.

## Enable the optional reporting endpoint

1. Keep normal migration ordering and apply Decision Engine metadata migration 61 on the writer first. It creates one origin identifier copied by physical replication. A clone made from a backup can inherit it too. Confirm the RDS replica source and database name independently.
2. Provision a dedicated login with no inherited application privileges. Grant only the following report access on the writer after migration. Keep the default application role and trainer role separate. The function used for score bands must also be executable under the database's function grants.

```sql
GRANT USAGE ON SCHEMA core TO report_reader;
GRANT SELECT ON core.reporting_origin, core.scenarios, core.scenario_iterations,
  core.rules, core.rule_performance_hourly, core.rule_performance_anomaly_hourly,
  core.rule_performance_rollup_state, core.case_decision_facts,
  core.case_training_states TO report_reader;
```

3. Store the reporting URI in an owner-only file with the dedicated role, replica DNS endpoint, same database and `sslmode=verify-full`. The launcher supplies the writer's CA bundle. Optional `pool_max_conns` defaults to 2 per Decision Engine API. Allocate a separate reader budget after allowing for administration, other users, CPU and query memory. A case outcome query uses a transaction-local 32 MB work memory setting, which can apply to multiple plan nodes. The launcher checks the sum across replicas against the supplied allocation. The existing writer budget covers the full fallback path.
4. Add these options to the usual staging launcher command, retaining the deployment's other flags.

```sh
python3 deploy/ec2/rds.py up --database-url-file "$WRITER_URI_FILE" \
  --reporting-database-url-file "$READER_URI_FILE" \
  --reporting-connection-budget "$READER_ALLOCATION"
```

Only the Decision Engine API receives `REPORTING_DATABASE_URL` and `REPORTING_DATABASE_MAX_CONNS`. The reader serves authorized scenario performance and historical rule detail requests. Authentication, live scoring, all writes, queues, dashboards, and other reports stay on the writer.

After authorization the API reads the origin, database and WAL position from the writer. It checks recovery state, database, origin and replay position on one reader connection before opening a read-only repeatable-read snapshot. A lagging reader gets two 10 ms retries. The entire replica attempt is bounded at two seconds. A failed attempt discards partial results and reruns the whole report on the writer within the original request deadline. This preserves the existing rollup coverage window. Replication freshness cannot fill unprocessed rollup hours.

Check `report served by replica` at debug level, `report replica attempt failed` by stage, and `decision-engine-reports` sessions on the reader. Verify actual reader use while a report is running. The API remains available when the reader fails, so HTTP success alone cannot establish offload. Docker tests covered authorized reports, denied access, paused replay with changed writer data, resumed replay, an unreachable endpoint, the writer accidentally configured as a reader, and revoked access partway through a report. To roll back, rerun the normal deployment without both reporting options. Leave the additive origin table in place until all readers are disabled.

## Measure a staging candidate

Use a seeded, authorized EC2 staging deployment with normal workers and a representative history. Record the writer class, storage configuration, actual PostgreSQL connection limit and reserves, service counts, pool limits, expected peak traffic and recovery objectives before testing. Repeat at expected peak and an agreed higher level. Use the same dataset and mix for each candidate.

1. Enable Decision Engine database timing and `pg_stat_statements`. Run the [Wallet campaign](../tools/stress-test/README.md) from this revision with a long enough step for the requested number of **complete UTC minutes**, allowing an extra minute for alignment. The collector records a hash of the writer endpoint and port in each statement snapshot. The summarizer carries that fingerprint and the load step timestamps into `database-summary.json`. An older summary without this evidence needs a new run.
2. Wait for CloudWatch publication. Use AWS CLI v2 with a read-only profile allowing `rds:DescribeDBInstances` and `cloudwatch:GetMetricData`. Run the following from the repository root using the agreed thresholds. Omit the final three reader options if testing only the writer.

```sh
python3 deploy/ec2/qualify_rds.py --profile "$PROFILE" --region "$REGION" --writer "$WRITER" size \
  --summary "$RUN/database-summary.json" --min-minutes "$MIN_MINUTES" \
  --target-tps "$TARGET_TPS" --max-decision-ms "$DECISION_P95_MS" --max-e2e-ms "$E2E_P95_MS" \
  --max-queue-s "$QUEUE_S" --max-pool-wait-ms "$MEAN_WAIT_WHEN_EMPTY_MS" \
  --writer-connections "$WRITER_CONNECTION_LIMIT" --max-cpu "$CPU_PERCENT" \
  --min-memory-mib "$FREE_MEMORY_MIB" --min-storage-gib "$FREE_STORAGE_GIB" \
  --reader "$READER" --reader-connections "$READER_CONNECTION_LIMIT" --max-lag-s "$LAG_S" \
  > capacity.json
```

3. Treat a nonzero exit as failed bounds or incomplete evidence. The tool requires the expected Multi-AZ writer with backups, an exact campaign endpoint match, optional same-region reader sourced from that instance, sufficient database samples, no campaign gaps and complete minute-level [CloudWatch metrics](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/rds-metrics.html). It checks throughput and latency bounds, zero request errors, peak due queue age, zero due work in the final sample, the worst per-API mean pool wait when empty, CPU, memory and storage headroom, connections, and reader lag when enabled. Zero due work excludes jobs already running.
4. Inspect statement deltas and database waits alongside peak one-minute average throughput, IOPS, latency, disk queue depth and swap usage. Identify the limiting resource before changing class, storage or queries. Verify active historical reports on the reader separately. Repeat under sustained load, including a reader outage. Choose the smallest tested configuration that meets all targets consistently with headroom. A passing capacity file alone cannot qualify failover, query performance or future growth.

## Observe a controlled staging failover

From a trusted host with `psql` access and the writer's private URI file including its CA, start the read-only observer.

```sh
python3 deploy/ec2/qualify_rds.py --profile "$PROFILE" --region "$REGION" --writer "$WRITER" watch \
  --database-url-file "$WRITER_URI_FILE" --max-gap-s "$RECOVERY_TARGET_S" \
  --timeout-s 900 > recovery.json
```

After the baseline is established, a separately authorized operator can follow the [RDS reboot with failover procedure](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_RebootInstance.html) in the approved staging window. Record committed canary IDs and drain writes before the controlled reboot. Never run this drill against production as part of this procedure.

The observer reconnects by verified DNS and starts a read-write transaction that it rolls back. It measures the gap between the last writable probe on the old address and the first on a new address. It also requires a changed Availability Zone on the same RDS resource and a successful follow-up probe. DNS, probe cadence and connection timeouts affect this number. Confirm application recovery separately with a fresh login, an idempotent synthetic decision, reconciliation of acknowledged IDs, no duplicate decisions, working workers and drained queues. Record the first successful end-to-end response and repeat the sustained test. If recovery misses its objective, stop the load and investigate before rollout.

Run offline checks with `python -B -m unittest discover -s deploy/ec2 -p test_qualify_rds.py`. No RDS instance selection, AWS failover time, live reader traffic or production capacity has been verified by the Docker lab.
