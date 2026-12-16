# Deploying the `statistical-intelligence` branch

Operator guide for rolling this branch out over an existing installation: migration
and binary order, new settings per service, the database-wide connection budget,
and the runbooks for the optional components (network-owner database, anomaly
trainer, case training-state callbacks). It collects what the service READMEs
specify; where they disagree with this page, the service README is authoritative
and this page should be corrected.

Sources: `backend/RIVER_QUEUE_MIGRATION_PLAN.md`, the READMEs of
`ingestion-service`, `decision-engine-service`, `case-manager-service` and
`tools/anomaly-trainer`, `case-manager-service/TRAINING_STATE_CONTRACT.md`,
`docs/authentication/operations.md`, and each service's configuration code
(`internal/app/config.go` and equivalents) at the branch head (`5cfd75f`).

What this page is: deployment wiring and instructions. Compose files and the EC2
scripts were updated and validated with `docker compose config`; nothing here has
been exercised on a running deployment. Measure before and after on your own
hardware (the benchmark matrix in
`backend/stress-tests/statistical_intelligence_bench/README.md` is designed for
that).

## 1. What changes

| Area | Change on this branch |
| :--- | :--- |
| Queues | Every River-using service owns a River schema: `ingestion_queue`, `data_model_queue`, `decision_queue`, `screening_queue`, `case_queue`. `<service>-migrate up` creates it and moves the service's queued jobs out of the legacy default schema. |
| ingestion | Migrations `000005`–`000015`: rollups, entity profiles, seen-value sets and record markers, definition views, monitor read views, pipeline hardening, idempotent definition creation (`000013`), resumable chunked backfill (`000014`, `000015`). Rollup worker on queues `rollups` and `rollup_apply` (new), apply interval 5 s (was 15 s), worker pool minimum 5 (was 4), backfill worker timeout 30 min (was 1 h). |
| decision-engine | Migrations `000033`–`000050`: risk signals, training exclusions, anomaly model registry, training/shadow/approval, monitors and monitor hardening (replay jobs), feature-set metadata (`000047`), indexes for the open-signal summary, test-run retention and test-run statistics (`000048`–`000050`). New statistical rule functions, `IPASN`/`IPASOrg`, anomaly scoring, monitors with replay/dry-run, test-run retention job. |
| case-manager | Migrations `000016`–`000018`: training-state events, monitor signal intake, monitor case reads. New worker lane `case_training_state`. |
| auth / platform-auth | New service identity `anomaly-trainer`; `case-manager-service` and `case-manager-worker` gain `training-exclusions:case-events`. The trust ring must be regenerated. |
| New components | `tools/anomaly-trainer` (compose overlay), `tools/incident-log-loader` (operator CLI), optional ASN database mount. |

## 2. Deploy order

Compose implements the migration part of this order: every API and worker
`depends_on` all six `*-migrate` jobs completing successfully, so
`docker compose up` (and `deploy/ec2/run.sh up`) runs every migration before any
new binary starts. The order matters when you roll services one at a time or run
migrations by hand.

1. **Back up** the shared database and the private identity directory
   (`deploy/ec2/run.sh backup` on EC2). Check the connection budget (section 4)
   for the new settings before starting anything.
2. **Regenerate the platform trust ring** (section 6.2, steps 1–2). It is needed
   for the new `anomaly-trainer` identity and for the new capability of the case
   manager's identities. Existing keys are preserved.
