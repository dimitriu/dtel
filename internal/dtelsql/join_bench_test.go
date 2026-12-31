package dtelsql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// Card 29 measurements (doc/13-join-proposal.md delivery step 4 and
// LEAD-A3 calibration): first-row latency, total time, allocations and
// peak accounted bytes for one-to-one, mostly-unmatched, many-to-one,
// duplicate-composite-key fan-out and self-join workloads, plus the
// small two-scan Go map reference implementation for the main case.
// Results are recorded in doc/07-impl-decisions.md; the 64 MiB default
// budget calibration data and decision live there too.
//
// Method: each benchmark prepares once OUTSIDE the timed loop (white-
// box driver level, so the per-execution budget counter is readable)
// and executes per iteration. Custom metrics report the average
// first-row latency (query start to first delivered row - it includes
// the full right-index build, per doc/13 sketch 4) and the peak
// accounted bytes (the budget counter is monotonic within an
// execution, so its final value is the peak charge across index build
// and sort buffering; the index is released at EOF, so this bounds
// peak retained accounted storage, not RSS).

// joinWorkload is one generated benchmark run directory with its
// shape recorded for the results table.
type joinWorkload struct {
	dir         string
	name        string
	logs        int
	spans       int
	payloadByte int // uncompressed NDJSON bytes of both signals
	pairs       int // expected output pairs
}

// benchJoinRun is the *testing.B variant of joinRun (card 28 test
// file), built on attr_bench_test.go's benchWriteRun.
func benchJoinRun(b *testing.B, logs, spans string) string {
	b.Helper()
	signals := map[string]string{}
	if logs != "" {
		signals["log"] = logs
	}
	if spans != "" {
		signals["span"] = spans
	}
	return benchWriteRun(b, signals)
}

// benchJoinWorkloads builds the five measurement workloads once per
// benchmark process.
func benchJoinWorkloads(b *testing.B) map[string]joinWorkload {
	b.Helper()
	w := map[string]joinWorkload{}
	// one-to-one: 2000 logs, 2000 spans, unique composite keys, every
	// log matched by exactly one span.
	var lb, sb strings.Builder
	for i := 0; i < 2000; i++ {
		lb.WriteString(joinLogLine(fmt.Sprintf("17970768000001%04d", i), "ERROR", fmt.Sprintf("T%d", i), fmt.Sprintf("S%d", i), ""))
		sb.WriteString(joinSpanLine(fmt.Sprintf("17970768000002%04d", i), fmt.Sprintf("T%d", i), fmt.Sprintf("S%d", i), "", fmt.Sprintf("span%d", i), "OK", "100"))
	}
	w["one-to-one"] = joinWorkload{dir: benchJoinRun(b, lb.String(), sb.String()), name: "one-to-one", logs: 2000, spans: 2000, payloadByte: lb.Len() + sb.Len(), pairs: 2000}
	// mostly-unmatched: 2000 logs, 2000 spans, only the first 200 keys
	// present on both sides (10% matched), LEFT join.
	lb.Reset()
	sb.Reset()
	for i := 0; i < 2000; i++ {
		lb.WriteString(joinLogLine(fmt.Sprintf("17970768000001%04d", i), "INFO", fmt.Sprintf("T%d", i), fmt.Sprintf("S%d", i), ""))
		if i < 200 {
			sb.WriteString(joinSpanLine(fmt.Sprintf("17970768000002%04d", i), fmt.Sprintf("T%d", i), fmt.Sprintf("S%d", i), "", fmt.Sprintf("span%d", i), "OK", "100"))
		} else {
			sb.WriteString(joinSpanLine(fmt.Sprintf("17970768000002%04d", i), fmt.Sprintf("TX%d", i), fmt.Sprintf("SX%d", i), "", fmt.Sprintf("span%d", i), "OK", "100"))
		}
	}
	w["mostly-unmatched"] = joinWorkload{dir: benchJoinRun(b, lb.String(), sb.String()), name: "mostly-unmatched", logs: 2000, spans: 2000, payloadByte: lb.Len() + sb.Len(), pairs: 2000}
	// many-to-one: 2000 logs over 200 span keys (10 logs per span).
	lb.Reset()
	sb.Reset()
	for i := 0; i < 2000; i++ {
		lb.WriteString(joinLogLine(fmt.Sprintf("17970768000001%04d", i), "WARN", fmt.Sprintf("T%d", i/10), fmt.Sprintf("S%d", i/10), ""))
	}
	for i := 0; i < 200; i++ {
		sb.WriteString(joinSpanLine(fmt.Sprintf("17970768000002%04d", i), fmt.Sprintf("T%d", i), fmt.Sprintf("S%d", i), "", fmt.Sprintf("span%d", i), "OK", "100"))
	}
	w["many-to-one"] = joinWorkload{dir: benchJoinRun(b, lb.String(), sb.String()), name: "many-to-one", logs: 2000, spans: 200, payloadByte: lb.Len() + sb.Len(), pairs: 2000}
	// duplicate-composite-key fan-out: 200 logs x 200 spans all
	// sharing ONE composite key -> 40,000 pairs, streamed one at a
	// time (trace-only ON is rejected; duplicate composite keys are
	// the fan-out vehicle, LEAD-A2).
	lb.Reset()
	sb.Reset()
	for i := 0; i < 200; i++ {
		lb.WriteString(joinLogLine(fmt.Sprintf("17970768000001%04d", i), "ERROR", "T1", "S1", ""))
		sb.WriteString(joinSpanLine(fmt.Sprintf("17970768000002%04d", i), "T1", "S1", "", fmt.Sprintf("span%d", i), "OK", "100"))
	}
	w["duplicate-fan-out"] = joinWorkload{dir: benchJoinRun(b, lb.String(), sb.String()), name: "duplicate-fan-out", logs: 200, spans: 200, payloadByte: lb.Len() + sb.Len(), pairs: 40000}
	// self-join: 2000 spans in one trace, each the parent of the next
	// -> 1999 child-parent pairs.
	sb.Reset()
	for i := 0; i < 2000; i++ {
		parent := ""
		if i > 0 {
			parent = fmt.Sprintf("S%d", i-1)
		}
		sb.WriteString(joinSpanLine(fmt.Sprintf("17970768000002%04d", i), "T1", fmt.Sprintf("S%d", i), parent, fmt.Sprintf("span%d", i), "OK", "100"))
	}
	w["self-join"] = joinWorkload{dir: benchJoinRun(b, "", sb.String()), name: "self-join", logs: 0, spans: 2000, payloadByte: sb.Len(), pairs: 1999}
	return w
}

