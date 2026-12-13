#!/bin/sh
# Verify packaged binaries on any build host. Execute only the native one.
set -eu
version=${1:-dev}
case "$version" in ''|.|..|*[!0-9A-Za-z._-]*) echo "invalid version" >&2; exit 2;; esac
out=$PWD/dist/$version
host=$(go env GOHOSTOS)-$(go env GOHOSTARCH)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
(
  cd "$out"
  if command -v sha256sum >/dev/null; then
    sha256sum -c SHA256SUMS
  else
    shasum -a 256 -c SHA256SUMS
  fi
)
executed=false
for target in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 freebsd-amd64 openbsd-amd64 netbsd-amd64; do
  name=dtel-$version-$target.tar.gz
  grep -Fq "  $name" "$out/SHA256SUMS"
  dir=$stage/$target
  mkdir "$dir"
  tar -xzf "$out/$name" -C "$dir"
  test -s "$dir/LICENSE" && test -s "$dir/THIRD_PARTY_NOTICES" || exit 1
  go version -m "$dir/dtel" > "$dir/build"
  grep -q "GOOS=${target%-*}$" "$dir/build"
  grep -q "GOARCH=${target#*-}$" "$dir/build"
  grep -q 'CGO_ENABLED=0$' "$dir/build"
  if [ "$host" = "$target" ]; then
    echo "$target: running native smoke test"
    test "$(env -i PATH="$PATH" "$dir/dtel" --version)" = "dtel $version"
    sh "$dir/smoke.sh" "$dir/dtel"
    echo "$target: passed"
    executed=true
  else
    echo "$target: build metadata verified, not executed"
  fi
done
if [ "$executed" = false ]; then
  echo "$host: checksums and build settings verified, no matching binary to run" >&2
fi
