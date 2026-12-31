package dtelsql

// Review 5 (review-codex-5.txt) R8: the /oups oracle repeated a SQL
// assumption about method types. The trio SQL (sql/petclinic/
// too-few-crashes.sql, wrong-crash-status.sql, linked-crash-log.sql -
// query text UNCHANGED) filters the /oups SERVER population with
// attr('http.request.method') IS NOT NULL, while the upstream
// dashboard (../dtel/examples/petclinic/dashboard.jq) and the
// independent oracle filter with jq TRUTHINESS. On petclinic-selected
// with attr["http.request.method"] set to the JSON boolean false on
// span 4db25bdbfdf6b823, the old harness passed 18/18 while the
// upstream dashboard saw one crash and failed its minimum
// (.crash_requests | length >= 2 in ../dtel/examples/petclinic/
// check.sh): jq truthiness drops a boolean false, the SQL accessor
// renders it as non-NULL text.
//
// The approved R8 contract (implemented in testdata/ci-parity/):
//   - oracle/petclinic-selected-oracle.jq now filters the /oups
//     population with upstream jq TRUTHINESS (.attr[...] as a
//     condition), not != null;
//   - check.sh --full-capture-petclinic runs the NEW raw-capture gate
//     (oracle/petclinic-method-types.jq over zstd -dc spans.ndjson.zst,
//     BOTH pipeline statuses checked, literal true required) BEFORE
//     any check: for petclinic SERVER spans on route /oups a present
//     non-null http.request.method must be a JSON string - the domain
//     where IS NOT NULL and jq truthiness agree. Boolean, number,
//     array and object methods are unusable input (exit 2 before any
//     check, bounded generic diagnostic, no raw value echo). Missing/
//     null stays absent (excluded by both engines); the literal string
//     "false" is valid, truthy in jq and non-NULL in SQL, so both
//     engines include it - the gate never compares method TEXT to
//     "false". Other routes and every mode without the trio (default,
//     --live, --list, --pc-run) keep their existing behavior and never
//     invoke zstd.
//
// These tests execute the EXACT production validator file outside the
// harness (unit cases) and drive the real check.sh entry point on
// fresh PRIVATE VALID dtel slice | jq mutate | dtel write re-imports
// of petclinic-selected (end-to-end controls). Every expected
// post-mutation value is recomputed INDEPENDENTLY from the mutated
// run's raw zstd rows with jq - including a raw restatement of the
// UPSTREAM truthiness filter - never from driver output, and no
// mandatory test reads the sibling checkout. Committed captures,
// fixture-src and ../dtel are never edited. Malformed boolean input is
// NEVER pinned as acceptable SQL parity: the raw preflight is the
// explicit contract boundary, so the boolean run carries no SQL
// assertion at all.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// unit cases over the exact production validator
// ---------------------------------------------------------------------------

// review5R8RunValidator runs the EXACT production validator
// (oracle/petclinic-method-types.jq - the file check.sh invokes with
// -f in the gate) over synthetic raw span NDJSON rows on stdin,
// returning stdout, stderr and the jq exit code.
func review5R8RunValidator(t *testing.T, rows ...string) (string, string, int) {
	t.Helper()
	stdin := ""
	if len(rows) > 0 {
		stdin = strings.Join(rows, "\n") + "\n"
	}
	validator := filepath.Join(portOracleDirAbs(t), "petclinic-method-types.jq")
	return portRunJQStdin(t, stdin, "-en", "-f", validator)
}

// review5R8SpanRow builds one synthetic raw span row for the validator
// unit cases. methodJSON is the raw JSON text of the http.request.method
// value ("" means the key is absent entirely).
func review5R8SpanRow(service, kind, route, methodJSON string) string {
	attr := fmt.Sprintf(`{"http.route":%q}`, route)
	if methodJSON != "" {
		attr = fmt.Sprintf(`{"http.route":%q,"http.request.method":%s}`, route, methodJSON)
	}
	return fmt.Sprintf(`{"signal":"span","service":%q,"kind":%q,"attr":%s}`, service, kind, attr)
}

