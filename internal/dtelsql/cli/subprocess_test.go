package sqlcli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Subprocess tests (doc/15 delivery 2): "Verify every output and
// exit status as a subprocess on the runner." These run the BUILT
// binary, so they cover main's wiring (signal handling, os.Exit)
// that the in-process tests cannot.
//
// NOTE (logged in doc/18-implementation-issues.md): the proposal's
// join-budget-failure acceptance test cannot be written yet - JOIN
// execution and its budget land with card 28 (chain step 4), after
// this card. It is logged as an issue instead of implementing budget
// plumbing now.

// TestSubprocessGolden runs the proposal's headline example through
// the built binary and compares stdout byte for byte.
func TestSubprocessGolden(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, stderr := runSubprocess(t, "query",
		"-e", "SELECT row_order, sev FROM logs ORDER BY row_order", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
	}
	want := "{\"columns\":[\"row_order\",\"sev\"],\"types\":[\"BIGINT\",\"TEXT\"]}\n" +
		"[\"1\",\"ERROR\"]\n[\"2\",\"INFO\"]\n[\"3\",\"ERROR\"]\n"
	if stdout != want {
		t.Errorf("stdout mismatch\n got: %q\nwant: %q", stdout, want)
	}
}

// TestSubprocessExitMatrix is the assert exit matrix as subprocess
// tests (doc/15 "Why the command needs assertion semantics" and
// delivery 2).
func TestSubprocessExitMatrix(t *testing.T) {
	fixture := fixtureDir(t, "sealed-logs-spans-metrics")
	multiframe := fixtureDir(t, "sealed-multiframe-logs")

	// internalSpansRun: one INTERNAL span, no SERVER span, intact
	// evidence.
	internalSpans := writeScratchRun(t, map[string]string{
		"span": spanLine("1797076800000000001", `,"kind":"INTERNAL"`),
	}, []string{"span"})
	writeReport(t, internalSpans, map[string]any{"spans": 1})

	// failedCommandRun: a failed command (exit_code 1) with intact
	// evidence.
	failedCommand := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", `,"sev":"ERROR"`),
	}, []string{"log"})
	writeReport(t, failedCommand, map[string]any{"logs": 1, "exit_code": 1})

	// countMismatchRun: report overstates the capture.
	countMismatch := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", ""),
	}, []string{"log"})
	writeReport(t, countMismatch, map[string]any{"logs": 7})

	// rejectedRun: one rejected export.
	rejected := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", ""),
	}, []string{"log"})
	writeReport(t, rejected, map[string]any{"logs": 1, "rejected_requests": 1})

	// invalidLastLineRun: valid first row, malformed second line.
	invalidLastLine := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", `,"sev":"ERROR"`) + "not json\n",
	}, []string{"log"})
	writeReport(t, invalidLastLine, map[string]any{"logs": 2})

	// wrongTypedRun: envelope-valid rows whose second val is
	// wrong-typed (lazy error when val_int is projected).
	wrongTyped := writeScratchRun(t, map[string]string{
		"metric": metricLine("1797076800000000001", `,"val":"5"`) +
			metricLine("1797076800000000002", `,"val":true`),
	}, []string{"metric"})
	writeReport(t, wrongTyped, map[string]any{"metrics": 2})

	// incompleteRun: capture not complete.
	incomplete := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", ""),
	}, []string{"log"})
	writeReport(t, incomplete, map[string]any{"logs": 1, "capture": "incomplete"})

	// noReportRun: sealed but no report.json.
	noReport := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", ""),
	}, []string{"log"})

	// showRun: three violating rows for the --show subprocess check.
	showRun := writeScratchRun(t, map[string]string{
		"log": logLine("1797076800000000001", `,"sev":"ERROR"`) +
			logLine("1797076800000000002", `,"sev":"ERROR"`) +
			logLine("1797076800000000003", `,"sev":"ERROR"`),
	}, []string{"log"})
	writeReport(t, showRun, map[string]any{"logs": 3})

	unsealed := t.TempDir()

	type check struct {
		name       string
		argv       []string
		wantCode   int
		wantStdout string // exact match when non-empty
		wantSubstr string // substring required in stdout
		wantErr    string // substring required in stderr
	}
	cases := []check{
		{
			name:       "real slow span under --empty gives 1",
			argv:       []string{"assert", "--empty", "--require", "spans", "--int", "4000", "-e", "SELECT trace_id FROM spans WHERE kind = 'SERVER' AND duration_ns > ?", fixture},
			wantCode:   1,
			wantStdout: "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n",
		},
		{
			name:       "exactly at the threshold passes (doc/15: exactly 500 ms passes)",
			argv:       []string{"assert", "--empty", "--require", "spans", "--int", "4900", "-e", "SELECT trace_id FROM spans WHERE kind = 'SERVER' AND duration_ns > ?", fixture},
			wantCode:   0,
			wantStdout: "{\"expect\":\"empty\",\"rows\":\"0\",\"passed\":true}\n",
		},
		{
			name:       "doc/15 slow-or-untimed shape with --show",
			argv:       []string{"assert", "--empty", "--require", "spans", "--int", "4000", "--show", "5", "-e", "SELECT trace_id, span_id, duration_ns FROM spans WHERE kind = 'SERVER' AND (duration_ns IS NULL OR duration_ns > ?) ORDER BY duration_ns DESC", fixture},
			wantCode:   1,
			wantStdout: "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n",
			wantErr:    "[\"abcdef0123456789abcdef0123456789\",\"1234567890abcdef\",\"4900\"]",
		},
		{
			name:     "no spans with --require spans gives 2",
			argv:     []string{"assert", "--nonempty", "--require", "spans", "-e", "SELECT row_order FROM logs LIMIT 1", multiframe},
			wantCode: 2,
			wantErr:  "--require spans",
		},
		{
			name:     "no metrics with --require metrics gives 2",
			argv:     []string{"assert", "--nonempty", "--require", "metrics", "-e", "SELECT row_order FROM logs LIMIT 1", multiframe},
			wantCode: 2,
		},
		{
			name:       "internal spans but no server spans under --nonempty gives 1",
			argv:       []string{"assert", "--nonempty", "--require", "spans", "-e", "SELECT trace_id FROM spans WHERE kind = 'SERVER'", internalSpans},
			wantCode:   1,
			wantStdout: "{\"expect\":\"nonempty\",\"rows\":\"0\",\"passed\":false}\n",
		},
		{
			name:     "missing report gives 2",
			argv:     []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", noReport},
			wantCode: 2,
			wantErr:  "report.json",
		},
		{
			name:       "null command exit_code preserved (real fixture) gives 0",
			argv:       []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", fixture},
			wantCode:   0,
			wantStdout: "{\"expect\":\"nonempty\",\"rows\":\"3\",\"passed\":true}\n",
		},
		{
			name:       "failed command with intact evidence still analyzable: passes",
			argv:       []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", failedCommand},
			wantCode:   0,
			wantStdout: "{\"expect\":\"nonempty\",\"rows\":\"1\",\"passed\":true}\n",
		},
		{
			name:       "failed command with intact evidence: expectation failure is 1, not 2",
			argv:       []string{"assert", "--empty", "--require", "logs", "-e", "SELECT row_order FROM logs", failedCommand},
			wantCode:   1,
			wantStdout: "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n",
		},
		{
			name:     "count mismatch gives 2",
			argv:     []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", countMismatch},
			wantCode: 2,
			wantErr:  "count mismatch",
		},
		{
			name:     "rejected export gives 2",
			argv:     []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", rejected},
			wantCode: 2,
			wantErr:  "rejected_requests",
		},
		{
			name:     "invalid last line gives 2 even when the first row proved a violation",
			argv:     []string{"assert", "--empty", "--require", "logs", "-e", "SELECT row_order FROM logs", invalidLastLine},
			wantCode: 2,
		},
		{
			name:     "corrupt tail beyond the query LIMIT still gives 2 (evidence pass)",
			argv:     []string{"assert", "--empty", "--require", "logs", "-e", "SELECT row_order FROM logs LIMIT 1", invalidLastLine},
			wantCode: 2,
			wantErr:  "unusable evidence",
		},
		{
			name:     "wrong-typed last projection gives 2",
			argv:     []string{"assert", "--empty", "--require", "metrics", "-e", "SELECT val_int FROM metrics", wrongTyped},
			wantCode: 2,
			wantErr:  "line 2",
		},
		{
			name:     "--show 1 never hides a second-row error",
			argv:     []string{"assert", "--empty", "--require", "metrics", "--show", "1", "-e", "SELECT val_int FROM metrics", wrongTyped},
			wantCode: 2,
			wantErr:  "line 2",
		},
		{
			name:     "query timeout gives 2",
			argv:     []string{"query", "--timeout", "1ns", "-e", "SELECT row_order FROM logs", fixture},
			wantCode: 2,
		},
		{
			name:     "assert timeout gives 2",
			argv:     []string{"assert", "--timeout", "1ns", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", fixture},
			wantCode: 2,
		},
		{
			name:       "wrong expectation on intact evidence gives 1",
			argv:       []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs WHERE sev = 'NOPE'", fixture},
			wantCode:   1,
			wantStdout: "{\"expect\":\"nonempty\",\"rows\":\"0\",\"passed\":false}\n",
		},
		{
			name:       "card 30 composition: attr_int with typed --int above 2^53 passes",
			argv:       []string{"assert", "--nonempty", "--require", "logs", "--int", "9007199254740993", "-e", "SELECT row_order FROM logs WHERE attr_int('attempt') = ?", fixture},
			wantCode:   0,
			wantStdout: "{\"expect\":\"nonempty\",\"rows\":\"1\",\"passed\":true}\n",
		},
		{
			name:     "card 30 composition: same query under --empty gives 1",
			argv:     []string{"assert", "--empty", "--require", "logs", "--int", "9007199254740993", "-e", "SELECT row_order FROM logs WHERE attr_int('attempt') = ?", fixture},
			wantCode: 1,
		},
		{
			name:     "incomplete capture gives 2",
			argv:     []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", incomplete},
			wantCode: 2,
			wantErr:  "capture",
		},
		{
			name:     "unsealed dir gives 2 (query)",
			argv:     []string{"query", "-e", "SELECT row_order FROM logs", unsealed},
			wantCode: 2,
		},
		{
			name:     "unsealed dir gives 2 (assert)",
			argv:     []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", unsealed},
			wantCode: 2,
		},
		{
			name:     "usage error gives 2 with usage on stderr",
			argv:     []string{},
			wantCode: 2,
			wantErr:  "usage:",
		},
		{
			name:     "effective LIMIT 0 rejected in assert gives 2",
			argv:     []string{"assert", "--empty", "--require", "logs", "-e", "SELECT row_order FROM logs LIMIT 0", fixture},
			wantCode: 2,
			wantErr:  "LIMIT 0",
		},
		{
			name:       "LIMIT 0 stays legal in query",
			argv:       []string{"query", "-e", "SELECT row_order FROM logs LIMIT 0", fixture},
			wantCode:   0,
			wantStdout: "{\"columns\":[\"row_order\"],\"types\":[\"BIGINT\"]}\n",
		},
		{
			name:       "--show 2 of 3 violation rows on stderr",
			argv:       []string{"assert", "--empty", "--require", "logs", "--show", "2", "-e", "SELECT row_order, sev FROM logs ORDER BY row_order", showRun},
			wantCode:   1,
			wantStdout: "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n",
			wantErr:    "{\"omitted\":\"1\"}",
		},
		{
			name:       "query contrast: streaming LIMIT 1 hides the corrupt tail (exit 0)",
			argv:       []string{"query", "-e", "SELECT row_order FROM logs LIMIT 1", invalidLastLine},
			wantCode:   0,
			wantSubstr: "[\"1\"]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runSubprocess(t, tc.argv...)
			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d\nstdout: %q\nstderr: %q", code, tc.wantCode, stdout, stderr)
			}
			if tc.wantStdout != "" && stdout != tc.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout, tc.wantStdout)
			}
			if tc.wantSubstr != "" && !strings.Contains(stdout, tc.wantSubstr) {
				t.Errorf("stdout = %q, want it to contain %q", stdout, tc.wantSubstr)
			}
			if tc.wantErr != "" && !strings.Contains(stderr, tc.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tc.wantErr)
			}
		})
	}
}

