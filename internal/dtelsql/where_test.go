package dtelsql

import (
	"database/sql/driver"
	"encoding/json"
	"testing"
)

// whereTestRecord builds a log record from raw decoded fields, the way
// the scanner would deliver them (json.Number preserved).
func whereTestRecord(fields map[string]any) *logRecord {
	return &logRecord{runID: "testrun", order: 1, line: 1, value: fields}
}

// evalWhere compiles the query's WHERE and evaluates it against rec.
func evalWhere(t *testing.T, query string, rec record, args ...driver.Value) bool {
	t.Helper()
	p, err := planQuery(query)
	if err != nil {
		t.Fatalf("planQuery(%q): %v", query, err)
	}
	if p.where == nil {
		t.Fatalf("planQuery(%q): no WHERE compiled", query)
	}
	if len(args) != p.bindVars {
		t.Fatalf("planQuery(%q): bindVars = %d, test gave %d args", query, p.bindVars, len(args))
	}
	// Card 27: the compiled predicate takes the candidate input; an
	// ordinary scan sets slot 0 only.
	m, err := p.where(&candidate{recs: [2]record{rec}, line: 1}, &evalCtx{args: args})
	if err != nil {
		t.Fatalf("evaluating %q: %v", query, err)
	}
	return m
}

// TestWhereEvaluation covers the WHERE semantics documented in
// where.go: comparisons, NULL logic, type mismatch, coercion, IN,
// LIKE, AND/OR/NOT, IS NULL and placeholder binding.
func TestWhereEvaluation(t *testing.T) {
	rec := whereTestRecord(map[string]any{
		"v":        json.Number("1"),
		"signal":   "log",
		"ts":       "1797076800000000001",
		"service":  "checkout",
		"sev":      "ERROR",
		"trace_id": "abcdef",
		"body":     "Payment timeout",
		"res":      map[string]any{"service.name": "checkout"},
		"attr":     map[string]any{"attempt": json.Number("9007199254740993"), "retry": true},
		// span_id absent -> NULL column
	})
	cases := []struct {
		query string
		args  []driver.Value
		want  bool
	}{
		{"SELECT * FROM logs WHERE sev = 'ERROR'", nil, true},
		{"SELECT * FROM logs WHERE sev = 'INFO'", nil, false},
		{"SELECT * FROM logs WHERE sev != 'INFO'", nil, true},
		{"SELECT * FROM logs WHERE sev != 'ERROR'", nil, false},
		{"SELECT * FROM logs WHERE ts_ns = 1797076800000000001", nil, true},
		{"SELECT * FROM logs WHERE ts_ns > 1797076800000000000", nil, true},
		{"SELECT * FROM logs WHERE ts_ns < 1797076800000000001", nil, false},
		{"SELECT * FROM logs WHERE ts_ns >= 1797076800000000001", nil, true},
		{"SELECT * FROM logs WHERE ts_ns <= 1797076800000000000", nil, false},
		// A string literal facing a numeric column is coerced.
		{"SELECT * FROM logs WHERE ts_ns = '1797076800000000001'", nil, true},
		// Type mismatch never matches, not even for !=.
		{"SELECT * FROM logs WHERE sev = 17", nil, false},
		{"SELECT * FROM logs WHERE sev != 17", nil, false},
		// NULL semantics: comparisons with NULL are not true.
		{"SELECT * FROM logs WHERE span_id IS NULL", nil, true},
		{"SELECT * FROM logs WHERE span_id IS NOT NULL", nil, false},
		{"SELECT * FROM logs WHERE trace_id IS NULL", nil, false},
		{"SELECT * FROM logs WHERE trace_id IS NOT NULL", nil, true},
		{"SELECT * FROM logs WHERE sev = NULL", nil, false},
		{"SELECT * FROM logs WHERE span_id = 'x'", nil, false},
		{"SELECT * FROM logs WHERE span_id != 'x'", nil, false},
		// IN / NOT IN.
		{"SELECT * FROM logs WHERE sev IN ('ERROR', 'INFO')", nil, true},
		{"SELECT * FROM logs WHERE sev IN ('INFO', 'DEBUG')", nil, false},
		{"SELECT * FROM logs WHERE sev NOT IN ('INFO')", nil, true},
		{"SELECT * FROM logs WHERE sev NOT IN ('ERROR')", nil, false},
		{"SELECT * FROM logs WHERE ts_ns IN (1, 1797076800000000001)", nil, true},
		{"SELECT * FROM logs WHERE span_id IN ('x')", nil, false},
		// LIKE: case-sensitive, % and _ wildcards. The body column
		// holds raw JSON, so a string body keeps its surrounding
		// quotes: '"Payment timeout"'.
		{"SELECT * FROM logs WHERE body LIKE '%timeout%'", nil, true},
		{"SELECT * FROM logs WHERE body LIKE '%Payment%'", nil, true},
		{"SELECT * FROM logs WHERE body LIKE '\"Payment%'", nil, true},
		{"SELECT * FROM logs WHERE body LIKE 'Payment%'", nil, false}, // leading JSON quote
		{"SELECT * FROM logs WHERE body LIKE '%Timeout%'", nil, false},
		{"SELECT * FROM logs WHERE body LIKE '\"Payment_timeout\"'", nil, true},
		{"SELECT * FROM logs WHERE body LIKE 'Payment'", nil, false},
		{"SELECT * FROM logs WHERE body NOT LIKE '%timeout%'", nil, false},
		{"SELECT * FROM logs WHERE sev LIKE 'ERROR'", nil, true},
		{"SELECT * FROM logs WHERE ts_ns LIKE '1%'", nil, false}, // LIKE needs two strings
		// AND / OR / NOT.
		{"SELECT * FROM logs WHERE sev = 'ERROR' AND service = 'checkout'", nil, true},
		{"SELECT * FROM logs WHERE sev = 'ERROR' AND service = 'other'", nil, false},
		{"SELECT * FROM logs WHERE sev = 'INFO' OR service = 'checkout'", nil, true},
		{"SELECT * FROM logs WHERE NOT (sev = 'INFO' OR sev = 'DEBUG')", nil, true},
		{"SELECT * FROM logs WHERE NOT sev = 'ERROR'", nil, false},
		// Boolean literals.
		{"SELECT * FROM logs WHERE TRUE", nil, true},
		{"SELECT * FROM logs WHERE FALSE", nil, false},
		// Placeholders bind by ordinal.
		{"SELECT * FROM logs WHERE sev = ?", []driver.Value{"ERROR"}, true},
		{"SELECT * FROM logs WHERE sev = ?", []driver.Value{"INFO"}, false},
		{"SELECT * FROM logs WHERE sev = ?", []driver.Value{[]byte("ERROR")}, true},
		{"SELECT * FROM logs WHERE sev = ?", []driver.Value{nil}, false},
		{"SELECT * FROM logs WHERE ts_ns > ?", []driver.Value{int64(1797076800000000000)}, true},
		{"SELECT * FROM logs WHERE ts_ns > ?", []driver.Value{"1797076800000000000"}, true},
		{"SELECT * FROM logs WHERE sev IN (?, ?)", []driver.Value{"INFO", "ERROR"}, true},
		{"SELECT * FROM logs WHERE body LIKE ?", []driver.Value{"%timeout%"}, true},
		{"SELECT * FROM logs WHERE sev = ? AND ts_ns > ?", []driver.Value{"ERROR", int64(1797076800000000000)}, true},
		{"SELECT * FROM logs WHERE sev = ? AND ts_ns > ?", []driver.Value{"INFO", int64(1797076800000000000)}, false},
		// JSON TEXT columns compare as their raw re-marshaled JSON.
		{"SELECT * FROM logs WHERE attr = '{\"attempt\":9007199254740993,\"retry\":true}'", nil, true},
		{"SELECT * FROM logs WHERE res = '{\"service.name\":\"checkout\"}'", nil, true},
		{"SELECT * FROM logs WHERE body = '\"Payment timeout\"'", nil, true},
	}
	for _, tc := range cases {
		got := evalWhere(t, tc.query, rec, tc.args...)
		if got != tc.want {
			t.Errorf("WHERE %q args=%v: got %v, want %v", tc.query, tc.args, got, tc.want)
		}
	}
}

// TestWhereLikeMultiline: % and _ match across newlines in plain
// scalar columns (dot-all translation, unlike vitess's own
// LikeToRegexp). JSON TEXT columns (body/res/attr) never contain raw
// newlines because re-marshaling escapes them, so this exercises a
// plain string column.
func TestWhereLikeMultiline(t *testing.T) {
	rec := whereTestRecord(map[string]any{
		"ts":      "1",
		"service": "ab\ncd",
	})
	if !evalWhere(t, "SELECT * FROM logs WHERE service LIKE 'ab_cd'", rec) {
		t.Error("LIKE with underscore should match a newline")
	}
	if !evalWhere(t, "SELECT * FROM logs WHERE service LIKE 'ab%cd'", rec) {
		t.Error("LIKE with percent should match across a newline")
	}
	if evalWhere(t, "SELECT * FROM logs WHERE service LIKE 'ab%ef'", rec) {
		t.Error("LIKE should not match different text")
	}
}

// TestLikeToRegexpUnits: pattern translation details.
func TestLikeToRegexpUnits(t *testing.T) {
	cases := []struct {
		pat  string
		s    string
		want bool
	}{
		{"%timeout%", "Payment timeout", true},
		{"%timeout%", "line1\ntimeout\nline3", true},
		{"ERROR", "ERROR", true},
		{"ERROR", "error", false}, // case-sensitive
		{`a\%b`, "a%b", true},     // escaped percent is literal
		{`a\%b`, "aXb", false},
		{"a_b", "aXb", true},
		{"a_b", "ab", false},
		{`100\%`, "100%", true},
		{`100\%`, "100x", false},
		{"", "", true},
		{"", "x", false},
		{`\`, `\`, true}, // trailing backslash is a literal backslash
		{"%", "anything\nat all", true},
	}
	for _, tc := range cases {
		re, err := likeToRegexp(tc.pat)
		if err != nil {
			t.Errorf("likeToRegexp(%q): %v", tc.pat, err)
			continue
		}
		if got := re.MatchString(tc.s); got != tc.want {
			t.Errorf("LIKE %q vs %q: got %v, want %v", tc.pat, tc.s, got, tc.want)
		}
	}
}

// TestCompareForWhereUnits: the comparison helper's type rules.
func TestCompareForWhereUnits(t *testing.T) {
	cases := []struct {
		a, b   driver.Value
		want   int
		wantOk bool
	}{
		{int64(5), int64(5), 0, true},
		{int64(5), int64(6), -1, true},
		{int64(6), int64(5), 1, true},
		{int64(5), float64(5.5), -1, true},
		{float64(2.5), float64(2.5), 0, true},
		{"a", "b", -1, true},
		{"b", "a", 1, true},
		{"abc", "abc", 0, true},
		{int64(5), "5", 0, true},    // string coerced to numeric
		{"5", int64(5), 0, true},    // symmetric
		{int64(5), "5.5", -1, true}, // float coercion
		{int64(5), "abc", 0, false}, // unparseable string: mismatch
		{"abc", int64(5), 0, false},
		{true, true, 0, true},
		{true, false, 1, true},
		{false, true, -1, true},
		{true, "true", 0, false}, // bool vs string: mismatch
		{int64(1), true, 0, false},
		{"x", true, 0, false},
	}
	for _, tc := range cases {
		cmp, ok := compareForWhere(tc.a, tc.b)
		if ok != tc.wantOk || (ok && cmp != tc.want) {
			t.Errorf("compareForWhere(%v, %v) = %d, %v; want %d, %v", tc.a, tc.b, cmp, ok, tc.want, tc.wantOk)
		}
	}
}

// TestCompareOrderValuesUnits: the ORDER BY total order (NULLs
// greatest, so ASC puts them last; bool < numeric < string).
func TestCompareOrderValuesUnits(t *testing.T) {
	cases := []struct {
		a, b driver.Value
		want int
	}{
		{nil, nil, 0},
		{nil, "x", 1}, // nil is greatest
		{"x", nil, -1},
		{nil, int64(1), 1},
		{int64(1), int64(2), -1},
		{int64(2), int64(1), 1},
		{int64(1), float64(1.5), -1},
		{"a", "b", -1},
		{false, true, -1},
		{true, int64(0), -1}, // bool ranks before numeric
		{int64(0), "a", -1},  // numeric ranks before string
		{false, "a", -1},     // bool ranks before string
	}
	for _, tc := range cases {
		if got := compareOrderValues(tc.a, tc.b); got != tc.want {
			t.Errorf("compareOrderValues(%v, %v) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestArgValueUnits: placeholder argument conversion.
func TestArgValueUnits(t *testing.T) {
	if v, err := argValue([]byte("x"), 1); err != nil || v != "x" {
		t.Errorf("argValue([]byte): %v, %v", v, err)
	}
	if v, err := argValue(int64(7), 1); err != nil || v != int64(7) {
		t.Errorf("argValue(int64): %v, %v", v, err)
	}
	if _, err := argValue(nil, 1); err != nil {
		t.Errorf("argValue(nil): %v", err)
	}
	if _, err := argValue(struct{}{}, 3); err == nil {
		t.Error("argValue(struct): expected error")
	}
}
