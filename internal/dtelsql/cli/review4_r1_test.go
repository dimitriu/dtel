package sqlcli

// Review 4 (review-codex-4.txt) R1 / doc-18 ISSUE 37: source path
// cleanup can silently select a different capture. These are the
// subprocess-level reproduction tests (direct CLI and the check.sh
// harness), written BEFORE the fix and observed failing on the
// unfixed HEAD:
//
//   - assert on a/latest/../run exited 0 (rows 14) although the
//     PHYSICAL target b/run says capture=incomplete;
//   - assert on a/missing/../run exited 0 although the intermediate
//     directory does not exist;
//   - check.sh --live a/latest/../run printed 8 ok / PASS exit 0
//     while --live b/run errored exit 2.
//
// Every scenario builds the reviewer's exact layout in a private
// temp dir: a/latest is a symlink to ../b/child, so the operand
// a/latest/../run resolves PHYSICALLY to b/run (what the shell,
// jq and the kernel select) and LEXICALLY to a/run (what
// filepath.Join/Clean/Abs selected before the fix).
//
// The incomplete target must never produce a pass, in either swap
// direction, at both the CLI and the harness level.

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

// review4R1Scene builds the reviewer's directory layout under a
// private temp dir and returns its absolute root:
//
//	root/a/           (real directory)
//	root/b/child/     (real directory)
//	root/a/latest -> ../b/child   (symlink)
//
// so "a/latest/../run" resolves physically to root/b/run and
// lexically to root/a/run.
func review4R1Scene(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"a", filepath.Join("b", "child")} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}
	if err := os.Symlink("../b/child", filepath.Join(root, "a", "latest")); err != nil {
		t.Fatalf("symlink a/latest: %v", err)
	}
	return root
}

// review4R1CopyDir copies a fixture directory to dst (cp -R
// semantics, like the reviewer's reproduction).
func review4R1CopyDir(t *testing.T, src, dst string) {
	t.Helper()
	cmd := exec.Command("cp", "-R", src, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cp -R %s %s: %v\n%s", src, dst, err, out)
	}
}

