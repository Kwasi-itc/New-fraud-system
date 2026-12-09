# Phase 3 statistical intelligence benchmark: summary

These are indicative laptop measurements, not capacity figures. The latency budget used throughout is
the harness default: added decision p99 ≤ 5 ms. Its `budget_status` is `default_not_agreed`, meaning no
product budget has been agreed.

## Commits and builds

| Label | Commit | Used for |
| :--- | :--- | :--- |
| `base` | `eca53cfdd99b961ad196923c710623c450d837da` | Item 1 baseline, before statistical intelligence |
| `head` | `ff19c3e8d9ab036a57abf594c52a7662a63b930c` | Item 1 "after" (`item1_head_*`, `item1_batch_head_*`) |
| `h645` | `645eac4d6f66a56b9dd8268dac70f9a6c210ee2f` | Item 1 confirmation, items 2 and 3, smoke |

- **Builds.** Each build was made by running `git archive <commit>` into a scratch directory and then
  `go build` there. Nothing was built from the working tree.
- **Services.** These ran as local processes:
  - data-model;
  - ingestion;
  - the decision-engine server and worker.
- **Auth.** Real platform auth was used, with typed tokens minted by `benchauth`. The hot path ran as an
  API `client` principal.
- **Database.** Each build had a disposable `postgres:16` container with these settings:
  - name `si-bench-pg-*`, bound to `127.0.0.1:5546x`;
  - `--rm` and no named volume;
  - `max_connections=300` and `shared_buffers=256MB`.
- **Settings for items 2 and 3 and the smoke run.** These used `ENABLE_ROLLUP_AGGREGATES=true` and
  `PROFILE_REFRESH_INTERVAL=30s`.
  - The default refresh interval is 1 h.
  - The 30 s interval lets profiles reach `ready` within a run. It also adds refresh work that the
    1 h default would not.
- **Settings for item 1 and its confirmation.** These used the Phase 0 settings, with no feature flags.

## Machine

- **Hardware.** Apple M4 with 10 cores and 16 GB RAM, running macOS 26.6.2 (arm64).
- **Docker.** Docker Desktop 29.10.1, with a VM of 10 CPUs and 7.75 GB.
- **Software.** PostgreSQL 16.16, Python 3.14.3, Go 1.26.
- **Shared resources.** The load generator, the services and Postgres all ran on the same laptop. The
  load average was about 2 when idle and 4–10 during runs.
- **Other containers.** Two disposable Postgres containers belonging to another agent ran in the same
  Docker VM during items 2 and 3. This benchmark did not start them and did not touch them.
  - `si-verify-pg` used about 100% of one CPU during item 2.
  - `si-p4-pg` was also present.
  - This added noise that could not be controlled.

## Method

### Item 1: Phase 0 workload, before and after

Six runs alternated between builds (base, head, head, base, base, head, numbered r1–r6). Each used a
fresh tenant with 100 000 history rows and 2 000 keys. Each run contained these workloads:

- `decision_path`: closed loop at c=1, 50 and 200, for 30 s per level after a 5 s warm-up.
- `request_level`: open loop at 50/s and 200/s, for 30 s.
- `batch_ingest`: 40 batches of 500 rows, at c=1 and c=4.

A separate single run per build sent 400 batches of 500 rows at c=1, 4, 50 and 200 (`item1_batch_*`).

The tables report the median and the [min–max] range over n=3. The Phase 0 `tier1_compare` placeholder
was dropped.

### Item 1 confirmation at 645eac4

- One run of the same Phase 0 decision workload (`item1_h645_confirm`).
- Three Phase 0 batch runs of 400 × 500 rows:
  - `item1_batch_h645_confirm_r1` and `_r2` at c=50 and 200;
  - `_r3` at c=1 and 4.

### Item 2: added decision latency per statistical function

Each variant ran as a `tier1_compare` at c=1 and c=50:

- Blocks were ABBA-interleaved, 2 rounds of 15 s blocks, giving 60 s per arm per level.
- Both scenarios are scenario A plus N "slot" rules:
  - in the baseline, each slot is a tier-0 payload comparison that never matches;
  - in the candidate, each slot is a statistical rule.
- Both arms therefore evaluate and write the same number of rules.

One tenant was prepared once (`phase3_stat_setup`). Every variant and level reused it through
`--setup-file`. The tenant had:

- 200 000 history rows and 5 000 keys;
- an entity profile `si_bench_key_bytes` (response_bytes by key_id), in `ready` state;
- a seen-value set `si_bench_key_ips` (client_ip by key_id), in `active` state;
- 2 000 active risk signals for 1 000 subjects, written by a `set_risk_signal` workflow scenario.

Four background tenants gave the shared statistical tables realistic multi-tenant contents. Each had:

- 25 000 rows;
- its own profile and its own seen set;
- 2 000 risk signals.

Each step gets a fresh run id, so live object ids are unique.

There are two evaluation modes:

- `inline`: the fields are sent and the record is never ingested.
- `ingest_then_inline`: the record is ingested first, untimed. Then the same `object_id` is decided
  inline. Only the evaluate call is timed.

### Item 3: ingest overhead of profile and seen-value definitions

Each level ran `batch_ingest` with 400 batches of 500 rows, against a fresh tenant of 100 000 rows. Both
configurations ran with `ENABLE_ROLLUP_AGGREGATES=true`:

- "with": the profile and the seen-value set were created on the table first, and the run waited for
  `ready` and `active` before ingesting.
- "without": no definitions were created.

| Levels | Runs per configuration | Run labels |
| :--- | ---: | :--- |
| c=1 and c=4 | 3 | rr1–rr3 |
| c=50 and c=200 | 2 | rr4–rr5 |

