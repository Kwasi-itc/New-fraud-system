# Running and understanding the adaptation reviewer

This guide explains the scripts as implemented, from starting a run to reading
its observations and proposals. It covers the current Windows development setup
and the steps needed to run against application data.

The reviewer is a scheduled Python program that reads fraud-system evidence,
asks Codex to identify useful findings and propose rule changes, validates the
response, and saves pending proposals. A successful run can also return findings
without proposing a rule change.

The output is a **proposal for human review**. The implemented **AI Assist** workspace
now displays runs, observations, evidence and proposals. Authorized human approval
creates an editable native scenario draft. Publishing remains an explicit action
in the existing scenario lifecycle. See [AI Assist operations](AI_ASSIST_OPERATIONS.md).

## 1. Which script should I run?

These entry points serve the local demonstration and the application reviewer:

| Entry point | Purpose | Data used | Codex called? |
| --- | --- | --- | --- |
| `.local/adaptation-test/run-smoke.ps1` | Exercise the complete flow on this development machine | Disposable synthetic database with 200,000 transactions | Yes, unless `-CollectOnly` is supplied |
| `python run_service.py` | Continuously discover and schedule all due active tenants; see the [service guide](RUN_AS_A_SERVICE.md) | The configured shared application database | Yes, unless collection-only/local-check mode is supplied |
| `python run_review.py TENANT_UUID` | Launch a tenant review with configured runtime settings; see the [tenant job guide](RUN_TENANT_JOB.md) | The shared application database selected by the environment/configured environment file | Yes, unless `--collect-only` or local-only `--check` is supplied |
| `python -m adaptation_review` | Run the actual reviewer for a specified tenant | The shared application database selected by `DATABASE_URL` | Yes, unless `--collect-only` is supplied |

The PowerShell launcher wraps the Python test fixture. The Python package is the
worker that a scheduler will invoke in deployment.

The files under `.local/` are local development helpers and artifacts. They are
ignored by Git and are not portable installation assets. The maintained worker,
configuration example, and tests live in `backend/decision-engine-service/tools/adaptation-review`.

## 2. Run the local demonstration now

Open PowerShell in the workspace that contains `New-fraud-system`, then run:

```powershell
Set-Location .\New-fraud-system
powershell -NoProfile -ExecutionPolicy Bypass -File .\.local\adaptation-test\run-smoke.ps1
```

If your terminal is already in `New-fraud-system`, run just the second line.

This command uses the existing local fixture, helper executable, Python
dependencies, Docker Desktop, and signed-in Codex installation. The launcher
checks for these local files:

```text
.local/adaptation-test/smoke.py
.local/adaptation-test/bin/adaptation-contract.exe
.local/adaptation-python-deps/
```

The fixture expects Codex at the current user's
`AppData/Local/Programs/OpenAI/Codex/bin/codex.exe` and uses the current user's
saved `.codex` authentication. These are development-machine assumptions. The
application worker supports its own configured executable and Codex-home paths.

To test collection without a model call:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\.local\adaptation-test\run-smoke.ps1 -CollectOnly
```

To select a Python executable explicitly:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\.local\adaptation-test\run-smoke.ps1 -PythonExecutable 'C:\path\to\python.exe'
```

### What the demonstration does

1. Starts a PostgreSQL container with a generated name and a randomly assigned
   loopback port.
2. Creates an isolated test database, applies the required real owner migrations,
   and seeds the synthetic scenario, transactions, decisions, and rule results.
3. Starts a local fixture data-model HTTP server. It verifies signed requests
   from the real Go helper using a generated test signing key.
4. Runs the worker in collection-only mode and checks the payload allowlist.
5. Unless `-CollectOnly` was selected, runs the worker again with actual Codex and
   actual Go candidate validation.
6. Writes reports, readable JSON outputs, and detailed logs.
7. Drops the test database and removes its disposable container. The artifact
   files remain available for inspection.

It does not select either running application stack. The synthetic database is
explicitly configured by the launcher; the application `DATABASE_URL` is not used
as a fallback. Repeating the demonstration creates a new test session and dataset.
It does not build a continuous history across demonstration runs.

### Where to find the results

Every demonstration creates a timestamped directory:

```text
.local/adaptation-test/smoke-YYYYMMDDTHHMMSSZ/
  report.json
  summary.txt
  collect.events.jsonl
  review.events.jsonl          # full review only
  observations.pretty.json    # full review only
  proposals.pretty.json       # full review only
  scoring_analysis.json       # full review only
  model-http.jsonl
  artifacts/<tenant-id>/<run-id>/...
```

The timestamp uses UTC. In PowerShell, from `New-fraud-system`:

```powershell
$latestRun = Get-ChildItem .\.local\adaptation-test -Directory -Filter 'smoke-*' |
    Sort-Object Name -Descending |
    Select-Object -First 1
Get-Content -LiteralPath (Join-Path $latestRun.FullName 'report.json')
Get-Content -LiteralPath (Join-Path $latestRun.FullName 'observations.pretty.json')
```

For a collection-only session, inspect `collect.events.jsonl` and the nested
`evidence.json`; there are no model-generated findings or proposals.

The top-level readable `*.pretty.json`, test report, and test summary in a smoke
session are produced by `smoke.py`. The application worker also exports its own
readable comparison report and pretty files in each successful run directory,
as described in section 10.

The verified full run `smoke-20261130T143828Z` returned two observations and one
proposal, passed validation on its first attempt, and took about 111 seconds for
the Codex call. These are results from one synthetic run; future output, timing,
and token usage can differ. The regression suite also passed 40 tests.

## 3. How the components fit together

```mermaid
flowchart TD
    A[Scheduler or manual command] --> B[Python worker: select tenant and hour]
    B --> C[Read shared PostgreSQL evidence]
    B --> D[Go helper: fetch signed tenant model and function catalog]
    C --> E[Bounded evidence bundle]
    D --> E
    E --> F[Codex exec: observations and candidate definitions]
    F --> G[Python: response, evidence and scoring checks]
    G --> H[Go helper: validate candidate ASTs]
    G --> I[Correction context]
    H --> I
    I -->|Invalid output, attempts remain| F
    H -->|Valid| J[Attach exported transaction and evaluation records]
    J --> K[Save pending proposals, run result and checkpoint]
    K -. Future review API and UI .-> L[Human approval, rejection or revision request]
    L -. Stored feedback in later evidence .-> E
```