3. **Apply migrations** (each runner is independent and idempotent):
   - `ingestion-migrate up` through **000015**. The decision-engine binaries read
     ingestion's views at run time: definition views (000007), record markers
     (000008), monitor read views (000009/000010), the approximate-marker columns
     (000011). Without them statistical functions and monitor polls fail at run
     time rather than at startup. 000012 is the marker pair index that keeps
     ingest overhead bounded. 000014 adds `rollup_deltas.source_object_id`; roll
     every ingestion replica (API and worker) to this branch before relying on
     chunked backfills: a backfill that finds a pending delta without a source
     record (written by an older replica) restarts itself and logs a warning.
     000012 and 000015 build indexes `CONCURRENTLY` (single-statement files).
   - `decision-engine-migrate up` through **000050**. Ingestion's training-exclusion
     consumer reads `core.training_exclusions_v1` (000036); without it each
     consumer run fails with a clear error and changes nothing. 000048–000050
     build indexes `CONCURRENTLY` (single-statement files); an interrupted build
     leaves an INVALID index to drop before re-running.
   - `case-manager-migrate up` through **000018**. Saving a monitor with a case
     route before 000017 fails with `503 case_manager_unavailable`; monitors
     without a case route save normally. 000016 creates the training-state triggers.
   - `data-model-migrate up` and `screening-migrate up` (no new SQL migrations, but
     the River schema cut-over below).
   - Migrations take `lock_timeout` 5 s on the tables they alter. Decision-engine
     000044 creates a statement-level trigger on `core.decisions` (SHARE ROW
     EXCLUSIVE for the DDL only). Measure duration on a restored copy.
4. **River per-service schema cut-over** (`RIVER_QUEUE_MIGRATION_PLAN.md`,
   "Rollout for an existing deployment"). Per service, in any order:
   run its `migrate up` (step 3), start the new worker replicas, roll the API
   replicas, stop the old workers with SIGTERM, then run `migrate up` again until
   it logs `remaining_running=0 remaining_queued=0`. Stale `running` jobs move
   after 3 h (ingestion), about 1 h (data-model), 1 h 10 min (decision-engine),
   1 h 05 min (screening). Keep the old/new overlap short. Rolling back after jobs
   entered a service schema strands them (see the plan). The legacy
   `public.river_*` tables are not dropped.
5. **Start binaries** in this order:
   1. ingestion API and worker (`ENABLE_ROLLUP_AGGREGATES` identical on both);
   2. decision-engine API and worker (worker queues: section 3);
   3. case-manager API and worker; screening and data-model as usual;
   4. frontend.
6. **Restart receivers** that must load the regenerated trust ring
   (section 6.2 step 3) if they were not restarted in step 5.
7. **Optional components**, each independently: ASN database (section 6.1),
   anomaly trainer (6.2), training-state callbacks (6.3). Each one is off until
   configured.
8. **Verify**: every `/readyz`; `GET /v1/service-info` on the decision engine
   (`asn_lookup_enabled`); the River cut-over logs; the ingestion worker's
   `rollup_pipeline_enabled` startup field and the absence of the
   "`WORKER_DATABASE_MAX_CONNS is below the rollup pipeline's recommended minimum`"
   warning; the decision-engine worker's monitor startup lines (no
   `MONITOR_CASE_INTAKE_URL is not set` warning unless intended).

## 3. New settings per service

Only settings introduced or changed on this branch; defaults are the code
defaults. "Compose" lists what `docker-compose.yml` (and `docker-compose.ec2.yml`)
now passes. Full tables are in the cited README sections.

### ingestion-service (README "Rollup worker settings", "Training exclusions")

