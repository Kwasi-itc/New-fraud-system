> Authentication configuration has changed. Follow the [current platform authentication guide](../../docs/authentication/README.md); static-token and auth-opt-out examples below are historical and no longer work.

# Case Manager Service

Identity update (2026-10-06): Docker uses the [platform auth service](../auth-service/PLATFORM_AUTH.md).
The browser holds an opaque session; Next resolves it privately to a signed,
short-lived human credential. `USER_REQUIRE_SESSION=true` requires session/version
claims and current identity checks. Auth schema migration runs before Case Manager;
human mutation transactions acquire identity locks before domain locks, enforcing
committed suspension, role change and logout. Case roles and inbox permissions
remain Case Manager responsibilities. Provision real operator UUIDs using the
linked setup guide; arbitrary actor strings are rejected by strict inbox admission.

Phase 1 implements the correctness and authorization foundation in the shared application PostgreSQL database. This service owns the case_manager schema. This document covers Phase 1 contracts; see the [implementation plan](../../CASE_MANAGEMENT_IMPLEMENTATION_PLAN.md) for current progress on subsequent phases and the [intake contract](INTAKE_CONTRACT.md) for reliable integration behavior.

## Implemented behavior

- Commands atomically commit case changes, links, contributors, audit events, and pending outbox records. Failed writes roll back; relationship read failures are returned.
- Mutations explicitly lock cases. Inbox validation uses shared locks; archive/membership changes use exclusive locks. Independent case creation remains concurrent. Detail/event reads hold shared case/inbox locks through authorization and relationship reads.
- Tenant/inbox authorization applies in services and SQL list filters. Queue tags load in one batch. Indexed decision/screening lookup includes snoozed cases.
- Names, UUIDs, enums, actions, assignees, active destinations, and snooze dates are validated. Errors expose sanitized error/code fields. PATCH null clears escalation inbox, review level, or boost; omission preserves them. Empty review/boost strings also clear for compatibility.
- Human investigation actions record contributors, advance pending cases, self-assign eligible members, and clear attention boosts atomically. Explicit assignment/unassignment preserves the requested assignee and records the contributor. Integrations do not impersonate humans.
- The legacy source attachment endpoint requires source_file_id referencing screening evidence connected to the case by screening or decision. Metadata comes from the owning schema; arbitrary storage keys are rejected. Native case evidence now uses the Phase 4 upload/finalize/download endpoints described below.
- Monitor signals from the decision engine open, update and annotate decision-less cases of type `monitor` through `POST /internal/v1/monitor-signals` (one open case per monitor and group; resolutions append a note and never close a case). See the intake contract, "Monitor signals" (migration 000017).
- Monitor cases on the case queue and the case overview carry an additive, bounded `monitor` summary (latest attached signal, its evidence `observed`/`expected`/`threshold`, and counts capped at 100). A case's attached monitor signals page beyond the 100 returned by `GET /cases/{caseId}` through `GET /v1/tenants/{tenantId}/cases/{caseId}/links/monitor_signals`. See "Monitor signals on cases" below (migration 000018).
- Unimplemented background actions return 501. Pending outbox rows do not imply delivery. See the intake contract for callback behavior added after Phase 1.

## Authentication

Real accounts, browser sessions and the operator directory are planned in the
[auth-service tracker](../auth-service/IMPLEMENTATION_TODO.md). The
[integration contract](../auth-service/CASE_MANAGER_INTEGRATION.md) documents
consumer changes, revocation, assignment eligibility and migration requirements.
That folder now includes a tested [identity inventory tool](../auth-service/PREFLIGHT.md)
but does not yet provide an identity runtime.

The API fails startup unless both identity contracts are configured:

| Variable | Required value |
| --- | --- |
| USER_JWT_ISSUER | Exact trusted issuer |
| USER_JWT_AUDIENCE | Audience intended for this API |
| USER_JWT_KEYS_FILE | Mounted JSON file mapping key IDs to PEM RSA public keys |
| SERVICE_AUTH_MODE | token |
| SERVICE_AUTH_TOKEN | Secret of at least 32 bytes, supplied through deployment secrets |
| SERVICE_AUTH_TENANT_IDS | Comma-separated explicit tenant UUID allowlist; no wildcard |

Human /v1/tenants/... requests require a Bearer JWT: RS256, allowlisted kid, RSA key of at least 2048 bits, iss, aud, sub, iat, exp, tenant_id, and roles containing case_investigator or case_manager_admin. nbf is enforced when present; clock tolerance is 30 seconds. Tenant claims must match the requested tenant. Key files support current/next keys; restart replicas to reload rotated keys. Configure the identity provider or trusted identity gateway to issue these claims. This service neither supplies login nor mints tokens; private signing keys never belong here.

Tenant admins manage inboxes, tags, and membership and can inspect their tenant's cases. Investigators see only member inboxes. Assignees, including admins, must be destination inbox members. Admins are not automatically assigned unless members. Membership subjects must match stable identity-provider sub values; there is no shared user directory to verify arbitrary subjects against.

Membership endpoints use /v1/tenants/:tenantId/inboxes/:inboxId/users: GET lists users; PUT /:userId accepts {"auto_assign_enabled":false}; DELETE /:userId removes membership. Removal conflicts while the member is assigned an open case; reassign/unassign first. Membership changes have atomic inbox audit/outbox records. X-Actor-ID never establishes identity.

Service Bearer tokens work only on /internal/... and /v1/screening-events/..., with tenant allowlists enforced by the service. The producer inbox read route is GET /internal/v1/tenants/:tenantId/inboxes/:inboxId. Screening API/worker clients send the configured token and report missing URL/token as errors. Never expose service tokens to browsers. Callback reviewer IDs do not establish human identity.

## Shared database and migrations

All services use the same logical database. Apply real owning-service migrations in this tested order: data-model, ingestion, decision-engine, screening, then case-manager. Each service retains its own migration tracking. Run go run ./cmd/migrate up from each service using the shared DATABASE_URL.

Runtime ownership validation uses tenant-qualified core.decisions and screening tables. Case-manager never writes another service's tables. Decision scenario/object metadata is authoritative. See the intake contract for grouping and delivery semantics added in Phase 2.

Migrations 000002/000003 reject orphan/cross-tenant relationships without deleting data; repair reported data before retrying. Local relationships have composite tenant foreign keys. Source references are validated on attachment without cascading foreign keys into another service's retention lifecycle. Historical metadata is preserved. Legacy files have no verified source provenance and are not retroactively certified.

Migration DDL is transactional and lock-bounded. Schedule indexes and constraint validation during a maintenance window on large existing datasets. If a version becomes dirty, inspect and repair its state before changing the recorded version. Down migrations preserve case data, membership audit history, and source provenance; re-upgrade is tested.

## Shared resource budget

| Setting | Default |
| --- | --- |
| DB_POOL_MAX_CONNS | 8 per process, allowed 1–100 |
| DB_STATEMENT_TIMEOUT | 10s |
| DB_LOCK_TIMEOUT | 3s |
| DB_IDLE_TRANSACTION_TIMEOUT | 15s |
| Connect / request deadlines | 5s / 15s |
| Minimum pool size | 0 |

Pool lifetime is 30 minutes with jitter; idle expiry is 5 minutes. SQL timeout overrides accept 1ms–1m; request deadlines still bound API work.

Budget all service API/worker replicas together: their maximum connections plus migration/admin connections and operational reserve must fit PostgreSQL's available slots. Eight is a case-manager cap, not an allocation guaranteed for every deployment. Keep worker concurrency within its pool and CPU/I/O budget. Before enabling traffic, measure mixed service workloads and observe pool acquire duration/canceled acquisitions, pg_stat_activity lock waits, CPU/I/O, and request latency. Isolated tests do not certify production capacity.

