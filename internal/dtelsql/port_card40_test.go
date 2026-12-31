package dtelsql

// Card 40 wave 1 (decision 18, phase 2): the full-capture SQL ports
// and their independent oracles (doc/22-full-capture-port-spec.md
// section G, wave 1 - sections A, B.3/B.4 and D.1-D.3; sections C, E,
// F and the negative controls NC-1..NC-5 belong to later waves).
//
// These tests open the REAL sealed runs under testdata/full-capture/
// (decision 17 phase 1, PROVENANCE.md) and prove the ported checks on
// both the direct and the prepared path (portQueryBoth), asserting the
// EXACT expected row sets pinned from the spec. Every expected value
// was computed INDEPENDENTLY from the raw captures with zstd -dc + jq
// (the spec pastes the exact commands and outputs) and was RE-VERIFIED
// for this wave before pinning; no expected value comes from driver
// output. The live oracle comparisons re-derive the same values from
// the raw rows with the new independent oracles
// (testdata/ci-parity/oracle/petclinic-selected-oracle.jq and
// openobserve-full-capture-oracle.jq, which share no code with the
// driver) when jq and zstd are available; they skip otherwise, like
// the card 16/20/30/33 oracle tests, and FAIL in strict mode
// (DTEL_SQL_PARITY_STRICT=1).
//
// New SQL files under testdata/ci-parity/sql/:
//   petclinic/    too-few-crashes.sql, wrong-crash-status.sql,
//                 linked-crash-log.sql (doc/17 texts VERBATIM per
//                 spec section A)
//   openobserve/  correlation-match.sql (spec D-1, two ? binds),
//                 instance-change-unbound.sql (spec D-2(b)),
//                 correlation-presence.sql and instance-presence.sql
//                 (spec D-3 diagnostics)
//
// The CLI-level asserts live in cmd/dtel-sql/port_card40_test.go.
// Results are drafted for doc/19 rows 14 and 15 (the lead records
// them); issues belong in doc/18.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// ---------------------------------------------------------------------------
// pinned expected values (spec sections A, B.3, B.4, D.1-D.3; each
// independently re-verified with zstd -dc + jq for this wave)
// ---------------------------------------------------------------------------

const (
	port40PCRun       = "petclinic-selected"
	port40OOIncident  = "openobserve-incident"
	port40OOBaseline  = "openobserve-baseline"
	port40OOUnsampled = "openobserve-unsampled"
)

// petclinic-selected, spec section A (/oups trio) and B.4.
const (
	port40OupsTrace1 = "8c25cd6ae2d740fa156d5a920c6cf297"
	port40OupsSpan1  = "4db25bdbfdf6b823"
	port40OupsTrace2 = "1536c79d599c3644b9f29f356807b174"
	port40OupsSpan2  = "08478cf7421b46e8"

	port40PCWriteTrace  = "3f778c4cba75d5603bb3f810324b079a"
	port40PCWriteSpan   = "2172620e2e264ae7"
	port40PCWriteParent = "b82a23141f30677e"
	port40PCWriteDur    = "35389760"
	port40PCServerSpan  = "bc43be0c09c45436"
	port40PCInstance    = "d1bab917-5549-448f-b7d7-e309db40f6b0"
)

// openobserve-incident, spec "Verified run inventory" (requests.ndjson
// phase bindings) and D.1/D.2.
const (
	port40HealthyTrace  = "cda8be8a5e9227e20fc91e5632d04ff2"
	port40HealthySpan   = "7aff1e006ca05c8e"
	port40HealthyCorr   = "dtel-healthy-2a414fd4a27262a061e464b726ad2af8"
	port40OutageTrace   = "f21dc6336d6d269b1b7b712675934bb2"
	port40OutageSpan    = "5684986262cb600f"
	port40OutageCorr    = "dtel-outage-2a414fd4a27262a061e464b726ad2af8"
	port40RecoveryTrace = "1d145c4559baadf6869a32b0ed04776a"
	port40RecoverySpan  = "a94bb4f3df7279b8"
	port40RecoveryCorr  = "dtel-recovery-2a414fd4a27262a061e464b726ad2af8"

	port40HealthyParentSpan  = "29222b37b6136cb1"
	port40HealthyChildSpan   = "2833756a198e2936"
	port40RecoveryParentSpan = "f483797e62f74aaf"
	port40RecoveryChildSpan  = "8f0b32260631751d"
	port40AuditInstHealthy   = "8accb7dbf099-38"
	port40AuditInstRecovery  = "8accb7dbf099-133"

	port40OutageBuildReportSpan = "fee4fc0df353793e"
	port40OutageAuditLinkSpan   = "cfc3fef22d35830a"
)

// openobserve-baseline, spec D.1.
const (
	port40BaselineTrace = "b9ee40fedefc11178cd6c126325d530e"
	port40BaselineCorr  = "dtel-healthy-8b1242ddc59e6a71e98a06b6652c5754"
	port40BaselineSpan1 = "3e56f85323a27f67"
	port40BaselineSpan2 = "1d18b0c1a14bb55e"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// port40RunDir returns the absolute path of a committed full-capture
// run. A missing run FAILS - it never skips (a missing committed input
// must fail, card 37 review ISSUE 18b discipline).
func port40RunDir(t *testing.T, run string) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("testdata", "full-capture", run))
	if err != nil {
		t.Fatalf("run %s: %v", run, err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("full-capture run %s is missing (a missing committed input must fail, not skip): %v", run, err)
	}
	return abs
}

