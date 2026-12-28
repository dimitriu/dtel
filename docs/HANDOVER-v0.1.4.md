dtel v0.1.4 handover
====================

Branch `release/v0.1.4` starts at [v0.1.3](https://github.com/dimitriu/dtel/releases/tag/v0.1.3)
(`7e2b164`). The branch opens with documentation and packaging changes.
The CLI, capture format and Go dependencies are unchanged.

What is ready
-------------

* The [README](../README.md) opens with a failing HTTP test. The
  [reference](../REFERENCE.md) covers input selection, capture states,
  receiver limits, hooks, signals and replay. Release archives now
  include both files and check that they are present.
* The README pins the last published version. Update its install example
  once v0.1.4 is available through the Go module proxy.
* The [two walkthroughs](../examples/README.md) use the upstream revisions
  pinned below. Each one records real tests, builds a dashboard, checks
  telemetry relationships and demonstrates exports. The release builder
  takes the example file list from `scripts/examples.txt`.
* Each project README pairs terminal commands with output. Its `guide.md`
  covers setup and detailed analysis. Use `text.sh` for job logs and
  `dashboard.sh` for JSON. The [saved samples](../examples/README.md)
  let readers try queries without installing either application.
* The opening test deliberately expects HTTP 200 after stopping audit.
  Its exit 1 and complete capture came from a separate strict run.
  The incident test below expects the 500 and continues to recovery.
* The original macOS run and the later Debian runs are separate observations.
  The v0.1.4 GitHub matrix is still pending.

Debian amd64 validation
-----------------------

The selected [PetClinic tests](../examples/petclinic/README.md) passed twice.
The default Maven invocation discovered 83 tests. It passed 79 and skipped
four Docker-dependent MySQL and PostgreSQL tests. Use an isolated runner
to exercise those four. The [CI template](../examples/petclinic/ci.yml) is
opt-in. Measure it on a clean runner before scheduling regular builds.

The pinned [OpenObserve demo](../examples/openobserve/README.md) has no
upstream .NET test target. Its external suite runs reporting and audit,
checks HTTP 200, 500 and 200 across an outage and restart, then verifies
the service edge, linked logs and metrics. The healthy-only and unsampled
variants passed too. Keep this workload local given the advisories below.

| Workload | Logs | Spans | Error spans | Metric points |
| --- | ---: | ---: | ---: | ---: |
| PetClinic, selected | 124 | 276 | 6 | 1,323 |
| PetClinic, default | 233 | 511 | 8 | 2,021 |
| OpenObserve, outage and recovery | 31 | 23 | 4 | 136 |

All three completed with zero rejected requests. Both selected PetClinic
and the OpenObserve incident were exported in all ten modes. Local OTLP
replay reproduced the original stats. Use the full run archive to retain
the markers, hook files and HTTP responses needed to rerun the analysis.

For both captures the five-second dashboard windows matched DuckDB on
service, completion time bucket, request count, error count and p95.
The independent query used `read_json_objects` on the NDJSON export,
selected SERVER spans, grouped by service and integer end time divided
by 5,000,000,000, and used `quantile_disc` on duration in nanoseconds.
The [dashboard guide](../examples/recipes.md#build-a-report-from-smaller-queries)
explains why server errors and error spans give different counts.

These results predate the final documentation review. Rebuild and verify
the archives from the final tree before tagging.

All seven dev archives passed local verification, including content
and mode checks for the examples. Only the Linux amd64 executable ran
on this host. Both pinned lint commands, vet, integration tests, race
tests and both fuzz targets passed. CLI coverage reached 104 of 104
production functions and 91.1 percent of statements.

Original macOS experiments
--------------------------

Two unmodified applications ran under dtel on macOS arm64. Both captures
finished with zero rejected requests.

| Workload | Logs | Spans | Error spans | Metric names | Metric points |
| --- | ---: | ---: | ---: | ---: | ---: |
| Spring PetClinic, eight tests | 92 | 276 | 6 | 26 | 236 |
| OpenObserve, two services | 23 | 17 | 4 | 32 | 97 |

Use these counts as observations. An offline PetClinic rerun took 9.4 s
and produced 275 metric points for the same 26 names. Check relationships
and outcomes instead of fixing totals in tests.

Reproduce PetClinic
-------------------

Use [Spring PetClinic at 1a87d29](https://github.com/spring-projects/spring-petclinic/tree/1a87d2987d2cb7bd4247859db286b068cad1c40c)
and the [OpenTelemetry Java agent v2.34.0](https://github.com/open-telemetry/opentelemetry-java-instrumentation/releases/tag/v2.34.0).
The agent JAR used here had SHA-256
`da44154cea128257779c8a782b9651fd7c0c6aa177cd3810f9a867ac8509555d`.

From the PetClinic checkout, set `AGENT` to the absolute JAR path and put
the dtel build on `PATH`. The run used JDK 25, Maven 3.10.3, Bash and jq.
PetClinic uses its in-memory H2 database and random HTTP ports.

    set -euo pipefail
    work=$(mktemp -d)
    OTEL_SERVICE_NAME=petclinic OTEL_METRIC_EXPORT_INTERVAL=1000 \
      SERVER_ADDRESS=127.0.0.1 SPRING_DOCKER_COMPOSE_ENABLED=false \
      dtel --store "$work/runs" --report-file "$work/job.json" -- \
      mvn -B -ntp -DargLine="-javaagent:$AGENT" \
      -Dtest=PetClinicIntegrationTests,CrashControllerIntegrationTests,PetClinicConcurrencyTests test

    run=$(jq -er .directory "$work/job.json")
    dtel report "$run"
    dtel stats "$run"
    dtel -f "$run" --signal span 'GET /oups'
    dtel slice --signal metric "$run" | jq -r .name | sort -u
    dtel csv --signal span --fields trace_id,span_id,parent_id,name,status "$run" > "$work/spans.csv"

All eight tests passed. The crash tests expect HTTP 500, so a successful
test command can produce error spans. The concurrent pet registration
test produced a 34-span trace through HTTP, the repository, Hibernate
and SQL. A useful regression test would verify a parent-child chain, a
log tied to a span, HTTP duration metrics and a complete capture.

Cross-service follow-up
-----------------------

[OpenObserve at b189d0c](https://github.com/openobserve/demo/tree/b189d0cdf759c926c6c15b8c91e4d8031e24c32e)
has built-in OTLP/HTTP export. Only the reporting and audit roles of
`src/dotnet_demo.Platform` were needed. The HTTP calls are real and the
database operations are simulated.

* Inside the wrapper, set `OpenObserve__Endpoint` from
  `OTEL_EXPORTER_OTLP_ENDPOINT` and use a dummy `OpenObserve__Authorization`
  for the local receiver. Start `dotnet_demo-audit-service` on port 6013
  and `dotnet_demo-reporting-service` on 6015. Wait for both health checks.
* Send the output of `dtel mark --traceparent reporting` as the
  `traceparent` header on `GET /reports/build`. The marker was the parent
  of a nine-span trace across both services.
* Stop audit and repeat the request. Reporting returned HTTP 500 and
  produced four error spans. Stop and wait for reporting before exit.

Keep this experiment local for now. The project targets .NET 6 and ran
with `--roll-forward Major` on .NET 11. NuGet flagged advisories for
[OpenTelemetry.Api](https://github.com/advisories/GHSA-g94r-2vxg-569j)
and the [OTLP exporter](https://github.com/advisories/GHSA-4625-4j76-fww9).

Before release
--------------

Keep CLI tests in `main_test.go` and run the [Go checks](../CONTRIBUTING.md#testing),
including both mandatory lint commands. Keep analysis in shell pipelines
where practical. The [jq report](../testdata/jq/JQ-REPORT.md) contains 22
examples and the [SQL catalogue](../testdata/jq/JQ-REPORT-clickstack-catalogue.md)
records the corresponding queries.

Branch pushes do not start the release workflow. To validate a candidate
on GitHub without publishing, run the manual matrix and check its commit.

    gh workflow run release.yml --ref release/v0.1.4 -f version=v0.1.4

Review the results before merging. Follow the [release procedure](../CONTRIBUTING.md#release-archives)
to validate the exact merge commit before signing a tag.
