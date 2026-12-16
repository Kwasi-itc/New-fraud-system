#!/usr/bin/env bash
# Run from the EC2 checkout, on the seeded synthetic Wallet demo only.
set -euo pipefail
umask 077

usage() {
  printf 'Usage: bash %s http://PUBLIC_IP:PORT PRIVATE_IP --confirm-demo [--phase1 | --merchant-payouts raw|rollup]\n' "$0" >&2
  exit 2
}
if [[ $# -lt 3 || $3 != --confirm-demo || ! $1 =~ ^http://[0-9.]+:[0-9]+$ || ! $2 =~ ^[0-9.]+$ ]]; then
  usage
fi
origin=$1
connect_host=$2
phase=${4:-}
arm=''
case "$phase:$#" in
  :3|--phase1:4) ;;
  --merchant-payouts:5)
    arm=$5
    [[ $arm == raw || $arm == rollup ]] || usage
    ;;
  *) usage ;;
esac
collector=tools/stress-test/collect-ec2-evidence.py
summary="$(dirname -- "$0")/db_campaign.py"
for cmd in node python3 psql docker; do command -v "$cmd" >/dev/null; done
python3 - "$origin" <<'PY'
import json
from pathlib import Path
import sys

state = json.loads(Path('.local/demo-seed-fraud-ec2/state.json').read_text())
if state.get('target', {}).get('origin', '').rstrip('/') != sys.argv[1] or not state.get('tenants', {}).get('wallet-api'):
    raise SystemExit('Target must match the saved EC2 demo origin with a seeded Wallet tenant.')
PY
workers=${DB_CAMPAIGN_CLIENTS:-8}
seconds=${DB_CAMPAIGN_SECONDS:-120}
runs=${DB_CAMPAIGN_RUNS:-4}
for value in "$workers" "$seconds" "$runs"; do
  [[ $value =~ ^[1-9][0-9]{0,3}$ ]] || { echo 'Expected positive integer campaign settings.' >&2; exit 2; }
done
if (( seconds < 30 || seconds > 840 || runs > 20 || workers > 128 )); then
  echo 'Use 30-840 seconds, 1-20 runs and 1-128 clients.' >&2
  exit 2
fi
load_args=()
if [[ -n $arm ]]; then
  [[ -z ${DB_LARGE_PAYOUT_EVERY:-} ]] || usage
  runs=1
  load_args+=(--merchant-payouts)
elif [[ $phase == --phase1 || -n ${DB_LARGE_PAYOUT_EVERY:-} ]]; then
  load_args+=(--large-payout-every "${DB_LARGE_PAYOUT_EVERY:-5}")
fi

apis() {
  docker ps -q --filter label=com.docker.compose.project=fraud-ec2 \
    --filter label=com.docker.compose.service=decision-engine-service \
    --filter label=com.docker.compose.oneoff=False | sort
}
initial=$(apis)
[[ -n $initial ]] || { echo 'No running Decision Engine APIs.' >&2; exit 1; }
mapfile -t ids <<< "$initial"
for cid in "${ids[@]}"; do
  flags=$(docker inspect -f '{{range .Config.Env}}{{if or (eq . "DECISION_DB_TIMING=true") (eq . "TENANT_DATA_READ_MODE=direct_db") (eq (index (split . "=") 0) "DATABASE_MAX_CONNS") (eq (index (split . "=") 0) "ENABLE_ROLLUP_AGGREGATES") (eq (index (split . "=") 0) "ROLLUP_SHADOW_MODE")}}{{println .}}{{end}}{{end}}' "$cid")
  if ! grep -Fxq DECISION_DB_TIMING=true <<< "$flags" ||
     ! grep -Fxq TENANT_DATA_READ_MODE=direct_db <<< "$flags" ||
     ! grep -Eq '^DATABASE_MAX_CONNS=[1-9][0-9]*$' <<< "$flags"; then
    echo "Expected timing, direct_db and a bounded API pool on $cid." >&2
    exit 1
  fi
  if [[ -n $phase ]]; then
    expected=true
    if [[ $arm == raw ]]; then expected=false; fi
    if ! grep -Fxq "ENABLE_ROLLUP_AGGREGATES=$expected" <<< "$flags" ||
       grep -Eiq '^ROLLUP_SHADOW_MODE=[[:space:]]*(1|true|yes|on)[[:space:]]*$' <<< "$flags"; then
      echo "This comparison requires DECISION_ENABLE_ROLLUP_AGGREGATES=$expected and shadow mode off on $cid." >&2
      exit 1
    fi
  fi
