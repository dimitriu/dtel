package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"
	"sync"
	"testing"
)

// Card 32 (direction chain step 5, doc/16-aggregation-proposal.md)
// tests: aggregation and HAVING. The acceptance plan is the proposal's
// "Acceptance and delivery" section:
//
//   - Counts first on testdata/sealed-logs-spans-metrics (TestAggCountsFirst):
//     (ERROR,2),(INFO,1) and COUNT(trace_id) 2 and 0, on both query
//     paths, with empty global/grouped input, HAVING-only references,
//     NULL-valued keys, missing keys and rejected ASTs pinned.
//   - Numeric correctness (TestAggNumericFixture, TestAggInt64Boundaries,
//     TestAggCompensatedSum): duration count/sum/min/max/avg =
//     2, 7900, 3000, 4900, 3950; int64 boundaries and overflow, mixed
//     signs, zeros, all-NULL, large integer keys, nonfinite values,
//     compensated sums against an independent big.Rat oracle.
//   - Composition (TestAggJoinComposition, TestAggBudget): LEFT join
//     logs->spans COUNT(*) = 3 and COUNT(s.row_order) = 2, duplicate
//     right keys, NULL-bearing composite groups, ordered ties, bad
//     last input under LIMIT 1, argument reuse, cancellation, budget
//     boundaries; direct, prepared, concurrent, race.
//   - The proposal's examples as tests (TestAggProposalExamples).
//
// Helpers reuse the package's existing fixtures: openFixture/queryAll
// (query_test.go), writeRun (scan_test.go), joinLogLine/joinSpanLine/
// joinRun/openJoinDB/joinQueryBothPaths (join_card28_test.go).

// aggMetricLine builds one metric NDJSON line with a raw val token
// (a JSON number for val_double, a quoted decimal string for val_int,
// "NaN"/"+Inf"/"-Inf" for val_text) and optional extra fields.
func aggMetricLine(ts, name, valToken, extra string) string {
	fields := []string{`"v":1`, `"signal":"metric"`, fmt.Sprintf(`"ts":"%s"`, ts), `"res":{}`, `"attr":{}`}
	if name != "" {
		fields = append(fields, fmt.Sprintf(`"name":%q`, name))
	}
	fields = append(fields, `"kind":"gauge"`)
	if valToken != "" {
		fields = append(fields, fmt.Sprintf(`"val":%s`, valToken))
	}
	if extra != "" {
		fields = append(fields, extra)
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// aggOpenDB opens a run directory through sql.OpenDB with explicit
// join and group budgets (card 32: Options.GroupBudgetBytes).
func aggOpenDB(t *testing.T, dir string, joinBudget, groupBudget int64) *sql.DB {
	t.Helper()
	c, err := NewConnector(dir, Options{JoinBudgetBytes: joinBudget, GroupBudgetBytes: groupBudget})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	return db
}

// aggQueryErr runs the query on both paths and returns the two errors
// (nil when the query succeeded), failing when the paths disagree.
func aggQueryErr(t *testing.T, db *sql.DB, q string, args ...any) (directErr, preparedErr error) {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err == nil {
		rows.Close()
		// Drain so late errors (Rows.Err) surface on the direct path.
		rows2, err2 := db.Query(q, args...)
		if err2 == nil {
			for rows2.Next() {
			}
			directErr = rows2.Err()
			rows2.Close()
		} else {
			directErr = err2
		}
	} else {
		directErr = err
	}
	st, perr := db.Prepare(q)
	if perr != nil {
		preparedErr = perr
	} else {
		defer st.Close()
		r2, qerr := st.Query(args...)
		if qerr != nil {
			preparedErr = qerr
		} else {
			for r2.Next() {
			}
			preparedErr = r2.Err()
			r2.Close()
		}
	}
	if (directErr == nil) != (preparedErr == nil) {
		t.Fatalf("paths disagree for %q: direct err %v, prepared err %v", q, directErr, preparedErr)
	}
	if directErr != nil && preparedErr != nil && directErr.Error() != preparedErr.Error() {
		t.Fatalf("path error mismatch for %q:\n  direct:   %v\n  prepared: %v", q, directErr, preparedErr)
	}
	return directErr, preparedErr
}

// ---------------------------------------------------------------------------
// Acceptance 1: counts first
// ---------------------------------------------------------------------------

// TestAggCountsFirst pins the proposal's acceptance item 1 on the real
// fixture, on both query paths: group logs by sev and order by
// COUNT(*) DESC gives (ERROR,2),(INFO,1); COUNT(trace_id) on the same
// groups gives 2 and 0 (row 2 carries no trace_id).
func TestAggCountsFirst(t *testing.T) {
	db := openFixture(t)
	rows := joinQueryBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY COUNT(*) DESC")
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %v", len(rows), rows)
	}
	if rows[0][0] != "ERROR" || rows[0][1] != int64(2) {
		t.Errorf("row 0 = %v, want [ERROR 2]", rows[0])
	}
	if rows[1][0] != "INFO" || rows[1][1] != int64(1) {
		t.Errorf("row 1 = %v, want [INFO 1]", rows[1])
	}
	rows = joinQueryBothPaths(t, db, "SELECT sev, COUNT(trace_id) FROM logs GROUP BY sev ORDER BY COUNT(*) DESC")
	if len(rows) != 2 || rows[0][1] != int64(2) || rows[1][1] != int64(0) {
		t.Errorf("COUNT(trace_id) rows = %v, want counts 2 and 0", rows)
	}
	// First-seen group order without ORDER BY (doc/16: insertion
	// order; a requested order requires ORDER BY).
	rows = joinQueryBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev")
	if len(rows) != 2 || rows[0][0] != "ERROR" || rows[1][0] != "INFO" {
		t.Errorf("insertion-order rows = %v, want ERROR first (first seen)", rows)
	}
	// COUNT(*) counts rows even when every field is NULL: the global
	// count over all logs is 3.
	rows = joinQueryBothPaths(t, db, "SELECT COUNT(*) FROM logs")
	if len(rows) != 1 || rows[0][0] != int64(3) {
		t.Errorf("global COUNT(*) = %v, want [[3]]", rows)
	}
}

// TestAggEmptyInput pins the empty-input contract (doc/16): a global
// aggregate over empty input returns ONE row (0 or NULLs) - the global
// group is initialized before the first candidate; a grouped query
// over empty input returns ZERO groups; LIMIT 0 keeps the no-scan
// exception.
func TestAggEmptyInput(t *testing.T) {
	db := openFixture(t)
	rows := joinQueryBothPaths(t, db, "SELECT COUNT(*), COUNT(duration_ns), SUM(duration_ns), MIN(duration_ns), MAX(duration_ns), AVG(duration_ns) FROM spans WHERE status = 'NOPE'")
	if len(rows) != 1 {
		t.Fatalf("empty global: got %d rows, want exactly 1: %v", len(rows), rows)
	}
	want := []any{int64(0), int64(0), nil, nil, nil, nil}
	for i, w := range want {
		if rows[0][i] != w {
			t.Errorf("empty global column %d = %v, want %v", i, rows[0][i], w)
		}
	}
	// Grouped empty input: zero groups, zero rows.
	rows = joinQueryBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs WHERE sev = 'NOPE' GROUP BY sev")
	if len(rows) != 0 {
		t.Errorf("empty grouped: got %d rows, want 0: %v", len(rows), rows)
	}
	// LIMIT 0: no rows, no scan - even for a global aggregate (the
	// LIMIT applies to output rows).
	rows = joinQueryBothPaths(t, db, "SELECT COUNT(*) FROM logs LIMIT 0")
	if len(rows) != 0 {
		t.Errorf("LIMIT 0: got %d rows, want 0: %v", len(rows), rows)
	}
	// All-NULL arguments: COUNT(x) is 0, the nullable aggregates NULL,
	// COUNT(*) still counts the rows.
	dir := joinRun(t, "", joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "")+
		joinSpanLine("1797076800000000012", "T1", "S2", "", "b", "OK", ""))
	db2 := openOrFail(t, dir)
	rows = joinQueryBothPaths(t, db2, "SELECT COUNT(*), COUNT(duration_ns), SUM(duration_ns), AVG(duration_ns), MIN(duration_ns), MAX(duration_ns) FROM spans")
	if len(rows) != 1 {
		t.Fatalf("all-NULL: got %d rows, want 1", len(rows))
	}
	want = []any{int64(2), int64(0), nil, nil, nil, nil}
	for i, w := range want {
		if rows[0][i] != w {
			t.Errorf("all-NULL column %d = %v, want %v", i, rows[0][i], w)
		}
	}
}

