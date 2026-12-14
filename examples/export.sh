#!/usr/bin/env bash
# Produce one artifact in a fresh directory, or submit the original batches.
set -euo pipefail
umask 077
if (( $# != 3 )); then
  echo "usage: $0 RUN OUTDIR {ndjson|zstd|csv|spreadsheet|sqlite|duckdb|parquet|postgres|archive|replay}" >&2
  exit 2
fi
# Export the entire run even when the caller has set interactive filters.
unset DTEL_SIGNAL DTEL_SERVICE DTEL_TRACE DTEL_FROM DTEL_TO DTEL_LIMIT DTEL_REGEXP
unset CDPATH
run=$(cd -P -- "$1" && pwd -P)
if [[ $3 == archive ]]; then
  parent=$(cd -P -- "$(dirname -- "$2")" && pwd -P)
  # Different spellings can refer to the same directory on macOS.
  while [[ -n $parent ]]; do
    if [[ $parent -ef $run ]]; then
      echo 'choose a destination outside the run' >&2
      exit 2
    fi
    parent=${parent%/*}
  done
fi
mkdir -- "$2"
cd -P -- "$2"
dtel report "$run" > report.json
dtel stats "$run" > stats.json

spans() {
  dtel csv --signal span --fields ts,service,trace_id,span_id,parent_id,name,duration_ns,status "$run" > spans.csv
}

case $3 in
  ndjson) dtel slice "$run" > rows.ndjson ;;
  zstd) dtel slice "$run" | zstd -q -T1 -o rows.ndjson.zst ;;
  csv) spans ;;
  spreadsheet)
    dtel slice --signal log "$run" |
      jq -r '["ts=\(.ts)", "service=\(.service)", "severity=\(.sev)", "body=\(.body)"] | @csv' > review.csv
    ;;
  sqlite|postgres)
    spans
    # SQLite's CLI can truncate at a NUL. PostgreSQL text rejects it.
    # Both commands only read spans.csv.
    # shellcheck disable=SC2094
    if ! LC_ALL=C tr -d '\000' < spans.csv | cmp -s spans.csv -; then
      echo "NUL in spans.csv; use NDJSON instead" >&2
      exit 1
    fi
    schema='CREATE TABLE spans(ts text, service text, trace_id text, span_id text,
      parent_id text, name text, duration_ns text, status text)'
    if [[ $3 == sqlite ]]; then
      sqlite3 -bail spans.db "$schema" '.import --csv --skip 1 spans.csv spans' \
        'SELECT service, count(*) FROM spans GROUP BY service;'
    else
      : "${PGDATABASE:?select a scratch database with PGDATABASE}"
      psql -X -v ON_ERROR_STOP=1 --single-transaction -c "$schema" \
        -c "\\copy spans FROM 'spans.csv' WITH (FORMAT csv, HEADER true)" \
        -c 'SELECT service, count(*) FROM spans GROUP BY service;'
    fi
    ;;
  duckdb|parquet)
    spans
    src="read_csv('spans.csv', header=true, all_varchar=true, allow_quoted_nulls=false)"
    if [[ $3 == parquet ]]; then
      duckdb :memory: -c "COPY (SELECT * FROM $src) TO 'spans.parquet' (FORMAT PARQUET)"
    else
      duckdb spans.duckdb -c "CREATE TABLE spans AS SELECT * FROM $src;
        SELECT service, count(*) AS error_spans, max(try_cast(duration_ns AS BIGINT))/1e6 AS max_ms
        FROM spans WHERE status = 'ERROR' GROUP BY service"
    fi
    ;;
  archive)
    tar -czf run.tar.gz -C "$(dirname "$run")" -- "$(basename "$run")"
    ;;
  replay)
    dtel submit --from-batch 1 --endpoint "${COLLECTOR_URL:?set COLLECTOR_URL to a collector base URL}" "$run"
    ;;
  *) echo "unknown export: $3" >&2; exit 2 ;;
esac
