package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/dimitriu/dtel/internal/dtelsql/closehook"
)

// Card 36 (second-review wave C, review-codex-2.txt R7, R10, R13)
// regression tests for the shared execution path.
//
// Covered here:
//   - R7: input completion is centralized (completeInput) and a normal
//     close failure propagates as a non-EOF error through Next and
//     Close instead of being discarded - injected failing closer
//     across clean EOF, early LIMIT, ordered collection, grouping,
//     both join sides, explicit Close and cancellation (primary error
//     and errors.Is identity preserved); ScanSignal checks the close
//     error like CountSignal already did. Retained references are
//     cleared at input completion and Close: the reused candidate no
//     longer pins the last decoded record, and the join wrappers,
//     probe key and lazy right record are cleared when probing ends
//     (white-box structural assertions, no GC timing).
//   - R10: ONE architecture-aware driver.Value slot allowance (16
//     bytes on amd64, hard-coded in these tests so a bad unit is
//     detectable - the pre-existing exact-fit tests read the limit
//     from the implementation under test and cannot detect one); the
//     first MIN/MAX text extremum is reserved BEFORE cloning;
//     exhaustion reports groups, index entries and buffered outputs
//     separately plus the effective limit and the limiting option(s);
//     group paths increment the retained-row counters.
//   - R13: accumulator failures attribute to the bound aggregate
//     input's side and the triggering record's line (second right
//     line, self-join alias, attr_int input; both partners for the
//     pair-dependent COUNT(*)).
//
// Every query-level test runs BOTH database/sql paths (direct
// QueryContext and Prepare + Stmt.QueryContext). The assertions use
// only identifiers that exist on the unfixed wave-B tree (f3ac2bc) so
// the whole file compiles there and fails by assertion, which is how
// the regression verification was done (see doc/07).

// fix36PathResult is one path's outcome in fix36RunBothPaths.
type fix36PathResult struct {
	rows     int
	err      error // Rows.Err after the loop
	closeErr error // explicit Close error
}

// fix36RunBothPaths runs one query through db.QueryContext (direct)
// and Prepare + Stmt.QueryContext, consuming every row, and returns
// both outcomes.
func fix36RunBothPaths(t *testing.T, db *sql.DB, q string) (direct, prepared fix36PathResult) {
	t.Helper()
	run := func(prepare bool) fix36PathResult {
		var rows *sql.Rows
		var err error
		if prepare {
			st, serr := db.Prepare(q)
			if serr != nil {
				t.Fatalf("Prepare(%q): %v", q, serr)
			}
			defer st.Close()
			rows, err = st.QueryContext(context.Background())
		} else {
			rows, err = db.QueryContext(context.Background(), q)
		}
		if err != nil {
			t.Fatalf("Query(%q): %v", q, err)
		}
		var res fix36PathResult
		for rows.Next() {
			res.rows++
		}
		res.err = rows.Err()
		res.closeErr = rows.Close()
		return res
	}
	return run(false), run(true)
}

// fix36FailCloses installs the failing-closer injection (card 36, R7)
// for the duration of one test and restores the previous hook
// afterwards. failMap discriminates by data file name; nil fails every
// close. It returns the sentinel the injected errors wrap, so tests
// assert errors.Is identity through the driver's wrapping.
func fix36FailCloses(t *testing.T, failMap map[string]bool) error {
	t.Helper()
	sentinel := errors.New("injected close failure (fix36)")
	prev := closehook.OnClose
	closehook.OnClose = func(name string) error {
		if failMap == nil || failMap[name] {
			return fmt.Errorf("close %s: %w", name, sentinel)
		}
		return nil
	}
	t.Cleanup(func() { closehook.OnClose = prev })
	return sentinel
}

// ---------------------------------------------------------------------------
// R7: close-error propagation
// ---------------------------------------------------------------------------

