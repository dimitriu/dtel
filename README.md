dtel — Disposable telemetry
===========================

Run integration tests in CI
---------------------------

    dtel -- ./integration.sh

Put dtel before your usual test command to capture OpenTelemetry logs,
spans and metrics. Your tests or the application under test must already
export them over OTLP/HTTP with Protocol Buffers.

dtel starts a local receiver and prints the run directory. When the
command exits, dtel finishes the capture, prints a summary and exits.
Both messages go to stderr. A failing command keeps its exit status.

    dtel: /tmp/59c1dc4652964ba8a90745b2a9871234
    dtel: exit=1 elapsed=2.341s logs=1482 spans=328 metrics=46 rejected=0

In CI, add `--report-file` to the test step. Give each job a fresh path.
dtel never overwrites an existing report.

    dtel --report-file job.json -- ./integration.sh

Run the reporting step on the same runner, even when the tests fail.
Use `jq` to get this job's run directory, then check the counts and
search for errors.

    run=$(jq -er '.directory' job.json) || exit 1
    dtel stats "$run"
    dtel -f "$run" 'ERROR'

Save the run directory as a CI artifact. Use `dtel report "$run"` to
read the [final report](REFERENCE.md#reports-and-exit-status) later.
It records the test result and the capture outcome separately.


What gets captured
------------------

dtel sets `OTEL_EXPORTER_OTLP_ENDPOINT` to the local receiver and
`OTEL_EXPORTER_OTLP_PROTOCOL` to `http/protobuf`. It clears inherited
OTLP endpoint, protocol, compression and credential overrides. Your
application still chooses which exporters to enable.

Services started by the tests can inherit these settings. A service
that's already running keeps its own. If your application uses different
variable names, map them in `integration.sh` before starting it.

    export APP_OTLP_URL="$OTEL_EXPORTER_OTLP_ENDPOINT"
    export APP_OTLP_PROTOCOL="$OTEL_EXPORTER_OTLP_PROTOCOL"

Console output stays on stdout and stderr. Wait for services to flush
their telemetry before the script exits. Exports sent after the receiver
closes are lost, even if the report says `complete`.

Searchable rows omit some details, including span events and links.
Use `--preserve-otlp` to keep the original exports for replay. See
[row formats](scripts/README.md#row-formats) and
[receiver limits](REFERENCE.md#receiver-limits).


Search and export
-----------------

    dtel '(?i)error|timeout'
    dtel -f "$run" --service checkout --signal log --limit 10 'timeout'

The first search covers all your runs in the store (`/tmp` by default).
The second selects up to ten matching logs from one service in one run.
dtel matches a Go regular expression against the full JSON record and
prints one match per line (NDJSON).

    {"attr":{},"body":"timeout","res":{"service.name":"checkout"},"service":"checkout","signal":"log","ts":"42","v":1}

Put options before the pattern and quote it for the shell. `dtel make`
searches for `make`. `dtel -- make` runs it. Use `--regexp` for patterns
that look like commands, flags or paths.

Which operations failed most often? Count spans with error status
by service and operation.

    dtel slice --signal span "$run" |
      jq -r 'select(.status == "ERROR") | [.service, .name] | @tsv' |
      sort | uniq -c | sort -rn

List the metrics seen in the last ten minutes across the store.

    dtel --signal metric --from 10m | jq -r '.name' | sort -u

See [22 jq pipelines](testdata/jq/JQ-REPORT.md) for more examples,
including percentiles, time windows and joins.

For CSV, give the top-level fields in column order.

    dtel csv --signal span --fields service,name,duration_ns "$run" > spans.csv

CSV preserves formula prefixes and embedded NUL bytes. Import untrusted
columns as text with formulas disabled. See the
[spreadsheet recipe](scripts/README.md#spreadsheet-export) and
[SQLite, PostgreSQL and Parquet exports](scripts/README.md#export-recipes).


Follow a run
------------

In another terminal, set `run` to the directory printed at startup.
The final report only becomes available when the run finishes.

    run=/tmp/59c1dc4652964ba8a90745b2a9871234
    dtel stats "$run"

`stats` prints a snapshot of the counts so far. Use `stats --follow`
for running totals or `slice --follow` to stream individual records.

    dtel stats --follow "$run"
    dtel slice --follow "$run"

Both include existing records and finish when the capture closes.
Outside a wrapped command, five idle minutes end the wait with status 2.
Use `--idle-timeout 0` for longer pauses. See
[live and incomplete runs](REFERENCE.md#live-and-incomplete-runs).


Hooks and markers
-----------------

To save counts while the tests run, create `.dtel/after-start` in your
project with this script.

    #!/bin/sh
    exec "$DTEL_BIN" stats --follow > "$DTEL_DIR/stats.ndjson"

Inside `integration.sh`, mark the start of checkout and pass its trace
context to the service at `CHECKOUT_URL`.

    parent=$("$DTEL_BIN" mark --traceparent checkout) || exit 1
    curl -H "traceparent: $parent" "$CHECKOUT_URL"

Enable hooks only for a project you trust. Hook files must be regular
executables. dtel rejects symlinks.

    chmod +x .dtel/after-start
    dtel --hooks .dtel --report-file hooks.json -- ./integration.sh

Each marker has its own JSON file. After the run, read the saved counts
and markers with `jq`.

    run=$(jq -er '.directory' hooks.json) || exit 1
    jq . "$run/stats.ndjson" "$run"/markers/*.json

See [hooks and environment](REFERENCE.md#hooks-and-environment) for
`pre-start`, `after-start` and `after-exit`.


Send a saved run
----------------

To replay a capture to ClickStack or another OTLP/HTTP collector,
retain the original protobuf requests. They can contain sensitive data.

    dtel --preserve-otlp --report-file replay.json -- ./integration.sh

`submit` requires a complete capture. Set `COLLECTOR_URL` to the collector's
base URL. For authentication, use HTTPS and supply
`OTEL_EXPORTER_OTLP_HEADERS` through your CI secrets.

    run=$(jq -er '.directory' replay.json) || exit 1
    dtel submit --endpoint "$COLLECTOR_URL" "$run"

If submission stops at batch 3, confirm that the collector accepted
no records from that batch before you resume there.

    dtel submit --endpoint "$COLLECTOR_URL" --from-batch 3 "$run"

Resending after a lost response or partial rejection can duplicate
records. See [replay and retries](REFERENCE.md#replay-and-retries).


Storage and configuration
-------------------------

Each capture or `write` creates a unique run directory under `/tmp` by
default. Use a local filesystem with advisory locking and hard links.
Set `DTEL_STORE` to keep a project's runs together.

    export DTEL_STORE="$PWD/runs"
    dtel -- ./integration.sh
    dtel --debug 'ERROR'

Command-line options override environment defaults. The wrapped command
and its hooks get the current run directory in `DTEL_DIR`. Without an
explicit file or run, dtel uses the first applicable source in each row.

| Command | Default input, in order |
| --- | --- |
| Search | `--store`, `DTEL_STORE`, `/tmp` |
| `slice`, `stats`, `csv` | `--store`, `DTEL_DIR`, `DTEL_STORE`, stdin |
| `report` | `--store`, `DTEL_DIR`, `DTEL_STORE`, `/tmp` |
| `write` | stdin |

Save matching logs from one run in a separate store.

    dtel write --store timeouts --signal log --regexp timeout "$run"
    dtel --store timeouts slice --limit 5

For a live or incomplete source, `write` keeps the available matches,
marks the copy incomplete and exits 2. A pipe carries only the rows.

`write` reads dtel NDJSON by default. To import OTLP JSON, supply one
export request per file.

    dtel write --format otlp-json logs.json

The [import example](scripts/README.md#import-an-otlp-json-request)
includes a sample log you can use without an instrumented application.
See [selecting inputs](REFERENCE.md#selecting-inputs) or run
`dtel --help` for all options.


Build and install
-----------------

In CI, [download and verify a release](scripts/README.md#download-a-release)
for your runner and put `dtel` on its `PATH`. The binary runs without Go
or a separate collector. Archives cover Linux and macOS on amd64 and
arm64, plus FreeBSD, OpenBSD and NetBSD on amd64.

With Go 1.26 or later, install a specific release by tag. Make sure
Go's binary directory is on your `PATH`.

    CGO_ENABLED=0 go install github.com/dimitriu/dtel@v0.1.3
    dtel --version

You can also use `@latest`, but it can take time for a new tag to appear
on the Go module proxy.

From a checkout, build the whole package in the repository root.

    CGO_ENABLED=0 go build -o dtel .
    ./dtel --version

See [local installation](REFERENCE.md#local-installation) to put the
binary on your `PATH`. From a checkout you can also
[run the tests](scripts/README.md#testing) and
[build all seven archives](scripts/README.md#release-archives).
