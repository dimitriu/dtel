dtel — Disposable telemetry
===========================

Run integration tests in CI
---------------------------

    dtel -- ./integration.sh

Put dtel before your usual test command to capture the OpenTelemetry
logs, spans and metrics your tests export. When the command exits,
dtel finishes the capture, prints a short report to stderr and exits.

    dtel: /tmp/59c1dc4652964ba8a90745b2a9871234
    dtel: exit=0 elapsed=2.341s logs=1482 spans=328 metrics=46 rejected=0

Use -- to run a command. dtel -- make runs make, while dtel make
searches for "make" across your runs in /tmp. Put options before the
pattern and quote it. Outside built-in commands, dtel treats two or
more arguments as a program and its arguments.

    dtel 'ERROR'

In CI, keep each job's results separate. Add --report-file to the test
step and give it a fresh path on a filesystem that supports hard links.
dtel never overwrites an existing file.

    dtel --report-file job.json -- ./integration.sh

Run the reporting step on the same runner, even when the tests fail.
Read the capture directory from job.json to select just that run.

    run=$(jq -er '.directory' job.json)
    dtel report "$run"
    dtel stats "$run"
    dtel -f "$run" 'ERROR'
    dtel csv --signal span --fields service,name,duration_ns "$run" > spans.csv

Save the capture directory and spans.csv as CI artifacts. The report
records the command's exit_code and the capture outcome separately.
If dtel receives a signal before publishing the report, interrupted_by
holds its number. A failed hook or watcher sets hook_failed or
supervision_failed even if capture succeeded.

Run stats on any selection for counts (logs, spans, span_errors, metrics)
and state (running, complete or incomplete). first_ts and last_ts are
Unix nanoseconds as strings, or null for an empty selection.

Since v0.1.2, use dtel stats in place of dtel compact in scripts and
hooks. To search for either word, use --regexp stats or --regexp compact.

dtel preserves a failing command's exit status. Otherwise, a signal
that interrupts dtel's own work returns 128 plus the signal number
(143 for SIGTERM). A capture, hook, watcher or report error returns 2.

A search with no matches returns 0. A live run returns its published
rows so far and stats reports "running". A failed or abandoned capture
can still yield rows, but stats reports "incomplete" and dtel exits 2.
When write reads a live run directory, it keeps the published rows,
marks the copy incomplete and exits 2. Wait for the source to finish
before copying it. A read error stops the scan. Use --signal to read
intact signals separately. Check pipeline status in CI.


What gets captured
------------------

Your tests or the application under test must already export telemetry
using OTLP over HTTP with Protocol Buffers. dtel starts a local receiver
and sets the following OTLP variables for the test command.

    OTEL_EXPORTER_OTLP_ENDPOINT    Local address chosen by dtel
    OTEL_EXPORTER_OTLP_PROTOCOL    http/protobuf

dtel clears inherited OTLP endpoints, protocol and compression overrides,
and credentials. Your application still chooses which exporters to enable.
Services started by the tests can inherit these settings. If your app
uses different names, map them in integration.sh before starting it.

    export APP_OTLP_URL="$OTEL_EXPORTER_OTLP_ENDPOINT"
    export APP_OTLP_PROTOCOL="$OTEL_EXPORTER_OTLP_PROTOCOL"

A service that's already running keeps its own settings. Console output
stays on stdout and stderr. If the capture is empty, check that the SDK
uses the local endpoint and flushes before the process exits.

Each of the four receiver slots stays occupied from the first body
read through publication. If no slot opens within two seconds, the
receiver returns HTTP 503. A rejected export leaves the capture
incomplete, even if a retry succeeds. Check stderr
for the first rejection's path, HTTP status and reason. The count excludes
empty GET, HEAD and OPTIONS probes without a protobuf content type and
requests the HTTP server rejects before they reach the receiver. If
shutdown times out, the count only covers rejections recorded so far.

The body must fit in 4 MiB before and after decompression. Larger
bodies receive HTTP 413. dtel accepts up to 50,000 records, 200,000
messages including nested objects, 200,000 repeated scalar values and
64 levels of nesting. Normalized rows can use up to 8 MiB each and
16 MiB in total. The same limits apply to OTLP JSON imports.
Record timestamps must fit signed 64-bit Unix nanoseconds. OTLP spans
require a nonzero 16-byte trace ID and a nonzero 8-byte span ID.
Optional IDs use the same sizes. dtel omits empty or all-zero optional
IDs from searchable rows. A malformed record, including
an invalid UTF-8 string or a metric without data, fails the whole batch.

