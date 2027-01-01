# Formats, exports and releases

User-facing recipes: row formats, CSV and database exports, importing
OTLP JSON, and downloading a release.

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


## SQL queries and assertions

The combined binary reads one sealed run through SQL. Query rows are NDJSON;
an assert mismatch exits 1, while usage, query and output errors exit 2.

    dtel sql query -e 'SELECT row_order, sev FROM logs ORDER BY row_order' RUN
    dtel sql assert --nonempty --require logs -e 'SELECT row_order FROM logs' RUN

The first argument `sql` is reserved for SQL dispatch. Use `dtel --regexp sql`
for a regexp search and `dtel -- sql ARG ...` to execute a program named `sql`.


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
archive and its checksums. Run the block in a script or subshell. Set version
to a specific tag to pin a CI job. Each archive contains exactly one executable
named `dtel`, with mode 0755 and embedded notices. It contains no source,
testdata, docs, scripts, examples or separate notice files; the
[examples directory](../examples/README.md) is available in the source
checkout. In GitHub Actions, set `GH_TOKEN` to `${{ github.token }}` for the
download step and grant read access to repository contents.

    set -eu
    version=$(gh release view -R dimitriu/dtel --json tagName --jq .tagName)
    archive="dtel-$version-linux-amd64.tar.gz"
    gh release download "$version" -R dimitriu/dtel -p "$archive" -p SHA256SUMS
    awk -v file="$archive" '$2 == file' SHA256SUMS | sha256sum -c -
    test "$(tar -tzf "$archive")" = dtel
    tar -xzf "$archive"
    test -x ./dtel
    ./dtel --version

Run `./dtel --notices` to write the embedded license and notice texts.


## Maintainer candidate checks

Run maintainer commands from the source root and keep all build output in a
private temporary directory. This builds the actual combined root and runs the
native notice and SQL smoke checks without overwriting `./dtel`:

    candidate=$(mktemp -d)
    CGO_ENABLED=0 go build -o "$candidate/dtel" .
    sh scripts/smoke.sh "$candidate/dtel" dev

The smoke script compares `--notices` with `internal/notices/notices.txt` and
uses the sealed SQL fixture from this checkout. Its private temporary write is
only a CLI smoke check, not ISSUE-65 writer byte-stability evidence.

The generator always audits the actual non-test dependency union for all seven
release targets, independent of `DTEL_TARGETS`. After reviewing the actual
graph, initial generation may acquire normal public Go modules:

    go build -o "$candidate/notices-generator" scripts/notices.go
    "$candidate/notices-generator" -o internal/notices/notices.txt

Later verification must use the approved module cache with no network and
compare a private generated file:

    GOPROXY=off "$candidate/notices-generator" -o "$candidate/notices.txt"
    cmp internal/notices/notices.txt "$candidate/notices.txt"

The generator sorts and deduplicates logical module labels and relative
filenames, rejects conflicting duplicates, and emits no absolute host paths,
build-host names or generation timestamps in its metadata. Legal texts retain their own URLs
and dates. Any non-ASCII legal text is a hard stop for lead review; do not
strip, transliterate, escape or alter it. Embedding and CLI access implement
the selected mechanism, not a legal-sufficiency opinion.

`scripts/release.sh` requires a new output directory and `scripts/verify.sh`
rejects missing or stale entries. Each archive is checked for exact literal
`dtel` membership and mode 0755. SHA256SUMS uses sorted relative names from the
completed local target set, followed by independent recomputation and
`sha256sum -c`. It is local candidate evidence, not an approved external asset
list. Foreign binaries are inspected but never executed. A native-only focused
candidate can be built without claiming the full release matrix:

    TMPDIR="$candidate" DTEL_OUTPUT_DIR="$candidate/dist" \
      DTEL_TARGETS=linux/amd64 sh scripts/release.sh dev

The original dtel coverage gate remains separate from the SQL profile:

    sh scripts/coverage.sh
    export SEMCONV_DIR="$PWD/.ci/semantic-conventions"
    export DTEL_BIN="$candidate/dtel"
    sh scripts/coverage.sh sql

The SQL profile requires jq, zstd, bash, cp and a semantic-conventions checkout
with a `model` directory. CI pins semantic-conventions HEAD
`d48e1cefc817e186c912f3ef81f898259d273d22`, builds `DTEL_BIN` from the combined
root, names required SQL tests and fails if those focused tests skip. Default
and focused testhooks legs do not claim the full strict, race, fuzz,
cross-target, writer or reproducibility matrix.

