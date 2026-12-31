package sqlcli

// Review 5 R2-R4 shared cmd-test helpers and R2 built-CLI controls.
// Real-evidence cases use fresh PRIVATE VALID dtel slice | jq mutate |
// dtel write imports of committed full captures, with requests.ndjson
// copied beside each import. Raw zstd/jq recomputation supplies expected
// values independently of dtel-sql output.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	review5CLILinkedLogsSQL = "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.trace_id = ?"
	review5CLIBaselineTrace = "b9ee40fedefc11178cd6c126325d530e"
	review5CLIBaselineCorr  = "dtel-healthy-8b1242ddc59e6a71e98a06b6652c5754"
)

func review5CLIJSONString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err) // strings always marshal; keep filter construction total
	}
	return string(encoded)
}

func review5CLIReimport(t *testing.T, src, filter string) string {
	t.Helper()
	dtel := portCLIRequireDtel(t)
	jq := portCLIRequireJQ(t)
	original := port40CLISlice(t, dtel, src)
	mutated := filepath.Join(t.TempDir(), "mutated.ndjson")
	port40CLIMutateApply(t, jq, filter, original, mutated)
	run := port40CLIImport(t, dtel, mutated)
	review5CLICopyRequests(t, src, run)
	return run
}

func review5CLICopyRequests(t *testing.T, src, run string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(src, "requests.ndjson"))
	if err != nil {
		t.Fatalf("read source requests.ndjson: %v", err)
	}
	if err := os.WriteFile(filepath.Join(run, "requests.ndjson"), data, 0o644); err != nil {
		t.Fatalf("copy requests.ndjson: %v", err)
	}
}

func review5CLIWriteRequests(t *testing.T, run, src, filter string, slurp bool) {
	t.Helper()
	jq := portCLIRequireJQ(t)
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

func review5CLIRunFC(t *testing.T, run, mode string) (int, string, string) {
	t.Helper()
	return runCheckSh(t, "", []string{"DTEL_SQL=" + cliHarnessBinary(t)},
		"--full-capture", run, "--mode", mode)
}

func review5CLIRequireNoChecks(t *testing.T, stdout string) {
	t.Helper()
	if strings.Contains(stdout, "ok       ") || strings.Contains(stdout, "diag     ") ||
		strings.Contains(stdout, "MISMATCH") || strings.Contains(stdout, "ERROR    ") {
		t.Errorf("derivation failure ran or reported SQL checks before exiting; stdout:\n%s", stdout)
	}
}

func review5CLIZstd(t *testing.T) string {
	t.Helper()
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		if portCLIStrict() {
			t.Fatalf("zstd unavailable but DTEL_SQL_PARITY_STRICT=1: raw independent controls require it")
		}
		t.Skip("zstd unavailable; skipping raw independent recomputation")
	}
	return zstd
}

func review5CLIRaw(t *testing.T, run, signal string) string {
	t.Helper()
	src := filepath.Join(run, signal+".ndjson.zst")
	out, err := exec.Command(review5CLIZstd(t), "-dc", src).Output()
	if err != nil {
		t.Fatalf("zstd -dc %s: %v", src, err)
	}
	dst := filepath.Join(t.TempDir(), signal+".ndjson")
	if err := os.WriteFile(dst, out, 0o644); err != nil {
		t.Fatalf("write raw %s: %v", dst, err)
	}
	return dst
}

// review5CLIRawLinkedRows independently restates the R2 join over raw
// zstd rows and returns the CLI's decimal-string row_order projection.
func review5CLIRawLinkedRows(t *testing.T, run, trace string) [][]string {
	t.Helper()
	jq := portCLIRequireJQ(t)
	logs := review5CLIRaw(t, run, "logs")
	spans := review5CLIRaw(t, run, "spans")
	const filter = `[ $l | to_entries[] | .key as $i | .value as $log
		| select($log.trace_id != null and $log.span_id != null)
		| select($log.trace_id == $t)
		| $s[] as $span
		| select($span.trace_id != null and $span.span_id != null)
		| select($span.trace_id == $log.trace_id and $span.span_id == $log.span_id)
		| [($i + 1 | tostring)] ] | .[]`
	return port40CLIJQStrings(t, jq, "-n", "-c", "--arg", "t", trace,
		"--slurpfile", "l", logs, "--slurpfile", "s", spans, filter)
}

