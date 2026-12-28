# OpenObserve reporting and audit

Reporting calls audit over HTTP. The incident test starts both roles
from the pinned [OpenObserve demo](https://github.com/openobserve/demo/tree/b189d0cdf759c926c6c15b8c91e4d8031e24c32e),
stops audit for one request, then brings it back. The database work is
simulated by the demo.

Start with [build and capture](guide.md#build-and-capture) and see
[Prerequisites](#prerequisites) for the variables the queries use.
The output shown is from a Debian amd64 run with .NET SDK 11.0.101.
The [examples index](../README.md) includes a bundled outage sample.

## Prerequisites

Run the commands below from `examples/openobserve/` with Bash, jq, curl
and dtel on PATH. They use three variables from
[build and capture](guide.md#build-and-capture):

```bash
work=$(mktemp -d)                                   # scratch directory
dll="$work/build/dotnet_demo.Platform.dll"          # the guide builds this
./capture.sh "$dll" "$work/incident"                # one incident capture
run=$(jq -er .directory "$work/incident/job.json")  # its run directory
```

The capture needs the .NET 11 SDK; the guide pins the demo revision and
verifies its checksum. To reuse an existing capture instead, set `run`
to its directory and skip the capture line. Sections that capture again
derive their own run variables from the job reports.

## Did the test fail, or did an individual request fail?

```bash
dtel report "$run" | jq -r '
  "Test exit \(.exit_code), capture \(.capture), \(.rejected_requests) rejected"
'
jq -r '"\(.phase) HTTP \(.status)"' "$run/requests.ndjson"
```

```text
Test exit 0, capture complete, 0 rejected
healthy HTTP 200
outage HTTP 500
recovery HTTP 200
```

The incident test expected the 500 and verified recovery, so it exited 0.

## Which operation failed during the outage?

```bash
trace=$(jq -er 'select(.phase == "outage").trace_id' "$run/requests.ndjson")
dtel -f "$run" --trace "$trace" --signal log 'unreachable' |
  jq -r '.body | split(" at ")[]'
./dashboard.sh "$run" | jq -r '
  .phases[] | select(.phase == "outage") | .error_log_links[]
  | select(.operation == "call audit-service")
  | "\(.operation) span: \(.span_status)"
'
```

```text
Dependency dotnet_demo-audit-service unreachable
http://localhost:6013/audit/query
call audit-service span: ERROR
```

The log and its linked span place the failure at reporting's call to
audit.

## Did reporting reach audit after the restart?

```bash
./text.sh "$run"
```

```text
Phase      HTTP   Spans   Errors  Audit       Server ms
healthy     200       9        0  reached        211.1
outage      500       5        4  no span        157.8
recovery    200       9        0  reached         85.4

Capture   31 logs, 23 spans, 136 metric points
BuildReport cumulative requests   2 success, 1 failure
```

The reporting client span again parents an audit server span in recovery,
and the application counters agree with the three HTTP outcomes.

## What survives when the caller disables span sampling?

```bash
./capture.sh "$dll" "$work/unsampled" unsampled
unsampled=$(jq -er .directory "$work/unsampled/job.json")
./dashboard.sh "$unsampled" | jq -r '
  .phases[] | "\(.phase) HTTP \(.status), \(.span_count) spans, " +
  "\(.error_log_count) error logs"
'
```

The last command prints the phase counts.

```text
healthy HTTP 200, 0 spans, 0 error logs
outage HTTP 500, 0 spans, 4 error logs
recovery HTTP 200, 0 spans, 0 error logs
```

The application honored the unsampled trace context and still exported
outage logs and metrics.

Use the [guide](guide.md) for live capture, deeper jq queries, exports,
replay and a CI gate. The [dtel README](../../README.md) shows the
strict test, which exits 1 on the outage response. For an ASCII trace
waterfall and metric charts of any finished run, run
[../demo/augment.sh](../demo/augment.sh) (see
[../demo/README.md](../demo/README.md)).
