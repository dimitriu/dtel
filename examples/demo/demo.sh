#!/usr/bin/env bash
# dtel demo — see CI-augmented test results in one command.
#
# Usage: ./demo.sh [openobserve|petclinic|all]     (default: all)
#
# Each scenario simulates a CI job in five narrated steps:
#   1. capture   - run tests under dtel (simulated from the bundled samples)
#   2. report    - test exit code + capture state
#   3. traces    - the interesting trace as an ASCII waterfall
#   4. metrics   - counters, gauges and histograms as ASCII charts
#   5. gate      - a CI check that uses the telemetry
#
# Requires: dtel on PATH (or built at the repo root), bash, jq.
# No JDK, .NET SDK, Docker or network access needed.
#
# The trace and log rows are real excerpts bundled in examples/.
# The metric series are SIMULATED (gen-metrics.jq) because the bundled
# excerpts contain almost no metric points. Full captures with real
# metrics need the external projects; see examples/*/guide.md.
set -euo pipefail

demo=$(cd -- "$(dirname -- "$0")" && pwd)
examples=$(dirname -- "$demo")
root=$(dirname -- "$examples")

# Find dtel: PATH first, then the repo-root build.
if ! command -v dtel >/dev/null 2>&1; then
  if [[ -x "$root/dtel" ]]; then
    export PATH="$root:$PATH"
  else
    echo "dtel not found. Build it first:" >&2
    echo "  cd $root && CGO_ENABLED=0 go build -o dtel ." >&2
    exit 2
  fi
fi
command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 2; }

work=$(mktemp -d)
trap 'echo; echo "(demo files kept in $work — remove with: rm -rf \"$work\")"' EXIT

step() { printf '\n\033[1m── %s ──\033[0m\n' "$1"; }
show() { printf '\033[2m$ %s\033[0m\n' "$*"; }
note() { printf '\033[2m# %s\033[0m\n' "$*"; }

# Materialize a run directory from a bundled sample plus simulated metrics,
# the same shape a real `dtel -- ./integration.sh` capture produces.
# $1: sample file, $2: project name for gen-metrics.jq, $3: report file,
# $4: modeled test exit code.
capture() {
  note "simulated capture: bundled sample (logs/spans) + simulated metrics"
  note "in real CI:  dtel --report-file job.json -- ./integration.sh"
  # The bundled excerpts carry almost no metric points; drop their metric
  # rows so the simulated series stay the only ones on display.
  jq -c 'select(.signal != "metric")' "$1" > "$work/sample-rows.ndjson"
  cat "$work/sample-rows.ndjson" <(jq -nc --arg project "$2" -f "$demo/gen-metrics.jq") |
    dtel write --store "$work/runs" --report-file "$3" - 2>/dev/null
  run=$(jq -er .directory "$3")
  # A write has no command exit; patch the report to model the test result.
  jq --argjson code "$4" '.exit_code = $code' "$3" > "$run/report.json"
  cp "$3" "$work/last-job.json"
}

report_line() {
  show "dtel report \"\$run\" | jq -c '{exit_code,capture,logs,spans,metrics,rejected_requests}'"
  dtel report "$run" | jq -c '{exit_code,capture,logs,spans,metrics,rejected_requests}'
}

