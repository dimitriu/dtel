package dtelsql

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"math"
	"reflect"
	"sync"
	"testing"
)

// Card 21 (wave 1 review fixes, review-codex-1.txt findings 1 and 2
// plus GOAL.md decision 8): evaluator correctness regression tests.
// Every query runs on BOTH paths (db.Query direct and db.Prepare +
// stmt.Query), consuming Rows.Next and checking Rows.Err, per the
// review's instructions. Each test fails on the unfixed code;
// verified in a scratch worktree at the parent commit (see
// LEDGER.md).

// fixCollectRows consumes r completely, scanning every row into
// []any and checking Rows.Err (the review requires consuming Next
// and checking Err on both paths).
func fixCollectRows(t *testing.T, r *sql.Rows) [][]any {
	t.Helper()
	defer r.Close()
	cols, err := r.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	var rows [][]any
	for r.Next() {
		vals := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := r.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		rows = append(rows, vals)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	return rows
}

// fixRunPath runs one query on one path ("direct" = db.Query,
// "prepared" = db.Prepare + stmt.Query) and returns its rows; the
// error is returned, not fatal, so rejection tests can assert it.
func fixRunPath(t *testing.T, path string, db *sql.DB, query string, args ...any) ([][]any, error) {
	t.Helper()
	switch path {
	case "direct":
		r, err := db.Query(query, args...)
		if err != nil {
			return nil, err
		}
		return fixCollectRows(t, r), nil
	case "prepared":
		stmt, err := db.Prepare(query)
		if err != nil {
			return nil, err
		}
		defer stmt.Close()
		r, err := stmt.Query(args...)
		if err != nil {
			return nil, err
		}
		return fixCollectRows(t, r), nil
	default:
		t.Fatalf("unknown path %q", path)
		return nil, nil
	}
}

// fixBothPaths runs the query on both paths and fails if they
// disagree (rows or error text); it returns the direct rows, or nil
// when both paths errored with the same message.
func fixBothPaths(t *testing.T, db *sql.DB, query string, args ...any) [][]any {
	t.Helper()
	direct, derr := fixRunPath(t, "direct", db, query, args...)
	prepared, perr := fixRunPath(t, "prepared", db, query, args...)
	if (derr == nil) != (perr == nil) {
		t.Fatalf("path disagreement on %q: direct err %v, prepared err %v", query, derr, perr)
	}
	if derr != nil {
		if derr.Error() != perr.Error() {
			t.Fatalf("error text disagreement on %q: %q vs %q", query, derr, perr)
		}
		return nil
	}
	if !reflect.DeepEqual(direct, prepared) {
		t.Fatalf("row disagreement on %q:\ndirect:   %v\nprepared: %v", query, direct, prepared)
	}
	return direct
}

// fixExpectOrders runs the query on both paths and asserts the
// row_order values (column 0) equal want, in order.
func fixExpectOrders(t *testing.T, db *sql.DB, query string, want []int64, args ...any) {
	t.Helper()
	rows := fixBothPaths(t, db, query, args...)
	got := make([]int64, 0, len(rows))
	for _, r := range rows {
		n, ok := r[0].(int64)
		if !ok {
			t.Fatalf("%q: column 0 is %T (%v), want int64 row_order", query, r[0], r[0])
		}
		got = append(got, n)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%q args=%v: row_order = %v, want %v", query, args, got, want)
	}
}

// fixColStrings returns column col of every row as strings.
func fixColStrings(rows [][]any, col int) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		s, _ := r[col].(string)
		out = append(out, s)
	}
	return out
}

// ---------------------------------------------------------------------------
// Finding 1: a valid empty LIKE pattern panicked in Rows.Next (nil
// *regexp.Regexp): the pattern cache skipped compilation when the
// pattern equaled the zero-value lastPat "".
// ---------------------------------------------------------------------------

