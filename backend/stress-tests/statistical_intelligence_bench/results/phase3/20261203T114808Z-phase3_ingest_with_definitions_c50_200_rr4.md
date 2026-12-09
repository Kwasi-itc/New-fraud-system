# Statistical Intelligence Benchmark — phase3_ingest_with_definitions_c50_200_rr4

- Generated: `2026-12-03T11:48:08.499905+00:00`
- Git: `645eac4d6f66a56b9dd8268dac70f9a6c210ee2f` (uncommitted files under service dirs in the working tree: 32); service build label: `h645 645eac4 via git archive (clean); go build; local processes; ENABLE_ROLLUP_AGGREGATES=true PROFILE_REFRESH_INTERVAL=30s`
- Auth: `token_command`; hot-path principal `client`
- Database: `si_bench_h645_disposable` — PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`, size `1450 MB`, `max_connections=300`, `shared_buffers=256MB`
- Tenant table rows at start: `100000`; feature flags: `{'ENABLE_ROLLUP_AGGREGATES': 'true', 'PROFILE_REFRESH_INTERVAL': '30s'}`
- Client: `macOS-26.6.2-arm64-arm-64bit-Mach-O`, 10 CPUs, Python `3.14.3`
- Added-latency budget: p99 ≤ `5.0` ms (default_not_agreed)

## Batch ingest

| Concurrency | Batch size | Rows accepted | Errors | Rows/s | Batch p50 | Batch p95 | Batch p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 50 | 500 | 200000 | 0 | 5352.40 | 4828.46 | 5975.63 | 6086.09 |
| 200 | 500 | 200000 | 0 | 4850.80 | 19219.04 | 20705.87 | 21135.48 |

Worker backlog after each level (rollup deltas not yet applied, dirty profile entities not yet refreshed):

| Concurrency | Initial backlog | Drained | Seconds to drain |
| ---: | :--- | :--- | ---: |
| 50 | `{'rollup_deltas': 200000, 'profile_dirty_entities': 0}` | True | 99.00 |
| 200 | `{'rollup_deltas': 15000, 'profile_dirty_entities': 0}` | True | 24.20 |

## EXPLAIN (ANALYZE, BUFFERS)

| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |
| :--- | :--- | :--- | :--- | ---: | ---: | ---: |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 0.17 | 9 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.08 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.07 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.09 | 7 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.07 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.07 | 2 | 1 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.07 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.06 | 0 | 2 |
| after_seed | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_seed | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_1 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.14 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_1001 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.10 | 9 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_2000 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.13 | 9 | 0 |
| after_seed | `stat_entity_profile_row` | attacker_ip | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.10 | 7 | 0 |
| after_seed | `stat_profile_definition` | key_rank_1 | Nested Loop → Index Scan → Index Scan | 0.05 | 4 | 0 |
| after_seed | `stat_profile_definition` | key_rank_1001 | Nested Loop → Index Scan → Index Scan | 0.04 | 4 | 0 |
| after_seed | `stat_profile_definition` | key_rank_2000 | Nested Loop → Index Scan → Index Scan | 0.05 | 4 | 0 |
| after_seed | `stat_profile_definition` | attacker_ip | Nested Loop → Index Scan → Index Scan | 0.04 | 4 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_1 | Nested Loop → Nested Loop → Nested Loop → Result | 0.50 | 10 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_1001 | Nested Loop → Nested Loop → Nested Loop → Result | 0.11 | 10 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_2000 | Nested Loop → Nested Loop → Nested Loop → Result | 0.13 | 10 | 0 |
| after_seed | `stat_seen_value_observation` | attacker_ip | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 10 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 20.72 | 572 | 1858 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1001 | Aggregate → Sort → Index Only Scan | 0.10 | 8 | 1 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_2000 | Aggregate → Sort → Index Only Scan | 0.07 | 6 | 1 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.40 | 42 | 4 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.48 | 115 | 10 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1001 | Aggregate → Index Only Scan | 0.06 | 4 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_2000 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.06 | 3 | 1 |
| after_workloads | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.04 | 0 | 2 |
| after_workloads | `list_membership_key` | key_rank_1001 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_2000 | Result → Index Only Scan | 0.06 | 2 | 1 |
| after_workloads | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1 | Result → Index Only Scan | 0.06 | 0 | 3 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_1001 | Result → Index Only Scan | 0.04 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | key_rank_2000 | Result → Index Only Scan | 0.04 | 1 | 1 |
| after_workloads | `tier1_ip_flag_point_read` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_1 | Nested Loop → Nested Loop → Index Scan → Bitmap Heap Scan | 0.09 | 6 | 1 |
| after_workloads | `stat_entity_profile_row` | key_rank_1001 | Nested Loop → Nested Loop → Index Scan → Bitmap Heap Scan | 0.07 | 7 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_2000 | Nested Loop → Nested Loop → Index Scan → Bitmap Heap Scan | 0.07 | 7 | 0 |
| after_workloads | `stat_entity_profile_row` | attacker_ip | Nested Loop → Nested Loop → Index Scan → Bitmap Heap Scan | 0.06 | 7 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_1 | Nested Loop → Index Scan → Index Scan | 0.05 | 3 | 1 |
| after_workloads | `stat_profile_definition` | key_rank_1001 | Nested Loop → Index Scan → Index Scan | 0.04 | 4 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_2000 | Nested Loop → Index Scan → Index Scan | 0.04 | 4 | 0 |
| after_workloads | `stat_profile_definition` | attacker_ip | Nested Loop → Index Scan → Index Scan | 0.04 | 4 | 0 |
| after_workloads | `stat_seen_value_observation` | key_rank_1 | Nested Loop → Nested Loop → Nested Loop → Result | 0.08 | 10 | 0 |
| after_workloads | `stat_seen_value_observation` | key_rank_1001 | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 9 | 1 |
| after_workloads | `stat_seen_value_observation` | key_rank_2000 | Nested Loop → Nested Loop → Nested Loop → Result | 0.18 | 8 | 2 |
| after_workloads | `stat_seen_value_observation` | attacker_ip | Nested Loop → Nested Loop → Nested Loop → Result | 0.18 | 10 | 0 |

