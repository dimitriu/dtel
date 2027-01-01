package sqlcli

// Card 40 wave 1 (decision 18, phase 2): the new full-capture SQL
// ports through the built dtel-sql binary (doc/22-full-capture-port-
// spec.md section G wave 1; doc/15 exit matrix: 0 pass / 1 expectation
// failed on intact evidence / 2 untrustworthy evidence).
//
// The driver-level proofs (both direct and prepared paths, exact row
// sets, independent oracle comparisons) live in the root package
// (port_card40_test.go); this file demonstrates the new assertions as
// a CI step would run them on the REAL runs under
// testdata/full-capture/: the doc/17 /oups trio on petclinic-selected
// (spec section A) and correlation-match.sql on openobserve-incident
// with its two ? binds taken from the run's requests.ndjson (spec
// D-1/D.2). Every expected value was computed independently with
// zstd -dc + jq (spec sections A and D) and re-verified for this wave;
// none comes from driver output. Wrong-expectation runs on intact
// evidence must exit 1 (the checks can fail). Results are drafted for
// doc/19 rows 14 and 15 (the lead records them).

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pinned spec values (independently re-verified with zstd -dc + jq).
const (
	port40CLIPCRun      = "full-capture/petclinic-selected"
	port40CLIOOIncident = "full-capture/openobserve-incident"

	port40CLIOupsTrace1 = "8c25cd6ae2d740fa156d5a920c6cf297"
	port40CLIOupsSpan1  = "4db25bdbfdf6b823"
	port40CLIOupsTrace2 = "1536c79d599c3644b9f29f356807b174"
	port40CLIOupsSpan2  = "08478cf7421b46e8"

	port40CLIHealthyTrace  = "cda8be8a5e9227e20fc91e5632d04ff2"
	port40CLIHealthySpan   = "7aff1e006ca05c8e"
	port40CLIHealthyCorr   = "dtel-healthy-2a414fd4a27262a061e464b726ad2af8"
	port40CLIOutageTrace   = "f21dc6336d6d269b1b7b712675934bb2"
	port40CLIOutageSpan    = "5684986262cb600f"
	port40CLIOutageCorr    = "dtel-outage-2a414fd4a27262a061e464b726ad2af8"
	port40CLIRecoveryTrace = "1d145c4559baadf6869a32b0ed04776a"
	port40CLIRecoverySpan  = "a94bb4f3df7279b8"
	port40CLIRecoveryCorr  = "dtel-recovery-2a414fd4a27262a061e464b726ad2af8"

	port40CLIHealthyParentSpan  = "29222b37b6136cb1"
	port40CLIHealthyChildSpan   = "2833756a198e2936"
	port40CLIRecoveryParentSpan = "f483797e62f74aaf"
	port40CLIRecoveryChildSpan  = "8f0b32260631751d"
	port40CLIAuditInstHealthy   = "8accb7dbf099-38"
	port40CLIAuditInstRecovery  = "8accb7dbf099-133"
)

// port40CLIBinding is one requests.ndjson phase line - the ? bind
// values (spec D.2: bind from requests.ndjson, never infer from
// timestamp order).
type port40CLIBinding struct {
	Phase         string `json:"phase"`
	TraceID       string `json:"trace_id"`
	SpanID        string `json:"span_id"`
	CorrelationID string `json:"correlation_id"`
}

// port40CLIBindings reads a run's requests.ndjson and returns the
// phase name -> binding map. The derived binds are asserted equal to
// the pinned spec constants at each use site.
func port40CLIBindings(tb testing.TB, runDir string) map[string]port40CLIBinding {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "requests.ndjson"))
	if err != nil {
		tb.Fatalf("read requests.ndjson: %v", err)
	}
	out := map[string]port40CLIBinding{}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var b port40CLIBinding
		if err := json.Unmarshal(line, &b); err != nil {
			tb.Fatalf("decode requests.ndjson line: %v", err)
		}
		if b.Phase == "" || b.TraceID == "" {
			tb.Fatalf("requests.ndjson line missing phase/trace_id: %s", line)
		}
		if _, dup := out[b.Phase]; dup {
			tb.Fatalf("requests.ndjson: duplicate phase %q", b.Phase)
		}
		out[b.Phase] = b
	}
	return out
}

// port40CLIRequireBinding returns the named phase binding and asserts
// it equals the pinned spec constants.
func port40CLIRequireBinding(tb testing.TB, bindings map[string]port40CLIBinding, phase, wantTrace, wantSpan, wantCorr string) port40CLIBinding {
	tb.Helper()
	b, ok := bindings[phase]
	if !ok {
		tb.Fatalf("requests.ndjson has no %q phase", phase)
	}
	if b.TraceID != wantTrace || b.SpanID != wantSpan || b.CorrelationID != wantCorr {
		tb.Fatalf("requests.ndjson %s binding = {trace %s span %s corr %s}, want {trace %s span %s corr %s}",
			phase, b.TraceID, b.SpanID, b.CorrelationID, wantTrace, wantSpan, wantCorr)
	}
	return b
}