// TestFix21LikeEmptyPattern: LIKE '' matches nothing on the fixture
// (no empty sev), NOT LIKE '' matches all three rows, on both paths,
// with a fresh plan per execution.
func TestFix21LikeEmptyPattern(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev LIKE ''", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE ''", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE body LIKE ''", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE body NOT LIKE ''", []int64{1, 2, 3})
}

// TestFix21LikeEmptyArgSequence: LIKE ? with an empty string
// argument - fresh plan, repeated empty arguments and alternating
// empty/nonempty arguments. The prepared statement is reused across
// the whole sequence, which also proves the pattern cache state is
// per execution and not shared across executions of the plan.
func TestFix21LikeEmptyArgSequence(t *testing.T) {
	db := openFixture(t)
	seq := []struct {
		arg  string
		want []int64
	}{
		{"", []int64{}},          // fresh plan, first execution
		{"", []int64{}},          // repeated empty argument
		{"ERROR", []int64{1, 3}}, // nonempty
		{"", []int64{}},          // alternating back to empty
		{"INFO", []int64{2}},
		{"", []int64{}}, // alternating empty again
	}
	query := "SELECT row_order FROM logs WHERE sev LIKE ?"
	// Prepared path: one statement reused across the whole sequence.
	stmt, err := db.Prepare(query)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	for i, s := range seq {
		r, err := stmt.Query(s.arg)
		if err != nil {
			t.Fatalf("prepared seq[%d] Query(%q): %v", i, s.arg, err)
		}
		rows := fixCollectRows(t, r)
		got := make([]int64, 0, len(rows))
		for _, row := range rows {
			got = append(got, row[0].(int64))
		}
		if !reflect.DeepEqual(got, s.want) {
			t.Errorf("prepared seq[%d] arg %q: row_order = %v, want %v", i, s.arg, got, s.want)
		}
	}
	// NOT LIKE ? with an empty argument selects all three rows.
	stmt2, err := db.Prepare("SELECT row_order FROM logs WHERE sev NOT LIKE ?")
	if err != nil {
		t.Fatalf("Prepare NOT LIKE: %v", err)
	}
	defer stmt2.Close()
	for i, s := range []struct {
		arg  string
		want []int64
	}{{"", []int64{1, 2, 3}}, {"ERROR", []int64{2}}, {"", []int64{1, 2, 3}}} {
		r, err := stmt2.Query(s.arg)
		if err != nil {
			t.Fatalf("NOT LIKE seq[%d] Query(%q): %v", i, s.arg, err)
		}
		rows := fixCollectRows(t, r)
		got := make([]int64, 0, len(rows))
		for _, row := range rows {
			got = append(got, row[0].(int64))
		}
		if !reflect.DeepEqual(got, s.want) {
			t.Errorf("NOT LIKE prepared seq[%d] arg %q: row_order = %v, want %v", i, s.arg, got, s.want)
		}
	}
	// Direct path: a fresh plan per call, same sequence.
	for _, s := range seq {
		fixExpectOrders(t, db, query, s.want, s.arg)
	}
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE ?", []int64{1, 2, 3}, "")
}

// TestFix21LikeEmptyInputMatchesEmptyPattern: an empty input against
// an empty pattern matches (the translation of "" is the anchored
// regexp ^$), at the evaluator level and through a fixture column
// that holds empty strings (metrics.unit on sealed-edge-values).
func TestFix21LikeEmptyInputMatchesEmptyPattern(t *testing.T) {
	rec := whereTestRecord(map[string]any{"ts": "1", "service": ""})
	if !evalWhere(t, "SELECT * FROM logs WHERE service LIKE ''", rec) {
		t.Error("empty input against empty pattern should match")
	}
	if evalWhere(t, "SELECT * FROM logs WHERE service NOT LIKE ''", rec) {
		t.Error("empty input NOT LIKE empty pattern should not match")
	}
	if !evalWhere(t, "SELECT * FROM logs WHERE service LIKE ?", rec, "") {
		t.Error("empty input against empty pattern argument should match")
	}
	db := openDir(t, "testdata/sealed-edge-values")
	rows := fixBothPaths(t, db, "SELECT name FROM metrics WHERE unit LIKE ''")
	want := []string{"edge.integral", "edge.maxint", "edge.posinf", "edge.neginf", "edge.nan"}
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, want) {
		t.Errorf("unit LIKE '': names = %v, want %v", got, want)
	}
	rows = fixBothPaths(t, db, "SELECT name FROM metrics WHERE unit NOT LIKE ''")
	want = []string{"edge.hist", "edge.sum"}
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, want) {
		t.Errorf("unit NOT LIKE '': names = %v, want %v", got, want)
	}
}

