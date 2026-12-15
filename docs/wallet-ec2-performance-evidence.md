# Wallet EC2 performance investigation — numeric evidence appendix

Companion to `wallet-ec2-performance-investigation.md`. All times are UTC. Tables below are generated from the local benchmark and query-plan artifacts. Raw artifacts are not included in the report.


## A. Original ramp: all 36 steps

| Run ID | Workers | Seconds | Completed | Errors | TPS | Ingest p95 ms | Eval p50 ms | Eval p95 ms | Persist p95 ms | Admission p95 ms | E2E p95 ms | E2E p99 ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 20261214-105422 | 4 | 120.05 | 5995 | 0 | 49.94 | 19.540 | 29.670 | 53.830 | 52.033 | 0.000 | 117.565 | 154.061 |
| 20261214-105422 | 8 | 120.07 | 6946 | 0 | 57.85 | 21.248 | 75.330 | 112.903 | 68.850 | 0.000 | 191.711 | 246.264 |
| 20261214-105422 | 16 | 120.2 | 6812 | 0 | 56.67 | 21.939 | 192.460 | 274.337 | 111.246 | 0.000 | 370.046 | 449.672 |
| 20261214-105422 | 24 | 120.61 | 6545 | 0 | 54.27 | 21.860 | 321.020 | 440.118 | 157.748 | 0.000 | 569.075 | 662.011 |
| 20261214-105422 | 32 | 120.49 | 6234 | 0 | 51.74 | 23.037 | 468.320 | 609.971 | 213.257 | 0.000 | 749.841 | 815.857 |
| 20261214-105422 | 48 | 120.74 | 6004 | 0 | 49.73 | 22.795 | 751.820 | 957.486 | 325.313 | 0.000 | 1162.824 | 1281.226 |
| 20261214-105422 | 64 | 121.02 | 6080 | 0 | 50.24 | 22.450 | 1008.215 | 1261.902 | 442.942 | 0.000 | 1492.195 | 1605.853 |
| 20261214-105422 | 96 | 120.78 | 5766 | 0 | 47.74 | 23.965 | 1626.500 | 1987.920 | 659.425 | 0.000 | 2379.409 | 2592.245 |
| 20261214-105422 | 128 | 121.46 | 5546 | 0 | 45.66 | 24.580 | 2233.520 | 2852.655 | 996.795 | 0.000 | 3396.689 | 3802.916 |
| 20261214-111626 | 4 | 120.05 | 5168 | 0 | 43.05 | 20.626 | 42.245 | 64.740 | 52.459 | 0.000 | 125.409 | 152.284 |
| 20261214-111626 | 8 | 120.12 | 5064 | 0 | 42.16 | 23.525 | 119.955 | 168.742 | 78.839 | 0.000 | 247.416 | 287.776 |
| 20261214-111626 | 16 | 120.13 | 4944 | 0 | 41.15 | 23.188 | 288.300 | 393.147 | 124.033 | 0.000 | 499.853 | 577.804 |
| 20261214-111626 | 24 | 120.27 | 4906 | 0 | 40.79 | 23.195 | 457.470 | 605.558 | 175.120 | 0.000 | 731.602 | 831.061 |
| 20261214-111626 | 32 | 120.39 | 4891 | 0 | 40.63 | 24.025 | 622.010 | 785.860 | 230.160 | 0.000 | 955.326 | 1053.178 |
| 20261214-111626 | 48 | 120.31 | 4687 | 0 | 38.96 | 24.077 | 1011.950 | 1237.370 | 342.602 | 0.000 | 1442.717 | 1518.757 |
| 20261214-111626 | 64 | 121.01 | 4583 | 0 | 37.87 | 25.277 | 1383.880 | 1656.239 | 478.596 | 0.000 | 1975.124 | 2182.359 |
| 20261214-111626 | 96 | 121.48 | 5000 | 0 | 41.16 | 24.361 | 1940.215 | 2465.105 | 714.584 | 0.000 | 2870.370 | 3484.989 |
| 20261214-111626 | 128 | 121.67 | 6190 | 0 | 50.87 | 23.565 | 1981.875 | 2467.932 | 943.220 | 0.000 | 2875.220 | 3088.690 |
| 20261214-113840 | 4 | 120.09 | 5479 | 0 | 45.62 | 21.271 | 36.540 | 59.540 | 53.606 | 0.000 | 125.431 | 158.881 |
| 20261214-113840 | 8 | 120.21 | 5477 | 0 | 45.56 | 23.292 | 106.750 | 155.740 | 75.042 | 0.000 | 236.305 | 275.545 |
| 20261214-113840 | 16 | 120.25 | 5376 | 0 | 44.71 | 22.822 | 263.495 | 357.085 | 117.393 | 0.000 | 458.707 | 505.369 |
| 20261214-113840 | 24 | 120.51 | 5149 | 0 | 42.73 | 23.430 | 428.180 | 581.792 | 166.754 | 0.000 | 706.956 | 789.581 |
| 20261214-113840 | 32 | 120.24 | 5246 | 0 | 43.63 | 23.190 | 575.775 | 728.140 | 220.365 | 0.000 | 889.192 | 972.773 |
| 20261214-113840 | 48 | 120.38 | 5157 | 0 | 42.84 | 23.712 | 900.310 | 1118.748 | 348.342 | 0.000 | 1322.009 | 1505.256 |
| 20261214-113840 | 64 | 121.3 | 5056 | 0 | 41.68 | 22.350 | 1248.325 | 1528.038 | 467.498 | 0.000 | 1829.097 | 2007.256 |
| 20261214-113840 | 96 | 121.86 | 4867 | 0 | 39.94 | 24.921 | 1975.010 | 2429.339 | 737.515 | 0.000 | 2792.974 | 2935.939 |
| 20261214-113840 | 128 | 121.7 | 4700 | 0 | 38.62 | 25.221 | 2698.720 | 3278.257 | 1019.533 | 0.000 | 3854.599 | 4375.993 |
| 20261214-120053 | 4 | 120.03 | 4452 | 0 | 37.09 | 22.139 | 54.860 | 83.935 | 58.789 | 0.000 | 146.821 | 180.034 |
| 20261214-120053 | 8 | 120.12 | 4480 | 0 | 37.3 | 24.291 | 142.985 | 197.072 | 84.690 | 0.000 | 278.674 | 324.511 |
| 20261214-120053 | 16 | 120.28 | 4360 | 0 | 36.25 | 23.763 | 334.150 | 445.933 | 138.491 | 0.000 | 561.216 | 658.227 |
| 20261214-120053 | 24 | 120.24 | 4213 | 0 | 35.04 | 24.220 | 549.080 | 711.610 | 187.602 | 0.000 | 861.460 | 944.483 |
| 20261214-120053 | 32 | 120.72 | 4036 | 0 | 33.43 | 24.315 | 764.735 | 1070.780 | 250.428 | 0.000 | 1250.061 | 1383.465 |
| 20261214-120053 | 48 | 121.02 | 4347 | 0 | 35.92 | 22.867 | 1122.190 | 1333.225 | 328.784 | 0.000 | 1535.097 | 1686.621 |
| 20261214-120053 | 64 | 120.95 | 4205 | 0 | 34.77 | 23.488 | 1541.820 | 1843.328 | 487.996 | 0.000 | 2112.520 | 2275.613 |
| 20261214-120053 | 96 | 121.09 | 4132 | 0 | 34.12 | 24.637 | 2348.365 | 2798.153 | 825.321 | 0.000 | 3348.699 | 3477.089 |
| 20261214-120053 | 128 | 121.63 | 4342 | 0 | 35.7 | 25.388 | 3055.560 | 3554.480 | 1057.592 | 0.000 | 4074.784 | 4854.234 |

