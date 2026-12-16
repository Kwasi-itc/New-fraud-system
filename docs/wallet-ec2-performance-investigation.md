# Wallet API on EC2: decision-engine performance investigation

**Benchmark date:** December 14, 2026 (UTC). **Plan probe date:** December 15, 2026 (UTC). **Scope:** the seeded Wallet API demo, with the load generator on EC2, the decision engine using `direct_db`, and the services sharing PostgreSQL. This is a diagnosis of the observed workload, not a production-capacity qualification. No performance optimization was deployed as part of this investigation.

The [numeric evidence appendix](wallet-ec2-performance-evidence.md) contains every original ramp step, the six instrumented step windows, all operation and connection-path histograms summarized by run, sampled PostgreSQL waits, counter deltas, all 51 plan points with all 153 execution times, and the deployed index inventory. It also identifies and hashes the local source artifacts. References [A]–[E] below map to the evidence at the end of this report.

## Executive conclusion

**The immediate bottleneck was a saturated four-connection decision API pool. The slowdown was amplified by pool wait, but the underlying measured change was more connection-held work per decision, not more checkouts per decision.** In the detailed campaign, TPS fell from **48.35 to 41.34 (-14.5%)**, end-to-end p95 rose from **216.6 to 281.3 ms (+29.9%)**, and evaluation p95 rose from **139.2 to 187.9 ms (+35.1%)**. No requests failed. Around **99.5–99.6% of acquisitions encountered an empty pool**; the four slots were measured as checked out about **98.3–98.6%** of the matched trace windows. Mean acquisition rose **18.418 → 22.875 ms** with about **11.1 acquisition attempts per decision** throughout. [C]

The detailed trace accounts for **14.6 ms more summed connection-held time per decision**. Raw aggregates contributed **8.1 ms (55%)** of that increase, active risk-signal reads **3.6 ms**, and decision persistence **2.3 ms**. This does **not** mean that scanning more rows explains 55% of the end-to-end slowdown. The raw-aggregate figure includes transaction control, and the slow run's live per-query scan counts were not captured. The separate PostgreSQL probe demonstrates that the query shapes can get slower as they examine more rows. It does not establish how much of the live slowdown came from additional matching rows, heap or cache behavior, or shared database pressure. [C][D]

**Two recommendations:**

1. **Reduce how many rows hot reads have to examine.** First test indexed `EXISTS` for the API-key signal check, without losing required evidence. Wire automatic rollup registration for the eligible merchant count, verify parity, and measure the benefit. Review bucket coverage across purposes separately rather than assuming all aggregates can share the same buckets.
2. **Reduce connection hold and pool wait.** Cut the transaction round trips on aggregate reads first. Then run a controlled increase from four API connections if PostgreSQL has headroom. A larger pool is an experiment, not a substitute for reducing unnecessary work. [C][D][E]

## 1. What reproduced across the three load-test campaigns

All entries below match **8 workers** and approximately **120 seconds** per step. Counts are successful ingest-and-decide operations as reported by the runner. These are closed-loop tests: workers are fixed, not the offered TPS. Do not compare separate campaigns as a controlled before/after intervention; starting history and capture conditions differ. [A][B][C]

| Campaign / run ID (UTC) | TPS | Completed | Errors | Ingest server p95 ms | Eval p50 / p95 ms | Persist p95 ms | E2E p95 ms |
|---|---:|---:|---:|---:|---:|---:|---:|
| Original 10:54:22 | 57.85 | 6,946 | 0 | 21.248 | 75.3 / 112.903 | 68.850 | 191.7 |
| Original 11:16:26 | 42.16 | 5,064 | 0 | 23.525 | 120.0 / 168.742 | 78.839 | 247.4 |
| Original 11:38:40 | 45.56 | 5,477 | 0 | 23.292 | 106.8 / 155.740 | 75.042 | 236.3 |
| Original 12:00:53 | 37.30 | 4,480 | 0 | 24.291 | 143.0 / 197.072 | 84.690 | 278.7 |
| First DB trace 16:07:03 | 60.25 | 7,236 | 0 | 23.093 | 78.730 / 113.363 | 58.075 | 175.767 |
| First DB trace 16:09:31 | 50.34 | 6,046 | 0 | 24.807 | 96.150 / 140.720 | 68.298 | 213.267 |
| Hold trace 17:01:56 | 48.35 | 5,809 | 0 | 23.662 | 99.130 / 139.170 | 73.780 | 216.608 |
| Hold trace 17:04:24 | 45.72 | 5,492 | 0 | 24.554 | 106.630 / 154.910 | 77.374 | 237.319 |
| Hold trace 17:06:53 | 44.58 | 5,351 | 0 | 23.650 | 111.700 / 157.590 | 76.970 | 238.348 |
| Hold trace 17:09:22 | 41.34 | 4,965 | 0 | 25.678 | 118.520 / 187.948 | 85.158 | 281.298 |

