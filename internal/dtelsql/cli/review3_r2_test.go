package sqlcli

// Review 3 (review-codex-3.txt) R2 / doc-18 ISSUE 25: the harness
// accepts successful non-query output. The unfixed check.sh passes
// flag-position values through to the SQL binary and counts exit-0
// output as evidence:
//
//   - "mkdir -- --help" + check.sh --oo-run --help passed --help in
//     flag position to every OpenObserve command; the CLI printed
//     usage and exited 0, giving rows=? everywhere and a 15/15 PASS.
//   - DTEL_SQL=/bin/true on a valid live input gave 8/8 PASS with
//     rows=-1 on the diagnostic.
//   - a stub returning a stale or inconsistent summary was accepted.
//
// Required behavior pinned here: "--" before RUN in run_assert,
// run_phase_evidence and run_query_diag; the command status checked
// first; for assert exit 0/1 exactly one JSON summary with the
// requested expect, a canonical nonnegative decimal rows string and a
// boolean passed consistent with count, expectation and status; for
// query success the metadata header and well-formed rows before
// counting; missing, extra or inconsistent output maps to exit 2.
//
// Every test in this file fails on the unfixed harness and passes
// after the fix.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeReview3Stub writes the scripted DTEL_SQL stub. Its query
// outputs are always well-formed and satisfy the two-hop shared key,
// so the UNFIXED harness runs green; its assert behavior is selected
// by STUB_MODE:
//
//	pass          - correct consistent summary for the requested expect
//	stale-expect  - always {"expect":"nonempty","rows":"1","passed":true}
//	inconsistent - always {"expect":"nonempty","rows":"0","passed":true}
//	extra-line    - correct summary plus a second stale summary line
//	usage-text    - usage text instead of a summary
//	bad-row       - (query) error-log-links emits a row of wrong width
//	zero-key      - (query) both PetClinic outputs use the all-zero ID
//	                as the compared key (the R5 false-pass case)
//	newline-key   - (query) both PetClinic outputs use 15 hex digits
//	                plus a JSON newline escape as the compared key
//	                (the review 4 R2 anchor-boundary false-pass case)
//	sentinel-row  - (query) failed-pet-write emits a parent_id carrying
//	                $STUB_SENTINEL (the R5 unbounded-echo case)
//	many-keys     - (query) 12 writes rows and 12 parents rows with no
//	                shared key (the R5 bound_keys omission-count case)
//	lf-rows       - (assert) nonempty summaries carry rows "0\n" (a
//	                JSON newline escape) with passed true (review 4
//	                R4(a): the old numeric regex accepted the trailing
//	                LF while .rows == "0" was false)
//	two-summaries - (assert) the correct summary twice, separated by a
//	                space on ONE physical line (review 4 R4(b): the old
//	                line check passed and jq processed both texts)
//
// With STUB_LOG set, every invocation's argv is logged between
// BEGIN/END markers (one "ARG <arg>" line per argument).
func writeReview3Stub(t *testing.T) (stub, logFile string) {
	t.Helper()
	dir := t.TempDir()
	logFile = filepath.Join(dir, "argv.log")
	stub = filepath.Join(dir, "dtel-sql-stub")
	script := `#!/usr/bin/env bash
if [ -n "${STUB_LOG:-}" ]; then
  {
    echo "BEGIN"
    for a in "$@"; do echo "ARG $a"; done
    echo "END"
  } >> "$STUB_LOG"
fi
cmd="$1"; shift
case "$cmd" in
assert)
  expect=nonempty
  for a in "$@"; do
    case "$a" in
      --empty) expect=empty ;;
      --nonempty) expect=nonempty ;;
    esac
  done
  case "${STUB_MODE:-pass}" in
    stale-expect)
      echo '{"expect":"nonempty","rows":"1","passed":true}'
      ;;
    inconsistent)
      echo '{"expect":"nonempty","rows":"0","passed":true}'
      ;;
    usage-text)
      echo "usage: dtel-sql query (-f FILE | -e SQL) [options] RUN"
      echo "  dtel-sql assert (--empty | --nonempty) --require T ... RUN"
      ;;
    lf-rows)
      # review 4 R4(a): a trailing LF inside the rows string (a JSON
      # newline escape on the one physical line).
      if [ "$expect" = empty ]; then
        echo '{"expect":"empty","rows":"0","passed":true}'
      else
        echo '{"expect":"nonempty","rows":"0\n","passed":true}'
      fi
      ;;
    two-summaries)
      # review 4 R4(b): two valid summaries separated by a space on
      # ONE physical line.
      if [ "$expect" = empty ]; then
        echo '{"expect":"empty","rows":"0","passed":true} {"expect":"empty","rows":"0","passed":true}'
      else
        echo '{"expect":"nonempty","rows":"1","passed":true} {"expect":"nonempty","rows":"1","passed":true}'
      fi
      ;;
    *)
      # pass, extra-line and every query-only mode: the correct
      # consistent summary for the requested expectation.
      if [ "$expect" = empty ]; then
        echo '{"expect":"empty","rows":"0","passed":true}'
      else
        echo '{"expect":"nonempty","rows":"1","passed":true}'
      fi
      if [ "${STUB_MODE:-pass}" = "extra-line" ]; then
        echo '{"expect":"nonempty","rows":"9","passed":true}'
      fi
      ;;
  esac
  exit 0
  ;;
query)
  sql=""
  prev=""
  for a in "$@"; do
    if [ "$prev" = "-f" ]; then sql="$a"; fi
    prev="$a"
  done
  case "$sql" in
    *failed-pet-write.sql)
      echo '{"columns":["trace_id","span_id","parent_id","duration_ns"],"types":["TEXT","TEXT","TEXT","BIGINT"]}'
      case "${STUB_MODE:-pass}" in
        zero-key)
          echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7","0000000000000000","98507530"]'
          ;;
        newline-key)
          # review 4 R2: the compared key is 15 hex digits plus a JSON
          # newline escape (decoded length 16) - the anchor boundary.
          echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7","123456789012345\n","98507530"]'
          ;;
        sentinel-row)
          echo "[\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"6e4b73f0670e31c7\",\"$STUB_SENTINEL\",\"98507530\"]"
          ;;
        many-keys)
          i=1
          while [ $i -le 12 ]; do
            printf '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7","aaaaaaaaaaaa%04d","98507530"]\n' "$i"
            i=$((i + 1))
          done
          ;;
        *)
          echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7","7c6e6252280db161","98507530"]'
          ;;
      esac
      ;;
    *registration-parent.sql)
      echo '{"columns":["trace_id","span_id"],"types":["TEXT","TEXT"]}'
      case "${STUB_MODE:-pass}" in
        zero-key)
          echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","0000000000000000"]'
          ;;
        newline-key)
          # review 4 R2: the same anchor-boundary key on the parents
          # side, so the two malformed cells would match (false true).
          echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","123456789012345\n"]'
          ;;
        many-keys)
          i=1
          while [ $i -le 12 ]; do
            printf '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","bbbbbbbbbbbb%04d"]\n' "$i"
            i=$((i + 1))
          done
          ;;
        *)
          echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","7c6e6252280db161"]'
          ;;
      esac
      ;;
    *error-log-links.sql)
      echo '{"columns":["trace_id","span_id","row_order","name","status"],"types":["TEXT","TEXT","BIGINT","TEXT","TEXT"]}'
      if [ "${STUB_MODE:-pass}" = "bad-row" ]; then
        echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7"]'
      else
        echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7","5","n","ERROR"]'
      fi
      ;;
    *)
      echo '{"columns":["trace_id"],"types":["TEXT"]}'
      ;;
  esac
  exit 0
  ;;
*)
  exit 2
  ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub, logFile
}

// review3LiveFixtureCopy returns a private copy of the outage fixture
// plus a requests.ndjson binding the outage phase to the fixture's
// real trace and request span IDs (a valid simulated live input).
func review3LiveFixtureCopy(t *testing.T) string {
	t.Helper()
	dir := portCLICopyFixture(t, "sealed-openobserve-outage")
	req := `{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9","span_id":"7733093fb1b18d75"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "requests.ndjson"), []byte(req), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestReview3R2FlagPositionRunDir is the reviewer's first R2
// reproduction: in a private working directory create an empty
// directory named --help, then run check.sh --oo-run --help with
// ABSOLUTE H and DTEL_SQL paths. The unfixed harness passed --help in
// flag position to every OpenObserve command; the CLI printed usage
// and exited 0, and the harness reported a 15/15 PASS with rows=?
// and 18 supposed diagnostic rows. After the fix the run directory is
// passed behind "--" as the operand, the CLI refuses the unsealed
// directory with exit 2, and the harness maps that to exit 2.
func TestReview3R2FlagPositionRunDir(t *testing.T) {
	bin := cliHarnessBinary(t)
	work := t.TempDir()
	if err := os.Mkdir(filepath.Join(work, "--help"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ := runCheckSh(t, work, []string{"DTEL_SQL=" + bin}, "--oo-run", "--help")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (the --help directory is not usable evidence); stdout:\n%s", code, stdout)
	}
	if strings.Contains(stdout, "final: PASS") {
		t.Errorf("harness passed on the flag-position trick; stdout:\n%s", stdout)
	}
	if !strings.Contains(stdout, "ERROR") {
		t.Errorf("stdout shows no ERROR result; stdout:\n%s", stdout)
	}
}

// TestReview3R2TrueBinaryNoOutput is the reviewer's second R2
// reproduction: DTEL_SQL=/bin/true on the valid simulated live input.
// The unfixed harness gave 8/8 PASS with rows=-1 on the diagnostic
// (empty output minus one line). After the fix, exit 0 with no
// output is not evidence: every check errors and the harness exits 2.
func TestReview3R2TrueBinaryNoOutput(t *testing.T) {
	live := review3LiveFixtureCopy(t)
	code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=/bin/true"},
		"--live", live, "--phase", "outage")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (/bin/true produces no evidence); stdout:\n%s", code, stdout)
	}
	if strings.Contains(stdout, "final: PASS") {
		t.Errorf("harness passed with /bin/true as DTEL_SQL; stdout:\n%s", stdout)
	}
	if strings.Contains(stdout, "rows=-1") {
		t.Errorf("diagnostic still counts rows=-1 from empty output; stdout:\n%s", stdout)
	}
}

// TestReview3R2StubSummaries is the R2 stub battery: exit-0 output
// that is not exactly one consistent JSON summary must map to exit 2.
// Each mode leaves the query outputs well-formed, so the unfixed
// harness runs 15/15 green and these tests fail before the fix.
func TestReview3R2StubSummaries(t *testing.T) {
	stub, _ := writeReview3Stub(t)
	modes := []string{"stale-expect", "inconsistent", "extra-line", "usage-text", "bad-row"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=" + mode})
			if code != 2 {
				t.Errorf("mode %s: exit = %d, want 2 (invalid evidence output); stdout:\n%s", mode, code, stdout)
			}
			if strings.Contains(stdout, "final: PASS") {
				t.Errorf("mode %s: harness passed on invalid output; stdout:\n%s", mode, stdout)
			}
		})
	}
	// Positive control for the same stub: consistent summaries and
	// well-formed query outputs are accepted (fixture mode green).
	t.Run("pass-control", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=pass"})
		if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
			t.Errorf("mode pass: exit = %d, want 0 with final PASS; stdout:\n%s", code, stdout)
		}
	})
}