## B. Instrumented 8-worker campaigns

Included trace windows are fully inside the benchmark UTC bounds, contiguous, and use identical histogram boundaries within a run. Means use summed durations / counts; p95 is a histogram bracket, not an exact quantile. A SQL batch counts as one driver call; post-checkout SQL time is client-observed, not pure server CPU or server execution time.

### B1, run 1: 20261214-160703

Step `2026-12-14T16:07:03.248Z` – `2026-12-14T16:09:03.350Z`; 7,236 completed; 60.25 TPS; 0 errors. Trace `2026-12-14T16:07:03.344099983Z` – `2026-12-14T16:08:58.357821211Z` (23 intervals; 115.014 s).

Pool deltas: 76,573 empty acquisitions; 1123.937 summed seconds waiting after an empty acquire; 0 canceled acquisitions; 3 new connections.

| Operation | Calls | Errors | Mean ms | p95 bracket ms | Max ms | Total ms |
| --- | --- | --- | --- | --- | --- | --- |
| pool_acquire | 77409 | 0 | 14.524 | (20, 50] | 97.173 | 1124268.349 |
| other_read | 27993 | 0 | 4.397 | (10, 20] | 60.71 | 123082.184 |
| write | 113025 | 0 | 1.075 | (2, 5] | 23.18 | 121452.011 |
| tx_commit | 34914 | 0 | 1.816 | (5, 10] | 31.157 | 63397.922 |
| tx_begin | 34916 | 0 | 0.946 | (2, 5] | 29.515 | 33017.519 |
| tx_set_timeout | 27932 | 0 | 0.910 | (2, 5] | 19.408 | 25422.930 |
| wallet_count_key | 13965 | 0 | 1.296 | (2, 5] | 17.607 | 18096.301 |
| profile_read | 14045 | 0 | 1.164 | (2, 5] | 20.584 | 16344.603 |
| other_sql | 12429 | 0 | 1.191 | (2, 5] | 192.018 | 14803.616 |
| wallet_count_distinct | 6983 | 0 | 1.643 | (5, 10] | 15.46 | 11472.244 |
| wallet_sum | 6983 | 0 | 1.224 | (2, 5] | 12.363 | 8547.467 |
| sql_batch | 6982 | 0 | 0.711 | (2, 5] | 19.674 | 4961.257 |

PostgreSQL: 60 in-window samples; sampled blocked sessions — decision API: 0; other/hidden: 1. Counts below are session observations, not distinct sessions or elapsed wait duration.

| Client | State | Wait type | Wait event | Observations |
| --- | --- | --- | --- | --- |
| other_or_hidden | idle | Client | ClientRead | 2487 |
| decision_api | idle in transaction | Client | ClientRead | 90 |
| decision_api | active | None | None | 59 |
| decision_api | idle | Client | ClientRead | 52 |
| other_or_hidden | idle in transaction | Client | ClientRead | 39 |
| other_or_hidden | active | IO | XactSync | 28 |
| decision_api | idle in transaction | None | None | 17 |
| other_or_hidden | active | None | None | 11 |
| decision_api | active | Client | ClientRead | 10 |
| decision_api | idle | None | None | 6 |
| other_or_hidden | idle in transaction | None | None | 5 |
| decision_api | active | IO | XactSync | 4 |
| other_or_hidden | active | Client | ClientRead | 4 |
| other_or_hidden | idle | None | None | 3 |
| decision_api | active | IO | ControlFileWriteUpdate | 2 |
| other_or_hidden | idle in transaction | IO | XactSync | 1 |
| other_or_hidden | active | LWLock | BufferContent | 1 |
| other_or_hidden | active | Timeout | VacuumDelay | 1 |
| other_or_hidden | active | Lock | Transactionid | 1 |
| other_or_hidden | active | IO | ControlFileWriteUpdate | 1 |

Wallet estimated live rows: 545615 before, 552885 after. Shared-database counter deltas (not query attribution): xact_commit=120888; xact_rollback=256; blks_read=19497; blks_hit=1.7466e+07; blk_read_time=1033.28; blk_write_time=230.195; temp_files=0; temp_bytes=0; deadlocks=0.

### B1, run 2: 20261214-160931

Step `2026-12-14T16:09:31.840Z` – `2026-12-14T16:11:31.933Z`; 6,046 completed; 50.34 TPS; 0 errors. Trace `2026-12-14T16:09:31.944439078Z` – `2026-12-14T16:11:26.963994402Z` (23 intervals; 115.020 s).

Pool deltas: 63,696 empty acquisitions; 1151.436 summed seconds waiting after an empty acquire; 0 canceled acquisitions; 0 new connections.

| Operation | Calls | Errors | Mean ms | p95 bracket ms | Max ms | Total ms |
| --- | --- | --- | --- | --- | --- | --- |
| pool_acquire | 64267 | 0 | 17.921 | (20, 50] | 108.717 | 1151708.008 |
| write | 107643 | 0 | 1.145 | (2, 5] | 23.276 | 123205.590 |
| other_read | 23207 | 0 | 5.026 | (20, 50] | 101.654 | 116627.609 |
| tx_commit | 28948 | 0 | 2.176 | (5, 10] | 55.364 | 62997.939 |
| tx_begin | 28947 | 0 | 1.110 | (2, 5] | 32.074 | 32143.416 |
| tx_set_timeout | 23157 | 0 | 0.996 | (2, 5] | 21.394 | 23071.105 |
| wallet_count_key | 11581 | 0 | 1.960 | (5, 10] | 25.68 | 22700.074 |
| other_sql | 17525 | 0 | 1.190 | (2, 5] | 18.871 | 20853.989 |
| profile_read | 11652 | 0 | 1.322 | (2, 5] | 21.35 | 15409.474 |
| wallet_count_distinct | 5789 | 0 | 2.349 | (5, 10] | 27.936 | 13596.928 |
| wallet_sum | 5788 | 0 | 1.540 | (2, 5] | 16.535 | 8911.747 |
| sql_batch | 5791 | 0 | 0.747 | (2, 5] | 10.807 | 4328.215 |

