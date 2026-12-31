package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Card 14 (suite layer 2; csvq-driver + stdlib fakedb_test.go
// patterns, doc/09 sec 2/5): end-to-end driver-semantics tests. Every
// test goes through sql.Open("dtel", dir) and database/sql - never
// internal driver calls. Cancellation is covered by card 11
// (query_card11_test.go) and is deliberately not duplicated here.
// Everything runs under -race.

// TestE2ERowsColumnsStable pins that Rows.Columns returns identical
// results across calls and stays stable for the whole query lifetime
// (doc/01 sec 6 gotcha 3): before the first Next, after every Next,
// after EOF, and across two independent queries of the same shape.
func TestE2ERowsColumnsStable(t *testing.T) {
	db := openFixture(t)
	r, err := db.Query("SELECT * FROM logs")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r.Close()
	want := []string{"run_id", "row_order", "ts_ns", "service", "sev", "trace_id", "span_id", "body", "res", "attr",
		"sev_num", "name", "scope"}
	first, err := r.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	if !slices.Equal(first, want) {
		t.Fatalf("Columns = %v, want %v", first, want)
	}
	check := func(when string) {
		t.Helper()
		cols, err := r.Columns()
		if err != nil {
			t.Fatalf("Columns %s: %v", when, err)
		}
		if !slices.Equal(cols, first) {
			t.Errorf("Columns %s = %v, want stable %v", when, cols, first)
		}
	}
	check("before first Next")
	n := 0
	for r.Next() {
		n++
		check(fmt.Sprintf("after Next %d", n))
		// 13 columns since card 19 appended sev_num, name, scope.
		var vals [13]any
		dest := make([]any, 13)
		for i := range dest {
			dest[i] = &vals[i]
		}
		if err := r.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	if n != 3 {
		t.Errorf("iterated %d rows, want 3", n)
	}
	// After EOF database/sql has auto-closed the Rows and gates
	// Columns with its own "sql: Rows are closed" error - the query
	// lifetime has ended. The driver's Columns itself is stable (it
	// returns the construction-time slice); the gate is database/sql's
	// close handling, pinned here so it is not mistaken for driver
	// instability.
	if _, err := r.Columns(); err == nil || !strings.Contains(err.Error(), "Rows are closed") {
		t.Errorf("Columns after EOF: err = %v, want database/sql's Rows-are-closed gate", err)
	}

	// A second query of the same shape reports the same columns, and a
	// column-list query reports exactly its list.
	r2, err := db.Query("SELECT * FROM logs")
	if err != nil {
		t.Fatalf("second Query: %v", err)
	}
	defer r2.Close()
	cols2, err := r2.Columns()
	if err != nil {
		t.Fatalf("second Columns: %v", err)
	}
	if !slices.Equal(cols2, first) {
		t.Errorf("second query Columns = %v, want %v", cols2, first)
	}
	r3, err := db.Query("SELECT ts_ns, sev FROM logs")
	if err != nil {
		t.Fatalf("third Query: %v", err)
	}
	defer r3.Close()
	cols3, err := r3.Columns()
	if err != nil {
		t.Fatalf("third Columns: %v", err)
	}
	if !slices.Equal(cols3, []string{"ts_ns", "sev"}) {
		t.Errorf("column-list Columns = %v, want [ts_ns sev]", cols3)
	}
}

// TestE2ERowsCloseIdempotent pins that Rows.Close is idempotent
// through database/sql (doc/01 sec 6 gotcha 4): a second Close returns
// nil, and Next after Close returns false with a nil Err - whether the
// close happens at EOF, early, or twice in a row.
func TestE2ERowsCloseIdempotent(t *testing.T) {
	db := openFixture(t)

	t.Run("close_at_eof_twice", func(t *testing.T) {
		r, err := db.Query("SELECT * FROM logs")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		for r.Next() {
		}
		if err := r.Err(); err != nil {
			t.Fatalf("Rows.Err: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("first Close: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("second Close: %v, want nil (idempotent)", err)
		}
		if r.Next() {
			t.Error("Next after Close returned true, want false")
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err after Close: %v, want nil", err)
		}
	})

	t.Run("early_close_twice", func(t *testing.T) {
		r, err := db.Query("SELECT * FROM logs")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		if !r.Next() {
			t.Fatal("expected a first row")
		}
		if err := r.Close(); err != nil {
			t.Errorf("early Close: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("second early Close: %v, want nil (idempotent)", err)
		}
		if r.Next() {
			t.Error("Next after early Close returned true, want false")
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err after early Close: %v, want nil", err)
		}
	})
}

// TestE2ENextEOFExact pins that iteration ends with a clean EOF
// exactly at end of data (doc/01 sec 6 gotcha 2): through database/sql
// that means Next returns false exactly after the last row and Rows.Err
// stays nil - io.EOF is the termination signal, never an error - on
// the streaming path, the ORDER BY path, the LIMIT early-stop path and
// an empty result, whether iterating with a Next loop or with Scan.
func TestE2ENextEOFExact(t *testing.T) {
	db := openFixture(t)

	t.Run("explicit_next_calls", func(t *testing.T) {
		r, err := db.Query("SELECT * FROM logs")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		for i := 1; i <= 3; i++ {
			if !r.Next() {
				t.Fatalf("Next %d returned false, want true (fixture has 3 logs)", i)
			}
		}
		if r.Next() {
			t.Error("Next 4 returned true, want false (EOF exactly at end)")
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err after EOF: %v, want nil (clean EOF, not an error)", err)
		}
		if r.Next() {
			t.Error("Next after EOF returned true, want false (stays at EOF)")
		}
	})

	t.Run("scan_loop", func(t *testing.T) {
		r, err := db.Query("SELECT ts_ns FROM logs")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		n := 0
		for r.Next() {
			var ts int64
			if err := r.Scan(&ts); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			n++
		}
		if n != 3 {
			t.Errorf("scanned %d rows, want 3", n)
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err: %v, want nil", err)
		}
	})

	t.Run("order_by_path", func(t *testing.T) {
		r, err := db.Query("SELECT ts_ns FROM logs ORDER BY ts_ns DESC")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		n := 0
		for r.Next() {
			n++
		}
		if n != 3 {
			t.Errorf("ORDER BY iterated %d rows, want 3", n)
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err: %v, want nil", err)
		}
		if r.Next() {
			t.Error("Next after ordered EOF returned true, want false")
		}
	})

	t.Run("limit_early_stop", func(t *testing.T) {
		// LIMIT without ORDER BY stops the scan early (D19); the row
		// set still terminates with a clean EOF after exactly n rows.
		r, err := db.Query("SELECT * FROM logs LIMIT 2")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		n := 0
		for r.Next() {
			n++
		}
		if n != 2 {
			t.Errorf("LIMIT 2 iterated %d rows, want 2", n)
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err: %v, want nil", err)
		}
	})

	t.Run("empty_result", func(t *testing.T) {
		r, err := db.Query("SELECT * FROM logs WHERE sev = 'NOSUCH'")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		if r.Next() {
			t.Error("first Next on empty result returned true, want false")
		}
		if err := r.Err(); err != nil {
			t.Errorf("Err on empty result: %v, want nil", err)
		}
	})
}

// TestE2EDestBytesReuse pins the dest-slice reuse gotcha (doc/01 sec 6
// gotcha 1) through database/sql: bytes scanned from a []byte
// destination of an earlier row must not be clobbered by advancing to
// the next row. The driver emits TEXT columns as immutable strings
// (D14), so database/sql copies on every Scan into *[]byte
// (convert.go: []byte(s)) and no retained slice can alias a reused
// driver buffer. (sql.RawBytes is stdlib-documented as valid only
// until the next Next - it aliases database/sql's own reusable buffer -
// so it is deliberately not asserted here.)
func TestE2EDestBytesReuse(t *testing.T) {
	db := openFixture(t)
	r, err := db.Query("SELECT body FROM logs ORDER BY row_order")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r.Close()

	if !r.Next() {
		t.Fatal("expected row 1")
	}
	var first []byte
	if err := r.Scan(&first); err != nil {
		t.Fatalf("Scan row 1: %v", err)
	}
	if !r.Next() {
		t.Fatal("expected row 2")
	}
	var second []byte
	if err := r.Scan(&second); err != nil {
		t.Fatalf("Scan row 2: %v", err)
	}
	// Advancing must not have clobbered the first row's bytes.
	if string(first) != `"Payment timeout"` {
		t.Errorf("row 1 bytes after advancing = %q, want %q (clobbered?)", first, `"Payment timeout"`)
	}
	if string(second) != `"Payment retry scheduled"` {
		t.Errorf("row 2 bytes = %q, want %q", second, `"Payment retry scheduled"`)
	}

	// Same check with one REUSED destination variable across rows: the
	// slice kept from row 1 must stay intact after row 2 is scanned
	// into the same variable.
	r2, err := db.Query("SELECT attr FROM logs ORDER BY row_order")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r2.Close()
	var reused []byte
	if !r2.Next() {
		t.Fatal("expected row 1")
	}
	if err := r2.Scan(&reused); err != nil {
		t.Fatalf("Scan row 1: %v", err)
	}
	kept := reused
	if !r2.Next() {
		t.Fatal("expected row 2")
	}
	if err := r2.Scan(&reused); err != nil {
		t.Fatalf("Scan row 2: %v", err)
	}
	if string(kept) != `{"attempt":9007199254740993,"retry":true}` {
		t.Errorf("kept row 1 slice after reuse = %q, want the 2^53+1 attr intact", kept)
	}
	if string(reused) != `{}` {
		t.Errorf("reused dest after row 2 = %q, want {}", reused)
	}
}

// TestE2EPingMatrix is the Ping accept/refuse matrix through
// db.PingContext end to end (card 9's TestPingAccept/TestPingRefuse
// redone at the database/sql front door, plus the lazy-Open and
// file-DSN cases): the sealed fixture accepts; an unsealed directory,
// a nonexistent directory, a directory with the 'incomplete' marker
// and a DSN naming a regular file refuse with clear errors that are
// NOT driver.ErrBadConn (a bad DSN, not a broken connection, D28).
// sql.Open itself stays lazy and succeeds on all of them (doc/01 sec 6
// gotcha 11) - the refusal surfaces at Ping/Query time.
func TestE2EPingMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("accept_sealed_fixture", func(t *testing.T) {
		db := openFixture(t)
		if err := db.PingContext(ctx); err != nil {
			t.Errorf("PingContext on sealed fixture: %v, want nil", err)
		}
	})

	refuse := []struct {
		name string
		dir  func(t *testing.T) string
		want []string
	}{
		{
			name: "unsealed directory",
			dir:  func(t *testing.T) string { return t.TempDir() },
			want: []string{"not a sealed dtel run directory", "manifest.json is missing"},
		},
		{
			name: "nonexistent directory",
			dir: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "nosuch")
			},
			want: []string{"open run"},
		},
		{
			name: "incomplete marker",
			dir: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "incomplete"), []byte("true\n"), 0o644); err != nil {
					t.Fatalf("write incomplete marker: %v", err)
				}
				return dir
			},
			want: []string{"manifest.json is missing", "'incomplete' marker is present"},
		},
		{
			name: "dsn names a regular file",
			dir: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "afile")
				if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
					t.Fatalf("write file: %v", err)
				}
				return path
			},
			want: []string{"not a directory"},
		},
	}
	for _, tc := range refuse {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			dir := tc.dir(t)
			// sql.Open is lazy: it must succeed even on a bad DSN.
			db, err := sql.Open("dtel", dir)
			if err != nil {
				t.Fatalf("sql.Open (lazy) on %q: %v, want nil", dir, err)
			}
			defer db.Close()
			err = db.PingContext(ctx)
			if err == nil {
				t.Fatal("PingContext: expected refusal, got nil")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("PingContext error %q does not contain %q", err, w)
				}
			}
			if errors.Is(err, driver.ErrBadConn) {
				t.Errorf("PingContext error must not be driver.ErrBadConn (bad DSN, not a broken conn, D28): %v", err)
			}
			// The same clear refusal surfaces when a query runs.
			if _, qerr := db.Query("SELECT * FROM logs"); qerr == nil || !strings.Contains(qerr.Error(), tc.want[0]) {
				t.Errorf("Query on refused dir: err = %v, want it to contain %q", qerr, tc.want[0])
			}
		})
	}
}

