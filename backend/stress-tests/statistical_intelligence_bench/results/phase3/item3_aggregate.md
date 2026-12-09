# Aggregate of repeated runs (median [min – max], n runs)

- `without_definitions`: phase3_ingest_without_definitions_c1_4_rr1, phase3_ingest_without_definitions_c1_4_rr2, phase3_ingest_without_definitions_c1_4_rr3, phase3_ingest_without_definitions_c50_200_rr4, phase3_ingest_without_definitions_c50_200_rr5
- `with_definitions`: phase3_ingest_with_definitions_c1_4_rr1, phase3_ingest_with_definitions_c1_4_rr2, phase3_ingest_with_definitions_c1_4_rr3, phase3_ingest_with_definitions_c50_200_rr4, phase3_ingest_with_definitions_c50_200_rr5

| Workload | Level | Metric | without_definitions | with_definitions |
| :--- | ---: | :--- | ---: | ---: |
| batch_ingest | 1 | rows_per_s | 1995.80 [1777.80 – 2303.80], n=3 | 1645.50 [1434.90 – 1741.30], n=3 |
| batch_ingest | 1 | batch_p50_ms | 246.30 [207.61 – 259.36], n=3 | 290.40 [274.58 – 327.08], n=3 |
| batch_ingest | 1 | batch_p99_ms | 403.29 [371.70 – 603.98], n=3 | 488.95 [445.13 – 570.80], n=3 |
| batch_ingest | 1 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| batch_ingest | 1 | rows_accepted | 200000.00 [200000.00 – 200000.00], n=3 | 200000.00 [200000.00 – 200000.00], n=3 |
| batch_ingest | 4 | rows_per_s | 3141.20 [2873.80 – 3861.00], n=3 | 3675.00 [2827.40 – 3844.60], n=3 |
| batch_ingest | 4 | batch_p50_ms | 590.73 [505.65 – 646.22], n=3 | 523.19 [495.34 – 650.66], n=3 |
| batch_ingest | 4 | batch_p99_ms | 1291.56 [753.45 – 1527.51], n=3 | 868.82 [789.95 – 1357.60], n=3 |
| batch_ingest | 4 | errors | 0.00 [0.00 – 0.00], n=3 | 0.00 [0.00 – 0.00], n=3 |
| batch_ingest | 4 | rows_accepted | 200000.00 [200000.00 – 200000.00], n=3 | 200000.00 [200000.00 – 200000.00], n=3 |
| batch_ingest | 50 | rows_per_s | 7442.30 [7059.70 – 7824.90], n=2 | 5603.60 [5352.40 – 5854.80], n=2 |
| batch_ingest | 50 | batch_p50_ms | 3296.38 [3071.71 – 3521.05], n=2 | 4508.68 [4188.90 – 4828.46], n=2 |
| batch_ingest | 50 | batch_p99_ms | 3991.68 [3838.94 – 4144.43], n=2 | 5500.08 [4914.07 – 6086.09], n=2 |
| batch_ingest | 50 | errors | 0.00 [0.00 – 0.00], n=2 | 0.00 [0.00 – 0.00], n=2 |
| batch_ingest | 50 | rows_accepted | 200000.00 [200000.00 – 200000.00], n=2 | 200000.00 [200000.00 – 200000.00], n=2 |
| batch_ingest | 200 | rows_per_s | 6305.10 [6227.60 – 6382.60], n=2 | 5180.95 [4850.80 – 5511.10], n=2 |
| batch_ingest | 200 | batch_p50_ms | 14651.42 [14457.74 – 14845.10], n=2 | 18410.18 [17601.32 – 19219.04], n=2 |
| batch_ingest | 200 | batch_p99_ms | 16870.49 [16481.48 – 17259.50], n=2 | 19877.09 [18618.71 – 21135.48], n=2 |
| batch_ingest | 200 | errors | 0.00 [0.00 – 0.00], n=2 | 0.00 [0.00 – 0.00], n=2 |
| batch_ingest | 200 | rows_accepted | 200000.00 [200000.00 – 200000.00], n=2 | 200000.00 [200000.00 – 200000.00], n=2 |
