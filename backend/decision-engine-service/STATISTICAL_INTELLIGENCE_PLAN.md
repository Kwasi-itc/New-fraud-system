# Statistical Intelligence Plan (Revision 1 — Pre-Implementation Spec)

Scope: add per-entity behavioural baselines, novelty detection, an anomaly-detection model (Isolation Forest), scheduled monitors, and four supporting rule-engine additions, without slowing the real-time decision path beyond an agreed, measured budget.

Companion checklist: [STATISTICAL_INTELLIGENCE_CHECKLIST.md](STATISTICAL_INTELLIGENCE_CHECKLIST.md)

Source requirements:

- `Anonymized_Security_Threats_and_Monitoring_Blueprint.pdf`, section 11 (behavioural and temporal intelligence).
- `Fraud & Abuse Monitoring Incident Findings and Detection Rules (28–30 Nov 2026).pdf` (46 rules, scenarios A–H). Rule IDs below (A1, D7, …) refer to that catalogue.

> [!IMPORTANT]
> Every latency and accuracy figure in this document is a **hypothesis until measured**, as `AGENTS.md` requires. No phase may claim it is real-time safe without benchmark output and `EXPLAIN (ANALYZE, BUFFERS)` evidence committed with the change.

---

## 1. Decisions already made by the product owner

| # | Decision |
| :- | :--- |
| P1 | Graph intelligence is out of scope. Rules and statistical models must stay usable in real time. |
| P2 | Build baselines and profiles, **and** an ML anomaly model. The regulator expects "AI" in detection; profiles alone will be read as statistics. |
| P3 | First model family: Isolation Forest. A supervised model may follow once investigator labels accumulate. |
| P4 | Models and features must not be coupled to code. Features and models are versioned data; the engine loads them through a fixed contract. |
| P5 | Training runs on a schedule (default every 12 hours) and excludes data marked unusable: confirmed or suspected fraud, declined or blocked transactions, and transactions under open investigation. |
| P6 | A human approves promotion to active. Approval is requested only when a candidate differs materially from the active model, or the active model is stale. |
| P7 | The four engine additions in §4 are in scope. Carried risk state comes first. |

Defaults assumed and not yet confirmed (each is a setting, not a constant):

| Item | Default |
| :--- | :--- |
| Baseline refresh interval | 1 hour |
| Added decision latency budget | ≤ 5 ms at p99 per decision |
| Baseline window | 90 days (per-transaction values), 30 days (hourly totals) |
| Training window | 60 days |
| Stale model age | 7 days |
| Feature collection period before the first properly trained model | 2–4 weeks; an approximate backfilled model covers the gap |
| First profile entities | API key and merchant (from the incident document), then customer and wallet |

---

## 2. Verified codebase facts

Checked by reading code on 2026-12-02. Re-verify before relying on a line number.

| # | Fact | Evidence |
| :- | :--- | :--- |
| F1 | Rules are AST formulas evaluated with evidence. Under `v2` semantics, children of `and`/`or` run in cost tiers: 0 pure, 1 local DB, 2 lookup, 3 aggregator. | `internal/runtime/ast_eval/kleene_v2.go:13-55` |
| F2 | The evaluation runtime already carries per-decision repositories and caches (custom lists, record tags, risk snapshots, IP flags, GeoIP, aggregate cache). New read dependencies belong on `Runtime`. | `internal/runtime/ast_eval/runtime.go:15-38` |
| F3 | `EvaluationNode` has `Function`, `Constant`, `ReturnValue`, `Children`, `NamedChildren`, `Skipped`. It has no field for structured details such as a baseline or sample size. | `internal/domain/ast/evaluation.go:3-10` |
| F4 | A null operand makes a rule `skipped` with zero score. Hard errors fail the evaluation. | `HIGH_LOAD_AGGREGATES_PLAN.md` F6; `service/rule_evaluation.go` |
| F5 | `STDDEV`, `PCTILE` and `MEDIAN` pass validation and are implemented only in the in-memory aggregation path. The SQL pushdown allow-list is count, count_distinct, sum, avg, min, max. Not run to confirm live behaviour. | `ast_eval/validation.go:1046`, `ast_eval/evaluator.go:1537-1553`, `internal/app/config.go:283` |
| F6 | The catalogue has no regular-expression or pattern function. | `ast_eval/catalog.go` (whole file) |
| F7 | GeoIP reads one local MMDB file and exposes country, region and continent only. | `internal/geoip/mmdb.go`, `ast_eval/catalog.go:109-114` |
| F8 | `core.custom_list_entries`, `core.ip_flags`, `core.record_tags` and `core.risk_snapshots` have no expiry column. | `internal/migrations/metadata/000001_init.up.sql:293-337` |
| F9 | Workflow action types are `create_case`, `add_to_case`, `add_to_case_if_possible`, `add_tag`, `emit_event`, `do_nothing`. None writes an IP flag, list entry or risk state. | `internal/domain/workflow/model.go:13-18` |
| F10 | The decision-engine worker registers seven River workers and no periodic jobs. | `cmd/worker/main.go:272-300` |
| F11 | Ingestion owns `core_ingestion.rollup_definitions`, `rollup_deltas` (signed delta ledger) and `rollup_buckets` at 15-minute, 1-hour and 1-day resolution with 14-day, 90-day and 3-year retention. Buckets hold `rows`, `value_count`, `value_sum`. | `ingestion-service/internal/migrations/metadata/000003_rollup_aggregates.up.sql`, `internal/domain/ingestion/rollup.go` |
| F12 | The ingestion worker registers only the upload-log and deferred-ingest workers. The rollup apply, retention and reconcile workers exist but are registered nowhere. `ENABLE_ROLLUP_AGGREGATES` defaults to false. | `ingestion-service/cmd/worker/main.go:95-99`, `internal/riverjobs/rollup_workers.go`, `internal/app/config.go:99` |
| F13 | A rollup definition is one table, one group field, one time field, one value field. It has no extra filter or partition. | migration `000003` |
| F14 | The decision engine already reads `core_ingestion.rollup_*` directly from the shared database. | `internal/store/postgres/rollup_reader.go` |
| F15 | A Python worker pattern exists: own service identity, own compose overlay, claims request rows, woken by `pg_notify`. | `tools/adaptation-review/`, `docker-compose.adaptation-review.yml` |
| F16 | Scheduled executions run one scenario for one object at a later time. They do not sweep records on an interval. | `README.md:801-815` |
| F17 | Next free migration numbers: decision engine `000034` (`000033` exists untracked in the working tree), ingestion `000005`. | `internal/migrations/metadata/` in each service |
| F18 | Stress-test docs report about 30 decisions/s and decision p95 near 482 ms at concurrency 10. | `backend/stress-tests/DATABASE_SCALE_RESULTS_ANALYSIS.md` |

---

## 3. Architecture

### 3.1 Principle

Heavy statistics are computed off the decision path. At decision time a statistical check costs one primary-key read, cached per decision, and runs in cost tier 1.

### 3.2 Ownership

| Object | Owner | Read by |
| :--- | :--- | :--- |
| Rollup extension, profile definitions, entity profiles, seen-value sets | ingestion (`core_ingestion`) | decision engine, through versioned read views |
| Risk signals, expiring list entries | decision engine (`core`) | decision engine |
| Training exclusions | decision engine (`core`) | ingestion and the trainer, through a versioned read view |
| Feature sets, feature log, model registry, aliases, training requests, approvals | decision engine (`core`) | trainer (read view for vectors; API for writes) |
| Monitors and signals | decision engine (`core`) | case manager through the existing intake contract |

Cross-service reads use documented views with a `_v1` suffix, following `core.ingestion_contracts_v1`. The trainer never writes tables directly; it submits artifacts through a decision-engine API so that mutation rules are not bypassed.

### 3.3 Profiles (ingestion)

1. **Extend rollups, do not duplicate them.**
   - Add `value_sum_sq` to deltas and buckets, giving variance.
   - Add an optional `partition_field` to `rollup_definitions` (for example product type, so payouts and collections get separate baselines) and a `purpose` of `aggregate` or `profile`. Partitioned definitions are not used to accelerate exact `Aggregator` queries in this revision.
   - Add `core_ingestion.rollup_histograms`: daily resolution, log-scale bins, signed counts. Percentiles (p50, p95, p99) come from summing bins. The bin width bounds the percentile error; choose it from the Phase 0 benchmark and record the error.
2. **Register the existing workers** (apply, retention, reconcile) and the backfill path in the ingestion worker, behind `ENABLE_ROLLUP_AGGREGATES`.
3. **`core_ingestion.entity_profiles`**: one row per tenant, definition and entity. Holds sample count, mean, variance, percentiles, an hour-of-week activity histogram (168 counters), percentiles of hourly row count and hourly value sum (zero hours included), first and last activity time, and `computed_at`.
4. **Refresh job** (periodic, default hourly): recompute only entities with applied deltas since the last refresh, plus a daily full sweep for window expiry. Bounded batches, short transactions, consistent lock order.
5. **Peer-group profiles**: the same computation grouped by a declared segment field, used when an entity has fewer than the minimum samples.
6. **Poisoning resistance**: exclusions (§3.6) are applied as retraction deltas; values are capped at a configured percentile before they update a histogram; a minimum sample size is enforced at read time.

### 3.4 Seen-value sets (ingestion)

`core_ingestion.entity_seen_values`, keyed by tenant, definition, entity value and seen value, with first-seen and last-seen times. Written in the ingest transaction with an insert-if-absent. The last-seen update is throttled (at most once a day per row) to bound write churn.

Requirements:

- The lookup must exclude the triggering event itself, because ingestion happens before the decision.
- A per-entity cardinality cap; beyond it the lookup returns null rather than a wrong answer.
- A retention prune by last-seen time.
- Real-time decisions with inline fields may come before, after or concurrently with the ingest of the same record. Ingestion migration 000008 therefore keeps a per-record marker (`entity_seen_value_records`): the record's current pair and the ingestion time of the write that established it. It is written by the same statement and read in the same snapshot as the value row. The lookup excludes the triggering record by that marker. Without a matching marker, the record has not used the pair yet, and the decision time is the trigger time.

### 3.5 Rule functions (decision engine)

All are cost tier 1, read through new `Runtime` dependencies, cached per decision, and return null when history is insufficient (the rule is then skipped, per F4).

| Function | Returns | Covers |
| :--- | :--- | :--- |
| `profile_stat(profile, stat)` | The stored statistic (mean, p95, p99, hourly p99, …) | E1, D4, D7 |
| `z_score(value, profile)` | Standard deviations from the entity's mean | Blueprint §11 |
| `percentile_rank(value, profile)` | 0–100 position in the entity's history | E1, E2 |
| `ratio_to_baseline(aggregate, profile, stat)` | An exact windowed aggregate divided by a baseline statistic | D7 |
| `is_novel(set, value, lookback)` | Whether the entity has used this value in the lookback | A1, A5, B6, D4 |
| `time_of_day_rarity(profile, timestamp)` | How unusual this hour of the week is for the entity | Blueprint §11 |
| `anomaly_score(alias)` | Calibrated 0–100 model score (Phase 4: 0–100 like `percentile_rank`, see §3.7 notes) | P2 |

Final names follow the catalogue's conventions. Evidence: add an optional `Details` map to `EvaluationNode` carrying the value, baseline, sample size, window, profile `computed_at`, and for the model its version and top contributing features. The frontend evidence view must render it.

Validation and publication must reject a rule that references a profile, set or alias that does not exist for the tenant, so misconfiguration never first appears as a live failure.

### 3.6 Training exclusions (decision engine)

`core.training_exclusions`: tenant, object type, object id, reason, source, excluded-at, reversed-at, and a monotonic sequence for consumers.

| Source | Written when | Reversed when |
| :--- | :--- | :--- |
| Decision outcome | Decline or block-and-review, in the decision transaction | Never |
| Open case | A transaction is linked to a case under investigation | The case closes as a false positive |
| Investigator review | Confirmed fraud or suspicious | Never |
| Screening | Confirmed match | Never |
| Manual | An analyst marks it | An analyst reverses it |
| Account period | A case confirms account takeover: all of that account's activity in the affected period | An analyst reverses it |

Ingestion consumes `core.training_exclusions_v1` by sequence and applies retraction deltas idempotently. The trainer anti-joins the same view. Case and screening sources arrive through existing callbacks or documented read views; the choice is recorded in the Phase 2 checklist.

### 3.7 Model decoupling (decision engine)

1. **Feature**: a named rule-language expression that returns a number, validated against the tenant model. A null policy (imputation value and missing indicator) is part of the definition.
2. **Feature set**: an ordered, immutable, versioned list of features with a hash, bound to one trigger object type and one tenant-model revision.
3. **Feature log**: when a feature set is in `collecting` or `serving` state, the engine evaluates it for each decision on that object type and stores the vector with the decision, time-partitioned with retention. This is the only source of training data, so training and serving cannot diverge.
4. **Model artifact**: family, format version, serialized model, feature-set version, training metadata, calibration table, parity vectors and a checksum. Status: `trained`, `shadow`, `active`, `retired`, `rejected`.
5. **Format**: a documented JSON schema, "tree ensemble v1". The Go scorer understands the format, not individual models. Isolation Forest uses it now; boosted trees can reuse it.
6. **Alias**: rules reference an alias. The alias points to the active version. Promotion and rollback are a pointer change inside a transaction with an authority check and an audit row. Each decision records the model and feature-set versions it used.
7. **Parity check**: the trainer embeds sample inputs with expected scores. The engine refuses to load an artifact it cannot reproduce within tolerance.
8. **Fail-safe**: if the tenant model changes so that a feature is invalid, the feature set is disabled, `anomaly_score` returns null, and a signal is raised.

**Phase 4 implementation notes.** These are where the build deviates from or
sharpens the items above. The README section "Anomaly model plumbing" has the
details.

- **Score range.** `anomaly_score` returns a calibrated 0–100 score, not 0–1,
  the same scale as `percentile_rank` and rule thresholds. The raw isolation
  score (0–1) is in the evidence.
- **Feature kinds.** Features may be numeric, boolean (1/0) or categorical (an
  index into declared categories). Item 1 said "returns a number"; the encoding
  is part of the hashed definition.
- **Cost tier.** `anomaly_score` is cost tier 3, not 1 as §3.5 implies for the
  new functions, because its features may contain aggregators. Scoring itself is
  in memory.
- **Feature log location.** Vectors are stored in `core.anomaly_feature_log`
  (daily partitions, keyed by decision), not on the decision row, and written
  in the decision transaction. A multi-scenario request logs one vector per
  version. Each decision records its versions in `anomaly_lineage`.
  (Hardening:) the insert runs in a savepoint pipelined with it, so a failed
  insert never fails the decision: the lineage records
  `not_logged_reason: feature_log_write_failed`, a `feature_log_write_failed` signal is raised and
  the vector is lost (not retried).
- **Explicit bindings.** A version is bound to the revisions it was validated
  against. On a revision change the engine stops evaluating it, answers null
  and raises a signal. The fail-safe disables the version only if a feature
  has become invalid. If every feature is still valid, the version waits for an
  explicit operator binding, because a valid expression can still change
  meaning.
- **Submission status.** A submitted model enters `trained`, not `shadow`.
  Shadow scoring, which item 3 of §3.8 describes, is Phase 5, so the `shadow`
  state is modelled but unused. Activation by a human with
  `anomaly-models:approve` is already enforced and recorded with an approval
  row.
- **Trainer contract.** The trainer reads two views,
  `core.anomaly_feature_set_versions_v1` and `core.anomaly_feature_log_v1`
  (exclusions applied at read time), and writes only through the submission
  API.

### 3.8 Training and promotion

1. A periodic job in the decision-engine worker inserts a training request per tenant and feature set every interval. One active request per pair.
2. A Python trainer service (`tools/anomaly-trainer`, following F15) claims requests. It reads logged vectors over the training window through a read view, anti-joined with exclusions, in bounded batches. It trains from scratch, builds the calibration table and parity vectors, and submits the artifact through the API.
3. Every accepted artifact enters `shadow` and scores live traffic without affecting decisions.
4. **Material-difference gate**, evaluated on recent logged vectors: rank correlation with the active model's scores, overlap of the top-scoring fraction, and the change in alert rate at the thresholds used by live rules. Thresholds are settings.
5. An approval request is raised only when the gate trips or the active model is older than the stale age. Otherwise the candidate is kept as a record and superseded.
6. A reviewer with a dedicated capability approves or rejects in the UI, with a side-by-side comparison. Approval moves the alias.
7. A run is skipped and recorded when usable rows are below the minimum.

**Phase 5 implementation notes (decision engine).** Where the build deviates
from or sharpens the items above. The README section "Training, shadow and
approval (Phase 5)" has the contracts.

- **Requests per alias's training source.** An alias names the feature set its
  candidates train from (one alias per feature set); the scheduler requests
  training for that set's newest active version. The database enforces one
  pending or claimed request per (tenant, version). A candidate still in
  shadow blocks the next request, so the effective cadence is at least the
  shadow period, not only the interval (a newer candidate would otherwise
  supersede it before the gate could judge it).
- **Lease protocol, not a held claim.** The trainer claims through the API
  (`FOR UPDATE SKIP LOCKED`), receives a lease token, heartbeats, submits the
  artifact naming the request, and completes `succeeded`, `skipped` or
  `failed` idempotently. Expired leases return to pending up to
  `max_attempts`, then fail with `lease_expired`. No database lock spans
  training. The trainer routes reuse `anomaly-models:submit`; no new
  capability was registered. (Hardening:) every submission must name a
  claimed request with a valid lease (there is no unsolicited submission
  path), and every lease time uses the database clock (claim, heartbeat,
  submit, complete and reclaim), so replica clock skew cannot move a cutoff.
- **Item 3, not shadowing.** An accepted model that cannot enter shadow (no
  alias trains its feature set, the alias's object type differs, or the
  version is not active) is stored `trained` with a recorded reason; its
  request still completes `succeeded`, the model and request read
  `shadow_state: not_shadowing` with the reason, and `model_not_shadowing`
  is raised.
- **Item 3, shadow.** Every accepted artifact whose version is active and
  whose feature set trains an alias enters `shadow` on that alias. Shadow
  scores are computed in memory on the decision path and written
  asynchronously after the decision commits (bounded queue, batched inserts).
  Rows can be lost on a crash or dropped under backpressure (counted and
  signalled); the gate needs a sample, not every row. At most two shadows per
  alias: a newer candidate supersedes older ones unless they await approval.
- **Item 4, gate.** Evaluated on shadow scores of live decisions (the
  "recent logged vectors"), not by re-scoring historical vectors with both
  models. Training-excluded rows are removed. Thresholds are extracted from
  live rules' constant comparisons with `anomaly_score(alias)`; settings
  provide fallback cut-offs when there are none. The relative alert-rate test
  needs at least 10 alerts. Rows tied at the top-set cut share its places, so the overlap does not depend on row order.
- **Item 5.** A first model (no active model) always asks for approval,
  flagged `first_model`. A candidate trained on real vectors replacing an
  approximate active model asks for approval (`replaces_approximate`). A
  shadow period that ends without enough usable scores is `inconclusive`
  (retired) unless one of those rules or the stale rule applies.
- **Item 6.** Approve and reject are API routes with `anomaly-models:approve`
  and the verified token subject; rejection records a structured reason. The
  comparison and a bounded disagreement sample are served by API; the
  disagreement rows name decisions and need `decisions:read`. The UI is
  built separately. While a request is open the alias has an open
  `model_approval_pending` signal (the notification hook).
- **Approximate first model.** Implemented only for feature sets whose every
  feature is replayable from the decision's stored request fields at its own
  time (no aggregates, lists, tags, signals, GeoIP or links). Backfilled
  vectors are marked; a request whose window contains them is approximate and
  its artifact must say so.
- **Settings.** Tenant-wide and per feature set overrides of the defaults
  (§1 values for cadence, window and stale age), validated on write;
  resolved settings are frozen into each training request. (Hardening:) a
  write is also validated in combination: a feature-set override on top of
  the tenant override, a tenant override against every feature-set override
  (bounded keyset scan, writes serialized per tenant); conflicts are refused
  with `training_settings_conflict` naming the scope and keys.
- **Metrics.** No Prometheus registry exists in the service; anomaly and
  training counters extend the existing JSON runtime-metrics endpoint
  (per process, no tenant labels).

### 3.9 Monitors

A monitor is data: a metric source (rollup buckets or decision counts), a grouping, a schedule and a test.

- **Threshold monitors** cover the catalogue's "Batch" rules (F2, H2, H4, G8).
- **Change-point monitors** compare a metric with its same-hour-of-week baseline using a control-chart test.

A firing monitor writes a signal and opens or updates a case through the existing intake contract. Signals are also offered to AI Assist as evidence.

**Deviations and decisions recorded in Phase 6** (details in the README, "Monitors"):

- **Intake contract extended, not reused unchanged.** The existing case intake creates one case per decision, and its receipts require a case id. Monitor signals need one open case per monitor and group, updates, resolution notes and idempotent redelivery. Case-manager migration 000017 therefore adds an additive endpoint, `POST /internal/v1/monitor-signals` (service principal, `workflows:execute`), with its own receipts and routes. It is documented in `INTAKE_CONTRACT.md`. Decision-engine delivers through an outbox; no database lock is held across the call.
- **Resolution never closes a case.** After N normal windows the signal resolves and case-manager appends a note. A closed case is re-opened by routing: the next firing creates a new case.
- **Decision counts are a new engine-owned table.** A background job folds committed decisions into `core.monitor_decision_counts`, so windows do not aggregate `core.decisions`.
  - Hardening (000044) moved this to commit visibility. A statement-level trigger copies new decisions of tenants with decision-count monitors into a feed. The feed is drained exactly once, however late a decision commits.
  - A late fold revises the affected windows.
  - The decision path gains the trigger: about +40 µs per insert statement, measured.
- **Monitors read ingestion through new `_v1` views** (ingestion 000009), not the rollup tables.
- **Late data revises evaluated windows** (decision-engine 000044, README "Late data").
  - Rollup monitors poll ingestion's `rollup_buckets_v1.last_changed_at` (ingestion 000010) with a 1-minute commit margin. Decision-count monitors consume a change log.
  - Windows ending within `MONITOR_LATE_GRACE` (2h) are re-evaluated. Signals open, update or resolve (`revised_not_breached`) through the same outbox, so cases are updated, never duplicated.
  - `monitor_evaluation_revisions` records each revision. Observations keep their first values, so case evidence and AI Assist can show a signal as of a time.
