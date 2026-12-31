package dtelsql

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"unsafe"
)

// Card 28 (direction chain step 4, second half; doc/13-join-proposal.md
// delivery step 3 and implementation sketch sections 3-4): JOIN
// execution over the bound sources of cards 26-27.
//
// Model (doc/13 sketch 3): build a bounded hash index on the RIGHT
// source - map[joinKey][]joinEntry, appended in right scan order,
// keyed by a struct of the two exact TEXT key components, never
// delimiters or a truncated hash - then stream the LEFT source in
// capture order and probe. Each indexed row retains an OWNED copy of
// its validated raw line, copied once after the budget check, so
// non-key fields decode lazily at probe time through the ordinary
// decodeRow and tableDef record machinery. A self-join reads its
// signal twice via Run.Scan (trading I/O for a simple streaming
// probe); neither side uses .idx or assumes sorted input. The right
// scanner is finished and closed before the left one opens.
//
// Semantics (doc/13 SQL contract): exact TEXT key comparison - no
// numeric parsing, lowercasing, timestamp tolerance or normalization;
// any NULL component means no match, including NULL against NULL;
// empty strings are values. Duplicate right keys yield all their rows
// (m left x n right = m*n pairs, visited one pair at a time - a single
// hot key never allocates the Cartesian product); LEFT emits exactly
// one NULL-extended pair per unmatched left record. Iteration is left
// capture order, then right capture order per key; a stable sort
// preserves that order for ties. ON is applied by the probe itself,
// then WHERE to each resulting pair including NULL extensions; a
// matched pair rejected by WHERE never earns a synthetic unmatched
// replacement, and no filter is pushed across a LEFT join.
//
// Cost and limits (doc/13 sketch 4, LEAD-A3): one fresh budget counter
// per execution across build AND sort buffering (joinBudget), charging
// raw bytes, key bytes, bucket and entry storage and buffered
// order/projected values including string contents, always before the
// allocation it pays for, with overflow-safe subtraction and
// documented conservative allowances per map key, entry and buffered
// row. This bounds ACCOUNTED storage, not process RSS. Exhaustion
// fails the query with an errors.Is-compatible ErrJoinBudget naming
// the phase, the configured limit and the retained row count,
// observable through Rows.Err; hits are never dropped, output never
// truncated silently, and there is no fallback to repeated file scans.
// The index is released as soon as probing finishes, before sorting.
// A full right scan precedes the first pair even for LIMIT 1, so bad
// right envelopes and key errors can fail a small query; a streaming
// LIMIT can still avoid reading a bad left tail.
//
// Cancellation (doc/13 sketch 4): the context is checked at execution
// entry (exec.go), during both scans (scanner polls plus per-row polls
// here), between bucket hits (per emitted pair, with the test-only
// testPairHook sitting just before the poll so tests cancel
// deterministically mid-bucket without sleeps), before delivery and
// through the existing sort path. errors.Is identity for context
// errors is preserved. Close on EOF, early LIMIT, error, cancellation
// or explicit Close releases scanners, the current pair, buckets and
// sort storage idempotently.

// ErrJoinBudget marks join budget exhaustion (card 28, LEAD-A3). The
// returned error wraps this sentinel and names the phase (build or
// sort), the configured limit and the retained row count; callers
// test it with errors.Is through Rows.Err.
var ErrJoinBudget = errors.New("dtelsql: join budget exhausted")

// Documented conservative allowances (card 28, doc/13 sketch 4: "use
// a documented conservative allowance per map key"). They cover Go
// structure overhead the explicit byte charges do not see: map bucket
// overhead plus the key struct's string headers per distinct key, the
// entry struct plus amortized slice growth per indexed row, and the
// bufRow struct plus amortized result-slice growth per buffered row.
// They are allowances, not measurements; the budget bounds ACCOUNTED
// storage, not process RSS - decoder buffers, transient maps, Go
// allocator overhead and concurrent queries need extra headroom.
const (
	joinKeyAllowanceBytes    = 64 // per distinct map key
	joinEntryAllowanceBytes  = 48 // per indexed entry
	joinBufRowAllowanceBytes = 48 // per buffered ORDER BY row
)

