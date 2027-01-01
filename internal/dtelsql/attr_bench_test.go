package dtelsql

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Card 30 benchmarks (doc/14 delivery item 3): allocations and
// throughput for plain columns, one lookup, a repeated lookup and
// selecting the whole JSON object, over the 1500-row
// sealed-multiframe-logs fixture and over a synthetic wide-attribute
// run. Each benchmark prepares once OUTSIDE the timed loop and
// executes the prepared statement per iteration, so the numbers
// measure per-row evaluation (projection, lookup conversion, ORDER BY
// buffering) rather than SQL parsing. Results are recorded in
// doc/07-impl-decisions.md (card 30 entry).

// benchWriteRun is the *testing.B variant of scan_test.go's writeRun.
func benchWriteRun(b *testing.B, signals map[string]string) string {
	b.Helper()
	dir := b.TempDir()
	manifest := map[string]map[string]any{}
	for signal, content := range signals {
		name, ok := signalFiles[signal]
		if !ok {
			b.Fatalf("benchWriteRun: unknown signal %q", signal)
		}
		var buf bytes.Buffer
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			b.Fatalf("benchWriteRun: zstd writer: %v", err)
		}
		if _, err := zw.Write([]byte(content)); err != nil {
			b.Fatalf("benchWriteRun: zstd write: %v", err)
		}
		if err := zw.Close(); err != nil {
			b.Fatalf("benchWriteRun: zstd close: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644); err != nil {
			b.Fatalf("benchWriteRun: %v", err)
		}
		manifest[signal] = map[string]any{"bytes": int64(buf.Len()), "index_sha256": ""}
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		b.Fatalf("benchWriteRun: manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644); err != nil {
		b.Fatalf("benchWriteRun: %v", err)
	}
	return dir
}

// benchWideLogs builds a synthetic log signal with wide attribute
// objects (wideKeys keys per row, one integer key among them).
func benchWideLogs(rows, wideKeys int) string {
	var b strings.Builder
	for i := 0; i < rows; i++ {
		attrs := make([]string, 0, wideKeys)
		for k := 0; k < wideKeys; k++ {
			if k == wideKeys/2 {
				attrs = append(attrs, fmt.Sprintf("\"k%d\":%d", k, i))
				continue
			}
			attrs = append(attrs, fmt.Sprintf("\"k%d\":\"value-%d-of-row-%d\"", k, k, i))
		}
		fmt.Fprintf(&b, "{\"v\":1,\"signal\":\"log\",\"ts\":\"%d\",\"res\":{\"service.name\":\"bench\"},\"attr\":{%s},\"sev\":\"INFO\"}\n",
			1797076800000000000+int64(i), strings.Join(attrs, ","))
	}
	return b.String()
}

// benchExec prepares the query once and executes it b.N times,
// consuming every row, scanning into *any destinations.
func benchExec(b *testing.B, dir, query string) {
	b.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		b.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	st, err := db.Prepare(query)
	if err != nil {
		b.Fatalf("Prepare(%q): %v", query, err)
	}
	defer st.Close()
	// Warm up once so first-use costs are not attributed to iteration 0.
	r, err := st.Query()
	if err != nil {
		b.Fatalf("warmup Query: %v", err)
	}
	consumeBenchRows(b, r)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := st.Query()
		if err != nil {
			b.Fatalf("Query: %v", err)
		}
		consumeBenchRows(b, r)
	}
}

func consumeBenchRows(b *testing.B, r *sql.Rows) {
	b.Helper()
	defer r.Close()
	cols, err := r.Columns()
	if err != nil {
		b.Fatalf("Columns: %v", err)
	}
	dest := make([]any, len(cols))
	vals := make([]any, len(cols))
	for i := range vals {
		dest[i] = &vals[i]
	}
	for r.Next() {
		if err := r.Scan(dest...); err != nil {
			b.Fatalf("Scan: %v", err)
		}
	}
	if err := r.Err(); err != nil {
		b.Fatalf("Rows.Err: %v", err)
	}
}

const benchFixture = "testdata/sealed-multiframe-logs"

func BenchmarkAttrPlainColumns(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns, sev, service FROM logs")
}

func BenchmarkAttrOneLookup(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns, attr('region') FROM logs")
}

func BenchmarkAttrOneIntLookup(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns, attr_int('seq') FROM logs")
}

func BenchmarkAttrRepeatedLookup(b *testing.B) {
	// The same lookup three times: one interned node, converted once
	// per row through the per-row cache.
	benchExec(b, benchFixture, "SELECT attr('region'), attr('region'), attr('region') FROM logs")
}

func BenchmarkAttrThreeDistinctLookups(b *testing.B) {
	benchExec(b, benchFixture, "SELECT attr('region'), attr('ok'), attr_int('seq') FROM logs")
}

func BenchmarkAttrWholeJSON(b *testing.B) {
	// Selecting the raw attr column re-marshals the whole object per
	// row - the cost the lookups avoid (doc/14 Why a small accessor).
	benchExec(b, benchFixture, "SELECT attr FROM logs")
}

func BenchmarkAttrLookupWhere(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns FROM logs WHERE attr('region') = 'eu-west'")
}

func BenchmarkAttrLookupOrderBy(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns FROM logs ORDER BY attr_int('seq')")
}

// Wide-attribute variants: 200 rows x 50 attribute keys.

func benchWideDir(b *testing.B) string {
	b.Helper()
	return benchWriteRun(b, map[string]string{"log": benchWideLogs(200, 50)})
}

func BenchmarkAttrWidePlainColumns(b *testing.B) {
	benchExec(b, benchWideDir(b), "SELECT ts_ns, sev FROM logs")
}

func BenchmarkAttrWideOneLookup(b *testing.B) {
	benchExec(b, benchWideDir(b), "SELECT attr('k25') FROM logs")
}

func BenchmarkAttrWideRepeatedLookup(b *testing.B) {
	benchExec(b, benchWideDir(b), "SELECT attr('k25'), attr('k25'), attr('k25') FROM logs")
}

func BenchmarkAttrWideWholeJSON(b *testing.B) {
	benchExec(b, benchWideDir(b), "SELECT attr FROM logs")
}
