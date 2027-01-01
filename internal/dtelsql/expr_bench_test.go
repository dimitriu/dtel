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

// Card 38 measurements (doc/21 acceptance item 5): scan time and
// allocations for the new expression features against the COUNT(*)
// and LIKE baselines, over one generated 20000-row span workload.
// Results are recorded in doc/07-impl-decisions.md.
//
// Method: like agg_bench_test.go, each benchmark prepares once
// OUTSIDE the timed loop (white-box driver level) and executes per
// iteration, consuming every row. Custom metrics report the average
// first-row latency (query start to first delivered row - for a
// grouped query it includes the whole accumulation) and the peak
// accounted bytes (the group budget counter is monotonic within an
// execution). ReportMetric does not divide by b.N (ISSUE 11(h)), so
// the averages are computed here.

// exprBenchDir builds the measurement workload once per benchmark
// process: 20000 spans over 4 services, a quarter ERROR.
func exprBenchDir(b *testing.B) string {
	b.Helper()
	var sb strings.Builder
	for i := 0; i < 20000; i++ {
		st := "OK"
		if i%4 == 0 {
			st = "ERROR"
		}
		sb.WriteString(exprSpanLine(fmt.Sprintf("17970768000001%04d", i%10000),
			fmt.Sprintf("svc%d", i%4), "SERVER", "op", st, fmt.Sprintf("%d", 1000+i%997)))
	}
	return benchWriteRun(b, map[string]string{"span": sb.String()})
}

// exprBenchExec runs one prepared query per iteration, consuming all
// rows, and reports first-row latency and peak accounted bytes.
func exprBenchExec(b *testing.B, dir, query string, grouped bool) {
	b.Helper()
	c, err := NewConnector(dir, Options{})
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
	rows, err := sqc.QueryContext(ctx, nil)
	if err != nil {
		b.Fatalf("warmup Query: %v", err)
	}
	consumeJoinRows(b, rows)
	b.ReportAllocs()
	var firstRowTotal time.Duration
	var peak int64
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
		for {
			err = r.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatalf("Next: %v", err)
			}
		}
		if grouped && r.gstate != nil && r.gstate.budget.used > peak {
			peak = r.gstate.budget.used
		}
		rows.Close()
	}
	b.StopTimer()
	b.ReportMetric(float64(firstRowTotal)/float64(b.N), "first-row-ns/op")
	if grouped {
		b.ReportMetric(float64(peak), "peak-accounted-B")
	}
}

// Baselines: plain COUNT(*) and a LIKE filter over the same workload.
func BenchmarkExprBaselineCountStar(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT COUNT(*) FROM spans", true)
}

func BenchmarkExprBaselineLike(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT row_order FROM spans WHERE status LIKE 'ERR%'", false)
}

// Feature 1: the conditional count alone and next to COUNT(*).
func BenchmarkExprCountWhen(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans", true)
}

func BenchmarkExprCountWhenWithCount(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans", true)
}

func BenchmarkExprCountWhenGrouped(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT service, COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans GROUP BY service ORDER BY service", true)
}

// Feature 2: arithmetic projection (plain path) and grouped ratio.
func BenchmarkExprArithProjection(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT row_order, duration_ns / 1000000.0, duration_ns - 1000 FROM spans", false)
}

func BenchmarkExprArithWhere(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT row_order FROM spans WHERE duration_ns / 1000.0 > 1.5", false)
}

func BenchmarkExprArithGroupedRatio(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT service, 100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*) FROM spans GROUP BY service ORDER BY service", true)
}

// Plain-column projection baseline for the arithmetic projection.
func BenchmarkExprBaselineProjection(b *testing.B) {
	dir := exprBenchDir(b)
	exprBenchExec(b, dir, "SELECT row_order, duration_ns, duration_ns FROM spans", false)
}