// TestAggNullKeys pins NULL key semantics (doc/16): NULL keys group
// together, composite keys compare component by component, and two
// distinct NULL-bearing composite tuples stay distinct.
func TestAggNullKeys(t *testing.T) {
	db := openFixture(t)
	// GROUP BY a NULL-valued column: the fixture logs carry trace_id
	// on rows 1 and 3 only, so the NULL group holds row 2.
	rows := joinQueryBothPaths(t, db, "SELECT trace_id, COUNT(*) FROM logs GROUP BY trace_id ORDER BY trace_id")
	if len(rows) != 2 {
		t.Fatalf("got %d groups, want 2: %v", len(rows), rows)
	}
	// ORDER BY trace_id ASC puts NULLs last (the ORDER BY total order).
	if rows[0][0] != "abcdef0123456789abcdef0123456789" || rows[0][1] != int64(2) {
		t.Errorf("row 0 = %v, want [abcdef... 2]", rows[0])
	}
	if rows[1][0] != nil || rows[1][1] != int64(1) {
		t.Errorf("row 1 = %v, want [NULL 1]", rows[1])
	}
	// Missing attribute keys: attr('missing') is NULL on every row, so
	// all rows land in ONE NULL group.
	rows = joinQueryBothPaths(t, db, "SELECT attr('missing'), COUNT(*) FROM logs GROUP BY attr('missing')")
	if len(rows) != 1 || rows[0][0] != nil || rows[0][1] != int64(3) {
		t.Errorf("missing-key groups = %v, want one NULL group with count 3", rows)
	}
	// Two distinct NULL-bearing composite groups plus a NULL/NULL
	// group: (NULL,'x'), ('y',NULL) and (NULL,NULL) are three distinct
	// keys; NULL components group together per component.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "", "")+
			joinLogLine("1797076800000000003", "ERROR", "", "", "")+
			joinLogLine("1797076800000000004", "INFO", "", "S1", ""),
		"")
	db2 := openOrFail(t, dir)
	rows = joinQueryBothPaths(t, db2, "SELECT trace_id, span_id, COUNT(*) FROM logs GROUP BY trace_id, span_id ORDER BY COUNT(*) DESC, trace_id, span_id")
	if len(rows) != 3 {
		t.Fatalf("composite NULL groups: got %d, want 3: %v", len(rows), rows)
	}
	// (NULL,'S1') has 2 rows; ('T1',NULL) and (NULL,NULL) have 1 each.
	if rows[0][0] != nil || rows[0][1] != "S1" || rows[0][2] != int64(2) {
		t.Errorf("row 0 = %v, want [NULL S1 2]", rows[0])
	}
	seen := map[string]int64{}
	for _, r := range rows[1:] {
		key := fmt.Sprintf("%v/%v", r[0], r[1])
		seen[key] = r[2].(int64)
	}
	if seen["T1/<nil>"] != 1 || seen["<nil>/<nil>"] != 1 {
		t.Errorf("composite groups = %v, want T1/NULL and NULL/NULL with count 1 each", seen)
	}
}

// TestAggKeyEncoding pins the typed, length-delimited key encoding
// (doc/16 sketch 2) white-box and end-to-end: delimiter safety, NULL
// tags, type tags, +0/-0 as one key, nonfinite rejection.
func TestAggKeyEncoding(t *testing.T) {
	enc := func(vals ...driver.Value) string {
		buf, err := encodeGroupKey(nil, vals, nil)
		if err != nil {
			t.Fatalf("encodeGroupKey(%v): %v", vals, err)
		}
		return string(buf)
	}
	// Delimiter safety: ("a:b","c") and ("a","b:c") must differ.
	if enc("a:b", "c") == enc("a", "b:c") {
		t.Errorf("delimiter collision: (a:b,c) and (a,b:c) encode identically")
	}
	// NULL differs from every value, including the empty string.
	if enc(nil) == enc("") {
		t.Errorf("NULL and empty string encode identically")
	}
	// Type tags: int64 1, float64 1, string "1" and bool true all
	// differ (numeric strings stay distinct from numbers).
	seen := map[string]string{
		enc(int64(1)):      "int64",
		enc(float64(1)):    "float64",
		enc("1"):           "string",
		enc(true):          "bool",
		enc(int64(0)):      "int64-zero",
		enc(float64(0)):    "float64-zero",
		enc(false):         "bool-false",
		enc(""):            "empty-string",
		enc(nil):           "null",
		enc(int64(-1)):     "int64-neg",
		enc(float64(-1.5)): "float64-neg",
	}
	if len(seen) != 11 {
		t.Errorf("key encodings collide: %v", seen)
	}
	// +0 and -0 are one key.
	if enc(float64(0)) != enc(math.Copysign(0, -1)) {
		t.Errorf("+0 and -0 encode differently")
	}
	// Nonfinite numeric keys are rejected.
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := encodeGroupKey(nil, []driver.Value{v}, nil); err == nil {
			t.Errorf("encodeGroupKey(%v): want a nonfinite rejection, got nil", v)
		}
	}
	// End-to-end delimiter safety: two rows whose composite keys would
	// collide under delimiter joining must form TWO groups.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "c", "", "", `"service":"a:b"`)+
			joinLogLine("1797076800000000002", "b:c", "", "", `"service":"a"`),
		"")
	db := openOrFail(t, dir)
	rows := joinQueryBothPaths(t, db, "SELECT service, sev, COUNT(*) FROM logs GROUP BY service, sev")
	if len(rows) != 2 {
		t.Fatalf("delimiter-safety groups = %v, want 2 distinct groups", rows)
	}
	// End-to-end +0/-0: one group.
	dir = writeRun(t, map[string]string{"metric": aggMetricLine("1797076800000000001", "m", "0.0", "") +
		aggMetricLine("1797076800000000002", "m", "-0.0", "")})
	db = openOrFail(t, dir)
	rows = joinQueryBothPaths(t, db, "SELECT val_double, COUNT(*) FROM metrics GROUP BY val_double")
	if len(rows) != 1 || rows[0][1] != int64(2) {
		t.Errorf("+0/-0 groups = %v, want one group with count 2", rows)
	}
	// End-to-end NULL vs empty string: a NULL key and an empty-string
	// key are distinct groups (the explicit NULL tag), not one.
	dir = joinRun(t,
		joinLogLine("1797076800000000001", "", "", "", "")+
			joinLogLine("1797076800000000002", "", "", "", `"sev":""`),
		"")
	db = openOrFail(t, dir)
	rows = joinQueryBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY sev")
	if len(rows) != 2 {
		t.Fatalf("NULL vs empty-string groups = %v, want 2 distinct groups", rows)
	}
	if rows[0][0] != "" || rows[0][1] != int64(1) || rows[1][0] != nil || rows[1][1] != int64(1) {
		t.Errorf("NULL vs empty-string groups = %v, want [\"\" 1] and [NULL 1]", rows)
	}
	// val_text = 'NaN' remains ordinary TEXT (doc/16): the fixture
	// conversion.ratio point groups under the TEXT key "NaN".
	db = openFixture(t)
	rows = joinQueryBothPaths(t, db, "SELECT val_text, COUNT(*) FROM metrics GROUP BY val_text")
	found := false
	for _, r := range rows {
		if r[0] == "NaN" {
			found = true
			if r[1] != int64(1) {
				t.Errorf("val_text NaN group count = %v, want 1", r[1])
			}
		}
	}
	if !found {
		t.Errorf("val_text groups = %v, want a TEXT 'NaN' group", rows)
	}
}

// ---------------------------------------------------------------------------
// Acceptance 2: numeric correctness
// ---------------------------------------------------------------------------

