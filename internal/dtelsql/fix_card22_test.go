package dtelsql

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Card 22 (wave 1 review fixes, review-codex-1.txt findings 5, 6 and
// 9): planner/rows/conn ownership regression tests. Every query runs
// on BOTH paths (db.Query direct and db.Prepare + stmt.Query),
// consuming Rows.Next and checking Rows.Err, per the review's
// instructions. Each test fails on the unfixed code; verified in a
// scratch worktree at the parent commit (see LEDGER.md).

// fixQueryError runs the query on one path and returns the error
// surfaced AT QUERY TIME; rows, if any, are closed without
// iterating. Used to assert that argument rejection happens when the
// query is issued, not later during iteration.
func fixQueryError(t *testing.T, path string, db *sql.DB, query string, args ...any) error {
	t.Helper()
	var r *sql.Rows
	var err error
	switch path {
	case "direct":
		r, err = db.Query(query, args...)
	case "prepared":
		var stmt *sql.Stmt
		stmt, err = db.Prepare(query)
		if err == nil {
			defer stmt.Close()
			r, err = stmt.Query(args...)
		}
	default:
		t.Fatalf("unknown path %q", path)
	}
	if r != nil {
		r.Close()
	}
	return err
}

// fixExpectErrorBothPaths runs the query on both paths and asserts
// both fail with the same unsupported-feature error naming the
// feature substring.
func fixExpectErrorBothPaths(t *testing.T, db *sql.DB, query, feature string) {
	t.Helper()
	for _, path := range []string{"direct", "prepared"} {
		err := fixQueryError(t, path, db, query)
		if err == nil {
			t.Errorf("%s: %q: expected an error, got none", path, query)
			continue
		}
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %q: error %q is not ErrUnsupported", path, query, err)
		}
		if !strings.Contains(err.Error(), "dtelsql: unsupported feature:") {
			t.Errorf("%s: %q: error %q lacks the unsupported-feature prefix", path, query, err)
		}
		if !strings.Contains(err.Error(), feature) {
			t.Errorf("%s: %q: error %q does not name %q", path, query, err, feature)
		}
	}
	// Both paths must surface the identical error text (one error
	// source, D18/D24).
	d := fixQueryError(t, "direct", db, query)
	p := fixQueryError(t, "prepared", db, query)
	if d == nil || p == nil || d.Error() != p.Error() {
		t.Errorf("%q: path error text disagreement: %v vs %v", query, d, p)
	}
}

// ---------------------------------------------------------------------------
// Finding 5: Columns() exposed the internal slice - caller mutation
// of the returned names redirected the projection loop and poisoned
// the reused prepared statement (rows.go:78, exec.go:42).
// ---------------------------------------------------------------------------

// TestFix22ColumnsMutationStreaming: prepare SELECT sev FROM logs,
// mutate the returned column names before the first Next, verify
// Columns() again is unchanged, scan and confirm the values are
// still sev; repeat the query with the pool limited to one
// connection so the same prepared driver statement is reused.
func TestFix22ColumnsMutationStreaming(t *testing.T) {
	db := openFixture(t)
	db.SetMaxOpenConns(1)
	stmt, err := db.Prepare("SELECT sev FROM logs")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	for attempt := 0; attempt < 2; attempt++ {
		r, err := stmt.Query()
		if err != nil {
			t.Fatalf("attempt %d: stmt.Query: %v", attempt, err)
		}
		names, err := r.Columns()
		if err != nil {
			t.Fatalf("attempt %d: Columns: %v", attempt, err)
		}
		names[0] = "body" // the review's mutation, before first Next
		again, err := r.Columns()
		if err != nil {
			t.Fatalf("attempt %d: Columns again: %v", attempt, err)
		}
		if again[0] != "sev" {
			t.Errorf("attempt %d: Columns() after mutation = %v, want [sev] (returned slice must be a copy)", attempt, again)
		}
		var got []string
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				t.Fatalf("attempt %d: Scan: %v", attempt, err)
			}
			got = append(got, s)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("attempt %d: Rows.Err: %v", attempt, err)
		}
		r.Close()
		want := []string{"ERROR", "INFO", "ERROR"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("attempt %d: scanned values = %v, want %v (mutation must not redirect projection)", attempt, got, want)
		}
	}
	// Direct path: a fresh plan per query, but the returned Rows must
	// still not expose the projection's slice.
	r, err := db.Query("SELECT sev FROM logs")
	if err != nil {
		t.Fatalf("direct Query: %v", err)
	}
	names, err := r.Columns()
	if err != nil {
		t.Fatalf("direct Columns: %v", err)
	}
	names[0] = "body"
	var got []string
	for r.Next() {
		var s string
		if err := r.Scan(&s); err != nil {
			t.Fatalf("direct Scan: %v", err)
		}
		got = append(got, s)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("direct Rows.Err: %v", err)
	}
	r.Close()
	want := []string{"ERROR", "INFO", "ERROR"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("direct: scanned values = %v, want %v", got, want)
	}
}

