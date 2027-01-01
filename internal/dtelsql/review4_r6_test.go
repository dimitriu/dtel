package dtelsql

// Review 4 (review-codex-4.txt) R6 / doc-18 ISSUE 42: the rendered
// output itself grew quadratically with generated input. On
// testdata/sealed-logs-spans-metrics, with an N-letter alias and N
// copies of the unqualified sev_num (unique to logs) in
//   SELECT sev_num+...+sev_num FROM logs <alias> JOIN spans s
//   ON <alias>.trace_id=s.trace_id AND <alias>.span_id=s.span_id LIMIT 0
// the NDJSON header measured 4,958 bytes at N=64 (SQL 789 B), 18,078 at
// N=128, 68,894 at N=256 and 268,830 at N=512 - each leaf label received
// the entire alias, so the header grew ~4x per doubling.
//
// The fix reconciles R5 and R6: a reference EXPLICITLY qualified in the
// query keeps its qualifier (backtick-quoted per R5 when it needs it);
// a reference that was UNQUALIFIED in the query but resolves uniquely to
// one source renders BARE (no alias expansion - this is what stops the
// quadratic growth, and it round-trips because the reference resolves
// uniquely in the same query context); ambiguous references keep the
// two-source diagnostic. Non-projected arithmetic roots (WHERE, ORDER
// BY) no longer render their label eagerly - error paths render on
// demand - while projected roots still render once for the header.
//
// The growth and bare-rendering tests FAIL on the unfixed tree (the
// header grows quadratically and unqualified leaves carry the alias) and
// pass after the fix; the explicit-qualifier, ambiguity and error-text
// controls pass in both.

import (
	"strings"
	"testing"
)

// review4R6Query builds the review's R6 reproduction: an N-letter alias
// for logs and N copies of the unqualified sev_num (unique to logs).
func review4R6Query(n int) string {
	alias := strings.Repeat("a", n)
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "sev_num"
	}
	return "SELECT " + strings.Join(parts, "+") +
		" FROM logs " + alias + " JOIN spans s ON " +
		alias + ".trace_id=s.trace_id AND " + alias + ".span_id=s.span_id LIMIT 0"
}

// TestReview4R6HeaderGrowthLinear pins that the rendered header grows
// LINEARLY in the SQL size after the fix. On the unfixed tree each leaf
// label carried the whole N-letter alias, so the header grew ~4x per
// doubling (quadratic); the bare rendering makes it ~2x (linear).
func TestReview4R6HeaderGrowthLinear(t *testing.T) {
	sizes := []int{64, 128, 256, 512}
	headerBytes := make([]int, len(sizes))
	sqlBytes := make([]int, len(sizes))
	for i, n := range sizes {
		q := review4R6Query(n)
		sqlBytes[i] = len(q)
		p, err := planQuery(q)
		if err != nil {
			t.Fatalf("planQuery(N=%d): %v", n, err)
		}
		if len(p.columns) != 1 {
			t.Fatalf("N=%d: %d columns, want 1", n, len(p.columns))
		}
		headerBytes[i] = len(p.columns[0])
		t.Logf("N=%d: sql %d B, header label %d B", n, sqlBytes[i], headerBytes[i])
	}
	for i := 1; i < len(sizes); i++ {
		ratio := float64(headerBytes[i]) / float64(headerBytes[i-1])
		if ratio > 3.0 {
			t.Errorf("header growth N=%d -> N=%d: %d B -> %d B (x%.2f): quadratic, want linear (<= 3x per doubling)",
				sizes[i-1], sizes[i], headerBytes[i-1], headerBytes[i], ratio)
		}
	}
	// Absolute ceiling at the largest width: linear rendering of 512
	// bare sev_num leaves is a few KB, not the ~269 KB the quadratic
	// alias expansion produced.
	if last := headerBytes[len(headerBytes)-1]; last > 64<<10 {
		t.Errorf("N=%d header label = %d B, want under 64 KiB (linear)", sizes[len(sizes)-1], last)
	}
}

// TestReview4R6UnqualifiedRendersBare pins the R6 bare rendering: an
// unqualified reference that resolves uniquely to one source renders
// WITHOUT the alias in a join label. On the unfixed tree the leaf
// carried the whole alias.
func TestReview4R6UnqualifiedRendersBare(t *testing.T) {
	join := " FROM logs longalias JOIN spans s ON longalias.trace_id=s.trace_id AND longalias.span_id=s.span_id"
	// Unqualified sev_num (unique to logs) in an arithmetic projection.
	p, err := planQuery("SELECT sev_num + 1" + join)
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if len(p.columns) != 1 || p.columns[0] != "(sev_num + 1)" {
		t.Errorf("unqualified unique leaf label = %q, want %q (bare, no alias expansion)", p.columns, "(sev_num + 1)")
	}
	// The same bare rendering inside a conditional-count predicate.
	p, err = planQuery("SELECT COUNT(CASE WHEN sev_num > 1 THEN 1 END)" + join)
	if err != nil {
		t.Fatalf("planQuery predicate: %v", err)
	}
	wantPred := "COUNT(CASE WHEN sev_num > 1 THEN 1 END)"
	if len(p.columns) != 1 || p.columns[0] != wantPred {
		t.Errorf("unqualified predicate label = %q, want %q", p.columns, wantPred)
	}
}

