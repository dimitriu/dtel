# Full application captures (decision 17, phase 1, 2026-12-30)

Real sealed captures produced with the dtel examples' own capture
workflows, run inside rootless podman containers on the lab host
(Lenovo 100w, Debian testing, crun). This closes the capture-side
blocker of doc/18 ISSUE 14; the phase-2 porting that consumes these
captures stays gated on user review (GOAL.md decision 17).

## Toolchain

- dtel v0.1.5-0.20261229002302-b69121d5e1be (statically linked ELF,
  copied into both images as /usr/local/bin/dtel).
- Base images (already pulled locally before this work):
  - docker.io/library/maven:3.10.3-eclipse-temurin-25
    (repo digests sha256:1e26f77f66634693b3df38d2b2f32527643dd5f0d3c5db33adb3ad82663d907a,
    sha256:76d19431f9ac48f100fc7b0ba10590c643816dfbe302edc8edeca954c4772cbd)
  - mcr.microsoft.com/dotnet/sdk:11.0
    (repo digests sha256:b8d5fff760bad40ab3619edba1ff97cd5764592960092d59d15bae02580de55f,
    sha256:d50f6bd1a60bcc7a16eb0ea542e5663a7ddba5308a35f106c53e5c4465873831)
- Derived capture images (Containerfiles committed next to this file;
  each adds curl + jq via apt and COPY dtel /usr/local/bin/dtel):
  - localhost/dtel-cap-petclinic:latest  sha256:af042c6610b734793ce8350e7d6025b2aee0bf5fc9d6c3b961ff0f6b30d72ae8
  - localhost/dtel-cap-openobserve:latest sha256:b36cdb3b5404feb8f79c3797d0ea976498326db23f7a545cf429afc9aab15f03

## Pinned inputs (downloaded on the host, checksum-verified)

- spring-petclinic commit 1a87d2987d2cb7bd4247859db286b068cad1c40c
  (codeload.github.com tarball, via examples/petclinic/setup.sh).
- OpenTelemetry javaagent v2.34.0, sha256
  da44154cea128257779c8a782b9651fd7c0c6aa177cd3810f9a867ac8509555d
  (setup.sh verifies; result "agent.jar: OK").
- openobserve/demo commit b189d0cdf759c926c6c15b8c91e4d8031e24c32e,
  tarball sha256
  be208d7f11df497d04e4d1540c6264dbbdae7b90bace2a5a2a11647439b8deff
  (guide.md pin; result "demo.tar.gz: OK").
- Maven Central and NuGet dependencies on first build (caches kept on
  the host at ~/tmp/fullcap/m2 ~214 MB and ~/tmp/fullcap/nuget ~61 MB,
  not committed).

## Commands (exact)

PetClinic (image localhost/dtel-cap-petclinic:latest):

    bash examples/petclinic/setup.sh ~/tmp/fullcap/petclinic/deps   # host
    podman build -f petclinic/Containerfile -t localhost/dtel-cap-petclinic:latest .
    podman run --rm --memory 4g --cpus 2 \
      -v ~/tmp/fullcap/petclinic:/work:rw -v ~/tmp/fullcap/m2:/root/.m2:rw \
      -e PETCLINIC=/work/deps/spring-petclinic -e AGENT=/work/deps/agent.jar \
      localhost/dtel-cap-petclinic:latest \
      bash /work/capture.sh selected /work/out-selected

OpenObserve (image localhost/dtel-cap-openobserve:latest):

    curl -fsSL https://codeload.github.com/openobserve/demo/tar.gz/b189d0cdf759c926c6c15b8c91e4d8031e24c32e -o demo.tar.gz
    printf '%s  %s\n' be208d7f11df497d04e4d1540c6264dbbdae7b90bace2a5a2a11647439b8deff demo.tar.gz | sha256sum -c -
    tar -xzf demo.tar.gz -C demo --strip-components=1
    podman build -f openobserve/Containerfile -t localhost/dtel-cap-openobserve:latest .
    podman run --rm --memory 4g --cpus 2 \
      -v ~/tmp/fullcap/openobserve:/work:rw -v ~/tmp/fullcap/nuget:/root/.nuget:rw \
      localhost/dtel-cap-openobserve:latest \
      dotnet build /work/demo/src/dotnet_demo.Platform/dotnet_demo.Platform.csproj \
        --configuration Release --output /work/build
    # then, sequentially, one container per mode:
    podman run --rm --memory 3g --cpus 2 -v ~/tmp/fullcap/openobserve:/work:rw \
      localhost/dtel-cap-openobserve:latest \
      bash /work/capture.sh /work/build/dotnet_demo.Platform.dll /work/out-MODE MODE
    # MODE in incident, baseline, unsampled

