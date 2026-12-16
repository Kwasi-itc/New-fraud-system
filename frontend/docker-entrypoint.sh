#!/bin/sh
set -eu
exec su-exec node:node "$@"
