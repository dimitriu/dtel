package dtelsql

// Card 40 wave 4 (decision 18, phase 2): the real-capture DIRECT +
// PREPARED acceptance matrix (GOAL.md card 40: "each port proves
// against the real runs direct + prepared"; doc/22-full-capture-
// port-spec.md section G). Waves 1-3 are green but the lead's final
// acceptance audit found a coverage gap, not a driver failure: several
// wave-2 healthy/baseline/unsampled shapes have real-capture
// CLI/check.sh proof (cmd/dtel-sql/port_card40_harness_test.go) but no
// explicit root Go direct + prepared proof. This file closes exactly
// that gap. It adds no production code, SQL, fixture, harness or doc
// change and duplicates no wave-1..3 root test.
//
// Every leg runs portQueryBoth on the REAL committed run under
// testdata/full-capture/, so each query is exercised on BOTH the
// direct (QueryerContext) and the prepared (StmtQueryContext) path and
// the two results must be identical. Every expected row set was
// derived INDEPENDENTLY from that run's raw zstd rows with
// zstd -dc | jq before pinning (the exact commands and outputs are
// quoted in doc/22 sections B.3/C/D.1 and were re-run for this wave);
// the "independent-raw-recomputation" subtests re-derive the same
// values LIVE from the raw rows with the jq restatements below (which
// share no code with the driver), cross-check them against the pinned
// constants and re-assert the driver rows against the recomputed ones.
// No expectation comes from driver output. Independent row counts are
// pinned next to every expectation so an empty or wrong oracle cannot
// make a leg vacuous; the zero-row legs additionally carry raw-count
// proofs, signal-total pins (the oracle reads a nonempty file) and
// negative bind controls (a valid but wrong trace/correlation returns
// zero, while the same shape bound to a trace that HAS rows returns
// them - the zero is the data, not a broken query).
//
// Coverage map (new here vs already proven):
//   A openobserve-incident, HEALTHY and RECOVERY phases (bindings from
//     requests.ndjson):
//       1. phase-logs-evidence.sql - 4 rows on EACH phase, exact
//          raw-derived rows, both paths. NEW (wave 1 pinned the outage
//          5; the wave-2 CLI pin is "ok phase-evidence/healthy rows=4"
//          and "ok phase-evidence/recovery rows=4").
//       2. cross-service-edge.sql positive control - 1 row on EACH
//          phase, exact edge values, both paths. NEW (wave 1 pinned
//          the outage zero; wave 2 pinned the CLI rows=1 lines).
//       3. inline zero-error-log shape (check.sh FC_SQL_PHASE_ERROR_LOGS)
//          - 0 on EACH phase, both paths, raw count proven zero. NEW
//          (wave 2 pinned the CLI "ok healthy/error-logs rows=0" lines).
//       4. inline zero-error-span shape (FC_SQL_PHASE_ERROR_SPANS) -
//          0 on EACH phase, both paths, raw count proven zero. NEW.
//     Already proven in wave 1 on these phases and NOT duplicated:
//     reporting-to-audit.sql, correlation-match.sql,
//     instance-change-unbound.sql (TestPort40CorrelationAndInstance).
//   B openobserve-baseline, HEALTHY phase:
//       1. phase-logs-evidence.sql - 4 rows, exact values, both paths. NEW.
//       2. reporting-to-audit.sql - 1 row, exact edge including
//          instance/correlation, both paths. NEW on this run.
//       3. cross-service-edge.sql - 1 positive-control row, both paths. NEW.
//       4. correlation-match.sql with the baseline trace and
//          correlation_id from requests.ndjson - 1 row, both paths. NEW.
//       5. error-log-links.sql diagnostic - 0 rows, both paths; the raw
//          join count is proven zero. NEW.
//   C openobserve-unsampled, ALL THREE phases:
//       1. phase-logs-evidence.sql - exact raw-derived rows, counts
//          healthy 4 / outage 5 / recovery 4, both paths. NEW.
//       2. inline phase span query (FC_SQL_PHASE_SPANS) - 0 rows on
//          EACH phase, both paths; absence proven from BOTH
//          manifest.json (no span key) and the missing
//          spans.ndjson.zst. No raw-file helper that requires a spans
//          file is called, and --require spans is never used as a
//          passing shape (spec C-1; wave 2 pins the CLI semantics).
//       3. inline outage error-log query (FC_SQL_PHASE_ERROR_LOGS) -
//          exactly 4 raw-derived rows on outage, both paths. NEW.
//       4. C-5 shape (FC_SQL_PHASE_SPANS_TRACE) on outage - 0 rows,
//          both paths, plus SELECT COUNT(*) FROM metrics = 133 on both
//          paths with the raw count pinned independently, so the
//          metrics side of C-5 is explicit in the Go matrix. NEW.
//
// Results are drafted for doc/19 rows 16-17 (the lead records them).

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// ---------------------------------------------------------------------------
// pinned bindings and inline SQL shapes
// ---------------------------------------------------------------------------

