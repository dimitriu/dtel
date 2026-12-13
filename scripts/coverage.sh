#!/bin/sh
# Only run the CLI package's tests, instrumenting all the packages it uses.
set -eu
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
go test -count=1 -skip '^Fuzz' -coverpkg=./... -coverprofile="$dir/cli.out" .
go tool cover -func="$dir/cli.out" > "$dir/functions"
awk '
  $1 == "total:" {print; next}
  {n++}
  $3+0 == 0 {print; missed++}
  END {printf "%d functions, %d unreached through main\n", n, missed; exit (missed || !n)}
' "$dir/functions"