| Setting | Default | Notes |
| :--- | :--- | :--- |
| `ENABLE_ROLLUP_AGGREGATES` | `false` | Turns on rollups/profiles/seen-value sets (API and worker must agree). Compose: `${ENABLE_ROLLUP_AGGREGATES:-false}` on both. Required for statistical functions and monitors over rollups. |
| `ROLLUP_QUEUE_NAME` / `ROLLUP_QUEUE_WORKERS` | `rollups` / `1` | Backfill, reconcile, retention, profile refresh, exclusion consumer, marker backfill. |
| `ROLLUP_APPLY_QUEUE_NAME` / `ROLLUP_APPLY_QUEUE_WORKERS` | `rollup_apply` / `1` | New dedicated queue: delta apply and urgent profile refresh. Must differ from `ROLLUP_QUEUE_NAME`. |
| `ROLLUP_APPLY_INTERVAL` | `5s` (was `15s`) | |
| `WORKER_DATABASE_MAX_CONNS` (worker) | code `4`; compose now `5` | Minimum with rollups: `3 + ROLLUP_QUEUE_WORKERS + ROLLUP_APPLY_QUEUE_WORKERS` = 5. Compose: `${INGESTION_WORKER_DATABASE_MAX_CONNS:-${WORKER_DATABASE_MAX_CONNS:-5}}`. |
| `PROFILE_REFRESH_INTERVAL`, `PROFILE_URGENT_REFRESH_INTERVAL`, `PROFILE_REFRESH_BATCH_SIZE` | `1h`, `10s`, `200` | |
| `SEEN_MARKER_BACKFILL_INTERVAL`, `SEEN_MARKER_BACKFILL_BATCH_SIZE` | `1m`, `1000` | |
| `ROLLUP_RECONCILE_SAMPLE_LIMIT` | `50` | |
| `TRAINING_EXCLUSION_CONSUME_INTERVAL` | `5s` (was `30s`) | Plus `_FEED_BATCH_SIZE` 500, `_EXPANSION_BATCH_SIZE` 500, `_CHUNK_SCAN_ROWS` 10000, `_MAX_BATCHES_PER_RUN` 200. |

### decision-engine-service (README "Environment", "Training exclusions", "Anomaly model plumbing", "Monitors")

| Setting | Default | Notes |
| :--- | :--- | :--- |
| `GEOIP_ASN_MMDB_PATH` | empty (off) | Section 6.1. API and worker. Set but unreadable stops the process. |
| `RISK_STATE_PRUNE_INTERVAL` / `_BATCH_SIZE` / `_MAX_BATCHES` / `RISK_STATE_EXPIRED_RETENTION` / `RISK_STATE_PRUNE_QUEUE_NAME` | `15m` / `1000` / `50` / `24h` / `risk_state_prune` | Worker. |
| `TRAINING_EXCLUSION_SEQUENCE_INTERVAL` / `_BATCH_SIZE` / `_MAX_BATCHES` / `_QUEUE_NAME` | `10s` / `1000` / `50` / `training_exclusion_sequence` | Worker. |
| `ANOMALY_REGISTRY_POLL_INTERVAL`, `ANOMALY_FEATURE_LOG_RETENTION_DAYS`, `ANOMALY_FEATURE_LOG_PREMAKE_DAYS` | `5s`, `90`, `14` | API and worker. |
| `ANOMALY_PARTITION_INTERVAL` / `ANOMALY_PARTITION_QUEUE_NAME` | `1h` / `anomaly_feature_log_partitions` | Worker. |
| `ANOMALY_SHADOW_SCORING_ENABLED`, `ANOMALY_SHADOW_BUFFER`, `ANOMALY_SHADOW_SCORE_RETENTION_DAYS` | `true`, `8192`, `30` | |
| `ANOMALY_TRAINING_SCHEDULE_INTERVAL`, `ANOMALY_GATE_INTERVAL` | `15m`, `15m` | Worker. |
| `ANOMALY_PROMOTION_QUEUE_NAME`, `ANOMALY_BACKFILL_QUEUE_NAME` | `anomaly_promotion`, `anomaly_feature_backfill` | Worker, one River worker each. `ANOMALY_BACKFILL_INTERVAL` 1m, `ANOMALY_BACKFILL_BATCH_SIZE` 500. |
| `MONITORS_ENABLED` | `true` | Worker. |
| `MONITOR_QUEUE_WORKERS` / `MONITOR_REPLAY_QUEUE_WORKERS` | `4` / `2` | Worker; plus one maintenance and one delivery worker. |
| `MONITOR_QUEUE_NAME` / `_MAINTENANCE_` / `_DELIVERY_` / `_REPLAY_QUEUE_NAME` | `monitors` / `monitor_maintenance` / `monitor_delivery` / `monitor_replay` | Distinct. |
| `MONITOR_CASE_INTAKE_URL` | unset in code; compose now `http://case-manager-service:8086` | Case-manager base URL for monitor signals (`POST /internal/v1/monitor-signals`). Unset: deliveries stay pending and fail `case_delivery_failed` after the retry budget. Compose uses `${MONITOR_CASE_INTAKE_URL-…}`: set it to an empty value to disable. |
| Other `MONITOR_*` (schedule, lease, catch-up, late grace, retention, replay limits) | see README "Monitors → Configuration and resource budget" | |

