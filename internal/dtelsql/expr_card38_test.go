package dtelsql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// Card 38 (doc/21-assertion-expressions-proposal.md features 1-2)
// tests: conditional counts COUNT(CASE WHEN predicate THEN 1 END) and
// numeric arithmetic + - * /. The acceptance plan is the proposal's
// "Acceptance and delivery" items 1, 2, 3 and 5 (item 4, REGEXP, is
// card 39):
//
//   - Item 1 (TestExprConditionalCount, TestExprStateSharing,
//     TestExprConditionalCountJoin): zero/all/some matches, missing
//     statuses, explicit ELSE NULL, rejected ELSE 0 with the hint and
//     nested aggregates, LEFT JOIN unmatched rows and duplicate
//     matches, state sharing for repeated literals and separation for
//     different binds, both query paths.
//   - Item 2 (TestExprErrorRateGate, TestExprGateControls,
//     TestExprJqOracle): the report-error-rate.sql gate on
//     testdata/sealed-openobserve-outage at both thresholds, the
//     no-matching-operation global group ["0","0"], the GROUP BY
//     difference, malformed-status coverage, 1/20 and 2/20 controls,
//     one observation, and the local jq oracle comparison.
//   - Item 3 (TestExprDiagnostic, TestExprMetricArithmetic,
//     TestExprNumericCorrectness, TestExprRejections): the diagnostic
//     query values, the orders metric arithmetic with exact decimal
//     strings, math/big boundary and randomized checks, precedence,
//     signed binds, mixed types, nullable operands, both zero signs,
//     overflow including MinInt64 * -1, nonfinite results, guarded
//     division, metadata on empty results, aggregate references only
//     inside arithmetic in ORDER BY/HAVING, and the rejected shapes.
//   - Item 5 (TestExprIntegration, TestExprBindResolution,
//     TestExprOrderByExpression, TestExprShortCircuit): direct,
//     prepared, concurrent and race tests, budget exhaustion,
//     cancellation, bind validation before the scan, per-execution
//     result types, ORDER BY expressions absent from SELECT, and no
//     extra retained rows per candidate.
//
// Helpers reuse the package's existing fixtures: openFixture/
// queryAll (query_test.go), writeRun (scan_test.go), joinRun/
// joinLogLine/joinSpanLine (join_card28_test.go), aggOpenDB/
// aggQueryErr (agg_card32_test.go).

// exprSpanLine builds one span NDJSON line with the fields the
// assertion queries need (service, kind, name, status, duration);
// empty strings omit the field (NULL on read).
func exprSpanLine(ts, service, kind, name, status, duration string) string {
	fields := []string{`"v":1`, `"signal":"span"`, fmt.Sprintf(`"ts":"%s"`, ts), `"res":{}`, `"attr":{}`}
	if service != "" {
		fields = append(fields, fmt.Sprintf(`"service":%q`, service))
	}
	if kind != "" {
		fields = append(fields, fmt.Sprintf(`"kind":%q`, kind))
	}
	if name != "" {
		fields = append(fields, fmt.Sprintf(`"name":%q`, name))
	}
	if status != "" {
		fields = append(fields, fmt.Sprintf(`"status":%q`, status))
	}
	if duration != "" {
		fields = append(fields, fmt.Sprintf(`"duration_ns":%q`, duration))
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// exprRun builds a sealed scratch run holding only spans.
func exprRun(t *testing.T, spans string) string {
	t.Helper()
	return writeRun(t, map[string]string{"span": spans})
}

// exprQueryBothPaths runs the query on both paths (direct and
// prepared) and returns the columns and rows, failing when the paths
// disagree.
func exprQueryBothPaths(t *testing.T, db *sql.DB, q string, args ...any) ([]string, [][]any) {
	t.Helper()
	cols, direct := queryAll(t, db, q, args...)
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare(%q): %v", q, err)
	}
	defer st.Close()
	rows, err := st.Query(args...)
	if err != nil {
		t.Fatalf("stmt.Query(%q): %v", q, err)
	}
	defer rows.Close()
	pcols, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	var prepared [][]any
	for rows.Next() {
		vals := make([]any, len(pcols))
		dest := make([]any, len(pcols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		prepared = append(prepared, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("prepared Rows.Err: %v", err)
	}
	if strings.Join(cols, ",") != strings.Join(pcols, ",") {
		t.Fatalf("column names disagree: direct %v prepared %v", cols, pcols)
	}
	if len(direct) != len(prepared) {
		t.Fatalf("row counts disagree: direct %d prepared %d", len(direct), len(prepared))
	}
	for i := range direct {
		if fmt.Sprintf("%v", direct[i]) != fmt.Sprintf("%v", prepared[i]) {
			t.Fatalf("row %d disagrees: direct %v prepared %v", i, direct[i], prepared[i])
		}
	}
	return cols, direct
}

// exprQueryErrBothPaths runs the query on both paths and returns the
// two errors (nil when the query succeeded), failing when the paths
// disagree on success vs failure.
func exprQueryErrBothPaths(t *testing.T, db *sql.DB, q string, args ...any) (directErr, preparedErr error) {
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
		prows, qerr := st.Query(args...)
		if qerr != nil {
			preparedErr = qerr
		} else {
			for prows.Next() {
			}
			preparedErr = prows.Err()
			prows.Close()
		}
	}
	if (directErr == nil) != (preparedErr == nil) {
		t.Fatalf("paths disagree on %q: direct err %v, prepared err %v", q, directErr, preparedErr)
	}
	return directErr, preparedErr
}

// gateQuery is the report-error-rate.sql gate query (doc/21), kept
// identical to testdata/assert-expr/report-error-rate.sql.
const gateQuery = `SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END)
FROM spans
WHERE service = 'dotnet_demo-reporting-service'
  AND kind = 'SERVER' AND name = 'GET /reports/build'
HAVING COUNT(*) < 2
    OR COUNT(CASE WHEN status IN ('UNSET', 'OK', 'ERROR')
                  THEN 1 END) != COUNT(*)
    OR COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 100
       > COUNT(*) * ?`

// TestExprConditionalCount pins doc/21 acceptance item 1: zero, all
// and some matches, missing statuses, explicit ELSE NULL, the empty
// global group and grouped empty input, on both query paths.
func TestExprConditionalCount(t *testing.T) {
	db := openFixture(t)
	// Some matches: the fixture spans are charge (ERROR) and refund
	// (OK) - one of two.
	cols, rows := exprQueryBothPaths(t, db,
		"SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(1) {
		t.Fatalf("some matches: rows = %v, want [[2 1]]", rows)
	}
	if cols[1] != "COUNT(CASE WHEN status = 'ERROR' THEN 1 END)" {
		t.Fatalf("label = %q", cols[1])
	}
	// All matches.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN status IN ('ERROR', 'OK') THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(2) {
		t.Fatalf("all matches: rows = %v, want [[2]]", rows)
	}
	// Zero matches: a non-nullable BIGINT zero, not NULL.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN status = 'UNSET' THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(0) {
		t.Fatalf("zero matches: rows = %v, want [[0]] (non-nullable)", rows)
	}
	// Missing statuses: a span without a status field reads NULL, and
	// a NULL comparison is false - the row is skipped by this counter
	// only.
	dir := exprRun(t,
		exprSpanLine("1797076800000000001", "svc", "SERVER", "op", "ERROR", "100")+
			exprSpanLine("1797076800000000002", "svc", "SERVER", "op", "", "100")+
			exprSpanLine("1797076800000000003", "svc", "SERVER", "op", "OK", "100"))
	db2 := openJoinDB(t, dir, 0)
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(3) || rows[0][1] != int64(1) {
		t.Fatalf("missing status: rows = %v, want [[3 1]]", rows)
	}
	// Explicit ELSE NULL is accepted and means the same as no ELSE.
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE NULL END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("ELSE NULL: rows = %v, want [[1]]", rows)
	}
	// The empty global group reports a non-nullable zero.
	empty := exprRun(t, "")
	db3 := openJoinDB(t, empty, 0)
	_, rows = exprQueryBothPaths(t, db3,
		"SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(0) || rows[0][1] != int64(0) {
		t.Fatalf("empty global group: rows = %v, want [[0 0]]", rows)
	}
	// A grouped query over empty input still has no groups.
	_, rows = exprQueryBothPaths(t, db3,
		"SELECT service, COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans GROUP BY service")
	if len(rows) != 0 {
		t.Fatalf("grouped empty input: rows = %v, want none", rows)
	}
	// A group with no matches reports zero (not NULL, not absent).
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT service, COUNT(CASE WHEN status = 'UNSET' THEN 1 END) FROM spans GROUP BY service")
	if len(rows) != 1 || rows[0][1] != int64(0) {
		t.Fatalf("no-match group: rows = %v, want [[svc 0]]", rows)
	}
	// The predicate uses full WHERE semantics: qualified references,
	// attribute access, positional binds, NULL rules, short-circuiting.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN spans.status = 'ERROR' AND attr('amount') = '42.5' THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("qualified+lookup predicate: rows = %v, want [[1]]", rows)
	}
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN status = ? THEN 1 END) FROM spans", "ERROR")
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("bound predicate: rows = %v, want [[1]]", rows)
	}
	// Short-circuiting inside the predicate: the FALSE left side
	// skips the division by zero on the right.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN status = 'NOPE' AND 1 / (row_order - row_order) > 0 THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(0) {
		t.Fatalf("short-circuit predicate: rows = %v, want [[0]]", rows)
	}
	// Arithmetic inside the predicate comparison.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT COUNT(CASE WHEN duration_ns / 1000 > 3 THEN 1 END) FROM spans")
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("arithmetic predicate: rows = %v, want [[1]] (4900/1000=4.9 > 3; 3000/1000=3.0 is not > 3)", rows)
	}
}

