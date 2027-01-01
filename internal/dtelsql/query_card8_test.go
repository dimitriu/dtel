package dtelsql

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// TestCard8CheckQuery is the card 8 check (GOAL.md): WHERE + ORDER BY
// DESC + LIMIT over the real fixture, scanned via database/sql.
func TestCard8CheckQuery(t *testing.T) {
	db := openFixture(t)
	cols, rows := queryAll(t, db, "SELECT ts_ns, sev FROM logs WHERE sev = 'ERROR' ORDER BY ts_ns DESC LIMIT 10")
	if strings.Join(cols, ",") != "ts_ns,sev" {
		t.Fatalf("columns = %v, want [ts_ns sev]", cols)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 (fixture has 2 ERROR logs)", len(rows))
	}
	// Descending ts_ns: row 3 ( ...003 ) before row 1 ( ...001 ).
	if rows[0][0] != int64(1797076800000000003) || rows[0][1] != "ERROR" {
		t.Errorf("row 1 = %v", rows[0])
	}
	if rows[1][0] != int64(1797076800000000001) || rows[1][1] != "ERROR" {
		t.Errorf("row 2 = %v", rows[1])
	}
}

// TestWhereFiltersRows: WHERE streams and filters during the scan.
func TestWhereFiltersRows(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT * FROM logs WHERE sev = 'INFO'")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0][1] != int64(2) || rows[0][4] != "INFO" {
		t.Errorf("row = %v", rows[0])
	}
}

// TestPlaceholderFastPath: db.Query with arguments goes through
// Conn.QueryContext (driver.QueryerContext), binding ? by ordinal.
func TestPlaceholderFastPath(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT ts_ns, sev FROM logs WHERE sev = ? ORDER BY ts_ns DESC LIMIT 10", "ERROR")
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0][0] != int64(1797076800000000003) || rows[1][0] != int64(1797076800000000001) {
		t.Errorf("rows = %v", rows)
	}

	// Integer argument against the BIGINT column.
	_, rows = queryAll(t, db, "SELECT row_order FROM logs WHERE ts_ns > ?", int64(1797076800000000001))
	if len(rows) != 2 {
		t.Fatalf("ts_ns > ?: got %d rows, want 2", len(rows))
	}
}

// TestPlaceholderPreparePath: the same query through the prepare
// fallback path (Conn.Prepare -> Stmt.Query) binds identically.
func TestPlaceholderPreparePath(t *testing.T) {
	db := openFixture(t)
	stmt, err := db.Prepare("SELECT row_order FROM logs WHERE sev = ? ORDER BY row_order DESC")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	r, err := stmt.Query("ERROR")
	if err != nil {
		t.Fatalf("stmt.Query: %v", err)
	}
	defer r.Close()
	var orders []int64
	for r.Next() {
		var o int64
		if err := r.Scan(&o); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		orders = append(orders, o)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	if len(orders) != 2 || orders[0] != 3 || orders[1] != 1 {
		t.Errorf("row_orders = %v, want [3 1]", orders)
	}
}

// TestArgCountMismatchCard8: the driver checks the placeholder count
// itself on both paths (NumInput is -1).
func TestArgCountMismatchCard8(t *testing.T) {
	db := openFixture(t)
	q := "SELECT * FROM logs WHERE sev = ?"
	if _, err := db.Query(q); err == nil || !strings.Contains(err.Error(), "expects 1 arguments, got 0") {
		t.Errorf("no args: err = %v", err)
	}
	if _, err := db.Query(q, "ERROR", "extra"); err == nil || !strings.Contains(err.Error(), "expects 1 arguments, got 2") {
		t.Errorf("two args: err = %v", err)
	}
}

// TestOrderByDirection: ASC and DESC over the buffered filtered set.
func TestOrderByDirection(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT ts_ns FROM logs ORDER BY ts_ns ASC")
	wantAsc := []int64{1797076800000000001, 1797076800000000002, 1797076800000000003}
	for i, w := range wantAsc {
		if rows[i][0] != w {
			t.Errorf("ASC row %d = %v, want %d", i, rows[i][0], w)
		}
	}
	_, rows = queryAll(t, db, "SELECT ts_ns FROM logs ORDER BY ts_ns DESC")
	for i := range wantAsc {
		if rows[i][0] != wantAsc[len(wantAsc)-1-i] {
			t.Errorf("DESC row %d = %v", i, rows[i][0])
		}
	}
}

// TestOrderByMultipleKeys: later terms break ties; the sort is stable.
func TestOrderByMultipleKeys(t *testing.T) {
	db := openFixture(t)
	// sev ASC puts ERROR before INFO; ts_ns DESC orders within sev.
	_, rows := queryAll(t, db, "SELECT row_order FROM logs ORDER BY sev ASC, ts_ns DESC")
	want := []int64{3, 1, 2}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i, w := range want {
		if rows[i][0] != w {
			t.Errorf("row %d = %v, want row_order %d", i, rows[i][0], w)
		}
	}
}

// TestOrderByNulls: NULLs sort last on ASC and first on DESC
// (PostgreSQL default, documented in rows.go).
func TestOrderByNulls(t *testing.T) {
	db := openFixture(t)
	// span_id is set on rows 1 and 3, NULL on row 2.
	_, rows := queryAll(t, db, "SELECT row_order FROM logs ORDER BY span_id ASC")
	// "1234567890abcdee" (row 3) sorts before "1234567890abcdef" (row 1).
	if rows[0][0] != int64(3) || rows[1][0] != int64(1) || rows[2][0] != int64(2) {
		t.Errorf("ASC row_orders = %v, %v, %v; want 3, 1, 2 (NULL last)", rows[0][0], rows[1][0], rows[2][0])
	}
	_, rows = queryAll(t, db, "SELECT row_order FROM logs ORDER BY span_id DESC")
	if rows[0][0] != int64(2) || rows[1][0] != int64(1) || rows[2][0] != int64(3) {
		t.Errorf("DESC row_orders = %v, %v, %v; want 2, 1, 3 (NULL first)", rows[0][0], rows[1][0], rows[2][0])
	}
}

// TestLimitWithoutOrderBy: LIMIT without ORDER BY returns an arbitrary
// subset (GOAL.md decision 5); in practice the first n matching rows
// in capture order, and the scan stops early.
func TestLimitWithoutOrderBy(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT row_order FROM logs WHERE sev = 'ERROR' LIMIT 1")
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Errorf("rows = %v, want first matching row (row_order 1)", rows)
	}
}

