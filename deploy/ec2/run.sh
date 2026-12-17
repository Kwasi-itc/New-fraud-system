#!/usr/bin/env bash
set -euo pipefail
umask 077
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
state="$root/.local/ec2-open"
action=${1:-help}
shift || true
node_image=node:22-alpine
usage='Usage: run.sh configure|check|up [--skip-build] [--monitor [--policy FILE] [--apply]]|monitor [--policy FILE] [--apply]|pause|backup|verify|status|stop|scaling [--once|--policy FILE --apply]'
if [[ $action == help || $action == --help ]]; then
  echo "$usage"
  exit 0
fi

node_task() {
  docker run --rm --user "$(id -u):$(id -g)" --mount "type=bind,source=$root,target=/workspace" --workdir /workspace "$node_image" node "$@"
}
lock_state() {
  mkdir -p "$state"
  chmod 700 "$state"
  exec 9>"$state/deploy.lock"
  flock -n 9 || { echo 'Another deployment, configuration update or backup is running.' >&2; exit 1; }
}
if [[ $action == configure ]]; then
  lock_state
  node_task deploy/ec2/configure.mjs "$@"
  exit
fi
if [[ ! -f "$state/compose.env" ]]; then
  echo 'Run configure with --private-ip, or --domain and --email, first.' >&2
  exit 1
fi
source "$root/deploy/scaling/launch.sh"
scaling_options "$action" "$@"
case "$action" in up|backup|stop|scaling|monitor) lock_state ;; esac
project=fraud-open-ec2
if [[ $action == pause ]]; then exec node "$root/deploy/scaling/run.mjs" --pause "$project"; fi
# Leave individual flags intact on existing deployments. An explicit mode
# configures both readers and the Ingestion capture/apply pair together.
case "${EC2_ROLLUP_MODE:-}" in
  '') ;;
  shadow|serve)
    export ENABLE_ROLLUP_AGGREGATES=true TENANT_DATA_READ_MODE=direct_db
    export DECISION_ENABLE_ROLLUP_AGGREGATES=true DECISION_ROLLUP_SHADOW_MODE=false
    if [[ $EC2_ROLLUP_MODE == shadow ]]; then export DECISION_ROLLUP_SHADOW_MODE=true; fi
    ;;
  raw)
    # Keep capturing deltas while bypassing the accelerated reads.
    export ENABLE_ROLLUP_AGGREGATES=true TENANT_DATA_READ_MODE=direct_db
    export DECISION_ENABLE_ROLLUP_AGGREGATES=false DECISION_ROLLUP_SHADOW_MODE=false
    ;;
  *) echo 'EC2_ROLLUP_MODE must be raw, shadow or serve.' >&2; exit 1 ;;
esac
compose=(docker compose --project-directory "$root" --env-file "$state/compose.env" -p "$project" -f "$root/docker-compose.yml" -f "$root/docker-compose.gateway.yml" -f "$root/deploy/ec2/compose.yml")
if grep -Fxq "EC2_ACCESS_MODE='private-http'" "$state/compose.env"; then
  export COMPOSE_PROFILES=screening-worker
  compose+=(-f "$root/deploy/ec2/compose.private-http.yml")
fi
rds=${FRAUD_RDS_MODE:-0}
case "${FRAUD_SCALING:-0}" in
  0)
    if [[ $action == scaling ]]; then
      echo 'Deploy with FRAUD_SCALING=1 first and use it again for scaling.' >&2
      exit 1
    fi
    ;;
  1)
    if [[ $rds == 1 ]]; then
      echo 'Automatic scaling requires local PostgreSQL telemetry. RDS is unsupported.' >&2
      exit 1
    fi
    export COMPOSE_PROFILES=screening-worker
    compose+=(-f "$root/deploy/scaling/services.yml")
    ;;
  *) echo 'FRAUD_SCALING must be 0 or 1.' >&2; exit 1 ;;
esac
trainer=0
reviewer=0
rds_binding="$state/rds-target"
if [[ $rds == 1 ]]; then
  export COMPOSE_PROFILES=screening-worker
  target="${FRAUD_RDS_HOST:?Use rds.py}:${FRAUD_RDS_PORT:?Use rds.py}/${FRAUD_RDS_DATABASE:?Use rds.py}"
  if [[ -f "$rds_binding" && $(<"$rds_binding") != "$target" ]]; then
    echo 'This deployment is bound to a different RDS target. An explicit migration is required.' >&2
    exit 1
  fi
  compose+=(-f "$root/deploy/ec2/compose.rds.yml")
  if [[ ${FRAUD_RDS_TRAINER:-0} == 1 ]]; then
    trainer=1
    compose+=(-f "$root/docker-compose.anomaly-trainer.yml" -f "$root/deploy/ec2/compose.rds-trainer.yml" --profile anomaly-trainer)
  elif [[ $action == up ]] && grep -Eq "^ANOMALY_TRAINER_DATABASE_URL=('[^']+'|\"[^\"]+\"|[^'\"[:space:]]+)" "$state/compose.env"; then
    echo 'This deployment configures the anomaly trainer; pass --trainer-database-url-file to rds.py.' >&2
    exit 1
  fi
  if [[ ${FRAUD_RDS_AI_ASSIST:-0} == 1 ]]; then
    reviewer=1
    compose+=(-f "$root/docker-compose.adaptation-review.yml" -f "$root/deploy/ec2/compose.rds-ai-assist.yml" --profile ai-assist)
  fi
