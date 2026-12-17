# Transaction & Stress Test Runner

For a synthetic open Wallet tenant, use `node tools/stress-test/find-breaking-point.mjs --target http://127.0.0.1:18280 --open-tenant TENANT_UUID --steps 1,4 --step-seconds 30`. Replace `TENANT_UUID` with the lab tenant ID. This mode accepts only loopback HTTP and requires no token. For a full comparison with Docker metrics, replica changes and rollback, follow [the calibration guide](../../docs/scaling/calibration.md).

Runs directly on any device with **Node.js 20+** (zero `npm install` needed), using native `fetch` and in-process `exchangeClientProofDetails` (just like `docker/test-fraud-scenarios-ec2.mjs`).

---

## Run Locally Right Now

```bash
node tools/stress-test/app.mjs
```

Open **http://localhost:8099** in your browser:
1. Enter the target URL (`http://localhost:8098` for local demo, or your hosted URL).
2. Choose **Scenario / tenant** (`wallet-api`, `disbursements`, or `both`).
3. Set **Number of transactions** and **Wait after each transaction (ms)**.
4. Click **Send transactions** to watch live **Ingestion**, **Decision**, **Total E2E** latencies, **tx/s**, and every transaction outcome.
5. Open saved reports under **Saved reports** (`stress-tests/device-runs/<run-id>-<hostname>/`).

---

## Zip & Send to Other Devices

Create a portable zip bundle (`app.mjs`, `local_ui.html`, `client-proof.mjs`, `client-keys/`, `state.json`):

```bash
python tools/stress-test/package_worker.py
```

On each device, unzip `stress-tests/stress-worker-bundle.zip` and run:

```bash
node app.mjs
```

Then open **http://localhost:8099** on that device.

---

## Local Multi-Worker Suite (`run-local-suite.mjs`)

Runs `N` concurrent workers in-process against localhost (no LAN/Wi-Fi hop) across one or more `delay_ms` scenarios, capturing both **client-side** and **`Server-Timing`** latencies.

```bash
node tools/stress-test/run-local-suite.mjs --tenant wallet-api
```

**Options:**
- `--target` (default `http://localhost:8098`)
- `--workers` (default `4`)
- `--count` (default `2000` records per worker)
- `--tenant` (`wallet-api`, `disbursements`, or `both`, default `both`)
- `--delays` (comma-separated ms waits, default `100,0`)
- `--out` (default `stress-tests/local-suite`)

**Output location:**
`stress-tests/local-suite/<YYYYMMDD-HHMMSS>/delay-<ms>ms/` containing `worker-*.summary.json`, aggregate `summary.json`, and `report.html`.

---

## Step-Load Breaking-Point Finder (`find-breaking-point.mjs`)

Ramps concurrent workers (`delay=0ms`) in fixed-duration steps against `wallet-api` (`wallet_transactions`) until the system hits a stop threshold, then outputs a bottleneck diagnosis and auto-scaling thresholds (`capacity_recommendation`).

### Basic Usage

```bash
# Coarse pass (default steps: 4,8,16,24,32,48,64,96,128, 25s per step)
node tools/stress-test/find-breaking-point.mjs

# Fine pass (zoom in on a bracket, e.g. 8..16 workers)
node tools/stress-test/find-breaking-point.mjs --steps 8,9,10,11,12,13,14,15,16 --step-seconds 25

# Run against the seeded EC2 demo (only on an approved test deployment)
node tools/stress-test/find-breaking-point.mjs \
  --prod --steps 1,2 --step-seconds 10

# Re-analyze an existing summary.json without re-running load
node tools/stress-test/find-breaking-point.mjs --analyze stress-tests/breaking-point/<run-id>/summary.json
```

### CLI Options
| Flag | Default | Description |
| --- | --- | --- |
| `--target` | `http://localhost:8098`, or the saved seed origin with `--prod` | Base gateway URL (must match the origin used by `AUTH_TOKEN_ENDPOINT_URL` for OAuth `aud`) |
| `--prod` | off | Load Wallet API client state and keys from `.local/demo-seed-fraud-ec2`; no local credential fallback |
| `--connect-host` | *(none)* | With `--prod` on HTTP, connect to this private IPv4 address at the origin's port, preserving the public Host and OAuth audience |
| `--steps` | `4,8,16,24,32,48,64,96,128` | Comma-separated concurrent worker counts |
| `--step-seconds` | `25` | Duration of each step in seconds (with a 3s cooldown between steps) |
| `--large-payout-every N` | off | Generate a GHS 5,000 payout on every Nth attempt across all clients in each step. N must be a positive integer. |
| `--max-error-pct` | `5` | Stop if a step's error rate reaches or exceeds this percentage |
| `--max-p95-ms` | `5000` | Stop if client E2E `p95` reaches or exceeds this value (ms) |
| `--analyze` | *(none)* | Path to an existing `summary.json` to compute `capacity_recommendation` offline |

