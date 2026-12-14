# OpenObserve setup and analysis guide

The [terminal walkthrough](README.md) follows the outage from a
failed HTTP request to the dependency span and recovery.

Run two roles of the unmodified [OpenObserve demo at b189d0c](https://github.com/openobserve/demo/tree/b189d0cdf759c926c6c15b8c91e4d8031e24c32e)
under dtel. A reporting request makes a real HTTP call to audit. The
database steps are simulated by the upstream application.

The external integration suite checks a healthy request, an audit
outage and recovery. Each request carries a distinct W3C trace context
from `dtel mark`. The outage should return HTTP 500 and the suite
should pass. The pinned checkout has no .NET test project or test
script. Its `dotnet_test/` directory contains a classic ASP.NET
instrumentation sample, and its frontend has build and preview
scripts.

## Build and capture

Use Bash, curl, jq, sha256sum, dtel on PATH, and the
.NET 11 SDK with access to NuGet on the first build. Run these commands from
`examples/openobserve/`. The upstream service roles use loopback
ports 6013 and 6015. Run one capture at a time on each host.
Use a script or start a separate Bash session for the following commands.
With `set -e`, a failed command can close that session.

```bash
set -euo pipefail
work=$(mktemp -d)
pin=b189d0cdf759c926c6c15b8c91e4d8031e24c32e
curl -fsSL "https://codeload.github.com/openobserve/demo/tar.gz/$pin" -o "$work/demo.tar.gz"
printf '%s  %s\n' be208d7f11df497d04e4d1540c6264dbbdae7b90bace2a5a2a11647439b8deff \
  "$work/demo.tar.gz" | sha256sum -c -
mkdir "$work/demo"
tar -xzf "$work/demo.tar.gz" -C "$work/demo" --strip-components=1
dotnet build "$work/demo/src/dotnet_demo.Platform/dotnet_demo.Platform.csproj" \
  --configuration Release --output "$work/build"
dll="$work/build/dotnet_demo.Platform.dll"
```

For the [failing test](../README.md#reproduce-the-failing-test), return to
the examples index now. To test the outage and recovery together, continue here.

```bash
./capture.sh "$dll" "$work/incident"
run=$(jq -er .directory "$work/incident/job.json")
./verify.sh "$run"
```

The project targets `net6.0`. The runner invokes its compiled DLL
with `dotnet --roll-forward Major` so it can use the installed .NET 11
ASP.NET Core runtime. The build retains the pinned OpenTelemetry
dependencies and their known NuGet advisories. Use this checkout for
local testing on loopback. [OpenTelemetry.Api advisory](https://github.com/advisories/GHSA-g94r-2vxg-569j), [OTLP exporter advisory](https://github.com/advisories/GHSA-4625-4j76-fww9).

Inside dtel, the integration script sets `OpenObserve__Endpoint` to
the receiver URL and supplies a dummy authorization value. Upstream
already exports all three signals over OTLP/HTTP protobuf. The script
starts each role, checks its health response and uses SIGTERM followed
by `wait` to flush telemetry at shutdown. It retains each process's
console log, response headers, response body and request record in the
run directory. The receiver stays open until the test script and its
cleanup finish.

The capture uses three [hooks](../../REFERENCE.md#hooks-and-environment).
`pre-start` saves initial counts, `after-start` follows the live
capture, and `after-exit` records the test status and a snapshot before
finalization.

```bash
dtel report "$run" | jq '{exit_code, capture, rejected_requests, logs, spans, metrics}'
dtel stats "$run"
jq -c '{state, logs, spans, span_errors, metrics}' "$run/live.ndjson"
jq -s 'map({name, trace_id, span_id}) | sort_by(.name)' "$run"/markers/*.json
```

The incident capture on Debian amd64 with .NET SDK 11.0.101
finished with exit code 0, capture `complete` and zero rejected
requests. The last two follower snapshots showed all final counts
before and after the writer closed.

```json
{"state":"running","logs":31,"spans":23,"span_errors":4,"metrics":136}
{"state":"complete","logs":31,"spans":23,"span_errors":4,"metrics":136}
```

While a capture is active, use a second terminal and the run directory
dtel printed at startup. The hooks also record these snapshots during
short runs.

```bash
dtel stats --follow "$run"
dtel slice --follow --signal log --service dotnet_demo-reporting-service "$run"
```

## Find the failing request

Select the outage trace from the recorded request, then search its
reporting logs and inspect both sides of the healthy trace. The
`trace_id` and `span_id` in the response headers identify the server
span. Its `parent_id` points at the marker's span ID.

```bash
outage=$(jq -er 'select(.phase == "outage").trace_id' "$run/requests.ndjson")
healthy=$(jq -er 'select(.phase == "healthy").trace_id' "$run/requests.ndjson")
dtel -f "$run" --trace "$outage" --signal log 'unreachable'
dtel slice --trace "$healthy" --signal span "$run" |
  jq -r '[.service, .kind, .name, .span_id, .parent_id] | @tsv'
dtel csv --trace "$outage" --signal span \
  --fields service,name,kind,status,trace_id,span_id,parent_id,duration_ns "$run"
```

Build the JSON dashboard from this run. The report includes a
per-request span timeline, cross-service edges, error logs linked to
their spans, one-second event windows, per-operation percentiles,
cumulative application metrics and available exemplar links.

```bash
./text.sh "$run"
./dashboard.sh "$run" > "$work/incident-dashboard.json"
jq -r '.phases[] |
  [.phase, .status, .span_count, (.error_spans | length), .matched_logs,
   (.cross_service | length), .report_ms] | @tsv' "$work/incident-dashboard.json"
jq '.phases[] | select(.phase == "outage") | .error_log_links[] |
  {operation, severity, span_status, body}' "$work/incident-dashboard.json"
jq '.phases[] | select(.phase == "healthy") | .cross_service[]' "$work/incident-dashboard.json"
jq '.exemplar_links[] | select(.matched_operation)' "$work/incident-dashboard.json"
```

The incident produced these phase measurements.

| Phase | HTTP | Spans | Error spans | Joined logs | Cross-service edges | Server duration (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| healthy | 200 | 9 | 0 | 4 | 1 | 211.1342 |
| outage | 500 | 5 | 4 | 5 | 0 | 157.7898 |
| recovery | 200 | 9 | 0 | 4 | 1 | 85.4213 |

During the outage, the log body
`Dependency dotnet_demo-audit-service unreachable at http://localhost:6013/audit/query`
joined the reporting span `call audit-service` with status `ERROR`.
The successful requests had a reporting HTTP client span directly
parenting the audit server span `GET /audit/query`. One outage
exemplar for `dotnet_demo.failures` linked to the `BuildReport`
error span and carried value `1`.

The dashboard links both span parents and log records by
`(trace_id, span_id)`. Logs with an unexported span appear in the
unmatched count. Exemplars are optional SDK samples. Use the
`matched_operation` field to check whether the exemplar's span is
present. Percentiles use nearest rank on recorded span durations and
include a sample count. Each time window groups dtel row timestamps by
Unix second. For spans that timestamp is the end time.

```bash
dtel slice --signal log,span "$run" |
  jq -L .. -s 'include "panels"; {
    patterns: log_patterns, traffic: server_windows(5), failures: failed_traces
  }' > "$work/panels.json"
jq '.patterns[] | select(.severity == "Error")' "$work/panels.json"
jq '.traffic[] | select(.errors > 0)' "$work/panels.json"
jq '.failures' "$work/panels.json"
```

The shared panels found four error log patterns and one failed trace.
The reporting service completed three requests in one five-second
window, including the 500.

## Inspect metrics

Use the dashboard's final point per metric stream to see application
outcome counts. One stream is identified by service, metric, process
instance, dimensions and start timestamp. The reporting process
exports separate streams for successful and failed `BuildReport`
operations. Audit restarts under a new process instance.

```bash
jq '.metric_series[] |
  select(.name == "dotnet_demo.requests") |
  {service, instance, dimensions, value, points, observed_delta}' "$work/incident-dashboard.json"
jq '.metric_series[] |
  select(.name == "dotnet_demo.operation.duration") |
  {service, dimensions, unit, histogram}' "$work/incident-dashboard.json"
dtel slice --signal metric "$run" |
  jq -r 'select(.name | test("^(process|dotnet)\\.")) |
    [.service, .name, .kind, .unit] | @tsv' | sort -u
```

Reporting's final `dotnet_demo.requests` values were 2 successful
requests and 1 failure. Each audit process reported 1 successful
`QueryAudit`. Both roles exported `process.cpu.time` in seconds,
`process.memory.usage` in bytes and .NET runtime metrics such as
`dotnet.gc.heap.total_allocated`.

For a cumulative stream, `value` is the latest counter value or
histogram count. `observed_delta` subtracts the first observation from
the last after at least two points. Repeated cumulative exports carry
the earlier measurements forward, so adding every export overcounts.
The process instance and start timestamp keep a restart out of the
same delta. Histogram bucket counts and bounds stay together. The
numeric conversions in this dashboard are for this small local
workload, where count and duration values fit in jq's exact integer
range.

See the [combined report](../recipes.md#build-a-report-from-smaller-queries)
to compare the HTTP duration histogram with the application counters.
The HTTP metric also includes requests from readiness checks.

## Compare and sample

Run a healthy-only baseline and repeat the incident with an
unsampled remote parent. The application uses parent-based sampling,
so changing the last byte of the request's `traceparent` from `01`
to `00` checks the same three HTTP outcomes while suppressing their
spans at the source. Captured metrics and context-bearing logs still
show the failure.

```bash
for mode in baseline unsampled; do
  ./capture.sh "$dll" "$work/$mode" "$mode"
  other=$(jq -er .directory "$work/$mode/job.json")
  ./verify.sh "$other"
  ./dashboard.sh "$other" > "$work/$mode-dashboard.json"
done

jq -s 'map({signal_counts, phases: [.phases[] |
  {phase, status, span_count, error_log_count, unmatched_logs}]})' \
  "$work/baseline-dashboard.json" "$work/incident-dashboard.json" \
  "$work/unsampled-dashboard.json"
```

All three runs passed the verifier. These totals include startup
and shutdown telemetry. For each outcome, the verifier compares the
BuildReport request counter and duration histogram count with the
recorded HTTP responses. The unsampled outage must also have an error
log with the request's trace ID.

| Workload | HTTP statuses | Logs | Spans | Error spans | Metric points |
| --- | --- | ---: | ---: | ---: | ---: |
| Baseline | 200 | 16 | 9 | 0 | 87 |
| Incident | 200, 500, 200 | 31 | 23 | 4 | 136 |
| Unsampled | 200, 500, 200 | 31 | 0 | 0 | 133 |

The original and unsampled outages each recorded four error logs.
All five unsampled outage logs with that trace ID lacked an exported
span to join.

For retention after capture, use the shared sampler to keep all error
traces and a deterministic percentage of the remaining traces. At 0
percent, the error-only selection makes the difference visible even
in a short test. Feed it through the same query with the original
request metadata and compare the per-phase counts.

```bash
../sample.sh "$run" "$work/error-sample" 0
sampled=$(jq -er .directory "$work/error-sample/job.json")
dtel stats "$sampled"
dtel slice --signal log,span "$sampled" |
  jq -s --slurpfile requests "$run/requests.ndjson" -f dashboard.jq |
  jq '.phases[] | {phase, span_count, matched_logs}'
```

The error-only sample kept five logs and five spans from the outage,
including all four error spans. Both healthy phases have zero
matches in the derived run.

Use trace and metric relationships to compare runs. The SDK's
periodic metrics, process startup, batch timing and synthetic
database delays vary between captures. Exact totals and wall-clock
latencies are observations.

## Export and publish results

Choose a new output directory per format. Start with a stream for jq
and a compact stream for handing off to another engineer.

```bash
../export.sh "$run" "$work/ndjson" ndjson
../export.sh "$run" "$work/zstd" zstd
../export.sh "$run" "$work/csv" csv
../export.sh "$run" "$work/spreadsheet" spreadsheet
../export.sh "$run" "$work/sqlite" sqlite
../export.sh "$run" "$work/duckdb" duckdb
../export.sh "$run" "$work/parquet" parquet
../export.sh "$run" "$work/archive" archive
```

Read the compressed stream directly and check the archive for the
marker files before handing it off.

```bash
dtel stats "$work/zstd/rows.ndjson.zst"
jq -s --arg outage "$outage" 'map(select(.trace_id == $outage and .signal == "log")) | length' \
  "$work/ndjson/rows.ndjson"
tar -tzf "$work/archive/run.tar.gz" | sed -n '/\/markers\//p'
```

In SQLite, inspect where the failed spans landed. Summarize the
Parquet copy without importing it into a database.

```bash
sqlite3 "$work/sqlite/spans.db" "
  SELECT service, name, count(*) FROM spans
  WHERE status = 'ERROR' GROUP BY service, name ORDER BY service, name"
duckdb :memory: -c "
  SELECT service, count(*) AS spans, count(*) FILTER (WHERE status = 'ERROR') AS errors
  FROM read_parquet('$work/parquet/spans.parquet') GROUP BY service ORDER BY service"
```

The DuckDB database can answer whether the parent of an audit server
span was captured in the reporting process. The join returns two
`GET -> GET /audit/query` edges from the full incident capture.

```bash
duckdb -readonly "$work/duckdb/spans.duckdb" -c "
  SELECT child.trace_id, parent.name AS reporting_call, child.name AS audit_route
  FROM spans AS child JOIN spans AS parent
    ON child.trace_id = parent.trace_id AND child.parent_id = parent.span_id
  WHERE child.service = 'dotnet_demo-audit-service'
    AND parent.service = 'dotnet_demo-reporting-service'"
```

Open the spreadsheet export with formula evaluation disabled. Supply
a disposable PostgreSQL database through the standard `PG*`
environment variables for the PostgreSQL export. Query the outage
and convert the text durations to milliseconds for display.

```bash
PGDATABASE=demo_telemetry ../export.sh "$run" "$work/postgres" postgres
PGDATABASE=demo_telemetry psql -X -v outage="$outage" <<'SQL'
SELECT name, status, duration_ns::bigint / 1000000.0 AS duration_ms
FROM spans WHERE trace_id = :'outage' ORDER BY duration_ns::bigint DESC;
SQL
```

The capture preserves the original OTLP protobuf requests. Start the
local receiver as in [Replay locally](../recipes.md#replay-locally) to
test submission and inspect the new capture. Run the wrapper from
`examples/openobserve/`.

```bash
dtel --store "$work/replayed-runs" --report-file "$work/replayed.json" -- \
  bash -c 'COLLECTOR_URL=$DTEL_ENDPOINT ../export.sh "$1" "$2" replay' \
  _ "$run" "$work/replay"
replayed=$(jq -er .directory "$work/replayed.json")
dtel stats "$replayed"
```

The local replay preserved all 31 logs, 23 spans and 136 metric points.
Its stats still reported four error spans.

The [export recipes](../../scripts/README.md#export-recipes) describe
column types and how destination tools handle embedded NUL or empty
fields. Treat a capture as test data with its original request
context, service logs and identifiers. Keep access to artifacts
and the replay destination scoped to the test environment.

## Gate a CI job

Build the DLL in the setup step, then capture with a fresh job
directory. This shell step preserves the wrapped test status and
collects the available evidence even when the suite fails. Configure
the CI artifact upload to run on failure as well as success.

```bash
set -euo pipefail
job="$work/ci"
result=0
report_result=0
./capture.sh "$dll" "$job" baseline || result=$?
if [[ -f "$job/job.json" ]] && run=$(jq -er .directory "$job/job.json") &&
   dtel report "$run" > "$job/final.json"; then
  ./dashboard.sh "$run" > "$job/dashboard.json" || report_result=$?
  ./text.sh "$run" | tee "$job/dashboard.txt" || report_result=$?
  if ((result == 0 && report_result == 0)); then
    { ./verify.sh "$run" &&
      jq -es 'length > 0 and all(.[]; .status < 500)' "$run/requests.ndjson"
    } || report_result=$?
  fi
else
  report_result=2
fi
if ((result != 0)); then exit "$result"; fi
exit "$report_result"
```

The healthy gate rejects a 500. The [dtel README](../../README.md)
shows the strict failure case, where the wrapper captures the diagnostics
and returns the test's exit status. For the incident workload, verify
the expected `200, 500, 200` sequence and require a complete capture with
zero rejected requests. Incomplete runs may still supply rows.
Retain the original report and run alongside any dashboard generated
from those rows. If you interrupt a run, the scripts try to terminate
and wait for both processes; check the recorded capture state
afterward. See [shutdown](../../REFERENCE.md#signals-and-shutdown).