- **Original ramp:** 36 total steps; **186,435 completed, zero recorded errors**. The last run was slower than the first at every matched worker count. At eight workers the drop was **35.5%**. In the last run, adding workers from 8 to 128 moved TPS from **37.30 to 35.70** while E2E p95 rose from **279 ms to 4,075 ms**. The configured 5-second cutoff did not trip; that is not evidence of spare capacity. The gateway independently counted **6,946 / 5,064 / 5,477 / 4,480** HTTP 200 responses to `/decisions/all` in the four matched eight-worker windows; gateway decision p95 was **173 / 228 / 217 / 259 ms**. [A]
- **First DB timing campaign:** **13,282 completed, zero errors**. TPS fell **16.4%**, triggering the 15% early-stop threshold. Mean acquisition **14.524 → 17.921 ms** across **77,409 → 64,267** acquisitions; **76,573 → 63,696** were empty acquires. No new connection was opened in the slower measured window and there were zero canceled acquires. This established that checkout got slower; it did not identify which call path was holding the connections. [B]
- **Detailed connection-hold campaign:** **21,617 completed, zero errors**. It ran all four steps because the final **14.5%** drop was below the 15% threshold. Evaluation got slower at both median and p95, while ingestion moved much less. The decision admission p95 was **0 ms** in every original and instrumented eight-worker step; this is a different queue than pgx connection acquisition. Evaluation's timer covers wall time across the scenario group, not the sum of parallel rules and not staged persistence. Independent stage percentiles cannot be added together. [A][B][C][E]

**Why TPS can recover even while the table grows:** the original third ramp improved from **42.16 to 45.56 TPS**, and evaluation p95 fell **168.742 → 155.740 ms** before worsening again. The total table size does not fix the number of rows matching an active key/IP and rolling time window. Rows can leave a window, affected subjects can change, and heap visibility, cache state, and concurrent activity can change. The rebound is evidence against a simple monotonic explanation based on total rows, not evidence for any one of those alternatives. [A][D]

## 2. Where the additional database time went

The detailed trace covered **120.021 / 115.012 / 115.024 / 115.012 seconds** fully inside the four step windows. The same decision API container and settings served all four runs with zero restarts: `direct_db`, four API connections, **500 ms** aggregate SQL statement timeout, decision rollup read flag unset, and unchanged concurrency flags. App-side SQL durations start after checkout and include driver/protocol/result handling; PostgreSQL `EXPLAIN ANALYZE` times in the next section are a different measurement. [C][E]

| Pool and connection-held work | Run 1 | Run 2 | Run 3 | Run 4 |
|---|---:|---:|---:|---:|
| Pool acquisitions measured | 64,507 | 58,409 | 56,669 | 52,564 |
| Empty acquires / acquisition attempts | 99.58% | 99.49% | 99.56% | 99.60% |
| Mean acquisition ms | 18.418 | 19.983 | 21.011 | 22.875 |
| Acquisition p95 histogram bracket, ms | (20, 50] | (20, 50] | (20, 50] | (50, 100] |
| Observed share of four checkout slots | 98.29% | 98.45% | 98.50% | 98.61% |
| Raw aggregate hold ms per decision | 20.321 | 23.402 | 25.651 | 28.392 |
| Risk-signal read hold ms per decision | 21.348 | 22.389 | 22.948 | 24.991 |
| Decision persistence hold ms per decision | 34.715 | 35.136 | 35.137 | 36.994 |
| Rule-execution writes per decision | 13.005 | 12.994 | 13.005 | 12.998 |

Per-decision denominators are completed persistence leases in the matched trace windows (**5,802 / 5,262 / 5,100 / 4,727**), not total step counts. Total held time rose **81.3 → 96.0 ms per decision** and total checkout time accumulated across all acquisitions rose **204.8 → 254.4 ms per decision**. Different operations can overlap, so neither sum is a request latency and neither can be subtracted from E2E p95. Successful leases are attributed by release window, so individual leases can straddle the boundary. [C]

### Raw aggregate growth versus transaction control

Every measured raw aggregate lease made **four driver calls**: `BEGIN READ ONLY`, `SET LOCAL statement_timeout`, the aggregate SQL, and `COMMIT`. There were about **four raw aggregate leases per decision** in every detailed run. On average, each lease held a connection for **5.074 → 7.098 ms** from Run 1 to Run 4. Transaction control grew **3.083 → 3.753 ms**; the non-control SQL portion grew **1.963 → 3.317 ms**. Transaction control alone was about **53% of post-checkout SQL duration** for these leases in Run 4, or about **15 ms of summed connection time per decision**. A fast rollup would still go through this helper. [C][E]

