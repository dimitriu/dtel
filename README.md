dtel — Disposable telemetry
===========================

Run integration tests in CI
---------------------------

    dtel -- ./integration.sh

Put dtel before your usual test command. It captures OpenTelemetry logs,
spans and metrics while the tests run. When the command exits, dtel
finishes writing the capture, prints a short report to stderr and exits.
Use -- before a command, even a single word. dtel make searches for
"make" while dtel -- make runs it.

    dtel: /tmp/59c1dc4652964ba8a90745b2a9871234
    dtel: exit=0 elapsed=2.341s logs=1482 spans=328 metrics=46 rejected=0

In a reporting step on the same runner, search for errors and save span
timings as CSV. Have the step run even when the tests fail.

    dtel 'ERROR'
    dtel --signal span | dtel csv --fields service,name,duration_ns - > spans.csv

By default, searches cover your dtel runs in /tmp. On a shared runner,
use -f with the printed path to select one run. Save that directory and
spans.csv as CI artifacts so you can investigate failures locally.

For a scriptable handoff, ask dtel to copy the run's report.json to a
new file. Use a fresh path for each job. dtel never overwrites it.

    dtel --report-file job.json -- ./integration.sh

In the reporting step, use the directory from that file. The report
records the test exit code and capture status separately.

    run=$(jq -er '.directory' job.json)
    dtel report "$run"
    dtel -f "$run" 'ERROR'
    dtel compact "$run"

dtel preserves a failing command's exit status. Otherwise, a signal
that interrupts dtel's own work returns 128 plus the signal number
(143 for SIGTERM). A capture, hook or report error returns 2.

A search with no matches returns 0. Reading an incomplete run can
yield partial results and return 2. Check the pipeline status in CI.


What gets captured
------------------

Your tests or the application under test must already export telemetry
using OTLP over HTTP with Protocol Buffers. dtel starts a local receiver
and sets the following OTLP variables for the test command.

    OTEL_EXPORTER_OTLP_ENDPOINT    Local address chosen by dtel
    OTEL_EXPORTER_OTLP_PROTOCOL    http/protobuf

dtel clears inherited OTLP endpoints, protocol overrides and credentials.
It leaves SDK enablement and exporter selection to your application.
Services started by the tests can inherit these settings. If your app
uses different names, map them in integration.sh before starting it.

    export APP_OTLP_URL="$OTEL_EXPORTER_OTLP_ENDPOINT"
    export APP_OTLP_PROTOCOL="$OTEL_EXPORTER_OTLP_PROTOCOL"

A service that's already running keeps its own settings. Console output
stays on stdout and stderr. If the capture is empty, check that the SDK
uses the local endpoint and flushes before the process exits.

A rejected export leaves the capture incomplete, even if a retry succeeds.
This includes a POST to the wrong path or a wrong method on a signal
path. An empty GET to / for a health check leaves the capture alone.

Each request must fit all limits. The body can be up to 4 MiB before
and after decompression. dtel accepts up to 50,000 records, 200,000
messages including nested objects, 200,000 repeated scalar values and
64 levels of nesting. Normalized rows can use up to 8 MiB each and
16 MiB in total. The same limits apply to OTLP JSON imports.

Without a controlling terminal, dtel forwards INT, TERM, HUP and QUIT
to the command's process group. The group has five seconds to finish,
even if the main command exits sooner. A second signal forces a stop.
dtel honors an inherited ignored HUP. With a terminal, the command stays
in the same group and receives Ctrl+C and Ctrl+\ directly, even with
redirected stdin. dtel forwards TERM and HUP to the command.

Each capture starts one short-lived copy of dtel to watch the wrapper.
If the wrapper is killed, the watcher stops the active command and hooks
and marks an unsealed run incomplete. A forced kill can leave no report.


Search and export
-----------------

Find errors, then narrow the search by service, signal or trace.
Use a comma-separated list such as --signal log,span to combine signals.

    dtel '(?i)error|timeout'
    dtel --service checkout --signal log --limit 10 'timeout'
    dtel --trace abcdef0123456789abcdef0123456789

dtel matches a Go regular expression against each NDJSON line. Quotes
protect the pattern from the shell. Use --regexp for a pattern that
looks like a command or path, for example dtel --regexp '/checkout'.

List the metrics seen in the last ten minutes or inspect a fixed window
across saved runs. The start is inclusive and the end exclusive.

    dtel --signal metric --from 10m | jq -r '.name' | sort -u
    dtel --from 2026-12-12T10:00:00Z --to 2026-12-12T10:05:00Z --signal span

Use the path from the capture report to inspect one run. Repeat -f to
search several inputs in order, or use -f - to read from stdin.

    dtel -f /tmp/59c1dc4652964ba8a90745b2a9871234 slice --limit 10
    dtel --run-id 59c1dc4652964ba8a90745b2a9871234 'ERROR'
    dtel -f first.ndjson -f second.ndjson.zst 'timeout'
    dtel --signal log | dtel -f - 'timeout'


Follow a run
------------

