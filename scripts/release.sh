#!/bin/sh
# Build from the repository root. No network or package manager at runtime.
set -eu
version=${1:-dev}
case "$version" in ''|.|..|*[!0-9A-Za-z._-]*) echo "invalid version" >&2; exit 2;; esac
out=$PWD/dist/$version
mkdir -p "$out"
export CGO_ENABLED=0 LC_ALL=C TZ=UTC COPYFILE_DISABLE=1
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
cp LICENSE README.md scripts/smoke.sh "$stage/"
mkdir "$stage/scripts"
cp scripts/README.md "$stage/scripts/"
root=$(go env GOROOT)
license=$root/LICENSE
if [ ! -f "$license" ]; then license=$root/../LICENSE; fi
{
  echo "Go runtime and standard library"
  cat "$license" "$root/PATENTS"
  go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' . > "$stage/deps"
  sort -u "$stage/deps" > "$stage/modules"
  while read -r name dir; do
    [ -n "$name" ] || continue
    printf '\n%s\n' "$name"
    cat "$dir/LICENSE"
    if [ -f "$dir/NOTICE" ]; then cat "$dir/NOTICE"; fi
  done < "$stage/modules"
} > "$stage/THIRD_PARTY_NOTICES"
case $(tar --version) in
  *bsdtar*) set -- --uid 0 --gid 0 --uname root --gname root ;;
  *) set -- --owner=0 --group=0 ;;
esac
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 freebsd/amd64 openbsd/amd64 netbsd/amd64; do
  export GOOS=${target%/*} GOARCH=${target#*/}
  name=dtel-$version-$GOOS-$GOARCH
  go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w -X main.version=$version" -o "$stage/dtel" .
  bytes=$(wc -c < "$stage/dtel")
  printf '%s %d bytes\n' "$target" "$bytes"
  if [ "$target" = linux/amd64 ]; then test "$bytes" -le 14680064; fi
  (cd "$stage"
    chmod 755 dtel smoke.sh
    chmod 644 LICENSE README.md scripts/README.md THIRD_PARTY_NOTICES
    touch -t 200001010000 dtel LICENSE README.md scripts/README.md THIRD_PARTY_NOTICES smoke.sh
    tar "$@" --format ustar -cf release.tar dtel LICENSE README.md scripts/README.md THIRD_PARTY_NOTICES smoke.sh
    gzip -n -c release.tar > "$out/$name.tar.gz"
  )
done
cd "$out"
if command -v sha256sum >/dev/null; then
  sha256sum dtel-*.tar.gz > SHA256SUMS
else
  shasum -a 256 dtel-*.tar.gz > SHA256SUMS
fi

cd ../..
sh scripts/verify.sh "$version"
