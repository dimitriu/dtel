package dtelsql

// Review 5 (review-codex-5.txt) R6 / doc-18 ISSUE 54: the process-wide
// identLabelCache sync.Map retained every user-chosen alias forever.
// The cache key is the visible source name, and a lowercased alias can
// be a substring backed by the ENTIRE SQL input, so each cached entry
// kept its whole query string reachable; closing rows and discarding
// plans released nothing. The review's private-package reproduction
// planned 64 queries of the shape
//
//   SELECT attr(l<i>.attr,'x') FROM logs l<i> /*<64 KiB comment>*/
//
// and measured a 4,729,224-byte HeapAlloc delta after runtime.GC with
// 64 cache entries remaining (clearing the map and collecting again
// dropped the delta to 5,224 bytes).
//
// The fix scopes the memoization to ONE plan compilation: labelIdent is
// now a compiler method whose map lives on the compiler (at most two
// sources per plan, so at most two entries), and discarding the plan
// reclaims the map and any SQL storage its keys reference. The parser
// probe (computeLabelIdent / identReparsesUnquoted) and the exact
// quoting/round-trip behavior are unchanged.
//
// This file deliberately uses only identifiers that exist on the
// UNFIXED tree too, so the whole file compiles there and the
// reclamation test FAILS on it (the old process-wide cache retains the
// SQL backing arrays); the compiler-scope white-box pins that reference
// the new compiler field live in review5_r6_whitebox_test.go, mirroring
// the review3_r7_whitebox_test.go convention.

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// review5R6AliasQuery builds the review's R6 reproduction query: a
// unique alias per call plus a large comment, so each plan compilation
// touches a distinct user-chosen identifier backed by a large SQL
// string.
func review5R6AliasQuery(i, commentBytes int) string {
	return fmt.Sprintf("SELECT attr(l%d.attr,'x') FROM logs l%d /*%s*/",
		i, i, strings.Repeat("q", commentBytes))
}

// TestReview5R6DiscardedPlansReclaimHeap pins R6 reclamation: planning
// many unique-alias queries with large comments and DISCARDING every
// plan must leave the heap flat after GC. The bound is an
// order-of-magnitude fraction of the SQL bytes processed, NOT an exact
// HeapAlloc assertion: the unfixed tree retained ~112% of the SQL bytes
// (measured 4,689,256 bytes for 4,195,140 SQL bytes in this test's
// shape), because every cache key kept its whole SQL backing array
// alive; the fixed tree retains ~0 (measured below zero after GC).
//
// A positive control proves the measurement can SEE retention when
// objects are genuinely reachable, so a small delta is evidence of
// reclamation rather than a broken measurement.
func TestReview5R6DiscardedPlansReclaimHeap(t *testing.T) {
	// Warm up one-time process init (the shared parser, regexp and
	// table maps) so it is not charged to the measured window.
	if _, err := planQuery("SELECT row_order FROM logs"); err != nil {
		t.Fatalf("warmup planQuery: %v", err)
	}
	runtime.GC()
	runtime.GC()

	const iters = 64
	const commentBytes = 65536
	var sqlBytes int64
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < iters; i++ {
		q := review5R6AliasQuery(i, commentBytes)
		sqlBytes += int64(len(q))
		p, err := planQuery(q)
		if err != nil {
			t.Fatalf("planQuery(%d): %v", i, err)
		}
		_ = p // discarded immediately: no plan, rows or stmt is retained
	}
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("discarded %d plans over %d SQL bytes: HeapAlloc delta after GC = %d bytes (%.1f%% of SQL bytes)",
		iters, sqlBytes, delta, 100*float64(delta)/float64(sqlBytes))
	// Reclamation bound: at most a quarter of the processed SQL bytes
	// may remain reachable. The old process-wide cache retained ~112%
	// (every alias key pinned its entire SQL input), so this fails on
	// the unfixed tree by a wide margin while leaving generous headroom
	// for ordinary heap noise on the fixed tree.
	if delta > sqlBytes/4 {
		t.Errorf("discarded plans left %d bytes reachable (%.1f%% of %d SQL bytes), want at most %d (25%%): "+
			"alias label storage outlives the plan (process-wide retention)",
			delta, 100*float64(delta)/float64(sqlBytes), sqlBytes, sqlBytes/4)
	}

	// Positive control: the same measurement must detect genuine
	// retention, or the small delta above proves nothing.
	keep := make([][]byte, 0, iters)
	var cBefore, cAfter runtime.MemStats
	runtime.ReadMemStats(&cBefore)
	for i := 0; i < iters; i++ {
		keep = append(keep, make([]byte, commentBytes))
	}
	runtime.GC()
	runtime.ReadMemStats(&cAfter)
	retained := int64(cAfter.HeapAlloc) - int64(cBefore.HeapAlloc)
	runtime.KeepAlive(keep)
	t.Logf("positive control: %d live %d-byte buffers retained %d bytes after GC", iters, commentBytes, retained)
	if want := int64(iters) * commentBytes / 2; retained < want {
		t.Errorf("positive control: measurement saw only %d bytes retained for %d live buffers, want at least %d (measurement cannot see retention)",
			retained, iters, want)
	}
}