PostgreSQL: 60 in-window samples; sampled blocked sessions — decision API: 0; other/hidden: 1. Counts below are session observations, not distinct sessions or elapsed wait duration.

| Client | State | Wait type | Wait event | Observations |
| --- | --- | --- | --- | --- |
| other_or_hidden | idle | Client | ClientRead | 2500 |
| decision_api | idle in transaction | Client | ClientRead | 111 |
| decision_api | active | None | None | 74 |
| other_or_hidden | idle in transaction | Client | ClientRead | 62 |
| decision_api | idle | Client | ClientRead | 37 |
| other_or_hidden | active | IO | XactSync | 25 |
| other_or_hidden | active | None | None | 20 |
| decision_api | active | Client | ClientRead | 6 |
| decision_api | active | IO | XactSync | 6 |
| other_or_hidden | active | Timeout | VacuumDelay | 5 |
| other_or_hidden | active | Client | ClientRead | 5 |
| decision_api | idle in transaction | None | None | 5 |
| other_or_hidden | idle in transaction | None | None | 4 |
| other_or_hidden | active | IO | ControlFileWriteUpdate | 3 |
| other_or_hidden | active | LWLock | BufferContent | 2 |
| other_or_hidden | idle | None | None | 2 |
| other_or_hidden | active | IO | DataFileRead | 1 |
| other_or_hidden | active | Lock | Transactionid | 1 |
| decision_api | idle | None | None | 1 |
| other_or_hidden | active | LWLock | MultiXactGen | 1 |

Wallet estimated live rows: 552885 before, 558939 after. Shared-database counter deltas (not query attribution): xact_commit=108011; xact_rollback=251; blks_read=32252; blks_hit=2.3019e+07; blk_read_time=1220.03; blk_write_time=229.952; temp_files=0; temp_bytes=0; deadlocks=0.

### B2, run 1: 20261214-170156

Step `2026-12-14T17:01:56.129Z` – `2026-12-14T17:03:56.267Z`; 5,809 completed; 48.35 TPS; 0 errors. Trace `2026-12-14T17:01:56.205549512Z` – `2026-12-14T17:03:56.226229605Z` (24 intervals; 120.021 s).

Pool deltas: 64,237 empty acquisitions; 1187.844 summed seconds waiting after an empty acquire; 0 canceled acquisitions; 3 new connections.

| Operation | Calls | Errors | Mean ms | p95 bracket ms | Max ms | Total ms |
| --- | --- | --- | --- | --- | --- | --- |
| pool_acquire | 64507 | 0 | 18.418 | (20, 50] | 102.933 | 1188101.069 |
| risk_signal_read | 11618 | 0 | 10.652 | (20, 50] | 89.299 | 123751.677 |
| rule_execution_write | 75455 | 0 | 1.145 | (2, 5] | 25.449 | 86396.731 |
| tx_commit | 29039 | 0 | 1.891 | (5, 10] | 128.083 | 54918.531 |
| tx_begin | 29042 | 0 | 0.963 | (2, 5] | 30.448 | 27967.477 |
| queue_job_write | 17407 | 0 | 1.357 | (2, 5] | 230.651 | 23626.814 |
| wallet_count_key | 11618 | 0 | 1.975 | (5, 10] | 20.149 | 22946.968 |
| tx_set_timeout | 23236 | 0 | 0.865 | (2, 5] | 18.236 | 20089.969 |
| wallet_count_distinct | 5809 | 0 | 2.628 | (5, 10] | 19.98 | 15267.138 |
| profile_read | 11698 | 0 | 1.235 | (2, 5] | 18.403 | 14449.302 |
| decision_write | 5805 | 0 | 2.000 | (5, 10] | 17.919 | 11612.740 |
| other_read | 11659 | 0 | 0.975 | (2, 5] | 19.314 | 11364.217 |
| outbox_write | 11604 | 0 | 0.918 | (2, 5] | 25.636 | 10652.121 |
| training_exclusion_write | 5805 | 0 | 1.499 | (2, 5] | 16.582 | 8704.051 |
| risk_signal_write | 5802 | 0 | 1.273 | (2, 5] | 15.017 | 7387.901 |
| wallet_sum | 5809 | 0 | 1.272 | (2, 5] | 13.007 | 7387.420 |
| workflow_write | 5803 | 0 | 1.196 | (2, 5] | 13.938 | 6940.376 |
| anomaly_feature_log_batch | 5805 | 0 | 0.832 | (2, 5] | 10.318 | 4829.720 |
| write | 479 | 0 | 5.486 | (10, 20] | 96.885 | 2628.008 |
| other_sql | 1759 | 0 | 0.828 | (2, 5] | 9.888 | 1456.938 |
| scenario_metadata | 16 | 0 | 1.018 | (2, 5] | 2.375 | 16.290 |

Completed persistence leases used as the in-window per-decision denominator: 5,802. Measured checkout time: 471.875 s (98.29% of 4 connection slots × trace duration). Lease metrics are assigned at release and can straddle interval boundaries.

| First business path | Leases | Mean acquire ms | Mean hold ms | p95 hold bracket ms | Mean SQL ms/lease | Mean tx-control ms/lease | Driver calls/lease | Hold ms / persistence lease |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| decision_persistence | 5802 | 11.116 | 34.715 | (50, 100] | 33.247 | 5.401 | 25.303 | 34.715 |
| risk_signal_read | 11618 | 17.704 | 10.661 | (20, 50] | 10.652 | 0.000 | 1.000 | 21.348 |
| raw_aggregate | 23236 | 19.741 | 5.074 | (10, 20] | 5.046 | 3.083 | 4.000 | 20.321 |
| profile_read | 11698 | 19.960 | 1.245 | (2, 5] | 1.235 | 0.000 | 1.000 | 2.510 |
| other | 12133 | 18.592 | 1.164 | (2, 5] | 1.153 | 0.000 | 1.001 | 2.433 |
| scenario_metadata | 16 | 6.959 | 1.034 | (2, 5] | 1.018 | 0.000 | 1.000 | 0.003 |

PostgreSQL: 60 in-window samples; sampled blocked sessions — decision API: 0; other/hidden: 0. Counts below are session observations, not distinct sessions or elapsed wait duration.

