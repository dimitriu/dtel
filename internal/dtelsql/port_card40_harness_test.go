package dtelsql

// Card 40 wave 2 (decision 18, phase 2): the check.sh full-capture
// mode matrix and the requests.ndjson phase binding, driven end to end
// through the harness itself (doc/22-full-capture-port-spec.md section
// G wave 2 - sections B.2, C and D.2; the SQL ports themselves are
// wave 1, port_card40_test.go).
//
// These tests run testdata/ci-parity/check.sh as a subprocess against
// the four REAL sealed runs under testdata/full-capture/ with pinned
// exit codes and pinned named-result lines:
//
//   - fixture default (no args) still 15 ok / PASS exit 0 (probe B-9;
//     the default invocation must stay byte-identical),
//   - the existing --live incident --phase outage regression (probe
//     B-1: 8 ok / PASS exit 0; live semantics unchanged, review-4
//     disposition: a phase name selects one request, never a new
//     expectation set),
//   - --full-capture DIR --mode incident on openobserve-incident:
//     PASS exit 0 with the outage phase set per probe B-1 plus the
//     healthy and recovery sets (spec B.2.3),
//   - --full-capture DIR --mode baseline on openobserve-baseline:
//     PASS exit 0,
//   - --full-capture DIR --mode unsampled on openobserve-unsampled:
//     PASS exit 0 with the section C shapes (--require logs, NEVER
//     --require spans in the passing path),
//   - --full-capture-petclinic DIR on petclinic-selected: the three
//     unbound /oups trio checks exit 0, observing rows 0/0/2 on the
//     intact capture (spec B.2.5; review 5 R5: linked-crash-log is an
//     existential witness on supplied runs - these lines observe the
//     intact capture's values, they are not exact supplied-run pins),
//   - negative harness controls: wrong mode for a run -> exit 2,
//     absent phase -> exit 2, unexpected phase list -> exit 2, plus
//     the usage-error family (all exit 2).
//
// Every expected row count was computed INDEPENDENTLY from the raw
// captures with zstd -dc + jq (spec sections B.3, C, D.1 and the wave-2
// re-verification) and cross-checked through the CLI; none comes from
// driver output. The tests need bash and jq (skip otherwise, FAIL in
// strict mode DTEL_SQL_PARITY_STRICT=1, like the card 33/37 oracle
// tests) and build the dtel-sql CLI once per package run. Results are
// drafted for doc/19 rows 16 and 17 (the lead records them).

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// helpers: the CLI binary (built once), bash, and the check.sh driver
// ---------------------------------------------------------------------------

var (
	port40HarnessBinOnce sync.Once
	port40HarnessBin     string
	port40HarnessBinDir  string
	port40HarnessBinErr  error
)

// port40HarnessBinary builds the combined root once per package run and
// returns a quoted check.sh wrapper that supplies the exact sql argument.
// The directory is removed by TestMain.
func port40HarnessBinary(t *testing.T) string {
	t.Helper()
	port40HarnessBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "dtel-sql-capw2-bin")
		if err != nil {
			port40HarnessBinErr = err
			return
		}
		port40HarnessBinDir = dir // record before the build
		combined := filepath.Join(dir, "dtel-combined")
		rootDir, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			port40HarnessBinErr = err
			return
		}
		goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
		cmd := exec.Command(goBin, "build", "-o", combined, ".")
		cmd.Dir = rootDir
		cmd.Env = append(os.Environ(), "GOMAXPROCS=2")
		out, err := cmd.CombinedOutput()
		if err != nil {
			port40HarnessBinErr = fmt.Errorf("go build combined root: %v: %s", err, out)
			return
		}
		wrapperDir := filepath.Join(dir, "wrapper dir")
		if err := os.Mkdir(wrapperDir, 0o700); err != nil {
			port40HarnessBinErr = err
			return
		}
		port40HarnessBin = filepath.Join(wrapperDir, "dtel-sql")
		quoted := "'" + strings.ReplaceAll(combined, "'", "'\"'\"'") + "'"
		content := "#!/bin/sh\nexec " + quoted + " sql \"$@\"\n"
		if err := os.WriteFile(port40HarnessBin, []byte(content), 0o700); err != nil {
			port40HarnessBinErr = err
		}
	})
	if port40HarnessBinErr != nil {
		t.Fatalf("building combined dtel binary: %v", port40HarnessBinErr)
	}
	return port40HarnessBin
}

