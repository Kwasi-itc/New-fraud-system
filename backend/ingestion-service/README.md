# Ingestion Service

Standalone Go service for tenant-aware data ingestion, extracted from Marble's ingestion layer and aligned with the new `data-model-service`.

Current location in the workspace:

- `new/backend/ingestion-service`

This service is intended to own record intake, validation against the published data model, upsert behavior into tenant data stores, batch ingestion orchestration, and downstream event publication for monitoring workflows.

Current implementation status:

- implemented
  - service scaffold and bootstrap
  - upstream `data-model-service` contract client
  - `POST /v1/tenants/:tenantId/ingest/:objectType`
  - `PATCH /v1/tenants/:tenantId/ingest/:objectType`
  - `POST /v1/tenants/:tenantId/ingest/:objectType/batch`
  - `PATCH /v1/tenants/:tenantId/ingest/:objectType/batch`
  - `POST /v1/tenants/:tenantId/ingest/:objectType/csv`
  - `GET /v1/tenants/:tenantId/ingest/:objectType/upload-logs`
  - `GET /v1/upload-logs/:uploadLogId`
  - payload validation against the published model contract
  - patch semantics for partial updates
  - direct tenant-schema upserts
  - ingestion audit persistence
  - durable outbox event persistence
  - idempotent response replay for repeated successful requests
  - worker polling for uploaded CSV logs
  - bounded CSV retry handling with terminal failure after max attempts
- not implemented yet
  - event delivery consumers for monitoring or scoring
  - dead-letter or quarantine flow for permanently failed CSV jobs

## Purpose

### Published table contracts and cache

`DATA_MODEL_READ_MODE=sql` is the default for the API and CSV worker. Apply
data-model migration `000005_ingestion_contracts` **before** starting these
processes. Startup validates the read views and fails if they are missing.
Both services use the same logical PostgreSQL database. Metadata reads use the
primary/write pool, including for requests whose record queries use a read pool.

Each lookup reads only the requested table through the data-model-owned
`core.ingestion_contracts_v1` view. One indexed query checks the current version
and tenant status; it returns the stored JSON only on a cache miss or change.
An unknown table requires a second tenant lookup. No ingestion lookup assembles
the tenant's full model or scans schema migration history. Schema mutations
publish the compact contract and a new opaque UUID version in their transaction;
rollback also rolls back publication. Tenant status is always read live.

The per-process cache is keyed by tenant and table, bounded by
`DATA_MODEL_CACHE_MAX_ENTRIES` (128) and `DATA_MODEL_CACHE_MAX_BYTES` (16777216).
Byte accounting covers encoded payloads; decoded objects and concurrent copies
consume additional heap. Either limit set to zero disables retention. Negative
limits fail startup. Callers receive independent copies. Database errors fail
the request; there is no stale-cache or automatic HTTP fallback.

For separate database roles, grant the ingestion role `USAGE ON SCHEMA core`
and `SELECT ON core.ingestion_contracts_v1, core.ingestion_tenants_v1`, alongside
its existing ingestion/tenant-data permissions. Do not grant metadata mutation
rights. Shared development credentials do not enforce this role separation.

The contract query is one consistent database snapshot. It does not lock schema
metadata for the lifetime of ingestion; destructive schema changes still require
coordinated maintenance. Publication is synchronous work on schema edits, not
record writes. The migration backfills existing tables while blocking metadata
writes; schedule it accordingly for large installations.

### Write round trips

New full records use `INSERT ... ON CONFLICT DO NOTHING RETURNING id`, with a
following `UPDATE ... RETURNING id` only on conflict. PATCH first attempts the
update, inserting only when absent. This removes the existence pre-read and
reports exactly one creation under concurrent inserts. Existing full records
still require two statements. A concurrent deletion can return an error rather
than falsely reporting success. Audit and outbox inserts are queued in the
transaction's final pipeline, which is sent once before commit together with
the statistical writes (training exclusion check of created records, rollup
deltas, seen values); a single-record create is BEGIN, the record write, the
pipeline and COMMIT, whatever statistical definitions the table has, and a
batch of N records is N + 3 round trips instead of 2N + 3. The pipeline runs
inside the same transaction as the record and idempotency state; any failure
rolls the transaction back, and its error is returned by the transaction
manager rather than at the `RecordIngestion` call. PostgreSQL still maintains
indexes during writes.

Database-backed tests cover publication rollback, concurrent schema edits,
tenant separation, version/status revalidation, migration backfill/revert,
concurrent creates, PATCH preservation, and audit/outbox rollback. A 2,001-table
fixture checks the contract lookup's indexed query plan. These establish behavior
and query shape, not production latency: benchmark representative payloads,
indexes, concurrency, and database-wide pool budgets before claiming a speedup.
Use `CONTRACT_TEST_DATABASE_URL` pointing to a disposable localhost `contract_*`
database to run the new tests; they create and remove their own isolated databases.

### HTTP compatibility mode

Set `DATA_MODEL_READ_MODE=http` and `DATA_MODEL_SERVICE_URL` to use the existing
full-model HTTP contract. To roll back migration 000005, first switch all API and
worker processes to HTTP mode and restart them. Existing full-model HTTP
consumers retain their existing response and revision semantics.

The API and worker each keep a private, tenant-keyed LRU cache of decoded models.
Every lookup still contacts the data-model service with `If-None-Match`; a cached
model is returned only after a matching `304 Not Modified`. There is no TTL-based
reuse, stale-on-error fallback, or cross-request sharing of mutable model maps.
Dependency failures and malformed revalidation responses fail the lookup.

`DATA_MODEL_CACHE_MAX_ENTRIES` defaults to 128 and `DATA_MODEL_CACHE_MAX_BYTES`
defaults to 16777216 per process. The byte limit accounts for encoded response size;
decoded Go objects and concurrent requests consume additional memory. Setting
either limit to zero disables retention. Negative limits fail startup. Responses
larger than 32 MiB are rejected; responses larger than the cache budget are usable
but not retained. Servers without ETags remain compatible and return full models.

The data-model server validates against the full response, including writability
and enum values, rather than trusting the migration-derived revision alone.
Deploying either service first is supported. This saves response transfer and
client decoding on revalidation hits; it does **not** remove the upstream request
or model-assembly SQL. No measured latency improvement is claimed. The existing
multi-query model assembly and schema-change-versus-ingest race remain; this cache
does not provide a database snapshot or serialize ingestion with schema changes.

Configuration example: `DATA_MODEL_CACHE_MAX_ENTRIES=0` disables the cache for an
A/B comparison. Keep workload, model size, concurrency, and database state fixed;
compare completed-ingest latency, errors, bytes transferred, and process memory.

## Ingestion responsibilities

The service should manage:

- synchronous single-record ingestion
- synchronous multi-record ingestion
- partial upsert semantics
- CSV batch ingestion intake
- upload-log lifecycle
- tenant-aware payload validation using the published data model
- enum and constrained-value handling during ingestion
- idempotent upsert/write behavior into tenant data stores
- ingestion result and error reporting
- asynchronous batch job orchestration
- downstream event publication for decisioning, monitoring, and screening consumers

The service should not directly own:

- data-model metadata authoring and schema mutation
- fraud rule evaluation logic
- case management
- outbound customer webhook subscriptions and delivery

## Locked decisions

The current architecture decisions for this service are:

- `data-model-service` is the sole source of the published ingestion contract
- the published contract must be versioned with a top-level `revision_id`
- `ingestion-service` writes directly into tenant schemas managed by `data-model-service`
- monitoring and scoring should preserve Marble-compatible behavior
- monitoring and scoring handoff should be implemented through events or an outbox pattern rather than tight in-process coupling

## Why this is a separate service

Marble's current ingestion implementation is a platform boundary, not just a transaction-monitoring helper.

Today, the ingestion code:

- accepts API requests on dedicated ingestion endpoints
- validates payloads against the org data model
- writes records into the client database
- supports single, batch, and CSV workflows
- optionally triggers continuous-screening behavior
- feeds downstream fraud and scoring workflows

That makes ingestion a natural standalone service beside `data-model-service`, not a submodule of transaction monitoring.

## Marble behaviors this service should preserve

The current Marble backend exposes:

- private ingestion routes
  - `POST /ingestion/:object_type`
  - `PATCH /ingestion/:object_type`
  - `POST /ingestion/:object_type/multiple`
  - `PATCH /ingestion/:object_type/multiple`
  - `POST /ingestion/:object_type/batch`
- public ingestion routes
  - `POST /v1/ingest/:objectType`
  - `PATCH /v1/ingest/:objectType`
  - `POST /v1/ingest/:objectType/batch`
  - `PATCH /v1/ingest/:objectType/batch`