// TestExprStateSharing pins the aggIdent predicate identity (doc/21
// sketch 1): equal literal conditions in SELECT and HAVING share one
// counter, no ELSE and ELSE NULL share, two written question marks
// have distinct ordinals and stay distinct, and different predicates
// allocate separate states. White-box over the compiled plan.
func TestExprStateSharing(t *testing.T) {
	count := func(q string, args ...any) int {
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
	// The same literal condition written in SELECT and HAVING (twice)
	// is ONE state together with COUNT(*).
	if n := count(`SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans
		HAVING COUNT(CASE WHEN status = 'ERROR' THEN 1 END) > 0
		   OR COUNT(CASE WHEN status = 'ERROR' THEN 1 END) < 0`); n != 2 {
		t.Fatalf("shared literal condition: %d agg states, want 2 (COUNT(*) + one shared conditional count)", n)
	}
	// No ELSE and ELSE NULL are the same semantics: one state.
	if n := count(`SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END),
		COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE NULL END) FROM spans`); n != 1 {
		t.Fatalf("ELSE NULL sharing: %d agg states, want 1", n)
	}
	// Two written question marks have distinct ordinals even when the
	// labels match: two states.
	if n := count(`SELECT COUNT(CASE WHEN status = ? THEN 1 END),
		COUNT(CASE WHEN status = ? THEN 1 END) FROM spans`); n != 2 {
		t.Fatalf("distinct bind ordinals: %d agg states, want 2", n)
	}
	// Different predicates allocate separate states.
	if n := count(`SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END),
		COUNT(CASE WHEN status = 'OK' THEN 1 END) FROM spans`); n != 2 {
		t.Fatalf("different predicates: %d agg states, want 2", n)
	}
	// A qualified and an unqualified reference to the same column
	// resolve to the same identity: one state.
	if n := count(`SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END),
		COUNT(CASE WHEN spans.status = 'ERROR' THEN 1 END) FROM spans`); n != 1 {
		t.Fatalf("qualified/unqualified sharing: %d agg states, want 1", n)
	}
	// The shared state is updated ONCE per candidate: the gate query
	// over the fixture returns the same error count in SELECT and
	// HAVING terms.
	db := openFixture(t)
	_ = db
	dir := exprRun(t,
		exprSpanLine("1797076800000000001", "svc", "SERVER", "op", "ERROR", "100")+
			exprSpanLine("1797076800000000002", "svc", "SERVER", "op", "OK", "100"))
	db2 := openJoinDB(t, dir, 0)
	_, rows := exprQueryBothPaths(t, db2,
		`SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END),
		        COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 10
		 FROM spans
		 HAVING COUNT(CASE WHEN status = 'ERROR' THEN 1 END) = 1`)
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][1] != int64(10) {
		t.Fatalf("shared state update: rows = %v, want [[1 10]]", rows)
	}
}

// TestExprConditionalCountJoin pins the LEFT JOIN composition (doc/21
// acceptance item 1): unmatched rows read NULL on the right side (the
// predicate is false, the row still counts in COUNT(*)), and duplicate
// right matches each contribute a vote.
func TestExprConditionalCountJoin(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T2", "S2", "")+
			joinLogLine("1797076800000000003", "ERROR", "T3", "S3", ""),
		joinSpanLine("1797076800000000001", "T1", "S1", "", "op", "ERROR", "100")+
			joinSpanLine("1797076800000000002", "T1", "S1", "", "op", "OK", "100")+ // duplicate right key
			joinSpanLine("1797076800000000003", "T2", "S2", "", "op", "ERROR", "100"))
	db := openJoinDB(t, dir, 0)
	// Log T3 has no span partner: its pair reads NULL on s.status, so
	// the conditional count skips it while COUNT(*) counts the pair.
	// Log T1 has TWO span partners (duplicate key): two pairs, one
	// ERROR and one OK.
	_, rows := exprQueryBothPaths(t, db,
		`SELECT COUNT(*), COUNT(CASE WHEN s.status = 'ERROR' THEN 1 END)
		 FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id`)
	if len(rows) != 1 || rows[0][0] != int64(4) || rows[0][1] != int64(2) {
		t.Fatalf("LEFT JOIN conditional count: rows = %v, want [[4 2]] (4 pairs: T1x2, T2, T3-NULL; 2 ERROR)", rows)
	}
	// Grouped by the left key: the unmatched group reports zero.
	_, rows = exprQueryBothPaths(t, db,
		`SELECT l.sev, COUNT(*), COUNT(CASE WHEN s.status = 'ERROR' THEN 1 END)
		 FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id
		 GROUP BY l.sev ORDER BY l.sev`)
	if len(rows) != 2 {
		t.Fatalf("grouped join: rows = %v, want 2 groups", rows)
	}
	// ERROR group: logs T1 (2 pairs, 1 ERROR) + T3 (1 pair, NULL) =
	// 3 pairs, 1 ERROR. INFO group: T2 = 1 pair, 1 ERROR.
	if rows[0][0] != "ERROR" || rows[0][1] != int64(3) || rows[0][2] != int64(1) {
		t.Fatalf("ERROR group: %v, want [ERROR 3 1]", rows[0])
	}
	if rows[1][0] != "INFO" || rows[1][1] != int64(1) || rows[1][2] != int64(1) {
		t.Fatalf("INFO group: %v, want [INFO 1 1]", rows[1])
	}
}