elif [[ -f "$rds_binding" ]]; then
  echo 'This deployment is bound to RDS. Use deploy/ec2/rds.py; refusing local PostgreSQL mode.' >&2
  exit 1
# Optional anomaly trainer: enabled by a nonempty ANOMALY_TRAINER_DATABASE_URL in
# compose.env (the read-only role; see docs/statistical-intelligence-deployment.md).
elif grep -Eq "^ANOMALY_TRAINER_DATABASE_URL=('[^']+'|\"[^\"]+\"|[^'\"[:space:]]+)" "$state/compose.env"; then
  trainer=1
  compose+=(-f "$root/docker-compose.anomaly-trainer.yml" --profile anomaly-trainer)
fi
if [[ $rds == 1 ]]; then
  node_task deploy/ec2/configure.mjs --check
else
  # Also support existing local deployments whose saved env predates this setting.
  EC2_MIGRATION_DATABASE_URL=$(node_task deploy/ec2/configure.mjs --migration-url)
  export EC2_MIGRATION_DATABASE_URL
fi
"${compose[@]}" config --quiet

probe() {
  docker run --rm --network fraud-open-ec2_internal --user "$(id -u):$(id -g)" --mount "type=bind,source=$root,target=/workspace,readonly" --workdir /workspace "$node_image" node deploy/ec2/probe.mjs "$@"
}
backup() {
  local stamp
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
  mkdir -p "$state/backups"
  chmod 700 "$state/backups"
  "${compose[@]}" exec -T postgres pg_dump -U fraud -d fraud -Fc >"$state/backups/$stamp.dump.partial"
  mv -- "$state/backups/$stamp.dump.partial" "$state/backups/$stamp.dump"
  echo 'Private database backup saved under .local/ec2-open/backups/.'
}
check_pool_budget() {
  local limits max_connections reserved_connections
  limits=$("${compose[@]}" run --rm -T --no-deps --pull never data-model-migrate connection-limits)
  [[ $limits =~ ^[1-9][0-9]*\ [0-9]+$ ]] || { echo 'Failed to read database limits.' >&2; return 1; }
  read -r max_connections reserved_connections <<<"$limits"
  "${compose[@]}" config --format json | docker run --rm --network none -i \
    --user "$(id -u):$(id -g)" --mount "type=bind,source=$root,target=/workspace,readonly" \
    --env EC2_LIVE_CONNECTION_RESERVE --env EC2_DECISION_JOB_BUDGET --env EC2_REPORTING_CONNECTION_BUDGET \
    --workdir /workspace "$node_image" node deploy/ec2/replicas.mjs \
    "$max_connections" "$reserved_connections" "$root"
}
case "$action" in
  monitor)
    scaling_start "$root" "${compose[@]:2}"
    ;;
  scaling)
    command -v node >/dev/null || { echo 'Install Node.js 22+ on the Docker host.' >&2; exit 1; }
    # Keep the same deployment lock until the controller exits.
    exec node "$root/deploy/scaling/run.mjs" "$@" -- "${compose[@]:2}"
    ;;
  check)
    echo 'EC2 configuration and Compose model are valid.'
    ;;
  up)
    echo 'Open workspace. Everyone who can reach this deployment can change every tenant.' >&2
    if [[ $monitored == 1 ]]; then scaling_check "$root" "${compose[@]:2}"; fi
    if [[ $reviewer == 1 ]]; then
      chgrp 65532 "$ADAPTATION_DEPLOYMENT_DIRECTORY"/{config,service}.json
      chmod 0640 "$ADAPTATION_DEPLOYMENT_DIRECTORY"/{config,service}.json
    fi
    if [[ $rds == 1 ]]; then
      local_db=$(docker ps --filter label=com.docker.compose.project=fraud-open-ec2 --filter label=com.docker.compose.service=postgres --format '{{.ID}}')
      [[ -z "$local_db" ]] || { echo 'Stop the local EC2 stack before switching to RDS; its data is not copied automatically.' >&2; exit 1; }
    fi
    if [[ $skip_build == 0 ]]; then
      # Avoid simultaneous Go/Next builds consuming the entire EC2 memory budget.
      COMPOSE_BAKE=false "${compose[@]}" --parallel 1 build
    fi
    if [[ $rds == 1 ]]; then
      printf '%s\n' "$target" >"$rds_binding.tmp"
      mv -- "$rds_binding.tmp" "$rds_binding"
    else
      "${compose[@]}" up -d --wait --wait-timeout 120 postgres
      backup
    fi
    check_pool_budget
    "${compose[@]}" up -d --wait --wait-timeout 300
    probe --wait
    echo 'EC2 deployment is ready. Use the configured application URL.'
    if [[ $monitored == 1 ]]; then scaling_start "$root" "${compose[@]:2}"; fi
    ;;
  backup)
    backup
    ;;
  verify)
    probe
    ;;
  status)
    "${compose[@]}" ps
    ;;
  stop)
    scaling_stop_monitor "$root" "$project"
    "${compose[@]}" stop
    ;;
  *)
    echo "$usage" >&2
    exit 1
    ;;
esac