// driverValueSlotBytes is the ONE architecture-aware allowance for a
// driver.Value interface slot (card 36, R10): an interface value is
// two machine words (type pointer plus data pointer) - 16 bytes on
// amd64, 8 on 32-bit platforms. Every per-slot budget charge (the
// group key copies and both sort paths) uses this single allowance,
// already an int64 so it is converted BEFORE the multiplication and
// the product cannot overflow int. Previously key copies and both
// sort paths charged a hard-coded 8 bytes per slot, understating the
// two backing arrays of a wide row deterministically (100 projected
// values plus one sort key need 1616 bytes per row on amd64 versus
// the 808 charged).
const driverValueSlotBytes = int64(unsafe.Sizeof(driver.Value(nil)))

// joinKey is the composite ON key of one indexed right row or one
// probed left row (doc/13 sketch 3): the trace_id equality component
// and the second key's component (span_id or parent_id), both exact
// TEXT values.
type joinKey struct{ trace, id string }

// joinEntry is one indexed right row (doc/13 sketch 3): its physical
// line, its right-side row_order and an OWNED copy of the validated
// raw line (without the line ending), retained so non-key fields
// decode lazily at probe time.
type joinEntry struct {
	line  int
	order int64
	raw   []byte
}

// joinIndex is the hash index built on the RIGHT source: buckets
// appended in right scan order per composite key. Output never ranges
// over the map; the probe looks keys up.
type joinIndex struct {
	buckets map[joinKey][]joinEntry
}

// joinBudget is one execution's accounted-storage counter (card 28,
// LEAD-A3): fresh per execution across index build AND sort
// buffering, including prepared-statement reuse. charge always
// happens BEFORE the allocation it pays for and subtracts
// overflow-safely. Card 32 (ISSUE 11(j)): the same counter also
// serves a grouped query - a grouped join shares this ONE counter
// with the smaller of the resolved join and group limits (join phases
// charge via charge, grouping phases via chargeGroup), and a grouped
// single-table query allocates the same struct fresh with the group
// limit. The type name stays joinBudget to keep card 28's white-box
// tests and comments valid.
//
// Card 36 (R10): limitBy records which option imposed the EFFECTIVE
// limit (for a grouped join the phase option printed can differ from
// the option imposing the minimum - the exhaustion message reports
// both), and the retained rows are counted per category - groups,
// index entries and buffered outputs separately - in addition to the
// rows total, because group paths previously never incremented rows
// at all and exhaustion reported zero retained rows.
type joinBudget struct {
	limit   int64
	limitBy string // option name that imposed the effective limit
	used    int64
	rows    int64 // retained rows total (groups + index entries + buffered outputs)
	groups  int64 // current groups (card 36, R10)
	entries int64 // join index entries (card 36, R10)
	outputs int64 // buffered output rows, both sort paths (card 36, R10)
}

// charge accounts n bytes against the budget, failing with an
// errors.Is-compatible ErrJoinBudget when the charge would exceed the
// configured limit. The subtraction is overflow-safe: the invariant
// used <= limit holds, so limit-used cannot wrap and the comparison
// is exact.
func (b *joinBudget) charge(n int64, phase string) error {
	return b.chargeAs(n, phase, ErrJoinBudget, "Options.JoinBudgetBytes")
}

// chargeGroup accounts n bytes against the same counter for a grouping
// allocation (card 32, doc/16 sketch 3), failing with an
// errors.Is-compatible ErrGroupBudget. Sharing the counter with the
// join build is what keeps a grouped join from silently doubling its
// allowance (ISSUE 11(j)).
func (b *joinBudget) chargeGroup(n int64, phase string) error {
	return b.chargeAs(n, phase, ErrGroupBudget, "Options.GroupBudgetBytes")
}