Use the directory printed at startup to follow records as dtel writes
them. Both commands finish when the run closes. A frame from any signal
resets the idle timer, even with --signal. The default timeout is five
minutes outside a wrapped run and disabled inside one. A timeout returns
2. Use --idle-timeout 0 to wait through longer pauses.

    dtel slice --follow "$run"
    dtel compact --follow "$run"

To save progress automatically, make .dtel/after-start executable with
the following contents.

    #!/bin/sh
    exec "$DTEL_BIN" compact --follow > "$DTEL_DIR/summary.ndjson"

Enable hooks only for a project you trust.

    chmod +x .dtel/after-start
    dtel --hooks .dtel -- ./integration.sh

If pre-start fails, times out or is interrupted, dtel skips the command
and records a null exit_code. Otherwise, after-start runs alongside the
command. When the command exits, dtel runs after-exit with DTEL_EXIT_CODE,
drains the receiver and closes the capture. It then waits for after-start
to finish. Each hook wait defaults to five seconds. The receiver has its
own five-second shutdown window. Use dtel report after dtel exits.

The command and hooks receive DTEL_BIN, DTEL_DIR, DTEL_ID, DTEL_DEBUG
and the local DTEL_ENDPOINT. dtel passes a configured DTEL_STORE as an
absolute path. Nested runs also receive DTEL_PARENT_ID. dtel clears
inherited input, filter and command options, including DTEL_SUBMIT_ENDPOINT,
so a hook starts with the current run's settings.

Inside a test script, mark a step and pass its trace context to a request.
Each marker gets a separate JSON file under "$DTEL_DIR/markers". Read
them after the run with jq, for example `jq . "$run"/markers/*.json`.

    parent=$("$DTEL_BIN" mark --traceparent checkout)
    curl -H "traceparent: $parent" "$CHECKOUT_URL"


Send a saved run
----------------

To replay a run to ClickStack or another OTLP/HTTP collector, retain
the protobuf requests during capture. They may contain sensitive data.

    dtel --preserve-otlp --report-file replay.json -- ./integration.sh

Set the collector's base URL and supply OTEL_EXPORTER_OTLP_HEADERS through
your CI secrets if required. Only submit sends the saved requests.

    run=$(jq -er '.directory' replay.json)
    dtel submit --endpoint "$CLICKSTACK_ENDPOINT" "$run"

Submission stops on the first failure. Repeating it can duplicate records.
CSV represents missing, null and empty values as quoted empty strings.
For SQLite, PostgreSQL and Parquet examples, see [Export recipes](scripts/README.md).


Try it
------

Import one OTLP JSON request, then search the log and export it as CSV.

    dtel write --format otlp-json <<'EOF'
    {
      "resourceLogs": [{
        "resource": {
          "attributes": [
            {"key": "service.name", "value": {"stringValue": "checkout"}}
          ]
        },
        "scopeLogs": [{
          "logRecords": [{
            "timeUnixNano": "1797076800000000000",
            "severityText": "ERROR",
            "body": {"stringValue": "Payment timeout"}
          }]
        }]
      }]
    }
    EOF

    dtel --service checkout 'Payment timeout'
    dtel --service checkout | dtel csv --fields signal,service,body -

By default, write reads dtel NDJSON. With --format otlp-json it reads
one logs, traces or metrics request per input, up to 4 MiB.


Options and storage
-------------------

Each capture or write creates a unique directory in /tmp and prints its
path to stderr. The wrapped command receives that path in DTEL_DIR.
Set DTEL_STORE to keep a job's runs together. Add --debug to see which
inputs dtel reads.

    export DTEL_STORE="$PWD/runs"
    dtel -- ./integration.sh
    dtel --debug 'ERROR'

Use --store to select a different directory for one command. For example,
save matching records in a separate archive and read them back.

    dtel --signal log 'timeout' | dtel write --store timeouts -
    dtel --store timeouts slice --limit 5

Command-line options override environment defaults. For example,
--signal overrides DTEL_SIGNAL and --service overrides DTEL_SERVICE.
The default for submit --endpoint is DTEL_SUBMIT_ENDPOINT. Help and
version are command-line only. Run dtel --help for the complete list.


Build and install
-----------------

With Go 1.26 or later, install the latest published version directly.

    CGO_ENABLED=0 go install github.com/dimitriu/dtel@latest

To run from a checkout, build the whole package from the repository root.

    go run . --help

To build a standalone binary, run

    CGO_ENABLED=0 go build -o dtel .

To build the seven release archives and check them, run

    sh scripts/release.sh dev

The archives and SHA256SUMS land in dist/dev. The script checks the OS,
architecture and CGO setting of every binary and runs the smoke test on
the matching host. To repeat the checks without rebuilding, run

    sh scripts/verify.sh dev

See [Testing](scripts/README.md#testing) for the Go suite and how to
run each archive's smoke test on its target system.

For CI, build for the runner's OS and architecture and put the binary
on its PATH. The runner needs neither Go nor a separate collector.

For local use, install dtel in your home directory and add it to PATH.

    mkdir -p "$HOME/.local/bin"
    install -m 755 dtel "$HOME/.local/bin/dtel"
    export PATH="$HOME/.local/bin:$PATH"