## Verification

### Structured operational logs

API and worker write JSON to stdout with `service`, `component`, `event` and
severity. `LOG_LEVEL` is honored (`debug`, `info`, `warn`, `error`); Compose maps
workspace-root `CASE_LOG_LEVEL` to both processes. Local development can use
`CASE_LOG_LEVEL=debug`; use `info` for routine operation. Invalid levels emit a
warning and fall back to info. These logs supplement persisted case history.

- HTTP: generated `X-Request-ID`, method, route template, validated resource IDs,
  authenticated actor, status, response size and elapsed time. Successful health
  probes are debug; 4xx are warning; 5xx are error. Unknown raw paths, query
  strings, bodies, cookies and headers are excluded. Panic recovery emits a
  stack without the panic value or a request dump.
- Operations: classified rejections and PostgreSQL SQLSTATE; correlated debug
  transaction duration and committed case/decision IDs and lifecycle state.
  Bulk item logs include operation identity, success, replay and failure class.
  Commit logs are emitted after commit returns successfully; they are not a
  replacement for atomic audit events.
- Worker: configuration, queue/job/attempt identity, start/stop, maintenance
  duration, committed wake/assignment counts, failing stage and pool usage.
  Idle cycles and pool snapshots are debug; useful maintenance work is info.
- Outbox: claim at debug; persisted delivery at info; retry at warning; exhausted
  delivery at error. Includes event/tenant/aggregate identity, attempt, HTTP
  status, elapsed time, retry delay and whether a retry remains scheduled.
  A failed acknowledgement is logged separately because the remote receiver
  may already have accepted the event. Payloads, receiver URLs, response bodies
  and auth tokens are excluded; database messages/details are replaced with
  error class/type and SQLSTATE. No full-backlog count runs every poll.

`outbox.disabled` means `CASE_OUTBOX_PUBLISHER_URL` is empty. Assignment and
snooze maintenance continue, and outbound events remain durable. Configure a
real receiver implementing the investigator contract to enable delivery; do not
point this setting at the case API or a discard endpoint. Inspect pending events:

```powershell
docker compose exec case-manager-worker /app/outbox -tenant <tenant-uuid> -status pending
docker compose up -d --build --no-deps case-manager-service case-manager-worker
docker compose logs -f --tail=200 case-manager-service case-manager-worker
```

The first command is read-only. The second rebuilds and recreates only the API
and worker to apply code and logging-level changes; run it after the stack's
migrations have completed. This does not configure a receiver or sign-in flow.

### Training-state callbacks to the decision engine

Migration `000016_training_state_events` adds triggers that record one
training-state event per (case, decision) whenever a decision is linked,
transferred (unlinked), or its case is closed or reopened, atomically with the
mutation and its audit event. A dedicated worker lane (not the generic outbox)
delivers them to `POST {TRAINING_STATE_DECISION_ENGINE_URL}/internal/case-training-state`
with a signed `case-manager-worker` service token (capability
`training-exclusions:case-events`), per-decision ordering, backoff, a terminal
`failed` state and replay. It is disabled (events stay pending,
`training_state.disabled` logged) until `CASE_TRAINING_STATE_DECISION_ENGINE_URL`
is set in Compose; the decision-engine receiver exists (decision-engine
migration `000038`), so set it once that migration and the service keyring are
deployed. Inspect, replay or backfill with
`/app/outbox -lane training-state -tenant <uuid> ...`. The receiver contract,
outcome values and operations are in [TRAINING_STATE_CONTRACT.md](TRAINING_STATE_CONTRACT.md).

### Running tests

Run go test ./... and go vet ./... in this module and screening-service.

PostgreSQL tests are skipped unless CASE_MANAGER_TEST_DATABASE_URL points to a dedicated test instance with database-creation privileges. Each test creates and drops only a unique test database, applying real owning-service and case-manager migrations. No application database is migrated.

