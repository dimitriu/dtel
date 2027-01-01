package sqlcli

// Review 3 (review-codex-3.txt) R7 / doc-18 ISSUE 30 CLI pins: the
// computed value was right while its explanation was wrong. On
// testdata/sealed-logs-spans-metrics the unfixed driver displayed the
// SAME header for "(sev = 'ERROR' OR sev = 'INFO') AND row_order = 2"
// and "sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2)" while
// counting 1 and 3, named only logs line 3 for a join division whose
// divisor came from spans line 2 (and dropped the s. qualifier),
// failed a grouped division without identifying the group, and
// reported the wrong clause for an invalid conditional count (WHERE
// for the SELECT list, HAVING for ORDER BY).
//
// Required behavior pinned here (subprocess against the built binary
// and in-process through the adapter, like the review3_r3 CLI pins):
//   - the two review predicates produce DIFFERENT precedence-
//     preserving headers and still count 1 and 3
//     (TestReview3R7CLIPrecedenceHeaders);
//   - the join division-by-zero names BOTH partners' file, line and
//     alias and keeps the s. qualifier (TestReview3R7CLIJoinDivZero);
//   - the grouped division names the first-seen group ordinal
//     (TestReview3R7CLIGroupOrdinal);
//   - the invalid conditional count reports its actual containing
//     clause (TestReview3R7CLIClauseAttribution);
//   - the single-table control keeps its exact pre-fix stderr
//     (positive control, passes before and after).
//
// Every negative test in this file fails on the unfixed driver and
// passes after the fix; the controls pass in both.

import (
	"strings"
	"testing"
)

// TestReview3R7CLIPrecedenceHeaders pins the review's label
// reproduction through the CLI: the two predicates must display
// DIFFERENT headers that reflect their different meaning, and still
// count 1 and 3.
func TestReview3R7CLIPrecedenceHeaders(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	queryA := "SELECT COUNT(CASE WHEN (sev = 'ERROR' OR sev = 'INFO') AND row_order = 2 THEN 1 END) FROM logs"
	queryB := "SELECT COUNT(CASE WHEN sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2) THEN 1 END) FROM logs"
	wantHeaderA := `{"columns":["COUNT(CASE WHEN (sev = 'ERROR' OR sev = 'INFO') AND row_order = 2 THEN 1 END)"],"types":["BIGINT"]}`
	wantHeaderB := `{"columns":["COUNT(CASE WHEN sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2) THEN 1 END)"],"types":["BIGINT"]}`

	for _, mode := range []string{"subprocess", "in-process"} {
		var codeA, codeB int
		var outA, outB, errA, errB string
		if mode == "subprocess" {
			codeA, outA, errA = runSubprocess(t, "query", "-e", queryA, dir)
			codeB, outB, errB = runSubprocess(t, "query", "-e", queryB, dir)
		} else {
			codeA, outA, errA = runCLI(t, "query", "-e", queryA, dir)
			codeB, outB, errB = runCLI(t, "query", "-e", queryB, dir)
		}
		if codeA != 0 || codeB != 0 {
			t.Fatalf("%s: exits %d/%d, want 0/0 (stderr %q / %q)", mode, codeA, codeB, errA, errB)
		}
		linesA := strings.Split(strings.TrimSpace(outA), "\n")
		linesB := strings.Split(strings.TrimSpace(outB), "\n")
		if len(linesA) != 2 || linesA[0] != wantHeaderA || linesA[1] != `["1"]` {
			t.Errorf("%s: predicate A stdout %q, want header %q and row [\"1\"]", mode, outA, wantHeaderA)
		}
		if len(linesB) != 2 || linesB[0] != wantHeaderB || linesB[1] != `["3"]` {
			t.Errorf("%s: predicate B stdout %q, want header %q and row [\"3\"]", mode, outB, wantHeaderB)
		}
		if len(linesA) > 0 && len(linesB) > 0 && linesA[0] == linesB[0] {
			t.Errorf("%s: both headers are %q; the two predicates must display differently", mode, linesA[0])
		}
	}
}

// TestReview3R7CLIJoinDivZero pins the review's join reproduction (a)
// through the CLI: exit 2, and the error names BOTH partners' file,
// line and alias (the divisor came from spans line 2) with the
// expression's s. qualifier kept.
func TestReview3R7CLIJoinDivZero(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	query := "SELECT 1 / (s.row_order - 2) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	for _, mode := range []string{"subprocess", "in-process"} {
		var code int
		var stdout, stderr string
		if mode == "subprocess" {
			code, stdout, stderr = runSubprocess(t, "query", "-e", query, dir)
		} else {
			code, stdout, stderr = runCLI(t, "query", "-e", query, dir)
		}
		if code != 2 {
			t.Errorf("%s: exit %d, want 2 (stdout %q stderr %q)", mode, code, stdout, stderr)
		}
		for _, want := range []string{
			`logs.ndjson.zst: line 3 (source "l")`,
			`spans.ndjson.zst: line 2 (source "s")`,
			"(1 / (s.row_order - 2))",
			"division by zero",
		} {
			if !strings.Contains(stderr, want) {
				t.Errorf("%s: stderr %q lacks %q", mode, stderr, want)
			}
		}
		if !strings.Contains(stdout, `{"columns":["(1 / (s.row_order - 2))"]`) {
			t.Errorf("%s: stdout %q lacks the qualified computed-column header", mode, stdout)
		}
		if strings.Contains(stderr, "(1 / (row_order - 2))") {
			t.Errorf("%s: stderr %q lost the s. qualifier", mode, stderr)
		}
	}
}