// port40Oracle runs one of the new independent oracles over a
// full-capture run's RAW rows: each existing <signal>.ndjson.zst is
// decompressed with zstd -dc into a private temp file and passed to
// jq -s (one file per signal; every raw row carries its "signal"
// field, and the oracle computes row_order as the 1-based position
// within the signal's rows). When the run has a requests.ndjson it is
// passed as --slurpfile req - the phase bindings live in that side
// file, which the SQL tables do not contain (spec D.2). The oracle
// shares no code with the driver.
func port40Oracle(t *testing.T, script, runDir string) map[string]any {
	t.Helper()
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	oracleDir, err := filepath.Abs(filepath.Join("testdata", "ci-parity", "oracle"))
	if err != nil {
		t.Fatalf("oracle dir: %v", err)
	}
	work := t.TempDir()
	args := []string{"-s", "-f", filepath.Join(oracleDir, script)}
	if req := filepath.Join(runDir, "requests.ndjson"); fileExists40(req) {
		args = append(args, "--slurpfile", "req", req)
	}
	for _, signal := range []string{"logs", "spans", "metrics"} {
		src := filepath.Join(runDir, signal+".ndjson.zst")
		if !fileExists40(src) {
			// e.g. the unsampled run has no span file at all
			// (spec section C: an unlisted signal reads as zero
			// rows).
			continue
		}
		out, err := exec.Command(zstd, "-dc", src).Output()
		if err != nil {
			t.Fatalf("zstd -dc %s: %v", src, err)
		}
		dst := filepath.Join(work, signal+".ndjson")
		if err := os.WriteFile(dst, out, 0o644); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
		args = append(args, dst)
	}
	v := portRunJQ(t, jq, args...)
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("oracle %s: output is %T, want object", script, v)
	}
	return m
}

// fileExists40 reports whether a regular file exists.
func fileExists40(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// port40Binding is one requests.ndjson phase line - the ? placeholder
// values the harness binds (--text), never inferred from timestamp
// order (spec "Verified run inventory").
type port40Binding struct {
	Phase         string `json:"phase"`
	TraceID       string `json:"trace_id"`
	SpanID        string `json:"span_id"`
	CorrelationID string `json:"correlation_id"`
}

// port40PhaseBindings reads a run's requests.ndjson and returns the
// phase name -> binding map. The derived binds are asserted equal to
// the pinned spec constants at each use site, so the binding path
// itself is pinned.
func port40PhaseBindings(t *testing.T, runDir string) map[string]port40Binding {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "requests.ndjson"))
	if err != nil {
		t.Fatalf("read requests.ndjson: %v", err)
	}
	out := map[string]port40Binding{}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var b port40Binding
		if err := json.Unmarshal(line, &b); err != nil {
			t.Fatalf("decode requests.ndjson line: %v", err)
		}
		if b.Phase == "" || b.TraceID == "" {
			t.Fatalf("requests.ndjson line missing phase/trace_id: %s", line)
		}
		if _, dup := out[b.Phase]; dup {
			t.Fatalf("requests.ndjson: duplicate phase %q (exactly one matching request per phase is required)", b.Phase)
		}
		out[b.Phase] = b
	}
	return out
}

// port40OraclePhase returns the oracle's per-phase object for one
// phase name.
func port40OraclePhase(t *testing.T, or map[string]any, phase string) map[string]any {
	t.Helper()
	list, ok := or["phases"].([]any)
	if !ok {
		t.Fatalf("oracle phases is %T, want array", or["phases"])
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("oracle phase entry is %T, want object", item)
		}
		if m["phase"] == phase {
			return m
		}
	}
	t.Fatalf("oracle has no phase %q", phase)
	return nil
}

// port40WithTrace maps oracle row objects to driver-shaped rows by
// prepending the trace id (the per-phase oracle objects omit it; the
// phase entry carries it). The comparison itself stays typed
// (rowsEqual normalizes both sides).
func port40WithTrace(t *testing.T, trace string, arr any, keys ...string) [][]any {
	t.Helper()
	rows := portNormJQRows(t, arr, keys...)
	for i := range rows {
		rows[i] = append([]any{trace}, rows[i]...)
	}
	return rows
}

// port40OracleCounts returns the oracle's signal counts.
func port40OracleCounts(t *testing.T, or map[string]any) map[string]int64 {
	t.Helper()
	c, ok := or["counts"].(map[string]any)
	if !ok {
		t.Fatalf("oracle counts is %T, want object", or["counts"])
	}
	out := map[string]int64{}
	for _, k := range []string{"logs", "spans", "metrics"} {
		n, ok := c[k].(json.Number)
		if !ok {
			t.Fatalf("oracle counts.%s is %T, want number", k, c[k])
		}
		v, err := n.Int64()
		if err != nil {
			t.Fatalf("oracle counts.%s: %v", k, err)
		}
		out[k] = v
	}
	return out
}

// port40OracleInt returns one integer oracle field.
func port40OracleInt(t *testing.T, or map[string]any, key string) int64 {
	t.Helper()
	n, ok := or[key].(json.Number)
	if !ok {
		t.Fatalf("oracle %s is %T, want number", key, or[key])
	}
	v, err := n.Int64()
	if err != nil {
		t.Fatalf("oracle %s: %v", key, err)
	}
	return v
}

