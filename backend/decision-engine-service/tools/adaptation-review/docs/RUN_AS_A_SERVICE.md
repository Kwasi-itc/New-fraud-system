# Run AI Assist as a managed service

The `adaptation-review-service` stays running, discovers active tenants in the
shared application database, and invokes the existing tenant reviewer on a
configurable UTC cadence. No tenant UUID or external cron entry is required.
Human review, AST/scoring checks, AI Assist results and readable exports use the
same worker path as manual runs. Publishing follows the normal human workflow.

## Configuration and scheduling

Worker settings remain in `config.local.json`; protected environment/signing
settings remain in the runtime environment or `env.local.json`. See the
[tenant launcher guide](RUN_TENANT_JOB.md) for setup. Copy `service.example.json`
to `service.local.json` for scheduler settings:

```json
{
  "schedule_interval_minutes": 60,
  "max_concurrent_tenants": 10,
  "tenant_page_size": 100,
  "poll_seconds": 5,
  "retry_seconds": 60,
  "tenant_timeout_seconds": 3600,
  "shutdown_grace_seconds": 30
}
```

| Setting | Behavior |
| --- | --- |
| `schedule_interval_minutes` | Discovery cadence, 1–1440 minutes; default hourly. Data windows remain 60 minutes. Shorter discovery intervals can retry sooner without repeating completed windows. |
| `scheduled_reviews_enabled` | Omit it for the provider default: `true` for `codex_cli` (also when `provider` is absent), `false` for `bedrock`, `openrouter` and `replay`. An explicit `true` or `false` always wins; `null` is rejected. With `false` the long-running service never sweeps tenants on a schedule. It only serves queued requests (manual reviews and tenant setup) and keeps its heartbeat current. `--once` still sweeps. `--collect-only` makes no model calls, so the provider default does not stop it; it refuses to start only with an explicit `false`. See "Scheduled reviews default" below. |
| `max_concurrent_tenants` | 1–10 worker processes per service instance. The example explicitly configures 10; omission falls back to 1. Size against the shared database and Codex budget. |
| `tenant_page_size` | 1–1000 IDs per keyset page. Memory retains one page plus the bounded active jobs. |
| `poll_seconds` | 1–30 seconds between heartbeat/status checks, independent of discovery cadence. |
| `retry_seconds` | 5–3600 seconds before retrying a failed discovery sweep, such as database unavailability. Individual tenant failures retry on the next scheduled sweep. |
| `tenant_timeout_seconds` | 1–86400 seconds for a tenant invocation, including catch-up. Default 3600; size against Codex/retry/catch-up budgets. |
| `shutdown_grace_seconds` | 1–300 seconds for interrupted worker cleanup before remaining descendants are killed. The supervisor stop timeout must exceed this grace plus cleanup time. |

### Scheduled reviews default

Hourly sweeps send every opted-in tenant's evidence to the provider every hour.
The Codex CLI runs on a provisioned subscription and has always swept hourly, so
it keeps `true`. Bedrock and OpenRouter bill per token per tenant per hour, so
sweeps are opt-in for them. Replay returns canned responses for demos and tests;
sweeping would store the same synthetic proposals for every tenant each hour, so
it is opt-in too. People can still request reviews and setup suggestions; those
are served with sweeps off.

