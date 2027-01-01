package dtelsql

// Review 5 (review-codex-5.txt) R7 / doc-18 ISSUE 55: interned
// conditional-count counters reused the FIRST occurrence's label. On
// testdata/sealed-logs-spans-metrics:
//
//   SELECT COUNT(CASE WHEN l.sev='ERROR' THEN 1 END),
//          COUNT(CASE WHEN sev='ERROR' THEN 1 END)
//   FROM logs l JOIN spans s
//     ON l.trace_id=s.trace_id AND l.span_id=s.span_id
//
// both values are correctly 2 and both occurrences share ONE counter
// state (equal predicates intern by structural identity), but the old
// compileCountWhen built the current occurrence's label only on the
// slot-miss path and returned the stored spec.label on a hit - so both
// headers contained l.sev, and reversing the two projections made both
// headers bare. With a lowercase alias of N bytes, one qualified count
// followed by N-1 bare counts and LIMIT 0, the rendered header grew
// quadratically (the review measured CLI stdout headers of 7,576 /
// 23,320 / 79,384 / 289,816 bytes at N = 64 / 128 / 256 / 512).
//
// The fix builds every occurrence's aggRef.label and def.name from its
// OWN predicate occurrence BEFORE the slot lookup and returns the
// current metadata with the shared slot on a hit. State sharing, the
// interning identity (no labels in aggIdent) and the shared spec's
// canonical first-occurrence label (used by runtime error messages)
// are unchanged; the ordinary-aggregate bare-label legacy exception
// (agg.go compileAggregate, ISSUE 46 scope) is intentionally untouched
// and pinned here as a control.
//
// This file uses only identifiers that exist on the UNFIXED tree too,
// so it compiles there and the behavior tests FAIL on it (order-
// dependent labels, quadratic header growth); the controls pass in
// both. Expected labels and values are independent constants - never
// direct-vs-prepared equality, which both paths previously shared the
// bug under.

import (
	"database/sql"
	"strings"
	"testing"
)

// review5R7Join is the review's FROM clause on the sealed fixture.
const review5R7Join = " FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id"

// review5R7QualifiedLabel and review5R7BareLabel are the independent
// expected headers of the two predicate occurrences (the label renderer
// writes spaces around the comparison operator).
const review5R7QualifiedLabel = "COUNT(CASE WHEN l.sev = 'ERROR' THEN 1 END)"
const review5R7BareLabel = "COUNT(CASE WHEN sev = 'ERROR' THEN 1 END)"