// benchJoinWorkload runs one join query per iteration at driver level,
// reporting standard time/allocs plus the custom first-row-latency and
// peak-accounted-bytes metrics.
func benchJoinWorkload(b *testing.B, w joinWorkload, query string) {
	b.Helper()
	c, err := NewConnector(w.dir, Options{})
	if err != nil {
		b.Fatalf("NewConnector: %v", err)
	}
	conn, err := c.Connect(context.Background())
	if err != nil {
		b.Fatalf("Connect: %v", err)
	}
	st, err := conn.Prepare(query)
	if err != nil {
		b.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	sqc := st.(driver.StmtQueryContext)
	ctx := context.Background()
	// Warm up once so first-use costs are not attributed to
	// iteration 0.
	rows, err := sqc.QueryContext(ctx, nil)
	if err != nil {
		b.Fatalf("warmup Query: %v", err)
	}
	consumeJoinRows(b, rows)
	b.ReportAllocs()
	var firstRowTotal time.Duration
	var peak int64
	var lastRows int
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		rows, err := sqc.QueryContext(ctx, nil)
		if err != nil {
			b.Fatalf("Query: %v", err)
		}
		r := rows.(*Rows)
		dest := make([]driver.Value, len(r.cols))
		err = r.Next(dest)
		if err != nil && !errors.Is(err, io.EOF) {
			b.Fatalf("first Next: %v", err)
		}
		firstRowTotal += time.Since(t0)
		n := 0
		if err == nil {
			n = 1
		}
		for {
			err = r.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatalf("Next: %v", err)
			}
			n++
		}
		lastRows = n
		if r.js != nil && r.js.budget.used > peak {
			peak = r.js.budget.used
		}
		rows.Close()
	}
	b.StopTimer()
	if lastRows != w.pairs {
		b.Errorf("rows = %d, want %d", lastRows, w.pairs)
	}
	// ReportMetric does not divide by b.N (testing/benchmark.go: "If
	// the metric is per-iteration, the caller should divide by b.N"),
	// so the average first-row latency is computed here.
	b.ReportMetric(float64(firstRowTotal)/float64(b.N), "first-row-ns/op")
	b.ReportMetric(float64(peak), "peak-accounted-B")
	b.ReportMetric(float64(w.payloadByte), "payload-B")
}

