#!/bin/sh
# Keep the original dtel CLI coverage gate separate from the SQL profile.
set -eu
profile=${1:-dtel}
if [ "$#" -gt 1 ]; then
  echo "usage: sh scripts/coverage.sh [dtel|sql]" >&2
  exit 2
fi
dir=$(mktemp -d)
dir=$(CDPATH='' cd -P "$dir" && pwd)
trap 'rm -rf "$dir"' EXIT
case "$profile" in
  dtel)
    # These were all packages in the pre-SQL module. Do not add SQL or
    # notices packages to the original root-CLI coverage threshold.
    coverpkg=.,./internal/otlp,./telemetry
    output=$dir/cli.out
    set -- .
    ;;
  sql)
    coverpkg=./internal/dtelsql/...
    output=$dir/sql.out
    set -- ./internal/dtelsql/...
    for tool in jq zstd bash cp; do
      if ! command -v "$tool" >/dev/null 2>&1; then
        echo "SQL coverage requires $tool" >&2
        exit 1
      fi
    done
    if [ -z "${SEMCONV_DIR:-}" ] || [ ! -d "$SEMCONV_DIR/model" ]; then
      echo "SQL coverage requires SEMCONV_DIR with a model directory" >&2
      exit 1
    fi
    if [ -z "${DTEL_BIN:-}" ]; then
      go build -o "$dir/dtel-combined" .
      DTEL_BIN=$dir/dtel-combined
    fi
    case "$DTEL_BIN" in
      /*) ;;
      *) echo "DTEL_BIN must be an absolute path" >&2; exit 2;;
    esac
    export DTEL_BIN
    ;;
  *)
    echo "usage: sh scripts/coverage.sh [dtel|sql]" >&2
    exit 2
    ;;
esac
go test -count=1 -skip '^Fuzz' -coverpkg="$coverpkg" -coverprofile="$output" "$@"
go tool cover -func="$output" > "$dir/functions"
if [ "$profile" = dtel ]; then
  awk '
    $1 == "total:" {print; next}
    {n++}
    $3+0 == 0 {print; missed++}
    END {printf "%d functions, %d unreached through main\n", n, missed; exit (missed || !n)}
  ' "$dir/functions"
else
  # SQL coverage is reported independently. This is not the original dtel
  # threshold, strict parity, testhooks, race, fuzz or writer evidence.
  awk '
    $1 == "total:" {print; total=1; next}
    {n++}
    $3+0 == 0 {missed++}
    END {
      printf "%d SQL functions, %d unreached in this profile\n", n, missed
      exit (total && n) ? 0 : 1
    }
  ' "$dir/functions"
fi
