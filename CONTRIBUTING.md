# Contributing to dtel

Maintainer documentation: running the test suite and cutting releases.
User documentation lives in the [README](README.md), the
[reference](REFERENCE.md), the [examples](examples/README.md) and
[scripts/README.md](scripts/README.md) (row formats, export recipes and
downloading a release).

## Testing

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

The [jq test report](testdata/jq/JQ-REPORT.md) includes 22 shell
pipelines and instructions for comparing them with DuckDB or Python.
The [SQL catalogue](testdata/jq/JQ-REPORT-clickstack-catalogue.md)
lists the ClickStack queries behind those comparisons.

The capture benchmark posts batches of 1,000 synthetic log records.
Tail time runs from just before the producer exits until dtel returns.

    go test -run '^$' -bench Capture -benchtime=30x .
    DTEL_BENCH_ROWS=10000000 go test -run '^$' -bench Capture -benchtime=1x .

## Release archives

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