| Client | State | Wait type | Wait event | Observations |
| --- | --- | --- | --- | --- |
| other_or_hidden | idle | Client | ClientRead | 2688 |
| decision_api | idle in transaction | Client | ClientRead | 102 |
| decision_api | active | None | None | 85 |
| other_or_hidden | idle in transaction | Client | ClientRead | 67 |
| other_or_hidden | active | IO | XactSync | 40 |
| decision_api | idle | Client | ClientRead | 28 |
| other_or_hidden | active | None | None | 14 |
| decision_api | active | IO | XactSync | 12 |
| decision_api | idle in transaction | None | None | 7 |
| other_or_hidden | active | Client | ClientRead | 4 |
| other_or_hidden | idle in transaction | None | None | 4 |
| decision_api | active | Client | ClientRead | 2 |
| decision_api | active | IO | ControlFileWriteUpdate | 2 |
| other_or_hidden | idle | None | None | 2 |
| decision_api | idle | None | None | 1 |
| decision_api | active | LWLock | BufferContent | 1 |
| other_or_hidden | active | Timeout | VacuumDelay | 1 |
| other_or_hidden | idle in transaction | IO | XactSync | 1 |

Wallet estimated live rows: 570844 before, 576701 after. Shared-database counter deltas (not query attribution): xact_commit=105376; xact_rollback=258; blks_read=806; blks_hit=2.56511e+07; blk_read_time=136.587; blk_write_time=290.619; temp_files=0; temp_bytes=0; deadlocks=0.

### B2, run 2: 20261214-170424

Step `2026-12-14T17:04:24.714Z` – `2026-12-14T17:06:24.837Z`; 5,492 completed; 45.72 TPS; 0 errors. Trace `2026-12-14T17:04:25.287052908Z` – `2026-12-14T17:06:20.298911522Z` (23 intervals; 115.012 s).

Pool deltas: 58,113 empty acquisitions; 1166.940 summed seconds waiting after an empty acquire; 0 canceled acquisitions; 0 new connections.

| Operation | Calls | Errors | Mean ms | p95 bracket ms | Max ms | Total ms |
| --- | --- | --- | --- | --- | --- | --- |
| pool_acquire | 58409 | 0 | 19.983 | (20, 50] | 120.603 | 1167177.424 |
| risk_signal_read | 10519 | 0 | 11.190 | (20, 50] | 93.6 | 117707.839 |
| rule_execution_write | 68377 | 0 | 1.152 | (2, 5] | 21.009 | 78740.934 |
| tx_commit | 26298 | 0 | 2.051 | (5, 10] | 168.08 | 53935.521 |
| wallet_count_key | 10517 | 0 | 2.557 | (5, 10] | 24.369 | 26887.407 |
| tx_begin | 26296 | 0 | 1.001 | (2, 5] | 31.409 | 26325.762 |
| queue_job_write | 15783 | 0 | 1.355 | (2, 5] | 155.612 | 21393.420 |
| tx_set_timeout | 21037 | 0 | 0.930 | (2, 5] | 21.23 | 19574.453 |
| wallet_count_distinct | 5260 | 0 | 3.328 | (5, 10] | 27.467 | 17507.482 |
| profile_read | 10566 | 0 | 1.299 | (2, 5] | 19.296 | 13724.593 |
| other_read | 10554 | 0 | 1.012 | (2, 5] | 33.146 | 10684.771 |
| decision_write | 5259 | 0 | 2.012 | (5, 10] | 18.126 | 10580.040 |
| outbox_write | 10522 | 0 | 0.920 | (2, 5] | 18.968 | 9684.814 |
| training_exclusion_write | 5259 | 0 | 1.522 | (2, 5] | 16.539 | 8002.906 |
| wallet_sum | 5259 | 0 | 1.504 | (2, 5] | 14.329 | 7911.008 |
| risk_signal_write | 5261 | 0 | 1.320 | (2, 5] | 20.959 | 6946.521 |
| workflow_write | 5260 | 0 | 1.213 | (2, 5] | 18.519 | 6379.990 |
| anomaly_feature_log_batch | 5259 | 0 | 0.830 | (2, 5] | 12.869 | 4365.289 |
| write | 460 | 0 | 5.268 | (5, 10] | 25.204 | 2423.329 |
| other_sql | 1619 | 0 | 0.823 | (2, 5] | 12.06 | 1331.679 |
| scenario_metadata | 12 | 0 | 1.697 | (2, 5] | 4.372 | 20.363 |

Completed persistence leases used as the in-window per-decision denominator: 5,262. Measured checkout time: 452.910 s (98.45% of 4 connection slots × trace duration). Lease metrics are assigned at release and can straddle interval boundaries.

| First business path | Leases | Mean acquire ms | Mean hold ms | p95 hold bracket ms | Mean SQL ms/lease | Mean tx-control ms/lease | Driver calls/lease | Hold ms / persistence lease |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| decision_persistence | 5262 | 11.170 | 35.136 | (50, 100] | 33.650 | 5.626 | 25.308 | 35.136 |
| raw_aggregate | 21036 | 21.487 | 5.854 | (10, 20] | 5.825 | 3.339 | 4.000 | 23.402 |
| risk_signal_read | 10519 | 19.557 | 11.200 | (20, 50] | 11.190 | 0.000 | 1.000 | 22.389 |
| profile_read | 10566 | 21.903 | 1.309 | (2, 5] | 1.299 | 0.000 | 1.000 | 2.629 |
| other | 11014 | 19.899 | 1.200 | (2, 5] | 1.190 | 0.000 | 1.000 | 2.512 |
| scenario_metadata | 12 | 5.367 | 1.709 | (2, 5] | 1.697 | 0.000 | 1.000 | 0.004 |

PostgreSQL: 60 in-window samples; sampled blocked sessions — decision API: 0; other/hidden: 0. Counts below are session observations, not distinct sessions or elapsed wait duration.

| Client | State | Wait type | Wait event | Observations |
| --- | --- | --- | --- | --- |
| other_or_hidden | idle | Client | ClientRead | 2698 |
| decision_api | active | None | None | 93 |
| decision_api | idle in transaction | Client | ClientRead | 82 |
| other_or_hidden | idle in transaction | Client | ClientRead | 55 |
| decision_api | idle | Client | ClientRead | 43 |
| other_or_hidden | active | IO | XactSync | 35 |
| other_or_hidden | active | None | None | 30 |
| decision_api | active | IO | XactSync | 10 |
| other_or_hidden | active | Timeout | VacuumDelay | 5 |
| decision_api | idle | None | None | 4 |
| decision_api | idle in transaction | None | None | 2 |
| other_or_hidden | idle | None | None | 2 |
| decision_api | active | LWLock | BufferContent | 2 |
| decision_api | active | IO | ControlFileWriteUpdate | 2 |
| decision_api | active | Client | ClientRead | 1 |
| other_or_hidden | idle in transaction | None | None | 1 |
| decision_api | active | LWLock | MultiXactGen | 1 |
| other_or_hidden | active | Client | ClientRead | 1 |
| other_or_hidden | active | LWLock | MultiXactGen | 1 |

Wallet estimated live rows: 576701 before, 582193 after. Shared-database counter deltas (not query attribution): xact_commit=99952; xact_rollback=259; blks_read=21720; blks_hit=2.84843e+07; blk_read_time=763.799; blk_write_time=248.692; temp_files=0; temp_bytes=0; deadlocks=0.

