# Server-Timing & Latency Measurement Checklist

## Phase 1 — Plan & Documentation
- [x] Create `SERVER_TIMING_PLAN.md`
- [x] Create `SERVER_TIMING_CHECKLIST.md`

## Phase 2 — Ingestion Service (`backend/ingestion-service`)
- [x] Add `IngestTimings` struct (`json:"-"`) to `ingestion.RecordResult` in `internal/domain/ingestion/validation.go`.
- [x] Record `model`, `validate`, `upsert`, `audit`, `commit`, `tx`, and `total` microsecond timings in `IngestService.Ingest`.
- [x] Emit `Server-Timing` header in `IngestHandler.ingest` (`bind`, `queue`, `model`, `validate`, `upsert`, `audit`, `commit`, `tx`, `total`) and `deferIngest` overload path.
- [ ] Add unit test verifying `Server-Timing` header and stage values in `ingest_handler_test.go` / `ingest_service_read_path_test.go`.

## Phase 3 — Decision Engine Service (`backend/decision-engine-service`)
- [x] Add `EvaluationTimings` struct (`json:"-"`) to `DecisionEvaluationResult` and `MultiScenarioEvaluationResult`.
- [x] Populate stage timings in `evaluateScenario` and `EvaluateAllLiveScenarios` (`prepare`, `scenarios`, `metadata`, `trigger`, `rules`, `anomaly`, `screening`, `eval`, `persist`).
- [x] Emit `Server-Timing` header in `DecisionHandler` (`EvaluateScenario`, `CreateDecision`, `CreateAllDecisions`) including `bind` and `queue` wait.
- [ ] Add unit test verifying `Server-Timing` formatting and handler header output.

## Phase 4 — Stress Test Runner (`tools/stress-test/app.mjs`)
- [x] Parse `Server-Timing` header in `ClientSession.postWithTiming(...)`.
- [x] Aggregate percentiles for `ingest` stages, `decide` stages, and gateway/network overhead in `buildSummary(...)`.
- [x] Render **Server-side stage breakdown** table in `renderHtmlReport(...)`.
- [x] Include `ingest_server_timing` and `decide_server_timing` in `recent_records`.

## Phase 5 — Verification
- [x] Run `node --check tools/stress-test/app.mjs` (exited 0).
- [ ] Run Go tests (not run locally; `go` toolchain is not installed on this host—verify via `docker compose ... build ingestion-service decision-engine-service`).
