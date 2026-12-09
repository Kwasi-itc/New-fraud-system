# AI Assist operations and delivery

AI Assist is implemented in the existing decision service and frontend. The hourly
Python worker generates findings and proposals; the Go service exposes saved data
and authenticated human review; the frontend sidebar opens `/ai-assist`.

For manual tenant runs and cron, use the [tenant job launcher](RUN_TENANT_JOB.md).
For automatic all-tenant scheduling and managed deployment, use the
[reviewer service](RUN_AS_A_SERVICE.md).
For the frontend **Run review** button, queue endpoint and trigger history, see
[manual review requests](MANUAL_RUNS.md).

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
  validation attempts, reported token usage and persisted safe progress. A run
  that kept only part of the model's answer lists the removed items under
  **Dropped during validation** (item, cause and reasons); each proposal of that
  run shows the same list.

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
   frontend. Keep the worker's signed `models:read` identity and model-provider
   configuration from the [worker guide](RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md).
   The default provider is the Codex CLI. OpenRouter and Amazon Bedrock are optional
   (see [model providers](AI_ASSIST_MODEL_PROVIDERS.md)); verify the provider with
   `--check-provider`.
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
| `clients:approve-sensitive` | Enable or disable AI Assist model calls for the tenant (with `adaptation:read`); see [model-call opt-in](#model-call-opt-in-kill-switch) |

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
| POST | `proposals/<proposal>/setup-items/<item>/decision` |
| POST | `proposals/<proposal>/setup-apply` |
| GET | `settings` |
| PUT | `settings` |
| GET | `settings/events` |

Run/proposal/finding/history lists have bounded keyset pagination, using `limit`
(default 25, maximum 100) and `cursor`. Cursors are bound to tenant, resource and
filters. Date filters use explicit RFC3339 timestamps. Evidence lists are bounded
to the generation contract's maximum 100 references per observation. Event reads
accept `after_sequence` and return increasing sequence numbers. Observation IDs
are local to a run, so links always include both identifiers.

## Tenant setup suggestions (decision-engine API)

`POST run-requests` with `{"mode":"setup","description":"..."}` queues a setup
suggestion (capabilities `adaptation:run` and `adaptation:read`; the description is
optional, at most 4000 bytes, sent to the model provider as untrusted context and
never echoed in lists). It shares the one-active-request-per-tenant queue with
manual reviews. The worker stores one pending proposal of kind `tenant_setup`.

Items (definitions, the feature set, features, the scenario trigger and thresholds,
rules) are accepted or rejected one at a time with
`POST proposals/<proposal>/setup-items/<item>/decision`
(`{revision, decision: accept|reject, reason?, expected_version}`, `adaptation:review`,
`Idempotency-Key`). Applied items are final. `GET proposals/<proposal>` returns the
item states under `setup.items` and, for every proposal, `generator`
(`{provider, model}` of the revision, `null` before provider tracking).

`POST proposals/<proposal>/setup-apply` (`{revision, section}`, `adaptation:approve`,
`Idempotency-Key`) applies accepted items in dependency order:

1. `definitions`: the reviewer first creates each accepted definition through
   ingestion's own API (`POST /v1/tenants/<tenant>/profiles` or `/seen-value-sets`,
   `ingest:write`, with an idempotency key). The command then verifies them through
   ingestion's read views and records `applied`, `missing`, `mismatch` or `disabled`
   per item. The decision engine never writes ingestion tables.
2. `feature_set`: one feature set version is created through the anomaly registry
   (`anomaly-models:write`) with status `disabled`: not evaluated or logged until a
   person starts collecting on the anomaly screens.
3. `scenario` (`scenarios:write`): a new scenario with one unpublished draft
   iteration of the accepted rules.

A feature or rule that reads a proposed definition which is not applied is refused
with `409 dependencies_not_applied`; while ingestion is still building a profile
(`capturing`/`backfilling`) the apply is refused with `409 dependencies_not_ready`;
retry later. Validation failures against the current model return
`422 feature_set_invalid` or `scenario_invalid` with structured `error.details`.
The suggestion closes when every item is rejected or applied. Nothing is published,
bound to an alias, activated or trained. Suggestions are validated for syntax and
type-correctness only, not for effectiveness.

## Model-call opt-in (kill switch)

AI Assist model calls are **opt-in per tenant**. A tenant's evidence is sent to a
model provider only while an explicit `core.adaptation_tenant_settings` row says
`model_calls_enabled = true`; no row means disabled. New tenants therefore start
with AI Assist model calls off until an administrator enables them.

- `GET settings` (`adaptation:read`) returns `{model_calls_enabled, explicit,
  reason, updated_by, updated_by_name, updated_at, version, deployment}`. Without a
  row: `model_calls_enabled: false`, `explicit: false`, `version: 0`. `deployment`
  is `{provider, model, scheduled_reviews_enabled, reported_at}` as the worker
  last reported on start-up (`core.adaptation_deployment_info`), or `null` when no
  worker has reported yet. The UI names this provider and model in the enable
  confirmation.
