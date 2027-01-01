package sqlcli

import (
	"context"
	"os"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// report.json validation (doc/15 sketch 2)
// ---------------------------------------------------------------------------

// TestValidateReport is the evidence-validation battery: a valid base
// report passes (with null, zero and nonzero exit_code preserved and
// never interpreted), and every malformed variant is rejected.
func TestValidateReport(t *testing.T) {
	// validRun builds a scratch run whose report matches its content.
	validRun := func(t *testing.T, logs, spans, metrics int, extra map[string]any) string {
		t.Helper()
		content := ""
		for i := 0; i < logs; i++ {
			content += logLine("179707680000000000"+string(rune('1'+i)), "")
		}
		spansContent := ""
		for i := 0; i < spans; i++ {
			spansContent += spanLine("179707680000000000"+string(rune('1'+i)), "")
		}
		metricsContent := ""
		for i := 0; i < metrics; i++ {
			metricsContent += metricLine("179707680000000000"+string(rune('1'+i)), `,"val":"5"`)
		}
		signals := map[string]string{}
		listed := []string{}
		if logs > 0 {
			signals["log"] = content
			listed = append(listed, "log")
		}
		if spans > 0 {
			signals["span"] = spansContent
			listed = append(listed, "span")
		}
		if metrics > 0 {
			signals["metric"] = metricsContent
			listed = append(listed, "metric")
		}
		dir := writeScratchRun(t, signals, listed)
		overrides := map[string]any{"logs": logs, "spans": spans, "metrics": metrics}
		for k, v := range extra {
			overrides[k] = v
		}
		writeReport(t, dir, overrides)
		return dir
	}

	// Valid variants: null exit_code (a dtel write import), zero and
	// nonzero exit_code (a failed command with intact evidence),
	// optional fields present, unknown extra fields ignored.
	valid := []struct {
		name  string
		extra map[string]any
	}{
		{"null exit_code", map[string]any{"exit_code": nil}},
		{"zero exit_code", map[string]any{"exit_code": 0}},
		{"failed command exit_code", map[string]any{"exit_code": 1}},
		{"optional fields present", map[string]any{"parent_id": "p", "otlp_sha256": "abc", "hook_failed": false, "supervision_failed": false, "interrupted_by": nil}},
		{"unknown extra field", map[string]any{"future_field": 42}},
	}
	for _, tc := range valid {
		t.Run("valid: "+tc.name, func(t *testing.T) {
			dir := validRun(t, 2, 1, 1, tc.extra)
			rep, err := validateReport(dir)
			if err != nil {
				t.Fatalf("validateReport: %v", err)
			}
			if rep.logs != 2 || rep.spans != 1 || rep.metrics != 1 {
				t.Errorf("counts = %+v, want 2/1/1", rep)
			}
		})
	}

	// Malformed variants: each must be rejected.
	bad := []struct {
		name    string
		mutate  func(t *testing.T, dir string)
		wantErr string
	}{
		{"missing report", func(t *testing.T, dir string) { removeReport(t, dir) }, "reading report.json"},
		{"bad JSON", func(t *testing.T, dir string) { writeRawReport(t, dir, "{not json") }, "parsing report.json"},
		{"trailing data", func(t *testing.T, dir string) { writeRawReport(t, dir, "{} {}") }, "parsing report.json"},
		{"not an object", func(t *testing.T, dir string) { writeRawReport(t, dir, "[1,2]") }, "expected a JSON object"},
		{"version missing", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"version": omit}) }, "required field \"version\" is missing"},
		{"version 2", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"version": 2}) }, "must be the number 1"},
		{"version string", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"version": "1"}) }, "must be the number 1"},
		{"id missing", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"id": omit}) }, "required field \"id\" is missing"},
		{"id wrong type", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"id": 5}) }, "must be a string"},
		{"directory missing", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"directory": omit}) }, "required field \"directory\" is missing"},
		{"started bad format", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"started": "yesterday"}) }, "RFC3339Nano"},
		{"finished wrong type", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"finished": 5}) }, "must be a string"},
		{"duration_ms missing", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"duration_ms": omit}) }, "required field \"duration_ms\" is missing"},
		{"duration_ms float", func(t *testing.T, dir string) {
			writeRawReport(t, dir, `{"version":1,"id":"x","directory":"d","started":"2026-12-29T00:00:00Z","finished":"2026-12-29T00:00:01Z","duration_ms":1.5,"exit_code":null,"capture":"complete","logs":0,"spans":0,"metrics":0,"rejected_requests":0}`)
		}, "duration_ms"},
		{"exit_code missing", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"exit_code": omit}) }, "required field \"exit_code\" is missing"},
		{"exit_code float", func(t *testing.T, dir string) {
			writeRawReport(t, dir, `{"version":1,"id":"x","directory":"d","started":"2026-12-29T00:00:00Z","finished":"2026-12-29T00:00:01Z","duration_ms":1,"exit_code":1.5,"capture":"complete","logs":0,"spans":0,"metrics":0,"rejected_requests":0}`)
		}, "exit_code"},
		{"exit_code string", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"exit_code": "0"}) }, "exit_code"},
		{"capture incomplete", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"capture": "incomplete"}) }, "capture"},
		{"capture wrong type", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"capture": 1}) }, "must be a string"},
		{"logs count absent", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"logs": omit}) }, "required field \"logs\" is missing"},
		{"spans count absent", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"spans": omit}) }, "required field \"spans\" is missing"},
		{"metrics count absent", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"metrics": omit}) }, "required field \"metrics\" is missing"},
		{"rejected absent", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"rejected_requests": omit}) }, "required field \"rejected_requests\" is missing"},
		{"count as string", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"logs": "3"}) }, "logs"},
		{"count fractional", func(t *testing.T, dir string) {
			writeRawReport(t, dir, `{"version":1,"id":"x","directory":"d","started":"2026-12-29T00:00:00Z","finished":"2026-12-29T00:00:01Z","duration_ms":1,"exit_code":null,"capture":"complete","logs":1.5,"spans":0,"metrics":0,"rejected_requests":0}`)
		}, "logs"},
		{"count negative", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"logs": -1}) }, "nonnegative"},
		{"rejected nonzero", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"rejected_requests": 1}) }, "rejected_requests"},
		{"interrupted", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"interrupted_by": 2}) }, "interrupted_by"},
		{"hook failed", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"hook_failed": true}) }, "hook_failed"},
		{"hook failed wrong type", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"hook_failed": "yes"}) }, "hook_failed"},
		{"supervision failed", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"supervision_failed": true}) }, "supervision_failed"},
		{"parent_id wrong type", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"parent_id": 7}) }, "parent_id"},
		{"otlp_sha256 wrong type", func(t *testing.T, dir string) { writeReport(t, dir, map[string]any{"otlp_sha256": 7}) }, "otlp_sha256"},
	}
	for _, tc := range bad {
		t.Run("bad: "+tc.name, func(t *testing.T) {
			dir := validRun(t, 1, 0, 0, nil)
			tc.mutate(t, dir)
			_, err := validateReport(dir)
			if err == nil {
				t.Fatalf("validateReport succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// removeReport deletes report.json from a scratch run.
func removeReport(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(dir + "/report.json"); err != nil {
		t.Fatalf("removeReport: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Count reconciliation (doc/15 sketch 2, card 23 rules)
// ---------------------------------------------------------------------------

// TestReconcileCounts proves the report counts are reconciled against
// one full envelope scan per signal, with card 23's manifest
// membership and file-presence rules.
func TestReconcileCounts(t *testing.T) {
	ctx := context.Background()

	// Matching counts pass.
	dir := writeScratchRun(t, map[string]string{
		"log":    logLine("1797076800000000001", "") + logLine("1797076800000000002", ""),
		"span":   spanLine("1797076800000000001", ""),
		"metric": metricLine("1797076800000000001", `,"val":"5"`),
	}, []string{"log", "span", "metric"})
	writeReport(t, dir, map[string]any{"logs": 2, "spans": 1, "metrics": 1})
	rep, err := validateReport(dir)
	if err != nil {
		t.Fatalf("validateReport: %v", err)
	}
	counts, err := reconcileCounts(ctx, dir, rep)
	if err != nil {
		t.Fatalf("reconcileCounts: %v", err)
	}
	if counts["log"] != 2 || counts["span"] != 1 || counts["metric"] != 1 {
		t.Errorf("counts = %v", counts)
	}

	// Count mismatch in either direction is unusable evidence.
	for _, tc := range []struct {
		name string
		logs int
	}{
		{"report overstates", 5},
		{"report understates", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "") + logLine("1797076800000000002", "")}, []string{"log"})
			writeReport(t, d, map[string]any{"logs": tc.logs})
			r, err := validateReport(d)
			if err != nil {
				t.Fatalf("validateReport: %v", err)
			}
			if _, err := reconcileCounts(ctx, d, r); err == nil {
				t.Errorf("reconcileCounts succeeded, want count mismatch error")
			} else if !strings.Contains(err.Error(), "count mismatch") {
				t.Errorf("error = %q, want count mismatch", err.Error())
			}
		})
	}

	// Manifest membership: an UNLISTED signal counts zero rows even
	// when a stale data file with rows sits in the directory, and a
	// report claiming zero for it still reconciles.
	t.Run("stale unlisted file counts zero", func(t *testing.T) {
		d := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "")}, []string{})
		writeReport(t, d, map[string]any{"logs": 0})
		r, err := validateReport(d)
		if err != nil {
			t.Fatalf("validateReport: %v", err)
		}
		counts, err := reconcileCounts(ctx, d, r)
		if err != nil {
			t.Fatalf("reconcileCounts: %v", err)
		}
		if counts["log"] != 0 {
			t.Errorf("unlisted signal counted %d rows, want 0", counts["log"])
		}
	})

	// File presence: a LISTED signal whose file is missing is a
	// damaged run and an error.
	t.Run("listed signal missing file", func(t *testing.T) {
		d := writeScratchRun(t, map[string]string{}, []string{"span"})
		writeReport(t, d, map[string]any{"spans": 0})
		r, err := validateReport(d)
		if err != nil {
			t.Fatalf("validateReport: %v", err)
		}
		if _, err := reconcileCounts(ctx, d, r); err == nil {
			t.Errorf("reconcileCounts succeeded, want missing-file error")
		}
	})

	// A corrupt tail invalidates the count even though a streaming
	// LIMIT query would never read it.
	t.Run("corrupt tail", func(t *testing.T) {
		d := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "") + "garbage\n"}, []string{"log"})
		writeReport(t, d, map[string]any{"logs": 2})
		r, err := validateReport(d)
		if err != nil {
			t.Fatalf("validateReport: %v", err)
		}
		if _, err := reconcileCounts(ctx, d, r); err == nil {
			t.Errorf("reconcileCounts succeeded, want corrupt-tail error")
		}
	})

	// Rows are counted, not distinct metric names: two metric rows
	// with the SAME name count as 2.
	t.Run("counts rows not distinct names", func(t *testing.T) {
		d := writeScratchRun(t, map[string]string{"metric": metricLine("1797076800000000001", `,"val":"5"`) + metricLine("1797076800000000002", `,"val":"6"`)}, []string{"metric"})
		writeReport(t, d, map[string]any{"metrics": 2})
		r, err := validateReport(d)
		if err != nil {
			t.Fatalf("validateReport: %v", err)
		}
		counts, err := reconcileCounts(ctx, d, r)
		if err != nil {
			t.Fatalf("reconcileCounts: %v", err)
		}
		if counts["metric"] != 2 {
			t.Errorf("metric count = %d, want 2 (rows, not distinct names)", counts["metric"])
		}
	})

	// A canceled context stops the reconciliation.
	t.Run("canceled context", func(t *testing.T) {
		d := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "")}, []string{"log"})
		writeReport(t, d, map[string]any{"logs": 1})
		r, err := validateReport(d)
		if err != nil {
			t.Fatalf("validateReport: %v", err)
		}
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := reconcileCounts(ctx, d, r); err == nil {
			t.Errorf("reconcileCounts succeeded with a canceled context")
		}
	})
}

