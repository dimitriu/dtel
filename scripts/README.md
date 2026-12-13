# Export recipes

Select one capture and choose the columns before exporting. Use text for
timestamps and identifiers to keep every digit.

    run=$(jq -er '.directory' job.json)
    dtel -f "$run" csv --signal log --fields ts,service,trace_id,body > records.csv

SQLite can create a table from the header in a new database.

    sqlite3 run.db '.import --csv records.csv logs'

dtel quotes empty, missing and null fields as empty strings. To preserve
those strings in Parquet, disable quoted nulls in DuckDB.

    duckdb :memory: -c "COPY (
      SELECT * FROM read_csv('records.csv', header=true,
        all_varchar=true, allow_quoted_nulls=false)
    ) TO 'records.parquet' (FORMAT PARQUET)"

To query a temporary table in an existing PostgreSQL session, run
these commands in psql from the directory containing records.csv.

    CREATE TEMP TABLE logs(ts text, service text, trace_id text, body text);
    \copy logs FROM 'records.csv' WITH (FORMAT csv, HEADER true)
    SELECT * FROM logs;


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

From the repository root, use Go 1.26 or later. The race detector needs
a supported host and a C compiler.

    go vet ./...
    go test -count=1 ./...
    CGO_ENABLED=1 go test -race -count=1 ./...
    sh scripts/coverage.sh
    go test -run '^$' -fuzz '^FuzzParse$' -fuzztime 5s .
    go test -run '^$' -fuzz '^FuzzBatch$' -fuzztime 5s .

The coverage script runs the CLI suite through main and lists any
production function that the suite never reached. It excludes the
fuzzers, which run in-process for coverage feedback.

The integration tests are opt-in locally. They need the .NET 11 SDK with NuGet access
or cached packages, or the database tools on PATH. The export test uses
duckdb, sqlite3, initdb, pg_ctl and psql. Run it as a non-root user.
It starts a temporary PostgreSQL instance on a private Unix socket.

    DTEL_TEST_DOTNET=1 go test -count=1 -run '^TestDotnet$' .
    DTEL_TEST_EXPORTS=1 go test -count=1 -run '^TestDestinations$' .

The capture benchmark posts batches of 1,000 synthetic log records.
Tail time runs from just before the producer exits until dtel returns.

    go test -run '^$' -bench Capture -benchtime=30x .
    DTEL_BENCH_ROWS=10000000 go test -run '^$' -bench Capture -benchtime=1x .


# Release archives

GitHub runs the suite when a merge commit lands on main. For a release,
sign the merge commit and tag it, then push both refs together. A tag
pushed on its own does not start a workflow.

    git merge --no-ff -S release-branch
    git tag -s vX.Y.Z -m "dtel vX.Y.Z"
    git push --atomic origin main refs/tags/vX.Y.Z

Build and verify all seven archives, or repeat just the verification.

    sh scripts/release.sh dev
    sh scripts/verify.sh dev

Each archive in dist/dev is named dtel-dev-TARGET.tar.gz. The targets
are linux-amd64, linux-arm64, darwin-amd64, darwin-arm64, freebsd-amd64,
openbsd-amd64 and netbsd-amd64. Darwin means macOS.

Verification checks SHA256SUMS and reads each binary's build settings
with go version -m. The script runs only the host's matching binary.

To test another target, copy its verified archive to a matching machine
or VM. For example, on FreeBSD amd64, run the following in a fresh
directory containing the archive. Go is unnecessary on that machine.

    tar -xzf dtel-dev-freebsd-amd64.tar.gz
    sh smoke.sh ./dtel

The smoke test checks the version, wraps a command, reads its report,
imports a log, searches it, exports CSV and checks stats. When curl is
available it also sends a protobuf export to the local receiver. It
uses a temporary store and exits with status zero on success.