// TestSubprocessSQLFile runs a query from a -f file through the
// binary (the CI recipe shape: a checked-in .sql next to the test).
func TestSubprocessSQLFile(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	f := t.TempDir() + "/server-present.sql"
	if err := os.WriteFile(f, []byte("SELECT trace_id FROM spans WHERE kind = 'SERVER'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runSubprocess(t, "assert", "--timeout", "30s",
		"--require", "spans", "--nonempty", "-f", f, dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"1\",\"passed\":true}\n" {
		t.Errorf("stdout = %q", stdout)
	}
}

// TestSubprocessSignalSemantics proves external kills keep their
// operating-system termination semantics: SIGINT exits 130 and
// SIGTERM exits 143 (128+signo), not the command's error status. The
// process is blocked reading SQL from a held-open stdin pipe, which
// also proves the context-aware stdin read stops on cancellation
// instead of hanging.
func TestSubprocessSignalSemantics(t *testing.T) {
	bin := cliBinary(t)
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	for _, tc := range []struct {
		sig  syscall.Signal
		want int
	}{
		{syscall.SIGINT, 130},
		{syscall.SIGTERM, 143},
	} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			cmd := combinedCommand(bin, "query", "-f", "-", dir)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Give the process time to install its signal handlers
			// and block in the stdin read.
			time.Sleep(500 * time.Millisecond)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("signal: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				ee, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatalf("wait error = %v, want an exit status", err)
				}
				if ee.ExitCode() != tc.want {
					t.Errorf("exit code = %d, want %d (128+signo); stderr: %q", ee.ExitCode(), tc.want, errBuf.String())
				}
			case <-time.After(15 * time.Second):
				cmd.Process.Kill()
				t.Fatalf("process did not exit after %v (blocked read not interrupted?)", tc.sig)
			}
			stdin.Close()
		})
	}
}

