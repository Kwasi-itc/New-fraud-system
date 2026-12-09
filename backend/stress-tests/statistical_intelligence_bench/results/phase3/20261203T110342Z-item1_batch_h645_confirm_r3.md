# Statistical Intelligence Benchmark — item1_batch_h645_confirm_r3

- Generated: `2026-12-03T11:03:42.676841+00:00`
- Git: `645eac4d6f66a56b9dd8268dac70f9a6c210ee2f` (uncommitted files under service dirs in the working tree: 0); service build label: `h645 645eac4 via git archive (clean); go build; local processes; fresh stack; Phase 0 settings`
- Auth: `token_command`; hot-path principal `client`
- Database: `si_bench_h645_disposable` — PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`, size `3165 MB`, `max_connections=300`, `shared_buffers=256MB`
- Tenant table rows at start: `100000`; feature flags: `{}`
- Client: `macOS-26.6.2-arm64-arm-64bit-Mach-O`, 10 CPUs, Python `3.14.3`
- Added-latency budget: p99 ≤ `5.0` ms (default_not_agreed)

## Batch ingest

| Concurrency | Batch size | Rows accepted | Errors | Rows/s | Batch p50 | Batch p95 | Batch p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 500 | 200000 | 0 | 2018.90 | 238.89 | 317.14 | 365.93 |
| 4 | 500 | 200000 | 0 | 4181.60 | 468.39 | 554.06 | 616.86 |

## EXPLAIN (ANALYZE, BUFFERS)

| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |
| :--- | :--- | :--- | :--- | ---: | ---: | ---: |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 1.15 | 172 | 1 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.12 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.12 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.07 | 8 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.06 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.08 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.06 | 0 | 2 |
| after_seed | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.09 | 2 | 2 |
| after_seed | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.05 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.04 | 4 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Bitmap Heap Scan → Bitmap Index Scan | 152.22 | 895 | 10179 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.21 | 18 | 1 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.14 | 12 | 1 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 1.10 | 125 | 5 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 1.67 | 383 | 10 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.08 | 5 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.07 | 7 | 0 |
| after_workloads | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.06 | 0 | 2 |
| after_workloads | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.08 | 2 | 2 |
| after_workloads | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.08 | 0 | 4 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.05 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.05 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |

