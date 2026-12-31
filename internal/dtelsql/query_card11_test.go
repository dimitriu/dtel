package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
)

// Card 11 (audit R35): context cancellation on the prepare path.
// Stmt implements driver.StmtQueryContext so the prepare fallback path
// carries the real query ctx into the scan loops, exactly like the
// QueryerContext fast path (decision D35). These tests pin mid-scan
// cancellation on BOTH paths, including the ORDER BY case where the
// whole scan runs inside the first Next (D22). Cancellation points
// are deterministic: either between Next calls from the test
// goroutine or via the test-only testScanHook (decision D37) firing
// synchronously inside the scan loop - no sleeps, no timing.
//
// The prepare-path tests are also behavioral proof that database/sql
// really delivers the ctx through StmtQueryContext: before card 11
// the prepare path passed context.Background() (old stmt.go:40), so
// every cancel below was invisible and the scans ran to end of data.

var _ driver.StmtQueryContext = (*Stmt)(nil)

// driverQuery runs the query on one driver path and returns the row
// set. path "fast" is Conn.QueryContext (driver.QueryerContext);
// path "prepare" is Conn.Prepare + Stmt.QueryContext
// (driver.StmtQueryContext), the path database/sql takes for
// db.Prepare + stmt.QueryContext (doc/01 sec 2.1 step 6).
func driverQuery(t *testing.T, path string, c *Conn, ctx context.Context, query string) driver.Rows {
	t.Helper()
	switch path {
	case "fast":
		rows, err := c.QueryContext(ctx, query, nil)
		if err != nil {
			t.Fatalf("QueryContext: %v", err)
		}
		return rows
	case "prepare":
		st, err := c.Prepare(query)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		t.Cleanup(func() { st.Close() })
		sqc, ok := st.(driver.StmtQueryContext)
		if !ok {
			t.Fatal("prepared Stmt does not implement driver.StmtQueryContext")
		}
		rows, err := sqc.QueryContext(ctx, nil)
		if err != nil {
			t.Fatalf("Stmt.QueryContext: %v", err)
		}
		return rows
	default:
		t.Fatalf("unknown path %q", path)
		return nil
	}
}

// sqlQuery runs the query through database/sql on one path and
// returns the rows. path "fast" is db.QueryContext; path "prepare" is
// db.PrepareContext + stmt.QueryContext. The ctx must be live at call
// time (a pre-canceled ctx fails inside database/sql before the
// driver is reached - see TestCancelBeforeStartBothPaths).
func sqlQuery(t *testing.T, path string, db *sql.DB, ctx context.Context, query string) *sql.Rows {
	t.Helper()
	switch path {
	case "fast":
		r, err := db.QueryContext(ctx, query)
		if err != nil {
			t.Fatalf("db.QueryContext: %v", err)
		}
		return r
	case "prepare":
		stmt, err := db.PrepareContext(ctx, query)
		if err != nil {
			t.Fatalf("db.PrepareContext: %v", err)
		}
		t.Cleanup(func() { stmt.Close() })
		r, err := stmt.QueryContext(ctx)
		if err != nil {
			t.Fatalf("stmt.QueryContext: %v", err)
		}
		return r
	default:
		t.Fatalf("unknown path %q", path)
		return nil
	}
}

// TestStmtQueryContextDriverLevel pins the new Stmt.QueryContext
// behavior at the driver level: the deprecated non-context Stmt.Query
// still works for direct driver callers, and the argument rules match
// the fast path (ordinals 1-based, named arguments rejected). Once
// StmtQueryContext exists, database/sql passes named arguments
// straight through to it (ctxutil.go ctxDriverStmtQuery bypasses
// namedValueToValue), so the driver rejects them itself (D35).
func TestStmtQueryContextDriverLevel(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(10)})
	c := &Conn{dir: dir}
	st, err := c.Prepare("SELECT * FROM logs")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()

	// The deprecated Stmt.Query still executes the plan with a
	// background context.
	rows, err := st.Query(nil)
	if err != nil {
		t.Fatalf("Stmt.Query: %v", err)
	}
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	n := 0
	for {
		err := rows.Next(dest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		n++
	}
	if n != 10 {
		t.Errorf("Stmt.Query scanned %d rows, want 10", n)
	}

	sqc := st.(driver.StmtQueryContext)
	// Named arguments are rejected.
	_, err = sqc.QueryContext(context.Background(), []driver.NamedValue{
		{Name: "sev", Ordinal: 1, Value: "ERROR"},
	})
	if err == nil || !strings.Contains(err.Error(), "named") {
		t.Errorf("named argument: err = %v, want a named-parameter error", err)
	}
	// Out-of-order ordinals are rejected.
	_, err = sqc.QueryContext(context.Background(), []driver.NamedValue{
		{Ordinal: 2, Value: "ERROR"},
	})
	if err == nil || !strings.Contains(err.Error(), "ordinal") {
		t.Errorf("out-of-order ordinal: err = %v, want an ordinal error", err)
	}
}

// TestCancelMidScanPreparePathDriver is the prepare-path equivalent
// of TestQueryCancellationDriverLevel (fast path, card 9): a cancel
// between Next calls fails the next Next with context.Canceled, and
// the error is sticky. Before card 11 the prepare path passed
// context.Background(), so the cancel was invisible to the scan loop.
func TestCancelMidScanPreparePathDriver(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(1000)})
	c := &Conn{dir: dir}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows := driverQuery(t, "prepare", c, ctx, "SELECT * FROM logs")
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	if err := rows.Next(dest); err != nil {
		t.Fatalf("first Next: %v", err)
	}
	cancel()
	if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
		t.Errorf("Next after cancel: err = %v, want context.Canceled", err)
	}
	if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
		t.Errorf("sticky Next after cancel: err = %v, want context.Canceled", err)
	}
}

// TestCancelDuringFirstNextOrderBy proves that with ORDER BY - where
// the whole scan runs inside the FIRST Next call (D22) - a
// cancellation arriving mid-scan interrupts that first Next on BOTH
// paths. The test-only testScanHook (D37) cancels the context
// synchronously after row 500 of 1000, so the cancellation point is
// exact and deterministic. The fast-path subtest is new coverage too:
// card 9 only tested cancel-BEFORE-first-Next for the ordered loop.
func TestCancelDuringFirstNextOrderBy(t *testing.T) {
	const total = 1000
	const cancelAt = 500
	dir := writeRun(t, map[string]string{"log": manyLogs(total)})
	c := &Conn{dir: dir}
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var maxScanned int64
			testScanHook = func(scanned int64) {
				maxScanned = scanned
				if scanned == cancelAt {
					cancel()
				}
			}
			defer func() { testScanHook = nil }()
			rows := driverQuery(t, path, c, ctx, "SELECT * FROM logs ORDER BY ts_ns DESC")
			defer rows.Close()
			dest := make([]driver.Value, len(rows.Columns()))
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Fatalf("first Next: err = %v, want context.Canceled", err)
			}
			if maxScanned != cancelAt {
				t.Errorf("scan reached row %d, want interruption at row %d of %d", maxScanned, cancelAt, total)
			}
			// The error is sticky.
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Errorf("sticky Next: err = %v, want context.Canceled", err)
			}
		})
	}
}

// TestCancelMidScanEndToEndBothPaths: through database/sql, a cancel
// after the first row stops iteration with context.Canceled on BOTH
// paths without reading the whole signal. The prepare-path subtest
// (db.PrepareContext + stmt.QueryContext) is the card 11 gap: before,
// the scan ran to end of data because the ctx never reached the
// driver.
func TestCancelMidScanEndToEndBothPaths(t *testing.T) {
	const total = 20000
	dir := writeRun(t, map[string]string{"log": manyLogs(total)})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := sqlQuery(t, path, db, ctx, "SELECT * FROM logs")
			defer r.Close()
			if !r.Next() {
				t.Fatal("expected a first row")
			}
			cancel()
			n := 1
			for r.Next() {
				n++
			}
			if !errors.Is(r.Err(), context.Canceled) {
				t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
			}
			if n >= total {
				t.Errorf("read all %d rows despite cancellation; scan did not stop", n)
			}
		})
	}
}

// TestCancelDuringFirstNextOrderByEndToEnd is the ORDER BY
// first-Next cancellation through database/sql on both paths. The
// hook cancels inside the first r.Next(); the scan must stop at row
// 500 of 1000 and Rows.Err must be context.Canceled. database/sql's
// awaitDone cannot interrupt the in-flight Next (it blocks on the
// connection lock, doc/08 sec 3), so the in-Next poll is what makes
// this return promptly - on the prepare path only since card 11.
func TestCancelDuringFirstNextOrderByEndToEnd(t *testing.T) {
	const total = 1000
	const cancelAt = 500
	dir := writeRun(t, map[string]string{"log": manyLogs(total)})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var maxScanned int64
			testScanHook = func(scanned int64) {
				maxScanned = scanned
				if scanned == cancelAt {
					cancel()
				}
			}
			defer func() { testScanHook = nil }()
			r := sqlQuery(t, path, db, ctx, "SELECT * FROM logs ORDER BY ts_ns DESC")
			defer r.Close()
			if r.Next() {
				t.Fatal("first Next returned a row despite mid-scan cancellation")
			}
			if !errors.Is(r.Err(), context.Canceled) {
				t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
			}
			if maxScanned != cancelAt {
				t.Errorf("scan reached row %d, want interruption at row %d of %d", maxScanned, cancelAt, total)
			}
		})
	}
}