// TestReview3R2DashDashBeforeRun pins the "--" terminator: every
// assert and query invocation must pass the RUN directory as the LAST
// argument with "--" immediately before it, so a run directory whose
// name starts with '-' is the operand, never a flag.
func TestReview3R2DashDashBeforeRun(t *testing.T) {
	stub, logFile := writeReview3Stub(t)
	code, _, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=pass", "STUB_LOG=" + logFile})
	if code != 0 {
		t.Fatalf("stub run: exit = %d, want 0 (the stub emulates a passing CLI)", code)
	}
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	var invocations [][]string
	var cur []string
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == "BEGIN":
			in = true
			cur = nil
		case line == "END":
			in = false
			invocations = append(invocations, cur)
		case in && strings.HasPrefix(line, "ARG "):
			cur = append(cur, strings.TrimPrefix(line, "ARG "))
		}
	}
	if len(invocations) == 0 {
		t.Fatalf("no invocations logged")
	}
	for _, argv := range invocations {
		if len(argv) < 2 {
			t.Errorf("invocation too short: %v", argv)
			continue
		}
		if argv[0] != "assert" && argv[0] != "query" {
			t.Errorf("unexpected command in invocation: %v", argv)
		}
		if argv[len(argv)-2] != "--" {
			t.Errorf("invocation %v: want \"--\" immediately before the RUN operand (last argument %q)", argv, argv[len(argv)-1])
		}
	}
}
