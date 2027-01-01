package sqlcli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Card 35 (second-review wave B, review-codex-2.txt R4, R8, R9, R14
// and the deferred ISSUE 6/11i budget case) CLI regression tests.
// Exit codes are asserted as REAL SUBPROCESSES through the built
// binary wherever the behavior is process-level (signals, pipes,
// os.Exit), never through go run (which maps a child exit 2 to shell
// status 1). In-process run() calls cover the adapter logic.

// ---------------------------------------------------------------------------
// R4: projected bind metadata reaches the CLI header
// ---------------------------------------------------------------------------

// TestFix35CLIQueryBindProjectionTypes proves the query command emits
// the execution's bind type in the metadata header for every flag
// type, with the review's required expectation: --int 9007199254740993
// on SELECT ?, COUNT(*) FROM logs emits types ["BIGINT","BIGINT"] and
// the row ["9007199254740993","3"]. A NULL bind keeps the documented
// untyped header (empty type name) and encodes JSON null.
func TestFix35CLIQueryBindProjectionTypes(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	cases := []struct {
		name      string
		flag      []string
		wantTypes string
		wantRow   string
	}{
		{"int", []string{"--int", "9007199254740993"}, `["BIGINT","BIGINT"]`, `["9007199254740993","3"]`},
		{"text", []string{"--text", "hello"}, `["TEXT","BIGINT"]`, `["hello","3"]`},
		{"double", []string{"--double", "2.5"}, `["DOUBLE","BIGINT"]`, `[2.5,"3"]`},
		{"bool", []string{"--bool", "true"}, `["BOOL","BIGINT"]`, `[true,"3"]`},
		{"null keeps the untyped header", []string{"--null"}, `["","BIGINT"]`, `[null,"3"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"query"}, tc.flag...)
			argv = append(argv, "-e", "SELECT ?, COUNT(*) FROM logs", dir)
			code, stdout, stderr := runCLI(t, argv...)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
			}
			lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
			if len(lines) != 2 {
				t.Fatalf("stdout = %q, want header + 1 row", stdout)
			}
			if !strings.Contains(lines[0], `"types":`+tc.wantTypes) {
				t.Errorf("header = %q, want types %s", lines[0], tc.wantTypes)
			}
			if lines[1] != tc.wantRow {
				t.Errorf("row = %q, want %q", lines[1], tc.wantRow)
			}
		})
	}
	// The same expectation as a real subprocess (built binary).
	code, stdout, stderr := runSubprocess(t, "query", "--int", "9007199254740993",
		"-e", "SELECT ?, COUNT(*) FROM logs", dir)
	if code != 0 {
		t.Fatalf("subprocess: exit code = %d, want 0; stderr: %s", code, stderr)
	}
	want := "{\"columns\":[\"?\",\"COUNT(*)\"],\"types\":[\"BIGINT\",\"BIGINT\"]}\n" +
		"[\"9007199254740993\",\"3\"]\n"
	if stdout != want {
		t.Errorf("subprocess stdout = %q, want %q", stdout, want)
	}
}

// TestFix35CLIAssertShowKeepsExit1 is the review's headline R4 case: a
// diagnostic switch must not break a valid projection. assert --empty
// on the grouped bind query returns 1 (one group row violates --empty)
// both WITHOUT and WITH --show; previously --show 1 turned it into 2
// because the sample encoder hit the empty Prepare-time type name.
func TestFix35CLIAssertShowKeepsExit1(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	base := []string{"assert", "--require", "logs", "--empty", "--int", "9007199254740993",
		"-e", "SELECT ?, COUNT(*) FROM logs", dir}
	// Without --show: exit 1, no diagnostics.
	code, stdout, stderr := runCLI(t, base...)
	if code != 1 {
		t.Fatalf("without --show: exit code = %d, want 1; stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n" {
		t.Errorf("without --show: stdout = %q", stdout)
	}
	if stderr != "" {
		t.Errorf("without --show: stderr = %q, want empty", stderr)
	}
	// With --show 1: still exit 1, and the sample now encodes with the
	// specialized types.
	code, stdout, stderr = runCLI(t, "assert", "--require", "logs", "--empty", "--show", "1",
		"--int", "9007199254740993", "-e", "SELECT ?, COUNT(*) FROM logs", dir)
	if code != 1 {
		t.Fatalf("with --show 1: exit code = %d, want 1 (a diagnostic switch must not break a valid projection); stderr: %s", code, stderr)
	}
	if stdout != "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n" {
		t.Errorf("with --show 1: stdout = %q", stdout)
	}
	if !strings.Contains(stderr, `"types":["BIGINT","BIGINT"]`) {
		t.Errorf("with --show 1: stderr = %q, want the BIGINT/BIGINT sample header", stderr)
	}
	if !strings.Contains(stderr, `["9007199254740993","3"]`) {
		t.Errorf("with --show 1: stderr = %q, want the sample row", stderr)
	}
	// --show 0 retains nothing (show > 0 required) and still exits 1.
	code, _, stderr = runCLI(t, "assert", "--require", "logs", "--empty", "--show", "0",
		"--int", "9007199254740993", "-e", "SELECT ?, COUNT(*) FROM logs", dir)
	if code != 1 {
		t.Errorf("with --show 0: exit code = %d, want 1", code)
	}
	if stderr != "" {
		t.Errorf("with --show 0: stderr = %q, want empty", stderr)
	}
	// Subprocess: the same --show 1 case through the built binary.
	code, stdout, stderr = runSubprocess(t, "assert", "--require", "logs", "--empty", "--show", "1",
		"--int", "9007199254740993", "-e", "SELECT ?, COUNT(*) FROM logs", dir)
	if code != 1 {
		t.Fatalf("subprocess --show 1: exit code = %d, want 1; stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, `["9007199254740993","3"]`) {
		t.Errorf("subprocess --show 1: stderr = %q, want the sample row", stderr)
	}
}

// TestFix35CLIEmptyHavingAndDuplicateLabels covers the remaining R4
// CLI shapes: an empty HAVING result still emits the specialized
// header, and duplicate ? labels specialize per ordinal.
func TestFix35CLIEmptyHavingAndDuplicateLabels(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	// Empty HAVING result: header only, types still specialized.
	code, stdout, stderr := runCLI(t, "query", "--int", "7",
		"-e", "SELECT ?, COUNT(*) FROM logs GROUP BY sev HAVING COUNT(*) > 100", dir)
	if code != 0 {
		t.Fatalf("empty HAVING: exit code = %d, want 0; stderr: %s", code, stderr)
	}
	want := "{\"columns\":[\"?\",\"COUNT(*)\"],\"types\":[\"BIGINT\",\"BIGINT\"]}\n"
	if stdout != want {
		t.Errorf("empty HAVING: stdout = %q, want %q", stdout, want)
	}
	// Duplicate ? labels: two ordinals, two types.
	code, stdout, stderr = runCLI(t, "query", "--text", "a", "--int", "1",
		"-e", "SELECT ?, ?, COUNT(*) FROM logs", dir)
	if code != 0 {
		t.Fatalf("duplicate labels: exit code = %d, want 0; stderr: %s", code, stderr)
	}
	want = "{\"columns\":[\"?\",\"?\",\"COUNT(*)\"],\"types\":[\"TEXT\",\"BIGINT\",\"BIGINT\"]}\n" +
		"[\"a\",\"1\",\"3\"]\n"
	if stdout != want {
		t.Errorf("duplicate labels: stdout = %q, want %q", stdout, want)
	}
}

// ---------------------------------------------------------------------------
// R9: no raw argument data in errors, through query and assert
// ---------------------------------------------------------------------------

// TestFix35CLIMultilineSentinelNoEcho proves a multiline sentinel bound
// to LIMIT ? is never echoed by the query or the assert command; the
// error carries the bind ordinal, the actual type and the expected
// range only. Extends the no-echo rule beyond parseArgs (which
// TestUsageErrors already covers) to execution-time errors.
func TestFix35CLIMultilineSentinelNoEcho(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	sentinel := "SENTINELVALUE\nSECOND LINE\nTHIRD"
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"query", []string{"query", "--text", sentinel, "-e", "SELECT row_order FROM logs LIMIT ?", dir}},
		{"assert", []string{"assert", "--require", "logs", "--empty", "--text", sentinel, "-e", "SELECT row_order FROM logs LIMIT ?", dir}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCLI(t, tc.argv...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			for _, bad := range []string{"SENTINELVALUE", "SECOND LINE", "THIRD"} {
				if strings.Contains(stderr, bad) {
					t.Errorf("stderr echoes %q: %q", bad, stderr)
				}
			}
			if !strings.Contains(stderr, "placeholder v1") || !strings.Contains(stderr, "string") {
				t.Errorf("stderr = %q, want the bind ordinal and the actual type", stderr)
			}
		})
	}
	// Subprocess variant: the built binary forwards the driver error
	// verbatim, so the redaction must hold there too.
	code, _, stderr := runSubprocess(t, "query", "--text", sentinel,
		"-e", "SELECT row_order FROM logs LIMIT ?", dir)
	if code != 2 {
		t.Errorf("subprocess: exit code = %d, want 2", code)
	}
	if strings.Contains(stderr, "SENTINELVALUE") || strings.Contains(stderr, "SECOND LINE") {
		t.Errorf("subprocess: stderr echoes the sentinel: %q", stderr)
	}
}

// TestFix35CLILikePatternNoEcho proves a LIKE pattern compilation
// error does not echo the bound pattern (argument data), naming the
// placeholder ordinal and the syntax error code instead.
func TestFix35CLILikePatternNoEcho(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	// Invalid UTF-8 makes the pattern fail to compile; the sentinel
	// rides along so any echo is detectable.
	pattern := "\xff\xfeSENTINELPATTERN%"
	code, _, stderr := runCLI(t, "query", "--text", pattern,
		"-e", "SELECT row_order FROM logs WHERE sev LIKE ?", dir)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if strings.Contains(stderr, "SENTINELPATTERN") {
		t.Errorf("stderr echoes the pattern: %q", stderr)
	}
	if !strings.Contains(stderr, "placeholder v1") {
		t.Errorf("stderr = %q, want the placeholder ordinal", stderr)
	}
	// Subprocess variant with the raw bytes in argv.
	code, _, stderr = runSubprocess(t, "query", "--text", pattern,
		"-e", "SELECT row_order FROM logs WHERE sev LIKE ?", dir)
	if code != 2 {
		t.Errorf("subprocess: exit code = %d, want 2", code)
	}
	if strings.Contains(stderr, "SENTINELPATTERN") {
		t.Errorf("subprocess: stderr echoes the pattern: %q", stderr)
	}
}

// ---------------------------------------------------------------------------
// R8: SIGPIPE reaches the encoder (exit 2, not shell 141); the timeout
// covers the stdin SQL read; the context is rechecked after flushes.
// ---------------------------------------------------------------------------

// runWithClosedPipe runs the built binary with one standard stream
// connected to a pipe whose READ END IS CLOSED BEFORE LAUNCH, so the
// child's first write to that stream gets EPIPE. It returns the exit
// code and whether the process died from a signal (the pre-fix SIGPIPE
// death surfaces as shell status 141; a signaled child has no exit
// code). Fake writers cannot exercise this - only a real pipe can.
func runWithClosedPipe(t *testing.T, stream string, argv ...string) (code int, signaled bool, stdout, stderr string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	// Close the read end BEFORE launching the child.
	if err := r.Close(); err != nil {
		t.Fatalf("closing pipe read end: %v", err)
	}
	cmd := cliCommand(t, argv...)
	var outBuf, errBuf bytes.Buffer
	switch stream {
	case "stdout":
		cmd.Stdout = w
		cmd.Stderr = &errBuf
	case "stderr":
		cmd.Stderr = w
		cmd.Stdout = &outBuf
	default:
		t.Fatalf("unknown stream %q", stream)
	}
	runErr := cmd.Run()
	w.Close()
	stdout, stderr = outBuf.String(), errBuf.String()
	if runErr == nil {
		return 0, false, stdout, stderr
	}
	var ee *exec.ExitError
	if !errors.As(runErr, &ee) {
		t.Fatalf("running dtel-sql %v: %v", argv, runErr)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -1, true, stdout, stderr
	}
	return ee.ExitCode(), false, stdout, stderr
}

// TestFix35SubprocessSigpipeExit2 covers the three output paths the
// review names: query stdout (mid-stream, over the 64 KiB line
// buffer), the assert summary on stdout, and the --show samples on
// stderr. Each must exit 2 with the EPIPE error reaching the encoder,
// not die with SIGPIPE (shell status 141).
func TestFix35SubprocessSigpipeExit2(t *testing.T) {
	fixture := fixtureDir(t, "sealed-logs-spans-metrics")
	multiframe := fixtureDir(t, "sealed-multiframe-logs")

	t.Run("query stdout", func(t *testing.T) {
		// 1500 rows of row_order+sev+body: well over the 64 KiB line
		// buffer, so the EPIPE surfaces mid-stream at a row encode.
		code, signaled, _, stderr := runWithClosedPipe(t, "stdout", "query",
			"-e", "SELECT row_order, sev, body FROM logs", multiframe)
		if signaled {
			t.Fatalf("process died from a signal (shell 141); stderr: %q", stderr)
		}
		if code != 2 {
			t.Errorf("exit code = %d, want 2; stderr: %q", code, stderr)
		}
	})

	t.Run("assert summary stdout", func(t *testing.T) {
		code, signaled, _, stderr := runWithClosedPipe(t, "stdout", "assert",
			"--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", fixture)
		if signaled {
			t.Fatalf("process died from a signal (shell 141); stderr: %q", stderr)
		}
		if code != 2 {
			t.Errorf("exit code = %d, want 2; stderr: %q", code, stderr)
		}
	})

	t.Run("assert --show stderr", func(t *testing.T) {
		// The summary reaches stdout (captured); the --show samples
		// go to the closed stderr and must turn the exit into 2
		// (not the expectation-failure 1, and not a signal death).
		code, signaled, stdout, _ := runWithClosedPipe(t, "stderr", "assert",
			"--empty", "--require", "logs", "--show", "5",
			"-e", "SELECT row_order FROM logs", fixture)
		if signaled {
			t.Fatalf("process died from a signal (shell 141)")
		}
		if code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stdout, `"passed":false`) {
			t.Errorf("stdout = %q, want the completed summary before the sample failure", stdout)
		}
	})
}

// TestFix35TimeoutCoversStdin proves --timeout starts before the stdin
// SQL read: "query --timeout 100ms -f - RUN" with stdin held open and
// idle returns 2 at the deadline instead of waiting indefinitely. An
// open idle pipe plus a separate watchdog guards the test itself
// against a regression that hangs.
func TestFix35TimeoutCoversStdin(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")

	t.Run("in-process", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		defer pw.Close() // releases the blocked ReadAll goroutine
		done := make(chan int, 1)
		go func() {
			var outBuf, errBuf bytes.Buffer
			done <- run(context.Background(),
				[]string{"query", "--timeout", "100ms", "-f", "-", dir},
				pr, &outBuf, &errBuf)
		}()
		select {
		case code := <-done:
			if code != 2 {
				t.Errorf("exit code = %d, want 2 (deadline during the stdin read)", code)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("watchdog: run did not return within 15s; the timeout does not cover the stdin read")
		}
	})

	t.Run("subprocess", func(t *testing.T) {
		cmd := cliCommand(t, "query", "--timeout", "100ms", "-f", "-", dir)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Hold stdin open and idle: never write, never close.
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("wait error = %v, want an exit status", err)
			}
			if ee.ExitCode() != 2 {
				t.Errorf("exit code = %d, want 2; stderr: %q", ee.ExitCode(), errBuf.String())
			}
			if !strings.Contains(errBuf.String(), "deadline") {
				t.Errorf("stderr = %q, want the deadline error", errBuf.String())
			}
		case <-time.After(15 * time.Second):
			cmd.Process.Kill()
			t.Fatal("watchdog: process did not exit within 15s; the timeout does not cover the stdin read")
		}
		stdin.Close()
	})
}

// ---------------------------------------------------------------------------
// R14: --show bounds the COMPLETE diagnostic
// ---------------------------------------------------------------------------

// TestFix35ShowBoundsCompleteDiagnostic proves the 64 KiB cap covers
// the header line, the retained rows AND the omission indicator
// together, that rows stay intact (a too-large row is skipped whole
// and later small rows are still retained), and that the full result
// is always counted.
func TestFix35ShowBoundsCompleteDiagnostic(t *testing.T) {
	t.Run("oversized header emits only the bounded omission line", func(t *testing.T) {
		// A 70 KiB literal lookup key puts ~70 KiB into the column
		// LABEL, so the metadata header line alone exceeds 64 KiB
		// while the sample row itself is tiny (the key is absent,
		// so the lookup reads NULL). The complete diagnostic must
		// stay bounded: no oversized header, only the omission line.
		key := strings.Repeat("k", 70*1024)
		content := logLine("1797076800000000001", `,"sev":"ERROR"`)
		dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 1})
		code, stdout, stderr := runCLI(t, "assert", "--empty", "--require", "logs", "--show", "5",
			"-e", "SELECT attr('"+key+"') FROM logs", dir)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; stderr: %.200q", code, stderr)
		}
		if stdout != "{\"expect\":\"empty\",\"rows\":\"1\",\"passed\":false}\n" {
			t.Errorf("stdout = %q (the full result is still counted)", stdout)
		}
		if len(stderr) > maxSampleBytes {
			t.Errorf("complete diagnostic = %d bytes, exceeds the %d byte bound", len(stderr), maxSampleBytes)
		}
		if strings.Contains(stderr, "kkk") {
			t.Errorf("stderr contains the oversized header label (first 200 bytes: %.200q)", stderr)
		}
		if !strings.Contains(stderr, `{"omitted":"1"}`) {
			t.Errorf("stderr = %q, want the bounded omission indicator", stderr)
		}
	})

	t.Run("large first row does not suppress later small rows", func(t *testing.T) {
		// Row 1 carries a 100 KiB body (skipped whole - rows are
		// never truncated mid-value); rows 2 and 3 are small and
		// must still be retained. The old code capped at the first
		// oversized row and retained nothing at all.
		bigBody := `,"body":"` + strings.Repeat("x", 100*1024) + `"`
		content := logLine("1797076800000000001", bigBody) +
			logLine("1797076800000000002", `,"sev":"INFO"`) +
			logLine("1797076800000000003", `,"sev":"ERROR"`)
		dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 3})
		code, stdout, stderr := runCLI(t, "assert", "--empty", "--require", "logs", "--show", "10",
			"-e", "SELECT row_order, sev, body FROM logs ORDER BY row_order", dir)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; stderr: %.200q", code, stderr)
		}
		if stdout != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" {
			t.Errorf("stdout = %q (the cap never limits the evaluation)", stdout)
		}
		if len(stderr) > maxSampleBytes {
			t.Errorf("complete diagnostic = %d bytes, exceeds the %d byte bound", len(stderr), maxSampleBytes)
		}
		// The small rows after the large one are retained intact.
		if !strings.Contains(stderr, "[\"2\",\"INFO\",null]") {
			t.Errorf("stderr = %.300q, want row 2 retained after the large first row", stderr)
		}
		if !strings.Contains(stderr, "[\"3\",\"ERROR\",null]") {
			t.Errorf("stderr = %.300q, want row 3 retained", stderr)
		}
		if !strings.Contains(stderr, `{"omitted":"1"}`) {
			t.Errorf("stderr = %.300q, want the omission of the large row", stderr)
		}
	})

	t.Run("header rows and omission share one budget", func(t *testing.T) {
		// Three rows whose encoded lines are ~32.7 KiB each: two of
		// them fit the old ROW-ONLY counter (2 x 32.7 KiB <= 64 KiB)
		// but the complete diagnostic (header + 2 rows + omission)
		// exceeds 64 KiB. The new accounting retains only what fits
		// with the header and the omission reserve included.
		body := `,"body":"` + strings.Repeat("y", 32750) + `"`
		content := logLine("1797076800000000001", body) +
			logLine("1797076800000000002", body) +
			logLine("1797076800000000003", body)
		dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 3})
		code, stdout, stderr := runCLI(t, "assert", "--empty", "--require", "logs", "--show", "10",
			"-e", "SELECT row_order, body FROM logs ORDER BY row_order", dir)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; stderr: %.200q", code, stderr)
		}
		if stdout != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" {
			t.Errorf("stdout = %q", stdout)
		}
		if len(stderr) > maxSampleBytes {
			t.Errorf("complete diagnostic = %d bytes, exceeds the %d byte bound (header and omission lines must share the budget)", len(stderr), maxSampleBytes)
		}
		if !strings.Contains(stderr, `{"omitted":"`) {
			t.Errorf("stderr = %.200q, want an omission indicator", stderr)
		}
		// Precondition pin: two row lines really would have fit the
		// old row-only counter, so this case distinguishes the old
		// accounting from the new one.
		rowLines := 0
		for _, line := range strings.Split(strings.TrimRight(stderr, "\n"), "\n") {
			if strings.HasPrefix(line, "[\"") {
				rowLines++
				if len(line)+1 > maxSampleBytes/2 {
					t.Fatalf("test setup: row line %d bytes is not over half the budget; adjust the body size", len(line)+1)
				}
			}
		}
		if rowLines == 0 {
			t.Fatalf("no sample rows retained; test setup does not exercise the shared budget")
		}
	})
}

// ---------------------------------------------------------------------------
// Deferred ISSUE 6/11i: a real subprocess budget failure with no flag
// and tiny input (public defaults unchanged)
// ---------------------------------------------------------------------------

// TestFix35SubprocessJoinSortBudgetExceeded generates one matched log
// and span whose log body holds 1 MiB of repeated ASCII, then runs an
// ordered join projecting l.body 65 times. cachedColumn shares the
// value across the projections while the sort charges each projected
// occurrence (rows.go bufferRows), so the default 64 MiB join budget
// is exceeded with tiny compressed input. The assert command must
// exit 2 with the sort phase in the error and NO pass summary; a
// narrow projection of the same join must succeed.
//
// Card 36 (R10) RE-PINNED the expected charges for the
// architecture-aware 16-byte driver.Value slots (doc/07 D146+): build
// 347 (unchanged: raw content 187 + trace_id 32 + span_id 16 + 48
// entry + 64 key allowances) + sort slots 16 x 66 + 48 = 1104 (was
// 8 x 66 + 48 = 576) + 65 x 1,048,578 string bytes = 68,159,021
// bytes accounted at failure (was 68,158,493) against the 67,108,864
// effective limit. The exact accounted total is pinned below so a
// future unit change cannot pass silently.
func TestFix35SubprocessJoinSortBudgetExceeded(t *testing.T) {
	const traceID = "abcdef0123456789abcdef0123456789"
	const spanID = "1234567890abcdef"
	body := strings.Repeat("x", 1<<20) // 1 MiB of repeated ASCII
	log := logLine("1797076800000000001",
		`,"trace_id":"`+traceID+`","span_id":"`+spanID+`","body":"`+body+`"`)
	span := spanLine("1797076800000000001", "")
	dir := writeScratchRun(t, map[string]string{"log": log, "span": span}, []string{"log", "span"})
	writeReport(t, dir, map[string]any{"logs": 1, "spans": 1})

	join := "FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	wide := "SELECT " + strings.TrimSuffix(strings.Repeat("l.body, ", 65), ", ") + " " + join + " ORDER BY l.row_order"
	narrow := "SELECT l.row_order " + join + " ORDER BY l.row_order"

	// The wide projection exceeds the default budget in the sort
	// phase: exit 2, the phase named, the re-pinned exact accounted
	// total (card 36 R10: build 347 + slots 1104 + 65 x 1,048,578 =
	// 68,159,021 against the 67,108,864 effective limit), and no pass
	// summary.
	code, stdout, stderr := runSubprocess(t, "assert", "--nonempty",
		"--require", "logs", "--require", "spans", "-e", wide, dir)
	if code != 2 {
		t.Errorf("wide assert: exit code = %d, want 2; stdout: %q stderr: %.300q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "phase sort") {
		t.Errorf("wide assert: stderr = %.300q, want the sort phase named", stderr)
	}
	if !strings.Contains(stderr, "68159021 bytes accounted") {
		t.Errorf("wide assert: stderr = %.300q, want the re-pinned 68159021 bytes accounted (card 36 R10 units)", stderr)
	}
	if !strings.Contains(stderr, "effective limit of 67108864 bytes") {
		t.Errorf("wide assert: stderr = %.300q, want the effective 64 MiB limit named", stderr)
	}
	if strings.Contains(stdout, `"passed":true`) {
		t.Errorf("wide assert: stdout = %q, must not carry a pass summary", stdout)
	}
	// The query command fails the same way (exit 2, sort phase, same
	// accounted total).
	code, _, stderr = runSubprocess(t, "query", "-e", wide, dir)
	if code != 2 {
		t.Errorf("wide query: exit code = %d, want 2; stderr: %.300q", code, stderr)
	}
	if !strings.Contains(stderr, "phase sort") {
		t.Errorf("wide query: stderr = %.300q, want the sort phase named", stderr)
	}
	if !strings.Contains(stderr, "68159021 bytes accounted") {
		t.Errorf("wide query: stderr = %.300q, want the re-pinned 68159021 bytes accounted", stderr)
	}

	// The narrow projection of the same join succeeds under the same
	// public defaults.
	code, stdout, stderr = runSubprocess(t, "assert", "--nonempty",
		"--require", "logs", "--require", "spans", "-e", narrow, dir)
	if code != 0 {
		t.Errorf("narrow assert: exit code = %d, want 0; stdout: %q stderr: %.300q", code, stdout, stderr)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"1\",\"passed\":true}\n" {
		t.Errorf("narrow assert: stdout = %q, want the one-row pass summary", stdout)
	}
	code, stdout, stderr = runSubprocess(t, "query", "-e", narrow, dir)
	if code != 0 {
		t.Errorf("narrow query: exit code = %d, want 0; stderr: %.300q", code, stderr)
	}
	if !strings.Contains(stdout, "[\"1\"]") {
		t.Errorf("narrow query: stdout = %q, want the joined row", stdout)
	}
}
