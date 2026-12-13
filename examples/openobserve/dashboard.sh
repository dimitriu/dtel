#!/usr/bin/env bash
set -euo pipefail

if (($# != 1)); then
  printf 'usage: %s RUN\n' "$0" >&2
  exit 2
fi

example=$(cd -- "$(dirname -- "$0")" && pwd)
dtel slice "$1" |
  jq -s --slurpfile requests "$1/requests.ndjson" -f "$example/dashboard.jq"
