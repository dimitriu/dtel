#!/bin/sh
# Build from the repository root. No network or package manager at runtime.
set -eu
version=${1:-dev}
case "$version" in ''|.|..|*[!0-9A-Za-z._-]*) echo "invalid version" >&2; exit 2;; esac
out=$PWD/dist/$version
mkdir -p "$out"
unset GOOS GOARCH
export CGO_ENABLED=0 LC_ALL=C GOENV=off GOWORK=off GOFLAGS='' GOEXPERIMENT='' GOAMD64=v1 GOARM64=v8.0
case "$version" in v[0-9]*) export GOTOOLCHAIN=go1.27.5 ;; esac
# Target list as space-separated os/arch pairs. Defaults to all seven;
# CI and the macOS build narrow it by setting DTEL_TARGETS. Exported so
# the verify.sh call at the end inherits the same list.
DTEL_TARGETS=${DTEL_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 freebsd/amd64 openbsd/amd64 netbsd/amd64}
export DTEL_TARGETS
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
cp LICENSE README.md REFERENCE.md scripts/smoke.sh "$stage/"
mkdir "$stage/scripts"
cp scripts/README.md "$stage/scripts/"
mkdir -p "$stage/testdata/jq"
cp testdata/jq/JQ-REPORT-clickstack-catalogue.md "$stage/testdata/jq/"
# Stage only the documented examples, never local captures or build output.
set --
while IFS= read -r file; do
  mkdir -p "$stage/${file%/*}"
  cp "$file" "$stage/$file"
  set -- "$@" "$file"
done < scripts/examples.txt
root=$(go env GOROOT)
license=$root/LICENSE
if [ ! -f "$license" ]; then license=$root/../LICENSE; fi
go build -o "$stage/archive" scripts/archive.go
for target in $DTEL_TARGETS; do
  export GOOS=${target%/*} GOARCH=${target#*/}
  go list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' . > "$stage/deps"
  sort -u "$stage/deps" > "$stage/modules"
  {
    echo "Go runtime and standard library"
    cat "$license" "$root/PATENTS"
    while read -r name dir; do
      [ -n "$name" ] || continue
      printf '\n%s\n' "$name"
      cat "$dir/LICENSE"
      if [ -f "$dir/NOTICE" ]; then cat "$dir/NOTICE"; fi
      if [ -f "$dir/PATENTS" ]; then cat "$dir/PATENTS"; fi
      case "$name" in
        github.com/klauspost/compress@*)
          for file in internal/snapref/LICENSE zstd/internal/xxhash/LICENSE.txt; do
            printf '\n%s\n' "$file"
            cat "$dir/$file"
          done
          ;;
      esac
    done < "$stage/modules"
  } > "$stage/THIRD_PARTY_NOTICES"
  name=dtel-$version-$GOOS-$GOARCH
  go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w -X main.version=$version" -o "$stage/dtel" .
  bytes=$(wc -c < "$stage/dtel")
  printf '%s %d bytes\n' "$target" "$bytes"
  if [ "$target" = linux/amd64 ]; then test "$bytes" -le 14680064; fi
  (cd "$stage" && ./archive dtel LICENSE README.md REFERENCE.md scripts/README.md testdata/jq/JQ-REPORT*.md THIRD_PARTY_NOTICES smoke.sh "$@") > "$out/$name.tar.gz"
done
cd "$out"
set -- $DTEL_TARGETS
expected=$#
set -- dtel-*.tar.gz
if [ "$#" -ne "$expected" ]; then
  echo "expected $expected archives in $out, found $# - use a clean output directory" >&2
  exit 1
fi
if command -v sha256sum >/dev/null; then
  sha256sum "$@" > SHA256SUMS
else
  shasum -a 256 "$@" > SHA256SUMS
fi

cd ../..
sh scripts/verify.sh "$version"
