package dtelsql

// Review 5 (review-codex-5.txt) R5: exact fixture counts rejected
// valid variations in fresh runs. The approved contract keeps the
// frozen direct/prepared and fixture tests at their exact
// row-count/value pins, while the SUPPLIED full-capture runs become
// portable under the upstream existential/scoped predicates:
//
//   - PetClinic linked-crash-log is an existential nonempty witness
//     (the intact capture observes rows=2; one witness removed must
//     PASS with rows=1, zero witnesses must exit 1),
//   - the unsampled outage error logs are an existential nonempty
//     witness (the intact capture observes rows=4; duplicated error
//     logs must PASS with rows=8, zero witnesses with the phase logs
//     remaining must exit 1),
//   - the incident instance comparison filters the unbound query rows
//     to the healthy and recovery request traces BEFORE validating the
//     compared cells and BEFORE counting candidates, and requires
//     exactly one unambiguous candidate edge per requested phase.
//     Scope discipline (doc/18 ISSUE 58): the unbound query's
//     run_query_diag row count is an UNSCOPED observation over every
//     edge in the run (rows=3 with one unrelated edge) and stays
//     unchanged; unrelated edges neither fail the SCOPED comparison
//     verdict nor appear in the comparison-failure diagnostics (zero
//     candidates, multiple candidates within one phase, equal
//     instances and correlation mismatches are clear mismatches,
//     exit 1).
//
// Every real-evidence control starts from a committed full capture,
// then uses dtel slice | jq mutate | dtel write into a fresh PRIVATE
// VALID store (requests.ndjson copied beside the import where the
// harness needs it). Committed captures and fixture-src generators are
// never edited. Every expected post-mutation value is recomputed
// INDEPENDENTLY from the mutated run's raw zstd rows with jq (never
// from driver output) and cross-checked through both driver paths
// where the shape is pinned. The jq unit cases run the exact
// production predicate (testdata/ci-parity/oracle/
// instance-change-compare.jq) outside the harness.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// review5R5UnrelatedTrace is the unrelated 32-character trace of the
// review's incident variation (32 '2' characters).
const review5R5UnrelatedTrace = "22222222222222222222222222222222"

// ---------------------------------------------------------------------------
// independent raw recomputations (zstd -dc + jq; they share no code
// with the driver and restate the SQL predicates over the raw rows)
// ---------------------------------------------------------------------------

// review5R5RawLinkedCrashRows restates petclinic/linked-crash-log.sql
// over the run's raw rows: the /oups SERVER spans (left, capture
// order) joined to the petclinic logs with sev_num >= 17 (right,
// capture order), projecting [trace_id, span_id, row_order] where
// row_order is the log's 1-based line number in logs.ndjson. Join keys
// are NULL-guarded on both sides (card 37 review ISSUE 18b).
func review5R5RawLinkedCrashRows(t *testing.T, run string) [][]any {
	t.Helper()
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	spans := port40CtrlRaw(t, zstd, run, "spans")
	logs := port40CtrlRaw(t, zstd, run, "logs")
	const filter = `[ $s[] | select(.service == "petclinic" and .kind == "SERVER"
		and .trace_id != null and .span_id != null
		and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups")
		| {trace_id, span_id} ] as $oups
		| [ $oups[] as $sp
		    | $l | to_entries[] | .key as $i | .value as $log
		    | select($log.trace_id != null and $log.span_id != null)
		    | select($log.trace_id == $sp.trace_id and $log.span_id == $sp.span_id)
		    | select($log.service == "petclinic")
		    | select($log.sev_num != null and $log.sev_num >= 17)
		    | [$sp.trace_id, $sp.span_id, ($i + 1)]
		  ] | .[]`
	return port40CtrlJQRows(t, jq, "-n", "-c",
		"--slurpfile", "s", spans, "--slurpfile", "l", logs, filter)
}

// review5R5RawEdges restates the UNBOUND instance-change-unbound.sql
// over the run's raw spans: every reporting CLIENT -> audit SERVER
// edge in the run (child outer in capture order, parent inner - the
// driver's join iteration order), projecting [trace_id, parent
// span_id, child span_id, service.instance.id, correlation_id]. Join
// keys are NULL-guarded on both sides.
func review5R5RawEdges(t *testing.T, run string) [][]any {
	t.Helper()
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	spans := port40CtrlRaw(t, zstd, run, "spans")
	const filter = `[ $s[] as $c
		| select($c.trace_id != null and $c.span_id != null and $c.parent_id != null)
		| $s[] as $p
		| select($p.trace_id != null and $p.span_id != null)
		| select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
		| select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
		| select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
		| [$p.trace_id, $p.span_id, $c.span_id, $c.res["service.instance.id"], $c.attr["app.correlation_id"]]
	  ] | .[]`
	return port40CtrlJQRows(t, jq, "-n", "-c", "--slurpfile", "s", spans, filter)
}

// ---------------------------------------------------------------------------
// raw-level mutation proofs for the additive/drop controls on runs
// where port40CtrlVerifyMutation cannot be used (the unsampled run has
// no span signal at all, and the additive mutations are neither
// "modify" nor "drop" in its walk)
// ---------------------------------------------------------------------------