func review5CLIRawCount(t *testing.T, run, signal, trace, predicate string) int {
	t.Helper()
	jq := portCLIRequireJQ(t)
	raw := review5CLIRaw(t, run, signal)
	return port40CLIJQInt(t, jq, "-s", "--arg", "t", trace,
		"[.[] | select(.trace_id == $t and "+predicate+")] | length", raw)
}

// TestReview5R2LinkedLogCLIAndHarnessControls proves the new shape via
// the built CLI query/assert and via check.sh on a fresh intact import,
// then checks the negative/zero/missing-evidence exit distinctions.
func TestReview5R2LinkedLogCLIAndHarnessControls(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-baseline")
	trace := review5CLIBaselineTrace

	t.Run("intact-direct-cli-and-harness", func(t *testing.T) {
		run := review5CLIReimport(t, src, ".")
		wantRows := review5CLIRawLinkedRows(t, run, trace)
		if len(wantRows) != 4 {
			t.Fatalf("independent raw linked rows = %d, want 4", len(wantRows))
		}
		code, stdout, stderr := runSubprocess(t, "query", "--text", trace,
			"-e", review5CLILinkedLogsSQL, run)
		if code != 0 {
			t.Fatalf("linked-log query: exit %d, stderr %s", code, stderr)
		}
		wantQuery := port40CLIQueryText(t, []string{"row_order"}, []string{"BIGINT"}, wantRows)
		if stdout != wantQuery {
			t.Errorf("linked-log query output = %q, want independent raw output %q", stdout, wantQuery)
		}
		port40CLIAssertSummary(t, 0, "nonempty", "4", true,
			"assert", "--require", "logs", "--require", "spans", "--nonempty",
			"--text", trace, "-e", review5CLILinkedLogsSQL, run)

		code, stdout, stderr = review5CLIRunFC(t, run, "baseline")
		if code != 0 || !strings.Contains(stdout, "ok       healthy/linked-logs rows=4") ||
			!strings.Contains(stdout, "== summary: 13 ok, 0 mismatch, 0 error ==") {
			t.Errorf("intact harness: exit %d, want 0 with new checks\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})

	for _, tc := range []struct {
		name       string
		filter     string
		wantCode   int
		wantResult string
	}{
		{
			name:       "orphaned-logs",
			filter:     fmt.Sprintf(`if .signal=="log" and .trace_id==%s then .span_id="aaaaaaaaaaaaaaaa" else . end`, review5CLIJSONString(trace)),
			wantCode:   1,
			wantResult: "MISMATCH healthy/linked-logs",
		},
		{
			name:       "one-error-log",
			filter:     fmt.Sprintf(`if .signal=="log" and .trace_id==%s and .span_id=="fc5d1513b42fb527" and .body=="BuildReport started" then .sev_num=17 else . end`, review5CLIJSONString(trace)),
			wantCode:   1,
			wantResult: "MISMATCH healthy/error-logs",
		},
		{
			name:       "one-error-span",
			filter:     fmt.Sprintf(`if .signal=="span" and .trace_id==%s and .span_id=="fc5d1513b42fb527" then .status="ERROR" else . end`, review5CLIJSONString(trace)),
			wantCode:   1,
			wantResult: "MISMATCH healthy/error-spans",
		},
		{
			name:       "missing-phase-logs",
			filter:     fmt.Sprintf(`if .signal=="log" and .trace_id==%s then empty else . end`, review5CLIJSONString(trace)),
			wantCode:   2,
			wantResult: "ERROR    phase-evidence/healthy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := review5CLIReimport(t, src, tc.filter)
			code, stdout, stderr := review5CLIRunFC(t, run, "baseline")
			if code != tc.wantCode || !strings.Contains(stdout, tc.wantResult) {
				t.Errorf("exit %d, want %d and result %q\nstdout:\n%s\nstderr:\n%s", code, tc.wantCode, tc.wantResult, stdout, stderr)
			}
		})
	}
}
