# AI Assist operations and delivery

AI Assist is implemented in the existing decision service and frontend. The hourly
Python worker generates findings and proposals; the Go service exposes saved data
and authenticated human review; the frontend sidebar opens `/ai-assist`.

For manual tenant runs and cron, use the [tenant job launcher](RUN_TENANT_JOB.md).
For automatic all-tenant scheduling and managed deployment, use the
[reviewer service](RUN_AS_A_SERVICE.md).
For the frontend **Run review** button, queue endpoint and trigger history, see
[manual review requests](MANUAL_RUNS.md).
For transaction samples, short explanations and proposal change summaries, see
[clear review output](CLEAR_REVIEW_OUTPUT.md).

The worker now uses two Python-coordinated Codex agents: observations first,
then proposals based on validated findings and the original evidence. Public
response schema 4, approval rules and database tables are unchanged. Existing
configuration uses the new defaults: three attempts per agent, a shared
900-second model-phase deadline and 1.5 MiB maximum complete prompts. Restart or
redeploy the worker to load the new code; this change does not alter a running
service automatically. Historical single-agent results remain unchanged. See the
[agent workflow and audit fields](../README.md#observation-and-proposal-agents).

## Screens

- **Overview:** latest review window, pending queue, findings and history coverage.
- **Observations:** category/confidence/date/entity filters and saved analyst
  assessments, alternatives and recommended actions. The initial period is seven
  days; the URL records it explicitly. All available history is selectable.
- **Evidence:** an inspector displays the exported request projection, transaction
  identity, recorded outcome/score, historical thresholds and available rule results.
  Statistics/configuration citations display their source details separately.
- **Proposals:** rationale, rules, scoring explanations, captured baseline
  comparisons, validation and review history. JSON property order is ignored when
  classifying a rule change; numeric constants retain their precision.
- **Run history:** processing/overlap windows, coverage, source summaries,
  validation attempts, reported token usage and persisted safe progress.

The UI uses the existing Decision details presentation. Evidence bodies load only
when selected. Current mutable transaction data is not substituted for a snapshot.

## Deployment prerequisites and order

1. Verify shared database health before migrating the application stack. Test
   databases are disposable; verification does not migrate the application.
2. Through normal owner migration commands, apply data-model prerequisites,
   ingestion migration `000004_adaptation_audit_window`, and decision migrations
   through `000030_adaptation_review_range`. All schemas remain in the shared logical PostgreSQL
   database. Measure the regular index-creation lock window on a busy deployment.
3. Deploy the auth service/catalog update. Its generated capability seed includes
   the four human-only capabilities below. Existing custom roles do not gain
   these grants automatically. Tenant Administrator retains its full human bundle.
4. Deploy the decision API and updated worker before enabling AI Assist in the
   frontend. Keep the worker's signed `models:read` identity and Codex runtime
   configuration from the [worker guide](RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md).
5. Backfill historical projections in bounded batches, if historical runs exist.
   Confirm coverage/unprojected counts before treating lists as complete.
6. Deploy/rebuild the existing frontend with the normal auth/proxy environment.
   Sign in with a permitted user and open **AI Assist**. No separate Python HTTP
   service, frontend database connection or artifact-directory mount is required.
7. Perform a supervised tenant run and review its evidence. Configure the managed
   reviewer service, or use the tenant launcher with a host scheduler. The managed
   service consumes frontend requests; installation does not create cron entries.

The source is ready for these deployment steps. Their completion must be recorded
by the operator; passing isolated tests does not mean a running stack was upgraded.

## Permissions

| Capability | Access |
| --- | --- |
| `adaptation:run` | Queue a manual review; also requires current `adaptation:read` |
| `adaptation:read` | Runs, findings, exported evidence, proposals and review history |
| `adaptation:review` | Reject a pending proposal or request revision |
| `adaptation:approve` | Approve into a native scenario draft; also requires `scenarios:write` |

Every review command also requires `adaptation:read`. Actor identity comes from
the verified session. Mutations check current SQL authority inside their existing
transaction. Linked original decisions still require `decisions:read`; viewing an
AI Assist snapshot does not grant broader decision access.

The existing frontend proxy checks the authenticated tenant, origin on writes,
body size and private caching, and forwards the human token. No worker credentials
are sent to the browser. Authenticated query caches are scoped to session/tenant.

## API routes

The browser uses `/api/decisions/tenants/<tenant>/adaptation/...`; the Go service
base is `/v1/tenants/<tenant>/adaptation`. The service OpenAPI describes the routes.

| Method | Relative route |
| --- | --- |
| GET | `summary` |
| GET | `runs` |
| GET | `runs/<run>` |
| GET | `runs/<run>/events` |
| GET | `runs/<run>/attempts` |
| GET | `runs/<run>/proposals` |
| GET | `observations` |
| GET | `runs/<run>/observations/<observation>` |
| GET | `runs/<run>/observations/<observation>/evidence` |
| GET | `runs/<run>/observations/<observation>/evidence/<evidence>` |
| GET | `proposals` |
| GET | `proposals/<proposal>` |
| GET | `proposals/<proposal>/feedback` |
| POST | `proposals/<proposal>/feedback` |
| POST | `proposals/<proposal>/approve-draft` |

Run/proposal/finding/history lists have bounded keyset pagination, using `limit`
(default 25, maximum 100) and `cursor`. Cursors are bound to tenant, resource and
filters. Date filters use explicit RFC3339 timestamps. Evidence lists are bounded
to the generation contract's maximum 100 references per observation. Event reads
accept `after_sequence` and return increasing sequence numbers. Observation IDs
are local to a run, so links always include both identifiers.

## Review commands and draft semantics

Both POST operations require an `Idempotency-Key` UUID. Both require the selected
`revision` and `expected_review_version`. Feedback additionally requires `action`
(`reject` or `request_revision`), a nonblank `reason_code` and explanation.

Approval accepts no AST override. The server loads the immutable proposal,
validates against the current tenant model and aggregate policy before acquiring
mutation locks, then atomically creates the owner scenario/iteration/rules,
materialization record, feedback, status/version update and command receipt.

An identical retry returns the saved response after checking current authority.
A conflicting review/version/key returns 409. Failed writes roll back the entire
draft and review action. Existing-scenario revisions recheck their live baseline
under a short lock, preserve stable rule identities and inherit supported schedule,
evaluation semantics, groups and snooze configuration. A changed live baseline
requires a fresh proposal. Scenarios with unsupported workflow/screening/scoring
side configurations are explicitly blocked from automatic conversion.

The created iteration is an editable **unpublished draft**. The response includes
its existing editor path. Approval does not publish, change the live pointer or
create a transaction decision. Normal validation/test/commit/publication controls
continue to apply. Scores remain provisional without empirical calibration.

## Feedback and follow-up generation

Schema 4 adds `revision_responses`. The worker prioritizes bounded unresolved
revision requests and exports their exact proposal revision and reason. Every
selected request must have an explicit model response: a proposed change or an
explained no-change result. Unknown requests and unsupported proposal indexes fail
validation and enter the correction loop.

Changed configurations create new related immutable proposals. Original content
and review history stay intact. Exact duplicates link to the existing canonical
proposal and retain the new run's own observation references. Outcomes record
`new_proposal`, `duplicate` or `no_change`; these are generation results, not human
fraud labels. The UI shows the result and related proposal links in review history.

A revision request is considered by a subsequent review with eligible feedback
context. The **Run review** button uses the durable
[manual review queue](MANUAL_RUNS.md), preserving the automatic checkpoint and
schedule. The system does not train model weights.

## Historical backfill

From the worker directory, with dependencies and the protected `DATABASE_URL` set:

```powershell
python -m adaptation_review.backfill --tenant TENANT_UUID --limit 1000
```

Repeat until `runs_projected` and `proposal_headers_projected` are zero. Each batch
is bounded and each run projection/occurrence mapping shares a transaction. It
uses saved output, never fresh model text or mutable current transactions, and
does not advance the review checkpoint. Unresolvable legacy occurrences are
counted explicitly. Legacy results without structured observations or snapshots
remain available as legacy proposal/run data; missing details are not invented.

## Progress, diagnostics and retention

The worker persists safe stage events and coalesces subprocess heartbeats into run
metadata. Public fields exclude prompts, credentials, paths and detailed transport
exceptions. Up to 512 stage events are retained per run; `events_compacted` states
when the limit was reached. Attempt verdicts and final status remain stored.

Active manual request and run details poll small status/event requests every
two seconds while visible; overview and other list refreshes retain their
15-second cadence. Active run pages
fetch events incrementally and stop on terminal/access-error states. There is no
invented progress percentage or predicted completion time. Detailed CLI logs,
tracebacks and raw prompts remain in the restricted artifact directory.

Protect both artifact and database access. Configure a reviewed archive/retention
policy; the feature adds no delete-history endpoint. Rollback of migration 28
refuses to discard populated command/materialization/lineage/revision-outcome audit records.

## Verification commands

```powershell
# From tools/adaptation-review, with an explicitly disposable test connection:
$env:ADAPTATION_TEST_DATABASE_URL = 'postgresql://postgres:TEST_PASSWORD@127.0.0.1:TEST_PORT/adaptation_test_root'
python -m unittest discover -s tests -v

# From decision-engine-service with its matching Go toolchain:
go test ./internal/domain/adaptation ./internal/service ./internal/httpapi ./internal/httpapi/handlers ./internal/store/postgres
go vet ./internal/domain/adaptation ./internal/service ./internal/httpapi ./internal/httpapi/handlers ./internal/store/postgres

# From frontend:
npm run build
npx playwright test ai-assist.spec.ts decision-detail-case.spec.ts
```

The optional retained API/browser test uses `TestAdaptationHTTPAndBrowserFixture`
with `AI_ASSIST_BROWSER_FIXTURE=1` and an explicit disposable PostgreSQL URL. Publish
its test-only port 3198 on a loopback host port. After `/fixture/health` responds,
set `AI_ASSIST_LIVE_URL` to that host URL and run `ai-assist-live.spec.ts`. It uses a
signed human session, real identity-owned SQL checks, real API reads and native
draft persistence. Its final request stops the fixture and drops its test database.
Those fixture endpoints exist only in Go test source, never application binaries.

Actual Codex schema-4 generation was independently verified on a 200,000-event
synthetic day in `.local/adaptation-test/smoke-20261130T153527Z`. The local smoke
launcher deletes its database and preserves reports/files. Unit, SQL, browser and
model tests establish different parts of the flow; they do not establish production
fraud precision, peak-load latency or historical replay correctness.

See [verification results](AI_ASSIST_VERIFICATION_STATUS.md) and the completed
[implementation checklist](AI_ASSIST_TODO.md) for recorded evidence.
