package sqlcli

// Review 5 R3 end-to-end controls through the built CLI and check.sh.
// Matching one-backslash suffixes must retain their exact bytes; a
// two-backslash span suffix against a one-backslash request must not
// match. Malformed request and diagnostic cells are rejected before
// public rendering and never echo their sentinel values.

import (
	"fmt"
	"strings"
	"testing"
)

func review5CLISpanCorrelationSuffixFilter(suffix string) string {
	return fmt.Sprintf(`if .signal=="span" and .attr["app.correlation_id"] != null then .attr["app.correlation_id"]=(.attr["app.correlation_id"]+%s) else . end`, review5CLIJSONString(suffix))
}

func review5CLIRequestCorrelationSuffixFilter(suffix string) string {
	return fmt.Sprintf(`.correlation_id=(.correlation_id+%s)`, review5CLIJSONString(suffix))
}

// review5CLIRawCorrelationRows independently restates
// correlation-match.sql over raw zstd span rows. The target captures
// have non-NULL instance/correlation cells on every selected edge.
func review5CLIRawCorrelationRows(t *testing.T, run, trace, correlation string) [][]string {
	t.Helper()
	jq := portCLIRequireJQ(t)
	spans := review5CLIRaw(t, run, "spans")
	const filter = `[ $s[] as $c
		| select($c.trace_id != null and $c.parent_id != null)
		| $s[] as $p
		| select($p.trace_id != null and $p.span_id != null)
		| select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
		| select($p.trace_id == $t)
		| select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
		| select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
		| select($c.attr["app.correlation_id"] == $k)
		| [$p.trace_id, $p.span_id, $c.span_id,
		   ($c.res["service.instance.id"] // "null"),
		   ($c.attr["app.correlation_id"] // "null")] ] | .[]`
	return port40CLIJQStrings(t, jq, "-n", "-c", "--arg", "t", trace,
		"--arg", "k", correlation, "--slurpfile", "s", spans, filter)
}

func review5CLICheckCorrelationQuery(t *testing.T, run, trace, correlation string, want [][]string) {
	t.Helper()
	code, stdout, stderr := runSubprocess(t, "query",
		"--text", trace, "--text", correlation,
		"-f", portCLISQL(t, "openobserve/correlation-match.sql"), run)
	if code != 0 {
		t.Fatalf("correlation query: exit %d, stderr %s", code, stderr)
	}
	columns := []string{"trace_id", "span_id", "span_id", "res(c.res,'service.instance.id')", "attr(c.attr,'app.correlation_id')"}
	types := []string{"TEXT", "TEXT", "TEXT", "TEXT", "TEXT"}
	wantText := port40CLIQueryText(t, columns, types, want)
	if stdout != wantText {
		t.Errorf("correlation query output = %q, want independent raw output %q", stdout, wantText)
	}
}

func TestReview5R3BaselineCorrelationBackslashesEndToEnd(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-baseline")
	for _, tc := range []struct {
		name          string
		requestSuffix string
		spanSuffix    string
		wantCode      int
		wantRows      int
		wantResult    string
	}{
		{"one-backslash-match", `\x`, `\x`, 0, 1, "ok       healthy/correlation-match rows=1"},
		{"two-backslash-span-mismatch", `\x`, `\\x`, 1, 0, "MISMATCH healthy/correlation-match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := review5CLIReimport(t, src, review5CLISpanCorrelationSuffixFilter(tc.spanSuffix))
			review5CLIWriteRequests(t, run, src, review5CLIRequestCorrelationSuffixFilter(tc.requestSuffix), false)
			correlation := review5CLIBaselineCorr + tc.requestSuffix
			wantRows := review5CLIRawCorrelationRows(t, run, review5CLIBaselineTrace, correlation)
			if len(wantRows) != tc.wantRows {
				t.Fatalf("independent raw correlation rows = %d, want %d; rows %v", len(wantRows), tc.wantRows, wantRows)
			}
			review5CLICheckCorrelationQuery(t, run, review5CLIBaselineTrace, correlation, wantRows)
			code, stdout, stderr := review5CLIRunFC(t, run, "baseline")
			if code != tc.wantCode || !strings.Contains(stdout, tc.wantResult) {
				t.Errorf("baseline backslash control: exit %d, want %d and %q\nstdout:\n%s\nstderr:\n%s", code, tc.wantCode, tc.wantResult, stdout, stderr)
			}
		})
	}
}

