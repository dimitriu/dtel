package dtelsql

// Card 40 wave 3 (decision 18, phase 2): the real-capture negative
// controls NC-1..NC-5 (doc/22-full-capture-port-spec.md section D.4,
// wave 3 of section G). The SQL ports themselves are wave 1
// (port_card40_test.go) and the harness mode matrix is wave 2
// (port_card40_harness_test.go); the budget re-calibration is
// budget_card40_test.go. The CLI-level pins live in
// cmd/dtel-sql/port_card40_controls_test.go.
//
// Mechanism (spec D.4 DECISION, validated end to end by the spec wave
// and re-validated here): every mutation starts from the REAL committed
// capture under testdata/full-capture/ and produces a private VALID
// sealed run through
//
//	<dtel> slice RUN > original.ndjson      (flattened v1 rows)
//	jq -c '<mutation filter>' original.ndjson > mutated.ndjson
//	<dtel> --store PRIVATE write -f mutated.ndjson
//
// The new run directory is captured from the write's stderr
// ("dtel: <path>") and validated (inside the private store, sealed with
// manifest.json + report.json, report capture "complete"). The
// committed captures are never edited and the testdata/fixture-src
// generators are never used: a negative control must mutate REAL
// evidence, and only slice|write reproduces the real rows (spec D.4
// justification). dtel is located with the portRequireDtel pattern
// (DTEL_BIN override; DTEL_SQL_PARITY_STRICT=1 fails instead of
// skipping when dtel, jq or zstd is unavailable).
//
// Every control is observed on the INTACT run first and then seen
// flipping on its own mutated run. For each mutation the test proves:
//   - the jq filter changed EXACTLY the intended real row(s): a
//     canonical line walk of original vs mutated ndjson (modify or
//     drop semantics) plus per-row jq target/after predicates and a
//     jq value-equality proof that the mutated row equals the original
//     row with exactly the intended transformation applied;
//   - the re-import preserved every other row byte-identically and in
//     order: the same walk over the DECOMPRESSED raw signal files of
//     the original and re-imported runs (row order is what row_order
//     reads, so the controls that rely on row_order verify it here),
//     and the untouched signals are identical;
//   - the expected post-mutation values are recomputed INDEPENDENTLY
//     from the mutated run's raw zstd rows with jq (never from driver
//     output), and the driver then returns exactly those rows on both
//     the direct and the prepared path (portQueryBoth).
//
// Re-imported runs carry NEW run ids and write reports with exit_code
// null; no run id is ever compared to the original run's. Where the
// harness needs requests.ndjson (NC-2) it is copied beside the
// re-imported run (dtel write carries no side files; the driver ignores
// unlisted files, the harness reads requests.ndjson directly).
//
// Results are drafted for doc/19 row 18 (the lead records them).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// the slice | jq mutate | dtel write re-import mechanism
// ---------------------------------------------------------------------------

// port40CtrlSlice runs dtel slice over a committed full-capture run and
// returns the path of the private original.ndjson copy (flattened v1
// rows, signals grouped in file order: logs, spans, metrics).
func port40CtrlSlice(t *testing.T, dtel, runDir string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "original.ndjson")
	f, err := os.Create(out)
	if err != nil {
		t.Fatalf("create slice output: %v", err)
	}
	cmd := exec.Command(dtel, "slice", runDir)
	cmd.Stdout = f
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	closeErr := f.Close()
	if runErr != nil {
		t.Fatalf("dtel slice %s: %v\n%s", runDir, runErr, errBuf.String())
	}
	if closeErr != nil {
		t.Fatalf("close slice output: %v", closeErr)
	}
	st, err := os.Stat(out)
	if err != nil || st.Size() == 0 {
		t.Fatalf("dtel slice %s produced no rows: %v", runDir, err)
	}
	return out
}

// port40CtrlApplyJQ applies one jq filter to every line of src and
// writes the result to dst (jq -c: one compact JSON text per line).
func port40CtrlApplyJQ(t *testing.T, jq, filter, src, dst string) {
	t.Helper()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatalf("create mutated output: %v", err)
	}
	cmd := exec.Command(jq, "-c", filter, src)
	cmd.Stdout = out
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	closeErr := out.Close()
	if runErr != nil {
		t.Fatalf("jq -c %s: %v\n%s", filter, runErr, errBuf.String())
	}
	if closeErr != nil {
		t.Fatalf("close mutated output: %v", closeErr)
	}
}

// port40CtrlCanon returns the path of a canonically re-serialized copy
// of an ndjson file (jq -c . per line). dtel's slice serialization and
// jq's compact serialization are byte-stable on these captures, so the
// canonical form makes the line walks compare ROW CONTENT, not
// serialization noise.
func port40CtrlCanon(t *testing.T, jq, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "canon.ndjson")
	port40CtrlApplyJQ(t, jq, ".", src, dst)
	return dst
}

// port40CtrlChange is one row the mutation altered: its 1-based line
// number in the original file, the original line and the mutated line
// (empty when the row was dropped).
type port40CtrlChange struct {
	line int
	orig string
	mut  string
}

