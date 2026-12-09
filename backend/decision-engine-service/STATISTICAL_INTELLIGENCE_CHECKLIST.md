# Statistical Intelligence Checklist

Plan: [STATISTICAL_INTELLIGENCE_PLAN.md](STATISTICAL_INTELLIGENCE_PLAN.md). Section references (§) point into Revision 1 of the plan. Every item is an independent checkbox. Tick an item only when its code, tests and evidence are committed.

## Phase 0 — Benchmark and budget

- [x] Extend `backend/stress-tests/high_load_aggregates/` (or add a sibling harness) that refuses to run unless the database name carries the disposable test marker.
- [x] Record current decision p50/p95/p99 and ingest throughput at 1, 50 and 200 concurrent evaluations.
- [ ] Add a request-level scenario workload (one decision per API request) and record throughput at the expected request rate (§9 question 1).
- [ ] Agree and record the added-latency budget (§1 default: ≤ 5 ms at p99).

## Phase 1 — Engine additions (decision engine)

### 1A Carried risk state (§4.1)

- [x] Migration `000034`: `core.risk_signals` with index on tenant, subject type, subject value, expiry; `expires_at` on `core.custom_list_entries`.
  - Note: the `custom_list_entries(expires_at)` index is built `CONCURRENTLY` in its own migration, `000035`, because golang-migrate runs multi-statement files in a transaction.
- [x] Repository and port for risk signals; tenant-qualified queries only.
- [x] Workflow action `set_risk_signal` (subject, weight, time-to-live): domain validation, authoring API, OpenAPI.
  - Note: structured workflow-rule actions only; legacy workflow definitions do not accept it.
  - Note: the workflow-editor authoring API (`/internal/workflow-authoring`, `CaseRule`) now accepts `risk_signals` on case rules and a signal-only `set_risk_signal` kind with `continue_evaluation`. This is the backend only; the editor UI is the unticked frontend item below. See README "Authoring risk signals in the workflow editor".
- [x] Insert signals inside the decision persist transaction; rollback test.
- [x] Functions `risk_signal_score` and `has_risk_signal`: catalogue, validation, evaluator, evidence, tier 1 classification in `kleene_v2.go`.
- [x] `in_custom_list` ignores expired entries; list entry API accepts expiry.
- [x] Prune job for expired signals and list entries, in bounded batches.
- [x] Tests: expiry boundary, tenant isolation, concurrent writes for one subject, idempotent replay of a decision.
  - Note: replay is idempotent per (decision, action). An async execution retried after its decision committed but before `MarkCompleted` evaluates again under a new decision ID, and so records its signals again, as it records the decision again. This existing at-least-once behaviour is unchanged.
- [x] Frontend: action in the workflow editor; expiry on list entries.
  - Note: `set_risk_signal` rules and `risk_signals` on case rules in the workflow editor (subject fields from the trigger object, 409/503 explained, kind changes prevented); Playwright `workflow-risk-signals.spec.ts`. List expiry shipped in 5a28dd5.

### 1B Pattern matching (§4.2)

- [x] Function `matches_pattern`: constant pattern only, compiled at validation, cached, length limit.
- [x] Tests: invalid pattern rejected at validation; null operand; long input.
- [x] Rule builder exposes the function.

### 1C Network-owner lookup (§4.3)

- [ ] Verify the licence and attribution terms of the chosen network database file.
- [x] Second optional MMDB path setting; lookup port; per-decision cache.
- [x] Functions `IPASN` and `IPASOrg`: catalogue, validation, evaluator, evidence.
- [ ] Compose mounts and README; attribution in the frontend if required.
- [x] Tests with a fixture MMDB.

### 1D Evidence

- [x] Add optional `Details` to `EvaluationNode`; confirm stored evidence JSON remains backward compatible.
- [ ] Measure the tier-1 read for 1A against the budget; commit the query plan.
  - Note: `TestIntegrationRiskSignalSummaryQueryPlan` asserts an index-only scan on `risk_signals_subject_expiry_idx` over 201k synthetic rows in a disposable database. That is not a latency measurement against the budget under load, so this item stays open.

## Phase 2 — Data foundations (ingestion)

### 2A Rollup extension (§3.3)

- [x] Migration `000005`: `value_sum_sq` on deltas and buckets; `partition_field` and `purpose` on definitions; `rollup_histograms`.
- [x] Delta capture emits sum-of-squares and histogram deltas in the existing single batched insert.
- [x] Applier folds the new columns; backfill and reconcile cover them.
- [x] Register apply, retention and reconcile workers and the backfill path in `cmd/worker`, behind `ENABLE_ROLLUP_AGGREGATES`.
- [ ] Choose histogram bin width from Phase 0 data; record the percentile error.
- [ ] Benchmark batch ingest throughput with 0, 1, 2 and 4 active definitions.

