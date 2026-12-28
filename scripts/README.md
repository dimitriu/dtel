# Formats, exports and releases

User-facing recipes: row formats, CSV and database exports, importing
OTLP JSON, and downloading a release. Maintainer documentation (testing,
release process) is in [CONTRIBUTING.md](../CONTRIBUTING.md).

## Export recipes

Select one capture and choose the columns before exporting. Use text for
timestamps and identifiers to keep every digit. CSV preserves formula
prefixes such as =, +, - and @, as well as embedded NUL bytes. Import
untrusted data as text with spreadsheet formulas disabled.

    run=$(jq -er '.directory' job.json)
    dtel -f "$run" csv --signal log --fields ts,service,trace_id,body > records.csv

In a new SQLite database, declare each column as TEXT to keep leading
zeros and numeric-looking strings. The SQLite shell can truncate a field
at a NUL byte. The comparison below stops the import if it finds one
and leaves records.csv unchanged.

    LC_ALL=C tr -d '\000' < records.csv | cmp records.csv - &&
      sqlite3 -bail run.db 'CREATE TABLE logs(ts TEXT, service TEXT, trace_id TEXT, body TEXT)' \
        '.import --csv --skip 1 records.csv logs'

dtel quotes empty, missing and null fields as empty strings. To preserve
those strings in Parquet, disable quoted nulls in DuckDB.

    duckdb :memory: -c "COPY (
      SELECT * FROM read_csv('records.csv', header=true,
        all_varchar=true, allow_quoted_nulls=false)
    ) TO 'records.parquet' (FORMAT PARQUET)"

[PostgreSQL text columns](https://www.postgresql.org/docs/current/datatype-character.html)
cannot store NUL bytes. If removing those bytes is acceptable, create
a separate copy for PostgreSQL.

    LC_ALL=C tr -d '\000' < records.csv > postgres.csv

Run these commands in psql from the directory containing postgres.csv.

    CREATE TEMP TABLE logs(ts text, service text, trace_id text, body text);
    \copy logs FROM 'postgres.csv' WITH (FORMAT csv, HEADER true)
    SELECT * FROM logs;


## Spreadsheet export

For a copy intended for reading, prefix each value with its field name.
This keeps a formula prefix in the data away from the start of the cell.
The original capture stays unchanged.

    dtel slice --signal log "$run" |
      jq -r '["ts=\(.ts)", "service=\(.service)", "body=\(.body)"] | @csv' > review.csv

Keep formula evaluation disabled for untrusted data. Spreadsheet programs
vary in how they handle [CSV formulas](https://owasp.org/www-community/attacks/CSV_Injection).


## Row formats

Each line of dtel NDJSON is a UTF-8 object with case-sensitive field
names. Use v=1, signal (log, span or metric), ts (a decimal string of
signed Unix nanoseconds without a plus sign or leading zeros), and
objects for res and attr. For example,

    {"v":1,"signal":"log","ts":"42","service":"checkout","body":"ok","res":{},"attr":{}}

When converting OTLP, dtel uses base64 strings for bytes and strings for
non-finite numbers. Integer metric samples are strings. Integer attributes
and log bodies are JSON numbers, so use a reader that preserves 64-bit
integers. For duplicate attribute keys, the last value wins. A span with
no end time uses the receiver's time.


## Import an OTLP JSON request

To try dtel without an instrumented application, import a log into a
temporary store. The search reads only that store.

    sample=$(mktemp -d)
    dtel --store "$sample" write --format otlp-json <<'EOF'
    {
      "resourceLogs": [{
        "resource": {
          "attributes": [
            {"key": "service.name", "value": {"stringValue": "checkout"}}
          ]
        },
        "scopeLogs": [{
          "logRecords": [{
            "timeUnixNano": "1797076800000000000",
            "severityText": "ERROR",
            "body": {"stringValue": "Payment timeout"}
          }]
        }]
      }]
    }
    EOF

    dtel --store "$sample" --service checkout 'Payment timeout' |
      dtel csv --fields signal,service,body -

The output includes the header and one matching record.

    signal,service,body
    log,checkout,Payment timeout


## Download a release

In an empty directory on Linux amd64, use the GitHub CLI to download one
archive and its checksums. Run the block in a script or subshell.
Set version to a specific tag to pin a CI job. The full archive includes
the samples starting with v0.1.4. Earlier releases require a separate
copy of the [examples directory](../examples/README.md). In GitHub
Actions, set `GH_TOKEN` to `${{ github.token }}` for the download step
and grant read access to repository contents.

    set -eu
    version=$(gh release view -R dimitriu/dtel --json tagName --jq .tagName)
    archive="dtel-$version-linux-amd64.tar.gz"
    gh release download "$version" -R dimitriu/dtel -p "$archive" -p SHA256SUMS
    awk -v file="$archive" '$2 == file' SHA256SUMS | sha256sum -c -
    tar -xzf "$archive"
    ./dtel --version


