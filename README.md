# dtel - Disposable telemetry

Run a command under dtel to capture its OpenTelemetry logs, spans and
metrics in a local directory. In this [example](examples/README.md#reproduce-the-failing-test),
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

[Try the saved data](examples/README.md) |
[Reproduce this failure](examples/README.md#reproduce-the-failing-test) |
[Install dtel](#build-and-install) |
[CLI reference](REFERENCE.md)

## Will it work with my tests?

Your application must already export **OTLP/HTTP with Protocol Buffers**.
dtel starts a loopback receiver and sets the endpoint and protocol for
the command and its children. Console output stays on stdout and stderr.
No separate collector is needed.

Replace `./integration.sh` with your test command. Start services inside
the wrapper and wait for them to flush before the command exits.
[Check exporter settings](REFERENCE.md#what-gets-captured) if counts are zero.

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

## Build and install

[Download and verify a release](scripts/README.md#download-a-release)
for Linux or macOS on amd64 or arm64, or FreeBSD, OpenBSD or NetBSD on
amd64. Put the binary on PATH. The binary runs without Go.

With Go 1.26 or later, install the published CLI by tag. This installs
only the binary. The [saved samples](examples/README.md) are in this
checkout and in archives starting with v0.1.4.

```sh
CGO_ENABLED=0 go install github.com/dimitriu/dtel@v0.1.3
```

From this checkout, build the binary and put it on PATH for this shell.

```sh
CGO_ENABLED=0 go build -o dtel .
export PATH="$PWD:$PATH"
dtel --version
```

[Local installation](REFERENCE.md#local-installation) |
[Tests](scripts/README.md#testing) |
[Release archives](scripts/README.md#release-archives)
