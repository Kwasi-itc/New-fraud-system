#!/usr/bin/env bash
# Run from the EC2 checkout, on the seeded synthetic Wallet demo only.
set -euo pipefail
umask 077

if [[ $# -lt 3 || $# -gt 4 || $3 != --confirm-demo || ( $# == 4 && ${4:-} != --phase1 ) || ! $1 =~ ^http://[0-9.]+:[0-9]+$ || ! $2 =~ ^[0-9.]+$ ]]; then
  printf 'Usage: bash %s http://PUBLIC_IP:PORT PRIVATE_IP --confirm-demo [--phase1]\n' "$0" >&2
  exit 2
fi
origin=$1
connect_host=$2
phase=${4:-}
collector=tools/stress-test/collect-ec2-evidence.py
for cmd in node python3 psql docker; do command -v "$cmd" >/dev/null; done
python3 - "$origin" <<'PY'
import json
from pathlib import Path
import sys

state = json.loads(Path('.local/demo-seed-fraud-ec2/state.json').read_text())
if state.get('target', {}).get('origin', '').rstrip('/') != sys.argv[1] or not state.get('tenants', {}).get('wallet-api'):
    raise SystemExit('Target must match the saved EC2 demo origin with a seeded Wallet tenant.')
PY
mapfile -t ids < <(docker compose -p fraud-ec2 ps -q decision-engine-service 2>/dev/null || true)
if (( ${#ids[@]} != 1 )); then
  mapfile -t ids < <(docker ps -q --filter label=com.docker.compose.project=fraud-ec2 \
    --filter label=com.docker.compose.service=decision-engine-service \
    --filter label=com.docker.compose.oneoff=False)
fi
if (( ${#ids[@]} != 1 )); then
  printf 'Expected exactly one running fraud-ec2 decision API.\n' >&2
  exit 1
fi
cid=${ids[0]}
flags=$(docker inspect -f '{{range .Config.Env}}{{if or (eq . "DECISION_DB_TIMING=true") (eq . "TENANT_DATA_READ_MODE=direct_db") (eq . "DATABASE_MAX_CONNS=4")}}{{println .}}{{end}}{{end}}' "$cid")
for setting in DECISION_DB_TIMING=true TENANT_DATA_READ_MODE=direct_db DATABASE_MAX_CONNS=4; do
  if ! grep -Fxq "$setting" <<< "$flags"; then
    printf 'Expected live setting %s; refusing to benchmark.\n' "$setting" >&2
    exit 1
  fi
done

out=$(mktemp -d "$HOME/fraud-db-campaign.XXXXXX")
printf 'Evidence directory: %s\n' "$out"

if [[ $phase == --phase1 ]]; then
  if [[ $(docker inspect -f '{{range .Config.Env}}{{if eq . "ENABLE_ROLLUP_AGGREGATES=true"}}yes{{end}}{{end}}' "$cid") != yes ]]; then
    printf 'Set DECISION_ENABLE_ROLLUP_AGGREGATES=true and redeploy before Phase 1.\n' >&2
    exit 1
  fi
  shadow=$(docker inspect -f '{{range .Config.Env}}{{if eq (index (split . "=") 0) "ROLLUP_SHADOW_MODE"}}{{println .}}{{end}}{{end}}' "$cid")
  if grep -Eiq '^ROLLUP_SHADOW_MODE=[[:space:]]*(1|true|yes|on)[[:space:]]*$' <<< "$shadow"; then
    printf 'Disable decision rollup shadow mode before the Phase 1 serving comparison.\n' >&2
    exit 1
  fi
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

sampler=''
trap 'if [[ -n $sampler ]]; then kill "$sampler" 2>/dev/null || true; fi' EXIT
for run in 1 2 3 4; do
  dir="$out/run-$run"
  mkdir "$dir"
  python3 "$collector" --snapshot-only > "$dir/before.txt"
  python3 "$collector" --sample-seconds 145 > "$dir/pg-waits.txt" &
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
  printf '\nRun %s: 8 workers, 120 seconds\n' "$run"
  load_rc=0
  node tools/stress-test/find-breaking-point.mjs --prod --target "$origin" --connect-host "$connect_host" \
    --steps 8 --step-seconds 120 --out "$dir" 2>&1 | tee "$dir/load.log" || load_rc=$?
  wait "$sampler" || { printf 'PostgreSQL sampler failed: %s\n' "$dir/pg-waits.txt" >&2; exit 1; }
  sampler=''
  if (( $(grep -c '"sample_at"' "$dir/pg-waits.txt") < 45 )); then
    printf 'Insufficient PostgreSQL samples for run %s. See %s\n' "$run" "$dir/pg-waits.txt" >&2
    exit 1
  fi
  docker logs --since "$since" "$cid" 2>&1 | awk '/"msg":"decision_db_timing"/ { print }' > "$dir/decision-db.jsonl"
  if [[ ! -s "$dir/decision-db.jsonl" ]]; then
    printf 'No decision DB timing intervals captured; stopping.\n' >&2
    exit 1
  fi
  python3 "$collector" --snapshot-only > "$dir/after.txt"
  if (( load_rc != 0 )); then exit "$load_rc"; fi
  status=$(python3 - "$out" "$run" "$phase" <<'PY'
from datetime import datetime
from pathlib import Path
import json
import re
import sys
root, run = Path(sys.argv[1]), int(sys.argv[2])
def step(n):
    path, = (root / f'run-{n}').glob('*/step-8w.json')
    return json.loads(path.read_text())
current = step(run)
first = step(1)
if not current['error_requests']:
    def utc(value):
        # Node emits milliseconds, and Go emits up to nine fractional digits.
        # Older Python versions reject some fractional widths; newer ones can
        # truncate nanoseconds. Compare the UTC whole second and fraction separately.
        stamp = re.fullmatch(r'(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(?:Z|\+00:00)', value)
        if stamp is None:
            raise ValueError(f'Expected a UTC timestamp: {value!r}')
        second, fraction = stamp.groups()
        return datetime.fromisoformat(second), int((fraction or '').ljust(9, '0'))
    start, end = utc(current['started_at']), utc(current['ended_at'])
    paths = set()
    operations = {k: {'count': 0, 'errors': 0, 'total_us': 0} for k in
                  ('risk_signal_exists', 'risk_signal_read', 'rollup_aggregate', 'wallet_count_merchant')}
    for line in (root / f'run-{run}' / 'decision-db.jsonl').read_text().splitlines():
        row = json.loads(line)
        if start <= utc(row['window_start']) and utc(row['window_end']) <= end:
            paths.update(row.get('connection_paths') or {})
            for label, totals in operations.items():
                for field in totals:
                    totals[field] += row.get('operations', {}).get(label, {}).get(field, 0)
    if sys.argv[3] == '--phase1':
        (root / f'run-{run}' / 'phase1-operation-evidence.json').write_text(json.dumps(operations, indent=2) + '\n')
        for label in ('risk_signal_exists', 'rollup_aggregate'):
            data = operations[label]
            if data['count'] <= data['errors']:
                print(f'Phase 1 coverage gap: no successful {label} SQL calls in the measured window.', file=sys.stderr)
    missing = {'raw_aggregate', 'decision_persistence'} - paths
    if missing:
        raise SystemExit(f"Missing in-window connection timing for {', '.join(sorted(missing))}; check the deployed image.")
if current['error_requests'] or current['latencies_ms']['e2e']['p95'] >= 5000:
    print('unsafe')
elif run >= 2 and current['achieved_rps'] <= first['achieved_rps'] * 0.85:
    print('drop')
else:
    print('continue')
PY
  )
  if [[ $status != continue ]]; then
    printf 'Stopping after run %s: %s (drop means at least 15%% below run 1).\n' "$run" "$status"
    break
  fi
done
archive="$out.tar.gz"
tar -C "$(dirname "$out")" -czf "$archive" "$(basename "$out")"
tar -tzf "$archive" >/dev/null
printf '\nEvidence archive: %s\n' "$archive"
