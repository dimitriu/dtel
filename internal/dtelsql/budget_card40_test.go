package dtelsql

// Card 40 wave 3 (decision 18, phase 2): the JoinBudgetBytes /
// GroupBudgetBytes re-calibration measurements and boundary proofs
// (doc/22-full-capture-port-spec.md section F, wave 3 of section G;
// the 64 MiB defaults are provisional per GOAL.md card 40 and must be
// re-measured against the real runs). The negative controls are
// port_card40_controls_test.go; the lead records the decision in
// doc/07 and the result row in doc/19.
//
// What is measured (spec section F), on the REAL committed captures
// under testdata/full-capture/, on BOTH the direct (QueryerContext)
// and the prepared (StmtQueryContext) path, with GOMAXPROCS=2:
//
//	J1 petclinic-selected   unfiltered logs-spans join WITH sort
//	J2 petclinic-selected   unfiltered spans self-join WITH sort
//	J3 the ported joins as shipped, with ORDER BY l.row_order:
//	   linked-crash-log.sql and error-log-links.sql, on
//	   petclinic-selected and on openobserve-incident
//	G1 petclinic-selected   metrics GROUP BY attr('http.route')
//	   (LOW cardinality) and the openobserve-incident equivalent
//	G2 petclinic-selected   metrics GROUP BY ts_ns and the row_order
//	   variant (HIGH cardinality)
//	G3 petclinic-selected   grouped join (ONE shared counter, the
//	   smaller of the two limits applies)
//	G4 openobserve-incident equivalents of J1/J3/G1
//
// Method (spec section F, following join_bench_test.go, join_card28_test.go
// and agg_card32_test.go): white-box, root package. Join executions
// read r.js.budget.used per Next call and grouped executions read
// r.gstate.budget.used per Next call, tracking the peak across Next
// calls exactly like join_bench_test.go (the counter is monotonic
// within an execution except the MAX(TEXT) release, so the sampled
// peak is the true high-water accounted bytes). Accounted bytes are
// NOT raw file sizes and NOT process RSS; the process-level peak RSS
// per query is measured separately with the python3 RUSAGE_CHILDREN
// wrapper pattern of doc/19 section 6 and reported alongside (see the
// wave-3 report). If a named query does not exercise a particular
// counter, the test records that fact instead of inventing a
// measurement.
//
// Boundary proofs (spec section F, the join_card28_test.go:615 and
// agg_card32_test.go:1300 pattern): re-run with
// Options{JoinBudgetBytes/GroupBudgetBytes: measured} (must succeed)
// and measured-1 (must fail with ErrJoinBudget / ErrGroupBudget
// through Rows.Err), on both operators and both paths, through
// database/sql so the sentinel surfaces via Rows.Err exactly as a
// caller sees it. For the grouped join the proofs account for the
// ONE shared counter and the smaller-limit rule. No
// architecture-specific absolute byte value is pinned: every measured
// value is logged for the lead (t.Logf) and the boundaries are derived
// from the measurement at run time.
//
// Decision rule (spec section F): KEEP the 64 MiB defaults if the
// maximum measured peak is far below the default with headroom for
// the documented four-concurrent-join multiply; revisit when the max
// peak exceeds 1/8 of the default (8 MiB). The tests assert the rule
// (max peak < default/8 and 4x max peak < default) and log the full
// per-query table plus the headroom rationale for the KEEP draft.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// white-box measurement helpers
// ---------------------------------------------------------------------------

// budget40Procs pins GOMAXPROCS=2 for the measurement (the card
// working discipline) and restores the previous value afterwards. No
// test in this package runs t.Parallel, so the process-wide setting is
// safe.
func budget40Procs(t *testing.T) {
	t.Helper()
	prev := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
}

// budget40Measurement is one white-box execution's accounted high-water
// mark plus the counter-exercise facts.
type budget40Measurement struct {
	peakJoin  int64 // peak r.js.budget.used sampled per Next (joins)
	peakGroup int64 // peak r.gstate.budget.used sampled per Next (grouped)
	rows      int
	err       error
	joinCtr   bool // r.js != nil: the join counter was exercised
	groupCtr  bool // r.gstate != nil: the group counter was exercised
	shared    bool // grouped join: gstate.budget == js.budget (ONE counter)
	limit     int64
	limitBy   string
	groups    int64 // white-box retained-category counts at the peak
	entries   int64
	outputs   int64
}

