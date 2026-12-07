# Hourly adaptation reviewer

For a step-by-step explanation of the local demonstration, application setup,
hourly processing, validation and output, read
[Running and understanding the reviewer](docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md).

The endpoints, review workflow and AI Assist screens follow the
[AI Assist API and frontend implementation plan](docs/AI_ASSIST_API_AND_FRONTEND_IMPLEMENTATION_PLAN.md).

This decision-engine-owned Python worker collects bounded hourly evidence, calls
two specialized `codex exec` sessions, validates proposals with the existing Go AST
validator, and sends errors back to the responsible agent. Each agent has up to
three total attempts by default. It stores pending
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

## Observation and proposal agents

Python explicitly coordinates two sequential, independent Codex sessions:

1. **Observation agent:** receives the frozen evidence bundle and returns findings,
   cited facts, entities, limitations and preliminary next actions. Python validates
   its schema, citations and source values before handing findings to the next agent.
2. **Proposal agent:** receives the same original evidence plus the validated
   observation response. It authors up to three proposals, responds to human revision
   requests, and supplies a final next action for every observation. It cannot
   rewrite findings or invent new observation IDs. Python merges only those next
   actions, the overall summary, proposals and revision responses; it retains both
   agents' limitations and checks the complete response with the existing validators.

Shared language/evidence instructions are in `adaptation_review/instructions.txt`;
role instructions are in `observations.txt` and `proposals.txt`. This uses separate
CLI invocations controlled by Python, rather than model-selected native delegation.
Both stages use the existing credential filtering, sandbox options and lease
heartbeats. No agent writes application tables. Final schema version 4 and the
human approval workflow remain unchanged; no new database migration is required.

`max_attempts` now limits attempts **per agent**, including its first call: default
three each, at most six calls per review. A successful first pass uses two calls.
Proposal corrections reuse the validated findings and never rerun observation
generation. Failure in either stage prevents completion and checkpoint advancement;
the worker does not publish partial findings from an unsuccessful review. Even an
empty observation list proceeds to the proposal stage so revision requests receive
explicit responses.

`codex_timeout_seconds` still caps each child process at 300 seconds by default.
`codex_total_timeout_seconds`, default 900, sets one elapsed deadline from the first
agent call; later calls and corrections share the remaining time, including time
spent validating between calls. `max_prompt_bytes`, default 1572864 (1.5 MiB), bounds
each complete prompt, including evidence, validated findings and correction context.
`max_response_bytes` bounds each role's response **and** the combined raw response;
`max_published_bytes` separately bounds source-enriched output. These operational
bounds are not a monetary cap. Budget for two agents and inspect usage before
enabling a deployment.

Attempt numbers remain unique across the run. Each attempt's validation and safe
progress include `agent` and `stage_attempt`; `attempt-N/agent.json` identifies its
role. Proposal attempts additionally retain `validated-observations.json`. Run
completion reports include `agent_attempts`, aggregate token `usage`, and validation
`usage_by_agent`/`total_usage` including failed validation attempts. Historical
single-agent artifacts are left intact.

## Prerequisites

- Python 3.11 or newer and the dependencies in `requirements.txt`.
- Go compatible with the service's `go.mod`, to build `cmd/adaptation-contract`.
- A pinned Codex CLI supporting the flags used in `process.py`; the CLI inspected
  during implementation was 0.156.1. Runtime compatibility must be verified on
  the deployment host.
- The existing shared PostgreSQL database and data-model API.
- A dedicated `adaptation-review` signing identity with `models:read` only.
  This profile is registered in `backend/platform-auth/services.json`. Use the
  existing key provisioning/rotation workflow, distribute the updated public
  key ring to the data-model API, and configure host-specific key file paths.
  No keys or deployment state are changed by installing this code.
- A dedicated Codex home with automation authentication already provisioned.
  Use `CODEX_API_KEY` for the invocation or supported saved CLI authentication.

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
decision-engine migrations through `000033_adaptation_minute_ranges` using their
existing migration commands, after data-model migrations. Do this through the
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
and checkpoint and record manual/scheduled/command-line trigger sources. Custom UTC ranges use
whole-minute precision from 1 minute to 24 hours, such as 12:10?12:30. Manual
samples and `statistics.requested_window` use the exact selected bounds; historical
summaries remain full aligned hours, excluding a partial final hour. Automatic
scheduling and its checkpoint remain hourly.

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
- Exceeding metadata/context/output budgets is an explicit failure. Nothing is
  silently dropped to turn an incomplete operation into success. Bounded sample
  history is labeled as truncated where applicable.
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

`OBSERVATION_RESPONSE_SCHEMA` and `PROPOSAL_RESPONSE_SCHEMA` are the strict
role-specific model-generation contracts. `RESPONSE_SCHEMA` checks the merged
result and excludes the worker-authored record field. `PUBLISHED_RESPONSE_SCHEMA`
describes the enriched result. Raw model responses remain under `attempt-N/response.json`; the complete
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
baseline identities and rule preservation first. Rule ASTs are serialized JSON
strings in the model response so the output schema can express arbitrary named
AST arguments; they are parsed and validated before persistence. All formulas
and the trigger must be boolean, and score thresholds must be ordered.

An invalid response and the backend errors are persisted and returned to Codex
for correction. Operational failures (database, model-service authentication,
subprocess timeout/exit) stop the run instead of being disguised as AST errors.
Model snapshot changes abort the review. Live pointers are rechecked under short
locks before saving revisions of existing scenarios.

Leases are renewed during subprocess calls. An expired worker cannot commit.
The next lease owner marks abandoned running records failed. Invalid proposals
and failed runs do not advance the checkpoint. A successful response with zero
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
| `attempt-N/agent.json` | Agent role for this globally numbered attempt |
| `attempt-N/validated-observations.json` | Validated handoff, present for proposal attempts |
| `attempt-N/stdin.txt` | Shared/role instructions and inline input sent to Codex |
| `attempt-N/stdout.log` | Codex JSONL events, including reported token usage |
| `attempt-N/stderr.log` | CLI diagnostics |
| `attempt-N/response.json` | Raw model response, before authoritative record details are attached |
| `attempt-N/validation.json` | Agent, stage attempt, independently checked verdict and reported usage |
| `attempt-N/correction.json` | Previous response and errors supplied for correction, when applicable |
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

The agent tests include a two-stage simulation using real local child processes
with scripted model/contract responses. They cover role boundaries, handoff,
correction routing, usage, deadlines and output limits without contacting Codex or
a database. This does not verify live generation quality or deployment isolation.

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
