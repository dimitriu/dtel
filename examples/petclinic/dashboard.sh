#!/usr/bin/env bash
set -euo pipefail

if (( $# != 1 )); then
  echo "usage: $0 RUN_DIRECTORY" >&2
  exit 2
fi
example=$(cd -- "$(dirname -- "$0")" && pwd)
dtel slice --service petclinic "$1" | jq -n -f "$example/dashboard.jq"