// chargeAs is the shared charging path of charge and chargeGroup; the
// sentinel and the option name identify the failing phase's operator.
// Card 36 (R10): the exhaustion message reports the retained rows per
// category (groups, index entries, buffered outputs separately), the
// EFFECTIVE limit and the limiting option(s) - the failing operator's
// option and, when different, the option that imposed the effective
// minimum (a grouped join shares one counter with the smaller of the
// two resolved limits, so a join-phase failure can print the group
// option as the limiting one). The sentinel stays tied to the failing
// operator.
func (b *joinBudget) chargeAs(n int64, phase string, sentinel error, optName string) error {
	if n <= 0 {
		return nil
	}
	if n > b.limit-b.used {
		limitBy := ""
		if b.limitBy != "" && b.limitBy != optName {
			limitBy = "; effective limit imposed by " + b.limitBy
		}
		return fmt.Errorf("%w: phase %s: %d bytes accounted across %d retained rows (%d groups, %d index entries, %d buffered outputs) would exceed the effective limit of %d bytes (%s%s; accounted storage, not process RSS - raise the budget or bound concurrency with sql.DB.SetMaxOpenConns)",
			sentinel, phase, b.used+n, b.rows, b.groups, b.entries, b.outputs, b.limit, optName, limitBy)
	}
	b.used += n
	return nil
}

// release returns n bytes to the counter as data is discarded (card
// 32, doc/16 sketch 3: "release charges as data is discarded") - used
// when a MAX(TEXT) extremum is replaced and the old string's charge is
// given back. The caller only releases bytes it previously charged, so
// used stays non-negative; the clamp is defensive.
func (b *joinBudget) release(n int64) {
	if n <= 0 {
		return
	}
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
}

// sideError marks a field error already wrapped with its owning
// side's file, alias and line (card 28, doc/13 sketch 2: "Wrap field
// errors at lookup using the owning side, so a right-hand conversion
// error never gets the left line number"). Rows.failRow passes it
// through instead of wrapping it again with the slot-0 context.
type sideError struct{ err error }

func (e *sideError) Error() string { return e.err.Error() }
func (e *sideError) Unwrap() error { return e.err }

// sideWrapRecord decorates one side's record in a join execution,
// wrapping every field error with the owning side's context: the data
// file name, the physical line and the source's visible name (the
// alias - required to distinguish the two sides of a self-join, which
// read the same file). Single-table scans install no wrapper, so
// their error shapes stay byte-identical.
type sideWrapRecord struct {
	record
	file  string
	alias string
}

func (s *sideWrapRecord) wrap(err error) error {
	return &sideError{fmt.Errorf("dtelsql: scan %s: line %d (source %q): %w", s.file, s.record.lineNo(), s.alias, err)}
}

func (s *sideWrapRecord) column(name string) (driver.Value, error) {
	v, err := s.record.column(name)
	if err != nil {
		return nil, s.wrap(err)
	}
	return v, nil
}

func (s *sideWrapRecord) attrLookup(l *lookup) (driver.Value, error) {
	v, err := s.record.attrLookup(l)
	if err != nil {
		return nil, s.wrap(err)
	}
	return v, nil
}

// lazyJoinRecord is the right-side record of one emitted pair (card
// 28, doc/13 sketch 3): the ON key columns read straight from the
// bucket key - no decode, because the key was extracted from this very
// row at build time through the same column readers - and any other
// column decodes the retained raw line ONCE per pair through decodeRow
// and the tableDef record machinery, sharing the decode across all
// references within the pair. Errors stay lazy: an unmatched or
// filtered record never decodes, and a malformed non-key field that is
// never selected never fires. Rows reuses ONE lazyJoinRecord per
// execution, refilled per hit; the decoded inner record is dropped
// with each refill.
type lazyJoinRecord struct {
	td      tableDef
	runID   string
	line    int
	order   int64
	raw     []byte
	keyName [2]string // the right ON key column names, trace first
	keyVal  [2]string // their values, from the bucket key
	rec     record    // nil until the first non-key read
	err     error     // sticky decode error
}

