# Statistical Intelligence Benchmark — item1_batch_h645_confirm_r1

- Generated: `2026-12-03T10:58:46.412157+00:00`
- Git: `645eac4d6f66a56b9dd8268dac70f9a6c210ee2f` (uncommitted files under service dirs in the working tree: 0); service build label: `h645 645eac4 via git archive (clean); go build; local processes; fresh stack; Phase 0 settings`
- Auth: `token_command`; hot-path principal `client`
- Database: `si_bench_h645_disposable` — PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`, size `968 MB`, `max_connections=300`, `shared_buffers=256MB`
- Tenant table rows at start: `100000`; feature flags: `{}`
- Client: `macOS-26.6.2-arm64-arm-64bit-Mach-O`, 10 CPUs, Python `3.14.3`
- Added-latency budget: p99 ≤ `5.0` ms (default_not_agreed)

## Batch ingest

| Concurrency | Batch size | Rows accepted | Errors | Rows/s | Batch p50 | Batch p95 | Batch p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 50 | 500 | 200000 | 0 | 8528.00 | 2939.24 | 3138.68 | 3208.44 |
| 200 | 500 | 200000 | 0 | 7575.90 | 12603.84 | 13294.85 | 13587.43 |

## EXPLAIN (ANALYZE, BUFFERS)

| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |
| :--- | :--- | :--- | :--- | ---: | ---: | ---: |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 0.56 | 174 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.04 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.05 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.07 | 8 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.03 | 0 | 2 |
| after_seed | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.05 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.03 | 3 | 0 |
| after_seed | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.02 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 14.20 | 765 | 276 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.07 | 7 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.10 | 7 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.33 | 17 | 1 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.37 | 41 | 8 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.06 | 4 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.05 | 4 | 0 |
| after_workloads | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.06 | 0 | 2 |
| after_workloads | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.05 | 2 | 1 |
| after_workloads | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.07 | 0 | 3 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.04 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.04 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |

