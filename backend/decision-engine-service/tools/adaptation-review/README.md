# Hourly adaptation reviewer

For a step-by-step explanation of the local demonstration, application setup,
hourly processing, validation and output, read
[Running and understanding the reviewer](docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md).

The endpoints, review workflow and AI Assist screens follow the
[AI Assist API and frontend implementation plan](docs/AI_ASSIST_API_AND_FRONTEND_IMPLEMENTATION_PLAN.md).

This decision-engine-owned Python worker collects bounded hourly evidence, calls
the configured model provider (`codex exec` by default; OpenRouter or Amazon
Bedrock optionally, see [model providers](docs/AI_ASSIST_MODEL_PROVIDERS.md)), validates proposals with the existing Go AST evaluator, and sends
the failing items back for correction, within three model attempts in total. It stores pending
proposals in the shared PostgreSQL database. It never creates live decisions,
modifies scenarios, or publishes rules.

Implemented: hourly windows, catch-up, overlapping reconciliation, incremental
summaries, field allowlists, tracked attempts, tenant leases, exact-configuration
deduplication, persisted proposals, and retrieval of existing feedback. AI Assist
now adds authenticated read/review APIs, an evidence browser, safe persisted progress,
and atomic approval into native unpublished scenario drafts.
See [AI Assist operations](docs/AI_ASSIST_OPERATIONS.md) for deployment and use.

For continuous automatic review of all due active tenants, use the
[managed service](docs/RUN_AS_A_SERVICE.md): `python run_service.py`. It defaults
to hourly scheduling, with bounded concurrency and supervisor deployment examples.

Pending: historical replay,
automatic similarity matching for proposals, and business-specific candidate
extraction. No scheduler is installed automatically.

## Prerequisites

- Python 3.11 or newer and the dependencies in `requirements.txt`.
- Go compatible with the service's `go.mod`, to build `cmd/adaptation-contract`.
- For the default `codex_cli` provider: a pinned Codex CLI supporting the flags
  used in `providers/codex_cli.py`; the CLI inspected
  during implementation was 0.156.1. Runtime compatibility must be verified on
  the deployment host.
- The existing shared PostgreSQL database and data-model API.
- A dedicated `adaptation-review` signing identity with `models:read` only.
  This profile is registered in `backend/platform-auth/services.json`. Use the
  existing key provisioning/rotation workflow, distribute the updated public
  key ring to the data-model API, and configure host-specific key file paths.
  No keys or deployment state are changed by installing this code.
- For `codex_cli`: a dedicated Codex home with automation authentication already
  provisioned. Use `CODEX_API_KEY` for the invocation or supported saved CLI
  authentication. For `openrouter` or `bedrock`, follow
  [model providers](docs/AI_ASSIST_MODEL_PROVIDERS.md) instead (Bedrock also needs
  `requirements-bedrock.txt`) and verify with `--check-provider`.

## Install and configure

From `backend/decision-engine-service`:

```sh
go build -o /opt/fraud/adaptation-contract ./cmd/adaptation-contract
```

From this directory:

```sh
python -m venv .venv
.venv/bin/python -m pip install -r requirements.txt
cp config.example.json config.local.json
```

On Windows use `.venv\Scripts\python.exe`, an `.exe` helper, and absolute Windows
paths in JSON. Executable configuration values are argument arrays, never shell
command strings. The Python package is run from this directory.

Apply ingestion migrations through `000004_adaptation_audit_window` and
decision-engine migrations through `000030_adaptation_review_range` (and the
decision-engine `rule_performance` migration, which the `rule_outcomes`
evidence reads) using their existing migration commands, after data-model migrations. Do this through the
normal deployment workflow; the Python worker never applies migrations.

The new indexes use regular index creation. Measure migration lock duration and
use an appropriate deployment window on a busy database. The decision migration
refuses rollback once adaptation state/history exists; preserve/export records
and plan an explicit maintenance rollback rather than silently dropping them.

Set these variables in the scheduler's protected environment:

```text
DATABASE_URL
DATA_MODEL_SERVICE_URL
PLATFORM_AUTH_SERVICE_ID=adaptation-review
PLATFORM_AUTH_SIGNING_KEY_FILE
PLATFORM_AUTH_SIGNING_KEY_ID
CODEX_API_KEY                         # optional when saved CLI auth is used
AGGREGATE_PUSHDOWN_MODE               # match decision-engine; default enabled
AGGREGATE_PUSHDOWN_AGGREGATES          # match decision-engine; default count,sum,avg,count_distinct
```

Update absolute executable, artifact, and Codex-home paths in `config.local.json`.
Configure `evidence_fields` for the actual tenant object types. Only listed
payload fields reach Codex; empty/missing lists export identity/outcome metadata
only. Include currency when exporting monetary fields. Numeric summaries are
observations of successful ingestion payloads, grouped by object type, mode,
field and available allowlisted currency. Repeated updates are not settled
transaction volume.

## Manual reviews from AI Assist

The human-only queue endpoint and **Run review** button are described in
[Manual review requests](docs/MANUAL_RUNS.md). They retain the automatic timer
and checkpoint and record manual/scheduled/command-line trigger sources.

## Tenant setup assistant

A queued request with `mode='setup'` runs the
[tenant setup assistant](docs/AI_ASSIST_TENANT_SETUP.md) instead of a window
review. It proposes statistical definitions, an anomaly feature set and a
starter scenario as one pending suggestion. It is validated by ingestion's
`definition-contract` and this service's `adaptation-contract`, never applied
automatically, and never moves the review checkpoint. The model writes
expressions in a compact function-call form (`tenant_setup_v2`,
`adaptation_review/expression_text.py`) that the worker expands to the
canonical AST; valid items are kept, only failing items are sent back for
correction, and items still failing after the last attempt are dropped (with
their dependants) and listed on the suggestion. With a reasoning model, set
`max_tokens` to 32000 (the OpenRouter default) and `codex_timeout_seconds` to
600; see the setup document's "Output budget and item caps". Setup runs need
`definition_contract_command`; see `setup_sample_days` and
`setup_sample_limit` in `config.example.json`. Build it from
`backend/ingestion-service`:

```sh
go build -o /opt/fraud/definition-contract ./cmd/definition-contract
```

### Tenant opt-in

AI Assist is opt-in per tenant (decision migration
`000056_adaptation_model_calls_opt_in`). A tenant's data is sent to a model
provider only when a `core.adaptation_tenant_settings` row exists with
`model_calls_enabled = true`; no row means disabled. When model calls are not
enabled:

- queued manual review and setup requests fail with `model_calls_disabled` at
  claim, before anything is collected or sent;
- scheduled model-calling sweeps skip the tenant; a direct worker invocation
  exits with `skipped_model_calls_disabled` (`error_code` `model_calls_disabled`
  in its `result.json`) without creating a run;
- the setting is rechecked before every model attempt (review and setup): a
  tenant switched off during a run fails the run and request with
  `model_calls_disabled` before the next call;
- `--collect-only` still runs; it sends nothing to a provider.

The service reports its provider, model id and effective
`scheduled_reviews_enabled` in `core.adaptation_deployment_info` on start, so
administrators see where data would go before they enable a tenant
(docs/RUN_AS_A_SERVICE.md "Deployment report and tenant opt-in").

## Tenant job launcher

Once the runtime is configured, run a tenant review from this directory:

```sh
python run_review.py TENANT_UUID
python run_review.py TENANT_UUID --check
python run_review.py TENANT_UUID --collect-only
```

The launcher loads adjacent `config.local.json` and optional `env.local.json`,
selects the adjacent `.venv` when available, and runs the existing worker. An
absolute launcher path works from any directory. See [Run a tenant job](docs/RUN_TENANT_JOB.md)
for setup, explicit settings, cron, logs and exit codes.

Successful runs automatically write `review-report.json` with the exact input,
persisted output, validation and UI lookup IDs, plus `evidence.pretty.json`,
`observations.pretty.json` and `proposals.pretty.json` in the run's artifact
directory. The completion JSON prints their absolute paths under `files`.

## First run

Export evidence without invoking Codex:

```sh
.venv/bin/python -m adaptation_review --config config.local.json --tenant TENANT_UUID --collect-only
```

Inspect the restricted artifact directory and database evidence before enabling
model calls. Collection-only runs save summaries and evidence but do not advance
the review checkpoint. Then run a review:

```sh
.venv/bin/python -m adaptation_review --config config.local.json --tenant TENANT_UUID
```

The first run starts with the latest eligible completed hour. To build older
history deliberately, supply `--start-at 2026-11-29T00:00:00+00:00`. This is used
only before the first completed checkpoint. Each invocation processes at most
`max_catchup_windows`, default three. Review and budget any larger bootstrap;
the worker does not scan 35 days of raw data on its first run.

Suggested UTC cron cadence, once the runtime and environment are provisioned:

```cron
5 * * * * cd /opt/fraud/adaptation-review && /opt/fraud/adaptation-review/.venv/bin/python -m adaptation_review --config /etc/fraud/adaptation-review.json --tenant TENANT_UUID
```

Cron must receive the protected environment. Avoid embedding credentials in the
crontab. Alternatively use a systemd timer with an administrator-managed
`EnvironmentFile`. No actual cron entry or timer is added by this implementation.

## Window and load behavior

- Collection cutoffs and bucket boundaries use UTC. Default delay: five minutes.
  At 12:05 UTC the newest eligible window is `[11:00,12:00)`.
- Each completed run advances one shared checkpoint only after **all** ingestion,
  decision, investigator-feedback and proposal processing succeeds atomically.
  Sources therefore have synchronized boundaries in this version. A failed
  source prevents all advancement.
- The default overlap recomputes the preceding two hours as well. Summary rows
  are replaced, so repeated collection does not add duplicate counts. Ingestion
  updates remain distinct source events.
- A delayed investigator finding is collected by its review timestamp even if
  the associated transaction is older. Proposal feedback uses its own timestamp
  and a bounded most-recent history query.
- The current view includes seven analysis days and the preceding 28 baseline
  days of **stored summaries**, not raw rescans. Startup history is incomplete
  until buckets are collected. Coverage reports available versus expected hours.
- Raw decision examples are the most recent rows per outcome; ingestion examples
  are the most recent successful events. These are recency-biased samples.
- Full rule-evaluation value trees are deliberately omitted because they can
  contain fields outside the payload allowlist. Outcomes, score modifiers and
  skip reasons are included for sampled decisions. Historical definitions are
  loaded in batches for those samples.
- Collection uses one PostgreSQL connection per invocation, indexed time bounds,
  grouped summaries and batched evidence queries. Historical summary aggregation
  uses a server-side cursor. No database locks are held across Codex calls.
- Row limits (`sample_limit`, `history_limit`, `metadata_limit`) bound rows, not
  bytes. The review bundle is then fitted to `max_bundle_bytes` deterministically,
  lowest-priority content first (rule executions, with `no_hit` results first;
  oversized per-row payloads; ingestion examples; decisions; history; statistic
  groups; then the investigator case outcomes `rule_outcomes`, whose
  best-labelled rows go last). Mandatory content (contract, active scenarios and rules, revision
  requests and the feedback they answer, hourly totals) is never trimmed. Every
  reduction is recorded in `coverage.budget` with a limitation, which the model,
  the stored run evidence, the run details API and the run artifacts all show.
  Only when the mandatory content alone exceeds the budget does the run fail
  with an explicit error. See docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md
  "Evidence byte budget".
- Exceeding metadata/context/output budgets otherwise is an explicit failure.
  Nothing is silently dropped to turn an incomplete operation into success.
  Bounded sample history is labeled as truncated where applicable.
- Timestamp overlap cannot catch every arbitrarily late commit. Periodic wider
  reconciliation and a production ingestion/decision coverage contract remain
  operational requirements before claiming complete historical capture.

## Validation and recovery

### Structured observations and scoring explanations (response schema 4)

The response now has `schema_version: 4`. `observations` is a list of objects:

- `observation_id`, title, category, details, analyst `analysis`, `why_suspicious`, and confidence.
- `relevant_entities`: entity type, exact ID, source field and evidence references.
- `evidence`: exact evidence IDs and what each record supports.
- `facts`: a cited field path and its exact quoted `value_json`.
- Alternative explanations, limitations and a recommended investigation action.

Every cited evidence item includes a worker-attached `record` in the published
response. Decision records show transaction identity, the stored evaluated
request-body projection, original model revision when available, outcome/score,
historical scenario thresholds and exported rule execution results. Ingestion
records show the accepted payload projection, ingestion time and mode, with no
assumed linked evaluation. Other citations show their exported source details.

The model writes the explanation and assessment; it does not recreate payloads.
The worker attaches source data from the same frozen export after validation.
No extra per-transaction queries or reads of mutable current records are needed.
Only allowlisted fields are included, original raw HTTP bodies are not implied,
oversized/missing payloads are labeled, and full evaluation value trees remain
excluded. `analysis` should connect actual amounts/timing/relationships with the
observed rule behavior and uncertainty in ordinary language.