// ---------------------------------------------------------------------------
// assert command behavior (doc/15 exit matrix and evaluation rules)
// ---------------------------------------------------------------------------

// TestAssertLimitZeroRejected proves an effective LIMIT 0 - literal
// or bound - is rejected in assert (exit 2) while the same queries
// stay legal in query (covered in TestQueryLimitZeroLegal).
func TestAssertLimitZeroRejected(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	cases := [][]string{
		{"assert", "--empty", "--require", "logs", "-e", "SELECT row_order FROM logs LIMIT 0", dir},
		{"assert", "--empty", "--require", "logs", "--int", "0", "-e", "SELECT row_order FROM logs LIMIT ?", dir},
		{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs LIMIT 0", dir},
	}
	for _, argv := range cases {
		code, _, stderr := runCLI(t, argv...)
		if code != 2 {
			t.Errorf("%v: exit code = %d, want 2", argv, code)
		}
		if !strings.Contains(stderr, "LIMIT 0") {
			t.Errorf("%v: stderr = %q, want the LIMIT 0 rejection", argv, stderr)
		}
	}
	// A positive LIMIT evaluates normally.
	code, stdout, _ := runCLI(t, "assert", "--nonempty", "--require", "logs",
		"--int", "1", "-e", "SELECT row_order FROM logs ORDER BY row_order LIMIT ?", dir)
	if code != 0 {
		t.Fatalf("positive LIMIT: exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout, `"rows":"1"`) {
		t.Errorf("positive LIMIT: stdout = %q", stdout)
	}
}

// TestAssertSummary proves the one-line JSON summary on stdout and
// the pass/fail exit codes on intact evidence.
func TestAssertSummary(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")

	code, stdout, stderr := runCLI(t, "assert", "--nonempty", "--require", "logs",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 0 {
		t.Fatalf("pass: exit code = %d, want 0; stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"3\",\"passed\":true}\n" {
		t.Errorf("pass: stdout = %q", stdout)
	}

	code, stdout, _ = runCLI(t, "assert", "--empty", "--require", "logs",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 1 {
		t.Fatalf("mismatch: exit code = %d, want 1", code)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" {
		t.Errorf("mismatch: stdout = %q", stdout)
	}

	// Wrong expectation on intact evidence: 1, not 2.
	code, stdout, _ = runCLI(t, "assert", "--nonempty", "--require", "logs",
		"-e", "SELECT row_order FROM logs WHERE sev = 'NOPE'", dir)
	if code != 1 {
		t.Fatalf("wrong expectation: exit code = %d, want 1", code)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"0\",\"passed\":false}\n" {
		t.Errorf("wrong expectation: stdout = %q", stdout)
	}
}

// TestAssertShowSamples proves --show retains at most N projected
// violation rows on a failed --empty check, bounded by bytes as well,
// with omissions indicated; the samples go to stderr as diagnostics
// and the cap never limits the evaluation (the summary still counts
// every row).
func TestAssertShowSamples(t *testing.T) {
	content := logLine("1797076800000000001", `,"sev":"ERROR"`) +
		logLine("1797076800000000002", `,"sev":"ERROR"`) +
		logLine("1797076800000000003", `,"sev":"ERROR"`)
	dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})
	writeReport(t, dir, map[string]any{"logs": 3})

	// --show 2 of 3 violating rows.
	code, stdout, stderr := runCLI(t, "assert", "--empty", "--require", "logs", "--show", "2",
		"-e", "SELECT row_order, sev FROM logs ORDER BY row_order", dir)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" {
		t.Errorf("stdout = %q (evaluation must count all 3 rows)", stdout)
	}
	wantStderr := "{\"columns\":[\"row_order\",\"sev\"],\"types\":[\"BIGINT\",\"TEXT\"]}\n" +
		"[\"1\",\"ERROR\"]\n[\"2\",\"ERROR\"]\n" +
		"{\"omitted\":\"1\"}\n"
	if stderr != wantStderr {
		t.Errorf("stderr mismatch\n got: %q\nwant: %q", stderr, wantStderr)
	}

	// Without --show: counts only, no samples.
	code, _, stderr = runCLI(t, "assert", "--empty", "--require", "logs",
		"-e", "SELECT row_order, sev FROM logs ORDER BY row_order", dir)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stderr != "" {
		t.Errorf("without --show stderr = %q, want empty", stderr)
	}

	// Byte cap: rows too large for the 64 KiB budget retain nothing
	// and indicate the omission.
	bigBody := `,"body":"` + strings.Repeat("x", 100*1024) + `"`
	bigContent := logLine("1797076800000000001", bigBody) +
		logLine("1797076800000000002", bigBody) +
		logLine("1797076800000000003", bigBody)
	bigDir := writeScratchRun(t, map[string]string{"log": bigContent}, []string{"log"})
	writeReport(t, bigDir, map[string]any{"logs": 3})
	code, stdout, stderr = runCLI(t, "assert", "--empty", "--require", "logs", "--show", "10",
		"-e", "SELECT row_order, body FROM logs ORDER BY row_order", bigDir)
	if code != 1 {
		t.Fatalf("byte cap: exit code = %d, want 1", code)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" {
		t.Errorf("byte cap: stdout = %q (cap must not limit evaluation)", stdout)
	}
	if !strings.Contains(stderr, "{\"omitted\":\"3\"}") {
		t.Errorf("byte cap: stderr = %q, want the omission indicator", stderr)
	}
	if strings.Contains(stderr, "\"body\"") {
		t.Errorf("byte cap: stderr contains a sample row header, want none retained: %q", stderr[:200])
	}

	// Byte cap mid-way: two ~30 KiB rows fit, the third does not.
	midBody := `,"body":"` + strings.Repeat("y", 30*1024) + `"`
	midContent := logLine("1797076800000000001", midBody) +
		logLine("1797076800000000002", midBody) +
		logLine("1797076800000000003", midBody)
	midDir := writeScratchRun(t, map[string]string{"log": midContent}, []string{"log"})
	writeReport(t, midDir, map[string]any{"logs": 3})
	code, stdout, stderr = runCLI(t, "assert", "--empty", "--require", "logs", "--show", "10",
		"-e", "SELECT row_order, body FROM logs ORDER BY row_order", midDir)
	if code != 1 {
		t.Fatalf("mid byte cap: exit code = %d, want 1", code)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" {
		t.Errorf("mid byte cap: stdout = %q", stdout)
	}
	sampleLines := 0
	for _, line := range strings.Split(strings.TrimRight(stderr, "\n"), "\n") {
		if strings.HasPrefix(line, "[\"") {
			sampleLines++
		}
	}
	if sampleLines != 2 {
		t.Errorf("mid byte cap: retained %d sample rows, want 2 (stderr: %.200q)", sampleLines, stderr)
	}
	if !strings.Contains(stderr, "{\"omitted\":\"1\"}") {
		t.Errorf("mid byte cap: stderr = %.200q, want omission of 1", stderr)
	}

	// A passing --empty check retains and prints nothing.
	code, _, stderr = runCLI(t, "assert", "--empty", "--require", "logs", "--show", "5",
		"-e", "SELECT row_order FROM logs WHERE sev = 'NOPE'", dir)
	if code != 0 {
		t.Fatalf("passing check: exit code = %d, want 0", code)
	}
	if stderr != "" {
		t.Errorf("passing check: stderr = %q, want empty", stderr)
	}
}

// TestAssertEvidenceExit2 is the untrustworthy/missing evidence
// battery: every case exits 2, never 0 or 1.
func TestAssertEvidenceExit2(t *testing.T) {
	fixture := fixtureDir(t, "sealed-logs-spans-metrics")

	// Missing report (a sealed run without report.json).
	t.Run("missing report", func(t *testing.T) {
		dir := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "")}, []string{"log"})
		code, _, stderr := runCLI(t, "assert", "--nonempty", "--require", "logs",
			"-e", "SELECT row_order FROM logs", dir)
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr, "report.json") {
			t.Errorf("stderr = %q, want the report.json error", stderr)
		}
		// The same directory queries fine: evidence validation is
		// assert-only.
		code, _, _ = runCLI(t, "query", "-e", "SELECT row_order FROM logs", dir)
		if code != 0 {
			t.Errorf("query on report-less run: exit code = %d, want 0", code)
		}
	})

	// Count mismatch.
	t.Run("count mismatch", func(t *testing.T) {
		dir := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "")}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 7})
		code, _, stderr := runCLI(t, "assert", "--nonempty", "--require", "logs",
			"-e", "SELECT row_order FROM logs", dir)
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr, "count mismatch") {
			t.Errorf("stderr = %q", stderr)
		}
	})

	// Rejected export.
	t.Run("rejected export", func(t *testing.T) {
		dir := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "")}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 1, "rejected_requests": 1})
		code, _, _ := runCLI(t, "assert", "--nonempty", "--require", "logs",
			"-e", "SELECT row_order FROM logs", dir)
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
	})

	// Incomplete capture.
	t.Run("incomplete capture", func(t *testing.T) {
		dir := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", "")}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 1, "capture": "incomplete"})
		code, _, _ := runCLI(t, "assert", "--nonempty", "--require", "logs",
			"-e", "SELECT row_order FROM logs", dir)
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
	})

	// Zero required signal count (real logs-only fixture).
	t.Run("zero required signal", func(t *testing.T) {
		multi := fixtureDir(t, "sealed-multiframe-logs")
		code, _, stderr := runCLI(t, "assert", "--nonempty", "--require", "spans",
			"-e", "SELECT row_order FROM logs LIMIT 1", multi)
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr, "--require spans") {
			t.Errorf("stderr = %q", stderr)
		}
	})

	// Unsealed directory.
	t.Run("unsealed dir", func(t *testing.T) {
		code, _, _ := runCLI(t, "assert", "--nonempty", "--require", "logs",
			"-e", "SELECT row_order FROM logs", t.TempDir())
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
	})

	// Corrupt tail beyond the query LIMIT: the query alone would
	// succeed (streaming LIMIT 1 never reads line 2), but the
	// evidence pass reads every line and invalidates the run. This
	// extra pass is deliberate (doc/15).
	t.Run("corrupt tail beyond query LIMIT", func(t *testing.T) {
		dir := writeScratchRun(t, map[string]string{
			"log": logLine("1797076800000000001", `,"sev":"ERROR"`) + "garbage\n",
		}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 2})
		// Query alone with LIMIT 1 succeeds.
		code, _, _ := runCLI(t, "query", "-e", "SELECT row_order FROM logs LIMIT 1", dir)
		if code != 0 {
			t.Fatalf("query LIMIT 1: exit code = %d, want 0 (contrast)", code)
		}
		// Assert with the same LIMIT 1 query fails on the evidence.
		code, _, stderr := runCLI(t, "assert", "--empty", "--require", "logs",
			"-e", "SELECT row_order FROM logs LIMIT 1", dir)
		if code != 2 {
			t.Errorf("assert LIMIT 1: exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr, "unusable evidence") {
			t.Errorf("stderr = %q, want the evidence error", stderr)
		}
	})

	// The real fixture with a null exit_code is usable evidence.
	t.Run("null exit_code preserved", func(t *testing.T) {
		code, stdout, _ := runCLI(t, "assert", "--nonempty", "--require", "logs",
			"-e", "SELECT row_order FROM logs", fixture)
		if code != 0 {
			t.Errorf("exit code = %d, want 0 (null exit_code must not fail evidence)", code)
		}
		if !strings.Contains(stdout, `"passed":true`) {
			t.Errorf("stdout = %q", stdout)
		}
	})
}