### case-manager-service (README "Training-state callbacks", `TRAINING_STATE_CONTRACT.md`)

| Setting | Default | Notes |
| :--- | :--- | :--- |
| `TRAINING_STATE_DECISION_ENGINE_URL` (worker) | empty (off) | Compose maps `CASE_TRAINING_STATE_DECISION_ENGINE_URL`. Section 6.3. |
| `TRAINING_STATE_BATCH_SIZE` | `20` | 1–100. |

### anomaly-trainer (`tools/anomaly-trainer/README.md` "Configuration")

`ANOMALY_TRAINER_DATABASE_URL` (required by the overlay), optional
`ANOMALY_TRAINER_DECISION_ENGINE_URL`, `ANOMALY_TRAINER_SERVICE_CONFIG_FILE`,
`ANOMALY_TRAINER_MEMORY_LIMIT` (default `1536m`).

### Compose-level host settings added

`GEOIP_ASN_MMDB_PATH`, `GEOIP_ASN_MMDB_HOST_DIR` (default `./.local/geoip-asn`),
`ENABLE_ROLLUP_AGGREGATES`, `INGESTION_WORKER_DATABASE_MAX_CONNS`,
`MONITOR_CASE_INTAKE_URL`, the `DECISION_*_QUEUE_WORKERS` keys and the
`*_DATABASE_POOL_MAX_CONNS` URL caps of section 4.1. On EC2 put them in `.local/ec2/compose.env`
(`configure` preserves keys it does not manage; the pool sizes it manages are
listed in section 4.3).

## 4. Database-wide connection budget

All APIs and workers share one PostgreSQL server (one logical database `fraud`;
Keycloak uses schema `keycloak` in it). The budget is the sum, over every process
replica, of its pool maximum. Pools open connections lazily, so this is the
worst case under load, which is what must fit.

### 4.1 Pool defaults per process

`D` is the pgx pool default when neither a setting nor the URL's
`pool_max_conns` fixes it: `max(4, runtime.NumCPU())`, i.e. 4 or the number of
CPUs the container sees, whichever is larger (`pgxpool.ParseConfig`, pgx v5.8.0).
An explicit setting overrides the URL value.

| Process | Pool setting (code default) | Local compose value | EC2 (`deploy/ec2`) value |
| :--- | :--- | :--- | :--- |
| auth-service | fixed `MaxConns = 5` | 5 | 5 |
| data-model-service | none (URL / `D`) | 4 (URL, `DATA_MODEL_DATABASE_POOL_MAX_CONNS`) | 4 (URL) |
| data-model-worker | none (URL / `D`) | 4 (URL, `DATA_MODEL_WORKER_DATABASE_POOL_MAX_CONNS`) | 4 (URL) |
| ingestion-service | `DATABASE_MAX_CONNS` (0 → URL / `D`); a separate read pool only when `READ_DATABASE_URL` is set | 4 (`INGESTION_DATABASE_MAX_CONNS`; read pool 4 when enabled) | 4 (`INGESTION_DATABASE_MAX_CONNS`) |
| ingestion-worker | `WORKER_DATABASE_MAX_CONNS` (4) | 5 | 5 (`INGESTION_WORKER_DATABASE_MAX_CONNS`) |
| decision-engine-service | `DATABASE_MAX_CONNS` (0 → URL / `D`) | 4 (`DECISION_DATABASE_MAX_CONNS`) | 4 (`DECISION_DATABASE_MAX_CONNS`) |
| decision-engine-worker | `DATABASE_MAX_CONNS` (0 → URL / `D`) | **22** (`DECISION_WORKER_DATABASE_MAX_CONNS`, section 4.3) | **22** (pinned by `configure`, section 4.3) |
| screening-service | `DATABASE_MAX_CONNS` (unset → URL / `D`); provider pools only in the provider overlays | 4 (URL, `SCREENING_DATABASE_POOL_MAX_CONNS`) | 4 (URL) |
| screening-worker (profile `screening-worker`) | as screening-service | 4 (URL, `SCREENING_WORKER_DATABASE_POOL_MAX_CONNS`) | 4 (URL) |
| screening-case-delivery-worker | `DATABASE_MAX_CONNS` | 2 | 2 |
| case-manager-service | `DB_POOL_MAX_CONNS` (8) | 4 (`CASE_DB_POOL_MAX_CONNS`) | 4 |
| case-manager-worker | `DB_POOL_MAX_CONNS` (8) | 4 | 4 |
| keycloak (profile `local-idp`) | `KC_DB_POOL_MAX_SIZE` | 5 | 5 |
| anomaly-trainer (overlay) | 1 discovery + 1 `LISTEN` + `max_concurrent_jobs` (1) | 3 | 3 |
| `*-migrate`, `/app/outbox`, `psql`, `CREATE INDEX CONCURRENTLY`, backups | transient | reserve | reserve |

