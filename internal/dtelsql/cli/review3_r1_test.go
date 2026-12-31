package sqlcli

// Review 3 (review-codex-3.txt) R1 / doc-18 ISSUE 24: an empty live
// path can run the demo and pass. check.sh remembered the live-mode
// choice only through a NONEMPTY LIVE_DIR, so "--live '' --phase
// outage", "--phase outage" alone and an earlier valid --live
// overwritten by a later empty one all silently ran the 15 fixture
// checks and exited 0. These tests pin the required behavior:
//
//   - option presence is recorded separately from the value;
//   - one nonempty --live and --phase are required together;
//   - duplicate mode options and explicit fixture overrides mixed
//     with live mode are rejected;
//   - validation happens before jq or any check runs (a logging stub
//     as DTEL_SQL proves the SQL binary is never invoked);
//   - a valid live directory with no sibling PetClinic fixture works
//     (the unrelated PC_RUN directory check is skipped in live mode);
//   - the default fixture mode stays green.
//
// The bad-mode battery fails on the unfixed harness (it exits 0 after
// running the fixtures against the passing stub) and passes after the
// fix.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeReview3PassingStub writes a logging DTEL_SQL stub that records
// every invocation and then emulates a fully PASSING dtel-sql (valid
// summaries for assert, well-formed query outputs with a shared
// two-hop key), so the UNFIXED harness runs green end to end. After
// the fix, the bad-mode commands must exit 2 without ever invoking
// this stub.
func writeReview3PassingStub(t *testing.T) (stub, logFile string) {
	t.Helper()
	dir := t.TempDir()
	logFile = filepath.Join(dir, "invocations.log")
	stub = filepath.Join(dir, "dtel-sql-stub")
	script := `#!/usr/bin/env bash
echo "called: $*" >> "$STUB_LOG"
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
  if [ "$expect" = empty ]; then
    echo '{"expect":"empty","rows":"0","passed":true}'
  else
    echo '{"expect":"nonempty","rows":"1","passed":true}'
  fi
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
      echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","6e4b73f0670e31c7","7c6e6252280db161","98507530"]'
      ;;
    *registration-parent.sql)
      echo '{"columns":["trace_id","span_id"],"types":["TEXT","TEXT"]}'
      echo '["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","7c6e6252280db161"]'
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

// review3StubInvoked reports whether the logging stub was invoked.
func review3StubInvoked(t *testing.T, logFile string) bool {
	t.Helper()
	b, err := os.ReadFile(logFile)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		t.Fatalf("read stub log: %v", err)
	}
	return len(strings.TrimSpace(string(b))) > 0
}

// review3WriteLiveDir builds a live run directory carrying a
// requests.ndjson with both phases (valid IDs), so that even an
// unfixed harness can complete a live derivation against it.
func review3WriteLiveDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	content := `{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9","span_id":"7733093fb1b18d75"}` + "\n" +
		`{"phase":"healthy","trace_id":"9b2412039cb74fc062bda1c52504959f","span_id":"7104efee3b7f2085"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "requests.ndjson"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestReview3R1ModeValidation is the R1 fail-before battery: every
// bad mode combination must exit 2, print no fixture or check names
// and never invoke the SQL binary (logging stub).
func TestReview3R1ModeValidation(t *testing.T) {
	stub, logFile := writeReview3PassingStub(t)
	env := []string{"DTEL_SQL=" + stub, "STUB_LOG=" + logFile}
	liveDir := review3WriteLiveDir(t)

	cases := []struct {
		name string
		args []string
	}{
		{"empty-live-with-phase", []string{"--live", "", "--phase", "outage"}},
		{"phase-alone", []string{"--phase", "outage"}},
		{"empty-live-alone", []string{"--live", ""}},
		{"valid-then-empty-live", []string{"--live", liveDir, "--live", "", "--phase", "outage"}},
		{"duplicate-phase", []string{"--live", liveDir, "--phase", "outage", "--phase", "healthy"}},
		{"live-mixed-with-pc-run", []string{"--live", liveDir, "--phase", "outage", "--pc-run", liveDir}},
		{"live-mixed-with-oo-run", []string{"--live", liveDir, "--phase", "outage", "--oo-run", liveDir}},
		{"live-mixed-with-cases", []string{"--live", liveDir, "--phase", "outage", "--cases", liveDir}},
	}
	// Names that must never appear on stdout when the mode is
	// rejected: no fixture section, no check result, no final status.
	forbidden := []string{
		"== PetClinic", "== OpenObserve", "petclinic/", "phase-evidence",
		"witness/", "negative/", "control/", "diagnostic/", "final:",
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := os.Remove(logFile); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			code, stdout, _ := runCheckSh(t, "", env, c.args...)
			if code != 2 {
				t.Errorf("exit = %d, want 2 (usage/validation failure); stdout:\n%s", code, stdout)
			}
			if review3StubInvoked(t, logFile) {
				t.Errorf("the SQL binary was invoked for a rejected mode; log:\n%s", mustReadLog(t, logFile))
			}
			for _, name := range forbidden {
				if strings.Contains(stdout, name) {
					t.Errorf("stdout prints %q for a rejected mode; stdout:\n%s", name, stdout)
				}
			}
		})
	}
}

func mustReadLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<unreadable: " + err.Error() + ">"
	}
	return string(b)
}

// TestReview3R1ValidLiveWithoutSiblingPetClinic pins the R1 live-mode
// directory rule: a valid live directory with NO sibling PetClinic
// fixture must work (the unrelated PC_RUN directory check is skipped
// in live mode). The script is copied into a private tree that
// deliberately lacks testdata/sealed-petclinic-registration, so the
// unfixed harness fails with "PetClinic run directory not found".
func TestReview3R1ValidLiveWithoutSiblingPetClinic(t *testing.T) {
	bin := cliHarnessBinary(t)
	root := t.TempDir()
	td := filepath.Join(root, "testdata")
	if err := os.MkdirAll(td, 0o755); err != nil {
		t.Fatal(err)
	}
	cp := func(src, dst string) {
		t.Helper()
		cmd := exec.Command("cp", "-r", src, dst)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cp -r %s %s: %v\n%s", src, dst, err, out)
		}
	}
	cp(filepath.Join("..", "testdata", "ci-parity"), filepath.Join(td, "ci-parity"))
	oo := filepath.Join(root, "oo-run")
	cp(fixtureDir(t, "sealed-openobserve-outage"), oo)
	req := `{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9","span_id":"7733093fb1b18d75"}` + "\n"
	if err := os.WriteFile(filepath.Join(oo, "requests.ndjson"), []byte(req), 0o644); err != nil {
		t.Fatal(err)
	}
	// Sanity: the private tree really has no PetClinic fixture.
	if _, err := os.Stat(filepath.Join(td, "sealed-petclinic-registration")); !os.IsNotExist(err) {
		t.Fatalf("test setup: sibling PetClinic fixture unexpectedly present")
	}

	cmd := exec.Command("bash", filepath.Join(td, "ci-parity", "check.sh"),
		"--live", oo, "--phase", "outage")
	cmd.Env = append(os.Environ(), "DTEL_SQL="+bin)
	var out, errBuf strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run: %v", err)
	}
	if code != 0 {
		t.Fatalf("live run without a sibling PetClinic fixture: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}
	for _, want := range []string{"from requests.ndjson", "== summary: 8 ok, 0 mismatch, 0 error ==", "final: PASS (exit 0)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q; got:\n%s", want, out.String())
		}
	}
}

// TestReview3R1DefaultFixtureModeGreen is the R1 positive control:
// with neither live option supplied, the harness defaults to the
// fixtures and stays green.
func TestReview3R1DefaultFixtureModeGreen(t *testing.T) {
	bin := cliHarnessBinary(t)
	code, stdout, stderr := runCheckSh(t, "", []string{"DTEL_SQL=" + bin})
	if code != 0 {
		t.Fatalf("default fixture mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"== summary: 15 ok, 0 mismatch, 0 error ==", "final: PASS (exit 0)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("default fixture mode output missing %q; got:\n%s", want, stdout)
		}
	}
}
