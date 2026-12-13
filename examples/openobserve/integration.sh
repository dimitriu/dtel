#!/usr/bin/env bash
set -euo pipefail

platform=${1:-${PLATFORM_DLL:?provide the path to dotnet_demo.Platform.dll}}
mode=${2:-strict}
case $mode in
strict | incident | baseline | unsampled) ;;
*)
  echo "unknown workload: $mode" >&2
  exit 2
  ;;
esac
audit=
reporting=

stop_service() {
  local pid=$1 role=$2 attempt
  if kill -TERM "$pid" 2>/dev/null; then
    for ((attempt = 0; attempt < 100; attempt++)); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.1
    done
    if kill -0 "$pid" 2>/dev/null; then
      printf '%s did not exit after SIGTERM\n' "$role" >&2
      kill -KILL "$pid" 2>/dev/null || true
    fi
  fi
  wait "$pid"
}

cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n $reporting ]] && ! stop_service "$reporting" reporting; then
    printf 'reporting shutdown failed\n' >&2
    ((status != 0)) || status=1
  fi
  if [[ -n $audit ]] && ! stop_service "$audit" audit; then
    printf 'audit shutdown failed\n' >&2
    ((status != 0)) || status=1
  fi
  exit "$status"
}

start_service() {
  local role=$1 generation=$2
  dotnet --roll-forward Major "$platform" --service "dotnet_demo-$role-service" \
    >"$DTEL_DIR/$role-$generation.log" 2>&1 &
}

ready() {
  local port=$1 pid=$2 role=$3 generation=$4 health deadline=$((SECONDS + 15))
  while ((SECONDS < deadline)); do
    if ! kill -0 "$pid" 2>/dev/null; then
      break
    fi
    if health=$(curl --noproxy '*' -fsS --max-time 1 \
      "http://127.0.0.1:$port/health" 2>/dev/null) &&
      jq -e --arg service "dotnet_demo-$role-service" \
        '.status == "healthy" and .service == $service' <<<"$health" >/dev/null; then
      return 0
    fi
    sleep 0.1
  done
  printf '%s failed readiness; see %s/%s-%s.log\n' "$role" "$DTEL_DIR" "$role" "$generation" >&2
  return 1
}

header() {
  awk -v name="$1" 'tolower($1) == name { sub(/\r$/, "", $2); print $2 }' "$2"
}

request() {
  local phase=$1 expected=$2 parent trace correlation status actual_trace span actual_correlation
  parent=$("$DTEL_BIN" mark --traceparent "$phase")
  trace=${parent:3:32}
  if [[ $mode == unsampled ]]; then
    parent=${parent%-01}-00
  fi
  correlation=dtel-$phase-$DTEL_ID
  status=$(curl --noproxy '*' -sS --max-time 35 \
    -H "traceparent: $parent" -H "x-correlation-id: $correlation" \
    -D "$DTEL_DIR/$phase.headers" -o "$DTEL_DIR/$phase.json" \
    -w '%{http_code}' http://127.0.0.1:6015/reports/build)
  actual_trace=$(header x-trace-id: "$DTEL_DIR/$phase.headers")
  span=$(header x-span-id: "$DTEL_DIR/$phase.headers")
  actual_correlation=$(header x-correlation-id: "$DTEL_DIR/$phase.headers")
  jq -cn --arg phase "$phase" --arg trace "$trace" --arg span "$span" \
    --arg correlation "$actual_correlation" --arg traceparent "$parent" \
    --argjson status "$status" --argjson expected "$expected" \
    '{phase:$phase, status:$status, expected:$expected, trace_id:$trace,
          span_id:$span, correlation_id:$correlation, traceparent:$traceparent}' \
    >>"$DTEL_DIR/requests.ndjson"
  if [[ $mode == strict && $status != "$expected" ]]; then
    printf 'GET /reports/build: expected HTTP %s, got %s\n' "$expected" "$status" >&2
    return 1
  fi
  if [[ $mode != strict ]]; then
    printf '%-8s HTTP %s %s\n' "$phase" "$status" "$actual_trace"
  fi
  if [[ $status != "$expected" || $actual_trace != "$trace" ||
    ! $span =~ ^[0-9a-f]{16}$ || $actual_correlation != "$correlation" ]]; then
    printf '%s: expected HTTP %s and matching response context; see %s/%s.headers\n' \
      "$phase" "$expected" "$DTEL_DIR" "$phase" >&2
    return 1
  fi
  jq -e --arg trace "$trace" --argjson status "$expected" '
      .traceId == $trace and .service == "dotnet_demo-reporting-service" and
      (if $status == 200 then .operation == "BuildReport"
       else .status == 500 and .instance == "/reports/build" and (.detail | length > 0) end)
    ' "$DTEL_DIR/$phase.json" >/dev/null
}

: "${DTEL_DIR:?run capture.sh to start a local dtel receiver}"
: "${OTEL_EXPORTER_OTLP_ENDPOINT:?missing local receiver URL}"
export OpenObserve__Endpoint="$OTEL_EXPORTER_OTLP_ENDPOINT"
export OpenObserve__Authorization='Basic ZHRlbDpsb2NhbA=='
export OpenObserve__DeploymentEnvironment=dtel-example
export OpenObserve__TraceSampleRatio=1.0
export OpenObserve__BatchScheduledDelayMs=200
export OpenObserve__MetricExportIntervalMs=1000
export NO_PROXY=localhost,127.0.0.1,::1 no_proxy=localhost,127.0.0.1,::1

printf '%s\n' "$mode" >"$DTEL_DIR/workload"
: >"$DTEL_DIR/requests.ndjson"
for port in 6013 6015; do
  for host in 127.0.0.1 ::1; do
    if (true >"/dev/tcp/$host/$port") 2>/dev/null; then
      printf 'port %s already has a listener on %s\n' "$port" "$host" >&2
      exit 1
    fi
  done
done

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
trap 'exit 131' QUIT

start_service audit initial
audit=$!
ready 6013 "$audit" audit initial
start_service reporting initial
reporting=$!
ready 6015 "$reporting" reporting initial

request healthy 200
if [[ $mode != baseline ]]; then
  stop_service "$audit" audit
  audit=
  if [[ $mode == strict ]]; then
    # The README shows a test that requires a successful response.
    request outage 200
  else
    request outage 500
  fi
  start_service audit restarted
  audit=$!
  ready 6013 "$audit" audit restarted
  request recovery 200
fi
