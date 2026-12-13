#!/usr/bin/env bash
set -euo pipefail
umask 077

if (( $# != 2 )); then
  echo "usage: $0 {selected|full} OUTPUT_DIRECTORY" >&2
  exit 2
fi
case $1 in
  selected)
    tests=('-Dtest=PetClinicIntegrationTests,CrashControllerIntegrationTests,PetClinicConcurrencyTests')
    ;;
  full)
    tests=()
    ;;
  *)
    echo "expected selected or full" >&2
    exit 2
    ;;
esac

: "${PETCLINIC:?set PETCLINIC to the upstream checkout}"
: "${AGENT:?set AGENT to the OpenTelemetry Java agent JAR}"
example=$(cd -- "$(dirname -- "$0")" && pwd)
checkout=$(cd -- "$PETCLINIC" && pwd)
agent=$(cd -- "$(dirname -- "$AGENT")" && printf '%s/%s\n' "$PWD" "$(basename -- "$AGENT")")
test -f "$checkout/pom.xml"
test -r "$agent"
command -v dtel >/dev/null
command -v mvn >/dev/null
mkdir -p -- "$(dirname -- "$2")"
mkdir -- "$2"
out=$(cd -- "$2" && pwd)

export OTEL_SERVICE_NAME=petclinic
export OTEL_TRACES_EXPORTER=otlp OTEL_LOGS_EXPORTER=otlp OTEL_METRICS_EXPORTER=otlp
export OTEL_METRIC_EXPORT_INTERVAL="${OTEL_METRIC_EXPORT_INTERVAL:-1000}"
export OTEL_TRACES_SAMPLER="${OTEL_TRACES_SAMPLER:-parentbased_always_on}"
export SERVER_ADDRESS=127.0.0.1
if [[ $1 == selected ]]; then
  export SPRING_DOCKER_COMPOSE_ENABLED=false
fi

cd -- "$checkout"
exec dtel --store "$out/runs" --report-file "$out/job.json" \
  --preserve-otlp --hooks "$example/hooks" -- \
  mvn -B -ntp "-DargLine=-javaagent:\"$agent\"" "${tests[@]}" test
