# Statistical Intelligence Benchmark — phase0_batch_ingest

- Generated: `2026-12-03T06:27:00.596113+00:00`
- Git: `7bce5f5eb1f86f855c264ea8183bd36c7a69310d` (uncommitted files under service dirs in the working tree: 27); service build label: `HEAD eca53cf via git archive (clean, not working tree); go build; local processes`
- Auth: `token_command`; hot-path principal `client`
- Database: `si_phase0_disposable` — PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`, size `1144 MB`, `max_connections=300`, `shared_buffers=256MB`
- Tenant table rows at start: `100000`; feature flags: `{}`
- Client: `macOS-26.6.2-arm64-arm-64bit-Mach-O`, 10 CPUs, Python `3.14.3`
- Added-latency budget: p99 ≤ `5.0` ms (default_not_agreed)

## Batch ingest

| Concurrency | Batch size | Rows accepted | Errors | Rows/s | Batch p50 | Batch p95 | Batch p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 500 | 200000 | 0 | 2280.80 | 205.01 | 291.01 | 367.74 |
| 4 | 500 | 200000 | 0 | 3332.00 | 591.12 | 706.16 | 794.97 |
| 50 | 500 | 92000 | 216 | 575.70 | 3040.10 | 29576.70 | 29930.51 |
| 200 | 500 | 25000 | 350 | 413.50 | 1961.48 | 3026.12 | 3052.36 |

## EXPLAIN (ANALYZE, BUFFERS)

| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |
| :--- | :--- | :--- | :--- | ---: | ---: | ---: |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Bitmap Heap Scan → Bitmap Index Scan | 1.00 | 274 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Bitmap Heap Scan → Bitmap Index Scan | 0.07 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Bitmap Heap Scan → Bitmap Index Scan | 0.17 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Bitmap Heap Scan → Bitmap Index Scan | 0.08 | 8 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.04 | 1 | 1 |
| after_seed | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 23.64 | 157 | 433 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.12 | 7 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.07 | 7 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.31 | 11 | 2 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.43 | 14 | 13 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.06 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.10 | 4 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.07 | 4 | 0 |
| after_workloads | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.07 | 0 | 2 |
| after_workloads | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.07 | 2 | 1 |
| after_workloads | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.07 | 0 | 3 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.06 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.06 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |

## Warnings

- batch_ingest level 50: 216 errors
- batch_ingest level 200: 350 errors

