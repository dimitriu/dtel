package dtelsql

// Review 5 R6 white-box pins for the plan-scoped labelIdent
// memoization. This file is deliberately SEPARATE from
// review5_r6_test.go: it references the new compiler field
// (compiler.identLabels) and method (compiler.labelIdent), so it cannot
// compile on the unfixed tree - exactly the convention of
// review3_r7_whitebox_test.go for failEval. The behavior evidence that
// fails on the unfixed tree (heap reclamation) lives in
// review5_r6_test.go and uses only old-tree identifiers.

import (
	"testing"

	"vitess.io/vitess/go/vt/sqlparser"
)

// review5R6Compile compiles one query white-box through the same path
// planQuery uses (a fresh compiler over the parsed AST) and returns the
// compiler so the test can inspect its plan-scoped state. The
// source-token guards of planQuery are orthogonal to label scoping and
// are not repeated here.
func review5R6Compile(t *testing.T, q string) (*compiler, *plan) {
	t.Helper()
	stmt, err := sqlParser().Parse(q)
	if err != nil {
		t.Fatalf("parse(%q): %v", q, err)
	}
	sel, ok := stmt.(*sqlparser.Select)
	if !ok {
		t.Fatalf("parse(%q): not a SELECT", q)
	}
	c := &compiler{}
	p, err := c.compileSelect(sel)
	if err != nil {
		t.Fatalf("compileSelect(%q): %v", q, err)
	}
	return c, p
}

// TestReview5R6LabelCachePlanScoped pins the R6 scope white-box: the
// memoization map lives on ONE compiler (one plan compilation), holds
// at most one entry per source (at most two per plan), and no state is
// shared between compilations - where the old code had a process-wide
// sync.Map that never evicted.
func TestReview5R6LabelCachePlanScoped(t *testing.T) {
	join := " FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id"

	// A fresh compiler starts with NO label state: nothing process-wide
	// exists to inherit (the old tree's package-level cache is gone).
	c0 := &compiler{}
	if c0.identLabels != nil {
		t.Fatalf("fresh compiler carries identLabels %v, want nil (no process-wide label state)", c0.identLabels)
	}

	// A join projection that qualifies BOTH sources memoizes exactly
	// the two visible source names - at most two sources per plan.
	c1, p1 := review5R6Compile(t,
		"SELECT COUNT(CASE WHEN l.sev='ERROR' AND s.status='OK' THEN 1 END)"+join)
	if len(p1.columns) != 1 {
		t.Fatalf("columns = %q, want 1", p1.columns)
	}
	if len(c1.identLabels) != 2 {
		t.Errorf("identLabels has %d entries (%v), want exactly 2 (one per source)", len(c1.identLabels), c1.identLabels)
	}
	for _, name := range []string{"l", "s"} {
		got, ok := c1.identLabels[name]
		if !ok {
			t.Errorf("identLabels lacks source name %q: %v", name, c1.identLabels)
			continue
		}
		if want := computeLabelIdent(name); got != want {
			t.Errorf("identLabels[%q] = %q, want the probed rendering %q", name, got, want)
		}
	}

	// A second compilation of the SAME query gets its OWN map: no entry
	// is shared across plans (the old process-wide cache shared every
	// entry). Writing into one compiler's map must not appear in the
	// other's.
	c2, _ := review5R6Compile(t,
		"SELECT COUNT(CASE WHEN l.sev='ERROR' AND s.status='OK' THEN 1 END)"+join)
	if len(c2.identLabels) != 2 {
		t.Fatalf("second compiler identLabels = %v, want its own 2 entries", c2.identLabels)
	}
	c1.identLabels["sentinel"] = "x"
	if _, ok := c2.identLabels["sentinel"]; ok {
		t.Errorf("label memoization leaked across compilations: c2 sees c1's sentinel entry")
	}

	// A single-source query that never renders a qualified label needs
	// no memo entries at all.
	c3, _ := review5R6Compile(t, "SELECT row_order FROM logs")
	if len(c3.identLabels) != 0 {
		t.Errorf("single-source scan memoized %v, want no entries (no qualified label rendered)", c3.identLabels)
	}

	// The long-form lookup renders its explicit source through the same
	// plan-scoped memo, even with one source.
	c4, p4 := review5R6Compile(t, "SELECT attr(logs.attr,'x') FROM logs")
	if len(p4.columns) != 1 || p4.columns[0] != "attr(logs.attr,'x')" {
		t.Errorf("long-form lookup label = %q, want %q", p4.columns, "attr(logs.attr,'x')")
	}
	if got := c4.identLabels["logs"]; got != "logs" {
		t.Errorf("identLabels[logs] = %q, want %q", got, "logs")
	}
}

// TestReview5R6LabelIdentMethodPins pins the compiler-method behavior
// directly: repeats within one plan are served from the map (the entry
// is written on first use), the rendering is byte-identical to the
// uncached computeLabelIdent probe, and quoting needs are unchanged.
func TestReview5R6LabelIdentMethodPins(t *testing.T) {
	c := &compiler{}
	for _, name := range []string{"l", "select", "1 - l", "a`b", ""} {
		want := computeLabelIdent(name)
		if got := c.labelIdent(name); got != want {
			t.Errorf("labelIdent(%q) = %q, want %q (uncached probe)", name, got, want)
		}
		if got := c.identLabels[name]; got != want {
			t.Errorf("identLabels[%q] = %q after first use, want the memoized %q", name, got, want)
		}
		// Second call: served from the map, same bytes.
		if got := c.labelIdent(name); got != want {
			t.Errorf("labelIdent(%q) repeat = %q, want %q", name, got, want)
		}
	}
	if len(c.identLabels) != 5 {
		t.Errorf("identLabels has %d entries, want 5 distinct names", len(c.identLabels))
	}
	// A quote-needing alias keeps its backticks through the public path
	// in a computed-column label (plain projected headers stay bare by
	// design; review4_r5_test.go covers the full reparse round trip).
	_, p := review5R6Compile(t, "SELECT `1 - l`.row_order + 1 FROM logs l JOIN spans `1 - l` ON l.trace_id=`1 - l`.trace_id AND l.span_id=`1 - l`.span_id")
	want := "(`1 - l`.row_order + 1)"
	if len(p.columns) != 1 || p.columns[0] != want {
		t.Errorf("columns = %q, want [%q] (quoted alias keeps backticks)", p.columns, want)
	}
}