// budget40Exec runs one execution white-box on one path (direct
// QueryerContext or prepared StmtQueryContext) and samples the
// accounted counters after every Next call, reading them before Close
// (Close releases r.js / r.gstate).
func budget40Exec(t *testing.T, dir string, opts Options, prepared bool, query string) budget40Measurement {
	t.Helper()
	c, err := NewConnector(dir, opts)
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	var rows driver.Rows
	if !prepared {
		qc, ok := conn.(driver.QueryerContext)
		if !ok {
			t.Fatal("Conn does not implement driver.QueryerContext")
		}
		rows, err = qc.QueryContext(context.Background(), query, nil)
	} else {
		st, perr := conn.Prepare(query)
		if perr != nil {
			t.Fatalf("Prepare: %v", perr)
		}
		defer st.Close()
		sqc, ok := st.(driver.StmtQueryContext)
		if !ok {
			t.Fatal("Stmt does not implement driver.StmtQueryContext")
		}
		rows, err = sqc.QueryContext(context.Background(), nil)
	}
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	r, ok := rows.(*Rows)
	if !ok {
		t.Fatalf("rows type %T, want *Rows", rows)
	}
	var m budget40Measurement
	dest := make([]driver.Value, len(r.cols))
	sample := func() {
		if r.js != nil {
			m.joinCtr = true
			if r.js.budget.used > m.peakJoin {
				m.peakJoin = r.js.budget.used
				m.limit = r.js.budget.limit
				m.limitBy = r.js.budget.limitBy
				m.groups = r.js.budget.groups
				m.entries = r.js.budget.entries
				m.outputs = r.js.budget.outputs
			}
		}
		if r.gstate != nil {
			m.groupCtr = true
			if r.gstate.budget.used > m.peakGroup {
				m.peakGroup = r.gstate.budget.used
				if !m.joinCtr {
					m.limit = r.gstate.budget.limit
					m.limitBy = r.gstate.budget.limitBy
				}
				m.groups = r.gstate.budget.groups
				m.entries = r.gstate.budget.entries
				m.outputs = r.gstate.budget.outputs
			}
			if r.js != nil && r.gstate.budget == r.js.budget {
				m.shared = true
			}
		}
	}
	for {
		err = r.Next(dest)
		sample()
		if errors.Is(err, io.EOF) {
			m.err = nil
			break
		}
		if err != nil {
			m.err = err
			break
		}
		m.rows++
	}
	sample()
	r.Close()
	return m
}