// TestAggNumericFixture pins the proposal's acceptance item 2 on the
// real fixture: across both spans the duration count, sum, min, max
// and average are 2, 7900, 3000, 4900 and 3950.
func TestAggNumericFixture(t *testing.T) {
	db := openFixture(t)
	rows := joinQueryBothPaths(t, db, "SELECT COUNT(duration_ns), SUM(duration_ns), MIN(duration_ns), MAX(duration_ns), AVG(duration_ns) FROM spans")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %v", len(rows), rows)
	}
	got := rows[0]
	if got[0] != int64(2) || got[1] != int64(7900) || got[2] != int64(3000) || got[3] != int64(4900) {
		t.Errorf("count/sum/min/max = %v, want [2 7900 3000 4900]", got)
	}
	avg, ok := got[4].(float64)
	if !ok || avg != 3950.0 {
		t.Errorf("avg = %v (%T), want float64(3950)", got[4], got[4])
	}
	// Grouped numeric aggregates over the same fixture.
	rows = joinQueryBothPaths(t, db, "SELECT status, COUNT(*), SUM(duration_ns), AVG(duration_ns) FROM spans GROUP BY status ORDER BY status")
	if len(rows) != 2 {
		t.Fatalf("grouped numerics: got %d rows, want 2: %v", len(rows), rows)
	}
	if rows[0][0] != "ERROR" || rows[0][1] != int64(1) || rows[0][2] != int64(4900) || rows[0][3] != float64(4900) {
		t.Errorf("ERROR group = %v, want [ERROR 1 4900 4900]", rows[0])
	}
	if rows[1][0] != "OK" || rows[1][1] != int64(1) || rows[1][2] != int64(3000) || rows[1][3] != float64(3000) {
		t.Errorf("OK group = %v, want [OK 1 3000 3000]", rows[1])
	}
	// MIN/MAX over TEXT with the current ordering rules (lexical).
	rows = joinQueryBothPaths(t, db, "SELECT MIN(sev), MAX(sev) FROM logs")
	if len(rows) != 1 || rows[0][0] != "ERROR" || rows[0][1] != "INFO" {
		t.Errorf("MIN/MAX(sev) = %v, want [ERROR INFO] (lexical)", rows)
	}
}

// TestAggInt64Boundaries pins checked int64 addition (doc/16): the
// boundaries sum exactly, the FIRST overflow fails the query even when
// later terms might cancel it, mixed signs and zeros behave, and the
// overflow error names the operation with file and line.
func TestAggInt64Boundaries(t *testing.T) {
	span := func(ts, dur string) string {
		return joinSpanLine(ts, "T1", "S"+ts[len(ts)-1:], "", "n", "OK", dur)
	}
	const maxI64 = "9223372036854775807"
	const minI64 = "-9223372036854775808"
	cases := []struct {
		name    string
		durs    []string
		wantSum any // int64 value, nil for NULL, or "overflow"
	}{
		{"max alone", []string{maxI64}, int64(math.MaxInt64)},
		{"min alone", []string{minI64}, int64(math.MinInt64)},
		{"max plus zero", []string{maxI64, "0"}, int64(math.MaxInt64)},
		{"max minus one", []string{maxI64, "-1"}, int64(math.MaxInt64 - 1)},
		{"min plus one", []string{minI64, "1"}, int64(math.MinInt64 + 1)},
		{"mixed signs", []string{"5", "-3", "2"}, int64(4)},
		{"zeros", []string{"0", "0", "0"}, int64(0)},
		{"overflow up", []string{maxI64, "1"}, "overflow"},
		{"overflow down", []string{minI64, "-1"}, "overflow"},
		{"overflow then cancel", []string{maxI64, "1", "-1"}, "overflow"},
		{"overflow mid-sequence", []string{"1", maxI64, "1"}, "overflow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			for i, d := range tc.durs {
				b.WriteString(span(fmt.Sprintf("179707680000000%04d", i+1), d))
			}
			dir := joinRun(t, "", b.String())
			db := openOrFail(t, dir)
			q := "SELECT SUM(duration_ns) FROM spans"
			if tc.wantSum == "overflow" {
				derr, perr := aggQueryErr(t, db, q)
				if derr == nil {
					t.Fatalf("SUM %v: want an overflow error, got success", tc.durs)
				}
				if !strings.Contains(derr.Error(), "SUM(duration_ns): integer overflow") {
					t.Errorf("overflow error lacks the operation: %v", derr)
				}
				if !strings.Contains(derr.Error(), "spans.ndjson.zst: line ") {
					t.Errorf("overflow error lacks file and line: %v", derr)
				}
				if strings.Contains(derr.Error(), "DOUBLE") {
					t.Errorf("overflow must not be promoted to DOUBLE silently: %v", derr)
				}
				_ = perr
				return
			}
			rows := joinQueryBothPaths(t, db, q)
			if len(rows) != 1 || rows[0][0] != tc.wantSum {
				t.Errorf("SUM %v = %v, want [%v]", tc.durs, rows, tc.wantSum)
			}
		})
	}
	// AVG over two MaxInt64 values must not overflow an integer SUM
	// state internally (doc/16): it returns float64(MaxInt64).
	dir := joinRun(t, "", span("1797076800000000001", maxI64)+span("1797076800000000002", maxI64))
	db := openOrFail(t, dir)
	rows := joinQueryBothPaths(t, db, "SELECT AVG(duration_ns) FROM spans")
	if len(rows) != 1 || rows[0][0] != float64(math.MaxInt64) {
		t.Errorf("AVG of two MaxInt64 = %v, want %v", rows, float64(math.MaxInt64))
	}
	// ...while SUM over the same input fails with the overflow.
	derr, _ := aggQueryErr(t, db, "SELECT SUM(duration_ns) FROM spans")
	if derr == nil || !strings.Contains(derr.Error(), "integer overflow") {
		t.Errorf("SUM of two MaxInt64: err = %v, want integer overflow", derr)
	}
	// Large integer keys stay int64-exact above 2^53 (doc/16: integers
	// stay int64): two distinct ts_ns values above 2^53 form two
	// groups, and GROUP BY val_int keeps every digit.
	dir = writeRun(t, map[string]string{"metric": aggMetricLine("9007199254740993", "m", `"9007199254740993"`, "") +
		aggMetricLine("9007199254740992", "m", `"9007199254740992"`, "")})
	db = openOrFail(t, dir)
	rows = joinQueryBothPaths(t, db, "SELECT val_int, COUNT(*) FROM metrics GROUP BY val_int ORDER BY val_int")
	if len(rows) != 2 || rows[0][0] != int64(9007199254740992) || rows[1][0] != int64(9007199254740993) {
		t.Errorf("large integer key groups = %v, want exact int64 keys above 2^53", rows)
	}
}

// TestAggCompensatedSum pins compensated float64 summation (doc/16)
// against an independent high-precision oracle (math/big.Rat over the
// exact float64 inputs), with explicit tolerances, and shows the
// naive left-to-right sum would lose the small terms.
func TestAggCompensatedSum(t *testing.T) {
	// 1e16 swallows 1.0 in naive float64 addition (ulp at 1e16 is 2);
	// the exact sum of [1e16, 1, 1, -1e16] is 2, which naive summation
	// computes as 0.
	vals := []float64{1e16, 1, 1, -1e16}
	var b strings.Builder
	for i, v := range vals {
		b.WriteString(aggMetricLine(fmt.Sprintf("179707680000000%04d", i+1), "m", fmt.Sprintf("%v", v), ""))
	}
	dir := writeRun(t, map[string]string{"metric": b.String()})
	db := openOrFail(t, dir)

	// Independent oracle: the exact rational sum of the float64
	// inputs, and the naive left-to-right float64 sum for contrast.
	var exact big.Rat
	naive := 0.0
	for _, v := range vals {
		var r big.Rat
		r.SetFloat64(v)
		exact.Add(&exact, &r)
		naive += v
	}
	exactFloat, _ := exact.Float64()
	if naive == exactFloat {
		t.Fatalf("test setup: naive sum %v already equals the exact %v; pick values that expose the loss", naive, exactFloat)
	}
	rows := joinQueryBothPaths(t, db, "SELECT SUM(val_double), AVG(val_double), COUNT(val_double) FROM metrics")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %v", len(rows), rows)
	}
	gotSum, ok := rows[0][0].(float64)
	if !ok {
		t.Fatalf("SUM(val_double) = %v (%T), want float64", rows[0][0], rows[0][0])
	}
	// Explicit tolerance: the compensated result must sit within one
	// ulp of the exactly-rounded oracle value (here: exact).
	tol := math.Abs(exactFloat) * 1e-15
	if math.Abs(gotSum-exactFloat) > tol {
		t.Errorf("compensated SUM = %v, oracle %v (tol %v); naive would give %v", gotSum, exactFloat, tol, naive)
	}
	if gotSum != 2.0 {
		t.Errorf("compensated SUM = %v, want exactly 2 (naive gives %v)", gotSum, naive)
	}
	gotAvg, ok := rows[0][1].(float64)
	if !ok {
		t.Fatalf("AVG(val_double) = %v (%T), want float64", rows[0][1], rows[0][1])
	}
	// Exact average: 2/4 = 0.5.
	if gotAvg != 0.5 {
		t.Errorf("compensated AVG = %v, want exactly 0.5", gotAvg)
	}
	if rows[0][2] != int64(4) {
		t.Errorf("COUNT(val_double) = %v, want 4", rows[0][2])
	}

	// A longer accumulation: 1e16 followed by 100 ones. The exact sum
	// is 1e16+100 (representable); naive summation loses every one.
	b.Reset()
	vals = vals[:0]
	vals = append(vals, 1e16)
	b.WriteString(aggMetricLine("1797076800000000001", "m", "1e16", ""))
	for i := 0; i < 100; i++ {
		vals = append(vals, 1.0)
		b.WriteString(aggMetricLine(fmt.Sprintf("1797076800000001%03d", i+2), "m", "1", ""))
	}
	dir = writeRun(t, map[string]string{"metric": b.String()})
	db = openOrFail(t, dir)
	exact = big.Rat{}
	naive = 0.0
	for _, v := range vals {
		var r big.Rat
		r.SetFloat64(v)
		exact.Add(&exact, &r)
		naive += v
	}
	exactFloat, _ = exact.Float64()
	rows = joinQueryBothPaths(t, db, "SELECT SUM(val_double) FROM metrics")
	gotSum = rows[0][0].(float64)
	if gotSum != exactFloat {
		t.Errorf("compensated SUM of 1e16+100x1 = %v, oracle %v (naive %v)", gotSum, exactFloat, naive)
	}
	if naive == exactFloat {
		t.Errorf("test setup: naive sum already exact")
	}
}

