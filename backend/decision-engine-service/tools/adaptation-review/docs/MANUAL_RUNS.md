# Manual review requests from AI Assist

AI Assist's **Run review** button queues a tenant-scoped review through the Go
decision API. The Python review service executes it in the background. The HTTP
request returns promptly with `202 Accepted`; it does not execute Codex inside
the web/API process. Queue rows survive service restarts.

## API

```http
POST /v1/tenants/TENANT_UUID/adaptation/run-requests
Authorization: Bearer HUMAN_ACCESS_TOKEN
Content-Type: application/json
Idempotency-Key: NONZERO_UUID

{}
```

The signed human identity must have both `adaptation:read` and `adaptation:run`.
Current SQL authority is checked inside the enqueue transaction, including for
idempotent replays. Tenant and actor come from verified authentication. Caller
supplied actors, scoring settings and shell commands are rejected. Review ranges
are accepted only through the two validated timestamp fields below.

An empty object keeps the existing latest-hour behavior. To review a selected
transaction period, send both bounds:

```json
{
  "window_start": "2026-11-30T12:10:00Z",
  "window_end": "2026-11-30T12:30:00Z"
}
```

This reviews `[12:10,12:30)` UTC on November 30: the start is included and the end
is excluded. Bounds use whole-minute UTC precision (seconds must be zero), the
span is 1 minute to 24 hours, and the end cannot extend into a future/incomplete
minute. RFC3339 timezone offsets are normalized by the server; the frontend
explicitly labels inputs as UTC. A date can be historical; each request covers
at most one day. These fields select evidence time, not a future execution time.

The response contains the request `id`, `status`, `requested_by`, `created_at`,
and eventual `started_at`, `finished_at`, `run_id` and safe `failure_code`, plus
`window_start`/`window_end` when explicitly selected.
The same actor/idempotency key returns the same request, including after it
finishes. Reusing a key with a different range returns `409 idempotency_conflict`.
A second independent request while one is queued or running returns
`409 run_already_requested`. Authentication/authority errors return 401/403;
invalid bodies/keys return 400; missing storage returns 503.

```http
GET /v1/tenants/TENANT_UUID/adaptation/run-requests?limit=25&cursor=OPAQUE_CURSOR
GET /v1/tenants/TENANT_UUID/adaptation/run-requests/REQUEST_UUID
GET /v1/tenants/TENANT_UUID/adaptation/runs?trigger_source=manual
GET /v1/tenants/TENANT_UUID/adaptation/runs?trigger_source=scheduled
```

Reads require `adaptation:read`, remain tenant scoped/private and use existing
keyset pagination. Request states are `queued`, `running`, `completed`, `failed`.
Run metadata includes `trigger_source`, `request_id` and the requesting actor.
Source values are `manual` for queued human requests, `scheduled` for service
sweeps, `cli` for operator launches, and `legacy` when old source metadata was
not recorded. Historical runs are not assumed to be scheduled.

The browser uses the existing same-origin decision proxy, which enforces the
session tenant and request origin and forwards the idempotency key. Raw runtime
diagnostics, prompts, credentials and artifact paths are not exposed by this API.

## Scheduling guarantees

- Default manual reviews select the latest eligible completed hour **as of request
  creation**, using the worker's ingestion delay. With a five-minute delay, a
  request at 10:31 UTC reviews `[09:00,10:00)`; one at 10:02 reviews `[08:00,09:00)`.
  They do not include the incomplete current hour or use transaction payload time
  as a replacement for source creation timestamps.
- Explicit ranges retain the exact selected bounds even when dispatch is delayed.
  A recent completed period waits until the configured ingestion delay has elapsed;
  waiting does not consume a worker startup attempt. For example, `[09:00,10:00)`
  requested at 10:02 with a five-minute delay is eligible at 10:05. This readiness
  rule does not change when the recurring automatic sweep is scheduled.
- A selected range produces one review with bounded examples and source statistics
  for exactly `[window_start,window_end)`. It does not send every transaction to
  Codex. `statistics.requested_window` contains scoped totals and cited groups;
  `window.samples_from` records the sample lower bound. The configured overlap
  recomputes full historical hourly buckets and remains visible as
  `collection_from`. History is separate context ending at `coverage.history_to`,
  the preceding UTC hour boundary; partial hours are never stored as full buckets,
  and an already cached bucket extending beyond the selected end is excluded.
  Current active rules are inspected alongside captured historical evaluations;
  a historical range does not claim to replay historical rule configuration.