// review5R7RunBothPaths runs one query on the direct AND the prepared
// path and returns both results separately, so every expectation below
// is asserted independently on each path (the pre-fix bug lived in the
// shared plan compilation both paths use, so path equality alone could
// not catch it).
func review5R7RunBothPaths(t *testing.T, db *sql.DB, q string) (directCols []string, directRows [][]any, prepCols []string, prepRows [][]any) {
	t.Helper()
	directCols, directRows = queryAll(t, db, q)
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare(%q): %v", q, err)
	}
	defer st.Close()
	rows, err := st.Query()
	if err != nil {
		t.Fatalf("stmt.Query(%q): %v", q, err)
	}
	defer rows.Close()
	prepCols, err = rows.Columns()
	if err != nil {
		t.Fatalf("prepared Columns: %v", err)
	}
	for rows.Next() {
		vals := make([]any, len(prepCols))
		dest := make([]any, len(prepCols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("prepared Scan: %v", err)
		}
		prepRows = append(prepRows, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("prepared Rows.Err: %v", err)
	}
	return directCols, directRows, prepCols, prepRows
}

// review5R7Expect asserts one path's exact columns and rows against
// independent expectations.
func review5R7Expect(t *testing.T, path string, cols []string, rows [][]any, wantCols []string, wantRows [][]any) {
	t.Helper()
	if strings.Join(cols, "|") != strings.Join(wantCols, "|") {
		t.Errorf("%s: columns = %q, want %q", path, cols, wantCols)
	}
	if len(rows) != len(wantRows) {
		t.Errorf("%s: %d rows %v, want %d rows %v", path, len(rows), rows, len(wantRows), wantRows)
		return
	}
	for i := range rows {
		if len(rows[i]) != len(wantRows[i]) {
			t.Errorf("%s: row %d = %v, want %v", path, i, rows[i], wantRows[i])
			continue
		}
		for j := range rows[i] {
			if rows[i][j] != wantRows[i][j] {
				t.Errorf("%s: row %d col %d = %v, want %v", path, i, j, rows[i][j], wantRows[i][j])
			}
		}
	}
}

// TestReview5R7QualifiedBareBothOrders pins the review's exact
// reproduction in BOTH projection orders, on the direct AND prepared
// paths, with independent expected labels and values: each occurrence
// keeps its own header (qualified stays qualified, bare stays bare)
// while both read ONE shared counter state. On the unfixed tree the
// first occurrence's label won for both headers in either order, so
// every order assertion here fails there.
func TestReview5R7QualifiedBareBothOrders(t *testing.T) {
	db := openFixture(t)
	orders := []struct {
		name      string
		q         string
		wantCols  []string
		wantFirst string // the first occurrence's own label
	}{
		{
			name: "qualified-first",
			q: "SELECT COUNT(CASE WHEN l.sev='ERROR' THEN 1 END)," +
				" COUNT(CASE WHEN sev='ERROR' THEN 1 END)" + review5R7Join,
			wantCols:  []string{review5R7QualifiedLabel, review5R7BareLabel},
			wantFirst: review5R7QualifiedLabel,
		},
		{
			name: "bare-first",
			q: "SELECT COUNT(CASE WHEN sev='ERROR' THEN 1 END)," +
				" COUNT(CASE WHEN l.sev='ERROR' THEN 1 END)" + review5R7Join,
			wantCols:  []string{review5R7BareLabel, review5R7QualifiedLabel},
			wantFirst: review5R7BareLabel,
		},
	}
	for _, o := range orders {
		t.Run(o.name, func(t *testing.T) {
			// Both paths, independent expectations: the join yields two
			// pairs and both predicates count the same two ERROR logs.
			dCols, dRows, pCols, pRows := review5R7RunBothPaths(t, db, o.q)
			wantRows := [][]any{{int64(2), int64(2)}}
			review5R7Expect(t, "direct", dCols, dRows, o.wantCols, wantRows)
			review5R7Expect(t, "prepared", pCols, pRows, o.wantCols, wantRows)

			// White-box: exact p.columns, per-occurrence proj.label and
			// proj.def.name, ONE shared slot and ONE shared state.
			p, err := planQuery(o.q)
			if err != nil {
				t.Fatalf("planQuery: %v", err)
			}
			if strings.Join(p.columns, "|") != strings.Join(o.wantCols, "|") {
				t.Errorf("p.columns = %q, want %q", p.columns, o.wantCols)
			}
			if len(p.proj) != 2 {
				t.Fatalf("len(p.proj) = %d, want 2", len(p.proj))
			}
			for i, want := range o.wantCols {
				if p.proj[i].label != want {
					t.Errorf("p.proj[%d].label = %q, want %q", i, p.proj[i].label, want)
				}
				if p.proj[i].def.name != want {
					t.Errorf("p.proj[%d].def.name = %q, want %q", i, p.proj[i].def.name, want)
				}
			}
			if p.proj[0].slot != p.proj[1].slot {
				t.Errorf("slots = %d and %d, want ONE shared slot (equal predicates still intern)",
					p.proj[0].slot, p.proj[1].slot)
			}
			if p.group == nil || len(p.group.aggs) != 1 {
				t.Errorf("agg states = %v, want exactly 1 shared conditional-count state",
					p.group)
			} else {
				// Control: the shared spec keeps its canonical
				// FIRST-occurrence label for runtime error messages; it
				// is never mutated to match a later occurrence (R7
				// scope). This holds on both trees.
				if p.group.aggs[0].label != o.wantFirst {
					t.Errorf("shared spec label = %q, want the first occurrence's canonical %q",
						p.group.aggs[0].label, o.wantFirst)
				}
			}
		})
	}
}

// TestReview5R7ArithmeticOfRepeatedCounts pins the same per-occurrence
// labeling inside an arithmetic projection over the repeated counts:
// the two leaves share one counter slot (read twice, so the sum is
// 2+2=4 on the fixture) but render their own occurrence's label in the
// computed-column header, in both operand orders. On the unfixed tree
// both leaves rendered the first operand's label.
func TestReview5R7ArithmeticOfRepeatedCounts(t *testing.T) {
	db := openFixture(t)
	orders := []struct {
		name     string
		q        string
		wantCols []string
	}{
		{
			name: "qualified-first",
			q: "SELECT COUNT(CASE WHEN l.sev='ERROR' THEN 1 END) +" +
				" COUNT(CASE WHEN sev='ERROR' THEN 1 END)" + review5R7Join,
			wantCols: []string{"(" + review5R7QualifiedLabel + " + " + review5R7BareLabel + ")"},
		},
		{
			name: "bare-first",
			q: "SELECT COUNT(CASE WHEN sev='ERROR' THEN 1 END) +" +
				" COUNT(CASE WHEN l.sev='ERROR' THEN 1 END)" + review5R7Join,
			wantCols: []string{"(" + review5R7BareLabel + " + " + review5R7QualifiedLabel + ")"},
		},
	}
	for _, o := range orders {
		t.Run(o.name, func(t *testing.T) {
			dCols, dRows, pCols, pRows := review5R7RunBothPaths(t, db, o.q)
			// One shared counter reads 2; the arithmetic reads the slot
			// twice: 2 + 2 = 4.
			wantRows := [][]any{{int64(4)}}
			review5R7Expect(t, "direct", dCols, dRows, o.wantCols, wantRows)
			review5R7Expect(t, "prepared", pCols, pRows, o.wantCols, wantRows)

			p, err := planQuery(o.q)
			if err != nil {
				t.Fatalf("planQuery: %v", err)
			}
			if p.group == nil || len(p.group.aggs) != 1 {
				t.Errorf("agg states = %v, want exactly 1 shared state", p.group)
			}
			if len(p.columns) != 1 || p.columns[0] != o.wantCols[0] {
				t.Errorf("p.columns = %q, want %q", p.columns, o.wantCols)
			}
		})
	}
}

// review5R7GrowthQuery builds the review's header-growth shape: a
// lowercase alias of n bytes, ONE qualified count followed by n-1 bare
// counts (all equal predicates, one shared state) and LIMIT 0. The SQL
// sizes reproduce the review's table exactly (2,902 / 5,718 / 11,350 /
// 22,614 bytes at n = 64 / 128 / 256 / 512).
func review5R7GrowthQuery(n int) string {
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

// TestReview5R7HeaderGrowthLinear pins that the rendered header of the
// growth shape grows LINEARLY in the SQL size after the fix: only the
// one qualified occurrence carries the n-byte alias, the n-1 bare
// occurrences render bare. On the unfixed tree every occurrence hit the
// shared slot and reused the FIRST (qualified) label, so all n headers
// carried the alias and the header grew ~4x per doubling (quadratic) -
// the review measured 7,576 / 23,320 / 79,384 / 289,816 CLI header
// bytes at n = 64 / 128 / 256 / 512.
func TestReview5R7HeaderGrowthLinear(t *testing.T) {
	sizes := []int{64, 128, 256, 512}
	headerBytes := make([]int, len(sizes))
	sqlBytes := make([]int, len(sizes))
	for i, n := range sizes {
		q := review5R7GrowthQuery(n)
		sqlBytes[i] = len(q)
		p, err := planQuery(q)
		if err != nil {
			t.Fatalf("planQuery(N=%d): %v", n, err)
		}
		if len(p.columns) != n {
			t.Fatalf("N=%d: %d columns, want %d", n, len(p.columns), n)
		}
		if p.group == nil || len(p.group.aggs) != 1 {
			t.Fatalf("N=%d: agg states = %v, want exactly 1 shared state", n, p.group)
		}
		// Per-occurrence labels inside the growth shape: the first
		// (qualified) header carries the alias, the second (bare) one
		// is exactly the bare label - on the unfixed tree both carried
		// the qualified label.
		alias := strings.Repeat("a", n)
		wantFirst := "COUNT(CASE WHEN " + alias + ".sev = 'ERROR' THEN 1 END)"
		if p.columns[0] != wantFirst {
			t.Errorf("N=%d: columns[0] = %.80q..., want the qualified occurrence's own label", n, p.columns[0])
		}
		if p.columns[1] != review5R7BareLabel {
			t.Errorf("N=%d: columns[1] = %q, want the bare occurrence's own label %q",
				n, p.columns[1], review5R7BareLabel)
		}
		headerBytes[i] = len(strings.Join(p.columns, ","))
		t.Logf("N=%d: sql %d B, header %d B, columns %d, shared states %d",
			n, sqlBytes[i], headerBytes[i], len(p.columns), len(p.group.aggs))
	}
	for i := 1; i < len(sizes); i++ {
		ratio := float64(headerBytes[i]) / float64(headerBytes[i-1])
		if ratio > 3.0 {
			t.Errorf("header growth N=%d -> N=%d: %d B -> %d B (x%.2f): quadratic, want linear (<= 3x per doubling)",
				sizes[i-1], sizes[i], headerBytes[i-1], headerBytes[i], ratio)
		}
	}
	// Absolute ceiling at the largest width: linear rendering is ~22 KB
	// here; the quadratic alias repetition produced ~290 KB.
	if last := headerBytes[len(headerBytes)-1]; last > 64<<10 {
		t.Errorf("N=%d header = %d B, want under 64 KiB (linear)", sizes[len(sizes)-1], last)
	}
}

// TestReview5R7StateSharingControls pins the R7 scope controls that
// must hold on BOTH trees: equal predicates still intern to one state,
// two written question marks keep distinct ordinals and separate
// states, and the ordinary-aggregate bare-label legacy exception
// (compileAggregate drops explicit sources - ISSUE 46 scope) is
// unchanged by R7.
func TestReview5R7StateSharingControls(t *testing.T) {
	count := func(q string) int {
		t.Helper()
		p, err := planQuery(q)
		if err != nil {
			t.Fatalf("planQuery(%q): %v", q, err)
		}
		if p.group == nil {
			t.Fatalf("planQuery(%q): not a grouped plan", q)
		}
		return len(p.group.aggs)
	}
	// Equal predicates across qualification spellings: one state (the
	// sharing R7 preserves; only the labels are per-occurrence now).
	if n := count("SELECT COUNT(CASE WHEN l.sev='ERROR' THEN 1 END)," +
		" COUNT(CASE WHEN sev='ERROR' THEN 1 END)" + review5R7Join); n != 1 {
		t.Errorf("qualified+bare equal predicates: %d states, want 1 shared", n)
	}
	// Distinct bind ordinals stay distinct states even when the
	// predicates are otherwise equal.
	if n := count("SELECT COUNT(CASE WHEN l.sev=? THEN 1 END)," +
		" COUNT(CASE WHEN sev=? THEN 1 END)" + review5R7Join); n != 2 {
		t.Errorf("distinct bind ordinals: %d states, want 2", n)
	}

	// Ordinary-aggregate legacy exception (ISSUE 46 scope, deliberately
	// unchanged): COUNT drops explicit sources even in a join, so
	// COUNT(l.trace_id) and COUNT(s.trace_id) both report
	// COUNT(trace_id), and COUNT(l.sev) / COUNT(sev) share one state
	// labeled COUNT(sev). Pinned as documented legacy behavior, not
	// resolved here.
	db := openFixture(t)
	q := "SELECT COUNT(l.trace_id), COUNT(s.trace_id), COUNT(l.sev), COUNT(sev)" + review5R7Join
	wantCols := []string{"COUNT(trace_id)", "COUNT(trace_id)", "COUNT(sev)", "COUNT(sev)"}
	dCols, dRows, pCols, pRows := review5R7RunBothPaths(t, db, q)
	// Two joined pairs; every count sees both (trace_id and sev are
	// non-NULL on both sides of both pairs).
	wantRows := [][]any{{int64(2), int64(2), int64(2), int64(2)}}
	review5R7Expect(t, "direct", dCols, dRows, wantCols, wantRows)
	review5R7Expect(t, "prepared", pCols, pRows, wantCols, wantRows)
	// COUNT(l.trace_id) and COUNT(s.trace_id) are distinct states (the
	// identity encodes the side); COUNT(l.sev) and COUNT(sev) share one.
	if n := count(q); n != 3 {
		t.Errorf("ordinary aggregates: %d states, want 3 (two trace_id sides + one shared sev)", n)
	}
}
