package dtelsql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
)

// Rows implements driver.Rows over the pull-based signal scanner. Each
// Next call decodes the next line and evaluates the planned query
// against it:
//
//   - WHERE is evaluated per decoded line during the scan, so
//     non-matching rows are never materialized (doc/00 sec 2.4).
//   - Without ORDER BY, matching rows stream straight into dest and
//     LIMIT stops the scan early.
//   - With ORDER BY, only the filtered rows are buffered (projected
//     values plus order keys), sorted once the scan completes, and
//     then served with LIMIT applied. Buffering the filtered set is
//     memory-bound for large result sets - documented limitation
//     (doc/00 sec 2.4, GOAL.md decision 5).
//
// Contract points (doc/01-driver-contract.md sec 6): Columns returns a
// stable slice; Next returns io.EOF exactly at end of data; Close is
// idempotent; only nil/int64/float64/bool/string values are emitted
// (TEXT columns go out as string, so the reused dest slice can never
// alias a retained buffer - gotcha 1).
//
// Context cancellation (cards 9 and 11, decisions D29 and D35; card
// 24, finding 11, decisions D73-D75): the query context is polled once
// per scanned row in both scan loops, between scanner fragments and
// skipped lines inside the scanner (scan.go), once at execution entry
// (exec.go), before the sort and after it, and before each ordered row
// is published, so a canceled QueryContext stops the scan promptly
// instead of running to end of data. The one documented delay: a
// cancellation arriving DURING the stable sort is observed when the
// sort completes (sortBuffer, D75). Both query paths carry a real ctx:
// the QueryerContext fast path (Conn.QueryContext) and the prepare
// path (Stmt.QueryContext, card 11); only the deprecated non-context
// Stmt.Query passes context.Background(). database/sql serializes
// driver Next and Close through its connection lock, so the polls are
// the mechanism that lets an in-flight Next return on cancellation.
type Rows struct {
	cols    []string
	defs    []columnDef // output column metadata, parallel to cols (card 30)
	projs   []projTerm  // compiled projection (card 30)
	plan    *plan
	td      tableDef
	scanner *SignalScanner
	srcName string // data file name, for error messages
	runID   string
	ctx     context.Context // query context; polled in the scan loops
	ectx    *evalCtx
	where   predicate
	orderBy []orderTerm
	limit   int64 // effective LIMIT; -1 means none

	order int64 // 1-based append sequence of scanned rows (row_order)
	n     int64 // rows emitted in streaming mode
	done  bool

	// cand is the REUSED input unit of this execution (card 27,
	// doc/13 sketch 2): nextCandidate refills it per scanned row and
	// nextPassing hands out &r.cand. Callers must never retain the
	// pointer past the next nextCandidate call - nextStreaming
	// projects it directly into dest and bufferRows copies order keys
	// and projected values into bufRow, so no reused pair or record is
	// ever retained. The record in slot 0 is fresh per row
	// (td.newRecord); only the candidate struct is reused. Slot 1
	// stays nil for an ordinary scan; card 28 fills it from the join
	// index (a reused lazy right record) or leaves it nil for a
	// NULL-extended pair.
	cand candidate

	// js is the join execution state (card 28, join.go): non-nil for
	// a join execution, nil for an ordinary single-table scan, which
	// keeps its pre-card-28 behavior byte-identical (no hash, no
	// budget, no wrapper records).
	js *joinState

	// gstate is the grouped execution state (card 32, agg.go): non-nil
	// for an aggregate query (GROUP BY, HAVING or an aggregate in
	// SELECT/ORDER BY), nil for a plain scan, which keeps its
	// pre-card-32 behavior byte-identical. Holds the groups in
	// insertion order, the encoded key index, the output cursor and
	// the budget counter (shared with js.budget for a grouped join,
	// ISSUE 11(j)).
	gstate *groupState

	// Ordered mode: buffered filtered rows and the serve cursor.
	buf      []bufRow
	pos      int
	served   int64
	scanning bool

	closed bool
	err    error // sticky error: returned by every later Next

	// inputDone records that the input side of this execution has
	// been completed (card 36, R7): the scanners closed, the join
	// input released and the retained candidate references cleared.
	// closeErr is the first input-close failure, recorded so it
	// propagates as a non-EOF error through Next and Close even when
	// the completion happened inside an earlier Next call - previously
	// every completion path closed its scanners and threw the result
	// away, so a second Close returned nil and neither Rows.Err nor
	// the CLI could recover the first close error.
	inputDone bool
	closeErr  error
}

