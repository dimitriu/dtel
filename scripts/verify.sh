#!/bin/sh
# Verify binary-only candidate archives and execute only the native target.
set -eu
export LC_ALL=C
# Build helper tools for the host even when the caller used cross-build flags.
unset GOOS GOARCH
version=${1:-dev}
case "$version" in ''|.|..|*[!0-9A-Za-z._-]*) echo "invalid version" >&2; exit 2;; esac
DTEL_TARGETS=${DTEL_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 freebsd/amd64 openbsd/amd64 netbsd/amd64}
out=${DTEL_OUTPUT_DIR:-$PWD/dist/$version}
case "$out" in ''|'/'|*/) echo "invalid output directory" >&2; exit 2;; esac
if [ ! -d "$out" ]; then
  echo "candidate output $out is not a directory" >&2
  exit 1
fi
out=$(CDPATH='' cd -P "$out" && pwd)
root=$PWD
notices=$root/internal/notices/notices.txt
host=$(go env GOHOSTOS)-$(go env GOHOSTARCH)
stage=$(mktemp -d)
stage=$(CDPATH='' cd -P "$stage" && pwd)
trap 'rm -rf "$stage"' EXIT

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
{
  cat "$stage/sorted-names"
  printf '%s\n' SHA256SUMS
} | LC_ALL=C sort > "$stage/expected-entries"
(cd "$out" && ls -A) | LC_ALL=C sort > "$stage/actual-entries"
if ! cmp "$stage/expected-entries" "$stage/actual-entries"; then
  echo "candidate output contains missing or stale entries" >&2
  exit 1
fi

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
  cd "$out"
  set --
  while IFS= read -r name; do set -- "$@" "$name"; done < "$stage/sorted-names"
  if [ "$#" -ne "$expected" ]; then
    echo "expected $expected checksums, found $#" >&2
    exit 1
  fi
  compute_sha256 "$@" > "$stage/recomputed"
  cmp "$stage/recomputed" SHA256SUMS
  check_sha256 SHA256SUMS
)

# Reproducibility verification uses the approved cache without network access.
go build -o "$stage/notices-generator" scripts/notices.go
GOPROXY=off "$stage/notices-generator" -o "$stage/notices.generated"
cmp "$notices" "$stage/notices.generated"
go build -o "$stage/linkcheck" scripts/linkcheck.go
"$stage/linkcheck" "$root"

executed=false
for target in $DTEL_TARGETS; do
  goos=${target%/*}
  goarch=${target#*/}
  target_name=$goos-$goarch
  name=dtel-$version-$target_name.tar.gz
  archive=$out/$name
  members=$(tar -tzf "$archive")
  if [ "$members" != dtel ]; then
    echo "$name does not contain exactly literal dtel" >&2
    exit 1
  fi
  tar -tvzf "$archive" > "$stage/listing"
  if [ "$(wc -l < "$stage/listing")" -ne 1 ]; then
    echo "$name has more than one tar header" >&2
    exit 1
  fi
  archive_mode=$(awk 'NR == 1 {print $1}' "$stage/listing")
  if [ "$archive_mode" != '-rwxr-xr-x' ]; then
    echo "$name has mode $archive_mode instead of 0755" >&2
    exit 1
  fi
  dir=$stage/$target_name
  mkdir "$dir"
  tar -xzf "$archive" -C "$dir"
  test -f "$dir/dtel"
  test -x "$dir/dtel"
  if extracted_mode=$(stat -c '%a' "$dir/dtel" 2>/dev/null); then
    :
  else
    extracted_mode=$(stat -f '%Lp' "$dir/dtel")
  fi
  if [ "$extracted_mode" != 755 ]; then
    echo "$name extracted with mode $extracted_mode instead of 755" >&2
    exit 1
  fi
  go version -m "$dir/dtel" > "$dir/build"
  grep -q "GOOS=$goos$" "$dir/build"
  grep -q "GOARCH=$goarch$" "$dir/build"
  grep -q 'CGO_ENABLED=0$' "$dir/build"
  if [ "$host" = "$target_name" ]; then
    echo "$target_name: running native notice comparison and smoke test"
    "$dir/dtel" --notices > "$stage/native-notices"
    cmp "$notices" "$stage/native-notices"
    sh "$root/scripts/smoke.sh" "$dir/dtel" "$version"
    echo "$target_name: passed"
    executed=true
  else
    echo "$target_name: archive and build metadata verified, foreign binary not executed"
  fi
done
if [ "$executed" = false ]; then
  echo "$host: checksums and build settings verified, no matching binary to run" >&2
fi
