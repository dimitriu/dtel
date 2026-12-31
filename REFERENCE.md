dtel reference
==============

See the [README](README.md) for a CI example and run `dtel --help` for the
full list of options.

Concepts
--------

| Term | Meaning |
| --- | --- |
| run | One execution of a wrapped command, or one `write`. Its data lives in a run directory named by a 32-digit hexadecimal ID. |
| run directory | The directory holding one run: NDJSON row files, `report.json`, and optional side files such as markers, hook output and preserved OTLP requests. |
| store | A directory of run directories. The default is `/tmp`; set `--store` or `DTEL_STORE` to keep a project's runs together. |
| signal | One of `log`, `span` or `metric` - the three OpenTelemetry signal kinds dtel captures. |
| row | One NDJSON line: a single log record, span or metric data point, normalized for search. See [row formats](scripts/README.md#row-formats). |
| report | The `report.json` of a run: the wrapped command's exit code, the capture state and the counts. `dtel report` prints it. |
| capture state | `running` (a writer is active), `complete` (finished cleanly) or `incomplete` (failed, interrupted or abandoned). An incomplete run can still yield rows. |
| marker | A named boundary recorded inside a run with `dtel mark`, optionally printed as a `traceparent` header for a downstream request. |
| replay | Sending a run's preserved OTLP requests to a collector with `dtel submit`. Requires `--preserve-otlp` at capture time. |
| frame | One published batch of rows in a run directory. Followers (`--follow`) wait for new frames. |

Reports and exit status
-----------------------

A capture or `write` saves `report.json` in the run directory. Use
`--report-file PATH` for a second copy, for example in a CI workspace.
Each destination needs a filesystem that supports hard links. dtel
publishes the finished JSON document without overwriting an existing file.

    dtel report "$run" | jq '{exit_code, capture, rejected_requests}'

`report` reads the saved result of each run. `stats` counts the rows that
match your current selection. A failed test can have a complete capture,
and a successful test can have an incomplete one.

| Report field | Meaning |
| --- | --- |
| `directory`, `id` | Absolute run path and its 32-digit hexadecimal ID |
| `parent_id` | Enclosing run, when present |
| `exit_code` | Wrapped command's status, or `null` for `write` or a command that never started |
| `capture` | `complete` or `incomplete` |
| `logs`, `spans`, `metrics` | Published log records, spans and metric data points |
| `rejected_requests` | Requests rejected by the receiver |
| `interrupted_by` | Signal number if dtel recorded an interruption before finishing the report |
| `hook_failed`, `supervision_failed` | Present and true when a hook or process supervision failed |

A failing command's status takes precedence. If a signal kills the
command, the status is 128 plus its number. Otherwise an interruption
of dtel itself returns 128 plus the signal number, such as 143 for TERM.
Other dtel errors return 2. A successful search returns 0 even with no
matches. In CI, check every command in a pipeline. In Bash, use
`set -o pipefail` to surface failures before the final command.

Selecting inputs
----------------

Use `--` to run a program unambiguously. Without it, built-in commands
take precedence. A path starting with `/`, `./` or `../`, or a program
name followed by arguments, also starts a program. Put search options
before the pattern. Use `--regexp` for a pattern that looks like a
command, flag or path.

    dtel --regexp '/checkout'
    dtel --regexp stats
    dtel --signal log | dtel -f - 'timeout'
    dtel -f first.ndjson -f second.ndjson.zst 'timeout'
    dtel --run-id 59c1dc4652964ba8a90745b2a9871234 'ERROR'

In scripts and hooks written before v0.1.2, replace `dtel compact` with
`dtel stats`. To search for either word, use `--regexp`.

Repeat `-f` to read inputs in order. Use `-f -` for stdin. Choose
`--run-id` to select one run by ID in the store. Only `write` accepts
both an explicit store and an input path, since its store is the
destination. In `/tmp`, discovery considers only run directories owned
by you with a valid ID. A custom store can also include loose
`.ndjson` and `.ndjson.zst` files. When scanning a store, `report`
selects directories with a final report. Each writer locks only its
own run directory. Snapshot readers check the lock without waiting.

Combine filters to narrow a selection. Use `--signal log,span` to
include both signals. Service names match exactly. Supply all 32
hexadecimal digits of a trace ID. Time bounds accept RFC 3339
timestamps or durations before now. The start is inclusive and the end
exclusive.

    dtel --trace abcdef0123456789abcdef0123456789
    dtel --from 2026-12-12T10:00:00Z --to 2026-12-12T10:05:00Z --signal span

A run is scanned in log, span, then metric order. `--limit` counts matches
across all inputs. A limit of zero reads every match.

For `write`, supply one dtel JSON object per line. Blank lines are
errors. For CSV output, missing, null and empty fields all become
quoted empty strings.

Configuration options map to uppercase environment variables with the
`DTEL_` prefix and underscores in place of hyphens, so `--service`
overrides `DTEL_SERVICE`; use `--debug=false` to override
`DTEL_DEBUG=true`. See `dtel --help` for the full mapping, including
`DTEL_SUBMIT_ENDPOINT`, `DTEL_INPUT` and `DTEL_REGEXP`. Help, version and
notices are command-line only.

SQL queries and assertions
--------------------------

Use `dtel sql query` to read one sealed run and `dtel sql assert` to check a
query result. An assert mismatch exits 1. SQL usage, query and output errors
exit 2.

    dtel sql query -e 'SELECT row_order, sev FROM logs ORDER BY row_order' RUN
    dtel sql assert --nonempty --require logs -e 'SELECT row_order FROM logs' RUN

The first argument `sql` is always reserved for SQL dispatch. Use
`dtel --regexp sql` to search for that pattern, or `dtel -- sql ARG ...` to
execute a program named `sql`.

Embedded notices
----------------

    dtel --notices

The sole-argument form writes the complete embedded license and notice text to
stdout. A returned error or short write exits 2. Other argument forms do not
invoke this fast path. Each binary carries the deterministic seven-target
union; release archives have no separate notice file.

Live and incomplete runs
------------------------

`stats` reports `logs`, `spans`, `span_errors` and `metrics`. An error span
has status `ERROR`. The earliest and latest matching timestamps,
`first_ts` and `last_ts`, are Unix nanoseconds encoded as decimal strings.
Both are `null` for an empty selection.

| State | What a snapshot includes |
| --- | --- |
| `running` | Rows published so far by an active writer |
| `complete` | Matching rows from a finished capture or a successfully read stream |
| `incomplete` | Available rows from a failed or abandoned capture, or a scan that failed |

Search, `slice`, `csv` and `stats` can read an active run successfully.
An incomplete run can still yield rows, but dtel returns 2. A scan
continues past an incomplete run to other inputs. A read error stops it.
Use `--signal` to read intact signals separately.

When `write` reads a live run directory, it keeps the published rows,
marks the copy incomplete and exits 2. Wait for the source to finish
before copying. A pipe carries only rows, so `write -` can finish
successfully even when the upstream scan failed.

`slice --follow` and `stats --follow` need one run directory. A newly
published frame from any signal resets the idle timer, even when
`--signal` excludes that signal. The default is five minutes outside
a wrapped run and no timeout inside one. An idle timeout returns 2.
Use `--idle-timeout 0` to disable the timer. A positive `--limit` lets
a follower stop as soon as it has enough matches.

Receiver limits
---------------

The receiver accepts HTTP POST requests with `application/x-protobuf`
on `/v1/logs`, `/v1/traces` and `/v1/metrics`. It accepts uncompressed and
gzip bodies. Four requests can be active at once, from reading the body
through publishing the rows. If no slot opens within two seconds, the
receiver returns HTTP 503.

A rejected export leaves the capture incomplete even if a retry succeeds.
Check stderr for the first rejection's path, HTTP status and reason.
The count excludes empty GET, HEAD and OPTIONS probes without a protobuf
content type and requests rejected before reaching the receiver. If
shutdown times out, the count only covers rejections recorded so far.

These limits apply per export request, including OTLP JSON imports.

| Resource | Limit |
| --- | --- |
| Request body | 4 MiB before and after decompression |
| Records | 50,000 |
| Messages, including nested objects | 200,000 |
| Repeated scalar values | 200,000 |
| Message nesting | 64 levels |
| Normalized rows | 8 MiB each, 16 MiB total |

An oversized HTTP body receives 413. A malformed record, such as a
metric without data or an invalid UTF-8 protobuf string, fails the whole
batch. Row timestamps must fit signed 64-bit Unix nanoseconds.

OTLP spans require a nonzero 16-byte trace ID and a nonzero 8-byte span
ID. Optional IDs use the same sizes. dtel omits empty or all-zero
optional IDs from searchable rows.

Rows omit span events and links, trace state, log and span flags, drop
counts and some schema, scope and metric metadata. Metric points retain
their flags. See [row formats](scripts/README.md#row-formats) for
timestamp and value conversions.

Hooks and environment
---------------------

With `--hooks DIR`, dtel runs the following executable files if present.
Use a trusted directory. dtel rejects symlinks and sends both output
streams from hooks to stderr.

1. `pre-start` runs after the receiver starts. If the hook fails, times
   out or is interrupted, dtel skips the command and records a null
   `exit_code`.
2. `after-start` runs alongside the command. It can follow the capture
   for the entire run.
3. `after-exit` runs after the command exits and receives `DTEL_EXIT_CODE`.
   dtel then stops accepting exports, drains active requests, closes
   the capture and waits for `after-start` to finish.

Use `dtel stats` inside a hook for a snapshot. Waiting for the final
report inside a hook can stall the run. Read it after dtel exits.

Each hook wait defaults to five seconds. For `after-start`, the clock
begins at the final wait. Use `--hook-timeout` to change this interval.
The receiver has its own five-second shutdown window.

The command and hooks receive the executable path in `DTEL_BIN`, the run
directory and ID in `DTEL_DIR` and `DTEL_ID`, and the local receiver URL
in `DTEL_ENDPOINT`. They inherit `DTEL_DEBUG`. A configured `DTEL_STORE`
becomes an absolute path. Nested runs also receive `DTEL_PARENT_ID`.
dtel clears inherited input, filter and command options, including
`DTEL_SUBMIT_ENDPOINT`, so hooks start with the current run's settings.

Signals and shutdown
--------------------

dtel respects inherited settings that ignore INT or HUP. It always
handles TERM and QUIT while supervising a command. The command can
receive the default dispositions for TERM, QUIT and PIPE even when
the invoking shell ignored them.

* Without a controlling terminal, dtel forwards INT, TERM, HUP and QUIT
  to the command's process group. The group has five seconds to finish
  even if the command exits sooner. A second signal forces a stop.
* With a controlling terminal, the foreground command receives `Ctrl+C`
  and `Ctrl+\` directly. dtel waits five seconds before forwarding INT
  or QUIT to a surviving command, then waits five more seconds before
  forcing a stop. It forwards TERM and HUP immediately. dtel signals
  only the direct child to avoid signalling the invoking shell.

A first signal during `after-exit` goes to the hook's process group.
With a controlling terminal, dtel lets that hook finish on INT or QUIT
within its deadline. A first signal during receiver shutdown lets
`after-start` finish. If it arrives during the final wait instead, dtel
forwards it to the hook's process group. A second signal forces a stop.

A short-lived copy of dtel watches the wrapper. If the wrapper is killed,
the watcher stops the active command and hooks and marks an unfinished
capture incomplete. A forced kill can leave no report. Commands and
hooks must clean up their own background jobs.

On interruption, `stats --follow` attempts to print a final line with
state `incomplete`. An interrupted `write` saves the rows received so far
and marks its report incomplete. A standalone command has one second to
finish cleanup, even when blocked on a pipe. A second signal ends the wait.

Replay and retries
------------------

`submit` requires a complete capture made with `--preserve-otlp`. dtel
checks the SHA-256 digest of the entire replay file before sending,
even when resuming. It retains uncompressed protobuf bodies and their
routes. Supply fresh headers in `OTEL_EXPORTER_OTLP_HEADERS` as
comma-separated `name=value` pairs. Percent-encode commas in values.

Use an HTTP or HTTPS base URL without credentials, query or fragment.
dtel appends the signal path, sends uncompressed batches in order and
expects HTTP 200. It does not follow redirects.

For HTTP 408, 429, 502, 503 or 504, dtel retries up to twice within a
15-second budget per batch. If `Retry-After` would exhaust the remaining
time, submission stops. A partial rejection or lost response also stops
submission. Check which records the collector accepted before resending
a batch. `--from-batch` counts from 1 and overrides `DTEL_FROM_BATCH`.

Local installation
------------------

From a source checkout, build the combined root to a private explicit path.
This does not overwrite an existing `./dtel`. After
[building or extracting the binary](README.md#build-and-install),
install it for your user and check the version.

    candidate=$(mktemp -d)
    CGO_ENABLED=0 go build -o "$candidate/dtel" .
    "$candidate/dtel" --help
    mkdir -p "$HOME/.local/bin"
    install -m 755 "$candidate/dtel" "$HOME/.local/bin/dtel"
    export PATH="$HOME/.local/bin:$PATH"
    dtel --version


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
[receiver limits](#receiver-limits).


Troubleshooting
---------------

| Symptom | Likely cause | What to do |
| --- | --- | --- |
| Counts are zero | The application does not export OTLP/HTTP with Protocol Buffers, or it overrides the endpoint dtel sets | See [what gets captured](#what-gets-captured); check the exporter settings and that services started by the test inherit the environment |
| `capture` is `incomplete` | A request was rejected, dtel or the command was interrupted, or the run was abandoned | Check stderr for the first rejection; the report's `rejected_requests` counts them. Rows published so far remain readable |
| `rejected_requests` > 0 | A receiver limit was hit (body size, concurrency, records per request) | See [receiver limits](#receiver-limits); a rejected export leaves the capture incomplete even when a retry succeeds |
| Late rows are missing | Services exported after the receiver closed | Wait for services to flush before the command exits; exports sent after close are lost even when the report says `complete` |
| dtel ran a program instead of searching, or the reverse | Argument disambiguation | Put `--` before a program, use `--regexp` for a pattern that looks like a command, flag or path; see [selecting inputs](#selecting-inputs) |
| A search exits 2 but printed rows | The run being read is incomplete (failed or abandoned), or a `--follow` wait timed out | The rows are still usable; read intact signals separately with `--signal`; see [live and incomplete runs](#live-and-incomplete-runs) |
| dtel refuses to start the command | The report file already exists | Use a new report path for each run; dtel never overwrites an existing file |
| A hook seems to stall the run | The hook waits for the final report | Use `dtel stats` inside a hook for a snapshot and read the final report after dtel exits; see [hooks and environment](#hooks-and-environment) |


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

See [hooks and environment](#hooks-and-environment) for
`pre-start`, `after-start` and `after-exit`.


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
See [selecting inputs](#selecting-inputs) or run
`dtel --help` for all options.