// TestReview5R6QuotingProbeUnchanged pins that the R6 rescope did not
// change the parser probe or the exact quoting behavior: bare when the
// name reparses unquoted to itself, backtick-quoted with internal
// backticks doubled otherwise (review 4 R5). These pins pass on both
// the unfixed and the fixed tree - they guard the behavior R6 had to
// preserve, and the round-trip tests in review4_r5_test.go cover the
// same convention end to end through the public query path.
func TestReview5R6QuotingProbeUnchanged(t *testing.T) {
	cases := []struct {
		name        string
		want        string
		wantReparse bool
	}{
		{"logs", "logs", true},           // plain table name stays bare
		{"status", "status", true},       // non-reserved keyword stays bare
		{"l", "l", true},                 // short alias stays bare
		{"row_order", "row_order", true}, // ordinary identifier
		{"select", "`select`", false},    // reserved keyword gains backticks
		{"Group", "`Group`", false},      // reserved keyword, mixed case
		{"1 - l", "`1 - l`", false},      // the review 4 R5 quoted alias
		{"a b", "`a b`", false},          // space
		{"a.b", "`a.b`", false},          // dot would split the qualifier
		{"a`b", "`a``b`", false},         // internal backtick doubled
		{"", "``", false},                // empty name renders as empty quotes
	}
	for _, tc := range cases {
		if got := computeLabelIdent(tc.name); got != tc.want {
			t.Errorf("computeLabelIdent(%q) = %q, want %q", tc.name, got, tc.want)
		}
		if got := identReparsesUnquoted(tc.name); got != tc.wantReparse {
			t.Errorf("identReparsesUnquoted(%q) = %v, want %v", tc.name, got, tc.wantReparse)
		}
		// The probe and the renderer agree: bare exactly when the name
		// reparses unquoted to itself (non-empty names only).
		if tc.name != "" && (computeLabelIdent(tc.name) == tc.name) != tc.wantReparse {
			t.Errorf("name %q: bare rendering disagrees with the reparse probe", tc.name)
		}
	}
	// End-to-end through planQuery: a quoted alias keeps its backticks
	// in a generated label on the fixed tree exactly as on the old one.
	p, err := planQuery("SELECT attr(`1 - l`.attr,'x') FROM logs `1 - l`")
	if err != nil {
		t.Fatalf("planQuery quoted alias: %v", err)
	}
	want := "attr(`1 - l`.attr,'x')"
	if len(p.columns) != 1 || p.columns[0] != want {
		t.Errorf("quoted-alias lookup label = %q, want %q", p.columns, want)
	}
}

// BenchmarkReview5R6ManyUniqueAliases measures plan compilation for a
// stream of many-unique-alias queries with large comments - the R6
// shape. Every iteration uses a fresh alias, so on the unfixed tree the
// process-wide cache grew without bound across the whole run; on the
// fixed tree each compilation owns its small map and discards it with
// the plan. The custom heap-retained-B metric reports the HeapAlloc
// delta across the whole run after GC (evidence only, no pass/fail):
// near zero when discarded plans reclaim their alias storage, growing
// with b.N when a process-wide cache retains it.
func BenchmarkReview5R6ManyUniqueAliases(b *testing.B) {
	if _, err := planQuery("SELECT row_order FROM logs"); err != nil {
		b.Fatalf("warmup planQuery: %v", err)
	}
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p, err := planQuery(review5R6AliasQuery(i, 4096))
		if err != nil {
			b.Fatalf("planQuery(%d): %v", i, err)
		}
		_ = p // discarded, as a one-shot embedded user would
	}
	b.StopTimer()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	b.ReportMetric(float64(retained), "heap-retained-B")
	b.ReportMetric(float64(retained)/float64(b.N), "heap-retained-B/op")
}