Every pool in the local `docker-compose.yml` is now capped explicitly, so the
total no longer depends on the host's CPU count (it was `7·D + 32` before:
60 on 4 vCPUs, 88 on 8, 144 on 16). River's LISTEN connection and the leader's
maintenance queries are taken from each worker's own pool; they are counted in
the decision-engine worker's 22 below.

### 4.2 Totals (one replica of each process)

Assumed PostgreSQL `max_connections`: **100** (the `postgres:16` image default;
none of the compose files or the EC2 deployment overrides it). Keep **20** in
reserve for migrations, the outbox tool, `psql`, backups and concurrent index
builds (the reserve used by `DECISION_ENGINE_SERVICE_V1_OPERATING_DECISIONS.md`
§8), leaving **80** for steady-state pools.

Local compose (`docker-compose.yml` with profiles `local-idp`, `screening-worker`,
plus the anomaly-trainer overlay) and EC2 (`docker-compose.yml` +
`docker-compose.gateway.yml` + `deploy/ec2/compose.yml`; `EC2_DATABASE_URL`
carries `pool_max_conns=4`; `configure` pins the managed values) now have the
same per-process maxima:

```
auth 5 + data-model 4 + data-model-worker 4 + ingestion 4 + ingestion-worker 5
+ decision 4 + decision-worker 22 + screening 4 + screening-worker 4
+ case-delivery 2 + case-manager 4 + case-manager-worker 4 + keycloak 5     = 71
+ anomaly-trainer 3 (only when enabled)                                      = 74
budget 80 → headroom 6 (9 without the trainer).
Enabling the ingestion read pool (READ_DATABASE_URL) adds 4 → 78 (headroom 2).
```

Each additional replica adds its row's value, e.g. a second ingestion-worker
+5, a second decision-engine-worker +22 (which exceeds the budget: either raise
`max_connections` with matching memory, use a connection pooler, or give the
extra replica smaller queue concurrency and pool, e.g. execution queues only
with `MONITOR_QUEUE_WORKERS` lowered).

The Ingestion worker needs at least three connections plus its rollup queue
limits (`INGESTION_ROLLUP_QUEUE_WORKERS` and `INGESTION_ROLLUP_APPLY_QUEUE_WORKERS`,
one each by default) when capture is enabled. Its training exclusion consumer
uses a durable cursor. Only one pending or active consumer job can exist across
replicas after the worker upgrade. Drain jobs from the previous version before
evaluating the steady state.

### 4.3 Decision-engine worker sizing (applied)

Each Decision Engine worker runs several River queues against its own database pool.
Their individual limits can add up to more than the process can run at once. A shared
worker middleware limits active handlers to `WORKER_ACTIVE_JOB_LIMIT`. It snoozes work
that has not started when all slots are busy. Handlers release their slot on return
or panic. Two connections of headroom allow for River notifications and maintenance.
These are sizing allowances. A handler may use more than one connection.