### Automatic Stop Conditions
The ramp stops early as soon as any of the following triggers:
1. `error_rate_pct >= --max-error-pct` (default `5%`)
2. `client_e2e.p95 >= --max-p95-ms` (default `5000 ms`)
3. `achieved_rps < 70%` of `peak_tps` (throughput collapse at `>= 16` workers)

### Where Results Are Written
Results are saved under:
```text
stress-tests/breaking-point/<YYYYMMDD-HHMMSS>/
  ├── step-4w.json
  ├── step-8w.json
  ├── ...
  └── summary.json
```
- **`step-<N>w.json`:** Per-step throughput (`achieved_rps`), `error_rate_pct`, `error_counts`, client latencies (`ingest`, `decide`, `e2e`), and `Server-Timing` breakdowns (`ingest_tx`, `ingest_queue`, `ingest_total`, `ingest_overhead`, `decide_queue`, `decide_eval`, `decide_persist`, `decide_total`, `decide_overhead`, `server_e2e`).
- **`summary.json`:** Full `steps` array, `peak_tps`, `breaking_reason`, and `capacity_recommendation` (`safe_workers`, `safe_tps`, `knee_workers`, `first_error_workers`, `primary_bottleneck`, `scaling_advice`, and `autoscaling_thresholds.scale_out` / `scale_in`).

### Auth Files Resolution (Local & EC2)
By default, both `run-local-suite.mjs` and `find-breaking-point.mjs` look for `client-keys/` and `state.json` in:
1. `tools/stress-test/client-keys` and `tools/stress-test/state.json` (if present), otherwise
2. `.local/demo/client-keys` and `.local/demo/state.json` (generated by `tools/local-demo/demo.sh seed`).

Only `find-breaking-point.mjs` supports `--prod`. It uses `.local/demo-seed-fraud-ec2/state.json`
and `.local/demo-seed-fraud-ec2/client-keys/wallet-api/`. Run it from a machine that can reach
the configured EC2 gateway. Use `--target` if the state does not record an origin.
When running on the EC2 host itself, add `--connect-host PRIVATE_IPV4` and keep
`--target` set to the configured public origin (or omit it to use the saved origin).

### EC2 Database Timing Campaign

Use only the seeded synthetic Wallet deployment. Enable `pg_stat_statements` on the
shared PostgreSQL writer and confirm the monitoring role can read statement statistics
and all five application River queues. Pass `DECISION_DB_TIMING=true` and
`EC2_ROLLUP_MODE=raw` through the EC2 RDS launcher for a baseline. Keep pool and
worker settings identical between comparisons. Run from the EC2 checkout.

```sh
bash tools/stress-test/run-ec2-db-campaign.sh http://PUBLIC_IP:PORT PRIVATE_IPV4 --confirm-demo
```

The runner inspects each Decision Engine API, including its configured pool. It
defaults to four 120-second runs with eight clients. Set `DB_CAMPAIGN_CLIENTS`,
`DB_CAMPAIGN_SECONDS` and `DB_CAMPAIGN_RUNS` to change the workload. After checking
shadow results, use `EC2_ROLLUP_MODE=serve` and add `--phase1` to provision and
check the Wallet merchant rollup. That test generates a qualifying payout every
five attempts by default. For matched raw and serving comparisons set
`DB_LARGE_PAYOUT_EVERY=5` on both runs.

Each `database-summary.json` includes decision p95, per-replica pool wait, SQL
execution deltas, active wait observations, peak queue age and due counts. Queue
age starts when a waiting job becomes due. Running jobs are excluded. Statement
deltas cover the entire measurement interval, including recovery and background
traffic. The collector saves aggregate statement identifiers and counters without
query text or parameters. Counter resets or evictions invalidate the comparison.
Requests with errors, p95 of five seconds or more, throughput drops of at least
15% from run one and missing evidence stop the campaign with a nonzero exit code.

Use the exact step UTC bounds to select trace windows and PostgreSQL samples. In each `decision-db-<container>.jsonl`, `operations` counts SQL calls by fixed label and all acquisition attempts, while `connection_paths` counts successful leases by release window. The latter separates acquisition, hold time to the pgx release hook, summed client-observed SQL time, and the transaction-control subset of that SQL time. `sql_calls` counts driver calls, including batches as one call. Persistence is labeled explicitly; other leases are classified by their first business statement. These timings do not capture pool housekeeping after the release hook, exact PostgreSQL execution time, or a per-request critical path. Compare counts and totals per decision without adding overlapping durations to request latency.

### Wallet Query Plans and Latency Curves