// TestFix36CloseErrorEOF proves a close failure at clean EOF
// propagates as a non-EOF error through Rows.Err on both paths,
// instead of being discarded by the input completion (previously the
// scanner was closed at EOF and the result thrown away, a second
// Close returned nil, and neither Rows.Err nor the CLI could recover
// the first close error).
func TestFix36CloseErrorEOF(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(10)})
	sentinel := fix36FailCloses(t, nil)
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, "SELECT row_order FROM logs")
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if res.rows != 10 {
			t.Errorf("%s: consumed %d rows, want 10", name, res.rows)
		}
		if !errors.Is(res.err, sentinel) {
			t.Errorf("%s: Rows.Err = %v, want the injected close failure", name, res.err)
		}
		if res.err != nil && !strings.Contains(res.err.Error(), "logs.ndjson.zst") {
			t.Errorf("%s: error does not name the data file: %v", name, res.err)
		}
	}
	// Driver level: the completing Next call itself returns the close
	// failure as a non-EOF error (not io.EOF), so direct driver.Rows
	// consumers see it without relying on Close.
	c := &Conn{dir: dir}
	dr := driverQuery(t, "fast", c, context.Background(), "SELECT row_order FROM logs")
	r := dr.(*Rows)
	dest := make([]driver.Value, len(r.Columns()))
	var last error
	for {
		last = r.Next(dest)
		if last != nil {
			break
		}
	}
	if errors.Is(last, io.EOF) {
		t.Errorf("driver-level final Next = io.EOF, want the close failure as a non-EOF error")
	}
	if !errors.Is(last, sentinel) {
		t.Errorf("driver-level final Next = %v, want the injected close failure", last)
	}
}

// TestFix36CloseErrorEarlyLimit proves a close failure at the early
// LIMIT stop surfaces after the last delivered row: the row itself is
// still delivered, and the failure arrives through Rows.Err on both
// paths (previously the LIMIT path closed the scanner and discarded
// the result).
func TestFix36CloseErrorEarlyLimit(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(50)})
	sentinel := fix36FailCloses(t, nil)
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, "SELECT row_order FROM logs LIMIT 1")
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if res.rows != 1 {
			t.Errorf("%s: consumed %d rows, want 1 (the row is delivered before the close failure)", name, res.rows)
		}
		if !errors.Is(res.err, sentinel) {
			t.Errorf("%s: Rows.Err = %v, want the injected close failure", name, res.err)
		}
	}
}

// TestFix36CloseErrorOrdered proves a close failure at the end of
// ordered collection (the sort path) fails the query on both paths
// instead of being discarded before the sort.
func TestFix36CloseErrorOrdered(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(10)})
	sentinel := fix36FailCloses(t, nil)
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, "SELECT row_order FROM logs ORDER BY row_order DESC")
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if !errors.Is(res.err, sentinel) {
			t.Errorf("%s: Rows.Err = %v, want the injected close failure", name, res.err)
		}
	}
}

// TestFix36CloseErrorGrouped proves a close failure at the end of the
// aggregate input scan fails the grouped query on both paths.
func TestFix36CloseErrorGrouped(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(10)})
	sentinel := fix36FailCloses(t, nil)
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev")
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if !errors.Is(res.err, sentinel) {
			t.Errorf("%s: Rows.Err = %v, want the injected close failure", name, res.err)
		}
	}
}

// TestFix36CloseErrorJoinSides proves a close failure on EACH join
// side propagates: the right side (the index build closes its scanner
// before the left one opens - previously discarded) and the left side
// (the input completion at probing end).
func TestFix36CloseErrorJoinSides(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10"))
	q := "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	for _, tc := range []struct {
		name     string
		failMap  map[string]bool
		wantFile string
	}{
		{"right build scanner", map[string]bool{"spans.ndjson.zst": true}, "spans.ndjson.zst"},
		{"left scanner at probing end", map[string]bool{"logs.ndjson.zst": true}, "logs.ndjson.zst"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := fix36FailCloses(t, tc.failMap)
			db := openOrFail(t, dir)
			direct, prepared := fix36RunBothPaths(t, db, q)
			for path, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
				if !errors.Is(res.err, sentinel) {
					t.Errorf("%s: Rows.Err = %v, want the injected close failure", path, res.err)
				}
				if res.err != nil && !strings.Contains(res.err.Error(), tc.wantFile) {
					t.Errorf("%s: error does not name %s: %v", path, tc.wantFile, res.err)
				}
			}
		})
	}
}