// openobserve-unsampled phase bindings (requests.ndjson; spec
// "Verified run inventory"). The incident and baseline bindings are
// the wave-1 constants port40Healthy*/port40Outage*/port40Recovery*
// and port40Baseline*.
const (
	port40MatrixUnsampledHealthyTrace  = "93ac0a3deffa8483d4a2d6e7737a45c2"
	port40MatrixUnsampledHealthySpan   = "a923c5bfe4e18831"
	port40MatrixUnsampledHealthyCorr   = "dtel-healthy-96a595a7dfe186621a1fcaab2bc720a0"
	port40MatrixUnsampledOutageTrace   = "2213c467ca57eefd8e3cd72099763df5"
	port40MatrixUnsampledOutageSpan    = "8785c906944add70"
	port40MatrixUnsampledOutageCorr    = "dtel-outage-96a595a7dfe186621a1fcaab2bc720a0"
	port40MatrixUnsampledRecoveryTrace = "2f42c4b8d62cb145c364c92f431ff49e"
	port40MatrixUnsampledRecoverySpan  = "73e7c9bf95a1f804"
	port40MatrixUnsampledRecoveryCorr  = "dtel-recovery-96a595a7dfe186621a1fcaab2bc720a0"
)

// The check.sh inline SQL shapes (FC_SQL_* in
// testdata/ci-parity/check.sh), restated verbatim so the Go matrix
// proves the same query texts on both driver paths.
const (
	port40MatrixSQLErrorLogs       = "SELECT trace_id, span_id, row_order FROM logs WHERE trace_id = ? AND sev_num >= 17"
	port40MatrixSQLErrorSpans      = "SELECT trace_id, span_id, status FROM spans WHERE trace_id = ? AND status = 'ERROR'"
	port40MatrixSQLPhaseSpans      = "SELECT trace_id, span_id FROM spans WHERE trace_id = ?"
	port40MatrixSQLPhaseSpansTrace = "SELECT trace_id FROM spans WHERE trace_id = ?"
	port40MatrixSQLMetricsCount    = "SELECT COUNT(*) FROM metrics"
)

// ---------------------------------------------------------------------------
// jq restatements of the SQL shapes over the raw rows (independent
// recomputation; they share no code with the driver). NULL discipline
// per card 37 review ISSUE 18b: join keys are guarded on both sides
// (null == null must never manufacture a match), both services are
// guarded where SQL `!=` would differ from bare jq, and the SQL
// three-valued logic is mirrored arm by arm (SQL `sev_num >= 17` is
// not true for NULL, exactly like the guarded jq arm).
// ---------------------------------------------------------------------------

const (
	// phase-logs-evidence.sql restated over the raw logs rows:
	// [trace_id, span_id, row_order] for trace_id = $t in capture
	// order; row_order is the 1-based line number in logs.ndjson
	// (doc/02), which input_line_number reads directly.
	port40MatrixJQPhaseLogs = `select(.trace_id == $t) | [.trace_id, .span_id, input_line_number]`

	// The inline error-log shape restated: the same projection with
	// the sev_num >= 17 filter (NULL-guarded like the SQL comparison).
	port40MatrixJQErrorLogs = `select(.trace_id == $t and .sev_num != null and .sev_num >= 17) | [.trace_id, .span_id, input_line_number]`

	// The inline error-span shape restated over the raw spans rows
	// (SQL `status = 'ERROR'` is not true for NULL; bare jq == agrees).
	port40MatrixJQErrorSpans = `select(.trace_id == $t and .status == "ERROR") | [.trace_id, .span_id, .status]`

	// cross-service-edge.sql restated over the slurped raw spans ($s):
	// child (c, the left table of the SQL JOIN) outer in capture order,
	// parent (p) inner - the driver's join iteration order. Both
	// services guarded non-null (SQL `p.service != c.service` is never
	// true with NULL; bare jq != would be).
	port40MatrixJQCrossServiceEdges = `[ $s[] as $c
		| select($c.trace_id != null and $c.span_id != null and $c.parent_id != null)
		| $s[] as $p
		| select($p.trace_id != null and $p.span_id != null)
		| select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
		| select($p.trace_id == $t)
		| select($p.service != null and $c.service != null and $p.service != $c.service)
		| [$p.trace_id, $p.span_id, $c.span_id, $p.service, $c.service] ] | .[]`

	// reporting-to-audit.sql restated (same ON and service/kind
	// restrictions; projects the child's res service.instance.id and
	// attr app.correlation_id like res()/attr() in the SQL).
	port40MatrixJQReportingToAudit = `[ $s[] as $c
		| select($c.trace_id != null and $c.span_id != null and $c.parent_id != null)
		| $s[] as $p
		| select($p.trace_id != null and $p.span_id != null)
		| select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
		| select($p.trace_id == $t)
		| select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
		| select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
		| [$p.trace_id, $p.span_id, $c.span_id, $c.res["service.instance.id"], $c.attr["app.correlation_id"]] ] | .[]`

	// correlation-match.sql restated: the reporting-to-audit
	// enumeration plus the correlation equality filter on the child
	// (second ? bind, $k).
	port40MatrixJQCorrelationMatch = `[ $s[] as $c
		| select($c.trace_id != null and $c.span_id != null and $c.parent_id != null)
		| $s[] as $p
		| select($p.trace_id != null and $p.span_id != null)
		| select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
		| select($p.trace_id == $t)
		| select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
		| select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
		| select($c.attr["app.correlation_id"] == $k)
		| [$p.trace_id, $p.span_id, $c.span_id, $c.res["service.instance.id"], $c.attr["app.correlation_id"]] ] | .[]`

	// error-log-links.sql restated (unbound): every sev_num >= 17 log
	// joined to every span sharing both ids, log outer in capture order
	// (= the query's ORDER BY l.row_order), projecting
	// [trace_id, span_id, row_order, name, status]. $l = slurped raw
	// logs, $s = slurped raw spans; row_order is the log's 1-based line
	// number.
	port40MatrixJQErrorLogLinks = `[ $l | to_entries[] | .key as $i | .value as $log
		| select($log.sev_num != null and $log.sev_num >= 17)
		| select($log.trace_id != null and $log.span_id != null)
		| $s[] as $sp
		| select($sp.trace_id != null and $sp.span_id != null)
		| select($sp.trace_id == $log.trace_id and $sp.span_id == $log.span_id)
		| [$log.trace_id, $log.span_id, ($i + 1), $sp.name, $sp.status] ] | .[]`
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// port40MatrixExpect runs q on BOTH driver paths via portQueryBoth and
// compares the exact rows (order and multiplicity included) against
// the independent raw-derived expectation; len(want) is the pinned
// independent row count, so a wrong count fails loudly instead of
// comparing vacuous.
func port40MatrixExpect(t *testing.T, db *sql.DB, q string, want [][]any, args ...any) {
	t.Helper()
	rows := portQueryBoth(t, db, q, args...)
	if len(rows) != len(want) {
		t.Errorf("row count = %d, want the pinned independent count %d; rows = %v",
			len(rows), len(want), portNormRows(rows))
		return
	}
	if got := portNormRows(rows); !rowsEqual(got, want) {
		t.Errorf("rows = %v, want the independent raw-derived %v", got, want)
	}
}

// port40MatrixJQInt runs jq with the given complete argument vector
// and decodes the single integer output (counts and scalar pins).
func port40MatrixJQInt(t *testing.T, jq string, args ...string) int64 {
	t.Helper()
	v := port40CtrlJQValue(t, jq, args...)
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("jq %v: output is %T, want a number", args, v)
	}
	i, err := n.Int64()
	if err != nil {
		t.Fatalf("jq %v: %v", args, err)
	}
	return i
}