### B2, run 3: 20261214-170653

Step `2026-12-14T17:06:53.360Z` – `2026-12-14T17:08:53.403Z`; 5,351 completed; 44.58 TPS; 0 errors. Trace `2026-12-14T17:06:55.286783084Z` – `2026-12-14T17:08:50.31105273Z` (23 intervals; 115.024 s).

Pool deltas: 56,421 empty acquisitions; 1190.418 summed seconds waiting after an empty acquire; 0 canceled acquisitions; 0 new connections.

| Operation | Calls | Errors | Mean ms | p95 bracket ms | Max ms | Total ms |
| --- | --- | --- | --- | --- | --- | --- |
| pool_acquire | 56669 | 0 | 21.011 | (20, 50] | 111.486 | 1190647.158 |
| risk_signal_read | 10202 | 0 | 11.463 | (20, 50] | 79.531 | 116941.280 |
| rule_execution_write | 66323 | 0 | 1.151 | (2, 5] | 25.97 | 76365.405 |
| tx_commit | 25504 | 0 | 2.088 | (5, 10] | 25.583 | 53262.418 |
| wallet_count_key | 10202 | 0 | 3.054 | (5, 10] | 25.595 | 31161.881 |
| tx_begin | 25505 | 0 | 1.032 | (2, 5] | 26.446 | 26332.755 |
| queue_job_write | 15303 | 0 | 1.385 | (2, 5] | 153.675 | 21197.304 |
| wallet_count_distinct | 5101 | 0 | 3.833 | (5, 10] | 25.905 | 19550.421 |
| tx_set_timeout | 20404 | 0 | 0.950 | (2, 5] | 22.183 | 19389.535 |
| profile_read | 10253 | 0 | 1.294 | (2, 5] | 27.325 | 13267.580 |
| other_read | 10237 | 0 | 1.008 | (2, 5] | 31.305 | 10320.089 |
| decision_write | 5101 | 0 | 2.015 | (5, 10] | 17.593 | 10277.679 |
| outbox_write | 10202 | 0 | 0.917 | (2, 5] | 14.959 | 9359.557 |
| wallet_sum | 5101 | 0 | 1.668 | (2, 5] | 18.535 | 8508.575 |
| training_exclusion_write | 5101 | 0 | 1.570 | (2, 5] | 22.675 | 8010.228 |
| risk_signal_write | 5101 | 0 | 1.302 | (2, 5] | 14.436 | 6640.138 |
| workflow_write | 5102 | 0 | 1.202 | (2, 5] | 16.039 | 6134.680 |
| anomaly_feature_log_batch | 5101 | 0 | 0.855 | (2, 5] | 14.513 | 4363.604 |
| write | 461 | 0 | 5.077 | (10, 20] | 20.386 | 2340.655 |
| other_sql | 1566 | 0 | 0.906 | (2, 5] | 11.403 | 1418.825 |
| scenario_metadata | 12 | 0 | 0.923 | (2, 5] | 2.202 | 11.075 |

Completed persistence leases used as the in-window per-decision denominator: 5,100. Measured checkout time: 453.207 s (98.50% of 4 connection slots × trace duration). Lease metrics are assigned at release and can straddle interval boundaries.

| First business path | Leases | Mean acquire ms | Mean hold ms | p95 hold bracket ms | Mean SQL ms/lease | Mean tx-control ms/lease | Driver calls/lease | Hold ms / persistence lease |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| decision_persistence | 5100 | 11.654 | 35.137 | (50, 100] | 33.668 | 5.487 | 25.307 | 35.137 |
| raw_aggregate | 20404 | 22.609 | 6.411 | (10, 20] | 6.382 | 3.480 | 4.000 | 25.651 |
| risk_signal_read | 10202 | 20.701 | 11.472 | (20, 50] | 11.463 | 0.000 | 1.000 | 22.948 |
| profile_read | 10253 | 23.188 | 1.304 | (2, 5] | 1.294 | 0.000 | 1.000 | 2.622 |
| other | 10698 | 20.649 | 1.194 | (2, 5] | 1.183 | 0.000 | 1.000 | 2.504 |
| scenario_metadata | 12 | 2.598 | 0.931 | (2, 5] | 0.923 | 0.000 | 1.000 | 0.002 |

PostgreSQL: 60 in-window samples; sampled blocked sessions — decision API: 0; other/hidden: 0. Counts below are session observations, not distinct sessions or elapsed wait duration.

| Client | State | Wait type | Wait event | Observations |
| --- | --- | --- | --- | --- |
| other_or_hidden | idle | Client | ClientRead | 2705 |
| decision_api | active | None | None | 105 |
| decision_api | idle in transaction | Client | ClientRead | 88 |
| other_or_hidden | idle in transaction | Client | ClientRead | 71 |
| decision_api | idle | Client | ClientRead | 32 |
| other_or_hidden | active | None | None | 21 |
| other_or_hidden | active | IO | XactSync | 18 |
| other_or_hidden | active | Timeout | VacuumDelay | 7 |
| decision_api | active | Client | ClientRead | 4 |
| other_or_hidden | active | Client | ClientRead | 4 |
| decision_api | active | IO | XactSync | 4 |
| other_or_hidden | idle | None | None | 3 |
| other_or_hidden | idle in transaction | None | None | 3 |
| decision_api | idle in transaction | None | None | 3 |
| other_or_hidden | active | LWLock | BufferContent | 1 |
| decision_api | idle | None | None | 1 |
| decision_api | active | IO | AuroraStorageLogAllocate | 1 |
| decision_api | active | LWLock | BufferContent | 1 |
| decision_api | active | LWLock | MultiXactGen | 1 |
| other_or_hidden | active | LWLock | MultiXactGen | 1 |

Wallet estimated live rows: 582193 before, 587507 after. Shared-database counter deltas (not query attribution): xact_commit=98401; xact_rollback=265; blks_read=19028; blks_hit=3.26474e+07; blk_read_time=762.794; blk_write_time=236.571; temp_files=0; temp_bytes=0; deadlocks=0.

### B2, run 4: 20261214-170922

Step `2026-12-14T17:09:22.130Z` – `2026-12-14T17:11:22.234Z`; 4,965 completed; 41.34 TPS; 0 errors. Trace `2026-12-14T17:09:25.286956847Z` – `2026-12-14T17:11:20.299280059Z` (23 intervals; 115.012 s).

Pool deltas: 52,352 empty acquisitions; 1202.198 summed seconds waiting after an empty acquire; 0 canceled acquisitions; 0 new connections.