// bufRow is one buffered filtered row: order keys plus projected values.
type bufRow struct {
	keys []driver.Value
	vals []driver.Value
}

// Columns implements driver.Rows. It returns a COPY of the column
// name slice (card 22, finding 5, decision D63): the internal slice
// is the plan's, shared across executions of a prepared statement,
// and database/sql passes the returned slice through to the caller
// (sql.go:3266) - caller mutation of the returned names must not be
// able to redirect the projection loop or poison a reused prepared
// statement. The slice is set once at construction and never mutated
// internally (gotcha 3).
func (r *Rows) Columns() []string {
	return append([]string(nil), r.cols...)
}

// ColumnTypeScanType implements driver.RowsColumnTypeScanType: the Go
// type database/sql should use when scanning each column, derived from
// the column's SQL type name (record.go, decision D27). TEXT columns
// scan as string, BIGINT as int64, DOUBLE as float64, BOOL as bool.
func (r *Rows) ColumnTypeScanType(index int) reflect.Type {
	cd, ok := r.columnDefAt(index)
	if !ok {
		return scanTypeAny
	}
	return cd.scanType()
}

// ColumnTypeDatabaseTypeName implements
// driver.RowsColumnTypeDatabaseTypeName: the upper-case SQL type name
// of each column (TEXT, BIGINT, DOUBLE, BOOL).
func (r *Rows) ColumnTypeDatabaseTypeName(index int) string {
	cd, ok := r.columnDefAt(index)
	if !ok {
		return ""
	}
	return cd.dbType
}

// ColumnTypeNullable implements driver.RowsColumnTypeNullable:
// nullability per the format contract (doc/02 sec c). The read side is
// lenient for hand-written rows, so an absent field can still yield
// NULL in a formally non-nullable column (decision D26).
func (r *Rows) ColumnTypeNullable(index int) (nullable, ok bool) {
	cd, found := r.columnDefAt(index)
	if !found {
		return false, false
	}
	return cd.nullable, true
}

// columnDefAt returns the definition of the projected column at index.
// Card 30: the metadata comes from the plan's compiled projection
// (r.defs), so attribute-lookup columns carry their Prepare-time
// nullable TEXT/BIGINT metadata; the table lookup remains as a
// defensive fallback for hand-constructed Rows.
func (r *Rows) columnDefAt(index int) (columnDef, bool) {
	if index < 0 || index >= len(r.cols) {
		return columnDef{}, false
	}
	if index < len(r.defs) {
		return r.defs[index], true
	}
	return r.td.lookupColumn(r.cols[index])
}

// pollCtx returns the query context's error if it has been canceled.
// The select on Done avoids the mutex inside cancelCtx.Err() on the
// per-row hot path; Err() is called only once cancellation is
// observed.
func (r *Rows) pollCtx() error {
	if r.ctx == nil {
		return nil
	}
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	default:
		return nil
	}
}

// testScanHook is a test-only hook (card 11, decision D37): when
// non-nil, both scan loops call it after each decoded row with the
// 1-based count of rows scanned so far in this query. Tests use it to
// cancel the query context at a deterministic point INSIDE a single
// Next call - with ORDER BY the whole scan runs inside the first Next
// (D22), so without a hook a mid-scan cancel there could only be
// timed with sleeps. It is nil in production and must stay nil
// outside tests; no test runs in parallel, so the plain variable is
// race-free.
var testScanHook func(scanned int64)

