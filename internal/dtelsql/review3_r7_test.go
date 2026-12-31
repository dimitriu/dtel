package dtelsql

// Review 3 (review-codex-3.txt) R7 / doc-18 ISSUE 30: the computed
// value can be right while its explanation is wrong. Four fixes are
// pinned here:
//
//   1. PRECEDENCE-PRESERVING LABELS (TestReview3R7PrecedenceLabels,
//      TestReview3R7PrecedenceLabelRoundTrip): the label renderer used
//      to drop parentheses, so "(sev = 'ERROR' OR sev = 'INFO') AND
//      row_order = 2" and "sev = 'ERROR' OR (sev = 'INFO' AND
//      row_order = 2)" displayed the SAME header while counting 1 and
//      3 on testdata/sealed-logs-spans-metrics. Emitted labels now
//      parenthesize a boolean-composite child whose operator differs
//      from its parent's (OR under AND, AND under OR), so the displayed
//      text reflects the actual meaning; same-operator chains stay
//      bare (AND/OR are associative and vitess re-parses them
//      left-associatively, so the round trip is exact). The round-trip
//      test re-plans "SELECT <emitted label> FROM logs" and compares
//      the re-parsed predicate's structural identity (whenIdent) with
//      the original's - on the unfixed tree the two review predicates
//      re-parse to each other's tree and the test fails.
//   2. SOURCE-QUALIFIED LABELS in joins (TestReview3R7JoinQualifiedLabels):
//      predicate and arithmetic labels used to show bare "sev" where
//      the identity encodes a side; in a multi-source query the label
//      now carries the source's visible name (l.sev / s.status).
//      Single-source labels stay byte-identical (controls).
//   3. SIDE-AWARE ERROR FORMATTING (TestReview3R7SideAwareErrors,
//      TestReview3R7GroupOrdinal): computed-column, filter and sort-key
//      evaluation errors reuse failAgg's side-aware formatting - an
//      already side-wrapped conversion error (sideError) passes through
//      unwrapped, an evaluation over a join PAIR names BOTH partners'
//      file, line and alias (previously only the slot-0 line was
//      named, blaming logs line 3 for a divisor from spans line 2),
//      and single-table scans keep the ordinary file+line shape
//      byte-identical. Finalized-group errors (HAVING, ORDER BY,
//      projection, finalization) now carry the 1-based first-seen
//      group ordinal; group key values are never echoed.
//   4. CLAUSE ATTRIBUTION (TestReview3R7ClauseAttribution): the
//      compiler sets and restores the actual containing clause around
//      each clause compilation, independently of the row/group
//      evaluation scope, so an invalid conditional count in the SELECT
//      list reports the SELECT list (not WHERE) and the same call in
//      ORDER BY after HAVING reports ORDER BY (not HAVING).
//
// Plus the committed predicate-identity BYTE pin required by doc-18
// ISSUE 34a (TestReview3R7IdentityBytes): the exact whenIdent bytes of
// a representative predicate set, derived from the reviewed-correct
// implementation, so any future refactor that silently changes
// identity bytes fails.
//
// Every R7 behavior test in this file fails on the unfixed tree
// (wave-4 code e7fd97f; HEAD ced3659 adds doc-only commits) and
// passes after the fix; the controls pass in both. The identity byte
// pin passes in both by design - it pins the current, reviewed-correct
// bytes.

import (
	"database/sql"
	"strings"
	"testing"
)

// review3R7JoinON is the review's join condition, shared by the join
// reproductions below. The fixture is the package-level fixtureDir
// constant (testdata/sealed-logs-spans-metrics).
const review3R7JoinON = "l.trace_id = s.trace_id AND l.span_id = s.span_id"