All workloads ran on container loopback only (PetClinic tests with
SPRING_DOCKER_COMPOSE_ENABLED=false; OpenObserve roles on ports
6013/6015 inside the container). No host networking was changed and
no host ports were published. Captures ran sequentially per the
examples' own "one capture at a time" guidance.

## Run inventory and verification

| Directory | Run id | Workload | exit | capture | logs | spans | metrics | rejected | Verification |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| petclinic-selected | f15da99a7141402f1ba216ef7578418c | selected (3 test classes) | 0 | complete | 123 | 276 | 1110 | 0 | examples/petclinic/check.sh PASSED |
| openobserve-incident | 2a414fd4a27262a061e464b726ad2af8 | incident | 0 | complete | 34 | 23 | 136 | 0 | examples/openobserve/verify.sh PASSED |
| openobserve-baseline | 8b1242ddc59e6a71e98a06b6652c5754 | baseline | 0 | complete | 18 | 9 | 87 | 0 | examples/openobserve/verify.sh PASSED |
| openobserve-unsampled | 96a595a7dfe186621a1fcaab2bc720a0 | unsampled | 0 | complete | 34 | 0 | 133 | 0 | examples/openobserve/verify.sh PASSED |

The *.job.json sidecars are the dtel job reports written next to each
run directory at capture time (they contain the same fields as the
run's report.json plus otlp_sha256).

PetClinic evidence (dashboard.sh over the run): crash_requests = 2
(both HTTP 500 with span_status ERROR and linked sev_num >= 17 error
logs), http_histograms route /oups status 500 observations = 2,
pet_registrations = 2 with 1 database_errors entry (operation UPDATE,
table pets, SERVER POST /owners/{ownerId}/pets/new with
OwnerRepository.saveAndFlush in its path), and service.instance.id
present on all 276 spans. This is the /oups traffic, the histogram
data and the instance attributes that ISSUE 14 recorded as missing
from the excerpt fixtures.

OpenObserve evidence: requests.ndjson in each run binds real phases -
incident: healthy 200, outage 500, recovery 200 (traceparent sampled
flag 01); baseline: healthy 200 only; unsampled: healthy 200, outage
500, recovery 200 with sampled flag 00 and spans = 0 (the unsampled
shape). app.correlation_id appears on 5 incident spans and
service.instance.id on all 23 incident spans (present in both res
and attr - 46 key occurrences across the two objects; the driver's
res() lookup reads 23/23 non-NULL), so the correlation/instance
controls of ISSUE 14 are exercisable.

## Notes

- report.json "directory" fields preserve the container paths as
  captured (/work/out-*/runs/<id>); they are historical metadata, not
  resolved at open time (the older excerpt fixtures likewise carry
  their original /tmp paths). run_id derives from the directory base
  name (doc/07 D176; originally D172) and is unaffected by relocating a run.
- OpenRun parses manifest.json; compressed byte lengths are checked
  during signal scans, and dtel-sql assert reconciles report counts.
  index_sha256 is decoded but its digest is NOT verified at query time,
  so these checks do not establish content hashes or provenance (ISSUE
  19). The copies here are byte-identical to the captured runs (cp -r,
  no rewrites).
- requests.otlp is the raw preserved OTLP evidence (--preserve-otlp);
  the OpenObserve runs also carry workload, requests.ndjson,
  test-exit-code, before/after-command.ndjson, live.ndjson, markers/
  and per-phase .headers/.json files exactly as the capture wrote
  them. Nothing was fabricated or edited.
- The build work directory ~/tmp/fullcap (sources, caches, container
  copies of the example scripts) is retained on the host for phase 2
  and is not committed. The dtel examples themselves were used
  read-only; /home/vlad/src/dtel is unchanged.