// TestLimitPlaceholder: LIMIT ? binds an integer argument by ordinal.
func TestLimitPlaceholder(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT ts_ns FROM logs ORDER BY ts_ns DESC LIMIT ?", 2)
	if len(rows) != 2 || rows[0][0] != int64(1797076800000000003) || rows[1][0] != int64(1797076800000000002) {
		t.Errorf("rows = %v", rows)
	}
	// A non-integer argument is a clear error.
	if _, err := db.Query("SELECT * FROM logs LIMIT ?", "2"); err == nil ||
		!strings.Contains(err.Error(), "LIMIT placeholder requires a non-negative integer") {
		t.Errorf("string LIMIT arg: err = %v", err)
	}
	if _, err := db.Query("SELECT * FROM logs LIMIT ?", -1); err == nil ||
		!strings.Contains(err.Error(), "LIMIT placeholder requires a non-negative integer") {
		t.Errorf("negative LIMIT arg: err = %v", err)
	}
}

// TestInLikeIsNullQueries: the rest of the WHERE subset end to end.
func TestInLikeIsNullQueries(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT row_order FROM logs WHERE sev IN ('ERROR', 'INFO')")
	if len(rows) != 3 {
		t.Errorf("IN: got %d rows, want 3", len(rows))
	}
	_, rows = queryAll(t, db, "SELECT row_order FROM logs WHERE row_order IN (1, 3)")
	if len(rows) != 2 {
		t.Errorf("row_order IN (1,3): got %d rows, want 2", len(rows))
	}
	_, rows = queryAll(t, db, "SELECT row_order FROM logs WHERE body LIKE '%Payment%'")
	if len(rows) != 3 {
		t.Errorf("LIKE '%%Payment%%': got %d rows, want 3", len(rows))
	}
	_, rows = queryAll(t, db, "SELECT row_order FROM logs WHERE body LIKE '%timeout%'")
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Errorf("LIKE '%%timeout%%': rows = %v, want [1]", rows)
	}
	_, rows = queryAll(t, db, "SELECT row_order FROM logs WHERE trace_id IS NULL")
	if len(rows) != 1 || rows[0][0] != int64(2) {
		t.Errorf("IS NULL: rows = %v, want [2]", rows)
	}
}

