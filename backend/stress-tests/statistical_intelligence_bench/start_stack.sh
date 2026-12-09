#!/usr/bin/env bash
# Starts the six service processes for a disposable benchmark stack (the settings used for the
# Phase 0 baseline). Usage: start_stack.sh WORKDIR
#   WORKDIR/head/backend  source tree the binaries were built from (migrations are read from it)
#   WORKDIR/bin           data-model-{server,worker}, ingestion-{server,worker}, decision-engine-{server,worker}
#   WORKDIR/auth          output of `benchauth keys`
# Logs go to WORKDIR/logs; PIDs to WORKDIR/stack.pids. Override DATABASE_URL to point elsewhere;
# it must name a disposable database. Settings not exported below pass through from the caller's
# environment; the Phase 3 statistical runs added ENABLE_ROLLUP_AGGREGATES=true and
# PROFILE_REFRESH_INTERVAL=30s this way (record them with --feature-flag). Trees before 3f3356f
# share one River schema, so only one worker's periodic jobs run there; build from 3f3356f or later.
# Ingestion worker defaults since the rollup_apply split (ingestion README "Rollup worker settings"):
# ROLLUP_APPLY_INTERVAL=5s (was 15s) on its own ROLLUP_APPLY_QUEUE_NAME=rollup_apply queue with
# ROLLUP_APPLY_QUEUE_WORKERS=1, so the worker needs WORKER_DATABASE_MAX_CONNS >= 3 + 1 + 1 = 5 when
# ENABLE_ROLLUP_AGGREGATES=true (one more than before). Older builds ignore the apply-queue settings.
set -euo pipefail
S="${1:?usage: start_stack.sh WORKDIR}"
export DATABASE_URL="${DATABASE_URL:-postgres://postgres:test@127.0.0.1:55433/si_phase0_disposable?sslmode=disable}"
python3 "$(dirname "$0")/run_bench.py" check-target --database-url "$DATABASE_URL" >/dev/null
mkdir -p "$S/logs"
export LOG_LEVEL=warn GIN_MODE=release HTTP_CLIENT_TIMEOUT=10s
export DATA_MODEL_SERVICE_URL=http://127.0.0.1:18180 INGESTION_SERVICE_URL=http://127.0.0.1:18181
export PLATFORM_AUTH_KEYS_FILE="$S/auth/public-keys.json"
# Mirrors docker-compose.yml defaults for the services under test.
export INDEX_WORKER_POLL_INTERVAL=2s INDEX_WORKER_MAX_ATTEMPTS=5 INDEX_WORKER_RETRY_BASE_DELAY=5s INDEX_WORKER_RETRY_MAX_DELAY=2m
export DATABASE_MAX_CONNS=0 DATABASE_MIN_CONNS=0 WORKER_DATABASE_MAX_CONNS=4 DATA_MODEL_READ_MODE=sql
export DATA_MODEL_CACHE_MAX_ENTRIES=128 DATA_MODEL_CACHE_MAX_BYTES=16777216
export WRITE_PATH_CONCURRENCY_LIMIT=200 WRITE_PATH_OVERLOAD_MODE=defer_async AGGREGATE_QUERY_CONCURRENCY_LIMIT=16
export WORKER_MODE=poll WORKER_BATCH_LIMIT=100 AGGREGATE_PUSHDOWN_MODE=enabled AGGREGATE_PUSHDOWN_AGGREGATES=count,sum,avg,count_distinct
export LIVE_DECISION_MODE=sync LIVE_ASYNC_FALLBACK_ENABLED=false TENANT_DATA_READ_MODE=ingestion_http AGGREGATE_SQL_STATEMENT_TIMEOUT=500ms
export GEOIP_MMDB_PATH=
start() { local id=$1 dir=$2 port=$3 bin=$4
  (cd "$S/head/backend/$dir" && PORT=$port PLATFORM_AUTH_AUDIENCE="urn:fraud:${dir}" \
     PLATFORM_AUTH_SIGNING_KEY_FILE="$S/auth/$id.pem" PLATFORM_AUTH_SIGNING_KEY_ID="bench-$id" PLATFORM_AUTH_SERVICE_ID="$id" \
     nohup "$S/bin/$bin" > "$S/logs/$bin.log" 2>&1 & echo $! >> "$S/stack.pids") ; }
: > "$S/stack.pids"
WORKER_POLL_INTERVAL=2s start data-model-service data-model-service 18180 data-model-server
WORKER_POLL_INTERVAL=2s start data-model-worker data-model-service 18190 data-model-worker
WORKER_POLL_INTERVAL=5s WORKER_MAX_ATTEMPTS=3 start ingestion-service ingestion-service 18181 ingestion-server
WORKER_POLL_INTERVAL=5s WORKER_MAX_ATTEMPTS=3 WORKER_DATABASE_MAX_CONNS="${INGESTION_WORKER_DATABASE_MAX_CONNS:-5}" \
  start ingestion-worker ingestion-service 18191 ingestion-worker
WORKER_POLL_INTERVAL=15s start decision-engine-service decision-engine-service 18182 decision-engine-server
WORKER_POLL_INTERVAL=15s start decision-engine-worker decision-engine-service 18192 decision-engine-worker