| Client-observed SQL call mean, after checkout | Run 1 ms | Run 2 ms | Run 3 ms | Run 4 ms |
|---|---:|---:|---:|---:|
| Wallet key count label (includes the filtered debit count) | 1.975 | 2.557 | 3.054 | 3.575 |
| Wallet distinct-key count by IP | 2.628 | 3.328 | 3.833 | 4.297 |
| Wallet payout sum | 1.272 | 1.504 | 1.668 | 1.822 |
| Risk-signal summary (API-key and wallet combined) | 10.652 | 11.190 | 11.463 | 12.486 |
| Rule-execution write | 1.145 | 1.152 | 1.151 | 1.214 |
| Commit (aggregate and persistence combined) | 1.891 | 2.051 | 2.088 | 2.281 |

Persistence was the largest absolute holder, at **34.7–37.0 ms per decision**, but far less of the *increase* than raw aggregates. It remained at about **25.3 driver calls per persistence lease**, including about **13 rule-execution writes**, **3 queue-job writes** and **2 outbox writes** per decision. Earlier coarse buckets mixed several operations; the detailed campaign does not support a claim that rising write counts drove this drop. [C]

### Shared PostgreSQL observations

- **No sustained lock contention observed:** **240** in-window observations across the four detailed runs (60 each), **zero observed blocked decision API sessions**; one sampled blocked session under the other/hidden client label in Run 4. Samples can miss short waits. `ClientRead` while idle in transaction was observed **102 / 82 / 88 / 85** times for decision API sessions; these are observations, not durations or a root-cause assignment. [C]
- **Shared-database block reads:** before/after deltas **806 / 21,720 / 19,028 / 249,543**; block-read time **136.6 / 763.8 / 762.8 / 7,812.9 ms**. Run 4 also recorded one shared-database temporary file (**28,540,928 bytes**). These counters include other services and collection setup/drain time; do not attribute them to Wallet queries. [C]
- **Estimated Wallet rows at run start:** **570,844 / 576,701 / 582,193 / 587,507** (**+2.9%** from first to last start); **592,458** after the last run. Row estimates are not exact counts, and say nothing about how many rows matched each live request's key/IP and time window. [C]

## 3. Deployed plans and what the row-count curves actually show

All **51** query points had an index-only scan in the measured plan and all **153** executions succeeded. The deployed supporting indexes were valid and ready. There is no evidence here of a missing basic index on the measured query paths. Index-only plan nodes still fetched heap tuples on the sampled hot ranges. The central numbers below use the median of per-sample medians; each sample point itself had three sequential executions. These are illustrative curves over the observed ranges, not a universal rate or a production p95. The probe ran outside the load test; rows were counted separately after the timing probes and no cache flush was performed. [D]

| Query | Controlled window or subject | Median matched/scanned rows | Median server execution |
|---|---|---|---|
| Per-key count | 15 → 30 → 60 min | 2,420 → 3,334 → 3,378 matched | 1.875 → 2.084 → 2.111 ms |
| Distinct keys by IP | 15 → 30 → 60 min | 2,420 → 3,334 → 3,378 matched | 2.087 → 2.373 → 2.395 ms |
| Merchant count | 1 → 7 → 14 days | 38,718 → 45,966 → 53,308 matched | 6.976 → 7.777 → 8.908 ms |
| Merchant payout sum | 15 → 30 → 60 min | 498 → 672 → 676 matched | 0.665 → 0.734 → 0.721 ms |
| Trivial debit count | 5 → 15 → 30 min | 1,039 → 2,420 → 3,334 scanned; zero matched | 0.846 → 1.776 → 1.987 ms |
| Active risk-signal summary | API-key subjects, three values | 26,728–29,969 active rows | 9.980–11.378 ms |
| Active risk-signal summary | Wallet subjects, three values | 70–95 active rows | 0.194–0.208 ms |

Supporting details:

- The per-key index is `(key_id, created_at) INCLUDE (amount, object_id)`. At one 60-minute point it scanned **3,408** rows with **2,542 heap fetches**; the trivial-debit query used the same index and rejected up to **3,359** rows with `amount <= 1`, even though its count was zero. Result size is not work done. The 30-to-60-minute per-key increase was only **44 median matched rows** in this sample, hence the nearly flat timing; this does **not** justify shortening a rule's policy window. [D]
- The distinct-key index is `(source_ip, created_at) INCLUDE (key_id)`. The probe found **one distinct key per sampled IP** at every window. This validates the duplicate-heavy shape, not high-distinct-cardinality behavior. [D]
- The merchant-count index is `(merchant_id, created_at) INCLUDE (object_id)`. The 14-day point medians were **8.796 / 8.953 / 8.908 ms**, with first trials **18.497 / 27.378 / 18.010 ms** and **100 / 116 / 81 shared blocks read** in those first trials. This is consistent with different cache conditions mattering alongside row counts; it is not a measurement of cache behavior during the benchmark. [D]
- The active risk-signal covering index is `(tenant_id, subject_type, subject_value, expires_at) INCLUDE (signal_name, weight)`. At the largest sampled API-key point it scanned **29,969 rows**, made **4,389 heap fetches**, and had a median of **11.378 ms**. The plan probe used the then-current active-signal cutoff, not a replay of the benchmark's signal state. [D]
- The original collector did not capture historical app pool detail at `info`, and `pg_stat_statements` was unavailable in the sampled database. Current estimates, sampled wait events, server execution probes, and client timing cover different questions. We did not reconstruct per-request historical scan counts or isolate server CPU, concurrent I/O, and cache effects. [A][C][D]

