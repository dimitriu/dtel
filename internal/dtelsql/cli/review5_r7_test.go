package sqlcli

// Review 5 (review-codex-5.txt) R7 / doc-18 ISSUE 55 CLI header pins:
// interned conditional-count counters reused the FIRST occurrence's
// label, so on testdata/sealed-logs-spans-metrics both headers of
//
//   SELECT COUNT(CASE WHEN l.sev='ERROR' THEN 1 END),
//          COUNT(CASE WHEN sev='ERROR' THEN 1 END)
//   FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id
//
// contained l.sev, and reversing the projections made both bare; with a
// lowercase alias of N bytes, one qualified count followed by N-1 bare
// counts and LIMIT 0, the CLI header grew quadratically (the review
// measured 7,576 / 23,320 / 79,384 / 289,816 stdout header bytes at
// N = 64 / 128 / 256 / 512). The driver fix builds each occurrence's
// label from its own predicate occurrence; these pins check the actual
// CLI header line, in subprocess (built binary) and in-process modes.
//
// Every behavior test here fails on the unfixed driver (order-dependent
// headers, quadratic growth) and passes after the fix; expectations are
// independent constants, not cross-path equality.

import (
	"strings"
	"testing"
)

// review5R7CLIJoin is the review's FROM clause on the sealed fixture.
const review5R7CLIJoin = " FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id"

// review5R7CLIRun runs the query through the CLI in both modes and
// returns the two stdout strings.
func review5R7CLIRun(t *testing.T, q string) (subprocessOut, inProcessOut string) {
	t.Helper()
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, out, err := runSubprocess(t, "query", "-e", q, dir)
	if code != 0 {
		t.Fatalf("subprocess: exit %d, want 0 (stderr %q)", code, err)
	}
	code2, out2, err2 := runCLI(t, "query", "-e", q, dir)
	if code2 != 0 {
		t.Fatalf("in-process: exit %d, want 0 (stderr %q)", code2, err2)
	}
	return out, out2
}

// TestReview5R7CLIHeaderBothOrders pins the review's exact
// reproduction through the CLI header line in BOTH projection orders:
// each occurrence keeps its own label and both values are 2. On the
// unfixed driver the first occurrence's label won for both headers in
// either order.
func TestReview5R7CLIHeaderBothOrders(t *testing.T) {
	qualified := "COUNT(CASE WHEN l.sev = 'ERROR' THEN 1 END)"
	bare := "COUNT(CASE WHEN sev = 'ERROR' THEN 1 END)"
	orders := []struct {
		name       string
		q          string
		wantHeader string
	}{
		{
			name: "qualified-first",
			q: "SELECT COUNT(CASE WHEN l.sev='ERROR' THEN 1 END)," +
				" COUNT(CASE WHEN sev='ERROR' THEN 1 END)" + review5R7CLIJoin,
			wantHeader: `{"columns":["` + qualified + `","` + bare + `"],"types":["BIGINT","BIGINT"]}`,
		},
		{
			name: "bare-first",
			q: "SELECT COUNT(CASE WHEN sev='ERROR' THEN 1 END)," +
				" COUNT(CASE WHEN l.sev='ERROR' THEN 1 END)" + review5R7CLIJoin,
			wantHeader: `{"columns":["` + bare + `","` + qualified + `"],"types":["BIGINT","BIGINT"]}`,
		},
	}
	for _, o := range orders {
		t.Run(o.name, func(t *testing.T) {
			subOut, inOut := review5R7CLIRun(t, o.q)
			for mode, out := range map[string]string{"subprocess": subOut, "in-process": inOut} {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				if len(lines) != 2 || lines[0] != o.wantHeader || lines[1] != `["2","2"]` {
					t.Errorf("%s: stdout %q, want header %q and row [\"2\",\"2\"]", mode, out, o.wantHeader)
				}
			}
		})
	}
}

// review5R7CLIGrowthQuery builds the review's CLI header-growth shape:
// a lowercase alias of n bytes, ONE qualified count followed by n-1
// bare counts (one shared counter state) and LIMIT 0, so stdout is the
// header line only.
func review5R7CLIGrowthQuery(n int) string {
	alias := strings.Repeat("a", n)
	parts := make([]string, 0, n)
	parts = append(parts, "COUNT(CASE WHEN "+alias+".sev='ERROR' THEN 1 END)")
	for i := 0; i < n-1; i++ {
		parts = append(parts, "COUNT(CASE WHEN sev='ERROR' THEN 1 END)")
	}
	return "SELECT " + strings.Join(parts, ",") +
		" FROM logs " + alias + " JOIN spans s ON " +
		alias + ".trace_id=s.trace_id AND " + alias + ".span_id=s.span_id LIMIT 0"
}

// TestReview5R7CLIHeaderGrowthLinear pins linear CLI header growth for
// the long-alias shape: only the one qualified occurrence carries the
// n-byte alias. On the unfixed driver every header reused the first
// (qualified) label and the header grew ~4x per doubling (quadratic).
func TestReview5R7CLIHeaderGrowthLinear(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	bare := "COUNT(CASE WHEN sev = 'ERROR' THEN 1 END)"
	sizes := []int{64, 128, 256}
	headerBytes := make([]int, len(sizes))
	for i, n := range sizes {
		q := review5R7CLIGrowthQuery(n)
		code, out, err := runCLI(t, "query", "-e", q, dir)
		if code != 0 {
			t.Fatalf("N=%d: exit %d, want 0 (stderr %q)", n, code, err)
		}
		// LIMIT 0: stdout is exactly the one header line.
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 1 {
			t.Fatalf("N=%d: %d stdout lines, want exactly the header line", n, len(lines))
		}
		header := lines[0]
		// Per-occurrence labels inside the CLI header: the qualified
		// occurrence carries the alias, a bare occurrence renders bare
		// (on the unfixed driver NO bare label appeared at all).
		alias := strings.Repeat("a", n)
		if !strings.Contains(header, "COUNT(CASE WHEN "+alias+".sev = 'ERROR' THEN 1 END)") {
			t.Errorf("N=%d: header lacks the qualified occurrence's own label (first 120 bytes: %.120q)", n, header)
		}
		if !strings.Contains(header, `"`+bare+`"`) {
			t.Errorf("N=%d: header lacks a bare occurrence's own label %q", n, bare)
		}
		headerBytes[i] = len(header)
		t.Logf("N=%d: sql %d B, CLI header line %d B", n, len(q), headerBytes[i])
	}
	for i := 1; i < len(sizes); i++ {
		ratio := float64(headerBytes[i]) / float64(headerBytes[i-1])
		if ratio > 3.0 {
			t.Errorf("CLI header growth N=%d -> N=%d: %d B -> %d B (x%.2f): quadratic, want linear (<= 3x per doubling)",
				sizes[i-1], sizes[i], headerBytes[i-1], headerBytes[i], ratio)
		}
	}
}
