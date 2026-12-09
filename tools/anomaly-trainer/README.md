# Anomaly trainer

Trains the isolation-forest anomaly models that the decision engine scores
with `anomaly_score(alias)`. It is the Python trainer of
`backend/decision-engine-service/STATISTICAL_INTELLIGENCE_PLAN.md` §3.8 (Phase 5),
built only against the decision engine's published contract:

- reads: the documented `_v1` views (`core.anomaly_training_queue_v1`,
  `core.anomaly_feature_set_versions_v1`, `core.anomaly_feature_log_v1`) with a
  read-only role;
- writes: only the trainer API (`/internal/anomaly/tenants/{tenantId}/…`:
  claim, heartbeat, model submission, complete) as the service principal
  `anomaly-trainer` (capability `anomaly-models:submit`, audience
  `urn:fraud:decision-engine-service`).

Contract references: the decision-engine README sections "Anomaly model
plumbing", "Trainer contract" and "Trainer protocol"; `internal/httpapi/openapi.yaml`;
the artifact schema `internal/domain/anomaly/schema/tree_ensemble_v1.schema.json`.

The layout, packaging and operations follow the adaptation-review worker
(`backend/decision-engine-service/tools/adaptation-review`, plan fact F15):
identity and connections from the environment, behaviour from a validated JSON
settings file, a `status.json` heartbeat read by `--healthcheck`, JSON-lines
logs, a compose overlay at the repository root.

## What one run does

1. **Discover.** `SELECT tenant_id … FROM core.anomaly_training_queue_v1 GROUP BY tenant_id ORDER BY min(requested_at) LIMIT 100`,
   woken early by `LISTEN anomaly_training_requests`; polling every
   `poll_seconds` keeps working without notifications.
2. **Claim** through the API, one tenant at a time while a job slot is free
   (`max_concurrent_jobs`, default 1). 204 means nothing claimable there.
3. **Heartbeat** every `lease_seconds / 3` on a background thread. A
   `409 lease_lost` stops the job at its next checkpoint: it never submits and
   never completes (the request belongs to another trainer now). The engine
   treats a lease as lost as soon as `lease_expires_at` passes, even before a
   reclaim, and a heartbeat cannot revive it.
4. **Recover** (attempt 2 and later): read back the submissions of earlier
   attempts by id (`GET /internal/anomaly/tenants/{t}/models/{id}`). An
   accepted one is the request's result: complete `succeeded` with it, without
   training. A rejected one is ignored.
5. **Verify** the claimed version: the claim's features expand to exactly its
   `input_names`, and `anomaly_feature_set_versions_v1` in the database the
   trainer reads shows the same content hash and inputs (this catches a
   trainer pointed at a different database than the API).
6. **Read** `anomaly_feature_log_v1` in keyset batches of 5,000 over
   `[window_start, window_end)` with the pinned statement shape (projection:
   `decision_id, evaluated_at, feature_values, excluded, backfilled`). Rows
   with `excluded = true` are counted (`rows_excluded`) and dropped; usable rows
   go into the bounded sample.
7. **Minimum rows** after exclusions: fewer usable rows than
   `parameters.min_rows` completes the request `skipped` /
   `below_minimum_rows`, with the counts in `detail`.
8. **Train, calibrate, build parity vectors, validate, submit** (below) with
   the lease token in `Anomaly-Lease-Token`, then **complete** `succeeded`
   with the submission id, or `failed` / `artifact_parity_rejected` when the
   engine stored the model as rejected.

### Outcomes

| Outcome | `reason_code` | When |
| :--- | :--- | :--- |
| `succeeded` | | Artifact accepted (parity passed in the engine), or an earlier attempt's accepted submission (recovery, or `409 training_request_has_model`). |
| `skipped` | `below_minimum_rows` | Usable rows after exclusions < `min_rows`. |
| `failed` | `invalid_parameters` | Unknown or out-of-range frozen parameters (refused, never ignored). |
| `failed` | `feature_set_contract_mismatch` | Claim/view disagreement, malformed logged vectors, disabled version. |
| `failed` | `artifact_limits_exceeded` | The forest or the JSON would exceed the engine's load limits. |
| `failed` | `artifact_parity_rejected` | The engine stored the model as `rejected` (its parity check failed). |
| `failed` | `artifact_too_large`, `artifact_rejected`, `checksum_mismatch`, `not_found` | Submission answered 413, 400, 422, 404. |
| `failed` | `submission_conflict` | `409 submission_conflict`: this attempt's id is stored with other bytes (this trainer never does that; it indicates another writer). |
| `failed` | `trainer_error` | Any other exception (detail: the exception type only). |
| abandoned (no completion) | | Lease lost (`409 lease_lost` from heartbeat, submit or complete), `409 training_request_finished`, shutdown, engine unreachable, 401/403, database unavailable. The lease expires, the engine returns the request to pending and retries it up to `max_attempts`, then fails it `lease_expired`. |

