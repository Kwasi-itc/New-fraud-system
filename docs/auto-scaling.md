# Monitor and scale the fraud backends

New to the system? Start with the [autoscaling overview](../deploy/scaling/README.md), then
[open the dashboard](scaling/grafana.md) or [set up a local lab](scaling/getting-started.md).
Use the [practice exercise](scaling/practice.md) to try a change and the
[troubleshooting guide](scaling/troubleshooting.md) if a check fails.

This work starts at `no-auth` commit `91897026` on `auto-scaling-branch`.
One controller runs on the Docker host. It watches one Compose project and
recommends changing one service by one replica. The supplied policy only observes.
The dashboard and controller are separate, so the controller needs no Grafana
credentials and no monitoring container has access to Docker.

## Work plan

- [x] Inventory the five APIs, six workers, shared database pools and host limits.
- [x] Collect request timings and pool counters, inspect worker queues and fix the Ingestion metrics window.
- [x] Publish snapshots to Prometheus and provision the Grafana dashboard.
- [x] Reuse the deployment budget and add CPU, memory, queue and cooldown checks.
- [x] Implement explicit apply mode, readiness checks, a single-controller lock and rollback.
- [x] Test policy, recovery, lease handling and the deployment launcher.
- [x] Exercise scale-out and scale-in on a dedicated local Compose project.
- [x] [Compare replica counts and generate an observation policy](scaling/calibration.md) using local Wallet traffic, mixed reads and queue measurements. Calibrated APIs can override the default CPU threshold with a per-service `apiCpuPercent`.
- [ ] Qualify each workload at its expected peak and validate the chosen limits on the intended EC2 host.

## Start locally

**Recommended** — [start the application, controller and dashboard with one command](scaling/start.md). The full demo uses `bash tools/local-demo/demo.sh up --monitor`. Use the manual instructions below for an existing manual deployment. Keep one controller per application.

Use Node.js 22 or newer, Linux containers and Docker Compose with `config --hash`
and `scale --no-deps`. Run from the repository root. This branch is an open
workspace. Keep it on a trusted network and bind local ports to loopback.

For the existing demo, use the same environment for every command. This rebuilds
the services and can recreate containers. Stop the controller before redeploying.

```bash
export FRAUD_SCALING=1
# Optional on a dedicated test database only. Omit to preserve the normal default.
export SCALING_POSTGRES_MAX_CONNECTIONS=1000
bash tools/local-demo/demo.sh up
bash tools/local-demo/demo.sh scaling --once
export SCALING_PROJECT=fraud-open-demo
docker compose -p fraud-monitor -f deploy/scaling/monitoring.yml up -d
bash tools/local-demo/demo.sh scaling
```

For a separate PowerShell lab without the trainer, use a new project name, network,
volume and host port. These commands use the regular application builds.

```powershell
$env:SCALING_PROJECT = 'fraud-scaling-lab'
$env:FRAUD_INTERNAL_NETWORK = 'fraud-scaling-lab_internal'
$env:POSTGRES_DATA_VOLUME_NAME = 'fraud-scaling-lab-data'
$env:POSTGRES_GATEWAY_PORT = '18128'
$env:SCALING_POSTGRES_MAX_CONNECTIONS = '1000'
$stack = @('-p', $env:SCALING_PROJECT, '-f', 'docker-compose.yml', '-f', 'docker-compose.gateway.yml',
           '-f', 'deploy/scaling/services.yml', '-f', 'deploy/scaling/postgres-lab.yml', '--profile', 'screening-worker')
docker compose @stack up -d --build --wait --wait-timeout 600
node tools/local-demo/open.mjs seed
node deploy/scaling/run.mjs --once -- @stack
docker compose -p fraud-monitor -f deploy/scaling/monitoring.yml up -d
node deploy/scaling/run.mjs -- @stack
```

Use the same Compose arguments and environment for the running project and
the controller. Only run one monitoring project on the default ports. To run
another, choose a different project name and set `SCALING_GRAFANA_PORT` and
`SCALING_PROMETHEUS_PORT`. Create the first snapshot before starting monitoring.

## What to watch