// TestExprErrorRateGate pins doc/21 acceptance item 2 on
// testdata/sealed-openobserve-outage: the gate query returns the
// counts [2,1]; at threshold 5 the HAVING violation emits one row, at
// 50 equality is allowed and no row is emitted; the no-matching-
// operation global group returns ["0","0"] and fails the sample
// floor; GROUP BY service would lose the missing group.
func TestExprErrorRateGate(t *testing.T) {
	dir := "testdata/sealed-openobserve-outage"
	db := openJoinDB(t, dir, 0)
	// The counts themselves, without HAVING.
	_, rows := exprQueryBothPaths(t, db,
		`SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END)
		 FROM spans
		 WHERE service = 'dotnet_demo-reporting-service'
		   AND kind = 'SERVER' AND name = 'GET /reports/build'`)
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(1) {
		t.Fatalf("gate counts: rows = %v, want [[2 1]]", rows)
	}
	// Threshold 5: 1*100 = 100 > 2*5 = 10 -> one violation row.
	_, rows = exprQueryBothPaths(t, db, gateQuery, int64(5))
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(1) {
		t.Fatalf("gate at 5: rows = %v, want one violation row [2 1]", rows)
	}
	// Threshold 50: 100 > 100 is false (equality allowed) -> no row.
	_, rows = exprQueryBothPaths(t, db, gateQuery, int64(50))
	if len(rows) != 0 {
		t.Fatalf("gate at 50: rows = %v, want none (equality allowed)", rows)
	}
	// Threshold 49: 100 > 98 -> violation (integer products, no
	// rounding at the boundary).
	_, rows = exprQueryBothPaths(t, db, gateQuery, int64(49))
	if len(rows) != 1 {
		t.Fatalf("gate at 49: rows = %v, want one violation row", rows)
	}
	// No matching operation but other spans present: the global group
	// returns ["0","0"] and fails the sample floor (COUNT(*) < 2).
	_, rows = exprQueryBothPaths(t, db,
		`SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END)
		 FROM spans
		 WHERE service = 'dotnet_demo-reporting-service'
		   AND kind = 'SERVER' AND name = 'GET /nonexistent'
		 HAVING COUNT(*) < 2
		    OR COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 100 > COUNT(*) * ?`, int64(5))
	if len(rows) != 1 || rows[0][0] != int64(0) || rows[0][1] != int64(0) {
		t.Fatalf("no matching operation: rows = %v, want [[0 0]] failing the floor", rows)
	}
	// GROUP BY service would LOSE the missing group: zero rows.
	_, rows = exprQueryBothPaths(t, db,
		`SELECT service, COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END)
		 FROM spans
		 WHERE service = 'dotnet_demo-reporting-service'
		   AND kind = 'SERVER' AND name = 'GET /nonexistent'
		 GROUP BY service`)
	if len(rows) != 0 {
		t.Fatalf("GROUP BY loses the missing group: rows = %v, want none", rows)
	}
	// The gate query file in testdata stays identical to the pinned
	// query text (modulo comments and whitespace).
	buf, err := exec.Command("cat", "testdata/assert-expr/report-error-rate.sql").Output()
	if err != nil {
		t.Fatalf("reading the gate SQL file: %v", err)
	}
	normalize := func(s string) string {
		var b strings.Builder
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "--") {
				continue
			}
			b.WriteString(strings.Join(strings.Fields(line), " "))
			b.WriteString(" ")
		}
		return b.String()
	}
	if normalize(string(buf)) != normalize(gateQuery) {
		t.Fatalf("testdata/assert-expr/report-error-rate.sql drifted from the pinned gate query:\nfile: %q\npin:  %q",
			normalize(string(buf)), normalize(gateQuery))
	}
}

// TestExprGateControls pins the independent controls of doc/21
// acceptance item 2: 1/20 and 2/20 errors at 5 percent (equality
// allowed at the boundary), one observation, an unknown (malformed)
// status counting against coverage even when every recognized
// observation was successful, and an empty signal.
func TestExprGateControls(t *testing.T) {
	// 20 observations for the operation; errors injected per case.
	build := func(errors int, statuses []string) string {
		var b strings.Builder
		for i := 0; i < 20; i++ {
			st := "OK"
			if i < errors {
				st = "ERROR"
			} else if statuses != nil && i-errors < len(statuses) {
				st = statuses[i-errors]
			}
			b.WriteString(exprSpanLine(fmt.Sprintf("179707680000000%04d", i+1),
				"dotnet_demo-reporting-service", "SERVER", "GET /reports/build", st, "1000"))
		}
		return b.String()
	}
	gate := `SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END)
		FROM spans
		WHERE service = 'dotnet_demo-reporting-service'
		  AND kind = 'SERVER' AND name = 'GET /reports/build'
		HAVING COUNT(*) < 2
		    OR COUNT(CASE WHEN status IN ('UNSET', 'OK', 'ERROR') THEN 1 END) != COUNT(*)
		    OR COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 100 > COUNT(*) * ?`
	// 1/20 errors at 5 percent: 1*100 = 100 vs 20*5 = 100 - equality
	// is allowed, the gate passes (no violation row).
	db := openJoinDB(t, exprRun(t, build(1, nil)), 0)
	_, rows := exprQueryBothPaths(t, db, gate, int64(5))
	if len(rows) != 0 {
		t.Fatalf("1/20 at 5%%: rows = %v, want none (equality allowed)", rows)
	}
	// 2/20 errors at 5 percent: 200 > 100 -> violation.
	db = openJoinDB(t, exprRun(t, build(2, nil)), 0)
	_, rows = exprQueryBothPaths(t, db, gate, int64(5))
	if len(rows) != 1 || rows[0][0] != int64(20) || rows[0][1] != int64(2) {
		t.Fatalf("2/20 at 5%%: rows = %v, want one violation row [20 2]", rows)
	}
	// One observation: the sample floor fails regardless of status.
	db = openJoinDB(t, exprRun(t,
		exprSpanLine("1797076800000000001", "dotnet_demo-reporting-service", "SERVER", "GET /reports/build", "OK", "1000")), 0)
	_, rows = exprQueryBothPaths(t, db, gate, int64(50))
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("one observation: rows = %v, want one violation row [1 0]", rows)
	}
	// A malformed status counts against coverage even when every
	// recognized observation was successful: 2 spans, statuses OK and
	// WEIRD -> coverage 1 != 2 -> violation at any threshold.
	db = openJoinDB(t, exprRun(t,
		exprSpanLine("1797076800000000001", "dotnet_demo-reporting-service", "SERVER", "GET /reports/build", "OK", "1000")+
			exprSpanLine("1797076800000000002", "dotnet_demo-reporting-service", "SERVER", "GET /reports/build", "WEIRD", "1000")), 0)
	_, rows = exprQueryBothPaths(t, db, gate, int64(100))
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != int64(0) {
		t.Fatalf("malformed status: rows = %v, want one violation row [2 0] (coverage)", rows)
	}
	// An empty signal: the global group reports [0 0] and fails the
	// floor (the CLI's --require evidence check is the exit-2 layer,
	// pinned in the CLI tests).
	db = openJoinDB(t, exprRun(t, ""), 0)
	_, rows = exprQueryBothPaths(t, db, gate, int64(5))
	if len(rows) != 1 || rows[0][0] != int64(0) || rows[0][1] != int64(0) {
		t.Fatalf("empty signal: rows = %v, want [[0 0]]", rows)
	}
}

// TestExprJqOracle compares the SQL gate with the independent jq
// oracle LOCAL to this repo (testdata/assert-expr/error-rate-oracle.jq,
// doc/21 acceptance item 2) over the same sealed fixture, at several
// thresholds. The oracle never reads the sibling checkout.
func TestExprJqOracle(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		if os.Getenv("DTEL_SQL_PARITY_STRICT") == "1" {
			t.Fatalf("jq unavailable but DTEL_SQL_PARITY_STRICT=1")
		}
		t.Skip("jq unavailable; skipping the oracle comparison")
	}
	if _, err := exec.LookPath("zstd"); err != nil {
		if os.Getenv("DTEL_SQL_PARITY_STRICT") == "1" {
			t.Fatalf("zstd unavailable but DTEL_SQL_PARITY_STRICT=1")
		}
		t.Skip("zstd unavailable; skipping the oracle comparison")
	}
	db := openJoinDB(t, "testdata/sealed-openobserve-outage", 0)
	for _, limit := range []int64{0, 5, 49, 50, 100} {
		// Oracle: [n, e, violated] recomputed by division.
		cmd := exec.Command("sh", "-c",
			"zstd -dc testdata/sealed-openobserve-outage/spans.ndjson.zst | "+
				fmt.Sprintf("jq -s --argjson limit %d -f testdata/assert-expr/error-rate-oracle.jq", limit))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("oracle at %d: %v", limit, err)
		}
		var oracle []any
		if err := jsonUnmarshal(out, &oracle); err != nil {
			t.Fatalf("oracle output at %d: %v (%q)", limit, err, out)
		}
		if len(oracle) != 3 {
			t.Fatalf("oracle at %d: %v, want [n e violated]", limit, oracle)
		}
		n := oracle[0].(float64)
		e := oracle[1].(float64)
		violated := oracle[2].(bool)
		// SQL: the same counts and the same decision.
		_, rows := exprQueryBothPaths(t, db, gateQuery, limit)
		if int(n) != 2 || int(e) != 1 {
			t.Fatalf("oracle counts at %d: [%v %v], want [2 1]", limit, n, e)
		}
		gotViolated := len(rows) == 1
		if gotViolated != violated {
			t.Fatalf("decision mismatch at %d: oracle violated=%v, SQL rows=%d", limit, violated, len(rows))
		}
		if gotViolated && (rows[0][0] != int64(n) || rows[0][1] != int64(e)) {
			t.Fatalf("count mismatch at %d: SQL %v vs oracle [%v %v]", limit, rows[0], n, e)
		}
	}
}

