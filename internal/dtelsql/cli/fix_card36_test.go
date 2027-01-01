package sqlcli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dimitriu/dtel/internal/dtelsql/closehook"
)

// Card 36 (second-review wave C, review-codex-2.txt R7) CLI regression
// tests: the CLI must exit 2 on a close failure. The driver now
// propagates a normal close failure as a non-EOF error through Next
// and Close (root-package TestFix36CloseError*); these tests pin the
// CLI mapping - runQuery and runAssert check Rows.Err and Close after
// the row loop, so the failure exits 2 with the error on stderr and
// no pass summary.
//
// The failing closer is injected through dtelsql/internal/closehook:
// in-process tests set OnClose directly (a plain exported variable,
// reachable only from inside the process). The subprocess tests need
// the hook inside the CHILD process, so they build the CLI with
//   go build -tags testhooks
// which compiles internal/closehook/closehook_testhooks.go - the only
// file that reads the DTEL_SQL_TEST_FAIL_CLOSE environment variable
// (card 36 follow-up, doc/07 D153). A DEFAULT build contains no hook
// and no env-var lookup: TestFix36SubprocessDefaultBuildIgnoresEnvVar
// pins that setting the variable on a default-built binary has NO
// effect. Exit codes are asserted as a real process, never through
// go run.

// TestFix36CLICloseErrorExit2 proves the in-process adapter exits 2
// on a close failure for both commands, with the close error on
// stderr and no pass summary.
func TestFix36CLICloseErrorExit2(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	sentinel := errors.New("injected close failure (fix36 cli)")
	prev := closehook.OnClose
	closehook.OnClose = func(name string) error {
		return fmt.Errorf("close %s: %w", name, sentinel)
	}
	defer func() { closehook.OnClose = prev }()

	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"query", []string{"query", "-e", "SELECT row_order FROM logs", dir}},
		{"query ordered", []string{"query", "-e", "SELECT row_order FROM logs ORDER BY row_order", dir}},
		{"query early LIMIT", []string{"query", "-e", "SELECT row_order FROM logs LIMIT 1", dir}},
		{"assert", []string{"assert", "--require", "logs", "--nonempty", "-e", "SELECT row_order FROM logs", dir}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLI(t, tc.argv...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2; stdout: %q stderr: %q", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "injected close failure") {
				t.Errorf("stderr = %q, want the close failure named", stderr)
			}
			if strings.Contains(stdout, `"passed":true`) {
				t.Errorf("stdout = %q, must not carry a pass summary", stdout)
			}
		})
	}
}

// cliBinaryTesthooks builds the CLI with -tags testhooks into a
// TEST-SCOPED temp dir (tb.TempDir, removed by the testing framework
// even on failure - no package-lifetime dir needed for this
// single-test binary). ONLY this binary honors
// DTEL_SQL_TEST_FAIL_CLOSE; the default cliBinary does not (see
// TestFix36SubprocessDefaultBuildIgnoresEnvVar). Card 36 follow-up,
// doc/07 D153.
func cliBinaryTesthooks(tb testing.TB) string {
	tb.Helper()
	binPath := filepath.Join(tb.TempDir(), "dtel-combined-testhooks")
	rootDir, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		tb.Fatalf("resolving combined module root: %v", err)
	}
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	cmd := exec.Command(goBin, "build", "-tags", "testhooks", "-o", binPath, ".")
	cmd.Dir = rootDir
	cmd.Env = append(os.Environ(), "GOMAXPROCS=2")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("go build -tags testhooks combined root: %v: %s", err, out)
	}
	return binPath
}

// runSubprocessEnv runs the given built binary with extra environment
// variables and returns its exit code and captured streams.
func runSubprocessEnv(tb testing.TB, binPath string, env []string, argv ...string) (code int, stdout, stderr string) {
	tb.Helper()
	cmd := combinedCommand(binPath, argv...)
	cmd.Env = append(os.Environ(), env...)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return 0, outBuf.String(), errBuf.String()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), outBuf.String(), errBuf.String()
	}
	tb.Fatalf("running dtel-sql %v: %v", argv, err)
	return -1, "", ""
}