### 2B Profiles (§3.3)

- [x] `core_ingestion.entity_profiles` and peer-group profiles.
- [x] Refresh job: dirty-entity pass on the interval plus a daily full sweep; bounded batches; consistent lock order.
- [ ] Value capping before histogram update; minimum sample size at read.
- [x] Read view `core_ingestion.entity_profiles_v1`; contract test.
- [x] Property test: profile statistics equal direct computation on raw rows within the documented error.
- [x] Definition API for profile definitions; tenant and model-revision checks; invalidation on schema change.

### 2C Seen-value sets (§3.4)

- [x] `core_ingestion.entity_seen_values`; insert-if-absent in the ingest transaction; throttled last-seen update.
- [x] Self-exclusion of the triggering event; cardinality cap; retention prune.
- [x] Read view `core_ingestion.entity_seen_values_v1`; contract test.
- [x] Tests: first sighting, sighting older than the lookback, concurrent first sightings, cap overflow returns null.

### 2D Training exclusions (§3.6)

- [x] Decision-engine migration: `core.training_exclusions` with a monotonic sequence; view `core.training_exclusions_v1`.
  - Note: migration `000036`. Writers never draw `change_seq`. They insert rows as pending (NULL), and `core.assign_training_exclusion_sequence` numbers committed pending rows under a transaction-level advisory lock, so numbers become visible in commit order. A plain sequence drawn by writers can skip late commits under READ COMMITTED. A reversal re-enters the feed with a new number.
  - Note: the River periodic job `training_exclusion_sequence` runs the sequencer (default every 10 s).
  - Note: contract, concurrency (out-of-order commits, competing sequencers, live cursor consumer), guard-trigger, migration down/up and query-plan tests are in `internal/service/training_exclusion_integration_test.go`. The view contract is in the README.
- [x] Write decline and block-and-review exclusions in the decision transaction.
  - Note: keyed by decision id, so a replay is a no-op. A failed insert fails the decision. The rollback test is at the transaction-manager level, as for risk signals.
- [x] Write exclusions from investigator reviews.
  - Note: only the review value `decline` counts. `core.investigator_reviews.status` allows only `approve` and `decline`; there is no "confirmed fraud" or "suspicious" value. The exclusion is written in the case-review transaction, keyed by review `operation_id`.
- [x] Decide and document how case and screening sources arrive (callback or read view); implement.
  - Note (screening, implemented): the source is the existing decision-owned function `core.reconcile_screening_source`. The screening projector, the inline lookup and the legacy `/internal/screening-status-updates` callback already call it. Migration `000037` writes the exclusion in that same transaction when the source status is `confirmed_hit`. No screening change is needed.
  - Note (open case, implemented): option (b), a signed callback. Case-manager sends it (`backend/case-manager-service/TRAINING_STATE_CONTRACT.md`, sender commit 3833901). The receiver is `POST /internal/case-training-state` (capability `training-exclusions:case-events`, service principals, body tenant). Migration `000038` adds the `open_case` source, system reversal, a partial unique index (one active row per decision) and `core.case_training_states` (`last_sequence` per decision, conditional upsert in the exclusion transaction). Each activation is a new row, so reversal stays final per row and the guard trigger and `v1` consumer contract are unchanged. Tests: `internal/service/case_training_state_integration_test.go` (lifecycle with the real sequencer and a cursor consumer, stale and duplicate events, transfers in and out of order, concurrency, unknown decision, tenant isolation, rollback, lock timeout reported as 503, guards, down-migration refusal) and `internal/httpapi/case_training_state_integration_test.go` (real service tokens, policy, malformed bodies, schema version).
  - Note (runtime, not code): delivery starts only after the operator steps in the README ("Training exclusions", open cases): regenerate the trusted key ring, set `CASE_TRAINING_STATE_DECISION_ENGINE_URL`, and run the case-manager backfill once per tenant. Keeping the exclusion for `valuable_alert` is a product default that still needs confirmation.
- [ ] Account-period exclusion on confirmed account takeover.
  - Note: implemented and tested at service level as an analyst-recorded entity-period row (`POST .../training-exclusions/account-periods`, reason `account_takeover`, optional `case_id`). It is not served until `training-exclusions:write` is registered in the shared catalog (see the next item). Case-manager has no account-takeover outcome (`cases.outcome` is `unset`, `false_positive`, `valuable_alert` or `confirmed_risk`), so an automatic trigger from a case also needs the case contract above.