// TestCancelBeforeStartBothPaths: a context canceled BEFORE the query
// starts returns promptly on both paths and both scan loops, without
// decoding a single row. At the driver level the execution-entry check
// added by card 24 (finding 11, decision D73) now returns the context
// error AT QUERY TIME - this supersedes D36's defer-to-Next design,
// which the review's "check ctx.Err() at execution entry" requirement
// changes; the zero-rows-decoded assertion is kept via the D37 hook.
// Through database/sql the query call itself fails with the context
// error before the driver is reached (db.conn checks ctx under the
// pool mutex, sql.go; ctxDriverPrepare re-checks after Prepare,
// ctxutil.go), exactly as before.
func TestCancelBeforeStartBothPaths(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(100)})
	c := &Conn{dir: dir}
	queries := []struct {
		name  string
		query string
	}{
		{"streaming", "SELECT * FROM logs"},
		{"orderby", "SELECT * FROM logs ORDER BY ts_ns DESC"},
	}
	for _, path := range []string{"fast", "prepare"} {
		for _, q := range queries {
			t.Run(path+"/"+q.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				var scanned int64
				testScanHook = func(n int64) { scanned = n }
				defer func() { testScanHook = nil }()
				// Card 24 (D73): the pre-canceled ctx now fails at
				// query time on direct driver calls, not at the
				// first Next (D36's deferral is superseded).
				var err error
				switch path {
				case "fast":
					_, err = c.QueryContext(ctx, q.query, nil)
				case "prepare":
					st, perr := c.Prepare(q.query)
					if perr != nil {
						t.Fatalf("Prepare: %v", perr)
					}
					defer st.Close()
					_, err = st.(driver.StmtQueryContext).QueryContext(ctx, nil)
				}
				if !errors.Is(err, context.Canceled) {
					t.Errorf("query with pre-canceled ctx: err = %v, want context.Canceled at query time (D73)", err)
				}
				if scanned != 0 {
					t.Errorf("scan decoded %d rows despite pre-canceled ctx, want 0", scanned)
				}
			})
		}
	}

	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	t.Run("e2e/fast", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := db.QueryContext(ctx, "SELECT * FROM logs"); !errors.Is(err, context.Canceled) {
			t.Errorf("db.QueryContext with pre-canceled ctx: err = %v, want context.Canceled", err)
		}
	})
	t.Run("e2e/prepare", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// Prepare itself refuses the canceled ctx.
		if _, err := db.PrepareContext(ctx, "SELECT * FROM logs"); !errors.Is(err, context.Canceled) {
			t.Errorf("db.PrepareContext with pre-canceled ctx: err = %v, want context.Canceled", err)
		}
		// And so does QueryContext on a statement prepared while the
		// ctx was still live.
		stmt, err := db.Prepare("SELECT * FROM logs")
		if err != nil {
			t.Fatalf("db.Prepare: %v", err)
		}
		defer stmt.Close()
		if _, err := stmt.QueryContext(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("stmt.QueryContext with pre-canceled ctx: err = %v, want context.Canceled", err)
		}
	})
}

// TestNamedArgumentPreparePath pins that implementing
// driver.StmtQueryContext did not silently accept named arguments on
// the prepare path: database/sql passes them straight through to
// Stmt.QueryContext, so the driver rejects them itself (D35). The
// db.Query variant is covered by TestNamedArgumentRejected (card 8),
// which now also flows through the new method on its fallback leg.
func TestNamedArgumentPreparePath(t *testing.T) {
	db := openFixture(t)
	stmt, err := db.Prepare("SELECT * FROM logs WHERE sev = ?")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer stmt.Close()
	if _, err := stmt.Query(sql.Named("sev", "ERROR")); err == nil || !strings.Contains(err.Error(), "named") {
		t.Errorf("stmt.Query with sql.Named: err = %v, want a named-parameter error", err)
	}
	if _, err := stmt.QueryContext(context.Background(), sql.Named("sev", "ERROR")); err == nil || !strings.Contains(err.Error(), "named") {
		t.Errorf("stmt.QueryContext with sql.Named: err = %v, want a named-parameter error", err)
	}
}