// TestFix36SubprocessCloseErrorExit2 proves a testhooks-built binary
// exits 2 on a close failure (real subprocess, exit code asserted as
// a process). REQUIREMENT: this test builds the CLI with
// -tags testhooks (cliBinaryTesthooks) - that tag compiles
// internal/closehook/closehook_testhooks.go, the only file reading
// DTEL_SQL_TEST_FAIL_CLOSE; the variable makes every scanner close
// fail, and both the query and the assert command must map that to
// exit 2 with the close error on stderr and no pass summary. Without
// the variable the same commands succeed (control).
func TestFix36SubprocessCloseErrorExit2(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	bin := cliBinaryTesthooks(t)
	env := []string{"DTEL_SQL_TEST_FAIL_CLOSE=waveC"}

	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"query", []string{"query", "-e", "SELECT row_order FROM logs", dir}},
		{"query ordered", []string{"query", "-e", "SELECT row_order FROM logs ORDER BY row_order", dir}},
		{"assert", []string{"assert", "--require", "logs", "--nonempty", "-e", "SELECT row_order FROM logs", dir}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runSubprocessEnv(t, bin, env, tc.argv...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2; stdout: %q stderr: %q", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "injected close failure") {
				t.Errorf("stderr = %q, want the close failure named", stderr)
			}
			if !strings.Contains(stderr, "DTEL_SQL_TEST_FAIL_CLOSE=waveC") {
				t.Errorf("stderr = %q, want the injection marker", stderr)
			}
			if strings.Contains(stdout, `"passed":true`) {
				t.Errorf("stdout = %q, must not carry a pass summary", stdout)
			}
		})
	}

	// Control: the same testhooks binary WITHOUT the variable
	// succeeds (the hook stays nil).
	code, stdout, stderr := runSubprocessEnv(t, bin, nil, "query", "-e", "SELECT row_order FROM logs", dir)
	if code != 0 {
		t.Errorf("control query: exit code = %d, want 0; stderr: %q", code, stderr)
	}
	if !strings.Contains(stdout, `["1"]`) {
		t.Errorf("control query: stdout = %q, want the rows", stdout)
	}
}

// TestFix36SubprocessDefaultBuildIgnoresEnvVar pins the card 36
// follow-up requirement (doc/07 D153): a DEFAULT-built binary
// contains no hook and no env-var lookup, so setting
// DTEL_SQL_TEST_FAIL_CLOSE in its environment must have NO effect -
// the query and assert commands succeed exactly as without the
// variable, and no injected close failure appears anywhere. This is
// the proof that production binaries cannot be made to fail scanner
// closes through their environment.
func TestFix36SubprocessDefaultBuildIgnoresEnvVar(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	bin := cliBinary(t) // DEFAULT build: no testhooks tag
	env := []string{"DTEL_SQL_TEST_FAIL_CLOSE=waveC"}

	code, stdout, stderr := runSubprocessEnv(t, bin, env, "query", "-e", "SELECT row_order FROM logs", dir)
	if code != 0 {
		t.Errorf("default-build query with env var: exit code = %d, want 0 (the hook must be absent); stderr: %q", code, stderr)
	}
	if !strings.Contains(stdout, `["1"]`) || !strings.Contains(stdout, `["3"]`) {
		t.Errorf("default-build query with env var: stdout = %q, want all rows", stdout)
	}
	if strings.Contains(stderr, "injected close failure") || strings.Contains(stdout, "injected close failure") {
		t.Errorf("default build honored the env var: stderr=%q stdout=%q", stderr, stdout)
	}

	code, stdout, stderr = runSubprocessEnv(t, bin, env, "assert", "--require", "logs", "--nonempty", "-e", "SELECT row_order FROM logs", dir)
	if code != 0 {
		t.Errorf("default-build assert with env var: exit code = %d, want 0; stderr: %q", code, stderr)
	}
	if stdout != "{\"expect\":\"nonempty\",\"rows\":\"3\",\"passed\":true}\n" {
		t.Errorf("default-build assert with env var: stdout = %q, want the pass summary", stdout)
	}
	if strings.Contains(stderr, "injected close failure") {
		t.Errorf("default build honored the env var: stderr = %q", stderr)
	}
}