// TestWhereOnJsonColumn: res/attr/body compare as raw JSON text with
// json.Number preserved end to end (doc/00 sec 2.5).
func TestWhereOnJsonColumn(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, `SELECT row_order FROM logs WHERE attr = '{"attempt":9007199254740993,"retry":true}'`)
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Errorf("rows = %v, want [1]", rows)
	}
}

// TestRejectedFeaturesEndToEnd: unsupported features surface the
// ErrUnsupported error naming the feature, through db.Query (which
// falls back from the fast path to Prepare for planning errors).
func TestRejectedFeaturesEndToEnd(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		query string
		want  string
	}{
		{"SELECT * FROM logs a JOIN logs b ON a.sev = b.sev", "unsupported feature: JOIN"},
		// Card 32: GROUP BY is no longer blanket-rejected; SELECT *
		// inside an aggregate query still fails with the narrow
		// path's message, and an unsupported aggregate type stays
		// rejected by default (doc/16).
		{"SELECT * FROM logs GROUP BY sev", "unsupported feature: SELECT * in an aggregate query"},
		{"SELECT std(ts_ns) FROM logs", "unsupported feature: aggregate std(ts_ns)"},
		{"DELETE FROM logs", "unsupported feature: DELETE statements"},
		{"SELECT DISTINCT sev FROM logs", "unsupported feature: DISTINCT"},
		{"SELECT * FROM (SELECT * FROM logs) x", "unsupported feature: subqueries"},
		{"SELECT * FROM logs LIMIT 1 OFFSET 2", "unsupported feature: LIMIT ... OFFSET"},
		{"SELECT * FROM logs WHERE sev REGEXP 'x'", "unsupported feature: operator REGEXP"},
		{"SELECT * FROM logs WHERE sev = :myvar", "unsupported feature: named bind variable"},
		// Card 38: binary + - * / in WHERE is now ACCEPTED (pinned by
		// the card-38 tests); DIV stays rejected.
		{"SELECT * FROM logs WHERE ts_ns DIV 2 > 5", "unsupported feature: arithmetic operator DIV"},
	}
	for _, tc := range cases {
		_, err := db.Query(tc.query)
		if err == nil {
			t.Errorf("Query(%q): expected error, got nil", tc.query)
			continue
		}
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("Query(%q): error is not ErrUnsupported: %v", tc.query, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Query(%q): error %q does not contain %q", tc.query, err, tc.want)
		}
	}
}

// TestUnknownTableColumnEndToEnd: unknown names are plain errors, not
// ErrUnsupported.
func TestUnknownTableColumnEndToEnd(t *testing.T) {
	db := openFixture(t)
	// runs is a deferred table (GOAL.md decision 1); logs, spans and
	// metrics are the exposed ones.
	if _, err := db.Query("SELECT * FROM runs"); err == nil ||
		!strings.Contains(err.Error(), "unknown table") || errors.Is(err, ErrUnsupported) {
		t.Errorf("unknown table: err = %v", err)
	}
	if _, err := db.Query("SELECT nosuch FROM logs"); err == nil ||
		!strings.Contains(err.Error(), "unknown column") || errors.Is(err, ErrUnsupported) {
		t.Errorf("unknown column: err = %v", err)
	}
}

// TestNamedArgumentRejected: sql.Named arguments are unsupported; the
// fast path declines (ErrSkip) and the prepare path fails with
// database/sql's own named-parameter error.
func TestNamedArgumentRejected(t *testing.T) {
	db := openFixture(t)
	_, err := db.Query("SELECT * FROM logs WHERE sev = ?", sql.Named("sev", "ERROR"))
	if err == nil {
		t.Fatal("expected named-argument error, got nil")
	}
	if !strings.Contains(err.Error(), "amed") { // "Named" or "named"
		t.Errorf("unexpected error: %v", err)
	}
}

// TestPrepareRejectsUnsupportedCard8: planning is eager, so Prepare
// itself fails for unsupported queries. Card 32: the query shape kept
// here (SELECT * inside an aggregate query) is still unsupported - the
// blanket GROUP BY rejection it originally pinned was replaced by the
// narrow aggregation path (doc/16).
func TestPrepareRejectsUnsupportedCard8(t *testing.T) {
	db := openFixture(t)
	if _, err := db.Prepare("SELECT * FROM logs GROUP BY sev"); err == nil ||
		!errors.Is(err, ErrUnsupported) {
		t.Errorf("Prepare(SELECT * with GROUP BY): err = %v", err)
	}
}
