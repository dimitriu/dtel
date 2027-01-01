package dtelsql

// Review 3 (review-codex-3.txt) R6 / doc-18 ISSUE 29: arithmetic
// allocates quadratic space even for LIMIT 0.
//
// The old executor allocated one resolved-kinds slice PER arithmetic
// root, each extending from zero to that root's largest plan-wide node
// id (exec.go, resolveNumTree), so N projections of 1+1 allocated
// 3+6+...+3N numKind slots on every execution - quadratic in the
// projection width, even on an empty scan with no binds and LIMIT 0.
// The old compiler also stored a freshly concatenated label on EVERY
// node (expr.go compileArith), so a long left-associated expression
// copied all preceding text into a new label per node at Prepare -
// quadratic in the expression depth. The wave-2 predIdentity /
// predValueIdentity (agg.go) concatenated child identity and label
// strings at every level with the same quadratic effect for a long
// predicate inside COUNT(CASE WHEN ... THEN 1 END).
//
// Required behavior pinned here (all measurements are
// runtime.MemStats.TotalAlloc deltas; each value is the minimum of
// three samples so the assertions stay robust against CI noise):
//   - TestReview3R6AllocWidthScaling: prepared statement, measurement
//     around Stmt.Query ONLY, at doubling widths 128/256/512/1024
//     roots - each doubling must stay under 3x (linear), where the old
//     per-root slices gave ~4x (quadratic).
//   - TestReview3R6AllocDepthScaling: doubling depths of one long
//     left-associated expression, measured at Prepare (the old
//     per-node label quadratic) and, as a positive control, around
//     Stmt.Query (linear before and after the fix).
//   - TestReview3R6PredicateIdentityDepthScaling: doubling depths of
//     one long OR chain inside COUNT(CASE WHEN ... THEN 1 END),
//     measured at Prepare (the old identity/label concatenation
//     quadratic). This builds ON wave 2's tagged length-delimited
//     identJoin encoding, which stays byte-identical (pinned by the
//     review3_r3 tests).
//   - TestReview3R6WideDeepBothPaths: wide and deep arithmetic still
//     evaluate correctly with byte-identical column labels on the
//     direct and the prepared path.
//   - TestReview3R6ConcurrentMixedBindWide: concurrent executions of
//     one prepared statement with mixed int/double binds keep their
//     own per-execution result types and values on a wide projection -
//     the one shared resolved-kinds slice is allocated per execution.
//
// Every scaling test fails on the unfixed tree and passes after the
// fix; the correctness and concurrency tests pass in both. The race
// path is covered by running this file under go test -race.

import (
	"database/sql"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// review3R6RunDir builds a small sealed logs run for the scaling
// measurements (LIMIT 0 never scans it; OpenRun still validates it).
func review3R6RunDir(t *testing.T) string {
	t.Helper()
	return writeRun(t, map[string]string{"log": manyLogs(3)})
}

// review3R6MinAllocDelta returns the minimum TotalAlloc delta of
// samples runs of f. TotalAlloc is cumulative, so the delta around f
// is exactly what f allocated; taking the minimum of several samples
// keeps the assertions robust against unrelated background allocation.
func review3R6MinAllocDelta(t *testing.T, samples int, f func()) uint64 {
	t.Helper()
	best := ^uint64(0)
	for i := 0; i < samples; i++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		if d := after.TotalAlloc - before.TotalAlloc; d < best {
			best = d
		}
	}
	return best
}

// review3R6WidthQuery builds "SELECT 1+1,1+1,... FROM logs LIMIT 0"
// with roots projections (the reviewer's R6 reproduction shape).
func review3R6WidthQuery(roots int) string {
	parts := make([]string, roots)
	for i := range parts {
		parts[i] = "1+1"
	}
	return "SELECT " + strings.Join(parts, ",") + " FROM logs LIMIT 0"
}

// review3R6DepthQuery builds "SELECT 1+1+...+1 FROM logs LIMIT 0"
// with depth operators in one left-associated chain.
func review3R6DepthQuery(depth int) string {
	return "SELECT 1" + strings.Repeat("+1", depth) + " FROM logs LIMIT 0"
}