The diagram groups the steps by purpose. In the code, authoritative record
attachment happens after Python output checks and before the Go validation call;
the enriched response is saved only after all validation succeeds.

Python coordinates the process. PostgreSQL supplies evidence and retains state.
The Go helper supplies the system's model, AST functions and validation rules.
Codex proposes findings and changes based on the exported evidence.

## 4. Preparing an application-data run

The smoke test is already set up locally. An application-data run additionally
needs a healthy shared database, migrations, a provisioned signing identity, a
reachable data-model service, and an automation runtime.

The selected `postgres-dev` stack had WAL errors during the earlier readiness
check, and the adaptation migrations had not been applied there. The completed
tests used isolated databases. This guide does not imply that stack has since
been repaired, migrated, or enabled for scheduled reviews.

### 4.1 Install dependencies and build the Go helper

Requirements are Python 3.11+, the worker's Python requirements, and a Go toolchain
compatible with the decision service's `go.mod`. From `New-fraud-system`, on a
machine where Go is available:

```powershell
New-Item -ItemType Directory -Force .\.local\adaptation-review\bin | Out-Null
Push-Location .\backend\decision-engine-service
go build -o ..\..\.local\adaptation-review\bin\adaptation-contract.exe ./cmd/adaptation-contract
Pop-Location

Set-Location .\backend\decision-engine-service\tools\adaptation-review
python -m venv .venv
.\.venv\Scripts\python.exe -m pip install -r requirements.txt
Copy-Item .\config.example.json .\config.local.json
```

Run the remaining application commands from that worker directory. The Go
toolchain was not on this development machine's PATH during implementation; the
existing local smoke helper was built separately. The command above describes a
host with the required Go toolchain installed.

### 4.2 Prepare the database and model-service identity

Use the existing deployment/migration workflow to apply data-model prerequisites,
then ingestion migrations through `000004_adaptation_audit_window` and decision
migrations through `000030_adaptation_review_range`. The Python program does not run
migrations. These migrations belong to the services in the same logical database.

Provision the `adaptation-review` service signing identity with `models:read`,
and distribute its public key through the existing platform-auth workflow. A
database connection and a model-service signing identity are separate credentials.
The example configuration does not provision either one.

