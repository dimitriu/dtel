#!/bin/sh
# Run on each native target with a local build or extracted binary.
set -eu
bin=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
dtel() {
  env -i PATH="$PATH" DTEL_STORE="$work" "$bin" "$@"
}
dtel --version
dtel --report-file "$work/job.json" -- true
grep -q '"capture":"complete"' "$work/job.json"
dtel report | grep -q '"exit_code":0'
echo '{"v":1,"ts":"1","signal":"log","service":"test","body":"ERROR","res":{},"attr":{}}' | dtel write
dtel --service test ERROR | grep -q ERROR
dtel --signal log csv --fields service,body | grep -q '^test,ERROR$'
dtel compact | grep -q '"logs":1'
