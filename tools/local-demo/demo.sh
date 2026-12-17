#!/usr/bin/env bash
# Local end-to-end demo of the fraud system: two tenants, live scoring, anomaly model, cases and monitors.
# See tools/local-demo/README.md. Everything runs under the compose project "fraud-open-demo" with its own
# network and volume; no other project's containers or volumes are touched.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DEMO_DIR="$ROOT/.local/demo-open"
TOOLS="$ROOT/tools/local-demo"
PROJECT=fraud-open-demo
cmd="${1:-}"; shift || true
source "$ROOT/deploy/scaling/launch.sh"
scaling_options "$cmd" "$@"
if [[ $monitored == 1 ]]; then
  # The dedicated demo includes the trainer. Make room for the default
  # 150-connection application budget plus the deployment reserve of 20.
  export SCALING_POSTGRES_MAX_CONNECTIONS="${SCALING_POSTGRES_MAX_CONNECTIONS:-170}"
  [[ $SCALING_POSTGRES_MAX_CONNECTIONS =~ ^[1-9][0-9]*$ ]] || { echo 'Invalid PostgreSQL connection limit.' >&2; exit 2; }
fi
COMPOSE=(docker compose --env-file "$DEMO_DIR/compose.env" -p "$PROJECT"
  -f "$ROOT/docker-compose.yml" -f "$ROOT/docker-compose.gateway.yml"
  -f "$ROOT/docker-compose.anomaly-trainer.yml" -f "$TOOLS/compose.demo.yml")

case "${FRAUD_SCALING:-0}" in
  0) ;;
  1)
    COMPOSE+=(--profile screening-worker --profile anomaly-trainer -f "$ROOT/deploy/scaling/services.yml")
    if [[ -n ${SCALING_POSTGRES_MAX_CONNECTIONS:-} ]]; then
      COMPOSE+=(-f "$ROOT/deploy/scaling/postgres-lab.yml")
    fi
    ;;
  *) echo 'FRAUD_SCALING must be 0 or 1.' >&2; exit 2 ;;
esac

usage() {
  cat <<'EOF'
Usage: tools/local-demo/demo.sh COMMAND [options]

  up [--skip-build] [--monitor [--policy FILE] [--apply]]
                     start the demo, optionally with Grafana and a foreground controller
  monitor [--policy FILE] [--apply]
                     resume monitoring a demo started with up --monitor
  pause              stop the controller and leave the dashboard and demo running
  stop               stop the demo and its monitor, preserving data
  scaling [--once]   observe the running demo after FRAUD_SCALING=1 up (see docs/auto-scaling.md)
  seed               create tenants, case profiles, data models, statistics, scenarios, feature sets, inboxes, monitors
                     run seed --help for options to target a running EC2 demo deployment
  history [--days N] backfill N days (default 21) of backdated normal traffic and replay recent days for training
                     run history --help for options to target a running EC2 demo deployment
  train              train the anomaly models through the trainer, wait for the gate and approve them as admin
  retrain [--timeout S] [--keep-settings]
                     retrain over the active models (same flow; needs live traffic for the shadow sample;
                     temporarily sets schedule.interval_hours=1 and gate.min_rank_correlation=1)
  live [--scale N] [--duration S] [--give-up-after MIN]
                     normal traffic for both tenants at the history rate model (about 1-1.4/s by day),
                     one line per decision; runs until stopped unless --duration is given. Outages
                     (token refusals, service rebuilds) pause it and retry with backoff; it gives up
                     after MIN minutes (default 30) of continuous failure or on a non-healable error.
                     Background: nohup tools/local-demo/demo.sh live > .local/demo-open/live.log 2>&1 &
  live-status        is a generator running, its log, state (running/degraded), last decision, clock skew
  live-stop          stop the running generator (SIGTERM; it finishes in-flight requests)
  attack NAME|all    inject an attack: stolen-key, multi-key-source, probe-then-payout, dormant-merchant,
                     float-drain, oversized-batch (live traffic can run alongside in another terminal)
  status             counts of decisions by outcome, cases, monitor signals, model state
  outcomes [--max-cases N] [--scan-limit N] [--dry-run]
                     close a deterministic sample of open cases as the investigator: attack cases mostly
                     confirmed_risk (rest valuable_alert), 30% of normal-traffic cases false_positive;
                     at most N (default 60) per tenant; re-runs never reopen (README "Case outcomes")
  dashboard-check    read the live dashboard sections through the BFF as each tenant admin (read-only)
                     and report whether decision activity is live (README "Live dashboard")
  ai-assist SUB ...  AI Assist worker, reviews and tenant setup assistant (see README "AI Assist"):
                     up [--replay] | check | enable TENANT [--reason TEXT] | disable TENANT [--reason TEXT] |
                     review TENANT [--timeout N] |
                     suggest TENANT [--description TEXT] | show TENANT | accept-all TENANT | logs | down
                     (provider from .local/ai-assist.env; default replay; model calls are opt-in per tenant)
  starter-import PACK [--object-type T]
                     import one starter rule pack into the empty `starter` tenant (created by seed) with the
                     suggested field mapping and every available rule; review and apply it in the browser
                     (README "Tenant `starter`")
  ps | logs [svc]    compose status / logs of the demo project
  rebuild SVC...     rebuild and restart the named services after a code change
  down [--purge-config]
                     remove the demo containers, network and volume (project fraud-open-demo only);
                     --purge-config also deletes .local/demo-open (credentials, keys, state)
EOF
}

