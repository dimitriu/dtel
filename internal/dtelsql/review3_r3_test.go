package dtelsql

// Review 3 (review-codex-3.txt) R3 / doc-18 ISSUE 26: conditional-count
// predicate identity collision. The old predIdentity/predValueIdentity
// encoding wrote unescaped literal bytes and joined child identities
// with bare separators, so the single string 'ERROR,null' and the tuple
// ('ERROR', NULL) serialized identically; compileCountWhen then reused
// the first counter, dropped the second predicate and copied the first
// label onto both output columns. On testdata/sealed-logs-spans-metrics
// (two ERROR logs, none named ERROR,null) the projection returned
// ["0","0"] instead of ["0","2"] (reversed ["2","2"] instead of
// ["2","0"]), the HAVING variant returned no rows instead of one row
// ["0"], and "assert --require logs --empty" on it false-passed.
//
// Required behavior pinned here:
//   - the review's exact reproductions return the correct counts with
//     correct distinct labels, on both the direct and the prepared
//     path (TestReview3R3ProjectionCollision, TestReview3R3HavingCollision);
//   - distinct predicates never share an identity and equal predicates
//     always share one (TestReview3R3IdentityStates, white-box over the
//     compiled plan) - tuple arity, source side, lookup mode and key,
//     literal type and bind ordinal all stay part of the identity;
//   - differential property (review disposition 2): combined counts
//     equal independently evaluated single counts, in BOTH orders,
//     across SELECT, HAVING and ORDER BY, with quoted delimiters,
//     NULL tuples, binds, nested arithmetic and attr/res lookup keys
//     (TestReview3R3DifferentialSelect/Having/OrderBy).
//
// Every negative test in this file fails on the unfixed encoder and
// passes after the fix; the equal-predicate sharing controls pass in
// both.

import (
	"database/sql"
	"fmt"
	"sort"
	"testing"
)

// review3Pair is one differential predicate pair over the logs of
// testdata/sealed-logs-spans-metrics (rows: 1 ERROR, 2 INFO, 3 ERROR;
// attr attempt/retry only on row 1; res service.name=checkout and
// host.name=ci-runner-1 on all rows). wantP/wantQ pin the independent
// single counts; pairs whose wants differ give the differential check
// its teeth (a counter collision changes at least one combined value,
// row presence or row order).
type review3Pair struct {
	name   string
	p, q   string
	argsPQ []any // bind args when p is written before q
	argsQP []any // bind args when q is written before p
	pArgs  []any // bind args for the independent single of p
	qArgs  []any // bind args for the independent single of q
	wantP  int64
	wantQ  int64
}

