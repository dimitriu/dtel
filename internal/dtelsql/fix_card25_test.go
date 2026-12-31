package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

// Card 25 (wave 4 review fixes, review-codex-1.txt lower-priority
// notes and coverage items): docs/CLI/oracle tightening regression
// tests.
//
// Covered here:
//   - Rows.Close releases the heavy internal references (sorted row
//     buffer, evaluation state, plan, scanner, query ctx) while
//     preserving metadata, the sticky error and idempotence
//     (review lower-priority first bullet; white-box driver-level
//     inspection - deterministic, no finalizers).
//   - Qualified column names (logs.sev) are ACCEPTED when the
//     qualifier matches the FROM table, and rejected otherwise
//     (README correction; parser.go columnName).
//   - Exec error shapes: db.Exec on a non-SELECT fails in Prepare
//     with the unsupported-feature error before Stmt.Exec runs,
//     while db.Exec on a SELECT reaches Stmt.Exec and fails with
//     ErrReadOnly (README correction; nothing indicates writes are
//     possible).
//   - Querying negative metric points: a unary minus literal is
//     outside the expression whitelist, a signed int64 argument
//     works (README correction).
//   - val:null (all three val_* columns NULL) vs a wrong-typed val
//     (lazy error when a val_* column is read) (README correction).
//   - The OTLP oracle's distribution-blob comparison rules
//     (presence-tracked min/max/sum asserted even when zero;
//     string-encoded uint64 zeros omittable) - unit level through
//     rtColEqual, whose signature is unchanged so this test also
//     compiles and fails on the unfixed oracle.
//
// Every query runs on BOTH database/sql paths (fix24RunPath:
// db.QueryContext direct and db.PrepareContext + stmt.QueryContext),
// consuming Rows.Next and checking the final Rows.Err, per the
// review's instructions. The Close tests are driver-level white-box
// (driverQuery) because the released references are driver internals.

// ---------------------------------------------------------------------------
// Rows.Close buffer release (review lower-priority first bullet)
// ---------------------------------------------------------------------------