// budget40ExecDB runs one execution through database/sql (so budget
// errors surface via Rows.Err exactly as a caller sees them) on one
// path and returns the published row count and Rows.Err.
func budget40ExecDB(t *testing.T, dir string, opts Options, prepared bool, query string) (int, error) {
	t.Helper()
	c, err := NewConnector(dir, opts)
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	db := sql.OpenDB(c)
	defer db.Close()
	var rows *sql.Rows
	if !prepared {
		rows, err = db.Query(query)
	} else {
		st, perr := db.Prepare(query)
		if perr != nil {
			t.Fatalf("Prepare: %v", perr)
		}
		defer st.Close()
		rows, err = st.Query()
	}
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// budget40PathName names a query path for logs and subtests.
func budget40PathName(prepared bool) string {
	if prepared {
		return "prepared"
	}
	return "direct"
}

// ---------------------------------------------------------------------------
// the named queries (spec section F)
// ---------------------------------------------------------------------------

// budget40Queries returns the named measurements: name, run directory
// (relative to the repo root), SQL text and the operator whose counter
// the query must exercise ("join", "group" or "joingroup").
func budget40Queries(t *testing.T) []struct {
	name, run, sql, op string
} {
	t.Helper()
	pc := port40RunDir(t, port40PCRun)
	inc := port40RunDir(t, port40OOIncident)

	// J3: the ported joins AS SHIPPED, with ORDER BY l.row_order.
	// error-log-links.sql carries ORDER BY l.row_order in the file;
	// linked-crash-log.sql does not, so the ORDER BY the spec names is
	// appended to its shipped text.
	linked := strings.TrimRight(portReadSQL(t, "petclinic/linked-crash-log.sql"), "\n") + " ORDER BY l.row_order"
	links := portReadSQL(t, "openobserve/error-log-links.sql")

	return []struct {
		name, run, sql, op string
	}{
		{"J1-petclinic", pc,
			"SELECT l.row_order, s.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order",
			"join"},
		{"J2-petclinic", pc,
			"SELECT c.row_order, p.row_order FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id ORDER BY c.row_order",
			"join"},
		{"J3-linked-crash-log-petclinic", pc, linked, "join"},
		{"J3-error-log-links-petclinic", pc, links, "join"},
		{"J3-linked-crash-log-incident", inc, linked, "join"},
		{"J3-error-log-links-incident", inc, links, "join"},
		{"G4-J1-incident", inc,
			"SELECT l.row_order, s.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order",
			"join"},
		{"G1-petclinic", pc,
			"SELECT attr('http.route'), COUNT(*) FROM metrics WHERE name = 'http.server.request.duration' GROUP BY attr('http.route')",
			"group"},
		{"G4-G1-incident", inc,
			"SELECT attr('http.route'), COUNT(*) FROM metrics WHERE name = 'http.server.request.duration' GROUP BY attr('http.route')",
			"group"},
		{"G2-ts_ns-petclinic", pc,
			"SELECT ts_ns, COUNT(*) FROM metrics GROUP BY ts_ns",
			"group"},
		{"G2-row_order-petclinic", pc,
			"SELECT row_order, COUNT(*) FROM metrics GROUP BY row_order",
			"group"},
		{"G3-grouped-join-petclinic", pc,
			"SELECT l.sev, COUNT(*) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev",
			"joingroup"},
	}
}

// ---------------------------------------------------------------------------
// measurements
// ---------------------------------------------------------------------------

// TestBudgetCard40Measurements runs every named spec section F query
// white-box on both paths, asserts the counter-exercise facts and the
// direct/prepared agreement, and logs the per-query accounted-byte
// table for the lead. It also tracks the maximum peak across all
// queries for the KEEP/CHANGE decision rule.
func TestBudgetCard40Measurements(t *testing.T) {
	budget40Procs(t)
	queries := budget40Queries(t)

	var maxPeak int64
	var maxName string
	for _, q := range queries {
		t.Run(q.name, func(t *testing.T) {
			var peaks [2]int64
			var rows [2]int
			for i, prepared := range []bool{false, true} {
				m := budget40Exec(t, q.run, Options{}, prepared, q.sql)
				if m.err != nil {
					t.Fatalf("%s: execution error: %v", budget40PathName(prepared), m.err)
				}
				// Counter-exercise facts: record (never invent) what the
				// query does not exercise.
				switch q.op {
				case "join":
					if !m.joinCtr {
						t.Errorf("%s: join counter not exercised by a join query", budget40PathName(prepared))
					}
					if m.groupCtr {
						t.Errorf("%s: group counter exercised by a plain join query (want it unexercised - recorded, not measured)", budget40PathName(prepared))
					}
					peaks[i] = m.peakJoin
				case "group":
					if !m.groupCtr {
						t.Errorf("%s: group counter not exercised by a grouped query", budget40PathName(prepared))
					}
					if m.joinCtr {
						t.Errorf("%s: join counter exercised by a single-table grouped query (want it unexercised - recorded, not measured)", budget40PathName(prepared))
					}
					peaks[i] = m.peakGroup
				case "joingroup":
					if !m.joinCtr || !m.groupCtr {
						t.Errorf("%s: grouped join must exercise BOTH counters (join %v group %v)", budget40PathName(prepared), m.joinCtr, m.groupCtr)
					}
					if !m.shared {
						t.Errorf("%s: grouped join must share ONE counter (gstate.budget == js.budget)", budget40PathName(prepared))
					}
					if m.peakJoin != m.peakGroup {
						t.Errorf("%s: shared counter peaks differ: join %d group %d", budget40PathName(prepared), m.peakJoin, m.peakGroup)
					}
					peaks[i] = m.peakJoin
				}
				if peaks[i] <= 0 {
					t.Errorf("%s: accounted peak = %d, want > 0", budget40PathName(prepared), peaks[i])
				}
				rows[i] = m.rows
				t.Logf("MEASURE %-32s %-9s rows=%-5d peak-accounted-B=%-8d (limit %d by %s; retained: %d groups, %d index entries, %d buffered outputs)",
					q.name, budget40PathName(prepared), m.rows, peaks[i], m.limit, m.limitBy, m.groups, m.entries, m.outputs)
			}
			// The accounted charge is a function of the data and the
			// plan, not of the path: direct and prepared must agree.
			if peaks[0] != peaks[1] {
				t.Errorf("direct peak %d != prepared peak %d (the accounting must be path-independent)", peaks[0], peaks[1])
			}
			if rows[0] != rows[1] {
				t.Errorf("direct rows %d != prepared rows %d", rows[0], rows[1])
			}
			if peaks[0] > maxPeak {
				maxPeak = peaks[0]
				maxName = q.name
			}
		})
	}
	// The decision rule (spec section F): revisit the default when the
	// maximum realistic peak exceeds 1/8 of it (8 MiB of 64 MiB), and
	// check the documented four-concurrent-join multiply against one
	// default budget. Both are asserted, not merely logged; the actual
	// values go to the lead via the log.
	t.Logf("MAXIMUM peak-accounted-B across all named queries: %d (%s)", maxPeak, maxName)
	t.Logf("default join/group budget: %d bytes (64 MiB); max peak is %.4f%% of it; 1/8 revisit threshold: %d bytes",
		defaultJoinBudgetBytes, 100*float64(maxPeak)/float64(defaultJoinBudgetBytes), defaultJoinBudgetBytes/8)
	t.Logf("four concurrent joins at the max peak account %d bytes (%.4f%% of one default budget)",
		4*maxPeak, 100*float64(4*maxPeak)/float64(defaultJoinBudgetBytes))
	if maxPeak <= 0 {
		t.Fatalf("no measurement recorded a positive peak")
	}
	if maxPeak*8 >= defaultJoinBudgetBytes {
		t.Errorf("max peak %d reaches the 1/8 revisit threshold (%d): the 64 MiB default needs re-examination (stop and send the lead the measurements)",
			maxPeak, defaultJoinBudgetBytes/8)
	}
	if 4*maxPeak >= defaultJoinBudgetBytes {
		t.Errorf("four concurrent joins at the max peak account %d bytes, reaching one default budget %d: the concurrency multiply needs re-examination",
			4*maxPeak, defaultJoinBudgetBytes)
	}
}

// TestBudgetCard40GroupCardinality pins the group-cardinality facts
// behind G1/G2/G3 that the spec section F names, independently of the
// byte measurements: G1 is LOW cardinality (5 route groups on
// petclinic-selected; the incident run's http.server.request.duration
// points carry no http.route at all, so its single NULL key forms ONE
// group), G2's ts_ns variant is NOT the one-group-per-row worst case
// on this capture (22 distinct ts_ns values over 1110 metric rows -
// a spec section F discrepancy the lead should note: the row_order
// variant is the real 1110-group worst case), and G3 forms 4 sev
// groups (DEBUG, INFO, SEVERE, WARN among the joined logs,
// independently recomputed with jq). The counts are read white-box
// from the retained-groups counter and cross-checked against these
// independently derived values.
func TestBudgetCard40GroupCardinality(t *testing.T) {
	budget40Procs(t)
	pc := port40RunDir(t, port40PCRun)
	inc := port40RunDir(t, port40OOIncident)

	for _, tc := range []struct {
		name, run, sql string
		wantGroups     int64
	}{
		{"G1-petclinic", pc,
			"SELECT attr('http.route'), COUNT(*) FROM metrics WHERE name = 'http.server.request.duration' GROUP BY attr('http.route')",
			5}, // 5 distinct http.route values (jq: sort -u | wc -l)
		{"G4-G1-incident", inc,
			"SELECT attr('http.route'), COUNT(*) FROM metrics WHERE name = 'http.server.request.duration' GROUP BY attr('http.route')",
			1}, // no http.route attribute on any incident point -> one NULL group
		{"G2-ts_ns-petclinic", pc,
			"SELECT ts_ns, COUNT(*) FROM metrics GROUP BY ts_ns",
			22}, // 22 distinct ts_ns (jq) - NOT 1110: spec discrepancy
		{"G2-row_order-petclinic", pc,
			"SELECT row_order, COUNT(*) FROM metrics GROUP BY row_order",
			1110}, // one group per metric row (1110 rows, jq: wc -l)
		{"G3-grouped-join-petclinic", pc,
			"SELECT l.sev, COUNT(*) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev",
			4}, // DEBUG, INFO, SEVERE, WARN (jq unique over joined logs)
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := budget40Exec(t, tc.run, Options{}, false, tc.sql)
			if m.err != nil {
				t.Fatalf("execution error: %v", m.err)
			}
			if m.groups != tc.wantGroups {
				t.Errorf("retained groups = %d, want %d (independently derived with jq from the raw capture)", m.groups, tc.wantGroups)
			}
			if int64(m.rows) != tc.wantGroups {
				t.Errorf("output rows = %d, want %d (one row per group, no HAVING filter)", m.rows, tc.wantGroups)
			}
			t.Logf("CARDINALITY %-28s groups=%d rows=%d peak-accounted-B=%d", tc.name, m.groups, m.rows, m.peakGroup)
		})
	}
}