// TestReview5R8MethodTypesValidatorUnits proves the raw-capture type
// contract directly on the production validator:
//   - the valid domain (method absent, null, or ANY JSON string -
//     including the literal string "false" and "") passes with the
//     literal true and exit 0,
//   - a present non-null non-string method (boolean false/true,
//     number, array, object) on a petclinic SERVER /oups span is a
//     violation: jq exit 5 (mapped to harness exit 2), no verdict on
//     stdout, a bounded generic reason carrying only the violation
//     COUNT, and never an echo of the raw value,
//   - other routes, services, kinds and signals are outside the
//     validator's scope (controls pass),
//   - several violations are counted, not slurped.
func TestReview5R8MethodTypesValidatorUnits(t *testing.T) {
	const oups = "/oups"

	pass := func(t *testing.T, name string, rows ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := review5R8RunValidator(t, rows...)
			if code != 0 || stdout != "true\n" {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit 0 and the literal true", code, stdout, stderr)
			}
		})
	}
	violation := func(t *testing.T, name, wantCount string, noEcho []string, rows ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := review5R8RunValidator(t, rows...)
			if code != 5 {
				t.Errorf("exit %d, want jq exit 5 (error -> harness exit 2); stdout %q stderr %q", code, stdout, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout %q, want empty (a violation prints no verdict)", stdout)
			}
			want := wantCount + " petclinic /oups SERVER span(s) carry a non-string http.request.method"
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr %q missing the bounded generic reason %q", stderr, want)
			}
			combined := stdout + stderr
			for _, raw := range noEcho {
				if strings.Contains(combined, raw) {
					t.Errorf("diagnostic echoed the raw value %q; stdout %q stderr %q", raw, stdout, stderr)
				}
			}
		})
	}

	// The valid domain: absent, null and every JSON string. The
	// literal string "false" is truthy in jq and non-NULL in SQL, so
	// both engines include it - the validator checks the JSON TYPE,
	// never the method text.
	pass(t, "missing-method", review5R8SpanRow("petclinic", "SERVER", oups, ""))
	pass(t, "null-method", review5R8SpanRow("petclinic", "SERVER", oups, "null"))
	pass(t, "ordinary-string", review5R8SpanRow("petclinic", "SERVER", oups, `"GET"`))
	pass(t, "literal-string-false", review5R8SpanRow("petclinic", "SERVER", oups, `"false"`))
	pass(t, "empty-string", review5R8SpanRow("petclinic", "SERVER", oups, `""`))
	pass(t, "empty-input")

	// Unusable input: present non-null non-string methods on a
	// petclinic SERVER /oups span. The noEcho fragments are the raw
	// values as they appear in the input row; none may appear in the
	// diagnostic.
	violation(t, "boolean-false", "1",
		[]string{`"http.request.method":false`, "false"},
		review5R8SpanRow("petclinic", "SERVER", oups, "false"))
	violation(t, "boolean-true", "1",
		[]string{`"http.request.method":true`, "true"},
		review5R8SpanRow("petclinic", "SERVER", oups, "true"))
	violation(t, "number", "1",
		[]string{"424242"},
		review5R8SpanRow("petclinic", "SERVER", oups, "424242"))
	violation(t, "array", "1",
		[]string{"r8-array-sentinel"},
		review5R8SpanRow("petclinic", "SERVER", oups, `["r8-array-sentinel"]`))
	violation(t, "object", "1",
		[]string{"r8-object-sentinel", "r8key"},
		review5R8SpanRow("petclinic", "SERVER", oups, `{"r8key":"r8-object-sentinel"}`))

	// Scope controls: the same non-string method outside the
	// validated population is not a violation.
	pass(t, "unrelated-route-control",
		review5R8SpanRow("petclinic", "SERVER", "/owners/{ownerId}/pets/new", "false"))
	pass(t, "other-service-control",
		review5R8SpanRow("other-service", "SERVER", oups, "false"))
	pass(t, "non-server-kind-control",
		review5R8SpanRow("petclinic", "CLIENT", oups, "false"))
	pass(t, "log-signal-row-control",
		`{"signal":"log","service":"petclinic","attr":{"http.route":"/oups","http.request.method":false}}`)

	// Several violations are COUNTED (bounded memory), not slurped.
	violation(t, "two-violations-counted", "2",
		[]string{"false"},
		review5R8SpanRow("petclinic", "SERVER", oups, "false"),
		review5R8SpanRow("petclinic", "SERVER", oups, "true"))
}