// TestFix22ColumnsMutationOrdered: the same mutation against an
// ordered result (the buffer path projects through the same slice).
func TestFix22ColumnsMutationOrdered(t *testing.T) {
	db := openFixture(t)
	db.SetMaxOpenConns(1)
	stmt, err := db.Prepare("SELECT sev, row_order FROM logs ORDER BY row_order DESC")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	for attempt := 0; attempt < 2; attempt++ {
		r, err := stmt.Query()
		if err != nil {
			t.Fatalf("attempt %d: stmt.Query: %v", attempt, err)
		}
		names, err := r.Columns()
		if err != nil {
			t.Fatalf("attempt %d: Columns: %v", attempt, err)
		}
		names[0] = "body"
		again, err := r.Columns()
		if err != nil {
			t.Fatalf("attempt %d: Columns again: %v", attempt, err)
		}
		if again[0] != "sev" || again[1] != "row_order" {
			t.Errorf("attempt %d: Columns() after mutation = %v, want [sev row_order]", attempt, again)
		}
		var got [][2]any
		for r.Next() {
			var s string
			var n int64
			if err := r.Scan(&s, &n); err != nil {
				t.Fatalf("attempt %d: Scan: %v", attempt, err)
			}
			got = append(got, [2]any{s, n})
		}
		if err := r.Err(); err != nil {
			t.Fatalf("attempt %d: Rows.Err: %v", attempt, err)
		}
		r.Close()
		want := [][2]any{{"ERROR", int64(3)}, {"INFO", int64(2)}, {"ERROR", int64(1)}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("attempt %d: scanned rows = %v, want %v", attempt, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Finding 6: a parenthesized query block silently lost its LIMIT -
// vitess merges inner and outer ORDER BY/LIMIT/OFFSET into one Select
// node before the whitelist runs.
// ---------------------------------------------------------------------------

// TestFix22ParenQueryBlocksRejected: the review's two reproducers
// plus comment-prefixed and nested variants must fail with a clear
// unsupported-feature error on both paths.
func TestFix22ParenQueryBlocksRejected(t *testing.T) {
	db := openFixture(t)
	queries := []string{
		// The review's reproducers.
		"(SELECT row_order FROM logs ORDER BY row_order ASC LIMIT 1) ORDER BY row_order DESC",
		"(SELECT row_order FROM logs LIMIT 1 OFFSET 1) LIMIT 3",
		// Leading comments must not hide the block.
		"-- leading comment\n(SELECT row_order FROM logs LIMIT 1)",
		"/* block comment */ (SELECT row_order FROM logs LIMIT 1) LIMIT 2",
		"# hash comment\n(SELECT row_order FROM logs LIMIT 1)",
		// Nested parentheses.
		"((SELECT row_order FROM logs LIMIT 1))",
		"( /* inner */ SELECT row_order FROM logs LIMIT 1 )",
	}
	for _, q := range queries {
		fixExpectErrorBothPaths(t, db, q, "parenthesized query block")
	}
}

// TestFix22ParenInWhereStillWorks: parentheses inside WHERE (and
// around expressions) keep working - the guard only rejects a
// leading parenthesized query block.
func TestFix22ParenInWhereStillWorks(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE (sev = 'ERROR')", []int64{1, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev IN ('ERROR', 'INFO')", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE (sev = 'ERROR' OR sev = 'INFO') AND (ts_ns > 0)", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev = 'INFO')", []int64{1, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE (ts_ns >= 1797076800000000001 AND ts_ns <= 1797076800000000002)", []int64{1, 2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE ((sev = 'ERROR'))", []int64{1, 3})
}

// ---------------------------------------------------------------------------
// Finding 9: a query kept reading the caller's mutable argument
// buffer - conversion to string happened at evaluation time, inside
// Rows.Next.
// ---------------------------------------------------------------------------

// TestFix22ArgBufferMutationBeforeFirstNext: mutating the caller's
// []byte after the query is issued but before the first Next must
// not change the result, on both paths.
func TestFix22ArgBufferMutationBeforeFirstNext(t *testing.T) {
	db := openFixture(t)
	query := "SELECT row_order FROM logs WHERE sev = ?"
	// Direct path.
	b := []byte("ERROR")
	r, err := db.Query(query, b)
	if err != nil {
		t.Fatalf("direct Query: %v", err)
	}
	copy(b, "DEBUG") // same length; mutates the caller's buffer
	rows := fixCollectRows(t, r)
	if got := fixRowOrdersOf(rows); !reflect.DeepEqual(got, []int64{1, 3}) {
		t.Errorf("direct: row_order = %v, want [1 3] (mutation before first Next must not matter)", got)
	}
	// Prepared path.
	stmt, err := db.Prepare(query)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	b2 := []byte("ERROR")
	r2, err := stmt.Query(b2)
	if err != nil {
		t.Fatalf("prepared Query: %v", err)
	}
	copy(b2, "DEBUG")
	rows = fixCollectRows(t, r2)
	if got := fixRowOrdersOf(rows); !reflect.DeepEqual(got, []int64{1, 3}) {
		t.Errorf("prepared: row_order = %v, want [1 3]", got)
	}
}

// TestFix22ArgBufferMutationBetweenNext: mutating the caller's
// []byte between Next calls must not change the predicate within a
// result, on both paths.
func TestFix22ArgBufferMutationBetweenNext(t *testing.T) {
	db := openFixture(t)
	query := "SELECT row_order FROM logs WHERE sev = ?"
	for _, path := range []string{"direct", "prepared"} {
		var r *sql.Rows
		b := []byte("ERROR")
		if path == "direct" {
			var err error
			r, err = db.Query(query, b)
			if err != nil {
				t.Fatalf("direct Query: %v", err)
			}
		} else {
			stmt, err := db.Prepare(query)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			defer stmt.Close()
			r, err = stmt.Query(b)
			if err != nil {
				t.Fatalf("prepared Query: %v", err)
			}
		}
		var got []int64
		if !r.Next() {
			t.Fatalf("%s: expected a first row (err %v)", path, r.Err())
		}
		var n int64
		if err := r.Scan(&n); err != nil {
			t.Fatalf("%s: Scan: %v", path, err)
		}
		got = append(got, n)
		copy(b, "DEBUG") // mutate between Next calls
		for r.Next() {
			if err := r.Scan(&n); err != nil {
				t.Fatalf("%s: Scan: %v", path, err)
			}
			got = append(got, n)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("%s: Rows.Err: %v", path, err)
		}
		r.Close()
		if !reflect.DeepEqual(got, []int64{1, 3}) {
			t.Errorf("%s: row_order = %v, want [1 3] (mutation between Next calls must not matter)", path, got)
		}
	}
}

// TestFix22ArgBufferConcurrentMutation: a goroutine mutating the
// caller's buffer while rows are consumed must not race with the
// query (run under -race) and must not change the result, on both
// paths. On the unfixed code Rows.Next read the buffer during
// evaluation - a data race with the mutator.
func TestFix22ArgBufferConcurrentMutation(t *testing.T) {
	db := openFixture(t)
	query := "SELECT row_order FROM logs WHERE sev = ?"
	for _, path := range []string{"direct", "prepared"} {
		b := []byte("ERROR")
		var r *sql.Rows
		var err error
		if path == "direct" {
			r, err = db.Query(query, b)
		} else {
			var stmt *sql.Stmt
			stmt, err = db.Prepare(query)
			if err == nil {
				defer stmt.Close()
				r, err = stmt.Query(b)
			}
		}
		if err != nil {
			t.Fatalf("%s: Query: %v", path, err)
		}
		// The mutator starts only after the query was issued.
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < 2000; i++ {
				copy(b, "DEBUG")
				copy(b, "ERROR")
			}
		}()
		rows := fixCollectRows(t, r)
		<-done
		if got := fixRowOrdersOf(rows); !reflect.DeepEqual(got, []int64{1, 3}) {
			t.Errorf("%s: row_order = %v, want [1 3]", path, got)
		}
	}
}

// TestFix22ArgRejectedAtQueryTime: unsupported argument types
// (time.Time per D23) are rejected when the query is issued, on both
// paths - independent of short-circuiting (LIMIT 0) and of empty
// tables (an absent signal yields zero rows without evaluating
// WHERE). On the unfixed code the rejection happened at evaluation
// time inside Next, or never.
func TestFix22ArgRejectedAtQueryTime(t *testing.T) {
	db := openFixture(t)
	for _, path := range []string{"direct", "prepared"} {
		err := fixQueryError(t, path, db, "SELECT row_order FROM logs WHERE sev = ?", time.Now())
		if err == nil {
			t.Errorf("%s: time.Time argument accepted at query time", path)
		} else if !strings.Contains(err.Error(), "time.Time") {
			t.Errorf("%s: error %q does not name time.Time", path, err)
		}
		// LIMIT 0 short-circuits the scan; rejection must not depend
		// on it.
		err = fixQueryError(t, path, db, "SELECT row_order FROM logs WHERE sev = ? LIMIT 0", time.Now())
		if err == nil {
			t.Errorf("%s: time.Time argument with LIMIT 0 accepted at query time", path)
		} else if !strings.Contains(err.Error(), "time.Time") {
			t.Errorf("%s: LIMIT 0 error %q does not name time.Time", path, err)
		}
	}
	// Empty table: a run without a logs signal answers with zero rows
	// (D9) and never evaluates WHERE - the rejection must still fire.
	dir := writeRun(t, map[string]string{"span": goodLogLine + "\n"})
	db2 := openDir(t, dir)
	for _, path := range []string{"direct", "prepared"} {
		err := fixQueryError(t, path, db2, "SELECT row_order FROM logs WHERE sev = ?", time.Now())
		if err == nil {
			t.Errorf("%s: time.Time argument over an absent signal accepted at query time", path)
		} else if !strings.Contains(err.Error(), "time.Time") {
			t.Errorf("%s: absent-signal error %q does not name time.Time", path, err)
		}
	}
}

// fixRowOrdersOf extracts column 0 of every row as int64 row_order.
func fixRowOrdersOf(rows [][]any) []int64 {
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		n, _ := r[0].(int64)
		out = append(out, n)
	}
	return out
}
