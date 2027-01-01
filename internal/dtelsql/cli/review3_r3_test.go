package sqlcli

// Review 3 (review-codex-3.txt) R3 / doc-18 ISSUE 26 CLI pins: the
// conditional-count identity collision reached the CLI as wrong counts,
// copied labels and a false-passing assert. On
// testdata/sealed-logs-spans-metrics (two ERROR logs, none named
// ERROR,null) the unfixed driver returned ["0","0"] for the projection
// (reversed ["2","2"]), no rows for the HAVING variant, and
// "assert --require logs --empty" exited 0 with
// {"expect":"empty","rows":"0","passed":true} - a false pass.
//
// Required behavior pinned here (subprocess against the built binary
// and in-process through the adapter):
//   - the projection returns ["0","2"] (reversed ["2","0"]) with the
//     two correct distinct labels (TestReview3R3CLIProjection);
//   - the HAVING variant returns exactly one row ["0"]
//     (TestReview3R3CLIHaving);
//   - "assert --require logs --empty" on the HAVING variant exits 1
//     with {"expect":"empty","rows":"1","passed":false} - a completed
//     mismatch, not a false pass - while a genuinely empty result
//     still exits 0 (TestReview3R3CLIAssertEmpty).
//
// Every negative test in this file fails on the unfixed driver and
// passes after the fix; the genuine-empty control passes in both.

import (
	"encoding/json"
	"strings"
	"testing"
)

// review3R3Queries are the review's exact SQL reproductions.
const (
	review3R3OrderA    = "SELECT COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs"
	review3R3OrderB    = "SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) FROM logs"
	review3R3Lit       = "SELECT COUNT(CASE WHEN sev IN ('ERROR,lit:0:INFO') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', 'INFO') THEN 1 END) FROM logs"
	review3R3Having    = "SELECT COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) FROM logs HAVING COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) > 0"
	review3R3HavingRev = "SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs HAVING COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) > 0"
)

// review3R3Header parses the metadata line of a query output.
func review3R3Header(t *testing.T, line string) []string {
	t.Helper()
	var h struct {
		Columns []string `json:"columns"`
		Types   []string `json:"types"`
	}
	if err := json.Unmarshal([]byte(line), &h); err != nil {
		t.Fatalf("header line %q: %v", line, err)
	}
	return h.Columns
}

// review3R3CheckQuery runs one query variant through the built binary
// and the in-process adapter and checks exit code, column labels and
// the exact data rows.
func review3R3CheckQuery(t *testing.T, dir, query string, wantCols []string, wantRows []string) {
	t.Helper()
	for _, mode := range []string{"subprocess", "in-process"} {
		var code int
		var stdout, stderr string
		if mode == "subprocess" {
			code, stdout, stderr = runSubprocess(t, "query", "-e", query, dir)
		} else {
			code, stdout, stderr = runCLI(t, "query", "-e", query, dir)
		}
		if code != 0 {
			t.Errorf("%s: exit %d, want 0 (stderr %q)", mode, code, stderr)
			continue
		}
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) != 1+len(wantRows) {
			t.Errorf("%s: stdout %q, want a header plus %d row(s)", mode, stdout, len(wantRows))
			continue
		}
		cols := review3R3Header(t, lines[0])
		if len(cols) != len(wantCols) {
			t.Errorf("%s: columns %v, want %v", mode, cols, wantCols)
		} else {
			for i := range wantCols {
				if cols[i] != wantCols[i] {
					t.Errorf("%s: column %d = %q, want %q", mode, i, cols[i], wantCols[i])
				}
			}
		}
		for i, want := range wantRows {
			if lines[1+i] != want {
				t.Errorf("%s: row %d = %q, want %q", mode, i, lines[1+i], want)
			}
		}
	}
}

// TestReview3R3CLIProjection pins the review's projection
// reproduction through the CLI: ["0","2"] in the written order,
// ["2","0"] reversed, ["0","3"] for the lit:0 variant, each with its
// own correct distinct labels.
func TestReview3R3CLIProjection(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	labelString := "COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END)"
	labelTuple := "COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END)"
	labelLit := "COUNT(CASE WHEN sev IN ('ERROR,lit:0:INFO') THEN 1 END)"
	labelLitTuple := "COUNT(CASE WHEN sev IN ('ERROR', 'INFO') THEN 1 END)"

	review3R3CheckQuery(t, dir, review3R3OrderA,
		[]string{labelString, labelTuple}, []string{`["0","2"]`})
	review3R3CheckQuery(t, dir, review3R3OrderB,
		[]string{labelTuple, labelString}, []string{`["2","0"]`})
	review3R3CheckQuery(t, dir, review3R3Lit,
		[]string{labelLit, labelLitTuple}, []string{`["0","3"]`})
}

// TestReview3R3CLIHaving pins the review's HAVING reproduction through
// the CLI: exactly one row ["0"], and no rows for the reversed variant.
func TestReview3R3CLIHaving(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	review3R3CheckQuery(t, dir, review3R3Having,
		[]string{"COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END)"}, []string{`["0"]`})
	review3R3CheckQuery(t, dir, review3R3HavingRev,
		[]string{"COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END)"}, nil)
}

// TestReview3R3CLIAssertEmpty pins the false-pass flip: on the HAVING
// variant "assert --require logs --empty" must now exit 1 with the
// completed-mismatch summary (one row, passed false) instead of the
// false-pass exit 0; a genuinely empty result (the reversed variant)
// still exits 0 with passed true.
func TestReview3R3CLIAssertEmpty(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	for _, mode := range []string{"subprocess", "in-process"} {
		var code int
		var stdout, stderr string
		if mode == "subprocess" {
			code, stdout, stderr = runSubprocess(t, "assert", "--require", "logs", "--empty", "-e", review3R3Having, dir)
		} else {
			code, stdout, stderr = runCLI(t, "assert", "--require", "logs", "--empty", "-e", review3R3Having, dir)
		}
		if code != 1 {
			t.Errorf("%s: HAVING variant exit %d, want 1 (completed mismatch; stdout %q stderr %q)", mode, code, stdout, stderr)
		}
		if got := strings.TrimSpace(stdout); got != `{"expect":"empty","rows":"1","passed":false}` {
			t.Errorf("%s: HAVING variant summary %q, want %q", mode, got, `{"expect":"empty","rows":"1","passed":false}`)
		}

		if mode == "subprocess" {
			code, stdout, stderr = runSubprocess(t, "assert", "--require", "logs", "--empty", "-e", review3R3HavingRev, dir)
		} else {
			code, stdout, stderr = runCLI(t, "assert", "--require", "logs", "--empty", "-e", review3R3HavingRev, dir)
		}
		if code != 0 {
			t.Errorf("%s: reversed (genuinely empty) exit %d, want 0 (stdout %q stderr %q)", mode, code, stdout, stderr)
		}
		if got := strings.TrimSpace(stdout); got != `{"expect":"empty","rows":"0","passed":true}` {
			t.Errorf("%s: reversed summary %q, want %q", mode, got, `{"expect":"empty","rows":"0","passed":true}`)
		}
	}
}
