# Server-Timing & Transaction Latency Measurement Plan

## 1. Goal
Measure end-to-end and per-stage server-side latencies on every ingestion and decision evaluation request with **virtually zero runtime overhead** (~20–40ns per `time.Since`, <1µs header formatting, zero DB writes, zero debug log spam), and surface those breakdowns in `tools/stress-test/app.mjs`.

---

## 2. Stages Measured

### A. Ingestion (`backend/ingestion-service`)
- **`model`**: `readTableModel` (loading/validating tenant table schema)
- **`validate`**: `ingestion.ValidateRecord` (field validation & normalization)
- **`tx`**: `txManager.Run(...)` (PostgreSQL upsert + audit + outbox/idempotency)
- **`total`**: Full HTTP handler duration (JSON decode + slot wait + service)
- *(On overload `defer_async` path)*: **`enqueue`**, **`total`**

Header emitted on `POST /v1/tenants/:tenantId/ingest/:objectType` (and `PATCH`):
```http
Server-Timing: model;dur=0.82, validate;dur=0.25, tx;dur=7.41, total;dur=9.12
```

### B. Decision Engine (`backend/decision-engine-service`)
- **Single-scenario (`EvaluateScenario` / `CreateDecision`):**
  - `prepare` (request preparation / tenant model)
  - `metadata` (scenario, iteration, rules, workflow/screening/scoring configs)
  - `trigger` (trigger formula evaluation)
  - `rules` (rule evaluation + evidence)
  - `persist` (decision + rule executions + outbox tx)
  - `total` (full HTTP handler duration)
- **Multi-scenario (`CreateAllDecisions` / `EvaluateAllLiveScenarios`):**
  - `prepare` (request preparation / tenant model)
  - `scenarios` (loading live scenarios for trigger object)
  - `anomaly` (anomaly feature lookup / scoring setup)
  - `eval` (parallel scenario evaluation group)
  - `persist` (batched PostgreSQL commit + anomaly post-commit)
  - `total` (full HTTP handler duration)

Header emitted on `EvaluateScenario`, `CreateDecision`, and `CreateAllDecisions`:
```http
Server-Timing: prepare;dur=0.45, scenarios;dur=0.31, anomaly;dur=1.20, eval;dur=4.80, persist;dur=6.10, total;dur=13.25
```

### C. Stress Test & Live Runner (`tools/stress-test/app.mjs`)
- Parse `Server-Timing` headers from both `ingest` and `decide` responses.
- Compute percentiles (`min`, `mean`, `p50`, `p95`, `p99`, `max`) for every server stage plus **Gateway / Network overhead** (`client_ms - server_total_ms`).
- Store stage timings on `recent_records` and render a **Server-side stage breakdown** table in the HTML report.

---

## 3. Performance & Compatibility Guarantees
- Timing structs use `json:"-"` so JSON response bodies remain 100% backwards-compatible.
- No extra DB queries, no heap-allocated timing maps on the new paths, and no `slog.Debug` requirement.
- Existing `/v1/admin/runtime-metrics` (`evaluation_metrics.go`), `/v1/admin/deferred-ingest-metrics`, and `/v1/admin/rollup-metrics` remain untouched and complementary.