`RESPONSE_SCHEMA` is the strict model-generation contract, which excludes the
worker-authored record field. `PUBLISHED_RESPONSE_SCHEMA` describes the enriched
result. Raw model responses remain under `attempt-N/response.json`; the complete
published result is saved as run-level `response.json` and in the database run
result. `max_published_bytes` (default 1 MiB) bounds enriched output independently
of `max_response_bytes`, which bounds the model response. Oversized published
results fail explicitly and can be reduced through the correction loop.

The worker resolves references against the exported tenant bundle. It rejects
unknown IDs, entity values that do not match their cited source, and quoted facts
that differ from the evidence. Suspicious-pattern observations require verified
facts and an alternative explanation. Other categories explicitly distinguish
coverage/configuration/data-quality concerns from suspicious activity. Confidence
describes support for the observation, not the probability of fraud.

Observations can be returned without proposals. Each proposal links to its
supporting `observation_ids`. The worker also exports `observations.json` so the
finding list can be inspected independently. This is stored in the run's JSONB
result and attempt history; AI Assist additionally maintains indexed observation/evidence/entity read projections.

Rule scores remain additive `score_modifier` values. Each rule must include
`score_justification` with evidence, magnitude/relative-weight reasoning, reference
rule IDs, the outcome it reaches alone, calibration status, and limitations.
Every scenario definition must explain approve, review, block-and-review and
decline boundaries, and provide a calibration explanation plus outcome examples.
Examples include no matched rules and all matched rules; the worker independently
checks totals and resulting actions using the same comparison order as Go.

Default configurable proposal guardrails:

```json
"scoring_policy": {
  "policy_id": "reviewer-guardrails-v1",
  "minimum_positive_rule_score": 10,
  "minimum_review_threshold": 10,
  "preserve_unchanged_legacy_values": true
}
```

New positive scores of 1, 2 or 3 are rejected. New or changed zero-score rules
are also rejected. Smaller legacy scores/boundaries may only be carried forward
unchanged when permitted by the policy; active rules are never rescaled by this
worker. Negative contributions need explicit mitigating reasoning. New boundaries
must be strictly increasing. Deliberately unreachable block/decline bands need
an explanation of why this proposal is limited to review.

`scoring_analysis.json` records computed standalone rule outcomes, no-hit/all-hit
totals, theoretical score bounds, and exact outcome intervals. The same analysis
is saved with proposal validation. It is arithmetic validation, not a historical
replay or proof that rule conditions can match together. Claims of alignment to
existing scales require actual supplied rule/scenario references. Without labeled
outcomes, new weights remain provisional; textual justifications and minimum
score guardrails do not establish empirical calibration or fraud effectiveness.

Old schema-1/schema-2 artifacts are retained unchanged. They are not silently rewritten
with invented evidence or retrospective score justifications. Rerun the worker
to obtain the structured format and guardrail checks.

The Go helper obtains the tenant model using the existing signed data-model
client. It returns the actual function catalog and validates unpublished
definitions with the same `ValidateNode` and aggregation-policy logic used by
the decision engine. Archived references are excluded from candidate validation.
Exported catalog examples normalize legacy `name` properties to `function`
recursively while preserving literal data. The review instructions also cover
aggregate filters, bounded event windows, current-record counting, currencies,
null handling, operand types and boolean rule results. These instructions guide
generation; backend validation and later behavioral testing remain authoritative.

The worker checks response shape, AST resource bounds, evidence references,
baseline identities and rule preservation first. All formulas and the trigger
must be boolean, and score thresholds must be ordered.

### Compact expressions and per-item correction (response schema 5)

The model answers `adaptation_review_v5`: rule `formula` and scenario
`trigger_formula` are compact expression text (the setup assistant's form,
`adaptation_review/expression_text.py`), expanded by the same parser into the
canonical AST the Go contract validates. Version-4 answers (`formula_json` /
`trigger_formula_json` AST JSON strings) are still accepted. Stored results keep
the version-4 layout the approve path reads, plus `formula_text` /
`trigger_formula_text`, `response_schema_version` and `dropped_items`;
fingerprints come from the AST, so both versions deduplicate together. The
evidence bundle shows existing rules, triggers and catalogue examples in compact
text where the rendering is exact. Codex CLI receives the same schemas with an
unchanged invocation.

