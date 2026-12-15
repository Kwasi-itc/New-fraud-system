> Authentication configuration has changed. Follow the [current platform authentication guide](../../docs/authentication/README.md); static-token and auth-opt-out examples below are historical and no longer work.

# Decision Engine Service

## Screening review routing

Scenario screening configuration create/update/read APIs now include nullable `review_inbox_id` (a nonzero UUID). Apply migration `000017_screening_review_inbox` before deploying these API/repository changes or the new case consumer. The field is separate from provider `config_json` and is not sent to the sanctions provider. Configuration update replaces the field; omission/null clears it. Existing configurations remain readable with a null route. UUID syntax is validated on save; case-manager validates tenant, destination existence and active state when first creating an investigation.

On a newly published decision-linked screening requiring review, case-manager reuses the decision's primary case. If none exists, it uses the originating configuration's review inbox to create a pending decision case and attach the decision and screening evidence atomically. A missing, archived or wrong-tenant destination leaves case delivery retryable; no inbox is inferred from monitoring or unrelated workflow actions. Configure routes before enabling new result producers. A configuration becoming inactive prevents future decision dispatch, but does not cancel already published results. No automatic historical backfill is performed.

Deployment order: pause/drain result producers, apply owner migration 000017 and required case migrations through 000012 (including primary-membership preflight), deploy the accepting case consumer and decision-engine API, configure routes, then deploy/resume screening producers and delivery workers. Preserve screening arrival outbox records: consumers verify source publication. Downgrade refuses to drop populated routing; a coordinated rollback must preserve/export and explicitly clear routes only after draining dependent work. Do not deploy an older consumer while new decision-arrival events are pending.

`DECISION_TEST_DATABASE_URL` enables the isolated configuration persistence/migration test. It creates/drops its own disposable database; it does not migrate the supplied application database. The investigator UI reuses case evidence views; a screening-configuration editor is not introduced in this slice.

## Execution-time object validation

Single-scenario, all-scenario, ingestion-triggered, live/phantom test-run, scheduled and async evaluations prepare each object before evaluating formulas or writing decision effects. Supplied fields are full objects: every active non-nullable business field is required, nullable omissions become NULL, and explicit NULL is accepted only for nullable fields. Unknown and archived fields are rejected. Empty or omitted fields retain stored-record lookup behavior; fetched records undergo the same validation, with invalid stored records classified as internal data-integrity failures.

The top-level object ID is authoritative. Preparation injects the model's record lookup field when omitted and rejects a conflicting supplied identity. Managed metadata is optional for evaluation. Present managed values follow their declared model type or the fixed physical-column contract (`id` is a string; `updated_at`, `valid_from`, `valid_until` are timestamps; `valid_until` may be NULL). Unrecognized managed names without a declared type are rejected.

Normalization accepts ingestion-compatible string forms for booleans, integers, floats, timestamps and IP addresses. Strings remain strings. Integers preserve signed 64-bit precision; unsafe already-rounded floating-point integers and non-finite floats are rejected. Timestamps normalize to UTC and IP addresses to canonical text. Enum membership uses the normalized value. HTTP payloads, persisted execution requests and record readers preserve JSON numeric text before normalization. Formula constants and arithmetic retain existing evaluator behavior; this change does not promise arbitrary-precision arithmetic.

One prepared object owns a new normalized map and one model snapshot. Scenario fan-out and live/phantom comparison reuse them. Direct PostgreSQL reads receive that snapshot and reject a different tenant; HTTP ingestion reads retain their independent service model resolution and cannot guarantee the same revision. The resolved revision is returned as `model_revision` and persisted with prepared decision request evidence. Model freshness follows the existing model-cache policy; execution-time resolution does not mean a fresh network request on every execution. The compiled validation cache is bounded to 128 tenant/object/revision entries with a 30-second TTL.

Malformed JSON returns 400. Supplied-object validation returns 422 with the existing structured `error`, plus `model_revision`, `validation_errors` and optional `truncated`. Issues are sorted by field/code, capped at 100 and never echo supplied values. Stored-record violations return 500 without exposing field details in the live response; invalid model type metadata returns 502. API client errors retain structured metadata and include field issues in the displayed message.

Async admission retains its existing transport contract. Validation occurs in the worker using the model resolved then. Invalid input terminates the execution without evaluation retries. Status, inline waits and callbacks expose `result_body.error` with category, revision, issues and truncation; `last_error` remains a safe summary. Terminal status, failure evidence, callback job and enabled lifecycle outbox writes commit together. Callback delivery retains its separate retry policy. If that transaction rolls back, a tenant-scoped recovery update makes the row claimable by the job retry and preserves any already-committed terminal result. Database unavailability during both persistence and recovery remains an operational recovery case. Scheduled failures stop retrying deterministic validation errors and include structured evidence in enabled lifecycle events; their status record retains its existing summary format.

No migration is required: failure evidence uses existing decision-owned JSONB storage in the shared database. Batch items and scenarios retain their existing partial-commit behavior after successful preparation.

### Verification and rollout

`go test ./...` and `go vet ./...` passed on 2026-10-06. Contract tests cover completeness, NULL, normalization, enums, identity, archives, integer fidelity, tenant/revision isolation, concurrent bounded caching, no decision effects on invalid preparation, and async transactional rollback. PostgreSQL integration tests compile but skip without `DECISION_ENGINE_TEST_DATABASE_URL`. The execution test helper now creates a disposable database using that explicit connection's CREATE DATABASE privilege and never falls back to `DATABASE_URL`. The added integration test uses real decision-engine migrations for rollback, tenant isolation and terminal-state guards. Race instrumentation was unavailable because cgo is disabled and no GCC compiler is installed. Frontend dependencies were unavailable, so client type/build checks remain pending.

Warm local validation benchmarks on Windows/amd64, Intel i7-1355U (three runs; float fields) measured:

| Fields | Time per object | Bytes per object | Allocations |
| --- | --- | --- | --- |
| 10 | 0.96–1.00 µs | 824 | 16 |
| 100 | 6.92–7.22 µs | 5,832 | 106 |
| 1,000 | 78.15–89.42 µs | 90,128 | 1,008 |

These measurements include normalization and construction of the new map, but exclude model copying/loading, record reads, cold compilation and scenario execution. Runtime metrics expose preparation latency/errors, model-resolution time and compiled-schema hits/builds/entries. End-to-end scale comparisons, database query plans, cold-cache/concurrent load measurements and an agreed overhead budget remain rollout gates. No production optimization claim is established by the local benchmark.

Before rollout, update producers and queued requests that send partial objects, or deliberately use stored-record lookup. API examples are illustrative and must contain every required field of the actual tenant model. Rebuild APIs and workers together, confirm data-model metadata availability, and run the disposable database and representative scale checks. The code changes do not deploy or restart running services.

Standalone Go service for the decision engine domain, extracted from the monolithic `api` service and designed to work alongside `data-model-service` and `ingestion-service`.

Current location in the workspace:

- `new/backend/decision-engine-service`

This folder now contains an active standalone service implementation plus the original planning documents.

## Purpose

The service is intended to own the full decision-engine behavior:

- scenario authoring
- scenario iteration authoring
- rule authoring
- rule snoozes
- screening config authoring
- scenario test runs
- phantom decisions for test runs
- AST validation
- publication and live-version management
- publication preparation checks
- runtime scenario evaluation
- decision creation and persistence
- rule execution persistence
- analytics field capture for decisions
- optional offloading and rehydration of large rule-evaluation payloads
- test-run summary generation
- scheduled execution orchestration
- async batch decision execution
- workflow triggering after decisions
- case-creation and case-attachment workflow actions
- decision-created and workflow-related webhook/event creation
- payload parsing and enrichment on decision-ingest evaluation paths
- screening integration through `screening-service`
- optional scoring integration

Notably separate from this scope unless explicitly pulled in later:

- Marble's broader `continuous_screening` subsystem and dataset-update workers

## Intended service boundary

The decision engine service should own:

- executable scenario definitions and versions
- runtime evaluation logic
- decisions and execution history
- scheduling and async execution state
- workflow definitions and dispatch triggers

The decision engine service should not own:

- tenant schema management
- physical table and field lifecycle
- raw ingestion writes
- being the source of truth for tenant data storage layout

## Expected dependencies

The service is expected to depend on:

- `data-model-service`
  - assembled tenant model contract
  - links, pivots, navigation options, field typing, tenant/model revision
- tenant data read access
  - direct PostgreSQL tenant-schema reads or an equivalent read abstraction
- `ingestion-service`
  - post-ingestion trigger integration, likely through events or explicit callbacks
- optional external services
  - `screening-service`
  - screening providers only when using fallback compatibility wiring
  - scoring services
  - webhook/event delivery infrastructure
  - case management / case review infrastructure if kept external

## Planned documents

- [DECISION_ENGINE_SERVICE_EXTRACTION_DESIGN.md](./DECISION_ENGINE_SERVICE_EXTRACTION_DESIGN.md)
- [DECISION_ENGINE_SERVICE_IMPLEMENTATION_BLUEPRINT.md](./DECISION_ENGINE_SERVICE_IMPLEMENTATION_BLUEPRINT.md)
- [DECISION_ENGINE_SERVICE_INTEGRATION_CONTRACTS.md](./DECISION_ENGINE_SERVICE_INTEGRATION_CONTRACTS.md)
- [DECISION_ENGINE_SERVICE_DOMAIN_BREAKDOWN.md](./DECISION_ENGINE_SERVICE_DOMAIN_BREAKDOWN.md)
- [DECISION_ENGINE_SERVICE_V1_OPERATING_DECISIONS.md](./DECISION_ENGINE_SERVICE_V1_OPERATING_DECISIONS.md)
- [IMPLEMENTATION_TODO.md](./IMPLEMENTATION_TODO.md)
- [MF_HANDOFF.md](./MF_HANDOFF.md)

## Current status

Implemented:

- Go service scaffold with `server`, `worker`, and `migrate` commands
- PostgreSQL-backed persistence and follow-up metadata migrations
- scenario authoring: list, create, get, update, copy, latest-rules
- iteration authoring: list, create draft, get, update, metadata, create-from-existing, commit
- publication lifecycle: publish, unpublish, preparation status, preparation start
- publication preparation readiness using `data-model-service`
- rule authoring APIs
- AST validation against `data-model-service`
- runtime evaluation, decision persistence, and rule execution persistence
- decision reads plus tenant-level create/list/create-all flows
- ingestion-triggered evaluation endpoint
- test runs, phantom decisions, phantom rule executions, cancel, and summaries/stats
- rule snoozes
- legacy flat workflow definitions and workflow execution persistence
- structured workflow rule/condition/action authoring and reorder
- structured workflow runtime matching and execution creation
- screening/scoring config authoring
- screening execution and scoring request persistence
- screening/scoring lifecycle inspection, status update, retry, and provider-result payload ingestion
- screening worker dispatch to `screening-service` intake
- screening status callback receiver at `POST /internal/screening-status-updates`
- outbox event persistence
- scheduled and async decision execution processing
- River-backed execution workers for scheduled and async execution queues
- legacy poll-loop support for workflow, screening, scoring, and outbox dispatch tasks
- maintained OpenAPI spec for the implemented route surface

Still intentionally provisional or deferred:

- worker behavior still lives in the `cmd/worker` entrypoint rather than a dedicated internal worker package
- workflow side effects are still dispatch-shell behavior, not a settled case-management integration
- scoring still depends on external provider execution even though orchestration state is service-owned
- relation-heavy evaluator semantics still need tighter definition beyond the current baseline tests
- several planning documents still describe future-state architecture rather than the exact implemented state
- payload parsing/enrichment and evaluation offloading are still design-level scope, not implemented runtime features

## Current implementation shape

The current package layout differs slightly from the original planning docs:

