# Incident log loader

Loads raw API/access log files for a period into a tenant **through the public
ingestion batch API** (`POST /v1/tenants/{tenantId}/ingest/{objectType}/batch`),
so that monitors (and their replays) can be backtested on real traffic shapes,
for example the 27–30 November incident period. It never writes database tables:
every record passes the tenant's published data-model contract, the ingestion
audit, the outbox and the rollup/seen-value capture exactly as live traffic does.

Layout and packaging follow `tools/anomaly-trainer` (package directory,
`python -m`, exact-pinned `requirements*.txt`, `tests/`). It is a command-line
tool for an operator workstation or a jump host; it has no compose service.

## Safety first

- **Use a dedicated test tenant.** Loaded records persist. If the tenant has
  ingestion-triggered scenarios, loading also creates decisions (and, through
  case routing, possibly cases) evaluated *now*, not at the log's time. Load
  into a tenant without live scenarios or case routing unless that is intended.
- **Pseudonymise identifiers.** Mark fields `pseudonymise: true` in the mapping
  and set the key in the environment (below). Real key ids, IP addresses or
  account references then never reach the test tenant, but joins, distinct
  counts and "same value again" logic still work because the same value always
  maps to the same pseudonym.
- **Review a dry run first.** `--dry-run` validates the mapping, every row and
  the period filter, prints mapped samples (`--show-records N`, pseudonymised)
  and writes the summary; it needs no token and sends nothing. A real load also
  requires `--confirm-write`.
- Do not commit real logs, checkpoints or reports (`.gitignore` covers
  `*.checkpoint.json`, `runs/` and `.local/` here). The files in `examples/`
  are synthetic (merchant-a…, documentation address ranges 192.0.2.0/24,
  198.51.100.0/24, 203.0.113.0/24, 2001:db8::/32).

## Install and test

```bash
python3 -m venv .venv && . .venv/bin/activate
pip install -r tools/incident-log-loader/requirements-dev.txt   # or requirements.txt to run only
cd tools/incident-log-loader && python -m pytest -q
```

Runtime dependencies are `cryptography` (signs the API-client assertion) and
`PyYAML` (YAML mappings); everything else is the Python standard library
(3.11+). Timezones use `zoneinfo`; on a system without IANA zone data install
the `tzdata` package (or use `UTC`).

## Running

```bash
cd tools/incident-log-loader
export INCIDENT_LOADER_PSEUDONYM_KEY="$(openssl rand -hex 32)"   # keep it: re-runs need the same key

# 1. Dry run: validate and report, send nothing.
python -m incident_log_loader \
  --mapping examples/api_requests.mapping.yaml \
  --input 'runs/logs/access-2026-11-*.jsonl.gz' \
  --tenant-id "$TEST_TENANT_ID" \
  --from 2026-11-27T00:00:00Z --to 2026-12-01T00:00:00Z \
  --dry-run --show-records 5 --report runs/dry-run.json

# 2. Load (API client auth, as docker/test-fraud-scenarios-ec2.mjs uses).
python -m incident_log_loader \
  --mapping examples/api_requests.mapping.yaml \
  --input 'runs/logs/access-2026-11-*.jsonl.gz' \
  --tenant-id "$TEST_TENANT_ID" \
  --from 2026-11-27T00:00:00Z --to 2026-12-01T00:00:00Z \
  --ingestion-url "https://$GATEWAY_HOST/services/ingestion" \
  --auth client --client-id "$CLIENT_ID" --key-dir .local/client-auth \
  --token-url "https://$GATEWAY_HOST/oauth/token" \
  --report runs/load.json --confirm-write
```

`--ingestion-url` is the base without `/v1`: the gateway prefix
(`https://<host>/services/ingestion`) or a direct service URL
(`http://127.0.0.1:8082`). Interrupted? Run the same command again: it resumes
from the checkpoint (default `<report dir>/<mapping>.<tenant>.checkpoint.json`,
or `--checkpoint`).

Try it locally on the synthetic sample:

```bash
INCIDENT_LOADER_PSEUDONYM_KEY=$(openssl rand -hex 32) python -m incident_log_loader \
  --mapping examples/api_requests.mapping.yaml --input examples/sample_access_log.jsonl \
  --tenant-id 11111111-2222-4333-8444-555555555555 \
  --from 2026-11-27T00:00:00Z --to 2026-12-01T00:00:00Z --dry-run --show-records 2
```