- Human proposal feedback for a manual review is bounded by the request creation
  time, rather than the older transaction window's end. Later rejection reasons
  therefore remain available when reviewing historical activity. The evidence
  records this separately as `window.feedback_as_of`.
- Manual completion saves observations/proposals and records its request/run
  link atomically. It never advances or resets `last_completed_end`.
- Automatic work retains its UTC timer, normal checkpoint and catch-up limit.
  If manual work held a tenant lease during a sweep, manual completion signals
  a due-work recheck without shifting the next scheduled timer.
- Both paths use the same tenant lease, AST/scoring checks, proposal deduplication,
  feedback history, progress events and readable reports. They cannot run Codex
  concurrently for the same tenant. A manual run can therefore produce duplicate
  proposal occurrences linked to an existing saved proposal, as normal.
- A FIFO capacity gate shares `max_concurrent_tenants` across scheduled and
  manual processes. Manual requests wait for capacity; they do not bypass the
  shared database/Codex budget. Actual start time can be delayed by existing work.
- A separate manual dispatcher listens for PostgreSQL notifications between
  automatic sweeps. The Go API sends an empty wake-up notification in the enqueue
  transaction; PostgreSQL delivers it only after commit. With free capacity and
  ready data, dispatch starts promptly rather than waiting for the hourly timer.
  Notifications are hints, not jobs or tenant data: durable queue rows remain the
  authority. A startup scan, fallback checks at `poll_seconds`, and listener
  reconnection recover requests after an offline worker or a lost notification.
  Ready requests drain without a polling delay between them.
  The dispatcher reserves one request only after capacity is available. Reservations
  use short `FOR UPDATE SKIP LOCKED` transactions and a 60-second startup retry
  delay; no database lock spans a model call.
- Startup failures retry at most three times. A worker that started and then
  failed leaves a failed request and unchanged automatic checkpoint. Expired
  worker leases are recovered into explicit failed history. The user can queue
  a fresh request after a terminal failure; a terminal idempotency replay does
  not silently start another run.

The connection budget is up to the configured worker count, one automatic
discovery connection, one dedicated notification listener, and one short-lived
manual-dispatch connection per replica,
plus existing helper/API database usage. Per-replica concurrency limits still
apply when scaling the managed service.

## UI

AI Assist opens **Run history**, without a global tab bar. Each run opens its
own **Overview**, **Observations** and **Proposals** navigation. Date, status and
source filters apply to the paginated history; observation and proposal requests
always retain the selected run ID. Entire table rows open their records, with a
native title button providing the same action from the keyboard. Observation
views request `order=confidence_desc`: high, medium, low, then any unrecognized
legacy confidence. The database applies this order before pagination; equal
confidence is ordered by creation time, run ID and observation ID descending.
The overview uses the same order before selecting its three findings. Category
labels such as Coverage gap appear as tags beneath each observation title.
Chronological API ordering remains available when `order` is omitted. Cursors
are bound to their ordering and filters; use Start from first page for an older
cursor. The two additive confidence-order indexes are built concurrently in
separate service migrations to avoid blocking writes during index creation. Existing
`/ai-assist/runs` and proposal links remain usable.

Users with `adaptation:run` see **Run review**, which opens a dialog with latest
eligible hour, last 6 completed hours, last 24 completed hours and custom
date/time selections. **Queue review** submits the request. Custom bounds use UTC
and whole-minute precision, including ranges such as 12:10?12:30. Presets calculate explicit timestamps in the browser using a
five-minute allowance; actual ingestion readiness follows the service
configuration. Invalid, incomplete or oversized ranges cannot submit.

The accepted request stays in the recent manual requests table. Queued requests
do not pretend to have an associated run. Active request details refresh every
two seconds while visible. When a run ID becomes available, selecting that row
opens the run; the browser does not navigate away automatically. Read-only
reviewers can inspect requests and saved runs without seeing mutation actions.
Ambiguous failures retain the original command and idempotency key across dialog
close/reopen, so retrying cannot silently create another review.

