# Aggregate of repeated runs (median [min – max], n runs)

- `base_eca53cf`: item1_base_r1, item1_base_r4, item1_base_r5
- `head_ff19c3e`: item1_head_r2, item1_head_r3, item1_head_r6

| Workload | Level | Metric | base_eca53cf | head_ff19c3e |
| :--- | ---: | :--- | ---: | ---: |
| decision_path | 1 | throughput_per_s | 132.64 [128.55 – 170.94], n=3 | 137.61 [119.77 – 149.99], n=3 |
| decision_path | 1 | p50_ms | 7.32 [5.62 – 7.45], n=3 | 7.01 [6.36 – 7.75], n=3 |
| decision_path | 1 | p95_ms | 8.43 [7.08 – 9.33], n=3 | 8.69 [7.93 – 11.08], n=3 |
| decision_path | 1 | p99_ms | 10.38 [9.33 – 12.15], n=3 | 11.56 [11.00 – 13.80], n=3 |
| decision_path | 1 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| decision_path | 50 | throughput_per_s | 181.36 [168.76 – 241.30], n=3 | 192.06 [179.39 – 194.61], n=3 |
| decision_path | 50 | p50_ms | 163.54 [129.96 – 186.96], n=3 | 158.96 [151.14 – 159.95], n=3 |
| decision_path | 50 | p95_ms | 853.52 [632.64 – 893.96], n=3 | 835.79 [802.91 – 886.83], n=3 |
| decision_path | 50 | p99_ms | 1372.06 [1001.78 – 1432.21], n=3 | 1313.44 [1256.59 – 1427.40], n=3 |
| decision_path | 50 | errors | 15.00 [8.00 – 24.00], n=3 | 3.00 [3.00 – 43.00], n=3 |
| decision_path | 200 | throughput_per_s | 181.90 [179.98 – 199.57], n=3 | 184.36 [150.63 – 202.44], n=3 |
| decision_path | 200 | p50_ms | 726.17 [574.58 – 739.22], n=3 | 709.29 [658.83 – 813.87], n=3 |
| decision_path | 200 | p95_ms | 3092.48 [3045.62 – 3216.28], n=3 | 3068.82 [2738.98 – 3769.37], n=3 |
| decision_path | 200 | p99_ms | 4854.53 [4619.44 – 5805.32], n=3 | 5011.98 [4231.12 – 6712.81], n=3 |
| decision_path | 200 | errors | 21.00 [8.00 – 36.00], n=3 | 12.00 [6.00 – 14.00], n=3 |
| request_level | 50.00 | achieved_decisions_per_s | 50.00 [50.00 – 50.00], n=3 | 50.00 [50.00 – 50.00], n=3 |
| request_level | 50.00 | dropped | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| request_level | 50.00 | decision_p50_ms | 7.30 [7.23 – 7.32], n=3 | 7.27 [7.12 – 7.36], n=3 |
| request_level | 50.00 | decision_p95_ms | 9.39 [9.30 – 9.75], n=3 | 9.61 [9.32 – 9.84], n=3 |
| request_level | 50.00 | decision_p99_ms | 11.29 [10.94 – 12.29], n=3 | 11.22 [10.90 – 13.31], n=3 |
| request_level | 50.00 | end_to_end_p99_ms | 15.93 [15.24 – 17.52], n=3 | 15.39 [15.06 – 19.67], n=3 |
| request_level | 50.00 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| request_level | 200.00 | achieved_decisions_per_s | 200.00 [185.07 – 200.00], n=3 | 200.00 [199.80 – 200.00], n=3 |
| request_level | 200.00 | dropped | 0.00 [0.00 – 444.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| request_level | 200.00 | decision_p50_ms | 11.64 [6.49 – 190.84], n=3 | 11.66 [10.59 – 13.26], n=3 |
| request_level | 200.00 | decision_p95_ms | 17.04 [13.17 – 1334.50], n=3 | 17.12 [14.72 – 18.77], n=3 |
| request_level | 200.00 | decision_p99_ms | 25.16 [23.50 – 2060.53], n=3 | 32.62 [19.56 – 34.24], n=3 |
| request_level | 200.00 | end_to_end_p99_ms | 35.62 [34.70 – 2997.96], n=3 | 46.97 [27.85 – 52.55], n=3 |
| request_level | 200.00 | errors | 0.00 [0.00 – 4.00], n=3 | 0.00 [0.00 – 6.00], n=3 |
| batch_ingest | 1 | rows_per_s | 2519.60 [2515.70 – 2561.60], n=3 | 2591.90 [2561.70 – 2599.50], n=3 |
| batch_ingest | 1 | batch_p50_ms | 192.65 [192.34 – 196.77], n=3 | 190.03 [189.85 – 190.58], n=3 |
| batch_ingest | 1 | batch_p99_ms | 259.40 [240.15 – 299.87], n=3 | 237.06 [230.54 – 241.23], n=3 |
| batch_ingest | 1 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| batch_ingest | 1 | rows_accepted | 20000.00 [20000.00 – 20000.00], n=3 | 20000.00 [20000.00 – 20000.00], n=3 |
| batch_ingest | 4 | rows_per_s | 4962.60 [4831.40 – 6493.00], n=3 | 5106.50 [4876.00 – 5218.60], n=3 |
| batch_ingest | 4 | batch_p50_ms | 405.63 [308.95 – 418.48], n=3 | 395.73 [390.40 – 413.94], n=3 |
| batch_ingest | 4 | batch_p99_ms | 433.97 [317.76 – 483.51], n=3 | 428.14 [416.91 – 460.04], n=3 |
| batch_ingest | 4 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| batch_ingest | 4 | rows_accepted | 20000.00 [20000.00 – 20000.00], n=3 | 20000.00 [20000.00 – 20000.00], n=3 |