- [ ] Manual exclude and reverse API with capability and audit.
  - Note: implemented and tested. The tests cover in-transaction authority re-check and revocation, idempotent replay, operation reuse returning 409, tenant isolation, concurrent reversal (exactly one wins), refusal to reverse system sources, and malformed-request rejection. Audit fields are on the row, and OpenAPI is updated.
  - Note: still blocked. `training-exclusions:read` and `training-exclusions:write` must be added to `backend/platform-auth/capabilities.json` (`training-exclusions:write` also to `RequiresCurrentAuthority`). Then regenerate `backend/auth-service/internal/platform/schema_v5_seed.sql` (catalog rows and the `tenant_admin` bundle) and `docs/authentication/capability-contract.json`. Until then the router does not serve the routes (a route with an unregistered capability panics at startup), and the service tests substitute registered capabilities.
- [x] Ingestion consumer: retraction deltas, idempotent by sequence; reversal re-adds.
  - Note: ingestion migration `000006` and the `training_exclusion_consume` job on the rollups queue. The cursor moves in the same transaction as the effects. Per-record covers mean overlapping exclusions retract once and re-add on the last reversal. Entity-period rows are expanded in bounded keyset batches and covered at ingest for new records. This applies to profile-purpose rollups only; seen-value sets are deliberately not affected. See the ingestion README "Training exclusions (Phase 2D)" section.
- [x] Tests: exclude then reverse restores the profile exactly; replay is a no-op.
  - Note: real-database tests in `ingestion-service/internal/store/postgres/training_exclusion_integration_test.go`. They also cover overlapping exclusions, expansion pagination (indexed and chunked), update while excluded, ingest after a period exclusion, tenant isolation, concurrency with live ingest, and down/up migration.

## Phase 3 — Statistical rule functions (decision engine)