var review3Pairs = []review3Pair{
	// The review's exact collision: one string ending in ",null" vs
	// the two-element tuple ending in a NULL node.
	{name: "review-null-tuple", p: "sev IN ('ERROR,null')", q: "sev IN ('ERROR', NULL)", wantP: 0, wantQ: 2},
	// The review's lit:0 variant: one string vs a two-element tuple.
	{name: "review-lit-collision", p: "sev IN ('ERROR,lit:0:INFO')", q: "sev IN ('ERROR', 'INFO')", wantP: 0, wantQ: 3},
	// Lookup key carrying an embedded identity fragment vs the
	// three-element tuple (arbitrary lookup keys were inserted
	// unescaped too).
	{name: "lookup-key-collision", p: "sev IN (res('service.name,lit:0:INFO'), 'ERROR')", q: "sev IN (res('service.name'), 'INFO', 'ERROR')", wantP: 2, wantQ: 3},
	// Quoted delimiter collision: the string 'x,lit:0:ERROR' vs the
	// tuple ('x', 'ERROR', ...).
	{name: "quoted-delimiter-collision", p: "sev IN ('x,lit:0:ERROR', 'INFO')", q: "sev IN ('x', 'ERROR', 'INFO')", wantP: 1, wantQ: 3},
	// Quoted delimiters that must NOT collide.
	{name: "quoted-delimiters", p: "sev IN ('ERROR', 'IN,FO')", q: "sev IN ('ERROR,IN', 'FO')", wantP: 2, wantQ: 0},
	// NULL tuple vs a plain equality.
	{name: "null-tuple", p: "sev IN (NULL)", q: "sev = 'ERROR'", wantP: 0, wantQ: 2},
	// Nested arithmetic inside the predicates.
	{name: "nested-arithmetic", p: "row_order + 1 > 2", q: "row_order * 10 = 10", wantP: 2, wantQ: 1},
	// Attribute lookup keys (attr and res).
	{name: "lookup-keys", p: "attr('attempt') = '9007199254740993'", q: "res('host.name') = 'ci-runner-1'", wantP: 1, wantQ: 3},
	// Lookup mode: attr vs attr_int on the same key (equal counts -
	// correctness control, distinctness pinned white-box below).
	{name: "lookup-mode", p: "attr('attempt') = '9007199254740993'", q: "attr_int('attempt') = 9007199254740993", wantP: 1, wantQ: 1},
	// Binds: two written question marks, distinct ordinals.
	{name: "binds", p: "sev = ?", q: "sev = ?",
		argsPQ: []any{"ERROR", "INFO"}, argsQP: []any{"INFO", "ERROR"},
		pArgs: []any{"ERROR"}, qArgs: []any{"INFO"}, wantP: 2, wantQ: 1},
	// Boolean literals.
	{name: "bool-literals", p: "TRUE", q: "FALSE", wantP: 3, wantQ: 0},
	// NOT vs the plain comparison.
	{name: "not", p: "NOT (sev = 'ERROR')", q: "sev = 'ERROR'", wantP: 1, wantQ: 2},
	// AND vs OR over the same operands.
	{name: "and-or", p: "sev = 'ERROR' AND row_order > 1", q: "sev = 'ERROR' OR row_order = 2", wantP: 1, wantQ: 3},
	// IS NULL over a lookup vs the equality over the same lookup.
	{name: "is-null", p: "attr('retry') IS NULL", q: "attr('retry') = 'true'", wantP: 2, wantQ: 1},
	// Plain distinct literals (control).
	{name: "plain", p: "sev = 'ERROR'", q: "sev = 'INFO'", wantP: 2, wantQ: 1},
}

// review3Single runs one independent conditional count over logs on
// both query paths (direct and prepared) and returns the count.
func review3Single(t *testing.T, db *sql.DB, pred string, args ...any) int64 {
	t.Helper()
	q := "SELECT COUNT(CASE WHEN " + pred + " THEN 1 END) FROM logs"
	_, rows := exprQueryBothPaths(t, db, q, args...)
	if len(rows) != 1 {
		t.Fatalf("single %q: %d rows, want exactly 1", q, len(rows))
	}
	n, ok := rows[0][0].(int64)
	if !ok {
		t.Fatalf("single %q: value %v (%T), want int64", q, rows[0][0], rows[0][0])
	}
	return n
}

// review3Combined runs the two-counter projection over logs on both
// paths and returns the single output row.
func review3Combined(t *testing.T, db *sql.DB, first, second string, args ...any) []any {
	t.Helper()
	q := "SELECT COUNT(CASE WHEN " + first + " THEN 1 END), COUNT(CASE WHEN " + second + " THEN 1 END) FROM logs"
	_, rows := exprQueryBothPaths(t, db, q, args...)
	if len(rows) != 1 {
		t.Fatalf("combined %q: %d rows, want exactly 1", q, len(rows))
	}
	if len(rows[0]) != 2 {
		t.Fatalf("combined %q: %d columns, want 2", q, len(rows[0]))
	}
	return rows[0]
}