**Worker lag.** After each level, the harness polled the worker backlog until it reached zero. The
backlog is the pending rollup deltas plus the dirty profile entities, read from `core_ingestion`
(read-only).

### Verdict rule (item 4)

The harness verdict uses a conservative Δp99 interval built from the pooled samples. On this machine,
separate 15 s blocks of the same arm differed by up to about 10 ms p99 at c=1. Each comparison therefore
also reports a paired Δp99 per round, computed from the block p99s.

- **met**: the harness interval is ≤ 5 ms, and every paired round is ≤ 5 ms.
- **not met**: the whole interval is above 5 ms.
- **not determinable**: anything else.

At c=50 both arms are saturated:

- p99 is about 1–2 s.
- There is 429 load shedding from aggregate pushdown, as in Phase 0.
- Block noise is hundreds of ms, so a 5 ms budget cannot be resolved there. Large, consistent deltas at
  c=50 are still reported as findings.

## Results: item 1 (Phase 0 workload, ff19c3e vs eca53cf)

The full table is in `item1_aggregate.md`. Headline figures, median [range], n=3:

| Workload | Level | Metric | eca53cf | ff19c3e |
| :--- | ---: | :--- | ---: | ---: |
| decision_path | 1 | p50 ms | 7.32 [5.62–7.45] | 7.01 [6.36–7.75] |
| decision_path | 1 | p95 ms | 8.43 [7.08–9.33] | 8.69 [7.93–11.08] |
| decision_path | 1 | p99 ms | 10.38 [9.33–12.15] | 11.56 [11.00–13.80] |
| decision_path | 1 | dec/s | 132.6 [128.6–170.9] | 137.6 [119.8–150.0] |
| decision_path | 50 | p99 ms | 1372 [1002–1432] | 1313 [1257–1427] |
| decision_path | 50 | dec/s | 181 [169–241] | 192 [179–195] |
| decision_path | 200 | p99 ms | 4855 [4619–5805] | 5012 [4231–6713] |
| request_level | 50/s | decision p99 ms | 11.29 [10.94–12.29] | 11.22 [10.90–13.31] |
| request_level | 50/s | end-to-end p99 ms | 15.93 [15.24–17.52] | 15.39 [15.06–19.67] |
| request_level | 200/s | decision p99 ms | 25.2 [23.5–2060.5] | 32.6 [19.6–34.2] |
| batch_ingest (40 batches) | 1 | rows/s | 2520 [2516–2562] | 2592 [2562–2600] |
| batch_ingest (40 batches) | 4 | rows/s | 4963 [4831–6493] | 5107 [4876–5219] |

- **Outlier.** One eca53cf run dropped 444 requests at 200/s. That run is where the 2 060 ms p99 in the
  base range comes from.
- **Errors.** At c=50 and c=200, both builds shed load with HTTP 429 `aggregate_pushdown_overloaded`.
- **400-batch runs (one per build).**

  | c | eca53cf rows/s | eca53cf timeouts | ff19c3e rows/s | ff19c3e errors |
  | ---: | ---: | ---: | ---: | ---: |
  | 50 | 1 079 | 117 | 5 015 | 0 |
  | 200 | 82 | 390 | 5 412 | 0 |

  eca53cf degraded at high sender counts; ff19c3e did not.

**Item 1 verdict: met. No regression was detectable.**

- The c=1 decision p99 rose by 1.2 ms, median to median, and the two ranges overlap.
- Within a single build, the c=1 p99 varied by 2–3 ms.
- No other metric moved outside the run-to-run ranges.

### Confirmation at 645eac4

This was one run, compared with the ff19c3e ranges. The aggregate is in `item1_confirm_645eac4.md`.

| Workload | Level | 645eac4 | Compared with the earlier ranges |
| :--- | :--- | :--- | :--- |
| decision_path | c=1 | p50 5.50 ms, p99 7.98 ms, 176 dec/s | Faster than both builds' ranges. The p50 matches the Phase 0 baseline (5.66 ms) |
| decision_path | c=50 | p99 980 ms, 259 dec/s | Better than the earlier ranges |
| decision_path | c=200 | p99 5 682 ms | Within the range |
| request_level | 50/s | decision p99 10.89 ms, end-to-end p99 15.41 ms | Within the range |
| request_level | 200/s | decision p99 20.46 ms | Within the range |

Batch ingest at 645eac4, all with 0 errors:

| c | rows/s, 40 batches | rows/s, 400 batches |
| ---: | ---: | ---: |
| 1 | 2 551 | 2 019 |
| 4 | 6 148 | 4 182 |
| 50 | — | 8 528 and 6 194 |
| 200 | — | 7 576 and 5 420 |

- **429s.** There were 64 at c=50 and 73 at c=200, compared with 3–43 and 6–14 in the ff19c3e runs. They
  come from the same load-shedding path; this run pushed more throughput.
- **Conclusion.** There is no regression at 645eac4.
- **Caveat.** The faster c=1 figures come from one run on a freshly prepared database. They are not
  evidence of an improvement.

### High-concurrency batch ingest at 645eac4: no collapse

- **Phase 0 settings.** Two runs of 400 × 500 rows had 0 errors at both levels:
  - c=50: 8 528 and 6 194 rows/s;
  - c=200: 7 576 and 5 420 rows/s.
- **With `ENABLE_ROLLUP_AGGREGATES=true`.** Item 3 ran two fresh-database runs per configuration at
  c=50 and c=200. All of them had 0 errors (see item 3).
- **Discarded runs.** An earlier pair of item 3 c=50/200 runs did show c=200 timeouts. Those runs were
  discarded because the host disk was full (see "What was lost").