On the EC2 demo checkout, run `python3 tools/stress-test/collect-wallet-query-plans.py --measure` outside a load campaign. Omit `--measure` for catalog, index, and estimated plans only. No rebuild, AWS access, schema changes, or pool changes are needed. The collector uses the saved Wallet demo tenant and the existing read-only TLS connection helper, and writes a private JSON file to the operator's home directory.

The measured mode runs sequential `EXPLAIN ANALYZE` probes with a per-statement timeout and an overall time budget. It reports scan-node actual rows/loops, buffer activity, and later matching-row counts; use the latter as a cardinality cross-check, not as an exact snapshot of the timed query during concurrent writes. Three repeats characterize this small probe, not a workload p95. The raw-versus-bucket comparison runs only when a ready matching aggregate definition exists; parity and branch counts share one snapshot. The comparison uses a controlled 30-minute window with partial edges, not a live rule trace. No sample identifiers, SQL parameters, or plan predicates are exported.

### Phase 1: indexed existence and aggregate rollups

The standard Wallet generator caps payouts at GHS 915. It cannot exercise the seeded dormant-merchant rule, which checks its 14-day merchant count only for payouts of at least GHS 5,000. For a separate coverage run, add `--large-payout-every 10` to `find-breaking-point.mjs`. Use the same interval for both sides of any comparison. Each step records `large_payout_attempts` and `large_payout_successes`. Check the Decision Engine's `rollup_aggregate` and `wallet_count_merchant` timings to confirm which query served those requests. HTTP success alone cannot establish that a rollup was used.

Use the four-connection baseline from the pre-optimization build. For the comparison build enable `DECISION_DB_TIMING=true` and `DECISION_ENABLE_ROLLUP_AGGREGATES=true` in `.local/ec2/compose.env`, keep `TENANT_DATA_READ_MODE=direct_db` and the API cap at four, and keep ingestion rollup capture/backfill enabled.

Build all six backend services and their workers with the same platform capability catalog. An older binary can reject `rollups:register` at startup when it reads the updated trust ring, even if that service never registers a rollup. This happened with older Data Model and Screening images during local validation. Rerun `deploy/ec2/run.sh configure` with the existing origin and access flags to refresh the trust ring, redeploy using the RDS launcher with the same replica counts and add-ons, then verify that all APIs and workers are healthy before measuring. Keep the matching images and trust ring together for rollback.

From the EC2 checkout, using an account with Docker and read-only diagnostic access to RDS:

```sh
bash tools/stress-test/run-ec2-db-campaign.sh http://PUBLIC_IP:PORT PRIVATE_IP --confirm-demo --phase1
```

Run the existing campaign with `--confirm-demo --phase1`. The extra mode provisions the existing demo's merchant count via the ingestion API only if it's absent, waits for ingestion's normal worker to mark it ready, and checks raw/bucket parity on a populated controlled window before starting load. It does not run SQL writes or a separate backfill job. A disabled definition is not overwritten. `tools/local-demo/wallet_rollup.py --help` shows how to run just the provisioning step. The campaign archive includes the provisioning and parity results plus per-window counts, errors and summed timings for existence, summary, raw merchant count and rollup SQL. A coverage warning means the load result cannot establish benefit for the unobserved path; readiness and the control probe alone don't prove the live rule used the bucket.

### Matched merchant payout comparison

Use the same post-cutover build, seeded Wallet demo, 4-connection decision API pool, direct DB reads, and DB timing for both arms. Leave ingestion rollups enabled for both so capture and maintenance remain comparable. Keep shadow mode off and avoid other benchmark traffic. Change only `DECISION_ENABLE_ROLLUP_AGGREGATES` in `.local/ec2/compose.env`; after each edit apply the existing RDS `up --skip-build` command with the same database URL file and add-on flags. This workload flag changes only the host-side scripts, not the service images.

```sh
# With DECISION_ENABLE_ROLLUP_AGGREGATES=false live:
bash tools/stress-test/run-ec2-db-campaign.sh http://PUBLIC_IP:PORT PRIVATE_IP --confirm-demo --merchant-payouts raw
# With DECISION_ENABLE_ROLLUP_AGGREGATES=true live:
bash tools/stress-test/run-ec2-db-campaign.sh http://PUBLIC_IP:PORT PRIVATE_IP --confirm-demo --merchant-payouts rollup
```

Each invocation runs one 8-worker, 120-second Wallet ingest plus `/decisions/all` step. The opt-in generator sends only GHS 5,001–5,901 payouts to reach the dormant-merchant count, retaining the normal merchant/key population. It does not force the count to be five or less; that is the result being evaluated. The standard workload is unchanged. The runner checks the live flag and populated-bucket parity, then archives evidence and rejects a missing or unexpected SQL path (including observed raw merchant fallback in the rollup arm). For a repeat, reverse the order to check for drift. Both arms append synthetic history, and the arrival count can differ in a closed-loop test, so compare starting row estimates alongside throughput, p95, and per-query timing.
