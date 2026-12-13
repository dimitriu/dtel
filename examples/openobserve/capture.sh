#!/usr/bin/env bash
set -euo pipefail

if (($# < 2 || $# > 3)); then
  printf 'usage: %s PLATFORM_DLL NEW_OUTPUT_DIR [incident|baseline|unsampled]\n' "$0" >&2
  exit 2
fi

example=$(cd -- "$(dirname -- "$0")" && pwd)
platform=$(cd -- "$(dirname -- "$1")" && pwd)/$(basename -- "$1")
mode=${3:-incident}
case $mode in
incident | baseline | unsampled) ;;
*)
  printf 'unknown workload: %s\n' "$mode" >&2
  exit 2
  ;;
esac
if [[ ! -f $platform ]]; then
  printf 'platform build missing: %s\n' "$platform" >&2
  exit 2
fi
for command in dtel dotnet curl jq; do
  if ! command -v "$command" >/dev/null; then
    printf 'required command missing: %s\n' "$command" >&2
    exit 2
  fi
done

mkdir -- "$2"
output=$(cd -- "$2" && pwd)
exec dtel --store "$output/runs" --report-file "$output/job.json" \
  --preserve-otlp --hooks "$example/hooks" --hook-timeout 10s -- \
  "$example/integration.sh" "$platform" "$mode"
