# dtel demo — CI-augmented test results

Three ways to see dtel augment test results with traces and metrics,
from instant to fully real:

| Command | Data | Needs |
| --- | --- | --- |
| `./demo.sh` | bundled real excerpts + simulated metrics | dtel, bash, jq only |
| `./act.sh openobserve` | **real** capture of the pinned OpenObserve demo | act + Docker + network |
| `./act.sh petclinic` | **real** capture of the pinned PetClinic tests | act + Docker + network |

## Instant: ./demo.sh [openobserve|petclinic|all]

Simulated CI job in five narrated steps — capture, report, traces,
metrics, gate — echoing every command it runs. The log and span rows
are the bundled excerpts of real runs; the metric series are
deterministic synthetic data (`gen-metrics.jq`) because the excerpts
carry almost no metric points. No JDK, .NET SDK, Docker or network.

## Real pipelines: ./act.sh [petclinic|openobserve|all]

Runs the workflows in `workflows/` under [act](https://github.com/nektos/act),
which executes them in Docker containers exactly like GitHub Actions:

1. the job container starts from a pinned toolchain image
   (`maven:3.10.3-eclipse-temurin-25` or `mcr.microsoft.com/dotnet/sdk:11.0`)
2. it downloads the dtel release binary and verifies its SHA-256
3. it **clones the pinned upstream project from GitHub**
   (spring-petclinic at `1a87d29`, openobserve/demo at `b189d0c`,
   both checksum-verified) and builds it
4. it runs the tests under `dtel` via the existing `capture.sh` scripts
   — a real capture on real data
5. it prints the augmented report via `augment.sh`

act streams all pipeline output to the terminal and removes the
containers when the run finishes (`--rm` plus a final sweep in
`act.sh`, scoped to this demo's workflows so unrelated act runs are
never touched). Extra act flags go through `ACT_ARGS`.

Requirements: act on PATH, a **real Docker daemon** (rootless podman
is known to break act's exec), network access to GitHub, the container
registry, and Maven Central / NuGet. First PetClinic run also
downloads Maven dependencies, so it takes a few minutes.

`act.sh` handles three act/Docker quirks automatically:

* **Runner images** (`images/*.Dockerfile`): Docker Engine >= 29.5.0
  (and Debian's backported 28.5.2) hardened `CopyToContainer` and
  refuses paths traversing the `/var/run -> /run` symlink, which
  breaks act (nektos/act#6092). The derived images add a real
  `/var/run` directory; `act.sh` builds them on first run and the
  workflows reference them as `dtel-demo/<scenario>:act`.
* **`--bind --pull=false`**: bind-mount the checkout instead of
  copying it, and never pull (the runner images are local builds).
* **`-P ubuntu-latest=debian:bookworm-slim`**: the workflows set
  `container:`, so the `runs-on` image is unused; the mapping only
  stops act from prompting interactively for a default image.

To run a workflow on real GitHub Actions instead, copy it into
`.github/workflows/` first — GitHub only reads workflows from that
directory, so the copies in `examples/demo/workflows/` never trigger on
their own — then push the derived image to a registry or switch
`container:` back to the upstream image
(`maven:3.10.3-eclipse-temurin-25`, `mcr.microsoft.com/dotnet/sdk:11.0`);
GitHub-hosted runners are not affected by the CopyToContainer bug.

## Files

| File | Purpose |
| --- | --- |
| `demo.sh` | Instant simulated scenario runner (no external tools) |
| `act.sh` | Runner for the real act pipelines, with container cleanup |
| `augment.sh` | Turns a finished run directory into a CI-log report: report line, trace waterfall, error logs, metrics, gates. Exits nonzero when a gate fails |
| `workflows/petclinic.yml` | act/GitHub Actions workflow: real PetClinic capture |
| `workflows/openobserve.yml` | act/GitHub Actions workflow: real OpenObserve capture |
| `images/*.Dockerfile` | Derived act runner images (upstream toolchain + real `/var/run`) |
| `waterfall.jq` | ASCII trace waterfall: tree + timing bars per span |
| `metrics.jq` | ASCII metrics: latest-value bars with deltas (sums), sparklines (gauges), bucket charts (histograms) |
| `gen-metrics.jq` | Deterministic simulated metric series (used only by `demo.sh`) |

`augment.sh` environment: `AUGMENT_GATE=strict|warn|none` (default
`warn`; `strict` fails the step on any error span),
`AUGMENT_METRICS=<regexp>` to filter metric names, `AUGMENT_WIDTH`
for bar width.

## Renderer design notes

* Cumulative exports repeat earlier observations. The metrics renderer
  shows the **latest point and the delta since the first**, never the
  sum of all exported points — the most common misreading of OTLP
  counters. Deltas are unit-formatted like the values.
* Series that share service and dimensions but restarted (new
  `start_ts`) are marked `[restarted +Ns]` in all three renderers, so
  a process restart is not mistaken for a counter reset.
* Histogram bars are scaled across all series of the same metric name,
  so a rare 500 stays visually comparable to a common 200.
* Gauges render as sparklines (`▁▂▃▄▅▆▇█`) with the latest value
  unit-scaled (`By` → MiB, `s` → ms).
