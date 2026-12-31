#!/bin/sh
# Run on each native target with a local build or extracted binary. Run from
# a source checkout so the embedded notices and sealed SQL fixture are available.
set -eu
bin=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
script_dir=$(CDPATH='' cd -P "$(dirname "$0")" && pwd)
notices=$script_dir/../internal/notices/notices.txt
fixture=$script_dir/../internal/dtelsql/testdata/sealed-logs-spans-metrics
test -s "$notices"
test -s "$fixture/manifest.json"
dtel() {
  env -i PATH="$PATH" DTEL_STORE="$work" "$bin" "$@"
}
actual=$(dtel --version)
echo "$actual"
if [ "$#" -gt 1 ] && [ "$actual" != "dtel $2" ]; then
  echo "expected dtel $2, got $actual" >&2
  exit 1
fi

dtel --notices > "$work/notices"
cmp "$notices" "$work/notices"

dtel --report-file "$work/job.json" -- true
grep -q '"capture":"complete"' "$work/job.json"
dtel report > "$work/result"
grep -q '"exit_code":0' "$work/result"
# This private write is only a CLI smoke test, not ISSUE-65 writer evidence.
echo '{"v":1,"ts":"1","signal":"log","service":"test","body":"ERROR","res":{},"attr":{}}' | dtel write
dtel --service test ERROR > "$work/result"
grep -q ERROR "$work/result"
dtel --signal log csv --fields service,body > "$work/result"
grep -q '^test,ERROR$' "$work/result"
dtel stats > "$work/result"
grep -q '"logs":1' "$work/result"

dtel sql query -e 'SELECT row_order, sev FROM logs ORDER BY row_order' "$fixture" > "$work/sql-query"
cat > "$work/sql-query-want" <<'EOF'
{"columns":["row_order","sev"],"types":["BIGINT","TEXT"]}
["1","ERROR"]
["2","INFO"]
["3","ERROR"]
EOF
cmp "$work/sql-query-want" "$work/sql-query"

dtel sql assert --nonempty --require logs -e 'SELECT row_order FROM logs' "$fixture" > "$work/sql-assert"
printf '%s\n' '{"expect":"nonempty","rows":"3","passed":true}' > "$work/sql-assert-want"
cmp "$work/sql-assert-want" "$work/sql-assert"
if dtel sql assert --empty --require logs -e 'SELECT row_order FROM logs' "$fixture" > "$work/sql-mismatch"; then
  echo "SQL assert mismatch returned success" >&2
  exit 1
else
  status=$?
fi
if [ "$status" -ne 1 ]; then
  echo "SQL assert mismatch returned $status, expected 1" >&2
  exit 1
fi
printf '%s\n' '{"expect":"empty","rows":"3","passed":false}' > "$work/sql-mismatch-want"
cmp "$work/sql-mismatch-want" "$work/sql-mismatch"

if dtel sql query -e 'SELECT row_order FROM logs' "$work/missing" > "$work/sql-error-out" 2> "$work/sql-error"; then
  echo "SQL query error returned success" >&2
  exit 1
else
  status=$?
fi
if [ "$status" -ne 2 ] || [ -s "$work/sql-error-out" ]; then
  echo "SQL query error returned $status with unexpected stdout" >&2
  exit 1
fi
grep -q '^dtel-sql: ' "$work/sql-error"

# One protobuf log with observed_time_unix_nano = 42.
if command -v curl >/dev/null 2>&1; then
  printf '\012\015\022\013\022\011\131\052\000\000\000\000\000\000\000' > "$work/log.pb"
  # The child shell intentionally expands these variables after dtel starts it.
  # shellcheck disable=SC2016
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