Evidence rows open their source scenario, exact rule iteration, or decision when
the user has the relevant capability. The evidence list exposes a small `source`
identifier projection, derived from the saved snapshot; rule ownership uses an
exact tenant-scoped iteration lookup. Source payloads remain in the individual
evidence endpoint. Snapshot inspection remains available, including for source
types without a native destination. Completed runs with no proposals retain the
full saved explanation, supporting observations and reported limitations.

Running reviews show a spinner, elapsed time and labelled stages: preparation,
evidence gathering, analysis, validation and saving. Stage indicators describe
reported work rather than an estimated percentage or completion time. Generic
process heartbeats preserve the meaningful current stage. Completion shows the
saved observation/proposal counts and summary; failure shows safe diagnostics
and enables a new request. Queued requests explain that worker capacity, data
readiness or an unavailable service can delay actual execution.

The button becomes disabled while a manual request is queued/running. An ambiguous
network failure keeps the original idempotency key and exact submitted range for
retry. Range inputs stay locked until that retry resolves.

**Run history** shows recent manual request status, requester and a link to the
run when execution starts, alongside its requested review period. Run rows/details display the trigger source, with a
source filter for manual, scheduled, command-line and older unrecorded sources.
Polling remains bounded and stops in background tabs through the existing query
configuration. A queued request can remain waiting while the service is offline;
acceptance alone does not claim that execution has started.

## Deployment

1. Apply decision-engine migrations through `000033_adaptation_minute_ranges` using
   the normal owner migration workflow. The down migration refuses to discard
   populated request history.
   Migration 30 also refuses rollback that would discard saved explicit ranges.
   Migration 33 permits minute precision and refuses rollback while any saved
   minute-level request cannot satisfy the old whole-hour constraint. Apply it
   before deploying the minute-range frontend/API/worker. No application migrations
   or service deployment are performed by running the test suites.
2. Run the auth owner migration/seed workflow with the updated catalog. Tenant
   Administrator receives `adaptation:run` through its full human bundle. Existing
   custom roles need an explicit grant. Refresh/re-authenticate affected sessions
   through the normal identity workflow.
3. Deploy the decision API, frontend and rebuilt Python managed service together.
   The standalone tenant launcher records `cli` source; the managed service must
   be running to consume API requests. Continuous collection-only mode does not
   consume human review requests.
4. Watch queue status and AI Assist run history during the first supervised
   manual/automatic cycle. The new queue does not install/start application
   services or change live scenario publication.

The service's `--once` mode runs the automatic sweep and at most one pending
manual request. Continuous mode services requests between sweeps. Existing
collection-only and explicit single-tenant launches remain available.

## Verification recorded on 2026-12-01

- The Python suite passed all 90 checks in the built Linux image with disposable
  PostgreSQL and no skipped checks. This includes a queued request consumed by
  the actual worker subprocess using a fixture model response, trigger identity
  in its exported report, checkpoint retention, expired leases, bounded startup
  retries, queue tenant isolation and shared FIFO dispatch capacity. Range checks
  include the real six-hour worker/report, 24-hour bounds, readiness waiting
  without consuming retries, historical feedback and populated-range rollback
  protection. Migration 30 was rolled back and reapplied before fixture data.
- Decision service `go test ./...` and `go vet ./...` passed with the optional
  database integration suites enabled. The queue checks cover current SQL
  authority, revocation, idempotent replay and six concurrent requests producing
  exactly one accepted request. Shared owner migrations run in dependency order.
- Shared auth catalog tests and the auth service platform tests/vet passed,
  including the generated SQL capability/role contract. The catalog comparison
  explicitly uses byte ordering so database locale cannot report false drift.
- Frontend type checking, lint and production build passed. Sixteen mocked
  browser checks and one browser check against the signed Go API passed. They
  include the queue button/status/history, range presets/custom validation,
  idempotent retries with unchanged range/key, trigger filter and
  the existing evidence inspector/native draft approval flow.
- The rebuilt container's actual entrypoint ran continuously as UID/GID 65532
  against a fully migrated disposable empty catalog, passed its healthcheck with
  the manual dispatcher enabled and exited 0 after SIGTERM.
