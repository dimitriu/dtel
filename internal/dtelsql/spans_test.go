package dtelsql

import (
	"database/sql"
	"strings"
	"testing"
)

// TestSelectStarSpans is the card 9 spans table check through
// database/sql: SELECT * FROM spans returns the 2 fixture rows in the
// fixed column order of doc/00-synthesis.md sec 2.2 (extended at the
// END by card 19 with status_message, scope per decision 7), with
// decimal strings parsed to int64 and NULLs for absent optional fields.
func TestSelectStarSpans(t *testing.T) {
	db := openFixture(t)
	cols, rows := queryAll(t, db, "SELECT * FROM spans")

	wantCols := []string{
		"run_id", "row_order", "ts_ns", "start_ts_ns", "duration_ns",
		"trace_id", "span_id", "parent_id", "name", "kind", "status",
		"service", "res", "attr", "status_message", "scope",
	}
	if strings.Join(cols, ",") != strings.Join(wantCols, ",") {
		t.Fatalf("Columns = %v, want %v", cols, wantCols)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}

	// Row 1: "charge" (SERVER/ERROR), no parent_id (NULL).
	r1 := rows[0]
	if r1[0] != "sealed-logs-spans-metrics" {
		t.Errorf("run_id = %v", r1[0])
	}
	if r1[1] != int64(1) {
		t.Errorf("row_order = %v (%T), want int64(1)", r1[1], r1[1])
	}
	if r1[2] != int64(1797076800000005000) {
		t.Errorf("ts_ns = %v (%T), want int64(1797076800000005000)", r1[2], r1[2])
	}
	if r1[3] != int64(1797076800000000100) {
		t.Errorf("start_ts_ns = %v (%T), want int64(1797076800000000100)", r1[3], r1[3])
	}
	if r1[4] != int64(4900) {
		t.Errorf("duration_ns = %v (%T), want int64(4900)", r1[4], r1[4])
	}
	if r1[5] != "abcdef0123456789abcdef0123456789" || r1[6] != "1234567890abcdef" {
		t.Errorf("trace_id/span_id = %v/%v", r1[5], r1[6])
	}
	if r1[7] != nil {
		t.Errorf("parent_id = %v, want NULL", r1[7])
	}
	if r1[8] != "charge" || r1[9] != "SERVER" || r1[10] != "ERROR" {
		t.Errorf("name/kind/status = %v/%v/%v", r1[8], r1[9], r1[10])
	}
	if r1[11] != "checkout" {
		t.Errorf("service = %v", r1[11])
	}
	if r1[12] != `{"service.name":"checkout"}` {
		t.Errorf("res = %v", r1[12])
	}
	if r1[13] != `{"amount":42.5}` {
		t.Errorf("attr = %v", r1[13])
	}
	// Card 19 columns: the ERROR span carries a status message.
	if r1[14] != "payment failed" {
		t.Errorf("status_message = %v, want %q", r1[14], "payment failed")
	}
	if r1[15] != "billing" {
		t.Errorf("scope = %v, want billing", r1[15])
	}

	// Row 2: "refund" (INTERNAL/OK) with parent_id set.
	r2 := rows[1]
	if r2[1] != int64(2) {
		t.Errorf("row_order = %v, want int64(2)", r2[1])
	}
	if r2[2] != int64(1797076800000009000) {
		t.Errorf("ts_ns = %v", r2[2])
	}
	if r2[4] != int64(3000) {
		t.Errorf("duration_ns = %v, want int64(3000)", r2[4])
	}
	if r2[7] != "1234567890abcdef" {
		t.Errorf("parent_id = %v, want 1234567890abcdef", r2[7])
	}
	if r2[8] != "refund" || r2[9] != "INTERNAL" || r2[10] != "OK" {
		t.Errorf("name/kind/status = %v/%v/%v", r2[8], r2[9], r2[10])
	}
	if r2[13] != `{}` {
		t.Errorf("attr = %v, want {}", r2[13])
	}
	// The OK span carries no status message (NULL); scope is set.
	if r2[14] != nil {
		t.Errorf("row 2 status_message = %v, want NULL", r2[14])
	}
	if r2[15] != "billing" {
		t.Errorf("row 2 scope = %v, want billing", r2[15])
	}
}

