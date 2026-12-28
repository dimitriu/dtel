#!/usr/bin/env bash
# augment.sh — present a finished dtel run as a CI-log-friendly report.
#
# Usage: augment.sh RUN_DIRECTORY [TRACE_ID]
#
# Prints, in order:
#   1. the job report line (exit code, capture state, counts)
#   2. the trace waterfall for TRACE_ID (auto-picked when omitted:
#      the trace with the most error spans)
#   3. the error logs linked to that trace
#   4. the metrics, rendered as ASCII charts
#   5. gate results; the exit status fails the step when a gate fails
#
# Environment:
#   AUGMENT_GATE     strict | warn | none   (default: warn)
#                    strict fails on any error span, warn only reports them
#   AUGMENT_METRICS  regexp to filter metric names (default: all)
#   AUGMENT_WIDTH    bar width for the renderers (default: 24)
set -euo pipefail

demo=$(cd -- "$(dirname -- "$0")" && pwd)
run=${1:?usage: augment.sh RUN_DIRECTORY [TRACE_ID]}
trace=${2:-}
gate=${AUGMENT_GATE:-warn}
width=${AUGMENT_WIDTH:-24}

echo "── report ──────────────────────────────────────────────"
dtel report "$run" | jq -c '{exit_code,capture,logs,spans,metrics,rejected_requests}'
dtel stats "$run" | jq -c '{state,logs,spans,span_errors,metrics}'

if [[ -z $trace ]]; then
  trace=$(dtel slice --signal span "$run" |
    jq -r 'select(.status == "ERROR") | .trace_id' |
    sort | uniq -c | sort -rn | head -1 | awk '{print $2}')
fi

if [[ -n $trace ]]; then
  echo "── trace $trace ──────────────────────────────────────────"
  dtel slice --signal span --trace "$trace" "$run" |
    jq -sr -L "$demo" "include \"waterfall\"; render($width; 40)"
  echo "── error logs in this trace ──────────────────────────────"
  logs=$(dtel slice --signal log --trace "$trace" "$run" |
    jq -r 'select(.sev_num >= 17) | "  " + .body')
  if [[ -n $logs ]]; then printf '%s\n' "$logs"; else echo "  (none)"; fi
else
  echo "(no error trace found)"
fi

echo "── metrics ──────────────────────────────────────────────"
if [[ -n ${AUGMENT_METRICS:-} ]]; then
  dtel slice --signal metric --regexp "$AUGMENT_METRICS" "$run" |
    jq -sr -L "$demo" "include \"metrics\"; render($width)"
else
  dtel slice --signal metric "$run" |
    jq -sr -L "$demo" "include \"metrics\"; render($width)"
fi

echo "── gates ────────────────────────────────────────────────"
status=0
if dtel report "$run" | jq -e '.capture == "complete" and .rejected_requests == 0' >/dev/null; then
  echo "GATE PASS: capture complete, nothing rejected"
else
  echo "GATE FAIL: capture incomplete or requests rejected"
  status=1
fi
errors=$(dtel stats "$run" | jq -r '.span_errors')
if (( errors > 0 )); then
  if [[ $gate == strict ]]; then
    echo "GATE FAIL: $errors error spans (strict gate)"
    status=1
  elif [[ $gate == warn ]]; then
    echo "GATE NOTE: $errors error spans under this run (see waterfall above)"
  fi
else
  echo "GATE PASS: no error spans"
fi
exit "$status"
