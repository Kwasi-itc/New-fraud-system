# River Queue Migration Plan

## Goal

Replace the service-owned polling queue implementations in `new/backend` with River where it gives us a clear operational win:

- standard job lifecycle handling
- built-in retry behavior
- stronger worker management
- less duplicated queue code across services

This is not a blind one-for-one replacement. Some current flows are closer to a job queue, while others are really state machines with API-visible records. We should keep the caller-facing API contracts stable and change the execution engine underneath.

## Current state

This section originally described the pre-migration baseline. The current working tree uses River in the decision, data-model and screening workers; deployment must still be verified independently.

Case-management Phase 4 uses River 0.26 for periodic maintenance in the case-owned `case_queue` schema, within the same logical PostgreSQL database. The separate schema isolates periodic scheduler leadership because other services do not register case maintenance jobs. `case-manager-migrate up` applies these River migrations; case rollback does not drop another service's River schema. Snooze expiry, automatic assignment and abandoned-upload cleanup reconcile durable case state. Outbound delivery retains the case outbox's leases, attempt tokens, backoff and stable delivery IDs; River schedules the work, while investigation history and delivery state remain separate. Real PostgreSQL/River/HTTP tests verify this implementation, including recurring execution. See `case-manager-service/INVESTIGATOR_CONTRACT.md` for configuration and recovery.