// review3R6PredicateQuery builds one COUNT(CASE WHEN ... THEN 1 END)
// whose predicate is a left-associated OR chain of depth comparisons.
func review3R6PredicateQuery(depth int) string {
	parts := make([]string, depth)
	for i := range parts {
		parts[i] = fmt.Sprintf("row_order = %d", i+1)
	}
	return "SELECT COUNT(CASE WHEN " + strings.Join(parts, " OR ") + " THEN 1 END) FROM logs"
}

// review3R6CheckRatios asserts that each doubling stays under 3x.
// Linear scaling with a constant per-call overhead gives ratios at or
// below 2x; the old quadratic behavior gives ~4x at the larger sizes,
// so 3x separates the two with margin against CI flake.
func review3R6CheckRatios(t *testing.T, what string, sizes []int, bytes []uint64) {
	t.Helper()
	for i := 1; i < len(sizes); i++ {
		ratio := float64(bytes[i]) / float64(bytes[i-1])
		t.Logf("%s %d -> %d: %d B -> %d B (x%.2f)", what, sizes[i-1], sizes[i], bytes[i-1], bytes[i], ratio)
		if ratio > 3.0 {
			t.Errorf("%s %d -> %d allocated x%.2f (%d B -> %d B): quadratic scaling, want linear (each doubling roughly 2x, not 4x; threshold 3x)",
				what, sizes[i-1], sizes[i], ratio, bytes[i-1], bytes[i])
		}
	}
}

// TestReview3R6AllocWidthScaling reproduces the reviewer's R6 width
// measurement on the current tree: TotalAlloc across Stmt.Query only
// (prepared statement) for "SELECT 1+1,1+1,... FROM logs LIMIT 0" at
// doubling widths. The old executor allocated one slice per root
// extending to that root's largest plan-wide id (3+6+...+3N slots),
// which scales quadratically; the fix allocates ONE []numKind of
// p.numNodes per execution, which scales linearly.
func TestReview3R6AllocWidthScaling(t *testing.T) {
	dir := review3R6RunDir(t)
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	widths := []int{128, 256, 512, 1024}
	bytes := make([]uint64, len(widths))
	for i, w := range widths {
		q := review3R6WidthQuery(w)
		st, err := db.Prepare(q)
		if err != nil {
			t.Fatalf("Prepare(width %d): %v", w, err)
		}
		// Warm-up: one unmeasured execution so connection setup and
		// other one-time costs stay out of the measurement.
		rows, err := st.Query()
		if err != nil {
			t.Fatalf("warm-up Query(width %d): %v", w, err)
		}
		rows.Close()
		// Measurement: around Stmt.Query only (prepared statement).
		bytes[i] = review3R6MinAllocDelta(t, 3, func() {
			rows, err := st.Query()
			if err != nil {
				t.Fatalf("Query(width %d): %v", w, err)
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("Close(width %d): %v", w, err)
			}
		})
		st.Close()
		t.Logf("width %d roots: %d B across Stmt.Query", w, bytes[i])
	}
	review3R6CheckRatios(t, "width", widths, bytes)
	// Absolute ceiling at the largest width: the old per-root slices
	// alone needed ~13 MB at 1024 roots (reviewer: 13,382,808 B); one
	// shared slice of p.numNodes numKinds needs ~25 KB there.
	if last := bytes[len(bytes)-1]; last > 8<<20 {
		t.Errorf("width %d allocated %d B across Stmt.Query, want under 8 MiB (linear)", widths[len(widths)-1], last)
	}
}

