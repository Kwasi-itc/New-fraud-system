# Statistical Intelligence Benchmark — phase3_profile_zscore_percentile_c50

- Generated: `2026-12-03T12:28:17.174645+00:00`
- Git: `f3ca19881f1661cf19d517599be87cc8646c31f1` (uncommitted files under service dirs in the working tree: 0); service build label: `h645 645eac4 via git archive (clean); go build; local processes; ENABLE_ROLLUP_AGGREGATES=true PROFILE_REFRESH_INTERVAL=30s`
- Auth: `token_command`; hot-path principal `client`
- Database: `si_bench_h645_disposable` — PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`, size `2605 MB`, `max_connections=300`, `shared_buffers=256MB`
- Tenant table rows at start: `200000`; feature flags: `{'ENABLE_ROLLUP_AGGREGATES': 'true', 'PROFILE_REFRESH_INTERVAL': '30s'}`
- Client: `macOS-26.6.2-arm64-arm-64bit-Mach-O`, 10 CPUs, Python `3.14.3`
- Added-latency budget: p99 ≤ `5.0` ms (default_not_agreed)

## Tier-1 point read comparison — variant `phase3_profile_zscore_percentile`

| Concurrency | Baseline p99 | Candidate p99 | Δp50 | Δp95 | Δp99 | Δp99 interval | Verdict |
| ---: | ---: | ---: | ---: | ---: | ---: | :--- | :--- |
| 50 | 1416.20 | 1248.91 | -29.70 | -89.44 | -167.30 | [-290.08, -21.20] | `within_budget` |

## EXPLAIN (ANALYZE, BUFFERS)

| Phase | Query | Sample | Plan nodes | Exec ms | Shared hit | Shared read |
| :--- | :--- | :--- | :--- | ---: | ---: | ---: |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 3.80 | 769 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_2501 | Aggregate → Sort → Index Only Scan | 0.07 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | key_rank_5000 | Aggregate → Sort → Index Only Scan | 0.06 | 6 | 0 |
| after_seed | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.10 | 15 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.09 | 17 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_2501 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | key_rank_5000 | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_seed | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_seed | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.04 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_2501 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `list_membership_key` | key_rank_5000 | Result → Index Only Scan | 0.04 | 3 | 0 |
| after_seed | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_1 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.09 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_2501 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.07 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | key_rank_5000 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.09 | 7 | 0 |
| after_seed | `stat_entity_profile_row` | attacker_ip | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.07 | 7 | 0 |
| after_seed | `stat_profile_definition` | key_rank_1 | Nested Loop → Seq Scan → Index Scan | 0.05 | 3 | 0 |
| after_seed | `stat_profile_definition` | key_rank_2501 | Nested Loop → Seq Scan → Index Scan | 0.03 | 3 | 0 |
| after_seed | `stat_profile_definition` | key_rank_5000 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_seed | `stat_profile_definition` | attacker_ip | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_1 | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 12 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_2501 | Nested Loop → Nested Loop → Nested Loop → Result | 0.09 | 12 | 0 |
| after_seed | `stat_seen_value_observation` | key_rank_5000 | Nested Loop → Nested Loop → Nested Loop → Result | 0.11 | 12 | 0 |
| after_seed | `stat_seen_value_observation` | attacker_ip | Nested Loop → Nested Loop → Nested Loop → Result | 0.07 | 12 | 0 |
| after_seed | `risk_signal_active_summary_ip` | key_rank_1 | Limit → Aggregate → Sort → Index Only Scan | 0.05 | 8 | 0 |
| after_seed | `risk_signal_active_summary_ip` | key_rank_2501 | Limit → Aggregate → Sort → Index Only Scan | 0.06 | 8 | 0 |
| after_seed | `risk_signal_active_summary_ip` | key_rank_5000 | Limit → Aggregate → Sort → Index Only Scan | 0.05 | 6 | 0 |
| after_seed | `risk_signal_active_summary_ip` | attacker_ip | Limit → Aggregate → Sort → Index Only Scan | 0.05 | 6 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_1 | Aggregate → Sort → Index Only Scan | 2.92 | 769 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_2501 | Aggregate → Sort → Index Only Scan | 0.10 | 6 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | key_rank_5000 | Aggregate → Sort → Index Only Scan | 0.07 | 6 | 0 |
| after_workloads | `a3_distinct_keys_per_ip_24h` | attacker_ip | Aggregate → Sort → Index Only Scan | 0.16 | 14 | 1 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_1 | Aggregate → Index Only Scan | 0.12 | 17 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_2501 | Aggregate → Index Only Scan | 0.03 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | key_rank_5000 | Aggregate → Index Only Scan | 0.04 | 3 | 0 |
| after_workloads | `a8_invalid_auth_per_ip_10m` | attacker_ip | Aggregate → Index Only Scan | 0.06 | 3 | 0 |
| after_workloads | `list_membership_key` | key_rank_1 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_2501 | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `list_membership_key` | key_rank_5000 | Result → Index Only Scan | 0.08 | 2 | 1 |
| after_workloads | `list_membership_key` | attacker_ip | Result → Index Only Scan | 0.03 | 2 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_1 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.11 | 7 | 0 |
| after_workloads | `stat_entity_profile_row` | key_rank_2501 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.09 | 6 | 1 |
| after_workloads | `stat_entity_profile_row` | key_rank_5000 | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.13 | 5 | 2 |
| after_workloads | `stat_entity_profile_row` | attacker_ip | Nested Loop → Nested Loop → Index Scan → Index Scan | 0.08 | 7 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_1 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_2501 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_profile_definition` | key_rank_5000 | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_profile_definition` | attacker_ip | Nested Loop → Seq Scan → Index Scan | 0.04 | 3 | 0 |
| after_workloads | `stat_seen_value_observation` | key_rank_1 | Nested Loop → Nested Loop → Nested Loop → Result | 0.21 | 2 | 10 |
| after_workloads | `stat_seen_value_observation` | key_rank_2501 | Nested Loop → Nested Loop → Nested Loop → Result | 0.16 | 8 | 4 |
| after_workloads | `stat_seen_value_observation` | key_rank_5000 | Nested Loop → Nested Loop → Nested Loop → Result | 0.14 | 7 | 5 |
| after_workloads | `stat_seen_value_observation` | attacker_ip | Nested Loop → Nested Loop → Nested Loop → Result | 0.10 | 11 | 1 |
| after_workloads | `risk_signal_active_summary_ip` | key_rank_1 | Limit → Aggregate → Sort → Index Only Scan | 0.10 | 4 | 4 |
| after_workloads | `risk_signal_active_summary_ip` | key_rank_2501 | Limit → Aggregate → Sort → Index Only Scan | 0.09 | 6 | 2 |
| after_workloads | `risk_signal_active_summary_ip` | key_rank_5000 | Limit → Aggregate → Sort → Index Only Scan | 0.06 | 5 | 1 |
| after_workloads | `risk_signal_active_summary_ip` | attacker_ip | Limit → Aggregate → Sort → Index Only Scan | 0.07 | 5 | 1 |

## Warnings

- tier1_compare level 50: 103 errors