## 4. Recommendation 1 — reduce growing scan volume

### 1A. Test indexed `EXISTS` for `has_risk_signal` on API keys

This is the strongest immediate query-level candidate. The Wallet rule asks whether a named signal exists for an API key. The current runtime shares an `ActiveSummary` lookup: it groups by `signal_name`, sums weights, and counts all active rows for the subject. The limit applies to the **grouped output**, not the number of input rows. The sampled API-key subjects had **26.7k–30.0k** active rows and took **10.0–11.4 ms** despite using the covering index; the wallet subject lookup was about **0.2 ms**. [C][D][E]

Test a tenant-scoped existence query with the same subject normalization, signal name, and `expires_at > as_of` semantics. PostgreSQL can stop on the first qualifying row; prove the plan and timing on **present, absent, expired, hot, and sparse** cases before claiming savings. The existing index covers the signal name but does not key on it; a rare or absent signal may still require reading a large range. Only consider a dedicated signal-name key if those measured cases need it, including the index's write/storage cost. Preserve the exact grouped summary for `risk_signal_score`. The current evidence includes counts, total weight, and per-signal details, so do not silently drop evidence or recompute the same hot summary on every request and call the existence path faster. Define and test the evidence contract before rollout. No `EXISTS` performance gain was measured here. [D][E]

### 1B. Wire automatic bucket registration; then validate coverage and benefit

The dormant-merchant rule's `COUNT(object_id)` grouped by `merchant_id` over `created_at` matches the publication extractor. The production router creates the publication service but never sets its rollup client. `StartPreparation` only registers definitions when that client is present; the only call to `SetRollupClient` found in source is a test with a fake client. That test passed, but it doesn't exercise production wiring. The deployed database contained **three ready `purpose=profile` definitions** (`amount` by key with `txn_type` partition, merchant category, and merchant). It contained **no reported matching aggregate-purpose definition** for either simple count, so no raw-versus-bucket timing or parity result was collected. A separately unset decision read flag also disabled serving rollups during the benchmarks; enabling reads alone cannot create definitions. [A][C][D][E]

Wire a real registration client to ingestion's owned API; test the actual router-to-ingestion contract, authorization, idempotency, error visibility, and nonblocking backfill. Provide a supported reconciliation or re-preparation path for already-published scenarios; wiring a future publication hook alone won't repair existing definitions. Before enabling reads, verify readiness and model revision, then compare raw and rollup outputs for exact boundaries, nulls, pending deltas, and updates. Benchmark the 14-day merchant count first: **~50.9k–54.2k matched rows**, **8.8–9.0 ms median per sampled merchant** in the production-sized window, but its share of live requests was not established. This is a confirmed provisioning gap and an optimization opportunity, **not** a demonstrated cause of the measured regression. [D][E]

Keep a separate design review for applying buckets across purposes. The direct aggregate reader currently uses ready **unpartitioned aggregate-purpose** definitions, not profile definitions. The simple per-key count is an anomaly feature, outside scenario publication's rule scan. `COUNT_DISTINCT` is not additive across buckets, the payout sum uses two equality filters, and the debit count has a non-time amount filter. A generalized bucket design would need explicit semantics and correctness tests for each path. Do not force eligibility by changing lookbacks, dropping filters, or swapping `COUNT(object_id)` for `COUNT(amount)`. [D][E]

### 1C. Avoid speculative index expansion or window changes

The relevant covering indexes already served the sampled plans. Prioritize the existence-path experiment before adding indexes. Separately, the filtered debit count is a candidate for an index or query-shape experiment if it materially holds the pool under load: it scanned up to **3,359** candidates to return zero. Check index selectivity, heap fetches, and write cost on a representative dataset before deployment. To quantify growth, capture privacy-safe sampled scan cardinalities or replay the same predicates against controlled history sizes and hold subject skew/distinct cardinality constant. [C][D]

## 5. Recommendation 2 — reduce connection hold and pool wait

### 2A. Reduce raw aggregate transaction round trips first

Keep the existing pool while testing a reduction from the current **four driver calls per aggregate**, repeated about **four times per decision**. At the slow end, transaction control was **3.753 ms per aggregate lease**; that is measurable work even when the aggregate itself is fast. Candidates are combining control steps where protocol and error recovery permit, or batching compatible independent aggregates with explicit limits. Evaluate the real driver and database behavior; do not claim one driver batch always equals one network round trip. Preserve server-side statement timeouts, read-only behavior, cancellation, rollback, parameter binding, and query correctness. Do not make the timeout connection-global on a shared pool without proving isolation and cleanup. Do not pin a connection across whole decisions, goroutines, or network calls just to reduce acquisition count. [C][E]