// ---------------------------------------------------------------------------
// the /oups trio through the CLI (spec section A)
// ---------------------------------------------------------------------------

// TestPort40CLIPetClinicTrio runs the three doc/17 trio files through
// the built binary on the real petclinic-selected capture with the
// spec's exact expectations and exit codes: too-few-crashes and
// wrong-crash-status under assert --require spans --empty (exit 0,
// rows "0"), linked-crash-log under assert --require spans --require
// logs --nonempty (exit 0, rows "2"), the linked rows byte-exact
// through query, and the wrong-expectation exit-1 entries on intact
// evidence.
func TestPort40CLIPetClinicTrio(t *testing.T) {
	pc := fixtureDir(t, port40CLIPCRun)
	tooFewSQL := portCLISQL(t, "petclinic/too-few-crashes.sql")
	wrongSQL := portCLISQL(t, "petclinic/wrong-crash-status.sql")
	linkedSQL := portCLISQL(t, "petclinic/linked-crash-log.sql")

	// A.2: expect empty, exit 0, rows "0" (count 2 fails HAVING
	// COUNT(*) < 2, so the global aggregate emits no row).
	code, stdout, stderr := runSubprocess(t, "assert",
		"--require", "spans", "--empty", "-f", tooFewSQL, pc)
	if code != 0 {
		t.Fatalf("too-few-crashes assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"expect":"empty"`) ||
		!strings.Contains(stdout, `"rows":"0"`) ||
		!strings.Contains(stdout, `"passed":true`) {
		t.Errorf("too-few-crashes summary = %q, want empty/0/passed", stdout)
	}

	// A.3: expect empty, exit 0, rows "0".
	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--empty", "-f", wrongSQL, pc)
	if code != 0 {
		t.Fatalf("wrong-crash-status assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"expect":"empty"`) ||
		!strings.Contains(stdout, `"rows":"0"`) ||
		!strings.Contains(stdout, `"passed":true`) {
		t.Errorf("wrong-crash-status summary = %q, want empty/0/passed", stdout)
	}

	// A.4: expect nonempty with BOTH signals required, exit 0,
	// rows "2" (multiplicity matters: 2, not 1).
	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--require", "logs", "--nonempty", "-f", linkedSQL, pc)
	if code != 0 {
		t.Fatalf("linked-crash-log assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"expect":"nonempty"`) ||
		!strings.Contains(stdout, `"rows":"2"`) ||
		!strings.Contains(stdout, `"passed":true`) {
		t.Errorf("linked-crash-log summary = %q, want nonempty/2/passed", stdout)
	}

	// The linked rows byte-exact through query (metadata line, then
	// one array per row, BIGINT as decimal strings).
	code, stdout, stderr = runSubprocess(t, "query", "-f", linkedSQL, pc)
	if code != 0 {
		t.Fatalf("linked-crash-log query exit = %d, want 0; stderr: %s", code, stderr)
	}
	wantQuery := `{"columns":["trace_id","span_id","row_order"],"types":["TEXT","TEXT","BIGINT"]}` + "\n" +
		`["` + port40CLIOupsTrace1 + `","` + port40CLIOupsSpan1 + `","102"]` + "\n" +
		`["` + port40CLIOupsTrace2 + `","` + port40CLIOupsSpan2 + `","115"]` + "\n"
	if stdout != wantQuery {
		t.Errorf("linked-crash-log query output = %q, want %q", stdout, wantQuery)
	}

	// Wrong expectation on INTACT evidence must exit 1: --nonempty on
	// the empty too-few-crashes result, and --empty on the 2-row
	// linked-crash-log result.
	code, stdout, _ = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "-f", tooFewSQL, pc)
	if code != 1 {
		t.Errorf("too-few-crashes --nonempty exit = %d, want 1 (wrong expectation must not pass)", code)
	}
	if !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("too-few-crashes --nonempty summary = %q, want passed false", stdout)
	}
	code, stdout, _ = runSubprocess(t, "assert",
		"--require", "spans", "--require", "logs", "--empty", "-f", linkedSQL, pc)
	if code != 1 {
		t.Errorf("linked-crash-log --empty exit = %d, want 1 (wrong expectation must not pass)", code)
	}
	if !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("linked-crash-log --empty summary = %q, want passed false", stdout)
	}
}

// ---------------------------------------------------------------------------
// correlation-match through the CLI (spec D-1/D.2)
// ---------------------------------------------------------------------------

// TestPort40CLICorrelationMatch runs correlation-match.sql through the
// built binary on the real openobserve-incident capture with its two
// ? binds taken from the run's requests.ndjson (phase trace id, then
// the phase correlation id): healthy -> exit 0 rows "1", outage ->
// exit 0 rows "0" under --empty (and exit 1 under the wrong
// --nonempty expectation), recovery -> exit 0 rows "1", with the
// healthy and recovery rows byte-exact through query.
func TestPort40CLICorrelationMatch(t *testing.T) {
	OO := fixtureDir(t, port40CLIOOIncident)
	corrSQL := portCLISQL(t, "openobserve/correlation-match.sql")
	bindings := port40CLIBindings(t, OO)
	healthy := port40CLIRequireBinding(t, bindings, "healthy",
		port40CLIHealthyTrace, port40CLIHealthySpan, port40CLIHealthyCorr)
	outage := port40CLIRequireBinding(t, bindings, "outage",
		port40CLIOutageTrace, port40CLIOutageSpan, port40CLIOutageCorr)
	recovery := port40CLIRequireBinding(t, bindings, "recovery",
		port40CLIRecoveryTrace, port40CLIRecoverySpan, port40CLIRecoveryCorr)

	const meta = `{"columns":["trace_id","span_id","span_id","res(c.res,'service.instance.id')","attr(c.attr,'app.correlation_id')"],"types":["TEXT","TEXT","TEXT","TEXT","TEXT"]}` + "\n"
	wantHealthyRow := `["` + port40CLIHealthyTrace + `","` + port40CLIHealthyParentSpan + `","` + port40CLIHealthyChildSpan +
		`","` + port40CLIAuditInstHealthy + `","` + port40CLIHealthyCorr + `"]` + "\n"
	wantRecoveryRow := `["` + port40CLIRecoveryTrace + `","` + port40CLIRecoveryParentSpan + `","` + port40CLIRecoveryChildSpan +
		`","` + port40CLIAuditInstRecovery + `","` + port40CLIRecoveryCorr + `"]` + "\n"

	// Healthy phase: the edge with the matching correlation, exit 0,
	// rows "1".
	code, stdout, stderr := runSubprocess(t, "assert",
		"--require", "spans", "--nonempty",
		"--text", healthy.TraceID, "--text", healthy.CorrelationID,
		"-f", corrSQL, OO)
	if code != 0 {
		t.Fatalf("correlation-match(healthy) assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"rows":"1"`) || !strings.Contains(stdout, `"passed":true`) {
		t.Errorf("correlation-match(healthy) summary = %q, want rows 1 passed", stdout)
	}
	code, stdout, stderr = runSubprocess(t, "query",
		"--text", healthy.TraceID, "--text", healthy.CorrelationID,
		"-f", corrSQL, OO)
	if code != 0 {
		t.Fatalf("correlation-match(healthy) query exit = %d, want 0; stderr: %s", code, stderr)
	}
	if stdout != meta+wantHealthyRow {
		t.Errorf("correlation-match(healthy) query output = %q, want %q", stdout, meta+wantHealthyRow)
	}

	// Outage phase: no audit spans exist on that trace, so the check
	// expects EMPTY (paired with the phase-evidence check per R3
	// semantics): exit 0, rows "0".
	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--empty",
		"--text", outage.TraceID, "--text", outage.CorrelationID,
		"-f", corrSQL, OO)
	if code != 0 {
		t.Fatalf("correlation-match(outage) --empty exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"expect":"empty"`) ||
		!strings.Contains(stdout, `"rows":"0"`) ||
		!strings.Contains(stdout, `"passed":true`) {
		t.Errorf("correlation-match(outage) summary = %q, want empty/0/passed", stdout)
	}
	// The wrong expectation on the same intact evidence must exit 1.
	code, stdout, _ = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty",
		"--text", outage.TraceID, "--text", outage.CorrelationID,
		"-f", corrSQL, OO)
	if code != 1 {
		t.Errorf("correlation-match(outage) --nonempty exit = %d, want 1 (wrong expectation must not pass)", code)
	}
	if !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("correlation-match(outage) --nonempty summary = %q, want passed false", stdout)
	}

	// Recovery phase: the edge with the changed audit instance, exit
	// 0, rows "1".
	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty",
		"--text", recovery.TraceID, "--text", recovery.CorrelationID,
		"-f", corrSQL, OO)
	if code != 0 {
		t.Fatalf("correlation-match(recovery) assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"rows":"1"`) || !strings.Contains(stdout, `"passed":true`) {
		t.Errorf("correlation-match(recovery) summary = %q, want rows 1 passed", stdout)
	}
	code, stdout, stderr = runSubprocess(t, "query",
		"--text", recovery.TraceID, "--text", recovery.CorrelationID,
		"-f", corrSQL, OO)
	if code != 0 {
		t.Fatalf("correlation-match(recovery) query exit = %d, want 0; stderr: %s", code, stderr)
	}
	if stdout != meta+wantRecoveryRow {
		t.Errorf("correlation-match(recovery) query output = %q, want %q", stdout, meta+wantRecoveryRow)
	}
}