// jsonUnmarshal decodes one JSON value (test-local helper to keep the
// oracle comparison dependency-free).
func jsonUnmarshal(b []byte, v any) error {
	return json.Unmarshal(b, v)
}

// TestExprDiagnostic pins the doc/21 diagnostic query on
// testdata/sealed-openobserve-outage: per-service span counts, error
// percent and mean milliseconds, before display rounding.
func TestExprDiagnostic(t *testing.T) {
	db := openJoinDB(t, "testdata/sealed-openobserve-outage", 0)
	cols, rows := exprQueryBothPaths(t, db,
		`SELECT service, COUNT(*),
		        100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*),
		        AVG(duration_ns) / 1000000.0
		 FROM spans
		 WHERE kind = 'SERVER'
		 GROUP BY service
		 ORDER BY service`)
	if len(rows) != 2 {
		t.Fatalf("diagnostic: rows = %v, want 2 groups", rows)
	}
	// dotnet_demo-audit-service: 1 SERVER span (GET /audit/query,
	// UNSET, 41402100 ns) -> 0 percent, 41.4021 ms.
	if rows[0][0] != "dotnet_demo-audit-service" || rows[0][1] != int64(1) {
		t.Fatalf("audit row: %v", rows[0])
	}
	if rows[0][2] != float64(0) {
		t.Fatalf("audit error percent: %v, want 0", rows[0][2])
	}
	if math.Abs(rows[0][3].(float64)-41.4021) > 1e-9 {
		t.Fatalf("audit mean ms: %v, want 41.4021", rows[0][3])
	}
	// dotnet_demo-reporting-service: 2 SERVER spans (UNSET 208004000
	// ns, ERROR 102471400 ns) -> 50 percent, 155.2377 ms.
	if rows[1][0] != "dotnet_demo-reporting-service" || rows[1][1] != int64(2) {
		t.Fatalf("reporting row: %v", rows[1])
	}
	if rows[1][2] != float64(50) {
		t.Fatalf("reporting error percent: %v, want 50", rows[1][2])
	}
	if math.Abs(rows[1][3].(float64)-155.2377) > 1e-9 {
		t.Fatalf("reporting mean ms: %v, want 155.2377", rows[1][3])
	}
	if len(cols) != 4 {
		t.Fatalf("cols = %v", cols)
	}
	// Every emitted group has at least one row, so the ratio
	// denominator is never zero here; AVG skips missing durations -
	// pin that a group with a missing duration still emits and that
	// COUNT(duration_ns) exposes the gap for a latency gate.
	dir := exprRun(t,
		exprSpanLine("1797076800000000001", "svc", "SERVER", "op", "OK", "1000000")+
			exprSpanLine("1797076800000000002", "svc", "SERVER", "op", "ERROR", ""))
	db2 := openJoinDB(t, dir, 0)
	_, rows = exprQueryBothPaths(t, db2,
		`SELECT service, COUNT(*), COUNT(duration_ns), AVG(duration_ns) / 1000000.0
		 FROM spans GROUP BY service`)
	if len(rows) != 1 || rows[0][1] != int64(2) || rows[0][2] != int64(1) {
		t.Fatalf("AVG skips missing durations: rows = %v, want [[svc 2 1 1.0]]", rows)
	}
	if rows[0][3] != float64(1) {
		t.Fatalf("AVG over the present duration: %v, want 1.0 ms", rows[0][3])
	}
}

// TestExprMetricArithmetic pins doc/21 acceptance item 3's metric
// example on testdata/sealed-logs-spans-metrics: val_int -
// 9007199254740992 keeps every digit (converting both operands to
// double first would lose the excess), elapsed-time subtraction
// before division, and byte-gauge display after a unit check.
func TestExprMetricArithmetic(t *testing.T) {
	db := openFixture(t)
	cols, rows := exprQueryBothPaths(t, db,
		`SELECT val_int, val_int - 9007199254740992
		 FROM metrics
		 WHERE name = 'orders' AND kind = 'gauge' AND unit = '1'
		   AND val_int IS NOT NULL`)
	if len(rows) != 1 {
		t.Fatalf("orders: rows = %v, want one row", rows)
	}
	// Exact decimal strings: 9007199254740993 - 9007199254740992 = 1
	// in int64; as doubles both operands round to 9007199254740992
	// and the difference would be 0.
	if fmt.Sprintf("%v", rows[0][0]) != "9007199254740993" || fmt.Sprintf("%v", rows[0][1]) != "1" {
		t.Fatalf("orders arithmetic: %v, want [9007199254740993 1] exact", rows[0])
	}
	if _, ok := rows[0][1].(int64); !ok {
		t.Fatalf("difference type: %T, want int64 (BIGINT)", rows[0][1])
	}
	if cols[1] != "(val_int - 9007199254740992)" {
		t.Fatalf("label = %q", cols[1])
	}
	// Elapsed time: subtract integer nanoseconds BEFORE dividing by
	// 1000000.0 (dividing first would round above 2^53).
	_, rows = exprQueryBothPaths(t, db,
		`SELECT (ts_ns - start_ts_ns) / 1000000.0
		 FROM spans WHERE name = 'charge'`)
	if len(rows) != 1 {
		t.Fatalf("elapsed: rows = %v", rows)
	}
	// charge: ts 1797076800000005000 - start 1797076800000000100 =
	// 4900 ns = 0.0049 ms.
	if math.Abs(rows[0][0].(float64)-0.0049) > 1e-12 {
		t.Fatalf("elapsed ms: %v, want 0.0049", rows[0][0])
	}
	// Byte gauge display after checking the unit: val_int /
	// 1048576.0 yields DOUBLE.
	dir := writeRun(t, map[string]string{"metric": aggMetricLine("1797076800000001000", "bytes", `"2097152"`, `"unit":"By"`)})
	db2 := openJoinDB(t, dir, 0)
	_, rows = exprQueryBothPaths(t, db2,
		`SELECT val_int / 1048576.0 FROM metrics WHERE name = 'bytes' AND unit = 'By'`)
	if len(rows) != 1 || rows[0][0] != float64(2) {
		t.Fatalf("byte gauge: rows = %v, want [[2.0]]", rows)
	}
	if _, ok := rows[0][0].(float64); !ok {
		t.Fatalf("division type: %T, want float64 (DOUBLE)", rows[0][0])
	}
	// Coverage check: a differently typed point would invalidate the
	// test - the orders gauge has val_int set and val_double NULL.
	_, rows = exprQueryBothPaths(t, db,
		`SELECT COUNT(*), COUNT(val_int), COUNT(val_double) FROM metrics WHERE name = 'orders'`)
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][1] != int64(1) || rows[0][2] != int64(0) {
		t.Fatalf("orders coverage: rows = %v, want [[1 1 0]]", rows)
	}
}