The database role needs the documented read access to decision/ingestion tables
and write access to worker-owned adaptation state. See the
[database access contract](../README.md#database-ownership-and-access-contract)
for the role's required scope. Keep migration privileges separate.

### 4.3 Configure paths and exported transaction fields

Edit `config.local.json`. All executable paths, the Codex-home path, and the
artifact-directory path must be absolute. Executables are JSON argument arrays:

```json
{
  "contract_command": ["C:/absolute/path/adaptation-contract.exe"],
  "codex_command": ["C:/absolute/path/codex.exe"],
  "codex_home": "C:/absolute/path/automation-codex-home",
  "artifact_directory": "C:/absolute/path/adaptation-artifacts"
}
```

This is an excerpt to merge into the copied configuration, not a replacement
for every setting. Forward slashes avoid escaping Windows backslashes in JSON.
Provision supported Codex authentication in the configured home, or supply
`CODEX_API_KEY` through the runtime's protected environment.

Choose `evidence_fields` for your actual data model. The shipped example exports
only `amount` and `currency`. To enable relationship and timing analysis, an
example for a compatible transaction model is:

```json
"evidence_fields": {
  "transactions": [
    "amount", "currency", "customer_id", "beneficiary_id",
    "created_at", "channel", "status"
  ]
}
```

Only include fields that exist and that the reviewer should receive. This is a
top-level field-name allowlist, not a nested-path redaction policy. Allowlisting
an object-valued field includes that field's exported value. If customer or
beneficiary fields are omitted, the model cannot reliably infer those
relationships from the request body. Include currency when exporting amounts.

### 4.4 Supply environment variables

Inject these into the worker process using your development or deployment secret
configuration. Values below describe what to supply; they are not real credentials:

| Variable | Meaning |
| --- | --- |
| `DATABASE_URL` | Shared PostgreSQL connection for the worker role |
| `DATA_MODEL_SERVICE_URL` | Data-model service URL reachable from the helper's runtime |
| `PLATFORM_AUTH_SERVICE_ID` | `adaptation-review` |
| `PLATFORM_AUTH_SIGNING_KEY_FILE` | Provisioned private signing-key file |
| `PLATFORM_AUTH_SIGNING_KEY_ID` | ID of that signing key |
| `CODEX_API_KEY` | Optional if supported saved CLI authentication is already configured |
| `AGGREGATE_PUSHDOWN_MODE` | Match the decision engine; helper default is `enabled` |
| `AGGREGATE_PUSHDOWN_AGGREGATES` | Match the decision engine; default is `count,sum,avg,count_distinct` |

The frontend URL `localhost:8088` alone is not the model-service or database
configuration. The worker does not read data through the frontend.

### 4.5 Start with collection, then review

Replace the example tenant UUID below with an existing tenant's UUID:

```powershell
$tenantId = '11111111-1111-4111-8111-111111111111'
.\.venv\Scripts\python.exe -m adaptation_review --config .\config.local.json --tenant $tenantId --collect-only
```

Collection-only mode still reads the database, calls the Go helper to retrieve
the tenant model/catalog, saves evidence, and updates hourly summaries. It skips
Codex, creates no proposals, and leaves the review checkpoint unchanged. It is
therefore a useful preview of the evidence rather than a read-only database run.

After inspecting that evidence, run the review:

```powershell
.\.venv\Scripts\python.exe -m adaptation_review --config .\config.local.json --tenant $tenantId
```

To deliberately start earlier, before this tenant has any completed checkpoint:

```powershell
.\.venv\Scripts\python.exe -m adaptation_review --config .\config.local.json --tenant $tenantId --start-at '2026-11-29T00:00:00+00:00'
```

`--start-at` must be an exact hour with an explicit timezone. It is used only
until the first successful review establishes a checkpoint. It does not reset
an existing checkpoint or force a replay of previously completed windows.

## 5. What one invocation does, step by step

1. **Load and validate configuration.** Reject unknown settings, invalid paths,
   unsupported window lengths, and invalid budgets. Require a nonzero tenant UUID.
2. **Create invocation logs and connect to PostgreSQL.** The current program uses
   one connection per invocation, with SQL and lock timeouts.
3. **Claim the tenant lease and choose an hour.** A lease is a time-limited claim
   stored in the database. A second worker for that tenant gets `busy`. Different
   tenants have separate lease rows.
4. **Fetch the model contract.** The Go helper makes a signed model-service call
   and returns model revision, supported rule functions, and aggregate policy.
5. **Collect evidence.** Recompute hourly summaries for the new hour plus overlap;
   load saved summary history, active rules/scenarios, bounded transaction
   examples, sampled evaluations, relevant historical definitions, and feedback.
6. **Save the exact evidence and manifest.** This records what the model could
   see, including coverage and sampling limitations.
7. **Ask Codex for structured output.** Supply the instruction file, JSON evidence,
   and response schema. Each attempt has its own artifacts and usage information.
8. **Validate locally and through Go.** Check observations, cited facts, scoring,
   scenario identities and ASTs. Send repairable output errors back to Codex if
   there are attempts left.
9. **Attach authoritative evidence records.** Use the frozen exported bundle to
   add transaction/request details and available evaluation results. These values
   are attached by Python; the model authors the explanations.
10. **Commit the successful result.** In a short transaction, recheck the lease
    and existing-scenario baselines, insert new pending proposals and immutable
    revisions, save the run result, and advance the checkpoint. Suppress exact
    duplicate configurations.
11. **Catch up if needed.** Repeat for the next hour, up to the configured maximum.
    Close the connection when the invocation ends.

Database locks used to claim work or commit results are not held while waiting
for Codex. The lease is renewed during long subprocess calls. A worker that loses
its lease cannot commit its result.

## 6. How hourly windows and 200,000 transactions per day work

The current implementation uses **60-minute processing windows**. The scheduler
controls when the program starts; `interval_minutes` currently must remain `60`.

With a five-minute delay, a run at **12:05 UTC** chooses the latest eligible hour
`[11:00, 12:00)` if there is no older unfinished checkpoint. The opening time is
included; the closing time is excluded. A row at exactly 12:00 belongs to the
next hour.

The delay gives recent writes time to arrive. With `overlap_hours: 2`, that run
recomputes these buckets and samples evidence from the same collection range:

| Bucket | Purpose |
| --- | --- |
| `[09:00, 10:00)` | Reconciliation overlap |
| `[10:00, 11:00)` | Reconciliation overlap |
| `[11:00, 12:00)` | New processing hour |

Its checkpoint advances to **12:00** after a successful review. At **13:05**, the
next new hour is `[12:00, 13:00)`, with overlap starting at 10:00. Existing summary
buckets are replaced, so their counts are not added twice.

If the scheduler runs at 12:03 with the default delay, the latest eligible end is
11:00, because `(12:03 - 5 minutes)` is rounded down to the hour. Starting more
often does not force the unfinished current hour to become eligible.

### All-row statistics, bounded examples

200,000 transactions per day averages about **8,333 per hour**. Actual peak-hour
volume can be higher. The worker does not send every transaction body to Codex.
It separates the input into:

| Input | How much is included |
| --- | --- |
| Hourly summary counts | All qualifying source rows within the collected buckets, grouped in SQL |
| Numeric ingestion summaries | Count, sum, min and max for allowlisted numeric payload fields, grouped by available dimensions including currency |
| Decision examples | Most recent decisions per outcome, `max(1, sample_limit // 4)` per outcome |
| Ingestion examples | Most recent successful events, up to `sample_limit` |
| Rule execution details | Batched results for the sampled decisions, subject to metadata budget |
| Scenario/rule definitions | Active definitions and historical definitions needed for sampled decisions |
| Human reviews and proposal feedback | Bounded histories with truncation indicators |

With `sample_limit: 120`, the decision slices are **30 approve, 30 review,
30 block-and-review, and 30 decline**, if those outcomes are available. If every
decision was approved, the export contains 30 decisions, not 120. Unused slots
are not reassigned. The 120 ingestion examples are a separate sample.

Summary counts describe the source population for the collected buckets; the
body examples are a recency-biased sample. The model can inspect relationships
in those examples, but it cannot claim to have checked every transaction's body.
Decision counts, ingestion-event counts and unique transaction counts are also
different quantities: updates, retries and multiple scenario evaluations matter.

The seven-day analysis and preceding 28-day baseline use **previously stored
summary buckets**. Each run does not rescan 35 days of raw transactions. On the
first run, only the selected hour and overlap are available unless history was
deliberately collected. Missing hours are unknown, not hours with zero activity.

Timestamp overlap catches late commits only within its range. It does not prove
complete capture of arbitrarily late data. Wider reconciliation and production
coverage checks remain operational work.

### What happens after downtime?

Suppose the checkpoint is 08:00 and the latest eligible end is 12:00. The default
`max_catchup_windows: 3` lets one invocation process:

```text
[08:00,09:00) -> [09:00,10:00) -> [10:00,11:00)
```

The next invocation starts at 11:00. Each hour is its own review and can make
up to three Codex attempts by default. Catch-up can therefore mean several model
calls in a single invocation. No hourly model call is made if the checkpoint is
already current.

## 7. What Codex receives and how it proposes changes

The instructions in [`instructions.txt`](../adaptation_review/instructions.txt)
define the review task. The worker supplies those instructions to `codex exec`
along with inline JSON evidence and a strict response schema. This is a CLI
instruction block; it is not a separate API `system` message configured by Python.

The bundle includes the selected window, coverage limitations, actual tenant
model and function catalog, current rules/scenarios, historical sampled
definitions, statistics, allowlisted examples, investigator case outcomes per
rule (`rule_outcomes`, below), and available human feedback.
Logs and payloads are treated as untrusted data rather than additional commands.

### Investigator case outcomes per rule (`rule_outcomes`)

`rule_outcomes` gives the model labelled evidence of how each rule performs. It
is read from the decision-engine rule performance read models (decision-engine
migration `*_rule_performance`, README "Rule performance") with the same
counting rule as the rule performance API, by
[`rule_outcomes.py`](../adaptation_review/rule_outcomes.py):

- `window`: the analysis period `[end - analysis_days, end)`, ending at the
  tenant's rollup watermark (`core.rule_performance_rollup_state.rolled_up_to`)
  when that is earlier, so execution counts and case outcomes cover the same
  decisions. `status` is `ok`, `no_rolled_up_hours` or `rollup_not_started`;
  `complete` says whether the rollup covers the whole period.
- `rules[]` (evidence id `rule_outcome:<scenario_id>:<rule_id>`): executions,
  hits, skipped, snoozed and the outcomes of the decisions the rule hit (sums
  of `core.rule_performance_hourly`), the rule's name, iteration and whether
  it is live, and `cases`.
- `anomaly_bands[]` (`anomaly_outcome:<scenario_id>:<alias>:<band>`): `cases`
  by anomaly score band (`core.rule_performance_score_band`).
- `scenarios[]` (`scenario_outcome:<scenario_id>`): each scenario's case totals.
- `cases`: `decisions_in_cases`, `cases`, `open`, `closed`, `confirmed_risk`,
  `false_positive`, `valuable_alert`, `closed_without_outcome`, `resolved`
  (confirmed_risk + false_positive), `precision` (confirmed_risk / resolved) and
  `precision_status` (`ok`, `insufficient_sample`, `no_resolved_cases`).
  `precision` is null unless at least 20 cases are resolved.

Case outcomes come from `core.case_decision_facts` joined to
`core.case_training_states`: the outcomes investigators set when closing cases
in the case manager. Within a scenario a case takes the newest state among its
decisions of the window and counts once for every rule (or band) that hit at
least one of them, so overlapping rules each receive the case. Open cases are
unlabelled. Without the case training-state feed, or before the first rollup,
there are no rows; the limitations tell the model that this means unknown, not
zero. Rows are ranked by resolved cases, then cases, then hits, and each list is
capped at `rule_outcome_limit`; all reads are bounded by `metadata_limit`, and
truncation sets `coverage.history_truncated.rule_outcomes`. Measured plans:
[rule-outcomes-query-plans.txt](rule-outcomes-query-plans.txt).

The worker asks for:

- A summary and limitations.
- Structured observations, including evidence, relevant entities, verified facts,
  an analyst explanation, alternatives and a recommended action.
- Up to three justified proposals, each either `new_scenario` or `revise_scenario`.

A revision identifies its existing scenario and the active iteration it was based
on. Existing rule identities must be retained; automatic removal of existing
rules is rejected. New scenarios have no existing baseline ID.

### Response format

The model answers `adaptation_review_v5` (`schema_version` 5, defined in
[`review_schema.py`](../adaptation_review/review_schema.py)). Every rule
`formula` and every scenario `trigger_formula` is a string in the **compact
expression text** that the tenant setup assistant also uses, for example
`and(eq($initiated_by, $approved_by), gte($amount, 5000))` or
`gte(agg('payouts', 'amount', 'SUM', where('client_id', '=', $client_id), within('created_at', 'PT1H')), 200000)`.
The same parser ([`expression_text.py`](../adaptation_review/expression_text.py))
expands the text into the canonical AST, and the Go adaptation-contract then
validates that AST exactly as before. A string that starts with `{` is read as
canonical AST JSON, so a construct without a compact form can still be written.

`schema_version` 4 answers (`formula_json` / `trigger_formula_json` canonical
AST JSON strings) are still accepted: stored attempts, replay files and any
provider still answering in that form keep working.

The stored run result and proposal content keep the version-4 layout that the
Go approve path and the UI read: `schema_version` 4 with `formula_json` /
`trigger_formula_json` (canonical AST JSON). They also carry the text the model
wrote (`formula_text` / `trigger_formula_text`), the answer's
`response_schema_version` and `dropped_items` (see section 8). A canonical AST
JSON string written by the model is kept verbatim. Proposal fingerprints are
computed from the parsed AST, so a definition has the same fingerprint (and is
deduplicated against the same proposal) whether it arrived as version 4 or 5.

**Codex CLI** receives the same version-5 and correction schemas as the API
providers. Its invocation (flags, sandbox, files, environment) is unchanged;
both schemas are closed objects with every property required, the form its
`--output-schema` option already handled for version 4. Keeping one response
format for every provider means one set of instructions, one parser and one
correction loop; the tests drive a fake `codex` executable through both
schemas and check that a version-4 answer is still accepted.

### Expression text in the evidence bundle

So that the model reads the form it writes, the bundle shows existing
expressions in compact text next to their canonical AST
([`review_bundle.py`](../adaptation_review/review_bundle.py)):
`active_rules[].formula_text`, `historical_rules[].formula_text`,
`active_scenarios[].trigger_formula_text`,
`historical_iterations[].trigger_formula_text` and
`contract.rule_functions[].example_text`. The canonical AST fields, row ids and
evidence ids are unchanged; the AST remains the authoritative value.

A text is added only when it is faithful: parsing it gives the AST back exactly
(compared as canonical JSON, so `1`, `1.0` and `true` stay distinct). Otherwise
the text field is absent and the model copies the canonical AST. Constructs
without a compact form:

- object constants, and a node with both `function` and `constant`;
- explicitly empty `children` / `named_children`;
- function names that are not identifiers (including the legacy operator name
  `>` used by the `ScoreComputation` and `Switch` catalogue examples) and
  named-child keys that are not identifiers;
- the reserved names `agg`, `where`, `within`, `true`, `false` and `null` used
  as function names;
- legacy node keys such as `name`, and lists nested deeper than the text depth
  limit.

The catalogue examples of `constant`, `ScoreComputation` and `Switch` therefore
have no `example_text`. The run log event `evidence.expressions` counts
rendered and canonical-only expressions. Property tests
([`tests/test_expression_render.py`](../tests/test_expression_render.py))
check `parse(render(ast)) == ast` over the demo scenario rules and features,
the setup fixtures, every function shape of the exported Go catalogue (a
fixture kept identical to the export by a Go test in `cmd/adaptation-contract`)
and seeded random trees, and that `render(parse(text))` is the normal form.

The subprocess uses read-only sandbox flags, a separate working directory,
ephemeral CLI sessions, ignored user configuration/rules, and an environment
that excludes the database URL and application signer variables. The local smoke
launcher additionally disables shell/application tools through its CLI options.
Deployment still needs an appropriate OS/container boundary: environment filtering
does not prevent a process from reading every host file it can otherwise access.

This process does not retrain a model or update model weights. Adaptation comes
from supplying fresh evidence and retained feedback on later invocations.

## 8. How AST validation and the correction loop work

There are several distinct checks:

| Check | What it establishes |
| --- | --- |
| Response schema | Required fields, supported categories and proposal shapes |
| Evidence checks | IDs exist in the export; quoted entity values and facts match their cited fields |
| Resource bounds | AST size/depth/node limits, response size and context limits |
| Proposal identity | Correct active baseline and preservation of existing rule identities |
| Scoring checks | Justifications exist; declared totals and outcomes match deterministic arithmetic |
| Go candidate validation | AST compatibility with the supplied tenant model, functions, types and aggregate policy |
| Commit-time checks | Worker still owns the lease and revision baseline is still active |

The Go helper calls the decision engine's `ValidateCandidateWithModel`, using
the existing `ValidateNode` and aggregate-policy logic. The model is fetched from
the data-model service rather than reconstructed by Python. Archived references
are excluded. Trigger and rule formulas must be boolean.

The instructions also explain aggregate filters, bounded windows, nulls, operand
types, currencies and whether to count the current record. Instructions guide the
model; the backend's validation result decides whether the candidate passes.

Validation is **per item**. The items of a response are each observation
(`observation-<index>`), the revision responses as a whole
(`revision_responses`) and each proposal (`proposal-<index>`). A repairable
failure follows this path:

```text
Attempt 1: full response (adaptation_review_v5)
  -> schema / expression / evidence / scoring / Go errors, per item
  -> save response and verdict
Attempt 2: original evidence + only the failing items with their findings
  -> adaptation_review_correction_v5: replacements keyed by index, or withdrawals
  -> merged into the kept items, whole set validated again
Attempt 3: as attempt 2, for the items still failing
After the last attempt: drop what still fails, store the rest
```

- An expression error names the field, the character position and a snippet
  around it, for example
  `definition.rules[0].formula ('Client burst'): expected ',' or ')' in the arguments of gte( opened at character 1; found the end of the text (character 105, line 1 column 105); near: ...within('created_at', 'PT1H')), 200000<HERE>`.
- The correction context (`task: replace_failing_items`) lists
  `failing_items` (item, index, errors), `replaceable_item_ids`, `kept_items`
  (names only) and the observation ids. Replacements for items that were not
  requested are ignored and recorded as attempt notes.
- After the last attempt every item that still fails is dropped, together with
  each proposal citing an observation that only a dropped item carried (cause
  `dependency`). The remainder is validated again and stored. A revision
  response whose proposal was dropped is removed too and its request stays open
  for a later run.
- `dropped_items` on the run result lists each removed item (`item_id`,
  `section`, `name`, `cause`: `invalid`, `dependency`, `cap` or `withdrawn`, and
  `reasons`); the limitations name them, and every stored proposal's validation
  carries them as `run_dropped_items`. The UI shows them under "Dropped during
  validation" on the run and on its proposals.
- If nothing valid remains (no proposal and no observation), or the response
  never became usable JSON of the right shape, the run fails as
  `validation_failed` and the checkpoint is unchanged.

**Caps per response.** At most 3 proposals, 12 observations and 10 new rules per
proposal (schema hard limits: 3 proposals, 20 observations, 100 rules).
Proposals and observations beyond the caps are dropped with cause `cap`; a
proposal adding too many new rules is an item error (`too_many_rules`).

**Truncation.** When a full response stops at the provider's output-token limit
it is retried as a full response with reduced caps (1 proposal, 6 observations,
6 new rules) and an output-budget note in the instructions. When a correction is
truncated, the next correction asks for half as many items. Each attempt uses
the provider's configured output budget and timeout (`max_tokens`,
`codex_timeout_seconds`; see `AI_ASSIST_MODEL_PROVIDERS.md`).