// TestSpansCheckQuery is the GOAL.md card 9 check query: WHERE on
// status with ORDER BY duration_ns DESC and LIMIT. The fixture has one
// ERROR span ("charge", 4900 ns) and one OK span ("refund", 3000 ns).
func TestSpansCheckQuery(t *testing.T) {
	db := openFixture(t)

	cols, rows := queryAll(t, db,
		"SELECT name, kind, duration_ns FROM spans WHERE status = 'ERROR' ORDER BY duration_ns DESC LIMIT 10")
	if strings.Join(cols, ",") != "name,kind,duration_ns" {
		t.Fatalf("Columns = %v", cols)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0][0] != "charge" || rows[0][1] != "SERVER" || rows[0][2] != int64(4900) {
		t.Errorf("row = %v, want [charge SERVER 4900]", rows[0])
	}

	// The same query against the OK status returns the refund span.
	_, rows = queryAll(t, db,
		"SELECT name, kind, duration_ns FROM spans WHERE status = 'OK' ORDER BY duration_ns DESC LIMIT 10")
	if len(rows) != 1 || rows[0][0] != "refund" || rows[0][2] != int64(3000) {
		t.Errorf("rows = %v, want one [refund INTERNAL 3000]", rows)
	}

	// Without WHERE, ORDER BY duration_ns DESC sorts both spans.
	_, rows = queryAll(t, db, "SELECT name, duration_ns FROM spans ORDER BY duration_ns DESC")
	if len(rows) != 2 || rows[0][0] != "charge" || rows[1][0] != "refund" {
		t.Errorf("rows = %v, want charge then refund", rows)
	}
}

// TestSpansNullableScans: the nullable columns (start_ts_ns,
// duration_ns, parent_id, service) scan cleanly into sql.Null*.
func TestSpansNullableScans(t *testing.T) {
	db := openFixture(t)
	r, err := db.Query("SELECT start_ts_ns, duration_ns, parent_id, service FROM spans ORDER BY row_order")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r.Close()

	type row struct {
		start, dur sql.NullInt64
		parent     sql.NullString
		svc        sql.NullString
	}
	var got []row
	for r.Next() {
		var x row
		if err := r.Scan(&x.start, &x.dur, &x.parent, &x.svc); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		got = append(got, x)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2", len(got))
	}
	if !got[0].start.Valid || got[0].start.Int64 != 1797076800000000100 {
		t.Errorf("row 1 start_ts_ns = %+v", got[0].start)
	}
	if !got[0].dur.Valid || got[0].dur.Int64 != 4900 {
		t.Errorf("row 1 duration_ns = %+v", got[0].dur)
	}
	if got[0].parent.Valid {
		t.Errorf("row 1 parent_id = %+v, want NULL", got[0].parent)
	}
	if !got[1].parent.Valid || got[1].parent.String != "1234567890abcdef" {
		t.Errorf("row 2 parent_id = %+v", got[1].parent)
	}
	if !got[0].svc.Valid || got[0].svc.String != "checkout" {
		t.Errorf("row 1 service = %+v", got[0].svc)
	}
}

// TestSpansAbsentOptionalFields: a hand-written span row without
// start_ts/duration_ns/parent_id/service yields NULLs, not errors
// (lenient read, doc/02 sec d.2, decision D26).
func TestSpansAbsentOptionalFields(t *testing.T) {
	dir := writeRun(t, map[string]string{"span": `{"v":1,"signal":"span","ts":"1797076800000005000","res":{},"attr":{},"trace_id":"abcdef0123456789abcdef0123456789","span_id":"1234567890abcdef","name":"x","kind":"INTERNAL","status":"UNSET"}` + "\n"})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, rows := queryAll(t, db, "SELECT start_ts_ns, duration_ns, parent_id, service FROM spans")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	for i, v := range rows[0] {
		if v != nil {
			t.Errorf("column %d = %v, want NULL", i, v)
		}
	}
}