// testSortHook and testSortCompareHook are test-only hooks (card 24,
// finding 11, decision D75) for the ordered-result phase, which
// testScanHook cannot reach: testSortHook is called once at sortBuffer
// entry, immediately before the pre-sort cancellation poll (a test
// cancels there to sit AFTER collection but BEFORE the sort);
// testSortCompareHook is called from the sort comparator on every
// comparison (a test cancels on the first comparison to sit DURING the
// sort). Both are nil in production - one predictable nil-check branch
// at sort entry and one per comparison, the same accepted pattern as
// testScanHook's per-row check (D37) - and must stay nil outside
// tests; no test runs in parallel, so the plain variables are
// race-free.
var testSortHook func()
var testSortCompareHook func()

// testPairHook is a test-only hook (card 28, doc/13 sketch 4) for
// join execution: called in nextJoinCandidate per emitted pair,
// immediately BEFORE the per-pair cancellation poll, with the 0-based
// count of pairs emitted so far in this execution. Tests use it to
// cancel the query context at a deterministic point MID-BUCKET - a
// bucket with duplicate composite keys emits several pairs for one
// left record, and no between-Next cancellation point can sit inside
// that run - without sleeps or timing. It is nil in production (one
// predictable nil-check branch per pair) and must stay nil outside
// tests; no test runs in parallel, so the plain variable is
// race-free.
var testPairHook func(emitted int64)

// Close implements driver.Rows. It is idempotent and never blocks
// (gotcha 4).
//
// Card 25 (review lower-priority note): Close also RELEASES the heavy
// internal references - the sorted row buffer (r.buf), the evaluation
// state (r.ectx, r.where), the compiled projection and order terms
// (r.projs, r.orderBy, card 30), the plan and order terms, the scanner
// (whose bufio.Reader carries the multi-MiB line buffer and whose zstd
// decoder holds frame windows) and the query context. database/sql keeps the
// driver.Rows reachable for the lifetime of a retained *sql.Rows
// (sql.go:3539-3568), so without this a caller retaining a closed
// *sql.Rows retained the whole ordered result, even for LIMIT 1. The
// release preserves everything a closed row set must still answer:
// metadata (Columns and the ColumnType* methods read r.cols and r.td,
// which are kept), the sticky error (r.err is kept, and Next keeps
// returning io.EOF after Close exactly as before - the closed check
// precedes the error check), and idempotence (the r.closed flag).
// No post-Close path dereferences the cleared fields: Next returns
// io.EOF on the closed check first, and the scan loops are only
// reachable from Next.
//
// Card 28: Close also releases the join execution state (r.js) - the
// index buckets, the probe cursor, a still-running build's right
// scanner and the budget counter - idempotently, on EOF, early LIMIT,
// error, cancellation and explicit Close alike.
//
// Card 36 (R7): Close centralizes the input completion through
// completeInput - the scanners are closed exactly once across all
// paths (normal EOF, early LIMIT, ordered/grouped collection, the
// join build, error, cancellation and explicit Close), the retained
// candidate and join-wrapper references are cleared, and a close
// failure is returned here even when an earlier Next already
// completed the input (recorded in r.closeErr). A second Close still
// returns nil (idempotence).
func (r *Rows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	cerr := r.completeInput()
	r.js = nil
	r.gstate = nil // card 32: release the groups, key index and budget counter
	r.buf = nil
	r.ectx = nil
	r.where = nil
	r.orderBy = nil
	r.projs = nil
	r.plan = nil
	r.ctx = nil
	return cerr
}

