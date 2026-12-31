package dtelsql

import "testing"

// Card 27 benchmarks (doc/13 delivery step 2, LEAD-A0 gate): single-table
// allocations and throughput over the 1500-row sealed-multiframe-logs
// fixture, measured BEFORE and AFTER the candidate-pipeline refactor
// (Rows.nextStreaming/bufferRows factored around nextCandidate/nextPassing
// with the candidate input abstraction). The BEFORE numbers were taken at
// the parent commit in a scratch worktree with this file overlaid
// uncommitted (method recorded in doc/07-impl-decisions.md); the AFTER
// numbers come from the same file on the refactored code. Each benchmark
// reuses attr_bench_test.go's benchExec: the query is prepared once outside
// the timed loop and executed per iteration, so the numbers measure the
// scan/filter/project/order pipeline, not SQL parsing. The single-table
// path must allocate no hash and show no regression beyond noise.

func BenchmarkPipelineStreamPlain(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns, sev, service FROM logs")
}

func BenchmarkPipelineStreamWhereLimit(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns FROM logs WHERE sev = 'ERROR' LIMIT 100")
}

func BenchmarkPipelineStreamStar(b *testing.B) {
	benchExec(b, benchFixture, "SELECT * FROM logs")
}

func BenchmarkPipelineOrdered(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns, sev FROM logs ORDER BY ts_ns DESC")
}

func BenchmarkPipelineOrderedLimit(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns FROM logs ORDER BY ts_ns DESC LIMIT 10")
}

func BenchmarkPipelineLookup(b *testing.B) {
	// Card-30 composition: a lookup projects through the same ref model.
	benchExec(b, benchFixture, "SELECT ts_ns, attr('region') FROM logs")
}

func BenchmarkPipelineLookupWhere(b *testing.B) {
	benchExec(b, benchFixture, "SELECT ts_ns FROM logs WHERE attr_int('seq') >= 500")
}