| Operation | Calls | Errors | Mean ms | p95 bracket ms | Max ms | Total ms |
| --- | --- | --- | --- | --- | --- | --- |
| pool_acquire | 52564 | 0 | 22.875 | (50, 100] | 155.611 | 1202412.874 |
| risk_signal_read | 9454 | 0 | 12.486 | (20, 50] | 93.194 | 118044.745 |
| rule_execution_write | 61443 | 0 | 1.214 | (2, 5] | 45.278 | 74593.185 |
| tx_commit | 23634 | 0 | 2.281 | (5, 10] | 162.571 | 53917.893 |
| wallet_count_key | 9452 | 0 | 3.575 | (5, 10] | 28.744 | 33787.467 |
| tx_begin | 23634 | 0 | 1.107 | (2, 5] | 38.856 | 26154.178 |
| queue_job_write | 14181 | 0 | 1.447 | (2, 5] | 137.048 | 20518.015 |
| wallet_count_distinct | 4728 | 0 | 4.297 | (10, 20] | 26.534 | 20318.406 |
| tx_set_timeout | 18907 | 0 | 0.991 | (2, 5] | 14.297 | 18733.755 |
| profile_read | 9517 | 0 | 1.410 | (2, 5] | 35.517 | 13422.203 |
| other_read | 9486 | 0 | 1.083 | (2, 5] | 32.091 | 10271.290 |
| decision_write | 4727 | 0 | 2.124 | (5, 10] | 33.659 | 10038.802 |
| outbox_write | 9454 | 0 | 1.000 | (2, 5] | 14.443 | 9449.940 |
| wallet_sum | 4727 | 0 | 1.822 | (5, 10] | 18.969 | 8613.164 |
| training_exclusion_write | 4727 | 0 | 1.632 | (2, 5] | 16.614 | 7714.920 |
| risk_signal_write | 4727 | 0 | 1.320 | (2, 5] | 18.204 | 6240.107 |
| workflow_write | 4726 | 0 | 1.235 | (2, 5] | 14.629 | 5838.588 |
| anomaly_feature_log_batch | 4727 | 0 | 0.890 | (2, 5] | 10.396 | 4205.212 |
| write | 460 | 0 | 5.548 | (10, 20] | 30.831 | 2552.068 |
| other_sql | 1541 | 0 | 0.933 | (2, 5] | 14.143 | 1438.183 |
| scenario_metadata | 12 | 0 | 0.987 | (2, 5] | 2.724 | 11.841 |

Completed persistence leases used as the in-window per-decision denominator: 4,727. Measured checkout time: 453.659 s (98.61% of 4 connection slots × trace duration). Lease metrics are assigned at release and can straddle interval boundaries.

| First business path | Leases | Mean acquire ms | Mean hold ms | p95 hold bracket ms | Mean SQL ms/lease | Mean tx-control ms/lease | Driver calls/lease | Hold ms / persistence lease |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| decision_persistence | 4727 | 12.825 | 36.994 | (50, 100] | 35.516 | 5.892 | 25.326 | 36.994 |
| raw_aggregate | 18907 | 24.640 | 7.098 | (10, 20] | 7.070 | 3.753 | 4.000 | 28.392 |
| risk_signal_read | 9454 | 22.422 | 12.495 | (20, 50] | 12.486 | 0.000 | 1.000 | 24.991 |
| profile_read | 9517 | 25.284 | 1.420 | (2, 5] | 1.410 | 0.000 | 1.000 | 2.859 |
| other | 9946 | 22.439 | 1.299 | (2, 5] | 1.289 | 0.000 | 1.000 | 2.734 |
| scenario_metadata | 12 | 3.504 | 0.994 | (2, 5] | 0.987 | 0.000 | 1.000 | 0.003 |

PostgreSQL: 60 in-window samples; sampled blocked sessions — decision API: 0; other/hidden: 1. Counts below are session observations, not distinct sessions or elapsed wait duration.

| Client | State | Wait type | Wait event | Observations |
| --- | --- | --- | --- | --- |
| other_or_hidden | idle | Client | ClientRead | 2654 |
| decision_api | active | None | None | 89 |
| decision_api | idle in transaction | Client | ClientRead | 85 |
| other_or_hidden | idle in transaction | Client | ClientRead | 75 |
| decision_api | idle | Client | ClientRead | 43 |
| other_or_hidden | active | None | None | 25 |
| other_or_hidden | active | IO | XactSync | 19 |
| decision_api | active | IO | XactSync | 10 |
| decision_api | idle in transaction | None | None | 6 |
| decision_api | active | Client | ClientRead | 2 |
| other_or_hidden | idle | None | None | 2 |
| other_or_hidden | active | Timeout | VacuumDelay | 2 |
| decision_api | active | IO | ControlFileWriteUpdate | 2 |
| decision_api | idle | None | None | 2 |
| other_or_hidden | active | IO | DataFileRead | 2 |
| other_or_hidden | idle in transaction | None | None | 2 |
| decision_api | active | LWLock | BufferContent | 1 |
| other_or_hidden | active | Client | ClientRead | 1 |
| other_or_hidden | idle | IO | XactSync | 1 |
| other_or_hidden | active | IO | DataFilePrefetch | 1 |
| other_or_hidden | active | IO | AuroraStorageLogAllocate | 1 |
| other_or_hidden | active | Lock | Transactionid | 1 |

Wallet estimated live rows: 587507 before, 592458 after. Shared-database counter deltas (not query attribution): xact_commit=92795; xact_rollback=260; blks_read=249543; blks_hit=3.55779e+07; blk_read_time=7812.9; blk_write_time=239.747; temp_files=1; temp_bytes=2.85409e+07; deadlocks=0.

## C. All 51 PostgreSQL latency-curve points

Wallet anchor `2026-12-14T17:11:22.067000+00:00`; risk anchor `2026-12-15T09:54:29.665254+00:00`. Three sequential `EXPLAIN ANALYZE` executions per point (500 ms statement budget); no cache flush. Counts were sampled after timing, in separate snapshots. Buffers and scan fields below are from trial 1; plan expressions and sample values are excluded.