### Authentication

| `--auth` | How | Use |
| :--- | :--- | :--- |
| `client` (default) | A registered API client exchanges a private_key_jwt assertion at the public `/oauth/token` (client_credentials, audience `urn:fraud:system`, scope `ingest:write`), refreshed before expiry. Key directory as written by `node backend/auth-service/scripts/client-proof.mjs keygen` (`key.json`, `private.pem`, `public.pem`). | Real stacks, through the gateway. The client needs `ingest:write` on the test tenant. |
| `token-command` | `<command> client <tenant-id>` prints a bearer token; re-run every 240 s and after a 401. Same convention as the benchmark harness `--token-command`. | Local stacks with a token helper. |
| `static` | Bearer token from `INCIDENT_LOADER_TOKEN` (environment only, never an argument). Not refreshed. | Short manual runs. |

A 401 triggers one token refresh (client/token-command) and a retry; a second
401, or a 403, stops the run.

## Mapping file

JSON (`.json`) or YAML (`.yaml`/`.yml`). See `examples/api_requests.mapping.yaml`
(JSON lines, `object_id` from the request id) and
`examples/api_requests.csv.mapping.json` (CSV, common-log-format timestamps,
hashed `object_id`).

| Key | Meaning |
| :--- | :--- |
| `object_type` | Target object type (tenant table) — must be published in the tenant's data model. |
| `timezone` | **Required.** IANA name or `UTC`, applied to timestamps that carry no offset. The loader never guesses a zone. |
| `event_time_field` | A mapped `timestamp` field: filtered by `--from`/`--to` (`from <= t < to`) and reported as the loaded event-time range. Required when a period is given. |
| `input.format` | `jsonl` (one object per line; blank lines ignored) or `csv` (header row). `input.delimiter` (`,`), `input.empty_as_null` (true). `--input-format` overrides. `.gz` files are decompressed while streaming. |
| `object_id` | Either `from_field: <mapped field>` (a unique log id such as a request id) or `hash_fields: [<mapped fields>]`. Optional `prefix`, `target_field` (default `object_id`, the data model's record lookup field) and, for hashes, `include_source_position` (adds `<file name>:<record number>` so that byte-identical log lines stay distinct records). |
| `pseudonymisation` | `key_env` (default `INCIDENT_LOADER_PSEUDONYM_KEY`), `prefix` (`p_`), `length` (32 hex characters, 16–64). |
| `fields.<target>` | One entry per target field (below). Targets not listed are not sent; ingestion rejects unknown fields and missing non-nullable fields. |

Field spec:

| Key | Meaning |
| :--- | :--- |
| `type` | `string`, `int`, `float`, `bool`, `timestamp`, `ip_address` (the ingestion contract types). |
| `source` | Source field, a dotted path into nested JSON (`client.ip`; an exact key containing a dot wins), or a list of paths (first non-empty wins). Default: the target name. |
| `value` | A constant instead of `source` (e.g. `environment: production`). |
| `required` | Reject the row when the value is missing or empty (`missing_required:<field>`). Otherwise a missing value is sent as `null`. |
| `default` | Used when the source is missing (then coerced like any value). |
| `values` | Translation table applied before coercion (`"*"` = any other value); a value not in the table without `"*"` is rejected (`unmapped_value`). |
| `format` | Timestamps: `rfc3339` (default; `Z`, `±hh:mm` or no offset), `epoch_s`, `epoch_ms`, `clf` (`27/Nov/2026:08:00:01 +0000`), or a `strptime` pattern. |
| `timezone` | Per-field override of the mapping timezone. |
| `lowercase`, `max_length` | Strings only; over-long values are rejected (`too_long`), never truncated. |
| `pseudonymise` | Strings only: replace the value by `prefix + HMAC-SHA256(key, field name ‖ 0x00 ‖ value)`. A pseudonym is not a valid IP address, so map IPs to be pseudonymised into a `string` field. |

Coercion is strict: `"4.2"` is not an int, `"maybe"` is not a bool, a NaN is
not a float, an invalid IP is rejected, IPs are normalised (`2001:DB8::0:1` →
`2001:db8::1`), and timestamps are sent as RFC 3339 UTC (`…Z`). Rejections are
counted per `reason:field` and never include values.

## Idempotency and re-runs

- **Deterministic `object_id`.** From a log id, or a SHA-256 over the chosen
  *mapped* values (normalised, after pseudonymisation), so formatting
  differences in the source do not create new records. Hashed ids therefore
  depend on the pseudonymisation key: keep the same key for re-runs.
- **Ingestion upserts by `object_id`.** A record sent again is `updated`, not
  duplicated. Ingestion computes rollup deltas from the old and new row
  (`tenant_data_writer.go` `patchRecord`), so re-sending identical values
  leaves rollups, and therefore monitor inputs, unchanged. It does emit a
  `record.updated` outbox event.
- **Deterministic `Idempotency-Key` per batch** (`incident-log-loader:` +
  SHA-256 of tenant, object type and the batch body). Every retry of a batch
  carries the same key, so a batch whose response was lost (timeout, reset) is
  *replayed* by ingestion from its stored response and not written twice. A
  re-run with the same batching replays every batch (`replayed` in the
  report, nothing written); a re-run with a different `--batch-size` upserts.
- **Repeated `object_id`s in one batch** are refused by ingestion
  (`duplicate_object_id`). The loader sends the earlier rows first when it
  meets a repeat, so the repeat becomes an upsert (last write wins) whatever the
  batch size; the report counts them (`duplicate_object_ids`). Many repeats
  usually mean the `object_id` choice is too coarse (add fields or
  `include_source_position`).

## Batching, retries, rate limits, memory

- One sender, input order, batches of up to 500 rows (`--batch-size`, the
  ingestion maximum). Memory is one batch plus the current record, whatever
  the file size; records over 1 MiB are rejected (`record_too_large`).
- **422 (validation).** Ingestion writes nothing for a batch with any invalid
  record. The loader removes the rows ingestion names (by `object_id`), counts
  them as `rejected_server` (`<code>:<field>`), and resends the rest; when an
  error names no row, it bisects to isolate it. Request-level errors
  (`unknown_object_type`, …) stop the run.
- **Retries** on 408, 429 (`write_path_overloaded`), 500, 502, 503, 504 and
  transport errors: up to `--max-attempts` (8), exponential backoff with
  jitter capped at `--max-backoff` (30 s), honouring `Retry-After` (seconds
  or an HTTP date, capped at 300 s). Exhausted retries stop the run at the last
  checkpoint (exit 3). 400, 403, 404, 409 (`idempotency_key_reused`,
  `tenant_not_writable`) stop the run immediately.
- **Rate limits:** `--max-requests-per-second` (default 5) and
  `--max-rows-per-second` (default 1000), token buckets. Each ingestion batch
  holds one write slot (`WRITE_PATH_CONCURRENCY_LIMIT`) and one database
  connection for one short transaction; with one sender the loader adds at most
  one concurrent request to the shared database budget. Raise the limits only
  after watching ingestion latency and 429s; the defaults keep a 4-day log of a
  few million rows to roughly an hour.

## Checkpoint and resume

The checkpoint (JSON, written atomically after every acknowledged batch:
temporary file, fsync, rename) stores the position (input file index, records
handled in that file), the cumulative counters, and the run identity: mapping
SHA-256, tenant, object type, ingestion URL, each input's name, size and hash
of its first 64 KiB, the period and a fingerprint of the pseudonymisation key
(not the key). Re-running the same command resumes after the last acknowledged
batch; a different identity is refused (pass `--restart` or another
`--checkpoint`). A crash between a successful request and the checkpoint write
re-sends at most that one batch, which ingestion replays (same key).
A completed checkpoint makes a re-run a no-op (`already_completed`).
Resuming re-reads (but does not re-send) the records before the position.

## Summary report

Printed to stderr and, with `--report`, written as JSON:

| Field | Meaning |
| :--- | :--- |
| `status` | `completed`, `aborted` (see `error`), `already_completed` |
| `rows_read` | Records read (a bad line counts) |
| `rows_valid` | Mapped successfully and inside the period |
| `rows_sent`, `created`, `updated`, `replayed` | Acknowledged by ingestion; `replayed` = answered from a stored idempotent response (nothing written by this run) |
| `rejected_local`, `rejected_server`, `rows_rejected` | Counts by `reason:field`; local = parse/mapping, server = ingestion validation |
| `skipped_outside_period` | Valid rows outside `--from`/`--to` |
| `duplicate_object_ids` | Repeats sent as upserts |
| `retries` | By reason (`http_429`, `transport_…`) |
| `event_time_min`, `event_time_max` | Range of the loaded event times — use it for the replay window |
| `samples` | Up to 25 rejected rows as `{file, record, reason}` (no values) |

Exit codes: 0 completed, 2 configuration error (nothing sent), 3 aborted
(resume later), 4 completed with rejected rows and `--strict`.

## Backtesting monitors on the loaded period

Monitors read rollups, and rollups bucket each record by its own time field,
so records loaded today land in the 27–30 November buckets when the mapping's
timestamp is the log's event time. Steps (decision-engine README, "Monitors" →
"Replay and dry-run jobs"; ingestion README for rollups):