// review5R5ProveRawDelta proves one signal of a re-imported run differs
// from the original run by EXACTLY the intended rows at the raw level,
// and that every other signal file is identical. kind "drop": the
// mutated signal is the original minus exactly want lines (each
// matching target). kind "add": the mutated signal is the original
// plus exactly want added lines (each matching target), the original
// lines preserved in order (the drop walk with swapped operands).
func review5R5ProveRawDelta(t *testing.T, jq, zstd, origRun, mutRun, signal, kind string, want int, target string) {
	t.Helper()
	oRaw := port40CtrlRaw(t, zstd, origRun, signal)
	mRaw := port40CtrlRaw(t, zstd, mutRun, signal)
	var changes []port40CtrlChange
	switch kind {
	case "drop":
		changes = port40CtrlDiff(t, jq, oRaw, mRaw, "drop", want)
	case "add":
		changes = port40CtrlDiff(t, jq, mRaw, oRaw, "drop", want)
	default:
		t.Fatalf("unknown delta kind %q", kind)
	}
	for _, ch := range changes {
		if !port40CtrlLineMatches(t, jq, target, ch.orig) {
			t.Errorf("raw %s %s line does not match the intended target: %s", signal, kind, ch.orig)
		}
	}
	// Every other signal file of the original run is identical in the
	// re-imported run (canonical content and order).
	entries, err := os.ReadDir(origRun)
	if err != nil {
		t.Fatalf("read original run dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".ndjson.zst") || name == signal+".ndjson.zst" {
			continue
		}
		other := strings.TrimSuffix(name, ".ndjson.zst")
		o := port40CtrlRaw(t, zstd, origRun, other)
		m := port40CtrlRaw(t, zstd, mutRun, other)
		port40CtrlDiff(t, jq, o, m, "modify", 0)
	}
}

// ---------------------------------------------------------------------------
// harness runners
// ---------------------------------------------------------------------------

// review5R5RunPetClinicHarness runs check.sh --full-capture-petclinic
// on a private re-imported PetClinic run.
func review5R5RunPetClinicHarness(t *testing.T, run string) (int, string, string) {
	t.Helper()
	return port40RunCheckSh(t, "", []string{"DTEL_SQL=" + port40HarnessBinary(t)},
		"--full-capture-petclinic", run)
}

// ---------------------------------------------------------------------------
// PetClinic linked-crash-log: existential witness on supplied runs
// ---------------------------------------------------------------------------

