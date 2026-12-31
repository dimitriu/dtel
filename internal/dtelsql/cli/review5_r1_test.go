package sqlcli

// Review 5 (review-codex-5.txt) R1: relative CLI operands can still
// select the wrong capture. These are the subprocess-level
// reproduction tests for the shared anchor-first resolver
// (dtelsql.ResolveRunDir, used by the CLI at entry), written against
// the reviewer's exact scenarios and observed failing on the unfixed
// HEAD:
//
//   - with the process working directory reached through
//     `cd -L a/latest` (logical PWD a/latest, physical cwd b/child,
//     a/latest -> ../b/child), assert on ../run exited 0 (rows 14)
//     although the PHYSICAL target b/run says capture=incomplete;
//     the old EvalSymlinks-then-Abs sequence cleaned latest/..
//     lexically against the logical PWD and validated a/run;
//   - with a/blocked mode 000 the kernel refuses stat
//     a/blocked/../run, but the CLI passed with 14 rows because
//     EvalSymlinks discards ".." without testing search permission;
//   - check.sh --full-capture on a directory named "run\n" (or a
//     symlink to it) printed 10/10 PASS because command substitution
//     stripped the trailing newline from pwd output and collapsed
//     the path to the valid sibling "run".
//
// Every scenario builds private directories under t.TempDir (private
// copies of the fixtures); no committed capture is modified. The
// driver-level pins (OpenRun/Ping/Query) live in the root package
// (review5_r1_test.go).

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// review5R1Env builds the subprocess environment with an explicit
// PWD. logical != "" sets PWD to the logical path (the child's
// os.Getwd then returns it, because it names the same directory as
// the physical cwd - exactly like `cd -L` in the shell); logical == ""
// removes PWD entirely (Getwd falls back to the physical cwd). Any
// inherited PWD is filtered out first so the scenario is deterministic.
func review5R1Env(logical string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "PWD=") {
			continue
		}
		env = append(env, e)
	}
	if logical != "" {
		env = append(env, "PWD="+logical)
	}
	return env
}

// review5R1RunCLI runs the built binary with the given working
// directory (the PHYSICAL cwd) and an explicit logical PWD (empty =
// PWD removed), and returns exit code and streams.
func review5R1RunCLI(t *testing.T, dir, logicalPWD string, argv ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := cliCommand(t, argv...)
	cmd.Dir = dir
	cmd.Env = review5R1Env(logicalPWD)
	var outBuf, errBuf bytes.Buffer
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
	t.Fatalf("running dtel-sql %v: %v", argv, err)
	return -1, "", ""
}

