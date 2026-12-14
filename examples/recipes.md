# Reports and exports for both projects

Start with a full [PetClinic](petclinic/guide.md) or
[OpenObserve](openobserve/guide.md) capture. Use Bash and jq 1.7 or newer.
Clear inherited `DTEL_*` filters before running the queries. The
`sample.sh` and `export.sh` scripts clear row filters themselves so they
can read the whole run.
In a script or subshell, use `set -euo pipefail`.
In an interactive shell, use `set -o pipefail` so an incomplete capture
does not end your session.

The commands below work from **either project directory** after its
walkthrough has produced a finished capture. For PetClinic,
use `cd "$example"` and `run=$selected`. For OpenObserve, keep `run` set
to the incident directory.
Use a fresh destination for each invocation. Keep captures private.
They may contain application logs, database statements, identifiers,
headers, exception details and original protobuf payloads.

## Build a report from smaller queries

Start with the saved job result. Compare it with the rows matching a
filter. The report's `metrics` field counts points. The number of
metric names can be much smaller.

```bash
out=$(mktemp -d)
dtel report "$run" > "$out/job.json"
dtel stats --signal span "$run" > "$out/spans.json"
dtel slice --signal metric "$run" |
  jq -s 'group_by([.service, .name]) | map({
    service: .[0].service, name: .[0].name, kind: .[0].kind, unit: .[0].unit,
    points: length, dimensions: (map(.attr | keys[]) | unique)
  })' > "$out/metrics.json"

./dashboard.sh "$run" > "$out/application.json"
dtel slice --signal log,span "$run" |
  jq -L .. -s 'include "panels"; {
    traffic: server_windows(5), recurring: log_patterns[:10],
    investigations: failed_traces
  }' > "$out/panels.json"
jq -n --slurpfile job "$out/job.json" --slurpfile spans "$out/spans.json" \
  --slurpfile metrics "$out/metrics.json" \
  --slurpfile app "$out/application.json" \
  --slurpfile panels "$out/panels.json" '{
    job: $job[0], spans: $spans[0], metrics: $metrics[0],
    application: $app[0], panels: $panels[0]
  }' > "$out/dashboard.json"
jq '{exit: .job.exit_code, capture: .job.capture,
     error_spans: .spans.span_errors,
     traces_with_errors: (.panels.investigations | length),
     server_errors: ([.panels.traffic[].errors] | add // 0)}' \
  "$out/dashboard.json"
```

On the selected PetClinic tests we saw six error spans in three traces,
including two failed server spans. During the OpenObserve outage we saw
four error spans in a single trace with one failed server span. Both
jobs exited zero. Counting every error span as a failed request would
inflate the failure rate in both applications.

[panels.jq](panels.jq) implements four reusable queries based on the
[ClickStack SQL catalogue](../testdata/jq/JQ-REPORT-clickstack-catalogue.md).

* `server_windows(seconds)` groups completed server spans by service and
  fixed UTC window. It computes requests per second, error percentage and
  nearest-rank p95 latency. Only occupied windows appear. The denominator
  includes the full window even at the edges of a short capture.
* `log_patterns` ranks recurring messages by service, severity and scope.
  It uses a template when present and normalizes IDs and numbers on the
  first line. Inspect raw rows before concluding that two events share
  a cause. Normalization can merge different status codes.
* `failed_traces` joins errors to callers and logs to operations within
  each trace. Missing parents and unsampled spans can leave null links.
  Filter after the join to retain evidence from related services.
* `http_budget(seconds)` uses each cumulative HTTP duration histogram's
  last point per series and counts requests within a real bucket bound.
  Select an exact bound to avoid interpolating latency inside a bucket.

How many requests finished within 100 ms? Export the complete histogram
points as CSV for inspection and the panel as JSON for a dashboard.

```bash
dtel csv --signal metric --regexp 'http\.server\.request\.duration' \
  --fields ts,service,name,unit,attr,histogram "$run" > "$out/http.csv"
dtel slice --signal metric "$run" |
  jq -L .. -s 'include "panels"; http_budget(0.1)' | tee "$out/http.json"
```

Our two PetClinic HTTP 500 responses both finished within 100 ms. The
OpenObserve reporting 500 took longer. Its reporting histogram also
counted three HTTP 200 responses, including the readiness check. The
application counter counted only the two successful report builds.
Use the metric that measures the operation you intend to track.

These queries load the selected rows into memory. For larger jobs use
`dtel stats` first, then narrow the time range or trace ID in dtel.
For example, drill into one trace from the combined report.

