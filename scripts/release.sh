#!/bin/sh
# Build binary-only release archives from the repository root.
set -eu
version=${1:-dev}
case "$version" in ''|.|..|*[!0-9A-Za-z._-]*) echo "invalid version" >&2; exit 2;; esac
out=${DTEL_OUTPUT_DIR:-$PWD/dist/$version}
case "$out" in ''|'/'|*/) echo "invalid output directory" >&2; exit 2;; esac
parent=${out%/*}
if [ "$parent" = "$out" ]; then parent=.; fi
mkdir -p "$parent"
if [ -e "$out" ] || [ -h "$out" ]; then
  echo "output $out already exists; use a clean output directory" >&2
  exit 1
fi
unset GOOS GOARCH
export CGO_ENABLED=0 LC_ALL=C GOENV=off GOWORK=off GOFLAGS='' GOEXPERIMENT='' GOAMD64=v1 GOARM64=v8.0
case "$version" in v[0-9]*) export GOTOOLCHAIN=go1.27.5 ;; esac
# Target list as space-separated os/arch pairs. Notice generation always uses
# the full seven-target union, independently of this release target list.
DTEL_TARGETS=${DTEL_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 freebsd/amd64 openbsd/amd64 netbsd/amd64}
export DTEL_TARGETS
stage=$(mktemp -d)
stage=$(CDPATH='' cd -P "$stage" && pwd)
trap 'rm -rf "$stage"' EXIT
candidate=$stage/output
mkdir "$candidate"

expected=0
names=$stage/names
seen=$stage/seen
: > "$names"
: > "$seen"
for target in $DTEL_TARGETS; do
  expected=$((expected + 1))
  case "$target" in
    linux/amd64|linux/arm64|darwin/amd64|darwin/arm64|freebsd/amd64|openbsd/amd64|netbsd/amd64) ;;
    *) echo "unsupported target $target" >&2; exit 2;;
  esac
  name=dtel-$version-${target%/*}-${target#*/}.tar.gz
  if grep -F -x -q "$name" "$seen"; then
    echo "duplicate target $target" >&2
    exit 2
  fi
  printf '%s\n' "$name" >> "$seen"
  printf '%s\n' "$name" >> "$names"
done
if [ "$expected" -eq 0 ]; then
  echo "DTEL_TARGETS is empty" >&2
  exit 2
fi
LC_ALL=C sort "$names" > "$stage/sorted-names"

go build -o "$stage/archive" scripts/archive.go
completed=$stage/completed
: > "$completed"
for target in $DTEL_TARGETS; do
  export GOOS="${target%/*}" GOARCH="${target#*/}"
  target_stage=$stage/${GOOS}-${GOARCH}
  mkdir "$target_stage"
  go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w -X main.version=$version" -o "$target_stage/dtel" .
  chmod 0755 "$target_stage/dtel"
  bytes=$(wc -c < "$target_stage/dtel")
  printf '%s %d bytes\n' "$target" "$bytes"
  if [ "$target" = linux/amd64 ] && [ "$bytes" -gt 14680064 ]; then
    echo "linux/amd64 binary exceeds 14680064 bytes; stopping without raising the limit" >&2
    exit 1
  fi
  name=dtel-$version-${GOOS}-${GOARCH}.tar.gz
  (cd "$target_stage" && "$stage/archive" dtel) > "$candidate/$name"
  test -s "$candidate/$name"
  members=$(tar -tzf "$candidate/$name")
  if [ "$members" != dtel ]; then
    echo "$name does not contain exactly literal dtel" >&2
    exit 1
  fi
  printf '%s\n' "$name" >> "$completed"
done
unset GOOS GOARCH
LC_ALL=C sort "$completed" > "$stage/completed-sorted"
cmp "$stage/sorted-names" "$stage/completed-sorted"

compute_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$@"
  else
    shasum -a 256 "$@"
  fi
}
check_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c "$@"
  else
    shasum -a 256 -c "$@"
  fi
}
(
  cd "$candidate"
  set --
  while IFS= read -r name; do set -- "$@" "$name"; done < "$stage/sorted-names"
  if [ "$#" -ne "$expected" ]; then
    echo "completed target count changed before checksums" >&2
    exit 1
  fi
  compute_sha256 "$@" > SHA256SUMS
  compute_sha256 "$@" > "$stage/recomputed"
  cmp "$stage/recomputed" SHA256SUMS
  check_sha256 SHA256SUMS
)

# SHA256SUMS is local candidate evidence, not an approved external asset list.
if [ -e "$out" ] || [ -h "$out" ]; then
  echo "output $out appeared during the build; refusing stale output" >&2
  exit 1
fi
mv "$candidate" "$out"
printf 'candidate output: %s\n' "$out"
DTEL_OUTPUT_DIR="$out" DTEL_TARGETS="$DTEL_TARGETS" sh scripts/verify.sh "$version"