| Query | Sample | Minutes | Matched rows | Distinct keys | Scan rows | Filtered rows | Loops | Heap fetches | Shared hits | Shared reads | Temp written | Index | 3 trial ms | Median ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| key_count | sample-1 | 15 | 2420 | — | 2420 | 0 | 1 | 2420 | 1803 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.922/1.875/1.869 | 1.875 |
| key_count | sample-1 | 30 | 3359 | — | 3359 | 0 | 1 | 2534 | 1910 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.102/2.119/2.086 | 2.102 |
| key_count | sample-1 | 60 | 3408 | — | 3408 | 0 | 1 | 2542 | 1914 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.129/2.099/2.111 | 2.111 |
| key_count | sample-2 | 15 | 2404 | — | 2404 | 0 | 1 | 2404 | 1812 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.851/1.867/1.895 | 1.867 |
| key_count | sample-2 | 30 | 3334 | — | 3334 | 0 | 1 | 2520 | 1923 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.075/2.084/2.092 | 2.084 |
| key_count | sample-2 | 60 | 3378 | — | 3378 | 0 | 1 | 2527 | 1928 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.111/2.510/2.076 | 2.111 |
| key_count | sample-3 | 15 | 2426 | — | 2426 | 0 | 1 | 2426 | 1797 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.887/1.879/2.139 | 1.887 |
| key_count | sample-3 | 30 | 3271 | — | 3271 | 0 | 1 | 2530 | 1892 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.083/2.065/2.044 | 2.065 |
| key_count | sample-3 | 60 | 3332 | — | 3332 | 0 | 1 | 2534 | 1896 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.108/2.101/2.103 | 2.103 |
| merchant_count | sample-1 | 1440 | 38718 | — | 38718 | 0 | 1 | 2632 | 2557 | 0 | 0 | idx_wallet_transactions_11d4e823 | 6.979/6.903/6.898 | 6.903 |
| merchant_count | sample-1 | 10080 | 45966 | — | 45966 | 0 | 1 | 2632 | 2665 | 0 | 0 | idx_wallet_transactions_11d4e823 | 7.777/7.723/7.786 | 7.777 |
| merchant_count | sample-1 | 20160 | 53308 | — | 53308 | 0 | 1 | 2632 | 2679 | 100 | 0 | idx_wallet_transactions_11d4e823 | 18.497/8.796/8.718 | 8.796 |
| merchant_count | sample-2 | 1440 | 38998 | — | 38998 | 0 | 1 | 2627 | 2567 | 0 | 0 | idx_wallet_transactions_11d4e823 | 7.054/7.017/7.019 | 7.019 |
| merchant_count | sample-2 | 10080 | 46473 | — | 46473 | 0 | 1 | 2627 | 2667 | 9 | 0 | idx_wallet_transactions_11d4e823 | 13.162/7.875/7.862 | 7.875 |
| merchant_count | sample-2 | 20160 | 54152 | — | 54152 | 0 | 1 | 2627 | 2676 | 116 | 0 | idx_wallet_transactions_11d4e823 | 27.378/8.953/8.941 | 8.953 |
| merchant_count | sample-3 | 1440 | 38687 | — | 38687 | 0 | 1 | 2640 | 2549 | 0 | 0 | idx_wallet_transactions_11d4e823 | 6.979/6.937/6.976 | 6.976 |
| merchant_count | sample-3 | 10080 | 45007 | — | 45007 | 0 | 1 | 2640 | 2643 | 0 | 0 | idx_wallet_transactions_11d4e823 | 7.617/7.755/7.667 | 7.667 |
| merchant_count | sample-3 | 20160 | 50862 | — | 50862 | 0 | 1 | 2640 | 2656 | 81 | 0 | idx_wallet_transactions_11d4e823 | 18.010/8.558/8.908 | 8.908 |
| distinct_key_by_ip | sample-1 | 15 | 2420 | 1 | 2420 | 0 | 1 | 2420 | 1788 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.106/2.131/2.142 | 2.131 |
| distinct_key_by_ip | sample-1 | 30 | 3359 | 1 | 3359 | 0 | 1 | 2534 | 1888 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.373/2.371/2.400 | 2.373 |
| distinct_key_by_ip | sample-1 | 60 | 3408 | 1 | 3408 | 0 | 1 | 2542 | 1890 | 0 | 0 | idx_wallet_transactions_097f28f1 | 3.076/2.493/2.403 | 2.493 |
| distinct_key_by_ip | sample-2 | 15 | 2404 | 1 | 2404 | 0 | 1 | 2404 | 1797 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.087/2.073/2.110 | 2.087 |
| distinct_key_by_ip | sample-2 | 30 | 3334 | 1 | 3334 | 0 | 1 | 2520 | 1899 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.401/2.347/2.352 | 2.352 |
| distinct_key_by_ip | sample-2 | 60 | 3378 | 1 | 3378 | 0 | 1 | 2527 | 1903 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.383/2.411/2.360 | 2.383 |
| distinct_key_by_ip | sample-3 | 15 | 2426 | 1 | 2426 | 0 | 1 | 2426 | 1780 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.080/2.091/2.087 | 2.087 |
| distinct_key_by_ip | sample-3 | 30 | 3271 | 1 | 3271 | 0 | 1 | 2530 | 1867 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.356/2.375/2.971 | 2.375 |
| distinct_key_by_ip | sample-3 | 60 | 3332 | 1 | 3332 | 0 | 1 | 2534 | 1871 | 0 | 0 | idx_wallet_transactions_097f28f1 | 2.385/2.656/2.395 | 2.395 |
| merchant_payout_sum | sample-1 | 15 | 498 | — | 498 | 0 | 1 | 498 | 424 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.661/0.665/0.671 | 0.665 |
| merchant_payout_sum | sample-1 | 30 | 672 | — | 672 | 0 | 1 | 519 | 445 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.734/0.734/0.708 | 0.734 |
| merchant_payout_sum | sample-1 | 60 | 676 | — | 676 | 0 | 1 | 520 | 446 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.699/0.716/0.713 | 0.713 |
| merchant_payout_sum | sample-2 | 15 | 461 | — | 461 | 0 | 1 | 461 | 397 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.693/0.651/0.645 | 0.651 |
| merchant_payout_sum | sample-2 | 30 | 653 | — | 653 | 0 | 1 | 487 | 425 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.737/0.726/0.711 | 0.726 |
| merchant_payout_sum | sample-2 | 60 | 663 | — | 663 | 0 | 1 | 488 | 426 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.697/0.738/0.721 | 0.721 |
| merchant_payout_sum | sample-3 | 15 | 517 | — | 517 | 0 | 1 | 517 | 439 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.677/0.691/0.696 | 0.691 |
| merchant_payout_sum | sample-3 | 30 | 707 | — | 707 | 0 | 1 | 542 | 464 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.743/0.736/0.747 | 0.743 |
| merchant_payout_sum | sample-3 | 60 | 717 | — | 717 | 0 | 1 | 542 | 464 | 0 | 0 | idx_wallet_transactions_14cfe06a | 0.744/0.737/0.732 | 0.737 |
| trivial_debit_count | sample-1 | 5 | 0 | — | 0 | 1043 | 1 | 1043 | 749 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 0.840/0.853/0.842 | 0.842 |
| trivial_debit_count | sample-1 | 15 | 0 | — | 0 | 2420 | 1 | 2420 | 1803 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.789/1.771/1.792 | 1.789 |
| trivial_debit_count | sample-1 | 30 | 0 | — | 0 | 3359 | 1 | 2534 | 1910 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 2.013/1.993/2.018 | 2.013 |
| trivial_debit_count | sample-2 | 5 | 0 | — | 0 | 1039 | 1 | 1039 | 787 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 0.833/0.846/0.847 | 0.846 |
| trivial_debit_count | sample-2 | 15 | 0 | — | 0 | 2404 | 1 | 2404 | 1812 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.750/1.748/1.769 | 1.750 |
| trivial_debit_count | sample-2 | 30 | 0 | — | 0 | 3334 | 1 | 2520 | 1923 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.969/2.131/1.987 | 1.987 |
| trivial_debit_count | sample-3 | 5 | 0 | — | 0 | 1033 | 1 | 1033 | 779 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 0.877/0.844/0.858 | 0.858 |
| trivial_debit_count | sample-3 | 15 | 0 | — | 0 | 2426 | 1 | 2426 | 1797 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.776/1.771/1.795 | 1.776 |
| trivial_debit_count | sample-3 | 30 | 0 | — | 0 | 3271 | 1 | 2530 | 1892 | 0 | 0 | idx_wallet_transactions_c6fd1ab3 | 1.946/1.931/1.942 | 1.942 |
| risk_api_key | sample-1 | — | 26728 | — | 26728 | 0 | 1 | 3490 | 3414 | 0 | 0 | risk_signals_subject_expiry_idx | 10.089/9.962/9.980 | 9.980 |
| risk_api_key | sample-2 | — | 29969 | — | 29969 | 0 | 1 | 4389 | 4251 | 0 | 0 | risk_signals_subject_expiry_idx | 13.528/11.280/11.378 | 11.378 |
| risk_api_key | sample-3 | — | 29665 | — | 29665 | 0 | 1 | 4421 | 4293 | 0 | 0 | risk_signals_subject_expiry_idx | 11.315/11.275/11.280 | 11.280 |
| risk_wallet | sample-1 | — | 78 | — | 78 | 0 | 1 | 12 | 23 | 0 | 0 | risk_signals_subject_expiry_idx | 0.212/0.191/0.197 | 0.197 |
| risk_wallet | sample-2 | — | 70 | — | 70 | 0 | 1 | 11 | 19 | 0 | 0 | risk_signals_subject_expiry_idx | 0.198/0.190/0.194 | 0.194 |
| risk_wallet | sample-3 | — | 95 | — | 95 | 0 | 1 | 11 | 21 | 0 | 0 | risk_signals_subject_expiry_idx | 0.229/0.203/0.208 | 0.208 |