// port40CtrlDiff walks two ndjson files that preserve row order and
// returns every original row the mutation changed or dropped. Both
// files are canonicalized first (port40CtrlCanon). kind "modify"
// requires equal line counts and pairs the differing lines; kind "drop"
// requires mut to be orig minus exactly the dropped lines (a mismatch
// always advances the original side). want is the exact number of
// changed/dropped rows the control declares; any other count fails.
func port40CtrlDiff(t *testing.T, jq, origPath, mutPath, kind string, want int) []port40CtrlChange {
	t.Helper()
	orig := port40CtrlReadLines(t, port40CtrlCanon(t, jq, origPath))
	mut := port40CtrlReadLines(t, port40CtrlCanon(t, jq, mutPath))
	var changes []port40CtrlChange
	switch kind {
	case "modify":
		if len(orig) != len(mut) {
			t.Fatalf("modify mutation changed the line count: %d -> %d (want equal)", len(orig), len(mut))
		}
		for i := range orig {
			if orig[i] != mut[i] {
				changes = append(changes, port40CtrlChange{line: i + 1, orig: orig[i], mut: mut[i]})
			}
		}
	case "drop":
		if len(mut) > len(orig) {
			t.Fatalf("drop mutation grew the file: %d -> %d", len(orig), len(mut))
		}
		i, j := 0, 0
		for i < len(orig) && j < len(mut) {
			if orig[i] == mut[j] {
				i++
				j++
				continue
			}
			changes = append(changes, port40CtrlChange{line: i + 1, orig: orig[i]})
			i++
		}
		for ; i < len(orig); i++ {
			changes = append(changes, port40CtrlChange{line: i + 1, orig: orig[i]})
		}
		if j != len(mut) {
			t.Fatalf("drop mutation: %d mutated lines unaccounted for", len(mut)-j)
		}
	default:
		t.Fatalf("unknown diff kind %q", kind)
	}
	if len(changes) != want {
		t.Fatalf("mutation changed %d rows, want exactly %d (the control must touch only the intended real rows)", len(changes), want)
	}
	return changes
}

// port40CtrlReadLines reads an ndjson file into its non-empty lines.
func port40CtrlReadLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var lines []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		lines = append(lines, string(line))
	}
	return lines
}

// port40CtrlLineMatches reports whether one ndjson line satisfies a jq
// filter (jq -e semantics: exit 0 = matched, 1/4 = no match).
func port40CtrlLineMatches(t *testing.T, jq, filter, line string) bool {
	t.Helper()
	cmd := exec.Command(jq, "-e", "-c", filter)
	cmd.Stdin = strings.NewReader(line + "\n")
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return true
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("jq -e %s: %v\n%s", filter, err, errBuf.String())
	}
	if code := ee.ExitCode(); code == 1 || code == 4 {
		return false
	}
	t.Fatalf("jq -e %s: exit %d\n%s", filter, ee.ExitCode(), errBuf.String())
	return false
}

// port40CtrlTransformEQ proves the mutated line equals the original
// line with EXACTLY the intended transformation applied (jq value
// equality over $o[0] = original, $m[0] = mutated), so nothing else in
// the row changed.
func port40CtrlTransformEQ(t *testing.T, jq, origLine, mutLine, expr string) {
	t.Helper()
	dir := t.TempDir()
	oPath := filepath.Join(dir, "o.json")
	mPath := filepath.Join(dir, "m.json")
	if err := os.WriteFile(oPath, []byte(origLine+"\n"), 0o644); err != nil {
		t.Fatalf("write original line: %v", err)
	}
	if err := os.WriteFile(mPath, []byte(mutLine+"\n"), 0o644); err != nil {
		t.Fatalf("write mutated line: %v", err)
	}
	cmd := exec.Command(jq, "-e", "-n", "--slurpfile", "o", oPath, "--slurpfile", "m", mPath, expr)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("transformation proof failed (the mutated row differs from the original beyond the intended change): %v\n%s\nexpr: %s", err, errBuf.String(), expr)
	}
}

// port40CtrlReimport imports a mutated ndjson with dtel write into a
// private store and returns the new sealed run directory, captured from
// the write's stderr and validated. The committed captures are never
// touched; the store lives in the test's temp dir.
func port40CtrlReimport(t *testing.T, dtel, ndjsonPath string) string {
	t.Helper()
	store := t.TempDir()
	cmd := exec.Command(dtel, "--store", store, "write", "-f", ndjsonPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("dtel write -f %s: %v\n%s", ndjsonPath, err, stderr.String())
	}
	// Capture the new run directory from stderr ("dtel: <path>").
	runDir := ""
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(line, "dtel: ") {
			runDir = strings.TrimSpace(strings.TrimPrefix(line, "dtel: "))
		}
	}
	if runDir == "" {
		t.Fatalf("dtel write: no run directory on stderr: %q", stderr.String())
	}
	// Validate: inside the private store, a directory, sealed.
	rel, err := filepath.Rel(store, runDir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		t.Fatalf("dtel write: run directory %q is not inside the private store %q", runDir, store)
	}
	st, err := os.Stat(runDir)
	if err != nil || !st.IsDir() {
		t.Fatalf("dtel write: run directory %q: %v", runDir, err)
	}
	for _, name := range []string{"manifest.json", "report.json"} {
		if _, err := os.Stat(filepath.Join(runDir, name)); err != nil {
			t.Fatalf("dtel write: re-imported run %s is not sealed (missing %s): %v", runDir, name, err)
		}
	}
	// Cross-check the stderr path against the store listing.
	entries, err := os.ReadDir(store)
	if err != nil || len(entries) != 1 {
		t.Fatalf("dtel write: store entries = %v, %v (want exactly one run)", entries, err)
	}
	if filepath.Join(store, entries[0].Name()) != runDir {
		t.Fatalf("dtel write: stderr run %q != store entry %q", runDir, filepath.Join(store, entries[0].Name()))
	}
	// The write report must describe a complete capture; exit_code is
	// null on a write report and is never interpreted (spec D.4).
	report, err := os.ReadFile(filepath.Join(runDir, "report.json"))
	if err != nil {
		t.Fatalf("read report.json: %v", err)
	}
	var rep map[string]any
	d := json.NewDecoder(bytes.NewReader(report))
	d.UseNumber()
	if err := d.Decode(&rep); err != nil {
		t.Fatalf("decode report.json: %v", err)
	}
	if rep["capture"] != "complete" {
		t.Fatalf("re-imported run report capture = %v, want \"complete\"", rep["capture"])
	}
	if rep["exit_code"] != nil {
		t.Fatalf("re-imported run report exit_code = %v, want null (a write report)", rep["exit_code"])
	}
	return runDir
}