// ---------------------------------------------------------------------------
// end-to-end harness controls on fresh private re-imports
// ---------------------------------------------------------------------------

// review5R8RawTruthyPopulation independently restates the UPSTREAM
// dashboard's /oups population filter over a run's raw span rows with
// jq: service petclinic, kind SERVER, route /oups and
// .attr["http.request.method"] as a TRUTHINESS condition (the exact
// filter shape of ../dtel/examples/petclinic/dashboard.jq). It shares
// no code with the driver, the SQL files or the production oracle, and
// returns the population's span IDs in capture order.
func review5R8RawTruthyPopulation(t *testing.T, jq, zstd, run string) []string {
	t.Helper()
	spans := port40CtrlRaw(t, zstd, run, "spans")
	const filter = `[.[] | select(.service == "petclinic" and .kind == "SERVER"
		and .attr["http.route"] == "/oups"
		and .attr["http.request.method"]) | .span_id]`
	v := port40CtrlJQValue(t, jq, "-s", "-c", filter, spans)
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("raw truthiness population is %T, want array", v)
	}
	ids := make([]string, 0, len(arr))
	for _, e := range arr {
		ids = append(ids, fmt.Sprint(e))
	}
	return ids
}

// TestReview5R8PetClinicMethodTypeHarnessControls drives the real
// check.sh --full-capture-petclinic entry point on fresh private
// re-imports of petclinic-selected:
//   - intact-reimport-passes: the identity re-import keeps the
//     upstream-truthiness population at the two pinned crash spans and
//     the harness PASSes (positive control),
//   - boolean-false-exit-2-before-checks: the review's exact
//     reproduction - boolean false on span 4db25bdbfdf6b823 - makes
//     the harness exit 2 BEFORE any check, while the independent raw
//     upstream-truthiness population (and the updated production
//     oracle) drop from 2 to 1, so the upstream minimum would fail;
//     no SQL behavior is pinned on this malformed input,
//   - literal-string-false-passes: the literal string "false" on the
//     same span stays included by both engines (raw truthiness
//     population 2, oracle oups_count 2, SQL non-NULL text) and the
//     harness PASSes,
//   - r5-one-witness-still-passes: the review 5 R5 one-witness
//     variation keeps passing (the gate and the truthiness oracle do
//     not change the portable existential contract),
//   - pc-run-mode-without-trio-unaffected: the gate is scoped to the
//     trio entry - --pc-run on the same boolean-mutated run keeps its
//     existing behavior.
func TestReview5R8PetClinicMethodTypeHarnessControls(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	src := port40RunDir(t, port40PCRun)

	// Non-vacuity on the intact capture: the independent raw
	// upstream-truthiness population is exactly the two pinned crash
	// spans (capture order: span 1 before span 2).
	intactPop := review5R8RawTruthyPopulation(t, jq, zstd, src)
	if len(intactPop) != 2 || intactPop[0] != port40OupsSpan1 || intactPop[1] != port40OupsSpan2 {
		t.Fatalf("intact raw upstream-truthiness population = %v, want [%s %s]",
			intactPop, port40OupsSpan1, port40OupsSpan2)
	}

	// The review's exact reproduction: boolean false on span
	// 4db25bdbfdf6b823 (crash span 1), verified at slice and raw level.
	const boolFilter = `if .signal == "span" and .span_id == "4db25bdbfdf6b823"
		then .attr["http.request.method"] = false else . end`
	const boolTarget = `.signal == "span" and .span_id == "4db25bdbfdf6b823"
		and .attr["http.route"] == "/oups" and .attr["http.request.method"] == "GET"`
	const boolAfter = `.signal == "span" and .span_id == "4db25bdbfdf6b823"
		and .attr["http.request.method"] == false`
	const boolTransform = `$m[0] == ($o[0] | .attr["http.request.method"] = false)`
	boolRun, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src,
		boolFilter, "modify", 1, boolTarget, boolAfter, boolTransform, []string{"spans"})

	// The literal string "false" on the same span (valid input).
	const strFilter = `if .signal == "span" and .span_id == "4db25bdbfdf6b823"
		then .attr["http.request.method"] = "false" else . end`
	const strTarget = boolTarget
	const strAfter = `.signal == "span" and .span_id == "4db25bdbfdf6b823"
		and .attr["http.request.method"] == "false"`
	const strTransform = `$m[0] == ($o[0] | .attr["http.request.method"] = "false")`
	strRun, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src,
		strFilter, "modify", 1, strTarget, strAfter, strTransform, []string{"spans"})

	t.Run("intact-reimport-passes", func(t *testing.T) {
		// Identity re-import, proven row-identical at slice and raw
		// level by port40CtrlVerifyMutation (0 changes everywhere).
		run, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src, ".", "modify", 0, "", "", "", nil)
		if pop := review5R8RawTruthyPopulation(t, jq, zstd, run); len(pop) != 2 {
			t.Fatalf("re-imported raw upstream-truthiness population = %v, want 2 spans", pop)
		}
		or := port40Oracle(t, "petclinic-selected-oracle.jq", run)
		if n := port40OracleInt(t, or, "oups_count"); n != 2 {
			t.Errorf("re-imported oracle oups_count = %d, want 2", n)
		}
		code, stdout, stderr := review5R5RunPetClinicHarness(t, run)
		if code != 0 {
			t.Fatalf("intact re-import harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       petclinic/too-few-crashes rows=0",
			"ok       petclinic/wrong-crash-status rows=0",
			"ok       petclinic/linked-crash-log rows=2",
			"== summary: 18 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
	})

	t.Run("boolean-false-exit-2-before-checks", func(t *testing.T) {
		// Independent raw expectation (upstream truthiness): the
		// population drops from 2 to exactly the surviving crash span.
		pop := review5R8RawTruthyPopulation(t, jq, zstd, boolRun)
		if len(pop) != 1 || pop[0] != port40OupsSpan2 {
			t.Fatalf("boolean-mutated raw upstream-truthiness population = %v, want exactly [%s] (dropped from 2)",
				pop, port40OupsSpan2)
		}
		// The updated production oracle sees the same drop - so the
		// upstream minimum (.crash_requests | length >= 2) would fail
		// at 1 - and its A.2 shape now emits the too-few row.
		or := port40Oracle(t, "petclinic-selected-oracle.jq", boolRun)
		if n := port40OracleInt(t, or, "oups_count"); n != 1 {
			t.Errorf("boolean-mutated oracle oups_count = %d, want 1 (the upstream minimum would fail)", n)
		}
		if rows, ok := or["too_few_crashes_rows"].([]any); !ok || len(rows) != 1 {
			t.Errorf("boolean-mutated oracle too_few_crashes_rows = %v, want exactly one row (count 1 < 2)",
				or["too_few_crashes_rows"])
		}

		// The harness must refuse BEFORE any check: exit 2, no check
		// output at all, a bounded generic diagnostic and no raw value
		// echo.
		code, stdout, stderr := review5R5RunPetClinicHarness(t, boolRun)
		if code != 2 {
			t.Fatalf("boolean-false harness: exit = %d, want 2 (unusable input before any check)\nstdout:\n%s\nstderr:\n%s",
				code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("boolean-false harness printed output before exiting; stdout:\n%s", stdout)
		}
		review5RootRequireNoChecks(t, stdout)
		if !strings.Contains(stderr, "raw-capture method type validation failed") ||
			!strings.Contains(stderr, "non-string http.request.method") {
			t.Errorf("boolean-false harness: stderr missing the generic gate reason; stderr:\n%s", stderr)
		}
		for _, raw := range []string{"false", port40OupsSpan1, port40OupsTrace1} {
			if strings.Contains(stderr, raw) {
				t.Errorf("boolean-false harness echoed raw input %q; stderr:\n%s", raw, stderr)
			}
		}
		// Deliberately NO SQL assertion on this run: malformed boolean
		// input is outside the parity domain - the raw preflight is the
		// contract boundary, never acceptable SQL parity.
	})

	t.Run("literal-string-false-passes", func(t *testing.T) {
		// The literal string "false" is truthy in jq: the independent
		// raw upstream-truthiness population still contains BOTH crash
		// spans, and the mutated row's method is the JSON string.
		pop := review5R8RawTruthyPopulation(t, jq, zstd, strRun)
		if len(pop) != 2 || pop[0] != port40OupsSpan1 || pop[1] != port40OupsSpan2 {
			t.Fatalf("string-mutated raw upstream-truthiness population = %v, want both crash spans (the literal string stays included)", pop)
		}
		spans := port40CtrlRaw(t, zstd, strRun, "spans")
		const mfilter = `[.[] | select(.span_id == "4db25bdbfdf6b823")
			| [.attr["http.request.method"], (.attr["http.request.method"] | type)]] | .[]`
		mrows := port40CtrlJQRows(t, jq, "-s", "-c", mfilter, spans)
		if len(mrows) != 1 || mrows[0][0] != "false" || mrows[0][1] != "string" {
			t.Fatalf("mutated raw method cell = %v, want [\"false\" \"string\"]", portNormRows(mrows))
		}

		// The updated production oracle still sees the full population.
		or := port40Oracle(t, "petclinic-selected-oracle.jq", strRun)
		if n := port40OracleInt(t, or, "oups_count"); n != 2 {
			t.Errorf("string-mutated oracle oups_count = %d, want 2", n)
		}
		if rows, ok := or["too_few_crashes_rows"].([]any); !ok || len(rows) != 0 {
			t.Errorf("string-mutated oracle too_few_crashes_rows = %v, want empty", or["too_few_crashes_rows"])
		}

		// SQL side on the VALID string domain, both driver paths: the
		// literal string "false" renders as non-NULL text, so the span
		// is included exactly like any other string method.
		db := attrOpenDB(t, strRun)
		methQ := "SELECT attr('http.request.method') FROM spans WHERE span_id = '4db25bdbfdf6b823'"
		if rows := portQueryBoth(t, db, methQ); len(rows) != 1 || rows[0][0] != "false" {
			t.Errorf("string-mutated driver method cell = %v, want one row with the text \"false\" (non-NULL)", portNormRows(rows))
		}
		linkedQ := portReadSQL(t, "petclinic/linked-crash-log.sql")
		wantLinked := review5R5RawLinkedCrashRows(t, strRun)
		if len(wantLinked) != 2 {
			t.Fatalf("string-mutated raw linked-crash-log = %v, want the 2 witnesses", portNormRows(wantLinked))
		}
		if got := portNormRows(portQueryBoth(t, db, linkedQ)); !rowsEqual(got, portNormRows(wantLinked)) {
			t.Errorf("string-mutated driver linked-crash-log = %v, want the raw %v", got, portNormRows(wantLinked))
		}
		if rows := portQueryBoth(t, db, portReadSQL(t, "petclinic/too-few-crashes.sql")); len(rows) != 0 {
			t.Errorf("string-mutated driver too-few-crashes = %v, want 0 rows (count 2 fails HAVING < 2)", portNormRows(rows))
		}
		if rows := portQueryBoth(t, db, portReadSQL(t, "petclinic/wrong-crash-status.sql")); len(rows) != 0 {
			t.Errorf("string-mutated driver wrong-crash-status = %v, want 0 rows", portNormRows(rows))
		}

		// The harness PASSes: the gate accepts the string and the trio
		// checks observe the intact values.
		code, stdout, stderr := review5R5RunPetClinicHarness(t, strRun)
		if code != 0 {
			t.Fatalf("literal-string-false harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       petclinic/too-few-crashes rows=0",
			"ok       petclinic/wrong-crash-status rows=0",
			"ok       petclinic/linked-crash-log rows=2",
			"== summary: 18 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
	})

	t.Run("r5-one-witness-still-passes", func(t *testing.T) {
		// The review 5 R5 one-witness variation: drop the severity-17
		// log on crash span 1; crash span 2 keeps its linked error log.
		// The R8 gate and the truthiness oracle must not change the
		// portable existential contract.
		const filter = `if .signal == "log" and .service == "petclinic"
			and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
			and .span_id == "4db25bdbfdf6b823"
			and .sev_num != null and .sev_num >= 17
			then empty else . end`
		const target = `.signal == "log" and .service == "petclinic"
			and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
			and .span_id == "4db25bdbfdf6b823" and .sev_num != null and .sev_num >= 17`
		run, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, src, filter, "drop", 1, target, "", "", []string{"logs"})
		if rows := review5R5RawLinkedCrashRows(t, run); len(rows) != 1 {
			t.Fatalf("one-witness raw linked-crash-log = %v, want exactly 1 surviving witness", portNormRows(rows))
		}
		code, stdout, stderr := review5R5RunPetClinicHarness(t, run)
		if code != 0 {
			t.Fatalf("one-witness harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"ok       petclinic/too-few-crashes rows=0",
			"ok       petclinic/wrong-crash-status rows=0",
			"ok       petclinic/linked-crash-log rows=1",
			"== summary: 18 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
	})

	t.Run("pc-run-mode-without-trio-unaffected", func(t *testing.T) {
		// The gate is scoped to --full-capture-petclinic: --pc-run on
		// the SAME boolean-mutated run keeps its existing behavior.
		// The fixture-level PetClinic checks never filter on method
		// presence, so this is not a trio parity claim - it pins that
		// the raw preflight does not leak into modes without the trio.
		code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + port40HarnessBinary(t)},
			"--pc-run", boolRun)
		if code != 0 {
			t.Fatalf("--pc-run on the boolean-mutated run: exit = %d, want 0 (existing behavior without the trio)\nstdout:\n%s\nstderr:\n%s",
				code, stdout, stderr)
		}
		port40WantLines(t, stdout,
			"== summary: 15 ok, 0 mismatch, 0 error ==",
			"final: PASS (exit 0)")
		if strings.Contains(stdout+stderr, "raw-capture method type") {
			t.Errorf("the gate fired outside the trio entry point; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// gate mechanics: both pipeline statuses and the literal true verdict
// ---------------------------------------------------------------------------

// TestReview5R8GateWrapperControls pins the gate's evidence discipline
// on the intact committed run (read-only): a zstd failure can never
// read as an empty valid capture (jq alone would print true on empty
// input), a misconfigured jq wrapper that prints no verdict cannot
// pass, and zstd is required ONLY in the trio entry - the default
// invocation keeps passing with a bogus ZSTD.
func TestReview5R8GateWrapperControls(t *testing.T) {
	bin := port40HarnessBinary(t)
	run := port40RunDir(t, port40PCRun)
	env := []string{"DTEL_SQL=" + bin}

	t.Run("zstd-failure-is-not-an-empty-valid-capture", func(t *testing.T) {
		// /bin/false prints nothing and exits 1: jq receives EMPTY
		// input and would print the literal true on its own - only the
		// checked zstd status refuses the run.
		code, stdout, stderr := port40RunCheckSh(t, "", append(env, "ZSTD=/bin/false"),
			"--full-capture-petclinic", run)
		if code != 2 {
			t.Fatalf("ZSTD=/bin/false: exit = %d, want 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("ZSTD=/bin/false: output printed before the refusal; stdout:\n%s", stdout)
		}
		if !strings.Contains(stderr, "zstd -dc failed") {
			t.Errorf("ZSTD=/bin/false: stderr missing the zstd status reason; stderr:\n%s", stderr)
		}
	})

	t.Run("misconfigured-jq-wrapper-cannot-pass", func(t *testing.T) {
		// A wrapper that swallows the whole stream, prints no verdict
		// and exits 0: both pipeline statuses are 0, so only the
		// literal-true requirement refuses the run.
		wrapper := filepath.Join(t.TempDir(), "jq-wrapper")
		if err := os.WriteFile(wrapper, []byte("#!/bin/sh\ncat >/dev/null\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write jq wrapper: %v", err)
		}
		code, stdout, stderr := port40RunCheckSh(t, "", append(env, "JQ="+wrapper),
			"--full-capture-petclinic", run)
		if code != 2 {
			t.Fatalf("no-verdict jq wrapper: exit = %d, want 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("no-verdict jq wrapper: output printed before the refusal; stdout:\n%s", stdout)
		}
		if !strings.Contains(stderr, "did not print the literal true") {
			t.Errorf("no-verdict jq wrapper: stderr missing the literal-true reason; stderr:\n%s", stderr)
		}
	})

	t.Run("jq-wrapper-printing-nothing-exits-2", func(t *testing.T) {
		// /bin/true ignores its arguments, prints nothing and exits 0
		// immediately; depending on timing zstd may also die with
		// SIGPIPE. Either way the run is refused, never passed.
		code, stdout, stderr := port40RunCheckSh(t, "", append(env, "JQ=/bin/true"),
			"--full-capture-petclinic", run)
		if code != 2 {
			t.Fatalf("JQ=/bin/true: exit = %d, want 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if strings.Contains(stdout, "final: PASS") {
			t.Errorf("JQ=/bin/true passed the gate; stdout:\n%s", stdout)
		}
	})

	t.Run("zstd-required-only-in-trio-mode", func(t *testing.T) {
		// A bogus ZSTD is a usage error in the trio entry ...
		code, _, stderr := port40RunCheckSh(t, "", append(env, "ZSTD=/nonexistent-r8-zstd"),
			"--full-capture-petclinic", run)
		if code != 2 || !strings.Contains(stderr, "zstd not found") {
			t.Errorf("bogus ZSTD in trio mode: exit = %d, stderr %q; want 2 with the zstd-not-found reason", code, stderr)
		}
		// ... and the DEFAULT invocation never invokes zstd, so the
		// same environment keeps passing (no new requirement outside
		// the trio path).
		code, stdout, stderr := port40RunCheckSh(t, "", append(env, "ZSTD=/nonexistent-r8-zstd"))
		if code != 0 {
			t.Fatalf("default mode with bogus ZSTD: exit = %d, want 0 (zstd is trio-only)\nstdout:\n%s\nstderr:\n%s",
				code, stdout, stderr)
		}
		if !strings.Contains(stdout, "final: PASS (exit 0)") {
			t.Errorf("default mode with bogus ZSTD: stdout missing PASS; stdout:\n%s", stdout)
		}
	})
}