// completeInput finishes the input side of the execution exactly once
// (card 36, R7): it closes the signal scanner and any still-running
// join right scanner, releases the join input (index, probe cursor,
// wrappers) and clears the retained candidate references, so a
// finished or closed Rows pins no decoded record, raw line or wrapper
// - previously r.cand.recs survived Close and could pin a whole
// decoded map (including a large unselected body) after "SELECT
// row_order FROM logs LIMIT 1", and the join records pointed inside
// js, retaining the wrappers, the last raw right line and decoded
// records even after r.js = nil. A close failure is wrapped with the
// data file name, recorded in r.closeErr and returned; later calls
// return the recorded error without touching anything (idempotent).
// Callers decide how the error propagates: normal completion turns it
// into a non-EOF Next error, error paths keep their primary error.
func (r *Rows) completeInput() error {
	if r.inputDone {
		return r.closeErr
	}
	r.inputDone = true
	var err error
	if r.scanner != nil {
		if cerr := r.scanner.Close(); cerr != nil {
			err = fmt.Errorf("dtelsql: scan %s: closing: %w", r.scanner.Name(), cerr)
		}
		r.scanner = nil
	}
	if r.js != nil && r.js.rightScanner != nil {
		if cerr := r.js.rightScanner.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("dtelsql: scan %s: closing: %w", r.js.rightScanner.Name(), cerr)
		}
		r.js.rightScanner = nil
	}
	r.releaseJoinInput()
	r.cand.recs[0] = nil
	r.cand.recs[1] = nil
	r.cand.line = 0
	if err != nil {
		r.closeErr = err
	}
	return err
}

// releaseJoinInput releases the join execution's input-side storage
// (card 28): the index buckets and the probe cursor, including the
// retained wrapper references (card 36, R7 - join.go joinState.release
// clears them). Called from completeInput on every completion path so
// buckets, the current pair and the wrappers are not retained past
// the end of probing - in particular before sorting. Idempotent; a
// no-op for single-table scans. The still-running build's right
// scanner is closed by completeInput itself, which captures its
// error.
func (r *Rows) releaseJoinInput() {
	if r.js == nil {
		return
	}
	r.js.release()
}

// Next implements driver.Rows.
func (r *Rows) Next(dest []driver.Value) error {
	if r.closed {
		return io.EOF
	}
	if r.err != nil {
		return r.err
	}
	if r.done {
		return io.EOF
	}
	if r.gstate != nil {
		// Card 32: an aggregate query. The first call runs the whole
		// accumulation (a positive LIMIT cannot stop the input scan,
		// doc/16), then output streams or serves the sorted buffer.
		return r.nextGrouped(dest)
	}
	if len(r.orderBy) > 0 {
		return r.nextOrdered(dest)
	}
	return r.nextStreaming(dest)
}

// nextCandidate obtains the next input unit of the pipeline (card 27,
// doc/13 sketch 2): poll the context, pull the next scanner row,
// advance row_order, run the test hook and wrap the decoded record in
// the reused candidate (slot 0 only for an ordinary scan). For a join
// execution (card 28) it delegates to nextJoinCandidate, which builds
// the right index on the first call and then emits (left, hit) pairs
// with per-side lines. It returns io.EOF exactly at end of data; scan
// and cancellation errors go through fail (sticky). The returned
// *candidate is r.cand, REUSED on the next call - callers must not
// retain it.
func (r *Rows) nextCandidate() (*candidate, error) {
	if r.js != nil {
		return r.nextJoinCandidate()
	}
	if err := r.pollCtx(); err != nil {
		return nil, r.fail(err)
	}
	row, err := r.scanner.Next()
	if errors.Is(err, io.EOF) {
		return nil, io.EOF
	}
	if err != nil {
		return nil, r.fail(err)
	}
	r.order++
	if testScanHook != nil {
		testScanHook(r.order)
	}
	r.cand.recs[0] = r.td.newRecord(r.runID, r.order, row)
	r.cand.recs[1] = nil
	r.cand.line = row.Line
	return &r.cand, nil
}

