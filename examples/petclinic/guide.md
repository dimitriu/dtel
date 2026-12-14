# Spring PetClinic capture guide

Capture the unmodified upstream Maven tests with the OpenTelemetry Java agent.
The selected tests exercise Tomcat, Spring MVC, Spring Data JPA, Hibernate and
H2. They cover successful requests, an intentionally failing controller, and
two concurrent attempts to register the same pet. The default Maven suite adds
repository, validation and MVC tests. See the [terminal walkthrough](README.md)
for short queries and observed output.

## Prepare the workspace

Use Bash, curl, tar, jq, JDK 25, Maven 3.10.x and dtel. The upstream POM declares
Java 17 as its minimum. These results used JDK 25.0.5 and Maven 3.10.3 on
Debian amd64. From the dtel checkout, put the v0.1.4 binary on PATH, or [build
it from this checkout](../../README.md#build-and-install).

```bash
export PATH="$PWD:$PATH"  # if dtel was built into the repo root
example="$PWD/examples/petclinic"
work=$(mktemp -d)
"$example/setup.sh" "$work/deps"
export PETCLINIC="$work/deps/spring-petclinic"
export AGENT="$work/deps/agent.jar"
```

The setup script fetches the source at
[PetClinic commit 1a87d2987d2cb7bd4247859db286b068cad1c40c](https://github.com/spring-projects/spring-petclinic/tree/1a87d2987d2cb7bd4247859db286b068cad1c40c)
and verifies the SHA-256 of the
[OpenTelemetry Java agent v2.34.0](https://github.com/open-telemetry/opentelemetry-java-instrumentation/releases/tag/v2.34.0).
You can also point the variables at copies you already have.

## Capture the selected and default suites

If you already recorded a run through the terminal walkthrough, use its
saved run directory or choose a fresh output directory for another run.

```bash
set -o pipefail
"$example/capture.sh" selected "$work/selected" 2>&1 | tee "$work/selected.log"
selected=$(jq -er .directory "$work/selected/job.json")
dtel report "$selected" | jq '{duration_ms,exit_code,capture,rejected_requests}'
dtel stats "$selected"
"$example/text.sh" "$selected"
"$example/check.sh" "$selected"
```

The selected command passes
`-Dtest=PetClinicIntegrationTests,CrashControllerIntegrationTests,PetClinicConcurrencyTests`.
The script attaches the Java agent to the forked Surefire JVM through
`argLine`, occupying the slot that the upstream JaCoCo agent normally uses.
dtel directs all three OTLP exporters to its loopback receiver. Tests use
random HTTP ports. The metric export interval is one second, and dtel retains
the original OTLP requests for replay.

Run the default suite on a machine without a Docker API server. This example
used `DOCKER_HOST=unix:///nonexistent` to bypass the lab's rootless Podman
socket, and the conventional Docker socket was unavailable. The Maven test
selector is omitted. Start this command in a second terminal or follow it
from one using the next section.

```bash
DOCKER_HOST=unix:///nonexistent "$example/capture.sh" full "$work/full" 2>&1 |
  tee "$work/full.log"
full=$(jq -er .directory "$work/full/job.json")
dtel report "$full" | jq '{duration_ms,exit_code,capture,rejected_requests}'
"$example/check.sh" "$full"
```

| Captured suite | Discovered | Passed | Skipped | Logs | Spans | Error spans | Metric names | Metric points | Wrapper time |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Selected | 8 | 8 | 0 | 124 | 276 | 6 | 26 | 1,323 | 75.6 s |
| Default | 83 | 79 | 4 | 233 | 511 | 8 | 26 | 2,021 | 56.4 s |

Both reports recorded exit 0, a complete capture and zero rejected
requests. The first run downloaded dependencies and compiled PetClinic.
The default run reused the Maven cache and build outputs. Counts and
elapsed time vary with the scheduler, tests and export interval.

MySQL and PostgreSQL contribute two upstream skips each when their Docker
availability checks fail. To exercise them, use an isolated runner with a
working Docker API and Docker Compose, the upstream image tags available,
and ports 5432 and 3306 available to the job. Inspect the Surefire summary
for zero skips. The upstream Compose file publishes database ports. Keep
that runner on a private network and pass an environment scoped to the job.
This lab measured the default suite with the four container tests skipped.
See the pinned [upstream test sources](https://github.com/spring-projects/spring-petclinic/tree/1a87d2987d2cb7bd4247859db286b068cad1c40c/src/test/java/org/springframework/samples/petclinic)
and [Compose file](https://github.com/spring-projects/spring-petclinic/blob/1a87d2987d2cb7bd4247859db286b068cad1c40c/docker-compose.yml).

## Observe a live run

While Maven is running, copy the absolute run path from the opening
`dtel:` line into `active` in another terminal. Follow all counters or
stop after the first two matching spans.

```bash
dtel stats "$active"
dtel slice --follow --signal span --limit 2 "$active" |
  jq -c '{service,name,status}'
dtel stats --follow "$active"
```

The hooks mark Maven start and exit, write a live count stream and take a
snapshot just after Maven exits. Maven still owns JVM shutdown. The agent
flushes the JVM's pending batches on exit, then dtel drains its receiver.
The after-exit snapshot can still say `running`. The final follower line
and `job.json` report the sealed capture.

```bash
jq -c '{state,logs,spans,metrics,span_errors}' "$full/stats.ndjson" | tail -n 3
jq -c . "$full"/after-exit.json "$full"/markers/*.json
dtel stats "$full"
```

```text
{"state":"running","logs":187,"spans":511,"metrics":2021,"span_errors":8}
{"state":"running","logs":233,"spans":511,"metrics":2021,"span_errors":8}
{"state":"complete","logs":233,"spans":511,"metrics":2021,"span_errors":8}
```

The marker JSON files carry timestamps and identifiers for the two Maven
boundaries. PetClinic's unmodified tests create their own trace contexts.

## Inspect test traces and correlate the signals

Find the expected server errors, use a trace ID to read its logs and spans,
and query with the job's time bounds or exact run ID.

```bash
dtel -f "$selected" --signal span 'GET /oups' |
  jq -r '[.name,.status,.trace_id] | @tsv'
trace=$(dtel -f "$selected" --signal span --limit 1 'GET /oups' | jq -er .trace_id)
dtel slice --signal log,span --trace "$trace" "$selected" |
  jq -c '{signal,span_id,parent_id,name,body,status}'
until=$(dtel report "$selected" | jq -er .finished)
id=$(dtel report "$selected" | jq -er .id)
dtel --store "$work/selected/runs" --run-id "$id" --service petclinic \
  --to "$until" --signal span --limit 2 'GET /oups'
```

Build a JSON dashboard from this run. The same jq program accepts a stream
of dtel rows if you want to filter before analysis.

```bash
"$example/dashboard.sh" "$selected" > "$work/dashboard.json"
jq '{counts, crash: [.crash_requests[] | {http_status,span_status,matching_logs}],
     registrations: [.pet_registration[] | {http_status,trace_spans,database_spans}]}' \
  "$work/dashboard.json"
dtel slice --signal span "$selected" | jq -n -f "$example/dashboard.jq" |
  jq '.routes[] | select(.route=="/oups")'
```

```text
Crash requests   HTTP 500, ERROR, 4 directly linked logs
                 HTTP 500, ERROR, 1 directly linked log
Registration     HTTP 302, 21 spans,  8 JDBC spans
                 HTTP 200, 34 spans, 13 JDBC spans
```

The crash tests assert HTTP 500, and both requests have a directly linked
`SEVERE` log. The dashboard joins each log to a span by trace and span ID and
counts errors separately at the HTTP route and whole-trace levels.
The 34-span registration trace followed HTTP client, HTTP server,
`OwnerRepository.saveAndFlush` and an erroring JDBC `UPDATE`. The upstream
race test checks the response body and the persisted pet count. The rejected
form rendered with HTTP 200, so its status alone would miss the outcome.

The dashboard computes nearest-rank p50 and p95 from the observed server
spans using the templated route. It picks the latest cumulative histogram
point per resource, scope, attribute set and start time for each series.
Repeated exports carry observations forward. Adding the counts from every
point would count the same requests repeatedly. The histogram unit here
is seconds. The route table also separates HTTP method and status.

```bash
jq '.http_histograms[] | select(.route=="/oups")' "$work/dashboard.json"
jq -c '.matched_http_exemplars[] | select(.route=="/oups") |
       {span,sample,unit}' "$work/dashboard.json"
dtel slice --signal metric "$selected" | jq -r .name | sort -u
dtel slice --signal metric "$selected" |
  jq -s '
    map(select(.name == "jvm.memory.used" and .unit == "By")) |
    group_by([.res, .attr]) | map(max_by(.ts)) |
    group_by([.res, .attr["jvm.memory.type"]]) |
    map({type: .[0].attr["jvm.memory.type"],
         mib: (map(.val | tonumber) | add / 1048576 | round)})'
```

The selected run's latest `/oups` HTTP 500 histogram held two observations
with a sum of 0.123877391 seconds. Two exemplars linked to distinct server
spans. The memory query gave 144 MiB heap and 179 MiB non-heap for the test
JVM at the last export. It takes the latest sample per memory pool and
sums the pools by type. The JVM used G1 with a 1 GiB max heap in the lab.

[Shared jq panels](../recipes.md#build-a-report-from-smaller-queries) compute
recurring log patterns, five-second server traffic windows and error traces.
Add a PetClinic filter to any panel or feed preselected rows to compose a smaller report.

```bash
dtel slice --service petclinic --signal log,span "$selected" |
  jq -L "$example/.." -s '
    include "panels";
    {patterns: log_patterns, traffic: server_windows(5), failures: failed_traces}
    | map_values(length)'
```

For a [combined report](../recipes.md#build-a-report-from-smaller-queries)
with the metric inventory and HTTP latency budget, use `run=$selected`
from this example directory.

This run yielded 60 log patterns, 3 traffic windows and 3 traces with
error spans. Six error spans across three traces illustrate the difference
between counting failed operations and counting requests.

## Compare runs and sample traces

Compare route coverage, sample counts and p95 by method and route.

```bash
"$example/compare.sh" "$selected" "$full" |
  jq '{counts, routes: [.routes[] | select(.route=="/oups" or .method=="POST")]}'
```

The full suite added four `POST /owners/new` server spans and expanded
`POST /owners/{ownerId}/pets/new` from two to eight spans. Its p95 changed
from 698.08 ms to 587.29 ms for that route. These p95s describe two different
test mixes and small samples. Use repeated runs with the same test mix
and environment to evaluate a latency change.

Keep every trace containing an error span, plus a deterministic fraction
of the other trace IDs. The shared sampler keeps whole traces and their
correlated logs. It stores the chosen trace IDs alongside the new run.

```bash
"$example/../sample.sh" "$selected" "$work/tail25" 25
tail_run=$(jq -er .directory "$work/tail25/job.json")
dtel stats "$tail_run"
"$example/dashboard.sh" "$tail_run" | jq .counts
```

A 25 percent tail sample kept 37 traces, 72 spans and 20 logs, including all
six error spans. The selected run still holds the original metrics and
uncorrelated logs. Use the original run for request rates or error ratios.

To test head sampling, run the same suite with the agent's parent-based
trace ID ratio sampler.

```bash
OTEL_TRACES_SAMPLER=parentbased_traceidratio OTEL_TRACES_SAMPLER_ARG=0.25 \
  "$example/capture.sh" selected "$work/head25"
head_run=$(jq -er .directory "$work/head25/job.json")
"$example/dashboard.sh" "$head_run" | jq '{counts,crash_requests,http_histograms}'
```

The head-sampled run passed all eight tests and retained 70 spans in 38
traces, including one of the two `/oups` server spans. The HTTP 500 histogram
still counted two observations. A head decision occurs before the response
status is known, so a crash can be absent from traces even when the HTTP
metric records it.

## Export and replay

Each invocation creates a new output directory and saves `report.json`
and `stats.json` alongside the export. Install the destination tools for the
formats you use. The column exports select spans, and the spreadsheet export
selects logs.

```bash
exporter="$example/../export.sh"
for format in ndjson zstd csv spreadsheet sqlite duckdb parquet archive; do
  "$exporter" "$selected" "$work/export-$format" "$format"
done
dtel stats "$work/export-zstd/rows.ndjson.zst"
sqlite3 "$work/export-sqlite/spans.db" \
  "SELECT name, count(*) FROM spans WHERE status = 'ERROR' GROUP BY name;"
duckdb :memory: -c \
  "SELECT status, count(*) FROM read_parquet('$work/export-parquet/spans.parquet') GROUP BY status;"
```

In a fresh PostgreSQL scratch database, run the same span import and count
the expected server errors. Set the normal PostgreSQL `PGHOST`, `PGPORT`
and `PGUSER` variables for your server.

```bash
PGDATABASE=petclinic_dtel "$exporter" "$selected" "$work/export-postgres" postgres
psql -X -d petclinic_dtel -c \
  "SELECT count(*) FROM spans WHERE status = 'ERROR' AND name = 'GET /oups';"
```

The count on the selected run was 2. Timestamp and ID columns are text
in the database exports. See the [export recipes](../../scripts/README.md#export-recipes)
for NUL restrictions and the [spreadsheet guidance](../../scripts/README.md#spreadsheet-export)
for formula handling.

To replay into a fresh local receiver, wrap the shared replay command in
another dtel capture and use its receiver URL. Substitute a collector base
URL for `COLLECTOR_URL` when you intend to send telemetry to that collector.

```bash
dtel --store "$work/replay-runs" --report-file "$work/replayed.json" -- \
  sh -c 'COLLECTOR_URL=$DTEL_ENDPOINT "$1" "$2" "$3" replay' \
  _ "$exporter" "$selected" "$work/export-replay"
replayed=$(jq -er .directory "$work/replayed.json")
diff <(dtel stats "$selected") <(dtel stats "$replayed")
```

The replay sends the original OTLP batches.
Raw telemetry and archives can include stack traces, SQL and application
metadata. Use job-scoped storage and review access before sharing artifacts.

## Distinguish a Maven failure from an incomplete capture

Choose a nonexistent test pattern to reproduce a Surefire failure without
editing the upstream test code.

```bash
maven_status=0
dtel --store "$work/bad-selection-runs" --report-file "$work/bad-selection.json" -- \
  sh -c 'cd "$PETCLINIC" && exec mvn -B -ntp -Dtest=NoSuchPetClinicTest test' ||
  maven_status=$?
printf 'wrapper exit %s\n' "$maven_status"
jq '{exit_code,capture,logs,spans,metrics,rejected_requests}' "$work/bad-selection.json"
```

Surefire reported that no tests matched. The wrapper returned 1 and
published exit 1, a complete capture and zero telemetry rows. The distinction
also works in the other direction. While a different capture is active,
copy the published span rows directly from the live run.

```bash
copy_status=0
dtel write --store "$work/live-copy-runs" --report-file "$work/live-copy.json" \
  --signal span "$active" || copy_status=$?
printf 'write exit %s\n' "$copy_status"
jq '{exit_code,capture,spans}' "$work/live-copy.json"
```

While the default suite was running, the copy returned 2 and preserved the
134 available spans with `capture: "incomplete"` and a null command exit.
Useful rows remain readable with a nonzero scan status. Keep `pipefail`
enabled to preserve the scan status through jq or tee. Wait for the
source to seal to make a complete copy.

## Put the capture in CI

[ci.yml](ci.yml) is a manually dispatched GitHub Actions template for a dtel
source checkout. Copy it to `.github/workflows/petclinic.yml` to enable it. It builds dtel from the
checkout, fetches the pinned test dependencies, and runs the selected
suite with `pipefail`. A separate reporting step prints the final report and
counts, builds the JSON dashboard, prints a short terminal report, and
checks for a complete capture, the expected HTTP 500s, a directly linked
error log and the HTTP duration histogram. For the HTTP 200 registration,
it checks that the failed `UPDATE pets` ran under `OwnerRepository.saveAndFlush`.
The check runs even after a test failure and fails if the job report is missing.
The artifact step uploads the Maven log, Surefire reports, available run
rows and the dashboard. The run archive contains the retained OTLP bodies.

Use a new report path for each execution. Keep the report and the wrapped
command's exit status, and treat receiver rejection or an incomplete capture
as a separate telemetry failure. The timing table is from the local lab.
Measure this workflow on your own runner before enabling it on every push.
