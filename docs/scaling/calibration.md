# Choose autoscaling settings on your own machine

The controller follows thresholds. The calibration tool tests which replica counts help, checks the shared PostgreSQL budget, and writes a policy for observation. It never enables automatic changes on your application.

## 1. Run a short check

Start Docker Desktop. Use Node.js 22 or newer, Python 3.11 or newer and Docker Compose with `scale` support. Run these commands from the repository root. Choose a fresh project name beginning with `fraud-cal-` and an unused local port. Each run writes synthetic records to its own PostgreSQL volume. Keep the application on loopback.

```powershell
node deploy/scaling/calibrate.mjs --smoke --project fraud-cal-check --port 18280
```

The command builds a lab, creates a Wallet tenant through the demo APIs and tries the Decision Engine at one and two replicas. It returns the services to one replica and leaves the lab running for inspection. A smoke test checks the wiring and always withholds a policy. Look for `changed`, then `restored`. Stop the dedicated lab when finished.

```powershell
docker compose -p fraud-cal-check --profile screening-worker stop
```

The default resource reservations need about 12 logical CPUs and 5.7 GiB to start testing. A second Decision Engine needs two more CPU cores and 512 MiB. Check Docker's allocation and other projects before a test. A host with less room can use a smaller, reviewed resource profile via `--overlay FILE`. Keep each service's CPU quota and Go parallelism consistent. Stop unused workloads before comparing profiles.

## 2. Set your performance target

Copy [plan.json](../../deploy/scaling/calibration/plan.json) and edit that copy. The example below uses PowerShell. In Bash use `cp` for the file copy.

```powershell
Copy-Item deploy/scaling/calibration/plan.json .local/my-plan.json
```

| Setting | What to choose |
| --- | --- |
| `steps` | Simultaneous clients, in increasing order. Start below normal load and go beyond the expected peak. One client waits for its previous transaction to finish. |
| `targetTps` | Minimum successful Wallet transactions per second for the final test. Zero explores measured capacity without certifying a business target. |
| `maxP95Ms`, `maxErrorPct` | The slowest acceptable time for 95% of requests, and the allowed percentage of errors. The defaults are 500 ms and zero errors. |
| `services` | Services to compare, in priority order. Each accepted replica uses part of the budget for later tests. Start with `["decision-engine-service"]` for a shorter first run. |
| `repeats`, `minGainPct` | By default each comparison runs three times and needs a repeatable gain of at least 10%. |
| `stepSeconds`, `warmupSeconds`, `validationSeconds` | Defaults are 60 seconds per load, 10 seconds of warm-up per sweep and five minutes for each mixed check. Allow time for Docker probes, readiness and draining too. |
| `sampleSeconds`, `minimumSamples`, `minCompleted` | How often to collect telemetry, and minimum observations and successful operations per step. Allow time for collection on a busy host. |
| `readClients`, `workerDelayMs`, `maxRequests` | Concurrent readers during mixed checks, delay between operations per client, and an attempt cap per workload per step. Zero readers disables the read check. A cap reached too early invalidates the step. |
| `drainSeconds` | Maximum time to retry removing a replica while work is still active. |

## 3. Measure the candidate

Use a fresh project for comparable data. Set the PostgreSQL limit to match your intended machine. Leave the variable unset to use PostgreSQL's default. The controller still reserves connections for administration and checks its own lower budget.

```powershell
$env:SCALING_POSTGRES_MAX_CONNECTIONS = '1000'
node deploy/scaling/calibrate.mjs --project fraud-cal-study --port 18281 --plan .local/my-plan.json
```

The complete plan can take hours. Use `--policy FILE` to supply your chosen safety limits and maximum counts. All starting counts must be one. Use `--full` on a fresh project to provision the demo's statistical and anomaly configuration. This does not establish a trained production model. Use `--reuse` only on a running matching calibration lab with one copy per service. It retains history, so times can differ from a fresh run.

To compare CPU sizes, pool sizes or worker concurrency, run the same plan on **fresh** projects with one resource change at a time using a trusted Compose overlay. Compare successful throughput, p95, pool waits, queue age and PostgreSQL CPU. The tool holds these resources fixed within a run. It searches replica counts in order and stops at the first failed comparison or budget limit. The result is conditional on the tested mix and order.

### Watch in Grafana

The calibration process publishes the same metrics as the controller. Use a separate terminal. Set the project name to the lab under test. These ports let the regular dashboard stay open.

```powershell
$env:SCALING_PROJECT = 'fraud-cal-study'
$env:SCALING_GRAFANA_PORT = '13001'
$env:SCALING_PROMETHEUS_PORT = '19091'
docker compose -p fraud-cal-charts -f deploy/scaling/monitoring.yml up -d
```

