package sqlcli

// Card 40 wave 2 (decision 18, phase 2), CLI level: the check.sh
// full-capture mode matrix and requests.ndjson phase binding driven
// end to end through the BUILT binary (doc/22-full-capture-port-spec.md
// section G wave 2 - sections B.2, C and D.2; the wave-1 SQL ports are
// port_card40_test.go in this package and the root package).
//
// Pinned behaviors (exit codes through the built binary, never go run):
//   - fixture default still 15/15 PASS exit 0 (probe B-9),
//   - the existing --live incident --phase outage regression (probe
//     B-1: 8 ok PASS exit 0; live semantics unchanged),
//   - --full-capture DIR --mode incident|baseline|unsampled on the
//     three real OpenObserve runs: PASS exit 0 with the spec B.2.3
//     expectation sets and the section C unsampled shapes,
//   - --full-capture-petclinic DIR on petclinic-selected: the unbound
//     /oups trio exit 0, observing rows 0/0/2 on the intact capture
//     (spec B.2.5; review 5 R5: linked-crash-log is an existential
//     witness on supplied runs - the observed rows=2 line is not an
//     exact supplied-run pin),
//   - negative harness controls: wrong mode for a run -> exit 2,
//     absent phase -> exit 2, unexpected phase list -> exit 2,
//   - the spec section C CLI shapes directly on openobserve-unsampled:
//     C-1 (--require spans) is the NEGATIVE control (exit 2, never in
//     the passing path), C-2..C-5 pass with --require logs (rows
//     0 / 4,5,4 / 4 / 0). These are frozen CLI-level pins on the
//     intact capture (assert summaries), not check.sh supplied-run
//     pins - review 5 R5 keeps them exact.
//
// Every expected row count was computed INDEPENDENTLY from the raw
// captures with zstd -dc + jq (spec sections B.3, C, D.1 and the
// wave-2 re-verification). The driver-level proofs live in the root
// package (port_card40_test.go, port_card40_harness_test.go). Results
// are drafted for doc/19 rows 16 and 17 (the lead records them).

import (
	"strings"
	"testing"
)

// The pinned phase bindings of the four real runs (spec "Verified run
// inventory"; re-verified against each run's requests.ndjson).
const (
	port40HIncident  = "full-capture/openobserve-incident"
	port40HBaseline  = "full-capture/openobserve-baseline"
	port40HUnsampled = "full-capture/openobserve-unsampled"
	port40HPetClinic = "full-capture/petclinic-selected"

	port40HHealthyTrace  = "cda8be8a5e9227e20fc91e5632d04ff2"
	port40HHealthyCorr   = "dtel-healthy-2a414fd4a27262a061e464b726ad2af8"
	port40HOutageTrace   = "f21dc6336d6d269b1b7b712675934bb2"
	port40HRecoveryTrace = "1d145c4559baadf6869a32b0ed04776a"

	port40HUnsHealthyTrace  = "93ac0a3deffa8483d4a2d6e7737a45c2"
	port40HUnsOutageTrace   = "2213c467ca57eefd8e3cd72099763df5"
	port40HUnsRecoveryTrace = "2f42c4b8d62cb145c364c92f431ff49e"
)

// ---------------------------------------------------------------------------
// check.sh end to end: fixture default + live regression
// ---------------------------------------------------------------------------

// TestPort40CLIHarnessFixtureDefault pins probe B-9 through the built
// binary after the wave-2 harness changes: no args = shipped excerpt
// fixtures + cases.conf, 15 ok, PASS exit 0.
func TestPort40CLIHarnessFixtureDefault(t *testing.T) {
	bin := cliHarnessBinary(t)
	code, stdout, stderr := runCheckSh(t, "", []string{"DTEL_SQL=" + bin})
	if code != 0 {
		t.Fatalf("fixture default: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		"ok       petclinic/failed-pet-write rows=1",
		"ok       petclinic/registration-parent rows=1",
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
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("fixture default output missing %q; got:\n%s", want, stdout)
		}
	}
}

