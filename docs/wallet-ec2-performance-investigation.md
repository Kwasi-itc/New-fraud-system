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

## Evidence sources and relevant code

- **[A] Original benchmark and gateway:** `last-4-runs/*/{summary,step-*w}.json`, `fraud-ec2-evidence.SuPMP7`; appendix A and E. The governor/stop rules and timing collection are in `tools/stress-test/find-breaking-point.mjs`.
- **[B] First instrumented campaign:** `fraud-db-campaign.u29n5g.tar.gz`, especially `step-8w.json`, `decision-db.jsonl`, and `pg-waits.txt`; appendix B1.
- **[C] Detailed lease campaign:** `fraud-db-campaign.EhLvwx.tar.gz`, same artifacts plus `before.txt`/`after.txt`; appendix B2. Attribution and hold windows are implemented in `backend/decision-engine-service/internal/store/postgres/db_timing.go`. The tracer labels live decision persistence explicitly; other leases use their first business statement.
- **[D] Deployed plan probe:** `fraud-wallet-plans.ivt_g1bd.json`; appendix C–D. Generated by `tools/stress-test/collect-wallet-query-plans.py`.
- **[E] Source contracts:** `tools/local-demo/demo_specs.py:195–249` (Wallet rules/features); `backend/decision-engine-service/internal/service/decision_service.go:2368–2432` (evaluation and staged persistence); `internal/runtime/ast_eval/risk_state.go:17–41,64–101` and `internal/store/postgres/risk_signal_repository.go:83–109` (summary and evidence); `internal/store/postgres/rollup_reader.go:80–94,359–455,515–654` (exact rollup and timeout path); `internal/service/publication_service.go:350–469` and `internal/httpapi/router.go:286–288` (registration hook and its production wiring); `backend/ingestion-service/internal/httpapi/router.go:171–176` (ingestion-owned rollup/profile endpoints); `deploy/ec2/README.md` and `docker-compose.yml` (pool settings and shared budget). Paths starting `internal/` in this bullet are relative to `backend/decision-engine-service/`.