// TestReview5R5PetClinicLinkedCrashLogHarnessControls drives the real
// check.sh --full-capture-petclinic entry point on fresh private
// re-imports of petclinic-selected. Removing ONE of the two linked
// error witnesses (two crashes remain, one still has its linked error
// log) must PASS with rows=1 - the review's NC-4 variation that the
// old exact 2-row pin rejected. Removing BOTH witnesses must exit 1.
// The too-few-crashes/wrong-crash-status zero-row semantics are
// observed unchanged on both mutated runs.
func TestReview5R5PetClinicLinkedCrashLogHarnessControls(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	src := port40RunDir(t, port40PCRun)
	linkedQ := portReadSQL(t, "petclinic/linked-crash-log.sql")

	// Non-vacuity proof of the independent raw oracle on the INTACT
	// capture: exactly the two pinned witnesses, cross-checked through
	// both driver paths.
	intactRows := review5R5RawLinkedCrashRows(t, src)
	wantIntact := [][]any{
		{port40OupsTrace1, port40OupsSpan1, json.Number("102")},
		{port40OupsTrace2, port40OupsSpan2, json.Number("115")},
	}
	if got := portNormRows(intactRows); !rowsEqual(got, portNormRows(wantIntact)) {
		t.Fatalf("intact raw linked-crash-log = %v, want the pinned %v", got, wantIntact)
	}
	intactDB := attrOpenDB(t, src)
	if got := portNormRows(portQueryBoth(t, intactDB, linkedQ)); !rowsEqual(got, portNormRows(intactRows)) {
		t.Fatalf("intact driver linked-crash-log = %v, want the raw %v", got, portNormRows(intactRows))
	}

	t.Run("one-witness-removed-passes", func(t *testing.T) {
		// Drop the severity-17 log on span 4db25bdbfdf6b823 (crash
		// span 1); crash span 2 keeps its linked error log.
		const filter = `if .signal == "log" and .service == "petclinic"
			and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
			and .span_id == "4db25bdbfdf6b823"
			and .sev_num != null and .sev_num >= 17
			then empty else . end`
		const target = `.signal == "log" and .service == "petclinic"
			and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
			and .span_id == "4db25bdbfdf6b823" and .sev_num != null and .sev_num >= 17`
		mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src, filter, "drop", 1, target, "", "", []string{"logs"})

		// Independent raw expectation: exactly ONE surviving witness
		// (crash span 2's log; its row_order is recomputed from the
		// mutated run's raw logs, not assumed).
		mutRows := review5R5RawLinkedCrashRows(t, mutDir)
		if len(mutRows) != 1 {
			t.Fatalf("mutated raw linked-crash-log = %d rows, want exactly 1: %v", len(mutRows), portNormRows(mutRows))
		}
		if mutRows[0][0] != port40OupsTrace2 || mutRows[0][1] != port40OupsSpan2 {
			t.Fatalf("surviving raw witness = %v, want crash span 2's witness", portNormRows(mutRows)[0])
		}
		mutDB := attrOpenDB(t, mutDir)
		if got := portNormRows(portQueryBoth(t, mutDB, linkedQ)); !rowsEqual(got, portNormRows(mutRows)) {
			t.Errorf("mutated driver linked-crash-log = %v, want the raw %v", got, portNormRows(mutRows))
		}

		// The harness must PASS: the existential witness holds with
		// rows=1, and the two zero-row crash checks are unchanged.
		code, stdout, stderr := review5R5RunPetClinicHarness(t, mutDir)
		if code != 0 {
			t.Fatalf("one-witness-removed harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       petclinic/too-few-crashes rows=0",
			"ok       petclinic/wrong-crash-status rows=0",
			"ok       petclinic/linked-crash-log rows=1",
			"== summary: 18 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
	})

	t.Run("zero-witnesses-mismatch", func(t *testing.T) {
		// Falsify BOTH linked error witnesses.
		const filter = `if .signal == "log" and .service == "petclinic"
			and .sev_num != null and .sev_num >= 17
			and ((.trace_id == "8c25cd6ae2d740fa156d5a920c6cf297" and .span_id == "4db25bdbfdf6b823")
			     or (.trace_id == "1536c79d599c3644b9f29f356807b174" and .span_id == "08478cf7421b46e8"))
			then empty else . end`
		const target = `.signal == "log" and .service == "petclinic"
			and .sev_num != null and .sev_num >= 17
			and ((.trace_id == "8c25cd6ae2d740fa156d5a920c6cf297" and .span_id == "4db25bdbfdf6b823")
			     or (.trace_id == "1536c79d599c3644b9f29f356807b174" and .span_id == "08478cf7421b46e8"))`
		mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src, filter, "drop", 2, target, "", "", []string{"logs"})

		if mutRows := review5R5RawLinkedCrashRows(t, mutDir); len(mutRows) != 0 {
			t.Fatalf("mutated raw linked-crash-log = %v, want ZERO rows", portNormRows(mutRows))
		}

		code, stdout, stderr := review5R5RunPetClinicHarness(t, mutDir)
		if code != 1 {
			t.Fatalf("zero-witnesses harness: exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       petclinic/too-few-crashes rows=0",
			"ok       petclinic/wrong-crash-status rows=0",
			"MISMATCH petclinic/linked-crash-log",
			"== summary: 17 ok, 1 mismatch, 0 error ==",
			"final: MISMATCH (exit 1)")
	})
}

// ---------------------------------------------------------------------------
// unsampled outage error logs: existential witness on supplied runs
// ---------------------------------------------------------------------------

// TestReview5R5UnsampledErrorLogsHarnessControls drives the real
// check.sh --full-capture DIR --mode unsampled entry point on fresh
// private re-imports of openobserve-unsampled (which has NO span
// signal, so the raw proofs walk only the logs and metrics files).
// Duplicating each error log must PASS with rows=8 (the review's
// variation that the old exact 4-row pin rejected); removing all
// outage error witnesses while the phase logs remain must exit 1 with
// the phase evidence still passing. The unsampled span absence, the
// required-signal shapes and C-5 are observed unchanged.
func TestReview5R5UnsampledErrorLogsHarnessControls(t *testing.T) {
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	src := port40RunDir(t, port40OOUnsampled)
	outage := port40MatrixUnsampledOutageTrace
	errLogQ := port40MatrixSQLErrorLogs

	// Non-vacuity proof of the independent raw oracle on the INTACT
	// capture: exactly the four pinned outage error logs, cross-checked
	// through both driver paths.
	intactErr := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outage, port40MatrixJQErrorLogs,
		port40CtrlRaw(t, zstd, src, "logs"))
	if len(intactErr) != 4 {
		t.Fatalf("intact raw outage error logs = %d rows, want the pinned 4", len(intactErr))
	}
	intactDB := attrOpenDB(t, src)
	if got := portNormRows(portQueryBoth(t, intactDB, errLogQ, outage)); !rowsEqual(got, portNormRows(intactErr)) {
		t.Fatalf("intact driver outage error logs = %v, want the raw %v", got, portNormRows(intactErr))
	}

	t.Run("duplicated-errors-pass", func(t *testing.T) {
		// Duplicate each error log (jq's (.,.) on the sev_num >= 17
		// log rows) - the review's variation.
		const filter = `if .signal == "log" and .sev_num != null and .sev_num >= 17 then ., . else . end`
		mutDir := review5RootReimport(t, src, filter)
		const addedTarget = `.signal == "log" and .sev_num != null and .sev_num >= 17`
		review5R5ProveRawDelta(t, jq, zstd, src, mutDir, "logs", "add", 4, addedTarget)

		// Independent raw expectation: EIGHT error logs on the outage
		// trace (each of the four duplicated), cross-checked through
		// both driver paths.
		mutErr := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outage, port40MatrixJQErrorLogs,
			port40CtrlRaw(t, zstd, mutDir, "logs"))
		if len(mutErr) != 8 {
			t.Fatalf("mutated raw outage error logs = %d rows, want exactly 8: %v", len(mutErr), portNormRows(mutErr))
		}
		mutDB := attrOpenDB(t, mutDir)
		if got := portNormRows(portQueryBoth(t, mutDB, errLogQ, outage)); !rowsEqual(got, portNormRows(mutErr)) {
			t.Errorf("mutated driver outage error logs = %v, want the raw %v", got, portNormRows(mutErr))
		}
		// The outage phase logs grow 5 -> 9 (the four error logs are
		// phase logs too); the phase evidence stays nonempty.
		if n := review5RootRawSignalCount(t, mutDir, "logs", outage, "true"); n != 9 {
			t.Fatalf("mutated raw outage phase logs = %d, want 9", n)
		}

		code, stdout, stderr := review5RootHarness(t, mutDir, "unsampled")
		if code != 0 {
			t.Fatalf("duplicated-errors harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       phase-evidence/outage rows=9",
			"ok       outage/error-logs rows=8",
			"ok       outage/spans-empty-both-signals rows=0",
			"== summary: 13 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
		// C-1 discipline unchanged: no --require spans in the passing
		// path.
		if strings.Contains(stdout, "--require spans") {
			t.Errorf("unsampled passing path mentions --require spans; got:\n%s", stdout)
		}
	})

	t.Run("zero-error-witnesses-mismatch", func(t *testing.T) {
		// Remove ALL outage error witnesses; the non-error phase log
		// remains, so the phase evidence still passes.
		const filter = `if .signal == "log" and .trace_id == "2213c467ca57eefd8e3cd72099763df5"
			and .sev_num != null and .sev_num >= 17 then empty else . end`
		mutDir := review5RootReimport(t, src, filter)
		const droppedTarget = `.signal == "log" and .trace_id == "2213c467ca57eefd8e3cd72099763df5"
			and .sev_num != null and .sev_num >= 17`
		review5R5ProveRawDelta(t, jq, zstd, src, mutDir, "logs", "drop", 4, droppedTarget)

		// Independent raw expectation: zero error logs on the outage
		// trace, exactly one phase log remaining.
		if n := review5RootRawSignalCount(t, mutDir, "logs", outage, ".sev_num != null and .sev_num >= 17"); n != 0 {
			t.Fatalf("mutated raw outage error logs = %d, want 0", n)
		}
		if n := review5RootRawSignalCount(t, mutDir, "logs", outage, "true"); n != 1 {
			t.Fatalf("mutated raw outage phase logs = %d, want 1 (the phase logs remain)", n)
		}

		code, stdout, stderr := review5RootHarness(t, mutDir, "unsampled")
		if code != 1 {
			t.Fatalf("zero-error-witnesses harness: exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       phase-evidence/outage rows=1",
			"MISMATCH outage/error-logs",
			"ok       outage/spans-empty-both-signals rows=0",
			"== summary: 12 ok, 1 mismatch, 0 error ==",
			"final: MISMATCH (exit 1)")
	})
}

// ---------------------------------------------------------------------------
// incident instance comparison: scoped to the requested phase traces
// ---------------------------------------------------------------------------

// TestReview5R5IncidentInstanceChangeHarnessControls drives the real
// check.sh --full-capture DIR --mode incident entry point on fresh
// private re-imports of openobserve-incident:
//   - unrelated-edge-copy-passes: the healthy edge pair copied into
//     the unrelated 32-character trace (originals remain) must PASS -
//     the review's variation that the old exactly-2-edges pin
//     rejected; the UNSCOPED unbound-query observation sees 3 edges
//     (the run_query_diag rows=3 line, unrelated edge included, left
//     unchanged per doc/18 ISSUE 58), while the SCOPED comparison
//     verdict and its failure diagnostics see only the two requested
//     ones,
//   - unchanged-instance-mismatch: equal audit instance values are a
//     clear mismatch (exit 1),
//   - multiple-candidates-within-phase-mismatch: a second candidate
//     edge on the healthy phase trace is a clear mismatch with the
//     explicit ambiguity diagnostic (exit 1),
//   - zero-candidates-mismatch: no candidate edge on the recovery
//     phase trace is a clear mismatch (exit 1), not a false pass.
func TestReview5R5IncidentInstanceChangeHarnessControls(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	src := port40RunDir(t, port40OOIncident)
	unboundQ := portReadSQL(t, "openobserve/instance-change-unbound.sql")

	// The two requested edges, pinned from the intact capture.
	wantHealthyEdge := []any{port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan, port40AuditInstHealthy, port40HealthyCorr}
	wantRecoveryEdge := []any{port40RecoveryTrace, port40RecoveryParentSpan, port40RecoveryChildSpan, port40AuditInstRecovery, port40RecoveryCorr}

	// Non-vacuity proof of the independent raw oracle on the INTACT
	// capture: exactly the two pinned edges, cross-checked through
	// both driver paths.
	intactEdges := review5R5RawEdges(t, src)
	if len(intactEdges) != 2 {
		t.Fatalf("intact raw edges = %d, want the pinned 2: %v", len(intactEdges), portNormRows(intactEdges))
	}
	if got := portNormRows(intactEdges); !rowsEqual(got, portNormRows([][]any{wantHealthyEdge, wantRecoveryEdge})) {
		t.Fatalf("intact raw edges = %v, want the pinned %v", got, portNormRows([][]any{wantHealthyEdge, wantRecoveryEdge}))
	}
	intactDB := attrOpenDB(t, src)
	if got := portNormRows(portQueryBoth(t, intactDB, unboundQ)); !rowsEqual(got, portNormRows(intactEdges)) {
		t.Fatalf("intact driver unbound edges = %v, want the raw %v", got, portNormRows(intactEdges))
	}

	// requestedEdges filters a raw edge recomputation to the two
	// requested phase traces - the same scoping the production
	// comparison applies.
	requestedEdges := func(edges [][]any) [][]any {
		var out [][]any
		for _, e := range edges {
			if e[0] == port40HealthyTrace || e[0] == port40RecoveryTrace {
				out = append(out, e)
			}
		}
		return out
	}

	t.Run("unrelated-edge-copy-passes", func(t *testing.T) {
		// Copy the healthy edge pair (parent 29222b37b6136cb1, child
		// 2833756a198e2936) into the unrelated 32-character trace;
		// the originals remain.
		const filter = `if .signal == "span" and .trace_id == "cda8be8a5e9227e20fc91e5632d04ff2"
			and (.span_id == "29222b37b6136cb1" or .span_id == "2833756a198e2936")
			then ., (.trace_id = "22222222222222222222222222222222") else . end`
		mutDir := review5RootReimport(t, src, filter)
		const addedTarget = `.signal == "span" and .trace_id == "22222222222222222222222222222222"
			and (.span_id == "29222b37b6136cb1" or .span_id == "2833756a198e2936")`
		review5R5ProveRawDelta(t, jq, zstd, src, mutDir, "spans", "add", 2, addedTarget)

		// Independent raw expectation: the unbound enumeration now
		// returns THREE edges, but only the two requested ones are
		// compared - exactly the original healthy and recovery edges
		// with differing instances. The harness's run_query_diag
		// rows=3 line below is the UNSCOPED query observation (the
		// global count, unrelated edge included; doc/18 ISSUE 58);
		// the SCOPED comparison verdict ignores the unrelated edge.
		mutEdges := review5R5RawEdges(t, mutDir)
		if len(mutEdges) != 3 {
			t.Fatalf("mutated raw edges = %d, want 3 (two originals + one unrelated copy): %v", len(mutEdges), portNormRows(mutEdges))
		}
		mutDB := attrOpenDB(t, mutDir)
		if got := portNormRows(portQueryBoth(t, mutDB, unboundQ)); !rowsEqual(got, portNormRows(mutEdges)) {
			t.Errorf("mutated driver unbound edges = %v, want the raw %v", got, portNormRows(mutEdges))
		}
		req := requestedEdges(mutEdges)
		if got := portNormRows(req); !rowsEqual(got, portNormRows([][]any{wantHealthyEdge, wantRecoveryEdge})) {
			t.Fatalf("requested-trace raw edges = %v, want only the two original edges %v", got, portNormRows([][]any{wantHealthyEdge, wantRecoveryEdge}))
		}
		if req[0][3] == req[1][3] {
			t.Fatalf("requested raw instance values are equal (%v); the comparison needs a change", req[0][3])
		}

		code, stdout, stderr := review5RootHarness(t, mutDir, "incident")
		if code != 0 {
			t.Fatalf("unrelated-edge-copy harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"diag     recovery/instance-change(query) rows=3",
			"ok       recovery/instance-change rows=audit-instance-changed=true",
			"== summary: 29 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
	})

	t.Run("unchanged-instance-mismatch", func(t *testing.T) {
		// Change the HEALTHY audit instance to the recovery value
		// (the opposite direction of the card-40 NC-2 control), so
		// the two compared instance values become equal.
		const filter = `if .signal == "span" and .span_id == "2833756a198e2936"
			then .res = (.res | ."service.instance.id" = "8accb7dbf099-133") else . end`
		const target = `.signal == "span" and .span_id == "2833756a198e2936"
			and .trace_id == "cda8be8a5e9227e20fc91e5632d04ff2"
			and .res["service.instance.id"] == "8accb7dbf099-38"`
		const after = `.signal == "span" and .span_id == "2833756a198e2936"
			and .res["service.instance.id"] == "8accb7dbf099-133"`
		const transform = `$m[0] == ($o[0] | .res["service.instance.id"] = "8accb7dbf099-133")`
		mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src, filter, "modify", 1, target, after, transform, []string{"spans"})
		// dtel write carries no side files; the harness reads
		// requests.ndjson directly, so copy it beside the re-import.
		review5RootCopyRequests(t, src, mutDir)

		// Independent raw expectation: two edges, EQUAL instance
		// values.
		mutEdges := review5R5RawEdges(t, mutDir)
		if len(mutEdges) != 2 {
			t.Fatalf("mutated raw edges = %d, want 2", len(mutEdges))
		}
		if mutEdges[0][3] != port40AuditInstRecovery || mutEdges[1][3] != port40AuditInstRecovery {
			t.Fatalf("mutated raw instance values = %v and %v, want both %s",
				mutEdges[0][3], mutEdges[1][3], port40AuditInstRecovery)
		}

		code, stdout, stderr := review5RootHarness(t, mutDir, "incident")
		if code != 1 {
			t.Fatalf("unchanged-instance harness: exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"MISMATCH recovery/instance-change",
			"the two audit instance values are equal (no instance change)",
			"== summary: 28 ok, 1 mismatch, 0 error ==",
			"final: MISMATCH (exit 1)")
	})

	t.Run("multiple-candidates-within-phase-mismatch", func(t *testing.T) {
		// Copy the healthy edge pair WITHIN the healthy trace under
		// fresh span IDs, creating a second candidate edge on the
		// requested healthy phase.
		const filter = `if .signal == "span" and .trace_id == "cda8be8a5e9227e20fc91e5632d04ff2" and .span_id == "29222b37b6136cb1"
			then ., (.span_id = "1a1a1a1a1a1a1a1a")
			elif .signal == "span" and .trace_id == "cda8be8a5e9227e20fc91e5632d04ff2" and .span_id == "2833756a198e2936"
			then ., (.span_id = "2b2b2b2b2b2b2b2b" | .parent_id = "1a1a1a1a1a1a1a1a")
			else . end`
		mutDir := review5RootReimport(t, src, filter)
		const addedTarget = `.signal == "span" and .trace_id == "cda8be8a5e9227e20fc91e5632d04ff2"
			and (.span_id == "1a1a1a1a1a1a1a1a" or .span_id == "2b2b2b2b2b2b2b2b")`
		review5R5ProveRawDelta(t, jq, zstd, src, mutDir, "spans", "add", 2, addedTarget)

		// Independent raw expectation: three edges total, TWO of them
		// candidate edges on the requested healthy phase trace.
		mutEdges := review5R5RawEdges(t, mutDir)
		if len(mutEdges) != 3 {
			t.Fatalf("mutated raw edges = %d, want 3: %v", len(mutEdges), portNormRows(mutEdges))
		}
		var healthyCandidates int
		for _, e := range mutEdges {
			if e[0] == port40HealthyTrace {
				healthyCandidates++
			}
		}
		if healthyCandidates != 2 {
			t.Fatalf("healthy-phase raw candidate edges = %d, want 2 (the ambiguity)", healthyCandidates)
		}

		code, stdout, stderr := review5RootHarness(t, mutDir, "incident")
		if code != 1 {
			t.Fatalf("multiple-candidates harness: exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"MISMATCH recovery/instance-change",
			"multiple candidate reporting->audit edges on the healthy phase trace (2); the phase edge is ambiguous",
			"== summary: 28 ok, 1 mismatch, 0 error ==",
			"final: MISMATCH (exit 1)")
	})

	t.Run("zero-candidates-mismatch", func(t *testing.T) {
		// Remove the recovery edge pair entirely: no candidate edge
		// remains on the requested recovery phase trace.
		const filter = `if .signal == "span" and .trace_id == "1d145c4559baadf6869a32b0ed04776a"
			and (.span_id == "f483797e62f74aaf" or .span_id == "8f0b32260631751d")
			then empty else . end`
		const target = `.signal == "span" and .trace_id == "1d145c4559baadf6869a32b0ed04776a"
			and (.span_id == "f483797e62f74aaf" or .span_id == "8f0b32260631751d")`
		mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src, filter, "drop", 2, target, "", "", []string{"spans"})
		review5RootCopyRequests(t, src, mutDir)

		mutEdges := review5R5RawEdges(t, mutDir)
		if len(mutEdges) != 1 || mutEdges[0][0] != port40HealthyTrace {
			t.Fatalf("mutated raw edges = %v, want only the healthy edge", portNormRows(mutEdges))
		}

		code, stdout, stderr := review5RootHarness(t, mutDir, "incident")
		if code != 1 {
			t.Fatalf("zero-candidates harness: exit = %d, want 1 (a clear mismatch, not a false pass)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "MISMATCH recovery/instance-change") ||
			!strings.Contains(stdout, "no reporting->audit candidate edge on the recovery phase trace") {
			t.Errorf("zero-candidates harness: missing the zero-candidate diagnostic; stdout:\n%s", stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// comparator tool failure classification (doc/18 ISSUE 57)
// ---------------------------------------------------------------------------

// review5R5WriteJQWrapper writes a temporary JQ wrapper: an ordinary
// executable file passed to check.sh through the documented JQ
// environment variable (no production test hooks). Every invocation
// delegates to the real jq EXCEPT the instance-change-compare.jq
// comparison, where compareBody runs instead (empty compareBody =
// pure pass-through, the comparison included).
func review5R5WriteJQWrapper(t *testing.T, jq, compareBody string) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "jq-wrapper")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in\n" +
		"    *instance-change-compare.jq)\n" +
		"      " + compareBody + "\n" +
		"      ;;\n" +
		"  esac\n" +
		"done\n" +
		"exec '" + jq + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write jq wrapper: %v", err)
	}
	return wrapper
}

// TestReview5R5InstanceChangeWrapperFailureClassification (doc/18
// ISSUE 57) drives the real check.sh --full-capture --mode incident
// entry point with a temporary JQ wrapper that delegates every
// invocation to the real jq EXCEPT the instance-change-compare.jq
// comparison:
//   - exit-1-no-output: the comparison exiting 1 with EMPTY stdout
//     must record ERROR (final exit 2), never a mismatch,
//   - exit-1-bare-false: exit 1 with stdout exactly the boolean false
//     and no reason line must record ERROR (final exit 2),
//   - exit-1-quoted-false: exit 1 with stdout exactly the JSON string
//     "false" (not the boolean literal) must record ERROR (final
//     exit 2),
//   - genuine-mismatch-passthrough: a pass-through wrapper on a run
//     whose two audit instance values are equal must still exit 1
//     with the genuine MISMATCH - the well-formedness gate accepts
//     real comparison-failure output (reason lines plus a final
//     boolean false).
func TestReview5R5InstanceChangeWrapperFailureClassification(t *testing.T) {
	bin := port40HarnessBinary(t)
	jq := portRequireJQ(t)
	src := port40RunDir(t, port40OOIncident)

	for _, tc := range []struct {
		name        string
		compareBody string
	}{
		{"exit-1-no-output", "exit 1"},
		{"exit-1-bare-false", "printf 'false\\n'; exit 1"},
		{"exit-1-quoted-false", "printf '\"false\"\\n'; exit 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapper := review5R5WriteJQWrapper(t, jq, tc.compareBody)
			code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin, "JQ=" + wrapper},
				"--full-capture", src, "--mode", "incident")
			if code != 2 {
				t.Fatalf("%s: exit = %d, want 2 (unusable evidence, never a mismatch)\nstdout:\n%s\nstderr:\n%s", tc.name, code, stdout, stderr)
			}
			if !strings.Contains(stdout, "ERROR    recovery/instance-change") {
				t.Errorf("%s: missing the ERROR result; stdout:\n%s", tc.name, stdout)
			}
			if strings.Contains(stdout, "MISMATCH recovery/instance-change") {
				t.Errorf("%s: a malformed comparison failure was recorded as a mismatch; stdout:\n%s", tc.name, stdout)
			}
			if !strings.Contains(stdout, "final: ERROR (exit 2)") {
				t.Errorf("%s: missing the final ERROR line; stdout:\n%s", tc.name, stdout)
			}
		})
	}

	t.Run("genuine-mismatch-passthrough", func(t *testing.T) {
		// Equal audit instance values on the two requested edges (the
		// same mutation as unchanged-instance-mismatch above): a
		// genuine comparison failure. The pass-through wrapper
		// delegates EVERY invocation, the comparison included, to the
		// real jq, so only the well-formedness gate itself is
		// exercised.
		const filter = `if .signal == "span" and .span_id == "2833756a198e2936"
			then .res = (.res | ."service.instance.id" = "8accb7dbf099-133") else . end`
		mutDir := review5RootReimport(t, src, filter)

		// Non-vacuity: the mutated run really has two edges with
		// EQUAL instance values (independent raw recomputation).
		mutEdges := review5R5RawEdges(t, mutDir)
		if len(mutEdges) != 2 {
			t.Fatalf("mutated raw edges = %d, want 2", len(mutEdges))
		}
		if mutEdges[0][3] != port40AuditInstRecovery || mutEdges[1][3] != port40AuditInstRecovery {
			t.Fatalf("mutated raw instance values = %v and %v, want both %s",
				mutEdges[0][3], mutEdges[1][3], port40AuditInstRecovery)
		}

		wrapper := review5R5WriteJQWrapper(t, jq, "")
		code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin, "JQ=" + wrapper},
			"--full-capture", mutDir, "--mode", "incident")
		if code != 1 {
			t.Fatalf("genuine mismatch under the pass-through wrapper: exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"MISMATCH recovery/instance-change",
			"the two audit instance values are equal (no instance change)",
			"final: MISMATCH (exit 1)")
		if strings.Contains(stdout, "ERROR    recovery/instance-change") {
			t.Errorf("the well-formedness gate rejected genuine comparison-failure output; stdout:\n%s", stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// jq unit cases over the exact production comparison predicate
// ---------------------------------------------------------------------------

// review5R5WriteQueryOutput writes a synthetic instance-change-unbound
// query output (metadata header plus one JSON row array per line) for
// the unit cases.
func review5R5WriteQueryOutput(t *testing.T, rows [][]any) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"columns":["trace_id","span_id","span_id","res(c.res,'service.instance.id')","attr(c.attr,'app.correlation_id')"],"types":["TEXT","TEXT","TEXT","TEXT","TEXT"]}`)
	b.WriteString("\n")
	for _, r := range rows {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal unit row: %v", err)
		}
		b.Write(data)
		b.WriteString("\n")
	}
	path := filepath.Join(t.TempDir(), "query-output.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write unit query output: %v", err)
	}
	return path
}

// review5R5RunCompareUnit runs the EXACT production comparison
// predicate (oracle/instance-change-compare.jq, the file check.sh
// invokes with -f) over a synthetic query output.
func review5R5RunCompareUnit(t *testing.T, queryOutputPath, htrace, hcorr, rtrace, rcorr string) (string, string, int) {
	t.Helper()
	oracleDir := portOracleDirAbs(t)
	return portRunJQStdin(t, "", "-en", "-L", oracleDir,
		"--slurpfile", "rows", queryOutputPath,
		"--arg", "htrace", htrace, "--arg", "hcorr", hcorr,
		"--arg", "rtrace", rtrace, "--arg", "rcorr", rcorr,
		"-f", filepath.Join(oracleDir, "instance-change-compare.jq"))
}

// TestReview5R5InstanceChangeCompareUnits proves the scoped comparison
// contract directly on the production predicate:
//   - unrelated rows are filtered BEFORE cell validation (malformed
//     compared cells on an unrelated trace never error), BEFORE
//     candidate counting (extra unrelated edges do not change the
//     verdict) and BEFORE the comparison-failure diagnostics
//     (unrelated edges never appear in the failure output; doc/18
//     ISSUE 58 - this unit level pins the SCOPED comparison only,
//     not the harness's UNSCOPED unbound-query row count),
//   - compared cells on a REQUESTED trace are still validated
//     (malformed cell -> jq exit 5 -> harness exit 2),
//   - zero candidates, multiple candidates within one phase, equal
//     instances and correlation mismatches are comparison failures
//     (exit 1 with the clear reason), never false passes.
func TestReview5R5InstanceChangeCompareUnits(t *testing.T) {
	healthyEdge := []any{port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan, port40AuditInstHealthy, port40HealthyCorr}
	recoveryEdge := []any{port40RecoveryTrace, port40RecoveryParentSpan, port40RecoveryChildSpan, port40AuditInstRecovery, port40RecoveryCorr}
	run := func(t *testing.T, rows [][]any) (string, string, int) {
		t.Helper()
		return review5R5RunCompareUnit(t, review5R5WriteQueryOutput(t, rows),
			port40HealthyTrace, port40HealthyCorr, port40RecoveryTrace, port40RecoveryCorr)
	}

	t.Run("intact-two-edges-pass", func(t *testing.T) {
		stdout, stderr, code := run(t, [][]any{healthyEdge, recoveryEdge})
		if code != 0 || stdout != "true\n" {
			t.Errorf("intact edges: exit %d, stdout %q, stderr %q; want exit 0 and the literal true", code, stdout, stderr)
		}
	})

	t.Run("unrelated-rows-filtered-before-cell-validation", func(t *testing.T) {
		// Three unrelated rows that would each fail a compared-cell
		// validation if they were validated: malformed parent span ID,
		// numeric child span ID, control character in the instance
		// cell, numeric correlation cell, an invalid trace ID cell,
		// and one well-formed extra unrelated edge (which must not
		// affect candidate counting either).
		rows := [][]any{
			healthyEdge,
			{review5R5UnrelatedTrace, "not-a-span", 42, "bad\x01cell", 12345},
			{"not-a-trace-at-all", "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "inst", "corr"},
			{review5R5UnrelatedTrace, "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "other-instance", "other-corr"},
			recoveryEdge,
		}
		stdout, stderr, code := run(t, rows)
		if code != 0 || stdout != "true\n" {
			t.Errorf("unrelated malformed rows were not filtered before cell validation: exit %d, stdout %q, stderr %q; want exit 0 and the literal true", code, stdout, stderr)
		}
	})

	t.Run("requested-trace-malformed-cell-still-validated", func(t *testing.T) {
		// The same malformed instance cell on the REQUESTED healthy
		// trace must still be a validation error (jq exit 5).
		bad := []any{port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan, "bad\x01cell", port40HealthyCorr}
		stdout, stderr, code := run(t, [][]any{bad, recoveryEdge})
		if code != 5 || !strings.Contains(stderr, "malformed service.instance.id") {
			t.Errorf("requested-trace malformed cell: exit %d, stdout %q, stderr %q; want jq exit 5 with the cell reason", code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, "bad") {
			t.Errorf("validation error echoed the raw cell value; stdout %q stderr %q", stdout, stderr)
		}
	})

	t.Run("zero-candidates-on-recovery", func(t *testing.T) {
		stdout, _, code := run(t, [][]any{healthyEdge})
		if code != 1 || !strings.Contains(stdout, "no reporting->audit candidate edge on the recovery phase trace") {
			t.Errorf("zero recovery candidates: exit %d, stdout %q; want exit 1 with the zero-candidate reason", code, stdout)
		}
	})

	t.Run("zero-candidates-on-healthy", func(t *testing.T) {
		stdout, _, code := run(t, [][]any{recoveryEdge})
		if code != 1 || !strings.Contains(stdout, "no reporting->audit candidate edge on the healthy phase trace") {
			t.Errorf("zero healthy candidates: exit %d, stdout %q; want exit 1 with the zero-candidate reason", code, stdout)
		}
	})

	t.Run("multiple-candidates-within-phase", func(t *testing.T) {
		copyEdge := []any{port40HealthyTrace, "1a1a1a1a1a1a1a1a", "2b2b2b2b2b2b2b2b", port40AuditInstHealthy, port40HealthyCorr}
		stdout, _, code := run(t, [][]any{healthyEdge, copyEdge, recoveryEdge})
		if code != 1 || !strings.Contains(stdout, "multiple candidate reporting->audit edges on the healthy phase trace (2)") {
			t.Errorf("multiple healthy candidates: exit %d, stdout %q; want exit 1 with the ambiguity reason", code, stdout)
		}
	})

	t.Run("equal-instances", func(t *testing.T) {
		equalRecovery := []any{port40RecoveryTrace, port40RecoveryParentSpan, port40RecoveryChildSpan, port40AuditInstHealthy, port40RecoveryCorr}
		stdout, _, code := run(t, [][]any{healthyEdge, equalRecovery})
		if code != 1 || !strings.Contains(stdout, "the two audit instance values are equal (no instance change)") {
			t.Errorf("equal instances: exit %d, stdout %q; want exit 1 with the equal-instance reason", code, stdout)
		}
		// Doc/18 ISSUE 59: the failure output labels the printed
		// cells as bounded validated compared cells (the instance
		// and correlation cells are printed alongside the IDs, all
		// validated inside jq before rendering), never the
		// inaccurate "validated IDs only".
		if !strings.Contains(stdout, "compared edges (bounded validated compared cells):") {
			t.Errorf("equal instances: failure output missing the bounded-validated-compared-cells label; stdout %q", stdout)
		}
		if strings.Contains(stdout, "validated IDs only") {
			t.Errorf("equal instances: failure output still carries the inaccurate 'validated IDs only' label; stdout %q", stdout)
		}
	})

	t.Run("correlation-mismatch", func(t *testing.T) {
		badCorr := []any{port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan, port40AuditInstHealthy, "wrong-correlation"}
		stdout, _, code := run(t, [][]any{badCorr, recoveryEdge})
		if code != 1 || !strings.Contains(stdout, "the healthy edge correlation does not match its requests.ndjson correlation_id") {
			t.Errorf("correlation mismatch: exit %d, stdout %q; want exit 1 with the correlation reason", code, stdout)
		}
	})

	t.Run("diagnostics-exclude-unrelated-edges", func(t *testing.T) {
		// A failing comparison (healthy correlation mismatch) with an
		// unrelated edge present: the SCOPED comparison-failure
		// diagnostics must list only the requested-trace edges, never
		// the unrelated trace (doc/18 ISSUE 58 - this pins the
		// comparison-failure diagnostics only; the UNSCOPED unbound
		// query observation still counts every edge, harness-side).
		badCorr := []any{port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan, port40AuditInstHealthy, "wrong-correlation"}
		unrelated := []any{review5R5UnrelatedTrace, "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "other-instance", "other-corr"}
		stdout, _, code := run(t, [][]any{badCorr, unrelated, recoveryEdge})
		if code != 1 {
			t.Fatalf("diagnostics case: exit %d, want 1", code)
		}
		if strings.Contains(stdout, review5R5UnrelatedTrace) || strings.Contains(stdout, "other-instance") {
			t.Errorf("diagnostics echo an unrelated edge; stdout:\n%s", stdout)
		}
		if !strings.Contains(stdout, port40HealthyTrace) || !strings.Contains(stdout, port40RecoveryTrace) {
			t.Errorf("diagnostics lost the requested-trace edges; stdout:\n%s", stdout)
		}
	})

	t.Run("malformed-row-shape-errors", func(t *testing.T) {
		// The 5-cell shape is the query-output contract (enforced by
		// validate_query_output before the comparison runs); a
		// malformed row is a validation error, not a silent filter.
		stdout, stderr, code := run(t, [][]any{healthyEdge, {port40RecoveryTrace, port40RecoveryParentSpan}, recoveryEdge})
		if code != 5 || !strings.Contains(stderr, "malformed edge row") {
			t.Errorf("malformed row shape: exit %d, stdout %q, stderr %q; want jq exit 5 with the shape reason", code, stdout, stderr)
		}
	})
}

// TestReview5R5ListDescribesPortableContract pins that --list no
// longer claims exact supplied-run pins for the three R5 checks and
// describes the scoped instance comparison instead.
func TestReview5R5ListDescribesPortableContract(t *testing.T) {
	bin := port40HarnessBinary(t)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin}, "--list")
	if code != 0 {
		t.Fatalf("--list: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, unwanted := range []string{
		"rows pinned to 2",
		"rows pinned to 4",
	} {
		if strings.Contains(stdout, unwanted) {
			t.Errorf("--list still claims the exact supplied-run pin %q; output:\n%s", unwanted, stdout)
		}
	}
	for _, want := range []string{
		"existential",
		"instance-change-compare.jq",
		"scoped verdict/diagnostics only",
		"query row count UNSCOPED",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("--list missing %q; output:\n%s", want, stdout)
		}
	}
}