## Results: item 2 (added decision latency per statistical function, 645eac4)

**Statistical rows in the database** at the start of the first measured step
(`statistical_rows_at_start`):

| Object | Rows |
| :--- | ---: |
| Tenants | 5 |
| Profile definitions | 5 |
| Entity profiles | 16 640 |
| Seen-value definitions | 5 |
| Entity seen values | 27 419, over 16 640 entities |
| Risk signals | 10 000 |
| Rollup buckets | 357 576 |
| Rollup histograms | 188 348 |

**Measured tenant:**

- Table and database: 200 000 rows in the tenant table, with a database size of 1 378 MB.
- Profile: `ready`, with 4 917 entity rows. Of these, 587 had at least 30 samples.
- Seen set: `active`, with 10 312 sightings over 4 917 keys.

In the table below, latencies are in ms and given as baseline / candidate. Δ is candidate minus
baseline, and n is the number of successful decisions per arm.

| Variant | Mode | c | n base/cand | p50 base/cand | p95 base/cand | p99 base/cand | Δp50 | Δp99 | Δp99 interval | Paired block Δp99 per round | Block p99 range | Errors | Harness verdict |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- | :--- | :--- | ---: | :--- |
| phase3_risk_signals | inline | 1 | 6987/7468 | 8.75 / 7.18 | 12.00 / 10.96 | 16.54 / 13.08 | -1.57 | -3.46 | [-5.23, -1.96] | -2.9, -2.3 | 8.9–19.7 | 0 | within_budget |
| phase3_profile_zscore_percentile | inline | 1 | 6826/6540 | 7.97 / 8.60 | 12.04 / 12.61 | 18.19 / 15.13 | +0.63 | -3.06 | [-5.59, -1.11] | -4.7, -0.4 | 10.5–30.1 | 0 | within_budget |
| phase3_is_novel | inline | 1 | 8439/8117 | 6.96 / 7.09 | 8.27 / 9.24 | 10.38 / 12.83 | +0.13 | +2.45 | [+1.11, +3.76] | -0.3, +4.8 | 9.5–20.7 | 0 | within_budget |
| phase3_is_novel_ingested_first | ingest_then_inline | 1 | 5928/5694 | 6.88 / 7.02 | 8.94 / 10.30 | 10.69 / 12.70 | +0.14 | +2.01 | [+1.14, +2.94] | +1.1, +1.7 | 8.6–16.1 | 0 | within_budget |
| phase3_ratio_to_baseline | inline | 1 | 8419/7250 | 6.66 / 7.81 | 9.56 / 11.76 | 10.91 / 14.08 | +1.15 | +3.16 | [+2.50, +3.97] | +2.0, +3.3 | 8.7–14.9 | 0 | within_budget |
| phase3_ratio_to_baseline_isolated | inline | 1 | 6841/6726 | 8.44 / 8.54 | 11.05 / 11.61 | 13.44 / 13.25 | +0.11 | -0.19 | [-1.09, +0.99] | -0.8, -0.7 | 11.3–14.9 | 0 | within_budget |
| phase3_combined | inline | 1 | 7030/5588 | 8.25 / 10.29 | 10.82 / 13.91 | 12.53 / 16.41 | +2.04 | +3.89 | [+2.90, +5.09] | +4.1, +5.1 | 10.8–19.7 | 0 | inconclusive |
| phase3_risk_signals | inline | 50 | 11220/11630 | 159.53 / 153.36 | 838.77 / 805.07 | 1294.55 / 1296.59 | -6.17 | +2.04 | [-137.80, +138.04] | -171.2, +195.5 | 1107.7–1532.2 | 73 | inconclusive |
| phase3_profile_zscore_percentile | inline | 50 | 10350/11953 | 177.79 / 148.09 | 889.47 / 800.02 | 1416.20 / 1248.91 | -29.70 | -167.30 | [-290.08, -21.20] | -243.9, -84.5 | 1086.0–1510.6 | 103 | within_budget |
| phase3_is_novel | inline | 50 | 13357/12356 | 131.74 / 145.84 | 709.72 / 747.58 | 1143.92 / 1182.78 | +14.09 | +38.86 | [-85.64, +137.02] | +67.7, -9.3 | 1058.8–1258.1 | 67 | inconclusive |
| phase3_is_novel_ingested_first | ingest_then_inline | 50 | 8463/7735 | 144.53 / 160.00 | 511.52 / 550.56 | 840.34 / 873.27 | +15.47 | +32.94 | [-54.40, +158.15] | +20.9, +87.9 | 760.7–1040.4 | 175 | inconclusive |
| phase3_ratio_to_baseline | inline | 50 | 13046/10778 | 139.74 / 170.50 | 713.23 / 847.98 | 1140.60 / 1320.15 | +30.77 | +179.55 | [+81.84, +323.34] | +292.7, +111.2 | 999.4–1536.1 | 156 | exceeds_budget |
| phase3_ratio_to_baseline_isolated | inline | 50 | 8780/8785 | 210.87 / 207.73 | 1004.48 / 1041.32 | 1653.99 / 1618.59 | -3.14 | -35.40 | [-237.66, +147.08] | -10.7, -160.3 | 1507.6–1963.3 | 292 | inconclusive |
| phase3_combined | inline | 50 | 10471/7343 | 169.26 / 251.48 | 901.59 / 1200.13 | 1353.73 / 1919.69 | +82.22 | +565.96 | [+414.74, +717.54] | +435.3, +662.7 | 1278.2–2151.1 | 262 | exceeds_budget |