| Queue | Workers |
| :--- | ---: |
| scheduled execution (`DECISION_SCHEDULED_EXECUTION_QUEUE_WORKERS`) | 2 |
| async execution (`DECISION_ASYNC_EXECUTION_QUEUE_WORKERS`) | 2 |
| async callbacks (`DECISION_ASYNC_EXECUTION_CALLBACK_QUEUE_WORKERS`) | 1 |
| workflow dispatch (`DECISION_WORKFLOW_DISPATCH_QUEUE_WORKERS`) | 1 |
| screening dispatch (`DECISION_SCREENING_DISPATCH_QUEUE_WORKERS`) | 1 |
| scoring dispatch (`DECISION_SCORING_DISPATCH_QUEUE_WORKERS`) | 1 |
| outbox (`DECISION_OUTBOX_QUEUE_WORKERS`) | 1 |
| monitor evaluation (`DECISION_MONITOR_QUEUE_WORKERS`) | 2 |
| monitor maintenance, monitor delivery (fixed) | 1 + 1 |
| monitor replay (`DECISION_MONITOR_REPLAY_QUEUE_WORKERS`) | 1 |
| housekeeping (fixed, one each) | 6 |
| dashboard and rule performance (fixed) | 1 + 1 |

```
execution 9 + monitors 5 + housekeeping 6 + dashboard and rule performance 2 = 22 queue slots
active handlers per worker process = 20
20 + River LISTEN 1 + leader maintenance/fetch 1 = 22 database connections
```

`deploy/ec2/configure.mjs` sets the defaults on each configure. Set
`DECISION_WORKER_DATABASE_MAX_CONNS` and `DECISION_WORKER_ACTIVE_JOB_LIMIT`
together when reducing pool size. The EC2 deploy gate multiplies both by worker
replicas, includes all other service pools, and protects at least 30 connections
for live traffic by default. Use `EC2_LIVE_CONNECTION_RESERVE` to change that floor
and `EC2_DECISION_JOB_BUDGET` to set a separate maximum across Decision Engine workers.
Set these in the launcher environment for every deployment. This applies to one
Compose project. An additional host or a manual Compose scale outside the runner
requires its own allocation within the same database budget.

`docker-compose.ec2.yml` (the RDS variant) is not managed by `configure`
and still leaves the decision-engine pools at the pgx default; size it against
the RDS instance's `max_connections` with the same arithmetic.

## 5. Benchmarks on a server

The concurrency verdicts that a laptop could not give are produced by one
command against an existing stack (see the harness README for every variable):

```bash
B=backend/stress-tests/statistical_intelligence_bench
export SI_BENCH_DATABASE_URL='postgres://USER:PASSWORD@DB_HOST:5432/fraud_bench?sslmode=require'  # name must contain disposable|bench|test|tmp
export DATA_MODEL_URL=... INGESTION_URL=... DECISION_ENGINE_URL=...
export SI_BENCH_TOKEN_COMMAND="$B/benchauth/fixture.sh token" SI_BENCH_TENANT_SETUP_COMMAND="$B/benchauth/fixture.sh setup"
export SI_BENCH_AUTH_DIR=... SI_BENCH_BENCHAUTH_BIN=... SI_BENCH_AUTH_ADMIN_BIN=...
export SI_BENCH_SERVICE_BUILD="<commit> via <how built>"
export SI_BENCH_FEATURE_FLAGS="ENABLE_ROLLUP_AGGREGATES=true,PROFILE_REFRESH_INTERVAL=30s,ROLLUP_APPLY_INTERVAL=5s"
python3 $B/run_bench.py matrix --run-profile server --repetitions 3 --dry-run   # plan only
python3 $B/run_bench.py matrix --run-profile server --repetitions 3
```

The stack under test needs `ENABLE_ROLLUP_AGGREGATES=true` and a short
`PROFILE_REFRESH_INTERVAL` (for example `30s`) on ingestion. Never point it at the
application database.

## 6. Runbooks for the optional components

### 6.1 Network-owner (ASN) database