```bash
trace=$(jq -er '.panels.investigations[0].trace_id' "$out/dashboard.json")
dtel stats --trace "$trace" "$run"
dtel slice --trace "$trace" --signal span "$run" |
  jq -sr 'sort_by(.start_ts)[] |
    [.service, .name, .status, .duration_ns] | @tsv'
```

## Choose what to retain

Both walkthroughs call [sample.sh](sample.sh). It selects trace IDs from
spans, keeps every trace containing an error span, then retains a fraction
of the remaining IDs using their first 16 bits. With uniformly random IDs
the fraction approaches the requested percentage over many traces. A
short run can select none. IDs with a structured prefix can bias the sample.

The second pass copies all recorded spans and correlated logs for those
IDs through `dtel write`. The output is a new searchable run. Metrics,
unlinked logs, markers and original OTLP requests stay in the source.
Use the source for rates and percentiles. Error-biased retention changes
the population, and no offline query can restore spans dropped by the SDK.

```bash
../sample.sh "$run" "$out/sample" 5
sample=$(jq -er .directory "$out/sample/job.json")
dtel stats "$sample"
dtel report --store "$out/sample/runs"
```

For a simpler selection, keep just the matching warning or error logs.
This filters on the serialized severity field in these SDK captures.

```bash
dtel write --signal log \
  --regexp '"sev":"(WARN|WARNING|Warning|ERROR|Error|SEVERE)"' \
  --store "$out/issues" --report-file "$out/issues.json" "$run"
id=$(jq -er .id "$out/issues.json")
dtel --store "$out/issues" --run-id "$id" --limit 3
```

## Export destinations

[export.sh](export.sh) saves `report.json` and `stats.json` with each
export. It requires a finished, complete run. Choose a destination
outside the run directory for an archive. Check the command status
before publishing files. A failed conversion can leave partial output.

| Mode | Output and purpose | Additional tool |
| --- | --- | --- |
| `ndjson` | `rows.ndjson` for line-oriented pipelines, all signals | None |
| `zstd` | `rows.ndjson.zst` for compact transfer, readable by dtel | zstd |
| `csv` | `spans.csv` for a trace table | None |
| `spreadsheet` | `review.csv` with field-prefixed log cells for manual review | jq |
| `sqlite` | `spans.db` for local joins on trace and span IDs | sqlite3 |
| `duckdb` | `spans.duckdb` for analytical queries | DuckDB CLI |
| `parquet` | `spans.parquet` for combining jobs in columnar storage | DuckDB CLI |
| `postgres` | A new `spans` table in the chosen scratch database | psql |
| `archive` | `run.tar.gz` containing the whole run, including hook outputs | tar and gzip |
| `replay` | Original requests sent to `COLLECTOR_URL` using `dtel submit` | OTLP/HTTP receiver |

The four database and Parquet conversions keep the source CSV and import
its columns as text. Cast durations explicitly and preserve ID strings.
Use a separate empty PostgreSQL database for each walkthrough. The
transaction fails if the table already exists. The script refuses NUL
bytes before SQLite or PostgreSQL import. Disable spreadsheet formula
evaluation when opening untrusted data. See [field selection and format
caveats](../scripts/README.md#export-recipes) for adapting the exports.

Loose NDJSON retains searchable rows. A native archive also preserves
the manifest, indexes, side files and replay stream. After extracting it,
pass the extracted run directory directly to dtel. The original absolute
path inside the report still describes the producing machine.

## Replay locally

Use a second dtel process as a disposable receiver to check replay before
sending anything to a shared collector. The outer wrapper supplies its
own endpoint to the child. No external collector or credentials are needed.

```bash
check=$(mktemp -d)
dtel --store "$check/runs" --report-file "$check/copy.json" -- \
  bash -c 'COLLECTOR_URL=$DTEL_ENDPOINT ../export.sh "$1" "$2/sent" replay' \
  _ "$run" "$check"
copy=$(jq -er .directory "$check/copy.json")
dtel stats "$run"
dtel stats "$copy"
```

Compare signal and error counts. `export.sh` always replays the whole run
from batch 1, even when `DTEL_FROM_BATCH` is set. To resume a submission,
use [`dtel submit --from-batch`](../REFERENCE.md#replay-and-retries) directly.
A collector can accept a batch even when its response is lost. Replay
preserves request order but omits test execution, hook files and timing.

To import a producer's JSON export instead, follow the
[OTLP JSON import](../scripts/README.md#import-an-otlp-json-request).
A dtel row and an OTLP export request use different schemas.