// TestAggNonfiniteRejected pins the nonfinite rules (doc/16) where
// they are reachable: nonfinite group keys are rejected by the encoder
// (TestAggKeyEncoding), and nonfinite aggregate INPUTS are rejected by
// the accumulator - white-box here, because no table reader can emit
// a nonfinite float64 (metric val typing maps NaN/Inf spellings to
// val_text and rejects out-of-range JSON numbers at read time).
func TestAggNonfiniteRejected(t *testing.T) {
	// Build the plan and a minimal Rows around a hand-made candidate.
	p, err := planQuery("SELECT SUM(val_double) FROM metrics")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	newRows := func() *Rows {
		return &Rows{
			plan:    p,
			ectx:    &evalCtx{},
			gstate:  &groupState{budget: &joinBudget{limit: 1 << 20}},
			srcName: "metrics.ndjson.zst",
		}
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		rec := &aggFakeRecord{val: v}
		cand := &candidate{recs: [2]record{rec, nil}, line: 7}
		r := newRows()
		g := &group{states: make([]accState, len(p.group.aggs))}
		err := r.updateAggregateStates(g, cand)
		if err == nil {
			t.Errorf("input %v: want a nonfinite rejection, got nil", v)
			continue
		}
		if !strings.Contains(err.Error(), "nonfinite input value") {
			t.Errorf("input %v: error = %v, want the nonfinite rejection", v, err)
		}
		if !strings.Contains(err.Error(), "line 7") {
			t.Errorf("input %v: error lacks the source line: %v", v, err)
		}
	}
	// A finite value accumulates cleanly through the same seam.
	rec := &aggFakeRecord{val: 2.5}
	cand := &candidate{recs: [2]record{rec, nil}, line: 1}
	r := newRows()
	g := &group{states: make([]accState, len(p.group.aggs))}
	if err := r.updateAggregateStates(g, cand); err != nil {
		t.Errorf("finite input: %v", err)
	}
	view, err := r.finalizeGroup(g)
	if err != nil {
		t.Fatalf("finalizeGroup: %v", err)
	}
	if view.results[0] != 2.5 {
		t.Errorf("finalized SUM = %v, want 2.5", view.results[0])
	}
}

// aggFakeRecord is a hand-built record for white-box accumulator
// tests: every column reads the same preset value.
type aggFakeRecord struct {
	val driver.Value
}

func (r *aggFakeRecord) column(name string) (driver.Value, error) { return r.val, nil }
func (r *aggFakeRecord) lineNo() int                              { return 1 }
func (r *aggFakeRecord) attrLookup(l *lookup) (driver.Value, error) {
	return nil, fmt.Errorf("dtelsql: attribute lookup %s on a fake record", l.describe())
}

// ---------------------------------------------------------------------------
// Acceptance 3: composition with JOIN
// ---------------------------------------------------------------------------

// TestAggJoinComposition pins the proposal's acceptance item 3: a
// LEFT join of logs to spans on both IDs yields COUNT(*) = 3 and
// COUNT(s.row_order) = 2 (the NULL-extended partner contributes to
// COUNT(*) but not COUNT(right.row_order)); duplicate right keys fan
// out; grouped joins share the budget counter.
func TestAggJoinComposition(t *testing.T) {
	db := openFixture(t)
	q := "SELECT COUNT(*), COUNT(s.row_order) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	rows := joinQueryBothPaths(t, db, q)
	if len(rows) != 1 || rows[0][0] != int64(3) || rows[0][1] != int64(2) {
		t.Errorf("LEFT join counts = %v, want [[3 2]]", rows)
	}
	// The same join grouped by the left severity: ERROR logs match
	// spans, the INFO log is NULL-extended.
	rows = joinQueryBothPaths(t, db, "SELECT l.sev, COUNT(*), COUNT(s.row_order) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev ORDER BY l.sev")
	if len(rows) != 2 {
		t.Fatalf("grouped join: got %d rows, want 2: %v", len(rows), rows)
	}
	if rows[0][0] != "ERROR" || rows[0][1] != int64(2) || rows[0][2] != int64(2) {
		t.Errorf("ERROR group = %v, want [ERROR 2 2]", rows[0])
	}
	if rows[1][0] != "INFO" || rows[1][1] != int64(1) || rows[1][2] != int64(0) {
		t.Errorf("INFO group = %v, want [INFO 1 0] (NULL-extended)", rows[1])
	}
	// Duplicate right keys: two spans share the join key, so one log
	// fans out to two pairs and COUNT(*) counts pairs.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")+
			joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "ERROR", "20"))
	db2 := openOrFail(t, dir)
	rows = joinQueryBothPaths(t, db2, "SELECT COUNT(*), COUNT(s.row_order), SUM(s.duration_ns) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(2) || rows[0][2] != int64(30) {
		t.Errorf("duplicate right keys = %v, want [[2 2 30]]", rows)
	}
	// An aggregate over a right-side attribute lookup composes with
	// the join (card 30 accessors as aggregate inputs).
	rows = joinQueryBothPaths(t, db, "SELECT COUNT(s.row_order), MAX(s.duration_ns) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(4900) {
		t.Errorf("join aggregates = %v, want [[2 4900]]", rows)
	}
}

// TestAggOrderedTies pins stable ordering (doc/16): equal order keys
// keep first-seen group order, and an explicit secondary sort fixes
// ties deterministically.
func TestAggOrderedTies(t *testing.T) {
	// Three services with counts 2, 2, 1 in first-seen order
	// b, a, c: ORDER BY COUNT(*) DESC keeps b before a (stable tie),
	// while the secondary sort puts a before b.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "E", "", "", `"service":"b"`)+
			joinLogLine("1797076800000000002", "E", "", "", `"service":"a"`)+
			joinLogLine("1797076800000000003", "E", "", "", `"service":"b"`)+
			joinLogLine("1797076800000000004", "E", "", "", `"service":"a"`)+
			joinLogLine("1797076800000000005", "E", "", "", `"service":"c"`),
		"")
	db := openOrFail(t, dir)
	rows := joinQueryBothPaths(t, db, "SELECT service, COUNT(*) FROM logs GROUP BY service ORDER BY COUNT(*) DESC")
	if len(rows) != 3 || rows[0][0] != "b" || rows[1][0] != "a" || rows[2][0] != "c" {
		t.Errorf("stable ties = %v, want b, a, c (first-seen order for the tie)", rows)
	}
	rows = joinQueryBothPaths(t, db, "SELECT service, COUNT(*) FROM logs GROUP BY service ORDER BY COUNT(*) DESC, service ASC")
	if len(rows) != 3 || rows[0][0] != "a" || rows[1][0] != "b" || rows[2][0] != "c" {
		t.Errorf("secondary sort = %v, want a, b, c", rows)
	}
	// Output LIMIT applies after the sort.
	rows = joinQueryBothPaths(t, db, "SELECT service, COUNT(*) FROM logs GROUP BY service ORDER BY COUNT(*) DESC, service ASC LIMIT 2")
	if len(rows) != 2 || rows[0][0] != "a" || rows[1][0] != "b" {
		t.Errorf("LIMIT 2 = %v, want [a b]", rows)
	}
}

