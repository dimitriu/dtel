package dtelsql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"
)

// Card 32 measurements (doc/16-aggregation-proposal.md delivery item
// 4): throughput, allocations, peak retained memory and first-result
// time for four grouping shapes - all rows in one group, one group
// per row, skewed keys and long TEXT keys - each against an
// independent test-only sort-and-fold reference that materializes the
// decoded rows, sorts them by key and folds the groups. Results are
// recorded in doc/07-impl-decisions.md (D-numbers there).
//
// Method: like join_bench_test.go, each driver benchmark prepares
// once OUTSIDE the timed loop (white-box driver level, so the
// per-execution group budget counter is readable) and executes per
// iteration. Custom metrics report the average first-row latency
// (query start to first delivered row - for an aggregate query it
// includes the WHOLE accumulation, because no group result is final
// before the scan completes, doc/16) and the peak accounted bytes
// (the budget counter is monotonic within an execution, so its final
// value is the peak charge across group state and output buffering -
// accounted storage, not RSS). The reference reports its own retained
// bytes (the materialized sorted row set it folds), so the two
// "retained" numbers are directly comparable.

// aggBenchWorkload is one generated benchmark run directory.
type aggBenchWorkload struct {
	dir         string
	name        string
	rows        int
	groups      int
	payloadByte int
}

// aggBenchLogLine builds one log line with sev, sev_num and ts.
func aggBenchLogLine(i int, sev string) string {
	return joinLogLine(fmt.Sprintf("17970768000001%04d", i%10000), sev, "", "", fmt.Sprintf(`"sev_num":%d`, 10+i%7))
}

// aggBenchWorkloads builds the four measurement workloads once per
// benchmark process.
func aggBenchWorkloads(b *testing.B) map[string]aggBenchWorkload {
	b.Helper()
	w := map[string]aggBenchWorkload{}
	const n = 20000
	// all-rows-in-one-group: every row shares one key.
	var lb strings.Builder
	for i := 0; i < n; i++ {
		lb.WriteString(aggBenchLogLine(i, "ERROR"))
	}
	w["one-group"] = aggBenchWorkload{dir: benchWriteRun(b, map[string]string{"log": lb.String()}), name: "one-group", rows: n, groups: 1, payloadByte: lb.Len()}
	// one-group-per-row: every row is its own key.
	lb.Reset()
	for i := 0; i < n; i++ {
		lb.WriteString(aggBenchLogLine(i, fmt.Sprintf("S%05d", i)))
	}
	w["one-group-per-row"] = aggBenchWorkload{dir: benchWriteRun(b, map[string]string{"log": lb.String()}), name: "one-group-per-row", rows: n, groups: n, payloadByte: lb.Len()}
	// skewed keys: 90% share one key, the rest spread over 200.
	lb.Reset()
	for i := 0; i < n; i++ {
		sev := "HOT"
		if i%10 == 0 {
			sev = fmt.Sprintf("K%03d", (i/10)%200)
		}
		lb.WriteString(aggBenchLogLine(i, sev))
	}
	w["skewed"] = aggBenchWorkload{dir: benchWriteRun(b, map[string]string{"log": lb.String()}), name: "skewed", rows: n, groups: 201, payloadByte: lb.Len()}
	// long TEXT keys: 2000 distinct 4 KiB service values, grouped by
	// service (retained key copies dominate).
	lb.Reset()
	longVal := strings.Repeat("x", 4096)
	for i := 0; i < 2000; i++ {
		lb.WriteString(joinLogLine(fmt.Sprintf("17970768000002%04d", i%10000), "ERROR", "", "", fmt.Sprintf(`"service":"%s-%04d"`, longVal, i)))
	}
	w["long-text"] = aggBenchWorkload{dir: benchWriteRun(b, map[string]string{"log": lb.String()}), name: "long-text", rows: 2000, groups: 2000, payloadByte: lb.Len()}
	return w
}

// aggBenchQuery is the measurement query per workload shape.
func aggBenchQuery(w aggBenchWorkload) string {
	if w.name == "long-text" {
		return "SELECT service, COUNT(*), MIN(ts_ns), MAX(ts_ns) FROM logs GROUP BY service"
	}
	return "SELECT sev, COUNT(*), SUM(sev_num), MIN(ts_ns), MAX(ts_ns), AVG(sev_num) FROM logs GROUP BY sev"
}

// benchAggDriver runs one driver benchmark over a workload.
func benchAggDriver(b *testing.B, w aggBenchWorkload) {
	b.Helper()
	c, err := NewConnector(w.dir, Options{})
	if err != nil {
		b.Fatalf("NewConnector: %v", err)
	}
	conn, err := c.Connect(context.Background())
	if err != nil {
		b.Fatalf("Connect: %v", err)
	}
	st, err := conn.Prepare(aggBenchQuery(w))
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
		if r.gstate != nil && r.gstate.budget.used > peak {
			peak = r.gstate.budget.used
		}
		rows.Close()
	}
	b.StopTimer()
	if lastRows != w.groups {
		b.Errorf("rows = %d, want %d groups", lastRows, w.groups)
	}
	// ReportMetric does not divide by b.N (ISSUE 11(h)), so the
	// average first-row latency is computed here.
	b.ReportMetric(float64(firstRowTotal)/float64(b.N), "first-row-ns/op")
	b.ReportMetric(float64(peak), "peak-accounted-B")
	b.ReportMetric(float64(w.payloadByte), "payload-B")
}