Use the same four-connection benchmark to prove lower control calls and connection-held time, unchanged results and errors, and then better median/tail latency or throughput. If hold time doesn't improve, don't promote the change based on fewer calls alone. Keep persistence atomic. If it becomes the limiting path afterward, compare batched rule-execution writes against the baseline of **13 writes per decision**, with rollback and workflow/outbox behavior verified. [C][E]

### 2B. Test a modest increase in the decision API pool after measuring the changes

The empirical case for testing a larger pool is strong: **98–99% checked out**, roughly **99.5% empty acquires**, mean acquisition **18.4 → 22.9 ms**, and the p95 bracket moving from **(20, 50] ms to (50, 100] ms**. The case for a specific larger production pool is **not** established. More connections may reduce app-side queueing if PostgreSQL has headroom, or simply move contention into PostgreSQL and harm other workloads sharing it. An idle snapshot's `max_connections` or low current session count does not establish that CPU, storage, or connections can sustain more live work. [A][C]

Proposed experiment: **4 versus 6 API connections** on the same seeded test target, changing only `DECISION_DATABASE_MAX_CONNS` and verifying the live value. Review the fleet-wide connection budget first, including workers, identity, optional processes, all replicas, and operational reserve. Keep workload, read mode, rollups, concurrency, and warm-up as comparable as possible. Compare TPS, E2E p50/p95/p99, app checkout/hold/SQL timing, connection counts, PostgreSQL wait samples, DB-wide I/O, and errors across all services. Reject the increase if app waits merely move downstream, tail latency or error rates worsen, or other services regress. Keep four as the baseline until an improvement is demonstrated. [C][E]

### 5.3 Validation order and closure criteria

1. Freeze a reproducible baseline: same build and flags, same eight-worker 120-second step, record starting history and background work; use a fixed fixture or repeat in interleaved order where possible to account for accumulating writes. Do not pool evidence across different campaign baselines.
2. Benchmark the `EXISTS` candidate with parity and evidence tests. Benchmark the transaction change independently with unchanged pool limits. Compare target metrics per decision, and require a repeated improvement in the same workload without higher errors or timeouts.
3. Test pool increase as a separate change, and only then combine proven changes. Test rollup provisioning/parity on its own track; a new definition being present is not proof it served a query.
4. Re-run the full ramp after the controlled experiments. A completed ramp without errors is not a pass by itself: look for a sustainable throughput increase at comparable latency, with no growing queue backlog or degradation on the shared database. [A]–[E]

### Local Decision Engine read comparison, December 15, 2026

The first local comparison used PostgreSQL 16, eight concurrent clients and a dedicated disposable database. It exercised the repository methods in `cfb4f95` for one risk signal presence check and one 14-day merchant count per sample. The signal check alternated between a common name and a missing name on a key with 30,000 active signals. The count covered exactly 52,001 records, including one unapplied change. Every sample checked both answers. Tracing confirmed that each rollup trial used the bucket query throughout.

Each row summarizes three 3-second trials. Rates, p95 and mean cumulative pool wait per pair are medians of the three trial statistics. The last column shows the lowest and highest trial p95. A pair excludes network calls to the application, rule evaluation, ingestion, persistence and queue processing. Other Docker projects shared the host.

| Reads | Pool | Pairs checked | Pairs/s | p95 ms | Wait ms/pair | p95 range ms |
|---|---:|---:|---:|---:|---:|---:|
| Signal summary and raw count | 4 | 398 | 43.9 | 237.8 | 89.3 | 207.2–301.2 |
| Signal existence and raw count | 4 | 641 | 70.9 | 177.9 | 55.2 | 177.0–187.7 |
| Signal summary and rollup | 4 | 654 | 63.1 | 176.0 | 61.3 | 136.2–196.3 |
| Signal existence and rollup | 4 | 1,790 | 196.2 | 85.7 | 20.2 | 53.7–115.2 |
| Signal existence and rollup | 6 | 2,874 | 311.5 | 52.8 | 6.3 | 40.0–60.3 |
| Existence and rollup with test index | 4 | 6,087 | 683.9 | 16.0 | 5.9 | 15.4–18.8 |
| Existence and rollup with test index | 6 | 7,702 | 984.5 | 13.2 | 2.0 | 12.1–26.0 |

With the current indexes and four connections, the paired reads improved in all three passes when both changes were active. The raw plan visited 52,001 matching index entries. The rollup plan combined 36 bucket rows, one pending delta and 154 records near the window boundaries. A delta already represented in the backfill snapshot was correctly excluded.

A missing signal still caused the existing subject/expiry index scan to discard 30,000 entries. Adding a test-only index on `(tenant_id, subject_type, subject_value, signal_name, expires_at)` reduced that probe from 303 shared buffer hits to 3. Index trials ran after the current-index trials. The comparison does not measure index write cost, storage growth, failover, or the real frequency of each rule. Keep the existing pool defaults until the full workload demonstrates a repeatable gain with adequate headroom.