// review3GroupCounts runs the per-group independent conditional count
// over logs on both paths and returns sev -> count.
func review3GroupCounts(t *testing.T, db *sql.DB, pred string, args ...any) map[string]int64 {
	t.Helper()
	q := "SELECT sev, COUNT(CASE WHEN " + pred + " THEN 1 END) FROM logs GROUP BY sev"
	_, rows := exprQueryBothPaths(t, db, q, args...)
	m := make(map[string]int64, len(rows))
	for _, r := range rows {
		key, ok := r[0].(string)
		if !ok {
			t.Fatalf("group counts %q: key %v (%T), want TEXT (the fixture has no NULL sev)", q, r[0], r[0])
		}
		n, ok := r[1].(int64)
		if !ok {
			t.Fatalf("group counts %q: value %v (%T), want int64", q, r[1], r[1])
		}
		m[key] = n
	}
	return m
}

// review3SortedKeys returns the map keys sorted by (value, key)
// ascending - the expected ORDER BY count, sev row order (TEXT keys
// compare by exact bytes, which matches Go string ordering).
func review3SortedKeys(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] < m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

// TestReview3R3ProjectionCollision pins the review's projection
// reproduction on the sealed fixture, both orders and both query
// paths: the two counters must stay distinct, return ["0","2"] (reversed
// ["2","0"]) and carry their own labels instead of copies of the first.
func TestReview3R3ProjectionCollision(t *testing.T) {
	db := openFixture(t)
	labelString := "COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END)"
	labelTuple := "COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END)"

	// Order A: the single string first.
	cols, rows := exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs")
	if len(rows) != 1 || rows[0][0] != int64(0) || rows[0][1] != int64(2) {
		t.Fatalf("order A: rows = %v, want [[0 2]]", rows)
	}
	if len(cols) != 2 || cols[0] != labelString || cols[1] != labelTuple {
		t.Fatalf("order A: cols = %v, want [%q %q]", cols, labelString, labelTuple)
	}

	// Order B: the tuple first.
	cols, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) FROM logs")
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(0) {
		t.Fatalf("order B: rows = %v, want [[2 0]]", rows)
	}
	if len(cols) != 2 || cols[0] != labelTuple || cols[1] != labelString {
		t.Fatalf("order B: cols = %v, want [%q %q]", cols, labelTuple, labelString)
	}

	// The review's lit:0 variant: 'ERROR,lit:0:INFO' vs ('ERROR','INFO').
	cols, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN sev IN ('ERROR,lit:0:INFO') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', 'INFO') THEN 1 END) FROM logs")
	if len(rows) != 1 || rows[0][0] != int64(0) || rows[0][1] != int64(3) {
		t.Fatalf("lit variant: rows = %v, want [[0 3]]", rows)
	}
	if len(cols) != 2 || cols[0] == cols[1] {
		t.Fatalf("lit variant: cols = %v, want two distinct labels", cols)
	}
}

// TestReview3R3HavingCollision pins the review's HAVING reproduction:
// the variant must return exactly one row ["0"] (the tuple counter is
// 2 > 0, so the global row survives with the string counter's 0), and
// the reversed variant must return no rows (0 > 0 is false).
func TestReview3R3HavingCollision(t *testing.T) {
	db := openFixture(t)
	_, rows := exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) FROM logs HAVING COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) > 0")
	if len(rows) != 1 || rows[0][0] != int64(0) {
		t.Fatalf("HAVING variant: rows = %v, want exactly one row [0]", rows)
	}
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs HAVING COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) > 0")
	if len(rows) != 0 {
		t.Fatalf("reversed HAVING variant: rows = %v, want none (0 > 0 is false)", rows)
	}
}

// review3WhenIdents plans the query and returns the whenIdent of every
// compiled conditional-count state, in slot order.
func review3WhenIdents(t *testing.T, q string) []string {
	t.Helper()
	p, err := planQuery(q)
	if err != nil {
		t.Fatalf("planQuery(%q): %v", q, err)
	}
	if p.group == nil {
		t.Fatalf("planQuery(%q): not a grouped plan", q)
	}
	var ids []string
	for _, a := range p.group.aggs {
		if a.kind == aggCountWhen {
			ids = append(ids, a.ident.whenIdent)
		}
	}
	return ids
}