// port40RequireBinding returns the named phase binding and asserts it
// equals the pinned spec constants (trace, request span, correlation).
func port40RequireBinding(t *testing.T, bindings map[string]port40Binding, phase, wantTrace, wantSpan, wantCorr string) port40Binding {
	t.Helper()
	b, ok := bindings[phase]
	if !ok {
		t.Fatalf("requests.ndjson has no %q phase", phase)
	}
	if b.TraceID != wantTrace || b.SpanID != wantSpan || b.CorrelationID != wantCorr {
		t.Fatalf("requests.ndjson %s binding = {trace %s span %s corr %s}, want {trace %s span %s corr %s} (spec inventory)",
			phase, b.TraceID, b.SpanID, b.CorrelationID, wantTrace, wantSpan, wantCorr)
	}
	return b
}

// ---------------------------------------------------------------------------
// section A: the /oups trio on petclinic-selected
// ---------------------------------------------------------------------------

// TestPort40PetClinicOupsTrio ports the doc/17 /oups trio (spec
// section A) onto the real petclinic-selected capture, on both the
// direct and prepared paths: too-few-crashes.sql expects ZERO rows
// (the /oups SERVER population is 2, so HAVING COUNT(*) < 2 fails and
// the global aggregate emits no row), wrong-crash-status.sql expects
// ZERO rows (both crash spans are ERROR + 500), and
// linked-crash-log.sql expects exactly the two (trace_id, span_id,
// row_order) tuples in the driver's join iteration order (spans
// capture order outer, logs capture order inner).
func TestPort40PetClinicOupsTrio(t *testing.T) {
	dir := port40RunDir(t, port40PCRun)
	db := attrOpenDB(t, dir)

	// A.2: count = 2 fails HAVING COUNT(*) < 2 -> zero rows. (Never
	// use --nonempty on this shape: the global group always emits one
	// row when the HAVING predicate holds.)
	tooFewQ := portReadSQL(t, "petclinic/too-few-crashes.sql")
	if rows := portQueryBoth(t, db, tooFewQ); len(rows) != 0 {
		t.Errorf("too-few-crashes rows = %v, want zero rows (count 2 fails HAVING COUNT(*) < 2)", portNormRows(rows))
	}

	// A.3: no /oups SERVER span violates ERROR + status code 500.
	wrongQ := portReadSQL(t, "petclinic/wrong-crash-status.sql")
	if rows := portQueryBoth(t, db, wrongQ); len(rows) != 0 {
		t.Errorf("wrong-crash-status rows = %v, want zero rows", portNormRows(rows))
	}

	// A.4: exactly the two linked error logs, in join iteration order.
	linkedQ := portReadSQL(t, "petclinic/linked-crash-log.sql")
	wantLinked := [][]any{
		{port40OupsTrace1, port40OupsSpan1, "102"},
		{port40OupsTrace2, port40OupsSpan2, "115"},
	}
	if got := portNormRows(portQueryBoth(t, db, linkedQ)); !rowsEqual(got, wantLinked) {
		t.Errorf("linked-crash-log rows = %v, want %v", got, wantLinked)
	}
	// Metadata checked SEPARATELY from the cells (card 37, review
	// ISSUE 18b).
	cols, types := portQueryMetadata(t, db, linkedQ)
	if !rowsEqual([][]any{stringsToAny(cols)}, [][]any{{"trace_id", "span_id", "row_order"}}) ||
		!rowsEqual([][]any{stringsToAny(types)}, [][]any{{"TEXT", "TEXT", "BIGINT"}}) {
		t.Errorf("linked-crash-log metadata = %v %v, want [trace_id span_id row_order] [TEXT TEXT BIGINT]", cols, types)
	}

	// The optional oracle leg lives in a subtest so a tool skip never
	// masks the SQL assertions above (card 37, review ISSUE 18b); in
	// strict mode a missing tool fails instead.
	t.Run("independent-oracle", func(t *testing.T) {
		or := port40Oracle(t, "petclinic-selected-oracle.jq", dir)
		counts := port40OracleCounts(t, or)
		if counts["logs"] != 123 || counts["spans"] != 276 || counts["metrics"] != 1110 {
			t.Errorf("oracle counts = %v, want logs 123 spans 276 metrics 1110 (spec inventory)", counts)
		}
		// A.1: the /oups SERVER population itself (the basis of all
		// three checks): 2 spans, capture order.
		if n := port40OracleInt(t, or, "oups_count"); n != 2 {
			t.Errorf("oracle oups_count = %d, want 2", n)
		}
		wantPop := [][]any{
			{port40OupsTrace1, port40OupsSpan1},
			{port40OupsTrace2, port40OupsSpan2},
		}
		if got := portNormJQRows(t, or["oups_server_spans"], "trace_id", "span_id"); !rowsEqual(got, wantPop) {
			t.Errorf("oracle oups_server_spans = %v, want %v", got, wantPop)
		}
		// A.2/A.3: the expected row sets are empty.
		if rows, ok := or["too_few_crashes_rows"].([]any); !ok || len(rows) != 0 {
			t.Errorf("oracle too_few_crashes_rows = %v, want empty", or["too_few_crashes_rows"])
		}
		if rows, ok := or["wrong_crash_status_rows"].([]any); !ok || len(rows) != 0 {
			t.Errorf("oracle wrong_crash_status_rows = %v, want empty", or["wrong_crash_status_rows"])
		}
		// A.4: the same two tuples from the raw rows.
		if got := portNormJQRows(t, or["linked_crash_log_rows"], "trace_id", "span_id", "row_order"); !rowsEqual(got, wantLinked) {
			t.Errorf("oracle linked_crash_log_rows = %v, want %v", got, wantLinked)
		}
	})
}