The current flow validates payloads against the data model, parses them into typed client objects, performs upsert-oriented ingestion, and optionally triggers monitoring and screening.

The current webhook subsystem is outbound delivery only. It is not the ingestion entrypoint and should remain separate.

## Proposed service boundary

- `data-model-service`
  - owns tenant registration, schema metadata, physical schema lifecycle, indexes, and published versioned model contracts
- `ingestion-service`
  - owns record intake, validation, direct tenant-schema persistence, batch processing, upload logs, and downstream ingestion events
- monitoring or decision services
  - consume ingested records or ingestion events and evaluate fraud logic

## Core capabilities for V1

- Gin HTTP API
- service-to-service auth
- read-only dependency on `data-model-service`
- version-pinned writes against published schema revisions
- PostgreSQL-backed metadata for upload logs, audits, idempotency keys, and outbox events
- tenant data writer abstraction
- synchronous ingestion endpoints
- batch ingestion endpoints
- structured validation errors
- idempotent ingestion contract
- request IDs and structured logs
- embedded OpenAPI specification
- Swagger-style docs page
- Redoc page

## Project layout

```text
new/backend/ingestion-service/
  cmd/
    server/                 HTTP service entrypoint
    worker/                 batch ingestion worker
  docs/
    README.md               docs placeholder
  internal/
    README.md               package layout placeholder
  README.md
  SETUP_AND_RUN_GUIDE.md
  INGESTION_SERVICE_EXTRACTION_DESIGN.md
  INGESTION_SERVICE_IMPLEMENTATION_BLUEPRINT.md
  IMPLEMENTATION_TODO.md
  MF_HANDOFF.md
```

## Database pool metrics

`GET /v1/admin/read-metrics` uses the configured service authentication and exposes
`read_metrics.db_pools.primary` (write/API pool), `.read` (record lookup/aggregate pool),
and `.read_uses_primary` (whether both roles share one pool). Each pool includes its
effective `max_conns`, connection counts, and acquisition/wait counters; metrics do
not expose connection URLs or credentials. The existing `read_metrics.db_pool` field
remains an alias for the **read** pool, including read-pressure calculations.

`DATABASE_MAX_CONNS` configures the primary pool. When `READ_DATABASE_URL` is nonempty,
even if it names the same database, reads use a separate pool configured by
`READ_DATABASE_MAX_CONNS`. Otherwise reads share the primary pool and its limits.
Zero/unset maxima preserve driver/connection-string defaults. When
`read_uses_primary=true`, do not add primary/read counters or budgets twice.
## High-level architecture

- `httpapi`
  - REST endpoints for ingest, batch ingest, and upload-log reads
- `service`
  - orchestration of ingest flows
- `ports`
  - interfaces to data-model reads, tenant data writes, job queue, and blob storage
- `store`
  - upload-log and batch-job persistence
- `worker`
  - CSV processing and retryable asynchronous ingestion execution

## Expected dependencies

The ingestion service should depend on:

- `data-model-service` for published versioned model contracts
- tenant data database or tenant data writer adapter for physical writes
- optional object storage for CSV artifacts
- optional queue/worker runtime for asynchronous jobs

The ingestion service should expose outputs to:

- fraud decisioning
- continuous screening
- analytics
- audit/event stream consumers

## API direction

Likely internal routes:

- `POST /v1/tenants/:tenantId/ingest/:objectType`
- `PATCH /v1/tenants/:tenantId/ingest/:objectType`
- `POST /v1/tenants/:tenantId/ingest/:objectType/batch`
- `PATCH /v1/tenants/:tenantId/ingest/:objectType/batch`
- `POST /v1/tenants/:tenantId/ingest/:objectType/csv`
- `GET /v1/tenants/:tenantId/ingest/:objectType/upload-logs`
- `GET /v1/upload-logs/:uploadLogId`

Current sync-ingest behavior:

- validates object type and fields against the published `data-model-service` contract
- requires `object_id` on both full writes and patch writes
- rejects unknown or archived fields
- rejects managed system fields other than `object_id`
- enforces required fields on full writes only
- records the `revision_id` used for validation in ingestion audit rows
- writes durable outbox rows after successful ingests

Current CSV behavior:

- accepts multipart uploads through the CSV endpoint
- stores upload-log metadata and file payload in PostgreSQL
- worker claims `uploaded` logs and transitions them through processing to completed or failed
- malformed or transient processing failures are retried up to `WORKER_MAX_ATTEMPTS`
- validation failures remain terminal immediately because replaying the same invalid rows is not useful
- parses CSV headers as field names and feeds rows through the same batch validation and write path
- CSV worker DB usage can be isolated from API traffic with:
  - `WORKER_DATABASE_URL`
  - `WORKER_DATABASE_MAX_CONNS`
  - `WORKER_DATABASE_MIN_CONNS`

Expected upstream contract from `data-model-service`:

- `GET /v1/tenants/:tenantId/data-model`
- top-level `revision_id`
- assembled tables and fields
- enum values
- tenant provisioning or active status
- physical write-safe metadata needed by ingestion

Current idempotency behavior:

- optional `Idempotency-Key` request header
- duplicate key with identical payload replays the original successful response
- duplicate key with different payload is rejected as key reuse
- replayed results include `replayed: true`

## Aggregate Query Support

`ingestion-service` now exposes a tenant-scoped aggregate endpoint used by `decision-engine-service` aggregate pushdown:

- `POST /v1/tenants/:tenantId/query/aggregate`

Current behavior:

- validates object type and field names against the published tenant model
- accepts grouped filter trees with `and`, `or`, and `not`
- translates supported predicates into parameterized SQL
- executes the aggregate inside the tenant schema and returns only the aggregate result

Current supported aggregates:

- `count`
- `count_distinct`
- `sum`
- `avg`
- `min`
- `max`

Current supported predicate operators:

- `eq`
- `neq`
- `gt`
- `gte`
- `lt`
- `lte`
- `in`
- `is_null`
- `is_not_null`
- `starts_with`
- `ends_with`

This endpoint is intended for decision-time aggregate execution, not for exposing raw SQL or arbitrary query semantics.

## Aggregate rollup registration

`POST /v1/tenants/{tenantId}/rollups` requires `ingest:write`. For the Wallet
demo's merchant count, use the existing tenant UUID and this body:

```json
{"table_name":"wallet_transactions","group_field":"merchant_id","time_field":"created_at","value_field":"object_id"}
```

The response is the definition: `201` for new or explicitly reactivated
definitions (`capturing`), `200` for an unchanged equivalent active definition,
and `409` when admitting a new or reactivated definition would exceed the
four active aggregate/profile definitions allowed per tenant table. Retrying
an active definition still returns `200` at cap. No idempotency key is needed.
`GET /v1/tenants/{tenantId}/rollups?table_name=wallet_transactions` requires
`records:read` and returns `{"definitions":[...]}`. Poll the matching
aggregate definition's `status` until `ready`; a successful POST only starts
capture. In a signed-in browser session, the respective proxy path is
`/api/ingestion/tenants/{tenantId}/rollups`.

Decision publication and preparation use `POST /internal/tenants/{tenantId}/rollups`
on ingestion, with the same body and a tenant-bound `decision-engine-service`
token scoped to `rollups:register` for audience `urn:fraud:ingestion-service`.
The internal route does not reactivate a disabled definition (`409`). Existing
installations need to refresh the generated service trust ring and reload it
before automatic registration can succeed. Backfill still runs on the existing
enabled ingestion rollup worker; registering does not enable rollup reads.

## Statistical foundations (profiles, histograms, seen values)

Migration `000005_statistical_foundations` (metadata track, additive) adds the
storage used by statistical rules. All tables live in `core_ingestion`, and
`tenant_id` leads every primary key and index. Migration
`000007_statistical_definition_views` (additive) adds the definition-level read
views and the finer value-percentile anchors described below.

### Value histograms (scheme v1)

Profile-purpose rollup definitions with an `int`/`float` value maintain daily
signed bin counts in `core_ingestion.rollup_histograms` (90-day retention).
The bin of each value is computed once by the SQL function
`core_ingestion.rollup_histogram_bin_v1` (the authoritative definition; the
Go mirror is `ingestion.HistogramBin`) and carried on the delta row, so a
histogram costs no extra ingest rows or round trips.

- log-scale bins with relative accuracy `alpha = 0.02`: `gamma = 1.02/0.98`,
  `bin = ceil(ln|v| / ln gamma) + 600`, negated for negative values, `0` for
  `|v| < 1e-9`, clamped to `+/-30000`.