// nextPassing returns the next candidate that survives WHERE (card 27,
// doc/13 sketch 2): it loops nextCandidate until a survivor, EOF or an
// error, so the duplicated filter loops of the pre-card-27
// nextStreaming and bufferRows live in exactly one place. WHERE
// evaluation errors are wrapped with the candidate's file and line.
func (r *Rows) nextPassing() (*candidate, error) {
	for {
		cand, err := r.nextCandidate()
		if err != nil {
			return nil, err
		}
		if r.where == nil {
			return cand, nil
		}
		match, werr := r.where(cand, r.ectx)
		if werr != nil {
			// Review 3 R7: filter evaluation errors attribute
			// side-aware (failEval), not to the slot-0 line only.
			return nil, r.failEval(werr, cand)
		}
		if match {
			return cand, nil
		}
	}
}

// nextStreaming serves rows without ORDER BY: obtain the next passing
// candidate, project it directly into dest, stop early at LIMIT.
//
// Card 36 (R7): both completion paths go through completeInput. At
// clean EOF a close failure is returned as a non-EOF error (sticky)
// instead of io.EOF; at the early LIMIT stop the row is already
// projected into dest, so the close failure is recorded sticky and
// surfaces on the next Next call or through Close.
func (r *Rows) nextStreaming(dest []driver.Value) error {
	cand, err := r.nextPassing()
	if errors.Is(err, io.EOF) {
		r.done = true
		if cerr := r.completeInput(); cerr != nil {
			r.err = cerr
			return cerr
		}
		return io.EOF
	}
	if err != nil {
		return err
	}
	if err := r.project(cand, dest); err != nil {
		// Review 3 R7: computed-column evaluation errors attribute
		// side-aware (failEval), not to the slot-0 line only.
		return r.failEval(err, cand)
	}
	r.n++
	if r.limit >= 0 && r.n >= r.limit {
		// LIMIT without ORDER BY stops the scan early. Which rows
		// are returned is arbitrary: no global order exists
		// (GOAL.md decision 5); in practice these are the first n
		// matching rows in capture (append) order. For a join these
		// are the first n surviving PAIRS, and the stop can land
		// partway through a bucket (card 28); the unreached hits and
		// the index are released here.
		r.done = true
		if cerr := r.completeInput(); cerr != nil {
			// The row is already in dest; the close failure
			// surfaces on the next Next call or through Close.
			r.err = cerr
		}
	}
	return nil
}

// nextOrdered serves rows with ORDER BY: buffer the filtered rows on
// first call, sort once the scan completes, then serve with LIMIT.
func (r *Rows) nextOrdered(dest []driver.Value) error {
	if r.scanning {
		if err := r.bufferRows(); err != nil {
			return err
		}
	}
	if r.pos >= len(r.buf) || (r.limit >= 0 && r.served >= r.limit) {
		r.done = true
		return io.EOF
	}
	// Card 24 (finding 11, decision D75): poll before publishing each
	// ordered row. Previously the first ordered result could be
	// delivered at driver level without rechecking the context after
	// the sort; now a cancellation observed any time before the publish
	// fails the Next instead of handing out a row.
	if err := r.pollCtx(); err != nil {
		return r.fail(err)
	}
	copy(dest, r.buf[r.pos].vals)
	r.pos++
	r.served++
	return nil
}