func (l *lazyJoinRecord) lineNo() int { return l.line }

// reset refills the record for the next hit of the probe cursor.
func (l *lazyJoinRecord) reset(td tableDef, runID string, e joinEntry, key joinKey, keyName [2]string) {
	l.td = td
	l.runID = runID
	l.line = e.line
	l.order = e.order
	l.raw = e.raw
	l.keyName = keyName
	l.keyVal = [2]string{key.trace, key.id}
	l.rec = nil
	l.err = nil
}

func (l *lazyJoinRecord) column(name string) (driver.Value, error) {
	for i := range l.keyName {
		if l.keyName[i] == name {
			return l.keyVal[i], nil
		}
	}
	if err := l.force(); err != nil {
		return nil, err
	}
	return l.rec.column(name)
}

func (l *lazyJoinRecord) attrLookup(lk *lookup) (driver.Value, error) {
	if err := l.force(); err != nil {
		return nil, err
	}
	return l.rec.attrLookup(lk)
}

// force decodes the retained raw line once and builds the inner record
// through the tableDef machinery, supplying its original source
// position (line and row_order).
func (l *lazyJoinRecord) force() error {
	if l.err != nil {
		return l.err
	}
	if l.rec != nil {
		return nil
	}
	val, err := decodeRow(l.raw)
	if err != nil {
		l.err = err
		return err
	}
	l.rec = l.td.newRecord(l.runID, l.order, Row{Line: l.line, Value: val})
	return nil
}

// joinState is one join execution's mutable state (card 28): the
// budget counter, the built index, the probe cursor and the reused
// record wrappers. It belongs to one Rows (one execution); plan data
// stays immutable and shared across executions.
type joinState struct {
	run       *Run        // opened at execute; scanners open lazily at first Next
	budget    *joinBudget // fresh per execution, across build and sort
	leftOuter bool
	keys      []keyPair // normalized trace-first (validateJoinKeys)
	keyNames  [2]string // the RIGHT key column names, trace first

	built bool
	index *joinIndex

	// Probe cursor: the current left record's bucket and the hit
	// position within it. The cursor survives Next calls; hits are
	// visited one pair at a time, so a single hot key never
	// allocates the Cartesian product.
	hits   []joinEntry
	hitPos int
	curKey joinKey

	scanned int64 // rows scanned this query (both sides), for testScanHook
	pairs   int64 // candidate pairs emitted, for testPairHook

	rightScanner *SignalScanner // non-nil only while the build runs

	// Reused wrappers (no per-row allocation): leftWrap decorates
	// each fresh left record; rightWrap decorates the transient
	// build records and then the reused lazy right record.
	leftWrap  sideWrapRecord
	rightWrap sideWrapRecord
	rightLazy lazyJoinRecord
}

// release drops the index and the probe cursor (card 28: release the
// index as soon as probing finishes, before sorting; also on the
// early-LIMIT, error and Close paths). Card 36 (R7): it also clears
// the retained input references - the record wrappers, the probe key
// and the lazy right record - previously the join records pointed
// inside js, retaining the wrappers, the last raw right line and
// decoded records even after r.js = nil. Review 3 R8 (doc-18 ISSUE
// 31): the lazy record is zeroed WHOLE - clearing only raw, rec and
// err left keyVal holding two input strings (plus keyName, runID,
// line and order) until GC. Idempotent; nothing reads or refills the
// lazy record after a release (reset overwrites every field, and the
// probe cursor is dropped with the index).
func (js *joinState) release() {
	js.index = nil
	js.hits = nil
	js.hitPos = 0
	js.curKey = joinKey{}
	js.leftWrap.record = nil
	js.rightWrap.record = nil
	js.rightLazy = lazyJoinRecord{}
}