// TestReview4R6ExplicitQualifierPreserved pins the other half of the
// reconciliation: a reference EXPLICITLY qualified in the query keeps
// its qualifier, backtick-quoted per R5 when the alias needs it. These
// pass on the unfixed tree for plain aliases and pin the R5 quoting for
// the quote-needing alias.
func TestReview4R6ExplicitQualifierPreserved(t *testing.T) {
	join := " FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id"
	// Plain explicit qualifier stays qualified (byte-identical to R7).
	p, err := planQuery("SELECT s.row_order + 1" + join)
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if len(p.columns) != 1 || p.columns[0] != "(s.row_order + 1)" {
		t.Errorf("explicit qualifier label = %q, want %q", p.columns, "(s.row_order + 1)")
	}
	// A quote-needing alias keeps its qualifier AND gains the backticks
	// (R5): the displayed label must reparse to the same reference.
	qjoin := " FROM logs l JOIN spans `1 - l` ON l.trace_id=`1 - l`.trace_id AND l.span_id=`1 - l`.span_id"
	p, err = planQuery("SELECT `1 - l`.row_order + 1" + qjoin)
	if err != nil {
		t.Fatalf("planQuery quoted alias: %v", err)
	}
	wantQuoted := "(`1 - l`.row_order + 1)"
	if len(p.columns) != 1 || p.columns[0] != wantQuoted {
		t.Errorf("quoted-alias qualifier label = %q, want %q", p.columns, wantQuoted)
	}
}

// TestReview4R6AmbiguousStillDiagnosed is the control: an unqualified
// reference that matches BOTH sources keeps the two-source ambiguity
// diagnostic (unchanged by the bare-rendering fix).
func TestReview4R6AmbiguousStillDiagnosed(t *testing.T) {
	// row_order exists in BOTH logs and spans, so the unqualified
	// reference is ambiguous in a join.
	join := " FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id"
	_, err := planQuery("SELECT row_order + 1" + join)
	if err == nil {
		t.Fatalf("ambiguous unqualified row_order: planQuery succeeded, want an ambiguity error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "ambiguous") || !strings.Contains(msg, "l.row_order") || !strings.Contains(msg, "s.row_order") {
		t.Errorf("ambiguity error = %q, want it to name both sources (l.row_order or s.row_order)", msg)
	}
}

// TestReview4R6LazyNonProjectedRoots pins that non-projected arithmetic
// roots (WHERE, ORDER BY) no longer render their label eagerly, while a
// projected root still renders once for the header - and that error
// paths still render the full expression on demand. The laziness
// assertions FAIL on the unfixed tree (every root rendered eagerly);
// the error-text control passes in both.
func TestReview4R6LazyNonProjectedRoots(t *testing.T) {
	// WHERE-only arithmetic: the single registered root is the WHERE
	// tree; its stored label must stay empty (rendered on demand only).
	p, err := planQuery("SELECT row_order FROM logs WHERE row_order + 1 > 1")
	if err != nil {
		t.Fatalf("planQuery WHERE: %v", err)
	}
	if len(p.numRoots) != 1 {
		t.Fatalf("WHERE query: %d numRoots, want 1", len(p.numRoots))
	}
	if p.numRoots[0].label != "" {
		t.Errorf("WHERE root rendered its label eagerly: %q, want empty (lazy)", p.numRoots[0].label)
	}

	// ORDER BY-only arithmetic: same laziness.
	p, err = planQuery("SELECT row_order FROM logs ORDER BY row_order + 1")
	if err != nil {
		t.Fatalf("planQuery ORDER BY: %v", err)
	}
	if len(p.numRoots) != 1 {
		t.Fatalf("ORDER BY query: %d numRoots, want 1", len(p.numRoots))
	}
	if p.numRoots[0].label != "" {
		t.Errorf("ORDER BY root rendered its label eagerly: %q, want empty (lazy)", p.numRoots[0].label)
	}

	// Projected arithmetic: the root label IS rendered (the header).
	p, err = planQuery("SELECT row_order + 1 FROM logs")
	if err != nil {
		t.Fatalf("planQuery projection: %v", err)
	}
	if len(p.numRoots) != 1 || p.numRoots[0].label != "(row_order + 1)" {
		t.Errorf("projected root label = %q, want %q (rendered for the header)",
			p.numRoots[0].label, "(row_order + 1)")
	}

	// Behavior control: a division-by-zero in a WHERE arithmetic still
	// renders the full expression on demand in the error text.
	db := openFixture(t)
	directErr, preparedErr := exprQueryErrBothPaths(t, db,
		"SELECT row_order FROM logs WHERE 1 / (row_order - 2) > 0")
	for _, err := range []error{directErr, preparedErr} {
		if err == nil || !strings.Contains(err.Error(), "(1 / (row_order - 2))") {
			t.Errorf("WHERE division error = %v, want it to render (1 / (row_order - 2)) on demand", err)
		}
	}
}