// TestFix21LikeCachePerExecutionConcurrent: concurrent executions of
// one prepared LIKE statement must not share mutable pattern-cache
// state. On the unfixed code the closure-captured lastPat/lastRe
// race (caught under -race) and a torn read of the pair can call
// MatchString on a nil *regexp.Regexp.
func TestFix21LikeCachePerExecutionConcurrent(t *testing.T) {
	db := openFixture(t)
	stmt, err := db.Prepare("SELECT row_order FROM logs WHERE sev LIKE ?")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	patterns := []struct {
		pat  string
		want int
	}{{"", 0}, {"ERROR", 2}, {"INFO", 1}, {"%", 3}}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				p := patterns[(g+i)%len(patterns)]
				r, err := stmt.Query(p.pat)
				if err != nil {
					t.Errorf("stmt.Query(%q): %v", p.pat, err)
					return
				}
				n := 0
				for r.Next() {
					n++
				}
				if err := r.Err(); err != nil {
					t.Errorf("pattern %q: Rows.Err: %v", p.pat, err)
				}
				r.Close()
				if n != p.want {
					t.Errorf("pattern %q: got %d rows, want %d", p.pat, n, p.want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// Finding 2: NaN compared equal to ordinary numbers (neither less
// nor greater holds, so the comparator fell through to equality).
// ---------------------------------------------------------------------------

// TestFix21NaNEqNeverMatches: the lead's reproducer
// "SELECT row_order FROM logs WHERE ts_ns = 'NaN'" returned all
// three rows; it must return zero, in both operand orders, on both
// paths. The defined != behavior: an unordered operand makes every
// operator false, including != (the same rule as NULL operands and
// type mismatches, decision D60).
func TestFix21NaNEqNeverMatches(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns = 'NaN'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE 'NaN' = ts_ns", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns != 'NaN'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE 'NaN' != ts_ns", []int64{})
}

// TestFix21NaNInRangesAndOrdering: IN, inclusive ranges and the
// ordering operators against a NaN operand never match; NOT IN is
// the plain negation of IN (decision 8), so it selects every row.
func TestFix21NaNInRangesAndOrdering(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns IN ('NaN')", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns IN (1797076800000000001, 'NaN')", []int64{1})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns >= 'NaN' AND ts_ns <= 'NaN'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns < 'NaN'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns > 'NaN'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns NOT IN ('NaN')", []int64{1, 2, 3})
}

// TestFix21NaNBoundArg: a bound math.NaN() argument reaches the
// numeric comparator and must not fall through to equality, on both
// paths; ordinary float arguments still compare normally.
func TestFix21NaNBoundArg(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns = ?", []int64{}, math.NaN())
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns != ?", []int64{}, math.NaN())
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns IN (?)", []int64{}, math.NaN())
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ts_ns > ?", []int64{1, 2, 3}, float64(0))
	db2 := openDir(t, "testdata/sealed-edge-values")
	rows := fixBothPaths(t, db2, "SELECT name FROM metrics WHERE val_double = ?", math.NaN())
	if got := fixColStrings(rows, 0); len(got) != 0 {
		t.Errorf("val_double = NaN arg: names = %v, want none", got)
	}
	rows = fixBothPaths(t, db2, "SELECT name FROM metrics WHERE val_double = ?", float64(42))
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, []string{"edge.integral"}) {
		t.Errorf("val_double = 42: names = %v, want [edge.integral]", got)
	}
}