// review5R1AssertRows runs the reviewer's direct assertion
// (assert --require spans --nonempty -e 'SELECT row_order FROM
// spans') and returns the exit code and the summary's rows value.
func review5R1AssertRows(t *testing.T, dir, logicalPWD, operand string) (code int, rows string, stderr string) {
	t.Helper()
	code, stdout, stderr := review5R1RunCLI(t, dir, logicalPWD,
		"assert", "--require", "spans", "--nonempty",
		"-e", "SELECT row_order FROM spans", operand)
	var summary struct {
		Expect string `json:"expect"`
		Rows   string `json:"rows"`
		Passed bool   `json:"passed"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &summary); err == nil {
		rows = summary.Rows
	}
	return code, rows, stderr
}

// review5R1QuerySpanRows runs query -e 'SELECT row_order FROM spans'
// and returns the exit code and the number of DATA rows (stdout lines
// minus the metadata header); rows is -1 when the command failed.
func review5R1QuerySpanRows(t *testing.T, dir, logicalPWD, operand string) (code, rows int, stderr string) {
	t.Helper()
	code, stdout, stderr := review5R1RunCLI(t, dir, logicalPWD,
		"query", "-e", "SELECT row_order FROM spans", operand)
	if code != 0 {
		return code, -1, stderr
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	return code, len(lines) - 1, stderr
}

// TestReview5R1CLILogicalPWDSelectsPhysical is the reviewer's
// logical-PWD reproduction through the BUILT binary, for BOTH
// commands (query and assert), BOTH choices of which run is
// incomplete, and a PWD-removed control:
//
//   - direction 1: the lexical target a/run is complete (14 spans)
//     and the PHYSICAL target b/run says capture=incomplete (2
//     spans). Under an explicit logical PWD the operand ../run must
//     select b/run: assert exits 2 (incomplete evidence), query
//     reads b/run's 2 rows. On the unfixed code assert exited 0 with
//     14 rows and query read 14 rows from a/run.
//   - direction 2: the reverse swap - a/run incomplete, b/run
//     complete. The operand must select b/run positively: assert
//     exits 0 with b/run's row count, query reads b/run's rows. On
//     the unfixed code assert exited 2 (it validated the incomplete
//     a/run).
//   - PWD-removed control: the same invocations without PWD in the
//     environment must select the same physical target (Getwd falls
//     back to the physical cwd; the review noted the unfixed code
//     only swapped when the logical PWD was present).
//
// Direct controls on the absolute a/run and b/run operands pin what
// each capture contains.
func TestReview5R1CLILogicalPWDSelectsPhysical(t *testing.T) {
	// pwdModes: explicit logical PWD (a/latest) and PWD removed.
	// Both must select the same physical target after the fix.
	for _, direction := range []string{"incomplete-physical", "incomplete-lexical"} {
		t.Run(direction, func(t *testing.T) {
			root := review4R1Scene(t)
			oo := fixtureDir(t, "sealed-openobserve-outage")     // 14 spans
			lsm := fixtureDir(t, "sealed-logs-spans-metrics")    // 2 spans
			pc := fixtureDir(t, "sealed-petclinic-registration") // complete petclinic capture
			aRun := filepath.Join(root, "a", "run")
			bRun := filepath.Join(root, "b", "run")
			if direction == "incomplete-physical" {
				review4R1CopyDir(t, oo, aRun)
				review4R1CopyDir(t, lsm, bRun)
				review4R1SetCapture(t, bRun, "incomplete")
			} else {
				review4R1CopyDir(t, oo, aRun)
				review4R1SetCapture(t, aRun, "incomplete")
				review4R1CopyDir(t, pc, bRun)
			}

			physCWD := filepath.Join(root, "b", "child")
			logicalPWD := filepath.Join(root, "a", "latest")

			// Direct controls (absolute operands, ordinary env): learn
			// what each capture contains.
			aCode, aRows, _ := review5R1AssertRows(t, root, "", aRun)
			bCode, bRows, bErr := review5R1AssertRows(t, root, "", bRun)
			if direction == "incomplete-physical" {
				if aCode != 0 || aRows != "14" {
					t.Fatalf("control assert on a/run: exit = %d, rows = %q; want 0 and 14", aCode, aRows)
				}
				if bCode != 2 {
					t.Fatalf("control assert on b/run: exit = %d, want 2 (incomplete); stderr: %s", bCode, bErr)
				}
			} else {
				if aCode != 2 {
					t.Fatalf("control assert on a/run: exit = %d, want 2 (incomplete)", aCode)
				}
				if bCode != 0 {
					t.Fatalf("control assert on b/run: exit = %d, want 0; stderr: %s", bCode, bErr)
				}
			}
			_, bQueryRows, _ := review5R1QuerySpanRows(t, root, "", bRun)
			if bQueryRows < 0 {
				t.Fatalf("control query on b/run failed (b/run must be a readable sealed run)")
			}

			for _, mode := range []struct {
				name string
				pwd  string
			}{
				{"logical-PWD", logicalPWD},
				{"PWD-removed", ""},
			} {
				t.Run(mode.name, func(t *testing.T) {
					// assert must validate the PHYSICAL target b/run.
					code, rows, stderr := review5R1AssertRows(t, physCWD, mode.pwd, "../run")
					if code != bCode || rows != bRows {
						t.Errorf("assert ../run (%s): exit = %d, rows = %q; want exit %d, rows %q (the PHYSICAL target b/run; the lexical target a/run gives exit %d rows %q); stderr: %s",
							mode.name, code, rows, bCode, bRows, aCode, aRows, stderr)
					}
					// query must read the PHYSICAL target b/run's rows.
					qCode, qRows, qErr := review5R1QuerySpanRows(t, physCWD, mode.pwd, "../run")
					if qCode != 0 || qRows != bQueryRows {
						t.Errorf("query ../run (%s): exit = %d, rows = %d; want exit 0, rows %d (the PHYSICAL target b/run); stderr: %s",
							mode.name, qCode, qRows, bQueryRows, qErr)
					}
				})
			}
		})
	}
}

// TestReview5R1CLIBlockedParentRefused pins the blocked/..
// permission bypass through the BUILT binary: with a/blocked mode
// 000 the kernel refuses stat a/blocked/../run, so both commands
// must exit 2 instead of passing with a/run's rows. On the unfixed
// code both exited 0 (14 rows) because EvalSymlinks discarded ".."
// without testing search permission on blocked.
//
// The test runs ONLY as a non-root user: root bypasses directory
// search permission, so as root the scenario cannot be exercised and
// the test skips explicitly rather than silently passing.
func TestReview5R1CLIBlockedParentRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root (euid 0): mode-000 directories do not block root, so the permission refusal cannot be exercised here; rerun as a non-root user")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "blocked"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	review4R1CopyDir(t, fixtureDir(t, "sealed-openobserve-outage"), filepath.Join(root, "a", "run"))
	blocked := filepath.Join(root, "a", "blocked")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatalf("chmod 000: %v", err)
	}
	t.Cleanup(func() { os.Chmod(blocked, 0o755) })

	// Guard against false confidence: the kernel must actually
	// refuse the operand in this environment (plain concatenation -
	// filepath.Join would clean away "blocked/..").
	if _, err := os.Stat(root + "/a/blocked/../run"); err == nil {
		t.Fatalf("test setup: the kernel did NOT refuse stat on a/blocked/../run; the permission scenario is not active in this environment")
	}

	operand := "a/blocked/../run"
	if code, rows, stderr := review5R1AssertRows(t, root, "", operand); code != 2 {
		t.Errorf("assert on %s: exit = %d, rows = %q; want exit 2 (the kernel refuses the operand); stderr: %s", operand, code, rows, stderr)
	}
	if code, _, stderr := review5R1RunCLI(t, root, "", "query", "-e", "SELECT row_order FROM spans", operand); code != 2 {
		t.Errorf("query on %s: exit = %d; want exit 2 (the kernel refuses the operand); stderr: %s", operand, code, stderr)
	}
	// Control: the ordinary path keeps working.
	if code, rows, _ := review5R1AssertRows(t, root, "", "a/run"); code != 0 || rows != "14" {
		t.Errorf("control assert on a/run: exit = %d, rows = %q; want 0 and 14", code, rows)
	}
}

// TestReview5R1CheckShNewlinePathNeverPasses pins the check.sh
// physical-path handoff (review 5 R1): command substitution strips
// trailing newlines, so a real directory named "run\n" - or a
// symlink to it - used to collapse to the valid sibling "run" and
// the harness printed 10/10 PASS on the wrong capture. The harness
// must now refuse such a physical path with exit 2 and never print
// a PASS, for the direct operand and the symlink operand alike.
//
// Review 5 final (doc/18 ISSUE 60): exit 2 alone is not enough - the
// LF-named sibling is an EMPTY directory, so the unrelated
// "requests.ndjson not found" derivation failure would also exit 2
// without exercising the sentinel LF rejection. For BOTH operands
// the test therefore requires the physical-run-resolution diagnostic
// on stderr ("full-capture run directory: cannot resolve the run
// directory physically") and rejects the unrelated missing-requests
// path. Positive controls (the ordinary directory and a symlink to
// it) must keep passing.
func TestReview5R1CheckShNewlinePathNeverPasses(t *testing.T) {
	bin := cliHarnessBinary(t)
	env := []string{"DTEL_SQL=" + bin}
	root := t.TempDir()
	// A valid baseline capture in run (private copy) and an EMPTY
	// sibling whose name is "run" followed by a literal newline.
	review4R1CopyDir(t, fixtureDir(t, "full-capture/openobserve-baseline"), filepath.Join(root, "run"))
	lfName := "run\n"
	if err := os.Mkdir(filepath.Join(root, lfName), 0o755); err != nil {
		t.Fatalf("mkdir the LF-named sibling: %v", err)
	}
	if err := os.Symlink(lfName, filepath.Join(root, "linknl")); err != nil {
		t.Fatalf("symlink linknl: %v", err)
	}
	if err := os.Symlink("run", filepath.Join(root, "linkok")); err != nil {
		t.Fatalf("symlink linkok: %v", err)
	}

	for _, operand := range []string{lfName, "linknl"} {
		code, stdout, stderr := runCheckSh(t, root, env, "--full-capture", operand, "--mode", "baseline")
		if code != 2 {
			t.Errorf("check.sh --full-capture %q: exit = %d, want 2 (a physical path containing a newline must be refused, not collapsed to run); stdout:\n%s\nstderr:\n%s", operand, code, stdout, stderr)
		}
		// Doc/18 ISSUE 60: the refusal must come from the physical
		// run-directory resolution (the sentinel LF rejection), not
		// from any later failure - an empty LF-named directory would
		// otherwise also exit 2 on the missing requests.ndjson
		// without the newline rejection ever being exercised.
		if !strings.Contains(stderr, "full-capture run directory: cannot resolve the run directory physically") {
			t.Errorf("check.sh --full-capture %q: stderr missing the physical-run-resolution diagnostic (the sentinel LF rejection must be what refuses the operand); stderr:\n%s", operand, stderr)
		}
		if strings.Contains(stderr, "requests.ndjson") {
			t.Errorf("check.sh --full-capture %q: the unrelated missing-requests.ndjson path satisfied the refusal instead of the sentinel LF rejection; stderr:\n%s", operand, stderr)
		}
		if strings.Contains(stdout, "final: PASS") {
			t.Errorf("check.sh --full-capture %q printed a PASS on a newline-collapsed path; stdout:\n%s", operand, stdout)
		}
		if strings.Contains(stdout, "ok       ") {
			t.Errorf("check.sh --full-capture %q ran checks despite the refused path; stdout:\n%s", operand, stdout)
		}
	}

	// Positive controls: the ordinary directory and a symlink to it
	// keep passing (normal paths and existing harness behavior are
	// preserved).
	for _, operand := range []string{"run", "linkok"} {
		code, stdout, stderr := runCheckSh(t, root, env, "--full-capture", operand, "--mode", "baseline")
		if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
			t.Errorf("control check.sh --full-capture %q: exit = %d, want 0 with final PASS; stdout:\n%s\nstderr:\n%s", operand, code, stdout, stderr)
		}
	}
}