// TestExprNumericCorrectness pins doc/21 acceptance item 3: checked
// integer operations against math/big on boundaries and randomized
// inputs, precedence, signed binds, mixed numeric types, nullable
// operands, both zero signs, overflow including MinInt64 * -1,
// nonfinite results, guarded division and metadata on empty results.
func TestExprNumericCorrectness(t *testing.T) {
	// White-box: the three checked operations against math/big on
	// boundaries and deterministic randomized inputs.
	boundaries := []int64{0, 1, -1, 2, -2, math.MaxInt64, math.MinInt64,
		math.MaxInt64 - 1, math.MinInt64 + 1, 1 << 32, -(1 << 32),
		3037000499, -3037000499, 3037000500, -3037000500}
	checkOp := func(name string, fn func(a, b int64) (int64, bool), bigFn func(a, b *big.Int) *big.Int) {
		t.Helper()
		cases := [][2]int64{}
		for _, a := range boundaries {
			for _, b := range boundaries {
				cases = append(cases, [2]int64{a, b})
			}
		}
		rng := rand.New(rand.NewSource(38))
		for i := 0; i < 20000; i++ {
			cases = append(cases, [2]int64{rng.Int63n(1<<62) - 1<<61 + rng.Int63n(1<<60), rng.Int63n(1<<62) - 1<<61})
		}
		for _, c := range cases {
			a, b := c[0], c[1]
			got, ok := fn(a, b)
			ba, bb := big.NewInt(a), big.NewInt(b)
			want := bigFn(ba, bb)
			fits := want.IsInt64()
			if ok != fits {
				t.Fatalf("%s(%d, %d): ok = %v, want %v (big = %s)", name, a, b, ok, fits, want)
			}
			if ok && got != want.Int64() {
				t.Fatalf("%s(%d, %d) = %d, want %s", name, a, b, got, want)
			}
		}
	}
	checkOp("add", addInt64Checked, func(a, b *big.Int) *big.Int { return new(big.Int).Add(a, b) })
	checkOp("sub", subInt64Checked, func(a, b *big.Int) *big.Int { return new(big.Int).Sub(a, b) })
	checkOp("mul", mulInt64Checked, func(a, b *big.Int) *big.Int { return new(big.Int).Mul(a, b) })
	// The spec's named case: MinInt64 * -1 overflows.
	if _, ok := mulInt64Checked(math.MinInt64, -1); ok {
		t.Fatalf("MinInt64 * -1: ok = true, want overflow")
	}
	if _, ok := mulInt64Checked(-1, math.MinInt64); ok {
		t.Fatalf("-1 * MinInt64: ok = true, want overflow")
	}

	db := openFixture(t)
	// Precedence and parentheses: 2 + 3 * 4 = 14, (2 + 3) * 4 = 20,
	// 10 - 4 - 3 = 3 (left associativity), 100 / 10 / 2 = 5.
	_, rows := exprQueryBothPaths(t, db,
		"SELECT 2 + 3 * 4, (2 + 3) * 4, 10 - 4 - 3, 100 / 10 / 2, 1 / 2 FROM logs LIMIT 1")
	if len(rows) != 1 {
		t.Fatalf("precedence: rows = %v", rows)
	}
	want := []any{int64(14), int64(20), int64(3), float64(5), float64(0.5)}
	for i, w := range want {
		if rows[0][i] != w {
			t.Fatalf("precedence col %d: %v (%T), want %v (%T)", i, rows[0][i], rows[0][i], w, w)
		}
	}
	// Division always yields DOUBLE, including 1 / 2 = 0.5 and
	// 4 / 2 = 2.0 (not int64 2).
	if _, ok := rows[0][3].(float64); !ok {
		t.Fatalf("100/10/2 type: %T, want float64", rows[0][3])
	}
	// Signed binds: a negative bind multiplies exactly.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT ts_ns * ? FROM logs WHERE row_order = 1", int64(-2))
	if len(rows) != 1 || rows[0][0] != int64(-2*1797076800000000001) {
		t.Fatalf("signed bind: rows = %v", rows)
	}
	// Mixed numeric types: int + double -> double; int * double.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT row_order + 0.5, row_order * 2.0, val_double + 1 FROM metrics WHERE name = 'payments.total'")
	if len(rows) != 1 || rows[0][0] != float64(2.5) || rows[0][1] != float64(4) || rows[0][2] != float64(43.5) {
		t.Fatalf("mixed types: rows = %v, want [[2.5 4.0 43.5]] (payments.total is row_order 2)", rows)
	}
	// Nullable operands: a missing duration propagates NULL through
	// the operator (before it applies - no division error).
	dir := exprRun(t,
		exprSpanLine("1797076800000000001", "svc", "SERVER", "op", "OK", "")+
			exprSpanLine("1797076800000000002", "svc", "SERVER", "op", "OK", "4000"))
	db2 := openJoinDB(t, dir, 0)
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT duration_ns / 1000000.0, duration_ns + 1 FROM spans ORDER BY row_order")
	if len(rows) != 2 || rows[0][0] != nil || rows[0][1] != nil {
		t.Fatalf("NULL propagation: rows = %v, want first row [nil nil]", rows)
	}
	if rows[1][0] != float64(0.004) || rows[1][1] != int64(4001) {
		t.Fatalf("NULL propagation row 2: %v", rows[1])
	}
	// NULL before the operator: NULL / 0 is NULL, not an error (the
	// non-NULL row would fail, so filter to the NULL row).
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT duration_ns / 0 FROM spans WHERE duration_ns IS NULL")
	if len(rows) != 1 || rows[0][0] != nil {
		t.Fatalf("NULL / 0: rows = %v, want [[nil]] (NULL before the operator)", rows)
	}
	// Both zero signs are division-by-zero errors.
	for _, z := range []float64{0, math.Copysign(0, -1)} {
		_, err := exprQueryErrBothPaths(t, db, "SELECT 1 / ? FROM logs LIMIT 1", z)
		if err == nil || !strings.Contains(err.Error(), "division by zero") {
			t.Fatalf("1 / %v: err = %v, want division by zero", z, err)
		}
	}
	// Integer zero divisor too.
	_, err := exprQueryErrBothPaths(t, db, "SELECT 1 / ? FROM logs LIMIT 1", int64(0))
	if err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("1 / 0 (int): err = %v, want division by zero", err)
	}
	// Overflow end to end: MaxInt64 + 1 fails the query on both
	// paths; the error names the expression, never operand values.
	dir = writeRun(t, map[string]string{"metric": aggMetricLine("1797076800000001000", "max", `"9223372036854775807"`, "")})
	db3 := openJoinDB(t, dir, 0)
	_, err = exprQueryErrBothPaths(t, db3, "SELECT val_int + 1 FROM metrics")
	if err == nil || !strings.Contains(err.Error(), "integer overflow") {
		t.Fatalf("MaxInt64 + 1: err = %v, want integer overflow", err)
	}
	if strings.Contains(err.Error(), "9223372036854775807") {
		t.Fatalf("overflow error echoes the operand value: %v", err)
	}
	// MinInt64 * -1 through a signed bind.
	dir = writeRun(t, map[string]string{"metric": aggMetricLine("1797076800000001000", "min", `"-9223372036854775808"`, "")})
	db4 := openJoinDB(t, dir, 0)
	_, err = exprQueryErrBothPaths(t, db4, "SELECT val_int * ? FROM metrics", int64(-1))
	if err == nil || !strings.Contains(err.Error(), "integer overflow") {
		t.Fatalf("MinInt64 * -1: err = %v, want integer overflow", err)
	}
	// Subtraction overflow: MinInt64 - 1.
	_, err = exprQueryErrBothPaths(t, db4, "SELECT val_int - 1 FROM metrics")
	if err == nil || !strings.Contains(err.Error(), "integer overflow") {
		t.Fatalf("MinInt64 - 1: err = %v, want integer overflow", err)
	}
	// No silent wrap: MaxInt64 + MaxInt64 fails rather than wrapping.
	_, err = exprQueryErrBothPaths(t, db3, "SELECT val_int + val_int FROM metrics")
	if err == nil || !strings.Contains(err.Error(), "integer overflow") {
		t.Fatalf("MaxInt64 + MaxInt64: err = %v, want integer overflow", err)
	}
	// Nonfinite result: 1e308 * 1e308 overflows to +Inf -> error, not
	// infinity.
	dir = writeRun(t, map[string]string{"metric": aggMetricLine("1797076800000001000", "huge", "1e308", "")})
	db5 := openJoinDB(t, dir, 0)
	_, err = exprQueryErrBothPaths(t, db5, "SELECT val_double * val_double FROM metrics")
	if err == nil || !strings.Contains(err.Error(), "nonfinite result") {
		t.Fatalf("1e308 * 1e308: err = %v, want nonfinite result", err)
	}
	// Nonfinite operand (white-box reachable through a bind the CLI
	// refuses): NaN and Inf binds are rejected at resolution.
	_, err = exprQueryErrBothPaths(t, db, "SELECT 1 + ? FROM logs LIMIT 1", math.NaN())
	if err == nil || !strings.Contains(err.Error(), "nonfinite operand") {
		t.Fatalf("NaN bind: err = %v, want nonfinite operand", err)
	}
	_, err = exprQueryErrBothPaths(t, db, "SELECT 1 + ? FROM logs LIMIT 1", math.Inf(1))
	if err == nil || !strings.Contains(err.Error(), "nonfinite operand") {
		t.Fatalf("+Inf bind: err = %v, want nonfinite operand", err)
	}
	// Guarded division: a global ratio over EMPTY input divides by
	// COUNT(*) = 0 without the guard and is filtered by
	// HAVING COUNT(*) > 0 with it.
	empty := exprRun(t, "")
	db6 := openJoinDB(t, empty, 0)
	_, err = exprQueryErrBothPaths(t, db6,
		"SELECT 100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*) FROM spans")
	if err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("unguarded global ratio: err = %v, want division by zero", err)
	}
	_, rows = exprQueryBothPaths(t, db6,
		"SELECT 100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*) FROM spans HAVING COUNT(*) > 0")
	if len(rows) != 0 {
		t.Fatalf("guarded global ratio: rows = %v, want none (HAVING filters the empty group before the projection)", rows)
	}
	// Metadata on empty results: the computed column keeps its type
	// when no row is emitted.
	st, err := db.Prepare("SELECT val_int + 1 FROM metrics WHERE name = 'nonexistent'")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	r2, err := st.Query()
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	cts, err := r2.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes: %v", err)
	}
	if len(cts) != 1 || cts[0].DatabaseTypeName() != "BIGINT" {
		t.Fatalf("empty-result metadata: %v, want BIGINT", cts)
	}
	r2.Close()
	st.Close()
	// Aggregate references only inside arithmetic in ORDER BY and
	// HAVING (absent from SELECT).
	_, rows = exprQueryBothPaths(t, db,
		`SELECT status FROM spans GROUP BY status
		 HAVING COUNT(*) + 1 > 1
		 ORDER BY COUNT(*) * 10 + MIN(duration_ns) DESC`)
	if len(rows) != 2 || rows[0][0] != "ERROR" {
		t.Fatalf("aggregate in HAVING/ORDER BY arithmetic: rows = %v, want ERROR first (10+4900 > 10+3000)", rows)
	}
	// ORDER BY an expression absent from SELECT, both paths (plain
	// and grouped).
	_, rows = exprQueryBothPaths(t, db,
		"SELECT status FROM spans ORDER BY duration_ns / 1000.0 DESC")
	if len(rows) != 2 || rows[0][0] != "ERROR" || rows[1][0] != "OK" {
		t.Fatalf("plain ORDER BY expression: rows = %v, want [ERROR OK] (4900 > 3000)", rows)
	}
	_, rows = exprQueryBothPaths(t, db,
		"SELECT status FROM spans GROUP BY status ORDER BY COUNT(*) + 1 DESC, status ASC")
	if len(rows) != 2 {
		t.Fatalf("grouped ORDER BY expression: rows = %v", rows)
	}
}