The default maximum is **three total attempts**, not three retries after the
first call. The same per-item machinery (records, JSON decoding with position,
model call, attempt record) is shared with the tenant setup assistant in
[`model_items.py`](../adaptation_review/model_items.py).

Database errors, authentication failures, subprocess timeouts and nonzero process
exits stop the run as operational failures. They are not sent to Codex as though
they were repairable AST mistakes. A changed model snapshot/aggregate policy also
aborts the review, so a fresh run can collect consistent context.

Passing AST validation means the candidate is acceptable to the validation
contract. It does not measure historical fraud detection, false positives, live
query latency, or whether every proposed rule combination occurs in practice.
Historical replay and behavioral evaluation remain separate work.

## 9. Scores, observations and the transaction details you see

### Scores are additive contributions

The current rule field is `score_modifier`: matched rules contribute to a total.
It is not a multiplier. The outcome checks use this priority:

```text
score >= decline threshold           -> decline
else score >= block/review threshold -> block_and_review
else score >= review threshold       -> review
else                                -> approve
```

For illustration, thresholds 50, 75 and 100 produce these bands:

| Total | Outcome |
| --- | --- |
| Below 50 | approve |
| 50 through 74 | review |
| 75 through 99 | block_and_review |
| 100 or more | decline |

These are illustrative values, not a required production scale. Codex must
justify every proposed rule contribution and all four outcome bands, explain
calibration limitations, and give no-hit/all-hit outcome examples. Python
independently computes the totals, standalone outcomes and bands.