// bufferRows scans the whole signal via nextPassing, keeping only the
// surviving candidates, and copies their order keys and projected
// values into bufRow (the reused candidate itself is never retained).
//
// Card 28: a JOIN execution charges its ORDER BY buffer to the join
// budget (doc/13 sketch 4: ORDER BY can materialize every surviving
// pair even with LIMIT 10 - "include that buffer in the join budget"),
// before each allocation: the key/value slots plus a documented
// allowance up front, the retained string contents before the append.
// Ordinary single-table sorts keep their pre-card-28 behavior - no
// charge.
func (r *Rows) bufferRows() error {
	for {
		cand, err := r.nextPassing()
		if errors.Is(err, io.EOF) {
			r.scanning = false
			// Card 36 (R7): the input completion is centralized;
			// a close failure fails the query instead of being
			// discarded before the sort.
			if cerr := r.completeInput(); cerr != nil {
				r.err = cerr
				return cerr
			}
			if err := r.sortBuffer(); err != nil {
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}
		if r.js != nil {
			// Slot space (card 36, R10: ONE architecture-aware
			// driver.Value slot allowance, 16 bytes on amd64,
			// converted to int64 BEFORE the multiplication) plus
			// the documented per-row allowance, charged BEFORE the
			// makes.
			slots := driverValueSlotBytes * int64(len(r.orderBy)+len(r.cols))
			if err := r.js.budget.charge(slots+joinBufRowAllowanceBytes, "sort"); err != nil {
				return r.fail(err)
			}
		}
		br := bufRow{
			keys: make([]driver.Value, len(r.orderBy)),
			vals: make([]driver.Value, len(r.cols)),
		}
		for i, term := range r.orderBy {
			v, cerr := term.eval(cand, r.ectx)
			if cerr != nil {
				// Review 3 R7: sort-key evaluation errors attribute
				// side-aware (failEval), not to the slot-0 line only.
				return r.failEval(cerr, cand)
			}
			br.keys[i] = v
		}
		for i, pj := range r.projs {
			v, cerr := pj.eval(cand, r.ectx)
			if cerr != nil {
				// Review 3 R7: computed-column evaluation errors
				// attribute side-aware (failEval).
				return r.failEval(cerr, cand)
			}
			br.vals[i] = v
		}
		if r.js != nil {
			// Charge the retained string contents before the append.
			var strBytes int64
			for _, v := range br.keys {
				if s, ok := v.(string); ok {
					strBytes += int64(len(s))
				}
			}
			for _, v := range br.vals {
				if s, ok := v.(string); ok {
					strBytes += int64(len(s))
				}
			}
			if err := r.js.budget.charge(strBytes, "sort"); err != nil {
				return r.fail(err)
			}
			r.js.budget.rows++
			r.js.budget.outputs++ // card 36, R10: buffered outputs counted separately
		}
		r.buf = append(r.buf, br)
	}
}

// sortBuffer sorts the buffered rows by the ORDER BY terms. The sort
// is stable, so rows with equal keys keep their capture order.
//
// Card 24 (finding 11, decision D75): the context is polled BEFORE the
// sort and again AFTER it, before any ordered row is published. The
// review allows either fully cancellable sorted batches with merges or
// a precisely documented delay; this driver documents the delay (see
// the decision entry for the effort/risk rationale): a cancellation
// that arrives DURING the sort is observed when the sort completes -
// the delay is one stable sort of the buffered filtered rows - and is
// then reported before the first ordered row is delivered, so no row
// is ever published after a cancellation the driver has observed. The
// comparator itself is unchanged and never swapped partway through a
// sort (the review's requirement); the test-only testSortCompareHook
// only cancels the context, it cannot affect ordering.
func (r *Rows) sortBuffer() error {
	if testSortHook != nil {
		testSortHook()
	}
	if err := r.pollCtx(); err != nil {
		return r.fail(err)
	}
	terms := r.orderBy
	sort.SliceStable(r.buf, func(i, j int) bool {
		if testSortCompareHook != nil {
			testSortCompareHook()
		}
		a, b := r.buf[i].keys, r.buf[j].keys
		for t, term := range terms {
			c := compareOrderValues(a[t], b[t])
			if term.desc {
				c = -c
			}
			if c != 0 {
				return c < 0
			}
		}
		return false
	})
	// Post-sort poll: a cancellation that arrived during the sort is
	// observed here, before any ordered result is published (D75).
	if err := r.pollCtx(); err != nil {
		return r.fail(err)
	}
	return nil
}

// compareOrderValues defines the total order used by ORDER BY: NULLs
// sort last on ASC and first on DESC (the PostgreSQL default); within
// non-NULL values bools sort before numbers before strings, and values
// of the same type compare naturally. Per-column types are homogeneous
// in practice, so the cross-type ranking only matters for hand-written
// rows.
func compareOrderValues(a, b driver.Value) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return 1 // nil is greatest: ASC puts NULLs last
	}
	if b == nil {
		return -1
	}
	ra, rb := orderRank(a), orderRank(b)
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	switch ra {
	case 0: // bool
		ab, bb := a.(bool), b.(bool)
		switch {
		case ab == bb:
			return 0
		case !ab:
			return -1
		default:
			return 1
		}
	case 1: // numeric
		return compareNumeric(a, b)
	default: // string
		return strings.Compare(a.(string), b.(string))
	}
}