// review3R7PlanIdents plans one query white-box and returns the
// whenIdent of every compiled conditional-count state, in slot order.
func review3R7PlanIdents(t *testing.T, q string) []string {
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

// review3R7PlanColumns plans one query white-box and returns its
// output column labels.
func review3R7PlanColumns(t *testing.T, q string) []string {
	t.Helper()
	p, err := planQuery(q)
	if err != nil {
		t.Fatalf("planQuery(%q): %v", q, err)
	}
	return p.columns
}

// TestReview3R7PrecedenceLabels pins the review's exact reproduction:
// the two predicates count 1 and 3 on the sealed fixture and must
// produce DIFFERENT headers that reflect their different meaning.
func TestReview3R7PrecedenceLabels(t *testing.T) {
	db := openFixture(t)
	predA := "(sev = 'ERROR' OR sev = 'INFO') AND row_order = 2"
	predB := "sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2)"
	queryA := "SELECT COUNT(CASE WHEN " + predA + " THEN 1 END) FROM logs"
	queryB := "SELECT COUNT(CASE WHEN " + predB + " THEN 1 END) FROM logs"

	colsA, rowsA := exprQueryBothPaths(t, db, queryA)
	if len(rowsA) != 1 || rowsA[0][0] != int64(1) {
		t.Fatalf("predicate A: rows = %v, want [[1]]", rowsA)
	}
	colsB, rowsB := exprQueryBothPaths(t, db, queryB)
	if len(rowsB) != 1 || rowsB[0][0] != int64(3) {
		t.Fatalf("predicate B: rows = %v, want [[3]]", rowsB)
	}

	// The exact expected parenthesized texts: the OR child of the AND
	// in A is parenthesized, the AND child of the OR in B is.
	wantA := "COUNT(CASE WHEN (sev = 'ERROR' OR sev = 'INFO') AND row_order = 2 THEN 1 END)"
	wantB := "COUNT(CASE WHEN sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2) THEN 1 END)"
	if len(colsA) != 1 || colsA[0] != wantA {
		t.Errorf("predicate A header = %q, want %q", colsA, wantA)
	}
	if len(colsB) != 1 || colsB[0] != wantB {
		t.Errorf("predicate B header = %q, want %q", colsB, wantB)
	}
	if colsA[0] == colsB[0] {
		t.Errorf("both headers are %q; the two predicates must display differently", colsA[0])
	}
}

// TestReview3R7PrecedenceLabelRoundTrip re-parses every emitted
// predicate label and compares the re-parsed predicate's structural
// identity with the original's: the displayed text must MEAN the same
// tree, not merely look similar. On the unfixed tree the renderer
// dropped parentheses, so predicate A's label re-parsed to predicate
// B's tree (identities differ) and this test fails.
func TestReview3R7PrecedenceLabelRoundTrip(t *testing.T) {
	preds := []string{
		"(sev = 'ERROR' OR sev = 'INFO') AND row_order = 2",
		"sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2)",
		"(row_order = 1 OR row_order = 2) AND (sev = 'ERROR' OR sev = 'INFO')",
		"sev = 'ERROR' AND (row_order = 1 OR row_order = 2) AND sev_num > 1",
		"NOT (sev = 'ERROR' OR row_order = 2) AND sev = 'INFO'",
		"row_order = 1 OR row_order = 2 OR row_order = 3",
		"sev = 'ERROR' AND row_order > 1 AND sev_num < 3",
		"(sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2)) AND sev_num > 0",
	}
	for _, pred := range preds {
		q := "SELECT COUNT(CASE WHEN " + pred + " THEN 1 END) FROM logs"
		ids := review3R7PlanIdents(t, q)
		if len(ids) != 1 {
			t.Fatalf("%q: %d conditional-count states, want 1", pred, len(ids))
		}
		cols := review3R7PlanColumns(t, q)
		if len(cols) != 1 {
			t.Fatalf("%q: %d columns, want 1", pred, len(cols))
		}
		// Re-plan the emitted label as a fresh query and compare
		// the re-parsed predicate's identity with the original's.
		re := "SELECT " + cols[0] + " FROM logs"
		reIds := review3R7PlanIdents(t, re)
		if len(reIds) != 1 {
			t.Fatalf("re-plan of %q: %d states, want 1", cols[0], len(reIds))
		}
		if reIds[0] != ids[0] {
			t.Errorf("predicate %q: label %q re-parses to a DIFFERENT tree\n  original identity %q\n  re-parsed identity %q",
				pred, cols[0], ids[0], reIds[0])
		}
	}
}

// TestReview3R7JoinQualifiedLabels pins the source qualifiers in join
// labels: a multi-source query's predicate and arithmetic labels carry
// the source's visible name, while single-source labels stay
// byte-identical (controls).
func TestReview3R7JoinQualifiedLabels(t *testing.T) {
	db := openFixture(t)
	join := " FROM logs l JOIN spans s ON " + review3R7JoinON

	// Conditional-count predicate label in a join: both column
	// references keep their qualifiers.
	cols, rows := exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN l.sev = 'ERROR' AND s.status = 'OK' THEN 1 END)"+join)
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("join conditional count: rows = %v, want [[1]]", rows)
	}
	want := "COUNT(CASE WHEN l.sev = 'ERROR' AND s.status = 'OK' THEN 1 END)"
	if len(cols) != 1 || cols[0] != want {
		t.Errorf("join predicate label = %q, want %q", cols, want)
	}

	// Arithmetic computed-column label in a join.
	cols, rows = exprQueryBothPaths(t, db, "SELECT s.row_order + 1"+join)
	if len(rows) != 2 || rows[0][0] != int64(2) || rows[1][0] != int64(3) {
		t.Fatalf("join arithmetic: rows = %v, want [[2] [3]]", rows)
	}
	if len(cols) != 1 || cols[0] != "(s.row_order + 1)" {
		t.Errorf("join arithmetic label = %q, want %q", cols, "(s.row_order + 1)")
	}

	// A self-join distinguishes the two sides by their aliases.
	cols = review3R7PlanColumns(t,
		"SELECT COUNT(CASE WHEN c.status = 'ERROR' AND p.status = 'OK' THEN 1 END)"+
			" FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
	wantSelf := "COUNT(CASE WHEN c.status = 'ERROR' AND p.status = 'OK' THEN 1 END)"
	if len(cols) != 1 || cols[0] != wantSelf {
		t.Errorf("self-join predicate label = %q, want %q", cols, wantSelf)
	}

	// Controls: single-source labels stay byte-identical (bare column
	// names, no parentheses around a flat same-operator chain of
	// comparisons).
	cols, _ = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN sev = 'ERROR' AND row_order > 1 THEN 1 END) FROM logs")
	wantCtrl := "COUNT(CASE WHEN sev = 'ERROR' AND row_order > 1 THEN 1 END)"
	if len(cols) != 1 || cols[0] != wantCtrl {
		t.Errorf("single-source predicate label = %q, want %q (unchanged)", cols, wantCtrl)
	}
	cols, _ = exprQueryBothPaths(t, db, "SELECT row_order + 1 FROM logs")
	if len(cols) != 1 || cols[0] != "(row_order + 1)" {
		t.Errorf("single-source arithmetic label = %q, want %q (unchanged)", cols, "(row_order + 1)")
	}
}

