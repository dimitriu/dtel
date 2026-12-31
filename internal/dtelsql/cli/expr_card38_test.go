package sqlcli

import (
	"strings"
	"testing"
)

// Card 38 (doc/21-assertion-expressions-proposal.md features 1-2) CLI
// tests: the error-rate gate at both thresholds with its exit codes
// and stderr sample, the evidence and evaluation error layers, the
// diagnostic query, the metric arithmetic example, and a late error
// after an earlier violation. Exit-code contract (doc/15): 2 for
// evaluation errors and unusable evidence, 1 for a completed failed
// assertion, 0 for a pass. Subprocess tests run the built binary
// (cliBinary), never go run.

// exprSpanLine builds one span NDJSON line for scratch runs.
func exprSpanLine(ts, service, kind, name, status, duration string) string {
	fields := []string{`"v":1`, `"signal":"span"`, `"ts":"` + ts + `"`, `"res":{}`, `"attr":{}`}
	if service != "" {
		fields = append(fields, `"service":"`+service+`"`)
	}
	if kind != "" {
		fields = append(fields, `"kind":"`+kind+`"`)
	}
	if name != "" {
		fields = append(fields, `"name":"`+name+`"`)
	}
	if status != "" {
		fields = append(fields, `"status":"`+status+`"`)
	}
	if duration != "" {
		fields = append(fields, `"duration_ns":"`+duration+`"`)
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// TestExpr38CLIGate pins the doc/21 error-rate gate through the built
// binary on testdata/sealed-openobserve-outage: --int 5 exits 1 with
// one violation row, the sample ["2","1"] on stderr and the stdout
// summary rows field "1"; --int 50 exits 0 (equality allowed).
func TestExpr38CLIGate(t *testing.T) {
	oo := fixtureDir(t, "sealed-openobserve-outage")
	sql := fixtureDir(t, "assert-expr") + "/report-error-rate.sql"
	// Threshold 5: the excerpt deliberately violates the gate.
	code, stdout, stderr := runSubprocess(t, "assert", "--require", "spans", "--empty", "--show", "1",
		"--int", "5", "-f", sql, oo)
	if code != 1 {
		t.Fatalf("gate at 5: exit %d, want 1 (stdout %q stderr %q)", code, stdout, stderr)
	}
	if !strings.Contains(stdout, `"rows":"1"`) || !strings.Contains(stdout, `"passed":false`) {
		t.Fatalf("gate at 5: stdout %q, want the summary with rows field \"1\" and passed false", stdout)
	}
	if !strings.Contains(stderr, `["2","1"]`) {
		t.Fatalf("gate at 5: stderr %q, want the sample [\"2\",\"1\"]", stderr)
	}
	if !strings.Contains(stderr, `"types":["BIGINT","BIGINT"]`) {
		t.Fatalf("gate at 5: stderr %q, want BIGINT metadata for both counts", stderr)
	}
	// Threshold 50: 1*100 = 100 vs 2*50 = 100 - equality is allowed.
	code, stdout, stderr = runSubprocess(t, "assert", "--require", "spans", "--empty", "--show", "1",
		"--int", "50", "-f", sql, oo)
	if code != 0 {
		t.Fatalf("gate at 50: exit %d, want 0 (stdout %q stderr %q)", code, stdout, stderr)
	}
	if !strings.Contains(stdout, `"rows":"0"`) || !strings.Contains(stdout, `"passed":true`) {
		t.Fatalf("gate at 50: stdout %q, want the pass summary", stdout)
	}
	// The same gate in process (the adapter path) agrees.
	code, stdout, _ = runCLI(t, "assert", "--require", "spans", "--empty", "--int", "5", "-f", sql, oo)
	if code != 1 || !strings.Contains(stdout, `"rows":"1"`) {
		t.Fatalf("in-process gate at 5: exit %d stdout %q", code, stdout)
	}
	code, stdout, _ = runCLI(t, "assert", "--require", "spans", "--empty", "--int", "50", "-f", sql, oo)
	if code != 0 || !strings.Contains(stdout, `"passed":true`) {
		t.Fatalf("in-process gate at 50: exit %d stdout %q", code, stdout)
	}
}

// TestExpr38CLIEvidenceAndErrors pins the exit-code layers around the
// gate: no spans at all fails --require evidence validation with exit
// 2; an evaluation error (division by zero) exits 2; a late error
// after an earlier violation row still exits 2; a completed failed
// assertion exits 1 and a pass exits 0.
func TestExpr38CLIEvidenceAndErrors(t *testing.T) {
	// No spans at all: --require spans fails evidence validation.
	empty := writeScratchRun(t, map[string]string{"span": ""}, []string{"span"})
	writeReport(t, empty, map[string]any{"spans": 0})
	code, _, stderr := runSubprocess(t, "assert", "--require", "spans", "--empty",
		"--int", "5", "-e", "SELECT COUNT(*) FROM spans", empty)
	if code != 2 {
		t.Fatalf("empty signal: exit %d, want 2 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "--require spans") {
		t.Fatalf("empty signal: stderr %q, want the --require diagnostic", stderr)
	}
	// Evaluation error: division by zero exits 2, not 1.
	dir := writeScratchRun(t, map[string]string{"span": exprSpanLine("1797076800000000001", "svc", "SERVER", "op", "OK", "100")}, []string{"span"})
	writeReport(t, dir, map[string]any{"spans": 1})
	code, _, stderr = runSubprocess(t, "assert", "--require", "spans", "--nonempty",
		"-e", "SELECT 1 / (row_order - row_order) FROM spans", dir)
	if code != 2 {
		t.Fatalf("division by zero: exit %d, want 2 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "division by zero") {
		t.Fatalf("division by zero: stderr %q", stderr)
	}
	// An invalid arithmetic bind exits 2 before any scanning, even
	// though the query would match rows.
	code, _, stderr = runSubprocess(t, "query",
		"-e", "SELECT row_order + ? FROM spans", "--text", "abc", dir)
	if code != 2 {
		t.Fatalf("string bind in arithmetic: exit %d, want 2 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "arithmetic placeholder v1 has type string") {
		t.Fatalf("string bind: stderr %q, want the ordinal/type diagnostic", stderr)
	}
	if strings.Contains(stderr, "abc") {
		t.Fatalf("string bind: stderr echoes the bound value: %q", stderr)
	}
	// A late error after an earlier violation row: the streaming
	// grouped query serves group a (2 spans, ratio 2.0) and then
	// fails on group b (1 span, 1/0). The completed count never
	// decides: exit 2.
	late := writeScratchRun(t, map[string]string{"span": exprSpanLine("1797076800000000001", "a", "SERVER", "op", "OK", "100") +
		exprSpanLine("1797076800000000002", "a", "SERVER", "op", "OK", "100") +
		exprSpanLine("1797076800000000003", "b", "SERVER", "op", "OK", "100")}, []string{"span"})
	writeReport(t, late, map[string]any{"spans": 3})
	code, stdout, stderr := runSubprocess(t, "assert", "--require", "spans", "--nonempty",
		"-e", "SELECT service, COUNT(*) / (COUNT(*) - 1) FROM spans GROUP BY service", late)
	if code != 2 {
		t.Fatalf("late error: exit %d, want 2 (stdout %q stderr %q)", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "division by zero") {
		t.Fatalf("late error: stderr %q, want the division diagnostic", stderr)
	}
	// A completed failed assertion exits 1 (the gate at 5 above) and
	// a pass exits 0 (the gate at 50 above); pin the plain forms too.
	code, _, _ = runSubprocess(t, "assert", "--require", "spans", "--empty",
		"-e", "SELECT service FROM spans GROUP BY service HAVING COUNT(*) > 0", late)
	if code != 1 {
		t.Fatalf("completed failed assertion: exit %d, want 1", code)
	}
	code, _, _ = runSubprocess(t, "assert", "--require", "spans", "--nonempty",
		"-e", "SELECT service FROM spans GROUP BY service HAVING COUNT(*) > 0", late)
	if code != 0 {
		t.Fatalf("pass: exit %d, want 0", code)
	}
}

// TestExpr38CLIDiagnostic pins the doc/21 diagnostic query through the
// query command on the outage fixture: per-service counts, error
// percent and mean milliseconds before display rounding.
func TestExpr38CLIDiagnostic(t *testing.T) {
	oo := fixtureDir(t, "sealed-openobserve-outage")
	code, stdout, stderr := runSubprocess(t, "query", "-e",
		`SELECT service, COUNT(*), 100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*), AVG(duration_ns) / 1000000.0 FROM spans WHERE kind = 'SERVER' GROUP BY service ORDER BY service`, oo)
	if code != 0 {
		t.Fatalf("diagnostic: exit %d (stderr %q)", code, stderr)
	}
	// The query command emits a metadata header line and one JSON
	// array per row; the values are exact before display rounding.
	for _, want := range []string{
		`["dotnet_demo-audit-service","1",0,41.4021]`,
		`["dotnet_demo-reporting-service","2",50,155.2377]`,
		`"types":["TEXT","BIGINT","DOUBLE","DOUBLE"]`,
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("diagnostic stdout %q, want it to contain %q", stdout, want)
		}
	}
}

// TestExpr38CLIMetricArithmetic pins the doc/21 metric example through
// the query command: exact decimal strings, never double-converted.
func TestExpr38CLIMetricArithmetic(t *testing.T) {
	fx := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, stderr := runSubprocess(t, "query", "-e",
		`SELECT val_int, val_int - 9007199254740992 FROM metrics WHERE name = 'orders' AND kind = 'gauge' AND unit = '1' AND val_int IS NOT NULL`, fx)
	if code != 0 {
		t.Fatalf("metric arithmetic: exit %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, `["9007199254740993","1"]`) {
		t.Fatalf("metric arithmetic stdout %q, want the exact row [\"9007199254740993\",\"1\"]", stdout)
	}
	if !strings.Contains(stdout, `"types":["BIGINT","BIGINT"]`) {
		t.Fatalf("metric arithmetic stdout %q, want BIGINT metadata for both columns", stdout)
	}
	// The computed column's metadata is BIGINT (integer subtraction).
	code, stdout, _ = runSubprocess(t, "query", "-e",
		`SELECT val_int - 9007199254740992 FROM metrics WHERE name = 'orders'`, fx)
	if code != 0 || !strings.Contains(stdout, "(val_int - 9007199254740992)") {
		t.Fatalf("metric label: exit %d stdout %q", code, stdout)
	}
}

// TestExpr38CLIGateNoOperation pins the no-matching-operation control
// through the CLI: other spans present, no matching operation - the
// global group returns ["0","0"] and fails the sample floor with
// exit 1 and the sample on stderr.
func TestExpr38CLIGateNoOperation(t *testing.T) {
	oo := fixtureDir(t, "sealed-openobserve-outage")
	code, stdout, stderr := runSubprocess(t, "assert", "--require", "spans", "--empty", "--show", "1",
		"--int", "5", "-e",
		`SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans
		 WHERE service = 'dotnet_demo-reporting-service' AND kind = 'SERVER' AND name = 'GET /nonexistent'
		 HAVING COUNT(*) < 2 OR COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 100 > COUNT(*) * ?`, oo)
	if code != 1 {
		t.Fatalf("no matching operation: exit %d, want 1 (stdout %q stderr %q)", code, stdout, stderr)
	}
	if !strings.Contains(stderr, `["0","0"]`) {
		t.Fatalf("no matching operation: stderr %q, want the sample [\"0\",\"0\"]", stderr)
	}
	// GROUP BY service would lose the missing group: zero rows, so an
	// --empty assert PASSES vacuously - the difference the gate query
	// avoids by staying global.
	code, stdout, _ = runSubprocess(t, "assert", "--require", "spans", "--empty", "-e",
		`SELECT service, COUNT(*) FROM spans
		 WHERE service = 'dotnet_demo-reporting-service' AND kind = 'SERVER' AND name = 'GET /nonexistent'
		 GROUP BY service`, oo)
	if code != 0 || !strings.Contains(stdout, `"rows":"0"`) {
		t.Fatalf("GROUP BY loses the group: exit %d stdout %q, want a vacuous pass with rows 0", code, stdout)
	}
}