// TestAssertExitCodeNotInterpreted proves exit_code is preserved but
// never used as the assertion result: a failed command (exit_code 1)
// with intact evidence is still analyzable and can pass or fail on
// its own expectation.
func TestAssertExitCodeNotInterpreted(t *testing.T) {
	dir := writeScratchRun(t, map[string]string{"log": logLine("1797076800000000001", `,"sev":"ERROR"`)}, []string{"log"})
	writeReport(t, dir, map[string]any{"logs": 1, "exit_code": 1})

	// The failed command's evidence passes a --nonempty check.
	code, stdout, _ := runCLI(t, "assert", "--nonempty", "--require", "logs",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 0 {
		t.Errorf("failed command, passing check: exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout, `"passed":true`) {
		t.Errorf("stdout = %q", stdout)
	}
	// ...and fails an --empty check with 1 (expectation), not 2
	// (evidence) and not because of the exit_code.
	code, stdout, _ = runCLI(t, "assert", "--empty", "--require", "logs",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 1 {
		t.Errorf("failed command, failing check: exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("stdout = %q", stdout)
	}
}

// TestAssertLateErrorsExit2 proves evaluation finishes before
// deciding: a wrong-typed LAST projection exits 2 even though the
// first row already proved a violation, and --show 1 never hides a
// second-row error.
func TestAssertLateErrorsExit2(t *testing.T) {
	// Two metric rows: row 1 has a valid int val, row 2 a wrong-typed
	// val (a JSON bool). The envelope of both rows is valid, so the
	// evidence pass succeeds; the lazy val typing fails only when the
	// val_int column of row 2 is projected.
	content := metricLine("1797076800000000001", `,"val":"5"`) +
		metricLine("1797076800000000002", `,"val":true`)
	dir := writeScratchRun(t, map[string]string{"metric": content}, []string{"metric"})
	writeReport(t, dir, map[string]any{"metrics": 2})

	for _, show := range []string{"", "1"} {
		argv := []string{"assert", "--empty", "--require", "metrics"}
		if show != "" {
			argv = append(argv, "--show", show)
		}
		// Streaming (no ORDER BY): row 1 is served and counted - the
		// violation is already proven - then row 2's lazy val typing
		// error must still win with exit 2.
		argv = append(argv, "-e", "SELECT val_int FROM metrics", dir)
		code, stdout, stderr := runCLI(t, argv...)
		if code != 2 {
			t.Errorf("--show %q: exit code = %d, want 2 (not 1: the late error must win over the early violation)", show, code)
		}
		if strings.Contains(stdout, "passed") {
			t.Errorf("--show %q: stdout = %q, want no summary on an incomplete evaluation", show, stdout)
		}
		if !strings.Contains(stderr, "line 2") {
			t.Errorf("--show %q: stderr = %q, want the line 2 error", show, stderr)
		}
	}

	// Contrast: projecting a column that is valid on both rows
	// evaluates normally (row count 2, expectation failed -> 1).
	code, stdout, _ := runCLI(t, "assert", "--empty", "--require", "metrics",
		"-e", "SELECT row_order FROM metrics ORDER BY row_order", dir)
	if code != 1 {
		t.Errorf("contrast: exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout, `"rows":"2"`) {
		t.Errorf("contrast: stdout = %q", stdout)
	}
}

// TestAssertInvalidLastLineExit2 proves a malformed last line exits
// 2 even when the first row proved a violation (full-scan query; the
// evidence pass also reads every line).
func TestAssertInvalidLastLineExit2(t *testing.T) {
	content := logLine("1797076800000000001", `,"sev":"ERROR"`) + "not json\n"
	dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})
	writeReport(t, dir, map[string]any{"logs": 2})
	code, stdout, _ := runCLI(t, "assert", "--empty", "--require", "logs",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (not 1)", code)
	}
	if strings.Contains(stdout, "passed") {
		t.Errorf("stdout = %q, want no summary on an incomplete evaluation", stdout)
	}
}

// TestAssertTimeout proves a timeout exits 2 for both commands.
func TestAssertTimeout(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, _, _ := runCLI(t, "query", "--timeout", "1ns",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 2 {
		t.Errorf("query timeout: exit code = %d, want 2", code)
	}
	code, _, _ = runCLI(t, "assert", "--timeout", "1ns", "--nonempty", "--require", "logs",
		"-e", "SELECT row_order FROM logs", dir)
	if code != 2 {
		t.Errorf("assert timeout: exit code = %d, want 2", code)
	}
	// A canceled caller context (no --timeout) also exits 2.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var outBuf, errBuf strings.Builder
	code = run(ctx, []string{"query", "-e", "SELECT row_order FROM logs", dir},
		strings.NewReader(""), &outBuf, &errBuf)
	if code != 2 {
		t.Errorf("canceled ctx: exit code = %d, want 2", code)
	}
}

// TestAssertCard30Composition proves the CLI composes with card 30's
// attribute lookups and typed bindings: attr_int with a --int binding
// above 2^53, and a text lookup with --text.
func TestAssertCard30Composition(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")

	// attr_int('attempt') = 9007199254740993 via a typed --int binding.
	code, stdout, stderr := runCLI(t, "assert", "--nonempty", "--require", "logs",
		"--int", "9007199254740993",
		"-e", "SELECT row_order FROM logs WHERE attr_int('attempt') = ?", dir)
	if code != 0 {
		t.Fatalf("attr_int binding: exit code = %d, want 0; stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"1\",\"passed\":true}\n" {
		t.Errorf("attr_int binding: stdout = %q", stdout)
	}

	// The same query under --empty fails with 1 (expectation).
	code, _, _ = runCLI(t, "assert", "--empty", "--require", "logs",
		"--int", "9007199254740993",
		"-e", "SELECT row_order FROM logs WHERE attr_int('attempt') = ?", dir)
	if code != 1 {
		t.Errorf("attr_int --empty: exit code = %d, want 1", code)
	}

	// A text lookup with --text: res('host.name') on all three rows.
	code, stdout, _ = runCLI(t, "assert", "--nonempty", "--require", "logs",
		"--text", "ci-runner-1",
		"-e", "SELECT row_order FROM logs WHERE res('host.name') = ?", dir)
	if code != 0 {
		t.Fatalf("res binding: exit code = %d, want 0", code)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"3\",\"passed\":true}\n" {
		t.Errorf("res binding: stdout = %q", stdout)
	}

	// http.response.status_code style lookup on spans (the doc/15
	// motif): attr_int over the span attribute amount is a number,
	// so attr('amount') text form reads "42.5".
	code, stdout, _ = runCLI(t, "query",
		"-e", "SELECT attr('amount') FROM spans WHERE row_order = 1", dir)
	if code != 0 {
		t.Fatalf("attr text form: exit code = %d, want 0", code)
	}
	if !strings.HasSuffix(stdout, "[\"42.5\"]\n") {
		t.Errorf("attr text form: stdout = %q, want [\"42.5\"]", stdout)
	}
}

// TestAssertCard32Composition pins the card-32 CLI composition
// (doc/16-aggregation-proposal.md delivery item 6): an assert using a
// HAVING count query with --empty and a typed --int threshold - the
// proposal's second example shape (flag traces with a suspicious
// number of spans) and third example shape (a minimum sample size) -
// verifying the exit status on both sides of the threshold, and how
// assert's effective-LIMIT-0 rejection interacts: a COUNT query
// WITHOUT LIMIT is fine (there is no effective LIMIT 0 to reject),
// while an explicit LIMIT 0 on a count query is rejected with exit 2
// like any other assert query.
func TestAssertCard32Composition(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")

	// The doc/16 second example shape: flag groups whose count
	// exceeds a workload-specific threshold. The fixture spans share
	// one trace with COUNT(*) = 2, so the violation query returns one
	// row at threshold 1 (--empty FAILS, exit 1) and zero rows at
	// threshold 2 (--empty PASSES, exit 0).
	q := "SELECT trace_id, COUNT(*) FROM spans WHERE trace_id IS NOT NULL GROUP BY trace_id HAVING COUNT(*) > ?"
	code, stdout, stderr := runCLI(t, "assert", "--empty", "--require", "spans",
		"--int", "1", "-e", q, dir)
	if code != 1 {
		t.Fatalf("HAVING threshold 1: exit code = %d, want 1 (one violating group); stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n" {
		t.Errorf("HAVING threshold 1: stdout = %q", stdout)
	}
	code, stdout, stderr = runCLI(t, "assert", "--empty", "--require", "spans",
		"--int", "2", "-e", q, dir)
	if code != 0 {
		t.Fatalf("HAVING threshold 2: exit code = %d, want 0 (no group exceeds 2); stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"0\",\"passed\":true}\n" {
		t.Errorf("HAVING threshold 2: stdout = %q", stdout)
	}

	// The doc/16 third example shape: a global count checking a
	// minimum sample size. The fixture has no span with
	// attr('http.route') = '/oups', so COUNT(*) = 0: HAVING
	// COUNT(*) < 2 emits the one violation row containing 0 (--empty
	// FAILS, exit 1), while HAVING COUNT(*) < 0 emits nothing
	// (--empty PASSES, exit 0).
	q = "SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' AND attr('http.route') = '/oups' HAVING COUNT(*) < ?"
	code, stdout, _ = runCLI(t, "assert", "--empty", "--require", "spans",
		"--int", "2", "-e", q, dir)
	if code != 1 {
		t.Errorf("sample-size threshold 2: exit code = %d, want 1 (the 0-row violation); stdout: %s", code, stdout)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n" {
		t.Errorf("sample-size threshold 2: stdout = %q", stdout)
	}
	code, stdout, _ = runCLI(t, "assert", "--empty", "--require", "spans",
		"--int", "0", "-e", q, dir)
	if code != 0 {
		t.Errorf("sample-size threshold 0: exit code = %d, want 0; stdout: %s", code, stdout)
	}

	// The effective-LIMIT-0 interaction: a COUNT query WITHOUT LIMIT
	// carries no effective LIMIT 0, so assert accepts it (all the
	// cases above); an explicit LIMIT 0 - literal or bound - on a
	// count query is rejected with exit 2 like any other assert
	// query, because it could make an --empty check pass regardless
	// of the data.
	code, _, stderr = runCLI(t, "assert", "--empty", "--require", "spans",
		"-e", "SELECT COUNT(*) FROM spans LIMIT 0", dir)
	if code != 2 {
		t.Errorf("count query with LIMIT 0: exit code = %d, want 2; stderr: %s", code, stderr)
	}
	code, _, stderr = runCLI(t, "assert", "--empty", "--require", "spans",
		"--int", "0", "-e", "SELECT COUNT(*) FROM spans LIMIT ?", dir)
	if code != 2 {
		t.Errorf("count query with bound LIMIT 0: exit code = %d, want 2; stderr: %s", code, stderr)
	}
	// And the same count query without LIMIT passes --nonempty.
	code, stdout, _ = runCLI(t, "assert", "--nonempty", "--require", "spans",
		"-e", "SELECT COUNT(*) FROM spans", dir)
	if code != 0 {
		t.Errorf("count query without LIMIT: exit code = %d, want 0; stdout: %s", code, stdout)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"1\",\"passed\":true}\n" {
		t.Errorf("count query without LIMIT: stdout = %q", stdout)
	}

	// The query command renders the aggregate result as NDJSON with
	// the canonical label and the count as a decimal string.
	code, stdout, _ = runCLI(t, "query",
		"-e", "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY COUNT(*) DESC", dir)
	if code != 0 {
		t.Fatalf("query: exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout, "\"COUNT(*)\"") {
		t.Errorf("query: metadata line lacks the canonical label: %q", stdout)
	}
	if !strings.Contains(stdout, "[\"ERROR\",\"2\"]\n") || !strings.Contains(stdout, "[\"INFO\",\"1\"]\n") {
		t.Errorf("query: rows lack the expected counts: %q", stdout)
	}
}