The scheduler resolves the effective value where both settings are known (the
worker config's `provider` and this file). It logs it in the `scheduler.started`
event (`scheduled_reviews_enabled`, `scheduled_reviews_source` = `explicit` or
`provider_default`, `provider`) and writes it to `status.json` as
`scheduled_reviews: {enabled, source, provider}`. `settings.scheduled_reviews_enabled`
in `status.json` stays `null` when the key is omitted.

### Deployment report and tenant opt-in

On every start without `--collect-only` (including `--once`), the service upserts
the singleton `core.adaptation_deployment_info` row: provider name, model id
(`bedrock.model_id`, `openrouter.model`, `replay.model`; `''` for `codex_cli`) and
the effective `scheduled_reviews_enabled`. No secrets, endpoints or regions are
stored. The decision-engine API shows it to administrators who decide whether to
enable AI Assist for a tenant. The row needs decision migration
`000056_adaptation_model_calls_opt_in`; if the write fails the service logs
`scheduler.deployment_info.failed`, marks its status `degraded` and exits non-zero.
Collection-only schedulers make no model calls and leave the row unchanged.

AI Assist is opt-in per tenant: model-calling sweeps include a tenant only when a
`core.adaptation_tenant_settings` row exists with `model_calls_enabled = true`.
Collection-only sweeps include every active tenant. See README "Tenant opt-in".

On boot the scheduler checks due work immediately. Later sweeps align to UTC
cadence boundaries plus `ingestion_delay_minutes`. Defaults run near `HH:05`;
at 12:05 UTC the newest eligible window is `[11:00,12:00)`. Sweeps do not overlap
within a service instance. A long sweep finishes before the next future cadence
boundary is selected; checkpoints retain missed work.

The decision-owned scheduler reads data-model-owned `core.tenants` identity/status
and decision-owned `core.adaptation_state` through the shared SQL contract. It
selects `status='active'` tenants with incomplete eligible windows and no current
worker lease. It never mutates tenant status/schema. The worker rechecks active
status before acquiring its lease. New/reactivated tenants behind a page cursor
are discovered by a later sweep.

Existing per-tenant leases arbitrate manual/service races. Checkpoints skip
completed hours. `max_catchup_windows`, default three, bounds each invocation;
larger backlogs remain for later sweeps. A first review starts with the latest
eligible hour; it does not bootstrap 35 days of raw history. The scheduler needs
decision migrations through `000030_adaptation_review_range` for the manual
request queue and selected transaction periods.

Cadence is deployment configuration in this version. There is no tenant-level
AI Assist scheduling settings UI/API. All active tenants use the configured worker
budgets and object-type evidence allowlists. Use one scheduler replica initially.
Multiple replicas share tenant leases, but concurrency limits are per replica.
Budget the sum of worker limits plus one discovery, one notification-listener and
one short-lived manual-dispatch connection per replica and
transient Go helper/model API calls. Discovery uses autocommit reads; no transaction
or row lock spans a Codex/network call.

Size concurrency using due tenant count and observed review duration: sweep time
is approximately `due tenants × average invocation seconds ÷ concurrency`, plus
discovery/dispatch overhead. If that exceeds the schedule interval, work queues
behind checkpoints and later sweeps catch up. The default concurrency of one is
a starting resource limit, not a guarantee that every deployment finishes hourly.

The local setup was increased to `max_concurrent_tenants: 10` on 2026-12-02 and
the example configuration now opts into 10. The process still defaults to one
when no concurrency setting is provided. Ten is a per-instance upper bound
shared by scheduled and manual work, not a prediction of CPU capacity or Codex
rate-limit headroom. A tenant lease still permits only one review per tenant;
four eligible tenants can occupy at most four tenant review slots at once.
At ten slots the reviewer's connection budget is up to 13, plus API/helper usage.
PostgreSQL reported a limit of 100 and 11 open connections before activation;
this was a local readiness check, not a production-load benchmark.

## Manual requests

The service also consumes the durable queue behind AI Assist's **Run review**
button. Manual reviews preserve the automatic checkpoint and timer, share FIFO
worker capacity, and signal a due-work recheck after releasing their lease. See
[Manual review requests](MANUAL_RUNS.md) for the API, permissions and deployment
steps. Apply decision migrations through `000030_adaptation_review_range` and the updated
auth capability seed before deploying the API/service.

The API also sends a PostgreSQL notification after its queue transaction commits.
The service keeps a dedicated `LISTEN` connection and dispatches ready manual
work as soon as it wakes and capacity is free. `poll_seconds` remains the fallback
for missed notifications/offline recovery and a bound on idle shutdown wait;
it does not postpone a notified request until the next automatic sweep.

## Run directly

From the worker directory after provisioning its runtime:

```powershell
Copy-Item service.example.json service.local.json
python run_service.py --check
python run_service.py
```

`--check` verifies local prerequisites without database, model API or Codex calls.
`python run_review.py --service` is equivalent. To perform one all-tenant sweep:

```powershell
python run_service.py --once
```

`--once --collect-only` exercises collection without Codex/checkpoint advancement.
A continuous collection-only service repeats collection on its schedule; use this
mode deliberately for diagnostics.

Worker config/env/Python selection follows the tenant launcher. Scheduler config
precedence is `--service-config PATH`, `ADAPTATION_SERVICE_CONFIG`, then adjacent
`service.local.json` if present; otherwise defaults apply. Restart after changing
configuration. Mass `--start-at` is rejected; historical collection remains a
deliberate per-tenant operation.

## Docker Compose

`docker-compose.adaptation-review.yml` adds a nonroot service with the Go validator,
Python and a pinned Codex CLI. The image also includes boto3 for the optional
Bedrock provider unless built with `ADAPTATION_PROVIDER_EXTRAS=` (empty). Enable its
`ai-assist` profile in the same Compose project/network as the APIs. To use
OpenRouter or Amazon Bedrock instead of Codex, set `provider` in `config.json` and
put credentials in the git-ignored `.local/ai-assist.env`; see
[model providers](AI_ASSIST_MODEL_PROVIDERS.md). Step 3 then does not apply.

1. Use the existing key provisioning workflow to provide `adaptation-review.env`,
   `adaptation-review-private.pem` and the matching trusted public key ring in
   `PLATFORM_AUTH_DIRECTORY`. The reviewer has `models:read` only. Deploy the
   matching ring to the data-model service. This code does not generate or rotate
   application keys.
2. Create `.local/adaptation-review-service/config.json` from
   `config.container.example.json` and `service.json` from `service.example.json`.
   Adjust evidence fields/budgets. `ADAPTATION_DEPLOYMENT_DIRECTORY` can select a
   different deployment directory.
3. For `codex_cli`, provision automation authentication in the dedicated Codex volume, or set
   `CODEX_API_KEY` in protected `runtime.env`. Persistent named volumes retain
   artifacts/Codex home. UID/GID 65532 needs signer read access and directory
   write access; adjust existing volume ownership through deployment operations.
   For the local `postgres-dev` project, after building the reviewer image, a
   dedicated device login can be provisioned without mounting a personal home:

   ```powershell
   docker run --rm -it --mount type=volume,source=postgres-dev_adaptation_review_codex,target=/data/codex --env CODEX_HOME=/data/codex --entrypoint codex postgres-dev-adaptation-review-service login --device-auth
   ```

   Complete the displayed sign-in flow in your browser. The persistent volume is
   the same one mounted by the managed service; login does not start a review.
4. For an external/production shared database, set `ADAPTATION_DATABASE_URL` to
   that deployment's existing URL. The overlay's fallback selects the local
   `postgres` database. A `DATABASE_URL` entry in `runtime.env` does not override
   the explicit Compose environment value.
5. Start with the running stack's project name, environment file and overrides.

For the local `postgres-dev` stack, from `New-fraud-system`:

```powershell
docker compose --env-file .local/postgres-dev/compose.env -p postgres-dev -f docker-compose.yml -f docker-compose.gateway.yml -f docker-compose.adaptation-review.yml --profile local-idp --profile ai-assist up -d --build adaptation-review-service
docker compose --env-file .local/postgres-dev/compose.env -p postgres-dev -f docker-compose.yml -f docker-compose.gateway.yml -f docker-compose.adaptation-review.yml --profile local-idp --profile ai-assist logs -f adaptation-review-service
```

Keep the deployment's production overrides when using an external database. Normal
owner migration jobs and the data-model API are dependencies; the Python service
runs no migrations. The image pins the previously inspected Codex CLI 0.156.1;
`ADAPTATION_CODEX_CLI_VERSION` can select another tested compatible version. Confirm
authentication/flag compatibility before enabling model calls. See the
[official Codex CLI documentation](https://developers.openai.com/codex/cli).

Docker supplies `restart: unless-stopped`, process reaping, console log rotation
and a heartbeat healthcheck. Unhealthy status alone does not restart a running
container; the scheduler retries discovery errors. A process exit invokes the
restart policy.

## Linux host service

`deploy/adaptation-review.service` is an example systemd unit. Install the runtime
under `/opt/fraud/adaptation-review`, provide the dedicated `fraud` account and
the three settings files referenced in `ExecStart`, and grant directory access.
Install the reviewed unit under `/etc/systemd/system`, then:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now adaptation-review
journalctl -u adaptation-review -f
```

On POSIX the launcher replaces itself with the scheduler so supervisor signals
reach it directly. SIGTERM/Ctrl+C stops dispatching, interrupts workers, releases
leases when cleanup succeeds, and kills remaining descendants after grace.
A hard crash retains checkpoints; abandoned leases expire through normal recovery.
Copying files does not install a host service. For OpenRouter or Bedrock, install
`requirements-bedrock.txt` when using Bedrock, and supply `OPENROUTER_API_KEY` or
`AWS_*` values through the `--env-file` JSON (supported keys are listed in
`run_review.py`). Alternatively use `openrouter.api_key_file` or an instance role.
Run `python -m adaptation_review --config ... --check-provider` before enabling the
unit. Windows can run `run_service.py`
under its existing supervisor; forced shutdown should stop the whole process tree.

## Status, results and operations

Tenant results appear in AI Assist and retain the normal exports:

```text
<artifact_directory>/<tenant-id>/<run-id>/review-report.json
<artifact_directory>/<tenant-id>/<run-id>/*.pretty.json
```

Scheduler metadata contains no transaction bodies or credentials:

```text
<artifact_directory>/services/<hostname>/
  status.json
  events.jsonl
  cycles/<cycle-id>/
    tenants.jsonl
    result.json
```

`status.json` is an atomic heartbeat with active tenants, settings, last-cycle
counts and next sweep time. Cycle files record tenant exit statuses and counts
for succeeded/failed/busy/cancelled/timed-out jobs. Success means the tenant CLI
exited successfully, not that it produced proposals. Monitor tenant failures in
cycle results/AI Assist in addition to service liveness. Database discovery
failures remain degraded until a successful sweep. Configure retention/rotation
for artifacts and the on-disk scheduler event log as well as console logs.

`--once` exits 1 for discovery errors or failed/timed-out/cancelled jobs; busy lease
races do not fail the sweep. Normal daemon shutdown exits 0. Tenant failures do
not block the queue; timeouts preserve earlier committed hourly checkpoints.
Post-commit export failures retain the
[existing failure semantics](RUN_TENANT_JOB.md#results-logs-and-failures).

## Verification recorded on 2026-12-01

The results below describe the initial managed-service checks. The subsequent
[manual request verification](MANUAL_RUNS.md#verification-recorded-on-2026-12-01)
records the expanded 90-check worker suite, signed API/browser range flow and
final container health/shutdown check with the manual dispatcher enabled.

- All 77 Python checks passed on the Windows host and again against the built
  Linux image, each with an isolated PostgreSQL container and no skipped tests.
  Coverage includes discovery eligibility/pagination, tenant isolation, leases,
  checkpoint retention, bounded dispatch, per-tenant failures, deadlines,
  descendant cleanup, and two concurrent real collection worker subprocesses.
- The existing 200,000-ingestion fixture remained bounded. A 100-row discovery
  page over a 10,000-tenant fixture used the tenant primary-key index; measured
  execution was 0.766 ms on the host test and 0.206 ms in the Linux test. These are
  isolated query measurements, not a production sweep throughput benchmark.
- Image `fraud-adaptation-review:local` built with Codex CLI 0.156.1 and the Go
  helper. The CLI advertised all required execution flags. No Codex model call
  was made by these service checks.
- An isolated empty-catalog daemon started through the actual image entrypoint
  as UID/GID 65532, passed its healthcheck and logged graceful shutdown with exit
  code 0 after SIGTERM. Test containers/network were removed.
- Compose rendering passed with the local `local-idp` and `ai-assist` profiles,
  verifying migration dependencies, private network, volumes and healthcheck.
- These initial service checks did not migrate/reconfigure the application stack
  or enable live tenant calls. The later
  [local activation and progress checks](MANUAL_RUNS.md#prompt-dispatch-and-progress-verification-2026-12-01)
  record the actual `localhost:8088` deployment, dedicated login and live worker
  execution separately.
