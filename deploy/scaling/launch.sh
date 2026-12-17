# Shared by the local demo and EC2 deployers. Keep their existing Compose
# arguments, deployment gates and locks when starting the host controller.
scaling_options() {
  local action=$1
  shift
  monitored=0
  scaling_flags=()
  skip_build=0
  case "$action" in
    monitor) monitored=1 ;;
    up) ;;
    *) return 0 ;;
  esac
  local policy='' apply=0
  while (($#)); do
    case "$1" in
      --monitor) monitored=1 ;;
      --skip-build)
        [[ $action == up ]] || { echo '--skip-build requires up.' >&2; return 2; }
        skip_build=1 ;;
      --policy)
        [[ $# -ge 2 && -n $2 && $2 != --* && -z $policy ]] || { echo 'Supply one --policy FILE.' >&2; return 2; }
        policy=$2
        shift ;;
      --apply) apply=1 ;;
      *) echo "Unknown $action option $1" >&2; return 2 ;;
    esac
    shift
  done
  if [[ $monitored == 0 && ( -n $policy || $apply == 1 ) ]]; then
    echo 'Use up --monitor or monitor with --policy or --apply.' >&2
    return 2
  fi
  if [[ $monitored == 1 ]]; then
    export FRAUD_SCALING=1
    command -v node >/dev/null || { echo 'Install Node.js 22+ on the Docker host.' >&2; return 1; }
    if [[ -n $policy ]]; then scaling_flags+=(--policy "$policy"); fi
    if [[ $apply == 1 ]]; then
      [[ -n $policy ]] || { echo '--apply requires an explicit --policy FILE in auto mode.' >&2; return 2; }
      scaling_flags+=(--apply)
    fi
  fi
}

# Validate the policy against the resolved application before a build or redeploy.
scaling_check() {
  local base=$1
  shift
  node "$base/deploy/scaling/run.mjs" --monitor --preflight "${scaling_flags[@]}" -- "$@"
}

scaling_start() {
  local base=$1
  shift
  exec node "$base/deploy/scaling/run.mjs" --monitor "${scaling_flags[@]}" -- "$@"
}

scaling_stop_monitor() {
  local base=$1 project=$2
  SCALING_PROJECT="$project" docker compose -p "$project-monitor" -f "$base/deploy/scaling/monitoring.yml" stop
}
