#!/usr/bin/env bash
set -euo pipefail

if (( $# != 1 )); then
  echo "usage: $0 DEPENDENCIES_DIRECTORY" >&2
  exit 2
fi
commit=1a87d2987d2cb7bd4247859db286b068cad1c40c
digest=da44154cea128257779c8a782b9651fd7c0c6aa177cd3810f9a867ac8509555d
umask 077
mkdir -p -- "$(dirname -- "$1")"
mkdir -- "$1"
cd -- "$1"
mkdir spring-petclinic
curl -fsSL "https://codeload.github.com/spring-projects/spring-petclinic/tar.gz/$commit" |
  tar -xzf - --strip-components=1 -C spring-petclinic
curl -fsSL -o agent.jar \
  https://github.com/open-telemetry/opentelemetry-java-instrumentation/releases/download/v2.34.0/opentelemetry-javaagent.jar
if command -v sha256sum >/dev/null; then
  printf '%s  agent.jar\n' "$digest" | sha256sum -c -
else
  printf '%s  agent.jar\n' "$digest" | shasum -a 256 -c -
fi