// ---------------------------------------------------------------------------
// section B.4: the existing PetClinic ports on the real full capture
// ---------------------------------------------------------------------------

// TestPort40PetClinicFullCapturePorts proves the already-shipped
// PetClinic ports (failed-pet-write.sql, registration-parent.sql and
// its three-id diagnostic) on the real petclinic-selected capture with
// the spec B.4 independent values, plus the two-hop shared-key
// predicate over the two result sets.
func TestPort40PetClinicFullCapturePorts(t *testing.T) {
	dir := port40RunDir(t, port40PCRun)
	db := attrOpenDB(t, dir)

	writes := portQueryBoth(t, db, portReadSQL(t, "petclinic/failed-pet-write.sql"))
	wantWrites := [][]any{{port40PCWriteTrace, port40PCWriteSpan, port40PCWriteParent, port40PCWriteDur}}
	if got := portNormRows(writes); !rowsEqual(got, wantWrites) {
		t.Errorf("failed-pet-write rows = %v, want %v", got, wantWrites)
	}

	parents := portQueryBoth(t, db, portReadSQL(t, "petclinic/registration-parent.sql"))
	wantParents := [][]any{{port40PCWriteTrace, port40PCWriteParent}}
	if got := portNormRows(parents); !rowsEqual(got, wantParents) {
		t.Errorf("registration-parent rows = %v, want %v", got, wantParents)
	}

	diag := portQueryBoth(t, db, portReadSQL(t, "petclinic/registration-parent-three-id.sql"))
	wantDiag := [][]any{{port40PCWriteTrace, port40PCWriteParent, port40PCServerSpan}}
	if got := portNormRows(diag); !rowsEqual(got, wantDiag) {
		t.Errorf("registration-parent-three-id rows = %v, want %v", got, wantDiag)
	}

	// The two-hop predicate over the driver result sets: a shared
	// (trace_id, repository span_id) between the failed write's parent
	// and the upper edge's repository span. Two separate nonempty
	// checks could pass on unrelated requests; this cannot.
	shared := false
	for _, w := range writes {
		if w[0] == nil || w[2] == nil {
			continue
		}
		for _, p := range parents {
			if p[0] == w[0] && p[1] == w[2] {
				shared = true
			}
		}
	}
	if !shared {
		t.Errorf("no shared (trace_id, repository span_id) between the failed write and the upper edge")
	}

	t.Run("independent-oracle", func(t *testing.T) {
		or := port40Oracle(t, "petclinic-selected-oracle.jq", dir)
		if got := portNormJQRows(t, or["failed_writes"], "trace_id", "span_id", "parent_id", "duration_ns"); !rowsEqual(got, wantWrites) {
			t.Errorf("oracle failed_writes = %v, want %v", got, wantWrites)
		}
		if got := portNormJQRows(t, or["parent_edges"], "trace_id", "repository_span_id", "server_span_id"); !rowsEqual(got, wantDiag) {
			t.Errorf("oracle parent_edges = %v, want %v", got, wantDiag)
		}
		if or["two_hop"] != true {
			t.Errorf("oracle two_hop = %v, want true", or["two_hop"])
		}
	})
}

// ---------------------------------------------------------------------------
// section B.3: the incident run's outage phase (probe B-1 values)
// ---------------------------------------------------------------------------