func TestReview5R3IncidentCorrelationAndInstanceBackslashesEndToEnd(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-incident")
	for _, tc := range []struct {
		name          string
		requestSuffix string
		spanSuffix    string
		wantCode      int
		wantRows      int
		wantResult    string
		wantInstance  string
	}{
		{"one-backslash-match", `\x`, `\x`, 0, 1, "ok       healthy/correlation-match rows=1", "ok       recovery/instance-change rows=audit-instance-changed=true"},
		{"two-backslash-span-mismatch", `\x`, `\\x`, 1, 0, "MISMATCH healthy/correlation-match", "MISMATCH recovery/instance-change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := review5CLIReimport(t, src, review5CLISpanCorrelationSuffixFilter(tc.spanSuffix))
			review5CLIWriteRequests(t, run, src, review5CLIRequestCorrelationSuffixFilter(tc.requestSuffix), false)
			for _, phase := range []struct {
				trace string
				corr  string
			}{
				{port40CLIHealthyTrace, port40CLIHealthyCorr},
				{port40CLIRecoveryTrace, port40CLIRecoveryCorr},
			} {
				correlation := phase.corr + tc.requestSuffix
				wantRows := review5CLIRawCorrelationRows(t, run, phase.trace, correlation)
				if len(wantRows) != tc.wantRows {
					t.Fatalf("independent raw %s correlation rows = %d, want %d", phase.trace, len(wantRows), tc.wantRows)
				}
				review5CLICheckCorrelationQuery(t, run, phase.trace, correlation, wantRows)
			}
			code, stdout, stderr := review5CLIRunFC(t, run, "incident")
			if code != tc.wantCode || !strings.Contains(stdout, tc.wantResult) ||
				!strings.Contains(stdout, tc.wantInstance) {
				t.Errorf("incident backslash control: exit %d, want %d and correlation/instance results\nstdout:\n%s\nstderr:\n%s", code, tc.wantCode, stdout, stderr)
			}
		})
	}
}

func TestReview5R3MalformedRequestControlsExitBeforeRendering(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-baseline")
	for _, cp := range []int{0, 27, 9, 10, 13, 127, 128, 159} {
		t.Run(fmt.Sprintf("U+%04X", cp), func(t *testing.T) {
			run := review5CLIReimport(t, src, ".")
			value := "R3RAW" + string(rune(cp)) + "SENTINEL"
			review5CLIWriteRequests(t, run, src, ".correlation_id="+review5CLIJSONString(value), false)
			code, stdout, stderr := review5CLIRunFC(t, run, "baseline")
			if code != 2 {
				t.Errorf("malformed correlation U+%04X: exit %d, want 2\nstdout:\n%s\nstderr:\n%s", cp, code, stdout, stderr)
			}
			review5CLIRequireNoChecks(t, stdout)
			combined := stdout + stderr
			if strings.Contains(combined, "R3RAW") || strings.Contains(combined, "SENTINEL") {
				t.Errorf("malformed correlation U+%04X echoed raw input; stdout %q stderr %q", cp, stdout, stderr)
			}
		})
	}
}

func TestReview5R3DiagnosticCellsRejectControlsWithoutEcho(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-incident")
	for _, tc := range []struct {
		name      string
		cp        int
		field     string
		wantError string
	}{
		{"instance-nul", 0, "res", "malformed service.instance.id"},
		{"correlation-escape", 27, "attr", "malformed app.correlation_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := "R3CELL" + string(rune(tc.cp)) + "SENTINEL"
			var filter string
			if tc.field == "res" {
				filter = fmt.Sprintf(`if .signal=="span" and .span_id=="2833756a198e2936" then .res["service.instance.id"]=%s else . end`, review5CLIJSONString(value))
			} else {
				filter = fmt.Sprintf(`if .signal=="span" and .span_id=="2833756a198e2936" then .attr["app.correlation_id"]=%s else . end`, review5CLIJSONString(value))
			}
			run := review5CLIReimport(t, src, filter)
			code, stdout, stderr := review5CLIRunFC(t, run, "incident")
			if code != 2 || !strings.Contains(stdout, tc.wantError) {
				t.Errorf("diagnostic control: exit %d, want 2 and %q\nstdout:\n%s\nstderr:\n%s", code, tc.wantError, stdout, stderr)
			}
			combined := stdout + stderr
			if strings.Contains(combined, "R3CELL") || strings.Contains(combined, "SENTINEL") {
				t.Errorf("diagnostic control echoed raw input; stdout %q stderr %q", stdout, stderr)
			}
		})
	}
}

func TestReview5R3LiveDerivationRejectsControlWithoutEcho(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-baseline")
	run := review5CLIReimport(t, src, ".")
	value := "R3LIVE" + string(rune(27)) + "SENTINEL"
	review5CLIWriteRequests(t, run, src, ".span_id="+review5CLIJSONString(value), false)
	code, stdout, stderr := runCheckSh(t, "", []string{"DTEL_SQL=" + cliHarnessBinary(t)},
		"--live", run, "--phase", "healthy")
	if code != 2 {
		t.Errorf("live malformed span: exit %d, want 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	review5CLIRequireNoChecks(t, stdout)
	if strings.Contains(stdout+stderr, "R3LIVE") || strings.Contains(stdout+stderr, "SENTINEL") {
		t.Errorf("live derivation echoed raw input; stdout %q stderr %q", stdout, stderr)
	}
}
