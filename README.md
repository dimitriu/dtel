dtel — Disposable telemetry
===========================

Capture OpenTelemetry logs, spans and metrics from your application,
then search them locally or pipe them into your usual tools.


Build and run
-------------

Build with Go 1.26 or later. To deploy dtel, copy the binary to a
machine with the same OS and architecture.

    CGO_ENABLED=0 go build -o dtel .
    export DTEL_STORE="$PWD/runs"

If your web service already exports OpenTelemetry data, put ./dtel --
before the command you use to start it in the foreground. Here's an
example with a service called webapp.

    ./dtel -- ./webapp

Open the app in a browser or send it requests from another terminal.
dtel captures telemetry for as long as the service runs. When you're
done, press Ctrl+C. Once the service exits, dtel finishes writing
the capture and exits too.

You can now search for errors or inspect the first ten records.

    ./dtel 'ERROR'
    ./dtel slice --limit 10

For scripts and test suites, capture ends when the process exits.
Search, slice, csv and write exit when they've processed their input.
There's no background service to stop.


What gets captured
------------------

Your application must already use OpenTelemetry and have an OTLP
exporter enabled. dtel starts a local receiver and tells the exporter
where to send telemetry by setting two variables for the application.

    OTEL_EXPORTER_OTLP_ENDPOINT    Local address chosen by dtel
    OTEL_EXPORTER_OTLP_PROTOCOL    http/protobuf

The exporter must honor these settings and support Protocol Buffers
over HTTP. Console output stays on stdout and stderr. If the capture
is empty, check that the SDK flushes pending telemetry before exit.


Try it without an application
-----------------------------

Write a single log entry, then search for it and export it as CSV.

    echo '{"v":1,"ts":"1","sig":"log","res":{},"attr":{},"body":"ERROR timeout"}' |
      ./dtel write --store sample
    ./dtel --store sample 'ERROR'
    ./dtel --store sample csv --fields sig,body


Search and export
-----------------

A pattern on its own searches every run in the store. dtel matches
each NDJSON line against the pattern using Go regular expressions.
Use -- to run a command whose name could be mistaken for a pattern.

    ./dtel '(?i)error|timeout'
    ./dtel -f a.ndjson -f b.ndjson --sig log 'timeout'
    ./dtel slice --sig metric | jq -r '.name' | sort -u

Use -f for a run directory or an NDJSON file, plain or Zstd-compressed.
Repeat -f to read several inputs in order, or use -f - for stdin.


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


CI
--

Save the whole run directory as an artifact, including manifest.json,
the indexes and the compressed signal files.

dtel preserves your command's exit status unless the command succeeds
and capture fails, in which case dtel returns 2. Reading an incomplete
run can yield partial results and return 2. A search with no matches
returns 0.

Run ./dtel --help for all filters and options.
