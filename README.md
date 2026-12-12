# dtel — Disposable telemetry

Capture OpenTelemetry logs, spans and metrics for one command. The receiver
stops when the command exits. The files remain available for offline analysis.

## Build and run

Build with Go 1.26 or later. Deploy the single binary to a matching OS and architecture.

```sh
CGO_ENABLED=0 go build -o dtel .
export DTEL_STORE="$PWD/runs"
./dtel -- ./integration.sh
./dtel 'ERROR'
./dtel slice --limit 10
```

Replace `./integration.sh` with a command that exports **OTLP/HTTP protobuf**.
dtel sets `OTEL_EXPORTER_OTLP_ENDPOINT` to a local listener and
`OTEL_EXPORTER_OTLP_PROTOCOL` to `http/protobuf` in the child process.
If the run is empty, check that the SDK honors these settings and flushes
before exit. Console output stays on the application's standard streams.

## Try it without an application

```sh
echo '{"v":1,"ts":"1","sig":"log","res":{},"attr":{},"body":"ERROR timeout"}' |
  ./dtel write --store sample
./dtel --store sample 'ERROR'
```

## Options and storage

**Explicit command-line arguments override environment variables.** Each long
option has a `DTEL_` variable with its name in uppercase. For example,
`--limit 0` overrides `DTEL_LIMIT=10` and `--debug=false` overrides `DTEL_DEBUG=true`.

`--store` and `DTEL_STORE` select the archive root. The default is `$TMPDIR`
or `/tmp` if unset or empty. Capture and `write` create a unique
`<store>/<run-id>` and print its absolute path to stderr. The wrapped program
receives that path in `DTEL_DIR`.

## Search and export

```sh
./dtel '(?i)error|timeout'                         # Search the store
./dtel --store sample csv --fields sig,body       # Override DTEL_STORE
./dtel -f a.ndjson -f b.ndjson --sig log 'timeout'
./dtel slice --sig metric | jq -r '.name' | sort -u
```

A bare pattern overrides `DTEL_REGEXP` and matches each NDJSON line using
Go regular expressions. Use `--` to run a program whose name could be a pattern.

Repeat `-f` (`--input`) for run directories, NDJSON or Zstd files. Explicit
inputs replace the entire colon-separated `DTEL_INPUT` list. Use `-f -` for stdin.
Without an input, `slice` and `csv` read the current run, then fall back to
a configured store or stdin. `write` defaults to stdin.

## CI

Save the entire run directory as an artifact, including `manifest.json`,
indexes and compressed signal files. dtel preserves a failing command's
exit status. Capture errors after a successful command return `2`.
Incomplete runs can yield partial rows and return `2`. No matches return `0`.

Run `./dtel --help` for all filters and options.