- `PUT settings` (`{model_calls_enabled, reason?, expected_version}`) requires
  `adaptation:read` and current `clients:approve-sensitive`: the existing
  administrator capability for approving sensitive data access by an external
  party, held by Tenant Administrators and the tenant-scoped Platform
  Administrator. `expected_version: 0` creates the row. The row and one audit
  event (actor from the signed identity, previous and new state, reason,
  resulting version) are written in one transaction; a stale version is
  `409 review_conflict`.
- `GET settings/events?limit=&cursor=` (`adaptation:read`) lists the audit
  events newest first (default 20, at most 100, keyset paginated).
- While disabled, manual review and setup requests are refused with
  `409 model_calls_disabled` ("AI Assist model calls are off for this tenant. An
  administrator must enable AI Assist for this tenant before its data is sent to
  a model provider."), scheduled model-calling sweeps skip the tenant and the
  worker sends no evidence for it. Collect-only work is unaffected.

Migration `000055_adaptation_setup_assistant` added the settings table;
`000056_adaptation_model_calls_opt_in` makes the opt-in explicit. 000056 keeps
tenants that had already used AI Assist (runs, run requests or proposals) enabled
by writing a row and an audit event as `migration:000056`; existing rows are left
unchanged and other tenants without a row become disabled. Its rollback refuses
while any audit event by a person exists. The worker requires 000056 and writes
its provider, model and effective scheduled-review setting on start-up.

Local demo: `tools/local-demo/demo.sh ai-assist enable TENANT --reason "..."`
enables model calls through the admin session (and `disable` turns them off).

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

Since response `schema_version` 5 the model writes rule formulas and triggers in
the compact expression form; stored proposals keep the canonical AST
(`formula_json`, `trigger_formula_json`) that approval reads, plus the model's
text. Validation is per item: valid observations and proposals are kept, a
correction attempt asks only for replacements of the failing items, and after
the last attempt items that still fail are dropped and listed on the run result
(`dropped_items`). A revision response whose proposal was dropped is removed and
its request stays open for a later run. A run fails `validation_failed` only when
nothing valid remains. See
[RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md](RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md),
sections 7 and 8.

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

Provider failures are stored as safe codes (`provider_auth`, `provider_rate_limited`,
`provider_timeout`, `model_refused`, `malformed_output`, `response_too_large`,
`provider_unavailable`, `provider_configuration`). Each attempt's `generator` records
the provider, model, latency, token usage (and cost when reported) and retries;
see [model providers](AI_ASSIST_MODEL_PROVIDERS.md).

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

## Readable references in AI Assist

The UI uses captured scenario/rule names, observation titles, review dates,
scenario version numbers and recorded transaction/statistical values as labels.
Identifiers remain unchanged in routes, commands, saved results and technical
export downloads. Missing names are reported explicitly; captions are not
invented by the model or fetched from unrestricted customer records.

Evidence lists project a fixed set of display fields from saved snapshots;
they do not return full transaction payloads. Observation detail resolves
entity captions only from that entity's cited evidence, after checking the
exact source field and identity. Conflicting captions are left unresolved.
Historical names can differ from the source object's current name.

Reviewer labels use the read-only SQL contract over auth-owned
`identity.memberships(tenant_id,user_id,active)` and
`identity.users(id,display_name,active)`, available since identity schema v1.
Decision API reads require SELECT on these fields. One lookup resolves the
distinct reviewer keys in each returned page, constrained by membership in the
requested tenant. No emails, capabilities or session data are read. Inactive
members display as Former member; unavailable names have an explicit fallback.
This contract introduces no cross-service writes or new application database.

`GET /adaptation/reference-options?kind=scenario|entity` requires the existing
human `adaptation:read` capability and tenant authorization. Scenario choices
include scenarios referenced by tenant proposals. Entity choices include
entities indexed in tenant observations and may be scoped to `run_id`.
Options use pages of 25, with `after_id` and `after_type` keyset continuation.
The picker searches the displayed page and provides Previous/Next controls;
it does not claim to search unseen pages. Captions use an indexed associated
finding plus a verified captured name where available. No full history or
transaction payload is returned to the picker.

Apply decision metadata migration 33 before deploying these API/UI changes.
It creates `adaptation_proposals_scenario_options_idx` concurrently in its own
migration. It does not change business data. Identity migrations are unchanged.
The reviewer reads prose-authoring guidance at the start of each model attempt.
A runtime using this checkout picks it up on the next attempt; deploy the updated
instruction file when using a packaged runtime. Existing results receive
presentation substitutions without rewriting saved audit data.

Structured diagnostic previews bound arrays to 20 entries and nesting to five
levels. Technical exports retain the full response. Unknown UUID/hash references
in prose receive a readable fallback, so old exports do not require a model rerun.
