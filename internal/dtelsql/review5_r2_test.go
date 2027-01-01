package dtelsql

// Review 5 R2-R4 shared root-test helpers and the R2 SQL/harness
// controls. Every real-evidence control starts with a committed full
// capture, then uses dtel slice | jq mutate | dtel write into a fresh
// private VALID store and copies requests.ndjson beside the import.
// Committed captures and fixture-src generators are never edited.
// Expected rows are recomputed from raw zstd files with jq, independently
// of the driver, and the new join is exercised through both direct and
// prepared database paths.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const review5R2LinkedLogsSQL = "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.trace_id = ?"

// review5RootReimport makes one fresh private valid re-import and copies
// the source request side file exactly as the card-40 helpers do.
func review5RootReimport(t *testing.T, src, filter string) string {
	t.Helper()
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	original := port40CtrlSlice(t, dtel, src)
	mutated := filepath.Join(t.TempDir(), "mutated.ndjson")
	port40CtrlApplyJQ(t, jq, filter, original, mutated)
	run := port40CtrlReimport(t, dtel, mutated)
	review5RootCopyRequests(t, src, run)
	return run
}

func review5RootCopyRequests(t *testing.T, src, run string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(src, "requests.ndjson"))
	if err != nil {
		t.Fatalf("read source requests.ndjson: %v", err)
	}
	if err := os.WriteFile(filepath.Join(run, "requests.ndjson"), data, 0o644); err != nil {
		t.Fatalf("copy requests.ndjson: %v", err)
	}
}

// review5RootWriteRequests applies a jq mutation to the side file of a
// fresh re-import. slurp selects jq -sc for array-wide reverse/reuse
// controls; ordinary request mutations use jq -c.
func review5RootWriteRequests(t *testing.T, run, src, filter string, slurp bool) {
	t.Helper()
	jq := portRequireJQ(t)
	args := []string{"-c"}
	if slurp {
		args[0] = "-sc"
	}
	args = append(args, filter, filepath.Join(src, "requests.ndjson"))
	cmd := exec.Command(jq, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("jq requests mutation: %v\n%s", err, errBuf.String())
	}
	if out.Len() == 0 {
		t.Fatal("jq requests mutation emitted no request lines")
	}
	if err := os.WriteFile(filepath.Join(run, "requests.ndjson"), out.Bytes(), 0o644); err != nil {
		t.Fatalf("write mutated requests.ndjson: %v", err)
	}
}

func review5RootHarness(t *testing.T, run, mode string) (int, string, string) {
	t.Helper()
	return port40RunCheckSh(t, "", []string{"DTEL_SQL=" + port40HarnessBinary(t)},
		"--full-capture", run, "--mode", mode)
}

func review5RootRequireNoChecks(t *testing.T, stdout string) {
	t.Helper()
	if strings.Contains(stdout, "ok       ") || strings.Contains(stdout, "diag     ") ||
		strings.Contains(stdout, "MISMATCH") || strings.Contains(stdout, "ERROR    ") {
		t.Errorf("derivation failure ran or reported SQL checks before exiting; stdout:\n%s", stdout)
	}
}

// review5RootRawLinkedRows independently restates the new SQL join over
// raw zstd rows. The left log capture order and right span capture order
// match the documented join iteration order; row_order is the one-based
// log line number, not a driver-produced value.
func review5RootRawLinkedRows(t *testing.T, run, trace string) [][]any {
	t.Helper()
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	logs := port40CtrlRaw(t, zstd, run, "logs")
	spans := port40CtrlRaw(t, zstd, run, "spans")
	const filter = `[ $l | to_entries[] | .key as $i | .value as $log
		| select($log.trace_id != null and $log.span_id != null)
		| select($log.trace_id == $t)
		| $s[] as $span
		| select($span.trace_id != null and $span.span_id != null)
		| select($span.trace_id == $log.trace_id and $span.span_id == $log.span_id)
		| [($i + 1 | tostring)] ] | .[]`
	return port40CtrlJQRows(t, jq, "-n", "-c", "--arg", "t", trace,
		"--slurpfile", "l", logs, "--slurpfile", "s", spans, filter)
}

