# AI Assist implementation checklist

Started: 2026-11-30. Source: [implementation plan](AI_ASSIST_API_AND_FRONTEND_IMPLEMENTATION_PLAN.md).
Check boxes record implemented and verified work, not deployment assumptions.

All 44 implementation/verification items are complete. See [verification results](AI_ASSIST_VERIFICATION_STATUS.md) and [operations](AI_ASSIST_OPERATIONS.md).

## 1. Contracts and persistence

- [x] Add indexed run/proposal metadata and projection-version tracking.
- [x] Add tenant-scoped observation, evidence and entity projections.
- [x] Add canonical proposal occurrence and observation links, including duplicates.
- [x] Add bounded persisted progress and safe failure metadata.
- [x] Add immutable command receipts and draft materialization records.
- [x] Add tenant-consistent constraints and rollback protection.
- [x] Add resumable bounded historical projection backfill.
- [x] Register human adaptation read/review/approve capabilities and current-authority checks.

## 2. Backend reads

- [x] Implement typed domain/read contracts and filter-bound keyset pagination.
- [x] Implement summary, run list/detail/events/attempts/proposals endpoints.
- [x] Implement observation list/detail/evidence endpoints and indexed entity filters.
- [x] Implement proposal list/detail/feedback endpoints with saved baseline/scoring.
- [x] Return safe error categories, legacy/unavailable projection states and no raw diagnostics.
- [x] Register tenant-scoped human routes and document OpenAPI contracts.

## 3. Review commands

- [x] Implement strict feedback parsing, reasons, expected review version and idempotency.
- [x] Implement reject/request-revision state transitions with authenticated actor.
- [x] Implement current model/aggregate validation before approval locks.
- [x] Implement atomic owner-authorized scenario/draft/rule creation with approval receipt.
- [x] Preserve revision rule identities/configuration and reject unsupported side configurations.
- [x] Handle stale baselines, concurrent reviewers, duplicate commands and rollback.
- [x] Provide native editor links without publication effects.

## 4. Worker integration

- [x] Persist safe stage/attempt progress without sending prompts/errors to browser data.
- [x] Save output projections/occurrence links atomically with completion/checkpoint.
- [x] Prioritize unresolved revision requests with bounded exact proposal context.
- [x] Add versioned explicit follow-up proposal lineage and no-change handling.
- [x] Preserve existing evidence allowlists, lease recovery and scoring guardrails.

## 5. Frontend

- [x] Add capability-aware AI Assist sidebar navigation and authenticated route scope.
- [x] Add typed API client using the existing authenticated decision proxy.
- [x] Add overview with latest run, pending proposals and coverage.
- [x] Add URL-filtered observation list and detail with transaction evidence inspector.
- [x] Add proposal queue/detail with baseline comparison, rule logic and scoring explanation.
- [x] Add review dialogs, reasons, conflicts, history and native draft navigation.
- [x] Add run history/detail with incremental progress and per-attempt validation/usage.
- [x] Implement loading/empty/partial/legacy/error/permission states and responsive accessibility.
- [x] Scope query caches to session/tenant and stop polling on terminal/hidden states.

## 6. Verification and delivery

- [x] Test migration compatibility, rollback/reapply and resumable backfill in disposable PostgreSQL.
- [x] Test read pagination, evidence fidelity, duplicates and cross-tenant isolation.
- [x] Test approval/review concurrency, idempotency, stale baselines and atomic rollback.
- [x] Test worker progress, generation lineage and feedback collection.
- [x] Run Python regression suite, Go tests/vet and frontend type/lint/build checks.
- [x] Add browser tests for AI Assist and run existing affected decision UI checks.
- [x] Exercise retained synthetic API/UI flow without application database writes.
- [x] Measure representative indexed query plans and record verification evidence.
- [x] Update operator docs and implementation status; list deployment prerequisites honestly.

## Deployment state

Application migration, role grants and production scheduling are separate from
source implementation. The previously selected postgres-dev stack has unresolved
WAL errors; do not apply migrations or run destructive tests there.
