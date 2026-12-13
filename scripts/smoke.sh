#!/bin/sh
# Run on each native target with a local build or extracted binary.
set -eu
bin=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
dtel() {
  env -i PATH="$PATH" DTEL_STORE="$work" "$bin" "$@"
}
actual=$(dtel --version)
echo "$actual"
if [ "$#" -gt 1 ] && [ "$actual" != "dtel $2" ]; then
  echo "expected dtel $2, got $actual" >&2
  exit 1
fi
dtel --report-file "$work/job.json" -- true
grep -q '"capture":"complete"' "$work/job.json"
dtel report > "$work/result"
grep -q '"exit_code":0' "$work/result"
echo '{"v":1,"ts":"1","signal":"log","service":"test","body":"ERROR","res":{},"attr":{}}' | dtel write
dtel --service test ERROR > "$work/result"
grep -q ERROR "$work/result"
dtel --signal log csv --fields service,body > "$work/result"
grep -q '^test,ERROR$' "$work/result"
dtel stats > "$work/result"
grep -q '"logs":1' "$work/result"

# One protobuf log with observed_time_unix_nano = 42.
if command -v curl >/dev/null 2>&1; then
  printf '\012\015\022\013\022\011\131\052\000\000\000\000\000\000\000' > "$work/log.pb"
  dtel --report-file "$work/export.json" -- sh -ec '
    curl -qfsS --max-time 5 -H "Content-Type: application/x-protobuf" \
      --data-binary "@$1" "$DTEL_ENDPOINT/v1/logs"
    "$DTEL_BIN" stats
  ' sh "$work/log.pb" > "$work/snapshot"
  grep -q '"state":"running","logs":1' "$work/snapshot"
  grep -q '"logs":1' "$work/export.json"
  dtel --signal log '"ts":"42"' > "$work/result"
  grep -q '"ts_source":"observed"' "$work/result"
else
  echo "smoke: skipped the OTLP receiver test (curl unavailable)" >&2
fi