Each observation, the revision responses and each proposal are validated as
separate items. A correction attempt (`adaptation_review_correction_v5`) sends
back only the failing items with their findings (expression errors name the
character position and a snippet) and merges the replacements by index. After
the last attempt, items still failing are dropped (with proposals citing a
dropped observation), listed on the run result and shown under "Dropped during
validation" in AI Assist. Caps per response: 3 proposals, 12 observations,
10 new rules per proposal; a truncated full response is retried with 1, 6 and 6.
The per-item helpers are shared with the setup assistant
(`adaptation_review/model_items.py`). Details:
[Running and understanding the reviewer](docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md),
sections 7 and 8.

Invalid items and the backend errors are persisted and returned to the model
for correction. Operational failures (database, model-service authentication,
subprocess timeout/exit) stop the run instead of being disguised as AST errors.
Model snapshot changes abort the review. Live pointers are rechecked under short
locks before saving revisions of existing scenarios.

Leases are renewed during subprocess calls. An expired worker cannot commit.
The next lease owner marks abandoned running records failed. Failed runs (no
valid item left) do not advance the checkpoint; dropped items are not stored as
proposals. A successful response with zero
proposals is valid. Exact duplicate configurations are suppressed across runs;
the new run still retains its response and evidence.

Exit codes: `0` completed/collected/up-to-date, `1` failed, `2` tenant lease busy
or lost. Inspect `core.adaptation_runs`, `core.adaptation_attempts`, and restricted
run artifacts for diagnostics. Scheduler logs avoid dumping payloads or secrets.

## Detailed run logs

Every invocation writes structured JSON events to stderr and to
`<artifact_directory>/<tenant>/invocations/<invocation-id>/events.jsonl`.
Events after a run is claimed are also saved under its run directory.
Each event has a UTC timestamp, tenant/run identifiers and an event name.

The log records database connection and query timings, returned-row limits,
hourly source counts, model revision/catalog size, evidence bytes and sample
counts, historical coverage, each Codex attempt, ten-second subprocess progress,
validation verdicts, correction attempts, inserted/suppressed proposals and
whether the checkpoint advanced. Failed stages record the error type. SQL
parameters, credential values and raw transaction bodies are omitted.

| Run artifact | Contents |
| --- | --- |
| `events.jsonl` | Stage-by-stage metadata and timings |
| `manifest.json` | Window, evidence hash/size, sample counts and coverage limitations |
| `evidence.json` | Exact bounded input bundle |
| `response.json` | Published result with source request/transaction and evaluation details attached |
| `observations.json` | Validated structured finding list, including entity IDs and quoted facts |
| `scoring_analysis.json` | Computed score totals, standalone outcomes and outcome boundaries |
| `contract-N/stdout.log` | Backend model/catalog or validation response |
| `attempt-N/stdin.txt` | Exact instruction block and inline input sent to Codex (`codex_cli`) |
| `attempt-N/stdout.log` | Codex JSONL events, including reported token usage (`codex_cli`) |
| `attempt-N/stderr.log` | CLI diagnostics (`codex_cli`) |
| `attempt-N/request.json` | Provider request body without credentials (`openrouter`, `bedrock`) |
| `attempt-N/provider-response.json` | Provider response envelope with usage (`openrouter`, `bedrock`) |
| `attempt-N/provider-error.json` | HTTP status and error code/type only (`openrouter`) |
| `attempt-N/response.json` | Raw model response, before authoritative record details are attached |
| `attempt-N/validation.json` | Independently checked verdict and reported usage |
| `attempt-N/correction.json` | Failing items and their errors supplied for correction (or the previous errors when a full response is requested again), when applicable |
| `result.json` | Completion status, attempt/proposal counts and checkpoint result |
| `failure.txt` | Detailed traceback for failed runs; restricted artifact only |

Input is supplied inline as well as saved in files, so Codex can review it with
shell and application tools disabled by a configured launcher/feature flags.
`max_response_bytes` bounds the final response; `max_log_bytes` separately bounds
each subprocess stdout/stderr log (default 4 MiB). Reported token usage is saved
with each attempt; these limits do not implement a monetary spending cap.

For live monitoring in PowerShell:

```powershell
Get-Content '<artifact-directory>/<tenant>/<run-id>/events.jsonl' -Wait
```