func review5RootRawSignalCount(t *testing.T, run, signal, trace, predicate string) int64 {
	t.Helper()
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	raw := port40CtrlRaw(t, zstd, run, signal)
	return port40MatrixJQInt(t, jq, "-s", "--arg", "t", trace,
		"[.[] | select(.trace_id == $t and "+predicate+")] | length", raw)
}

// TestReview5R2LinkedLogQueryDirectPrepared proves the exact new SQL
// shape on real baseline and incident rows through both driver paths.
// The independent raw join is non-vacuous (four rows on each successful
// phase), and a valid wrong trace proves the zero case is data-driven.
func TestReview5R2LinkedLogQueryDirectPrepared(t *testing.T) {
	for _, tc := range []struct {
		name       string
		run        string
		trace      string
		wrongTrace string
	}{
		{"baseline-healthy", port40OOBaseline, port40BaselineTrace, port40HealthyTrace},
		{"incident-healthy", port40OOIncident, port40HealthyTrace, port40BaselineTrace},
		{"incident-recovery", port40OOIncident, port40RecoveryTrace, port40BaselineTrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := port40RunDir(t, tc.run)
			db := attrOpenDB(t, dir)
			want := review5RootRawLinkedRows(t, dir, tc.trace)
			if len(want) != 4 {
				t.Fatalf("independent raw linked-log count = %d, want 4; rows %v", len(want), want)
			}
			got := portQueryBoth(t, db, review5R2LinkedLogsSQL, tc.trace)
			if !rowsEqual(got, want) {
				t.Errorf("direct/prepared linked logs = %v, want independent raw rows %v", portNormRows(got), portNormRows(want))
			}

			wrongWant := review5RootRawLinkedRows(t, dir, tc.wrongTrace)
			if len(wrongWant) != 0 {
				t.Fatalf("wrong-trace raw control returned %d rows, want zero", len(wrongWant))
			}
			if got := portQueryBoth(t, db, review5R2LinkedLogsSQL, tc.wrongTrace); len(got) != 0 {
				t.Errorf("wrong-trace direct/prepared linked logs = %v, want zero", portNormRows(got))
			}
		})
	}
}