Searchable rows omit span events and links, trace state, log and span
flags, drop counts and some schema, scope and metric metadata. Metric
points keep their flags. Use --preserve-otlp to keep the original
exports for replay, including exception events.
See [row formats](scripts/README.md#row-formats) for value conversions.

Without a controlling terminal, dtel forwards INT, TERM, HUP and QUIT
to the command's process group. The group has five seconds to finish,
even if the main command exits sooner. A second signal forces a stop.
dtel respects inherited settings that ignore INT or HUP. It always
handles TERM and QUIT. The child can receive the default dispositions
for TERM and PIPE even if the invoking shell ignored them.

With a terminal, the command receives Ctrl+C and Ctrl+\ directly.
dtel gives it five seconds to exit before forwarding INT or QUIT
to a still-running command, then waits five more seconds before forcing
a stop. TERM and HUP go directly to the command. With a terminal, dtel
only signals the direct child to avoid signalling the invoking shell.
Commands and hooks must clean up their own background jobs before exit.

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

To choose CSV columns, pass their names in order. Missing, null and empty
values become quoted empty strings. CSV preserves formula prefixes
and embedded NUL bytes. Import untrusted columns as text with formulas
disabled. See the [spreadsheet recipe](scripts/README.md#spreadsheet-export).

    dtel --signal log 'timeout' | dtel csv --fields ts,service,body -

To see which operations failed most often, group the failed spans
by service and operation in the shell.

    dtel slice --signal span "$run" |
      jq -r 'select(.status == "ERROR") | [.service, .name] | @tsv' |
      sort | uniq -c | sort -rn

See the [export recipes](scripts/README.md#export-recipes) for SQLite,
PostgreSQL and Parquet.


Follow a run
------------

Set run to the directory printed at startup. Use slice to follow new
records or stats to watch the counts. Both finish when the run closes.
Inside a wrapped command or hook, slice, stats, csv and report default
to the current run. Use stats for a snapshot. The final report becomes
available after the hooks finish. An explicit --store selects the store.

    dtel slice --follow "$run"
    dtel stats --follow "$run"

On interruption, stats emits a final line with state "incomplete".
An interrupted write saves the rows received so far and marks its
report incomplete. If a standalone command is stuck on a pipe,
dtel allows one second for cleanup. A second signal ends the wait.

Outside a wrapped run, five idle minutes end the command with status 2.
A frame from any signal resets the timer, even with --signal. Use
--idle-timeout 0 to wait through longer pauses. Inside a wrapped run,
the timer is off by default.

To save progress automatically, make .dtel/after-start executable with
the following contents.

    #!/bin/sh
    exec "$DTEL_BIN" stats --follow > "$DTEL_DIR/stats.ndjson"

Enable hooks only for a project you trust. Use regular executable
files for hooks. dtel rejects symlinks.

    chmod +x .dtel/after-start
    dtel --hooks .dtel -- ./integration.sh

dtel runs pre-start before the command. If the hook fails, times out or
is interrupted, dtel skips the command and records a null exit_code.
The after-start hook runs alongside the command. When the command exits,
dtel runs after-exit with DTEL_EXIT_CODE, drains the receiver and closes
the capture. It then waits for after-start to finish.

When the first signal arrives during after-exit, dtel forwards it to
the hook. With a controlling terminal, it lets after-exit finish on
INT or QUIT so a late Ctrl+C can still leave a complete report.

Each hook wait defaults to five seconds. Use --hook-timeout to change it.
The receiver has its own five-second shutdown window. A signal during
that window lets after-start finish. If the first signal arrives during
the final wait, dtel forwards it to the hook's process group. A second
signal forces the hook to stop. Read the report after dtel exits.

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

Use a base URL without credentials, query or fragment. dtel sends
uncompressed batches in order and expects HTTP 200. For HTTP 408,
429, 502, 503 or 504 it retries up to twice within a 15-second budget
per batch. If Retry-After exceeds the remaining time, dtel stops.

If batch 3 failed before the collector accepted it, resume there.

    dtel submit --endpoint "$CLICKSTACK_ENDPOINT" --from-batch 3 "$run"

Batch numbers start at 1. The environment default is DTEL_FROM_BATCH.
dtel verifies the full replay file before sending. A partial rejection or
a lost response stops submission. Check what the collector accepted
before resending that batch to avoid duplicates.


Options and storage
-------------------

Each capture or write creates a unique directory in /tmp and prints its
path to stderr. The wrapped command receives that path in DTEL_DIR.
Use a local filesystem with advisory locking. Each writer locks only
its run directory. Readers check the lock without waiting.
Set DTEL_STORE to keep a job's runs together. Add --debug to see which
inputs dtel reads.

    export DTEL_STORE="$PWD/runs"
    dtel -- ./integration.sh
    dtel --debug 'ERROR'

By default, write reads one dtel JSON object per line. Blank lines
are errors. Use --store to save matching records in a separate directory
and read them back.

    dtel --signal log 'timeout' | dtel write --store timeouts -
    dtel --store timeouts slice --limit 5

To import logs, traces or metrics saved as OTLP JSON, pass one export
request per file.

    dtel write --format otlp-json logs.json

The [import example](scripts/README.md#import-an-otlp-json-request) includes
a sample log you can use without an instrumented application.

Command-line options override environment defaults. For example,
--signal overrides DTEL_SIGNAL and --service overrides DTEL_SERVICE.
The default for submit --endpoint is DTEL_SUBMIT_ENDPOINT. Help and
version are command-line only. Run dtel --help for the complete list.


Build and install
-----------------

With Go 1.26 or later, install the latest published version directly.

    CGO_ENABLED=0 go install github.com/dimitriu/dtel@latest

From a checkout, run or build the whole package in the repository root.

    go run . --help
    CGO_ENABLED=0 go build -o dtel .

For local use, install the binary in your home directory and add
$HOME/.local/bin to your PATH.

    mkdir -p "$HOME/.local/bin"
    install -m 755 dtel "$HOME/.local/bin/dtel"
    export PATH="$HOME/.local/bin:$PATH"

For CI, [download and verify a release](scripts/README.md#download-a-release)
for the runner's OS and architecture and put dtel on its PATH. The runner
needs neither Go nor a separate collector.

See [Testing](scripts/README.md#testing) and
[Release archives](scripts/README.md#release-archives) to run the suite
or build and verify all seven targets.
