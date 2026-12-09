# AI Assist verification results

Verified: 2026-11-30 (UTC). Implementation and verification checklist items are
complete. Application deployment has not been performed.

## Results

| Check | Result |
| --- | --- |
| Python reviewer suite | 45 passed, including 10 disposable-PostgreSQL integration tests; none skipped |
| Decision service | `go test ./... -count=1` and `go vet ./...` passed |
| Final adaptation checks | Current-authority review, concurrent approvals, atomic rollback, metadata-preserving revisions, stale baselines and draft availability passed |
| Frontend | TypeScript, changed-file ESLint and production Next.js build passed |
| Browser contracts | 12 passed: eight AI Assist cases and four existing decision-detail cases |
| Retained API/UI integration | Passed with signed human JWT, real identity SQL authority, real evidence reads and exactly one native draft; approval persisted after refresh |
| OpenAPI | YAML parsed; all 15 implemented adaptation route methods documented |
| Actual Codex | Schema-4 output passed first attempt with two observations, one proposal and no backend warnings on the synthetic 200,000-transaction fixture |

The actual Codex artifacts are in
`.local/adaptation-test/smoke-20261130T153527Z`. Its published output and raw model
response were revalidated against the final contract. No application data was
sent to Codex during these checks.

## Cases verified

- Tenant-scoped reads, capability checks and current SQL mutation authority.
- Required revision/version, nonblank reasons, strict command fields and idempotency.
- One approval wins a race; receipt/write failure rolls back draft and feedback.
- Approval creates an unpublished native draft and does not change a live pointer.
- Existing stable rule identities, groups, schedules and semantics are preserved;
  unsupported side configuration and stale baselines are blocked.
- Created draft availability is accurate after owner deletion; audit remains.
- Frozen allowlisted request/evaluation evidence remains faithful and source typed.
  Statistics are not displayed as fabricated transaction payloads.
- JSON property order does not produce a false AST change; large numbers retain
  exact comparison behavior.
- Safe persisted progress, explicit event-budget compaction and lost-lease guards.
- Bounded, resumable backfill without checkpoint advancement or invented snapshots.
- Exact-configuration deduplication preserves each run's own support links.
- Revision requests retain exact prior content and yield linked immutable proposals
  or explicit no-change outcomes. Populated resolution audit blocks unsafe rollback.
- URL-safe finding identifiers, URL-backed dates/entity filters, unauthorized UI,
  accessible review fields, conflict text preservation, focus restoration and
  responsive layout.

## Indexed-read measurements

`TestAdaptationPaginationAndPlans` used a fresh disposable database with real owner
migrations and recorded `EXPLAIN (ANALYZE, BUFFERS)`:

| Key-selection query | Dataset | Plan | Observed execution |
| --- | --- | --- | --- |
| Latest 25 tenant run IDs | 10,001 runs | Index-only scan on `adaptation_runs_queue_idx` plus incremental sort | 0.113 ms |
| Latest 25 suspicious finding IDs in seven days | 14,400 synthetic findings across 30 days | Index-only scan on `adaptation_observations_category_idx` | 0.115 ms |

These are individual local key-selection measurements, not complete HTTP endpoint
latency or a production capacity benchmark. Live peak-hour transaction queries,
rule fan-out and the shared connection budget still require deployment measurements.

## Test isolation and delivery state

SQL tests create/drop their own databases using an explicitly supplied test root.
The retained browser fixture stops itself after the final request and removes its
database. Fixture endpoints exist only in Go `_test.go` source. Application stacks,
active scenarios and real transaction data were not modified.

The selected `postgres-dev` stack previously reported WAL errors. Application
migration/rebuild, role grants, signing-key/runtime provisioning and scheduling
remain operator deployment steps; see [operations](AI_ASSIST_OPERATIONS.md).
Historical replay, empirical score calibration, semantic proposal similarity and
an in-product scheduler are outside this implementation.

Related documents:

- [Completed checklist](AI_ASSIST_TODO.md)
- [Operations and deployment](AI_ASSIST_OPERATIONS.md)
- [Implementation plan](AI_ASSIST_API_AND_FRONTEND_IMPLEMENTATION_PLAN.md)
- [Worker guide](RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md)