// TestReview5R2HarnessSuccessEvidenceControls drives the real check.sh
// entry point on fresh private re-imports. Orphaned logs and one error
// log/span are well-formed mismatches (1); removing the phase's logs is
// unusable evidence (2), while the intact re-import remains a positive
// control with the new linked-log and zero-error checks.
func TestReview5R2HarnessSuccessEvidenceControls(t *testing.T) {
	src := port40RunDir(t, port40OOBaseline)
	trace := port40BaselineTrace

	t.Run("intact-reimport", func(t *testing.T) {
		run := review5RootReimport(t, src, ".")
		code, stdout, stderr := review5RootHarness(t, run, "baseline")
		if code != 0 {
			t.Fatalf("intact re-import: exit %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, want := range []string{
			"ok       phase-evidence/healthy rows=4",
			"ok       healthy/linked-logs rows=4",
			"ok       healthy/error-logs rows=0",
			"ok       healthy/error-spans rows=0",
			"== summary: 13 ok, 0 mismatch, 0 error ==",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("intact re-import output missing %q; stdout:\n%s", want, stdout)
			}
		}
	})

	t.Run("orphaned-logs-are-mismatch", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="log" and .trace_id==%q then .span_id="aaaaaaaaaaaaaaaa" else . end`, trace)
		run := review5RootReimport(t, src, filter)
		if n := review5RootRawSignalCount(t, run, "logs", trace, "true"); n != 4 {
			t.Fatalf("orphan control no longer has four captured phase logs: %d", n)
		}
		if rows := review5RootRawLinkedRows(t, run, trace); len(rows) != 0 {
			t.Fatalf("orphan control independently has %d linked rows, want zero", len(rows))
		}
		code, stdout, stderr := review5RootHarness(t, run, "baseline")
		if code != 1 || !strings.Contains(stdout, "MISMATCH healthy/linked-logs") ||
			!strings.Contains(stdout, "ok       phase-evidence/healthy rows=4") {
			t.Errorf("orphaned logs: exit %d, want 1 with phase evidence intact and linked-log mismatch\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})

	t.Run("one-error-log-is-mismatch", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="log" and .trace_id==%q and .span_id=="fc5d1513b42fb527" and .body=="BuildReport started" then .sev_num=17 else . end`, trace)
		run := review5RootReimport(t, src, filter)
		if n := review5RootRawSignalCount(t, run, "logs", trace, ".sev_num != null and .sev_num >= 17"); n != 1 {
			t.Fatalf("independent raw error-log count = %d, want exactly one", n)
		}
		code, stdout, stderr := review5RootHarness(t, run, "baseline")
		if code != 1 || !strings.Contains(stdout, "MISMATCH healthy/error-logs") {
			t.Errorf("one error log: exit %d, want 1 with zero-error mismatch\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})

	t.Run("one-error-span-is-mismatch", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="span" and .trace_id==%q and .span_id=="fc5d1513b42fb527" then .status="ERROR" else . end`, trace)
		run := review5RootReimport(t, src, filter)
		if n := review5RootRawSignalCount(t, run, "spans", trace, `.status == "ERROR"`); n != 1 {
			t.Fatalf("independent raw error-span count = %d, want exactly one", n)
		}
		code, stdout, stderr := review5RootHarness(t, run, "baseline")
		if code != 1 || !strings.Contains(stdout, "MISMATCH healthy/error-spans") {
			t.Errorf("one ERROR span: exit %d, want 1 with zero-error mismatch\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})

	t.Run("missing-phase-logs-are-unusable", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="log" and .trace_id==%q then empty else . end`, trace)
		run := review5RootReimport(t, src, filter)
		if n := review5RootRawSignalCount(t, run, "logs", trace, "true"); n != 0 {
			t.Fatalf("missing-phase control still has %d phase logs, want zero", n)
		}
		code, stdout, stderr := review5RootHarness(t, run, "baseline")
		if code != 2 || !strings.Contains(stdout, "ERROR    phase-evidence/healthy") ||
			!strings.Contains(stdout, "missing phase is unusable input") {
			t.Errorf("missing phase logs: exit %d, want 2 with phase-evidence error\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})
}

// TestReview5R2IncidentSharedSuccessControls proves that the same
// sampled-success function protects incident healthy and recovery, not
// just the baseline caller. Each mutation starts from a fresh import of
// the real incident capture.
func TestReview5R2IncidentSharedSuccessControls(t *testing.T) {
	src := port40RunDir(t, port40OOIncident)

	t.Run("healthy-orphaned-logs", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="log" and .trace_id==%q then .span_id="aaaaaaaaaaaaaaaa" else . end`, port40HealthyTrace)
		run := review5RootReimport(t, src, filter)
		code, stdout, stderr := review5RootHarness(t, run, "incident")
		if code != 1 || !strings.Contains(stdout, "MISMATCH healthy/linked-logs") ||
			!strings.Contains(stdout, "ok       phase-evidence/healthy rows=4") {
			t.Errorf("incident healthy orphan control: exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})

	t.Run("recovery-one-error-log", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="log" and .trace_id==%q and .span_id=="4b8ab69b1011be43" and .body=="BuildReport started" then .sev_num=17 else . end`, port40RecoveryTrace)
		run := review5RootReimport(t, src, filter)
		if n := review5RootRawSignalCount(t, run, "logs", port40RecoveryTrace, ".sev_num != null and .sev_num >= 17"); n != 1 {
			t.Fatalf("independent recovery error-log count = %d, want one", n)
		}
		code, stdout, stderr := review5RootHarness(t, run, "incident")
		if code != 1 || !strings.Contains(stdout, "MISMATCH recovery/error-logs") {
			t.Errorf("incident recovery error control: exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})

	t.Run("recovery-one-error-span", func(t *testing.T) {
		filter := fmt.Sprintf(`if .signal=="span" and .trace_id==%q and .span_id=="4b8ab69b1011be43" then .status="ERROR" else . end`, port40RecoveryTrace)
		run := review5RootReimport(t, src, filter)
		code, stdout, stderr := review5RootHarness(t, run, "incident")
		if code != 1 || !strings.Contains(stdout, "MISMATCH recovery/error-spans") {
			t.Errorf("incident recovery ERROR-span control: exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})
}
