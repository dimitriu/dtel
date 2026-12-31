package dtelsql

// Review 4 (review-codex-4.txt) R5 / doc-18 ISSUE 41: generated labels
// must reparse to the SAME meaning. Two lead-reproduced cases on
// f57b8c0 (fixture testdata/sealed-logs-spans-metrics):
//
//   (a) Quoted alias: SELECT COUNT(CASE WHEN `1 - l`.row_order=1 THEN 1
//       END) FROM logs l JOIN spans `1 - l` ON ... returned ["1"] with
//       header COUNT(CASE WHEN 1 - l.row_order = 1 THEN 1 END) - the
//       backtick-quoted alias lost its quotes, and reusing the displayed
//       expression returned ["0"] (it reparsed as (1 - l.row_order) = 1).
//   (b) Backslash key: SELECT COUNT(CASE WHEN attr('attem\\pt') IS NULL
//       THEN 1 END) FROM logs with TWO literal backslashes returned ["3"]
//       while the displayed key contained ONE backslash; the one-backslash
//       reparse returned ["2"] with header attr('attempt').
//
// The fix renders generated labels with the parser's OWN quoting
// conventions (vitess): identifiers that would not reparse unquoted are
// backtick-quoted (internal backticks doubled), and string literals are
// escaped exactly the way the parser escapes them (sqlparser.String on a
// StrVal literal - backslash escapes per vitess's SQLEncodeMap). A
// displayed label therefore reparses to the same meaning.
//
// Every round-trip test here FAILS on the unfixed tree (the reparse
// returns a different result than the original) and passes after the fix.
// Labels stay independent of counter identity and parameter values: bind
// placeholders render as "?" and bound values never appear in labels.

import (
	"strings"
	"testing"
)

// review4R5JoinFrom is the FROM clause shared by the R5(a) round trip:
// the right source carries the backtick-quoted alias "1 - l".
const review4R5JoinFrom = " FROM logs l JOIN spans `1 - l` ON l.trace_id=`1 - l`.trace_id AND l.span_id=`1 - l`.span_id"

// TestReview4R5QuotedAliasRoundTrip pins R5(a): the displayed header of
// the quoted-alias query, used again as SQL in the same query shape,
// must produce the SAME result as the original query.
func TestReview4R5QuotedAliasRoundTrip(t *testing.T) {
	db := openFixture(t)
	orig := "SELECT COUNT(CASE WHEN `1 - l`.row_order=1 THEN 1 END)" + review4R5JoinFrom
	cols, rows := exprQueryBothPaths(t, db, orig)
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("original: rows = %v, want [[1]]", rows)
	}
	if len(cols) != 1 {
		t.Fatalf("original: %d columns, want 1", len(cols))
	}
	// The displayed header must keep the alias backtick-quoted (the
	// parser's identifier convention), so it reparses to the same
	// qualified reference instead of arithmetic.
	if !strings.Contains(cols[0], "`1 - l`.row_order") {
		t.Errorf("header = %q, want it to keep the backtick-quoted alias `1 - l`.row_order", cols[0])
	}
	// Round trip: reuse the displayed header as the SELECT expression in
	// the same query shape; the result must be identical.
	re := "SELECT " + cols[0] + review4R5JoinFrom
	_, rows2 := exprQueryBothPaths(t, db, re)
	if len(rows2) != 1 || rows2[0][0] != rows[0][0] {
		t.Errorf("round trip: original %v but displayed header %q reparsed to %v (want the same result)",
			rows, cols[0], rows2)
	}
}