1. **Before or after loading, define the source.** Create the rollup (or
   profile) over the loaded object type with `time_field` = the event-time
   field (`POST /v1/tenants/{t}/rollups` on ingestion, capability
   `ingest:write`). A definition created after the load backfills from the
   tenant table; wait until its status is `ready` (`GET /v1/tenants/{t}/rollups`
   or `GET /v1/tenants/{t}/profiles`, capability `records:read`). Then check that the applier has caught up
   (`GET /v1/admin/rollup-metrics`, capability `metrics:read`); the applier runs
   every `ROLLUP_APPLY_INTERVAL` (5 s).
2. **Create the monitor** (`POST /v1/tenants/{t}/monitors` on the decision
   engine, capability `monitors:write`, human principal) whose `source` is that
   rollup — or skip this and use a dry run of an unsaved spec.
3. **Submit the replay** over the loaded window (use the report's
   `event_time_min`/`event_time_max`, rounded out to the monitor's windows):

   ```bash
   curl -sS -X POST "$DECISION_ENGINE/v1/tenants/$TEST_TENANT_ID/monitors/$MONITOR_ID/replay" \
     -H "Authorization: Bearer $HUMAN_TOKEN" -H 'Content-Type: application/json' \
     -H 'Idempotency-Key: incident-backtest-2026-11-27' \
     -d '{"from": "2026-11-27T00:00:00Z", "to": "2026-12-01T00:00:00Z"}'
   # or, for an unsaved spec (monitors:write):
   #   POST /v1/tenants/$TEST_TENANT_ID/monitors/dry-run  {"spec": {...}, "from": ..., "to": ...}
   ```

   The answer is **202** with the job and
   `Location: /v1/tenants/{t}/monitor-replays/{jobId}`. A replay of the saved
   spec needs `monitors:read`; dry runs and proposed specs need
   `monitors:write`. Limits: at most 1,000 windows and windows × `max_groups`
   ≤ 500,000; at most `MONITOR_REPLAY_MAX_ACTIVE_PER_TENANT` active jobs
   (`429 replay_limit`).
4. **Poll** `GET /v1/tenants/{t}/monitor-replays/{jobId}` every 1–2 s until
   `status` is `succeeded`, `failed` or `cancelled`; then read
   `GET .../events` (signal open/update/resolve per window and group) and
   `GET .../windows` (per-window outcome), both keyset-paginated. A replay
   stores no signals; the job and its results expire after
   `MONITOR_REPLAY_RETENTION` (24 h).

Rules and scenarios are a different matter: loading records does not
re-evaluate rules *at the logs' historical times*. Ingestion-triggered or later
evaluations run now, and statistical functions anchor their windows at the
trigger/ingestion time (decision-engine README, `is_novel` trigger-time
semantics), so a rule backtest at historical event time is not something this
tool provides.

## Limitations

- One sender: throughput is bounded by one request at a time (by design, to
  keep checkpoints exact and the database footprint at one connection).
- Resume re-reads earlier records of the current file (no byte seeking,
  because CSV records may span lines); cost is a sequential read.
- Hash-based `object_id`s without `include_source_position` merge
  byte-identical log lines into one record; with it, ids depend on file names
  and line numbers, so keep input files unchanged between runs.
- Only JSON lines and CSV are parsed; other formats (e.g. raw combined log
  lines) need converting to one of them first.
- The integration tests use a fake ingestion service (`tests/fake_ingestion.py`)
  whose responses are validated against the ingestion OpenAPI document; the
  loader has not been run against a live stack in this change.