// port40MatrixRequireNoSignal proves a committed run has NO signal:
// manifest.json lists no such key AND the signal's data file is
// absent. The unsampled zero-span legs rest on this proof; no
// raw-file helper that requires the file to exist is called (spec
// section C: the run has no span signal at all).
func port40MatrixRequireNoSignal(t *testing.T, runDir, manifestKey, fileName string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode manifest.json: %v", err)
	}
	if _, ok := m[manifestKey]; ok {
		t.Errorf("manifest.json lists a %q signal; the zero-signal proof requires no such key", manifestKey)
	}
	if _, err := os.Stat(filepath.Join(runDir, fileName)); err == nil {
		t.Errorf("%s exists; the zero-signal proof requires the file to be absent", fileName)
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", fileName, err)
	}
}

// ---------------------------------------------------------------------------
// section A: openobserve-incident, healthy and recovery phases
// ---------------------------------------------------------------------------

// TestPort40MatrixIncidentHealthyRecovery proves the section A legs on
// the real openobserve-incident capture bound to the healthy and
// recovery phases derived from requests.ndjson, on both the direct and
// the prepared path: phase-logs-evidence.sql (4 rows on EACH phase,
// exact raw-derived rows), cross-service-edge.sql (the 1-row positive
// control on EACH phase), and the two inline zero-error shapes of
// check.sh (0 rows on EACH phase, raw counts proven zero). The outage
// phase (5 evidence rows, zero cross-service edge) and
// reporting-to-audit.sql / correlation-match.sql /
// instance-change-unbound.sql on these phases are wave-1 proof
// (TestPort40IncidentOutagePhase, TestPort40CorrelationAndInstance)
// and are not duplicated here.
func TestPort40MatrixIncidentHealthyRecovery(t *testing.T) {
	dir := port40RunDir(t, port40OOIncident)
	db := attrOpenDB(t, dir)
	bindings := port40PhaseBindings(t, dir)
	healthy := port40RequireBinding(t, bindings, "healthy",
		port40HealthyTrace, port40HealthySpan, port40HealthyCorr)
	outage := port40RequireBinding(t, bindings, "outage",
		port40OutageTrace, port40OutageSpan, port40OutageCorr)
	recovery := port40RequireBinding(t, bindings, "recovery",
		port40RecoveryTrace, port40RecoverySpan, port40RecoveryCorr)

	evQ := portReadSQL(t, "openobserve/phase-logs-evidence.sql")
	edgeQ := portReadSQL(t, "openobserve/cross-service-edge.sql")

	// Independent raw-derived expectations (zstd -dc logs.ndjson.zst |
	// jq ... input_line_number; re-derived live in the subtest below).
	wantHealthyEV := [][]any{
		{healthy.TraceID, "2e158acce1953e73", "8"},
		{healthy.TraceID, "2e158acce1953e73", "9"},
		{healthy.TraceID, "4ed53f3c01a87873", "17"},
		{healthy.TraceID, "4ed53f3c01a87873", "18"},
	}
	wantRecoveryEV := [][]any{
		{recovery.TraceID, "4b8ab69b1011be43", "22"},
		{recovery.TraceID, "4b8ab69b1011be43", "23"},
		{recovery.TraceID, "157185d03d386a9e", "33"},
		{recovery.TraceID, "157185d03d386a9e", "34"},
	}
	wantHealthyEdge := [][]any{{
		healthy.TraceID, port40HealthyParentSpan, port40HealthyChildSpan,
		"dotnet_demo-reporting-service", "dotnet_demo-audit-service",
	}}
	wantRecoveryEdge := [][]any{{
		recovery.TraceID, port40RecoveryParentSpan, port40RecoveryChildSpan,
		"dotnet_demo-reporting-service", "dotnet_demo-audit-service",
	}}

	// A.1: phase-logs-evidence.sql - 4 rows on EACH phase, both paths.
	port40MatrixExpect(t, db, evQ, wantHealthyEV, healthy.TraceID)
	port40MatrixExpect(t, db, evQ, wantRecoveryEV, recovery.TraceID)

	// A.2: cross-service-edge.sql positive control - 1 row on EACH
	// phase, both paths (the query can see edges at all).
	port40MatrixExpect(t, db, edgeQ, wantHealthyEdge, healthy.TraceID)
	port40MatrixExpect(t, db, edgeQ, wantRecoveryEdge, recovery.TraceID)

	// A.3/A.4: the inline zero-error shapes - 0 rows on EACH phase,
	// both paths. The raw counts are proven zero in the subtest; the
	// outage binds below prove the shapes themselves can see rows.
	port40MatrixExpect(t, db, port40MatrixSQLErrorLogs, nil, healthy.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLErrorLogs, nil, recovery.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLErrorSpans, nil, healthy.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLErrorSpans, nil, recovery.TraceID)

	// Non-vacuity controls on the SAME shapes, bound to the outage
	// trace (which HAS error rows; wave 1 pinned the same rows through
	// error-log-links.sql): the zero on healthy/recovery is the data,
	// not a broken query. Exact raw-derived rows, both paths.
	wantOutageErrorLogs := [][]any{
		{outage.TraceID, port40OutageBuildReportSpan, "20"},
		{outage.TraceID, outage.SpanID, "21"},
		{outage.TraceID, port40OutageAuditLinkSpan, "24"},
		{outage.TraceID, outage.SpanID, "25"},
	}
	port40MatrixExpect(t, db, port40MatrixSQLErrorLogs, wantOutageErrorLogs, outage.TraceID)
	wantOutageErrorSpans := [][]any{
		{outage.TraceID, port40OutageAuditLinkSpan, "ERROR"},
		{outage.TraceID, port40OutageBuildReportSpan, "ERROR"},
		{outage.TraceID, "58f9986bd234be1b", "ERROR"},
		{outage.TraceID, outage.SpanID, "ERROR"},
	}
	port40MatrixExpect(t, db, port40MatrixSQLErrorSpans, wantOutageErrorSpans, outage.TraceID)

	// Negative bind control: a valid but wrong trace (the baseline
	// run's healthy trace, absent from this run) returns zero on the
	// evidence and edge shapes, both paths.
	port40MatrixExpect(t, db, evQ, nil, port40BaselineTrace)
	port40MatrixExpect(t, db, edgeQ, nil, port40BaselineTrace)

	t.Run("independent-raw-recomputation", func(t *testing.T) {
		jq := portRequireJQ(t)
		zstd := portRequireZstd(t)
		logs := port40CtrlRaw(t, zstd, dir, "logs")
		spans := port40CtrlRaw(t, zstd, dir, "spans")

		// Signal totals: the oracle reads nonempty files (an empty or
		// wrong oracle cannot pass the count pins below vacuously).
		if n := port40MatrixJQInt(t, jq, "-s", "length", logs); n != 34 {
			t.Errorf("raw logs count = %d, want 34 (spec inventory)", n)
		}
		if n := port40MatrixJQInt(t, jq, "-s", "length", spans); n != 23 {
			t.Errorf("raw spans count = %d, want 23 (spec inventory)", n)
		}

		// A.1: the phase-logs populations, recomputed from raw rows.
		for _, tc := range []struct {
			phase string
			trace string
			want  [][]any
		}{
			{"healthy", healthy.TraceID, wantHealthyEV},
			{"recovery", recovery.TraceID, wantRecoveryEV},
		} {
			got := port40CtrlJQRows(t, jq, "-c", "--arg", "t", tc.trace, port40MatrixJQPhaseLogs, logs)
			if len(got) != 4 {
				t.Errorf("raw %s phase-logs count = %d, want the pinned 4", tc.phase, len(got))
				continue
			}
			if !rowsEqual(portNormRows(got), tc.want) {
				t.Errorf("raw %s phase-logs = %v, want the pinned %v", tc.phase, portNormRows(got), tc.want)
			}
			if rows := portNormRows(portQueryBoth(t, db, evQ, tc.trace)); !rowsEqual(rows, portNormRows(got)) {
				t.Errorf("driver %s phase-logs = %v, want the recomputed %v", tc.phase, rows, portNormRows(got))
			}
		}

		// A.2: the cross-service edges, recomputed from raw rows.
		for _, tc := range []struct {
			phase string
			trace string
			want  [][]any
		}{
			{"healthy", healthy.TraceID, wantHealthyEdge},
			{"recovery", recovery.TraceID, wantRecoveryEdge},
		} {
			got := port40CtrlJQRows(t, jq, "-n", "-c", "--arg", "t", tc.trace,
				"--slurpfile", "s", spans, port40MatrixJQCrossServiceEdges)
			if len(got) != 1 {
				t.Errorf("raw %s cross-service-edge count = %d, want the pinned 1", tc.phase, len(got))
				continue
			}
			if !rowsEqual(portNormRows(got), tc.want) {
				t.Errorf("raw %s cross-service-edge = %v, want the pinned %v", tc.phase, portNormRows(got), tc.want)
			}
			if rows := portNormRows(portQueryBoth(t, db, edgeQ, tc.trace)); !rowsEqual(rows, portNormRows(got)) {
				t.Errorf("driver %s cross-service-edge = %v, want the recomputed %v", tc.phase, rows, portNormRows(got))
			}
		}

		// A.3/A.4: the zero-error raw counts on healthy and recovery
		// (both must be zero), and the outage positive controls (the
		// same restatements must see the outage rows).
		for _, tc := range []struct {
			phase string
			trace string
		}{
			{"healthy", healthy.TraceID},
			{"recovery", recovery.TraceID},
		} {
			if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", tc.trace,
				`[.[] | select(.trace_id == $t and .sev_num != null and .sev_num >= 17)] | length`, logs); n != 0 {
				t.Errorf("raw %s error-log count = %d, want 0", tc.phase, n)
			}
			if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", tc.trace,
				`[.[] | select(.trace_id == $t and .status == "ERROR")] | length`, spans); n != 0 {
				t.Errorf("raw %s error-span count = %d, want 0", tc.phase, n)
			}
		}
		gotLogs := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outage.TraceID, port40MatrixJQErrorLogs, logs)
		if len(gotLogs) != 4 {
			t.Errorf("raw outage error-log count = %d, want the pinned 4", len(gotLogs))
		} else if !rowsEqual(portNormRows(gotLogs), wantOutageErrorLogs) {
			t.Errorf("raw outage error logs = %v, want the pinned %v", portNormRows(gotLogs), wantOutageErrorLogs)
		}
		gotSpans := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outage.TraceID, port40MatrixJQErrorSpans, spans)
		if len(gotSpans) != 4 {
			t.Errorf("raw outage error-span count = %d, want the pinned 4", len(gotSpans))
		} else if !rowsEqual(portNormRows(gotSpans), wantOutageErrorSpans) {
			t.Errorf("raw outage error spans = %v, want the pinned %v", portNormRows(gotSpans), wantOutageErrorSpans)
		}

		// Negative bind control, raw side: the baseline trace appears
		// nowhere in this run's raw rows.
		if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", port40BaselineTrace,
			`[.[] | select(.trace_id == $t)] | length`, logs); n != 0 {
			t.Errorf("raw logs on the baseline trace = %d, want 0 (wrong-trace control)", n)
		}
		if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", port40BaselineTrace,
			`[.[] | select(.trace_id == $t)] | length`, spans); n != 0 {
			t.Errorf("raw spans on the baseline trace = %d, want 0 (wrong-trace control)", n)
		}
	})
}