// TestFix25CloseReleasesOrderedBuffer pins that closing an ordered
// result releases the sorted row buffer and the evaluation state,
// while metadata (Columns, ColumnType*) keeps working, Close stays
// idempotent and Next after Close still returns io.EOF. The
// inspection is white-box on purpose: the retained references are
// driver internals, so the test asserts their release directly -
// deterministic, unlike a finalizer/GC-based check, which would
// depend on collector timing. On the unfixed code Close left every
// reference in place and this test fails on the first released-field
// assertion.
func TestFix25CloseReleasesOrderedBuffer(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(50)})
	c := &Conn{dir: dir}
	ctx := context.Background()
	dr := driverQuery(t, "fast", c, ctx, "SELECT row_order, body FROM logs WHERE sev = 'INFO' ORDER BY ts_ns DESC")
	r, ok := dr.(*Rows)
	if !ok {
		t.Fatalf("driver.Rows is %T, want *Rows", dr)
	}
	dest := make([]driver.Value, len(r.Columns()))
	n := 0
	for {
		err := r.Next(dest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		n++
	}
	if n != 50 {
		t.Fatalf("consumed %d rows, want 50", n)
	}
	// Sanity: before Close the heavy references are all in place.
	if len(r.buf) != 50 {
		t.Fatalf("buffered rows = %d, want 50 (test setup broken)", len(r.buf))
	}
	// Card 36 (R7): the INPUT references are already released at
	// input completion (clean EOF here) - the scanner is closed and
	// cleared and the reused candidate no longer pins the last
	// decoded record - while the evaluation state lives until Close.
	if r.scanner != nil {
		t.Errorf("after clean EOF: r.scanner still retained (input completion must release it, card 36 R7)")
	}
	if r.cand.recs[0] != nil || r.cand.recs[1] != nil {
		t.Errorf("after clean EOF: r.cand still pins a decoded record (input completion must clear it, card 36 R7)")
	}
	if r.ectx == nil || r.where == nil || r.plan == nil || r.ctx == nil || len(r.orderBy) == 0 {
		t.Fatal("test setup broken: expected non-nil evaluation state before Close")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The heavy references are released.
	if r.buf != nil {
		t.Errorf("after Close: r.buf still retains %d sorted rows", len(r.buf))
	}
	if r.ectx != nil {
		t.Errorf("after Close: r.ectx (evaluation state) still retained")
	}
	if r.where != nil {
		t.Errorf("after Close: r.where (predicate closures) still retained")
	}
	if r.orderBy != nil {
		t.Errorf("after Close: r.orderBy still retained")
	}
	if r.plan != nil {
		t.Errorf("after Close: r.plan still retained")
	}
	if r.scanner != nil {
		t.Errorf("after Close: r.scanner (line buffer + zstd decoder) still retained")
	}
	if r.cand.recs[0] != nil || r.cand.recs[1] != nil {
		t.Errorf("after Close: r.cand still pins a decoded record (card 36 R7)")
	}
	if r.ctx != nil {
		t.Errorf("after Close: r.ctx (query context) still retained")
	}
	// Metadata is preserved: Columns and the ColumnType* methods
	// keep answering after Close.
	cols := r.Columns()
	if len(cols) != 2 || cols[0] != "row_order" || cols[1] != "body" {
		t.Errorf("after Close: Columns() = %v, want [row_order body]", cols)
	}
	if got := r.ColumnTypeDatabaseTypeName(0); got != "BIGINT" {
		t.Errorf("after Close: ColumnTypeDatabaseTypeName(0) = %q, want BIGINT", got)
	}
	if got := r.ColumnTypeScanType(0); got != reflect.TypeOf(int64(0)) {
		t.Errorf("after Close: ColumnTypeScanType(0) = %v, want int64", got)
	}
	if nullable, ok := r.ColumnTypeNullable(1); !ok || !nullable {
		t.Errorf("after Close: ColumnTypeNullable(1) = %v,%v, want true,true (body is nullable)", nullable, ok)
	}
	// Idempotence and the post-Close Next contract are preserved.
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v, want nil (idempotent)", err)
	}
	if err := r.Next(dest); !errors.Is(err, io.EOF) {
		t.Errorf("Next after Close: %v, want io.EOF", err)
	}
}

// TestFix25CloseReleasesStreamingState pins the same release for a
// streaming (no ORDER BY) result: there is no row buffer, but the
// evaluation state, plan, scanner and context are released too.
func TestFix25CloseReleasesStreamingState(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(10)})
	c := &Conn{dir: dir}
	dr := driverQuery(t, "prepare", c, context.Background(), "SELECT row_order FROM logs WHERE sev = 'INFO'")
	r := dr.(*Rows)
	dest := make([]driver.Value, len(r.Columns()))
	if err := r.Next(dest); err != nil {
		t.Fatalf("first Next: %v", err)
	}
	if r.ectx == nil || r.where == nil || r.scanner == nil {
		t.Fatal("test setup broken: expected non-nil state before Close")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r.ectx != nil || r.where != nil || r.plan != nil || r.scanner != nil || r.ctx != nil {
		t.Errorf("after Close: streaming state still retained (ectx=%v where=%v plan=%v scanner=%v ctx=%v)",
			r.ectx != nil, r.where != nil, r.plan != nil, r.scanner != nil, r.ctx != nil)
	}
	if err := r.Next(dest); !errors.Is(err, io.EOF) {
		t.Errorf("Next after Close: %v, want io.EOF", err)
	}
}

