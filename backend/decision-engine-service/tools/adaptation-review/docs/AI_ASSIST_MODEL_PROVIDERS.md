# AI Assist model providers

The AI Assist worker (hourly reviews, manual requests, follow-ups and tenant
setup suggestions) calls one configured model provider per deployment:

| `provider` | Transport | Extra packages | Credentials |
| --- | --- | --- | --- |
| `codex_cli` (default when absent) | `codex exec` subprocess, unchanged | Codex CLI | `CODEX_API_KEY` or saved CLI auth in `codex_home` |
| `openrouter` | HTTPS `POST /chat/completions` | none (standard library) | `OPENROUTER_API_KEY` (or `api_key_env`) or `openrouter.api_key_file` |
| `bedrock` | Amazon Bedrock Converse via boto3 | `requirements-bedrock.txt` | Standard AWS credential chain, optional `sts:AssumeRole` |
| `replay` | Recorded files; no network | none | none (tests, demos and offline checks) |

Existing configurations without `provider` keep running the Codex CLI with the
same arguments, environment isolation, artifacts and correction loop.

## Design

- `adaptation_review/providers/` holds one class per provider behind
  `Provider.generate(GenerationRequest) -> GenerationResult`.
  `Processes.generate(...)` writes `evidence.json`, `response.schema.json` and
  `correction.json` under `attempt-N/`, calls the provider and records
  `processes.last_generation` (provider, model, latency, usage, retries and safe
  details). The runner stores that object in `core.adaptation_attempts.generator`.
  It also stores provider and model on each proposal revision.
- The instructions are the system message. The evidence bundle and any
  correction context are the user message. The Codex prompt text is unchanged.
- The runner validates every response against the full JSON schema and the Go
  contract. Invalid output, and output the provider marks repairable, is recorded
  as an invalid attempt. Its errors are fed back through the existing correction
  loop, up to `max_attempts`. Other provider failures end the run with a safe
  failure code.
- Model calls run on a worker thread. The run's lease heartbeat stays on the main
  thread, which owns the PostgreSQL connection, and fires at least every 10 seconds
  while waiting, including during retry back-off. No database lock or transaction
  is held across a model call.
- Model-provider secrets (`CODEX_API_KEY`, `OPENROUTER_API_KEY`, `AWS_ACCESS_KEY_ID`,
  `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`) are removed from the environment of
  the Go contract subprocesses. The Codex child keeps its existing allowlisted
  environment.

## Configuration reference

The JSON config never accepts secrets. Keys that look like secrets (`api_key`,
`secret`, `token`, `password`, `credential`, `access_key`) are rejected, apart from
`api_key_env`, `api_key_file` and `max_tokens`. Unknown keys are rejected, and so
are settings blocks for a provider that is not selected. There is **no default
model**: the operator must set one.

Common:

| Key | Default | Meaning |
| --- | --- | --- |
| `provider` | `codex_cli` | One of `codex_cli`, `openrouter`, `bedrock`, `replay` |
| `codex_timeout_seconds` | 300 | Per-attempt model-call timeout for **every** provider (max 1800). Use 600 for reasoning models answering tenant setup requests (see "Output budget and timeouts") |
| `max_bundle_bytes` / `max_response_bytes` | 512 KiB / 256 KiB | The request body is limited to bundle + 2 × response + 64 KiB (the correction includes the previous response). A response over `max_response_bytes` fails with `response_too_large` |
| `retry.max_retries` | 3 | Extra attempts for retryable transport errors (0–6) |
| `retry.base_backoff_seconds` | 2 | Full-jitter exponential back-off base |
| `retry.max_backoff_seconds` | 30 | Back-off cap |
| `retry.max_retry_after_seconds` | 120 | A larger server `Retry-After` fails immediately instead of waiting |

`codex_command` and `codex_home` are required only for `codex_cli`.

`openrouter`:

| Key | Default | Meaning |
| --- | --- | --- |
| `model` | required | Model slug, for example `vendor/model-name`. Check current availability |
| `api_key_env` | `OPENROUTER_API_KEY` | Environment variable holding the key |
| `api_key_file` | none | Absolute path. Must be a regular file (not a symlink), owned by the worker user, mode 0600 or stricter, containing exactly one line. Takes precedence over the environment |
| `base_url` | `https://openrouter.ai/api/v1` | HTTPS only |
| `max_tokens` | 32000 | Output-token cap per call, hidden reasoning included (see "Output budget and timeouts"); `null` omits it. Lower it for a model whose output limit is smaller |
| `temperature` | provider default | 0–2 |
| `structured_output` | `json_schema` | `json_schema` sends `response_format` with `strict: true`; `none` relies on the instructions and validation only |
| `provider_routing` | `{"data_collection": "deny", "require_parameters": true}` | OpenRouter `provider` object. Allowed keys: `order`, `only`, `ignore`, `allow_fallbacks`, `require_parameters`, `data_collection`, `zdr`, `sort` |
| `app_title` / `app_referer` | `fraud-adaptation-review` / none | Optional attribution headers (`X-OpenRouter-Title`, `HTTP-Referer`) |
| `connect_timeout_seconds` | 10 | Added to the per-attempt timeout as a wait margin |

`bedrock`:

| Key | Default | Meaning |
| --- | --- | --- |
| `model_id` | required | Model id, inference-profile id (for example a `us.`/`eu.`/`global.` profile) or ARN. Check current models and regional availability |
| `region` | AWS chain (`AWS_REGION`) | Region code |
| `role_arn` | none | Optional role to assume. Credentials are refreshed 5 minutes before expiry |
| `role_session_name` | `adaptation-review` | 2–64 characters |
| `role_duration_seconds` | 3600 | 900–43200 |
| `max_tokens` | 16000 | `inferenceConfig.maxTokens` (models without extended thinking need far less than the OpenRouter default; must not exceed the model's output limit) |
| `temperature` | model default | `inferenceConfig.temperature` |
| `structured_output` | `tool` | `tool`, `tool_strict` or `json_schema` (see below) |
| `connect_timeout_seconds` | 10 | botocore connect timeout; read timeout = per-attempt timeout |

Bedrock structured-output modes:

- `tool` forces a single tool, `toolChoice {tool: {name}}`, whose `inputSchema` is
  the full response schema. Bedrock documents the specific-tool choice for
  Anthropic Claude 3+ and Amazon Nova models, so use a model that supports it.
- `tool_strict` and `json_schema` use grammar-constrained decoding. Bedrock's
  supported schema subset excludes numeric and length bounds and allows
  `minItems` of only 0 or 1. The worker therefore sends a reduced copy of the
  schema, and still enforces the full schema afterwards through the correction
  loop. The first request with a new schema may take noticeably longer while the
  grammar compiles. Raise `codex_timeout_seconds` if this mode times out.

### Output budget and timeouts

`max_tokens` bounds one model call. Reasoning models served through OpenRouter
count their hidden reasoning against it. A live tenant setup attempt on the
synthetic demo tenant (OpenRouter, strict `json_schema`) used 13,841 completion
tokens, 7,990 of them reasoning, for 1 definition, 15 features and 9 rules; its
correction attempt used 12,475 reasoning tokens and was cut off at
`max_tokens` 16000. The compact expression form (docs/AI_ASSIST_TENANT_SETUP.md)
shrinks the visible answer: the same attempt's 24 expressions take 2,544
instead of 14,376 bytes of output, and the whole response about 17.5 KB
instead of 29.3 KB. Reasoning still dominates, so the OpenRouter default is
32000. A response stopped at the limit (OpenRouter `finish_reason: length`,
Bedrock `stopReason: max_tokens`) raises `TruncatedOutput`; both the setup
assistant and the review then ask for fewer items (reduced caps) instead of
repeating the request, and a truncated correction asks for half as many items.

The review uses the same settings: every review attempt (full response or
correction) is one call bounded by the provider's `max_tokens` and by
`codex_timeout_seconds`. Since review response `schema_version` 5 the model
writes rule formulas and triggers in the same compact expression form, and a
correction attempt returns only the failing items, so corrections are much
smaller than the full answer. Review caps per response: 3 proposals,
12 observations and 10 new rules per proposal; after a truncated full response
1 proposal, 6 observations and 6 new rules (see
RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md, section 8).

The per-attempt timeout is `codex_timeout_seconds` for every provider. For
OpenRouter it is the socket timeout of the single HTTPS request (the response
is not streamed, so it covers the whole generation) plus
`connect_timeout_seconds` as a wait margin; for Bedrock it is botocore's
`read_timeout`. The live attempts took 115 to 194 seconds, so 300 seconds
leaves little room for a 32000-token answer: configure 600 for reasoning
models. The worker renews its tenant lease from the calling thread while it
waits, so a long call does not lose the lease. A whole setup request, and one
review window, takes at most `max_attempts` × timeout plus validation.

`replay`: `responses` is a list of absolute file paths; `responses_by_schema`
maps a request's schema name to its own list, for example:

```json
"replay": {
  "model": "demo-canned-responses",
  "responses": ["/srv/replay/setup-attempt-1.json", "/srv/replay/setup-attempt-2.json"],
  "responses_by_schema": {
    "adaptation_review_v5": ["/srv/replay/review-attempt-1.json"],
    "adaptation_review_correction_v5": ["/srv/replay/review-attempt-2.json"]
  }
}
```

A request uses the list for its schema name (`adaptation_review_v5`,
`adaptation_review_correction_v5`, `tenant_setup_v2`,
`tenant_setup_correction_v2`), falling back to `responses`; at least one of the
two is required, and a schema name with no list and no fallback fails with
`provider_configuration`. Attempt N returns entry N of the chosen list, and the
last entry repeats (attempt numbers count every attempt of the run, so a
correction on attempt 2 reads entry 2, or the last entry of a shorter list).
`--check-provider` reads every configured file. `model` defaults to `replay`.

Examples: `config.openrouter.example.json`, `config.bedrock.example.json`.

### Scheduled reviews by provider

`scheduled_reviews_enabled` lives in the service settings file
(`service.json`, docs/RUN_AS_A_SERVICE.md), not in this config. When it is
omitted the provider decides:

| Provider | Default | Why |
| --- | --- | --- |
| `codex_cli` (or `provider` absent) | `true` | Provisioned subscription; the hourly behaviour of earlier versions is unchanged |
| `bedrock`, `openrouter` | `false` | Billed per token; an hourly sweep sends every opted-in tenant's evidence every hour |
| `replay` | `false` | Canned demo/test responses; sweeping would store the same synthetic proposals for every tenant each hour |

An explicit `true` or `false` always wins. With `false` the service still serves
reviews and setup suggestions that people request. To run hourly reviews with
Bedrock or OpenRouter, set `"scheduled_reviews_enabled": true` in `service.json`
after sizing the token budget. `--collect-only` sweeps make no model calls and
are stopped only by an explicit `false`. The service reports the provider, the
model id and the effective value in `core.adaptation_deployment_info` on start.

## Data egress

Nothing is sent for a tenant until an administrator enables AI Assist for it:
the worker requires a `core.adaptation_tenant_settings` row with
`model_calls_enabled = true` and rechecks it before every model attempt (README
"Tenant opt-in"). Every provider then receives the configured instructions and
the bounded evidence bundle. That bundle contains allowlisted tenant fields,
samples and aggregates, as limited by `evidence_fields`, `sample_limit` and
`max_bundle_bytes` (lower-priority evidence is trimmed to fit and the trimming
is recorded in `coverage.budget`). Correction attempts also receive the previous
response and validation errors.

- **codex_cli:** sent to the model service the Codex CLI is configured for.
- **openrouter:** sent to OpenRouter and the upstream inference provider it routes
  to. The default routing excludes endpoints that may store or train on prompts
  (`data_collection: deny`). Set `zdr: true` to restrict routing to zero-data-
  retention endpoints, and `only`/`order` with `allow_fallbacks: false` to pin
  providers. `require_parameters: true` keeps requests on endpoints that support
  `response_format`. Review OpenRouter's and each provider's policies for your
  tenants' data.
- **bedrock:** sent to Amazon Bedrock in the configured region. A cross-region
  inference profile (`us.`, `eu.`, `global.`) may process requests in other regions
  within its geography, or globally. Choose the profile to match residency
  requirements.
- **replay:** nothing leaves the host.

Provider error bodies can quote tenant input; for example, OpenRouter moderation
metadata includes the flagged input. The worker stores only the error `code` and
`error_type` from such bodies.

## Retries, timeouts and limits

- Retried with full-jitter back-off: rate limits (HTTP 429, Bedrock
  `ThrottlingException`/`ModelNotReadyException`) and transient unavailability
  (HTTP 5xx, connection failures, Bedrock `InternalServerException`,
  `ServiceUnavailableException`, `ModelErrorException`, an OpenRouter `error` in a
  200 body). A `Retry-After` header is honoured up to `max_retry_after_seconds`.
  botocore's own retries are disabled so only this policy applies.
- Not retried: authentication, configuration, refusals, timeouts and oversized
  responses. Timeouts are not retried because each one already consumed the full
  per-attempt budget. The run fails, and the next scheduled window or a manual
  rerun tries again.
- The OpenRouter HTTP envelope is read up to `4 × max_response_bytes + 64 KiB`.
  The extracted content must fit `max_response_bytes`.
- These limits do not cap monetary spend. OpenRouter reports `cost`, which is
  stored as `usage.cost_usd`. Use provider-side budgets or limits for spend
  control.

## Error codes

Safe codes are stored in `core.adaptation_runs.safe_failure_code` and in manual
requests' `failure_code`, and are logged as `error_code`:

| Code | Meaning | Action |
| --- | --- | --- |
| `provider_auth` | Key or credentials rejected, forbidden, OpenRouter out of credits (402) | Fix credentials, IAM policy or model access |
| `provider_rate_limited` | Still throttled after retries | Lower concurrency or raise provider quota |
| `provider_timeout` | No response within the per-attempt timeout | Raise `codex_timeout_seconds` or reduce bundle size |
| `model_refused` | Content filter, guardrail or refusal | Review instructions and evidence fields |
| `malformed_output` | Truncated or unusable output; repaired via the correction loop when attempts remain (a truncated setup response is retried with fewer items) | Raise `max_tokens` if repeated |
| `response_too_large` | Response over `max_response_bytes` | Check the model; raise the limit only deliberately |
| `provider_unavailable` | Provider errors after retries | Retry later |
| `provider_configuration` | Missing key, missing boto3, missing region, invalid model id or unsupported parameters | Fix configuration |

## Checking a provider

```sh
python -m adaptation_review --config config.local.json --check-provider
```

No tenant or database is needed. The command makes one minimal call with a
two-field schema and prints one JSON line, such as
`{"status": "ok", "provider": ..., "model": ..., "latency_ms": ..., "usage": ..., "retries": ...}`
or `{"status": "failed", "error_code": ..., "message": ...}`. It exits 0 on
success and 1 otherwise. Request and response artifacts, without credentials, are
written under `<artifact_directory>/provider-checks/<id>/`. In Docker, run the
check with `docker compose ... run --rm --entrypoint python
adaptation-review-service -m adaptation_review --config
/etc/adaptation-review/config.json --check-provider`.

## Tests

```sh
python -m unittest discover -s tests -v       # mocked HTTP / stubbed boto3, no network
```

`tests/test_providers.py` covers success, the correction loop, authentication,
rate-limit retry, timeout, refusal, oversized output, redaction, configuration
compatibility, key-file permissions and missing boto3. For Bedrock, a botocore
`Stubber` validates each request shape against the installed service model.
`tests/test_review_items.py` covers the replay provider's per-schema files, the
demo's canned review through the real replay provider, and the Codex CLI path
with a fake `codex` executable answering the version-5 and correction schemas
(invocation unchanged; a version-4 answer still accepted).

The live smoke tests in `tests/test_provider_live.py` are skipped unless the
operator sets credentials. Each sends one synthetic prompt containing no tenant
data:

- OpenRouter: `OPENROUTER_API_KEY` and `ADAPTATION_LIVE_OPENROUTER_MODEL`.
- Bedrock: AWS credentials, `AWS_REGION` and `ADAPTATION_LIVE_BEDROCK_MODEL_ID`;
  optionally `ADAPTATION_LIVE_BEDROCK_STRUCTURED_OUTPUT`.

## Owner setup

Keep credentials in the git-ignored `.local/ai-assist.env` at the repository root.
`/.local/` is ignored by `.gitignore`. The Compose file loads it as an optional
`env_file`; override the path with `ADAPTATION_PROVIDER_ENV_FILE`. Create it with
`umask 077`. Never commit keys or put them in `config.json`.

### OpenRouter

1. Create an API key in the OpenRouter dashboard, with a credit limit for this
   workload.
2. Set the account or key privacy settings to match `provider_routing`. The worker
   already sends `data_collection: deny` per request.
3. Choose a model that lists structured-output support, then set
   `"provider": "openrouter"` and `openrouter.model` in the deployment config.
4. Put `OPENROUTER_API_KEY=...` in `.local/ai-assist.env`. On a host install,
   use a 0600 `api_key_file` owned by the service user, or the `--env-file` JSON.
5. Run `--check-provider`, then a supervised tenant run.

### Amazon Bedrock

1. Build the image with the default `ADAPTATION_PROVIDER_EXTRAS=bedrock`, or run
   `pip install -r requirements-bedrock.txt` on a host install.
2. In the Bedrock console, confirm the chosen model or inference profile is
   available in your region, and complete any model-access or first-use form it
   requires. Note the inference-profile id: newer Anthropic models are not
   invocable on demand by bare model id.
3. Grant the worker identity `bedrock:InvokeModel` on the model or profile, and on
   the underlying foundation models a cross-region profile routes to. Prefer an
   EC2 instance or ECS task role. Otherwise set `bedrock.role_arn` and grant
   `sts:AssumeRole`, or as a last resort put `AWS_ACCESS_KEY_ID` and
   `AWS_SECRET_ACCESS_KEY` in `.local/ai-assist.env`. Set `AWS_REGION` there or in
   `bedrock.region`.
4. Set `"provider": "bedrock"` and `bedrock.model_id`, then run
   `--check-provider`.

## Documentation used

- Bedrock Converse API: https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html
- Bedrock structured outputs: https://docs.aws.amazon.com/bedrock/latest/userguide/structured-output.html
- Bedrock ToolChoice: https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
- Bedrock inference profiles: https://docs.aws.amazon.com/bedrock/latest/userguide/inference-profiles-support.html
- Example Bedrock model card: https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-sonnet-4-5.html
- STS AssumeRole: https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRole.html
- OpenRouter structured outputs: https://openrouter.ai/docs/features/structured-outputs
- OpenRouter provider routing: https://openrouter.ai/docs/features/provider-routing
- OpenRouter API overview: https://openrouter.ai/docs/api/reference/overview
- OpenRouter usage accounting: https://openrouter.ai/docs/use-cases/usage-accounting
- OpenRouter errors: https://openrouter.ai/docs/api/reference/errors-and-debugging
- Example OpenRouter model page: https://openrouter.ai/anthropic/claude-sonnet-4.5

Model identifiers, availability and pricing change. Verify them against the
provider's current catalogue when configuring a deployment.