// ---------------------------------------------------------------------------
// section B: openobserve-baseline, healthy phase
// ---------------------------------------------------------------------------

// TestPort40MatrixBaselineHealthy proves the section B legs on the
// real openobserve-baseline capture bound to its single healthy phase
// from requests.ndjson, on both paths: phase-logs-evidence.sql (4
// rows), reporting-to-audit.sql (1 row with the real instance and
// correlation values), cross-service-edge.sql (1 positive-control
// row), correlation-match.sql (1 row with the baseline trace and
// correlation_id) and the error-log-links.sql diagnostic (0 rows, raw
// join count proven zero). The wave-2 CLI pins are the
// port40BaselineMatrixLines rows; the wave-1 root proof on this run is
// only the correlation-presence diagnostic
// (TestPort40PresenceDiagnostics), so these legs are new.
func TestPort40MatrixBaselineHealthy(t *testing.T) {
	dir := port40RunDir(t, port40OOBaseline)
	db := attrOpenDB(t, dir)
	bindings := port40PhaseBindings(t, dir)
	healthy := port40RequireBinding(t, bindings, "healthy",
		port40BaselineTrace, port40BaselineSpan1, port40BaselineCorr)

	evQ := portReadSQL(t, "openobserve/phase-logs-evidence.sql")
	r2aQ := portReadSQL(t, "openobserve/reporting-to-audit.sql")
	edgeQ := portReadSQL(t, "openobserve/cross-service-edge.sql")
	corrQ := portReadSQL(t, "openobserve/correlation-match.sql")
	linksQ := portReadSQL(t, "openobserve/error-log-links.sql")

	// Independent raw-derived expectations (re-derived live below).
	wantEV := [][]any{
		{healthy.TraceID, "fc5d1513b42fb527", "8"},
		{healthy.TraceID, "fc5d1513b42fb527", "9"},
		{healthy.TraceID, "d4b8205b065b4e40", "17"},
		{healthy.TraceID, "d4b8205b065b4e40", "18"},
	}
	wantEdge := [][]any{{
		healthy.TraceID, "3d2311718365a616", port40BaselineSpan2,
		"72136b2139b9-39", healthy.CorrelationID,
	}}
	wantCrossEdge := [][]any{{
		healthy.TraceID, "3d2311718365a616", port40BaselineSpan2,
		"dotnet_demo-reporting-service", "dotnet_demo-audit-service",
	}}

	// B.1: phase-logs-evidence.sql - 4 rows, both paths.
	port40MatrixExpect(t, db, evQ, wantEV, healthy.TraceID)
	// B.2: reporting-to-audit.sql - 1 row with the real
	// instance/correlation, both paths.
	port40MatrixExpect(t, db, r2aQ, wantEdge, healthy.TraceID)
	// B.3: cross-service-edge.sql - 1 positive-control row, both paths.
	port40MatrixExpect(t, db, edgeQ, wantCrossEdge, healthy.TraceID)
	// B.4: correlation-match.sql with the baseline trace and
	// correlation_id from requests.ndjson - 1 row, both paths.
	port40MatrixExpect(t, db, corrQ, wantEdge, healthy.TraceID, healthy.CorrelationID)
	// B.5: error-log-links.sql diagnostic - 0 rows, both paths (the
	// raw join count is proven zero in the subtest).
	port40MatrixExpect(t, db, linksQ, nil)

	// Negative bind controls: the correlation filter must bite (the
	// baseline trace bound with the INCIDENT healthy correlation
	// matches nothing), and a valid but wrong trace (the incident
	// healthy trace, absent from this run) returns zero, both paths.
	port40MatrixExpect(t, db, corrQ, nil, healthy.TraceID, port40HealthyCorr)
	port40MatrixExpect(t, db, evQ, nil, port40HealthyTrace)
	port40MatrixExpect(t, db, r2aQ, nil, port40HealthyTrace)

	t.Run("independent-raw-recomputation", func(t *testing.T) {
		jq := portRequireJQ(t)
		zstd := portRequireZstd(t)
		logs := port40CtrlRaw(t, zstd, dir, "logs")
		spans := port40CtrlRaw(t, zstd, dir, "spans")

		// Signal totals (spec inventory): the oracle reads nonempty
		// files.
		if n := port40MatrixJQInt(t, jq, "-s", "length", logs); n != 18 {
			t.Errorf("raw logs count = %d, want 18 (spec inventory)", n)
		}
		if n := port40MatrixJQInt(t, jq, "-s", "length", spans); n != 9 {
			t.Errorf("raw spans count = %d, want 9 (spec inventory)", n)
		}

		// B.1: the phase-logs population, recomputed from raw rows.
		gotEV := port40CtrlJQRows(t, jq, "-c", "--arg", "t", healthy.TraceID, port40MatrixJQPhaseLogs, logs)
		if len(gotEV) != 4 {
			t.Errorf("raw phase-logs count = %d, want the pinned 4", len(gotEV))
		} else if !rowsEqual(portNormRows(gotEV), wantEV) {
			t.Errorf("raw phase-logs = %v, want the pinned %v", portNormRows(gotEV), wantEV)
		}
		if rows := portNormRows(portQueryBoth(t, db, evQ, healthy.TraceID)); !rowsEqual(rows, portNormRows(gotEV)) {
			t.Errorf("driver phase-logs = %v, want the recomputed %v", rows, portNormRows(gotEV))
		}

		// B.2/B.4: the reporting-to-audit edge and the correlation
		// match, recomputed from raw rows (same enumeration; the
		// correlation filter selects the same single edge).
		gotR2A := port40CtrlJQRows(t, jq, "-n", "-c", "--arg", "t", healthy.TraceID,
			"--slurpfile", "s", spans, port40MatrixJQReportingToAudit)
		if len(gotR2A) != 1 {
			t.Errorf("raw reporting-to-audit count = %d, want the pinned 1", len(gotR2A))
		} else if !rowsEqual(portNormRows(gotR2A), wantEdge) {
			t.Errorf("raw reporting-to-audit = %v, want the pinned %v", portNormRows(gotR2A), wantEdge)
		}
		if rows := portNormRows(portQueryBoth(t, db, r2aQ, healthy.TraceID)); !rowsEqual(rows, portNormRows(gotR2A)) {
			t.Errorf("driver reporting-to-audit = %v, want the recomputed %v", rows, portNormRows(gotR2A))
		}
		gotCorr := port40CtrlJQRows(t, jq, "-n", "-c",
			"--arg", "t", healthy.TraceID, "--arg", "k", healthy.CorrelationID,
			"--slurpfile", "s", spans, port40MatrixJQCorrelationMatch)
		if len(gotCorr) != 1 {
			t.Errorf("raw correlation-match count = %d, want the pinned 1", len(gotCorr))
		} else if !rowsEqual(portNormRows(gotCorr), wantEdge) {
			t.Errorf("raw correlation-match = %v, want the pinned %v", portNormRows(gotCorr), wantEdge)
		}
		if rows := portNormRows(portQueryBoth(t, db, corrQ, healthy.TraceID, healthy.CorrelationID)); !rowsEqual(rows, portNormRows(gotCorr)) {
			t.Errorf("driver correlation-match = %v, want the recomputed %v", rows, portNormRows(gotCorr))
		}
		// The correlation filter bites on the raw rows too: the
		// baseline trace with the incident healthy correlation matches
		// nothing.
		if n := port40MatrixJQInt(t, jq, "-n",
			"--arg", "t", healthy.TraceID, "--arg", "k", port40HealthyCorr,
			"--slurpfile", "s", spans,
			`[ $s[] as $c | $s[] as $p
			  | select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
			  | select($p.trace_id == $t)
			  | select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
			  | select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
			  | select($c.attr["app.correlation_id"] == $k) ] | length`); n != 0 {
			t.Errorf("raw correlation-match with the wrong correlation = %d, want 0", n)
		}

		// B.3: the cross-service edge, recomputed from raw rows.
		gotCross := port40CtrlJQRows(t, jq, "-n", "-c", "--arg", "t", healthy.TraceID,
			"--slurpfile", "s", spans, port40MatrixJQCrossServiceEdges)
		if len(gotCross) != 1 {
			t.Errorf("raw cross-service-edge count = %d, want the pinned 1", len(gotCross))
		} else if !rowsEqual(portNormRows(gotCross), wantCrossEdge) {
			t.Errorf("raw cross-service-edge = %v, want the pinned %v", portNormRows(gotCross), wantCrossEdge)
		}
		if rows := portNormRows(portQueryBoth(t, db, edgeQ, healthy.TraceID)); !rowsEqual(rows, portNormRows(gotCross)) {
			t.Errorf("driver cross-service-edge = %v, want the recomputed %v", rows, portNormRows(gotCross))
		}

		// B.5: the error-log-links join is empty on the raw rows - and
		// the reason is pinned: the run has ZERO sev_num >= 17 logs at
		// all (so the zero is the data, not a broken join).
		if n := port40MatrixJQInt(t, jq, "-s",
			`[.[] | select(.sev_num != null and .sev_num >= 17)] | length`, logs); n != 0 {
			t.Errorf("raw sev_num >= 17 log count = %d, want 0 (the join must be empty)", n)
		}
		gotLinks := port40CtrlJQRows(t, jq, "-n", "-c",
			"--slurpfile", "l", logs, "--slurpfile", "s", spans, port40MatrixJQErrorLogLinks)
		if len(gotLinks) != 0 {
			t.Errorf("raw error-log-links count = %d, want 0", len(gotLinks))
		}
		if rows := portQueryBoth(t, db, linksQ); len(rows) != 0 {
			t.Errorf("driver error-log-links = %v, want the recomputed zero rows", portNormRows(rows))
		}

		// Negative bind control, raw side: the incident healthy trace
		// appears nowhere in this run's raw rows.
		if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", port40HealthyTrace,
			`[.[] | select(.trace_id == $t)] | length`, logs); n != 0 {
			t.Errorf("raw logs on the incident healthy trace = %d, want 0 (wrong-trace control)", n)
		}
		if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", port40HealthyTrace,
			`[.[] | select(.trace_id == $t)] | length`, spans); n != 0 {
			t.Errorf("raw spans on the incident healthy trace = %d, want 0 (wrong-trace control)", n)
		}
	})
}