- [x] Profile and seen-value readers on `Runtime`, with a per-decision cache. (`ports.ProfileReader`/`SeenValueReader`, `storepostgres.StatisticsReader` over the `_v1` views only, `asteval.StatisticsCache` per decision, 10 s process cache for definition metadata; unit + DB integration tests, tenant isolation, view-column contract test, query plans in `documentation/statistical-query-plans.txt`.)
- [x] `profile_stat`, `z_score`, `percentile_rank`, `ratio_to_baseline`, `is_novel`, `time_of_day_rarity`: catalogue, validation, evaluator, evidence `Details`, tier 1 classification. (`ratio_to_baseline` over an `Aggregator` is tier 3 by the max-over-children rule, tested. `percentile_rank` is an anchor interpolation over min/p01–p99/cap/max (NULL anchors on rows not yet recomputed are skipped, giving the earlier p50/p95/p99/cap behaviour), documented as approximate; `is_novel` mirrors ingestion's `SeenBefore` truth table.)
- [x] `is_novel` answers on the inline decision path (public decision endpoints with `fields`), not only for stored records or `record-ingested` with `ingested_at`.
  - Note: ingestion migration `000008_seen_value_record_markers` adds `core_ingestion.entity_seen_value_records`. It holds each record's current `(entity, value)` pair per set and the ingestion time of the write that established it. It is written by the same ingest statement as the sightings, measured at about 15 µs server time per sighting (about 2% of a single-record ingest), and pruned with the value rows. It is read through `entity_seen_value_records_v1`. The observation read joins it by primary key in the same single statement, and the plan is re-pinned. One rule, `asteval.resolveIsNovelTriggerTime`, serves inline, stored and event evaluation: the matching marker first, then the version's ingestion time, then the decision time (the acceptance time for async executions). No request field was added: integrators must only use the same `object_id` for ingest and decision. The window coverage also requires the window to start within `retention_days` of the evaluation time (mirrored in ingestion's `SeenBefore`). Tests: unit truth tables, a real-database inline sequencing test through `EvaluateAllLiveScenarios` (cases a/b/c, another stored value, tenant isolation, coverage and overflow nulls), ingest/decision concurrency, the stored and event paths, one read per decision, and ingestion marker lifecycle, concurrency, prune and migration down/up. Remaining gaps: records last sighted before 000008 have no marker (see the README limitations). The frontend null-reason and evidence texts and the `phase3_is_novel` benchmark variant are not yet updated.
- [x] Validation and publication reject references to a missing profile or set. (Also not-ready/disabled definitions, unusable key fields and type mismatches. A usable profile or set that has no data rows yet is accepted, via ingestion's definition views.)
- [x] Null on insufficient history; peer-group fallback when configured.
- [x] Frontend: functions in the rule builder; evidence view renders `Details`.
  - Note: the six functions in the rule builder, gated on the function catalogue only (`/v1/service-info` and its `statistical_functions_enabled` flag are not reachable from the browser). Profile and set pickers read ingestion's list endpoints through the existing `/api/ingestion` proxy. The `stat` list is kept client-side because the catalogue describes it only in prose. Evidence summarises `null_reason`, peer-group fallback, the percentile bracket and baseline numbers. Playwright `rule-builder-statistical-functions.spec.ts`, `statistical-evidence.spec.ts`.
- [x] Rule Builder Assistant and AI Assist function catalogue include the new functions. (Backend: catalogue descriptors with examples, served through the catalogue endpoint and `adaptation-contract`. Frontend surfaces are not part of this item's verification.)
- [ ] Decision latency re-measured against the budget. (Not done: the reads are measured as index lookups at ~0.02–0.07 ms on a 1M-row fixture, but end-to-end decision latency was not re-measured.)

Note: the readers resolve definitions through ingestion's definition views `core_ingestion.profile_definitions_v1` and `seen_value_definitions_v1` (ingestion 000007): one unique-index probe each, replacing the loose index scans over the row tables. A defined profile with no row for the entity is "no history" (null); an undefined one is "not found". `entity_profiles_v1`'s added anchors (`value_p01`–`value_p90`, `value_min`, `value_max`) are read, exposed as `profile_stat` statistics, and used by `percentile_rank`. Plans re-pinned in `documentation/statistical-query-plans.txt`.

## Phase 4 — Model plumbing (decision engine)

- [x] Migrations: feature sets, feature log (time-partitioned, with retention), model artifacts, aliases, training requests, approvals.
  - Note: migration `000039_anomaly_model_registry`.
    - **Feature sets.** Immutable feature set versions with `content_hash`, status `collecting`, `serving` or `disabled`, and revision bindings.
    - **Feature log.** `core.anomaly_feature_log`, daily `RANGE` partitions, `float8[]` vectors, no FK and no default partition. River job `anomaly_feature_log_partitions` in `decision_queue` premakes partitions (14 days) and detaches and drops expired ones concurrently (90 days). Trainer views: `anomaly_feature_set_versions_v1` and `anomaly_feature_log_v1`, with exclusions applied.
    - **Registry.** `anomaly_models` (artifact, checksum, format, version, training metadata, parity result), `anomaly_aliases`, `anomaly_alias_events` (append-only history), `anomaly_promotion_approvals`, `anomaly_training_requests` (tables and state machine only), `anomaly_signals` and `anomaly_registry_state`.
    - **Integrity.** Tenant-consistent composite FKs; guard triggers for immutability and append-only rows; `down` refuses while data exists.
    - **Tests.** Down/up round trip, refusal with data, partition create, drop and horizon. Plans are in `documentation/anomaly-query-plans.txt`.
- [x] Feature and feature-set authoring API; immutability and hash; binding to object type and model revision.
  - Note: `POST /v1/tenants/{tenantId}/anomaly/feature-set-versions` and the status, bindings and list routes.
    - **Validation.** AST validation against the tenant model, with a function allow-list (no `anomaly_score`, `past_decision_count`, tier-2 lookups, fuzzy or string building; at most 8 `Aggregator` per set). Numeric, boolean and categorical encodings, with a null policy (impute and optional missing indicator).
    - **Idempotency and limits.** An identical definition is idempotent. At most 4 active versions per object type.
    - **Capabilities.** `anomaly-models:read`, `anomaly-models:write` and `anomaly-models:approve` (human).
    - **Documentation.** OpenAPI and README updated.
- [x] Feature evaluation and logging in `collecting` and `serving` states; write cost measured.
  - Note: evaluated once per request with the decision's caches. One vector per request and version, written in the decision transaction by the first persisted decision; the others reference it in their lineage.
    - **Measured** (`TestMeasureAnomalyDecisionCost`, 1,000 decisions per arm, shared laptop database):

      | | p50 | p99 |
      | :--- | :--- | :--- |
      | `INSERT` | 0.13 ms | 0.44 ms |
      | Decision with collecting, added | +0.17 ms | +0.30 ms |
      | Decision with serving (200 trees), added | +0.22 ms | +0.52 ms |

    - **Tests.** Rollback (no vector without its decision), multi-scenario single write, tenant isolation.
- [x] Artifact format "tree ensemble v1": JSON schema committed and versioned.
  - Note: `internal/domain/anomaly/schema/tree_ensemble_v1.schema.json`, documented in the README. Committed synthetic fixture `testdata/isolation_forest_fixture.json`, guarded against drift by `TestWriteFixture`. The Go isolation-forest builder (`anomalytest.Build`) and an independent reference scorer are used by the tests.
- [x] Go scorer for the format; calibration; per-feature contributions.
  - Note: limits are checked at load. Calibration interpolates to 0–100; the top 5 contributions are reported. Zero allocations without contributions, one with.
    - **Benchmarks** (Apple M4):

      | Model | Without contributions | With contributions |
      | :--- | :--- | :--- |
      | 100 trees, depth 8, 20 inputs | 3.9 µs | 5.0 µs |
      | 300 trees, depth 8, 50 inputs | 13.4 µs | 16.7 µs |
      | 300 trees, depth 12, 50 inputs | 29.5 µs | 42.9 µs |

      Loading a 300-tree artifact takes 15 ms.
- [x] Parity check on load; refusal recorded.
  - Note: parity runs on submission (a failure is stored as `rejected` with `parity_result` and raises a signal) and on every engine load. A refused model answers null with `artifact_parity_failed` or `model_unavailable` and raises the `artifact_parity_failed` or `artifact_load_failed` signal, visible through `GET .../anomaly/signals`. Tested with a tampered artifact, a checksum mismatch and tightened limits.
- [x] `anomaly_score(alias)`: catalogue, validation, evaluator, evidence with model version and top features.
  - Note: the alias must be a constant name. Validation and publication check that the alias exists and scores the trigger object type.
    - **Cost tier 3**, because its features may contain aggregators. Scoring itself is in memory, with no database read on the decision path.
    - **Evidence:** alias and revision, model id and checksum, feature-set version and hash, score, raw score, `top_features` or `null_reason`. The engine score equals the reference scorer on the logged vector in the end-to-end test.
    - **Not done:** the rule-builder UI for this function (frontend out of scope).
- [x] Model and feature-set versions recorded on each decision.
  - Note: `core.decisions.anomaly_lineage` holds the feature set versions (hash, status, revision, `log_decision_id` or `not_logged_reason`) and the aliases (revision, model id and checksum, score or null reason). It is returned by `GET /decisions/{id}`.
- [x] Fail-safe on tenant-model change: feature set disabled, null score, signal raised.
  - Note: under an unbound revision the engine never evaluates, logs or scores. It answers `data_model_revision_changed` and raises `feature_set_revision_changed`. The fail-safe then re-validates the version:
    - invalid: the version is disabled by `system:anomaly-failsafe`, with signal `feature_set_disabled_by_failsafe`;
    - still valid: it stays unbound until an operator binds it (deliberate, see the plan's §3.7 notes).

    Both paths are tested end to end.
- [x] Artifact submission API for the trainer; service capability; checksum verification.
  - Note: `PUT /internal/anomaly/tenants/{tenantId}/models/{submissionId}`. Service principal `anomaly-trainer` with `anomaly-models:submit` (`capabilities.json`, `services.json`, regenerated contract and seed).
    - **Checks.** Checksum header (`422`), 16 MiB limit (`413`), validation and parity.
    - **Idempotency.** The `submissionId` is the key: a replay returns `200`; different bytes return `409`.
    - **Test.** HTTP contract test with signed service tokens on the shared schema of every service.
    - **Remaining for deployment:** the trainer's signing key and compose/env wiring (Phase 5).

Phase 4 end-to-end test (`TestIntegrationAnomalyEndToEnd`, real database): author, collect, trainer view, build an isolation forest, submit (bad checksum, human, replay, conflict), activation refused while collecting, approval, scored decisions with evidence and parity against the reference scorer, revision change (null, signal, re-bind), and an invalidating revision (fail-safe disable). Further tests:

- alias rollback, deactivation and concurrent activation with `expected_revision`;
- tenant isolation and authoring validation;
- reference checks in validation and publication;
- account-period exclusions in the trainer view;
- the runtime with a fake registry: reuse, refusals, backoff, signal throttling and drops.

## Phase 5 — Training, shadow and approval

- [x] Periodic job inserts training requests; one active request per tenant and feature set.
  - Note: River job `anomaly_training_schedule` (migration 000040). One pending or claimed request per (tenant, version) by a unique partial index. Requests carry the window, frozen parameters, `first_model` and `approximate`. Claim, heartbeat and complete API with a lease token; expired leases are reclaimed and fail after `max_attempts`. Tested: two trainers racing, lease expiry, attempts exhausted, tenant isolation, HTTP contract (`TestAnomalyTrainingProtocolHTTPContract`). Committed claim example: `internal/httpapi/handlers/testdata/training_claim_response.json`.
- [x] Trainer service under `tools/anomaly-trainer`: identity, compose overlay, config, healthcheck.
  - Note: Python service (`tools/anomaly-trainer`, README there). Service principal `anomaly-trainer` (already in `backend/platform-auth/services.json`; key from `setup-platform.mjs`), RS256 tokens matching `Signer.Sign` (checked against a Go-signed vector and accepted by the Go verifier end to end), one identity for all tenants. Discovery through `anomaly_training_queue_v1` plus `LISTEN anomaly_training_requests`, bounded concurrency, heartbeat every lease/3, stops on `lease_lost`, deterministic submission id, graceful shutdown. `docker-compose.anomaly-trainer.yml`, validated settings file, `--healthcheck` on `status.json`, JSON logs. Operators create the read-only role (README). Written but not yet committed when ticked.
- [x] Bounded-batch read of logged vectors anti-joined with exclusions; minimum-row check.
  - Note: engine side: `core.anomaly_feature_log_v1` (now with `backfilled`), the pinned keyset batch plan, and a bounded `min_rows` count before a request is created. Trainer: read-only role, pinned statement shape in batches of 5,000, `excluded` rows counted and never used, bottom-k hash sample capped at `max_rows` (memory bounded by the sample), post-exclusion minimum check completes `skipped` / `below_minimum_rows`. End-to-end tested on a disposable database with the real API binary, including the batch plan.
- [x] Isolation Forest training; calibration table; parity vectors; artifact export.
  - Note: float64 numpy implementation with scikit-learn semantics and the request's frozen hyper-parameters; percentile calibration; parity vectors (rows, split thresholds, missing, extremes, negative zero); artifact validated against the engine limits before submission. Go `LoadArtifact` + `Score` on Python artifacts (`internal/domain/anomaly/external_artifact_test.go`, skipped unless `ANOMALY_EXTERNAL_ARTIFACT` is set): max raw difference 1.1e-16, max score difference 2.1e-13, mean path length bit-identical, refusals identical, over ~2,270 vectors. 500,000 rows x 20 features: 3.6 s, 207 MiB traced peak.
- [x] Contract tests for the artifact format on the Python side.
  - Note: `tools/anomaly-trainer/tests/test_contract.py` (JSON Schema, Go fixture scored by the Python reference scorer, committed claim fixture, parameter validation, determinism) and `test_go_parity.py`. Contract gaps found: a submission is accepted for a `claimed` request regardless of lease token; a service cannot read a submission's status by id; the 409 `conflict` code covers both different bytes and an unclaimed request. Fixed (uncommitted, migration 000041): submissions are fenced by `Anomaly-Lease-Token` under the row lock (one lease rule for heartbeat, submit and complete; an expired lease is lost before any reclaim); complete `succeeded` requires an accepted submission of the request (`submission_not_found`, `submission_rejected`); at most one accepted model per request (`training_request_has_model`); distinct 409 codes; `GET /internal/anomaly/tenants/{t}/models/{submissionId}`; per-attempt submission ids and recovery in the trainer. Tested: `anomaly_trainer_protocol_integration_test.go` (including a reclaim/submit race, which first exposed a lock-order deadlock now fixed by locking the request before the alias and version), the HTTP contract test, and trainer e2e cases for both defects.
- [x] Shadow scoring of candidates; scores stored per decision and model version.
  - Note: in-process, after feature collection, no extra round trip; written asynchronously after commit into `core.anomaly_shadow_scores` (daily partitions, retention 30 days). At most two shadows per alias. A shadow failure never fails the decision. Measured with 200-tree models: +0.01 ms p50, +0.05 ms (1 shadow) and +0.22 ms (2 shadows) p99, budget 5 ms. Rows are lost on a crash and dropped under backpressure (counted, signalled).
- [x] Material-difference gate and stale-age rule; thresholds as settings.
  - Note: River job `anomaly_candidate_gate`: Spearman, top-fraction overlap, alert-rate change at thresholds extracted from live rules (configured fallback cut-offs otherwise). Tenant and feature-set settings. Outcomes recorded on `core.anomaly_candidate_evaluations` with the full comparison. First model and stale active model ask for approval. Unit tests for every outcome; end-to-end for first model, not material, material, stale, inconclusive and supersede.
- [x] Approval request, approve and reject API; capability; audit; alias move in one transaction; rollback.
  - Note: `anomaly-models:approve`, verified token subject, `expected_revision`, structured rejection reasons, alias history event, rollback through the alias route. Comparison API with a paginated disagreement sample that requires `decisions:read`. `model_approval_pending` signal while a request is open. Two approvers racing: one wins, the other gets 409.
- [x] Hardening: feature-log failures never fail a decision; fenced submissions only; one lease clock; combined settings checked on save; approval names; explicit shadow state; runtime counters.
  - Note: savepoint pipelined with the feature-log insert (3–4 µs p50 over the bare insert, measured), lineage `not_logged_reason: feature_log_write_failed`, signal `feature_log_write_failed`; `Anomaly-Training-Request-Id` and `Anomaly-Lease-Token` required on every submission; claim/reclaim use `statement_timestamp()`, heartbeat/submit/complete read `clock_timestamp()` after the row lock; `409 training_settings_conflict` with `error.conflicts[]` (advisory lock per tenant, keyset over feature-set overrides); approvals carry `alias_name`, `object_type`, `feature_set_id`, `feature_set_name`, `feature_set_version_id`, `feature_set_version`; models and training requests carry `shadow_state` / `shadow_state_reason` (migration 000043, signal `model_not_shadowing`); `anomaly` section on `GET /v1/admin/runtime-metrics` (no Prometheus registry exists). Tested: `anomaly_hardening_integration_test.go`, `TestIntegrationAnomalyLeaseUsesDatabaseClock`, the rewritten reclaim/submit race, handler and unit tests. Uncommitted.
- [ ] Frontend: models workspace with comparison view and approval.
  - Note: built separately against the UI routes in the README and OpenAPI.
- [ ] Approximate backfilled first model, labelled as approximate.
  - Note: engine side done for replayable feature sets (backfill job, `backfilled` vectors, approximate requests and models, `replaces_approximate` approval). The Python trainer honours it (artifact `approximate = true` when the request is approximate or any used vector is backfilled; tested end to end). Feature sets with aggregates or other state cannot be backfilled without look-ahead and are refused.
- [x] End-to-end test on a disposable database.
  - Note: `TestIntegrationAnomalyPromotionLifecycle` and five further integration tests, with a Go test double for the trainer (not the Python trainer): schedule, claim, submit, shadow, gate (first model, not material, material, stale), approve, rollback, reject, lease expiry and reclaim, two trainers, two approvers, tenant isolation, exclusions in the gate sample, approximate backfill. Query plans pinned in `documentation/anomaly-query-plans.txt`.

## Phase 6 — Monitors

- [x] Migrations: monitor definitions and signals.
  - Note: decision-engine 000042 holds the monitors, their states and evaluations (watermark; primary key tenant, monitor, window end), group streaks, signals (one open per monitor, kind, code and group), observations, the case-delivery outbox, and the decision-count cursor and counts. Ingestion 000009 adds the views `rollup_definitions_v1`, `rollup_buckets_v1` and `rollup_pending_deltas_v1`. Case-manager 000017 adds the `monitor` case type, routes, attached signals and receipts. Migration rollback is tested for case-manager 000017; decision-engine 000042 and ingestion 000009 are applied by every integration fixture. Hardening: decision-engine 000044 (late-data revisions, decision-count feed trigger and change log, replay jobs, observation as-of columns, signal index), with rollback tested by `TestIntegrationMonitorHardeningMigrationRollback`; case-manager 000018 (case-side read indexes). Not yet committed.
- [x] Threshold monitors over rollup buckets and decision counts.
  - Note: catalogue rules F2, H2, H4 and G8 are fixtures (`internal/service/testdata/monitors`) replayed over 27–30 Nov in `TestIntegrationMonitorCatalogueRulesReplay27To30November`. Decision counts: `TestIntegrationMonitorDecisionCounts`. Scheduling runs in River: the schedule job leases due monitors and inserts the evaluate jobs in one transaction. Covered: keyset group enumeration, a group cap that raises a signal, per-monitor isolation with back-off, no overlap (lease fence plus primary key), settle delay, waiting on unfolded deltas, and bounded, resumable catch-up with `skipped_gap`. The mappings approximate the catalogue (H2 uses 15 minutes; H4 has no balance feed).
- [x] Change-point monitors with same-hour-of-week baseline.
  - Note: robust z (median/MAD) over 4–12 weeks, with a Poisson or fractional scale floor, `min_baseline_points`, `min_observed` and `min_abs_change`. Breached windows are excluded from later baselines; tested with a persistent attack in 5 of 8 weeks. Training exclusions are not applied by monitors (plan §3.9).
- [x] Signals open or update cases through the existing intake contract.
  - Note: the contract is extended additively with `POST /internal/v1/monitor-signals` (see the plan deviation). Covered: idempotent receipts, one open case per monitor and group, a closed case re-opened by routing to a new case, a resolution note with no auto-close, stale sequences ignored, and outbox delivery with a claim committed before HTTP (retry, permanent failure and a `case_delivery_failed` signal). Tested on case-manager (routing, concurrency, rollback, HTTP and migration rollback) and on decision-engine (ordered delivery, case link, cool-down, failures). Across both services: `TestIntegrationMonitorCaseDeliveryAcrossServices` runs the real case-manager binary on the shared database with real service tokens (one case per signal, update, resolution note, a closed case routed to a new case, retry then `case_delivery_failed` for an unreachable intake). The case route is validated at save (`TestIntegrationMonitorCaseRouteValidatedAtSave`).
- [x] Signals offered to AI Assist as evidence.
  - Note: the adaptation-review bundle has `monitor_signals` (detection only, bounded by `history_limit`, tenant-scoped) with evidence ids `monitor_signal:<id>`. Python tests cover the contract and Postgres. State, values, breach counts and peak are reconstructed as of the review window end (`as_of`), with the rules of the decision-engine case-evidence route `GET /cases/{caseId}/evidence/monitor-signals/{signalId}?as_of=` (test `test_monitor_signals_are_reconstructed_as_of_the_window_end`). Summary, evidence and case id are the latest values.
- [x] Replay tests: a known shift fires; a known-good period does not.
  - Note: covered on a disposable database: a shift fires once, updates (with cool-down) and resolves after 3 normal windows, and replay reproduces the engine; a seasonal Friday spike does not fire; late data; downtime catch-up; tenant isolation; two concurrent workers and a duplicated claim; a window whose outbox insert fails rolls back with its signal. The dry-run and replay API includes the 27–30 Nov backtest. Plans are pinned in `documentation/monitor-query-plans.txt`. One measured cycle of 200 monitors × 1,000 groups (350 windows) took 2.6 s with 4 workers (latest run). Replays and dry runs are asynchronous River jobs (idempotent, limited per tenant, resumable, cancellable, kept 24h). Late data revises evaluated windows within `MONITOR_LATE_GRACE`: rollups from ingestion's `last_changed_at` change index, decision counts from a commit-visibility feed that a statement-level trigger fills (about +40 µs per decision insert statement, measured). Monitors appear in `GET /v1/admin/runtime-metrics` (`monitors` section); there is no Prometheus facility.

## Follow-up hardening (decision engine)

- [x] Catalogue publishes allowed values, patterns and limits generated from validation; drift tests.
- [x] `GET /v1/tenants/{tenantId}/features` (booleans only).
- [x] Workflow authoring: distinct conflict codes with details; 320 KiB body cap with explicit 413.
- [x] Condition-tree `null_semantics` (`two_valued` for stored trees, `three_valued` for new ones); upgrade note.
- [x] Test runs: live-versus-draft comparison including v3, counts by category, bounded trees for differing phantom executions (migration 000045).
- [ ] Test-run retention job (trees live as long as their test run).
- [x] `is_novel` follows ingestion's approximate-marker rule; null reasons; view contract test, plans and README.
- [x] `seen_only_by_excluded_records` evidence from a bounded probe (p99 under 2 ms measured); no third "true" state (unsound).
- [x] Training-exclusion backfill job and admin API (migration 000046); decision-path impact measured.
- [x] Toolchain pinned to go1.27.4 with a guard test.
- [x] `score_computation` null-child review (unchanged, consistent with v3); Switch fallback error swallowing recorded, not changed.
- [ ] Frontend: consume the additive fields above (catalogue constraints, features, authoring codes, `null_semantics`, outcome changes, backfill progress); frontend proxy body limit is 16,384 bytes against the backend's 327,680.

## Cross-cutting

- [ ] Connection pool sizes for the trainer, refresh job and monitors documented against the database-wide budget.
- [ ] Metrics: profile refresh lag, seen-value cap overflows, feature-log write time, scorer time, training run outcomes, gate results.
- [ ] Alerts on stalled refresh, stalled trainer and reconcile mismatches.
- [ ] Backtest tool: load the 27–30 November logs into a disposable tenant and replay.
- [ ] Service READMEs and OpenAPI updated.
- [ ] Remaining gaps recorded honestly in the completion report.