// consumeJoinRows drains a driver.Rows (warmup helper).
func consumeJoinRows(b *testing.B, rows driver.Rows) {
	b.Helper()
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	for {
		err := rows.Next(dest)
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			b.Fatalf("warmup Next: %v", err)
		}
	}
}

func BenchmarkJoinOneToOne(b *testing.B) {
	w := benchJoinWorkloads(b)["one-to-one"]
	benchJoinWorkload(b, w, "SELECT l.row_order, s.name, s.duration_ns FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
}

func BenchmarkJoinOneToOneOrdered(b *testing.B) {
	w := benchJoinWorkloads(b)["one-to-one"]
	benchJoinWorkload(b, w, "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order")
}

func BenchmarkJoinMostlyUnmatched(b *testing.B) {
	w := benchJoinWorkloads(b)["mostly-unmatched"]
	benchJoinWorkload(b, w, "SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
}

func BenchmarkJoinManyToOne(b *testing.B) {
	w := benchJoinWorkloads(b)["many-to-one"]
	benchJoinWorkload(b, w, "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
}

func BenchmarkJoinDuplicateFanOut(b *testing.B) {
	w := benchJoinWorkloads(b)["duplicate-fan-out"]
	benchJoinWorkload(b, w, "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
}

func BenchmarkJoinSelfJoin(b *testing.B) {
	w := benchJoinWorkloads(b)["self-join"]
	benchJoinWorkload(b, w, "SELECT c.row_order, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
}

// BenchmarkJoinMapReference is the small two-scan Go map
// implementation the proposal asks the main case to be compared
// against: scan both signals fully, build map[[2]string][]entry, then
// probe per log - the same data and duplicate semantics (all matches
// retained, left capture order then right capture order per key). It
// uses the driver's own scanner and column readers, so the comparison
// isolates the join operator structure (owned raw-line index + lazy
// decode vs fully decoded slices + map probe), not the JSON cost.
func BenchmarkJoinMapReference(b *testing.B) {
	w := benchJoinWorkloads(b)["one-to-one"]
	type srow struct {
		key  [2]string
		name string
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		run, err := OpenRun(w.dir)
		if err != nil {
			b.Fatalf("OpenRun: %v", err)
		}
		var spans []srow
		err = run.ScanSignal("span", func(row Row) error {
			rec := spansTable.newRecord("bench", int64(len(spans)+1), row)
			tid, err := rec.column("trace_id")
			if err != nil {
				return err
			}
			sid, err := rec.column("span_id")
			if err != nil {
				return err
			}
			name, err := rec.column("name")
			if err != nil {
				return err
			}
			if tid == nil || sid == nil {
				return nil
			}
			spans = append(spans, srow{[2]string{tid.(string), sid.(string)}, name.(string)})
			return nil
		})
		if err != nil {
			b.Fatalf("scan spans: %v", err)
		}
		index := make(map[[2]string][]srow, len(spans))
		for _, s := range spans {
			index[s.key] = append(index[s.key], s)
		}
		n := 0
		err = run.ScanSignal("log", func(row Row) error {
			rec := logsTable.newRecord("bench", 0, row)
			tid, err := rec.column("trace_id")
			if err != nil {
				return err
			}
			sid, err := rec.column("span_id")
			if err != nil {
				return err
			}
			if tid == nil || sid == nil {
				return nil
			}
			for _, s := range index[[2]string{tid.(string), sid.(string)}] {
				_ = s.name
				n++
			}
			return nil
		})
		if err != nil {
			b.Fatalf("scan logs: %v", err)
		}
		if n != w.pairs {
			b.Fatalf("reference pairs = %d, want %d", n, w.pairs)
		}
	}
}