- **Replay and dry run are asynchronous jobs**, not synchronous calls. They run in River, are idempotent with `Idempotency-Key`, limited per tenant, resumable from checkpoints and cancellable. Results are kept 24h.
- **Case routes are validated at save** against case-manager's inboxes in the shared database (a read only).
- **Metrics.** There is no Prometheus facility. Monitors add a `monitors` section to `GET /v1/admin/runtime-metrics`.
- **Change-point windows are one hour.** The baseline is the same hour of the week over 4–12 weeks, scored by robust z (median/MAD) with a Poisson or fractional scale floor. Windows that breached are excluded from later baselines.
- **Training exclusions and populations.** Monitors apply no training exclusions of their own. A rollup monitor names its population (decision-engine 000052, README "Populations"): `all_activity` counts every record, including records under training exclusion (ingestion 000016's `rollup_buckets_v1.all_*`), so a declined attack whose decisions open cases stays visible; `baseline_eligible` counts the records profiles learn from (exclusion-adjusted for profile rollups, every record for aggregate rollups). New monitors default to `all_activity`; an update without the field keeps the saved value; monitors saved before 000052 were made `baseline_eligible` explicitly, their previous behaviour. `all_activity` is complete only from the definition's `all_activity_from`: earlier windows are recorded `skipped_population_unavailable`, never as zero.
- **Catalogue mappings approximate the rules.** H2 uses 15 minutes, not 10. H4 uses "insufficient-funds failures" for "after float hits zero". F2 needs a partitioned rollup on the client field, and the ingestion API currently creates those only as profile definitions. G8 needs cloud audit events ingested as records.

---

## 4. Engine additions

### 4.1 Carried risk state

`core.risk_signals`: tenant, subject type (ip, key, merchant, or a tenant-defined type), subject value, signal name, weight, source decision, created-at, expires-at. Indexed by tenant, subject type, subject value and expiry.

- **Write**: a new workflow action, `set_risk_signal`, with subject, weight and time-to-live. It is a local database write, so it is inserted in the decision transaction and needs no network dispatch.
- **Read**: `risk_signal_score(subject_type, value)` (sum of unexpired weights) and `has_risk_signal(subject_type, value, signal)`, both tier 1.
- **Also**: an optional `expires_at` on `core.custom_list_entries`, honoured by `in_custom_list` (rule F3).
- A prune job removes expired rows in bounded batches.

Covers: reconnaissance scored "for the next 24 hours" (scenario B), D4's dependency on scenario A, F3, and automatic flagging of an IP or key on decline.

### 4.2 Pattern matching

`matches_pattern(value, pattern)`. The pattern must be a constant, is compiled at validation time and cached, and has a length limit. Go's `regexp` package is linear-time, which avoids catastrophic backtracking. Covers A7, C2 and E2.

### 4.3 Network-owner lookup

`IPASN` and `IPASOrg`, read from a second local MMDB file configured by its own path setting, optional like the existing city file. Classifying a network as hosting or residential is done with a custom list of network numbers, because free network databases do not carry that classification. Licence and attribution requirements of the chosen file must be verified before shipping. Covers A2.

### 4.4 Scheduled sweeps

Delivered as threshold monitors in §3.9.

---

## 5. Phases

| Phase | Deliverable | Exit evidence |
| :- | :--- | :--- |
| 0 | Benchmark harness and agreed budget | Baseline numbers for the current decision path, including a request-level scenario at the expected API request rate |
| 1 | Engine additions (§4.1–4.3) | Unit and integration tests; tier-1 read measured within budget |
| 2 | Data foundations in ingestion (§3.3, §3.4, §3.6) | Ingest throughput regression measured; reconcile shows zero mismatches; cross-tenant tests |
| 3 | Statistical rule functions and evidence (§3.5) | Function tests including the self-exclusion and null cases; decision latency within budget |
| 4 | Model plumbing (§3.7) | Parity test; fail-safe test; feature-logging write cost measured |
| 5 | Training, shadow and approval (§3.8) | End-to-end run from request to approved alias on a disposable database; rollback test |
| 6 | Monitors (§3.9) | Replay of a known shift fires; a known-good period does not |

Phases 1 and 2 are independent and can run in parallel. Phase 3 needs 2. Phase 4 needs 3. Phase 5 needs 4. Phase 6 needs 2.

---

## 6. Performance, concurrency and operations

- **Decision path**: each new function is one indexed read, cached per decision. Feature-set evaluation and logging add cost to every decision on that object type; measure before enabling by default.
- **Ingest path**: delta capture, histogram deltas and seen-value inserts add writes inside the ingest transaction. The stress docs already report ingestion failures and retries under load, so Phase 2 must measure and not assume.
- **Connection budget**: the trainer, the refresh job and the monitors are new database clients. Size their pools against the single database-wide budget and document it.
- **Locks**: no database locks across network calls. Batched upserts sort keys for a consistent lock order.
- **Migrations**: additive only; index builds use `CONCURRENTLY` on a dedicated connection as the existing index lifecycle does. Ingestion migrations must precede the decision-engine views that read them.
- **Failure recovery**: profile and model reads fail closed to null (rule skipped), never to a wrong number. A stalled refresh or trainer raises a signal.

---

## 7. Testing

- Rollback, tenant isolation and concurrency tests for every new table and mutation.
- Property tests: bucket-derived statistics equal a direct computation on the raw rows, within the documented histogram error.
- Contract tests for each `_v1` view and for the artifact format, run from both the Go and Python sides.
- Backtest: load the 27–30 November logs as records in a disposable tenant and replay them. Each rule must fire on the incident and not on the known-good batches named in the incident document.
- Disposable test databases only. Never run destructive setup against the application database.

---

## 8. Material limitations

- Unsupervised models find unusual activity, not fraud. Expect false positives until thresholds are calibrated per tenant.
- Exclusion removes only fraud that someone caught. Undetected fraud remains in baselines and training data.
- Baselines lag by up to the refresh interval. Short-window velocity stays exact through existing aggregates.
- Histogram percentiles are approximate, bounded by bin width.
- Tenant float columns are IEEE-754 doubles; sums of squares lose precision on very large values.
- Sequence-order checks (for example "rising amounts" in rule C4) are not covered; C4 can check count and spread only.
- Nothing here ingests events on its own. API requests, firewall blocks, logins, admin actions and balances must be sent by the upstream systems, and those systems must enforce holds, suspensions and throttles.

## 9. Open questions

1. Peak API request rate of the systems that will send request-level events. This decides whether request-level scenarios run inline or asynchronously.
2. Whether the regulator requires a specific technique, explainability standard or model validation process.
3. Confirmation of the defaults in §1.
