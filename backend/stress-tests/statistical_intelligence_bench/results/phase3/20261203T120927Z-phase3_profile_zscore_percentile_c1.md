# Statistical Intelligence Benchmark — phase3_profile_zscore_percentile_c1

- Generated: `2026-12-03T12:09:27.492627+00:00`
- Git: `645eac4d6f66a56b9dd8268dac70f9a6c210ee2f` (uncommitted files under service dirs in the working tree: 41); service build label: `h645 645eac4 via git archive (clean); go build; local processes; ENABLE_ROLLUP_AGGREGATES=true PROFILE_REFRESH_INTERVAL=30s`
- Auth: `token_command`; hot-path principal `client`
- Database: `si_bench_h645_disposable` — PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`, size `1514 MB`, `max_connections=300`, `shared_buffers=256MB`
- Tenant table rows at start: `200000`; feature flags: `{'ENABLE_ROLLUP_AGGREGATES': 'true', 'PROFILE_REFRESH_INTERVAL': '30s'}`
- Client: `macOS-26.6.2-arm64-arm-64bit-Mach-O`, 10 CPUs, Python `3.14.3`
- Added-latency budget: p99 ≤ `5.0` ms (default_not_agreed)

## Tier-1 point read comparison — variant `phase3_profile_zscore_percentile`

| Concurrency | Baseline p99 | Candidate p99 | Δp50 | Δp95 | Δp99 | Δp99 interval | Verdict |
| ---: | ---: | ---: | ---: | ---: | ---: | :--- | :--- |
| 1 | 18.19 | 15.13 | 0.63 | 0.57 | -3.06 | [-5.59, -1.11] | `within_budget` |

## EXPLAIN (ANALYZE, BUFFERS)

| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |
| :--- | :--- | :--- | :--- | ---: | ---: | ---: |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 0.95 | 151 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_2501 | Aggregate → Sort → Index Only Scan | 0.06 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_5000 | Aggregate → Sort → Index Only Scan | 0.05 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.06 | 8 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_2501 | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_5000 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_seed | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.05 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_2501 | Result → Index Only Scan | 0.02 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_5000 | Result → Index Only Scan | 0.05 | 3 | 0 |
| after_seed | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.02 | 2 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_1 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.08 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_2501 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.08 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_5000 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.07 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | attacker_ip | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.06 | 7 | 0 |
| after_seed | `stat_profile_definition` | key_rank_1 | Nested Loop → Seq Scan → Index Scan | 0.03 | 3 | 0 |
| after_seed | `stat_profile_definition` | key_rank_2501 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_seed | `stat_profile_definition` | key_rank_5000 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_seed | `stat_profile_definition` | attacker_ip | Nested Loop → Seq Scan → Index Scan | 0.05 | 3 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_1 | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 12 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_2501 | Nested Loop → Nested Loop → Nested Loop → Result | 0.11 | 12 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_5000 | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 12 | 0 |
| after_seed | `stat_seen_value_observation` | attacker_ip | Nested Loop → Nested Loop → Nested Loop → Result | 0.09 | 12 | 0 |
| after_seed | `risk_signal_active_summary_ip` | key_rank_1 | Limit → Aggregate → Sort → Index Only Scan | 0.06 | 8 | 0 |
| after_seed | `risk_signal_active_summary_ip` | key_rank_2501 | Limit → Aggregate → Sort → Index Only Scan | 0.06 | 8 | 0 |
| after_seed | `risk_signal_active_summary_ip` | key_rank_5000 | Limit → Aggregate → Sort → Index Only Scan | 0.05 | 6 | 0 |
| after_seed | `risk_signal_active_summary_ip` | attacker_ip | Limit → Aggregate → Sort → Index Only Scan | 0.06 | 6 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 0.56 | 151 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_2501 | Aggregate → Sort → Index Only Scan | 0.10 | 6 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_5000 | Aggregate → Sort → Index Only Scan | 0.10 | 6 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.06 | 8 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_2501 | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_5000 | Aggregate → Index Only Scan | 0.06 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_workloads | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_2501 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_5000 | Result → Index Only Scan | 0.05 | 2 | 1 |
| after_workloads | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_1 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.09 | 7 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_2501 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.08 | 7 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_5000 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.08 | 7 | 0 |
| after_workloads | `stat_entity_profile_row` | attacker_ip | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.07 | 7 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_1 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_2501 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_5000 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_profile_definition` | attacker_ip | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_seen_value_observation` | key_rank_1 | Nested Loop → Nested Loop → Nested Loop → Result | 0.14 | 10 | 2 |
| after_workloads | `stat_seen_value_observation` | key_rank_2501 | Nested Loop → Nested Loop → Nested Loop → Result | 0.13 | 8 | 4 |
| after_workloads | `stat_seen_value_observation` | key_rank_5000 | Nested Loop → Nested Loop → Nested Loop → Result | 0.17 | 7 | 5 |
| after_workloads | `stat_seen_value_observation` | attacker_ip | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 11 | 1 |
| after_workloads | `risk_signal_active_summary_ip` | key_rank_1 | Limit → Aggregate → Sort → Index Only Scan | 0.09 | 7 | 1 |
| after_workloads | `risk_signal_active_summary_ip` | key_rank_2501 | Limit → Aggregate → Sort → Index Only Scan | 0.08 | 7 | 1 |
| after_workloads | `risk_signal_active_summary_ip` | key_rank_5000 | Limit → Aggregate → Sort → Index Only Scan | 0.06 | 5 | 1 |
| after_workloads | `risk_signal_active_summary_ip` | attacker_ip | Limit → Aggregate → Sort → Index Only Scan | 0.07 | 5 | 1 |