## Design decisions

### Own Isolation Forest implementation (numpy), not scikit-learn

`anomaly_trainer/forest.py` grows the trees with scikit-learn's algorithm and
hyper-parameter meanings (`n_estimators`, `max_samples`, `max_features`,
`bootstrap`; height limit `ceil(log2(psi))`; random input with spread, uniform
threshold in `[min, max)`, `x <= threshold` left; leaf value `c(n)`), and writes
them directly as tree_ensemble v1 arrays. Reasons:

- scikit-learn fits trees on float32 copies of the data, so thresholds are
  chosen in float32 space and values that differ beyond float32 precision
  (large amounts, fine ratios) cannot be separated. This implementation is
  float64 end to end, the precision the engine scores in.
- Exporting scikit-learn trees relies on private internals (`tree_`,
  `estimators_features_`) that change between releases.
- The image stays small (no scipy/joblib) and the trained model is exactly
  the exported model, with no conversion step to get wrong.

Hyper-parameters are data: everything comes from the request's frozen
`parameters`, validated with the engine's ranges; unknown keys are refused.

### Missing values

The format has no per-node default direction: the engine replaces a missing
input with its declared `impute` (the feature's `null_policy.impute`) before
traversal and sets a `<name>__missing` indicator input to 1 when the policy
declares one. Training applies the same transformation to the logged vectors
(`features.expand`; non-finite logged values count as missing, as the engine
encodes them), so the model is trained on the distribution it scores.
`allow_missing` is true exactly for inputs that were missing in the training
sample, and `missing.max_missing_inputs` is the largest number of missing
inputs seen in one training row; vectors outside that are answered null by the
engine (`missing_feature_not_tolerated`, `too_many_missing_features`) rather
than scored out of distribution.

### Sampling above `max_rows`

Bottom-k by hash: each usable vector gets the priority
`mix64(mix64(hi64(decision_id) XOR k) XOR lo64(decision_id))` (SplitMix64
finaliser, `k` derived from the request seed), and the `max_rows` smallest are
kept, ordered by priority. It is a uniform sample without replacement, does not
depend on read order or batch boundaries, and is reproduced exactly by a retry
that reads the same rows. Memory is bounded by `max_rows` vectors plus one
batch; storage grows geometrically, so small windows do not reserve
`max_rows`. The artifact records `sampled`, `rows_available` and the method.

### Determinism and seeds

The base seed is `parameters.algorithm.random_seed`, or (when null, the
default) the first 63 bits of `sha256("anomaly-trainer:seed:<request id>")`,
so every attempt of a request uses the same seed. Independent streams for
sampling, training and parity selection are derived from it. Same rows, same
parameters, same seed and the same numpy version give the same trees
(`tests/test_contract.py` asserts byte equality apart from `trained_at`). The
numpy version is pinned and recorded in `training.parameters.library_versions`.

### Calibration and parity vectors

- Calibration: `algorithm.calibration_points` quantiles of the training rows'
  raw scores, score = percentile rank (the schema's reference convention).
  Points closer than 1e-9 in raw are merged (keeping the higher score), so raw
  is strictly increasing and the slope bounded; below the first point the score
  is 0, above the last 100 (the scorer clamps).
- Parity vectors (`algorithm.parity_vectors`): training rows as logged
  (including their missing inputs), the same rows with one input set exactly to
  a split threshold and to the next float above it, additional missing inputs
  up to `max_missing_inputs`, values 1000 spans outside the training range, and
  negative zero. Expected outputs come from `scoring.ReferenceScorer`, which
  repeats the Go scorer's arithmetic in the same order.
- Declared tolerances: raw 1e-10, score 1e-4 (the engine allows at most 1e-6
  and 0.01). Measured differences against the Go scorer are far below that (see
  Verification).
- Before submission the bytes are parsed back and checked against every
  structural rule and load limit of `internal/domain/anomaly/artifact.go`
  (16 MiB, 1,000 trees, depth 32, 8,191 nodes per tree, 1,000,000 nodes, 128
  inputs, 1,000 parity vectors, 1,001 calibration points) and the parity
  vectors are re-scored.

### Explanation summaries

Every artifact carries the optional `explanation` section of
`tree_ensemble.v1` (`method: marginal_distribution.v1`). The engine uses it to
phrase per-decision explanations ("higher than 99.7% of training decisions",
"seen in 0.4% of training decisions"); it ranks features from the trees
alone. Artifacts without the section keep scoring, and their decisions say
that no explanation is available for the model version.

- One entry per model input, in input order (missing indicators included):
  `rows` (rows where the input was present), `missing_share`, `quantiles`
  and, for inputs with at most 64 distinct present values, `frequencies`
  (`[value, share]` for every value, shares summing to 1).
- Quantiles are taken over the present values, on the fixed grid 0, 0.001,
  0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.975, 0.99,
  0.995, 0.999 and 1. They use linear interpolation between order statistics
  (numpy's default method), are made non-decreasing, and stay finite at the
  float range. Imputed values are not counted. An input never present in
  training has `rows: 0` and no quantiles.
- `artifact.validate` repeats the engine's checks of the section
  (`ArtifactExplanation.validate` in `internal/domain/anomaly/explanation.go`).
- Size: at most 17 quantile points and 64 frequencies per input. The measured
  worst case for 128 inputs is about 304 KB (`test_explanation.py`), under
  2.5% of the 16 MiB limit. Typical sets add a few KB (68 inputs: 37 KB).
- Cost: one sort per input over the training rows. Measured at 1.6 s for 68
  inputs × 500,000 rows (Apple M4), on top of the training times below.
- **Privacy:** the points at p = 0 and p = 1 are the minimum and maximum
  training values, and the frequencies are exact. So the artifact reveals the
  extreme training value of each input and the exact share of each value of
  a low-cardinality input. Treat artifacts with the same access controls as
  the feature log aggregates they summarise.
- Deployment order: an engine built before this section existed refuses
  artifacts that carry it (unknown field). Deploy the decision engine first,
  then the trainer.

### Service tokens and tenants

There is no Python implementation of `backend/platform-auth`, so
`anomaly_trainer/auth.py` reproduces `Signer.Sign`: RS256, header
`{"alg":"RS256","kid":…,"typ":"at+jwt"}`, claims `iss`
`urn:fraud:service:anomaly-trainer`, `sub`, one-element `aud`, `exp = iat + 60`,
`jti`, `principal_type: service`, `tenant_id`, `capabilities`, `service_id`,
nil `sid`, `orig_type: service`, `orig_id: anomaly-trainer`. A token is minted
per HTTP call (60 s lifetime).

Under the platform-auth model a service key is bound to a service identity,
its capabilities and audiences, not to a tenant: the service asserts the tenant
in each token and receivers require path tenant = token tenant. One trainer
identity therefore serves every tenant, minting a token for the tenant of each
call; no per-tenant credentials exist or are needed.

### Submission id and crash recovery

`submissionId = uuid5(namespace, "anomaly-trainer:<tenant>:<request id>:<attempt>")`,
where `attempt` is the claim's `attempts` counter (each claim, including a
reclaim, is a new attempt with a new lease token).

- Within an attempt the id is stable: a transport retry of the PUT sends the
  same bytes and gets a `200` replay (`created: false`).
- A new attempt has a new id, so it can always submit a fresh artifact. This
  matters when an earlier attempt's artifact was stored as `rejected` (parity
  failed) and the trainer crashed before completing: the engine refuses to
  complete a request with a rejected submission (`409 submission_rejected`),
  and the retry must not be blocked by the old id.
- After a crash between an accepted submission and completion, the next
  attempt reads the earlier attempts' ids back (`GET .../models/{id}`) and
  completes `succeeded` with the accepted one instead of training again. The
  engine also keeps at most one accepted model per request: a second
  submission is `409 training_request_has_model` naming the accepted one,
  which the trainer completes with (as it does when `skipped`/`failed` are
  refused with that code).

Every 409 has its own code, so the trainer never infers state from another
call: `lease_lost`, `training_request_finished`, `submission_conflict`,
`training_request_has_model`, `submission_not_found`, `submission_rejected`
(decision-engine README, "Trainer protocol"). The lease token travels in the
JSON body of heartbeat and complete and in the `Anomaly-Lease-Token` header of
the submission; it is never logged.

## Configuration

Environment (identity and connections):

| Variable | Meaning |
| :--- | :--- |
| `DATABASE_URL` | Read-only role (below). |
| `DECISION_ENGINE_URL` | Base URL of the decision-engine API, e.g. `http://decision-engine-service:8082`. |
| `PLATFORM_AUTH_SERVICE_ID` | Must be `anomaly-trainer`. |
| `PLATFORM_AUTH_SIGNING_KEY_FILE` | PEM private key of that identity (RSA ≥ 2048). |
| `PLATFORM_AUTH_SIGNING_KEY_ID` | Its `kid` in the trusted key ring (from `anomaly-trainer.env`). |
| `ANOMALY_TRAINER_SERVICE_CONFIG` | Optional settings file (or `--service-config`). |

Settings file (`service.example.json` holds the defaults; unknown keys and
out-of-range values stop startup):

| Key | Default | Range |
| :--- | :--- | :--- |
| `max_concurrent_jobs` | 1 | 1–8 |
| `poll_seconds` | 15 | 1–300 |
| `discovery_page_size` | 100 | 1–1000 |
| `batch_rows` | 5000 | 100–5000 (the pinned plan uses 5,000) |
| `lease_seconds` | null (request's `parameters.lease_seconds`) | 60–86400 |
| `http_timeout_seconds` | 30 | 1–300 |
| `sql_timeout_seconds` | 60 | 1–600 (per statement) |
| `max_artifact_bytes` | 16777216 | 1 KiB–16 MiB |
| `shutdown_grace_seconds` | 60 | 1–600 |
| `listen` | true | |
| `state_directory` | `/tmp/anomaly-trainer` | absolute path (holds `status.json`) |

Command line: `python -m anomaly_trainer [--service-config FILE] [--once] [--healthcheck]`.
`--once` processes what is claimable and exits; `--healthcheck` exits 0 when
`status.json` is fresh (≤ max(90 s, 3 × poll)) and `idle` or `running`
(`degraded` while discovery fails).

## Deployment

The engine side (capability, `services.json` entry, routes) is already in
place. Operators add the identity, the database role and the overlay.

1. **Signing identity.** `anomaly-trainer` is in
   `backend/platform-auth/services.json`, so the existing provisioning creates
   it. Run the platform setup (it preserves existing keys and adds missing
   identities):

   ```sh
   node backend/auth-service/scripts/setup-platform.mjs     # local; EC2: deploy/ec2/configure.mjs
   ```

   This writes `.local/auth-provider/anomaly-trainer-private.pem` (3072-bit
   RSA, mode 0600), `anomaly-trainer.env` (`PLATFORM_AUTH_SIGNING_KEY_ID=anomaly-trainer-<random>`
   and the file paths) and adds the public key to `public-keys.json`. Restart
   the decision-engine API (and the other receivers) so it loads the new ring:
   until then every trainer call is `401`. The container runs as UID/GID
   65532: the key file must be readable by it (the EC2 path sets group 65532
   and mode 0640 for every identity; locally adjust ownership or mode). Never
   commit the key.

2. **Read-only database role** (as the database owner; choose the password):

   ```sql
   CREATE ROLE anomaly_trainer_ro LOGIN PASSWORD '<secret>' NOSUPERUSER NOCREATEDB NOCREATEROLE;
   GRANT CONNECT ON DATABASE fraud TO anomaly_trainer_ro;
   GRANT USAGE ON SCHEMA core TO anomaly_trainer_ro;
   GRANT SELECT ON core.anomaly_feature_log_v1,
                   core.anomaly_feature_set_versions_v1,
                   core.anomaly_training_queue_v1 TO anomaly_trainer_ro;
   ALTER ROLE anomaly_trainer_ro SET default_transaction_read_only = on;
   ```

   Views run with their owner's privileges, so no grant on the underlying
   tables is needed; `core.anomaly_period_covers` (called by the feature-log
   view) is executable by PUBLIC by default. The end-to-end test uses exactly
   this role. `LISTEN` needs no grant.

3. **Compose.** Set `ANOMALY_TRAINER_DATABASE_URL` (e.g.
   `postgresql://anomaly_trainer_ro:<secret>@postgres:5432/fraud?sslmode=disable`)
   and start:

   ```sh
   docker compose -f docker-compose.yml -f docker-compose.anomaly-trainer.yml --profile anomaly-trainer up -d anomaly-trainer
   ```

   Optional: `ANOMALY_TRAINER_SERVICE_CONFIG_FILE` (settings file to mount),
   `ANOMALY_TRAINER_DECISION_ENGINE_URL`, `ANOMALY_TRAINER_MEMORY_LIMIT`.

   On EC2, add `ANOMALY_TRAINER_DATABASE_URL` to `.local/ec2/compose.env`;
   `deploy/ec2/run.sh` then includes this overlay and its profile. The complete
   runbook (both environments, restart order, verification, connection budget)
   is section 6.2 of [the deployment guide](../../docs/statistical-intelligence-deployment.md#62-anomaly-trainer).

## Operations

- **Logs**: JSON lines on stderr (`service.*`, `training.*` events with tenant,
  request id, counts, timings, outcome, error type). Feature values, vectors,
  object ids, tokens and exception messages are never logged.
- **Database connections**: one for discovery, one for `LISTEN`, one per
  running job while it reads (default total 3). Reads are autocommit
  statements with a statement timeout; no transaction or lock is held while
  training, and none across network calls.
- **Shutdown** (SIGTERM/SIGINT): stop claiming; running jobs abandon at the
  next checkpoint (between read batches, between trees, before submission)
  without submitting; a job that already submitted completes first. An
  abandoned request waits for its lease (default 900 s) to expire.
- **Memory**: peak ≈ 8 × max_rows × (features + inputs) bytes plus about
  150 MiB. Measured at max_rows = 500,000: 20 features (24 inputs) 207 MiB
  traced allocations / 449 MiB process RSS; 64 features (68 inputs, the
  maximum) 579 MiB traced / 1.1 GiB RSS. The overlay's limit is 1.5 GiB.
- **Time** (Apple M4, default algorithm: 200 trees, 256 samples, 101
  calibration points, 64 parity vectors): training, calibration over all
  500,000 rows, parity and export 3.6 s (20 features) and 4.4 s (64 features);
  bottom-k sampling of 1,000,000 offered rows about 1 s plus the read. Reading
  through `anomaly_feature_log_v1` measured 174,000 rows/s with no exclusions;
  the engine's pinned plan reports about 0.25 s per 5,000 rows with 100 active
  account-period exclusions (about 20,000 rows/s, 25 s for 500,000 rows).

## Tests

```sh
python3.13 -m venv .venv && .venv/bin/pip install -r requirements-dev.txt
.venv/bin/python -m pytest tests                     # unit, contract, Go parity (needs go)
ANOMALY_TRAINER_TEST_DATABASE_URL=postgresql://postgres:<pw>@127.0.0.1:<port>/postgres \
  .venv/bin/python -m pytest tests/test_e2e.py         # disposable PostgreSQL server only
```

- `test_contract.py`: generated artifacts validate against the Go-side JSON
  Schema; the committed Go fixture validates and scores identically in the
  Python reference scorer; the committed claim fixture parses; parameters are
  validated, not ignored; deterministic bytes.
- `test_go_parity.py`: trains in Python, then the engine's own
  `LoadArtifact` (validation, compile, parity) and `Model.Score` in Go
  (`backend/decision-engine-service/internal/domain/anomaly/external_artifact_test.go`,
  skipped unless `ANOMALY_EXTERNAL_ARTIFACT` is set) score the parity vectors
  plus about 550 more vectors (training rows, every split threshold of a tree,
  out-of-range values, refused missing patterns). A tampered artifact is
  refused by Go.
- `test_e2e.py`: a disposable database with every service's migrations, the
  real decision-engine binary, the read-only role: training to `shadow` and
  `completed`, excluded rows never offered, below-minimum `skipped`, sampling,
  approximate requests, lease loss (no submission), a stale lease's submission
  refused by the engine (`lease_lost`, nothing stored), crash after submission
  and recovery (one model, no retraining, `completed`), a parity-rejected
  artifact (request `failed`, model `rejected`), a rejected artifact followed by
  a crash and a fresh second attempt (`completed` with the second model),
  tenant isolation and token tenant, `NOTIFY` wake-up, read-only role refusals,
  the batch plan.
- `test_auth.py`: the Python token against a Go-signed vector
  (`tests/testdata/go_service_token.json`, regenerate with
  `tests/go/token_vectors`); the end-to-end test has the Go verifier accept
  Python tokens.
- `test_sampling.py`, `test_forest.py`, `test_missing.py`, `test_runner.py`:
  sampling determinism and uniformity, tree rules and determinism,
  calibration, missing-value semantics, protocol decisions with a fake API.

## Limits and known gaps

- The isolation forest finds unusual vectors, not fraud; calibration is a
  percentile rank on the training window.
- Each keyset batch is its own snapshot: an exclusion committed while a window
  is being read applies only to rows not yet read.
- A parity-rejected artifact ends the request `failed` /
  `artifact_parity_rejected` (a deterministic Go/Python disagreement would
  repeat on retry); the scheduler issues a new request after its interval.
  Only a crash after a rejected submission leads to a fresh attempt.
- A submission that lands under a valid lease just before the lease expires
  still counts: the next attempt recovers it rather than training again.
- Approximate requests: the artifact declares `approximate = true` when the
  request is approximate or any used vector is backfilled; this trainer does
  not decide which feature sets may be backfilled (the engine does).
- Not measured: training on a production-sized feature log under concurrent
  decision load, and multi-replica trainers against one database beyond the
  two-tenant concurrency test.