// TestFix25ClosePreservesStickyError pins that the release keeps the
// sticky error and the exact post-Close Next semantics: before Close
// every later Next returns the sticky error; after Close Next returns
// io.EOF (the closed check precedes the error check - unchanged
// behavior), and the error itself is still recorded on the row set.
func TestFix25ClosePreservesStickyError(t *testing.T) {
	good := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR"}` + "\n"
	bad := `{"v":1,"signal":"log",` + "\n" // truncated JSON on line 2
	dir := writeRun(t, map[string]string{"log": good + bad})
	c := &Conn{dir: dir}
	dr := driverQuery(t, "fast", c, context.Background(), "SELECT row_order FROM logs")
	r := dr.(*Rows)
	dest := make([]driver.Value, len(r.Columns()))
	if err := r.Next(dest); err != nil {
		t.Fatalf("first Next: %v", err)
	}
	err := r.Next(dest)
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("second Next: err = %v, want a line-2 error", err)
	}
	sticky := r.err
	if sticky == nil {
		t.Fatal("test setup broken: no sticky error recorded")
	}
	// Sticky before Close.
	if err := r.Next(dest); err != sticky {
		t.Errorf("sticky Next before Close: err = %v, want the same error %v", err, sticky)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The sticky error survives the release...
	if r.err != sticky {
		t.Errorf("after Close: r.err = %v, want the preserved sticky error %v", r.err, sticky)
	}
	// ...and the post-Close Next contract is unchanged (io.EOF).
	if err := r.Next(dest); !errors.Is(err, io.EOF) {
		t.Errorf("Next after Close: %v, want io.EOF", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v, want nil", err)
	}
}

// ---------------------------------------------------------------------------
// README corrections: qualified names, Exec shapes, negative points,
// val:null vs wrong-typed val
// ---------------------------------------------------------------------------

// TestFix25QualifiedNamesAccepted pins the precise qualified-name
// rule (README correction of the old "qualified names are rejected"
// claim): a qualifier matching the FROM table (case-insensitive) is
// accepted in SELECT, WHERE and ORDER BY; any other qualifier is
// rejected as an unsupported feature. Exact row IDs and values are
// asserted on both paths, including the final Rows.Err.
func TestFix25QualifiedNamesAccepted(t *testing.T) {
	db := openFixture(t)
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			// Matching qualifier, in projection, WHERE and ORDER BY.
			res := fix24RunPath(t, db, path,
				"SELECT logs.row_order, logs.sev FROM logs WHERE logs.sev = 'ERROR' ORDER BY logs.row_order")
			if res.err != nil {
				t.Fatalf("qualified query: %v", res.err)
			}
			if len(res.rows) != 2 || res.rows[0][0] != int64(1) || res.rows[0][1] != "ERROR" ||
				res.rows[1][0] != int64(3) || res.rows[1][1] != "ERROR" {
				t.Errorf("qualified query rows = %v, want [[1 ERROR] [3 ERROR]]", res.rows)
			}
			// Case-insensitive qualifier.
			res = fix24RunPath(t, db, path, "SELECT LOGS.sev FROM logs ORDER BY row_order LIMIT 1")
			if res.err != nil {
				t.Fatalf("uppercase qualifier: %v", res.err)
			}
			if len(res.rows) != 1 || res.rows[0][0] != "ERROR" {
				t.Errorf("uppercase qualifier rows = %v, want [[ERROR]]", res.rows)
			}
			// Mismatched qualifier: rejected as unsupported.
			res = fix24RunPath(t, db, path, "SELECT spans.sev FROM logs")
			if res.err == nil || !errors.Is(res.err, ErrUnsupported) ||
				!strings.Contains(res.err.Error(), `qualified column name "spans.sev"`) {
				t.Errorf("mismatched qualifier: err = %v, want ErrUnsupported naming spans.sev", res.err)
			}
			// A two-level qualifier is rejected too.
			res = fix24RunPath(t, db, path, "SELECT a.logs.sev FROM logs")
			if res.err == nil || !errors.Is(res.err, ErrUnsupported) {
				t.Errorf("two-level qualifier: err = %v, want ErrUnsupported", res.err)
			}
		})
	}
}