Open [Grafana](http://127.0.0.1:13000/d/fraud-scaling) and
[Prometheus](http://127.0.0.1:19090/alerts) on the Docker host. The local
Grafana viewer needs no login. Prometheus keeps up to seven days or 1 GB.
The alerts cover stale collection, blocked changes and overdue work. There is
no external notification channel. A stopped controller leaves a stale snapshot.

| Signal | Interpretation |
| --- | --- |
| Requests per second, p95, active requests and 5xx rate | Business calls under `/v1/` across all replicas. Admin probes and OPTIONS are excluded. The p95 is the upper edge of a latency bucket, capped at 60 s. |
| CPU usage | One core is one logical CPU. A service using 1.4 cores against a two-core quota is at 70%. `GOMAXPROCS` limits Go parallelism. The Docker quotas do not pin physical cores. |
| Pool checkout | Average successful checkout duration from the API's main pgx pool. Empty checkouts count times no idle connection was immediately available. |
| Configured pools and database sessions | Worst-case pool allocation and observed sessions are different measurements. Compare both with the safe ceiling. |
| Queue age and depth | Oldest due job and up to 1,000 ready jobs per worker group. A displayed 1,000 means at least 1,000. Running work is a yes/no signal. |
| Proposed change | +1 recommends another replica. −1 recommends removing one. Confirm actual changes in Replicas and look for `changed` in the controller output. |

The controller reads Docker usage, checks each API's readiness and counters
on the internal network and queries PostgreSQL in a read-only transaction
with a 2 s statement timeout and 250 ms lock timeout. It reads the five
service-owned River schemas and Screening's delivery outbox. It excludes
completed jobs, future work and leased deliveries from the ready count.
The oldest timestamp may require sorting the eligible queue even when the
displayed count has reached its limit. A timeout stops that observation.
The first sample after a restart establishes a baseline for rates.

## Scaling policy

Edit a private copy of [policy.json](../deploy/scaling/policy.json).
The values are starting points for experiments. Measure them under the
intended workload before relying on them.

| API | Target p95 | Maximum | Worker | Oldest due | Maximum |
| --- | ---: | ---: | --- | ---: | ---: |
| Decision Engine | 250 ms | 6 | Decision Engine | 10 s | 3 |
| Ingestion | 100 ms | 4 | Ingestion | 15 s | 3 |
| Case Manager | 300 ms | 3 | Case Manager | 30 s | 3 |
| Screening | 400 ms | 3 | Screening | 30 s | 3 |
| Data Model | 250 ms | 3 | Data Model | 30 s | 2 |
| | | | Screening case delivery | 20 s | 3 |

- The default interval is 15 s. API scale-out requires three consecutive
  intervals at or above the p95 target and 70% of the CPU quota, each with
  at least 25 requests. Checkout times of 15 ms or more or over 2% 5xx errors
  block API growth. Workers need overdue, non-decreasing queue depth.
- A scale-in needs 12 consecutive low-CPU intervals without requests or
  active work. The controller checks again before removing a replica.
  The greater of the configured Compose count and policy minimum is the floor.
  Raising the minimum requests more capacity subject to the same resource checks.
- Allow 90 s after a change before adding capacity and 300 s before removing
  capacity. Only one change is attempted at a time across the project.
  Missing observations, resets and changes of process identity reset the streak.
- The [service limits](../deploy/scaling/services.yml) total 8.75 logical CPUs
  and 3,776 MiB at one replica each. The policy leaves three CPUs and 2,048 MiB
  for the host, database and other workloads. Increase these reserves when
  running other projects, monitoring or training. Actual host CPU or memory
  usage at 85%, PostgreSQL using three cores or a lock wait over one second
  also block new capacity.
- The database limit is the lower of 150 and PostgreSQL's limit minus at
  least 20 reserved connections. With 100 configured this gives 80. With 1,000
  it gives 150. The controller protects at least 30 live connections from
  background work and caps Decision worker jobs at 40 across replicas.
  The deployment settings `EC2_LIVE_CONNECTION_RESERVE`, `EC2_DECISION_JOB_BUDGET`
  and `EC2_REPORTING_CONNECTION_BUDGET` still apply. If a trainer is present
  the controller conservatively budgets its maximum concurrency.
- In the base lab without the trainer the pool limits add up to 61. A second
  Decision API raises that to 65 and consumes two more logical CPUs. A second default Decision worker instead brings the total to 83.
  Every ceiling applies even if the service maximum is higher. Policy maxima
  are configurable and do not certify that many replicas.

## Apply, stop and recover

Start in observation mode. For automatic changes stop the observer, copy the
policy into `.local`, set `"mode": "auto"` in that copy and explicitly pass
`--apply`. Keep the controller running in the foreground in a dedicated terminal.

```bash
cp deploy/scaling/policy.json .local/scaling-policy.json
# Edit the copy, then start the controller with the same deployment settings.
bash tools/local-demo/demo.sh scaling --policy .local/scaling-policy.json --apply
```

```powershell
Copy-Item deploy/scaling/policy.json .local/scaling-policy.json
# Edit the copy before running this line.
node deploy/scaling/run.mjs --policy .local/scaling-policy.json --apply -- @stack
```

Press Ctrl+C or create `.local/scaling/<project>/stop` to stop after the
current operation. Remove that marker before restarting. Stopping preserves
the current counts. Rerun without `--apply` to observe. For a manual rollback,
stop the controller, check for active work and use the same project arguments
with `docker compose ... scale --no-deps decision-engine-service=1`, substituting
the service and previous count from `last-change.json`. Confirm readiness.
A normal deployment can also reset counts to the Compose settings.

The controller verifies the running configuration, process identities and
health. After a change it requires two stable checks of container state and
all API readiness endpoints. A failed change attempts to restore the prior
count and exits. If `last-change.json` shows `pending: true`, verify the counts
and health manually, then archive the file before restarting automatic mode.
A stale `controller.lock` contains the owner PID. Confirm it is gone before
removing the lock. Keep deployments and manual scaling separate from the loop.

## EC2

To include monitoring on a configured host, use `bash deploy/ec2/run.sh up --monitor`. See [one-command startup](scaling/start.md) for policy flags, port forwarding and pausing before maintenance. The manual procedure follows.

This path supports Compose with PostgreSQL on the same host. Use the existing
configuration workflow to regenerate the gateway configuration from this branch.
Preserve the existing deployment settings and install Node.js on the host.
Use the same environment for both commands.

```bash
export FRAUD_SCALING=1
bash deploy/ec2/run.sh up
bash deploy/ec2/run.sh scaling --once
bash deploy/ec2/run.sh scaling
# After tuning, replace the observer with the explicitly enabled controller.
bash deploy/ec2/run.sh scaling --policy .local/scaling-policy.json --apply
```

Use `SCALING_PROJECT=fraud-open-ec2` for monitoring and access the loopback
ports through your existing private access path. The runner holds the deployment
lock during scaling. Stop it before backups, changes or deployment. Omit
`FRAUD_SCALING` and redeploy to return to the normal configuration.
The EC2 connection check still runs before deployment. The optional policy
limits govern subsequent replica changes. RDS needs a separate source of
writer telemetry and is rejected by this controller.

## Verification and limits

```bash
node --test deploy/scaling/controller.test.mjs deploy/ec2/replicas.test.mjs
EC2_COMPOSE_TESTS=true node --test deploy/ec2/configure.test.mjs
bash deploy/ec2/run.test.sh
# Requires the application gateway image to be built locally.
bash deploy/scaling/gateway.test.sh
# Uses a fresh network-disabled container. Cache the postgres:16 image first.
SCALING_POSTGRES_TEST=1 node --test deploy/scaling/queue.integration.test.mjs
```

### Isolated Docker evidence

The integration run used a separate project, two synthetic tenants, a
PostgreSQL 16 volume with 1,000 connections and the normal background workers.
The five Go APIs were rebuilt with the opt-in counters. The dashboard and
Prometheus scrape were checked independently of the application gateway.
The full demo overlay with trainer was configuration-checked separately.

- To trigger scale-out with a small read-only load, a temporary policy used
  eight-second intervals, two samples, a 1 ms latency target, 1.5% CPU target,
  five requests and a two-replica Decision Engine maximum. These settings
  only exercise the mechanism.
- One run produced 24 gateway 502 responses as Docker advertised a starting
  container. The gateway now tries a second peer on connection errors for
  GET, HEAD, OPTIONS, POST and PATCH. It keeps the normal
  [Nginx protection for submitted POST and PATCH requests](https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_next_upstream).
  PUT and DELETE retain a single attempt. Existing EC2 installations must
  regenerate their saved gateway configuration before enabling scaling.
- The repeat run saw 3,873 successful scenario-list requests and no failures.
  Client p95 was 41.4 ms before the second replica passed readiness and
  57.2 ms afterward. These were successive short windows on a shared machine.
  No improvement in scoring throughput can be inferred. The controller
  observed 61 → 65 → 61 configured connections. It removed the extra
  replica once traffic stopped. On the next sample the shared Docker host
  took over 25 seconds to return telemetry. The bounded test stopped with
  an error. In continuous mode the controller discards slow samples, reports
  an unhealthy collector and waits for fresh data.
- The Ingestion worker scaled from one to two after raising its policy minimum.
  With the minimum back at one, idle checks removed the second worker.
  Configured connection totals went from 61 to 66 and back to 61. This
  exercised worker lifecycle changes. The queue-age trigger was unit-tested
  separately and still needs a sustained backlog test.
- A disposable PostgreSQL test included 100,000 completed jobs and 1,400 due
  jobs. The query used the River fetching index, reported the oldest due job
  and capped the count at 1,000. The integration test also covers delivery
  leases, future work and active jobs.

The controller manages backend replicas on one host. The frontend, gateway,
PostgreSQL, source publication, model trainer and AI Assist retain their
configured counts. Worker checks establish process stability and inspect
queue state. They cannot prove successful processing of a specific job.
Compose does not guarantee traffic draining or host failover. Check for
request errors and duplicate work during each rollout. Keep a direct
comparison at fixed replica counts in the load test plan.