// review4R1SetCapture rewrites report.json's capture field in the
// run directory dir (the reviewer's sed).
func review4R1SetCapture(t *testing.T, dir, capture string) {
	t.Helper()
	path := filepath.Join(dir, "report.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	old := []byte(`"capture":"complete"`)
	novel := []byte(`"capture":"` + capture + `"`)
	if !bytes.Contains(b, old) {
		t.Fatalf("test setup: %s has no %q field to rewrite", path, old)
	}
	b = bytes.Replace(b, old, novel, 1)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// review4R1WriteRequests writes the live-mode requests.ndjson with
// the outage phase IDs that match the openobserve fixture (the
// reviewer's printf).
func review4R1WriteRequests(t *testing.T, dir string) {
	t.Helper()
	content := `{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9","span_id":"7733093fb1b18d75"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "requests.ndjson"), []byte(content), 0o644); err != nil {
		t.Fatalf("write requests.ndjson: %v", err)
	}
}

// review4R1RunCLI runs the built binary with the given working
// directory (empty = inherit) and returns exit code and streams.
func review4R1RunCLI(t *testing.T, dir string, argv ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := cliCommand(t, argv...)
	cmd.Dir = dir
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

// review4R1AssertRows runs the reviewer's direct assertion
// (assert --require spans --nonempty -e 'SELECT row_order FROM
// spans') and returns the exit code and the summary's rows value.
func review4R1AssertRows(t *testing.T, dir, operand string) (code int, rows string, stderr string) {
	t.Helper()
	code, stdout, stderr := review4R1RunCLI(t, dir,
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

// TestReview4R1CLIIncompletePhysicalNeverPasses is the reviewer's
// direct CLI reproduction, direction 1: the LEXICAL target a/run is
// complete and the PHYSICAL target b/run says capture=incomplete.
// The operand a/latest/../run must exit 2 (the incomplete physical
// target is the one validated) - on the unfixed code it exited 0
// with rows 14 because the lexical cleanup validated a/run.
func TestReview4R1CLIIncompletePhysicalNeverPasses(t *testing.T) {
	root := review4R1Scene(t)
	oo := fixtureDir(t, "sealed-openobserve-outage")
	review4R1CopyDir(t, oo, filepath.Join(root, "a", "run"))
	review4R1CopyDir(t, oo, filepath.Join(root, "b", "run"))
	review4R1SetCapture(t, filepath.Join(root, "b", "run"), "incomplete")

	// The operand from the review: physical target b/run (incomplete).
	code, rows, stderr := review4R1AssertRows(t, root, "a/latest/../run")
	if code != 2 {
		t.Errorf("assert on a/latest/../run: exit = %d, rows = %q; want exit 2 (the PHYSICAL target b/run is incomplete and must never produce a pass); stderr: %s", code, rows, stderr)
	}
	// The absolute spelling must agree (built by concatenation:
	// filepath.Join would clean away "latest/..").
	code, _, _ = review4R1AssertRows(t, root, root+"/a/latest/../run")
	if code != 2 {
		t.Errorf("assert on the absolute tricky operand: exit = %d, want 2", code)
	}

	// Controls: the two targets directly.
	if code, rows, _ := review4R1AssertRows(t, root, "a/run"); code != 0 || rows != "14" {
		t.Errorf("control assert on a/run: exit = %d, rows = %q; want 0 and 14 (the complete lexical target)", code, rows)
	}
	if code, _, _ := review4R1AssertRows(t, root, "b/run"); code != 2 {
		t.Errorf("control assert on b/run: exit = %d, want 2 (incomplete)", code)
	}
}

// TestReview4R1CLIReverseSwapPhysicalComplete is direction 2 (the
// reverse swap) with DIFFERENT row counts in the two captures: the
// lexical target a/run is incomplete (openobserve excerpt, 14
// spans) and the physical target b/run is complete (petclinic
// excerpt, 34 spans). The operand must exit 0 with the PHYSICAL
// target's row count - on the unfixed code it exited 2 because the
// lexical cleanup validated the incomplete a/run. This proves the
// fix selects the physical target positively, not by refusing
// everything.
func TestReview4R1CLIReverseSwapPhysicalComplete(t *testing.T) {
	root := review4R1Scene(t)
	review4R1CopyDir(t, fixtureDir(t, "sealed-openobserve-outage"), filepath.Join(root, "a", "run"))
	review4R1SetCapture(t, filepath.Join(root, "a", "run"), "incomplete")
	review4R1CopyDir(t, fixtureDir(t, "sealed-petclinic-registration"), filepath.Join(root, "b", "run"))

	// Control: the physical target directly, to learn its row count.
	wantCode, wantRows, stderr := review4R1AssertRows(t, root, "b/run")
	if wantCode != 0 {
		t.Fatalf("control assert on b/run: exit = %d, want 0; stderr: %s", wantCode, stderr)
	}
	if wantRows == "14" {
		t.Fatalf("test setup: the two captures must have DIFFERENT row counts (both gave 14)")
	}

	code, rows, stderr := review4R1AssertRows(t, root, "a/latest/../run")
	if code != 0 || rows != wantRows {
		t.Errorf("assert on a/latest/../run: exit = %d, rows = %q; want exit 0 with the PHYSICAL target b/run's rows %q (the incomplete lexical target a/run must not be validated); stderr: %s", code, rows, wantRows, stderr)
	}
	// Control: the incomplete lexical target directly.
	if code, _, _ := review4R1AssertRows(t, root, "a/run"); code != 2 {
		t.Errorf("control assert on a/run: exit = %d, want 2 (incomplete)", code)
	}
}

// TestReview4R1CLIMissingIntermediate pins that an operand with a
// missing intermediate directory is a resolution failure (exit 2)
// for BOTH commands - on the unfixed code assert exited 0 (rows 14)
// and query exited 0 because the lexical cleanup removed
// missing/.. and read a/run.
func TestReview4R1CLIMissingIntermediate(t *testing.T) {
	root := review4R1Scene(t)
	review4R1CopyDir(t, fixtureDir(t, "sealed-openobserve-outage"), filepath.Join(root, "a", "run"))
	operand := "a/missing/../run"

	code, rows, stderr := review4R1AssertRows(t, root, operand)
	if code != 2 {
		t.Errorf("assert on a/missing/../run: exit = %d, rows = %q; want exit 2 (resolution failure: the intermediate directory does not exist); stderr: %s", code, rows, stderr)
	}
	code, _, stderr = review4R1RunCLI(t, root, "query", "-e", "SELECT row_order FROM spans", operand)
	if code != 2 {
		t.Errorf("query on a/missing/../run: exit = %d; want exit 2 (resolution failure); stderr: %s", code, stderr)
	}
	// Control: the existing target directly still works.
	if code, _, _ := review4R1AssertRows(t, root, "a/run"); code != 0 {
		t.Errorf("control assert on a/run: exit = %d, want 0", code)
	}
}

// TestReview4R1CLIOrdinaryParentReference pins that an ordinary
// parent reference keeps working after the fix: ../capture from a
// sibling subdirectory, and ../sub/../capture with an existing
// intermediate, both select the same capture (no symlinks involved,
// so lexical and physical agree).
func TestReview4R1CLIOrdinaryParentReference(t *testing.T) {
	root := t.TempDir()
	review4R1CopyDir(t, fixtureDir(t, "sealed-openobserve-outage"), filepath.Join(root, "capture"))
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, operand := range []string{"../capture", "../sub/../capture"} {
		code, rows, stderr := review4R1AssertRows(t, sub, operand)
		if code != 0 || rows != "14" {
			t.Errorf("assert on %q from sub: exit = %d, rows = %q; want 0 and 14 (an ordinary parent reference must keep working); stderr: %s", operand, code, rows, stderr)
		}
	}
}

// TestReview4R1CLITerminalSymlinkRunID pins the TERMINAL SYMLINK
// DECISION at the CLI level (for doc/07): when the run directory
// itself is a symlink it is resolved, and run_id derives from the
// PHYSICAL target's base name - the symlink spelling and the real
// spelling of one capture share a single run_id. On the unfixed
// code run_id was the link name ("latest"), so this test fails
// there.
func TestReview4R1CLITerminalSymlinkRunID(t *testing.T) {
	root := t.TempDir()
	review4R1CopyDir(t, fixtureDir(t, "sealed-openobserve-outage"), filepath.Join(root, "real-capture"))
	if err := os.Symlink("real-capture", filepath.Join(root, "latest")); err != nil {
		t.Fatalf("symlink latest: %v", err)
	}

	code, stdout, stderr := review4R1RunCLI(t, root, "query", "-e", "SELECT run_id FROM spans LIMIT 1", "latest")
	if code != 0 {
		t.Fatalf("query via the terminal symlink: exit = %d; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `["real-capture"]`) {
		t.Errorf("run_id via the terminal symlink: stdout = %q; want a row [\"real-capture\"] (decision: run_id derives from the physical target's base name, not the link name %q)", stdout, "latest")
	}
	if strings.Contains(stdout, `["latest"]`) {
		t.Errorf("run_id via the terminal symlink used the LINK name: stdout = %q", stdout)
	}
	// The symlinked capture asserts clean against its own evidence.
	if code, _, _ := review4R1AssertRows(t, root, "latest"); code != 0 {
		t.Errorf("assert via the terminal symlink: exit = %d, want 0", code)
	}
}

// TestReview4R1CheckShLiveIncompletePhysicalNeverPasses is the
// reviewer's harness reproduction, direction 1: check.sh --live on
// the tricky operand must exit 2 (it resolves the directory
// physically, so the incomplete b/run is validated) and must never
// print a PASS - on the unfixed code it printed 8 ok / PASS exit 0
// because the shell read requests.ndjson from b/run while the CLI
// validated the complete a/run.
func TestReview4R1CheckShLiveIncompletePhysicalNeverPasses(t *testing.T) {
	root := review4R1Scene(t)
	oo := fixtureDir(t, "sealed-openobserve-outage")
	review4R1CopyDir(t, oo, filepath.Join(root, "a", "run"))
	review4R1CopyDir(t, oo, filepath.Join(root, "b", "run"))
	review4R1SetCapture(t, filepath.Join(root, "b", "run"), "incomplete")
	// requests.ndjson in BOTH captures (same content), so the
	// derivation succeeds whichever target a broken harness reads.
	review4R1WriteRequests(t, filepath.Join(root, "a", "run"))
	review4R1WriteRequests(t, filepath.Join(root, "b", "run"))

	env := []string{"DTEL_SQL=" + cliHarnessBinary(t)}
	tricky := "a/latest/../run"

	code, stdout, stderr := runCheckSh(t, root, env, "--live", tricky, "--phase", "outage")
	if code != 2 {
		t.Errorf("check.sh --live %s: exit = %d, want 2 (the PHYSICAL target b/run is incomplete); stdout:\n%s\nstderr:\n%s", tricky, code, stdout, stderr)
	}
	if strings.Contains(stdout, "final: PASS") {
		t.Errorf("check.sh --live %s printed a PASS on an incomplete physical target; stdout:\n%s", tricky, stdout)
	}

	// The harness and the CLI must agree on both targets.
	code, _, _ = runCheckSh(t, root, env, "--live", "b/run", "--phase", "outage")
	if code != 2 {
		t.Errorf("control check.sh --live b/run: exit = %d, want 2 (agrees with the CLI)", code)
	}
	code, stdout, _ = runCheckSh(t, root, env, "--live", "a/run", "--phase", "outage")
	if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
		t.Errorf("control check.sh --live a/run: exit = %d, want 0 with final PASS (live mode on a complete physical target must keep working); stdout:\n%s", code, stdout)
	}
}

// TestReview4R1CheckShLiveMissingIntermediate pins that the harness
// refuses a live directory whose resolution fails (missing
// intermediate) with exit 2, before looking up any request. The
// resolution diagnostic must be the one printed (a failure inside the
// command substitution's subshell must not let the script continue
// with an empty directory), and no phase derivation may run.
func TestReview4R1CheckShLiveMissingIntermediate(t *testing.T) {
	root := review4R1Scene(t)
	review4R1CopyDir(t, fixtureDir(t, "sealed-openobserve-outage"), filepath.Join(root, "a", "run"))
	env := []string{"DTEL_SQL=" + cliHarnessBinary(t)}
	operand := "a/missing/../run"
	code, stdout, stderr := runCheckSh(t, root, env, "--live", operand, "--phase", "outage")
	if code != 2 {
		t.Errorf("check.sh --live %s: exit = %d, want 2 (resolution failure); stdout:\n%s\nstderr:\n%s", operand, code, stdout, stderr)
	}
	if !strings.Contains(stderr, "cannot resolve the run directory physically") {
		t.Errorf("check.sh --live %s: stderr does not carry the physical-resolution refusal; stderr:\n%s", operand, stderr)
	}
	if strings.Contains(stderr, "requests.ndjson not found") {
		t.Errorf("check.sh --live %s: the script continued past the failed resolution into the request lookup (a fail_usage inside the command substitution would exit only the subshell); stderr:\n%s", operand, stderr)
	}
	if strings.Contains(stdout, "live: phase") {
		t.Errorf("check.sh --live %s: phase derivation ran despite the unresolvable directory; stdout:\n%s", operand, stdout)
	}
	if strings.Contains(stdout, "final: PASS") || strings.Contains(stdout, "ok       ") {
		t.Errorf("check.sh --live %s ran checks despite the unresolvable directory; stdout:\n%s", operand, stdout)
	}
}

// TestReview4R1CheckShFixtureOoRunTricky pins the fixture-mode
// --oo-run selection: the harness must resolve the given directory
// physically before passing it to any command. With the incomplete
// capture at the physical target the run must exit 2 - on the
// unfixed code the CLI validated the complete lexical target and
// the whole harness passed exit 0.
func TestReview4R1CheckShFixtureOoRunTricky(t *testing.T) {
	root := review4R1Scene(t)
	oo := fixtureDir(t, "sealed-openobserve-outage")
	review4R1CopyDir(t, oo, filepath.Join(root, "a", "run"))
	review4R1CopyDir(t, oo, filepath.Join(root, "b", "run"))
	review4R1SetCapture(t, filepath.Join(root, "b", "run"), "incomplete")

	env := []string{"DTEL_SQL=" + cliHarnessBinary(t)}
	tricky := "a/latest/../run"
	code, stdout, stderr := runCheckSh(t, root, env, "--oo-run", tricky)
	if code != 2 {
		t.Errorf("check.sh --oo-run %s: exit = %d, want 2 (the PHYSICAL target b/run is incomplete); stdout:\n%s\nstderr:\n%s", tricky, code, stdout, stderr)
	}
	if strings.Contains(stdout, "final: PASS") {
		t.Errorf("check.sh --oo-run %s printed a PASS on an incomplete physical target; stdout:\n%s", tricky, stdout)
	}
	// Control: the complete lexical target directly still passes.
	code, stdout, _ = runCheckSh(t, root, env, "--oo-run", "a/run")
	if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
		t.Errorf("control check.sh --oo-run a/run: exit = %d, want 0 with final PASS; stdout:\n%s", code, stdout)
	}
}

// TestReview4R1CheckShFixturePcRunTricky pins the fixture-mode
// --pc-run selection the same way as the --oo-run test: physical
// resolution before any command invocation, incomplete physical
// target -> exit 2, never a PASS.
func TestReview4R1CheckShFixturePcRunTricky(t *testing.T) {
	root := review4R1Scene(t)
	pc := fixtureDir(t, "sealed-petclinic-registration")
	review4R1CopyDir(t, pc, filepath.Join(root, "a", "run"))
	review4R1CopyDir(t, pc, filepath.Join(root, "b", "run"))
	review4R1SetCapture(t, filepath.Join(root, "b", "run"), "incomplete")

	env := []string{"DTEL_SQL=" + cliHarnessBinary(t)}
	tricky := "a/latest/../run"
	code, stdout, stderr := runCheckSh(t, root, env, "--pc-run", tricky)
	if code != 2 {
		t.Errorf("check.sh --pc-run %s: exit = %d, want 2 (the PHYSICAL target b/run is incomplete); stdout:\n%s\nstderr:\n%s", tricky, code, stdout, stderr)
	}
	if strings.Contains(stdout, "final: PASS") {
		t.Errorf("check.sh --pc-run %s printed a PASS on an incomplete physical target; stdout:\n%s", tricky, stdout)
	}
	// Control: the complete lexical target directly still passes.
	code, stdout, _ = runCheckSh(t, root, env, "--pc-run", "a/run")
	if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
		t.Errorf("control check.sh --pc-run a/run: exit = %d, want 0 with final PASS; stdout:\n%s", code, stdout)
	}
}