Every other River-using service now follows the same pattern; see [Per-service River schemas](#per-service-river-schemas).

## Per-service River schemas

### Why

River elects one leader per schema. Only the leader runs the queue maintainer: the periodic-job enqueuer, rescuer, scheduler, job/queue cleaners and reindexer. The periodic-job enqueuer inserts only the periodic jobs configured on the leader's own client. The rescuer retries stuck jobs only for kinds that have a worker registered on that client and discards all other kinds (`internal/maintenance/job_rescuer.go`: "Attempted to rescue unhandled job kind, discarding"). Before this change, the ingestion, data-model, decision-engine and screening workers all used the default schema (`public.river_*`) and contended for one leadership. The services that lost the election never had their periodic jobs enqueued. This stopped ingestion's rollup apply, backfill, reconcile, retention, profile refresh and training-exclusion consume jobs, as well as decision-engine's `risk_state_prune` and `training_exclusion_sequence`. When the leader's rescuer found another service's stuck jobs, it discarded them.

### Ownership

Each service owns a River schema in the shared logical database. It creates the schema and owns all of its rows:

| Service | River schema | Constant | Created by |
| :--- | :--- | :--- | :--- |
| `ingestion-service` | `ingestion_queue` | `internal/riverjobs.Schema` | `ingestion-migrate up` |
| `data-model-service` | `data_model_queue` | `internal/riverjobs.Schema` | `data-model-migrate up` |
| `decision-engine-service` | `decision_queue` | `internal/riverjobs.Schema` | `decision-engine-migrate up` |
| `screening-service` | `screening_queue` | `internal/riverjobs.Schema` | `screening-migrate up` |
| `case-manager-service` | `case_queue` | `internal/worker.Schema` | `case-manager-migrate up` |

Contract:

- Every River client in a service is created by `riverjobs.NewClient`. This covers the worker, the API's insert-only client and the data-model reconcile command. `NewClient` pins `Config.Schema`, so a transactional `InsertTx` in a business transaction writes the same table that the worker fetches from. A source-level test (`TestRiverClientsAreCreatedOnlyThroughServiceSchema`) fails if a service creates a River client or migrator anywhere else.
- No service enqueues another service's job kinds. A cross-service request goes through the owning service's API, outbox or read contract. If a cross-service enqueue is ever needed, it must target the owner's schema constant through a documented contract, not the default schema. The job kinds are currently disjoint across services, and no production code inserts into another service's schema.
- Test harnesses that start another service's binaries apply that service's River migrations to its schema. Examples are `screening-service/internal/store/postgres/river_schemas_test.go` and `auth-service/internal/platform/client_journey_integration_test.go`.

### Migration and cut-over (`<service>-migrate up`)

`riverjobs.Migrate` performs the following steps, in order:

1. Takes a session advisory lock that is unique to the service. This serializes only that service's concurrent migrate runs.
2. Runs `CREATE SCHEMA IF NOT EXISTS <schema>` and applies River's migrations to it (River migration line version 6 for both River 0.26 and 0.31).
3. Resolves the legacy table in the same way that the old clients did: the unqualified `river_job` on the connection's `search_path`, normally `public`. It then moves the service's own job kinds (`riverjobs.OwnedJobKinds()`) into the service schema in batches of 1000:
   - It moves `available`, `scheduled`, `retryable` and `pending` jobs, preserving their state, attempt, errors, `scheduled_at`, metadata, tags, `unique_key` and `unique_states`. The service schema's sequence assigns new ids; no business table stores River job ids.
   - It moves a `running` job only when its `attempted_at` is older than the service's longest worker timeout plus one hour. That is River's own rescue margin, after which no legacy worker can still be legitimately executing the job. The job moves while still `running`, so the service schema's rescuer retries or discards it under the service's retry policy. Younger `running` jobs stay where they are, because a legacy worker may still finish them.
   - If the service schema already holds an equivalent unique job (`ON CONFLICT DO NOTHING` on `river_job_unique_idx`), the legacy row is deleted and counted as `dropped_duplicates`. River would have skipped such an insert as a duplicate.
   - It never touches finalised jobs (`completed`, `cancelled`, `discarded`) or other services' kinds.
4. Logs `moved`, `dropped_duplicates`, `remaining_running` and `remaining_queued`.

Each batch is a single statement in its own short transaction. `FOR UPDATE SKIP LOCKED` on the legacy rows means the batch never waits for a legacy worker. `SET LOCAL lock_timeout = '5s'` bounds any wait on a concurrent unique insert. The DDL runs in a new, empty schema, so it contends with nothing. A migrate run is idempotent: re-running it moves only what is still left and is a no-op otherwise. Fresh databases have no legacy table, so the sweep is skipped.

`<service>-migrate down` now rolls back only the service's SQL migrations. It no longer migrates River tables down. Previously, the ingestion, decision-engine and data-model `down` commands ran River down-migrations against the shared default schema, which would have broken every other service's queue.

### Rollout for an existing deployment

Services are independent: none enqueues another's kinds, so they can be upgraded in any order and one at a time. For each service:

1. Run the new `<service>-migrate up`. Old binaries can keep running, because they only use the legacy schema.
2. Start the new worker replica(s) alongside the old ones. The new worker immediately leads its own schema, so its periodic jobs start running.
3. Roll the API replicas. A new API replica inserts into the service schema, and an old one still inserts into the legacy schema. Old and new binaries can run side by side because every row is executed only by the workers of the schema it is in. A job inserted by an old API replica waits until an old worker runs it or the next sweep moves it; it is never lost.
4. Stop the old workers gracefully (SIGTERM lets running jobs finish).
5. Run `<service>-migrate up` again, and repeat until it logs `remaining_running=0 remaining_queued=0`. A `running` job abandoned by a crashed legacy worker moves once it passes the staleness threshold: 3h for ingestion, about 1h for data-model, 1h10m for decision-engine and 1h05m for screening.

During the overlap, a periodic job can be enqueued once per schema: by the legacy leader, if it is an old binary of the same service, and by the new one. These jobs are recurring maintenance passes. The ingestion backfill, the training-exclusion consumer and the decision-engine sequencer serialize on advisory locks. Even so, avoid a long overlap.

Rolling back to old binaries after jobs have entered a service schema strands those jobs: old binaries read only the legacy schema. The safe rollback is to stop the new binaries, let the service schema drain (or move its rows back with the reverse of the cut-over statement), then start the old binaries.

### Legacy `public.river_*` tables

This change does not drop them. No service owns them any more. Other consumers may still use them, for example the statistical-intelligence benchmark harness and older tooling. The platform/database owner may remove them, as a separate, explicit change, only when all of the following hold:

- All four services run binaries that include this change.
- Every service's `migrate up` reports nothing remaining.
- No remaining consumer uses the default schema.
- The legacy `river_job` contains only finalised rows. Check with `SELECT state, count(*) FROM public.river_job GROUP BY 1`.

The removal must drop River's tables, types and functions in that schema. One way is a River down-migration with `TargetVersion: -1` and `Schema: "public"`.

### Connection budget

Pool maxima do not change, so the database-wide budget in `decision-engine-service/DECISION_ENGINE_SERVICE_V1_OPERATING_DECISIONS.md` §8 (sum of pool maxima across all replicas) is unchanged. As before, each started worker client holds one pooled connection for LISTEN/NOTIFY. Insert-only API clients hold none. What changes is that each schema now has its own leader. One replica of each River-using worker runs River's maintenance loop against its own pool. That adds a small number of short, transient queries, normally one connection at a time, inside the leader replica's existing pool. Previously, a single worker did this for everyone. Reserve one connection for the listener and one or two for maintenance in every worker pool. Periodic jobs that previously never ran (ingestion rollups and profiles, decision-engine pruning and sequencing) now consume their designed connections. Their sizing guidance is in the ingestion README "Rollup worker settings" and the decision-engine budget table.

Original queue-like implementations (historical baseline):

- `decision-engine-service`
  - async decision executions
  - scheduled executions
  - worker poll loop in `cmd/worker/main.go`
- `data-model-service`
  - async index jobs
  - worker loop in `cmd/worker/main.go`
- `ingestion-service`
  - CSV upload processing via upload-log claiming
  - worker loop in `cmd/worker/main.go`
- `screening-service`
  - pending screenings
  - pending monitored-object work
  - dataset update jobs
  - worker loop in `cmd/worker/main.go`

Common current pattern:

- write work state into service tables
- poll with a worker loop
- claim rows directly with SQL
- update status fields manually
- implement retry and backoff in service code

## Recommended target

Use River as the **execution engine**, while keeping service-owned business tables as the **source of truth** for domain state.

That means:

- River job tables handle queueing, claiming, retries, scheduling, and worker concurrency
- service tables still hold business records such as:
  - async decision execution history
  - scheduled execution history
  - index jobs
  - upload logs
  - screenings and dataset jobs
- APIs continue to read and return those service-owned records

This is the important design choice. We should not move everything into raw River jobs and lose domain visibility.

## What should change

### Replace

- direct SQL claim methods like `ClaimQueued`, `ClaimDue`, `ClaimNextUploaded`, `ClaimNext`
- custom poll-loop logic whose main job is queue claiming
- hand-rolled retry scheduling based on `next_attempt_at`

### Keep

- service APIs
- domain tables that users and operators inspect
- idempotency keys where they are part of the product contract
- domain statuses that matter to clients

### Adapt

- workers become River workers
- enqueue actions write domain state and enqueue a River job in the same transaction where needed
- River job handlers update domain rows as work progresses

## Migration principles

1. Do not migrate all services at once.
2. Keep current HTTP contracts unchanged.
3. Keep domain records visible even if River is added.
4. Prefer one River-backed service at a time.
5. Cut over behind a feature flag where practical.

## Best rollout order

### Phase 1: `data-model-service`

Why first:

- smallest and cleanest async surface
- index jobs already look like classic background jobs
- low coordination cost compared with decision execution

Plan:

- introduce River client and worker bootstrap
- enqueue a River job when an index job is created or retried
- keep `index_jobs` table as the visible record
- make River worker load the index-job record by id and execute it
- stop using `ClaimNext` after cutover

Success criteria:

- create/retry/list/get index job APIs behave the same
- worker no longer needs SQL claiming logic
- retries come from River, not custom scheduling code

### Phase 2: `ingestion-service`

Why second:

- CSV processing is a clear async task
- upload logs are already the natural domain record

Plan:

- treat each uploaded CSV as a River job
- keep `upload_logs` as the user-visible processing record
- worker updates upload log state during processing
- remove `ClaimNextUploaded` polling path after cutover

Success criteria:

- CSV uploads still show the same upload-log lifecycle
- retry/failure behavior becomes River-driven

### Phase 3: `screening-service`

Why third:

- more moving parts than ingestion
- several worker flows exist, but they are still service-local

Plan:

- split work types into separate River jobs:
  - screening dispatch
  - monitored-object continuous checks
  - dataset update jobs
- keep screening and dataset tables as source-of-truth records
- migrate one work type at a time, not all three at once

Success criteria:

- retries and backlog handling move to River
- service remains easy to inspect via its own tables and endpoints

### Phase 4: `decision-engine-service`

Why last:

- highest coupling
- async decisions and scheduled executions are central to the platform
- current model also interacts with workflow, screening, scoring, and outbox dispatch

Plan:

- start with async decision executions only
- keep `async_decision_executions` as the domain record
- enqueue River jobs keyed by execution id
- worker loads execution record, runs evaluation, and updates the record
- only after that is stable, migrate scheduled executions

Success criteria:

- sync endpoints still work exactly the same
- async fallback from live evaluation still returns the same API shape
- execution status endpoints remain unchanged
- no regression in retry or overload handling

## Technical design

### Shared River foundation

Add a small shared pattern for the new backend:

- River client setup
- worker registration
- service auth and config wiring
- job naming conventions
- helper for enqueue-in-transaction patterns

This should be a thin shared package, not a new platform layer.

### Job payload design

Prefer small job payloads:

- pass ids, tenant ids, and lightweight routing fields
- avoid copying large request bodies into River unless necessary

Recommended examples:

- data model: `index_job_id`
- ingestion: `upload_log_id`
- screening: `screening_id`, `dataset_update_job_id`, `monitored_object_id`
- decision engine: `async_decision_execution_id`, `scheduled_execution_id`

### Idempotency

Where APIs already expose idempotency, keep it at the domain-record layer.

Recommended approach:

- first create or reuse the service-owned record
- enqueue River job against that record
- if duplicate enqueue happens, worker should safely no-op based on current record status

### Status model

Do not expose River-native state directly to API clients.

Clients should continue seeing service-owned statuses like:

- `queued`
- `processing` or `running`
- `completed`
- `failed`

River is an implementation detail; service records remain the contract.

## Main risks

### Risk 1: duplicate state machines

If we let both River and service tables act like user-facing state, the model gets messy fast.

Mitigation:

- River handles execution mechanics
- service tables remain the only public status model

### Risk 2: broken transactional guarantees

If we create a domain record but fail to enqueue, or enqueue without the domain record, we create drift.

Mitigation:

- use transactional enqueue patterns where supported
- otherwise write reconciliation checks for orphaned records

### Risk 3: oversized jobs

Pushing full payload blobs into River for every task will make operations harder.

Mitigation:

- keep River payloads small
- fetch the real work payload from domain tables when executing

### Risk 4: migrating scheduled execution semantics

Scheduled work already has timing, retries, and visibility. That is more sensitive than simple async dispatch.

Mitigation:

- migrate scheduled execution after plain async jobs
- preserve current API and status summaries during cutover

## Suggested delivery slices

### Slice A

- add River dependency and base wiring to one service
- register one worker
- enqueue one simple background job type

### Slice B

- cut over `data-model-service` index jobs fully

### Slice C

- cut over `ingestion-service` CSV uploads fully

### Slice D

- cut over one `screening-service` job type

### Slice E

- cut over `decision-engine-service` async decision executions

### Slice F

- cut over `decision-engine-service` scheduled executions

## Recommendation

Yes, we can replace the current queue alternatives in `new/backend` with River, but we should do it selectively and in phases.

The best first move is:

1. adopt River in `data-model-service`
2. prove the shared pattern
3. move `ingestion-service`
4. then tackle `screening-service`
5. leave `decision-engine-service` for last

That gives us a controlled migration instead of a risky platform-wide rewrite.