done

out=$(mktemp -d "$HOME/fraud-db-campaign.XXXXXX")
printf 'Evidence directory: %s\n' "$out"

if [[ -n $phase ]]; then
  python3 tools/local-demo/wallet_rollup.py --origin "$origin" --connect-host "$connect_host" \
    --compose-project fraud-ec2 --confirm-demo | tee "$out/rollup-provisioning.txt"
  parity_rc=0
  python3 tools/stress-test/collect-wallet-query-plans.py --measure --merchant-parity-only --repeats 1 \
    > "$out/parity-probe.txt" || parity_rc=$?
  parity_report=$(awk '/^Report: / {sub(/^Report: /, ""); print}' "$out/parity-probe.txt")
  if [[ -n $parity_report && -f $parity_report ]]; then
    cp -- "$parity_report" "$out/merchant-parity.json"
  fi
  if (( parity_rc != 0 )); then
    printf 'No populated merchant bucket parity proof; see %s\n' "$out" >&2
    exit "$parity_rc"
  fi
fi

if [[ -n $arm ]]; then
  printf 'Merchant payout comparison: %s (decision rollup reads %s)\n' "$arm" "$expected" | tee "$out/benchmark-arm.txt"
fi

sampler=''
trap 'if [[ -n $sampler ]]; then kill "$sampler" 2>/dev/null || true; fi' EXIT
status=continue
for ((run=1; run<=runs; run++)); do
  dir="$out/run-$run"
  mkdir "$dir"
  python3 "$collector" --snapshot-only --statements "$dir/before.json" > "$dir/before.txt"
  python3 "$collector" --sample-seconds "$((seconds + 25))" > "$dir/pg-waits.txt" &
  sampler=$!
  for (( i=0; i<60; i++ )); do
    if grep -q '"sample_at"' "$dir/pg-waits.txt"; then break; fi
    if ! kill -0 "$sampler" 2>/dev/null; then break; fi
    sleep 1
  done
  if ! grep -q '"sample_at"' "$dir/pg-waits.txt"; then
    printf 'No PostgreSQL wait samples; refusing to start load. See %s\n' "$dir/pg-waits.txt" >&2
    exit 1
  fi
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  printf '\nRun %s: %s clients, %s seconds\n' "$run" "$workers" "$seconds"
  load_rc=0
  node tools/stress-test/find-breaking-point.mjs --prod --target "$origin" --connect-host "$connect_host" \
    --steps "$workers" --step-seconds "$seconds" "${load_args[@]}" --out "$dir" 2>&1 | tee "$dir/load.log" || load_rc=$?
  wait "$sampler" || { printf 'PostgreSQL sampler failed: %s\n' "$dir/pg-waits.txt" >&2; exit 1; }
  sampler=''
  if (( $(grep -c '"sample_at"' "$dir/pg-waits.txt") < seconds / 3 )); then
    printf 'Insufficient PostgreSQL samples for run %s. See %s\n' "$run" "$dir/pg-waits.txt" >&2
    exit 1
  fi
  [[ $(apis) == "$initial" ]] || { echo 'Decision API replicas changed during the test.' >&2; exit 1; }
  for cid in "${ids[@]}"; do
    docker logs --since "$since" "$cid" 2>&1 | awk '/"msg":"decision_db_timing"/ { print }' > "$dir/decision-db-$cid.jsonl"
  done
  python3 "$collector" --snapshot-only --statements "$dir/after.json" > "$dir/after.txt"
  if (( load_rc != 0 )); then exit "$load_rc"; fi
  status=$(python3 "$summary" "$out" "$run" "$phase" "$arm")
  if [[ $status != continue ]]; then
    printf 'Stopping after run %s: %s (drop means at least 15%% below run 1).\n' "$run" "$status"
    break
  fi
done
archive="$out.tar.gz"
tar -C "$(dirname "$out")" -czf "$archive" "$(basename "$out")"
tar -tzf "$archive" >/dev/null
printf '\nEvidence archive: %s\n' "$archive"
[[ $status == continue ]] || exit 1