// TestFix36CloseErrorExplicitClose proves an explicit mid-stream
// Close returns the close failure (driver level and through
// database/sql), keeps idempotence (a second Close returns nil) and
// keeps the post-Close Next contract (io.EOF).
func TestFix36CloseErrorExplicitClose(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(50)})
	sentinel := fix36FailCloses(t, nil)

	// Driver level.
	c := &Conn{dir: dir}
	dr := driverQuery(t, "fast", c, context.Background(), "SELECT row_order FROM logs")
	r, ok := dr.(*Rows)
	if !ok {
		t.Fatalf("driver.Rows is %T, want *Rows", dr)
	}
	dest := make([]driver.Value, len(r.Columns()))
	if err := r.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if err := r.Close(); !errors.Is(err, sentinel) {
		t.Errorf("driver Close = %v, want the injected close failure", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second driver Close = %v, want nil (idempotent)", err)
	}
	if err := r.Next(dest); !errors.Is(err, io.EOF) {
		t.Errorf("Next after Close = %v, want io.EOF", err)
	}

	// Through database/sql: Rows.Close returns the driver's error.
	db := openOrFail(t, dir)
	rows, err := db.QueryContext(context.Background(), "SELECT row_order FROM logs")
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("first Next: %v", rows.Err())
	}
	if err := rows.Close(); !errors.Is(err, sentinel) {
		t.Errorf("sql Rows.Close = %v, want the injected close failure", err)
	}
}

// TestFix36CloseErrorCancellation proves a cleanup close failure never
// replaces the primary error: a mid-scan cancellation keeps
// errors.Is(context.Canceled) identity while the close failure rides
// along joined (driver level, where the joined error is visible).
func TestFix36CloseErrorCancellation(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(50)})
	sentinel := fix36FailCloses(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prev := testScanHook
	testScanHook = func(scanned int64) {
		if scanned == 2 {
			cancel()
		}
	}
	defer func() { testScanHook = prev }()

	c := &Conn{dir: dir}
	dr := driverQuery(t, "fast", c, ctx, "SELECT row_order FROM logs")
	r := dr.(*Rows)
	dest := make([]driver.Value, len(r.Columns()))
	var err error
	for {
		err = r.Next(dest)
		if err != nil {
			break
		}
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Next error = %v, want errors.Is context.Canceled (primary preserved)", err)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("Next error = %v, want the joined close failure too", err)
	}
}

// TestFix36ScanSignalCloseError proves the public ScanSignal wrapper
// checks the close error like CountSignal already did: at clean EOF
// the close failure is returned, and on the yield-error path the
// primary error is preserved with the close failure joined.
func TestFix36ScanSignalCloseError(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(5)})
	sentinel := fix36FailCloses(t, nil)
	run, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	if err := run.ScanSignal("log", func(Row) error { return nil }); !errors.Is(err, sentinel) {
		t.Errorf("ScanSignal at EOF = %v, want the injected close failure", err)
	}
	primary := errors.New("yield failed (fix36)")
	err = run.ScanSignal("log", func(Row) error { return primary })
	if !errors.Is(err, primary) {
		t.Errorf("ScanSignal yield error = %v, want the primary error preserved", err)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("ScanSignal yield error = %v, want the close failure joined", err)
	}
}

// ---------------------------------------------------------------------------
// R7: retained-reference cleanup (white-box, structural - no GC timing)
// ---------------------------------------------------------------------------