In a POSIX shell use `tail -f` on the same file. Evidence, prompts, response
events and tracebacks can contain sensitive application data; keep the artifact
root restricted even though shared progress logs contain metadata only.

## Database ownership and access contract

Python is part of the decision-engine worker, not a separate application database
or an independent owner of scenarios. It mutates only `core.adaptation_*` tables.
Owner migrations remain in the respective services.

Documented read dependencies:

| Owner | Tables/contract | Usage |
| --- | --- | --- |
| Decision engine | `core.scenarios`, `scenario_iterations`, `rules`, `decisions`, `rule_executions`, `investigator_reviews` | Current definitions, sampled historical definitions, hourly results and adjudication |
| Decision engine (monitors) | `core.monitors`, `monitor_signals`, `monitor_signal_observations` (including `revised_at` and `original_*`, decision-engine 000044) | Detection signals as evidence (`monitor_signals`, evidence id `monitor_signal:<id>`), at most `history_limit`. Each is reconstructed as of the window end (`as_of`), with the rules of decision-engine's case-evidence route. A signal not resolved by then is `open`. `last_window_end`, `observed`, `expected`, `statistic` and `threshold` come from the latest observation ending by then. `windows_breached`, `peak_observed` and `last_breach_window_end` come from the breached observations ending by then, with an observation's first values when a late-data revision changed it later. `summary`, `evidence` and `case_id` are the latest values. |
| Decision engine (rule performance) | `core.rule_performance_hourly`, `core.rule_performance_rollup_state`, `core.case_decision_facts`, `core.case_training_states`, function `core.rule_performance_score_band` (decision-engine `rule_performance` migration; `case_training_states` from `open_case_training_exclusion`) | Investigator case outcomes per rule over the analysis period (`rule_outcomes`; evidence ids `rule_outcome:<scenario_id>:<rule_id>`, `anomaly_outcome:<scenario_id>:<alias>:<band>`, `scenario_outcome:<scenario_id>`), with the counting rule of the rule performance API, up to the rollup watermark. Precision only with at least 20 resolved cases. Each list at most `rule_outcome_limit` rows, reads bounded by `metadata_limit`. See the reviewer guide "Investigator case outcomes per rule". |
| Ingestion | `core_ingestion.ingestion_audit` | Timestamp-bounded audit events and allowlisted example payloads |
| Data model | Signed `/v1/tenants/:tenantId/data-model` through the Go client | Current model and revision |

Provision a least-privilege database role with schema usage, SELECT on the read
dependencies and adaptation tables, INSERT/UPDATE on state/runs/summaries,
INSERT on attempts/proposals/revisions, and no write privileges on application
business tables. The worker reads proposal feedback but does not author human
feedback. Do not grant application-owner or migration privileges to this role.
The operator selects tenants explicitly; there is no public worker endpoint.

## Runtime isolation and retention

The Codex child receives an allowlisted environment with its dedicated home and
authentication. Database URLs and platform signing variables are removed. User
Codex configuration/rules are ignored and a separate run directory contains the
evidence. This is credential/environment separation, not a filesystem security
boundary: provision a dedicated runtime account and an OS/container boundary
that prevents the Codex process from reading application keys elsewhere on the
host. A configured Codex launcher can provide that boundary. Do not mount the
application secret directory into that runtime.

Artifacts contain sensitive examples and model output. Restrict the artifact
root and Codex home before running; POSIX child directories use mode 0700 and
Windows deployments require appropriate inherited ACLs. Artifacts and database
history are retained for audit; configure a reviewed retention/archive policy.
`--ephemeral` disables CLI session rollout persistence, not worker evidence.

## Tests and current limits

```sh
python -m unittest discover -s tests -v
```

Set `ADAPTATION_TEST_DATABASE_URL` to an isolated PostgreSQL administrator
connection to enable integration tests. They create and drop a uniquely named
database and never fall back to `DATABASE_URL`. They apply real owner migrations
and exercise leases, isolation, rollback, deduplication, overlap, and a synthetic
200,000-ingestion day. Go checks run from the service root:

```sh
go test ./internal/service ./cmd/adaptation-contract
go vet ./internal/service ./cmd/adaptation-contract
```

These tests do not establish production latency or full business-pattern
coverage. Real peak-hour query plans, larger rule fan-out, model compatibility,
Codex authentication/runtime isolation, budget selection and a first supervised
tenant run remain deployment checks. No real application data has been sent to
Codex during implementation, and no running application migrations were applied.
