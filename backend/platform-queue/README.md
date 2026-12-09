# platform-queue

Shared River schema set-up and legacy cut-over for every service that owns a dedicated River schema in the shared application database:

| Service | Schema | Entry point |
| --- | --- | --- |
| ingestion-service | `ingestion_queue` | `internal/riverjobs.Migrate` |
| data-model-service | `data_model_queue` | `internal/riverjobs.Migrate` |
| decision-engine-service | `decision_queue` | `internal/riverjobs.Migrate` |
| screening-service | `screening_queue` | `internal/riverjobs.Migrate` |

`queue.MigrateSchema` serializes concurrent migrate runs of one service with a session advisory lock (`hashtextextended(LockKey, 0)`), creates the schema, runs the service's River migrations, and moves the service's not-yet-finalised jobs out of the legacy default-schema (`search_path`) River tables in batches of 1000, each in its own short transaction with `FOR UPDATE SKIP LOCKED` and `lock_timeout = 5s`. It never drops or migrates the legacy tables.

## What stays in each service

- `Schema`, the advisory lock key, `OwnedJobKinds`, the stale-running threshold, workers, queues and periodic jobs.
- `NewClient`. Services pin different River versions (screening-service uses v0.26, the others v0.31), and ingestion-service also enforces a rescue threshold, so the package does not import River in production code. Each service applies River's migrations through `Spec.Migrate` with its own River version.
- case-manager-service is not a consumer. Its `case_queue` never had a legacy cut-over, and it uses a different advisory lock key (`pg_advisory_lock(196701, 4)`). Switching it to this package would change that key, so old and new migrate binaries running together in a rolling deploy would no longer exclude each other.

## Tests

`queuetest` is a test-only helper package. Like `platform-auth/authtest`, import it only from `_test.go` files. It provides throwaway-database helpers, the River-constructor confinement check, and `RunCutoverConformance`. Each service runs the conformance tests against its real `Migrate`.

```sh
PLATFORM_QUEUE_TEST_DATABASE_URL=postgres://... go test -count=1 ./...
```

The URL must point to a disposable server where the user can `CREATE DATABASE`. Each test creates and drops its own database. River is a test-only dependency, pinned at v0.26.0: that is the lowest version any consumer uses, so this module never raises a consumer's River version.

## Building

Services depend on the module through `replace github.com/Kwasi-itc/New-fraud-system/backend/platform-queue => ../platform-queue`. Their Dockerfiles copy `platform-queue` next to `platform-auth`; the build context is `backend/`, or the repository root for `screening-service/Dockerfile.provider`. decision-engine-service imports screening-service, so it needs the replace directive as well.