// port40CtrlRaw decompresses one signal of a run directory into a
// private temp file and returns its path - the input of the independent
// raw-row recomputation (zstd -dc, never the driver's scanner).
func port40CtrlRaw(t *testing.T, zstd, runDir, signal string) string {
	t.Helper()
	src := filepath.Join(runDir, signal+".ndjson.zst")
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("run %s has no %s signal file: %v", runDir, signal, err)
	}
	out, err := exec.Command(zstd, "-dc", src).Output()
	if err != nil {
		t.Fatalf("zstd -dc %s: %v", src, err)
	}
	dst := filepath.Join(t.TempDir(), signal+".ndjson")
	if err := os.WriteFile(dst, out, 0o644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
	return dst
}

// port40CtrlJQRows runs jq with the given complete argument vector
// (options first, then the filter, then the input files) and decodes
// every output line as a JSON array with UseNumber - the independent
// recomputation of expected driver rows from raw rows. Filters that
// join across rows pass -s (slurp) or -n with --slurpfile; per-row
// filters stream the input lines.
func port40CtrlJQRows(t *testing.T, jq string, args ...string) [][]any {
	t.Helper()
	cmd := exec.Command(jq, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("jq %v: %v\n%s", args, err, errBuf.String())
	}
	var rows [][]any
	d := json.NewDecoder(&out)
	d.UseNumber()
	for {
		var v any
		if err := d.Decode(&v); err != nil {
			break
		}
		arr, ok := v.([]any)
		if !ok {
			t.Fatalf("jq row is %T, want array: %v", v, v)
		}
		rows = append(rows, arr)
	}
	return rows
}

// port40CtrlJQValue runs jq with the given args and decodes the single
// JSON output value with UseNumber (counts and scalars).
func port40CtrlJQValue(t *testing.T, jq string, args ...string) any {
	t.Helper()
	return portRunJQ(t, jq, args...)
}

// port40CtrlVerifyMutation applies the control's jq mutation filter to
// the slice output, proves it changed exactly the intended rows (slice
// level), re-imports the result, and proves the re-import preserved
// every other row in order (raw level, per signal). It returns the new
// run directory and the mutated ndjson path.
//
// targetFilter must match each intended original row (real trace/span
// fields, never a row_order assumption); afterFilter must match each
// mutated row (empty for drops); transformExpr, when non-empty, is the
// jq value-equality proof over $o[0]/$m[0] that the mutated row equals
// the original with exactly the intended transformation.
func port40CtrlVerifyMutation(t *testing.T, dtel, jq, zstd, origRunDir, filter, kind string, wantChanges int, targetFilter, afterFilter, transformExpr string, mutatedSignals []string) (runDir, mutPath string) {
	t.Helper()
	orig := port40CtrlSlice(t, dtel, origRunDir)
	mutPath = filepath.Join(t.TempDir(), "mutated.ndjson")
	port40CtrlApplyJQ(t, jq, filter, orig, mutPath)

	// Slice level: exactly the intended rows changed, identified by
	// their real fields.
	changes := port40CtrlDiff(t, jq, orig, mutPath, kind, wantChanges)
	for _, ch := range changes {
		if !port40CtrlLineMatches(t, jq, targetFilter, ch.orig) {
			t.Errorf("mutation touched an unintended row at line %d: %s", ch.line, ch.orig)
		}
		if kind == "modify" {
			if afterFilter != "" && !port40CtrlLineMatches(t, jq, afterFilter, ch.mut) {
				t.Errorf("mutated row at line %d does not carry the intended change: %s", ch.line, ch.mut)
			}
			if transformExpr != "" {
				port40CtrlTransformEQ(t, jq, ch.orig, ch.mut, transformExpr)
			}
		}
	}
	t.Logf("mutation verified at slice level: %d %s row(s) at line(s) %v", len(changes), kind, func() []int {
		var ls []int
		for _, ch := range changes {
			ls = append(ls, ch.line)
		}
		return ls
	}())

	// Re-import into a private valid sealed run.
	runDir = port40CtrlReimport(t, dtel, mutPath)

	// Raw level: the re-import preserved every other row in order.
	// For each signal of the original run, walk the decompressed raw
	// rows of the original vs the re-imported run.
	for _, signal := range []string{"logs", "spans", "metrics"} {
		oRaw := port40CtrlRaw(t, zstd, origRunDir, signal)
		mRaw := port40CtrlRaw(t, zstd, runDir, signal)
		want := 0
		kd := "modify"
		for _, ms := range mutatedSignals {
			if ms == signal {
				want = wantChanges
				kd = kind
			}
		}
		rawChanges := port40CtrlDiff(t, jq, oRaw, mRaw, kd, want)
		if want > 0 {
			for _, ch := range rawChanges {
				if !port40CtrlLineMatches(t, jq, targetFilter, ch.orig) {
					t.Errorf("re-import changed an unintended raw %s row at line %d", signal, ch.line)
				}
			}
		}
		t.Logf("re-import raw %s: %d changed row(s) (want %d) - all other rows identical and in order", signal, len(rawChanges), want)
	}
	return runDir, mutPath
}

// ---------------------------------------------------------------------------
// NC-1: remove app.correlation_id from span 2833756a198e2936
// ---------------------------------------------------------------------------