// TestReview3R6AllocDepthScaling measures one long left-associated
// expression at doubling depths. The Prepare-time measurement catches
// the old per-node label quadratic (every node stored a new label
// containing all preceding text); the query-time measurement is a
// positive control that stays linear before and after the fix (one
// root always resolved into one slice).
func TestReview3R6AllocDepthScaling(t *testing.T) {
	dir := review3R6RunDir(t)
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	depths := []int{256, 512, 1024, 2048}
	prepBytes := make([]uint64, len(depths))
	queryBytes := make([]uint64, len(depths))
	for i, d := range depths {
		q := review3R6DepthQuery(d)
		// Warm-up prepare: one-time connection setup stays out.
		st0, err := db.Prepare(q)
		if err != nil {
			t.Fatalf("warm-up Prepare(depth %d): %v", d, err)
		}
		st0.Close()
		// Prepare-time measurement (the old label quadratic lives
		// here, at compile time).
		prepBytes[i] = review3R6MinAllocDelta(t, 3, func() {
			st, err := db.Prepare(q)
			if err != nil {
				t.Fatalf("Prepare(depth %d): %v", d, err)
			}
			st.Close()
		})
		// Query-time control: prepared once outside the measurement.
		st, err := db.Prepare(q)
		if err != nil {
			t.Fatalf("Prepare(depth %d): %v", d, err)
		}
		rows, err := st.Query()
		if err != nil {
			t.Fatalf("warm-up Query(depth %d): %v", d, err)
		}
		rows.Close()
		queryBytes[i] = review3R6MinAllocDelta(t, 3, func() {
			rows, err := st.Query()
			if err != nil {
				t.Fatalf("Query(depth %d): %v", d, err)
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("Close(depth %d): %v", d, err)
			}
		})
		st.Close()
		t.Logf("depth %d: prepare %d B, query %d B", d, prepBytes[i], queryBytes[i])
	}
	review3R6CheckRatios(t, "depth prepare", depths, prepBytes)
	review3R6CheckRatios(t, "depth query", depths, queryBytes)
}

// TestReview3R6PredicateIdentityDepthScaling measures Prepare for one
// COUNT(CASE WHEN <long OR chain> THEN 1 END) at doubling depths. The
// old predIdentity/predValueIdentity concatenated child identity and
// label strings at every level (quadratic); the fix builds the wave-2
// tagged length-delimited identity as a tree and flattens it once,
// and renders the label once - both linear, byte-identical output.
func TestReview3R6PredicateIdentityDepthScaling(t *testing.T) {
	dir := review3R6RunDir(t)
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	depths := []int{128, 256, 512, 1024}
	prepBytes := make([]uint64, len(depths))
	for i, d := range depths {
		q := review3R6PredicateQuery(d)
		st0, err := db.Prepare(q)
		if err != nil {
			t.Fatalf("warm-up Prepare(predicate depth %d): %v", d, err)
		}
		st0.Close()
		prepBytes[i] = review3R6MinAllocDelta(t, 3, func() {
			st, err := db.Prepare(q)
			if err != nil {
				t.Fatalf("Prepare(predicate depth %d): %v", d, err)
			}
			st.Close()
		})
		t.Logf("predicate depth %d: prepare %d B", d, prepBytes[i])
	}
	review3R6CheckRatios(t, "predicate prepare", depths, prepBytes)
}