- worst-case error: a percentile read from the histogram is within **2%
  relative** of the exact order statistic `x[floor(q*(n-1))]` (values below
  `1e-9` in magnitude are reported as 0). Winsorized mean is within
  `alpha * mean(|w|)` and winsorized standard deviation within
  `alpha * sqrt(sum(w^2)/(n-1))` of the exact values.
- histogram counts are raw (uncapped) so that retraction deltas cancel exactly;
  the outlier cap (`cap_quantile`, default 0.999) is applied when the profile is
  computed. Profiles also carry exact, uncapped `raw_value_mean` and
  `raw_value_variance` derived from bucket `value_sum` / `value_sum_sq`.
- changing the scheme requires a new function and view version (`_v2`).

### Definition validation contract (`cmd/definition-contract`)

The create handlers for profiles and seen-value sets validate requests with
pure functions in `internal/domain/ingestion/definition_validation.go`. The
read-only `definition-contract` command runs the same functions without HTTP
or database access. The AI Assist tenant setup worker uses it to check
proposed definitions before a person reviews them.

- **Input** (JSON on stdin): `{tenant_id, definitions, existing}`. Each
  `existing` entry has `kind` and `name`. Profiles also carry `status`,
  `table_name`, `entity_field`, `time_field`, `value_field` and
  `partition_field`, so the contract can refuse a profile with the same
  identity as an existing non-disabled profile (the store's rule).
- **Output** (JSON on stdout):
  `{model_revision, name_constraints, results: [{valid, errors, value_type}]}`.
- **Data access:** it reads only the published data model, through the signed
  data-model client.
- **Not checked:** per-table caps, peer-group (segment) profile equivalence,
  and equivalence with definitions the caller did not list. These are
  enforced only at creation.

See `backend/decision-engine-service/tools/adaptation-review/docs/AI_ASSIST_TENANT_SETUP.md`.

### Statistical definitions: idempotent creation and list pages

Idempotent creation. `POST /v1/tenants/:tenantId/profiles` and
`POST /v1/tenants/:tenantId/seen-value-sets` accept the same optional
`Idempotency-Key` header as record ingest (1-255 printable ASCII characters;
otherwise `400` `invalid_idempotency_key`). The key is claimed in the create's
own transaction under a transaction-scoped advisory lock on (tenant, endpoint,
key), so concurrent identical requests create one definition and the others
replay it. An identical retry (same parsed request body, field order and
absent-versus-null optional fields do not matter) returns `200` with the
original `201` body and `Idempotent-Replayed: true`, before validation, so a
retry still succeeds after the published model changed. A different request
under the same key returns `409` with `code: idempotency_key_reused` (the
other 409s of these endpoints carry no `code`). Keys are scoped per tenant and
endpoint and stored in `core_ingestion.definition_create_idempotency`
(migration `000013`; record-ingest keys stay in `idempotency_keys`, unchanged).
Retention is bounded: a key is honoured for 7 days
(`DefinitionIdempotencyRetention`); after that it is treated as absent, and
every claim deletes up to 100 expired keys oldest first (any tenant, `SKIP
LOCKED`), so expired keys are removed at least as fast as keys are created. A
create that fails keeps no key. Tests: `TestDefinitionCreateIdempotency`
(replay, reuse, tenant and endpoint scoping, eight concurrent identical
creates, rollback, expiry and pruning) and `TestDefinitionCreateIdempotencyHTTP`.

List pages. `GET /v1/tenants/:tenantId/profiles` (order `name`, `scope`) and
`GET /v1/tenants/:tenantId/seen-value-sets` (order `name`) are keyset
paginated: `limit` (default 500, 1-1000) and `cursor` (the previous page's
`next_cursor`, opaque); the response adds `next_cursor`, `null` on the last
page. The default page holds every definition of a tenant within the
per-table caps, so a client that ignores `next_cursor` sees the same list as
before. Pages are served by the unique `(tenant_id, name, scope)` and
`(tenant_id, name)` indexes (plans in
[`documentation/statistical-definition-query-plans.txt`](documentation/statistical-definition-query-plans.txt),
pinned by `TestStatisticalDefinitionQueryPlans`).

Name rules. `GET /v1/statistical-definitions/name-constraints` (`records:read`)
returns `{"profile": {"pattern": ...}, "seen_value_set": {"pattern": ...}}`.
The patterns come from the same validator that profile and seen-value set
creation use. Rule authoring clients read them here instead of keeping a copy.
The decision engine's `GET /v1/rule-functions` publishes only the names it
validates itself: anomaly aliases, feature sets and features.

Backfill progress. Each rollup definition (in `GET .../rollups` and in the
`rollup` of each profile) carries `backfill`: `run_id`, `started_at`,
`updated_at` (last committed chunk), `completed_at`, `rows_scanned`,
`rows_estimate` (planner estimate at the start, may be exceeded) and `chunks`;
absent before the first chunked run. See "Backfill" below.

### Entity profiles

`POST /v1/tenants/:tenantId/profiles` creates a profile (entity scope, plus a
peer-group scope when `segment_field` is given). Profiles are recomputed by the
`ProfileRefreshWorker`: entities dirtied by the applier are processed every
`PROFILE_REFRESH_INTERVAL` (default 1h) in batches of
`PROFILE_REFRESH_BATCH_SIZE` (default 200), and every profile is swept in full
once a day. Each batch reads in one short REPEATABLE READ transaction and
writes in one short transaction with keys in sorted order.
`POST /v1/tenants/:tenantId/profiles/:profileName/disable` disables a profile;
model revisions that archive or retype a referenced field disable it
automatically.

Value percentile anchors. Each profile stores `value_p01`, `value_p05`,
`value_p10`, `value_p25`, `value_p50`, `value_p75`, `value_p90`, `value_p95`
and `value_p99`, all read from the same merged histogram with the same 2%
relative error, and all winsorized at `value_cap` (an anchor whose quantile is
above `cap_quantile` equals `value_cap`). `value_min` and `value_max` are the
representatives of the lowest and highest non-empty histogram bins, so they are
within the same 2% of the exact minimum and maximum. Exact values are not
available cheaply because rollup buckets keep only counts, sums and sums of
squares. `value_max` is not winsorized, so `value_max >= value_cap`. The
anchors are non-decreasing in `q`, so a consumer can interpolate a percentile
rank between neighbours. Every anchor is NULL when the profile has no values
(`sample_count = 0`, or a `lookup_count` definition).

Migration `000007_statistical_definition_views` added every anchor except p50,
p95 and p99. Rows computed before that migration hold NULL in the new columns
until they are recomputed. A dirty entity is recomputed at the next refresh
pass (`PROFILE_REFRESH_INTERVAL`, 1h by default). Every other row is
recomputed by the daily full sweep, which runs on the first refresh pass at
least `ProfileFullSweepInterval` (24h) after the definition's previous sweep.
So every row of a `ready` definition is filled at most 24h plus one refresh
interval (25h with the defaults) after the migration, provided the rollup
worker is running. Rows of definitions that are not `ready` are not
recomputed and keep NULL; rules do not use those definitions anyway.

### Seen-value sets

`POST /v1/tenants/:tenantId/seen-value-sets` records, inside the ingest
transaction, whether an `(entity, value)` pair has been seen. Writes are
insert-if-absent; `last_seen_at` moves at most once per 24h
(`previous_last_seen_at` keeps the prior value) so repeat sightings normally
create no new row version. Times are ingestion times. Each entity is capped
(`cardinality_cap`, default 1000); an entity that exceeds it is marked
overflowed and stops receiving writes, and consumers must answer "unknown"
(NULL) for it. Rows unseen for `retention_days` are pruned by the retention
worker. Data is only complete from `coverage_start_at`.

Record markers (migration 000008). The same statement also maintains
`core_ingestion.entity_seen_value_records`: one row per (set, record) holding
the record's current `(entity, value)` pair and `sighted_at`, the ingestion
time of the write that gave the record that pair, which is the time of the
record's own sighting in `entity_seen_values`. A sighting (record insert, or an
update that changes the pair) replaces the marker. An update that gives the
record a NULL entity or value deletes it. Writes that leave the pair unchanged
do not touch it. When one transaction writes a record several times, the last
write decides. Markers are written for overflowed entities too. The retention
worker prunes markers with `sighted_at` older than `retention_days`, in the
same pass as the value rows, on the index `(tenant_id, definition_id,
sighted_at)`. Records last written before the set's `coverage_start_at` have
no marker. Records whose pair was set before migration 000008 get an
approximate marker from the marker backfill (below).