// ---------------------------------------------------------------------------
// boundary proofs
// ---------------------------------------------------------------------------

// budget40Boundary proves one query's exact budget boundary through
// database/sql on both paths: a budget equal to the measured accounted
// peak must succeed with the same row count as the default-budget run,
// and one byte less must fail with the wanted sentinel through
// Rows.Err. It returns the measured peak.
func budget40Boundary(t *testing.T, name, run, query, optName string, wantSentinel error, measure func(Options, bool) budget40Measurement) int64 {
	t.Helper()
	// Measure the accounted peak on both paths (they must agree).
	var peak int64
	var wantRows int
	for i, prepared := range []bool{false, true} {
		m := measure(Options{}, prepared)
		if m.err != nil {
			t.Fatalf("%s %s: measure error: %v", name, budget40PathName(prepared), m.err)
		}
		p := m.peakJoin
		if optName == "GroupBudgetBytes" {
			p = m.peakGroup
		}
		if i == 0 {
			peak = p
			wantRows = m.rows
		} else if p != peak {
			t.Fatalf("%s: direct peak %d != prepared peak %d", name, peak, p)
		}
	}
	if peak <= 0 {
		t.Fatalf("%s: measured peak %d, want > 0", name, peak)
	}
	for _, prepared := range []bool{false, true} {
		path := budget40PathName(prepared)
		opts := func(v int64) Options {
			if optName == "GroupBudgetBytes" {
				return Options{GroupBudgetBytes: v}
			}
			return Options{JoinBudgetBytes: v}
		}
		// Exactly the measured peak: must succeed with the same rows.
		nExact, errExact := budget40ExecDB(t, run, opts(peak), prepared, query)
		if errExact != nil {
			t.Errorf("%s %s: budget exactly %d must succeed, got error %v", name, path, peak, errExact)
		}
		if nExact != wantRows {
			t.Errorf("%s %s: exact budget published %d rows, want %d (the default-budget run)", name, path, nExact, wantRows)
		}
		// One byte less: must fail with the sentinel through Rows.Err.
		nUnder, errUnder := budget40ExecDB(t, run, opts(peak-1), prepared, query)
		if !errors.Is(errUnder, wantSentinel) {
			t.Errorf("%s %s: budget %d must fail with %v through Rows.Err, got rows=%d err=%v",
				name, path, peak-1, wantSentinel, nUnder, errUnder)
		}
		t.Logf("BOUNDARY %-32s %-9s measured=%-8d exact: rows=%d err=%v | under(%d): rows=%d sentinel=%v",
			name, path, peak, nExact, errExact, peak-1, nUnder, errors.Is(errUnder, wantSentinel))
	}
	return peak
}