// TestReview3R7CLIGroupOrdinal pins the review's grouped reproduction
// (b) through the CLI: exit 2 and the error identifies the failing
// group by its first-seen ordinal (group 2 = INFO, one log, so
// COUNT(*)-1 is zero).
func TestReview3R7CLIGroupOrdinal(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	query := "SELECT sev, 1 / (COUNT(*)-1) FROM logs GROUP BY sev"
	for _, mode := range []string{"subprocess", "in-process"} {
		var code int
		var stdout, stderr string
		if mode == "subprocess" {
			code, stdout, stderr = runSubprocess(t, "query", "-e", query, dir)
		} else {
			code, stdout, stderr = runCLI(t, "query", "-e", query, dir)
		}
		if code != 2 {
			t.Errorf("%s: exit %d, want 2 (stdout %q stderr %q)", mode, code, stdout, stderr)
		}
		want := `dtel-sql: dtelsql: group 2 (first-seen order): dtelsql: division by zero in arithmetic expression (1 / (COUNT(*) - 1)) (a zero divisor of either sign is an error, not NULL and not infinity)`
		if strings.TrimSpace(stderr) != want {
			t.Errorf("%s: stderr = %q, want exactly %q", mode, strings.TrimSpace(stderr), want)
		}
		// The first group (ERROR, count 2) still emits its row.
		if !strings.Contains(stdout, `["ERROR",1]`) {
			t.Errorf("%s: stdout %q lacks the first group's row [\"ERROR\",1]", mode, stdout)
		}
	}
}

// TestReview3R7CLIClauseAttribution pins the review's clause
// reproduction through the CLI: the invalid conditional count
// COUNT(CASE WHEN sev THEN 1 END) must report the clause it was
// written in.
func TestReview3R7CLIClauseAttribution(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	cases := []struct {
		name    string
		query   string
		want    string
		notWant string
	}{
		{"SELECT list", "SELECT COUNT(CASE WHEN sev THEN 1 END) FROM logs",
			"expression *sqlparser.ColName in the SELECT list", "in WHERE"},
		{"ORDER BY after HAVING", "SELECT COUNT(*) FROM logs HAVING COUNT(*) > 0 ORDER BY COUNT(CASE WHEN sev THEN 1 END)",
			"expression *sqlparser.ColName in ORDER BY", "in HAVING"},
		{"WHERE control", "SELECT row_order FROM logs WHERE COUNT(CASE WHEN sev THEN 1 END)",
			"functions or aggregates in WHERE", ""},
		{"HAVING control", "SELECT COUNT(*) FROM logs HAVING COUNT(CASE WHEN sev THEN 1 END) > 0",
			"expression *sqlparser.ColName in HAVING", ""},
	}
	for _, tc := range cases {
		for _, mode := range []string{"subprocess", "in-process"} {
			var code int
			var stdout, stderr string
			if mode == "subprocess" {
				code, stdout, stderr = runSubprocess(t, "query", "-e", tc.query, dir)
			} else {
				code, stdout, stderr = runCLI(t, "query", "-e", tc.query, dir)
			}
			if code != 2 {
				t.Errorf("%s/%s: exit %d, want 2 (stdout %q stderr %q)", tc.name, mode, code, stdout, stderr)
				continue
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("%s/%s: stderr %q lacks %q", tc.name, mode, stderr, tc.want)
			}
			if tc.notWant != "" && strings.Contains(stderr, tc.notWant) {
				t.Errorf("%s/%s: stderr %q must not contain %q", tc.name, mode, stderr, tc.notWant)
			}
		}
	}
}

// TestReview3R7CLISingleTableControl is the positive control: the
// single-table division-by-zero stderr stays byte-identical to the
// pre-fix text (the fix must not change single-source error shapes).
func TestReview3R7CLISingleTableControl(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	query := "SELECT 1 / (row_order - 2) FROM logs"
	want := `dtel-sql: dtelsql: scan logs.ndjson.zst: line 2: dtelsql: division by zero in arithmetic expression (1 / (row_order - 2)) (a zero divisor of either sign is an error, not NULL and not infinity)`
	for _, mode := range []string{"subprocess", "in-process"} {
		var code int
		var stdout, stderr string
		if mode == "subprocess" {
			code, stdout, stderr = runSubprocess(t, "query", "-e", query, dir)
		} else {
			code, stdout, stderr = runCLI(t, "query", "-e", query, dir)
		}
		if code != 2 {
			t.Errorf("%s: exit %d, want 2 (stdout %q stderr %q)", mode, code, stdout, stderr)
		}
		if strings.TrimSpace(stderr) != want {
			t.Errorf("%s: stderr = %q, want exactly %q", mode, strings.TrimSpace(stderr), want)
		}
	}
}