// TestReview3R3IdentityStates pins the identity contract white-box over
// the compiled plan: distinct predicates never share an identity (tuple
// arity, source side, lookup mode and key, literal type and bind
// ordinal all stay significant) and equal predicates always share one
// state across SELECT, HAVING and ORDER BY.
func TestReview3R3IdentityStates(t *testing.T) {
	distinct := []struct{ name, q string }{
		{"null-tuple-vs-string", "SELECT COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs"},
		{"lit-collision", "SELECT COUNT(CASE WHEN sev IN ('ERROR,lit:0:INFO') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', 'INFO') THEN 1 END) FROM logs"},
		{"lookup-key-collision", "SELECT COUNT(CASE WHEN sev IN (res('service.name,lit:0:INFO'), 'ERROR') THEN 1 END), COUNT(CASE WHEN sev IN (res('service.name'), 'INFO', 'ERROR') THEN 1 END) FROM logs"},
		{"quoted-delimiter-collision", "SELECT COUNT(CASE WHEN sev IN ('x,lit:0:ERROR', 'INFO') THEN 1 END), COUNT(CASE WHEN sev IN ('x', 'ERROR', 'INFO') THEN 1 END) FROM logs"},
		{"tuple-arity", "SELECT COUNT(CASE WHEN sev IN ('ERROR') THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', 'ERROR') THEN 1 END) FROM logs"},
		{"null-vs-string-null", "SELECT COUNT(CASE WHEN sev IN (NULL) THEN 1 END), COUNT(CASE WHEN sev IN ('null') THEN 1 END) FROM logs"},
		{"literal-type", "SELECT COUNT(CASE WHEN row_order = 1 THEN 1 END), COUNT(CASE WHEN row_order = 1.0 THEN 1 END) FROM logs"},
		{"bind-ordinals", "SELECT COUNT(CASE WHEN sev = ? THEN 1 END), COUNT(CASE WHEN sev = ? THEN 1 END) FROM logs"},
		{"lookup-mode", "SELECT COUNT(CASE WHEN attr('attempt') = '9007199254740993' THEN 1 END), COUNT(CASE WHEN attr_int('attempt') = 9007199254740993 THEN 1 END) FROM logs"},
		{"lookup-key", "SELECT COUNT(CASE WHEN attr('a') = 'x' THEN 1 END), COUNT(CASE WHEN attr('b') = 'x' THEN 1 END) FROM logs"},
		{"lookup-object", "SELECT COUNT(CASE WHEN attr('k') = 'x' THEN 1 END), COUNT(CASE WHEN res('k') = 'x' THEN 1 END) FROM logs"},
		{"column", "SELECT COUNT(CASE WHEN sev = 'ERROR' THEN 1 END), COUNT(CASE WHEN service = 'ERROR' THEN 1 END) FROM logs"},
		{"arith-structure", "SELECT COUNT(CASE WHEN row_order + 1 > 2 THEN 1 END), COUNT(CASE WHEN row_order + 2 > 3 THEN 1 END) FROM logs"},
		{"and-vs-or", "SELECT COUNT(CASE WHEN sev = 'ERROR' AND row_order > 1 THEN 1 END), COUNT(CASE WHEN sev = 'ERROR' OR row_order > 1 THEN 1 END) FROM logs"},
		{"not-vs-plain", "SELECT COUNT(CASE WHEN NOT (sev = 'ERROR') THEN 1 END), COUNT(CASE WHEN sev = 'ERROR' THEN 1 END) FROM logs"},
		{"bool-literals", "SELECT COUNT(CASE WHEN TRUE THEN 1 END), COUNT(CASE WHEN FALSE THEN 1 END) FROM logs"},
		{"join-sides", "SELECT COUNT(CASE WHEN l.sev = 'ERROR' THEN 1 END), COUNT(CASE WHEN s.status = 'ERROR' THEN 1 END) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"},
	}
	for _, d := range distinct {
		ids := review3WhenIdents(t, d.q)
		if len(ids) != 2 {
			t.Errorf("%s: %d conditional-count states %q, want 2 distinct", d.name, len(ids), ids)
			continue
		}
		if ids[0] == ids[1] {
			t.Errorf("%s: both predicates share identity %q, want distinct", d.name, ids[0])
		}
	}

	equal := []struct{ name, q string }{
		{"select-having-orderby", "SELECT sev, COUNT(CASE WHEN sev = 'ERROR' THEN 1 END) FROM logs GROUP BY sev HAVING COUNT(CASE WHEN sev = 'ERROR' THEN 1 END) > 0 ORDER BY COUNT(CASE WHEN sev = 'ERROR' THEN 1 END)"},
		{"else-null", "SELECT COUNT(CASE WHEN sev = 'ERROR' THEN 1 END), COUNT(CASE WHEN sev = 'ERROR' THEN 1 ELSE NULL END) FROM logs"},
		{"qualified", "SELECT COUNT(CASE WHEN sev = 'ERROR' THEN 1 END), COUNT(CASE WHEN logs.sev = 'ERROR' THEN 1 END) FROM logs"},
		{"same-lookup", "SELECT COUNT(CASE WHEN attr('attempt') = '9007199254740993' THEN 1 END), COUNT(CASE WHEN attr('attempt') = '9007199254740993' THEN 1 END) FROM logs"},
		{"same-arith", "SELECT COUNT(CASE WHEN row_order + 1 > 2 THEN 1 END), COUNT(CASE WHEN row_order + 1 > 2 THEN 1 END) FROM logs"},
		{"same-tuple", "SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END), COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs"},
		{"same-not", "SELECT COUNT(CASE WHEN NOT (sev = 'ERROR') THEN 1 END), COUNT(CASE WHEN NOT (sev = 'ERROR') THEN 1 END) FROM logs"},
	}
	for _, e := range equal {
		ids := review3WhenIdents(t, e.q)
		if len(ids) != 1 {
			t.Errorf("%s: %d conditional-count states %q, want 1 shared", e.name, len(ids), ids)
		}
	}
}

