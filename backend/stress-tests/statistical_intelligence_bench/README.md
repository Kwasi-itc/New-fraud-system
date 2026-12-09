# Statistical Intelligence Benchmark Harness

Benchmark harness for [STATISTICAL_INTELLIGENCE_PLAN.md](../../decision-engine-service/STATISTICAL_INTELLIGENCE_PLAN.md), built in
Phase 0 and extended for Phase 3. Later phases use it to show whether new decision-time reads stay within the added-latency budget
(§1 default: **≤ 5 ms at p99 per decision — not yet agreed by the product owner**) and whether
ingest throughput regresses.

It sits beside [`../high_load_aggregates/`](../high_load_aggregates/README.md). That harness benchmarks
raw SQL against a synthetic table; this one drives the **real services** (data-model, ingestion,
decision-engine) through their HTTP APIs, so the numbers include validation, rule evaluation,
decision persistence and the network hop.

## Safety

- `--database-url` is required and must name the database the services under test use. Its
  **database name** must contain one of the markers `disposable`, `bench`, `test`, `tmp` (the same
  set as `high_load_aggregates`) as a whole token, e.g. `si_phase0_disposable`. Markers in the
  host, user or password, or as a substring (`latest`), do not count. The check runs before any I/O.
- The harness confirms `current_database()` matches, then compares the data-model service's tenant
  list with `core.tenants` in the target database and refuses on a mismatch. After creating its
  tenant it checks that the tenant schema, the published scenario and the ingested rows all exist in
  the target database, and refuses otherwise.
- The harness itself runs only read-only SQL (`EXPLAIN ANALYZE` inside `BEGIN READ ONLY … ROLLBACK`).
  All writes go through the service APIs. `benchauth session` (auth fixture) inserts one
  `identity.sessions` row and refuses non-disposable database names.
- Each run creates a fresh tenant; nothing is deleted. Throw the database away afterwards.

## What it measures

| Workload | Question | Load model |
| :--- | :--- | :--- |
| `decision_path` | Current decision latency p50/p95/p99 and throughput at 1, 50 and 200 concurrent evaluations | Closed loop on `POST /scenarios/{id}/evaluate` with the scenario-A rule set against seeded history |
| `batch_ingest` | Batch ingest throughput (rows/s) | Fixed set of 500-row batches drained by N senders on `POST /ingest/{type}/batch` |
| `request_level` | One decision per simulated API request at a target request rate | Open loop: `POST /ingest/{type}` then `POST /scenarios/{id}/evaluate`; drops counted when `--request-max-in-flight` is reached |
| `tier1_compare` | Added latency of a tier-1 point read | Same closed-loop workload on a baseline scenario and a candidate scenario that differ only in one "slot" rule, interleaved in ABBA blocks |

The trigger object is a high-volume `api_requests_*` table (key ID, merchant, client IP, user agent,
route, auth result, timestamp). Rules resemble scenario A of the 28–30 Nov incident catalogue:
A3 distinct keys per IP in 24 h (aggregate), A8 invalid-credential count per IP in 10 min
(aggregate), A9/A4 key on the compromised/revoked lists and blocked-IP list membership (tier-1
custom-list reads), A7 all-zeros key (payload), plus the variant slot. Traffic is deterministic
(`--seed`): Zipf-distributed key popularity (hot keys), two home IPs per key, and 1% of requests
from a shared attacker IP pool.

The real peak API request rate is not known (plan §9 q1), so `--request-rate` takes a list.

## Outputs

