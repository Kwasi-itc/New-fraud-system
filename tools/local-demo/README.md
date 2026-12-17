# Open workspace

Run `bash tools/local-demo/demo.sh up --monitor` to start the full demo and [Grafana](http://127.0.0.1:13001/d/fraud-scaling) together. The controller starts in observation mode. See [one-command startup](../../docs/scaling/start.md) for Windows, automatic changes, pausing and stopping. The [dashboard guide](../../docs/scaling/grafana.md) explains traffic, replicas and database capacity.

Use the [open workspace guide](../../docs/no-auth.md) for this branch. It uses separate configuration, database volumes and a tenant directory. Anyone with network access can modify every tenant.

<details>
<summary>Historical instructions for the authenticated branch only</summary>

# Local end-to-end demo

This demo runs the whole fraud system on one laptop. It sets up two tenants and sends synthetic
transactions through the real APIs. Rules, statistical functions and an Isolation Forest anomaly model
score every transaction in real time. Blocked decisions open cases and set risk signals, and monitors
raise signals during attacks.

Everything runs under its own compose project, `fraud-demo`, with its own network
(`fraud-demo_internal`) and its own Postgres volume (`fraud-demo_postgres_data`). Other projects,
containers and volumes are not touched. The root `.env` is not read.

## Prerequisites

- Docker Desktop with about 8 GB RAM and 4+ CPUs.
  - The backend images are built for `linux/amd64`, so on Apple silicon they run under emulation. This is slower but works.
- Node.js 20 or newer (key generation and signing), Python 3.10 or newer (standard library only; no venv needed), and bash.
- Free local ports: 8098 (gateway). The demo binds to 127.0.0.1 only.

## Commands

All commands go through one entry script, run from the repository root:

| Step | Command | Typical time |
| --- | --- | --- |
| Build and start | `tools/local-demo/demo.sh up` | 15-30 min first time (image builds), about 1 min after |
| Seed both tenants | `tools/local-demo/demo.sh seed` | about 2 min |
| Backfill history | `tools/local-demo/demo.sh history [--days 21]` | about 9-10 min (1.37 million records; measured 9 min 18 s) |
| Train and approve models | `tools/local-demo/demo.sh train` (run `live` alongside) | 1-2 min after live starts for the wallet API; disbursements needs 50 shadow-scored payouts, so 5-30 min depending on the hour |
| Live traffic | `tools/local-demo/demo.sh live [--scale 1] [--duration SECONDS] [--give-up-after MINUTES]` | until Ctrl-C |
| Live traffic in the background | `nohup tools/local-demo/demo.sh live > .local/demo/live.log 2>&1 &` | until `live-stop` |
| Is a generator running, its state and last decision | `tools/local-demo/demo.sh live-status` | seconds |
| Stop the generator | `tools/local-demo/demo.sh live-stop` | seconds |
| Retrain over the active anomaly models (scheduler, trainer, shadow, gate, admin approval; needs live traffic; sets `schedule.interval_hours` to 1 and `gate.min_rank_correlation` to 1 for the run and restores them; approves only a candidate trained by a request of this run, see `demo_retrain.py`) | `tools/local-demo/demo.sh retrain` | 5-40 min |
| Attacks | `tools/local-demo/demo.sh attack stolen-key` or `... attack all` | about 1 min for all |
| Counts | `tools/local-demo/demo.sh status` | seconds |
| Investigator outcomes on a sample of open cases (attack cases mostly confirmed risk, 30% of normal cases false positive; see "Case outcomes") | `tools/local-demo/demo.sh outcomes [--max-cases 60] [--scan-limit 300] [--dry-run]` | under a minute |
| Login check (each account with its own password; another account's password is refused) | `tools/local-demo/demo.sh login-check` | seconds |
| Live dashboard check: each tenant admin reads the dashboard's sections through the BFF, read-only (see "Live dashboard") | `tools/local-demo/demo.sh dashboard-check` | seconds |
| Register sign-in and sign-out redirects on the existing Keycloak client and set each demo user's own password | `tools/local-demo/demo.sh sync-identity` (also run by `up`) | seconds |
| Compose status and logs | `tools/local-demo/demo.sh ps`, `tools/local-demo/demo.sh logs decision-engine-service` | |
| Rebuild after a code change | `tools/local-demo/demo.sh rebuild decision-engine-service decision-engine-worker` | a few minutes |
| Remove | `tools/local-demo/demo.sh down` (add `--purge-config` to also delete `.local/demo`) | |

`down` removes only the `fraud-demo` project: its containers, its network and its volume.

Live traffic and attacks can run at the same time in two terminals.

Local `seed` looks up existing demo resources by name on rerun. If a step fails, the command stops
with `FAILED: ...` and exits non-zero.

### Check the Wallet decision path after an update

Use `tools/local-demo/demo.sh up` for a full upgrade. It builds the migration images, runs the shared schema migrations and starts the updated services without removing the demo volume. `rebuild` only replaces the named services and skips dependencies. Do not use `down` to upgrade a demo whose data you need.

The demo enables direct, tenant-scoped PostgreSQL reads for the Decision Engine API and worker. Ingestion captures rollups and eligible decision queries use them when ready. Unsupported queries and unavailable summaries retain the raw read path. Existing published scenarios can still need rollup registration. Confirm the query path before attributing a change to rollups. The optional reporting replica stays off in this one-database demo.

On an isolated synthetic demo with the default port free, run the following from the repository root. Each load step appends transactions. Allow the history load to finish and stop any separate live generator before comparing runs.

```sh
DECISION_DB_TIMING=true tools/local-demo/demo.sh up
tools/local-demo/demo.sh seed
tools/local-demo/demo.sh history --days 14 --scale 0.15 --replay 40
for run in 1 2 3 4; do
  node tools/stress-test/find-breaking-point.mjs --target http://localhost:8098 \
    --step-seconds 25 --out ".local/demo/measurements/run-$run" || break
done
node tools/stress-test/find-breaking-point.mjs --target http://localhost:8098 \
  --steps 8 --step-seconds 25 --large-payout-every 5 --out .local/demo/measurements/coverage
```

The first four runs use standard payouts. The additional coverage step crosses the merchant rule's GHS 5,000 threshold every fifth attempt. Look for `decision_db_timing` log windows within that step, with successful `rollup_aggregate` operations and no `wallet_count_merchant` fallback. An HTTP 200 alone cannot prove which query ran. Re-run `up` without the timing flag for the usual logging level. To compare raw reads, set `DECISION_ENABLE_ROLLUP_AGGREGATES=false` during `up` and keep Ingestion capture enabled.

### Seed a running EC2 demo stack

After deploying and verifying EC2, run this **on the EC2 host**, from the repository root, with
Bash, Python 3.10+, Node.js 20+, and access to Docker and the deployment's private identity files:

```sh
sudo bash tools/local-demo/demo.sh seed \
  --origin http://PUBLIC_IPV4:8088 \
  --connect-host PRIVATE_IPV4 \
  --compose-project fraud-ec2 \
  --identity-dir .local/auth-provider \
  --confirm-demo
```

For office-restricted HTTP, use the configured public origin for sign-in and the EC2 private bind
address for the connection from the host. For a TLS deployment, use its HTTPS origin and omit
`--connect-host`. `--identity-dir` defaults to `.local/auth-provider`. If Node.js is installed only
for your shell user, ensure it is also on the command's PATH when running with `sudo`.

The script uses the running containers and the application's APIs; it does not need an RDS URL or
run migrations. It creates synthetic tenants and demo users, so only run it on an approved demo
deployment. Demo account credentials, client keys and progress are kept in
`.local/demo-seed-fraud-ec2/` (override with `--demo-dir`). Use the same directory when retrying;
seed refuses to take over an existing tenant or Keycloak account not recorded there. Keep that
directory private and retain it across runs.

### Backfill history on EC2/RDS

After EC2 seed finishes, install the `psql` client on the EC2 host if it is not
already available. Leave ingestion rollups enabled and use a demo profile refresh
interval such as `30s` so it fits inside the 10-minute refresh wait. Start with a
small synthetic workload (this smoke run is not intended to produce enough
feature vectors to train models):

```sh
sudo bash tools/local-demo/demo.sh history \
  --origin http://PUBLIC_IPV4:8088 \
  --connect-host PRIVATE_IPV4 \
  --compose-project fraud-ec2 \
  --database-url-file /secure/rds-database.url \
  --days 1 --scale 0.1 --workers 2 --replay 100 \
  --confirm-demo
```

Pass the same `--demo-dir` and `--identity-dir` if you overrode either during seed.
Use the existing owner-only app URL file, or an owner-only URL file for a reader
with `SELECT` on `core_ingestion.rollup_pending_deltas_v1` in the same RDS database.
The tool verifies the RDS endpoint against the recorded deployment target and uses
verified TLS and a read-only transaction for this backlog check. Ingest and
decision replay still go through the application's APIs. Use an isolated demo
deployment, and don't blindly rerun after a partial failure: history is not resumable
and completed batches are not rolled back. `train`, `live`, and other local demo
commands do not accept these deployment flags.

The tooling's unit tests (no network or Docker needed) run from the repository root with
`python3 -B -m unittest discover -s tools/local-demo/tests -v`; `-B` keeps bytecode caches out of the
tracked directory.

## Login details

The URL is **http://localhost:8098**.

Credentials are generated on the first `up` and stored only in the git-ignored file
`.local/demo/demo.env`:

- `DEMO_ADMIN_A_EMAIL`: tenant administrator of the wallet API tenant.
- `DEMO_ADMIN_B_EMAIL`: tenant administrator of the disbursements tenant.
- `DEMO_ANALYST_A_EMAIL`, `DEMO_ANALYST_B_EMAIL`: case investigators (inbox members); they land on the case inbox after sign-in.
- `DEMO_ADMIN_A_PASSWORD`, `DEMO_ANALYST_A_PASSWORD`, `DEMO_ADMIN_B_PASSWORD`, `DEMO_ANALYST_B_PASSWORD`:
  each account's own password, so browser autofill keeps them apart.

A demo created before per-account passwords has one shared `DEMO_USER_PASSWORD`; the scripts use it as
the fallback until the per-account values exist. `tools/local-demo/demo.sh sync-identity` generates any
missing per-account password into `demo.env` (it never rotates one that exists) and sets it on the
existing Keycloak user, without restarting anything or removing data; signed-in browser sessions keep
working. `seed` also sets each user's password from `demo.env` when it creates or updates the user.
After the change, sign in with the new password (update any saved browser password).

Tenant display names come from `DEMO_TENANT_A_NAME` and `DEMO_TENANT_B_NAME` in the same file. The
defaults are "Wallet API" and "Disbursements". A name is read when the tenant is created, so set it
before the first `seed`.

Each sign-in session belongs to one tenant, and the frontend has no tenant switcher. To see the other
tenant, sign out (sidebar or My account) and sign in as its administrator: sign-out also ends the
Keycloak session, so the next sign-in asks for credentials. A demo created before this behaviour needs
`tools/local-demo/demo.sh sync-identity` and `tools/local-demo/demo.sh rebuild auth-service frontend`
once. Use a private window if you want both tenants open at once.

Other generated material lives under `.local/demo/`:
- service signing keys: `auth-provider/`
- the API client keys of the traffic generator: `client-keys/`
- created resource ids: `state.json`

## What gets created

### Tenant `wallet-api`: merchant payments API

- **Data model**:
  - tables `merchants`, `api_keys`, `wallet_transactions` (trigger);
  - links transaction to merchant, transaction to key, and key to merchant.
- **Profiles**:
  - `wa_key_amount`: amount per API key, with separate baselines for collections and payouts;
  - `wa_merchant_amount`: amount per merchant, with a peer group by merchant category.
- **Seen-value sets**: `wa_key_ips` and `wa_key_agents`, the source IPs and user agents used by each key.
- **Scenario "Wallet API transaction risk"** (review 30, block and review 60, decline 100). Rules:
  - plain comparison (payout of GHS 20,000 or more);
  - `z_score` (amount against the key's baseline);
  - `percentile_rank` (amount within the merchant's profile);
  - `ratio_to_baseline` (merchant payout sum over the last hour against `hourly_sum_p95`);
  - aggregates (dormant merchant; 3 or more distinct keys from one IP in an hour; burst of GHS 1 debits);
  - `is_novel` (new IP and new user agent for the key) combined with `matches_pattern` (scripting user agent);
  - `matches_pattern` on the narration (test or probe debits);
  - `has_risk_signal` (key flagged by an earlier decision);
  - `risk_signal_score` (customer wallet);
  - `anomaly_score(wa_txn_anomaly)`.
- **Workflows**:
  - block and review or decline sets the risk signal `flagged_by_rules` on the API key (weight 40) and on the customer wallet (weight 30), each for 1 day. The rules that read these signals add +25 and +10, below the review threshold, so a flag on its own never causes another flag (no feedback loop);
  - block and review or decline opens a case in the "Wallet API alerts" inbox.
- **Anomaly**: feature set `wa_txn_features` (9 features, including statistical functions and aggregates), bound to alias `wa_txn_anomaly`.
- **Monitor** `wa_blocked_decision_spike`: decision counts, firing on 3 or more blocked or declined decisions in a 15-minute window. It opens a case.

### Tenant `disbursements`: bulk disbursement product

- **Data model**:
  - tables `clients`, `float_accounts`, `disbursement_payouts` (trigger, one record per payout line);
  - links payout to client and payout to float account.
- **Profiles**:
  - `db_client_amount`: payout amount per client;
  - `db_client_batch_size`: batch size per client;
  - `db_float_amount`: payout amount per float account, also used as the monitor's rollup source.
- **Seen-value set**: `db_client_beneficiaries`, the beneficiary accounts paid by each client.
- **Scenario "Bulk disbursement risk"**. Rules:
  - `z_score` on batch size;
  - plain comparison (batch of 500 or more lines);
  - `percentile_rank` (payout amount within the client's profile);
  - `ratio_to_baseline` (client's hourly payout sum);
  - aggregate plus arithmetic (the client's payouts from one float in the last hour divided by the float balance before);
  - `is_novel` beneficiary combined with `time_of_day_rarity`, and separately with a self-approved batch;
  - `time_of_day_rarity` on its own;
  - two-field comparison (maker equals checker);
  - `has_risk_signal` on the client;
  - `anomaly_score(db_payout_anomaly)`.
- **Workflows**:
  - block and review or decline sets `flagged_by_rules` on the client (read back by a +20 rule);
  - block and review or decline opens a case in the "Disbursement alerts" inbox.
- **Anomaly**: feature set `db_payout_features`, bound to alias `db_payout_anomaly`.
- **Monitor** `db_float_outflow_spike`: a rollup threshold that fires when payouts from one float account exceed GHS 150,000 within 15 minutes. It opens a case.
  - It counts **all activity** (`source.population: all_activity`). Payouts that rules decline open cases, which puts them under
    training exclusion. The profile behind the rollup leaves them out of its baseline, but the monitor still counts them, so a drain
    that the rules already decline still raises the alarm.
  - A demo seeded before populations existed has this monitor stored as `baseline_eligible` (decision-engine migration 000052
    keeps old monitors' behaviour). Run `tools/local-demo/demo.sh seed` again: it changes only the population of the existing monitor
    through the monitor API (a new monitor version; open detection signals resolve with `monitor_changed`).
  - After ingestion migration 000016, all-activity counts of the float rollup may be marked available only from the migration time
    (`all_activity_from` on the monitor source). Earlier windows are recorded as `skipped_population_unavailable`, not as zero.
  - Its source is the profile rollup `db_float_amount`, because ingestion offers monitors no other rollup on that field. A profile rollup leaves out records that are in open cases (training exclusions).
  - So when the rules already decline every drain line, and each line goes into a case, the lines drop out of the rollup and the monitor does not fire.
  - The monitor catches outflow that the per-line rules let through. In this run, before the float-drain rules were tuned, 17 approved and 7 reviewed lines produced GHS 362,491 in one window and fired it.
  - The decision-count monitor in `wallet-api` is not affected.

### Tenant `starter`: an empty tenant for starter rule packs

`demo.sh seed` also creates a third tenant, `starter` (display name `DEMO_TENANT_C_NAME` in `.local/demo/demo.env`,
default "Starter payments"), from `demo_starter.py`:
- one administrator (`DEMO_ADMIN_C_EMAIL` / `DEMO_ADMIN_C_PASSWORD`; added to `demo.env` once if missing, never rotated);
- one table, `payments` (API key, caller IP, user agent, endpoint, amount, narration, beneficiary, product, response status);
- an API client and 40 recent records; `demo.sh live` adds about one request every 5 seconds;
- no rules, scenario, statistical definitions, models, inbox or monitors. Its decisions return no outcome until a
  scenario is published.

`demo.sh starter-import PACK` imports one starter rule pack (README of the decision engine, "Starter rule packs") with the
suggested field mapping and every available rule, then prints the review link. Packs whose roles the table cannot fill
list those rules as unavailable with the reason. The other packs stay un-imported for a walkthrough of the
Detection > Starter rule packs page. The tenant's IPs come from the documentation ranges; it is not used by `status`,
`attack`, `history` or `train`.

### Synthetic data

Every merchant, client, person, wallet, key and IP is synthetic:
- merchants are `merchant-a`, `merchant-b` and so on;
- normal callers use the documentation IP ranges 198.51.100.0/24 and 203.0.113.0/24;
- attackers use 192.0.2.0/24.

## How the traffic works

- **One rate model** (`demo_traffic.py`) drives both history and live traffic, so live traffic continues the baselines instead of dwarfing them.
  - Wallet API: about 3,600 transactions per hour at the midday weight, with quiet nights and 30% fewer at weekends.
  - Disbursements: about 1.5 batch uploads per client per hour, during office hours only.
  - If live traffic ran much faster than the history, every volume rule and count feature would fire on normal traffic.
- **history** streams 21 days of backdated traffic: about 1.3 million wallet transactions and 58,000 payout lines.
  - The records are ingested in batches of 500 through the batch ingestion API, using each tenant's own API client.
  - It waits until the rollup applier and the profile refresh have folded the history into the baselines.
  - It then decides 1,500 records per tenant again through `/decisions/all`, so the decision engine logs their anomaly feature vectors. The records are sampled evenly over the last 7 days, so the model sees every hour of the day.
- **live** follows the same model.
  - In the daytime that is about 1-1.4 wallet transactions/s plus a few disbursement lines/s while a batch is arriving; at night it is much less.
  - `--scale N` multiplies the rate. Well above 1, it is a genuine volume spike, and the baselines will flag it.
  - Each record is ingested, then decided with the synchronous inline endpoint `POST /v1/tenants/{t}/decisions/all` on the same object id.
  - It prints one line per decision: tenant, entity (API key, or client/batch), amount, outcome, score, anomaly score, decide latency, and the top rules that hit.
- **Outages do not stop live traffic** (`demo_live.py`).
  - When a request fails because of an outage (a token refusal, a 5xx, a refused connection while
    `demo.sh rebuild` recreates a service), the generator prints one `DEGRADED: ...` line with the
    classified first error. It then pauses new submissions: generated records are dropped, not queued,
    so no backlog builds up. Every few minutes it prints a `STILL DEGRADED` reminder.
  - It retries one record at a time with exponential backoff (1 s doubling to 60 s, with jitter). The
    first success prints one `RECOVERED after ...` line with the number of failed retries and skipped
    records.
  - It gives up after `--give-up-after` minutes of continuous failure (default 30; 0 = never). It gives
    up at once on an error that retrying cannot fix: missing client key files or proof failure, HTTP 403
    (missing scope), HTTP 404 (unknown tenant or route), another 4xx from a service, or a token-endpoint
    400. The list is in `classify` in `demo_live.py`.
  - The cached access token is dropped after a failed exchange or a 401, and the next attempt signs a
    new client proof from the key directory.
  - At most 64 requests are in flight; beyond that, records are dropped and counted.
  - `demo.sh rebuild` and `ai-assist up` recreate only the named services (`--no-deps`) and never signal
    the generator, which rides through the restart in the degraded state. The nginx gateway re-resolves
    service names every 10 s, so a recreated container is found again.
- **Why this exists: clock skew after sleep.** On 2026-12-07 the generator stopped after 13
  consecutive `POST /oauth/token 401` responses. The client proof is signed on the host (`iat` = host
  time, valid 60 s) and checked inside the Docker VM, which allows 5 s of clock difference. After the
  laptop slept, the host clock ran minutes ahead of the Docker VM clock, so every proof was refused as
  `invalid_client`, and the old loop stopped after 20 failures.
  - The generator now reads the gateway's `Date` header and names the skew in the degraded line, for
    example `host clock is 463 s ahead of the server; client proofs are rejected until clocks agree`.
    It never fakes `iat`; it recovers on its own once the clocks agree again.
  - auth-service now logs the reason for each denied exchange (`client token exchange denied`, with
    `reason=assertion_not_yet_valid` and `clock_offset_seconds` for this case). The response stays
    `invalid_client` for every reason.
- **live-status** reports:
  - whether a generator is running (pid file `.local/demo/live.pid`, checked against the live process);
  - where its stdout goes (the log file of the `nohup` command);
  - its state (`running` or `degraded`, with since when), counters, last decision time, last error and
    measured clock skew, from `.local/demo/live-status.json`, which the generator rewrites at most
    every 2 s and on every state change.

  Without a running generator it also prints each tenant's latest `core.decisions.created_at`
  (read-only). It also lists generators started without a pid file (by an older version), and a second
  `live` refuses to start while one is running. Example:

  ```text
  live generator: running, pid 51234, started 2026-12-07T17:20:01Z
    log: <repo>/.local/demo/live.log
    state: degraded since 2026-12-07T17:31:02Z; status written 2026-12-07T17:35:12Z (0m01s ago)
    decisions 1234, failed requests 13, records skipped while degraded 250, dropped for overload 0
    last decision: 2026-12-07T17:31:01Z (4m12s ago)
    host clock minus server clock (gateway Date header): +463 s  <- client proofs fail beyond 5 s
    last error: token_rejected: token endpoint refused the client proof (HTTP 401 {"error":"invalid_client"}); host clock is 463 s ahead of the server; client proofs are rejected until clocks agree
  ```
- **attack** sends named sequences:

| Attack | Tenant | What it does | Rules expected to fire |
| --- | --- | --- | --- |
| `stolen-key` | wallet-api | A real merchant key is used from a new attacker IP with a fresh `python-requests` agent, sending 8 payouts of GHS 3,500-9,500 | new IP and agent with scripting client, scripting client, key z-score, then risk signal on the key |
| `multi-key-source` | wallet-api | One IP presents the keys of 6 different merchants | distinct keys per IP, scripting client, novelty |
| `probe-then-payout` | wallet-api | Five GHS 1 "test" debits, then an GHS 18,500 payout from a `curl` client | probe debit, probe burst, novelty, z-score, large payout |
| `dormant-merchant` | wallet-api | `merchant-k`, silent for two weeks, sends large payouts from its usual IP | dormant merchant, key z-score, merchant percentile |
| `float-drain` | disbursements | `client-c` pays out 24 lines of GHS 12,000-18,000 from the shared `float-1` until most of the float is gone | float drain, hourly burst, percentile, anomaly (see the monitor note below) |
| `oversized-batch` | disbursements | `client-f` sends lines of a self-approved 900-line batch through the API to never-seen beneficiaries | batch z-score, very large batch, maker equals checker, new beneficiary on a self-approved batch |

`attack all` runs the six attacks in sequence.

### Case outcomes

Rule performance and the AI reviewer's `rule_outcomes` evidence measure rules by the outcomes
investigators set when they close cases. `outcomes` plays the investigator on a sample of the open
decision cases of each tenant, through the real close action (`POST /api/cases/tenants/{t}/cases/{id}/close`
with an outcome and closing findings, signed in as the tenant's case investigator):

- a case holding a decision of an attack above is closed `confirmed_risk` (85%) or `valuable_alert`;
- 30% of the cases of normal traffic are closed `false_positive`; the rest stay open.

Attack decisions are recognised from their evaluated fields with the generator's own markers: the
attacker IP range 192.0.2.0/24, payouts of the dormant merchant, a disbursement line approved by its own
initiator, or a line above the largest normal amount. The choice per case comes from a hash of the case id,
so a re-run makes the same choice; only open cases are read and nothing is reopened. At most
`--max-cases` (default 60) cases are closed per tenant (the cap is split between attack and false-positive closures in proportion, ordered by an independent hash so a capped run keeps the outcome mix), and at most `--scan-limit`
(default 300) open cases are inspected. `--dry-run` prints the plan only.

Run it after the stack has been rebuilt with the decision-engine rule performance migration and the case
training-state feed enabled (case-manager `CASE_TRAINING_STATE_DECISION_ENGINE_URL`, set by
`bootstrap.mjs`), after `attack` (and some `live` traffic) has created cases. Rule performance shows the
outcomes once the hourly rollup has folded the decisions' hours: up to `RULE_PERFORMANCE_ROLLUP_LAG`
(default 10 minutes) after the end of the hour in which the decisions were made.

## Event time vs ingestion time

- **Rollups and profiles use event time** (`created_at`). The backdated history therefore produces
  real 21-day baselines: hourly sums, percentiles and time-of-day rarity.
- **Aggregates in rules** filter on `created_at`, relative to the triggering record's own time.
- **Seen-value sets use ingestion time.** Every IP, user agent and beneficiary in the history counts as
  seen at load time.
  - A set's coverage starts when it is created. `is_novel` answers only for a lookback window that starts after that point, and the lookback may not exceed the set's retention (90 days in the demo).
  - **The lookback grows with coverage.** Ingestion rewrites a value's `last_seen_at` at most once every 24 hours, so the recorded last sighting can be up to a day older than the real one. When that recorded sighting falls within the 24 hours before the window starts, `is_novel` cannot tell whether the value was used inside the window and answers null (`last_seen_throttle_ambiguous`). With the old 15-minute lookback, almost every repeat beneficiary hit this case. A lookback of at least 24 hours plus a value's usual gap between uses answers it definitely.
  - Each `seed` therefore sets the longest lookback the sets' coverage allows: the age of the youngest set, capped by retention, in whole days from one day on, otherwise whole hours, and `15m` below one hour. If a live scenario has another lookback, `seed` publishes it through the normal path: a draft copied from the live iteration, in which only the `is_novel` lookback constants (and the descriptions that quote them) change, then validate, commit, prepare and publish. When the lookback already matches, nothing changes. Run `seed` again after a day or two to lengthen it.
  - `DEMO_NOVELTY_LOOKBACK` in `demo.env` fixes the lookback instead.
  - A change takes effect for a value only once its recorded last sighting is inside the new window. History values keep their load-time `last_seen_at` until a sighting at least 24 h later rewrites it.
  - Novelty is always combined with a second condition (scripting client, unusual hour, self-approval). Values seen before the window answer false or null, never a false "novel".
  - Right after the first `seed`, the coverage is minutes old, so the lookback is `15m`, and novelty rules answer null and are skipped for those first 15 minutes.
- **Anomaly feature vectors** are logged when a decision is made, so the training window counts
  decision time, not event time. That is why `history` decides the latest history records again.
- **`time_of_day_rarity`** compares the live wall-clock time against each client's office-hours
  profile. The unusual-hour rules fire only when you run the demo outside 07:00-18:00 UTC.

## GeoIP

No GeoIP database is downloaded or used, because its licence is unconfirmed. The demo configures
empty GeoIP paths, and no rule depends on IP country or ASN. IP-based rules use the exact address
only (novelty per key, and distinct keys per IP).

## Guided tour of the frontend

Sign in as the wallet API administrator, then:

1. **Your data** (`/your-data`): the three tables and their links. Open `wallet_transactions` to browse ingested records.
2. **Statistical definitions** (`/statistical-definitions`): the profiles with backfill and refresh state, and the seen-value sets.
3. **Detection** (`/detection`): open "Wallet API transaction risk".
   - The **rules** of the live iteration show each statistical function.
   - **Live** shows decisions as they arrive (run `demo.sh live` in a terminal).
   - **Workflow** shows the risk-signal and case rules.
4. **Decisions**: open a declined decision from the live view. Each rule's evaluation tree shows the values, including the anomaly score and lineage.
5. **Models** (`/models`): feature set `wa_txn_features`, alias `wa_txn_anomaly`, the trained model, the approval made by `demo.sh train`, and the shadow comparison.
6. **Monitors** (`/monitors`): `wa_blocked_decision_spike`, its evaluations and its signals.
   - Signals appear about 15-16 minutes after an attack: a window is evaluated after it closes, plus the 60-second settle time.
7. **Cases** (`/cases`, `/cases/inboxes`): cases opened by blocked decisions and by monitor signals, in "Wallet API alerts".

Then sign in as the disbursements administrator and repeat. Use `float-drain` and `oversized-batch`.

The analyst users only see the case pages for their inbox.

## Live dashboard

The dashboard (`/dashboard`) shows the following for roles with
`decisions:read`:

- decisions per bucket by outcome over 15 minutes, 1 hour or 24 hours;
- top triggered rules;
- the anomaly score distribution;
- the time of the last decision.

It also shows open monitor signals (`monitors:read`) and open cases
(`cases:read`, for the caller's inboxes).

The counts come from a per-minute rollup that the decision-engine worker
maintains (decision-engine README "Live dashboard"). Counting starts when
migration 000058 is applied, so a demo that existed before then shows no
earlier decisions. The page says so.

### Updating a running demo

This uses no seeding and leaves existing data untouched.

1. Rebuild the services that changed. The migrate service applies
   decision-engine 000058. Case-manager has no new migration, only the
   `case-counts` route.

   ```
   tools/local-demo/demo.sh rebuild decision-engine-migrate decision-engine-service decision-engine-worker case-manager-service frontend
   ```

2. Keep or start traffic: `tools/local-demo/demo.sh live-status`, or
   `nohup tools/local-demo/demo.sh live > .local/demo/live.log 2>&1 &`.
3. After about 30 seconds (one 15 s rollup interval plus a decision or two),
   run `tools/local-demo/demo.sh dashboard-check`. It reports each tenant as
   LIVE when:
   - the last decision is under 2 minutes old;
   - the 15-minute window counted decisions;
   - the rollup is not more than 2 minutes behind.

   It also prints the open signal and case counts. An HTTP 404 names the
   service still to rebuild.

### Checking in the browser

Sign in as a tenant administrator and open `/dashboard`. Choose "15 min".
You should see the following:

- **Last decision:** under a minute ago, and updated every 30 seconds.
- **Timeline:** the right-most bucket grows.
- **Tab hidden:** the freshness line says "auto-refresh paused while this
  tab is hidden", and the browser's network panel shows no
  `decision-activity` requests until the tab is visible again.

After `demo.sh attack stolen-key`, the decline and review counts rise and
the attack's rules lead "Top triggered rules".

## Resource use and limits

- **Memory and disk** (measured): 16 running containers use about 2.0 GB of RAM in total. Postgres and Keycloak use the most, about 0.5-0.7 GB each. After `history`, the Postgres volume holds about 6.3 GB.
- **CPU**: during `history`, Postgres uses about 3 cores and ingestion about 1.2 cores. At live rates, the stack is mostly idle.
- The default demo's configured pools total 71 of the 80 available PostgreSQL connections after reserving 20. This includes one trainer job and excludes the optional screening worker. The Ingestion worker can run two maintenance jobs and one apply job with six connections. The Decision Engine worker has five outbox slots and five workflow slots within its shared limit of 20 active jobs.
- **Demo-only intervals** in `tools/local-demo/compose.demo.yml` (not production values):
  - profile refresh every 30 s;
  - training scheduler every 1 min;
  - anomaly gate every 1 min.
- **Training settings** are relaxed per tenant through the training-settings API:
  - 1,200 rows minimum (history decides 1,500 sampled records per tenant);
  - shadow gate after 50 scored samples with no minimum hours.
- **Change-point monitors** need 4 or more weeks of baseline, so the demo uses threshold monitors only.

## Behaviour worth knowing

- **Monitor signals arrive minutes after the window.**
  - Windows are 15 minutes and are evaluated after they close plus 60 s of settle time.
  - Decision-count monitors also wait for the decision-count cursor, which deliberately trails real time by 5 minutes to absorb late commits.
  - So a rollup monitor fires about 1-2 minutes after the quarter hour, and a decision-count monitor about 6-7 minutes after it.
  - A monitor case is opened in the tenant's inbox.
  - The product treats a 4xx from case-manager as permanent. If a signal shows the operational signal `case_delivery_failed`, that signal never gets a case. Disable and then enable the monitor (on the Monitors page, or `POST .../monitors/{id}/disable` and `.../enable` with `expected_version`). This resolves the open signals, and the next breach opens a new signal and delivers a new case.
- **Cases exclude records from model training.** Payouts in open cases (for example every attack line) are excluded from anomaly training and from the gate's shadow sample. The disbursements model therefore needs 50 normal payouts in shadow before the gate asks for approval.
- **Carried risk.**
  - Keys, wallets and clients hit by an attack carry `flagged_by_rules` for a day. Their later normal transactions score +25, +10 or +20, which on its own stays below the review threshold.
  - A probed key also gets the trivial-debit burst rule (+20) for 30 minutes. Normal traffic on it therefore lands in review for that half hour, as a compromised key should.
- **Novelty needs coverage.** See "Event time vs ingestion time": wait 15 minutes after `seed` before running the novelty-based attacks.
- **Changing rules.** `seed` leaves a scenario that is already live unchanged, except for the `is_novel` lookback it rolls out (see "Event time vs ingestion time"). To change other rules, edit them in the frontend (Detection, then the scenario, then a new draft), or reset with `down` and seed again.

## AI Assist: model providers, reviews and the tenant setup assistant

The AI Assist worker is optional and not started by `up`. It runs as compose service
`adaptation-review-service` in the same `fraud-demo` project (`docker-compose.adaptation-review.yml` plus
`tools/local-demo/compose.ai-assist.yml`), with the existing `adaptation-review` identity. Its config is
written to `.local/demo/adaptation-review/` from the git-ignored file `.local/ai-assist.env`.

| Step | Command |
| --- | --- |
| Rebuild the decision engine (migrations 000055 and 000056) and ingestion after pulling this change | `tools/local-demo/demo.sh rebuild decision-engine-migrate decision-engine-service decision-engine-worker ingestion-service frontend` |
| Write config, build and start the worker (it reports its provider and model on start) | `tools/local-demo/demo.sh ai-assist up` |
| Same, but with the canned replay provider whatever `.local/ai-assist.env` says (free; run plain `up` to switch back) | `tools/local-demo/demo.sh ai-assist up --replay` |
| One minimal call to the configured provider | `tools/local-demo/demo.sh ai-assist check` |
| Enable AI Assist model calls for the tenant as its administrator (audited; prints the provider that will receive its data) | `tools/local-demo/demo.sh ai-assist enable wallet-api --reason "Local demo"` |
| Ask for a setup suggestion as the tenant admin and wait | `tools/local-demo/demo.sh ai-assist suggest wallet-api --description "Merchant payments API..."` |
| Queue a manual review of the latest complete hour as the tenant admin and wait (prints attempts, proposals and dropped items) | `tools/local-demo/demo.sh ai-assist enable disbursements --reason "Local demo"`, then `tools/local-demo/demo.sh ai-assist review disbursements` |
| Print the latest suggestion with item states and dependencies | `tools/local-demo/demo.sh ai-assist show wallet-api` |
| Accept everything and apply it (definitions, a **disabled** feature set, an **unpublished** scenario draft) | `tools/local-demo/demo.sh ai-assist accept-all wallet-api` |
| Worker logs / stop the worker | `tools/local-demo/demo.sh ai-assist logs`, `tools/local-demo/demo.sh ai-assist down` |
| Turn model calls off again for the tenant | `tools/local-demo/demo.sh ai-assist disable wallet-api --reason "Done"` |

AI Assist model calls are **opt-in per tenant**: until a tenant administrator enables them, no data from that
tenant goes to a model provider. `suggest` and `review` check this first and, when model calls are off, stop with the
`enable` command to run and the provider that would receive the data. Migration 000056 keeps tenants that had
already used AI Assist enabled (for example `wallet-api` after an earlier `suggest`), in which case `enable`
reports that nothing changed. In the frontend an administrator uses **Enable AI Assist for this tenant** on the
AI Assist page; its confirmation names the reported provider and model.

In the frontend the same flow is **AI Assist > Suggest a setup**, then the proposal's Definitions / Model
features / Rules sections, per-item Accept/Reject and the three Apply steps.

Provider selection (`.local/ai-assist.env`; `/.local/` is in `.gitignore`):

```text
# Default when the file is missing: canned responses, nothing leaves the machine.
AI_ASSIST_PROVIDER=replay

# OpenRouter: one key and a model slug that supports structured outputs.
AI_ASSIST_PROVIDER=openrouter
OPENROUTER_API_KEY=...
OPENROUTER_MODEL=anthropic/claude-sonnet-4.5

# Amazon Bedrock: region, model or inference profile id, and AWS credentials.
AI_ASSIST_PROVIDER=bedrock
AWS_REGION=us-east-1
BEDROCK_MODEL_ID=us.anthropic.claude-sonnet-4-5-20250929-v1:0
AWS_ACCESS_KEY_ID=...
AWS_SECRET_ACCESS_KEY=...
AWS_SESSION_TOKEN=...        # when using temporary credentials
# BEDROCK_ROLE_ARN=arn:aws:iam::123456789012:role/...   optional role to assume
```

The model ids are examples taken from the providers' model pages (Claude Sonnet 4.5; AWS lists it in the
Legacy stage with end of life on 2027-04-08, so prefer a current model from "Models at a glance"). Check
availability in your account and region (Bedrock model access must be enabled for the model; a `us.` profile
routes within US regions, `global.` anywhere). After changing the file run `tools/local-demo/demo.sh ai-assist up` again; it
rewrites the config and recreates the container, then `ai-assist check`.

What is sent to a real provider: the tenant's data-model metadata, the rule/feature function catalogue, the
names and settings of existing definitions, feature sets and scenarios, the optional business description, and
a sample summary (fill rates and distinct counts for every field; ranges and top values only for the fields
listed in `EVIDENCE_FIELDS` of `demo_ai_assist.py`). See
`backend/decision-engine-service/tools/adaptation-review/docs/AI_ASSIST_TENANT_SETUP.md` and
`AI_ASSIST_MODEL_PROVIDERS.md`. Model calls are off for a tenant until its administrator enables them, and can
be switched off again on the AI Assist page or with `ai-assist disable`.

The `replay` provider answers the `wallet-api` tenant with two canned answers. The first is a full
`tenant_setup_v2` response (expressions in the compact text form) with four deliberate errors, so the run
shows the per-item correction loop:
- a profile that duplicates the seeded `wa_key_amount`;
- a feature reading a profile nobody proposed;
- a rule reading a field the model does not have;
- a rule with a missing comma (reported with its position and the text around it).

The valid items are kept. The second answer is a `tenant_setup_correction_v2` that replaces the three failing
feature and rules (one now reuses `wa_key_amount`) and withdraws the duplicate profile, which the suggestion
lists under "Dropped during validation". Proposals record provider `replay`. While `suggest` waits it prints
each attempt as the worker records it (kind, items requested, valid and failing counts).

With a real provider the demo writes `max_tokens: 32000` for OpenRouter (reasoning models spend most of the
output budget on hidden reasoning; a live run used 8,000 to 12,500 reasoning tokens per attempt) and a
600-second per-attempt timeout (`codex_timeout_seconds`); attempts took 2 to 3 minutes. Bedrock keeps
`max_tokens: 16000`. See `AI_ASSIST_MODEL_PROVIDERS.md` ("Output budget and timeouts").

`accept-all` adds a profile and a seen-value set to the tenant, a disabled feature set and an unpublished
scenario draft. Ingestion builds the profile, which can take a few minutes over the demo history. Nothing is
published, bound to an alias or trained.

The `replay` provider answers a review (`review disbursements`, or **Run review** on the AI Assist page for
`disbursements`) with two canned answers chosen by response schema (`replay.responses_by_schema` in the written
config; setup requests use `replay.responses`). The first is a full `adaptation_review_v5` response with two
coverage-gap observations and two new-scenario proposals for `disbursement_payouts`; the second proposal's rule
formula (an hourly `agg(... SUM ...)` per client) lacks its closing parenthesis, so attempt 1 reports that proposal
with the character position and the text around the problem while the other proposal and both observations are
kept. The second answer is an `adaptation_review_correction_v5` that replaces only that proposal; the run then
stores both proposals as unpublished drafts for review. While `review` waits it prints each attempt (kind,
items requested, valid and failing counts), then the attempts' errors, the stored proposals with their
compact formulas and any items dropped during validation (also shown on the run page under "Dropped during
validation").

A canned review cannot know the run's evidence ids in advance: decision, ingestion, scenario and rule
evidence ids are row ids of the collected window. The canned answer therefore cites only
`scoring_policy:reviewer-guardrails-v1`, the evidence id of the scoring policy every review bundle includes,
and says that it does not analyse the window's records. It validates for `disbursements` in any window,
including an hour without traffic. Answering `wallet-api` with it shows partial acceptance instead: its
proposals name `disbursement_payouts`, fail the decision engine's validation in every attempt and are listed
as dropped, while the two observations are stored. Running `review` again suppresses the proposals as
duplicates of the first run (same fingerprint).

The demo worker runs with `scheduled_reviews_enabled: false`, so it makes no model calls on a schedule. It serves only requests made from the AI Assist page or by `suggest` and `review`.

The canned names are fixed. After `accept-all`, another `suggest` is refused (correctly, by the name
checks) because those names now exist. A real provider is given the tenant's existing definitions, and
the same checks refuse a duplicate name or an equivalent profile.

</details>
