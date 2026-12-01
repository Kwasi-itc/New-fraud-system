# Run the hourly reviewer for one tenant

`run_review.py` is the entry point for a manual run or a cron invocation. Once
runtime settings are provisioned, the tenant UUID is the only required argument.
It starts the existing worker once, forwards its output and exit status, and exits.
The worker selects eligible hourly windows using its persisted tenant checkpoint.
For automatic discovery and scheduling across all active tenants, use the
[managed service](RUN_AS_A_SERVICE.md) and `python run_service.py`.

## One-time setup

From `backend/decision-engine-service/tools/adaptation-review` on Windows:

```powershell
python -m venv .venv
.\.venv\Scripts\python.exe -m pip install -r requirements.txt
Copy-Item config.example.json config.local.json
Copy-Item env.example.json env.local.json
```

On Linux use `.venv/bin/python` to install requirements and `cp` to copy the files.
Build the Go contract helper and provision the signing identity and Codex runtime
as described in the [README](../README.md#prerequisites). Set the following:

- In `config.local.json`: absolute helper, Codex executable, Codex home and artifact
  paths; evidence field allowlists for your tenant object types; runtime budgets.
- In `env.local.json`: the shared PostgreSQL connection, reachable data-model URL,
  and the provisioned signing-key file and key ID. Replace every example value.
  Windows JSON paths need escaped backslashes or forward slashes.
- Provide Codex authentication in the configured home or set `CODEX_API_KEY` in the
  environment/JSON file. Match the decision engine's aggregate settings.

The signing identity needs the existing `models:read` service profile and a key
trusted by the data-model service. A disposable test key is insufficient for an
application run. The application database must be healthy and have ingestion
migration `000004` and decision-engine migrations through `000030`, with their
data-model prerequisites. This launcher does not provision keys or apply migrations.

`config.local.json` and `env.local.json` are ignored by Git. Restrict read access to
the runtime account because the environment file can contain credentials. The
example files contain placeholders only.

## Run with a tenant ID

From this directory:

```powershell
python run_review.py TENANT_UUID
```

Replace `TENANT_UUID` with the actual nonzero tenant UUID. From the repository root
(`New-fraud-system`) the equivalent command is:

```powershell
python .\backend\decision-engine-service\tools\adaptation-review\run_review.py TENANT_UUID
```

The launcher uses the adjacent `.venv` when available, otherwise the current
Python interpreter. It changes the child process directory automatically, so an
absolute launcher path works from any directory. Use `--python PATH` to select a
different interpreter.

Check local configuration and Python dependencies without calling PostgreSQL,
the model service or Codex:

```powershell
python run_review.py TENANT_UUID --check
```

Success prints JSON with `status: ready`, tenant, mode and runtime paths. This
checks local prerequisites; it does not establish database health, service
connectivity, signer authorization or Codex authentication.

To collect and persist evidence without calling Codex:

```powershell
python run_review.py TENANT_UUID --collect-only
```

Collection still needs PostgreSQL and the signed data-model API. It saves evidence
and summaries without advancing the review checkpoint, and does not require a
local Codex executable/home. Add `--check` to check this mode's local prerequisites.

For a deliberate initial history window:

```powershell
python run_review.py TENANT_UUID --start-at 2026-11-29T00:00:00Z
```

The timestamp must identify an exact UTC hour with an explicit timezone. It is
used only before the first completed checkpoint; it does not reset existing
progress. Default invocations review at most three eligible hours to bound catch-up.
Without it, a new tenant starts with the latest eligible completed hour.

## Settings and precedence

| Setting | Precedence, highest first |
| --- | --- |
| Worker config | `--config PATH`, `ADAPTATION_CONFIG`, adjacent `config.local.json` |
| Environment file | `--env-file PATH`, `ADAPTATION_ENV_FILE`, adjacent `env.local.json` if present |
| Python | `--python PATH`, adjacent `.venv`, current interpreter |

Explicit relative config/environment paths are relative to the caller's directory.
Executable, artifact, Codex-home and signing-key paths must be absolute. When no
environment file is selected, inherited environment values are used.

Environment files are JSON objects of supported variable names and string values,
not shell scripts. Selected file values override inherited values for those names;
this includes `DATABASE_URL`, so select the intended deployment file. Supported
names are the fields in `env.example.json` plus optional `CODEX_API_KEY`. Other
names are rejected. The service ID defaults to `adaptation-review` when absent.

## Hourly cron example

With the runtime installed under `/opt/fraud/adaptation-review`:

```cron
5 * * * * /opt/fraud/adaptation-review/.venv/bin/python /opt/fraud/adaptation-review/run_review.py TENANT_UUID --config /etc/fraud/adaptation-review.json --env-file /etc/fraud/adaptation-env.json >> /var/log/fraud/adaptation-review.log 2>&1
```

Create the log destination with runtime-account write access and configure log
rotation. Set the scheduler's timezone explicitly. Window calculations use UTC;
with the default five-minute delay, a run at 12:05 UTC reviews `[11:00,12:00)`.
Use one invocation per tenant. The existing tenant lease prevents overlapping
runs for the same tenant, and the checkpoint supports bounded catch-up after a
missed schedule. Apply concurrency limits across tenants to fit the shared DB and
Codex budget. No cron entry is installed by this script.

Windows Task Scheduler can use the adjacent virtual environment's `python.exe`
as the program and the absolute launcher path followed by tenant UUID and options
as its arguments. It needs the same account, file access and authentication as a
manual run; no working-directory setting is required.

## Results, logs and failures

The worker prints status JSON to stdout and structured progress to stderr. Its
restricted artifact directory retains invocation events, run evidence, validation
attempts and results. Saved run/proposal data is available through AI Assist once
the application services are deployed; see the [operations guide](AI_ASSIST_OPERATIONS.md).
The launcher preserves these streams and the worker's exit code.

Each successful review also exports readable files automatically. No additional
flag is needed:

```text
<artifact_directory>/<tenant-id>/<run-id>/
  review-report.json
  evidence.pretty.json
  observations.pretty.json
  proposals.pretty.json
  result.json
```

`review-report.json` combines the exact collected `input`, enriched persisted
`output`, final `validation`, `run_summary`, and `ui_comparison` lookup IDs.
`output.observations[].evidence[].record` contains the exported transaction/request
and evaluation snapshot. The separate pretty files let you inspect each list or
the input without expanding the entire report. The completion JSON printed by
the command includes an absolute `files.report` path and paths for each pretty
file, also retained in `result.json` and the invocation's run list.

In AI Assist, select the same tenant and open **Run history** for the report's
`run_id`. Match observations by `(run_id, observation_id)`, and use
`ui_comparison.proposal_occurrences[].proposal_id` to find saved proposals;
`position` is the zero-based index in `output.proposals`. Open detail/evidence
views to compare full records, since lists show previews and apply filters.
Duplicate occurrences reuse an existing proposal/revision, whose original wording
can differ from this run's proposal. Approvals, rejections, feedback and draft
status shown later in the UI are current state; these files remain a snapshot
from when the run completed. They contain bounded samples and allowlisted fields,
not every transaction in the tenant.

Collection-only runs export the input and saved collection result, with empty
observation/proposal lists and `validation: null`. They do not create completed
review findings in the UI. Up-to-date invocations have no new run to export.
Failed validation or persistence retains existing diagnostic artifacts without a
completed report. If file export fails after database commit, the worker reports
failure with `checkpoint_advanced: true` and `database_run_status: completed` in
its failure result; the saved database review remains committed. Report files are
written atomically in the restricted artifact directory; keep its existing access
controls because exported records can contain sensitive transaction information.

- `0`: successful invocation, including an up-to-date checkpoint, or successful
  local `--check`.
- `1`: local setup failure or worker failure; inspect the safe error and restricted
  worker artifacts when available.
- `2`: invalid command arguments, or a worker-reported busy tenant lease.
- `130`: launcher interrupted before it can return the child's status. The worker
  can report an interrupted invocation as failure (`1`).

A full review can call Codex and write findings/proposals. Proposals still require
human review before approval into unpublished scenario drafts. Local launcher
tests do not establish that a running application stack is configured. The earlier
`postgres-dev` WAL-health prerequisite in the operations guide still applies.