`<output-dir>/<UTC stamp>-<label>.json` (authoritative) and `.md` (short summary). The JSON contains:
environment (git SHA, uncommitted service files in the working tree, `--service-build` label, feature
flags, auth mode, client platform, DB version/size/settings at start and end), dataset (rows, seed
throughput, table size, indexes created by publication preparation), every workload's p50/p95/p99,
throughput, errors by category with examples, rule-outcome counts (to catch a rule that is always
`skipped` and therefore never does its read), client CPU %, raw latency samples (`--keep-samples`,
default on), and `EXPLAIN (ANALYZE, BUFFERS)` for the named queries after seeding and after the workloads.
It also records `comparable_config` (what must match for two runs to be comparable), its
`comparable_config_fingerprint` and `comparable_config_fingerprint_version` (see "Comparable-config
fingerprint" below), the `run_profile`, and the `evaluation_semantics` of every published iteration.

## Running

### 1. A disposable stack

Use a throwaway PostgreSQL and the three services built from a known commit. Example used for the
recorded baseline (no volumes; non-default ports):

```bash
docker run -d --rm --name si-phase0-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=si_phase0_disposable \
  -p 127.0.0.1:55433:5432 postgres:16 -c max_connections=300 -c shared_buffers=256MB

# Clean copy of the commit under test (avoids half-edited working trees):
git archive HEAD backend | tar -x -C /path/outside/repo
# In each of data-model-service, ingestion-service, decision-engine-service: go build ./cmd/{server,migrate,worker}
# In auth-service: go build ./cmd/admin
# Migrate in compose order, each from its service directory:
#   data-model migrate up; auth admin -action migrate; ingestion migrate up; decision-engine migrate up
#   (decision-engine migrate needs DATA_MODEL_SERVICE_URL and INGESTION_SERVICE_URL set)
```

Services need typed platform auth (the old `SERVICE_AUTH_MODE` / `SERVICE_AUTH_TOKEN` are retired and
ignored). Build the fixture and generate keys:

```bash
cd backend/stress-tests/statistical_intelligence_bench/benchauth && go build -o /path/bin/benchauth .
/path/bin/benchauth keys -dir /path/auth -services backend/platform-auth/services.json
```

`start_stack.sh WORKDIR` starts all six processes with the settings used for the recorded baseline
(and refuses a non-disposable `DATABASE_URL`); stop them with `pkill -f WORKDIR/bin/`. It gives the ingestion
worker `WORKER_DATABASE_MAX_CONNS=5` (override with `INGESTION_WORKER_DATABASE_MAX_CONNS`): since the
rollup apply passes moved to their own `rollup_apply` queue (`ROLLUP_APPLY_QUEUE_NAME`, one worker by
default) the rollup pipeline needs `3 + ROLLUP_QUEUE_WORKERS + ROLLUP_APPLY_QUEUE_WORKERS` = 5 connections,
one more than before, and `ROLLUP_APPLY_INTERVAL` defaults to 5 s instead of 15 s (ingestion README "Rollup
worker settings"). Runs against older builds, including all files under `results/`, measured the 15 s
interval: drain times and fixture-readiness waits from them are not directly comparable with new runs. In detail, it
starts each process with `DATABASE_URL`, `PORT`, `PLATFORM_AUTH_KEYS_FILE=/path/auth/public-keys.json`,
`PLATFORM_AUTH_AUDIENCE=urn:fraud:<service-dir>`, `PLATFORM_AUTH_SIGNING_KEY_FILE=/path/auth/<id>.pem`,
`PLATFORM_AUTH_SIGNING_KEY_ID=bench-<id>`, `PLATFORM_AUTH_SERVICE_ID=<id>` where `<id>` is
`data-model-service`, `data-model-worker`, `ingestion-service`, `ingestion-worker`,
`decision-engine-service` or `decision-engine-worker`. Mirror the `docker-compose.yml` runtime settings
you want to measure (the baseline used `TENANT_DATA_READ_MODE=ingestion_http`,
`AGGREGATE_PUSHDOWN_MODE=enabled`, `AGGREGATE_PUSHDOWN_AGGREGATES=count,sum,avg,count_distinct`,
`AGGREGATE_SQL_STATEMENT_TIMEOUT=500ms`, `LIVE_DECISION_MODE=sync`, `WRITE_PATH_CONCURRENCY_LIMIT=200`,
`WRITE_PATH_OVERLOAD_MODE=defer_async`, `AGGREGATE_QUERY_CONCURRENCY_LIMIT=16`, `DATABASE_MAX_CONNS=0`,
no GeoIP file). The data-model worker must run: publication preparation builds the aggregate indexes.

### 2. The harness

Python 3.11+ with the pinned `requirements.txt` (`httpx` and its dependencies; already used by the other
stress harnesses). SQL goes through a local `psql` or, with `--psql-container`, `docker exec <container> psql`.

```bash
B=backend/stress-tests/statistical_intelligence_bench
export SI_BENCH_DATABASE_URL='postgres://postgres:test@127.0.0.1:55433/si_phase0_disposable?sslmode=disable'
export SI_BENCH_PSQL_CONTAINER=si-phase0-pg
export SI_BENCH_AUTH_DIR=/path/auth SI_BENCH_BENCHAUTH_BIN=/path/bin/benchauth SI_BENCH_AUTH_ADMIN_BIN=/path/bin/auth-admin
export SI_BENCH_TOKEN_COMMAND="$B/benchauth/fixture.sh token" SI_BENCH_TENANT_SETUP_COMMAND="$B/benchauth/fixture.sh setup"
export DATA_MODEL_URL=http://127.0.0.1:18180 INGESTION_URL=http://127.0.0.1:18181 DECISION_ENGINE_URL=http://127.0.0.1:18182

python3 $B/run_bench.py check-target --database-url "$SI_BENCH_DATABASE_URL"
python3 $B/run_bench.py run --label phase0_baseline --service-build "HEAD <sha> via git archive" \
  --history-rows 100000 --decision-concurrency 1,50,200 --request-rate 50,200 --compare-concurrency 1,50
```

Authoring calls use a `tenant_admin` user token (provisioned by `auth admin -action provision` plus a
fixture session); the measured hot path (ingest and evaluate) uses a tenant **client** token, as a
merchant integration would. Human tokens would add an `identity.authorize_capability_v1` check to every
decision transaction.

Unit tests of the harness logic (no stack needed):

```bash
python3 -m venv /tmp/si-bench-venv && /tmp/si-bench-venv/bin/pip install -r $B/requirements.txt
/tmp/si-bench-venv/bin/python -m unittest discover -s $B/tests -t $B
```

### Run profiles

`--run-profile` (or `SI_BENCH_RUN_PROFILE`) sets the defaults of `run`'s options; an option given
explicitly always wins, and the profile is recorded as `environment.run_profile`.

| Profile | Defaults |
| :--- | :--- |
| `laptop` (default) | The original defaults above (30 s levels, decision c=1/50/200, compare c=1/50, ingest c=1/4 × 40 batches). The recorded Phase 0 and Phase 3 laptop runs used it. |
| `server` | 60 s levels + 10 s warm-up; decision, compare **and** ingest at c=1/50/200 (ingest also c=4) with 400 batches; request rates 50 and 200/s; ABBA compare 2 rounds × 20 s blocks (3 s warm-up); 60 s request timeout; fixture timeout 30 min; backlog timeout 10 min. |

The values a profile sets are ordinary options, so they are part of the comparable-config fingerprint.

### The full Phase 3 matrix on a server (one command)

The laptop could not give concurrency verdicts (at c=50 the services, database and load generator
shared one machine and saturated). `matrix` runs the whole Phase 3 matrix against an **existing** stack,
repeated (default 3), and writes the aggregates and verdicts:

- **item 1**: the Phase 0 workload (`decision_path` c=1/50/200, `request_level` 50 and 200/s,
  `batch_ingest` c=1/4/50/200 × 400 batches), 100,000 history rows and 2,000 keys, a fresh tenant per run;
- **item 2**: every `variants/phase3_*.json` statistical variant as an ABBA comparison at c=1/50/200, on
  one tenant prepared once (`--setup-only`: 200,000 rows, 5,000 keys, profile, seen set, 1,000
  risk-signal subjects, four background tenants of 25,000 rows), variant order rotated per repetition;
- **item 3**: `batch_ingest` with and without the profile and seen-value definitions, with
  worker-backlog drain measurement, alternating which arm goes first.

```bash
B=backend/stress-tests/statistical_intelligence_bench
# The existing stack. The database name must still carry a disposable marker (e.g. fraud_bench):
# the matrix creates tenants and data and deletes nothing.
export SI_BENCH_DATABASE_URL='postgres://USER:PASSWORD@DB_HOST:5432/fraud_bench?sslmode=require'
export DATA_MODEL_URL=https://data-model.example.internal INGESTION_URL=https://ingestion.example.internal \
       DECISION_ENGINE_URL=https://decision-engine.example.internal
export SI_BENCH_TOKEN_COMMAND="$B/benchauth/fixture.sh token" SI_BENCH_TENANT_SETUP_COMMAND="$B/benchauth/fixture.sh setup"
export SI_BENCH_AUTH_DIR=/path/auth SI_BENCH_BENCHAUTH_BIN=/path/bin/benchauth SI_BENCH_AUTH_ADMIN_BIN=/path/bin/auth-admin
# Optional: SI_BENCH_PSQL_CONTAINER (psql via docker exec), SI_BENCH_OUTPUT_DIR, SI_BENCH_REPETITIONS.
# Describe the stack: build, and the ingestion-worker settings it really runs with.
export SI_BENCH_SERVICE_BUILD="<commit> via <how it was built>"
export SI_BENCH_FEATURE_FLAGS="ENABLE_ROLLUP_AGGREGATES=true,PROFILE_REFRESH_INTERVAL=30s,ROLLUP_APPLY_INTERVAL=5s"

python3 $B/run_bench.py matrix --run-profile server --repetitions 3 --dry-run   # the plan and a time estimate
python3 $B/run_bench.py matrix --run-profile server --repetitions 3
```

The stack must run the ingestion worker with `ENABLE_ROLLUP_AGGREGATES=true` and a short
`PROFILE_REFRESH_INTERVAL` (the laptop runs used `30s`; with the 1 h default profiles do not become
ready and dirty entities do not drain within a run). The matrix refuses to start, before any I/O, when a
connection variable is unset (it never falls back to default URLs), the database name has no disposable
marker, no token source is set, `ENABLE_ROLLUP_AGGREGATES=true` is not declared for items 2/3, or fewer
than 3 repetitions are requested (`--allow-fewer-repetitions` for a smoke test). `--items` and
`--variants` select a subset.

Each step is an ordinary `run` process (its JSON/Markdown under `<output-dir>/<stamp>-phase3-server/item{1,2,3}/`);
connection settings reach it only through the environment, so no URL or password is written into the
recorded commands. A failed step does not stop independent steps; item-2 comparisons are skipped when
the setup step failed. `--resume-dir <that directory>` continues an interrupted matrix and reuses the
steps whose result files exist. At the end the matrix writes `matrix.json` (every step, status and
file), `aggregate.json` and `SUMMARY.md`: medians and ranges per group (`item1`, `item2_<variant>`,
`item3_without`, `item3_with`), the ingest overhead (median rows/s with vs without definitions per
level) and, per variant and concurrency, the **budget verdict** across repetitions. The measured time
of the default server matrix is at least about 3.5 h, plus seeding, fixture waits and drains.

## Recording before/after evidence in later phases

### Rule variant (preferred; Phase 1 tier-1 reads, Phase 3 statistical functions)

Copy `variants/tier1_placeholder.json` and change:

- `slot_rule.candidate_formula` — the new function, e.g. `risk_signal_score(…) > 0`, `has_risk_signal`,
  `profile_stat`, `is_novel`. Keep `baseline_formula` a tier-0 payload comparison so both arms evaluate
  the same number of rules and write the same number of rule executions.
- `seed_calls` — tenant-scoped API calls that create the data the read needs (risk signals, profile
  definitions…). Placeholders: `${tenant_id}`, `${object_type}`, `${i}`, `${home_ip_i}`, `${key_id_i}`.
- `explain_queries` — the SQL the new repository issues (single read-only `SELECT`/`WITH`; literals
  `{tenant_id}`, `{table}`, `{ip}`, `{key_id}`, `{since_24h}`, `{since_10m}` are quoted for you).

Then run `--workloads tier1_compare --variant <file>` at the concurrency levels of interest. The report
gives Δp50/Δp95/Δp99 and a conservative ≥95% interval for Δp99 (distribution-free quantile intervals
per arm). Verdicts: `within_budget` (whole interval ≤ budget), `exceeds_budget` (whole interval above),
`inconclusive` (straddles: run more rounds/longer blocks), `insufficient_samples` (< 506 per arm).
Check `rule_outcomes` to confirm the candidate rule is not always `skipped`.

### Feature flag (behaviour that needs a service restart)

Run the same command twice against the same database size, restarting the services in between, and
record the flag: `--feature-flag ENABLE_ROLLUP_AGGREGATES=false` then `=true`. Compare:

```bash
python3 $B/run_bench.py compare --baseline runs/<a>.json --candidate runs/<b>.json --output runs/flag-compare.json
```

`compare` refuses when the runs' comparable-config fingerprints differ (workloads and their
parameters, data volume, seed, rule set, variants, fixtures) unless `--allow-config-mismatch` is given.
Run-to-run comparisons are noisier than the in-process ABBA comparison; prefer several alternating runs.

### Comparable-config fingerprint

`comparable_config_fingerprint` is a hash of `comparable_config`. Service builds and feature flags are
deliberately not part of it (comparing them is what `compare` and `aggregate` are for).

- **Version 2** (current; `comparable_config_fingerprint_version: 2`): rule formulas are hashed with the
  `${object_type}` placeholder instead of the run's table name, and every option that changes what is
  measured is included: selected workloads, decision/request/ingest/compare parameters, seeding,
  timeout, the variants' baseline and candidate rule sets and evaluation modes, worker-backlog
  measurement and the statistical fixtures. Repeated runs of one configuration on fresh tenants now share
  a fingerprint, and a real change to the workload still changes it.
- **Version 1** (result files without the version field, including everything under `results/`): the
  formulas contained the randomly named table (`api_requests_<random>`), so runs on fresh tenants
  never matched and `aggregate` printed false "mixes fingerprints" warnings (runs that reused one
  `--setup-file` did match). The recorded values are kept unchanged; `aggregate` and `compare` now say
  when a mismatch involves a version-1 file, and the recorded `environment.command` is the way to check
  that such runs really used the same options.

### Ingest (Phase 2)

Run `--workloads batch_ingest` with and without the new ingest-time writes enabled and compare
`rows_per_s` at the same concurrency and starting row count; commit both JSON files with the change.

### What to commit

The JSON and `.md` of each run, the variant file, and the build label (commit SHA and how it was
built). Do not claim a budget pass from a laptop run alone; repeat on representative hardware.

### Repeated runs

Run each case several times (ideally alternating builds or flag states) and summarise with:

```bash
python3 $B/run_bench.py aggregate --group base=r1.json,r4.json,r5.json --group head=r2.json,r3.json,r6.json --output agg.json
```

It reports the median and range per metric and warns when a group mixes comparable-config fingerprints.
Rule-variant comparisons appear as workload `tier1_compare:<variant>` (Δp50, Δp99 and its interval,
both arms' p99, the largest paired-round Δp99, errors, the lowest candidate slot-rule evaluated fraction),
and each group also gets `verdicts`: per comparison level, every run's budget verdict and the combined
verdict, using the Phase 3 rule of `results/phase3/SUMMARY.md` ("Verdict rule"):

- **met**: the harness Δp99 interval is within the budget and every paired ABBA round (mean candidate
  block p99 minus mean baseline block p99) is within the budget;
- **not_met**: the whole harness interval is above the budget;
- **not_determinable**: anything else. Combined over repetitions, `met`/`not_met` need every run to agree.

New `tier1_compare` levels also record `paired_round_delta_p99_ms` and `budget_verdict` directly.

## Statistical rule functions (Phase 3)

All options are off by default, so Phase 0 runs measure exactly what they did before (their fingerprints changed only with the move to fingerprint version 2, see above).

| Option | Creates (through the public APIs) |
| :--- | :--- |
| `--extended-fields` | a numeric `response_bytes` field on the table and in the traffic (per-key typical size, log-normal spread, 0.5% 20× outliers) |
| `--profile` | ingestion profile `si_bench_key_bytes` (entity `key_id`, value `response_bytes`, `--profile-min-samples`, default 30). The run waits until it is `ready`, has rows, and the tenant has no unapplied rollup deltas or dirty entities, then 11 s for the engine's definition cache. Needs `ENABLE_ROLLUP_AGGREGATES=true` on the ingestion worker; set `PROFILE_REFRESH_INTERVAL` short (the Phase 3 runs used `30s`) or the first rows take up to an hour |
| `--seen-set` | seen-value set `si_bench_key_ips` (entity `key_id`, value `client_ip`), created before history is seeded so the history's sightings are recorded |
| `--risk-signal-subjects N` | a seeder scenario whose structured workflow rule (`always`, two `set_risk_signal` actions) writes an `ip` signal (`si_bench_declined`, weight 40) and an `api_key` signal (`si_bench_reported`, weight 10) for N keys spread evenly over popularity ranks; the run refuses if fewer rows appear |
| `--background-tenants N` | N more tenants with the same table, definitions, `--background-history-rows` history and signals, so the shared statistical tables hold other tenants' rows |
| `--measure-worker-backlog` | after each `batch_ingest` level, polls the tenant's unapplied `rollup_deltas` and `profile_dirty_entities` until both are zero (`--backlog-timeout`) and records the drain time |

Variants (`variants/phase3_*.json`, pass several `--variant` flags; results go to `workloads.variant_compare`):

- `slot_rules` (a list) replaces `slot_rule` when one scenario needs several statistical rules; the baseline
  gets the same number of tier-0 rules. A single slot keeps the Phase 0 stable id `bench_slot`.
- `requires` lists the fixtures; the parser refuses a variant whose formulas call `risk_signal_score`,
  `z_score`, `is_novel`, … without the matching fixture, and `run` refuses when the fixture is not enabled.
- `evaluation_mode`: `inline` (default; the record is never ingested, so `is_novel` uses the decision time,
  evidence `trigger_time_source=decision_time`), `ingest_then_inline` (ingest first, untimed, then decide
  inline with the same `object_id`; `is_novel` finds the record's seen-value marker, `record_marker`) or
  `stored` (ingest first, then evaluate by object id with no `fields`). Only the evaluate call is timed.
  Each comparison level counts the `trigger_time_source` and `null_reason` evidence details per arm, so a
  report shows which path was measured.
- `${object_type}` in a formula is replaced with the benchmark table (for `Aggregator` nodes).

Each comparison level reports `slot_rule_evaluation`: per slot rule, the decisions in which it evaluated
(`hit` or `no_hit`) and in which it was `skipped` because its formula was null (`evaluated_fraction`,
`skipped_fraction`). A delta for a rule that was mostly skipped is not the cost of the function; the run
warns below 50%.

The scenario iterations the harness publishes are new drafts, so they use **evaluation semantics v3**
(decision-engine README "Rule evaluation semantics"): a comparison on a statistic that answered null
(missing history) is null, and the rule is recorded `skipped` with its `skip_reason` and the evaluated part
of the tree, where the null nodes carry `details.null_reason`. `skipped_null_reasons` breaks each slot
rule's skipped count down by where the null came from: `<function>:<null_reason>` of every node whose own
reason is not `null_operand` (for example `z_score:insufficient_history`; several joined with `+`), else the
`(<function> <reason>)` suffix of `skip_reason`, else `unattributed`. The raw counts are the
`skipped[<rule>]=<cause>` keys of the level's `evidence`. The run records every published iteration's
`evaluation_semantics` (`setup.evaluation_semantics`) and warns when one is not `v3`, because under v1/v2
the same comparison answers `false` and skipped counts would understate the nulls.

Result files written before this change (everything under `results/phase3/`) came from v1/v2-era
accounting: a null statistic made its comparison `false` (`no_hit`), so those files carry
`function_results` / `value_fraction` (from each call's `return_value`) and `result[<rule>|<function>]=value|null`
evidence keys instead. They stay readable: the report renderer and `rule_evaluation_summary` still
understand them, but new runs no longer produce them.

## Recorded Phase 0 baseline (indicative only)

Files: [`results/phase0/`](results/phase0/). Built from commit `eca53cf` via `git archive` (clean tree, not the
working tree), run 2026-12-03 on a shared 10-CPU arm64 laptop that was also running two other test databases
(load average 3–8), PostgreSQL 16 in Docker (`max_connections=300`, `shared_buffers=256MB`), 100,000 seeded
history rows, 2,000 keys. **These are not production capacity figures.**

| Measure | Result |
| :--- | :--- |
| Decision path c=1 | 163 dec/s; p50/p95/p99 5.7 / 7.8 / 14.0 ms; 0 errors |
| Decision path c=50 | 280 dec/s; p50/p95/p99 104 / 575 / 937 ms; 3 × HTTP 429 `aggregate_pushdown_overloaded` |
| Decision path c=200 | 189 dec/s; p50/p95/p99 661 / 2,996 / 4,682 ms; 37 × HTTP 429 |
| Batch ingest (500-row batches) | c=1 2,281 rows/s; c=4 3,332 rows/s; c=50 576 rows/s with 216 of 400 batches timing out at 30 s; c=200 414 rows/s with 350 timeouts (cancelled batches were not committed: table count matched acknowledged rows) |
| Request level 50/s | sustained; decision p99 11.1 ms, end-to-end (ingest + decide) p99 14.5 ms |
| Request level 200/s | not sustained: 187 dec/s, 395 drops, decision p99 1,437 ms |
| Tier-1 placeholder (`has_ip_flag`) | c=1 Δp99 −12.6 ms (laptop noise dominates); c=50 `inconclusive` |

Decision throughput peaks below 50 concurrent requests on this machine, and latency beyond that is queueing. The 429s come
from the ingestion service's aggregate-pushdown limit (`AGGREGATE_QUERY_CONCURRENCY_LIMIT=16`). A Δp99 measured
at saturation (c ≥ 50 here) mostly measures queueing; for budget decisions, compare at a concurrency below
saturation on representative hardware.

## Limitations

- Numbers from a shared laptop are indicative only; the client (Python, one event loop) shares CPUs with
  the services and the database. Client CPU % is recorded so saturation of the load generator is visible.
- `decision_path` evaluates payload-only rows (not ingested), so aggregates read seeded history plus
  rows ingested by earlier workloads; `request_level` ingests each request first.
- Only scenario evaluation (`/scenarios/{id}/evaluate`) is driven; `/decisions/all` fan-out and the
  `record-ingested` callback are not.
- The `has_ip_flag` candidate is a stand-in for the Phase 1 reads; it proves the comparison mechanism,
  not the cost of `risk_signal_score`.
- The harness cannot read the services' configuration: the ingestion-worker settings of a run (rollups,
  refresh and apply intervals) are what the operator declares with `--feature-flag` /
  `SI_BENCH_FEATURE_FLAGS`.
- The `server` profile and `matrix` command are unit tested (planning, preflight, step execution and
  resume with a fake runner, aggregation); they have not yet been run end to end against a server stack.