// orderRank ranks non-NULL value types for ORDER BY: bool < numeric <
// string.
func orderRank(v driver.Value) int {
	switch v.(type) {
	case bool:
		return 0
	case int64, float64:
		return 1
	default:
		return 2
	}
}

// project fills dest with the planned output columns of one candidate,
// evaluating each compiled projection term (a plain column reference
// through the candidate's value(ref) accessor, or an attribute lookup
// routed to its bound side, cards 26-27).
func (r *Rows) project(cand *candidate, dest []driver.Value) error {
	for i, pj := range r.projs {
		v, err := pj.eval(cand, r.ectx)
		if err != nil {
			return err
		}
		dest[i] = v
	}
	return nil
}

// fail records a scan error as sticky and stops the scan. Context
// cancellation errors go through here unwrapped, so errors.Is(err,
// context.Canceled) holds for the caller. Card 36 (R7): fail finishes
// the input through completeInput - a cleanup close failure never
// replaces the primary error; it rides along joined, so errors.Is
// identity holds for BOTH the primary error and the close failure.
func (r *Rows) fail(err error) error {
	r.done = true
	if cerr := r.completeInput(); cerr != nil {
		err = errors.Join(err, cerr)
	}
	r.err = err
	return err
}

// failRow records a row conversion or evaluation error, naming the
// file and line (GOAL.md decision 4). Card 28: an error already
// wrapped with its owning side's context (sideError, from
// sideWrapRecord in a join execution) passes through unwrapped, so a
// right-hand conversion error never gets the left line number.
func (r *Rows) failRow(err error, line int) error {
	var se *sideError
	if errors.As(err, &se) {
		return r.fail(err)
	}
	return r.fail(fmt.Errorf("dtelsql: scan %s: line %d: %w", r.srcName, line, err))
}

// failEval attributes a computed-column, filter or sort-key
// evaluation error to the input that triggered it (review 3 R7,
// reusing failAgg's side-aware formatting): an error already wrapped
// with its owning side's context (sideError, from a conversion inside
// the input evaluation) passes through unwrapped, so wrapped
// conversion errors are preserved. An evaluation over a join PAIR is
// pair-dependent - the expression may read several columns of either
// side and no single triggering value exists - so both partners'
// file, line and alias are named, exactly like failAgg's COUNT(*)
// branch (previously only the slot-0 line was named, blaming logs
// line 3 for a divisor that came from spans line 2). A single-table
// scan has one present record, so it keeps the ordinary file+line
// shape byte-identical through failRow. Bound values are never
// echoed: the attribution names files, lines and aliases only.
func (r *Rows) failEval(err error, cand *candidate) error {
	var se *sideError
	if errors.As(err, &se) {
		return r.fail(err)
	}
	var partners []string
	for _, rec := range cand.recs {
		if rec == nil {
			continue
		}
		if sw, ok := rec.(*sideWrapRecord); ok {
			partners = append(partners, fmt.Sprintf("%s: line %d (source %q)", sw.file, rec.lineNo(), sw.alias))
		} else {
			partners = append(partners, fmt.Sprintf("%s: line %d", r.srcName, rec.lineNo()))
		}
	}
	if len(partners) > 1 {
		return r.fail(fmt.Errorf("dtelsql: scan %s: %w", strings.Join(partners, " and "), err))
	}
	return r.failRow(err, cand.line)
}