All errors are HTTP 429 `aggregate_pushdown_overloaded` from scenario A's A3 and A8 aggregate rules,
and they occur in both arms. None came from the statistical functions.

### How often each statistical rule actually evaluated

The table reports two different measures:

- **Rule evaluated:** the rule outcome. This is `hit` or `no_hit`, as opposed to `skipped` because the
  formula result was null.
- **Function answered a value:** whether the statistical call has a `return_value` in the evaluation
  tree.

The two can differ because the engine evaluates a comparison with a null operand to `false`. For
example, `z_score(...) >= 3` with too little history records `no_hit`, not `skipped` (see finding 3).

The evidence column counts the `details` values across all slot rules of the candidate arm.

| Variant | c | Slot rule | Decisions | Rule evaluated (hit/no_hit) | Skipped (null) | Hit | Evaluated fraction | Function answered a value | Candidate evidence (all slots, details counts) |
| :--- | ---: | :--- | ---: | ---: | ---: | ---: | ---: | :--- | :--- |
| phase3_risk_signals | 1 | Risk signal score on IP | 7468 | 7468 | 0 | 1145 | 1.0 | risk_signal_score 7468/7468 = 1.0 | none |
| phase3_risk_signals | 1 | Key has reported signal | 7468 | 7468 | 0 | 2268 | 1.0 | has_risk_signal 7468/7468 = 1.0 | none |
| phase3_profile_zscore_percentile | 1 | Response size z-score | 6540 | 6540 | 0 | 56 | 1.0 | z_score 5428/6540 = 0.83 | null_reason=insufficient_history 2212, null_reason=no_profile_row 12 |
| phase3_profile_zscore_percentile | 1 | Response size percentile | 6540 | 6540 | 0 | 92 | 1.0 | percentile_rank 5428/6540 = 0.83 | null_reason=insufficient_history 2212, null_reason=no_profile_row 12 |
| phase3_is_novel | 1 | Novel IP for key | 8117 | 8001 | 116 | 0 | 0.9857 | is_novel 8001/8001 = 0.9857 | trigger_time_source=decision_time 8001 |
| phase3_is_novel_ingested_first | 1 | Novel IP for key | 5694 | 5624 | 70 | 0 | 0.9877 | is_novel 5624/5624 = 0.9877 | trigger_time_source=record_marker 5624 |
| phase3_ratio_to_baseline | 1 | Hourly volume vs baseline | 7250 | 7250 | 0 | 5908 | 1.0 | ratio_to_baseline 6095/7250 = 0.8407 | null_reason=insufficient_history 1154, null_reason=no_profile_row 1 |
| phase3_ratio_to_baseline_isolated | 1 | Hourly volume vs baseline | 6726 | 6726 | 0 | 5468 | 1.0 | ratio_to_baseline 5605/6726 = 0.8333 | null_reason=insufficient_history 1121 |
| phase3_combined | 1 | Risk signal score on IP | 5588 | 5588 | 0 | 868 | 1.0 | risk_signal_score 5588/5588 = 1.0 | null_reason=insufficient_history 2823, trigger_time_source=decision_time 5588 |
| phase3_combined | 1 | Key has reported signal | 5588 | 5588 | 0 | 1734 | 1.0 | has_risk_signal 5588/5588 = 1.0 | null_reason=insufficient_history 2823, trigger_time_source=decision_time 5588 |
| phase3_combined | 1 | Response size z-score | 5588 | 5588 | 0 | 42 | 1.0 | z_score 4647/5588 = 0.8316 | null_reason=insufficient_history 2823, trigger_time_source=decision_time 5588 |
| phase3_combined | 1 | Response size percentile | 5588 | 5588 | 0 | 66 | 1.0 | percentile_rank 4647/5588 = 0.8316 | null_reason=insufficient_history 2823, trigger_time_source=decision_time 5588 |
| phase3_combined | 1 | Hourly volume vs baseline | 5588 | 5588 | 0 | 4530 | 1.0 | ratio_to_baseline 4647/5588 = 0.8316 | null_reason=insufficient_history 2823, trigger_time_source=decision_time 5588 |
| phase3_combined | 1 | Novel IP for key | 5588 | 5588 | 0 | 0 | 1.0 | is_novel 5588/5588 = 1.0 | null_reason=insufficient_history 2823, trigger_time_source=decision_time 5588 |
| phase3_risk_signals | 50 | Risk signal score on IP | 11630 | 11630 | 0 | 1731 | 1.0 | risk_signal_score 11630/11630 = 1.0 | none |
| phase3_risk_signals | 50 | Key has reported signal | 11630 | 11630 | 0 | 3496 | 1.0 | has_risk_signal 11630/11630 = 1.0 | none |
| phase3_profile_zscore_percentile | 50 | Response size z-score | 11953 | 11953 | 0 | 80 | 1.0 | z_score 10042/11953 = 0.8401 | null_reason=insufficient_history 3806, null_reason=no_profile_row 16 |
| phase3_profile_zscore_percentile | 50 | Response size percentile | 11953 | 11953 | 0 | 140 | 1.0 | percentile_rank 10042/11953 = 0.8401 | null_reason=insufficient_history 3806, null_reason=no_profile_row 16 |
| phase3_is_novel | 50 | Novel IP for key | 12356 | 12291 | 65 | 0 | 0.9947 | is_novel 12291/12291 = 0.9947 | trigger_time_source=decision_time 12291 |
| phase3_is_novel_ingested_first | 50 | Novel IP for key | 7735 | 7698 | 37 | 0 | 0.9952 | is_novel 7698/7698 = 0.9952 | trigger_time_source=record_marker 7698 |
| phase3_ratio_to_baseline | 50 | Hourly volume vs baseline | 10778 | 10778 | 0 | 9058 | 1.0 | ratio_to_baseline 9115/10778 = 0.8457 | null_reason=insufficient_history 1658, null_reason=no_profile_row 5 |
| phase3_ratio_to_baseline_isolated | 50 | Hourly volume vs baseline | 8785 | 8785 | 0 | 7479 | 1.0 | ratio_to_baseline 7496/8785 = 0.8533 | null_reason=insufficient_history 1289 |
| phase3_combined | 50 | Risk signal score on IP | 7343 | 7343 | 0 | 1132 | 1.0 | risk_signal_score 7343/7343 = 1.0 | null_reason=insufficient_history 3225, trigger_time_source=decision_time 7343 |
| phase3_combined | 50 | Key has reported signal | 7343 | 7343 | 0 | 2233 | 1.0 | has_risk_signal 7343/7343 = 1.0 | null_reason=insufficient_history 3225, trigger_time_source=decision_time 7343 |
| phase3_combined | 50 | Response size z-score | 7343 | 7343 | 0 | 49 | 1.0 | z_score 6268/7343 = 0.8536 | null_reason=insufficient_history 3225, trigger_time_source=decision_time 7343 |
| phase3_combined | 50 | Response size percentile | 7343 | 7343 | 0 | 77 | 1.0 | percentile_rank 6268/7343 = 0.8536 | null_reason=insufficient_history 3225, trigger_time_source=decision_time 7343 |
| phase3_combined | 50 | Hourly volume vs baseline | 7343 | 7343 | 0 | 6253 | 1.0 | ratio_to_baseline 6268/7343 = 0.8536 | null_reason=insufficient_history 3225, trigger_time_source=decision_time 7343 |
| phase3_combined | 50 | Novel IP for key | 7343 | 7343 | 0 | 0 | 1.0 | is_novel 7343/7343 = 1.0 | null_reason=insufficient_history 3225, trigger_time_source=decision_time 7343 |