// TestPort40IncidentOutagePhase proves the existing OpenObserve phase
// checks on the real openobserve-incident capture bound to the outage
// phase derived from requests.ndjson, with the spec B.3 independent
// values (the values behind the spec's empirical probe B-1).
func TestPort40IncidentOutagePhase(t *testing.T) {
	dir := port40RunDir(t, port40OOIncident)
	db := attrOpenDB(t, dir)
	bindings := port40PhaseBindings(t, dir)
	outage := port40RequireBinding(t, bindings, "outage",
		port40OutageTrace, port40OutageSpan, port40OutageCorr)
	trace, span := outage.TraceID, outage.SpanID

	// phase-logs-evidence.sql: the phase was captured - 5 logs on the
	// outage trace (row_order 19, 20, 21, 24, 25).
	evQ := portReadSQL(t, "openobserve/phase-logs-evidence.sql")
	wantEv := [][]any{
		{trace, port40OutageBuildReportSpan, "19"},
		{trace, port40OutageBuildReportSpan, "20"},
		{trace, span, "21"},
		{trace, port40OutageAuditLinkSpan, "24"},
		{trace, span, "25"},
	}
	if got := portNormRows(portQueryBoth(t, db, evQ, trace)); !rowsEqual(got, wantEv) {
		t.Errorf("phase-logs-evidence(outage) = %v, want %v", got, wantEv)
	}

	// outage-server-witness.sql (trace + request span binds): the one
	// reporting SERVER span, ERROR + code 500.
	srvQ := portReadSQL(t, "openobserve/outage-server-witness.sql")
	wantSrv := [][]any{{trace, span, "ERROR", "500"}}
	if got := portNormRows(portQueryBoth(t, db, srvQ, trace, span)); !rowsEqual(got, wantSrv) {
		t.Errorf("outage-server-witness = %v, want %v", got, wantSrv)
	}

	// outage-buildreport-witness.sql: the BuildReport ERROR span.
	brQ := portReadSQL(t, "openobserve/outage-buildreport-witness.sql")
	wantBr := [][]any{{trace, port40OutageBuildReportSpan, "BuildReport", "ERROR"}}
	if got := portNormRows(portQueryBoth(t, db, brQ, trace)); !rowsEqual(got, wantBr) {
		t.Errorf("outage-buildreport-witness = %v, want %v", got, wantBr)
	}

	// outage-audit-link-witness.sql: the call audit-service error link
	// (log row_order 24).
	alQ := portReadSQL(t, "openobserve/outage-audit-link-witness.sql")
	wantAl := [][]any{{trace, port40OutageAuditLinkSpan, "24"}}
	if got := portNormRows(portQueryBoth(t, db, alQ, trace)); !rowsEqual(got, wantAl) {
		t.Errorf("outage-audit-link-witness = %v, want %v", got, wantAl)
	}

	// cross-service-edge.sql: NO cross-service edge on the outage
	// trace (its 4 edges are all reporting-internal).
	negQ := portReadSQL(t, "openobserve/cross-service-edge.sql")
	if rows := portQueryBoth(t, db, negQ, trace); len(rows) != 0 {
		t.Errorf("cross-service-edge(outage) = %v, want zero rows", portNormRows(rows))
	}

	// outage-server-status.sql: no SERVER span violates ERROR + 500.
	stQ := portReadSQL(t, "openobserve/outage-server-status.sql")
	if rows := portQueryBoth(t, db, stQ, trace); len(rows) != 0 {
		t.Errorf("outage-server-status(outage) = %v, want zero rows", portNormRows(rows))
	}

	// reporting-to-audit.sql: no audit edge on the outage trace.
	edgeQ := portReadSQL(t, "openobserve/reporting-to-audit.sql")
	if rows := portQueryBoth(t, db, edgeQ, trace); len(rows) != 0 {
		t.Errorf("reporting-to-audit(outage) = %v, want zero rows", portNormRows(rows))
	}

	// error-log-links.sql (the unbound diagnostic): exactly the 4
	// error log links of the run, all on the outage trace, in
	// row_order order.
	linksQ := portReadSQL(t, "openobserve/error-log-links.sql")
	wantLinks := [][]any{
		{trace, port40OutageBuildReportSpan, "20", "BuildReport", "ERROR"},
		{trace, span, "21", "GET /reports/build", "ERROR"},
		{trace, port40OutageAuditLinkSpan, "24", "call audit-service", "ERROR"},
		{trace, span, "25", "GET /reports/build", "ERROR"},
	}
	if got := portNormRows(portQueryBoth(t, db, linksQ)); !rowsEqual(got, wantLinks) {
		t.Errorf("error-log-links = %v, want %v", got, wantLinks)
	}

	t.Run("independent-oracle", func(t *testing.T) {
		or := port40Oracle(t, "openobserve-full-capture-oracle.jq", dir)
		counts := port40OracleCounts(t, or)
		if counts["logs"] != 34 || counts["spans"] != 23 || counts["metrics"] != 136 {
			t.Errorf("oracle counts = %v, want logs 34 spans 23 metrics 136 (spec inventory)", counts)
		}
		// The requests.ndjson bindings re-derived by the oracle must
		// equal the pinned spec inventory.
		wantPhases := [][]any{
			{"healthy", port40HealthyTrace, port40HealthySpan, port40HealthyCorr},
			{"outage", port40OutageTrace, port40OutageSpan, port40OutageCorr},
			{"recovery", port40RecoveryTrace, port40RecoverySpan, port40RecoveryCorr},
		}
		if got := portNormJQRows(t, or["request_phases"], "phase", "trace_id", "span_id", "correlation_id"); !rowsEqual(got, wantPhases) {
			t.Errorf("oracle request_phases = %v, want %v", got, wantPhases)
		}
		ph := port40OraclePhase(t, or, "outage")
		if ph["trace_id"] != trace {
			t.Errorf("oracle outage trace_id = %v, want %s", ph["trace_id"], trace)
		}
		if got := port40WithTrace(t, trace, ph["phase_logs"], "span_id", "row_order"); !rowsEqual(got, wantEv) {
			t.Errorf("oracle outage phase_logs = %v, want %v", got, wantEv)
		}
		if got := port40WithTrace(t, trace, ph["server_witness_rows"], "span_id", "status", "code"); !rowsEqual(got, wantSrv) {
			t.Errorf("oracle outage server_witness_rows = %v, want %v", got, wantSrv)
		}
		if got := port40WithTrace(t, trace, ph["buildreport_error_rows"], "span_id", "name", "status"); !rowsEqual(got, wantBr) {
			t.Errorf("oracle outage buildreport_error_rows = %v, want %v", got, wantBr)
		}
		if got := port40WithTrace(t, trace, ph["audit_link_witness_rows"], "span_id", "row_order"); !rowsEqual(got, wantAl) {
			t.Errorf("oracle outage audit_link_witness_rows = %v, want %v", got, wantAl)
		}
		for _, key := range []string{"cross_service_edges", "bad_server_status_rows", "reporting_to_audit_rows", "correlation_match_rows"} {
			if rows, ok := ph[key].([]any); !ok || len(rows) != 0 {
				t.Errorf("oracle outage %s = %v, want empty", key, ph[key])
			}
		}
		if got := portNormJQRows(t, or["error_log_links"], "trace_id", "span_id", "row_order", "name", "status"); !rowsEqual(got, wantLinks) {
			t.Errorf("oracle error_log_links = %v, want %v", got, wantLinks)
		}
	})
}