The configured guardrails reject new positive scores below 10 and new review
thresholds below 10. Changed/new zero-score rules are rejected. Exact unchanged
legacy values may be retained when permitted by the policy. These checks do not
rescale active rules and do not establish that a chosen score is empirically
calibrated. Without suitable labels, new scores must remain provisional.

### Observations show both evidence and interpretation

Response schema version 4 separates the model's assessment from source records:

| Field | What to read it for |
| --- | --- |
| `details` | Concrete activity: amounts, timestamps, relationships and recorded results |
| `analysis` | How the model connects those facts to current rule behavior and uncertainty |
| `why_suspicious` | Why the finding warrants attention, or why it is a coverage/configuration concern |
| `relevant_entities` | Actual IDs and the exported fields supporting them |
| `evidence[].explanation` | What that particular cited record demonstrates |
| `evidence[].record` | Source details attached by the worker |
| `facts` | Quoted values checked against exact exported field paths |
| `alternative_explanations` | Plausible legitimate or non-fraud explanations |
| `limitations` | What the evidence does not establish |
| `recommended_action` | Suggested investigation or follow-up |

A decision record includes transaction identity, exported normalized request
fields, original model revision when available, outcome, score, evaluated time,
historical scenario thresholds, and exported rule-execution results. It shows the
saved evaluation input rather than fetching today's mutable transaction state.
An ingestion record shows its exported audit payload and mode; PATCH payloads
may be partial. It has no invented linked evaluation.