The decision engine's `is_novel` uses the marker as the trigger time when it
evaluates a record whose pair matches it, so a record's own sighting never
makes its value look seen. This holds whether the decision is requested
before the record is ingested, after it, or while it is being ingested (see
the decision-engine README). Measured cost
(`TestSeenValueRecordMarkerWriteOverhead`, opt-in with
`INGESTION_SEEN_MARKER_OVERHEAD=1`, local PostgreSQL 16, one set): about
15 µs of server time per sighting with the two 000008 indexes, about 40 µs
with the 000012 pair index added (marker table of about 580k rows), against a
median single-record ingest transaction of about 1.0-1.3 ms on the same
machine. No extra round trip is added. Storage is about 385 bytes per marker
including the three indexes: one marker per record per set.

Approximate markers (migration 000011). A marker written by ingest is exact:
`sighted_at_approximate = false`, `sighted_not_before = NULL`. The
`seen_value_marker_backfill` job writes markers for records that have a
non-NULL pair and no marker (pairs set before 000008), with
`sighted_at_approximate = true`. Their true sighting time `T` is not stored
anywhere that can be read in bounded time; it satisfies
`sighted_not_before <= T <= sighted_at`, where `sighted_at` is the record's
`updated_at` (its last write, at or after the write that set the pair) and
`sighted_not_before` is `LEAST(valid_from, updated_at)` (the record's
creation time) or NULL when the table has no `valid_from` column. A later
ingest pair change replaces an approximate marker with an exact one.

The reference interpretation is `ingestion.SeenBeforeApproximateTrigger`: for
a record evaluated with an approximate marker, a sighting of the pair in
`[sighted_at - lookback, sighted_not_before)` proves "seen" (it is before
every possible `T`, and within the lookback of `T` because
`sighted_at - lookback <= T - lookback`); anything else is undetermined
(NULL), never "unseen". With `sighted_not_before` NULL the answer is always
undetermined. The decision engine must not use `sighted_at` of an approximate
marker as an exact trigger time.

Marker backfill. The job (`SEEN_MARKER_BACKFILL_INTERVAL`, default 1m, River
priority 4, maintenance queue) visits each set whose
`marker_backfill_state` is `pending` or `running` (sets that existed when
000011 ran; sets created later are `not_needed`) in keyset order of the
record lookup key, `SEEN_MARKER_BACKFILL_BATCH_SIZE` records per batch
(default 1000). Each batch is one short transaction: it locks the set's
definition row `FOR NO KEY UPDATE SKIP LOCKED` (so concurrent runs never
share a set), reads the next records, inserts markers with
`ON CONFLICT DO NOTHING` (ingest always wins), and stores the cursor and
counters. `lock_timeout` (200 ms) bounds any wait on an ingest transaction
writing the same marker; a timeout rolls the batch back and the next run
retries it. A run stops after 2 minutes; each visit does at least one batch.
Records last written before `coverage_start_at` or older than
`retention_days` are skipped. A set disabled before completion becomes
`skipped`. Progress is in the API (`marker_backfill` on seen-value set
responses), in `seen_value_definitions_v1` (`marker_backfill_state`,
`marker_backfill_completed_at`) and in `/v1/admin/rollup-metrics`
(`pipeline.seen_marker_backfill_by_state`). Measured
(`TestSeenValueMarkerBackfillIngestImpact`, opt-in with
`INGESTION_MARKER_BACKFILL_IMPACT=1`, 200k records): the backfill ran at
about 28k records/s; single-record ingest into the same table went from p50
1.18 ms / p99 1.76 ms idle to p50 1.21 ms / p99 2.25 ms while it ran.

### Read contracts for other services

The decision engine reads these through versioned views only.

| View | One row per | Lookup |
| --- | --- | --- |
| `core_ingestion.profile_definitions_v1` (000007) | profile definition and scope (`entity`, plus `peer_group` when the profile has a segment field) | `(tenant_id, profile_name[, profile_scope])`: one probe of the unique index `profile_definitions (tenant_id, name, scope)` plus one `rollup_definitions` primary-key probe per row |
| `core_ingestion.seen_value_definitions_v1` (000007) | seen-value set | `(tenant_id, set_name)`: one probe of the unique index `seen_value_definitions (tenant_id, name)` |
| `core_ingestion.entity_profiles_v1` | (definition, entity, partition) | primary key |
| `core_ingestion.entity_seen_values_v1` | (set, entity, value) | primary key |
| `core_ingestion.entity_seen_value_entities_v1` | (set, entity) | primary key |
| `core_ingestion.entity_seen_value_records_v1` (000008; 000011 appends `sighted_at_approximate`, `sighted_not_before`, `training_excluded`) | (set, record `object_id`) | primary key `(tenant_id, definition_id, object_id)`; by pair: `entity_seen_value_records_pair_idx (tenant_id, definition_id, entity_value, seen_value, sighted_at)` (000012) |
| `core_ingestion.rollup_definitions_v1` (000009, monitors; 000016 appends `all_activity_from`) | rollup definition of any purpose and partition, with `definition_status` and the backing `profile_name`/`profile_scope` (`''` when none) | `(tenant_id, definition_id)`: primary-key probe; tenant listing by `tenant_id` |
| `core_ingestion.rollup_buckets_v1` (000009, monitors; 000010 appends `last_changed_at`; 000016 appends `all_rows`, `all_value_count`, `all_value_sum`, `all_value_sum_sq`) | bucket (definition, resolution, group, bucket start, partition) | primary-key prefix `(tenant_id, definition_id, resolution, group_value[, bucket_start])`; monitors enumerate groups with a skip scan and read one range per (group, window). Changed since X: `rollup_buckets_changed_idx (tenant_id, definition_id, resolution, last_changed_at)` |
| `core_ingestion.rollup_pending_deltas_v1` (000009, monitors; 000010 appends `captured_at`) | captured delta not yet folded into buckets | `(tenant_id, definition_id)` with `event_time <` a window end: an index prefix of `rollup_deltas`. A window is complete for monitors only when no such row exists |

The definition views show a definition as soon as it exists, even before it
has rows. A consumer can therefore tell "defined but empty" (a definition row
and no data row) from "not defined" (no definition row), and can read
definition metadata without probing the row views. Column meanings match the
row views: in `profile_definitions_v1`, `entity_field` is the rollup group
field, which is the segment field for a `peer_group` row. On that row,
`segment_field` is `''` and `entity_definition_id` names the entity-scope
definition. `last_refreshed_at` is the end of the last profile refresh pass
over the definition (NULL until the first pass after it became `ready`). The
lookup plans are pinned by `TestStatisticalDefinitionLookupQueryPlans`
(2,000 tenants with 5 profiles and 5 sets each: 6 and 3 shared buffers,
about 0.02 ms).

Versioning. Column lists and types are pinned by integration contract tests
(`statistical_integration_test.go` and
`statistical_definition_views_integration_test.go`). An incompatible change
(a rename, removal, retype, reorder or change of meaning) requires a `_v2`
view. Appending a nullable column at the end is compatible, because consumers
select named columns. Migration 000007 appended `value_p01, value_p05,
value_p10, value_p25, value_p75, value_p90, value_min, value_max` (all
`double precision`, in that order) to `entity_profiles_v1` under this rule. The
first 46 columns are unchanged. Migrations 000010 and 000011 appended, under
the same rule (all NOT NULL with defaults unless noted):
- `rollup_buckets_v1.last_changed_at timestamptz`;
- `rollup_pending_deltas_v1.captured_at timestamptz`;
- `entity_seen_value_records_v1.sighted_at_approximate boolean`,
  `.sighted_not_before timestamptz` (nullable), `.training_excluded boolean`;
- `seen_value_definitions_v1.marker_backfill_state text`,
  `.marker_backfill_completed_at timestamptz` (nullable).

Migration 000016 appended, under the same rule:
- `rollup_buckets_v1.all_rows bigint`, `.all_value_count bigint`,
  `.all_value_sum numeric`, `.all_value_sum_sq numeric` (NOT NULL, in that
  order after `last_changed_at`);
- `rollup_definitions_v1.all_activity_from timestamptz` (nullable, after
  `updated_at`).