// TestExprRejections pins the rejected shapes of doc/21 features 1-2:
// the CASE shape contract, the arithmetic operand rules, and the
// positions where arithmetic stays unsupported (ON, GROUP BY,
// aggregate inputs, LIMIT, unary, DIV, remainder, bit operations).
func TestExprRejections(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		q    string
		want string
	}{
		// Conditional-count shape contract.
		{"SELECT COUNT(CASE status WHEN 'ERROR' THEN 1 END) FROM spans", "simple CASE"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 WHEN status = 'OK' THEN 1 END) FROM spans", "WHEN arms"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 2 END) FROM spans", "integer literal 1"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1.0 END) FROM spans", "integer literal 1"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 'x' END) FROM spans", "integer literal 1"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE 0 END) FROM spans", "COUNT counts zero too"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE 2 END) FROM spans", "only no ELSE or ELSE NULL"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE 'x' END) FROM spans", "only no ELSE or ELSE NULL"},
		{"SELECT COUNT(DISTINCT CASE WHEN status = 'ERROR' THEN 1 END) FROM spans", "DISTINCT"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END) OVER () FROM spans", "window functions"},
		{"SELECT CASE WHEN status = 'ERROR' THEN 1 END FROM spans", "CASE expressions"},
		{"SELECT COUNT(CASE WHEN COUNT(*) > 0 THEN 1 END) FROM spans", "functions or aggregates"},
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans WHERE COUNT(*) > 0", "functions or aggregates"},
		{"SELECT SUM(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans", "only a plain column or an attribute accessor"},
		// Arithmetic operand rules.
		{"SELECT service + 1 FROM spans", "arithmetic operand service is TEXT"},
		{"SELECT val_int + '1' FROM metrics", "arithmetic operand '1' is TEXT"},
		{"SELECT monotonic + 1 FROM metrics", "arithmetic operand monotonic is BOOL"},
		{"SELECT 1 + TRUE FROM logs", "arithmetic operand TRUE is BOOL"},
		{"SELECT 1 + NULL FROM logs", "untyped NULL literal"},
		{"SELECT attr('retry') + 1 FROM logs", "arithmetic operand"},
		{"SELECT 1 + ? FROM logs", ""}, // bind type is an execution error, pinned below
		// Positions where arithmetic stays unsupported.
		{"SELECT ts_ns + 1 FROM logs GROUP BY ts_ns + 1", "in GROUP BY"},
		{"SELECT SUM(ts_ns + 1) FROM logs", "only a plain column or an attribute accessor"},
		{"SELECT ts_ns FROM logs LIMIT 1 + 1", "LIMIT"},
		{"SELECT ts_ns FROM logs ORDER BY 1 + 1", ""}, // accepted: constant arithmetic order key? pinned below
		{"SELECT ts_ns DIV 2 FROM logs", "arithmetic operator DIV"},
		{"SELECT ts_ns % 2 FROM logs", "arithmetic operator %"},
		{"SELECT ts_ns & 2 FROM logs", "arithmetic operator &"},
		{"SELECT ts_ns | 2 FROM logs", "arithmetic operator |"},
		{"SELECT ts_ns << 2 FROM logs", "arithmetic operator <<"},
		{"SELECT -ts_ns FROM logs", "unary expressions"},
		{"SELECT ts_ns FROM logs WHERE -ts_ns > 5", "unary expressions"},
		// Ungrouped columns buried inside arithmetic.
		{"SELECT status + 1 FROM spans GROUP BY service", "must appear in GROUP BY"},
		{"SELECT service, COUNT(*) FROM spans GROUP BY service ORDER BY status + 1", "must appear in GROUP BY"},
		{"SELECT service FROM spans GROUP BY service HAVING status + 1 > 0", "must appear in GROUP BY"},
		// Aggregates in WHERE stay rejected even inside arithmetic.
		{"SELECT ts_ns FROM logs WHERE COUNT(*) + 1 > 2", "functions or aggregates"},
		// Nested aggregates.
		{"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END) + SUM(COUNT(*)) FROM spans", "nested aggregates"},
	}
	for _, tc := range cases {
		directErr, preparedErr := exprQueryErrBothPaths(t, db, tc.q)
		if tc.want == "" {
			continue // pinned separately below
		}
		if directErr == nil {
			t.Errorf("Query(%q): expected error containing %q, got nil", tc.q, tc.want)
			continue
		}
		if !strings.Contains(directErr.Error(), tc.want) {
			t.Errorf("Query(%q): err = %q, want substring %q", tc.q, directErr, tc.want)
		}
		if preparedErr == nil || !strings.Contains(preparedErr.Error(), tc.want) {
			t.Errorf("prepared Query(%q): err = %v, want substring %q", tc.q, preparedErr, tc.want)
		}
	}
	// A non-numeric bind in arithmetic is an execution error naming
	// the ordinal and the type, never the value.
	_, err := exprQueryErrBothPaths(t, db, "SELECT 1 + ? FROM logs LIMIT 1", "abc")
	if err == nil || !strings.Contains(err.Error(), "arithmetic placeholder v1 has type string") {
		t.Fatalf("string bind: err = %v", err)
	}
	if strings.Contains(err.Error(), "abc") {
		t.Fatalf("bind error echoes the value: %v", err)
	}
	_, err = exprQueryErrBothPaths(t, db, "SELECT 1 + ? FROM logs LIMIT 1", nil)
	if err == nil || !strings.Contains(err.Error(), "arithmetic placeholder v1 is NULL") {
		t.Fatalf("nil bind: err = %v", err)
	}
	_, err = exprQueryErrBothPaths(t, db, "SELECT 1 + ? FROM logs LIMIT 1", true)
	if err == nil || !strings.Contains(err.Error(), "arithmetic placeholder v1 has type bool") {
		t.Fatalf("bool bind: err = %v", err)
	}
	// ORDER BY constant arithmetic is accepted on the plain path (a
	// stable no-op sort over a constant key), like grouped constants.
	_, rows := exprQueryBothPaths(t, db, "SELECT status FROM spans ORDER BY 1 + 1")
	if len(rows) != 2 {
		t.Fatalf("ORDER BY 1 + 1: rows = %v, want 2 (stable order)", rows)
	}
	// Arithmetic in ON stays rejected (bindOn requires column
	// equalities).
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		joinSpanLine("1797076800000000001", "T1", "S1", "", "op", "OK", "100"))
	db2 := openJoinDB(t, dir, 0)
	_, err = exprQueryErrBothPaths(t, db2,
		"SELECT l.sev FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id AND s.duration_ns + 1 > 0")
	if err == nil || !strings.Contains(err.Error(), "ON") {
		t.Fatalf("arithmetic in ON: err = %v, want an ON rejection", err)
	}
}