To repeat the experiment, use a disposable PostgreSQL instance with permission to create databases. From `backend/decision-engine-service`, set `DECISION_ENGINE_TEST_DATABASE_URL` to the instance's administrator DSN and run the following command. The test creates and removes its own database, applies the actual migrations, records query plans, and never installs the test index in the supplied database.

```sh
DECISION_READ_PROFILE=1 go test -count=1 -v -run '^TestIntegrationDecisionReadProfile$' ./internal/service
```

### Full local Wallet ramps, December 15, 2026

The [per-step measurements](wallet-local-database-ramps.csv) cover a separate Docker project with one API and one worker process for Decision Engine, the other backend services, Keycloak, gateway, frontend and trainer. All six backend images were built from the same revision (`cfb4f95`). PostgreSQL 16 ran with `pg_stat_statements` and I/O timing. The API used synchronous decisions, direct PostgreSQL reads, rollups, database timing and a 500 ms aggregate statement timeout. The signal-name index from the read comparison was absent.

All 10,811 requests across 21 steps completed with zero reported request errors. The seeded Wallet scenario had 13 rules. The demo loaded 14 days at 15% of the default generator volume (132,038 Wallet and 5,911 disbursement records), refreshed profiles and replayed 40 records per tenant. No trained model was activated for this comparison. Other Docker projects shared the host. The standard ramp used 4, 8 and 16 clients, 25 seconds per step, with three seconds between steps. The same database accumulated history and signals between runs. These are short, sequential tests with a changing data set. They cannot establish sustained production capacity or isolate a change as the sole cause of a difference.

The table shows 16-client steps from ramps that started with no due outbox or workflow jobs. Counts in the two concurrency columns are slots in a single Decision Engine worker. Peak age is the maximum sampled delay after a job became due during that step.

| Run | API pool | Outbox slots | Workflow slots | Worker pool | TPS | E2E p95 ms | Mean checkout ms | Peak outbox age s | Peak workflow age s |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `history4` | 4 | 1 | 1 | 22 | 21.37 | 1232 | 81.0 | 41.01 | 35.1 |
| `outbox4` | 4 | 4 | 1 | 25 | 18.97 | 1520 | 89.4 | 1.02 | 41.88 |
| `balanced4` | 4 | 4 | 4 | 28 | 21.26 | 1240 | 82.6 | 3.01 | 3.21 |
| `balanced6` | 6 | 4 | 4 | 28 | 32.09 | 959 | 43.0 | 10.66 | 8.64 |

- **Queue capacity.** Increasing only outbox concurrency left workflow delivery behind. Raising both to four slots with the 28-connection worker pool cut the observed delay in both queues at four API connections. Throughput at 16 clients stayed close to the original 21 transactions per second. The separate `outbox6` and `repeat4` trials inherited 172 and 450 due workflow jobs respectively, so they are excluded from the table. The repeat used only 8 and 16 clients.
- **API pool.** The two ramps with four slots for each queue began with no due work. With six connections, the API spent less time acquiring connections and handled more requests, but the oldest queued jobs were further behind. Immediately after the six-connection ramp, 554 outbox jobs and 140 workflow jobs were still due. Both queues subsequently drained. Keep six as a staging candidate until a sustained run shows that the worker can keep up. The existing EC2 budget must include all other processes and its reserve before any change.
- **Database work.** In `history4`, 1,338 completed decisions produced 17,394 individual inserts into `core.rule_executions`. This statement accounted for 12.94 summed seconds of PostgreSQL execution time, the largest single statement total. A background histogram aggregation accounted for 6.18 seconds over 43 calls. The next experiment should batch rule results in the existing decision transaction, preserve result order and rollback, and compare the same workload with queue recovery included.
- **Coverage.** The early `fresh4` ramp ran before loading history, during setup of the other synthetic tenant. Standard payouts never exceed GHS 915, so these ramps cannot measure a rule requiring GHS 5,000. A separate 20-second, two-client `coverage` run used `--large-payout-every 5` while history was loading. It completed 163 requests, including 32 qualifying payouts. The PostgreSQL statement delta confirmed 32 merchant rollup queries. The 22 calls in the CSV count only complete application timing windows. Treat this run as a coverage check.
- **Measurement scope.** SQL operation counts and mean pool checkout times include only complete timing windows within the step. Checkout includes acquisition overhead. Queue ages use scheduled time for due available, retryable and scheduled jobs, excluding running jobs. Each wait count is a sampled active PostgreSQL session observation. A zero count cannot rule out transient waits. Execution time totals overlap across sessions.

**EC2 budget check.** The reference configuration with the Screening worker uses 71 of 80 steady-state connections before the trainer. Moving the Decision Engine API from 4 to 6 and its worker from 22 to 28 raises that total to 79. A trainer with one concurrent job brings it to 82. The isolated local demo omitted the optional Screening worker. Its results do not authorize copying these pool settings to EC2. At the time of this run the deployment check skipped single-replica configurations. The December 16 update below closes that gap.

