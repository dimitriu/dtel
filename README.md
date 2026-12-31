# dtel - Disposable telemetry

dtel captures the OpenTelemetry logs, spans and metrics of one command
execution in a local directory, and queries them back later. It has two
modes:

* **Capture** - `dtel [CAPTURE OPTIONS] -- PROGRAM [ARG ...]` runs a
  program under a loopback OTLP/HTTP receiver, sets the endpoint and
  protocol for the program and its children, and stores the telemetry
  as NDJSON rows plus a report in a run directory.
* **Query** - `dtel [OPTIONS] [PATTERN]` and the `stats`, `slice`,
  `csv`, `report`, `write`, `submit` and `mark` commands read those
  rows back, from a run directory, a file, a store or stdin - in the
  same shell, in CI, or on another machine.

```text
your test --OTLP/HTTP--> dtel receiver --> run directory (NDJSON + report.json)
    |                                                              |
    +-- stdout/stderr stay unchanged          dtel stats / slice / csv /
                                                  report / write --> analysis
```

New to dtel? [Try it in two minutes](#try-it-in-two-minutes), read the
[concepts](REFERENCE.md#concepts), or go straight to the
[CLI reference](REFERENCE.md).

## Try it in two minutes

In a source checkout, with dtel on PATH (see
[Build and install](#build-and-install)), run the bundled demo: two simulated
CI jobs that augment their test results with traces and metrics. It needs only
Bash and jq - no JDK, .NET SDK, Docker or network:

```sh
./examples/demo/demo.sh
```

For a real pipeline that clones the upstream projects from GitHub and
captures live telemetry in a container, run `./examples/demo/act.sh`
instead (needs [act](https://github.com/nektos/act) and Docker; see
[examples/demo/README.md](examples/demo/README.md)). To try the query
commands by hand without any application,
[import one OTLP JSON log](scripts/README.md#import-an-otlp-json-request).

## Why did the request fail?

In this [example](examples/README.md#reproduce-the-failing-test),
a service stops during the test.

```sh
dtel --report-file job.json -- ./integration.sh
```

```text
dtel: /tmp/3476f5886e08641dfd82f25c48a631c8
GET /reports/build: expected HTTP 200, got 500
dtel: exit=1 elapsed=1.481s logs=21 spans=14 metrics=94 rejected=0
```

**Why did the request fail?** Read the captured logs with jq.

```sh
run=$(jq -er .directory job.json)
dtel -f "$run" --signal log Error | jq -r .body
```

```text
BuildReport failed after 77.8ms
Request failed: GET /reports/build
Dependency dotnet_demo-audit-service unreachable at http://localhost:6013/audit/query
An unhandled exception has occurred while executing the request.
```

Reporting could not reach audit on port 6013. dtel returned the test's
exit code and kept the capture on disk.

Use a new report path each time. If `job.json` exists, dtel stops before
starting the command.

[Try the demo](examples/demo/README.md) |
[Try the saved data](examples/README.md) |
[Reproduce this failure](examples/README.md#reproduce-the-failing-test) |
[Concepts](REFERENCE.md#concepts) |
[Troubleshooting](REFERENCE.md#troubleshooting) |
[Install dtel](#build-and-install) |
[CLI reference](REFERENCE.md)

## Will it work with my tests?

Your application must already export **OTLP/HTTP with Protocol Buffers**.
dtel starts a loopback receiver and sets the endpoint and protocol for
the command and its children. Console output stays on stdout and stderr.
No separate collector is needed.

Replace `./integration.sh` with your test command. Start services inside
the wrapper and wait for them to flush before the command exits.
If counts are zero, see [Troubleshooting](REFERENCE.md#troubleshooting)
and [what gets captured](REFERENCE.md#what-gets-captured).

## Which operations failed?

```sh
dtel -f "$run" --signal span ERROR | jq -r .name
```

```text
call audit-service
BuildReport
GET
GET /reports/build
```

Four spans recorded errors during **one** failed request. The search
matches a regular expression against each JSON row. Use jq for exact
field comparisons or to join logs to the spans that produced them.

| Investigate | Follow the evidence |
| --- | --- |
| [OpenObserve, .NET](examples/openobserve/README.md) | Compare a healthy request, an outage and recovery across two services. |
| [Spring PetClinic, Java](examples/petclinic/README.md) | Find a failed SQL update behind an HTTP 200 in a passing test suite. |

## Keep the evidence in CI

[Install dtel](scripts/README.md#download-a-release) and jq on the runner.
In GitHub Actions, replace `./integration.sh` with your test command.
These steps use a fresh directory and print counts even if the tests fail.

```yaml
- name: Run tests
  run: |
    out=$(mktemp -d)
    echo "CAPTURE=$out" >> "$GITHUB_ENV"
    dtel --store "$out/runs" --report-file "$out/job.json" -- ./integration.sh
- name: Inspect the capture
  if: always()
  run: |
    run=$(jq -er .directory "$CAPTURE/job.json")
    dtel stats "$run"
```

Use `${{ env.CAPTURE }}` as the upload path in an always-run artifact step.
Keep captures private. They can contain sensitive application data.
See the [complete workflow with upload](examples/petclinic/ci.yml).
For the opening example, compare the test exit with the capture state.

```sh
jq -c '{exit_code,capture,rejected_requests}' job.json
```

```text
{"exit_code":1,"capture":"complete","rejected_requests":0}
```

```sh
run=$(jq -er .directory job.json)
dtel stats "$run" | jq -c '{logs,spans,span_errors,metrics}'
```

```text
{"logs":21,"spans":14,"span_errors":4,"metrics":94}
```

Here `metrics` counts data points. A complete capture can still miss
late exports. A rejected request makes the capture incomplete, and
published rows remain readable.

* [Follow a running job](REFERENCE.md#live-and-incomplete-runs) with
  `dtel stats --follow "$run"` or stream rows with `dtel slice --follow "$run"`.
* [Print a CI report](examples/README.md#terminal-reports) or
  [combine dashboard queries](examples/recipes.md#build-a-report-from-smaller-queries).
* [Export the run](examples/recipes.md#export-destinations) to files or
  databases. For [OTLP replay](REFERENCE.md#replay-and-retries), add
  `--preserve-otlp` before the command starts.

## SQL and embedded notices

The combined binary queries and asserts one sealed run through SQL. An assert
mismatch exits 1; query, usage and output errors exit 2.

```sh
dtel sql query -e 'SELECT row_order, sev FROM logs ORDER BY row_order' RUN
dtel sql assert --nonempty --require logs -e 'SELECT row_order FROM logs' RUN
dtel --notices
```

`dtel --notices` writes the license and notice texts embedded in the binary.
Each release archive contains exactly one executable named `dtel`; it has no
separate notices, source, testdata, documentation or examples.

## Documentation

| Read this | For |
| --- | --- |
| this README | what dtel does, a two-minute quickstart, a first investigation |
| [REFERENCE.md](REFERENCE.md) | concepts, command semantics, troubleshooting |
| [examples/README.md](examples/README.md) | guided investigations on the bundled samples |
| [examples/recipes.md](examples/recipes.md) | task-oriented reports, sampling and export recipes |
| [examples/demo/README.md](examples/demo/README.md) | runnable demo scenarios, instant and in containers |
| example guides | full walkthroughs: [PetClinic](examples/petclinic/guide.md), [OpenObserve](examples/openobserve/guide.md) |

## Build and install

[Download and verify a release](scripts/README.md#download-a-release)
for Linux or macOS on amd64 or arm64, or FreeBSD, OpenBSD or NetBSD on
amd64. Put the binary on PATH. The binary runs without Go.

With Go 1.27 or later, build the combined binary from this checkout. Release
archives contain only the binary; the [saved samples](examples/README.md)
remain in the source checkout. Build in a private temporary directory so the
command does not overwrite an existing `./dtel`.

```sh
candidate=$(mktemp -d)
CGO_ENABLED=0 go build -o "$candidate/dtel" .
"$candidate/dtel" --version
```

[Local installation](REFERENCE.md#local-installation)