// TestFix36InputCompletionClearsCandidate proves the reused candidate
// no longer pins the last decoded record after input completion -
// after an early stop, a clean EOF, a scan error and an explicit
// Close. Previously r.cand.recs survived Close and could pin a whole
// decoded map (including a large unselected body) after "SELECT
// row_order FROM logs LIMIT 1".
func TestFix36InputCompletionClearsCandidate(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(50)})
	newRows := func(t *testing.T, q string) *Rows {
		t.Helper()
		c := &Conn{dir: dir}
		dr := driverQuery(t, "fast", c, context.Background(), q)
		r, ok := dr.(*Rows)
		if !ok {
			t.Fatalf("driver.Rows is %T, want *Rows", dr)
		}
		return r
	}
	assertCleared := func(t *testing.T, r *Rows, what string) {
		t.Helper()
		if r.cand.recs[0] != nil || r.cand.recs[1] != nil {
			t.Errorf("%s: r.cand still pins a decoded record (recs[0]=%T recs[1]=%T)", what, r.cand.recs[0], r.cand.recs[1])
		}
		if r.scanner != nil {
			t.Errorf("%s: r.scanner still retained after input completion", what)
		}
	}
	dest := make([]driver.Value, 1)

	t.Run("early stop", func(t *testing.T) {
		r := newRows(t, "SELECT row_order FROM logs LIMIT 1")
		if err := r.Next(dest); err != nil {
			t.Fatalf("Next: %v", err)
		}
		assertCleared(t, r, "after early LIMIT stop")
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		assertCleared(t, r, "after Close following early stop")
	})

	t.Run("clean EOF", func(t *testing.T) {
		r := newRows(t, "SELECT row_order FROM logs")
		for {
			err := r.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
		}
		assertCleared(t, r, "after clean EOF")
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("scan error", func(t *testing.T) {
		// A malformed second line fails the scan after the first
		// row was decoded into the reused candidate.
		bad := writeRun(t, map[string]string{"log": manyLogs(1) + "{not json}\n"})
		c := &Conn{dir: bad}
		dr := driverQuery(t, "fast", c, context.Background(), "SELECT row_order FROM logs")
		r := dr.(*Rows)
		d := make([]driver.Value, len(r.Columns()))
		if err := r.Next(d); err != nil {
			t.Fatalf("first Next: %v", err)
		}
		if err := r.Next(d); err == nil {
			t.Fatalf("second Next: want the malformed-line error")
		}
		assertCleared(t, r, "after scan error")
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("explicit Close mid-stream", func(t *testing.T) {
		r := newRows(t, "SELECT row_order FROM logs")
		if err := r.Next(dest); err != nil {
			t.Fatalf("Next: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		assertCleared(t, r, "after explicit Close")
		// Metadata survives the cleanup.
		if cols := r.Columns(); len(cols) != 1 || cols[0] != "row_order" {
			t.Errorf("after Close: Columns() = %v, want [row_order]", cols)
		}
		if err := r.Close(); err != nil {
			t.Errorf("second Close = %v, want nil (idempotent)", err)
		}
	})
}

// TestFix36JoinProbeClearsReferences proves the join input references
// are cleared when probing ends (clean EOF and early LIMIT alike):
// the record wrappers, the probe key and the lazy right record (its
// raw line, decoded record and - review 3 R8 - its ON key values and
// names) no longer pin input data even while the join state is still
// attached, and the reused candidate is cleared. Previously the join
// records pointed inside js, retaining the wrappers, the last raw
// right line and decoded records even after r.js = nil, and the
// release left rightLazy.keyVal holding two input strings after
// curKey, raw and rec were cleared.
func TestFix36JoinProbeClearsReferences(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")+
			joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "ERROR", "20"))
	base := "FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	assertCleared := func(t *testing.T, r *Rows, what string) {
		t.Helper()
		if r.js == nil {
			t.Fatalf("%s: test setup broken: join state already detached", what)
		}
		if r.js.index != nil || r.js.hits != nil {
			t.Errorf("%s: index buckets still retained", what)
		}
		if r.js.leftWrap.record != nil {
			t.Errorf("%s: left wrapper still pins the last left record", what)
		}
		if r.js.rightWrap.record != nil {
			t.Errorf("%s: right wrapper still pins the lazy right record", what)
		}
		if r.js.rightLazy.raw != nil || r.js.rightLazy.rec != nil {
			t.Errorf("%s: lazy right record still pins the raw line or the decoded record", what)
		}
		// Review 3 R8: the release must zero the WHOLE lazy record -
		// keyVal still held two input strings after curKey, raw and
		// rec were cleared. Checked at input completion, BEFORE
		// Rows.Close (r.js is still attached here).
		if r.js.rightLazy.keyVal != ([2]string{}) {
			t.Errorf("%s: lazy right record still pins the ON key values: %q", what, r.js.rightLazy.keyVal)
		}
		if r.js.rightLazy.keyName != ([2]string{}) {
			t.Errorf("%s: lazy right record still pins the ON key column names: %q", what, r.js.rightLazy.keyName)
		}
		if r.js.rightLazy.runID != "" || r.js.rightLazy.line != 0 || r.js.rightLazy.order != 0 {
			t.Errorf("%s: lazy right record still pins runID/line/order: %q %d %d", what, r.js.rightLazy.runID, r.js.rightLazy.line, r.js.rightLazy.order)
		}
		if r.js.curKey != (joinKey{}) {
			t.Errorf("%s: probe key still retained: %+v", what, r.js.curKey)
		}
		if r.cand.recs[0] != nil || r.cand.recs[1] != nil {
			t.Errorf("%s: candidate still pins the wrappers", what)
		}
	}
	consume := func(t *testing.T, q string) *Rows {
		t.Helper()
		c, err := NewConnector(dir, Options{})
		if err != nil {
			t.Fatalf("NewConnector: %v", err)
		}
		conn, err := c.Connect(context.Background())
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		qc := conn.(driver.QueryerContext)
		rows, err := qc.QueryContext(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("QueryContext: %v", err)
		}
		r := rows.(*Rows)
		dest := make([]driver.Value, len(r.cols))
		for {
			err := r.Next(dest)
			if err != nil {
				break
			}
		}
		return r
	}

	t.Run("clean EOF", func(t *testing.T) {
		r := consume(t, "SELECT l.row_order, s.name "+base)
		if r.err != nil {
			t.Fatalf("query error: %v", r.err)
		}
		assertCleared(t, r, "after probing EOF")
		// Metadata and idempotence survive.
		if cols := r.Columns(); len(cols) != 2 {
			t.Errorf("Columns() = %v, want 2 columns", cols)
		}
		if err := r.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("second Close: %v, want nil", err)
		}
	})

	t.Run("early LIMIT mid-bucket", func(t *testing.T) {
		// Two hits share the one left row's bucket; LIMIT 1 stops
		// partway through it.
		r := consume(t, "SELECT l.row_order, s.name "+base+" LIMIT 1")
		if r.err != nil {
			t.Fatalf("query error: %v", r.err)
		}
		assertCleared(t, r, "after early LIMIT")
		if err := r.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// R10: budget accounting units and exhaustion reporting
// ---------------------------------------------------------------------------

// fix36Require64Bit skips the independent-unit tests on 32-bit
// platforms: the expected charges below hard-code the 16-byte
// driver.Value slot of 64-bit architectures ON PURPOSE, so a bad unit
// in the implementation is detectable (the pre-existing exact-fit
// tests read the limit from the implementation under test and cannot
// detect one).
func fix36Require64Bit(t *testing.T) {
	t.Helper()
	if strconv.IntSize != 64 {
		t.Skipf("test hard-codes the 16-byte amd64 driver.Value slot; strconv.IntSize = %d", strconv.IntSize)
	}
}

// TestFix36GroupChargeIndependentUnits pins the group-creation charge
// with INDEPENDENTLY computed expectations: per new group the charge
// is the encoded key bytes + 64 (key allowance) + 48 (entry allowance)
// + 16 per key slot (the amd64 driver.Value slot, hard-coded here) +
// 64 per aggregate state + the retained key string contents. For
// "SELECT sev, COUNT(*) FROM logs GROUP BY sev" over ERROR, INFO,
// ERROR that is 207 for ERROR (10+64+48+16+64+5) and 205 for INFO
// (9+64+48+16+64+4) - 412 total. The old 8-byte unit charged 199 and
// 197 (396), which this test detects. It also pins that group paths
// increment the retained-row counters and that the exhaustion message
// reports the per-category counts, the effective limit and the
// limiting option.
func TestFix36GroupChargeIndependentUnits(t *testing.T) {
	fix36Require64Bit(t)
	logLine := func(ts, sev string) string {
		return `{"v":1,"signal":"log","ts":"` + ts + `","res":{},"attr":{},"sev":"` + sev + `"}` + "\n"
	}
	dir := writeRun(t, map[string]string{"log": logLine("1797076800000000001", "ERROR") +
		logLine("1797076800000000002", "INFO") + logLine("1797076800000000003", "ERROR")})
	q := "SELECT sev, COUNT(*) FROM logs GROUP BY sev"
	const wantUsed = 207 + 205 // independently computed, 16-byte slots

	r, n := aggExecWhiteBox(t, dir, 0, 0, q)
	if n != 2 || r.err != nil {
		t.Fatalf("measure: %d rows, err %v; want 2 rows", n, r.err)
	}
	if r.gstate.budget.used != wantUsed {
		t.Errorf("accounted = %d, want %d (independent expectation with 16-byte slots; 396 means the old 8-byte unit)", r.gstate.budget.used, wantUsed)
	}
	r.Close()

	// Exact fit succeeds, one byte under fails in the group phase.
	rOK, n := aggExecWhiteBox(t, dir, 0, wantUsed, q)
	if n != 2 || rOK.err != nil {
		t.Errorf("exact budget %d: %d rows, err %v; want 2 rows", wantUsed, n, rOK.err)
	}
	rOK.Close()
	rUnder, _ := aggExecWhiteBox(t, dir, 0, wantUsed-1, q)
	if !errors.Is(rUnder.err, ErrGroupBudget) {
		t.Fatalf("budget one byte under: err = %v, want ErrGroupBudget", rUnder.err)
	}
	msg := rUnder.err.Error()
	for _, want := range []string{
		"phase group",
		"1 groups",        // the ERROR group exists; the INFO charge failed
		"0 index entries", // no join in this query
		"0 buffered outputs",
		"effective limit of 411 bytes",
		"Options.GroupBudgetBytes",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("exhaustion message lacks %q: %v", want, msg)
		}
	}
	if strings.Contains(msg, "across 0 retained rows") {
		t.Errorf("exhaustion message still reports zero retained rows (group paths must count): %v", msg)
	}
	rUnder.Close()
}

// TestFix36FirstExtremumPreCharged pins that the FIRST MIN/MAX text
// extremum is reserved BEFORE it is cloned (D118's pre-allocation
// invariant; previously the value was cloned before its charge). The
// total charge is the same either way, so the distinguishing
// assertion is white-box: when the extremum charge fails, no extremum
// may have been retained yet.
func TestFix36FirstExtremumPreCharged(t *testing.T) {
	body := strings.Repeat("y", 1000)
	line := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"body":"` + body + `"}` + "\n"
	dir := writeRun(t, map[string]string{"log": line})
	q := "SELECT MAX(body) FROM logs"
	// Independent expectation: global group 48 + 64 per aggregate
	// state = 112, plus the first extremum - the body column value is
	// the re-marshaled JSON text, the 1000 body bytes plus two
	// quotes = 1002.
	const wantUsed = 112 + 1002

	r, n := aggExecWhiteBox(t, dir, 0, 0, q)
	if n != 1 || r.err != nil {
		t.Fatalf("measure: %d rows, err %v; want 1 row", n, r.err)
	}
	if r.gstate.budget.used != wantUsed {
		t.Errorf("accounted = %d, want %d", r.gstate.budget.used, wantUsed)
	}
	r.Close()

	// Exact fit succeeds (control: identical on old and new order).
	rOK, n := aggExecWhiteBox(t, dir, 0, wantUsed, q)
	if n != 1 || rOK.err != nil {
		t.Errorf("exact budget %d: %d rows, err %v; want 1 row", wantUsed, n, rOK.err)
	}
	rOK.Close()

	// One byte under: the extremum charge fails. The charge must
	// precede the clone, so nothing may be retained in the state.
	rUnder, _ := aggExecWhiteBox(t, dir, 0, wantUsed-1, q)
	if !errors.Is(rUnder.err, ErrGroupBudget) {
		t.Fatalf("budget one byte under: err = %v, want ErrGroupBudget", rUnder.err)
	}
	st := &rUnder.gstate.groups[0].states[0]
	if st.seen || st.extremum != nil {
		t.Errorf("first extremum was cloned BEFORE its charge (seen=%v extremum=%v); the reserve must come first", st.seen, st.extremum != nil)
	}
	rUnder.Close()
}

// TestFix36JoinSortChargeIndependentUnits re-pins wave B's budget
// subprocess case (doc/07 D144) at driver level with independently
// computed charges under the new units: one matched log+span, a 1 MiB
// body projected 65 times with ORDER BY. Build (unchanged by R10):
// raw content + trace_id + span_id + 48 entry + 64 key allowances.
// Sort per buffered row: 16 x (1 order key + 65 projected columns) +
// 48 row allowance, then 65 x 1,048,578 string bytes (the body
// re-marshaled as JSON text; cachedColumn shares the value while the
// sort charges each occurrence). The wide projection must still fail
// in the sort phase under the public 64 MiB default, reporting the
// exact accounted total; the narrow projection succeeds and accounts
// exactly build + 16 x 2 + 48.
func TestFix36JoinSortChargeIndependentUnits(t *testing.T) {
	fix36Require64Bit(t)
	const traceID = "abcdef0123456789abcdef0123456789" // 32 bytes
	const spanID = "1234567890abcdef"                  // 16 bytes
	body := strings.Repeat("x", 1<<20)
	log := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"trace_id":"` + traceID +
		`","span_id":"` + spanID + `","body":"` + body + `"}` + "\n"
	span := joinSpanLine("1797076800000000011", traceID, spanID, "", "a", "OK", "10")
	dir := joinRun(t, log, span)
	join := "FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	wide := "SELECT " + strings.TrimSuffix(strings.Repeat("l.body, ", 65), ", ") + " " + join + " ORDER BY l.row_order"
	narrow := "SELECT l.row_order " + join + " ORDER BY l.row_order"

	// Independent expectations (16-byte slots hard-coded).
	spanContent := int64(len(span) - 1) // without the line ending
	build := spanContent + int64(len(traceID)) + int64(len(spanID)) + joinEntryAllowanceBytes + joinKeyAllowanceBytes
	bodyText := int64(1<<20 + 2) // re-marshaled JSON text: body + two quotes
	wideSlots := 16*int64(1+65) + joinBufRowAllowanceBytes
	narrowSlots := 16*int64(1+1) + joinBufRowAllowanceBytes

	// Narrow projection: succeeds, accounts exactly build + slots.
	rN, n := joinExecWhiteBox(t, dir, 0, narrow)
	if n != 1 || rN.err != nil {
		t.Fatalf("narrow: %d rows, err %v; want 1 row", n, rN.err)
	}
	if want := build + narrowSlots; rN.js.budget.used != want {
		t.Errorf("narrow accounted = %d, want %d (build %d + slots %d)", rN.js.budget.used, want, build, narrowSlots)
	}
	rN.Close()

	// Wide projection: still exceeds the public 64 MiB default in the
	// sort phase, reporting the exact accounted total.
	rW, _ := joinExecWhiteBox(t, dir, 0, wide)
	if !errors.Is(rW.err, ErrJoinBudget) {
		t.Fatalf("wide: err = %v, want ErrJoinBudget", rW.err)
	}
	if !strings.Contains(rW.err.Error(), "phase sort") {
		t.Errorf("wide: error lacks the sort phase: %v", rW.err)
	}
	wantAccounted := build + wideSlots + 65*bodyText
	if !strings.Contains(rW.err.Error(), fmt.Sprintf("%d bytes accounted", wantAccounted)) {
		t.Errorf("wide: error does not report the independently computed %d bytes accounted: %v", wantAccounted, rW.err)
	}
	rW.Close()
}

// TestFix36ExhaustionReportsBothOptions pins the grouped-join
// exhaustion shape: the counter is shared with the smaller of the two
// resolved limits, so a join-phase (build) failure prints the JOIN
// option as the failing operator AND the GROUP option as the one
// imposing the effective minimum - previously the message named only
// the phase option, which could differ from the option imposing the
// minimum. The sentinel stays tied to the failing operator.
func TestFix36ExhaustionReportsBothOptions(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10"))
	q := "SELECT l.sev, COUNT(*) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev"
	// Join limit large, group limit tiny: the effective limit is
	// imposed by Options.GroupBudgetBytes, but the first charge to
	// fail is the join BUILD (one span entry alone exceeds 100 bytes).
	r, _ := aggExecWhiteBox(t, dir, 1<<20, 100, q)
	if !errors.Is(r.err, ErrJoinBudget) {
		t.Fatalf("err = %v, want ErrJoinBudget (the failing operator is the join build)", r.err)
	}
	if errors.Is(r.err, ErrGroupBudget) {
		t.Errorf("err = %v, must not carry the group sentinel (failing operator is the join)", r.err)
	}
	msg := r.err.Error()
	for _, want := range []string{
		"phase build",
		"effective limit of 100 bytes",
		"Options.JoinBudgetBytes",
		"effective limit imposed by Options.GroupBudgetBytes",
		"0 groups, 0 index entries, 0 buffered outputs",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("exhaustion message lacks %q: %v", want, msg)
		}
	}
	r.Close()
}

// ---------------------------------------------------------------------------
// R13: overflow attribution
// ---------------------------------------------------------------------------

// TestFix36OverflowAttributesRightSide is the review's reproducer:
// one log joined to two spans with the same IDs and durations
// MaxInt64 and 1; SUM(s.duration_ns) fails correctly but previously
// blamed logs line 1 (cand.line, the LEFT line). The failure must
// name the bound aggregate input's side - spans line 2, the record
// that supplied the triggering value - on both paths.
func TestFix36OverflowAttributesRightSide(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "9223372036854775807")+
			joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "OK", "1"))
	q := "SELECT SUM(s.duration_ns) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, q)
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if res.err == nil {
			t.Errorf("%s: want the integer overflow error, got nil", name)
			continue
		}
		msg := res.err.Error()
		if !strings.Contains(msg, "integer overflow") {
			t.Errorf("%s: error lacks the overflow: %v", name, msg)
		}
		if !strings.Contains(msg, "spans.ndjson.zst: line 2") {
			t.Errorf("%s: error does not name the triggering right record (spans line 2): %v", name, msg)
		}
		if !strings.Contains(msg, `(source "s")`) {
			t.Errorf("%s: error does not name the bound input's source alias: %v", name, msg)
		}
		if strings.Contains(msg, "logs.ndjson.zst: line 1") {
			t.Errorf("%s: error still blames the left line: %v", name, msg)
		}
	}
}

