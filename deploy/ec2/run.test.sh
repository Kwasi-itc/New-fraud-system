#!/usr/bin/env bash
set -euo pipefail
# Exercise the real runner without credentials, a database or a Docker socket.
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
mkdir -p "$fixture/deploy/ec2" "$fixture/.local/ec2-open" "$fixture/bin"
cp "$(dirname -- "${BASH_SOURCE[0]}")/run.sh" "$fixture/deploy/ec2/"
mkdir -p "$fixture/deploy/scaling"
cp "$(dirname -- "${BASH_SOURCE[0]}")/../scaling/launch.sh" "$fixture/deploy/scaling/"
touch "$fixture/.local/ec2-open/compose.env"
export PATH="$fixture/bin:$PATH" FIXTURE_EVENTS="$fixture/events"
cat >"$fixture/bin/docker" <<'EOF'
#!/usr/bin/env bash
set -eu
case " $* " in
  *' config --quiet '*) echo "$*" >>"$FIXTURE_EVENTS" ;;
  *' data-model-migrate connection-limits '*) echo '100 3' ;;
  *' config --format json '*) echo '{}' ;;
  *' deploy/ec2/replicas.mjs '*) cat >/dev/null; echo budget >>"$FIXTURE_EVENTS"; exit "${BUDGET_EXIT:-0}" ;;
  *' up -d --wait --wait-timeout 300 '*) echo stack >>"$FIXTURE_EVENTS" ;;
  *' -p fraud-open-ec2-monitor '*' stop ') echo "stop-monitor $SCALING_PROJECT" >>"$FIXTURE_EVENTS" ;;
esac
EOF
cat >"$fixture/bin/node" <<'EOF'
#!/usr/bin/env bash
echo "node $* profiles=$COMPOSE_PROFILES" >>"$FIXTURE_EVENTS"
EOF
chmod +x "$fixture/bin/"{node,docker}
run() {
  : >"$FIXTURE_EVENTS"
  bash "$fixture/deploy/ec2/run.sh" "$@" >"$fixture/output" 2>&1
}

run up --skip-build
if grep -q 'scaling/services.yml' "$FIXTURE_EVENTS"; then exit 1; fi
diff -u <(printf 'budget\nstack\n') <(tail -n 2 "$FIXTURE_EVENTS")
if run scaling --once; then exit 1; fi
grep -q FRAUD_SCALING "$fixture/output"
run up --monitor --skip-build
grep -q 'services.yml config --quiet' "$FIXTURE_EVENTS"
grep -q 'scaling/run.mjs --monitor --preflight -- ' "$FIXTURE_EVENTS"
grep -q 'scaling/run.mjs --monitor -- .* -p fraud-open-ec2 ' "$FIXTURE_EVENTS"
if grep -q -- '--apply' "$FIXTURE_EVENTS"; then exit 1; fi
if run up --apply; then exit 1; fi
if run up --monitor --apply; then exit 1; fi
if run up --monitor --policy; then exit 1; fi
if FRAUD_RDS_MODE=1 run up --monitor --skip-build; then exit 1; fi
grep -q 'RDS is unsupported' "$fixture/output"
if BUDGET_EXIT=1 run up --monitor --skip-build; then exit 1; fi
[[ $(tail -n 1 "$FIXTURE_EVENTS") == budget ]]
run monitor --policy custom.json --apply
grep -q 'scaling/run.mjs --monitor --policy custom.json --apply -- ' "$FIXTURE_EVENTS"
if grep -q '^stack$' "$FIXTURE_EVENTS"; then exit 1; fi
run stop
grep -q '^stop-monitor fraud-open-ec2$' "$FIXTURE_EVENTS"
export FRAUD_SCALING=1
if BUDGET_EXIT=1 run up --skip-build; then exit 1; fi
[[ $(tail -n 1 "$FIXTURE_EVENTS") == budget ]]
run up --skip-build
grep -q 'scaling/services.yml config --quiet' "$FIXTURE_EVENTS"
run scaling --policy test.json --apply
grep -q 'node .*scaling/run.mjs --policy test.json --apply -- .* -p fraud-open-ec2 .*scaling/services.yml profiles=screening-worker' "$FIXTURE_EVENTS"
if FRAUD_RDS_MODE=1 run scaling --once; then exit 1; fi
grep -q 'RDS is unsupported' "$fixture/output"
if flock "$fixture/.local/ec2-open/deploy.lock" bash "$fixture/deploy/ec2/run.sh" scaling --once >"$fixture/output" 2>&1; then exit 1; fi
grep -q 'Another deployment' "$fixture/output"
echo 'Verified open workspace deployment, pool gate, scaling, lock and RDS exclusion.'