// review3R7Drain runs one query and returns the columns, the rows
// produced before the first error, and that error (nil on clean EOF).
func review3R7Drain(t *testing.T, db *sql.DB, q string) ([]string, [][]any, error) {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		out = append(out, vals)
	}
	return cols, out, rows.Err()
}

// TestReview3R7SideAwareErrors pins failAgg-style side-aware
// attribution for computed columns, filters and sort keys: the join
// division-by-zero reproductions must name BOTH partners (file, line
// and alias) and keep the expression's source qualifier, while the
// single-table control keeps its exact pre-fix text.
func TestReview3R7SideAwareErrors(t *testing.T) {
	db := openFixture(t)
	join := " FROM logs l JOIN spans s ON " + review3R7JoinON

	// The review's reproduction (a): the divisor comes from spans
	// line 2 (s.row_order = 2 on the second pair); the unfixed tree
	// named only logs line 3 and dropped the s. qualifier.
	joinCases := []struct{ name, q string }{
		{"computed column", "SELECT 1 / (s.row_order - 2)" + join},
		{"filter", "SELECT l.sev" + join + " WHERE 1 / (s.row_order - 2) > 0"},
		{"sort key", "SELECT l.sev" + join + " ORDER BY 1 / (s.row_order - 2)"},
	}
	for _, tc := range joinCases {
		directErr, preparedErr := exprQueryErrBothPaths(t, db, tc.q)
		for _, err := range []error{directErr, preparedErr} {
			if err == nil {
				t.Errorf("%s: query succeeded, want division by zero", tc.name)
				continue
			}
			msg := err.Error()
			for _, want := range []string{
				`logs.ndjson.zst: line 3 (source "l")`,
				`spans.ndjson.zst: line 2 (source "s")`,
				"(1 / (s.row_order - 2))",
				"division by zero",
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s: error %q lacks %q", tc.name, msg, want)
				}
			}
			if strings.Contains(msg, "(1 / (row_order - 2))") {
				t.Errorf("%s: error %q lost the s. qualifier", tc.name, msg)
			}
		}
	}

	// Single-table control: the ordinary file+line shape stays
	// byte-identical (the first row evaluates to -1; logs line 2 has
	// row_order = 2 and trips the zero divisor).
	control := "SELECT 1 / (row_order - 2) FROM logs"
	directErr, preparedErr := exprQueryErrBothPaths(t, db, control)
	wantCtrl := "dtelsql: scan logs.ndjson.zst: line 2: dtelsql: division by zero in arithmetic expression (1 / (row_order - 2)) (a zero divisor of either sign is an error, not NULL and not infinity)"
	for _, err := range []error{directErr, preparedErr} {
		if err == nil || err.Error() != wantCtrl {
			t.Errorf("single-table control: error = %v, want exactly %q", err, wantCtrl)
		}
	}
}

