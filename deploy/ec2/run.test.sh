#!/usr/bin/env bash
set -euo pipefail

# Exercise the real runner with a fake Docker CLI and no database or network.
fixture=$(mktemp -d)
cleanup() {
  local code=$?
  if [[ $code != 0 && -f "$fixture/output" ]]; then cat "$fixture/output" >&2; fi
  rm -rf -- "$fixture"
}
trap cleanup EXIT
mkdir -p "$fixture/deploy/ec2" "$fixture/.local/ec2" "$fixture/bin"
cp "$(dirname -- "${BASH_SOURCE[0]}")/run.sh" "$fixture/deploy/ec2/"
touch "$fixture/.local/ec2/compose.env" "$fixture/deploy/ec2/keycloak.sh"
printf '#!/usr/bin/env bash\nexit 0\n' >"$fixture/deploy/ec2/runtime-key-permissions.sh"
cat >"$fixture/bin/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case " $* " in
  *' image inspect '*) echo "$FIXTURE_IMAGE_LABEL" ;;
  *' inspect '*) echo "$FIXTURE_CONTAINER_LABEL" ;;
  *' auth-migrate -action deployment-info '*) echo "$FIXTURE_SCHEMA 100 3" ;;
  *' ps --all --quiet auth-service '*) echo "$FIXTURE_AUTH_CONTAINER" ;;
  *' config --format json '*) echo '{}' ;;
  *' replicas.mjs '*) cat >/dev/null ;;
  *' stop --timeout 35 auth-service '*) echo stop >>"$FIXTURE_EVENTS" ;;
  *' up -d --wait --wait-timeout 300 keycloak '*) echo identity >>"$FIXTURE_EVENTS" ;;
  *' up -d --wait --wait-timeout 300 '*) echo stack >>"$FIXTURE_EVENTS" ;;
esac
EOF
cat >"$fixture/bin/sleep" <<'EOF'
#!/usr/bin/env bash
printf 'wait %s\n' "$1" >>"$FIXTURE_EVENTS"
EOF
chmod +x "$fixture/bin/"{docker,sleep}
export PATH="$fixture/bin:$PATH"
export FRAUD_RDS_MODE=1 FRAUD_RDS_HOST=fixture FRAUD_RDS_PORT=5432 FRAUD_RDS_DATABASE=fraud
export FIXTURE_EVENTS="$fixture/events" FIXTURE_IMAGE_LABEL=postgres-v1 FIXTURE_SCHEMA=8
export FIXTURE_AUTH_CONTAINER=old-container FIXTURE_CONTAINER_LABEL='<no value>'

up() {
  : >"$FIXTURE_EVENTS"
  bash "$fixture/deploy/ec2/run.sh" up --skip-build "$@" >"$fixture/output" 2>&1
}

if up; then exit 1; fi
grep -q 'Re-run up with --auth-v9-cutover' "$fixture/output"
[[ ! -s $FIXTURE_EVENTS ]]

up --auth-v9-cutover
diff -u <(printf 'stop\nwait 75\nidentity\nstack\n') "$FIXTURE_EVENTS"

FIXTURE_AUTH_CONTAINER='' up --auth-v9-cutover
diff -u <(printf 'wait 75\nidentity\nstack\n') "$FIXTURE_EVENTS"

FIXTURE_SCHEMA=9 FIXTURE_CONTAINER_LABEL=postgres-v1 up
diff -u <(printf 'identity\nstack\n') "$FIXTURE_EVENTS"

if FIXTURE_SCHEMA=9 up; then exit 1; fi
[[ ! -s $FIXTURE_EVENTS ]]

if FIXTURE_IMAGE_LABEL='<no value>' up --auth-v9-cutover; then exit 1; fi
grep -q 'Build the current Auth' "$fixture/output"
[[ ! -s $FIXTURE_EVENTS ]]

echo 'Verified legacy cutover and v9 restart ordering.'