// extractJoinKey reads the ON key columns of one side's record through
// the normal column machinery (card 28): exact TEXT values, no numeric
// parsing, lowercasing or normalization. A NULL component means no
// match (including NULL against NULL), so ok is false; empty strings
// are values under the TEXT rules. keys is normalized trace-first by
// validateJoinKeys, so component 0 is the trace and component 1 the
// span/parent id. Field errors arrive already wrapped with the owning
// side's context when rec is a sideWrapRecord.
func extractJoinKey(rec record, keys []keyPair, side int) (key joinKey, ok bool, err error) {
	if len(keys) != 2 {
		return key, false, fmt.Errorf("dtelsql: internal error: join plan with %d ON keys, want exactly 2 (the LEAD-A2 whitelist)", len(keys))
	}
	for i, kp := range keys {
		rf := kp.left
		if side == 1 {
			rf = kp.right
		}
		v, err := rec.column(rf.name)
		if err != nil {
			return key, false, err
		}
		if v == nil {
			return key, false, nil // NULL component: no match
		}
		s, isStr := v.(string)
		if !isStr {
			return key, false, fmt.Errorf("column %s: join key is %T, expected a TEXT value", rf.name, v)
		}
		if i == 0 {
			key.trace = s
		} else {
			key.id = s
		}
	}
	return key, true, nil
}

// buildJoinIndex builds the hash index on the RIGHT source (card 28,
// doc/13 sketch 3). A full right scan precedes the first pair, even
// for LIMIT 1, so bad right envelopes and key errors can fail a small
// query. Each consumed line is already envelope-validated by the
// scanner (card 23 rules); the ON columns are read through the normal
// column machinery; NULL keys are skipped; every indexed row retains
// an OWNED copy of its validated raw line, copied once after the
// budget check - never a scanner buffer slice and never every decoded
// map. The right scanner is finished and closed BEFORE the left one
// opens; a self-join reads its signal twice via Run.Scan.
func (r *Rows) buildJoinIndex() error {
	js := r.js
	right := r.plan.sources[1]
	sc, err := js.run.Scan(right.td.signal)
	if err != nil {
		return r.fail(err)
	}
	sc.ctx = r.ctx
	js.rightScanner = sc
	defer func() {
		// Defensive cleanup for the error paths below; the happy
		// path closes the scanner explicitly before opening the
		// left one.
		if js.rightScanner != nil {
			js.rightScanner.Close()
			js.rightScanner = nil
		}
	}()
	js.rightWrap.file = sc.Name()
	js.rightWrap.alias = right.visible
	index := &joinIndex{buckets: make(map[joinKey][]joinEntry)}
	var order int64
	for {
		if err := r.pollCtx(); err != nil {
			return r.fail(err)
		}
		row, raw, err := sc.nextWithRaw()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// Scanner errors already name file and line.
			return r.fail(err)
		}
		order++
		js.scanned++
		if testScanHook != nil {
			testScanHook(js.scanned)
		}
		rec := right.td.newRecord(r.runID, order, row)
		js.rightWrap.record = rec
		key, ok, err := extractJoinKey(&js.rightWrap, js.keys, 1)
		if err != nil {
			return r.fail(err) // wrapped with the right side's context
		}
		if !ok {
			continue // NULL key component: no match possible
		}
		content := raw[:contentLen(raw)]
		// Charge BEFORE the copy and the append (doc/13 sketch 4):
		// raw bytes, key bytes, entry storage, and a documented
		// allowance per new map key.
		charge := int64(len(content)) + int64(len(key.trace)) + int64(len(key.id)) + joinEntryAllowanceBytes
		if _, exists := index.buckets[key]; !exists {
			charge += joinKeyAllowanceBytes
		}
		if err := js.budget.charge(charge, "build"); err != nil {
			return r.fail(err)
		}
		owned := make([]byte, len(content))
		copy(owned, content)
		index.buckets[key] = append(index.buckets[key], joinEntry{line: row.Line, order: order, raw: owned})
		js.budget.rows++
		js.budget.entries++ // card 36, R10: index entries counted separately
	}
	// Finish and close the right scanner BEFORE opening the left one
	// (doc/13 sketch 3). Card 36 (R7): a close failure propagates
	// instead of being discarded - the right-side build previously
	// closed its scanner and threw the result away.
	if err := sc.Close(); err != nil {
		js.rightScanner = nil
		return r.fail(fmt.Errorf("dtelsql: scan %s: closing: %w", sc.Name(), err))
	}
	js.rightScanner = nil
	left := r.plan.sources[0]
	lsc, err := js.run.Scan(left.td.signal)
	if err != nil {
		return r.fail(err)
	}
	lsc.ctx = r.ctx
	r.scanner = lsc
	// From now on the right wrapper decorates the reused lazy record.
	js.rightWrap.record = &js.rightLazy
	js.index = index
	js.built = true
	return nil
}