// TestBudgetCard40JoinBoundaries proves the join-operator boundary for
// every named join query (J1, J2, J3 both joins on both runs, G4-J1):
// Options{JoinBudgetBytes: measured} succeeds and measured-1 fails with
// ErrJoinBudget through Rows.Err, on both the direct and the prepared
// path.
func TestBudgetCard40JoinBoundaries(t *testing.T) {
	budget40Procs(t)
	for _, q := range budget40Queries(t) {
		if q.op != "join" {
			continue
		}
		t.Run(q.name, func(t *testing.T) {
			budget40Boundary(t, q.name, q.run, q.sql, "JoinBudgetBytes", ErrJoinBudget,
				func(opts Options, prepared bool) budget40Measurement {
					return budget40Exec(t, q.run, opts, prepared, q.sql)
				})
		})
	}
}

// TestBudgetCard40GroupBoundaries proves the group-operator boundary
// for every named grouped query (G1 both runs, G2 both variants):
// Options{GroupBudgetBytes: measured} succeeds and measured-1 fails
// with ErrGroupBudget through Rows.Err, on both paths.
func TestBudgetCard40GroupBoundaries(t *testing.T) {
	budget40Procs(t)
	for _, q := range budget40Queries(t) {
		if q.op != "group" {
			continue
		}
		t.Run(q.name, func(t *testing.T) {
			budget40Boundary(t, q.name, q.run, q.sql, "GroupBudgetBytes", ErrGroupBudget,
				func(opts Options, prepared bool) budget40Measurement {
					return budget40Exec(t, q.run, opts, prepared, q.sql)
				})
		})
	}
}