// TestE2EScanConversions is the scan conversion matrix through
// database/sql for every column type of the logs table (TEXT,
// BIGINT/INT, set and NULL): each column scans into *int64, *string,
// *[]byte, *sql.NullString, *sql.NullInt64 and *any with the value or
// the clear conversion error database/sql documents (doc/01 sec 3.3;
// decision D42 pins the same contract at layer 1). Card 19 added the
// INT column sev_num (scan-type-identical to BIGINT, D27) and the
// TEXT columns name and scope to the matrix.
func TestE2EScanConversions(t *testing.T) {
	db := openFixture(t)
	selectCol := func(col string, rowOrder int) string {
		return fmt.Sprintf("SELECT %s FROM logs WHERE row_order = %d", col, rowOrder)
	}

	// TEXT columns, row 1 (all fields set): *string, *[]byte, *any and
	// *sql.NullString carry the exact value; *int64 and
	// *sql.NullInt64 fail with a clear parse error (the values are not
	// numeric strings).
	textCols := []struct {
		col  string
		want string
	}{
		{"run_id", "sealed-logs-spans-metrics"},
		{"service", "checkout"},
		{"sev", "ERROR"},
		{"trace_id", "abcdef0123456789abcdef0123456789"},
		{"span_id", "1234567890abcdef"},
		{"body", `"Payment timeout"`},
		{"res", `{"host.name":"ci-runner-1","service.name":"checkout"}`},
		{"attr", `{"attempt":9007199254740993,"retry":true}`},
		{"scope", "billing"},
	}
	for _, tc := range textCols {
		t.Run("text_"+tc.col, func(t *testing.T) {
			q := selectCol(tc.col, 1)
			var s string
			queryOne(t, db, q, &s)
			if s != tc.want {
				t.Errorf("*string = %q, want %q", s, tc.want)
			}
			var b []byte
			queryOne(t, db, q, &b)
			if string(b) != tc.want {
				t.Errorf("*[]byte = %q, want %q", b, tc.want)
			}
			var a any
			queryOne(t, db, q, &a)
			if a != tc.want {
				t.Errorf("*any = %v (%T), want string %q", a, a, tc.want)
			}
			var ns sql.NullString
			queryOne(t, db, q, &ns)
			if !ns.Valid || ns.String != tc.want {
				t.Errorf("*sql.NullString = %+v, want valid %q", ns, tc.want)
			}
			var n int64
			if err := queryOneErr(t, db, q, &n); err == nil {
				t.Errorf("*int64 on TEXT column: expected a parse error, got nil (value %d)", n)
			}
			var ni sql.NullInt64
			if err := queryOneErr(t, db, q, &ni); err == nil {
				t.Errorf("*sql.NullInt64 on TEXT column: expected a parse error, got nil (value %+v)", ni)
			}
		})
	}

	// BIGINT/INT columns, row 1: *int64, *any and *sql.NullInt64 carry
	// the exact int64; *string, *[]byte and *sql.NullString carry its
	// decimal digits.
	bigintCols := []struct {
		col  string
		want int64
	}{
		{"row_order", 1},
		{"ts_ns", 1797076800000000001},
		{"sev_num", 17},
	}
	for _, tc := range bigintCols {
		t.Run("bigint_"+tc.col, func(t *testing.T) {
			q := selectCol(tc.col, 1)
			wantStr := fmt.Sprintf("%d", tc.want)
			var n int64
			queryOne(t, db, q, &n)
			if n != tc.want {
				t.Errorf("*int64 = %d, want %d", n, tc.want)
			}
			var a any
			queryOne(t, db, q, &a)
			if a != tc.want {
				t.Errorf("*any = %v (%T), want int64(%d)", a, a, tc.want)
			}
			var ni sql.NullInt64
			queryOne(t, db, q, &ni)
			if !ni.Valid || ni.Int64 != tc.want {
				t.Errorf("*sql.NullInt64 = %+v, want valid %d", ni, tc.want)
			}
			var s string
			queryOne(t, db, q, &s)
			if s != wantStr {
				t.Errorf("*string = %q, want decimal %q", s, wantStr)
			}
			var b []byte
			queryOne(t, db, q, &b)
			if string(b) != wantStr {
				t.Errorf("*[]byte = %q, want decimal %q", b, wantStr)
			}
			var ns sql.NullString
			queryOne(t, db, q, &ns)
			if !ns.Valid || ns.String != wantStr {
				t.Errorf("*sql.NullString = %+v, want valid %q", ns, wantStr)
			}
		})
	}

	// NULL columns, row 2 (trace_id, span_id and name are absent; the
	// fixture logs carry no eventName, so name is NULL on every row):
	// the Null* scanners report invalid without error, *any yields nil,
	// *[]byte yields a nil slice, and *string/*int64 fail with stdlib's
	// clear converting-NULL error.
	for _, col := range []string{"trace_id", "span_id", "name"} {
		t.Run("null_"+col, func(t *testing.T) {
			q := selectCol(col, 2)
			var ns sql.NullString
			queryOne(t, db, q, &ns)
			if ns.Valid {
				t.Errorf("*sql.NullString = %+v, want invalid (NULL)", ns)
			}
			var ni sql.NullInt64
			queryOne(t, db, q, &ni)
			if ni.Valid {
				t.Errorf("*sql.NullInt64 = %+v, want invalid (NULL)", ni)
			}
			var a any
			queryOne(t, db, q, &a)
			if a != nil {
				t.Errorf("*any = %v (%T), want nil", a, a)
			}
			var b []byte
			queryOne(t, db, q, &b)
			if b != nil {
				t.Errorf("*[]byte = %q, want nil slice", b)
			}
			var s string
			if err := queryOneErr(t, db, q, &s); err == nil || !strings.Contains(err.Error(), "converting NULL") {
				t.Errorf("*string on NULL: err = %v, want a converting-NULL error", err)
			}
			var n int64
			if err := queryOneErr(t, db, q, &n); err == nil || !strings.Contains(err.Error(), "converting NULL") {
				t.Errorf("*int64 on NULL: err = %v, want a converting-NULL error", err)
			}
		})
	}
}

