#!/usr/bin/env bash
# act.sh — run a dtel demo pipeline under act (https://github.com/nektos/act).
#
# Usage: ./act.sh [petclinic|openobserve|all]     (default: all)
#
# Each scenario runs a GitHub Actions workflow in a Docker container:
# the job clones the pinned upstream project from GitHub, runs its
# tests under dtel on real data, and prints the augmented report.
# act streams the pipeline output to this terminal; containers are
# removed when the run finishes (act --rm plus a final sweep).
#
# Requirements:
#   - act on PATH (https://nektosact.com/installation/index.html)
#   - a working Docker daemon (rootless podman does NOT work with act;
#     use real Docker, e.g. Docker Desktop or dockerd)
#   - network access to github.com, the container registry and
#     (petclinic) Maven Central / (openobserve) NuGet
#
# Extra act flags can be passed through ACT_ARGS, e.g.:
#   ACT_ARGS="--verbose" ./act.sh petclinic
set -euo pipefail

demo=$(cd -- "$(dirname -- "$0")" && pwd)
root=$(cd -- "$demo/../.." && pwd)

command -v act >/dev/null 2>&1 || {
  echo "act not found. Install it: https://nektosact.com/installation/index.html" >&2
  exit 2
}
if ! docker info >/dev/null 2>&1; then
  echo "no working Docker daemon. act needs real Docker (rootless podman fails)." >&2
  echo "check DOCKER_HOST and that you are in the docker group (re-login after being added)." >&2
  exit 2
fi
if [[ ${DOCKER_HOST:-} == *podman* ]] || docker version 2>/dev/null | grep -qi podman; then
  echo "error: the Docker endpoint is podman, but act requires real Docker." >&2
  echo "unset DOCKER_HOST (or open a fresh terminal) and retry." >&2
  echo "current DOCKER_HOST: ${DOCKER_HOST:-<unset>}" >&2
  exit 2
fi

# Best-effort cleanup of anything act leaves behind. act --rm already
# removes job containers; this sweeps leftovers from THIS demo only.
# act names job containers act-<workflow>-<job>-<hash>, so the filter
# matches this demo's workflows (dtel-demo-*) and never an unrelated
# act run; if the naming ever changes, the sweep is a no-op rather than
# a removal of someone else's containers.
cleanup() {
  docker ps -aq --filter "name=act-dtel-demo" 2>/dev/null |
    xargs -r docker rm -f >/dev/null 2>&1 || true
  docker network ls -q --filter "name=act-dtel-demo" 2>/dev/null |
    xargs -r docker network rm >/dev/null 2>&1 || true
}
trap cleanup EXIT

cd "$root"

# Build the derived runner images if missing. They add a real /var/run
# directory to the upstream toolchain images: Docker Engine >= 29.5.0
# (and Debian's backported 28.5.2) refuses CopyToContainer through the
# /var/run -> /run symlink, which breaks act (nektos/act#6092).
build_image() {
  local scenario=$1
  local image="dtel-demo/$scenario:act"
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    echo "building runner image $image (one-time, pulls the upstream toolchain)"
    # --load: required when buildx uses the docker-container driver;
    # harmless with the default driver. Keep stderr visible on failure.
    docker build --load -t "$image" \
      -f "examples/demo/images/$scenario.Dockerfile" \
      examples/demo/images
  fi
}

run_scenario() {
  local scenario=$1
  printf '\n══ act: %s ══════════════════════════════════════════\n' "$scenario"
  build_image "$scenario"
  # --pull=false: the runner images are local builds, not registry images.
  # --bind: bind-mount the checkout into the job container (act's default
  # is to copy it). -P maps the unused runs-on label (the workflows set
  # container:) to a small local image so act does not prompt
  # interactively for a default.
  # shellcheck disable=SC2086
  act -W "examples/demo/workflows/$scenario.yml" --rm --pull=false --bind \
    -P ubuntu-latest=debian:bookworm-slim ${ACT_ARGS:-}
}

case "${1:-all}" in
  petclinic)   run_scenario petclinic ;;
  openobserve) run_scenario openobserve ;;
  all)         run_scenario petclinic; run_scenario openobserve ;;
  *) echo "usage: $0 [petclinic|openobserve|all]" >&2; exit 2 ;;
esac