// TestBudgetCard40GroupedJoinBoundaries proves the grouped-join
// boundary (G3) with the shared counter and the smaller-limit rule:
//   - ONE shared counter: gstate.budget == js.budget, and its limit is
//     the SMALLER of the two resolved options (white-box, both
//     orientations of the asymmetry);
//   - Options{Join: P, Group: P} (P = measured peak) succeeds on both
//     paths; one byte less on either option - so the smaller limit
//     drops to P-1 - fails with a budget sentinel through Rows.Err;
//   - the join-phase sentinel also fires on the shared counter: with
//     the join budget one byte under the measured BUILD-ONLY charge
//     (the same right index build, measured through the streaming
//     variant of the same join), the build phase fails with
//     ErrJoinBudget.
func TestBudgetCard40GroupedJoinBoundaries(t *testing.T) {
	budget40Procs(t)
	pc := port40RunDir(t, port40PCRun)
	const g3 = "SELECT l.sev, COUNT(*) FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev"
	// The streaming variant of the same join (no GROUP BY, no ORDER
	// BY) charges ONLY the right index build - the build-only charge
	// of the grouped join's shared counter.
	const streamJoin = "SELECT l.sev FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"

	// Measure the grouped join's peak and the build-only charge.
	m := budget40Exec(t, pc, Options{}, false, g3)
	if m.err != nil {
		t.Fatalf("G3 measure: %v", m.err)
	}
	if !m.shared {
		t.Fatalf("G3: group and join budgets are different counters, want ONE shared counter")
	}
	peak := m.peakJoin
	build := budget40Exec(t, pc, Options{}, false, streamJoin)
	if build.err != nil {
		t.Fatalf("streaming join measure: %v", build.err)
	}
	buildOnly := build.peakJoin
	if buildOnly <= 0 || buildOnly >= peak {
		t.Fatalf("build-only charge %d outside (0, %d)", buildOnly, peak)
	}
	t.Logf("G3 shared counter: peak=%d build-only=%d groups=%d entries=%d (group charges %d on top of the build)",
		peak, buildOnly, m.groups, m.entries, peak-buildOnly)

	// The smaller-limit rule, white-box, both orientations (the
	// agg_card32_test.go pattern): the shared counter's limit is the
	// smaller resolved option and limitBy names it.
	for _, tc := range []struct {
		name      string
		opts      Options
		wantLimit int64
		wantBy    string
	}{
		{"join-smaller", Options{JoinBudgetBytes: peak, GroupBudgetBytes: peak + 1000}, peak, "Options.JoinBudgetBytes"},
		{"group-smaller", Options{JoinBudgetBytes: peak + 1000, GroupBudgetBytes: peak}, peak, "Options.GroupBudgetBytes"},
	} {
		mm := budget40Exec(t, pc, tc.opts, false, g3)
		if mm.err != nil {
			t.Fatalf("%s: execution error: %v", tc.name, mm.err)
		}
		if !mm.shared {
			t.Errorf("%s: counters not shared", tc.name)
		}
		if mm.limit != tc.wantLimit || mm.limitBy != tc.wantBy {
			t.Errorf("%s: shared limit = %d by %q, want %d by %q (the smaller limit applies)",
				tc.name, mm.limit, mm.limitBy, tc.wantLimit, tc.wantBy)
		}
		t.Logf("SMALLER-LIMIT %-14s join=%d group=%d -> effective limit %d by %s (shared=%v)",
			tc.name, tc.opts.JoinBudgetBytes, tc.opts.GroupBudgetBytes, mm.limit, mm.limitBy, mm.shared)
	}

	// The boundary through database/sql on both paths: exact succeeds,
	// one byte less on EITHER option (the smaller limit drops) fails
	// with a budget sentinel through Rows.Err.
	for _, prepared := range []bool{false, true} {
		path := budget40PathName(prepared)
		n, err := budget40ExecDB(t, pc, Options{JoinBudgetBytes: peak, GroupBudgetBytes: peak}, prepared, g3)
		if err != nil || n != m.rows {
			t.Errorf("G3 %s: exact budget (both %d) must succeed with %d rows, got rows=%d err=%v", path, peak, m.rows, n, err)
		}
		for _, tc := range []struct {
			name string
			opts Options
		}{
			{"both-under", Options{JoinBudgetBytes: peak - 1, GroupBudgetBytes: peak - 1}},
			{"join-under", Options{JoinBudgetBytes: peak - 1, GroupBudgetBytes: peak}},
			{"group-under", Options{JoinBudgetBytes: peak, GroupBudgetBytes: peak - 1}},
		} {
			n, err = budget40ExecDB(t, pc, tc.opts, prepared, g3)
			if !errors.Is(err, ErrJoinBudget) && !errors.Is(err, ErrGroupBudget) {
				t.Errorf("G3 %s %s: budget one byte under the smaller limit must fail with ErrJoinBudget or ErrGroupBudget through Rows.Err, got rows=%d err=%v",
					path, tc.name, n, err)
			}
			t.Logf("BOUNDARY G3 %-9s %-12s under: rows=%d sentinel(join=%v group=%v)",
				path, tc.name, n, errors.Is(err, ErrJoinBudget), errors.Is(err, ErrGroupBudget))
		}
	}

	// The join-phase sentinel on the shared counter: one byte under the
	// build-only charge fails the BUILD phase with ErrJoinBudget (the
	// sentinel stays tied to the failing operator, card 36 R10).
	for _, prepared := range []bool{false, true} {
		path := budget40PathName(prepared)
		_, err := budget40ExecDB(t, pc, Options{JoinBudgetBytes: buildOnly - 1, GroupBudgetBytes: 1 << 30}, prepared, g3)
		if !errors.Is(err, ErrJoinBudget) {
			t.Errorf("G3 %s: join budget under the build-only charge must fail with ErrJoinBudget, got %v", path, err)
		}
		if err == nil || !strings.Contains(err.Error(), "phase build") {
			t.Errorf("G3 %s: build-phase failure must name the build phase, got %v", path, err)
		}
		t.Logf("BOUNDARY G3 %-9s build-under(%d): ErrJoinBudget phase build = %v", path, buildOnly-1, errors.Is(err, ErrJoinBudget))
	}
}
