#!/usr/bin/env bash
set -euo pipefail
umask 077
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
state="$root/.local/ec2"
action=${1:-help}
shift || true
node_image=node:22-alpine
if [[ $action == help || $action == --help ]]; then
  echo 'Usage: run.sh configure|check|up [--skip-build]|backup|verify|status|stop|auth-admin [arguments]'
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
compose=(docker compose --project-directory "$root" --env-file "$state/compose.env" -p fraud-ec2 -f "$root/docker-compose.yml" -f "$root/docker-compose.gateway.yml" -f "$root/deploy/ec2/compose.yml")
edge=(tls-edge)
if grep -Fxq "EC2_ACCESS_MODE='private-http'" "$state/compose.env"; then
  export COMPOSE_PROFILES=local-idp,screening-worker
  compose+=(-f "$root/deploy/ec2/compose.private-http.yml")
  edge=()
fi
rds=${FRAUD_RDS_MODE:-0}
trainer=0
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
case "$action" in
  check)
    echo 'EC2 configuration and Compose model are valid.'
    ;;
  up)
    [[ $# == 0 || ( $# == 1 && $1 == --skip-build ) ]] || { echo 'Usage: up [--skip-build]' >&2; exit 1; }
    "$BASH" "$root/deploy/ec2/runtime-key-permissions.sh" "$root/.local/auth-provider" "$trainer"
    if [[ $rds == 1 ]]; then
      local_db=$(docker ps --filter label=com.docker.compose.project=fraud-ec2 --filter label=com.docker.compose.service=postgres --format '{{.ID}}')
      [[ -z "$local_db" ]] || { echo 'Stop the local EC2 stack before switching to RDS; its data is not copied automatically.' >&2; exit 1; }
      "${compose[@]}" run --rm -T --no-deps keycloak-db-init
    fi
    if [[ ${1:-} != --skip-build ]]; then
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
    # Router/TLS/identity precede auth's strict HTTPS OIDC discovery.
    "${compose[@]}" up -d --wait --wait-timeout 300 keycloak api-gateway ${edge[@]+"${edge[@]}"}
    "${compose[@]}" exec -T keycloak /bin/bash -s <"$root/deploy/ec2/keycloak.sh"
    probe --identity-only --wait
    "${compose[@]}" up -d --wait --wait-timeout 300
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
    echo 'Usage: run.sh configure|check|up [--skip-build]|backup|verify|status|stop|auth-admin [arguments]' >&2
    exit 1
    ;;
esac