// TestFix21NaNValTextNumericVsTextual: "SELECT name FROM metrics
// WHERE val_text = 0" selected edge.nan (the string "NaN" coerces to
// an unordered NaN); it must select nothing. The textual exact match
// val_text = 'NaN' is a string comparison and keeps working.
func TestFix21NaNValTextNumericVsTextual(t *testing.T) {
	db := openDir(t, "testdata/sealed-edge-values")
	rows := fixBothPaths(t, db, "SELECT name FROM metrics WHERE val_text = 0")
	if got := fixColStrings(rows, 0); len(got) != 0 {
		t.Errorf("val_text = 0: names = %v, want none (edge.nan must not match)", got)
	}
	rows = fixBothPaths(t, db, "SELECT name FROM metrics WHERE val_text = 'NaN'")
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, []string{"edge.nan"}) {
		t.Errorf("val_text = 'NaN': names = %v, want [edge.nan]", got)
	}
	// Ordered non-NaN strings still compare numerically against 0:
	// +Inf and -Inf are ordered, NaN is not.
	rows = fixBothPaths(t, db, "SELECT name FROM metrics WHERE val_text != 0")
	want := []string{"edge.posinf", "edge.neginf"}
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, want) {
		t.Errorf("val_text != 0: names = %v, want %v", got, want)
	}
	// Same on the primary fixture (conversion.ratio carries NaN).
	db2 := openFixture(t)
	rows = fixBothPaths(t, db2, "SELECT name FROM metrics WHERE val_text = 0")
	if got := fixColStrings(rows, 0); len(got) != 0 {
		t.Errorf("main fixture val_text = 0: names = %v, want none", got)
	}
	rows = fixBothPaths(t, db2, "SELECT name FROM metrics WHERE val_text = 'NaN'")
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, []string{"conversion.ratio"}) {
		t.Errorf("main fixture val_text = 'NaN': names = %v, want [conversion.ratio]", got)
	}
}

// TestFix21CompareForWhereNaNUnits: unit level - NaN is unordered in
// both operand orders and after string coercion, Infinity stays
// ordered, and string 'NaN' vs string 'NaN' still compares as text.
func TestFix21CompareForWhereNaNUnits(t *testing.T) {
	nan := math.NaN()
	cases := []struct {
		a, b   driver.Value
		wantOk bool
	}{
		{nan, int64(1), false},
		{int64(1), nan, false},
		{nan, nan, false},
		{nan, float64(1.5), false},
		{"NaN", int64(0), false}, // coerced to NaN
		{int64(0), "NaN", false}, // coerced to NaN
		{"NaN", float64(2), false},
		{math.Inf(1), int64(0), true}, // Infinity stays ordered
		{math.Inf(-1), int64(0), true},
		{"NaN", "NaN", true}, // textual comparison preserved
		{int64(1), int64(1), true},
	}
	for _, tc := range cases {
		if _, ok := compareForWhere(tc.a, tc.b); ok != tc.wantOk {
			t.Errorf("compareForWhere(%v, %v): ok = %v, want %v", tc.a, tc.b, ok, tc.wantOk)
		}
	}
	if cmp, ok := compareForWhere(math.Inf(1), int64(0)); !ok || cmp != 1 {
		t.Errorf("+Inf vs 0: cmp = %d, ok = %v; want 1, true", cmp, ok)
	}
	if cmp, ok := compareForWhere(math.Inf(-1), int64(0)); !ok || cmp != -1 {
		t.Errorf("-Inf vs 0: cmp = %d, ok = %v; want -1, true", cmp, ok)
	}
	if cmp, ok := compareForWhere("NaN", "NaN"); !ok || cmp != 0 {
		t.Errorf("'NaN' vs 'NaN': cmp = %d, ok = %v; want 0, true (textual)", cmp, ok)
	}
}