// TestReview3R7GroupOrdinal pins the first-seen group ordinal on
// finalized-group errors: the review's reproduction (b)
// "SELECT sev, 1 / (COUNT(*)-1) FROM logs GROUP BY sev" used to fail
// without identifying the group; the divisor is zero for the SECOND
// first-seen group (INFO, one log), so the error must name group 2.
func TestReview3R7GroupOrdinal(t *testing.T) {
	db := openFixture(t)

	// Streaming path (no ORDER BY): the first group (ERROR, count 2)
	// emits ["ERROR", 1]; the second group (INFO, count 1) trips the
	// zero divisor.
	cols, rows, err := review3R7Drain(t, db, "SELECT sev, 1 / (COUNT(*)-1) FROM logs GROUP BY sev")
	if err == nil {
		t.Fatalf("grouped division: query succeeded, want division by zero")
	}
	if len(rows) != 1 || rows[0][0] != "ERROR" || rows[0][1] != float64(1) {
		t.Errorf("grouped division: rows before the error = %v, want [[ERROR 1]]", rows)
	}
	want := "dtelsql: group 2 (first-seen order): dtelsql: division by zero in arithmetic expression (1 / (COUNT(*) - 1)) (a zero divisor of either sign is an error, not NULL and not infinity)"
	if err.Error() != want {
		t.Errorf("grouped division error = %q, want exactly %q", err.Error(), want)
	}
	_ = cols

	// The same ordinal on the buffered path (ORDER BY present),
	// in HAVING, and in an ORDER BY term.
	buffered := []struct{ name, q string }{
		{"buffered projection", "SELECT sev, 1 / (COUNT(*)-1) FROM logs GROUP BY sev ORDER BY sev"},
		{"HAVING", "SELECT sev FROM logs GROUP BY sev HAVING 1 / (COUNT(*)-1) > 0"},
		{"ORDER BY term", "SELECT sev FROM logs GROUP BY sev ORDER BY 1 / (COUNT(*)-1)"},
	}
	for _, tc := range buffered {
		directErr, preparedErr := exprQueryErrBothPaths(t, db, tc.q)
		for _, err := range []error{directErr, preparedErr} {
			if err == nil {
				t.Errorf("%s: query succeeded, want division by zero", tc.name)
				continue
			}
			if !strings.Contains(err.Error(), "dtelsql: group 2 (first-seen order): ") {
				t.Errorf("%s: error %q does not name group 2", tc.name, err.Error())
			}
			if !strings.Contains(err.Error(), "division by zero") {
				t.Errorf("%s: error %q lost the primary error", tc.name, err.Error())
			}
		}
	}

	// The global group is group 1.
	directErr, preparedErr := exprQueryErrBothPaths(t, db, "SELECT 1 / (COUNT(*)-3) FROM logs")
	for _, err := range []error{directErr, preparedErr} {
		if err == nil || !strings.Contains(err.Error(), "dtelsql: group 1 (first-seen order): ") {
			t.Errorf("global group: error = %v, want it to name group 1", err)
		}
	}

	// Positive control: a grouped query that succeeds is unchanged.
	_, rows, err = review3R7Drain(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev")
	if err != nil || len(rows) != 2 {
		t.Errorf("positive control: rows = %v, err = %v, want 2 rows and no error", rows, err)
	}
}

// TestReview3R7ClauseAttribution pins the containing-clause name on
// compile errors: the invalid conditional count COUNT(CASE WHEN sev
// THEN 1 END) (sev is TEXT, not a boolean) must report the clause it
// was written in. On the unfixed tree the SELECT-list cases reported
// WHERE (the clause leaked from the WHERE compilation, or the
// zero-value fallback) and the ORDER BY cases reported HAVING.
func TestReview3R7ClauseAttribution(t *testing.T) {
	cases := []struct {
		name    string
		q       string
		want    string // substring the error must contain
		notWant string // substring the error must NOT contain ("" skips)
	}{
		{"SELECT list", "SELECT COUNT(CASE WHEN sev THEN 1 END) FROM logs",
			"expression *sqlparser.ColName in the SELECT list", "in WHERE"},
		{"SELECT list after WHERE", "SELECT COUNT(CASE WHEN sev THEN 1 END) FROM logs WHERE row_order > 0",
			"expression *sqlparser.ColName in the SELECT list", "in WHERE"},
		{"SELECT list arithmetic", "SELECT COUNT(CASE WHEN sev THEN 1 END) + 1 FROM logs",
			"expression *sqlparser.ColName in the SELECT list", "in WHERE"},
		{"ORDER BY after HAVING", "SELECT COUNT(*) FROM logs HAVING COUNT(*) > 0 ORDER BY COUNT(CASE WHEN sev THEN 1 END)",
			"expression *sqlparser.ColName in ORDER BY", "in HAVING"},
		{"ORDER BY alone", "SELECT COUNT(*) FROM logs ORDER BY COUNT(CASE WHEN sev THEN 1 END)",
			"expression *sqlparser.ColName in ORDER BY", "in WHERE"},
		{"WHERE bool position (control)", "SELECT row_order FROM logs WHERE COUNT(CASE WHEN sev THEN 1 END)",
			"functions or aggregates in WHERE", ""},
		{"WHERE value position", "SELECT COUNT(*) FROM logs WHERE COUNT(CASE WHEN sev THEN 1 END) > 0",
			"functions or aggregates in WHERE", ""},
		{"HAVING (control)", "SELECT COUNT(*) FROM logs HAVING COUNT(CASE WHEN sev THEN 1 END) > 0",
			"expression *sqlparser.ColName in HAVING", ""},
	}
	for _, tc := range cases {
		_, err := planQuery(tc.q)
		if err == nil {
			t.Errorf("%s: planQuery succeeded, want a compile error", tc.name)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, tc.want) {
			t.Errorf("%s: error %q lacks %q", tc.name, msg, tc.want)
		}
		if tc.notWant != "" && strings.Contains(msg, tc.notWant) {
			t.Errorf("%s: error %q must not contain %q", tc.name, msg, tc.notWant)
		}
		// The same text must survive the driver path unchanged.
		db := openFixture(t)
		directErr, preparedErr := exprQueryErrBothPaths(t, db, tc.q)
		for _, derr := range []error{directErr, preparedErr} {
			if derr == nil || !strings.Contains(derr.Error(), tc.want) {
				t.Errorf("%s: driver-path error %v lacks %q", tc.name, derr, tc.want)
			}
		}
	}
}

// TestReview3R7IdentityBytes is the committed predicate-identity BYTE
// pin required by doc-18 ISSUE 34a. The exact whenIdent bytes below
// were DERIVED from the reviewed-correct implementation (wave-2's
// identJoin encoding as re-flattened by wave 4, commit e7fd97f) by
// planning each query white-box and printing aggSpec.ident.whenIdent;
// the derivation is frozen here so any future refactor that silently
// changes identity bytes fails this test.
//
// The encoding is identJoin's tagged, length-delimited field sequence:
// every field - and every child's WHOLE encoding - is written as its
// decimal byte length, a colon, then the raw bytes, so the string is
// uniquely decodable and no literal bytes, lookup keys or child
// identities can shift field or tuple boundaries. Node tags: "cmp"
// with the operator tag (eq/ne/lt/le/gt/ge/in/notin/like/notlike),
// "and"/"or"/"not", "isnull"/"isnotnull", "bool"; value nodes: "col"
// with the resolved source side and canonical column name, "lookup"
// with side, object, asInt and key, "lit" with the vitess value type
// (StrVal=0, IntVal=1, DecimalVal=2) and the raw literal bytes, "arg"
// with the placeholder ordinal, "null", "arith" with the operator
// symbol, "tuple" with the explicit arity. For example
// "3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR" decodes as:
//
//	3:cmp 2:eq            comparison node, operator "eq"
//	13:<13 bytes>         left child:  3:col 1:0 3:sev   (column, side 0, "sev")
//	15:<15 bytes>         right child: 3:lit 1:0 5:ERROR (literal, StrVal, "ERROR")
func TestReview3R7IdentityBytes(t *testing.T) {
	join := " FROM logs l JOIN spans s ON " + review3R7JoinON
	cases := []struct{ name, q, want string }{
		{"eq-literal", "SELECT COUNT(CASE WHEN sev = 'ERROR' THEN 1 END) FROM logs",
			"3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR"},
		{"tuple-arity-1", "SELECT COUNT(CASE WHEN sev IN ('ERROR') THEN 1 END) FROM logs",
			"3:cmp2:in13:3:col1:03:sev28:5:tuple1:115:3:lit1:05:ERROR"},
		{"tuple-arity-2-null", "SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL) THEN 1 END) FROM logs",
			"3:cmp2:in13:3:col1:03:sev36:5:tuple1:215:3:lit1:05:ERROR6:4:null"},
		{"tuple-arity-3", "SELECT COUNT(CASE WHEN sev IN ('ERROR', NULL, 'INFO') THEN 1 END) FROM logs",
			"3:cmp2:in13:3:col1:03:sev53:5:tuple1:315:3:lit1:05:ERROR6:4:null14:3:lit1:04:INFO"},
		{"literal-comma-null", "SELECT COUNT(CASE WHEN sev IN ('ERROR,null') THEN 1 END) FROM logs",
			"3:cmp2:in13:3:col1:03:sev34:5:tuple1:121:3:lit1:010:ERROR,null"},
		{"literal-lit-colon", "SELECT COUNT(CASE WHEN sev IN ('ERROR,lit:0:INFO') THEN 1 END) FROM logs",
			"3:cmp2:in13:3:col1:03:sev40:5:tuple1:127:3:lit1:016:ERROR,lit:0:INFO"},
		{"tuple-null-only", "SELECT COUNT(CASE WHEN sev IN (NULL) THEN 1 END) FROM logs",
			"3:cmp2:in13:3:col1:03:sev18:5:tuple1:16:4:null"},
		{"bind-ordinal-1", "SELECT COUNT(CASE WHEN sev = ? THEN 1 END) FROM logs",
			"3:cmp2:eq13:3:col1:03:sev8:3:arg1:1"},
		{"bind-ordinals-and", "SELECT COUNT(CASE WHEN sev = ? AND row_order > ? THEN 1 END) FROM logs",
			"3:and35:3:cmp2:eq13:3:col1:03:sev8:3:arg1:141:3:cmp2:gt19:3:col1:09:row_order8:3:arg1:2"},
		{"lookup-attr", "SELECT COUNT(CASE WHEN attr('attempt') = 'x' THEN 1 END) FROM logs",
			"3:cmp2:eq33:6:lookup1:04:attr5:false7:attempt11:3:lit1:01:x"},
		{"lookup-attr-int", "SELECT COUNT(CASE WHEN attr_int('attempt') = 5 THEN 1 END) FROM logs",
			"3:cmp2:eq32:6:lookup1:04:attr4:true7:attempt11:3:lit1:11:5"},
		{"lookup-res", "SELECT COUNT(CASE WHEN res('k') = 'x' THEN 1 END) FROM logs",
			"3:cmp2:eq26:6:lookup1:03:res5:false1:k11:3:lit1:01:x"},
		{"arith-inside", "SELECT COUNT(CASE WHEN row_order + 1 > 2 THEN 1 END) FROM logs",
			"3:cmp2:gt46:5:arith1:+19:3:col1:09:row_order11:3:lit1:11:111:3:lit1:11:2"},
		{"not", "SELECT COUNT(CASE WHEN NOT (sev = 'ERROR') THEN 1 END) FROM logs",
			"3:not43:3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR"},
		{"and", "SELECT COUNT(CASE WHEN sev = 'ERROR' AND row_order > 1 THEN 1 END) FROM logs",
			"3:and43:3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR45:3:cmp2:gt19:3:col1:09:row_order11:3:lit1:11:1"},
		{"or", "SELECT COUNT(CASE WHEN sev = 'ERROR' OR row_order > 1 THEN 1 END) FROM logs",
			"2:or43:3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR45:3:cmp2:gt19:3:col1:09:row_order11:3:lit1:11:1"},
		{"r7-predicate-a", "SELECT COUNT(CASE WHEN (sev = 'ERROR' OR sev = 'INFO') AND row_order = 2 THEN 1 END) FROM logs",
			"3:and95:2:or43:3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR42:3:cmp2:eq13:3:col1:03:sev14:3:lit1:04:INFO45:3:cmp2:eq19:3:col1:09:row_order11:3:lit1:11:2"},
		{"r7-predicate-b", "SELECT COUNT(CASE WHEN sev = 'ERROR' OR (sev = 'INFO' AND row_order = 2) THEN 1 END) FROM logs",
			"2:or43:3:cmp2:eq13:3:col1:03:sev15:3:lit1:05:ERROR98:3:and42:3:cmp2:eq13:3:col1:03:sev14:3:lit1:04:INFO45:3:cmp2:eq19:3:col1:09:row_order11:3:lit1:11:2"},
		{"is-null", "SELECT COUNT(CASE WHEN sev IS NULL THEN 1 END) FROM logs",
			"6:isnull13:3:col1:03:sev"},
		{"is-not-null", "SELECT COUNT(CASE WHEN sev IS NOT NULL THEN 1 END) FROM logs",
			"9:isnotnull13:3:col1:03:sev"},
		{"bool-true", "SELECT COUNT(CASE WHEN TRUE THEN 1 END) FROM logs",
			"4:bool4:true"},
		{"join-side-1", "SELECT COUNT(CASE WHEN s.status = 'ERROR' THEN 1 END)" + join,
			"3:cmp2:eq16:3:col1:16:status15:3:lit1:05:ERROR"},
		{"int-literal", "SELECT COUNT(CASE WHEN row_order = 1 THEN 1 END) FROM logs",
			"3:cmp2:eq19:3:col1:09:row_order11:3:lit1:11:1"},
		{"decimal-literal", "SELECT COUNT(CASE WHEN row_order = 1.0 THEN 1 END) FROM logs",
			"3:cmp2:eq19:3:col1:09:row_order13:3:lit1:23:1.0"},
	}
	seen := make(map[string]string, len(cases))
	for _, tc := range cases {
		ids := review3R7PlanIdents(t, tc.q)
		if len(ids) != 1 {
			t.Errorf("%s: %d conditional-count states, want 1", tc.name, len(ids))
			continue
		}
		if ids[0] != tc.want {
			t.Errorf("%s: identity bytes = %q, want %q", tc.name, ids[0], tc.want)
		}
		if prev, dup := seen[ids[0]]; dup {
			t.Errorf("%s: identity bytes collide with %s: %q", tc.name, prev, ids[0])
		} else {
			seen[ids[0]] = tc.name
		}
	}

	// The identity encodes the RESOLVED side, not the written
	// qualifier: a qualified and an unqualified reference to the same
	// side-0 column share one identity (single-source "sev" and
	// join-side "l.sev" are both side 0, column "sev").
	unqualified := review3R7PlanIdents(t, "SELECT COUNT(CASE WHEN sev = 'ERROR' THEN 1 END) FROM logs")
	qualified := review3R7PlanIdents(t, "SELECT COUNT(CASE WHEN logs.sev = 'ERROR' THEN 1 END) FROM logs")
	joinSide0 := review3R7PlanIdents(t, "SELECT COUNT(CASE WHEN l.sev = 'ERROR' THEN 1 END)"+join)
	if len(unqualified) != 1 || len(qualified) != 1 || len(joinSide0) != 1 {
		t.Fatalf(" qualifier equality: idents = %v / %v / %v", unqualified, qualified, joinSide0)
	}
	if unqualified[0] != qualified[0] || unqualified[0] != joinSide0[0] {
		t.Errorf("same resolved column must share one identity: %q vs %q vs %q",
			unqualified[0], qualified[0], joinSide0[0])
	}
	// ... while the same column name on the OTHER side stays distinct.
	joinSide1 := review3R7PlanIdents(t, "SELECT COUNT(CASE WHEN s.status = 'ERROR' THEN 1 END)"+join)
	if len(joinSide1) != 1 || joinSide1[0] == unqualified[0] {
		t.Errorf("side-1 column must not share the side-0 identity: %q vs %q", joinSide1, unqualified)
	}
}
