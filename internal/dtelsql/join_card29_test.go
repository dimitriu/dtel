package dtelsql

import (
	"database/sql"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// Card 29 (direction chain step 4, second half; doc/13-join-proposal.md
// delivery step 4): independent JOIN checks and documentation tests -
// the test-only nested-loop oracle over plain fixture values
// (independent of production key construction) compared against the
// production join on randomized small inputs, the acceptance edge
// list, the LEAD-A4 duplicate-label metadata test, the motivating
// examples' column metadata and Rows.Err, and repeated/concurrent
// prepared-statement use. Measurements live in join_bench_test.go.

// ---------------------------------------------------------------------------
// The nested-loop oracle (independent of production key construction)
// ---------------------------------------------------------------------------

// oracleLog and oracleSpan are plain value rows for the test-only
// oracle. Pointer fields model SQL NULL (absent field); the oracle
// compares them directly - no hashing, no struct keys, no production
// code path - so a production key-construction bug cannot hide behind
// a shared implementation.
type oracleLog struct {
	traceID *string
	spanID  *string
	sev     *string
}

type oracleSpan struct {
	traceID  *string
	spanID   *string
	parentID *string
	name     *string
	status   *string
}

// oracleStr returns a string pointer for the generator.
func oracleStr(s string) *string { return &s }

// oracleVal maps a pointer field to its driver value (nil -> NULL).
func oracleVal(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// oracleKeyEq reports the ON equality of two key components under the
// doc/13 TEXT rules: exact string equality, and any NULL component
// means no match (including NULL against NULL).
func oracleKeyEq(a, b *string) bool {
	return a != nil && b != nil && *a == *b
}

// oracleWhere evaluates the small set of WHERE shapes the oracle
// scenarios use, as a two-valued restatement over plain values
// (decision 8 semantics: a NULL operand makes a comparison false;
// IS NULL tests for NULL). right is nil for a NULL-extended pair.
func oracleWhere(shape string, l oracleLog, right *oracleSpan, rightOrder int64) bool {
	switch shape {
	case "":
		return true
	case "s.row_order IS NULL":
		return right == nil
	case "s.status = 'ERROR'":
		return right != nil && right.status != nil && *right.status == "ERROR"
	case "l.sev = 'ERROR'":
		return l.sev != nil && *l.sev == "ERROR"
	default:
		panic("oracleWhere: unknown shape " + shape)
	}
}

// oracleLogsSpans computes the expected rows of
//
//	SELECT l.row_order, l.sev, s.row_order, s.name
//	FROM logs l <LEFT?> JOIN spans s
//	  ON l.trace_id = s.trace_id AND l.span_id = s.span_id
//	[WHERE <shape>]
//
// by nested loop: left capture order, then right capture order per
// key; every duplicate match retained; LEFT emits exactly one
// NULL-extended pair per unmatched left record; a matched pair
// rejected by WHERE never earns a synthetic unmatched replacement.
func oracleLogsSpans(logs []oracleLog, spans []oracleSpan, leftOuter bool, where string) [][]any {
	var out [][]any
	for li, l := range logs {
		matched := false
		for si, s := range spans {
			if !oracleKeyEq(l.traceID, s.traceID) || !oracleKeyEq(l.spanID, s.spanID) {
				continue
			}
			matched = true
			if oracleWhere(where, l, &s, int64(si+1)) {
				out = append(out, []any{int64(li + 1), oracleVal(l.sev), int64(si + 1), oracleVal(s.name)})
			}
		}
		if !matched && leftOuter {
			if oracleWhere(where, l, nil, 0) {
				out = append(out, []any{int64(li + 1), oracleVal(l.sev), nil, nil})
			}
		}
	}
	return out
}

// oracleSelfJoin computes the expected rows of
//
//	SELECT c.row_order, c.name, p.row_order, p.name
//	FROM spans c <LEFT?> JOIN spans p
//	  ON c.trace_id = p.trace_id AND c.parent_id = p.span_id
//	[WHERE <shape>]
//
// by nested loop over the plain span values.
func oracleSelfJoin(spans []oracleSpan, leftOuter bool, where string) [][]any {
	var out [][]any
	for ci, c := range spans {
		matched := false
		for pi, p := range spans {
			if !oracleKeyEq(c.traceID, p.traceID) || !oracleKeyEq(c.parentID, p.spanID) {
				continue
			}
			matched = true
			cl := oracleLog{traceID: c.traceID, spanID: c.spanID}
			if oracleWhere(where, cl, &p, int64(pi+1)) {
				out = append(out, []any{int64(ci + 1), oracleVal(c.name), int64(pi + 1), oracleVal(p.name)})
			}
		}
		if !matched && leftOuter {
			cl := oracleLog{traceID: c.traceID, spanID: c.spanID}
			if oracleWhere(where, cl, nil, 0) {
				out = append(out, []any{int64(ci + 1), oracleVal(c.name), nil, nil})
			}
		}
	}
	return out
}

// oracleWriteRun renders the plain oracle rows as NDJSON and writes a
// scratch sealed run.
func oracleWriteRun(t *testing.T, logs []oracleLog, spans []oracleSpan) string {
	t.Helper()
	var lb, sb strings.Builder
	for i, l := range logs {
		lb.WriteString(oracleLogLine(i, l))
	}
	for i, s := range spans {
		sb.WriteString(oracleSpanLine(i, s))
	}
	return joinRun(t, lb.String(), sb.String())
}

// oracleLogLine renders one oracle log row as NDJSON, preserving the
// absent-vs-present distinction of each pointer field.
func oracleLogLine(i int, l oracleLog) string {
	fields := []string{`"v":1`, `"signal":"log"`, fmt.Sprintf(`"ts":"17970768000000%04d"`, i+1), `"res":{}`, `"attr":{}`}
	if l.sev != nil {
		fields = append(fields, fmt.Sprintf(`"sev":%q`, *l.sev))
	}
	if l.traceID != nil {
		fields = append(fields, fmt.Sprintf(`"trace_id":%q`, *l.traceID))
	}
	if l.spanID != nil {
		fields = append(fields, fmt.Sprintf(`"span_id":%q`, *l.spanID))
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// oracleSpanLine renders one oracle span row as NDJSON.
func oracleSpanLine(i int, s oracleSpan) string {
	fields := []string{`"v":1`, `"signal":"span"`, fmt.Sprintf(`"ts":"17970768000001%04d"`, i+1), `"res":{}`, `"attr":{}`}
	if s.traceID != nil {
		fields = append(fields, fmt.Sprintf(`"trace_id":%q`, *s.traceID))
	}
	if s.spanID != nil {
		fields = append(fields, fmt.Sprintf(`"span_id":%q`, *s.spanID))
	}
	if s.parentID != nil {
		fields = append(fields, fmt.Sprintf(`"parent_id":%q`, *s.parentID))
	}
	if s.name != nil {
		fields = append(fields, fmt.Sprintf(`"name":%q`, *s.name))
	}
	if s.status != nil {
		fields = append(fields, fmt.Sprintf(`"status":%q`, *s.status))
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// TestJoinOracleNestedLoop compares the production join against the
// test-only nested-loop oracle on randomized small inputs: duplicate
// keys on both sides, identical span IDs in different traces, missing
// IDs, empty signals - across a matrix of join types and WHERE shapes,
// on both query paths. All randomness uses a fixed seed.
func TestJoinOracleNestedLoop(t *testing.T) {
	rnd := rand.New(rand.NewSource(20261229))
	traces := []string{"T1", "T2"}
	spanIDs := []string{"S1", "S2"}
	sevs := []string{"ERROR", "INFO", "WARN"}
	names := []string{"a", "b", "c"}
	statuses := []string{"OK", "ERROR"}
	// maybeStr returns a present value with probability p, drawn from
	// pool - small pools make duplicate keys and cross-trace identical
	// span IDs frequent.
	maybeStr := func(p float64, pool []string) *string {
		if rnd.Float64() >= p {
			return nil
		}
		return oracleStr(pool[rnd.Intn(len(pool))])
	}
	shapes := []struct {
		leftOuter bool
		where     string
		sql       string
	}{
		{false, "", "SELECT l.row_order, l.sev, s.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"},
		{true, "", "SELECT l.row_order, l.sev, s.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"},
		{true, "s.row_order IS NULL", "SELECT l.row_order, l.sev, s.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.row_order IS NULL"},
		{true, "s.status = 'ERROR'", "SELECT l.row_order, l.sev, s.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.status = 'ERROR'"},
		{false, "l.sev = 'ERROR'", "SELECT l.row_order, l.sev, s.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.sev = 'ERROR'"},
		// Reversed ON operands must not change the result.
		{true, "", "SELECT l.row_order, l.sev, s.row_order, s.name FROM logs l LEFT JOIN spans s ON s.span_id = l.span_id AND s.trace_id = l.trace_id"},
	}
	for scenario := 0; scenario < 120; scenario++ {
		nLogs := rnd.Intn(6)  // 0..5: empty left sometimes
		nSpans := rnd.Intn(6) // 0..5: empty right sometimes
		logs := make([]oracleLog, nLogs)
		for i := range logs {
			logs[i] = oracleLog{
				traceID: maybeStr(0.8, traces),
				spanID:  maybeStr(0.8, spanIDs),
				sev:     maybeStr(0.75, sevs),
			}
		}
		spans := make([]oracleSpan, nSpans)
		for i := range spans {
			spans[i] = oracleSpan{
				traceID: maybeStr(0.9, traces),
				spanID:  maybeStr(0.9, spanIDs),
				name:    maybeStr(0.8, names),
				status:  maybeStr(0.8, statuses),
			}
		}
		dir := oracleWriteRun(t, logs, spans)
		db := openJoinDB(t, dir, 0)
		for _, sh := range shapes {
			want := oracleLogsSpans(logs, spans, sh.leftOuter, sh.where)
			got := joinQueryBothPaths(t, db, sh.sql)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("scenario %d shape %q:\n logs=%v\n spans=%v\n got  %v\n want %v",
					scenario, sh.sql, logs, spans, got, want)
			}
		}
		db.Close()
	}
}

// TestJoinOracleSelfJoin compares the production spans self-join
// (parent lookup) against the nested-loop oracle on randomized small
// inputs, including roots (no parent), missing parents, duplicate keys
// and empty signals.
func TestJoinOracleSelfJoin(t *testing.T) {
	rnd := rand.New(rand.NewSource(20261230))
	traces := []string{"T1", "T2"}
	spanIDs := []string{"S1", "S2", "S3"}
	names := []string{"a", "b", "c"}
	maybeStr := func(p float64, pool []string) *string {
		if rnd.Float64() >= p {
			return nil
		}
		return oracleStr(pool[rnd.Intn(len(pool))])
	}
	shapes := []struct {
		leftOuter bool
		where     string
		sql       string
	}{
		{false, "", "SELECT c.row_order, c.name, p.row_order, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id"},
		{true, "", "SELECT c.row_order, c.name, p.row_order, p.name FROM spans c LEFT JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id"},
		{true, "s.row_order IS NULL", "SELECT c.row_order, c.name, p.row_order, p.name FROM spans c LEFT JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id WHERE p.row_order IS NULL"},
		{true, "", "SELECT c.row_order, c.name, p.row_order, p.name FROM spans c LEFT JOIN spans p ON p.span_id = c.parent_id AND p.trace_id = c.trace_id"},
	}
	for scenario := 0; scenario < 120; scenario++ {
		n := rnd.Intn(7) // 0..6 spans: empty signal sometimes
		spans := make([]oracleSpan, n)
		for i := range spans {
			spans[i] = oracleSpan{
				traceID:  maybeStr(0.9, traces),
				spanID:   maybeStr(0.9, spanIDs),
				parentID: maybeStr(0.6, spanIDs),
				name:     maybeStr(0.8, names),
			}
		}
		dir := oracleWriteRun(t, nil, spans)
		db := openJoinDB(t, dir, 0)
		for _, sh := range shapes {
			// The oracle's WHERE shapes are named over the right
			// side; p.row_order IS NULL in the SQL maps to the same
			// nil-right test as the oracle's s.row_order IS NULL.
			want := oracleSelfJoin(spans, sh.leftOuter, sh.where)
			got := joinQueryBothPaths(t, db, sh.sql)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("self-join scenario %d shape %q:\n spans=%v\n got  %v\n want %v",
					scenario, sh.sql, spans, got, want)
			}
		}
		db.Close()
	}
}

// ---------------------------------------------------------------------------
// Acceptance edge list: dedicated deterministic cases
// ---------------------------------------------------------------------------

// TestJoinEdgeCases pins the acceptance edge list items that
// randomized scenarios could miss deterministically: identical span
// IDs in different traces (trace scope), a right match filtered out
// by WHERE (no synthetic replacement), aliases hiding table names,
// and reversed ON operands agreeing with the normal orientation.
func TestJoinEdgeCases(t *testing.T) {
	// Identical span IDs in different traces: the composite key must
	// scope the match to the trace - a span-ID-only map would
	// misattribute.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T2", "S1", "")+
			joinLogLine("1797076800000000003", "WARN", "T3", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "in-T1", "OK", "10")+
			joinSpanLine("1797076800000000012", "T2", "S1", "", "in-T2", "OK", "20"))
	db := openJoinDB(t, dir, 0)
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	want := [][]any{{int64(1), "in-T1"}, {int64(2), "in-T2"}, {int64(3), nil}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("trace scope: rows = %v, want %v", rows, want)
	}
	// A right match filtered out by WHERE never earns a synthetic
	// unmatched replacement: the only pair is (log 1, span OK), the
	// WHERE rejects it, and no NULL-extended row appears.
	dir2 := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10"))
	db2 := openJoinDB(t, dir2, 0)
	rows = joinQueryBothPaths(t, db2,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.status = 'ERROR'")
	if len(rows) != 0 {
		t.Errorf("filtered match: rows = %v, want none (no synthetic replacement)", rows)
	}
	// ...while the same log with no partner at all DOES NULL-extend
	// under the same WHERE shape that tests for NULL.
	rows = joinQueryBothPaths(t, db2,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.row_order IS NULL")
	if len(rows) != 0 {
		t.Errorf("matched log under IS NULL: rows = %v, want none (it has a partner)", rows)
	}
	// Aliases hide the table names: the table-qualified reference is
	// rejected, the alias qualifier works.
	bindAssertUnsupportedBothPaths(t, db,
		"SELECT logs.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"qualified column name")
	bindAssertUnsupportedBothPaths(t, db,
		"SELECT spans.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"qualified column name")
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 2 {
		t.Errorf("alias-qualified join: rows = %v, want 2", rows)
	}
	// Reversed ON operands and conjunct order agree with the normal
	// orientation, exactly.
	normal := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	reversed := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON s.span_id = l.span_id AND s.trace_id = l.trace_id")
	grouped := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON (l.span_id = s.span_id) AND (l.trace_id = s.trace_id)")
	if !reflect.DeepEqual(normal, reversed) || !reflect.DeepEqual(normal, grouped) {
		t.Errorf("orientation mismatch:\n normal   %v\n reversed %v\n grouped  %v", normal, reversed, grouped)
	}
}

// ---------------------------------------------------------------------------
// LEAD-A4: SELECT * duplicate labels and ordinal metadata
// ---------------------------------------------------------------------------

// TestJoinSelectStarDuplicateLabels pins the LEAD-A4 acceptance test:
// the 29-column logs LEFT JOIN spans SELECT * result has label
// row_order at one-based positions 2 and 15; on fixture log 2 they
// scan as 2 and NULL respectively, and only the latter is nullable in
// ColumnTypes; an unqualified row_order in the query remains ambiguous
// even though duplicate output labels are legal.
func TestJoinSelectStarDuplicateLabels(t *testing.T) {
	db := openFixture(t)
	q := "SELECT * FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	if len(cols) != 29 {
		t.Fatalf("SELECT * join has %d columns, want 29 (13 logs + 16 spans)", len(cols))
	}
	// One-based positions 2 and 15 both carry the label row_order
	// (0-based indexes 1 and 14); ts_ns at 3 and 16.
	if cols[1] != "row_order" || cols[14] != "row_order" {
		t.Errorf("row_order labels at positions 2/15 = %q/%q", cols[1], cols[14])
	}
	if cols[2] != "ts_ns" || cols[15] != "ts_ns" {
		t.Errorf("ts_ns labels at positions 3/16 = %q/%q", cols[2], cols[15])
	}
	// ColumnTypes: only the RIGHT row_order (position 15) is nullable
	// - the LEFT join marks every right output nullable on the copied
	// metadata; the left row_order keeps the schema's non-nullable.
	types, err := rows.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes: %v", err)
	}
	nullableAt := func(i int) bool {
		n, ok := types[i].Nullable()
		return ok && n
	}
	if nullableAt(1) {
		t.Errorf("position 2 (l.row_order) nullable = true, want false")
	}
	if !nullableAt(14) {
		t.Errorf("position 15 (s.row_order) nullable = false, want true (LEFT right-side marking)")
	}
	if types[1].DatabaseTypeName() != "BIGINT" || types[14].DatabaseTypeName() != "BIGINT" {
		t.Errorf("row_order types = %q/%q, want BIGINT/BIGINT", types[1].DatabaseTypeName(), types[14].DatabaseTypeName())
	}
	// Scan every row by ORDINAL (duplicate labels are legal; clients
	// scan by position). Fixture log 2 is unmatched: its row scans
	// position 2 as 2 and position 15 as NULL.
	var log2 []any
	n := 0
	for rows.Next() {
		vals := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		n++
		if vals[1] == int64(2) {
			log2 = vals
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	if n != 3 {
		t.Fatalf("SELECT * LEFT join: %d rows, want 3", n)
	}
	if log2 == nil {
		t.Fatal("no row with l.row_order = 2 found")
	}
	if log2[1] != int64(2) {
		t.Errorf("log 2 position 2 = %v, want 2", log2[1])
	}
	if log2[14] != nil {
		t.Errorf("log 2 position 15 = %v, want NULL (unmatched right side)", log2[14])
	}
	// The unqualified reference remains ambiguous in the query, even
	// though the duplicate output labels are legal.
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"ambiguous")
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY row_order",
		"ambiguous")
}

// ---------------------------------------------------------------------------
// Motivating examples: metadata, Rows.Err, NULL scanning
// ---------------------------------------------------------------------------

// TestJoinMotivatingExamplesMetadata asserts the column metadata and
// Rows.Err of the proposal's first motivating example and scans the
// NULL-extended right side into sql.NullString / sql.NullInt64 (the
// doc/13 caller guidance), on both paths.
func TestJoinMotivatingExamplesMetadata(t *testing.T) {
	db := openFixture(t)
	q := "SELECT l.row_order, l.sev, s.name, s.status, s.duration_ns FROM logs AS l LEFT JOIN spans AS s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order"
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			var rows *sql.Rows
			var err error
			if path == "direct" {
				rows, err = db.Query(q)
			} else {
				var st *sql.Stmt
				st, err = db.Prepare(q)
				if err == nil {
					defer st.Close()
					rows, err = st.Query()
				}
			}
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			defer rows.Close()
			cols, err := rows.Columns()
			if err != nil {
				t.Fatalf("Columns: %v", err)
			}
			wantCols := []string{"row_order", "sev", "name", "status", "duration_ns"}
			if !reflect.DeepEqual(cols, wantCols) {
				t.Errorf("Columns = %v, want %v", cols, wantCols)
			}
			types, err := rows.ColumnTypes()
			if err != nil {
				t.Fatalf("ColumnTypes: %v", err)
			}
			// l.row_order is non-nullable; the LEFT right side
			// (name, status, duration_ns) is nullable on the copied
			// metadata even though spans.name/status are formally
			// non-nullable columns.
			if n, ok := types[0].Nullable(); !ok || n {
				t.Errorf("l.row_order nullable = %v/%v, want false/true-ok", n, ok)
			}
			for _, i := range []int{2, 3, 4} {
				if n, ok := types[i].Nullable(); !ok || !n {
					t.Errorf("column %d (%s) nullable = %v/%v, want true (LEFT right side)", i, cols[i], n, ok)
				}
			}
			// Scan with the doc/13 caller guidance: the right-hand
			// values into sql.NullString / sql.NullInt64.
			type row struct {
				order    int64
				sev      string
				name     sql.NullString
				status   sql.NullString
				duration sql.NullInt64
			}
			var got []row
			for rows.Next() {
				var r row
				if err := rows.Scan(&r.order, &r.sev, &r.name, &r.status, &r.duration); err != nil {
					t.Fatalf("Scan: %v", err)
				}
				got = append(got, r)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("Rows.Err: %v", err)
			}
			if len(got) != 3 {
				t.Fatalf("%d rows, want 3 (multiplicity)", len(got))
			}
			if got[0].order != 1 || got[0].name.String != "charge" || !got[0].name.Valid ||
				got[0].status.String != "ERROR" || !got[0].status.Valid ||
				got[0].duration.Int64 != 4900 || !got[0].duration.Valid {
				t.Errorf("row 1 = %+v, want (1, charge/ERROR/4900 all valid)", got[0])
			}
			if got[1].order != 2 || got[1].name.Valid || got[1].status.Valid || got[1].duration.Valid {
				t.Errorf("row 2 = %+v, want all three right values NULL (invalid)", got[1])
			}
			if got[2].order != 3 || got[2].name.String != "refund" || !got[2].name.Valid ||
				got[2].status.String != "OK" || got[2].duration.Int64 != 3000 || !got[2].duration.Valid {
				t.Errorf("row 3 = %+v, want (3, refund/OK/3000)", got[2])
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Repeated executions and concurrent prepared-statement use (race)
// ---------------------------------------------------------------------------

// TestJoinPreparedReuseConcurrent pins repeated executions of one
// prepared join statement with alternating arguments and concurrent
// use from several goroutines - each execution must get a fresh
// budget counter, evaluation context and cursor, and the results must
// stay correct (run under -race).
func TestJoinPreparedReuseConcurrent(t *testing.T) {
	db := openFixture(t)
	db.SetMaxOpenConns(4)
	q := "SELECT l.row_order, s.name, s.status FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.sev = ? ORDER BY l.row_order"
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	// Expected results per argument, derived from the fixture.
	expected := map[string][][]any{
		"ERROR": {{int64(1), "charge", "ERROR"}, {int64(3), "refund", "OK"}},
		"INFO":  {{int64(2), nil, nil}},
	}
	check := func(arg string) error {
		rows, err := st.Query(arg)
		if err != nil {
			return fmt.Errorf("Query(%q): %w", arg, err)
		}
		defer rows.Close()
		var got [][]any
		for rows.Next() {
			var order int64
			var name, status sql.NullString
			if err := rows.Scan(&order, &name, &status); err != nil {
				return fmt.Errorf("Scan: %w", err)
			}
			got = append(got, []any{order, name.String, status.String})
			if !name.Valid {
				got[len(got)-1][1] = nil
			}
			if !status.Valid {
				got[len(got)-1][2] = nil
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("Rows.Err: %w", err)
		}
		if !reflect.DeepEqual(got, expected[arg]) {
			return fmt.Errorf("arg %q: rows = %v, want %v", arg, got, expected[arg])
		}
		return nil
	}
	// Repeated sequential executions with alternating arguments.
	for i := 0; i < 6; i++ {
		arg := "ERROR"
		if i%2 == 1 {
			arg = "INFO"
		}
		if err := check(arg); err != nil {
			t.Fatalf("sequential execution %d: %v", i, err)
		}
	}
	// Concurrent use of the same prepared statement.
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				arg := "ERROR"
				if (g+i)%2 == 1 {
					arg = "INFO"
				}
				if err := check(arg); err != nil {
					errs <- fmt.Errorf("goroutine %d iteration %d: %w", g, i, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