- Integration verification also uncovered and fixed a nullable rule-evaluation
  serialization error: skipped rules now retain an absent evaluation, including
  historical JSON `null`, rather than returning an empty evaluation object.

No live Codex model call was made for the isolated checks above. They preceded
the separate local activation recorded below; test success alone does not imply
deployment or model execution.

## Prompt dispatch and progress verification (2026-12-01)

- All 93 worker checks passed in the packaged Linux image with disposable
  PostgreSQL and no skips. A real listener test woke an idle dispatcher within
  a three-second test window while its fallback poll was set to 30 seconds.
  Listener-failure tests retain durable polling. Process heartbeats preserve
  the last meaningful stage. These are isolated checks, not a latency SLA.
- Decision service `go test ./...` and `go vet ./...` passed with database tests
  enabled. The queue integration test received the empty notification after a
  successful authenticated enqueue transaction.
- Eighteen mocked browser checks and one browser check against the signed Go
  API passed. They cover immediate queued feedback, automatic navigation when
  a run starts, changing stages, completion/no-proposal messaging, failure/new
  request recovery, range/idempotency behavior and native draft approval.
  Frontend lint and production builds passed.
- The local `postgres-dev` database was migrated from decision version 28 to 30
  using the decision owner runner. The auth owner seed added `adaptation:run`.
  Updated auth, data-model, ingestion, decision API and frontend runtimes were
  deployed; preserving compatible auth catalogs across receiving APIs matters
  because human tokens carry their full capability set.
- A dedicated `models:read` service signer was provisioned using the existing
  key workflow, retaining existing keys. The user completed a separate Codex
  device login into `postgres-dev_adaptation_review_codex`; no personal Codex
  home was mounted into the reviewer. Runtime settings remain in ignored,
  protected `.local/adaptation-review-service` files and Docker volumes.
- The reviewer and frontend passed their live healthchecks. Local login at
  `http://localhost:8088` returned 200, and sign-in initiation returned 303 to
  Keycloak with the local HTTP cookie settings preserved. Two real scheduled
  reviews completed with Codex, and the next tenant was analysing at inspection.
  No live human identity was impersonated to enqueue a verification request;
  signed manual API/browser checks used disposable fixtures.

The local startup retains the preserved environment override:

```powershell
docker compose --env-file .local/postgres-dev/compose.env -p postgres-dev -f docker-compose.yml -f docker-compose.gateway.yml -f docker-compose.adaptation-review.yml -f .local/adaptation-review-service/local-stack.override.json --profile local-idp --profile ai-assist up -d --no-deps --no-build adaptation-review-service
```

The backend local images used the verified Go dependency cache after network
downloads failed during the regular build. Repository Dockerfiles are unchanged.
Publishing still requires the ordinary human scenario workflow.

## Concurrency and proposal eligibility update (2026-12-02)

- The scheduler accepts 1–10 concurrent tenant review processes per instance.
  The example and local service configuration explicitly select 10; the fallback
  without configuration remains one. Same-tenant leases and the shared FIFO
  capacity gate are unchanged.
- All 95 worker checks passed in the rebuilt Linux image with disposable
  PostgreSQL and no skips. A mixed scheduled/manual test filled all ten slots
  and verified that an eleventh job waited. A scoring-contract test accepted a
  formula correction with its existing points/boundaries and without fraud
  labels. Existing scoring/evidence checks were retained.
- The healthy local reviewer reported configured concurrency 10 and four active
  tenant reviews after activation. The frontend remained reachable at
  `http://localhost:8088`. Four active tenants do not demonstrate ten simultaneous
  production model calls or guarantee throughput at that level.
- Inspection of three saved completed runs found zero model-authored proposals
  on every attempt. Their transaction/evaluation examples were absent. One run
  raised time-window and function-alias configuration findings, then deferred
  drafting. Observation-citation validation errors occurred in early attempts;
  no proposed AST was discarded in those inspected runs because none was offered.
- The updated instructions distinguish supported configuration repairs from
  fraud calibration, preserve existing scores where valid, and require a
  specific deferral explanation for each unrepaired configuration/coverage/data
  finding. An uncertain alias or genuinely unknown business intent can still
  justify deferral. A new proposal is not forced merely to populate the list.