// ---------------------------------------------------------------------------
// sections D.1/D.2: correlation match + instance change on the incident run
// ---------------------------------------------------------------------------

// TestPort40CorrelationAndInstance proves the spec D.1/D.2 checks on
// the real openobserve-incident capture: reporting-to-audit.sql with
// its now-real projected columns on the healthy and recovery traces,
// correlation-match.sql (two ? binds: phase trace + phase correlation
// from requests.ndjson) on all three phases, and the unbound
// instance-change variant (D-2(b)) returning exactly the two edges
// whose instance values differ.
func TestPort40CorrelationAndInstance(t *testing.T) {
	dir := port40RunDir(t, port40OOIncident)
	db := attrOpenDB(t, dir)
	bindings := port40PhaseBindings(t, dir)
	healthy := port40RequireBinding(t, bindings, "healthy",
		port40HealthyTrace, port40HealthySpan, port40HealthyCorr)
	outage := port40RequireBinding(t, bindings, "outage",
		port40OutageTrace, port40OutageSpan, port40OutageCorr)
	recovery := port40RequireBinding(t, bindings, "recovery",
		port40RecoveryTrace, port40RecoverySpan, port40RecoveryCorr)

	wantHealthyEdge := [][]any{{
		port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan,
		port40AuditInstHealthy, port40HealthyCorr,
	}}
	wantRecoveryEdge := [][]any{{
		port40RecoveryTrace, port40RecoveryParentSpan, port40RecoveryChildSpan,
		port40AuditInstRecovery, port40RecoveryCorr,
	}}

	// D.1: reporting-to-audit.sql projected columns on the incident
	// run - the excerpt's NULLs are now real values.
	edgeQ := portReadSQL(t, "openobserve/reporting-to-audit.sql")
	if got := portNormRows(portQueryBoth(t, db, edgeQ, healthy.TraceID)); !rowsEqual(got, wantHealthyEdge) {
		t.Errorf("reporting-to-audit(healthy) = %v, want %v", got, wantHealthyEdge)
	}
	if got := portNormRows(portQueryBoth(t, db, edgeQ, recovery.TraceID)); !rowsEqual(got, wantRecoveryEdge) {
		t.Errorf("reporting-to-audit(recovery) = %v, want %v", got, wantRecoveryEdge)
	}

	// D-1 correlation-match.sql: the edge query plus the correlation
	// equality filter, bound to (phase trace, phase correlation).
	corrQ := portReadSQL(t, "openobserve/correlation-match.sql")
	if got := portNormRows(portQueryBoth(t, db, corrQ, healthy.TraceID, healthy.CorrelationID)); !rowsEqual(got, wantHealthyEdge) {
		t.Errorf("correlation-match(healthy) = %v, want %v", got, wantHealthyEdge)
	}
	if rows := portQueryBoth(t, db, corrQ, outage.TraceID, outage.CorrelationID); len(rows) != 0 {
		t.Errorf("correlation-match(outage) = %v, want zero rows (no audit spans on that trace)", portNormRows(rows))
	}
	if got := portNormRows(portQueryBoth(t, db, corrQ, recovery.TraceID, recovery.CorrelationID)); !rowsEqual(got, wantRecoveryEdge) {
		t.Errorf("correlation-match(recovery) = %v, want %v", got, wantRecoveryEdge)
	}
	// The correlation filter bites: the healthy trace bound with the
	// OUTAGE correlation id matches nothing (independently computed:
	// zero rows).
	if rows := portQueryBoth(t, db, corrQ, healthy.TraceID, outage.CorrelationID); len(rows) != 0 {
		t.Errorf("correlation-match(healthy trace, outage correlation) = %v, want zero rows (the filter must bite)", portNormRows(rows))
	}

	// D-2(b): the unbound instance-change variant returns exactly the
	// two edges, healthy first (child capture order).
	unboundQ := portReadSQL(t, "openobserve/instance-change-unbound.sql")
	wantUnbound := [][]any{wantHealthyEdge[0], wantRecoveryEdge[0]}
	rows := portQueryBoth(t, db, unboundQ)
	if got := portNormRows(rows); !rowsEqual(got, wantUnbound) {
		t.Errorf("instance-change-unbound rows = %v, want %v", got, wantUnbound)
	}
	// The instance-change control itself: the two res()
	// service.instance.id values DIFFER (8accb7dbf099-38 vs
	// 8accb7dbf099-133), and each row's correlation matches its
	// trace's requests.ndjson correlation_id.
	if len(rows) == 2 {
		if rows[0][3] == rows[1][3] {
			t.Errorf("instance-change control: the two instance values are equal (%v), want a change", rows[0][3])
		}
		byTrace := map[string]port40Binding{}
		for _, b := range bindings {
			byTrace[b.TraceID] = b
		}
		for _, r := range rows {
			tr, ok := r[0].(string)
			if !ok {
				t.Errorf("instance-change row trace_id is %T, want string", r[0])
				continue
			}
			b, ok := byTrace[tr]
			if !ok {
				t.Errorf("instance-change row trace %s is not bound in requests.ndjson", tr)
				continue
			}
			if r[4] != b.CorrelationID {
				t.Errorf("instance-change row trace %s correlation = %v, want requests.ndjson correlation_id %s", tr, r[4], b.CorrelationID)
			}
		}
	}

	t.Run("independent-oracle", func(t *testing.T) {
		or := port40Oracle(t, "openobserve-full-capture-oracle.jq", dir)
		// D.1: the unbound edge list from the raw rows.
		if got := portNormJQRows(t, or["reporting_to_audit_edges"],
			"trace_id", "parent_span_id", "child_span_id", "instance", "correlation"); !rowsEqual(got, wantUnbound) {
			t.Errorf("oracle reporting_to_audit_edges = %v, want %v", got, wantUnbound)
		}
		// D.1: the distinct instance values include both audit
		// instances (the change) and the reporting instance.
		wantValues := []any{"8accb7dbf099-133", "8accb7dbf099-38", "8accb7dbf099-71"}
		if got, ok := or["instance_values"].([]any); !ok || !rowsEqual([][]any{got}, [][]any{wantValues}) {
			t.Errorf("oracle instance_values = %v, want %v", or["instance_values"], wantValues)
		}
		// Per-phase bound shapes (binds applied from requests.ndjson
		// inside the oracle).
		phH := port40OraclePhase(t, or, "healthy")
		if got := port40WithTrace(t, port40HealthyTrace, phH["reporting_to_audit_rows"],
			"parent_span_id", "child_span_id", "instance", "correlation"); !rowsEqual(got, wantHealthyEdge) {
			t.Errorf("oracle healthy reporting_to_audit_rows = %v, want %v", got, wantHealthyEdge)
		}
		if got := port40WithTrace(t, port40HealthyTrace, phH["correlation_match_rows"],
			"parent_span_id", "child_span_id", "instance", "correlation"); !rowsEqual(got, wantHealthyEdge) {
			t.Errorf("oracle healthy correlation_match_rows = %v, want %v", got, wantHealthyEdge)
		}
		phR := port40OraclePhase(t, or, "recovery")
		if got := port40WithTrace(t, port40RecoveryTrace, phR["reporting_to_audit_rows"],
			"parent_span_id", "child_span_id", "instance", "correlation"); !rowsEqual(got, wantRecoveryEdge) {
			t.Errorf("oracle recovery reporting_to_audit_rows = %v, want %v", got, wantRecoveryEdge)
		}
		if got := port40WithTrace(t, port40RecoveryTrace, phR["correlation_match_rows"],
			"parent_span_id", "child_span_id", "instance", "correlation"); !rowsEqual(got, wantRecoveryEdge) {
			t.Errorf("oracle recovery correlation_match_rows = %v, want %v", got, wantRecoveryEdge)
		}
		phO := port40OraclePhase(t, or, "outage")
		for _, key := range []string{"reporting_to_audit_rows", "correlation_match_rows"} {
			if rows, ok := phO[key].([]any); !ok || len(rows) != 0 {
				t.Errorf("oracle outage %s = %v, want empty", key, phO[key])
			}
		}
	})
}