Coverage includes HTTP/JWT identity, tenant/inbox denial, actor spoofing, assignment eligibility, investigation effects, authoritative source ownership, injected link/contributor/audit/outbox failures, concurrent edits, shared inbox validation versus archive, pool/lock limits, and migration preflight/down/up preservation. Screening client tests check authentication and missing configuration errors.

On disposable PostgreSQL 18, a 1,201-case / 1,201-decision-link fixture used exactly two queue queries for 10, 100, and 500 rows. One sample local run took 50.8ms (including initial connection), 4.5ms, and 7.1ms respectively. Decision lookup used case_decisions_lookup_idx with an index-only scan and approximately 0.31ms execution. These establish bounded query count and index use, not production throughput guarantees.

Reproduce measurement tests with the test database variable set:
go test ./internal/store/postgres -run 'TestPostgres(BoundedQueue|SharedDatabase)' -v

## Investigator workspace

Phase 3 adds the live Cases UI and authorized paginated queue/history APIs, transactional close-with-findings, and configured escalation. Apply migration `000005_workspace_indexes` before rollout. See the [investigator contract](INVESTIGATOR_CONTRACT.md) for identity integration, runtime settings, supported operations, query costs, and verification limits. Live sign-in/provider integration remains pending.

Phase 4 adds automatic assignment with per-member capacity, transactional snooze expiry, inbox SLAs, bounded evidence upload/finalize/download, bulk operations, tag administration and leased outbound delivery. Apply case migrations 000006–000008 and the case-owned River schema using `/app/migrate up` before starting the new API/worker. Compose enables `case-manager-worker` with four pooled connections; outbound delivery remains disabled until its publisher URL is configured. `/app/outbox` provides tenant-scoped failure inspection and replay. The [investigator contract](INVESTIGATOR_CONTRACT.md#phase-4-queue-operations) specifies capacity, SLA, file retention, partial-failure and retry semantics. Identity-provider deployment and mixed-service load verification remain open.

## Monitor signals on cases

Migration `000018_monitor_case_reads` (apply after 000017) adds two indexes on `case_manager.case_monitor_signals` and teaches `case_manager.authorize_case_access_v1` the owner `monitor`. All changes below are additive.

**Queue and overview summary.** `GET /v1/tenants/{tenantId}/case-queue` (each case in `cases`) and `GET /v1/tenants/{tenantId}/cases/{caseId}/overview` (`case`) include `monitor` for cases of type `monitor` that have an attached signal; the field is absent otherwise:

```json
"monitor": {
  "signal_id": "uuid", "monitor_id": "uuid", "monitor_name": "h4_payouts",
  "group_field": "merchant_id", "group_key": "merchant-7", "severity": "high",
  "state": "open|resolved", "resolution": "returned_to_normal (omitted when empty)",
  "last_event": "opened|updated|resolved",
  "first_window_start": "RFC 3339 (omitted when null)", "last_window_end": "RFC 3339 (omitted when null)",
  "windows_breached": 3, "observed": 25, "expected": null, "threshold": 20,
  "summary": "merchant_id=merchant-7 count …", "updated_at": "RFC 3339",
  "signals": 1, "open_signals": 1, "signals_capped": false
}
```

It describes the case's most recently updated attached signal as last delivered by the decision engine (`observed`, `expected` and `threshold` are numbers from that event's evidence, or null). `signals` counts attached signals up to 100 (`signals_capped` is true beyond); `open_signals` counts open signals among the 100 most recently updated attachments (open signals are refreshed by every evaluated window, so they sort first). The queue reads the summaries of a whole page in one statement (no per-case query, no history); the overview uses the same statement for one case.

