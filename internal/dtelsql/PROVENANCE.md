# SQL driver source provenance

## Source and grant

- Approved production source commit:
  d755487146522fbfb2295af65d94aa4b31fe7ac4.
- Driver integration record at the time of copying:
  390e0c9529fc53f7c4aa4b31fe7ac4 (documentation-only changes after the
  approved source baseline).
- Before copying, `git diff --exit-code d755487146522fbfb2295af65d94aa4b31fe7ac4..HEAD -- "*.go" "testdata/**"`
  returned 0 with no output. The copy came from a clean `git archive` of
  d755487146522fbfb2295af65d94aa4b31fe7ac4, not from the working tree.
- GOAL.md decision 24 records the user's explicit grant of the driver
  SOURCE, TESTS and TESTDATA under 0BSD for copying into dimitriu/dtel.
  The accompanying LICENSE file is the exact BSD Zero Clause License text
  used by dimitriu/dtel. Third-party dependency notices are a separate
  release integration concern.

## Copied scope

The archive copy contains 92 root production/test Go files, three files from
internal/assertctx and internal/closehook, 34 cmd/dtel-sql production/test Go
files, and all 209 testdata files (1,699,847 bytes). Layout changes are:

- Root `*.go` -> `internal/dtelsql/*.go` (package dtelsql unchanged).
- `internal/assertctx` -> `internal/dtelsql/assertctx`.
- `internal/closehook` -> `internal/dtelsql/closehook`.
- `cmd/dtel-sql/*.go` -> `internal/dtelsql/cli/*.go`.
- `testdata` -> `internal/dtelsql/testdata`, complete and byte-identical.

Excluded material includes .git, docs, reviews, GOAL.md, LEDGER.md, README,
binaries, cmd/dtelcat, cmd/poc, and the driver's go.mod/go.sum. Requirements
are merged into the one root dtel module; no nested module is copied. Every
copied file was compared byte-for-byte with the archive immediately after
copying, before any rewrite.

## Mechanical rewrites

Exactly eight import strings were rewritten, with no other driver import
changes:

- Two `"dtelsql/internal/assertctx"` imports ->
  `"github.com/dimitriu/dtel/internal/dtelsql/assertctx"`.
- Four `"dtelsql/internal/closehook"` imports ->
  `"github.com/dimitriu/dtel/internal/dtelsql/closehook"`.
- Two `"dtelsql"` imports ->
  `"github.com/dimitriu/dtel/internal/dtelsql"`.

All 34 copied CLI production/test files changed their package declaration
from `main` to `sqlcli`. The CLI main file became the exported Main adapter;
the combined root owns os.Exit and dispatches only exact argv[1] == `sql`
after its existing argv[0] watcher check. Signal notification, separate
SIGINT/SIGTERM status observation, SIGPIPE registration, cleanup, and the
unexported in-process run path are preserved.

No `dtelsql: ...` error string, `dtel-sql: ...` diagnostic, registered
database/sql driver name `dtel`, `sql.Open` call, query semantic, golden
diagnostic, or testdata byte was intentionally rewritten. In particular,
the complete testdata copy remains byte-identical to the approved archive,
including its original captured text and binary fixtures.

## Wave-1 test and module adaptations

- Seven CLI testdata path joins changed from `filepath.Join("..", "..",
  "testdata", ...)` to `filepath.Join("..", "testdata", ...)` in main_test.go,
  port_card33_test.go, port_card37_test.go and review3_r1_test.go. Root driver
  testdata paths did not change.
- CLI default and testhooks subprocess helpers now build the actual combined
  module root with GOMAXPROCS=2 and an explicit -o in a test-owned temporary
  directory. Direct subprocess helpers prepend the exact `sql` argument.
  Check.sh callers instead receive a shell-quoted wrapper of the form
  `exec '<combined-path>' sql "$@"`; wrapper directories contain spaces to
  exercise quoting. The additional root-driver port_card40_harness_test.go
  standalone build was converted to the same combined-root/wrapper model.
- Six machine-local `/home/vlad/src/dtel/dtel` DTEL_BIN fallbacks and one
  machine-local SEMCONV_DIR fallback were removed from copied tests. Tests use
  an explicit environment override or PATH. Local candidate and pinned
  semantic-conventions paths are invocation environment only, not release
  defaults. No test build output targets the preserved reference binary.
- Root main gained the sqlcli import and exact-first-argument dispatch. Root
  help lists SQL but not notices. The pre-existing non-ASCII em dash in the
  edited options.go help heading was mechanically replaced by an ASCII hyphen.
  Focused root dispatch tests and existing help/invalid-CLI expectations were
  extended for the wave-1 contract.
- The root go.mod started at go 1.27.0 with the merged dtel and approved driver
  requirements. `GOTOOLCHAIN=go1.27.5 go mod tidy` generated go.sum and selected
  the final MVS graph; sums were not handwritten. There is no replace,
  workspace, toolchain directive or nested module. Notable selected versions
  include compress v1.21.0, Vitess v0.24.6, grpc v1.85.0, x/sys v0.50.0,
  x/net v0.64.0, x/text v0.44.0 and grpc-gateway/v2 v2.34.0.

No embedded notices, `dtel --notices`, suite command, SQL example/CI changes,
release workflow changes, or fresh capture fixtures were added in wave 1.

## Lead gate 1 and capture ruling

- GOAL.md decision 25 (2026-12-31) exempts immutable captured evidence from
  the plain-ASCII rule. All 209 testdata files remain byte-identical,
  including eight UTF-8 OpenObserve workload logs. Authored source, docs and
  scripts remain ASCII; the pre-existing help-heading em dash normalization
  to a hyphen is accepted under that ruling.
- The lead independently built /home/vlad/tmp/dtel-card43/lead-gate1/
  dtel-combined with Go 1.27.5 and release-shaped flags. It is byte-identical
  to the wave-1 candidate: 13,881,504 bytes, SHA-256
  7888df525a4776fb781533c6d9ac220c9130bf3afa90aa1dda5b01bd199281ae.
  This is preliminary pending notices and final reproducibility.
- Direct clean-archive checks passed: all testdata files and the 0BSD LICENSE
  are byte-identical; normalized production comparison passed for 18 root
  files and five CLI files, with only the intentional CLI Main adapter
  excluded. The lead also reran focused root dispatch tests and independent
  query/assert/error/version/help/regexp/forced-program smoke checks; see
  /home/vlad/tmp/dtel-card43/lead-gate1/smoke.
- Agent-run full-suite evidence and all unrun wave-2 gates are recorded in
  the driver repository's doc/27-combined-integration-issues.md. This gate
  does not claim release readiness or publication approval.
