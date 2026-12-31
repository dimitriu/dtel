package dtelsql

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// openFixture opens the real sealed fixture through database/sql.
func openFixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("dtel", fixtureDir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// queryAll runs the query and scans every row into []any.
func queryAll(t *testing.T, db *sql.DB, query string, args ...any) (cols []string, rows [][]any) {
	t.Helper()
	r, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("Query(%q): %v", query, err)
	}
	defer r.Close()
	cols, err = r.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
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
	return cols, rows
}

// TestSelectStarLogs is the card 7 check through database/sql:
// SELECT * FROM logs returns the 3 fixture rows in the fixed column
// order of doc/00 sec 2.2 (extended at the END by card 19 with
// sev_num, name, scope per decision 7), with the value discipline of
// doc/00 sec 2.1.
func TestSelectStarLogs(t *testing.T) {
	db := openFixture(t)
	cols, rows := queryAll(t, db, "SELECT * FROM logs")

	wantCols := []string{"run_id", "row_order", "ts_ns", "service", "sev", "trace_id", "span_id", "body", "res", "attr",
		"sev_num", "name", "scope"}
	if strings.Join(cols, ",") != strings.Join(wantCols, ",") {
		t.Fatalf("Columns = %v, want %v", cols, wantCols)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}

	// Row 1: full row, incl. the integer above 2^53 in attr.
	r1 := rows[0]
	if r1[0] != "sealed-logs-spans-metrics" {
		t.Errorf("run_id = %v", r1[0])
	}
	if r1[1] != int64(1) {
		t.Errorf("row_order = %v (%T), want int64(1)", r1[1], r1[1])
	}
	if r1[2] != int64(1797076800000000001) {
		t.Errorf("ts_ns = %v (%T), want int64(1797076800000000001)", r1[2], r1[2])
	}
	if r1[3] != "checkout" || r1[4] != "ERROR" {
		t.Errorf("service/sev = %v/%v", r1[3], r1[4])
	}
	if r1[5] != "abcdef0123456789abcdef0123456789" || r1[6] != "1234567890abcdef" {
		t.Errorf("trace_id/span_id = %v/%v", r1[5], r1[6])
	}
	if r1[7] != `"Payment timeout"` {
		t.Errorf("body = %v, want raw JSON %q", r1[7], `"Payment timeout"`)
	}
	if r1[8] != `{"host.name":"ci-runner-1","service.name":"checkout"}` {
		t.Errorf("res = %v", r1[8])
	}
	if r1[9] != `{"attempt":9007199254740993,"retry":true}` {
		t.Errorf("attr = %v, want the 2^53+1 integer preserved", r1[9])
	}
	// Card 19 columns: sev_num 17, no eventName (NULL), scope billing.
	if r1[10] != int64(17) {
		t.Errorf("sev_num = %v (%T), want int64(17)", r1[10], r1[10])
	}
	if r1[11] != nil {
		t.Errorf("name = %v, want NULL (fixture logs carry no eventName)", r1[11])
	}
	if r1[12] != "billing" {
		t.Errorf("scope = %v, want billing", r1[12])
	}

	// Row 2: optional fields absent -> NULL.
	r2 := rows[1]
	if r2[1] != int64(2) || r2[2] != int64(1797076800000000002) {
		t.Errorf("row 2 order/ts = %v/%v", r2[1], r2[2])
	}
	if r2[4] != "INFO" {
		t.Errorf("row 2 sev = %v", r2[4])
	}
	if r2[5] != nil || r2[6] != nil {
		t.Errorf("row 2 trace_id/span_id = %v/%v, want NULL", r2[5], r2[6])
	}
	if r2[9] != `{}` {
		t.Errorf("row 2 attr = %v, want {}", r2[9])
	}
	if r2[10] != int64(9) || r2[11] != nil || r2[12] != "billing" {
		t.Errorf("row 2 sev_num/name/scope = %v/%v/%v, want 9/NULL/billing", r2[10], r2[11], r2[12])
	}

	// Row 3.
	r3 := rows[2]
	if r3[1] != int64(3) || r3[4] != "ERROR" || r3[7] != `"Payment failed"` {
		t.Errorf("row 3 = %v", r3)
	}
	if r3[10] != int64(17) || r3[11] != nil || r3[12] != "billing" {
		t.Errorf("row 3 sev_num/name/scope = %v/%v/%v, want 17/NULL/billing", r3[10], r3[11], r3[12])
	}
}

// TestValueTypesDiscipline checks that Next only emits values from the
// driver.Value set (doc/01 sec 3.1): no json.Number, no []byte, no
// maps leak through to Scan.
func TestValueTypesDiscipline(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT * FROM logs")
	for ri, row := range rows {
		for ci, v := range row {
			switch v.(type) {
			case nil, int64, float64, bool, string, time.Time:
				// allowed driver.Value types
			default:
				t.Errorf("row %d col %d: disallowed value type %T (%v)", ri, ci, v, v)
			}
		}
	}
}