// TestAggBadLastInputUnderLimit pins that a positive LIMIT cannot
// stop the input scan (doc/16): a malformed LAST line fails a grouped
// query even under LIMIT 1, while a plain streaming query keeps the
// existing early-stop behavior (D19).
func TestAggBadLastInputUnderLimit(t *testing.T) {
	good := joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")
	bad := "{not json\n"
	dir := joinRun(t, good+good+bad, "")
	db := openOrFail(t, dir)
	// Grouped query with LIMIT 1: the scan runs to the bad tail.
	derr, perr := aggQueryErr(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev LIMIT 1")
	if derr == nil {
		t.Errorf("grouped LIMIT 1 over a bad tail: want an error, got success")
	} else if !strings.Contains(derr.Error(), "line 3") {
		t.Errorf("grouped LIMIT 1 error lacks the bad line: %v", derr)
	}
	_ = perr
	// Contrast: the plain streaming path keeps its early stop.
	rows, err := db.Query("SELECT sev FROM logs LIMIT 1")
	if err != nil {
		t.Fatalf("plain LIMIT 1: %v", err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Errorf("plain LIMIT 1 must not read the bad tail: %v", err)
	}
	rows.Close()
	if n != 1 {
		t.Errorf("plain LIMIT 1 returned %d rows, want 1", n)
	}
	// An aggregate input error in the last row also fires under
	// LIMIT 1: a field used only by an aggregate is still an input
	// (doc/16).
	dir = joinRun(t, "",
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")+
			joinSpanLine("1797076800000000012", "T1", "S2", "", "b", "OK", "not-a-number"))
	db = openOrFail(t, dir)
	derr, _ = aggQueryErr(t, db, "SELECT SUM(duration_ns) FROM spans LIMIT 1")
	if derr == nil || !strings.Contains(derr.Error(), "line 2") {
		t.Errorf("aggregate input error under LIMIT 1: err = %v, want the line-2 conversion failure", derr)
	}
}

// TestAggArgReuse pins placeholder ordinals across WHERE, HAVING and
// LIMIT together (doc/16 sketch 1) and argument reuse across
// executions of one prepared statement.
func TestAggArgReuse(t *testing.T) {
	db := openFixture(t)
	q := "SELECT sev, COUNT(*) FROM logs WHERE sev = ? GROUP BY sev HAVING COUNT(*) > ? ORDER BY COUNT(*) DESC LIMIT ?"
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	// Three placeholders in textual order: WHERE, HAVING, LIMIT.
	run := func(sev string, minCount int64, limit int64) [][]any {
		rows, err := st.Query(sev, minCount, limit)
		if err != nil {
			t.Fatalf("Query(%q, %d, %d): %v", sev, minCount, limit, err)
		}
		defer rows.Close()
		var out [][]any
		for rows.Next() {
			vals := make([]any, 2)
			if err := rows.Scan(&vals[0], &vals[1]); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			out = append(out, vals)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("Rows.Err: %v", err)
		}
		return out
	}
	got := run("ERROR", 1, 10)
	if len(got) != 1 || got[0][0] != "ERROR" || got[0][1] != int64(2) {
		t.Errorf("run 1 = %v, want [[ERROR 2]]", got)
	}
	// Reuse with different arguments: no state leaks between
	// executions (fresh group state and budget counter per run).
	got = run("INFO", 0, 10)
	if len(got) != 1 || got[0][0] != "INFO" || got[0][1] != int64(1) {
		t.Errorf("run 2 = %v, want [[INFO 1]]", got)
	}
	got = run("ERROR", 5, 10)
	if len(got) != 0 {
		t.Errorf("run 3 = %v, want no rows (HAVING COUNT(*) > 5)", got)
	}
	got = run("ERROR", 1, 0)
	if len(got) != 0 {
		t.Errorf("run 4 = %v, want no rows (LIMIT 0)", got)
	}
	// The direct path binds the same ordinals.
	rows := joinQueryBothPaths(t, db, q, "ERROR", 1, 10)
	if len(rows) != 1 || rows[0][1] != int64(2) {
		t.Errorf("direct path = %v, want [[ERROR 2]]", rows)
	}
	// A placeholder count mismatch fails on both paths.
	derr, _ := aggQueryErr(t, db, q, "ERROR", 1)
	if derr == nil || !strings.Contains(derr.Error(), "expects 3 arguments, got 2") {
		t.Errorf("arg count mismatch: err = %v", derr)
	}
}

// TestAggCancellation pins cancellation during accumulation (doc/16:
// poll during accumulation, finalization and output) with the
// deterministic scan hook, on both paths.
func TestAggCancellation(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T2", "S2", "")+
			joinLogLine("1797076800000000003", "ERROR", "T3", "S3", ""),
		"")
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			testScanHook = func(scanned int64) {
				if scanned == 2 {
					cancel()
				}
			}
			defer func() { testScanHook = nil }()
			db := openOrFail(t, dir)
			var err error
			if path == "direct" {
				var rows *sql.Rows
				rows, err = db.QueryContext(ctx, "SELECT sev, COUNT(*) FROM logs GROUP BY sev")
				if err == nil {
					for rows.Next() {
					}
					err = rows.Err()
					rows.Close()
				}
			} else {
				var st *sql.Stmt
				st, err = db.PrepareContext(ctx, "SELECT sev, COUNT(*) FROM logs GROUP BY sev")
				if err == nil {
					defer st.Close()
					var rows *sql.Rows
					rows, err = st.QueryContext(ctx)
					if err == nil {
						for rows.Next() {
						}
						err = rows.Err()
						rows.Close()
					}
				}
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s: err = %v, want context.Canceled", path, err)
			}
		})
	}
	// Cancellation before the sort of a grouped ORDER BY query is
	// observed before any row is published (the existing sort hook).
	ctx, cancelSort := context.WithCancel(context.Background())
	defer cancelSort()
	testSortHook = func() { cancelSort() }
	defer func() { testSortHook = nil }()
	db := openOrFail(t, dir)
	rows, err := db.QueryContext(ctx, "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY COUNT(*) DESC")
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("sort-phase cancel: err = %v, want context.Canceled", err)
	}
}