// TestFix25ExecErrorShapes pins the actual Exec behavior (README
// correction of the old "Exec always gives the read-only error"
// claim): a non-SELECT statement fails at Prepare time with the
// unsupported-feature error, before Stmt.Exec ever runs, while a
// SELECT reaches Stmt.Exec and fails with ErrReadOnly. Nothing here
// indicates writes are possible: every shape is an error.
func TestFix25ExecErrorShapes(t *testing.T) {
	db := openFixture(t)
	// Non-SELECT: fails in Prepare (database/sql prepares first
	// because Conn implements no ExecerContext), with the
	// unsupported-feature error - NOT ErrReadOnly.
	for _, q := range []string{"DELETE FROM logs", "UPDATE logs SET sev = 'X'", "INSERT INTO logs (ts_ns) VALUES (1)"} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("db.Exec(%q): succeeded, want an error", q)
		} else if errors.Is(err, ErrReadOnly) {
			t.Errorf("db.Exec(%q): err = %v, want the Prepare-time unsupported-feature error, not ErrReadOnly", q, err)
		} else if !errors.Is(err, ErrUnsupported) {
			t.Errorf("db.Exec(%q): err = %v, want ErrUnsupported", q, err)
		}
		if _, err := db.Prepare(q); err == nil || !errors.Is(err, ErrUnsupported) {
			t.Errorf("db.Prepare(%q): err = %v, want ErrUnsupported at Prepare time", q, err)
		}
	}
	// SELECT: Prepare succeeds, Stmt.Exec fails with ErrReadOnly.
	if _, err := db.Exec("SELECT row_order FROM logs"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("db.Exec(SELECT): err = %v, want ErrReadOnly", err)
	}
	stmt, err := db.Prepare("SELECT row_order FROM logs")
	if err != nil {
		t.Fatalf("Prepare(SELECT): %v", err)
	}
	defer stmt.Close()
	if _, err := stmt.Exec(); !errors.Is(err, ErrReadOnly) {
		t.Errorf("stmt.Exec(SELECT): err = %v, want ErrReadOnly", err)
	}
	// Transactions are refused the same way.
	if _, err := db.Begin(); !errors.Is(err, ErrReadOnly) {
		t.Errorf("db.Begin: err = %v, want ErrReadOnly", err)
	}
}

// fix25MetricLine builds one synthetic metric NDJSON line with the
// given name and extra fields (each starting with a comma).
func fix25MetricLine(name, ts, extra string) string {
	return `{"v":1,"signal":"metric","ts":"` + ts + `","res":{},"attr":{},"name":"` + name +
		`","kind":"gauge","unit":"1"` + extra + `}` + "\n"
}

// TestFix25NegativeValIntBind pins how to query negative metric
// points (README correction): a unary minus literal (val_int = -7)
// falls outside the expression whitelist and is rejected at planning,
// while a signed int64 argument (val_int = ?) binds and matches.
func TestFix25NegativeValIntBind(t *testing.T) {
	dir := writeRun(t, map[string]string{"metric": fix25MetricLine("neg", "1797076800000001001", `,"val":"-7"`) +
		fix25MetricLine("pos", "1797076800000001002", `,"val":"5"`)})
	db := openDir(t, dir)
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			// The unary minus literal is outside the whitelist.
			res := fix24RunPath(t, db, path, "SELECT name FROM metrics WHERE val_int = -7")
			if res.err == nil || !errors.Is(res.err, ErrUnsupported) ||
				!strings.Contains(res.err.Error(), "unary expressions") {
				t.Errorf("val_int = -7: err = %v, want ErrUnsupported (unary expressions)", res.err)
			}
			// The signed int64 argument works, exact rows on both paths.
			res = fix24RunPath(t, db, path, "SELECT name FROM metrics WHERE val_int = ? ORDER BY row_order", int64(-7))
			if res.err != nil {
				t.Fatalf("val_int = ? (-7): %v", res.err)
			}
			if len(res.rows) != 1 || res.rows[0][0] != "neg" {
				t.Errorf("val_int = ? (-7) rows = %v, want [[neg]]", res.rows)
			}
			// Positive control and a negative range bound.
			res = fix24RunPath(t, db, path, "SELECT name FROM metrics WHERE val_int = ? ORDER BY row_order", int64(5))
			if res.err != nil || len(res.rows) != 1 || res.rows[0][0] != "pos" {
				t.Errorf("val_int = ? (5): rows = %v, err = %v, want [[pos]]", res.rows, res.err)
			}
			res = fix24RunPath(t, db, path, "SELECT name FROM metrics WHERE val_int > ? ORDER BY row_order", int64(-10))
			if res.err != nil || len(res.rows) != 2 || res.rows[0][0] != "neg" || res.rows[1][0] != "pos" {
				t.Errorf("val_int > ? (-10): rows = %v, err = %v, want [[neg] [pos]]", res.rows, res.err)
			}
		})
	}
}