The decision engine API and worker open a second MMDB for `IPASN(ip)` and
`IPASOrg(ip)` when `GEOIP_ASN_MMDB_PATH` is set (decision-engine README, "IP
network owner (ASN)"). It must have the GeoLite2-ASN record layout
(`autonomous_system_number`, `autonomous_system_organization`). The service never
downloads it, and none is committed (`*.mmdb` is git-ignored).

1. Obtain an ASN MMDB with that layout from a provider whose licence you have
   reviewed, for example MaxMind GeoLite2-ASN (requires a MaxMind account and
   licence key) or DB-IP's "IP to ASN Lite" in MMDB format. Licence and
   attribution terms are **to be confirmed by the operator** for the chosen file
   and recorded in [`THIRD_PARTY_NOTICES.md`](../THIRD_PARTY_NOTICES.md).
2. Put the file in the mounted directory (default `./.local/geoip-asn`, override
   with `GEOIP_ASN_MMDB_HOST_DIR`; it is mounted read-only at `/data/geoip-asn`
   in the decision-engine API and worker):

   ```bash
   mkdir -p .local/geoip-asn && cp /path/to/asn.mmdb .local/geoip-asn/
   chmod 0644 .local/geoip-asn/asn.mmdb      # readable by the container user
   ```
3. Set `GEOIP_ASN_MMDB_PATH=/data/geoip-asn/asn.mmdb` in `.env` (EC2:
   `.local/ec2/compose.env`) and recreate both processes:
   `docker compose up -d decision-engine-service decision-engine-worker`
   (EC2: `deploy/ec2/run.sh up --skip-build`). A set path that cannot be opened
   stops the process at startup; that is intended.
4. Verify `GET /v1/service-info` reports `asn_lookup_enabled: true`, then test a
   rule using `IPASN` on a known address.

The mount is a directory (not a file, unlike the city database) so that a missing
file never makes Docker create a directory in its place; with the path unset the
feature stays off and the empty directory is harmless. The gateway overlays
(`docker-compose.gateway*.yml`) disable the city lookup but inherit this setting
unchanged, so it stays off there unless set.

### 6.2 Anomaly trainer

Prerequisites: decision-engine migrations through 000041 (registry, training,
submission fence) and the decision engine running. Details:
`tools/anomaly-trainer/README.md`, "Deployment" and "Operations".

1. **Signing identity and key ring.** `anomaly-trainer` is in
   `backend/platform-auth/services.json`. Regenerate the ring (existing keys are
   preserved, missing identities added, public entries refreshed with the new
   capabilities):
   - local: `node backend/auth-service/scripts/setup-platform.mjs`
     (honours `PLATFORM_AUTH_DIRECTORY`);
   - EC2: `sudo bash deploy/ec2/run.sh configure` (same domain/email; it calls the
     same provisioning, sets group 65532 and mode 0640 on every private key).

   This writes `anomaly-trainer-private.pem`, `anomaly-trainer.env`
   (`PLATFORM_AUTH_SIGNING_KEY_ID`) and updates `public-keys.json`. Locally make
   the key readable by UID/GID 65532 (the container user). Never commit it.
2. **Read-only database role** (as the database owner; choose the password):

   ```sql
   CREATE ROLE anomaly_trainer_ro LOGIN PASSWORD '<secret>' NOSUPERUSER NOCREATEDB NOCREATEROLE;
   GRANT CONNECT ON DATABASE fraud TO anomaly_trainer_ro;
   GRANT USAGE ON SCHEMA core TO anomaly_trainer_ro;
   GRANT SELECT ON core.anomaly_feature_log_v1,
                   core.anomaly_feature_set_versions_v1,
                   core.anomaly_training_queue_v1 TO anomaly_trainer_ro;
   ALTER ROLE anomaly_trainer_ro SET default_transaction_read_only = on;
   ```

   Local: `docker compose exec -T postgres psql -U fraud -d fraud`. EC2:
   `sudo docker exec -i fraud-ec2-postgres-1 psql -U fraud -d fraud`.
3. **Restart the receivers** so they load the regenerated `public-keys.json`
   (trust is read at startup; until then every trainer call is 401):
   decision-engine API first (the trainer's only receiver), then the other APIs
   and workers that mount the ring (the case manager's new capability is checked
   by the decision engine too). Local:
   `docker compose up -d --force-recreate decision-engine-service decision-engine-worker case-manager-service case-manager-worker`.
   EC2: `sudo bash deploy/ec2/run.sh up --skip-build` recreates what changed;
   restart the decision engine explicitly if only the ring changed
   (`sudo docker restart fraud-ec2-decision-engine-service-1`).
4. **Start the trainer** last.
   - Local: set `ANOMALY_TRAINER_DATABASE_URL=postgresql://anomaly_trainer_ro:<secret>@postgres:5432/fraud?sslmode=disable` and
     `docker compose -f docker-compose.yml -f docker-compose.anomaly-trainer.yml --profile anomaly-trainer up -d anomaly-trainer`.
   - EC2: add `ANOMALY_TRAINER_DATABASE_URL='postgresql://anomaly_trainer_ro:<secret>@postgres:5432/fraud?sslmode=disable'`
     to `.local/ec2/compose.env`; `run.sh` then adds the overlay and the
     `anomaly-trainer` profile automatically (`run.sh check`, then `run.sh up`,
     which builds the trainer image). Remove the line to disable it.
5. **Verify**: the container's healthcheck (`python -m anomaly_trainer --healthcheck`)
   is healthy; logs show `service.*` events and no 401; a pending training request
   is claimed. Budget: 3 connections (section 4).

### 6.3 Case training-state callbacks

The case-manager worker delivers one training-state event per (case, decision)
to the decision engine's `POST /internal/case-training-state` with its
`case-manager-worker` service token (`TRAINING_STATE_CONTRACT.md`). Delivery is off
until the URL is set; events accumulate as `pending` meanwhile.

1. **Migrations**: case-manager through 000016 (the triggers; 000018 for this
   branch) and decision-engine through 000038 (the receiver's exclusion tables).
2. **Key ring**: regenerate it (section 6.2 step 1) so the public entries of
   `case-manager-worker` carry `training-exclusions:case-events`; restart the
   decision-engine API so it trusts the new capability (section 6.2 step 3).
   Without this the receiver answers 401/403 and the events exhaust their retries
   into `failed`.
3. **Configure the sender**: set
   `CASE_TRAINING_STATE_DECISION_ENGINE_URL=http://decision-engine-service:8082`
   (`.env`, or `.local/ec2/compose.env` on EC2) and recreate the case-manager
   worker (`docker compose up -d case-manager-worker`; EC2: `run.sh up --skip-build`).
   The startup warning `training_state.disabled` must disappear.
4. **Backfill links that predate migration 000016**, once per tenant (safe to
   rerun; short keyset-paged transactions):

   ```bash
   docker compose exec case-manager-worker /app/outbox -lane training-state -tenant <tenant-uuid> -backfill
   # EC2: sudo docker exec fraud-ec2-case-manager-worker-1 /app/outbox -lane training-state -tenant <tenant-uuid> -backfill
   ```
5. **Verify** with the read-only listing, and replay failures after fixing the
   cause:

   ```bash
   /app/outbox -lane training-state -tenant <tenant-uuid> -status failed
   /app/outbox -lane training-state -tenant <tenant-uuid> -replay-failed 1000
   ```

## 7. Known gaps

- No step on this page has been executed against a running deployment; compose
  files were validated with `docker compose config` only.
- The decision-engine worker sizing (4.3) follows from the configured queue
  concurrency; its effect on job latency has not been measured.
- Licence terms of the GeoIP databases are recorded as "to be confirmed by the
  operator" (`THIRD_PARTY_NOTICES.md`).
- Written against the branch head `b8c82ba` plus uncommitted work (decision-engine
  migrations through `000050`, ingestion through `000015`). Regenerate the route
  inventory (`python3 tools/route-inventory/generate.py`) whenever routes change.