// ---------------------------------------------------------------------------
// section D.3: correlation / instance presence diagnostics
// ---------------------------------------------------------------------------

// TestPort40PresenceDiagnostics proves the spec D.3 diagnostics on the
// real captures: correlation-presence.sql returns the D.1 list on the
// incident run (5 rows, capture order), 2 rows on the baseline run and
// 0 rows on the unsampled run (asserted through a direct query only -
// NEVER with --require spans, spec section C: a required signal with
// zero rows is unusable evidence), and instance-presence.sql returns
// 276 on petclinic-selected and 23 on the incident run (D.1: 23/23
// spans carry res.service.instance.id).
func TestPort40PresenceDiagnostics(t *testing.T) {
	corrQ := portReadSQL(t, "openobserve/correlation-presence.sql")
	instQ := portReadSQL(t, "openobserve/instance-presence.sql")

	// Incident: the 5 correlation spans of D.1, capture order.
	incDir := port40RunDir(t, port40OOIncident)
	incDB := attrOpenDB(t, incDir)
	wantInc := [][]any{
		{port40HealthyChildSpan, port40HealthyCorr},
		{port40HealthySpan, port40HealthyCorr},
		{port40OutageSpan, port40OutageCorr},
		{port40RecoverySpan, port40RecoveryCorr},
		{port40RecoveryChildSpan, port40RecoveryCorr},
	}
	if got := portNormRows(portQueryBoth(t, incDB, corrQ)); !rowsEqual(got, wantInc) {
		t.Errorf("correlation-presence(incident) = %v, want %v", got, wantInc)
	}
	// D.1: 23/23 incident spans carry res.service.instance.id.
	wantInstInc := [][]any{{"23"}}
	if got := portNormRows(portQueryBoth(t, incDB, instQ)); !rowsEqual(got, wantInstInc) {
		t.Errorf("instance-presence(incident) = %v, want %v", got, wantInstInc)
	}

	// Baseline: 2 correlation spans (D.1).
	baseDir := port40RunDir(t, port40OOBaseline)
	baseDB := attrOpenDB(t, baseDir)
	wantBase := [][]any{
		{port40BaselineSpan1, port40BaselineCorr},
		{port40BaselineSpan2, port40BaselineCorr},
	}
	if got := portNormRows(portQueryBoth(t, baseDB, corrQ)); !rowsEqual(got, wantBase) {
		t.Errorf("correlation-presence(baseline) = %v, want %v", got, wantBase)
	}

	// Unsampled: zero rows (no span signal at all). Direct query
	// only - the CLI must never assert this with --require spans.
	unsDir := port40RunDir(t, port40OOUnsampled)
	unsDB := attrOpenDB(t, unsDir)
	if rows := portQueryBoth(t, unsDB, corrQ); len(rows) != 0 {
		t.Errorf("correlation-presence(unsampled) = %v, want zero rows", portNormRows(rows))
	}

	// PetClinic: the D.3 instance presence diagnostic, 276.
	pcDir := port40RunDir(t, port40PCRun)
	pcDB := attrOpenDB(t, pcDir)
	wantInstPC := [][]any{{"276"}}
	if got := portNormRows(portQueryBoth(t, pcDB, instQ)); !rowsEqual(got, wantInstPC) {
		t.Errorf("instance-presence(petclinic) = %v, want %v", got, wantInstPC)
	}

	// Oracle legs, one subtest per run so a tool skip never masks the
	// SQL assertions above.
	t.Run("independent-oracle-incident", func(t *testing.T) {
		or := port40Oracle(t, "openobserve-full-capture-oracle.jq", incDir)
		counts := port40OracleCounts(t, or)
		if counts["logs"] != 34 || counts["spans"] != 23 || counts["metrics"] != 136 {
			t.Errorf("oracle counts = %v, want logs 34 spans 23 metrics 136", counts)
		}
		if got := portNormJQRows(t, or["correlation_spans"], "span_id", "correlation"); !rowsEqual(got, wantInc) {
			t.Errorf("oracle correlation_spans = %v, want %v", got, wantInc)
		}
		if n := port40OracleInt(t, or, "correlation_presence_count"); n != 5 {
			t.Errorf("oracle correlation_presence_count = %d, want 5", n)
		}
		if n := port40OracleInt(t, or, "instance_presence_count"); n != 23 {
			t.Errorf("oracle instance_presence_count = %d, want 23", n)
		}
	})
	t.Run("independent-oracle-baseline", func(t *testing.T) {
		or := port40Oracle(t, "openobserve-full-capture-oracle.jq", baseDir)
		counts := port40OracleCounts(t, or)
		if counts["logs"] != 18 || counts["spans"] != 9 || counts["metrics"] != 87 {
			t.Errorf("oracle counts = %v, want logs 18 spans 9 metrics 87", counts)
		}
		if got := portNormJQRows(t, or["correlation_spans"], "span_id", "correlation"); !rowsEqual(got, wantBase) {
			t.Errorf("oracle correlation_spans = %v, want %v", got, wantBase)
		}
		if n := port40OracleInt(t, or, "correlation_presence_count"); n != 2 {
			t.Errorf("oracle correlation_presence_count = %d, want 2", n)
		}
	})
	t.Run("independent-oracle-unsampled", func(t *testing.T) {
		or := port40Oracle(t, "openobserve-full-capture-oracle.jq", unsDir)
		counts := port40OracleCounts(t, or)
		if counts["logs"] != 34 || counts["spans"] != 0 || counts["metrics"] != 133 {
			t.Errorf("oracle counts = %v, want logs 34 spans 0 metrics 133", counts)
		}
		if rows, ok := or["correlation_spans"].([]any); !ok || len(rows) != 0 {
			t.Errorf("oracle correlation_spans = %v, want empty", or["correlation_spans"])
		}
		if n := port40OracleInt(t, or, "correlation_presence_count"); n != 0 {
			t.Errorf("oracle correlation_presence_count = %d, want 0", n)
		}
	})
	t.Run("independent-oracle-petclinic", func(t *testing.T) {
		or := port40Oracle(t, "petclinic-selected-oracle.jq", pcDir)
		counts := port40OracleCounts(t, or)
		if counts["logs"] != 123 || counts["spans"] != 276 || counts["metrics"] != 1110 {
			t.Errorf("oracle counts = %v, want logs 123 spans 276 metrics 1110", counts)
		}
		if n := port40OracleInt(t, or, "instance_presence_count"); n != 276 {
			t.Errorf("oracle instance_presence_count = %d, want 276", n)
		}
		wantValues := []any{port40PCInstance}
		if got, ok := or["instance_values"].([]any); !ok || !rowsEqual([][]any{got}, [][]any{wantValues}) {
			t.Errorf("oracle instance_values = %v, want %v", or["instance_values"], wantValues)
		}
	})
}
