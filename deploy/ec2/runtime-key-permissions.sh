#!/usr/bin/env bash
# Distroless Go services and the optional Python workers run with primary GID 65532.
# Bind mounts preserve host modes on Linux. Give the runtime group read access
# only to mounted keys; leave identity env files and the directory private.
set -euo pipefail
identity_dir=$1
trainer=${2:-0}
reviewer=${3:-0}
files=(public-keys.json platform-private.pem
  data-model-service-private.pem data-model-worker-private.pem
  ingestion-service-private.pem ingestion-worker-private.pem
  decision-engine-service-private.pem decision-engine-worker-private.pem
  screening-service-private.pem screening-worker-private.pem screening-case-delivery-worker-private.pem
  case-manager-service-private.pem case-manager-worker-private.pem)
if [[ $trainer == 1 ]]; then files+=(anomaly-trainer-private.pem); fi
if [[ $reviewer == 1 ]]; then files+=(adaptation-review-private.pem); fi
paths=()
for file in "${files[@]}"; do
  target="$identity_dir/$file"
  [[ -f $target && ! -L $target ]] || { printf 'Missing or invalid runtime key file: %s\n' "$file" >&2; exit 1; }
  paths+=("$target")
done
chgrp 65532 "${paths[@]}"
chmod 0640 "${paths[@]}"