// TestPort40CLIHarnessLiveRegression pins probe B-1: --live on the
// real incident run with --phase outage still PASS exit 0 with the
// same 8 named results (wave 2 must not change live semantics).
func TestPort40CLIHarnessLiveRegression(t *testing.T) {
	bin := cliHarnessBinary(t)
	run := fixtureDir(t, port40HIncident)
	code, stdout, stderr := runCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--live", run, "--phase", "outage")
	if code != 0 {
		t.Fatalf("live outage regression: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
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
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("live regression output missing %q; got:\n%s", want, stdout)
		}
	}
}

// ---------------------------------------------------------------------------
// check.sh end to end: the full-capture mode matrix
// ---------------------------------------------------------------------------

// TestPort40CLIHarnessFullCaptureModes drives the new opt-in
// full-capture flags against all four real runs with pinned exit
// codes and named results.
func TestPort40CLIHarnessFullCaptureModes(t *testing.T) {
	bin := cliHarnessBinary(t)
	env := []string{"DTEL_SQL=" + bin}

	t.Run("incident", func(t *testing.T) {
		run := fixtureDir(t, port40HIncident)
		code, stdout, stderr := runCheckSh(t, "", env, "--full-capture", run, "--mode", "incident")
		if code != 0 {
			t.Fatalf("incident mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, want := range []string{
			"full-capture: mode 'incident' phase bindings (from requests.ndjson):",
			"  healthy  -> trace " + port40HHealthyTrace + ", request span 7aff1e006ca05c8e, correlation " + port40HHealthyCorr,
			"  outage   -> trace " + port40HOutageTrace + ", request span 5684986262cb600f, correlation dtel-outage-2a414fd4a27262a061e464b726ad2af8",
			"  recovery -> trace " + port40HRecoveryTrace + ", request span a94bb4f3df7279b8, correlation dtel-recovery-2a414fd4a27262a061e464b726ad2af8",
			// healthy phase = the shared sampled-success set
			"ok       phase-evidence/healthy rows=4",
			"ok       healthy/reporting-to-audit rows=1",
			"ok       healthy/cross-service-edge rows=1",
			"ok       healthy/correlation-match rows=1",
			"ok       healthy/linked-logs rows=4",
			"ok       healthy/error-logs rows=0",
			"ok       healthy/error-spans rows=0",
			// outage phase = the current live-mode set (probe B-1)
			"ok       phase-evidence/outage rows=5",
			"ok       witness/outage-server rows=1",
			"ok       witness/outage-buildreport rows=1",
			"ok       witness/outage-audit-link rows=1",
			"ok       negative/outage-cross-service-edge rows=0",
			"ok       negative/outage-server-status rows=0",
			"ok       negative/outage-reporting-to-audit rows=0",
			// recovery = sampled success + the D-2(b) instance change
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
			"== summary: 29 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("incident mode output missing %q; got:\n%s", want, stdout)
			}
		}
	})

	t.Run("baseline", func(t *testing.T) {
		run := fixtureDir(t, port40HBaseline)
		code, stdout, stderr := runCheckSh(t, "", env, "--full-capture", run, "--mode", "baseline")
		if code != 0 {
			t.Fatalf("baseline mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, want := range []string{
			"full-capture: mode 'baseline' phase bindings (from requests.ndjson):",
			"  healthy  -> trace b9ee40fedefc11178cd6c126325d530e, request span 3e56f85323a27f67, correlation dtel-healthy-8b1242ddc59e6a71e98a06b6652c5754",
			"ok       phase-evidence/healthy rows=4",
			"ok       healthy/reporting-to-audit rows=1",
			"ok       healthy/cross-service-edge rows=1",
			"ok       healthy/correlation-match rows=1",
			"ok       healthy/linked-logs rows=4",
			"ok       healthy/error-logs rows=0",
			"ok       healthy/error-spans rows=0",
			"diag     diagnostic/error-log-links rows=0",
			"== summary: 13 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("baseline mode output missing %q; got:\n%s", want, stdout)
			}
		}
	})

	t.Run("unsampled", func(t *testing.T) {
		run := fixtureDir(t, port40HUnsampled)
		code, stdout, stderr := runCheckSh(t, "", env, "--full-capture", run, "--mode", "unsampled")
		if code != 0 {
			t.Fatalf("unsampled mode: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		// Review 5 R5: the rows=4 error-logs line OBSERVES the intact
		// capture; the harness requires only a nonempty existential
		// witness on supplied runs (not an exact supplied-run pin).
		for _, want := range []string{
			"full-capture: mode 'unsampled' phase bindings (from requests.ndjson):",
			"ok       phase-evidence/healthy rows=4",
			"ok       healthy/spans-empty rows=0",
			"ok       phase-evidence/outage rows=5",
			"ok       outage/spans-empty rows=0",
			"ok       phase-evidence/recovery rows=4",
			"ok       recovery/spans-empty rows=0",
			"ok       outage/error-logs rows=4",
			"ok       outage/spans-empty-both-signals rows=0",
			"== summary: 13 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("unsampled mode output missing %q; got:\n%s", want, stdout)
			}
		}
		// NO --require spans anywhere in the passing path (spec C-1).
		if strings.Contains(stdout, "--require spans") {
			t.Errorf("unsampled passing path mentions --require spans; got:\n%s", stdout)
		}
	})

	t.Run("petclinic-trio", func(t *testing.T) {
		run := fixtureDir(t, port40HPetClinic)
		code, stdout, stderr := runCheckSh(t, "", env, "--full-capture-petclinic", run)
		if code != 0 {
			t.Fatalf("petclinic full-capture: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		// Review 5 R5: the rows=2 linked-crash-log line OBSERVES the
		// intact capture; the harness requires only a nonempty
		// existential witness on supplied runs (not an exact
		// supplied-run pin). The frozen CLI-level pins live in
		// port_card40_test.go and port_card40_controls_test.go.
		for _, want := range []string{
			"ok       petclinic/failed-pet-write rows=1",
			"ok       petclinic/registration-parent rows=1",
			"ok       petclinic/two-hop rows=shared-key=true",
			"ok       petclinic/too-few-crashes rows=0",
			"ok       petclinic/wrong-crash-status rows=0",
			"ok       petclinic/linked-crash-log rows=2",
			"== summary: 18 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("petclinic full-capture output missing %q; got:\n%s", want, stdout)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// negative harness controls
// ---------------------------------------------------------------------------

// TestPort40CLIHarnessNegativeControls pins the spec B.2.2e structural
// rules: a wrong mode for a run, an absent phase and an unexpected
// phase list are all unusable input (exit 2), never a mismatch and
// never a silent fixture run.
func TestPort40CLIHarnessNegativeControls(t *testing.T) {
	bin := cliHarnessBinary(t)
	env := []string{"DTEL_SQL=" + bin}
	incident := fixtureDir(t, port40HIncident)
	baseline := fixtureDir(t, port40HBaseline)
	unsampled := fixtureDir(t, port40HUnsampled)

	t.Run("wrong-mode-for-run", func(t *testing.T) {
		// The unsampled run under the incident mode: the incident set
		// requires spans and the run has no span signal, so the
		// checks are unusable evidence -> exit 2.
		code, stdout, _ := runCheckSh(t, "", env, "--full-capture", unsampled, "--mode", "incident")
		if code != 2 {
			t.Errorf("unsampled under incident mode: exit = %d, want 2", code)
		}
		if !strings.Contains(stdout, "final: ERROR (exit 2)") {
			t.Errorf("wrong mode: stdout missing final ERROR; got:\n%s", stdout)
		}
	})

	t.Run("absent-phase", func(t *testing.T) {
		// The baseline run carries only [healthy]; incident mode
		// expects [healthy, outage, recovery] -> exit 2.
		code, _, stderr := runCheckSh(t, "", env, "--full-capture", baseline, "--mode", "incident")
		if code != 2 {
			t.Errorf("baseline under incident mode: exit = %d, want 2", code)
		}
		if !strings.Contains(stderr, "phase list mismatch: got") {
			t.Errorf("absent phase: stderr = %q, want the phase-list reason", stderr)
		}
	})

	t.Run("unexpected-phase-list", func(t *testing.T) {
		// The incident run carries [healthy, outage, recovery];
		// baseline mode expects exactly [healthy] -> exit 2.
		code, _, stderr := runCheckSh(t, "", env, "--full-capture", incident, "--mode", "baseline")
		if code != 2 {
			t.Errorf("incident under baseline mode: exit = %d, want 2", code)
		}
		if !strings.Contains(stderr, "phase list mismatch: got") {
			t.Errorf("unexpected phase list: stderr = %q, want the phase-list reason", stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// the spec section C CLI shapes directly on openobserve-unsampled
// ---------------------------------------------------------------------------

// TestPort40CLIUnsampledShapes pins the spec section C invocations
// through the built binary on the real unsampled run: C-1 is the
// NEGATIVE control (--require spans on the zero-row span signal ->
// exit 2, never in a passing path), C-2..C-5 pass under --require
// logs with the independently computed row counts.
func TestPort40CLIUnsampledShapes(t *testing.T) {
	run := fixtureDir(t, port40HUnsampled)
	evSQL := portCLISQL(t, "openobserve/phase-logs-evidence.sql")
	const spanQuery = "SELECT trace_id, span_id FROM spans WHERE trace_id = ?"
	const errLogQuery = "SELECT trace_id, span_id, row_order FROM logs WHERE trace_id = ? AND sev_num >= 17"

	// C-1 (negative control): --require spans on the unsampled run is
	// unusable evidence, exit 2 - NEVER a passing check.
	code, _, stderr := runSubprocess(t, "assert",
		"--require", "spans", "--empty", "--text", port40HUnsOutageTrace,
		"-e", spanQuery, run)
	if code != 2 {
		t.Errorf("C-1 --require spans: exit = %d, want 2", code)
	}
	if !strings.Contains(stderr, "--require spans: the capture contains no rows for the span signal") {
		t.Errorf("C-1 stderr = %q, want the unusable-evidence reason", stderr)
	}

	// C-2: zero spans for each phase trace, logs required as evidence.
	for _, tc := range []struct{ phase, trace string }{
		{"healthy", port40HUnsHealthyTrace},
		{"outage", port40HUnsOutageTrace},
		{"recovery", port40HUnsRecoveryTrace},
	} {
		code, stdout, stderr := runSubprocess(t, "assert",
			"--require", "logs", "--empty", "--text", tc.trace,
			"-e", spanQuery, run)
		if code != 0 {
			t.Errorf("C-2 %s: exit = %d, want 0; stderr: %s", tc.phase, code, stderr)
		}
		if !strings.Contains(stdout, `"expect":"empty"`) ||
			!strings.Contains(stdout, `"rows":"0"`) ||
			!strings.Contains(stdout, `"passed":true`) {
			t.Errorf("C-2 %s summary = %q, want empty/0/passed", tc.phase, stdout)
		}
	}

	// C-3: positive phase logs (the phase was captured): rows 4/5/4.
	for _, tc := range []struct {
		phase, trace, rows string
	}{
		{"healthy", port40HUnsHealthyTrace, "4"},
		{"outage", port40HUnsOutageTrace, "5"},
		{"recovery", port40HUnsRecoveryTrace, "4"},
	} {
		code, stdout, stderr := runSubprocess(t, "assert",
			"--require", "logs", "--nonempty", "--text", tc.trace,
			"-f", evSQL, run)
		if code != 0 {
			t.Errorf("C-3 %s: exit = %d, want 0; stderr: %s", tc.phase, code, stderr)
		}
		if !strings.Contains(stdout, `"rows":"`+tc.rows+`"`) ||
			!strings.Contains(stdout, `"passed":true`) {
			t.Errorf("C-3 %s summary = %q, want rows %s passed", tc.phase, stdout, tc.rows)
		}
	}

	// C-4: the outage error log survives unsampled (sev_num >= 17):
	// rows 4.
	code, stdout, stderr := runSubprocess(t, "assert",
		"--require", "logs", "--nonempty", "--text", port40HUnsOutageTrace,
		"-e", errLogQuery, run)
	if code != 0 {
		t.Errorf("C-4: exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"rows":"4"`) || !strings.Contains(stdout, `"passed":true`) {
		t.Errorf("C-4 summary = %q, want rows 4 passed", stdout)
	}

	// C-5: both flowing signals required, spans still zero: rows 0.
	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "logs", "--require", "metrics", "--empty",
		"--text", port40HUnsOutageTrace,
		"-e", "SELECT trace_id FROM spans WHERE trace_id = ?", run)
	if code != 0 {
		t.Errorf("C-5: exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"expect":"empty"`) ||
		!strings.Contains(stdout, `"rows":"0"`) ||
		!strings.Contains(stdout, `"passed":true`) {
		t.Errorf("C-5 summary = %q, want empty/0/passed", stdout)
	}
}