## Local database scaling validation, December 16, 2026

**Keep the production sizing unchanged pending a representative staging test.** The changes reduced calls per decision and limited waiting work. The measured throughput and latency do not justify increasing EC2 capacity on these results alone.

The [five local runs](wallet-local-scaling-results.csv) used a separate Compose project and one PostgreSQL 16 database with statement statistics and I/O timing. The test loaded 130,904 Wallet transactions and 5,041 disbursements over 14 synthetic days and replayed 40 decisions per tenant. The trainer ran without an active trained model. The optional Screening publication worker was outside the lab. Other Docker projects shared the host. One in five attempts generated a qualifying large payout. The data accumulated between runs.

| Run | API / worker replicas | Load clients | Seconds | TPS | E2E p95 ms | Due outbox / workflow / rollup maintenance jobs just after load |
|---|---|---:|---:|---:|---:|---:|
| Default sizing | 1 / 1 | 8 | 45 | 30.52 | 415 | 1,977 / 773 / 0 |
| Paired | 2 / 2 | 8 | 45 | 23.32 | 651 | 0 / 0 / 6 |
| Paired | 2 / 2 | 16 | 90 | 27.14 | 1,046 | 0 / 564 / 19 |
| Reallocated pools | 2 / 2 | 16 | 120 | 23.51 | 1,280 | 0 / 0 / 21 |
| Same pools with one outstanding training exclusion job | 2 / 2 | 16 | 120 | 21.70 | 1,419 | 0 / 0 / 0 |

- **Decision writes.** 10,336 requests completed without a request error. Statement deltas showed 10,336 calls for 134,368 rule results. Each 13-rule decision used a single insert statement. The final database check found no measured Wallet decisions missing any of the 13 rule records. The same rows and indexes still need writing. Rule result persistence remained the largest statement by summed execution time in the last run.
- **Decision reads.** A separate disposable database validated 14,646 paired reads across the migration 60 down and up states. A missing name on a 30,000-signal key took three shared buffer hits with the new index. The original covering index still serves grouped scores. This test did not isolate the extra index's write cost. The load tests recorded 1,955 rollup statements in complete API timing windows and zero raw merchant counts in those windows. The integration tests also exercised backfill snapshot changes, pending deltas, disabled definitions, and rollback.
- **Worker behavior.** The default run still had 798 due outbox jobs after 120 seconds of recovery. Each paired worker was limited to ten handlers across all queues and twelve connections. In the final comparison, reducing each API pool to three and allocating six connections to the Ingestion worker allowed two maintenance slots. The reference deployment with the trainer and optional Screening worker would use 79 of 80 available connections. The lab left more spare capacity.
- **Queue evidence.** Before coalescing training exclusion polls, one pass ran for over 100 seconds while new polls arrived every five seconds. The consumer now shares one outstanding job across replicas and resumes from its durable cursor. At the same settings, peak sampled maintenance age went from 75.6 seconds to 1.3 seconds. The final run had no due queues immediately after load. Running jobs are excluded from due counts. A subsequent check found zero pending rollup deltas and both aggregate definitions ready.
- **Remaining limits.** The last run's decision p95 was 1,303 ms. Across the two APIs, acquisitions that encountered an empty pool waited 84 ms on average. The sampler observed WAL write and sync waits. Samples cannot establish how much of each request was spent waiting on storage. The sequential runs changed queue settings and data volume, and the last two runs used different Ingestion worker revisions. A controlled sustained staging comparison and writer failover are still outstanding.

## Repeated local-demo breaking-point tests, December 16, 2026

**The updates took effect. Throughput still fell on repeated runs.** At eight clients, throughput fell 38% from the first run to the fourth and p95 increased 64%. Run 4 recovered slightly from run 3. The overall slowdown remained visible with no jobs due at the start of the fourth run.

The [per-step results](wallet-local-repeat-results.csv) cover four consecutive standard ramps and one separate coverage step on an isolated local-demo project. Each ramp requested 4, 8, 16, 24, 32, 48, 64, 96 and 128 clients with the finder's standard stop conditions, 25 seconds per step and three seconds between steps. The original EC2 steps lasted 120 seconds. The local and EC2 runs use different hosts and histories, so the rates do not measure before-and-after performance of the code.

| Standard ramp | Successful requests | TPS at 8 clients | E2E p95 at 8 clients | Mean wait when pool empty at 8 clients | First step at or above 5 s p95 | Jobs due before / after |
|---|---:|---:|---:|---:|---|---:|
| 1 | 9,094 | 48.68 | 248 ms | 8.27 ms | None through 128 clients | 0 / 283 |
| 2 | 7,426 | 34.03 | 338 ms | 15.39 ms | 128 clients | 166 / 38 |
| 3 | 5,784 | 28.27 | 471 ms | 20.27 ms | 96 clients | 1 / 0 |
| 4 | 6,939 | 30.20 | 407 ms | 18.79 ms | 128 clients | 0 / 0 |