// ---------------------------------------------------------------------------
// section C: openobserve-unsampled, all three phases
// ---------------------------------------------------------------------------

// TestPort40MatrixUnsampledPhases proves the section C legs on the
// real openobserve-unsampled capture bound to all three phases from
// requests.ndjson, on both paths: phase-logs-evidence.sql (exact
// raw-derived rows, healthy 4 / outage 5 / recovery 4), the inline
// phase span query (0 rows on EACH phase - absence proven from BOTH
// manifest.json, which lists no span key, and the missing
// spans.ndjson.zst; no raw-file helper that requires a spans file is
// called), the inline outage error-log query (exactly 4 raw-derived
// rows) and the C-5 span-trace query (0 rows) plus SELECT COUNT(*)
// FROM metrics = 133 on both paths so the metrics side of C-5 is
// explicit in the Go matrix. The CLI --require logs evidence semantics
// and the --require spans exit-2 rule are wave-2 proof
// (TestPort40HarnessFullCaptureUnsampled, TestPort40CLIUnsampledShapes)
// and are not duplicated here; --require spans is never used as a
// passing shape.
func TestPort40MatrixUnsampledPhases(t *testing.T) {
	dir := port40RunDir(t, port40OOUnsampled)
	db := attrOpenDB(t, dir)
	bindings := port40PhaseBindings(t, dir)
	healthy := port40RequireBinding(t, bindings, "healthy",
		port40MatrixUnsampledHealthyTrace, port40MatrixUnsampledHealthySpan, port40MatrixUnsampledHealthyCorr)
	outage := port40RequireBinding(t, bindings, "outage",
		port40MatrixUnsampledOutageTrace, port40MatrixUnsampledOutageSpan, port40MatrixUnsampledOutageCorr)
	recovery := port40RequireBinding(t, bindings, "recovery",
		port40MatrixUnsampledRecoveryTrace, port40MatrixUnsampledRecoverySpan, port40MatrixUnsampledRecoveryCorr)

	// The zero-span proof, before any query: the run has NO span
	// signal - manifest.json lists only log and metric, and
	// spans.ndjson.zst is absent (spec section C). An unlisted signal
	// reads as zero rows (decision D9), which is what the driver legs
	// below observe on both paths.
	port40MatrixRequireNoSignal(t, dir, "span", "spans.ndjson.zst")

	evQ := portReadSQL(t, "openobserve/phase-logs-evidence.sql")

	// Independent raw-derived expectations (re-derived live below).
	wantHealthyEV := [][]any{
		{healthy.TraceID, "a4d387c558b827c4", "8"},
		{healthy.TraceID, "a4d387c558b827c4", "9"},
		{healthy.TraceID, healthy.SpanID, "17"},
		{healthy.TraceID, healthy.SpanID, "18"},
	}
	wantOutageEV := [][]any{
		{outage.TraceID, outage.SpanID, "19"},
		{outage.TraceID, outage.SpanID, "20"},
		{outage.TraceID, outage.SpanID, "21"},
		{outage.TraceID, outage.SpanID, "24"},
		{outage.TraceID, outage.SpanID, "25"},
	}
	wantRecoveryEV := [][]any{
		{recovery.TraceID, recovery.SpanID, "22"},
		{recovery.TraceID, recovery.SpanID, "23"},
		{recovery.TraceID, "8e805695ab5a63de", "33"},
		{recovery.TraceID, "8e805695ab5a63de", "34"},
	}
	wantOutageErrorLogs := [][]any{
		{outage.TraceID, outage.SpanID, "20"},
		{outage.TraceID, outage.SpanID, "21"},
		{outage.TraceID, outage.SpanID, "24"},
		{outage.TraceID, outage.SpanID, "25"},
	}

	// C.1: phase-logs-evidence.sql - exact raw-derived rows, counts
	// healthy 4 / outage 5 / recovery 4, both paths.
	port40MatrixExpect(t, db, evQ, wantHealthyEV, healthy.TraceID)
	port40MatrixExpect(t, db, evQ, wantOutageEV, outage.TraceID)
	port40MatrixExpect(t, db, evQ, wantRecoveryEV, recovery.TraceID)

	// C.2: the inline phase span query - 0 rows on EACH phase, both
	// paths (the run has no span signal; proven above).
	port40MatrixExpect(t, db, port40MatrixSQLPhaseSpans, nil, healthy.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLPhaseSpans, nil, outage.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLPhaseSpans, nil, recovery.TraceID)

	// C.3: the inline outage error-log query - exactly the 4
	// raw-derived rows on outage, both paths. The same shape bound to
	// the healthy and recovery traces returns zero (negative bind
	// controls; raw counts proven zero in the subtest), so the outage
	// 4 is the data, not a broken query.
	port40MatrixExpect(t, db, port40MatrixSQLErrorLogs, wantOutageErrorLogs, outage.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLErrorLogs, nil, healthy.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLErrorLogs, nil, recovery.TraceID)

	// C.4: the C-5 span-trace query on outage - 0 rows, both paths -
	// plus SELECT COUNT(*) FROM metrics = 133 on both paths, so the
	// metrics side of C-5 (logs AND metrics flow, spans still zero) is
	// explicit in the Go matrix. 133 is the independent raw count
	// (zstd -dc metrics.ndjson.zst | jq -s length; spec section C).
	port40MatrixExpect(t, db, port40MatrixSQLPhaseSpansTrace, nil, outage.TraceID)
	port40MatrixExpect(t, db, port40MatrixSQLMetricsCount, [][]any{{"133"}})

	t.Run("independent-raw-recomputation", func(t *testing.T) {
		jq := portRequireJQ(t)
		zstd := portRequireZstd(t)
		logs := port40CtrlRaw(t, zstd, dir, "logs")
		metrics := port40CtrlRaw(t, zstd, dir, "metrics")
		// NOTE: no port40CtrlRaw(t, zstd, dir, "spans") call here -
		// that helper requires the file to exist and this run has no
		// spans file; the absence proof is port40MatrixRequireNoSignal
		// above (manifest.json key + file absence).

		// Signal totals (spec inventory): logs 34, metrics 133; the
		// span signal is absent (proven above), not zero-length.
		if n := port40MatrixJQInt(t, jq, "-s", "length", logs); n != 34 {
			t.Errorf("raw logs count = %d, want 34 (spec inventory)", n)
		}
		if n := port40MatrixJQInt(t, jq, "-s", "length", metrics); n != 133 {
			t.Errorf("raw metrics count = %d, want 133 (spec inventory)", n)
		}

		// C.1: the per-phase phase-logs populations, recomputed from
		// raw rows, with the pinned counts 4 / 5 / 4.
		for _, tc := range []struct {
			phase string
			trace string
			want  [][]any
			count int
		}{
			{"healthy", healthy.TraceID, wantHealthyEV, 4},
			{"outage", outage.TraceID, wantOutageEV, 5},
			{"recovery", recovery.TraceID, wantRecoveryEV, 4},
		} {
			got := port40CtrlJQRows(t, jq, "-c", "--arg", "t", tc.trace, port40MatrixJQPhaseLogs, logs)
			if len(got) != tc.count {
				t.Errorf("raw %s phase-logs count = %d, want the pinned %d", tc.phase, len(got), tc.count)
				continue
			}
			if !rowsEqual(portNormRows(got), tc.want) {
				t.Errorf("raw %s phase-logs = %v, want the pinned %v", tc.phase, portNormRows(got), tc.want)
			}
			if rows := portNormRows(portQueryBoth(t, db, evQ, tc.trace)); !rowsEqual(rows, portNormRows(got)) {
				t.Errorf("driver %s phase-logs = %v, want the recomputed %v", tc.phase, rows, portNormRows(got))
			}
		}

		// C.3: the outage error logs, recomputed from raw rows (4),
		// and the zero raw counts on the healthy and recovery traces.
		gotErr := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outage.TraceID, port40MatrixJQErrorLogs, logs)
		if len(gotErr) != 4 {
			t.Errorf("raw outage error-log count = %d, want the pinned 4", len(gotErr))
		} else if !rowsEqual(portNormRows(gotErr), wantOutageErrorLogs) {
			t.Errorf("raw outage error logs = %v, want the pinned %v", portNormRows(gotErr), wantOutageErrorLogs)
		}
		if rows := portNormRows(portQueryBoth(t, db, port40MatrixSQLErrorLogs, outage.TraceID)); !rowsEqual(rows, portNormRows(gotErr)) {
			t.Errorf("driver outage error logs = %v, want the recomputed %v", rows, portNormRows(gotErr))
		}
		for _, tc := range []struct {
			phase string
			trace string
		}{
			{"healthy", healthy.TraceID},
			{"recovery", recovery.TraceID},
		} {
			if n := port40MatrixJQInt(t, jq, "-s", "--arg", "t", tc.trace,
				`[.[] | select(.trace_id == $t and .sev_num != null and .sev_num >= 17)] | length`, logs); n != 0 {
				t.Errorf("raw %s error-log count = %d, want 0 (negative bind control)", tc.phase, n)
			}
		}

		// C.4: the metrics side of C-5 - the driver COUNT(*) must equal
		// the independent raw count on both paths.
		rawMetrics := port40MatrixJQInt(t, jq, "-s", "length", metrics)
		if rawMetrics != 133 {
			t.Fatalf("raw metrics count = %d, want the pinned 133", rawMetrics)
		}
		if rows := portNormRows(portQueryBoth(t, db, port40MatrixSQLMetricsCount)); !rowsEqual(rows, [][]any{{"133"}}) {
			t.Errorf("driver COUNT(*) FROM metrics = %v, want [[133]] (the raw count)", rows)
		}
	})
}
