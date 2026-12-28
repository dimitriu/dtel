# Investigate a test failure

New here? Run [demo/demo.sh](demo/demo.sh) for a guided, zero-dependency
tour of both projects, or [demo/act.sh](demo/act.sh) for real pipelines
in containers (needs act and Docker). See [demo/README.md](demo/README.md).

From the repository root or an extracted v0.1.4 archive, put dtel
on PATH and enter the examples directory. For a source checkout, build
first with `CGO_ENABLED=0 go build -o dtel .` (Go 1.26 or newer).
The v0.1.3 archive lacks the samples.

```bash
export PATH="$PWD:$PATH"
cd examples
```

## Why did the README test return HTTP 500?

Read the [saved logs](openobserve/outage.ndjson) with dtel alone.

```bash
dtel csv --signal log --fields body --regexp Error openobserve/outage.ndjson
```

```text
body
BuildReport failed after 77.8ms
Request failed: GET /reports/build
Dependency dotnet_demo-audit-service unreachable at http://localhost:6013/audit/query
An unhandled exception has occurred while executing the request.
```

Reporting could not reach audit. Both bundled files are excerpts of real
runs with resource details and unrelated attributes removed. They work
without Java or .NET.

## Which operation failed?

Look for error spans in the same file.

```bash
dtel csv --fields name,status --regexp ERROR openobserve/outage.ndjson
```

```text
name,status
call audit-service,ERROR
BuildReport,ERROR
GET,ERROR
GET /reports/build,ERROR
```

Did four report builds fail? Check the application counters with jq. This
excerpt contains one point for each operation and outcome.

```bash
dtel slice --signal metric openobserve/outage.ndjson |
  jq -r '[.attr.operation, .attr.outcome, .val] | join(" ")'
```

```text
QueryAudit success 1
BuildReport success 1
BuildReport failure 1
```

Only **one** report build failed. [Follow the request across two
services](openobserve/README.md) and check what happened when audit returned.

## Can HTTP 200 hide a failed write?

This [PetClinic trace](petclinic/registration.ndjson) covers one of two
concurrent pet registrations. Check the HTTP response, then the operations
that reported errors in the same trace.

```bash
file=petclinic/registration.ndjson
dtel -f "$file" SERVER |
  jq -r '[.attr["http.response.status_code"], .name] | join(" ")'
dtel -f "$file" ERROR | jq -r '.attr["db.operation"] // .name'
```

```text
200 POST /owners/{ownerId}/pets/new
UPDATE
OwnerRepository.saveAndFlush
```

The trace shows a failed update under HTTP 200. The
[upstream test](https://github.com/spring-projects/spring-petclinic/blob/1a87d2987d2cb7bd4247859db286b068cad1c40c/src/test/java/org/springframework/samples/petclinic/PetClinicConcurrencyTests.java#L80-L92)
checks for a validation message in the returned form.
[Compare the two registrations](petclinic/README.md) to see which one
saved the pet.

## Terminal reports

After running a full example, print the report from its run directory.
These scripts use the same jq queries as the JSON dashboards.

| Workload | Print in the CI log | Run it yourself |
| --- | --- | --- |
| [OpenObserve](openobserve/README.md) | `./openobserve/text.sh "$run"` | [Build the two services](openobserve/guide.md#build-and-capture) |
| [PetClinic](petclinic/README.md) | `./petclinic/text.sh "$selected"` | [Run the Maven tests](petclinic/guide.md#prepare-the-workspace) |

For a job artifact, [combine reports](recipes.md#build-a-report-from-smaller-queries),
[keep selected traces](recipes.md#choose-what-to-retain) or
[export the run](recipes.md#export-destinations).

## Reproduce the failing test

Follow the [OpenObserve build steps](openobserve/guide.md#build-and-capture)
through the assignment to `dll`. In `examples/openobserve/`, run the
test with its default expectation of HTTP 200 on every request. It
stops audit after the first request. The second request should fail.
The final two lines on stdout are shown below.

```bash
export PLATFORM_DLL="$dll"
status=0
dtel --report-file "$work/strict.json" -- ./integration.sh || status=$?
strict=$(jq -er .directory "$work/strict.json")
printf 'Test exit %s\n' "$status"
dtel -f "$strict" --signal log 'unreachable' | jq -r .body
```

```text
Test exit 1
Dependency dotnet_demo-audit-service unreachable at http://localhost:6013/audit/query
```

The [incident test](openobserve/README.md) expects that 500, restarts
audit and verifies the next response. The two tests have different exit
codes because they make different assertions.