An evidence ID is a reference key. The attached `record` is what makes its actual
transaction and evaluation details visible. The model does not generate those
record snapshots. Unknown IDs and mismatched quoted facts fail validation.

These bodies are the stored normalized, allowlisted projections. They are not a
promise of the original raw HTTP bytes. Payloads over the per-record export limit
are explicitly marked omitted, and full evaluation value trees remain excluded.
Only rule results present in the bounded export can be shown.

For example, the verified synthetic output described repeated 9,000 USD transfers
from the same customer to the same beneficiary, approved with score zero while
the individual amount-above-10,000 rule returned `no_hit`. Its assessment was that
the observed repetition warrants a bounded velocity check; it did not establish
fraudulent intent. This connects actual evidence to a specific rule gap.

## 10. What is returned, saved and logged?

### Terminal output

Standard output contains small status JSON objects, not the entire proposal body.
A completed review looks like this, with illustrative IDs:

```json
{
  "status": "completed",
  "run_id": "<run-uuid>",
  "response_schema_version": 5,
  "observations_returned": 2,
  "proposals_returned": 1,
  "attempts": 1,
  "dropped": 0,
  "validation_warning_count": 1,
  "proposals_inserted": 1,
  "duplicates_suppressed": 0,
  "checkpoint_advanced": true
}
```

`proposals_returned` is the number in the model response. `proposals_inserted`
can be smaller because exact duplicate configurations are suppressed. A
successful result with zero proposals is valid. In that case the reviewer is
instructed to explicitly explain in `summary` why no new proposal is recommended,
what evidence is missing, and which current rules already cover the observed
activity. This comment is retained in the saved result, readable report and run
details. The reviewer should recommend keeping current rules where the evidence
supports that decision, while still reporting skipped checks or configuration
issues. No proposals does not certify that every current rule works correctly.

Configuration findings and draft proposals are different outputs. A finding can
identify a missing time bound, ambiguous function alias or failed enrichment
without establishing the exact executable correction. Check the saved attempt
responses to distinguish "Codex generated zero proposals" from "a generated
proposal failed validation."

The reviewer instructions assess targeted configuration repairs separately from
new fraud patterns or score calibration. Sparse history is not a blanket veto on
a deterministic formula correction supported by an active definition and its
stated intent. Such a revision should preserve unrelated rules, weights and
thresholds, cite the baseline and describe the testing still required. A changed
formula with retained points may use `aligned_with_existing_scale` and actual
rule references; it cannot claim `unchanged_existing` for that rule. All evidence,
AST and scoring checks remain enforced. If a finding still has no draft, its
recommended action must explain the specific missing prerequisite or unresolved
choice, rather than merely citing missing history. Zero proposals remains valid
when there is no justified executable change. Existing reports are immutable;
these instructions take effect on subsequent reviews.

An invocation can print one result per processed hour and can finish with
`{"status":"up_to_date"}` after catching up. That last line does not mean the
earlier hours were skipped. Inspect the invocation's `result.json` for its run list.

| Exit code | Meaning |
| --- | --- |
| `0` | Completed, collection completed, or already up to date |
| `1` | Runtime/validation failure handled by the worker |
| `2` | Tenant lease busy/lost; command-line parsing errors can also use this code |

Structured progress events go to stderr. A scheduler should capture stdout,
stderr and the exit code rather than treating the presence of stderr as failure.

### Normal worker artifact paths

```text
<artifact_directory>/<tenant-id>/
  invocations/<invocation-id>/
    events.jsonl
    result.json
  <run-id>/
    events.jsonl
    manifest.json
    evidence.json
    evidence.pretty.json
    response.json
    published-response.schema.json
    observations.json
    observations.pretty.json
    proposals.pretty.json
    review-report.json
    scoring_analysis.json
    result.json
    contract-1/...
    attempt-1/...
    failure.txt                # if a failure was recorded
```

| Artifact | Purpose |
| --- | --- |
| `manifest.json` | Window, evidence hash/bytes, model revision, sample counts and coverage |
| `evidence.json` | Exact exported input bundle |
| `evidence.pretty.json` | Readable copy of that input bundle |
| `review-report.json` | Combined input, persisted output, final validation, completion summary and UI lookup IDs |
| `observations.pretty.json`, `proposals.pretty.json` | Readable lists from the persisted output |
| Run-level `response.json` | Complete published response with attached transaction/evaluation records |
| `observations.json` | Standalone observation list from that published response |
| `published-response.schema.json` | Contract for the enriched published result |
| `scoring_analysis.json` | Independently computed totals, rule impacts and outcome bands |
| `contract-N/stdout.log` | Go model/catalog response or candidate validation response |
| `attempt-N/stdin.txt` | Exact instructions and inline evidence sent to Codex |
| `attempt-N/stdout.log` | Codex JSONL events and available usage information |
| `attempt-N/stderr.log` | CLI diagnostics |
| `attempt-N/response.json` | Raw model response, before Python attaches evidence records |
| `attempt-N/validation.json` | Validation verdict, warnings and usage |
| `attempt-N/correction.json` | Prior response/errors supplied on a correction attempt |
| `result.json` | Small completion/failure summary |
| `failure.txt` | Detailed restricted traceback |