// TestReview3R3DifferentialSelect compares the combined two-counter
// projection against independently evaluated single counts, in both
// orders, on both query paths, for every pair in review3Pairs.
func TestReview3R3DifferentialSelect(t *testing.T) {
	db := openFixture(t)
	for _, pr := range review3Pairs {
		t.Run(pr.name, func(t *testing.T) {
			cp := review3Single(t, db, pr.p, pr.pArgs...)
			cq := review3Single(t, db, pr.q, pr.qArgs...)
			if cp != pr.wantP || cq != pr.wantQ {
				t.Fatalf("independent singles: got [%d %d], want the pinned [%d %d]", cp, cq, pr.wantP, pr.wantQ)
			}
			if got := review3Combined(t, db, pr.p, pr.q, pr.argsPQ...); got[0] != cp || got[1] != cq {
				t.Errorf("combined (p,q): %v, want the independent singles [%d %d]", got, cp, cq)
			}
			if got := review3Combined(t, db, pr.q, pr.p, pr.argsQP...); got[0] != cq || got[1] != cp {
				t.Errorf("combined (q,p): %v, want the independent singles [%d %d]", got, cq, cp)
			}
		})
	}
}

// TestReview3R3DifferentialHaving compares HAVING-filtered conditional
// counts against the independent singles, in both orders: the row
// survives exactly when the HAVING counter's own independent count
// satisfies the filter, and the projected value is always the SELECT
// counter's own independent count. The value-pinning form
// (HAVING count = N) keeps its teeth when the independent count is 0.
func TestReview3R3DifferentialHaving(t *testing.T) {
	db := openFixture(t)
	for _, pr := range review3Pairs {
		t.Run(pr.name, func(t *testing.T) {
			cp := review3Single(t, db, pr.p, pr.pArgs...)
			cq := review3Single(t, db, pr.q, pr.qArgs...)

			q1 := "SELECT COUNT(CASE WHEN " + pr.p + " THEN 1 END) FROM logs HAVING COUNT(CASE WHEN " + pr.q + " THEN 1 END) > 0"
			_, rows := exprQueryBothPaths(t, db, q1, pr.argsPQ...)
			wantRows := 0
			if cq > 0 {
				wantRows = 1
			}
			if len(rows) != wantRows {
				t.Errorf("HAVING q > 0: %d rows, want %d (independent q count %d)", len(rows), wantRows, cq)
			} else if wantRows == 1 && rows[0][0] != cp {
				t.Errorf("HAVING q > 0: value %v, want the independent p count %d", rows[0][0], cp)
			}

			q2 := "SELECT COUNT(CASE WHEN " + pr.q + " THEN 1 END) FROM logs HAVING COUNT(CASE WHEN " + pr.p + " THEN 1 END) > 0"
			_, rows = exprQueryBothPaths(t, db, q2, pr.argsQP...)
			wantRows = 0
			if cp > 0 {
				wantRows = 1
			}
			if len(rows) != wantRows {
				t.Errorf("HAVING p > 0 (reversed): %d rows, want %d (independent p count %d)", len(rows), wantRows, cp)
			} else if wantRows == 1 && rows[0][0] != cq {
				t.Errorf("HAVING p > 0 (reversed): value %v, want the independent q count %d", rows[0][0], cq)
			}

			q3 := fmt.Sprintf("SELECT COUNT(CASE WHEN %s THEN 1 END) FROM logs HAVING COUNT(CASE WHEN %s THEN 1 END) = %d", pr.p, pr.q, cq)
			_, rows = exprQueryBothPaths(t, db, q3, pr.argsPQ...)
			if len(rows) != 1 || rows[0][0] != cp {
				t.Errorf("HAVING q = %d: rows %v, want exactly one row [%d]", cq, rows, cp)
			}
		})
	}
}