// TestFix36OverflowSelfJoinAlias proves the attribution carries the
// source ALIAS on a self-join (both sides read spans.ndjson.zst, so
// only the alias distinguishes them): duplicate span IDs give the
// left row two right partners with durations MaxInt64 and 1, and
// SUM(b.duration_ns) must blame source "b" line 2 - not the left
// line and not an unaliased file reference.
func TestFix36OverflowSelfJoinAlias(t *testing.T) {
	spans := joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "9223372036854775807") +
		joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "OK", "1") + // duplicate span_id S1
		joinSpanLine("1797076800000000013", "T1", "S3", "S1", "c", "OK", "5") // left row: parent_id = S1
	dir := joinRun(t, "", spans)
	q := "SELECT SUM(b.duration_ns) FROM spans a JOIN spans b ON a.trace_id = b.trace_id AND a.parent_id = b.span_id"
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, q)
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if res.err == nil {
			t.Errorf("%s: want the integer overflow error, got nil", name)
			continue
		}
		msg := res.err.Error()
		if !strings.Contains(msg, "spans.ndjson.zst: line 2") {
			t.Errorf("%s: error does not name the triggering right record (line 2): %v", name, msg)
		}
		if !strings.Contains(msg, `(source "b")`) {
			t.Errorf("%s: error does not name the self-join alias b: %v", name, msg)
		}
		if strings.Contains(msg, "line 3") {
			t.Errorf("%s: error still blames the left line 3: %v", name, msg)
		}
	}
}