// TestAggConcurrent pins that a prepared aggregate plan executes
// concurrently without sharing per-execution state (doc/16: keep
// per-execution data out of plan and Stmt), under -race.
func TestAggConcurrent(t *testing.T) {
	db := openFixture(t)
	st, err := db.Prepare("SELECT sev, COUNT(*), SUM(sev_num) FROM logs WHERE sev = ? GROUP BY sev HAVING COUNT(*) >= ?")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sev := "ERROR"
			want := int64(2)
			if i%2 == 1 {
				sev = "INFO"
				want = 1
			}
			for j := 0; j < 5; j++ {
				rows, err := st.Query(sev, 1)
				if err != nil {
					errs <- err
					return
				}
				n := 0
				var gotSev string
				var gotCount int64
				for rows.Next() {
					var sum any
					if err := rows.Scan(&gotSev, &gotCount, &sum); err != nil {
						errs <- err
						rows.Close()
						return
					}
					n++
				}
				if err := rows.Err(); err != nil {
					errs <- err
				}
				rows.Close()
				if n != 1 || gotSev != sev || gotCount != want {
					errs <- fmt.Errorf("goroutine %d: got %d rows (%s %d), want 1 (%s %d)", i, n, gotSev, gotCount, sev, want)
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent execution: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Acceptance 4: the proposal's examples as tests
// ---------------------------------------------------------------------------

// TestAggProposalExamples pins the doc/16 examples end to end.
func TestAggProposalExamples(t *testing.T) {
	db := openFixture(t)
	// 1. The augment.sh replacement: one query returns the trace ID
	// and the count that put it first, with an explicit secondary
	// sort for ties.
	rows := joinQueryBothPaths(t, db, "SELECT trace_id, COUNT(*) FROM spans WHERE status = 'ERROR' AND trace_id IS NOT NULL GROUP BY trace_id ORDER BY COUNT(*) DESC, trace_id ASC LIMIT 1")
	if len(rows) != 1 || rows[0][0] != "abcdef0123456789abcdef0123456789" || rows[0][1] != int64(1) {
		t.Errorf("augment.sh replacement = %v, want the ERROR trace with count 1", rows)
	}
	// 2. A HAVING COUNT(*) > ? placeholder query (the doc/16 second
	// example shape, over the fixture's spans).
	rows = joinQueryBothPaths(t, db, "SELECT trace_id, COUNT(*) FROM spans WHERE trace_id IS NOT NULL GROUP BY trace_id HAVING COUNT(*) > ? ORDER BY COUNT(*) DESC, trace_id", 0)
	if len(rows) != 1 || rows[0][1] != int64(2) {
		t.Errorf("HAVING placeholder query = %v, want one trace with count 2", rows)
	}
	rows = joinQueryBothPaths(t, db, "SELECT trace_id, COUNT(*) FROM spans WHERE trace_id IS NOT NULL GROUP BY trace_id HAVING COUNT(*) > ?", 5)
	if len(rows) != 0 {
		t.Errorf("HAVING COUNT(*) > 5 = %v, want no rows", rows)
	}
	// 3. A global count with HAVING COUNT(*) < 2: empty input produces
	// ONE violation row containing 0; without HAVING the query always
	// returns one row.
	q := "SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' AND attr('http.route') = '/oups'"
	rows = joinQueryBothPaths(t, db, q+" HAVING COUNT(*) < 2")
	if len(rows) != 1 || rows[0][0] != int64(0) {
		t.Errorf("global HAVING violation = %v, want one row containing 0", rows)
	}
	// 0 < 0 is false: the same empty input produces NO row.
	rows = joinQueryBothPaths(t, db, q+" HAVING COUNT(*) < 0")
	if len(rows) != 0 {
		t.Errorf("global HAVING COUNT(*) < 0 over empty input = %v, want no rows", rows)
	}
	rows = joinQueryBothPaths(t, db, q)
	if len(rows) != 1 || rows[0][0] != int64(0) {
		t.Errorf("global count without HAVING = %v, want one row containing 0", rows)
	}
	// 4. GROUP BY route cannot report a route that never occurred: no
	// group exists for it.
	rows = joinQueryBothPaths(t, db, "SELECT attr('http.route'), COUNT(*) FROM spans GROUP BY attr('http.route')")
	for _, r := range rows {
		if r[0] == "/oups" {
			t.Errorf("GROUP BY reported a route that never occurred: %v", rows)
		}
	}
	// The fixture spans carry no http.route at all: one NULL group.
	if len(rows) != 1 || rows[0][0] != nil || rows[0][1] != int64(2) {
		t.Errorf("route groups = %v, want one NULL group with count 2", rows)
	}
}

// ---------------------------------------------------------------------------
// Labels, metadata and rejected ASTs
// ---------------------------------------------------------------------------

// TestAggLabelsMetadata pins canonical labels fixed at Prepare
// (doc/16: independent of the first result), duplicate labels with
// ordinal scanning, and the result-type table through database/sql
// metadata.
func TestAggLabelsMetadata(t *testing.T) {
	db := openFixture(t)
	// Labels are fixed at Prepare: ask for Columns before any row.
	st, err := db.Prepare("SELECT sev, COUNT(*), COUNT(trace_id), SUM(sev_num), MIN(ts_ns), MAX(ts_ns), AVG(sev_num) FROM logs GROUP BY sev")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	rows, err := st.Query()
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	wantCols := []string{"sev", "COUNT(*)", "COUNT(trace_id)", "SUM(sev_num)", "MIN(ts_ns)", "MAX(ts_ns)", "AVG(sev_num)"}
	if strings.Join(cols, ",") != strings.Join(wantCols, ",") {
		t.Errorf("columns = %v, want %v", cols, wantCols)
	}
	cts, err := rows.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes: %v", err)
	}
	// Result-type table (doc/16): counts BIGINT non-nullable; SUM(int)
	// BIGINT nullable; MIN/MAX same type as x nullable; AVG DOUBLE
	// nullable.
	wantTypes := []struct {
		db       string
		nullable bool
	}{
		{"TEXT", true},    // sev (nullable column)
		{"BIGINT", false}, // COUNT(*)
		{"BIGINT", false}, // COUNT(trace_id)
		{"BIGINT", true},  // SUM(sev_num) - integer input
		{"BIGINT", true},  // MIN(ts_ns)
		{"BIGINT", true},  // MAX(ts_ns)
		{"DOUBLE", true},  // AVG(sev_num)
	}
	for i, wt := range wantTypes {
		if cts[i].DatabaseTypeName() != wt.db {
			t.Errorf("column %d (%s) type = %s, want %s", i, cols[i], cts[i].DatabaseTypeName(), wt.db)
		}
		nul, ok := cts[i].Nullable()
		if !ok || nul != wt.nullable {
			t.Errorf("column %d (%s) nullable = %v,%v, want %v", i, cols[i], nul, ok, wt.nullable)
		}
	}
	// SUM over a DOUBLE input is DOUBLE; MIN/MAX keep the input type.
	rows2, err := db.Query("SELECT SUM(val_double), MIN(val_double), MAX(val_double), SUM(val_int), MIN(val_text) FROM metrics")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer rows2.Close()
	cts2, _ := rows2.ColumnTypes()
	want2 := []string{"DOUBLE", "DOUBLE", "DOUBLE", "BIGINT", "TEXT"}
	for i, w := range want2 {
		if cts2[i].DatabaseTypeName() != w {
			t.Errorf("metrics column %d type = %s, want %s", i, cts2[i].DatabaseTypeName(), w)
		}
		nul, _ := cts2[i].Nullable()
		if !nul {
			t.Errorf("metrics column %d must be nullable", i)
		}
	}
	// Duplicate labels survive and scan by ordinal: the same
	// interned COUNT(*) state projected twice.
	rows3 := joinQueryBothPaths(t, db, "SELECT COUNT(*), COUNT(*) FROM logs")
	if len(rows3) != 1 || rows3[0][0] != int64(3) || rows3[0][1] != int64(3) {
		t.Errorf("duplicate COUNT(*) = %v, want [[3 3]]", rows3)
	}
	r3, err := db.Query("SELECT COUNT(*), COUNT(*) FROM logs")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r3.Close()
	c3, _ := r3.Columns()
	if len(c3) != 2 || c3[0] != "COUNT(*)" || c3[1] != "COUNT(*)" {
		t.Errorf("duplicate labels = %v, want two COUNT(*) columns", c3)
	}
	// Canonical labels use the bound input, not the written
	// qualifier: COUNT(s.row_order) labels COUNT(row_order).
	r4, err := db.Query("SELECT COUNT(s.row_order) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r4.Close()
	c4, _ := r4.Columns()
	if len(c4) != 1 || c4[0] != "COUNT(row_order)" {
		t.Errorf("qualified aggregate label = %v, want [COUNT(row_order)] (canonical)", c4)
	}
}

// TestAggRejections pins the rejected AST shapes (doc/16) on both
// query paths: nested aggregates, DISTINCT, rollup, windows,
// positional GROUP BY, wrong arity, aggregates outside
// SELECT/HAVING/ORDER BY, SELECT * and aliases in aggregate queries,
// non-key expressions, HAVING on an ordinary query, unsupported
// aggregate types and input type violations.
func TestAggRejections(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		name string
		q    string
		want string // substring the error must contain
	}{
		{"nested aggregates", "SELECT COUNT(SUM(ts_ns)) FROM logs", "nested aggregates"},
		{"nested in HAVING", "SELECT COUNT(*) FROM logs HAVING SUM(COUNT(*)) > 1", "nested aggregates"},
		{"distinct in count", "SELECT COUNT(DISTINCT sev) FROM logs", "DISTINCT inside aggregate"},
		{"distinct in sum", "SELECT SUM(DISTINCT ts_ns) FROM logs", "DISTINCT inside aggregate"},
		{"distinct select", "SELECT DISTINCT sev, COUNT(*) FROM logs GROUP BY sev", "DISTINCT"},
		{"rollup", "SELECT sev, COUNT(*) FROM logs GROUP BY sev WITH ROLLUP", "WITH ROLLUP"},
		{"window count", "SELECT COUNT(*) OVER () FROM logs", "window functions"},
		{"window sum", "SELECT SUM(ts_ns) OVER (PARTITION BY sev) FROM logs", "window functions"},
		{"window over having", "SELECT COUNT(*) FROM logs HAVING COUNT(*) OVER () > 1", "window functions"},
		{"positional group by", "SELECT sev FROM logs GROUP BY 1", "positional or literal GROUP BY key"},
		{"literal group by", "SELECT sev FROM logs GROUP BY 'x'", "positional or literal GROUP BY key"},
		{"count two args", "SELECT COUNT(ts_ns, sev) FROM logs", "COUNT with 2 arguments"},
		{"count zero args", "SELECT COUNT() FROM logs", ""}, // parse error
		{"sum star", "SELECT SUM(*) FROM logs", ""},         // parse error
		{"agg in where", "SELECT sev FROM logs WHERE COUNT(*) > 1", "functions or aggregates"},
		{"agg in where sum", "SELECT sev FROM logs WHERE SUM(ts_ns) > 1", "functions or aggregates"},
		{"agg in group by", "SELECT sev FROM logs GROUP BY COUNT(*)", "in GROUP BY"},
		{"agg in limit", "SELECT COUNT(*) FROM logs LIMIT SUM(ts_ns)", "LIMIT"},
		{"agg in on", "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id AND COUNT(*) > 1", "ON"},
		{"select star grouped", "SELECT * FROM logs GROUP BY sev", "SELECT * in an aggregate query"},
		{"select star having", "SELECT * FROM logs HAVING COUNT(*) > 1", "SELECT * in an aggregate query"},
		{"output alias", "SELECT COUNT(*) AS c FROM logs", "column aliases"},
		{"non-key column select", "SELECT sev, COUNT(*) FROM logs", "must appear in GROUP BY"},
		{"non-key column order", "SELECT COUNT(*) FROM logs ORDER BY sev", "must appear in GROUP BY"},
		{"non-key column having", "SELECT COUNT(*) FROM logs GROUP BY trace_id HAVING sev = 'ERROR'", "must appear in GROUP BY"},
		{"non-key lookup select", "SELECT attr('retry'), COUNT(*) FROM logs", "must appear in GROUP BY"},
		{"non-key lookup having", "SELECT COUNT(*) FROM logs GROUP BY sev HAVING attr('retry') = 'true'", "must appear in GROUP BY"},
		{"having ordinary", "SELECT sev FROM logs HAVING sev = 'ERROR'", "HAVING on an ordinary nonaggregate query"},
		{"unsupported std", "SELECT STD(ts_ns) FROM logs", "supported aggregates"},
		{"unsupported group_concat", "SELECT GROUP_CONCAT(sev) FROM logs", "supported aggregates"},
		{"unsupported any_value", "SELECT ANY_VALUE(sev) FROM logs", "supported aggregates"},
		{"unsupported in having", "SELECT COUNT(*) FROM logs HAVING STD(ts_ns) > 1", "supported aggregates"},
		{"sum over text", "SELECT SUM(body) FROM logs", "requires a numeric input"},
		{"sum over text column", "SELECT SUM(sev) FROM logs", "requires a numeric input"},
		{"sum over bool", "SELECT SUM(monotonic) FROM metrics", "requires a numeric input"},
		{"avg over text", "SELECT AVG(sev) FROM logs", "requires a numeric input"},
		{"sum over text lookup", "SELECT SUM(attr('retry')) FROM logs", "requires a numeric input"},
		{"min over bool", "SELECT MIN(monotonic) FROM metrics", "requires a numeric or TEXT input"},
		{"max over bool", "SELECT MAX(monotonic) FROM metrics", "requires a numeric or TEXT input"},
		{"aggregate literal arg", "SELECT SUM(1) FROM logs", "only a plain column or an attribute accessor"},
		{"aggregate bind arg", "SELECT COUNT(?) FROM logs", "only a plain column or an attribute accessor"},
		{"aggregate expr arg", "SELECT SUM(ts_ns + 1) FROM logs", "only a plain column or an attribute accessor"},
		{"unknown function group by", "SELECT sev FROM logs GROUP BY upper(sev)", "in GROUP BY"},
		{"unknown column aggregate", "SELECT SUM(nosuch) FROM logs", "unknown column"},
		{"unknown column group by", "SELECT COUNT(*) FROM logs GROUP BY nosuch", "unknown column"},
		{"repeated placeholder", "SELECT COUNT(*) FROM logs HAVING COUNT(*) > ? AND COUNT(*) < ?", ""}, // ok - distinct placeholders
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			derr, _ := aggQueryErr(t, db, tc.q)
			if tc.want == "" {
				// Parse-level rejections: any clean error.
				if derr == nil {
					t.Errorf("%q: want an error, got success", tc.q)
				}
				return
			}
			if derr == nil {
				t.Fatalf("%q: want an error containing %q, got success", tc.q, tc.want)
			}
			if !strings.Contains(derr.Error(), tc.want) {
				t.Errorf("%q: error %q does not contain %q", tc.q, derr, tc.want)
			}
		})
	}
	// The repeated-placeholder case is legal: two distinct
	// placeholders in HAVING bind by ordinal.
	rows := joinQueryBothPaths(t, db, "SELECT COUNT(*) FROM logs HAVING COUNT(*) > ? AND COUNT(*) < ?", 1, 5)
	if len(rows) != 1 || rows[0][0] != int64(3) {
		t.Errorf("two HAVING placeholders = %v, want [[3]]", rows)
	}
	// Unsupported shapes carry ErrUnsupported; semantic resolution
	// failures (non-key column, unknown column) are plain errors like
	// the existing binding errors (D20 classification, logged in
	// doc/07).
	for _, q := range []string{
		"SELECT COUNT(SUM(ts_ns)) FROM logs",
		"SELECT sev FROM logs GROUP BY 1",
		"SELECT * FROM logs GROUP BY sev",
		"SELECT STD(ts_ns) FROM logs",
		"SELECT SUM(sev) FROM logs",
		"SELECT sev FROM logs HAVING sev = 'ERROR'",
	} {
		_, err := db.Query(q)
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: err = %v, want ErrUnsupported", q, err)
		}
	}
	for _, q := range []string{
		"SELECT sev, COUNT(*) FROM logs",
		"SELECT SUM(nosuch) FROM logs",
	} {
		_, err := db.Query(q)
		if err == nil || errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: err = %v, want a plain semantic error (not ErrUnsupported)", q, err)
		}
	}
}

