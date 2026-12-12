dtel — Disposable telemetry
===========================

Run integration tests in CI
---------------------------

    dtel --store artifacts/dtel -- ./integration.sh

Replace ./integration.sh with your usual test command. dtel captures
OpenTelemetry logs, spans and metrics while the tests run. When the
command exits, dtel finishes writing the capture and exits too.

In the same workspace, add a reporting step that runs even if the
tests fail. For example, search for errors and save span timings as CSV.

    export DTEL_STORE="$PWD/artifacts/dtel"
    dtel 'ERROR'
    dtel --sig span csv --fields svc,name,duration_ns > artifacts/spans.csv

Save the whole artifacts directory with the CI job. You can then
investigate a failure locally without rerunning the tests. Start each
job with a fresh store so searches cover just that job.

If the tests fail, dtel returns their exit status. If the tests pass
but capture fails, dtel returns 2. A search with no matches returns 0.
Reading an incomplete run can yield partial results and return 2.


What gets captured
------------------

dtel starts a local receiver before launching the test command. It sets
two environment variables for the test process. Services started by the
tests inherit them unless the test setup overrides the environment.

    OTEL_EXPORTER_OTLP_ENDPOINT    Local address chosen by dtel
    OTEL_EXPORTER_OTLP_PROTOCOL    http/protobuf

Your tests or the application under test must already use OpenTelemetry
with an OTLP exporter that honors these settings. If the tests call a
service that's already running, it keeps its own telemetry settings.

Console output still goes to stdout and stderr. If the capture is empty,
check that the exporter supports Protocol Buffers over HTTP and that
the SDK flushes pending telemetry before the process exits.


Search and export
-----------------

    dtel '(?i)error|timeout'
    dtel -f a.ndjson -f b.ndjson --sig log 'timeout'
    dtel slice --sig metric | jq -r '.name' | sort -u

A pattern on its own searches every run in the store. dtel matches
each NDJSON line against the pattern using Go regular expressions.
Use -- to run a command whose name could be mistaken for a pattern.

Use -f for a run directory or an NDJSON file, plain or Zstd-compressed.
Repeat -f to read several inputs in order, or use -f - for stdin.
Search, slice, csv and write exit when they've processed their input.
There's no background service to stop.


Try it without an application
-----------------------------

Write a single log entry, then search for it and export it as CSV.

    echo '{"v":1,"ts":"1","sig":"log","res":{},"attr":{},"body":"ERROR timeout"}' |
      dtel write --store sample
    dtel --store sample 'ERROR'
    dtel --store sample csv --fields sig,body


Options and storage
-------------------

Explicit command-line arguments override environment variables. Each
long option has a matching DTEL_ variable, so --limit 0 overrides
DTEL_LIMIT=10 and --debug=false overrides DTEL_DEBUG=true.

Use --store or DTEL_STORE to choose where runs go. The default is
$TMPDIR, or /tmp if it's unset or empty. Each capture or write creates
a new directory there and prints its full path to stderr. The wrapped
command gets that path in DTEL_DIR.

A search pattern overrides DTEL_REGEXP, and explicit inputs replace
the whole colon-separated DTEL_INPUT list. By default, slice and csv
read the current run, falling back to the configured store or stdin.
The write command defaults to stdin.

Run dtel --help for all filters and options.


Build and install
-----------------

Build the binary from the repository root with Go 1.26 or later.

    CGO_ENABLED=0 go build -o dtel .

For CI, build for the runner's OS and architecture and put the binary
on its PATH. The runner needs neither Go nor a separate collector.

For local use, install dtel in your home directory and add it to PATH.

    mkdir -p "$HOME/.local/bin"
    install -m 755 dtel "$HOME/.local/bin/dtel"
    export PATH="$HOME/.local/bin:$PATH"