### `is_novel`: where the trigger time came from

The trigger time (Te) source is taken from the `trigger_time_source` evidence.

| Sequencing | Mode | c=1 | c=50 |
| :--- | :--- | :--- | :--- |
| Never ingested (decision-time path) | `inline` | `decision_time` 8 001 (100% of answered calls); 116 decisions answered null and were skipped | `decision_time` 12 291; 65 skipped |
| Ingested first with the same object_id (marker path) | `ingest_then_inline` | `record_marker` 5 624 (100%); 70 skipped | `record_marker` 7 698; 37 skipped |
| Combined set, never ingested | `inline` | `decision_time` 5 588; 0 skipped | `decision_time` 7 343; 0 skipped |

- **Sources not seen.** No `stored_record` or `ingestion_event` sources appeared. Those are the stored
  evaluation paths, and stored mode was not measured.
- **Smoke run.** On a small tenant, the smoke run showed the same split: `decision_time` 1 035 and
  `record_marker` 738.
- **`is_novel` never answered `true` (hit = 0).**
  - The seen set's coverage started when the definition was created, minutes before the run.
  - For a value the set has not seen, `SeenBefore` returns null until coverage spans the 30-day
    lookback. Those are the skipped decisions, and they make up 1–1.4% of the total.
  - A definite "novel" answer therefore cannot happen on a fresh set.
  - What was measured is the `seen` (false) path. It is one keyed read, plus the marker read on the
    ingested-first path.
- **Unexplained difference in the combined variant.**
  - In the combined variant, `is_novel` answered `false` for every decision, with 0 skipped.
  - The standalone variant had about 1% null answers on the same traffic model.
  - The cause was not found. Skipped executions store no evaluation tree, so their inputs cannot be read
    back (see finding 4).

### Item 2 verdicts (budget: ≤ 5 ms added p99)

| Function(s) | c=1 | c=50 |
| :--- | :--- | :--- |
| (a) `risk_signal_score` + `has_risk_signal` (2 rules) | **met** | not determinable |
| (b) `z_score` + `percentile_rank` (2 rules, one profile row) | **met** | not determinable |
| (c) `is_novel`, never ingested (decision-time path) | **met** | not determinable |
| (c) `is_novel`, ingested first (record-marker path) | **met** | not determinable |
| (d) `ratio_to_baseline` including its hourly `Aggregator` | **met** | **not met** |
| (d) `ratio_to_baseline` alone (the baseline already has the same Aggregator) | **met** | not determinable |
| (e) combined, 6 rules | **not determinable** | **not met** |

Evidence behind each verdict, with Δp99 in ms and the harness interval in brackets:

- **(a) Risk signals.**
  - c=1: Δp99 −3.5 [−5.2, −2.0]; paired rounds −2.9 and −2.3. A negative delta is noise, so no added
    cost is visible.
  - c=50: the interval is ±138 ms.
- **(b) z_score and percentile_rank.**
  - c=1: Δp99 −3.1 [−5.6, −1.1]; paired rounds −4.7 and −0.4. 83% of calls answered a value.
  - c=50: the candidate was 167 ms faster, which is noise.
- **(c) is_novel.**
  - Never ingested, c=1: Δp99 +2.5 [+1.1, +3.8]; paired rounds −0.3 and +4.8.
  - Ingested first, c=1: Δp99 +2.0 [+1.1, +2.9]; paired rounds +1.1 and +1.7.
- **(d) ratio_to_baseline including its Aggregator.**
  - c=1: Δp99 +3.2 [+2.5, +4.0]; paired rounds +2.0 and +3.3; Δp50 +1.2.
  - c=50: Δp99 +180 [+82, +323] ms; paired rounds +293 and +111.