// TestExprBindResolution pins doc/21 sketch 2's execution rules:
// variable operand types resolve bottom up after normalizeArgs,
// invalid binds are rejected before the scan opens even with no
// output, and concurrent executions of one prepared statement see
// their own result types (the card-35 R4 mechanism applied to
// computed columns).
func TestExprBindResolution(t *testing.T) {
	// Invalid binds are rejected before the scan opens, even with no
	// output: an empty table, a LIMIT 0 and a short-circuited WHERE
	// all still fail at execute entry.
	empty := exprRun(t, "")
	db := openJoinDB(t, empty, 0)
	for _, q := range []string{
		"SELECT 1 + ? FROM spans",
		"SELECT 1 + ? FROM spans LIMIT 0",
		"SELECT row_order FROM spans WHERE FALSE AND 1 + ? > 0",
	} {
		_, err := exprQueryErrBothPaths(t, db, q, "not-a-number")
		if err == nil || !strings.Contains(err.Error(), "arithmetic placeholder v1 has type string") {
			t.Fatalf("%q with a string bind: err = %v, want rejection before the scan", q, err)
		}
	}
	// A nil bind likewise, even on the empty table.
	_, err := exprQueryErrBothPaths(t, db, "SELECT 1 + ? FROM spans", nil)
	if err == nil || !strings.Contains(err.Error(), "arithmetic placeholder v1 is NULL") {
		t.Fatalf("nil bind on empty table: err = %v", err)
	}
	// Bottom-up resolution: ? + 1 with an int bind is BIGINT, with a
	// double bind DOUBLE; ? / 2 is always DOUBLE; 1.5 + ? is always
	// DOUBLE.
	db2 := openFixture(t)
	st, err := db2.Prepare("SELECT ? + 1 FROM metrics WHERE name = 'orders'")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	typeOf := func(args ...any) string {
		t.Helper()
		rows, err := st.Query(args...)
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer rows.Close()
		cts, err := rows.ColumnTypes()
		if err != nil {
			t.Fatalf("ColumnTypes: %v", err)
		}
		return cts[0].DatabaseTypeName()
	}
	if got := typeOf(int64(5)); got != "BIGINT" {
		t.Fatalf("int bind type: %q, want BIGINT", got)
	}
	if got := typeOf(float64(5)); got != "DOUBLE" {
		t.Fatalf("double bind type: %q, want DOUBLE", got)
	}
	// Concurrent executions of the SAME prepared statement with --int
	// and --double equivalents see their own result types and values.
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			rows, err := st.Query(int64(5))
			if err != nil {
				errs <- fmt.Sprintf("int exec: %v", err)
				return
			}
			defer rows.Close()
			cts, _ := rows.ColumnTypes()
			if cts[0].DatabaseTypeName() != "BIGINT" {
				errs <- fmt.Sprintf("int exec type %q", cts[0].DatabaseTypeName())
			}
			for rows.Next() {
				var v any
				if err := rows.Scan(&v); err != nil {
					errs <- fmt.Sprintf("int scan: %v", err)
				}
				if v != int64(6) {
					errs <- fmt.Sprintf("int exec value %v", v)
				}
			}
			if err := rows.Err(); err != nil {
				errs <- fmt.Sprintf("int rows.Err: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			rows, err := st.Query(float64(0.5))
			if err != nil {
				errs <- fmt.Sprintf("double exec: %v", err)
				return
			}
			defer rows.Close()
			cts, _ := rows.ColumnTypes()
			if cts[0].DatabaseTypeName() != "DOUBLE" {
				errs <- fmt.Sprintf("double exec type %q", cts[0].DatabaseTypeName())
			}
			for rows.Next() {
				var v any
				if err := rows.Scan(&v); err != nil {
					errs <- fmt.Sprintf("double scan: %v", err)
				}
				if v != float64(1.5) {
					errs <- fmt.Sprintf("double exec value %v", v)
				}
			}
			if err := rows.Err(); err != nil {
				errs <- fmt.Sprintf("double rows.Err: %v", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("concurrent execution: %s", e)
	}
	// Bound values stay out of labels: the label carries ? only.
	p, err := planQuery("SELECT ? + 1 FROM metrics WHERE name = 'orders'")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if p.columns[0] != "(? + 1)" {
		t.Fatalf("label = %q, want ( ? + 1 ) with the placeholder hidden", p.columns[0])
	}
	// Fixed trees keep their Prepare-time type next to specialized
	// ones.
	p, err = planQuery("SELECT val_int + 1, val_int / 2, ? * 2 FROM metrics WHERE name = 'orders'")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if p.proj[0].def.dbType != "BIGINT" || p.proj[1].def.dbType != "DOUBLE" || p.proj[2].def.dbType != "" {
		t.Fatalf("Prepare-time defs: %q %q %q", p.proj[0].def.dbType, p.proj[1].def.dbType, p.proj[2].def.dbType)
	}
}

// TestExprOrderByExpression pins ORDER BY expressions absent from
// SELECT on both paths, with stable ties and NULL order preserved.
func TestExprOrderByExpression(t *testing.T) {
	db := openFixture(t)
	// Plain path: order by an expression not in SELECT; ties keep
	// capture order (stable sort).
	_, rows := exprQueryBothPaths(t, db,
		"SELECT row_order FROM logs ORDER BY sev_num / 10 ASC, row_order DESC")
	if len(rows) != 3 {
		t.Fatalf("plain order expression: rows = %v", rows)
	}
	// sev_num 17,9,17 -> 1.7, 0.9, 1.7: row 2 first (0.9), then the
	// 1.7 tie broken by row_order DESC: 3, 1.
	if rows[0][0] != int64(2) || rows[1][0] != int64(3) || rows[2][0] != int64(1) {
		t.Fatalf("stable ties: rows = %v, want [2 3 1]", rows)
	}
	// NULL order: a NULL computed key sorts last on ASC (the existing
	// total order), first on DESC.
	dir := exprRun(t,
		exprSpanLine("1797076800000000001", "svc", "SERVER", "op", "OK", "")+
			exprSpanLine("1797076800000000002", "svc", "SERVER", "op", "OK", "3000")+
			exprSpanLine("1797076800000000003", "svc", "SERVER", "op", "OK", "1000"))
	db2 := openJoinDB(t, dir, 0)
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT row_order FROM spans ORDER BY duration_ns / 1000.0 ASC")
	if len(rows) != 3 || rows[0][0] != int64(3) || rows[1][0] != int64(2) || rows[2][0] != int64(1) {
		t.Fatalf("NULL last on ASC: rows = %v, want [3 2 1]", rows)
	}
	_, rows = exprQueryBothPaths(t, db2,
		"SELECT row_order FROM spans ORDER BY duration_ns / 1000.0 DESC")
	if len(rows) != 3 || rows[0][0] != int64(1) || rows[1][0] != int64(2) || rows[2][0] != int64(3) {
		t.Fatalf("NULL first on DESC: rows = %v, want [1 2 3]", rows)
	}
	// Grouped path: order by an arithmetic expression over
	// aggregates, absent from SELECT.
	_, rows = exprQueryBothPaths(t, db,
		`SELECT status FROM spans GROUP BY status
		 ORDER BY COUNT(*) * 100 + MIN(duration_ns) DESC`)
	if len(rows) != 2 || rows[0][0] != "ERROR" {
		t.Fatalf("grouped order expression: rows = %v, want ERROR first (1*100+4900 > 1*100+3000)", rows)
	}
}

// TestExprShortCircuit pins that AND/OR short-circuiting is preserved
// with arithmetic: unreached divisions never evaluate, while reached
// ones fail.
func TestExprShortCircuit(t *testing.T) {
	db := openFixture(t)
	// FALSE AND (division by zero) - the right side is never
	// evaluated.
	_, rows := exprQueryBothPaths(t, db,
		"SELECT row_order FROM logs WHERE FALSE AND 1 / (row_order - row_order) > 0")
	if len(rows) != 0 {
		t.Fatalf("FALSE AND div-zero: rows = %v, want none without error", rows)
	}
	// TRUE OR (division by zero) - same.
	_, rows = exprQueryBothPaths(t, db,
		"SELECT row_order FROM logs WHERE TRUE OR 1 / (row_order - row_order) > 0")
	if len(rows) != 3 {
		t.Fatalf("TRUE OR div-zero: rows = %v, want all 3 without error", rows)
	}
	// The reached path still fails.
	_, err := exprQueryErrBothPaths(t, db,
		"SELECT row_order FROM logs WHERE TRUE AND 1 / (row_order - row_order) > 0")
	if err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("TRUE AND div-zero: err = %v, want division by zero", err)
	}
	// HAVING applies before the grouped output expressions: a group
	// filtered by HAVING never evaluates its projection.
	dir := exprRun(t,
		exprSpanLine("1797076800000000001", "a", "SERVER", "op", "OK", "100")+
			exprSpanLine("1797076800000000002", "b", "SERVER", "op", "OK", "100")+
			exprSpanLine("1797076800000000003", "b", "SERVER", "op", "OK", "100"))
	db2 := openJoinDB(t, dir, 0)
	_, rows = exprQueryBothPaths(t, db2,
		`SELECT service, COUNT(*) / (COUNT(*) - 1) FROM spans
		 GROUP BY service HAVING COUNT(*) > 1`)
	if len(rows) != 1 || rows[0][0] != "b" || rows[0][1] != float64(2) {
		t.Fatalf("HAVING before projection: rows = %v, want [[b 2.0]] (group a filtered before its 1/0 projection)", rows)
	}
}

// TestExprIntegration pins doc/21 acceptance item 5: direct,
// prepared, concurrent and race-safe execution, budget exhaustion,
// cancellation, and no extra retained rows per candidate.
func TestExprIntegration(t *testing.T) {
	dir := exprRun(t, func() string {
		var b strings.Builder
		for i := 0; i < 100; i++ {
			svc := fmt.Sprintf("svc%d", i%3)
			st := "OK"
			if i%4 == 0 {
				st = "ERROR"
			}
			b.WriteString(exprSpanLine(fmt.Sprintf("1797076800000000%03d", i+1), svc, "SERVER", "op", st, fmt.Sprintf("%d", 1000+i)))
		}
		return b.String()
	}())
	db := openJoinDB(t, dir, 0)
	q := `SELECT service, COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END),
	             100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*)
	      FROM spans GROUP BY service ORDER BY service`
	// Direct and prepared agree (exprQueryBothPaths) and the values
	// are right: 100 rows over 3 services; errors at i%4==0.
	_, rows := exprQueryBothPaths(t, db, q)
	if len(rows) != 3 {
		t.Fatalf("integration: rows = %v, want 3 groups", rows)
	}
	var total, errs int64
	for _, r := range rows {
		total += r[1].(int64)
		errs += r[2].(int64)
	}
	if total != 100 || errs != 25 {
		t.Fatalf("integration totals: %d rows %d errors, want 100/25", total, errs)
	}
	// Concurrent prepared executions under -race.
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := st.Query()
			if err != nil {
				t.Errorf("concurrent Query: %v", err)
				return
			}
			defer rows.Close()
			n := 0
			for rows.Next() {
				n++
			}
			if err := rows.Err(); err != nil {
				t.Errorf("concurrent Rows.Err: %v", err)
			}
			if n != 3 {
				t.Errorf("concurrent rows: %d, want 3", n)
			}
		}()
	}
	wg.Wait()
	// Budget exhaustion: a tiny group budget fails with
	// errors.Is-compatible ErrGroupBudget through Rows.Err.
	dbTiny := aggOpenDB(t, dir, 0, 1)
	_, err = exprQueryErrBothPaths(t, dbTiny, q)
	if !errors.Is(err, ErrGroupBudget) {
		t.Fatalf("tiny group budget: err = %v, want ErrGroupBudget", err)
	}
	// The extra conditional-count state is charged under the existing
	// group budget: one more accState per group, nothing per
	// candidate. White-box over the accounted bytes.
	countQuery := `SELECT service, COUNT(*) FROM spans GROUP BY service`
	whenQuery := `SELECT service, COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans GROUP BY service`
	r1, n1 := aggExecWhiteBox(t, dir, 0, 0, countQuery)
	r2, n2 := aggExecWhiteBox(t, dir, 0, 0, whenQuery)
	if n1 != 3 || n2 != 3 {
		t.Fatalf("white-box rows: %d/%d, want 3 groups each", n1, n2)
	}
	used1 := r1.gstate.budget.used
	used2 := r2.gstate.budget.used
	// 3 groups, one extra accState each (groupAccAllowanceBytes).
	if used2-used1 != 3*groupAccAllowanceBytes {
		t.Fatalf("budget delta: %d, want %d (one extra state per group, nothing per candidate)",
			used2-used1, 3*groupAccAllowanceBytes)
	}
	// The retained-row counter counts groups, not candidates: 100
	// candidates scanned, 3 groups retained.
	if r2.gstate.budget.rows != 3 {
		t.Fatalf("retained rows: %d, want 3 (groups, not the 100 candidates)", r2.gstate.budget.rows)
	}
	// Cancellation mid-accumulation stops the query with the context
	// error.
	dbCtx := openJoinDB(t, dir, 0)
	ctx, cancel := context.WithCancel(context.Background())
	old := testScanHook
	testScanHook = func(scanned int64) {
		if scanned == 10 {
			cancel()
		}
	}
	defer func() { testScanHook = old }()
	rows2, err := dbCtx.QueryContext(ctx, q)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	for rows2.Next() {
	}
	cerr := rows2.Err()
	rows2.Close()
	if !errors.Is(cerr, context.Canceled) {
		t.Fatalf("cancellation: err = %v, want context.Canceled", cerr)
	}
}