## D. Deployed index inventory and rollup definitions from the probe

| Relation | Index | Method | Keys | INCLUDE | Valid / ready | Partial | Size bytes | Cumulative idx_scan |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| risk_signals | risk_signals_expiry_idx | btree | expires_at | — | True / True | False | 13950976 | 27905 |
| risk_signals | risk_signals_pkey | btree | tenant_id, id | — | True / True | False | 44793856 | 840 |
| risk_signals | risk_signals_source_uidx | btree | tenant_id, source_decision_id, source_workflow_action_id | — | True / True | False | 60776448 | 716884 |
| risk_signals | risk_signals_subject_expiry_idx | btree | tenant_id, subject_type, subject_value, expires_at | signal_name, weight | True / True | False | 105054208 | 824439 |
| rollup_buckets | rollup_buckets_changed_idx | btree | tenant_id, definition_id, resolution, last_changed_at | — | True / True | False | 1802240 | 1567 |
| rollup_buckets | rollup_buckets_pkey | btree | tenant_id, definition_id, resolution, group_value, bucket_start, partition_value | — | True / True | False | 12124160 | 787942 |
| rollup_deltas | idx_rollup_deltas_drain | btree | tenant_id, definition_id, id | — | True / True | False | 6676480 | 160654 |
| rollup_deltas | idx_rollup_deltas_query_covering | btree | tenant_id, definition_id, group_value, event_time | d_rows, d_value_count, d_value_sum, xid | True / True | False | 15294464 | 2264 |
| rollup_deltas | rollup_deltas_pkey | btree | tenant_id, id | — | True / True | False | 3022848 | 832 |
| rollup_deltas | rollup_deltas_unattributed_idx | btree | tenant_id, definition_id | — | True / True | True | 8192 | 6 |
| rollup_deltas | rollup_deltas_urgent_idx | btree | tenant_id, definition_id, id | — | True / True | True | 319488 | 35590 |
| wallet_transactions | idx_wallet_transactions_097f28f1 | btree | source_ip, created_at | key_id | True / True | False | 60465152 | 412953 |
| wallet_transactions | idx_wallet_transactions_11d4e823 | btree | merchant_id, created_at | object_id | True / True | False | 78790656 | 20148 |
| wallet_transactions | idx_wallet_transactions_14cfe06a | btree | merchant_id, txn_type, created_at | amount | True / True | False | 61038592 | 404504 |
| wallet_transactions | idx_wallet_transactions_c6fd1ab3 | btree | key_id, created_at | amount, object_id | True / True | False | 97779712 | 835845 |
| wallet_transactions | uniq_wallet_transactions_e3972534 | btree | object_id | — | True / True | False | 37937152 | 955054 |
| wallet_transactions | wallet_transactions_pkey | btree | id | — | True / True | False | 23666688 | 0 |

| Group | Time | Value | Purpose | Partition | Status |
| --- | --- | --- | --- | --- | --- |
| key_id | created_at | amount | profile | txn_type | ready |
| merchant_category | created_at | amount | profile | — | ready |
| merchant_id | created_at | amount | profile | — | ready |

## E. Source integrity and scope

| Local source artifact | SHA-256 |
| --- | --- |
| fraud-ec2-evidence.SuPMP7 | b786ecd05b12f3b5fb66944dba5cf9565bb2b5b24733e1ed7612d3d7f6471742 |
| fraud-db-campaign.u29n5g.tar.gz | aa4b98ebb9c08a425d8712732aeffe02833a7edf3df7a2ee4315cc65df85d5f2 |
| fraud-db-campaign.EhLvwx.tar.gz | c98010f700c05720ca355d32bc05cc819b87c3e2e2ca3d36f53e2d39f1c505bf |
| fraud-wallet-plans.ivt_g1bd.json | 6b76aef90ae856429ed9f44c22ecffd3fab9ad4060e922cf69e59c76b2786f05 |
| last-4-runs/20261214-105422/summary.json | 54503acdd9430dbb0db40678c9bd033e198c701ccd45d65e3940f75a08bc105a |
| last-4-runs/20261214-111626/summary.json | ee5f66b79eee32c78f85e117cbfebb98e33edd6e44ecf7767b426313fff70e35 |
| last-4-runs/20261214-113840/summary.json | 7f86053ef675995fb7ff77754e9cf1cd26abea2698b7a62b03697b8b8a6ac3ff |
| last-4-runs/20261214-120053/summary.json | 94f376aee780eab1c6741216af8e73ab5519deb4ac59537283ec2c59bea22be1 |

Counts verified: 36 original steps, six instrumented steps, 51 query points and 153 server-side execution trials. Companion report cites source code for behavior the artifacts do not measure.