// ---------------------------------------------------------------------------
// Timing measurements (doc/15 delivery 4): validation time vs query
// time, separately. Recorded in doc/07; run with:
//
//	go test -run xxx -bench 'BenchmarkCLI' -benchtime 5x ./cmd/dtel-sql
// ---------------------------------------------------------------------------

// BenchmarkCLIEvidenceValidation measures the assert evidence pass
// alone: report.json validation plus the three full envelope scans
// (count reconciliation) over the 1500-log multiframe fixture.
func BenchmarkCLIEvidenceValidation(b *testing.B) {
	dir := fixtureDir(b, "sealed-multiframe-logs")
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		rep, err := validateReport(dir)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := reconcileCounts(ctx, dir, rep); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCLIQueryLimit1 measures one query command (streaming
// LIMIT 1) over the same fixture, in process.
func BenchmarkCLIQueryLimit1(b *testing.B) {
	dir := fixtureDir(b, "sealed-multiframe-logs")
	argv := []string{"query", "-e", "SELECT row_order FROM logs LIMIT 1", dir}
	for i := 0; i < b.N; i++ {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), argv, strings.NewReader(""), &out, &errOut); code != 0 {
			b.Fatalf("code %d: %s", code, errOut.String())
		}
	}
}

// BenchmarkCLIQueryFullScan measures one query command scanning all
// 1500 logs (no LIMIT), for comparison with the evidence pass.
func BenchmarkCLIQueryFullScan(b *testing.B) {
	dir := fixtureDir(b, "sealed-multiframe-logs")
	argv := []string{"query", "-e", "SELECT row_order FROM logs", dir}
	for i := 0; i < b.N; i++ {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), argv, strings.NewReader(""), &out, &errOut); code != 0 {
			b.Fatalf("code %d: %s", code, errOut.String())
		}
	}
}

// BenchmarkCLIAssertFull measures one full assert invocation
// (evidence pass plus query) over the same fixture.
func BenchmarkCLIAssertFull(b *testing.B) {
	dir := fixtureDir(b, "sealed-multiframe-logs")
	argv := []string{"assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs LIMIT 1", dir}
	for i := 0; i < b.N; i++ {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), argv, strings.NewReader(""), &out, &errOut); code != 0 {
			b.Fatalf("code %d: %s", code, errOut.String())
		}
	}
}