// TestPort40NC1CorrelationAttributeRemoval is spec D.4 NC-1: on a
// private openobserve-incident re-import, remove app.correlation_id
// from the healthy audit SERVER span 2833756a198e2936. The healthy
// correlation-match must flip 1 -> 0 rows and the correlation presence
// 5 -> 4. The intact run is proven first (1 and 5), with the expected
// values recomputed independently from the raw rows with jq on BOTH
// runs.
func TestPort40NC1CorrelationAttributeRemoval(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	dir := port40RunDir(t, port40OOIncident)

	corrQ := portReadSQL(t, "openobserve/correlation-match.sql")
	presQ := portReadSQL(t, "openobserve/correlation-presence.sql")
	bindings := port40PhaseBindings(t, dir)
	healthy := port40RequireBinding(t, bindings, "healthy",
		port40HealthyTrace, port40HealthySpan, port40HealthyCorr)

	// Independent recomputation from raw rows: the correlation-match
	// enumeration (child c join parent p on trace_id + parent_id =
	// span_id, reporting CLIENT parent, audit SERVER child, correlation
	// equality) and the presence list, both in capture order. The jq
	// restates the SQL join independently: child capture order outer,
	// parent capture order inner, exactly the driver's iteration order.
	matchFilter := `[.[] | select(.trace_id == $t)] as $ts
		| [ $ts[] as $c
		    | $ts[] as $p
		    | select($p.span_id == $c.parent_id)
		    | select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
		    | select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
		    | select($c.attr["app.correlation_id"] == $k)
		    | [$p.trace_id, $p.span_id, $c.span_id, $c.res["service.instance.id"], $c.attr["app.correlation_id"]]
		  ] | .[]`
	presenceFilter := `select(.attr["app.correlation_id"] != null)
		| [.span_id, .attr["app.correlation_id"]]`

	// ---- intact run: correlation-match 1 row, presence 5 rows ----
	intactDB := attrOpenDB(t, dir)
	intactSpans := port40CtrlRaw(t, zstd, dir, "spans")
	wantMatch := port40CtrlJQRows(t, jq, "-c", "-s",
		"--arg", "t", healthy.TraceID, "--arg", "k", healthy.CorrelationID,
		matchFilter, intactSpans)
	wantPresence := port40CtrlJQRows(t, jq, "-c", presenceFilter, intactSpans)
	if len(wantMatch) != 1 || len(wantPresence) != 5 {
		t.Fatalf("intact independent recomputation: match %d rows, presence %d rows; want 1 and 5 (spec D.1)", len(wantMatch), len(wantPresence))
	}
	// Cross-check the recomputation against the spec-pinned wave-1 values.
	wantMatchPinned := [][]any{{port40HealthyTrace, port40HealthyParentSpan, port40HealthyChildSpan, port40AuditInstHealthy, port40HealthyCorr}}
	if got := portNormRows(wantMatch); !rowsEqual(got, portNormRows(wantMatchPinned)) {
		t.Fatalf("intact recomputed match = %v, want the spec D.1 row %v", got, wantMatchPinned)
	}
	if got := portNormRows(portQueryBoth(t, intactDB, corrQ, healthy.TraceID, healthy.CorrelationID)); !rowsEqual(got, portNormRows(wantMatch)) {
		t.Errorf("NC-1 intact correlation-match = %v, want the independently recomputed %v", got, wantMatch)
	}
	if got := portNormRows(portQueryBoth(t, intactDB, presQ)); !rowsEqual(got, portNormRows(wantPresence)) {
		t.Errorf("NC-1 intact correlation-presence = %v, want the independently recomputed %v", got, wantPresence)
	}
	t.Logf("NC-1 intact: correlation-match(healthy) = %d row(s) %v; presence = %d row(s)", len(wantMatch), portNormRows(wantMatch), len(wantPresence))

	// ---- mutated run: remove the attribute from span 2833756a198e2936 ----
	const filter = `if .signal == "span" and .span_id == "2833756a198e2936"
		then .attr = (.attr | del(."app.correlation_id")) else . end`
	const target = `.signal == "span" and .span_id == "2833756a198e2936"
		and .trace_id == "cda8be8a5e9227e20fc91e5632d04ff2"
		and .attr["app.correlation_id"] == "dtel-healthy-2a414fd4a27262a061e464b726ad2af8"`
	const after = `.signal == "span" and .span_id == "2833756a198e2936"
		and .attr["app.correlation_id"] == null`
	const transform = `$m[0] == ($o[0] | .attr |= del(."app.correlation_id"))`
	mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, dir, filter, "modify", 1, target, after, transform, []string{"spans"})

	// Independent recomputation from the MUTATED run's raw rows.
	mutDB := attrOpenDB(t, mutDir)
	mutSpans := port40CtrlRaw(t, zstd, mutDir, "spans")
	mutMatch := port40CtrlJQRows(t, jq, "-c", "-s",
		"--arg", "t", healthy.TraceID, "--arg", "k", healthy.CorrelationID,
		matchFilter, mutSpans)
	mutPresence := port40CtrlJQRows(t, jq, "-c", presenceFilter, mutSpans)
	if len(mutMatch) != 0 || len(mutPresence) != 4 {
		t.Fatalf("mutated independent recomputation: match %d rows, presence %d rows; want the flip 0 and 4", len(mutMatch), len(mutPresence))
	}
	// The flip, on both driver paths.
	if rows := portQueryBoth(t, mutDB, corrQ, healthy.TraceID, healthy.CorrelationID); len(rows) != 0 {
		t.Errorf("NC-1 mutated correlation-match(healthy) = %v, want ZERO rows (the flip 1 -> 0)", portNormRows(rows))
	}
	if got := portNormRows(portQueryBoth(t, mutDB, presQ)); !rowsEqual(got, portNormRows(mutPresence)) {
		t.Errorf("NC-1 mutated correlation-presence = %v, want the independently recomputed %v (the flip 5 -> 4)", got, mutPresence)
	}
	// The recovery phase edge is untouched (its correlation attribute
	// was not the mutated one): the control removed exactly one row.
	recovery := port40RequireBinding(t, bindings, "recovery",
		port40RecoveryTrace, port40RecoverySpan, port40RecoveryCorr)
	wantRecovery := port40CtrlJQRows(t, jq, "-c", "-s",
		"--arg", "t", recovery.TraceID, "--arg", "k", recovery.CorrelationID,
		matchFilter, mutSpans)
	if len(wantRecovery) != 1 {
		t.Fatalf("mutated recovery recomputation = %d rows, want 1 (untouched)", len(wantRecovery))
	}
	if got := portNormRows(portQueryBoth(t, mutDB, corrQ, recovery.TraceID, recovery.CorrelationID)); !rowsEqual(got, portNormRows(wantRecovery)) {
		t.Errorf("NC-1 mutated correlation-match(recovery) = %v, want %v (untouched phase)", got, wantRecovery)
	}
	t.Logf("NC-1 mutated: correlation-match(healthy) = 0 rows (flip 1 -> 0); presence = %d rows (flip 5 -> 4); recovery edge untouched", len(mutPresence))
}