// TestE2EUnsupportedFeatureShape pins that unsupported-feature errors
// surface through db.Query with the expected message shape
// ("dtelsql: unsupported feature: <feature>", errors.Is(err,
// ErrUnsupported)) - identically on the QueryerContext fast path
// (which declines with ErrSkip and lets the prepare fallback surface
// the planning error, D24) and on db.Prepare (eager planning, D18) -
// while semantic name errors stay plain, non-ErrUnsupported errors,
// and the read-only refusals keep their own sentinel and message.
func TestE2EUnsupportedFeatureShape(t *testing.T) {
	db := openFixture(t)
	const prefix = "dtelsql: unsupported feature: "

	cases := []struct {
		query   string
		feature string
	}{
		{"SELECT * FROM logs a JOIN logs b ON a.sev = b.sev", "JOIN"},
		// Card 32: GROUP BY/HAVING are no longer blanket-rejected;
		// SELECT * inside an aggregate query still fails with the
		// narrow path's message, and an unsupported aggregate type
		// stays rejected by default (doc/16).
		{"SELECT * FROM logs GROUP BY sev", "SELECT * in an aggregate query"},
		{"SELECT std(ts_ns) FROM logs", "aggregate std(ts_ns)"},
		{"DELETE FROM logs", "DELETE statements"},
		{"SELECT DISTINCT sev FROM logs", "DISTINCT"},
		{"SELECT * FROM (SELECT * FROM logs) x", "subqueries"},
		{"SELECT * FROM logs LIMIT 1 OFFSET 2", "LIMIT ... OFFSET"},
		{"SELECT * FROM logs WHERE sev = :myvar", "named bind variable"},
		// Card 38: binary + - * / in WHERE is now ACCEPTED (pinned by
		// the card-38 tests); DIV stays rejected.
		{"SELECT * FROM logs WHERE ts_ns DIV 2 > 5", "arithmetic operator DIV"},
		{"SELECT sev AS s FROM logs", "column aliases"},
	}
	for _, tc := range cases {
		t.Run(tc.feature, func(t *testing.T) {
			// Through db.Query: the fast path declines and the prepare
			// fallback surfaces the planning error (D24).
			_, err := db.Query(tc.query)
			if err == nil {
				t.Fatalf("db.Query(%q): expected error, got nil", tc.query)
			}
			if !errors.Is(err, ErrUnsupported) {
				t.Errorf("db.Query(%q): error is not ErrUnsupported: %v", tc.query, err)
			}
			if !strings.HasPrefix(err.Error(), prefix) {
				t.Errorf("db.Query(%q): error %q does not have prefix %q", tc.query, err, prefix)
			}
			if !strings.Contains(err.Error(), tc.feature) {
				t.Errorf("db.Query(%q): error %q does not name feature %q", tc.query, err, tc.feature)
			}
			// Through db.Prepare: eager planning fails with the SAME
			// error string (D18) - one error source on both paths.
			_, perr := db.Prepare(tc.query)
			if perr == nil {
				t.Fatalf("db.Prepare(%q): expected error, got nil", tc.query)
			}
			if perr.Error() != err.Error() {
				t.Errorf("path mismatch: Query err %q vs Prepare err %q", err, perr)
			}
		})
	}

	t.Run("unknown_names_are_plain_errors", func(t *testing.T) {
		if _, err := db.Query("SELECT * FROM runs"); err == nil ||
			!strings.HasPrefix(err.Error(), "dtelsql: unknown table") || errors.Is(err, ErrUnsupported) {
			t.Errorf("unknown table: err = %v, want a plain dtelsql: unknown table error", err)
		}
		if _, err := db.Query("SELECT nosuch FROM logs"); err == nil ||
			!strings.HasPrefix(err.Error(), "dtelsql: unknown column") || errors.Is(err, ErrUnsupported) {
			t.Errorf("unknown column: err = %v, want a plain dtelsql: unknown column error", err)
		}
	})

	t.Run("read_only_refusals", func(t *testing.T) {
		// A supported SELECT through Exec reaches Stmt.Exec, which
		// refuses with the read-only sentinel; Begin refuses likewise.
		if _, err := db.Exec("SELECT * FROM logs"); !errors.Is(err, ErrReadOnly) {
			t.Errorf("db.Exec(SELECT): err = %v, want ErrReadOnly", err)
		} else if !strings.HasPrefix(err.Error(), "dtelsql: read-only driver") {
			t.Errorf("db.Exec(SELECT): error %q has unexpected shape", err)
		}
		if _, err := db.Begin(); !errors.Is(err, ErrReadOnly) {
			t.Errorf("db.Begin: err = %v, want ErrReadOnly", err)
		}
	})
}