All-activity totals for monitors (000016). For a profile-purpose definition,
`rows`, `value_count`, `value_sum` and `value_sum_sq` leave out records under
training exclusion (open cases, declines, account periods: see "Training
exclusions"); they are the profile baseline and keep that meaning. A monitor
on such a definition that only read them would lose exactly the activity it
should alert on, for example an attack whose declined decisions open cases.
The `all_*` columns are the unadjusted totals: `all_rows = rows +
excluded_rows`, and so on, where `rollup_buckets.excluded_*` is the
contribution of covered records, maintained at write time (deltas flagged
`rollup_deltas.excluded`, see "Training exclusions"). For aggregate-purpose
definitions, which never exclude, `all_*` equals the adjusted columns.
Pending deltas in `rollup_pending_deltas_v1` include excluded deltas, so the
completeness rule for windows is unchanged.

`rollup_definitions_v1.all_activity_from` says where the all-activity totals
are complete: for buckets with `bucket_start >= all_activity_from`, or for
every bucket when NULL. A monitor must not treat `all_*` of an earlier bucket
as complete.
- The migration sets it to the migration time only for profile-purpose
  definitions whose (tenant, table) already had training exclusion covers
  (one primary-key-prefix probe of `training_excluded_records` per profile
  definition): their existing buckets lack the contribution of records
  covered before the migration, whose deltas were dropped. Every other
  definition never dropped anything and stays NULL.
- Assumption: a record covered before the migration whose time field lies
  after the migration time is missing from its (future) bucket's excluded
  columns. Records are not normally future-dated.
- A new backfill run clears the marker in the transaction that clears the
  buckets, because the rebuilt buckets carry the complete excluded
  contribution.
- The reconciler compares, besides the adjusted columns (a mismatch disables
  the definition, as before), the all-activity totals of the sampled buckets
  at or after the marker. An all-activity mismatch does not disable the
  definition, because rules use the adjusted columns, which matched; it
  advances `all_activity_from` to the reconcile time (never backwards, and not
  when a backfill run started since the reconcile snapshot), logs a warning
  and counts `rollup_all_activity_mismatch_total` (process-local, in the
  worker that ran the reconcile).
- Complete history for a marked definition requires a rebuild (re-create the
  definition after a disable, or any operation that starts a backfill run).
  The definition is not `ready` while it rebuilds, so profiles and rules that
  use it fall back for that time: an operator decision, not done
  automatically.
- Rolling deployment: every ingestion replica must run a binary with 000016
  support before the all-activity totals are relied on. An older binary still
  drops the profile deltas of covered records (its statement does not set the
  flag), and those records would be missing from `all_*` without moving the
  marker. The reconciler finds such gaps only in the buckets it samples.
- Down migration: it deletes pending deltas flagged excluded before dropping
  the flag (an older applier would fold them into the adjusted columns), then
  restores the 000010 views and drops the columns. Profiles stay correct,
  because excluded deltas never touch the adjusted columns or histograms;
  only the all-activity totals are lost. Roll back consumers of the appended
  columns and the ingestion binaries first.

`last_changed_at` and all activity: the applier sets `last_changed_at` on any
change of a bucket, including a pure move between the adjusted and the
excluded columns (an exclusion applied or reversed), which leaves `all_*`
unchanged. A revision poller re-reads such a bucket and finds the same
all-activity value, which is safe.

Late data for monitors (`last_changed_at`). Every bucket write by the applier
(including a late event folded into an old bucket) and every backfill rewrite
sets `last_changed_at = now()`, the start time of the writing transaction.
Because a transaction can commit after a later-starting one, a poller must
re-read with an overlap: query `last_changed_at > previous_watermark -
margin`, where the margin exceeds the longest apply transaction (an apply
batch is well under 1s; 1 minute is a safe margin) and de-duplicate. Reference
read, pinned by `TestRollupApplyPassQueryPlans` (bitmap or index scan on
`rollup_buckets_changed_idx`, about 0.04 ms):
`SELECT ... FROM core_ingestion.rollup_buckets_v1 WHERE tenant_id = $1 AND
definition_id = $2 AND resolution = $3 AND last_changed_at > $4 ORDER BY
last_changed_at LIMIT n`. A rebuild deletes and rewrites every bucket, so all
of them appear as changed; a deleted bucket does not appear at all, so a
monitor that needs deletions must also watch `definition_status` and
`rollup_definitions_v1.updated_at`. `captured_at` on pending deltas is the
capture time (ingest transaction start); `now() - min(captured_at)` is the
applier lag of a definition.

Status and usability. Rules may use a definition only in the states below.
Data rows of other states stay readable but must not be used to answer.

| Contract | Status column | Values | Usable by rules |
| --- | --- | --- | --- |
| profiles (`profile_definitions_v1`, `entity_profiles_v1`) | `definition_status` (`rollup_definitions.status`) | `capturing` (new or re-activated, deltas buffered, buckets not built), `backfilling` (buckets being rebuilt from the tenant table), `ready` (buckets complete, applier and profile refresh running), `disabled` (capture stopped by the disable endpoint or a model revision that archives or retypes a referenced field) | only `ready` |
| seen-value sets (`seen_value_definitions_v1`, `entity_seen_values_v1`, `entity_seen_value_entities_v1`) | `definition_status` (`seen_value_definitions.status`, CHECK-constrained) | `active` (sightings recorded in the ingest transaction), `disabled` (terminal for the name, because a capture gap makes "not seen" unsound) | only `active` |

Notes on the profile states:
- Re-creating a disabled profile resets it to `capturing` and rebuilds it.
  Rows from before the disable stay in `entity_profiles_v1` with the
  non-`ready` status until the first refresh after the rebuild.
- A `ready` definition can have zero data rows: either no data yet, or every
  entity's window is empty, because rows with `row_count = 0` are deleted.
  Consumers should treat a missing row of a `ready` definition as "no
  history", not as "unknown definition".
- Even when a definition is usable, a seen-value answer can still be
  undetermined (NULL) before `coverage_start_at`, beyond `retention_days`, or
  for an overflowed entity. The reference interpretation is
  `ingestion.SeenBefore`. When the trigger time is in the past (a record
  marker, or a stored record evaluated later), `SeenValueQuery.EvaluatedAt`
  also makes a window that starts before `EvaluatedAt - retention_days`
  undetermined, because rows it needs may have been pruned since.

### Training exclusions (Phase 2D)

Migration `000006_training_exclusion_consumer` (metadata track, additive)
adds ingestion's consumer of the decision-engine read contract
`core.training_exclusions_v1`. While an active exclusion covers a record, that
record is left out of every **profile-purpose** rollup definition, and so out
of entity and peer profiles and their histograms. Aggregate-purpose rollups,
which serve rule aggregates over live data, are not affected.

How it works:

- The `training_exclusion_consume` periodic job runs on the rollups queue
  (only when `ENABLE_ROLLUP_AGGREGATES=true`). It reads the feed in
  `change_seq` order from a cursor in `core_ingestion.training_exclusion_cursors`.
  The feed is global, so the cursor is keyed by consumer name
  (`ingestion_profiles`). Rows with a NULL `change_seq` are not yet sequenced
  and are not read.
- Feed rows are level-triggered state. An active row that ingestion has not
  applied is applied. A reversed row that ingestion applied is reversed. Any
  other row is a no-op. Each feed row is processed in its own short
  transaction, and the cursor moves in that same transaction, so a crash or a
  replay never applies an effect twice. Ingestion's own record of each row is
  `training_exclusion_state`.
- `training_excluded_records` holds one cover row per (record, exclusion). A
  record is excluded while it has at least one cover. The retraction delta
  (-1 with the record's current values) is written when the first cover
  appears. The re-add delta (+1 with the record's values at that moment) is
  written when the last cover goes. Overlapping exclusions therefore retract
  once and re-add once. The deltas go into the normal `rollup_deltas` queue and
  are applied by the rollup applier. Since 000016 each retraction is written
  together with its mirror flagged `excluded` (+1 into the excluded columns),
  and each re-add with a -1 excluded mirror, in the same statement: the
  record's contribution moves between the profile baseline and the bucket's
  `excluded_*` columns, and the all-activity total does not change. The
  mirrors are not urgent and carry no histogram bin.
- `record` scope covers one record. If the record does not exist yet, the
  cover is still written, and the record is excluded when it is ingested.
- `entity_period` scope covers records with `entity_field = entity_value` and
  `period_start <= time_field < period_end`. The entity column is compared as
  text. Existing records are covered in background batches; this is called
  expansion, and the state stays `expanding` until it completes. Records
  created after the period started are covered at ingest time. A period whose
  entity or time field is missing from the table, whose time field is not a
  timestamp, or whose table is not in the data model is stored as `invalid`
  with a reason, and covers nothing.
- Ingest path:
  - for tables with profile-purpose definitions, a profile delta for a
    covered record is written flagged `excluded` (and without its histogram
    bin) by the same `INSERT` that writes the deltas, using the same probe of
    the covers primary key, once per delta. Before 000016 the delta was
    dropped;
  - for tables with profile-purpose definitions or an active seen-value set,
    a created record is matched against active periods and covered in the
    same transaction (seen-value tables since 000011, so that
    `training_excluded` on markers is complete). Since 000017 this is one
    call of `core_ingestion.training_exclusion_cover_created` per table,
    sent in the transaction's final pipeline before the delta insert, whose
    cover probe therefore sees the new covers. The function evaluates the
    same predicate as the consumer's expansion
    (`TestTrainingExclusionCoverFunctionMatchesExpansion` pins the two);
    `training_exclusion_capture_periods` stays for binaries from before
    000017 during a rolling deployment.
  An update to an excluded record writes only flagged profile deltas
  (-old/+new in the excluded columns), so the profile baseline is unchanged
  while the all-activity totals follow the record's current values. When the
  exclusion is reversed, the record is re-added with its values at that time.
- Baseline versus all activity: profiles, peer profiles and histograms are
  computed from the adjusted columns and histograms only, which never contain
  covered records. The applier folds excluded deltas into `excluded_*` only,
  never into histograms, and does not mark profile entities dirty for them.
  Excluded deltas exist only for profile-purpose definitions (asserted where
  deltas are built and by the applier); the exact Aggregator path, which sums
  pending deltas of aggregate-purpose definitions, relies on this. Monitors
  read the sum of both (`rollup_buckets_v1.all_*`, see "Read contracts for
  other services").
- Backfill and reconciliation split the records of profile definitions by
  cover (a rebuild writes covered records into `excluded_*`; histograms keep
  the anti-join), so a rebuild matches the incremental state in every column. The backfill of a
  new profile definition re-queues expansion of the table's active periods
  after its capture barrier. This covers records created while the table had
  no profile definition, because the ingest-time period check is skipped for
  such tables.

Concurrency. A per-table advisory lock
(`core_ingestion.training_exclusion_table_lock_key`) orders "a record is
created" against consumer decisions that depend on a record not existing yet:
- a record exclusion of an absent record;
- the start of a period;
- the cut of a period reversal.
Ingest takes the lock shared, once per table per transaction, through the
VOLATILE function `training_exclusion_cover_created` (000017; before it
`training_exclusion_capture_periods`), which re-reads active periods after the
lock is granted. The consumer takes it exclusive, and only
in transactions that hold no tenant row locks.

The lock order is the same everywhere: tenant row locks, then the advisory
lock. Batches of several records lock rows with `NOWAIT`. On conflict they
fall back to one record per transaction. State rows are locked
`FOR NO KEY UPDATE` so that ingest's foreign-key checks on new covers never
wait for the consumer. One consumer-wide transaction-level advisory lock
serializes consumer replicas. A `lock_timeout` (5s) defers contended work to
the next run; no lock is ever held across a network call. Concurrency against
live ingest is covered by an integration test.

Expansion cost. Expansion uses the cheapest safe mode for the table:
- `indexed`: if an index leads with the entity column, and that column is
  text-like, batches are a keyset over `(time_field, lookup)` within the
  period. This uses an index scan (about 0.07 ms per 56-row batch on a
  200k-row table).
- `chunked`: otherwise, the lookup-field unique index is walked in bounded
  chunks of `TRAINING_EXCLUSION_CHUNK_SCAN_ROWS`, and each chunk is filtered.
  The total cost is O(table rows), spread over many short transactions, and it
  is logged. Tenants that want fast period expansion should index the entity
  field.
There are no unbounded scans in either mode. Each run processes at most
`TRAINING_EXCLUSION_MAX_BATCHES_PER_RUN` batches.

Hot-path overhead. The opt-in matrix test
`TestStatisticalIngestOverheadMatrix` (`INGESTION_INGEST_OVERHEAD=1`; knobs
are documented at the top of the test file) ingests into five identical
200,000-row tables:
- (a) no statistical feature;
- (b) an entity+peer profile with two rollup definitions;
- (c) b plus a seen-value set;
- (d) c plus 250 exclusions that were applied and then reversed;
- (e) c plus 50 active period exclusions and 50,000 covers.

It measures creates, patches and 100-record batches at 1, 8 and 32 clients,
with variants interleaved and rotated in every round. `OVERHEAD_DIAG=1`
counts round trips per request and reads `pg_stat_statements` and WAL per
request. Findings for the write path before the change below:
- A create made 4 round trips in (a) and 8 in (e): the exclusion period
  check, the match, the cover insert, the delta insert and the seen-value
  upsert each waited for the previous statement.
- PostgreSQL re-planned the array-bound derived statements on every
  execution, because a custom plan sized to the actual arrays always looks
  cheaper than the generic plan. The seen-value upsert alone spent about
  120-190 µs per request in planning, more than its execution time.
- At 8 and 32 clients, sampled wait events are dominated by WAL flush at
  commit (`LWLock:WALWrite`, `IO:WALSync`). The derived writes roughly
  triple WAL per request (about 11 KB in (a) to about 29 KB in (c) after a
  checkpoint, full-page images included). Lock waits on the advisory lock
  and MultiXact waits were not observed.

The ingest transaction now sends one final pipeline before commit. It holds
the audit and outbox rows, the exclusion check of created records (one call
of `training_exclusion_cover_created` per table, migration 000017), the
delta insert and the seen-value upsert. The derived statements run under
`SET LOCAL plan_cache_mode = force_generic_plan`, which uses the same index
paths (see `documentation/statistical-definition-query-plans.txt`). A
create or patch is 4 round trips in every configuration, and a 100-record
batch is 104 round trips instead of 203-208. Planning time of the derived
statements is zero after the first execution on a connection. The cover
function costs about 12-24 µs of server time on a table without active
periods. With 50 active periods it costs about 140-190 µs, because its
dynamic statement is planned on each call; this applies only to tables that
have active periods.

Measured p50 ratio of (e) to (a), single-record creates, before and after
the change, run back to back on the same data. These come from local Docker
on a laptop shared with other heavy workloads, so they are indicative only;
absolute latencies varied about threefold between sessions, and only the
ratios are comparable:

| Clients | Before | After |
| --- | --- | --- |
| 1 | 1.75 (2.56 in a quieter session) | 1.12 |
| 8 | 2.87 | 1.52 |
| 32 | 3.69 (throughput 0.28 of (a)) | 1.39 (throughput 0.66 of (a)) |

Patches improved at 1 and 8 clients (2.62 to 1.24 and 1.87 to 1.22). At 32
clients they did not improve (2.17 before, 2.60 after, within the noise of
these runs), because commit WAL flush dominates there. The remaining
overhead is server work that does not depend on round trips: the seen-value
upsert and markers, delta and cover index maintenance, and the extra WAL
they write. A profiled table therefore remains well above a 20% slowdown at
p50 against a table without statistical features.

All-activity change (000016), measured by the same opt-in test
(`TestTrainingExclusionCaptureOverhead`, `INGESTION_EXCLUSION_OVERHEAD=1`):
single-record ingest transactions on a table with an entity+peer profile and
an aggregate rollup (2,000 records, about 6,000 covers), 1,000 transactions per
variant, variants interleaved in two rounds on the same data, three runs, the
pre-000016 capture statement kept in the test for comparison. Local Docker
PostgreSQL 16 on a laptop shared with other workloads, one client; numbers
are p50 (p99) and the first pass over a record set, which pays a cold-page
cost in both variants, is left out:

| Operation | pre-000016 | 000016 |
| --- | --- | --- |
| Create in a profiled table (not covered) | 960-1,006 µs (1.3-2.2 ms) | 974-995 µs (1.4-2.5 ms) |
| Patch, record not covered | 507-581 µs (0.7-1.6 ms) | 551-572 µs (1.0-1.8 ms) |
| Patch, record covered | 540-565 µs (0.8-1.1 ms) | 557-589 µs (0.8-1.8 ms) |

The uncovered paths run the same probe as before and differ by run-to-run
noise (within about ±5% at p50; p99 varies by more than that between runs of
the same variant). A covered record now writes its flagged deltas (two per
profile definition for a patch) instead of none: about +2-7% at p50. The
statement keeps one covers primary-key probe per profile delta (the lateral
subquery is fenced with `OFFSET 0`; without it the planner evaluated the
probe twice, `TestTrainingExclusionQueryPlans`). This test compares only
the capture statement. It does not measure the full cost of statistical
features per transaction; see the matrix test above.

Applier cost: a batch whose buckets receive any excluded change uses the
upsert with the four excluded columns, about 9-13% slower at p50 than the
baseline-only upsert for 5,000 buckets (`TestRollupBucketUpsertAllActivityCost`,
opt-in: 42-74 ms versus 47-83 ms across four runs). Batches without excluded
changes (every aggregate-purpose batch, and profile batches without covered
records) keep the baseline-only statement. Plans of the changed statements
(ingest insert, drain, upsert, profile chunk query) are in
`documentation/statistical-definition-query-plans.txt`.

Tables with neither profile definitions nor active seen-value sets pay
nothing. For a table with a seen-value set, the exclusion check of created
records shares the final pipeline with the seen-value upsert. It adds no round
trip.

Seen-value sets and exclusions. Sightings are not removed by exclusions:
`entity_seen_values` keeps no per-record provenance, so a removal could not be
reversed exactly (first sighting time and the 24h `last_seen_at` throttling
cannot be restored). Instead, since 000011 `entity_seen_value_records_v1`
reports `training_excluded` for each marker (read-time primary-key probe of
the covers). This supports exactly one sound question:

- Sound: "a record other than the one evaluated, not excluded from training,
  sighted this pair before T" (true means seen by a non-excluded record). The
  reference probe is
  `SELECT EXISTS (SELECT 1 FROM core_ingestion.entity_seen_value_records_v1
  WHERE tenant_id = $1 AND set_name = $2 AND entity_value = $3 AND seen_value
  = $4 AND object_id <> $5 AND sighted_at < $6 AND NOT training_excluded)`,
  pinned by `TestSeenValueMarkersTrainingExcludedFlag` (pair index plus one
  covers primary-key probe per candidate, about 0.04 ms at 200k markers and
  50k covers).
- Not sound, and not offered: "only excluded records sighted this pair, so it
  is unseen". Markers hold only each record's current pair (a pair a record
  held earlier leaves no marker), records written before 000008 have only
  approximate markers and those before coverage none, and markers and value
  rows are pruned on different clocks. A false probe therefore means "no
  non-excluded proof in the markers", and the value rows' answer
  (`ingestion.SeenBefore`) still applies.
- Approximate markers: their `sighted_at` is an upper bound. In the probe
  above, a candidate with `sighted_at_approximate` may have been sighted
  earlier than `sighted_at`; a true answer stays sound only when the
  candidate's own `sighted_at < T` holds, which the probe requires.

Known limits:
- Coverage is decided when a record is created or expanded. A later patch that
  moves a record into or out of a period's entity or time range does not change
  its coverage.
- Periods on a table that is missing from the data model are `invalid`. A
  record exclusion on such a table records its cover and retracts nothing. A
  data model fetch error stops the run, and the run is retried at the next
  interval. The cursor does not move past the failing row.
- The down migration drops the state but does not re-add retracted records.
  Rebuild the affected profiles (backfill) after a down migration.
- A backfill chunk's cover lookup is cost-based: per-record primary-key probes,
  or one hash of the table's covers per chunk statement when the planner finds
  that cheaper (as in the documented plan: 5,000 records against 28,572
  covers, about 3 ms of an 8 ms chunk statement). The histogram anti-join,
  unchanged by 000016, is planned the same way.
- End-to-end lag (exclusion created to profile corrected). Before this
  change it was decision-engine sequencer (about 10s) +
  `TRAINING_EXCLUSION_CONSUME_INTERVAL` (30s) + `ROLLUP_APPLY_INTERVAL` (15s)
  + `PROFILE_REFRESH_INTERVAL` (1h); the hourly refresh dominated. Now the
  consumer's retraction and re-add deltas are `urgent`; the applier carries
  the flag to `profile_dirty_entities.urgent`, and after a run that retracted
  or re-added records the consumer enqueues `profile_refresh_urgent` (unique
  per second), which applies the definitions with urgent deltas and
  recomputes only the urgent entities (partial indexes; an idle run is two
  empty index probes, about 0.6 ms). Lag is now about sequencer (10s) +
  consumer interval (default 5s) + seconds of processing, with the
  `PROFILE_URGENT_REFRESH_INTERVAL` (10s) periodic run as a fallback.
  `TestTrainingExclusionReachesProfilesWithoutHourlyRefresh` shows the profile
  unchanged after consumer and applier on the old path, and corrected by the
  urgent path in about 30 ms of processing.
- Covers are maintained for record exclusions even in tenants with no
  profiles. They are small, and they make a profile created later correct.

For the trainer: the trainer should read exclusions from the decision
engine's `core.training_exclusions_v1`, not from ingestion's covers table.
`training_excluded_records` is ingestion-internal and is not a contract.

Settings (validated at startup):
- `TRAINING_EXCLUSION_CONSUME_INTERVAL` (5s, at least 1s; was 30s. An idle
  run is one cursor read and one feed probe)
- `TRAINING_EXCLUSION_FEED_BATCH_SIZE` (500, 1-10000)
- `TRAINING_EXCLUSION_EXPANSION_BATCH_SIZE` (500, 1-5000)
- `TRAINING_EXCLUSION_CHUNK_SCAN_ROWS` (10000, 100-1000000)
- `TRAINING_EXCLUSION_MAX_BATCHES_PER_RUN` (200, 1-100000)

The consumer holds at most one pooled connection at a time. If
`core.training_exclusions_v1` is missing (decision-engine migration `000036`
is not applied), each run fails with a clear error and changes nothing.

### Rollup worker settings

Registered in `cmd/worker` only when `ENABLE_ROLLUP_AGGREGATES=true`, on their
own River queue:

- `ROLLUP_QUEUE_NAME` (default `rollups`), `ROLLUP_QUEUE_WORKERS` (default 1):
  backfill, reconcile, retention, hourly profile refresh, exclusion consumer,
  marker backfill
- `ROLLUP_APPLY_QUEUE_NAME` (default `rollup_apply`, must differ from
  `ROLLUP_QUEUE_NAME`), `ROLLUP_APPLY_QUEUE_WORKERS` (default 1): delta apply
  passes and the urgent profile refresh, so a long backfill or refresh never
  delays applying
- `ROLLUP_APPLY_INTERVAL` (5s; was 15s), `ROLLUP_BACKFILL_SCAN_INTERVAL` (30s),
  `ROLLUP_RECONCILE_INTERVAL` (1h), `ROLLUP_RETENTION_INTERVAL` (24h),
  `PROFILE_REFRESH_INTERVAL` (1h), `PROFILE_URGENT_REFRESH_INTERVAL` (10s),
  `SEEN_MARKER_BACKFILL_INTERVAL` (1m)
- `ROLLUP_RECONCILE_SAMPLE_LIMIT` (50), `PROFILE_REFRESH_BATCH_SIZE` (200, max 5000),
  `SEEN_MARKER_BACKFILL_BATCH_SIZE` (1000, 100-10000)

Connection budget: each rollup worker holds at most one pooled connection at a
time, except a backfill pass, which also holds one dedicated connection for its
session advisory lock (a chunk uses one more connection; the previous
snapshot-plus-batch-writer design used two). Size `WORKER_DATABASE_MAX_CONNS` to at least
`3 + ROLLUP_QUEUE_WORKERS + ROLLUP_APPLY_QUEUE_WORKERS` (the worker logs a
warning otherwise; the apply queue adds one connection per apply worker, so
the default minimum is 5 instead of 4) and count every worker replica against
the shared database's connection budget. Beyond that, reserve one connection
for River's LISTEN connection and one or two for River maintenance on the
replica that leads `ingestion_queue`.

Apply passes. Each pass lists the `ready` definitions that have pending deltas
(one index probe per ready definition) and applies them round-robin, one
batch per definition per round, until drained or a 2-minute budget is spent.
Each batch is one short transaction that takes
`pg_try_advisory_xact_lock` on the definition (concurrent passes on several
workers or replicas partition definitions instead of contending on bucket
rows; a held definition is skipped), claims up to 5000 deltas
`FOR UPDATE SKIP LOCKED` (never waits on ingest), and advances a keyset over
the delta id within the pass. The claim deletes by ctid
(`DELETE ... WHERE ctid = ANY (ARRAY(SELECT ctid ... ORDER BY id LIMIT n FOR
UPDATE SKIP LOCKED))`): the earlier `id IN (SELECT ...)` form was planned as a
nested-loop semi join re-running the locking subquery per row whenever the
tenant was missing from the statistics (any new tenant), and in
`TestRollupApplyLagUnderIngestLoad` (opt-in, `INGESTION_ROLLUP_LAG_BENCH=1`;
16 concurrent senders, 96k records, one profile and one seen set, local
Docker PostgreSQL 16) no delta was applied while one DELETE ran for over five
minutes. A first ctid form that kept tenant/definition predicates on the outer
DELETE still degraded to an index scan filtered by ctid (202 ms per 5000
deltas at a 20k backlog); the final form is a Tid Scan (4.2 ms),
pinned by `TestRollupDeltaDrainPlanIgnoresStaleStatistics`. After the fix
the same bench drains about 16-19k deltas/s per definition (batch p50 265-320
ms; about 70% of a batch is the bucket upsert of ~14.6k rows, the
`last_changed_at` index adds no measurable cost), against an ingest rate of
17-19k rows/s; the backlog left at the end of ingest drained in 3.5 s (1s
tick) or 9.9 s (5s tick, first pass after ingest ended). One definition is
applied by one transaction at a time, so a single definition's apply rate is
bounded by that serial rate.

Backfill. A definition's backfill (new or re-activated definitions, and
rebuilds) is resumable and chunked (`internal/store/postgres/rollup_backfill.go`,
migrations `000014` and `000015`). A run starts by resetting the definition to
`capturing` with a new `backfill_run_id`, waiting out the definition-cache TTL
and the transactions that started before it, and then, in one transaction,
switching to `backfilling`, clearing the buckets and histograms, recording the
start snapshot S0 and deleting the pending deltas S0 already reflects. It then
reads the tenant table in chunks of `DefaultRollupBackfillChunkRows` (5,000)
records in record-lookup-key order; each chunk is one short REPEATABLE READ
transaction that locks the definition row (the fence), reads the next keys
after `backfill_cursor` (an index-only scan of the lookup key's unique
index), adds the chunk's per-resolution buckets and histogram bins, records the
chunk's upper key and snapshot in `rollup_backfill_chunks`, and advances the
cursor and counters. Every statement of a chunk is capped at 2 minutes. An
interruption loses at most the uncommitted chunk: the next pass resumes the
same run from the cursor.

Live-ingest reconciliation. The applier stays paused while the definition is
not `ready`, so deltas captured during the run wait. Every delta now records
its source record (`rollup_deltas.source_object_id`, written by ingest capture
and by the training exclusion consumer). When the scan is complete, one
transaction deletes each pending delta whose transaction is visible in the
snapshot of the chunk that read its record (the chunk with the smallest upper
key at or above the record's key; one primary-key probe per delta), drops the
run's chunk rows and makes the definition `ready`; the applier then applies
the remaining deltas. A delta is visible in that snapshot exactly when the
chunk read the record's state including it, so nothing is counted twice or
lost: a record created or updated after its chunk was read keeps its delta;
a record beyond the last chunk was read by no chunk and keeps its delta; an
update that moves a record between groups emits two deltas of the same record,
judged against the same snapshot. Excluded deltas (000016) need nothing
extra: a chunk reads a record and its covers in one snapshot, so it puts the
record in the adjusted or the excluded columns exactly as the deltas visible
in that snapshot left it, and the exclusion consumer writes each retraction or
re-add with its excluded mirror in one statement (both visible or neither).
A new run also clears `all_activity_from` in its step-3 transaction. A pending delta without a source record
(written by an ingestion binary older than migration `000014` during a rolling
deployment) cannot be attributed, so the run resets itself and starts again
(`ErrRollupBackfillRestarted`, logged as a warning); upgrade every ingestion
replica before relying on chunked backfills. Tests:
`TestRollupBackfillChunkedResumeParity` (interrupted after four chunks and
once inside a chunk before its commit, resumed while records are created and
updated on both sides of the cursor, between chunks and concurrently; buckets
and histograms equal a from-scratch rebuild exactly, including the excluded
columns of records covered by training exclusions, for an aggregate and a
profile definition; another tenant untouched),
`TestRollupAllActivityChunkedBackfillWithExclusionChanges` (exclusions applied
and reversed by the consumer and covered records patched between the chunks
of an interrupted and resumed run) and
`TestRollupBackfillConcurrentExecutorsAndRestart` (two executors advancing one
run concurrently; restart on an unattributed delta; a superseded run stops).
Disabling the reconciliation or deleting every pending delta makes the parity
test fail (checked by mutation), as does folding excluded deltas into the
adjusted columns.

Rescue and timeouts. Every River client of this service is built by
`riverjobs.NewClient`, which sets `RescueStuckJobsAfter` to 90 minutes and
refuses a configuration below the longest worker timeout plus a 15-minute
margin. Worker timeouts are registered in one table
(`internal/riverjobs/worker_timeouts.go`), and
`TestWorkerTimeoutsBelowRescueThreshold` fails if a worker is missing from it,
disagrees with it, or exceeds the threshold. A backfill pass starts no new
chunk after 5 minutes and the next pass resumes from the last committed chunk,
so the backfill worker's timeout is now 30 minutes (it was 1 hour, because a
single definition's backfill could not be split). A second execution is
harmless: each run stamps `rollup_definitions.backfill_run_id` and every write
of the run checks the stamp and the expected status in the same transaction,
so an overtaken run stops with `ErrRollupBackfillSuperseded` and a definition
disabled during a backfill is not flipped back to `ready`
(`TestRollupBackfillFencing`); two executors of the same run serialise on the
definition row, and the later one stops with `ErrRollupBackfillBusy`.

Metrics. There is no Prometheus facility in this service, and none was added.
`GET /v1/admin/rollup-metrics` (capability `metrics:read`) returns the
serving process's counters plus a database-backed `pipeline` object: per
definition (oldest first, at most 100) the pending delta count (counted up to
10,000, `pending_deltas_capped` beyond) and the age of the oldest pending
delta; the largest such age; dirty and urgent-dirty profile entities (counted
up to 10,000); and seen-value sets by marker backfill state. The read is
bounded: one oldest-delta probe and one capped index-only count per
definition, with `enable_seqscan`/`enable_bitmapscan`/`jit` off for that
read-only transaction so the counts cannot become whole-backlog scans (about
9 ms in `TestRollupPipelineMetrics`). `rollup_pending_deltas` is now counted
up to 1,000,000 (`rollup_pending_deltas_capped`). A failed database read now
returns 503 instead of zeros.

### River queue schema

River tables live in the service-owned `ingestion_queue` schema (`internal/riverjobs.Schema`) inside the shared database, not in the default `public` schema. River elects one leader per schema, and the leader enqueues only its own client's periodic jobs and rescues only the job kinds it knows. A dedicated schema therefore keeps this service's maintenance independent of other services' workers. `migrate up` creates the schema, applies River's migrations to it and moves this service's not-yet-finalised jobs out of the legacy `public.river_job`. It is idempotent; re-run it after old binaries stop. `migrate down` never touches River tables. Create every River client with `riverjobs.NewClient`; a test enforces this. Before this change, rollup, profile-refresh and training-exclusion periodic jobs never ran whenever another service's worker led the shared default schema. Rollout, cut-over, side-by-side behaviour and the legacy-table removal policy: [`../RIVER_QUEUE_MIGRATION_PLAN.md`](../RIVER_QUEUE_MIGRATION_PLAN.md#per-service-river-schemas).

## Resource isolation knobs

The service now supports separate database pools for the main synchronous write API, decision-time read/aggregate traffic, and the async CSV worker.

Useful environment variables:

- `DATABASE_URL`
  - primary database URL used by the HTTP API write path
- `DATABASE_MAX_CONNS`
  - optional max connections for the HTTP API write pool
- `DATABASE_MIN_CONNS`
  - optional min connections for the HTTP API write pool
- `READ_DATABASE_URL`
  - optional dedicated database URL for record reads and aggregate queries
  - if set, a separate read pool is created even when it points to the same database as `DATABASE_URL`
- `READ_DATABASE_MAX_CONNS`
  - optional max connections for the read/aggregate pool
- `READ_DATABASE_MIN_CONNS`
  - optional min connections for the read/aggregate pool
- `WORKER_DATABASE_URL`
  - optional dedicated database URL for the CSV worker
  - defaults to `DATABASE_URL`
- `WORKER_DATABASE_MAX_CONNS`
  - optional max connections for the CSV worker pool
  - defaults to `4`
- `WORKER_DATABASE_MIN_CONNS`
  - optional min connections for the CSV worker pool

Recommended production posture:

- keep synchronous writes on `DATABASE_URL`
- set `READ_DATABASE_URL` for decision-time reads and aggregates
- cap the worker pool with `WORKER_DATABASE_MAX_CONNS` so CSV backfills cannot exhaust the primary write pool

## API docs

The service exposes:

- raw OpenAPI spec: `GET /openapi.yaml`
- Swagger UI page: `GET /docs`
- Redoc page: `GET /redoc`

## Key docs

- [INGESTION_SERVICE_EXTRACTION_DESIGN.md](./INGESTION_SERVICE_EXTRACTION_DESIGN.md)
- [INGESTION_SERVICE_IMPLEMENTATION_BLUEPRINT.md](./INGESTION_SERVICE_IMPLEMENTATION_BLUEPRINT.md)
- [IMPLEMENTATION_TODO.md](./IMPLEMENTATION_TODO.md)
- [SETUP_AND_RUN_GUIDE.md](./SETUP_AND_RUN_GUIDE.md)