// TestReview3R3DifferentialOrderBy compares the grouped projection
// ordered by the second counter against independently evaluated
// per-group counts, in both orders: the row order must follow the ORDER
// BY counter's own per-group counts (ties broken by sev) and every
// projected value must equal the SELECT counter's own per-group count.
func TestReview3R3DifferentialOrderBy(t *testing.T) {
	db := openFixture(t)
	for _, pr := range review3Pairs {
		t.Run(pr.name, func(t *testing.T) {
			gP := review3GroupCounts(t, db, pr.p, pr.pArgs...)
			gQ := review3GroupCounts(t, db, pr.q, pr.qArgs...)
			if len(gP) == 0 || len(gQ) == 0 {
				t.Fatalf("independent group counts empty: %v / %v", gP, gQ)
			}

			q1 := "SELECT sev, COUNT(CASE WHEN " + pr.p + " THEN 1 END) FROM logs GROUP BY sev ORDER BY COUNT(CASE WHEN " + pr.q + " THEN 1 END), sev"
			_, rows := exprQueryBothPaths(t, db, q1, pr.argsPQ...)
			want := review3SortedKeys(gQ)
			if len(rows) != len(want) {
				t.Fatalf("ORDER BY q: %d rows, want %d", len(rows), len(want))
			}
			for i, key := range want {
				if rows[i][0] != key || rows[i][1] != gP[key] {
					t.Errorf("ORDER BY q row %d: %v, want [%s %d] (order by the independent q counts %v)", i, rows[i], key, gP[key], gQ)
				}
			}

			q2 := "SELECT sev, COUNT(CASE WHEN " + pr.q + " THEN 1 END) FROM logs GROUP BY sev ORDER BY COUNT(CASE WHEN " + pr.p + " THEN 1 END), sev"
			_, rows = exprQueryBothPaths(t, db, q2, pr.argsQP...)
			want = review3SortedKeys(gP)
			if len(rows) != len(want) {
				t.Fatalf("ORDER BY p (reversed): %d rows, want %d", len(rows), len(want))
			}
			for i, key := range want {
				if rows[i][0] != key || rows[i][1] != gQ[key] {
					t.Errorf("ORDER BY p (reversed) row %d: %v, want [%s %d] (order by the independent p counts %v)", i, rows[i], key, gQ[key], gP)
				}
			}
		})
	}
}