- **(d) ratio_to_baseline alone.**
  - c=1: Δp99 −0.2 [−1.1, +1.0].
- **(e) Combined.**
  - c=1: Δp99 +3.9 [+2.9, +5.1]; paired rounds +4.1 and +5.1; Δp50 +2.0.
  - c=50: Δp99 +566 [+415, +718] ms; paired rounds +435 and +663; Δp50 +82 ms. Throughput fell by 30%
    (7 343 against 10 471 decisions).

What these numbers mean:

- **Individual functions at c=1.** The deltas are all within ±3.5 ms, which is smaller than the
  block-to-block noise on this machine. "Met" therefore means that no added p99 shows above the noise.
  It does not mean a measured value under 5 ms.
- **Pooled interval versus paired rounds.** The pooled-sample interval understates the noise, and the
  paired block rounds show this. For example, (a) and (b) have negative intervals: the two arms
  differed by more than any function cost.
- **Combined set at c=1.** It sits at the edge of the budget, with +3.9 ms p99 and +2.0 ms p50.
- **Combined set at saturation.** It costs 82 ms p50, 566 ms p99 and 30% of throughput.
- **`ratio_to_baseline` under load.**
  - With its own aggregate, it is also consistently slower under load.
  - The isolated variant shows that the ratio function itself is cheap.
  - The cost is the extra per-key 1 h `COUNT` aggregate pushdown. It competes with A3 and A8 for the
    same pushdown capacity, which is why the 429s rise.

## Results: item 3 (ingest overhead of profile and seen-value definitions, 645eac4)

Per run:

| Run | Definitions | c | Rows/s | Batch p50 | Batch p99 | Errors | Initial backlog (deltas, dirty) | Drained | Drain s |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: | :--- | :--- | ---: |
| phase3_ingest_without_definitions_c1_4_rr1 | without | 1 | 1778 | 259 | 604 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_without_definitions_c1_4_rr1 | without | 4 | 3141 | 591 | 1292 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_with_definitions_c1_4_rr1 | with | 1 | 1435 | 327 | 571 | 0 | 173500, 1744 | True | 26.2 |
| phase3_ingest_with_definitions_c1_4_rr1 | with | 4 | 2827 | 651 | 1358 | 0 | 22500, 1931 | True | 18.0 |
| phase3_ingest_without_definitions_c1_4_rr2 | without | 1 | 1996 | 246 | 403 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_without_definitions_c1_4_rr2 | without | 4 | 3861 | 506 | 753 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_with_definitions_c1_4_rr2 | with | 1 | 1741 | 275 | 445 | 0 | 16500, 1649 | True | 36.4 |
| phase3_ingest_with_definitions_c1_4_rr2 | with | 4 | 3675 | 523 | 869 | 0 | 35500, 1999 | True | 34.3 |
| phase3_ingest_without_definitions_c1_4_rr3 | without | 1 | 2304 | 208 | 372 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_without_definitions_c1_4_rr3 | without | 4 | 2874 | 646 | 1528 | 0 | 0, 0 | True | 0.2 |
| phase3_ingest_with_definitions_c1_4_rr3 | with | 1 | 1646 | 290 | 489 | 0 | 3500, 1692 | True | 27.5 |
| phase3_ingest_with_definitions_c1_4_rr3 | with | 4 | 3845 | 495 | 790 | 0 | 27000, 1997 | True | 7.8 |
| phase3_ingest_without_definitions_c50_200_rr4 | without | 50 | 7825 | 3072 | 4144 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_without_definitions_c50_200_rr4 | without | 200 | 6383 | 14845 | 16481 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_with_definitions_c50_200_rr4 | with | 50 | 5352 | 4828 | 6086 | 0 | 200000, 0 | True | 99.0 |
| phase3_ingest_with_definitions_c50_200_rr4 | with | 200 | 4851 | 19219 | 21135 | 0 | 15000, 0 | True | 24.2 |
| phase3_ingest_without_definitions_c50_200_rr5 | without | 50 | 7060 | 3521 | 3839 | 0 | 0, 0 | True | 0.1 |
| phase3_ingest_without_definitions_c50_200_rr5 | without | 200 | 6228 | 14458 | 17260 | 0 | 0, 0 | True | 0.2 |
| phase3_ingest_with_definitions_c50_200_rr5 | with | 50 | 5855 | 4189 | 4914 | 0 | 25000, 2000 | True | 38.2 |
| phase3_ingest_with_definitions_c50_200_rr5 | with | 200 | 5511 | 17601 | 18619 | 0 | 18500, 1987 | True | 23.7 |

Median [range]:

| c | Definitions | n | Rows/s median [range] | Batch p99 ms median [range] | Errors total | Worker drain s median [range] |
| ---: | :--- | ---: | ---: | ---: | ---: | ---: |
| 1 | without | 3 | 1996 [1778–2304] | 403 [372–604] | 0 | 0.1 [0.1–0.1] |
| 1 | with | 3 | 1646 [1435–1741] | 489 [445–571] | 0 | 27.5 [26.2–36.4] |
| 4 | without | 3 | 3141 [2874–3861] | 1292 [753–1528] | 0 | 0.1 [0.1–0.2] |
| 4 | with | 3 | 3675 [2827–3845] | 869 [790–1358] | 0 | 18.0 [7.8–34.3] |
| 50 | without | 2 | 7442 [7060–7825] | 3992 [3839–4144] | 0 | 0.1 [0.1–0.1] |
| 50 | with | 2 | 5604 [5352–5855] | 5500 [4914–6086] | 0 | 68.6 [38.2–99.0] |
| 200 | without | 2 | 6305 [6228–6383] | 16870 [16481–17260] | 0 | 0.2 [0.1–0.2] |
| 200 | with | 2 | 5181 [4851–5511] | 19877 [18619–21135] | 0 | 23.9 [23.7–24.2] |