// nextJoinCandidate obtains the next input unit of a join execution
// (card 28, doc/13 sketch 3 nextCandidate): on the first call it
// builds the right index (deferred from execute), then it loops:
// while hits remain for the current left record it advances the hit
// cursor and returns the (left, hit) pair; otherwise it reads the next
// left record in capture order, extracts its key and sets the bucket.
// An empty bucket or a NULL key yields exactly one NULL-extended pair
// per unmatched left record under LEFT, and skips the record under
// INNER. The cursor survives Next calls. The returned *candidate is
// r.cand, REUSED on the next call - callers must not retain it.
func (r *Rows) nextJoinCandidate() (*candidate, error) {
	js := r.js
	if !js.built {
		if err := r.buildJoinIndex(); err != nil {
			return nil, err // already sticky via fail
		}
	}
	left := r.plan.sources[0]
	for {
		if err := r.pollCtx(); err != nil {
			return nil, r.fail(err)
		}
		if js.hitPos < len(js.hits) {
			// Another hit for the current left record: advance the
			// cursor and emit the pair. The context is polled per
			// emitted pair (LEAD-A2: duplicate composite keys can
			// fan out), with the test-only hook sitting just before
			// the poll so a test cancels deterministically
			// mid-bucket, without sleeps.
			if testPairHook != nil {
				testPairHook(js.pairs)
			}
			if err := r.pollCtx(); err != nil {
				return nil, r.fail(err)
			}
			e := js.hits[js.hitPos]
			js.hitPos++
			js.pairs++
			js.rightLazy.reset(r.plan.sources[1].td, r.runID, e, js.curKey, js.keyNames)
			r.cand.recs[1] = &js.rightWrap
			return &r.cand, nil
		}
		// No hit remains for the current left record: read the next
		// left record in capture order.
		row, err := r.scanner.Next()
		if errors.Is(err, io.EOF) {
			// Probing is finished: release the index BEFORE any
			// sorting (doc/13 sketch 4).
			js.release()
			return nil, io.EOF
		}
		if err != nil {
			return nil, r.fail(err)
		}
		r.order++
		js.scanned++
		if testScanHook != nil {
			testScanHook(js.scanned)
		}
		rec := left.td.newRecord(r.runID, r.order, row)
		js.leftWrap.record = rec
		r.cand.recs[0] = &js.leftWrap
		r.cand.recs[1] = nil
		r.cand.line = row.Line
		key, ok, err := extractJoinKey(&js.leftWrap, js.keys, 0)
		if err != nil {
			return nil, r.fail(err) // wrapped with the left side's context
		}
		js.hits = nil
		js.hitPos = 0
		if ok {
			js.curKey = key
			js.hits = js.index.buckets[key]
		}
		if len(js.hits) == 0 {
			if js.leftOuter {
				// Unmatched left record (NULL key or empty bucket):
				// exactly one NULL-extended pair, with the right
				// slot nil so every right reference reads NULL.
				js.pairs++
				return &r.cand, nil
			}
			continue
		}
		// Loop back to emit the first hit of the bucket.
	}
}