compose() { "${COMPOSE[@]}" "$@"; }
# No bytecode caches in the tracked tooling directory.
py() { PYTHONDONTWRITEBYTECODE=1 python3 "$TOOLS/demo.py" "$@"; }

up() {
  node "$TOOLS/bootstrap.mjs"
  compose config --quiet
  if [[ $monitored == 1 ]]; then scaling_check "$ROOT" "${COMPOSE[@]:2}"; fi
  compose up -d --wait postgres
  # Documented bootstrap (docs/statistical-intelligence-deployment.md 6.2 step 2): the trainer's read-only role.
  # shellcheck disable=SC1091
  local pw; pw="$(grep '^DEMO_TRAINER_DB_PASSWORD=' "$DEMO_DIR/demo.env" | cut -d= -f2-)"
  compose exec -T postgres psql -v ON_ERROR_STOP=1 -U fraud -d fraud -v pw="$pw" >/dev/null <<'SQL'
SELECT format('CREATE ROLE anomaly_trainer_ro LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE', :'pw')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anomaly_trainer_ro') \gexec
SELECT format('ALTER ROLE anomaly_trainer_ro PASSWORD %L', :'pw') \gexec
ALTER ROLE anomaly_trainer_ro SET default_transaction_read_only = on;
GRANT CONNECT ON DATABASE fraud TO anomaly_trainer_ro;
SQL
  if [[ $skip_build == 0 ]]; then COMPOSE_BAKE=false COMPOSE_PARALLEL_LIMIT=2 compose build; fi
  # The trainer's view grants need the decision-engine migrations, so start the rest first.
  compose up -d --wait --wait-timeout 600 --scale anomaly-trainer=0
  compose exec -T postgres psql -v ON_ERROR_STOP=1 -U fraud -d fraud >/dev/null <<'SQL'
GRANT USAGE ON SCHEMA core TO anomaly_trainer_ro;
GRANT SELECT ON core.anomaly_feature_log_v1, core.anomaly_feature_set_versions_v1, core.anomaly_training_queue_v1 TO anomaly_trainer_ro;
SQL
  compose up -d --wait --wait-timeout 300 anomaly-trainer
  local port; port="$(grep '^DEMO_PORT=' "$DEMO_DIR/demo.env" | cut -d= -f2-)"
  echo "Demo stack is up: http://localhost:$port  (next: tools/local-demo/demo.sh seed)"
}

down() {
  if [[ -f "$DEMO_DIR/compose.env" ]]; then
    compose --profile anomaly-trainer down -v --remove-orphans
  else
    echo "No demo configuration found; nothing to stop."
  fi
  if [[ "${1:-}" == "--purge-config" ]]; then rm -rf "$DEMO_DIR"; echo "Removed .local/demo-open"; fi
}

case "$cmd" in
  up|rebuild|down|stop)
    if [[ -f "$ROOT/.local/scaling/$PROJECT/controller.lock" ]]; then
      echo 'Stop the demo scaling controller first.' >&2; exit 1
    fi
    ;;
esac
case "$cmd" in
  up)
    up
    if [[ $monitored == 1 ]]; then scaling_start "$ROOT" "${COMPOSE[@]:2}"; fi
    ;;
  monitor) scaling_start "$ROOT" "${COMPOSE[@]:2}" ;;
  pause) exec node "$ROOT/deploy/scaling/run.mjs" --pause "$PROJECT" ;;
  stop)
    scaling_stop_monitor "$ROOT" "$PROJECT"
    compose stop ;;
  scaling)
    [[ ${FRAUD_SCALING:-0} == 1 ]] || { echo 'Set FRAUD_SCALING=1 for up and scaling.' >&2; exit 2; }
    exec node "$ROOT/deploy/scaling/run.mjs" "$@" -- "${COMPOSE[@]:2}" ;;
  down) scaling_stop_monitor "$ROOT" "$PROJECT"; down "$@" ;;
  ps) compose ps ;;
  rebuild)
    [[ $# -gt 0 ]] || { echo "Usage: demo.sh rebuild SERVICE..." >&2; exit 2; }
    compose build "$@" && compose up -d --wait --no-deps "$@" ;;
  logs) compose logs --tail 200 -f "$@" ;;
  # exec: the generator's pid is the one nohup/`&` reports, and signals reach Python directly.
  live) PYTHONDONTWRITEBYTECODE=1 exec python3 "$TOOLS/demo.py" live "$@" ;;
  seed|history|train|retrain|attack|status|outcomes|dashboard-check|live-status|live-stop) py "$cmd" "$@" ;;
  ai-assist) PYTHONDONTWRITEBYTECODE=1 python3 "$TOOLS/demo_ai_assist.py" "$@" ;;
  starter-import) PYTHONDONTWRITEBYTECODE=1 python3 "$TOOLS/demo_starter.py" "$@" ;;
  ""|-h|--help|help) usage ;;
  *) usage; exit 2 ;;
esac