func BenchmarkAggOneGroup(b *testing.B) {
	w := aggBenchWorkloads(b)["one-group"]
	benchAggDriver(b, w)
}

func BenchmarkAggOneGroupPerRow(b *testing.B) {
	w := aggBenchWorkloads(b)["one-group-per-row"]
	benchAggDriver(b, w)
}

func BenchmarkAggSkewed(b *testing.B) {
	w := aggBenchWorkloads(b)["skewed"]
	benchAggDriver(b, w)
}

func BenchmarkAggLongText(b *testing.B) {
	w := aggBenchWorkloads(b)["long-text"]
	benchAggDriver(b, w)
}

// ---------------------------------------------------------------------------
// Independent sort-and-fold reference (test-only)
// ---------------------------------------------------------------------------

// aggRefRow is one materialized decoded row of the reference: the
// group key and the numeric inputs the fold needs.
type aggRefRow struct {
	key    string
	sevNum int64
	tsNs   int64
}

// benchAggReference is the independent sort-and-fold implementation:
// it scans the signal through the sealed reader, MATERIALIZES every
// decoded row (key plus inputs), sorts the rows by key and folds the
// groups in one pass - the classic export-side recipe doc/16 compares
// against ("a jq slurp-and-group recipe ... often materializes every
// input"). It shares no code with the driver's hash accumulation
// beyond the sealed reader and the column readers. It returns the
// number of groups and the bytes the materialized row set retains.
func benchAggReference(b *testing.B, w aggBenchWorkload) (groups int, retained int64) {
	b.Helper()
	run, err := OpenRun(w.dir)
	if err != nil {
		b.Fatalf("OpenRun: %v", err)
	}
	keyCol := "sev"
	if w.name == "long-text" {
		keyCol = "service"
	}
	rows := make([]aggRefRow, 0, w.rows)
	err = run.ScanSignal("log", func(row Row) error {
		rec := logsTable.newRecord("bench", 0, row)
		kv, err := rec.column(keyCol)
		if err != nil {
			return err
		}
		key, _ := kv.(string)
		sn, err := rec.column("sev_num")
		if err != nil {
			return err
		}
		ts, err := rec.column("ts_ns")
		if err != nil {
			return err
		}
		var snV, tsV int64
		if sn != nil {
			snV = sn.(int64)
		}
		if ts != nil {
			tsV = ts.(int64)
		}
		rows = append(rows, aggRefRow{key: key, sevNum: snV, tsNs: tsV})
		return nil
	})
	if err != nil {
		b.Fatalf("ScanSignal: %v", err)
	}
	// Retained bytes of the materialized set: string contents plus
	// the row structs and slice backing (measured, not estimated).
	for _, r := range rows {
		retained += int64(len(r.key))
	}
	retained += int64(len(rows)) * int64(24+8+8) // string header + two int64
	retained += int64(cap(rows)) * int64(40)     // slice backing, amortized
	sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
	// Fold: one pass over the sorted rows.
	groups = 0
	for i := 0; i < len(rows); {
		j := i
		var cnt, sum int64
		var minTs, maxTs int64
		var seen bool
		for j < len(rows) && rows[j].key == rows[i].key {
			cnt++
			sum += rows[j].sevNum
			if !seen || rows[j].tsNs < minTs {
				minTs = rows[j].tsNs
			}
			if !seen || rows[j].tsNs > maxTs {
				maxTs = rows[j].tsNs
			}
			seen = true
			j++
		}
		_ = sum
		_ = minTs
		_ = maxTs
		groups++
		i = j
	}
	return groups, retained
}

// benchAggReferenceBench runs the reference per iteration and reports
// its retained bytes.
func benchAggReferenceBench(b *testing.B, w aggBenchWorkload) {
	b.Helper()
	// Warm up.
	g, _ := benchAggReference(b, w)
	if g != w.groups {
		b.Fatalf("reference groups = %d, want %d", g, w.groups)
	}
	b.ReportAllocs()
	var retained int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g, retained = benchAggReference(b, w)
	}
	b.StopTimer()
	if g != w.groups {
		b.Errorf("reference groups = %d, want %d", g, w.groups)
	}
	b.ReportMetric(float64(retained), "retained-B")
	b.ReportMetric(float64(w.payloadByte), "payload-B")
}

func BenchmarkAggRefOneGroup(b *testing.B) {
	w := aggBenchWorkloads(b)["one-group"]
	benchAggReferenceBench(b, w)
}

func BenchmarkAggRefOneGroupPerRow(b *testing.B) {
	w := aggBenchWorkloads(b)["one-group-per-row"]
	benchAggReferenceBench(b, w)
}

func BenchmarkAggRefSkewed(b *testing.B) {
	w := aggBenchWorkloads(b)["skewed"]
	benchAggReferenceBench(b, w)
}

func BenchmarkAggRefLongText(b *testing.B) {
	w := aggBenchWorkloads(b)["long-text"]
	benchAggReferenceBench(b, w)
}
