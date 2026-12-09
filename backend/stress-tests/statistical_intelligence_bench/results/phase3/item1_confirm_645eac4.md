# Aggregate of repeated runs (median [min – max], n runs)

- `head_ff19c3e`: item1_head_r2, item1_head_r3, item1_head_r6
- `h645_confirm`: item1_h645_confirm

| Workload | Level | Metric | head_ff19c3e | h645_confirm |
| :--- | ---: | :--- | ---: | ---: |
| decision_path | 1 | throughput_per_s | 137.61 [119.77 – 149.99], n=3 | 176.18 [176.18 – 176.18], n=1 |
| decision_path | 1 | p50_ms | 7.01 [6.36 – 7.75], n=3 | 5.50 [5.50 – 5.50], n=1 |
| decision_path | 1 | p95_ms | 8.69 [7.93 – 11.08], n=3 | 6.30 [6.30 – 6.30], n=1 |
| decision_path | 1 | p99_ms | 11.56 [11.00 – 13.80], n=3 | 7.98 [7.98 – 7.98], n=1 |
| decision_path | 1 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| decision_path | 50 | throughput_per_s | 192.06 [179.39 – 194.61], n=3 | 259.30 [259.30 – 259.30], n=1 |
| decision_path | 50 | p50_ms | 158.96 [151.14 – 159.95], n=3 | 111.46 [111.46 – 111.46], n=1 |
| decision_path | 50 | p95_ms | 835.79 [802.91 – 886.83], n=3 | 605.54 [605.54 – 605.54], n=1 |
| decision_path | 50 | p99_ms | 1313.44 [1256.59 – 1427.40], n=3 | 980.31 [980.31 – 980.31], n=1 |
| decision_path | 50 | errors | 3.00 [3.00 – 43.00], n=3 | 64.00 [64.00 – 64.00], n=1 |
| decision_path | 200 | throughput_per_s | 184.36 [150.63 – 202.44], n=3 | 211.89 [211.89 – 211.89], n=1 |
| decision_path | 200 | p50_ms | 709.29 [658.83 – 813.87], n=3 | 543.40 [543.40 – 543.40], n=1 |
| decision_path | 200 | p95_ms | 3068.82 [2738.98 – 3769.37], n=3 | 2798.01 [2798.01 – 2798.01], n=1 |
| decision_path | 200 | p99_ms | 5011.98 [4231.12 – 6712.81], n=3 | 5682.41 [5682.41 – 5682.41], n=1 |
| decision_path | 200 | errors | 12.00 [6.00 – 14.00], n=3 | 73.00 [73.00 – 73.00], n=1 |
| request_level | 50.00 | achieved_decisions_per_s | 50.00 [50.00 – 50.00], n=3 | 50.00 [50.00 – 50.00], n=1 |
| request_level | 50.00 | dropped | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| request_level | 50.00 | decision_p50_ms | 7.27 [7.12 – 7.36], n=3 | 7.29 [7.29 – 7.29], n=1 |
| request_level | 50.00 | decision_p95_ms | 9.61 [9.32 – 9.84], n=3 | 9.46 [9.46 – 9.46], n=1 |
| request_level | 50.00 | decision_p99_ms | 11.22 [10.90 – 13.31], n=3 | 10.89 [10.89 – 10.89], n=1 |
| request_level | 50.00 | end_to_end_p99_ms | 15.39 [15.06 – 19.67], n=3 | 15.41 [15.41 – 15.41], n=1 |
| request_level | 50.00 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| request_level | 200.00 | achieved_decisions_per_s | 200.00 [199.80 – 200.00], n=3 | 200.00 [200.00 – 200.00], n=1 |
| request_level | 200.00 | dropped | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| request_level | 200.00 | decision_p50_ms | 11.66 [10.59 – 13.26], n=3 | 8.46 [8.46 – 8.46], n=1 |
| request_level | 200.00 | decision_p95_ms | 17.12 [14.72 – 18.77], n=3 | 14.22 [14.22 – 14.22], n=1 |
| request_level | 200.00 | decision_p99_ms | 32.62 [19.56 – 34.24], n=3 | 20.46 [20.46 – 20.46], n=1 |
| request_level | 200.00 | end_to_end_p99_ms | 46.97 [27.85 – 52.55], n=3 | 28.62 [28.62 – 28.62], n=1 |
| request_level | 200.00 | errors | 0.00 [0.00 – 6.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| batch_ingest | 1 | rows_per_s | 2591.90 [2561.70 – 2599.50], n=3 | 2550.50 [2550.50 – 2550.50], n=1 |
| batch_ingest | 1 | batch_p50_ms | 190.03 [189.85 – 190.58], n=3 | 194.35 [194.35 – 194.35], n=1 |
| batch_ingest | 1 | batch_p99_ms | 237.06 [230.54 – 241.23], n=3 | 237.42 [237.42 – 237.42], n=1 |
| batch_ingest | 1 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| batch_ingest | 1 | rows_accepted | 20000.00 [20000.00 – 20000.00], n=3 | 20000.00 [20000.00 – 20000.00], n=1 |
| batch_ingest | 4 | rows_per_s | 5106.50 [4876.00 – 5218.60], n=3 | 6147.90 [6147.90 – 6147.90], n=1 |
| batch_ingest | 4 | batch_p50_ms | 395.73 [390.40 – 413.94], n=3 | 316.61 [316.61 – 316.61], n=1 |
| batch_ingest | 4 | batch_p99_ms | 428.14 [416.91 – 460.04], n=3 | 355.97 [355.97 – 355.97], n=1 |
| batch_ingest | 4 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=1 |
| batch_ingest | 4 | rows_accepted | 20000.00 [20000.00 – 20000.00], n=3 | 20000.00 [20000.00 – 20000.00], n=1 |