Open [the lab dashboard](http://127.0.0.1:13001/d/fraud-scaling). Compare replicas, p95, CPU, pool wait, database sessions and worker queues during each load level. The automatic flag stays off because the experiment sets fixed counts. Gaps can occur during startup, readiness checks and restoration. The collector goes offline at the end. See [the Grafana guide](grafana.md) for panel descriptions.

## 4. Read the result

Open the printed `.local/scaling/<project>/run-<timestamp>/` directory.

- **report.md** explains the choices and lists measurements for each step.
- **report.json** includes the plan, limits, replica counts, per-service metrics, mixed reads, timings and comparison evidence.
- **events.jsonl** records progress and pending changes even if a run stops unexpectedly. **server-timing.csv** lists backend timing stages in Wallet step order.
- **policy.json** appears only after the observation checks pass. A withheld policy leaves the original settings untouched. Exit code 2 means the experiment completed but failed its acceptance checks. Exit code 1 indicates an interrupted or failed run. A completed smoke check exits successfully without generating a policy.

Each Wallet transaction writes an ingestion record and requests a scored decision. Every twentieth transaction exercises a large payout. The same client count replays the same traffic mix with new IDs and timestamps. The other API workloads list cases, tables and Screening update jobs. A quick empty list cannot predict the cost of sanctions matching or a large investigation. A worker without sustained queue pressure stays at one. It still needs a representative backlog test.

The tool measures one service change at a time and reverses the order on alternate repeats. It compares the best safe throughput and latency at matching concurrency, then repeats the mixed load with all selected counts together. More than 5% throughput loss or 10% p95 growth at matched load fails the comparison. Workers need a younger oldest waiting job without a worse final backlog. Session, CPU, memory, pool and database pressure checks can stop a test.

The proposed connection ceiling includes the configured pools, the live reserve and observed session peak, with up to 10% headroom inside the existing limit. Cooldowns account for measured readiness. Per-service CPU and latency thresholds can only tighten the supplied thresholds. The policy keeps untested services at one. Review that decision before reusing it elsewhere.

### How the tool chooses a trigger

For an API, the tool takes the CPU and latency readings from the lower replica count where the first addition proved useful. It uses 90% of the median CPU percentage, rounded down, and the median p95 latency bucket. Both are capped at your existing trigger values. A CPU trigger must stay above the idle threshold. The measured windows must show enough consecutive requests, CPU and latency in every repeat. The live controller still checks its own interval, so validate the proposal under live observation.

For a worker, first confirm an old queue stays flat or grows over consecutive intervals. The candidate threshold is 80% of the previous oldest-job age across repeats, rounded down to whole seconds and bounded by one second and the existing threshold. The worker comparison must improve queue age without increasing final backlog.

The gain test uses the lower middle reading for an even number of repeats. The same metric must improve in every repeat. An API can qualify on throughput or matched-load latency. A faster queue qualifies on oldest-job age. Missing observations, a stale collector or a failed recovery cannot produce a policy.

## 5. Use the policy safely

This PowerShell example continues the study above. Keep the same project, file order, port, PostgreSQL setting and overlay. If you omitted the PostgreSQL lab override, omit its file here too. If you supplied a custom overlay, add it immediately before `isolated.yml`.

```powershell
$env:FRAUD_INTERNAL_NETWORK = 'fraud-cal-study_internal'
$env:POSTGRES_DATA_VOLUME_NAME = 'fraud-cal-study-data'
$env:POSTGRES_GATEWAY_PORT = '18281'
$env:SCALING_POSTGRES_MAX_CONNECTIONS = '1000'
$stack = @('-p', 'fraud-cal-study', '-f', 'docker-compose.yml',
  '-f', 'docker-compose.gateway.yml', '-f', 'deploy/scaling/services.yml',
  '-f', 'deploy/scaling/postgres-lab.yml', '-f', 'deploy/scaling/calibration/isolated.yml',
  '--profile', 'screening-worker')
$run = Get-ChildItem .local/scaling/fraud-cal-study -Directory -Filter 'run-*' |
  Sort-Object Name -Descending | Select-Object -First 1
$policy = Join-Path $run.FullName 'policy.json'
if (!(Test-Path $policy)) { throw 'Latest run withheld its policy. Read report.md.' }
node deploy/scaling/run.mjs --policy $policy -- @stack
```

Replay normal traffic while observing. Look for proposed additions under sustained load, a stable database, and removals only after idle periods. Fixed replica tests alone cannot verify how quickly automatic changes respond. For a reviewed automatic exercise stop the observer with Ctrl+C, then run the following in the same terminal.

```powershell
$copy = Get-Content $policy -Raw | ConvertFrom-Json
$copy.mode = 'auto'
$copy | ConvertTo-Json -Depth 10 | Set-Content .local/reviewed-auto.json -Encoding utf8
node deploy/scaling/run.mjs --policy .local/reviewed-auto.json --apply -- @stack
```

Stop the automatic controller with Ctrl+C. It preserves current counts. Compare the sustained peak, errors, p95 and pool waits with the fixed test before adopting settings. Repeat the study on the intended hardware when resources, data volume, rules or traffic mix change.

### Stop and recover

Ctrl+C during calibration requests cancellation. Let any ongoing Compose operation finish and wait for `restored`. If interrupted forcibly, check `docker compose @stack ps`, the last events and the [recovery guide](troubleshooting.md) before removing a stale lock. Never run two controllers against the same project.

```powershell
docker compose @stack stop
docker compose -p fraud-cal-charts -f deploy/scaling/monitoring.yml stop
```

Stopping leaves the synthetic volume and local reports intact. Use a new project for the next clean study.