// ---------------------------------------------------------------------------
// NC-2: change span 8f0b32260631751d res.service.instance.id to the
// healthy value
// ---------------------------------------------------------------------------

// TestPort40NC2InstanceIdChange is spec D.4 NC-2: on a separate private
// incident re-import, change the recovery audit SERVER span
// 8f0b32260631751d res.service.instance.id from 8accb7dbf099-133 to
// 8accb7dbf099-38 (the healthy value). The D-2(b) instance-change
// comparison must flip because the healthy and recovery values become
// equal. The actual wave-2 check.sh --full-capture RUN --mode incident
// path is exercised with requests.ndjson copied beside the re-imported
// run: the intact run passes (exit 0) and the mutated run pins the
// recovery/instance-change mismatch (exit 1). The two raw instance
// values are pinned independently with jq on both runs.
func TestPort40NC2InstanceIdChange(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	dir := port40RunDir(t, port40OOIncident)

	unboundQ := portReadSQL(t, "openobserve/instance-change-unbound.sql")

	// Independent recomputation from raw rows: the unbound
	// reporting CLIENT -> audit SERVER edge enumeration (spec D.1),
	// in child capture order (the driver's join iteration order:
	// left child outer, right parent inner).
	edgeFilter := `[.[]] as $all
		| [ $all[] as $c
		    | $all[] as $p
		    | select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
		    | select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
		    | select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
		    | [$p.trace_id, $p.span_id, $c.span_id, $c.res["service.instance.id"], $c.attr["app.correlation_id"]]
		  ] | .[]`

	// ---- intact run: two edges, the two instance values DIFFER ----
	intactDB := attrOpenDB(t, dir)
	intactSpans := port40CtrlRaw(t, zstd, dir, "spans")
	intactEdges := port40CtrlJQRows(t, jq, "-c", "-s", edgeFilter, intactSpans)
	if len(intactEdges) != 2 {
		t.Fatalf("intact independent recomputation: %d edges, want 2 (spec D.1)", len(intactEdges))
	}
	// Pin the two raw instance values independently (spec D.1):
	// healthy 8accb7dbf099-38, recovery 8accb7dbf099-133.
	if fmt.Sprint(intactEdges[0][3]) != port40AuditInstHealthy || fmt.Sprint(intactEdges[1][3]) != port40AuditInstRecovery {
		t.Fatalf("intact raw instance values = %v and %v, want %s and %s (spec D.1)",
			intactEdges[0][3], intactEdges[1][3], port40AuditInstHealthy, port40AuditInstRecovery)
	}
	if intactEdges[0][3] == intactEdges[1][3] {
		t.Fatalf("intact instance values are equal (%v); the control needs a change", intactEdges[0][3])
	}
	if got := portNormRows(portQueryBoth(t, intactDB, unboundQ)); !rowsEqual(got, portNormRows(intactEdges)) {
		t.Errorf("NC-2 intact instance-change-unbound = %v, want the independently recomputed %v", got, intactEdges)
	}
	t.Logf("NC-2 intact: 2 edges, raw instance values %v vs %v (differ)", intactEdges[0][3], intactEdges[1][3])

	// The intact harness path passes (wave 2 pins the full matrix; the
	// control observes its instance-change line here).
	bin := port40HarnessBinary(t)
	code, stdout, stderr := port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture", dir, "--mode", "incident")
	if code != 0 {
		t.Fatalf("NC-2 intact harness: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	port40WantLines(t, stdout,
		"ok       recovery/instance-change rows=audit-instance-changed=true",
		"final: PASS (exit 0)")

	// ---- mutated run: res.service.instance.id -> the healthy value ----
	const filter = `if .signal == "span" and .span_id == "8f0b32260631751d"
		then .res = (.res | ."service.instance.id" = "8accb7dbf099-38") else . end`
	const target = `.signal == "span" and .span_id == "8f0b32260631751d"
		and .trace_id == "1d145c4559baadf6869a32b0ed04776a"
		and .res["service.instance.id"] == "8accb7dbf099-133"`
	const after = `.signal == "span" and .span_id == "8f0b32260631751d"
		and .res["service.instance.id"] == "8accb7dbf099-38"
		and .attr["service.instance.id"] == "8accb7dbf099-133"`
	const transform = `$m[0] == ($o[0] | .res["service.instance.id"] = "8accb7dbf099-38")`
	mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, dir, filter, "modify", 1, target, after, transform, []string{"spans"})

	// Independent recomputation from the MUTATED run's raw rows: the
	// two raw instance values are now EQUAL.
	mutDB := attrOpenDB(t, mutDir)
	mutSpans := port40CtrlRaw(t, zstd, mutDir, "spans")
	mutEdges := port40CtrlJQRows(t, jq, "-c", "-s", edgeFilter, mutSpans)
	if len(mutEdges) != 2 {
		t.Fatalf("mutated independent recomputation: %d edges, want 2", len(mutEdges))
	}
	if mutEdges[0][3] != port40AuditInstHealthy || mutEdges[1][3] != port40AuditInstHealthy {
		t.Fatalf("mutated raw instance values = %v and %v, want both %s (the flip)",
			mutEdges[0][3], mutEdges[1][3], port40AuditInstHealthy)
	}
	if mutEdges[0][3] != mutEdges[1][3] {
		t.Fatalf("mutated instance values still differ (%v vs %v); the control did not flip", mutEdges[0][3], mutEdges[1][3])
	}
	// The driver returns exactly the recomputed rows on both paths,
	// and the comparison flips: the two instance cells are equal.
	mutRows := portQueryBoth(t, mutDB, unboundQ)
	if got := portNormRows(mutRows); !rowsEqual(got, portNormRows(mutEdges)) {
		t.Errorf("NC-2 mutated instance-change-unbound = %v, want the independently recomputed %v", got, mutEdges)
	}
	if len(mutRows) == 2 && mutRows[0][3] != mutRows[1][3] {
		t.Errorf("NC-2 mutated driver instance cells = %v vs %v, want EQUAL (the flip)", mutRows[0][3], mutRows[1][3])
	}
	t.Logf("NC-2 mutated: 2 edges, raw instance values %v and %v (EQUAL - the comparison flips)", mutEdges[0][3], mutEdges[1][3])

	// ---- the actual wave-2 harness path on the mutated run ----
	// dtel write carries no side files, so requests.ndjson is copied
	// beside the re-imported run (the harness reads it directly; the
	// driver ignores unlisted files).
	src := filepath.Join(dir, "requests.ndjson")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read requests.ndjson: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mutDir, "requests.ndjson"), data, 0o644); err != nil {
		t.Fatalf("copy requests.ndjson beside the re-imported run: %v", err)
	}
	code, stdout, stderr = port40RunCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture", mutDir, "--mode", "incident")
	if code != 1 {
		t.Fatalf("NC-2 mutated harness: exit = %d, want 1 (the instance-change mismatch; investigate rather than weaken)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	port40WantLines(t, stdout,
		"MISMATCH recovery/instance-change",
		"the two audit instance values are equal (no instance change)",
		"== summary: 28 ok, 1 mismatch, 0 error ==",
		"final: MISMATCH (exit 1)")
	t.Logf("NC-2 mutated harness: exit 1, MISMATCH recovery/instance-change (28 ok, 1 mismatch, 0 error)")
}

