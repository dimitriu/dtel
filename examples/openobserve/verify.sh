#!/usr/bin/env bash
set -euo pipefail

if (($# != 1)); then
  printf 'usage: %s RUN\n' "$0" >&2
  exit 2
fi

example=$(cd -- "$(dirname -- "$0")" && pwd)
run=$1
mode=$(<"$run/workload")
report=$(dtel report "$run")
jq -e '.exit_code == 0 and .capture == "complete" and .rejected_requests == 0
       and (.hook_failed | not) and (.supervision_failed | not)' <<<"$report" >/dev/null
[[ $(<"$run/test-exit-code") == 0 ]]
jq -e '.state == "running" and .logs == 0 and .spans == 0 and .metrics == 0' \
  "$run/before.ndjson" >/dev/null
jq -e '.state == "running"' "$run/after-command.ndjson" >/dev/null
jq -es --argjson report "$report" '
  first.state == "running" and last.state == "complete" and
  (last | {logs, spans, metrics}) == ($report | {logs, spans, metrics})
' "$run/live.ndjson" >/dev/null

markers=$(jq -sc 'sort_by(.name)' "$run"/markers/*.json)
"$example/dashboard.sh" "$run" |
  jq -e --arg mode "$mode" --argjson report "$report" --argjson markers "$markers" \
    -f "$example/verify.jq"