- AST runtime and AST validation now live in `internal/runtime/ast_eval`
- application orchestration remains in `internal/service`
- worker behavior currently lives in the `cmd/worker` entrypoint rather than a dedicated `internal/worker` package
- execution queues now run through River while the remaining dispatch tasks still use the legacy poll runner
- River queue schema: River tables live in the service-owned `decision_queue` schema (`internal/riverjobs.Schema`) inside the shared database, not in the default `public` schema. River elects one leader per schema, and the leader enqueues only its own client's periodic jobs and rescues only the job kinds it knows. A dedicated schema therefore keeps this service's maintenance independent of other services' workers. `migrate up` creates the schema, applies River's migrations to it and moves this service's not-yet-finalised jobs out of the legacy `public.river_job`. It is idempotent; re-run it after old binaries stop. `migrate down` never touches River tables. Create every River client with `riverjobs.NewClient`; a test enforces this. Before this change, `risk_state_prune` and `training_exclusion_sequence` never ran whenever another service's worker led the shared default schema. Rollout, cut-over, side-by-side behaviour and the legacy-table removal policy: [`../RIVER_QUEUE_MIGRATION_PLAN.md`](../RIVER_QUEUE_MIGRATION_PLAN.md#per-service-river-schemas).
- screening, scoring, and platform helper integrations currently use service-owned repositories plus dispatch/provider shells
- workflow support now exists in two layers:
  - legacy flat workflow definitions for backward-compatible V1 behavior
  - structured workflow rules, conditions, and actions for closer monolith parity

## Environment

The service loads `.env` automatically if present. Use `.env.example` as the starting point.

Required variables:

- `DATABASE_URL`
- `DATA_MODEL_SERVICE_URL`
- `INGESTION_SERVICE_URL`

Common local defaults in `.env.example`:

- `DATA_MODEL_SERVICE_URL=http://localhost:8081`
- `INGESTION_SERVICE_URL=http://localhost:8080`
- `PORT=8082`

Relevant optional downstream variables:

- `SCREENING_SERVICE_URL`
- `SCREENING_PROVIDER_URL`
- `SCORING_PROVIDER_URL`
- `WORKFLOW_ACTION_URL`
- `OUTBOX_PUBLISHER_URL`
- `SERVICE_AUTH_MODE`
- `SERVICE_AUTH_TOKEN`
- `AGGREGATE_PUSHDOWN_MODE`
- `AGGREGATE_PUSHDOWN_AGGREGATES`
- `SCHEDULED_EXECUTION_QUEUE_NAME`
- `SCHEDULED_EXECUTION_QUEUE_WORKERS`
- `ASYNC_EXECUTION_QUEUE_NAME`
- `ASYNC_EXECUTION_QUEUE_WORKERS`
- `GEOIP_MMDB_PATH`
- `GEOIP_LOCALE` (default: `en`)
- `GEOIP_ASN_MMDB_PATH` (optional ASN database for `IPASN` / `IPASOrg`)
- `RISK_STATE_PRUNE_INTERVAL` (default: `15m`, allowed `1m`–`24h`; worker only)
- `RISK_STATE_PRUNE_BATCH_SIZE` (default: `1000`, allowed `1`–`10000`)
- `RISK_STATE_PRUNE_MAX_BATCHES` (default: `50`, allowed `1`–`1000`, per table per run)
- `RISK_STATE_EXPIRED_RETENTION` (default: `24h`; expired rows are deleted only after this extra delay)
- `RISK_STATE_PRUNE_QUEUE_NAME` (default: `risk_state_prune`)
- `TEST_RUN_RETENTION` (default: `2160h` = 90 days, minimum `24h`; worker only): how long a test run and its phantom decisions, evaluation trees and comparisons are kept after the run ends (see [Test runs](#test-runs) retention)
- `TEST_RUN_PRUNE_INTERVAL` (default: `1h`, allowed `1m`–`24h`), `TEST_RUN_PRUNE_BATCH_SIZE` (default: `500`, allowed `1`–`5000` rows per transaction), `TEST_RUN_PRUNE_MAX_BATCHES` (default: `200`, allowed `1`–`1000` transactions per pass); the job runs on `RISK_STATE_PRUNE_QUEUE_NAME`
- `ANOMALY_REGISTRY_POLL_INTERVAL`, `ANOMALY_FEATURE_LOG_RETENTION_DAYS`, `ANOMALY_FEATURE_LOG_PREMAKE_DAYS`, `ANOMALY_PARTITION_INTERVAL`, `ANOMALY_PARTITION_QUEUE_NAME` (see [Anomaly model plumbing](#anomaly-model-plumbing))

`SCREENING_SERVICE_URL` is the preferred screening dispatch target for the worker. `SCREENING_PROVIDER_URL` remains as a fallback compatibility variable.

## IP geolocation

When `GEOIP_MMDB_PATH` is set, the API and worker open the MMDB file as a
read-only memory map. The evaluator accesses it through the `GeoIPLookup` port;
it does not import the data into PostgreSQL or expose the reader directly to
rule code. Lookups are cached once per decision evaluation, including across
concurrently evaluated rules.

Fields typed `ip_address` in the tenant data model receive these derived rule
accessors in the editor:

- `(field).country`
- `(field).country_code`
- `(field).region`
- `(field).region_code`
- `(field).continent_code`
- `(field).location_found`

The corresponding AST functions are `IPCountry`, `IPCountryCode`, `IPRegion`,
`IPRegionCode`, `IPContinentCode`, and `IPGeoFound`. Invalid IP strings fail the
evaluation explicitly; valid addresses without an MMDB record return `null`
for text accessors and `false` for `IPGeoFound`.

DB-IP City Lite is distributed under CC BY 4.0 and requires attribution. See
[DB-IP's download and licensing page](https://db-ip.com/db/download/ip-to-city-lite).

### IP network owner (ASN)

When `GEOIP_ASN_MMDB_PATH` is set, the API and worker also open a second,
independent MMDB with the GeoLite2-ASN record layout
(`autonomous_system_number`, `autonomous_system_organization`). The rule
functions `IPASN(ip)` and `IPASOrg(ip)` read it through the
`NetworkOwnerLookup` port, with a per-decision cache. An address that has no
record returns `null`. If the path is not set, any rule that uses these
functions fails with an error rather than evaluating to a default. The service
does not download this file. `/v1/service-info` reports `asn_lookup_enabled`.
Check the licence and attribution terms of whichever ASN database you deploy
before using it in production (still open on the statistical-intelligence
checklist). Tests use a generated fixture, not a vendor file.

### GeoIP diagnostics

Set `LOG_LEVEL=debug` (or `DECISION_ENGINE_LOG_LEVEL=debug` when using the root
Compose stack) to emit these structured events:

- `geoip_mmdb_lookup_completed`: normalized IP, match status, matched network,
  country, region, database type/build time, locale, and lookup duration
- `geoip_rule_value_resolved`: rule function and the exact scalar value returned
  to the evaluator, with tenant/object context
- `geoip_mmdb_lookup_failed`, `geoip_mmdb_decode_failed`, or
  `geoip_rule_lookup_failed`: explicit provider/evaluator failure details

For the local Compose stack:

```sh
docker compose logs -f decision-engine-service decision-engine-worker | rg 'geoip_'
```

These debug events include full IP addresses and derived location data. Keep
them disabled in production unless that logging is permitted by your privacy
and retention policy.

## Carried risk state

A structured workflow-rule action of type `set_risk_signal` writes one row to
`core.risk_signals` inside the same transaction that persists the decision.
There is no network dispatch and no outbox, and a replayed decision persist
cannot insert a duplicate, because of the unique index on
(tenant, decision, action):

```json
{
  "action_type": "set_risk_signal",
  "action_config": {
    "subject_type": "ip",
    "subject_field": "ip_address",
    "signal": "declined",
    "weight": 20,
    "ttl_seconds": 86400
  }
}
```

Use `subject_expression` (an AST node) instead of `subject_field` to compute
the subject. If the subject is null or empty, no signal is written and a
warning is logged. Rules read the state for a subject with:

- `risk_signal_score(subject_type, value)`: the sum of active weights, or `0`
- `has_risk_signal(subject_type, value, signal)`: a boolean

`subject_type` and `signal` must be constants. A signal is active while
`expires_at > evaluation time`. `has_risk_signal` caches a tenant-scoped existence
read per normalized subject and signal name for the decision. Its evidence
records the subject, evaluation time, requested signal name, and whether it
was found; it does not report counts, weights, or unrelated signals. The
separate `risk_signal_score` read still computes and records the exact grouped
summary and fails instead of truncating above 256 distinct active signal names.

Custom-list entries accept an optional `expires_at`. Expired entries are
ignored by `in_custom_list` and the list accessors. A River periodic job
(`risk_state_prune`) deletes expired signals and list entries in bounded,
`SKIP LOCKED` batches.

### Authoring risk signals in the workflow editor

The workflow editor's API (`/internal/workflow-authoring`, the `CaseRule`
contract) accepts `set_risk_signal` as well as the v1 workflow-rules API.
Both store the same structured rule and action rows, with the same
`action_config` validation, so a rule written by one API is read by the
other.

- A rule has one condition (`outcomes` or `condition`) and a kind,
  `action_type`:
  - `create_case` / `add_to_case_if_possible`: the case action, plus up to 10
    `risk_signals`. The rule stops evaluation when it matches.
  - `do_nothing`: no case configuration and no signals. It stops evaluation.
  - `set_risk_signal`: 1 to 10 `risk_signals` and no case configuration.
    `continue_evaluation` defaults to `true`, so later rules (for example the
    rule that opens a case) still run.
- Each signal is `{id, subject_type, subject_field | subject_expression,
  signal, weight, ttl_seconds}`. `id` is the workflow action id. The client
  generates it as a lowercase UUID for a new signal and sends it back to keep
  the signal. Risk signals record it as their source action.
- `risk_signals` and `continue_evaluation` are optional. When they are left
  out of an update, the stored values are kept, so a client that predates
  them does not drop signals. Send `[]` to remove all signals from a case
  rule.
- A rule cannot change kind between a case kind and `set_risk_signal` (400).
  Delete it and create a new one.
- New continuing `set_risk_signal` rules are placed before existing rules.
  Other new rules are placed after them. Saving never reorders existing rules.
- Signal subjects are validated against the scenario's trigger object in the
  tenant data model before the write transaction opens. If the model cannot
  be read, the API returns 503. The trigger is checked again under the
  scenario lock.

Authorisation:

- Reading and writing require `workflows:read` and `workflows:write`. The
  write transaction re-checks them against the current membership, session
  and authorisation version.
- Rules without an inbox (`set_risk_signal`, `do_nothing`) need only the
  workflow capability, as in the v1 API.
- A case rule, with or without signals, also needs access to its old and new
  inbox.
- Every create, update and delete writes an audit event containing the
  stored rule.

Active structured rules that this contract cannot represent are kept and
still evaluated. Examples are v1 rules with several conditions or other
action types. `GET` counts them in `other_rules`.

Errors and limits:

- Error bodies are `{"error": "<message>", "code": "<code>", "details": {...}}`.
  `error` is unchanged; `code` and `details` are additive.
- Every 409 has its own code and the status is unchanged:
  `workflow_rule_version_stale` (`rule_id`, `current_updated_at`),
  `workflow_rule_not_found` (`rule_id`; update of a rule that no longer
  exists), `workflow_rule_id_in_use` (`rule_id`),
  `workflow_rule_limit_reached` (`limit`, 500), `workflow_risk_signal_id_in_use`
  (`risk_signal_ids`), `workflow_trigger_changed`
  (`expected_trigger_object_type`, `current_trigger_object_type`),
  `workflow_legacy_workflows_active` (`scenario_id`),
  `workflow_rule_unsupported` (`rule_id`). A `DELETE` of a rule that does not
  exist is `404` `workflow_rule_not_found`.
- Other codes: `invalid_request`, `workflow_rule_invalid`,
  `workflow_rule_id_mismatch` (400); `human_operator_required`,
  `membership_required`, `workflow_access_denied`, `authorization_denied`
  (403); `scenario_not_found` (404); `workflow_service_unavailable` (500);
  `data_model_unavailable` (503).
- Bodies are limited to 327,680 bytes (320 KiB): `413`
  `workflow_body_too_large` with `details.limit_bytes`. The largest valid rule
  measured 252,798 bytes (10 signals with 4 KiB subject expressions, maximal
  names and tags), and the cap adds about 25% for formatting.
- `condition.null_semantics`: see "Condition-tree null semantics".

### Rule-function catalogue and features

`GET /v1/rule-functions` arguments carry additive, generated fields:
`position` (1-based, positional arguments), `value_kind` (`constant` when only
a literal is accepted), `allowed_values` (the closed set validation accepts),
and `constraints` (`pattern`, `max_bytes`, `format` `duration` | `regexp`,
`max_duration_seconds`, `case_insensitive`). They are built from the same
constants as validation, and `catalog_test.go` fails if either drifts.
Functions may carry `requires_feature`, a key of
`GET /v1/tenants/{tenantId}/features` (`scenarios:read`, human sessions),
which returns booleans only: `statistical_functions`, `anomaly_scoring`,
`network_owner_lookup`, `geoip`, `monitors`.

The response also carries `name_constraints`. It gives `anomaly_alias`,
`anomaly_feature_set` and `anomaly_feature`, each a `pattern`; the feature
also has `max_bytes` and `forbidden_suffixes` (`__missing`). These come from
the validators the anomaly registry applies, and
`rule_name_constraints_test.go` checks that they agree. Statistical profile
and seen-value set names belong to ingestion-service, which publishes them at
`GET /v1/statistical-definitions/name-constraints`. The engine keeps no copy.

## Training exclusions

`core.training_exclusions` (migrations `000036`, `000037`, `000038`) records tenant
records that must not feed behavioural baselines or anomaly-model training
(`STATISTICAL_INTELLIGENCE_PLAN.md` section 3.6). The decision engine owns the
table. Ingestion and the trainer read it only through the versioned view
`core.training_exclusions_v1`.

### Sources

| Source (`source`) | Written when | Where | Idempotency key (`source_ref`) | Reversible |
| :--- | :--- | :--- | :--- | :--- |
| `decision_outcome` | Decision outcome is `decline` or `block_and_review` | Decision persist transaction | decision id | No |
| `investigator_review` | Investigator review action `decline` | Case-review transaction (`/v1/investigator/.../review`) | review `operation_id` | No |
| `screening` | Screening source status becomes `confirmed_hit` | `core.reconcile_screening_source`, in the screening projector's, inline lookup's or legacy callback's transaction | screening id | No |
| `manual` | An analyst excludes one record | `POST /v1/tenants/{tenantId}/training-exclusions` | analyst `operation_id` | Yes |
| `account_period` | An analyst excludes an account's activity over a period, for example after a case confirms account takeover | `POST /v1/tenants/{tenantId}/training-exclusions/account-periods` | analyst `operation_id` | Yes |
| `open_case` | A decision is linked to an open case, or its case closes with an outcome other than `false_positive` | `POST /internal/case-training-state` (case-manager callback) | `<decision_id>:<sequence>` of the activating event | By the system only: case closed as `false_positive`, or decision unlinked |

Record-scope system exclusions use the decision's trigger record
(`core.decisions.object_type`, `object_id`).

Investigator reviews: `core.investigator_reviews.status` allows only `approve`
and `decline`. There is no separate "confirmed fraud" or "suspicious" value.
`decline` is the investigator's judgement that the reviewed transaction must
not proceed, so it records an exclusion. `approve` records nothing. Reviews are
only possible for `review` and `block_and_review` decisions.
`block_and_review` decisions already carry a `decision_outcome` exclusion, and
an `approve` review does not remove it (plan: decision-outcome exclusions are
never reversed).

Screening: a confirmed screening match arrives through the existing
decision-owned function `core.reconcile_screening_source`. The screening
projector already calls this function for every decision-linked source change
(`screening-service/EXECUTION_PROJECTION.md`), and so do the inline lookup and
the legacy `/internal/screening-status-updates` callback. Migration `000037`
makes the function also write the exclusion in that same transaction when the
source status is `confirmed_hit`. No new callback is needed, and screening
needs no change.

Open cases: case-manager sends one training-state event per (case, decision)
change to `POST /internal/case-training-state`
(`backend/case-manager-service/TRAINING_STATE_CONTRACT.md`, schema version 1).
Each event is a full snapshot of the decision's case state.

- Ordering. `core.case_training_states` keeps `last_sequence` per
  `(tenant_id, decision_id)`. An event applies only when its `sequence` is
  larger, through a conditional upsert in the same transaction as the
  exclusion change. Stale and duplicate events return `200` with
  `status: "stale"` and change nothing. Concurrent duplicates serialize on the
  state row, so exactly one applies.
- Effect of the newest event: `case_status` null (`unlinked`) means no active
  exclusion from this source; `open` means an active exclusion; `closed` with
  outcome `false_positive` reverses it; `confirmed_risk`, `valuable_alert`,
  `unset` and any unrecognised outcome keep it. The reversing set is
  `training.CaseReversingOutcomes`. Keeping the exclusion for `valuable_alert`
  is a product default that still needs confirmation.
- Rows. The exclusion covers the decision's trigger record
  (`core.decisions.object_type`, `object_id`, tenant-qualified). Every
  activation inserts a new row, and a reversal is final for that row. A
  decision that is linked, closed as a false positive and then reopened
  therefore has two rows: one reversed, one active. A partial unique index
  allows at most one active `open_case` row per decision. This keeps the
  guard trigger (append-only, one-way reversal) and the `v1` consumer
  contract (state keyed by `exclusion_id`) unchanged. Closing as
  `confirmed_risk` leaves the active row as it is and does not republish it.
  On a transfer between cases, the active row from the first case is kept
  when the `linked` event of the new case wins; the current case is in
  `core.case_training_states`.
- Unknown decision. An event for a decision that does not exist in the tenant
  is still recorded (`decision_found = false`, with the effect it would have
  had) and answered `200` with `status: "decision_not_found"`. The warning log
  event is `case_training_state.decision_not_found`. Decisions are persisted
  before case-manager can link them, so this points to a deleted decision or
  a cross-service defect. Retrying could never succeed, so the sender is not
  asked to retry. A later event for the same decision is applied normally.
  Count with
  `SELECT count(*) FROM core.case_training_states WHERE NOT decision_found`.
- Responses. `400` is returned only for malformed bodies, and unknown fields
  are ignored. A `schema_version` other than `1` returns `422` and is neither
  applied nor recorded: the sender retries, then parks the event as failed
  until an operator replays it after this receiver is upgraded. `503` means
  the event cannot be applied right now (database unavailable, a 2 s lock
  timeout on a competing delivery, a statement timeout). `401` and `403` mean
  a deployment defect.
- Analysts cannot reverse `open_case` rows (`409`).

Operator steps to enable the open-case source:

1. Apply migration `000038`.
2. Regenerate the service public-key ring from `backend/platform-auth/services.json`,
   so that the `case-manager-worker` (and `case-manager-service`) identities the
   decision engine trusts carry `training-exclusions:case-events` for audience
   `urn:fraud:decision-engine-service`. Deploy it to the decision engine.
3. Set `CASE_TRAINING_STATE_DECISION_ENGINE_URL` (compose; case-manager-worker
   `TRAINING_STATE_DECISION_ENGINE_URL`) to the decision-engine base URL, for
   example `http://decision-engine-service:8082`. While it is empty, events
   stay pending in case-manager.
4. Run the case-manager backfill once per tenant, for links that predate
   case-manager migration `000016`:
   `/app/outbox -lane training-state -tenant <uuid> -backfill`.

### Change feed and the sequence

Consumers read rows where `change_seq` is greater than their cursor, in
ascending order. Writers never draw `change_seq` themselves. If a writer took
a sequence value inside its own transaction under READ COMMITTED, a
transaction holding a smaller value could commit after a consumer had already
read a larger one, and that row would never be delivered.

Instead:

1. Writers insert rows with `change_seq` NULL (pending). The guard trigger
   rejects any insert that carries a value.
2. `core.assign_training_exclusion_sequence(batch)` numbers committed pending
   rows. It holds a transaction-level advisory lock (try-lock, `-1` when
   contended) and uses a `CACHE 1` sequence. Sequencer transactions are
   therefore strictly serialized, and they commit in the order of the numbers
   they draw.

So every `change_seq` a consumer can see was committed after every smaller
`change_seq` that will ever exist. Gaps (from rolled-back sequencer runs) are
never filled later, so a consumer may skip them.

A reversal sets `change_seq` back to NULL. The guard trigger enforces this on
any reversing update. The row is then numbered again with a larger value, so a
cursor consumer sees the reversal.

The guard trigger also makes rows append-only:

- no delete
- immutable identity and audit columns
- a one-way, final reversal
- `change_seq` assignable only inside the sequencer function

The River periodic job `training_exclusion_sequence` runs the sequencer:

| Setting | Default |
| :--- | :--- |
| `TRAINING_EXCLUSION_SEQUENCE_INTERVAL` | `10s` |
| `TRAINING_EXCLUSION_SEQUENCE_BATCH_SIZE` | `1000` |
| `TRAINING_EXCLUSION_SEQUENCE_MAX_BATCHES` | `50` |
| `TRAINING_EXCLUSION_SEQUENCE_QUEUE_NAME` | `training_exclusion_sequence` |

Each batch is one autocommit statement. Cursor consumers lag by up to one
interval. If the worker is stopped, rows stay pending: the view still shows
them, but no cursor consumer receives them. Watch
`SELECT count(*), min(changed_at) FROM core.training_exclusions WHERE change_seq IS NULL`.

### `core.training_exclusions_v1` contract

| Column | Type | Meaning |
| :--- | :--- | :--- |
| `tenant_id` | uuid | Tenant. Every consumer query must filter or group by it. |
| `exclusion_id` | uuid | Stable row identity. Consumer state is keyed by it. |
| `change_seq` | bigint, nullable | Feed position of the row's current state. NULL means not yet published to the feed. |
| `scope` | text | `record` or `entity_period`. |
| `object_type` | text | Tenant table (data-model object type). |
| `object_id` | text, nullable | Record id. Set only when `scope = record`. |
| `entity_field` | text, nullable | Field of `object_type` that identifies the account. Set only when `scope = entity_period`. |
| `entity_value` | text, nullable | Value of `entity_field`. Set only when `scope = entity_period`. |
| `time_field` | text, nullable | Timestamp field of `object_type` that the period applies to. Set only when `scope = entity_period`. |
| `period_start` | timestamptz, nullable | Inclusive. Set only when `scope = entity_period`. |
| `period_end` | timestamptz, nullable | Exclusive. At most 366 days after `period_start`. |
| `source` | text | `decision_outcome`, `investigator_review`, `screening`, `manual`, `account_period` or `open_case` (added by `000038`; consumers must accept new values). |
| `reason_code` | text | Machine reason, for example `decision_decline` or `account_takeover`. |
| `decision_id` | uuid, nullable | Related decision for the system sources. |
| `excluded_at` | timestamptz | When the exclusion was recorded. |
| `reversed_at` | timestamptz, nullable | When it was reversed. Reversal is one-way per row. A re-activated open-case exclusion is a new row. |
| `active` | boolean | `reversed_at IS NULL`. |

Semantics consumers must rely on:

- A `record` row covers `(tenant_id, object_type, object_id)`.
- An `entity_period` row covers every record of `object_type` in that tenant
  where `entity_field = entity_value` and
  `period_start <= time_field < period_end`. The decision engine cannot
  enumerate tenant records, so the consumer expands the row against its own
  data (for ingestion, the tenant table, read through the definition that owns
  the profile).
- A record is excluded while at least one active row covers it. Several rows
  can cover the same record, for example a decline in two scenarios plus a
  manual exclusion. Retract a record's contribution once, when its first
  covering row becomes active. Re-add it only when no active covering row
  remains.
- Rows are level-triggered state. Process each row by `exclusion_id` against
  your own applied state:
  - active and not applied: retract
  - reversed and applied: re-add
  - otherwise: no-op

  A replay of the feed is then a no-op. A row first seen already reversed was
  never applied, so it is skipped.
- Cursor read:
  `SELECT ... FROM core.training_exclusions_v1 WHERE change_seq > $cursor ORDER BY change_seq LIMIT $n`.
  It uses `training_exclusions_change_seq_key`. Store the largest `change_seq`
  processed, in the same transaction as the applied effects.
- The trainer can anti-join current state directly, without a cursor:
  - active `record` rows by `(tenant_id, object_type, object_id)`, through
    `training_exclusions_record_idx`
  - active `entity_period` rows by
    `(tenant_id, object_type, entity_field, entity_value)`, through
    `training_exclusions_entity_period_idx`, with the period test on the
    record's `time_field`

  That anti-join includes rows that are not yet sequenced.
- Analyst notes, actor identities and request digests are deliberately not in
  the view.
- Changes to `v1` are additive only. A breaking change ships as
  `core.training_exclusions_v2`.

Exclusions start when `000036` is applied. Declines, reviews and confirmed
matches from before that are not backfilled.

### Analyst API

All routes are user-only.

| Route | Capability |
| :--- | :--- |
| `GET /v1/tenants/{tenantId}/training-exclusions` | `training-exclusions:read` |
| `GET /v1/tenants/{tenantId}/training-exclusions/{exclusionId}` | `training-exclusions:read` |
| `POST /v1/tenants/{tenantId}/training-exclusions` | `training-exclusions:write` |
| `POST /v1/tenants/{tenantId}/training-exclusions/account-periods` | `training-exclusions:write` |
| `POST /v1/tenants/{tenantId}/training-exclusions/{exclusionId}/reverse` | `training-exclusions:write` |

The list is keyset paginated and filters by `object_type`, `object_id`,
`source` and `active`.

Writes:

- The service re-checks current authority with `auth.CheckCapability` inside
  the mutation transaction, as adaptation mutations do. It checks the object
  type and fields against the tenant model before the transaction opens.
- `operation_id` is the idempotency key. An identical replay returns `200`
  with `replayed: true`. Reuse with a different body or by another actor
  returns `409`.
- Rows store `actor_id`, `note`, an optional `case_id` and a request digest.
  Reversals store `reversed_by`, `reversal_note` and `reversal_operation_id`.
- `decision_outcome`, `investigator_review` and `screening` rows cannot be
  reversed (`409`). Neither can `open_case` rows: only case-manager events
  reverse those.

### Backfill of decision-outcome exclusions

Decisions made before decision-outcome exclusions existed have none. An
admin starts a backfill:

| Route | Capability |
| :--- | :--- |
| `POST /v1/tenants/{tenantId}/training-exclusions/backfills` `{operation_id}` | `training-exclusions:write` |
| `GET /v1/tenants/{tenantId}/training-exclusions/backfills` (newest 50) | `training-exclusions:read` |
| `GET /v1/tenants/{tenantId}/training-exclusions/backfills/{backfillId}` | `training-exclusions:read` |

`POST` re-checks authority in the transaction, inserts a `queued` row in
`core.training_exclusion_backfills` (migration 000046) with `upper_bound` =
now, and enqueues the River job `training_exclusion_backfill` (schema
`decision_queue`) in the same transaction. It returns `202`, or `200` with
`replayed: true` for the same `operation_id`; `409` for reuse by another
actor, and `409` `training_exclusion_backfill_active` (details `backfill_id`,
`status`) while the tenant has a queued or running backfill (one per tenant,
enforced by a partial unique index).

The job walks `block_and_review`, then `decline` decisions created before
`upper_bound`, keyset by `(created_at, id)` over
`decisions_tenant_outcome_created_idx` (an index range scan, 0.16 ms for 500
rows). Each batch is one short transaction: lock the backfill row, read the
batch, build exclusions with `training.ForDecisionOutcome` (as the decision
transaction does) and insert them with the same `CreateMany` (`ON CONFLICT DO
NOTHING` on the decision id), so the sequencer assigns `change_seq` exactly as
for live rows, then save the cursor and counters. It is idempotent: a rerun or
a second backfill inserts nothing new. Concurrent runners serialize on the row
lock. A run processes at most `MAX_BATCHES_PER_RUN` batches and snoozes;
failures increment `failed_attempts`, record `last_error` and mark the backfill
`failed` after the last attempt. Progress is visible through `status`,
`cursor_outcome`, `cursor_created_at`, `scanned_count`, `inserted_count` and
`batches`.

Configuration (worker): `TRAINING_EXCLUSION_BACKFILL_QUEUE_NAME`
(`training_exclusion_backfill`, one worker), `_BATCH_SIZE` (500, 1–5000),
`_MAX_BATCHES_PER_RUN` (40), `_PAUSE` (2s, 1s–10m), `_MAX_ATTEMPTS` (10). One
backfill holds at most one connection at a time.

Measured decision-path impact (18,000 decisions, 38 batches of 500, about
10–11 ms per batch transaction, 390–430 ms in all): a decision-outcome
exclusion insert alone p50 about 0.6 ms, p99 0.95–3.1 ms; during the backfill
p50 0.68–0.76 ms, p99 about 1.9 ms.

The router serves these routes only while `training-exclusions:read` and
`training-exclusions:write` are registered in the shared `platform-auth`
catalog. They now are. A route declared with an unregistered capability would
fail at startup. System-source exclusions are written regardless.

## AI Assist model-call opt-in

AI Assist sends tenant evidence to an external model provider, so model calls
are **opt-in per tenant**. A tenant's data is sent only while an explicit
`core.adaptation_tenant_settings` row says `model_calls_enabled = true`; no row
means disabled. Operations details are in
[`tools/adaptation-review/docs/AI_ASSIST_OPERATIONS.md`](tools/adaptation-review/docs/AI_ASSIST_OPERATIONS.md).

| Route | Capability |
| --- | --- |
| `GET /v1/tenants/{tenantId}/adaptation/settings` | `adaptation:read` |
| `PUT /v1/tenants/{tenantId}/adaptation/settings` | `clients:approve-sensitive` (current) and `adaptation:read` |
| `GET /v1/tenants/{tenantId}/adaptation/settings/events?limit=&cursor=` | `adaptation:read` |

- `GET settings` returns `{model_calls_enabled, explicit, reason, updated_by,
  updated_by_name, updated_at, version, deployment}`. Without a row:
  `model_calls_enabled: false`, `explicit: false`, `version: 0`. `deployment`
  is `{provider, model, scheduled_reviews_enabled, reported_at}` from the
  worker's start-up report in `core.adaptation_deployment_info`, or `null` when
  no worker has reported yet.
- `PUT settings` takes `{model_calls_enabled, reason?, expected_version}`;
  `expected_version: 0` creates the row. The row (locked `FOR UPDATE`, or
  inserted with `ON CONFLICT DO NOTHING` for version 0) and one audit event in
  `core.adaptation_tenant_setting_events` are written in one short
  transaction; the actor is the signed principal. A stale version, or a lost
  race to create the row, is `409 review_conflict`.
- Changing the opt-in uses `clients:approve-sensitive`, the existing
  administrator capability for approving sensitive data access by an external
  party (Tenant Administrators and the tenant-scoped Platform Administrator).
  `adaptation:run`/`adaptation:approve` holders cannot enable or disable it.
- `GET settings/events` is a keyset page (default 20, at most 100) over the
  `(tenant_id, occurred_at DESC, id DESC)` index, newest first:
  `{"events":[{id, model_calls_enabled, previous_enabled, reason, actor_id,
  actor_name, version, occurred_at}], "pagination":{next_cursor?, has_more}}`.
- Every model-calling entry point (`POST run-requests` for manual reviews and
  setup suggestions) refuses while disabled with `409`
  `{"error":{"code":"model_calls_disabled","message":"AI Assist model calls are off for this tenant. An administrator must enable AI Assist for this tenant before its data is sent to a model provider."}}`.
  Proposal feedback only records a request; the next review run is gated.

Migration `000056_adaptation_model_calls_opt_in` creates the audit and
deployment tables and sets the column default to `false`. It backfills an
enabled row (`updated_by = 'migration:000056'`) and a matching audit event for
every tenant without a row that already has AI Assist runs, run requests or
proposals, so their behaviour is unchanged; other tenants without a row become
disabled, and existing rows are untouched. Its rollback refuses while any
audit event by a person exists; otherwise it removes the unchanged backfilled
rows, restores the `true` default and drops both tables. The worker requires
000056 (it writes `core.adaptation_deployment_info` on start).

## Starter rule packs

A starter rule pack is a versioned, tenant-agnostic set of rule templates that a tenant can import instead of writing
its first scenario by hand. Packs are JSON files embedded in the binary (`internal/domain/rulepacks/packs/*.json`,
`go:embed`); every pack is parsed and checked when the catalogue is first read and in `go test`
(`TestCatalogueLoads`, `TestEveryShippedTemplateValidatesAgainstReferenceModel`).

| Pack | Rules | Reads |
| --- | --- | --- |
| `payments-api-key-misuse` | 17 rules on how API keys are used: new source IPs, keys shared across sources, revoked or compromised keys, client drift, concurrent use, failure bursts, route fan-out, probing narrations, dummy destinations, micro-amount bursts, amount laddering, out-of-band callbacks | 3 seen-value sets, 4 lists |
| `payouts-disbursements` | 9 payout rules: watchlisted or new beneficiaries, products without payout permission, cross-product payouts, dormant accounts, daily caps, velocity spikes against the account's own baseline, batches above the balance, accounts draining a shared funding account | 1 seen-value set, 1 profile, 2 lists |
| `collections-amount-anomalies` | 2 collection rules: amount far above the account's baseline, large amounts on recently opened accounts | 1 profile |

Each template declares:

- **Roles**: the semantic fields it needs (for example "API key", "amount", "event time"), each with accepted field
  types and name hints. Formulas use `$role` placeholders, never tenant field names.
- **Parameters** with defaults and bounds (numbers, ISO-8601 durations, text, RE2 patterns), at pack or rule level.
- **Statistical definitions** (entity profiles, seen-value sets) and **custom lists** the rules read, named
  `<pack prefix>_<name>` in the tenant.
- **Variants**: a rule can have several formulas; the first one whose roles are all mapped is used (for example a
  callback rule that checks the callback URL and the narration, or only one of them).

### Import flow

1. Pick a pack (`GET .../rule-packs`, `GET .../rule-packs/{packId}`; the detail ranks the tenant's tables by the rules
   the suggested mapping makes available).
2. Map roles to fields (`POST .../preview`). The backend suggests a field only when a compatible field's name matches a
   hint, each field fills one role, and the person confirms or changes every binding.
3. Choose rules, scores, parameters and thresholds. Rules whose roles are not mapped are returned with
   `available: false`, the reason ("Needs a field for: …") and the missing roles; they are never dropped.
4. The preview validates the trigger and every selected rule with the decision engine's own validators
   (`ValidationService.ValidateCandidateAgainst`, the same structural, type, aggregate and statistical-reference checks as
   scenario authoring). Definition reads go through an overlay: the tenant's real definitions plus the ones the import
   would propose, treated as usable. A pack definition reuses an existing definition of the same name and structure;
   otherwise the first free name (`name`, `name_2` … `name_9`) is proposed. Existing definitions that ingestion is still
   building are reported under `validation.waiting` and do not block the import.
5. Import (`POST .../imports`, `Idempotency-Key`). The selection is previewed again and stored as a pending
   `tenant_setup` proposal. Nothing is created in any other service.
6. Review and apply on the AI Assist setup review UI (`/detection/rule-packs/imports/{proposalId}`), item by item, with
   the existing commands `POST /v1/tenants/{tenantId}/adaptation/proposals/{proposalId}/setup-items/{itemId}/decision`
   and `.../setup-apply`: definitions are created by the reviewer through ingestion's API and recorded; the scenario
   section creates the empty custom lists the accepted rules read and one new scenario with an unpublished draft
   iteration. Nothing is published.

An import is labelled as generated from a pack, not by AI: the revision records `generator_provider = 'none'` and
`generator_model = 'rule-pack:<id>@<version>'`, and the content carries a notice saying so. No model is called, so the
import works when AI Assist model calls are disabled for the tenant and without the model-call opt-in.

### Routes and capabilities

| Method | Path | Capability |
| --- | --- | --- |
| GET | `/v1/tenants/{tenantId}/rule-packs` | `scenarios:read` |
| GET | `/v1/tenants/{tenantId}/rule-packs/{packId}` | `scenarios:read` |
| POST | `/v1/tenants/{tenantId}/rule-packs/{packId}/preview` | `scenarios:read` |
| POST | `/v1/tenants/{tenantId}/rule-packs/{packId}/imports` | `scenarios:write`; the service also requires current `adaptation:read` |
| GET | `/v1/tenants/{tenantId}/rule-pack-imports` | `adaptation:read` |

All routes need a signed-in person of the tenant. Review and apply keep their capabilities (`adaptation:review`,
`adaptation:approve`, `scenarios:write`, `ingest:write` in the browser); applying a scenario whose accepted rules read
lists also requires `lists:write`. Only predefined roles holding `adaptation:*` (tenant administrators) can review an
import today; platform builders can preview but not import.

### Storage

Decision-engine migration `*_rule_pack_imports` makes `core.adaptation_proposals.run_id` nullable and adds
`source` (`'model'` for every existing row, `'rule_pack'` for imports) with a check that model proposals keep a run and
imports have none, plus a partial index `(tenant_id, created_at DESC, id DESC) WHERE source = 'rule_pack'` for the import
list. AI Assist proposal lists and the pending-proposal count read only `source = 'model'`. The down migration refuses
while rule-pack proposals exist (their review history is audit data). Lists are inserted into `core.custom_lists`
(decision-engine owned) inside the scenario apply transaction with `ON CONFLICT (tenant_id, lower(name)) DO NOTHING`:
an existing list of that name is kept as it is.

### Limitations

- Packs only use functions the default aggregate pushdown policy serves (no MIN/MAX aggregates) and per-record fields;
  rules that need batch-level evaluation, other event sources (gateway or admin logs), registries of registered IPs or
  countries, or links between transactions are not in the packs.
- Lists are created empty: rules that read them never match until entries are added.
- New profiles must be built by ingestion before the scenario section can be applied (`dependencies_not_ready`), and
  definition reads are cached for up to 10 seconds, so an apply right after creating definitions may need a retry.
- Name hints are English field-name fragments; unusual field names need manual mapping.

## Rule evaluation semantics

Every scenario iteration pins an `evaluation_semantics` version
(`core.scenario_iterations.evaluation_semantics`, returned read-only as
`evaluation_semantics` on iteration responses). A committed iteration is never
re-interpreted: changing what a published rule means requires a new version,
as v2 did for and/or ordering.

| Version | and / or | A null operand |
| --- | --- | --- |
| `v1` (column default; iterations stored before versioning) | authored order, stop at the first decisive or null child | comparisons answer a boolean (`eq(null, x)` false, `eq(null, null)` true, `neq(null, x)` true, `gt`/`gte`/`lt`/`lte` false; `in` false, `IsNotInList` true). String predicates, arithmetic, `not`, `and`, `or` raise a null operand and the rule is skipped. |
| `v2` | cheapest cost tier first, Kleene short-circuit; after a null or error, Aggregator-tier children are not dispatched | as v1 |
| `v3` (every new draft) | as v2, but a null child does not stop Aggregator-tier children (only an error does) | null is a value: every comparison, membership, string predicate, `matches_pattern`, `lower`/`upper`, `parse_time` and arithmetic operator with a null operand is null; `not(null)` is null; and/or follow Kleene logic. A rule whose formula is null is **skipped**. |

**Which version applies.** `POST .../iterations` (new draft), a draft cloned
from any iteration, and drafts created from adaptation proposals are pinned to
`v3`. The iteration they were cloned from keeps its version. Published
iterations keep evaluating exactly as before until a draft is published to
replace them. Feature expressions of anomaly feature sets always evaluate under
`v2`, so a feature value (and its missing-value encoding) never depends on a
scenario's version.

**v3 truth tables** (`N` = null; `x`, `y` non-null):

| Operator | `x op y` | `N op y`, `x op N`, `N op N` |
| --- | --- | --- |
| `eq`, `neq`, `gt`, `gte`, `lt`, `lte` | boolean | N |
| `contains` (string), `StringNotContain`, `ContainsAnyOf`, `ContainsNoneOf`, `starts_with`, `ends_with` | boolean | N |
| `in` / `IsInList`, `contains` (list) | true on a match; otherwise N if the list holds a null element, else false (SQL `IN`) | N |
| `IsNotInList` | `not in` (N stays N) | N |
| `add`, `subtract`, `multiply`, `divide` | number | N |
| `not` | `not(true)` = false, `not(false)` = true | `not(N)` = N |

| and | true | false | N |
| --- | --- | --- | --- |
| **true** | true | false | N |
| **false** | false | false | false |
| **N** | N | false | N |

| or | true | false | N |
| --- | --- | --- | --- |
| **true** | true | true | true |
| **false** | true | false | N |
| **N** | true | N | N |

The answer does not depend on child order: cheap children run first and a
decisive child (false for and, true for or) ends evaluation; otherwise every
child is evaluated, including Aggregators. An error (not a null) in a cheap
child still stops Aggregator-tier children from being dispatched and fails the
evaluation unless a decisive child is found.

Operators that cannot answer null (for example `score_computation`,
`string_template`, a statistical function whose required argument is null)
still raise a null operand; under v3 the operators above treat it as a null
operand.

**Switch fallback errors.** When no `Switch` branch triggers, the `fallback`
score computation applies. Under `v1` and `v2` an evaluation error inside the
fallback, or a fallback that does not resolve to a score computation, was
swallowed and the default result (`triggered`, `default: true`, modifier 0)
was returned instead; iterations pinned to those versions keep that published
behaviour. Under `v3` both surface like any other evaluation error: the rule
evaluation fails (a null operand inside the fallback skips the rule as usual)
instead of silently scoring the default. Note that rule formulas are evaluated
with evidence, which evaluates every named child of a node (the fallback
included, whether or not a branch triggered) before the node itself, so in a
rule formula a fallback *evaluation error* already failed the rule under every
version; what changes for rule formulas under `v3` is the non-score fallback.
For trigger formulas and workflow `payload_evaluates` conditions (evaluated
without evidence, fallback evaluated only when no branch triggers) both cases
change under `v3`.

**Testing for missing data.** Authors handle null explicitly with:

- `is_null(x)` (true when null; never null itself), `IsEmpty(x)` (null or
  `""`), `IsNotEmpty(x)`, and `not(is_null(x))`;
- `coalesce(x, default)` for a value, or `coalesce(comparison, false)` to
  treat a comparison on missing data as false (v3);
- `or(is_null(x), gt(x, 5))` to treat missing data as a hit.

A literal null in a rule comparison (`eq(field, null)`) is rejected by
validation (operand types must match) under every version, so it is not a
null test; use `is_null`. In an Aggregator `Filter`, a literal null value keeps
its meaning `IS NULL` (`=`) / `IS NOT NULL` (`!=`).

**Rule outcomes.** `hit` and `no_hit` come from a true or false formula;
`skipped` from a null formula (with `skip_reason`); `snoozed` from an active
snooze. Skipped and no_hit both contribute 0 to the score. Skipped executions
store and return their evaluation tree (`evaluation`) like no_hit: the
evaluated part of the formula, branches that were not evaluated marked
`skipped`, and on each null node `details.null_reason` (`null_operand`, or the
function's own reason such as `insufficient_history`), `null_operands` (which
operand was null: `left operand`, `right operand`, `child`, `child 2`, a named
argument, `list element`) and `operand_null_reasons` (the operand's own
`null_reason`). Under v3 the `skip_reason` follows the null down the tree, for
example `gte left operand is null (z_score insufficient_history)`. Phantom
(test-run) executions store outcome and `skip_reason`, and an evaluation tree
only when their outcome differs from the live iteration's matching rule (see
"Test-run live-versus-draft comparison" below).

**Triggers and workflow conditions.** A scenario trigger and a workflow-rule
`payload_evaluates` condition select: only true selects. Under v3 a null
result means "not triggered" / "condition not met" (like SQL `WHERE`), not an
error. Under v1/v2 a null operand there fails the evaluation as before (the
whole decision request fails; this is kept by design, since v1/v2 must not be
re-interpreted, and v3 is the fix). The structured workflow and screening
condition trees (`condition_tree`) carry their own `null_semantics`, below.

**`score_computation` and a null child (review).** Under every version a
`score_computation` branch whose trigger is null is not triggered and adds
nothing; when every branch is null the `Switch` fallback applies. This is SQL
`CASE` behaviour and is consistent with v3, so it is unchanged
(`TestScoreComputationNullChild`). One pre-existing defect was found and left
unchanged: an error while evaluating the `Switch` fallback is swallowed and
the fallback is treated as absent, under every version.

### Condition-tree null semantics

The root of a structured condition tree has `null_semantics`:

- `two_valued`: a missing or null field never matches a comparison
  (`neq` and `not_exists` match it). Every tree stored before this field
  existed is `two_valued` and keeps evaluating exactly as before.
- `three_valued` (Kleene, like v3 rules): a missing or null field is unknown,
  a comparison on it is unknown, `all`/`any` follow Kleene logic, and only a
  true root matches. `exists` is true only for a present, non-null value and
  `not_exists` is its negation (never unknown). A literal null comparison
  value is rejected.

Defaults: the workflow and screening authoring APIs save a new condition as
`three_valued` when the client omits the field, and keep the stored value on
an update that omits it, so an older client never changes a live rule. The
legacy workflow-rules API stores what it is sent (empty = `two_valued`). GET
responses of the authoring APIs always return the field.

**Upgrading a condition to `three_valued`.** Save it with
`"null_semantics": "three_valued"`. Conditions that change: `neq` and
negations on a missing field stop matching; `any` with an unknown child and
no true child no longer matches. Add an `exists`/`not_exists` leaf where a
missing field should still match.

**Aggregates.** Aggregator filters run in SQL, where a row whose field is NULL
never satisfies a comparison (`NULL > 5` and `NULL <> 'x'` are unknown, so the
row is not counted). This is consistent with v3. Under v3, a filter whose
value is computed (for example `device_id = trigger.device_id`) and resolves to
null makes the Aggregator null instead of counting the rows whose field IS
NULL; the comparison using it is null and the rule is skipped without a
query. Under v1/v2 such a value still compiles to `IS NULL`.

### Upgrading to v3

Nothing changes for a published iteration. When a scenario's next draft is
created (it is pinned to v3) and published, its rules on nullable data change
as follows, which a live-versus-phantom test run shows before publishing:

- A comparison on missing data goes from `no_hit` to `skipped` (same score).
- Negations and `neq`/`IsNotInList` on missing data go from `hit` to `skipped`:
  `not(gte(z_score(...), 3))` with insufficient history, `neq(channel, "web")`
  with no channel. This lowers the score and can change the decision outcome;
  add `or(is_null(x), ...)` where missing data should still score.
- `or(starts_with(null_field, "x"), <Aggregator comparison that is true>)` is
  now a `hit`: v2 stopped before the Aggregator once a cheap child raised a
  null operand and skipped the rule. (A v2 comparison on null answered false,
  so v2 still evaluated the Aggregator in that case.)
- A trigger or `payload_evaluates` condition that relied on `not(...)` or `neq`
  being true for missing data no longer selects; one that raised a null
  operand (for example `starts_with` on a null field) no longer fails the
  evaluation.
- A rule that counts rows matching the trigger record's null field
  (Aggregator filter value is null) is skipped instead of counting the NULL
  rows.
- `workflow` rule-hit conditions only see `hit` executions, so a rule that
  becomes skipped no longer fires them.
- Test-run statistics, the adaptation summaries and any report counting
  `no_hit` see those executions as `skipped`.

The test-run `semantics_parity` block evaluates the draft under v1, v2 and v3
and compares the live iteration with the draft (`live_vs_draft`): see
"Test-run live-versus-draft comparison".

### Test-run live-versus-draft comparison

`POST .../test-runs/{testRunId}/evaluate` returns `semantics_parity` (it was
computed but not returned before): the draft's trigger, outcome and score
under v1, v2 and v3, `matches` (v1 = v2), `v3_matches` (v3 = v2), and
`live_vs_draft`, which compares the live iteration (under its own pinned
semantics) with the draft. `live_vs_draft.category` is the largest change, in
precedence order `trigger_changed` > `outcome_changed` > `score_changed` >
`rule_outcomes_changed` > `unchanged`. When both sides triggered,
`rule_changes` lists rules whose outcome differs or that exist on one side
only (`absent`), matched by stable rule id, then by unique name. A parity
failure is logged and reported in `semantics_parity.error` instead of being
dropped.

Every evaluation stores one `core.test_run_comparisons` row (migration
000045), in the same transaction as the phantom decision and its rule
executions, including evaluations where the draft did not trigger
(`phantom_decision_id` null). `GET .../test-runs/{testRunId}/outcome-changes`
returns counts for all five categories (one `GROUP BY` over the index
`(tenant_id, test_run_id, category, created_at DESC, id DESC)`) and, with
`category`, a keyset page (`limit` 1–200, default 50, opaque `cursor`).

Phantom rule executions whose outcome differs from the live rule's store the
draft's evaluation tree in `phantom_rule_executions.evaluation`, and the live
outcome in `live_outcome`. Others store none. Bounds: one tree at most
16 KiB of JSON (measured trees are 0.2–2.2 KiB: a threshold 206 B, three
conditions 879 B, a 50-value list 1,511 B, nine nested comparisons 2,221 B),
at most 16 per phantom decision; a larger or further tree is stored as a root
stub with `details.evaluation_omitted` (`too_large` or `decision_limit`), so
the worst case is 256 KiB per evaluation. `GET .../phantom-decisions/
{phantomDecisionId}/rule-executions` returns them in rule display order.

Live-only rules: a changed live rule with no draft counterpart (draft
outcome `absent`) has no phantom rule execution. Until migration 000051 it was
counted in `changed_rule_count` but appeared nowhere else, so the count and
the stored executions disagreed. The comparison row now records
`live_only_rule_count` (exact) and `live_only_rules`, which holds at most 64
entries of `{rule_name, live_rule_id, stable_rule_id, live_outcome}`. The
rule-executions read returns them as `live_only_rule_changes` and
`live_only_rule_count`, read through the existing partial index on
`phantom_decision_id`. The plan is in
`documentation/test-run-retention-query-plans.txt`. For every comparison,
`changed_rule_count` equals the executions that carry a `live_outcome` plus
`live_only_rule_count`. Rows written before 000051 have a null
`live_only_rule_count`, meaning unknown, not zero. The outcome-changes list
items also carry `live_only_rule_count`.

No live decision id or live evaluation tree is stored for a test-run
evaluation. The live side is evaluated in memory for the comparison and never
persisted as a decision, so no id exists for the UI to fetch. The live rule
executions and their trees are returned only in the `POST .../evaluate`
response.

Statistics: `GET .../test-runs/{testRunId}/decision-data-by-score` and
`GET .../data-by-rule-execution` are one aggregate statement each (response
shapes unchanged; lists are now ordered by outcome then score, and by
`rule_id`). The summary is an index-only `GROUP BY` over
`phantom_decisions_run_outcome_score_idx` (migration 000050); the rule
statistics probe each of the run's phantom decisions'
executions by index inside the statement, so the work is proportional to the
run, not to the table. Previously the rule statistics issued one read per
phantom decision (1 + N statements) and both loaded every phantom decision
row. Plans and measurements are in
`documentation/test-run-retention-query-plans.txt`.

Retention: trees, phantom decisions and comparisons live as long as their
test run, and the `test_run_retention` River job (decision-engine worker,
schema `decision_queue`, queue `RISK_STATE_PRUNE_QUEUE_NAME`, every
`TEST_RUN_PRUNE_INTERVAL`) deletes runs that ended more than
`TEST_RUN_RETENTION` (default 90 days) ago. A run ends when it is cancelled
(status `down`, at `updated_at`) or when it expires (`expires_at`); a run that
is still active has its end in the future and is never pruned. Nothing else
pins a test run: publications and approvals reference scenario iterations,
not test runs, and the draft iteration a run evaluated is not deleted. A pass
lists the oldest-ended runs by the expression index `test_runs_ended_at_idx`
(migration 000049) and deletes each in short transactions: lock the run row
(only if it still qualifies), delete at most `TEST_RUN_PRUNE_BATCH_SIZE`
phantom decisions (their rule executions and comparisons cascade by index),
else that many comparisons without a phantom decision, and delete the run row
once it is empty. A pass stops after `TEST_RUN_PRUNE_MAX_BATCHES` transactions
(worker timeout 5 minutes, below the River rescue threshold) and the next
pass resumes; an interrupted pass leaves every remaining row consistent. Plans
are pinned in `documentation/test-run-retention-query-plans.txt`. A changed
trigger stores no tree (the trigger has no
evidence path). Cost: an evaluation now runs the draft three times for parity
plus once for the phantom and once live; this is the test-run path only.

## Pattern matching

`matches_pattern(value, pattern)` uses Go `regexp` (RE2: linear time, no
backreferences). The pattern must be a constant of at most 512 bytes. It is
compiled when the rule is validated, so an invalid pattern is rejected at
authoring time. Compiled patterns are cached. A null value raises a null
operand under v1/v2 (the rule is skipped) and is null under v3 (see "Rule
evaluation semantics").

## Statistical rule functions

Six functions compare the record under evaluation with the history that
ingestion keeps. They read ingestion-owned data only through its versioned
views: the definition views `core_ingestion.profile_definitions_v1` and
`seen_value_definitions_v1` (ingestion migration 000007), and the row views
`entity_profiles_v1`, `entity_seen_values_v1`,
`entity_seen_value_entities_v1` and `entity_seen_value_records_v1` (ingestion
migration 000008, which must be applied before this version of the decision
engine is deployed). An `is_novel` call reads all three seen-value views in
one indexed statement. Nothing is written. Every argument is
named. `profile`, `set`, `stat` and `lookback` must be constants.

| Function | Arguments | Returns |
| --- | --- | --- |
| `profile_stat` | `profile`, `stat` | the statistic, as a number |
| `z_score` | `value` (number), `profile` | `(value − value_mean) / sqrt(value_variance)` |
| `percentile_rank` | `value` (number), `profile` | approximate percentile, from 0 to 100 |
| `ratio_to_baseline` | `aggregate` (number, usually an `Aggregator`), `profile`, `stat` | `aggregate / stat` |
| `is_novel` | `set`, `value` (string, ip, number or bool), `lookback` (an ISO 8601 duration such as `P30D`, or a Go duration such as `720h`; positive, at most 1095 days) | `true` if the entity had not been seen with the value in the lookback window before this record |
| `time_of_day_rarity` | `profile`, `timestamp` (timestamp) | a number from 0 to 1; higher means a rarer hour of the week for the entity |

**`stat` values**

- `profile_stat` accepts these:
  - value statistics: `mean`, `variance`, `stddev`, `min`, `p01`, `p05`, `p10`, `p25`, `p50`, `p75`, `p90`, `p95`, `p99`, `cap`, `max`, `raw_mean`, `raw_variance`, `raw_stddev`
  - counts: `sample_count`, `row_count`
  - hourly statistics: `hourly_count_p50`, `hourly_count_p95`, `hourly_count_p99`, `hourly_sum_p50`, `hourly_sum_p95`, `hourly_sum_p99`
- `ratio_to_baseline` accepts the location statistics only: `mean`, `p25`, `p50`, `p75`, `p90`, `p95`, `p99`, `cap`, `max`, `raw_mean` and the six hourly statistics. The lower-tail statistics `min`, `p01`, `p05` and `p10` are not baselines: they are close to zero for most value distributions, so a ratio to them is unstable. Compare against them with `profile_stat` instead.
- `mean`, `variance`, `stddev`, `p01` to `p99` and `cap` are winsorized at the profile cap. Ingestion computes them from a histogram with a 2% relative error. `min` and `max` are the lowest and highest histogram bins (within the same 2% of the exact extremes). `max` is **not** winsorized, so `max >= cap`. `raw_*` statistics are exact.
- `min`, `p01`, `p05`, `p10`, `p25`, `p75`, `p90` and `max` come from ingestion migration 000007. Profile rows computed before it hold NULL there until ingestion recomputes them (at most about 25 hours with ingestion's defaults), so these statistics answer null (`statistic_unavailable`) on such rows.

**Which profile row is read.** The entity value is taken from the profile's
`entity_field` in the trigger record. When the profile is partitioned, the
partition value comes from `partition_field`. Both are rendered as
PostgreSQL's `column::text`, which is how ingestion stores keys. Supported key
types are string, int, bool and ip_address. For ip_address, `inet::text` adds
`/32` or `/128`. Float and timestamp keys are rejected at validation.

**Null rules.** A function returns null rather than a wrong number when:

- the profile or set is not defined for the tenant (`profile_not_found`, `set_not_found`)
- its definition is not `ready` (profiles) or not `active` (sets)
- the entity has no profile row (`no_profile_row`). A defined profile with no row for the entity means "no history", including a profile created moments ago that has no rows at all yet. An `is_novel` lookup in an active set with nothing recorded is answered from the set's coverage like any other unseen value.
- the entity value is missing from the record
- `sufficient_history` is false
- the variance is not positive (`z_score`)
- the baseline is 0 (`ratio_to_baseline`)
- the profile has no activity (`time_of_day_rarity`)
- the answer is unknown (`is_novel`, see below)

A function's null result is not a number, but what a rule does with it
depends on the iteration's evaluation semantics (see "Rule evaluation
semantics"). Under `v3` a comparison with it is null and the rule is
`skipped`, including when the comparison is negated, and the skipped
execution keeps its evidence. Under `v1`/`v2` (published iterations pinned
before v3) a comparison with null answers false, so `gte(z_score(...), 3)` is
`no_hit` and `not(gte(z_score(...), 3))` is a `hit`; only operators that raise
a null operand (arithmetic, string predicates, a null boolean in `and`/`or`)
skip the rule. Database errors fail the evaluation. They are not turned into
null. The evidence `details` record the cause in `null_reason`, also on
skipped executions.

**Peer-group fallback.** A profile can also have a `peer_group` scope under
the same name. Its `entity_field` is the segment field. When the entity
profile is missing, the entity has no row, the entity value is absent or the
history is insufficient, the function reads the peer group of the record's
segment instead. `peer_group_fallback` in `details` shows when this happened.
If the peer row is also unusable, the result is null.

**`percentile_rank` is an approximation.** It interpolates linearly between
the value anchors available on the profile row, in this order:

| Anchor | Rank | Used when |
| --- | --- | --- |
| `value_min` | 0 | not null |
| `value_p01`, `p05`, `p10`, `p25`, `p50`, `p75`, `p90`, `p95`, `p99` | 1, 5, 10, 25, 50, 75, 90, 95, 99 | not null, and the quantile is at most `cap_quantile` (a higher quantile is winsorized to the cap, so its stored value is not its true quantile; with the default `cap_quantile` 0.999 none is dropped) |
| `value_cap` | `100 × cap_quantile` | not null, `cap_quantile < 1`, no quantile anchor already has that rank, and the cap is above the highest anchor so far |
| `value_max` | 100 | not null (not winsorized) |

`p50`, `p95` and `p99` are required; without them the result is null
(`statistic_unavailable`). NULL anchors are simply missing, so a row that
ingestion has not recomputed since migration 000007 (only `p50`, `p95`, `p99`
and the cap) gives exactly the earlier results. With `lo` the highest anchor
whose value is at most the input (ties resolve to the highest such anchor) and
`hi` the next one:

- Between anchors: `rank = lo.rank + (value − lo.value) / (hi.value − lo.value) × (hi.rank − lo.rank)`, with `rank_lower = lo.rank` and `rank_upper = hi.rank`. At an anchor the result is that anchor's rank.
- At or above the highest anchor: that anchor's rank, with bracket `[rank, 100]`. With `max` available this is 100, bracket `[100, 100]`. Without it, the result is the lower bound of the bracket.
- Below the lowest anchor: with `min` available the result is 0, bracket `[0, 0]`. Without it the result is null with `below_lowest_exposed_percentile` and bracket `[0, lowest rank]`.
- Anchors that decrease with rank violate ingestion's contract; the result is null with `percentile_anchors_inconsistent`.

`details` records `percentile_anchors` (rank → value), `rank_lower` and
`rank_upper`. Brackets treat the stored anchors as exact; the anchors
themselves carry the histogram's 2% relative error
(`histogram_relative_error`). One behaviour change applies to rows that have
not been recomputed: when `cap_quantile` is at most 0.99, quantile anchors
above it (stored as the cap) are now dropped and the cap is used at its own
rank, instead of treating the winsorized `p95` and `p99` as true quantiles.
Profiles at the default `cap_quantile` are unaffected.

**`time_of_day_rarity`** uses the profile's `hour_of_week_counts`. This holds
168 UTC buckets, where Monday 00:00 is 0. The timestamp's bucket is `h`. With
`c_k` the count in bucket k and `N = Σ c_k`, the smoothed tail probability is:

    rarity = 1 − Σ_{k : c_k ≤ c_h} (c_k + 1) / (N + 168)

This is one minus the add-one-smoothed probability mass of the hours that are
no busier than `h`. The busiest hour gives values close to 0. An hour with no
activity, for an entity active elsewhere, gives values close to 1. Smoothing
keeps short histories from producing exactly 1. `N = 0` gives null.

**`is_novel`** reproduces ingestion's `SeenBefore` exactly. The truth-table
test mirrors ingestion's cases. The window is `[Te − lookback, Te)`. `Te` is
the time of the trigger record's own use of the `(entity, value)` pair, so
the record's own sighting is never counted as an earlier use. The result is
null (unknown) in these cases:

- the entity overflowed its cardinality cap
- the window starts before the set's `coverage_start_at`
- the lookback is longer than the set's `retention_days`
- the window starts more than `retention_days` before the evaluation time.
  Rows it needs may have been pruned. This matters when `Te` lies in the past.
- the throttle makes the answer ambiguous

The set's `value_field` type renders the value, the same way as the profile
keys.

**How `Te` is chosen.** The same rule applies on every entry point. The
observation read also returns the trigger record's marker from
`core_ingestion.entity_seen_value_records_v1` (ingestion migration 000008).
The marker holds the record's current pair in the set and `sighted_at`, the
ingestion time of the write that established that pair. The record is
identified by the request's `object_id`.

1. If the marker names this pair, `Te` is its `sighted_at`. When the version's
   ingestion time is known, the marker must also be no later than it.
   Source: `record_marker`.
2. Otherwise, if the evaluated version's ingestion time is known, `Te` is that
   time. This is the stored row's `updated_at` (`stored_record`), or a
   `record-ingested` event's `ingested_at`, truncated to the microsecond
   (`ingestion_event`). It is the fallback for records last sighted before
   ingestion migration 000008.
3. Otherwise, the record has not established the pair: it was not ingested yet,
   it was ingested with another value, or its marker was pruned. The payload is
   then a use at the decision time (`decision_time`). For an accepted async
   execution this is the acceptance time, so job retries give the same answer.
   For a synchronous decision it is the decision's `Now`. Every sighting
   visible to the read was committed earlier. If clock skew stamps one at or
   after `Now`, `Te` moves one microsecond past it.

The public decision endpoints with inline `fields` therefore give a definite
answer. Integrators send nothing extra. They must use the same `object_id`
for the decision and for the ingest, which they already do. Each sequencing
case gives the right answer:

| Sequence | What the read sees | Answer |
| --- | --- | --- |
| Decision before the record is ingested, or never ingested | no marker | any earlier sighting of the pair counts |
| Record ingested first, then the decision (any delay) | the record's marker | only sightings before the record's own count. Later uses by other records do not count. |
| Ingest and decision concurrent | one snapshot shows either neither the sighting nor the marker, or both (they commit together) | either of the two rows above |
| Retry or replay of the decision | the marker, once ingested | same `Te`, so the same answer, unless the stored data changed: a sighting by another record between a pre-ingest decision and the record's ingest, the record changing its value, or pruning |
| Writes that do not change the pair (status updates, unrelated patches) | marker unchanged | `Te` stays at the write that established the pair. Stored evaluations no longer count the record's own sighting after such a patch. |

The `record-ingested` `ingested_at` field is optional and unchanged.
Integrators who call it may keep sending it, but it is no longer needed to get
an answer.

Remaining nulls on the inline path come only from the data: overflow,
coverage, retention, the throttle, or a set that is not active.
`trigger_ingestion_time_unknown` is reachable only from a runtime without a
clock, never from the services.

Limitations:
- Records whose current pair was established before ingestion migration
  000008 have no marker. They fall back to the version's ingestion time on
  stored and event paths. On the inline path they are a use at decision time,
  so their own earlier sighting counts as earlier, which is the pre-000008
  behaviour of stored evaluation. This affects only records ingested before
  the migration and decided again later.
- A record whose pair was established before the set's `coverage_start_at`
  has no marker. An inline payload with that pair is evaluated at decision
  time rather than at its true, unrecorded use.

**Approximate markers.** Ingestion backfilled markers for records ingested
before migration 000008 with `sighted_at_approximate = true` and an optional
`sighted_not_before` (ingestion migrations 000011 and 000012). `sighted_at` is then only
an upper bound of the record's use. `is_novel` follows ingestion's
`SeenBeforeApproximateTrigger`: the answer is `false` (seen) only when a
sighting lies before `sighted_not_before` and inside the window of every
possible trigger time; otherwise null with `null_reason`
`approximate_marker_undetermined`, or `approximate_marker_unbounded` when
there is no lower bound. Never-seen is never provable from an approximate
marker. `trigger_time_source` is `record_marker_approximate`. This is the same
single indexed observation read (the marker columns are on the marker view).

**Exclusion evidence.** A "seen" answer also records
`seen_only_by_excluded_records`: `false` when another record that is not
excluded from training sighted the pair inside the window, otherwise
`"unknown"` (never `true`: markers keep only each record's current pair and
are pruned separately from value rows, so "only excluded records" cannot be
proven). It comes from a bounded probe of at most 64 markers
(`entity_seen_value_records_pair_idx`, newest first, `training_excluded`
via `training_excluded_records_pkey`) that runs only after a "seen" answer and
never changes the answer. `exclusion_probe` holds `{examined, excluded,
limit, window_start, window_end}`, or `failed` (logged; the decision
continues), `unavailable` or `empty_window`. Measured over 1,000,000
sightings plus a hot pair of 20,000 sightings whose newest 5,000 are
excluded: hot pair p50 0.37 ms, p99 1.91 ms; ordinary pair p50 0.20 ms, p99
0.36 ms (limit 5 ms p99). Plans are pinned in
`documentation/statistical-query-plans.txt`.

`details` record `trigger_time`, `trigger_time_source` and `evaluated_at`, the
set's `marker_backfill_state` (from `seen_value_definitions_v1`), and for an
approximate marker `record_marker_approximate` and
`record_marker_sighted_not_before`.
When the record has a marker they also record `record_marker_sighted_at` and
`record_marker_matches`. When an ingestion time was supplied they add
`trigger_ingested_at` and `trigger_ingested_at_source`. A client-supplied
`updated_at` in an inline payload is never trusted.

**Cost and reads.** All six functions are cost tier 1, a local database
read. `ClassifyNodeCostTier` takes the maximum over a node's children, so
`ratio_to_baseline` with an `Aggregator` child is tier 3.

Each decision has its own `StatisticsCache`. All profile functions in one
decision share one definition lookup and one row read per (profile, scope,
entity, partition), and evidence adds no reads. Definition metadata is cached
for each process for 10 seconds, including misses, with at most 4096 entries,
so a newly created profile or set can take up to 10 seconds to be seen by a
process that looked it up just before.
Every row read also filters on the cached `definition_id`, so a definition
that is recreated or disabled within the TTL reads nothing or reads its new
status. It never reads stale numbers.

**Validation and publication.** These reject:

- a profile or set that is not defined for the tenant (looked up in the definition views, so a usable definition with no data rows yet is accepted)
- a profile whose status is not `ready`, or a set that is not `active`. A profile that ingestion is still building (`capturing`, `backfilling`) is rejected with "not ready yet" and can be referenced once it is `ready`: it would answer null on every decision until then. A `disabled` profile is rejected and must be re-created in ingestion. This matches decision time, which uses only `ready` profiles and `active` sets.
- a profile whose entity or partition field is not an active field of a supported type on the trigger table
- a set whose `value_field` is not in the model, or whose type is incompatible with the `value` expression (string and ip are interchangeable)
- value statistics, `z_score` or `percentile_rank` on a profile with no value field

`adaptation-contract` has no database, so candidates are checked again at
commit and at publish.

**Query plans.** Captured plans are in
[`documentation/statistical-query-plans.txt`](documentation/statistical-query-plans.txt).
They come from `TestIntegrationStatisticalQueryPlans`, run over 40,000 profile
rows and 1,000,000 sightings across 20 tenants, plus 10,020 profile and
10,020 set definitions across 2,020 tenants.

- The profile row read and the sighting read are primary-key lookups (about 0.04 ms).
- The definition lookups read only the definition views. A profile lookup is one probe of the unique index `profile_definitions (tenant_id, name, scope)` plus one `rollup_definitions` primary-key probe (6 shared buffers). A set lookup is one probe of `seen_value_definitions (tenant_id, name)` (3 buffers). A miss (unknown name or tenant) is the same single probe (1–2 buffers). They replace the earlier loose index scans over the row tables.

The test fails if any row or definition table is scanned sequentially.

**Migration ordering.** The row views come from ingestion metadata migration
`000005_statistical_foundations`; the definition views and the extra anchor
columns come from `000007_statistical_definition_views`. Ingestion's
migrations through 000007 must be applied before this decision-engine version
runs: without 000007 every definition lookup and profile row read fails with a
database error (evaluation fails; validation and publication return the
error). No decision-engine migration depends on these objects. The
`direct_db` rollup definition cache now filters on
`purpose = 'aggregate' AND partition_field = ''`, columns that are also from
000005. It falls back to raw reads if that query fails. Profile-purpose and
partitioned rollup definitions are never used for `Aggregator` pushdown.

**View additions requested from ingestion.** Both definition views and the
extra anchors requested earlier were delivered by ingestion migration 000007
and are used as described above. The merged window histogram
(`value_histogram_bins int[]`, `value_histogram_counts bigint[]`, scheme v1)
would make `percentile_rank` exact rather than interpolated; it has not been
requested further.

## Anomaly model plumbing

Phase 4 of `STATISTICAL_INTELLIGENCE_PLAN.md` (§3.7). The decision engine owns
the feature definitions, the feature log, the model registry and in-process
scoring. Training (Phase 5) happens outside the engine and reaches it only
through the read views and the submission API below. Rules never name a model:
they call `anomaly_score(alias)`, and the alias points at a model version that
a person approved.

Migration `000039_anomaly_model_registry` owns every object below (schema
`core`, all tenant-keyed, tenant-consistent composite foreign keys, guard
triggers for immutability, a `down` that refuses to run while registry rows
exist).

### Concepts

| Object | Table | Notes |
| :--- | :--- | :--- |
| Feature set | `anomaly_feature_sets` | Name, unique per tenant, bound to one trigger object type. |
| Feature set version | `anomaly_feature_set_versions` | Ordered features, expanded `input_names`, `content_hash` (sha256 over canonical `(object_type, features)`). Immutable except `status`: `collecting` (evaluate and log), `serving` (also lets models bound to it score) and `disabled`. At most 4 collecting/serving versions per object type, 1,000 versions per set. |
| Binding | `anomaly_feature_set_bindings` | Data-model revisions a version was validated against (append-only). The engine evaluates, logs and scores a version only under a bound revision. |
| Model | `anomaly_models` | Artifact bytes, checksum, format, feature-set version, training metadata, parity result. Status `trained`, `shadow`, `active`, `retired`, `rejected`; immutable except status. |
| Alias | `anomaly_aliases` | Name used by rules, object type, `active_model_id`, `revision`. |
| Alias history | `anomaly_alias_events` | Append-only: every pointer move with actor, reason and the approval that authorised it. |
| Approval | `anomaly_promotion_approvals` | Who approved which model for which alias (trusted token subject). One open request per alias (Phase 5 raises them). |
| Training request | `anomaly_training_requests` | Tables and state machine only (`pending → claimed → completed / skipped / failed`, `pending → cancelled`, expired claim `→ pending`); Phase 5 inserts and claims. |
| Signal | `anomaly_signals` | Operator-visible engine signals, one open row per (kind, subject, revision). |
| Feature log | `anomaly_feature_log` | One row per logged vector, daily partitions. |
| Registry generation | `anomaly_registry_state` | One counter per tenant, bumped by every registry mutation. |

### Authoring features

`POST /v1/tenants/{tenantId}/anomaly/feature-set-versions` (capability
`anomaly-models:write`). A feature is a rule-language expression over the
trigger object with a `kind`:

- `numeric`: the expression must be a number;
- `boolean`: encoded 1/0;
- `categorical`: a string, encoded as its index in `categories` (any other
  value encodes as `len(categories)`).

`null_policy.impute` replaces a missing value when scoring; with
`missing_indicator: true` the version gets an extra 0/1 input
`<name>__missing`. The logged vector keeps the raw encoded values with NULL for
missing, so a trainer can apply the same policy.

Allowed functions are the ones whose meaning does not depend on when in a
request they are evaluated and whose cost is bounded on every decision of the
object type: pure functions, cached local reads (custom lists, tags, IP flags
and geo, carried risk signals), the statistical baselines (`profile_stat`,
`z_score`, `percentile_rank`, `ratio_to_baseline`, `is_novel`,
`time_of_day_rarity`), and at most 8 `Aggregator` nodes per set (sharing the
decision's aggregate cache with rules). Denied: `anomaly_score` (a feature may
not depend on a model), `past_decision_count` (depends on how many scenarios
of the same request already wrote), the tier-2 lookups (`related_*`,
`database_access`), fuzzy matching, string building, `ScoreComputation` and
`Switch`. `asteval.featureAllowedFunctions` is the authoritative list.

An identical definition returns the existing version (`200`,
`created=false`). `status` sets the initial status: `collecting` (default),
`serving` or `disabled`. A `disabled` version is validated, stored and bound
like any other but neither evaluated nor logged, and does not count against
the active-version budget; `status_reason` (at most 2000 bytes) is accepted
only with it. A person starts it with `POST .../status` (`collecting`). AI
Assist tenant setup creates its suggested feature sets this way. Status changes: `POST .../status`. After a data-model change,
`POST .../bindings` re-validates the version against the current revision and
records a `revalidated` binding.

**Validation errors.** A feature set that fails validation (authoring, or
`POST .../bindings`) answers 400 with `error.code` `invalid_request` and the
same `error.message` as before, for example `feature set is invalid: feature
"x": ...; feature "y": ...`. `error.details` now lists each finding as
`{feature, code, message}`. `feature` is absent for findings about the whole
set. `code` is stable: `invalid_name`, `duplicate_name`,
`input_name_collision`, `invalid_kind`, `categories_not_allowed`,
`invalid_categories`, `invalid_impute`, `constant_expression`,
`expression_too_large`, `feature_count`, `object_type_inactive`,
`invalid_expression`, `kind_mismatch`, `too_many_aggregators` or
`invalid_reference`. Shape checks stop at the first invalid feature. Checks
against the data model report every finding. Statistical and alias references
are checked across the whole set in one pass, so they carry no `feature`.

**Feature set metadata.** `description` on `POST .../feature-set-versions` is
stored on the new version (`feature_set_version.description`): it is version
metadata recorded at authoring, immutable like the rest of the version, and
not part of `content_hash` (the hash covers `object_type` and the canonical
features only). When the call creates the set, the description is also the
set's description. A replay of an existing version's content with a different
non-empty description is `409 conflict` rather than being accepted and
ignored; an omitted or identical description returns the existing version.
Migration 000047 gave every existing version 1 its set's description (the
set and version 1 were always authored together). Its down migration refuses
(like 000039 and 000040) while any feature-set update event exists, or any
version carries a description other than version 1's copy of its set's
description, because rolling back would drop the audit trail and authored
descriptions; an operator must export and remove them deliberately first.

The set's own name and description change with
`PATCH /v1/tenants/{tenantId}/anomaly/feature-sets/{featureSetId}`
(`anomaly-models:write`): body `{expected_revision, name?, description?,
reason?}`; `expected_revision` must equal the set's `revision` (stale is
`409`), an empty `description` clears it, a taken name is `409`. Each change
increments `revision`, records `updated_at`/`updated_by` and appends one row to
the append-only `core.anomaly_feature_set_events`, read newest first with
`GET .../feature-sets/{featureSetId}/events` (`anomaly-models:read`, keyset
paginated; plan in `documentation/anomaly-query-plans.txt`). The update
follows the registry lock order (registry state row, then the feature set
row) and its generation bump makes engine snapshots, which carry the set
name, refresh. After a rename, versions show the
new `feature_set_name` and authoring addresses the set by its new name.

### On the decision path

No registry table is read while deciding. Each process keeps an in-memory
snapshot per tenant (`service.AnomalyRuntime`):

- loaded on first use (one read-only repeatable-read transaction, bounded by
  200 aliases and 4 active versions, 2 s timeout; a failed load is retried after
  5 s, and in between `anomaly_score` answers null with `registry_unavailable`);
- refreshed when `anomaly_registry_state.generation` changes: one poll statement
  for all loaded tenants every `ANOMALY_REGISTRY_POLL_INTERVAL` (5 s), and at
  once after a registry mutation in the same process. Bounded staleness is
  therefore the poll interval for other replicas;
- compiled models are reused across reloads (models are immutable), so a reload
  does not re-read artifact bytes.

Per decision request, for every collecting/serving version of the object type:

1. The features are evaluated once per request (shared by all scenarios), with
   v2 semantics and the decision's caches, after the rules (or earlier, when a
   rule calls `anomaly_score`).
2. The vector is written once per request and version, in the decision
   transaction, as one multi-row `INSERT` on the first decision persisted (the
   "carrier"). Other decisions of the request record the carrier's id in their
   lineage. The insert runs inside a savepoint pipelined with it (`SAVEPOINT`,
   `INSERT`, `RELEASE` in one round trip), so a feature-log failure never
   fails the decision: the insert is rolled back to the savepoint (one more
   round trip, failure path only), the decision and its rule executions
   commit, the version's `anomaly_lineage` entry records
   `not_logged_reason: feature_log_write_failed` (no `log_decision_id`), shadow scores for that
   vector are dropped (they would reference a vector that does not exist),
   the signal `feature_log_write_failed` (subject the feature set version,
   throttled like every runtime signal) is raised, and the counters
   `feature_log_rows_failed` and `feature_log_rows_skipped` move. A failure of
   the decision insert itself still rolls back everything, vector included.
3. `anomaly_score(alias)` scores in memory: allocation-free tree traversal,
   calibration to 0–100, per-input contributions (top 5) and an explanation
   (see "Explanations" below) for evidence.

Evidence details of `anomaly_score`: `alias`, `alias_revision`, `model_id`,
`model_checksum`, `feature_set_version_id`, `feature_set_version`,
`feature_set_hash`, `score`, `raw_score`, `mean_path_length`,
`missing_inputs`, `top_features` (`input`, `value`, `share`), `explanation`,
or `null_reason`. `top_features` is the path-shortening attribution (below)
as shares of its positive total; decisions made before explanations existed
used an earlier inverse-depth heuristic. Each decision stores
`anomaly_lineage` (feature set versions with hash, status, revision,
`log_decision_id` or `not_logged_reason`; aliases with revision, model id and
checksum, score or null reason, and `explanation` for a scored alias). It is
returned by `GET /decisions/{id}`.

**Cost tier.** `anomaly_score` is tier 3: the scorer is in memory, but the
vector it needs may contain `Aggregator` features, so it is ordered with the
aggregators in v2 evaluation.

**Null reasons** (never a made-up score): `alias_not_found`,
`alias_object_type_mismatch`, `no_active_model`, `model_unavailable`,
`artifact_parity_failed`, `feature_set_not_serving`, `feature_set_disabled`,
`data_model_revision_changed`, `feature_evaluation_failed`,
`too_many_missing_features`, `missing_feature_not_tolerated`,
`registry_unavailable`. Validation and publication reject a rule whose alias
does not exist or scores another object type.

### Fail-safe on a data-model change

When the tenant's data-model revision is not bound to a version, the engine
does not evaluate or log it, `anomaly_score` answers null with
`data_model_revision_changed`, and the signal `feature_set_revision_changed` is
raised. The signal writer then re-validates the version against the new model,
outside the decision path:

- some feature no longer validates: the version is disabled (actor
  `system:anomaly-failsafe`, signal `feature_set_disabled_by_failsafe`);
  re-enabling requires a binding to the current revision, which validation
  refuses until the definition is fixed in a new version;
- every feature still validates: the version stays as it is and waits for an
  operator to bind it (`POST .../bindings`). This is deliberate. A valid
  expression can still change meaning, for example a field whose unit changed,
  so the engine does not rebind on its own.

Model refusals at load (checksum mismatch, limits, parity, inputs that do not
match the version) keep the alias answering null (`model_unavailable` or
`artifact_parity_failed`) and raise `artifact_load_failed` or
`artifact_parity_failed`. Signals are queued without blocking (1,024 entries,
the same key at most once a minute per process, drops counted in
`AnomalyRuntime.Metrics`) and written in batches.

### Feature log storage

`core.anomaly_feature_log(tenant_id, feature_set_version_id, evaluated_at,
decision_id, object_type, object_id, model_revision, feature_values float8[])`,
primary key `(tenant_id, feature_set_version_id, evaluated_at, decision_id)`,
`PARTITION BY RANGE (evaluated_at)`, daily partitions
`anomaly_feature_log_pYYYYMMDD` (UTC).

- **Why `float8[]`, one row per vector:** one multi-row INSERT per decision, a
  compact typed value (8 bytes per feature plus a null bitmap) that decodes
  directly into numpy, and no JSON parsing. Measured at about 0.4 KB per row
  including the primary key.
- **No foreign keys.** An FK to the version would take `FOR KEY SHARE` on one
  hot row for every decision. Versions are never deleted.
- **No default partition.** A row outside every partition fails rather than
  landing in a default partition that would block later `ATTACH`. The engine
  caches the partition horizon (refreshed every minute); past it, it skips
  logging (`not_logged_reason: feature_log_partition_missing`) and raises
  `feature_log_partition_missing`.
- **Maintenance:** River periodic job `anomaly_feature_log_partitions` in the
  worker (queue `ANOMALY_PARTITION_QUEUE_NAME`, one worker, every
  `ANOMALY_PARTITION_INTERVAL`, run on start, unique per period). It creates
  partitions `ANOMALY_FEATURE_LOG_PREMAKE_DAYS` (14) ahead with
  `CREATE TABLE ... (LIKE ...)` + `CHECK` + `ATTACH PARTITION`, which takes
  only `SHARE UPDATE EXCLUSIVE` on the parent (`lock_timeout` 2 s). It drops
  partitions older than `ANOMALY_FEATURE_LOG_RETENTION_DAYS` (90) with
  `DETACH ... CONCURRENTLY`, finishing an interrupted detach with `FINALIZE`,
  then `DROP`. Retention never deletes rows one by one. The migration creates
  yesterday through +30 days.

### Artifact format `tree_ensemble.v1`

JSON Schema: `internal/domain/anomaly/schema/tree_ensemble_v1.schema.json`
(validated rule by rule in `internal/domain/anomaly/artifact.go`). Committed
synthetic fixture: `internal/domain/anomaly/testdata/isolation_forest_fixture.json`
(regenerate with `ANOMALY_WRITE_FIXTURE=1 go test -run TestWriteFixture
./internal/domain/anomaly/`). A Go test helper (`anomalytest.Build`) grows an
isolation forest and exports a valid artifact. An independent reference
scorer (`anomalytest.ReferenceRaw` / `ReferenceCalibrate`) checks the engine.

- Trees are parallel arrays (`feature`, `threshold`, `left`, `right`,
  `leaf_value`, `samples`). `x[feature] <= threshold` goes left (scikit-learn convention).
- `raw = 2^(-E[h]/c(ψ))`, where `h` is the leaf depth plus `leaf_value` (the
  scikit-learn `score_samples` convention).
- Calibration `[raw, score]` points with linear interpolation give a 0–100
  score.
- `missing.max_missing_inputs` and the inputs allowed to be missing.
- Parity vectors carry expected raw and score values, with tolerances no looser
  than 1e-6 (raw) and 0.01 (score).
- Load-time limits: 16 MiB, 1,000 trees, depth 32, 8,191 nodes per tree,
  1,000,000 nodes in total, 128 inputs, 1,000 parity vectors.
- Optional, additive `explanation` section (`method`
  `marginal_distribution.v1`): per input, in input order, `rows` (training
  rows where it was present), `missing_share`, `quantiles` (`[p, value]`
  from p=0 to p=1, at most 101 points) and, for inputs with at most 64
  distinct training values, exact `frequencies` (`[value, share]`, shares
  summing to 1). `format_version` stays 1: artifacts without the section
  load and score as before, and their decisions explain
  `unavailable` (see "Explanations"). An engine older than this change
  refuses artifacts with the section (unknown field), so deploy the engine
  before a trainer that writes it.

### Trainer contract

**Reads (SQL, schema `core`, additive changes only):**

- `anomaly_feature_set_versions_v1`: definitions, `input_names`,
  `content_hash`, status.
- `anomaly_feature_log_v1`: logged vectors plus `excluded_record`,
  `excluded_period` and `excluded`, evaluated at read time against active
  `core.training_exclusions`.
  - Record exclusions match `(object_type, object_id)`.
  - Account-period exclusions match the decision's stored request fields:
    `entity_field` equals `entity_value` (also with the `/32` or `/128` suffix
    that inet text carries), and `time_field` lies in the period. An absent or
    unparsable time counts as inside the period (fail closed).
  - Train on `NOT excluded`.

Read in bounded keyset batches. This is the statement whose plan is pinned:

```sql
SELECT decision_id, evaluated_at, object_id, model_revision, feature_values, excluded
FROM core.anomaly_feature_log_v1
WHERE tenant_id = $1 AND feature_set_version_id = $2
  AND evaluated_at >= $3 AND evaluated_at < $4
  AND (evaluated_at, decision_id) > ($5, $6::uuid)
ORDER BY tenant_id, feature_set_version_id, evaluated_at, decision_id
LIMIT 5000
```

**Writes (API only):** `PUT
/internal/anomaly/tenants/{tenantId}/models/{submissionId}`. The trainer is the
service principal `anomaly-trainer` with capability `anomaly-models:submit`,
audience `urn:fraud:decision-engine-service`.

- The body is the exact artifact bytes (`application/json`, at most 16 MiB).
- Headers: `Anomaly-Artifact-Checksum: sha256:<hex>` and
  `Anomaly-Feature-Set-Version-Id`, plus `Anomaly-Training-Request-Id` and
  `Anomaly-Lease-Token` (the claimed request and its lease token; see the
  trainer protocol below). Both are required: every model answers a claimed
  training request under a valid lease, and a submission without them is
  `400 invalid_request` (there is no unsolicited or import path).
- A checksum mismatch returns `422`.
- The engine validates, compiles and runs parity. A parity failure is stored
  as `rejected` with `parity_result` and `accepted: false`, and raises a
  signal.
- `submissionId` is the idempotency key: a replay (same bytes, version and
  training request) returns `200` with `created: false`; any other reuse
  returns `409 submission_conflict` with the stored submission in
  `error.submission`.
- `GET` on the same path returns the submission's status to the trainer
  (`accepted`, `status`, `checksum`, `training_request_id`).
- A submitted model is `trained`. Only a human activation makes it `active`.

### Promotion (human)

`POST .../aliases/{name}/activate | rollback | deactivate` (capability
`anomaly-models:approve`, current authority re-checked in the transaction).

- **One transaction:** it bumps the registry generation, then locks the alias,
  then the models (by id), then the version, then the approval (a fixed lock
  order). It approves the open request for the model, or supersedes another
  open request and records a manual approval by the token subject. It retires
  the previous model, activates the target, increments the alias revision and
  appends a history event.
- **`expected_revision`** makes the change conditional on the revision the
  reviewer saw.
- **Rollback** returns to the model the last change replaced.
- **Eligibility:** the target must be `trained` or `shadow`, on a `serving`
  version of the alias's object type.
- **Model status:** `POST .../models/{id}/status` rejects or retires a model
  that is not active.

### Capabilities

| Capability | Principal | Notes |
| :--- | :--- | :--- |
| `anomaly-models:read` | human | Granted to `tenant_admin`. |
| `anomaly-models:write` | human | Current authority required. Granted to `tenant_admin`. |
| `anomaly-models:approve` | human | Current authority required. Granted to `tenant_admin`. |
| `anomaly-models:submit` | service | Granted to `anomaly-trainer`. |

All four are registered in `backend/platform-auth/capabilities.json`, with
`anomaly-trainer` in `services.json`. `docs/authentication/capability-contract.json`
and the auth-service seed were regenerated as in commit 59dfe1f. Phase 5 adds
no capability: the trainer's claim, heartbeat and complete routes use
`anomaly-models:submit`, and approve/reject use `anomaly-models:approve`.
**Still needed for deployment:** a signing key in the platform key ring and
compose/env wiring for `anomaly-trainer`.

### Configuration and resource budget

| Variable | Default | Range |
| :--- | :--- | :--- |
| `ANOMALY_REGISTRY_POLL_INTERVAL` | `5s` | `1s`–`5m` |
| `ANOMALY_FEATURE_LOG_RETENTION_DAYS` | `90` | `2`–`3650` |
| `ANOMALY_FEATURE_LOG_PREMAKE_DAYS` | `14` | `2`–`90` |
| `ANOMALY_PARTITION_INTERVAL` | `1h` | `1m`–`24h`; worker only |
| `ANOMALY_PARTITION_QUEUE_NAME` | `anomaly_feature_log_partitions` | worker only |

No new pools. Per API or worker process, the runtime uses its existing pool for:

- the snapshot loads (single-flight per tenant);
- one poll statement per interval;
- one horizon read per minute;
- batched signal writes.

The decision path adds one round trip in the existing decision transaction
(the feature-log `INSERT` inside its pipelined savepoint).

### Measurements

On this laptop, against a PostgreSQL 16 container shared with another
benchmark run, so the numbers are indicative. Reproduce:

```sh
ANOMALY_MEASURE=1000 DECISION_ENGINE_TEST_DATABASE_URL=... go test -count=1 -v -run TestMeasureAnomalyDecisionCost ./internal/service/
```

The run used 1,000 decisions per arm, interleaved.

| Arm | p50 | p99 |
| :--- | :--- | :--- |
| Baseline (same rule, no feature set) | 1.07 ms | 2.69 ms |
| Collecting: 3 features evaluated and 1 row logged | 1.23 ms | 2.99 ms |
| Serving: also `anomaly_score` over 200 trees | 1.29 ms | 3.22 ms |
| Feature-log `INSERT` alone, in a transaction | 0.13 ms | 0.44 ms |

The p99 added by serving is about 0.5 ms, against the plan's budget of 5 ms.

Feature-log savepoint (hardening; `ANOMALY_MEASURE=2000`, two runs, the three
writers interleaved in one loop inside a transaction against the same log,
the container shared with other benchmarks):

| Writer | p50 (run 1 / run 2) | p99 (run 1 / run 2) |
| :--- | :--- | :--- |
| Bare `INSERT` (before) | 127 / 149 µs | 355 / 291 µs |
| `SAVEPOINT` + `INSERT` + `RELEASE` pipelined (the decision path) | 131 / 152 µs | 364 / 292 µs |
| Naive savepoint (three round trips; rejected) | 370 / 436 µs | 1,069 / 755 µs |

The pipelined savepoint adds 3–4 µs at p50 and under 10 µs at p99 to the
write; a naive savepoint would add about 0.25 ms. A post-commit queue was
rejected: it would make the vector asynchronous to its decision (a crash
would lose committed decisions' vectors, and training could see a decision
without its vector or the reverse), while the savepoint keeps the vector
atomic with its decision and costs no extra round trip on success. Whole
decisions, same harness: collecting minus baseline at p50 was 0.23 ms
before the change and 0.18 / 0.21 ms after; serving p99 4.1 / 6.5 ms after
against 12.1 ms before (the machine's load varied between runs, so compare
deltas within a run, not absolute values across runs). All 6,150 shadow rows
were written in each run (0 dropped).

Scorer (`go test -bench . ./internal/domain/anomaly/`, Apple M4, 0 allocations
without contributions, 1 allocation with them):

| Model | Without contributions | With contributions |
| :--- | :--- | :--- |
| 100 trees, depth 8, 20 inputs | 3.9 µs | 5.0 µs |
| 300 trees, depth 8, 50 inputs | 13.4 µs | 16.7 µs |
| 300 trees, depth 12, 50 inputs | 29.5 µs | 42.9 µs |

Loading a 300-tree artifact (parse, validate, compile and parity) takes 15 ms,
once per process per model.

Query plans for every new statement are in
`documentation/anomaly-query-plans.txt`: the snapshot load, the poll, the
horizon, the decision-path insert, the trainer batch and the registry lists.
Every one is an index range on the tenant key. One exception is a planned
choice: the generations poll scans the small one-row-per-tenant table when a
process polls a large share of it. The trainer batch costs about 0.25 s per
5,000 rows with 100 active account-period exclusions on the object type. That
cost grows linearly with such exclusions, because each row is matched against
each of them in memory after one decision primary-key probe.

### Explanations

Every scored `anomaly_score` records why the decision is unusual: up to five
features, each with a plain statement such as `amount was 250,000, above
every training value (highest 3,210), 4,525× the training median.`,
`network was “network_c”, seen in 0.9% of training decisions.` or
`hour_rarity (time-of-day rarity for profile “wa_merchant_amount”) was 0.993
(hours of the week this quiet hold 0.7% of the profile's activity), above
every training value (highest 0.6).` (from `TestExplanationStatements`). The object (OpenAPI
`AnomalyExplanation`) is stored twice per decision: in the `explanation` key
of the anomaly_score node's evaluation details (rule executions) and in
`anomaly_lineage.models[].explanation` (`GET /decisions/{id}`, which the case
view reads). Case manager stores no anomaly data; it needs no change.

`status` is `available` (with `features`), `nothing_stood_out` (no feature
both shortened the isolation paths and took a rare value), or `unavailable`
with `reason` `model_version_without_explanation_data` for models trained
before artifacts carried the distribution section. They keep scoring;
retraining gives them reasons. Each feature carries `weight` (the bar in the
UI), `share`, `contribution`, `value`, `code` (`above_training_range`,
`below_training_range`, `high_in_training`, `low_in_training`, `rare_value`,
`unseen_value`, `value_missing`, `typical_value`), `facts` (training rank,
share, median, min, max, ratio to the median, missing share, imputed value),
`expression` (function and the field, profile, statistic, seen-value set,
aggregation and table it names) and the backend-rendered `statement`.
Statements say what contributed most and how the value compares with the
training data; they never claim a cause.

**Ranking.** The forest's attribution is path shortening: a point at a node
holding n training samples expects c(n) more steps; a split that sends it to
a child holding n' samples credits the tested input with
c(n) − 1 − c(n') (negative when the point stays with the majority). Along a
path the credits telescope to c(ψ) − h(x), so per input, averaged over trees,
they decompose c(ψ) − E[h(x)] exactly, the quantity the raw score is monotone
in. Subtree counts are derived from the leaf counts when the model is
compiled (8 bytes per node), so the credit is one addition per visited node.
Features (value plus missing indicator) are ranked by their positive
attribution times the surprise of the value, −ln of its training tail
probability: two-sided 2·min(F, 1−F) from the quantiles, or for inputs with
frequencies the share of training rows whose value was no more frequent (a
missing value uses the training missing share), floored at 1e-6. A feature
the forest did not credit never appears, however rare its value.

**Phrasing** comes from the feature definition: the kind (boolean
true/false, categorical labels, numbers with thousands separators), the
expression's top-level function (`z_score` in standard deviations against the
named profile, `ratio_to_baseline` as × the named statistic,
`percentile_rank`, `time_of_day_rarity` as the share of the profile's activity
in hours this quiet, `Aggregator` as `COUNT of field over table`, plain fields)
and the training summary (range, rank, median, rare and unseen values). The
data model has no structured units, so none are added beyond what the
function implies, and profiles are named, not their entity fields (the
profile definition is not in the registry snapshot).

**Evidence (planted anomalies).** `TestExplanationAttributionAccuracy`
(`internal/domain/anomaly`, fixed seeds, `go test -v -run
TestExplanationAttributionAccuracy`) grows a 100-tree forest (ψ = 256) on
4,096 normal rows, then moves exactly one input of 600 fresh rows to an
anomalous value. Strict top-1 rate (ties count as misses):

| Method | Independent Gaussian (8 inputs, ±4–6 sd) | Mixed kinds (lognormal amount, counts, hour of day, booleans, categorical) | Correlated pair broken (top-1 / either of the pair) |
| :--- | :--- | :--- | :--- |
| Engine explanation (path shortening × surprise) | 0.998 | 0.980 | 0.240 / 0.805 |
| Path shortening alone (`top_features`) | 0.960 | 0.935 | 0.235 / 0.805 |
| Previous `top_features` heuristic (1/(h·d) per split) | 0.920 | 0.982 | 0.107 / 0.615 |
| DIFFI-style local (1/h averaged per occurrence) | 0.947 | 0.978 | 0.442 / 0.847 |
| Marginal rarity alone (no forest) | 0.998 | 0.992 | 0.270 / 0.810 |

Marginal rarity alone ranks these marginal plants well by construction but
would explain inputs the model ignores; the combination keeps the forest's
attribution as a gate and uses rarity to break near-ties. When an anomaly is
a broken relation between inputs that are each ordinary (the correlated
pair), every method names one of the two inputs about 80% of the time and
the strict planted input only a quarter to a half of the time; the
statements then say `typical_value` ("within the usual training range ...;
it contributed in combination with the other inputs"). The test asserts the
engine's rates with a margin (0.97, 0.95, 0.75).

**Cost.** `BenchmarkExplain` (`go test -run '^$' -bench BenchmarkExplain
-benchtime 2000x ./internal/domain/anomaly/`, Apple M4 shared with other
benchmarks, three runs): scoring alone 9.5–12.3 µs (100 trees, 9 inputs),
14–16 µs (200 trees, 20 inputs), 20–22 µs (300 trees, 50 inputs); scoring
with attribution, `top_features` and the explanation 19–22, 28–30 and
31–35 µs, with 47–91 allocations (3.3–6.4 KB). The added cost is about
10–14 µs per scored decision, against the 0.5 ms p99 that serving already
adds and the 5 ms budget, so every scored decision is explained (no score
threshold and no lazy path). Rendering includes one `json.Marshal` that
enforces the size bound.

**Size.** At most 4,096 bytes per explanation (`MaxExplanationBytes`): five
features, statements at most 320 bytes, labels (categories, profile, set,
field, table names) at most 64 bytes; when JSON escaping of user-authored
labels would exceed the bound the lowest-weighted features are dropped
(`TestExplanationSizeBound`, worst case with 63-byte names and
escape-heavy labels). Typical explanations are 1–2 KB; a decision stores two
copies per scored alias (evaluation details and lineage).

### Training, shadow and approval (Phase 5)

Migration `000040_anomaly_training_shadow_approval` adds the tables below;
every one is tenant-keyed with tenant-consistent foreign keys, owned by this
service. OpenAPI documents every route (`TestAnomalyRoutesDocumented` fails
when a registered route is missing).

| Table / view | Purpose |
| :--- | :--- |
| `core.anomaly_training_settings` | Overrides per tenant (`feature_set_id` NULL) and per feature set. |
| `core.anomaly_training_requests` (extended) | Lease (`claim_token`, `claim_expires_at`, `heartbeat_at`), frozen `parameters`, `first_model`, `approximate`, `max_attempts`, `outcome_code`, `rows_used`, `rows_excluded`, `alias_id`. At most one `pending`/`claimed` request per (tenant, version), enforced by a unique partial index. |
| `core.anomaly_candidate_evaluations` | One row per model that entered shadow: status, gate record (`comparison`), bounded `disagreements`. |
| `core.anomaly_shadow_scores` | One row per (candidate, decision), daily partitions, retention `ANOMALY_SHADOW_SCORE_RETENTION_DAYS`. |
| `core.anomaly_feature_backfills` | Approximate backfill runs (resumable keyset cursor). |
| `core.anomaly_feature_log.backfilled` | `true` for vectors replayed by a backfill. |
| `core.anomaly_training_queue_v1` | Trainer discovery view (below). |
| `anomaly_models_training_request_accepted_key` | Migration `000041_anomaly_training_submission_fence`: unique partial index, at most one accepted (parity-passed) model per training request; serves the submit/complete fence lookup. Applied after `000040`; its down migration drops only the index. |

#### Lifecycle

1. **Training source.** `POST .../aliases/{name}/training-source` names the
   feature set an alias trains from (one alias per feature set, same object
   type).
2. **Schedule** (River periodic job `anomaly_training_schedule`, every
   `ANOMALY_TRAINING_SCHEDULE_INTERVAL`). It first returns expired leases to
   `pending` (or fails them with `lease_expired` after `max_attempts`, raising
   `training_request_failed`). Then, per alias with a source (keyset pages of
   200), for the source's newest active version, it inserts a request unless:
   the effective settings are invalid (`training_settings_invalid`), a
   candidate is still shadowing, there is no active version, the version is
   for another object type, a request is pending/claimed, the latest request
   is younger than `schedule.interval_hours`, or fewer than
   `training.min_rows` vectors were logged in the window (a bounded count).
   The window is `[now - training.window_days, now)`. `first_model` is set
   when the alias has no active model; `approximate` when a running or
   completed backfill overlaps the window. Each insert is a short
   transaction that also issues `pg_notify('anomaly_training_requests', tenant_id)` (delivered on commit).
   An error on one alias is logged and the run continues; the job reports the
   first error.
3. **Claim, train, submit, complete** (trainer protocol below).
4. **Shadow.** An accepted submission whose version is active and whose
   feature set is an alias's training source becomes `shadow` on that alias
   (`shadow_alias_id`) with a `shadowing` evaluation. A newer candidate
   supersedes older shadows of the alias (evaluation `superseded`, model
   `retired`) unless they await approval, so an alias has at most two shadow
   models (`anomaly.MaxShadowsPerAlias`).
5. **Gate** (River periodic job `anomaly_candidate_gate`, every
   `ANOMALY_GATE_INTERVAL`, oldest shadow first, up to 200 per run). A candidate is
   ready when it has shadowed `shadow.min_hours` and has `shadow.min_samples`
   usable scores, or when `shadow.max_hours` passed. The gate reads the
   newest `shadow.max_gate_sample` scores joined to the trainer view, drops
   rows that are training-excluded, whose vector is missing, whose candidate
   or active score is null, or that were scored against another active model,
   and evaluates (pure function `anomaly.EvaluateGate`):
   - Spearman rank correlation below `gate.min_rank_correlation` (undefined
     counts as material);
   - top-`gate.top_fraction` overlap below `gate.min_top_overlap` (rows tied
     at a model's cut share its remaining places, so the value does not
     depend on row order and identical scores overlap 1);
   - alert-rate change at every threshold: absolute above
     `gate.max_alert_rate_abs_change`, or relative above
     `gate.max_alert_rate_rel_change` when either model has at least 10 alerts.
     Thresholds are the constants that live rules compare
     `anomaly_score(alias)` with (scenarios' live iterations on the alias's
     object type, up to 2,000 rules; mirrored comparisons normalised;
     non-constant uses are counted in the note). Without any,
     `gate.fallback_score_cutoffs` (`score >= cut-off`).

   Outcome, applied in one transaction that re-checks the alias's active model
   and that the candidate is still shadowing:

   | Condition | Outcome |
   | :--- | :--- |
   | Alias has no active model | approval requested, reason `first_model` (flagged in the record) |
   | Too few usable scores at `max_hours` | `stale_active` approval if the active model is older than `promotion.stale_model_age_hours`; `replaces_approximate` if the active model is approximate and the candidate is not; else `inconclusive` (model retired) |
   | Any test tripped | approval requested, `material_difference` |
   | Not material, active stale | approval requested, `stale_active` |
   | Not material, active approximate, candidate not | approval requested, `replaces_approximate` |
   | Otherwise | `not_material` (kept as a record, model retired) |

   An approval request is made by `system:anomaly-gate`, carries the
   comparison, supersedes an older open request of the alias (retiring its
   model), and opens the `model_approval_pending` signal on the alias: the
   notification hook a UI or alerting integration polls
   (`GET .../signals?open=true`). The signal resolves when the request is
   decided or superseded, or the alias pointer moves another way.
6. **Approve / reject** (human, `anomaly-models:approve`, verified token
   subject). Approve moves the alias in one transaction with the
   Phase 4 lock order (generation, alias, models, version, approval, then
   evaluations), retires the previous model and appends history; rollback is
   the alias rollback route. Reject requires `reason_code`
   (`scores_implausible`, `alert_rate_unacceptable`, `insufficient_evidence`,
   `data_quality`, `other`) and a note; the model becomes `rejected`. Both
   accept `expected_revision`.

#### Trainer protocol

Service principal `anomaly-trainer`, capability `anomaly-models:submit`
(reused for every trainer route), audience `urn:fraud:decision-engine-service`,
path tenant = token tenant.

1. **Discover:** `SELECT DISTINCT tenant_id FROM core.anomaly_training_queue_v1`
   (columns `tenant_id`, `training_request_id`, `feature_set_version_id`,
   `status`, `requested_at`, `claim_expires_at`; rows are pending requests and
   claimed ones whose lease expired). Optionally `LISTEN
   anomaly_training_requests` (payload: tenant id).
2. **Claim:** `POST /internal/anomaly/tenants/{tenantId}/training-requests/claim`
   with `{"worker_id": "...", "lease_seconds": 900}` (`lease_seconds` optional,
   60..86400, default `parameters.lease_seconds`). `200` returns
   `training_request` (with `lease_token`) and `feature_set_version`; see the
   committed example `internal/httpapi/handlers/testdata/training_claim_response.json`
   (pinned by `TestTrainingClaimResponseFixture`). `204` when nothing is
   claimable. Concurrent trainers never receive the same request (`FOR UPDATE
   SKIP LOCKED`). No lock is held after the response.
3. **Train** on `core.anomaly_feature_log_v1` rows with `window_start <=
   evaluated_at < window_end AND NOT excluded`, with `parameters` (resolved
   settings frozen at request time: `window_days`, `min_rows`, `max_rows`,
   `algorithm`, `lease_seconds`). If the request is `approximate`, the window
   holds `backfilled` vectors and the artifact must declare
   `training.approximate = true`.
4. **Heartbeat** at most every `lease_seconds / 3`:
   `POST .../training-requests/{id}/heartbeat` `{"lease_token": "...",
   "lease_seconds": 900}`. `409 lease_lost`: stop and do not submit.
5. **Submit** the artifact (`PUT .../models/{submissionId}`) with
   `Anomaly-Training-Request-Id` and `Anomaly-Lease-Token`. The request must
   belong to the version and tenant (`400`).
6. **Complete:** `POST .../training-requests/{id}/complete` with
   `{"lease_token", "outcome": "succeeded", "submission_id"}`, or
   `{"lease_token", "outcome": "skipped" | "failed", "reason_code", "detail"}`
   (`reason_code` `^[a-z][a-z0-9_]{0,63}$`, for example
   `below_minimum_rows`), plus optional `rows_used`, `rows_excluded`.
   `failed` raises `training_request_failed`.

**Lease rules** (one definition for heartbeat, submit and complete, checked
with the training request row locked). A lease token holds a request while:

- it is the request's current `claim_token` (each claim issues a new token
  and increments `attempts`; a reclaim clears it, whether the request returns
  to `pending` or is failed `lease_expired`);
- the request is `claimed`; and
- the database clock is before `lease_expires_at`. An expired lease is lost
  even if no reclaim has run yet: the queue view already offers the request
  to other trainers. A heartbeat cannot revive it.

Every lease time uses one clock, the database's: claim and reclaim compute
`claimed_at`, `lease_expires_at`, `heartbeat_at` and the reclaim cutoff with
`statement_timestamp()` in their statement (both skip locked rows, so they
never wait between reading the clock and locking), and heartbeat, submit and
complete lock the request with `WITH locked AS MATERIALIZED (... FOR UPDATE)
SELECT locked.*, clock_timestamp() FROM locked`, so the clock is read after
the lock is granted (a lease that expires while a call waits for the lock is
lost). The heartbeat's new expiry and the completion's `finished_at` use that
value. The submission's fail-fast read (before parsing) also reads the
database clock. Clock skew between API replicas therefore cannot move a
lease cutoff.

Otherwise the call is `409 lease_lost`, except that a token whose own lease
ended with a completion gets `409 training_request_finished` (heartbeat,
submit, and any complete that is not an identical replay).

**Submission fence.** The submit transaction locks the training request row
and re-checks the lease there; the model is inserted before the lock is
released. A reclaim racing a submission therefore either runs first (the
submission is `409 lease_lost` and stores nothing) or skips the locked row
(`SKIP LOCKED`; the model lands under the still-valid lease, and the next
reclaim, if the lease then expires, offers the request to attempt `n+1`,
which finds the model as below). A request has at most one accepted model
(enforced under the row lock and by the unique partial index
`anomaly_models_training_request_accepted_key`, migration `000041`): a later
submission for it is `409 training_request_has_model` with the accepted
submission in `error.submission`. A parity-rejected submission is stored
(`accepted: false`) for audit and does not count.

**Completion rules.** `succeeded` requires `submission_id` to be a submission
of this request (`409 submission_not_found`) that the engine accepted (`409
submission_rejected`): a request never ends `completed` pointing at a rejected
model. `skipped`/`failed` are `409 training_request_has_model` when the
request already has an accepted model. Once finished, an identical complete
(same token, outcome, reason, submission) replays `200`.

**Submission ids and recovery.** The engine only requires `submissionId` to
be unique per tenant and stable across retries of one call. The bundled
trainer uses `uuid5(namespace, "anomaly-trainer:<tenant>:<request>:<attempt>")`:
a retry within an attempt is an idempotent replay, and a new attempt can
submit a fresh artifact after an earlier attempt's was rejected. A new
attempt first reads earlier attempts' submissions (`GET .../models/{id}`);
an accepted one is the request's result (complete `succeeded` with it).

**Lock order.** Every registry mutation transaction starts with the tenant's
registry state row (`BumpGeneration`). A submission then locks: training
request -> alias -> shadow models (id order) -> feature set version ->
candidate evaluations. Claim and reclaim take no registry state lock; they
lock training request rows (`SKIP LOCKED`) and, because a claim updates a row
the same transaction just reclaimed, the foreign-key checks then take `KEY
SHARE` locks on that request's version and alias rows. The request row
therefore precedes the alias and version in every transaction that holds
both (the reverse order deadlocked in the reclaim/submit race test).
Heartbeat and complete lock only the request row (complete then upserts a
signal). No lock is held across a network call.

Error body: `{"error": {"code", "message"}}`; trainer-protocol refusals that
name a stored submission add `error.submission`. Codes: `invalid_request`
(400), `authorization_denied` (401 invalid token or ungranted capability, 403
tenant mismatch or wrong principal type), `not_found` (404), `conflict` (409,
human routes), `lease_lost`, `training_request_finished`,
`submission_conflict`, `training_request_has_model`, `submission_not_found`,
`submission_rejected` (409, trainer routes), `checksum_mismatch` (422),
`anomaly_registry_unavailable` (503).

#### UI routes

All under `/v1/tenants/{tenantId}/anomaly`, human principals:

| Route | Capability |
| :--- | :--- |
| `GET`/`PUT /training-settings`, `GET`/`PUT /feature-sets/{id}/training-settings` | read / write |
| `PATCH /feature-sets/{id}`, `GET /feature-sets/{id}/events` | write / read |
| `POST /aliases/{name}/training-source` | write |
| `GET /aliases/{name}/candidates`, `GET /aliases/{name}/approvals` | read |
| `GET /approvals` (open, the inbox), `GET /approvals/{id}` (with comparison) | read |
| `POST /approvals/{id}/approve`, `POST /approvals/{id}/reject` | approve |
| `GET /models/{id}/comparison` (provisional while shadowing) | read |
| `GET /models/{id}/comparison/disagreements` | read + `decisions:read` |
| `GET /feature-set-versions/{id}/training-requests`, `GET /training-requests/{id}` | read |
| `POST`/`GET /feature-set-versions/{id}/backfills`, `GET /backfills/{id}` | write / read |

Settings: `PUT` takes `{"overrides": {...partial...}, "expected_revision": n}`
(`0` before the first write). Unknown keys and out-of-range values are 400.
Resolution is defaults, then tenant, then feature set; the view returns
`overrides`, `effective`, `defaults` and `effective_error`.

Combined settings are checked at save time. A feature-set document is
validated on top of the tenant override (not the defaults). A tenant document
is combined with every feature-set override of the tenant, read in keyset
pages of 200 over the `anomaly_training_settings_scope_key` index. A
document valid on its own that would make a combination out of range is
`409 training_settings_conflict`; `error.conflicts[]` names each conflicting
scope (`scope` `tenant` or `feature_set`, `feature_set_id`,
`feature_set_name`), the dotted `keys` out of range (for example
`training.max_rows`) and a `message`; at most 20 are listed
(`error.conflicts_truncated`). The tenant's settings writes are serialized by
a transaction-scoped advisory lock taken before any settings row, so
concurrent tenant and feature-set writes cannot together store an invalid
combination. A feature-set override that was already invalid under the
previous tenant override (stored before this check) does not block a tenant
write; its view keeps reporting `effective_error` and the scheduler skips it.

Additive read fields: approvals (inbox, alias list and single read) carry
`alias_name`, `object_type`, `feature_set_id`, `feature_set_name`,
`feature_set_version_id` and `feature_set_version`. Models carry
`shadow_state` (`shadowing`, or `not_shadowing` for an accepted model stored
`trained` without entering shadow) and `shadow_state_reason`
(`no_alias_trains_feature_set`, `alias_object_type_mismatch`,
`feature_set_version_not_active`, or `not_recorded` for models stored before
migration 000043). Training requests carry the same two fields for their
result model: a request whose accepted model never entered shadow stays
`completed` (succeeded) and reads `not_shadowing`, and the submission raises
the signal `model_not_shadowing` (subject the model, `detail.reason`).

| Setting | Default |
| :--- | :--- |
| `schedule.interval_hours` | 12 |
| `training.window_days` / `min_rows` / `max_rows` | 60 / 1,000 / 500,000 |
| `training.lease_seconds` / `max_attempts` | 900 / 3 |
| `algorithm` | `isolation_forest`, 200 trees, `max_samples` 256, `max_features` 1.0, no bootstrap, seed chosen by the trainer, 101 calibration points, 64 parity vectors |
| `shadow.min_samples` / `min_hours` / `max_hours` / `max_gate_sample` | 1,000 / 24 / 168 / 20,000 |
| `gate.min_rank_correlation` / `top_fraction` / `min_top_overlap` | 0.90 / 0.05 / 0.70 |
| `gate.max_alert_rate_abs_change` / `max_alert_rate_rel_change` | 0.01 / 0.50 |
| `gate.fallback_score_cutoffs` | [90, 95, 99] |
| `promotion.stale_model_age_hours` | 168 |

#### Shadow scoring on the decision path

After the features of a request are collected (once per request), the
runtime scores every shadow model of each alias whose version matches the
collected vector, in memory, next to the active model: no extra statement and
no database round trip. Rows are attached to the request's carrier decision
(the one whose feature-log row holds the vector) and handed, after the
decision transaction commits, to a bounded queue (`ANOMALY_SHADOW_BUFFER`). A
background writer inserts them in multi-row statements of up to 500 rows
(`ON CONFLICT DO NOTHING`), flushing every 250 ms. Rows past the shadow-score
partition horizon or that do not fit the queue are dropped and counted
(`shadow_scores_dropped`, runtime metric `shadow_scores_dropped`); a write
failure is counted and logged. A panic or error while scoring a shadow is
recovered and never fails or alters the decision. `ANOMALY_SHADOW_SCORING_ENABLED=false`
turns it off.

#### Approximate backfill

`POST .../feature-set-versions/{id}/backfills` queues a replay of an active
version over `[created_at - training.window_days, created_at)` (clamped to the
feature-log retention), only when every feature is replayable without
look-ahead: functions of the record's own fields and the evaluation time
(payload, arithmetic, comparisons, string and time functions, inline lists).
Aggregates, custom lists, tags, IP flags, risk signals, profiles, seen-value
sets, GeoIP and links are refused (400 names them). The River job
`anomaly_feature_backfill` (every `ANOMALY_BACKFILL_INTERVAL`, one run at a
time) creates the past partitions, then replays `decisions.request_body.fields`
in keyset batches of `ANOMALY_BACKFILL_BATCH_SIZE` (up to 20 batches per job
run), with the decision's `created_at` as the evaluation time, storing the
cursor after each batch. It skips decisions without fields, on a data-model
revision the version is not bound to, requests already represented (same
object and identical fields within 5 s, the multi-scenario case) and feature
errors; counts are in `rows_skipped`. Rows are written with
`backfilled = true` and never overwrite a live row. Models trained on them are
`approximate`; the gate asks for approval when a non-approximate candidate
could replace an approximate active model.

#### Configuration

| Variable | Default | Range |
| :--- | :--- | :--- |
| `ANOMALY_SHADOW_SCORING_ENABLED` | `true` | |
| `ANOMALY_SHADOW_BUFFER` | `8192` | `256`–`1000000` rows per process |
| `ANOMALY_SHADOW_SCORE_RETENTION_DAYS` | `30` | `2`–`365` |
| `ANOMALY_TRAINING_SCHEDULE_INTERVAL` | `15m` | `1m`–`24h`; worker only |
| `ANOMALY_GATE_INTERVAL` | `15m` | `1m`–`24h`; worker only |
| `ANOMALY_PROMOTION_QUEUE_NAME` | `anomaly_promotion` | worker only, 1 River worker |
| `ANOMALY_BACKFILL_INTERVAL` | `1m` | `10s`–`1h`; worker only |
| `ANOMALY_BACKFILL_BATCH_SIZE` | `500` | `10`–`5000` |
| `ANOMALY_BACKFILL_QUEUE_NAME` | `anomaly_feature_backfill` | worker only, 1 River worker |

No new pools. The shadow writer uses one pooled connection while flushing
(per API or worker process); the two promotion queues have one River worker
each and use short transactions.

#### Phase 5 measurements

`ANOMALY_MEASURE=2000` (2,000 decisions per arm, 50 warm-up rounds, arms
interleaved, background writers running), PostgreSQL 16 in a local container:

| Arm | p50 | p99 |
| :--- | :--- | :--- |
| Serving (one active 200-tree model) | 1.23 ms | 2.05 ms |
| Serving + 1 shadow candidate (200 trees) | 1.23 ms | 2.10 ms |
| Serving + 2 shadow candidates (200 trees each) | 1.24 ms | 2.28 ms |

Shadow scoring adds about 0.01 ms at p50 and 0.05–0.22 ms at p99 (budget:
5 ms). All 6,150 shadow rows were written by the asynchronous writer (0
dropped). Plans of every Phase 5 statement are in
`documentation/anomaly-query-plans.txt` (Phase 5 sections): claim and reclaim
use the partial pending and lease indexes, the scheduler pages
`anomaly_aliases_feature_set_key`, bounded counts walk partition primary keys
in order, the gate sample reads the newest shadow rows by primary key and
probes the feature-log primary key per row (0.2–0.45 s for 5,000 rows with
100 account-period exclusions, in a background job), and every API list is
an index range.

### Limitations

- **Phase 5 is engine-side only.** The Python trainer
  (`tools/anomaly-trainer`) and the approval UI are built separately against
  the contracts above; until they run, requests stay pending and approvals
  are made through the API. A signing key and compose wiring for
  `anomaly-trainer` are still needed for deployment.
- **Shadow scores are best effort.** They are written after the decision
  commits; a process crash loses the queued rows and backpressure drops rows
  (counted, signalled). The gate needs only a sample, so this delays a
  decision but cannot corrupt it.
- **Training cadence.** A candidate still shadowing blocks the next request,
  so the effective cadence is at least the shadow period
  (`shadow.min_hours`), not only `schedule.interval_hours`.
- **Backfill scope.** Only replayable feature sets; request fields are
  replayed as stored, so a field the client stopped sending, or a data-model
  change, is visible only through the binding check and `rows_skipped`.
- **Multi-replica staleness.** Other replicas see an alias change within the
  poll interval. Until then a replica may still score with the previous model;
  each decision's lineage records which model it used.
- **A failed feature-log write loses that vector.** The decision commits and
  its lineage says the vector was not logged, but the vector is not retried
  (the next decision of the object logs normally). Training sees a gap, never
  a vector without its decision.
- **Missing decision rows.** If a decision row is absent, its vector cannot
  match an account-period exclusion.
- **Metrics.** The service has no Prometheus registry; anomaly counters
  follow the existing runtime-metrics convention (per process, cumulative
  since start, JSON, never labelled by tenant): `GET /v1/admin/runtime-metrics`
  (`metrics:read`) has an `anomaly` section: `snapshot_loads`, `scores` (by
  `scored` or null reason), `score_latency` (cumulative histogram,
  `le_micros`), `feature_log_rows_written`, `feature_log_rows_failed`,
  `feature_log_rows_skipped` (by not-logged reason),
  `shadow_scores_dropped_by_reason`, `shadow_queue_depth`,
  `shadow_queue_capacity`, `signal_queue_depth`, `parity_refusals` (`load`,
  `submission`) and `training` (`requests_scheduled`, `requests_completed`,
  `lease_reclaims`, `gate_outcomes`, `models_not_shadowing`,
  `open_approvals` read at most once per minute, `open_approvals_read_at`).
  Each process counts what it does: the API counts claims, reclaims before a
  claim, submissions and completions; the scheduler, gate and sweep reclaims
  run in the worker, which serves no HTTP endpoint, so it reports its
  `training` counters on the job log lines (`process_training_counters`).
  Scrape every replica and sum. Scorer and write timings remain in the
  decision stage timings (`anomaly_features`, `tx_anomaly_feature_log_insert`).

## Monitors

Monitors are scheduled checks over aggregated data (plan §3.9 and §4.4, Phase 6).
A monitor is data, not code: a metric source, a grouping, a window and schedule,
and a test. When it fires, it opens a **signal**. If a case route is set, the
signal opens or updates a case in case-manager through the monitor-signal intake
(`case-manager-service/INTAKE_CONTRACT.md`, "Monitor signals"). Signals are also
evidence for AI Assist.

Monitors do not evaluate rules, so evaluation semantics v3 does not apply.
Filters are structured (partition lists, scenario ids, outcomes), not
expressions.

### Concepts

- **Sources.**
  - `rollup`: ingestion rollup buckets of one rollup definition, read through
    ingestion's documented views (`core_ingestion.rollup_definitions_v1`,
    `rollup_buckets_v1` and `rollup_pending_deltas_v1`, ingestion migration
    000009; `rollup_buckets_v1.last_changed_at`, ingestion 000010, for late
    data). The group is the definition's group field. The partition is its
    partition field. `value_type` is `int`, `float` or `lookup_count`; `sum`
    and `mean` need `int` or `float`.
  - `decision_counts`: decisions per 15 minutes, scenario and outcome, in
    `core.monitor_decision_counts`. A background job folds committed decisions
    into these counts. A statement-level trigger copies new decisions of
    tenants that use decision counts into a feed (see "Late data").
- **Grouping.** `group` gives one series per group value (rollup). `scenario`
  gives one series per scenario (decision counts). `none` gives one tenant-wide
  series.
- **Metrics.**
  - `count`, `sum` and `mean`.
  - `distinct_partitions`, for example the number of distinct clients.
  - `distinct_groups`, for example the number of merchants with a failure;
    tenant-wide only.
  - An optional `ratio` over a denominator filter.
  - The `unusual` partition filter selects, per group, partitions whose share
    of the group's rows over the previous `lookback_days` is at most
    `max_share`. This expresses "a client other than its usual app".
- **Windows.** Windows end on a grid of `step_minutes` since the Unix epoch, in
  UTC, and cover the preceding `minutes`. Both are multiples of 15. Hourly
  windows read 1-hour buckets; the rest read 15-minute buckets.
  `settle_seconds` is 60–3600; omitted, it is 300. An explicit 0 is rejected
  (it used to be silently replaced by 300).
- **Threshold test.** The value is compared with a constant using `>`, `>=`,
  `<` or `<=`.
- **Change-point test.** Robust z of the window against the same hour of the
  week over the previous 4–12 weeks (default 8):
  - z = (value − median) / scale, with scale = 1.4826 × MAD.
  - The scale has a floor. For counts the floor is √max(median, 1), a Poisson
    floor, so sparse series with MAD 0 do not fire on noise. For other metrics
    it is `scale_floor_fraction` × |median|.
  - Other guard rails: `min_baseline_points` (default 4), `min_observed` and
    `min_abs_change`.
  - **Fired windows are excluded.** A window that breached is not used in later
    baselines, so a persistent attack does not become the norm.
  - Change-point windows are one hour.
- **Confirmation.**
  - A signal opens after `consecutive_windows` breaches.
  - Further breaches update it. An update is sent to the case at most once per
    `update_cooldown_minutes`, measured in window time, so replays match.
  - The signal resolves after `resolve_after_windows` normal windows. The case
    gets a note; it is never closed automatically.
- **Suppression windows.** Weekly UTC periods, such as a declared change window.
  Windows inside them are evaluated and recorded as `suppressed`, but they do
  not open, update or resolve a signal.
- **Group cap.** `max_groups` defaults to 1,000 and can be at most 10,000.
  Groups beyond the cap are not evaluated. The window records
  `groups_truncated`, and an operational `group_cap_exceeded` signal stays open
  while the cap is hit.

### Populations

Training exclusions keep records out of profile baselines: records in open
cases, confirmed fraud, account periods (README "Training exclusions";
ingestion README "Training exclusions"). A profile rollup's `rows` and
`value_*` therefore leave those records out. A monitor that read only them
would lose exactly what it should alarm on: when rules decline an attack and
the decisions open cases, the attack's records leave the baseline.

A rollup spec therefore names its **population** in
`spec.source.population`:

| Population | Counts | Reads |
| :--- | :--- | :--- |
| `all_activity` | every record, including records under training exclusion | `rollup_buckets_v1.all_rows`, `all_value_count`, `all_value_sum` (ingestion 000016) |
| `baseline_eligible` | the records profiles learn from | `rollup_buckets_v1.rows`, `value_count`, `value_sum` |

- For `aggregate` rollups, which exclude nothing, both populations read the
  same totals. The choice matters for `profile` rollups.
- `decision_counts` sources take no population (400, field
  `spec.source.population`, code `not_allowed`): they count every decision.
- **Defaults.** On create, an omitted population is `all_activity`: monitors
  are operational alarms. A dry run of an unsaved spec uses the same default.
  On update (a full replacement), an omitted population keeps the saved
  monitor's, so a client that predates the field never changes what a monitor
  counts by saving it. The service reads the saved monitor first; its version
  must equal `expected_version` (409 `version_conflict` otherwise), and the
  transaction re-checks the version under the row lock. A replay with a
  proposed spec previews what an update would save, so it also keeps the saved
  population. Responses and stored specs always carry the explicit value.
- **A change is a spec change.** Switching population changes what is
  measured: open detection signals resolve (`monitor_changed`) and streaks
  reset.
- **Completeness marker.** `rollup_definitions_v1.all_activity_from` says
  where a definition's all-activity totals are complete: for buckets starting
  at or after it (null: every bucket). Ingestion sets it for profile rollups
  whose older buckets lack the records excluded before the totals existed, and
  may advance it after a reconcile finds a gap; a rebuild clears it.
  `GET /monitor-sources` shows it as `all_activity_from`. For an
  `all_activity` monitor:
  - A window starting before the marker is not evaluated. It is recorded as
    `skipped_population_unavailable` (evaluations, replay windows), never as
    zero; streaks and open signals are left as they are, as for any window
    that could not be evaluated.
  - A change-point baseline week starting before the marker is missing, like
    one past retention; the `min_baseline_points` guard then applies.
  - An unusual-partition lookback starting before the marker defines no usual
    partitions: every group is `insufficient_partition_baseline` (not
    evaluable), and a tenant-wide series is not evaluable either (instead of
    counting no group, which would read as zero).
  - `baseline_eligible` monitors are not affected by the marker.
- **Ingestion contract.** Rollup monitors need ingestion 000016 at run time.
  Without it the definition read fails with SQLSTATE 42703, mapped to a clear
  error: evaluation fails (after three runs, `evaluation_failing`, with the
  reason in `last_error`), and saves and `GET /monitor-sources` answer 503
  `monitors_unavailable`. Nothing is read as zero.
- Migration 000052 makes the population of every monitor saved before it
  explicit (`baseline_eligible`), so existing monitors keep their exact
  behaviour; see "Migrations".

### Catalogue rules as monitors

The four "Batch" rules of the 27–30 November catalogue are tested fixtures in
`internal/service/testdata/monitors/`. Each is a create command; set
`rollup_definition_id` to the tenant's definition. Each names
`population: all_activity` explicitly (the create default): they are
operational alarms.
`TestIntegrationMonitorCatalogueRulesReplay27To30November` replays them over
the incident data and checks the result.

| Rule | Fixture | Source rollup | Monitor |
| :--- | :--- | :--- | :--- |
| F2 Client mix change | `f2_client_mix_change.json` | requests per merchant, partitioned by user agent | hourly; share of rows from unusual clients (> 5% of the last 30 days is usual) `> 0.2`, at least 20 requests |
| H2 Failures spread across merchants | `h2_failures_spread_across_merchants.json` | payouts per merchant, partitioned by failure reason | 15 minutes, tenant-wide; `distinct_groups` with `insufficient_funds` `>= 3` |
| H4 Retrying into empty float | `h4_retrying_into_empty_float.json` | same payouts rollup | 1 hour sliding every 15 minutes, per merchant; `insufficient_funds` count `>= 20` |
| G8 IAM or SSO change | `g8_iam_sso_change.json` | cloud audit events per account, partitioned by event name | 15 minutes per account; role-policy and permission-set events `>= 1`, suppressed Saturday 22:00–02:00 UTC |

Example (H2):

```json
{
  "name": "h2_failures_spread_across_merchants",
  "severity": "high",
  "spec": {
    "kind": "threshold",
    "source": {"type": "rollup", "rollup_definition_id": "<payouts rollup definition id>", "population": "all_activity"},
    "group_by": "none",
    "metric": {"aggregate": "distinct_groups", "min_group_count": 1,
               "filter": {"partitions": {"in": ["insufficient_funds"]}}},
    "window": {"minutes": 15, "step_minutes": 15, "settle_seconds": 120},
    "threshold": {"operator": ">=", "value": 3},
    "confirmation": {"consecutive_windows": 1, "resolve_after_windows": 4, "update_cooldown_minutes": 60},
    "case": {"inbox_id": "<inbox id>", "title_template": "{monitor_name}: {window_start}"}
  }
}
```

The replay over 27–30 November gives these results:

- **H2** opens on 29 Nov at 16:00 (shared provider OVA drained), updates twice and
  resolves at 17:30. It opens again on 30 Nov at 00:15 (Merchant A, Merchant B,
  Merchant C and Merchant D).
- **H4** opens for Merchant F on 29 Nov at 10:30 and for Merchant E at
  16:00. Merchant A's 5 failures do not fire it.
- **F2** fires for Merchant G in the hour ending 29 Nov 20:00, with curl at 43%.
  A curl share of 11% on 28 Nov does not fire it.
- **G8** opens for each of the 7 accounts on 30 Nov at 09:45. A role change
  inside the change window, on 28 Nov at 23:05, is recorded as suppressed.

These mappings approximate the catalogue:

- **H2** uses 15 minutes, not 10, because buckets are 15 minutes.
- **H4** cannot see the float balance. "After float hits zero" becomes
  "insufficient-funds failures".
- **F2** needs a partitioned rollup on the client field. The ingestion API
  currently creates partitioned definitions only as profile definitions. The
  fixtures set `population: all_activity`, so F2 also counts records under
  training exclusion; before populations existed it counted only records that
  were not excluded.
- **G8** needs the cloud audit events ingested as records.

### Evaluation and scheduling

Evaluation runs in River on the worker, with all clients created through
`riverjobs.NewClient`. The jobs are:

- `monitor_schedule` (periodic, every `MONITOR_SCHEDULE_INTERVAL`) leases due
  monitors and inserts one `monitor_evaluate` job per lease, in the same
  transaction:
  - It selects due rows from `monitor_states_due_idx` with
    `FOR UPDATE SKIP LOCKED`, then sets a lease token.
  - Fan-out is bounded by `MONITOR_SCHEDULE_BATCH` and the evaluation queue's
    `MONITOR_QUEUE_WORKERS`.
- `monitor_evaluate` evaluates the monitor's due windows in order, at most
  `MONITOR_MAX_WINDOWS_PER_RUN` per job, and asks to continue at once if more
  are due.
  - **Exactly once.** Each window commits in its own short transaction:
    - The commit is fenced by the lease token, the expected watermark, the spec
      version and `enabled`.
    - It writes the evaluation row (primary key tenant, monitor, window end),
      the group streaks, the signals, the observations and the outbox rows,
      and advances the watermark.
    - Any failure rolls the whole window back.
    - A second worker with the same or a stale lease cannot commit.
  - **No overlap.** It is enforced in the database. The lease is a row lock
    plus a token checked at commit; the evaluation primary key is a second
    guard.
  - **Settle and incomplete buckets.** A window is evaluated only after
    `settle_seconds` (default 300). For rollup sources it also waits until no
    captured delta with `event_time` before the window end is unfolded. For
    decision counts it waits until the counts are complete past the window
    end.
    - The monitor's state shows `waiting_reason`.
    - After `MONITOR_SOURCE_WAIT_ALERT` the operational signal
      `source_not_settled` (or `source_unavailable`) opens.
    - Data that arrives after a window was evaluated revises it (see "Late
      data").
  - **Resumable and bounded catch-up.** After downtime, windows are evaluated
    from the watermark, `MONITOR_MAX_WINDOWS_PER_RUN` per job. Windows older
    than `MONITOR_MAX_CATCH_UP` (default 24h) are recorded as one `skipped_gap`
    evaluation, with a `windows_skipped` signal. Windows past the source's
    bucket retention are recorded as `skipped_retention`. `all_activity`
    windows starting before the definition's `all_activity_from` are recorded
    as `skipped_population_unavailable` (see "Populations").
  - **Per-monitor isolation.** Each monitor is its own job, lease and
    transaction. A failing monitor (error or panic) backs off exponentially
    from 1 minute to 1 hour. After 3 consecutive failures it opens
    `evaluation_failing`. Other monitors are unaffected.
  - **Bounded reads.**
    - Groups are enumerated in batches of 500 with a recursive skip scan: one
      primary-key descent per group.
    - Cells are read with one primary-key range probe per (group, range),
      covering the window and up to 12 baseline weeks.
    - Daily buckets give the unusual-partition baseline.
- `monitor_decision_counts` (periodic) folds committed decisions into 15-minute
  counts, for tenants with a decision_counts monitor only:
  - Decisions created before the tenant's `feed_from` (set
    `MONITOR_DECISION_COUNT_LAG` after the cursor is created) are backfilled
    by keyset on `(created_at, id)` through `decisions_tenant_created_idx`,
    starting `MONITOR_DECISION_COUNT_BACKFILL` back, in batches of
    `MONITOR_DECISION_COUNT_BATCH`, at most `MONITOR_DECISION_COUNT_MAX_BATCHES`
    per tenant per run.
  - Later decisions come from `core.monitor_decision_count_feed`, written by
    the trigger in the decision's own transaction. The aggregator drains it
    with `DELETE ... RETURNING` under the tenant's cursor lock. Every
    committed decision is counted exactly once, however late it commits.
- `monitor_case_delivery` (periodic) delivers the outbox
  (`core.monitor_case_deliveries`):
  - It claims due rows with `SKIP LOCKED` and a lease, and commits before
    posting. No database lock is held across the HTTP call.
  - A signal's events go in sequence order. A later event waits until the
    earlier one is no longer pending.
  - 2xx: delivered; the case id is linked to the signal. Earlier events of
    the signal that failed are marked superseded (see "Case delivery
    recovery").
  - Failures are classified and retried per class; see "Case delivery
    recovery" below.
- `monitor_replay` runs replay and dry-run jobs (see "Replay and dry-run
  jobs").
- `monitor_retention` (periodic) prunes evaluations, observations, finished
  deliveries, decision counts, the late-decision change log and expired
  replay jobs in bounded batches. Signals and monitors are kept.

### Case delivery recovery

Every failed attempt records a failure class on the delivery
(`failure_class`, with `class_failures` and `failing_since` for the current
streak):

| Class | Cause | Schedule |
| :--- | :--- | :--- |
| `transient` | network error or timeout, 408, 425, 429, 5xx, a 2xx with an unreadable body | 10 s, doubling, at most 30 minutes apart; failed after `MONITOR_DELIVERY_MAX_ATTEMPTS` (20) consecutive transient failures |
| `configuration` | `MONITOR_CASE_INTAKE_URL` unset, signing failure, a redirect (3xx), 401, 403, 404, 405 | 1 m, 5 m, 15 m, 30 m, 1 h, 2 h, 4 h, then every 6 h, until `MONITOR_DELIVERY_CONFIG_RETRY_WINDOW` (72 h) after the streak's first failure: about 18 attempts |
| `rejected` | 400, 409, 422 and any other 4xx: case-manager refused the event | failed at once |

- A change of class starts a new streak. Whatever the class, automatic
  retries stop 7 days after the row was created or last re-driven
  (`MonitorDeliveryMaxRetryAge`).
- A row stays `pending` while it is retried. A pending row blocks the
  signal's later events, so they still reach case-manager in sequence order.
  A `failed` row does not block them.
- `case_delivery_failed` opens (or is refreshed) on every configuration
  failure, because an operator must fix something, and when a row fails.
  Its detail has `delivery_id`, `signal_id`, `event`, `sequence`, `error`,
  `failure_class`, `retrying` and, while retrying, `next_attempt_at`.
  Transient failures that are still being retried do not raise it.
- **Self-resolution.** After each delivery batch, every monitor that had a
  delivery succeed resolves its open `case_delivery_failed`
  (`condition_cleared`) when none of its deliveries is failed and not
  superseded, or pending after a configuration failure. A fixed
  configuration therefore heals by itself at the next scheduled attempt.
- **Supersession.** When an event of a signal is delivered, the signal's
  earlier rows that are failed, or pending and not leased, are marked
  `superseded_at` (status `failed`). The case already holds newer state, so
  they are no longer outstanding and cannot be re-driven.
- **Re-drive.** `POST /monitor-signals/{signalId}/deliveries/redrive` (at
  most 100 rows) and `POST /monitors/{monitorId}/deliveries/redrive` (body
  optional, `{"limit": n}`, 1–200, default 200, oldest first) re-queue the
  rows that need attention: failed and not superseded, or pending in a
  failure back-off (made due now). Capability `monitors:write`, human
  principal of the tenant.
  - A re-queued row keeps its delivery id, payload and `attempts` (the
    completion fence). Its streak is reset, and `redrive_count`,
    `redriven_at` and `redriven_by` are set.
  - Duplicate safety: case-manager keys receipts by `(tenant_id,
    delivery_id)` with a hash of the body and answers a repeat from the
    receipt (`CaseService.ReceiveMonitorSignal`). A re-drive of an event it
    already applied returns the recorded case and creates nothing.
    `TestIntegrationMonitorDeliveryRecoveryAcrossServices` proves this
    against the real case-manager process.
  - Ordering: one short transaction locks the candidates and the not-leased
    pending rows of their signals in (signal, sequence) order.
    `CompleteDelivery` locks a signal's earlier rows in the same order, so
    the two cannot deadlock.
    - A candidate below the signal's latest delivered sequence is marked
      superseded (`skipped.superseded`).
    - A candidate below a sequence being posted now (pending and leased) is
      left alone (`skipped.in_flight`; retry shortly).
    - The rest become due now, and the claim delivers them in sequence order
      (opened, then updated, then resolved).
  - Response `200`, also when nothing was re-queued: `redrive_id`, `scope`
    (`signal` or `monitor`), `monitor_id`, `signal_id` (signal scope only),
    `requeued`, `skipped {superseded, in_flight}`, `limit`, `truncated`,
    `deliveries[] {id, signal_id, sequence, event, previous_status,
    failure_class}`, `requested_at` and `requested_by`. Errors: `400`
    `invalid_request` (bad id or body, `limit` out of range), `403`
    `authorization_denied`, `404` `not_found` (also for another tenant's
    signal or monitor), `503` `monitors_unavailable`.
  - Audit: every accepted request is recorded in
    `core.monitor_delivery_redrives`: who, when, scope, counts and the
    re-queued delivery ids. The table is append-only and is not pruned.
- `GET /monitor-signals/{id}` shows, per delivery, `failure_class`,
  `class_failures`, `failing_since`, `next_attempt_at` (pending rows),
  `superseded_at`, `redrivable`, `redrive_count`, `redriven_at` and
  `redriven_by`.
- The payload is never rewritten. A re-drive helps only when the receiver
  side was fixed: the inbox was reactivated, trust or the URL was
  corrected, or case-manager was upgraded. A monitor whose case route
  changed still delivers its old events to the old inbox.

### Late data

Both sources record which already evaluated windows changed, and the
monitor re-evaluates those windows after its due windows. Only windows ending
within `MONITOR_LATE_GRACE` (default 2h) of now are revised, at most
`MONITOR_MAX_REVISIONS_PER_RUN` (4) per run; a run with more pending asks to
continue at once. `monitor_states.revise_from` holds the lower bound of the
windows still to revise, so a revision interrupted by a crash resumes.

- **Rollups.** Each run polls ingestion's bucket change index
  (`rollup_buckets_v1.last_changed_at`, `rollup_buckets_changed_idx`) for the
  monitor's definition and resolution. It reads changes in
  `(rollup_changes_seen, now() − MONITOR_ROLLUP_CHANGE_MARGIN]`, in database
  time. `last_changed_at` is the start time of the writing transaction, and an
  apply transaction can commit after a later-starting one. The 1-minute
  margin covers that, so each change is consumed once without de-duplication.
  - One poll reads at most 10,000 changes. If it hits the limit, it consumes
    through the last complete timestamp and the next run continues.
  - A single transaction above the limit, for example a rebuild, revises
    every window in the horizon.
  - Revisions start at the next scheduled run, at most one step plus the
    margin after the change.
  - Without ingestion 000010 the poll fails with SQLSTATE 42703. The engine
    then logs a warning, skips revisions and evaluates as before.
- **Decision counts.** When the aggregator folds a decision into a bucket it
  had already reported complete, it writes a row to
  `core.monitor_decision_count_changes` (sequence under the cursor lock). It
  then makes the tenant's decision-count monitors due. Each monitor consumes
  the log from its `decision_change_seen`.
- **What a revision does.** It re-reads the window and compares each group's
  breach with the recorded observation:
  - **Now breached, not before.** An open signal of the group gets
    `windows_breached` + 1 and, if it was delivered, a case update. Without
    an open signal, the consecutive-window rule is re-checked from the
    recorded breaches. If it holds, a signal opens and goes to the case
    intake.
  - **Breached before, not now.** The signal gets `windows_breached` − 1. At
    0 it resolves with `revised_not_breached` and the case gets a note.
  - Case events go through the same outbox and keep the signal id. The case
    is updated, never duplicated.
  - A window whose breaches changed gets a `monitor_evaluation_revisions` row:
    the reason (`late_rollup_data` or `late_decisions`), the revision count
    and the counters. `GET .../evaluations` shows it as `revision`. The
    observation is updated, with `revised_at`, and its first recorded values
    are kept for as-of reads.
- **Populations.** A revision re-reads the window with the monitor's own
  population. An exclusion applied or reversed moves a record between
  `rows` and the excluded columns and stamps `last_changed_at`; an
  `all_activity` monitor re-reads the same value and changes nothing, while a
  `baseline_eligible` monitor on a profile rollup is revised. If the
  definition's `all_activity_from` has moved past the start of an already
  evaluated window, its `all_activity` re-read is skipped: the stored
  evaluation and observations stay as first recorded, only the change
  position moves, and nothing is read as zero.
- A spec change restarts both change positions and clears `revise_from`.
  Windows evaluated under an earlier version are never revised.

**Spec changes and status.**

- An update with a changed spec resolves the monitor's open detection signals
  (`monitor_changed`; linked cases get a resolved note) and resets streaks.
  Evaluation continues from the watermark.
- Disable and archive resolve all open signals. Enable restarts at the current
  window; the disabled period is not evaluated, but you can replay it.
- Archived monitors keep their history and free their name.

### API

Routes are under `/v1/tenants/{tenantId}`, tag `Monitors` in
`internal/httpapi/openapi.yaml`:

| Route | Capability |
| :--- | :--- |
| `GET /monitors`, `GET /monitors/{id}`, `GET /monitors/{id}/evaluations`, `GET /monitors/{id}/signals`, `GET /monitor-signals` (optional `monitor_id`), `GET /monitor-signals/summary`, `GET /monitor-signals/{id}`, `GET /monitor-sources` | `monitors:read` |
| `POST /monitors`, `PUT /monitors/{id}`, `DELETE /monitors/{id}` (archive), `POST /monitors/{id}/enable`, `POST /monitors/{id}/disable` | `monitors:write` (current authority) |
| `POST /monitors/dry-run` (unsaved spec), `POST /monitors/{id}/replay` with `spec` (proposed change) | `monitors:write` |
| `POST /monitor-signals/{id}/deliveries/redrive`, `POST /monitors/{id}/deliveries/redrive` (see "Case delivery recovery") | `monitors:write` |
| `POST /monitors/{id}/replay` without `spec` (saved spec) | `monitors:read` |
| `GET /monitor-replays`, `GET /monitor-replays/{jobId}`, `.../events`, `.../windows`, `POST .../cancel` | `monitors:read`; `monitors:write` for a dry run or proposed-spec job |
| `GET /cases/{caseId}/evidence/monitor-signals/{signalId}?as_of=` | `cases:read` plus access to the case and its link to the signal |

How the API behaves:

- **Writes.** They take `expected_version` and return 409 on a conflict
  (`version_conflict`, `name_taken`, `monitor_limit`, `monitor_archived`).
- **Lists.** They are keyset-paginated, 50 per page by default and at most 200.
  Monitor lists and reads include `open_signals` and
  `open_operational_signals`, read by one probe of the partial index
  `monitor_signals_open_key` per page. Authoring responses return 0 for
  both.
- **Open-signal summary.** `GET /monitor-signals/summary` returns
  `{open_detection, open_operational, capped, cap}` for a navigation badge.
  Each count is one bounded index-only scan of the partial index
  `monitor_signals_open_kind_idx` (`(tenant_id, kind) WHERE state = 'open'`,
  migration 000048), reading at most `cap + 1` entries. The cap is 999
  (`MonitorOpenSignalSummaryCap`): a larger count is reported as 999 with
  `capped: true` (show "999+"). The plan is pinned in
  `documentation/monitor-query-plans.txt`.
- **Revised observations.** Observations in `GET /monitor-signals/{id}` and
  in case evidence carry `revised_at` when a late-data revision changed the
  window, and then the values first evaluated: `original_breached`,
  `original_observed`, `original_expected`, `original_statistic`,
  `original_threshold` (absent when not revised). `original_breached` absent
  on a revised window means the group had no observation for that window
  before the revision. Case evidence as of a time before the revision shows
  the original values without `revised_at` or `original_*`.
- **Validation errors.** A 400 that locates a field carries
  `error.details.fields[] = {path, code, message}`. `path` is the JSON path
  in the request (for example `spec.window.settle_seconds` or
  `spec.thresholds[0].value`), or a query parameter or header name (spec paths
  were previously reported without the dot after `spec`, as
  `specwindow.minutes`; fixed with 000052). `code` is
  one of `required`, `invalid`, `out_of_range`, `not_allowed`, `not_found`,
  `inactive`, `forbidden`, `malformed`, `unknown_field`, `too_large` or
  `incompatible`. The same entries are repeated as top-level
  `validation_errors[] = {field, code, message}`, the existing convention.
  One field is reported per response. `error.message` is unchanged.
- **Case route at save.** Create and update check `spec.case.inbox_id`
  against case-manager's tables in the shared database
  (`case_manager.inboxes`, `inbox_users`; a read only, by primary key):
  - The inbox must exist in the tenant (`not_found`) and be active
    (`inactive`).
  - The caller must be a member unless they hold `cases:access-all`
    (`forbidden`).
  - An inbox deactivated later still shows as `case_delivery_failed` at
    delivery.
  - If case-manager's tables are not installed in the shared database
    (its migrations have not run; SQLSTATE `42P01` or `3F000` at this read),
    a save with a case route is `503` with code `case_manager_unavailable`
    instead of a generic failure. A monitor without a case route still saves.
- **Case evidence as of a time.** `GET /cases/{caseId}/evidence/monitor-signals/{signalId}`
  is authorized by case-manager's `authorize_case_access_v1` (owner
  `monitor`). It returns the signal as it stood at `as_of` (RFC 3339, default
  now):
  - Resolved only if it resolved by then; otherwise open.
  - Current values come from the latest observation ending by `as_of`.
    `windows_breached`, the peak and the last breach come from the breached
    observations ending by then.
  - Observations are those ending by `as_of`, at most 200, with the values
    known at `as_of` when a later revision changed them.
  - 404 if the signal opened after `as_of`.

### Replay and dry-run jobs

Replays and dry runs are asynchronous River jobs (`monitor_replay`). The
synchronous form is gone.

1. **Submit.** `POST /monitors/dry-run` with `{"spec", "from", "to"}`, or
   `POST /monitors/{id}/replay` with `{"from", "to"}` and an optional `spec`.
   - An optional `Idempotency-Key` header takes 1–128 printable ASCII
     characters, scoped to the tenant and requester.
   - Response: **202** with the job and `Location:
     /v1/tenants/{t}/monitor-replays/{jobId}`.
   - The same key with the same body returns the existing job with **200**.
     A different body returns **409 `idempotency_conflict`**.
   - Limits: at most 1,000 windows and windows × `max_groups` ≤ 500,000
     (400, field `from`). At most `MONITOR_REPLAY_MAX_ACTIVE_PER_TENANT`
     queued or running jobs per tenant (**429 `replay_limit`**).
   - The submission, the limit check (under a per-tenant advisory lock) and
     the River insert are one transaction.
2. **Poll.** `GET /monitor-replays/{jobId}` returns `status` (`queued`,
   `running`, `succeeded`, `failed` or `cancelled`) and
   `progress {windows_total, windows_done, events_total}`.
   - On success it also has `result {signals_opened, signals_updated,
     signals_resolved, open_at_end[], events_truncated,
     windows_population_unavailable, notes[]}`.
     `windows_population_unavailable` counts windows recorded as
     `skipped_population_unavailable`; a note explains them when non-zero.
   - On the last failed attempt it has `error {code: "replay_failed",
     message}`.
   - `links` holds the `self`, `events`, `windows` and `cancel` URLs.
   - Poll every 1–2 s while `queued` or `running`.
3. **Read.** `GET .../events` lists signal events in order:
   `{seq, window_start, window_end, group_key, action (open|update|resolve),
   case_delivery, observed, expected, statistic, threshold, summary}`.
   `GET .../windows` lists per-window outcomes:
   `{window_start, window_end, outcome, groups_evaluated, groups_breached,
   groups_truncated}`.
   - Both are keyset-paginated (`limit`, `cursor`, `next_cursor`).
   - Both can be read while the job runs, up to its last checkpoint.
   - At most 10,000 events are stored; `result.events_truncated` reports more.
4. **Cancel.** `POST .../cancel` (no body).
   - A queued job is cancelled at once.
   - A running job sets `cancel_requested` and stops at its next checkpoint,
     at most 24 windows later.
   - A finished job is returned unchanged.
5. **List.** `GET /monitor-replays?monitor_id=` lists jobs newest first.
   Dry runs and proposed-spec jobs are shown only to callers with
   `monitors:write`.

How jobs run:

- **Running cap.** A worker claims a job with a lease
  (`MONITOR_REPLAY_LEASE`). At most `MONITOR_REPLAY_MAX_RUNNING_PER_TENANT`
  jobs of a tenant run at once; others are snoozed.
- **Resumable.** It checkpoints every 24 windows: windows, events and the
  simulator state (open signals, streaks and simulated breaches). A crash or
  error resumes from the last checkpoint. River retries up to
  `MONITOR_REPLAY_MAX_ATTEMPTS`; the last failure marks the job failed.
- **Kept until `expires_at`.** That is finish time + `MONITOR_REPLAY_RETENTION`
  (24h). `monitor_retention` then deletes the job, its windows and its events.
- **Results.** A job evaluates exactly as the engine does and stores no
  signals.
  - Change-point baselines exclude windows the job found breached. For a
    saved monitor they also exclude the stored breached history.
  - The 27–30 November backtest is a replay with
    `from=2026-11-27T00:00:00Z` and `to=2026-12-01T00:00:00Z`.
- **Tenants.** Jobs of other tenants are not found.

The API process reads `MONITOR_REPLAY_MAX_ACTIVE_PER_TENANT`,
`MONITOR_REPLAY_RETENTION` and `MONITOR_REPLAY_QUEUE_NAME` too. Set them the
same on API and worker.

### Runtime metrics

The service has no Prometheus facility. Monitors extend the existing
`GET /v1/admin/runtime-metrics` (capability `metrics:read`) with a
`monitors` section, as the anomaly runtime does:

- **Database gauges, shared by all processes.** The engine runs in the
  worker, which serves no endpoint, so this is how its progress is visible:
  - `monitors_overdue`: enabled monitors more than
    `overdue_after_seconds` (300) past due. `oldest_overdue_seconds` is how
    far the most overdue one is past due.
  - `case_deliveries_pending`, `case_delivery_oldest_pending_seconds` and
    `case_deliveries_failed_last_24h`.
  - `case_deliveries_pending_by_class` and `case_deliveries_failed_by_class`,
    each `{none, transient, configuration, rejected, capped}`:
    - Pending rows by the class of their latest failed attempt (`none`: not
      failed yet).
    - Failed rows that still need attention (not superseded, re-drivable) by
      class.
    - Each side reads at most `gauge_count_cap` rows, from
      `monitor_case_deliveries_due_idx` and
      `monitor_case_deliveries_attention_idx`; `capped` is set when the cap
      was reached.
  - `replay_jobs_queued` and `replay_jobs_running`.
  - `decision_count_feed_backlog` and `decision_counts_max_lag_seconds`
    (now − the oldest cursor's `complete_through`).
  - The gauges are read by two indexed queries (a few ms on the plan
    fixture, pinned) and cached for 15 s; concurrent requests do not queue
    on the read.
  - Each count stops at `gauge_count_cap` (10,000).
  - A failed read keeps the last values and sets `gauges_error`;
    `gauges_at` is the last successful read.
- **Counters of the API process, cumulative since start.**
  `replay_submissions` by outcome (`queued`, `idempotent_repeat`,
  `replay_limit`, `idempotency_conflict`) and `replay_cancel_requests`.

Per-window evaluation duration and outcomes stay in
`core.monitor_evaluations` and the operational signals.

Both capabilities are human-only and registered in
`backend/platform-auth/capabilities.json`.
`docs/authentication/capability-contract.json` and the auth-service seed are
regenerated, and `tenant_admin` gets both. The routes are served only when the
catalog knows the capabilities.

### Migrations

| Service | Migration | Content |
| :--- | :--- | :--- |
| decision-engine | 000042_monitors | `core.monitors`, `monitor_states`, `monitor_evaluations`, `monitor_group_states`, `monitor_signals`, `monitor_signal_observations`, `monitor_case_deliveries`, `monitor_decision_count_cursors`, `monitor_decision_counts`. All are new tables, with `lock_timeout` 5s. The down migration drops them. |
| decision-engine | 000044_monitor_hardening | See below. |
| ingestion | 000009_monitor_read_views | `core_ingestion.rollup_definitions_v1`, `rollup_buckets_v1`, `rollup_pending_deltas_v1` (views only) |
| ingestion | 000010 | Appends `rollup_buckets_v1.last_changed_at` and adds `rollup_buckets_changed_idx` (owned by ingestion) |
| decision-engine | 000052_monitor_population | See below. |
| ingestion | 000016_rollup_all_activity | Appends `rollup_buckets_v1.all_rows`, `all_value_count`, `all_value_sum`, `all_value_sum_sq` and `rollup_definitions_v1.all_activity_from` (owned by ingestion; ingestion README) |
| decision-engine | 000053_monitor_delivery_recovery | See below. |
| decision-engine | 000054_monitor_delivery_attention_idx | `monitor_case_deliveries_attention_idx`, built `CONCURRENTLY` (see below) |
| case-manager | 000017_monitor_signals | case type `monitor`; `monitor_case_routes`, `case_monitor_signals`, `monitor_signal_receipts`. The down migration refuses while monitor cases exist. |
| case-manager | 000018_monitor_case_reads | case-side read indexes for monitor signals (case-manager README) |

Decision-engine 000044 contains:

- `monitor_states` gains `rollup_changes_seen`, `decision_change_seen` and
  `revise_from`.
- New tables `monitor_evaluation_revisions`, `monitor_decision_count_feed`,
  `monitor_decision_count_changes`, `monitor_replay_jobs`,
  `monitor_replay_windows` and `monitor_replay_events`.
- `monitor_decision_count_cursors` gains `feed_from` and `change_seq`.
- The observation columns `revised_at` and `original_*`.
- The capture trigger on `core.decisions` and the index
  `monitor_signals_monitor_recent_idx`.

Locking: `lock_timeout` is 5s. `CREATE TRIGGER` takes SHARE ROW EXCLUSIVE
on `core.decisions` only for the DDL. The down migration drops everything it
added. `TestIntegrationMonitorHardeningMigrationRollback` covers down and
up on a database with monitors.

Decision-engine 000052 (populations) contains:

- `population: baseline_eligible` written into every stored rollup spec that
  lacks it, in `core.monitors` (every status, archived included) and
  `core.monitor_replay_jobs` (queued and running jobs re-run from their stored
  spec; finished ones are returned until they expire). Monitors saved before
  000052 read the adjusted columns, so their behaviour is unchanged. `version`
  and `updated_at` are not changed. No other table stores a spec.
  - Each table is one `UPDATE` in its own transaction. It changes no key
    column, so it takes `FOR NO KEY UPDATE` row locks that do not block the
    engine's foreign-key checks; it waits only for authoring on the same
    monitor and replay checkpoints. Size: at most 500 live monitors per tenant
    plus archived ones; replay jobs are bounded by their retention. Measured
    on 62,500 monitors (50,000 rollup, about 1 KB specs, laptop Docker
    PostgreSQL 16): 1.1 s, and 48 ms when re-run (rows that carry the key are
    skipped).
  - `request_hash` is not recomputed: retrying, with the same
    `Idempotency-Key`, a replay submitted before the upgrade (within the
    replay retention) is answered 409 `idempotency_conflict`; use a new key.
- `monitor_evaluations.outcome` accepts `skipped_population_unavailable`. The
  CHECK is replaced `NOT VALID` in a short transaction and validated in a
  second one (SHARE UPDATE EXCLUSIVE).
- Down: removes `population` where it is `baseline_eligible` (a spec without
  it is what a binary before 000052 evaluates, and a re-applied up writes it
  back). `all_activity` values are kept: older binaries ignore unknown keys in
  stored specs (only the HTTP decoder rejects them), and a re-applied up keeps
  the choice; while an older binary runs, those monitors read the adjusted
  columns, as it cannot read all-activity totals. Evaluations recorded as
  `skipped_population_unavailable` are deleted (they hold no breach, signal or
  observation; the watermark is unaffected) and the previous CHECK is
  restored. The delete scans `monitor_evaluations` under the lock of the CHECK
  change, so stop the worker before reverting.
- `TestIntegrationMonitorPopulationMigrationRollback` covers up, re-run, down
  and up again on a database with legacy, archived, explicit and
  decision-count monitors and a replay job.
- Ordering: 000052 reads no ingestion object. Databases that applied
  000053/000054 before 000052 existed (development only) must be recreated:
  golang-migrate does not apply a lower version afterwards.

Decision-engine 000053 (case delivery recovery) contains:

- `monitor_case_deliveries` gains `failure_class`, `class_failures`,
  `failing_since`, `superseded_at`, `redrive_count`, `redriven_at` and
  `redriven_by`. These are catalog-only `ADD COLUMN`s. The CHECK constraints
  are added `NOT VALID` and validated in a second transaction (SHARE UPDATE
  EXCLUSIVE).
- New table `monitor_delivery_redrives` (re-drive audit), with
  `monitor_delivery_redrives_monitor_idx`.
- A backfill of rows that were already failed. Their class comes from
  `last_error`, and they get `superseded_at` when a later event of the signal
  was delivered. It touches failed rows only and is bounded by the delivery
  retention.

000054 builds the partial index
`monitor_case_deliveries_attention_idx (tenant_id, monitor_id, created_at,
id) INCLUDE (status, failure_class) WHERE failure_class IS NOT NULL AND
status <> 'delivered' AND superseded_at IS NULL`. It is built `CONCURRENTLY`,
as a single-statement file. Apply 000053 before 000054.

The down migrations drop the index, the table and the columns. Rows keep
their status. Revert 000054 first, so the index is dropped `CONCURRENTLY`.
`TestIntegrationMonitorDeliveryRecoveryMigrationRollback` covers down, up,
re-apply and the backfill on a database with deliveries.

Decision-engine migrations read ingestion views only at run time, so they do
not depend on migration order. Without ingestion 000010, rollup revisions are
skipped, not failed. Without ingestion 000016, rollup monitors fail with a
clear error (see "Populations") instead of reading zeros. Case-route validation and case evidence read
case-manager objects at run time: `case_manager.inboxes` and `inbox_users`,
and `authorize_case_access_v1`. Before case-manager's migrations have run,
monitors with a case route cannot be saved: the request fails with 500 and
the log names the missing case-manager read contract. Case-manager's
intake does not read decision-engine tables.

### Configuration and resource budget

Worker only; set `MONITORS_ENABLED=false` to turn monitors off.

| Variable | Default | Range |
| :--- | :--- | :--- |
| `MONITOR_SCHEDULE_INTERVAL` | `30s` | `5s`–`15m` |
| `MONITOR_QUEUE_WORKERS` | `4` | `1`–`64` |
| `MONITOR_SCHEDULE_BATCH` | `200` | `1`–`1000` |
| `MONITOR_MAX_WINDOWS_PER_RUN` | `12` | `1`–`96` |
| `MONITOR_LEASE` | `10m` | `2m`–`10m`; the evaluate job times out at lease − 1m |
| `MONITOR_MAX_CATCH_UP` | `24h` | `1h`–`14d` |
| `MONITOR_SOURCE_WAIT_ALERT` | `30m` | `1m`–`24h` |
| `MONITOR_RECHECK_INTERVAL` | `1m` | `5s`–`15m` |
| `MONITOR_DECISION_COUNT_INTERVAL` | `1m` | `10s`–`15m` |
| `MONITOR_DECISION_COUNT_LAG` | `5m` | `1m`–`1h` |
| `MONITOR_DECISION_COUNT_BACKFILL` | `14d` | `0`–`100d` |
| `MONITOR_DECISION_COUNT_BATCH` / `_MAX_BATCHES` | `5000` / `20` | |
| `MONITOR_DELIVERY_INTERVAL` | `15s` | `1s`–`15m` |
| `MONITOR_DELIVERY_BATCH` / `MONITOR_DELIVERY_MAX_ATTEMPTS` | `50` / `20` | max attempts: consecutive transient failures |
| `MONITOR_DELIVERY_CONFIG_RETRY_WINDOW` | `72h` | `1h`–`7d`; automatic retries after configuration failures |
| `MONITOR_CASE_INTAKE_URL` | unset | case-manager base URL; unset is a configuration failure (retried, `case_delivery_failed` opens) |
| `MONITOR_RETENTION_INTERVAL` | `1h` | |
| `MONITOR_EVALUATION_RETENTION` / `OBSERVATION` / `DELIVERY` / `DECISION_COUNT` | `90d` / `100d` / `30d` / `100d` | observations and counts at least 85 days (baselines) |
| `MONITOR_QUEUE_NAME` / `MONITOR_MAINTENANCE_QUEUE_NAME` / `MONITOR_DELIVERY_QUEUE_NAME` / `MONITOR_REPLAY_QUEUE_NAME` | `monitors` / `monitor_maintenance` / `monitor_delivery` / `monitor_replay` | distinct |
| `MONITOR_LATE_GRACE` | `2h` | `15m`–`24h`; late-data horizon (window ends) |
| `MONITOR_ROLLUP_CHANGE_MARGIN` | `1m` | `10s`–`10m` |
| `MONITOR_MAX_REVISIONS_PER_RUN` | `4` | `0`–`96`; 0 turns revisions off |
| `MONITOR_REPLAY_QUEUE_WORKERS` | `2` | `1`–`32` |
| `MONITOR_REPLAY_MAX_ACTIVE_PER_TENANT` / `_MAX_RUNNING_PER_TENANT` | `4` / `1` | running ≤ active |
| `MONITOR_REPLAY_MAX_ATTEMPTS` | `3` | `1`–`10` |
| `MONITOR_REPLAY_RETENTION` | `24h` | `1h`–`7d` |
| `MONITOR_REPLAY_LEASE` | `5m` | `1m`–`10m`; the replay job times out at 10m and resumes from its checkpoint |

No new pool. Monitors use the worker's existing pool (`DATABASE_MAX_CONNS`).
Per worker process the peak is:

- `MONITOR_QUEUE_WORKERS` evaluation connections, each held for one short
  statement at a time;
- one maintenance connection;
- one delivery connection;
- `MONITOR_REPLAY_QUEUE_WORKERS` replay connections.

That is 8 by default, plus River's own. Count them for every worker replica
in the database-wide budget. The evaluation queue can be lowered on replicas
that should not run monitors.

### Measurements and query plans

`documentation/monitor-query-plans.txt` holds the plan of every per-window,
per-tick and per-delivery statement on a representative fixture. It also
holds the delivery-recovery statements: supersession, re-drive candidates,
lock, per-signal state and re-queue, the `case_delivery_failed`
self-resolution, and the class gauges. Each is an
index probe or range on its tenant key. Reproduce with
`TestIntegrationMonitorQueryPlans`, using `MONITOR_MEASURE=1`.

The test found three problems, all now fixed:

- **Bucket read.** The first version was flattened by the planner into a
  parallel sequential scan of the definition's buckets: 311 ms for 500 groups
  × 9 ranges. Its LATERAL now aggregates per probe and uses the primary key:
  41 ms cold. The `all_activity` variant
  (`MonitorRollupAllActivityCellsSQL`, the `all_*` columns of the same view)
  has the same plan: one `rollup_buckets_pkey` probe per (group, range),
  22,500 buffers for 500 groups × 9 ranges, as the `baseline_eligible`
  read. The definition read (with `all_activity_from`) is one
  `rollup_definitions_pkey` probe on a fixture of 5,000 definitions.
- **Due claim.** It hash-joined the state table. It now updates by `ctid`
  (TID scan).
- **Tenant signal list.** It was driven from `monitors`. It now pages
  `monitor_signals_recent_idx`, with a name lookup per row.

Measured on a laptop Docker PostgreSQL 16, so the figures are indicative:

| Run | Result |
| :--- | :--- |
| One cycle: 200 monitors × 1,000 groups (100 hourly thresholds, 50 fifteen-minute thresholds × 4 windows, 50 change points with 8-week baselines), 350 windows, 350,000 series, 4 workers | 4.2 s wall time; 5.3 s in the 000052 re-run (monitors created with the `all_activity` default) |
| Per-window time, p50 / p95 | hourly threshold 22 / 27 ms; 15-minute threshold 25 / 31 ms; change point 108 / 131 ms. 000052 re-run (`all_activity`, same machine, other load): 27 / 36, 23 / 32 and 181 / 232 ms. The plans and buffer counts of the two cell reads are the same; the difference was not isolated from machine noise. |
| Decision-count aggregation | 200,000 decisions in 0.86 s, batches of 5,000 (backfill path) |
| Decision insert with the capture trigger (2,000 single-row inserts, p50) | trigger disabled 209 µs; examined, not captured (tenant without decision counts, or created before `feed_from`) 248 µs; captured into the feed 254 µs. That is about +40 µs per insert statement. |
| One 10,000-row decision insert | trigger disabled 133 ms; not captured 131 ms; captured 146 ms (+10%) |
| Rollup change poll | nothing new: 3 buffers, 0.02 ms; after a rebuild (limit 10,000 of 1.5M changed): 165 buffers, 1.7 ms |
| Runtime gauges | 4.9 ms, every count from an index |

The trigger runs once per insert statement, not per row. It joins the
inserted rows to `monitor_decision_count_cursors`, one row per tenant that
uses decision counts. The decision path gains no other statement.

### Limitations

- **Late data.**
  - Only windows ending within `MONITOR_LATE_GRACE` are revised.
  - A rollup bucket deleted by ingestion is not seen as a change.
  - Changes consumed while a definition is not usable (during a rebuild)
    revise nothing.
  - A revision re-checks the consecutive-window rule from the recorded
    breaches but does not rewrite breach streaks (`monitor_group_states`).
  - Withdrawing a breach does not lower the signal's recorded peak.
  - A signal opened by a revision counts the windows evaluated after its run
    as normal windows. That is an approximation: no per-group row is stored
    for a normal window without an open signal.
  - An observation revised twice keeps only its first values for as-of
    reads.
  - `feed_from` assumes clock skew plus the cursor transaction stay below
    `MONITOR_DECISION_COUNT_LAG`.
- **Populations.**
  - The engine reads the definition (and its `all_activity_from`) once per
    run, then the buckets. A marker advanced by an ingestion reconcile between
    the two reads, or after a window was evaluated, is not applied to that
    window: such windows keep the values first read (a revision skips them
    rather than re-reading them as zeros).
  - Windows skipped as `skipped_population_unavailable` are not re-evaluated
    when a rebuild later clears the marker; replay them.
- **Rollup shape.** Distinct counts are possible only over groups or
  partitions, because buckets keep counts and sums. The ingestion API creates
  partitioned rollups only as profile definitions.
- **Replay.** It is bounded as above.
  - Fired-window exclusion is simulated for the replayed range. For a saved
    monitor it also uses the stored history.
  - Replay evaluates against current buckets, which may have changed since the
    live evaluation.
  - Listing jobs by `monitor_id` filters the tenant's recent jobs. They are
    bounded by the retention and the active limit, but there is no
    per-monitor index.
- **No Prometheus metrics.** See "Runtime metrics". Engine-process counters
  (as opposed to database gauges) are not exported; the worker serves no
  endpoint.
- **UI.** The frontend is built separately against the routes above.

## Aggregate Pushdown

Aggregate-heavy Marble `Aggregator(...)` rules can now be pushed down to `ingestion-service` instead of pulling record sets back into the decision engine first.

Current behavior:

- the decision engine compiles supported aggregate AST into a logical aggregate query
- `ingestion-service` executes the aggregate close to the tenant data tables
- aggregate evaluation is remote-only; disabled, unsupported, or failed pushdown returns an explicit evaluation error
- strict mode remains available, but aggregate evaluation no longer uses a local fallback path

Current configuration:

- `AGGREGATE_PUSHDOWN_MODE`
  - `enabled`
  - `disabled`
  - `strict`
- `AGGREGATE_PUSHDOWN_AGGREGATES`
  - comma-separated allow-list for remote pushdown
  - default: `count`
  - example expanded rollout: `count,sum,avg,min,max`

Current V1 pushdown scope:

- supported aggregates:
  - `count`
  - `count_distinct`
  - `sum`
  - `avg`
  - `min`
  - `max`
- supported filter grouping:
  - `List` as AND
  - nested `and`
  - nested `or`
  - nested `not`
- supported runtime values:
  - payload-derived values
  - resolved time expressions

Current explicit V1 deferrals:

- `is_empty` pushdown is deferred
- fuzzy matching pushdown is deferred
- decision-history joins are deferred
- custom-list joins are deferred
- tag/risk helper joins are deferred
- broad relationship join pushdown is deferred
- arbitrary SQL-like expression pushdown is deferred

## Workflow Examples

The service supports two workflow models:

- legacy `workflows`
- structured `workflow-rules`

They are related, but they are not the same thing.

### Legacy workflows

The legacy workflow endpoint creates outcome-driven follow-up actions for a scenario:

- `POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/workflows`

This workflow model triggers from final decision outcomes such as `approve`, `review`, `block_and_review`, or `decline`. It does not directly match rule formulas. If the workflow should depend on a specific rule hit or a payload expression, use the structured workflow-rules endpoints instead.

Current supported action types:

- `create_case`

- `add_to_case`

- `add_to_case_if_possible`
- `add_tag`
- `emit_event`

Example `create_case` workflow:

```json
{
  "name": "High amount review case",
  "description": "Create a case when the scenario outcome is review",
  "allowed_outcomes": ["review"],
  "action_type": "create_case",
  "action_config": {
    "inbox_id": "55555555-5555-4555-8555-555555555555",
    "title": "High amount transaction",
    "reason": "Transaction amount exceeded threshold",
    "source": "decision-engine"
  },
  "active": true
}
```

Example `add_tag` workflow:

```json
{
  "name": "Tag high amount decisions",
  "description": "Add a tag when the scenario outcome is review",
  "allowed_outcomes": ["review"],
  "action_type": "add_tag",
  "action_config": {
    "url": "https://automation.example.com/workflow-actions",
    "tag": "high_amount"
  },
  "active": true
}
```

Example `emit_event` workflow:

```json
{
  "name": "Emit high amount event",
  "description": "Emit an event for reviewed high amount transactions",
  "allowed_outcomes": ["review"],
  "action_type": "emit_event",
  "action_config": {
    "url": "https://automation.example.com/workflow-actions",
    "event_name": "transaction.high_amount.review",
    "severity": "medium"
  },
  "active": true
}
```

Case actions require a UUID `inbox_id` and use the configured case endpoint. The versioned [case intake contract](../case-manager-service/INTAKE_CONTRACT.md) defines create/reuse, literal titles, authoritative decision metadata, authentication, and retry deduplication. External `add_tag` and `emit_event` actions require an explicit HTTP(S) `url`; internal service credentials are not forwarded to it.

### Structured workflow-rules

Structured workflow-rules are the more detailed model:

- `POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/workflow-rules`
- `POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/workflow-rules/{ruleId}/conditions`
- `POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/workflow-rules/{ruleId}/actions`

This model lets you define:

- a workflow rule
- one or more conditions
- one or more actions

Current condition functions are:

- `always`
- `never`
- `outcome_in`
- `rule_hit`
- `payload_evaluates`

Current action types are:

- `create_case`

- `add_to_case`

- `add_to_case_if_possible`
- `add_tag`
- `emit_event`
- `set_risk_signal` (structured workflow-rules only; a local write in the decision transaction, see "Carried risk state")

If a scenario has structured workflow-rules, the runtime uses them in preference to legacy workflows for that scenario.

### How workflows relate to decisions

The decision engine flow is:

1. evaluate the scenario trigger formula
2. evaluate the scenario rules
3. sum matching rule score modifiers
4. derive the final decision outcome from the scenario thresholds
5. create workflow executions for that decision

Legacy workflows trigger from the final outcome only.

Structured workflow-rules can trigger from:

- the final outcome
- a specific rule hit
- a payload expression

### High-amount example

Suppose a scenario contains a rule:

- formula: `amount > 20000`
- score modifier: `20`

If the scenario thresholds map score `20` to outcome `review`, then:

- a legacy workflow with `allowed_outcomes: ["review"]` will run
- a structured workflow-rule can be made more specific and require either `review`, the exact rule hit, or both

#### Legacy workflow version

This is enough when the only requirement is "if the final outcome is review, do something":

```json
{
  "name": "High amount review case",
  "description": "Create a case when the scenario outcome is review",
  "allowed_outcomes": ["review"],
  "action_type": "create_case",
  "action_config": {
    "inbox_id": "55555555-5555-4555-8555-555555555555",
    "title": "High amount transaction",
    "reason": "Transaction amount exceeded threshold",
    "source": "decision-engine"
  },
  "active": true
}
```

#### Structured workflow-rule version

This is the better fit when the workflow should be tied to the high-amount rule itself.

Step 1. Create the workflow-rule shell:

```json
{
  "name": "High amount escalation",
  "fallthrough": false
}
```

What this means:

- `name` is the human-readable label for the structured automation rule
- `fallthrough` controls whether the engine should continue checking lower-priority structured workflow-rules after this one matches

`fallthrough: false` means:

- create the actions for this matched workflow-rule
- stop evaluating the remaining structured workflow-rules for the scenario

`fallthrough: true` means:

- create the actions for this matched workflow-rule
- continue evaluating the remaining structured workflow-rules for the scenario

Use `fallthrough: false` when the first matching workflow-rule should win. Use `fallthrough: true` when multiple workflow-rules should be allowed to stack.

Step 2. Add an `outcome_in` condition if the action should only happen for review outcomes:

```json
{
  "function": "outcome_in",
  "params": ["review"]
}
```

What this means:

- the structured workflow-rule should only match if the final decision outcome is `review`

This is different from checking a payload field directly. At this stage the decision engine has already evaluated the scenario rules, calculated the score, and derived the final outcome. The condition is checking that final outcome.

You can also allow multiple outcomes:

```json
{
  "function": "outcome_in",
  "params": ["review", "block_and_review"]
}
```

That means the workflow-rule can match either of those outcomes.

Step 3. Add a `rule_hit` condition tied to the amount rule id:

```json
{
  "function": "rule_hit",
  "params": {
    "rule_ids": ["high_amount_rule_id"]
  }
}
```

What this means:

- the structured workflow-rule should only match if the specific decision-engine rule identified by `high_amount_rule_id` hit during scenario evaluation

This is the main difference between structured workflow-rules and legacy workflows. Legacy workflows can only react to the final outcome. Structured workflow-rules can react to the specific reason that outcome happened.

This is useful when multiple different scenario rules could all lead to the same final outcome. For example:

- `amount > 20000` could lead to `review`
- a velocity rule could also lead to `review`

If you only want the workflow action when the high-amount rule was the cause, use `rule_hit`.

You can also list multiple rule ids:

```json
{
  "function": "rule_hit",
  "params": {
    "rule_ids": ["high_amount_rule_id", "velocity_rule_id"]
  }
}
```

That means the condition passes if any listed rule hit.

Step 4. Add the action:

```json
{
  "action_type": "create_case",
  "action_config": {
    "inbox_id": "55555555-5555-4555-8555-555555555555",
    "title": "High amount transaction",
    "reason": "Amount rule hit and outcome is review",
    "source": "decision-engine"
  }
}
```

What this means:

- if all conditions on the structured workflow-rule match, create one workflow execution with action type `create_case`
- `action_config` is the payload persisted with that workflow execution and sent to the downstream dispatcher

The currently supported action types are:

- `create_case`

- `add_to_case`

- `add_to_case_if_possible`
- `add_tag`
- `emit_event`

Example `add_tag` action:

```json
{
  "action_type": "add_tag",
  "action_config": {
    "url": "https://automation.example.com/workflow-actions",
    "tag": "high_amount"
  }
}
```

Example `emit_event` action:

```json
{
  "action_type": "emit_event",
  "action_config": {
    "url": "https://automation.example.com/workflow-actions",
    "event_name": "transaction.high_amount.review",
    "severity": "medium"
  }
}
```

### How structured conditions combine

Conditions on a structured workflow-rule combine with AND semantics.

With the example above, the structured workflow-rule only creates the case when both conditions match:

- the decision outcome is `review`
- the specific high-amount rule hit

If either condition fails, the action is not created.

### End-to-end runtime explanation

Take this evaluated payload:

```json
{
  "object_id": "txn_10001",
  "object_type": "transactions",
  "fields": {
    "object_id": "txn_10001",
    "productid": "prod_001",
    "updated_at": "2026-06-02T10:30:00Z",
    "amount": 25000,
    "merchantid": "m_12345"
  }
}
```

If the scenario contains the rule `amount > 20000` with score modifier `20`, the decision flow is:

1. the scenario evaluates the payload
2. the high-amount rule hits
3. the score increases by `20`
4. the scenario thresholds produce final outcome `review`
5. the structured workflow-rule is evaluated
6. `outcome_in(["review"])` passes
7. `rule_hit(["high_amount_rule_id"])` passes
8. the `create_case` action is turned into a workflow execution

If the final outcome is `review` but the high-amount rule did not hit, the workflow-rule does not match. If the high-amount rule hits but the final outcome is not `review`, the workflow-rule also does not match.

### Other condition possibilities

Current structured workflow-rule conditions are:

- `always`
- `never`
- `outcome_in`
- `rule_hit`
- `payload_evaluates`

`always`

```json
{
  "function": "always",
  "params": null
}
```

This always passes. Use it when you want every decision reaching that workflow-rule to create actions.

`never`

```json
{
  "function": "never",
  "params": null
}
```

This always fails. It is mostly useful for testing or temporarily disabling a workflow-rule path without deleting it.

`payload_evaluates`

```json
{
  "function": "payload_evaluates",
  "params": {
    "expression": {
      "name": "gt",
      "children": [
        {
          "name": "Payload",
          "children": [
            {
              "constant": "amount"
            }
          ]
        },
        {
          "constant": 20000
        }
      ]
    }
  }
}
```

This re-evaluates a boolean AST expression against the payload at the workflow-rule stage. In the example above it checks whether `amount > 20000`.

Use `rule_hit` when the automation must follow the exact scenario rule that matched. Use `payload_evaluates` when the automation should depend on a direct payload condition, even if that condition is not represented by a single scenario rule.

### Plain-English meaning of the example

The example structured workflow-rule says:

- create a workflow-rule called `High amount escalation`
- stop checking further structured workflow-rules after it matches
- only match if the final decision outcome is `review`
- only match if the specific high-amount scenario rule hit
- if both are true, create a case workflow action

In plain English:

`If this transaction was reviewed because the high-amount rule fired, create a case.`

### When to use which

Use legacy `workflows` when:

- outcome-based automation is enough
- one action per outcome is sufficient
- you want the simplest authoring flow

Use structured `workflow-rules` when:

- the action should depend on a specific rule hit
- the action should depend on a payload expression
- you need multiple conditions
- you need multiple actions from the same matched workflow rule

## Execution And Snoozing

The Swagger `Execution` section is about running decisioning work now, later, or in the background. It is separate from `workflow-executions`, which are the follow-up actions created after a decision already exists.

### Rule snoozes

Endpoints:

- `GET /v1/tenants/{tenantId}/scenarios/{scenarioId}/rule-snoozes`
- `POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/rule-snoozes`

Rule snoozing is a temporary suppression mechanism for scenario rules. It is used when a rule would normally hit for a specific object, but you want to mute that rule for that object until an expiry time.

The scope is exact, not broad. A snooze only applies when the evaluation uses the same `tenantId`, `scenarioId`, `object_type`, `object_id`, and a rule with the same `snooze_group_id`.

Practical example:

- a high-amount rule normally hits for transaction `txn_10001`
- you have already reviewed that case and want to suppress that rule for that transaction until tomorrow
- you create a rule snooze for the relevant `snooze_group_id`, `object_type`, and `object_id`

During decision evaluation, active snoozes are checked before rule scoring is finalized. A snoozed rule is recorded as snoozed instead of behaving like a normal hit.

In practical terms:

- the rule still appears in execution results
- its outcome becomes `snoozed`
- it no longer contributes score while the snooze is active
- the behavior ends automatically after `expires_at`

Testing pattern:

- evaluate once without a snooze and note the score
- create a rule snooze for the same object and rule group
- evaluate the same object again
- confirm the rule is now `snoozed` and the score impact is removed

### Scheduled executions

Endpoints:

- `GET /v1/tenants/{tenantId}/scenarios/{scenarioId}/scheduled-executions`
- `POST /v1/tenants/{tenantId}/scenarios/{scenarioId}/scheduled-executions`

Scheduled executions are for future runs of a scenario. You create a scheduled execution record with a `scheduled_for` time and either:

- a fixed list of evaluation items
- or no explicit items, in which case the worker can load candidate records from the trigger object type

When the scheduled time arrives, a River worker runs the scenario and updates the execution record to `completed` or `failed`.

Use scheduled executions when the scenario should run later rather than immediately at API request time.

### Async decision executions

Endpoints:

- `GET /v1/tenants/{tenantId}/async-decision-executions`
- `POST /v1/tenants/{tenantId}/async-decision-executions`

Async decision executions are queued background evaluations. Instead of evaluating records inline, the API stores a queued execution record and a River worker processes it later.

Use async decision executions when:

- you want to evaluate many items in the background
- you do not want the client request to wait for all evaluations to finish
- you want worker-driven processing rather than synchronous API evaluation

If a `scenario_id` is supplied, the async execution runs that scenario. If it is omitted, the service can evaluate all live scenarios for each item.

### Workflow executions versus execution endpoints

These are different concepts:

- `scheduled-executions` and `async-decision-executions` are about running the decision engine
- `workflow-executions` are about actions created after the decision engine has already run

Related follow-up inspection endpoints include:

- `GET /v1/tenants/{tenantId}/decisions/{decisionId}/workflow-executions`
- `GET /v1/tenants/{tenantId}/decisions/{decisionId}/screening-executions`
- `GET /v1/tenants/{tenantId}/decisions/{decisionId}/scoring-requests`

Plain-English summary:

- use `rule-snoozes` to temporarily mute rules for specific objects
- use `scheduled-executions` to run a scenario later
- use `async-decision-executions` to run decisioning in the background
- use `workflow-executions` to inspect post-decision actions
- use screening and scoring execution endpoints to inspect downstream enrichment work

## Screening Service Contract

Screening dispatch now targets:

- `POST /internal/v1/tenants/:tenantId/decision-screenings` on `screening-service`

Screening status callbacks are now received at:

- `POST /internal/screening-status-updates`

The current decision-engine screening config JSON is expected to provide enough information to build the downstream intake request. The worker supports these practical fields today:

- `queries`
  - literal array of screening queries
- `entity_type`
  - optional query type forwarded with each query
- `query_fields.name`
  - source field name from the evaluated object used to build the screening query
- `query.name`
  - literal name or source field name fallback
- `provider_config`
  - forwarded to `screening-service`
- `limit_override`
  - forwarded to `screening-service`
- `unique_counterparty_identifier`
  - forwarded as-is
- `counterparty_id_field`
  - source field name used to derive `unique_counterparty_identifier`

## Provider status callback shape

Screening executions and scoring requests can now be updated with provider-result metadata, not just a status string.

Example screening execution update:

```json
{
  "status": "completed",
  "provider_reference": "screening-job-42",
  "response_json": {
    "matches": [
      {
        "dataset": "pep",
        "score": 0.98
      }
    ],
    "provider_status": "cleared"
  },
  "last_error": ""
}
```

Example scoring request update:

```json
{
  "status": "failed",
  "provider_reference": "score-run-17",
  "response_json": {
    "provider_status": "error",
    "reason_code": "upstream_timeout"
  },
  "last_error": "provider timeout after 30s"
}
```

Persisted screening/scoring execution records now include:

- `request_json`
- `response_json`
- `provider_reference`
- `last_error`
- `created_at`
- `updated_at`
- `sent_at`
- `completed_at`
- `failed_at`

## Initial investigator review

The case workspace now uses human-authenticated owner review commands. See [the investigator review contract](../investigator/README.md) for API semantics, migration order, shared Docker build context, trusted JWT configuration, and synchronization limitations.

## Durable execution projection

Screening status now reconciles through an atomic source queue and decision-owned SQL contract. See [deployment and recovery](../screening-service/EXECUTION_PROJECTION.md) for migrations, worker operation, callback compatibility and source-managed retry behavior.

## Rule performance

Per rule: how often it executed and hit over a window, what the decisions it
hit were, and how the cases of those decisions were resolved, so rules can be
tuned on investigator outcomes. The same facts feed the AI reviewer
(`tools/adaptation-review`, evidence section `rule_outcomes`).

### Where the outcomes come from

Case-manager already records a structured closing outcome:
`case_manager.cases.outcome` is `confirmed_risk`, `false_positive`,
`valuable_alert` or `unset`. Closing (`POST .../cases/{id}/close`, bulk close)
requires a non-`unset` outcome and findings; reopening resets it to `unset`
and the case history keeps the earlier value (`outcome_updated` audit event).
Case-manager pushes every link, transfer, close and reopen per decision to
`POST /internal/case-training-state` (case-manager `TRAINING_STATE_CONTRACT.md`),
which keeps the newest state per decision in `core.case_training_states`.
Rule performance reads that decision-engine owned state. It adds no
cross-service read and no migration-time dependency on case-manager; the cost
is eventual consistency (the case-manager worker delivers within its poll
interval, 15 s by default). With `CASE_TRAINING_STATE_DECISION_ENGINE_URL`
unset no case outcomes arrive; the API then shows executions and hits with no
case outcomes (unknown, not zero).

### Read models (migration `000059_rule_performance`)

| Object | Written by | Content |
| :--- | :--- | :--- |
| `core.rule_performance_hourly` | worker job `rule_performance_rollup` | Per tenant, scenario, rule and hour: executions, hits, skipped, snoozed, and the outcomes of the decisions the rule hit. PK `(tenant_id, scenario_id, rule_id, bucket_start)`, index `(tenant_id, bucket_start)`. |
| `core.rule_performance_anomaly_hourly` | same job | Per tenant, scenario, `anomaly_score` alias, score band and hour: decisions and their outcomes. |
| `core.rule_performance_rollup_state` | same job | Per tenant: `covered_from` and the watermark `rolled_up_to`. |
| `core.case_decision_facts` | the case training-state receiver, in the transaction that applies the event | Immutable facts of a case-linked decision: scenario, creation time and outcome, `hit_rule_ids`, `anomaly_scores`. Index `(tenant_id, scenario_id, decision_created_at)`. |
| `core.rule_performance_score_band(numeric)` | migration | Bands `0_49`, `50_69`, `70_89`, `90_100`, `no_score`, shared by Go, SQL and the reviewer. |

The migration backfills `case_decision_facts` from existing
`case_training_states` rows (one statement, `statement_timeout` 5 min). All
objects are new, so lock time is catalog-only. The down migration drops them;
they are derived data (the job refolds from `RULE_PERFORMANCE_BACKFILL_DAYS`
back, and re-applying the up migration rebuilds the facts).

**Decision path cost: none.** Nothing is written in the decision transaction.
The receiver adds one `INSERT ... SELECT` (decision by primary key, hit rules
through `rule_executions_decision_idx`) per applied event of a known decision,
under the state row lock it already holds (lock order unchanged: state row,
then facts row, then exclusion row).

### Rollup job

`rule_performance_rollup` (River periodic job, own queue, one worker) runs
every `RULE_PERFORMANCE_ROLLUP_INTERVAL`. For each tenant with decisions
(recursive skip scan of `decisions_tenant_created_idx`), it folds every hour
that ended at least `RULE_PERFORMANCE_ROLLUP_LAG` ago. Each fold is one short
transaction that locks the tenant's state row, aggregates the hour's
decisions and rule executions (upsert, so a re-fold replaces), and advances
the watermark. Empty hours are skipped with one index probe. Concurrent runs
serialize on the state row; a run that finds the watermark moved leaves the
tenant. A new tenant starts `RULE_PERFORMANCE_BACKFILL_DAYS` back. Buckets
older than `RULE_PERFORMANCE_RETENTION_DAYS` are pruned in bounded batches.
No lock is held between folds or across network calls; one connection at a
time.

| Setting | Default | Range |
| :--- | :--- | :--- |
| `RULE_PERFORMANCE_ROLLUP_INTERVAL` | `1m` | `10s`–`1h` |
| `RULE_PERFORMANCE_ROLLUP_LAG` | `10m` | `1m`–`1h` |
| `RULE_PERFORMANCE_BACKFILL_DAYS` | `90` | `0`–`90` |
| `RULE_PERFORMANCE_MAX_FOLDS_PER_TENANT` | `200` | `1`–`5000` |
| `RULE_PERFORMANCE_RETENTION_DAYS` | `100` | `90`–`400` |
| `RULE_PERFORMANCE_PRUNE_BATCH` | `5000` | `1`–`100000` |
| `RULE_PERFORMANCE_QUEUE_NAME` | `rule_performance_rollup` | |

Limitation: the lag must exceed the longest time between a decision's
`created_at` (taken before rule evaluation) and its commit. A decision that
commits later than that after its hour was folded is not counted. Decision
transactions are bounded by their statement timeouts, far below the default
lag.

### Counting rule

For one rule and a window of decisions created in `[from, to)`:

- `executions`, `hits`, `skipped`, `snoozed` and `hit_decisions` sum the
  hourly buckets.
- Case outcomes use the window's case-linked decisions (a decision currently
  unlinked from every case does not count). A case's state is the newest one
  observed through any of its decisions. **Each case counts once for every
  rule that hit at least one of its decisions in the window**: a case is never
  split between rules and never counted twice for one rule, so the case counts
  of different rules overlap and do not add up to the scenario total.
  `decisions_in_cases` counts that rule's hit decisions in cases.
- `precision = confirmed_risk / (confirmed_risk + false_positive)`.
  `valuable_alert` and `closed_without_outcome` (`unset` or unknown) are shown
  but are outside the denominator. Precision is `null` unless at least 20
  resolved cases (`counting.min_resolved_for_precision`) back it
  (`precision_status`: `ok`, `insufficient_sample`, `no_resolved_cases`); the
  counts are always returned.
- Anomaly bands apply the same rule per `anomaly_score` alias and score band
  of the decision's lineage (every decision that carried the alias, hit or
  not).
- Reopening a case moves it back to `open`. The rule's earlier closure is
  not kept here; case-manager's history is authoritative.
- Rule ids are per scenario iteration: a rule's figures cover that version.
  The scenario view lists every rule that executed in the window and every
  rule of the live iteration.

Window: `window_days` 1–90 (default 30). `from` is now minus the window,
truncated to the hour; reads start at the later of `from` and the tenant's
`covered_from`, and end at the watermark `to` (so counts lag by the rollup
lag plus up to one hour). `window.complete` is false when the rollup does not
cover the whole window.

### API

| Route | Capability |
| :--- | :--- |
| `GET /v1/tenants/{tenantId}/scenarios/{scenarioId}/rule-performance?window_days=` | `scenarios:read` (route) and `decisions:read` (service) |
| `GET /v1/tenants/{tenantId}/scenarios/{scenarioId}/rule-performance/{ruleId}?window_days=` | same |

Human principals only. Schemas `RulePerformance*` and `CaseDispositionCounts`
in `internal/httpapi/openapi.yaml`. 400 `invalid_window_days`,
`invalid_scenario_id`, `invalid_rule_id`; 404 for a scenario or rule of
another tenant; 403 without `decisions:read`.

Access stance: the response contains counts only, never case or decision ids,
findings or record contents, and requires `decisions:read` because it
aggregates decisions. It does not apply case-manager inbox membership: an
analyst who may read decisions and scenarios sees how many cases of each
outcome a rule produced across all inboxes. Small counts can still be
informative (a rule with one confirmed case); deployments that treat case
outcomes as inbox-confidential should not grant `decisions:read` to such
users or should ask for a dedicated capability.

### Query plans and measurements

Recorded by `TestRulePerformanceQueryPlans` (set `RULE_PERFORMANCE_PLANS` to
an output file) in `documentation/rule-performance-query-plans.txt`.
Volume: 3 tenants, 5 scenarios × 20 rules each, 90 days of hourly buckets
(216,000 rule rows and 108,000 anomaly rows per tenant), 100,000 case-linked
decisions (about 33,000 cases) in the measured scenario, and 18,000 raw
decisions with 360,000 rule executions for the fold. Measured on a shared,
heavily loaded development machine (load average 6–8), so the timings are
indicative only:

- Fold of one hour (6,000 decisions, 120,000 rule executions): index range on
  `decisions_tenant_created_idx` plus `rule_executions_decision_idx` per
  decision; 0.2–0.4 s. A full rollup run of two hours took 0.3–0.8 s.
- Rule counts for a scenario over 90 days: primary-key range,
  10–85 ms. Rule read (one rule, 90 days, with daily series): about 80 ms
  end to end.
- Case outcomes: facts range on the index, join to `case_training_states`,
  then a sort/aggregate of (rule, case) pairs, scoped `work_mem` 32 MB. It is
  linear in the window's case-linked decisions: about 0.2 s end to end for
  7 days and 1.5–2.5 s for 90 days with 100,000 case-linked decisions in one
  scenario. If such volumes are real, the next step is a per-day case-outcome
  rollup maintained by the receiver.

## Live dashboard

The workspace dashboard shows recent decision activity for a tenant. It
reads one endpoint here, plus the existing monitor signal summary and
case-manager's `case-counts`. Each section is its own read with its own
capability (see "Why per-section endpoints" below).

### Route

| Method | Path | Capability | Principal |
| :--- | :--- | :--- | :--- |
| GET | `/v1/tenants/{tenantId}/dashboard/decision-activity?window=15m\|1h\|24h` | `decisions:read` | human user of the tenant |

The window defaults to `1h`. Any other value answers 400 `invalid_window`.
Each window has a fixed bucket count, aligned to the epoch:

| Window | Bucket | Buckets |
| :--- | :--- | :--- |
| `15m` | 1 minute | 15 |
| `1h` | 2 minutes | 30 |
| `24h` | 30 minutes | 48 |

The last bucket contains "now". The window ends at the next bucket boundary,
so the current, partial bucket is always the right-most one.

The response is OpenAPI `DashboardDecisionActivity`. It contains:

- the buckets by outcome, and outcome totals;
- the top 10 rules by hits;
- the anomaly score distribution in 10 bins of width 10, using each
  decision's highest model score;
- `last_decision_at`;
- `coverage_from` and `drained_through`, so the UI can say what the figures
  cover;
- `latency_recorded: false`.

Responses carry `Cache-Control: private, no-store`. The service answers 503
`dashboard_unavailable` when the rollup tables are absent or a read fails.
The service re-checks the principal: an API client, an anonymous caller or
another tenant's user gets 403.

### Data path: a per-minute rollup, not live scans

Migration 000058 does the following:

- A statement-level `AFTER INSERT` trigger on `core.decisions` (transition
  table) copies `(decision_id, tenant_id, scenario_id, outcome, created_at)`
  into `core.dashboard_decision_feed`. This happens in the decision's own
  transaction, so a rolled-back decision is never counted.
- The worker's River periodic job `dashboard_rollup` drains the feed into
  three per-minute tables keyed by tenant:
  - `dashboard_decision_minutes` (outcome counts);
  - `dashboard_rule_hit_minutes` (hits per scenario and stable rule key,
    from `core.rule_executions` with outcome `hit`);
  - `dashboard_anomaly_minutes` (score bins).
- Each drain claims a batch with `FOR UPDATE SKIP LOCKED` and deletes it by
  ctid. It upserts the rollups in key order, all in one statement and one
  transaction. Each decision is therefore counted exactly once, even with
  concurrent drains or a late-committing decision.
- A drain that empties the feed advances `dashboard_rollup_state.drained_through`.
- The same job prunes rollup rows older than 48 hours, in bounded batches,
  through the `bucket_start` retention indexes.

Reads aggregate at most 48 × 60 minute rows per outcome and bin. Top rules
sums the window's rule-minute rows for the tenant, takes the top 10, then
probes the primary key for each rule's latest name. All reads run in one
read-only REPEATABLE READ transaction with a 5 s statement timeout and one
batch round trip.

Why not query `core.decisions` / `core.rule_executions` directly:

- A 24-hour window at 5 decisions/s is 432,000 decision rows.
- That window also holds about 2.6 million rule-execution probes (rule
  executions carry no tenant column).
- That cost would be paid on every refresh by every open dashboard.

The monitor decision-count feed was not reused for three reasons:

- it buckets by 15 minutes;
- it exists only for tenants with a decision-count monitor;
- it carries neither rule hits nor anomaly scores.

### Why per-section endpoints

The dashboard makes three reads: decision activity, open monitor signals and
open cases. Each read:

- maps 1:1 to one capability in the router policy;
- fails on its own without blanking the other sections;
- refreshes at its own cadence.

The browser makes only the reads the role can use. A composite endpoint
would need per-section authorization and partial-failure envelopes inside
one handler, and would couple the decision engine to case-manager over the
network.

### Configuration (worker)

| Variable | Default | Bounds |
| :--- | :--- | :--- |
| `DASHBOARD_ROLLUP_INTERVAL` | `15s` | 5s–5m |
| `DASHBOARD_ROLLUP_BATCH` | 5000 | 100–20000 decisions per transaction |
| `DASHBOARD_ROLLUP_MAX_BATCHES` | 20 | 1–200 per run |
| `DASHBOARD_ROLLUP_PRUNE_BATCH` | 5000 | 100–50000 rows per delete |
| `DASHBOARD_ROLLUP_PRUNE_MAX_BATCHES` | 10 | 1–1000 per run |
| `DASHBOARD_ROLLUP_QUEUE_NAME` | `dashboard_rollup` | non-empty |

The queue has `MaxWorkers: 1` per worker process, and the periodic job is
unique per period. With the defaults, one run drains at most 100,000
decisions (about 6,700 decisions/s sustained), and each transaction holds
locks only on the rows it claims.

Connection budget: each worker process uses one extra connection for this
job while it runs.

### Measurements

These were measured with `TestIntegrationDashboardQueryPlans` on a fixture of
648,000 decisions and 3.46 million rule executions over 24 hours, across 10
tenants, on a laptop Docker container. Plans and timings are in
`documentation/dashboard-query-plans.txt`.

Requests (whole service call, 50 calls each):

| Window | p50 | p95 |
| :--- | :--- | :--- |
| 15m | 3.2 ms | 7.5 ms |
| 1h | 5.5 ms | 9.2 ms |
| 24h | 66 ms | 96 ms |

- **24h top rules, main tenant:** uses a parallel sequential scan of the
  rule-minute table, because this tenant owns 31% of it. A small tenant's
  same read uses the primary key. The scan cost scales with rule cardinality,
  not with decisions.
- **Drain:** about 6,800 decisions/s cold. Per 5,000-decision transaction,
  p50 is 0.49 s and p95 is 1.8 s. The cost is dominated by `rule_executions`
  index probes.
- **Capture trigger:** its cost on single-row decision inserts was within
  noise on this machine (p50 2.47 ms enabled vs 2.97 ms disabled; an earlier
  quieter run measured +24 µs). A 10,000-row insert took 553 ms with the
  trigger vs 579 ms without.
- **Migration locking:** the migration runs with `lock_timeout` 5s.
  `CREATE TRIGGER` takes SHARE ROW EXCLUSIVE on `core.decisions` for the DDL
  only. Every other statement creates a new table. No index is added to an
  existing table.

### Limitations

- **No backfill.** Counting starts when migration 000058 is applied
  (`coverage_from`). The UI says when a window begins before that.
- **Rollup delay.** Figures lag decisions by up to one rollup interval
  (default 15 s). The UI warns when `drained_through` is more than 2 minutes
  behind.
- **Latency is not recorded per decision.** Process-wide evaluation timings
  exist only in `/admin/runtime-metrics` (`metrics:read`). The dashboard says
  latency is not recorded rather than showing a number.
- **Renamed rules.** Rule hits are keyed by stable rule id, falling back to
  the rule id. A renamed rule shows its latest name in the window.
