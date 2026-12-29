#!/bin/sh
# Verify packaged binaries and documentation on any build host.
# Execute only the native binary.
set -eu
# The caller may export GOOS/GOARCH for cross builds (scripts/release.sh
# does). This script executes the native binary, so build its tools for
# the host regardless of the inherited environment.
unset GOOS GOARCH
version=${1:-dev}
case "$version" in ''|.|..|*[!0-9A-Za-z._-]*) echo "invalid version" >&2; exit 2;; esac
# Same target list as release.sh (os/arch pairs); inherited when called
# from it, defaulted here for standalone runs.
DTEL_TARGETS=${DTEL_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 freebsd/amd64 openbsd/amd64 netbsd/amd64}
out=$PWD/dist/$version
host=$(go env GOHOSTOS)-$(go env GOHOSTARCH)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
(
  cd "$out"
  export LC_ALL=C
  set -- $DTEL_TARGETS
  expected=$#
  set -- dtel-*.tar.gz
  if [ "$#" -ne "$expected" ]; then
    echo "expected $expected release archives, found $#" >&2
    exit 1
  fi
  if command -v sha256sum >/dev/null; then
    sha256sum "$@" > "$stage/checksums"
  else
    shasum -a 256 "$@" > "$stage/checksums"
  fi
  cmp "$stage/checksums" SHA256SUMS
)
# The archive ships a subset of the checkout, so documentation links must
# resolve against the packaged files, not only against the repository.
go build -o "$stage/linkcheck" scripts/linkcheck.go
docdir=$stage/doccheck
mkdir "$docdir"
# Any archive carries the same documentation; take the first one so this
# works for narrowed target lists (e.g. a darwin/arm64-only macOS build).
set -- "$out"/dtel-*.tar.gz
tar -xzf "$1" -C "$docdir"
"$stage/linkcheck" "$docdir"
executed=false
for t in $DTEL_TARGETS; do
  target=${t%/*}-${t#*/}
  name=dtel-$version-$target.tar.gz
  grep -Fq "  $name" "$out/SHA256SUMS"
  dir=$stage/$target
  mkdir "$dir"
  tar -xzf "$out/$name" -C "$dir"
  test -s "$dir/LICENSE" && test -s "$dir/THIRD_PARTY_NOTICES" || exit 1
  grep -Fxq 'internal/snapref/LICENSE' "$dir/THIRD_PARTY_NOTICES"
  grep -Fxq 'zstd/internal/xxhash/LICENSE.txt' "$dir/THIRD_PARTY_NOTICES"
  test -s "$dir/README.md"
  test -s "$dir/REFERENCE.md"
  test -s "$dir/scripts/README.md"
  test -s "$dir/testdata/jq/JQ-REPORT-clickstack-catalogue.md"
  while IFS= read -r file; do
    test -s "$dir/$file"
    case "$file" in *.sh|*/hooks/*) test -x "$dir/$file" ;; esac
  done < scripts/examples.txt
  go version -m "$dir/dtel" > "$dir/build"
  grep -q "GOOS=${target%-*}$" "$dir/build"
  grep -q "GOARCH=${target#*-}$" "$dir/build"
  grep -q 'CGO_ENABLED=0$' "$dir/build"
  if [ "$host" = "$target" ]; then
    echo "$target: running native smoke test"
    sh "$dir/smoke.sh" "$dir/dtel" "$version"
    # Exercise the bundled captures without the application toolchains.
    for sample in openobserve/outage petclinic/registration; do
      env -i PATH="$PATH" "$dir/dtel" stats "$dir/examples/$sample.ndjson" > "$stage/stats"
      grep -Eq '"span_errors":[1-9]' "$stage/stats"
    done
    echo "$target: passed"
    executed=true
  else
    echo "$target: build metadata verified, not executed"
  fi
done
if [ "$executed" = false ]; then
  echo "$host: checksums and build settings verified, no matching binary to run" >&2
fi