The first ramp peaked at eight clients. Moving to 16 clients reduced TPS from 48.68 to 42.57 and increased p95 from 248 to 570 ms. The three later ramps hit the latency cutoff. All 29,243 standard requests completed successfully. A zero error count alone would miss this degradation.

### What changed at eight clients

| Measurement | Run 1 | Run 4 |
|---|---:|---:|
| Ingestion p95 | 55 ms | 65 ms |
| Decision evaluation p95 | 117 ms | 233 ms |
| Decision persistence p95 | 66 ms | 117 ms |
| Total database connection time held per decision | 70.28 ms | 121.02 ms |
| Of which raw aggregates | 23.61 ms | 50.85 ms |
| Of which decision persistence | 33.12 ms | 47.58 ms |
| Mean key count SQL time, including filtered counts | 2.01 ms | 9.17 ms |
| Mean distinct-key count SQL time | 2.05 ms | 9.83 ms |
| Mean indexed signal existence SQL time | 1.88 ms | 2.09 ms |

The raw aggregate path accounted for about 54% of the increase in connection-held time. Saving decisions accounted for another 29%. These figures describe summed connection use, which can overlap across parallel queries. They cannot be added to request p95. History and active key populations changed between runs. The experiment cannot separate their effects from caching, storage or shared host load. The next controlled comparison should hold the starting history, active keys and traffic mix constant, then vary history size and examine the two count queries and the batched insert with query plans.

### Evidence that the updated paths ran

- One Decision Engine API with four writer connections and one worker with 22 connections and a shared limit of 20 active jobs used direct reads. Outbox and workflow queues each had five slots. Ingestion had six worker connections, two maintenance slots and one apply slot. The merged configuration accounted for 71 of 80 available connections. The optional reporting reader was disabled.
- The lab used the [local-demo procedure](../tools/local-demo/README.md#check-the-wallet-decision-path-after-an-update) with private configuration, port 18198 and a separate database volume. The updated Go binaries were compiled using locally cached modules after a dependency download timeout. The Docker project used the current migrations, including Decision Engine version 61. Fourteen days of synthetic history contained 131,061 Wallet records and 5,816 disbursements. Both tenants replayed 40 decisions. The trainer ran without an activated model. There was no separate live traffic generator. The host was shared with other Docker projects.
- Standard payouts never reached the dormant-merchant threshold. A separate 25-second, eight-client run generated 133 large payouts in 668 successful requests. Its four complete timing windows showed 108 successful merchant rollup operations and zero raw merchant counts. The standard runs recorded 25,416 indexed signal-existence calls and zero merchant rollup calls in their complete windows.
- Across both workloads, PostgreSQL statement statistics recorded 29,911 batched rule inserts producing 388,843 rule results. A separate read of the saved decisions verified exactly 13 results for every measured Wallet decision. No rollup deltas remained at the final check.
- Timing and path counts use complete API timing windows within each step. Hold time divides by the completed decision persistence leases in those windows. Queue samples exclude running jobs. Queue snapshots before and after each ramp include all measured River queues. The database continued processing jobs between snapshots.

## Evidence sources and relevant code

- **[A] Original benchmark and gateway:** `last-4-runs/*/{summary,step-*w}.json`, `fraud-ec2-evidence.SuPMP7`; appendix A and E. The governor/stop rules and timing collection are in `tools/stress-test/find-breaking-point.mjs`.
- **[B] First instrumented campaign:** `fraud-db-campaign.u29n5g.tar.gz`, especially `step-8w.json`, `decision-db.jsonl`, and `pg-waits.txt`; appendix B1.
- **[C] Detailed lease campaign:** `fraud-db-campaign.EhLvwx.tar.gz`, same artifacts plus `before.txt`/`after.txt`; appendix B2. Attribution and hold windows are implemented in `backend/decision-engine-service/internal/store/postgres/db_timing.go`. The tracer labels live decision persistence explicitly; other leases use their first business statement.
- **[D] Deployed plan probe:** `fraud-wallet-plans.ivt_g1bd.json`; appendix C–D. Generated by `tools/stress-test/collect-wallet-query-plans.py`.
- **[E] Source contracts:** `tools/local-demo/demo_specs.py:195–249` (Wallet rules/features); `backend/decision-engine-service/internal/service/decision_service.go:2368–2432` (evaluation and staged persistence); `internal/runtime/ast_eval/risk_state.go:17–41,64–101` and `internal/store/postgres/risk_signal_repository.go:83–109` (summary and evidence); `internal/store/postgres/rollup_reader.go:80–94,359–455,515–654` (exact rollup and timeout path); `internal/service/publication_service.go:350–469` and `internal/httpapi/router.go:286–288` (registration hook and its production wiring); `backend/ingestion-service/internal/httpapi/router.go:171–176` (ingestion-owned rollup/profile endpoints); `deploy/ec2/README.md` and `docker-compose.yml` (pool settings and shared budget). Paths starting `internal/` in this bullet are relative to `backend/decision-engine-service/`.