// TestFix36OverflowAttrIntInput proves the attribution follows a
// bound ATTRIBUTE LOOKUP input to its side: SUM(attr_int(s.attr,
// 'amount')) over the join overflows on the second right line and
// must name that side and line.
func TestFix36OverflowAttrIntInput(t *testing.T) {
	spanWithAmount := func(ts, amount string) string {
		return `{"v":1,"signal":"span","ts":"` + ts + `","res":{},"attr":{"amount":` + amount +
			`},"trace_id":"T1","span_id":"S1","duration_ns":"1"}` + "\n"
	}
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		spanWithAmount("1797076800000000011", "9223372036854775807")+
			spanWithAmount("1797076800000000012", "1"))
	q := "SELECT SUM(attr_int(s.attr, 'amount')) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	db := openOrFail(t, dir)
	direct, prepared := fix36RunBothPaths(t, db, q)
	for name, res := range map[string]fix36PathResult{"direct": direct, "prepared": prepared} {
		if res.err == nil {
			t.Errorf("%s: want the integer overflow error, got nil", name)
			continue
		}
		msg := res.err.Error()
		if !strings.Contains(msg, "spans.ndjson.zst: line 2") {
			t.Errorf("%s: error does not name the triggering right record (spans line 2): %v", name, msg)
		}
		if !strings.Contains(msg, `(source "s")`) {
			t.Errorf("%s: error does not name the lookup's source alias: %v", name, msg)
		}
		if strings.Contains(msg, "logs.ndjson.zst: line 1") {
			t.Errorf("%s: error still blames the left line: %v", name, msg)
		}
	}
}