// TestSelectLimit covers LIMIT through database/sql, including the
// early-stop path and LIMIT 0.
func TestSelectLimit(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT * FROM logs LIMIT 2")
	if len(rows) != 2 {
		t.Fatalf("LIMIT 2: got %d rows, want 2", len(rows))
	}
	if rows[0][1] != int64(1) || rows[1][1] != int64(2) {
		t.Errorf("LIMIT 2 row_order = %v, %v", rows[0][1], rows[1][1])
	}

	_, rows = queryAll(t, db, "SELECT * FROM logs LIMIT 0")
	if len(rows) != 0 {
		t.Errorf("LIMIT 0: got %d rows, want 0", len(rows))
	}

	// LIMIT above the row count returns all rows (fixture has 3 logs).
	_, rows = queryAll(t, db, "SELECT * FROM logs LIMIT 5")
	if len(rows) != 3 {
		t.Errorf("LIMIT 5: got %d rows, want 3", len(rows))
	}
}

// TestPrepareFallbackPath exercises Conn.Prepare -> Stmt.Query
// explicitly (doc/01 sec 2.1), the path db.Query would take if the
// QueryerContext fast path were absent.
func TestPrepareFallbackPath(t *testing.T) {
	db := openFixture(t)
	stmt, err := db.Prepare("SELECT * FROM logs LIMIT 2")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	r, err := stmt.Query()
	if err != nil {
		t.Fatalf("stmt.Query: %v", err)
	}
	defer r.Close()
	n := 0
	for r.Next() {
		n++
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	if n != 2 {
		t.Errorf("stmt.Query returned %d rows, want 2", n)
	}
	if _, err := stmt.Exec(); !errors.Is(err, ErrReadOnly) {
		t.Errorf("stmt.Exec: err = %v, want ErrReadOnly", err)
	}
}

func TestBeginReadOnly(t *testing.T) {
	db := openFixture(t)
	_, err := db.Begin()
	if !errors.Is(err, ErrReadOnly) {
		t.Errorf("db.Begin: err = %v, want ErrReadOnly", err)
	}
}

func TestArgCountMismatch(t *testing.T) {
	db := openFixture(t)
	_, err := db.Query("SELECT * FROM logs", "unexpected")
	if err == nil {
		t.Fatal("expected arg count error, got nil")
	}
	if !strings.Contains(err.Error(), "expects 0 arguments, got 1") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestUnsealedDir: a directory without manifest.json is refused when
// the query runs (sql.Open is lazy, doc/01 sec 6 gotcha 11).
func TestUnsealedDir(t *testing.T) {
	db, err := sql.Open("dtel", t.TempDir())
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, err = db.Query("SELECT * FROM logs")
	if err == nil {
		t.Fatal("expected unsealed error, got nil")
	}
	if !strings.Contains(err.Error(), "manifest.json") {
		t.Errorf("error %q does not mention manifest.json", err)
	}
}

// TestMalformedRowQuery: a row that cannot be converted fails the
// query naming file and line (GOAL.md decision 4).
func TestMalformedRowQuery(t *testing.T) {
	// ts not a decimal string. Since card 23 (finding 3) this is an
	// envelope violation, so the line-level error fires at scan time
	// before any column read; dtel's own Parse rejects the same bytes
	// ("expected a string for ts", verified with the dtel binary).
	dir := writeRun(t, map[string]string{"log": `{"v":1,"signal":"log","ts":123,"res":{},"attr":{}}` + "\n"})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	r, err := db.Query("SELECT * FROM logs")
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
	if !strings.Contains(err.Error(), "logs.ndjson.zst") || !strings.Contains(err.Error(), "line 1") {
		t.Errorf("error %q does not name file and line", err)
	}
}

// TestQueryAbsentSignal: a run without log files answers SELECT over
// logs with zero rows, not an error (decision D9).
func TestQueryAbsentSignal(t *testing.T) {
	dir := writeRun(t, map[string]string{"span": goodLogLine + "\n"})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, rows := queryAll(t, db, "SELECT * FROM logs")
	if len(rows) != 0 {
		t.Errorf("got %d rows, want 0", len(rows))
	}
}

// TestDestSliceReuse: the dest slice is reused by database/sql between
// Next calls (doc/01 sec 6 gotcha 1); values from earlier rows must
// stay intact. TEXT columns go out as immutable strings, so nothing
// can alias.
func TestDestSliceReuse(t *testing.T) {
	db := openFixture(t)
	r, err := db.Query("SELECT * FROM logs")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r.Close()
	var first string
	n := 0
	for r.Next() {
		// 13 columns since card 19 appended sev_num, name, scope.
		vals := make([]any, 13)
		dest := make([]any, 13)
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := r.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if n == 0 {
			first, _ = vals[7].(string) // body
		}
		n++
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	if first != `"Payment timeout"` {
		t.Errorf("first row body changed after iteration: %q", first)
	}
}