// TestFix25ValNullVsWrongTyped pins the val:null vs wrong-typed-val
// distinction (README correction): a distribution point and an
// explicit JSON null val read as all three val_* columns NULL with no
// error, while a wrong-typed val fails LAZILY - only when a val_*
// column is read, naming file and line; selecting other columns of
// the same row succeeds.
func TestFix25ValNullVsWrongTyped(t *testing.T) {
	dir := writeRun(t, map[string]string{"metric": fix25MetricLine("hist", "1797076800000001001", `,"histogram":{"count":"3","bucketCounts":["1","2"]}`) +
		fix25MetricLine("nullval", "1797076800000001002", `,"val":null`) +
		fix25MetricLine("badval", "1797076800000001003", `,"val":true`)})
	db := openDir(t, dir)
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			// Distribution point: all three val_* NULL, no error.
			res := fix24RunPath(t, db, path,
				"SELECT val_int, val_double, val_text FROM metrics WHERE name = 'hist'")
			if res.err != nil {
				t.Fatalf("distribution point val_*: %v", res.err)
			}
			if len(res.rows) != 1 || res.rows[0][0] != nil || res.rows[0][1] != nil || res.rows[0][2] != nil {
				t.Errorf("distribution point val_* = %v, want one all-NULL row", res.rows)
			}
			// Explicit JSON null val: same all-NULL reading.
			res = fix24RunPath(t, db, path,
				"SELECT val_int, val_double, val_text FROM metrics WHERE name = 'nullval'")
			if res.err != nil {
				t.Fatalf("explicit null val: %v", res.err)
			}
			if len(res.rows) != 1 || res.rows[0][0] != nil || res.rows[0][1] != nil || res.rows[0][2] != nil {
				t.Errorf("explicit null val val_* = %v, want one all-NULL row", res.rows)
			}
			// Wrong-typed val, val_* column read: the query plans and
			// starts, the error fires during iteration (lazy), naming
			// file and line, and is the final Rows.Err.
			res = fix24RunPath(t, db, path, "SELECT val_int FROM metrics WHERE name = 'badval'")
			if res.err == nil {
				t.Fatal("wrong-typed val read: succeeded, want a lazy error")
			}
			if !strings.Contains(res.err.Error(), "metrics.ndjson.zst: line 3") ||
				!strings.Contains(res.err.Error(), "metric point val is bool") {
				t.Errorf("wrong-typed val error = %q, want file+line 3 and the val typing message", res.err)
			}
			// Wrong-typed val, other columns only: no error - the
			// typing is lazy per column read.
			res = fix24RunPath(t, db, path, "SELECT name, kind FROM metrics WHERE name = 'badval'")
			if res.err != nil {
				t.Fatalf("wrong-typed val, non-val columns: %v", res.err)
			}
			if len(res.rows) != 1 || res.rows[0][0] != "badval" || res.rows[0][1] != "gauge" {
				t.Errorf("wrong-typed val, non-val columns: rows = %v, want [[badval gauge]]", res.rows)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// OTLP oracle blob-comparison rules (review coverage item 3), unit level
// ---------------------------------------------------------------------------

// TestFix25BlobPresenceRules pins the tightened distribution-blob
// comparison (roundtrip_card20_test.go): presence-tracked fields
// (histogram/exponential_histogram sum, min, max) must be present and
// equal even when zero - dropping an explicitly recorded histogram
// min of zero loses information - while fields whose absence is
// really equivalent (scale, zeroThreshold, count "0", summary sum)
// may be omitted when default, and no field may be invented. The
// test drives rtColEqual, whose signature is unchanged from the
// unfixed oracle, so it compiles and FAILS there (the old rule let a
// zero min/max/sum be omitted and treated the string "0" as
// non-default). The dtel behaviors cited are verified empirically
// against the installed binary (see doc/07 D77).
func TestFix25BlobPresenceRules(t *testing.T) {
	num := func(s string) json.Number { return json.Number(s) }
	cases := []struct {
		name     string
		col      string
		expected map[string]any
		actual   map[string]any
		want     bool
	}{
		{"histogram min zero must be kept", "histogram",
			map[string]any{"min": num("0")}, map[string]any{}, false},
		{"histogram min zero present and equal", "histogram",
			map[string]any{"min": num("0")}, map[string]any{"min": num("0")}, true},
		{"histogram max zero must be kept", "histogram",
			map[string]any{"max": num("0")}, map[string]any{}, false},
		{"histogram sum zero must be kept", "histogram",
			map[string]any{"sum": num("0")}, map[string]any{}, false},
		{"exponential histogram min zero must be kept", "exponential_histogram",
			map[string]any{"min": num("0")}, map[string]any{}, false},
		{"exponential histogram sum zero must be kept", "exponential_histogram",
			map[string]any{"sum": num("0")}, map[string]any{}, false},
		{"scale zero may be omitted", "exponential_histogram",
			map[string]any{"scale": num("0")}, map[string]any{}, true},
		{"zeroThreshold zero may be omitted", "exponential_histogram",
			map[string]any{"zeroThreshold": num("0")}, map[string]any{}, true},
		{"count string zero may be omitted", "histogram",
			map[string]any{"count": "0"}, map[string]any{}, true},
		{"summary sum zero may be omitted", "summary",
			map[string]any{"sum": num("0")}, map[string]any{}, true},
		{"non-default field must be present", "histogram",
			map[string]any{"min": num("1.5")}, map[string]any{}, false},
		{"default field present but unequal fails", "exponential_histogram",
			map[string]any{"scale": num("0")}, map[string]any{"scale": num("1")}, false},
		{"invented field fails", "histogram",
			map[string]any{"min": num("0")}, map[string]any{"min": num("0"), "bogus": num("1")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := rtColEqual(rtCol{tc.col, rtBlob}, tc.expected, tc.actual)
			if got != tc.want {
				t.Errorf("rtColEqual(%s, %v, %v) = %v, want %v", tc.col, tc.expected, tc.actual, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// database/sql-level Close smoke test (the white-box tests above are
// driver-level; this one proves the release does not disturb the
// database/sql contract on either path)
// ---------------------------------------------------------------------------

// TestFix25CloseThroughDatabaseSQL pins that after the card-25 Close
// change a database/sql caller still sees: stable Columns after
// Close, io.EOF-exactly end of data, idempotent Close and a working
// re-query on the same handle, on both paths.
func TestFix25CloseThroughDatabaseSQL(t *testing.T) {
	db := openFixture(t)
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			res := fix24RunPath(t, db, path, "SELECT row_order, sev FROM logs ORDER BY row_order DESC LIMIT 2")
			if res.err != nil {
				t.Fatalf("query: %v", res.err)
			}
			if len(res.rows) != 2 || res.rows[0][0] != int64(3) || res.rows[1][0] != int64(2) {
				t.Errorf("rows = %v, want [[3 ...] [2 ...]]", res.rows)
			}
			// The handle keeps working after the row set was closed.
			// Card 32: count(*) is inside the subset since doc/16,
			// so the still-unsupported probe query is DISTINCT.
			res = fix24RunPath(t, db, path, "SELECT DISTINCT sev FROM logs")
			if res.err == nil || !errors.Is(res.err, ErrUnsupported) {
				t.Errorf("re-query after Close: err = %v, want ErrUnsupported (DISTINCT is outside the subset)", res.err)
			}
			res = fix24RunPath(t, db, path, "SELECT row_order FROM logs ORDER BY row_order LIMIT 1")
			if res.err != nil || len(res.rows) != 1 || res.rows[0][0] != int64(1) {
				t.Errorf("re-query after Close: rows = %v, err = %v, want [[1]]", res.rows, res.err)
			}
		})
	}
}

// ensure the sql import is used even if test bodies change
var _ = sql.Open
