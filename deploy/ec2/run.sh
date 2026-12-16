#!/usr/bin/env bash
set -euo pipefail
umask 077
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
state="$root/.local/ec2"
action=${1:-help}
shift || true
node_image=node:22-alpine
usage='Usage: run.sh configure|check|up [--skip-build] [--auth-v9-cutover]|backup|verify|status|stop|auth-admin [arguments]'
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
case "$action" in up|backup|stop|auth-admin) lock_state ;; esac
project=fraud-ec2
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
edge=(tls-edge)
if grep -Fxq "EC2_ACCESS_MODE='private-http'" "$state/compose.env"; then
  export COMPOSE_PROFILES=local-idp,screening-worker
  compose+=(-f "$root/deploy/ec2/compose.private-http.yml")
  edge=()
fi
rds=${FRAUD_RDS_MODE:-0}
trainer=0
reviewer=0
mailpit=0
rds_binding="$state/rds-target"
if [[ $rds == 1 ]]; then
  export COMPOSE_PROFILES=local-idp,screening-worker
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
  if [[ ${FRAUD_RDS_MAILPIT:-0} == 1 ]]; then
    mailpit=1
    mailpit_env="$root/.local/fraud-ec2/mailpit.env"
    if [[ $action == up ]]; then
      node_task deploy/ec2/mailpit.mjs prepare
    elif [[ ! -f $mailpit_env ]]; then
      echo 'Mailpit is not configured yet. Run rds.py up --with-mailpit first.' >&2
      exit 1
    fi
    # Do not let ambient settings override the capture credentials or expose the inbox.
    unset AUTH_INVITATION_KEY MAILPIT_UI_PASSWORD MAILPIT_APP_ORIGIN
    export MAILPIT_UI_BIND=127.0.0.1 MAILPIT_UI_PORT=8025
    compose+=(--env-file "$mailpit_env" -f "$root/docker-compose.mailpit.yml")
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
  docker run --rm --network fraud-ec2_internal --user "$(id -u):$(id -g)" --mount "type=bind,source=$root,target=/workspace,readonly" --workdir /workspace "$node_image" node deploy/ec2/probe.mjs "$@"
}
backup() {
  local stamp
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
  mkdir -p "$state/backups"
  chmod 700 "$state/backups"
  "${compose[@]}" exec -T postgres pg_dump -U fraud -d fraud -Fc >"$state/backups/$stamp.dump.partial"
  mv -- "$state/backups/$stamp.dump.partial" "$state/backups/$stamp.dump"
  tar -czf "$state/backups/$stamp-identity.tgz.partial" -C "$root" .local/auth-provider .local/ec2/compose.env
  mv -- "$state/backups/$stamp-identity.tgz.partial" "$state/backups/$stamp-identity.tgz"
  echo 'Private database and identity backup saved under .local/ec2/backups/.'
}
prepare_auth_upgrade() {
  local deployment_info schema_version max_connections reserved_connections containers container store service legacy=0
  for service in auth-service auth-migrate; do
    # Both services use Compose's default project-service image name.
    if ! store=$(docker image inspect --format '{{index .Config.Labels "io.fraud.auth.client-proof-store"}}' "$project-$service") || [[ $store != postgres-v1 ]]; then
      echo 'Build the current Auth runtime and migration images before deploying.' >&2
      return 1
    fi
  done
  deployment_info=$("${compose[@]}" run --rm -T --no-deps --pull never auth-migrate -action deployment-info)
  if [[ ! $deployment_info =~ ^[0-9]\ [1-9][0-9]*\ [0-9]+$ ]]; then
    echo 'This deployment supports identity schemas through v9. Check the migration image and database.' >&2
    return 1
  fi
  read -r schema_version max_connections reserved_connections <<<"$deployment_info"
  containers=$("${compose[@]}" ps --all --quiet auth-service)
  for container in $containers; do
    store=$(docker inspect --format '{{index .Config.Labels "io.fraud.auth.client-proof-store"}}' "$container")
    if [[ $store != postgres-v1 ]]; then
      legacy=1
    fi
  done
  "${compose[@]}" config --format json | docker run --rm --network none -i \
    --user "$(id -u):$(id -g)" --mount "type=bind,source=$root,target=/workspace,readonly" \
    --env EC2_LIVE_CONNECTION_RESERVE --env EC2_DECISION_JOB_BUDGET --env EC2_REPORTING_CONNECTION_BUDGET \
    --workdir /workspace "$node_image" node deploy/ec2/replicas.mjs \
    "$schema_version" "$legacy" "$max_connections" "$reserved_connections" "$root"
  if [[ $legacy == 0 && ( $schema_version == 0 || $schema_version == 9 ) ]]; then
    return
  fi
  if [[ $auth_v9_cutover != 1 ]]; then
    echo 'Retiring legacy Auth requires a planned interruption. Re-run up with --auth-v9-cutover.' >&2
    return 1
  fi
  if [[ -n $containers ]]; then
    "${compose[@]}" stop --timeout 35 auth-service
  fi
  echo 'Auth is stopped. Waiting 75 seconds for legacy client proofs to expire.'
  sleep 75
}
case "$action" in
  check)
    echo 'EC2 configuration and Compose model are valid.'
    ;;
  up)
    skip_build=0
    auth_v9_cutover=0
    for option in "$@"; do
      case "$option" in
        --skip-build) skip_build=1 ;;
        --auth-v9-cutover) auth_v9_cutover=1 ;;
        *) echo "$usage" >&2; exit 1 ;;
      esac
    done
    "$BASH" "$root/deploy/ec2/runtime-key-permissions.sh" "$root/.local/auth-provider" "$trainer" "$reviewer"
    if [[ $reviewer == 1 ]]; then
      chgrp 65532 "$ADAPTATION_DEPLOYMENT_DIRECTORY"/{config,service}.json
      chmod 0640 "$ADAPTATION_DEPLOYMENT_DIRECTORY"/{config,service}.json
    fi
    if [[ $rds == 1 ]]; then
      local_db=$(docker ps --filter label=com.docker.compose.project=fraud-ec2 --filter label=com.docker.compose.service=postgres --format '{{.ID}}')
      [[ -z "$local_db" ]] || { echo 'Stop the local EC2 stack before switching to RDS; its data is not copied automatically.' >&2; exit 1; }
      "${compose[@]}" run --rm -T --no-deps keycloak-db-init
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
    prepare_auth_upgrade
    # Router/TLS/identity precede auth's strict HTTPS OIDC discovery.
    "${compose[@]}" up -d --wait --wait-timeout 300 keycloak api-gateway ${edge[@]+"${edge[@]}"}
    "${compose[@]}" exec -T keycloak /bin/bash -s <"$root/deploy/ec2/keycloak.sh"
    probe --identity-only --wait
    "${compose[@]}" up -d --wait --wait-timeout 300
    if [[ $mailpit == 1 ]]; then
      docker run --rm --network fraud-ec2_internal --user "$(id -u):$(id -g)" \
        --mount "type=bind,source=$root,target=/workspace,readonly" --workdir /workspace \
        "$node_image" node deploy/ec2/mailpit.mjs configure-provider
    fi
    probe --wait
    echo 'EC2 deployment is ready. Use the configured application URL.'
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
  auth-admin)
    "${compose[@]}" exec -T auth-service /app/admin "$@"
    ;;
  stop)
    "${compose[@]}" stop
    ;;
  *)
    echo "$usage" >&2
    exit 1
    ;;
esac
