# Export recipes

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


# Spreadsheet export

For a copy intended for reading, prefix each value with its field name.
This keeps a formula prefix in the data away from the start of the cell.
The original capture stays unchanged.

    dtel slice --signal log "$run" |
      jq -r '["ts=\(.ts)", "service=\(.service)", "body=\(.body)"] | @csv' > review.csv

Keep formula evaluation disabled for untrusted data. Spreadsheet programs
vary in how they handle [CSV formulas](https://owasp.org/www-community/attacks/CSV_Injection).


# Row formats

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


# Import an OTLP JSON request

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


# Testing

Run these checks from the repository root with Go 1.26 or later.
Both lint commands must pass with golangci-lint 2.15.0. The second
covers the standalone archive builder, which ./... skips.
The race detector needs a supported host and a C compiler.

    golangci-lint run ./...
    golangci-lint run scripts/archive.go
    go vet ./...
    go test -count=1 ./...
    CGO_ENABLED=1 go test -race -count=1 ./...
    sh scripts/coverage.sh
    go test -run '^$' -fuzz '^FuzzParse$' -fuzztime 5s .
    go test -run '^$' -fuzz '^FuzzBatch$' -fuzztime 5s .

The coverage script runs the CLI suite through main and lists any
production function that the suite never reached. It excludes the
fuzzers, which run in-process for coverage feedback.

The integration tests are opt-in locally. TestExamples uses Bash, jq 1.7
or newer and the bundled samples. It checks the scripts and queries
without downloading either application. TestDotnet needs the .NET 11 SDK
with NuGet access or cached packages. TestDestinations uses duckdb,
sqlite3, initdb, pg_ctl and psql. Run it as a non-root user. It starts
a temporary PostgreSQL instance on a private Unix socket.

    DTEL_TEST_EXAMPLES=1 go test -count=1 -run '^TestExamples$' .
    DTEL_TEST_DOTNET=1 go test -count=1 -run '^TestDotnet$' .
    DTEL_TEST_EXPORTS=1 go test -count=1 -run '^TestDestinations$' .

On macOS, put the system Bash first to check the PetClinic launcher
under Bash 3.2 and exercise archive aliases on a case-insensitive volume.

    PATH="/usr/bin:/bin:$PATH" DTEL_TEST_EXAMPLES=1 go test -count=1 -run '^TestExamples$' .

The [jq test report](../testdata/jq/JQ-REPORT.md) includes 22 shell
pipelines and instructions for comparing them with DuckDB or Python.
The [SQL catalogue](../testdata/jq/JQ-REPORT-clickstack-catalogue.md)
lists the ClickStack queries behind those comparisons.

The capture benchmark posts batches of 1,000 synthetic log records.
Tail time runs from just before the producer exits until dtel returns.

    go test -run '^$' -bench Capture -benchtime=30x .
    DTEL_BENCH_ROWS=10000000 go test -run '^$' -bench Capture -benchtime=1x .


# Download a release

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


# Release archives

To validate a branch already on GitHub, dispatch the full suite manually.
Manual runs use read-only permissions and cannot publish. Omit version
for a dev build, or pass the intended version to test the release files
before creating a tag.

    gh workflow run release.yml --ref release-branch -f version=v0.1.3

Automatic checks run on merge commits at the tip of main. Direct pushes,
fast-forwards and squash merges skip them. Push the merge first and wait
for all seven targets, the native test suite and integrations to pass.

    git merge --no-ff -S release-branch
    git push origin main

Before tagging, run the versioned checks on the merge and confirm the
successful run's commit matches MERGE_SHA. Substitute the intended
version for vX.Y.Z throughout.

    gh workflow run release.yml --ref main -f version=vX.Y.Z

Sign the tag on that exact commit with migration notes in its message.
A tag push alone starts no workflow. Rerun all jobs on the original
main push to rebuild, verify and publish the tagged version.

    git tag -s vX.Y.Z MERGE_SHA
    git push origin refs/tags/vX.Y.Z
    gh run rerun MAIN_RUN_ID

GitHub [accepts reruns for 30 days](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs).
Build artifacts expire after one day. Rerun all jobs to recreate them.
Reruns verify existing assets. If a code change is needed after tagging,
use a new version.

Build all seven archives with the release toolchain, or repeat just
the verification. Versioned builds select Go 1.27.5 automatically.

    GOTOOLCHAIN=go1.27.5 sh scripts/release.sh dev
    sh scripts/verify.sh dev

Each archive in dist/dev is named dtel-dev-TARGET.tar.gz. The targets
are linux-amd64, linux-arm64, darwin-amd64, darwin-arm64, freebsd-amd64,
openbsd-amd64 and netbsd-amd64. Darwin means macOS.

The release builder includes only the example files named in
`scripts/examples.txt`. Add new walkthrough files there. Keep generated
captures and dependency directories outside the checkout. Verification
checks that the example scripts and hooks are executable.

Verification requires exactly seven archives, checks SHA256SUMS and
reads each binary's build settings with go version -m. Locally it runs
the smoke test only for the host's matching binary.

GitHub builds the archives once per full run. Linux and macOS
runners and FreeBSD, OpenBSD and NetBSD guests check the packaged
version and run the smoke test with curl. The BSD guests also run the
cross-compiled CLI tests, including the terminal and signal tests.
Only a tagged merge can publish the validated archives.

To test another target, copy its verified archive to a matching machine
or VM. For example, on FreeBSD amd64, run the following in a fresh
directory containing the archive. Go is unnecessary on that machine.

    tar -xzf dtel-dev-freebsd-amd64.tar.gz
    sh smoke.sh ./dtel dev

The smoke test checks the version against its second argument, wraps a
command, reads its report, imports a log, searches it, exports CSV and
checks stats. With curl available, it also sends a protobuf export to
the local receiver. It uses a temporary store and exits zero on success.