// ---------------------------------------------------------------------------
// NC-3: change the outage SERVER span's HTTP status 500 -> 200
// ---------------------------------------------------------------------------

// TestPort40NC3OutageServerStatusFlip is spec D.4 NC-3: on a separate
// private incident re-import, change the outage SERVER span
// 5684986262cb600f HTTP status code from 500 to 200.
// negative/outage-server-status must flip 0 -> 1 violating row and
// --empty must exit 1 (the CLI pin lives in
// cmd/dtel-sql/port_card40_controls_test.go). The intended attribute
// change and the absence of any other row change are proven at both the
// slice and the raw level.
func TestPort40NC3OutageServerStatusFlip(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	dir := port40RunDir(t, port40OOIncident)

	statusQ := portReadSQL(t, "openobserve/outage-server-status.sql")
	outageTrace := port40OutageTrace

	// Independent recomputation from raw rows: the SERVER spans on the
	// outage trace violating ERROR + code 500 (the SQL predicate restated
	// in jq; absent status/code read as null exactly like the SQL NULL
	// arms).
	violFilter := `select(.trace_id == $t and .kind == "SERVER"
		and ((.status == null) or (.status != "ERROR")
		     or (.attr["http.response.status_code"] == null)
		     or (.attr["http.response.status_code"] != 500)))
		| [.trace_id, .span_id, .status, .attr["http.response.status_code"]]`

	// ---- intact run: zero violating rows ----
	intactDB := attrOpenDB(t, dir)
	intactSpans := port40CtrlRaw(t, zstd, dir, "spans")
	intactViol := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outageTrace, violFilter, intactSpans)
	if len(intactViol) != 0 {
		t.Fatalf("intact independent recomputation: %d violating rows, want 0 (spec B.3)", len(intactViol))
	}
	if rows := portQueryBoth(t, intactDB, statusQ, outageTrace); len(rows) != 0 {
		t.Errorf("NC-3 intact outage-server-status = %v, want ZERO rows", portNormRows(rows))
	}
	// The outage SERVER span itself, pinned from the raw rows: ERROR +
	// code 500 (the value the mutation changes).
	const spanFilter = `select(.span_id == "5684986262cb600f")
		| [.trace_id, .span_id, .status, .attr["http.response.status_code"]]`
	intactSpan := port40CtrlJQRows(t, jq, "-c", spanFilter, intactSpans)
	if len(intactSpan) != 1 || intactSpan[0][2] != "ERROR" || fmt.Sprint(intactSpan[0][3]) != "500" {
		t.Fatalf("intact outage SERVER span = %v, want [trace 5684986262cb600f ERROR 500]", intactSpan)
	}
	t.Logf("NC-3 intact: outage-server-status = 0 rows; outage SERVER span %v", intactSpan[0])

	// ---- mutated run: 500 -> 200 on span 5684986262cb600f ----
	const filter = `if .signal == "span" and .span_id == "5684986262cb600f"
		then .attr = (.attr | ."http.response.status_code" = 200) else . end`
	const target = `.signal == "span" and .span_id == "5684986262cb600f"
		and .trace_id == "f21dc6336d6d269b1b7b712675934bb2"
		and .kind == "SERVER" and .status == "ERROR"
		and .attr["http.response.status_code"] == 500`
	const after = `.signal == "span" and .span_id == "5684986262cb600f"
		and .status == "ERROR" and .attr["http.response.status_code"] == 200`
	const transform = `$m[0] == ($o[0] | .attr["http.response.status_code"] = 200)`
	mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, dir, filter, "modify", 1, target, after, transform, []string{"spans"})

	// Independent recomputation from the MUTATED run's raw rows: exactly
	// one violating row, the mutated span with code 200.
	mutDB := attrOpenDB(t, mutDir)
	mutSpans := port40CtrlRaw(t, zstd, mutDir, "spans")
	mutViol := port40CtrlJQRows(t, jq, "-c", "--arg", "t", outageTrace, violFilter, mutSpans)
	if len(mutViol) != 1 {
		t.Fatalf("mutated independent recomputation: %d violating rows, want the flip to 1", len(mutViol))
	}
	if mutViol[0][1] != port40OutageSpan || fmt.Sprint(mutViol[0][3]) != "200" {
		t.Fatalf("mutated violating row = %v, want span %s with code 200", mutViol[0], port40OutageSpan)
	}
	// The flip, on both driver paths: 0 -> 1 violating row.
	if got := portNormRows(portQueryBoth(t, mutDB, statusQ, outageTrace)); !rowsEqual(got, portNormRows(mutViol)) {
		t.Errorf("NC-3 mutated outage-server-status = %v, want the independently recomputed %v (the flip 0 -> 1)", got, mutViol)
	}
	// No other row changed: the raw-level walk in
	// port40CtrlVerifyMutation already proved it; restate the count.
	mutSpan := port40CtrlJQRows(t, jq, "-c", spanFilter, mutSpans)
	if len(mutSpan) != 1 || fmt.Sprint(mutSpan[0][3]) != "200" || mutSpan[0][2] != "ERROR" {
		t.Fatalf("mutated outage SERVER span = %v, want [trace 5684986262cb600f ERROR 200]", mutSpan)
	}
	t.Logf("NC-3 mutated: outage-server-status = 1 violating row %v (flip 0 -> 1); no other row changed", portNormRows(mutViol))
}