// ---------------------------------------------------------------------------
// Group budget (doc/16 sketch 3, ISSUE 11(j))
// ---------------------------------------------------------------------------

// aggExecWhiteBox runs one query through the driver directly and
// returns the *Rows plus the row count, for budget inspection.
func aggExecWhiteBox(t *testing.T, dir string, joinBudget, groupBudget int64, query string) (*Rows, int) {
	t.Helper()
	c, err := NewConnector(dir, Options{JoinBudgetBytes: joinBudget, GroupBudgetBytes: groupBudget})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	qc, ok := conn.(driver.QueryerContext)
	if !ok {
		t.Fatal("Conn does not implement driver.QueryerContext")
	}
	rows, err := qc.QueryContext(context.Background(), query, nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	r, ok := rows.(*Rows)
	if !ok {
		t.Fatalf("rows type %T, want *Rows", rows)
	}
	n := 0
	dest := make([]driver.Value, len(r.cols))
	for {
		err := r.Next(dest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return r, n // sticky error; caller inspects r.err
		}
		n++
	}
	return r, n
}

// TestAggBudget pins the group budget (doc/16 sketch 3): negative
// options rejected, zero selects the default, exhaustion raises
// errors.Is-compatible ErrGroupBudget through Rows.Err with the phase
// named, the exact boundary succeeds, sorting of aggregate output is
// charged to grouping, the counter is fresh per execution, and a
// grouped join shares ONE counter with the smaller limit (ISSUE
// 11(j)) while an ordinary join keeps its own limit.
func TestAggBudget(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T2", "S2", "")+
			joinLogLine("1797076800000000003", "ERROR", "T3", "S3", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10"))
	q := "SELECT sev, COUNT(*) FROM logs GROUP BY sev"
	// Negative GroupBudgetBytes is rejected at connector creation.
	if _, err := NewConnector(dir, Options{GroupBudgetBytes: -1}); err == nil {
		t.Errorf("negative GroupBudgetBytes: want an error, got nil")
	}
	// A one-byte budget cannot hold even the first group.
	db := aggOpenDB(t, dir, 0, 1)
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	err = rows.Err()
	rows.Close()
	if !errors.Is(err, ErrGroupBudget) {
		t.Fatalf("tiny group budget: Rows.Err = %v, want errors.Is ErrGroupBudget", err)
	}
	if !strings.Contains(err.Error(), "phase group") {
		t.Errorf("tiny group budget: error lacks the group phase: %v", err)
	}
	if !strings.Contains(err.Error(), "Options.GroupBudgetBytes") {
		t.Errorf("tiny group budget: error lacks the option name: %v", err)
	}
	// The default budget (zero Options) succeeds through both
	// sql.OpenDB(NewConnector) and the registered path-only DSN.
	for name, db2 := range map[string]*sql.DB{
		"connector-default": aggOpenDB(t, dir, 0, 0),
		"registered-dsn":    openOrFail(t, dir),
	} {
		got := joinQueryBothPaths(t, db2, q)
		if len(got) != 2 {
			t.Errorf("%s: %d rows, want 2", name, len(got))
		}
	}
	// Exact boundary: measure the accounted usage white-box, then a
	// budget equal to it succeeds and one byte less fails.
	rExact, n := aggExecWhiteBox(t, dir, 0, 0, q)
	if n != 2 || rExact.err != nil {
		t.Fatalf("measure: %d rows, err %v", n, rExact.err)
	}
	used := rExact.gstate.budget.used
	rExact.Close()
	if used <= 0 {
		t.Fatalf("measure: accounted %d bytes, want > 0", used)
	}
	rOK, n := aggExecWhiteBox(t, dir, 0, used, q)
	if n != 2 || rOK.err != nil {
		t.Errorf("exact budget %d: %d rows, err %v; want 2 rows", used, n, rOK.err)
	}
	rOK.Close()
	rUnder, _ := aggExecWhiteBox(t, dir, 0, used-1, q)
	if !errors.Is(rUnder.err, ErrGroupBudget) {
		t.Errorf("budget one byte under: err = %v, want ErrGroupBudget", rUnder.err)
	}
	rUnder.Close()
	// Sorting of aggregate output is charged to grouping: a budget
	// that fits the groups but not the groups plus the order buffer
	// fails in the sort phase for the ordered query while the
	// streaming query succeeds.
	qOrd := q + " ORDER BY COUNT(*) DESC"
	rOrd, n := aggExecWhiteBox(t, dir, 0, 0, qOrd)
	if n != 2 || rOrd.err != nil {
		t.Fatalf("ordered measure: %d rows, err %v", n, rOrd.err)
	}
	ordUsed := rOrd.gstate.budget.used
	rOrd.Close()
	if ordUsed <= used {
		t.Fatalf("ordered accounted %d, want more than the streaming %d (the sort buffer is charged)", ordUsed, used)
	}
	mid := used + (ordUsed-used)/2
	if mid <= used || mid >= ordUsed {
		t.Fatalf("mid budget %d outside (%d, %d)", mid, used, ordUsed)
	}
	rMid, n := aggExecWhiteBox(t, dir, 0, mid, q)
	if n != 2 || rMid.err != nil {
		t.Errorf("mid budget streaming: %d rows, err %v; want 2 rows", n, rMid.err)
	}
	rMid.Close()
	rMidOrd, _ := aggExecWhiteBox(t, dir, 0, mid, qOrd)
	if !errors.Is(rMidOrd.err, ErrGroupBudget) || !strings.Contains(rMidOrd.err.Error(), "phase sort") {
		t.Errorf("mid budget ordered: err = %v, want ErrGroupBudget in phase sort", rMidOrd.err)
	}
	rMidOrd.Close()
	// Fresh counter per execution: a prepared statement executed
	// twice with a budget that fits exactly ONE execution succeeds
	// both times.
	c, err := NewConnector(dir, Options{GroupBudgetBytes: used})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	dbExact := sql.OpenDB(c)
	defer dbExact.Close()
	st, err := dbExact.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	for i := 0; i < 2; i++ {
		rows, err := st.Query()
		if err != nil {
			t.Fatalf("execution %d: %v", i, err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil {
			t.Errorf("execution %d: Rows.Err = %v (a shared counter would fail the second run)", i, err)
		}
		rows.Close()
		if n != 2 {
			t.Errorf("execution %d: %d rows, want 2", i, n)
		}
	}
	// Grouped join: ONE shared counter with the smaller of the two
	// resolved limits (ISSUE 11(j)).
	jq := "SELECT l.sev, COUNT(*) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev"
	rJ, n := aggExecWhiteBox(t, dir, 1000000, 500000, jq)
	if n != 1 || rJ.err != nil {
		t.Fatalf("grouped join measure: %d rows, err %v", n, rJ.err)
	}
	if rJ.gstate.budget != rJ.js.budget {
		t.Errorf("grouped join: group and join budgets are different counters, want ONE shared counter")
	}
	if rJ.js.budget.limit != 500000 {
		t.Errorf("grouped join: shared limit = %d, want the smaller 500000", rJ.js.budget.limit)
	}
	rJ.Close()
	// The smaller limit is the join's when it is lower.
	rJ2, _ := aggExecWhiteBox(t, dir, 300000, 500000, jq)
	if rJ2.js.budget.limit != 300000 {
		t.Errorf("grouped join: shared limit = %d, want the smaller 300000", rJ2.js.budget.limit)
	}
	rJ2.Close()
	// A join build failure on the shared counter raises ErrJoinBudget;
	// a grouping failure raises ErrGroupBudget.
	rJ3, _ := aggExecWhiteBox(t, dir, 1, 1000000, jq)
	if !errors.Is(rJ3.err, ErrJoinBudget) {
		t.Errorf("tiny shared budget (join phase): err = %v, want ErrJoinBudget", rJ3.err)
	}
	rJ3.Close()
	// An ordinary join keeps the join limit untouched by the group
	// option.
	rPlain, n := aggExecWhiteBox(t, dir, 1000000, 1, "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if n != 1 || rPlain.err != nil {
		t.Fatalf("ordinary join: %d rows, err %v", n, rPlain.err)
	}
	if rPlain.js.budget.limit != 1000000 {
		t.Errorf("ordinary join: limit = %d, want the join limit 1000000 untouched", rPlain.js.budget.limit)
	}
	if rPlain.gstate != nil {
		t.Errorf("ordinary join: gstate must be nil")
	}
	rPlain.Close()
	// MAX(TEXT) growth is charged: a budget that fits the short
	// extremum but not the longer replacement fails when the longer
	// value arrives.
	dirTxt := joinRun(t,
		joinLogLine("1797076800000000001", "E", "", "", `"body":"short"`)+
			joinLogLine("1797076800000000002", "E", "", "", `"body":"a-much-longer-body-value"`),
		"")
	rT, n := aggExecWhiteBox(t, dirTxt, 0, 0, "SELECT MAX(body) FROM logs")
	if n != 1 || rT.err != nil {
		t.Fatalf("MAX(TEXT) measure: %d rows, err %v", n, rT.err)
	}
	usedTxt := rT.gstate.budget.used
	rT.Close()
	// The accounted usage must include the longer body's bytes: the
	// global group charge plus the retained extremum string.
	if usedTxt < int64(len("a-much-longer-body-value")) {
		t.Errorf("MAX(TEXT) accounted %d bytes, want at least the retained extremum length", usedTxt)
	}
	rT2, _ := aggExecWhiteBox(t, dirTxt, 0, usedTxt-1, "SELECT MAX(body) FROM logs")
	if !errors.Is(rT2.err, ErrGroupBudget) {
		t.Errorf("MAX(TEXT) budget one byte under: err = %v, want ErrGroupBudget", rT2.err)
	}
	rT2.Close()
}