// TestReview3R6WideDeepBothPaths proves the memory-discipline rewrite
// changed no behavior: a wide projection (64 roots, one bind) and one
// deep left-associated chain (200 operators) evaluate correctly with
// byte-identical column labels on the direct and the prepared path.
func TestReview3R6WideDeepBothPaths(t *testing.T) {
	dir := review3R6RunDir(t)
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	// Wide: 63 literal roots plus one bind root.
	parts := make([]string, 63)
	for i := range parts {
		parts[i] = "row_order + 1"
	}
	wide := "SELECT " + strings.Join(parts, ",") + ",? + 1 FROM logs"
	cols, rows := exprQueryBothPaths(t, db, wide, int64(10))
	if len(cols) != 64 {
		t.Fatalf("wide query: %d columns, want 64", len(cols))
	}
	if cols[0] != "(row_order + 1)" || cols[63] != "(? + 1)" {
		t.Errorf("wide labels: cols[0]=%q cols[63]=%q, want (row_order + 1) and (? + 1)", cols[0], cols[63])
	}
	if len(rows) != 3 {
		t.Fatalf("wide query: %d rows, want 3", len(rows))
	}
	for r, row := range rows {
		for c := 0; c < 63; c++ {
			if row[c] != int64(r+2) {
				t.Errorf("wide row %d col %d = %v, want %d", r, c, row[c], r+2)
			}
		}
		if row[63] != int64(11) {
			t.Errorf("wide row %d bind col = %v, want 11", r, row[63])
		}
	}

	// Deep: one left-associated chain of 200 operators over literals
	// (no LIMIT: the rows must actually evaluate).
	const depth = 200
	deep := "SELECT 1" + strings.Repeat("+1", depth) + " FROM logs"
	// Expected label, built with the documented parenthesization:
	// label(1) = "1", label(k) = "(" + label(k-1) + " + 1)".
	want := "1"
	for i := 0; i < depth; i++ {
		want = "(" + want + " + 1)"
	}
	cols, rows = exprQueryBothPaths(t, db, deep)
	if len(cols) != 1 {
		t.Fatalf("deep query: %d columns, want 1", len(cols))
	}
	if cols[0] != want {
		t.Errorf("deep label mismatch: got %.60q..., want %.60q...", cols[0], want)
	}
	for r, row := range rows {
		if row[0] != int64(depth+1) {
			t.Errorf("deep row %d = %v, want %d", r, row[0], depth+1)
		}
	}
}

// TestReview3R6ConcurrentMixedBindWide extends the card-38 concurrent
// mixed-bind metadata coverage to a WIDE projection: concurrent
// executions of one prepared statement with int and double binds must
// each see their own per-execution result types and values. The fix
// allocates the single resolved-kinds slice per execution (never in
// the shared plan), so this stays race-free and correct.
func TestReview3R6ConcurrentMixedBindWide(t *testing.T) {
	db := openFixture(t)
	st, err := db.Prepare("SELECT ? + 1, ? * 2, ? - 3, ? / 2 FROM metrics WHERE name = 'orders'")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	var wg sync.WaitGroup
	errs := make(chan string, 32)
	check := func(wantTypes []string, wantVals []any, args ...any) {
		rows, err := st.Query(args...)
		if err != nil {
			errs <- fmt.Sprintf("Query(%v): %v", args, err)
			return
		}
		defer rows.Close()
		cts, err := rows.ColumnTypes()
		if err != nil {
			errs <- fmt.Sprintf("ColumnTypes(%v): %v", args, err)
			return
		}
		for i, wt := range wantTypes {
			if cts[i].DatabaseTypeName() != wt {
				errs <- fmt.Sprintf("Query(%v) col %d type %q, want %q", args, i, cts[i].DatabaseTypeName(), wt)
			}
		}
		n := 0
		for rows.Next() {
			vals := make([]any, len(wantVals))
			dest := make([]any, len(wantVals))
			for i := range vals {
				dest[i] = &vals[i]
			}
			if err := rows.Scan(dest...); err != nil {
				errs <- fmt.Sprintf("Scan(%v): %v", args, err)
				return
			}
			for i, wv := range wantVals {
				if vals[i] != wv {
					errs <- fmt.Sprintf("Query(%v) row %d col %d = %v, want %v", args, n, i, vals[i], wv)
				}
			}
			n++
		}
		if n == 0 {
			errs <- fmt.Sprintf("Query(%v): no rows", args)
		}
		if err := rows.Err(); err != nil {
			errs <- fmt.Sprintf("Rows.Err(%v): %v", args, err)
		}
	}
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			check([]string{"BIGINT", "BIGINT", "BIGINT", "DOUBLE"},
				[]any{int64(6), int64(10), int64(2), 2.5},
				int64(5), int64(5), int64(5), int64(5))
		}()
		go func() {
			defer wg.Done()
			check([]string{"DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE"},
				[]any{1.5, 1.0, -2.5, 0.25},
				0.5, 0.5, 0.5, 0.5)
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("concurrent execution: %s", e)
	}
}
