#!/usr/bin/env bash
# Token and tenant-identity fixture for run_bench.py on a disposable stack.
#
#   fixture.sh token KIND TENANT   print an access token (KIND: admin|human|client; TENANT may be "-")
#   fixture.sh setup TENANT        provision a tenant_admin user and a session for TENANT
#
# Required environment:
#   SI_BENCH_AUTH_DIR          directory created by `benchauth keys`
#   SI_BENCH_DATABASE_URL      disposable database URL (name must carry a disposable marker)
#   SI_BENCH_BENCHAUTH_BIN     path to the built benchauth binary
#   SI_BENCH_AUTH_ADMIN_BIN    path to the auth-service admin binary (cmd/admin), for `setup`
set -euo pipefail

: "${SI_BENCH_AUTH_DIR:?}" "${SI_BENCH_BENCHAUTH_BIN:?}"
command="${1:-}"
case "$command" in
  token)
    exec "$SI_BENCH_BENCHAUTH_BIN" token -dir "$SI_BENCH_AUTH_DIR" -kind "$2" -tenant "${3:--}"
    ;;
  setup)
    : "${SI_BENCH_DATABASE_URL:?}" "${SI_BENCH_AUTH_ADMIN_BIN:?}"
    tenant="$2"
    output="$(DATABASE_URL="$SI_BENCH_DATABASE_URL" "$SI_BENCH_AUTH_ADMIN_BIN" -action provision -tenant "$tenant" \
      -issuer "urn:si-bench:fixture" -subject "si-bench-$tenant" -name "SI benchmark operator" -roles tenant_admin)"
    user="$(printf '%s\n' "$output" | sed -n 's/^Platform user: //p')"
    [ -n "$user" ] || { echo "provision did not return a user: $output" >&2; exit 1; }
    exec "$SI_BENCH_BENCHAUTH_BIN" session -dir "$SI_BENCH_AUTH_DIR" -database-url "$SI_BENCH_DATABASE_URL" -tenant "$tenant" -user "$user"
    ;;
  *)
    echo "usage: fixture.sh token KIND TENANT | setup TENANT" >&2
    exit 2
    ;;
esac