scenario_openobserve() {
  printf '\n\033[1m══ OpenObserve: the test passed — did the system behave? ══\033[0m\n'
  note "story: reporting calls audit over HTTP; the test stops audit for one"
  note "request, expects the HTTP 500, then verifies recovery. Suite exit: 0."

  step "1. Capture — run the integration tests under dtel"
  capture "$examples/openobserve/outage.ndjson" openobserve "$work/oo-job.json" 0

  step "2. Report — test result and capture state"
  report_line

  step "3. Traces — augment the result with the failing request"
  show "trace=\$(dtel slice --signal span \"\$run\" | jq -r 'select(.status==\"ERROR\") | .trace_id' | head -1)"
  trace=$(dtel slice --signal span "$run" | jq -r 'select(.status=="ERROR") | .trace_id' | head -1)
  show "dtel slice --signal span --trace \"\$trace\" \"\$run\" | jq -sr -L demo 'include \"waterfall\"; render(30; 34)'"
  dtel slice --signal span --trace "$trace" "$run" |
    jq -sr -L "$demo" 'include "waterfall"; render(30; 34)'
  echo
  show "dtel slice --signal log --trace \"\$trace\" \"\$run\" | jq -r 'select(.sev_num >= 17) | .body'"
  dtel slice --signal log --trace "$trace" "$run" | jq -r 'select(.sev_num >= 17) | "  " + .body'

  step "4. Metrics — what the counters and histograms say"
  note "cumulative exports repeat earlier points: we show the latest value"
  note "and the delta, never the sum of all exported points."
  show "dtel slice --signal metric \"\$run\" | jq -sr -L demo 'include \"metrics\"; render(24)'"
  dtel slice --signal metric "$run" | jq -sr -L "$demo" 'include "metrics"; render(24)'

  step "5. Gate — let the telemetry decide the job outcome"
  show "dtel report \"\$run\" | jq -e '.capture == \"complete\" and .rejected_requests == 0'"
  if dtel report "$run" | jq -e '.capture == "complete" and .rejected_requests == 0' >/dev/null; then
    echo "GATE PASS: capture complete, nothing rejected"
  else
    echo "GATE FAIL: capture incomplete or requests rejected"
  fi
  show "dtel stats \"\$run\" | jq -e '.span_errors > 0'  # outage must be visible"
  if dtel stats "$run" | jq -e '.span_errors > 0' >/dev/null; then
    echo "GATE PASS: the expected outage is visible in the traces"
  else
    echo "GATE FAIL: expected outage missing from the capture"
  fi
  note "had the test NOT expected the 500, its exit code would be 1 and the"
  note "same capture would explain why: the waterfall above is the evidence."
}

scenario_petclinic() {
  printf '\n\033[1m══ Spring PetClinic: HTTP 200 can hide a failed write ══\033[0m\n'
  note "story: two concurrent pet registrations race; one loses. The upstream"
  note "test passes because it checks the rendered form, not the status code."
  note "Suite exit: 0 — yet one trace contains a failed SQL UPDATE."

  step "1. Capture — run the selected Maven tests under dtel"
  capture "$examples/petclinic/registration.ndjson" petclinic "$work/pc-job.json" 0

  step "2. Report — test result and capture state"
  report_line

  step "3. Traces — the passing test's registration trace"
  show "dtel slice --signal span \"\$run\" | jq -r 'select(.kind==\"SERVER\") | .attr[\"http.response.status_code\"]'"
  dtel slice --signal span "$run" |
    jq -r 'select(.kind=="SERVER") | "  HTTP \(.attr["http.response.status_code"])  \(.name)"'
  show "dtel slice --signal span \"\$run\" | jq -sr -L demo 'include \"waterfall\"; render(24; 40)'"
  dtel slice --signal span "$run" | jq -sr -L "$demo" 'include "waterfall"; render(24; 40)'

  step "4. Metrics — JVM memory and request durations"
  show "dtel slice --signal metric \"\$run\" | jq -sr -L demo 'include \"metrics\"; render(24)'"
  dtel slice --signal metric "$run" | jq -sr -L "$demo" 'include "metrics"; render(24)'

  step "5. Gate — catch what the status code hides"
  show "dtel stats \"\$run\" | jq -e '.span_errors == 0'   # strict gate"
  if dtel stats "$run" | jq -e '.span_errors == 0' >/dev/null; then
    echo "GATE PASS: no error spans"
  else
    echo "GATE FAIL: error spans present under a passing suite (exit 1)"
  fi
  note "choose per project: warn-only for known races, strict for regressions."
  note "the waterfall in step 3 is the evidence attached to the job."
}

case "${1:-all}" in
  openobserve) scenario_openobserve ;;
  petclinic)   scenario_petclinic ;;
  all)         scenario_openobserve; scenario_petclinic ;;
  *) echo "usage: $0 [openobserve|petclinic|all]" >&2; exit 2 ;;
esac