**Paging attached signals.** `GET /v1/tenants/{tenantId}/cases/{caseId}/links/monitor_signals?limit=&cursor=` (capability `cases:read`, inbox membership as for the other relationships) returns `{"items": [CaseMonitorSignal…], "next_cursor": "…"}`, newest attachment first (keyset on `created_at`, `signal_id`; `limit` 1–500, default 50). Items have the same fields as `monitor_signals` in `GET /cases/{caseId}`, which still returns at most 100.

**Evidence authorization.** `authorize_case_access_v1(..., owner_name => 'monitor', resource_ref => <signal id>, ...)` allows a case reader (inbox member, or `cases:access-all`) to read a monitor signal only while it is attached to that case. Decision-engine uses it through `platformauth.CaseEvidence` for its case evidence route for monitor signals. Before 000018 the owner is unknown and access is denied. The down migration restores the 000015 function body and drops the indexes.

**Query plans.** Pinned by `TestMonitorCaseReadQueryPlans`; recorded in `documentation/monitor-query-plans.txt`. The summary uses `case_monitor_signals_case_updated_idx (tenant_id, case_id, updated_at DESC, signal_id DESC) INCLUDE (state)` (one descent plus two index-only scans of at most 101/100 entries per case); the page uses `case_monitor_signals_case_created_idx (tenant_id, case_id, created_at DESC, signal_id DESC)`.

**Read contract used by decision-engine monitor authoring.** Decision-engine validates a monitor's `case.inbox_id` when the monitor is saved with the same shared-database read its workflow authoring already performs (`workflowInbox` in decision-engine `internal/store/postgres/workflow_authoring.go`):

- `SELECT id FROM case_manager.inboxes WHERE tenant_id=$1 AND id=$2 AND status='active'` — the inbox exists for the tenant and is active;
- for actors without `cases:access-all`, `SELECT user_id FROM case_manager.inbox_users WHERE tenant_id=$1 AND inbox_id=$2 AND user_id=$3` — the author is a member.

Columns relied on: `case_manager.inboxes (tenant_id, id, status)` with status value `active`, and `case_manager.inbox_users (tenant_id, inbox_id, user_id)`. These are read-only; any rename, status vocabulary change or move of these columns must be coordinated with decision-engine (workflow authoring and monitor authoring). Save-time validation does not replace delivery-time checks: an inbox archived or deleted later still makes the monitor-signal intake reject the delivery, which decision-engine reports as `case_delivery_failed` (a missing inbox, 404, is retried for up to 72 hours; an inactive one, 400, fails at once; both can be re-driven after the inbox is fixed, see decision-engine README "Case delivery recovery").

**OpenAPI.** `internal/httpapi/openapi.yaml` documents the monitor-signal intake, the case queue, case detail, overview and links. `TestOpenAPIDocumentedRoutesExist` checks that subset against the registered routes and that every reference resolves; the document's description lists the routes not yet documented. Case-manager has no HTTP route for training state (it only sends events to decision-engine; see TRAINING_STATE_CONTRACT.md).

## Initial investigator review

The case workspace now uses human-authenticated owner review commands. See [the investigator review contract](../investigator/README.md) for API semantics, migration order, shared Docker build context, trusted JWT configuration, and synchronization limitations.

## Open case counts (dashboard)

`GET /v1/tenants/{tenantId}/case-counts` requires `cases:read` and a human
user. It returns `open` (status other than `closed`) and `unassigned` (open
with no assignee) in the inboxes the caller may access. Administrators with
`cases:access-all` see every inbox; everyone else sees only the inboxes they
are a member of, as in the queue.

- **Capped counts:** each count reads at most 10,000 index entries (cap + 1).
  A count above the cap returns `9999` with `capped: true`, and the UI shows
  "9,999+".
- **Index:** both counts are index-only scans of the existing
  `cases_open_assignee_idx`, so no migration was needed. The plan for 10,054
  open cases (about 3 ms) is in `documentation/case-counts-query-plan.txt`.
- **Callers:** the frontend reads this through its `/api/cases` proxy, so the
  decision engine does not query case-manager tables.