// ---------------------------------------------------------------------------
// NC-4: remove the linked sev_num >= 17 error log(s) of the /oups crash
// spans on petclinic-selected
// ---------------------------------------------------------------------------

// TestPort40NC4LinkedCrashLogWitnesses is spec D.4 NC-4: on private
// petclinic-selected re-imports, remove the linked sev_num >= 17 error
// log of ONE /oups crash span (the original driver log row_order 102;
// the raw rows are identified by their real trace/span fields, never by
// an assumed raw row_order). linked-crash-log must flip 2 -> 1 while
// --nonempty still exits 0 (the check is existential - the SQL is NOT
// strengthened to require every request, per doc/17). On a second
// private re-import BOTH linked error witnesses are falsified, so
// linked-crash-log returns 0 rows and --nonempty exits 1 (the OO-3
// pattern). The expected rows - including the surviving row's row_order
// in the mutated run - are recomputed independently from the mutated
// run's raw rows with jq.
func TestPort40NC4LinkedCrashLogWitnesses(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	dir := port40RunDir(t, port40PCRun)

	linkedQ := portReadSQL(t, "petclinic/linked-crash-log.sql")

	// Independent recomputation from raw rows: the /oups SERVER spans
	// (left, capture order) joined to the petclinic logs with
	// sev_num >= 17 (right, capture order), projecting the log's
	// 1-based line number in the run's logs.ndjson.zst (row_order).
	// $s = slurped spans file, $l = slurped logs file.
	linkedFilter := `[$s[] | select(.service == "petclinic" and .kind == "SERVER"
		and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups")
		| {trace_id, span_id}] as $oups
		| [ $oups[] as $sp
		    | $l | to_entries[] | .key as $i | .value as $log
		    | select($log.trace_id == $sp.trace_id and $log.span_id == $sp.span_id)
		    | select($log.service == "petclinic")
		    | select($log.sev_num != null and $log.sev_num >= 17)
		    | [$sp.trace_id, $sp.span_id, ($i + 1)]
		  ] | .[]`

	recompute := func(t *testing.T, runDir string) [][]any {
		t.Helper()
		spans := port40CtrlRaw(t, zstd, runDir, "spans")
		logs := port40CtrlRaw(t, zstd, runDir, "logs")
		return port40CtrlJQRows(t, jq, "-n", "-c",
			"--slurpfile", "s", spans, "--slurpfile", "l", logs,
			linkedFilter)
	}

	// ---- intact run: exactly the two linked error logs ----
	intactDB := attrOpenDB(t, dir)
	intactRows := recompute(t, dir)
	wantIntact := [][]any{
		{port40OupsTrace1, port40OupsSpan1, json.Number("102")},
		{port40OupsTrace2, port40OupsSpan2, json.Number("115")},
	}
	if got := portNormRows(intactRows); !rowsEqual(got, portNormRows(wantIntact)) {
		t.Fatalf("intact independent recomputation = %v, want the spec A.4 rows %v", got, wantIntact)
	}
	if got := portNormRows(portQueryBoth(t, intactDB, linkedQ)); !rowsEqual(got, portNormRows(intactRows)) {
		t.Errorf("NC-4 intact linked-crash-log = %v, want the independently recomputed %v", got, intactRows)
	}
	t.Logf("NC-4 intact: linked-crash-log = %d rows %v", len(intactRows), portNormRows(intactRows))

	// ---- mutated run A: remove ONE witness (crash span 1's log) ----
	// Identified by the real trace/span fields + sev_num >= 17, never
	// by row_order.
	const filterA = `if .signal == "log" and .service == "petclinic"
		and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
		and .span_id == "4db25bdbfdf6b823"
		and .sev_num != null and .sev_num >= 17
		then empty else . end`
	const targetA = `.signal == "log" and .service == "petclinic"
		and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
		and .span_id == "4db25bdbfdf6b823" and .sev_num != null and .sev_num >= 17`
	mutDirA, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, dir, filterA, "drop", 1, targetA, "", "", []string{"logs"})

	mutDBA := attrOpenDB(t, mutDirA)
	mutRowsA := recompute(t, mutDirA)
	if len(mutRowsA) != 1 {
		t.Fatalf("mutated-A independent recomputation = %d rows, want the flip to 1", len(mutRowsA))
	}
	// The surviving witness is crash span 2's log; its row_order is
	// recomputed from the MUTATED run's raw logs (one line shorter
	// before it), not assumed from the original run.
	if mutRowsA[0][0] != port40OupsTrace2 || mutRowsA[0][1] != port40OupsSpan2 {
		t.Fatalf("mutated-A surviving row = %v, want crash span 2's witness", mutRowsA[0])
	}
	if got := portNormRows(portQueryBoth(t, mutDBA, linkedQ)); !rowsEqual(got, portNormRows(mutRowsA)) {
		t.Errorf("NC-4 mutated-A linked-crash-log = %v, want the independently recomputed %v (the flip 2 -> 1)", got, mutRowsA)
	}
	t.Logf("NC-4 mutated-A: linked-crash-log = 1 row %v (flip 2 -> 1; --nonempty still passes - existential)", portNormRows(mutRowsA))

	// ---- mutated run B: falsify BOTH witnesses ----
	const filterB = `if .signal == "log" and .service == "petclinic"
		and .sev_num != null and .sev_num >= 17
		and ((.trace_id == "8c25cd6ae2d740fa156d5a920c6cf297" and .span_id == "4db25bdbfdf6b823")
		     or (.trace_id == "1536c79d599c3644b9f29f356807b174" and .span_id == "08478cf7421b46e8"))
		then empty else . end`
	const targetB = `.signal == "log" and .service == "petclinic"
		and .sev_num != null and .sev_num >= 17
		and ((.trace_id == "8c25cd6ae2d740fa156d5a920c6cf297" and .span_id == "4db25bdbfdf6b823")
		     or (.trace_id == "1536c79d599c3644b9f29f356807b174" and .span_id == "08478cf7421b46e8"))`
	mutDirB, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, dir, filterB, "drop", 2, targetB, "", "", []string{"logs"})

	mutDBB := attrOpenDB(t, mutDirB)
	mutRowsB := recompute(t, mutDirB)
	if len(mutRowsB) != 0 {
		t.Fatalf("mutated-B independent recomputation = %d rows, want 0 (all witnesses falsified)", len(mutRowsB))
	}
	if rows := portQueryBoth(t, mutDBB, linkedQ); len(rows) != 0 {
		t.Errorf("NC-4 mutated-B linked-crash-log = %v, want ZERO rows (the existential check fails)", portNormRows(rows))
	}
	t.Logf("NC-4 mutated-B: linked-crash-log = 0 rows (both witnesses falsified; --nonempty exits 1)")
}