// TestSpansMalformedRows: wrong-typed or unparseable fields fail the
// query naming file, line and column (GOAL.md decision 4).
func TestSpansMalformedRows(t *testing.T) {
	cases := []struct {
		name  string
		line  string
		query string
		want  string
	}{
		{
			name:  "start_ts not a string",
			line:  `{"v":1,"signal":"span","ts":"1797076800000005000","start_ts":123,"res":{},"attr":{}}`,
			query: "SELECT start_ts_ns FROM spans",
			want:  `column start_ts_ns: field "start_ts" is number, expected a decimal string`,
		},
		{
			name:  "duration_ns unparseable",
			line:  `{"v":1,"signal":"span","ts":"1797076800000005000","duration_ns":"abc","res":{},"attr":{}}`,
			query: "SELECT duration_ns FROM spans",
			want:  "column duration_ns: parsing",
		},
		{
			name:  "duration_ns out of int64 range",
			line:  `{"v":1,"signal":"span","ts":"1797076800000005000","duration_ns":"99999999999999999999","res":{},"attr":{}}`,
			query: "SELECT duration_ns FROM spans",
			want:  "column duration_ns: parsing",
		},
		{
			name:  "kind wrong type",
			line:  `{"v":1,"signal":"span","ts":"1797076800000005000","kind":3,"res":{},"attr":{}}`,
			query: "SELECT kind FROM spans",
			want:  "column kind: expected a string, got number",
		},
		{
			name:  "ts missing (envelope)",
			line:  `{"v":1,"signal":"span","res":{},"attr":{}}`,
			query: "SELECT ts_ns FROM spans",
			// Card 23 (finding 3): a missing ts is an ENVELOPE
			// violation, so the line-level error fires at scan time
			// before any column read - dtel's own Parse rejects the
			// same bytes ("ts: expected decimal Unix nanoseconds",
			// verified with the dtel binary). It is no longer a lazy
			// column error.
			want: `envelope: field "ts" is missing`,
		},
		{
			name:  "attr not an object (envelope)",
			line:  `{"v":1,"signal":"span","ts":"1797076800000005000","attr":[1],"res":{}}`,
			query: "SELECT attr FROM spans",
			// Card 23 (finding 3): res/attr are envelope fields; a
			// non-object attr fails at scan time. dtel's Parse
			// rejects the same bytes (verified with the dtel binary).
			want: `envelope: field "attr" is array, expected a JSON object`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRun(t, map[string]string{"span": tc.line + "\n"})
			db, err := sql.Open("dtel", dir)
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			defer db.Close()
			r, err := db.Query(tc.query)
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			defer r.Close()
			for r.Next() {
			}
			err = r.Err()
			if err == nil {
				t.Fatal("expected malformed row error, got nil")
			}
			if !strings.Contains(err.Error(), "spans.ndjson.zst") ||
				!strings.Contains(err.Error(), "line 1") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q (and file/line)", err, tc.want)
			}
		})
	}
}

// TestParserAcceptsSpans: the parser whitelist covers the spans table
// since card 9 (the FROM whitelist is the shared tables map).
func TestParserAcceptsSpans(t *testing.T) {
	p, err := planQuery("SELECT name, duration_ns FROM spans WHERE status = 'ERROR' ORDER BY duration_ns DESC LIMIT 10")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if p.table != "spans" {
		t.Errorf("table = %q, want spans", p.table)
	}
	if strings.Join(p.columns, ",") != "name,duration_ns" {
		t.Errorf("columns = %v", p.columns)
	}
	if p.where == nil || len(p.orderBy) != 1 || p.limit != 10 {
		t.Errorf("where/orderBy/limit = %v/%v/%d", p.where != nil, len(p.orderBy), p.limit)
	}
	if _, err := planQuery("SELECT nosuch FROM spans"); err == nil ||
		!strings.Contains(err.Error(), `unknown column "nosuch" for table "spans"`) {
		t.Errorf("unknown spans column: err = %v", err)
	}
}