// TestMain gives the harness binary directory package lifetime,
// removing ONLY the directory this package created (the cmd/dtel-sql
// TestMain pattern), so repeated runs leave no leftovers on the tmpfs.
func TestMain(m *testing.M) {
	code := m.Run()
	if port40HarnessBinDir != "" {
		os.RemoveAll(port40HarnessBinDir)
	}
	os.Exit(code)
}

// port40RequireBash finds bash or skips (fails in strict mode).
func port40RequireBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		if portStrict() {
			t.Fatalf("bash unavailable but DTEL_SQL_PARITY_STRICT=1: the harness tests require bash (zero skipped comparisons)")
		}
		t.Skip("bash unavailable; skipping the check.sh harness run")
	}
	return bash
}

// port40RunCheckSh runs check.sh via bash with the given extra
// environment and arguments, from the given working directory (empty =
// inherit). DTEL_SQL must be in env.
func port40RunCheckSh(t *testing.T, dir string, env []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	bash := port40RequireBash(t)
	portRequireJQ(t) // check.sh needs jq; skip / fail-strict like the oracle tests
	script, err := filepath.Abs(filepath.Join("testdata", "ci-parity", "check.sh"))
	if err != nil {
		t.Fatalf("check.sh: %v", err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("check.sh: %v", err)
	}
	argv := append([]string{script}, args...)
	cmd := exec.Command(bash, argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err = cmd.Run()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running check.sh: %v", err)
	}
	return code, out.String(), errBuf.String()
}

// port40WantLines asserts every want line appears in stdout, IN ORDER
// (the harness prints named results in a fixed sequence; order is part
// of the pin).
func port40WantLines(t *testing.T, stdout string, wants ...string) {
	t.Helper()
	pos := 0
	for _, w := range wants {
		i := strings.Index(stdout[pos:], w)
		if i < 0 {
			t.Errorf("check.sh output missing %q (searching from byte %d); got:\n%s", w, pos, stdout)
			return
		}
		pos += i + len(w)
	}
}

// ---------------------------------------------------------------------------
// pinned expectations (independently re-verified with zstd -dc + jq;
// spec sections B.1/B.3/C/D.1 and the wave-2 re-verification)
// ---------------------------------------------------------------------------

// The fixture-default named results (probe B-9: 15 ok, 0 mismatch,
// 0 error, PASS exit 0) - the default invocation must stay
// byte-identical after the wave-2 harness changes.
var port40FixtureDefaultLines = []string{
	"ok       petclinic/failed-pet-write rows=1",
	"ok       petclinic/registration-parent rows=1",
	"diag     petclinic/failed-pet-write(query) rows=1",
	"diag     petclinic/registration-parent(query) rows=1",
	"ok       petclinic/two-hop rows=shared-key=true",
	"ok       phase-evidence/outage rows=5",
	"ok       witness/outage-server rows=1",
	"ok       witness/outage-buildreport rows=1",
	"ok       witness/outage-audit-link rows=1",
	"ok       negative/cross-service-edge rows=0",
	"ok       negative/outage-server-status rows=0",
	"ok       negative/reporting-to-audit rows=0",
	"ok       control/reporting-to-audit(healthy) rows=1",
	"ok       control/cross-service-edge(healthy) rows=1",
	"diag     diagnostic/error-log-links rows=4",
	"== summary: 15 ok, 0 mismatch, 0 error ==",
	"final: PASS (exit 0)",
}

// Probe B-1: the existing live mode on the real incident run, outage
// phase (8 ok, PASS exit 0). Live semantics are UNCHANGED by wave 2.
var port40LiveOutageLines = []string{
	"live: phase 'outage' -> trace f21dc6336d6d269b1b7b712675934bb2, request span 5684986262cb600f (from requests.ndjson)",
	"ok       phase-evidence/outage rows=5",
	"ok       witness/outage-server rows=1",
	"ok       witness/outage-buildreport rows=1",
	"ok       witness/outage-audit-link rows=1",
	"ok       negative/cross-service-edge rows=0",
	"ok       negative/outage-server-status rows=0",
	"ok       negative/reporting-to-audit rows=0",
	"diag     diagnostic/error-log-links rows=4",
	"== summary: 8 ok, 0 mismatch, 0 error ==",
	"final: PASS (exit 0)",
}

// The full-capture derivation banner (spec B.2.2b: ALL phase bindings
// derived from requests.ndjson, strict_id validated inside jq).
var port40IncidentBanner = []string{
	"full-capture: mode 'incident' phase bindings (from requests.ndjson):",
	"  healthy  -> trace cda8be8a5e9227e20fc91e5632d04ff2, request span 7aff1e006ca05c8e, correlation dtel-healthy-2a414fd4a27262a061e464b726ad2af8",
	"  outage   -> trace f21dc6336d6d269b1b7b712675934bb2, request span 5684986262cb600f, correlation dtel-outage-2a414fd4a27262a061e464b726ad2af8",
	"  recovery -> trace 1d145c4559baadf6869a32b0ed04776a, request span a94bb4f3df7279b8, correlation dtel-recovery-2a414fd4a27262a061e464b726ad2af8",
}

// Spec B.2.3 incident mode: healthy and recovery use the shared
// sampled-success set (positive edges/correlation, linked logs and zero
// errors); outage = the current live-mode set (probe B-1); recovery
// additionally has the D-2(b) instance-change comparison (scoped to the
// two requested phase traces per review 5 R5 - the rows=2 diag line
// observes the intact capture, whose unbound query returns exactly the
// two requested edges). Row counts independently verified with
// zstd -dc + jq.
var port40IncidentMatrixLines = []string{
	"ok       phase-evidence/healthy rows=4",
	"ok       healthy/reporting-to-audit rows=1",
	"ok       healthy/cross-service-edge rows=1",
	"ok       healthy/correlation-match rows=1",
	"ok       healthy/linked-logs rows=4",
	"ok       healthy/error-logs rows=0",
	"ok       healthy/error-spans rows=0",
	"ok       phase-evidence/outage rows=5",
	"ok       witness/outage-server rows=1",
	"ok       witness/outage-buildreport rows=1",
	"ok       witness/outage-audit-link rows=1",
	"ok       negative/outage-cross-service-edge rows=0",
	"ok       negative/outage-server-status rows=0",
	"ok       negative/outage-reporting-to-audit rows=0",
	"ok       phase-evidence/recovery rows=4",
	"ok       recovery/reporting-to-audit rows=1",
	"ok       recovery/cross-service-edge rows=1",
	"ok       recovery/correlation-match rows=1",
	"ok       recovery/linked-logs rows=4",
	"ok       recovery/error-logs rows=0",
	"ok       recovery/error-spans rows=0",
	"diag     recovery/instance-change(query) rows=2",
	"ok       recovery/instance-change rows=audit-instance-changed=true",
	"diag     diagnostic/error-log-links rows=4",
}

// Spec B.2.3 baseline mode (openobserve-baseline has exactly the
// healthy phase): the shared sampled-success set (phase evidence,
// positive edges/correlation, linked logs and zero errors) plus the
// error-log-links diagnostic.
var port40BaselineMatrixLines = []string{
	"ok       phase-evidence/healthy rows=4",
	"ok       healthy/reporting-to-audit rows=1",
	"ok       healthy/cross-service-edge rows=1",
	"ok       healthy/correlation-match rows=1",
	"ok       healthy/linked-logs rows=4",
	"ok       healthy/error-logs rows=0",
	"ok       healthy/error-spans rows=0",
	"diag     diagnostic/error-log-links rows=0",
}

// Spec section C unsampled mode: per phase the positive phase logs
// (C-3) and the zero-span query with --require logs (C-2), the outage
// error logs with sev_num >= 17 (C-4) and the C-5 both-flowing
// signals shape. NO --require spans anywhere in the passing path.
// Review 5 R5: the rows=4 line below OBSERVES the intact capture - the
// harness requires only a nonempty existential witness on supplied
// runs (review5_r5_test.go proves the duplicated-errors variation
// passes with rows=8), so this is not an exact supplied-run pin.
var port40UnsampledMatrixLines = []string{
	"ok       phase-evidence/healthy rows=4",
	"ok       healthy/spans-empty rows=0",
	"ok       phase-evidence/outage rows=5",
	"ok       outage/spans-empty rows=0",
	"ok       phase-evidence/recovery rows=4",
	"ok       recovery/spans-empty rows=0",
	"ok       outage/error-logs rows=4",
	"ok       outage/spans-empty-both-signals rows=0",
}

// Spec B.2.5 / section A: the /oups trio as UNBOUND route scans on
// petclinic-selected (too-few-crashes 0 rows, wrong-crash-status 0
// rows, linked-crash-log observing 2 rows on the intact capture).
// Review 5 R5: linked-crash-log is an existential nonempty witness on
// supplied runs - the rows=2 line observes the intact capture and is
// NOT an exact supplied-run pin (review5_r5_test.go proves the
// one-witness-removed variation passes with rows=1); the frozen
// direct/prepared and CLI tests keep their exact value pins.
var port40TrioLines = []string{
	"ok       petclinic/too-few-crashes rows=0",
	"ok       petclinic/wrong-crash-status rows=0",
	"ok       petclinic/linked-crash-log rows=2",
}

// ---------------------------------------------------------------------------
// fixture default + live regression (must stay byte-identical)
// ---------------------------------------------------------------------------

// TestPort40HarnessFixtureDefault pins probe B-9 after the wave-2
// harness changes: no args = shipped excerpt fixtures + cases.conf,
// 15 ok, 0 mismatch, 0 error, PASS exit 0.
func TestPort40HarnessFixtureDefault(t *testing.T) {
	bin := port40HarnessBinary(t)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin})
	if code != 0 {
		t.Fatalf("fixture default: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	port40WantLines(t, stdout, port40FixtureDefaultLines...)
	if stderr != "" {
		t.Errorf("fixture default: stderr = %q, want empty", stderr)
	}
}

// TestPort40HarnessLiveRegression pins probe B-1 after the wave-2
// changes: --live incident --phase outage still PASS exit 0 with the
// same 8 named results (review-4 disposition: a phase name selects
// one request, never a new expectation set - wave 2 must not "fix"
// live mode's per-phase behavior).
func TestPort40HarnessLiveRegression(t *testing.T) {
	bin := port40HarnessBinary(t)
	run := port40RunDir(t, port40OOIncident)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--live", run, "--phase", "outage")
	if code != 0 {
		t.Fatalf("live outage regression: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	port40WantLines(t, stdout, port40LiveOutageLines...)
}

// ---------------------------------------------------------------------------
// the full-capture mode matrix (spec B.2.2/B.2.3 + section C)
// ---------------------------------------------------------------------------

// TestPort40HarnessFullCaptureIncident drives
//
//	check.sh --full-capture <openobserve-incident> --mode incident
//
// and pins PASS exit 0 with the derivation banner and the whole mode
// matrix: the outage phase set per probe B-1 plus the healthy and
// recovery sets (spec B.2.3), including the D-2(b) instance-change
// comparison (the two audit instance values must differ).
func TestPort40HarnessFullCaptureIncident(t *testing.T) {
	bin := port40HarnessBinary(t)
	run := port40RunDir(t, port40OOIncident)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture", run, "--mode", "incident")
	if code != 0 {
		t.Fatalf("incident full-capture mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wants := append([]string{}, port40IncidentBanner...)
	wants = append(wants, port40IncidentMatrixLines...)
	// Design note (documented in check.sh): --full-capture is an
	// OpenObserve-section override like --oo-run, so the PetClinic
	// section still runs on its default fixture unless a PetClinic
	// option is given: 5 fixture results + 24 matrix results = 29.
	wants = append(wants,
		"== summary: 29 ok, 0 mismatch, 0 error ==",
		"final: PASS (exit 0)")
	port40WantLines(t, stdout, wants...)
}

// TestPort40HarnessFullCaptureBaseline drives
//
//	check.sh --full-capture <openobserve-baseline> --mode baseline
//
// and pins PASS exit 0 with the baseline expectation set (spec
// B.2.3): the run's requests.ndjson carries exactly [healthy].
func TestPort40HarnessFullCaptureBaseline(t *testing.T) {
	bin := port40HarnessBinary(t)
	run := port40RunDir(t, port40OOBaseline)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture", run, "--mode", "baseline")
	if code != 0 {
		t.Fatalf("baseline full-capture mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wants := []string{
		"full-capture: mode 'baseline' phase bindings (from requests.ndjson):",
		"  healthy  -> trace b9ee40fedefc11178cd6c126325d530e, request span 3e56f85323a27f67, correlation dtel-healthy-8b1242ddc59e6a71e98a06b6652c5754",
	}
	wants = append(wants, port40BaselineMatrixLines...)
	wants = append(wants,
		"== summary: 13 ok, 0 mismatch, 0 error ==",
		"final: PASS (exit 0)")
	port40WantLines(t, stdout, wants...)
}

// TestPort40HarnessFullCaptureUnsampled drives
//
//	check.sh --full-capture <openobserve-unsampled> --mode unsampled
//
// and pins PASS exit 0 with the section C shapes: per phase the
// positive phase logs and the zero-span query under --require logs
// (NEVER --require spans - spec C-1 makes that unusable evidence,
// exit 2), the outage error logs (sev_num >= 17, observing rows 4 on
// the intact capture - an existential witness per review 5 R5, not an
// exact supplied-run pin) and the C-5 both-flowing-signals shape.
func TestPort40HarnessFullCaptureUnsampled(t *testing.T) {
	bin := port40HarnessBinary(t)
	run := port40RunDir(t, port40OOUnsampled)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture", run, "--mode", "unsampled")
	if code != 0 {
		t.Fatalf("unsampled full-capture mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wants := []string{
		"full-capture: mode 'unsampled' phase bindings (from requests.ndjson):",
		"  healthy  -> trace 93ac0a3deffa8483d4a2d6e7737a45c2, request span a923c5bfe4e18831, correlation dtel-healthy-96a595a7dfe186621a1fcaab2bc720a0",
		"  outage   -> trace 2213c467ca57eefd8e3cd72099763df5, request span 8785c906944add70, correlation dtel-outage-96a595a7dfe186621a1fcaab2bc720a0",
		"  recovery -> trace 2f42c4b8d62cb145c364c92f431ff49e, request span 73e7c9bf95a1f804, correlation dtel-recovery-96a595a7dfe186621a1fcaab2bc720a0",
	}
	wants = append(wants, port40UnsampledMatrixLines...)
	wants = append(wants,
		"== summary: 13 ok, 0 mismatch, 0 error ==",
		"final: PASS (exit 0)")
	port40WantLines(t, stdout, wants...)
	// The passing path must not require spans anywhere: no ERROR line
	// may mention the span signal requirement.
	if strings.Contains(stdout, "--require spans") {
		t.Errorf("unsampled passing path mentions --require spans; got:\n%s", stdout)
	}
}

// TestPort40HarnessFullCapturePetClinicTrio drives
//
//	check.sh --full-capture-petclinic <petclinic-selected>
//
// and pins the three unbound /oups trio checks (spec B.2.5 / section
// A): too-few-crashes exit 0 rows 0, wrong-crash-status exit 0 rows 0,
// linked-crash-log exit 0 observing rows 2 on the intact capture (an
// existential witness per review 5 R5, not an exact supplied-run pin),
// on top of the fixture-level PetClinic checks that already work via
// --pc-run (probe B-7).
func TestPort40HarnessFullCapturePetClinicTrio(t *testing.T) {
	bin := port40HarnessBinary(t)
	run := port40RunDir(t, port40PCRun)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture-petclinic", run)
	if code != 0 {
		t.Fatalf("petclinic full-capture: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wants := []string{
		"ok       petclinic/failed-pet-write rows=1",
		"ok       petclinic/registration-parent rows=1",
		"ok       petclinic/two-hop rows=shared-key=true",
	}
	wants = append(wants, port40TrioLines...)
	// The OpenObserve section is unaffected by the PetClinic flag
	// (like --pc-run today): the fixture default set runs, so
	// 8 PetClinic results + 10 OpenObserve results = 18.
	wants = append(wants,
		"== summary: 18 ok, 0 mismatch, 0 error ==",
		"final: PASS (exit 0)")
	port40WantLines(t, stdout, wants...)
}

// TestPort40HarnessFullCaptureCombined drives both full-capture
// flags together (the PetClinic run and the OpenObserve incident run
// in one invocation) and pins PASS exit 0: 8 PetClinic results
// (fixture-level + trio) + 24 incident matrix results = 32.
func TestPort40HarnessFullCaptureCombined(t *testing.T) {
	bin := port40HarnessBinary(t)
	pc := port40RunDir(t, port40PCRun)
	oo := port40RunDir(t, port40OOIncident)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture-petclinic", pc, "--full-capture", oo, "--mode", "incident")
	if code != 0 {
		t.Fatalf("combined full-capture: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wants := append([]string{}, port40TrioLines...)
	wants = append(wants, port40IncidentMatrixLines...)
	wants = append(wants,
		"== summary: 32 ok, 0 mismatch, 0 error ==",
		"final: PASS (exit 0)")
	port40WantLines(t, stdout, wants...)
}

// ---------------------------------------------------------------------------
// negative harness controls (all unusable input -> exit 2, never a
// silent fixture run and never a mismatch)
// ---------------------------------------------------------------------------

// TestPort40HarnessNegativeControls pins the spec B.2.2e structural
// rules and the mode-matrix negatives:
//   - wrong mode for a run: the unsampled run under --mode incident
//     -> exit 2 (the incident set requires spans; the run has no span
//     signal, so every --require spans check is unusable evidence),
//   - absent phase: the baseline run under --mode incident -> exit 2
//     (requests.ndjson carries only [healthy]; the mode expects
//     [healthy, outage, recovery]),
//   - unexpected phase list: the incident run under --mode baseline
//     -> exit 2 (extra outage/recovery phases),
//   - the usage-error family (all exit 2).
func TestPort40HarnessNegativeControls(t *testing.T) {
	bin := port40HarnessBinary(t)
	env := []string{"DTEL_SQL=" + bin}
	incident := port40RunDir(t, port40OOIncident)
	baseline := port40RunDir(t, port40OOBaseline)
	unsampled := port40RunDir(t, port40OOUnsampled)
	petclinic := port40RunDir(t, port40PCRun)

	t.Run("wrong-mode-for-run", func(t *testing.T) {
		// The unsampled run has the same phase list as an incident
		// run, so the phase-list gate cannot catch this pairing; the
		// incident expectation set itself does: every --require spans
		// check hits the zero-row span signal (unusable evidence,
		// spec C-1) and the harness maps it to exit 2.
		code, stdout, _ := port40RunCheckSh(t, "", env,
			"--full-capture", unsampled, "--mode", "incident")
		if code != 2 {
			t.Errorf("unsampled run under --mode incident: exit = %d, want 2\nstdout:\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "final: ERROR (exit 2)") {
			t.Errorf("wrong-mode run: stdout missing final ERROR; got:\n%s", stdout)
		}
		if !strings.Contains(stdout, "--require spans") {
			t.Errorf("wrong-mode run: expected the unusable --require spans evidence error; got:\n%s", stdout)
		}
	})

	t.Run("absent-phase", func(t *testing.T) {
		// baseline requests.ndjson carries exactly [healthy]; incident
		// mode expects [healthy, outage, recovery] -> unusable input.
		code, _, stderr := port40RunCheckSh(t, "", env,
			"--full-capture", baseline, "--mode", "incident")
		if code != 2 {
			t.Errorf("baseline run under --mode incident: exit = %d, want 2", code)
		}
		if !strings.Contains(stderr, "phase list mismatch: got") {
			t.Errorf("absent phase: stderr = %q, want the phase-list mismatch reason", stderr)
		}
	})

	t.Run("unexpected-phase-list", func(t *testing.T) {
		// incident requests.ndjson carries [healthy, outage, recovery];
		// baseline mode expects exactly [healthy] -> unusable input.
		code, _, stderr := port40RunCheckSh(t, "", env,
			"--full-capture", incident, "--mode", "baseline")
		if code != 2 {
			t.Errorf("incident run under --mode baseline: exit = %d, want 2", code)
		}
		if !strings.Contains(stderr, "phase list mismatch: got") {
			t.Errorf("unexpected phase list: stderr = %q, want the phase-list mismatch reason", stderr)
		}
	})

	t.Run("incident-run-under-unsampled-mode-is-a-mismatch", func(t *testing.T) {
		// Documented auxiliary behavior: incident and unsampled share
		// the expected phase list, so the structural gate cannot
		// distinguish them; the unsampled CHECKS catch the wrong mode
		// as well-formed mismatches (the incident run HAS spans on the
		// phase traces, so the zero-span expectations fail) -> exit 1,
		// not a silent pass.
		code, stdout, _ := port40RunCheckSh(t, "", env,
			"--full-capture", incident, "--mode", "unsampled")
		if code != 1 {
			t.Errorf("incident run under --mode unsampled: exit = %d, want 1 (mismatch, not a pass)", code)
		}
		if !strings.Contains(stdout, "final: MISMATCH (exit 1)") {
			t.Errorf("incident under unsampled mode: stdout missing final MISMATCH; got:\n%s", stdout)
		}
	})

	t.Run("usage-errors", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"mode-without-full-capture", []string{"--mode", "incident"}, "--mode requires --full-capture"},
			{"full-capture-without-mode", []string{"--full-capture", incident}, "--full-capture requires --mode"},
			{"bogus-mode", []string{"--full-capture", incident, "--mode", "bogus"}, "--mode must be one of"},
			{"empty-mode", []string{"--full-capture", incident, "--mode", ""}, "--mode requires a nonempty name"},
			{"mixed-with-live", []string{"--full-capture", incident, "--mode", "incident", "--live", incident, "--phase", "outage"}, "must not be mixed with --live"},
			{"mixed-with-oo-run", []string{"--full-capture", incident, "--mode", "incident", "--oo-run", incident}, "--oo-run must not be mixed with --full-capture"},
			{"mixed-with-cases", []string{"--full-capture", incident, "--mode", "incident", "--cases", "x"}, "--cases must not be mixed with --full-capture"},
			{"petclinic-mixed-with-pc-run", []string{"--full-capture-petclinic", petclinic, "--pc-run", petclinic}, "--pc-run must not be mixed with --full-capture-petclinic"},
			{"petclinic-mixed-with-live", []string{"--full-capture-petclinic", petclinic, "--live", incident, "--phase", "outage"}, "must not be mixed with --live"},
			{"unresolvable-dir", []string{"--full-capture", filepath.Join(incident, "no-such-dir"), "--mode", "incident"}, "cannot resolve the run directory physically"},
			{"no-requests-ndjson", []string{"--full-capture", petclinic, "--mode", "incident"}, "requests.ndjson not found"},
		} {
			code, _, stderr := port40RunCheckSh(t, "", env, tc.args...)
			if code != 2 {
				t.Errorf("%s: exit = %d, want 2 (stderr %q)", tc.name, code, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("%s: stderr = %q, want it to contain %q", tc.name, stderr, tc.want)
			}
		}
	})
}