The completion JSON includes absolute paths under `files`, including
`files.report`. Compare that report with AI Assist using the same tenant/run and
the observation/proposal IDs in `ui_comparison`. Duplicate proposals can reuse
an earlier saved proposal with different explanatory wording; subsequent human
review and draft state are not refreshed in these completion-time snapshots.
See the [tenant job guide](RUN_TENANT_JOB.md#results-logs-and-failures) for the
comparison steps, collection-only behavior and export failure handling.

Watch a known run's progress from PowerShell:

```powershell
Get-Content 'C:\absolute\artifact-root\<tenant-id>\<run-id>\events.jsonl' -Wait
```

The events show query timings and row limits, hourly source counts, bundle size,
coverage, each attempt, ten-second subprocess progress, validation results, and
inserted/duplicate proposal counts. Progress events intentionally omit raw
transaction bodies and credentials. The evidence, prompts, response events and
failure artifacts can contain sensitive data; keep the artifact directory restricted.

### Database records

All these tables live in the existing shared application database:

| Table | Purpose |
| --- | --- |
| `core.adaptation_state` | Per-tenant checkpoint and temporary lease |
| `core.adaptation_runs` | Selected hour, status, frozen evidence, final result/error |
| `core.adaptation_attempts` | Immutable model responses and validation verdicts |
| `core.adaptation_hourly_summaries` | Replaceable hourly source buckets |
| `core.adaptation_proposals` | Pending proposal identity, status and configuration fingerprint |
| `core.adaptation_proposal_revisions` | Immutable versioned proposal content and validation |
| `core.adaptation_feedback` | Immutable human action, reason and explanation tied to a specific revision |

Observations remain in the frozen run result and attempt responses. Migration 28
also maintains indexed observation, evidence and entity tables for API lists/details.
Worker writes are confined to adaptation-owned state/history; proposal generation
does not edit active scenarios.

## 11. How approval/rejection feedback will affect later runs

The database contract and read side of this loop exist. Feedback records identify
the tenant, actor, proposal, exact revision, action and timestamp. Rejections and
revision requests require both a reason code and explanation.

When records are present, the collector includes bounded recent feedback and
proposal context in future evidence. Codex must cite referenced feedback and
explain its response to it. Exact duplicate executable configurations are
suppressed across runs.

For example, a future authenticated review API could record: "Reject: the customer
is a verified payroll processor; consider beneficiary novelty as well as count."
A later review would receive that context and could propose a more specific
condition, or return an observation with no executable proposal.

The Go decision service now provides authenticated feedback and approve-draft
commands through AI Assist. Feedback and status updates commit atomically;
approval also creates its draft and idempotency receipt in that transaction.
The worker prioritizes unresolved revision requests and records explicit linked
proposal, duplicate, or no-change outcomes using response schema 4. Use these
commands rather than ad hoc database status changes. Similarity matching beyond
exact fingerprints and historical replay remain pending.

## 12. Scheduling and configuration reference

The program exits after processing its bounded workload. It does not stay alive
and wait for the next hour. No scheduler is installed automatically.

For Linux deployment, after provisioning its paths, environment and runtime:

```cron
5 * * * * cd /opt/fraud/adaptation-review && /opt/fraud/adaptation-review/.venv/bin/python -m adaptation_review --config /etc/fraud/adaptation-review.json --tenant TENANT_UUID
```

This starts the program at minute five of every hour in the scheduler's timezone.
Configure that timezone deliberately; processing boundaries themselves use UTC.
Use an administrator-managed environment file or equivalent secret injection.
On Windows, Task Scheduler should invoke the virtual environment's Python with
the same arguments and the worker directory as its working directory. Each tenant
requires an explicit invocation; there is no automatic all-tenant discovery.

| Setting | Default | Effect |
| --- | --- | --- |
| `interval_minutes` | `60` | Processing bucket size; only 60 is currently supported |
| `ingestion_delay_minutes` | `5` | Delay before rounding down to the latest eligible hour |
| `overlap_hours` | `2` | Previous buckets recomputed alongside the new hour |
| `analysis_days` | `7` | Recent summary comparison period |
| `baseline_days` | `28` | Summary period preceding the analysis period |
| `sample_limit` | `120` | Ingestion sample cap and basis for per-outcome decision caps |
| `history_limit` | `50` | Limits bounded human-review/feedback/proposal histories |
| `metadata_limit` | `2000` | Bounds definition/result rows and summary dimensions. Rule executions beyond it are not read (`no_hit` results first) and `coverage.history_truncated.rule_executions` is set |
| `rule_outcome_limit` | `200` | Rows of each `rule_outcomes` list (`rules`, `anomaly_bands`, `scenarios`), best-labelled first; 1 to 2000. Truncation sets `coverage.history_truncated.rule_outcomes` |
| `max_bundle_bytes` | `524288` | Maximum evidence JSON size: 512 KiB. Lower-priority evidence is trimmed to fit and recorded in `coverage.budget` (see below) |
| `max_response_bytes` | `262144` | Maximum raw model response: 256 KiB |
| `max_published_bytes` | `1048576` | Maximum enriched response: 1 MiB |
| `max_log_bytes` | `4194304` | Maximum configured Codex stdout/stderr log size per file: 4 MiB |
| `max_attempts` | `3` | Total model attempts per hourly review |
| `codex_timeout_seconds` | `300` | Timeout per Codex subprocess |
| `sql_timeout_seconds` | `30` | Statement timeout for the worker database connection |
| `max_catchup_windows` | `3` | Maximum hours reviewed in one invocation |
| `scoring_policy` | Minimum new positive score/review threshold `10` | Generated-proposal guardrails |
| `evidence_fields` | `transactions: [amount, currency]` in the example | Payload fields exported to the model |

### Evidence byte budget

Row limits bound how many rows each query returns, not how many bytes they take.
Rule executions grow with sampled decisions times rules per scenario (120 sampled
decisions with 13 rules is about 1,500 rows, roughly 370 KB), and JSON payloads
such as monitor-signal evidence or proposal content have no fixed size. After
collection the worker fits the bundle to `max_bundle_bytes`. The procedure is
deterministic: the same input gives the same bundle. Content is trimmed lowest
priority first, and each step keeps as many rows as still fit:

1. `rule_executions`: `no_hit` results first, then the executions of the
   lowest-ranked decisions;
2. oversized per-row payloads (over 4 KiB): `monitor_signals[].evidence`,
   `prior_proposals[].content`, `feedback_proposals[].content` become
   `{"omitted": true, "reason": "evidence budget", "bytes": N}`;
3. `ingestion_examples` down to 12 rows, oldest first;
4. `decisions` down to 12 rows, round-robin across outcomes (decline,
   block_and_review, review, approve first), oldest first within an outcome;
5. `investigator_reviews`, `prior_proposals`, `monitor_signals` down to 10 rows,
   and `feedback` down to 10 rows (feedback that a revision request answers is
   always kept);
6. `statistics.groups`, baseline groups before analysis groups;
7. `rule_outcomes.anomaly_bands` down to 10 rows and `rule_outcomes.rules` down
   to 20 rows, least-labelled rows first (fewest resolved cases, then cases,
   then hits);
8. all remaining optional rows of steps 3–5;
9. the remaining `rule_outcomes` rows: anomaly bands, then rules, then scenario
   totals.

`rule_outcomes` is small aggregated evidence of investigator case outcomes and
the only basis for any precision statement, so its best-labelled rows are
trimmed last: only its long tail goes before raw examples and history are
emptied.

Space freed by a coarse step is then refilled, highest-priority section first.
Mandatory content is never trimmed: identity, window, contract, scoring policy,
coverage, `revision_requests` with their feedback, `active_scenarios`,
`active_rules`, `statistics.hourly_totals` and the `rule_outcomes` window and
counting notes. References stay consistent: rule
executions, historical iterations and historical rules follow the decisions
kept, `feedback_proposals` follow the feedback kept, and `evidence_ids` is
computed from the rows that remain, so everything a response can cite exists.

The bundle records the outcome in `coverage.budget` (`max_bundle_bytes`,
`collected_bytes` of the untrimmed sections, `trimmed`, `priority_order`,
`sections: [{section, collected, kept}]`, `payloads_omitted`). When anything is
trimmed it adds a limitation to `coverage.limitations`. The model sees both. They
are stored with the run's evidence, returned by the run details API (`coverage`),
written to `evidence.json` and `manifest.json`, and summarized in the
`evidence.budget` progress event. Only when the mandatory content alone exceeds
the budget does collection fail, with an error naming the bytes needed.

Context-size limits and timeouts are operational bounds, not a monetary spending
cap. Inspect actual token usage and account for catch-up and correction attempts
when setting the review cadence and budget.

## 13. Troubleshooting and recovery

| Symptom | Explanation and next step |
| --- | --- |
| `up_to_date` | No completed eligible hour remains after the checkpoint. Check delay and UTC boundaries. |
| `busy` | Another worker owns the tenant lease, or this worker lost it. Inspect tenant run state before retrying. |
| Missing `core.adaptation_*` relation | Required decision migration is not applied to the selected database. Use the normal migration workflow. |
| Missing model/signing configuration | Even collection-only needs the Go helper's authenticated model call. Check the supplied environment. |
| No useful transaction fields | Check `evidence_fields`, actual object-type name and payload-omission flags. |
| Fewer decision examples than expected | Sampling is capped independently per outcome; absent outcomes do not donate slots. |
| Thin baseline/history | Stored summary history has not yet accumulated. Check coverage; `--start-at` only affects initial bootstrap. |
| `validation_failed` | Read `attempt-N/validation.json`; all allowed model attempts failed output checks. |
| CLI timeout or exit failure | Read restricted `attempt-N/stderr.log` and progress events. Fix the runtime issue before rerunning. |
| Evidence trimmed (`coverage.budget.trimmed`) | Expected for busy tenants; see "Evidence byte budget". Raise `max_bundle_bytes` or lower `sample_limit` if important sections are trimmed. |
| Evidence/output budget exceeded | The mandatory evidence alone, or the model output, exceeded its budget. Inspect contract size and dimensions; intentionally adjust limits or scope. The worker fails explicitly. |
| Scenario/model changed during review | Run again with fresh evidence. A stale candidate is not committed. |
| Proposals returned but none inserted | The executable configurations may already exist; check `duplicates_suppressed`. |
| Application WAL/storage error | Resolve database health separately. Passing isolated smoke tests does not repair the application database. |

Normally, failures before successful final persistence leave the checkpoint
unchanged. Hourly summaries or attempts already saved can remain for audit and
be recomputed/reused as appropriate. An expired lease allows a later worker to
mark an abandoned running record failed and retry the uncompleted hour.

A failure after the database commit can still produce an invocation failure,
for example if a final artifact write fails. Inspect `checkpoint_advanced`,
`database_run_status`, and the database's run state before assuming no work was
saved. Earlier successful catch-up hours also stay committed if a later hour fails.

## 14. Reading the code and running tests

| File | Responsibility |
| --- | --- |
| [`__main__.py`](../adaptation_review/__main__.py) | CLI arguments, invocation lifecycle, catch-up and exit codes |
| [`config.py`](../adaptation_review/config.py) | Configuration validation and UTC window calculations |
| [`store.py`](../adaptation_review/store.py) | Leases, bounded SQL evidence collection, summaries and atomic persistence |
| [`process.py`](../adaptation_review/process.py) | Codex/helper subprocesses, credentials, timeouts, progress and usage |
| [`instructions.txt`](../adaptation_review/instructions.txt) | Review task, AST guidance, evidence and scoring instructions |
| [`schema.py`](../adaptation_review/schema.py) | Raw/published contracts, AST bounds and proposal conversion |
| [`evidence.py`](../adaptation_review/evidence.py) | Evidence references, verified facts and attached source snapshots |
| [`scoring.py`](../adaptation_review/scoring.py) | Score policy, justification checks and computed outcomes |
| [`runner.py`](../adaptation_review/runner.py) | Evidence-to-model-to-validation correction loop (per item) |
| [`review_schema.py`](../adaptation_review/review_schema.py) | Review response schemas (v5, correction, v4), per-item validation, caps, merge and stored form |
| [`review_bundle.py`](../adaptation_review/review_bundle.py) | Compact expression text of existing rules and triggers in the bundle |
| [`model_items.py`](../adaptation_review/model_items.py) | Per-item helpers shared by review and tenant setup |
| [`logging.py`](../adaptation_review/logging.py) | Structured stage events and redaction |
| [`cmd/adaptation-contract`](../../../cmd/adaptation-contract/main.go) | Go executable using the signed tenant model and real validation service |
| [`candidate_validation.go`](../../../internal/service/candidate_validation.go) | Validation of unpublished candidate definitions |

From the worker directory, with dependencies installed:

```powershell
.\.venv\Scripts\python.exe -m unittest discover -s tests -v
```

The database integration tests require `ADAPTATION_TEST_DATABASE_URL` pointing to
an explicitly isolated PostgreSQL administrator connection. They create and drop
their own uniquely named database and never fall back to `DATABASE_URL`. Without
that variable those integration tests are skipped; unit tests can still run.

The separate full smoke command in section 2 tests actual Codex output with the
real Go validator. Unit tests, database tests, and a synthetic model run address
different parts of the flow. Production peak-hour query plans, fraud effectiveness,
historical replay, and the human review/publishing workflow remain outside the
evidence established by those tests.
