dtel v0.1.4 handover
====================

Branch `release/v0.1.4` starts at [v0.1.3](https://github.com/dimitriu/dtel/releases/tag/v0.1.3)
(`7e2b164`). The branch opens with documentation and packaging changes.
The CLI, capture format and Go dependencies are unchanged.

What is ready
-------------

* The [README](README.md) opens with the CI workflow. The
  [reference](REFERENCE.md) covers input selection, capture states,
  receiver limits, hooks, signals and replay. Release archives now
  include both files and check that they are present.
* The README pins the last published version. Update its install example
  once v0.1.4 is available through the Go module proxy.
* Local checks passed for the CLI examples, documentation links and
  all seven archive builds. Only the macOS arm64 package ran locally.
  The v0.1.4 GitHub matrix is still pending.

Next experiment
---------------

Start with Spring PetClinic for a repeatable end-to-end test. Use the
existing upstream tests and the official Java agent. Keep Java, Maven
and the external application outside the dtel build. Decide whether to
add this workload to CI after measuring its cost on a clean runner.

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

Keep CLI tests in `main_test.go` and run the [Go checks](scripts/README.md#testing),
including both mandatory lint commands. Keep analysis in shell pipelines
where practical. The [jq report](testdata/jq/JQ-REPORT.md) contains 22
examples and the [SQL catalogue](testdata/jq/JQ-REPORT-clickstack-catalogue.md)
records the corresponding queries.

Branch pushes do not start the release workflow. To validate a candidate
on GitHub without publishing, run the manual matrix and check its commit.

    gh workflow run release.yml --ref release/v0.1.4 -f version=v0.1.4

Review the results before merging. Follow the [release procedure](scripts/README.md#release-archives)
to validate the exact merge commit before signing a tag.