// TestReview4R5BackslashKeyRoundTrip pins R5(b): the displayed header of
// the two-backslash lookup key, used again as SQL, must produce the SAME
// result as the original query.
func TestReview4R5BackslashKeyRoundTrip(t *testing.T) {
	db := openFixture(t)
	// The SQL text carries TWO literal backslashes; the parser decodes
	// them to a key with ONE backslash (attem\pt).
	orig := "SELECT COUNT(CASE WHEN attr('attem\\\\pt') IS NULL THEN 1 END) FROM logs"
	cols, rows := exprQueryBothPaths(t, db, orig)
	if len(rows) != 1 || rows[0][0] != int64(3) {
		t.Fatalf("original: rows = %v, want [[3]]", rows)
	}
	if len(cols) != 1 {
		t.Fatalf("original: %d columns, want 1", len(cols))
	}
	// The displayed key must escape the backslash the way the parser
	// does (doubled), so the label text carries TWO backslash bytes and
	// reparses to the same one-backslash key.
	if !strings.Contains(cols[0], "attem\\\\pt") {
		t.Errorf("header = %q, want the key escaped with a doubled backslash (attem\\\\pt)", cols[0])
	}
	// Round trip: reuse the displayed header as the SELECT expression.
	re := "SELECT " + cols[0] + " FROM logs"
	_, rows2 := exprQueryBothPaths(t, db, re)
	if len(rows2) != 1 || rows2[0][0] != rows[0][0] {
		t.Errorf("round trip: original %v but displayed header %q reparsed to %v (want the same result)",
			rows, cols[0], rows2)
	}
}

// TestReview4R5StringLiteralConventions pins the parser's string-literal
// escaping in generated lookup labels across the escape-relevant bytes:
// quote, backslash, newline, tab, and the preserved \% / \_ forms. Each
// displayed label must reparse to the same lookup key (round trip
// through the parser), which the result comparison proves.
func TestReview4R5StringLiteralConventions(t *testing.T) {
	db := openFixture(t)
	// key bytes -> SQL text that produces them (two-char escape sequences
	// are written as the parser decodes them).
	cases := []struct{ name, sqlKey string }{
		{"plain", "attempt"},
		{"quote", "it''s"},           // decoded key: it's
		{"backslash", "attem\\\\pt"}, // decoded key: attem\pt (one backslash)
		{"newline", "a\\nb"},         // decoded key: a<NL>b
		{"tab", "a\\tb"},             // decoded key: a<TAB>b
		{"percent", "a%b"},
		{"escaped-percent", "a\\%b"}, // decoded key keeps the backslash: a\%b
		{"underscore", "a_b"},
		{"escaped-underscore", "a\\_b"}, // decoded key keeps the backslash: a\_b
	}
	for _, tc := range cases {
		orig := "SELECT COUNT(CASE WHEN attr('" + tc.sqlKey + "') IS NULL THEN 1 END) FROM logs"
		cols, rows := exprQueryBothPaths(t, db, orig)
		if len(cols) != 1 {
			t.Fatalf("%s: %d columns, want 1", tc.name, len(cols))
		}
		re := "SELECT " + cols[0] + " FROM logs"
		cols2, rows2 := exprQueryBothPaths(t, db, re)
		if len(rows2) != 1 || len(rows) != 1 || rows2[0][0] != rows[0][0] {
			t.Errorf("%s: original %v but displayed header %q reparsed (as %q) to %v",
				tc.name, rows, cols[0], cols2, rows2)
		}
	}
}

// TestReview4R5LabelsIgnoreBindValues pins that labels stay independent
// of parameter values and counter identity: a bind placeholder renders
// as "?" and two executions with different bound values produce the same
// label (bound values never appear in labels).
func TestReview4R5LabelsIgnoreBindValues(t *testing.T) {
	db := openFixture(t)
	q := "SELECT COUNT(CASE WHEN attr('attempt') = ? THEN 1 END) FROM logs"
	cols1, _ := exprQueryBothPaths(t, db, q, "9007199254740993")
	cols2, _ := exprQueryBothPaths(t, db, q, "different-value")
	if len(cols1) != 1 || len(cols2) != 1 {
		t.Fatalf("columns = %v / %v, want one each", cols1, cols2)
	}
	if cols1[0] != cols2[0] {
		t.Errorf("label changed with the bound value: %q vs %q", cols1[0], cols2[0])
	}
	if !strings.Contains(cols1[0], "?") {
		t.Errorf("label = %q, want the bind placeholder rendered as ?", cols1[0])
	}
	for _, forbidden := range []string{"9007199254740993", "different-value"} {
		if strings.Contains(cols1[0], forbidden) {
			t.Errorf("label %q echoes the bound value %q", cols1[0], forbidden)
		}
	}
}