// ---------------------------------------------------------------------------
// NC-5: remove exactly one of the two /oups SERVER spans
// ---------------------------------------------------------------------------

// TestPort40NC5TooFewCrashesSpanRemoval is spec D.4 NC-5: on a separate
// private petclinic-selected re-import, remove exactly one of the two
// /oups SERVER spans. too-few-crashes must then emit the global HAVING
// row ["1"] and --empty must exit 1 (the CLI pin lives in
// cmd/dtel-sql/port_card40_controls_test.go); the intact run returns 0
// rows. The remaining /oups SERVER count is proven independently with
// jq on the mutated run's raw rows.
func TestPort40NC5TooFewCrashesSpanRemoval(t *testing.T) {
	dtel := portRequireDtel(t)
	jq := portRequireJQ(t)
	zstd := portRequireZstd(t)
	dir := port40RunDir(t, port40PCRun)

	tooFewQ := portReadSQL(t, "petclinic/too-few-crashes.sql")

	// Independent recomputation from raw rows: the /oups SERVER
	// population count (the basis of the HAVING predicate).
	const countFilter = `[.[] | select(.service == "petclinic" and .kind == "SERVER"
		and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups")] | length`

	// expectedTooFew restates the SQL semantics independently: the
	// global aggregate emits one row [count] iff count < 2, else no row.
	expectedTooFew := func(count int64) [][]any {
		if count < 2 {
			return [][]any{{json.Number(fmt.Sprintf("%d", count))}}
		}
		return nil
	}

	// ---- intact run: count 2, zero rows ----
	intactDB := attrOpenDB(t, dir)
	intactSpans := port40CtrlRaw(t, zstd, dir, "spans")
	n := port40CtrlJQValue(t, jq, "-s", countFilter, intactSpans)
	intactCount, err := n.(json.Number).Int64()
	if err != nil {
		t.Fatalf("intact count: %v", err)
	}
	if intactCount != 2 {
		t.Fatalf("intact /oups SERVER count = %d, want 2 (spec A.1)", intactCount)
	}
	if rows := portQueryBoth(t, intactDB, tooFewQ); len(rows) != 0 {
		t.Errorf("NC-5 intact too-few-crashes = %v, want ZERO rows (count 2 fails HAVING COUNT(*) < 2)", portNormRows(rows))
	}
	t.Logf("NC-5 intact: /oups SERVER count = %d, too-few-crashes = 0 rows", intactCount)

	// ---- mutated run: remove exactly one /oups SERVER span ----
	const filter = `if .signal == "span" and .service == "petclinic" and .kind == "SERVER"
		and .trace_id == "1536c79d599c3644b9f29f356807b174"
		and .span_id == "08478cf7421b46e8"
		and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups"
		then empty else . end`
	const target = `.signal == "span" and .service == "petclinic" and .kind == "SERVER"
		and .trace_id == "1536c79d599c3644b9f29f356807b174"
		and .span_id == "08478cf7421b46e8"
		and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups"`
	mutDir, _ := port40CtrlVerifyMutation(t, dtel, jq, zstd, dir, filter, "drop", 1, target, "", "", []string{"spans"})

	// Independent recomputation from the MUTATED run's raw rows: the
	// remaining /oups SERVER count is exactly 1.
	mutDB := attrOpenDB(t, mutDir)
	mutSpans := port40CtrlRaw(t, zstd, mutDir, "spans")
	m := port40CtrlJQValue(t, jq, "-s", countFilter, mutSpans)
	mutCount, err := m.(json.Number).Int64()
	if err != nil {
		t.Fatalf("mutated count: %v", err)
	}
	if mutCount != 1 {
		t.Fatalf("mutated /oups SERVER count = %d, want exactly 1 (one span removed)", mutCount)
	}
	// The flip: the global HAVING row ["1"] appears, on both paths.
	wantMut := expectedTooFew(mutCount)
	if got := portNormRows(portQueryBoth(t, mutDB, tooFewQ)); !rowsEqual(got, portNormRows(wantMut)) {
		t.Errorf("NC-5 mutated too-few-crashes = %v, want the independently derived %v (the flip 0 -> [\"1\"])", got, wantMut)
	}
	t.Logf("NC-5 mutated: remaining /oups SERVER count = %d (jq), too-few-crashes = %v (flip 0 -> [\"1\"]; --empty exits 1)", mutCount, portNormRows(wantMut))
}