// ---------------------------------------------------------------------------
// Decision 8 (GOAL.md): NOT (x IN ...) and x NOT IN must agree - both
// are plain negation of IN. NULL never matches IN, so both negations
// match NULL rows. The review's analogous LIKE split is aligned the
// same way (decision D62, answering the review's open question).
// ---------------------------------------------------------------------------

// TestFix21NullNegationIN: with name absent (NULL) on all three
// fixture logs, both spellings select the same rows - the review's
// example. NULL on the right side behaves the same.
func TestFix21NullNegationIN(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (name IN ('x'))", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE name NOT IN ('x')", []int64{1, 2, 3})
	// NULL on the right side.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (name IN ('x', NULL))", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE name NOT IN ('x', NULL)", []int64{1, 2, 3})
	// Non-NULL column: both spellings agree there too.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev IN ('ERROR'))", []int64{2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT IN ('ERROR')", []int64{2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT IN ('ERROR', NULL)", []int64{2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev IN ('ERROR', NULL))", []int64{2})
	// The positive forms are unchanged.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE name IN ('x')", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev IN ('ERROR')", []int64{1, 3})
}

// TestFix21NullNegationLIKE: the analogous LIKE split the review
// asked to define - NOT (x LIKE ...) and x NOT LIKE agree as plain
// negation, including NULL on either side (decision D62).
func TestFix21NullNegationLIKE(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (name LIKE 'x')", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE name NOT LIKE 'x'", []int64{1, 2, 3})
	// NULL pattern on the right.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev LIKE NULL)", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE NULL", []int64{1, 2, 3})
	// Non-NULL operands: both spellings agree.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev LIKE 'ERROR')", []int64{2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE 'ERROR'", []int64{2})
	// The positive form is unchanged.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE name LIKE 'x'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev LIKE 'ERROR'", []int64{1, 3})
}

// TestFix21NullNegationUnits: decision 8 at the evaluator level -
// NULL left operand, NULL list elements, both spellings.
func TestFix21NullNegationUnits(t *testing.T) {
	rec := whereTestRecord(map[string]any{
		"v":      json.Number("1"),
		"signal": "log",
		"ts":     "1",
		"sev":    "ERROR",
		// span_id and name absent -> NULL columns
	})
	cases := []struct {
		query string
		want  bool
	}{
		{"SELECT * FROM logs WHERE span_id IN ('x')", false},
		{"SELECT * FROM logs WHERE span_id NOT IN ('x')", true},
		{"SELECT * FROM logs WHERE NOT (span_id IN ('x'))", true},
		{"SELECT * FROM logs WHERE span_id NOT IN ('x', NULL)", true},
		{"SELECT * FROM logs WHERE NOT (span_id IN ('x', NULL))", true},
		{"SELECT * FROM logs WHERE span_id LIKE 'x'", false},
		{"SELECT * FROM logs WHERE span_id NOT LIKE 'x'", true},
		{"SELECT * FROM logs WHERE NOT (span_id LIKE 'x')", true},
		{"SELECT * FROM logs WHERE sev NOT LIKE NULL", true},
		{"SELECT * FROM logs WHERE NOT (sev LIKE NULL)", true},
		{"SELECT * FROM logs WHERE sev NOT IN ('ERROR', NULL)", false},
		{"SELECT * FROM logs WHERE NOT (sev IN ('ERROR', NULL))", false},
		{"SELECT * FROM logs WHERE sev NOT IN ('INFO', NULL)", true},
		{"SELECT * FROM logs WHERE NOT (sev IN ('INFO', NULL))", true},
	}
	for _, tc := range cases {
		if got := evalWhere(t, tc.query, rec); got != tc.want {
			t.Errorf("WHERE %q: got %v, want %v", tc.query, got, tc.want)
		}
	}
}