**Throughput**

- **c=1.**
  - Definitions cost about 17% of rows/s: a median of 1 646 against 1 996. The ranges do not overlap.
  - Batch p99 rose from 403 to 489 ms per 500-row batch. That is about 0.17 ms per row.
- **c=4.** The ranges overlap, and the "with" median is higher. This is noise.
- **c=50 and c=200.**
  - Throughput fell by 25% at c=50 (5 604 against 7 442) and by 18% at c=200 (5 181 against 6 305).
  - All eight fresh-database c=50/200 runs had 0 errors. Definitions did not cause a collapse at high
    sender counts.

**Worker lag**

- **Without definitions.** The backlog is always zero, because no rollup deltas are written.
- **With definitions.** When a level ended, the backlog held 3 500 to 200 000 pending rollup deltas,
  plus up to 2 000 dirty profile entities. It took 7.8–99 s to drain; the per-level median was 18–69 s.
- **Worst case.** In `rr4` at c=50, the rollup worker had applied none of the 200 000 deltas by the time
  ingest ended. It then took 99 s to drain them.
- **Consequence.** On this machine, rollup aggregates and profiles lag ingestion by tens of seconds,
  and by up to about 1.5 minutes under bursty load.

**Item 3 verdict: not determinable against the 5 ms budget.**

- The 5 ms budget is for decision latency, and no ingest budget has been agreed.
- Per batch, the added p99 is far above 5 ms: +86 ms at c=1 and +2.9 s at c=200.
- Per row, it is about 0.17 ms at c=1.
- There is no agreed budget for worker lag either.

## Item 4: verdict summary

| Item | Verdict |
| :--- | :--- |
| 1 Phase 0 before/after (ff19c3e vs eca53cf), confirmed at 645eac4 | **Met**: no regression detectable |
| 2a risk signals | c=1 **met**; c=50 not determinable |
| 2b z_score / percentile_rank | c=1 **met**; c=50 not determinable |
| 2c is_novel (decision-time and record-marker paths) | c=1 **met**; c=50 not determinable |
| 2d ratio_to_baseline, with its aggregate | c=1 **met**; c=50 **not met** (+180 ms p99) |
| 2d ratio_to_baseline, function only | c=1 **met**; c=50 not determinable |
| 2e combined (6 rules) | c=1 **not determinable** (interval upper bound 5.1 ms); c=50 **not met** (+566 ms p99) |
| 3 ingest overhead with definitions | **Not determinable** (no ingest budget). Throughput −17% at c=1 and −18 to −25% at c=50/200, with 0 errors. Worker lag 8–99 s |

## Findings and contract gaps (documented, not fixed)

### 1. River leader election across services: fixed in 3f3356f and confirmed

- **The problem.** Before 3f3356f, every service used one River schema in the shared database.
  - Only one process won leader election.
  - When another service's worker held leadership, the ingestion worker's periodic rollup and profile
    jobs never ran.
  - Profiles stayed in `capturing`.
- **The old workaround.** Earlier phases set `SI_BENCH_RIVER_LEADER` to work around this. The workaround
  has been removed.
- **Confirmation at 645eac4.** Workers started in their normal order, without the workaround. The
  periodic jobs ran in `ingestion_queue`, and profiles reached `ready` in:
  - 20.7 s in the smoke run;
  - 67 s in the item 2 setup (200 000 rows);
  - about 31 s in item 3.

### 2. Inline `is_novel` always null: fixed in 645eac4 and confirmed

Inline decisions now answer `is_novel` in one of two ways:

- through the record marker (`record_marker`);
- at the decision time (`decision_time`).

The harness no longer refuses inline `is_novel`.

### 3. A comparison with a null statistical operand evaluates to `false`, not null

**Reproduction:**

1. Publish a rule `gte(z_score(response_bytes, profile=P), 3)` on a profile with `min_samples=30`.
2. Evaluate a record whose key has fewer than 30 samples.

**What happens:**

- In the evaluation tree, `z_score` has `details.null_reason=insufficient_history` and no
  `return_value`.
- `gte` has `return_value: false`.
- The rule execution is `no_hit`, with no `skip_reason`.

**Why:**

- `compareValues` in `decision-engine-service/internal/runtime/ast_eval/evaluator.go` returns `false`
  when either operand of gt, gte, lt or lte is nil.
- A bare null formula result, such as a bare `is_novel`, is recorded as `skipped` with the reason
  "formula result is null".

**Consequences:**

- From rule outcomes alone, "the statistic was below the threshold" looks the same as "there was no
  statistic".
- The harness now reads the function's `return_value` instead, and reports it as `function_results`.
- The `null_reason` evidence and the rule outcome do not agree. This is a contract gap; the product
  owner should decide whether this behaviour is the intended Kleene semantics.

### 4. Skipped rule executions carry no evaluation tree

**Reproduction:** evaluate a bare `is_novel` rule for a value the set has not seen, on a set whose
coverage is younger than the lookback.

**What happens:**

- The rule execution has `outcome=skipped` and `skip_reason="formula result is null"`.
- Its `evaluation` is empty.
- The `null_reason` and `trigger_time_source` evidence for these decisions is missing from both the
  API response and `core.rule_executions`.

### 5. The rollup worker lags under ingest load

This is operational behaviour, not necessarily a bug.

**Reproduction:** with `ENABLE_ROLLUP_AGGREGATES=true`, run:

```
run_bench.py run --workloads batch_ingest --profile --seen-set --measure-worker-backlog \
  --ingest-concurrency 50 --ingest-batches 400 --ingest-batch-size 500
```

**What happens:** 200 000 deltas were still pending when ingest ended. They took 99 s to drain.

## Harness changes in this phase (this directory only)

| File | Changes |
| :--- | :--- |
| `api.py` | Records per-rule statistical result evidence, `result[<rule>|<function>]=value|null`, taken from the function node's `return_value` in each rule execution. Counts the `trigger_time_source` and `null_reason` details. Adds `create_profile`, `create_seen_value_set`, the risk-signal seeder scenario and `evaluate_stored` |
| `bench_core.py` | `rule_evaluation_summary(..., evidence)` adds `function_results` and `value_fraction`. Adds `aggregate_runs` and `render_aggregate_markdown`, and markdown for variant comparisons and the worker backlog |
| `workloads.py` | Adds evaluation modes (`inline`, `ingest_then_inline`, `stored`), per-level evidence and `slot_rule_evaluation`. Adds measurement of the worker backlog drain for `batch_ingest` |
| `run_bench.py` | Adds the statistical options (see the README table), a repeatable `--variant` option, `--setup-only` and `--setup-file` (prepare a tenant once and reuse it), and the `aggregate` subcommand |
| `statistical.py` (new) | Fixtures and read-only state probes |
| `db.py` | Read-only `core_ingestion` probes |
| `scenario_a.py` | Adds multi-slot variants, `evaluation_mode`, `requires`, fixture validation and the extended `response_bytes` field. Removes the refusal of inline `is_novel` |
| `start_stack.sh` | The River leader workaround was removed |
| `benchauth` | Human tokens gained `workflows:write` |
| `variants/phase3_*.json` | 7 variants |
| `tests/test_phase3.py` | Tests for inline `is_novel` being allowed, per-function result evidence, aggregates, the setup-file round trip and the backlog |

`python3 -m pytest tests`: 44 passed.

## Limitations

- **Laptop noise.**
  - The load generator, the services and Postgres shared 10 cores.
  - Another agent's containers ran at the same time during items 2 and 3.
  - At c=1, p99 differences below about 5 ms are at the noise floor.
- **Single runs.**
  - Item 2 has one run per variant and level.
  - The item 1 confirmation at 645eac4 is a single run.
- **Item 3 databases.**
  - The c=1/4 runs (rr1–rr3) shared one database container. It grew to about 15 GB over those runs,
    and the series ended with the host disk full (see "What was lost").
  - The c=50/200 runs (rr4–rr5) used a fresh container.
  - Levels are therefore not strictly comparable between the two groups. The with/without pairs within
    each group are comparable.
- **Refresh interval.** `PROFILE_REFRESH_INTERVAL=30s` is not the default (1 h).
- **No definite-novel path.** The seen-value set was only minutes old, so `is_novel` could not answer
  `true`. The cost of a definite "novel" answer (no row, full coverage) was not measured.
- **Not measured:**
  - stored evaluation mode, and with it the `stored_record` and `ingestion_event` Te sources;
  - `time_of_day_rarity` and `profile_stat`;
  - c=200 for item 2;
  - the Phase 0 `tier1_compare` placeholder, which was cut.
- **Fingerprint warning.** The aggregate warns about mixed config fingerprints. The fingerprint includes
  the random per-run table name, so the warning is expected. It does not mean the configurations
  differ.
- **Budget.** `budget_status` is `default_not_agreed`: 5 ms is the harness default, not an agreed
  product budget.

## What was lost to interruptions and incidents

**Usage-limit interruption.** No completed measurement was lost.

- The ff19c3e statistical smoke run was in flight and never completed.
- The 645eac4 smoke run replaced it.

**Item 2 restart.**

- Two item 2 steps finished before the harness could count per-function null answers: risk signals and
  profile, both at c=1.
- They were discarded and re-run against the same setup.

**Host disk full.** The first item 3 attempt ran rr1–rr3 and the c=50/200 runs in a single container.

- *What failed.* During `with r2 c=50,200`, Postgres stopped with
  `PANIC: could not fsync file … Input/output error`.
  - The host's data volume had only 169 MB free.
  - The benchmark database had grown to 17 GB, and Docker.raw was 41 GB.
- *What was discarded.* None of these files are in `results/phase3/`.
  - The failed run itself.
  - The three c=50/200 runs before it: `*_c50_200_rr1` and `without_*_rr2`. They may have run under I/O
    pressure, and they include c=200 timeouts.
- *How it was recovered.*
  - Removing the `--rm` container freed its anonymous volume, and Docker gave the space back.
  - All four c=50/200 runs were repeated on a fresh container (rr4–rr5).
  - Item 2 used another fresh container.
- *What was kept.* Item 3 runs rr1–rr3 at c=1/4 finished before the incident.
  - Their figures may include some I/O slowdown late in the series, which cannot be measured.

## Files

| Files | Contents |
| :--- | :--- |
| `20261203T08*-item1_{base,head}_r{1..6}`, `item1_batch_{base,head}_r{7,8}`, `item1_aggregate.*` | Item 1 at eca53cf and ff19c3e |
| `*-item1_h645_confirm`, `*-item1_batch_h645_confirm_r{1,2,3}`, `item1_confirm_645eac4.*` | Confirmation at 645eac4 |
| `*-smoke_stat` | Smoke run at 645eac4 |
| `*-phase3_ingest_{with,without}_definitions_c1_4_rr{1,2,3}`, `*_c50_200_rr{4,5}`, `item3_aggregate.*` | Item 3 |
| `*-phase3_stat_setup`, `*-phase3_<variant>_c{1,50}` | Item 2 |