// TestE2EMultiFrameQuery pins that row iteration through database/sql
// crosses zstd frame boundaries transparently: every row of a
// multi-frame signal file is returned, in capture order, with dense
// row_order - on the streaming path and on the ORDER BY path (fixture
// generated in-test per decision D39; the scanner-level order check is
// card 13's TestRobustMultiFrame).
func TestE2EMultiFrameQuery(t *testing.T) {
	const total = 2000
	var b strings.Builder
	for i := 0; i < total; i++ {
		fmt.Fprintf(&b, "{\"v\":1,\"signal\":\"log\",\"ts\":\"%d\",\"res\":{},\"attr\":{},\"sev\":\"INFO\",\"body\":\"row %d\"}\n",
			1797076800000000000+i, i)
	}
	frames := chunkLines(b.String(), 64<<10)
	if len(frames) < 3 {
		t.Fatalf("test setup: content spans only %d frame(s), want several", len(frames))
	}
	dir := writeRunFrames(t, "log", frames)
	if n := countZstdFrames(t, dir, "logs.ndjson.zst"); n < len(frames) {
		t.Fatalf("frame magic count = %d, want >= %d", n, len(frames))
	}
	db := openDir(t, dir)

	t.Run("streaming", func(t *testing.T) {
		r, err := db.Query("SELECT row_order, body FROM logs")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		n := 0
		for r.Next() {
			var order int64
			var body string
			if err := r.Scan(&order, &body); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			n++
			if order != int64(n) {
				t.Fatalf("row %d: row_order = %d, want dense %d (order across frames)", n, order, n)
			}
			if body != fmt.Sprintf("\"row %d\"", n-1) {
				t.Fatalf("row %d: body = %q", n, body)
			}
		}
		if err := r.Err(); err != nil {
			t.Fatalf("Rows.Err: %v", err)
		}
		if n != total {
			t.Errorf("iterated %d rows across %d frames, want %d", n, len(frames), total)
		}
	})

	t.Run("order_by", func(t *testing.T) {
		// The buffered ORDER BY path also reads every frame: the five
		// newest rows come back first, newest first.
		r, err := db.Query("SELECT row_order FROM logs ORDER BY ts_ns DESC LIMIT 5")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		var got []int64
		for r.Next() {
			var order int64
			if err := r.Scan(&order); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			got = append(got, order)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("Rows.Err: %v", err)
		}
		want := []int64{2000, 1999, 1998, 1997, 1996}
		if !slices.Equal(got, want) {
			t.Errorf("ORDER BY ts_ns DESC LIMIT 5 = %v, want %v", got, want)
		}
	})
}
